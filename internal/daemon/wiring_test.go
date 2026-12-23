package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/network"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
	"gopkg.in/yaml.v3"
)

type fakePodNetwork struct {
	mu             sync.Mutex
	reconcileCalls int
	reconcileErr   error
	allocateCalls  []string
	allocateErr    error
	releaseCalls   []string
	releaseErr     error
	sweepCalls     []map[string]bool
	sweepErr       error
}

func (f *fakePodNetwork) Reconcile(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reconcileCalls++
	return f.reconcileErr
}

func (f *fakePodNetwork) Allocate(_ context.Context, podName string) (PodNetworkAllocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allocateCalls = append(f.allocateCalls, podName)
	if f.allocateErr != nil {
		return PodNetworkAllocation{}, f.allocateErr
	}
	return PodNetworkAllocation{
		Network:        "cipod-" + podNetHex8(podName),
		PodIP:          "10.249.0.3",
		EgressProxy:    "http://10.249.0.2:3128",
		RegistryMirror: "http://10.249.0.2:5000",
	}, nil
}

func (f *fakePodNetwork) Release(_ context.Context, netName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls = append(f.releaseCalls, netName)
	return f.releaseErr
}

func (f *fakePodNetwork) SweepOrphans(_ context.Context, activePods map[string]bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make(map[string]bool, len(activePods))
	for k, v := range activePods {
		cp[k] = v
	}
	f.sweepCalls = append(f.sweepCalls, cp)
	return f.sweepErr
}

type prepareCall struct {
	podName string
	owner   string
	repo    string
	token   string
}

type fakeGitSeed struct {
	mu           sync.Mutex
	prepareCalls []prepareCall
	prepareErr   error
	cleanupCalls []string
	cleanupErr   error
	sweepCalls   []map[string]bool
	sweepErr     error
	scratchRoot  string
}

func (f *fakeGitSeed) Prepare(_ context.Context, podName, owner, repo, token string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepareCalls = append(f.prepareCalls, prepareCall{
		podName: podName,
		owner:   owner,
		repo:    repo,
		token:   token,
	})
	if f.prepareErr != nil {
		return "", f.prepareErr
	}
	root := f.scratchRoot
	if root == "" {
		root = "/var/lib/ci-runners/scratch"
	}
	return filepath.Join(root, podName), nil
}

func (f *fakeGitSeed) Cleanup(podName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanupCalls = append(f.cleanupCalls, podName)
	return f.cleanupErr
}

func (f *fakeGitSeed) SweepOrphans(activePods map[string]bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make(map[string]bool, len(activePods))
	for k, v := range activePods {
		cp[k] = v
	}
	f.sweepCalls = append(f.sweepCalls, cp)
	return f.sweepErr
}

type fakeRegistryCapper struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeRegistryCapper) Enforce(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.err
}

func TestDaemonWiringSpawnPopulatesPodNetworkAndGitSeed(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cfg := daemonTestConfig(t)
	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{
		{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: now.Add(-10 * time.Second)},
	}
	fg.jobs[10] = []forge.WorkflowJob{
		{ID: 101, RunID: 10, Name: "unit", Status: "queued", Labels: []string{"self-hosted", "little"}, CreatedAt: now.Add(-10 * time.Second)},
	}
	dk := &fakeDocker{}
	tokens := fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}}
	planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "a1b2c3d4" }))
	podNet := &fakePodNetwork{}
	gitSeed := &fakeGitSeed{scratchRoot: "/var/lib/ci-runners/scratch"}
	regCap := &fakeRegistryCapper{err: errors.New("non-fatal cache check error")}

	d, err := NewDaemon(
		cfg,
		fg,
		dk,
		tokens,
		WithClock(func() time.Time { return now }),
		WithPlanner(planner),
		WithPodNetwork(podNet),
		WithGitSeed(gitSeed),
		WithRegistryCacheCap(regCap, 10*time.Minute),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}

	if len(dk.runCalls) != 1 {
		t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
	}
	spec := dk.runCalls[0]
	wantNet := "cipod-a1b2c3d4"
	if spec.Network != wantNet {
		t.Fatalf("RunPodSpec.Network = %q, want %q", spec.Network, wantNet)
	}
	if spec.IPv4 != "10.249.0.3" {
		t.Fatalf("RunPodSpec.IPv4 = %q, want 10.249.0.3", spec.IPv4)
	}
	if spec.EgressProxy != "http://10.249.0.2:3128" {
		t.Fatalf("RunPodSpec.EgressProxy = %q, want http://10.249.0.2:3128", spec.EgressProxy)
	}
	if spec.RegistryMirror != "http://10.249.0.2:5000" {
		t.Fatalf("RunPodSpec.RegistryMirror = %q, want http://10.249.0.2:5000", spec.RegistryMirror)
	}
	wantScratch := filepath.Join("/var/lib/ci-runners/scratch", spec.Name)
	if spec.ScratchDir != wantScratch {
		t.Fatalf("RunPodSpec.ScratchDir = %q, want %q", spec.ScratchDir, wantScratch)
	}
	if len(gitSeed.prepareCalls) != 1 {
		t.Fatalf("expected 1 gitSeed.Prepare call, got %d", len(gitSeed.prepareCalls))
	}
	pc := gitSeed.prepareCalls[0]
	if pc.owner != "org" || pc.repo != "app" || pc.token != "token-org" || pc.podName != spec.Name {
		t.Fatalf("unexpected prepare call: %+v", pc)
	}

	// Registry cache cap ran once on startup tick despite returning an error.
	if regCap.calls != 1 {
		t.Fatalf("expected 1 registry cap call, got %d", regCap.calls)
	}

	// Advancing clock by 5 minutes should not re-trigger registry cap enforcement.
	now = now.Add(5 * time.Minute)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce() error = %v", err)
	}
	if regCap.calls != 1 {
		t.Fatalf("expected registry cap calls to remain 1 after 5m, got %d", regCap.calls)
	}

	// Advancing clock past 10 minutes should re-trigger registry cap enforcement.
	now = now.Add(6 * time.Minute)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("third RunOnce() error = %v", err)
	}
	if regCap.calls != 2 {
		t.Fatalf("expected 2 registry cap calls after 11m, got %d", regCap.calls)
	}

	// Run() should invoke Reconcile on startup before canceling.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = d.Run(ctx)
	if podNet.reconcileCalls != 1 {
		t.Fatalf("expected 1 Reconcile call on Run startup, got %d", podNet.reconcileCalls)
	}
}

func TestDaemonWiringRollbackOnRunPodAndGitSeedFailure(t *testing.T) {
	t.Run("RunPod failure releases network and cleans scratch dir", func(t *testing.T) {
		now := time.Date(2026, 12, 13, 12, 10, 0, 0, time.UTC)
		cfg := daemonTestConfig(t)
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 20, Status: "queued", CreatedAt: now}}
		fg.jobs[20] = []forge.WorkflowJob{{ID: 201, RunID: 20, Status: "queued", Labels: []string{"self-hosted", "little"}, CreatedAt: now}}
		dk := &fakeDocker{runErr: errors.New("kata launch failed")}
		planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "deadbeef" }))
		podNet := &fakePodNetwork{}
		gitSeed := &fakeGitSeed{}

		d, err := NewDaemon(
			cfg,
			fg,
			dk,
			fakeTokens{},
			WithClock(func() time.Time { return now }),
			WithPlanner(planner),
			WithPodNetwork(podNet),
			WithGitSeed(gitSeed),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}

		if len(podNet.releaseCalls) != 1 || podNet.releaseCalls[0] != "cipod-deadbeef" {
			t.Fatalf("expected Release([cipod-deadbeef]), got %v", podNet.releaseCalls)
		}
		if len(gitSeed.cleanupCalls) != 1 || !strings.HasSuffix(gitSeed.cleanupCalls[0], "-deadbeef") {
			t.Fatalf("expected Cleanup for pod *-deadbeef, got %v", gitSeed.cleanupCalls)
		}
		if _, exists := planner.State.Issued[201]; exists {
			t.Fatalf("expected Issued[201] to be rolled back on RunPod failure")
		}
	})

	t.Run("GitSeed failure releases allocated network without calling RunPod", func(t *testing.T) {
		now := time.Date(2026, 12, 13, 12, 15, 0, 0, time.UTC)
		cfg := daemonTestConfig(t)
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 21, Status: "queued", CreatedAt: now}}
		fg.jobs[21] = []forge.WorkflowJob{{ID: 202, RunID: 21, Status: "queued", Labels: []string{"self-hosted", "little"}, CreatedAt: now}}
		dk := &fakeDocker{}
		planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "cafebabe" }))
		podNet := &fakePodNetwork{}
		gitSeed := &fakeGitSeed{prepareErr: errors.New("git fetch failed")}

		d, err := NewDaemon(
			cfg,
			fg,
			dk,
			fakeTokens{},
			WithClock(func() time.Time { return now }),
			WithPlanner(planner),
			WithPodNetwork(podNet),
			WithGitSeed(gitSeed),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}

		if len(dk.runCalls) != 0 {
			t.Fatalf("expected 0 RunPod calls on GitSeed failure, got %d", len(dk.runCalls))
		}
		if len(podNet.releaseCalls) != 1 || podNet.releaseCalls[0] != "cipod-cafebabe" {
			t.Fatalf("expected Release([cipod-cafebabe]), got %v", podNet.releaseCalls)
		}
		if _, exists := planner.State.Issued[202]; exists {
			t.Fatalf("expected Issued[202] to be rolled back on GitSeed failure")
		}
	})
}

func TestDaemonWiringOrphanNetworkAndScratchCleanup(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 30, 0, 0, time.UTC)
	cfg := daemonTestConfig(t)
	cfg.ColdQuietTicks = 1
	cfg.BootGraceSeconds = 10

	fg := newFakeForge()
	fg.runners["org/app"] = []forge.Runner{
		{ID: 1, Name: "box-org-app-11111111", Busy: true},
		{ID: 2, Name: "box-org-app-22222222", Busy: false},
	}
	dk := &fakeDocker{
		pods: []scheduler.PodState{
			{
				Name:       "box-org-app-11111111",
				RunnerName: "box-org-app-11111111",
				Repo:       "org/app",
				JobID:      301,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  now.Add(-2 * time.Minute),
			},
			{
				Name:       "box-org-app-22222222",
				RunnerName: "box-org-app-22222222",
				Repo:       "org/app",
				JobID:      302,
				SlotClass:  config.SlotBig,
				JobClass:   config.SlotBig,
				CreatedAt:  now.Add(-2 * time.Minute),
			},
		},
	}
	podNet := &fakePodNetwork{}
	scratchRoot := t.TempDir()
	keepDir := filepath.Join(scratchRoot, "box-org-app-11111111")
	reapDir := filepath.Join(scratchRoot, "box-org-app-22222222")
	exitedDir := filepath.Join(scratchRoot, "box-org-app-33333333")
	for _, dir := range []string{keepDir, reapDir, exitedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	gitSeed := NewLocalGitSeedManager(filepath.Join(t.TempDir(), "mirrors"), scratchRoot)

	d, err := NewDaemon(
		cfg,
		fg,
		dk,
		fakeTokens{},
		WithClock(func() time.Time { return now }),
		WithPodNetwork(podNet),
		WithGitSeed(gitSeed),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}

	if len(dk.stopCalls) != 1 || dk.stopCalls[0] != "box-org-app-22222222" {
		t.Fatalf("expected cold_quiet StopPod for box-org-app-22222222, got %v", dk.stopCalls)
	}
	if len(podNet.sweepCalls) != 1 {
		t.Fatalf("expected 1 podNet.SweepOrphans call, got %d", len(podNet.sweepCalls))
	}
	active := podNet.sweepCalls[0]
	if !active["box-org-app-11111111"] {
		t.Fatalf("expected active pods to include box-org-app-11111111, got %v", active)
	}
	if active["box-org-app-22222222"] || active["box-org-app-33333333"] {
		t.Fatalf("expected reaped and exited pods excluded from active set, got %v", active)
	}

	if _, err := os.Stat(keepDir); err != nil {
		t.Fatalf("expected active pod scratch dir to remain, stat err = %v", err)
	}
	if _, err := os.Stat(reapDir); !os.IsNotExist(err) {
		t.Fatalf("expected reaped pod scratch dir to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(exitedDir); !os.IsNotExist(err) {
		t.Fatalf("expected exited orphan scratch dir to be removed, stat err = %v", err)
	}
}

func TestDockerPodNetworkManagerAllocateReleaseAndSweep(t *testing.T) {
	var cmds [][]string
	mgr := network.NewManager(func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmds = append(cmds, append([]string{name}, args...))
		if len(args) >= 2 && args[0] == "network" && args[1] == "ls" {
			return []byte("cipod-11111111\ncipod-99999999\n"), nil
		}
		if len(args) >= 2 && args[0] == "network" && args[1] == "inspect" {
			return []byte("cipod-11111111 10.249.0.0/29\ncipod-99999999 10.249.0.8/29\n"), nil
		}
		return nil, nil
	})
	adapter := NewDockerPodNetworkManager(mgr, "ci-egress")

	alloc, err := adapter.Allocate(context.Background(), "box-org-app-abcd1234")
	if err != nil {
		t.Fatalf("Allocate() error = %v", err)
	}
	if alloc.Network != "cipod-abcd1234" {
		t.Fatalf("Network = %q, want cipod-abcd1234", alloc.Network)
	}
	if alloc.PodIP != "10.249.0.19" {
		t.Fatalf("PodIP = %q, want 10.249.0.19", alloc.PodIP)
	}
	if alloc.EgressProxy != "http://10.249.0.18:3128" {
		t.Fatalf("EgressProxy = %q, want http://10.249.0.18:3128", alloc.EgressProxy)
	}
	if alloc.RegistryMirror != "http://10.249.0.18:5000" {
		t.Fatalf("RegistryMirror = %q, want http://10.249.0.18:5000", alloc.RegistryMirror)
	}

	if err := adapter.SweepOrphans(context.Background(), map[string]bool{
		"box-org-app-11111111": true,
	}); err != nil {
		t.Fatalf("SweepOrphans() error = %v", err)
	}

	var removedOrphan, keptActive bool
	keptActive = true
	for _, cmd := range cmds {
		joined := strings.Join(cmd, " ")
		if strings.Contains(joined, "network rm cipod-99999999") {
			removedOrphan = true
		}
		if strings.Contains(joined, "network rm cipod-11111111") {
			keptActive = false
		}
	}
	if !removedOrphan || !keptActive {
		t.Fatalf("expected cipod-99999999 removed and cipod-11111111 kept; cmds=%v", cmds)
	}
}

type composeVolumeMount struct {
	Short  string
	Type   string `yaml:"type"`
	Source string `yaml:"source"`
	Target string `yaml:"target"`
	Bind   *struct {
		CreateHostPath *bool `yaml:"create_host_path"`
	} `yaml:"bind"`
}

func (m *composeVolumeMount) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		return value.Decode(&m.Short)
	}
	type rawMount composeVolumeMount
	var rm rawMount
	if err := value.Decode(&rm); err != nil {
		return err
	}
	*m = composeVolumeMount(rm)
	return nil
}

func TestDockerComposeWiring(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	var doc struct {
		Services map[string]struct {
			Image string `yaml:"image"`
			Build struct {
				Context    string `yaml:"context"`
				Dockerfile string `yaml:"dockerfile"`
			} `yaml:"build"`
			ContainerName string               `yaml:"container_name"`
			Command       []string             `yaml:"command"`
			Environment   map[string]string    `yaml:"environment"`
			Tmpfs         []string             `yaml:"tmpfs"`
			Volumes       []composeVolumeMount `yaml:"volumes"`
			DependsOn     []string             `yaml:"depends_on"`
			Networks      []string             `yaml:"networks"`
		} `yaml:"services"`
		Networks map[string]struct {
			Driver     string            `yaml:"driver"`
			DriverOpts map[string]string `yaml:"driver_opts"`
		} `yaml:"networks"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal docker-compose.yml: %v", err)
	}

	for _, oldSvc := range []string{"ci-" + "gate", "ci-egress", "ci-" + "registry"} {
		if _, exists := doc.Services[oldSvc]; exists {
			t.Fatalf("legacy service key %q must be removed from docker-compose.yml", oldSvc)
		}
	}
	if _, exists := doc.Networks["ci-"+"gate-ctrl"]; exists {
		t.Fatalf("legacy control network must be removed from docker-compose.yml")
	}
	if _, exists := doc.Networks["ci-runners-ctrl"]; !exists {
		t.Fatalf("missing ci-runners-ctrl network in docker-compose.yml")
	}

	orch, ok := doc.Services["orchestrator"]
	if !ok {
		t.Fatalf("missing orchestrator service")
	}
	if orch.ContainerName != "ci-runners" {
		t.Fatalf("orchestrator container_name = %q, want ci-runners", orch.ContainerName)
	}
	wantOrchImage := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:${CI_RUNNERS_VERSION:-latest}"
	if orch.Image != wantOrchImage {
		t.Fatalf("orchestrator image = %q, want %q", orch.Image, wantOrchImage)
	}
	if orch.Build.Context != "." || orch.Build.Dockerfile != "images/ci-runners/Dockerfile" {
		t.Fatalf("orchestrator build = %+v, want context=. dockerfile=images/ci-runners/Dockerfile", orch.Build)
	}
	wantRunnerImage := "${CI_RUNNER_IMAGE:-ghcr.io/hanzhad/self-hosted-ci-runners/runner:${CI_RUNNERS_VERSION:-latest}}"
	if orch.Environment["CI_RUNNER_IMAGE"] != wantRunnerImage {
		t.Fatalf("orchestrator CI_RUNNER_IMAGE = %q, want %q", orch.Environment["CI_RUNNER_IMAGE"], wantRunnerImage)
	}
	wantOrchEnvImage := "${CI_ORCHESTRATOR_IMAGE:-ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:${CI_RUNNERS_VERSION:-latest}}"
	if orch.Environment["CI_ORCHESTRATOR_IMAGE"] != wantOrchEnvImage {
		t.Fatalf("orchestrator CI_ORCHESTRATOR_IMAGE = %q, want %q", orch.Environment["CI_ORCHESTRATOR_IMAGE"], wantOrchEnvImage)
	}
	egress, ok := doc.Services["egress"]
	if !ok {
		t.Fatalf("missing egress service")
	}
	if egress.ContainerName != "ci-egress" {
		t.Fatalf("egress container_name = %q, want ci-egress", egress.ContainerName)
	}
	wantEgressImage := "ghcr.io/hanzhad/self-hosted-ci-runners/egress:${CI_RUNNERS_VERSION:-latest}"
	if egress.Image != wantEgressImage {
		t.Fatalf("egress image = %q, want %q", egress.Image, wantEgressImage)
	}
	if egress.Build.Context != "." || egress.Build.Dockerfile != "images/ci-egress/Dockerfile" {
		t.Fatalf("egress build = %+v, want context=. dockerfile=images/ci-egress/Dockerfile", egress.Build)
	}
	reg, ok := doc.Services["registry"]
	if !ok {
		t.Fatalf("missing registry service")
	}

	wantCmd := []string{"daemon", "--addr", "0.0.0.0:47291"}
	if len(orch.Command) != len(wantCmd) {
		t.Fatalf("orchestrator command = %v, want %v", orch.Command, wantCmd)
	}
	for i := range wantCmd {
		if orch.Command[i] != wantCmd[i] {
			t.Fatalf("orchestrator command = %v, want %v", orch.Command, wantCmd)
		}
	}
	if !slices.Equal(orch.DependsOn, []string{"egress", "registry"}) {
		t.Fatalf("orchestrator depends_on = %v, want [egress registry]", orch.DependsOn)
	}
	if !slices.Equal(egress.DependsOn, []string{"registry"}) {
		t.Fatalf("egress depends_on = %v, want [registry]", egress.DependsOn)
	}

	if egress.ContainerName == "" || orch.Environment["CI_EGRESS_CONTAINER"] != egress.ContainerName {
		t.Fatalf("CI_EGRESS_CONTAINER=%q does not match egress container_name=%q",
			orch.Environment["CI_EGRESS_CONTAINER"], egress.ContainerName)
	}

	regCacheDir := strings.TrimSpace(orch.Environment["CI_REGISTRY_CACHE_DIR"])
	if regCacheDir == "" {
		t.Fatalf("orchestrator must set CI_REGISTRY_CACHE_DIR")
	}

	regVol := ""
	for _, v := range reg.Volumes {
		src, dst, hasColon := strings.Cut(v.Short, ":")
		if hasColon && dst == "/var/lib/registry" {
			regVol = src
			break
		}
	}
	if regVol == "" {
		t.Fatalf("registry must mount a volume at /var/lib/registry, got %v", reg.Volumes)
	}

	for _, tm := range orch.Tmpfs {
		if strings.Contains(tm, "/run/ci-runners") {
			t.Fatalf("orchestrator must NOT mount /run/ci-runners as tmpfs, got %q", tm)
		}
	}
	for _, v := range append(slices.Clone(egress.Volumes), reg.Volumes...) {
		if strings.Contains(v.Short, "/run/ci-runners") || v.Target == "/run/ci-runners" {
			t.Fatalf("egress/registry must NOT mount /run/ci-runners, got %+v", v)
		}
	}

	foundConfigBind := false
	foundStateBind := false
	foundRegMount := false
	foundRuntimeBind := false
	for _, v := range orch.Volumes {
		if v.Short != "" {
			if strings.Contains(v.Short, "ci-runner-cache") || strings.Contains(v.Short, "/mnt/cache") {
				t.Fatalf("orchestrator must NOT mount ci-runner-cache directly, got %q", v.Short)
			}
			if v.Short == "${CI_RUNNERS_CONFIG_DIR:-./config}:/etc/ci-runners:ro" {
				foundConfigBind = true
			}
			if v.Short == "${CI_RUNNERS_STATE_DIR:-/var/lib/ci-runners}:/var/lib/ci-runners" {
				foundStateBind = true
			}
			src, dst, hasColon := strings.Cut(v.Short, ":")
			if hasColon && src == regVol && dst == regCacheDir {
				foundRegMount = true
			}
			continue
		}
		if v.Type == "bind" && v.Target == "/run/ci-runners" {
			if v.Source != "${CI_RUNNERS_RUN_DIR:-/run/ci-runners}" {
				t.Fatalf("orchestrator /run/ci-runners bind source = %q, want ${CI_RUNNERS_RUN_DIR:-/run/ci-runners}", v.Source)
			}
			if v.Bind == nil || v.Bind.CreateHostPath == nil || *v.Bind.CreateHostPath {
				t.Fatalf("orchestrator /run/ci-runners bind mount must set bind.create_host_path: false, got %+v", v)
			}
			foundRuntimeBind = true
		}
	}
	if !foundConfigBind {
		t.Fatalf("orchestrator must bind mount ${CI_RUNNERS_CONFIG_DIR:-./config}:/etc/ci-runners:ro, got %v", orch.Volumes)
	}
	if !foundStateBind {
		t.Fatalf("orchestrator must bind mount ${CI_RUNNERS_STATE_DIR:-/var/lib/ci-runners}:/var/lib/ci-runners, got %v", orch.Volumes)
	}
	if !foundRuntimeBind {
		t.Fatalf("orchestrator must bind mount ${CI_RUNNERS_RUN_DIR:-/run/ci-runners} to /run/ci-runners with create_host_path: false, got %v", orch.Volumes)
	}
	if orch.Environment["CI_RUNNERS_STATE_DIR"] != "${CI_RUNNERS_STATE_DIR:-/var/lib/ci-runners}" {
		t.Fatalf("orchestrator CI_RUNNERS_STATE_DIR = %q, want ${CI_RUNNERS_STATE_DIR:-/var/lib/ci-runners}", orch.Environment["CI_RUNNERS_STATE_DIR"])
	}
	if !foundRegMount {
		t.Fatalf("orchestrator must mount volume %q at CI_REGISTRY_CACHE_DIR %q, got %v", regVol, regCacheDir, orch.Volumes)
	}

	netCfg, ok := doc.Networks["ciegress0"]
	if !ok {
		t.Fatalf("missing networks.ciegress0 in docker-compose.yml")
	}
	if netCfg.Driver != "bridge" {
		t.Fatalf("networks.ciegress0 driver = %q, want bridge", netCfg.Driver)
	}
	if got := netCfg.DriverOpts["com.docker.network.bridge.name"]; got != "ciegress0" {
		t.Fatalf("networks.ciegress0 driver_opts[com.docker.network.bridge.name] = %q, want ciegress0", got)
	}
	if _, exists := doc.Networks["cidirect0"]; exists {
		t.Fatalf("unreferenced networks.cidirect0 must not be declared in docker-compose.yml")
	}
	for svcName, svc := range doc.Services {
		if slices.Contains(svc.Networks, "cidirect0") {
			t.Fatalf("service %q must not attach to cidirect0 in docker-compose.yml", svcName)
		}
	}
}

func TestLocalGitSeedManagerHostScratchRoot(t *testing.T) {
	mgr := NewLocalGitSeedManager(filepath.Join(t.TempDir(), "mirrors"), "/var/lib/ci-runners/scratch")
	if got := mgr.hostScratchPath("pod-1"); got != filepath.Join("/var/lib/ci-runners/scratch", "pod-1") {
		t.Fatalf("default hostScratchPath = %q, want /var/lib/ci-runners/scratch/pod-1", got)
	}
	mgr.WithHostScratchRoot("/srv/ci/scratch")
	if got := mgr.hostScratchPath("pod-1"); got != filepath.Join("/srv/ci/scratch", "pod-1") {
		t.Fatalf("overridden hostScratchPath = %q, want /srv/ci/scratch/pod-1", got)
	}
}

func TestLocalGitSeedManagerPrepareFallbackOnMirrorFailure(t *testing.T) {
	scratchRoot := t.TempDir()
	mirrorRoot := filepath.Join(t.TempDir(), "mirrors")
	var logs []string
	mgr := NewLocalGitSeedManager(mirrorRoot, scratchRoot).
		WithHostScratchRoot("/srv/ci/scratch").
		WithLogger(func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		})
	// Point git to a missing binary so Sync fails deterministically without network calls.
	mgr.mirror.GitBin = filepath.Join(t.TempDir(), "missing-git")

	gotPath, err := mgr.Prepare(context.Background(), "box-org-app-12345678", "org", "app", "test-pat")
	if err != nil {
		t.Fatalf("Prepare() unexpected error on mirror sync failure: %v", err)
	}
	wantPath := filepath.Join("/srv/ci/scratch", "box-org-app-12345678")
	if gotPath != wantPath {
		t.Fatalf("Prepare() path = %q, want %q", gotPath, wantPath)
	}

	podScratchDir := filepath.Join(scratchRoot, "box-org-app-12345678")
	if info, statErr := os.Stat(podScratchDir); statErr != nil || !info.IsDir() {
		t.Fatalf("expected pod scratch dir %s to exist, stat err = %v", podScratchDir, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(podScratchDir, "git-seed")); !os.IsNotExist(statErr) {
		t.Fatalf("expected no git-seed dir on sync failure, stat err = %v", statErr)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "mirror sync failed") || !strings.Contains(logs[0], "org/app") {
		t.Fatalf("expected 1 mirror sync warning log, got %v", logs)
	}

	// Cleanup must still remove the pod scratch directory cleanly when git-seed is absent.
	if err := mgr.Cleanup("box-org-app-12345678"); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if _, statErr := os.Stat(podScratchDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected pod scratch dir to be removed by Cleanup, stat err = %v", statErr)
	}
}

type fakeHostCachePruner struct {
	mu           sync.Mutex
	triggerCalls int
	waitCalls    int
	cachedBytes  int64
	maxBytes     int64
}

func (f *fakeHostCachePruner) TriggerAsync(_ context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggerCalls++
}

func (f *fakeHostCachePruner) WaitAsync() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitCalls++
}

func (f *fakeHostCachePruner) CachedBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cachedBytes
}

func (f *fakeHostCachePruner) MaxBytes() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxBytes
}

func (f *fakeHostCachePruner) SetMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	f.mu.Lock()
	f.maxBytes = maxBytes
	f.mu.Unlock()
}

func (f *fakeHostCachePruner) counts() (triggers, waits int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.triggerCalls, f.waitCalls
}

func TestDaemonWiringHostCachePrunerTriggersAndStatus(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cfg := daemonTestConfig(t)
	cfg.CacheMaxGB = 15
	cfg.Slots.Little.MaxBusySeconds = 3600
	fg := newFakeForge()
	fg.runners["org/app"] = []forge.Runner{
		{ID: 1, Name: "box-org-app-11111111", Busy: true},
	}
	dk := &fakeDocker{
		pods: []scheduler.PodState{
			{
				Name:       "box-org-app-11111111",
				RunnerName: "box-org-app-11111111",
				Repo:       "org/app",
				JobID:      101,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  now,
			},
		},
	}
	pruner := &fakeHostCachePruner{
		cachedBytes: 3 << 30,
		maxBytes:    cfg.CacheMaxBytes(),
	}

	d, err := NewDaemon(
		cfg,
		fg,
		dk,
		fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return now }),
		WithHostCachePruner(pruner, 0),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	if d.hostCachePruneInterval != DefaultHostCachePruneInterval {
		t.Fatalf("hostCachePruneInterval = %v, want %v when <= 0 passed", d.hostCachePruneInterval, DefaultHostCachePruneInterval)
	}

	// 1. Startup tick triggers prune and populates CacheBytes / CacheMaxBytes in StatusSnapshot.
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 1 RunOnce() error = %v", err)
	}
	if triggers, _ := pruner.counts(); triggers != 1 {
		t.Fatalf("expected 1 startup trigger, got %d", triggers)
	}
	snap := d.Snapshot()
	if snap.CacheBytes != 3<<30 || snap.CacheMaxBytes != int64(15)<<30 {
		t.Fatalf("snapshot cache metrics = (%d, %d), want (%d, %d)", snap.CacheBytes, snap.CacheMaxBytes, int64(3)<<30, int64(15)<<30)
	}

	// 2. Advancing 5m (< 10m) with same pod active does not trigger prune.
	now = now.Add(5 * time.Minute)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 2 RunOnce() error = %v", err)
	}
	if triggers, _ := pruner.counts(); triggers != 1 {
		t.Fatalf("expected triggers to remain 1 after 5m with active pod, got %d", triggers)
	}

	// 3. Advancing past 10m interval triggers prune.
	now = now.Add(6 * time.Minute)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 3 RunOnce() error = %v", err)
	}
	if triggers, _ := pruner.counts(); triggers != 2 {
		t.Fatalf("expected 2 triggers after 11m, got %d", triggers)
	}

	// 4. ListPods failure preserves prevActivePods and still populates CacheBytes / CacheMaxBytes.
	now = now.Add(1 * time.Minute)
	dk.listErr = errors.New("docker unavailable")
	if _, err := d.RunOnce(context.Background()); err == nil {
		t.Fatalf("expected ListPods error on tick 4")
	}
	if triggers, _ := pruner.counts(); triggers != 2 {
		t.Fatalf("expected triggers to remain 2 on ListPods failure, got %d", triggers)
	}
	errSnap := d.Snapshot()
	if errSnap.CacheBytes != 3<<30 || errSnap.CacheMaxBytes != int64(15)<<30 {
		t.Fatalf("error snapshot cache metrics = (%d, %d), want (%d, %d)", errSnap.CacheBytes, errSnap.CacheMaxBytes, int64(3)<<30, int64(15)<<30)
	}

	// 5. ListPods recovers with pod exited (absent from finalPods): triggers prune despite < 10m since last prune.
	dk.listErr = nil
	dk.pods = nil
	now = now.Add(1 * time.Minute)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 5 RunOnce() error = %v", err)
	}
	if triggers, _ := pruner.counts(); triggers != 3 {
		t.Fatalf("expected 3 triggers after pod exit, got %d", triggers)
	}

	// 6. Pod reap (cold_quiet) also removes pod from finalPods and triggers prune.
	now = now.Add(1 * time.Minute)
	dk.pods = []scheduler.PodState{
		{
			Name:       "box-org-app-22222222",
			RunnerName: "box-org-app-22222222",
			Repo:       "org/app",
			JobID:      102,
			SlotClass:  config.SlotLittle,
			JobClass:   config.SlotLittle,
			CreatedAt:  now.Add(-5 * time.Minute),
		},
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 6 RunOnce() error = %v", err)
	}
	// Pod 22222222 was spawned/observed; no prior exit -> still 3.
	if triggers, _ := pruner.counts(); triggers != 3 {
		t.Fatalf("expected triggers to remain 3 when new pod appears, got %d", triggers)
	}
	// Now reap 22222222 via cold_quiet on next tick (1 minute later).
	cfg.ColdQuietTicks = 1
	cfg.BootGraceSeconds = 10
	d.cfg = cfg
	fg.runners["org/app"] = []forge.Runner{{ID: 22, Name: "box-org-app-22222222", Busy: false}}
	now = now.Add(1 * time.Minute)
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("tick 7 RunOnce() error = %v", err)
	}
	if triggers, _ := pruner.counts(); triggers != 4 {
		t.Fatalf("expected 4 triggers after pod reap, got %d", triggers)
	}

	// 7. Daemon.Run() waits for async host cache prune on exit.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = d.Run(ctx)
	if _, waits := pruner.counts(); waits != 1 {
		t.Fatalf("expected WaitAsync() called once on Daemon.Run exit, got %d", waits)
	}
}

type fakeGitReadTokens struct {
	owners     []auth.OwnerTokenMeta
	ownerToken string
	gitToken   string
	gitErr     error
	gitCalls   int
	getCalls   int
	lastOwner  string
	lastRepo   string
}

func (f *fakeGitReadTokens) GetToken(owner string) (string, error) {
	f.getCalls++
	if f.ownerToken != "" {
		return f.ownerToken, nil
	}
	return "token-" + owner, nil
}

func (f *fakeGitReadTokens) GetGitReadToken(owner, repo string) (string, error) {
	f.gitCalls++
	f.lastOwner = owner
	f.lastRepo = repo
	return f.gitToken, f.gitErr
}

func (f *fakeGitReadTokens) ListOwners() ([]auth.OwnerTokenMeta, error) {
	return f.owners, nil
}

func TestDaemonWiringPrefersGitReadTokenOverGetToken(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	cfg := daemonTestConfig(t)
	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{
		{ID: 50, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: now},
	}
	fg.jobs[50] = []forge.WorkflowJob{
		{ID: 501, RunID: 50, Name: "unit", Status: "queued", Labels: []string{"self-hosted", "little"}, CreatedAt: now},
	}
	dk := &fakeDocker{}
	tokens := &fakeGitReadTokens{
		owners:     []auth.OwnerTokenMeta{{Owner: "org"}},
		ownerToken: "owner-only-token",
		gitToken:   "git-read-token",
	}
	gitSeed := &fakeGitSeed{scratchRoot: "/var/lib/ci-runners/scratch"}
	d, err := NewDaemon(
		cfg,
		fg,
		dk,
		tokens,
		WithClock(func() time.Time { return now }),
		WithGitSeed(gitSeed),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if tokens.gitCalls != 1 || tokens.lastOwner != "org" || tokens.lastRepo != "app" {
		t.Fatalf("expected 1 GetGitReadToken(org, app) call, got calls=%d owner=%q repo=%q", tokens.gitCalls, tokens.lastOwner, tokens.lastRepo)
	}
	if tokens.getCalls != 0 {
		t.Fatalf("expected GetToken skipped when GetGitReadToken is implemented, got %d calls", tokens.getCalls)
	}
	if len(gitSeed.prepareCalls) != 1 || gitSeed.prepareCalls[0].token != "git-read-token" {
		t.Fatalf("expected gitSeed.Prepare token=git-read-token, got %+v", gitSeed.prepareCalls)
	}
}

func TestDaemonWiringLogsTokenErrorAndPassesEmptyToken(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 5, 0, 0, time.UTC)
	cfg := daemonTestConfig(t)
	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{
		{ID: 60, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: now},
	}
	fg.jobs[60] = []forge.WorkflowJob{
		{ID: 601, RunID: 60, Name: "unit", Status: "queued", Labels: []string{"self-hosted", "little"}, CreatedAt: now},
	}
	dk := &fakeDocker{}
	tokens := &fakeGitReadTokens{
		owners: []auth.OwnerTokenMeta{{Owner: "org"}},
		gitErr: fmt.Errorf("%w: app 42 missing contents:read", auth.ErrGitReadPermissionMissing),
	}
	gitSeed := &fakeGitSeed{scratchRoot: "/var/lib/ci-runners/scratch"}
	var logs []string
	d, err := NewDaemon(
		cfg,
		fg,
		dk,
		tokens,
		WithClock(func() time.Time { return now }),
		WithGitSeed(gitSeed),
		WithLogger(func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		}),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if len(gitSeed.prepareCalls) != 1 || gitSeed.prepareCalls[0].token != "" {
		t.Fatalf("expected gitSeed.Prepare called with empty token, got %+v", gitSeed.prepareCalls)
	}
	if len(dk.runCalls) != 1 {
		t.Fatalf("expected pod to still spawn without seed, got %d RunPod calls", len(dk.runCalls))
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "org/app") || !strings.Contains(joined, "contents:read") {
		t.Fatalf("expected explicit diagnostic log for git-seed token error, got:\n%s", joined)
	}
}

func TestLocalGitSeedManagerSkipsFetchOnEmptyToken(t *testing.T) {
	scratchRoot := t.TempDir()
	mirrorRoot := filepath.Join(t.TempDir(), "mirrors")
	marker := filepath.Join(t.TempDir(), "git-invoked")
	fakeGit := filepath.Join(t.TempDir(), "fake-git.sh")
	script := "#!/bin/sh\necho invoked > \"" + marker + "\"\nexit 1\n"
	if err := os.WriteFile(fakeGit, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake git: %v", err)
	}

	var logs []string
	mgr := NewLocalGitSeedManager(mirrorRoot, scratchRoot).
		WithRemoteURL(func(owner, repo string) string {
			return "https://example.invalid/" + owner + "/" + repo + ".git"
		}).
		WithLogger(func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		})
	mgr.mirror.GitBin = fakeGit

	gotPath, err := mgr.Prepare(context.Background(), "box-org-app-empty001", "org", "app", "")
	if err != nil {
		t.Fatalf("Prepare() unexpected error: %v", err)
	}
	if gotPath != filepath.Join(scratchRoot, "box-org-app-empty001") {
		t.Fatalf("Prepare() path = %q", gotPath)
	}
	if info, statErr := os.Stat(gotPath); statErr != nil || !info.IsDir() {
		t.Fatalf("expected pod scratch dir created, stat err = %v", statErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("git binary must not be invoked when token is empty")
	}
	if len(logs) == 0 {
		t.Fatal("expected warning log when skipping git-seed fetch without token")
	}
}

func TestLocalGitSeedManagerLogsRemediationOnRepoNotFoundOrUnauthorized(t *testing.T) {
	const secretToken = "synthetic-daemon-secret-1111"
	scratchRoot := t.TempDir()
	mirrorRoot := filepath.Join(t.TempDir(), "mirrors")
	fakeGit := filepath.Join(t.TempDir(), "fake-git.sh")
	script := "#!/bin/sh\nif [ \"$1\" = \"init\" ]; then mkdir -p \"$3\" && : > \"$3/HEAD\"; exit 0; fi\necho \"remote: Repository not found.\" >&2\nexit 128\n"
	if err := os.WriteFile(fakeGit, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake git: %v", err)
	}

	var logs []string
	mgr := NewLocalGitSeedManager(mirrorRoot, scratchRoot).
		WithRemoteURL(func(owner, repo string) string {
			return "https://example.invalid/" + owner + "/" + repo + ".git"
		}).
		WithLogger(func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		})
	mgr.mirror.GitBin = fakeGit

	gotPath, err := mgr.Prepare(context.Background(), "box-org-app-autherr1", "org", "app", secretToken)
	if err != nil {
		t.Fatalf("Prepare() unexpected error: %v", err)
	}
	if info, statErr := os.Stat(gotPath); statErr != nil || !info.IsDir() {
		t.Fatalf("expected pod scratch dir created, stat err = %v", statErr)
	}
	joined := strings.Join(logs, "\n")
	if strings.Contains(joined, secretToken) {
		t.Fatalf("warning log leaked token:\n%s", joined)
	}
	lower := strings.ToLower(joined)
	if !strings.Contains(lower, "org/app") || (!strings.Contains(lower, "access") && !strings.Contains(lower, "permission")) {
		t.Fatalf("expected provider-agnostic repo-access remediation hint in logs, got:\n%s", joined)
	}
}
