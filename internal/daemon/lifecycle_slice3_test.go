package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
	"gopkg.in/yaml.v3"
)

type slice3PodNet struct {
	mu       sync.Mutex
	allocs   []string
	released []string
}

func (m *slice3PodNet) Reconcile(context.Context) error { return nil }

func (m *slice3PodNet) Allocate(_ context.Context, podName string) (PodNetworkAllocation, error) {
	netName := "cipod-deadbeef"
	m.mu.Lock()
	m.allocs = append(m.allocs, netName+":"+podName)
	m.mu.Unlock()
	return PodNetworkAllocation{
		Network:        netName,
		PodIP:          "10.249.0.3",
		EgressProxy:    "http://10.249.0.2:3128",
		RegistryMirror: "http://10.249.0.2:5000",
	}, nil
}

func (m *slice3PodNet) Release(_ context.Context, netName string) error {
	m.mu.Lock()
	m.released = append(m.released, netName)
	m.mu.Unlock()
	return nil
}

func (m *slice3PodNet) SweepOrphans(context.Context, map[string]bool) error { return nil }

type slice3GitSeed struct {
	mu           sync.Mutex
	onPrepare    func()
	preparedPods []string
	cleanedPods  []string
}

func (g *slice3GitSeed) Prepare(_ context.Context, podName, _, _, _ string) (string, error) {
	g.mu.Lock()
	g.preparedPods = append(g.preparedPods, podName)
	cb := g.onPrepare
	g.mu.Unlock()
	if cb != nil {
		cb()
	}
	return "/tmp/scratch-" + podName, nil
}

func (g *slice3GitSeed) Cleanup(podName string) error {
	g.mu.Lock()
	g.cleanedPods = append(g.cleanedPods, podName)
	g.mu.Unlock()
	return nil
}

func (g *slice3GitSeed) SweepOrphans(map[string]bool) error { return nil }

func TestDaemonPauseReturnsTimeAndSignalsWakeCh(t *testing.T) {
	cfg := daemonTestConfig(t)
	now := time.Date(2026, 12, 23, 12, 0, 0, 123456789, time.UTC)

	d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{},
		WithClock(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	if cap(d.wakeCh) != 1 {
		t.Fatalf("cap(d.wakeCh) = %d, want 1", cap(d.wakeCh))
	}

	pausedAt, err := d.Pause()
	if err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if !pausedAt.Equal(now) {
		t.Fatalf("Pause() pausedAt = %v, want %v", pausedAt, now)
	}

	select {
	case <-d.wakeCh:
	default:
		t.Fatal("expected wakeCh to be signaled after Pause()")
	}

	// Re-fill wakeCh and call Pause() again: must be non-blocking.
	if _, err := d.Pause(); err != nil {
		t.Fatalf("second Pause() error = %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := d.Pause(); err != nil {
			t.Errorf("third Pause() error = %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Pause() blocked when wakeCh was already full")
	}
}

func TestDaemonPreRunPodPauseRollback(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{{ID: 42, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
	fg.jobs[42] = []forge.WorkflowJob{{
		ID: 4201, RunID: 42, Repo: "org/app", Name: "build", Status: "queued",
		Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
	}}
	dk := &fakeDocker{}
	podNet := &slice3PodNet{}
	gitSeed := &slice3GitSeed{}
	planner := scheduler.NewPlanner()

	d, err := NewDaemon(
		cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
		WithPlanner(planner),
		WithPodNetwork(podNet),
		WithGitSeed(gitSeed),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	gitSeed.onPrepare = func() {
		if _, pErr := d.Pause(); pErr != nil {
			t.Errorf("Pause() during gitSeed.Prepare error = %v", pErr)
		}
	}

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}

	if len(dk.runCalls) != 0 {
		t.Fatalf("expected 0 RunPod calls after pause before RunPod, got %d", len(dk.runCalls))
	}
	if len(gitSeed.preparedPods) != 1 {
		t.Fatalf("expected 1 gitSeed.Prepare call, got %d", len(gitSeed.preparedPods))
	}
	if !slices.Equal(gitSeed.cleanedPods, gitSeed.preparedPods) {
		t.Fatalf("expected gitSeed rollback cleanup for %v, got %v", gitSeed.preparedPods, gitSeed.cleanedPods)
	}
	if !slices.Equal(podNet.released, []string{"cipod-deadbeef"}) {
		t.Fatalf("expected podNet rollback release [cipod-deadbeef], got %v", podNet.released)
	}
	if _, exists := planner.State.Issued[4201]; exists {
		t.Fatalf("expected planner.State.Issued[4201] cleared after pause rollback")
	}
	if !d.Paused() || !d.Snapshot().Paused {
		t.Fatalf("expected Paused=true and Snapshot().Paused=true")
	}
	if snap := d.Snapshot(); snap.Waiting == nil || *snap.Waiting != "paused" {
		t.Fatalf("expected Waiting=paused, got %v", snap.Waiting)
	}
}

func TestNewDaemonSynchronouslyLoadsOwnersAndSetsStarting(t *testing.T) {
	t.Run("unlocked when owners present", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{
			owners: []auth.OwnerTokenMeta{{Owner: "org"}},
		})
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}
		snap := d.Snapshot()
		if snap.Locked {
			t.Fatalf("Snapshot().Locked = true immediately after NewDaemon with owners, want false")
		}
		if len(snap.OwnerTokens) != 1 || snap.OwnerTokens[0].Owner != "org" {
			t.Fatalf("Snapshot().OwnerTokens = %+v, want [org]", snap.OwnerTokens)
		}
		if snap.Waiting == nil || *snap.Waiting != "starting" {
			t.Fatalf("Snapshot().Waiting = %v, want \"starting\"", snap.Waiting)
		}
	})

	t.Run("locked when no owners present", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{})
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}
		snap := d.Snapshot()
		if !snap.Locked {
			t.Fatalf("Snapshot().Locked = false immediately after NewDaemon without owners, want true")
		}
		if len(snap.OwnerTokens) != 0 {
			t.Fatalf("Snapshot().OwnerTokens = %+v, want empty", snap.OwnerTokens)
		}
		if snap.Waiting == nil || *snap.Waiting != "starting" {
			t.Fatalf("Snapshot().Waiting = %v, want \"starting\"", snap.Waiting)
		}
	})
}

func TestRunOncePublishesEarlySnapshotAfterListPodsBeforeForgePoll(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	dk := &fakeDocker{
		pods: []scheduler.PodState{{
			Name:       "box-org-app-early001",
			RunnerName: "box-org-app-early001",
			Repo:       "org/app",
			JobID:      77,
			SlotClass:  config.SlotLittle,
			JobClass:   config.SlotLittle,
			CreatedAt:  t0,
		}},
	}

	d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	var midPollSnap StatusSnapshot
	seen := false
	fg.onListRuns = func() {
		midPollSnap = d.Snapshot()
		seen = true
	}

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if !seen {
		t.Fatal("expected forge.ListQueuedRuns callback to run")
	}
	if midPollSnap.Waiting != nil && *midPollSnap.Waiting == "starting" {
		t.Fatalf("early snapshot during forge polling still had Waiting=\"starting\"")
	}
	if len(midPollSnap.Pods) != 1 || midPollSnap.Pods[0].Name != "box-org-app-early001" {
		t.Fatalf("early snapshot Pods = %+v, want [box-org-app-early001]", midPollSnap.Pods)
	}
}

func TestDaemonHotReloadRunnerImageAndPrecedence(t *testing.T) {
	t.Run("runner_image is hot-reloaded and not startup-bound", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		v1 := "runner_image: ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.0.0\nrepos:\n  - org/app\n"
		writeTestConfigAtomically(t, cfgPath, v1)

		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		cfg.Paths.PauseFile = filepath.Join(dir, "paused")

		t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		fg := newFakeForge()
		dk := &fakeDocker{}
		var logs []string
		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithLogger(func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			}),
			WithConfigReload(cfgPath),
		)
		if err != nil {
			t.Fatalf("NewDaemon: %v", err)
		}

		// Reload to v2.0.0.
		v2 := "runner_image: ghcr.io/hanzhad/self-hosted-ci-runners/runner:v2.0.0\nrepos:\n  - org/app\n"
		writeTestConfigAtomically(t, cfgPath, v2)
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 1, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[1] = []forge.WorkflowJob{{
			ID: 101, RunID: 1, Repo: "org/app", Name: "build", Status: "queued",
			Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
		}}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce v2: %v", err)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
		}
		if got := dk.runCalls[0].Image; got != "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v2.0.0" {
			t.Fatalf("RunPod spec.Image = %q, want v2.0.0", got)
		}
		if got := d.currentConfig().RunnerImage; got != "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v2.0.0" {
			t.Fatalf("currentConfig().RunnerImage = %q, want v2.0.0", got)
		}
		for _, entry := range logs {
			if strings.Contains(entry, "startup-bound") {
				t.Fatalf("runner_image reload emitted unexpected startup-bound warning: %q", entry)
			}
		}

		// Invalid runner_image is rejected and keeps previous v2.0.0.
		bad := "runner_image: \"-invalid image\"\nrepos:\n  - org/app\n"
		writeTestConfigAtomically(t, cfgPath, bad)
		d.maybeReloadConfig()
		if got := d.currentConfig().RunnerImage; got != "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v2.0.0" {
			t.Fatalf("invalid reload overwrote RunnerImage with %q", got)
		}
	})

	t.Run("mergeReloadedConfig runtimeConfigEqual and startupBoundChanges handle RunnerImage", func(t *testing.T) {
		a := config.DefaultConfig()
		a.RunnerImage = "ghcr.io/org/runner:v1"
		b := config.DefaultConfig()
		b.RunnerImage = "ghcr.io/org/runner:v2"

		if runtimeConfigEqual(a, b) {
			t.Fatalf("runtimeConfigEqual returned true for different RunnerImage values")
		}
		if changed := startupBoundChanges(a, b); slices.Contains(changed, "runner_image") {
			t.Fatalf("startupBoundChanges unexpectedly included runner_image: %v", changed)
		}
		merged := mergeReloadedConfig(a, b)
		if merged.RunnerImage != b.RunnerImage {
			t.Fatalf("mergeReloadedConfig().RunnerImage = %q, want %q", merged.RunnerImage, b.RunnerImage)
		}
	})

	t.Run("explicit WithRunnerImage pins over config reload and empty falls back to DefaultRunnerImage", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		writeTestConfigAtomically(t, cfgPath, "runner_image: ghcr.io/org/runner:cfg-v1\nrepos:\n  - org/app\n")
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		cfg.Paths.PauseFile = filepath.Join(dir, "paused")

		pinned := "ghcr.io/org/runner:flag-pinned"
		dPinned, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{},
			WithRunnerImage(pinned),
			WithConfigReload(cfgPath),
		)
		if err != nil {
			t.Fatalf("NewDaemon pinned: %v", err)
		}
		writeTestConfigAtomically(t, cfgPath, "runner_image: ghcr.io/org/runner:cfg-v2\nrepos:\n  - org/app\n")
		dPinned.maybeReloadConfig()
		if dPinned.runnerImage != pinned {
			t.Fatalf("pinned runnerImage = %q, want %q", dPinned.runnerImage, pinned)
		}

		defCfg := daemonTestConfig(t)
		dDef, err := NewDaemon(defCfg, newFakeForge(), &fakeDocker{}, fakeTokens{})
		if err != nil {
			t.Fatalf("NewDaemon default: %v", err)
		}
		if dDef.runnerImage != DefaultRunnerImage {
			t.Fatalf("default runnerImage = %q, want %q", dDef.runnerImage, DefaultRunnerImage)
		}
	})
}

func TestDaemonHotReloadForgeConfigAndTokenProvider(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	v1 := `repos:
  - org/app
forge:
  github:
    apps:
      org:
        app_id: 100
        installation_id: 200
        private_key_file: org-v1.pem
`
	writeTestConfigAtomically(t, cfgPath, v1)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")

	initial := fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}}
	reloadable := NewReloadableTokenProvider(initial)
	var reloadCalls int
	var reloadErr error
	var nextProvider auth.TokenProvider
	var logs []string

	d, err := NewDaemon(
		cfg, newFakeForge(), &fakeDocker{}, reloadable,
		WithConfigReload(cfgPath),
		WithLogger(func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		}),
		WithTokenProviderReloader(func(newCfg config.Config) (auth.TokenProvider, error) {
			reloadCalls++
			if reloadErr != nil {
				return nil, reloadErr
			}
			return nextProvider, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	// Unchanged forge section must not invoke reloader.
	d.maybeReloadConfig()
	if reloadCalls != 0 {
		t.Fatalf("expected 0 reload calls when forge unchanged, got %d", reloadCalls)
	}

	// Changed forge section with reload error keeps previous active provider and logs warning.
	v2 := `repos:
  - org/app
forge:
  github:
    apps:
      org:
        app_id: 101
        installation_id: 201
        private_key_file: org-v2.pem
`
	writeTestConfigAtomically(t, cfgPath, v2)
	reloadErr = errors.New("boom")
	d.maybeReloadConfig()
	if reloadCalls != 1 {
		t.Fatalf("expected 1 reload call on forge change, got %d", reloadCalls)
	}
	if tok, err := reloadable.GetToken("org"); err != nil || tok != "token-org" {
		t.Fatalf("expected previous provider retained after reload error, got (%q, %v)", tok, err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "forge") {
		t.Fatalf("expected warning log mentioning forge reload failure, got %v", logs)
	}

	// Successful reload atomically swaps the shared ReloadableTokenProvider.
	v3 := `repos:
  - org/app
forge:
  github:
    apps:
      neworg:
        app_id: 102
        installation_id: 202
        private_key_file: neworg.pem
`
	writeTestConfigAtomically(t, cfgPath, v3)
	reloadErr = nil
	nextProvider = fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "neworg"}}}
	d.maybeReloadConfig()
	if reloadCalls != 2 {
		t.Fatalf("expected 2 reload calls after successful forge change, got %d", reloadCalls)
	}
	owners, err := reloadable.ListOwners()
	if err != nil || len(owners) != 1 || owners[0].Owner != "neworg" {
		t.Fatalf("expected swapped provider owners [neworg], got (%+v, %v)", owners, err)
	}

	// Forge helpers: cloneConfig, mergeReloadedConfig, runtimeConfigEqual, startupBoundChanges.
	a := config.DefaultConfig()
	b := config.DefaultConfig()
	var node yaml.Node
	if err := yaml.Unmarshal([]byte("apps: {}\n"), &node); err != nil {
		t.Fatalf("yaml.Unmarshal node: %v", err)
	}
	b.Forge = map[string]yaml.Node{"github": node}
	if runtimeConfigEqual(a, b) {
		t.Fatalf("runtimeConfigEqual returned true for differing Forge maps")
	}
	if changed := startupBoundChanges(a, b); slices.Contains(changed, "forge") {
		t.Fatalf("startupBoundChanges unexpectedly included forge: %v", changed)
	}
	merged := mergeReloadedConfig(a, b)
	if !reflect.DeepEqual(merged.Forge, b.Forge) {
		t.Fatalf("mergeReloadedConfig did not copy Forge map")
	}
	cloned := cloneConfig(b)
	if !reflect.DeepEqual(cloned.Forge, b.Forge) {
		t.Fatalf("cloneConfig did not copy Forge map")
	}
}
