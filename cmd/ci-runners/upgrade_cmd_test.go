package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/upgrade"
)

type fakeUpgradeDockerRunner struct {
	calls [][]string
	fn    func(ctx context.Context, name string, args ...string) ([]byte, []byte, error)
}

func (f *fakeUpgradeDockerRunner) Run(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	if f.fn != nil {
		return f.fn(ctx, name, args...)
	}
	return nil, nil, nil
}

func sampleOrchestratorInspectJSON(imageID, controlNetwork, stateSource string) []byte {
	return []byte(`[
		{
			"Id": "orch-container-id",
			"Name": "/ci-runners",
			"Image": "` + imageID + `",
			"Config": {
				"Image": "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.0.0",
				"User": "65532:65532",
				"Cmd": ["daemon", "--control-addr", "0.0.0.0:47291"],
				"Labels": {"com.docker.compose.project": "myproj"}
			},
			"HostConfig": {
				"GroupAdd": ["998"]
			},
			"Mounts": [
				{
					"Type": "bind",
					"Source": "/run/ci-runners",
					"Destination": "/run/ci-runners",
					"RW": true
				},
				{
					"Type": "bind",
					"Source": "` + stateSource + `",
					"Destination": "/var/lib/ci-runners",
					"RW": true
				}
			],
			"NetworkSettings": {
				"Networks": {
					"` + controlNetwork + `": {
						"IPAddress": "172.20.0.2"
					}
				}
			},
			"State": {
				"Running": true,
				"Restarting": false
			}
		}
	]`)
}

func TestCLIUpgradeFlagParsingAndExitCodes(t *testing.T) {
	t.Run("parses all documented flags", func(t *testing.T) {
		var gotOpts upgrade.Options
		called := false
		deps := defaultCLIDeps()
		deps.upgradeForwardGOOS = "linux"
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			called = true
			gotOpts = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		args := []string{
			"upgrade",
			"--version", "v1.2.3",
			"--only", "runner,egress",
			"--timeout", "15m",
			"--health-timeout", "45s",
			"--dry-run",
			"--no-rollback",
			"--allow-pat-wipe",
			"--orchestrator-container", "custom-orch",
			"--egress-container", "custom-egress",
			"--socket", "/tmp/test.sock",
			"--addr", "127.0.0.1:47299",
			"--token-file", "/tmp/api.token",
		}
		var stdout, stderr bytes.Buffer
		code := runCLI(args, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit code = %d, want %d; stderr = %s", code, upgrade.ExitOK, stderr.String())
		}
		if !called {
			t.Fatal("expected upgradeRunner to be called")
		}
		if gotOpts.Version != "v1.2.3" {
			t.Fatalf("Version = %q, want v1.2.3", gotOpts.Version)
		}
		wantComponents := []upgrade.Component{upgrade.ComponentRunner, upgrade.ComponentEgress}
		if !slices.Equal(gotOpts.Components, wantComponents) {
			t.Fatalf("Components = %v, want %v", gotOpts.Components, wantComponents)
		}
		if !gotOpts.ExplicitEgress {
			t.Fatal("ExplicitEgress = false, want true when egress is in --only")
		}
		if gotOpts.DrainTimeout != 15*time.Minute {
			t.Fatalf("DrainTimeout = %v, want 15m", gotOpts.DrainTimeout)
		}
		if gotOpts.HealthTimeout != 45*time.Second {
			t.Fatalf("HealthTimeout = %v, want 45s", gotOpts.HealthTimeout)
		}
		if !gotOpts.DryRun || !gotOpts.NoRollback || !gotOpts.AllowPATWipe {
			t.Fatalf("flags mismatch: DryRun=%v NoRollback=%v AllowPATWipe=%v", gotOpts.DryRun, gotOpts.NoRollback, gotOpts.AllowPATWipe)
		}
		if gotOpts.OrchestratorContainer != "custom-orch" {
			t.Fatalf("OrchestratorContainer = %q, want custom-orch", gotOpts.OrchestratorContainer)
		}
		if gotOpts.EgressContainer != "custom-egress" {
			t.Fatalf("EgressContainer = %q, want custom-egress", gotOpts.EgressContainer)
		}
	})

	t.Run("exit codes for ok, failed, usage, rollback failed", func(t *testing.T) {
		cases := []struct {
			name     string
			args     []string
			result   upgrade.Result
			wantCode int
		}{
			{
				name:     "ok",
				args:     []string{"upgrade", "--dry-run"},
				result:   upgrade.Result{ExitCode: upgrade.ExitOK},
				wantCode: 0,
			},
			{
				name:     "preflight or drain failure",
				args:     []string{"upgrade"},
				result:   upgrade.Result{ExitCode: upgrade.ExitFailed, Err: errors.New("drain timeout")},
				wantCode: 1,
			},
			{
				name:     "rollback failure",
				args:     []string{"upgrade"},
				result:   upgrade.Result{ExitCode: upgrade.ExitPartialRollbackFailed, RollbackFailed: true, Err: errors.New("rollback failed")},
				wantCode: 3,
			},
			{
				name:     "unknown flag",
				args:     []string{"upgrade", "--no-such-flag"},
				wantCode: 2,
			},
			{
				name:     "invalid component",
				args:     []string{"upgrade", "--only", "runner,bogus"},
				wantCode: 2,
			},
			{
				name:     "invalid timeout",
				args:     []string{"upgrade", "--timeout", "not-a-duration"},
				wantCode: 2,
			},
			{
				name:     "unexpected positional argument",
				args:     []string{"upgrade", "extra"},
				wantCode: 2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				deps := defaultCLIDeps()
				deps.upgradeForwardGOOS = "linux"
				deps.upgradeRunner = func(_ context.Context, _ upgrade.Options) upgrade.Result {
					return tc.result
				}
				var stdout, stderr bytes.Buffer
				got := runCLI(tc.args, strings.NewReader(""), &stdout, &stderr, deps)
				if got != tc.wantCode {
					t.Fatalf("exit code = %d, want %d; stdout=%q stderr=%q", got, tc.wantCode, stdout.String(), stderr.String())
				}
			})
		}
	})
}

func TestCLIUpgradeJSONOutput(t *testing.T) {
	deps := defaultCLIDeps()
	deps.upgradeForwardGOOS = "linux"
	deps.upgradeRunner = func(_ context.Context, _ upgrade.Options) upgrade.Result {
		return upgrade.Result{
			ExitCode:          upgrade.ExitFailed,
			Err:               errors.New("health failed"),
			SkippedComponents: []upgrade.Component{upgrade.ComponentEgress},
			Warnings:          []string{"config runner image overrides --version v1.2.3"},
			RolledBack:        true,
		}
	}

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"upgrade", "--version", "v1.2.3", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr=%s", code, stderr.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("invalid JSON output %q: %v", stdout.String(), err)
	}
	for _, key := range []string{"warnings", "updated_components", "skipped_components", "rolled_back", "exit_code"} {
		if _, ok := payload[key]; !ok {
			t.Fatalf("JSON output missing required key %q: %s", key, stdout.String())
		}
	}
	if int(payload["exit_code"].(float64)) != 1 {
		t.Fatalf("exit_code = %v, want 1", payload["exit_code"])
	}
	if rolledBack, _ := payload["rolled_back"].(bool); !rolledBack {
		t.Fatalf("rolled_back = %v, want true", payload["rolled_back"])
	}
}

func TestCLIUpgradeHelperHiddenAndPlanParsing(t *testing.T) {
	t.Run("help lists upgrade and hides _upgrade-helper", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"--help"}, strings.NewReader(""), &stdout, &stderr, defaultCLIDeps())
		if code != 0 {
			t.Fatalf("help exit code = %d, stderr=%s", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "upgrade") {
			t.Fatalf("help output missing upgrade command:\n%s", out)
		}
		if strings.Contains(out, "_upgrade-helper") {
			t.Fatalf("help output must hide _upgrade-helper:\n%s", out)
		}
	})

	t.Run("rejects missing, invalid base64, invalid JSON, and positional args", func(t *testing.T) {
		cases := [][]string{
			{"_upgrade-helper"},
			{"_upgrade-helper", "--plan", "!!!not-base64!!!"},
			{"_upgrade-helper", "--plan", base64.StdEncoding.EncodeToString([]byte("{bad-json"))},
			{"_upgrade-helper", "--plan", base64.StdEncoding.EncodeToString([]byte(`{}`)), "extra"},
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			code := runCLI(args, strings.NewReader(""), &stdout, &stderr, defaultCLIDeps())
			if code != upgrade.ExitUsage {
				t.Fatalf("_upgrade-helper %v exit = %d, want %d; stderr=%s", args, code, upgrade.ExitUsage, stderr.String())
			}
		}
	})

	t.Run("valid base64 JSON plan executes upgradeRunner in container mode", func(t *testing.T) {
		plan := upgradePlan{
			Version:               "v2.0.0",
			Components:            []upgrade.Component{upgrade.ComponentOrchestrator},
			OrchestratorContainer: "ci-runners",
			EgressContainer:       "ci-egress",
			DrainTimeout:          "10m",
			HealthTimeout:         "30s",
			NoRollback:            true,
			AllowPATWipe:          false,
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		encoded := base64.StdEncoding.EncodeToString(raw)

		var gotOpts upgrade.Options
		called := false
		deps := defaultCLIDeps()
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			called = true
			gotOpts = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"_upgrade-helper", "--plan", encoded}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("_upgrade-helper exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !called {
			t.Fatal("expected upgradeRunner to be called")
		}
		if !gotOpts.InContainer {
			t.Fatal("InContainer = false, want true for _upgrade-helper")
		}
		if !gotOpts.SkipRuntimeTmpfsStat {
			t.Fatal("SkipRuntimeTmpfsStat = false, want true for _upgrade-helper")
		}
		if gotOpts.Version != "v2.0.0" || !gotOpts.NoRollback {
			t.Fatalf("unexpected opts: %+v", gotOpts)
		}
		if gotOpts.DrainTimeout != 10*time.Minute || gotOpts.HealthTimeout != 30*time.Second {
			t.Fatalf("timeouts = (%v, %v), want (10m, 30s)", gotOpts.DrainTimeout, gotOpts.HealthTimeout)
		}
	})
}

func TestCLIUpgradeDetachLaunchesIsolatedHelperContainer(t *testing.T) {
	const oldImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const targetImage = "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0"
	const controlNet = "myproj_ci-runners-ctrl"
	const hostStateDir = "/var/lib/ci-runners"

	fakeDocker := &fakeUpgradeDockerRunner{
		fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
				return sampleOrchestratorInspectJSON(oldImageID, controlNet, hostStateDir), nil, nil
			}
			return []byte("helper-container-id\n"), nil, nil
		},
	}

	deps := defaultCLIDeps()
	deps.upgradeForwardGOOS = "linux"
	deps.upgradeDocker = fakeDocker
	deps.upgradeDockerGID = "998"
	deps.upgradeVerifyTmpfs = func(string, uint32, uint32) error { return nil }

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"upgrade", "--detach", "--version", "v1.5.0"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("upgrade --detach exit = %d, want 0; stderr=%s", code, stderr.String())
	}

	var runCall []string
	pullIdx, runIdx := -1, -1
	for i, call := range fakeDocker.calls {
		if len(call) >= 3 && call[0] == "docker" && call[1] == "pull" && call[2] == targetImage {
			pullIdx = i
		}
		if len(call) >= 2 && call[0] == "docker" && call[1] == "run" && runIdx < 0 {
			runIdx = i
			runCall = call
		}
	}
	if pullIdx < 0 {
		t.Fatalf("expected docker pull %s before detached helper run, got calls: %v", targetImage, fakeDocker.calls)
	}
	if len(runCall) == 0 {
		t.Fatalf("expected docker run call for detached helper, got calls: %v", fakeDocker.calls)
	}
	if runIdx <= pullIdx {
		t.Fatalf("expected docker run after docker pull (pullIdx=%d runIdx=%d), got calls: %v", pullIdx, runIdx, fakeDocker.calls)
	}
	joined := strings.Join(runCall, " ")

	for _, want := range []string{
		"--detach",
		"--rm",
		"--user 65532:65532",
		"--group-add 998",
		"--network " + controlNet,
		"--label ci-runners.upgrade-helper=true",
		"-v /var/run/docker.sock:/var/run/docker.sock:rw",
		"-v " + hostStateDir + ":/var/lib/ci-runners:rw",
		targetImage + " _upgrade-helper --plan ",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("detached helper args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "/run/ci-runners") {
		t.Fatalf("detached helper MUST NEVER mount /run/ci-runners:\n%s", joined)
	}

	planIdx := slices.Index(runCall, "--plan")
	if planIdx < 0 || planIdx+1 >= len(runCall) {
		t.Fatalf("missing --plan argument in %v", runCall)
	}
	decoded, err := base64.StdEncoding.DecodeString(runCall[planIdx+1])
	if err != nil {
		t.Fatalf("invalid base64 --plan: %v", err)
	}
	var p upgradePlan
	if err := json.Unmarshal(decoded, &p); err != nil {
		t.Fatalf("invalid JSON --plan: %v", err)
	}
	if p.Version != "v1.5.0" {
		t.Fatalf("plan.Version = %q, want v1.5.0", p.Version)
	}
}

func TestCLIUpgradeCrossPlatformForwardArgBuilders(t *testing.T) {
	t.Run("windows wsl.exe forwarding args", func(t *testing.T) {
		args := []string{"upgrade", "--version", "v1.2.3", "--json"}
		got := buildWindowsUpgradeForwardArgs(args)
		joined := strings.Join(got, " ")
		if !strings.Contains(joined, "ci-runners upgrade --version v1.2.3 --json") {
			t.Fatalf("unexpected windows forward args: %v", got)
		}
	})

	t.Run("darwin limactl shell forwarding args", func(t *testing.T) {
		args := []string{"upgrade", "--version", "v1.2.3", "--dry-run"}
		got := buildDarwinUpgradeForwardArgs("ci-runners", args)
		if len(got) < 4 || got[0] != "shell" || got[1] != "ci-runners" {
			t.Fatalf("unexpected darwin limactl prefix: %v", got)
		}
		joined := strings.Join(got, " ")
		if !strings.Contains(joined, "ci-runners upgrade --version v1.2.3 --dry-run") {
			t.Fatalf("unexpected darwin forward args: %v", got)
		}
	})
}

func TestCLIUpgradeDetachOverridesEntrypoint(t *testing.T) {
	const oldImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const targetImage = "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0"
	const controlNet = "myproj_ci-runners-ctrl"
	const hostStateDir = "/var/lib/ci-runners"

	inspectRaw := []byte(`[
		{
			"Id": "orch-container-id",
			"Name": "/ci-runners",
			"Image": "` + oldImageID + `",
			"Config": {
				"Image": "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.0.0",
				"User": "65532:65532",
				"Entrypoint": ["/sbin/tini"],
				"Cmd": ["--", "/usr/local/bin/ci-runners", "daemon", "--addr", "0.0.0.0:47291"],
				"Labels": {"com.docker.compose.project": "myproj"}
			},
			"HostConfig": {
				"GroupAdd": ["998"]
			},
			"Mounts": [
				{"Type": "bind", "Source": "/run/ci-runners", "Destination": "/run/ci-runners", "RW": true},
				{"Type": "bind", "Source": "` + hostStateDir + `", "Destination": "/var/lib/ci-runners", "RW": true}
			],
			"NetworkSettings": {
				"Networks": {"` + controlNet + `": {"IPAddress": "172.20.0.2"}}
			},
			"State": {"Running": true, "Restarting": false}
		}
	]`)

	fakeDocker := &fakeUpgradeDockerRunner{
		fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
				return inspectRaw, nil, nil
			}
			return []byte("helper-container-id\n"), nil, nil
		},
	}

	deps := defaultCLIDeps()
	deps.upgradeForwardGOOS = "linux"
	deps.upgradeDocker = fakeDocker
	deps.upgradeDockerGID = "998"
	deps.upgradeVerifyTmpfs = func(string, uint32, uint32) error { return nil }

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"upgrade", "--detach", "--version", "v1.5.0"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("upgrade --detach exit = %d, want 0; stderr=%s", code, stderr.String())
	}

	var runCall []string
	for _, call := range fakeDocker.calls {
		if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
			runCall = call
			break
		}
	}
	if len(runCall) == 0 {
		t.Fatalf("expected docker run call, got calls: %v", fakeDocker.calls)
	}
	imgIdx := slices.Index(runCall, targetImage)
	if imgIdx < 2 || runCall[imgIdx-2] != "--entrypoint" || runCall[imgIdx-1] != "/usr/local/bin/ci-runners" {
		t.Fatalf("expected --entrypoint /usr/local/bin/ci-runners immediately before %s; got: %v", targetImage, runCall)
	}
}

func TestCLIUpgradeDetachForwardsAllGroupAdd(t *testing.T) {
	const oldImageID = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	const controlNet = "myproj_ci-runners-ctrl"
	const hostStateDir = "/var/lib/ci-runners"

	inspectRaw := []byte(`[
		{
			"Id": "orch-container-id",
			"Name": "/ci-runners",
			"Image": "` + oldImageID + `",
			"Config": {
				"Image": "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.0.0",
				"User": "65532:65532",
				"Entrypoint": ["/sbin/tini"],
				"Cmd": ["--", "/usr/local/bin/ci-runners", "daemon", "--addr", "0.0.0.0:47291"],
				"Labels": {"com.docker.compose.project": "myproj"}
			},
			"HostConfig": {
				"GroupAdd": ["983", "1001"]
			},
			"Mounts": [
				{"Type": "bind", "Source": "/run/ci-runners", "Destination": "/run/ci-runners", "RW": true},
				{"Type": "bind", "Source": "` + hostStateDir + `", "Destination": "/var/lib/ci-runners", "RW": true}
			],
			"NetworkSettings": {
				"Networks": {"` + controlNet + `": {"IPAddress": "172.20.0.2"}}
			},
			"State": {"Running": true, "Restarting": false}
		}
	]`)

	fakeDocker := &fakeUpgradeDockerRunner{
		fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
				return inspectRaw, nil, nil
			}
			return []byte("helper-container-id\n"), nil, nil
		},
	}

	deps := defaultCLIDeps()
	deps.upgradeForwardGOOS = "linux"
	deps.upgradeDocker = fakeDocker
	deps.upgradeDockerGID = ""
	deps.upgradeVerifyTmpfs = func(string, uint32, uint32) error { return nil }

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"upgrade", "--detach", "--version", "v1.5.0"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("upgrade --detach exit = %d, want 0; stderr=%s", code, stderr.String())
	}

	var runCall []string
	for _, call := range fakeDocker.calls {
		if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
			runCall = call
			break
		}
	}
	if len(runCall) == 0 {
		t.Fatalf("expected docker run call, got calls: %v", fakeDocker.calls)
	}
	var gotGroups []string
	for i := 0; i < len(runCall)-1; i++ {
		if runCall[i] == "--group-add" {
			gotGroups = append(gotGroups, runCall[i+1])
		}
	}
	wantGroups := []string{"983", "1001"}
	if !slices.Equal(gotGroups, wantGroups) {
		t.Fatalf("--group-add values = %v, want %v (full args: %v)", gotGroups, wantGroups, runCall)
	}
}
