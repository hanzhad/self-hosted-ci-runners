package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
)

type mockCall struct {
	name string
	args []string
}

type mockRunner struct {
	mu    sync.Mutex
	calls []mockCall
	fn    func(ctx context.Context, name string, args ...string) ([]byte, []byte, error)
}

func (m *mockRunner) Run(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	m.mu.Lock()
	m.calls = append(m.calls, mockCall{name: name, args: slices.Clone(args)})
	m.mu.Unlock()
	return m.fn(ctx, name, args...)
}

func (m *mockRunner) hasCallPrefix(prefix string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.calls {
		line := strings.TrimSpace(c.name + " " + strings.Join(c.args, " "))
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func orchInspectJSON(imageID, mountType string) string {
	return fmt.Sprintf(`[{
		"Id": "cid-orch",
		"Name": "/ci-runners",
		"Image": %q,
		"Config": {
			"Image": "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.2.3",
			"Cmd": ["--control-addr", "0.0.0.0:47291"],
			"Entrypoint": ["/usr/local/bin/ci-runners"],
			"User": "65532:65532",
			"Env": [],
			"Labels": {"com.docker.compose.project": "ci"}
		},
		"HostConfig": {"RestartPolicy": {"Name": "unless-stopped"}},
		"Mounts": [
			{"Type": %q, "Source": "/run/ci-runners", "Destination": "/run/ci-runners", "RW": true}
		],
		"NetworkSettings": {
			"Networks": {
				"ci_ctrl": {"IPAddress": "172.28.0.10", "IPAMConfig": {"IPv4Address": "172.28.0.10"}}
			}
		},
		"State": {"Running": true, "Restarting": false}
	}]`, imageID, mountType)
}

func egressInspectJSON(imageID string) string {
	return fmt.Sprintf(`[{
		"Id": "cid-egress",
		"Name": "/ci-egress",
		"Image": %q,
		"Config": {
			"Image": "ghcr.io/hanzhad/self-hosted-ci-runners/egress:v1.2.3",
			"Cmd": [],
			"Entrypoint": ["/usr/local/bin/ci-egress"],
			"User": "65532:65532",
			"Env": [],
			"Labels": {"com.docker.compose.project": "ci"}
		},
		"HostConfig": {"RestartPolicy": {"Name": "unless-stopped"}},
		"Mounts": [],
		"NetworkSettings": {
			"Networks": {
				"ciegress0": {"IPAddress": "172.29.0.2", "IPAMConfig": {}}
			}
		},
		"State": {"Running": true, "Restarting": false}
	}]`, imageID)
}

type fakeControl struct {
	mu           sync.Mutex
	srv          *httptest.Server
	paused       bool
	pausedAt     time.Time
	omitPausedAt bool
	statusSnap   daemon.StatusSnapshot
	pauseCalls   int
	resumeCalls  int
	healthErr    bool
}

func newFakeControl(t *testing.T, initial daemon.StatusSnapshot) *fakeControl {
	t.Helper()
	fc := &fakeControl{statusSnap: initial, paused: initial.Paused}
	fc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			if fc.healthErr {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"ok":false}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/status":
			snap := fc.statusSnap
			snap.Paused = fc.paused
			_ = json.NewEncoder(w).Encode(snap)
		case "/pause":
			fc.pauseCalls++
			fc.paused = true
			fc.pausedAt = time.Now().UTC()
			resp := map[string]any{"paused": true}
			if !fc.omitPausedAt {
				resp["paused_at"] = fc.pausedAt.Format(time.RFC3339Nano)
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/resume":
			fc.resumeCalls++
			fc.paused = false
			_, _ = w.Write([]byte(`{"paused":false}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fc.srv.Close)
	return fc
}

func (fc *fakeControl) client() *ControlClient {
	return NewControlClient(fc.srv.URL, "127.0.0.1:47291", "tok", fc.srv.Client())
}

func TestPullFailureAbortsWithoutPause(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC()})
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 1 && args[0] == "inspect" && args[1] == "ci-runners" {
			return []byte(orchInspectJSON("sha256:old-orch", "bind")), nil, nil
		}
		if len(args) >= 1 && args[0] == "pull" {
			return nil, []byte("registry unavailable"), errors.New("exit 1")
		}
		return nil, nil, nil
	}}

	res := Run(context.Background(), Options{
		Runner:                runner,
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               "v1.2.4",
	})
	if res.ExitCode != ExitFailed {
		t.Errorf("ExitCode = %d, want %d", res.ExitCode, ExitFailed)
	}
	if fc.pauseCalls != 0 {
		t.Errorf("pauseCalls = %d, want 0 on pull failure", fc.pauseCalls)
	}
}

func TestRunnerOnlyUpdateRequiresNoPauseOrRestart(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC()})
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 1 && args[0] == "pull" {
			return []byte("pulled"), nil, nil
		}
		return nil, nil, nil
	}}

	res := Run(context.Background(), Options{
		Runner:             runner,
		Control:            fc.client(),
		Components:         []Component{ComponentRunner},
		DefaultRunnerImage: "ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest",
		Version:            "v1.2.4",
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
	}
	if fc.pauseCalls != 0 || fc.resumeCalls != 0 {
		t.Errorf("runner-only update must not pause/resume: pause=%d resume=%d", fc.pauseCalls, fc.resumeCalls)
	}
	if runner.hasCallPrefix("docker stop") || runner.hasCallPrefix("docker rename") {
		t.Errorf("runner-only update must not stop or rename containers")
	}
}

func TestPreflightRejectsTmpfsAndSecurityErrors(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC()})
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
			return []byte(orchInspectJSON("sha256:old-orch", "tmpfs")), nil, nil
		}
		return nil, nil, nil
	}}

	res := Run(context.Background(), Options{
		Runner:                runner,
		Control:               fc.client(),
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               "v1.2.4",
		AllowPATWipe:          false,
	})
	if res.ExitCode != ExitFailed {
		t.Errorf("expected ExitFailed for tmpfs without AllowPATWipe, got %d", res.ExitCode)
	}
	if fc.pauseCalls != 0 {
		t.Errorf("pauseCalls = %d, want 0", fc.pauseCalls)
	}

	// Bind mount with ErrBadOwnership fails closed even when AllowPATWipe=true.
	runnerBind := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
			return []byte(orchInspectJSON("sha256:old-orch", "bind")), nil, nil
		}
		return nil, nil, nil
	}}
	res2 := Run(context.Background(), Options{
		Runner:                runnerBind,
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return auth.ErrBadOwnership },
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               "v1.2.4",
		AllowPATWipe:          true,
	})
	if res2.ExitCode != ExitFailed {
		t.Errorf("expected ExitFailed on ErrBadOwnership even with AllowPATWipe=true, got %d", res2.ExitCode)
	}
}

func TestDrainTimeoutResumesOnlyIfNotPreviouslyPaused(t *testing.T) {
	for _, wasPaused := range []bool{false, true} {
		t.Run(fmt.Sprintf("wasPaused=%v", wasPaused), func(t *testing.T) {
			fc := newFakeControl(t, daemon.StatusSnapshot{
				TS:     time.Now().UTC(),
				Paused: wasPaused,
				Pods:   []daemon.PodStatus{{Name: "busy-pod"}},
			})
			runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return []byte(orchInspectJSON("sha256:old-orch", "bind")), nil, nil
				}
				if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
					return []byte("sha256:new-orch\n"), nil, nil
				}
				return nil, nil, nil
			}}

			res := Run(context.Background(), Options{
				Runner:                runner,
				Control:               fc.client(),
				VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
				Components:            []Component{ComponentOrchestrator},
				OrchestratorContainer: DefaultOrchestratorContainer,
				Version:               "v1.2.4",
				DrainTimeout:          30 * time.Millisecond,
				PollInterval:          5 * time.Millisecond,
			})
			if res.ExitCode != ExitFailed {
				t.Errorf("ExitCode = %d, want %d", res.ExitCode, ExitFailed)
			}
			wantResume := 1
			if wasPaused {
				wantResume = 0
			}
			if fc.resumeCalls != wantResume {
				t.Errorf("resumeCalls = %d, want %d (wasPaused=%v)", fc.resumeCalls, wantResume, wasPaused)
			}
		})
	}
}

func TestEgressAbsentSkippedUnlessExplicit(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS:     time.Now().UTC().Add(time.Minute),
		Paused: false,
	})
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
			return nil, []byte("No such object: ci-egress"), errors.New("exit 1")
		}
		return nil, nil, nil
	}}

	res := Run(context.Background(), Options{
		Runner:          runner,
		Control:         fc.client(),
		Components:      []Component{ComponentEgress},
		ExplicitEgress:  false,
		EgressContainer: DefaultEgressContainer,
		Version:         "v1.2.4",
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("expected ExitOK when egress absent and not explicit, got %d (err=%v)", res.ExitCode, res.Err)
	}
	if !slices.Contains(res.SkippedComponents, ComponentEgress) {
		t.Errorf("expected egress in SkippedComponents, got %v", res.SkippedComponents)
	}

	resExplicit := Run(context.Background(), Options{
		Runner:          runner,
		Control:         fc.client(),
		Components:      []Component{ComponentEgress},
		ExplicitEgress:  true,
		EgressContainer: DefaultEgressContainer,
		Version:         "v1.2.4",
	})
	if resExplicit.ExitCode != ExitFailed {
		t.Errorf("expected ExitFailed when --only egress explicit and absent, got %d", resExplicit.ExitCode)
	}
}

func TestEgressHealthFailureRollbackAndExitCodes(t *testing.T) {
	for _, rollbackFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollbackFails=%v", rollbackFails), func(t *testing.T) {
			fc := newFakeControl(t, daemon.StatusSnapshot{
				TS: time.Now().UTC().Add(time.Minute),
			})
			runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
					return []byte(egressInspectJSON("sha256:old-egress")), nil, nil
				}
				if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
					return []byte("sha256:new-egress\n"), nil, nil
				}
				if rollbackFails && len(args) >= 2 && args[0] == "start" && args[1] == "ci-egress" {
					return nil, []byte("cannot start backup"), errors.New("exit 1")
				}
				return nil, nil, nil
			}}

			dialFail := func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("connection refused")
			}

			res := Run(context.Background(), Options{
				Runner:          runner,
				Control:         fc.client(),
				DialEgress:      dialFail,
				Components:      []Component{ComponentEgress},
				ExplicitEgress:  true,
				EgressContainer: DefaultEgressContainer,
				Version:         "v1.2.4",
				HealthTimeout:   25 * time.Millisecond,
				PollInterval:    5 * time.Millisecond,
			})
			if !runner.hasCallPrefix("docker rename ci-egress") {
				t.Errorf("expected rename-before-replace on ci-egress")
			}
			wantExit := ExitFailed
			if rollbackFails {
				wantExit = ExitPartialRollbackFailed
			}
			if res.ExitCode != wantExit {
				t.Errorf("ExitCode = %d, want %d (rollbackFails=%v)", res.ExitCode, wantExit, rollbackFails)
			}
			if !res.RolledBack && !rollbackFails {
				t.Errorf("expected RolledBack=true on clean rollback")
			}
			if res.RollbackFailed != rollbackFails {
				t.Errorf("RollbackFailed = %v, want %v", res.RollbackFailed, rollbackFails)
			}
		})
	}
}

func TestOrchestratorVerifiesPulledImageIDAndRollsBack(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC().Add(time.Minute),
	})
	fc.healthErr = true

	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
			// Return mismatched image ID on post-replace health check to verify .Image == pulledImageID check.
			return []byte(orchInspectJSON("sha256:old-orch", "bind")), nil, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("sha256:new-orch\n"), nil, nil
		}
		return nil, nil, nil
	}}

	res := Run(context.Background(), Options{
		Runner:                runner,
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
		t.Errorf("ExitCode = %d, want %d", res.ExitCode, ExitFailed)
	}
	if !res.RolledBack {
		t.Errorf("expected RolledBack=true on orchestrator health failure")
	}
	if !runner.hasCallPrefix("docker rename ci-runners") {
		t.Errorf("expected rename-before-replace on ci-runners")
	}
}

func TestLegacyDaemonWithoutPausedAtCompletesDrain(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC(),
	})
	fc.omitPausedAt = true

	go func() {
		time.Sleep(10 * time.Millisecond)
		fc.mu.Lock()
		fc.statusSnap.TS = time.Now().UTC().Add(2 * time.Second)
		fc.mu.Unlock()
	}()

	replaced := false
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[0] == "run" {
			replaced = true
			return []byte("cid-new\n"), nil, nil
		}
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
			img := "sha256:old-orch"
			if replaced {
				img = "sha256:new-orch"
			}
			return []byte(orchInspectJSON(img, "bind")), nil, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("sha256:new-orch\n"), nil, nil
		}
		return nil, nil, nil
	}}

	res := Run(context.Background(), Options{
		Runner:                runner,
		Control:               fc.client(),
		VerifyTmpfs:           func(string, uint32, uint32) error { return nil },
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               "v1.2.4",
		DrainTimeout:          200 * time.Millisecond,
		HealthTimeout:         100 * time.Millisecond,
		PollInterval:          5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("expected ExitOK for legacy daemon fallback, got %d (err=%v)", res.ExitCode, res.Err)
	}
	if fc.resumeCalls != 1 {
		t.Errorf("expected POST /resume once after upgrade when !wasPaused, got %d", fc.resumeCalls)
	}
}

func (m *mockRunner) hasRollbackStart(container string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	restored := false
	for _, c := range m.calls {
		if c.name != "docker" {
			continue
		}
		if len(c.args) >= 3 && c.args[0] == "rename" && c.args[2] == container {
			restored = true
			continue
		}
		if restored && len(c.args) >= 2 && c.args[0] == "start" && c.args[1] == container {
			return true
		}
	}
	return false
}

func egressInspectWithNetworksJSON(imageID string, running bool, networks map[string]string) string {
	type netEntry struct {
		IPAddress string `json:"IPAddress"`
	}
	nets := make(map[string]netEntry, len(networks))
	for name, ip := range networks {
		nets[name] = netEntry{IPAddress: ip}
	}
	raw, _ := json.Marshal([]map[string]any{{
		"Id":    "cid-egress",
		"Name":  "/ci-egress",
		"Image": imageID,
		"Config": map[string]any{
			"Image":      "ghcr.io/hanzhad/self-hosted-ci-runners/egress:v1.2.3",
			"Cmd":        []string{},
			"Entrypoint": []string{"/usr/local/bin/ci-egress"},
			"User":       "65532:65532",
			"Env":        []string{},
			"Labels":     map[string]string{"com.docker.compose.project": "ci"},
		},
		"HostConfig": map[string]any{
			"RestartPolicy": map[string]string{"Name": "unless-stopped"},
		},
		"Mounts": []any{},
		"NetworkSettings": map[string]any{
			"Networks": nets,
		},
		"State": map[string]bool{
			"Running":    running,
			"Restarting": false,
		},
	}})
	return string(raw)
}

func TestEgressHealthHostModeDialsControlNetworkIP(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC().Add(time.Minute),
	})
	nets := map[string]string{
		"ciegress0":       "172.29.0.2",
		"ci-runners-ctrl": "172.28.0.5",
	}
	replaced := false
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 1 && (args[0] == "create" || args[0] == "run") {
			replaced = true
			return []byte("cid-new\n"), nil, nil
		}
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
			img := "sha256:old-egress"
			if replaced {
				img = "sha256:new-egress"
			}
			return []byte(egressInspectWithNetworksJSON(img, true, nets)), nil, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("sha256:new-egress\n"), nil, nil
		}
		return nil, nil, nil
	}}

	var mu sync.Mutex
	var dialed []string
	dialOK := func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, address)
		mu.Unlock()
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	res := Run(context.Background(), Options{
		Runner:          runner,
		Control:         fc.client(),
		DialEgress:      dialOK,
		Components:      []Component{ComponentEgress},
		ExplicitEgress:  true,
		InContainer:     false,
		EgressContainer: DefaultEgressContainer,
		Version:         "v1.2.4",
		HealthTimeout:   25 * time.Millisecond,
		PollInterval:    5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v, rolledBack=%v)", res.ExitCode, ExitOK, res.Err, res.RolledBack)
	}
	if res.RolledBack {
		t.Errorf("expected RolledBack=false")
	}
	for _, addr := range dialed {
		if strings.HasPrefix(addr, "ci-egress:") {
			t.Errorf("host mode must never dial service name %q", addr)
		}
	}
	if !slices.Contains(dialed, "172.28.0.5:3128") {
		t.Errorf("dialed = %v, want 172.28.0.5:3128", dialed)
	}
	if !slices.Contains(dialed, "172.28.0.5:5000") {
		t.Errorf("dialed = %v, want 172.28.0.5:5000", dialed)
	}
}

func TestEgressHealthContainerModeDialsServiceName(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC().Add(time.Minute),
	})
	nets := map[string]string{
		"ciegress0":       "172.29.0.2",
		"ci-runners-ctrl": "172.28.0.5",
	}
	replaced := false
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 1 && (args[0] == "create" || args[0] == "run") {
			replaced = true
			return []byte("cid-new\n"), nil, nil
		}
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
			img := "sha256:old-egress"
			if replaced {
				img = "sha256:new-egress"
			}
			return []byte(egressInspectWithNetworksJSON(img, true, nets)), nil, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("sha256:new-egress\n"), nil, nil
		}
		return nil, nil, nil
	}}

	var mu sync.Mutex
	var dialed []string
	dialOK := func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, address)
		mu.Unlock()
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	res := Run(context.Background(), Options{
		Runner:          runner,
		Control:         fc.client(),
		DialEgress:      dialOK,
		Components:      []Component{ComponentEgress},
		ExplicitEgress:  true,
		InContainer:     true,
		EgressContainer: DefaultEgressContainer,
		Version:         "v1.2.4",
		HealthTimeout:   25 * time.Millisecond,
		PollInterval:    5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v, rolledBack=%v)", res.ExitCode, ExitOK, res.Err, res.RolledBack)
	}
	if !slices.Contains(dialed, "ci-egress:3128") {
		t.Errorf("dialed = %v, want ci-egress:3128", dialed)
	}
	if !slices.Contains(dialed, "ci-egress:5000") {
		t.Errorf("dialed = %v, want ci-egress:5000", dialed)
	}
}

func TestEgressHealthHostModeNoIPRollsBack(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC().Add(time.Minute),
	})
	nets := map[string]string{
		"ciegress0": "",
	}
	replaced := false
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 1 && (args[0] == "create" || args[0] == "run") {
			replaced = true
			return []byte("cid-new\n"), nil, nil
		}
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
			img := "sha256:old-egress"
			if replaced {
				img = "sha256:new-egress"
			}
			return []byte(egressInspectWithNetworksJSON(img, true, nets)), nil, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("sha256:new-egress\n"), nil, nil
		}
		return nil, nil, nil
	}}

	var mu sync.Mutex
	var dialed []string
	dialOK := func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, address)
		mu.Unlock()
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	res := Run(context.Background(), Options{
		Runner:          runner,
		Control:         fc.client(),
		DialEgress:      dialOK,
		Components:      []Component{ComponentEgress},
		ExplicitEgress:  true,
		InContainer:     false,
		EgressContainer: DefaultEgressContainer,
		Version:         "v1.2.4",
		HealthTimeout:   25 * time.Millisecond,
		PollInterval:    5 * time.Millisecond,
	})
	if res.ExitCode != ExitFailed {
		t.Errorf("ExitCode = %d, want %d", res.ExitCode, ExitFailed)
	}
	if !res.RolledBack {
		t.Errorf("expected RolledBack=true when egress has no IP")
	}
	for _, addr := range dialed {
		if strings.HasPrefix(addr, "ci-egress:") {
			t.Errorf("host mode with no IP must not dial %q", addr)
		}
	}
	if !runner.hasRollbackStart("ci-egress") {
		t.Errorf("expected rollback docker start ci-egress")
	}
}

func TestEgressHealthPortDownRollsBack(t *testing.T) {
	for _, downPort := range []string{"3128", "5000"} {
		t.Run("port_"+downPort+"_down", func(t *testing.T) {
			fc := newFakeControl(t, daemon.StatusSnapshot{
				TS: time.Now().UTC().Add(time.Minute),
			})
			nets := map[string]string{
				"ciegress0":       "172.29.0.2",
				"ci-runners-ctrl": "172.28.0.5",
			}
			replaced := false
			runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 1 && (args[0] == "create" || args[0] == "run") {
					replaced = true
					return []byte("cid-new\n"), nil, nil
				}
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
					img := "sha256:old-egress"
					if replaced {
						img = "sha256:new-egress"
					}
					return []byte(egressInspectWithNetworksJSON(img, true, nets)), nil, nil
				}
				if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
					return []byte("sha256:new-egress\n"), nil, nil
				}
				return nil, nil, nil
			}}

			dial := func(ctx context.Context, network, address string) (net.Conn, error) {
				if strings.HasSuffix(address, ":"+downPort) {
					return nil, errors.New("connection refused")
				}
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			}

			res := Run(context.Background(), Options{
				Runner:          runner,
				Control:         fc.client(),
				DialEgress:      dial,
				Components:      []Component{ComponentEgress},
				ExplicitEgress:  true,
				InContainer:     false,
				EgressContainer: DefaultEgressContainer,
				Version:         "v1.2.4",
				HealthTimeout:   25 * time.Millisecond,
				PollInterval:    5 * time.Millisecond,
			})
			if res.ExitCode != ExitFailed {
				t.Errorf("ExitCode = %d, want %d", res.ExitCode, ExitFailed)
			}
			if !res.RolledBack {
				t.Errorf("expected RolledBack=true when port %s is down", downPort)
			}
			if !runner.hasRollbackStart("ci-egress") {
				t.Errorf("expected rollback docker start ci-egress")
			}
		})
	}
}

func TestEgressHealthImageMismatchRollsBack(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC().Add(time.Minute),
	})
	nets := map[string]string{
		"ciegress0":       "172.29.0.2",
		"ci-runners-ctrl": "172.28.0.5",
	}
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
			return []byte(egressInspectWithNetworksJSON("sha256:old-egress", true, nets)), nil, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("sha256:new-egress\n"), nil, nil
		}
		return nil, nil, nil
	}}

	dialOK := func(ctx context.Context, network, address string) (net.Conn, error) {
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	res := Run(context.Background(), Options{
		Runner:          runner,
		Control:         fc.client(),
		DialEgress:      dialOK,
		Components:      []Component{ComponentEgress},
		ExplicitEgress:  true,
		InContainer:     false,
		EgressContainer: DefaultEgressContainer,
		Version:         "v1.2.4",
		HealthTimeout:   25 * time.Millisecond,
		PollInterval:    5 * time.Millisecond,
	})
	if res.ExitCode != ExitFailed {
		t.Errorf("ExitCode = %d, want %d", res.ExitCode, ExitFailed)
	}
	if !res.RolledBack {
		t.Errorf("expected RolledBack=true when egress image ID does not match pulled ID")
	}
	if !runner.hasRollbackStart("ci-egress") {
		t.Errorf("expected rollback docker start ci-egress")
	}
}

func TestEgressHealthAttemptCtxHasDeadline(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC().Add(time.Minute),
	})
	nets := map[string]string{
		"ciegress0":       "172.29.0.2",
		"ci-runners-ctrl": "172.28.0.5",
	}
	replaced := false
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 1 && (args[0] == "create" || args[0] == "run") {
			replaced = true
			return []byte("cid-new\n"), nil, nil
		}
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-egress" {
			img := "sha256:old-egress"
			if replaced {
				img = "sha256:new-egress"
			}
			return []byte(egressInspectWithNetworksJSON(img, true, nets)), nil, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			return []byte("sha256:new-egress\n"), nil, nil
		}
		return nil, nil, nil
	}}

	healthTimeout := 100 * time.Millisecond
	var mu sync.Mutex
	var sawDial bool
	var hasDeadline bool
	var remaining time.Duration
	dialOK := func(ctx context.Context, network, address string) (net.Conn, error) {
		dl, ok := ctx.Deadline()
		mu.Lock()
		if !sawDial {
			sawDial = true
			hasDeadline = ok
			if ok {
				remaining = time.Until(dl)
			}
		}
		mu.Unlock()
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	res := Run(context.Background(), Options{
		Runner:          runner,
		Control:         fc.client(),
		DialEgress:      dialOK,
		Components:      []Component{ComponentEgress},
		ExplicitEgress:  true,
		InContainer:     false,
		EgressContainer: DefaultEgressContainer,
		Version:         "v1.2.4",
		HealthTimeout:   healthTimeout,
		PollInterval:    5 * time.Millisecond,
	})
	if res.ExitCode != ExitOK {
		t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
	}
	if !sawDial {
		t.Fatal("expected DialEgress to be called")
	}
	if !hasDeadline {
		t.Fatalf("expected DialEgress ctx to have a deadline")
	}
	if remaining > healthTimeout {
		t.Errorf("DialEgress ctx deadline remaining %v exceeds HealthTimeout %v", remaining, healthTimeout)
	}
}

func TestRunSkipRuntimeTmpfsStatStillEnforcesBindMount(t *testing.T) {
	overlayErr := func(called *bool) VerifyTmpfsFunc {
		return func(path string, uid, gid uint32) error {
			*called = true
			return fmt.Errorf("%w: unexpected filesystem magic 0x794c7630 on %s", auth.ErrNotTmpfs, path)
		}
	}

	t.Run("bind mount skips local VerifyTmpfs and succeeds", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{
			TS: time.Now().UTC().Add(2 * time.Second),
		})
		replaced := false
		runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "run" {
				replaced = true
				return []byte("cid-new\n"), nil, nil
			}
			if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
				img := "sha256:old-orch"
				if replaced {
					img = "sha256:new-orch"
				}
				return []byte(orchInspectJSON(img, "bind")), nil, nil
			}
			if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
				return []byte("sha256:new-orch\n"), nil, nil
			}
			return nil, nil, nil
		}}

		verifyCalled := false
		res := Run(context.Background(), Options{
			Runner:                runner,
			Control:               fc.client(),
			VerifyTmpfs:           overlayErr(&verifyCalled),
			InContainer:           true,
			SkipRuntimeTmpfsStat:  true,
			Components:            []Component{ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			Version:               "v1.2.4",
			DrainTimeout:          200 * time.Millisecond,
			HealthTimeout:         100 * time.Millisecond,
			PollInterval:          5 * time.Millisecond,
		})
		if verifyCalled {
			t.Fatal("VerifyTmpfs must not be called when SkipRuntimeTmpfsStat=true on a bind mount")
		}
		if res.ExitCode != ExitOK {
			t.Fatalf("ExitCode = %d, want %d (err=%v)", res.ExitCode, ExitOK, res.Err)
		}
	})

	t.Run("anonymous tmpfs without AllowPATWipe fails", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC()})
		runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
				return []byte(orchInspectJSON("sha256:old-orch", "tmpfs")), nil, nil
			}
			return nil, nil, nil
		}}

		verifyCalled := false
		res := Run(context.Background(), Options{
			Runner:                runner,
			Control:               fc.client(),
			VerifyTmpfs:           overlayErr(&verifyCalled),
			InContainer:           true,
			SkipRuntimeTmpfsStat:  true,
			AllowPATWipe:          false,
			Components:            []Component{ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			Version:               "v1.2.4",
		})
		if res.ExitCode != ExitFailed {
			t.Fatalf("ExitCode = %d, want %d for anonymous tmpfs without AllowPATWipe", res.ExitCode, ExitFailed)
		}
		if verifyCalled {
			t.Error("VerifyTmpfs must not be called for anonymous tmpfs")
		}
		if fc.pauseCalls != 0 {
			t.Errorf("pauseCalls = %d, want 0", fc.pauseCalls)
		}
	})

	t.Run("missing /run/ci-runners mount fails", func(t *testing.T) {
		fc := newFakeControl(t, daemon.StatusSnapshot{TS: time.Now().UTC()})
		noMountJSON := strings.Replace(
			orchInspectJSON("sha256:old-orch", "bind"),
			`{"Type": "bind", "Source": "/run/ci-runners", "Destination": "/run/ci-runners", "RW": true}`,
			"",
			1,
		)
		runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
				return []byte(noMountJSON), nil, nil
			}
			return nil, nil, nil
		}}

		verifyCalled := false
		res := Run(context.Background(), Options{
			Runner:                runner,
			Control:               fc.client(),
			VerifyTmpfs:           overlayErr(&verifyCalled),
			InContainer:           true,
			SkipRuntimeTmpfsStat:  true,
			AllowPATWipe:          false,
			Components:            []Component{ComponentOrchestrator},
			OrchestratorContainer: DefaultOrchestratorContainer,
			Version:               "v1.2.4",
		})
		if res.ExitCode != ExitFailed {
			t.Fatalf("ExitCode = %d, want %d for missing /run/ci-runners mount", res.ExitCode, ExitFailed)
		}
		if verifyCalled {
			t.Error("VerifyTmpfs must not be called when /run/ci-runners mount is missing")
		}
		if fc.pauseCalls != 0 {
			t.Errorf("pauseCalls = %d, want 0", fc.pauseCalls)
		}
	})
}

func TestRunDefaultDoesNotSkipRuntimeTmpfsStat(t *testing.T) {
	fc := newFakeControl(t, daemon.StatusSnapshot{
		TS: time.Now().UTC().Add(2 * time.Second),
	})
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
			return []byte(orchInspectJSON("sha256:old-orch", "bind")), nil, nil
		}
		return nil, nil, nil
	}}

	verifyCalled := false
	res := Run(context.Background(), Options{
		Runner:  runner,
		Control: fc.client(),
		VerifyTmpfs: func(path string, uid, gid uint32) error {
			verifyCalled = true
			return fmt.Errorf("%w: unexpected filesystem magic 0x794c7630 on %s", auth.ErrNotTmpfs, path)
		},
		InContainer:           true,
		Components:            []Component{ComponentOrchestrator},
		OrchestratorContainer: DefaultOrchestratorContainer,
		Version:               "v1.2.4",
	})
	if !verifyCalled {
		t.Fatal("VerifyTmpfs must be called when SkipRuntimeTmpfsStat is false (default)")
	}
	if res.ExitCode != ExitFailed {
		t.Fatalf("ExitCode = %d, want %d when VerifyTmpfs fails", res.ExitCode, ExitFailed)
	}
	if fc.pauseCalls != 0 {
		t.Errorf("pauseCalls = %d, want 0", fc.pauseCalls)
	}
}
