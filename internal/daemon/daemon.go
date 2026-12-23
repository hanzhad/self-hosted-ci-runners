package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/network"
	"github.com/hanzhad/self-hosted-ci-runners/internal/profiles"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
	"github.com/hanzhad/self-hosted-ci-runners/internal/vm"
	"gopkg.in/yaml.v3"
)

// ReloadableTokenProvider wraps auth.ReloadableTokenProvider for package callers.
type ReloadableTokenProvider = auth.ReloadableTokenProvider

// NewReloadableTokenProvider returns a thread-safe swappable TokenProvider.
func NewReloadableTokenProvider(initial auth.TokenProvider) *ReloadableTokenProvider {
	return auth.NewReloadableTokenProvider(initial)
}

// Option configures optional Daemon dependencies.
type Option func(*Daemon)

// WithClock overrides the daemon clock (intended for tests).
func WithClock(now func() time.Time) Option {
	return func(d *Daemon) {
		if now != nil {
			d.now = now
		}
	}
}

// WithLogger sets the daemon log sink.
func WithLogger(logf func(string, ...any)) Option {
	return func(d *Daemon) {
		if logf != nil {
			d.logf = logf
		}
	}
}

// WithSysInfoReader overrides the sysinfo reader (intended for tests).
func WithSysInfoReader(r *SysInfoReader) Option {
	return func(d *Daemon) {
		if r != nil {
			d.sysinfo = r
		}
	}
}

// WithPlanner overrides the scheduler planner (intended for tests).
func WithPlanner(p *scheduler.Planner) Option {
	return func(d *Daemon) {
		if p != nil {
			d.planner = p
		}
	}
}

// WithBuildInfo sets version and commit metadata reported in StatusSnapshot.
func WithBuildInfo(version, commit string) Option {
	return func(d *Daemon) {
		if version != "" {
			d.version = version
		}
		if commit != "" {
			d.commit = commit
		}
	}
}

// WithRunnerImage pins the Docker image passed to DockerClient.RunPod,
// overriding config.yaml runner_image reloads for the lifetime of the process.
func WithRunnerImage(image string) Option {
	return func(d *Daemon) {
		if strings.TrimSpace(image) != "" {
			d.runnerImage = strings.TrimSpace(image)
			d.runnerImagePinned = true
		}
	}
}

// WithFallbackRunnerImage sets the non-pinning fallback runner image (such as
// CI_RUNNER_IMAGE) used when neither WithRunnerImage nor config.yaml runner_image is set.
func WithFallbackRunnerImage(image string) Option {
	return func(d *Daemon) {
		if strings.TrimSpace(image) != "" {
			d.fallbackRunnerImage = strings.TrimSpace(image)
		}
	}
}

// WithTokenProviderReloader configures a callback invoked when cfg.Forge changes
// during config.yaml hot-reload to rebuild and atomically swap a ReloadableTokenProvider.
func WithTokenProviderReloader(fn func(config.Config) (auth.TokenProvider, error)) Option {
	return func(d *Daemon) {
		if fn != nil {
			d.tokenProviderReloader = fn
		}
	}
}

// WithRuntimeProfile overrides the runtime profile propagated to spawned runner pods.
func WithRuntimeProfile(profile config.RuntimeProfile) Option {
	return func(d *Daemon) {
		if profile.IsValid() {
			d.runtimeProfile = profile
		}
	}
}

// WithPodNetwork configures per-pod /29 network allocation and orphan sweeping.
func WithPodNetwork(mgr PodNetworkManager) Option {
	return func(d *Daemon) {
		if mgr != nil {
			d.podNet = mgr
		}
	}
}

// WithGitSeed configures bare mirror syncing, one-way seed export, and scratch dir cleanup.
func WithGitSeed(mgr GitSeedManager) Option {
	return func(d *Daemon) {
		if mgr != nil {
			d.gitSeed = mgr
		}
	}
}

// WithRegistryCacheCap configures periodic pull-through registry cache cap enforcement.
func WithRegistryCacheCap(capper RegistryCacheCapper, interval time.Duration) Option {
	return func(d *Daemon) {
		if capper != nil {
			d.registryCache = capper
			if interval > 0 {
				d.registryCapInterval = interval
			} else {
				d.registryCapInterval = DefaultRegistryCapInterval
			}
		}
	}
}

// WithHostCachePruner configures asynchronous LRU pruning for the shared host cache volume.
func WithHostCachePruner(pruner HostCachePruner, interval time.Duration) Option {
	return func(d *Daemon) {
		if pruner != nil {
			d.hostCache = pruner
			if interval > 0 {
				d.hostCachePruneInterval = interval
			} else {
				d.hostCachePruneInterval = DefaultHostCachePruneInterval
			}
		}
	}
}

// WithDirectEgressChecker overrides the fail-closed cidirect0 readiness check.
func WithDirectEgressChecker(fn func(context.Context) error) Option {
	return func(d *Daemon) {
		if fn != nil {
			d.directEgressCheck = fn
		}
	}
}

// WithConfigReload enables automatic SHA-256 config.yaml hot-reloading on each RunOnce tick.
func WithConfigReload(path string) Option {
	return func(d *Daemon) {
		d.configPath = strings.TrimSpace(path)
	}
}

// WithProfileStore overrides the job profile store used to record completed pod metrics.
func WithProfileStore(store *profiles.Store) Option {
	return func(d *Daemon) {
		if store != nil {
			d.profileStore = store
		}
	}
}

const (
	defaultPodMemorySampleTimeout = 5 * time.Second
	defaultPodMemoryPeakTimeout   = 2 * time.Second
)

// WithPodMemoryPeakReader overrides the best-effort pod peak memory reader (in MiB).
func WithPodMemoryPeakReader(fn func(ctx context.Context, podName string) (int, bool)) Option {
	return func(d *Daemon) {
		if fn != nil {
			d.readPodMemoryPeak = fn
		}
	}
}

// WithPodMemorySampler overrides the live pod memory sampler (in MiB).
func WithPodMemorySampler(fn func(ctx context.Context, podNames []string) (map[string]int, error)) Option {
	return func(d *Daemon) {
		if fn != nil {
			d.samplePodMemory = fn
		}
	}
}

type trackedPodMeta struct {
	repo          string
	jobName       string
	workflowSHA   string
	startedAt     time.Time
	peakMemoryMiB int
}

// Daemon coordinates forge polling, pure scheduling, container lifecycle,
// pause persistence, and StatusSnapshot publication.
type Daemon struct {
	cfg                    config.Config
	forge                  forge.Client
	docker                 DockerClient
	tokens                 auth.TokenProvider
	planner                *scheduler.Planner
	sysinfo                *SysInfoReader
	now                    func() time.Time
	logf                   func(string, ...any)
	version                string
	commit                 string
	runnerImage            string
	fallbackRunnerImage    string
	runnerImagePinned      bool
	tokenProviderReloader  func(config.Config) (auth.TokenProvider, error)
	wakeCh                 chan struct{}
	runtimeProfile         config.RuntimeProfile
	podNet                 PodNetworkManager
	gitSeed                GitSeedManager
	registryCache          RegistryCacheCapper
	registryCapInterval    time.Duration
	lastRegistryCapCheck   time.Time
	hostCache              HostCachePruner
	hostCachePruneInterval time.Duration
	lastHostCachePrune     time.Time
	prevActivePods         map[string]bool
	directEgressCheck      func(context.Context) error
	profileStore           *profiles.Store
	readPodMemoryPeak      func(ctx context.Context, podName string) (int, bool)
	samplePodMemory        func(ctx context.Context, podNames []string) (map[string]int, error)
	trackedPods            map[string]trackedPodMeta
	reapedPodNames         map[string]bool

	configPath          string
	lastConfigHash      [32]byte
	hasConfigHash       bool
	baselineFileCfg     config.Config
	hasBaselineFileCfg  bool
	lastFailedConfigErr string
	failedConfigHash    [32]byte
	hasFailedConfigHash bool
	lastWarnStartupHash [32]byte
	hasWarnStartupHash  bool

	tickMu sync.Mutex
	mu     sync.RWMutex
	paused bool
	status StatusSnapshot
}

// NewDaemon initializes a Daemon and loads persisted pause state from Config.Paths.PauseFile.
func NewDaemon(
	cfg config.Config,
	forgeClient forge.Client,
	docker DockerClient,
	tokens auth.TokenProvider,
	opts ...Option,
) (*Daemon, error) {
	if forgeClient == nil {
		return nil, errors.New("forge client must not be nil")
	}
	if docker == nil {
		return nil, errors.New("docker client must not be nil")
	}

	d := &Daemon{
		cfg:                 cfg,
		forge:               forgeClient,
		docker:              docker,
		tokens:              tokens,
		planner:             scheduler.NewPlanner(),
		now:                 time.Now,
		logf:                func(string, ...any) {},
		version:             "dev",
		commit:              "unknown",
		runnerImage:            DefaultRunnerImage,
		wakeCh:                 make(chan struct{}, 1),
		runtimeProfile:         cfg.EffectiveRuntimeProfile(),
		registryCapInterval:    DefaultRegistryCapInterval,
		hostCachePruneInterval: DefaultHostCachePruneInterval,
		directEgressCheck: func(ctx context.Context) error {
			return CheckDirectEgressReady(ctx, defaultCommandRunner)
		},
		trackedPods:       make(map[string]trackedPodMeta),
		reapedPodNames:    make(map[string]bool),
	}
	for _, opt := range opts {
		opt(d)
	}
	if !d.runtimeProfile.IsVM() {
		if d.readPodMemoryPeak == nil {
			d.readPodMemoryPeak = readContainerMemoryPeakMiB
		}
		if d.samplePodMemory == nil {
			if sampler, ok := docker.(PodMemorySampler); ok {
				d.samplePodMemory = sampler.SamplePodMemoryMiB
			}
		}
	}
	if !d.runnerImagePinned {
		if img := strings.TrimSpace(cfg.RunnerImage); img != "" {
			d.runnerImage = img
		} else if d.fallbackRunnerImage != "" {
			d.runnerImage = d.fallbackRunnerImage
		}
	}
	if d.sysinfo == nil {
		d.sysinfo = NewSysInfoReader(cfg, d.logf)
	}
	if d.profileStore == nil && strings.TrimSpace(cfg.Paths.StateDir) != "" {
		store := profiles.NewStore(filepath.Join(cfg.Paths.StateDir, "job-profiles.json"), profiles.DefaultMaxSamples)
		if loadErr := store.Load(); loadErr != nil {
			d.logf("job profile store load warning: %v", loadErr)
		}
		d.profileStore = store
	}
	if d.configPath != "" {
		if data, readErr := os.ReadFile(d.configPath); readErr == nil {
			sum := sha256.Sum256(data)
			if parsed, parseErr := config.Parse(data); parseErr == nil {
				parsed.Paths.ConfigFile = d.configPath
				d.lastConfigHash = sum
				d.hasConfigHash = true
				d.baselineFileCfg = cloneConfig(parsed)
				d.hasBaselineFileCfg = true
			}
		}
	}

	paused, err := readPauseFileExists(cfg.Paths.PauseFile)
	if err != nil {
		return nil, fmt.Errorf("check pause file %q: %w", cfg.Paths.PauseFile, err)
	}
	ownerTokens := make([]auth.OwnerTokenMeta, 0)
	locked := true
	if d.tokens != nil {
		owners, listErr := d.tokens.ListOwners()
		if listErr != nil {
			if !errors.Is(listErr, os.ErrNotExist) {
				d.logf("cannot list owner tokens: %v", listErr)
			}
		} else if len(owners) > 0 {
			ownerTokens = owners
			locked = false
		}
	}
	waiting := "starting"
	d.paused = paused
	d.status = newEmptyStatusSnapshot(cfg, d.now(), paused, d.version, d.commit)
	d.status.Locked = locked
	d.status.OwnerTokens = ownerTokens
	d.status.Waiting = &waiting
	return d, nil
}

func readPauseFileExists(pauseFile string) (bool, error) {
	if strings.TrimSpace(pauseFile) == "" {
		return false, nil
	}
	info, err := os.Lstat(pauseFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("pause file %q must not be a symlink", pauseFile)
	}
	return true, nil
}

// Paused returns whether new runner spawns are currently paused.
func (d *Daemon) Paused() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.paused
}

// Pause persists Config.Paths.PauseFile (0600), signals the run loop to wake,
// and stops new runner spawns while continuing active pod monitoring and reaping.
func (d *Daemon) Pause() (time.Time, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if pauseFile := strings.TrimSpace(d.cfg.Paths.PauseFile); pauseFile != "" {
		if err := writePauseFile0600(pauseFile); err != nil {
			return time.Time{}, err
		}
	}
	pausedAt := d.now().UTC()
	d.paused = true
	d.status.Paused = true
	if d.wakeCh != nil {
		select {
		case d.wakeCh <- struct{}{}:
		default:
		}
	}
	return pausedAt, nil
}

// Resume removes Config.Paths.PauseFile and allows new runner spawns.
func (d *Daemon) Resume() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if pauseFile := strings.TrimSpace(d.cfg.Paths.PauseFile); pauseFile != "" {
		if info, err := os.Lstat(pauseFile); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("pause file %q must not be a symlink", pauseFile)
		}
		if err := os.Remove(pauseFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove pause file %q: %w", pauseFile, err)
		}
	}
	d.paused = false
	d.status.Paused = false
	return nil
}

func writePauseFile0600(pauseFile string) error {
	dir := filepath.Dir(pauseFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create pause dir %q: %w", dir, err)
	}
	if info, err := os.Lstat(pauseFile); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("pause file %q must not be a symlink", pauseFile)
		}
		if info.IsDir() {
			return fmt.Errorf("pause file %q is a directory", pauseFile)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat pause file %q: %w", pauseFile, err)
	}

	if err := os.WriteFile(pauseFile, []byte("paused\n"), 0o600); err != nil {
		return fmt.Errorf("write pause file %q: %w", pauseFile, err)
	}
	if err := os.Chmod(pauseFile, 0o600); err != nil {
		return fmt.Errorf("chmod pause file %q: %w", pauseFile, err)
	}
	return nil
}

// Snapshot returns a thread-safe deep copy of the latest StatusSnapshot.
func (d *Daemon) Snapshot() StatusSnapshot {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.status.Clone()
}

// Run executes scheduling ticks until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	if d.hostCache != nil {
		defer d.hostCache.WaitAsync()
	}
	if d.podNet != nil && !d.runtimeProfile.IsVM() {
		if err := d.podNet.Reconcile(ctx); err != nil {
			d.logf("pod network reconcile warning: %v", err)
		}
	}
	for {
		wait, _ := d.RunOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if wait <= 0 {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-d.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// RunOnce executes a single poll-plan-act tick and returns the recommended wait
// interval until the next tick.
func (d *Daemon) RunOnce(ctx context.Context) (time.Duration, error) {
	d.tickMu.Lock()
	defer d.tickMu.Unlock()

	d.maybeReloadConfig()
	cfg := d.currentConfig()

	now := d.now().UTC()
	paused := d.Paused()
	metrics := d.sysinfo.Read(cfg)

	tickCfg := cfg
	tickCfg.MemoryFloorMiB = metrics.MemoryFloorMB
	tickCfg.MaxLoadAvg = metrics.LoadCeiling

	ownerTokens := make([]auth.OwnerTokenMeta, 0)
	locked := true
	if d.tokens != nil {
		owners, err := d.tokens.ListOwners()
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				d.logf("cannot list owner tokens: %v", err)
			}
		} else if len(owners) > 0 {
			ownerTokens = owners
			locked = false
		}
	}

	activePods, err := d.docker.ListPods(ctx)
	if err != nil {
		d.logf("docker list pods failed: %v", err)
		waiting := "docker"
		snap := StatusSnapshot{
			Schema:            StatusSchemaVersion,
			TS:                now,
			Locked:            locked,
			Paused:            paused,
			Commit:            d.commit,
			Version:           d.version,
			OwnerTokens:       ownerTokens,
			Slots:             buildSlotsStatus(tickCfg, nil),
			Pool:              buildPoolStatus(tickCfg, 0, 0),
			Pods:              make([]PodStatus, 0),
			Queue:             make([]QueueItemStatus, 0),
			NonLocalQueued:    0,
			RateLimit:         normalizeRateLimits(d.forge.RateLimits()),
			MemoryAvailableMB: metrics.MemoryAvailMB,
			MemoryFloorMB:     metrics.MemoryFloorMB,
			Load:              metrics.LoadAvg1m,
			LoadCeiling:       metrics.LoadCeiling,
			CacheBytes:        d.cachedHostBytes(),
			CacheMaxBytes:     tickCfg.CacheMaxBytes(),
			Waiting:           &waiting,
			Repos:             make([]RepoStatus, 0),
		}
		d.setSnapshot(snap)
		return d.NextPollInterval(0, 0, now), err
	}

	earlyUsedSlots := make(map[config.SlotClass]int, 3)
	earlyPoolMemUsed := 0
	earlyPoolCPUsUsed := 0
	earlyPods := make([]PodStatus, 0, len(activePods))
	for _, pod := range activePods {
		earlyUsedSlots[pod.SlotClass]++
		if spec, ok := tickCfg.SlotSpecFor(pod.SlotClass); ok {
			earlyPoolMemUsed += spec.MemoryMiB
			earlyPoolCPUsUsed += spec.CPUs
		}
		jobClass := pod.JobClass
		if jobClass == "" {
			jobClass = pod.SlotClass
		}
		earlyPods = append(earlyPods, PodStatus{
			Name:           pod.Name,
			Repo:           pod.Repo,
			SlotClass:      pod.SlotClass,
			JobClass:       jobClass,
			MaxBusySeconds: int(tickCfg.MaxBusyFor(jobClass).Seconds()),
			CreatedAt:      pod.CreatedAt.UTC(),
		})
	}
	var earlyWaiting *string
	if paused {
		w := "paused"
		earlyWaiting = &w
	}
	d.setSnapshot(StatusSnapshot{
		Schema:            StatusSchemaVersion,
		TS:                now,
		Locked:            locked,
		Paused:            paused,
		Commit:            d.commit,
		Version:           d.version,
		OwnerTokens:       ownerTokens,
		Slots:             buildSlotsStatus(tickCfg, earlyUsedSlots),
		Pool:              buildPoolStatus(tickCfg, earlyPoolMemUsed, earlyPoolCPUsUsed),
		Pods:              earlyPods,
		Queue:             make([]QueueItemStatus, 0),
		NonLocalQueued:    0,
		RateLimit:         normalizeRateLimits(d.forge.RateLimits()),
		MemoryAvailableMB: metrics.MemoryAvailMB,
		MemoryFloorMB:     metrics.MemoryFloorMB,
		Load:              metrics.LoadAvg1m,
		LoadCeiling:       metrics.LoadCeiling,
		CacheBytes:        d.cachedHostBytes(),
		CacheMaxBytes:     tickCfg.CacheMaxBytes(),
		Waiting:           earlyWaiting,
		Repos:             make([]RepoStatus, 0),
	})

	d.sampleActivePodMemory(ctx, activePods)
	d.recordCompletedPodProfiles(ctx, activePods, now)

	if cleanErr := d.docker.CleanupExitedPods(ctx); cleanErr != nil {
		d.logf("docker cleanup exited pods warning: %v", cleanErr)
	}

	activePodRepos := make(map[string]bool, len(activePods))
	for _, pod := range activePods {
		if pod.Repo != "" {
			activePodRepos[pod.Repo] = true
		}
	}

	repoSnapshots := make(map[string]scheduler.RepoSnapshot, len(cfg.Repos))
	repoStatuses := make([]RepoStatus, 0, len(cfg.Repos))
	runMeta := make(map[int64]forge.WorkflowRun)
	jobNameByID := make(map[int64]string)
	jobSHAByID := make(map[int64]string)

	for _, repo := range cfg.Repos {
		if err := d.forge.CheckPrivate(ctx, repo); err != nil {
			d.logf("%s: private check failed: %v", repo, err)
			repoSnapshots[repo] = scheduler.RepoSnapshot{PollOK: false}
			repoStatuses = append(repoStatuses, RepoStatus{Repo: repo, Private: false, PollOK: false})
			continue
		}

		runs, err := d.forge.ListQueuedRuns(ctx, repo)
		if err != nil {
			d.logf("%s: list queued runs failed: %v", repo, err)
			repoSnapshots[repo] = scheduler.RepoSnapshot{PollOK: false}
			repoStatuses = append(repoStatuses, RepoStatus{Repo: repo, Private: true, PollOK: false})
			continue
		}

		repoJobs := make([]forge.WorkflowJob, 0)
		jobsOK := true
		for _, run := range runs {
			runMeta[run.ID] = run
			jobs, jErr := d.forge.ListRunJobs(ctx, repo, run.ID)
			if jErr != nil {
				d.logf("%s: list jobs for run %d failed: %v", repo, run.ID, jErr)
				jobsOK = false
				break
			}
			for _, job := range jobs {
				jobNameByID[job.ID] = job.Name
				jobSHAByID[job.ID] = run.HeadSHA
			}
			repoJobs = append(repoJobs, jobs...)
		}
		if !jobsOK {
			repoSnapshots[repo] = scheduler.RepoSnapshot{PollOK: false}
			repoStatuses = append(repoStatuses, RepoStatus{Repo: repo, Private: true, PollOK: false})
			continue
		}

		var runners []forge.Runner
		if activePodRepos[repo] || len(runs) > 0 {
			runners, err = d.forge.ListRunners(ctx, repo)
			if err != nil {
				d.logf("%s: list runners failed: %v", repo, err)
				repoSnapshots[repo] = scheduler.RepoSnapshot{PollOK: false}
				repoStatuses = append(repoStatuses, RepoStatus{Repo: repo, Private: true, PollOK: false})
				continue
			}
		}

		repoSnapshots[repo] = scheduler.RepoSnapshot{
			PollOK:     true,
			QueuedJobs: repoJobs,
			Runners:    runners,
		}
		repoStatuses = append(repoStatuses, RepoStatus{Repo: repo, Private: true, PollOK: true})
	}

	paused = d.Paused()

	runHeadSHAs := make(map[int64]string, len(runMeta))
	for runID, run := range runMeta {
		runHeadSHAs[runID] = run.HeadSHA
	}
	plannerPods := make([]scheduler.PodState, len(activePods))
	copy(plannerPods, activePods)
	d.mu.Lock()
	for i := range plannerPods {
		if meta, ok := d.trackedPods[podTrackingKey(plannerPods[i])]; ok {
			plannerPods[i].JobName = meta.jobName
			plannerPods[i].WorkflowSHA = meta.workflowSHA
		}
	}
	d.mu.Unlock()

	plan := d.planner.PlanTick(scheduler.TickInput{
		Now:           now,
		Config:        tickCfg,
		Paused:        paused,
		MemoryAvailMB: metrics.MemoryAvailMB,
		LoadAvg1m:     metrics.LoadAvg1m,
		ActivePods:    plannerPods,
		Profiles:      d.profileStore,
		RunHeadSHAs:   runHeadSHAs,
		RepoSnapshots: repoSnapshots,
	})

	reapedPods := make(map[string]bool)
	for _, reap := range plan.Reaps {
		if reap.RequiresDeleteBeforeTerm {
			if reap.RunnerID > 0 {
				res, delErr := d.forge.DeleteRunner(ctx, reap.Repo, reap.RunnerID)
				if delErr != nil {
					d.logf("%s: cold_quiet abort for %s (runner %d delete error: %v)", reap.Repo, reap.PodName, reap.RunnerID, delErr)
					continue
				}
				if res == forge.BusyConflict {
					d.logf("%s: cold_quiet abort for %s (runner %d busy 422)", reap.Repo, reap.PodName, reap.RunnerID)
					continue
				}
				if res != forge.Deleted && res != forge.NotFound {
					d.logf("%s: cold_quiet abort for %s (unexpected delete result %q)", reap.Repo, reap.PodName, res)
					continue
				}
			}

			if stopErr := d.docker.StopPod(ctx, reap.PodName); stopErr != nil {
				d.logf("%s: cold_quiet StopPod %s failed: %v", reap.Repo, reap.PodName, stopErr)
				continue
			}
			if reap.JobID != 0 {
				d.planner.ClearIssued(reap.JobID)
			}
			reapedPods[reap.PodName] = true
			continue
		}

		// max_busy_seconds enforcement: force remove hung container, best-effort runner DELETE, clear issued.
		if rmErr := d.docker.ForceRemovePod(ctx, reap.PodName); rmErr != nil {
			d.logf("%s: max_busy ForceRemovePod %s failed: %v", reap.Repo, reap.PodName, rmErr)
			continue
		}
		if reap.RunnerID > 0 {
			if _, delErr := d.forge.DeleteRunner(ctx, reap.Repo, reap.RunnerID); delErr != nil {
				d.logf("%s: max_busy best-effort delete runner %d warning: %v", reap.Repo, reap.RunnerID, delErr)
			}
		}
		if reap.JobID != 0 {
			d.planner.ClearIssued(reap.JobID)
		}
		reapedPods[reap.PodName] = true
	}
	if len(reapedPods) > 0 {
		if d.reapedPodNames == nil {
			d.reapedPodNames = make(map[string]bool, len(reapedPods))
		}
		for podName := range reapedPods {
			d.reapedPodNames[podName] = true
		}
	}

	isVM := d.runtimeProfile.IsVM()
	spawnedPods := make([]scheduler.PodState, 0, len(plan.Spawns))
	spawnedJobIDs := make(map[int64]bool, len(plan.Spawns))
	for i, sp := range plan.Spawns {
		if d.Paused() {
			for _, rem := range plan.Spawns[i:] {
				d.planner.ClearIssued(rem.JobID)
			}
			paused = true
			if plan.Waiting == "" {
				plan.Waiting = "paused"
			}
			break
		}

		egressMode := cfg.EffectiveEgressMode(sp.Repo)
		if egressMode == config.EgressModeDirect && !isVM {
			if checkErr := d.directEgressCheck(ctx); checkErr != nil {
				d.planner.ClearIssued(sp.JobID)
				d.logf("%s: direct egress check failed for job %d (rolled back issued): %v", sp.Repo, sp.JobID, checkErr)
				continue
			}
		}

		jit, jitErr := d.forge.CreateJITConfig(ctx, sp.Repo, sp.RunnerName, sp.JobLabels)
		if jitErr != nil {
			d.planner.ClearIssued(sp.JobID)
			d.logf("%s: CreateJITConfig for job %d failed (rolled back issued): %v", sp.Repo, sp.JobID, jitErr)
			continue
		}

		if d.Paused() {
			for _, rem := range plan.Spawns[i:] {
				d.planner.ClearIssued(rem.JobID)
			}
			paused = true
			if plan.Waiting == "" {
				plan.Waiting = "paused"
			}
			break
		}

		spec := RunPodSpec{
			Name:           sp.RunnerName,
			Image:          d.effectiveRunnerImage(),
			RuntimeProfile: d.runtimeProfile,
			JITConfig:      jit,
			Repo:           sp.Repo,
			JobID:          sp.JobID,
			RunnerID:       sp.RunnerName,
			SlotClass:      sp.SlotClass,
			JobClass:       sp.JobClass,
			CPUs:           sp.CPUs,
			MemoryMiB:      sp.MemoryMiB,
			AutoRemove:     false,
			StopTimeout:    DefaultStopTimeoutSeconds,
			EgressMode:     egressMode,
		}

		var allocatedNet string
		if !isVM && egressMode == config.EgressModeDirect {
			spec.Network = network.DirectBridgeName
		} else if !isVM && d.podNet != nil {
			netAlloc, netErr := d.podNet.Allocate(ctx, sp.RunnerName)
			if netErr != nil {
				d.planner.ClearIssued(sp.JobID)
				d.logf("%s: allocate pod network for job %d failed (rolled back issued): %v", sp.Repo, sp.JobID, netErr)
				continue
			}
			allocatedNet = netAlloc.Network
			spec.Network = netAlloc.Network
			spec.IPv4 = netAlloc.PodIP
			spec.EgressProxy = netAlloc.EgressProxy
			spec.RegistryMirror = netAlloc.RegistryMirror
		}

		preparedSeed := false
		if d.gitSeed != nil {
			owner, repoName, _ := strings.Cut(sp.Repo, "/")
			var token string
			if d.tokens != nil && owner != "" {
				var tok string
				var tokErr error
				if gitTP, ok := d.tokens.(auth.GitReadTokenProvider); ok {
					tok, tokErr = gitTP.GetGitReadToken(owner, repoName)
				} else {
					tok, tokErr = d.tokens.GetToken(owner)
				}
				if tokErr != nil {
					d.logf("git-seed: token unavailable for %s/%s (pod=%s), continuing without seed: %v", owner, repoName, sp.RunnerName, tokErr)
				} else {
					token = tok
				}
			}
			scratchDir, seedErr := d.gitSeed.Prepare(ctx, sp.RunnerName, owner, repoName, token)
			if seedErr != nil {
				if allocatedNet != "" && d.podNet != nil {
					if relErr := d.podNet.Release(ctx, allocatedNet); relErr != nil {
						d.logf("%s: rollback pod network %s failed: %v", sp.Repo, allocatedNet, relErr)
					}
				}
				d.planner.ClearIssued(sp.JobID)
				d.logf("%s: prepare git seed for job %d failed (rolled back): %v", sp.Repo, sp.JobID, seedErr)
				continue
			}
			preparedSeed = true
			spec.ScratchDir = scratchDir
		}

		if d.Paused() {
			if preparedSeed && d.gitSeed != nil {
				if cleanErr := d.gitSeed.Cleanup(sp.RunnerName); cleanErr != nil {
					d.logf("%s: rollback scratch dir for %s failed: %v", sp.Repo, sp.RunnerName, cleanErr)
				}
			}
			if allocatedNet != "" && d.podNet != nil {
				if relErr := d.podNet.Release(ctx, allocatedNet); relErr != nil {
					d.logf("%s: rollback pod network %s failed: %v", sp.Repo, allocatedNet, relErr)
				}
			}
			for _, rem := range plan.Spawns[i:] {
				d.planner.ClearIssued(rem.JobID)
			}
			paused = true
			if plan.Waiting == "" {
				plan.Waiting = "paused"
			}
			break
		}

		runErr := d.docker.RunPod(ctx, spec)
		if runErr != nil {
			if preparedSeed && d.gitSeed != nil {
				if cleanErr := d.gitSeed.Cleanup(sp.RunnerName); cleanErr != nil {
					d.logf("%s: rollback scratch dir for %s failed: %v", sp.Repo, sp.RunnerName, cleanErr)
				}
			}
			if allocatedNet != "" && d.podNet != nil {
				if relErr := d.podNet.Release(ctx, allocatedNet); relErr != nil {
					d.logf("%s: rollback pod network %s failed: %v", sp.Repo, allocatedNet, relErr)
				}
			}
			d.planner.ClearIssued(sp.JobID)
			if errors.Is(runErr, vm.ErrCapacityReached) {
				plan.Waiting = "slots"
			}
			d.logf("%s: RunPod for job %d failed (rolled back issued): %v", sp.Repo, sp.JobID, runErr)
			continue
		}

		spawnedJobIDs[sp.JobID] = true
		if d.trackedPods == nil {
			d.trackedPods = make(map[string]trackedPodMeta)
		}
		d.trackedPods[sp.RunnerName] = trackedPodMeta{
			repo:        sp.Repo,
			jobName:     jobNameByID[sp.JobID],
			workflowSHA: jobSHAByID[sp.JobID],
			startedAt:   now,
		}
		delete(d.reapedPodNames, sp.RunnerName)
		spawnedPods = append(spawnedPods, scheduler.PodState{
			Name:       sp.RunnerName,
			Repo:       sp.Repo,
			RunnerName: sp.RunnerName,
			JobID:      sp.JobID,
			SlotClass:  sp.SlotClass,
			JobClass:   sp.JobClass,
			CreatedAt:  now,
		})
	}

	finalPods := make([]scheduler.PodState, 0, len(activePods)+len(spawnedPods))
	for _, pod := range activePods {
		if !reapedPods[pod.Name] {
			finalPods = append(finalPods, pod)
		}
	}
	finalPods = append(finalPods, spawnedPods...)

	runPodNet := d.podNet != nil && !isVM
	if runPodNet || d.gitSeed != nil {
		activePodNames := make(map[string]bool, len(finalPods))
		for _, pod := range finalPods {
			if pod.Name != "" {
				activePodNames[pod.Name] = true
			}
			if pod.RunnerName != "" {
				activePodNames[pod.RunnerName] = true
			}
		}
		if runPodNet {
			if sweepErr := d.podNet.SweepOrphans(ctx, activePodNames); sweepErr != nil {
				d.logf("pod network orphan sweep warning: %v", sweepErr)
			}
		}
		if d.gitSeed != nil {
			if sweepErr := d.gitSeed.SweepOrphans(activePodNames); sweepErr != nil {
				d.logf("pod scratch orphan sweep warning: %v", sweepErr)
			}
		}
	}

	if d.registryCache != nil && (d.lastRegistryCapCheck.IsZero() || now.Sub(d.lastRegistryCapCheck) >= d.registryCapInterval) {
		d.lastRegistryCapCheck = now
		if capErr := d.registryCache.Enforce(ctx); capErr != nil {
			d.logf("registry cache cap enforcement warning: %v", capErr)
		}
	}

	currentActivePods := make(map[string]bool, len(finalPods))
	for _, pod := range finalPods {
		if key := podTrackingKey(pod); key != "" {
			currentActivePods[key] = true
		}
	}
	podExited := false
	for podName := range d.prevActivePods {
		if !currentActivePods[podName] {
			podExited = true
			break
		}
	}
	d.prevActivePods = currentActivePods

	if d.hostCache != nil && (d.lastHostCachePrune.IsZero() || now.Sub(d.lastHostCachePrune) >= d.hostCachePruneInterval || podExited) {
		d.lastHostCachePrune = now
		d.hostCache.TriggerAsync(ctx)
	}

	usedSlots := make(map[config.SlotClass]int, 3)
	poolMemUsed := 0
	poolCPUsUsed := 0
	podStatuses := make([]PodStatus, 0, len(finalPods))
	for _, pod := range finalPods {
		usedSlots[pod.SlotClass]++
		if spec, ok := tickCfg.SlotSpecFor(pod.SlotClass); ok {
			poolMemUsed += spec.MemoryMiB
			poolCPUsUsed += spec.CPUs
		}
		jobClass := pod.JobClass
		if jobClass == "" {
			jobClass = pod.SlotClass
		}
		busyDur, isBusy := plan.ActiveBusy[pod.RunnerName]
		busySeconds := 0
		if isBusy && busyDur > 0 {
			busySeconds = int(busyDur.Seconds())
		}
		podStatuses = append(podStatuses, PodStatus{
			Name:           pod.Name,
			Repo:           pod.Repo,
			SlotClass:      pod.SlotClass,
			JobClass:       jobClass,
			Busy:           isBusy,
			BusySeconds:    busySeconds,
			MaxBusySeconds: int(tickCfg.MaxBusyFor(jobClass).Seconds()),
			CreatedAt:      pod.CreatedAt.UTC(),
		})
	}

	queueStatuses := make([]QueueItemStatus, 0, len(plan.EligibleQueue))
	for _, item := range plan.EligibleQueue {
		if spawnedJobIDs[item.Job.ID] {
			continue
		}
		var namePtr *string
		var branchPtr *string
		if rm, ok := runMeta[item.Job.RunID]; ok {
			if rm.Name != "" {
				n := rm.Name
				namePtr = &n
			}
			if rm.HeadBranch != "" {
				b := rm.HeadBranch
				branchPtr = &b
			}
		}
		if namePtr == nil && item.Job.Name != "" {
			n := item.Job.Name
			namePtr = &n
		}
		queueStatuses = append(queueStatuses, QueueItemStatus{
			Repo:   item.Repo,
			Class:  item.Class,
			Since:  item.Anchor.UTC(),
			RunID:  item.Job.RunID,
			JobID:  item.Job.ID,
			Name:   namePtr,
			Branch: branchPtr,
		})
	}

	var waitingPtr *string
	if plan.Waiting != "" {
		w := plan.Waiting
		waitingPtr = &w
	}

	snap := StatusSnapshot{
		Schema:            StatusSchemaVersion,
		TS:                now,
		Locked:            locked,
		Paused:            paused,
		Commit:            d.commit,
		Version:           d.version,
		OwnerTokens:       ownerTokens,
		Slots:             buildSlotsStatus(tickCfg, usedSlots),
		Pool:              buildPoolStatus(tickCfg, poolMemUsed, poolCPUsUsed),
		Pods:              podStatuses,
		Queue:             queueStatuses,
		NonLocalQueued:    plan.NonLocalQueued,
		RateLimit:         normalizeRateLimits(d.forge.RateLimits()),
		Draining:          plan.Draining,
		MemoryAvailableMB: metrics.MemoryAvailMB,
		MemoryFloorMB:     metrics.MemoryFloorMB,
		Load:              metrics.LoadAvg1m,
		LoadCeiling:       metrics.LoadCeiling,
		CacheBytes:        d.cachedHostBytes(),
		CacheMaxBytes:     tickCfg.CacheMaxBytes(),
		Waiting:           waitingPtr,
		Repos:             repoStatuses,
	}
	d.setSnapshot(snap)

	return d.NextPollInterval(len(finalPods), len(queueStatuses), now), nil
}

// NextPollInterval chooses between IdlePollIntervalSeconds and PollIntervalSeconds,
// clamped by the earliest circuit-breaker reset when all configured owners are open.
func (d *Daemon) NextPollInterval(activePodsCount, localQueuedCount int, now time.Time) time.Duration {
	d.mu.RLock()
	idleSec := d.cfg.IdlePollIntervalSeconds
	activeSec := d.cfg.PollIntervalSeconds
	repos := slices.Clone(d.cfg.Repos)
	d.mu.RUnlock()

	if idleSec <= 0 {
		idleSec = 30
	}
	if activeSec <= 0 {
		activeSec = 20
	}

	interval := time.Duration(activeSec) * time.Second
	if activePodsCount == 0 && localQueuedCount == 0 {
		interval = time.Duration(idleSec) * time.Second
	}

	owners := configuredOwners(repos)
	if len(owners) == 0 {
		return interval
	}

	rateLimits := normalizeRateLimits(d.forge.RateLimits())
	var earliestReset time.Duration
	allOpen := true
	for _, owner := range owners {
		rl, ok := rateLimits[owner]
		if !ok || !rl.Throttled || rl.ResetAt == nil {
			allOpen = false
			break
		}
		wait := rl.ResetAt.Sub(now)
		if wait <= 0 {
			allOpen = false
			break
		}
		if earliestReset == 0 || wait < earliestReset {
			earliestReset = wait
		}
	}

	if allOpen && earliestReset > 0 {
		if earliestReset > forge.DefaultMaxBreakerPause {
			earliestReset = forge.DefaultMaxBreakerPause
		}
		if earliestReset > interval {
			return earliestReset
		}
	}
	return interval
}

func (d *Daemon) effectiveRunnerImage() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if strings.TrimSpace(d.runnerImage) != "" {
		return strings.TrimSpace(d.runnerImage)
	}
	return DefaultRunnerImage
}

func (d *Daemon) currentConfig() config.Config {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return cloneConfig(d.cfg)
}

func (d *Daemon) maybeReloadConfig() {
	if d.configPath == "" {
		return
	}

	data, err := os.ReadFile(d.configPath)
	if err != nil {
		errMsg := err.Error()
		if d.lastFailedConfigErr != errMsg {
			d.logf("config reload failed (keeping active config): read %s: %v", d.configPath, err)
			d.lastFailedConfigErr = errMsg
		}
		d.hasFailedConfigHash = false
		d.failedConfigHash = [32]byte{}
		return
	}

	sum := sha256.Sum256(data)
	if d.hasConfigHash && sum == d.lastConfigHash {
		d.lastFailedConfigErr = ""
		d.hasFailedConfigHash = false
		d.failedConfigHash = [32]byte{}
		return
	}

	newCfg, err := config.Parse(data)
	if err != nil {
		if !d.hasFailedConfigHash || sum != d.failedConfigHash {
			d.logf("config reload failed (keeping active config): %v", err)
			d.hasFailedConfigHash = true
			d.failedConfigHash = sum
		}
		d.lastFailedConfigErr = ""
		return
	}
	newCfg.Paths.ConfigFile = d.configPath

	if !d.hasBaselineFileCfg {
		d.baselineFileCfg = cloneConfig(newCfg)
		d.hasBaselineFileCfg = true
	} else if changedStartup := startupBoundChanges(d.baselineFileCfg, newCfg); len(changedStartup) > 0 {
		if !d.hasWarnStartupHash || sum != d.lastWarnStartupHash {
			d.logf("config reload warning: startup-bound fields (%s) require orchestrator restart; keeping active startup values",
				strings.Join(changedStartup, ", "))
			d.hasWarnStartupHash = true
			d.lastWarnStartupHash = sum
		}
	} else {
		d.hasWarnStartupHash = false
		d.lastWarnStartupHash = [32]byte{}
	}

	d.mu.Lock()
	prevCfg := d.cfg
	mergedCfg := mergeReloadedConfig(prevCfg, newCfg)
	forgeChanged := !forgeConfigEqual(prevCfg.Forge, mergedCfg.Forge)
	changedRuntime := !runtimeConfigEqual(prevCfg, mergedCfg)
	if d.tokenProviderReloader != nil && forgeChanged {
		// Keep previous Forge until the token provider reload succeeds.
		mergedCfg.Forge = cloneForgeConfig(prevCfg.Forge)
	}
	d.cfg = mergedCfg
	if !d.runnerImagePinned {
		if img := strings.TrimSpace(mergedCfg.RunnerImage); img != "" {
			d.runnerImage = img
		} else if d.fallbackRunnerImage != "" {
			d.runnerImage = d.fallbackRunnerImage
		} else {
			d.runnerImage = DefaultRunnerImage
		}
	}
	d.mu.Unlock()

	if d.tokenProviderReloader != nil && forgeChanged {
		candidateCfg := cloneConfig(mergedCfg)
		candidateCfg.Forge = cloneForgeConfig(newCfg.Forge)
		nextProvider, relErr := d.tokenProviderReloader(candidateCfg)
		if relErr != nil {
			d.logf("config reload warning: forge token provider reload failed (keeping active provider): %v", relErr)
		} else if rp, ok := d.tokens.(*auth.ReloadableTokenProvider); ok {
			rp.Replace(nextProvider)
			d.mu.Lock()
			d.cfg.Forge = cloneForgeConfig(newCfg.Forge)
			d.mu.Unlock()
			mergedCfg.Forge = cloneForgeConfig(newCfg.Forge)
		}
	}

	if d.hostCache != nil {
		d.hostCache.SetMaxBytes(mergedCfg.CacheMaxBytes())
	}

	wasHasConfigHash := d.hasConfigHash
	d.lastConfigHash = sum
	d.hasConfigHash = true
	d.lastFailedConfigErr = ""
	d.hasFailedConfigHash = false
	d.failedConfigHash = [32]byte{}

	if wasHasConfigHash || changedRuntime {
		d.logf("reloaded config from %s", d.configPath)
	}
}

func cloneVMConfig(vmCfg config.VMConfig) config.VMConfig {
	out := vmCfg
	if vmCfg.Headless != nil {
		v := *vmCfg.Headless
		out.Headless = &v
	}
	return out
}

func cloneYAMLNode(n yaml.Node) yaml.Node {
	out := n
	if n.Content != nil {
		out.Content = make([]*yaml.Node, len(n.Content))
		for i, child := range n.Content {
			if child != nil {
				cp := cloneYAMLNode(*child)
				out.Content[i] = &cp
			}
		}
	}
	return out
}

func cloneForgeConfig(in map[string]yaml.Node) map[string]yaml.Node {
	if in == nil {
		return nil
	}
	out := make(map[string]yaml.Node, len(in))
	for k, v := range in {
		out[k] = cloneYAMLNode(v)
	}
	return out
}

func forgeConfigEqual(a, b map[string]yaml.Node) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func cloneConfig(cfg config.Config) config.Config {
	out := cfg
	out.VM = cloneVMConfig(cfg.VM)
	if cfg.RepoEgressModes != nil {
		out.RepoEgressModes = maps.Clone(cfg.RepoEgressModes)
	}
	if cfg.Repos != nil {
		out.Repos = slices.Clone(cfg.Repos)
	}
	if cfg.LabelAliases != nil {
		out.LabelAliases = maps.Clone(cfg.LabelAliases)
	}
	if cfg.Forge != nil {
		out.Forge = cloneForgeConfig(cfg.Forge)
	}
	return out
}

func mergeReloadedConfig(base, reloaded config.Config) config.Config {
	out := cloneConfig(base)
	out.VM = cloneVMConfig(base.VM)
	out.HostTag = reloaded.HostTag
	out.EgressMode = reloaded.EgressMode
	out.RepoEgressModes = maps.Clone(reloaded.RepoEgressModes)
	out.CacheMaxGB = reloaded.CacheMaxGB
	out.Repos = slices.Clone(reloaded.Repos)
	out.Slots = reloaded.Slots
	out.LabelAliases = maps.Clone(reloaded.LabelAliases)
	out.ProfileMemoryHeadroom = reloaded.ProfileMemoryHeadroom
	out.ProfileMinMemoryMiB = reloaded.ProfileMinMemoryMiB
	out.MemoryFloorMiB = reloaded.MemoryFloorMiB
	out.MaxLoadAvg = reloaded.MaxLoadAvg
	out.PollIntervalSeconds = reloaded.PollIntervalSeconds
	out.IdlePollIntervalSeconds = reloaded.IdlePollIntervalSeconds
	out.BootGraceSeconds = reloaded.BootGraceSeconds
	out.ClaimDelaySeconds = reloaded.ClaimDelaySeconds
	out.ColdQuietTicks = reloaded.ColdQuietTicks
	out.MegaDrainWarnSeconds = reloaded.MegaDrainWarnSeconds
	out.MaxBusySeconds = reloaded.MaxBusySeconds
	out.RunnerImage = reloaded.RunnerImage
	out.Forge = cloneForgeConfig(reloaded.Forge)
	return out
}

func startupBoundChanges(baseline, candidate config.Config) []string {
	var changed []string
	if baseline.RuntimeProfile != candidate.RuntimeProfile {
		changed = append(changed, "runtime_profile")
	}
	if !reflect.DeepEqual(baseline.VM, candidate.VM) {
		changed = append(changed, "vm")
	}
	if baseline.ControlAddr != candidate.ControlAddr {
		changed = append(changed, "control_addr")
	}
	if baseline.ControlSocket != candidate.ControlSocket {
		changed = append(changed, "control_socket")
	}
	if !reflect.DeepEqual(baseline.Paths, candidate.Paths) {
		changed = append(changed, "paths")
	}
	return changed
}

func runtimeConfigEqual(a, b config.Config) bool {
	return a.HostTag == b.HostTag &&
		a.EgressMode == b.EgressMode &&
		maps.Equal(a.RepoEgressModes, b.RepoEgressModes) &&
		a.CacheMaxGB == b.CacheMaxGB &&
		slices.Equal(a.Repos, b.Repos) &&
		a.Slots == b.Slots &&
		maps.Equal(a.LabelAliases, b.LabelAliases) &&
		a.ProfileMemoryHeadroom == b.ProfileMemoryHeadroom &&
		a.ProfileMinMemoryMiB == b.ProfileMinMemoryMiB &&
		a.MemoryFloorMiB == b.MemoryFloorMiB &&
		a.MaxLoadAvg == b.MaxLoadAvg &&
		a.PollIntervalSeconds == b.PollIntervalSeconds &&
		a.IdlePollIntervalSeconds == b.IdlePollIntervalSeconds &&
		a.BootGraceSeconds == b.BootGraceSeconds &&
		a.ClaimDelaySeconds == b.ClaimDelaySeconds &&
		a.ColdQuietTicks == b.ColdQuietTicks &&
		a.MegaDrainWarnSeconds == b.MegaDrainWarnSeconds &&
		a.MaxBusySeconds == b.MaxBusySeconds &&
		a.RunnerImage == b.RunnerImage &&
		forgeConfigEqual(a.Forge, b.Forge)
}

func (d *Daemon) cachedHostBytes() int64 {
	if d.hostCache == nil {
		return 0
	}
	return d.hostCache.CachedBytes()
}

func podTrackingKey(pod scheduler.PodState) string {
	if pod.Name != "" {
		return pod.Name
	}
	return pod.RunnerName
}

func (d *Daemon) setSnapshot(snap StatusSnapshot) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status = snap.Clone()
	d.status.Paused = d.paused
}

func normalizeRateLimits(in map[string]forge.RateLimitState) map[string]forge.RateLimitState {
	out := make(map[string]forge.RateLimitState, len(in))
	for owner, rl := range in {
		out[strings.ToLower(owner)] = rl
	}
	return out
}

func configuredOwners(repos []string) []string {
	seen := make(map[string]bool, len(repos))
	owners := make([]string, 0, len(repos))
	for _, repo := range repos {
		owner, _, ok := strings.Cut(repo, "/")
		if !ok || owner == "" {
			continue
		}
		lower := strings.ToLower(owner)
		if !seen[lower] {
			seen[lower] = true
			owners = append(owners, lower)
		}
	}
	return owners
}

func (d *Daemon) sampleActivePodMemory(ctx context.Context, activePods []scheduler.PodState) {
	if d.samplePodMemory == nil || len(activePods) == 0 {
		return
	}
	d.mu.RLock()
	if len(d.trackedPods) == 0 {
		d.mu.RUnlock()
		return
	}
	seen := make(map[string]bool, len(activePods))
	podNames := make([]string, 0, len(activePods))
	for _, pod := range activePods {
		key := podTrackingKey(pod)
		if key == "" || seen[key] {
			continue
		}
		if _, ok := d.trackedPods[key]; ok {
			seen[key] = true
			podNames = append(podNames, key)
		}
	}
	d.mu.RUnlock()
	if len(podNames) == 0 {
		return
	}
	sampleCtx, cancel := context.WithTimeout(ctx, defaultPodMemorySampleTimeout)
	defer cancel()
	samples, err := d.samplePodMemory(sampleCtx, podNames)
	if err != nil {
		d.logf("pod memory stats sample warning: %v", err)
		return
	}
	if len(samples) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, mib := range samples {
		if mib <= 0 {
			continue
		}
		meta, ok := d.trackedPods[name]
		if !ok {
			continue
		}
		if mib > meta.peakMemoryMiB {
			meta.peakMemoryMiB = mib
			d.trackedPods[name] = meta
		}
	}
}

func (d *Daemon) recordCompletedPodProfiles(ctx context.Context, activePods []scheduler.PodState, now time.Time) {
	if len(d.trackedPods) == 0 && len(d.reapedPodNames) == 0 {
		return
	}
	listed := make(map[string]bool, len(activePods))
	for _, pod := range activePods {
		if key := podTrackingKey(pod); key != "" {
			listed[key] = true
		}
	}
	recordedAny := false
	for podKey, meta := range d.trackedPods {
		if listed[podKey] {
			continue
		}
		delete(d.trackedPods, podKey)
		if d.reapedPodNames[podKey] {
			delete(d.reapedPodNames, podKey)
			continue
		}
		if d.profileStore == nil {
			continue
		}
		peakMiB := meta.peakMemoryMiB
		if d.readPodMemoryPeak != nil {
			peakCtx, cancel := context.WithTimeout(ctx, defaultPodMemoryPeakTimeout)
			mib, ok := d.readPodMemoryPeak(peakCtx, podKey)
			cancel()
			if ok && mib > peakMiB {
				peakMiB = mib
			}
		}
		duration := now.Sub(meta.startedAt)
		if duration <= 0 {
			continue
		}
		d.profileStore.Record(meta.repo, meta.jobName, meta.workflowSHA, peakMiB, duration, now)
		recordedAny = true
	}
	for podKey := range d.reapedPodNames {
		if !listed[podKey] {
			delete(d.reapedPodNames, podKey)
		}
	}
	if recordedAny && d.profileStore != nil {
		if saveErr := d.profileStore.Save(); saveErr != nil {
			d.logf("job profile store save warning: %v", saveErr)
		}
	}
}
