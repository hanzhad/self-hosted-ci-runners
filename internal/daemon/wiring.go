package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/gitmirror"
	"github.com/hanzhad/self-hosted-ci-runners/internal/network"
	"github.com/hanzhad/self-hosted-ci-runners/internal/registry"
)

const (
	// DefaultEgressContainer is the default container name attached to per-pod /29 networks.
	DefaultEgressContainer = "ci-egress"
	// DefaultEgressProxyPort is the HTTP/HTTPS egress proxy port on ci-egress.
	DefaultEgressProxyPort = 3128
	// DefaultRegistryPort is the read-only registry mirror port on ci-egress.
	DefaultRegistryPort = 5000
	// DefaultRegistryCapInterval is the periodic interval for registry cache cap checks.
	DefaultRegistryCapInterval = 10 * time.Minute
	// DefaultHostCachePruneInterval is the periodic interval for host cache LRU pruning.
	DefaultHostCachePruneInterval = 10 * time.Minute
)

// PodNetworkAllocation holds per-pod /29 network parameters passed to RunPodSpec.
type PodNetworkAllocation struct {
	Network        string
	PodIP          string
	EgressProxy    string
	RegistryMirror string
}

// PodNetworkManager allocates, releases, reconciles, and sweeps per-pod /29 networks.
type PodNetworkManager interface {
	Reconcile(ctx context.Context) error
	Allocate(ctx context.Context, podName string) (PodNetworkAllocation, error)
	Release(ctx context.Context, netName string) error
	SweepOrphans(ctx context.Context, activePods map[string]bool) error
}

// GitSeedManager updates bare repo mirrors and manages per-pod scratch directories.
type GitSeedManager interface {
	Prepare(ctx context.Context, podName, owner, repo, token string) (scratchDir string, err error)
	Cleanup(podName string) error
	SweepOrphans(activePods map[string]bool) error
}

// RegistryCacheCapper enforces the pull-through registry cache size cap.
type RegistryCacheCapper interface {
	Enforce(ctx context.Context) error
}

// HostCachePruner manages asynchronous LRU pruning and byte metrics for ci-runner-cache.
type HostCachePruner interface {
	TriggerAsync(ctx context.Context)
	WaitAsync()
	CachedBytes() int64
	MaxBytes() int64
	SetMaxBytes(maxBytes int64)
}

// DockerPodNetworkManager adapts network.Manager to PodNetworkManager.
type DockerPodNetworkManager struct {
	manager         *network.Manager
	egressContainer string
	proxyPort       int
	registryPort    int
}

// NewDockerPodNetworkManager constructs a PodNetworkManager backed by network.Manager.
func NewDockerPodNetworkManager(mgr *network.Manager, egressContainer string) *DockerPodNetworkManager {
	if mgr == nil {
		mgr = network.NewManager(nil)
	}
	eg := strings.TrimSpace(egressContainer)
	if eg == "" {
		eg = DefaultEgressContainer
	}
	return &DockerPodNetworkManager{
		manager:         mgr,
		egressContainer: eg,
		proxyPort:       DefaultEgressProxyPort,
		registryPort:    DefaultRegistryPort,
	}
}

// Reconcile seeds allocated subnet indices from existing Docker pod networks.
func (m *DockerPodNetworkManager) Reconcile(ctx context.Context) error {
	return m.manager.Reconcile(ctx)
}

// Allocate creates an isolated /29 pod network for podName and attaches ci-egress.
func (m *DockerPodNetworkManager) Allocate(ctx context.Context, podName string) (PodNetworkAllocation, error) {
	if strings.TrimSpace(podName) == "" {
		return PodNetworkAllocation{}, errors.New("podName must not be empty")
	}
	pn, err := m.manager.CreatePodNet(ctx, podNetHex8(podName), m.egressContainer)
	if err != nil {
		return PodNetworkAllocation{}, err
	}
	return PodNetworkAllocation{
		Network:        pn.Name,
		PodIP:          pn.PodIP,
		EgressProxy:    fmt.Sprintf("http://%s:%d", pn.EgressIP, m.proxyPort),
		RegistryMirror: fmt.Sprintf("http://%s:%d", pn.EgressIP, m.registryPort),
	}, nil
}

// Release disconnects ci-egress and removes the named pod network.
func (m *DockerPodNetworkManager) Release(ctx context.Context, netName string) error {
	return m.manager.RemovePodNet(ctx, netName, m.egressContainer)
}

// SweepOrphans removes pod networks not belonging to any pod in activePods.
func (m *DockerPodNetworkManager) SweepOrphans(ctx context.Context, activePods map[string]bool) error {
	activeNets := make(map[string]bool, len(activePods))
	for podName, active := range activePods {
		if !active || strings.TrimSpace(podName) == "" {
			continue
		}
		if netName, err := network.BridgeName(podNetHex8(podName)); err == nil {
			activeNets[netName] = true
		}
	}
	return m.manager.SweepOrphans(ctx, activeNets, m.egressContainer)
}

// podNetHex8 derives a deterministic 8-hex identifier for podName across restarts.
func podNetHex8(podName string) string {
	trimmed := strings.TrimSpace(podName)
	if idx := strings.LastIndexByte(trimmed, '-'); idx >= 0 && idx+1 < len(trimmed) {
		suffix := strings.ToLower(trimmed[idx+1:])
		if len(suffix) == 8 && isLowerHex(suffix) {
			return suffix
		}
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:4])
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// LocalGitSeedManager adapts gitmirror.Mirror and per-pod scratch dirs to GitSeedManager.
type LocalGitSeedManager struct {
	mirror          *gitmirror.Mirror
	scratchRoot     string
	hostScratchRoot string
	logf            func(string, ...any)
}

// NewLocalGitSeedManager constructs a GitSeedManager rooted at mirrorDir and scratchRoot.
func NewLocalGitSeedManager(mirrorDir, scratchRoot string) *LocalGitSeedManager {
	return &LocalGitSeedManager{
		mirror:      gitmirror.New(mirrorDir),
		scratchRoot: scratchRoot,
	}
}

// WithHostScratchRoot sets the host-side scratch root returned to Docker for bind mounts
// when ci-runners runs inside a container whose state mount path differs from the host path.
func (m *LocalGitSeedManager) WithHostScratchRoot(hostScratchRoot string) *LocalGitSeedManager {
	m.hostScratchRoot = strings.TrimSpace(hostScratchRoot)
	return m
}

// WithRemoteURL injects the forge provider's git remote URL builder into the underlying mirror.
func (m *LocalGitSeedManager) WithRemoteURL(fn func(owner, repo string) string) *LocalGitSeedManager {
	m.mirror.RemoteURLFn = fn
	return m
}

// WithLogger sets an optional logger callback for best-effort git-seed warnings.
func (m *LocalGitSeedManager) WithLogger(logf func(string, ...any)) *LocalGitSeedManager {
	m.logf = logf
	return m
}

func (m *LocalGitSeedManager) warnf(format string, args ...any) {
	if m.logf != nil {
		m.logf(format, args...)
	}
}

func (m *LocalGitSeedManager) hostScratchPath(podName string) string {
	root := strings.TrimSpace(m.hostScratchRoot)
	if root == "" {
		root = m.scratchRoot
	}
	return filepath.Join(root, podName)
}

// Prepare creates a dedicated pod scratch directory and makes a best-effort
// attempt to update the bare mirror for owner/repo and export a one-way git seed.
// Mirror sync or export errors log a warning and still return the pod scratch path
// so the pod spawns without a pre-populated seed.
func (m *LocalGitSeedManager) Prepare(ctx context.Context, podName, owner, repo, token string) (string, error) {
	if err := validatePodDirName(podName); err != nil {
		return "", err
	}
	if strings.TrimSpace(m.scratchRoot) == "" {
		return "", errors.New("scratchRoot must not be empty")
	}
	if err := os.MkdirAll(m.scratchRoot, 0o755); err != nil {
		return "", fmt.Errorf("create scratch root: %w", err)
	}
	podScratchDir := filepath.Join(m.scratchRoot, podName)
	if err := os.MkdirAll(podScratchDir, 0o755); err != nil {
		return "", fmt.Errorf("create pod scratch dir: %w", err)
	}
	if strings.TrimSpace(token) == "" {
		m.warnf("git-seed: no token available for %s/%s (pod=%s), skipping mirror sync and continuing without seed", owner, repo, podName)
		return m.hostScratchPath(podName), nil
	}
	if err := m.mirror.Sync(ctx, owner, repo, token); err != nil {
		if errors.Is(err, gitmirror.ErrRepoNotFoundOrUnauthorized) {
			m.warnf("git-seed: mirror sync failed for %s/%s (pod=%s), verify credential repository read access and permissions, continuing without seed: %v", owner, repo, podName, err)
		} else {
			m.warnf("git-seed: mirror sync failed for %s/%s (pod=%s), continuing without seed: %v", owner, repo, podName, err)
		}
		return m.hostScratchPath(podName), nil
	}
	if _, err := m.mirror.ExportSeed(ctx, owner, repo, podScratchDir); err != nil {
		_ = os.RemoveAll(filepath.Join(podScratchDir, "git-seed"))
		m.warnf("git-seed: seed export failed for %s/%s (pod=%s), continuing without seed: %v", owner, repo, podName, err)
		return m.hostScratchPath(podName), nil
	}
	return m.hostScratchPath(podName), nil
}

// Cleanup removes the pod scratch directory for podName.
func (m *LocalGitSeedManager) Cleanup(podName string) error {
	if err := validatePodDirName(podName); err != nil {
		return err
	}
	return gitmirror.CleanupScratch(m.scratchRoot, filepath.Join(m.scratchRoot, podName))
}

// SweepOrphans removes scratch subdirectories not belonging to any active pod.
func (m *LocalGitSeedManager) SweepOrphans(activePods map[string]bool) error {
	if strings.TrimSpace(m.scratchRoot) == "" {
		return nil
	}
	entries, err := os.ReadDir(m.scratchRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read scratch root: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if activePods[name] {
			continue
		}
		if err := gitmirror.CleanupScratch(m.scratchRoot, filepath.Join(m.scratchRoot, name)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func validatePodDirName(podName string) error {
	trimmed := strings.TrimSpace(podName)
	if trimmed == "" || trimmed == "." || trimmed == ".." || trimmed != podName {
		return fmt.Errorf("invalid pod scratch directory name %q", podName)
	}
	if strings.ContainsAny(trimmed, `/\`) {
		return fmt.Errorf("invalid pod scratch directory name %q", podName)
	}
	return nil
}

// LocalRegistryCacheCapper adapts registry.EnforceCacheCap to RegistryCacheCapper.
type LocalRegistryCacheCapper struct {
	dataDir  string
	capBytes int64
	runGC    func(context.Context) error
	logf     func(string, ...any)
}

// NewLocalRegistryCacheCapper constructs a RegistryCacheCapper for dataDir.
func NewLocalRegistryCacheCapper(
	dataDir string,
	capBytes int64,
	runGC func(context.Context) error,
	logf func(string, ...any),
) *LocalRegistryCacheCapper {
	if capBytes <= 0 {
		capBytes = int64(registry.DefaultCacheCapGB) << 30
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &LocalRegistryCacheCapper{
		dataDir:  dataDir,
		capBytes: capBytes,
		runGC:    runGC,
		logf:     logf,
	}
}

// Enforce checks the registry cache directory size and purges if over capBytes.
func (c *LocalRegistryCacheCapper) Enforce(ctx context.Context) error {
	sizeAfter, purged, err := registry.EnforceCacheCap(ctx, c.dataDir, c.capBytes, c.runGC)
	if err != nil {
		return err
	}
	if purged {
		c.logf("registry cache purged to %d bytes (cap %d)", sizeAfter, c.capBytes)
	}
	return nil
}
