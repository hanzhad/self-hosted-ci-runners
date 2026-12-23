package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/control"
	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	forgegithub "github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
	"github.com/hanzhad/self-hosted-ci-runners/internal/setup"
)

type cliTestController struct {
	mu       sync.Mutex
	snapshot daemon.StatusSnapshot
}

func (c *cliTestController) Snapshot() daemon.StatusSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshot.Clone()
}

func (c *cliTestController) Pause() (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot.Paused = true
	return time.Now().UTC(), nil
}

func (c *cliTestController) Resume() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot.Paused = false
	return nil
}

func newCLITestSnapshot(versionStr string) daemon.StatusSnapshot {
	return daemon.StatusSnapshot{
		Schema:      daemon.StatusSchemaVersion,
		TS:          time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC),
		Locked:      false,
		Paused:      false,
		Commit:      "testsha",
		Version:     versionStr,
		OwnerTokens: []auth.OwnerTokenMeta{},
		Slots: daemon.SlotsStatus{
			Little: daemon.SlotStatus{Count: 2, Used: 0, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 2700},
			Big:    daemon.SlotStatus{Count: 2, Used: 0, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700},
			Mega:   daemon.SlotStatus{Count: 0, Used: 0, CPUs: 4, MemoryMiB: 16384, MaxBusySeconds: 21600},
		},
		Pods:          []daemon.PodStatus{},
		Queue:         []daemon.QueueItemStatus{},
		RateLimit:     map[string]forge.RateLimitState{},
		MemoryFloorMB: 2048,
		LoadCeiling:   4.0,
		CacheBytes:    1024,
		CacheMaxBytes: 2048,
		Repos:         []daemon.RepoStatus{},
	}
}

func TestCLIVersionAndPhase1Boundaries(t *testing.T) {
	for _, arg := range []string{"--version", "version"} {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{arg}, strings.NewReader(""), &stdout, &stderr, defaultCLIDeps())
		if code != 0 {
			t.Fatalf("%s exit code=%d stderr=%s", arg, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "ci-runners ") {
			t.Fatalf("%s unexpected stdout: %q", arg, stdout.String())
		}
	}

	var usageOut, usageErr bytes.Buffer
	if code := runCLI([]string{}, strings.NewReader(""), &usageOut, &usageErr, defaultCLIDeps()); code != 2 {
		t.Fatalf("empty args exit code = %d, want 2", code)
	}
	if !strings.Contains(usageErr.String(), "ci-runners") || strings.Contains(usageErr.String(), "ci-"+"gate") {
		t.Fatalf("unexpected usage output: %q", usageErr.String())
	}

	for _, unsupported := range []string{"unknown-cmd"} {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{unsupported}, strings.NewReader(""), &stdout, &stderr, defaultCLIDeps())
		if code != 2 {
			t.Fatalf("expected exit 2 for %q, got %d", unsupported, code)
		}
	}

	// Verify mcp subcommand handles JSON-RPC initialize, tools/list, and ci_doctor error cause over stdio.
	mcpInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ci_doctor","arguments":{}}}`,
	}, "\n") + "\n"
	missingDeps := defaultCLIDeps()
	missingDeps.defaultSocketPath = filepath.Join(t.TempDir(), "missing.sock")
	missingDeps.defaultTokenFile = filepath.Join(t.TempDir(), "missing.token")
	var mcpOut, mcpErr bytes.Buffer
	mcpCode := runCLI([]string{"mcp"}, strings.NewReader(mcpInput), &mcpOut, &mcpErr, missingDeps)
	if mcpCode != 0 || !strings.Contains(mcpOut.String(), `"serverInfo"`) {
		t.Fatalf("mcp initialize failed: code=%d out=%q err=%q", mcpCode, mcpOut.String(), mcpErr.String())
	}
	if !strings.Contains(mcpOut.String(), "Control API health") {
		t.Fatalf("tools/list ci_doctor description must accurately describe Control API health check: %s", mcpOut.String())
	}
	if !strings.Contains(mcpOut.String(), `\"ok\":false`) || !strings.Contains(mcpOut.String(), `\"error\":`) {
		t.Fatalf("ci_doctor must report ok:false with error cause when Control API is unavailable: %s", mcpOut.String())
	}
}

func TestCLITransportPrecedenceAndCommands(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "api.token")
	tok, err := auth.LoadOrCreateAPIToken(tokenFile)
	if err != nil {
		t.Fatalf("LoadOrCreateAPIToken: %v", err)
	}

	// Start two independent control servers to verify precedence cleanly:
	// - sockCtrl serves Unix socket ("sock-ver")
	// - tcpCtrl serves TCP ("tcp-ver")
	sockCtrl := &cliTestController{snapshot: newCLITestSnapshot("sock-ver")}
	sockPath := filepath.Join(dir, "default.sock")
	sockSrv, err := control.NewServer(sockCtrl, control.Options{
		SocketPath: sockPath,
	})
	if err != nil {
		t.Fatalf("NewServer(unix): %v", err)
	}
	if err := sockSrv.Start(); err != nil {
		t.Fatalf("sockSrv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sockSrv.Shutdown(ctx)
	})

	tcpCtrl := &cliTestController{snapshot: newCLITestSnapshot("tcp-ver")}
	tcpSrv, err := control.NewServer(tcpCtrl, control.Options{
		TCPAddr:  "127.0.0.1:0",
		APIToken: tok,
	})
	if err != nil {
		t.Fatalf("NewServer(tcp): %v", err)
	}
	if err := tcpSrv.Start(); err != nil {
		t.Fatalf("tcpSrv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = tcpSrv.Shutdown(ctx)
	})

	explicitSockPath := filepath.Join(dir, "explicit.sock")
	expCtrl := &cliTestController{snapshot: newCLITestSnapshot("explicit-sock-ver")}
	expSrv, err := control.NewServer(expCtrl, control.Options{
		SocketPath: explicitSockPath,
	})
	if err != nil {
		t.Fatalf("NewServer(explicit unix): %v", err)
	}
	if err := expSrv.Start(); err != nil {
		t.Fatalf("expSrv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = expSrv.Shutdown(ctx)
	})

	depsWithAccessibleDefault := cliDeps{
		defaultSocketPath: sockPath,
		defaultTCPAddr:    tcpSrv.TCPAddr(),
		defaultTokenFile:  tokenFile,
		httpTimeout:       5 * time.Second,
	}

	// 1. Explicit --socket overrides --addr and default socket.
	var stdout, stderr bytes.Buffer
	code := runCLI(
		[]string{"status", "--json", "--socket", explicitSockPath, "--addr", tcpSrv.TCPAddr()},
		strings.NewReader(""),
		&stdout,
		&stderr,
		depsWithAccessibleDefault,
	)
	if code != 0 {
		t.Fatalf("status --socket failed: %s", stderr.String())
	}
	var snap daemon.StatusSnapshot
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "explicit-sock-ver" {
		t.Fatalf("expected --socket precedence (explicit-sock-ver), got %q", snap.Version)
	}

	// 2. Explicit --addr overrides accessible default socket and uses LoadAPIToken.
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"status", "--json", "--addr", tcpSrv.TCPAddr(), "--token-file", tokenFile},
		strings.NewReader(""),
		&stdout,
		&stderr,
		depsWithAccessibleDefault,
	)
	if code != 0 {
		t.Fatalf("status --addr failed: %s", stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "tcp-ver" {
		t.Fatalf("expected --addr precedence (tcp-ver), got %q", snap.Version)
	}

	// 3. No --socket / --addr prefers accessible default socket over default TCP.
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"status", "--json"}, strings.NewReader(""), &stdout, &stderr, depsWithAccessibleDefault)
	if code != 0 {
		t.Fatalf("status default socket failed: %s", stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "sock-ver" {
		t.Fatalf("expected default socket precedence (sock-ver), got %q", snap.Version)
	}

	// 4. Missing default socket falls back to default TCP using LoadAPIToken.
	depsMissingSocket := cliDeps{
		defaultSocketPath: filepath.Join(dir, "missing.sock"),
		defaultTCPAddr:    tcpSrv.TCPAddr(),
		defaultTokenFile:  tokenFile,
		httpTimeout:       5 * time.Second,
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"status", "--json"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket)
	if code != 0 {
		t.Fatalf("status TCP fallback failed: %s", stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "tcp-ver" {
		t.Fatalf("expected TCP fallback (tcp-ver), got %q", snap.Version)
	}

	// Human-readable status, pause, and resume commands.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"pause"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket); code != 0 {
		t.Fatalf("pause failed: %s", stderr.String())
	}
	if !tcpCtrl.Snapshot().Paused {
		t.Fatalf("expected tcpCtrl paused=true")
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"resume"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket); code != 0 {
		t.Fatalf("resume failed: %s", stderr.String())
	}
	if tcpCtrl.Snapshot().Paused {
		t.Fatalf("expected tcpCtrl paused=false")
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"status"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket); code != 0 {
		t.Fatalf("human status failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "ci-runners tcp-ver (testsha)") {
		t.Fatalf("unexpected human status output: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "cache_bytes=1024 cache_max_bytes=2048") {
		t.Fatalf("expected cache_bytes and cache_max_bytes in human status output: %q", stdout.String())
	}
}

func TestSockProxyHalfCloseAndControlRelay(t *testing.T) {
	dir := t.TempDir()
	halfCloseSock := filepath.Join(dir, "halfclose.sock")

	ln, err := net.Listen("unix", halfCloseSock)
	if err != nil {
		t.Fatalf("Listen unix: %v", err)
	}
	defer ln.Close()

	// Server specifically waits for client CloseWrite() EOF via io.ReadAll before replying.
	serverDone := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			serverDone <- acceptErr
			return
		}
		defer conn.Close()

		reqBytes, readErr := io.ReadAll(conn)
		if readErr != nil {
			serverDone <- readErr
			return
		}
		_, writeErr := conn.Write([]byte("ECHO:" + string(reqBytes)))
		serverDone <- writeErr
	}()

	var stdout, stderr bytes.Buffer
	t.Setenv("CI_"+"GATE_SOCKET", filepath.Join(dir, "ignored-legacy.sock"))
	t.Setenv("CI_RUNNERS_SOCKET", halfCloseSock)
	code := runCLI(
		[]string{"_sock-proxy"},
		strings.NewReader("hello-half-close"),
		&stdout,
		&stderr,
		defaultCLIDeps(),
	)
	if code != 0 {
		t.Fatalf("_sock-proxy failed: code=%d stderr=%s", code, stderr.String())
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("half-close server error: %v", err)
	}
	if stdout.String() != "ECHO:hello-half-close" {
		t.Fatalf("unexpected _sock-proxy output: %q", stdout.String())
	}

	// Also relay an actual Control API HTTP request through _sock-proxy.
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("proxy-ver")}
	apiSock := filepath.Join(dir, "api.sock")
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: apiSock})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	stdout.Reset()
	stderr.Reset()
	rawHTTP := "GET /healthz HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"
	code = runCLI([]string{"_sock-proxy", "--socket", apiSock}, strings.NewReader(rawHTTP), &stdout, &stderr, defaultCLIDeps())
	if code != 0 {
		t.Fatalf("_sock-proxy HTTP relay failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "HTTP/1.1 200 OK") || !strings.Contains(stdout.String(), `{"ok":true}`) {
		t.Fatalf("unexpected HTTP response via _sock-proxy:\n%s", stdout.String())
	}
}

func TestCLIUnlockStdinAndArgRejection(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-synthetic-token-value" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-02-01 00:00:00 UTC")
		_, _ = io.WriteString(w, `{"login":"AcmeOrg"}`)
	}))
	defer gh.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	deps := cliDeps{
		defaultPATDir:    patDir,
		defaultGitHubURL: gh.URL,
		tmpfsChecker:     func(string) error { return nil },
	}

	// Reject positional args (must never pass token on CLI).
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"unlock", "positional-secret"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code == 0 {
		t.Fatalf("expected non-zero exit when positional arg is passed to unlock")
	}

	// Unlock via --stdin stores lowercased owner token without exposing secret on stdout.
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"unlock", "--stdin", "--timeout", "10s", "--pat-dir", patDir, "--github-url", gh.URL},
		strings.NewReader("test-synthetic-token-value\n"),
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("unlock --stdin failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "test-synthetic-token-value") {
		t.Fatalf("unlock stdout leaked token")
	}

	store := auth.NewPATStore(patDir, auth.WithTmpfsChecker(deps.tmpfsChecker))
	got, err := store.GetToken("acmeorg")
	if err != nil {
		t.Fatalf("GetToken: %v", err)
	}
	if got != "test-synthetic-token-value" {
		t.Fatalf("stored token mismatch")
	}
}

type fakeCharDeviceInfo struct{}

func (fakeCharDeviceInfo) Name() string       { return "tty" }
func (fakeCharDeviceInfo) Size() int64        { return 0 }
func (fakeCharDeviceInfo) Mode() os.FileMode  { return os.ModeCharDevice }
func (fakeCharDeviceInfo) ModTime() time.Time { return time.Time{} }
func (fakeCharDeviceInfo) IsDir() bool        { return false }
func (fakeCharDeviceInfo) Sys() any           { return nil }

type fakeTTYReader struct {
	io.Reader
}

func (fakeTTYReader) Stat() (os.FileInfo, error) {
	return fakeCharDeviceInfo{}, nil
}

func TestCLIUnlockInteractivePromptBehavior(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"login":"PromptOrg"}`)
	}))
	defer gh.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	deps := cliDeps{
		defaultPATDir:    patDir,
		defaultGitHubURL: gh.URL,
		tmpfsChecker:     func(string) error { return nil },
	}

	const wantPrompt = "Paste GitHub PAT, press Enter, then Ctrl+D: "

	// 1. Interactive character device without --stdin prints prompt to stderr.
	var stdout, stderr bytes.Buffer
	code := runCLI(
		[]string{"unlock", "--pat-dir", patDir, "--github-url", gh.URL},
		fakeTTYReader{Reader: strings.NewReader("test-synthetic-token-value\n")},
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("interactive unlock failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), wantPrompt) {
		t.Fatalf("expected interactive prompt on stderr, got %q", stderr.String())
	}
	if strings.Contains(stdout.String(), wantPrompt) {
		t.Fatalf("prompt must not be written to stdout, got %q", stdout.String())
	}

	// 2. --stdin suppresses prompt even when stdin is a character device.
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"unlock", "--stdin", "--pat-dir", patDir, "--github-url", gh.URL},
		fakeTTYReader{Reader: strings.NewReader("test-synthetic-token-value\n")},
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("unlock --stdin failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), wantPrompt) {
		t.Fatalf("unexpected prompt on stderr with --stdin: %q", stderr.String())
	}

	// 3. Pipe stdin without --stdin suppresses prompt.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	if _, err := io.WriteString(pw, "test-synthetic-token-value\n"); err != nil {
		_ = pw.Close()
		t.Fatalf("write pipe: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"unlock", "--pat-dir", patDir, "--github-url", gh.URL},
		pr,
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("pipe unlock failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), wantPrompt) {
		t.Fatalf("unexpected prompt on stderr for pipe stdin: %q", stderr.String())
	}
}

func TestBinLauncherStderrOnlyAndOfflineUnlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell launcher test runs on Unix")
	}

	launcherPath := filepath.Join("..", "..", "bin", "ci-runners")
	info, err := os.Stat(launcherPath)
	if err != nil {
		t.Fatalf("stat %s: %v", launcherPath, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("expected %s to be executable", launcherPath)
	}

	rawLauncher, err := os.ReadFile(launcherPath)
	if err != nil {
		t.Fatalf("read launcher: %v", err)
	}
	for _, netTool := range []string{"curl", "wget", "nc ", "gh "} {
		if strings.Contains(string(rawLauncher), netTool) {
			t.Fatalf("bin/ci-runners must not invoke network tool %q", netTool)
		}
	}

	// 1. Missing binary writes strictly to stderr, keeping stdout empty.
	missingBin := filepath.Join(t.TempDir(), "missing-ci-runners")
	cmd := exec.Command(launcherPath, "--version")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"CI_RUNNERS_BIN=" + missingBin,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatalf("expected non-zero exit when target binary is missing")
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on launcher error, got %q", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatalf("expected diagnostic on stderr when target binary is missing")
	}

	// 2. Non-executable binary writes strictly to stderr, keeping stdout empty.
	nonExec := filepath.Join(t.TempDir(), "non-exec-ci-runners")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\necho ok\n"), 0o644); err != nil {
		t.Fatalf("write non-exec: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	cmd = exec.Command(launcherPath, "--version")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"CI_RUNNERS_BIN=" + nonExec,
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatalf("expected non-zero exit when target binary is non-executable")
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on non-exec error, got %q", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatalf("expected diagnostic on stderr on non-exec error")
	}

	// 3. XDG_DATA_HOME resolution and offline unlock forwarding without network calls.
	xdgData := t.TempDir()
	targetDir := filepath.Join(xdgData, "ci-runners", "bin")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir targetDir: %v", err)
	}
	stubBin := filepath.Join(targetDir, "ci-runners")
	recordFile := filepath.Join(t.TempDir(), "recorded")
	stubScript := "#!/usr/bin/env sh\nprintf 'ARGS:%s\\n' \"$*\" > \"" + recordFile + "\"\ncat >> \"" + recordFile + "\"\necho 'unlocked'\n"
	if err := os.WriteFile(stubBin, []byte(stubScript), 0o755); err != nil {
		t.Fatalf("write stub binary: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	cmd = exec.Command(launcherPath, "unlock", "--stdin")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"XDG_DATA_HOME=" + xdgData,
		"CI_" + "GATE_BIN=" + missingBin,
	}
	cmd.Stdin = strings.NewReader("offline-stub-token\n")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("launcher unlock failed: %v stderr=%s", err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on valid launcher exec, got %q", stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "unlocked" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	recorded, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatalf("read recorded: %v", err)
	}
	if !strings.Contains(string(recorded), "ARGS:unlock --stdin") || !strings.Contains(string(recorded), "offline-stub-token") {
		t.Fatalf("unexpected forwarded args/stdin: %q", string(recorded))
	}

	// Ensure config package import compiles and default paths resolve cleanly.
	_ = config.ResolvePaths()
}

func TestCLIUnlockWaitEndToEndForwardsGitHubURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("detached Setsid unlock --wait worker runs on Unix")
	}

	shmBase, err := os.MkdirTemp("/dev/shm", "ci-runners-unlock-e2e-*")
	if err != nil {
		t.Skipf("/dev/shm unavailable for tmpfs E2E unlock test: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(shmBase)
	})

	probeDir := filepath.Join(shmBase, "probe-pat.d")
	probeStore := auth.NewPATStore(probeDir)
	if err := probeStore.Set("probe", "synthetic-probe-0001", "unknown"); err != nil {
		if errors.Is(err, auth.ErrNotTmpfs) {
			t.Skipf("/dev/shm is not backed by tmpfs in this environment: %v", err)
		}
		t.Fatalf("unexpected tmpfs probe failure: %v", err)
	}
	_ = os.RemoveAll(probeDir)

	const secret = "synthetic-e2e-wait-secret"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-07-04 00:00:00 UTC")
		_, _ = io.WriteString(w, `{"login":"E2E-Org"}`)
	}))
	defer srv.Close()

	binPath := filepath.Join(t.TempDir(), "ci-runners")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/ci-runners failed: %v\n%s", err, out)
	}

	patDir := filepath.Join(shmBase, "pat.d")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		ctx,
		binPath,
		"unlock",
		"--stdin",
		"--wait",
		"--timeout", "5s",
		"--pat-dir", patDir,
		"--github-url", srv.URL,
	)
	cmd.Stdin = strings.NewReader(secret + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ci-runners unlock --wait failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}

	if hits.Load() < 1 {
		t.Fatalf("expected >= 1 hit on local mock --github-url server, got %d", hits.Load())
	}
	if strings.TrimSpace(stdout.String()) != "unlocked" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
		t.Fatal("unlock output leaked secret")
	}

	store := auth.NewPATStore(patDir)
	gotToken, err := store.GetToken("e2e-org")
	if err != nil {
		t.Fatalf("GetToken(e2e-org) failed: %v", err)
	}
	if gotToken != secret {
		t.Fatalf("stored token = %q, want %q", gotToken, secret)
	}

	expiryBytes, err := os.ReadFile(filepath.Join(patDir, "e2e-org.expiry"))
	if err != nil {
		t.Fatalf("read e2e-org.expiry failed: %v", err)
	}
	if strings.TrimSpace(string(expiryBytes)) != "2027-07-04" {
		t.Fatalf("expiry = %q, want 2027-07-04", strings.TrimSpace(string(expiryBytes)))
	}
}

func TestCLISetupAndDoctorCommands(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "api.sock")
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("doctor-ver")}
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: sockPath})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	readyReport := setup.BuildReport([]setup.CheckResult{
		{Name: "kvm", Status: setup.StatusPass, Detail: "/dev/kvm ready"},
	})
	failingReport := setup.BuildReport([]setup.CheckResult{
		{Name: "kvm", Status: setup.StatusFail, Detail: "/dev/kvm missing", Remediation: "enable nestedVirtualization"},
	})

	// 1. ci-runners setup --json (ready -> exit 0)
	deps := defaultCLIDeps()
	deps.defaultSocketPath = sockPath
	deps.setupChecker = func(context.Context) setup.Report { return readyReport }

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"setup", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("setup --json ready failed: code=%d stderr=%s", code, stderr.String())
	}
	var got setup.Report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode setup --json: %v (raw=%q)", err, stdout.String())
	}
	if !got.OK || len(got.Checks) != 1 {
		t.Fatalf("unexpected setup report: %+v", got)
	}

	// 2. ci-runners setup (failing -> exit 1, prints remediation)
	depsFail := deps
	depsFail.setupChecker = func(context.Context) setup.Report { return failingReport }
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup"}, strings.NewReader(""), &stdout, &stderr, depsFail)
	if code != 1 {
		t.Fatalf("expected setup failing exit 1, got %d", code)
	}
	if !strings.Contains(stdout.String(), "remediation: enable nestedVirtualization") {
		t.Fatalf("expected remediation in setup stdout, got %q", stdout.String())
	}

	// 3. ci-runners doctor --json with healthy Control API /health and valid --config -> exit 0
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "host_tag: test-host\nrepos:\n  - acme/demo\ncontrol_socket: " + sockPath + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--json", "--config", cfgPath}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("doctor --json healthy failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	got = setup.Report{}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode doctor --json: %v", err)
	}
	if !got.OK {
		t.Fatalf("expected doctor OK=true, got %+v", got)
	}
	hasConfig, hasControlAPI := false, false
	for _, c := range got.Checks {
		if c.Name == "config" && c.Status == setup.StatusPass {
			hasConfig = true
		}
		if c.Name == "control_api" && c.Status == setup.StatusPass {
			hasControlAPI = true
		}
	}
	if !hasConfig || !hasControlAPI {
		t.Fatalf("expected config and control_api pass checks, got %+v", got.Checks)
	}

	// 4. ci-runners doctor --json with unreachable Control API -> exit 1
	depsUnreachable := deps
	depsUnreachable.defaultSocketPath = filepath.Join(dir, "missing.sock")
	depsUnreachable.defaultTokenFile = filepath.Join(dir, "missing.token")
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--json"}, strings.NewReader(""), &stdout, &stderr, depsUnreachable)
	if code != 1 {
		t.Fatalf("expected doctor exit 1 when Control API is unreachable, got %d", code)
	}
	got = setup.Report{}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode doctor unreachable JSON: %v", err)
	}
	if got.OK {
		t.Fatalf("expected doctor OK=false when Control API is unreachable")
	}
}

func TestCLIDoctorForceHostFlag(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "api.sock")
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("doctor-force-host")}
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: sockPath})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	var gotOpts setup.Options
	deps := defaultCLIDeps()
	deps.defaultSocketPath = sockPath
	deps.setupCheckerWithOpts = func(_ context.Context, opts setup.Options) setup.Report {
		gotOpts = opts
		return setup.Report{
			OK:                true,
			Scope:             "host",
			HostChecksSkipped: false,
			Checks:            []setup.CheckResult{{Name: "host_check", Status: setup.StatusPass, Detail: "ok"}},
		}
	}

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"doctor", "--force-host", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("doctor --force-host --json failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !gotOpts.ForceHostChecks {
		t.Fatal("expected ForceHostChecks=true to be propagated to setup.Options")
	}

	// Container mode ready -> exit 0; failing control API -> exit 1.
	deps.setupCheckerWithOpts = func(_ context.Context, _ setup.Options) setup.Report {
		return setup.Report{
			OK:                true,
			Scope:             "container",
			Container:         &setup.ContainerInfo{InContainer: true, Runtime: "docker", Signal: "/.dockerenv"},
			HostChecksSkipped: true,
			Checks: []setup.CheckResult{
				{Name: "execution_context", Status: setup.StatusInfo, Detail: "container (docker)"},
				{Name: "host_checks", Status: setup.StatusSkip, Detail: "skipped in container mode"},
				{Name: "docker_socket", Status: setup.StatusPass, Detail: "/var/run/docker.sock is rw"},
			},
		}
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("doctor container mode ready failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var got setup.Report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode doctor container JSON: %v", err)
	}
	if got.Scope != "container" || !got.HostChecksSkipped || !got.OK {
		t.Fatalf("unexpected container-mode doctor report: %+v", got)
	}

	depsFail := deps
	depsFail.defaultSocketPath = filepath.Join(dir, "missing.sock")
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--json"}, strings.NewReader(""), &stdout, &stderr, depsFail)
	if code != 1 {
		t.Fatalf("expected doctor container mode exit 1 when Control API unreachable, got %d", code)
	}
}

func TestCLISetupFirewallFlags(t *testing.T) {
	// 1. --print-firewall prints both firewall script and systemd unit without root.
	deps := defaultCLIDeps()
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"setup", "--print-firewall"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("setup --print-firewall failed: code=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		setup.DefaultFirewallScriptPath,
		setup.DefaultFirewallUnitPath,
		"CI-RUNNERS-INPUT",
		"DOCKER-USER",
		"[Unit]",
		"ExecStart=/usr/local/sbin/ci-runners-firewall.sh",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("setup --print-firewall missing %q in output:\n%s", want, out)
		}
	}

	// 2. --install-firewall delegates to installer and reports success.
	called := false
	depsInstall := defaultCLIDeps()
	depsInstall.firewallInstaller = func(_ context.Context, _ setup.FirewallInstallOptions) error {
		called = true
		return nil
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--install-firewall"}, strings.NewReader(""), &stdout, &stderr, depsInstall)
	if code != 0 || !called {
		t.Fatalf("setup --install-firewall failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if !strings.Contains(stdout.String(), setup.DefaultFirewallUnitName) {
		t.Fatalf("expected unit name in stdout, got %q", stdout.String())
	}

	// 3. --install-firewall propagates non-root error as exit 1.
	depsNonRoot := defaultCLIDeps()
	depsNonRoot.firewallInstaller = func(ctx context.Context, _ setup.FirewallInstallOptions) error {
		return setup.InstallFirewall(ctx, setup.FirewallInstallOptions{
			GOOS:    "linux",
			GetEUID: func() int { return 1000 },
		})
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--install-firewall"}, strings.NewReader(""), &stdout, &stderr, depsNonRoot)
	if code != 1 {
		t.Fatalf("expected exit 1 on non-root --install-firewall, got %d", code)
	}
	if !strings.Contains(stderr.String(), "root") {
		t.Fatalf("expected root error in stderr, got %q", stderr.String())
	}

	// 4. Conflicting flags fail cleanly.
	for _, args := range [][]string{
		{"setup", "--print-firewall", "--install-firewall"},
		{"setup", "--json", "--print-firewall"},
		{"setup", "--json", "--install-firewall"},
	} {
		stdout.Reset()
		stderr.Reset()
		code = runCLI(args, strings.NewReader(""), &stdout, &stderr, depsInstall)
		if code != 1 {
			t.Fatalf("expected exit 1 for conflicting flags %v, got %d", args, code)
		}
	}
}

func TestCLIAndLauncherHaveNoExcludedTerms(t *testing.T) {
	excluded := []string{"bud" + "get", "daily_" + "jobs", "Bud" + "getConfig", "Bud" + "getState", "big_" + "cap"}
	paths := []string{
		"main.go",
		"main_test.go",
		"unlock_unix.go",
		"unlock_other.go",
		filepath.Join("..", "..", "bin", "ci-runners"),
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", p, err)
		}
		lower := strings.ToLower(string(data))
		for _, term := range excluded {
			if strings.Contains(lower, strings.ToLower(term)) {
				t.Fatalf("%s unexpectedly contains excluded term %q", p, term)
			}
		}
	}
}

func writeCLIWrapScript(t *testing.T, unwrapped string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "pin-vault-wrap")
	body := `#!/bin/sh
if [ "$1" != "unwrap" ]; then
  echo "unexpected subcommand: $1" >&2
  exit 2
fi
got=$(cat)
if [ "$got" != "wrapped-secret-payload" ]; then
  echo "unexpected wrapped stdin" >&2
  exit 3
fi
printf '%s\n' "` + unwrapped + `"
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatalf("WriteFile wrap script failed: %v", err)
	}
	return script
}

func TestCLIUnlockUnwrapFlagsAndWaitWorkerGuard(t *testing.T) {
	const unwrappedSecret = "synthetic-pat-cli-unwrap-0001"
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+unwrappedSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"login":"AcmeOrg"}`)
	}))
	defer gh.Close()

	wrapScript := writeCLIWrapScript(t, unwrappedSecret)

	// 1. --unwrap + --wrap-cmd unwraps stdin and stores token.
	patDir := filepath.Join(t.TempDir(), "pat.d")
	deps := cliDeps{
		defaultPATDir:    patDir,
		defaultGitHubURL: gh.URL,
		tmpfsChecker:     func(string) error { return nil },
	}
	var stdout, stderr bytes.Buffer
	code := runCLI(
		[]string{"unlock", "--stdin", "--unwrap", "--wrap-cmd", wrapScript, "--pat-dir", patDir, "--github-url", gh.URL},
		strings.NewReader("wrapped-secret-payload"),
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("unlock --unwrap --wrap-cmd failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "unlocked" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	store := auth.NewPATStore(patDir, auth.WithTmpfsChecker(deps.tmpfsChecker))
	got, err := store.GetToken("acmeorg")
	if err != nil {
		t.Fatalf("GetToken(acmeorg) failed: %v", err)
	}
	if got != unwrappedSecret {
		t.Fatalf("stored token = %q, want %q", got, unwrappedSecret)
	}

	// 2. --unwrap without --wrap-cmd uses PIN_VAULT_WRAP env var.
	patDirEnv := filepath.Join(t.TempDir(), "pat-env.d")
	t.Setenv("PIN_VAULT_WRAP", wrapScript)
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"unlock", "--stdin", "--unwrap", "--pat-dir", patDirEnv, "--github-url", gh.URL},
		strings.NewReader("wrapped-secret-payload"),
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("unlock --unwrap via PIN_VAULT_WRAP failed: code=%d stderr=%s", code, stderr.String())
	}

	// 3. --wait-worker rejects --unwrap and --wrap-cmd.
	for _, args := range [][]string{
		{"unlock", "--wait-worker", "--unwrap"},
		{"unlock", "--wait-worker", "--wrap-cmd", wrapScript},
	} {
		stdout.Reset()
		stderr.Reset()
		code = runCLI(args, strings.NewReader(""), &stdout, &stderr, deps)
		if code == 0 {
			t.Fatalf("expected non-zero exit for %v, got 0", args)
		}
		if !strings.Contains(stderr.String(), "wait-worker") {
			t.Fatalf("expected wait-worker error for %v, got %q", args, stderr.String())
		}
	}

	// 4. Bare --wait-worker fails cleanly without fd 3/4 (or unsupported on darwin/windows).
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"unlock", "--wait-worker"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code == 0 {
		t.Fatal("expected non-zero exit for bare --wait-worker")
	}
	if (runtime.GOOS == "darwin" || runtime.GOOS == "windows") && !strings.Contains(stderr.String(), "only supported on unix") {
		t.Fatalf("expected non-unix error on %s, got %q", runtime.GOOS, stderr.String())
	}
}

func TestCLISetupProfileAndConfigFlags(t *testing.T) {
	dir := t.TempDir()
	readyReport := setup.BuildReport([]setup.CheckResult{
		{Name: "runtime", Status: setup.StatusPass, Detail: "ready"},
	})

	var called bool
	var gotOpts setup.Options
	deps := defaultCLIDeps()
	deps.setupCheckerWithOpts = func(_ context.Context, opts setup.Options) setup.Report {
		called = true
		gotOpts = opts
		return readyReport
	}

	// 1. Invalid --profile fails before invoking setupCheckerWithOpts.
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"setup", "--profile", "podman", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 1 {
		t.Fatalf("expected exit 1 for invalid --profile, got %d", code)
	}
	if called {
		t.Fatal("setupCheckerWithOpts must not be called on invalid --profile")
	}

	// 2. --profile sysbox passes RuntimeSysbox to setupCheckerWithOpts.
	called = false
	gotOpts = setup.Options{}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--profile", "sysbox", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("setup --profile sysbox failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != config.RuntimeSysbox {
		t.Fatalf("setup opts.RuntimeProfile = %q, want %q", gotOpts.RuntimeProfile, config.RuntimeSysbox)
	}

	// 3. --config with explicit runtime_profile: kata-vz propagates kata-vz.
	cfgVZ := filepath.Join(dir, "config-vz.yaml")
	if err := os.WriteFile(cfgVZ, []byte("runtime_profile: kata-vz\nrepos:\n  - acme/demo\n"), 0o600); err != nil {
		t.Fatalf("write config-vz.yaml: %v", err)
	}
	called = false
	gotOpts = setup.Options{}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--config", cfgVZ, "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("setup --config kata-vz failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != config.RuntimeKataVZ {
		t.Fatalf("setup opts.RuntimeProfile = %q, want %q", gotOpts.RuntimeProfile, config.RuntimeKataVZ)
	}

	// 4. --profile overrides --config runtime_profile.
	called = false
	gotOpts = setup.Options{}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--config", cfgVZ, "--profile", "sysbox", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("setup --config + --profile override failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != config.RuntimeSysbox {
		t.Fatalf("setup override opts.RuntimeProfile = %q, want %q", gotOpts.RuntimeProfile, config.RuntimeSysbox)
	}

	// 5. --config omitting runtime_profile leaves opts.RuntimeProfile empty (darwin chip auto-selection).
	cfgOmit := filepath.Join(dir, "config-omit.yaml")
	if err := os.WriteFile(cfgOmit, []byte("host_tag: mac-mini\nrepos:\n  - acme/demo\n"), 0o600); err != nil {
		t.Fatalf("write config-omit.yaml: %v", err)
	}
	called = false
	gotOpts = setup.Options{RuntimeProfile: config.RuntimeKataDragonball}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--config", cfgOmit, "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("setup --config omit failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != "" {
		t.Fatalf("setup opts.RuntimeProfile = %q, want empty when omitted in YAML", gotOpts.RuntimeProfile)
	}

	// 6. Missing or invalid --config includes failing config check in setup.Report and exits 1.
	badYAML := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badYAML, []byte("unknown_key: true\n"), 0o600); err != nil {
		t.Fatalf("write bad.yaml: %v", err)
	}
	for _, badPath := range []string{filepath.Join(dir, "missing.yaml"), badYAML} {
		stdout.Reset()
		stderr.Reset()
		code = runCLI([]string{"setup", "--config", badPath, "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 1 {
			t.Fatalf("expected exit 1 for bad --config %s, got %d", badPath, code)
		}
		var rep setup.Report
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("decode setup --config failure JSON (%s): %v (raw=%q)", badPath, err, stdout.String())
		}
		if rep.OK {
			t.Fatalf("expected Report.OK=false for bad --config %s", badPath)
		}
		foundFailConfig := false
		for _, c := range rep.Checks {
			if c.Name == "config" && c.Status == setup.StatusFail {
				foundFailConfig = true
			}
		}
		if !foundFailConfig {
			t.Fatalf("expected failing config check for %s, got %+v", badPath, rep.Checks)
		}
	}
}

func TestCLIDoctorProfileAndConfigFlags(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "api.sock")
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("doctor-prof-ver")}
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: sockPath})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	readyReport := setup.BuildReport([]setup.CheckResult{
		{Name: "runtime", Status: setup.StatusPass, Detail: "ready"},
	})
	var called bool
	var gotOpts setup.Options
	deps := defaultCLIDeps()
	deps.defaultSocketPath = sockPath
	deps.setupCheckerWithOpts = func(_ context.Context, opts setup.Options) setup.Report {
		called = true
		gotOpts = opts
		return readyReport
	}

	// 1. Invalid --profile fails before invoking setupCheckerWithOpts.
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"doctor", "--profile", "invalid-prof", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 1 {
		t.Fatalf("expected exit 1 for invalid doctor --profile, got %d", code)
	}
	if called {
		t.Fatal("setupCheckerWithOpts must not be called on invalid doctor --profile")
	}

	// 2. doctor --profile sysbox passes RuntimeSysbox.
	called = false
	gotOpts = setup.Options{}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--profile", "sysbox", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("doctor --profile sysbox failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != config.RuntimeSysbox {
		t.Fatalf("doctor opts.RuntimeProfile = %q, want %q", gotOpts.RuntimeProfile, config.RuntimeSysbox)
	}

	// 3. doctor --config with runtime_profile: kata-vz uses kata-vz.
	cfgVZ := filepath.Join(dir, "doctor-vz.yaml")
	if err := os.WriteFile(cfgVZ, []byte("runtime_profile: kata-vz\ncontrol_socket: "+sockPath+"\nrepos:\n  - acme/demo\n"), 0o600); err != nil {
		t.Fatalf("write doctor-vz.yaml: %v", err)
	}
	called = false
	gotOpts = setup.Options{}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--config", cfgVZ, "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("doctor --config kata-vz failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != config.RuntimeKataVZ {
		t.Fatalf("doctor opts.RuntimeProfile = %q, want %q", gotOpts.RuntimeProfile, config.RuntimeKataVZ)
	}

	// 4. doctor --config + --profile sysbox overrides config profile.
	called = false
	gotOpts = setup.Options{}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--config", cfgVZ, "--profile", "sysbox", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("doctor --config + --profile override failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != config.RuntimeSysbox {
		t.Fatalf("doctor override opts.RuntimeProfile = %q, want %q", gotOpts.RuntimeProfile, config.RuntimeSysbox)
	}

	// 5. doctor --config omitting runtime_profile leaves opts.RuntimeProfile empty.
	cfgOmit := filepath.Join(dir, "doctor-omit.yaml")
	if err := os.WriteFile(cfgOmit, []byte("control_socket: "+sockPath+"\nrepos:\n  - acme/demo\n"), 0o600); err != nil {
		t.Fatalf("write doctor-omit.yaml: %v", err)
	}
	called = false
	gotOpts = setup.Options{RuntimeProfile: config.RuntimeKataDragonball}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--config", cfgOmit, "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 || !called {
		t.Fatalf("doctor --config omit failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if gotOpts.RuntimeProfile != "" {
		t.Fatalf("doctor opts.RuntimeProfile = %q, want empty when omitted in YAML", gotOpts.RuntimeProfile)
	}
}

func TestCLIDaemonRuntimeProfileWiring(t *testing.T) {
	cases := []struct {
		name        string
		profile     config.RuntimeProfile
		wantProfile config.RuntimeProfile
		wantOCI     string
	}{
		{
			name:        "empty-defaults-to-sysbox",
			profile:     "",
			wantProfile: config.RuntimeSysbox,
			wantOCI:     config.OCIRuntimeSysbox,
		},
		{
			name:        "kata-vz",
			profile:     config.RuntimeKataVZ,
			wantProfile: config.RuntimeKataVZ,
			wantOCI:     config.OCIRuntimeKataVZ,
		},
		{
			name:        "sysbox",
			profile:     config.RuntimeSysbox,
			wantProfile: config.RuntimeSysbox,
			wantOCI:     config.OCIRuntimeSysbox,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.RuntimeProfile = tc.profile
			cfg.Paths.StateDir = t.TempDir()
			cfg.Paths.PauseFile = filepath.Join(cfg.Paths.StateDir, "paused")
			cfg.Paths.PATDir = filepath.Join(cfg.Paths.StateDir, "pat.d")

			dockerClient := newDaemonDockerClient(cfg, "ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest")
			if dockerClient.RuntimeProfile != tc.wantProfile {
				t.Fatalf("dockerClient.RuntimeProfile = %q, want %q", dockerClient.RuntimeProfile, tc.wantProfile)
			}
			if dockerClient.Runtime != tc.wantOCI {
				t.Fatalf("dockerClient.Runtime = %q, want %q", dockerClient.Runtime, tc.wantOCI)
			}
			if dockerClient.Image != "ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest" {
				t.Fatalf("dockerClient.Image = %q, want ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest", dockerClient.Image)
			}
			args, err := dockerClient.BuildRunArgs(daemon.RunPodSpec{
				Name:      "pod-1",
				Repo:      "acme/demo",
				JITConfig: "jit-test",
				JobID:     1,
				RunnerID:  "r-1",
				SlotClass: config.SlotLittle,
				JobClass:  config.SlotLittle,
				CPUs:      2,
				MemoryMiB: 2048,
				Network:   "net-1",
				IPv4:      "10.200.0.2",
			})
			if err != nil {
				t.Fatalf("BuildRunArgs: %v", err)
			}
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, "--runtime "+tc.wantOCI) {
				t.Fatalf("BuildRunArgs missing --runtime %s: %v", tc.wantOCI, args)
			}
			if !strings.Contains(joined, "CI_RUNTIME_PROFILE="+string(tc.wantProfile)) {
				t.Fatalf("BuildRunArgs missing CI_RUNTIME_PROFILE=%s: %v", tc.wantProfile, args)
			}

			patStore := auth.NewPATStore(cfg.Paths.PATDir, auth.WithTmpfsChecker(func(string) error { return nil }))
			forgeClient := forgegithub.NewGitHubAdapter(patStore)
			opts := newDaemonOptions(cfg, "ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest", nil, nil, nil)
			opts = append(opts, daemon.WithConfigReload(filepath.Join(cfg.Paths.StateDir, "missing-config.yaml")))
			d, err := daemon.NewDaemon(cfg, forgeClient, dockerClient, patStore, opts...)
			if err != nil {
				t.Fatalf("NewDaemon failed: %v", err)
			}
			if d == nil {
				t.Fatal("NewDaemon returned nil daemon")
			}
		})
	}
}

func TestCLISetupAndDoctorConfigPropagation(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "api.sock")
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("egress-cfg-ver")}
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: sockPath})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	readyReport := setup.BuildReport([]setup.CheckResult{
		{Name: "runtime", Status: setup.StatusPass, Detail: "ready"},
	})

	cases := []struct {
		name           string
		yaml           string
		wantDirectMode bool
	}{
		{
			name:           "global_direct",
			yaml:           "egress_mode: direct\nrepos:\n  - acme/demo\n",
			wantDirectMode: true,
		},
		{
			name:           "per_repo_direct",
			yaml:           "egress_mode: allowlist\nrepo_egress_modes:\n  acme/demo: direct\nrepos:\n  - acme/demo\n",
			wantDirectMode: true,
		},
		{
			name:           "allowlist_only",
			yaml:           "egress_mode: allowlist\nrepos:\n  - acme/demo\n",
			wantDirectMode: false,
		},
	}

	for _, cmd := range []string{"setup", "doctor"} {
		for _, tc := range cases {
			t.Run(cmd+"_"+tc.name, func(t *testing.T) {
				cfgPath := filepath.Join(dir, cmd+"-"+tc.name+".yaml")
				yamlContent := tc.yaml
				if cmd == "doctor" {
					yamlContent = "control_socket: " + sockPath + "\n" + yamlContent
				}
				if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o600); err != nil {
					t.Fatalf("write %s: %v", cfgPath, err)
				}

				var called bool
				var gotOpts setup.Options
				deps := defaultCLIDeps()
				deps.defaultSocketPath = sockPath
				deps.setupCheckerWithOpts = func(_ context.Context, opts setup.Options) setup.Report {
					called = true
					gotOpts = opts
					return readyReport
				}

				var stdout, stderr bytes.Buffer
				code := runCLI([]string{cmd, "--config", cfgPath, "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
				if code != 0 || !called {
					t.Fatalf("%s --config failed: code=%d called=%t stderr=%s stdout=%s", cmd, code, called, stderr.String(), stdout.String())
				}
				if gotOpts.Config == nil {
					t.Fatalf("%s --config did not propagate opts.Config", cmd)
				}
				if got := gotOpts.Config.UsesDirectEgress(); got != tc.wantDirectMode {
					t.Fatalf("%s opts.Config.UsesDirectEgress() = %v, want %v", cmd, got, tc.wantDirectMode)
				}
			})
		}
	}
}

func TestCLICachePruneHelperCommand(t *testing.T) {
	deps := defaultCLIDeps()

	// 1. Missing --max-bytes (defaults to -1) or negative --max-bytes fails.
	for _, args := range [][]string{
		{"cache-prune-helper", "--dir", t.TempDir()},
		{"cache-prune-helper", "--dir", t.TempDir(), "--max-bytes", "-5"},
		{"cache-prune-helper", "--max-bytes", "100", "extra-pos-arg"},
	} {
		var stdout, stderr bytes.Buffer
		code := runCLI(args, strings.NewReader(""), &stdout, &stderr, deps)
		if code == 0 {
			t.Fatalf("expected non-zero exit for %v, got 0 (stdout=%q)", args, stdout.String())
		}
	}

	// 2. Valid --dir and --max-bytes prunes stale entries and outputs JSON stats.
	root := t.TempDir()
	old := time.Now().Add(-4 * time.Hour)
	staleA := filepath.Join(root, "xdg", "pip", "old-a.bin")
	staleB := filepath.Join(root, "xdg", "pip", "old-b.bin")
	if err := os.MkdirAll(filepath.Dir(staleA), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{staleA, staleB} {
		if err := os.WriteFile(p, make([]byte, 600), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer
	code := runCLI(
		[]string{"cache-prune-helper", "--dir", root, "--max-bytes", "1000"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("cache-prune-helper failed: code=%d stderr=%s", code, stderr.String())
	}

	var stats cachePruneHelperOutput
	if err := json.Unmarshal(stdout.Bytes(), &stats); err != nil {
		t.Fatalf("decode cache-prune-helper output JSON %q: %v", stdout.String(), err)
	}
	if stats.ReclaimedBytes != 600 || stats.RemainingBytes != 600 {
		t.Fatalf("cache-prune-helper stats = %+v, want {ReclaimedBytes:600 RemainingBytes:600}", stats)
	}
}

func TestCLISetupAndDoctorVMProfileFlags(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "api.sock")
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("vm-flag-ver")}
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: sockPath})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	readyReport := setup.BuildReport([]setup.CheckResult{{Name: "vm", Status: setup.StatusPass, Detail: "ready"}})
	var gotOpts setup.Options
	deps := defaultCLIDeps()
	deps.defaultSocketPath = sockPath
	deps.setupCheckerWithOpts = func(_ context.Context, opts setup.Options) setup.Report {
		gotOpts = opts
		return readyReport
	}

	for _, prof := range []config.RuntimeProfile{config.RuntimeTart, config.RuntimeQEMU, config.RuntimeHyperV} {
		for _, cmd := range []string{"setup", "doctor"} {
			gotOpts = setup.Options{}
			var stdout, stderr bytes.Buffer
			code := runCLI([]string{cmd, "--profile", string(prof), "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
			if code != 0 {
				t.Fatalf("%s --profile %s failed: code=%d stderr=%s", cmd, prof, code, stderr.String())
			}
			if gotOpts.RuntimeProfile != prof {
				t.Fatalf("%s --profile %s: got RuntimeProfile=%q", cmd, prof, gotOpts.RuntimeProfile)
			}
		}
	}

	if _, err := validateProfileFlag("invalid-prof"); err == nil || !strings.Contains(err.Error(), "tart") || !strings.Contains(err.Error(), "qemu") || !strings.Contains(err.Error(), "hyperv") {
		t.Fatalf("expected invalid --profile error listing tart/qemu/hyperv, got %v", err)
	}
}

func TestCLIVMDaemonClientAndOptionsWiring(t *testing.T) {
	for _, prof := range []config.RuntimeProfile{config.RuntimeTart, config.RuntimeQEMU, config.RuntimeHyperV} {
		t.Run(string(prof), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.RuntimeProfile = prof
			cfg.Paths.StateDir = t.TempDir()
			cfg.Paths.PauseFile = filepath.Join(cfg.Paths.StateDir, "paused")
			cfg.Paths.PATDir = filepath.Join(cfg.Paths.StateDir, "pat.d")

			// Fail closed when vm.base_image is empty.
			if _, _, err := buildVMDaemonClientAndOptions(cfg, "", nil); err == nil || !strings.Contains(err.Error(), "vm.base_image") {
				t.Fatalf("expected vm.base_image error for %s, got %v", prof, err)
			}

			cfg.VM.BaseImage = "ghcr.io/org/vm-base:latest"
			client, opts, err := buildVMDaemonClientAndOptions(cfg, "", nil)
			if err != nil {
				t.Fatalf("buildVMDaemonClientAndOptions(%s): %v", prof, err)
			}
			if _, ok := client.(*daemon.VMPodClient); !ok {
				t.Fatalf("expected *daemon.VMPodClient for %s, got %T", prof, client)
			}

			patStore := auth.NewPATStore(cfg.Paths.PATDir, auth.WithTmpfsChecker(func(string) error { return nil }))
			d, err := daemon.NewDaemon(cfg, forgegithub.NewGitHubAdapter(patStore), client, patStore, opts...)
			if err != nil {
				t.Fatalf("NewDaemon(%s): %v", prof, err)
			}
			if d == nil {
				t.Fatalf("NewDaemon(%s) returned nil", prof)
			}
		})
	}
}

func TestNewDaemonForgeClientResolvesGitHubProvider(t *testing.T) {
	reg, err := newForgeRegistry()
	if err != nil {
		t.Fatalf("newForgeRegistry(): %v", err)
	}
	p, err := reg.Get(forgegithub.ProviderName)
	if err != nil {
		t.Fatalf("Get(github): %v", err)
	}
	if p.Name() != forgegithub.ProviderName {
		t.Fatalf("provider Name() = %q, want %q", p.Name(), forgegithub.ProviderName)
	}
	patStore := auth.NewPATStore(t.TempDir(), auth.WithTmpfsChecker(func(string) error { return nil }))
	client, err := newDaemonForgeClient(patStore)
	if err != nil {
		t.Fatalf("newDaemonForgeClient(): %v", err)
	}
	if client == nil {
		t.Fatal("newDaemonForgeClient() returned nil client")
	}
}

func TestPrintHumanStatusPoolLine(t *testing.T) {
	t.Run("prints pool line when Pool is non-nil", func(t *testing.T) {
		snap := daemon.StatusSnapshot{
			Schema:  daemon.StatusSchemaVersion,
			Version: "v2.0.0",
			Commit:  "abc1234",
			Pool: &daemon.PoolStatus{
				MemoryUsedMiB:  6144,
				MemoryLimitMiB: 16384,
				CPUsUsed:       6,
				CPUsLimit:      8,
			},
		}
		var buf bytes.Buffer
		printHumanStatus(&buf, snap)
		out := buf.String()
		want := "pool: mem=6144/16384MiB cpu=6/8"
		if !strings.Contains(out, want) {
			t.Fatalf("printHumanStatus() output missing %q:\n%s", want, out)
		}
	})

	t.Run("omits pool line when Pool is nil", func(t *testing.T) {
		snap := daemon.StatusSnapshot{
			Schema:  daemon.StatusSchemaVersion,
			Version: "v2.0.0",
			Commit:  "abc1234",
			Pool:    nil,
		}
		var buf bytes.Buffer
		printHumanStatus(&buf, snap)
		out := buf.String()
		if strings.Contains(out, "pool:") {
			t.Fatalf("printHumanStatus() output unexpectedly contains \"pool:\":\n%s", out)
		}
	})
}
