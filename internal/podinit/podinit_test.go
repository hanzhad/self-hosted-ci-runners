package podinit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRenderDockerDaemonJSONHasHyphenatedProxiesAndMirror(t *testing.T) {
	cfg := PodConfig{
		EphemeralDir:   "/mnt/ephemeral",
		EgressProxy:    "http://10.249.0.2:3128",
		RegistryMirror: "http://10.249.0.2:5000",
		NoProxy:        DefaultNoProxy,
	}
	raw, err := RenderDockerDaemonJSON(cfg)
	if err != nil {
		t.Fatalf("RenderDockerDaemonJSON failed: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if parsed["data-root"] != "/mnt/ephemeral/docker" {
		t.Fatalf("unexpected data-root: %v", parsed["data-root"])
	}
	if parsed["bip"] != "10.250.0.1/24" {
		t.Fatalf("unexpected bip: %v", parsed["bip"])
	}
	proxies, ok := parsed["proxies"].(map[string]any)
	if !ok {
		t.Fatalf("missing proxies map: %v", parsed)
	}
	if proxies["http-proxy"] != cfg.EgressProxy || proxies["https-proxy"] != cfg.EgressProxy {
		t.Fatalf("expected hyphenated proxy keys, got %v", proxies)
	}
	mirrors, ok := parsed["registry-mirrors"].([]any)
	if !ok || len(mirrors) != 1 || mirrors[0] != cfg.RegistryMirror {
		t.Fatalf("unexpected registry-mirrors: %v", parsed["registry-mirrors"])
	}
}

func TestRenderAptAndClientConfigs(t *testing.T) {
	cfg := ConfigFromEnv(func(k string) string {
		switch k {
		case "CI_EGRESS_PROXY":
			return "http://10.249.1.2:3128"
		case "EPHEMERAL_SIZE_GB":
			return "40"
		default:
			return ""
		}
	})
	if cfg.EphemeralSizeGB != 40 {
		t.Fatalf("expected EphemeralSizeGB=40, got %d", cfg.EphemeralSizeGB)
	}
	apt := RenderAptProxyConf(cfg.EgressProxy)
	if !strings.Contains(apt, `Acquire::https::Proxy "http://10.249.1.2:3128";`) {
		t.Fatalf("unexpected apt proxy conf: %q", apt)
	}
	clientRaw, err := RenderDockerClientConfigJSON(cfg)
	if err != nil {
		t.Fatalf("RenderDockerClientConfigJSON: %v", err)
	}
	if !strings.Contains(string(clientRaw), `"httpsProxy": "http://10.249.1.2:3128"`) {
		t.Fatalf("unexpected docker client config: %s", string(clientRaw))
	}
}

func TestSelectIPTablesBackendFallbackToLegacy(t *testing.T) {
	var calls []string
	mode := SelectIPTablesBackend(func(name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == "iptables-nft" {
			return errors.New("nf_tables unsupported")
		}
		return nil
	})
	if mode != "legacy" {
		t.Fatalf("expected legacy fallback, got %q", mode)
	}
	if len(calls) != 3 || !strings.Contains(calls[1], "iptables-legacy") {
		t.Fatalf("unexpected fallback commands: %v", calls)
	}
}

func TestLazyDockerProxyStartsOnceAndForwardsTraffic(t *testing.T) {
	tmp := t.TempDir()
	pubSock := filepath.Join(tmp, "docker.sock")
	intSock := filepath.Join(tmp, "internal", "docker.sock")

	var starts atomic.Int32
	var backendSrv *http.Server

	proxy := &LazyDockerProxy{
		PublicSock:   pubSock,
		InternalSock: intSock,
		PingTimeout:  5 * time.Second,
		StartDockerd: func(_ context.Context, sock string) (func(), error) {
			starts.Add(1)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return nil, err
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("OK"))
			})
			mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"Version":"test"}`))
			})
			srv := &http.Server{Handler: mux}
			backendSrv = srv
			go func() { _ = srv.Serve(ln) }()
			return func() {
				_ = srv.Close()
				_ = os.Remove(sock)
			}, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("LazyDockerProxy.Start: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// Must remain lazy until first client connects.
	if starts.Load() != 0 {
		t.Fatalf("dockerd must not start before first connection")
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(c, "unix", pubSock)
			},
		},
	}

	// Fire 5 concurrent requests; starter must run exactly once.
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get("http://docker/version")
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil || !strings.Contains(string(b), `"Version":"test"`) {
				errs <- errors.New("unexpected response: " + string(b))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("proxy request failed: %v", err)
	}

	if starts.Load() != 1 {
		t.Fatalf("expected StartDockerd called exactly once, got %d", starts.Load())
	}
	if backendSrv == nil {
		t.Fatalf("expected backend server to be created")
	}
}

func TestLazyDockerProxyRetriesAfterFailedStart(t *testing.T) {
	tmp := t.TempDir()
	pubSock := filepath.Join(tmp, "docker.sock")
	intSock := filepath.Join(tmp, "internal", "docker.sock")

	var starts atomic.Int32
	var stops atomic.Int32

	proxy := &LazyDockerProxy{
		PublicSock:   pubSock,
		InternalSock: intSock,
		PingTimeout:  300 * time.Millisecond,
		StartDockerd: func(_ context.Context, sock string) (func(), error) {
			attempt := starts.Add(1)
			if attempt == 1 {
				// Simulate slow/unresponsive dockerd: never serves /_ping.
				return func() { stops.Add(1) }, nil
			}
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return nil, err
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("OK"))
			})
			mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"Version":"retry-ok"}`))
			})
			srv := &http.Server{Handler: mux}
			go func() { _ = srv.Serve(ln) }()
			return func() {
				stops.Add(1)
				_ = srv.Close()
				_ = os.Remove(sock)
			}, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("LazyDockerProxy.Start: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(c, "unix", pubSock)
			},
		},
	}

	// First request fails /_ping; proxy must clean up attempt 1 and NOT cache failure.
	if resp, err := client.Get("http://docker/version"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected first request to fail when attempt 1 never serves /_ping")
	}
	if stops.Load() != 1 {
		t.Fatalf("expected failed attempt 1 stopFn to be called, got stops=%d", stops.Load())
	}

	// Second request retries and succeeds.
	resp, err := client.Get("http://docker/version")
	if err != nil {
		t.Fatalf("expected second request to succeed after retry: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || !strings.Contains(string(body), `"Version":"retry-ok"`) {
		t.Fatalf("unexpected retry response: %q err=%v", string(body), err)
	}
	if starts.Load() != 2 {
		t.Fatalf("expected exactly 2 start attempts, got %d", starts.Load())
	}
}

func TestConfigFromEnvRuntimeProfile(t *testing.T) {
	cases := []struct {
		name string
		val  string
		want string
	}{
		{name: "unset defaults to kata-dragonball", val: "", want: "kata-dragonball"},
		{name: "whitespace defaults to kata-dragonball", val: "   ", want: "kata-dragonball"},
		{name: "kata-dragonball", val: "kata-dragonball", want: "kata-dragonball"},
		{name: "kata-vz", val: "kata-vz", want: "kata-vz"},
		{name: "sysbox trimmed", val: " sysbox ", want: "sysbox"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ConfigFromEnv(func(k string) string {
				if k == "CI_RUNTIME_PROFILE" {
					return tc.val
				}
				return ""
			})
			if cfg.RuntimeProfile != tc.want {
				t.Fatalf("RuntimeProfile = %q, want %q", cfg.RuntimeProfile, tc.want)
			}
		})
	}
}

func TestEnsureEphemeralDir(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "nested", "ephemeral")
	cfg := PodConfig{EphemeralDir: target}

	if err := EnsureEphemeralDir(cfg); err != nil {
		t.Fatalf("EnsureEphemeralDir() error = %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("Stat(%q) error = %v", target, err)
	}
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", target)
	}

	// Idempotent when directory already exists.
	if err := EnsureEphemeralDir(cfg); err != nil {
		t.Fatalf("EnsureEphemeralDir() second call error = %v", err)
	}

	// Fails when parent path is a regular file.
	fileParent := filepath.Join(tmp, "file-parent")
	if err := os.WriteFile(fileParent, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureEphemeralDir(PodConfig{EphemeralDir: filepath.Join(fileParent, "ephemeral")}); err == nil {
		t.Fatalf("expected EnsureEphemeralDir() to fail when parent is a regular file")
	}
}

func TestRunRuntimeProfileValidationAndDispatch(t *testing.T) {
	origPrepare := PrepareRuntime
	t.Cleanup(func() { PrepareRuntime = origPrepare })

	for _, bad := range []string{"unknown", "runc", "kata-qemu"} {
		t.Run("rejects-"+bad, func(t *testing.T) {
			called := false
			PrepareRuntime = func(context.Context, PodConfig) error {
				called = true
				return nil
			}
			err := Run(context.Background(), PodConfig{
				JITConfig:      "jit-token",
				RuntimeProfile: bad,
			})
			if err == nil {
				t.Fatalf("Run() succeeded for unknown RuntimeProfile %q", bad)
			}
			if called {
				t.Fatalf("PrepareRuntime must not be called for unknown RuntimeProfile %q", bad)
			}
		})
	}

	sentinel := errors.New("stop-after-prepare")
	for _, profile := range []string{"", "kata-dragonball", "kata-vz", "sysbox"} {
		t.Run("dispatches-"+profile, func(t *testing.T) {
			var gotCfg PodConfig
			PrepareRuntime = func(_ context.Context, cfg PodConfig) error {
				gotCfg = cfg
				return sentinel
			}
			err := Run(context.Background(), PodConfig{
				JITConfig:      "jit-token",
				RuntimeProfile: profile,
			})
			if !errors.Is(err, sentinel) {
				t.Fatalf("Run() error = %v, want errors.Is(sentinel)", err)
			}
			if gotCfg.RuntimeProfile != profile {
				t.Fatalf("PrepareRuntime got RuntimeProfile = %q, want %q", gotCfg.RuntimeProfile, profile)
			}
		})
	}
}

func TestPrepareRuntimeBranching(t *testing.T) {
	if err := PrepareRuntime(context.Background(), PodConfig{RuntimeProfile: "runc"}); err == nil {
		t.Fatalf("PrepareRuntime() accepted unknown profile")
	}

	runBranch := func(t *testing.T, profile string, failStep string) ([]string, string, error) {
		t.Helper()
		var steps []string
		var gotEvacProfile string
		stepErr := errors.New("boom-" + failStep)

		err := prepareRuntimeWith(
			PodConfig{RuntimeProfile: profile, EphemeralDir: t.TempDir()},
			func() error {
				steps = append(steps, "PrepareKataFS")
				if failStep == "PrepareKataFS" {
					return stepErr
				}
				return nil
			},
			func(PodConfig) error {
				steps = append(steps, "SetupEphemeralExt4")
				if failStep == "SetupEphemeralExt4" {
					return stepErr
				}
				return nil
			},
			func(PodConfig) error {
				steps = append(steps, "EnsureEphemeralDir")
				if failStep == "EnsureEphemeralDir" {
					return stepErr
				}
				return nil
			},
			func(PodConfig) error {
				steps = append(steps, "SetupHostCache")
				if failStep == "SetupHostCache" {
					return stepErr
				}
				return nil
			},
			func(p string) error {
				steps = append(steps, "EvacuateCgroupsForProfile")
				gotEvacProfile = p
				if failStep == "EvacuateCgroupsForProfile" {
					return stepErr
				}
				return nil
			},
		)
		return steps, gotEvacProfile, err
	}

	for _, profile := range []string{"", "kata-dragonball", "kata-vz"} {
		t.Run("kata-profile-"+profile, func(t *testing.T) {
			steps, evacProfile, err := runBranch(t, profile, "")
			if err != nil {
				t.Fatalf("prepareRuntimeWith(%q) error = %v", profile, err)
			}
			wantSteps := []string{"PrepareKataFS", "SetupEphemeralExt4", "SetupHostCache", "EvacuateCgroupsForProfile"}
			if !slices.Equal(steps, wantSteps) {
				t.Fatalf("steps = %v, want %v", steps, wantSteps)
			}
			if profile == "" {
				if evacProfile != "" && evacProfile != "kata-dragonball" {
					t.Fatalf("evacProfile = %q, want empty or kata-dragonball", evacProfile)
				}
			} else if evacProfile != profile {
				t.Fatalf("evacProfile = %q, want %q", evacProfile, profile)
			}
		})
	}

	t.Run("sysbox-skips-katafs-and-ext4", func(t *testing.T) {
		steps, evacProfile, err := runBranch(t, "sysbox", "")
		if err != nil {
			t.Fatalf("prepareRuntimeWith(sysbox) error = %v", err)
		}
		wantSteps := []string{"EnsureEphemeralDir", "SetupHostCache", "EvacuateCgroupsForProfile"}
		if !slices.Equal(steps, wantSteps) {
			t.Fatalf("steps = %v, want %v", steps, wantSteps)
		}
		if evacProfile != "sysbox" {
			t.Fatalf("evacProfile = %q, want sysbox", evacProfile)
		}
	})

	t.Run("unknown-profile-fails-fast", func(t *testing.T) {
		steps, _, err := runBranch(t, "runc", "")
		if err == nil {
			t.Fatalf("expected error for unknown profile")
		}
		if len(steps) != 0 {
			t.Fatalf("expected zero steps on unknown profile, got %v", steps)
		}
	})

	t.Run("propagates-step-errors", func(t *testing.T) {
		steps, _, err := runBranch(t, "kata-vz", "SetupEphemeralExt4")
		if err == nil {
			t.Fatalf("expected SetupEphemeralExt4 error")
		}
		want := []string{"PrepareKataFS", "SetupEphemeralExt4"}
		if !slices.Equal(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}

		steps, _, err = runBranch(t, "sysbox", "EnsureEphemeralDir")
		if err == nil {
			t.Fatalf("expected EnsureEphemeralDir error")
		}
		wantSysbox := []string{"EnsureEphemeralDir"}
		if !slices.Equal(steps, wantSysbox) {
			t.Fatalf("sysbox steps = %v, want %v", steps, wantSysbox)
		}

		steps, _, err = runBranch(t, "sysbox", "SetupHostCache")
		if err == nil {
			t.Fatalf("expected SetupHostCache error")
		}
		wantHostCache := []string{"EnsureEphemeralDir", "SetupHostCache"}
		if !slices.Equal(steps, wantHostCache) {
			t.Fatalf("sysbox host-cache steps = %v, want %v", steps, wantHostCache)
		}
	})
}

func TestCIRunnerDockerfileParity(t *testing.T) {
	dockerfilePath := filepath.Join("..", "..", "images", "ci-runner", "Dockerfile")
	raw, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("read %s: %v", dockerfilePath, err)
	}

	// Strip comment lines and join backslash line continuations into logical instructions.
	var logicalLines []string
	var cur strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasSuffix(trimmed, "\\") {
			cur.WriteString(strings.TrimSuffix(trimmed, "\\"))
			cur.WriteByte(' ')
			continue
		}
		cur.WriteString(trimmed)
		logicalLines = append(logicalLines, cur.String())
		cur.Reset()
	}
	if cur.Len() > 0 {
		logicalLines = append(logicalLines, cur.String())
	}
	joined := strings.Join(logicalLines, "\n")

	t.Run("installs-openssh-client", func(t *testing.T) {
		aptWithSSH := regexp.MustCompile(`apt-get\s+install\b[^\n]*\bopenssh-client\b`)
		if !aptWithSSH.MatchString(joined) {
			t.Fatalf("images/ci-runner/Dockerfile must install openssh-client via apt-get")
		}
	})

	t.Run("installs-multiarch-gh-cli", func(t *testing.T) {
		ghVersionArg := regexp.MustCompile(`(?m)^\s*ARG\s+GH_VERSION=\S+`)
		if !ghVersionArg.MatchString(joined) {
			t.Fatalf("images/ci-runner/Dockerfile must define non-empty ARG GH_VERSION=")
		}

		var ghRunLine string
		for _, inst := range logicalLines {
			if strings.Contains(inst, "github.com/cli/cli/releases/download/") &&
				strings.Contains(inst, "gh_${GH_VERSION}_linux_") {
				ghRunLine = inst
				break
			}
		}
		if ghRunLine == "" {
			t.Fatalf("images/ci-runner/Dockerfile must download gh_${GH_VERSION}_linux_ from github.com/cli/cli/releases/download/")
		}
		if !regexp.MustCompile(`gh_\$\{GH_VERSION\}_linux_\$`).MatchString(ghRunLine) {
			t.Fatalf("gh CLI download must parameterize architecture instead of hardcoding a single arch: %s", ghRunLine)
		}
		if !strings.Contains(ghRunLine, "amd64") || !strings.Contains(ghRunLine, "arm64") {
			t.Fatalf("gh CLI download RUN instruction must support both amd64 and arm64: %s", ghRunLine)
		}
	})

	t.Run("grants-runner-ownership-of-writable-dirs", func(t *testing.T) {
		ownerPattern := `(?:runner:runner|1001:1001|"?\$\{?RUNNER_UID\}?:\$\{?RUNNER_GID\}?"?)`
		for _, dir := range []string{"/opt/hostedtoolcache", "/usr/local/bin"} {
			re := regexp.MustCompile(`chown\b[^\n;&|]*` + ownerPattern + `[^\n;&|]*\s+` + regexp.QuoteMeta(dir) + `(?:\s|$|;|&|\|)`)
			if !re.MatchString(joined) {
				t.Fatalf("images/ci-runner/Dockerfile must grant runner ownership of %s", dir)
			}
		}
	})

	t.Run("removes-seed-and-configures-host-cache-env", func(t *testing.T) {
		if _, statErr := os.Stat(filepath.Join("..", "..", "images", "ci-runner", "seed.sh")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("images/ci-runner/seed.sh must be removed, statErr=%v", statErr)
		}
		for _, forbidden := range []string{"seed-v2.sh", "seed.sh", "/mnt/seed", "/opt/ms-playwright", "PLAYWRIGHT_BROWSERS_PATH"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("images/ci-runner/Dockerfile must not reference %q", forbidden)
			}
		}
		if !regexp.MustCompile(`mkdir\s+-p\b[^\n]*\s/mnt/cache(?:\s|;|$)`).MatchString(joined) {
			t.Fatalf("images/ci-runner/Dockerfile must create /mnt/cache")
		}
		if !regexp.MustCompile(`mkdir\s+-p\b[^\n]*\s/opt/hostedtoolcache(?:\s|;|$)`).MatchString(joined) {
			t.Fatalf("images/ci-runner/Dockerfile must create /opt/hostedtoolcache")
		}
		for _, requiredEnv := range []string{
			"AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache",
			"XDG_CACHE_HOME=/home/runner/.cache",
		} {
			if !strings.Contains(joined, requiredEnv) {
				t.Fatalf("images/ci-runner/Dockerfile ENV must set %s", requiredEnv)
			}
		}
		for _, perLangVar := range []string{
			"NPM_CONFIG_CACHE",
			"PIP_CACHE_DIR",
			"CARGO_HOME",
			"GOMODCACHE",
			"GOCACHE",
			"COMPOSER_CACHE_DIR",
		} {
			if strings.Contains(joined, perLangVar) {
				t.Fatalf("images/ci-runner/Dockerfile must not hardcode per-language cache var %s", perLangVar)
			}
		}
	})
}

func TestConfigFromEnvEgressMode(t *testing.T) {
	cases := []struct {
		name string
		val  string
		want string
	}{
		{name: "unset defaults to allowlist", val: "", want: "allowlist"},
		{name: "whitespace defaults to allowlist", val: "   ", want: "allowlist"},
		{name: "explicit allowlist", val: "allowlist", want: "allowlist"},
		{name: "explicit direct trimmed", val: " direct ", want: "direct"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ConfigFromEnv(func(k string) string {
				if k == "EGRESS_MODE" {
					return tc.val
				}
				return ""
			})
			if cfg.EgressMode != tc.want {
				t.Fatalf("EgressMode = %q, want %q", cfg.EgressMode, tc.want)
			}
		})
	}
	t.Run("legacy egress env var ignored", func(t *testing.T) {
		cfg := ConfigFromEnv(func(k string) string {
			if k == "CI_"+"GATE_EGRESS_MODE" {
				return "direct"
			}
			return ""
		})
		if cfg.EgressMode != "allowlist" {
			t.Fatalf("EgressMode = %q, want allowlist when only legacy env var is set", cfg.EgressMode)
		}
	})
}

func TestRunnerEnvAllowlistVsDirect(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"JITCONFIG=super-secret-jit",
		"HTTP_PROXY=http://stale:3128",
		"HTTPS_PROXY=http://stale:3128",
		"http_proxy=http://stale:3128",
		"https_proxy=http://stale:3128",
		"NO_PROXY=stale.local",
		"no_proxy=stale.local",
		"NODE_USE_ENV_PROXY=1",
	}

	envMap := func(kvs []string) map[string]string {
		m := make(map[string]string, len(kvs))
		for _, kv := range kvs {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				m[k] = v
			}
		}
		return m
	}

	t.Run("allowlist injects proxy vars and strips JITCONFIG", func(t *testing.T) {
		cfg := PodConfig{
			EgressMode:       "allowlist",
			EgressProxy:      "http://10.249.0.2:3128",
			NoProxy:          DefaultNoProxy,
			RunnerHome:       "/home/runner",
			DockerPublicSock: "/var/run/docker.sock",
		}
		got := envMap(RunnerEnv(cfg, baseEnv))
		if _, hasJIT := got["JITCONFIG"]; hasJIT {
			t.Fatalf("RunnerEnv must strip JITCONFIG")
		}
		if got["CI_RUNNERS_EGRESS_MODE"] != "allowlist" {
			t.Fatalf("CI_RUNNERS_EGRESS_MODE = %q, want allowlist", got["CI_RUNNERS_EGRESS_MODE"])
		}
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			if got[key] != cfg.EgressProxy {
				t.Fatalf("%s = %q, want %q", key, got[key], cfg.EgressProxy)
			}
		}
		for _, key := range []string{"NO_PROXY", "no_proxy"} {
			if got[key] != DefaultNoProxy {
				t.Fatalf("%s = %q, want %q", key, got[key], DefaultNoProxy)
			}
		}
		if got["PATH"] != "/usr/local/bin:/usr/bin" {
			t.Fatalf("PATH = %q, want preserved base PATH", got["PATH"])
		}
	})

	t.Run("direct omits and strips all proxy vars and strips JITCONFIG", func(t *testing.T) {
		cfg := PodConfig{
			EgressMode:       "direct",
			EgressProxy:      "http://10.249.0.2:3128",
			NoProxy:          DefaultNoProxy,
			RunnerHome:       "/home/runner",
			DockerPublicSock: "/var/run/docker.sock",
		}
		got := envMap(RunnerEnv(cfg, baseEnv))
		if _, hasJIT := got["JITCONFIG"]; hasJIT {
			t.Fatalf("RunnerEnv must strip JITCONFIG")
		}
		if got["CI_RUNNERS_EGRESS_MODE"] != "direct" {
			t.Fatalf("CI_RUNNERS_EGRESS_MODE = %q, want direct", got["CI_RUNNERS_EGRESS_MODE"])
		}
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY"} {
			if val, exists := got[key]; exists {
				t.Fatalf("direct mode must omit/strip %s, got %q", key, val)
			}
		}
		if got["PATH"] != "/usr/local/bin:/usr/bin" {
			t.Fatalf("PATH = %q, want preserved base PATH", got["PATH"])
		}
	})
}

func TestConfigFromEnvCacheDefaults(t *testing.T) {
	cfg := ConfigFromEnv(func(string) string { return "" })
	if cfg.CacheDir != DefaultCacheDir {
		t.Fatalf("CacheDir = %q, want %q", cfg.CacheDir, DefaultCacheDir)
	}
	if cfg.ToolcacheDir != DefaultToolcacheDir {
		t.Fatalf("ToolcacheDir = %q, want %q", cfg.ToolcacheDir, DefaultToolcacheDir)
	}
	if cfg.RunnerHome != DefaultRunnerHome {
		t.Fatalf("RunnerHome = %q, want %q", cfg.RunnerHome, DefaultRunnerHome)
	}
}

func TestRunnerEnvCacheVarsAndZeroFallbacks(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"AGENT_TOOLSDIRECTORY=/stale/toolcache",
		"XDG_CACHE_HOME=/stale/xdg",
		"PLAYWRIGHT_SKIP_BROWSER_GC=0",
	}

	envMap := func(kvs []string) (map[string]string, map[string]int) {
		m := make(map[string]string, len(kvs))
		counts := make(map[string]int, len(kvs))
		for _, kv := range kvs {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				m[k] = v
				counts[k]++
			}
		}
		return m, counts
	}

	t.Run("zero-value fallbacks and stripping stale cache vars", func(t *testing.T) {
		got, counts := envMap(RunnerEnv(PodConfig{}, baseEnv))
		if got["AGENT_TOOLSDIRECTORY"] != DefaultToolcacheDir {
			t.Fatalf("AGENT_TOOLSDIRECTORY = %q, want %q", got["AGENT_TOOLSDIRECTORY"], DefaultToolcacheDir)
		}
		if got["XDG_CACHE_HOME"] != "/home/runner/.cache" {
			t.Fatalf("XDG_CACHE_HOME = %q, want /home/runner/.cache", got["XDG_CACHE_HOME"])
		}
		if got["HOME"] != DefaultRunnerHome {
			t.Fatalf("HOME = %q, want %q", got["HOME"], DefaultRunnerHome)
		}
		if got["PLAYWRIGHT_SKIP_BROWSER_GC"] != "1" {
			t.Fatalf("PLAYWRIGHT_SKIP_BROWSER_GC = %q, want 1", got["PLAYWRIGHT_SKIP_BROWSER_GC"])
		}
		if counts["AGENT_TOOLSDIRECTORY"] != 1 || counts["XDG_CACHE_HOME"] != 1 || counts["PLAYWRIGHT_SKIP_BROWSER_GC"] != 1 {
			t.Fatalf("expected exactly 1 entry each for cache env vars, got counts=%v", counts)
		}
		for _, perLangVar := range []string{
			"NPM_CONFIG_CACHE",
			"npm_config_cache",
			"PIP_CACHE_DIR",
			"CARGO_HOME",
			"GOMODCACHE",
			"GOCACHE",
			"COMPOSER_CACHE_DIR",
			"PLAYWRIGHT_BROWSERS_PATH",
		} {
			if _, exists := got[perLangVar]; exists {
				t.Fatalf("RunnerEnv must not export per-language cache var %s", perLangVar)
			}
		}
	})

	t.Run("custom RunnerHome and ToolcacheDir", func(t *testing.T) {
		cfg := PodConfig{
			RunnerHome:   "/custom/runner",
			ToolcacheDir: "/custom/toolcache",
		}
		got, counts := envMap(RunnerEnv(cfg, baseEnv))
		if got["AGENT_TOOLSDIRECTORY"] != "/custom/toolcache" {
			t.Fatalf("AGENT_TOOLSDIRECTORY = %q, want /custom/toolcache", got["AGENT_TOOLSDIRECTORY"])
		}
		if got["XDG_CACHE_HOME"] != "/custom/runner/.cache" {
			t.Fatalf("XDG_CACHE_HOME = %q, want /custom/runner/.cache", got["XDG_CACHE_HOME"])
		}
		if got["HOME"] != "/custom/runner" {
			t.Fatalf("HOME = %q, want /custom/runner", got["HOME"])
		}
		if got["PLAYWRIGHT_SKIP_BROWSER_GC"] != "1" {
			t.Fatalf("PLAYWRIGHT_SKIP_BROWSER_GC = %q, want 1", got["PLAYWRIGHT_SKIP_BROWSER_GC"])
		}
		if counts["PLAYWRIGHT_SKIP_BROWSER_GC"] != 1 {
			t.Fatalf("expected exactly 1 PLAYWRIGHT_SKIP_BROWSER_GC entry, got counts=%v", counts)
		}
	})
}

func TestStartupBannerEgressMode(t *testing.T) {
	t.Run("allowlist logs mode and troubleshooting hints", func(t *testing.T) {
		banner := StartupBanner(PodConfig{EgressMode: "allowlist"})
		lower := strings.ToLower(banner)
		if !strings.Contains(banner, "CI_RUNNERS_EGRESS_MODE=allowlist") {
			t.Fatalf("allowlist banner must mention CI_RUNNERS_EGRESS_MODE=allowlist: %q", banner)
		}
		if strings.Contains(banner, "CI_"+"GATE_EGRESS_MODE") {
			t.Fatalf("allowlist banner must not contain legacy env var: %q", banner)
		}
		if !strings.Contains(lower, "ssh-keyscan") && !strings.Contains(lower, "22") {
			t.Fatalf("allowlist banner must mention ssh-keyscan or port 22: %q", banner)
		}
		if !strings.Contains(lower, "playwright") || !strings.Contains(banner, "HTTP_PROXY") {
			t.Fatalf("allowlist banner must mention Playwright and HTTP_PROXY: %q", banner)
		}
		if !strings.Contains(banner, "egress_mode: direct") {
			t.Fatalf("allowlist banner must mention egress_mode: direct: %q", banner)
		}
	})

	t.Run("direct logs direct mode", func(t *testing.T) {
		banner := StartupBanner(PodConfig{EgressMode: "direct"})
		if !strings.Contains(banner, "CI_RUNNERS_EGRESS_MODE=direct") {
			t.Fatalf("direct banner must mention CI_RUNNERS_EGRESS_MODE=direct: %q", banner)
		}
		if strings.Contains(banner, "CI_"+"GATE_EGRESS_MODE") {
			t.Fatalf("direct banner must not contain legacy env var: %q", banner)
		}
	})
}

func TestConfigurePodDNSAllowlistVsDirect(t *testing.T) {
	t.Run("direct mode skips dnsmasq and writes public nameservers", func(t *testing.T) {
		resolvPath := filepath.Join(t.TempDir(), "resolv.conf")
		started := false
		stop, err := configurePodDNS(context.Background(), PodConfig{EgressMode: "direct"}, resolvPath, func(context.Context) func() {
			started = true
			return func() {}
		})
		if err != nil {
			t.Fatalf("configurePodDNS(direct) error = %v", err)
		}
		if stop != nil {
			stop()
		}
		if started {
			t.Fatalf("direct mode must not start dnsmasq")
		}
		raw, err := os.ReadFile(resolvPath)
		if err != nil {
			t.Fatalf("read resolv.conf: %v", err)
		}
		content := string(raw)
		if !strings.Contains(content, "nameserver 1.1.1.1") || !strings.Contains(content, "nameserver 8.8.8.8") {
			t.Fatalf("direct resolv.conf = %q, want nameserver 1.1.1.1 and nameserver 8.8.8.8", content)
		}
		if strings.Contains(content, "127.0.0.1") {
			t.Fatalf("direct resolv.conf must not point to 127.0.0.1: %q", content)
		}
	})

	t.Run("allowlist mode starts dnsmasq and writes loopback nameserver", func(t *testing.T) {
		resolvPath := filepath.Join(t.TempDir(), "resolv.conf")
		started := false
		stopped := false
		stop, err := configurePodDNS(context.Background(), PodConfig{EgressMode: "allowlist"}, resolvPath, func(context.Context) func() {
			started = true
			return func() { stopped = true }
		})
		if err != nil {
			t.Fatalf("configurePodDNS(allowlist) error = %v", err)
		}
		if !started {
			t.Fatalf("allowlist mode must start dnsmasq")
		}
		raw, err := os.ReadFile(resolvPath)
		if err != nil {
			t.Fatalf("read resolv.conf: %v", err)
		}
		if !strings.Contains(string(raw), "nameserver 127.0.0.1") {
			t.Fatalf("allowlist resolv.conf = %q, want nameserver 127.0.0.1", string(raw))
		}
		if stop == nil {
			t.Fatalf("allowlist mode must return non-nil stop func")
		}
		stop()
		if !stopped {
			t.Fatalf("stop func must stop dnsmasq")
		}
	})

	t.Run("allowlist mode leaves resolv.conf unchanged when dnsmasq does not start", func(t *testing.T) {
		resolvPath := filepath.Join(t.TempDir(), "resolv.conf")
		const prior = "nameserver 10.0.0.53\n"
		if err := os.WriteFile(resolvPath, []byte(prior), 0o644); err != nil {
			t.Fatalf("seed resolv.conf: %v", err)
		}
		stop, err := configurePodDNS(context.Background(), PodConfig{EgressMode: "allowlist"}, resolvPath, func(context.Context) func() {
			return nil
		})
		if err != nil {
			t.Fatalf("configurePodDNS(allowlist, no dnsmasq) error = %v", err)
		}
		if stop != nil {
			stop()
		}
		raw, err := os.ReadFile(resolvPath)
		if err != nil {
			t.Fatalf("read resolv.conf: %v", err)
		}
		if string(raw) != prior {
			t.Fatalf("resolv.conf = %q, want unchanged %q", string(raw), prior)
		}
	})
}

func TestRenderDockerConfigsOmitProxiesInDirectMode(t *testing.T) {
	cfg := PodConfig{
		EgressMode:     "direct",
		EphemeralDir:   "/mnt/ephemeral",
		EgressProxy:    "http://10.249.0.2:3128",
		RegistryMirror: "http://10.249.0.2:5000",
		NoProxy:        DefaultNoProxy,
	}

	daemonRaw, err := RenderDockerDaemonJSON(cfg)
	if err != nil {
		t.Fatalf("RenderDockerDaemonJSON(direct) error = %v", err)
	}
	var daemonParsed map[string]any
	if err := json.Unmarshal(daemonRaw, &daemonParsed); err != nil {
		t.Fatalf("unmarshal daemon.json: %v", err)
	}
	if _, hasProxies := daemonParsed["proxies"]; hasProxies {
		t.Fatalf("RenderDockerDaemonJSON(direct) must omit proxies, got %s", string(daemonRaw))
	}

	clientRaw, err := RenderDockerClientConfigJSON(cfg)
	if err != nil {
		t.Fatalf("RenderDockerClientConfigJSON(direct) error = %v", err)
	}
	var clientParsed map[string]any
	if err := json.Unmarshal(clientRaw, &clientParsed); err != nil {
		t.Fatalf("unmarshal client config.json: %v", err)
	}
	if _, hasProxies := clientParsed["proxies"]; hasProxies {
		t.Fatalf("RenderDockerClientConfigJSON(direct) must omit proxies, got %s", string(clientRaw))
	}
}
