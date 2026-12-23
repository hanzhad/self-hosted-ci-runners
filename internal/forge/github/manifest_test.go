package github

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

func generateTestRSAKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
}

func extractFormActionAndManifest(t *testing.T, body string) (string, appManifest) {
	t.Helper()
	actionRe := regexp.MustCompile(`action="([^"]+)"`)
	actionMatch := actionRe.FindStringSubmatch(body)
	if len(actionMatch) != 2 {
		t.Fatalf("manifest form missing action attribute:\n%s", body)
	}
	actionURL := html.UnescapeString(actionMatch[1])

	inputRe := regexp.MustCompile(`name="manifest"\s+value="([^"]+)"`)
	inputMatch := inputRe.FindStringSubmatch(body)
	if len(inputMatch) != 2 {
		t.Fatalf("manifest form missing hidden manifest input:\n%s", body)
	}
	rawJSON := html.UnescapeString(inputMatch[1])

	var m appManifest
	if err := json.Unmarshal([]byte(rawJSON), &m); err != nil {
		t.Fatalf("unmarshal manifest JSON: %v\nraw: %s", err, rawJSON)
	}
	return actionURL, m
}

func assertNoPEMFilesInDir(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".pem") {
			t.Errorf("unexpected plaintext PEM file on disk: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}

func TestBuildAppManifestAndActionURL(t *testing.T) {
	t.Run("personal private app manifest", func(t *testing.T) {
		m := buildAppManifest(manifestOptions{
			AppName: "my-runner-app",
			Public:  false,
		}, "http://127.0.0.1:43210/callback")

		if m.Name != "my-runner-app" {
			t.Fatalf("Name = %q, want my-runner-app", m.Name)
		}
		if m.Public {
			t.Fatal("Public = true, want false")
		}
		if m.HookAttributes.Active {
			t.Fatal("HookAttributes.Active = true, want false")
		}
		if m.RedirectURL != "http://127.0.0.1:43210/callback" {
			t.Fatalf("RedirectURL = %q, want callback URL", m.RedirectURL)
		}
		if m.DefaultPermissions["administration"] != "write" ||
			m.DefaultPermissions["actions"] != "read" ||
			m.DefaultPermissions["metadata"] != "read" ||
			m.DefaultPermissions["contents"] != "read" {
			t.Fatalf("DefaultPermissions = %+v, want administration:write, actions:read, metadata:read, contents:read", m.DefaultPermissions)
		}
		if _, hasOrgPerm := m.DefaultPermissions["organization_self_hosted_runners"]; hasOrgPerm {
			t.Fatalf("personal manifest should not request organization_self_hosted_runners: %+v", m.DefaultPermissions)
		}
		action := buildManifestActionURL("https://github.com", "", "deadbeef")
		if action != "https://github.com/settings/apps/new?state=deadbeef" {
			t.Fatalf("action URL = %q, want personal settings URL", action)
		}
	})

	t.Run("org public app manifest includes org runner permission", func(t *testing.T) {
		m := buildAppManifest(manifestOptions{
			AppName: "",
			Public:  true,
			Org:     "acme-corp",
		}, "http://127.0.0.1:43211/callback")

		if m.Name == "" {
			t.Fatal("Name should default when empty")
		}
		if !m.Public {
			t.Fatal("Public = false, want true")
		}
		if m.DefaultPermissions["organization_self_hosted_runners"] != "write" {
			t.Fatalf("DefaultPermissions = %+v, want organization_self_hosted_runners:write", m.DefaultPermissions)
		}
		action := buildManifestActionURL("https://github.com", "acme-corp", "cafebabe")
		if action != "https://github.com/organizations/acme-corp/settings/apps/new?state=cafebabe" {
			t.Fatalf("action URL = %q, want org settings URL", action)
		}
	})

	t.Run("HTML form embeds escaped manifest JSON and action URL", func(t *testing.T) {
		m := buildAppManifest(manifestOptions{AppName: "runner-app", Public: false}, "http://127.0.0.1:9999/callback")
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		actionURL := buildManifestActionURL("https://github.com", "", "state-123")
		page, err := renderManifestFormHTML(actionURL, raw)
		if err != nil {
			t.Fatalf("renderManifestFormHTML: %v", err)
		}
		gotAction, gotManifest := extractFormActionAndManifest(t, string(page))
		if gotAction != actionURL {
			t.Fatalf("form action = %q, want %q", gotAction, actionURL)
		}
		if gotManifest.Name != "runner-app" || gotManifest.RedirectURL != "http://127.0.0.1:9999/callback" {
			t.Fatalf("decoded manifest = %+v, mismatch", gotManifest)
		}
	})
}

func TestManifestFlowEndToEndRAMSecretStore(t *testing.T) {
	pemBytes := generateTestRSAKeyPEM(t)

	var gotConversionCode string
	var gotAcceptHeader string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		const prefix = "/app-manifests/"
		const suffix = "/conversions"
		if !strings.HasPrefix(r.URL.Path, prefix) || !strings.HasSuffix(r.URL.Path, suffix) {
			http.NotFound(w, r)
			return
		}
		gotConversionCode = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), suffix)
		gotAcceptHeader = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       987654,
			"slug":     "acme-ci-runners",
			"name":     "Acme CI Runners",
			"html_url": "https://github.com/apps/acme-ci-runners",
			"pem":      string(pemBytes),
		})
	}))
	defer apiSrv.Close()

	workDir := t.TempDir()
	secretsDir := filepath.Join(t.TempDir(), "secrets.d")
	store := auth.NewSecretStore(secretsDir, auth.WithSecretTmpfsChecker(func(string) error { return nil }))

	readyCh := make(chan string, 1)
	p := &Provider{
		manifestWebURL:     "https://github.com",
		manifestAPIURL:     apiSrv.URL,
		manifestListenAddr: "127.0.0.1:0",
		manifestHTTPClient: apiSrv.Client(),
		manifestSecrets:    store,
		manifestOnReady: func(startURL string) {
			readyCh <- startURL
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var stdout bytes.Buffer
	in := strings.NewReader("Acme CI Runners\nprivate\n\n\n")
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.SetupPrompt(ctx, in, &stdout)
	}()

	var startURL string
	select {
	case startURL = <-readyCh:
	case err := <-errCh:
		t.Fatalf("SetupPrompt exited before server became ready: %v\noutput:\n%s", err, stdout.String())
	case <-ctx.Done():
		t.Fatal("timed out waiting for manifest server")
	}

	// 1. Fetch auto-submitting manifest form.
	resp, err := http.Get(startURL)
	if err != nil {
		t.Fatalf("GET %s: %v", startURL, err)
	}
	formBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	actionURL, manifest := extractFormActionAndManifest(t, string(formBody))
	parsedAction, err := url.Parse(actionURL)
	if err != nil {
		t.Fatalf("parse action URL: %v", err)
	}
	state := parsedAction.Query().Get("state")
	if len(state) < 32 {
		t.Fatalf("CSRF state token too short: %q", state)
	}
	if manifest.RedirectURL == "" || !strings.HasSuffix(manifest.RedirectURL, "/callback") {
		t.Fatalf("unexpected redirect_url: %q", manifest.RedirectURL)
	}

	// 2. CSRF state mismatch must return 400 and not abort the flow.
	badStateResp, err := http.Get(manifest.RedirectURL + "?code=evil&state=wrong-state")
	if err != nil {
		t.Fatalf("GET bad state: %v", err)
	}
	_ = badStateResp.Body.Close()
	if badStateResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad state status = %d, want 400", badStateResp.StatusCode)
	}

	// 3. Missing code must return 400.
	noCodeResp, err := http.Get(manifest.RedirectURL + "?state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatalf("GET missing code: %v", err)
	}
	_ = noCodeResp.Body.Close()
	if noCodeResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing code status = %d, want 400", noCodeResp.StatusCode)
	}

	// 4. Non-GET method on callback must return 405.
	postResp, err := http.Post(manifest.RedirectURL+"?code=abc&state="+url.QueryEscape(state), "text/plain", nil)
	if err != nil {
		t.Fatalf("POST callback: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST callback status = %d, want 405", postResp.StatusCode)
	}

	// 5. Valid callback completes conversion.
	cbResp, err := http.Get(manifest.RedirectURL + "?code=gh-code-42&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatalf("GET valid callback: %v", err)
	}
	cbBody, _ := io.ReadAll(cbResp.Body)
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("valid callback status = %d, want 200; body=%s", cbResp.StatusCode, string(cbBody))
	}
	if strings.Contains(string(cbBody), "PRIVATE KEY") {
		t.Fatal("callback HTTP response must never include private key material")
	}

	if err := <-errCh; err != nil {
		t.Fatalf("SetupPrompt returned error: %v", err)
	}

	if gotConversionCode != "gh-code-42" {
		t.Fatalf("conversion code = %q, want gh-code-42", gotConversionCode)
	}
	if gotAcceptHeader != "application/vnd.github+json" {
		t.Fatalf("Accept header = %q, want application/vnd.github+json", gotAcceptHeader)
	}

	// Verify PEM was unlocked directly into RAM SecretStore and never printed/written to disk.
	storedPEM, err := store.Get(AppSecretNamespace, AppPrivateKeySecret)
	if err != nil {
		t.Fatalf("store.Get(): %v", err)
	}
	if !bytes.Equal(storedPEM, pemBytes) {
		t.Fatal("stored PEM bytes in SecretStore do not match converted PEM")
	}
	assertNoPEMFilesInDir(t, workDir)

	out := stdout.String()
	for _, want := range []string{
		"ssh -L",
		"987654",
		"acme-ci-runners",
		"https://github.com/apps/acme-ci-runners/installations/new",
		"app_id: 987654",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "BEGIN RSA PRIVATE KEY") {
		t.Fatalf("output should not print PEM when RAM SecretStore succeeded:\n%s", out)
	}
}

func TestManifestFlowHeadlessFallbackNoDiskWrite(t *testing.T) {
	pemBytes := generateTestRSAKeyPEM(t)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       112233,
			"slug":     "headless-app",
			"name":     "Headless App",
			"html_url": "https://github.com/apps/headless-app",
			"pem":      string(pemBytes),
		})
	}))
	defer apiSrv.Close()

	runCase := func(t *testing.T, confirmPrint string, wantPEMInStdout bool) {
		t.Helper()
		workDir := t.TempDir()
		store := auth.NewSecretStore(filepath.Join(workDir, "not-tmpfs"), auth.WithSecretTmpfsChecker(func(string) error {
			return errors.New("not mounted on tmpfs")
		}))

		readyCh := make(chan string, 1)
		p := &Provider{
			manifestWebURL:     "https://github.com",
			manifestAPIURL:     apiSrv.URL,
			manifestListenAddr: "127.0.0.1:0",
			manifestHTTPClient: apiSrv.Client(),
			manifestSecrets:    store,
			manifestOnReady: func(startURL string) {
				readyCh <- startURL
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var stdout bytes.Buffer
		in := strings.NewReader(fmt.Sprintf("Headless App\npublic\nacme\n\n%s\n", confirmPrint))
		errCh := make(chan error, 1)
		go func() {
			errCh <- p.SetupPrompt(ctx, in, &stdout)
		}()

		startURL := <-readyCh
		resp, err := http.Get(startURL)
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		actionURL, manifest := extractFormActionAndManifest(t, string(body))
		parsedAction, _ := url.Parse(actionURL)
		state := parsedAction.Query().Get("state")

		cbResp, err := http.Get(manifest.RedirectURL + "?code=headless-code&state=" + url.QueryEscape(state))
		if err != nil {
			t.Fatalf("GET /callback: %v", err)
		}
		_ = cbResp.Body.Close()

		if err := <-errCh; err != nil {
			t.Fatalf("SetupPrompt: %v", err)
		}
		assertNoPEMFilesInDir(t, workDir)

		out := stdout.String()
		if !strings.Contains(out, "ci-runners unlock --app --app-id 112233 --stdin") {
			t.Fatalf("output missing unlock handoff command:\n%s", out)
		}
		hasPEM := strings.Contains(out, "BEGIN RSA PRIVATE KEY")
		if hasPEM != wantPEMInStdout {
			t.Fatalf("stdout contains PEM = %t, want %t", hasPEM, wantPEMInStdout)
		}
	}

	t.Run("declining stdout print keeps PEM off stdout and disk", func(t *testing.T) {
		runCase(t, "n", false)
	})

	t.Run("confirming stdout print emits PEM once for piping without disk writes", func(t *testing.T) {
		runCase(t, "y", true)
	})
}

func TestManifestFlowErrors(t *testing.T) {
	t.Run("rejects non-loopback listen address", func(t *testing.T) {
		p := NewProvider()
		var stdout bytes.Buffer
		err := p.SetupPrompt(context.Background(), strings.NewReader("my-app\nprivate\n\n0.0.0.0:8080\n"), &stdout)
		if err == nil {
			t.Fatal("expected error for non-loopback listen address")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "loopback") {
			t.Fatalf("error = %v, want loopback rejection", err)
		}
	})

	t.Run("returns error on conversion API failure", func(t *testing.T) {
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"code expired"}`))
		}))
		defer apiSrv.Close()

		readyCh := make(chan string, 1)
		p := &Provider{
			manifestWebURL:     "https://github.com",
			manifestAPIURL:     apiSrv.URL,
			manifestListenAddr: "127.0.0.1:0",
			manifestHTTPClient: apiSrv.Client(),
			manifestOnReady: func(startURL string) {
				readyCh <- startURL
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var stdout bytes.Buffer
		errCh := make(chan error, 1)
		go func() {
			errCh <- p.SetupPrompt(ctx, strings.NewReader("\n\n\n\n"), &stdout)
		}()

		startURL := <-readyCh
		resp, err := http.Get(startURL)
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		actionURL, manifest := extractFormActionAndManifest(t, string(body))
		parsedAction, _ := url.Parse(actionURL)
		state := parsedAction.Query().Get("state")

		cbResp, err := http.Get(manifest.RedirectURL + "?code=expired&state=" + url.QueryEscape(state))
		if err != nil {
			t.Fatalf("GET /callback: %v", err)
		}
		_ = cbResp.Body.Close()
		if cbResp.StatusCode != http.StatusBadGateway {
			t.Fatalf("callback status on upstream error = %d, want 502", cbResp.StatusCode)
		}

		err = <-errCh
		if err == nil || !errors.Is(err, forge.ErrUnexpectedStatus) {
			t.Fatalf("SetupPrompt error = %v, want ErrUnexpectedStatus", err)
		}
	})

	t.Run("shuts down cleanly on context cancellation", func(t *testing.T) {
		readyCh := make(chan string, 1)
		p := &Provider{
			manifestWebURL:     "https://github.com",
			manifestAPIURL:     "http://127.0.0.1:1",
			manifestListenAddr: "127.0.0.1:0",
			manifestOnReady: func(startURL string) {
				readyCh <- startURL
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		var stdout bytes.Buffer
		errCh := make(chan error, 1)
		go func() {
			errCh <- p.SetupPrompt(ctx, strings.NewReader("\n\n\n\n"), &stdout)
		}()

		<-readyCh
		cancel()

		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SetupPrompt error = %v, want context.Canceled", err)
		}
	})
}
