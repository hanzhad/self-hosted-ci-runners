package scheduler

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/profiles"
)

func testConfig() config.Config {
	cfg := config.DefaultConfig()
	cfg.HostTag = "box1"
	cfg.Repos = []string{"org/alpha", "org/beta"}
	cfg.Slots.Little = config.SlotSpec{Count: 1, CPUs: 2, MemoryMiB: 4096, MaxBusySeconds: 1800}
	cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700, StealAfterSeconds: 30}
	cfg.Slots.Mega = config.SlotSpec{Count: 0, CPUs: 8, MemoryMiB: 16384, MaxBusySeconds: 21600}
	cfg.MemoryFloorMiB = 2048
	cfg.MaxLoadAvg = 8.0
	cfg.BootGraceSeconds = 90
	cfg.ColdQuietTicks = 3
	cfg.MegaDrainWarnSeconds = 1800
	cfg.MaxBusySeconds = 2700
	return cfg
}

func seqIDGen() func() string {
	n := 0
	return func() string {
		n++
		return fmt.Sprintf("%08x", n)
	}
}

func intPtr(v int) *int           { return &v }
func floatPtr(v float64) *float64 { return &v }

func TestLabelMatchingAndVerbatimPreservation(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Big.Count = 4
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	job1Labels := []string{"self-hosted", "Linux", "big"}
	p := NewPlanner(WithIDGenerator(seqIDGen()))
	plan := p.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: intPtr(65536),
		LoadAvg1m:     floatPtr(1.0),
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {
				PollOK: true,
				QueuedJobs: []forge.WorkflowJob{
					// Valid big job: preserves original labels verbatim.
					{ID: 1, RunID: 10, Repo: "org/alpha", Status: "queued", Labels: job1Labels, CreatedAt: t0},
					// Case-insensitive ("linux", "BIG") -> local big, preserves verbatim labels.
					{ID: 2, RunID: 11, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted", "linux", "BIG"}, CreatedAt: t0},
					// Two slot class labels ("big" + "little") -> rejected.
					{ID: 3, RunID: 12, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted", "Linux", "big", "little"}, CreatedAt: t0},
					// Zero slot class labels with self-hosted -> defaults to big, preserves verbatim labels.
					{ID: 4, RunID: 13, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted", "Linux"}, CreatedAt: t0},
					// Disabled mega class -> rejected when Slots.Mega.Count == 0.
					{ID: 5, RunID: 14, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0},
					// Unknown extra label -> rejected.
					{ID: 6, RunID: 15, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted", "Linux", "big", "gpu"}, CreatedAt: t0},
					// Bare OS/host_tag without self-hosted or slot class -> rejected.
					{ID: 7, RunID: 16, Repo: "org/alpha", Status: "queued", Labels: []string{"Linux"}, CreatedAt: t0},
					{ID: 8, RunID: 17, Repo: "org/alpha", Status: "queued", Labels: []string{"box1"}, CreatedAt: t0},
					// Standard GitHub-hosted labels -> rejected.
					{ID: 9, RunID: 18, Repo: "org/alpha", Status: "queued", Labels: []string{"ubuntu-latest"}, CreatedAt: t0},
					{ID: 10, RunID: 19, Repo: "org/alpha", Status: "queued", Labels: []string{"macos-latest"}, CreatedAt: t0},
					// Completed sibling job -> ignored (neither spawned nor counted in NonLocalQueued).
					{ID: 11, RunID: 10, Repo: "org/alpha", Status: "completed", Labels: []string{"ubuntu-latest"}, CreatedAt: t0},
				},
			},
		},
	})

	if len(plan.Spawns) != 3 {
		t.Fatalf("expected 3 spawns, got %d: %+v", len(plan.Spawns), plan.Spawns)
	}
	wantByID := map[int64][]string{
		1: {"self-hosted", "Linux", "big"},
		2: {"self-hosted", "linux", "BIG"},
		4: {"self-hosted", "Linux"},
	}
	for _, sp := range plan.Spawns {
		wantLabels, ok := wantByID[sp.JobID]
		if !ok {
			t.Fatalf("unexpected spawned job %d: %+v", sp.JobID, sp)
		}
		if sp.SlotClass != config.SlotBig || sp.JobClass != config.SlotBig {
			t.Fatalf("job %d: expected big/big, got %s/%s", sp.JobID, sp.SlotClass, sp.JobClass)
		}
		if !slices.Equal(sp.JobLabels, wantLabels) {
			t.Fatalf("job %d: JobLabels = %v, want %v", sp.JobID, sp.JobLabels, wantLabels)
		}
	}
	// Mutating original job labels must not affect SpawnAction.JobLabels.
	job1Labels[0] = "mutated"
	if plan.Spawns[0].JobLabels[0] != "self-hosted" {
		t.Fatalf("mutating input labels affected SpawnAction.JobLabels: %v", plan.Spawns[0].JobLabels)
	}
	if plan.NonLocalQueued != 7 {
		t.Fatalf("NonLocalQueued = %d, want 7 (runs 12,14..19; completed job in run 10 excluded)", plan.NonLocalQueued)
	}
}

func TestCrossRepoDeterministicOrderingAndFirstSeenPruning(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Little.Count = 4
	cfg.Slots.Big.Count = 4
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	p := NewPlanner(WithIDGenerator(seqIDGen()))

	// First tick: jobs 20 and 30 have equal CreatedAt; tie-break by Repo ASC then Job.ID ASC.
	// Job 10 has earlier CreatedAt, so it comes first.
	plan := p.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: intPtr(65536),
		LoadAvg1m:     floatPtr(1.0),
		Paused:        true, // Keep jobs queued without spawning so we inspect ordering & FirstSeenQueuedAt.
		RepoSnapshots: map[string]RepoSnapshot{
			"org/beta": {
				PollOK: true,
				QueuedJobs: []forge.WorkflowJob{
					{ID: 30, RunID: 1, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-10 * time.Second)},
					{ID: 20, RunID: 2, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-10 * time.Second)},
				},
			},
			"org/alpha": {
				PollOK: true,
				QueuedJobs: []forge.WorkflowJob{
					{ID: 40, RunID: 3, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-10 * time.Second)},
					{ID: 10, RunID: 4, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-30 * time.Second)},
				},
			},
		},
	})

	if len(plan.Spawns) != 0 {
		t.Fatalf("expected 0 spawns when paused, got %d", len(plan.Spawns))
	}
	if len(plan.EligibleQueue) != 4 {
		t.Fatalf("expected 4 eligible jobs, got %d", len(plan.EligibleQueue))
	}
	gotOrder := []int64{
		plan.EligibleQueue[0].Job.ID,
		plan.EligibleQueue[1].Job.ID,
		plan.EligibleQueue[2].Job.ID,
		plan.EligibleQueue[3].Job.ID,
	}
	wantOrder := []int64{10, 40, 20, 30}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("order = %v, want %v", gotOrder, wantOrder)
	}

	// Next tick: org/alpha PollOK=false (must preserve FirstSeenQueuedAt for 10, 40),
	// org/beta PollOK=true with job 30 removed (must prune 30, keep 20).
	p.PlanTick(TickInput{
		Now:    t0.Add(20 * time.Second),
		Config: cfg,
		Paused: true,
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: false},
			"org/beta": {
				PollOK: true,
				QueuedJobs: []forge.WorkflowJob{
					{ID: 20, RunID: 2, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-10 * time.Second)},
				},
			},
		},
	})

	if _, ok := p.State.FirstSeenQueuedAt[30]; ok {
		t.Fatalf("expected FirstSeenQueuedAt[30] to be pruned")
	}
	for _, id := range []int64{10, 20, 40} {
		if _, ok := p.State.FirstSeenQueuedAt[id]; !ok {
			t.Fatalf("expected FirstSeenQueuedAt[%d] to be preserved", id)
		}
	}
}

func TestRunnerNameLengthLimit(t *testing.T) {
	cfg := testConfig()
	cfg.HostTag = strings.Repeat("host-tag-segment-", 4)
	longRepo := strings.Repeat("owner", 6) + "/" + strings.Repeat("repository-name", 4)
	cfg.Repos = []string{longRepo}
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	p := NewPlanner(WithIDGenerator(seqIDGen()))
	plan := p.PlanTick(TickInput{
		Now:    t0,
		Config: cfg,
		RepoSnapshots: map[string]RepoSnapshot{
			longRepo: {
				PollOK: true,
				QueuedJobs: []forge.WorkflowJob{
					{ID: 99, RunID: 1, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0},
				},
			},
		},
	})

	if len(plan.Spawns) != 1 {
		t.Fatalf("expected 1 spawn, got %d", len(plan.Spawns))
	}
	name := plan.Spawns[0].RunnerName
	if len(name) > 64 || len(name) == 0 {
		t.Fatalf("RunnerName length = %d (%q), want 1..64", len(name), name)
	}
	if !strings.HasSuffix(name, "-00000001") {
		t.Fatalf("RunnerName %q missing expected -<uuid8> suffix", name)
	}
}

func TestIssuedDeduplicationAndCleanup(t *testing.T) {
	cfg := testConfig()
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	p := NewPlanner(WithIDGenerator(seqIDGen()))

	job := forge.WorkflowJob{ID: 500, RunID: 50, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0}

	// Tick 1: job 500 spawns and enters Issued.
	plan1 := p.PlanTick(TickInput{
		Now:    t0,
		Config: cfg,
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
		},
	})
	if len(plan1.Spawns) != 1 {
		t.Fatalf("tick 1: expected 1 spawn, got %d", len(plan1.Spawns))
	}

	// Tick 2: job 500 is still queued on GitHub and not yet in ActivePods -> must NOT double-spawn.
	plan2 := p.PlanTick(TickInput{
		Now:    t0.Add(10 * time.Second),
		Config: cfg,
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
		},
	})
	if len(plan2.Spawns) != 0 {
		t.Fatalf("tick 2: expected 0 spawns while Issued, got %d", len(plan2.Spawns))
	}

	// Tick 3: pod appears in ActivePods; PollOK=false must keep Issued.
	pod := PodState{Name: plan1.Spawns[0].RunnerName, RunnerName: plan1.Spawns[0].RunnerName, Repo: "org/alpha", JobID: 500, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0}
	p.PlanTick(TickInput{
		Now:        t0.Add(20 * time.Second),
		Config:     cfg,
		ActivePods: []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: false},
		},
	})
	if _, ok := p.State.Issued[500]; !ok {
		t.Fatalf("expected Issued[500] preserved while pod is active")
	}

	// Tick 4: pod exits ActivePods (even with PollOK=false) -> Issued[500] cleared.
	p.PlanTick(TickInput{
		Now:        t0.Add(40 * time.Second),
		Config:     cfg,
		ActivePods: nil,
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: false},
		},
	})
	if _, ok := p.State.Issued[500]; ok {
		t.Fatalf("expected Issued[500] cleared when pod exited ActivePods")
	}

	// Tick 5: Issued entry never reached ActivePods; PollOK=false keeps it, PollOK=true clears it when absent.
	p.State.Issued[600] = IssuedEntry{RunnerName: "r-600", IssuedAt: t0, Repo: "org/alpha"}
	p.PlanTick(TickInput{
		Now:    t0.Add(50 * time.Second),
		Config: cfg,
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: false},
		},
	})
	if _, ok := p.State.Issued[600]; !ok {
		t.Fatalf("expected Issued[600] preserved when PollOK == false")
	}
	p.PlanTick(TickInput{
		Now:    t0.Add(60 * time.Second),
		Config: cfg,
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: true, QueuedJobs: nil},
		},
	})
	if _, ok := p.State.Issued[600]; ok {
		t.Fatalf("expected Issued[600] cleared when PollOK == true and absent")
	}
}

func TestMemoryAndLoadAdmissionAndNilHandling(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Little.Count = 2
	cfg.Slots.Big.Count = 2
	cfg.MemoryFloorMiB = 2048
	cfg.MaxLoadAvg = 4.0
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	jobs := []forge.WorkflowJob{
		{ID: 1, RunID: 1, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0},
		{ID: 2, RunID: 2, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0.Add(time.Second)},
		{ID: 3, RunID: 3, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(2 * time.Second)},
	}

	// High load rejects all spawns.
	p1 := NewPlanner(WithIDGenerator(seqIDGen()))
	planLoad := p1.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: intPtr(32000),
		LoadAvg1m:     floatPtr(4.5),
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs}},
	})
	if len(planLoad.Spawns) != 0 || planLoad.Waiting != "load" {
		t.Fatalf("high load: spawns=%d waiting=%q, want 0 and load", len(planLoad.Spawns), planLoad.Waiting)
	}

	// In-tick memory decrement: 15000 MiB available, floor 2048 -> usable 12952 MiB.
	// Job 1 (big 8192) spawns -> 15000 - 8192 = 6808 remaining.
	// Job 2 (big 8192) is blocked by MemoryFloorMiB (6808 - 8192 < 2048),
	// yet feasible on an empty host (6808 + 8192 - 8192 = 6808 >= 2048).
	// Unconditional big drain engages so job 3 (little) is not admitted.
	p2 := NewPlanner(WithIDGenerator(seqIDGen()))
	mem := 15000
	planMem := p2.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: &mem,
		LoadAvg1m:     floatPtr(2.0),
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs}},
	})
	if len(planMem.Spawns) != 1 || planMem.Spawns[0].JobID != 1 {
		t.Fatalf("memory admission with big drain: got %+v, want only job 1", planMem.Spawns)
	}
	if planMem.Draining == nil || planMem.Draining.Ref != "2/2" || planMem.Waiting != "draining" {
		t.Fatalf("memory admission with big drain: Draining=%+v Waiting=%q, want ref 2/2 and draining", planMem.Draining, planMem.Waiting)
	}
	if mem != 15000 {
		t.Fatalf("caller MemoryAvailMB mutated to %d", mem)
	}

	// Nil MemoryAvailMB and nil LoadAvg1m skip checks and admit all.
	p3 := NewPlanner(WithIDGenerator(seqIDGen()))
	planNil := p3.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: nil,
		LoadAvg1m:     nil,
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs}},
	})
	if len(planNil.Spawns) != 3 {
		t.Fatalf("nil sysinfo: got %d spawns, want 3", len(planNil.Spawns))
	}
}

func TestMegaDrainBarrierAndInfeasibleLivelockEscape(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Mega.Count = 1
	cfg.Slots.Mega.MemoryMiB = 16384
	cfg.Slots.Big.Count = 2
	cfg.Slots.Little.Count = 2
	cfg.MemoryFloorMiB = 2048
	cfg.MegaDrainWarnSeconds = 1800
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	megaJob := forge.WorkflowJob{ID: 100, RunID: 77, Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0}
	littleBehind := forge.WorkflowJob{ID: 101, RunID: 78, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)}
	runningBig := PodState{Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 50, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0.Add(-1 * time.Minute)}

	// Case 1: Feasible mega drain (12000 + 8192 - 16384 = 3808 >= 2048) with active pod -> engages drain and blocks littleBehind.
	p := NewPlanner(WithIDGenerator(seqIDGen()))
	plan1 := p.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: intPtr(12000),
		ActivePods:    []PodState{runningBig},
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob, littleBehind}}},
	})
	if len(plan1.Spawns) != 0 {
		t.Fatalf("expected 0 spawns during drain, got %d", len(plan1.Spawns))
	}
	if plan1.Draining == nil || plan1.Draining.Ref != "77/100" || plan1.Draining.Overdue {
		t.Fatalf("unexpected Draining state: %+v", plan1.Draining)
	}

	// Past MegaDrainWarnSeconds -> Overdue == true.
	plan2 := p.PlanTick(TickInput{
		Now:           t0.Add(1800 * time.Second),
		Config:        cfg,
		MemoryAvailMB: intPtr(12000),
		ActivePods:    []PodState{runningBig},
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob, littleBehind}}},
	})
	if plan2.Draining == nil || !plan2.Draining.Overdue || plan2.Draining.Seconds != 1800 {
		t.Fatalf("expected overdue drain at 1800s, got %+v", plan2.Draining)
	}

	// Once ActivePods empties -> mega spawns and Draining clears.
	plan3 := p.PlanTick(TickInput{
		Now:           t0.Add(1820 * time.Second),
		Config:        cfg,
		MemoryAvailMB: intPtr(20000),
		ActivePods:    nil,
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob}}},
	})
	if plan3.Draining != nil {
		t.Fatalf("expected Draining nil once host drained, got %+v", plan3.Draining)
	}
	if len(plan3.Spawns) != 1 || plan3.Spawns[0].JobID != 100 || plan3.Spawns[0].SlotClass != config.SlotMega {
		t.Fatalf("expected mega job 100 to spawn, got %+v", plan3.Spawns)
	}

	// Case 2: Infeasible mega (9000 + 8192 - 16384 = 808 < 2048) -> step over mega without livelock so littleBehind spawns.
	pInfeasible := NewPlanner(WithIDGenerator(seqIDGen()))
	plan4 := pInfeasible.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: intPtr(9000),
		ActivePods:    []PodState{runningBig},
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob, littleBehind}}},
	})
	if plan4.Draining != nil {
		t.Fatalf("expected no drain barrier when mega is infeasible, got %+v", plan4.Draining)
	}
	if len(plan4.Spawns) != 1 || plan4.Spawns[0].JobID != 101 {
		t.Fatalf("expected littleBehind (101) to step past infeasible mega, got %+v", plan4.Spawns)
	}
}

func TestBigStealsLittleAfterStealAfterAndImmediateWhenZeroLittleSlots(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Little.Count = 1
	cfg.Slots.Big.Count = 1
	cfg.Slots.Big.StealAfterSeconds = 30
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	littlePod := PodState{Name: "little-1", RunnerName: "little-1", Repo: "org/alpha", JobID: 1, SlotClass: config.SlotLittle, JobClass: config.SlotLittle, CreatedAt: t0}
	queuedLittle := forge.WorkflowJob{ID: 2, RunID: 2, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0}

	p := NewPlanner(WithIDGenerator(seqIDGen()))

	// At t0 + 10s (< 30s): little slot busy, big slot free, steal_after not elapsed -> do NOT steal.
	planBefore := p.PlanTick(TickInput{
		Now:           t0.Add(10 * time.Second),
		Config:        cfg,
		ActivePods:    []PodState{littlePod},
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{queuedLittle}}},
	})
	if len(planBefore.Spawns) != 0 {
		t.Fatalf("expected 0 spawns before steal_after, got %+v", planBefore.Spawns)
	}

	// At t0 + 30s (>= 30s): big steals little with Little CPUs/MemoryMiB and verbatim labels.
	planSteal := p.PlanTick(TickInput{
		Now:           t0.Add(30 * time.Second),
		Config:        cfg,
		ActivePods:    []PodState{littlePod},
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{queuedLittle}}},
	})
	if len(planSteal.Spawns) != 1 {
		t.Fatalf("expected 1 steal spawn, got %d", len(planSteal.Spawns))
	}
	sp := planSteal.Spawns[0]
	if sp.SlotClass != config.SlotBig || sp.JobClass != config.SlotLittle {
		t.Fatalf("expected SlotClass=big JobClass=little, got %s/%s", sp.SlotClass, sp.JobClass)
	}
	if sp.CPUs != cfg.Slots.Little.CPUs || sp.MemoryMiB != cfg.Slots.Little.MemoryMiB {
		t.Fatalf("expected little limits (%d/%d), got %d/%d", cfg.Slots.Little.CPUs, cfg.Slots.Little.MemoryMiB, sp.CPUs, sp.MemoryMiB)
	}
	if !slices.Equal(sp.JobLabels, []string{"self-hosted", "Linux", "little"}) {
		t.Fatalf("JobLabels not preserved: %v", sp.JobLabels)
	}

	// When Slots.Little.Count == 0, big steals immediately at t0.
	cfgZero := cfg
	cfgZero.Slots.Little.Count = 0
	pZero := NewPlanner(WithIDGenerator(seqIDGen()))
	planZero := pZero.PlanTick(TickInput{
		Now:           t0,
		Config:        cfgZero,
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{queuedLittle}}},
	})
	if len(planZero.Spawns) != 1 || planZero.Spawns[0].SlotClass != config.SlotBig || planZero.Spawns[0].JobClass != config.SlotLittle {
		t.Fatalf("expected immediate big-steals-little when Little.Count==0, got %+v", planZero.Spawns)
	}
}

func TestMaxBusyAndPollOKFalseSafety(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Little.MaxBusySeconds = 100
	cfg.Slots.Big.MaxBusySeconds = 200
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// A big slot running a stolen little job uses Little's MaxBusySeconds (100s).
	pod := PodState{
		Name:       "pod-stolen",
		RunnerName: "pod-stolen",
		Repo:       "org/alpha",
		JobID:      77,
		SlotClass:  config.SlotBig,
		JobClass:   config.SlotLittle,
		CreatedAt:  t0,
	}

	p := NewPlanner(WithIDGenerator(seqIDGen()))

	// Tick 1: first seen busy at t0.
	p.PlanTick(TickInput{
		Now:        t0,
		Config:     cfg,
		ActivePods: []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: true, Runners: []forge.Runner{{ID: 901, Name: "pod-stolen", Busy: true}}},
		},
	})
	if _, ok := p.State.BusySince["pod-stolen"]; !ok {
		t.Fatalf("expected BusySince set on first busy observation")
	}

	// Tick 2: PollOK == false at t0 + 50s -> BusySince must be preserved!
	p.State.QuietTicks["pod-stolen"] = 2
	planFail := p.PlanTick(TickInput{
		Now:           t0.Add(50 * time.Second),
		Config:        cfg,
		ActivePods:    []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: false}},
	})
	if len(planFail.Reaps) != 0 {
		t.Fatalf("expected 0 reaps on PollOK == false, got %+v", planFail.Reaps)
	}
	if _, ok := p.State.BusySince["pod-stolen"]; !ok {
		t.Fatalf("expected BusySince preserved when PollOK == false")
	}
	if p.State.QuietTicks["pod-stolen"] != 2 {
		t.Fatalf("expected QuietTicks preserved when PollOK == false, got %d", p.State.QuietTicks["pod-stolen"])
	}

	// Tick 3: PollOK == true at t0 + 100s -> exceeds Little's MaxBusySeconds (100s) -> max_busy_seconds reap!
	planReap := p.PlanTick(TickInput{
		Now:        t0.Add(100 * time.Second),
		Config:     cfg,
		ActivePods: []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: true, Runners: []forge.Runner{{ID: 901, Name: "pod-stolen", Busy: true}}},
		},
	})
	if len(planReap.Reaps) != 1 {
		t.Fatalf("expected 1 reap at max_busy_seconds, got %+v", planReap.Reaps)
	}
	r := planReap.Reaps[0]
	if r.Reason != ReapReasonMaxBusy || r.RequiresDeleteBeforeTerm {
		t.Fatalf("unexpected reap action: %+v", r)
	}

	// If runner becomes idle before timeout, BusySince clears.
	p.PlanTick(TickInput{
		Now:        t0.Add(110 * time.Second),
		Config:     cfg,
		ActivePods: []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: true, Runners: []forge.Runner{{ID: 901, Name: "pod-stolen", Busy: false}}},
		},
	})
	if _, ok := p.State.BusySince["pod-stolen"]; ok {
		t.Fatalf("expected BusySince cleared when Runner.Busy == false")
	}
}

func TestColdQuietBootGraceAndPausedReapContinuation(t *testing.T) {
	cfg := testConfig()
	cfg.BootGraceSeconds = 90
	cfg.ColdQuietTicks = 3
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	pod := PodState{
		Name:       "cold-pod",
		RunnerName: "cold-pod",
		Repo:       "org/alpha",
		JobID:      12,
		SlotClass:  config.SlotBig,
		JobClass:   config.SlotBig,
		CreatedAt:  t0,
	}

	p := NewPlanner(WithIDGenerator(seqIDGen()))

	// During boot_grace (t0 + 60s < 90s): QuietTicks remains 0.
	p.PlanTick(TickInput{
		Now:           t0.Add(60 * time.Second),
		Config:        cfg,
		ActivePods:    []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true}},
	})
	if p.State.QuietTicks["cold-pod"] != 0 {
		t.Fatalf("expected QuietTicks=0 during boot_grace, got %d", p.State.QuietTicks["cold-pod"])
	}

	// Past boot_grace: 2 quiet ticks, then a queued big job resets QuietTicks to 0.
	p.PlanTick(TickInput{Now: t0.Add(90 * time.Second), Config: cfg, ActivePods: []PodState{pod}, RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true}}})
	p.PlanTick(TickInput{Now: t0.Add(110 * time.Second), Config: cfg, ActivePods: []PodState{pod}, RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true}}})
	if p.State.QuietTicks["cold-pod"] != 2 {
		t.Fatalf("expected QuietTicks=2, got %d", p.State.QuietTicks["cold-pod"])
	}

	p.PlanTick(TickInput{
		Now:        t0.Add(130 * time.Second),
		Config:     cfg,
		ActivePods: []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {
				PollOK:     true,
				QueuedJobs: []forge.WorkflowJob{{ID: 88, RunID: 8, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0}},
			},
		},
	})
	if p.State.QuietTicks["cold-pod"] != 0 {
		t.Fatalf("expected QuietTicks reset when queued job exists for (repo, slotClass)")
	}

	// 3 consecutive quiet ticks while Paused == true -> still reaps, 0 spawns, RunnerID == 0 fallback allowed.
	p.PlanTick(TickInput{Now: t0.Add(150 * time.Second), Config: cfg, Paused: true, ActivePods: []PodState{pod}, RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true}}})
	p.PlanTick(TickInput{Now: t0.Add(170 * time.Second), Config: cfg, Paused: true, ActivePods: []PodState{pod}, RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true}}})
	plan3 := p.PlanTick(TickInput{Now: t0.Add(190 * time.Second), Config: cfg, Paused: true, ActivePods: []PodState{pod}, RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true}}})

	if len(plan3.Spawns) != 0 {
		t.Fatalf("expected 0 spawns while paused, got %d", len(plan3.Spawns))
	}
	if len(plan3.Reaps) != 1 {
		t.Fatalf("expected 1 cold_quiet reap, got %+v", plan3.Reaps)
	}
	r := plan3.Reaps[0]
	if r.Reason != ReapReasonColdQuiet || !r.RequiresDeleteBeforeTerm || r.RunnerID != 0 {
		t.Fatalf("unexpected cold_quiet reap: %+v", r)
	}
}

func TestColdQuietUsesEffectiveJobClassForStolenLittlePod(t *testing.T) {
	cfg := testConfig()
	cfg.BootGraceSeconds = 90
	cfg.ColdQuietTicks = 1
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	pod := PodState{
		Name:       "stolen-pod",
		RunnerName: "stolen-pod",
		Repo:       "org/alpha",
		JobID:      21,
		SlotClass:  config.SlotBig,
		JobClass:   config.SlotLittle,
		CreatedAt:  t0,
	}

	p := NewPlanner(WithIDGenerator(seqIDGen()))
	plan := p.PlanTick(TickInput{
		Now:           t0.Add(120 * time.Second),
		Config:        cfg,
		MemoryAvailMB: intPtr(32768),
		LoadAvg1m:     floatPtr(1.0),
		ActivePods:    []PodState{pod},
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {
				PollOK:  true,
				Runners: []forge.Runner{{ID: 501, Name: "stolen-pod", Busy: false}},
				QueuedJobs: []forge.WorkflowJob{
					{ID: 99, RunID: 9, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0},
				},
			},
		},
	})

	if len(plan.Reaps) != 0 {
		t.Fatalf("expected 0 cold_quiet reaps when little job is queued, got %+v", plan.Reaps)
	}
	if p.State.QuietTicks[pod.Name] != 0 {
		t.Fatalf("expected QuietTicks[%q] == 0, got %d", pod.Name, p.State.QuietTicks[pod.Name])
	}
}

func TestRoutingDefaultSelfHostedHostTagAndCaseInsensitive(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

	hostArch := ""
	wrongArch := ""
	switch runtime.GOARCH {
	case "amd64":
		hostArch = "X64"
		wrongArch = "arm64"
	case "arm64":
		hostArch = "ARM64"
		wrongArch = "x64"
	}

	t.Run("PlanTick routes self-hosted, host_tag, slot classes, combinations, aliases, and OS/arch", func(t *testing.T) {
		cfg := testConfig()
		cfg.HostTag = "VPS"
		cfg.Slots.Little.Count = 2
		cfg.Slots.Big.Count = 10
		cfg.Slots.Mega.Count = 1
		cfg.LabelAliases = map[string]config.SlotClass{
			"Fast-Small": config.SlotLittle,
		}

		jobs := []forge.WorkflowJob{
			{ID: 1, RunID: 1, Status: "queued", Labels: []string{"self-hosted"}, CreatedAt: t0},
			{ID: 2, RunID: 2, Status: "queued", Labels: []string{"SELF-HOSTED"}, CreatedAt: t0},
			{ID: 3, RunID: 3, Status: "queued", Labels: []string{"self-hosted", "vps"}, CreatedAt: t0},
			{ID: 4, RunID: 4, Status: "queued", Labels: []string{"self-hosted", "VPS"}, CreatedAt: t0},
			{ID: 5, RunID: 5, Status: "queued", Labels: []string{"little"}, CreatedAt: t0},
			{ID: 6, RunID: 6, Status: "queued", Labels: []string{"big"}, CreatedAt: t0},
			{ID: 7, RunID: 7, Status: "queued", Labels: []string{"self-hosted", "vps", "mega"}, CreatedAt: t0},
			{ID: 8, RunID: 8, Status: "queued", Labels: []string{"self-hosted", "vps", "fast-small"}, CreatedAt: t0},
			// Non-local jobs below.
			{ID: 9, RunID: 9, Status: "queued", Labels: []string{"self-hosted", "pc"}, CreatedAt: t0},
			{ID: 10, RunID: 10, Status: "queued", Labels: []string{"ubuntu-latest"}, CreatedAt: t0},
			{ID: 11, RunID: 11, Status: "queued", Labels: []string{"macos-latest"}, CreatedAt: t0},
			{ID: 12, RunID: 12, Status: "queued", Labels: []string{"self-hosted", "unknown-label"}, CreatedAt: t0},
			{ID: 13, RunID: 13, Status: "queued", Labels: []string{"vps"}, CreatedAt: t0},
			{ID: 14, RunID: 14, Status: "queued", Labels: []string{}, CreatedAt: t0},
		}
		if hostArch != "" {
			jobs = append(jobs,
				forge.WorkflowJob{ID: 15, RunID: 15, Status: "queued", Labels: []string{"self-hosted", "Linux", hostArch}, CreatedAt: t0},
				forge.WorkflowJob{ID: 16, RunID: 16, Status: "queued", Labels: []string{"self-hosted", "linux", strings.ToLower(hostArch)}, CreatedAt: t0},
				forge.WorkflowJob{ID: 17, RunID: 17, Status: "queued", Labels: []string{"self-hosted", "linux", wrongArch}, CreatedAt: t0},
			)
		}

		// Check little and alias first when mega is also queued by running two passes:
		// First without mega (job 7) so big/little jobs all spawn in one tick.
		var nonMegaJobs []forge.WorkflowJob
		for _, j := range jobs {
			if j.ID != 7 {
				nonMegaJobs = append(nonMegaJobs, j)
			}
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: nil,
			LoadAvg1m:     nil,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: nonMegaJobs},
			},
		})

		wantJobClass := map[int64]config.SlotClass{
			1: config.SlotBig,
			2: config.SlotBig,
			3: config.SlotBig,
			4: config.SlotBig,
			5: config.SlotLittle,
			6: config.SlotBig,
			8: config.SlotLittle,
		}
		if hostArch != "" {
			wantJobClass[15] = config.SlotBig
			wantJobClass[16] = config.SlotBig
		}

		if len(plan.Spawns) != len(wantJobClass) {
			t.Fatalf("got %d spawns, want %d: %+v", len(plan.Spawns), len(wantJobClass), plan.Spawns)
		}
		for _, sp := range plan.Spawns {
			wantCls, ok := wantJobClass[sp.JobID]
			if !ok {
				t.Fatalf("unexpected spawned job %d", sp.JobID)
			}
			if sp.JobClass != wantCls {
				t.Fatalf("job %d: JobClass = %s, want %s", sp.JobID, sp.JobClass, wantCls)
			}
		}

		wantNonLocal := 6
		if wrongArch != "" {
			wantNonLocal = 7
		}
		if plan.NonLocalQueued != wantNonLocal {
			t.Fatalf("NonLocalQueued = %d, want %d", plan.NonLocalQueued, wantNonLocal)
		}

		// Verify [self-hosted, vps, mega] routes to mega on an empty host.
		pMega := NewPlanner(WithIDGenerator(seqIDGen()))
		planMega := pMega.PlanTick(TickInput{
			Now:    t0,
			Config: cfg,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{jobs[6]}},
			},
		})
		if len(planMega.Spawns) != 1 || planMega.Spawns[0].SlotClass != config.SlotMega || planMega.Spawns[0].JobClass != config.SlotMega {
			t.Fatalf("expected mega spawn for [self-hosted, vps, mega], got %+v", planMega.Spawns)
		}
	})

	t.Run("zero little slots preserves little alias case-insensitively", func(t *testing.T) {
		cfg := testConfig()
		cfg.HostTag = "pc"
		cfg.Slots.Little.Count = 0
		cfg.Slots.Big.Count = 1
		cfg.LabelAliases = map[string]config.SlotClass{
			"Tiny-Runner": config.SlotLittle,
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:    t0,
			Config: cfg,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {
					PollOK: true,
					QueuedJobs: []forge.WorkflowJob{
						{ID: 1, RunID: 1, Status: "queued", Labels: []string{"self-hosted", "PC", "tiny-runner"}, CreatedAt: t0},
					},
				},
			},
		})
		if len(plan.Spawns) != 1 || plan.Spawns[0].SlotClass != config.SlotBig || plan.Spawns[0].JobClass != config.SlotLittle {
			t.Fatalf("expected big-steals-little for alias with Little.Count==0, got %+v", plan.Spawns)
		}
	})

	t.Run("matchLocalLabels covers x64/arm64 and unvalidated reserved-label protection", func(t *testing.T) {
		cfgX64 := testConfig()
		cfgX64.HostTag = "vps"
		cfgX64.Slots.Mega.Count = 1
		// Simulate unvalidated config trying to override reserved labels.
		cfgX64.LabelAliases = map[string]config.SlotClass{
			"linux":         config.SlotMega,
			"Big":           config.SlotLittle,
			"ubuntu-latest": config.SlotLittle,
			"Fast":          config.SlotBig,
			"fast":          config.SlotLittle,
		}
		x64Set := map[string]bool{
			"self-hosted": true,
			"linux":       true,
			"x64":         true,
			"little":      true,
			"big":         true,
			"mega":        true,
			"vps":         true,
			"fast":        true,
		}
		arm64Set := map[string]bool{
			"self-hosted": true,
			"linux":       true,
			"arm64":       true,
			"little":      true,
			"big":         true,
			"mega":        true,
			"pc":          true,
		}

		cases := []struct {
			name    string
			nodeSet map[string]bool
			labels  []string
			wantCls config.SlotClass
			wantOK  bool
		}{
			{"x64 mixed case", x64Set, []string{"self-hosted", "Linux", "X64"}, config.SlotBig, true},
			{"x64 lowercase", x64Set, []string{"self-hosted", "linux", "x64"}, config.SlotBig, true},
			{"x64 rejects arm64", x64Set, []string{"self-hosted", "linux", "arm64"}, "", false},
			{"arm64 lowercase", arm64Set, []string{"self-hosted", "linux", "arm64"}, config.SlotBig, true},
			{"arm64 mixed case", arm64Set, []string{"self-hosted", "Linux", "ARM64"}, config.SlotBig, true},
			{"arm64 rejects x64", arm64Set, []string{"self-hosted", "linux", "X64"}, "", false},
			{"pc little combination", arm64Set, []string{"self-hosted", "pc", "little"}, config.SlotLittle, true},
			{"reserved linux alias ignored", x64Set, []string{"self-hosted", "linux"}, config.SlotBig, true},
			{"reserved Big alias ignored", x64Set, []string{"self-hosted", "Big"}, config.SlotBig, true},
			{"reserved ubuntu-latest rejected", x64Set, []string{"self-hosted", "ubuntu-latest"}, "", false},
			{"exact alias fast wins over Fast", x64Set, []string{"fast"}, config.SlotLittle, true},
			{"case-insensitive FAST deterministic", x64Set, []string{"FAST"}, config.SlotBig, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotCls, gotOK := matchLocalLabels(cfgX64, tc.nodeSet, tc.labels)
				if gotCls != tc.wantCls || gotOK != tc.wantOK {
					t.Fatalf("matchLocalLabels(%v) = (%q, %v), want (%q, %v)", tc.labels, gotCls, gotOK, tc.wantCls, tc.wantOK)
				}
			})
		}
	})
}

func TestClaimDelaySecondsEnforcement(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	t.Run("delays based on CreatedAt and FirstSeenQueuedAt", func(t *testing.T) {
		cfg := testConfig()
		cfg.ClaimDelaySeconds = 60

		// Job 1 has CreatedAt 30s before t0 (anchor = t0-30s).
		// Job 2 has zero CreatedAt (anchor = FirstSeenQueuedAt = t0).
		jobs := []forge.WorkflowJob{
			{ID: 1, RunID: 1, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted"}, CreatedAt: t0.Add(-30 * time.Second)},
			{ID: 2, RunID: 2, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted"}},
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))

		// At t0: job 1 elapsed 30s < 60s, job 2 elapsed 0s < 60s.
		plan1 := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs}},
		})
		if len(plan1.Spawns) != 0 || plan1.Waiting != "claim_delay" {
			t.Fatalf("t0: spawns=%d waiting=%q, want 0 and claim_delay", len(plan1.Spawns), plan1.Waiting)
		}
		if len(plan1.EligibleQueue) != 2 {
			t.Fatalf("t0: EligibleQueue len = %d, want 2", len(plan1.EligibleQueue))
		}
		if _, ok := p.State.FirstSeenQueuedAt[2]; !ok {
			t.Fatalf("expected FirstSeenQueuedAt[2] recorded while delayed")
		}

		// At t0+29s: job 1 elapsed 59s < 60s.
		plan2 := p.PlanTick(TickInput{
			Now:           t0.Add(29 * time.Second),
			Config:        cfg,
			RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs}},
		})
		if len(plan2.Spawns) != 0 || plan2.Waiting != "claim_delay" {
			t.Fatalf("t0+29s: spawns=%d waiting=%q, want 0 and claim_delay", len(plan2.Spawns), plan2.Waiting)
		}

		// At t0+30s: job 1 elapsed 60s -> spawns; job 2 elapsed 30s < 60s -> Waiting="claim_delay".
		plan3 := p.PlanTick(TickInput{
			Now:           t0.Add(30 * time.Second),
			Config:        cfg,
			RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs}},
		})
		if len(plan3.Spawns) != 1 || plan3.Spawns[0].JobID != 1 {
			t.Fatalf("t0+30s: expected job 1 spawn, got %+v", plan3.Spawns)
		}
		if plan3.Waiting != "claim_delay" {
			t.Fatalf("t0+30s: Waiting = %q, want claim_delay for remaining job 2", plan3.Waiting)
		}

		// At t0+60s: job 2 elapsed 60s -> spawns.
		plan4 := p.PlanTick(TickInput{
			Now:           t0.Add(60 * time.Second),
			Config:        cfg,
			RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs[1:]}},
		})
		if len(plan4.Spawns) != 1 || plan4.Spawns[0].JobID != 2 {
			t.Fatalf("t0+60s: expected job 2 spawn, got %+v", plan4.Spawns)
		}
	})

	t.Run("mega job within claim delay does not trigger drain barrier", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Mega.Count = 1
		cfg.ClaimDelaySeconds = 60

		activeBigPod := PodState{
			Name:       "big-busy",
			RunnerName: "big-busy",
			Repo:       "org/alpha",
			JobID:      10,
			SlotClass:  config.SlotBig,
			JobClass:   config.SlotBig,
			CreatedAt:  t0.Add(-120 * time.Second),
		}
		queuedMega := forge.WorkflowJob{
			ID:        20,
			RunID:     2,
			Repo:      "org/alpha",
			Status:    "queued",
			Labels:    []string{"self-hosted", "mega"},
			CreatedAt: t0,
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan1 := p.PlanTick(TickInput{
			Now:           t0.Add(20 * time.Second),
			Config:        cfg,
			MemoryAvailMB: intPtr(32768),
			ActivePods:    []PodState{activeBigPod},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {
					PollOK:     true,
					Runners:    []forge.Runner{{ID: 10, Name: "big-busy", Busy: true}},
					QueuedJobs: []forge.WorkflowJob{queuedMega},
				},
			},
		})
		if plan1.Draining != nil || len(p.State.DrainSince) != 0 {
			t.Fatalf("expected no drain barrier during claim_delay, got Draining=%+v DrainSince=%+v", plan1.Draining, p.State.DrainSince)
		}
		if plan1.Waiting != "claim_delay" {
			t.Fatalf("Waiting = %q, want claim_delay", plan1.Waiting)
		}

		// Once claim delay elapses, drain barrier engages normally.
		plan2 := p.PlanTick(TickInput{
			Now:           t0.Add(60 * time.Second),
			Config:        cfg,
			MemoryAvailMB: intPtr(32768),
			ActivePods:    []PodState{activeBigPod},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {
					PollOK:     true,
					Runners:    []forge.Runner{{ID: 10, Name: "big-busy", Busy: true}},
					QueuedJobs: []forge.WorkflowJob{queuedMega},
				},
			},
		})
		if plan2.Draining == nil || plan2.Waiting != "draining" {
			t.Fatalf("expected drain barrier after claim_delay, got Draining=%+v Waiting=%q", plan2.Draining, plan2.Waiting)
		}
	})

	t.Run("delayed job keeps cold_quiet protection", func(t *testing.T) {
		cfg := testConfig()
		cfg.ClaimDelaySeconds = 60
		cfg.BootGraceSeconds = 90
		cfg.ColdQuietTicks = 1

		idleBigPod := PodState{
			Name:       "big-idle",
			RunnerName: "big-idle",
			Repo:       "org/alpha",
			JobID:      11,
			SlotClass:  config.SlotBig,
			JobClass:   config.SlotBig,
			CreatedAt:  t0.Add(-120 * time.Second),
		}
		delayedBig := forge.WorkflowJob{
			ID:        21,
			RunID:     3,
			Repo:      "org/alpha",
			Status:    "queued",
			Labels:    []string{"self-hosted"},
			CreatedAt: t0,
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:        t0.Add(20 * time.Second),
			Config:     cfg,
			ActivePods: []PodState{idleBigPod},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{delayedBig}},
			},
		})
		if len(plan.Spawns) != 0 || plan.Waiting != "claim_delay" {
			t.Fatalf("spawns=%d waiting=%q, want 0 and claim_delay", len(plan.Spawns), plan.Waiting)
		}
		if len(plan.Reaps) != 0 || p.State.QuietTicks[idleBigPod.Name] != 0 {
			t.Fatalf("expected delayed job to prevent cold_quiet reap, got reaps=%+v quiet=%d", plan.Reaps, p.State.QuietTicks[idleBigPod.Name])
		}
	})

	t.Run("composes with steal_after_seconds", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Little.Count = 1
		cfg.Slots.Big.Count = 1
		cfg.Slots.Big.StealAfterSeconds = 30
		cfg.ClaimDelaySeconds = 45

		littlePod := PodState{
			Name:       "little-1",
			RunnerName: "little-1",
			Repo:       "org/alpha",
			JobID:      1,
			SlotClass:  config.SlotLittle,
			JobClass:   config.SlotLittle,
			CreatedAt:  t0,
		}
		queuedLittle := forge.WorkflowJob{
			ID:        2,
			RunID:     2,
			Repo:      "org/alpha",
			Status:    "queued",
			Labels:    []string{"self-hosted", "little"},
			CreatedAt: t0,
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		// At t0+35s: steal_after (30s) elapsed, but claim_delay (45s) has not.
		planWait := p.PlanTick(TickInput{
			Now:           t0.Add(35 * time.Second),
			Config:        cfg,
			ActivePods:    []PodState{littlePod},
			RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{queuedLittle}}},
		})
		if len(planWait.Spawns) != 0 || planWait.Waiting != "claim_delay" {
			t.Fatalf("t0+35s: spawns=%d waiting=%q, want 0 and claim_delay", len(planWait.Spawns), planWait.Waiting)
		}

		// At t0+45s: both claim_delay and steal_after elapsed -> big steals little.
		planSteal := p.PlanTick(TickInput{
			Now:           t0.Add(45 * time.Second),
			Config:        cfg,
			ActivePods:    []PodState{littlePod},
			RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{queuedLittle}}},
		})
		if len(planSteal.Spawns) != 1 || planSteal.Spawns[0].SlotClass != config.SlotBig || planSteal.Spawns[0].JobClass != config.SlotLittle {
			t.Fatalf("t0+45s: expected big-steals-little spawn, got %+v", planSteal.Spawns)
		}
	})
}

func TestVMProfileRoutingAndTartConcurrencyCap(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	t.Run("macOS and Windows OS routing and cross-OS isolation", func(t *testing.T) {
		for _, tc := range []struct {
			profile  config.RuntimeProfile
			wantOS   string
			rejectOS string
		}{
			{config.RuntimeTart, "macOS", "Linux"},
			{config.RuntimeQEMU, "Windows", "Linux"},
			{config.RuntimeHyperV, "Windows", "macOS"},
			{config.RuntimeKataDragonball, "Linux", "macOS"},
		} {
			cfg := testConfig()
			cfg.RuntimeProfile = tc.profile
			cfg.HostTag = "vmnode"
			cfg.Slots.Little.Count = 2
			cfg.Slots.Big.Count = 2
			cfg.Slots.Mega.Count = 1
			cfg.LabelAliases = map[string]config.SlotClass{"fast": config.SlotLittle}

			jobs := []forge.WorkflowJob{
				{ID: 1, RunID: 1, Status: "queued", Labels: []string{"self-hosted", tc.wantOS}, CreatedAt: t0},
				{ID: 2, RunID: 2, Status: "queued", Labels: []string{"self-hosted", strings.ToLower(tc.wantOS), "vmnode", "fast"}, CreatedAt: t0.Add(time.Second)},
				{ID: 3, RunID: 3, Status: "queued", Labels: []string{"self-hosted", tc.rejectOS}, CreatedAt: t0.Add(2 * time.Second)},
			}
			p := NewPlanner(WithIDGenerator(seqIDGen()))
			plan := p.PlanTick(TickInput{
				Now:    t0,
				Config: cfg,
				RepoSnapshots: map[string]RepoSnapshot{
					"org/alpha": {PollOK: true, QueuedJobs: jobs},
				},
			})
			if len(plan.Spawns) != 2 {
				t.Fatalf("%s: got %d spawns, want 2: %+v", tc.profile, len(plan.Spawns), plan.Spawns)
			}
			if plan.Spawns[0].JobID != 1 || plan.Spawns[0].SlotClass != config.SlotBig {
				t.Fatalf("%s: job 1 spawn = %+v, want SlotBig", tc.profile, plan.Spawns[0])
			}
			if plan.Spawns[1].JobID != 2 || plan.Spawns[1].SlotClass != config.SlotLittle {
				t.Fatalf("%s: job 2 spawn = %+v, want SlotLittle", tc.profile, plan.Spawns[1])
			}
			if plan.NonLocalQueued != 1 {
				t.Fatalf("%s: NonLocalQueued = %d, want 1", tc.profile, plan.NonLocalQueued)
			}
		}
	})

	t.Run("tart enforces 2-VM cap across big and little without starving mega drain", func(t *testing.T) {
		cfg := testConfig()
		cfg.RuntimeProfile = config.RuntimeTart
		cfg.Slots.Little.Count = 2
		cfg.Slots.Big.Count = 4
		cfg.Slots.Mega.Count = 1

		// 3 queued jobs on an empty tart host -> spawns at most 2, sets Waiting="slots".
		jobs := []forge.WorkflowJob{
			{ID: 1, RunID: 1, Status: "queued", Labels: []string{"self-hosted", "macOS", "big"}, CreatedAt: t0},
			{ID: 2, RunID: 2, Status: "queued", Labels: []string{"self-hosted", "macOS", "little"}, CreatedAt: t0.Add(time.Second)},
			{ID: 3, RunID: 3, Status: "queued", Labels: []string{"self-hosted", "macOS", "big"}, CreatedAt: t0.Add(2 * time.Second)},
		}
		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			RepoSnapshots: map[string]RepoSnapshot{"org/alpha": {PollOK: true, QueuedJobs: jobs}},
		})
		if len(plan.Spawns) != 2 || plan.Spawns[0].JobID != 1 || plan.Spawns[1].JobID != 3 {
			t.Fatalf("empty tart host: spawns = %+v, want jobs 1 and 3 (big before little)", plan.Spawns)
		}
		if plan.Waiting != "slots" {
			t.Fatalf("empty tart host: Waiting = %q, want slots", plan.Waiting)
		}

		// 2 active VMs + queued little (before) and mega (after) -> little skipped for cap, mega enters drain!
		activeTwo := []PodState{
			{Name: "vm-1", RunnerName: "vm-1", Repo: "org/alpha", JobID: 11, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0},
			{Name: "vm-2", RunnerName: "vm-2", Repo: "org/alpha", JobID: 12, SlotClass: config.SlotLittle, JobClass: config.SlotLittle, CreatedAt: t0},
		}
		cfgSteal := cfg
		cfgSteal.Slots.Little.Count = 0
		drainPlan := NewPlanner(WithIDGenerator(seqIDGen())).PlanTick(TickInput{
			Now:           t0.Add(10 * time.Second),
			Config:        cfgSteal,
			MemoryAvailMB: intPtr(65536),
			ActivePods:    activeTwo,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {
					PollOK: true,
					QueuedJobs: []forge.WorkflowJob{
						{ID: 21, RunID: 21, Status: "queued", Labels: []string{"self-hosted", "macOS", "little"}, CreatedAt: t0},
						{ID: 22, RunID: 22, Status: "queued", Labels: []string{"self-hosted", "macOS", "mega"}, CreatedAt: t0.Add(time.Second)},
					},
				},
			},
		})
		if len(drainPlan.Spawns) != 0 || drainPlan.Draining == nil || drainPlan.Waiting != "draining" {
			t.Fatalf("tart mega drain with 2 active VMs: spawns=%d draining=%+v waiting=%q", len(drainPlan.Spawns), drainPlan.Draining, drainPlan.Waiting)
		}

		// 2 active VMs + only little/big jobs -> blocked with Waiting="slots".
		blockedPlan := NewPlanner(WithIDGenerator(seqIDGen())).PlanTick(TickInput{
			Now:        t0.Add(10 * time.Second),
			Config:     cfgSteal,
			ActivePods: activeTwo,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {
					PollOK: true,
					QueuedJobs: []forge.WorkflowJob{
						{ID: 31, RunID: 31, Status: "queued", Labels: []string{"self-hosted", "macOS", "little"}, CreatedAt: t0},
					},
				},
			},
		})
		if len(blockedPlan.Spawns) != 0 || blockedPlan.Waiting != "slots" {
			t.Fatalf("tart 2-VM cap block: spawns=%d waiting=%q, want 0 and slots", len(blockedPlan.Spawns), blockedPlan.Waiting)
		}

		// Non-tart profiles (qemu/hyperv) allow > 2 concurrent VMs when slots allow.
		cfgQEMU := cfg
		cfgQEMU.RuntimeProfile = config.RuntimeQEMU
		qemuPlan := NewPlanner(WithIDGenerator(seqIDGen())).PlanTick(TickInput{
			Now:        t0,
			Config:     cfgQEMU,
			ActivePods: activeTwo,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {
					PollOK: true,
					QueuedJobs: []forge.WorkflowJob{
						{ID: 41, RunID: 41, Status: "queued", Labels: []string{"self-hosted", "Windows", "big"}, CreatedAt: t0},
					},
				},
			},
		})
		if len(qemuPlan.Spawns) != 1 || qemuPlan.Spawns[0].JobID != 41 {
			t.Fatalf("qemu >2 VMs: got %+v, want 1 spawn", qemuPlan.Spawns)
		}
	})
}

func TestPoolAdmissionBinPackingAndCommittedUsage(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	basePoolCfg := func() config.Config {
		cfg := testConfig()
		cfg.Slots.Little = config.SlotSpec{Count: 6, CPUs: 2, MemoryMiB: 4096, MaxBusySeconds: 1800}
		cfg.Slots.Big = config.SlotSpec{Count: 4, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700, StealAfterSeconds: 30}
		cfg.Slots.Mega = config.SlotSpec{Count: 2, CPUs: 8, MemoryMiB: 16384, MaxBusySeconds: 21600}
		cfg.PoolMemoryMiB = 16384
		cfg.PoolCPUs = 8
		cfg.MemoryFloorMiB = 2048
		return cfg
	}

	makeJob := func(id int64, class string, offsetSec int) forge.WorkflowJob {
		return forge.WorkflowJob{
			ID:        id,
			RunID:     id,
			Repo:      "org/alpha",
			Status:    "queued",
			Labels:    []string{"self-hosted", "Linux", class},
			CreatedAt: t0.Add(time.Duration(offsetSec) * time.Second),
		}
	}

	t.Run("dynamic bin-packing within pool_memory_mib and pool_cpus", func(t *testing.T) {
		cases := []struct {
			name        string
			jobs        []forge.WorkflowJob
			wantSpawns  int
			wantMemMiB  int
			wantCPUs    int
			wantWaiting string
		}{
			{
				name: "4 little fit in 16384/8",
				jobs: []forge.WorkflowJob{
					makeJob(1, "little", 0), makeJob(2, "little", 1),
					makeJob(3, "little", 2), makeJob(4, "little", 3),
					makeJob(5, "little", 4),
				},
				wantSpawns: 4, wantMemMiB: 16384, wantCPUs: 8, wantWaiting: "memory",
			},
			{
				name: "2 big fit in 16384/8",
				jobs: []forge.WorkflowJob{
					makeJob(1, "big", 0), makeJob(2, "big", 1), makeJob(3, "big", 2),
				},
				wantSpawns: 2, wantMemMiB: 16384, wantCPUs: 8, wantWaiting: "draining",
			},
			{
				name: "1 big and 2 little fit in 16384/8",
				jobs: []forge.WorkflowJob{
					makeJob(1, "big", 0), makeJob(2, "little", 1),
					makeJob(3, "little", 2), makeJob(4, "little", 3),
				},
				wantSpawns: 3, wantMemMiB: 16384, wantCPUs: 8, wantWaiting: "memory",
			},
			{
				name: "1 mega fits in 16384/8",
				jobs: []forge.WorkflowJob{
					makeJob(1, "mega", 0), makeJob(2, "mega", 1),
				},
				wantSpawns: 1, wantMemMiB: 16384, wantCPUs: 8, wantWaiting: "draining",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := NewPlanner(WithIDGenerator(seqIDGen()))
				plan := p.PlanTick(TickInput{
					Now:           t0,
					Config:        basePoolCfg(),
					MemoryAvailMB: intPtr(65536),
					LoadAvg1m:     floatPtr(1.0),
					RepoSnapshots: map[string]RepoSnapshot{
						"org/alpha": {PollOK: true, QueuedJobs: tc.jobs},
					},
				})
				if len(plan.Spawns) != tc.wantSpawns {
					t.Fatalf("spawns = %d, want %d (%+v)", len(plan.Spawns), tc.wantSpawns, plan.Spawns)
				}
				if plan.CommittedMemoryMiB != tc.wantMemMiB || plan.CommittedCPUs != tc.wantCPUs {
					t.Fatalf("committed = (%d MiB, %d CPUs), want (%d, %d)",
						plan.CommittedMemoryMiB, plan.CommittedCPUs, tc.wantMemMiB, tc.wantCPUs)
				}
				if plan.Waiting != tc.wantWaiting {
					t.Fatalf("Waiting = %q, want %q", plan.Waiting, tc.wantWaiting)
				}
			})
		}
	})

	t.Run("blocks extra spawn on memory limit with active pods", func(t *testing.T) {
		cfg := basePoolCfg()
		cfg.PoolCPUs = 16
		active := []PodState{
			{Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 10, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0},
			{Name: "little-1", RunnerName: "little-1", Repo: "org/alpha", JobID: 11, SlotClass: config.SlotLittle, JobClass: config.SlotLittle, CreatedAt: t0},
		}
		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(65536),
			ActivePods:    active,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{makeJob(12, "big", 0)}},
			},
		})
		if len(plan.Spawns) != 0 || plan.Draining == nil || plan.Draining.Ref != "12/12" || plan.Waiting != "draining" {
			t.Fatalf("spawns=%d draining=%+v Waiting=%q, want 0 spawns, draining ref 12/12, and draining", len(plan.Spawns), plan.Draining, plan.Waiting)
		}
		if plan.CommittedMemoryMiB != 12288 || plan.CommittedCPUs != 6 {
			t.Fatalf("committed = (%d MiB, %d CPUs), want (12288, 6)", plan.CommittedMemoryMiB, plan.CommittedCPUs)
		}
	})

	t.Run("blocks extra spawn on cpu limit with active pods", func(t *testing.T) {
		cfg := basePoolCfg()
		cfg.PoolMemoryMiB = 65536
		cfg.PoolCPUs = 6
		active := []PodState{
			{Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 20, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0},
		}
		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(65536),
			ActivePods:    active,
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{makeJob(21, "little", 0), makeJob(22, "little", 1)}},
			},
		})
		if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 21 {
			t.Fatalf("spawns = %+v, want only job 21", plan.Spawns)
		}
		if plan.Waiting != "cpu" {
			t.Fatalf("Waiting = %q, want cpu", plan.Waiting)
		}
		if plan.CommittedMemoryMiB != 12288 || plan.CommittedCPUs != 6 {
			t.Fatalf("committed = (%d MiB, %d CPUs), want (12288, 6)", plan.CommittedMemoryMiB, plan.CommittedCPUs)
		}
	})

	t.Run("zero pool limits preserve existing admission behavior", func(t *testing.T) {
		cfg := basePoolCfg()
		cfg.PoolMemoryMiB = 0
		cfg.PoolCPUs = 0
		jobs := []forge.WorkflowJob{
			makeJob(1, "big", 0), makeJob(2, "big", 1), makeJob(3, "big", 2),
		}
		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(65536),
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: jobs},
			},
		})
		if len(plan.Spawns) != 3 {
			t.Fatalf("spawns = %d, want 3 when pool limits are 0", len(plan.Spawns))
		}
		if plan.CommittedMemoryMiB != 24576 || plan.CommittedCPUs != 12 {
			t.Fatalf("committed = (%d MiB, %d CPUs), want (24576, 12)", plan.CommittedMemoryMiB, plan.CommittedCPUs)
		}
	})
}

func TestMegaDrainSkipsInfeasiblePoolLimits(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		poolMemMiB  int
		poolCPUs    int
		wantWaiting string
	}{
		{
			name:        "mega exceeds pool_memory_mib",
			poolMemMiB:  8192,
			poolCPUs:    16,
			wantWaiting: "memory",
		},
		{
			name:        "mega exceeds pool_cpus",
			poolMemMiB:  65536,
			poolCPUs:    4,
			wantWaiting: "cpu",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Slots.Little = config.SlotSpec{Count: 4, CPUs: 2, MemoryMiB: 4096, MaxBusySeconds: 1800}
			cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700, StealAfterSeconds: 30}
			cfg.Slots.Mega = config.SlotSpec{Count: 1, CPUs: 8, MemoryMiB: 16384, MaxBusySeconds: 21600}
			cfg.PoolMemoryMiB = tc.poolMemMiB
			cfg.PoolCPUs = tc.poolCPUs
			cfg.MemoryFloorMiB = 2048

			active := []PodState{
				{Name: "little-1", RunnerName: "little-1", Repo: "org/alpha", JobID: 1, SlotClass: config.SlotLittle, JobClass: config.SlotLittle, CreatedAt: t0},
			}
			jobs := []forge.WorkflowJob{
				{ID: 2, RunID: 2, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0},
				{ID: 3, RunID: 3, Repo: "org/alpha", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)},
			}

			p := NewPlanner(WithIDGenerator(seqIDGen()))
			plan := p.PlanTick(TickInput{
				Now:           t0,
				Config:        cfg,
				MemoryAvailMB: intPtr(65536),
				ActivePods:    active,
				RepoSnapshots: map[string]RepoSnapshot{
					"org/alpha": {PollOK: true, QueuedJobs: jobs},
				},
			})

			if plan.Draining != nil {
				t.Fatalf("Draining = %+v, want nil", plan.Draining)
			}
			if plan.Waiting != tc.wantWaiting {
				t.Fatalf("Waiting = %q, want %q", plan.Waiting, tc.wantWaiting)
			}
			if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 3 {
				t.Fatalf("Spawns = %+v, want 1 spawn for job 3", plan.Spawns)
			}
		})
	}
}

func TestEligibleQueueClassPriorityAndFIFO(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Little.Count = 4
	cfg.Slots.Big.Count = 4
	cfg.Slots.Mega.Count = 2
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	p := NewPlanner(WithIDGenerator(seqIDGen()))
	plan := p.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: intPtr(65536),
		LoadAvg1m:     floatPtr(1.0),
		Paused:        true,
		RepoSnapshots: map[string]RepoSnapshot{
			"org/beta": {
				PollOK: true,
				QueuedJobs: []forge.WorkflowJob{
					// Oldest job is little; must still sort after big and mega.
					{ID: 1, RunID: 1, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-60 * time.Second)},
					{ID: 2, RunID: 2, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0.Add(-20 * time.Second)},
					// Equal anchor with org/alpha job 4; org/alpha sorts before org/beta.
					{ID: 3, RunID: 3, Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0.Add(-10 * time.Second)},
					{ID: 6, RunID: 6, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-30 * time.Second)},
				},
			},
			"org/alpha": {
				PollOK: true,
				QueuedJobs: []forge.WorkflowJob{
					// Newer mega still precedes older big and little.
					{ID: 4, RunID: 4, Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0.Add(-10 * time.Second)},
					{ID: 5, RunID: 5, Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0.Add(-5 * time.Second)},
					// Two big jobs sharing anchor and repo; Job.ID ASC breaks ties.
					{ID: 8, RunID: 8, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0.Add(-20 * time.Second)},
					{ID: 7, RunID: 7, Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0.Add(-20 * time.Second)},
					{ID: 9, RunID: 9, Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(-30 * time.Second)},
				},
			},
		},
	})

	if len(plan.Spawns) != 0 {
		t.Fatalf("expected 0 spawns when paused, got %d", len(plan.Spawns))
	}
	gotOrder := make([]int64, len(plan.EligibleQueue))
	for i, ej := range plan.EligibleQueue {
		gotOrder[i] = ej.Job.ID
	}
	// Expected: mega [4 (alpha,-10s), 3 (beta,-10s), 5 (alpha,-5s)],
	// big [7 (alpha,-20s), 8 (alpha,-20s), 2 (beta,-20s)],
	// little [1 (beta,-60s), 9 (alpha,-30s), 6 (beta,-30s)].
	wantOrder := []int64{4, 3, 5, 7, 8, 2, 1, 9, 6}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("EligibleQueue order = %v, want %v", gotOrder, wantOrder)
	}
}

func TestBigDrainBarrierBlockedByActivePods(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		poolMemMiB  int
		poolCPUs    int
		memAvailMB  int
		memFloorMiB int
	}{
		{
			name:        "blocked by pool_memory_mib",
			poolMemMiB:  10240,
			poolCPUs:    16,
			memAvailMB:  65536,
			memFloorMiB: 2048,
		},
		{
			name:        "blocked by pool_cpus",
			poolMemMiB:  65536,
			poolCPUs:    5,
			memAvailMB:  65536,
			memFloorMiB: 2048,
		},
		{
			name:        "blocked by memory_floor_mib",
			poolMemMiB:  0,
			poolCPUs:    0,
			memAvailMB:  9000,
			memFloorMiB: 2048,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Slots.Little = config.SlotSpec{Count: 4, CPUs: 2, MemoryMiB: 4096, MaxBusySeconds: 1800}
			cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700, StealAfterSeconds: 30}
			cfg.PoolMemoryMiB = tc.poolMemMiB
			cfg.PoolCPUs = tc.poolCPUs
			cfg.MemoryFloorMiB = tc.memFloorMiB

			activeLittle := PodState{
				Name:       "little-1",
				RunnerName: "little-1",
				Repo:       "org/alpha",
				JobID:      1,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  t0.Add(-1 * time.Minute),
			}
			littleQueued := forge.WorkflowJob{
				ID:        10,
				RunID:     10,
				Repo:      "org/alpha",
				Status:    "queued",
				Labels:    []string{"self-hosted", "Linux", "little"},
				CreatedAt: t0.Add(-30 * time.Second),
			}
			bigQueued := forge.WorkflowJob{
				ID:        20,
				RunID:     200,
				Repo:      "org/alpha",
				Status:    "queued",
				Labels:    []string{"self-hosted", "Linux", "big"},
				CreatedAt: t0,
			}

			p := NewPlanner(WithIDGenerator(seqIDGen()))
			plan := p.PlanTick(TickInput{
				Now:           t0,
				Config:        cfg,
				MemoryAvailMB: intPtr(tc.memAvailMB),
				ActivePods:    []PodState{activeLittle},
				RepoSnapshots: map[string]RepoSnapshot{
					"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{littleQueued, bigQueued}},
				},
			})

			if len(plan.Spawns) != 0 {
				t.Fatalf("expected 0 spawns while big drain is active, got %+v", plan.Spawns)
			}
			if plan.Draining == nil {
				t.Fatalf("expected plan.Draining != nil")
			}
			if plan.Draining.Repo != "org/alpha" || plan.Draining.Ref != "200/20" {
				t.Fatalf("unexpected Draining state: %+v", plan.Draining)
			}
			if plan.Waiting != "draining" {
				t.Fatalf("Waiting = %q, want draining", plan.Waiting)
			}

			// Once active pod exits and memory frees, big spawns and Draining clears.
			planAfter := p.PlanTick(TickInput{
				Now:           t0.Add(60 * time.Second),
				Config:        cfg,
				MemoryAvailMB: intPtr(tc.memAvailMB + cfg.Slots.Little.MemoryMiB),
				ActivePods:    nil,
				RepoSnapshots: map[string]RepoSnapshot{
					"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{bigQueued}},
				},
			})
			if planAfter.Draining != nil {
				t.Fatalf("expected Draining nil after host drained, got %+v", planAfter.Draining)
			}
			if len(planAfter.Spawns) != 1 || planAfter.Spawns[0].JobID != 20 || planAfter.Spawns[0].SlotClass != config.SlotBig {
				t.Fatalf("expected big job 20 to spawn after drain, got %+v", planAfter.Spawns)
			}
		})
	}
}

func TestBigPartialDrainAdmitsSecondBigWithoutDrainingFirst(t *testing.T) {
	cfg := testConfig()
	cfg.Slots.Little = config.SlotSpec{Count: 4, CPUs: 2, MemoryMiB: 4096, MaxBusySeconds: 1800}
	cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700, StealAfterSeconds: 30}
	cfg.PoolMemoryMiB = 16384
	cfg.PoolCPUs = 8
	cfg.MemoryFloorMiB = 2048
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	activeBig := PodState{
		Name:       "big-1",
		RunnerName: "big-1",
		Repo:       "org/alpha",
		JobID:      1,
		SlotClass:  config.SlotBig,
		JobClass:   config.SlotBig,
		CreatedAt:  t0.Add(-1 * time.Minute),
	}
	queuedLittle := forge.WorkflowJob{
		ID:        2,
		RunID:     2,
		Repo:      "org/alpha",
		Status:    "queued",
		Labels:    []string{"self-hosted", "Linux", "little"},
		CreatedAt: t0.Add(-10 * time.Second),
	}
	queuedBig := forge.WorkflowJob{
		ID:        3,
		RunID:     3,
		Repo:      "org/alpha",
		Status:    "queued",
		Labels:    []string{"self-hosted", "Linux", "big"},
		CreatedAt: t0,
	}

	p := NewPlanner(WithIDGenerator(seqIDGen()))
	plan := p.PlanTick(TickInput{
		Now:           t0,
		Config:        cfg,
		MemoryAvailMB: intPtr(32768),
		ActivePods:    []PodState{activeBig},
		RepoSnapshots: map[string]RepoSnapshot{
			"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{queuedLittle, queuedBig}},
		},
	})

	if plan.Draining != nil {
		t.Fatalf("expected no drain when second big fits, got %+v", plan.Draining)
	}
	if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 3 || plan.Spawns[0].SlotClass != config.SlotBig {
		t.Fatalf("expected second big (job 3) to spawn immediately, got %+v", plan.Spawns)
	}
	if plan.CommittedMemoryMiB != 16384 || plan.CommittedCPUs != 8 {
		t.Fatalf("committed = (%d MiB, %d CPUs), want (16384, 8)", plan.CommittedMemoryMiB, plan.CommittedCPUs)
	}
}

func TestBigDrainSkipsInfeasibleWithoutLivelock(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		poolMemMiB  int
		poolCPUs    int
		memAvailMB  int
		memFloorMiB int
		wantWaiting string
	}{
		{
			name:        "big exceeds pool_memory_mib",
			poolMemMiB:  6144,
			poolCPUs:    16,
			memAvailMB:  65536,
			memFloorMiB: 2048,
			wantWaiting: "memory",
		},
		{
			name:        "big exceeds pool_cpus",
			poolMemMiB:  65536,
			poolCPUs:    3,
			memAvailMB:  65536,
			memFloorMiB: 2048,
			wantWaiting: "cpu",
		},
		{
			name:        "big violates memory_floor_mib on empty host",
			poolMemMiB:  0,
			poolCPUs:    0,
			memAvailMB:  7000, // 7000 + 2048 (active little) - 8192 (big) = 956 < 2048
			memFloorMiB: 2048,
			wantWaiting: "memory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Slots.Little = config.SlotSpec{Count: 4, CPUs: 1, MemoryMiB: 2048, MaxBusySeconds: 1800}
			cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700, StealAfterSeconds: 30}
			cfg.PoolMemoryMiB = tc.poolMemMiB
			cfg.PoolCPUs = tc.poolCPUs
			cfg.MemoryFloorMiB = tc.memFloorMiB

			activeLittle := PodState{
				Name:       "little-1",
				RunnerName: "little-1",
				Repo:       "org/alpha",
				JobID:      1,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  t0,
			}

			bigQueued := forge.WorkflowJob{
				ID:        2,
				RunID:     2,
				Repo:      "org/alpha",
				Status:    "queued",
				Labels:    []string{"self-hosted", "Linux", "big"},
				CreatedAt: t0,
			}
			littleQueued := forge.WorkflowJob{
				ID:        3,
				RunID:     3,
				Repo:      "org/alpha",
				Status:    "queued",
				Labels:    []string{"self-hosted", "Linux", "little"},
				CreatedAt: t0.Add(time.Second),
			}

			p := NewPlanner(WithIDGenerator(seqIDGen()))
			plan := p.PlanTick(TickInput{
				Now:           t0,
				Config:        cfg,
				MemoryAvailMB: intPtr(tc.memAvailMB),
				ActivePods:    []PodState{activeLittle},
				RepoSnapshots: map[string]RepoSnapshot{
					"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{bigQueued, littleQueued}},
				},
			})

			if plan.Draining != nil {
				t.Fatalf("Draining = %+v, want nil when big is infeasible", plan.Draining)
			}
			if plan.Waiting != tc.wantWaiting {
				t.Fatalf("Waiting = %q, want %q", plan.Waiting, tc.wantWaiting)
			}
			if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 3 {
				t.Fatalf("Spawns = %+v, want 1 spawn for little job 3", plan.Spawns)
			}
		})
	}
}

func TestDrainBackfillDuringMegaAndBigDrain(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	t.Run("admits profiled short little job during mega drain", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Mega.Count = 1
		cfg.Slots.Mega.MemoryMiB = 16384
		cfg.Slots.Big.Count = 2
		cfg.Slots.Big.MemoryMiB = 8192
		cfg.Slots.Little.Count = 1
		cfg.Slots.Little.MemoryMiB = 4096
		cfg.MemoryFloorMiB = 2048

		store := profiles.NewStore("", 0)
		store.Record("org/alpha", "build", "sha-a", 4096, 300*time.Second, t0)
		store.Record("org/alpha", "lint", "sha-b", 1024, 120*time.Second, t0)

		activeBig := PodState{
			Name:        "big-1",
			RunnerName:  "big-1",
			Repo:        "org/alpha",
			JobID:       50,
			JobName:     "build",
			WorkflowSHA: "sha-a",
			SlotClass:   config.SlotBig,
			JobClass:    config.SlotBig,
			CreatedAt:   t0.Add(-60 * time.Second),
		}
		megaJob := forge.WorkflowJob{ID: 100, RunID: 200, Name: "release", Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0}
		littleJob := forge.WorkflowJob{ID: 101, RunID: 201, Name: "lint", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(20000),
			ActivePods:    []PodState{activeBig},
			Profiles:      store,
			RunHeadSHAs:   map[int64]string{200: "sha-m", 201: "sha-b"},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob, littleJob}},
			},
		})

		if plan.Draining == nil || plan.Draining.Ref != "200/100" {
			t.Fatalf("expected active mega drain 200/100, got %+v", plan.Draining)
		}
		if plan.Waiting != "draining" {
			t.Fatalf("Waiting = %q, want draining", plan.Waiting)
		}
		if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 101 || plan.Spawns[0].SlotClass != config.SlotLittle || plan.Spawns[0].JobClass != config.SlotLittle {
			t.Fatalf("expected 1 little backfill spawn for job 101, got %+v", plan.Spawns)
		}
	})

	t.Run("admits profiled short little job during big drain", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Mega.Count = 0
		cfg.Slots.Big.Count = 2
		cfg.Slots.Big.MemoryMiB = 8192
		cfg.Slots.Little.Count = 1
		cfg.Slots.Little.MemoryMiB = 4096
		cfg.MemoryFloorMiB = 2048

		store := profiles.NewStore("", 0)
		store.Record("org/alpha", "build", "sha-a", 4096, 300*time.Second, t0)
		store.Record("org/alpha", "lint", "sha-b", 1024, 120*time.Second, t0)

		activeBig := PodState{
			Name:        "big-1",
			RunnerName:  "big-1",
			Repo:        "org/alpha",
			JobID:       51,
			JobName:     "build",
			WorkflowSHA: "sha-a",
			SlotClass:   config.SlotBig,
			JobClass:    config.SlotBig,
			CreatedAt:   t0.Add(-30 * time.Second),
		}
		bigJob := forge.WorkflowJob{ID: 110, RunID: 210, Name: "build", Status: "queued", Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0}
		littleJob := forge.WorkflowJob{ID: 111, RunID: 211, Name: "lint", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(9000),
			ActivePods:    []PodState{activeBig},
			Profiles:      store,
			RunHeadSHAs:   map[int64]string{210: "sha-a", 211: "sha-b"},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{bigJob, littleJob}},
			},
		})

		if plan.Draining == nil || plan.Draining.Ref != "210/110" {
			t.Fatalf("expected active big drain 210/110, got %+v", plan.Draining)
		}
		if plan.Waiting != "draining" {
			t.Fatalf("Waiting = %q, want draining", plan.Waiting)
		}
		if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 111 || plan.Spawns[0].SlotClass != config.SlotLittle || plan.Spawns[0].JobClass != config.SlotLittle {
			t.Fatalf("expected 1 little backfill spawn for job 111, got %+v", plan.Spawns)
		}
	})

	t.Run("rejects backfill for unprofiled, mismatched, too-long, or unprofiled-active scenarios", func(t *testing.T) {
		cases := []struct {
			name        string
			setupStore  func(*profiles.Store)
			activePod   PodState
			runHeadSHAs map[int64]string
		}{
			{
				name: "unprofiled little job",
				setupStore: func(s *profiles.Store) {
					s.Record("org/alpha", "build", "sha-a", 4096, 300*time.Second, t0)
				},
				activePod: PodState{
					Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 50,
					JobName: "build", WorkflowSHA: "sha-a", SlotClass: config.SlotBig, JobClass: config.SlotBig,
					CreatedAt: t0.Add(-100 * time.Second),
				},
				runHeadSHAs: map[int64]string{201: "sha-b"},
			},
			{
				name: "SHA-mismatched little job",
				setupStore: func(s *profiles.Store) {
					s.Record("org/alpha", "build", "sha-a", 4096, 300*time.Second, t0)
					s.Record("org/alpha", "lint", "sha-old", 1024, 60*time.Second, t0)
				},
				activePod: PodState{
					Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 50,
					JobName: "build", WorkflowSHA: "sha-a", SlotClass: config.SlotBig, JobClass: config.SlotBig,
					CreatedAt: t0.Add(-100 * time.Second),
				},
				runHeadSHAs: map[int64]string{201: "sha-new"},
			},
			{
				name: "little job p95 duration exceeds remaining active window",
				setupStore: func(s *profiles.Store) {
					s.Record("org/alpha", "build", "sha-a", 4096, 300*time.Second, t0)
					s.Record("org/alpha", "lint", "sha-b", 1024, 201*time.Second, t0)
				},
				activePod: PodState{
					Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 50,
					JobName: "build", WorkflowSHA: "sha-a", SlotClass: config.SlotBig, JobClass: config.SlotBig,
					CreatedAt: t0.Add(-100 * time.Second),
				},
				runHeadSHAs: map[int64]string{201: "sha-b"},
			},
			{
				name: "active pod unprofiled",
				setupStore: func(s *profiles.Store) {
					s.Record("org/alpha", "lint", "sha-b", 1024, 60*time.Second, t0)
				},
				activePod: PodState{
					Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 50,
					JobName: "unknown-job", WorkflowSHA: "sha-a", SlotClass: config.SlotBig, JobClass: config.SlotBig,
					CreatedAt: t0.Add(-100 * time.Second),
				},
				runHeadSHAs: map[int64]string{201: "sha-b"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := testConfig()
				cfg.Slots.Mega.Count = 1
				cfg.Slots.Mega.MemoryMiB = 16384
				cfg.Slots.Big.Count = 2
				cfg.Slots.Big.MemoryMiB = 8192
				cfg.Slots.Little.Count = 1
				cfg.Slots.Little.MemoryMiB = 4096
				cfg.MemoryFloorMiB = 2048

				store := profiles.NewStore("", 0)
				tc.setupStore(store)

				megaJob := forge.WorkflowJob{ID: 100, RunID: 200, Name: "release", Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0}
				littleJob := forge.WorkflowJob{ID: 101, RunID: 201, Name: "lint", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)}

				p := NewPlanner(WithIDGenerator(seqIDGen()))
				plan := p.PlanTick(TickInput{
					Now:           t0,
					Config:        cfg,
					MemoryAvailMB: intPtr(20000),
					ActivePods:    []PodState{tc.activePod},
					Profiles:      store,
					RunHeadSHAs:   tc.runHeadSHAs,
					RepoSnapshots: map[string]RepoSnapshot{
						"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob, littleJob}},
					},
				})

				if plan.Draining == nil {
					t.Fatalf("expected active drain barrier, got nil")
				}
				if plan.Waiting != "draining" {
					t.Fatalf("Waiting = %q, want draining", plan.Waiting)
				}
				if len(plan.Spawns) != 0 {
					t.Fatalf("expected 0 spawns, got %+v", plan.Spawns)
				}
			})
		}
	})

	t.Run("backfill never steals a big slot during drain", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Little.Count = 0
		cfg.Slots.Big.Count = 2
		cfg.Slots.Big.MemoryMiB = 8192
		cfg.Slots.Big.StealAfterSeconds = 0
		cfg.Slots.Mega.Count = 1
		cfg.Slots.Mega.MemoryMiB = 16384
		cfg.MemoryFloorMiB = 2048

		store := profiles.NewStore("", 0)
		store.Record("org/alpha", "build", "sha-a", 4096, 300*time.Second, t0)
		store.Record("org/alpha", "lint", "sha-b", 1024, 60*time.Second, t0)

		activeBig := PodState{
			Name: "big-1", RunnerName: "big-1", Repo: "org/alpha", JobID: 50,
			JobName: "build", WorkflowSHA: "sha-a", SlotClass: config.SlotBig, JobClass: config.SlotBig,
			CreatedAt: t0.Add(-60 * time.Second),
		}
		megaJob := forge.WorkflowJob{ID: 100, RunID: 200, Name: "release", Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0}
		littleJob := forge.WorkflowJob{ID: 101, RunID: 201, Name: "lint", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(20000),
			ActivePods:    []PodState{activeBig},
			Profiles:      store,
			RunHeadSHAs:   map[int64]string{200: "sha-m", 201: "sha-b"},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob, littleJob}},
			},
		})

		if plan.Draining == nil {
			t.Fatalf("expected active drain barrier, got nil")
		}
		if len(plan.Spawns) != 0 {
			t.Fatalf("expected 0 spawns (never steal big during drain), got %+v", plan.Spawns)
		}
	})
}

func TestP95MemorySizing(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		headroom    float64
		minMemMiB   int
		recordedMem int
		recordedSHA string
		runSHA      string
		record      bool
		wantMemMiB  int
	}{
		{
			name:        "ceil(p95 * headroom)",
			headroom:    1.25,
			minMemMiB:   512,
			recordedMem: 1001,
			recordedSHA: "sha-1",
			runSHA:      "sha-1",
			record:      true,
			wantMemMiB:  1252,
		},
		{
			name:        "default headroom when <= 1.0",
			headroom:    0,
			minMemMiB:   0,
			recordedMem: 1000,
			recordedSHA: "sha-1",
			runSHA:      "sha-1",
			record:      true,
			wantMemMiB:  1250,
		},
		{
			name:        "respects default minimum memory floor",
			headroom:    1.25,
			minMemMiB:   0,
			recordedMem: 200,
			recordedSHA: "sha-1",
			runSHA:      "sha-1",
			record:      true,
			wantMemMiB:  DefaultProfileMinMemoryMiB,
		},
		{
			name:        "respects custom ProfileMinMemoryMiB floor",
			headroom:    1.25,
			minMemMiB:   768,
			recordedMem: 200,
			recordedSHA: "sha-1",
			runSHA:      "sha-1",
			record:      true,
			wantMemMiB:  768,
		},
		{
			name:        "caps at slot memory_mib",
			headroom:    1.25,
			minMemMiB:   512,
			recordedMem: 4000,
			recordedSHA: "sha-1",
			runSHA:      "sha-1",
			record:      true,
			wantMemMiB:  4096,
		},
		{
			name:        "falls back to slot memory_mib when unprofiled",
			headroom:    1.25,
			minMemMiB:   512,
			record:      false,
			wantMemMiB:  4096,
		},
		{
			name:        "falls back to slot memory_mib when P95MemoryMiB is zero",
			headroom:    1.25,
			minMemMiB:   512,
			recordedMem: 0,
			recordedSHA: "sha-1",
			runSHA:      "sha-1",
			record:      true,
			wantMemMiB:  4096,
		},
		{
			name:        "falls back to slot memory_mib on SHA mismatch",
			headroom:    1.25,
			minMemMiB:   512,
			recordedMem: 1000,
			recordedSHA: "sha-old",
			runSHA:      "sha-new",
			record:      true,
			wantMemMiB:  4096,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Slots.Little.Count = 1
			cfg.Slots.Little.MemoryMiB = 4096
			cfg.ProfileMemoryHeadroom = tc.headroom
			cfg.ProfileMinMemoryMiB = tc.minMemMiB

			store := profiles.NewStore("", 0)
			if tc.record {
				store.Record("org/alpha", "unit-test", tc.recordedSHA, tc.recordedMem, 60*time.Second, t0)
			}

			job := forge.WorkflowJob{
				ID:        300,
				RunID:     400,
				Name:      "unit-test",
				Status:    "queued",
				Labels:    []string{"self-hosted", "Linux", "little"},
				CreatedAt: t0,
			}

			p := NewPlanner(WithIDGenerator(seqIDGen()))
			plan := p.PlanTick(TickInput{
				Now:         t0,
				Config:      cfg,
				Profiles:    store,
				RunHeadSHAs: map[int64]string{400: tc.runSHA},
				RepoSnapshots: map[string]RepoSnapshot{
					"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
				},
			})

			if len(plan.Spawns) != 1 {
				t.Fatalf("expected 1 spawn, got %+v", plan.Spawns)
			}
			if plan.CommittedMemoryMiB != tc.wantMemMiB {
				t.Errorf("CommittedMemoryMiB = %d, want %d", plan.CommittedMemoryMiB, tc.wantMemMiB)
			}
			if plan.Spawns[0].MemoryMiB != cfg.Slots.Little.MemoryMiB {
				t.Errorf("SpawnAction.MemoryMiB = %d, want full slot limit %d", plan.Spawns[0].MemoryMiB, cfg.Slots.Little.MemoryMiB)
			}
		})
	}
}

func TestProfiledLittleKeepsFullSlotCgroupLimit(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	t.Run("backfill during drain charges profiled estimate and spawns with full slot limit", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Mega.Count = 1
		cfg.Slots.Mega.MemoryMiB = 16384
		cfg.Slots.Big.Count = 2
		cfg.Slots.Big.MemoryMiB = 8192
		cfg.Slots.Little.Count = 1
		cfg.Slots.Little.MemoryMiB = 4096
		cfg.MemoryFloorMiB = 2048
		cfg.ProfileMemoryHeadroom = 1.25
		cfg.ProfileMinMemoryMiB = 512

		store := profiles.NewStore("", 0)
		store.Record("org/alpha", "build", "sha-a", 4096, 300*time.Second, t0)
		store.Record("org/alpha", "lint", "sha-b", 1024, 120*time.Second, t0)

		activeBig := PodState{
			Name:        "big-1",
			RunnerName:  "big-1",
			Repo:        "org/alpha",
			JobID:       50,
			JobName:     "build",
			WorkflowSHA: "sha-a",
			SlotClass:   config.SlotBig,
			JobClass:    config.SlotBig,
			CreatedAt:   t0.Add(-60 * time.Second),
		}
		megaJob := forge.WorkflowJob{ID: 100, RunID: 200, Name: "release", Status: "queued", Labels: []string{"self-hosted", "Linux", "mega"}, CreatedAt: t0}
		littleJob := forge.WorkflowJob{ID: 101, RunID: 201, Name: "lint", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(20000),
			ActivePods:    []PodState{activeBig},
			Profiles:      store,
			RunHeadSHAs:   map[int64]string{200: "sha-m", 201: "sha-b"},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{megaJob, littleJob}},
			},
		})

		if plan.Draining == nil {
			t.Fatalf("expected active drain barrier, got nil")
		}
		if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 101 || plan.Spawns[0].SlotClass != config.SlotLittle {
			t.Fatalf("expected 1 little backfill spawn for job 101, got %+v", plan.Spawns)
		}
		if plan.CommittedMemoryMiB != 9472 {
			t.Errorf("CommittedMemoryMiB = %d, want 9472 (8192 activeBig + 1280 profiledLittle)", plan.CommittedMemoryMiB)
		}
		if plan.Spawns[0].MemoryMiB != cfg.Slots.Little.MemoryMiB {
			t.Errorf("SpawnAction.MemoryMiB = %d, want full slot limit %d", plan.Spawns[0].MemoryMiB, cfg.Slots.Little.MemoryMiB)
		}
	})

	t.Run("big steals profiled little charges profiled estimate and spawns with full slot limit", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Little.Count = 0
		cfg.Slots.Little.MemoryMiB = 4096
		cfg.Slots.Big.Count = 1
		cfg.Slots.Big.MemoryMiB = 8192
		cfg.ProfileMemoryHeadroom = 1.25
		cfg.ProfileMinMemoryMiB = 512

		store := profiles.NewStore("", 0)
		store.Record("org/alpha", "lint", "sha-1", 1024, 60*time.Second, t0)

		littleJob := forge.WorkflowJob{
			ID:        201,
			RunID:     301,
			Name:      "lint",
			Status:    "queued",
			Labels:    []string{"self-hosted", "Linux", "little"},
			CreatedAt: t0,
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(65536),
			Profiles:      store,
			RunHeadSHAs:   map[int64]string{301: "sha-1"},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{littleJob}},
			},
		})

		if len(plan.Spawns) != 1 {
			t.Fatalf("expected 1 spawn, got %+v", plan.Spawns)
		}
		sp := plan.Spawns[0]
		if sp.SlotClass != config.SlotBig || sp.JobClass != config.SlotLittle {
			t.Fatalf("expected big stealing little, got slot=%s job=%s", sp.SlotClass, sp.JobClass)
		}
		if plan.CommittedMemoryMiB != 1280 {
			t.Errorf("CommittedMemoryMiB = %d, want 1280", plan.CommittedMemoryMiB)
		}
		if sp.MemoryMiB != cfg.Slots.Little.MemoryMiB {
			t.Errorf("SpawnAction.MemoryMiB = %d, want full slot limit %d", sp.MemoryMiB, cfg.Slots.Little.MemoryMiB)
		}
	})

	t.Run("multiple profiled little jobs pack into PoolMemoryMiB with full slot limits", func(t *testing.T) {
		cfg := testConfig()
		cfg.Slots.Little.Count = 2
		cfg.Slots.Little.MemoryMiB = 4096
		cfg.PoolMemoryMiB = 3072
		cfg.PoolCPUs = 8
		cfg.ProfileMemoryHeadroom = 1.25
		cfg.ProfileMinMemoryMiB = 512

		store := profiles.NewStore("", 0)
		store.Record("org/alpha", "lint-a", "sha-1", 1000, 60*time.Second, t0)
		store.Record("org/alpha", "lint-b", "sha-2", 1000, 60*time.Second, t0)

		jobs := []forge.WorkflowJob{
			{ID: 301, RunID: 401, Name: "lint-a", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0},
			{ID: 302, RunID: 402, Name: "lint-b", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)},
		}

		p := NewPlanner(WithIDGenerator(seqIDGen()))
		plan := p.PlanTick(TickInput{
			Now:           t0,
			Config:        cfg,
			MemoryAvailMB: intPtr(65536),
			Profiles:      store,
			RunHeadSHAs:   map[int64]string{401: "sha-1", 402: "sha-2"},
			RepoSnapshots: map[string]RepoSnapshot{
				"org/alpha": {PollOK: true, QueuedJobs: jobs},
			},
		})

		if len(plan.Spawns) != 2 {
			t.Fatalf("expected 2 packed little spawns, got %d: %+v", len(plan.Spawns), plan.Spawns)
		}
		if plan.CommittedMemoryMiB != 2500 {
			t.Errorf("CommittedMemoryMiB = %d, want 2500 (1250 + 1250)", plan.CommittedMemoryMiB)
		}
		for _, sp := range plan.Spawns {
			if sp.MemoryMiB != cfg.Slots.Little.MemoryMiB {
				t.Errorf("job %d SpawnAction.MemoryMiB = %d, want full slot limit %d", sp.JobID, sp.MemoryMiB, cfg.Slots.Little.MemoryMiB)
			}
		}
	})

	t.Run("big and mega spawns keep full class MemoryMiB for admission and spawn", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			label       string
			wantClass   config.SlotClass
			wantMemMiB  int
		}{
			{name: "big", label: "big", wantClass: config.SlotBig, wantMemMiB: 8192},
			{name: "mega", label: "mega", wantClass: config.SlotMega, wantMemMiB: 16384},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := testConfig()
				cfg.Slots.Big.Count = 1
				cfg.Slots.Big.MemoryMiB = 8192
				cfg.Slots.Mega.Count = 1
				cfg.Slots.Mega.MemoryMiB = 16384
				cfg.ProfileMemoryHeadroom = 1.25
				cfg.ProfileMinMemoryMiB = 512

				store := profiles.NewStore("", 0)
				store.Record("org/alpha", "heavy", "sha-1", 1000, 60*time.Second, t0)

				job := forge.WorkflowJob{
					ID:        401,
					RunID:     501,
					Name:      "heavy",
					Status:    "queued",
					Labels:    []string{"self-hosted", "Linux", tc.label},
					CreatedAt: t0,
				}

				p := NewPlanner(WithIDGenerator(seqIDGen()))
				plan := p.PlanTick(TickInput{
					Now:           t0,
					Config:        cfg,
					MemoryAvailMB: intPtr(65536),
					Profiles:      store,
					RunHeadSHAs:   map[int64]string{501: "sha-1"},
					RepoSnapshots: map[string]RepoSnapshot{
						"org/alpha": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
					},
				})

				if len(plan.Spawns) != 1 {
					t.Fatalf("expected 1 spawn, got %+v", plan.Spawns)
				}
				if plan.Spawns[0].SlotClass != tc.wantClass {
					t.Fatalf("SlotClass = %s, want %s", plan.Spawns[0].SlotClass, tc.wantClass)
				}
				if plan.CommittedMemoryMiB != tc.wantMemMiB {
					t.Errorf("CommittedMemoryMiB = %d, want %d", plan.CommittedMemoryMiB, tc.wantMemMiB)
				}
				if plan.Spawns[0].MemoryMiB != tc.wantMemMiB {
					t.Errorf("SpawnAction.MemoryMiB = %d, want %d", plan.Spawns[0].MemoryMiB, tc.wantMemMiB)
				}
			})
		}
	})
}
