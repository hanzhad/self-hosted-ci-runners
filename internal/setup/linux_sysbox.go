package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

var semverRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

func checkKVMSkippedForSysbox() CheckResult {
	return CheckResult{
		Name:   "kvm",
		Status: StatusSkip,
		Detail: "Sysbox profile does not require /dev/kvm",
	}
}

func checkLinuxKernelVersion(ctx context.Context, fsys FS, runCmd CommandRunner, releasePath string) CheckResult {
	const name = "linux_kernel"
	const remediation = "Upgrade the host Linux kernel to 6.3 or newer for Sysbox."

	kp := ProbeKernel(ctx, fsys, runCmd, releasePath)
	if kp.Err != "" {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      kp.Err,
			Remediation: remediation,
		}
	}
	if !kp.MeetsSysbox {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("kernel %s (%d.%d) is older than 6.3", kp.Raw, kp.Major, kp.Minor),
			Remediation: remediation,
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("kernel %s satisfies >= 6.3", kp.Raw),
	}
}

func parseKernelMajorMinor(raw string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(leadingDigits(parts[0]))
	if err != nil {
		return 0, 0, false
	}
	minorStr := leadingDigits(parts[1])
	if minorStr == "" {
		return 0, 0, false
	}
	minor, err := strconv.Atoi(minorStr)
	if err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

func leadingDigits(s string) string {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return s[:end]
}

func checkSysboxVersion(ctx context.Context, runCmd CommandRunner) CheckResult {
	const name = "sysbox_version"
	const remediation = "Install Sysbox 0.7.2 or newer and verify sysbox-runc --version."

	out, err := runCmd(ctx, "sysbox-runc", "--version")
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("sysbox-runc --version failed: %s", detail),
			Remediation: remediation,
		}
	}

	major, minor, patch, ok := parseFirstSemver(string(out))
	if !ok {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("cannot parse sysbox-runc version from %q", strings.TrimSpace(string(out))),
			Remediation: remediation,
		}
	}
	if !isSemverAtLeast(major, minor, patch, 0, 7, 2) {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("sysbox-runc %d.%d.%d is older than 0.7.2", major, minor, patch),
			Remediation: remediation,
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("sysbox-runc %d.%d.%d satisfies >= 0.7.2", major, minor, patch),
	}
}

func parseFirstSemver(raw string) (int, int, int, bool) {
	m := semverRe.FindStringSubmatch(raw)
	if len(m) != 4 {
		return 0, 0, 0, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return maj, min, pat, true
}

func isSemverAtLeast(maj, min, pat, reqMaj, reqMin, reqPat int) bool {
	if maj != reqMaj {
		return maj > reqMaj
	}
	if min != reqMin {
		return min > reqMin
	}
	return pat >= reqPat
}

func checkDockerSysboxRuntime(ctx context.Context, fsys FS, runCmd CommandRunner, daemonJSONPath string) CheckResult {
	const name = "docker_sysbox_runtime"
	const remediation = "Register runtime \"sysbox-runc\" in /etc/docker/daemon.json and restart dockerd."

	if data, err := fsys.ReadFile(daemonJSONPath); err == nil {
		var cfg dockerDaemonConfig
		if json.Unmarshal(data, &cfg) == nil {
			for rtName, rt := range cfg.Runtimes {
				if isSysboxRuntimeEntry(rtName, rt.RuntimeType, rt.Path) {
					return CheckResult{
						Name:   name,
						Status: StatusPass,
						Detail: fmt.Sprintf("%s registers %s (runtime %q)", daemonJSONPath, config.OCIRuntimeSysbox, rtName),
					}
				}
			}
		}
	}

	if out, err := runCmd(ctx, "docker", "info", "--format", "{{json .Runtimes}}"); err == nil {
		var runtimes map[string]struct {
			RuntimeType string `json:"runtimeType"`
			Path        string `json:"path"`
		}
		if json.Unmarshal(out, &runtimes) == nil {
			for rtName, rt := range runtimes {
				if isSysboxRuntimeEntry(rtName, rt.RuntimeType, rt.Path) {
					return CheckResult{
						Name:   name,
						Status: StatusPass,
						Detail: fmt.Sprintf("docker info registers %s (runtime %q)", config.OCIRuntimeSysbox, rtName),
					}
				}
			}
		}
	}

	return CheckResult{
		Name:        name,
		Status:      StatusFail,
		Detail:      fmt.Sprintf("Docker does not register runtime %s", config.OCIRuntimeSysbox),
		Remediation: remediation,
	}
}

func isSysboxRuntimeEntry(rtName, runtimeType, rtPath string) bool {
	return strings.TrimSpace(rtName) == config.OCIRuntimeSysbox ||
		strings.TrimSpace(runtimeType) == config.OCIRuntimeSysbox ||
		path.Base(strings.TrimSpace(rtPath)) == config.OCIRuntimeSysbox
}

func checkDockerFSFtype(ctx context.Context, fsys FS, runCmd CommandRunner, daemonJSONPath, overrideRoot string) CheckResult {
	const name = "docker_fs_ftype"
	fp := ProbeDockerFS(ctx, fsys, runCmd, daemonJSONPath, overrideRoot)
	if fp.Err != "" {
		remediation := "Ensure the Docker data-root parent directory exists on ext4, btrfs, zfs, or xfs (ftype=1)."
		if fp.FSType == "xfs" {
			remediation = "Install xfsprogs and verify xfs_info reports ftype=1 for the Docker data-root."
		} else if fp.ExistingDir != "" {
			remediation = "Ensure stat or findmnt is available and verify the Docker backing filesystem."
		}
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fp.Err,
			Remediation: remediation,
		}
	}
	if fp.Supported {
		return CheckResult{
			Name:   name,
			Status: StatusPass,
			Detail: fp.Detail,
		}
	}
	remediation := "Move Docker data-root onto ext4, btrfs, zfs, or xfs formatted with ftype=1."
	if fp.FSType == "xfs" {
		remediation = "Reformat the Docker backing volume with mkfs.xfs -n ftype=1."
	}
	return CheckResult{
		Name:        name,
		Status:      StatusFail,
		Detail:      fp.Detail,
		Remediation: remediation,
	}
}

func resolveDockerDataRoot(ctx context.Context, fsys FS, runCmd CommandRunner, daemonJSONPath, overrideRoot string) string {
	if root := strings.TrimSpace(overrideRoot); root != "" {
		return root
	}
	if out, err := runCmd(ctx, "docker", "info", "--format", "{{.DockerRootDir}}"); err == nil {
		root := strings.TrimSpace(string(out))
		if root != "" && root != "<no value>" {
			return root
		}
	}
	if data, err := fsys.ReadFile(daemonJSONPath); err == nil {
		var cfg dockerDaemonConfig
		if json.Unmarshal(data, &cfg) == nil && strings.TrimSpace(cfg.DataRoot) != "" {
			return strings.TrimSpace(cfg.DataRoot)
		}
	}
	return DefaultDockerDataRoot
}

func nearestExistingDir(fsys FS, rawPath string) (string, error) {
	dir := path.Clean(strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/"))
	if dir == "" || dir == "." {
		dir = "/"
	}
	for {
		if _, err := fsys.Stat(dir); err == nil {
			return dir, nil
		}
		if dir == "/" {
			return "", fmt.Errorf("root directory %q could not be stated", dir)
		}
		parent := path.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no existing ancestor found for %q", rawPath)
		}
		dir = parent
	}
}

func isRecognizedOverlayFS(fsType string) bool {
	switch fsType {
	case "ext4", "btrfs", "zfs", "xfs":
		return true
	default:
		return false
	}
}

func detectFilesystemType(ctx context.Context, runCmd CommandRunner, dir string) (string, error) {
	statOut, statErr := runCmd(ctx, "stat", "-f", "-c", "%T", dir)
	statType := ""
	if statErr == nil {
		statType = strings.ToLower(strings.TrimSpace(string(statOut)))
		if isRecognizedOverlayFS(statType) {
			return statType, nil
		}
	}

	findmntOut, findmntErr := runCmd(ctx, "findmnt", "-n", "-o", "FSTYPE", "-T", dir)
	if findmntErr == nil {
		findmntType := strings.ToLower(strings.TrimSpace(string(findmntOut)))
		if findmntType != "" {
			return findmntType, nil
		}
	}

	// GNU coreutils stat prints ext2/ext3 for all 0xEF53 filesystems (including ext4).
	if statType == "ext2/ext3" {
		return "ext4", nil
	}
	if statType != "" {
		return statType, nil
	}
	if findmntErr != nil {
		return "", findmntErr
	}
	if statErr != nil {
		return "", statErr
	}
	return "", fmt.Errorf("empty filesystem type for %s", dir)
}

func hasXFSFtype1(out string) bool {
	tokens := strings.FieldsFunc(out, func(r rune) bool {
		return unicode.IsSpace(r) || r == ','
	})
	for _, tok := range tokens {
		if tok == "ftype=1" {
			return true
		}
	}
	return false
}

func checkPinVaultWrap(fsys FS, goos, rawWrap string) CheckResult {
	const name = "pin_vault_wrap"
	wrap := strings.TrimSpace(rawWrap)
	if wrap == "" {
		return CheckResult{
			Name:   name,
			Status: StatusInfo,
			Detail: "PIN_VAULT_WRAP is unset; manual ci-runners unlock --stdin works or export PIN_VAULT_WRAP for pin-vault",
		}
	}

	resolved := wrap
	if !strings.ContainsRune(wrap, '/') && !strings.ContainsRune(wrap, '\\') {
		var err error
		resolved, err = exec.LookPath(wrap)
		if err != nil {
			return CheckResult{
				Name:        name,
				Status:      StatusFail,
				Detail:      fmt.Sprintf("PIN_VAULT_WRAP %q not found in PATH: %v", wrap, err),
				Remediation: "Set PIN_VAULT_WRAP to a valid executable path or install it in PATH.",
			}
		}
	}

	info, err := fsys.Stat(resolved)
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("stat PIN_VAULT_WRAP %q: %v", resolved, err),
			Remediation: "Set PIN_VAULT_WRAP to an existing executable file.",
		}
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("PIN_VAULT_WRAP %q is not a regular file", resolved),
			Remediation: "Set PIN_VAULT_WRAP to an executable file, not a directory.",
		}
	}
	if goos != "windows" && info.Mode().Perm()&0o111 == 0 {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("PIN_VAULT_WRAP %q is not executable", resolved),
			Remediation: fmt.Sprintf("Run chmod +x %s.", resolved),
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("PIN_VAULT_WRAP %q is executable", resolved),
	}
}
