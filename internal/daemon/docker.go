package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/network"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
)

const (
	// Container labels attached to every spawned ci-runners runner pod.
	LabelRunnerID  = "ci-runners.runner-id"
	LabelSlotClass = "ci-runners.slot-class"
	LabelJobClass  = "ci-runners.job-class"
	LabelRepo      = "ci-runners.repo"
	LabelJobID     = "ci-runners.job-id"

	// DefaultStopTimeoutSeconds is the SIGTERM grace window before SIGKILL.
	DefaultStopTimeoutSeconds = 30
	// DefaultRunnerImage is the default Docker image for spawned runner containers.
	DefaultRunnerImage = "ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest"
	// DefaultKataRuntime is the containerd Kata 4.4+ Dragonball runtime name.
	DefaultKataRuntime = "io.containerd.kata-rs.v2"
	// DefaultKataVZRuntime is the macOS Apple Virtualization Kata runtime name.
	DefaultKataVZRuntime = "io.containerd.kata.v2"
	// DefaultSysboxRuntime is the Sysbox unprivileged container runtime name.
	DefaultSysboxRuntime = "sysbox-runc"
	// DefaultCacheVolume is the shared read-write Docker volume mounted at /mnt/cache.
	DefaultCacheVolume = "ci-runner-cache"
	// DefaultCacheDir is the mount path inside runner pods for the shared host cache.
	DefaultCacheDir = "/mnt/cache"
	// DefaultEphemeralSizeGB is the sparse ext4 disk size allocated inside each Kata pod.
	DefaultEphemeralSizeGB = 32
)

// RunPodSpec describes the Kata micro-VM container configuration for one spawned runner pod.
type RunPodSpec struct {
	Name            string
	Image           string
	RuntimeProfile  config.RuntimeProfile
	Runtime         string
	JITConfig       string
	Repo            string
	JobID           int64
	RunnerID        string
	SlotClass       config.SlotClass
	JobClass        config.SlotClass
	CPUs            int
	MemoryMiB       int
	AutoRemove      bool
	StopTimeout     int
	CacheVolume     string
	ScratchDir      string
	Network         string
	IPv4            string
	EgressMode      config.EgressMode
	EgressProxy     string
	RegistryMirror  string
	EphemeralSizeGB int
}

// DockerClient defines the container lifecycle operations required by the daemon.
type DockerClient interface {
	ListPods(ctx context.Context) ([]scheduler.PodState, error)
	CleanupExitedPods(ctx context.Context) error
	RunPod(ctx context.Context, spec RunPodSpec) error
	StopPod(ctx context.Context, podName string) error
	ForceRemovePod(ctx context.Context, podName string) error
}

// PodMemorySampler samples live memory usage (in MiB) for active runner pods.
type PodMemorySampler interface {
	SamplePodMemoryMiB(ctx context.Context, podNames []string) (map[string]int, error)
}

var _ PodMemorySampler = (*CLIDockerClient)(nil)

// CommandRunner executes an external command and returns combined stdout/stderr output.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// CLIDockerClient implements DockerClient via the docker CLI.
type CLIDockerClient struct {
	Image          string
	RuntimeProfile config.RuntimeProfile
	Runtime        string
	StopTimeout    int
	runCmd         CommandRunner
}

// CLIDockerOption configures a CLIDockerClient.
type CLIDockerOption func(*CLIDockerClient)

// WithDockerImage overrides the Docker image used for newly spawned runners.
func WithDockerImage(image string) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if strings.TrimSpace(image) != "" {
			c.Image = strings.TrimSpace(image)
		}
	}
}

// WithDockerRuntimeProfile sets the runtime profile and its default OCI runtime.
func WithDockerRuntimeProfile(profile config.RuntimeProfile) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if profile.IsValid() {
			c.RuntimeProfile = profile
			c.Runtime = profile.OCIRuntime()
		}
	}
}

// WithRuntime overrides the OCI runtime (default: io.containerd.kata-rs.v2).
func WithRuntime(runtime string) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if strings.TrimSpace(runtime) != "" {
			c.Runtime = strings.TrimSpace(runtime)
		}
	}
}

// WithStopTimeout overrides the container stop timeout in seconds.
func WithStopTimeout(seconds int) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if seconds > 0 {
			c.StopTimeout = seconds
		}
	}
}

// WithCommandRunner overrides command execution (intended for unit tests).
func WithCommandRunner(fn CommandRunner) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if fn != nil {
			c.runCmd = fn
		}
	}
}

// NewCLIDockerClient constructs a CLIDockerClient with Kata 4.4 defaults.
func NewCLIDockerClient(opts ...CLIDockerOption) *CLIDockerClient {
	c := &CLIDockerClient{
		Image:          DefaultRunnerImage,
		RuntimeProfile: config.RuntimeKataDragonball,
		Runtime:        DefaultKataRuntime,
		StopTimeout:    DefaultStopTimeoutSeconds,
		runCmd:         defaultCommandRunner,
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = DefaultStopTimeoutSeconds
	}
	if strings.TrimSpace(c.Image) == "" {
		c.Image = DefaultRunnerImage
	}
	if !c.RuntimeProfile.IsValid() {
		c.RuntimeProfile = config.RuntimeKataDragonball
	}
	if strings.TrimSpace(c.Runtime) == "" {
		c.Runtime = c.RuntimeProfile.OCIRuntime()
	}
	if c.runCmd == nil {
		c.runCmd = defaultCommandRunner
	}
	return c
}

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// BuildRunArgs constructs docker run CLI arguments enforcing AutoRemove=false,
// StopTimeout=30, CI_CPUS, and all five ci-runners container labels.
func (c *CLIDockerClient) BuildRunArgs(spec RunPodSpec) ([]string, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return nil, errors.New("pod name must not be empty")
	}
	if strings.TrimSpace(spec.Repo) == "" {
		return nil, errors.New("pod repo must not be empty")
	}
	if strings.TrimSpace(spec.JITConfig) == "" {
		return nil, errors.New("jitconfig must not be empty")
	}

	if strings.TrimSpace(spec.IPv4) != "" && strings.TrimSpace(spec.Network) == "" {
		return nil, errors.New("pod IPv4 requires a user-defined Network")
	}

	image := strings.TrimSpace(spec.Image)
	if image == "" {
		image = c.Image
	}
	if image == "" {
		image = DefaultRunnerImage
	}

	stopTimeout := spec.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = c.StopTimeout
	}
	if stopTimeout <= 0 {
		stopTimeout = DefaultStopTimeoutSeconds
	}

	runnerID := strings.TrimSpace(spec.RunnerID)
	if runnerID == "" {
		runnerID = spec.Name
	}

	jobClass := spec.JobClass
	if jobClass == "" {
		jobClass = spec.SlotClass
	}

	profile := spec.RuntimeProfile
	if profile == "" {
		profile = c.RuntimeProfile
	}
	if profile == "" {
		profile = config.RuntimeKataDragonball
	}
	if !profile.IsValid() {
		return nil, fmt.Errorf("invalid runtime profile %q", profile)
	}

	clientProfile := c.RuntimeProfile
	if clientProfile == "" {
		clientProfile = config.RuntimeKataDragonball
	}

	runtimeName := strings.TrimSpace(spec.Runtime)
	if runtimeName == "" {
		if spec.RuntimeProfile != "" && spec.RuntimeProfile != clientProfile {
			runtimeName = spec.RuntimeProfile.OCIRuntime()
		} else if strings.TrimSpace(c.Runtime) != "" {
			runtimeName = strings.TrimSpace(c.Runtime)
		} else {
			runtimeName = profile.OCIRuntime()
		}
	}

	cacheVolume := strings.TrimSpace(spec.CacheVolume)
	if cacheVolume == "" {
		cacheVolume = DefaultCacheVolume
	}

	ephemeralGB := spec.EphemeralSizeGB
	if ephemeralGB <= 0 {
		ephemeralGB = DefaultEphemeralSizeGB
	}

	args := []string{
		"run",
		"--detach",
		"--runtime", runtimeName,
		"--name", spec.Name,
		"--stop-timeout", strconv.Itoa(stopTimeout),
	}
	if profile != config.RuntimeSysbox {
		args = append(args,
			"--cap-add=ALL",
			"--security-opt", "seccomp=unconfined",
			"--security-opt", "apparmor=unconfined",
			"--device-cgroup-rule", "b 7:* rwm",
			"--device-cgroup-rule", "c 10:237 rwm",
		)
	}
	args = append(args, "--sysctl", "net.ipv4.ip_forward=1")
	if spec.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(spec.CPUs))
	}
	if spec.MemoryMiB > 0 {
		args = append(args, "--memory", fmt.Sprintf("%dm", spec.MemoryMiB))
	}
	egressMode := spec.EgressMode
	if egressMode == "" {
		egressMode = config.EgressModeAllowlist
	}
	netName := strings.TrimSpace(spec.Network)
	if egressMode == config.EgressModeDirect && netName == "" {
		netName = network.DirectBridgeName
	}
	if netName != "" {
		args = append(args, "--network", netName)
	}
	if ip := strings.TrimSpace(spec.IPv4); ip != "" {
		args = append(args, "--ip", ip)
	}

	args = append(args,
		"--label", fmt.Sprintf("%s=%s", LabelRunnerID, runnerID),
		"--label", fmt.Sprintf("%s=%s", LabelSlotClass, spec.SlotClass),
		"--label", fmt.Sprintf("%s=%s", LabelJobClass, jobClass),
		"--label", fmt.Sprintf("%s=%s", LabelRepo, spec.Repo),
		"--label", fmt.Sprintf("%s=%d", LabelJobID, spec.JobID),
		"--env", fmt.Sprintf("CI_RUNTIME_PROFILE=%s", profile),
		"--env", fmt.Sprintf("JITCONFIG=%s", spec.JITConfig),
		"--env", fmt.Sprintf("CI_CPUS=%d", spec.CPUs),
		"--env", fmt.Sprintf("CI_REPO=%s", spec.Repo),
		"--env", fmt.Sprintf("EPHEMERAL_SIZE_GB=%d", ephemeralGB),
		"--env", fmt.Sprintf("EGRESS_MODE=%s", egressMode),
	)
	if egressMode != config.EgressModeDirect {
		if proxy := strings.TrimSpace(spec.EgressProxy); proxy != "" {
			args = append(args, "--env", fmt.Sprintf("CI_EGRESS_PROXY=%s", proxy))
		}
	}
	if mirror := strings.TrimSpace(spec.RegistryMirror); mirror != "" {
		args = append(args, "--env", fmt.Sprintf("CI_REGISTRY_MIRROR=%s", mirror))
	}
	args = append(args,
		"--volume", fmt.Sprintf("%s:%s:rw", cacheVolume, DefaultCacheDir),
	)
	if scratch := strings.TrimSpace(spec.ScratchDir); scratch != "" {
		args = append(args, "--volume", fmt.Sprintf("%s:/mnt/pod-scratch:rw", scratch))
	}
	args = append(args, image)
	return args, nil
}

// CheckDirectEgressReady verifies that the cidirect0 Docker network exists
// before spawning a pod in direct egress mode. Host IPv4/IPv6 firewall rules
// are verified on the host by sudo ci-runners setup and ci-runners doctor (symmetric
// with ciegress0), because ci-runners runs inside an unprivileged container.
func CheckDirectEgressReady(ctx context.Context, runCmd CommandRunner) error {
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}
	if out, err := runCmd(ctx, "docker", "network", "inspect", network.DirectBridgeName); err != nil {
		return fmt.Errorf(
			"direct egress requires Docker network %s; run sudo ci-runners setup --install-firewall: %w (%s)",
			network.DirectBridgeName,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return nil
}

// RunPod starts a runner container with AutoRemove disabled.
func (c *CLIDockerClient) RunPod(ctx context.Context, spec RunPodSpec) error {
	spec.AutoRemove = false
	args, err := c.BuildRunArgs(spec)
	if err != nil {
		return err
	}
	out, err := c.runCmd(ctx, "docker", args...)
	if err != nil {
		return fmt.Errorf("docker run %q: %w (%s)", spec.Name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ListPods lists currently running ci-runners containers, excluding exited containers.
func (c *CLIDockerClient) ListPods(ctx context.Context) ([]scheduler.PodState, error) {
	args := []string{
		"ps",
		"--no-trunc",
		"--filter", "status=running",
		"--filter", fmt.Sprintf("label=%s", LabelSlotClass),
		"--format", "{{json .}}",
	}
	out, err := c.runCmd(ctx, "docker", args...)
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return parseDockerPSLines(out)
}

// StopPod sends SIGTERM with the configured StopTimeout (30s) and removes the stopped container.
func (c *CLIDockerClient) StopPod(ctx context.Context, podName string) error {
	if strings.TrimSpace(podName) == "" {
		return errors.New("pod name must not be empty")
	}
	stopTimeout := c.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = DefaultStopTimeoutSeconds
	}
	out, err := c.runCmd(ctx, "docker", "stop", "--time", strconv.Itoa(stopTimeout), podName)
	if err != nil && !isNoSuchContainer(string(out), err) {
		return fmt.Errorf("docker stop %q: %w (%s)", podName, err, strings.TrimSpace(string(out)))
	}

	rmOut, rmErr := c.runCmd(ctx, "docker", "rm", "--force", podName)
	if rmErr != nil && !isNoSuchContainer(string(rmOut), rmErr) {
		return fmt.Errorf("docker rm %q: %w (%s)", podName, rmErr, strings.TrimSpace(string(rmOut)))
	}
	return nil
}

// ForceRemovePod forcefully removes a hung runner container.
func (c *CLIDockerClient) ForceRemovePod(ctx context.Context, podName string) error {
	if strings.TrimSpace(podName) == "" {
		return errors.New("pod name must not be empty")
	}
	out, err := c.runCmd(ctx, "docker", "rm", "--force", podName)
	if err != nil && !isNoSuchContainer(string(out), err) {
		return fmt.Errorf("docker rm -f %q: %w (%s)", podName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CleanupExitedPods removes stopped (exited or dead) ci-runners runner containers
// along with their anonymous volumes.
func (c *CLIDockerClient) CleanupExitedPods(ctx context.Context) error {
	args := []string{
		"ps",
		"--all",
		"--no-trunc",
		"--filter", "status=exited",
		"--filter", "status=dead",
		"--filter", fmt.Sprintf("label=%s", LabelSlotClass),
		"--format", "{{json .}}",
	}
	out, err := c.runCmd(ctx, "docker", args...)
	if err != nil {
		return fmt.Errorf("docker ps exited: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	names, err := parseStoppedContainerNames(out)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		rmOut, rmErr := c.runCmd(ctx, "docker", "rm", "--volumes", name)
		if rmErr != nil && !isNoSuchContainer(string(rmOut), rmErr) {
			errs = append(errs, fmt.Errorf("docker rm --volumes %q: %w (%s)", name, rmErr, strings.TrimSpace(string(rmOut))))
		}
	}
	return errors.Join(errs...)
}

type dockerPSLine struct {
	Names     string `json:"Names"`
	State     string `json:"State"`
	Status    string `json:"Status"`
	CreatedAt string `json:"CreatedAt"`
	Labels    string `json:"Labels"`
}

func parseDockerPSLines(raw []byte) ([]scheduler.PodState, error) {
	pods := make([]scheduler.PodState, 0)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var item dockerPSLine
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			return nil, fmt.Errorf("parse docker ps json line: %w", err)
		}
		if !isRunningState(item.State, item.Status) {
			continue
		}

		labels := parseDockerLabels(item.Labels)
		name := strings.TrimPrefix(strings.Split(item.Names, ",")[0], "/")
		if name == "" {
			continue
		}

		runnerName := labels[LabelRunnerID]
		if runnerName == "" {
			runnerName = name
		}

		jobID, _ := strconv.ParseInt(labels[LabelJobID], 10, 64)
		slotClass := config.SlotClass(labels[LabelSlotClass])
		jobClass := config.SlotClass(labels[LabelJobClass])
		if jobClass == "" {
			jobClass = slotClass
		}

		createdAt := parseDockerTime(item.CreatedAt)

		pods = append(pods, scheduler.PodState{
			Name:       name,
			Repo:       labels[LabelRepo],
			RunnerName: runnerName,
			JobID:      jobID,
			SlotClass:  slotClass,
			JobClass:   jobClass,
			CreatedAt:  createdAt,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan docker ps output: %w", err)
	}
	return pods, nil
}

func isRunningState(state, status string) bool {
	if strings.TrimSpace(state) != "" {
		return strings.EqualFold(strings.TrimSpace(state), "running")
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(status)), "up ")
}

func isStoppedState(state, status string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	if s != "" {
		return s == "exited" || s == "dead"
	}
	st := strings.ToLower(strings.TrimSpace(status))
	return strings.HasPrefix(st, "exited") || strings.HasPrefix(st, "dead")
}

func parseStoppedContainerNames(raw []byte) ([]string, error) {
	names := make([]string, 0)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var item dockerPSLine
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			return nil, fmt.Errorf("parse docker ps json line: %w", err)
		}
		if !isStoppedState(item.State, item.Status) {
			continue
		}
		name := strings.TrimPrefix(strings.Split(item.Names, ",")[0], "/")
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan docker ps output: %w", err)
	}
	return names, nil
}

func parseDockerLabels(raw string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func parseDockerTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 -0700 -0700",
		"2006-01-02 15:04:05 +0000 UTC",
		time.RFC3339Nano,
		time.RFC3339,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func isNoSuchContainer(output string, err error) bool {
	msg := strings.ToLower(output + " " + err.Error())
	return strings.Contains(msg, "no such container") || strings.Contains(msg, "is not running")
}

func repoSlug(repo string) string {
	return strings.ReplaceAll(strings.TrimSpace(repo), "/", "-")
}

// readContainerMemoryPeakMiB performs a best-effort Linux cgroup v2 memory.peak lookup.
// It returns (0, false) safely when unavailable or on non-Linux/VM runtimes.
func readContainerMemoryPeakMiB(ctx context.Context, podName string) (int, bool) {
	name := strings.TrimSpace(podName)
	if name == "" {
		return 0, false
	}
	out, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.Id}}", name).Output()
	if err != nil {
		return 0, false
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return 0, false
	}
	candidates := []string{
		"/sys/fs/cgroup/system.slice/docker-" + id + ".scope/memory.peak",
		"/sys/fs/cgroup/docker/" + id + "/memory.peak",
	}
	for _, p := range candidates {
		raw, readErr := os.ReadFile(p)
		if readErr != nil {
			continue
		}
		bytesPeak, parseErr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if parseErr != nil || bytesPeak <= 0 {
			continue
		}
		mib := int(bytesPeak / (1024 * 1024))
		if mib > 0 {
			return mib, true
		}
	}
	return 0, false
}

// SamplePodMemoryMiB queries live memory usage for active runner pods via docker stats.
func (c *CLIDockerClient) SamplePodMemoryMiB(ctx context.Context, podNames []string) (map[string]int, error) {
	names := normalizePodNames(podNames)
	if len(names) == 0 {
		return nil, nil
	}
	baseArgs := []string{"stats", "--no-stream", "--no-trunc", "--format", "{{json .}}"}
	args := append(append([]string(nil), baseArgs...), names...)
	out, err := c.runCmd(ctx, "docker", args...)
	samples := parseDockerStatsLines(out)
	if err == nil {
		return samples, nil
	}
	if len(samples) == 0 && len(names) > 1 {
		if samples == nil {
			samples = make(map[string]int)
		}
		for _, name := range names {
			if ctx.Err() != nil {
				break
			}
			perOut, perErr := c.runCmd(ctx, "docker", append(append([]string(nil), baseArgs...), name)...)
			if perErr != nil && len(perOut) == 0 {
				continue
			}
			for pod, mib := range parseDockerStatsLines(perOut) {
				if mib > samples[pod] {
					samples[pod] = mib
				}
			}
		}
	}
	if len(samples) > 0 {
		return samples, nil
	}
	return nil, fmt.Errorf("docker stats: %w (%s)", err, strings.TrimSpace(string(out)))
}

type dockerStatsLine struct {
	Name      string `json:"Name"`
	Container string `json:"Container"`
	MemUsage  string `json:"MemUsage"`
}

func normalizePodNames(podNames []string) []string {
	seen := make(map[string]bool, len(podNames))
	out := make([]string, 0, len(podNames))
	for _, raw := range podNames {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func parseDockerStatsLines(raw []byte) map[string]int {
	samples := make(map[string]int)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var item dockerStatsLine
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			continue
		}
		name := strings.TrimPrefix(strings.TrimSpace(item.Name), "/")
		if name == "" {
			name = strings.TrimPrefix(strings.TrimSpace(item.Container), "/")
		}
		if name == "" {
			continue
		}
		mib, ok := parseDockerMemoryMiB(item.MemUsage)
		if !ok {
			continue
		}
		if mib > samples[name] {
			samples[name] = mib
		}
	}
	return samples
}

func parseDockerMemoryMiB(memUsage string) (int, bool) {
	left, _, _ := strings.Cut(memUsage, "/")
	s := strings.TrimSpace(left)
	if s == "" || s == "--" || strings.EqualFold(s, "N/A") {
		return 0, false
	}
	i := 0
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, false
	}
	val, err := strconv.ParseFloat(s[:i], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, false
	}
	unit := strings.ToLower(strings.TrimSpace(s[i:]))
	var mult float64
	switch unit {
	case "b":
		mult = 1
	case "kib":
		mult = 1024
	case "mib":
		mult = 1024 * 1024
	case "gib":
		mult = 1024 * 1024 * 1024
	case "tib":
		mult = 1024 * 1024 * 1024 * 1024
	case "pib":
		mult = 1024 * 1024 * 1024 * 1024 * 1024
	case "kb":
		mult = 1000
	case "mb":
		mult = 1000 * 1000
	case "gb":
		mult = 1000 * 1000 * 1000
	case "tb":
		mult = 1000 * 1000 * 1000 * 1000
	case "pb":
		mult = 1000 * 1000 * 1000 * 1000 * 1000
	default:
		return 0, false
	}
	mibFloat := (val * mult) / (1024 * 1024)
	if math.IsNaN(mibFloat) || math.IsInf(mibFloat, 0) || mibFloat <= 0 {
		return 0, false
	}
	mib := int(math.Ceil(mibFloat))
	if mib <= 0 {
		return 0, false
	}
	return mib, true
}
