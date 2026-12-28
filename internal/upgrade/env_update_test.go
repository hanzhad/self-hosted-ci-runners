package upgrade

import (
	"slices"
	"testing"
)

func hasEnvArg(args []string, kv string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-e" && args[i+1] == kv {
			return true
		}
	}
	return false
}

func TestRecreateOrchestratorSpecUpdatesEnvSource(t *testing.T) {
	oldRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.5.0"
	newRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.6.3"
	oldOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0"
	newOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.6.3"

	spec := ContainerSpec{
		Name: "ci-runners",
		Env: []string{
			"FOO=bar",
			"CI_RUNNER_IMAGE=" + oldRunner,
			"CI_ORCHESTRATOR_IMAGE=" + oldOrch,
		},
	}
	origEnv := slices.Clone(spec.Env)

	got := recreateOrchestratorSpec(spec, true, "env", newRunner, newOrch, "v1.6.3")

	wantEnv := []string{
		"FOO=bar",
		"CI_RUNNER_IMAGE=" + newRunner,
		"CI_ORCHESTRATOR_IMAGE=" + newOrch,
	}
	if !slices.Equal(got.Env, wantEnv) {
		t.Errorf("got Env %v, want %v", got.Env, wantEnv)
	}
	if !slices.Equal(spec.Env, origEnv) {
		t.Errorf("input spec.Env mutated: got %v, want %v", spec.Env, origEnv)
	}
}

func TestRecreateOrchestratorSpecAppendsDefaultRunnerImage(t *testing.T) {
	newRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.6.3"
	oldOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0"
	newOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.6.3"

	spec := ContainerSpec{
		Name: "ci-runners",
		Env: []string{
			"FOO=bar",
			"CI_ORCHESTRATOR_IMAGE=" + oldOrch,
		},
	}
	origEnv := slices.Clone(spec.Env)

	got := recreateOrchestratorSpec(spec, true, "default", newRunner, newOrch, "v1.6.3")

	wantEnv := []string{
		"FOO=bar",
		"CI_ORCHESTRATOR_IMAGE=" + newOrch,
		"CI_RUNNER_IMAGE=" + newRunner,
	}
	if !slices.Equal(got.Env, wantEnv) {
		t.Errorf("got Env %v, want %v", got.Env, wantEnv)
	}
	if !slices.Equal(spec.Env, origEnv) {
		t.Errorf("input spec.Env mutated: got %v, want %v", spec.Env, origEnv)
	}
}

func TestRecreateOrchestratorSpecLeavesRunnerImageWhenInactive(t *testing.T) {
	oldRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.5.0"
	newRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.6.3"
	oldOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0"
	newOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.6.3"

	spec := ContainerSpec{
		Name: "ci-runners",
		Env: []string{
			"CI_RUNNER_IMAGE=" + oldRunner,
			"CI_ORCHESTRATOR_IMAGE=" + oldOrch,
			"KEEP=yes",
		},
	}
	origEnv := slices.Clone(spec.Env)

	got := recreateOrchestratorSpec(spec, false, "env", newRunner, newOrch, "v1.6.3")

	wantEnv := []string{
		"CI_RUNNER_IMAGE=" + oldRunner,
		"CI_ORCHESTRATOR_IMAGE=" + newOrch,
		"KEEP=yes",
	}
	if !slices.Equal(got.Env, wantEnv) {
		t.Errorf("got Env %v, want %v", got.Env, wantEnv)
	}
	if !slices.Equal(spec.Env, origEnv) {
		t.Errorf("input spec.Env mutated: got %v, want %v", spec.Env, origEnv)
	}
}

func TestRecreateOrchestratorSpecLeavesRunnerImageForConfigAndFlag(t *testing.T) {
	oldRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.5.0"
	newRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.6.3"
	oldOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0"
	newOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.6.3"

	for _, source := range []string{"config", "flag"} {
		t.Run(source, func(t *testing.T) {
			spec := ContainerSpec{
				Name: "ci-runners",
				Env: []string{
					"CI_RUNNER_IMAGE=" + oldRunner,
					"CI_ORCHESTRATOR_IMAGE=" + oldOrch,
					"FOO=bar",
				},
			}
			origEnv := slices.Clone(spec.Env)

			got := recreateOrchestratorSpec(spec, true, source, newRunner, newOrch, "v1.6.3")

			wantEnv := []string{
				"CI_RUNNER_IMAGE=" + oldRunner,
				"CI_ORCHESTRATOR_IMAGE=" + newOrch,
				"FOO=bar",
			}
			if !slices.Equal(got.Env, wantEnv) {
				t.Errorf("source=%s: got Env %v, want %v", source, got.Env, wantEnv)
			}
			if !slices.Equal(spec.Env, origEnv) {
				t.Errorf("source=%s: input spec.Env mutated: got %v, want %v", source, spec.Env, origEnv)
			}
		})
	}
}

func TestRecreateOrchestratorSpecBuildRecreateArgs(t *testing.T) {
	oldRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.5.0"
	newRunner := "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.6.3"
	oldOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0"
	newOrch := "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.6.3"

	spec := ContainerSpec{
		Name: "ci-runners",
		Env: []string{
			"FOO=bar",
			"CI_RUNNER_IMAGE=" + oldRunner,
			"CI_ORCHESTRATOR_IMAGE=" + oldOrch,
		},
		Networks: []NetworkSpec{
			{Name: "ci-stack_ci-runners-ctrl", StaticIPv4: "172.28.0.10"},
		},
	}

	updated := recreateOrchestratorSpec(spec, true, "env", newRunner, newOrch, "v1.6.3")
	args := buildRecreateArgs(updated, newOrch)

	if !hasEnvArg(args, "CI_RUNNER_IMAGE="+newRunner) {
		t.Errorf("buildRecreateArgs missing -e CI_RUNNER_IMAGE=%s; got args: %v", newRunner, args)
	}
	if !hasEnvArg(args, "CI_ORCHESTRATOR_IMAGE="+newOrch) {
		t.Errorf("buildRecreateArgs missing -e CI_ORCHESTRATOR_IMAGE=%s; got args: %v", newOrch, args)
	}
	if hasEnvArg(args, "CI_RUNNER_IMAGE="+oldRunner) {
		t.Errorf("buildRecreateArgs retained stale -e CI_RUNNER_IMAGE=%s; got args: %v", oldRunner, args)
	}
	if hasEnvArg(args, "CI_ORCHESTRATOR_IMAGE="+oldOrch) {
		t.Errorf("buildRecreateArgs retained stale -e CI_ORCHESTRATOR_IMAGE=%s; got args: %v", oldOrch, args)
	}
}
