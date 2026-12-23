package upgrade

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBuildRecreateArgsPreservesTmpfs(t *testing.T) {
	spec := ContainerSpec{
		Name:           "ci-runners",
		ReadonlyRootfs: true,
		Tmpfs: map[string]string{
			"/tmp":     "rw,noexec,nosuid",
			"/var/tmp": "",
		},
		Mounts: []MountSpec{
			{Type: "tmpfs", Destination: RuntimeMountPath, RW: true},
			{Type: "bind", Source: "/var/lib/ci-runners", Destination: StateMountPath, RW: true},
		},
		Networks: []NetworkSpec{
			{Name: "ci-stack_ci-runners-ctrl", StaticIPv4: "172.28.0.10"},
		},
	}

	args := buildRecreateArgs(spec, "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.2.4")
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"--read-only",
		"--tmpfs /tmp:rw,noexec,nosuid",
		"--tmpfs /var/tmp",
		"--mount type=tmpfs,destination=/run/ci-runners",
		"-v /var/lib/ci-runners:/var/lib/ci-runners:rw",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildRecreateArgs missing %q; got: %s", want, joined)
		}
	}
	if args[0] != "run" {
		t.Errorf("single-network container should use docker run, got %q", args[0])
	}
}

func TestReplaceContainerPreservesAllNetworks(t *testing.T) {
	var calls []string
	runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil, nil, nil
	}}

	spec := ContainerSpec{
		Name: "ci-runners",
		Networks: []NetworkSpec{
			{Name: "ci-stack_ci-runners-ctrl", StaticIPv4: "172.28.0.10"},
			{Name: "ciegress0", IPv4Address: "172.29.0.5"},
		},
	}
	var res Result
	err := replaceContainer(context.Background(), Options{
		Runner:        runner,
		HealthTimeout: 50 * time.Millisecond,
		PollInterval:  5 * time.Millisecond,
	}, spec, "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.2.4", func(context.Context) error {
		return nil
	}, &res)
	if err != nil {
		t.Fatalf("replaceContainer failed: %v", err)
	}

	createIdx := slices.IndexFunc(calls, func(s string) bool {
		return strings.HasPrefix(s, "docker create ") &&
			strings.Contains(s, "--network ci-stack_ci-runners-ctrl --ip 172.28.0.10")
	})
	connectIdx := slices.IndexFunc(calls, func(s string) bool {
		return s == "docker network connect ciegress0 ci-runners"
	})
	startIdx := slices.IndexFunc(calls, func(s string) bool {
		return s == "docker start ci-runners"
	})
	if createIdx < 0 || connectIdx < 0 || startIdx < 0 {
		t.Fatalf("expected create, network connect, and start calls; got:\n%s", strings.Join(calls, "\n"))
	}
	if !(createIdx < connectIdx && connectIdx < startIdx) {
		t.Errorf("expected order create (%d) < connect (%d) < start (%d)", createIdx, connectIdx, startIdx)
	}
}
