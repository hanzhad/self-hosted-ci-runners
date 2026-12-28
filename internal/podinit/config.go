package podinit

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// EgressModeAllowlist routes pod traffic through ci-egress and local NXDOMAIN DNS.
	EgressModeAllowlist = "allowlist"
	// EgressModeDirect routes pod traffic directly over cidirect0 with public DNS.
	EgressModeDirect = "direct"

	// DefaultNoProxy bypasses the egress proxy for loopback and pod/inner-docker CIDRs.
	DefaultNoProxy = "localhost,127.0.0.1,::1,.localhost,10.249.0.0/16,10.250.0.0/16"

	DefaultEphemeralSizeGB   = 32
	DefaultRunnerUID         = 1001
	DefaultRunnerGID         = 1001
	DefaultScratchDir        = "/mnt/pod-scratch"
	DefaultEphemeralDir      = "/mnt/ephemeral"
	DefaultCacheDir          = "/mnt/cache"
	DefaultToolcacheDir      = "/opt/hostedtoolcache"
	DefaultDockerPublicSock  = "/var/run/docker.sock"
	DefaultDockerInternalDir = "/run/docker-internal"
	DefaultRunnerHome        = "/home/runner"
	DefaultRunnerBin         = "/home/runner/actions-runner/bin/Runner.Listener"
)

// PodConfig holds runtime settings for ci-pod-init inside a runner pod.
type PodConfig struct {
	RuntimeProfile    string
	EgressMode        string
	EgressProxy       string
	RegistryMirror    string
	NoProxy           string
	EphemeralSizeGB   int
	CPUs              int
	Repo              string
	JITConfig         string
	RunnerUID         int
	RunnerGID         int
	ScratchDir        string
	EphemeralDir      string
	CacheDir          string
	ToolcacheDir      string
	DockerPublicSock  string
	DockerInternalDir string
	RunnerHome        string
	RunnerBin         string
}

// ConfigFromEnv builds PodConfig from environment variables with defaults.
func ConfigFromEnv(getenv func(string) string) PodConfig {
	ephemeralGB := DefaultEphemeralSizeGB
	if raw := strings.TrimSpace(getenv("EPHEMERAL_SIZE_GB")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 512 {
			ephemeralGB = v
		}
	}
	cpus := 2
	if raw := strings.TrimSpace(getenv("CI_CPUS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 {
			cpus = v
		}
	}
	noProxy := strings.TrimSpace(getenv("NO_PROXY"))
	if noProxy == "" {
		noProxy = DefaultNoProxy
	}
	runtimeProfile := strings.TrimSpace(getenv("CI_RUNTIME_PROFILE"))
	if runtimeProfile == "" {
		runtimeProfile = "kata-dragonball"
	}
	egressMode := normalizeEgressMode(getenv("EGRESS_MODE"))
	return PodConfig{
		RuntimeProfile:    runtimeProfile,
		EgressMode:        egressMode,
		EgressProxy:       strings.TrimSpace(getenv("CI_EGRESS_PROXY")),
		RegistryMirror:    strings.TrimSpace(getenv("CI_REGISTRY_MIRROR")),
		NoProxy:           noProxy,
		EphemeralSizeGB:   ephemeralGB,
		CPUs:              cpus,
		Repo:              strings.TrimSpace(getenv("CI_REPO")),
		JITConfig:         strings.TrimSpace(getenv("JITCONFIG")),
		RunnerUID:         DefaultRunnerUID,
		RunnerGID:         DefaultRunnerGID,
		ScratchDir:        DefaultScratchDir,
		EphemeralDir:      DefaultEphemeralDir,
		CacheDir:          DefaultCacheDir,
		ToolcacheDir:      DefaultToolcacheDir,
		DockerPublicSock:  DefaultDockerPublicSock,
		DockerInternalDir: DefaultDockerInternalDir,
		RunnerHome:        DefaultRunnerHome,
		RunnerBin:         DefaultRunnerBin,
	}
}

// DockerInternalSock returns the private root-only dockerd socket path.
func (c PodConfig) DockerInternalSock() string {
	dir := c.DockerInternalDir
	if dir == "" {
		dir = DefaultDockerInternalDir
	}
	return filepath.Join(dir, "docker.sock")
}

func normalizeEgressMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), EgressModeDirect) {
		return EgressModeDirect
	}
	return EgressModeAllowlist
}

func (c PodConfig) effectiveEgressMode() string {
	return normalizeEgressMode(c.EgressMode)
}

func (c PodConfig) isDirectEgress() bool {
	return c.effectiveEgressMode() == EgressModeDirect
}

// StartupBanner returns a concise startup diagnostic banner for the active egress mode.
func StartupBanner(cfg PodConfig) string {
	if cfg.isDirectEgress() {
		return "ci-pod-init: egress_mode=direct (CI_RUNNERS_EGRESS_MODE=direct); direct WAN egress via cidirect0 with public DNS and no HTTP proxy.\n"
	}
	return "ci-pod-init: egress_mode=allowlist (CI_RUNNERS_EGRESS_MODE=allowlist); DNS sinkhole and HTTP_PROXY active. For ssh-keyscan (port 22) failures, Playwright HTTP_PROXY timeouts on mocked domains, or 403 allowlist blocks, add the host or switch the repo to egress_mode: direct in config.yaml.\n"
}

// ProxyEnv returns proxy environment variables for the runner and child jobs.
func ProxyEnv(cfg PodConfig) []string {
	if cfg.isDirectEgress() || cfg.EgressProxy == "" {
		return nil
	}
	noProxy := cfg.NoProxy
	if noProxy == "" {
		noProxy = DefaultNoProxy
	}
	return []string{
		"HTTP_PROXY=" + cfg.EgressProxy,
		"HTTPS_PROXY=" + cfg.EgressProxy,
		"http_proxy=" + cfg.EgressProxy,
		"https_proxy=" + cfg.EgressProxy,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
		"NODE_USE_ENV_PROXY=1",
	}
}

func isProxyEnvKey(key string) bool {
	switch key {
	case "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY":
		return true
	default:
		return false
	}
}

// RunnerEnv builds the environment slice for Runner.Listener.
// It strips JITCONFIG, exports CI_RUNNERS_EGRESS_MODE, sets AGENT_TOOLSDIRECTORY
// and XDG_CACHE_HOME, sets PLAYWRIGHT_SKIP_BROWSER_GC=1 to prevent Playwright
// from deleting sibling pods' browsers in the shared XDG_CACHE_HOME cache, and
// omits all proxy variables in direct mode.
func RunnerEnv(cfg PodConfig, baseEnv []string) []string {
	runnerHome := cfg.RunnerHome
	if runnerHome == "" {
		runnerHome = DefaultRunnerHome
	}
	toolcacheDir := cfg.ToolcacheDir
	if toolcacheDir == "" {
		toolcacheDir = DefaultToolcacheDir
	}

	env := make([]string, 0, len(baseEnv)+15)
	for _, kv := range baseEnv {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if key == "JITCONFIG" ||
			key == "CI_RUNNERS_EGRESS_MODE" ||
			key == "AGENT_TOOLSDIRECTORY" ||
			key == "XDG_CACHE_HOME" ||
			key == "PLAYWRIGHT_SKIP_BROWSER_GC" ||
			isProxyEnvKey(key) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+runnerHome,
		"USER=runner",
		"DOCKER_HOST=unix://"+cfg.DockerPublicSock,
		"CI_RUNNERS_EGRESS_MODE="+cfg.effectiveEgressMode(),
		"AGENT_TOOLSDIRECTORY="+toolcacheDir,
		"XDG_CACHE_HOME="+path.Join(runnerHome, ".cache"),
		"PLAYWRIGHT_SKIP_BROWSER_GC=1",
	)
	env = append(env, ProxyEnv(cfg)...)
	return env
}

type daemonAddrPool struct {
	Base string `json:"base"`
	Size int    `json:"size"`
}

type daemonProxies struct {
	HTTPProxy  string `json:"http-proxy,omitempty"`
	HTTPSProxy string `json:"https-proxy,omitempty"`
	NoProxy    string `json:"no-proxy,omitempty"`
}

type dockerDaemonConfig struct {
	DataRoot            string           `json:"data-root"`
	ExecOpts            []string         `json:"exec-opts"`
	BIP                 string           `json:"bip"`
	DefaultAddressPools []daemonAddrPool `json:"default-address-pools"`
	Proxies             *daemonProxies   `json:"proxies,omitempty"`
	RegistryMirrors     []string         `json:"registry-mirrors,omitempty"`
}

// RenderDockerDaemonJSON builds /etc/docker/daemon.json for inner dockerd
// with cgroupfs driver, isolated 10.250.0.0/16 IPAM, hyphenated proxy keys,
// and optional pull-through registry mirror.
func RenderDockerDaemonJSON(cfg PodConfig) ([]byte, error) {
	eph := cfg.EphemeralDir
	if eph == "" {
		eph = DefaultEphemeralDir
	}
	dc := dockerDaemonConfig{
		DataRoot: filepath.Join(eph, "docker"),
		ExecOpts: []string{"native.cgroupdriver=cgroupfs"},
		BIP:      "10.250.0.1/24",
		DefaultAddressPools: []daemonAddrPool{
			{Base: "10.250.128.0/17", Size: 24},
		},
	}
	if !cfg.isDirectEgress() && cfg.EgressProxy != "" {
		noProxy := cfg.NoProxy
		if noProxy == "" {
			noProxy = DefaultNoProxy
		}
		dc.Proxies = &daemonProxies{
			HTTPProxy:  cfg.EgressProxy,
			HTTPSProxy: cfg.EgressProxy,
			NoProxy:    noProxy,
		}
	}
	if cfg.RegistryMirror != "" {
		dc.RegistryMirrors = []string{cfg.RegistryMirror}
	}
	raw, err := json.MarshalIndent(dc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// RenderDockerClientConfigJSON builds ~/.docker/config.json proxy settings for builds and containers.
func RenderDockerClientConfigJSON(cfg PodConfig) ([]byte, error) {
	doc := map[string]any{}
	if !cfg.isDirectEgress() && cfg.EgressProxy != "" {
		noProxy := cfg.NoProxy
		if noProxy == "" {
			noProxy = DefaultNoProxy
		}
		doc["proxies"] = map[string]any{
			"default": map[string]string{
				"httpProxy":  cfg.EgressProxy,
				"httpsProxy": cfg.EgressProxy,
				"noProxy":    noProxy,
			},
		}
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// RenderAptProxyConf builds /etc/apt/apt.conf.d/99proxy.
func RenderAptProxyConf(proxyURL string) string {
	p := strings.TrimSpace(proxyURL)
	if p == "" {
		return ""
	}
	return fmt.Sprintf("Acquire::http::Proxy %q;\nAcquire::https::Proxy %q;\n", p, p)
}

// RenderSudoersProxyConf preserves proxy variables across sudo apt-get invocations.
func RenderSudoersProxyConf() string {
	return "Defaults env_keep += \"HTTP_PROXY HTTPS_PROXY http_proxy https_proxy NO_PROXY no_proxy NODE_USE_ENV_PROXY\"\n"
}
