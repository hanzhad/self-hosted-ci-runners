package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

const (
	AuthModeAuto          = "auto"
	AuthModeApp           = "app"
	AuthModePAT           = "pat"
	AppSecretNamespace    = "github-app"
	AppPrivateKeySecret   = "private-key.pem"
	DefaultAppRefreshSkew = 5 * time.Minute
	minAppRSABits         = 2048
	jwtBackdateSkew       = 60 * time.Second
	jwtLifetime           = 9 * time.Minute
	appHTTPTimeout        = 15 * time.Second
)

var (
	_              auth.TokenProvider        = (*AppTokenProvider)(nil)
	_              auth.GitReadTokenProvider = (*AppTokenProvider)(nil)
	_              forge.CredentialValidator = (*AppValidator)(nil)
	rs256HeaderB64                           = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
)

// AppConfig holds GitHub App authentication settings under forge.github in config.yaml.
type AppConfig struct {
	AppID         int64            `yaml:"app_id"`
	Installations map[string]int64 `yaml:"installations,omitempty"`
	AuthMode      string           `yaml:"auth_mode,omitempty"`
}

func (c AppConfig) EffectiveAuthMode() string {
	if mode := strings.ToLower(strings.TrimSpace(c.AuthMode)); mode != "" {
		return mode
	}
	return AuthModeAuto
}

func (c AppConfig) Validate() error {
	var errs []error
	mode := c.EffectiveAuthMode()
	if mode != AuthModeAuto && mode != AuthModeApp && mode != AuthModePAT {
		errs = append(errs, fmt.Errorf("invalid github auth_mode %q", c.AuthMode))
	}
	if c.AppID < 0 || (mode == AuthModeApp && c.AppID <= 0) {
		errs = append(errs, fmt.Errorf("invalid github app_id %d for auth_mode %q", c.AppID, mode))
	}
	seen := make(map[string]string, len(c.Installations))
	for owner, id := range c.Installations {
		if norm, err := config.NormalizeOwner(owner); err != nil {
			errs = append(errs, fmt.Errorf("github installations[%q]: %w", owner, err))
		} else if prev, exists := seen[norm]; exists {
			errs = append(errs, fmt.Errorf("github installations[%q] duplicates %q", owner, prev))
		} else {
			seen[norm] = owner
		}
		if id <= 0 {
			errs = append(errs, fmt.Errorf("github installations[%q] must be > 0", owner))
		}
	}
	return errors.Join(errs...)
}

// ParseAppPrivateKey parses a PKCS#1 or PKCS#8 PEM-encoded RSA private key.
func ParseAppPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("parse github app private key: no PEM block found")
	}
	var parsed any
	var err error
	if block.Type == "RSA PRIVATE KEY" {
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	} else if block.Type == "PRIVATE KEY" {
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	} else {
		return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("parse github app private key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("expected RSA private key, got %T", parsed)
	}
	if err := key.Validate(); err != nil || key.N.BitLen() < minAppRSABits {
		return nil, fmt.Errorf("invalid RSA private key (bits=%d, err=%v)", key.N.BitLen(), err)
	}
	return key, nil
}

// SignAppJWT signs a short-lived RS256 GitHub App JWT using Go standard library crypto.
func SignAppJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	if appID <= 0 || key == nil {
		return "", errors.New("sign github app JWT: appID must be > 0 and key non-nil")
	}
	u := now.UTC()
	payJSON, err := json.Marshal(struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}{u.Add(-jwtBackdateSkew).Unix(), u.Add(jwtLifetime).Unix(), strconv.FormatInt(appID, 10)})
	if err != nil {
		return "", err
	}
	input := rs256HeaderB64 + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign RS256 JWT: %w", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

type KeyLoader func() ([]byte, error)
type AppTokenProviderOption func(*AppTokenProvider)

func WithAppBaseURL(rawURL string) AppTokenProviderOption {
	return func(p *AppTokenProvider) { p.rawBaseURL = strings.TrimRight(strings.TrimSpace(rawURL), "/") }
}
func WithAppHTTPClient(hc *http.Client) AppTokenProviderOption {
	return func(p *AppTokenProvider) {
		if hc != nil {
			p.httpClient = cloneClientWithNoRedirect(hc)
		}
	}
}
func WithAppClock(now func() time.Time) AppTokenProviderOption {
	return func(p *AppTokenProvider) {
		if now != nil {
			p.now = now
		}
	}
}
func WithAppInstallations(overrides map[string]int64) AppTokenProviderOption {
	return func(p *AppTokenProvider) { p.overrides = overrides }
}

type cachedInstallToken struct {
	token       string
	expiresAt   time.Time
	permissions map[string]string
}

// AppTokenProvider mints and caches per-owner GitHub App installation access tokens.
type AppTokenProvider struct {
	appID      int64
	keyLoader  KeyLoader
	rawBaseURL string
	baseURL    *url.URL
	httpClient *http.Client
	now        func() time.Time
	overrides  map[string]int64
	mu         sync.Mutex
	discovered map[string]int64
	tokens     map[string]cachedInstallToken
}

func NewAppTokenProvider(appID int64, keyLoader KeyLoader, opts ...AppTokenProviderOption) (*AppTokenProvider, error) {
	if appID <= 0 || keyLoader == nil {
		return nil, errors.New("github app_id must be > 0 and keyLoader non-nil")
	}
	p := &AppTokenProvider{
		appID: appID, keyLoader: keyLoader, rawBaseURL: DefaultGitHubAPIURL,
		httpClient: cloneClientWithNoRedirect(&http.Client{Timeout: appHTTPTimeout}),
		now:        time.Now, discovered: make(map[string]int64), tokens: make(map[string]cachedInstallToken),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	parsedBase, err := url.Parse(p.rawBaseURL)
	if err != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		return nil, fmt.Errorf("invalid github app base URL %q", p.rawBaseURL)
	}
	p.baseURL = parsedBase
	normOverrides := make(map[string]int64, len(p.overrides))
	for owner, id := range p.overrides {
		norm, err := auth.NormalizeOwner(owner)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid installation override %q=%d", owner, id)
		}
		normOverrides[norm] = id
	}
	p.overrides = normOverrides
	return p, nil
}

func (p *AppTokenProvider) GetToken(owner string) (string, error) {
	normOwner, err := auth.NormalizeOwner(owner)
	if err != nil {
		return "", err
	}
	entry, err := p.getCachedOrMintToken(normOwner)
	if err != nil {
		return "", err
	}
	return entry.token, nil
}

// GetGitReadToken returns an installation token verified to include repository Contents read or write permission.
// Legacy responses that omit the permissions map pass through unchanged.
func (p *AppTokenProvider) GetGitReadToken(owner, repo string) (string, error) {
	normOwner, err := auth.NormalizeOwner(owner)
	if err != nil {
		return "", err
	}
	entry, err := p.getCachedOrMintToken(normOwner)
	if err != nil {
		return "", err
	}
	if len(entry.permissions) > 0 {
		contentsPerm := entry.permissions["contents"]
		if contentsPerm != "read" && contentsPerm != "write" {
			return "", fmt.Errorf(
				"%w: GitHub App %d installation for %q lacks 'Contents: Read' permission (granted: %s); enable Repository permissions -> Contents: Read-only in GitHub App settings, accept the permission update on the installation, and restart the daemon (or wait up to 55m for token cache refresh)",
				auth.ErrGitReadPermissionMissing,
				p.appID,
				normOwner,
				formatAppPermissions(entry.permissions),
			)
		}
	}
	return entry.token, nil
}

func (p *AppTokenProvider) getCachedOrMintToken(normOwner string) (cachedInstallToken, error) {
	p.mu.Lock()
	if cached, ok := p.tokens[normOwner]; ok && p.now().UTC().Add(DefaultAppRefreshSkew).Before(cached.expiresAt) {
		p.mu.Unlock()
		return cached, nil
	}
	installID, ok := p.overrides[normOwner]
	if !ok {
		installID, ok = p.discovered[normOwner]
	}
	p.mu.Unlock()
	if !ok {
		if err := p.discoverInstallations(context.Background()); err != nil {
			return cachedInstallToken{}, err
		}
		p.mu.Lock()
		installID, ok = p.discovered[normOwner]
		p.mu.Unlock()
		if !ok {
			return cachedInstallToken{}, fmt.Errorf("%w: no github app installation for owner %q", auth.ErrTokenNotFound, normOwner)
		}
	}
	minted, err := p.mintInstallationToken(context.Background(), normOwner, installID)
	if err != nil {
		return cachedInstallToken{}, err
	}
	p.mu.Lock()
	p.tokens[normOwner] = minted
	p.mu.Unlock()
	return minted, nil
}

func formatAppPermissions(perms map[string]string) string {
	keys := make([]string, 0, len(perms))
	for k := range perms {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ":" + perms[k]
	}
	return strings.Join(parts, ", ")
}

func (p *AppTokenProvider) ListOwners() ([]auth.OwnerTokenMeta, error) {
	if err := p.discoverInstallations(context.Background()); err != nil && len(p.overrides) == 0 {
		return nil, err
	}
	now := p.now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.discovered)+len(p.overrides))
	for owner := range p.discovered {
		names = append(names, owner)
	}
	for owner := range p.overrides {
		if _, exists := p.discovered[owner]; !exists {
			names = append(names, owner)
		}
	}
	slices.Sort(names)
	result := make([]auth.OwnerTokenMeta, len(names))
	for i, owner := range names {
		result[i].Owner = owner
		if cached, ok := p.tokens[owner]; ok && cached.expiresAt.After(now) {
			exp := cached.expiresAt.UTC().Format(time.RFC3339)
			result[i].Expires = &exp
		}
	}
	return result, nil
}

func (p *AppTokenProvider) signCurrentJWT() (string, error) {
	pemBytes, err := p.keyLoader()
	if err != nil {
		return "", fmt.Errorf("load github app private key: %w", err)
	}
	defer clear(pemBytes)
	key, err := ParseAppPrivateKey(pemBytes)
	if err != nil {
		return "", fmt.Errorf("%w: %v", forge.ErrPermanentAuth, err)
	}
	return SignAppJWT(p.appID, key, p.now())
}

func (p *AppTokenProvider) discoverInstallations(ctx context.Context) error {
	jwtStr, err := p.signCurrentJWT()
	if err != nil {
		return err
	}
	found := make(map[string]int64)
	nextURL, expectedPath := p.rawBaseURL+"/app/installations?per_page=100", p.baseURL.Path+"/app/installations"
	for page := 1; nextURL != ""; page++ {
		if page > DefaultMaxPaginationPages {
			return fmt.Errorf("%w: /app/installations exceeded %d pages", forge.ErrPaginationLimit, DefaultMaxPaginationPages)
		}
		var items []struct {
			ID      int64                  `json:"id"`
			Account struct{ Login string } `json:"account"`
		}
		link, _, err := doAppJSON(ctx, p.httpClient, http.MethodGet, nextURL, jwtStr, "/app/installations", &items)
		if err != nil {
			return err
		}
		for _, item := range items {
			if norm, normErr := auth.NormalizeOwner(item.Account.Login); item.ID > 0 && normErr == nil {
				found[norm] = item.ID
			}
		}
		rawNext := extractNextLink(link)
		if rawNext == "" {
			break
		}
		u, err := url.Parse(rawNext)
		if err != nil || u.Scheme != p.baseURL.Scheme || u.Host != p.baseURL.Host || u.User != nil ||
			(u.RawPath != "" && u.RawPath != u.Path) || hasPathTraversal(u.Path) || u.Path != expectedPath {
			return fmt.Errorf("%w: invalid next link %q", forge.ErrInvalidNextLink, rawNext)
		}
		nextURL = u.String()
	}
	p.mu.Lock()
	p.discovered = found
	p.mu.Unlock()
	return nil
}

func (p *AppTokenProvider) mintInstallationToken(ctx context.Context, normOwner string, installID int64) (cachedInstallToken, error) {
	jwtStr, err := p.signCurrentJWT()
	if err != nil {
		return cachedInstallToken{}, err
	}
	label := fmt.Sprintf("/app/installations/%d/access_tokens", installID)
	var wire struct {
		Token       string            `json:"token"`
		ExpiresAt   time.Time         `json:"expires_at"`
		Permissions map[string]string `json:"permissions"`
	}
	if _, status, err := doAppJSON(ctx, p.httpClient, http.MethodPost, p.rawBaseURL+label, jwtStr, label, &wire); err != nil {
		if status == http.StatusNotFound || (errors.Is(err, forge.ErrPermanentAuth) && !errors.Is(err, forge.ErrRedirectBlocked)) {
			p.mu.Lock()
			delete(p.tokens, normOwner)
			delete(p.discovered, normOwner)
			p.mu.Unlock()
		}
		if status == http.StatusNotFound {
			return cachedInstallToken{}, fmt.Errorf("%w: installation %d for owner %q revoked", auth.ErrTokenNotFound, installID, normOwner)
		}
		return cachedInstallToken{}, err
	}
	token := strings.TrimSpace(wire.Token)
	if token == "" {
		return cachedInstallToken{}, fmt.Errorf("installation %d returned empty token", installID)
	}
	exp := wire.ExpiresAt.UTC()
	if exp.IsZero() {
		exp = p.now().UTC().Add(time.Hour)
	}
	var perms map[string]string
	if len(wire.Permissions) > 0 {
		perms = make(map[string]string, len(wire.Permissions))
		for k, v := range wire.Permissions {
			nk := strings.ToLower(strings.TrimSpace(k))
			if nk == "" {
				continue
			}
			perms[nk] = strings.ToLower(strings.TrimSpace(v))
		}
	}
	return cachedInstallToken{token: token, expiresAt: exp, permissions: perms}, nil
}

type AppValidatorOption func(*AppValidator)

func WithAppValidatorHTTPClient(hc *http.Client) AppValidatorOption {
	return func(v *AppValidator) {
		if hc != nil {
			v.httpClient = cloneClientWithNoRedirect(hc)
		}
	}
}

// AppValidator validates a GitHub App ID and PEM private key against GET /app.
type AppValidator struct {
	appID      int64
	baseURL    string
	httpClient *http.Client
}

func NewAppValidator(appID int64, baseURL string, opts ...AppValidatorOption) *AppValidator {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		trimmed = DefaultGitHubAPIURL
	}
	v := &AppValidator{appID: appID, baseURL: trimmed, httpClient: cloneClientWithNoRedirect(&http.Client{Timeout: appHTTPTimeout})}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v
}

func (v *AppValidator) Validate(ctx context.Context, pemKey []byte) (string, string, error) {
	if v.appID <= 0 {
		return "", "", fmt.Errorf("%w: github app_id must be > 0", forge.ErrPermanentAuth)
	}
	key, err := ParseAppPrivateKey(pemKey)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", forge.ErrPermanentAuth, err)
	}
	jwtStr, err := SignAppJWT(v.appID, key, time.Now())
	if err != nil {
		return "", "", err
	}
	var appResp struct{ Slug, Name string }
	if _, _, err := doAppJSON(ctx, v.httpClient, http.MethodGet, v.baseURL+"/app", jwtStr, "/app", &appResp); err != nil {
		return "", "", err
	}
	if slug := strings.TrimSpace(appResp.Slug); slug != "" {
		return slug, "", nil
	}
	return strings.TrimSpace(appResp.Name), "", nil
}

func doAppJSON(ctx context.Context, hc *http.Client, method, endpoint, jwtStr, label string, out any) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return "", 0, fmt.Errorf("build github %s request: %w", label, err)
	}
	req.Header = http.Header{
		"Authorization": {"Bearer " + jwtStr}, "Accept": {"application/vnd.github+json"},
		"X-GitHub-Api-Version": {"2022-11-28"}, "User-Agent": {"self-hosted-ci-runners"},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("request github %s: %w", label, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		_ = resp.Body.Close()
	}()
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
	case resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && isValidatorRateLimited(resp.Header)):
		return "", resp.StatusCode, fmt.Errorf("%w: github %s HTTP %d", forge.ErrRateLimited, label, resp.StatusCode)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", resp.StatusCode, fmt.Errorf("%w: github %s HTTP %d", forge.ErrPermanentAuth, label, resp.StatusCode)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return "", resp.StatusCode, fmt.Errorf("%w: %w: github %s HTTP %d", forge.ErrPermanentAuth, forge.ErrRedirectBlocked, label, resp.StatusCode)
	default:
		return "", resp.StatusCode, fmt.Errorf("%w: github %s HTTP %d", forge.ErrUnexpectedStatus, label, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBodyBytes)).Decode(out); err != nil {
		return "", resp.StatusCode, fmt.Errorf("decode github %s response: %w", label, err)
	}
	return resp.Header.Get("Link"), resp.StatusCode, nil
}
