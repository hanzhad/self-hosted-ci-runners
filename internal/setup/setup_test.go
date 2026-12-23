package setup

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

type fakeFileInfo struct {
	name string
	dir  bool
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string { return f.name }
func (f fakeFileInfo) Size() int64  { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode {
	if f.mode != 0 {
		return f.mode
	}
	return 0o660
}
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

type fakeFS struct {
	files   map[string]string
	stats   map[string]os.FileInfo
	openErr map[string]error
}

func newReadyFakeFS() *fakeFS {
	return &fakeFS{
		files: map[string]string{
			DefaultWSLConfPath: "[boot]\nsystemd=true\n",
			DefaultDockerDaemonJSONPath: `{
  "runtimes": {
    "kata": {
      "runtimeType": "io.containerd.kata-rs.v2"
    }
  }
}`,
			DefaultKataConfigPaths[0]: `
[hypervisor.dragonball]
default_maxmemory = 0
default_maxvcpus = 0
`,
			"/proc/modules": "xt_physdev 16384 1 - Live 0x0000000000000000\n",
		},
		stats: map[string]os.FileInfo{
			DefaultKVMPath:           fakeFileInfo{name: "kvm"},
			"/sys/module/xt_physdev": fakeFileInfo{name: "xt_physdev", dir: true},
		},
		openErr: map[string]error{},
	}
}

func (f *fakeFS) ReadFile(path string) ([]byte, error) {
	if s, ok := f.files[path]; ok {
		return []byte(s), nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeFS) Stat(path string) (os.FileInfo, error) {
	if info, ok := f.stats[path]; ok {
		return info, nil
	}
	if _, ok := f.files[path]; ok {
		return fakeFileInfo{name: path}, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeFS) OpenRW(path string) error {
	if err, ok := f.openErr[path]; ok {
		return err
	}
	if _, ok := f.stats[path]; ok {
		return nil
	}
	return os.ErrNotExist
}

func readyRunner(_ context.Context, name string, args ...string) ([]byte, error) {
	switch name {
	case "docker":
		return []byte("iptables\n"), nil
	case "systemctl":
		return []byte("inactive\n"), errors.New("exit status 3")
	case "schtasks.exe":
		return []byte("TaskName: ci-runner keepalive\nStatus: Ready\n"), nil
	default:
		return nil, errors.New("unexpected command: " + name + " " + strings.Join(args, " "))
	}
}

func findCheck(t *testing.T, r Report, name string) CheckResult {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q not found in report %+v", name, r)
	return CheckResult{}
}

func TestRunAllReadyWSL(t *testing.T) {
	r := Run(context.Background(), Options{
		VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
		GOOS:               "linux",
		FS:                 newReadyFakeFS(),
		RunCmd:             readyRunner,
		IsWSL:              func() bool { return true },
	})
	if !r.OK {
		t.Fatalf("expected OK=true, got report: %+v", r)
	}
	for _, c := range r.Checks {
		if c.Status != StatusPass {
			t.Fatalf("expected pass for %s, got %s (%s)", c.Name, c.Status, c.Detail)
		}
	}

	var buf bytes.Buffer
	FormatReport(&buf, r)
	if !strings.Contains(buf.String(), "overall: READY") {
		t.Fatalf("expected READY in formatted report, got:\n%s", buf.String())
	}
}

func TestRunNonWSLSkipsKeepaliveTask(t *testing.T) {
	r := Run(context.Background(), Options{
		VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
		GOOS:               "linux",
		RuntimeProfile:     config.RuntimeKataDragonball,
		FS:                 newReadyFakeFS(),
		RunCmd:             readyRunner,
		IsWSL:              func() bool { return false },
	})
	if !r.OK {
		t.Fatalf("expected OK=true on non-WSL host, got %+v", r)
	}
	if w := findCheck(t, r, "wsl_systemd"); w.Status != StatusSkip {
		t.Fatalf("expected skip for wsl_systemd on non-WSL, got %s", w.Status)
	}
	c := findCheck(t, r, "windows_keepalive_task")
	if c.Status != StatusSkip {
		t.Fatalf("expected skip on non-WSL, got %s", c.Status)
	}
	if !strings.Contains(c.Remediation, "install-tasks.ps1") {
		t.Fatalf("expected install-tasks.ps1 remediation hint, got %q", c.Remediation)
	}
}

func TestRunKVMFailures(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		fsys := newReadyFakeFS()
		delete(fsys.stats, DefaultKVMPath)
		r := Run(context.Background(), Options{GOOS: "linux", RuntimeProfile: config.RuntimeKataDragonball, FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
		if r.OK {
			t.Fatal("expected OK=false when /dev/kvm is missing")
		}
		c := findCheck(t, r, "kvm")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "not found") {
			t.Fatalf("unexpected kvm check: %+v", c)
		}
	})

	t.Run("permission_denied", func(t *testing.T) {
		fsys := newReadyFakeFS()
		fsys.openErr[DefaultKVMPath] = os.ErrPermission
		r := Run(context.Background(), Options{GOOS: "linux", RuntimeProfile: config.RuntimeKataDragonball, FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
		if r.OK {
			t.Fatal("expected OK=false when /dev/kvm is not rw")
		}
		c := findCheck(t, r, "kvm")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "not readable and writable") {
			t.Fatalf("unexpected kvm check: %+v", c)
		}
	})
}

func TestRunWSLConfChecks(t *testing.T) {
	fsys := newReadyFakeFS()
	fsys.files[DefaultWSLConfPath] = "[automount]\nsystemd=true\n[boot]\nsystemd=false\n"
	r := Run(context.Background(), Options{GOOS: "linux", FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return true }})
	if r.OK {
		t.Fatal("expected OK=false when [boot] systemd=false")
	}
	c := findCheck(t, r, "wsl_systemd")
	if c.Status != StatusFail {
		t.Fatalf("expected fail for wsl_systemd, got %+v", c)
	}

	fsys.files[DefaultWSLConfPath] = "[boot]\nsystemd = true # enabled\n"
	r = Run(context.Background(), Options{GOOS: "linux", FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return true }})
	c = findCheck(t, r, "wsl_systemd")
	if c.Status != StatusPass {
		t.Fatalf("expected pass for inline-commented systemd=true, got %+v", c)
	}
}

func TestRunDockerDaemonJSONChecks(t *testing.T) {
	fsys := newReadyFakeFS()
	fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"runc":{"path":"/usr/bin/runc"}}}`
	r := Run(context.Background(), Options{GOOS: "linux", RuntimeProfile: config.RuntimeKataDragonball, FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	if r.OK {
		t.Fatal("expected OK=false when kata runtime is absent")
	}
	c := findCheck(t, r, "docker_kata_runtime")
	if c.Status != StatusFail {
		t.Fatalf("expected fail for docker_kata_runtime, got %+v", c)
	}

	// Runtime keyed directly on shim name should also pass.
	fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"io.containerd.kata-rs.v2":{}}}`
	r = Run(context.Background(), Options{GOOS: "linux", RuntimeProfile: config.RuntimeKataDragonball, FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	c = findCheck(t, r, "docker_kata_runtime")
	if c.Status != StatusPass {
		t.Fatalf("expected pass when shim name is key, got %+v", c)
	}
}

func TestRunKataDragonballConfigChecks(t *testing.T) {
	fsys := newReadyFakeFS()
	fsys.files[DefaultKataConfigPaths[0]] = `
[hypervisor.qemu]
default_maxmemory = 0
default_maxvcpus = 0

[hypervisor.dragonball]
default_maxmemory = 4096
default_maxvcpus = 0
`
	r := Run(context.Background(), Options{GOOS: "linux", RuntimeProfile: config.RuntimeKataDragonball, FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	if r.OK {
		t.Fatal("expected OK=false when default_maxmemory != 0")
	}
	c := findCheck(t, r, "kata_dragonball_config")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "default_maxmemory=4096") {
		t.Fatalf("unexpected kata_dragonball_config check: %+v", c)
	}
}

func TestRunFirewallPrereqChecks(t *testing.T) {
	t.Run("nftables_blocked", func(t *testing.T) {
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   newReadyFakeFS(),
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "docker" {
					return []byte("nftables\n"), nil
				}
				return readyRunner(ctx, name, args...)
			},
			IsWSL: func() bool { return false },
		})
		if r.OK {
			t.Fatal("expected OK=false for nftables backend")
		}
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "nftables") {
			t.Fatalf("unexpected firewall check: %+v", c)
		}
	})

	t.Run("ufw_active_blocked", func(t *testing.T) {
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   newReadyFakeFS(),
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "systemctl" && len(args) >= 2 && args[1] == "ufw" {
					return []byte("active\n"), nil
				}
				return readyRunner(ctx, name, args...)
			},
			IsWSL: func() bool { return false },
		})
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "ufw") {
			t.Fatalf("unexpected firewall check: %+v", c)
		}
	})

	t.Run("missing_xt_physdev_blocked", func(t *testing.T) {
		fsys := newReadyFakeFS()
		delete(fsys.stats, "/sys/module/xt_physdev")
		fsys.files["/proc/modules"] = "overlay 16384 1 - Live 0x0\n"
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   fsys,
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "modprobe" {
					return []byte("modprobe: FATAL: Module xt_physdev not found"), errors.New("exit status 1")
				}
				return readyRunner(ctx, name, args...)
			},
			IsWSL: func() bool { return false },
		})
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "xt_physdev") {
			t.Fatalf("unexpected firewall check: %+v", c)
		}
	})

	t.Run("xt_physdev_usr_sbin_modprobe_fallback", func(t *testing.T) {
		fsys := newReadyFakeFS()
		delete(fsys.stats, "/sys/module/xt_physdev")
		fsys.files["/proc/modules"] = "overlay 16384 1 - Live 0x0\n"
		var modprobeCalls []string
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   fsys,
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				switch name {
				case "modprobe":
					modprobeCalls = append(modprobeCalls, name)
					return nil, errors.New("exec: \"modprobe\": executable file not found in $PATH")
				case "/usr/sbin/modprobe":
					modprobeCalls = append(modprobeCalls, name)
					if len(args) != 2 || args[0] != "--dry-run" || args[1] != "xt_physdev" {
						t.Fatalf("unexpected args for %s: %v", name, args)
					}
					return nil, nil
				case "/sbin/modprobe":
					modprobeCalls = append(modprobeCalls, name)
					return nil, nil
				default:
					return readyRunner(ctx, name, args...)
				}
			},
			IsWSL: func() bool { return false },
		})
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusPass {
			t.Fatalf("expected firewall_prereqs pass via /usr/sbin/modprobe, got: %+v", c)
		}
		if got := strings.Join(modprobeCalls, ","); got != "modprobe,/usr/sbin/modprobe" {
			t.Fatalf("expected modprobe then /usr/sbin/modprobe (without /sbin/modprobe), got: %v", modprobeCalls)
		}
	})

	t.Run("xt_physdev_sbin_modprobe_fallback", func(t *testing.T) {
		fsys := newReadyFakeFS()
		delete(fsys.stats, "/sys/module/xt_physdev")
		fsys.files["/proc/modules"] = "overlay 16384 1 - Live 0x0\n"
		var modprobeCalls []string
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   fsys,
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				switch name {
				case "modprobe", "/usr/sbin/modprobe":
					modprobeCalls = append(modprobeCalls, name)
					return nil, errors.New("not found")
				case "/sbin/modprobe":
					modprobeCalls = append(modprobeCalls, name)
					if len(args) != 2 || args[0] != "--dry-run" || args[1] != "xt_physdev" {
						t.Fatalf("unexpected args for %s: %v", name, args)
					}
					return nil, nil
				default:
					return readyRunner(ctx, name, args...)
				}
			},
			IsWSL: func() bool { return false },
		})
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusPass {
			t.Fatalf("expected firewall_prereqs pass via /sbin/modprobe, got: %+v", c)
		}
		if got := strings.Join(modprobeCalls, ","); got != "modprobe,/usr/sbin/modprobe,/sbin/modprobe" {
			t.Fatalf("expected modprobe, /usr/sbin/modprobe, /sbin/modprobe in order, got: %v", modprobeCalls)
		}
	})

	t.Run("xt_physdev_all_modprobe_paths_fail", func(t *testing.T) {
		fsys := newReadyFakeFS()
		delete(fsys.stats, "/sys/module/xt_physdev")
		fsys.files["/proc/modules"] = "overlay 16384 1 - Live 0x0\n"
		var modprobeCalls []string
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   fsys,
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				switch name {
				case "modprobe", "/usr/sbin/modprobe", "/sbin/modprobe":
					modprobeCalls = append(modprobeCalls, name)
					return []byte("modprobe: FATAL: Module xt_physdev not found"), errors.New("exit status 1")
				default:
					return readyRunner(ctx, name, args...)
				}
			},
			IsWSL: func() bool { return false },
		})
		if r.OK {
			t.Fatal("expected OK=false when all modprobe paths fail")
		}
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "xt_physdev") {
			t.Fatalf("expected firewall_prereqs fail with xt_physdev detail, got: %+v", c)
		}
		if got := strings.Join(modprobeCalls, ","); got != "modprobe,/usr/sbin/modprobe,/sbin/modprobe" {
			t.Fatalf("expected all three modprobe paths tried in order, got: %v", modprobeCalls)
		}
	})
}

func TestRunWindowsKeepaliveTaskMissingOnWSL(t *testing.T) {
	r := Run(context.Background(), Options{
		GOOS: "linux",
		FS:   newReadyFakeFS(),
		RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "schtasks.exe" {
				return []byte("ERROR: The system cannot find the file specified."), errors.New("exit status 1")
			}
			return readyRunner(ctx, name, args...)
		},
		IsWSL: func() bool { return true },
	})
	if r.OK {
		t.Fatal("expected OK=false when keepalive task is missing on WSL")
	}
	c := findCheck(t, r, "windows_keepalive_task")
	if c.Status != StatusFail || !strings.Contains(c.Remediation, "install-tasks.ps1") {
		t.Fatalf("unexpected keepalive check: %+v", c)
	}

	var buf bytes.Buffer
	FormatReport(&buf, r)
	if !strings.Contains(buf.String(), "overall: NOT READY") || !strings.Contains(buf.String(), "remediation:") {
		t.Fatalf("expected NOT READY and remediation in formatted report:\n%s", buf.String())
	}
}

func newReadySysboxFS() *fakeFS {
	return &fakeFS{
		files: map[string]string{
			"/proc/sys/kernel/osrelease": "6.8.0-45-generic\n",
			DefaultDockerDaemonJSONPath: `{
  "runtimes": {
    "sysbox-runc": {
      "path": "/usr/bin/sysbox-runc"
    }
  }
}`,
			"/proc/modules": "xt_physdev 16384 1 - Live 0x0000000000000000\n",
		},
		stats: map[string]os.FileInfo{
			"/var/lib/docker":        fakeFileInfo{name: "docker", dir: true, mode: 0o755},
			"/var/lib":               fakeFileInfo{name: "lib", dir: true, mode: 0o755},
			"/":                      fakeFileInfo{name: "/", dir: true, mode: 0o755},
			"/sys/module/xt_physdev": fakeFileInfo{name: "xt_physdev", dir: true},
		},
		openErr: map[string]error{},
	}
}

func readySysboxRunner(_ context.Context, name string, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	switch name {
	case "docker":
		switch {
		case strings.Contains(joined, "DockerRootDir"):
			return []byte("/var/lib/docker\n"), nil
		case strings.Contains(joined, ".Runtimes"):
			return []byte("{}\n"), nil
		default:
			return []byte("iptables\n"), nil
		}
	case "sysbox-runc":
		return []byte("sysbox-runc version 0.7.2\ncommit: abc123\n"), nil
	case "stat", "findmnt":
		return []byte("ext4\n"), nil
	case "xfs_info":
		return []byte("meta-data=/dev/sda1 isize=512 agcount=4, agsize=6553600 blks\nnaming   =version 2 bsize=4096 ascii-ci=0, ftype=1\n"), nil
	case "systemctl":
		return []byte("inactive\n"), errors.New("exit status 3")
	default:
		return nil, errors.New("unexpected command: " + name + " " + joined)
	}
}

func TestRunInvalidProfileAndUnsupportedGOOS(t *testing.T) {
	r := Run(context.Background(), Options{
		GOOS:           "linux",
		RuntimeProfile: config.RuntimeProfile("podman"),
		FS:             newReadyFakeFS(),
		RunCmd:         readyRunner,
		IsWSL:          func() bool { return false },
	})
	if r.OK {
		t.Fatal("expected OK=false for invalid runtime profile")
	}
	c := findCheck(t, r, "runtime_profile")
	if c.Status != StatusFail {
		t.Fatalf("expected runtime_profile fail, got %+v", c)
	}

	rWin := Run(context.Background(), Options{
		GOOS:   "windows",
		FS:     newReadyFakeFS(),
		RunCmd: readyRunner,
		IsWSL:  func() bool { return false },
	})
	if rWin.OK {
		t.Fatal("expected OK=false for unsupported GOOS windows")
	}
	h := findCheck(t, rWin, "host_os")
	if h.Status != StatusFail {
		t.Fatalf("expected host_os fail, got %+v", h)
	}
	if w := findCheck(t, rWin, "wsl_systemd"); w.Status != StatusSkip {
		t.Fatalf("expected wsl_systemd skip on windows, got %+v", w)
	}
	if k := findCheck(t, rWin, "windows_keepalive_task"); k.Status != StatusSkip {
		t.Fatalf("expected windows_keepalive_task skip on windows, got %+v", k)
	}
}

func TestRunLinuxKataVZProfile(t *testing.T) {
	fsys := newReadyFakeFS()
	delete(fsys.files, DefaultKataConfigPaths[0])
	fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"kata-vz":{"runtimeType":"io.containerd.kata.v2"}}}`

	r := Run(context.Background(), Options{
		VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
		GOOS:               "linux",
		RuntimeProfile:     config.RuntimeKataVZ,
		FS:                 fsys,
		RunCmd:             readyRunner,
		IsWSL:              func() bool { return false },
	})
	if !r.OK {
		t.Fatalf("expected OK=true for ready linux kata-vz, got %+v", r)
	}
	if c := findCheck(t, r, "wsl_systemd"); c.Status != StatusSkip {
		t.Fatalf("expected wsl_systemd skip, got %+v", c)
	}
	if c := findCheck(t, r, "windows_keepalive_task"); c.Status != StatusSkip {
		t.Fatalf("expected windows_keepalive_task skip, got %+v", c)
	}
	if c := findCheck(t, r, "kvm"); c.Status != StatusPass {
		t.Fatalf("expected kvm pass, got %+v", c)
	}
	if c := findCheck(t, r, "docker_kata_runtime"); c.Status != StatusPass {
		t.Fatalf("expected docker_kata_runtime pass, got %+v", c)
	}
	if c := findCheck(t, r, "firewall_prereqs"); c.Status != StatusPass {
		t.Fatalf("expected firewall_prereqs pass, got %+v", c)
	}

	// Dragonball shim alone must fail kata-vz runtime check.
	fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"kata":{"runtimeType":"io.containerd.kata-rs.v2"}}}`
	rFail := Run(context.Background(), Options{
		GOOS:           "linux",
		RuntimeProfile: config.RuntimeKataVZ,
		FS:             fsys,
		RunCmd:         readyRunner,
		IsWSL:          func() bool { return false },
	})
	if rFail.OK {
		t.Fatal("expected OK=false when kata-vz runtime is missing")
	}
	if c := findCheck(t, rFail, "docker_kata_runtime"); c.Status != StatusFail {
		t.Fatalf("expected docker_kata_runtime fail, got %+v", c)
	}
}

func TestRunLinuxSysboxAllReadyNonWSL(t *testing.T) {
	t.Setenv("PIN_VAULT_WRAP", "")
	r := Run(context.Background(), Options{
		VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
		GOOS:               "linux",
		RuntimeProfile:     config.RuntimeSysbox,
		FS:                 newReadySysboxFS(),
		RunCmd:             readySysboxRunner,
		IsWSL:              func() bool { return false },
	})
	if !r.OK {
		t.Fatalf("expected OK=true for ready linux sysbox, got %+v", r)
	}
	for _, skipName := range []string{"kvm", "wsl_systemd", "windows_keepalive_task"} {
		if c := findCheck(t, r, skipName); c.Status != StatusSkip {
			t.Fatalf("expected %s skip, got %+v", skipName, c)
		}
	}
	for _, passName := range []string{"linux_kernel", "sysbox_version", "docker_sysbox_runtime", "docker_fs_ftype", "firewall_prereqs"} {
		if c := findCheck(t, r, passName); c.Status != StatusPass {
			t.Fatalf("expected %s pass, got %+v", passName, c)
		}
	}
	if c := findCheck(t, r, "pin_vault_wrap"); c.Status != StatusInfo {
		t.Fatalf("expected pin_vault_wrap info when empty, got %+v", c)
	}
}

func TestRunLinuxSysboxKernelVersionChecks(t *testing.T) {
	cases := []struct {
		name       string
		osrelease  string
		unameOut   string
		wantStatus Status
	}{
		{name: "exact_6_3_0", osrelease: "6.3.0\n", wantStatus: StatusPass},
		{name: "newer_6_12_0", osrelease: "6.12.0-1-amd64\n", wantStatus: StatusPass},
		{name: "major_7_0_0", osrelease: "7.0.0\n", wantStatus: StatusPass},
		{name: "old_5_15_0", osrelease: "5.15.0-100-generic\n", wantStatus: StatusFail},
		{name: "old_6_2_1", osrelease: "6.2.1\n", wantStatus: StatusFail},
		{name: "uname_fallback_pass", unameOut: "6.6.10-cloud\n", wantStatus: StatusPass},
		{name: "uname_fallback_fail", unameOut: "6.1.18\n", wantStatus: StatusFail},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIN_VAULT_WRAP", "")
			fsys := newReadySysboxFS()
			if tc.osrelease != "" {
				fsys.files["/proc/sys/kernel/osrelease"] = tc.osrelease
			} else {
				delete(fsys.files, "/proc/sys/kernel/osrelease")
			}
			r := Run(context.Background(), Options{
				GOOS:           "linux",
				RuntimeProfile: config.RuntimeSysbox,
				FS:             fsys,
				RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if name == "uname" {
						return []byte(tc.unameOut), nil
					}
					return readySysboxRunner(ctx, name, args...)
				},
				IsWSL: func() bool { return false },
			})
			c := findCheck(t, r, "linux_kernel")
			if c.Status != tc.wantStatus {
				t.Fatalf("linux_kernel status = %s, want %s (%s)", c.Status, tc.wantStatus, c.Detail)
			}
			if tc.wantStatus == StatusFail && r.OK {
				t.Fatal("expected Report.OK=false when linux_kernel fails")
			}
		})
	}
}

func TestRunLinuxSysboxVersionChecks(t *testing.T) {
	cases := []struct {
		name       string
		out        string
		err        error
		wantStatus Status
	}{
		{name: "exact_0_7_2", out: "sysbox-runc version 0.7.2\n", wantStatus: StatusPass},
		{name: "newer_0_8_0", out: "sysbox-runc version 0.8.0\n", wantStatus: StatusPass},
		{name: "old_0_6_4", out: "sysbox-runc version 0.6.4\n", wantStatus: StatusFail},
		{name: "old_0_7_1", out: "sysbox-runc version 0.7.1\n", wantStatus: StatusFail},
		{name: "missing_binary", err: errors.New("executable file not found"), wantStatus: StatusFail},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIN_VAULT_WRAP", "")
			r := Run(context.Background(), Options{
				GOOS:           "linux",
				RuntimeProfile: config.RuntimeSysbox,
				FS:             newReadySysboxFS(),
				RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if name == "sysbox-runc" {
						return []byte(tc.out), tc.err
					}
					return readySysboxRunner(ctx, name, args...)
				},
				IsWSL: func() bool { return false },
			})
			c := findCheck(t, r, "sysbox_version")
			if c.Status != tc.wantStatus {
				t.Fatalf("sysbox_version status = %s, want %s (%s)", c.Status, tc.wantStatus, c.Detail)
			}
		})
	}
}

func TestRunLinuxSysboxDockerRuntimeChecks(t *testing.T) {
	t.Run("fallback_to_docker_info", func(t *testing.T) {
		t.Setenv("PIN_VAULT_WRAP", "")
		fsys := newReadySysboxFS()
		fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"runc":{}}}`
		r := Run(context.Background(), Options{
			GOOS:           "linux",
			RuntimeProfile: config.RuntimeSysbox,
			FS:             fsys,
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "docker" && strings.Contains(strings.Join(args, " "), ".Runtimes") {
					return []byte(`{"sysbox-runc":{"path":"/usr/bin/sysbox-runc"}}`), nil
				}
				return readySysboxRunner(ctx, name, args...)
			},
			IsWSL: func() bool { return false },
		})
		if c := findCheck(t, r, "docker_sysbox_runtime"); c.Status != StatusPass {
			t.Fatalf("expected docker_sysbox_runtime pass via docker info, got %+v", c)
		}
	})

	t.Run("missing_in_both", func(t *testing.T) {
		t.Setenv("PIN_VAULT_WRAP", "")
		fsys := newReadySysboxFS()
		fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"runc":{}}}`
		r := Run(context.Background(), Options{
			GOOS:           "linux",
			RuntimeProfile: config.RuntimeSysbox,
			FS:             fsys,
			RunCmd:         readySysboxRunner,
			IsWSL:          func() bool { return false },
		})
		if r.OK {
			t.Fatal("expected OK=false when sysbox-runc runtime is missing")
		}
		if c := findCheck(t, r, "docker_sysbox_runtime"); c.Status != StatusFail {
			t.Fatalf("expected docker_sysbox_runtime fail, got %+v", c)
		}
	})
}

func TestRunLinuxSysboxDockerFSFtypeChecks(t *testing.T) {
	cases := []struct {
		name       string
		fsType     string
		xfsOut     string
		xfsErr     error
		wantStatus Status
		wantHint   string
	}{
		{name: "ext4", fsType: "ext4", wantStatus: StatusPass},
		{name: "btrfs", fsType: "btrfs", wantStatus: StatusPass},
		{name: "zfs", fsType: "zfs", wantStatus: StatusPass},
		{
			name:       "xfs_ftype_1",
			fsType:     "xfs",
			xfsOut:     "meta-data=/dev/nvme0n1p1 isize=512\nnaming   =version 2 bsize=4096 ascii-ci=0, ftype=1\n",
			wantStatus: StatusPass,
		},
		{
			name:       "xfs_ftype_0",
			fsType:     "xfs",
			xfsOut:     "meta-data=/dev/nvme0n1p1 isize=512\nnaming   =version 2 bsize=4096 ascii-ci=0, ftype=0\n",
			wantStatus: StatusFail,
			wantHint:   "mkfs.xfs -n ftype=1",
		},
		{
			name:       "xfs_missing_xfs_info",
			fsType:     "xfs",
			xfsErr:     errors.New("executable file not found"),
			wantStatus: StatusFail,
			wantHint:   "xfsprogs",
		},
		{name: "unsupported_nfs", fsType: "nfs", wantStatus: StatusFail},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIN_VAULT_WRAP", "")
			fsys := newReadySysboxFS()
			delete(fsys.stats, "/var/lib/docker")
			var probedDir string

			r := Run(context.Background(), Options{
				GOOS:           "linux",
				RuntimeProfile: config.RuntimeSysbox,
				DockerDataRoot: "/var/lib/docker/missing/subdir",
				FS:             fsys,
				RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
					switch name {
					case "stat", "findmnt":
						if len(args) > 0 {
							probedDir = args[len(args)-1]
						}
						return []byte(tc.fsType + "\n"), nil
					case "xfs_info":
						return []byte(tc.xfsOut), tc.xfsErr
					default:
						return readySysboxRunner(ctx, name, args...)
					}
				},
				IsWSL: func() bool { return false },
			})
			if probedDir != "/var/lib" {
				t.Fatalf("probed ancestor dir = %q, want /var/lib", probedDir)
			}
			c := findCheck(t, r, "docker_fs_ftype")
			if c.Status != tc.wantStatus {
				t.Fatalf("docker_fs_ftype status = %s, want %s (%s)", c.Status, tc.wantStatus, c.Detail)
			}
			if tc.wantHint != "" && !strings.Contains(c.Remediation+" "+c.Detail, tc.wantHint) {
				t.Fatalf("expected hint %q in %+v", tc.wantHint, c)
			}
		})
	}
}

func TestRunLinuxSysboxPinVaultWrapChecks(t *testing.T) {
	cases := []struct {
		name       string
		pinWrap    string
		envWrap    string
		wantStatus Status
		wantOK     bool
	}{
		{name: "empty_info", wantStatus: StatusInfo, wantOK: true},
		{name: "executable_file_pass", pinWrap: "/usr/local/bin/pin-vault-wrap", wantStatus: StatusPass, wantOK: true},
		{name: "env_executable_pass", envWrap: "/usr/local/bin/pin-vault-wrap", wantStatus: StatusPass, wantOK: true},
		{name: "directory_fail", pinWrap: "/usr/local/bin", wantStatus: StatusFail, wantOK: false},
		{name: "missing_fail", pinWrap: "/usr/local/bin/missing-wrap", wantStatus: StatusFail, wantOK: false},
		{name: "non_executable_fail", pinWrap: "/usr/local/bin/nonexec-wrap", wantStatus: StatusFail, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIN_VAULT_WRAP", tc.envWrap)
			fsys := newReadySysboxFS()
			fsys.stats["/usr/local/bin"] = fakeFileInfo{name: "bin", dir: true, mode: 0o755}
			fsys.stats["/usr/local/bin/pin-vault-wrap"] = fakeFileInfo{name: "pin-vault-wrap", mode: 0o755}
			fsys.stats["/usr/local/bin/nonexec-wrap"] = fakeFileInfo{name: "nonexec-wrap", mode: 0o644}

			r := Run(context.Background(), Options{
				VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
				GOOS:               "linux",
				RuntimeProfile:     config.RuntimeSysbox,
				PinVaultWrap:       tc.pinWrap,
				FS:                 fsys,
				RunCmd:             readySysboxRunner,
				IsWSL:              func() bool { return false },
			})
			c := findCheck(t, r, "pin_vault_wrap")
			if c.Status != tc.wantStatus {
				t.Fatalf("pin_vault_wrap status = %s, want %s (%s)", c.Status, tc.wantStatus, c.Detail)
			}
			if r.OK != tc.wantOK {
				t.Fatalf("Report.OK = %v, want %v", r.OK, tc.wantOK)
			}
		})
	}
}

func findDirectEgressCheck(r Report) (CheckResult, bool) {
	for _, c := range r.Checks {
		if c.Name == "direct_egress_firewall" {
			return c, true
		}
	}
	return CheckResult{}, false
}

func isIPv4FirewallCmd(name string) bool {
	switch name {
	case "iptables", "/usr/sbin/iptables", "/sbin/iptables",
		"iptables-save", "/usr/sbin/iptables-save", "/sbin/iptables-save":
		return true
	default:
		return false
	}
}

func isIPv6FirewallCmd(name string) bool {
	switch name {
	case "ip6tables", "/usr/sbin/ip6tables", "/sbin/ip6tables",
		"ip6tables-save", "/usr/sbin/ip6tables-save", "/sbin/ip6tables-save":
		return true
	default:
		return false
	}
}

func directFirewallRunner(base CommandRunner, serviceActive, includeIPv4Direct, includeIPv6Direct, failFirewallCmds, directNetworkExists bool) CommandRunner {
	const (
		ipv4InputAllowlist = "-N CI-RUNNERS-INPUT\n-A CI-RUNNERS-INPUT -i cipod-+ -j DROP\n-A CI-RUNNERS-INPUT -i ciegress0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A CI-RUNNERS-INPUT -i ciegress0 -j DROP\n-A CI-RUNNERS-INPUT -j RETURN\n"
		ipv4InputDirect    = "-N CI-RUNNERS-INPUT\n-A CI-RUNNERS-INPUT -i cipod-+ -j DROP\n-A CI-RUNNERS-INPUT -i ciegress0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A CI-RUNNERS-INPUT -i ciegress0 -j DROP\n-A CI-RUNNERS-INPUT -i cidirect0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A CI-RUNNERS-INPUT -i cidirect0 -j DROP\n-A CI-RUNNERS-INPUT -j RETURN\n"
		ipv4UserAllowlist  = "-N DOCKER-USER\n-A DOCKER-USER -i cipod-+ -m physdev --physdev-is-bridged -j RETURN\n-A DOCKER-USER -i cipod-+ -j DROP\n-A DOCKER-USER -o cipod-+ -j DROP\n-A DOCKER-USER -j RETURN\n"
		ipv4UserDirect     = "-N DOCKER-USER\n-A DOCKER-USER -i cipod-+ -m physdev --physdev-is-bridged -j RETURN\n-A DOCKER-USER -i cipod-+ -j DROP\n-A DOCKER-USER -o cipod-+ -j DROP\n-A DOCKER-USER -i cidirect0 -m addrtype --dst-type LOCAL -j DROP\n-A DOCKER-USER -i cidirect0 -d 10.0.0.0/8 -j DROP\n-A DOCKER-USER -i cidirect0 -d 172.16.0.0/12 -j DROP\n-A DOCKER-USER -i cidirect0 -d 192.168.0.0/16 -j DROP\n-A DOCKER-USER -i cidirect0 -d 100.64.0.0/10 -j DROP\n-A DOCKER-USER -i cidirect0 -d 169.254.0.0/16 -j DROP\n-A DOCKER-USER -i cidirect0 -d 127.0.0.0/8 -j DROP\n-A DOCKER-USER -i cidirect0 -d 224.0.0.0/4 -j DROP\n-A DOCKER-USER -i cidirect0 -o eth0 -j RETURN\n-A DOCKER-USER -i cidirect0 -j DROP\n-A DOCKER-USER -j RETURN\n"

		ipv6InputAllowlist = "-N CI-RUNNERS-INPUT\n-A CI-RUNNERS-INPUT -i cipod-+ -j DROP\n-A CI-RUNNERS-INPUT -i ciegress0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A CI-RUNNERS-INPUT -i ciegress0 -j DROP\n-A CI-RUNNERS-INPUT -j RETURN\n"
		ipv6InputDirect    = "-N CI-RUNNERS-INPUT\n-A CI-RUNNERS-INPUT -i cipod-+ -j DROP\n-A CI-RUNNERS-INPUT -i ciegress0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A CI-RUNNERS-INPUT -i ciegress0 -j DROP\n-A CI-RUNNERS-INPUT -i cidirect0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n-A CI-RUNNERS-INPUT -i cidirect0 -j DROP\n-A CI-RUNNERS-INPUT -j RETURN\n"
		ipv6UserAllowlist  = "-N DOCKER-USER\n-A DOCKER-USER -i cipod-+ -j DROP\n-A DOCKER-USER -o cipod-+ -j DROP\n-A DOCKER-USER -j RETURN\n"
		ipv6UserDirect     = "-N DOCKER-USER\n-A DOCKER-USER -i cipod-+ -j DROP\n-A DOCKER-USER -o cipod-+ -j DROP\n-A DOCKER-USER -i cidirect0 -m addrtype --dst-type LOCAL -j DROP\n-A DOCKER-USER -i cidirect0 -d fc00::/7 -j DROP\n-A DOCKER-USER -i cidirect0 -d fe80::/10 -j DROP\n-A DOCKER-USER -i cidirect0 -d ::1/128 -j DROP\n-A DOCKER-USER -i cidirect0 -d ff00::/8 -j DROP\n-A DOCKER-USER -i cidirect0 -j DROP\n-A DOCKER-USER -j RETURN\n"
	)

	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if name == "docker" && len(args) == 3 && args[0] == "network" && args[1] == "inspect" && args[2] == "cidirect0" {
			if directNetworkExists {
				return []byte("[]\n"), nil
			}
			return []byte("Error: No such network: cidirect0"), errors.New("exit status 1")
		}
		if name == "systemctl" && strings.Contains(joined, "ci-runners-firewall") {
			if serviceActive {
				return []byte("active\n"), nil
			}
			return []byte("inactive\n"), errors.New("exit status 3")
		}
		if isIPv4FirewallCmd(name) {
			if failFirewallCmds {
				return []byte("iptables: Permission denied"), errors.New("exit status 4")
			}
			inChain, userChain := ipv4InputAllowlist, ipv4UserAllowlist
			if includeIPv4Direct {
				inChain, userChain = ipv4InputDirect, ipv4UserDirect
			}
			switch {
			case strings.Contains(joined, "CI-RUNNERS-INPUT"):
				return []byte(inChain), nil
			case strings.Contains(joined, "DOCKER-USER"):
				return []byte(userChain), nil
			default:
				return []byte("*filter\n" + inChain + userChain + "COMMIT\n"), nil
			}
		}
		if isIPv6FirewallCmd(name) {
			if failFirewallCmds {
				return []byte("ip6tables: Permission denied"), errors.New("exit status 4")
			}
			inChain, userChain := ipv6InputAllowlist, ipv6UserAllowlist
			if includeIPv6Direct {
				inChain, userChain = ipv6InputDirect, ipv6UserDirect
			}
			switch {
			case strings.Contains(joined, "CI-RUNNERS-INPUT"):
				return []byte(inChain), nil
			case strings.Contains(joined, "DOCKER-USER"):
				return []byte(userChain), nil
			default:
				return []byte("*filter\n" + inChain + userChain + "COMMIT\n"), nil
			}
		}
		return base(ctx, name, args...)
	}
}

func TestRunDirectEgressFirewallChecks(t *testing.T) {
	allowlistCfg := config.DefaultConfig()
	globalDirectCfg := config.DefaultConfig()
	globalDirectCfg.EgressMode = config.EgressModeDirect

	perRepoDirectCfg, err := config.Parse([]byte("egress_mode: allowlist\nrepo_egress_modes:\n  hanzhad/self-hosted-ci-runners: direct\n"))
	if err != nil {
		t.Fatalf("config.Parse(per-repo direct) error = %v", err)
	}

	t.Run("allowlist_only_does_not_require_cidirect0", func(t *testing.T) {
		r := Run(context.Background(), Options{
			VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
			GOOS:               "linux",
			RuntimeProfile:     config.RuntimeKataDragonball,
			Config:             &allowlistCfg,
			FS:                 newReadyFakeFS(),
			RunCmd:             readyRunner,
			IsWSL:              func() bool { return false },
		})
		if !r.OK {
			t.Fatalf("expected OK=true for allowlist-only config, got %+v", r)
		}
		if c, ok := findDirectEgressCheck(r); ok {
			t.Fatalf("expected no direct_egress_firewall check for allowlist-only config, got %+v", c)
		}
	})

	profiles := []struct {
		name    string
		profile config.RuntimeProfile
		newFS   func() *fakeFS
		baseRun CommandRunner
		cfg     config.Config
	}{
		{
			name:    "kata_global_direct",
			profile: config.RuntimeKataDragonball,
			newFS:   newReadyFakeFS,
			baseRun: readyRunner,
			cfg:     globalDirectCfg,
		},
		{
			name:    "kata_per_repo_direct",
			profile: config.RuntimeKataDragonball,
			newFS:   newReadyFakeFS,
			baseRun: readyRunner,
			cfg:     perRepoDirectCfg,
		},
		{
			name:    "sysbox_global_direct",
			profile: config.RuntimeSysbox,
			newFS:   newReadySysboxFS,
			baseRun: readySysboxRunner,
			cfg:     globalDirectCfg,
		},
		{
			name:    "sysbox_per_repo_direct",
			profile: config.RuntimeSysbox,
			newFS:   newReadySysboxFS,
			baseRun: readySysboxRunner,
			cfg:     perRepoDirectCfg,
		},
	}

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			t.Setenv("PIN_VAULT_WRAP", "")
			cfgCopy := p.cfg

			t.Run("firewall_commands_fail", func(t *testing.T) {
				r := Run(context.Background(), Options{
					GOOS:           "linux",
					RuntimeProfile: p.profile,
					Config:         &cfgCopy,
					FS:             p.newFS(),
					RunCmd:         directFirewallRunner(p.baseRun, false, false, false, true, true),
					IsWSL:          func() bool { return false },
				})
				if r.OK {
					t.Fatalf("expected OK=false when firewall commands fail, got %+v", r)
				}
				c, ok := findDirectEgressCheck(r)
				if !ok || c.Status != StatusFail {
					t.Fatalf("expected failing check mentioning cidirect0/direct, got %+v", r.Checks)
				}
				if !strings.Contains(c.Remediation, "ci-runners setup --install-firewall") {
					t.Fatalf("expected remediation with 'ci-runners setup --install-firewall', got %q", c.Remediation)
				}
			})

			t.Run("missing_cidirect0_rules", func(t *testing.T) {
				r := Run(context.Background(), Options{
					GOOS:           "linux",
					RuntimeProfile: p.profile,
					Config:         &cfgCopy,
					FS:             p.newFS(),
					RunCmd:         directFirewallRunner(p.baseRun, true, false, false, false, true),
					IsWSL:          func() bool { return false },
				})
				if r.OK {
					t.Fatalf("expected OK=false when cidirect0 rules are missing, got %+v", r)
				}
				c, ok := findDirectEgressCheck(r)
				if !ok || c.Status != StatusFail {
					t.Fatalf("expected failing check mentioning cidirect0/direct, got %+v", r.Checks)
				}
				if !strings.Contains(c.Remediation, "ci-runners setup --install-firewall") {
					t.Fatalf("expected remediation with 'ci-runners setup --install-firewall', got %q", c.Remediation)
				}
			})

			t.Run("missing_ipv6_cidirect0_rules", func(t *testing.T) {
				r := Run(context.Background(), Options{
					GOOS:           "linux",
					RuntimeProfile: p.profile,
					Config:         &cfgCopy,
					FS:             p.newFS(),
					RunCmd:         directFirewallRunner(p.baseRun, true, true, false, false, true),
					IsWSL:          func() bool { return false },
				})
				if r.OK {
					t.Fatalf("expected OK=false when IPv6 cidirect0 rules are missing, got %+v", r)
				}
				c, ok := findDirectEgressCheck(r)
				if !ok || c.Status != StatusFail {
					t.Fatalf("expected failing check mentioning cidirect0/direct, got %+v", r.Checks)
				}
				if !strings.Contains(c.Remediation, "ci-runners setup --install-firewall") {
					t.Fatalf("expected remediation with 'ci-runners setup --install-firewall', got %q", c.Remediation)
				}
			})

			t.Run("missing_cidirect0_network", func(t *testing.T) {
				r := Run(context.Background(), Options{
					GOOS:           "linux",
					RuntimeProfile: p.profile,
					Config:         &cfgCopy,
					FS:             p.newFS(),
					RunCmd:         directFirewallRunner(p.baseRun, true, true, true, false, false),
					IsWSL:          func() bool { return false },
				})
				if r.OK {
					t.Fatalf("expected OK=false when cidirect0 Docker network is missing, got %+v", r)
				}
				c, ok := findDirectEgressCheck(r)
				if !ok || c.Status != StatusFail || !strings.Contains(c.Detail, "cidirect0") {
					t.Fatalf("expected failing direct_egress_firewall check mentioning cidirect0, got %+v", r.Checks)
				}
				if !strings.Contains(c.Remediation, "sudo ci-runners setup --install-firewall") {
					t.Fatalf("expected remediation with 'sudo ci-runners setup --install-firewall', got %q", c.Remediation)
				}
			})

			t.Run("all_direct_firewall_rules_present", func(t *testing.T) {
				r := Run(context.Background(), Options{
					VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
					GOOS:               "linux",
					RuntimeProfile:     p.profile,
					Config:             &cfgCopy,
					FS:                 p.newFS(),
					RunCmd:             directFirewallRunner(p.baseRun, true, true, true, false, true),
					IsWSL:              func() bool { return false },
				})
				if !r.OK {
					t.Fatalf("expected OK=true when ci-runners-firewall.service is active, IPv4/IPv6 cidirect0 rules exist, and cidirect0 network exists, got %+v", r)
				}
				c, ok := findDirectEgressCheck(r)
				if !ok || c.Status != StatusPass {
					t.Fatalf("expected passing check mentioning cidirect0/direct, got %+v", r.Checks)
				}
			})
		})
	}
}

func TestRunVMProfilesTartQEMUHyperV(t *testing.T) {
	t.Run("invalid_profile_remediation_lists_vm_profiles", func(t *testing.T) {
		r := Run(context.Background(), Options{
			GOOS:           "linux",
			RuntimeProfile: config.RuntimeProfile("unknown"),
			FS:             newReadyFakeFS(),
			RunCmd:         readyRunner,
		})
		c := findCheck(t, r, "runtime_profile")
		for _, want := range []string{"tart", "qemu", "hyperv"} {
			if !strings.Contains(c.Remediation, want) {
				t.Fatalf("expected %q in runtime_profile remediation %q", want, c.Remediation)
			}
		}
	})

	t.Run("tart_ready_and_failures", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.RuntimeProfile = config.RuntimeTart
		cfg.VM.BaseImage = "ghcr.io/cirruslabs/macos-sequoia-base:latest"

		readyTart := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "sysctl" && len(args) == 2 && args[1] == "kern.hv_support" {
				return []byte("1\n"), nil
			}
			if (name == "tart" || name == "/opt/tart") && len(args) == 1 && args[0] == "--version" {
				return []byte("tart 2.22.0\n"), nil
			}
			return nil, errors.New("unexpected command: " + name)
		}

		r := Run(context.Background(), Options{
			GOOS:        "darwin",
			GOARCH:      "arm64",
			Config:      &cfg,
			RunCmd:      readyTart,
			IsContainer: func() ContainerInfo { return ContainerInfo{} },
		})
		if !r.OK {
			t.Fatalf("expected OK=true for ready tart, got %+v", r)
		}
		for _, checkName := range []string{"host_arch", "kern_hv_support", "tart_cli", "vm_base_image"} {
			if c := findCheck(t, r, checkName); c.Status != StatusPass {
				t.Fatalf("%s status = %s, want pass (%+v)", checkName, c.Status, c)
			}
		}

		// Binary override honored.
		cfgBin := cfg
		cfgBin.VM.Binary = "/opt/tart"
		if rBin := Run(context.Background(), Options{GOOS: "darwin", GOARCH: "arm64", Config: &cfgBin, RunCmd: readyTart, IsContainer: func() ContainerInfo { return ContainerInfo{} }}); !rBin.OK {
			t.Fatalf("expected OK=true with vm.binary override, got %+v", rBin)
		}

		// Wrong OS fails host_os.
		if rLinux := Run(context.Background(), Options{GOOS: "linux", GOARCH: "arm64", Config: &cfg, RunCmd: readyTart, IsContainer: func() ContainerInfo { return ContainerInfo{} }}); rLinux.OK || findCheck(t, rLinux, "host_os").Status != StatusFail {
			t.Fatalf("expected host_os fail on linux for tart, got %+v", rLinux)
		}
		// Wrong arch fails host_arch.
		if rAMD := Run(context.Background(), Options{GOOS: "darwin", GOARCH: "amd64", Config: &cfg, RunCmd: readyTart, IsContainer: func() ContainerInfo { return ContainerInfo{} }}); rAMD.OK || findCheck(t, rAMD, "host_arch").Status != StatusFail {
			t.Fatalf("expected host_arch fail on amd64 for tart, got %+v", rAMD)
		}
		// kern.hv_support != 1 fails.
		if rHV := Run(context.Background(), Options{GOOS: "darwin", GOARCH: "arm64", Config: &cfg, IsContainer: func() ContainerInfo { return ContainerInfo{} }, RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "sysctl" {
				return []byte("0\n"), nil
			}
			return readyTart(ctx, name, args...)
		}}); rHV.OK || findCheck(t, rHV, "kern_hv_support").Status != StatusFail {
			t.Fatalf("expected kern_hv_support fail, got %+v", rHV)
		}
		// Missing tart binary fails.
		if rCLI := Run(context.Background(), Options{GOOS: "darwin", GOARCH: "arm64", Config: &cfg, IsContainer: func() ContainerInfo { return ContainerInfo{} }, RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "tart" {
				return nil, errors.New("not found")
			}
			return readyTart(ctx, name, args...)
		}}); rCLI.OK || findCheck(t, rCLI, "tart_cli").Status != StatusFail {
			t.Fatalf("expected tart_cli fail, got %+v", rCLI)
		}
		// Empty vm.base_image fails closed (both Config: nil and BaseImage: "").
		if rNilCfg := Run(context.Background(), Options{GOOS: "darwin", GOARCH: "arm64", RuntimeProfile: config.RuntimeTart, RunCmd: readyTart, IsContainer: func() ContainerInfo { return ContainerInfo{} }}); rNilCfg.OK || findCheck(t, rNilCfg, "vm_base_image").Status != StatusFail {
			t.Fatalf("expected vm_base_image fail when Config is nil, got %+v", rNilCfg)
		}
	})

	t.Run("qemu_ready_and_failures", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.RuntimeProfile = config.RuntimeQEMU
		cfg.VM.BaseImage = "/var/lib/ci-runners/win11.qcow2"
		fsys := newReadyFakeFS()

		readyQEMU := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if (name == "qemu-img" || name == "qemu-system-x86_64" || name == "qemu-system-aarch64") && len(args) == 1 && args[0] == "--version" {
				return []byte(name + " 8.2.0\n"), nil
			}
			return nil, errors.New("unexpected command: " + name)
		}

		for _, arch := range []string{"amd64", "arm64"} {
			r := Run(context.Background(), Options{
				GOOS:   "linux",
				GOARCH: arch,
				FS:     fsys,
				Config: &cfg,
				RunCmd: readyQEMU,
			})
			if !r.OK {
				t.Fatalf("expected OK=true for qemu/%s, got %+v", arch, r)
			}
			for _, checkName := range []string{"kvm", "qemu_img", "qemu_system", "vm_base_image"} {
				if c := findCheck(t, r, checkName); c.Status != StatusPass {
					t.Fatalf("qemu/%s %s = %s, want pass", arch, checkName, c.Status)
				}
			}
		}

		// Wrong OS fails host_os.
		if rMac := Run(context.Background(), Options{GOOS: "darwin", GOARCH: "arm64", FS: fsys, Config: &cfg, RunCmd: readyQEMU}); rMac.OK || findCheck(t, rMac, "host_os").Status != StatusFail {
			t.Fatalf("expected host_os fail on darwin for qemu, got %+v", rMac)
		}
		// Missing /dev/kvm fails kvm check.
		noKVM := newReadyFakeFS()
		delete(noKVM.stats, DefaultKVMPath)
		if rKVM := Run(context.Background(), Options{GOOS: "linux", GOARCH: "amd64", FS: noKVM, Config: &cfg, RunCmd: readyQEMU}); rKVM.OK || findCheck(t, rKVM, "kvm").Status != StatusFail {
			t.Fatalf("expected kvm fail, got %+v", rKVM)
		}
		// Missing qemu-img fails.
		if rImg := Run(context.Background(), Options{GOOS: "linux", GOARCH: "amd64", FS: fsys, Config: &cfg, RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "qemu-img" {
				return nil, errors.New("not found")
			}
			return readyQEMU(ctx, name, args...)
		}}); rImg.OK || findCheck(t, rImg, "qemu_img").Status != StatusFail {
			t.Fatalf("expected qemu_img fail, got %+v", rImg)
		}
		// Empty vm.base_image fails closed.
		emptyImg := cfg
		emptyImg.VM.BaseImage = ""
		if rBase := Run(context.Background(), Options{GOOS: "linux", GOARCH: "amd64", FS: fsys, Config: &emptyImg, RunCmd: readyQEMU}); rBase.OK || findCheck(t, rBase, "vm_base_image").Status != StatusFail {
			t.Fatalf("expected vm_base_image fail, got %+v", rBase)
		}
	})

	t.Run("hyperv_ready_and_failures", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.RuntimeProfile = config.RuntimeHyperV
		cfg.VM.BaseImage = `C:\VMs\win11-base.vhdx`

		readyHV := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "powershell.exe" && strings.Contains(strings.Join(args, " "), "Get-VMHost") {
				return []byte(""), nil
			}
			return nil, errors.New("unexpected command: " + name)
		}

		r := Run(context.Background(), Options{
			GOOS:        "windows",
			GOARCH:      "amd64",
			Config:      &cfg,
			RunCmd:      readyHV,
			IsContainer: func() ContainerInfo { return ContainerInfo{} },
		})
		if !r.OK {
			t.Fatalf("expected OK=true for ready hyperv, got %+v", r)
		}
		for _, checkName := range []string{"hyperv_host", "vm_base_image"} {
			if c := findCheck(t, r, checkName); c.Status != StatusPass {
				t.Fatalf("%s status = %s, want pass", checkName, c.Status)
			}
		}

		if rLinux := Run(context.Background(), Options{GOOS: "linux", Config: &cfg, RunCmd: readyHV, IsContainer: func() ContainerInfo { return ContainerInfo{} }}); rLinux.OK || findCheck(t, rLinux, "host_os").Status != StatusFail {
			t.Fatalf("expected host_os fail on linux for hyperv, got %+v", rLinux)
		}
		if rPS := Run(context.Background(), Options{GOOS: "windows", Config: &cfg, IsContainer: func() ContainerInfo { return ContainerInfo{} }, RunCmd: func(context.Context, string, ...string) ([]byte, error) {
			return []byte("Hyper-V role not installed"), errors.New("exit status 1")
		}}); rPS.OK || findCheck(t, rPS, "hyperv_host").Status != StatusFail {
			t.Fatalf("expected hyperv_host fail, got %+v", rPS)
		}
		emptyImg := cfg
		emptyImg.VM.BaseImage = ""
		if rBase := Run(context.Background(), Options{GOOS: "windows", Config: &emptyImg, RunCmd: readyHV, IsContainer: func() ContainerInfo { return ContainerInfo{} }}); rBase.OK || findCheck(t, rBase, "vm_base_image").Status != StatusFail {
			t.Fatalf("expected vm_base_image fail, got %+v", rBase)
		}
	})
}

func TestRunContainerModeSkipsHostChecksAndPreservesDockerSocket(t *testing.T) {
	t.Run("docker_socket_ready_skips_wsl_and_schtasks", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{
				"/proc/version": "Linux version 6.6.87.2-microsoft-standard-WSL2\n",
			},
			stats: map[string]os.FileInfo{
				"/var/run/docker.sock": fakeFileInfo{name: "docker.sock"},
			},
			openErr: map[string]error{},
		}
		schtasksCalled := false
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   fsys,
			IsWSL: func() bool {
				return true
			},
			IsContainer: func() ContainerInfo {
				return ContainerInfo{InContainer: true, Runtime: "docker", Signal: "/.dockerenv"}
			},
			RunCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "schtasks.exe" {
					schtasksCalled = true
				}
				return nil, errors.New("unexpected command: " + name)
			},
		})
		if !r.OK {
			t.Fatalf("expected OK=true in container mode with rw docker socket, got %+v", r)
		}
		if r.Scope != "container" || !r.HostChecksSkipped {
			t.Fatalf("expected Scope=container HostChecksSkipped=true, got Scope=%q HostChecksSkipped=%v", r.Scope, r.HostChecksSkipped)
		}
		if r.Container == nil || !r.Container.InContainer {
			t.Fatalf("expected Container.InContainer=true, got %+v", r.Container)
		}
		if schtasksCalled {
			t.Fatal("expected schtasks.exe not to be called in container mode")
		}
		if c := findCheck(t, r, "execution_context"); c.Status != StatusInfo {
			t.Fatalf("expected execution_context info, got %+v", c)
		}
		if c := findCheck(t, r, "host_checks"); c.Status != StatusSkip {
			t.Fatalf("expected host_checks skip, got %+v", c)
		}
		if c := findCheck(t, r, "docker_socket"); c.Status != StatusPass {
			t.Fatalf("expected docker_socket pass, got %+v", c)
		}
		var buf bytes.Buffer
		FormatReport(&buf, r)
		wantFooter := "overall: READY (container mode; host checks skipped — run on host for full check)"
		if !strings.Contains(buf.String(), wantFooter) {
			t.Fatalf("expected footer %q, got:\n%s", wantFooter, buf.String())
		}
	})

	t.Run("docker_socket_permission_denied_fails_with_docker_gid", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{},
			stats: map[string]os.FileInfo{
				"/var/run/docker.sock": fakeFileInfo{name: "docker.sock"},
			},
			openErr: map[string]error{
				"/var/run/docker.sock": os.ErrPermission,
			},
		}
		r := Run(context.Background(), Options{
			GOOS: "linux",
			FS:   fsys,
			IsContainer: func() ContainerInfo {
				return ContainerInfo{InContainer: true, Runtime: "docker", Signal: "/.dockerenv"}
			},
		})
		if r.OK {
			t.Fatalf("expected OK=false when docker socket is not rw, got %+v", r)
		}
		c := findCheck(t, r, "docker_socket")
		if c.Status != StatusFail || !strings.Contains(c.Remediation, "DOCKER_GID") {
			t.Fatalf("expected docker_socket fail citing DOCKER_GID, got %+v", c)
		}
	})
}

func TestRunContainerModeForceHostChecks(t *testing.T) {
	fsys := newReadySysboxFS()
	r := Run(context.Background(), Options{
		VerifyRuntimeTmpfs: func(string, uint32, uint32) error { return nil },
		GOOS:               "linux",
		RuntimeProfile:     config.RuntimeSysbox,
		FS:                 fsys,
		RunCmd:             readySysboxRunner,
		IsWSL:              func() bool { return false },
		IsContainer: func() ContainerInfo {
			return ContainerInfo{InContainer: true, Runtime: "docker", Signal: "/.dockerenv"}
		},
		ForceHostChecks: true,
	})
	if r.Scope != "host" || r.HostChecksSkipped {
		t.Fatalf("expected ForceHostChecks to use Scope=host HostChecksSkipped=false, got Scope=%q HostChecksSkipped=%v", r.Scope, r.HostChecksSkipped)
	}
	if !r.OK {
		t.Fatalf("expected OK=true when force host checks pass, got %+v", r)
	}
}

func TestRunContainerPrecedenceAndLookupEnv(t *testing.T) {
	t.Run("invalid_profile_fails_before_container_mode", func(t *testing.T) {
		r := Run(context.Background(), Options{
			GOOS:           "linux",
			RuntimeProfile: config.RuntimeProfile("podman"),
			IsContainer: func() ContainerInfo {
				return ContainerInfo{InContainer: true, Runtime: "docker", Signal: "/.dockerenv"}
			},
		})
		if r.OK {
			t.Fatal("expected OK=false for invalid profile even in container mode")
		}
		if c := findCheck(t, r, "runtime_profile"); c.Status != StatusFail {
			t.Fatalf("expected runtime_profile fail, got %+v", c)
		}
	})

	t.Run("container_check_before_vm_and_non_linux", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{},
			stats: map[string]os.FileInfo{
				"/var/run/docker.sock": fakeFileInfo{name: "docker.sock"},
			},
			openErr: map[string]error{},
		}
		r := Run(context.Background(), Options{
			GOOS:           "windows",
			RuntimeProfile: config.RuntimeTart,
			FS:             fsys,
			LookupEnv: mapLookupEnv(map[string]string{
				"CI_RUNNERS_IN_CONTAINER": "true",
			}),
		})
		if r.Scope != "container" || !r.HostChecksSkipped {
			t.Fatalf("expected container mode before VM and GOOS check, got %+v", r)
		}
		if !r.OK {
			t.Fatalf("expected OK=true with rw docker socket, got %+v", r)
		}
	})
}

func TestReportWithChecksPreservesMetadata(t *testing.T) {
	base := Report{
		OK:                true,
		Scope:             "container",
		Container:         &ContainerInfo{InContainer: true, Runtime: "docker", Signal: "/.dockerenv"},
		HostChecksSkipped: true,
		Checks:            []CheckResult{{Name: "docker_socket", Status: StatusPass}},
	}
	updated := base.WithChecks([]CheckResult{
		{Name: "docker_socket", Status: StatusPass},
		{Name: "control_api", Status: StatusFail, Detail: "unreachable"},
	})
	if updated.OK {
		t.Fatal("expected WithChecks to recompute OK=false")
	}
	if updated.Scope != "container" || !updated.HostChecksSkipped || updated.Container == nil || updated.Container.Runtime != "docker" {
		t.Fatalf("WithChecks did not preserve metadata: %+v", updated)
	}
}
