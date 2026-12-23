package gitmirror

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var slugPartRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// ErrRepoNotFoundOrUnauthorized indicates git fetch failed due to missing repository access or authentication.
var ErrRepoNotFoundOrUnauthorized = errors.New("repository not found or unauthorized")

// Mirror maintains host-side bare git mirrors updated under a per-repo WLock
// and exported one-way under RLock into per-pod scratch directories.
type Mirror struct {
	BaseDir     string
	GitBin      string
	RemoteURLFn func(owner, repo string) string

	locksMu sync.Mutex
	locks   map[string]*sync.RWMutex
}

// Option configures a Mirror.
type Option func(*Mirror)

// WithRemoteURL injects a provider-specific HTTPS remote URL builder.
func WithRemoteURL(fn func(owner, repo string) string) Option {
	return func(m *Mirror) {
		m.RemoteURLFn = fn
	}
}

// New constructs a Mirror rooted at baseDir.
func New(baseDir string, opts ...Option) *Mirror {
	m := &Mirror{
		BaseDir: baseDir,
		GitBin:  "git",
		locks:   make(map[string]*sync.RWMutex),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *Mirror) gitBin() string {
	if strings.TrimSpace(m.GitBin) != "" {
		return m.GitBin
	}
	return "git"
}

func (m *Mirror) repoLock(key string) *sync.RWMutex {
	m.locksMu.Lock()
	defer m.locksMu.Unlock()
	if m.locks == nil {
		m.locks = make(map[string]*sync.RWMutex)
	}
	lk, ok := m.locks[key]
	if !ok {
		lk = &sync.RWMutex{}
		m.locks[key] = lk
	}
	return lk
}

// ValidateRepoSlug validates owner and repo names against path traversal.
func ValidateRepoSlug(owner, repo string) error {
	if !slugPartRE.MatchString(owner) || owner == "." || owner == ".." {
		return fmt.Errorf("invalid owner %q", owner)
	}
	if !slugPartRE.MatchString(repo) || repo == "." || repo == ".." {
		return fmt.Errorf("invalid repo %q", repo)
	}
	return nil
}

// MirrorPath returns the bare mirror directory for owner/repo.
func (m *Mirror) MirrorPath(owner, repo string) (string, error) {
	if strings.TrimSpace(m.BaseDir) == "" {
		return "", errors.New("mirror BaseDir must not be empty")
	}
	if err := ValidateRepoSlug(owner, repo); err != nil {
		return "", err
	}
	return filepath.Join(m.BaseDir, owner, repo+".git"), nil
}

// HardenedGitEnv builds GIT_CONFIG_COUNT environment variables that enforce
// protocol.file.allow=never, http.followRedirects=false, core.hooksPath=/dev/null,
// core.fsmonitor=false, and optional Authorization header without writing credentials to disk.
func HardenedGitEnv(baseEnv []string, remoteHost, token string, allowFileProtocol bool) []string {
	type kv struct{ k, v string }
	filePolicy := "never"
	if allowFileProtocol {
		filePolicy = "always"
	}
	pairs := []kv{
		{"protocol.file.allow", filePolicy},
		{"http.followRedirects", "false"},
		{"core.hooksPath", "/dev/null"},
		{"core.fsmonitor", "false"},
	}
	if tok, host := strings.TrimSpace(token), strings.TrimSpace(remoteHost); tok != "" && host != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
		pairs = append(pairs, kv{
			k: fmt.Sprintf("http.%s.extraheader", host),
			v: "Authorization: Basic " + basic,
		})
	}

	env := make([]string, 0, len(baseEnv)+2+len(pairs)*2)
	for _, e := range baseEnv {
		if strings.HasPrefix(e, "GIT_CONFIG_") || strings.HasPrefix(e, "GIT_TERMINAL_PROMPT=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT="+strconv.Itoa(len(pairs)),
	)
	for i, p := range pairs {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, p.k),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, p.v),
		)
	}
	return env
}

// Sync updates the host bare mirror for owner/repo from the configured remote HTTPS URL under WLock.
func (m *Mirror) Sync(ctx context.Context, owner, repo, token string) error {
	if err := ValidateRepoSlug(owner, repo); err != nil {
		return err
	}
	if m.RemoteURLFn == nil {
		return errors.New("mirror remote URL builder is not configured")
	}
	remoteURL := strings.TrimSpace(m.RemoteURLFn(owner, repo))
	if remoteURL == "" {
		return errors.New("mirror remote URL must not be empty")
	}
	u, err := url.Parse(remoteURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid mirror remote URL %q", remoteURL)
	}
	remoteHost := u.Scheme + "://" + u.Host + "/"
	return m.syncFromURL(ctx, owner, repo, remoteURL, remoteHost, token, false)
}

func (m *Mirror) syncFromURL(ctx context.Context, owner, repo, remoteURL, remoteHost, token string, allowFile bool) error {
	mirrorDir, err := m.MirrorPath(owner, repo)
	if err != nil {
		return err
	}
	lk := m.repoLock(owner + "/" + repo)
	lk.Lock()
	defer lk.Unlock()

	if err := os.MkdirAll(filepath.Dir(mirrorDir), 0o700); err != nil {
		return fmt.Errorf("mkdir mirror parent: %w", err)
	}

	env := HardenedGitEnv(os.Environ(), remoteHost, token, allowFile)

	if _, err := os.Stat(filepath.Join(mirrorDir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := m.runGit(ctx, "", env, "init", "--bare", mirrorDir); err != nil {
			return fmt.Errorf("git init --bare %s/%s: %w", owner, repo, err)
		}
	}

	err = m.runGit(ctx, mirrorDir, env,
		"fetch", "--prune", "--force", "--no-tags",
		remoteURL,
		"+refs/heads/*:refs/heads/*",
		"+refs/tags/*:refs/tags/*",
	)
	if err != nil {
		if isRepoNotFoundOrUnauthorized(err.Error()) {
			return fmt.Errorf("git fetch %s/%s: %w: %w", owner, repo, ErrRepoNotFoundOrUnauthorized, err)
		}
		return fmt.Errorf("git fetch %s/%s: %w", owner, repo, err)
	}

	// Ensure no hook scripts exist inside the bare mirror.
	_ = os.RemoveAll(filepath.Join(mirrorDir, "hooks"))
	m.ensureValidHead(ctx, mirrorDir, env)
	return nil
}

func isRepoNotFoundOrUnauthorized(msg string) bool {
	return strings.Contains(msg, "Repository not found") ||
		strings.Contains(msg, "Authentication failed") ||
		strings.Contains(msg, "could not read Username")
}

func (m *Mirror) ensureValidHead(ctx context.Context, mirrorDir string, env []string) {
	if err := m.runGit(ctx, mirrorDir, env, "rev-parse", "--verify", "HEAD"); err == nil {
		return
	}
	for _, candidate := range []string{"refs/heads/main", "refs/heads/master"} {
		if err := m.runGit(ctx, mirrorDir, env, "show-ref", "--verify", "--quiet", candidate); err == nil {
			_ = m.runGit(ctx, mirrorDir, env, "symbolic-ref", "HEAD", candidate)
			return
		}
	}
	cmd := exec.CommandContext(ctx, m.gitBin(), "for-each-ref", "--count=1", "--format=%(refname)", "refs/heads/")
	cmd.Dir = mirrorDir
	cmd.Env = env
	if out, err := cmd.Output(); err == nil {
		if ref := strings.TrimSpace(string(out)); ref != "" {
			_ = m.runGit(ctx, mirrorDir, env, "symbolic-ref", "HEAD", ref)
		}
	}
}

func (m *Mirror) runGit(ctx context.Context, dir string, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, m.gitBin(), args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ExportSeed copies bare mirror objects one-way under RLock into <podScratchDir>/git-seed.
// Credentials, hooks, and lock files are never copied. Data never flows back from the pod.
func (m *Mirror) ExportSeed(ctx context.Context, owner, repo, podScratchDir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	mirrorDir, err := m.MirrorPath(owner, repo)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(podScratchDir) == "" {
		return "", errors.New("podScratchDir must not be empty")
	}

	lk := m.repoLock(owner + "/" + repo)
	lk.RLock()
	defer lk.RUnlock()

	if _, err := os.Stat(filepath.Join(mirrorDir, "HEAD")); err != nil {
		return "", fmt.Errorf("mirror not initialized for %s/%s: %w", owner, repo, err)
	}

	seedDir := filepath.Join(podScratchDir, "git-seed")
	if err := os.RemoveAll(seedDir); err != nil {
		return "", fmt.Errorf("clear existing git-seed: %w", err)
	}
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir git-seed: %w", err)
	}

	for _, rel := range []string{"HEAD", "packed-refs"} {
		src := filepath.Join(mirrorDir, rel)
		if _, err := os.Stat(src); err == nil {
			if err := copyFile(src, filepath.Join(seedDir, rel), 0o644); err != nil {
				return "", fmt.Errorf("copy %s: %w", rel, err)
			}
		}
	}

	for _, sub := range []string{"objects", "refs"} {
		srcSub := filepath.Join(mirrorDir, sub)
		if _, err := os.Stat(srcSub); err == nil {
			if err := copyTreeNoLocks(ctx, srcSub, filepath.Join(seedDir, sub)); err != nil {
				return "", fmt.Errorf("copy %s: %w", sub, err)
			}
		}
	}

	cleanConfig := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"
	if err := os.WriteFile(filepath.Join(seedDir, "config"), []byte(cleanConfig), 0o644); err != nil {
		return "", fmt.Errorf("write clean git-seed config: %w", err)
	}

	return seedDir, nil
}

// CleanupScratch removes podScratchDir only if it is proven to be a strict
// subdirectory inside scratchRoot (and not a symlink or scratchRoot itself).
func CleanupScratch(scratchRoot, podScratchDir string) error {
	if strings.TrimSpace(scratchRoot) == "" || strings.TrimSpace(podScratchDir) == "" {
		return fmt.Errorf("scratchRoot and podScratchDir must not be empty")
	}
	absRoot, err := filepath.Abs(strings.TrimSpace(scratchRoot))
	if err != nil {
		return fmt.Errorf("resolve scratchRoot: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	absTarget, err := filepath.Abs(strings.TrimSpace(podScratchDir))
	if err != nil {
		return fmt.Errorf("resolve podScratchDir: %w", err)
	}
	if info, err := os.Lstat(absTarget); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to remove symlink scratch path %q", podScratchDir)
	}
	if resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(absTarget)); err == nil {
		absTarget = filepath.Join(resolvedParent, filepath.Base(absTarget))
	}

	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return fmt.Errorf("compare scratch paths: %w", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("refusing to remove path %q outside scratch root %q", podScratchDir, scratchRoot)
	}
	return os.RemoveAll(absTarget)
}

func copyTreeNoLocks(ctx context.Context, srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		name := d.Name()
		if strings.HasSuffix(name, ".lock") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		return copyFile(path, target, 0o644)
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
