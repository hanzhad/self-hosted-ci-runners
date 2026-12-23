package upgrade

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseContainerInspectVolumesPortsAndInit(t *testing.T) {
	raw := `[
		{
			"Id": "cid-orch-456",
			"Name": "/ci-runners",
			"Image": "sha256:oldimageid",
			"Config": {
				"Image": "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.0",
				"Cmd": ["--control-addr", "0.0.0.0:47291"],
				"Entrypoint": ["/usr/local/bin/ci-runners"]
			},
			"HostConfig": {
				"RestartPolicy": {"Name": "unless-stopped"},
				"Init": true,
				"PortBindings": {
					"47291/tcp": [{"HostIp": "127.0.0.1", "HostPort": "47291"}],
					"80/tcp": [{"HostIp": "", "HostPort": "8080"}]
				}
			},
			"Mounts": [
				{
					"Type": "volume",
					"Name": "ci-runners_ci-registry-data",
					"Source": "/var/lib/docker/volumes/ci-runners_ci-registry-data/_data",
					"Destination": "/var/lib/registry",
					"RW": true
				},
				{
					"Type": "volume",
					"Name": "",
					"Source": "/var/lib/docker/volumes/anon123/_data",
					"Destination": "/var/lib/anon",
					"RW": true
				}
			],
			"NetworkSettings": {
				"Networks": {
					"ci_ctrl": {"IPAddress": "172.28.0.10", "IPAMConfig": {"IPv4Address": "172.28.0.10"}}
				}
			},
			"State": {"Running": true, "Restarting": false}
		}
	]`

	spec, err := ParseContainerInspect([]byte(raw))
	if err != nil {
		t.Fatalf("ParseContainerInspect returned error: %v", err)
	}
	if !spec.Init {
		t.Errorf("Init = false, want true")
	}

	b47291 := spec.PortBindings["47291/tcp"]
	if len(b47291) != 1 || b47291[0].HostIP != "127.0.0.1" || b47291[0].HostPort != "47291" {
		t.Errorf("PortBindings[47291/tcp] = %+v, want [{HostIP:127.0.0.1 HostPort:47291}]", b47291)
	}
	b80 := spec.PortBindings["80/tcp"]
	if len(b80) != 1 || b80[0].HostIP != "" || b80[0].HostPort != "8080" {
		t.Errorf("PortBindings[80/tcp] = %+v, want [{HostIP: HostPort:8080}]", b80)
	}

	named, ok := spec.FindMount("/var/lib/registry")
	if !ok || named.Type != "volume" || named.Name != "ci-runners_ci-registry-data" {
		t.Errorf("FindMount(/var/lib/registry) = (%+v, %v), want volume name ci-runners_ci-registry-data", named, ok)
	}
	anon, ok := spec.FindMount("/var/lib/anon")
	if !ok || anon.Type != "volume" || anon.Name != "" {
		t.Errorf("FindMount(/var/lib/anon) = (%+v, %v), want anonymous volume with empty Name", anon, ok)
	}
}

func TestBuildRecreateArgsVolumeNamesPortsAndInit(t *testing.T) {
	spec := ContainerSpec{
		Name: "ci-runners",
		Init: true,
		PortBindings: map[string][]PortBinding{
			"47291/tcp": {{HostIP: "127.0.0.1", HostPort: "47291"}},
			"47292/tcp": {{HostIP: "127.0.0.1", HostPort: ""}},
			"47293/tcp": {{HostIP: "::1", HostPort: "47293"}},
			"47294/tcp": {{HostIP: "::1", HostPort: ""}},
			"80/tcp":    {{HostPort: "8080"}},
			"9090/tcp":  {{}},
		},
		Mounts: []MountSpec{
			{
				Type:        "volume",
				Name:        "ci-runners_ci-registry-data",
				Source:      "/var/lib/docker/volumes/ci-runners_ci-registry-data/_data",
				Destination: "/var/lib/registry",
				RW:          true,
			},
			{
				Type:        "volume",
				Name:        "",
				Source:      "/var/lib/docker/volumes/anon123/_data",
				Destination: "/var/lib/anon",
				RW:          true,
			},
			{
				Type:        "volume",
				Name:        "",
				Source:      "fallback-vol",
				Destination: "/var/lib/fallback",
				RW:          true,
			},
		},
		Networks: []NetworkSpec{
			{Name: "ci_ctrl", StaticIPv4: "172.28.0.10"},
		},
	}

	args := buildRecreateArgs(spec, "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.1")
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"--mount type=volume,destination=/var/lib/registry,source=ci-runners_ci-registry-data",
		"--mount type=volume,destination=/var/lib/fallback,source=fallback-vol",
		"--init",
		"-p 127.0.0.1:47291:47291/tcp",
		"-p 127.0.0.1::47292/tcp",
		"-p [::1]:47293:47293/tcp",
		"-p [::1]::47294/tcp",
		"-p 8080:80/tcp",
		"-p 9090/tcp",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildRecreateArgs missing %q; got: %s", want, joined)
		}
	}

	if !slices.Contains(args, "type=volume,destination=/var/lib/anon") {
		t.Errorf("anonymous volume mount must omit source=; got: %s", joined)
	}
	if strings.Contains(joined, "/var/lib/docker/volumes/") || strings.Contains(joined, "_data") {
		t.Errorf("buildRecreateArgs must never emit host volume _data path; got: %s", joined)
	}
}

func TestReplaceContainerIncludesStderrAndRollsBack(t *testing.T) {
	t.Run("run failure includes stderr and rolls back", func(t *testing.T) {
		runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 1 && args[0] == "run" {
				return nil, []byte("invalid mount config for type \"volume\"\n"), errors.New("exit status 125")
			}
			return nil, nil, nil
		}}

		spec := ContainerSpec{
			Name: "ci-runners",
			Networks: []NetworkSpec{
				{Name: "ci_ctrl", StaticIPv4: "172.28.0.10"},
			},
		}
		var res Result
		err := replaceContainer(context.Background(), Options{
			Runner:        runner,
			HealthTimeout: 25 * time.Millisecond,
			PollInterval:  5 * time.Millisecond,
		}, spec, "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.5.1", func(context.Context) error {
			return nil
		}, &res)
		if err == nil {
			t.Fatal("expected error when docker run fails")
		}
		if !strings.Contains(err.Error(), `invalid mount config for type "volume"`) {
			t.Errorf("error %q missing docker stderr", err.Error())
		}
		if !res.RolledBack || res.RollbackFailed {
			t.Errorf("RolledBack=%v RollbackFailed=%v, want true/false", res.RolledBack, res.RollbackFailed)
		}
		if !runner.hasCallPrefix("docker rename ci-runners") {
			t.Errorf("expected rename before run")
		}
		if !runner.hasCallPrefix("docker start ci-runners") {
			t.Errorf("expected rollback start ci-runners")
		}
	})

	t.Run("rename failure includes stderr", func(t *testing.T) {
		runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 1 && args[0] == "rename" {
				return nil, []byte("conflict: backup name in use\n"), errors.New("exit status 1")
			}
			return nil, nil, nil
		}}

		var res Result
		err := replaceContainer(context.Background(), Options{
			Runner: runner,
		}, ContainerSpec{Name: "ci-runners"}, "img:v1.5.1", func(context.Context) error { return nil }, &res)
		if err == nil || !strings.Contains(err.Error(), "conflict: backup name in use") {
			t.Errorf("expected rename error with stderr, got: %v", err)
		}
	})

	t.Run("network connect failure includes stderr and rolls back", func(t *testing.T) {
		runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "network" && args[1] == "connect" {
				return nil, []byte("network ciegress0 not found\n"), errors.New("exit status 1")
			}
			return nil, nil, nil
		}}

		spec := ContainerSpec{
			Name: "ci-runners",
			Networks: []NetworkSpec{
				{Name: "ci_ctrl", StaticIPv4: "172.28.0.10"},
				{Name: "ciegress0"},
			},
		}
		var res Result
		err := replaceContainer(context.Background(), Options{
			Runner: runner,
		}, spec, "img:v1.5.1", func(context.Context) error { return nil }, &res)
		if err == nil || !strings.Contains(err.Error(), "network ciegress0 not found") {
			t.Errorf("expected network connect error with stderr, got: %v", err)
		}
		if !res.RolledBack {
			t.Errorf("expected RolledBack=true on network connect failure")
		}
	})

	t.Run("start failure includes stderr and rolls back", func(t *testing.T) {
		firstStart := true
		runner := &mockRunner{fn: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 1 && args[0] == "start" && firstStart {
				firstStart = false
				return nil, []byte("port 47291 already allocated\n"), errors.New("exit status 125")
			}
			return nil, nil, nil
		}}

		spec := ContainerSpec{
			Name: "ci-runners",
			Networks: []NetworkSpec{
				{Name: "ci_ctrl", StaticIPv4: "172.28.0.10"},
				{Name: "ciegress0"},
			},
		}
		var res Result
		err := replaceContainer(context.Background(), Options{
			Runner: runner,
		}, spec, "img:v1.5.1", func(context.Context) error { return nil }, &res)
		if err == nil || !strings.Contains(err.Error(), "port 47291 already allocated") {
			t.Errorf("expected start error with stderr, got: %v", err)
		}
		if !res.RolledBack {
			t.Errorf("expected RolledBack=true on start failure")
		}
	})
}
