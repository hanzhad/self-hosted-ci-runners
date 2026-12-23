package github

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

const (
	defaultManifestAppName    = "self-hosted-ci-runners"
	defaultManifestAppURL     = "https://github.com/hanzhad/self-hosted-ci-runners"
	defaultManifestListenAddr = "127.0.0.1:0"
	manifestHTTPTimeout       = 15 * time.Second
	maxManifestResponseBytes  = 1024 * 1024
)

type manifestOptions struct {
	AppName    string
	Public     bool
	Org        string
	ListenAddr string
}

type manifestHookAttributes struct {
	Active bool `json:"active"`
}

type appManifest struct {
	Name               string                 `json:"name"`
	URL                string                 `json:"url"`
	HookAttributes     manifestHookAttributes `json:"hook_attributes"`
	RedirectURL        string                 `json:"redirect_url"`
	Public             bool                   `json:"public"`
	DefaultPermissions map[string]string      `json:"default_permissions"`
	DefaultEvents      []string               `json:"default_events"`
}

type manifestConversionResponse struct {
	ID      int64  `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	PEM     string `json:"pem"`
}

var manifestFormTmpl = template.Must(template.New("manifest-form").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>GitHub App Manifest Setup</title></head>
<body>
<p>Redirecting to GitHub to create your App...</p>
<form id="manifest-form" method="post" action="{{.ActionURL}}">
  <input type="hidden" name="manifest" value="{{.ManifestJSON}}">
  <noscript><button type="submit">Continue to GitHub</button></noscript>
</form>
<script>document.getElementById("manifest-form").submit();</script>
</body>
</html>
`))

func buildAppManifest(opts manifestOptions, callbackURL string) appManifest {
	name := strings.TrimSpace(opts.AppName)
	if name == "" {
		name = defaultManifestAppName
	}
	perms := map[string]string{
		"administration": "write",
		"actions":        "read",
		"metadata":       "read",
		"contents":       "read",
	}
	if strings.TrimSpace(opts.Org) != "" {
		perms["organization_self_hosted_runners"] = "write"
	}
	return appManifest{
		Name:               name,
		URL:                defaultManifestAppURL,
		HookAttributes:     manifestHookAttributes{Active: false},
		RedirectURL:        callbackURL,
		Public:             opts.Public,
		DefaultPermissions: perms,
		DefaultEvents:      []string{},
	}
}

func buildManifestActionURL(webBaseURL, org, state string) string {
	base := strings.TrimRight(strings.TrimSpace(webBaseURL), "/")
	if base == "" {
		base = DefaultGitHubWebURL
	}
	trimmedOrg := strings.TrimSpace(org)
	path := "/settings/apps/new"
	if trimmedOrg != "" {
		path = "/organizations/" + url.PathEscape(trimmedOrg) + "/settings/apps/new"
	}
	return fmt.Sprintf("%s%s?state=%s", base, path, url.QueryEscape(state))
}

func renderManifestFormHTML(actionURL string, manifestJSON []byte) ([]byte, error) {
	var buf bytes.Buffer
	err := manifestFormTmpl.Execute(&buf, struct {
		ActionURL    string
		ManifestJSON string
	}{
		ActionURL:    actionURL,
		ManifestJSON: string(manifestJSON),
	})
	if err != nil {
		return nil, fmt.Errorf("render manifest form HTML: %w", err)
	}
	return buf.Bytes(), nil
}

func validateLoopbackListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || strings.TrimSpace(port) == "" {
		return fmt.Errorf("invalid callback listen address %q: must be host:port on loopback", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("callback listen address %q must bind to a loopback address (127.0.0.1, ::1, or localhost)", addr)
	}
	return nil
}

func generateCSRFState() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate CSRF state token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func promptManifestOptions(scanner *bufio.Scanner, out io.Writer, defaultListenAddr string) (manifestOptions, error) {
	_, _ = fmt.Fprintln(out, "GitHub App Manifest Flow (1-click setup)")
	_, _ = fmt.Fprintf(out, "App name [%s]: ", defaultManifestAppName)
	appName := readPromptLine(scanner)
	if appName == "" {
		appName = defaultManifestAppName
	}

	_, _ = fmt.Fprint(out, "Visibility (private for personal repos, public for shared team repos) [private]: ")
	vis := strings.ToLower(readPromptLine(scanner))
	var public bool
	switch vis {
	case "", "private":
		public = false
	case "public":
		public = true
	default:
		return manifestOptions{}, fmt.Errorf("invalid visibility %q (expected private or public)", vis)
	}

	_, _ = fmt.Fprint(out, "GitHub organization (optional, leave empty for personal account): ")
	org := readPromptLine(scanner)

	_, _ = fmt.Fprintf(out, "Local callback listen address [%s]: ", defaultListenAddr)
	listenAddr := readPromptLine(scanner)
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}
	if err := validateLoopbackListenAddr(listenAddr); err != nil {
		return manifestOptions{}, err
	}

	return manifestOptions{
		AppName:    appName,
		Public:     public,
		Org:        org,
		ListenAddr: listenAddr,
	}, nil
}

func readPromptLine(scanner *bufio.Scanner) string {
	if scanner.Scan() {
		return strings.TrimSpace(scanner.Text())
	}
	return ""
}

func exchangeManifestCode(ctx context.Context, client *http.Client, apiBaseURL, code string) (*manifestConversionResponse, []byte, error) {
	endpoint := strings.TrimRight(apiBaseURL, "/") + "/app-manifests/" + url.PathEscape(code) + "/conversions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("build manifest conversion request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "self-hosted-ci-runners")

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("convert github app manifest: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, nil, fmt.Errorf("%w: github manifest conversion HTTP %d", forge.ErrRedirectBlocked, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, nil, fmt.Errorf("%w: github manifest conversion returned HTTP %d", forge.ErrUnexpectedStatus, resp.StatusCode)
	}

	var conv manifestConversionResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxManifestResponseBytes)).Decode(&conv); err != nil {
		return nil, nil, fmt.Errorf("decode manifest conversion response: %w", err)
	}
	pemBytes := []byte(conv.PEM)
	conv.PEM = ""
	if conv.ID <= 0 || strings.TrimSpace(conv.Slug) == "" || len(bytes.TrimSpace(pemBytes)) == 0 {
		scrubManifestBytes(pemBytes)
		return nil, nil, errors.New("manifest conversion response missing required id, slug, or pem")
	}
	if _, err := ParseAppPrivateKey(pemBytes); err != nil {
		scrubManifestBytes(pemBytes)
		return nil, nil, fmt.Errorf("validate converted app private key: %w", err)
	}
	return &conv, pemBytes, nil
}

func handleManifestPEM(scanner *bufio.Scanner, out io.Writer, store *auth.SecretStore, appID int64, pemBytes []byte) error {
	if store != nil {
		if err := store.Set(AppSecretNamespace, AppPrivateKeySecret, pemBytes); err == nil {
			_, _ = fmt.Fprintln(out, "Private key unlocked directly into RAM SecretStore (never written to disk).")
			return nil
		} else {
			_, _ = fmt.Fprintf(out, "RAM SecretStore unavailable (%v). Private key was NOT written to disk.\n", err)
		}
	}
	_, _ = fmt.Fprintln(out, "Pipe the PEM key into pin-vault or unlock directly on your runner host:")
	_, _ = fmt.Fprintf(out, "  ci-runners unlock --app --app-id %d --stdin\n", appID)
	_, _ = fmt.Fprint(out, "Print PEM private key once to stdout for piping? [y/N]: ")
	ans := strings.ToLower(readPromptLine(scanner))
	if ans == "y" || ans == "yes" {
		if _, err := out.Write(pemBytes); err != nil {
			return fmt.Errorf("write PEM to stdout: %w", err)
		}
		if len(pemBytes) > 0 && pemBytes[len(pemBytes)-1] != '\n' {
			_, _ = fmt.Fprintln(out)
		}
	}
	return nil
}

func scrubManifestBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

type manifestFlowOutcome struct {
	conv *manifestConversionResponse
	pem  []byte
	err  error
}

func (p *Provider) runManifestFlow(ctx context.Context, in io.Reader, out io.Writer) error {
	defaultListen := strings.TrimSpace(p.manifestListenAddr)
	if defaultListen == "" {
		defaultListen = defaultManifestListenAddr
	}
	webBase := strings.TrimRight(strings.TrimSpace(p.manifestWebURL), "/")
	if webBase == "" {
		webBase = DefaultGitHubWebURL
	}
	apiBase := strings.TrimRight(strings.TrimSpace(p.manifestAPIURL), "/")
	if apiBase == "" {
		apiBase = DefaultGitHubAPIURL
	}
	httpClient := p.manifestHTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: manifestHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	store := p.manifestSecrets
	if store == nil {
		store = auth.NewSecretStore(auth.DefaultSecretsDir)
	}

	scanner := bufio.NewScanner(in)
	opts, err := promptManifestOptions(scanner, out, defaultListen)
	if err != nil {
		return err
	}
	state, err := generateCSRFState()
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", opts.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", opts.ListenAddr, err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	host := "127.0.0.1"
	if tcpAddr.IP != nil && tcpAddr.IP.To4() == nil {
		host = "[::1]"
	}
	startURL := fmt.Sprintf("http://%s:%d/", host, tcpAddr.Port)
	callbackURL := fmt.Sprintf("http://%s:%d/callback", host, tcpAddr.Port)

	manifestJSON, err := json.Marshal(buildAppManifest(opts, callbackURL))
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("marshal github app manifest: %w", err)
	}
	actionURL := buildManifestActionURL(webBase, opts.Org, state)
	formHTML, err := renderManifestFormHTML(actionURL, manifestJSON)
	if err != nil {
		_ = ln.Close()
		return err
	}

	resultCh := make(chan manifestFlowOutcome, 1)
	var finishOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_, _ = w.Write(formHTML)
	})
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		gotState := r.URL.Query().Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			http.Error(w, "invalid or missing state parameter", http.StatusBadRequest)
			return
		}
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" {
			http.Error(w, "missing code parameter", http.StatusBadRequest)
			return
		}
		claimed := false
		finishOnce.Do(func() { claimed = true })
		if !claimed {
			http.Error(w, "manifest callback already processed", http.StatusConflict)
			return
		}
		conv, pemBytes, convErr := exchangeManifestCode(r.Context(), httpClient, apiBase, code)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if convErr != nil {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<!doctype html><html><body><p>GitHub App manifest conversion failed. Check your terminal.</p></body></html>")
			resultCh <- manifestFlowOutcome{err: convErr}
			return
		}
		_, _ = io.WriteString(w, "<!doctype html><html><body><p>GitHub App created. You may close this tab and return to your terminal.</p></body></html>")
		resultCh <- manifestFlowOutcome{conv: conv, pem: pemBytes}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	serveErrCh := make(chan error, 1)
	go func() {
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			serveErrCh <- sErr
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	_, _ = fmt.Fprintf(out, "\nOpen this URL in your browser to create the GitHub App:\n  %s\n", startURL)
	_, _ = fmt.Fprintf(out, "Headless VPS? Forward the port over SSH first:\n  ssh -L %d:127.0.0.1:%d <user>@<vps-host>\n", tcpAddr.Port, tcpAddr.Port)
	_, _ = fmt.Fprintln(out, "Waiting for GitHub callback...")

	if p.manifestOnReady != nil {
		p.manifestOnReady(startURL)
	}

	var outcome manifestFlowOutcome
	select {
	case outcome = <-resultCh:
	case sErr := <-serveErrCh:
		return fmt.Errorf("manifest callback server failed: %w", sErr)
	case <-ctx.Done():
		return ctx.Err()
	}
	if outcome.pem != nil {
		defer scrubManifestBytes(outcome.pem)
	}
	if outcome.err != nil {
		return outcome.err
	}

	installURL := fmt.Sprintf("%s/apps/%s/installations/new", webBase, url.PathEscape(outcome.conv.Slug))
	_, _ = fmt.Fprintf(out, "\nGitHub App created successfully:\n")
	_, _ = fmt.Fprintf(out, "  App ID:      %d\n", outcome.conv.ID)
	_, _ = fmt.Fprintf(out, "  App Slug:    %s\n", outcome.conv.Slug)
	_, _ = fmt.Fprintf(out, "  Install URL: %s\n", installURL)
	_, _ = fmt.Fprintf(out, "\nAdd to config.yaml:\nforge:\n  github:\n    app_id: %d\n    auth_mode: auto\n\n", outcome.conv.ID)

	return handleManifestPEM(scanner, out, store, outcome.conv.ID, outcome.pem)
}
