package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
)

const (
	testOrchRepo   = "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator"
	testEgressRepo = "ghcr.io/hanzhad/self-hosted-ci-runners/egress"
	testRunnerRepo = "ghcr.io/hanzhad/self-hosted-ci-runners/runner"

	testOrchCID   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testEgressCID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testPodCID    = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	testOtherCID  = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

type taggedImageEntry struct {
	repo string
	tag  string
	id   string
}

type pruneHarness struct {
	mu sync.Mutex

	orchID       string
	orchImage    string
	orchCmd      []string
	orchEnv      []string
	orchMissing  bool
	egressID     string
	egressImage  string
	replacedOrch      bool
	replacedOrchImage string
	replacedEgr       bool

	// Container list returned by `docker ps -a --no-trunc -q`.
	psContainers []string
	psErr        error
	// Inspect JSON payloads keyed by container ID or name.
	containers   map[string]string
	inspectErrID string

	// Image state.
	imageIDs     map[string]string
	imageIDError map[string]error
	taggedImages []taggedImageEntry
	danglingIDs  []string
	repoDigests  map[string][]string

	// RMI behavior.
	rmiErrRefs map[string]error

	// Recorded events.
	events    []string
	pulls     []string
	rmis      []string
	rmiForced bool
	imagesArg [][]string
}

func newPruneHarness() *pruneHarness {
	return &pruneHarness{
		orchID:       testOrchCID,
		orchImage:    "sha256:orch-old",
		orchCmd:      []string{"--control-addr", "0.0.0.0:47291"},
		egressID:     testEgressCID,
		egressImage:  "sha256:egress-old",
		containers:   map[string]string{},
		imageIDs:     map[string]string{},
		imageIDError: map[string]error{},
		repoDigests:  map[string][]string{},
		rmiErrRefs:   map[string]error{},
	}
}

func containerInspectObj(id, name, imageID, configImage string, cmd, env []string, mountType string) string {
	mounts := "[]"
	if mountType != "" {
		mounts = fmt.Sprintf(`[{"Type": %q, "Source": "/run/ci-runners", "Destination": "/run/ci-runners", "RW": true}]`, mountType)
	}
	cmdJSON, _ := json.Marshal(cmd)
	if cmd == nil {
		cmdJSON = []byte("[]")
	}
	envJSON, _ := json.Marshal(env)
	if env == nil {
		envJSON = []byte("[]")
	}
	return fmt.Sprintf(`{
		"Id": %q,
		"Name": %q,
		"Image": %q,
		"Config": {
			"Image": %q,
			"Cmd": %s,
			"Entrypoint": ["/usr/local/bin/app"],
			"User": "65532:65532",
			"Env": %s,
			"Labels": {"com.docker.compose.project": "ci"}
		},
		"HostConfig": {"RestartPolicy": {"Name": "unless-stopped"}},
		"Mounts": %s,
		"NetworkSettings": {
			"Networks": {
				"ci_ctrl": {"IPAddress": "172.28.0.10", "IPAMConfig": {"IPv4Address": "172.28.0.10"}}
			}
		},
		"State": {"Running": true, "Restarting": false}
	}`, id, "/"+name, imageID, configImage, string(cmdJSON), string(envJSON), mounts)
}

func parseDockerCreateOrRun(args []string) (name, image string) {
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--name":
			if i+1 < len(args) {
				name = args[i+1]
				i++
			}
		case "-v", "--mount", "--label", "--tmpfs", "--restart", "--user", "--group-add", "--cap-add", "--cap-drop", "--security-opt", "--add-host", "-e", "-p", "--network", "--ip", "--entrypoint":
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				continue
			}
			return name, args[i]
		}
	}
	return name, ""
}

func (h *pruneHarness) runner() *mockRunner {
	return &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		h.mu.Lock()
		defer h.mu.Unlock()

		if name != "docker" || len(args) == 0 {
			return nil, nil, nil
		}
		line := name + " " + strings.Join(args, " ")
		h.events = append(h.events, line)

		switch args[0] {
		case "pull":
			if len(args) >= 2 {
				h.pulls = append(h.pulls, args[len(args)-1])
			}
			return nil, nil, nil

		case "run", "create":
			name, img := parseDockerCreateOrRun(args)
			switch name {
			case DefaultOrchestratorContainer:
				h.replacedOrch = true
				h.replacedOrchImage = img
			case DefaultEgressContainer:
				h.replacedEgr = true
			}
			return []byte("cid-new\n"), nil, nil

		case "ps":
			if h.psErr != nil {
				return nil, []byte(h.psErr.Error()), h.psErr
			}
			return []byte(strings.Join(h.psContainers, "\n") + "\n"), nil, nil

		case "inspect":
			var objs []string
			for _, target := range args[1:] {
				if strings.HasPrefix(target, "-") {
					continue
				}
				if h.inspectErrID != "" && target == h.inspectErrID {
					return nil, []byte("inspect failed"), errors.New("inspect failed")
				}
				switch target {
				case DefaultOrchestratorContainer:
					if h.orchMissing {
						return nil, []byte("No such object"), errors.New("exit status 1")
					}
					img := h.orchImage
					if h.replacedOrch {
						if id := h.imageIDs[h.replacedOrchImage]; id != "" {
							img = id
						}
					}
					objs = append(objs, containerInspectObj(h.orchID, DefaultOrchestratorContainer, img, testOrchRepo+":v1.2.3", h.orchCmd, h.orchEnv, "bind"))
				case DefaultEgressContainer:
					img := h.egressImage
					if h.replacedEgr {
						if id := h.imageIDs[testEgressRepo+":v1.2.4"]; id != "" {
							img = id
						}
					}
					objs = append(objs, containerInspectObj(h.egressID, DefaultEgressContainer, img, testEgressRepo+":v1.2.3", nil, nil, ""))
				default:
					if raw, ok := h.containers[target]; ok {
						objs = append(objs, raw)
					} else {
						return nil, []byte("No such object: " + target), errors.New("exit status 1")
					}
				}
			}
			return []byte("[" + strings.Join(objs, ",") + "]"), nil, nil

		case "image":
			if len(args) >= 2 && args[1] == "inspect" {
				format := ""
				var refs []string
				for i := 2; i < len(args); i++ {
					if args[i] == "--format" && i+1 < len(args) {
						format = args[i+1]
						i++
						continue
					}
					if strings.HasPrefix(args[i], "--format=") {
						format = strings.TrimPrefix(args[i], "--format=")
						continue
					}
					refs = append(refs, args[i])
				}
				if strings.Contains(format, "RepoDigests") {
					var b strings.Builder
					for _, id := range refs {
						digests := h.repoDigests[id]
						dj, _ := json.Marshal(digests)
						fmt.Fprintf(&b, "%s\t%s\n", id, string(dj))
					}
					return []byte(b.String()), nil, nil
				}
				var b strings.Builder
				for _, ref := range refs {
					if err := h.imageIDError[ref]; err != nil {
						return nil, []byte(err.Error()), err
					}
					id, ok := h.imageIDs[ref]
					if !ok {
						return nil, []byte("No such image: " + ref), errors.New("exit status 1")
					}
					fmt.Fprintf(&b, "%s\n", id)
				}
				return []byte(b.String()), nil, nil
			}

		case "images":
			h.imagesArg = append(h.imagesArg, slices.Clone(args))
			if slices.Contains(args, "dangling=true") {
				if len(h.danglingIDs) == 0 {
					return []byte(""), nil, nil
				}
				return []byte(strings.Join(h.danglingIDs, "\n") + "\n"), nil, nil
			}
			repo := args[len(args)-1]
			var b strings.Builder
			for _, e := range h.taggedImages {
				if e.repo == repo {
					fmt.Fprintf(&b, "%s\t%s\t%s\n", e.repo, e.tag, e.id)
				}
			}
			return []byte(b.String()), nil, nil

		case "rmi":
			for _, a := range args[1:] {
				if a == "-f" || a == "--force" {
					h.rmiForced = true
					continue
				}
				if strings.HasPrefix(a, "-") {
					continue
				}
				h.rmis = append(h.rmis, a)
				if err := h.rmiErrRefs[a]; err != nil {
					return nil, []byte(err.Error()), err
				}
			}
			return nil, nil, nil
		}
		return nil, nil, nil
	}}
}

func testDialOK(context.Context, string, string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, nil
}

func TestApplyVersion(t *testing.T) {
	cases := []struct {
		name    string
		image   string
		version string
		want    string
	}{
		{
			name:    "replaces tag",
			image:   testOrchRepo + ":v1.2.3",
			version: "v1.2.4",
			want:    testOrchRepo + ":v1.2.4",
		},
		{
			name:    "preserves registry port without tag",
			image:   "localhost:5000/org/app",
			version: "v1.0.0",
			want:    "localhost:5000/org/app:v1.0.0",
		},
		{
			name:    "replaces digest with tag",
			image:   testOrchRepo + "@sha256:olddigest",
			version: "v2.0.0",
			want:    testOrchRepo + ":v2.0.0",
		},
		{
			name:    "applies sha256 digest version without colon",
			image:   testOrchRepo + ":v1.2.3",
			version: "@sha256:deadbeef",
			want:    testOrchRepo + "@sha256:deadbeef",
		},
		{
			name:    "empty version leaves image unchanged",
			image:   testOrchRepo + ":v1.2.3",
			version: "",
			want:    testOrchRepo + ":v1.2.3",
		},
		{
			name:    "empty image returns empty",
			image:   "",
			version: "v1.2.4",
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ApplyVersion(tc.image, tc.version); got != tc.want {
				t.Errorf("ApplyVersion(%q, %q) = %q, want %q", tc.image, tc.version, got, tc.want)
			}
		})
	}
}

func TestPostUpgradePrunesSupersededManagedImagesAfterResume(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
	h := newPruneHarness()
	h.imageIDs[testRunnerRepo+":v1.2.4"] = "sha256:runner-new"
	h.imageIDs[testEgressRepo+":v1.2.4"] = "sha256:egress-new"
	h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
	h.psContainers = []string{testOrchCID, testEgressCID}
	h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-new", testOrchRepo+":v1.2.4", h.orchCmd, nil, "bind")
	h.containers[testEgressCID] = containerInspectObj(testEgressCID, DefaultEgressContainer, "sha256:egress-new", testEgressRepo+":v1.2.4", nil, nil, "")
	h.taggedImages = []taggedImageEntry{
		{testOrchRepo, "v1.2.4", "sha256:orch-new"},
		{testOrchRepo, "v1.2.2", "sha256:orch-old"},
		{testOrchRepo, "v1.2.1", "sha256:orch-older"},
		{testOrchRepo, "v1.2.2", "sha256:orch-old"}, // duplicate entry to verify deduplication
		{testEgressRepo, "v1.2.4", "sha256:egress-new"},
		{testEgressRepo, "v1.2.3", "sha256:egress-old"},
		{testRunnerRepo, "v1.2.4", "sha256:runner-new"},
		{testRunnerRepo, "v1.2.3", "sha256:runner-old"},
	}

	res := Run(context.Background(), Options{
		Runner:                h.runner(),
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		DialEgress:            testDialOK,
		Components:            []Component{ComponentRunner, ComponentEgress, ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		EgressContainer:       DefaultEgressContainer,
		DefaultRunnerImage:    testRunnerRepo + ":v1.2.3",
		Version:               "v1.2.4",
		DrainTimeout:          100 * time.Millisecond,
		HealthTimeout:         100 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v, warnings=%v)", res.ExitCode, ExitOK, res.Err, res.Warnings)
	}
	want := []string{
		testEgressRepo + ":v1.2.3",
		testOrchRepo + ":v1.2.1",
		testOrchRepo + ":v1.2.2",
		testRunnerRepo + ":v1.2.3",
	}
	if !slices.Equal(res.PrunedImages, want) {
		t.Errorf("PrunedImages = %v, want %v", res.PrunedImages, want)
	}
	if len(res.WouldPruneImages) != 0 {
		t.Errorf("WouldPruneImages = %v, want empty on real run", res.WouldPruneImages)
	}
	if h.rmiForced {
		t.Errorf("docker rmi must never pass -f/--force")
	}
	if fc.resumeCalls < 1 {
		t.Errorf("expected resume() to be called before pruning")
	}

	lastBackupRM := -1
	firstRMI := -1
	for i, ev := range h.events {
		if strings.HasPrefix(ev, "docker rm ci-runners-backup-") {
			lastBackupRM = i
		}
		if firstRMI == -1 && strings.HasPrefix(ev, "docker rmi ") {
			firstRMI = i
		}
	}
	if lastBackupRM == -1 || firstRMI == -1 || firstRMI <= lastBackupRM {
		t.Errorf("expected docker rmi (idx=%d) after backup removal (idx=%d)", firstRMI, lastBackupRM)
	}
}

func TestNoPruneSkipsAllRMI(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
	h := newPruneHarness()
	h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
	h.taggedImages = []taggedImageEntry{
		{testOrchRepo, "v1.2.4", "sha256:orch-new"},
		{testOrchRepo, "v1.2.3", "sha256:orch-old"},
	}

	res := Run(context.Background(), Options{
		Runner:                h.runner(),
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               "v1.2.4",
		NoPrune:               true,
		DrainTimeout:          100 * time.Millisecond,
		HealthTimeout:         100 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
	}
	if len(h.rmis) != 0 {
		t.Errorf("expected zero docker rmi calls with NoPrune=true, got %v", h.rmis)
	}
	if len(res.PrunedImages) != 0 || len(res.WouldPruneImages) != 0 {
		t.Errorf("expected empty PrunedImages/WouldPruneImages, got pruned=%v would=%v", res.PrunedImages, res.WouldPruneImages)
	}
}

func TestPruneAllowlistSkipsCustomAndUnrelatedRepos(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
	h := newPruneHarness()
	customRunner := "myorg/custom"
	h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
	h.imageIDs[customRunner+":v1.2.4"] = "sha256:custom-new"
	h.psContainers = []string{testOrchCID}
	h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-new", testOrchRepo+":v1.2.4", h.orchCmd, nil, "bind")
	h.taggedImages = []taggedImageEntry{
		{testOrchRepo, "v1.2.4", "sha256:orch-new"},
		{testOrchRepo, "v1.2.2", "sha256:orch-old"},
		{customRunner, "v1.2.4", "sha256:custom-new"},
		{customRunner, "v1.2.2", "sha256:custom-old"},
		{"registry", "2", "sha256:registry-2"},
		{"alpine", "3.24", "sha256:alpine-324"},
	}

	res := Run(context.Background(), Options{
		Runner:                h.runner(),
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentRunner, ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		DefaultRunnerImage:    customRunner + ":v1.2.3",
		Version:               "v1.2.4",
		DrainTimeout:          100 * time.Millisecond,
		HealthTimeout:         100 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
	}
	want := []string{testOrchRepo + ":v1.2.2"}
	if !slices.Equal(res.PrunedImages, want) {
		t.Errorf("PrunedImages = %v, want %v (must skip custom/unrelated repos)", res.PrunedImages, want)
	}
	for _, r := range h.rmis {
		if strings.Contains(r, "myorg/custom") || strings.Contains(r, "registry") || strings.Contains(r, "alpine") {
			t.Errorf("unexpected docker rmi on non-managed image %q", r)
		}
	}
}

func TestPruneDanglingImagesRespectsRepoDigestsAndProtection(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
	h := newPruneHarness()
	h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
	h.psContainers = []string{testOrchCID, testOtherCID}
	h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-new", testOrchRepo+":v1.2.4", h.orchCmd, nil, "bind")
	h.containers[testOtherCID] = containerInspectObj(testOtherCID, "other-holder", "sha256:dangling-protected", "unused:1", nil, nil, "")
	h.danglingIDs = []string{
		"sha256:dangling-eligible",
		"sha256:dangling-protected",
		"sha256:dangling-empty-digests",
		"sha256:dangling-mixed-repo",
		"sha256:dangling-inactive-managed-repo",
	}
	h.repoDigests = map[string][]string{
		"sha256:dangling-eligible":              {testOrchRepo + "@sha256:1111"},
		"sha256:dangling-protected":             {testOrchRepo + "@sha256:2222"},
		"sha256:dangling-empty-digests":         {},
		"sha256:dangling-mixed-repo":            {testOrchRepo + "@sha256:3333", "docker.io/library/alpine@sha256:4444"},
		"sha256:dangling-inactive-managed-repo": {testRunnerRepo + "@sha256:5555"},
	}

	res := Run(context.Background(), Options{
		Runner:                h.runner(),
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               "v1.2.4",
		DrainTimeout:          100 * time.Millisecond,
		HealthTimeout:         100 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
	}
	want := []string{"sha256:dangling-eligible"}
	if !slices.Equal(res.PrunedImages, want) {
		t.Errorf("PrunedImages = %v, want %v", res.PrunedImages, want)
	}
	if h.rmiForced {
		t.Errorf("docker rmi on dangling image must never pass -f/--force")
	}
}

func TestPruneProtectionSetCoversTargetsContainersConfigRunnerAndSharedDigest(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
	h := newPruneHarness()
	h.orchCmd = append(h.orchCmd, "--runner-image", testRunnerRepo+":v1.2.4")
	h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
	h.imageIDs[testRunnerRepo+":v1.2.4"] = "sha256:runner-new"
	// ConfigRunnerImage protects its ref and local ID.
	cfgRunner := testRunnerRepo + ":pinned"
	h.imageIDs[cfgRunner] = "sha256:runner-pinned"
	// Container in ps -a protects its image ID.
	h.psContainers = []string{testOrchCID, testPodCID}
	h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-new", testOrchRepo+":v1.2.4", h.orchCmd, nil, "bind")
	h.containers[testPodCID] = containerInspectObj(testPodCID, "ci-pod-1", "sha256:runner-inuse", testRunnerRepo+":inuse", nil, nil, "")

	h.taggedImages = []taggedImageEntry{
		// Shared digest between :latest and :v1.2.4 (target ID) must NOT be pruned.
		{testOrchRepo, "latest", "sha256:orch-new"},
		{testOrchRepo, "v1.2.4", "sha256:orch-new"},
		// Unreferenced old orchestrator image SHOULD be pruned.
		{testOrchRepo, "v1.2.0", "sha256:orch-ancient"},
		// Runner: target ID, ConfigRunnerImage ID, and container ID are protected.
		{testRunnerRepo, "v1.2.4", "sha256:runner-new"},
		{testRunnerRepo, "pinned", "sha256:runner-pinned"},
		{testRunnerRepo, "inuse", "sha256:runner-inuse"},
		{testRunnerRepo, "old", "sha256:runner-old"},
	}

	res := Run(context.Background(), Options{
		Runner:                h.runner(),
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentRunner, ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		ConfigRunnerImage:     cfgRunner,
		DefaultRunnerImage:    testRunnerRepo + ":v1.2.4",
		Version:               "v1.2.4",
		DrainTimeout:          100 * time.Millisecond,
		HealthTimeout:         100 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
	}
	want := []string{
		testOrchRepo + ":v1.2.0",
		testRunnerRepo + ":old",
	}
	if !slices.Equal(res.PrunedImages, want) {
		t.Errorf("PrunedImages = %v, want %v", res.PrunedImages, want)
	}
}

func TestPruneProtectsDigestPinnedTargetWithoutAppendingLatest(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
	h := newPruneHarness()
	digestVersion := "@sha256:newdigest1234"
	digestRef := testOrchRepo + digestVersion
	h.imageIDs[digestRef] = "sha256:orch-digest-new"
	h.psContainers = []string{testOrchCID}
	h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-digest-new", digestRef, h.orchCmd, nil, "bind")
	h.taggedImages = []taggedImageEntry{
		{testOrchRepo, "latest", "sha256:orch-digest-new"},
		{testOrchRepo, "v1.2.2", "sha256:orch-old"},
	}

	res := Run(context.Background(), Options{
		Runner:                h.runner(),
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               digestVersion,
		DrainTimeout:          100 * time.Millisecond,
		HealthTimeout:         100 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
	}
	want := []string{testOrchRepo + ":v1.2.2"}
	if !slices.Equal(res.PrunedImages, want) {
		t.Errorf("PrunedImages = %v, want %v", res.PrunedImages, want)
	}
	for _, r := range h.rmis {
		if strings.Contains(r, "@sha256:") || strings.Contains(r, ":latest") {
			t.Errorf("digest-pinned target or its shared :latest tag must not be pruned, got %q", r)
		}
	}
}

func TestOnlyRunnerBestEffortOrchInspectNoRestartAndPrunesOnlyRunnerRepo(t *testing.T) {
	cases := []struct {
		name        string
		orchMissing bool
	}{
		{name: "orchestrator present", orchMissing: false},
		{name: "orchestrator absent non-fatal", orchMissing: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC()})
			h := newPruneHarness()
			h.orchMissing = tc.orchMissing
			h.imageIDs[testRunnerRepo+":v1.2.4"] = "sha256:runner-new"
			h.taggedImages = []taggedImageEntry{
				{testRunnerRepo, "v1.2.4", "sha256:runner-new"},
				{testRunnerRepo, "v1.2.3", "sha256:runner-old"},
				{testOrchRepo, "v1.2.2", "sha256:orch-old"},
				{testEgressRepo, "v1.2.2", "sha256:egress-old"},
			}

			res := Run(context.Background(), Options{
				Runner:                h.runner(),
				Control:               fc.client(),
				Components:            []Component{ComponentRunner},
				OrchestratorContainer: DefaultOrchestratorContainer,
				DefaultRunnerImage:    testRunnerRepo + ":v1.2.3",
				Version:               "v1.2.4",
				DrainTimeout:          50 * time.Millisecond,
				HealthTimeout:         50 * time.Millisecond,
				PollInterval:          5 * time.Millisecond,
			})
			if res.ExitCode != ExitOK {
				t.Fatalf("ExitCode = %d, want %d (err=%v, warnings=%v)", res.ExitCode, ExitOK, res.Err, res.Warnings)
			}
			if fc.pauseCalls != 0 || fc.resumeCalls != 0 {
				t.Errorf("expected zero pause/resume calls for --only runner, got pause=%d resume=%d", fc.pauseCalls, fc.resumeCalls)
			}
			for _, ev := range h.events {
				if strings.HasPrefix(ev, "docker stop ") || strings.HasPrefix(ev, "docker rename ") || strings.HasPrefix(ev, "docker run ") {
					t.Errorf("unexpected container lifecycle call %q for --only runner", ev)
				}
			}
			inspectedOrch := false
			for _, ev := range h.events {
				if ev == "docker inspect "+DefaultOrchestratorContainer {
					inspectedOrch = true
					break
				}
			}
			if !inspectedOrch {
				t.Errorf("expected best-effort docker inspect %s for --only runner", DefaultOrchestratorContainer)
			}
			want := []string{testRunnerRepo + ":v1.2.3"}
			if !slices.Equal(res.PrunedImages, want) {
				t.Errorf("PrunedImages = %v, want %v", res.PrunedImages, want)
			}
			for _, args := range h.imagesArg {
				last := args[len(args)-1]
				if last == testOrchRepo || last == testEgressRepo {
					t.Errorf("unexpected docker images query on non-active repo %q", last)
				}
			}
		})
	}
}

func TestDryRunSkipsPullAndRMIAndPlansPruneExcludingScheduledContainers(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC()})
	h := newPruneHarness()
	// Target images are intentionally NOT present locally in h.imageIDs to verify
	// dry-run does not fail closed with "target image ID unavailable".
	h.psContainers = []string{testOrchCID, testEgressCID, testPodCID}
	h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-old", testOrchRepo+":v1.2.3", h.orchCmd, nil, "bind")
	h.containers[testEgressCID] = containerInspectObj(testEgressCID, DefaultEgressContainer, "sha256:egress-old", testEgressRepo+":v1.2.3", nil, nil, "")
	h.containers[testPodCID] = containerInspectObj(testPodCID, "ci-pod-1", "sha256:runner-active", testRunnerRepo+":v1.2.2", nil, nil, "")
	h.taggedImages = []taggedImageEntry{
		{testOrchRepo, "v1.2.3", "sha256:orch-old"},
		{testEgressRepo, "v1.2.3", "sha256:egress-old"},
		{testRunnerRepo, "v1.2.2", "sha256:runner-active"},
		{testRunnerRepo, "v1.2.1", "sha256:runner-stale"},
	}

	res := Run(context.Background(), Options{
		Runner:                h.runner(),
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentRunner, ComponentEgress, ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		EgressContainer:       DefaultEgressContainer,
		DefaultRunnerImage:    testRunnerRepo + ":v1.2.3",
		Version:               "v1.2.4",
		DryRun:                true,
		DrainTimeout:          50 * time.Millisecond,
		HealthTimeout:         50 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v, warnings=%v)", res.ExitCode, ExitOK, res.Err, res.Warnings)
	}
	if len(h.pulls) != 0 {
		t.Errorf("DryRun must skip docker pull, got %v", h.pulls)
	}
	if len(h.rmis) != 0 {
		t.Errorf("DryRun must skip docker rmi, got %v", h.rmis)
	}
	if len(res.PrunedImages) != 0 {
		t.Errorf("DryRun PrunedImages = %v, want empty", res.PrunedImages)
	}
	// orchSpec.ID and egressSpec.ID are excluded from ps -a protection in DryRun,
	// while testPodCID remains protected.
	want := []string{
		testEgressRepo + ":v1.2.3",
		testOrchRepo + ":v1.2.3",
		testRunnerRepo + ":v1.2.1",
	}
	if !slices.Equal(res.WouldPruneImages, want) {
		t.Errorf("WouldPruneImages = %v, want %v", res.WouldPruneImages, want)
	}
	for _, w := range res.Warnings {
		if strings.Contains(strings.ToLower(w), "unavailable") {
			t.Errorf("DryRun must not emit target image ID unavailable warning, got %q", w)
		}
	}
}

func TestPruneFailClosedAndBestEffortSemantics(t *testing.T) {
	t.Run("ps failure skips all pruning with warning", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
		h := newPruneHarness()
		h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
		h.psErr = errors.New("docker ps failed")
		h.taggedImages = []taggedImageEntry{{testOrchRepo, "v1.2.2", "sha256:orch-old"}}

		res := Run(context.Background(), Options{
			Runner:                h.runner(),
			Control:               fc.client(),
			VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
			Components:            []Component{ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			Version:               "v1.2.4",
			DrainTimeout:          100 * time.Millisecond,
			HealthTimeout:         100 * time.Millisecond,
			PollInterval:          5 * time.Millisecond,
		})
		if res.ExitCode != ExitOK {
			t.Fatalf("ExitCode = %d, want %d", res.ExitCode, ExitOK)
		}
		if len(h.rmis) != 0 || len(res.PrunedImages) != 0 {
			t.Errorf("expected no pruning on ps failure, got rmis=%v pruned=%v", h.rmis, res.PrunedImages)
		}
		if len(res.Warnings) == 0 {
			t.Errorf("expected warning when docker ps fails")
		}
	})

	t.Run("container inspect failure skips all pruning with warning", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
		h := newPruneHarness()
		h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
		h.psContainers = []string{testOtherCID}
		h.inspectErrID = testOtherCID
		h.taggedImages = []taggedImageEntry{{testOrchRepo, "v1.2.2", "sha256:orch-old"}}

		res := Run(context.Background(), Options{
			Runner:                h.runner(),
			Control:               fc.client(),
			VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
			Components:            []Component{ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			Version:               "v1.2.4",
			DrainTimeout:          100 * time.Millisecond,
			HealthTimeout:         100 * time.Millisecond,
			PollInterval:          5 * time.Millisecond,
		})
		if res.ExitCode != ExitOK {
			t.Fatalf("ExitCode = %d, want %d", res.ExitCode, ExitOK)
		}
		if len(h.rmis) != 0 || len(res.PrunedImages) != 0 {
			t.Errorf("expected no pruning on inspect failure, got rmis=%v pruned=%v", h.rmis, res.PrunedImages)
		}
		if len(res.Warnings) == 0 {
			t.Errorf("expected warning when container inspect fails")
		}
	})

	t.Run("missing pulledID skips only that repo with warning", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
		h := newPruneHarness()
		h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
		h.imageIDError[testRunnerRepo+":v1.2.4"] = errors.New("image inspect failed")
		h.psContainers = []string{testOrchCID}
		h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-new", testOrchRepo+":v1.2.4", h.orchCmd, nil, "bind")
		h.taggedImages = []taggedImageEntry{
			{testOrchRepo, "v1.2.4", "sha256:orch-new"},
			{testOrchRepo, "v1.2.2", "sha256:orch-old"},
			{testRunnerRepo, "v1.2.2", "sha256:runner-old"},
		}

		res := Run(context.Background(), Options{
			Runner:                h.runner(),
			Control:               fc.client(),
			VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
			Components:            []Component{ComponentRunner, ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			DefaultRunnerImage:    testRunnerRepo + ":v1.2.3",
			Version:               "v1.2.4",
			DrainTimeout:          100 * time.Millisecond,
			HealthTimeout:         100 * time.Millisecond,
			PollInterval:          5 * time.Millisecond,
		})
		if res.ExitCode != ExitOK {
			t.Fatalf("ExitCode = %d, want %d", res.ExitCode, ExitOK)
		}
		want := []string{testOrchRepo + ":v1.2.2"}
		if !slices.Equal(res.PrunedImages, want) {
			t.Errorf("PrunedImages = %v, want %v", res.PrunedImages, want)
		}
		if len(res.Warnings) == 0 {
			t.Errorf("expected warning when pulledIDs[runner] is unavailable")
		}
	})

	t.Run("rmi failure appends warning and keeps ExitOK", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
		h := newPruneHarness()
		h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
		h.psContainers = []string{testOrchCID}
		h.containers[testOrchCID] = containerInspectObj(testOrchCID, DefaultOrchestratorContainer, "sha256:orch-new", testOrchRepo+":v1.2.4", h.orchCmd, nil, "bind")
		failRef := testOrchRepo + ":v1.2.1"
		okRef := testOrchRepo + ":v1.2.2"
		h.rmiErrRefs[failRef] = errors.New("image is referenced")
		h.taggedImages = []taggedImageEntry{
			{testOrchRepo, "v1.2.4", "sha256:orch-new"},
			{testOrchRepo, "v1.2.1", "sha256:orch-v121"},
			{testOrchRepo, "v1.2.2", "sha256:orch-v122"},
		}

		res := Run(context.Background(), Options{
			Runner:                h.runner(),
			Control:               fc.client(),
			VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
			Components:            []Component{ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			Version:               "v1.2.4",
			DrainTimeout:          100 * time.Millisecond,
			HealthTimeout:         100 * time.Millisecond,
			PollInterval:          5 * time.Millisecond,
		})
		if res.ExitCode != ExitOK {
			t.Fatalf("ExitCode = %d, want %d", res.ExitCode, ExitOK)
		}
		if !slices.Equal(res.PrunedImages, []string{okRef}) {
			t.Errorf("PrunedImages = %v, want [%s]", res.PrunedImages, okRef)
		}
		if len(res.Warnings) == 0 {
			t.Errorf("expected warning on docker rmi failure")
		}
	})

	t.Run("upgrade rollback skips pruning entirely", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC().Add(time.Minute)})
		fc.healthErr = true
		h := newPruneHarness()
		h.imageIDs[testOrchRepo+":v1.2.4"] = "sha256:orch-new"
		h.taggedImages = []taggedImageEntry{
			{testOrchRepo, "v1.2.4", "sha256:orch-new"},
			{testOrchRepo, "v1.2.2", "sha256:orch-old"},
		}

		res := Run(context.Background(), Options{
			Runner:                h.runner(),
			Control:               fc.client(),
			VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
			Components:            []Component{ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			Version:               "v1.2.4",
			DrainTimeout:          50 * time.Millisecond,
			HealthTimeout:         30 * time.Millisecond,
			PollInterval:          5 * time.Millisecond,
		})
		if res.ExitCode != ExitFailed {
			t.Fatalf("ExitCode = %d, want %d", res.ExitCode, ExitFailed)
		}
		if !res.RolledBack {
			t.Errorf("expected RolledBack=true")
		}
		if len(h.rmis) != 0 || len(res.PrunedImages) != 0 {
			t.Errorf("expected zero pruning on rollback, got rmis=%v pruned=%v", h.rmis, res.PrunedImages)
		}
	})
}
