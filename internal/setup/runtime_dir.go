package setup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
)

const (
	// DefaultRuntimeDir is the default host tmpfs path shared with the orchestrator container.
	DefaultRuntimeDir = "/run/ci-runners"
	// DefaultRuntimeUID is the numeric UID of the ci-runners container user.
	DefaultRuntimeUID uint32 = 65532
	// DefaultRuntimeGID is the numeric GID of the ci-runners container group.
	DefaultRuntimeGID uint32 = 65532
	// DefaultRuntimeMountUnitName is the escaped systemd mount unit name for /run/ci-runners.
	DefaultRuntimeMountUnitName = `run-ci\x2drunners.mount`
	// DefaultRuntimeMountUnitPath is the default location for the runtime tmpfs mount unit.
	DefaultRuntimeMountUnitPath = `/etc/systemd/system/run-ci\x2drunners.mount`
	// DefaultRuntimeTmpfilesPath is the default location for the systemd-tmpfiles rule.
	DefaultRuntimeTmpfilesPath = "/etc/tmpfiles.d/ci-runners.conf"
	// DefaultRuntimeMountOptions specifies the tmpfs mount options for /run/ci-runners.
	DefaultRuntimeMountOptions = "rw,nosuid,nodev,noexec,size=16m,mode=0755,uid=65532,gid=65532"
)

// RuntimeDirInstallOptions configures installation of the /run/ci-runners tmpfs mount unit and tmpfiles rule.
type RuntimeDirInstallOptions struct {
	RunDir        string
	MountUnitPath string
	TmpfilesPath  string
	GOOS          string
	GetEUID       func() int
	MkdirAll      func(path string, perm os.FileMode) error
	WriteFile     func(path string, data []byte, perm os.FileMode) error
	RunCmd        CommandRunner
}

// RenderRuntimeMountUnit returns the systemd .mount unit content for runDir.
func RenderRuntimeMountUnit(runDir string) string {
	runDir = strings.TrimSpace(runDir)
	if runDir == "" {
		runDir = DefaultRuntimeDir
	}
	return fmt.Sprintf(`[Unit]
Description=ci-runners runtime tmpfs
DefaultDependencies=no
After=local-fs-pre.target
Before=local-fs.target docker.service

[Mount]
What=tmpfs
Where=%s
Type=tmpfs
Options=%s

[Install]
WantedBy=local-fs.target
`, runDir, DefaultRuntimeMountOptions)
}

// RenderRuntimeTmpfiles returns the systemd-tmpfiles configuration for runDir.
// It uses the non-destructive "d" directive so existing credentials are never wiped.
func RenderRuntimeTmpfiles(runDir string) string {
	runDir = strings.TrimSpace(runDir)
	if runDir == "" {
		runDir = DefaultRuntimeDir
	}
	return fmt.Sprintf("d %s 0755 %d %d -\n", runDir, DefaultRuntimeUID, DefaultRuntimeGID)
}

// PrintRuntimeDir writes the systemd mount unit and tmpfiles rule to w.
func PrintRuntimeDir(w io.Writer, runDir string) error {
	_, err := fmt.Fprintf(
		w,
		"# %s (mode 0644)\n%s\n# %s (mode 0644)\n%s",
		DefaultRuntimeMountUnitPath,
		RenderRuntimeMountUnit(runDir),
		DefaultRuntimeTmpfilesPath,
		RenderRuntimeTmpfiles(runDir),
	)
	return err
}

// InstallRuntimeDir writes the runtime tmpfs systemd mount unit and tmpfiles rule,
// reloads systemd, enables the mount unit, and ensures it is mounted.
func InstallRuntimeDir(ctx context.Context, opts RuntimeDirInstallOptions) error {
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "linux" {
		return fmt.Errorf("installing %s is supported only on Linux (current OS: %s); run with --print-runtime-dir to inspect the files", DefaultRuntimeMountUnitName, goos)
	}

	getEUID := opts.GetEUID
	if getEUID == nil {
		getEUID = os.Geteuid
	}
	if getEUID() != 0 {
		return fmt.Errorf("installing %s requires root privileges; re-run with sudo", DefaultRuntimeMountUnitName)
	}

	runDir := strings.TrimSpace(opts.RunDir)
	if runDir == "" {
		runDir = DefaultRuntimeDir
	}
	mountUnitPath := strings.TrimSpace(opts.MountUnitPath)
	if mountUnitPath == "" {
		mountUnitPath = DefaultRuntimeMountUnitPath
	}
	tmpfilesPath := strings.TrimSpace(opts.TmpfilesPath)
	if tmpfilesPath == "" {
		tmpfilesPath = DefaultRuntimeTmpfilesPath
	}

	mkdirAll := opts.MkdirAll
	if mkdirAll == nil {
		mkdirAll = os.MkdirAll
	}
	writeFile := opts.WriteFile
	if writeFile == nil {
		writeFile = defaultWriteFileWithMode
	}
	runCmd := opts.RunCmd
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}

	if err := mkdirAll(filepath.Dir(mountUnitPath), 0o755); err != nil {
		return fmt.Errorf("create systemd unit directory %s: %w", filepath.Dir(mountUnitPath), err)
	}
	if err := writeFile(mountUnitPath, []byte(RenderRuntimeMountUnit(runDir)), 0o644); err != nil {
		return fmt.Errorf("write mount unit %s: %w", mountUnitPath, err)
	}
	if err := mkdirAll(filepath.Dir(tmpfilesPath), 0o755); err != nil {
		return fmt.Errorf("create tmpfiles directory %s: %w", filepath.Dir(tmpfilesPath), err)
	}
	if err := writeFile(tmpfilesPath, []byte(RenderRuntimeTmpfiles(runDir)), 0o644); err != nil {
		return fmt.Errorf("write tmpfiles config %s: %w", tmpfilesPath, err)
	}

	unitName := filepath.Base(mountUnitPath)
	if out, err := runCmd(ctx, "systemctl", "daemon-reload"); err != nil {
		return formatCmdError("systemctl daemon-reload", out, err)
	}
	if out, err := runCmd(ctx, "systemctl", "enable", unitName); err != nil {
		return formatCmdError("systemctl enable "+unitName, out, err)
	}
	if out, err := runCmd(ctx, "systemctl", "start", unitName); err != nil {
		return formatCmdError("systemctl start "+unitName, out, err)
	}
	return nil
}

func checkRuntimeTmpfs(runDir string, verify func(string, uint32, uint32) error) CheckResult {
	const name = "runtime_tmpfs"
	const remediation = "Run: sudo ci-runners setup --install-runtime-dir"
	runDir = strings.TrimSpace(runDir)
	if runDir == "" {
		runDir = DefaultRuntimeDir
	}
	if verify == nil {
		verify = auth.VerifyRuntimeTmpfs
	}
	if err := verify(runDir, DefaultRuntimeUID, DefaultRuntimeGID); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("%s failed tmpfs verification: %v", runDir, err),
			Remediation: remediation,
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("%s is a tmpfs directory owned by %d:%d (mode 0755)", runDir, DefaultRuntimeUID, DefaultRuntimeGID),
	}
}
