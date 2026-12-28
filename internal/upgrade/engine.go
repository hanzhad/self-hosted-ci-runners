package upgrade

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
)

func ParseContainerInspect(raw []byte) (ContainerSpec, error) {
	var arr []struct {
		ID, Name, Image string
		Config          struct {
			Image, User          string
			Cmd, Entrypoint, Env []string
			Labels               map[string]string
		}
		HostConfig struct {
			RestartPolicy                                      struct{ Name string }
			Privileged, ReadonlyRootfs                         bool
			Init                                               *bool
			PortBindings                                       map[string][]PortBinding
			CapAdd, CapDrop, SecurityOpt, GroupAdd, ExtraHosts []string
			Tmpfs                                              map[string]string
		}
		Mounts          []MountSpec
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress  string
				IPAMConfig *struct{ IPv4Address string }
				Aliases    []string
			}
		}
		State struct{ Running, Restarting bool }
	}
	if err := json.Unmarshal(raw, &arr); err != nil || len(arr) == 0 {
		return ContainerSpec{}, fmt.Errorf("parse docker inspect: %v (len=%d)", err, len(arr))
	}
	r, cfg, hc := arr[0], arr[0].Config, arr[0].HostConfig
	spec := ContainerSpec{ID: r.ID, Name: strings.TrimPrefix(r.Name, "/"), Image: r.Image, ConfigImage: cfg.Image, Entrypoint: cfg.Entrypoint, Cmd: cfg.Cmd, User: cfg.User, Env: cfg.Env, Labels: cfg.Labels, RestartPolicy: hc.RestartPolicy.Name, Privileged: hc.Privileged, ReadonlyRootfs: hc.ReadonlyRootfs, Init: hc.Init != nil && *hc.Init, PortBindings: hc.PortBindings, CapAdd: hc.CapAdd, CapDrop: hc.CapDrop, SecurityOpt: hc.SecurityOpt, GroupAdd: hc.GroupAdd, Tmpfs: hc.Tmpfs, ExtraHosts: hc.ExtraHosts, Mounts: r.Mounts, Running: r.State.Running, Restarting: r.State.Restarting}
	ctrlAddr := parseFlagValue(cfg.Cmd, "--addr")
	if ctrlAddr == "" {
		ctrlAddr = parseFlagValue(cfg.Cmd, "--control-addr")
	}
	if _, ps, err := net.SplitHostPort(ctrlAddr); err == nil {
		spec.ControlPort, _ = strconv.Atoi(ps)
	}
	for _, n := range sortedKeys(r.NetworkSettings.Networks) {
		nv, sip := r.NetworkSettings.Networks[n], ""
		if nv.IPAMConfig != nil {
			sip = nv.IPAMConfig.IPv4Address
		}
		spec.Networks = append(spec.Networks, NetworkSpec{n, nv.IPAddress, sip, nv.Aliases})
	}
	return spec, nil
}
func parseFlagValue(args []string, flag string) string {
	for i := range args {
		if args[i] == flag && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(args[i], flag+"="); ok {
			return v
		}
	}
	return ""
}
func (s ContainerSpec) ControlNetwork() (string, bool) {
	for _, n := range s.Networks {
		if strings.Contains(n.Name, "ctrl") {
			return n.Name, true
		}
	}
	if len(s.Networks) > 0 {
		return s.Networks[0].Name, true
	}
	return "", false
}
func (s ContainerSpec) FindMount(dest string) (MountSpec, bool) {
	for _, m := range s.Mounts {
		if m.Destination == dest {
			return m, true
		}
	}
	return MountSpec{}, false
}
func PreflightRuntimeMount(spec ContainerSpec, inContainer, allowPATWipe bool, verify VerifyTmpfsFunc) error {
	return preflightRuntimeMount(spec, inContainer, allowPATWipe, false, verify)
}
func preflightRuntimeMount(spec ContainerSpec, inContainer, allowPATWipe, skipStat bool, verify VerifyTmpfsFunc) error {
	mnt, ok := spec.FindMount(RuntimeMountPath)
	if !ok {
		return fmt.Errorf("missing %s mount", RuntimeMountPath)
	}
	if mnt.Type == "tmpfs" {
		if allowPATWipe {
			return nil
		}
		return fmt.Errorf("%s uses anonymous tmpfs; run `sudo ci-runners setup --install-runtime-dir` or pass --allow-pat-wipe", RuntimeMountPath)
	}
	if mnt.Type != "bind" || (!skipStat && verify == nil) {
		return fmt.Errorf("invalid runtime mount %q or nil verifier", mnt.Type)
	}
	if skipStat {
		return nil
	}
	if err := verify(map[bool]string{true: RuntimeMountPath, false: mnt.Source}[inContainer], RuntimeUID, RuntimeGID); err != nil {
		return fmt.Errorf("verify runtime tmpfs: %w", err)
	}
	return nil
}
func ResolveRunnerImage(cmd []string, configImage string, env map[string]string, defaultImage, version string) RunnerImageResolution {
	res := func(src, img string, warn bool) RunnerImageResolution {
		var w []string
		if warn && version != "" {
			w = []string{fmt.Sprintf("%s runner image (%s) overrides --version %s", src, img, version)}
		}
		return RunnerImageResolution{img, src, w}
	}
	if v := parseFlagValue(cmd, "--runner-image"); v != "" {
		return res("flag", v, true)
	}
	if configImage != "" {
		return res("config", configImage, true)
	}
	if v := env["CI_RUNNER_IMAGE"]; v != "" {
		return res("env", v, false)
	}
	return res("default", defaultImage, false)
}
func appendMountsAndLabels(args []string, mounts []MountSpec, labels map[string]string) []string {
	for _, m := range mounts {
		if m.Type == "bind" {
			args = append(args, "-v", m.Source+":"+m.Destination+":"+map[bool]string{true: "rw", false: "ro"}[m.RW])
		} else if m.Type == "volume" {
			src := m.Name
			if src == "" && !strings.HasPrefix(m.Source, "/") {
				src = m.Source
			}
			s := "type=volume,destination=" + m.Destination + map[bool]string{true: ",source=" + src}[src != ""] + map[bool]string{true: ",readonly"}[!m.RW]
			args = append(args, "--mount", s)
		} else if m.Type != "" {
			s := "type=" + m.Type + ",destination=" + m.Destination + map[bool]string{true: ",source=" + m.Source}[m.Source != ""] + map[bool]string{true: ",readonly"}[!m.RW]
			args = append(args, "--mount", s)
		}
	}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}
func BuildHelperDockerArgs(spec HelperSpec) ([]string, error) {
	for _, m := range spec.Mounts {
		if m.Destination == RuntimeMountPath || strings.HasPrefix(m.Destination, RuntimeMountPath+"/") || m.Source == RuntimeMountPath || strings.HasPrefix(m.Source, RuntimeMountPath+"/") {
			return nil, fmt.Errorf("detached helper must never mount %s", RuntimeMountPath)
		}
	}
	args := appendMountsAndLabels([]string{"run", "--detach", "--rm", "--name", spec.Name}, spec.Mounts, spec.Labels)
	args = append(args, map[bool][]string{true: {"--user", spec.User}}[spec.User != ""]...)
	args = append(args, map[bool][]string{true: {"--network", spec.Network}}[spec.Network != ""]...)
	for _, g := range spec.GroupAdd {
		args = append(args, "--group-add", g)
	}
	return append(args, "--entrypoint", "/usr/local/bin/ci-runners", spec.Image, "_upgrade-helper", "--plan", spec.PlanJSON), nil
}
func ControlHostHeader(port int) string { return "127.0.0.1:" + strconv.Itoa(port) }

type ControlClient struct {
	baseURL, hostHeader, token string
	httpClient                 *http.Client
}

func NewControlClient(baseURL, hostHeader, token string, httpClient *http.Client) *ControlClient {
	httpClient = cmp.Or(httpClient, &http.Client{Timeout: 10 * time.Second})
	return &ControlClient{strings.TrimRight(baseURL, "/"), hostHeader, token, httpClient}
}
func (c *ControlClient) expectOK(ctx context.Context, method, path string, auth bool, dst any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Host = cmp.Or(c.hostHeader, req.Host)
	if auth && c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s HTTP %d", method, path, resp.StatusCode)
	}
	if dst != nil {
		return json.NewDecoder(resp.Body).Decode(dst)
	}
	return nil
}
func (c *ControlClient) Health(ctx context.Context) error {
	return c.expectOK(ctx, "GET", "/healthz", false, nil)
}
func (c *ControlClient) Resume(ctx context.Context) error {
	return c.expectOK(ctx, "POST", "/resume", true, nil)
}
func (c *ControlClient) Status(ctx context.Context) (daemon.StatusSnapshot, error) {
	var s daemon.StatusSnapshot
	return s, c.expectOK(ctx, "GET", "/status", true, &s)
}
func (c *ControlClient) Pause(ctx context.Context) (PauseResponse, error) {
	var raw struct {
		Paused   bool   `json:"paused"`
		PausedAt string `json:"paused_at"`
	}
	if err := c.expectOK(ctx, "POST", "/pause", true, &raw); err != nil {
		return PauseResponse{}, err
	}
	var t time.Time
	var err error
	if raw.PausedAt != "" {
		if t, err = time.Parse(time.RFC3339Nano, raw.PausedAt); err != nil {
			return PauseResponse{}, err
		}
	}
	return PauseResponse{raw.Paused, t}, nil
}
func IsDrained(snap daemon.StatusSnapshot, pausedAt, preSnapTS time.Time) bool {
	return snap.Paused && len(snap.Pods) == 0 && snap.TS.After(cmp.Or(pausedAt, preSnapTS)) && (snap.Waiting == nil || (*snap.Waiting != "starting" && *snap.Waiting != "docker"))
}
func CheckEgressTCP(ctx context.Context, host string, ports []int, dial DialFunc) error {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	for _, p := range ports {
		conn, err := dial(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		if err != nil {
			return fmt.Errorf("dial egress %s:%d: %w", host, p, err)
		}
		_ = conn.Close()
	}
	return nil
}
func Run(ctx context.Context, opts Options) Result {
	res := Result{ExitCode: ExitOK}
	opts.OrchestratorContainer = cmp.Or(opts.OrchestratorContainer, DefaultOrchestratorContainer)
	opts.EgressContainer = cmp.Or(opts.EgressContainer, DefaultEgressContainer)
	opts.DrainTimeout = cmp.Or(opts.DrainTimeout, DefaultDrainTimeout)
	opts.HealthTimeout = cmp.Or(opts.HealthTimeout, DefaultHealthTimeout)
	opts.PollInterval = cmp.Or(opts.PollInterval, DefaultPollInterval)
	fail := func(code int, err error) Result { res.ExitCode, res.Err = code, err; return res }
	order := []Component{ComponentRunner, ComponentEgress, ComponentOrchestrator}
	active := map[Component]bool{ComponentRunner: slices.Contains(opts.Components, ComponentRunner), ComponentEgress: slices.Contains(opts.Components, ComponentEgress), ComponentOrchestrator: slices.Contains(opts.Components, ComponentOrchestrator)}
	var egressSpec, orchSpec ContainerSpec
	var err error
	if active[ComponentEgress] {
		if egressSpec, err = inspectContainer(ctx, opts.Runner, opts.EgressContainer); err != nil {
			if opts.ExplicitEgress {
				return fail(ExitFailed, fmt.Errorf("inspect egress: %w", err))
			}
			res.SkippedComponents, res.Warnings, active[ComponentEgress] = append(res.SkippedComponents, ComponentEgress), append(res.Warnings, "skipping absent "+opts.EgressContainer), false
		}
	}
	if active[ComponentOrchestrator] {
		if orchSpec, err = inspectContainer(ctx, opts.Runner, opts.OrchestratorContainer); err != nil {
			return fail(ExitFailed, fmt.Errorf("inspect orchestrator: %w", err))
		}
		if err = preflightRuntimeMount(orchSpec, opts.InContainer, opts.AllowPATWipe, opts.SkipRuntimeTmpfsStat, opts.VerifyTmpfs); err != nil {
			return fail(ExitFailed, err)
		}
	} else if active[ComponentRunner] {
		if spec, err := inspectContainer(ctx, opts.Runner, opts.OrchestratorContainer); err == nil {
			orchSpec = spec
		}
	}
	targets, pulledIDs := map[Component]string{ComponentEgress: ApplyVersion(egressSpec.ConfigImage, opts.Version), ComponentOrchestrator: ApplyVersion(orchSpec.ConfigImage, opts.Version)}, map[Component]string{}
	runnerSource := ""
	if active[ComponentRunner] {
		env := map[string]string{}
		for _, kv := range orchSpec.Env {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		r := ResolveRunnerImage(orchSpec.Cmd, opts.ConfigRunnerImage, env, opts.DefaultRunnerImage, opts.Version)
		runnerSource = r.Source
		res.Warnings, targets[ComponentRunner] = append(res.Warnings, r.Warnings...), r.Image
		if opts.Version != "" && (r.Source == "default" || r.Source == "env") {
			targets[ComponentRunner] = ApplyVersion(r.Image, opts.Version)
		}
	}
	if opts.DryRun {
		if !opts.NoPrune {
			res.WouldPruneImages = planPrune(ctx, opts, order, active, targets, orchSpec, egressSpec, &res)
		}
		return res
	}
	for _, c := range order {
		if !active[c] {
			continue
		}
		if _, stderr, err := opts.Runner.Run(ctx, "docker", "pull", targets[c]); err != nil {
			return fail(ExitFailed, fmt.Errorf("pull %s: %s: %w", c, strings.TrimSpace(string(stderr)), err))
		}
		if out, _, err := opts.Runner.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", targets[c]); err == nil {
			pulledIDs[c] = strings.TrimSpace(string(out))
		}
	}
	if !active[ComponentEgress] && !active[ComponentOrchestrator] {
		if !opts.NoPrune {
			pruneSupersededImages(ctx, opts, order, active, targets, pulledIDs, &res)
		}
		return res
	}
	preSnap, err := opts.Control.Status(ctx)
	if err != nil {
		return fail(ExitFailed, err)
	}
	resume := func() {
		if !preSnap.Paused {
			_ = opts.Control.Resume(ctx)
		}
	}
	pauseResp, err := opts.Control.Pause(ctx)
	if err != nil {
		return fail(ExitFailed, err)
	}
	if err := waitUntil(ctx, opts.DrainTimeout, opts.PollInterval, func(ctx context.Context) error {
		snap, err := opts.Control.Status(ctx)
		if err != nil || !IsDrained(snap, pauseResp.PausedAt, preSnap.TS) {
			return fmt.Errorf("drain pending: %v", err)
		}
		return nil
	}); err != nil {
		resume()
		return fail(ExitFailed, err)
	}
	for _, st := range []struct {
		c     Component
		spec  ContainerSpec
		check func(context.Context) error
	}{
		{ComponentEgress, egressSpec, func(ctx context.Context) error {
			insp, err := inspectContainer(ctx, opts.Runner, opts.EgressContainer)
			if err != nil {
				return fmt.Errorf("inspect egress: %w", err)
			}
			if !insp.Running {
				return fmt.Errorf("egress container %s not running", opts.EgressContainer)
			}
			if pulledIDs[ComponentEgress] != "" && insp.Image != pulledIDs[ComponentEgress] {
				return fmt.Errorf("egress image mismatch: got %s want %s", insp.Image, pulledIDs[ComponentEgress])
			}
			host := opts.EgressContainer
			if !opts.InContainer {
				host = ""
				if ctrlNet, ok := insp.ControlNetwork(); ok {
					for _, n := range insp.Networks {
						if n.Name == ctrlNet && n.IPv4Address != "" {
							host = n.IPv4Address
							break
						}
					}
				}
				if host == "" {
					for _, n := range insp.Networks {
						if n.IPv4Address != "" {
							host = n.IPv4Address
							break
						}
					}
				}
				if host == "" {
					return fmt.Errorf("egress IP unavailable")
				}
			}
			attemptTimeout := 2 * time.Second
			if dl, ok := ctx.Deadline(); ok {
				if rem := time.Until(dl); rem < attemptTimeout {
					attemptTimeout = rem
				}
			}
			dialCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
			defer cancel()
			return CheckEgressTCP(dialCtx, host, []int{3128, 5000}, opts.DialEgress)
		}},
		{ComponentOrchestrator, recreateOrchestratorSpec(orchSpec, active[ComponentRunner], runnerSource, targets[ComponentRunner], targets[ComponentOrchestrator], opts.Version), func(ctx context.Context) error {
			insp, err := inspectContainer(ctx, opts.Runner, opts.OrchestratorContainer)
			if err != nil || (pulledIDs[ComponentOrchestrator] != "" && insp.Image != pulledIDs[ComponentOrchestrator]) {
				return fmt.Errorf("image mismatch or inspect err: %v", err)
			}
			if err := opts.Control.Health(ctx); err != nil {
				return err
			}
			snap, err := opts.Control.Status(ctx)
			if err != nil || (snap.Waiting != nil && (*snap.Waiting == "starting" || *snap.Waiting == "docker")) {
				return fmt.Errorf("orchestrator not ready: %v", err)
			}
			return nil
		}},
	} {
		if active[st.c] {
			if err := replaceContainer(ctx, opts, st.spec, targets[st.c], st.check, &res); err != nil {
				resume()
				return fail(map[bool]int{true: ExitPartialRollbackFailed, false: ExitFailed}[res.RollbackFailed], err)
			}
		}
	}
	resume()
	if !opts.NoPrune {
		pruneSupersededImages(ctx, opts, order, active, targets, pulledIDs, &res)
	}
	return res
}
func recreateOrchestratorSpec(spec ContainerSpec, runnerActive bool, runnerSource, runnerTarget, orchTarget, version string) ContainerSpec {
	updateRunner := runnerActive && runnerTarget != "" && (runnerSource == "env" || runnerSource == "default")
	env := slices.Clone(spec.Env)
	sawRunner := false
	for i, kv := range env {
		if updateRunner && strings.HasPrefix(kv, "CI_RUNNER_IMAGE=") {
			env[i] = "CI_RUNNER_IMAGE=" + runnerTarget
			sawRunner = true
		} else if orchTarget != "" && strings.HasPrefix(kv, "CI_ORCHESTRATOR_IMAGE=") {
			env[i] = "CI_ORCHESTRATOR_IMAGE=" + orchTarget
		}
	}
	if updateRunner && !sawRunner && runnerSource == "default" && version != "" {
		env = append(env, "CI_RUNNER_IMAGE="+runnerTarget)
	}
	spec.Env = env
	return spec
}
func wrapDockerErr(err error, stderr []byte) error {
	if msg := strings.TrimSpace(string(stderr)); msg != "" {
		return fmt.Errorf("%s: %w", msg, err)
	}
	return err
}
func replaceContainer(ctx context.Context, opts Options, spec ContainerSpec, newImage string, check func(context.Context) error, res *Result) error {
	backup := fmt.Sprintf("%s-backup-%d", spec.Name, time.Now().UnixNano())
	_, _, _ = opts.Runner.Run(ctx, "docker", "stop", "--time", "15", spec.Name)
	if _, stderr, err := opts.Runner.Run(ctx, "docker", "rename", spec.Name, backup); err != nil {
		return fmt.Errorf("rename %s: %w", spec.Name, wrapDockerErr(err, stderr))
	}
	rb := func(op string, cause error) error {
		if !opts.NoRollback || op == "start" {
			_, _, _ = opts.Runner.Run(ctx, "docker", "stop", "--time", "5", spec.Name)
			_, _, _ = opts.Runner.Run(ctx, "docker", "rm", "-f", spec.Name)
			_, _, e1 := opts.Runner.Run(ctx, "docker", "rename", backup, spec.Name)
			_, _, e2 := opts.Runner.Run(ctx, "docker", "start", spec.Name)
			if e1 != nil || e2 != nil {
				res.RollbackFailed = true
				return fmt.Errorf("%s %s: %w; rollback: %v %v", op, spec.Name, cause, e1, e2)
			}
			res.RolledBack = true
		}
		return fmt.Errorf("%s %s: %w", op, spec.Name, cause)
	}
	if _, stderr, err := opts.Runner.Run(ctx, "docker", buildRecreateArgs(spec, newImage)...); err != nil {
		return rb("start", wrapDockerErr(err, stderr))
	}
	if len(spec.Networks) > 1 {
		for _, n := range spec.Networks[1:] {
			na := append([]string{"network", "connect"}, map[bool][]string{true: {"--ip", n.StaticIPv4}}[n.StaticIPv4 != ""]...)
			if _, stderr, err := opts.Runner.Run(ctx, "docker", append(na, n.Name, spec.Name)...); err != nil {
				return rb("network", wrapDockerErr(err, stderr))
			}
		}
		if _, stderr, err := opts.Runner.Run(ctx, "docker", "start", spec.Name); err != nil {
			return rb("start", wrapDockerErr(err, stderr))
		}
	}
	if err := waitUntil(ctx, opts.HealthTimeout, opts.PollInterval, check); err != nil {
		return rb("health", err)
	}
	_, _, _ = opts.Runner.Run(ctx, "docker", "rm", backup)
	return nil
}
func inspectContainer(ctx context.Context, r CommandRunner, name string) (ContainerSpec, error) {
	out, stderr, err := r.Run(ctx, "docker", "inspect", name)
	if err != nil {
		return ContainerSpec{}, fmt.Errorf("%s: %w", strings.TrimSpace(string(stderr)), err)
	}
	return ParseContainerInspect(out)
}
func waitUntil(ctx context.Context, timeout, interval time.Duration, fn func(context.Context) error) error {
	for deadline := time.Now().Add(timeout); ; {
		callCtx, cancel := context.WithDeadline(ctx, deadline)
		err := fn(callCtx)
		cancel()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
func buildRecreateArgs(spec ContainerSpec, newImage string) []string {
	args := appendMountsAndLabels(map[bool][]string{true: {"create", "--name", spec.Name}, false: {"run", "--detach", "--name", spec.Name}}[len(spec.Networks) > 1], spec.Mounts, spec.Labels)
	for _, k := range sortedKeys(spec.Tmpfs) {
		args = append(args, "--tmpfs", k+map[bool]string{true: ":" + spec.Tmpfs[k]}[spec.Tmpfs[k] != ""])
	}
	for _, f := range []struct {
		flag string
		vals []string
	}{{"--restart", []string{spec.RestartPolicy}}, {"--user", []string{spec.User}}, {"--group-add", spec.GroupAdd}, {"--cap-add", spec.CapAdd}, {"--cap-drop", spec.CapDrop}, {"--security-opt", spec.SecurityOpt}, {"--add-host", spec.ExtraHosts}, {"-e", spec.Env}} {
		for _, v := range f.vals {
			if v != "" {
				args = append(args, f.flag, v)
			}
		}
	}
	args = append(args, map[bool][]string{true: {"--privileged"}}[spec.Privileged]...)
	args = append(args, map[bool][]string{true: {"--read-only"}}[spec.ReadonlyRootfs]...)
	if spec.Init {
		args = append(args, "--init")
	}
	for _, containerPort := range sortedKeys(spec.PortBindings) {
		for _, b := range spec.PortBindings[containerPort] {
			if b.HostIP != "" {
				args = append(args, "-p", net.JoinHostPort(b.HostIP, b.HostPort)+":"+containerPort)
			} else if b.HostPort != "" {
				args = append(args, "-p", b.HostPort+":"+containerPort)
			} else {
				args = append(args, "-p", containerPort)
			}
		}
	}
	if len(spec.Networks) > 0 {
		args = append(args, "--network", spec.Networks[0].Name)
		args = append(args, map[bool][]string{true: {"--ip", spec.Networks[0].StaticIPv4}}[spec.Networks[0].StaticIPv4 != ""]...)
	}
	if len(spec.Entrypoint) > 0 {
		return append(append(append(args, "--entrypoint", spec.Entrypoint[0], newImage), spec.Entrypoint[1:]...), spec.Cmd...)
	}
	return append(append(args, newImage), spec.Cmd...)
}
func ApplyVersion(image, version string) string {
	if version == "" || image == "" {
		return image
	}
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image + map[bool]string{true: "", false: ":"}[strings.HasPrefix(version, "@sha256:")] + version
}
func extractRepo(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}
func isManagedRepository(repo string) bool {
	const marker = "self-hosted-ci-runners/"
	var name string
	if strings.HasPrefix(repo, marker) {
		name = strings.TrimPrefix(repo, marker)
	} else if idx := strings.LastIndex(repo, "/"+marker); idx > 0 {
		name = repo[idx+1+len(marker):]
	} else {
		return false
	}
	return name != "" && !strings.Contains(name, "/")
}
func normalizeRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.Contains(ref, "@") {
		return ref
	}
	if strings.LastIndex(ref, ":") > strings.LastIndex(ref, "/") {
		return ref
	}
	return ref + ":latest"
}
func planPrune(ctx context.Context, opts Options, order []Component, active map[Component]bool, targets map[Component]string, orchSpec, egressSpec ContainerSpec, res *Result) []string {
	exclude := map[string]bool{}
	if active[ComponentOrchestrator] && orchSpec.ID != "" {
		exclude[orchSpec.ID] = true
	}
	if active[ComponentEgress] && egressSpec.ID != "" {
		exclude[egressSpec.ID] = true
	}
	return discoverPruneCandidates(ctx, opts, order, active, targets, nil, true, exclude, res)
}
func pruneSupersededImages(ctx context.Context, opts Options, order []Component, active map[Component]bool, targets, pulledIDs map[Component]string, res *Result) {
	candidates := discoverPruneCandidates(ctx, opts, order, active, targets, pulledIDs, false, nil, res)
	for _, cand := range candidates {
		if _, stderr, err := opts.Runner.Run(ctx, "docker", "rmi", cand); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("prune image %s: %v", cand, wrapDockerErr(err, stderr)))
			continue
		}
		res.PrunedImages = append(res.PrunedImages, cand)
	}
}
func discoverPruneCandidates(ctx context.Context, opts Options, order []Component, active map[Component]bool, targets, pulledIDs map[Component]string, dryRun bool, excludeCIDs map[string]bool, res *Result) []string {
	eligibleRepos := map[string]bool{}
	skippedRepos := map[string]bool{}
	protectedIDs := map[string]bool{}
	protectedRefs := map[string]bool{}
	for _, c := range order {
		if !active[c] || targets[c] == "" {
			continue
		}
		target := targets[c]
		protectedRefs[normalizeRef(target)] = true
		repo := extractRepo(target)
		if !isManagedRepository(repo) {
			if !dryRun && pulledIDs[c] != "" {
				protectedIDs[pulledIDs[c]] = true
			}
			continue
		}
		if dryRun {
			if out, _, err := opts.Runner.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", target); err == nil {
				if id := strings.TrimSpace(string(out)); id != "" {
					protectedIDs[id] = true
				}
			}
			eligibleRepos[repo] = true
			continue
		}
		id := strings.TrimSpace(pulledIDs[c])
		if id == "" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("prune images: skipping %s: target image ID unavailable", repo))
			skippedRepos[repo] = true
			continue
		}
		protectedIDs[id] = true
		eligibleRepos[repo] = true
	}
	for repo := range skippedRepos {
		delete(eligibleRepos, repo)
	}
	if len(eligibleRepos) == 0 {
		return nil
	}
	if cfgImg := strings.TrimSpace(opts.ConfigRunnerImage); cfgImg != "" {
		protectedRefs[normalizeRef(cfgImg)] = true
		if out, _, err := opts.Runner.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", cfgImg); err == nil {
			if id := strings.TrimSpace(string(out)); id != "" {
				protectedIDs[id] = true
			}
		}
	}
	psOut, psStderr, psErr := opts.Runner.Run(ctx, "docker", "ps", "-a", "--no-trunc", "-q")
	if psErr != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("prune images: skipped: list containers: %v", wrapDockerErr(psErr, psStderr)))
		return nil
	}
	var cids []string
	for _, line := range strings.Split(string(psOut), "\n") {
		id := strings.TrimSpace(line)
		if id == "" || excludeCIDs[id] {
			continue
		}
		cids = append(cids, id)
	}
	if len(cids) > 0 {
		iargs := append([]string{"inspect", "--format={{.Image}}\t{{.Config.Image}}"}, cids...)
		iout, istderr, ierr := opts.Runner.Run(ctx, "docker", iargs...)
		if ierr != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("prune images: skipped: inspect containers: %v", wrapDockerErr(ierr, istderr)))
			return nil
		}
		addContainerProtections(iout, protectedIDs, protectedRefs)
	}
	taggedSet := map[string]bool{}
	for _, repo := range sortedKeys(eligibleRepos) {
		out, stderr, err := opts.Runner.Run(ctx, "docker", "images", "--no-trunc", "--format", "{{.Repository}}\t{{.Tag}}\t{{.ID}}", repo)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("prune images: list %s: %v", repo, wrapDockerErr(err, stderr)))
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) != 3 {
				continue
			}
			r, tag, id := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
			if r != repo || tag == "" || tag == "<none>" {
				continue
			}
			ref := r + ":" + tag
			if protectedIDs[id] || protectedRefs[ref] {
				continue
			}
			taggedSet[ref] = true
		}
	}
	danglingSet := map[string]bool{}
	dout, dstderr, derr := opts.Runner.Run(ctx, "docker", "images", "--no-trunc", "--filter", "dangling=true", "-q")
	if derr != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("prune images: list dangling: %v", wrapDockerErr(derr, dstderr)))
	} else {
		var danglingIDs []string
		for _, line := range strings.Split(string(dout), "\n") {
			if id := strings.TrimSpace(line); id != "" {
				danglingIDs = append(danglingIDs, id)
			}
		}
		if len(danglingIDs) > 0 {
			iargs := append([]string{"image", "inspect", "--format", "{{.Id}}\t{{json .RepoDigests}}"}, danglingIDs...)
			iout, istderr, ierr := opts.Runner.Run(ctx, "docker", iargs...)
			if ierr != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("prune images: inspect dangling: %v", wrapDockerErr(ierr, istderr)))
			} else {
				for _, line := range strings.Split(string(iout), "\n") {
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					id, rawDigests, ok := strings.Cut(line, "\t")
					if !ok {
						continue
					}
					id = strings.TrimSpace(id)
					if id == "" || protectedIDs[id] {
						continue
					}
					var digests []string
					if err := json.Unmarshal([]byte(strings.TrimSpace(rawDigests)), &digests); err != nil || len(digests) == 0 {
						continue
					}
					allEligible := true
					for _, d := range digests {
						dRepo, _, hasAt := strings.Cut(d, "@")
						if !hasAt || !eligibleRepos[dRepo] {
							allEligible = false
							break
						}
					}
					if allEligible {
						danglingSet[id] = true
					}
				}
			}
		}
	}
	return append(sortedKeys(taggedSet), sortedKeys(danglingSet)...)
}
func addContainerProtections(raw []byte, protectedIDs, protectedRefs map[string]bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []struct {
			Image  string
			Config struct{ Image string }
		}
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
			for _, c := range arr {
				if c.Image != "" {
					protectedIDs[c.Image] = true
				}
				if c.Config.Image != "" {
					protectedRefs[normalizeRef(c.Config.Image)] = true
				}
			}
			return
		}
	}
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		imgID, cfgImg, _ := strings.Cut(line, "\t")
		if imgID = strings.TrimSpace(imgID); imgID != "" {
			protectedIDs[imgID] = true
		}
		if cfgImg = strings.TrimSpace(cfgImg); cfgImg != "" {
			protectedRefs[normalizeRef(cfgImg)] = true
		}
	}
}
func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return k
}
