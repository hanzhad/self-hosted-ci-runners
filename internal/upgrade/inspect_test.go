package upgrade

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
)

func TestParseContainerInspect(t *testing.T) {
	raw := `[
		{
			"Id": "cid-orch-123",
			"Name": "/ci-runners",
			"Image": "sha256:oldimageid111111111111111111111111111111111111111111111111111111",
			"Config": {
				"Image": "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.2.3",
				"Cmd": ["--config", "/config/config.yaml", "--control-addr", "0.0.0.0:47292"],
				"Entrypoint": ["/usr/local/bin/ci-runners", "daemon"],
				"User": "65532:65532",
				"Env": ["CI_RUNNER_IMAGE=ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.2.3", "FOO=bar"],
				"Labels": {
					"com.docker.compose.project": "ci-stack",
					"com.docker.compose.service": "orchestrator"
				}
			},
			"HostConfig": {
				"RestartPolicy": {"Name": "unless-stopped"},
				"Privileged": false,
				"CapAdd": ["NET_ADMIN"],
				"CapDrop": ["ALL"],
				"SecurityOpt": ["no-new-privileges:true"],
				"GroupAdd": ["999"],
				"ReadonlyRootfs": true,
				"Tmpfs": {"/tmp": "rw,noexec,nosuid"},
				"ExtraHosts": ["host.docker.internal:host-gateway"]
			},
			"Mounts": [
				{
					"Type": "bind",
					"Source": "/run/ci-runners",
					"Destination": "/run/ci-runners",
					"RW": true,
					"Mode": "rw"
				},
				{
					"Type": "bind",
					"Source": "/var/lib/ci-runners",
					"Destination": "/var/lib/ci-runners",
					"RW": true,
					"Mode": "rw"
				}
			],
			"NetworkSettings": {
				"Networks": {
					"ci-stack_ci-runners-ctrl": {
						"IPAddress": "172.28.0.10",
						"IPAMConfig": {
							"IPv4Address": "172.28.0.10"
						},
						"Aliases": ["orchestrator", "ci-runners"]
					},
					"ciegress0": {
						"IPAddress": "172.29.0.5",
						"IPAMConfig": {},
						"Aliases": ["ci-runners-egress"]
					}
				}
			},
			"State": {
				"Running": true,
				"Restarting": false
			}
		}
	]`

	spec, err := ParseContainerInspect([]byte(raw))
	if err != nil {
		t.Fatalf("ParseContainerInspect returned error: %v", err)
	}

	if spec.ID != "cid-orch-123" {
		t.Errorf("ID = %q, want %q", spec.ID, "cid-orch-123")
	}
	if spec.Name != "ci-runners" {
		t.Errorf("Name = %q, want %q", spec.Name, "ci-runners")
	}
	if spec.Image != "sha256:oldimageid111111111111111111111111111111111111111111111111111111" {
		t.Errorf("Image = %q, unexpected value", spec.Image)
	}
	if spec.User != "65532:65532" {
		t.Errorf("User = %q, want 65532:65532", spec.User)
	}
	if !slices.Equal(spec.Entrypoint, []string{"/usr/local/bin/ci-runners", "daemon"}) {
		t.Errorf("Entrypoint = %v", spec.Entrypoint)
	}
	if !slices.Equal(spec.Cmd, []string{"--config", "/config/config.yaml", "--control-addr", "0.0.0.0:47292"}) {
		t.Errorf("Cmd = %v", spec.Cmd)
	}
	if spec.ControlPort != 47292 {
		t.Errorf("ControlPort = %d, want 47292", spec.ControlPort)
	}
	if spec.Labels["com.docker.compose.project"] != "ci-stack" {
		t.Errorf("Labels missing com.docker.compose.project: %v", spec.Labels)
	}
	if spec.RestartPolicy != "unless-stopped" {
		t.Errorf("RestartPolicy = %q, want unless-stopped", spec.RestartPolicy)
	}
	if !slices.Equal(spec.GroupAdd, []string{"999"}) {
		t.Errorf("GroupAdd = %v, want [999]", spec.GroupAdd)
	}
	if !spec.ReadonlyRootfs {
		t.Errorf("ReadonlyRootfs = false, want true")
	}
	if !spec.Running || spec.Restarting {
		t.Errorf("State Running=%v Restarting=%v, want true/false", spec.Running, spec.Restarting)
	}

	ctrlNet, ok := spec.ControlNetwork()
	if !ok || ctrlNet != "ci-stack_ci-runners-ctrl" {
		t.Errorf("ControlNetwork() = (%q, %v), want (ci-stack_ci-runners-ctrl, true)", ctrlNet, ok)
	}

	// Verify --ip static IP is populated only from non-empty IPAMConfig.IPv4Address.
	foundStatic := false
	foundDynamicEmpty := false
	for _, n := range spec.Networks {
		if n.Name == "ci-stack_ci-runners-ctrl" {
			if n.StaticIPv4 != "172.28.0.10" {
				t.Errorf("ctrl StaticIPv4 = %q, want 172.28.0.10", n.StaticIPv4)
			}
			foundStatic = true
		}
		if n.Name == "ciegress0" {
			if n.StaticIPv4 != "" {
				t.Errorf("ciegress0 StaticIPv4 = %q, want empty (dynamic IP)", n.StaticIPv4)
			}
			if n.IPv4Address != "172.29.0.5" {
				t.Errorf("ciegress0 IPv4Address = %q, want 172.29.0.5", n.IPv4Address)
			}
			foundDynamicEmpty = true
		}
	}
	if !foundStatic || !foundDynamicEmpty {
		t.Errorf("expected both networks, got %+v", spec.Networks)
	}

	mnt, ok := spec.FindMount(RuntimeMountPath)
	if !ok || mnt.Type != "bind" || mnt.Source != "/run/ci-runners" || !mnt.RW {
		t.Errorf("FindMount(%q) = (%+v, %v)", RuntimeMountPath, mnt, ok)
	}
}

func TestPreflightRuntimeMount(t *testing.T) {
	bindSpec := ContainerSpec{
		Mounts: []MountSpec{
			{Type: "bind", Source: "/host/run/ci-runners", Destination: RuntimeMountPath, RW: true},
		},
	}
	tmpfsSpec := ContainerSpec{
		Mounts: []MountSpec{
			{Type: "tmpfs", Destination: RuntimeMountPath, RW: true},
		},
	}

	// Anonymous tmpfs fails closed unless --allow-pat-wipe.
	if err := PreflightRuntimeMount(tmpfsSpec, false, false, nil); err == nil {
		t.Fatal("expected error for anonymous tmpfs without allowPATWipe")
	}
	if err := PreflightRuntimeMount(tmpfsSpec, false, true, nil); err != nil {
		t.Fatalf("expected nil for anonymous tmpfs with allowPATWipe, got: %v", err)
	}

	// Bind mount checks Mount.Source on host and /run/ci-runners in container.
	var gotPath string
	var gotUID, gotGID uint32
	okVerify := func(path string, uid, gid uint32) error {
		gotPath, gotUID, gotGID = path, uid, gid
		return nil
	}
	if err := PreflightRuntimeMount(bindSpec, false, false, okVerify); err != nil {
		t.Fatalf("host bind preflight failed: %v", err)
	}
	if gotPath != "/host/run/ci-runners" || gotUID != RuntimeUID || gotGID != RuntimeGID {
		t.Errorf("host verify called with (%q, %d, %d)", gotPath, gotUID, gotGID)
	}
	if err := PreflightRuntimeMount(bindSpec, true, false, okVerify); err != nil {
		t.Fatalf("in-container bind preflight failed: %v", err)
	}
	if gotPath != RuntimeMountPath {
		t.Errorf("in-container verify path = %q, want %q", gotPath, RuntimeMountPath)
	}

	// Security errors from VerifyRuntimeTmpfs always fail closed even with allowPATWipe.
	for _, sentinel := range []error{
		auth.ErrNotTmpfs,
		auth.ErrBadOwnership,
		auth.ErrBadPermissions,
		auth.ErrSymlink,
	} {
		verify := func(string, uint32, uint32) error { return sentinel }
		err := PreflightRuntimeMount(bindSpec, false, true, verify)
		if !errors.Is(err, sentinel) {
			t.Errorf("expected error wrapping %v even with allowPATWipe=true, got: %v", sentinel, err)
		}
	}
}

func TestResolveRunnerImagePrecedence(t *testing.T) {
	const defaultImg = "ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest"

	// Tier 1: --runner-image flag beats config, env, and default.
	r1 := ResolveRunnerImage(
		[]string{"--runner-image", "example.com/runner:flag"},
		"example.com/runner:config",
		map[string]string{"CI_RUNNER_IMAGE": "example.com/runner:env"},
		defaultImg,
		"v2.0.0",
	)
	if r1.Image != "example.com/runner:flag" || r1.Source != "flag" {
		t.Errorf("tier 1 = %+v, want flag", r1)
	}
	if len(r1.Warnings) == 0 {
		t.Errorf("expected warning when --runner-image overrides --version")
	}

	// Tier 1b: --runner-image=value syntax.
	r1b := ResolveRunnerImage(
		[]string{"--runner-image=example.com/runner:eqflag"},
		"",
		nil,
		defaultImg,
		"",
	)
	if r1b.Image != "example.com/runner:eqflag" || r1b.Source != "flag" {
		t.Errorf("tier 1b = %+v, want eqflag", r1b)
	}

	// Tier 2: config.yaml beats env and default, warns when --version set.
	r2 := ResolveRunnerImage(
		nil,
		"example.com/runner:config",
		map[string]string{"CI_RUNNER_IMAGE": "example.com/runner:env"},
		defaultImg,
		"v2.0.0",
	)
	if r2.Image != "example.com/runner:config" || r2.Source != "config" {
		t.Errorf("tier 2 = %+v, want config", r2)
	}
	if len(r2.Warnings) == 0 {
		t.Errorf("expected warning when config runner_image overrides --version")
	}

	// Tier 3: CI_RUNNER_IMAGE env beats default.
	r3 := ResolveRunnerImage(
		nil,
		"",
		map[string]string{"CI_RUNNER_IMAGE": "example.com/runner:env"},
		defaultImg,
		"v2.0.0",
	)
	if r3.Image != "example.com/runner:env" || r3.Source != "env" {
		t.Errorf("tier 3 = %+v, want env", r3)
	}

	// Tier 4: default image.
	r4 := ResolveRunnerImage(nil, "", nil, defaultImg, "")
	if r4.Image != defaultImg || r4.Source != "default" {
		t.Errorf("tier 4 = %+v, want default", r4)
	}
}

func TestBuildHelperDockerArgs(t *testing.T) {
	planB64 := base64.StdEncoding.EncodeToString([]byte(`{"version":"v1.2.4"}`))
	spec := HelperSpec{
		Name:     "ci-runners-upgrade-helper-123",
		Image:    "sha256:oldimageid",
		User:     "65532:65532",
		GroupAdd: []string{"999"},
		Network:  "ci-stack_ci-runners-ctrl",
		Mounts: []MountSpec{
			{Type: "bind", Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock", RW: true},
			{Type: "bind", Source: "/var/lib/ci-runners", Destination: StateMountPath, RW: true},
		},
		PlanJSON: planB64,
		Labels:   map[string]string{"ci-runners.upgrade-helper": "true"},
	}

	args, err := BuildHelperDockerArgs(spec)
	if err != nil {
		t.Fatalf("BuildHelperDockerArgs returned error: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--detach",
		"--rm",
		"--name ci-runners-upgrade-helper-123",
		"--label ci-runners.upgrade-helper=true",
		"--user 65532:65532",
		"--group-add 999",
		"--network ci-stack_ci-runners-ctrl",
		"/var/run/docker.sock:/var/run/docker.sock",
		"/var/lib/ci-runners:/var/lib/ci-runners:rw",
		"sha256:oldimageid",
		"_upgrade-helper",
		"--plan " + planB64,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q; got: %s", want, joined)
		}
	}
	if strings.Contains(joined, RuntimeMountPath) {
		t.Errorf("helper args must NEVER mount %s; got: %s", RuntimeMountPath, joined)
	}

	// Attempting to mount /run/ci-runners into the detached helper must fail.
	badSpec := spec
	badSpec.Mounts = append(slices.Clone(spec.Mounts), MountSpec{
		Type:        "bind",
		Source:      RuntimeMountPath,
		Destination: RuntimeMountPath,
		RW:          true,
	})
	if _, err := BuildHelperDockerArgs(badSpec); err == nil {
		t.Fatal("expected error when helper spec mounts /run/ci-runners")
	}
}

func TestBuildHelperDockerArgsOverridesEntrypoint(t *testing.T) {
	planB64 := base64.StdEncoding.EncodeToString([]byte(`{"version":"v1.6.1"}`))
	spec := HelperSpec{
		Name:     "ci-runners-upgrade-helper-ep",
		Image:    "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:v1.6.1",
		User:     "65532:65532",
		GroupAdd: []string{"999"},
		Network:  "ci-stack_ci-runners-ctrl",
		Mounts: []MountSpec{
			{Type: "bind", Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock", RW: true},
			{Type: "bind", Source: "/var/lib/ci-runners", Destination: StateMountPath, RW: true},
		},
		PlanJSON: planB64,
		Labels:   map[string]string{"ci-runners.upgrade-helper": "true"},
	}

	args, err := BuildHelperDockerArgs(spec)
	if err != nil {
		t.Fatalf("BuildHelperDockerArgs returned error: %v", err)
	}
	wantSuffix := []string{"--entrypoint", "/usr/local/bin/ci-runners", spec.Image, "_upgrade-helper", "--plan", planB64}
	if len(args) < len(wantSuffix) || !slices.Equal(args[len(args)-len(wantSuffix):], wantSuffix) {
		t.Fatalf("args suffix = %v, want %v (full args: %v)", args[max(0, len(args)-len(wantSuffix)):], wantSuffix, args)
	}

	badSpec := spec
	badSpec.Mounts = append(slices.Clone(spec.Mounts), MountSpec{
		Type:        "bind",
		Source:      RuntimeMountPath,
		Destination: RuntimeMountPath,
		RW:          true,
	})
	if _, err := BuildHelperDockerArgs(badSpec); err == nil {
		t.Fatal("expected error when helper spec mounts /run/ci-runners")
	}
}

func TestParseContainerInspectAddrFlag(t *testing.T) {
	cases := []struct {
		name     string
		cmd      []string
		wantPort int
	}{
		{
			name:     "addr separate flag",
			cmd:      []string{"--", "/usr/local/bin/ci-runners", "daemon", "--addr", "0.0.0.0:47299"},
			wantPort: 47299,
		},
		{
			name:     "addr equals flag",
			cmd:      []string{"daemon", "--addr=0.0.0.0:47299"},
			wantPort: 47299,
		},
		{
			name:     "control-addr fallback",
			cmd:      []string{"daemon", "--control-addr", "0.0.0.0:47298"},
			wantPort: 47298,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmdJSON, err := json.Marshal(tc.cmd)
			if err != nil {
				t.Fatalf("marshal cmd: %v", err)
			}
			raw := `[{"Id":"cid-addr","Name":"/ci-runners","Image":"sha256:abc","Config":{"Cmd":` + string(cmdJSON) + `},"State":{"Running":true}}]`
			spec, err := ParseContainerInspect([]byte(raw))
			if err != nil {
				t.Fatalf("ParseContainerInspect returned error: %v", err)
			}
			if spec.ControlPort != tc.wantPort {
				t.Errorf("ControlPort = %d, want %d (cmd=%v)", spec.ControlPort, tc.wantPort, tc.cmd)
			}
		})
	}
}
