package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/network"
)

// Status represents the outcome of a single readiness check.
type Status string

const (
	StatusPass Status = "pass"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
	StatusInfo Status = "info"
)

const (
	// DefaultKVMPath is the default KVM device path.
	DefaultKVMPath = "/dev/kvm"
	// DefaultWSLConfPath is the default WSL2 configuration path.
	DefaultWSLConfPath = "/etc/wsl.conf"
	// DefaultDockerDaemonJSONPath is the default Docker daemon configuration path.
	DefaultDockerDaemonJSONPath = "/etc/docker/daemon.json"
	// DefaultKataRuntimeType is the required containerd shim for Kata Containers 4.4.
	DefaultKataRuntimeType = "io.containerd.kata-rs.v2"
	// DefaultKeepaliveTaskName is the Windows scheduled task registered by windows/install-tasks.ps1.
	DefaultKeepaliveTaskName = "ci-runner keepalive"
	// DefaultKernelReleasePath is the default procfs path for the Linux kernel release.
	DefaultKernelReleasePath = "/proc/sys/kernel/osrelease"
	// DefaultDockerDataRoot is the default Docker data-root directory.
	DefaultDockerDataRoot = "/var/lib/docker"
)

// DefaultKataConfigPaths lists standard locations for the Kata Dragonball TOML config.
var DefaultKataConfigPaths = []string{
	"/etc/kata-containers/configuration-dragonball.toml",
	"/usr/share/defaults/kata-containers/configuration-dragonball.toml",
	"/opt/kata/share/defaults/kata-containers/configuration-dragonball.toml",
}

// CheckResult describes one host readiness check.
type CheckResult struct {
	Name        string `json:"name"`
	Status      Status `json:"status"`
	Detail      string `json:"detail"`
	Remediation string `json:"remediation,omitempty"`
}

// ReportScope indicates whether readiness checks ran on the host or inside a container.
type ReportScope string

const (
	ReportScopeHost      ReportScope = "host"
	ReportScopeContainer ReportScope = "container"
)

// Report aggregates all readiness checks.
type Report struct {
	OK                bool           `json:"ok"`
	Scope             ReportScope    `json:"scope,omitempty"`
	Container         *ContainerInfo `json:"container,omitempty"`
	HostChecksSkipped bool           `json:"host_checks_skipped,omitempty"`
	Checks            []CheckResult  `json:"checks"`
}

// WithChecks returns a copy of r with checks replaced and OK recomputed.
func (r Report) WithChecks(checks []CheckResult) Report {
	ok := true
	for _, c := range checks {
		if c.Status == StatusFail {
			ok = false
			break
		}
	}
	r.OK = ok
	r.Checks = checks
	return r
}

// FS abstracts filesystem inspection and permission probing for unit tests.
type FS interface {
	ReadFile(path string) ([]byte, error)
	Stat(path string) (os.FileInfo, error)
	OpenRW(path string) error
}

// CommandRunner executes an external command and returns its combined output.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Options configures host readiness inspection.
type Options struct {
	FS                   FS
	RunCmd               CommandRunner
	LookupEnv            func(string) (string, bool)
	IsWSL                func() bool
	IsContainer          func() ContainerInfo
	ForceHostChecks      bool
	GOOS                 string
	GOARCH               string
	RuntimeProfile       config.RuntimeProfile
	Config               *config.Config
	KernelReleasePath    string
	DockerDataRoot       string
	LimaInstance         string
	PinVaultWrap         string
	KVMPath              string
	WSLConfPath          string
	DockerDaemonJSONPath string
	KataConfigPaths      []string
	KeepaliveTaskName    string
	RuntimeDir           string
	VerifyRuntimeTmpfs   func(path string, uid, gid uint32) error
}

type osFS struct{}

func (osFS) ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (osFS) Stat(path string) (os.FileInfo, error) {
	return os.Stat(path)
}

func (osFS) OpenRW(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func defaultIsWSL(fsys FS, lookupEnv func(string) (string, bool)) bool {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if v, ok := lookupEnv("WSL_DISTRO_NAME"); ok && strings.TrimSpace(v) != "" {
		return true
	}
	if v, ok := lookupEnv("WSL_INTEROP"); ok && strings.TrimSpace(v) != "" {
		return true
	}
	procVersionPath := "/proc/version"
	if v, ok := lookupEnv("CI_RUNNERS_PROC_VERSION"); ok && strings.TrimSpace(v) != "" {
		procVersionPath = strings.TrimSpace(v)
	}
	data, err := fsys.ReadFile(procVersionPath)
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(data))
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
}

// Run executes host readiness checks for the configured OS and runtime profile.
func Run(ctx context.Context, opts Options) Report {
	fsys := opts.FS
	if fsys == nil {
		fsys = osFS{}
	}
	runCmd := opts.RunCmd
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	isWSL := opts.IsWSL
	if isWSL == nil {
		isWSL = func() bool { return defaultIsWSL(fsys, lookupEnv) }
	}
	isContainer := opts.IsContainer
	if isContainer == nil {
		isContainer = func() ContainerInfo { return DetectContainer(fsys, lookupEnv) }
	}

	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	if opts.RuntimeProfile != "" && !opts.RuntimeProfile.IsValid() {
		return BuildReport([]CheckResult{
			{
				Name:        "runtime_profile",
				Status:      StatusFail,
				Detail:      fmt.Sprintf("unknown runtime profile %q", opts.RuntimeProfile),
				Remediation: "Set runtime_profile to kata-dragonball, kata-vz, sysbox, tart, qemu, or hyperv.",
			},
		})
	}

	if !opts.ForceHostChecks {
		if ci := isContainer(); ci.InContainer {
			return runContainerModeChecks(fsys, ci)
		}
	}

	kvmPath := strings.TrimSpace(opts.KVMPath)
	if kvmPath == "" {
		kvmPath = DefaultKVMPath
	}
	wslConfPath := strings.TrimSpace(opts.WSLConfPath)
	if wslConfPath == "" {
		wslConfPath = DefaultWSLConfPath
	}
	daemonJSONPath := strings.TrimSpace(opts.DockerDaemonJSONPath)
	if daemonJSONPath == "" {
		daemonJSONPath = DefaultDockerDaemonJSONPath
	}
	kataPaths := opts.KataConfigPaths
	if len(kataPaths) == 0 {
		kataPaths = DefaultKataConfigPaths
	}
	keepaliveTask := strings.TrimSpace(opts.KeepaliveTaskName)
	if keepaliveTask == "" {
		keepaliveTask = DefaultKeepaliveTaskName
	}
	kernelReleasePath := strings.TrimSpace(opts.KernelReleasePath)
	if kernelReleasePath == "" {
		kernelReleasePath = DefaultKernelReleasePath
	}
	pinVaultWrap := strings.TrimSpace(opts.PinVaultWrap)
	if pinVaultWrap == "" {
		if v, ok := lookupEnv("PIN_VAULT_WRAP"); ok {
			pinVaultWrap = strings.TrimSpace(v)
		}
	}

	effectiveProfile := opts.RuntimeProfile
	if effectiveProfile == "" && opts.Config != nil {
		effectiveProfile = opts.Config.EffectiveRuntimeProfile()
	}
	if effectiveProfile.IsVM() {
		rep := runVMChecks(ctx, fsys, runCmd, goos, goarch, effectiveProfile, opts.Config, kvmPath)
		rep.Scope = ReportScopeHost
		return rep
	}

	if goos != "linux" {
		if goos == "darwin" {
			instance := resolveLimaInstance(opts.LimaInstance)
			rep := runDarwinChecks(ctx, fsys, runCmd, goarch, opts.RuntimeProfile, instance, wslConfPath, keepaliveTask)
			rep.Scope = ReportScopeHost
			return rep
		}
		rep := BuildReport([]CheckResult{
			{
				Name:        "host_os",
				Status:      StatusFail,
				Detail:      fmt.Sprintf("unsupported host OS %q", goos),
				Remediation: "Run ci-runners setup inside WSL2, Linux, or macOS.",
			},
			checkWSLSystemd(fsys, false, wslConfPath),
			checkWindowsKeepaliveTask(ctx, false, runCmd, keepaliveTask),
		})
		rep.Scope = ReportScopeHost
		return rep
	}

	profile := opts.RuntimeProfile
	if profile == "" && opts.Config != nil {
		profile = opts.Config.EffectiveRuntimeProfile()
	}
	wslActive := isWSL()
	if profile == "" {
		kernel := ProbeKernel(ctx, fsys, runCmd, kernelReleasePath)
		dockerFS := ProbeDockerFS(ctx, fsys, runCmd, daemonJSONPath, opts.DockerDataRoot)
		profile, _ = RecommendLinuxProfile(kernel, dockerFS, wslActive)
	}
	usesDirectEgress := opts.Config != nil && opts.Config.UsesDirectEgress()

	var checks []CheckResult
	switch profile {
	case config.RuntimeKataVZ:
		checks = []CheckResult{
			checkKVM(fsys, kvmPath),
			checkWSLSystemd(fsys, wslActive, wslConfPath),
			checkDockerKataRuntime(fsys, daemonJSONPath, config.OCIRuntimeKataVZ),
			checkFirewallPrereqs(ctx, fsys, runCmd, daemonJSONPath),
			checkWindowsKeepaliveTask(ctx, wslActive, runCmd, keepaliveTask),
		}
	case config.RuntimeSysbox:
		checks = []CheckResult{
			checkKVMSkippedForSysbox(),
			checkWSLSystemd(fsys, wslActive, wslConfPath),
			checkLinuxKernelVersion(ctx, fsys, runCmd, kernelReleasePath),
			checkSysboxVersion(ctx, runCmd),
			checkDockerSysboxRuntime(ctx, fsys, runCmd, daemonJSONPath),
			checkDockerFSFtype(ctx, fsys, runCmd, daemonJSONPath, opts.DockerDataRoot),
			checkFirewallPrereqs(ctx, fsys, runCmd, daemonJSONPath),
			checkWindowsKeepaliveTask(ctx, wslActive, runCmd, keepaliveTask),
		}
		if !wslActive {
			checks = append(checks, checkPinVaultWrap(fsys, goos, pinVaultWrap))
		}
	default:
		checks = []CheckResult{
			checkKVM(fsys, kvmPath),
			checkWSLSystemd(fsys, wslActive, wslConfPath),
			checkDockerKataRuntime(fsys, daemonJSONPath, config.OCIRuntimeKataDragonball),
			checkKataDragonballConfig(fsys, kataPaths),
			checkFirewallPrereqs(ctx, fsys, runCmd, daemonJSONPath),
			checkWindowsKeepaliveTask(ctx, wslActive, runCmd, keepaliveTask),
		}
	}
	checks = append(checks, checkRuntimeTmpfs(opts.RuntimeDir, opts.VerifyRuntimeTmpfs))
	if usesDirectEgress {
		checks = append(checks, checkDirectEgressFirewall(ctx, runCmd))
	}
	rep := BuildReport(checks)
	rep.Scope = ReportScopeHost
	return rep
}

func runContainerModeChecks(fsys FS, ci ContainerInfo) Report {
	ciCopy := ci
	detail := fmt.Sprintf("running in container mode (signal: %s)", ci.Signal)
	if ci.Runtime != "" {
		detail = fmt.Sprintf("running in container mode (runtime: %s, signal: %s)", ci.Runtime, ci.Signal)
	}
	checks := []CheckResult{
		{
			Name:   "execution_context",
			Status: StatusInfo,
			Detail: detail,
		},
		{
			Name:        "host_checks",
			Status:      StatusSkip,
			Detail:      "skipped in container mode; run on host for full check",
			Remediation: "Run ci-runners doctor on the host or pass --force-host to force host checks.",
		},
		checkDockerSocket(fsys),
	}
	rep := BuildReport(checks)
	rep.Scope = ReportScopeContainer
	rep.Container = &ciCopy
	rep.HostChecksSkipped = true
	return rep
}

func probeUnixSocket(fsys FS, sockPath string) error {
	if _, isOS := fsys.(osFS); isOS {
		conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	return fsys.OpenRW(sockPath)
}

func checkDockerSocket(fsys FS) CheckResult {
	const name = "docker_socket"
	const sockPath = "/var/run/docker.sock"
	if _, err := fsys.Stat(sockPath); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("%s not found: %v", sockPath, err),
			Remediation: "Mount /var/run/docker.sock into the container and set DOCKER_GID to the host docker group ID.",
		}
	}
	if err := probeUnixSocket(fsys, sockPath); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("%s is not readable and writable: %v", sockPath, err),
			Remediation: "Match DOCKER_GID to the host docker group owning /var/run/docker.sock (for example: stat -c '%g' /var/run/docker.sock).",
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("%s exists and is readable/writable", sockPath),
	}
}

// BuildReport computes OK from a slice of CheckResult items.
func BuildReport(checks []CheckResult) Report {
	ok := true
	for _, c := range checks {
		if c.Status == StatusFail {
			ok = false
			break
		}
	}
	return Report{
		OK:     ok,
		Checks: checks,
	}
}

// FormatReport writes a human-readable summary of a readiness report.
func FormatReport(w io.Writer, r Report) {
	for _, c := range r.Checks {
		tag := strings.ToUpper(string(c.Status))
		_, _ = fmt.Fprintf(w, "[%s] %s: %s\n", tag, c.Name, c.Detail)
		if c.Remediation != "" && c.Status != StatusPass {
			_, _ = fmt.Fprintf(w, "       remediation: %s\n", c.Remediation)
		}
	}
	if r.OK {
		if r.Scope == ReportScopeContainer {
			_, _ = fmt.Fprintln(w, "overall: READY (container mode; host checks skipped — run on host for full check)")
		} else {
			_, _ = fmt.Fprintln(w, "overall: READY")
		}
	} else {
		_, _ = fmt.Fprintln(w, "overall: NOT READY")
	}
}

func checkKVM(fsys FS, path string) CheckResult {
	const name = "kvm"
	info, err := fsys.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CheckResult{
				Name:        name,
				Status:      StatusFail,
				Detail:      fmt.Sprintf("%s not found", path),
				Remediation: "Enable nestedVirtualization=true in %USERPROFILE%\\.wslconfig and run 'wsl --shutdown'.",
			}
		}
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("stat %s: %v", path, err),
			Remediation: "Verify KVM device permissions and nested virtualization support in WSL2.",
		}
	}
	if info.IsDir() {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("%s is a directory, not a KVM device", path),
			Remediation: "Ensure /dev/kvm is exposed by the WSL2 kernel.",
		}
	}
	if err := fsys.OpenRW(path); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("%s is not readable and writable: %v", path, err),
			Remediation: "Add your user to the kvm group (sudo usermod -aG kvm $USER) and set /dev/kvm to 0660 root:kvm.",
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("%s exists and is readable/writable", path),
	}
}

func checkWSLSystemd(fsys FS, isWSL bool, path string) CheckResult {
	const name = "wsl_systemd"
	if !isWSL {
		return CheckResult{
			Name:   name,
			Status: StatusSkip,
			Detail: "non-WSL environment detected; skipping /etc/wsl.conf systemd check",
		}
	}
	data, err := fsys.ReadFile(path)
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("read %s: %v", path, err),
			Remediation: "Create /etc/wsl.conf with '[boot]\\nsystemd=true' and run 'wsl --shutdown'.",
		}
	}
	if hasWSLBootSystemd(string(data)) {
		return CheckResult{
			Name:   name,
			Status: StatusPass,
			Detail: fmt.Sprintf("%s enables systemd=true under [boot]", path),
		}
	}
	return CheckResult{
		Name:        name,
		Status:      StatusFail,
		Detail:      fmt.Sprintf("%s does not set systemd=true under [boot]", path),
		Remediation: "Add '[boot]\\nsystemd=true' to /etc/wsl.conf and run 'wsl --shutdown'.",
	}
}

func hasWSLBootSystemd(content string) bool {
	section := ""
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if section != "boot" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = stripInlineComment(v)
		if strings.EqualFold(strings.TrimSpace(k), "systemd") &&
			strings.EqualFold(strings.TrimSpace(v), "true") {
			return true
		}
	}
	return false
}

type dockerDaemonConfig struct {
	DataRoot        string `json:"data-root"`
	FirewallBackend string `json:"firewall-backend"`
	Runtimes        map[string]struct {
		RuntimeType string `json:"runtimeType"`
		Path        string `json:"path"`
	} `json:"runtimes"`
}

func checkDockerKataRuntime(fsys FS, path, expectedRuntimeType string) CheckResult {
	const name = "docker_kata_runtime"
	if strings.TrimSpace(expectedRuntimeType) == "" {
		expectedRuntimeType = DefaultKataRuntimeType
	}
	data, err := fsys.ReadFile(path)
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("read %s: %v", path, err),
			Remediation: fmt.Sprintf("Configure /etc/docker/daemon.json with runtimeType %q and restart dockerd.", expectedRuntimeType),
		}
	}
	var cfg dockerDaemonConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("parse %s: %v", path, err),
			Remediation: fmt.Sprintf("Fix JSON syntax in /etc/docker/daemon.json and add runtimeType %q.", expectedRuntimeType),
		}
	}
	for rtName, rt := range cfg.Runtimes {
		if strings.TrimSpace(rt.RuntimeType) == expectedRuntimeType ||
			strings.TrimSpace(rtName) == expectedRuntimeType {
			return CheckResult{
				Name:   name,
				Status: StatusPass,
				Detail: fmt.Sprintf("%s registers %s (runtime %q)", path, expectedRuntimeType, rtName),
			}
		}
	}
	return CheckResult{
		Name:        name,
		Status:      StatusFail,
		Detail:      fmt.Sprintf("%s is missing runtime entry %s", path, expectedRuntimeType),
		Remediation: fmt.Sprintf("Add '\"runtimes\": {\"kata\": {\"runtimeType\": %q}}' to /etc/docker/daemon.json and restart dockerd.", expectedRuntimeType),
	}
}

func checkKataDragonballConfig(fsys FS, paths []string) CheckResult {
	const name = "kata_dragonball_config"
	var foundPath string
	var data []byte
	for _, p := range paths {
		b, err := fsys.ReadFile(p)
		if err == nil {
			foundPath = p
			data = b
			break
		}
	}
	if foundPath == "" {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("Kata Dragonball TOML config not found (checked %s)", strings.Join(paths, ", ")),
			Remediation: "Install Kata Containers 4.4 (Dragonball) and set default_maxmemory = 0 and default_maxvcpus = 0 under [hypervisor.dragonball].",
		}
	}

	maxMem, hasMem, maxVCPUs, hasVCPUs := parseKataDragonballLimits(string(data))
	var problems []string
	if !hasMem || maxMem != "0" {
		if !hasMem {
			problems = append(problems, "default_maxmemory is missing")
		} else {
			problems = append(problems, fmt.Sprintf("default_maxmemory=%s (want 0)", maxMem))
		}
	}
	if !hasVCPUs || maxVCPUs != "0" {
		if !hasVCPUs {
			problems = append(problems, "default_maxvcpus is missing")
		} else {
			problems = append(problems, fmt.Sprintf("default_maxvcpus=%s (want 0)", maxVCPUs))
		}
	}
	if len(problems) > 0 {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("%s: %s", foundPath, strings.Join(problems, "; ")),
			Remediation: fmt.Sprintf("Set 'default_maxmemory = 0' and 'default_maxvcpus = 0' under [hypervisor.dragonball] in %s.", foundPath),
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("%s sets default_maxmemory = 0 and default_maxvcpus = 0", foundPath),
	}
}

func parseKataDragonballLimits(content string) (maxMem string, hasMem bool, maxVCPUs string, hasVCPUs bool) {
	section := ""
	hasAnySection := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(stripInlineComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			hasAnySection = true
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if hasAnySection && section != "hypervisor.dragonball" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "default_maxmemory":
			maxMem = val
			hasMem = true
		case "default_maxvcpus":
			maxVCPUs = val
			hasVCPUs = true
		}
	}
	return maxMem, hasMem, maxVCPUs, hasVCPUs
}

func checkFirewallPrereqs(ctx context.Context, fsys FS, runCmd CommandRunner, daemonJSONPath string) CheckResult {
	const name = "firewall_prereqs"
	prereqs := network.FirewallPrereqs{
		DockerFirewallBackend: detectDockerFirewallBackend(ctx, fsys, runCmd, daemonJSONPath),
		UFWActive:             isSystemdUnitActive(ctx, runCmd, "ufw"),
		FirewalldActive:       isSystemdUnitActive(ctx, runCmd, "firewalld"),
		HasXTPhysdev:          hasXTPhysdevSupport(ctx, fsys, runCmd),
	}
	if err := network.ValidateFirewallPrereqs(prereqs); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      err.Error(),
			Remediation: "Use Docker iptables firewall-backend, disable ufw/firewalld, ensure xt_physdev is available, and install ci-runners-firewall.service.",
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: "Docker firewall backend, ufw/firewalld state, and xt_physdev prerequisites passed",
	}
}

func checkDirectEgressFirewall(ctx context.Context, runCmd CommandRunner) CheckResult {
	const (
		name        = "direct_egress_firewall"
		remediation = "Install and activate cidirect0 firewall rules and Docker network with 'sudo ci-runners setup --install-firewall'."
	)
	if !isSystemdUnitActive(ctx, runCmd, DefaultFirewallUnitName) {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("%s is not active; cidirect0 direct egress isolation cannot be verified", DefaultFirewallUnitName),
			Remediation: remediation,
		}
	}

	ipv4Bins := []string{"iptables", "/usr/sbin/iptables", "/sbin/iptables"}
	ipv6Bins := []string{"ip6tables", "/usr/sbin/ip6tables", "/sbin/ip6tables"}

	ipv4Input, err := runFirewallChainDump(ctx, runCmd, ipv4Bins, "CI-RUNNERS-INPUT")
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("inspect IPv4 CI-RUNNERS-INPUT for cidirect0: %v", err),
			Remediation: remediation,
		}
	}
	ipv4User, err := runFirewallChainDump(ctx, runCmd, ipv4Bins, "DOCKER-USER")
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("inspect IPv4 DOCKER-USER for cidirect0: %v", err),
			Remediation: remediation,
		}
	}
	ipv6Input, err := runFirewallChainDump(ctx, runCmd, ipv6Bins, "CI-RUNNERS-INPUT")
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("inspect IPv6 CI-RUNNERS-INPUT for cidirect0: %v", err),
			Remediation: remediation,
		}
	}
	ipv6User, err := runFirewallChainDump(ctx, runCmd, ipv6Bins, "DOCKER-USER")
	if err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("inspect IPv6 DOCKER-USER for cidirect0: %v", err),
			Remediation: remediation,
		}
	}

	if err := network.ValidateDirectFirewallRules(ipv4Input, ipv4User, ipv6Input, ipv6User); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      err.Error(),
			Remediation: remediation,
		}
	}
	if out, err := runCmd(ctx, "docker", "network", "inspect", network.DirectBridgeName); err != nil {
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("Docker network %s not found or unreadable: %v", network.DirectBridgeName, formatCmdError("docker network inspect "+network.DirectBridgeName, out, err)),
			Remediation: remediation,
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("%s is active, IPv4/IPv6 %s firewall isolation rules are present, and Docker network %s exists", DefaultFirewallUnitName, network.DirectBridgeName, network.DirectBridgeName),
	}
}

func runFirewallChainDump(ctx context.Context, runCmd CommandRunner, bins []string, chain string) (string, error) {
	var lastErr error
	for _, bin := range bins {
		out, err := runCmd(ctx, bin, "-S", chain)
		if err == nil {
			return string(out), nil
		}
		lastErr = formatCmdError(bin+" -S "+chain, out, err)
		if !errors.Is(err, exec.ErrNotFound) {
			return "", lastErr
		}
	}
	return "", lastErr
}

func detectDockerFirewallBackend(ctx context.Context, fsys FS, runCmd CommandRunner, daemonJSONPath string) string {
	out, err := runCmd(ctx, "docker", "info", "--format", "{{.FirewallBackend.Driver}}")
	if err == nil {
		driver := strings.TrimSpace(string(out))
		if driver != "" && driver != "<no value>" {
			return driver
		}
	}
	data, err := fsys.ReadFile(daemonJSONPath)
	if err == nil {
		var cfg dockerDaemonConfig
		if json.Unmarshal(data, &cfg) == nil && strings.TrimSpace(cfg.FirewallBackend) != "" {
			return strings.TrimSpace(cfg.FirewallBackend)
		}
	}
	return "iptables"
}

func isSystemdUnitActive(ctx context.Context, runCmd CommandRunner, unit string) bool {
	out, err := runCmd(ctx, "systemctl", "is-active", unit)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "active")
}

func hasXTPhysdevSupport(ctx context.Context, fsys FS, runCmd CommandRunner) bool {
	if _, err := fsys.Stat("/sys/module/xt_physdev"); err == nil {
		return true
	}
	if data, err := fsys.ReadFile("/proc/modules"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "xt_physdev ") || strings.TrimSpace(line) == "xt_physdev" {
				return true
			}
		}
	}
	for _, bin := range []string{"modprobe", "/usr/sbin/modprobe", "/sbin/modprobe"} {
		if _, err := runCmd(ctx, bin, "--dry-run", "xt_physdev"); err == nil {
			return true
		}
	}
	return false
}

func checkWindowsKeepaliveTask(ctx context.Context, isWSL bool, runCmd CommandRunner, taskName string) CheckResult {
	const name = "windows_keepalive_task"
	remediation := fmt.Sprintf("Run windows/install-tasks.ps1 from PowerShell to register the %q scheduled task.", taskName)
	if !isWSL {
		return CheckResult{
			Name:        name,
			Status:      StatusSkip,
			Detail:      "non-WSL environment detected; skipping Windows keepalive scheduled task check",
			Remediation: remediation,
		}
	}
	out, err := runCmd(ctx, "schtasks.exe", "/Query", "/TN", taskName)
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return CheckResult{
			Name:        name,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("scheduled task %q not found or unreadable: %s", taskName, detail),
			Remediation: remediation,
		}
	}
	return CheckResult{
		Name:   name,
		Status: StatusPass,
		Detail: fmt.Sprintf("Windows scheduled task %q is registered", taskName),
	}
}

func stripInlineComment(s string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#', ';':
			if !inSingle && !inDouble {
				return s[:i]
			}
		}
	}
	return s
}
