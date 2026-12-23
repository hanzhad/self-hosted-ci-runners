package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
