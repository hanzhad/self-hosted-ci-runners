package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/profiles"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
)

type fakeForge struct {
	mu                sync.Mutex
	privateErr        map[string]error
	runs              map[string][]forge.WorkflowRun
	jobs              map[int64][]forge.WorkflowJob
	runners           map[string][]forge.Runner
	rateLimits        map[string]forge.RateLimitState
	jitErr            error
	jitValue          string
	jitCalls          []jitCall
	deleteResult      forge.DeleteResult
	deleteErr         error
	deleteCalls       []deleteCall
	listRunnersCalls  []string
	onListRuns        func()
	onCreateJITConfig func()
}

type jitCall struct {
	repo       string
	runnerName string
	labels     []string
}

type deleteCall struct {
	repo     string
	runnerID int64
}

func newFakeForge() *fakeForge {
	return &fakeForge{
		privateErr:   make(map[string]error),
		runs:         make(map[string][]forge.WorkflowRun),
		jobs:         make(map[int64][]forge.WorkflowJob),
		runners:      make(map[string][]forge.Runner),
		rateLimits:   make(map[string]forge.RateLimitState),
		jitValue:     "encoded-jit-token",
		deleteResult: forge.Deleted,
	}
}

func (f *fakeForge) CheckPrivate(_ context.Context, repo string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.privateErr[repo]
}

func (f *fakeForge) ListQueuedRuns(_ context.Context, repo string) ([]forge.WorkflowRun, error) {
	f.mu.Lock()
	cb := f.onListRuns
	runs := slices.Clone(f.runs[repo])
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	return runs, nil
}

func (f *fakeForge) ListRunJobs(_ context.Context, _ string, runID int64) ([]forge.WorkflowJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs[runID]), nil
}

func (f *fakeForge) CreateJITConfig(_ context.Context, repo, runnerName string, labels []string) (string, error) {
	f.mu.Lock()
	cb := f.onCreateJITConfig
	f.jitCalls = append(f.jitCalls, jitCall{repo: repo, runnerName: runnerName, labels: slices.Clone(labels)})
	jitErr := f.jitErr
	jitVal := f.jitValue
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	if jitErr != nil {
		return "", jitErr
	}
	return jitVal, nil
}

func (f *fakeForge) ListRunners(_ context.Context, repo string) ([]forge.Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listRunnersCalls = append(f.listRunnersCalls, repo)
	return slices.Clone(f.runners[repo]), nil
}

func (f *fakeForge) DeleteRunner(_ context.Context, repo string, runnerID int64) (forge.DeleteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, deleteCall{repo: repo, runnerID: runnerID})
	return f.deleteResult, f.deleteErr
}

func (f *fakeForge) RateLimits() map[string]forge.RateLimitState {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]forge.RateLimitState, len(f.rateLimits))
	for k, v := range f.rateLimits {
		out[k] = v
	}
	return out
}

type fakeDocker struct {
	mu           sync.Mutex
	pods         []scheduler.PodState
	listErr      error
	cleanupErr   error
	runErr       error
	stopErr      error
	forceErr     error
	cleanupCalls int
	runCalls     []RunPodSpec
	stopCalls    []string
	forceCalls   []string
	actionsOrder []string
	onRunPod     func()
}

func (d *fakeDocker) ListPods(_ context.Context) ([]scheduler.PodState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listErr != nil {
		return nil, d.listErr
	}
	return slices.Clone(d.pods), nil
}

func (d *fakeDocker) RunPod(_ context.Context, spec RunPodSpec) error {
	d.mu.Lock()
	cb := d.onRunPod
	d.actionsOrder = append(d.actionsOrder, "run:"+spec.Name)
	d.runCalls = append(d.runCalls, spec)
	runErr := d.runErr
	d.mu.Unlock()
	if cb != nil {
		cb()
	}
	if runErr != nil {
		return runErr
	}
	return nil
}

func (d *fakeDocker) StopPod(_ context.Context, podName string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.actionsOrder = append(d.actionsOrder, "stop:"+podName)
	d.stopCalls = append(d.stopCalls, podName)
	return d.stopErr
}

func (d *fakeDocker) ForceRemovePod(_ context.Context, podName string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.actionsOrder = append(d.actionsOrder, "force:"+podName)
	d.forceCalls = append(d.forceCalls, podName)
	return d.forceErr
}

func (d *fakeDocker) CleanupExitedPods(_ context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cleanupCalls++
	return d.cleanupErr
}

type fakeTokens struct {
	owners []auth.OwnerTokenMeta
	err    error
}

func (t fakeTokens) GetToken(owner string) (string, error) {
	return "token-" + owner, nil
}

func (t fakeTokens) ListOwners() ([]auth.OwnerTokenMeta, error) {
	if t.err != nil {
		return nil, t.err
	}
	return slices.Clone(t.owners), nil
}

func daemonTestConfig(t *testing.T) config.Config {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.HostTag = "box"
	cfg.Repos = []string{"org/app"}
	cfg.Paths.PauseFile = filepath.Join(tmp, "paused")
	cfg.Paths.MachineLimitsDir = filepath.Join(tmp, "limits")
	cfg.Slots.Little = config.SlotSpec{Count: 1, CPUs: 2, MemoryMiB: 2048, MaxBusySeconds: 600}
	cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 900, StealAfterSeconds: 30}
	cfg.BootGraceSeconds = 90
	cfg.ColdQuietTicks = 2
	return cfg
}

func TestCLIDockerClientBuildRunArgsAndListPodsFiltering(t *testing.T) {
	var recorded [][]string
	cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, name string, args ...string) ([]byte, error) {
		recorded = append(recorded, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "ps" {
			lines := strings.Join([]string{
				`{"Names":"/pod-running","State":"running","Status":"Up 2 minutes","CreatedAt":"2026-12-12 10:00:00 +0000 UTC","Labels":"ci-runners.runner-id=pod-running,ci-runners.slot-class=big,ci-runners.job-class=little,ci-runners.repo=org/app,ci-runners.job-id=42"}`,
				`{"Names":"/pod-exited","State":"exited","Status":"Exited (0) 5 seconds ago","CreatedAt":"2026-12-12 09:50:00 +0000 UTC","Labels":"ci-runners.runner-id=pod-exited,ci-runners.slot-class=big,ci-runners.job-class=big,ci-runners.repo=org/app,ci-runners.job-id=41"}`,
			}, "\n")
			return []byte(lines), nil
		}
		return nil, nil
	}))

	spec := RunPodSpec{
		Name:       "box-org-app-00000001",
		JITConfig:  "jit-xyz",
		Repo:       "org/app",
		JobID:      42,
		RunnerID:   "box-org-app-00000001",
		SlotClass:  config.SlotBig,
		JobClass:   config.SlotLittle,
		CPUs:       4,
		MemoryMiB:  2048,
		AutoRemove: true, // RunPod must force AutoRemove: false (never emit --rm).
	}
	if err := cli.RunPod(context.Background(), spec); err != nil {
		t.Fatalf("RunPod() error = %v", err)
	}
	if _, err := cli.BuildRunArgs(RunPodSpec{
		Name:      "pod-bad-ip",
		Repo:      "org/app",
		JITConfig: "tok",
		IPv4:      "10.249.0.3",
	}); err == nil {
		t.Fatalf("BuildRunArgs must fail when IPv4 is set without Network")
	}
	runCmd := recorded[0]
	if slices.Contains(runCmd, "--rm") {
		t.Fatalf("RunPod unexpectedly passed --rm: %v", runCmd)
	}
	for _, forbidden := range []string{
		"--privileged",
		"--init",
		"host.docker.internal",
		"ci-runner-npm-",
		"ci-runner-cache-",
		"ci-runner-pnpm-",
		"ci-runner-git-",
		"ci-runner-seed",
		"/mnt/seed",
	} {
		if strings.Contains(strings.Join(runCmd, " "), forbidden) {
			t.Fatalf("RunPod unexpectedly contained forbidden v1/privileged/seed arg %q: %v", forbidden, runCmd)
		}
	}
	joined := strings.Join(runCmd, " ")
	for _, want := range []string{
		"--runtime io.containerd.kata-rs.v2",
		"--stop-timeout 30",
		"--cap-add=ALL",
		"seccomp=unconfined",
		"apparmor=unconfined",
		"b 7:* rwm",
		"c 10:237 rwm",
		"net.ipv4.ip_forward=1",
		"ci-runner-cache:/mnt/cache:rw",
		"CI_CPUS=4",
		"ci-runners.runner-id=box-org-app-00000001",
		"ci-runners.slot-class=big",
		"ci-runners.job-class=little",
		"ci-runners.repo=org/app",
		"ci-runners.job-id=42",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("RunPod args missing %q: %v", want, runCmd)
		}
	}

	pods, err := cli.ListPods(context.Background())
	if err != nil {
		t.Fatalf("ListPods() error = %v", err)
	}
	if len(pods) != 1 || pods[0].Name != "pod-running" || pods[0].JobID != 42 || pods[0].JobClass != config.SlotLittle {
		t.Fatalf("ListPods() = %+v, want only pod-running", pods)
	}

	if err := cli.StopPod(context.Background(), "pod-running"); err != nil {
		t.Fatalf("StopPod() error = %v", err)
	}
	if !slices.Equal(recorded[2], []string{"docker", "stop", "--time", "30", "pod-running"}) {
		t.Fatalf("StopPod stop command = %v", recorded[2])
	}
	if !slices.Equal(recorded[3], []string{"docker", "rm", "--force", "pod-running"}) {
		t.Fatalf("StopPod rm command = %v", recorded[3])
	}
}

func TestCLIDockerClientCleanupExitedPodsRemovesStoppedAndSkipsRunning(t *testing.T) {
	var rmTargets []string
	var psArgs [][]string
	cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "docker" || len(args) == 0 {
			return nil, nil
		}
		if args[0] == "ps" {
			psArgs = append(psArgs, append([]string{}, args...))
			if slices.Contains(args, "--all") {
				lines := strings.Join([]string{
					`{"Names":"/pod-exited","State":"exited","Status":"Exited (0) 5 seconds ago","CreatedAt":"2026-12-12 09:50:00 +0000 UTC","Labels":"ci-runners.slot-class=little"}`,
					`{"Names":"/pod-dead","State":"dead","Status":"Dead","CreatedAt":"2026-12-12 09:49:00 +0000 UTC","Labels":"ci-runners.slot-class=big"}`,
					`{"Names":"/pod-running","State":"running","Status":"Up 2 minutes","CreatedAt":"2026-12-12 10:00:00 +0000 UTC","Labels":"ci-runners.slot-class=little"}`,
				}, "\n")
				return []byte(lines), nil
			}
			return []byte(`{"Names":"/pod-running","State":"running","Status":"Up 2 minutes","CreatedAt":"2026-12-12 10:00:00 +0000 UTC","Labels":"ci-runners.slot-class=little"}`), nil
		}
		if args[0] == "rm" {
			target := args[len(args)-1]
			rmTargets = append(rmTargets, strings.Join(args, " "))
			if target == "pod-dead" {
				return []byte("Error response from daemon: No such container: pod-dead"), errors.New("exit status 1")
			}
		}
		return nil, nil
	}))

	cfg := daemonTestConfig(t)
	fg := newFakeForge()
	d, err := NewDaemon(cfg, fg, cli, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}

	if len(psArgs) < 2 {
		t.Fatalf("expected both ListPods and CleanupExitedPods docker ps calls, got %v", psArgs)
	}
	if !slices.Contains(rmTargets, "rm --volumes pod-exited") {
		t.Fatalf("expected docker rm --volumes pod-exited, got %v", rmTargets)
	}
	if !slices.Contains(rmTargets, "rm --volumes pod-dead") {
		t.Fatalf("expected docker rm --volumes pod-dead, got %v", rmTargets)
	}
	for _, cmd := range rmTargets {
		if strings.Contains(cmd, "pod-running") {
			t.Fatalf("running container must not be removed during exited sweep: %v", rmTargets)
		}
	}
}

func TestSysInfoReaderLimitsAndLogOnce(t *testing.T) {
	tmp := t.TempDir()
	limitsDir := filepath.Join(tmp, "machine-limits")
	if err := os.MkdirAll(limitsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(limitsDir, "memory-floor-mb"), []byte("3072\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(limitsDir, "load-ceiling"), []byte("6.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	memPath := filepath.Join(tmp, "meminfo")
	loadPath := filepath.Join(tmp, "loadavg")
	if err := os.WriteFile(memPath, []byte("MemTotal:       16384000 kB\nMemAvailable:   10485760 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loadPath, []byte("2.25 1.90 1.50 2/300 1234\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := daemonTestConfig(t)
	cfg.Paths.MachineLimitsDir = limitsDir

	logs := 0
	reader := NewSysInfoReader(cfg, func(string, ...any) { logs++ })
	reader.MemInfoPath = memPath
	reader.LoadAvgPath = loadPath

	m := reader.Read(cfg)
	if m.MemoryFloorMB != 3072 || m.LoadCeiling != 6.5 {
		t.Fatalf("limits = (%d, %v), want (3072, 6.5)", m.MemoryFloorMB, m.LoadCeiling)
	}
	if m.MemoryAvailMB == nil || *m.MemoryAvailMB != 10240 {
		t.Fatalf("MemoryAvailMB = %v, want 10240", m.MemoryAvailMB)
	}
	if m.LoadAvg1m == nil || *m.LoadAvg1m != 2.25 {
		t.Fatalf("LoadAvg1m = %v, want 2.25", m.LoadAvg1m)
	}
	if logs != 0 {
		t.Fatalf("expected 0 warnings, got %d", logs)
	}

	// Missing procfs + corrupt limit files must log once each and never crash.
	reader.MemInfoPath = filepath.Join(tmp, "missing-meminfo")
	reader.LoadAvgPath = filepath.Join(tmp, "missing-loadavg")
	if err := os.WriteFile(filepath.Join(limitsDir, "memory-floor-mb"), []byte("not-an-int"), 0o644); err != nil {
		t.Fatal(err)
	}

	m1 := reader.Read(cfg)
	m2 := reader.Read(cfg)
	if m1.MemoryAvailMB != nil || m1.LoadAvg1m != nil || m1.MemoryFloorMB != cfg.MemoryFloorMiB {
		t.Fatalf("unexpected fallback metrics: %+v", m1)
	}
	if m2.MemoryAvailMB != nil || logs != 3 {
		t.Fatalf("expected exactly 3 one-time warnings across 2 reads, got %d", logs)
	}
}

func TestPauseFilePersistence(t *testing.T) {
	cfg := daemonTestConfig(t)
	d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	if d.Paused() {
		t.Fatalf("expected initial Paused=false")
	}

	if _, err := d.Pause(); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if !d.Paused() || !d.Snapshot().Paused {
		t.Fatalf("expected Paused=true after Pause()")
	}
	info, err := os.Stat(cfg.Paths.PauseFile)
	if err != nil {
		t.Fatalf("PauseFile stat error = %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("PauseFile mode = %o, want 0600", info.Mode().Perm())
	}

	// Simulate restart: new Daemon reads existing PauseFile.
	d2, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{})
	if err != nil {
		t.Fatalf("NewDaemon restart error = %v", err)
	}
	if !d2.Paused() || !d2.Snapshot().Paused {
		t.Fatalf("expected Paused=true on restart when PauseFile exists")
	}

	if err := d2.Resume(); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	if d2.Paused() || d2.Snapshot().Paused {
		t.Fatalf("expected Paused=false after Resume()")
	}
	if _, err := os.Stat(cfg.Paths.PauseFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected PauseFile removed, stat err = %v", err)
	}
}

func TestSpawnRollbackOnCreateJITConfigAndRunPodFailure(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
	fg.jobs[10] = []forge.WorkflowJob{{
		ID: 55, RunID: 10, Repo: "org/app", Name: "test", Status: "queued",
		Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0,
	}}
	dk := &fakeDocker{}
	planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "abcd1234" }))
	d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
		WithPlanner(planner),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. CreateJITConfig failure rolls back issued[55].
	fg.jitErr = errors.New("jit failed")
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce error = %v", err)
	}
	if _, exists := planner.State.Issued[55]; exists {
		t.Fatalf("expected Issued[55] rolled back on CreateJITConfig failure")
	}
	if len(dk.runCalls) != 0 {
		t.Fatalf("expected RunPod not called when CreateJITConfig failed")
	}

	// 2. RunPod failure rolls back issued[55].
	fg.jitErr = nil
	dk.runErr = errors.New("docker daemon failed")
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce error = %v", err)
	}
	if _, exists := planner.State.Issued[55]; exists {
		t.Fatalf("expected Issued[55] rolled back on RunPod failure")
	}

	// 3. Recovery on next tick succeeds and preserves verbatim JobLabels.
	dk.runErr = nil
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce error = %v", err)
	}
	if _, exists := planner.State.Issued[55]; !exists {
		t.Fatalf("expected Issued[55] retained after successful spawn")
	}
	if len(dk.runCalls) != 2 || len(fg.jitCalls) != 3 {
		t.Fatalf("unexpected call counts: run=%d jit=%d", len(dk.runCalls), len(fg.jitCalls))
	}
	if !slices.Equal(fg.jitCalls[2].labels, []string{"self-hosted", "Linux", "big"}) {
		t.Fatalf("verbatim labels not forwarded: %v", fg.jitCalls[2].labels)
	}
	if dk.runCalls[1].AutoRemove != false || dk.runCalls[1].StopTimeout != 30 {
		t.Fatalf("unexpected RunPodSpec flags: %+v", dk.runCalls[1])
	}
}

func TestAtomicColdQuietReapAndMaxBusyReap(t *testing.T) {
	cfg := daemonTestConfig(t)
	cfg.BootGraceSeconds = 60
	cfg.ColdQuietTicks = 1
	cfg.Slots.Big.MaxBusySeconds = 120
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := t0.Add(120 * time.Second)

	pod := scheduler.PodState{
		Name: "box-org-app-11111111", RunnerName: "box-org-app-11111111",
		Repo: "org/app", JobID: 71, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0,
	}

	fg := newFakeForge()
	fg.runners["org/app"] = []forge.Runner{{ID: 888, Name: pod.RunnerName, Busy: false}}
	dk := &fakeDocker{pods: []scheduler.PodState{pod}}
	planner := scheduler.NewPlanner()
	planner.State.Issued[71] = scheduler.IssuedEntry{RunnerName: pod.RunnerName, IssuedAt: t0, Repo: "org/app"}

	d, err := NewDaemon(cfg, fg, dk, fakeTokens{},
		WithClock(func() time.Time { return now }),
		WithPlanner(planner),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 422 BusyConflict aborts StopPod and keeps Issued[71].
	fg.deleteResult = forge.BusyConflict
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(dk.stopCalls) != 0 {
		t.Fatalf("StopPod must not be called on 422 BusyConflict")
	}
	if _, ok := planner.State.Issued[71]; !ok {
		t.Fatalf("Issued[71] must remain on 422 BusyConflict")
	}

	// 2. 204 Deleted proceeds to StopPod AFTER DeleteRunner and clears Issued[71].
	fg.deleteResult = forge.Deleted
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fg.deleteCalls) != 2 || len(dk.stopCalls) != 1 {
		t.Fatalf("expected StopPod after DeleteRunner, got delete=%d stop=%d", len(fg.deleteCalls), len(dk.stopCalls))
	}
	if _, ok := planner.State.Issued[71]; ok {
		t.Fatalf("expected Issued[71] cleared after cold_quiet reap")
	}

	// 3. max_busy_seconds reap calls ForceRemovePod, best-effort DeleteRunner, and clears Issued.
	busyPod := scheduler.PodState{
		Name: "box-org-app-22222222", RunnerName: "box-org-app-22222222",
		Repo: "org/app", JobID: 72, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0,
	}
	fg.runners["org/app"] = []forge.Runner{{ID: 999, Name: busyPod.RunnerName, Busy: true}}
	dk.pods = []scheduler.PodState{busyPod}
	planner.State.Issued[72] = scheduler.IssuedEntry{RunnerName: busyPod.RunnerName, IssuedAt: t0, Repo: "org/app"}
	planner.State.BusySince[busyPod.RunnerName] = t0

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dk.forceCalls, []string{busyPod.Name}) {
		t.Fatalf("ForceRemovePod calls = %v, want [%s]", dk.forceCalls, busyPod.Name)
	}
	if _, ok := planner.State.Issued[72]; ok {
		t.Fatalf("expected Issued[72] cleared after max_busy_seconds reap")
	}
}

func TestPollIntervalSwitchingAndCircuitBreakerClamp(t *testing.T) {
	cfg := daemonTestConfig(t)
	cfg.Repos = []string{"org-a/r1", "org-b/r2"}
	cfg.PollIntervalSeconds = 20
	cfg.IdlePollIntervalSeconds = 30
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	d, err := NewDaemon(cfg, fg, &fakeDocker{}, fakeTokens{}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	if got := d.NextPollInterval(0, 0, now); got != 30*time.Second {
		t.Fatalf("idle poll = %v, want 30s", got)
	}
	if got := d.NextPollInterval(1, 0, now); got != 20*time.Second {
		t.Fatalf("active pod poll = %v, want 20s", got)
	}
	if got := d.NextPollInterval(0, 2, now); got != 20*time.Second {
		t.Fatalf("queued poll = %v, want 20s", got)
	}

	// Only one owner throttled -> do not clamp.
	r1 := now.Add(90 * time.Second)
	fg.rateLimits["org-a"] = forge.RateLimitState{Throttled: true, ResetAt: &r1}
	if got := d.NextPollInterval(0, 0, now); got != 30*time.Second {
		t.Fatalf("partial open breaker poll = %v, want 30s", got)
	}

	// Both owners throttled -> clamp to earliest reset (90s), capped at DefaultMaxBreakerPause (300s).
	r2 := now.Add(150 * time.Second)
	fg.rateLimits["org-b"] = forge.RateLimitState{Throttled: true, ResetAt: &r2}
	if got := d.NextPollInterval(0, 0, now); got != 90*time.Second {
		t.Fatalf("all open breaker poll = %v, want 90s", got)
	}

	r1Far := now.Add(900 * time.Second)
	r2Far := now.Add(900 * time.Second)
	fg.rateLimits["org-a"] = forge.RateLimitState{Throttled: true, ResetAt: &r1Far}
	fg.rateLimits["org-b"] = forge.RateLimitState{Throttled: true, ResetAt: &r2Far}
	if got := d.NextPollInterval(0, 0, now); got != forge.DefaultMaxBreakerPause {
		t.Fatalf("far open breaker poll = %v, want %v", got, forge.DefaultMaxBreakerPause)
	}
}

func TestStatusSnapshotJSONShapeAndConcurrentAccess(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	fg.privateErr["org/app"] = forge.ErrRepoNotPrivate
	dk := &fakeDocker{}
	d, err := NewDaemon(cfg, fg, dk, fakeTokens{err: os.ErrNotExist},
		WithClock(func() time.Time { return t0 }),
		WithBuildInfo("2.0.0", "abc1234"),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(d.Snapshot())
	if err != nil {
		t.Fatalf("json.Marshal(Snapshot) error = %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("json.Unmarshal error = %v", err)
	}

	if doc["schema"] != float64(1) {
		t.Fatalf("schema = %v, want 1", doc["schema"])
	}
	if doc["locked"] != true {
		t.Fatalf("locked = %v, want true", doc["locked"])
	}
	for _, arrayField := range []string{"owner_tokens", "pods", "queue", "repos"} {
		v, ok := doc[arrayField]
		if !ok || v == nil || reflect.ValueOf(v).Kind() != reflect.Slice {
			t.Fatalf("%s must be non-null JSON array, got %#v", arrayField, v)
		}
	}
	rl, ok := doc["rate_limit"].(map[string]any)
	if !ok || rl == nil {
		t.Fatalf("rate_limit must be non-null JSON object, got %#v", doc["rate_limit"])
	}
	slots := doc["slots"].(map[string]any)
	bigSlot := slots["big"].(map[string]any)
	if bigSlot["max_busy_seconds"] != float64(cfg.Slots.Big.MaxBusySeconds) {
		t.Fatalf("slots.big.max_busy_seconds = %v, want %d", bigSlot["max_busy_seconds"], cfg.Slots.Big.MaxBusySeconds)
	}
	if doc["cache_bytes"] != float64(0) {
		t.Fatalf("cache_bytes = %v, want 0 when hostCache is nil", doc["cache_bytes"])
	}
	if doc["cache_max_bytes"] != float64(cfg.CacheMaxBytes()) {
		t.Fatalf("cache_max_bytes = %v, want %d", doc["cache_max_bytes"], cfg.CacheMaxBytes())
	}

	// Concurrent RunOnce + Pause/Resume + Snapshot stress check under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if id%2 == 0 {
					_, _ = d.RunOnce(context.Background())
				} else {
					_, _ = d.Pause()
					_ = d.Snapshot()
					_ = d.Resume()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestMidTickPauseAndResumePreservedInSnapshot(t *testing.T) {
	cfg := daemonTestConfig(t)
	fg := newFakeForge()
	dk := &fakeDocker{}

	d, err := NewDaemon(cfg, fg, dk, fakeTokens{})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	// Pause mid-tick during forge polling: Snapshot().Paused must remain true after RunOnce finishes.
	fg.onListRuns = func() {
		if _, err := d.Pause(); err != nil {
			t.Errorf("mid-tick Pause() error = %v", err)
		}
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce (pause mid-tick) error = %v", err)
	}
	if !d.Paused() || !d.Snapshot().Paused {
		t.Fatalf("expected Paused=true and Snapshot().Paused=true after mid-tick Pause(), got (%v, %v)", d.Paused(), d.Snapshot().Paused)
	}

	// Resume mid-tick during forge polling: Snapshot().Paused must remain false after RunOnce finishes.
	fg.onListRuns = func() {
		if err := d.Resume(); err != nil {
			t.Errorf("mid-tick Resume() error = %v", err)
		}
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce (resume mid-tick) error = %v", err)
	}
	if d.Paused() || d.Snapshot().Paused {
		t.Fatalf("expected Paused=false and Snapshot().Paused=false after mid-tick Resume(), got (%v, %v)", d.Paused(), d.Snapshot().Paused)
	}
}

func TestMidPollPausePreventsSpawn(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
	fg.jobs[10] = []forge.WorkflowJob{{
		ID: 55, RunID: 10, Repo: "org/app", Name: "test", Status: "queued",
		Labels: []string{"self-hosted", "Linux", "big"}, CreatedAt: t0,
	}}
	dk := &fakeDocker{}
	planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "abcd1234" }))
	d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
		WithPlanner(planner),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	fg.onListRuns = func() {
		if _, err := d.Pause(); err != nil {
			t.Errorf("mid-poll Pause() error = %v", err)
		}
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if len(dk.runCalls) != 0 {
		t.Fatalf("expected 0 RunPod calls after mid-poll Pause(), got %d", len(dk.runCalls))
	}
	if len(fg.jitCalls) != 0 {
		t.Fatalf("expected 0 CreateJITConfig calls after mid-poll Pause(), got %d", len(fg.jitCalls))
	}
	if !d.Paused() || !d.Snapshot().Paused {
		t.Fatalf("expected Paused=true and Snapshot().Paused=true, got (%v, %v)", d.Paused(), d.Snapshot().Paused)
	}
	if snap := d.Snapshot(); snap.Waiting == nil || *snap.Waiting != "paused" {
		t.Fatalf("expected Waiting=paused, got %v", snap.Waiting)
	}
	if _, exists := planner.State.Issued[55]; exists {
		t.Fatalf("expected Issued[55] absent after mid-poll Pause()")
	}
}

func TestMidSpawnLoopPauseClearsRemainingIssued(t *testing.T) {
	t.Run("pause during CreateJITConfig before RunPod", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Slots.Little.Count = 2
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[10] = []forge.WorkflowJob{
			{ID: 101, RunID: 10, Repo: "org/app", Name: "job-1", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0},
			{ID: 102, RunID: 10, Repo: "org/app", Name: "job-2", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)},
		}
		dk := &fakeDocker{}
		planner := scheduler.NewPlanner()
		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPlanner(planner),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		fg.onCreateJITConfig = func() {
			if _, err := d.Pause(); err != nil {
				t.Errorf("mid-loop Pause() error = %v", err)
			}
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if len(fg.jitCalls) != 1 || len(dk.runCalls) != 0 {
			t.Fatalf("expected jit=1 run=0, got jit=%d run=%d", len(fg.jitCalls), len(dk.runCalls))
		}
		for _, jobID := range []int64{101, 102} {
			if _, exists := planner.State.Issued[jobID]; exists {
				t.Fatalf("expected Issued[%d] cleared after mid-loop Pause()", jobID)
			}
		}
		if !d.Paused() || !d.Snapshot().Paused {
			t.Fatalf("expected Paused=true and Snapshot().Paused=true")
		}
		if snap := d.Snapshot(); snap.Waiting == nil || *snap.Waiting != "paused" {
			t.Fatalf("expected Waiting=paused, got %v", snap.Waiting)
		}
	})

	t.Run("pause during RunPod clears subsequent unspawned items", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Slots.Little.Count = 2
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[10] = []forge.WorkflowJob{
			{ID: 201, RunID: 10, Repo: "org/app", Name: "job-1", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0},
			{ID: 202, RunID: 10, Repo: "org/app", Name: "job-2", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)},
		}
		dk := &fakeDocker{}
		planner := scheduler.NewPlanner()
		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPlanner(planner),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		dk.onRunPod = func() {
			if _, err := d.Pause(); err != nil {
				t.Errorf("mid-RunPod Pause() error = %v", err)
			}
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if len(fg.jitCalls) != 1 || len(dk.runCalls) != 1 {
			t.Fatalf("expected jit=1 run=1, got jit=%d run=%d", len(fg.jitCalls), len(dk.runCalls))
		}
		if _, exists := planner.State.Issued[201]; !exists {
			t.Fatalf("expected Issued[201] retained for spawned pod")
		}
		if _, exists := planner.State.Issued[202]; exists {
			t.Fatalf("expected Issued[202] cleared for unspawned item")
		}
		if !d.Paused() || !d.Snapshot().Paused {
			t.Fatalf("expected Paused=true and Snapshot().Paused=true")
		}
		if snap := d.Snapshot(); snap.Waiting == nil || *snap.Waiting != "paused" {
			t.Fatalf("expected Waiting=paused, got %v", snap.Waiting)
		}
	})
}

func TestSchedulerAndDaemonHaveNoExcludedTerms(t *testing.T) {
	paths := []string{
		"docker.go",
		"sysinfo.go",
		"status.go",
		"daemon.go",
		"daemon_test.go",
		filepath.Join("..", "scheduler", "planner.go"),
		filepath.Join("..", "scheduler", "planner_test.go"),
	}
	excluded := []string{"bud" + "get", "daily_" + "jobs", "Bud" + "getConfig", "Bud" + "getState"}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", p, err)
		}
		lower := strings.ToLower(string(data))
		for _, term := range excluded {
			if strings.Contains(lower, strings.ToLower(term)) {
				t.Fatalf("%s unexpectedly contains excluded term %q", p, term)
			}
		}
	}
}

func TestRuntimeConstantsAndWithDockerRuntimeProfile(t *testing.T) {
	if DefaultKataRuntime != "io.containerd.kata-rs.v2" {
		t.Fatalf("DefaultKataRuntime = %q, want io.containerd.kata-rs.v2", DefaultKataRuntime)
	}
	if DefaultKataVZRuntime != "io.containerd.kata.v2" {
		t.Fatalf("DefaultKataVZRuntime = %q, want io.containerd.kata.v2", DefaultKataVZRuntime)
	}
	if DefaultSysboxRuntime != "sysbox-runc" {
		t.Fatalf("DefaultSysboxRuntime = %q, want sysbox-runc", DefaultSysboxRuntime)
	}

	def := NewCLIDockerClient()
	if def.RuntimeProfile != config.RuntimeKataDragonball {
		t.Fatalf("default RuntimeProfile = %q, want %q", def.RuntimeProfile, config.RuntimeKataDragonball)
	}
	if def.Runtime != DefaultKataRuntime {
		t.Fatalf("default Runtime = %q, want %q", def.Runtime, DefaultKataRuntime)
	}

	cases := []struct {
		name        string
		opts        []CLIDockerOption
		wantProfile config.RuntimeProfile
		wantRuntime string
	}{
		{
			name:        "kata-dragonball",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeKataDragonball)},
			wantProfile: config.RuntimeKataDragonball,
			wantRuntime: DefaultKataRuntime,
		},
		{
			name:        "kata-vz",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeKataVZ)},
			wantProfile: config.RuntimeKataVZ,
			wantRuntime: DefaultKataVZRuntime,
		},
		{
			name:        "sysbox",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeSysbox)},
			wantProfile: config.RuntimeSysbox,
			wantRuntime: DefaultSysboxRuntime,
		},
		{
			name:        "WithRuntime after WithDockerRuntimeProfile overrides runtime",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeSysbox), WithRuntime("custom-runc")},
			wantProfile: config.RuntimeSysbox,
			wantRuntime: "custom-runc",
		},
		{
			name:        "WithDockerRuntimeProfile after WithRuntime updates runtime",
			opts:        []CLIDockerOption{WithRuntime("custom-runc"), WithDockerRuntimeProfile(config.RuntimeSysbox)},
			wantProfile: config.RuntimeSysbox,
			wantRuntime: DefaultSysboxRuntime,
		},
		{
			name:        "invalid profile ignored and preserves default",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeProfile("runc"))},
			wantProfile: config.RuntimeKataDragonball,
			wantRuntime: DefaultKataRuntime,
		},
		{
			name:        "empty profile ignored and preserves default",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile("")},
			wantProfile: config.RuntimeKataDragonball,
			wantRuntime: DefaultKataRuntime,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := NewCLIDockerClient(tc.opts...)
			if cli.RuntimeProfile != tc.wantProfile {
				t.Fatalf("RuntimeProfile = %q, want %q", cli.RuntimeProfile, tc.wantProfile)
			}
			if cli.Runtime != tc.wantRuntime {
				t.Fatalf("Runtime = %q, want %q", cli.Runtime, tc.wantRuntime)
			}
		})
	}
}

func TestCLIDockerClientBuildRunArgsRuntimeProfiles(t *testing.T) {
	baseSpec := func(profile config.RuntimeProfile) RunPodSpec {
		return RunPodSpec{
			Name:            "box-org-app-12345678",
			Image:           "ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest",
			RuntimeProfile:  profile,
			JITConfig:       "jit-secret",
			Repo:            "org/app",
			JobID:           99,
			RunnerID:        "box-org-app-12345678",
			SlotClass:       config.SlotBig,
			JobClass:        config.SlotLittle,
			CPUs:            4,
			MemoryMiB:       4096,
			AutoRemove:      true,
			StopTimeout:     45,
			CacheVolume:     "custom-cache",
			ScratchDir:      "/var/lib/ci-runners/scratch/pod1",
			Network:         "ci-net-1",
			IPv4:            "10.249.1.2",
			EgressProxy:     "http://10.249.1.1:3128",
			RegistryMirror:  "http://10.249.1.1:5000",
			EphemeralSizeGB: 40,
		}
	}

	hasArgPair := func(args []string, key, val string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == key && args[i+1] == val {
				return true
			}
		}
		return false
	}

	profileCases := []struct {
		profile     config.RuntimeProfile
		wantRuntime string
		wantKata    bool
	}{
		{config.RuntimeKataDragonball, DefaultKataRuntime, true},
		{config.RuntimeKataVZ, DefaultKataVZRuntime, true},
		{config.RuntimeSysbox, DefaultSysboxRuntime, false},
	}

	for _, tc := range profileCases {
		t.Run(string(tc.profile), func(t *testing.T) {
			var runArgs []string
			cli := NewCLIDockerClient(
				WithDockerRuntimeProfile(tc.profile),
				WithCommandRunner(func(_ context.Context, _ string, args ...string) ([]byte, error) {
					runArgs = append([]string{}, args...)
					return nil, nil
				}),
			)

			spec := baseSpec(tc.profile)
			if err := cli.RunPod(context.Background(), spec); err != nil {
				t.Fatalf("RunPod() error = %v", err)
			}
			if slices.Contains(runArgs, "--rm") {
				t.Fatalf("RunPod unexpectedly emitted --rm: %v", runArgs)
			}
			if !hasArgPair(runArgs, "--runtime", tc.wantRuntime) {
				t.Fatalf("missing --runtime %s in %v", tc.wantRuntime, runArgs)
			}
			if !hasArgPair(runArgs, "--env", "CI_RUNTIME_PROFILE="+string(tc.profile)) {
				t.Fatalf("missing CI_RUNTIME_PROFILE=%s in %v", tc.profile, runArgs)
			}

			// Preserved flags across all profiles.
			requiredPairs := [][2]string{
				{"--stop-timeout", "45"},
				{"--cpus", "4"},
				{"--memory", "4096m"},
				{"--network", "ci-net-1"},
				{"--ip", "10.249.1.2"},
				{"--sysctl", "net.ipv4.ip_forward=1"},
				{"--label", LabelRunnerID + "=box-org-app-12345678"},
				{"--label", LabelSlotClass + "=big"},
				{"--label", LabelJobClass + "=little"},
				{"--label", LabelRepo + "=org/app"},
				{"--label", LabelJobID + "=99"},
				{"--env", "JITCONFIG=jit-secret"},
				{"--env", "CI_CPUS=4"},
				{"--env", "CI_REPO=org/app"},
				{"--env", "EPHEMERAL_SIZE_GB=40"},
				{"--env", "CI_EGRESS_PROXY=http://10.249.1.1:3128"},
				{"--env", "CI_REGISTRY_MIRROR=http://10.249.1.1:5000"},
				{"--volume", "custom-cache:/mnt/cache:rw"},
				{"--volume", "/var/lib/ci-runners/scratch/pod1:/mnt/pod-scratch:rw"},
			}
			for _, kv := range requiredPairs {
				if !hasArgPair(runArgs, kv[0], kv[1]) {
					t.Fatalf("missing %s %s in %v", kv[0], kv[1], runArgs)
				}
			}
			for _, forbidden := range []string{"/mnt/seed", "ci-runner-seed"} {
				if strings.Contains(strings.Join(runArgs, " "), forbidden) {
					t.Fatalf("RunPod args unexpectedly contained %q: %v", forbidden, runArgs)
				}
			}

			kataPairs := [][2]string{
				{"--security-opt", "seccomp=unconfined"},
				{"--security-opt", "apparmor=unconfined"},
				{"--device-cgroup-rule", "b 7:* rwm"},
				{"--device-cgroup-rule", "c 10:237 rwm"},
			}
			if tc.wantKata {
				if !slices.Contains(runArgs, "--cap-add=ALL") {
					t.Fatalf("missing --cap-add=ALL for %s: %v", tc.profile, runArgs)
				}
				for _, kv := range kataPairs {
					if !hasArgPair(runArgs, kv[0], kv[1]) {
						t.Fatalf("missing %s %s for %s: %v", kv[0], kv[1], tc.profile, runArgs)
					}
				}
			} else {
				if slices.Contains(runArgs, "--cap-add=ALL") {
					t.Fatalf("sysbox must omit --cap-add=ALL: %v", runArgs)
				}
				joined := strings.Join(runArgs, " ")
				for _, forbidden := range []string{"seccomp=unconfined", "apparmor=unconfined", "--device-cgroup-rule", "b 7:* rwm", "c 10:237 rwm"} {
					if strings.Contains(joined, forbidden) {
						t.Fatalf("sysbox must omit %q: %v", forbidden, runArgs)
					}
				}
			}
		})
	}

	t.Run("precedence", func(t *testing.T) {
		cases := []struct {
			name        string
			client      *CLIDockerClient
			specProfile config.RuntimeProfile
			specRuntime string
			wantProfile config.RuntimeProfile
			wantRuntime string
		}{
			{
				name:        "zero client defaults to kata-dragonball",
				client:      &CLIDockerClient{},
				wantProfile: config.RuntimeKataDragonball,
				wantRuntime: DefaultKataRuntime,
			},
			{
				name:        "client profile and runtime used when spec empty",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataVZ)),
				wantProfile: config.RuntimeKataVZ,
				wantRuntime: DefaultKataVZRuntime,
			},
			{
				name:        "client custom runtime preserved when spec empty",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataVZ), WithRuntime("custom-client-oci")),
				wantProfile: config.RuntimeKataVZ,
				wantRuntime: "custom-client-oci",
			},
			{
				name:        "spec profile overrides client profile and client runtime",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataDragonball), WithRuntime("custom-client-oci")),
				specProfile: config.RuntimeSysbox,
				wantProfile: config.RuntimeSysbox,
				wantRuntime: DefaultSysboxRuntime,
			},
			{
				name:        "spec runtime overrides spec profile runtime",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataDragonball)),
				specProfile: config.RuntimeSysbox,
				specRuntime: "custom-spec-oci",
				wantProfile: config.RuntimeSysbox,
				wantRuntime: "custom-spec-oci",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				spec := baseSpec(tc.specProfile)
				spec.Runtime = tc.specRuntime
				args, err := tc.client.BuildRunArgs(spec)
				if err != nil {
					t.Fatalf("BuildRunArgs() error = %v", err)
				}
				if !hasArgPair(args, "--runtime", tc.wantRuntime) {
					t.Fatalf("--runtime = want %q in %v", tc.wantRuntime, args)
				}
				if !hasArgPair(args, "--env", "CI_RUNTIME_PROFILE="+string(tc.wantProfile)) {
					t.Fatalf("CI_RUNTIME_PROFILE = want %q in %v", tc.wantProfile, args)
				}
			})
		}
	})
}

func TestDaemonRuntimeProfileDefaultsAndRunOncePropagation(t *testing.T) {
	cases := []struct {
		name        string
		cfgProfile  config.RuntimeProfile
		opts        []Option
		wantProfile config.RuntimeProfile
	}{
		{
			name:        "empty config defaults to sysbox",
			cfgProfile:  "",
			wantProfile: config.RuntimeSysbox,
		},
		{
			name:        "kata-vz from config",
			cfgProfile:  config.RuntimeKataVZ,
			wantProfile: config.RuntimeKataVZ,
		},
		{
			name:        "sysbox from config",
			cfgProfile:  config.RuntimeSysbox,
			wantProfile: config.RuntimeSysbox,
		},
		{
			name:        "WithRuntimeProfile option overrides config",
			cfgProfile:  config.RuntimeKataDragonball,
			opts:        []Option{WithRuntimeProfile(config.RuntimeSysbox)},
			wantProfile: config.RuntimeSysbox,
		},
		{
			name:        "invalid WithRuntimeProfile option ignored",
			cfgProfile:  config.RuntimeKataVZ,
			opts:        []Option{WithRuntimeProfile(config.RuntimeProfile("invalid"))},
			wantProfile: config.RuntimeKataVZ,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := daemonTestConfig(t)
			cfg.RuntimeProfile = tc.cfgProfile
			t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

			fg := newFakeForge()
			fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
			fg.jobs[10] = []forge.WorkflowJob{{
				ID: 101, RunID: 10, Repo: "org/app", Name: "build", Status: "queued",
				Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
			}}
			dk := &fakeDocker{}
			opts := append([]Option{WithClock(func() time.Time { return t0 })}, tc.opts...)
			d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}}, opts...)
			if err != nil {
				t.Fatalf("NewDaemon() error = %v", err)
			}
			if d.runtimeProfile != tc.wantProfile {
				t.Fatalf("d.runtimeProfile = %q, want %q", d.runtimeProfile, tc.wantProfile)
			}

			if _, err := d.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce() error = %v", err)
			}
			if len(dk.runCalls) != 1 {
				t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
			}
			if dk.runCalls[0].RuntimeProfile != tc.wantProfile {
				t.Fatalf("RunPodSpec.RuntimeProfile = %q, want %q", dk.runCalls[0].RuntimeProfile, tc.wantProfile)
			}
		})
	}
}

func TestCLIDockerClientBuildRunArgsEgressMode(t *testing.T) {
	cli := NewCLIDockerClient()
	hasArgPair := func(args []string, flag, value string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag && args[i+1] == value {
				return true
			}
		}
		return false
	}

	t.Run("direct mode attaches cidirect0 and omits proxy envs", func(t *testing.T) {
		args, err := cli.BuildRunArgs(RunPodSpec{
			Name:           "box-org-app-direct01",
			RuntimeProfile: config.RuntimeKataDragonball,
			JITConfig:      "jit-secret",
			Repo:           "org/app",
			JobID:          101,
			SlotClass:      config.SlotLittle,
			CPUs:           2,
			MemoryMiB:      2048,
			EgressMode:     config.EgressModeDirect,
			EgressProxy:    "http://10.249.0.2:3128",
		})
		if err != nil {
			t.Fatalf("BuildRunArgs(direct) error = %v", err)
		}
		if !hasArgPair(args, "--network", "cidirect0") {
			t.Fatalf("direct mode missing --network cidirect0 in %v", args)
		}
		if !hasArgPair(args, "--env", "EGRESS_MODE=direct") {
			t.Fatalf("direct mode missing --env EGRESS_MODE=direct in %v", args)
		}
		for _, a := range args {
			for _, forbidden := range []string{"CI_EGRESS_PROXY=", "HTTP_PROXY=", "HTTPS_PROXY=", "http_proxy=", "https_proxy="} {
				if strings.HasPrefix(a, forbidden) {
					t.Fatalf("direct mode must omit %s, got %q in %v", forbidden, a, args)
				}
			}
		}
	})

	t.Run("allowlist mode preserves network, proxy, and EGRESS_MODE=allowlist", func(t *testing.T) {
		args, err := cli.BuildRunArgs(RunPodSpec{
			Name:           "box-org-app-allow01",
			RuntimeProfile: config.RuntimeKataDragonball,
			JITConfig:      "jit-secret",
			Repo:           "org/app",
			JobID:          102,
			SlotClass:      config.SlotLittle,
			CPUs:           2,
			MemoryMiB:      2048,
			Network:        "ciegress0",
			EgressMode:     config.EgressModeAllowlist,
			EgressProxy:    "http://10.249.0.2:3128",
		})
		if err != nil {
			t.Fatalf("BuildRunArgs(allowlist) error = %v", err)
		}
		if !hasArgPair(args, "--network", "ciegress0") {
			t.Fatalf("allowlist mode missing --network ciegress0 in %v", args)
		}
		if !hasArgPair(args, "--env", "CI_EGRESS_PROXY=http://10.249.0.2:3128") {
			t.Fatalf("allowlist mode missing CI_EGRESS_PROXY in %v", args)
		}
		if !hasArgPair(args, "--env", "EGRESS_MODE=allowlist") {
			t.Fatalf("allowlist mode missing EGRESS_MODE=allowlist in %v", args)
		}
	})
}

func TestCheckDirectEgressReady(t *testing.T) {
	t.Run("succeeds when cidirect0 docker network exists without invoking iptables or ip6tables", func(t *testing.T) {
		var calls [][]string
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			if name == "iptables" || name == "ip6tables" {
				t.Fatalf("unexpected %s invocation: %s %v", name, name, args)
			}
			if name == "docker" && reflect.DeepEqual(args, []string{"network", "inspect", "cidirect0"}) {
				return []byte("cidirect0\n"), nil
			}
			return nil, fmt.Errorf("unexpected command: %s %v", name, args)
		}

		if err := CheckDirectEgressReady(context.Background(), runner); err != nil {
			t.Fatalf("CheckDirectEgressReady() unexpected error = %v", err)
		}
		wantCalls := [][]string{
			{"docker", "network", "inspect", "cidirect0"},
		}
		if !reflect.DeepEqual(calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
	})

	t.Run("fails closed when cidirect0 docker network is missing", func(t *testing.T) {
		var calls [][]string
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			if name == "iptables" || name == "ip6tables" {
				t.Fatalf("unexpected %s invocation: %s %v", name, name, args)
			}
			if name == "docker" && reflect.DeepEqual(args, []string{"network", "inspect", "cidirect0"}) {
				return []byte("Error: No such network: cidirect0"), errors.New("exit status 1")
			}
			return nil, fmt.Errorf("unexpected command: %s %v", name, args)
		}

		err := CheckDirectEgressReady(context.Background(), runner)
		if err == nil {
			t.Fatalf("expected error when cidirect0 network is missing")
		}
		for _, want := range []string{"cidirect0", "sudo ci-runners setup --install-firewall"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want actionable mention of %q", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "docker compose") {
			t.Fatalf("error = %q, must not suggest docker compose for cidirect0", err.Error())
		}
		wantCalls := [][]string{
			{"docker", "network", "inspect", "cidirect0"},
		}
		if !reflect.DeepEqual(calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
	})
}

func TestDaemonRunOnceDirectEgressGating(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("direct repo fails closed without spawning when checker fails", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.RepoEgressModes = map[string]config.EgressMode{
			"org/app": config.EgressModeDirect,
		}
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 50, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[50] = []forge.WorkflowJob{{
			ID: 501, RunID: 50, Repo: "org/app", Name: "e2e", Status: "queued",
			Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
		}}
		dk := &fakeDocker{}
		planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "d1e2f3a4" }))
		checkerCalls := 0
		var logs []string

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPlanner(planner),
			WithLogger(func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			}),
			WithDirectEgressChecker(func(context.Context) error {
				checkerCalls++
				return errors.New("cidirect0 firewall rules missing; run ci-runners setup --install-firewall")
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if checkerCalls != 1 {
			t.Fatalf("direct checker calls = %d, want 1", checkerCalls)
		}
		if len(dk.runCalls) != 0 {
			t.Fatalf("expected 0 RunPod calls on failed direct check, got %d", len(dk.runCalls))
		}
		if _, exists := planner.State.Issued[501]; exists {
			t.Fatalf("expected Issued[501] to be cleared when direct check fails")
		}
		joinedLogs := strings.Join(logs, "\n")
		if !strings.Contains(joinedLogs, "cidirect0") || !strings.Contains(joinedLogs, "ci-runners setup --install-firewall") {
			t.Fatalf("expected actionable direct-egress error in logs, got %v", logs)
		}
	})

	t.Run("direct repo spawns on cidirect0 with empty EgressProxy when checker passes", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.RepoEgressModes = map[string]config.EgressMode{
			"org/app": config.EgressModeDirect,
		}
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 51, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[51] = []forge.WorkflowJob{{
			ID: 502, RunID: 51, Repo: "org/app", Name: "e2e", Status: "queued",
			Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
		}}
		dk := &fakeDocker{}
		podNet := &fakePodNetwork{}
		checkerCalls := 0

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPodNetwork(podNet),
			WithDirectEgressChecker(func(context.Context) error {
				checkerCalls++
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if checkerCalls != 1 {
			t.Fatalf("direct checker calls = %d, want 1", checkerCalls)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
		}
		spec := dk.runCalls[0]
		if spec.EgressMode != config.EgressModeDirect {
			t.Fatalf("RunPodSpec.EgressMode = %q, want direct", spec.EgressMode)
		}
		if spec.Network != "cidirect0" {
			t.Fatalf("RunPodSpec.Network = %q, want cidirect0", spec.Network)
		}
		if spec.EgressProxy != "" {
			t.Fatalf("RunPodSpec.EgressProxy = %q, want empty in direct mode", spec.EgressProxy)
		}
		if len(podNet.allocateCalls) != 0 {
			t.Fatalf("direct mode should not allocate allowlist per-pod network, got %v", podNet.allocateCalls)
		}
	})

	t.Run("allowlist repo spawns with EgressMode=allowlist without calling direct checker", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.EgressMode = config.EgressModeAllowlist
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 52, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[52] = []forge.WorkflowJob{{
			ID: 503, RunID: 52, Repo: "org/app", Name: "unit", Status: "queued",
			Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
		}}
		dk := &fakeDocker{}
		checkerCalls := 0

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithDirectEgressChecker(func(context.Context) error {
				checkerCalls++
				return errors.New("direct checker must not run for allowlist repo")
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if checkerCalls != 0 {
			t.Fatalf("direct checker calls = %d, want 0 for allowlist repo", checkerCalls)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
		}
		if dk.runCalls[0].EgressMode != config.EgressModeAllowlist {
			t.Fatalf("RunPodSpec.EgressMode = %q, want allowlist", dk.runCalls[0].EgressMode)
		}
	})
}

func TestDaemonHostTagArchRoutingAndClaimDelay(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	now := t0

	cfg := daemonTestConfig(t)
	cfg.HostTag = "vps"
	cfg.ClaimDelaySeconds = 60
	cfg.PollIntervalSeconds = 20
	cfg.IdlePollIntervalSeconds = 30
	cfg.Slots.Big.Count = 4

	hostArch := ""
	switch runtime.GOARCH {
	case "amd64":
		hostArch = "x64"
	case "arm64":
		hostArch = "arm64"
	}

	jobs := []forge.WorkflowJob{
		{
			ID: 601, RunID: 60, Repo: "org/app", Name: "default-big", Status: "queued",
			Labels: []string{"self-hosted", "Linux"}, CreatedAt: t0,
		},
		{
			ID: 602, RunID: 61, Repo: "org/app", Name: "host-tag-big", Status: "queued",
			Labels: []string{"self-hosted", "VPS"}, CreatedAt: t0,
		},
		{
			ID: 603, RunID: 62, Repo: "org/app", Name: "other-host", Status: "queued",
			Labels: []string{"self-hosted", "pc"}, CreatedAt: t0,
		},
		{
			ID: 604, RunID: 63, Repo: "org/app", Name: "hosted", Status: "queued",
			Labels: []string{"ubuntu-latest"}, CreatedAt: t0,
		},
	}
	wantLocalCount := 2
	if hostArch != "" {
		jobs = append(jobs, forge.WorkflowJob{
			ID: 605, RunID: 64, Repo: "org/app", Name: "os-arch", Status: "queued",
			Labels: []string{"self-hosted", "linux", hostArch}, CreatedAt: t0,
		})
		wantLocalCount = 3
	}

	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{{ID: 60, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
	fg.jobs[60] = jobs
	dk := &fakeDocker{}
	planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "abcd1234" }))

	procDir := t.TempDir()
	memInfoPath := filepath.Join(procDir, "meminfo")
	loadAvgPath := filepath.Join(procDir, "loadavg")
	if err := os.WriteFile(memInfoPath, []byte("MemAvailable: 67108864 kB\n"), 0o600); err != nil {
		t.Fatalf("write meminfo: %v", err)
	}
	if err := os.WriteFile(loadAvgPath, []byte("0.10 0.10 0.10 1/100 1\n"), 0o600); err != nil {
		t.Fatalf("write loadavg: %v", err)
	}

	d, err := NewDaemon(
		cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return now }),
		WithPlanner(planner),
		WithSysInfoReader(&SysInfoReader{
			MemInfoPath: memInfoPath,
			LoadAvgPath: loadAvgPath,
			LimitsDir:   cfg.Paths.MachineLimitsDir,
		}),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	// Tick 1 at t0: claim_delay holds local jobs, keeps active poll cadence, and publishes queue status.
	wait1, err := d.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce(t0) error = %v", err)
	}
	if wait1 != 20*time.Second {
		t.Fatalf("RunOnce(t0) wait = %v, want 20s active poll interval", wait1)
	}
	if len(dk.runCalls) != 0 || len(fg.jitCalls) != 0 {
		t.Fatalf("expected 0 spawns during claim_delay, got run=%d jit=%d", len(dk.runCalls), len(fg.jitCalls))
	}
	snap1 := d.Snapshot()
	if snap1.Waiting == nil || *snap1.Waiting != "claim_delay" {
		t.Fatalf("snap1.Waiting = %v, want claim_delay", snap1.Waiting)
	}
	if len(snap1.Queue) != wantLocalCount {
		t.Fatalf("len(snap1.Queue) = %d, want %d", len(snap1.Queue), wantLocalCount)
	}
	if snap1.NonLocalQueued != 2 {
		t.Fatalf("snap1.NonLocalQueued = %d, want 2", snap1.NonLocalQueued)
	}

	// Tick 2 at t0+60s: local jobs spawn on big with verbatim labels forwarded to CreateJITConfig.
	now = t0.Add(60 * time.Second)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce(t0+60s) error = %v", err)
	}
	if len(dk.runCalls) != wantLocalCount || len(fg.jitCalls) != wantLocalCount {
		t.Fatalf("expected %d spawns after claim_delay, got run=%d jit=%d", wantLocalCount, len(dk.runCalls), len(fg.jitCalls))
	}
	for i, spec := range dk.runCalls {
		if spec.SlotClass != config.SlotBig || spec.JobClass != config.SlotBig {
			t.Fatalf("runCalls[%d] SlotClass/JobClass = %s/%s, want big/big", i, spec.SlotClass, spec.JobClass)
		}
	}
	if !slices.Equal(fg.jitCalls[0].labels, []string{"self-hosted", "Linux"}) {
		t.Fatalf("jitCalls[0].labels = %v, want [self-hosted Linux]", fg.jitCalls[0].labels)
	}
	if !slices.Equal(fg.jitCalls[1].labels, []string{"self-hosted", "VPS"}) {
		t.Fatalf("jitCalls[1].labels = %v, want [self-hosted VPS]", fg.jitCalls[1].labels)
	}
	if hostArch != "" && !slices.Equal(fg.jitCalls[2].labels, []string{"self-hosted", "linux", hostArch}) {
		t.Fatalf("jitCalls[2].labels = %v, want [self-hosted linux %s]", fg.jitCalls[2].labels, hostArch)
	}
	snap2 := d.Snapshot()
	if snap2.Waiting != nil {
		t.Fatalf("snap2.Waiting = %v, want nil", *snap2.Waiting)
	}
}

func writeTestConfigAtomically(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("Rename(%s -> %s): %v", tmp, path, err)
	}
}

func TestDaemonHotReloadSafeFieldsAndActivePodsPreserved(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initialYAML := `host_tag: host-a
runtime_profile: kata-dragonball
egress_mode: allowlist
cache_max_gb: 20
repos:
  - org/app
memory_floor_mib: 2048
max_load_avg: 8
poll_interval_seconds: 20
idle_poll_interval_seconds: 30
boot_grace_seconds: 90
claim_delay_seconds: 0
cold_quiet_ticks: 2
mega_drain_warn_seconds: 1800
max_busy_seconds: 2700
slots:
  little:
    count: 1
    cpus: 2
    memory_mib: 2048
    max_busy_seconds: 600
  big:
    count: 2
    cpus: 4
    memory_mib: 4096
    max_busy_seconds: 900
    steal_after_seconds: 30
`
	writeTestConfigAtomically(t, cfgPath, initialYAML)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	// Simulate CLI --addr override without changing config.yaml.
	cfg.ControlAddr = "0.0.0.0:47291"
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")
	cfg.Paths.MachineLimitsDir = filepath.Join(dir, "missing-limits")

	t0 := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	fg := newFakeForge()
	fg.runners["org/app"] = []forge.Runner{{ID: 1, Name: "host-a-org-app-11111111", Busy: true}}
	dk := &fakeDocker{
		pods: []scheduler.PodState{
			{
				Name:       "host-a-org-app-11111111",
				RunnerName: "host-a-org-app-11111111",
				Repo:       "org/app",
				JobID:      101,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  t0,
			},
		},
	}
	pruner := &fakeHostCachePruner{maxBytes: cfg.CacheMaxBytes()}
	var logMu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}

	d, err := NewDaemon(
		cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
		WithLogger(logf),
		WithHostCachePruner(pruner, 10*time.Minute),
		WithConfigReload(cfgPath),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	// Tick 1: unchanged file must not log reload or startup-bound warnings.
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 1 RunOnce: %v", err)
	}
	if snap := d.Snapshot(); snap.CacheMaxBytes != int64(20)<<30 {
		t.Fatalf("tick 1 CacheMaxBytes = %d, want %d", snap.CacheMaxBytes, int64(20)<<30)
	}
	if pruner.MaxBytes() != int64(20)<<30 {
		t.Fatalf("tick 1 pruner.MaxBytes = %d, want %d", pruner.MaxBytes(), int64(20)<<30)
	}
	logMu.Lock()
	if len(logs) != 0 {
		logMu.Unlock()
		t.Fatalf("expected 0 logs on unchanged tick 1, got %v", logs)
	}
	logMu.Unlock()

	// Update safe runtime fields atomically, removing org/app and reducing little slots to 0.
	updatedYAML := `host_tag: host-b
runtime_profile: kata-dragonball
egress_mode: direct
repo_egress_modes:
  org/newapp: allowlist
cache_max_gb: 35
repos:
  - org/newapp
label_aliases:
  fast: big
memory_floor_mib: 1024
max_load_avg: 12
poll_interval_seconds: 10
idle_poll_interval_seconds: 45
boot_grace_seconds: 120
claim_delay_seconds: 0
cold_quiet_ticks: 4
mega_drain_warn_seconds: 900
max_busy_seconds: 3600
slots:
  little:
    count: 0
    cpus: 2
    memory_mib: 2048
    max_busy_seconds: 600
  big:
    count: 1
    cpus: 8
    memory_mib: 12288
    max_busy_seconds: 900
    steal_after_seconds: 30
`
	writeTestConfigAtomically(t, cfgPath, updatedYAML)

	fg.runs["org/newapp"] = []forge.WorkflowRun{{ID: 20, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
	fg.jobs[20] = []forge.WorkflowJob{{
		ID: 201, RunID: 20, Repo: "org/newapp", Name: "build", Status: "queued",
		Labels: []string{"self-hosted", "fast"}, CreatedAt: t0,
	}}

	wait, err := d.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("tick 2 RunOnce: %v", err)
	}
	if wait != 10*time.Second {
		t.Fatalf("tick 2 wait = %v, want 10s from reloaded poll_interval_seconds", wait)
	}
	if idle := d.NextPollInterval(0, 0, t0); idle != 45*time.Second {
		t.Fatalf("reloaded idle poll = %v, want 45s", idle)
	}

	// Active pod on removed org/app must NOT be stopped or force-removed.
	if len(dk.stopCalls) != 0 || len(dk.forceCalls) != 0 {
		t.Fatalf("active pod must not be stopped/killed on reload: stop=%v force=%v", dk.stopCalls, dk.forceCalls)
	}

	// New job on org/newapp should spawn using reloaded alias, resources, and repo_egress_modes.
	if len(dk.runCalls) != 1 {
		t.Fatalf("expected 1 RunPod call for org/newapp, got %d", len(dk.runCalls))
	}
	sp := dk.runCalls[0]
	if sp.Repo != "org/newapp" || sp.SlotClass != config.SlotBig || sp.CPUs != 8 || sp.MemoryMiB != 12288 || sp.EgressMode != config.EgressModeAllowlist {
		t.Fatalf("unexpected spawned pod spec after reload: %+v", sp)
	}

	// Cache limit, guardrails, and CLI startup override preservation.
	if pruner.MaxBytes() != int64(35)<<30 {
		t.Fatalf("pruner.MaxBytes = %d, want %d", pruner.MaxBytes(), int64(35)<<30)
	}
	snap := d.Snapshot()
	if snap.CacheMaxBytes != int64(35)<<30 || snap.MemoryFloorMB != 1024 || snap.LoadCeiling != 12 {
		t.Fatalf("unexpected snapshot after reload: cacheMax=%d memFloor=%d loadCeiling=%v",
			snap.CacheMaxBytes, snap.MemoryFloorMB, snap.LoadCeiling)
	}
	reloadedCfg := d.currentConfig()
	if reloadedCfg.ControlAddr != "0.0.0.0:47291" {
		t.Fatalf("ControlAddr = %q, want preserved CLI override 0.0.0.0:47291", reloadedCfg.ControlAddr)
	}

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "reloaded config from "+cfgPath) {
		t.Fatalf("expected reload log, got %v", logs)
	}
	if strings.Contains(joined, "startup-bound") {
		t.Fatalf("unexpected startup-bound warning on CLI override: %v", logs)
	}
}

func TestDaemonHotReloadStartupBoundFieldsPreservedAndWarnOnce(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	v1 := "runtime_profile: kata-dragonball\ncontrol_addr: 127.0.0.1:47291\ncontrol_socket: /run/ci-runners/api.sock\nrepos:\n  - org/app\n"
	writeTestConfigAtomically(t, cfgPath, v1)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")

	var logs []string
	d, err := NewDaemon(
		cfg, newFakeForge(), &fakeDocker{}, fakeTokens{},
		WithLogger(func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		}),
		WithConfigReload(cfgPath),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	v2 := "runtime_profile: sysbox\ncontrol_addr: 127.0.0.1:49999\ncontrol_socket: /tmp/other.sock\ncache_max_gb: 25\npaths:\n  state_dir: /tmp/other-state\nrepos:\n  - org/app\n"
	writeTestConfigAtomically(t, cfgPath, v2)

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 1 RunOnce: %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 2 RunOnce: %v", err)
	}

	gotCfg := d.currentConfig()
	if gotCfg.RuntimeProfile != config.RuntimeKataDragonball || gotCfg.ControlAddr != "127.0.0.1:47291" || gotCfg.ControlSocket != "/run/ci-runners/api.sock" {
		t.Fatalf("startup-bound fields were overwritten: %+v", gotCfg)
	}
	if gotCfg.CacheMaxGB != 25 {
		t.Fatalf("safe field CacheMaxGB = %d, want 25", gotCfg.CacheMaxGB)
	}

	warnCount := 0
	for _, entry := range logs {
		if strings.Contains(entry, "startup-bound") {
			warnCount++
			for _, field := range []string{"runtime_profile", "control_addr", "control_socket", "paths"} {
				if !strings.Contains(entry, field) {
					t.Fatalf("startup-bound warning missing %q: %q", field, entry)
				}
			}
		}
	}
	if warnCount != 1 {
		t.Fatalf("expected 1 deduplicated startup-bound warning, got %d (%v)", warnCount, logs)
	}
}

func TestDaemonHotReloadInvalidConfigRetentionAndCycleLogging(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	v1 := "cache_max_gb: 20\nrepos:\n  - org/app\n"
	writeTestConfigAtomically(t, cfgPath, v1)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")

	t0 := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	fg := newFakeForge()
	fg.runners["org/app"] = []forge.Runner{{ID: 1, Name: "box-org-app-11111111", Busy: true}}
	dk := &fakeDocker{
		pods: []scheduler.PodState{{
			Name: "box-org-app-11111111", RunnerName: "box-org-app-11111111",
			Repo: "org/app", JobID: 101, SlotClass: config.SlotLittle, JobClass: config.SlotLittle, CreatedAt: t0,
		}},
	}
	pruner := &fakeHostCachePruner{maxBytes: cfg.CacheMaxBytes()}
	var logs []string

	d, err := NewDaemon(
		cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
		WithLogger(func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		}),
		WithHostCachePruner(pruner, 10*time.Minute),
		WithConfigReload(cfgPath),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 1 (V1) RunOnce: %v", err)
	}

	// 1. Invalid YAML -> logs once across two ticks and keeps V1 active.
	writeTestConfigAtomically(t, cfgPath, "repos: [unclosed\n")
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("invalid yaml tick 1: %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("invalid yaml tick 2: %v", err)
	}

	// 2. Validation error (cache_max_gb: 0) -> logs once across two ticks and keeps V1 active.
	vBad := "cache_max_gb: 0\nrepos:\n  - org/other\n"
	writeTestConfigAtomically(t, cfgPath, vBad)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("validation error tick 1: %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("validation error tick 2: %v", err)
	}

	// 3. Missing/unreadable file -> logs once across two ticks and keeps V1 active.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatalf("Remove(%s): %v", cfgPath, err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("missing file tick 1: %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("missing file tick 2: %v", err)
	}

	// Active config and running pods must remain untouched throughout.
	if got := d.currentConfig(); got.CacheMaxGB != 20 || !slices.Equal(got.Repos, []string{"org/app"}) {
		t.Fatalf("active config changed during errors: %+v", got)
	}
	if pruner.MaxBytes() != int64(20)<<30 || d.Snapshot().CacheMaxBytes != int64(20)<<30 {
		t.Fatalf("cache max changed during errors: pruner=%d snap=%d", pruner.MaxBytes(), d.Snapshot().CacheMaxBytes)
	}
	if len(dk.stopCalls) != 0 || len(dk.forceCalls) != 0 {
		t.Fatalf("running pods unexpectedly stopped during invalid config: stop=%v force=%v", dk.stopCalls, dk.forceCalls)
	}

	// 4. V1 -> V_bad -> V1 -> V_bad must log the second V_bad failure too.
	writeTestConfigAtomically(t, cfgPath, v1)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("restore V1 RunOnce: %v", err)
	}
	writeTestConfigAtomically(t, cfgPath, vBad)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("second V_bad RunOnce: %v", err)
	}

	failLogs := 0
	vBadLogs := 0
	for _, entry := range logs {
		if strings.Contains(entry, "config reload failed") {
			failLogs++
		}
		if strings.Contains(entry, "cache_max_gb must be >= 1") {
			vBadLogs++
		}
	}
	if failLogs != 4 {
		t.Fatalf("expected 4 deduplicated reload failure logs (yaml, vBad1, missing, vBad2), got %d: %v", failLogs, logs)
	}
	if vBadLogs != 2 {
		t.Fatalf("expected 2 V_bad validation logs across V1 -> V_bad -> V1 -> V_bad, got %d: %v", vBadLogs, logs)
	}
}

func TestDaemonHotReloadConcurrentNextPollIntervalRace(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeTestConfigAtomically(t, cfgPath, "poll_interval_seconds: 15\nidle_poll_interval_seconds: 30\nrepos:\n  - org/app\n")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")

	d, err := NewDaemon(
		cfg, newFakeForge(), &fakeDocker{}, fakeTokens{},
		WithConfigReload(cfgPath),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if i%2 == 0 {
				writeTestConfigAtomically(t, cfgPath, fmt.Sprintf("poll_interval_seconds: %d\nidle_poll_interval_seconds: %d\nrepos:\n  - org/app\n", 10+i, 20+i))
			} else {
				writeTestConfigAtomically(t, cfgPath, "repos: [bad\n")
			}
			_, _ = d.RunOnce(context.Background())
		}
	}()
	go func() {
		defer wg.Done()
		now := time.Now().UTC()
		for i := 0; i < 50; i++ {
			_ = d.NextPollInterval(i%2, 0, now)
			_ = d.Snapshot()
			_, _ = d.Pause()
			_ = d.Resume()
		}
	}()
	wg.Wait()
}

func TestDaemonRunOnceSkipsListRunnersWhenIdle(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	t.Run("skips ListRunners when repos have no active pods and no runs", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Repos = []string{"org/idle-a", "org/idle-b"}
		fg := newFakeForge()
		dk := &fakeDocker{}

		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if len(fg.listRunnersCalls) != 0 {
			t.Fatalf("ListRunners calls = %v, want none when idle", fg.listRunnersCalls)
		}
		snap := d.Snapshot()
		if len(snap.Repos) != 2 || !snap.Repos[0].PollOK || !snap.Repos[1].PollOK {
			t.Fatalf("unexpected repo statuses when idle: %+v", snap.Repos)
		}
	})

	t.Run("calls ListRunners only for repo with active pod", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Repos = []string{"org/active", "org/idle"}
		fg := newFakeForge()
		dk := &fakeDocker{
			pods: []scheduler.PodState{
				{
					Name:       "box-org-active-11111111",
					RunnerName: "box-org-active-11111111",
					Repo:       "org/active",
					JobID:      101,
					SlotClass:  config.SlotLittle,
					JobClass:   config.SlotLittle,
					CreatedAt:  t0,
				},
			},
		}

		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		want := []string{"org/active"}
		if !slices.Equal(fg.listRunnersCalls, want) {
			t.Fatalf("ListRunners calls = %v, want %v", fg.listRunnersCalls, want)
		}
	})

	t.Run("calls ListRunners only for repo with queued or in-progress run", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Repos = []string{"org/busy", "org/idle"}
		fg := newFakeForge()
		fg.runs["org/busy"] = []forge.WorkflowRun{
			{ID: 10, Name: "CI", HeadBranch: "main", Status: "in_progress", CreatedAt: t0},
		}
		dk := &fakeDocker{}

		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		want := []string{"org/busy"}
		if !slices.Equal(fg.listRunnersCalls, want) {
			t.Fatalf("ListRunners calls = %v, want %v", fg.listRunnersCalls, want)
		}
	})
}

func TestJobProfileRecordingOnPodCompletion(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	t.Run("records peak memory and duration when spawned pod completes", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		storePath := filepath.Join(t.TempDir(), "profiles.json")
		store := profiles.NewStore(storePath, profiles.DefaultMaxSamples)

		now := t0
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{
			{ID: 10, Name: "CI", HeadBranch: "main", HeadSHA: "sha-111", Status: "queued", CreatedAt: t0},
		}
		fg.jobs[10] = []forge.WorkflowJob{
			{ID: 101, RunID: 10, Repo: "org/app", Name: "unit-tests", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: t0},
		}
		dk := &fakeDocker{}

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return now }),
			WithProfileStore(store),
			WithPodMemoryPeakReader(func(_ context.Context, podName string) (int, bool) {
				if len(dk.runCalls) > 0 && podName == dk.runCalls[0].Name {
					return 640, true
				}
				return 0, false
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		// Tick 1: spawn pod for job 101.
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 1 RunOnce() error = %v", err)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("runCalls = %d, want 1", len(dk.runCalls))
		}
		spawned := dk.runCalls[0]

		// Tick 2: pod is active.
		now = t0.Add(20 * time.Second)
		fg.runs["org/app"] = nil
		fg.jobs[10] = nil
		dk.pods = []scheduler.PodState{
			{
				Name:       spawned.Name,
				RunnerName: spawned.RunnerID,
				Repo:       "org/app",
				JobID:      101,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  t0,
			},
		}
		fg.runners["org/app"] = []forge.Runner{
			{ID: 500, Name: spawned.RunnerID, Status: "online", Busy: true},
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 2 RunOnce() error = %v", err)
		}

		// Tick 3: pod disappears (completed naturally without reaping).
		now = t0.Add(45 * time.Second)
		dk.pods = nil
		fg.runners["org/app"] = nil
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 3 RunOnce() error = %v", err)
		}

		got, ok := store.Lookup("org/app", "unit-tests", "sha-111")
		if !ok {
			t.Fatalf("Lookup(org/app, unit-tests, sha-111) returned ok=false, want true")
		}
		if got.SampleCount != 1 {
			t.Errorf("SampleCount = %d, want 1", got.SampleCount)
		}
		if got.P95MemoryMiB != 640 {
			t.Errorf("P95MemoryMiB = %d, want 640", got.P95MemoryMiB)
		}
		if got.P95DurationSeconds != 45 {
			t.Errorf("P95DurationSeconds = %d, want 45", got.P95DurationSeconds)
		}

		reloaded := profiles.NewStore(storePath, profiles.DefaultMaxSamples)
		if err := reloaded.Load(); err != nil {
			t.Fatalf("reloaded.Load() error = %v", err)
		}
		persisted, ok := reloaded.Lookup("org/app", "unit-tests", "sha-111")
		if !ok || persisted.SampleCount != 1 {
			t.Fatalf("persisted Lookup = (%+v, %v), want 1 sample saved on disk", persisted, ok)
		}
	})

	t.Run("resets stored samples when workflow HeadSHA changes", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		storePath := filepath.Join(t.TempDir(), "profiles.json")
		store := profiles.NewStore(storePath, profiles.DefaultMaxSamples)

		now := t0
		fg := newFakeForge()
		dk := &fakeDocker{}
		peakMem := 1024

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return now }),
			WithProfileStore(store),
			WithPodMemoryPeakReader(func(_ context.Context, _ string) (int, bool) {
				return peakMem, true
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		// Run 1 with sha-old.
		fg.runs["org/app"] = []forge.WorkflowRun{
			{ID: 11, Name: "CI", HeadBranch: "main", HeadSHA: "sha-old", Status: "queued", CreatedAt: now},
		}
		fg.jobs[11] = []forge.WorkflowJob{
			{ID: 201, RunID: 11, Repo: "org/app", Name: "build", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: now},
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("run 1 spawn error = %v", err)
		}
		now = now.Add(60 * time.Second)
		fg.runs["org/app"] = nil
		fg.jobs[11] = nil
		dk.pods = nil
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("run 1 complete error = %v", err)
		}

		if got, ok := store.Lookup("org/app", "build", "sha-old"); !ok || got.P95MemoryMiB != 1024 {
			t.Fatalf("after run 1 Lookup(sha-old) = (%+v, %v), want 1024 MiB", got, ok)
		}

		// Run 2 with sha-new.
		peakMem = 256
		run2Start := now
		fg.runs["org/app"] = []forge.WorkflowRun{
			{ID: 12, Name: "CI", HeadBranch: "main", HeadSHA: "sha-new", Status: "queued", CreatedAt: run2Start},
		}
		fg.jobs[12] = []forge.WorkflowJob{
			{ID: 202, RunID: 12, Repo: "org/app", Name: "build", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: run2Start},
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("run 2 spawn error = %v", err)
		}
		now = run2Start.Add(30 * time.Second)
		fg.runs["org/app"] = nil
		fg.jobs[12] = nil
		dk.pods = nil
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("run 2 complete error = %v", err)
		}

		if _, ok := store.Lookup("org/app", "build", "sha-old"); ok {
			t.Fatalf("Lookup(sha-old) returned ok=true after HeadSHA changed, want false")
		}
		got, ok := store.Lookup("org/app", "build", "sha-new")
		if !ok {
			t.Fatalf("Lookup(sha-new) returned ok=false, want true")
		}
		if got.SampleCount != 1 {
			t.Errorf("SampleCount = %d, want 1 after SHA reset", got.SampleCount)
		}
		if got.P95MemoryMiB != 256 {
			t.Errorf("P95MemoryMiB = %d, want 256", got.P95MemoryMiB)
		}
		if got.P95DurationSeconds != 30 {
			t.Errorf("P95DurationSeconds = %d, want 30", got.P95DurationSeconds)
		}
	})

	t.Run("does not record sample when pod is reaped by cold_quiet", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.BootGraceSeconds = 90
		cfg.ColdQuietTicks = 2
		store := profiles.NewStore(filepath.Join(t.TempDir(), "profiles.json"), profiles.DefaultMaxSamples)

		now := t0
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{
			{ID: 13, Name: "CI", HeadBranch: "main", HeadSHA: "sha-reap", Status: "queued", CreatedAt: t0},
		}
		fg.jobs[13] = []forge.WorkflowJob{
			{ID: 301, RunID: 13, Repo: "org/app", Name: "stuck-job", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: t0},
		}
		dk := &fakeDocker{}

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return now }),
			WithProfileStore(store),
			WithPodMemoryPeakReader(func(_ context.Context, _ string) (int, bool) {
				return 512, true
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		// Spawn pod.
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("spawn tick error = %v", err)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("runCalls = %d, want 1", len(dk.runCalls))
		}
		spawned := dk.runCalls[0]

		// Keep pod present with no busy runner past BootGraceSeconds for ColdQuietTicks.
		fg.runs["org/app"] = nil
		fg.jobs[13] = nil
		dk.pods = []scheduler.PodState{
			{
				Name:       spawned.Name,
				RunnerName: spawned.RunnerID,
				Repo:       "org/app",
				JobID:      301,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  t0,
			},
		}
		fg.runners["org/app"] = []forge.Runner{
			{ID: 600, Name: spawned.RunnerID, Status: "online", Busy: false},
		}

		now = t0.Add(100 * time.Second)
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("cold_quiet tick 1 error = %v", err)
		}
		now = t0.Add(110 * time.Second)
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("cold_quiet tick 2 error = %v", err)
		}
		if !slices.Contains(dk.stopCalls, spawned.Name) {
			t.Fatalf("stopCalls = %v, want pod %s reaped by cold_quiet", dk.stopCalls, spawned.Name)
		}

		// Subsequent tick after pod is gone must not record a profile sample.
		now = t0.Add(120 * time.Second)
		dk.pods = nil
		fg.runners["org/app"] = nil
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("post-reap tick error = %v", err)
		}
		if _, ok := store.Lookup("org/app", "stuck-job", "sha-reap"); ok {
			t.Fatalf("Lookup(stuck-job) returned ok=true after cold_quiet reap, want false")
		}
	})
}

func TestStatusSnapshotPoolTelemetry(t *testing.T) {
	t0 := time.Date(2026, 4, 21, 12, 0, 0, 0, time.UTC)

	t.Run("populated in RunOnce when pool limits are configured", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.PoolMemoryMiB = 16384
		cfg.PoolCPUs = 8
		fg := newFakeForge()
		dk := &fakeDocker{
			pods: []scheduler.PodState{
				{
					Name:       "pod-little",
					Repo:       "org/app",
					RunnerName: "pod-little",
					SlotClass:  config.SlotLittle,
					JobClass:   config.SlotLittle,
					CreatedAt:  t0,
				},
				{
					Name:       "pod-big",
					Repo:       "org/app",
					RunnerName: "pod-big",
					SlotClass:  config.SlotBig,
					JobClass:   config.SlotBig,
					CreatedAt:  t0,
				},
			},
		}

		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		snap := d.Snapshot()
		if snap.Pool == nil {
			t.Fatal("StatusSnapshot.Pool = nil, want non-nil when pool limits are set")
		}
		want := PoolStatus{
			MemoryUsedMiB:  6144,
			MemoryLimitMiB: 16384,
			CPUsUsed:       6,
			CPUsLimit:      8,
		}
		if *snap.Pool != want {
			t.Fatalf("StatusSnapshot.Pool = %+v, want %+v", *snap.Pool, want)
		}

		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatalf("json.Marshal(snap) error = %v", err)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("json.Unmarshal(payload) error = %v", err)
		}
		poolRaw, ok := payload["pool"]
		if !ok {
			t.Fatalf("JSON payload missing \"pool\" key: %s", string(raw))
		}
		var poolMap map[string]int
		if err := json.Unmarshal(poolRaw, &poolMap); err != nil {
			t.Fatalf("json.Unmarshal(pool) error = %v", err)
		}
		wantJSON := map[string]int{
			"memory_used_mib":  6144,
			"memory_limit_mib": 16384,
			"cpus_used":        6,
			"cpus_limit":       8,
		}
		if !reflect.DeepEqual(poolMap, wantJSON) {
			t.Fatalf("pool JSON = %v, want %v", poolMap, wantJSON)
		}
	})

	t.Run("populated in RunOnce when only one pool limit is configured", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			memLimit  int
			cpuLimit  int
			wantLimit PoolStatus
		}{
			{
				name:     "memory only",
				memLimit: 8192,
				cpuLimit: 0,
				wantLimit: PoolStatus{
					MemoryUsedMiB:  2048,
					MemoryLimitMiB: 8192,
					CPUsUsed:       2,
					CPUsLimit:      0,
				},
			},
			{
				name:     "cpus only",
				memLimit: 0,
				cpuLimit: 4,
				wantLimit: PoolStatus{
					MemoryUsedMiB:  2048,
					MemoryLimitMiB: 0,
					CPUsUsed:       2,
					CPUsLimit:      4,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := daemonTestConfig(t)
				cfg.PoolMemoryMiB = tc.memLimit
				cfg.PoolCPUs = tc.cpuLimit
				dk := &fakeDocker{
					pods: []scheduler.PodState{
						{
							Name:       "pod-little",
							Repo:       "org/app",
							RunnerName: "pod-little",
							SlotClass:  config.SlotLittle,
							JobClass:   config.SlotLittle,
							CreatedAt:  t0,
						},
					},
				}

				d, err := NewDaemon(cfg, newFakeForge(), dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
					WithClock(func() time.Time { return t0 }),
				)
				if err != nil {
					t.Fatalf("NewDaemon() error = %v", err)
				}

				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("RunOnce() error = %v", err)
				}
				snap := d.Snapshot()
				if snap.Pool == nil {
					t.Fatal("StatusSnapshot.Pool = nil, want non-nil")
				}
				if *snap.Pool != tc.wantLimit {
					t.Fatalf("StatusSnapshot.Pool = %+v, want %+v", *snap.Pool, tc.wantLimit)
				}
			})
		}
	})

	t.Run("nil and omitted from JSON when pool limits are unset", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.PoolMemoryMiB = 0
		cfg.PoolCPUs = 0
		dk := &fakeDocker{}

		d, err := NewDaemon(cfg, newFakeForge(), dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		snap := d.Snapshot()
		if snap.Pool != nil {
			t.Fatalf("StatusSnapshot.Pool = %+v, want nil when pool limits are zero", *snap.Pool)
		}

		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatalf("json.Marshal(snap) error = %v", err)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("json.Unmarshal(payload) error = %v", err)
		}
		if _, ok := payload["pool"]; ok {
			t.Fatalf("JSON payload unexpectedly contains \"pool\" key: %s", string(raw))
		}
	})

	t.Run("excludes reaped pods from Pool", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.BootGraceSeconds = 60
		cfg.ColdQuietTicks = 1
		cfg.PoolMemoryMiB = 16384
		cfg.PoolCPUs = 8
		now := t0.Add(120 * time.Second)

		pod := scheduler.PodState{
			Name:       "box-org-app-reap0001",
			RunnerName: "box-org-app-reap0001",
			Repo:       "org/app",
			JobID:      77,
			SlotClass:  config.SlotLittle,
			JobClass:   config.SlotLittle,
			CreatedAt:  t0,
		}

		fg := newFakeForge()
		fg.runners["org/app"] = []forge.Runner{{ID: 777, Name: pod.RunnerName, Busy: false}}
		fg.deleteResult = forge.Deleted
		dk := &fakeDocker{pods: []scheduler.PodState{pod}}
		planner := scheduler.NewPlanner()
		planner.State.Issued[77] = scheduler.IssuedEntry{
			RunnerName: pod.RunnerName,
			IssuedAt:   t0,
			Repo:       "org/app",
		}

		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return now }),
			WithPlanner(planner),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if len(dk.stopCalls) != 1 {
			t.Fatalf("expected cold_quiet StopPod call, got %d", len(dk.stopCalls))
		}
		snap := d.Snapshot()
		if len(snap.Pods) != 0 {
			t.Fatalf("len(snap.Pods) = %d, want 0 after reap", len(snap.Pods))
		}
		if snap.Pool == nil {
			t.Fatal("StatusSnapshot.Pool = nil, want non-nil when pool limits are set")
		}
		want := PoolStatus{
			MemoryUsedMiB:  0,
			MemoryLimitMiB: 16384,
			CPUsUsed:       0,
			CPUsLimit:      8,
		}
		if *snap.Pool != want {
			t.Fatalf("StatusSnapshot.Pool = %+v, want %+v", *snap.Pool, want)
		}
	})

	t.Run("Clone deep-copies Pool", func(t *testing.T) {
		orig := StatusSnapshot{
			Pool: &PoolStatus{
				MemoryUsedMiB:  2048,
				MemoryLimitMiB: 16384,
				CPUsUsed:       2,
				CPUsLimit:      8,
			},
		}
		cloned := orig.Clone()
		if cloned.Pool == nil {
			t.Fatal("cloned.Pool = nil, want non-nil")
		}
		if cloned.Pool == orig.Pool {
			t.Fatal("cloned.Pool shares pointer with orig.Pool, want deep copy")
		}
		if *cloned.Pool != *orig.Pool {
			t.Fatalf("cloned.Pool = %+v, want %+v", *cloned.Pool, *orig.Pool)
		}

		cloned.Pool.MemoryUsedMiB = 9999
		cloned.Pool.CPUsUsed = 7
		if orig.Pool.MemoryUsedMiB != 2048 || orig.Pool.CPUsUsed != 2 {
			t.Fatalf("mutating cloned.Pool mutated orig.Pool: %+v", *orig.Pool)
		}
	})
}
