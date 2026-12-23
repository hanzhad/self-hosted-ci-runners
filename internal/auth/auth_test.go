package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

func okTmpfs(_ string) error {
	return nil
}

func testHTTPValidator(baseURL string) forge.CredentialValidator {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return stubCredentialValidator{
		validateFn: func(ctx context.Context, token []byte) (string, string, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmed+"/user", nil)
			if err != nil {
				return "", "", err
			}
			req.Header.Set("Authorization", "Bearer "+string(token))
			req.Header.Set("User-Agent", "self-hosted-ci-runners")
			hc := &http.Client{
				Timeout: 5 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			resp, err := hc.Do(req)
			if err != nil {
				return "", "", err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				return "", "", fmt.Errorf("%w: HTTP 401", forge.ErrPermanentAuth)
			}
			if resp.StatusCode == http.StatusForbidden {
				if strings.TrimSpace(resp.Header.Get("Retry-After")) != "" || strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" {
					return "", "", fmt.Errorf("%w: HTTP 403", forge.ErrRateLimited)
				}
				return "", "", fmt.Errorf("%w: HTTP 403", forge.ErrPermanentAuth)
			}
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return "", "", fmt.Errorf("%w: redirect blocked (HTTP %d)", forge.ErrPermanentAuth, resp.StatusCode)
			}
			if resp.StatusCode != http.StatusOK {
				return "", "", fmt.Errorf("%w: HTTP %d", forge.ErrUnexpectedStatus, resp.StatusCode)
			}
			var payload struct {
				Login string `json:"login"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				return "", "", err
			}
			return payload.Login, resp.Header.Get("GitHub-Authentication-Token-Expiration"), nil
		},
	}
}

func TestPATStoreNormalizeOwnerValidation(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"octocat", "octocat"},
		{"Octo-Cat-1", "octo-cat-1"},
		{"a", "a"},
		{"123", "123"},
		{"a--b", "a--b"},
		{"Acme", "acme"},
	}
	for _, tc := range valid {
		got, err := NormalizeOwner(tc.in)
		if err != nil {
			t.Fatalf("NormalizeOwner(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeOwner(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		" ",
		".",
		"..",
		"-a",
		"a-",
		"a/b",
		"../a",
		"octo_cat",
		"octo.cat",
		"octo cat",
		"octo@example",
	}
	for _, in := range invalid {
		if _, err := NormalizeOwner(in); !errors.Is(err, ErrInvalidOwner) {
			t.Fatalf("NormalizeOwner(%q) err = %v, want ErrInvalidOwner", in, err)
		}
	}
}

func TestPATStoreSetGetListAndRedaction(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")
	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))

	const tokAlpha = "synthetic-pat-alpha-0001"
	const tokBeta = "synthetic-pat-beta-0002"

	if err := store.Set("Alpha-Org", tokAlpha, "2027-03-15"); err != nil {
		t.Fatalf("Set(Alpha-Org) failed: %v", err)
	}
	if err := store.Set("beta", tokBeta, "unknown"); err != nil {
		t.Fatalf("Set(beta) failed: %v", err)
	}

	gotAlpha, err := store.GetToken("alpha-org")
	if err != nil {
		t.Fatalf("GetToken(alpha-org) failed: %v", err)
	}
	if gotAlpha != tokAlpha {
		t.Fatalf("GetToken(alpha-org) = %q, want %q", gotAlpha, tokAlpha)
	}

	gotBeta, err := store.GetToken("BETA")
	if err != nil {
		t.Fatalf("GetToken(BETA) failed: %v", err)
	}
	if gotBeta != tokBeta {
		t.Fatalf("GetToken(BETA) = %q, want %q", gotBeta, tokBeta)
	}

	owners, err := store.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners failed: %v", err)
	}
	if len(owners) != 2 {
		t.Fatalf("ListOwners len = %d, want 2", len(owners))
	}

	if owners[0].Owner != "alpha-org" || owners[0].Expires == nil || *owners[0].Expires != "2027-03-15" {
		t.Fatalf("owners[0] = %+v, want alpha-org expiring 2027-03-15", owners[0])
	}
	if owners[1].Owner != "beta" || owners[1].Expires != nil {
		t.Fatalf("owners[1] = %+v, want beta with nil expires", owners[1])
	}

	encoded, err := json.Marshal(owners)
	if err != nil {
		t.Fatalf("json.Marshal(owners) failed: %v", err)
	}
	jsonStr := string(encoded)
	if strings.Contains(jsonStr, tokAlpha) || strings.Contains(jsonStr, tokBeta) {
		t.Fatalf("ListOwners JSON leaked raw PAT: %s", jsonStr)
	}
	if !strings.Contains(jsonStr, `"expires":null`) {
		t.Fatalf("expected JSON null for unknown expiry, got %s", jsonStr)
	}
}

func TestPATStoreTmpfsCheckedOnBothWriteAndRead(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")

	allow := true
	store := NewPATStore(patDir, WithTmpfsChecker(func(_ string) error {
		if !allow {
			return fmt.Errorf("%w: injected failure", ErrNotTmpfs)
		}
		return nil
	}))

	// Fail on write when tmpfs check fails.
	allow = false
	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "unknown"); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("Set without tmpfs err = %v, want ErrNotTmpfs", err)
	}

	// Succeed on write when tmpfs check passes.
	allow = true
	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "2027-01-01"); err != nil {
		t.Fatalf("Set with tmpfs failed: %v", err)
	}

	// Fail on GetToken and ListOwners when tmpfs check fails on read.
	allow = false
	if _, err := store.GetToken("alpha"); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("GetToken without tmpfs err = %v, want ErrNotTmpfs", err)
	}
	if _, err := store.ListOwners(); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("ListOwners without tmpfs err = %v, want ErrNotTmpfs", err)
	}
}

func TestPATStoreDefaultTmpfsRejectsDiskTempDirOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux tmpfs statfs check")
	}
	// /tmp inside a container may or may not be tmpfs; only assert if statfs != TmpfsMagic.
	base := t.TempDir()
	if err := defaultTmpfsChecker(base); err == nil {
		t.Skip("temp dir in this environment is itself mounted on tmpfs")
	}

	store := NewPATStore(filepath.Join(base, "pat.d"))
	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "unknown"); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("default Set on non-tmpfs err = %v, want ErrNotTmpfs", err)
	}
}

func TestPATStoreRedactsTokenOnError(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")
	const secret = "synthetic-pat-secret-7777"
	store := NewPATStore(patDir, WithTmpfsChecker(func(_ string) error {
		return fmt.Errorf("%w: denied", ErrNotTmpfs)
	}))

	err := store.Set("alpha", secret, "2027-01-01")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked raw PAT: %v", err)
	}
}

func TestAPITokenLoadCreateVerifyAndRedaction(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "state", "api.token")

	// LoadAPIToken fails when missing.
	if _, err := LoadAPIToken(tokenPath); err == nil {
		t.Fatal("LoadAPIToken on missing file succeeded, want error")
	}

	// LoadOrCreateAPIToken creates 0700 parent and 0600 64-hex token.
	created, err := LoadOrCreateAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadOrCreateAPIToken failed: %v", err)
	}
	if len(created.Value()) != 64 || !isValidHexToken(created.Value()) {
		t.Fatalf("created token invalid format: len=%d", len(created.Value()))
	}
	if created.String() != "[REDACTED]" {
		t.Fatalf("String() = %q, want [REDACTED]", created.String())
	}
	if fmt.Sprintf("%#v", created) == created.Value() || strings.Contains(fmt.Sprintf("%v", created), created.Value()) {
		t.Fatal("fmt formatting leaked APIToken secret")
	}

	if runtime.GOOS != "windows" {
		pInfo, err := os.Stat(filepath.Dir(tokenPath))
		if err != nil {
			t.Fatalf("stat parent failed: %v", err)
		}
		if pInfo.Mode().Perm() != 0o700 {
			t.Fatalf("parent mode = %04o, want 0700", pInfo.Mode().Perm())
		}
		fInfo, err := os.Stat(tokenPath)
		if err != nil {
			t.Fatalf("stat token file failed: %v", err)
		}
		if fInfo.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode = %04o, want 0600", fInfo.Mode().Perm())
		}
	}

	// Second LoadOrCreateAPIToken and LoadAPIToken return identical token.
	loaded, err := LoadAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadAPIToken failed: %v", err)
	}
	if loaded.Value() != created.Value() {
		t.Fatal("LoadAPIToken returned different value than LoadOrCreateAPIToken")
	}
	loadedAgain, err := LoadOrCreateAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("second LoadOrCreateAPIToken failed: %v", err)
	}
	if loadedAgain.Value() != created.Value() {
		t.Fatal("second LoadOrCreateAPIToken overwrote existing token")
	}

	// Constant-time Bearer verification.
	if !loaded.VerifyBearer("Bearer " + created.Value()) {
		t.Fatal("VerifyBearer rejected valid header")
	}
	if loaded.VerifyBearer("bearer " + created.Value()) {
		t.Fatal("VerifyBearer accepted lowercase scheme")
	}
	if loaded.VerifyBearer("Bearer " + strings.Repeat("0", 64)) {
		t.Fatal("VerifyBearer accepted wrong token")
	}
	if loaded.VerifyBearer(created.Value()) {
		t.Fatal("VerifyBearer accepted header without Bearer prefix")
	}
}

func TestLoadOrCreateAPITokenConcurrent(t *testing.T) {
	const workers = 32
	tokenPath := filepath.Join(t.TempDir(), "state", "api.token")

	start := make(chan struct{})
	type result struct {
		val string
		err error
	}
	results := make([]result, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			tok, err := LoadOrCreateAPIToken(tokenPath)
			results[idx] = result{val: tok.Value(), err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	diskBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) failed: %v", tokenPath, err)
	}
	loaded, err := LoadAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadAPIToken(%q) failed: %v", tokenPath, err)
	}
	if string(diskBytes) != loaded.Value() {
		t.Fatalf("on-disk bytes %q != LoadAPIToken().Value() %q", string(diskBytes), loaded.Value())
	}

	for i, res := range results {
		if res.err != nil {
			t.Fatalf("worker %d LoadOrCreateAPIToken error = %v", i, res.err)
		}
		if res.val != loaded.Value() {
			t.Fatalf("worker %d returned %q != persisted %q", i, res.val, loaded.Value())
		}
	}
}

func TestAPITokenRejectsBadContent(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content string
	}{
		{"too-short", "0123456789abcdef"},
		{"non-hex", strings.Repeat("z", 64)},
		{"extra-newline", strings.Repeat("a", 64) + "\n\n"},
	}

	for _, tc := range cases {
		p := filepath.Join(dir, tc.name+".token")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) failed: %v", tc.name, err)
		}
		if _, err := LoadAPIToken(p); !errors.Is(err, ErrInvalidAPIToken) {
			t.Fatalf("LoadAPIToken(%s) err = %v, want ErrInvalidAPIToken", tc.name, err)
		}
	}
}

func TestUnlockValidateAndStoreOwnerDiscoveryAndExpiry(t *testing.T) {
	const testToken = "synthetic-pat-unlock-0001"

	if DefaultPATDir != "/run/ci-runners/pat.d" {
		t.Fatalf("DefaultPATDir = %q, want /run/ci-runners/pat.d", DefaultPATDir)
	}

	var seenAuth string
	var seenUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		seenUA = r.Header.Get("User-Agent")
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-06-01 00:00:00 UTC")
		_, _ = io.WriteString(w, `{"login":"Octo-User"}`)
	}))
	defer srv.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	client := &UnlockClient{
		PATDir:        patDir,
		GitHubBaseURL: srv.URL,
		Validator:     testHTTPValidator(srv.URL),
		TmpfsChecker:  okTmpfs,
	}

	if err := client.ValidateAndStore(context.Background(), []byte(testToken), ""); err != nil {
		t.Fatalf("ValidateAndStore failed: %v", err)
	}
	if seenAuth != "Bearer "+testToken {
		t.Fatalf("Authorization header = %q, want Bearer <token>", seenAuth)
	}
	if seenUA != "self-hosted-ci-runners" {
		t.Fatalf("User-Agent header = %q, want self-hosted-ci-runners", seenUA)
	}

	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
	got, err := store.GetToken("octo-user")
	if err != nil {
		t.Fatalf("GetToken(octo-user) failed: %v", err)
	}
	if got != testToken {
		t.Fatalf("stored token = %q, want %q", got, testToken)
	}

	owners, err := store.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners failed: %v", err)
	}
	if len(owners) != 1 || owners[0].Owner != "octo-user" || owners[0].Expires == nil || *owners[0].Expires != "2027-06-01" {
		t.Fatalf("owners = %+v, want octo-user with expiry 2027-06-01", owners)
	}
}

func TestUnlockRejectsEmptyStdinAndRedirects(t *testing.T) {
	client := &UnlockClient{
		PATDir:       filepath.Join(t.TempDir(), "pat.d"),
		TmpfsChecker: okTmpfs,
	}

	if err := client.Unlock(context.Background(), UnlockOptions{
		Stdin: strings.NewReader("   \n\t "),
	}); err == nil {
		t.Fatal("Unlock with empty stdin succeeded, want error")
	}

	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect target should never be contacted, got Auth=%q", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/user", http.StatusFound)
	}))
	defer srv.Close()

	client.GitHubBaseURL = srv.URL
	client.Validator = testHTTPValidator(srv.URL)
	var logBuf bytes.Buffer
	client.LogWriter = &logBuf

	const secret = "synthetic-pat-redirect-0001"
	err := client.ValidateAndStore(context.Background(), []byte(secret), "octo")
	if err == nil {
		t.Fatal("ValidateAndStore on redirect succeeded, want error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(logBuf.String(), secret) {
		t.Fatal("redirect failure leaked token")
	}
}

func TestParseTokenExpirationFormats(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "unknown"},
		{"   ", "unknown"},
		{"not-a-date", "unknown"},
		{"2027-08-15 00:00:00 UTC", "2027-08-15"},
		{"2027-08-15T23:30:00-02:00", "2027-08-16"},
		{"2027-08-15", "2027-08-15"},
	}
	for _, tc := range cases {
		if got := parseTokenExpiration(tc.in); got != tc.want {
			t.Errorf("parseTokenExpiration(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func configureDummyPlatformUnlock(t *testing.T, client *UnlockClient) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		script := filepath.Join(t.TempDir(), "fake-limactl.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatalf("WriteFile fake limactl failed: %v", err)
		}
		client.LimaCommand = script
	case "windows":
		script := filepath.Join(t.TempDir(), "fake-wsl.cmd")
		if err := os.WriteFile(script, []byte("@echo off\r\nexit /b 0\r\n"), 0o700); err != nil {
			t.Fatalf("WriteFile fake wsl failed: %v", err)
		}
		client.WSLCommand = script
	}
}

func TestBuildLimaUnlockArgs(t *testing.T) {
	cases := []struct {
		name      string
		envInst   string
		legacyEnv string
		instance  string
		binary    string
		owner     string
		wait      bool
		timeout   time.Duration
		ghURL     string
		want      []string
	}{
		{
			name: "defaults-without-env",
			want: []string{"shell", "ci-runners", "--", "ci-runners", "unlock", "--stdin"},
		},
		{
			name:      "legacy-env-ignored",
			legacyEnv: "legacy-vm",
			want:      []string{"shell", "ci-runners", "--", "ci-runners", "unlock", "--stdin"},
		},
		{
			name:    "env-instance-and-flags",
			envInst: "ci-runners-sysbox",
			owner:   "octo-user",
			wait:    true,
			timeout: 300 * time.Second,
			want:    []string{"shell", "ci-runners-sysbox", "--", "ci-runners", "unlock", "--stdin", "--owner", "octo-user", "--wait", "--timeout", "5m0s"},
		},
		{
			name:     "explicit-instance-binary-and-url",
			envInst:  "ci-runners-sysbox",
			instance: "custom-vm",
			binary:   "/usr/local/bin/ci-runners",
			owner:    "octo",
			timeout:  45 * time.Second,
			ghURL:    " http://127.0.0.1:18080 ",
			want:     []string{"shell", "custom-vm", "--", "/usr/local/bin/ci-runners", "unlock", "--stdin", "--owner", "octo", "--timeout", "45s", "--github-url", "http://127.0.0.1:18080"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CI_"+"GATE_LIMA_INSTANCE", tc.legacyEnv)
			t.Setenv("CI_RUNNERS_LIMA_INSTANCE", tc.envInst)
			got := BuildLimaUnlockArgs(tc.instance, tc.binary, tc.owner, tc.wait, tc.timeout, tc.ghURL)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("BuildLimaUnlockArgs = %v, want %v", got, tc.want)
			}
			for _, arg := range got {
				if strings.Contains(arg, "synthetic-pat") {
					t.Fatalf("BuildLimaUnlockArgs leaked token in arg %q", arg)
				}
			}
		})
	}
}

func TestUnlockUnwrapFalseSkipsPinVaultWrap(t *testing.T) {
	const secret = "synthetic-pat-plain-0001"
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}
	t.Setenv("PIN_VAULT_WRAP", exe)

	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"login":"octo"}`)
	}))
	defer srv.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	client := &UnlockClient{
		PATDir:        patDir,
		GitHubBaseURL: srv.URL,
		Validator:     testHTTPValidator(srv.URL),
		TmpfsChecker:  okTmpfs,
		WrapRunner: func(context.Context, string, []string, []byte) ([]byte, error) {
			t.Fatal("WrapRunner must not be invoked when Unwrap is false")
			return nil, nil
		},
	}
	configureDummyPlatformUnlock(t, client)

	if err := client.Unlock(context.Background(), UnlockOptions{
		Owner:  "octo",
		Unwrap: false,
		Stdin:  strings.NewReader("  " + secret + "\n"),
	}); err != nil {
		t.Fatalf("Unlock(Unwrap=false) failed: %v", err)
	}

	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		if seenAuth != "Bearer "+secret {
			t.Fatalf("Authorization = %q, want Bearer <token>", seenAuth)
		}
		store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
		got, err := store.GetToken("octo")
		if err != nil {
			t.Fatalf("GetToken(octo) failed: %v", err)
		}
		if got != secret {
			t.Fatalf("stored token = %q, want %q", got, secret)
		}
	}
}

func TestUnlockUnwrapTruePassesRawBytesAndScrubs(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	rawPayload := []byte("  \n\x00\x01synthetic-wrapped-blob-0001\r\n\t  ")
	const unwrappedSecret = "synthetic-pat-unwrapped-0001"

	cases := []struct {
		name        string
		wrapCommand string
		envWrap     string
	}{
		{name: "explicit-wrap-command", wrapCommand: exe},
		{name: "env-pin-vault-wrap", envWrap: exe},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIN_VAULT_WRAP", tc.envWrap)

			var seenAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenAuth = r.Header.Get("Authorization")
				_, _ = io.WriteString(w, `{"login":"octo"}`)
			}))
			defer srv.Close()

			var gotExe string
			var gotArgs []string
			var gotStdinCopy []byte
			var rawInputRef []byte

			patDir := filepath.Join(t.TempDir(), "pat.d")
			client := &UnlockClient{
				PATDir:        patDir,
				GitHubBaseURL: srv.URL,
				Validator:     testHTTPValidator(srv.URL),
				TmpfsChecker:  okTmpfs,
				WrapCommand:   tc.wrapCommand,
				WrapRunner: func(_ context.Context, cmdExe string, args []string, stdin []byte) ([]byte, error) {
					gotExe = cmdExe
					gotArgs = append([]string(nil), args...)
					gotStdinCopy = append([]byte(nil), stdin...)
					rawInputRef = stdin
					return []byte("  " + unwrappedSecret + "\r\n"), nil
				},
			}
			configureDummyPlatformUnlock(t, client)

			if err := client.Unlock(context.Background(), UnlockOptions{
				Owner:  "octo",
				Unwrap: true,
				Stdin:  bytes.NewReader(rawPayload),
			}); err != nil {
				t.Fatalf("Unlock(Unwrap=true) failed: %v", err)
			}

			if gotExe != exe {
				t.Fatalf("WrapRunner exe = %q, want %q", gotExe, exe)
			}
			if !reflect.DeepEqual(gotArgs, []string{"unwrap"}) {
				t.Fatalf("WrapRunner args = %v, want [unwrap]", gotArgs)
			}
			if !bytes.Equal(gotStdinCopy, rawPayload) {
				t.Fatalf("WrapRunner stdin = %q, want exact untrimmed raw bytes %q", gotStdinCopy, rawPayload)
			}
			if len(rawInputRef) != len(rawPayload) || !bytes.Equal(rawInputRef, make([]byte, len(rawPayload))) {
				t.Fatal("raw wrapped input buffer was not scrubbed after WrapRunner execution")
			}

			if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
				if seenAuth != "Bearer "+unwrappedSecret {
					t.Fatalf("Authorization = %q, want Bearer <unwrapped>", seenAuth)
				}
				store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
				got, err := store.GetToken("octo")
				if err != nil {
					t.Fatalf("GetToken(octo) failed: %v", err)
				}
				if got != unwrappedSecret {
					t.Fatalf("stored token = %q, want %q", got, unwrappedSecret)
				}
			}
		})
	}
}

func TestUnlockUnwrapTrueWhitespaceOnlyAndBoundarySizes(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}
	const unwrappedSecret = "synthetic-pat-boundary-0002"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"login":"octo"}`)
	}))
	defer srv.Close()

	wsPayload := []byte("   \n\t ")
	var wsGot []byte
	client := &UnlockClient{
		PATDir:        filepath.Join(t.TempDir(), "pat.d"),
		GitHubBaseURL: srv.URL,
		Validator:     testHTTPValidator(srv.URL),
		TmpfsChecker:  okTmpfs,
		WrapCommand:   exe,
		WrapRunner: func(_ context.Context, _ string, _ []string, stdin []byte) ([]byte, error) {
			wsGot = append([]byte(nil), stdin...)
			return []byte(unwrappedSecret), nil
		},
	}
	configureDummyPlatformUnlock(t, client)
	if err := client.Unlock(context.Background(), UnlockOptions{
		Owner:  "octo",
		Unwrap: true,
		Stdin:  bytes.NewReader(wsPayload),
	}); err != nil {
		t.Fatalf("Unlock(Unwrap=true) with whitespace payload failed: %v", err)
	}
	if !bytes.Equal(wsGot, wsPayload) {
		t.Fatalf("whitespace wrapped stdin = %q, want %q", wsGot, wsPayload)
	}

	maxPayload := bytes.Repeat([]byte("w"), maxWrappedStdinBytes)
	var maxGotLen int
	client.WrapRunner = func(_ context.Context, _ string, _ []string, stdin []byte) ([]byte, error) {
		maxGotLen = len(stdin)
		return []byte(unwrappedSecret), nil
	}
	if err := client.Unlock(context.Background(), UnlockOptions{
		Owner:  "octo",
		Unwrap: true,
		Stdin:  bytes.NewReader(maxPayload),
	}); err != nil {
		t.Fatalf("Unlock(Unwrap=true) at maxWrappedStdinBytes failed: %v", err)
	}
	if maxGotLen != maxWrappedStdinBytes {
		t.Fatalf("WrapRunner stdin len = %d, want %d", maxGotLen, maxWrappedStdinBytes)
	}
}

func TestUnlockUnwrapTrueRejectionsAndRedaction(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "empty-stdin", data: nil},
		{name: "oversized-stdin", data: bytes.Repeat([]byte("x"), maxWrappedStdinBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &UnlockClient{
				PATDir:       filepath.Join(t.TempDir(), "pat.d"),
				TmpfsChecker: okTmpfs,
				WrapCommand:  exe,
				WrapRunner: func(context.Context, string, []string, []byte) ([]byte, error) {
					t.Fatalf("WrapRunner must not be called for %s", tc.name)
					return nil, nil
				},
			}
			if err := client.Unlock(context.Background(), UnlockOptions{
				Unwrap: true,
				Stdin:  bytes.NewReader(tc.data),
			}); err == nil {
				t.Fatalf("%s succeeded, want error", tc.name)
			}
		})
	}

	cmdCases := []struct {
		name string
		cmd  string
	}{
		{name: "empty-wrap-command", cmd: ""},
		{name: "missing-wrap-command", cmd: filepath.Join(t.TempDir(), "missing-wrap")},
		{name: "directory-wrap-command", cmd: t.TempDir()},
	}
	if runtime.GOOS != "windows" {
		nonExec := filepath.Join(t.TempDir(), "non-exec-wrap")
		if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
			t.Fatalf("WriteFile nonExec failed: %v", err)
		}
		cmdCases = append(cmdCases, struct {
			name string
			cmd  string
		}{name: "non-executable-wrap-command", cmd: nonExec})
	}
	for _, tc := range cmdCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIN_VAULT_WRAP", "")
			client := &UnlockClient{
				PATDir:       filepath.Join(t.TempDir(), "pat.d"),
				TmpfsChecker: okTmpfs,
				WrapCommand:  tc.cmd,
			}
			if err := client.Unlock(context.Background(), UnlockOptions{
				Unwrap: true,
				Stdin:  strings.NewReader("wrapped-payload"),
			}); err == nil {
				t.Fatalf("%s succeeded, want error", tc.name)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		stdout []byte
	}{
		{name: "empty-unwrapped-stdout", stdout: []byte("  \n\t ")},
		{name: "oversized-unwrapped-stdout", stdout: bytes.Repeat([]byte("a"), maxStdinTokenBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &UnlockClient{
				PATDir:       filepath.Join(t.TempDir(), "pat.d"),
				TmpfsChecker: okTmpfs,
				WrapCommand:  exe,
				WrapRunner: func(context.Context, string, []string, []byte) ([]byte, error) {
					return tc.stdout, nil
				},
			}
			if err := client.Unlock(context.Background(), UnlockOptions{
				Unwrap: true,
				Stdin:  strings.NewReader("wrapped-payload"),
			}); err == nil {
				t.Fatalf("%s succeeded, want error", tc.name)
			}
		})
	}

	const wrappedSecret = "synthetic-wrapped-secret-9999"
	var logBuf bytes.Buffer
	client := &UnlockClient{
		PATDir:       filepath.Join(t.TempDir(), "pat.d"),
		TmpfsChecker: okTmpfs,
		WrapCommand:  exe,
		LogWriter:    &logBuf,
		WrapRunner: func(context.Context, string, []string, []byte) ([]byte, error) {
			return nil, errors.New("unwrap command exited 1")
		},
	}
	err = client.Unlock(context.Background(), UnlockOptions{
		Unwrap: true,
		Stdin:  strings.NewReader(wrappedSecret),
	})
	if err == nil {
		t.Fatal("expected error from failing WrapRunner, got nil")
	}
	if strings.Contains(err.Error(), wrappedSecret) || strings.Contains(logBuf.String(), wrappedSecret) {
		t.Fatal("WrapRunner failure leaked wrapped payload")
	}
}

type stubGitReadProvider struct {
	token       string
	gitToken    string
	err         error
	gitErr      error
	gitCalled   bool
	tokenCalled bool
}

func (s *stubGitReadProvider) GetToken(string) (string, error) {
	s.tokenCalled = true
	return s.token, s.err
}

func (s *stubGitReadProvider) GetGitReadToken(string, string) (string, error) {
	s.gitCalled = true
	return s.gitToken, s.gitErr
}

func (s *stubGitReadProvider) ListOwners() ([]OwnerTokenMeta, error) {
	return nil, nil
}

type stubPlainTokenProvider struct {
	token string
	err   error
}

func (s stubPlainTokenProvider) GetToken(string) (string, error) {
	return s.token, s.err
}

func (s stubPlainTokenProvider) ListOwners() ([]OwnerTokenMeta, error) {
	return nil, nil
}

func TestCompositeTokenProviderGetGitReadToken(t *testing.T) {
	var _ GitReadTokenProvider = (*CompositeTokenProvider)(nil)

	t.Run("falls back from missing git-read permission to unlocked PAT", func(t *testing.T) {
		primary := &stubGitReadProvider{
			token:  "app-tok-no-contents",
			gitErr: fmt.Errorf("%w: app 42 missing contents:read", ErrGitReadPermissionMissing),
		}
		fallback := stubPlainTokenProvider{token: "pat-tok-fallback"}

		composite := NewCompositeTokenProvider(primary, fallback)
		tok, err := composite.GetGitReadToken("acme", "widget")
		if err != nil || tok != "pat-tok-fallback" {
			t.Fatalf("GetGitReadToken = (%q, %v), want (pat-tok-fallback, nil)", tok, err)
		}
		if !primary.gitCalled || primary.tokenCalled {
			t.Fatalf("expected primary GetGitReadToken called and GetToken skipped (git=%v token=%v)", primary.gitCalled, primary.tokenCalled)
		}
	})

	t.Run("joins errors and preserves ErrGitReadPermissionMissing when no fallback succeeds", func(t *testing.T) {
		primary := &stubGitReadProvider{
			gitErr: fmt.Errorf("%w: app 42 missing contents:read", ErrGitReadPermissionMissing),
		}
		fallback := stubPlainTokenProvider{err: ErrTokenNotFound}

		composite := NewCompositeTokenProvider(primary, fallback)
		_, err := composite.GetGitReadToken("acme", "widget")
		if !errors.Is(err, ErrGitReadPermissionMissing) {
			t.Fatalf("GetGitReadToken err = %v, want ErrGitReadPermissionMissing", err)
		}
		if !errors.Is(err, ErrTokenNotFound) {
			t.Fatalf("GetGitReadToken err = %v, want ErrTokenNotFound joined", err)
		}
	})

	t.Run("stops fallback immediately on fatal error", func(t *testing.T) {
		primary := &stubGitReadProvider{gitErr: ErrNotTmpfs}
		fallback := stubPlainTokenProvider{token: "should-not-be-used"}

		composite := NewCompositeTokenProvider(primary, fallback)
		_, err := composite.GetGitReadToken("acme", "widget")
		if !errors.Is(err, ErrNotTmpfs) {
			t.Fatalf("GetGitReadToken err = %v, want ErrNotTmpfs", err)
		}
	})
}
