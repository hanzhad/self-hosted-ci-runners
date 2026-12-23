package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
)

func TestPrintRuntimeDir(t *testing.T) {
	var buf bytes.Buffer
	if err := PrintRuntimeDir(&buf, ""); err != nil {
		t.Fatalf("PrintRuntimeDir returned error: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		DefaultRuntimeMountUnitPath,
		DefaultRuntimeTmpfilesPath,
		"DefaultDependencies=no",
		"After=local-fs-pre.target",
		"Before=local-fs.target docker.service",
		"WantedBy=local-fs.target",
		"rw,nosuid,nodev,noexec,size=16m,mode=0755,uid=65532,gid=65532",
		"d /run/ci-runners 0755 65532 65532 -",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("PrintRuntimeDir output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "D /run/ci-runners") {
		t.Fatalf("PrintRuntimeDir must never emit tmpfiles 'D' rule:\n%s", out)
	}
}

func TestInstallRuntimeDirSuccess(t *testing.T) {
	tmp := t.TempDir()
	mountUnitPath := filepath.Join(tmp, "systemd", `run-ci\x2drunners.mount`)
	tmpfilesPath := filepath.Join(tmp, "tmpfiles.d", "ci-runners.conf")

	var calls [][]string
	err := InstallRuntimeDir(context.Background(), RuntimeDirInstallOptions{
		RunDir:        DefaultRuntimeDir,
		MountUnitPath: mountUnitPath,
		TmpfilesPath:  tmpfilesPath,
		GOOS:          "linux",
		GetEUID:       func() int { return 0 },
		RunCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("InstallRuntimeDir returned error: %v", err)
	}

	gotMount, err := os.ReadFile(mountUnitPath)
	if err != nil {
		t.Fatalf("read mount unit: %v", err)
	}
	for _, want := range []string{
		"DefaultDependencies=no",
		"After=local-fs-pre.target",
		"Before=local-fs.target docker.service",
		"WantedBy=local-fs.target",
		"rw,nosuid,nodev,noexec,size=16m,mode=0755,uid=65532,gid=65532",
	} {
		if !strings.Contains(string(gotMount), want) {
			t.Fatalf("mount unit missing %q:\n%s", want, string(gotMount))
		}
	}

	gotTmpfiles, err := os.ReadFile(tmpfilesPath)
	if err != nil {
		t.Fatalf("read tmpfiles config: %v", err)
	}
	if !strings.Contains(string(gotTmpfiles), "d /run/ci-runners 0755 65532 65532 -") {
		t.Fatalf("tmpfiles config missing expected 'd' rule:\n%s", string(gotTmpfiles))
	}
	if strings.Contains(string(gotTmpfiles), "D /run/ci-runners") {
		t.Fatalf("tmpfiles config must never use 'D' rule:\n%s", string(gotTmpfiles))
	}

	if runtime.GOOS != "windows" {
		for _, p := range []string{mountUnitPath, tmpfilesPath} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if info.Mode().Perm() != 0o644 {
				t.Fatalf("%s mode = %04o, want 0644", p, info.Mode().Perm())
			}
		}
	}

	if len(calls) < 2 {
		t.Fatalf("expected systemctl commands to be invoked, got %v", calls)
	}
	if !reflect.DeepEqual(calls[0], []string{"systemctl", "daemon-reload"}) {
		t.Fatalf("first command = %v, want [systemctl daemon-reload]", calls[0])
	}
}

func TestInstallRuntimeDirErrors(t *testing.T) {
	t.Run("non_root", func(t *testing.T) {
		tmp := t.TempDir()
		mountUnitPath := filepath.Join(tmp, `run-ci\x2drunners.mount`)
		tmpfilesPath := filepath.Join(tmp, "ci-runners.conf")
		called := false
		err := InstallRuntimeDir(context.Background(), RuntimeDirInstallOptions{
			MountUnitPath: mountUnitPath,
			TmpfilesPath:  tmpfilesPath,
			GOOS:          "linux",
			GetEUID:       func() int { return 1000 },
			RunCmd: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				called = true
				return nil, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "root") {
			t.Fatalf("expected root privilege error, got %v", err)
		}
		if called {
			t.Fatal("expected systemctl not to be called for non-root user")
		}
		if _, statErr := os.Stat(mountUnitPath); !os.IsNotExist(statErr) {
			t.Fatal("expected mount unit not to be written on non-root error")
		}
	})

	t.Run("non_linux", func(t *testing.T) {
		err := InstallRuntimeDir(context.Background(), RuntimeDirInstallOptions{
			GOOS:    "darwin",
			GetEUID: func() int { return 0 },
		})
		if err == nil || !strings.Contains(err.Error(), "Linux") {
			t.Fatalf("expected Linux-only error, got %v", err)
		}
	})

	t.Run("systemctl_failure", func(t *testing.T) {
		tmp := t.TempDir()
		err := InstallRuntimeDir(context.Background(), RuntimeDirInstallOptions{
			MountUnitPath: filepath.Join(tmp, `run-ci\x2drunners.mount`),
			TmpfilesPath:  filepath.Join(tmp, "ci-runners.conf"),
			GOOS:          "linux",
			GetEUID:       func() int { return 0 },
			RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "enable" {
					return []byte("systemd unavailable"), errors.New("exit status 1")
				}
				return nil, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "systemd unavailable") {
			t.Fatalf("expected wrapped systemctl error, got %v", err)
		}
	})
}

func TestSetupRunIncludesRuntimeTmpfsCheck(t *testing.T) {
	findCheck := func(r Report, name string) (CheckResult, bool) {
		for _, c := range r.Checks {
			if c.Name == name {
				return c, true
			}
		}
		return CheckResult{}, false
	}

	t.Run("fails_when_not_tmpfs", func(t *testing.T) {
		report := Run(context.Background(), Options{
			GOOS:        "linux",
			IsWSL:       func() bool { return false },
			IsContainer: func() ContainerInfo { return ContainerInfo{} },
			RuntimeDir:  DefaultRuntimeDir,
			VerifyRuntimeTmpfs: func(_ string, uid, gid uint32) error {
				if uid != 65532 || gid != 65532 {
					return auth.ErrBadOwnership
				}
				return auth.ErrNotTmpfs
			},
			RunCmd: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return nil, errors.New("stubbed")
			},
		})
		chk, ok := findCheck(report, "runtime_tmpfs")
		if !ok {
			t.Fatalf("expected runtime_tmpfs check in report: %+v", report.Checks)
		}
		if chk.Status != StatusFail {
			t.Fatalf("runtime_tmpfs status = %s, want fail", chk.Status)
		}
		if !strings.Contains(chk.Remediation, "ci-runners setup --install-runtime-dir") {
			t.Fatalf("runtime_tmpfs remediation = %q, want --install-runtime-dir hint", chk.Remediation)
		}
	})

	t.Run("passes_when_verified", func(t *testing.T) {
		report := Run(context.Background(), Options{
			GOOS:        "linux",
			IsWSL:       func() bool { return false },
			IsContainer: func() ContainerInfo { return ContainerInfo{} },
			RuntimeDir:  DefaultRuntimeDir,
			VerifyRuntimeTmpfs: func(path string, uid, gid uint32) error {
				if path != DefaultRuntimeDir || uid != 65532 || gid != 65532 {
					return errors.New("unexpected args")
				}
				return nil
			},
			RunCmd: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return nil, errors.New("stubbed")
			},
		})
		chk, ok := findCheck(report, "runtime_tmpfs")
		if !ok {
			t.Fatalf("expected runtime_tmpfs check in report: %+v", report.Checks)
		}
		if chk.Status != StatusPass {
			t.Fatalf("runtime_tmpfs status = %s, want pass (detail=%s)", chk.Status, chk.Detail)
		}
	})
}
