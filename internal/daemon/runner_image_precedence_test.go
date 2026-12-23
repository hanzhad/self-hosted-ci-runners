package daemon

import (
	"path/filepath"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

func TestFallbackRunnerImageAllowsConfigReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeTestConfigAtomically(t, cfgPath, "repos:\n  - org/app\n")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")

	fallback := "ghcr.io/org/runner:env-v1"
	d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{},
		WithFallbackRunnerImage(fallback),
		WithConfigReload(cfgPath),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	if got := d.effectiveRunnerImage(); got != fallback {
		t.Fatalf("initial effectiveRunnerImage() = %q, want %q", got, fallback)
	}

	writeTestConfigAtomically(t, cfgPath, "runner_image: ghcr.io/org/runner:cfg-v2\nrepos:\n  - org/app\n")
	d.maybeReloadConfig()
	if got := d.effectiveRunnerImage(); got != "ghcr.io/org/runner:cfg-v2" {
		t.Fatalf("reloaded effectiveRunnerImage() = %q, want cfg-v2", got)
	}

	writeTestConfigAtomically(t, cfgPath, "repos:\n  - org/app\n")
	d.maybeReloadConfig()
	if got := d.effectiveRunnerImage(); got != fallback {
		t.Fatalf("after clearing config runner_image, effectiveRunnerImage() = %q, want fallback %q", got, fallback)
	}
}

func TestVMProfileConfigRunnerImageIsNotPinned(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeTestConfigAtomically(t, cfgPath, "runtime_profile: tart\nrunner_image: ghcr.io/org/runner:vm-v1\nrepos:\n  - org/app\n")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")

	d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{},
		WithConfigReload(cfgPath),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	if d.runnerImagePinned {
		t.Fatalf("runnerImagePinned = true for VM profile config runner_image, want false")
	}
	if got := d.effectiveRunnerImage(); got != "ghcr.io/org/runner:vm-v1" {
		t.Fatalf("initial effectiveRunnerImage() = %q, want vm-v1", got)
	}

	writeTestConfigAtomically(t, cfgPath, "runtime_profile: tart\nrunner_image: ghcr.io/org/runner:vm-v2\nrepos:\n  - org/app\n")
	d.maybeReloadConfig()
	if got := d.effectiveRunnerImage(); got != "ghcr.io/org/runner:vm-v2" {
		t.Fatalf("reloaded effectiveRunnerImage() = %q, want vm-v2", got)
	}
}
