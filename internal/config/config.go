package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// SlotClass identifies a runner slot capacity class.
type SlotClass string

const (
	SlotLittle SlotClass = "little"
	SlotBig    SlotClass = "big"
	SlotMega   SlotClass = "mega"
)

// RuntimeProfile selects the sandbox runtime profile for runner pods.
type RuntimeProfile string

const (
	RuntimeKataDragonball RuntimeProfile = "kata-dragonball"
	RuntimeKataVZ         RuntimeProfile = "kata-vz"
	RuntimeSysbox         RuntimeProfile = "sysbox"
	RuntimeTart           RuntimeProfile = "tart"
	RuntimeQEMU           RuntimeProfile = "qemu"
	RuntimeHyperV         RuntimeProfile = "hyperv"
)

// MaxTartConcurrentVMs is the Apple Virtualization.framework per-host limit for macOS VMs.
const MaxTartConcurrentVMs = 2

// EgressMode selects the network egress policy for runner pods.
type EgressMode string

const (
	EgressModeAllowlist EgressMode = "allowlist"
	EgressModeDirect    EgressMode = "direct"
)

const (
	OCIRuntimeKataDragonball = "io.containerd.kata-rs.v2"
	OCIRuntimeKataVZ         = "io.containerd.kata.v2"
	OCIRuntimeSysbox         = "sysbox-runc"
)

// DefaultCacheMaxGB is the default host cache size limit in GiB.
const DefaultCacheMaxGB = 20

// SlotSpec defines capacity and runtime limits for one slot class.
type SlotSpec struct {
	Count             int `yaml:"count"`
	CPUs              int `yaml:"cpus"`
	MemoryMiB         int `yaml:"memory_mib"`
	MaxBusySeconds    int `yaml:"max_busy_seconds"`
	StealAfterSeconds int `yaml:"steal_after_seconds"`
}

// SlotsConfig holds per-class runner slot definitions.
type SlotsConfig struct {
	Little SlotSpec `yaml:"little"`
	Big    SlotSpec `yaml:"big"`
	Mega   SlotSpec `yaml:"mega"`
}

// Paths stores resolved filesystem locations for config, state, and runtime files.
type Paths struct {
	ConfigFile       string `yaml:"config_file"`
	StateDir         string `yaml:"state_dir"`
	APITokenFile     string `yaml:"api_token_file"`
	DataBinDir       string `yaml:"data_bin_dir"`
	MachineLimitsDir string `yaml:"machine_limits_dir"`
	RunDir           string `yaml:"run_dir"`
	PATDir           string `yaml:"pat_dir"`
	ControlSocket    string `yaml:"control_socket"`
	PauseFile        string `yaml:"pause_file"`
}

// VMConfig holds settings for native VM runtime profiles (tart, qemu, hyperv).
type VMConfig struct {
	BaseImage  string `yaml:"base_image,omitempty"`
	WorkDir    string `yaml:"work_dir,omitempty"`
	Binary     string `yaml:"binary,omitempty"`
	SwitchName string `yaml:"switch_name,omitempty"`
	Headless   *bool  `yaml:"headless,omitempty"`
	SSHUser    string `yaml:"ssh_user,omitempty"`
	SSHKeyPath string `yaml:"ssh_key_path,omitempty"`
}

// Config holds the full ci-runners configuration.
type Config struct {
	HostTag                 string                `yaml:"host_tag"`
	RuntimeProfile          RuntimeProfile        `yaml:"runtime_profile"`
	RunnerImage             string                `yaml:"runner_image,omitempty"`
	VM                      VMConfig              `yaml:"vm,omitempty"`
	EgressMode              EgressMode            `yaml:"egress_mode,omitempty"`
	RepoEgressModes         map[string]EgressMode `yaml:"repo_egress_modes,omitempty"`
	CacheMaxGB              int                   `yaml:"cache_max_gb"`
	Repos                   []string              `yaml:"repos"`
	Slots                   SlotsConfig           `yaml:"slots"`
	LabelAliases            map[string]SlotClass  `yaml:"label_aliases"`
	PoolMemoryMiB           int                   `yaml:"pool_memory_mib,omitempty"`
	PoolCPUs                int                   `yaml:"pool_cpus,omitempty"`
	ProfileMemoryHeadroom   float64               `yaml:"profile_memory_headroom,omitempty"`
	ProfileMinMemoryMiB     int                   `yaml:"profile_min_memory_mib,omitempty"`
	MemoryFloorMiB          int                   `yaml:"memory_floor_mib"`
	MaxLoadAvg              float64               `yaml:"max_load_avg"`
	PollIntervalSeconds     int                   `yaml:"poll_interval_seconds"`
	IdlePollIntervalSeconds int                   `yaml:"idle_poll_interval_seconds"`
	BootGraceSeconds        int                   `yaml:"boot_grace_seconds"`
	ClaimDelaySeconds       int                   `yaml:"claim_delay_seconds"`
	ColdQuietTicks          int                   `yaml:"cold_quiet_ticks"`
	MegaDrainWarnSeconds    int                   `yaml:"mega_drain_warn_seconds"`
	MaxBusySeconds          int                   `yaml:"max_busy_seconds"`
	ControlAddr             string                `yaml:"control_addr"`
	ControlSocket           string                `yaml:"control_socket"`
	Paths                   Paths                 `yaml:"paths"`
	Forge                   map[string]yaml.Node  `yaml:"forge,omitempty"`
}

var (
	ownerRe       = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)
	repoRe        = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	imageTagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	imageDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ResolvePaths computes default XDG and container runtime paths from the environment.
func ResolvePaths() Paths {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.Getenv("HOME")
	}

	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}

	xdgState := os.Getenv("XDG_STATE_HOME")
	if xdgState == "" {
		xdgState = filepath.Join(home, ".local", "state")
	}

	xdgData := os.Getenv("XDG_DATA_HOME")
	if xdgData == "" {
		xdgData = filepath.Join(home, ".local", "share")
	}

	stateDir := filepath.Join(xdgState, "ci-runners")

	return Paths{
		ConfigFile:       filepath.Join(xdgConfig, "ci-runners", "config.yaml"),
		StateDir:         stateDir,
		APITokenFile:     filepath.Join(stateDir, "api.token"),
		DataBinDir:       filepath.Join(xdgData, "ci-runners", "bin", "ci-runners"),
		MachineLimitsDir: filepath.Join(xdgConfig, "machine-limits"),
		RunDir:           "/run/ci-runners",
		PATDir:           "/run/ci-runners/pat.d",
		ControlSocket:    "/run/ci-runners/api.sock",
		PauseFile:        "/run/ci-runners/paused",
	}
}

// DefaultConfig returns a Config populated with Phase 1 defaults.
func DefaultConfig() Config {
	numCPU := runtime.NumCPU()
	megaCPUs := max(numCPU-2, 1)

	return Config{
		RuntimeProfile: RuntimeKataDragonball,
		EgressMode:     EgressModeAllowlist,
		CacheMaxGB:     DefaultCacheMaxGB,
		Slots: SlotsConfig{
			Little: SlotSpec{
				Count:          2,
				CPUs:           4,
				MemoryMiB:      4096,
				MaxBusySeconds: 2700,
			},
			Big: SlotSpec{
				Count:             2,
				CPUs:              4,
				MemoryMiB:         8192,
				MaxBusySeconds:    2700,
				StealAfterSeconds: 30,
			},
			Mega: SlotSpec{
				Count:          0,
				CPUs:           megaCPUs,
				MemoryMiB:      16384,
				MaxBusySeconds: 21600,
			},
		},
		LabelAliases:            map[string]SlotClass{},
		MemoryFloorMiB:          2048,
		MaxLoadAvg:              float64(numCPU),
		PollIntervalSeconds:     20,
		IdlePollIntervalSeconds: 30,
		BootGraceSeconds:        90,
		ClaimDelaySeconds:       0,
		ColdQuietTicks:          3,
		MegaDrainWarnSeconds:    1800,
		MaxBusySeconds:          2700,
		ControlAddr:             "127.0.0.1:47291",
		ControlSocket:           "/run/ci-runners/api.sock",
		Paths:                   ResolvePaths(),
	}
}

// Parse layers YAML configuration onto DefaultConfig and validates the result.
func Parse(data []byte) (Config, error) {
	cfg := DefaultConfig()
	defaultPaths := cfg.Paths
	defaultSock := cfg.ControlSocket

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("parse config yaml: %w", err)
		}
	} else {
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			if err == nil {
				return Config{}, errors.New("parse config yaml: unexpected trailing YAML document")
			}
			return Config{}, fmt.Errorf("parse config yaml: %w", err)
		}
	}

	syncDerivedPaths(&cfg, defaultPaths, defaultSock)

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Load reads config from path (or the resolved XDG ConfigFile when path is empty),
// layers it onto DefaultConfig, and validates it.
func Load(filePath string) (Config, error) {
	if filePath == "" {
		filePath = ResolvePaths().ConfigFile
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", filePath, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return Config{}, err
	}
	cfg.Paths.ConfigFile = filePath
	return cfg, nil
}

func syncDerivedPaths(cfg *Config, defaultPaths Paths, defaultSock string) {
	if cfg.Paths.StateDir != defaultPaths.StateDir && cfg.Paths.APITokenFile == defaultPaths.APITokenFile {
		cfg.Paths.APITokenFile = filepath.Join(cfg.Paths.StateDir, "api.token")
	}

	if cfg.Paths.RunDir != defaultPaths.RunDir {
		if cfg.Paths.PATDir == defaultPaths.PATDir {
			cfg.Paths.PATDir = path.Join(cfg.Paths.RunDir, "pat.d")
		}
		if cfg.Paths.PauseFile == defaultPaths.PauseFile {
			cfg.Paths.PauseFile = path.Join(cfg.Paths.RunDir, "paused")
		}
		if cfg.Paths.ControlSocket == defaultPaths.ControlSocket && cfg.ControlSocket == defaultSock {
			cfg.Paths.ControlSocket = path.Join(cfg.Paths.RunDir, "api.sock")
			cfg.ControlSocket = cfg.Paths.ControlSocket
		}
	}

	if cfg.ControlSocket != defaultSock && cfg.Paths.ControlSocket == defaultPaths.ControlSocket {
		cfg.Paths.ControlSocket = cfg.ControlSocket
	} else if cfg.Paths.ControlSocket != defaultPaths.ControlSocket && cfg.ControlSocket == defaultSock {
		cfg.ControlSocket = cfg.Paths.ControlSocket
	}
}

// IsValid reports whether p is a supported runtime profile.
func (p RuntimeProfile) IsValid() bool {
	switch p {
	case RuntimeKataDragonball, RuntimeKataVZ, RuntimeSysbox, RuntimeTart, RuntimeQEMU, RuntimeHyperV:
		return true
	default:
		return false
	}
}

// IsVM reports whether p runs jobs in a native VM rather than a container sandbox.
func (p RuntimeProfile) IsVM() bool {
	switch p {
	case RuntimeTart, RuntimeQEMU, RuntimeHyperV:
		return true
	default:
		return false
	}
}

// TargetOSLabel returns the runner OS label for p.
func (p RuntimeProfile) TargetOSLabel() string {
	switch p {
	case RuntimeTart:
		return "macOS"
	case RuntimeQEMU, RuntimeHyperV:
		return "Windows"
	default:
		return "Linux"
	}
}

// OCIRuntime returns the Docker OCI runtime name for p.
func (p RuntimeProfile) OCIRuntime() string {
	switch p {
	case "", RuntimeKataDragonball:
		return OCIRuntimeKataDragonball
	case RuntimeKataVZ:
		return OCIRuntimeKataVZ
	case RuntimeSysbox:
		return OCIRuntimeSysbox
	default:
		return ""
	}
}

// EffectiveRuntimeProfile returns c.RuntimeProfile or RuntimeKataDragonball when empty.
func (c Config) EffectiveRuntimeProfile() RuntimeProfile {
	if c.RuntimeProfile == "" {
		return RuntimeKataDragonball
	}
	return c.RuntimeProfile
}

// IsValid reports whether m is a supported egress mode.
func (m EgressMode) IsValid() bool {
	switch m {
	case EgressModeAllowlist, EgressModeDirect:
		return true
	default:
		return false
	}
}

// EffectiveEgressMode returns the egress mode for repo, falling back to the
// global EgressMode or EgressModeAllowlist when unset.
func (c Config) EffectiveEgressMode(repo string) EgressMode {
	if mode, ok := c.RepoEgressModes[repo]; ok && mode != "" {
		return mode
	}
	if c.EgressMode != "" {
		return c.EgressMode
	}
	return EgressModeAllowlist
}

// UsesDirectEgress reports whether the global mode or any repository override
// enables direct egress.
func (c Config) UsesDirectEgress() bool {
	if c.EgressMode == EgressModeDirect {
		return true
	}
	for _, mode := range c.RepoEgressModes {
		if mode == EgressModeDirect {
			return true
		}
	}
	return false
}

// CacheMaxBytes returns the configured host cache size limit in bytes, or 0 when non-positive.
func (c Config) CacheMaxBytes() int64 {
	if c.CacheMaxGB <= 0 {
		return 0
	}
	return int64(c.CacheMaxGB) << 30
}

func isValidSlotClass(class SlotClass) bool {
	switch class {
	case SlotLittle, SlotBig, SlotMega:
		return true
	default:
		return false
	}
}

// SlotSpecFor returns the SlotSpec for class and whether class is known.
func (c Config) SlotSpecFor(class SlotClass) (SlotSpec, bool) {
	switch class {
	case SlotLittle:
		return c.Slots.Little, true
	case SlotBig:
		return c.Slots.Big, true
	case SlotMega:
		return c.Slots.Mega, true
	default:
		return SlotSpec{}, false
	}
}

func (c Config) isSlotEnabled(class SlotClass) bool {
	spec, ok := c.SlotSpecFor(class)
	return ok && spec.Count > 0
}

// IsReservedLabel reports whether label matches a built-in runner label.
func IsReservedLabel(label string) bool {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "self-hosted", "linux", "macos", "windows", "x64", "arm64",
		"little", "big", "mega",
		"ubuntu-latest", "macos-latest", "windows-latest":
		return true
	default:
		return false
	}
}

func hostArchLabel(goarch string) string {
	switch goarch {
	case "amd64":
		return "X64"
	case "arm64":
		return "ARM64"
	default:
		return ""
	}
}

// NodeLabels returns the self-hosted Linux runner labels for this host.
// It includes architecture, enabled slot classes, host tag, and active aliases.
func (c Config) NodeLabels() []string {
	return c.nodeLabelsForArch(runtime.GOARCH)
}

func (c Config) nodeLabelsForArch(goarch string) []string {
	osLabel := c.EffectiveRuntimeProfile().TargetOSLabel()
	labels := []string{"self-hosted", osLabel}
	seen := map[string]bool{
		"self-hosted":            true,
		strings.ToLower(osLabel): true,
	}

	if arch := hostArchLabel(goarch); arch != "" {
		key := strings.ToLower(arch)
		if !seen[key] {
			labels = append(labels, arch)
			seen[key] = true
		}
	}

	for _, class := range []SlotClass{SlotLittle, SlotBig, SlotMega} {
		if c.isSlotEnabled(class) {
			name := string(class)
			key := strings.ToLower(name)
			if !seen[key] {
				labels = append(labels, name)
				seen[key] = true
			}
		}
	}

	if tag := strings.TrimSpace(c.HostTag); tag != "" && !IsReservedLabel(tag) {
		key := strings.ToLower(tag)
		if !seen[key] {
			labels = append(labels, tag)
			seen[key] = true
		}
	}

	aliases := make([]string, 0, len(c.LabelAliases))
	for alias, target := range c.LabelAliases {
		trimmed := strings.TrimSpace(alias)
		if trimmed == "" || IsReservedLabel(trimmed) || !c.isSlotEnabled(target) {
			continue
		}
		aliases = append(aliases, trimmed)
	}
	sort.Strings(aliases)

	for _, alias := range aliases {
		key := strings.ToLower(alias)
		if !seen[key] {
			labels = append(labels, alias)
			seen[key] = true
		}
	}

	return labels
}

// ResolveLabel maps an exact direct slot class name or configured label alias
// to its target SlotClass.
func (c Config) ResolveLabel(label string) (SlotClass, bool) {
	direct := SlotClass(label)
	if isValidSlotClass(direct) {
		return direct, true
	}
	target, ok := c.LabelAliases[label]
	if !ok || !isValidSlotClass(target) {
		return "", false
	}
	return target, true
}

// MaxBusyFor returns the effective busy timeout duration for class, falling back
// to Config.MaxBusySeconds when the per-slot override is not positive.
func (c Config) MaxBusyFor(class SlotClass) time.Duration {
	if spec, ok := c.SlotSpecFor(class); ok && spec.MaxBusySeconds > 0 {
		return time.Duration(spec.MaxBusySeconds) * time.Second
	}
	if c.MaxBusySeconds > 0 {
		return time.Duration(c.MaxBusySeconds) * time.Second
	}
	return 0
}

// DecodeForgeConfig decodes provider-specific configuration from c.Forge into target
// using strict unknown-field checking. It returns (false, nil) when no section exists.
func (c Config) DecodeForgeConfig(provider string, target any) (bool, error) {
	if target == nil {
		return false, errors.New("decode forge config: nil target")
	}
	key := strings.ToLower(strings.TrimSpace(provider))
	if key == "" {
		return false, nil
	}
	for k, node := range c.Forge {
		if strings.ToLower(strings.TrimSpace(k)) != key {
			continue
		}
		if node.Kind == 0 || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
			return false, nil
		}
		raw, err := yaml.Marshal(&node)
		if err != nil {
			return true, fmt.Errorf("marshal forge.%s config: %w", key, err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(target); err != nil && !errors.Is(err, io.EOF) {
			return true, fmt.Errorf("decode forge.%s config: %w", key, err)
		}
		return true, nil
	}
	return false, nil
}

// Validate checks slot counts, resource limits, repository names, and alias targets.
func (c Config) Validate() error {
	var errs []error

	if c.RuntimeProfile != "" && !c.RuntimeProfile.IsValid() {
		errs = append(errs, fmt.Errorf("invalid runtime_profile %q", c.RuntimeProfile))
	}
	if c.RunnerImage != "" && !validRunnerImage(c.RunnerImage) {
		errs = append(errs, fmt.Errorf("invalid runner_image %q", c.RunnerImage))
	}
	if c.VM.BaseImage != "" && !validVMBaseImage(c.VM.BaseImage) {
		errs = append(errs, fmt.Errorf("invalid vm.base_image %q", c.VM.BaseImage))
	}
	if c.EgressMode != "" && !c.EgressMode.IsValid() {
		errs = append(errs, fmt.Errorf("invalid egress_mode %q", c.EgressMode))
	}
	for repo, mode := range c.RepoEgressModes {
		if !ValidOwnerRepo(repo) {
			errs = append(errs, fmt.Errorf("invalid repo_egress_modes key %q: expected owner/repo", repo))
		}
		if !mode.IsValid() {
			errs = append(errs, fmt.Errorf("repo_egress_modes[%q] has invalid egress mode %q", repo, mode))
		}
	}

	if c.Slots.Big.Count < 1 {
		errs = append(errs, fmt.Errorf("slots.big.count must be >= 1 (got %d)", c.Slots.Big.Count))
	}

	type namedSlot struct {
		name string
		spec SlotSpec
	}
	slots := []namedSlot{
		{name: string(SlotLittle), spec: c.Slots.Little},
		{name: string(SlotBig), spec: c.Slots.Big},
		{name: string(SlotMega), spec: c.Slots.Mega},
	}

	for _, s := range slots {
		if s.spec.Count < 0 {
			errs = append(errs, fmt.Errorf("slots.%s.count must be >= 0 (got %d)", s.name, s.spec.Count))
		}
		if s.spec.CPUs < 0 {
			errs = append(errs, fmt.Errorf("slots.%s.cpus must be >= 0 (got %d)", s.name, s.spec.CPUs))
		}
		if s.spec.StealAfterSeconds < 0 {
			errs = append(errs, fmt.Errorf("slots.%s.steal_after_seconds must be >= 0 (got %d)", s.name, s.spec.StealAfterSeconds))
		}
		if s.spec.Count > 0 {
			if s.spec.MemoryMiB <= 0 {
				errs = append(errs, fmt.Errorf("slots.%s.memory_mib must be > 0 when enabled (got %d)", s.name, s.spec.MemoryMiB))
			}
			if s.spec.MaxBusySeconds <= 0 {
				errs = append(errs, fmt.Errorf("slots.%s.max_busy_seconds must be > 0 when enabled (got %d)", s.name, s.spec.MaxBusySeconds))
			}
		}
	}

	if c.PoolMemoryMiB < 0 {
		errs = append(errs, fmt.Errorf("pool_memory_mib must be >= 0 (got %d)", c.PoolMemoryMiB))
	}
	if c.PoolCPUs < 0 {
		errs = append(errs, fmt.Errorf("pool_cpus must be >= 0 (got %d)", c.PoolCPUs))
	}
	if c.ProfileMemoryHeadroom < 0 {
		errs = append(errs, fmt.Errorf("profile_memory_headroom must be >= 0 (got %v)", c.ProfileMemoryHeadroom))
	}
	if c.ProfileMinMemoryMiB < 0 {
		errs = append(errs, fmt.Errorf("profile_min_memory_mib must be >= 0 (got %d)", c.ProfileMinMemoryMiB))
	}
	if c.MemoryFloorMiB < 0 {
		errs = append(errs, fmt.Errorf("memory_floor_mib must be >= 0 (got %d)", c.MemoryFloorMiB))
	}
	if c.BootGraceSeconds < 0 {
		errs = append(errs, fmt.Errorf("boot_grace_seconds must be >= 0 (got %d)", c.BootGraceSeconds))
	}
	if c.ClaimDelaySeconds < 0 {
		errs = append(errs, fmt.Errorf("claim_delay_seconds must be >= 0 (got %d)", c.ClaimDelaySeconds))
	}
	if c.MegaDrainWarnSeconds < 0 {
		errs = append(errs, fmt.Errorf("mega_drain_warn_seconds must be >= 0 (got %d)", c.MegaDrainWarnSeconds))
	}
	if c.PollIntervalSeconds < 0 {
		errs = append(errs, fmt.Errorf("poll_interval_seconds must be >= 0 (got %d)", c.PollIntervalSeconds))
	}
	if c.IdlePollIntervalSeconds < 0 {
		errs = append(errs, fmt.Errorf("idle_poll_interval_seconds must be >= 0 (got %d)", c.IdlePollIntervalSeconds))
	}
	if c.ColdQuietTicks < 0 {
		errs = append(errs, fmt.Errorf("cold_quiet_ticks must be >= 0 (got %d)", c.ColdQuietTicks))
	}
	if c.MaxBusySeconds < 0 {
		errs = append(errs, fmt.Errorf("max_busy_seconds must be >= 0 (got %d)", c.MaxBusySeconds))
	}
	const maxCacheMaxGB int64 = math.MaxInt64 >> 30
	if c.CacheMaxGB < 1 {
		errs = append(errs, fmt.Errorf("cache_max_gb must be >= 1 (got %d)", c.CacheMaxGB))
	} else if int64(c.CacheMaxGB) > maxCacheMaxGB {
		errs = append(errs, fmt.Errorf("cache_max_gb must be <= %d (got %d)", maxCacheMaxGB, c.CacheMaxGB))
	}

	hostTagLower := strings.ToLower(strings.TrimSpace(c.HostTag))
	if hostTagLower != "" && IsReservedLabel(hostTagLower) {
		errs = append(errs, fmt.Errorf("host_tag %q conflicts with reserved label", c.HostTag))
	}

	for _, full := range c.Repos {
		if !ValidOwnerRepo(full) {
			errs = append(errs, fmt.Errorf("invalid repo %q: expected owner/repo", full))
		}
	}

	aliases := make([]string, 0, len(c.LabelAliases))
	for alias := range c.LabelAliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	seenAliases := make(map[string]string, len(aliases))
	for _, alias := range aliases {
		target := c.LabelAliases[alias]
		trimmed := strings.TrimSpace(alias)
		if trimmed == "" {
			errs = append(errs, errors.New("label_aliases contains an empty alias key"))
			continue
		}
		lower := strings.ToLower(trimmed)
		if IsReservedLabel(lower) {
			errs = append(errs, fmt.Errorf("label_aliases[%q] conflicts with reserved label", alias))
		}
		if hostTagLower != "" && lower == hostTagLower {
			errs = append(errs, fmt.Errorf("label_aliases[%q] conflicts with host_tag %q", alias, c.HostTag))
		}
		if prev, exists := seenAliases[lower]; exists {
			errs = append(errs, fmt.Errorf("label_aliases[%q] duplicates %q case-insensitively", alias, prev))
		} else {
			seenAliases[lower] = alias
		}
		if !isValidSlotClass(target) {
			errs = append(errs, fmt.Errorf("label_aliases[%q] targets unknown slot class %q", alias, target))
		}
	}

	if len(c.Forge) > 0 {
		seenForge := make(map[string]string, len(c.Forge))
		for k := range c.Forge {
			trimmed := strings.TrimSpace(k)
			if trimmed == "" {
				errs = append(errs, errors.New("forge contains an empty provider key"))
				continue
			}
			lower := strings.ToLower(trimmed)
			if prev, exists := seenForge[lower]; exists {
				errs = append(errs, fmt.Errorf("forge[%q] duplicates %q case-insensitively", k, prev))
			} else {
				seenForge[lower] = k
			}
		}
	}

	return errors.Join(errs...)
}

func validRunnerImage(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	if strings.Contains(s, "//") {
		return false
	}
	namePart := s
	if idx := strings.IndexByte(s, '@'); idx >= 0 {
		if strings.IndexByte(s[idx+1:], '@') >= 0 {
			return false
		}
		if !imageDigestRe.MatchString(s[idx+1:]) {
			return false
		}
		namePart = s[:idx]
	}
	if namePart == "" || strings.HasPrefix(namePart, "/") || strings.HasSuffix(namePart, "/") {
		return false
	}
	if lastColon := strings.LastIndexByte(namePart, ':'); lastColon > strings.LastIndexByte(namePart, '/') {
		tag := namePart[lastColon+1:]
		if !imageTagRe.MatchString(tag) {
			return false
		}
		namePart = namePart[:lastColon]
	}
	if namePart == "" {
		return false
	}
	for _, seg := range strings.Split(namePart, "/") {
		if seg == "" || seg == ".." {
			return false
		}
	}
	return true
}

func validVMBaseImage(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return false
		}
	}
	return true
}

// ValidOwner reports whether owner matches GitHub owner syntax.
func ValidOwner(owner string) bool {
	return ownerRe.MatchString(owner)
}

// NormalizeOwner validates owner against ValidOwner and returns its lowercase key.
func NormalizeOwner(owner string) (string, error) {
	if !ValidOwner(owner) {
		return "", fmt.Errorf("invalid owner %q", owner)
	}
	return strings.ToLower(owner), nil
}

// ParseOwnerRepo validates full as "owner/repo" and returns owner, repo, and lowercase ownerKey.
func ParseOwnerRepo(full string) (owner, repo, ownerKey string, err error) {
	if strings.Count(full, "/") != 1 {
		return "", "", "", fmt.Errorf("invalid repo %q: expected owner/repo", full)
	}
	owner, repo, ok := strings.Cut(full, "/")
	if !ok || !ValidOwner(owner) || repo == "" || repo == "." || repo == ".." || !repoRe.MatchString(repo) {
		return "", "", "", fmt.Errorf("invalid repo %q: expected owner/repo", full)
	}
	return owner, repo, strings.ToLower(owner), nil
}

// ValidOwnerRepo reports whether full is a valid "owner/repo" slug.
func ValidOwnerRepo(full string) bool {
	_, _, _, err := ParseOwnerRepo(full)
	return err == nil
}
