package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
	"github.com/hanzhad/self-hosted-ci-runners/internal/upgrade"
)

const (
	dockerSocketPath    = "/var/run/docker.sock"
	configMountPath     = "/etc/ci-runners"
	defaultLimaInstance = "ci-runners"
	upgradeHelperLabel  = "ci-runners.upgrade-helper"
	upgradeHelperUser   = "65532:65532"
	defaultControlPort  = 47291
)

type upgradePlan struct {
	Version               string              `json:"version,omitempty"`
	Components            []upgrade.Component `json:"components,omitempty"`
	ExplicitEgress        bool                `json:"explicit_egress,omitempty"`
	AllowPATWipe          bool                `json:"allow_pat_wipe,omitempty"`
	NoRollback            bool                `json:"no_rollback,omitempty"`
	DryRun                bool                `json:"dry_run,omitempty"`
	NoPrune               bool                `json:"no_prune,omitempty"`
	OrchestratorContainer string              `json:"orchestrator_container,omitempty"`
	EgressContainer       string              `json:"egress_container,omitempty"`
	ConfigRunnerImage     string              `json:"config_runner_image,omitempty"`
	DrainTimeout          string              `json:"drain_timeout,omitempty"`
	HealthTimeout         string              `json:"health_timeout,omitempty"`
}

type upgradeJSONOutput struct {
	ExitCode          int                 `json:"exit_code"`
	UpdatedComponents []upgrade.Component `json:"updated_components"`
	SkippedComponents []upgrade.Component `json:"skipped_components"`
	Warnings          []string            `json:"warnings"`
	PrunedImages      []string            `json:"pruned_images"`
	WouldPruneImages  []string            `json:"would_prune_images,omitempty"`
	RolledBack        bool                `json:"rolled_back"`
	RollbackFailed    bool                `json:"rollback_failed,omitempty"`
	HelperContainerID string              `json:"helper_container_id,omitempty"`
	Error             string              `json:"error,omitempty"`
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func runUpgradeCmd(args []string, stdout, stderr io.Writer, deps cliDeps) int {
	goos := cmp.Or(deps.upgradeForwardGOOS, runtime.GOOS)
	if goos == "windows" && deps.upgradeRunner == nil && deps.upgradeDocker == nil {
		return runForwardedUpgrade("wsl.exe", buildWindowsUpgradeForwardArgs(append([]string{"upgrade"}, args...)), stdout, stderr)
	}
	if goos == "darwin" && deps.upgradeRunner == nil && deps.upgradeDocker == nil && !localDockerAvailable() {
		inst := cmp.Or(os.Getenv("CI_RUNNERS_LIMA_INSTANCE"), defaultLimaInstance)
		return runForwardedUpgrade("limactl", buildDarwinUpgradeForwardArgs(inst, append([]string{"upgrade"}, args...)), stdout, stderr)
	}

	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		versionTag string
		onlyRaw    string
		timeoutRaw string
		healthRaw  string
		dryRun     bool
		noRollback bool
		noPrune    bool
		allowWipe  bool
		detach     bool
		jsonOut    bool
		orchName   string
		egressName string
		tFlags     controlTransportFlags
	)

	fs.StringVar(&versionTag, "version", "", "Target image tag or @sha256:... digest")
	fs.StringVar(&onlyRaw, "only", "", "Comma-separated subset of runner,egress,orchestrator")
	fs.StringVar(&timeoutRaw, "timeout", upgrade.DefaultDrainTimeout.String(), "Drain timeout duration")
	fs.StringVar(&healthRaw, "health-timeout", upgrade.DefaultHealthTimeout.String(), "Post-start health timeout duration")
	fs.BoolVar(&dryRun, "dry-run", false, "Print planned changes without pulling images or modifying containers")
	fs.BoolVar(&noRollback, "no-rollback", false, "Keep failed container for inspection instead of rolling back")
	fs.BoolVar(&noPrune, "no-prune", false, "Skip pruning superseded image tags after upgrade")
	fs.BoolVar(&allowWipe, "allow-pat-wipe", false, "Allow recreating a legacy anonymous /run/ci-runners tmpfs")
	fs.BoolVar(&detach, "detach", false, "Run the upgrade inside a detached helper container")
	fs.BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON output")
	fs.StringVar(&orchName, "orchestrator-container", upgrade.DefaultOrchestratorContainer, "Orchestrator container name")
	fs.StringVar(&egressName, "egress-container", cmp.Or(os.Getenv("CI_EGRESS_CONTAINER"), upgrade.DefaultEgressContainer), "Egress container name")
	registerTransportFlags(fs, &tFlags)

	if err := fs.Parse(args); err != nil {
		return upgrade.ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ci-runners upgrade: unexpected positional arguments: %v\n", fs.Args())
		return upgrade.ExitUsage
	}

	components, explicitEgress, err := parseUpgradeComponents(onlyRaw)
	if err != nil {
		fmt.Fprintf(stderr, "ci-runners upgrade: %v\n", err)
		return upgrade.ExitUsage
	}
	drainTimeout, err := parseDurationOrSeconds(timeoutRaw)
	if err != nil || drainTimeout <= 0 {
		fmt.Fprintf(stderr, "ci-runners upgrade: invalid --timeout %q\n", timeoutRaw)
		return upgrade.ExitUsage
	}
	healthTimeout, err := parseDurationOrSeconds(healthRaw)
	if err != nil || healthTimeout <= 0 {
		fmt.Fprintf(stderr, "ci-runners upgrade: invalid --health-timeout %q\n", healthRaw)
		return upgrade.ExitUsage
	}

	plan := upgradePlan{
		Version:               strings.TrimSpace(versionTag),
		Components:            components,
		ExplicitEgress:        explicitEgress,
		AllowPATWipe:          allowWipe,
		NoRollback:            noRollback,
		DryRun:                dryRun,
		NoPrune:               noPrune,
		OrchestratorContainer: cmp.Or(strings.TrimSpace(orchName), upgrade.DefaultOrchestratorContainer),
		EgressContainer:       cmp.Or(strings.TrimSpace(egressName), upgrade.DefaultEgressContainer),
		DrainTimeout:          drainTimeout.String(),
		HealthTimeout:         healthTimeout.String(),
	}

	ctx := context.Background()
	if detach {
		helperID, err := launchDetachedUpgradeHelper(ctx, plan, deps)
		if err != nil {
			return emitUpgradeResult(stdout, stderr, jsonOut, plan.DryRun, plan.Components, "", upgrade.Result{ExitCode: upgrade.ExitFailed, Err: err})
		}
		return emitUpgradeResult(stdout, stderr, jsonOut, plan.DryRun, plan.Components, helperID, upgrade.Result{ExitCode: upgrade.ExitOK})
	}

	opts := upgrade.Options{
		Components:            plan.Components,
		ExplicitEgress:        plan.ExplicitEgress,
		AllowPATWipe:          plan.AllowPATWipe,
		NoRollback:            plan.NoRollback,
		DryRun:                plan.DryRun,
		NoPrune:               plan.NoPrune,
		OrchestratorContainer: plan.OrchestratorContainer,
		EgressContainer:       plan.EgressContainer,
		DefaultRunnerImage:    daemon.DefaultRunnerImage,
		Version:               plan.Version,
		DrainTimeout:          drainTimeout,
		HealthTimeout:         healthTimeout,
	}

	if deps.upgradeRunner != nil {
		opts.ConfigRunnerImage = loadConfigRunnerImage(ctx, deps.upgradeDocker, plan.OrchestratorContainer, nil)
		return emitUpgradeResult(stdout, stderr, jsonOut, plan.DryRun, plan.Components, "", deps.upgradeRunner(ctx, opts))
	}

	runner := deps.upgradeDocker
	if runner == nil {
		runner = execCommandRunner{}
	}
	verify := deps.upgradeVerifyTmpfs
	if verify == nil {
		verify = auth.VerifyRuntimeTmpfs
	}
	ctrl, err := resolveUpgradeControlClient(ctx, runner, plan.OrchestratorContainer, tFlags, deps)
	if err != nil {
		return emitUpgradeResult(stdout, stderr, jsonOut, plan.DryRun, plan.Components, "", upgrade.Result{ExitCode: upgrade.ExitFailed, Err: err})
	}
	opts.ConfigRunnerImage = loadConfigRunnerImage(ctx, runner, plan.OrchestratorContainer, nil)
	opts.Runner = runner
	opts.VerifyTmpfs = verify
	opts.Control = ctrl

	return emitUpgradeResult(stdout, stderr, jsonOut, plan.DryRun, plan.Components, "", upgrade.Run(ctx, opts))
}

func runUpgradeHelperCmd(args []string, stdout, stderr io.Writer, deps cliDeps) int {
	fs := flag.NewFlagSet("_upgrade-helper", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var planB64 string
	fs.StringVar(&planB64, "plan", "", "Base64-encoded JSON upgrade plan")

	if err := fs.Parse(args); err != nil {
		return upgrade.ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ci-runners _upgrade-helper: unexpected positional arguments: %v\n", fs.Args())
		return upgrade.ExitUsage
	}
	if strings.TrimSpace(planB64) == "" {
		fmt.Fprintln(stderr, "ci-runners _upgrade-helper: --plan is required")
		return upgrade.ExitUsage
	}

	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(planB64))
	if err != nil {
		fmt.Fprintf(stderr, "ci-runners _upgrade-helper: invalid base64 --plan: %v\n", err)
		return upgrade.ExitUsage
	}
	var plan upgradePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		fmt.Fprintf(stderr, "ci-runners _upgrade-helper: invalid JSON --plan: %v\n", err)
		return upgrade.ExitUsage
	}

	drainTimeout := upgrade.DefaultDrainTimeout
	if strings.TrimSpace(plan.DrainTimeout) != "" {
		d, err := parseDurationOrSeconds(plan.DrainTimeout)
		if err != nil || d <= 0 {
			fmt.Fprintf(stderr, "ci-runners _upgrade-helper: invalid drain_timeout %q\n", plan.DrainTimeout)
			return upgrade.ExitUsage
		}
		drainTimeout = d
	}
	healthTimeout := upgrade.DefaultHealthTimeout
	if strings.TrimSpace(plan.HealthTimeout) != "" {
		d, err := parseDurationOrSeconds(plan.HealthTimeout)
		if err != nil || d <= 0 {
			fmt.Fprintf(stderr, "ci-runners _upgrade-helper: invalid health_timeout %q\n", plan.HealthTimeout)
			return upgrade.ExitUsage
		}
		healthTimeout = d
	}

	opts := upgrade.Options{
		Components:            plan.Components,
		ExplicitEgress:        plan.ExplicitEgress,
		InContainer:           true,
		SkipRuntimeTmpfsStat:  true,
		AllowPATWipe:          plan.AllowPATWipe,
		NoRollback:            plan.NoRollback,
		DryRun:                plan.DryRun,
		NoPrune:               plan.NoPrune,
		OrchestratorContainer: cmp.Or(plan.OrchestratorContainer, upgrade.DefaultOrchestratorContainer),
		EgressContainer:       cmp.Or(plan.EgressContainer, upgrade.DefaultEgressContainer),
		DefaultRunnerImage:    daemon.DefaultRunnerImage,
		ConfigRunnerImage:     plan.ConfigRunnerImage,
		Version:               plan.Version,
		DrainTimeout:          drainTimeout,
		HealthTimeout:         healthTimeout,
	}

	ctx := context.Background()
	if deps.upgradeRunner != nil {
		return emitUpgradeResult(stdout, stderr, false, plan.DryRun, plan.Components, "", deps.upgradeRunner(ctx, opts))
	}

	runner := deps.upgradeDocker
	if runner == nil {
		runner = execCommandRunner{}
	}
	verify := deps.upgradeVerifyTmpfs
	if verify == nil {
		verify = auth.VerifyRuntimeTmpfs
	}
	ctrl, err := resolveHelperControlClient(ctx, runner, opts.OrchestratorContainer)
	if err != nil {
		return emitUpgradeResult(stdout, stderr, false, plan.DryRun, plan.Components, "", upgrade.Result{ExitCode: upgrade.ExitFailed, Err: err})
	}
	opts.Runner = runner
	opts.VerifyTmpfs = verify
	opts.Control = ctrl

	return emitUpgradeResult(stdout, stderr, false, plan.DryRun, plan.Components, "", upgrade.Run(ctx, opts))
}

func launchDetachedUpgradeHelper(ctx context.Context, plan upgradePlan, deps cliDeps) (string, error) {
	runner := deps.upgradeDocker
	if runner == nil {
		runner = execCommandRunner{}
	}
	verify := deps.upgradeVerifyTmpfs
	if verify == nil {
		verify = auth.VerifyRuntimeTmpfs
	}

	raw, stderr, err := runner.Run(ctx, "docker", "inspect", plan.OrchestratorContainer)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %s: %w", plan.OrchestratorContainer, strings.TrimSpace(string(stderr)), err)
	}
	spec, err := upgrade.ParseContainerInspect(raw)
	if err != nil {
		return "", err
	}
	if err := upgrade.PreflightRuntimeMount(spec, false, plan.AllowPATWipe, verify); err != nil {
		return "", err
	}
	controlNet, ok := spec.ControlNetwork()
	if !ok {
		return "", fmt.Errorf("%s is not attached to any Docker network", plan.OrchestratorContainer)
	}
	stateMount, ok := spec.FindMount(upgrade.StateMountPath)
	if !ok || stateMount.Type != "bind" || strings.TrimSpace(stateMount.Source) == "" {
		return "", fmt.Errorf("%s missing bind mount for %s", plan.OrchestratorContainer, upgrade.StateMountPath)
	}

	if strings.TrimSpace(plan.ConfigRunnerImage) == "" {
		plan.ConfigRunnerImage = loadConfigRunnerImage(ctx, runner, plan.OrchestratorContainer, &spec)
	}

	helperImage := spec.Image
	if !plan.DryRun && slices.Contains(plan.Components, upgrade.ComponentOrchestrator) {
		if target := upgrade.ApplyVersion(spec.ConfigImage, plan.Version); target != "" {
			if _, pullErr, err := runner.Run(ctx, "docker", "pull", target); err != nil {
				return "", fmt.Errorf("pull helper image %s: %s: %w", target, strings.TrimSpace(string(pullErr)), err)
			}
			helperImage = target
		}
	}

	planRaw, err := json.Marshal(plan)
	if err != nil {
		return "", fmt.Errorf("encode upgrade plan: %w", err)
	}
	var groupAdd []string
	gid := strings.TrimSpace(deps.upgradeDockerGID)
	if gid != "" {
		groupAdd = []string{gid}
	} else {
		for _, g := range spec.GroupAdd {
			if g = strings.TrimSpace(g); g != "" {
				groupAdd = append(groupAdd, g)
			}
		}
	}

	dockerArgs, err := upgrade.BuildHelperDockerArgs(upgrade.HelperSpec{
		Name:     fmt.Sprintf("ci-runners-upgrade-helper-%d", time.Now().Unix()),
		Image:    helperImage,
		User:     upgradeHelperUser,
		GroupAdd: groupAdd,
		Network:  controlNet,
		Labels:   map[string]string{upgradeHelperLabel: "true"},
		Mounts: []upgrade.MountSpec{
			{Type: "bind", Source: dockerSocketPath, Destination: dockerSocketPath, RW: true},
			{Type: "bind", Source: stateMount.Source, Destination: upgrade.StateMountPath, RW: true},
		},
		PlanJSON: base64.StdEncoding.EncodeToString(planRaw),
	})
	if err != nil {
		return "", err
	}

	out, runErr, err := runner.Run(ctx, "docker", dockerArgs...)
	if err != nil {
		return "", fmt.Errorf("launch detached helper: %s: %w", strings.TrimSpace(string(runErr)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func resolveUpgradeControlClient(ctx context.Context, runner upgrade.CommandRunner, orchName string, flags controlTransportFlags, deps cliDeps) (*upgrade.ControlClient, error) {
	timeout := deps.httpTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	sockFlag := strings.TrimSpace(flags.socketPath)
	addrFlag := strings.TrimSpace(flags.tcpAddr)
	tokenFile := strings.TrimSpace(flags.tokenFile)
	explicitToken := tokenFile != ""
	if !explicitToken {
		tokenFile = deps.defaultTokenFile
	}

	if sockFlag != "" {
		return newUnixUpgradeControlClient(sockFlag, timeout), nil
	}
	if addrFlag == "" && deps.defaultSocketPath != "" && isUnixSocketAccessible(deps.defaultSocketPath) {
		return newUnixUpgradeControlClient(deps.defaultSocketPath, timeout), nil
	}

	addr := cmp.Or(addrFlag, deps.defaultTCPAddr)
	tok, err := auth.LoadAPIToken(tokenFile)
	if err != nil && !explicitToken && errors.Is(err, os.ErrNotExist) {
		if fallback, fbErr := loadAPITokenFromContainerMount(ctx, runner, orchName); fbErr == nil {
			tok = fallback
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("load api token %q: %w", tokenFile, err)
	}
	return upgrade.NewControlClient("http://"+addr, "", tok.Value(), &http.Client{Timeout: timeout}), nil
}

func resolveHelperControlClient(ctx context.Context, runner upgrade.CommandRunner, orchName string) (*upgrade.ControlClient, error) {
	port := defaultControlPort
	if raw, _, err := runner.Run(ctx, "docker", "inspect", orchName); err == nil {
		if spec, pErr := upgrade.ParseContainerInspect(raw); pErr == nil && spec.ControlPort > 0 {
			port = spec.ControlPort
		}
	}
	tok, err := auth.LoadAPIToken(filepath.Join(upgrade.StateMountPath, "api.token"))
	if err != nil {
		return nil, fmt.Errorf("load api token from %s: %w", upgrade.StateMountPath, err)
	}
	baseURL := fmt.Sprintf("http://%s:%d", orchName, port)
	return upgrade.NewControlClient(baseURL, upgrade.ControlHostHeader(port), tok.Value(), &http.Client{Timeout: 15 * time.Second}), nil
}

func loadConfigRunnerImage(ctx context.Context, runner upgrade.CommandRunner, orchName string, spec *upgrade.ContainerSpec) string {
	if spec == nil && runner != nil {
		if raw, _, err := runner.Run(ctx, "docker", "inspect", orchName); err == nil {
			if parsed, pErr := upgrade.ParseContainerInspect(raw); pErr == nil {
				spec = &parsed
			}
		}
	}
	if spec != nil {
		if mnt, ok := spec.FindMount(configMountPath); ok && mnt.Type == "bind" && strings.TrimSpace(mnt.Source) != "" {
			if cfg, err := config.Load(filepath.Join(mnt.Source, "config.yaml")); err == nil {
				return strings.TrimSpace(cfg.RunnerImage)
			}
		}
	}
	if cfg, err := config.Load(""); err == nil {
		return strings.TrimSpace(cfg.RunnerImage)
	}
	return ""
}

func loadAPITokenFromContainerMount(ctx context.Context, runner upgrade.CommandRunner, orchName string) (auth.APIToken, error) {
	raw, _, err := runner.Run(ctx, "docker", "inspect", orchName)
	if err != nil {
		return auth.APIToken{}, err
	}
	spec, err := upgrade.ParseContainerInspect(raw)
	if err != nil {
		return auth.APIToken{}, err
	}
	mnt, ok := spec.FindMount(upgrade.StateMountPath)
	if !ok || mnt.Type != "bind" || strings.TrimSpace(mnt.Source) == "" {
		return auth.APIToken{}, fmt.Errorf("%s missing bind mount for %s", orchName, upgrade.StateMountPath)
	}
	return auth.LoadAPIToken(filepath.Join(mnt.Source, "api.token"))
}

func newUnixUpgradeControlClient(sockPath string, timeout time.Duration) *upgrade.ControlClient {
	hc := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	return upgrade.NewControlClient("http://localhost", "", "", hc)
}

func parseUpgradeComponents(raw string) ([]upgrade.Component, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return []upgrade.Component{upgrade.ComponentRunner, upgrade.ComponentEgress, upgrade.ComponentOrchestrator}, false, nil
	}
	seen := make(map[upgrade.Component]bool, 3)
	for _, part := range strings.Split(raw, ",") {
		c := upgrade.Component(strings.ToLower(strings.TrimSpace(part)))
		switch c {
		case upgrade.ComponentRunner, upgrade.ComponentEgress, upgrade.ComponentOrchestrator:
			seen[c] = true
		default:
			return nil, false, fmt.Errorf("unknown component %q (expected runner, egress, or orchestrator)", strings.TrimSpace(part))
		}
	}
	ordered := make([]upgrade.Component, 0, len(seen))
	for _, c := range []upgrade.Component{upgrade.ComponentRunner, upgrade.ComponentEgress, upgrade.ComponentOrchestrator} {
		if seen[c] {
			ordered = append(ordered, c)
		}
	}
	return ordered, seen[upgrade.ComponentEgress], nil
}

func emitUpgradeResult(stdout, stderr io.Writer, jsonOut, dryRun bool, requested []upgrade.Component, helperID string, res upgrade.Result) int {
	code := res.ExitCode
	if code == 0 && res.Err != nil {
		code = upgrade.ExitFailed
	}
	skipped := res.SkippedComponents
	if skipped == nil {
		skipped = []upgrade.Component{}
	}
	warnings := res.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	updated := []upgrade.Component{}
	if code == upgrade.ExitOK && helperID == "" && !dryRun {
		for _, c := range requested {
			if !slices.Contains(skipped, c) {
				updated = append(updated, c)
			}
		}
	}
	pruned := res.PrunedImages
	if pruned == nil || dryRun || helperID != "" || code != upgrade.ExitOK {
		pruned = []string{}
	}
	var wouldPrune []string
	if dryRun && helperID == "" && code == upgrade.ExitOK && len(res.WouldPruneImages) > 0 {
		wouldPrune = res.WouldPruneImages
	}

	if jsonOut {
		payload := upgradeJSONOutput{
			ExitCode:          code,
			UpdatedComponents: updated,
			SkippedComponents: skipped,
			Warnings:          warnings,
			PrunedImages:      pruned,
			WouldPruneImages:  wouldPrune,
			RolledBack:        res.RolledBack,
			RollbackFailed:    res.RollbackFailed,
			HelperContainerID: helperID,
		}
		if res.Err != nil {
			payload.Error = res.Err.Error()
		}
		b, _ := json.Marshal(payload)
		_, _ = fmt.Fprintln(stdout, string(b))
		return code
	}

	for _, w := range warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}
	if res.Err != nil {
		fmt.Fprintf(stderr, "ci-runners upgrade: %v\n", res.Err)
		return code
	}
	if helperID != "" {
		_, _ = fmt.Fprintln(stdout, helperID)
		return code
	}
	if len(updated) > 0 {
		parts := make([]string, len(updated))
		for i, c := range updated {
			parts[i] = string(c)
		}
		_, _ = fmt.Fprintf(stdout, "upgraded: %s\n", strings.Join(parts, ", "))
		if len(pruned) > 0 {
			_, _ = fmt.Fprintf(stdout, "pruned: %s\n", strings.Join(pruned, ", "))
		}
		return code
	}
	if dryRun {
		_, _ = fmt.Fprintln(stdout, "dry-run")
		if len(wouldPrune) > 0 {
			_, _ = fmt.Fprintf(stdout, "would prune: %s\n", strings.Join(wouldPrune, ", "))
		}
		return code
	}
	_, _ = fmt.Fprintln(stdout, "up to date")
	if len(pruned) > 0 {
		_, _ = fmt.Fprintf(stdout, "pruned: %s\n", strings.Join(pruned, ", "))
	}
	return code
}

func buildWindowsUpgradeForwardArgs(args []string) []string {
	cmd := "exec " + joinShellArgs(append([]string{"ci-runners"}, args...))
	return []string{"--", "sh", "-lc", cmd}
}

func buildDarwinUpgradeForwardArgs(instance string, args []string) []string {
	cmd := "exec " + joinShellArgs(append([]string{"ci-runners"}, args...))
	return []string{"shell", cmp.Or(strings.TrimSpace(instance), defaultLimaInstance), "--", "sh", "-lc", cmd}
}

func joinShellArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuoteArg(a)
	}
	return strings.Join(quoted, " ")
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("_-./:=,@+", rune(c))) {
			return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
		}
	}
	return s
}

func localDockerAvailable() bool {
	if _, err := os.Stat(dockerSocketPath); err != nil {
		return false
	}
	_, err := exec.LookPath("docker")
	return err == nil
}

func runForwardedUpgrade(bin string, args []string, stdout, stderr io.Writer) int {
	cmd := exec.Command(bin, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(stderr, "ci-runners upgrade: forward via %s: %v\n", bin, err)
		return upgrade.ExitFailed
	}
	return upgrade.ExitOK
}
