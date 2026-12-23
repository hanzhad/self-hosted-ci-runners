package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/cache"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/control"
	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	forgegithub "github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
	"github.com/hanzhad/self-hosted-ci-runners/internal/mcp"
	"github.com/hanzhad/self-hosted-ci-runners/internal/network"
	"github.com/hanzhad/self-hosted-ci-runners/internal/registry"
	"github.com/hanzhad/self-hosted-ci-runners/internal/setup"
	"github.com/hanzhad/self-hosted-ci-runners/internal/upgrade"
	"github.com/hanzhad/self-hosted-ci-runners/internal/vm"
	"gopkg.in/yaml.v3"
)

var (
	version = "dev"
	commit  = "unknown"
)

type cliDeps struct {
	defaultSocketPath    string
	defaultTCPAddr       string
	defaultTokenFile     string
	defaultPATDir        string
	defaultGitHubURL     string
	httpTimeout          time.Duration
	tmpfsChecker         auth.TmpfsChecker
	forgeRegistry        *forge.Registry
	setupChecker         func(context.Context) setup.Report
	setupCheckerWithOpts func(context.Context, setup.Options) setup.Report
	firewallInstaller    func(context.Context, setup.FirewallInstallOptions) error
	runtimeDirInstaller  func(context.Context, setup.RuntimeDirInstallOptions) error
	upgradeRunner        func(context.Context, upgrade.Options) upgrade.Result
	upgradeDocker        upgrade.CommandRunner
	upgradeVerifyTmpfs   upgrade.VerifyTmpfsFunc
	upgradeForwardGOOS   string
	upgradeDockerGID     string
}

func defaultCLIDeps() cliDeps {
	paths := config.ResolvePaths()
	return cliDeps{
		defaultSocketPath: control.DefaultSocketPath,
		defaultTCPAddr:    control.DefaultTCPAddr,
		defaultTokenFile:  paths.APITokenFile,
		defaultPATDir:     auth.DefaultPATDir,
		defaultGitHubURL:  forgegithub.DefaultGitHubAPIURL,
		httpTimeout:       15 * time.Second,
	}
}

func main() {
	code := runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, defaultCLIDeps())
	os.Exit(code)
}

func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer, deps cliDeps) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	subcmd := args[0]
	rest := args[1:]

	switch subcmd {
	case "--version", "-version", "version":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "version takes no arguments\n")
			return 2
		}
		fmt.Fprintf(stdout, "ci-runners %s (%s)\n", version, commit)
		return 0

	case "--help", "-h", "help":
		printUsage(stdout)
		return 0

	case "daemon":
		if err := runDaemonCmd(rest, stderr); err != nil {
			fmt.Fprintf(stderr, "ci-runners daemon: %v\n", err)
			return 1
		}
		return 0

	case "unlock":
		if err := runUnlockCmd(rest, stdin, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners unlock: %v\n", err)
			return 1
		}
		return 0

	case "lock":
		if err := runLockCmd(rest, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners lock: %v\n", err)
			return 1
		}
		return 0

	case "auth":
		if err := runAuthCmd(rest, stdin, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners auth: %v\n", err)
			return 1
		}
		return 0

	case "status":
		if err := runStatusCmd(rest, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners status: %v\n", err)
			return 1
		}
		return 0

	case "pause":
		if err := runPauseCmd(rest, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners pause: %v\n", err)
			return 1
		}
		return 0

	case "resume":
		if err := runResumeCmd(rest, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners resume: %v\n", err)
			return 1
		}
		return 0

	case "setup":
		if err := runSetupCmd(rest, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners setup: %v\n", err)
			return 1
		}
		return 0

	case "doctor":
		if err := runDoctorCmd(rest, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners doctor: %v\n", err)
			return 1
		}
		return 0

	case "mcp":
		if err := runMCPCmd(rest, stdin, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners mcp: %v\n", err)
			return 1
		}
		return 0

	case "cache-prune-helper":
		if err := runCachePruneHelperCmd(rest, stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "ci-runners cache-prune-helper: %v\n", err)
			return 1
		}
		return 0

	case "upgrade":
		return runUpgradeCmd(rest, stdout, stderr, deps)

	case "_upgrade-helper":
		return runUpgradeHelperCmd(rest, stdout, stderr, deps)

	case "_sock-proxy":
		if err := runSockProxyCmd(rest, stdin, stdout, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "ci-runners _sock-proxy: %v\n", err)
			return 1
		}
		return 0

	default:
		fmt.Fprintf(stderr, "unknown command %q\n", subcmd)
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: ci-runners <command> [flags]")
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Commands:")
	_, _ = fmt.Fprintln(w, "  daemon        Run the ci-runners scheduler daemon and Control API")
	_, _ = fmt.Fprintln(w, "  unlock        Read a GitHub PAT from stdin and unlock the gate")
	_, _ = fmt.Fprintln(w, "  lock          Scrub and remove unlocked GitHub PATs from pat.d")
	_, _ = fmt.Fprintln(w, "  auth          Inspect forge auth providers and run guided auth setup")
	_, _ = fmt.Fprintln(w, "  status        Show current gate status")
	_, _ = fmt.Fprintln(w, "  pause         Pause spawning new runner containers")
	_, _ = fmt.Fprintln(w, "  resume        Resume spawning runner containers")
	_, _ = fmt.Fprintln(w, "  setup         Check host readiness for the active profile and print remediation")
	_, _ = fmt.Fprintln(w, "  doctor        Check host readiness, config, and Control API /health")
	_, _ = fmt.Fprintln(w, "  upgrade       Upgrade runner, egress, and orchestrator images without unlock")
	_, _ = fmt.Fprintln(w, "  mcp           Run the stdio MCP server (ci_status, ci_doctor, ci_job_logs)")
	_, _ = fmt.Fprintln(w, "  version             Print version and commit information")
	_, _ = fmt.Fprintln(w, "  cache-prune-helper  Prune a host cache directory to a byte limit")
	_, _ = fmt.Fprintln(w, "  _sock-proxy         Bridge stdin/stdout to the Control API Unix socket")
}

func runDaemonCmd(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var configPath string
	var tcpAddr string
	var socketPath string
	var tokenFile string
	var runnerImage string

	fs.StringVar(&configPath, "config", "", "Path to config.yaml")
	fs.StringVar(&tcpAddr, "addr", "", "Override loopback TCP listen address")
	fs.StringVar(&socketPath, "socket", "", "Override Unix socket path")
	fs.StringVar(&tokenFile, "token-file", "", "Override api.token file path")
	fs.StringVar(&runnerImage, "runner-image", os.Getenv("CI_RUNNER_IMAGE"), "Override runner Docker image")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	runnerImageFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "runner-image" {
			runnerImageFlagSet = true
		}
	})

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	allowNonLoopback := false
	if strings.TrimSpace(tcpAddr) != "" {
		cfg.ControlAddr = strings.TrimSpace(tcpAddr)
		allowNonLoopback = true
	}
	if strings.TrimSpace(socketPath) != "" {
		cfg.ControlSocket = strings.TrimSpace(socketPath)
		cfg.Paths.ControlSocket = cfg.ControlSocket
	}
	if strings.TrimSpace(tokenFile) != "" {
		cfg.Paths.APITokenFile = strings.TrimSpace(tokenFile)
	}

	apiToken, err := loadDaemonAPIToken(cfg.Paths.APITokenFile)
	if err != nil {
		return err
	}

	logger := log.New(stderr, "ci-runners: ", log.LstdFlags)
	logf := func(format string, args ...any) {
		logger.Printf(format, args...)
	}

	patStore := auth.NewPATStore(cfg.Paths.PATDir)
	provider, err := defaultForgeProvider()
	if err != nil {
		return err
	}
	var tokenProvider auth.TokenProvider = patStore
	var tokenReloader func(config.Config) (auth.TokenProvider, error)
	if ghProvider, ok := provider.(*forgegithub.Provider); ok {
		secrets := auth.NewSecretStore(filepath.Join(cfg.Paths.RunDir, "secrets.d"))
		initialProvider, tpErr := ghProvider.NewTokenProvider(cfg, secrets, patStore)
		if tpErr != nil {
			return fmt.Errorf("configure forge token provider (%s): %w", provider.Name(), tpErr)
		}
		reloadable := auth.NewReloadableTokenProvider(initialProvider)
		tokenProvider = reloadable
		tokenReloader = func(newCfg config.Config) (auth.TokenProvider, error) {
			return ghProvider.NewTokenProvider(newCfg, secrets, patStore)
		}
	}
	forgeClient, err := provider.NewClient(forge.ClientConfig{Tokens: tokenProvider})
	if err != nil {
		return fmt.Errorf("create forge client (%s): %w", provider.Name(), err)
	}
	pinnedRunnerImage := ""
	fallbackRunnerImage := ""
	if runnerImageFlagSet && strings.TrimSpace(runnerImage) != "" {
		pinnedRunnerImage = strings.TrimSpace(runnerImage)
		if strings.TrimSpace(cfg.RunnerImage) != "" {
			logf("warning: --runner-image=%q overrides config.yaml runner_image=%q", pinnedRunnerImage, cfg.RunnerImage)
		}
	} else if strings.TrimSpace(runnerImage) != "" {
		// CI_RUNNER_IMAGE env fallback (non-pinning; overridable by config.yaml reloads).
		fallbackRunnerImage = strings.TrimSpace(runnerImage)
	}
	resolvedRunnerImage := pinnedRunnerImage
	if resolvedRunnerImage == "" {
		resolvedRunnerImage = strings.TrimSpace(cfg.RunnerImage)
	}
	if resolvedRunnerImage == "" {
		resolvedRunnerImage = fallbackRunnerImage
	}
	if cfg.EffectiveRuntimeProfile().IsVM() {
		vmClient, vmOpts, vmErr := buildVMDaemonClientAndOptions(cfg, pinnedRunnerImage, logf)
		if vmErr != nil {
			return vmErr
		}
		if fallbackRunnerImage != "" {
			vmOpts = append(vmOpts, daemon.WithFallbackRunnerImage(fallbackRunnerImage))
		}
		if tokenReloader != nil {
			vmOpts = append(vmOpts, daemon.WithTokenProviderReloader(tokenReloader))
		}
		return serveDaemon(cfg, allowNonLoopback, apiToken, forgeClient, vmClient, tokenProvider, vmOpts, logf)
	}
	dockerClient := newDaemonDockerClient(cfg, resolvedRunnerImage)

	podNetMgr := daemon.NewDockerPodNetworkManager(
		network.NewManager(nil),
		os.Getenv("CI_EGRESS_CONTAINER"),
	)
	gitSeedMgr := daemon.NewLocalGitSeedManager(
		filepath.Join(cfg.Paths.StateDir, "mirrors"),
		filepath.Join(cfg.Paths.StateDir, "scratch"),
	).WithRemoteURL(provider.GitRemoteURL).WithLogger(logf)
	if hostStateDir := strings.TrimSpace(os.Getenv("CI_RUNNERS_STATE_DIR")); hostStateDir != "" {
		gitSeedMgr.WithHostScratchRoot(filepath.Join(hostStateDir, "scratch"))
	}
	opts := newDaemonOptions(cfg, pinnedRunnerImage, logf, podNetMgr, gitSeedMgr)
	if fallbackRunnerImage != "" {
		opts = append(opts, daemon.WithFallbackRunnerImage(fallbackRunnerImage))
	}
	if tokenReloader != nil {
		opts = append(opts, daemon.WithTokenProviderReloader(tokenReloader))
	}
	helperImage := strings.TrimSpace(os.Getenv("CI_ORCHESTRATOR_IMAGE"))
	if helperImage == "" {
		helperImage = cache.DefaultHelperImage
	}
	cacheMgr := cache.New(cache.Config{
		VolumeName:  daemon.DefaultCacheVolume,
		MaxBytes:    cfg.CacheMaxBytes(),
		HelperImage: helperImage,
		Logf:        logf,
	})
	opts = append(opts,
		daemon.WithHostCachePruner(cacheMgr, daemon.DefaultHostCachePruneInterval),
		daemon.WithConfigReload(cfg.Paths.ConfigFile),
	)
	if regCacheDir := strings.TrimSpace(os.Getenv("CI_REGISTRY_CACHE_DIR")); regCacheDir != "" {
		capBytes := int64(registry.DefaultCacheCapGB) << 30
		if rawGB := strings.TrimSpace(os.Getenv("CI_REGISTRY_CACHE_CAP_GB")); rawGB != "" {
			if gb, parseErr := strconv.Atoi(rawGB); parseErr == nil && gb > 0 {
				capBytes = int64(gb) << 30
			}
		}
		regCapper := daemon.NewLocalRegistryCacheCapper(regCacheDir, capBytes, nil, logf)
		opts = append(opts, daemon.WithRegistryCacheCap(regCapper, daemon.DefaultRegistryCapInterval))
	}

	return serveDaemon(cfg, allowNonLoopback, apiToken, forgeClient, dockerClient, tokenProvider, opts, logf)
}

func newForgeRegistry() (*forge.Registry, error) {
	reg := forge.NewRegistry()
	if err := reg.Register(forgegithub.NewProvider()); err != nil {
		return nil, err
	}
	return reg, nil
}

func defaultForgeProvider() (forge.Provider, error) {
	reg, err := newForgeRegistry()
	if err != nil {
		return nil, fmt.Errorf("register forge providers: %w", err)
	}
	provider, err := reg.Default()
	if err != nil {
		return nil, fmt.Errorf("resolve forge provider: %w", err)
	}
	return provider, nil
}

func newDaemonForgeClient(tokens forge.TokenSource) (forge.Client, error) {
	provider, err := defaultForgeProvider()
	if err != nil {
		return nil, err
	}
	client, err := provider.NewClient(forge.ClientConfig{Tokens: tokens})
	if err != nil {
		return nil, fmt.Errorf("create forge client (%s): %w", provider.Name(), err)
	}
	return client, nil
}

func serveDaemon(cfg config.Config, allowNonLoopback bool, apiToken auth.APIToken, forgeClient forge.Client, dockerClient daemon.DockerClient, patStore auth.TokenProvider, opts []daemon.Option, logf func(string, ...any)) error {
	d, err := daemon.NewDaemon(cfg, forgeClient, dockerClient, patStore, opts...)
	if err != nil {
		return err
	}

	srv, err := control.NewServer(d, control.Options{
		TCPAddr:             cfg.ControlAddr,
		AllowNonLoopbackTCP: allowNonLoopback,
		APIToken:            apiToken,
		SocketPath:          cfg.ControlSocket,
		Logf:                logf,
	})
	if err != nil {
		return err
	}
	if err := srv.Start(); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runErr := d.Run(ctx)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutErr := srv.Shutdown(shutdownCtx)

	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		return errors.Join(runErr, shutErr)
	}
	return shutErr
}

func buildVMDaemonClientAndOptions(
	cfg config.Config,
	runnerImage string,
	logf func(string, ...any),
) (daemon.DockerClient, []daemon.Option, error) {
	profile := cfg.EffectiveRuntimeProfile()
	if strings.TrimSpace(cfg.VM.BaseImage) == "" {
		return nil, nil, fmt.Errorf("runtime_profile %q requires non-empty vm.base_image", profile)
	}
	vmCfg := cfg.VM
	if strings.TrimSpace(vmCfg.WorkDir) == "" {
		vmCfg.WorkDir = filepath.Join(cfg.Paths.StateDir, "vms")
	}
	var drv vm.Driver
	switch profile {
	case config.RuntimeTart:
		drv = vm.NewTartDriver(nil, nil, nil)
	case config.RuntimeQEMU:
		drv = vm.NewQEMUDriver(nil, nil, vmCfg.WorkDir, "")
	case config.RuntimeHyperV:
		drv = vm.NewHyperVDriver(nil, vmCfg.WorkDir, vmCfg.Binary)
	}
	vmMgr, err := vm.NewManager(profile, drv, vmCfg.WorkDir)
	if err != nil {
		return nil, nil, err
	}
	opts := append(newDaemonOptions(cfg, runnerImage, logf, nil, nil), daemon.WithConfigReload(cfg.Paths.ConfigFile))
	return daemon.NewVMPodClient(vmMgr, vmCfg), opts, nil
}

func newDaemonDockerClient(cfg config.Config, runnerImage string) *daemon.CLIDockerClient {
	profile := cfg.EffectiveRuntimeProfile()
	return daemon.NewCLIDockerClient(
		daemon.WithDockerImage(runnerImage),
		daemon.WithDockerRuntimeProfile(profile),
		daemon.WithRuntime(profile.OCIRuntime()),
	)
}

func newDaemonOptions(
	cfg config.Config,
	runnerImage string,
	logf func(string, ...any),
	podNetMgr daemon.PodNetworkManager,
	gitSeedMgr daemon.GitSeedManager,
) []daemon.Option {
	profile := cfg.EffectiveRuntimeProfile()
	opts := []daemon.Option{
		daemon.WithBuildInfo(version, commit),
		daemon.WithRunnerImage(runnerImage),
		daemon.WithRuntimeProfile(profile),
	}
	if logf != nil {
		opts = append(opts, daemon.WithLogger(logf))
	}
	if podNetMgr != nil {
		opts = append(opts, daemon.WithPodNetwork(podNetMgr))
	}
	if gitSeedMgr != nil {
		opts = append(opts, daemon.WithGitSeed(gitSeedMgr))
	}
	return opts
}

func loadDaemonAPIToken(path string) (auth.APIToken, error) {
	tok, err := auth.LoadAPIToken(path)
	if err == nil {
		return tok, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return auth.LoadOrCreateAPIToken(path)
	}
	return auth.APIToken{}, err
}

func runUnlockCmd(args []string, stdin io.Reader, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("unlock", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var useStdin bool
	var wait bool
	var waitWorker bool
	var unwrap bool
	var wrapCmd string
	var owner string
	var timeoutRaw string
	var patDir string
	var githubURL string

	fs.BoolVar(&useStdin, "stdin", false, "Read PAT from stdin")
	fs.BoolVar(&wait, "wait", false, "Wait for readiness and store PAT asynchronously")
	fs.BoolVar(&waitWorker, "wait-worker", false, "Internal detached unlock worker")
	fs.BoolVar(&unwrap, "unwrap", false, "Unwrap stdin payload via PIN_VAULT_WRAP before validation")
	fs.StringVar(&wrapCmd, "wrap-cmd", "", "Override PIN_VAULT_WRAP executable path")
	fs.StringVar(&owner, "owner", "", "Target GitHub owner/org (defaults to GET /user login)")
	fs.StringVar(&timeoutRaw, "timeout", auth.DefaultUnlockTimeout.String(), "Timeout for --wait retries")
	fs.StringVar(&patDir, "pat-dir", deps.defaultPATDir, "PAT directory")
	fs.StringVar(&githubURL, "github-url", deps.defaultGitHubURL, "GitHub REST API base URL")
	appUnlock := fs.Bool("app", false, "Unlock GitHub App PEM private key into RAM secret store")
	appID := fs.Int64("app-id", 0, "GitHub App ID (defaults to forge.github.app_id from config)")
	secretsDir := fs.String("secrets-dir", auth.DefaultSecretsDir, "RAM secrets directory for --app")
	configPath := fs.String("config", "", "Path to config.yaml")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("PAT must be supplied via stdin, not as positional arguments")
	}
	if waitWorker && (unwrap || strings.TrimSpace(wrapCmd) != "") {
		return errors.New("--wait-worker cannot be combined with --unwrap or --wrap-cmd")
	}

	timeout, err := parseDurationOrSeconds(timeoutRaw)
	if err != nil {
		return fmt.Errorf("invalid --timeout %q: %w", timeoutRaw, err)
	}

	provider, err := defaultForgeProvider()
	if err != nil {
		return err
	}
	if *appUnlock {
		return runAppUnlock(context.Background(), provider, *configPath, *secretsDir, githubURL, *appID, stdin, stdout, deps)
	}

	client := &auth.UnlockClient{
		PATDir:        patDir,
		GitHubBaseURL: githubURL,
		Validator:     provider.NewValidator(githubURL),
		TmpfsChecker:  deps.tmpfsChecker,
		WrapCommand:   strings.TrimSpace(wrapCmd),
		LogWriter:     stderr,
	}

	opts := auth.UnlockOptions{
		Owner:   owner,
		Wait:    wait,
		Timeout: timeout,
		Unwrap:  unwrap,
		Stdin:   stdin,
	}

	ctx := context.Background()
	if waitWorker {
		return runUnlockWaitWorker(ctx, client, opts)
	}

	if !useStdin && isTerminalReader(stdin) {
		_, _ = fmt.Fprint(stderr, "Paste GitHub PAT, press Enter, then Ctrl+D: ")
	}

	if err := client.Unlock(ctx, opts); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "unlocked")
	return nil
}

func runAppUnlock(ctx context.Context, provider forge.Provider, configPath, secretsDir, githubURL string, appID int64, stdin io.Reader, stdout io.Writer, deps cliDeps) error {
	ghProvider, ok := provider.(*forgegithub.Provider)
	if !ok {
		return fmt.Errorf("provider %q does not support GitHub App unlock", provider.Name())
	}
	if appID <= 0 {
		cfg, err := config.Load(configPath)
		if err != nil {
			return fmt.Errorf("load config for --app: %w", err)
		}
		var appCfg forgegithub.AppConfig
		if _, err := cfg.DecodeForgeConfig(forgegithub.ProviderName, &appCfg); err != nil {
			return err
		}
		appID = appCfg.AppID
	}
	pemBytes, err := io.ReadAll(io.LimitReader(stdin, 64*1024+1))
	if err != nil {
		return fmt.Errorf("read PEM private key from stdin: %w", err)
	}
	defer clear(pemBytes)
	if _, _, err := ghProvider.NewAppValidator(appID, githubURL).Validate(ctx, pemBytes); err != nil {
		return err
	}
	if err := auth.NewSecretStore(secretsDir, auth.WithSecretTmpfsChecker(deps.tmpfsChecker)).Set(forgegithub.AppSecretNamespace, forgegithub.AppPrivateKeySecret, pemBytes); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "unlocked")
	return nil
}

func isTerminalReader(r io.Reader) bool {
	type statter interface {
		Stat() (os.FileInfo, error)
	}
	f, ok := r.(statter)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func parseDurationOrSeconds(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return auth.DefaultUnlockTimeout, nil
	}
	if d, err := time.ParseDuration(trimmed); err == nil {
		if d <= 0 {
			return 0, errors.New("duration must be positive")
		}
		return d, nil
	}
	secs, err := strconv.Atoi(trimmed)
	if err != nil || secs <= 0 {
		return 0, errors.New("expected positive duration or integer seconds")
	}
	return time.Duration(secs) * time.Second, nil
}

type controlTransportFlags struct {
	socketPath string
	tcpAddr    string
	tokenFile  string
}

func registerTransportFlags(fs *flag.FlagSet, f *controlTransportFlags) {
	fs.StringVar(&f.socketPath, "socket", "", "Control API Unix socket path")
	fs.StringVar(&f.tcpAddr, "addr", "", "Control API loopback TCP address")
	fs.StringVar(&f.tokenFile, "token-file", "", "Control API Bearer token file")
}

type resolvedControlClient struct {
	httpClient *http.Client
	baseURL    string
	bearer     string
	viaSocket  bool
}

func resolveControlClient(flags controlTransportFlags, deps cliDeps) (*resolvedControlClient, error) {
	timeout := deps.httpTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	sockFlag := strings.TrimSpace(flags.socketPath)
	addrFlag := strings.TrimSpace(flags.tcpAddr)
	tokenFile := strings.TrimSpace(flags.tokenFile)
	if tokenFile == "" {
		tokenFile = deps.defaultTokenFile
	}

	// Precedence: --socket -> --addr -> default socket if accessible -> default TCP with LoadAPIToken.
	if sockFlag != "" {
		return newUnixControlClient(sockFlag, timeout), nil
	}
	if addrFlag != "" {
		return newTCPControlClient(addrFlag, tokenFile, timeout)
	}
	if deps.defaultSocketPath != "" && isUnixSocketAccessible(deps.defaultSocketPath) {
		return newUnixControlClient(deps.defaultSocketPath, timeout), nil
	}
	return newTCPControlClient(deps.defaultTCPAddr, tokenFile, timeout)
}

func isUnixSocketAccessible(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func newUnixControlClient(sockPath string, timeout time.Duration) *resolvedControlClient {
	return &resolvedControlClient{
		viaSocket: true,
		baseURL:   "http://localhost",
		httpClient: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
				},
			},
		},
	}
}

func newTCPControlClient(addr, tokenFile string, timeout time.Duration) (*resolvedControlClient, error) {
	tok, err := auth.LoadAPIToken(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("load api token %q: %w", tokenFile, err)
	}
	return &resolvedControlClient{
		viaSocket: false,
		baseURL:   "http://" + strings.TrimSpace(addr),
		bearer:    tok.Value(),
		httpClient: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *resolvedControlClient) do(ctx context.Context, method, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errPayload) == nil && errPayload.Error != "" {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, errPayload.Error)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

func runStatusCmd(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var asJSON bool
	var tFlags controlTransportFlags
	fs.BoolVar(&asJSON, "json", false, "Print status as JSON")
	registerTransportFlags(fs, &tFlags)

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	client, err := resolveControlClient(tFlags, deps)
	if err != nil {
		return err
	}
	body, err := client.do(context.Background(), http.MethodGet, "/status")
	if err != nil {
		return err
	}

	if asJSON {
		var formatted bytes.Buffer
		if err := json.Indent(&formatted, bytes.TrimSpace(body), "", "  "); err == nil {
			_, _ = fmt.Fprintln(stdout, formatted.String())
		} else {
			_, _ = fmt.Fprintln(stdout, string(bytes.TrimSpace(body)))
		}
		return nil
	}

	var snap daemon.StatusSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return fmt.Errorf("decode status response: %w", err)
	}
	printHumanStatus(stdout, snap)
	return nil
}

func printHumanStatus(w io.Writer, snap daemon.StatusSnapshot) {
	_, _ = fmt.Fprintf(w, "ci-runners %s (%s) schema=%d locked=%t paused=%t\n",
		snap.Version, snap.Commit, snap.Schema, snap.Locked, snap.Paused)
	_, _ = fmt.Fprintf(w, "slots: little=%d/%d big=%d/%d mega=%d/%d\n",
		snap.Slots.Little.Used, snap.Slots.Little.Count,
		snap.Slots.Big.Used, snap.Slots.Big.Count,
		snap.Slots.Mega.Used, snap.Slots.Mega.Count)
	if snap.Pool != nil {
		_, _ = fmt.Fprintf(w, "pool: mem=%d/%dMiB cpu=%d/%d\n",
			snap.Pool.MemoryUsedMiB, snap.Pool.MemoryLimitMiB,
			snap.Pool.CPUsUsed, snap.Pool.CPUsLimit)
	}
	_, _ = fmt.Fprintf(w, "pods=%d queue=%d non_local_queued=%d repos=%d\n",
		len(snap.Pods), len(snap.Queue), snap.NonLocalQueued, len(snap.Repos))
	_, _ = fmt.Fprintf(w, "cache_bytes=%d cache_max_bytes=%d\n",
		snap.CacheBytes, snap.CacheMaxBytes)
	if snap.Waiting != nil && *snap.Waiting != "" {
		_, _ = fmt.Fprintf(w, "waiting: %s\n", *snap.Waiting)
	}
	if snap.Draining != nil {
		_, _ = fmt.Fprintf(w, "draining: %s (%s) %ds overdue=%t\n",
			snap.Draining.Repo, snap.Draining.Ref, snap.Draining.Seconds, snap.Draining.Overdue)
	}
}

func runPauseCmd(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("pause", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var tFlags controlTransportFlags
	registerTransportFlags(fs, &tFlags)

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	client, err := resolveControlClient(tFlags, deps)
	if err != nil {
		return err
	}
	if _, err := client.do(context.Background(), http.MethodPost, "/pause"); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "paused")
	return nil
}

func runResumeCmd(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var tFlags controlTransportFlags
	registerTransportFlags(fs, &tFlags)

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	client, err := resolveControlClient(tFlags, deps)
	if err != nil {
		return err
	}
	if _, err := client.do(context.Background(), http.MethodPost, "/resume"); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "resumed")
	return nil
}

func runSetupCheck(ctx context.Context, deps cliDeps, opts setup.Options) setup.Report {
	if deps.setupCheckerWithOpts != nil {
		return deps.setupCheckerWithOpts(ctx, opts)
	}
	if deps.setupChecker != nil {
		return deps.setupChecker(ctx)
	}
	return setup.Run(ctx, opts)
}

func validateProfileFlag(raw string) (config.RuntimeProfile, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	profile := config.RuntimeProfile(trimmed)
	if !profile.IsValid() {
		return "", fmt.Errorf("invalid --profile %q: expected kata-dragonball, kata-vz, sysbox, tart, qemu, or hyperv", trimmed)
	}
	return profile, nil
}

func loadConfigWithProfilePresence(path string) (config.Config, bool, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return config.Config{}, false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, false, nil
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return cfg, false, nil
	}
	val, ok := raw["runtime_profile"]
	if !ok || val == nil {
		return cfg, false, nil
	}
	if s, isStr := val.(string); isStr && strings.TrimSpace(s) == "" {
		return cfg, false, nil
	}
	return cfg, true, nil
}

func runSetupCmd(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var asJSON bool
	var forceHost bool
	var printFirewall bool
	var installFirewall bool
	var printRuntimeDir bool
	var installRuntimeDir bool
	var profileRaw string
	var configPath string
	fs.BoolVar(&asJSON, "json", false, "Print readiness report as JSON")
	fs.BoolVar(&forceHost, "force-host", false, "Run full host readiness checks even inside a container")
	fs.BoolVar(&printFirewall, "print-firewall", false, "Print the firewall script and systemd unit to stdout")
	fs.BoolVar(&installFirewall, "install-firewall", false, "Install and enable ci-runners-firewall.service (requires root)")
	fs.BoolVar(&printRuntimeDir, "print-runtime-dir", false, "Print the /run/ci-runners systemd mount unit and tmpfiles rule to stdout")
	fs.BoolVar(&installRuntimeDir, "install-runtime-dir", false, "Install and enable the /run/ci-runners tmpfs mount unit (requires root)")
	fs.StringVar(&profileRaw, "profile", "", "Runtime profile (kata-dragonball, kata-vz, sysbox, tart, qemu, hyperv)")
	fs.StringVar(&configPath, "config", "", "Path to config.yaml")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if printFirewall && installFirewall {
		return errors.New("--print-firewall and --install-firewall cannot be used together")
	}
	if printRuntimeDir && installRuntimeDir {
		return errors.New("--print-runtime-dir and --install-runtime-dir cannot be used together")
	}
	if (printFirewall || installFirewall) && (printRuntimeDir || installRuntimeDir) {
		return errors.New("firewall flags and runtime-dir flags cannot be used together")
	}
	if asJSON && (printFirewall || installFirewall || printRuntimeDir || installRuntimeDir) {
		return errors.New("--json cannot be combined with --print-firewall, --install-firewall, --print-runtime-dir, or --install-runtime-dir")
	}

	profileOverride, err := validateProfileFlag(profileRaw)
	if err != nil {
		return err
	}

	if printFirewall {
		return setup.PrintFirewall(stdout, setup.DefaultFirewallScriptPath)
	}
	if printRuntimeDir {
		return setup.PrintRuntimeDir(stdout, setup.DefaultRuntimeDir)
	}

	ctx := context.Background()
	if installFirewall {
		installer := deps.firewallInstaller
		if installer == nil {
			installer = setup.InstallFirewall
		}
		if err := installer(ctx, setup.FirewallInstallOptions{}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "installed %s and enabled %s\n", setup.DefaultFirewallScriptPath, setup.DefaultFirewallUnitName)
		return nil
	}
	if installRuntimeDir {
		installer := deps.runtimeDirInstaller
		if installer == nil {
			installer = setup.InstallRuntimeDir
		}
		if err := installer(ctx, setup.RuntimeDirInstallOptions{}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "installed %s and %s\n", setup.DefaultRuntimeMountUnitPath, setup.DefaultRuntimeTmpfilesPath)
		return nil
	}

	var checks []setup.CheckResult
	var opts setup.Options
	if strings.TrimSpace(configPath) != "" {
		cfg, hasProfile, err := loadConfigWithProfilePresence(configPath)
		if err != nil {
			checks = append(checks, setup.CheckResult{
				Name:        "config",
				Status:      setup.StatusFail,
				Detail:      fmt.Sprintf("load %s: %v", configPath, err),
				Remediation: "Fix configuration errors in the config.yaml file passed to --config.",
			})
		} else {
			checks = append(checks, setup.CheckResult{
				Name:   "config",
				Status: setup.StatusPass,
				Detail: fmt.Sprintf("loaded %s (%d repos)", configPath, len(cfg.Repos)),
			})
			cfgCopy := cfg
			opts.Config = &cfgCopy
			if hasProfile {
				opts.RuntimeProfile = cfg.RuntimeProfile
			}
		}
	}
	if profileOverride != "" {
		opts.RuntimeProfile = profileOverride
	}
	opts.ForceHostChecks = forceHost

	hostReport := runSetupCheck(ctx, deps, opts)
	checks = append(checks, hostReport.Checks...)
	report := hostReport.WithChecks(checks)

	if err := writeSetupReport(stdout, report, asJSON); err != nil {
		return err
	}
	if !report.OK {
		return errors.New("host readiness checks failed")
	}
	return nil
}

func runDoctorCmd(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var asJSON bool
	var forceHost bool
	var configPath string
	var profileRaw string
	var tFlags controlTransportFlags
	fs.BoolVar(&asJSON, "json", false, "Print doctor report as JSON")
	fs.BoolVar(&forceHost, "force-host", false, "Run full host readiness checks even inside a container")
	fs.StringVar(&configPath, "config", "", "Path to config.yaml")
	fs.StringVar(&profileRaw, "profile", "", "Runtime profile override (kata-dragonball, kata-vz, sysbox, tart, qemu, hyperv)")
	registerTransportFlags(fs, &tFlags)

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	profileOverride, err := validateProfileFlag(profileRaw)
	if err != nil {
		return err
	}

	ctx := context.Background()
	effectiveDeps := deps
	var checks []setup.CheckResult
	var opts setup.Options

	if strings.TrimSpace(configPath) != "" {
		cfg, hasProfile, err := loadConfigWithProfilePresence(configPath)
		if err != nil {
			checks = append(checks, setup.CheckResult{
				Name:        "config",
				Status:      setup.StatusFail,
				Detail:      fmt.Sprintf("load %s: %v", configPath, err),
				Remediation: "Fix configuration errors in the config.yaml file passed to --config.",
			})
		} else {
			checks = append(checks, setup.CheckResult{
				Name:   "config",
				Status: setup.StatusPass,
				Detail: fmt.Sprintf("loaded %s (%d repos)", configPath, len(cfg.Repos)),
			})
			cfgCopy := cfg
			opts.Config = &cfgCopy
			if hasProfile {
				opts.RuntimeProfile = cfg.RuntimeProfile
			}
			if strings.TrimSpace(cfg.ControlSocket) != "" {
				effectiveDeps.defaultSocketPath = strings.TrimSpace(cfg.ControlSocket)
			}
			if strings.TrimSpace(cfg.ControlAddr) != "" {
				effectiveDeps.defaultTCPAddr = strings.TrimSpace(cfg.ControlAddr)
			}
			if strings.TrimSpace(cfg.Paths.APITokenFile) != "" {
				effectiveDeps.defaultTokenFile = strings.TrimSpace(cfg.Paths.APITokenFile)
			}
		}
	}
	if profileOverride != "" {
		opts.RuntimeProfile = profileOverride
	}
	opts.ForceHostChecks = forceHost

	hostReport := runSetupCheck(ctx, effectiveDeps, opts)
	checks = append(checks, hostReport.Checks...)

	client, err := resolveControlClient(tFlags, effectiveDeps)
	if err != nil {
		checks = append(checks, setup.CheckResult{
			Name:        "control_api",
			Status:      setup.StatusFail,
			Detail:      fmt.Sprintf("resolve control client: %v", err),
			Remediation: "Start the ci-runners daemon (docker compose up -d) or pass --socket/--addr.",
		})
	} else if _, err := client.do(ctx, http.MethodGet, "/health"); err != nil {
		checks = append(checks, setup.CheckResult{
			Name:        "control_api",
			Status:      setup.StatusFail,
			Detail:      fmt.Sprintf("GET /health failed: %v", err),
			Remediation: "Start the ci-runners daemon (docker compose up -d) and verify Control API socket/port.",
		})
	} else {
		checks = append(checks, setup.CheckResult{
			Name:   "control_api",
			Status: setup.StatusPass,
			Detail: "Control API /health is reachable",
		})
	}

	report := hostReport.WithChecks(checks)
	if err := writeSetupReport(stdout, report, asJSON); err != nil {
		return err
	}
	if !report.OK {
		return errors.New("doctor checks failed")
	}
	return nil
}

func writeSetupReport(w io.Writer, report setup.Report, asJSON bool) error {
	if asJSON {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("encode report: %w", err)
		}
		_, _ = fmt.Fprintln(w, string(b))
		return nil
	}
	setup.FormatReport(w, report)
	return nil
}

func runSockProxyCmd(args []string, stdin io.Reader, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("_sock-proxy", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultSock := strings.TrimSpace(os.Getenv("CI_RUNNERS_SOCKET"))
	if defaultSock == "" {
		defaultSock = deps.defaultSocketPath
	}

	var sockPath string
	fs.StringVar(&sockPath, "socket", defaultSock, "Control API Unix socket path")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if strings.TrimSpace(sockPath) == "" {
		sockPath = deps.defaultSocketPath
	}
	return runSockProxy(sockPath, stdin, stdout)
}

func runSockProxy(sockPath string, stdin io.Reader, stdout io.Writer) error {
	addr := &net.UnixAddr{Name: sockPath, Net: "unix"}
	conn, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return fmt.Errorf("dial unix socket %q: %w", sockPath, err)
	}
	defer conn.Close()

	writeDone := make(chan error, 1)
	go func() {
		_, wErr := io.Copy(conn, stdin)
		cwErr := conn.CloseWrite()
		if wErr != nil {
			writeDone <- wErr
			return
		}
		writeDone <- cwErr
	}()

	_, readErr := io.Copy(stdout, conn)
	_ = conn.CloseRead()

	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()

	select {
	case wErr := <-writeDone:
		if readErr != nil {
			return readErr
		}
		return wErr
	case <-timer.C:
		return readErr
	}
}

func runMCPCmd(args []string, stdin io.Reader, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var tFlags controlTransportFlags
	registerTransportFlags(fs, &tFlags)

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	provider, err := defaultForgeProvider()
	if err != nil {
		return err
	}

	srv := &mcp.Server{
		Version: version,
		Handlers: mcp.Handlers{
			AllowedLogDomains: provider.AllowedLogDomains(),
			FetchStatus: func(ctx context.Context) (json.RawMessage, error) {
				client, err := resolveControlClient(tFlags, deps)
				if err != nil {
					return nil, err
				}
				body, err := client.do(ctx, http.MethodGet, "/status")
				if err != nil {
					return nil, err
				}
				return json.RawMessage(body), nil
			},
			RunDoctor: func(ctx context.Context) (json.RawMessage, error) {
				client, err := resolveControlClient(tFlags, deps)
				if err != nil {
					b, _ := json.Marshal(map[string]any{
						"ok":          false,
						"control_api": "error",
						"error":       err.Error(),
					})
					return json.RawMessage(b), nil
				}
				if _, err := client.do(ctx, http.MethodGet, "/health"); err != nil {
					b, _ := json.Marshal(map[string]any{
						"ok":          false,
						"control_api": "unhealthy",
						"error":       err.Error(),
					})
					return json.RawMessage(b), nil
				}
				return json.RawMessage(`{"ok":true,"control_api":"healthy"}`), nil
			},
		},
	}
	return srv.Serve(context.Background(), stdin, stdout)
}

type cachePruneHelperOutput struct {
	ReclaimedBytes int64 `json:"reclaimed_bytes"`
	RemainingBytes int64 `json:"remaining_bytes"`
}

func runCachePruneHelperCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("cache-prune-helper", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var dir string
	var maxBytes int64
	fs.StringVar(&dir, "dir", "/mnt/cache", "Cache directory path to prune")
	fs.Int64Var(&maxBytes, "max-bytes", -1, "Maximum host cache size in bytes (>= 0)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if maxBytes < 0 {
		return fmt.Errorf("--max-bytes must be >= 0 (got %d)", maxBytes)
	}
	cleanDir := strings.TrimSpace(dir)
	if cleanDir == "" {
		return errors.New("--dir must not be empty")
	}

	reclaimed, remaining, err := cache.PruneHostCache(cleanDir, maxBytes, time.Now())
	if err != nil {
		return err
	}
	payload, err := json.Marshal(cachePruneHelperOutput{
		ReclaimedBytes: reclaimed,
		RemainingBytes: remaining,
	})
	if err != nil {
		return fmt.Errorf("encode prune stats: %w", err)
	}
	_, _ = fmt.Fprintln(stdout, string(payload))
	return nil
}

func runLockCmd(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("lock", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var owner string
	var patDir string
	fs.StringVar(&owner, "owner", "", "Remove only the PAT for this GitHub owner")
	fs.StringVar(&patDir, "pat-dir", deps.defaultPATDir, "Directory containing tmpfs-backed PAT files")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	var opts []auth.PATStoreOption
	if deps.tmpfsChecker != nil {
		opts = append(opts, auth.WithTmpfsChecker(deps.tmpfsChecker))
	}
	store := auth.NewPATStore(patDir, opts...)

	if strings.TrimSpace(owner) != "" {
		if err := store.Delete(owner); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "locked %s\n", strings.ToLower(strings.TrimSpace(owner)))
		return nil
	}
	if err := store.Lock(); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "locked")
	return nil
}
