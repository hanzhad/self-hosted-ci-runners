package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
	"github.com/hanzhad/self-hosted-ci-runners/internal/upgrade"
)

func TestCLIUpgradeSetsDefaultRunnerImage(t *testing.T) {
	t.Run("upgrade path populates DefaultRunnerImage", func(t *testing.T) {
		var got upgrade.Options
		deps := defaultCLIDeps()
		deps.upgradeForwardGOOS = "linux"
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			got = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"upgrade", "--only", "runner", "--version", "v1.2.3"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if got.DefaultRunnerImage != daemon.DefaultRunnerImage {
			t.Fatalf("DefaultRunnerImage = %q, want %q", got.DefaultRunnerImage, daemon.DefaultRunnerImage)
		}
	})

	t.Run("_upgrade-helper path populates DefaultRunnerImage", func(t *testing.T) {
		plan := upgradePlan{
			Version:    "v1.2.3",
			Components: []upgrade.Component{upgrade.ComponentRunner},
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		encoded := base64.StdEncoding.EncodeToString(raw)

		var got upgrade.Options
		deps := defaultCLIDeps()
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			got = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"_upgrade-helper", "--plan", encoded}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if got.DefaultRunnerImage != daemon.DefaultRunnerImage {
			t.Fatalf("DefaultRunnerImage = %q, want %q", got.DefaultRunnerImage, daemon.DefaultRunnerImage)
		}
	})
}

func TestCLIUpgradeDryRunJSONKeepsUpdatedComponentsEmpty(t *testing.T) {
	deps := defaultCLIDeps()
	deps.upgradeForwardGOOS = "linux"
	deps.upgradeRunner = func(_ context.Context, _ upgrade.Options) upgrade.Result {
		return upgrade.Result{ExitCode: upgrade.ExitOK}
	}

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"upgrade", "--dry-run", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != upgrade.ExitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
	}

	var payload struct {
		ExitCode          int                 `json:"exit_code"`
		UpdatedComponents []upgrade.Component `json:"updated_components"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
	}
	if payload.ExitCode != upgrade.ExitOK {
		t.Fatalf("exit_code = %d, want 0", payload.ExitCode)
	}
	if len(payload.UpdatedComponents) != 0 {
		t.Fatalf("updated_components = %v, want empty [] for --dry-run", payload.UpdatedComponents)
	}
}

func sampleOrchestratorInspectWithConfigJSON(imageID, configImage, configSource, stateSource, controlNetwork string) []byte {
	return []byte(`[
		{
			"Id": "orch-container-id",
			"Name": "/ci-runners",
			"Image": "` + imageID + `",
			"Config": {
				"Image": "` + configImage + `",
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
				},
				{
					"Type": "bind",
					"Source": "` + configSource + `",
					"Destination": "/etc/ci-runners",
					"RW": false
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

func TestCLIUpgradeNoPruneFlag(t *testing.T) {
	t.Run("defaults to false", func(t *testing.T) {
		var got upgrade.Options
		deps := defaultCLIDeps()
		deps.upgradeForwardGOOS = "linux"
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			got = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"upgrade", "--version", "v1.2.3"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if got.NoPrune {
			t.Fatal("NoPrune = true, want false by default")
		}
	})

	t.Run("forwards true on direct upgrade", func(t *testing.T) {
		var got upgrade.Options
		deps := defaultCLIDeps()
		deps.upgradeForwardGOOS = "linux"
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			got = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"upgrade", "--no-prune", "--version", "v1.2.3"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !got.NoPrune {
			t.Fatal("NoPrune = false, want true when --no-prune is passed")
		}
	})

	t.Run("forwards true with dry-run", func(t *testing.T) {
		var got upgrade.Options
		deps := defaultCLIDeps()
		deps.upgradeForwardGOOS = "linux"
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			got = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"upgrade", "--no-prune", "--dry-run"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !got.NoPrune || !got.DryRun {
			t.Fatalf("NoPrune=%v DryRun=%v, want both true", got.NoPrune, got.DryRun)
		}
	})

	t.Run("serializes no_prune in detached plan", func(t *testing.T) {
		const oldImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		fakeDocker := &fakeUpgradeDockerRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return sampleOrchestratorInspectJSON(oldImageID, "myproj_ci-runners-ctrl", "/var/lib/ci-runners"), nil, nil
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
		code := runCLI([]string{"upgrade", "--detach", "--no-prune", "--only", "runner", "--version", "v1.2.3"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}

		var runCall []string
		for _, call := range fakeDocker.calls {
			if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
				runCall = call
				break
			}
		}
		if len(runCall) == 0 {
			t.Fatalf("expected docker run call, got %v", fakeDocker.calls)
		}
		planIdx := slices.Index(runCall, "--plan")
		if planIdx < 0 || planIdx+1 >= len(runCall) {
			t.Fatalf("missing --plan argument in %v", runCall)
		}
		decoded, err := base64.StdEncoding.DecodeString(runCall[planIdx+1])
		if err != nil {
			t.Fatalf("invalid base64 --plan: %v", err)
		}
		if !strings.Contains(string(decoded), `"no_prune":true`) {
			t.Fatalf("plan JSON %s missing \"no_prune\":true", string(decoded))
		}
	})

	t.Run("_upgrade-helper forwards plan no_prune", func(t *testing.T) {
		raw := []byte(`{"version":"v1.2.3","components":["runner"],"no_prune":true}`)
		encoded := base64.StdEncoding.EncodeToString(raw)

		var got upgrade.Options
		deps := defaultCLIDeps()
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			got = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"_upgrade-helper", "--plan", encoded}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !got.NoPrune {
			t.Fatal("Options.NoPrune = false, want true from plan JSON")
		}
	})
}

func TestCLIUpgradeConfigRunnerImageLoading(t *testing.T) {
	const cfgRunner = "ghcr.io/hanzhad/self-hosted-ci-runners/runner:pinned"
	const oldImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	t.Run("direct upgrade loads ConfigRunnerImage from orchestrator /etc/ci-runners mount", func(t *testing.T) {
		cfgDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("runner_image: \""+cfgRunner+"\"\n"), 0o600); err != nil {
			t.Fatalf("write config.yaml: %v", err)
		}

		inspectedCfgRunner := false
		fakeDocker := &fakeUpgradeDockerRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return sampleOrchestratorInspectWithConfigJSON(
						oldImageID,
						"ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.0.0",
						cfgDir,
						"/var/lib/ci-runners",
						"myproj_ci-runners-ctrl",
					), nil, nil
				}
				if len(args) >= 5 && args[0] == "image" && args[1] == "inspect" && args[4] == cfgRunner {
					inspectedCfgRunner = true
					return []byte("sha256:cfg-runner\n"), nil, nil
				}
				return nil, nil, nil
			},
		}

		deps := defaultCLIDeps()
		deps.upgradeForwardGOOS = "linux"
		deps.upgradeDocker = fakeDocker
		deps.upgradeVerifyTmpfs = func(string, uint32, uint32) error { return nil }

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"upgrade", "--dry-run", "--only", "runner", "--socket", "/tmp/unused.sock"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !inspectedCfgRunner {
			t.Fatalf("expected dry-run prune to protect ConfigRunnerImage %q via docker image inspect, calls: %v", cfgRunner, fakeDocker.calls)
		}
	})

	t.Run("detached helper serializes ConfigRunnerImage without mounting /etc/ci-runners", func(t *testing.T) {
		cfgDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("runner_image: \""+cfgRunner+"\"\n"), 0o600); err != nil {
			t.Fatalf("write config.yaml: %v", err)
		}

		fakeDocker := &fakeUpgradeDockerRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return sampleOrchestratorInspectWithConfigJSON(
						oldImageID,
						"ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.0.0",
						cfgDir,
						"/var/lib/ci-runners",
						"myproj_ci-runners-ctrl",
					), nil, nil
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
		code := runCLI([]string{"upgrade", "--detach", "--only", "runner", "--version", "v1.2.3"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}

		var runCall []string
		for _, call := range fakeDocker.calls {
			if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
				runCall = call
				break
			}
		}
		if len(runCall) == 0 {
			t.Fatalf("expected docker run call, got %v", fakeDocker.calls)
		}
		joined := strings.Join(runCall, " ")
		if strings.Contains(joined, "/etc/ci-runners") {
			t.Fatalf("detached helper MUST NOT mount /etc/ci-runners:\n%s", joined)
		}
		planIdx := slices.Index(runCall, "--plan")
		if planIdx < 0 || planIdx+1 >= len(runCall) {
			t.Fatalf("missing --plan argument in %v", runCall)
		}
		decoded, err := base64.StdEncoding.DecodeString(runCall[planIdx+1])
		if err != nil {
			t.Fatalf("invalid base64 --plan: %v", err)
		}
		var planMap map[string]any
		if err := json.Unmarshal(decoded, &planMap); err != nil {
			t.Fatalf("invalid JSON --plan: %v", err)
		}
		if got, _ := planMap["config_runner_image"].(string); got != cfgRunner {
			t.Fatalf("plan config_runner_image = %q, want %q; raw=%s", got, cfgRunner, string(decoded))
		}
	})

	t.Run("_upgrade-helper forwards plan config_runner_image", func(t *testing.T) {
		raw := []byte(`{"version":"v1.2.3","components":["runner"],"config_runner_image":"` + cfgRunner + `"}`)
		encoded := base64.StdEncoding.EncodeToString(raw)

		var got upgrade.Options
		deps := defaultCLIDeps()
		deps.upgradeRunner = func(_ context.Context, opts upgrade.Options) upgrade.Result {
			got = opts
			return upgrade.Result{ExitCode: upgrade.ExitOK}
		}

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"_upgrade-helper", "--plan", encoded}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}
		if got.ConfigRunnerImage != cfgRunner {
			t.Fatalf("Options.ConfigRunnerImage = %q, want %q", got.ConfigRunnerImage, cfgRunner)
		}
	})
}

func TestCLIUpgradeJSONPruneOutput(t *testing.T) {
	req := []upgrade.Component{upgrade.ComponentRunner}

	t.Run("success emits pruned_images and omits would_prune_images", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, true, false, req, "", upgrade.Result{
			ExitCode:         upgrade.ExitOK,
			PrunedImages:     []string{"ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.0.0", "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.1.0"},
			WouldPruneImages: []string{"should-not-appear:v0"},
		})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
		}
		pruned, ok := raw["pruned_images"].([]any)
		if !ok || len(pruned) != 2 {
			t.Fatalf("pruned_images = %#v (present=%v), want 2 elements; json=%s", raw["pruned_images"], ok, stdout.String())
		}
		if _, hasWould := raw["would_prune_images"]; hasWould {
			t.Fatalf("would_prune_images must be omitted on non-dry-run; json=%s", stdout.String())
		}
	})

	t.Run("nil PrunedImages encodes as empty array", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, true, false, req, "", upgrade.Result{ExitCode: upgrade.ExitOK})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), `"pruned_images":[]`) {
			t.Fatalf("expected \"pruned_images\":[] in %s", stdout.String())
		}
	})

	t.Run("dry-run emits empty pruned_images and would_prune_images when candidates exist", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, true, true, req, "", upgrade.Result{
			ExitCode:         upgrade.ExitOK,
			PrunedImages:     []string{"must-be-cleared"},
			WouldPruneImages: []string{"ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.0.0"},
		})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
		}
		pruned, ok := raw["pruned_images"].([]any)
		if !ok || len(pruned) != 0 {
			t.Fatalf("pruned_images = %#v (present=%v), want empty []; json=%s", raw["pruned_images"], ok, stdout.String())
		}
		would, ok := raw["would_prune_images"].([]any)
		if !ok || len(would) != 1 || would[0] != "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.0.0" {
			t.Fatalf("would_prune_images = %#v (present=%v), want [runner:v1.0.0]; json=%s", raw["would_prune_images"], ok, stdout.String())
		}
	})

	t.Run("dry-run omits would_prune_images when empty", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, true, true, req, "", upgrade.Result{ExitCode: upgrade.ExitOK})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
		}
		if _, hasWould := raw["would_prune_images"]; hasWould {
			t.Fatalf("would_prune_images must be omitted when empty; json=%s", stdout.String())
		}
		if !strings.Contains(stdout.String(), `"pruned_images":[]`) {
			t.Fatalf("expected \"pruned_images\":[] in %s", stdout.String())
		}
	})

	t.Run("detach emits empty pruned_images and omits would_prune_images", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, true, false, req, "helper-123", upgrade.Result{
			ExitCode:         upgrade.ExitOK,
			PrunedImages:     []string{"should-not-appear"},
			WouldPruneImages: []string{"should-not-appear"},
		})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
		}
		if !strings.Contains(stdout.String(), `"pruned_images":[]`) {
			t.Fatalf("expected \"pruned_images\":[] in %s", stdout.String())
		}
		if _, hasWould := raw["would_prune_images"]; hasWould {
			t.Fatalf("would_prune_images must be omitted on detach; json=%s", stdout.String())
		}
		if raw["helper_container_id"] != "helper-123" {
			t.Fatalf("helper_container_id = %#v, want helper-123", raw["helper_container_id"])
		}
	})

	t.Run("error path emits empty pruned_images and omits would_prune_images", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, true, true, req, "", upgrade.Result{
			ExitCode:         upgrade.ExitFailed,
			Err:              context.DeadlineExceeded,
			PrunedImages:     []string{"should-not-appear"},
			WouldPruneImages: []string{"should-not-appear"},
		})
		if code != upgrade.ExitFailed {
			t.Fatalf("exit = %d, want %d", code, upgrade.ExitFailed)
		}
		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
		}
		if !strings.Contains(stdout.String(), `"pruned_images":[]`) {
			t.Fatalf("expected \"pruned_images\":[] in %s", stdout.String())
		}
		if _, hasWould := raw["would_prune_images"]; hasWould {
			t.Fatalf("would_prune_images must be omitted on error; json=%s", stdout.String())
		}
	})
}

func TestCLIUpgradeHumanReadablePruneOutput(t *testing.T) {
	req := []upgrade.Component{upgrade.ComponentRunner}

	t.Run("upgraded prints pruned line after upgraded line", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, false, false, req, "", upgrade.Result{
			ExitCode:     upgrade.ExitOK,
			PrunedImages: []string{"repo/runner:v1.0.0", "repo/runner:v1.1.0"},
		})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		want := "upgraded: runner\npruned: repo/runner:v1.0.0, repo/runner:v1.1.0\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("up to date prints pruned line after up to date", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, false, false, req, "", upgrade.Result{
			ExitCode:          upgrade.ExitOK,
			SkippedComponents: []upgrade.Component{upgrade.ComponentRunner},
			PrunedImages:      []string{"repo/runner:v1.0.0"},
		})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		want := "up to date\npruned: repo/runner:v1.0.0\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("dry-run prints would prune line when non-empty", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, false, true, req, "", upgrade.Result{
			ExitCode:         upgrade.ExitOK,
			WouldPruneImages: []string{"repo/runner:v1.0.0", "repo/runner:v1.1.0"},
		})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		want := "dry-run\nwould prune: repo/runner:v1.0.0, repo/runner:v1.1.0\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("dry-run omits would prune line when empty", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, false, true, req, "", upgrade.Result{ExitCode: upgrade.ExitOK})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if stdout.String() != "dry-run\n" {
			t.Fatalf("stdout = %q, want %q", stdout.String(), "dry-run\n")
		}
	})

	t.Run("detach remains single-line helper id", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := emitUpgradeResult(&stdout, &stderr, false, false, req, "helper-container-42", upgrade.Result{
			ExitCode:     upgrade.ExitOK,
			PrunedImages: []string{"should-not-print"},
		})
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if stdout.String() != "helper-container-42\n" {
			t.Fatalf("stdout = %q, want %q", stdout.String(), "helper-container-42\n")
		}
	})
}

func TestCLIUpgradeDetachOptionBGuards(t *testing.T) {
	const oldImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	t.Run("pulls :latest target and launches helper with it when version is empty", func(t *testing.T) {
		fakeDocker := &fakeUpgradeDockerRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return sampleOrchestratorInspectWithConfigJSON(oldImageID, "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:latest", t.TempDir(), "/var/lib/ci-runners", "myproj_ci-runners-ctrl"), nil, nil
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
		code := runCLI([]string{"upgrade", "--detach"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}

		wantTarget := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:latest"
		pullIdx, runIdx := -1, -1
		for i, call := range fakeDocker.calls {
			if len(call) >= 3 && call[0] == "docker" && call[1] == "pull" && call[2] == wantTarget {
				pullIdx = i
			}
			if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
				runIdx = i
			}
		}
		if pullIdx < 0 {
			t.Fatalf("expected docker pull %s before run, got calls: %v", wantTarget, fakeDocker.calls)
		}
		if runIdx <= pullIdx {
			t.Fatalf("expected docker run after docker pull (pullIdx=%d runIdx=%d), calls: %v", pullIdx, runIdx, fakeDocker.calls)
		}
		joined := strings.Join(fakeDocker.calls[runIdx], " ")
		if !strings.Contains(joined, wantTarget+" _upgrade-helper --plan ") {
			t.Fatalf("expected helper launched with %s, got:\n%s", wantTarget, joined)
		}
	})

	t.Run("falls back to spec.Image without pull on --only runner", func(t *testing.T) {
		fakeDocker := &fakeUpgradeDockerRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return sampleOrchestratorInspectJSON(oldImageID, "myproj_ci-runners-ctrl", "/var/lib/ci-runners"), nil, nil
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
		code := runCLI([]string{"upgrade", "--detach", "--only", "runner", "--version", "v1.5.0"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}

		var runCall []string
		for _, call := range fakeDocker.calls {
			if len(call) >= 2 && call[0] == "docker" && call[1] == "pull" {
				t.Fatalf("unexpected docker pull on --only runner: %v", fakeDocker.calls)
			}
			if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
				runCall = call
			}
		}
		if len(runCall) == 0 || !strings.Contains(strings.Join(runCall, " "), oldImageID+" _upgrade-helper --plan ") {
			t.Fatalf("expected helper launched with oldImageID %s, got: %v", oldImageID, runCall)
		}
	})

	t.Run("falls back to spec.Image without pull on --dry-run", func(t *testing.T) {
		fakeDocker := &fakeUpgradeDockerRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return sampleOrchestratorInspectJSON(oldImageID, "myproj_ci-runners-ctrl", "/var/lib/ci-runners"), nil, nil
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
		code := runCLI([]string{"upgrade", "--detach", "--dry-run", "--version", "v1.5.0"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}

		var runCall []string
		for _, call := range fakeDocker.calls {
			if len(call) >= 2 && call[0] == "docker" && call[1] == "pull" {
				t.Fatalf("unexpected docker pull on --dry-run: %v", fakeDocker.calls)
			}
			if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
				runCall = call
			}
		}
		if len(runCall) == 0 || !strings.Contains(strings.Join(runCall, " "), oldImageID+" _upgrade-helper --plan ") {
			t.Fatalf("expected helper launched with oldImageID %s, got: %v", oldImageID, runCall)
		}
	})

	t.Run("falls back to spec.Image without pull when ConfigImage is empty", func(t *testing.T) {
		fakeDocker := &fakeUpgradeDockerRunner{
			fn: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
				if len(args) >= 2 && args[0] == "inspect" && args[1] == "ci-runners" {
					return sampleOrchestratorInspectWithConfigJSON(oldImageID, "", t.TempDir(), "/var/lib/ci-runners", "myproj_ci-runners-ctrl"), nil, nil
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
		if code != upgrade.ExitOK {
			t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
		}

		var runCall []string
		for _, call := range fakeDocker.calls {
			if len(call) >= 2 && call[0] == "docker" && call[1] == "pull" {
				t.Fatalf("unexpected docker pull when ConfigImage empty: %v", fakeDocker.calls)
			}
			if len(call) >= 2 && call[0] == "docker" && call[1] == "run" {
				runCall = call
			}
		}
		if len(runCall) == 0 || !strings.Contains(strings.Join(runCall, " "), oldImageID+" _upgrade-helper --plan ") {
			t.Fatalf("expected helper launched with oldImageID %s, got: %v", oldImageID, runCall)
		}
	})
}
