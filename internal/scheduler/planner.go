package scheduler

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/profiles"
)

// ReapReason identifies why an active runner pod is scheduled for termination.
type ReapReason string

const (
	ReapReasonColdQuiet ReapReason = "cold_quiet"
	ReapReasonMaxBusy   ReapReason = "max_busy_seconds"

	maxRunnerNameLen = 64
	uuid8Len         = 8

	DefaultProfileMemoryHeadroom = 1.25
	DefaultProfileMinMemoryMiB   = 512
)

// ProfileLookup provides read access to per-job p95 resource and duration profiles.
type ProfileLookup interface {
	Lookup(repo, jobName, workflowSHA string) (profiles.Summary, bool)
}

// IssuedEntry tracks a job for which a runner spawn was already initiated.
type IssuedEntry struct {
	RunnerName string
	IssuedAt   time.Time
	Repo       string
}

// PlannerState holds cross-tick scheduler state.
type PlannerState struct {
	Issued            map[int64]IssuedEntry
	FirstSeenQueuedAt map[int64]time.Time
	BusySince         map[string]time.Time
	QuietTicks        map[string]int
	DrainSince        map[string]time.Time

	activeJobs    map[int64]bool
	firstSeenRepo map[int64]string
}

// NewPlannerState returns an initialized PlannerState with non-nil maps.
func NewPlannerState() *PlannerState {
	return &PlannerState{
		Issued:            make(map[int64]IssuedEntry),
		FirstSeenQueuedAt: make(map[int64]time.Time),
		BusySince:         make(map[string]time.Time),
		QuietTicks:        make(map[string]int),
		DrainSince:        make(map[string]time.Time),
		activeJobs:        make(map[int64]bool),
		firstSeenRepo:     make(map[int64]string),
	}
}

func (s *PlannerState) ensureMaps() {
	if s.Issued == nil {
		s.Issued = make(map[int64]IssuedEntry)
	}
	if s.FirstSeenQueuedAt == nil {
		s.FirstSeenQueuedAt = make(map[int64]time.Time)
	}
	if s.BusySince == nil {
		s.BusySince = make(map[string]time.Time)
	}
	if s.QuietTicks == nil {
		s.QuietTicks = make(map[string]int)
	}
	if s.DrainSince == nil {
		s.DrainSince = make(map[string]time.Time)
	}
	if s.activeJobs == nil {
		s.activeJobs = make(map[int64]bool)
	}
	if s.firstSeenRepo == nil {
		s.firstSeenRepo = make(map[int64]string)
	}
}

// PodState describes a running runner container observed on the Docker host.
type PodState struct {
	Name       string
	Repo       string
	RunnerName string
	JobID       int64
	JobName     string
	WorkflowSHA string
	SlotClass   config.SlotClass
	JobClass   config.SlotClass
	CreatedAt  time.Time
}

// RepoSnapshot carries one repository's polled forge state for a single tick.
type RepoSnapshot struct {
	PollOK         bool
	QueuedJobs     []forge.WorkflowJob
	Runners        []forge.Runner
	NonLocalQueued int
}

// TickInput contains all inputs for one pure scheduling pass.
type TickInput struct {
	Now           time.Time
	Config        config.Config
	Paused        bool
	MemoryAvailMB *int
	LoadAvg1m     *float64
	ActivePods    []PodState
	Profiles      ProfileLookup
	RunHeadSHAs   map[int64]string
	RepoSnapshots map[string]RepoSnapshot
}

// SpawnAction describes a runner container to start for a queued job.
type SpawnAction struct {
	Repo       string
	JobID      int64
	RunnerName string
	SlotClass  config.SlotClass
	JobClass   config.SlotClass
	CPUs       int
	MemoryMiB  int
	JobLabels  []string
}

// ReapAction describes a runner container to stop or force-remove.
type ReapAction struct {
	PodName                  string
	RunnerName               string
	RunnerID                 int64
	Repo                     string
	JobID                    int64
	SlotClass                config.SlotClass
	Reason                   ReapReason
	RequiresDeleteBeforeTerm bool
}

// DrainState reports an active mega drain barrier.
type DrainState struct {
	Repo    string    `json:"repo"`
	Ref     string    `json:"ref"`
	Since   time.Time `json:"since"`
	Seconds int       `json:"seconds"`
	Overdue bool      `json:"overdue"`
}

// EligibleJob represents a locally schedulable queued job in deterministic order.
type EligibleJob struct {
	Repo   string
	Job    forge.WorkflowJob
	Class  config.SlotClass
	Anchor time.Time
}

// TickPlan is the output of one Planner.PlanTick evaluation.
type TickPlan struct {
	Spawns             []SpawnAction
	Reaps              []ReapAction
	Draining           *DrainState
	Waiting            string
	SlotUsage          map[config.SlotClass]int
	CommittedMemoryMiB int
	CommittedCPUs      int
	ActiveBusy         map[string]time.Duration
	NonLocalQueued     int
	EligibleQueue      []EligibleJob
}

// PlannerOption configures optional behavior on Planner.
type PlannerOption func(*Planner)

// WithIDGenerator overrides the 8-hex suffix generator (intended for deterministic tests).
func WithIDGenerator(fn func() string) PlannerOption {
	return func(p *Planner) {
		if fn != nil {
			p.newID = fn
		}
	}
}

// WithState attaches an existing PlannerState to the Planner.
func WithState(state *PlannerState) PlannerOption {
	return func(p *Planner) {
		if state != nil {
			p.State = state
		}
	}
}

// Planner evaluates pure scheduling and reaping decisions across ticks.
type Planner struct {
	State *PlannerState
	newID func() string
}

// NewPlanner constructs a Planner with initialized state.
func NewPlanner(opts ...PlannerOption) *Planner {
	p := &Planner{
		State: NewPlannerState(),
		newID: randomUUID8,
	}
	for _, opt := range opts {
		opt(p)
	}
	if p.State == nil {
		p.State = NewPlannerState()
	}
	p.State.ensureMaps()
	return p
}

// ClearIssued removes jobID from the deduplication map (e.g., on spawn rollback or reap).
func (p *Planner) ClearIssued(jobID int64) {
	if p.State == nil {
		return
	}
	delete(p.State.Issued, jobID)
}

// PlanTick evaluates active pods, queued jobs, resource limits, and reaper rules
// for a single tick and returns the planned spawns, reaps, and telemetry.
func (p *Planner) PlanTick(in TickInput) TickPlan {
	if p.State == nil {
		p.State = NewPlannerState()
	}
	p.State.ensureMaps()

	plan := TickPlan{
		Spawns: make([]SpawnAction, 0),
		Reaps:  make([]ReapAction, 0),
		SlotUsage: map[config.SlotClass]int{
			config.SlotLittle: 0,
			config.SlotBig:    0,
			config.SlotMega:   0,
		},
		ActiveBusy:    make(map[string]time.Duration),
		EligibleQueue: make([]EligibleJob, 0),
	}

	activeJobIDs := make(map[int64]bool, len(in.ActivePods))
	activePodNames := make(map[string]bool, len(in.ActivePods))
	activeRunnerNames := make(map[string]bool, len(in.ActivePods))
	activeMemMiB := 0
	activeCPUs := 0

	for _, pod := range in.ActivePods {
		if pod.JobID != 0 {
			activeJobIDs[pod.JobID] = true
		}
		if pod.Name != "" {
			activePodNames[pod.Name] = true
		}
		if pod.RunnerName != "" {
			activeRunnerNames[pod.RunnerName] = true
		}
		plan.SlotUsage[pod.SlotClass]++
		activeMemMiB += podMemoryMiB(in.Config, pod)
		activeCPUs += podCPUs(in.Config, pod)
	}
	plan.CommittedMemoryMiB = activeMemMiB
	plan.CommittedCPUs = activeCPUs

	// Clear BusySince and QuietTicks entries for pods that have exited ActivePods.
	for runnerName := range p.State.BusySince {
		if !activeRunnerNames[runnerName] {
			delete(p.State.BusySince, runnerName)
		}
	}
	for podName := range p.State.QuietTicks {
		if !activePodNames[podName] {
			delete(p.State.QuietTicks, podName)
		}
	}

	// Clear Issued entries for pods that exited ActivePods.
	for jobID := range p.State.activeJobs {
		if !activeJobIDs[jobID] {
			delete(p.State.Issued, jobID)
			delete(p.State.activeJobs, jobID)
		}
	}
	for jobID := range activeJobIDs {
		p.State.activeJobs[jobID] = true
	}

	// Build lowercase node label set and classify queued jobs across repositories.
	// When little slots are 0 but big slots are enabled, big steals little
	// immediately, so little and its aliases remain schedulable locally.
	nodeLabelSet := make(map[string]bool)
	for _, lbl := range in.Config.NodeLabels() {
		nodeLabelSet[strings.ToLower(lbl)] = true
	}
	if in.Config.Slots.Little.Count == 0 && in.Config.Slots.Big.Count > 0 {
		nodeLabelSet[strings.ToLower(string(config.SlotLittle))] = true
		for alias, target := range in.Config.LabelAliases {
			if target == config.SlotLittle {
				trimmed := strings.ToLower(strings.TrimSpace(alias))
				if trimmed != "" && !config.IsReservedLabel(trimmed) {
					nodeLabelSet[trimmed] = true
				}
			}
		}
	}

	allReposPollOK := len(in.RepoSnapshots) > 0
	allQueuedJobIDs := make(map[int64]bool)
	eligibleSeen := make(map[int64]bool)
	queuedByRepoClass := make(map[string]map[config.SlotClass]int)

	for repo, snap := range in.RepoSnapshots {
		if !snap.PollOK {
			allReposPollOK = false
			plan.NonLocalQueued += snap.NonLocalQueued
			continue
		}

		nonLocalRuns := make(map[int64]bool)
		if queuedByRepoClass[repo] == nil {
			queuedByRepoClass[repo] = make(map[config.SlotClass]int)
		}

		for _, job := range snap.QueuedJobs {
			if job.Status != "queued" {
				continue
			}
			allQueuedJobIDs[job.ID] = true

			jobRepo := repo
			if job.Repo != "" {
				jobRepo = job.Repo
			}

			cls, matched := matchLocalLabels(in.Config, nodeLabelSet, job.Labels)
			if !matched {
				nonLocalRuns[job.RunID] = true
				continue
			}

			queuedByRepoClass[repo][cls]++
			if queuedByRepoClass[jobRepo] == nil {
				queuedByRepoClass[jobRepo] = make(map[config.SlotClass]int)
			}
			if jobRepo != repo {
				queuedByRepoClass[jobRepo][cls]++
			}

			if eligibleSeen[job.ID] {
				continue
			}
			eligibleSeen[job.ID] = true

			firstSeen, ok := p.State.FirstSeenQueuedAt[job.ID]
			if !ok {
				firstSeen = in.Now
				p.State.FirstSeenQueuedAt[job.ID] = firstSeen
			}
			p.State.firstSeenRepo[job.ID] = repo

			anchor := firstSeen
			if !job.CreatedAt.IsZero() && job.CreatedAt.Before(anchor) {
				anchor = job.CreatedAt
			}

			plan.EligibleQueue = append(plan.EligibleQueue, EligibleJob{
				Repo:   jobRepo,
				Job:    job,
				Class:  cls,
				Anchor: anchor,
			})
		}

		nonLocal := snap.NonLocalQueued
		if len(nonLocalRuns) > nonLocal {
			nonLocal = len(nonLocalRuns)
		}
		plan.NonLocalQueued += nonLocal
	}

	// Prune FirstSeenQueuedAt when the job's repo polled OK and the job is no longer queued.
	for jobID := range p.State.FirstSeenQueuedAt {
		if allQueuedJobIDs[jobID] {
			continue
		}
		repo := p.State.firstSeenRepo[jobID]
		repoOK := false
		if repo != "" {
			if snap, ok := in.RepoSnapshots[repo]; ok && snap.PollOK {
				repoOK = true
			}
		} else if allReposPollOK {
			repoOK = true
		}
		if repoOK {
			delete(p.State.FirstSeenQueuedAt, jobID)
			delete(p.State.firstSeenRepo, jobID)
		}
	}

	// Clear Issued entries absent from both ActivePods and QueuedJobs when polled OK.
	for jobID, entry := range p.State.Issued {
		if activeJobIDs[jobID] || allQueuedJobIDs[jobID] {
			continue
		}
		repoOK := false
		if entry.Repo != "" {
			if snap, ok := in.RepoSnapshots[entry.Repo]; ok && snap.PollOK {
				repoOK = true
			}
		} else if allReposPollOK {
			repoOK = true
		}
		if repoOK {
			delete(p.State.Issued, jobID)
		}
	}

	// Sort eligible jobs deterministically: class priority DESC (mega > big > little),
	// then anchor ASC, Repo ASC, Job.ID ASC.
	sort.Slice(plan.EligibleQueue, func(i, j int) bool {
		a, b := plan.EligibleQueue[i], plan.EligibleQueue[j]
		if pa, pb := classPriority(a.Class), classPriority(b.Class); pa != pb {
			return pa > pb
		}
		if !a.Anchor.Equal(b.Anchor) {
			return a.Anchor.Before(b.Anchor)
		}
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		return a.Job.ID < b.Job.ID
	})

	// Evaluate active pods for BusySince, max_busy_seconds, and cold_quiet reaps.
	bootGrace := time.Duration(in.Config.BootGraceSeconds) * time.Second
	for _, pod := range in.ActivePods {
		snap, ok := in.RepoSnapshots[pod.Repo]
		if !ok || !snap.PollOK {
			if bs, exists := p.State.BusySince[pod.RunnerName]; exists {
				dur := in.Now.Sub(bs)
				if dur < 0 {
					dur = 0
				}
				plan.ActiveBusy[pod.RunnerName] = dur
			}
			continue
		}

		runnerID, runnerBusy := findRunner(snap.Runners, pod.RunnerName)
		if runnerBusy {
			since, exists := p.State.BusySince[pod.RunnerName]
			if !exists {
				since = in.Now
				p.State.BusySince[pod.RunnerName] = since
			}
			dur := in.Now.Sub(since)
			if dur < 0 {
				dur = 0
			}
			plan.ActiveBusy[pod.RunnerName] = dur
			p.State.QuietTicks[pod.Name] = 0

			effClass := pod.JobClass
			if effClass == "" {
				effClass = pod.SlotClass
			}
			maxBusy := in.Config.MaxBusyFor(effClass)
			if maxBusy > 0 && dur >= maxBusy {
				plan.Reaps = append(plan.Reaps, ReapAction{
					PodName:                  pod.Name,
					RunnerName:               pod.RunnerName,
					RunnerID:                 runnerID,
					Repo:                     pod.Repo,
					JobID:                    pod.JobID,
					SlotClass:                pod.SlotClass,
					Reason:                   ReapReasonMaxBusy,
					RequiresDeleteBeforeTerm: false,
				})
			}
			continue
		}

		// Runner is not busy on GitHub.
		delete(p.State.BusySince, pod.RunnerName)

		age := in.Now.Sub(pod.CreatedAt)
		effClass := pod.JobClass
		if effClass == "" {
			effClass = pod.SlotClass
		}
		queuedCount := queuedByRepoClass[pod.Repo][effClass]
		if age >= bootGrace && queuedCount == 0 {
			p.State.QuietTicks[pod.Name]++
			if p.State.QuietTicks[pod.Name] >= in.Config.ColdQuietTicks {
				plan.Reaps = append(plan.Reaps, ReapAction{
					PodName:                  pod.Name,
					RunnerName:               pod.RunnerName,
					RunnerID:                 runnerID,
					Repo:                     pod.Repo,
					JobID:                    pod.JobID,
					SlotClass:                pod.SlotClass,
					Reason:                   ReapReasonColdQuiet,
					RequiresDeleteBeforeTerm: true,
				})
			}
		} else {
			p.State.QuietTicks[pod.Name] = 0
		}
	}

	// Scheduling pass.
	var memAvail *int
	if in.MemoryAvailMB != nil {
		v := *in.MemoryAvailMB
		memAvail = &v
	}

	isTart := in.Config.EffectiveRuntimeProfile() == config.RuntimeTart
	activeCount := len(in.ActivePods)
	claimDelay := time.Duration(in.Config.ClaimDelaySeconds) * time.Second
	stealAfter := time.Duration(in.Config.Slots.Big.StealAfterSeconds) * time.Second
	warnDur := time.Duration(in.Config.MegaDrainWarnSeconds) * time.Second

	setWaiting := func(reason string) {
		if plan.Waiting == "" {
			plan.Waiting = reason
		}
	}

	canAdmitResources := func(spec config.SlotSpec) (string, bool) {
		if in.LoadAvg1m != nil && in.Config.MaxLoadAvg > 0 && *in.LoadAvg1m > in.Config.MaxLoadAvg {
			return "load", false
		}
		if in.Config.PoolMemoryMiB > 0 && activeMemMiB+spec.MemoryMiB > in.Config.PoolMemoryMiB {
			return "memory", false
		}
		if in.Config.PoolCPUs > 0 && activeCPUs+spec.CPUs > in.Config.PoolCPUs {
			return "cpu", false
		}
		if memAvail != nil && (*memAvail-spec.MemoryMiB) < in.Config.MemoryFloorMiB {
			return "memory", false
		}
		return "", true
	}

	admitSpawn := func(item EligibleJob, slotClass, jobClass config.SlotClass, admissionSpec, containerSpec config.SlotSpec) {
		runnerName := p.makeRunnerName(in.Config.HostTag, item.Repo)
		// Keep containerSpec.MemoryMiB at the full class limit to prevent cross-job OOM under label-based dispatch.
		plan.Spawns = append(plan.Spawns, SpawnAction{
			Repo:       item.Repo,
			JobID:      item.Job.ID,
			RunnerName: runnerName,
			SlotClass:  slotClass,
			JobClass:   jobClass,
			CPUs:       containerSpec.CPUs,
			MemoryMiB:  containerSpec.MemoryMiB,
			JobLabels:  slices.Clone(item.Job.Labels),
		})
		p.State.Issued[item.Job.ID] = IssuedEntry{
			RunnerName: runnerName,
			IssuedAt:   in.Now,
			Repo:       item.Repo,
		}
		plan.SlotUsage[slotClass]++
		activeCount++
		activeMemMiB += admissionSpec.MemoryMiB
		activeCPUs += admissionSpec.CPUs
		plan.CommittedMemoryMiB = activeMemMiB
		plan.CommittedCPUs = activeCPUs
		if memAvail != nil {
			*memAvail -= admissionSpec.MemoryMiB
		}
	}

	checkEmptyHostFeasible := func(spec config.SlotSpec) (string, bool) {
		if in.Config.PoolMemoryMiB > 0 && spec.MemoryMiB > in.Config.PoolMemoryMiB {
			return "memory", false
		}
		if in.Config.PoolCPUs > 0 && spec.CPUs > in.Config.PoolCPUs {
			return "cpu", false
		}
		if memAvail != nil && (*memAvail+activeMemMiB-spec.MemoryMiB) < in.Config.MemoryFloorMiB {
			return "memory", false
		}
		return "", true
	}

	engageDrain := func(item EligibleJob) {
		key := fmt.Sprintf("%s:%d/%d", item.Repo, item.Job.RunID, item.Job.ID)
		since, ok := p.State.DrainSince[key]
		if !ok {
			since = in.Now
		}
		clear(p.State.DrainSince)
		p.State.DrainSince[key] = since

		dur := in.Now.Sub(since)
		if dur < 0 {
			dur = 0
		}
		plan.Draining = &DrainState{
			Repo:    item.Repo,
			Ref:     fmt.Sprintf("%d/%d", item.Job.RunID, item.Job.ID),
			Since:   since,
			Seconds: int(dur.Seconds()),
			Overdue: dur >= warnDur,
		}
		plan.Waiting = "draining"
		plan.CommittedMemoryMiB = activeMemMiB
		plan.CommittedCPUs = activeCPUs
	}

	backfillWindowSec := maxActiveRemainingSeconds(in)
	effectiveSlotSpec := func(item EligibleJob, baseSpec config.SlotSpec) config.SlotSpec {
		if in.Profiles == nil || item.Job.Name == "" {
			return baseSpec
		}
		summary, ok := in.Profiles.Lookup(item.Repo, item.Job.Name, in.RunHeadSHAs[item.Job.RunID])
		if !ok || summary.P95MemoryMiB <= 0 {
			return baseSpec
		}
		headroom := in.Config.ProfileMemoryHeadroom
		if headroom <= 1.0 {
			headroom = DefaultProfileMemoryHeadroom
		}
		minMiB := in.Config.ProfileMinMemoryMiB
		if minMiB <= 0 {
			minMiB = DefaultProfileMinMemoryMiB
		}
		est := int(math.Ceil(float64(summary.P95MemoryMiB) * headroom))
		if est < minMiB {
			est = minMiB
		}
		if baseSpec.MemoryMiB > 0 && est > baseSpec.MemoryMiB {
			est = baseSpec.MemoryMiB
		}
		baseSpec.MemoryMiB = est
		return baseSpec
	}

	for _, item := range plan.EligibleQueue {
		if _, alreadyIssued := p.State.Issued[item.Job.ID]; alreadyIssued {
			continue
		}
		if activeJobIDs[item.Job.ID] {
			continue
		}
		if in.Paused {
			setWaiting("paused")
			break
		}
		if claimDelay > 0 && in.Now.Sub(item.Anchor) < claimDelay {
			setWaiting("claim_delay")
			continue
		}

		switch item.Class {
		case config.SlotMega:
			if plan.Draining != nil {
				continue
			}
			if in.Config.Slots.Mega.Count < 1 || plan.SlotUsage[config.SlotMega] >= in.Config.Slots.Mega.Count {
				setWaiting("slots")
				continue
			}

			if activeCount > 0 {
				// Check feasibility before engaging drain barrier to avoid livelock.
				if reason, ok := checkEmptyHostFeasible(in.Config.Slots.Mega); !ok {
					setWaiting(reason)
					continue
				}
				engageDrain(item)
				continue
			}

			if isTart && activeCount >= config.MaxTartConcurrentVMs {
				setWaiting("slots")
				continue
			}

			if reason, ok := canAdmitResources(in.Config.Slots.Mega); !ok {
				setWaiting(reason)
				if reason == "load" {
					return plan
				}
				// Step over mega if memory is insufficient even on an empty host.
				continue
			}
			admitSpawn(item, config.SlotMega, config.SlotMega, in.Config.Slots.Mega, in.Config.Slots.Mega)

		case config.SlotBig:
			if plan.Draining != nil {
				continue
			}
			if plan.SlotUsage[config.SlotBig] >= in.Config.Slots.Big.Count {
				setWaiting("slots")
				continue
			}
			if isTart && activeCount >= config.MaxTartConcurrentVMs {
				setWaiting("slots")
				continue
			}
			if reason, ok := canAdmitResources(in.Config.Slots.Big); !ok {
				if (reason == "memory" || reason == "cpu") && activeCount > 0 {
					// Check feasibility before engaging drain barrier to avoid livelock.
					if infReason, ok := checkEmptyHostFeasible(in.Config.Slots.Big); !ok {
						setWaiting(infReason)
						continue
					}
					engageDrain(item)
					continue
				}
				setWaiting(reason)
				if reason == "load" {
					return plan
				}
				continue
			}
			admitSpawn(item, config.SlotBig, config.SlotBig, in.Config.Slots.Big, in.Config.Slots.Big)

		case config.SlotLittle:
			effectiveSpec := effectiveSlotSpec(item, in.Config.Slots.Little)
			if plan.Draining != nil {
				if isTart && activeCount >= config.MaxTartConcurrentVMs {
					continue
				}
				if in.Profiles != nil && backfillWindowSec > 0 && in.Config.Slots.Little.Count > 0 && plan.SlotUsage[config.SlotLittle] < in.Config.Slots.Little.Count {
					summary, ok := in.Profiles.Lookup(item.Repo, item.Job.Name, in.RunHeadSHAs[item.Job.RunID])
					if ok && summary.P95DurationSeconds > 0 && summary.P95DurationSeconds <= backfillWindowSec {
						if _, ok := canAdmitResources(effectiveSpec); ok {
							admitSpawn(item, config.SlotLittle, config.SlotLittle, effectiveSpec, in.Config.Slots.Little)
						}
					}
				}
				continue
			}
			if isTart && activeCount >= config.MaxTartConcurrentVMs {
				setWaiting("slots")
				continue
			}
			if in.Config.Slots.Little.Count > 0 && plan.SlotUsage[config.SlotLittle] < in.Config.Slots.Little.Count {
				if reason, ok := canAdmitResources(effectiveSpec); !ok {
					setWaiting(reason)
					if reason == "load" {
						return plan
					}
					continue
				}
				admitSpawn(item, config.SlotLittle, config.SlotLittle, effectiveSpec, in.Config.Slots.Little)
				continue
			}

			// Consider big stealing little.
			if plan.SlotUsage[config.SlotBig] < in.Config.Slots.Big.Count {
				if in.Config.Slots.Little.Count == 0 || in.Now.Sub(item.Anchor) >= stealAfter {
					if reason, ok := canAdmitResources(effectiveSpec); !ok {
						setWaiting(reason)
						if reason == "load" {
							return plan
						}
						continue
					}
					admitSpawn(item, config.SlotBig, config.SlotLittle, effectiveSpec, in.Config.Slots.Little)
					continue
				}
			}
			setWaiting("slots")
		}
	}

	if plan.Draining == nil {
		clear(p.State.DrainSince)
	}

	return plan
}

func maxActiveRemainingSeconds(in TickInput) int {
	if in.Profiles == nil {
		return 0
	}
	maxRemaining := 0
	for _, pod := range in.ActivePods {
		if pod.Repo == "" || pod.JobName == "" {
			continue
		}
		summary, ok := in.Profiles.Lookup(pod.Repo, pod.JobName, pod.WorkflowSHA)
		if !ok || summary.P95DurationSeconds <= 0 {
			continue
		}
		elapsed := max(0, int(in.Now.Sub(pod.CreatedAt).Seconds()))
		remaining := summary.P95DurationSeconds - elapsed
		if remaining > maxRemaining {
			maxRemaining = remaining
		}
	}
	return maxRemaining
}

func classPriority(c config.SlotClass) int {
	switch c {
	case config.SlotMega:
		return 3
	case config.SlotBig:
		return 2
	case config.SlotLittle:
		return 1
	default:
		return 0
	}
}

func matchLocalLabels(cfg config.Config, nodeLabelSet map[string]bool, labels []string) (config.SlotClass, bool) {
	if len(labels) == 0 {
		return "", false
	}
	hasSelfHosted := false
	var resolvedClass config.SlotClass
	classCount := 0
	for _, lbl := range labels {
		lower := strings.ToLower(lbl)
		if !nodeLabelSet[lower] {
			return "", false
		}
		if lower == "self-hosted" {
			hasSelfHosted = true
		}
		if cls, ok := resolveLabelInsensitive(cfg, lbl); ok {
			spec, specOK := cfg.SlotSpecFor(cls)
			enabled := specOK && spec.Count > 0
			if cls == config.SlotLittle && cfg.Slots.Big.Count > 0 {
				enabled = true
			}
			if !enabled {
				return "", false
			}
			resolvedClass = cls
			classCount++
			if classCount > 1 {
				return "", false
			}
		}
	}
	if classCount == 1 {
		return resolvedClass, true
	}
	if classCount == 0 && hasSelfHosted && cfg.Slots.Big.Count > 0 {
		return config.SlotBig, true
	}
	return "", false
}

func resolveLabelInsensitive(cfg config.Config, label string) (config.SlotClass, bool) {
	lower := strings.ToLower(label)
	switch lower {
	case string(config.SlotLittle):
		return config.SlotLittle, true
	case string(config.SlotBig):
		return config.SlotBig, true
	case string(config.SlotMega):
		return config.SlotMega, true
	}
	if config.IsReservedLabel(lower) {
		return "", false
	}
	if cls, ok := cfg.ResolveLabel(label); ok {
		return cls, true
	}
	if len(cfg.LabelAliases) == 0 {
		return "", false
	}
	aliases := make([]string, 0, len(cfg.LabelAliases))
	for alias := range cfg.LabelAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		if strings.ToLower(strings.TrimSpace(alias)) == lower {
			target := cfg.LabelAliases[alias]
			if _, ok := cfg.SlotSpecFor(target); ok {
				return target, true
			}
			return "", false
		}
	}
	return "", false
}

func podMemoryMiB(cfg config.Config, pod PodState) int {
	cls := pod.JobClass
	if cls == "" {
		cls = pod.SlotClass
	}
	if spec, ok := cfg.SlotSpecFor(cls); ok && spec.MemoryMiB > 0 {
		return spec.MemoryMiB
	}
	if spec, ok := cfg.SlotSpecFor(pod.SlotClass); ok && spec.MemoryMiB > 0 {
		return spec.MemoryMiB
	}
	return 0
}

func podCPUs(cfg config.Config, pod PodState) int {
	cls := pod.JobClass
	if cls == "" {
		cls = pod.SlotClass
	}
	if spec, ok := cfg.SlotSpecFor(cls); ok && spec.CPUs > 0 {
		return spec.CPUs
	}
	if spec, ok := cfg.SlotSpecFor(pod.SlotClass); ok && spec.CPUs > 0 {
		return spec.CPUs
	}
	return 0
}

func findRunner(runners []forge.Runner, runnerName string) (int64, bool) {
	for _, r := range runners {
		if r.Name == runnerName {
			return r.ID, r.Busy
		}
	}
	return 0, false
}

func (p *Planner) makeRunnerName(hostTag, repo string) string {
	repoSlug := sanitizeName(strings.ReplaceAll(repo, "/", "-"))
	tag := sanitizeName(hostTag)

	prefix := repoSlug
	if tag != "" {
		prefix = tag + "-" + repoSlug
	}
	prefix = strings.TrimLeft(prefix, "-.")
	if prefix == "" {
		prefix = "runner"
	}

	id := sanitizeName(p.newID())
	if len(id) > uuid8Len {
		id = id[:uuid8Len]
	}
	if id == "" {
		id = randomUUID8()
	}

	maxPrefix := maxRunnerNameLen - 1 - len(id)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-.")
		if prefix == "" {
			prefix = "r"
		}
	}
	return prefix + "-" + id
}

func sanitizeName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func randomUUID8() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(buf[:])
}
