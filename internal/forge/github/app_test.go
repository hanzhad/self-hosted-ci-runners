package github_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
)

func generateTestRSAKey(t *testing.T, bits int) (*rsa.PrivateKey, []byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(%d): %v", bits, err)
	}
	pkcs1 := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	der8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pkcs8 := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der8,
	})
	return key, pkcs1, pkcs8
}

func verifyTestRS256JWT(t *testing.T, token string, pub *rsa.PublicKey) (map[string]any, map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d segments, want 3", len(parts))
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	payBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT payload: %v", err)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode JWT signature: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sigBytes); err != nil {
		t.Fatalf("RS256 signature verification failed: %v", err)
	}
	var hdr, pay map[string]any
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal JWT header: %v", err)
	}
	if err := json.Unmarshal(payBytes, &pay); err != nil {
		t.Fatalf("unmarshal JWT payload: %v", err)
	}
	return hdr, pay
}

func TestAppConfigDecodeAndValidate(t *testing.T) {
	raw := []byte(`
repos:
  - acme/widget
forge:
  github:
    app_id: 12345
    installations:
      Acme: 67890
`)
	cfg, err := config.Parse(raw)
	if err != nil {
		t.Fatalf("config.Parse(): %v", err)
	}
	var appCfg github.AppConfig
	found, err := cfg.DecodeForgeConfig(github.ProviderName, &appCfg)
	if err != nil || !found {
		t.Fatalf("DecodeForgeConfig(github) = (%v, %v), want (true, nil)", found, err)
	}
	if appCfg.EffectiveAuthMode() != github.AuthModeAuto {
		t.Fatalf("EffectiveAuthMode() = %q, want %q", appCfg.EffectiveAuthMode(), github.AuthModeAuto)
	}
	if err := appCfg.Validate(); err != nil {
		t.Fatalf("AppConfig.Validate() = %v, want nil", err)
	}

	invalidCases := []struct {
		name string
		cfg  github.AppConfig
	}{
		{name: "invalid auth_mode", cfg: github.AppConfig{AppID: 1, AuthMode: "oauth"}},
		{name: "app mode missing app_id", cfg: github.AppConfig{AuthMode: github.AuthModeApp}},
		{name: "negative app_id", cfg: github.AppConfig{AppID: -5, AuthMode: github.AuthModeAuto}},
		{name: "invalid owner in installations", cfg: github.AppConfig{AppID: 1, Installations: map[string]int64{"bad/owner": 10}}},
		{name: "non-positive installation id", cfg: github.AppConfig{AppID: 1, Installations: map[string]int64{"acme": 0}}},
		{name: "duplicate case-insensitive owner", cfg: github.AppConfig{AppID: 1, Installations: map[string]int64{"acme": 10, "ACME": 20}}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate(%+v) = nil, want error", tc.cfg)
			}
		})
	}
}

func TestParseAppPrivateKeyAndSignAppJWT(t *testing.T) {
	key, pkcs1PEM, pkcs8PEM := generateTestRSAKey(t, 2048)

	parsed1, err := github.ParseAppPrivateKey(pkcs1PEM)
	if err != nil {
		t.Fatalf("ParseAppPrivateKey(PKCS1): %v", err)
	}
	if parsed1.N.Cmp(key.N) != 0 {
		t.Fatal("PKCS1 parsed modulus does not match generated key")
	}

	parsed8, err := github.ParseAppPrivateKey(pkcs8PEM)
	if err != nil {
		t.Fatalf("ParseAppPrivateKey(PKCS8): %v", err)
	}
	if parsed8.N.Cmp(key.N) != 0 {
		t.Fatal("PKCS8 parsed modulus does not match generated key")
	}

	if _, err := github.ParseAppPrivateKey([]byte("not a pem")); err == nil {
		t.Fatal("ParseAppPrivateKey(invalid) = nil, want error")
	}

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey(ec): %v", err)
	}
	ecPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER})
	if _, err := github.ParseAppPrivateKey(ecPEM); err == nil {
		t.Fatal("ParseAppPrivateKey(ECDSA) = nil, want error")
	}

	_, weakPEM, _ := generateTestRSAKey(t, 1024)
	if _, err := github.ParseAppPrivateKey(weakPEM); err == nil {
		t.Fatal("ParseAppPrivateKey(1024-bit) = nil, want error")
	}

	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	jwtStr, err := github.SignAppJWT(12345, parsed8, fixedNow)
	if err != nil {
		t.Fatalf("SignAppJWT(): %v", err)
	}
	hdr, pay := verifyTestRS256JWT(t, jwtStr, &key.PublicKey)
	if hdr["alg"] != "RS256" || hdr["typ"] != "JWT" {
		t.Fatalf("JWT header = %v, want alg=RS256 typ=JWT", hdr)
	}
	if pay["iss"] != "12345" {
		t.Fatalf("JWT iss = %v, want 12345", pay["iss"])
	}
	if int64(pay["iat"].(float64)) != fixedNow.Add(-60*time.Second).Unix() {
		t.Fatalf("JWT iat = %v, want %d", pay["iat"], fixedNow.Add(-60*time.Second).Unix())
	}
	if int64(pay["exp"].(float64)) != fixedNow.Add(9*time.Minute).Unix() {
		t.Fatalf("JWT exp = %v, want %d", pay["exp"], fixedNow.Add(9*time.Minute).Unix())
	}
	if _, err := github.SignAppJWT(0, parsed8, fixedNow); err == nil {
		t.Fatal("SignAppJWT(appID=0) = nil, want error")
	}
	if _, err := github.SignAppJWT(12345, nil, fixedNow); err == nil {
		t.Fatal("SignAppJWT(nil key) = nil, want error")
	}
}

func TestAppTokenProviderDiscoveryOverridesAndScrubbing(t *testing.T) {
	key, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHdr := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHdr, "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		verifyTestRS256JWT(t, strings.TrimPrefix(authHdr, "Bearer "), &key.PublicKey)

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
			if r.URL.Query().Get("page") == "2" {
				_, _ = w.Write([]byte(`[{"id":202,"account":{"login":"Beta-Org"}}]`))
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/app/installations?page=2&per_page=100>; rel="next"`, srvURL))
			_, _ = w.Write([]byte(`[{"id":101,"account":{"login":"Acme-Org"}},{"id":303,"account":{"login":"Override-Org"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/101/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"tok-acme-101","expires_at":%q}`, now.Add(time.Hour).Format(time.RFC3339))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/202/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"tok-beta-202","expires_at":%q}`, now.Add(time.Hour).Format(time.RFC3339))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"tok-override-999","expires_at":%q}`, now.Add(time.Hour).Format(time.RFC3339))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var lastLoadedBuf []byte
	loader := func() ([]byte, error) {
		lastLoadedBuf = append([]byte(nil), pkcs1PEM...)
		return lastLoadedBuf, nil
	}

	var provider auth.TokenProvider
	appProvider, err := github.NewAppTokenProvider(
		42,
		loader,
		github.WithAppBaseURL(srv.URL),
		github.WithAppHTTPClient(srv.Client()),
		github.WithAppClock(func() time.Time { return now }),
		github.WithAppInstallations(map[string]int64{"override-org": 999}),
	)
	if err != nil {
		t.Fatalf("NewAppTokenProvider(): %v", err)
	}
	provider = appProvider

	tok, err := provider.GetToken("acme-org")
	if err != nil {
		t.Fatalf("GetToken(acme-org): %v", err)
	}
	if tok != "tok-acme-101" {
		t.Fatalf("GetToken(acme-org) = %q, want tok-acme-101", tok)
	}
	for i, b := range lastLoadedBuf {
		if b != 0 {
			t.Fatalf("PEM buffer byte %d not scrubbed after GetToken (got %d)", i, b)
		}
	}

	tokBeta, err := provider.GetToken("BETA-ORG")
	if err != nil || tokBeta != "tok-beta-202" {
		t.Fatalf("GetToken(BETA-ORG) = (%q, %v), want (tok-beta-202, nil)", tokBeta, err)
	}

	tokOverride, err := provider.GetToken("Override-Org")
	if err != nil || tokOverride != "tok-override-999" {
		t.Fatalf("GetToken(Override-Org) = (%q, %v), want (tok-override-999, nil)", tokOverride, err)
	}

	if _, err := provider.GetToken("unknown-owner"); !errors.Is(err, auth.ErrTokenNotFound) {
		t.Fatalf("GetToken(unknown-owner) err = %v, want auth.ErrTokenNotFound", err)
	}

	owners, err := provider.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners(): %v", err)
	}
	if len(owners) != 3 {
		t.Fatalf("ListOwners() len = %d (%+v), want 3", len(owners), owners)
	}
	if owners[0].Owner != "acme-org" || owners[0].Expires == nil {
		t.Fatalf("owners[0] = %+v, want acme-org with non-nil Expires", owners[0])
	}
}

func TestAppTokenProviderCachingAndProactiveRefresh(t *testing.T) {
	_, _, pkcs8PEM := generateTestRSAKey(t, 2048)

	var clockMu sync.Mutex
	currentTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}

	var mintCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/app/installations/500/access_tokens" {
			n := mintCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			exp := nowFn().Add(time.Hour).Format(time.RFC3339)
			_, _ = fmt.Fprintf(w, `{"token":"tok-v%d","expires_at":%q}`, n, exp)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	provider, err := github.NewAppTokenProvider(
		77,
		func() ([]byte, error) { return append([]byte(nil), pkcs8PEM...), nil },
		github.WithAppBaseURL(srv.URL),
		github.WithAppHTTPClient(srv.Client()),
		github.WithAppClock(nowFn),
		github.WithAppInstallations(map[string]int64{"acme": 500}),
	)
	if err != nil {
		t.Fatalf("NewAppTokenProvider(): %v", err)
	}

	tok1, err := provider.GetToken("acme")
	if err != nil || tok1 != "tok-v1" {
		t.Fatalf("first GetToken = (%q, %v), want (tok-v1, nil)", tok1, err)
	}

	// Advance 54 minutes (6 minutes remaining > 5m proactive refresh window).
	clockMu.Lock()
	currentTime = currentTime.Add(54 * time.Minute)
	clockMu.Unlock()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, gErr := provider.GetToken("acme")
			if gErr != nil || tok != "tok-v1" {
				t.Errorf("cached GetToken = (%q, %v), want (tok-v1, nil)", tok, gErr)
			}
		}()
	}
	wg.Wait()
	if got := mintCount.Load(); got != 1 {
		t.Fatalf("mintCount before refresh window = %d, want 1", got)
	}

	// Advance 1 more minute (5 minutes remaining == proactive refresh threshold).
	clockMu.Lock()
	currentTime = currentTime.Add(1 * time.Minute)
	clockMu.Unlock()

	tok2, err := provider.GetToken("acme")
	if err != nil || tok2 != "tok-v2" {
		t.Fatalf("refreshed GetToken = (%q, %v), want (tok-v2, nil)", tok2, err)
	}
	if got := mintCount.Load(); got != 2 {
		t.Fatalf("mintCount after proactive refresh = %d, want 2", got)
	}
}

func TestAppTokenProviderRevokedAndRateLimitErrors(t *testing.T) {
	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("404 invalidates cached installation and re-discovers on next call", func(t *testing.T) {
		var discoveryCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
				n := discoveryCalls.Add(1)
				if n == 1 {
					_, _ = w.Write([]byte(`[{"id":111,"account":{"login":"acme"}}]`))
				} else {
					_, _ = w.Write([]byte(`[{"id":222,"account":{"login":"acme"}}]`))
				}
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/111/access_tokens":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/222/access_tokens":
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"token":"tok-reinstalled","expires_at":%q}`, now.Add(time.Hour).Format(time.RFC3339))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		provider, err := github.NewAppTokenProvider(
			42,
			func() ([]byte, error) { return append([]byte(nil), pkcs1PEM...), nil },
			github.WithAppBaseURL(srv.URL),
			github.WithAppHTTPClient(srv.Client()),
			github.WithAppClock(func() time.Time { return now }),
		)
		if err != nil {
			t.Fatalf("NewAppTokenProvider(): %v", err)
		}

		if _, err := provider.GetToken("acme"); !errors.Is(err, auth.ErrTokenNotFound) {
			t.Fatalf("first GetToken err = %v, want auth.ErrTokenNotFound", err)
		}
		tok, err := provider.GetToken("acme")
		if err != nil || tok != "tok-reinstalled" {
			t.Fatalf("second GetToken = (%q, %v), want (tok-reinstalled, nil)", tok, err)
		}
		if got := discoveryCalls.Load(); got != 2 {
			t.Fatalf("discoveryCalls = %d, want 2", got)
		}
	})

	t.Run("401 returns ErrPermanentAuth and invalidates installation", func(t *testing.T) {
		var discoveryCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/app/installations" {
				discoveryCalls.Add(1)
				_, _ = w.Write([]byte(`[{"id":111,"account":{"login":"acme"}}]`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		provider, err := github.NewAppTokenProvider(
			42,
			func() ([]byte, error) { return append([]byte(nil), pkcs1PEM...), nil },
			github.WithAppBaseURL(srv.URL),
			github.WithAppHTTPClient(srv.Client()),
			github.WithAppClock(func() time.Time { return now }),
		)
		if err != nil {
			t.Fatalf("NewAppTokenProvider(): %v", err)
		}

		if _, err := provider.GetToken("acme"); !errors.Is(err, forge.ErrPermanentAuth) {
			t.Fatalf("GetToken(401) err = %v, want forge.ErrPermanentAuth", err)
		}
		if _, err := provider.GetToken("acme"); !errors.Is(err, forge.ErrPermanentAuth) {
			t.Fatalf("second GetToken(401) err = %v, want forge.ErrPermanentAuth", err)
		}
		if got := discoveryCalls.Load(); got != 2 {
			t.Fatalf("discoveryCalls after 401 invalidation = %d, want 2", got)
		}
	})

	t.Run("429 and rate-limited 403 return ErrRateLimited", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if status == http.StatusForbidden {
					w.Header().Set("X-RateLimit-Remaining", "0")
				} else {
					w.Header().Set("Retry-After", "60")
				}
				w.WriteHeader(status)
			}))
			provider, err := github.NewAppTokenProvider(
				42,
				func() ([]byte, error) { return append([]byte(nil), pkcs1PEM...), nil },
				github.WithAppBaseURL(srv.URL),
				github.WithAppHTTPClient(srv.Client()),
				github.WithAppInstallations(map[string]int64{"acme": 500}),
			)
			if err != nil {
				srv.Close()
				t.Fatalf("NewAppTokenProvider(): %v", err)
			}
			_, err = provider.GetToken("acme")
			srv.Close()
			if !errors.Is(err, forge.ErrRateLimited) {
				t.Fatalf("status %d: err = %v, want forge.ErrRateLimited", status, err)
			}
		}
	})
}

func TestAppValidator(t *testing.T) {
	key, pkcs1PEM, _ := generateTestRSAKey(t, 2048)

	t.Run("200 returns app slug and verifies JWT", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/app" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			authHdr := r.Header.Get("Authorization")
			verifyTestRS256JWT(t, strings.TrimPrefix(authHdr, "Bearer "), &key.PublicKey)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"slug":"my-ci-app","name":"My CI App"}`))
		}))
		defer srv.Close()

		var v forge.CredentialValidator = github.NewAppValidator(
			99,
			srv.URL,
			github.WithAppValidatorHTTPClient(srv.Client()),
		)
		slug, expiry, err := v.Validate(context.Background(), pkcs1PEM)
		if err != nil {
			t.Fatalf("Validate(): %v", err)
		}
		if slug != "my-ci-app" || expiry != "" {
			t.Fatalf("Validate() = (%q, %q), want (my-ci-app, \"\")", slug, expiry)
		}
	})

	t.Run("200 falls back to app name when slug is empty", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"My CI App"}`))
		}))
		defer srv.Close()

		v := github.NewAppValidator(99, srv.URL, github.WithAppValidatorHTTPClient(srv.Client()))
		name, _, err := v.Validate(context.Background(), pkcs1PEM)
		if err != nil || name != "My CI App" {
			t.Fatalf("Validate() = (%q, %v), want (My CI App, nil)", name, err)
		}
	})

	t.Run("401 returns ErrPermanentAuth", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		v := github.NewAppValidator(99, srv.URL, github.WithAppValidatorHTTPClient(srv.Client()))
		if _, _, err := v.Validate(context.Background(), pkcs1PEM); !errors.Is(err, forge.ErrPermanentAuth) {
			t.Fatalf("Validate(401) err = %v, want forge.ErrPermanentAuth", err)
		}
	})

	t.Run("429 and rate-limited 403 return ErrRateLimited", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if status == http.StatusForbidden {
					w.Header().Set("Retry-After", "30")
				}
				w.WriteHeader(status)
			}))
			v := github.NewAppValidator(99, srv.URL, github.WithAppValidatorHTTPClient(srv.Client()))
			_, _, err := v.Validate(context.Background(), pkcs1PEM)
			srv.Close()
			if !errors.Is(err, forge.ErrRateLimited) {
				t.Fatalf("Validate(%d) err = %v, want forge.ErrRateLimited", status, err)
			}
		}
	})

	t.Run("invalid PEM fails with ErrPermanentAuth before HTTP call", func(t *testing.T) {
		var called atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called.Store(true)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		v := github.NewAppValidator(99, srv.URL, github.WithAppValidatorHTTPClient(srv.Client()))
		if _, _, err := v.Validate(context.Background(), []byte("not-a-key")); !errors.Is(err, forge.ErrPermanentAuth) {
			t.Fatalf("Validate(invalid PEM) err = %v, want forge.ErrPermanentAuth", err)
		}
		if called.Load() {
			t.Fatal("HTTP server was called despite invalid PEM")
		}
	})
}

func TestAppTokenProviderGetGitReadTokenPermissions(t *testing.T) {
	var _ auth.GitReadTokenProvider = (*github.AppTokenProvider)(nil)

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("allows contents read, normalized uppercase contents write, and legacy omission", func(t *testing.T) {
		cases := []struct {
			name  string
			perms string
		}{
			{name: "contents read", perms: `{"contents":"read","metadata":"read"}`},
			{name: "uppercase CONTENTS WRITE", perms: `{"CONTENTS":"WRITE","metadata":"read"}`},
			{name: "legacy response omits permissions", perms: ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					exp := now.Add(time.Hour).Format(time.RFC3339)
					if tc.perms == "" {
						_, _ = fmt.Fprintf(w, `{"token":"tok-ok","expires_at":%q}`, exp)
						return
					}
					_, _ = fmt.Fprintf(w, `{"token":"tok-ok","expires_at":%q,"permissions":%s}`, exp, tc.perms)
				}))
				defer srv.Close()

				p, err := github.NewAppTokenProvider(
					42,
					func() ([]byte, error) { return append([]byte(nil), pkcs1PEM...), nil },
					github.WithAppBaseURL(srv.URL),
					github.WithAppHTTPClient(srv.Client()),
					github.WithAppClock(func() time.Time { return now }),
					github.WithAppInstallations(map[string]int64{"acme": 500}),
				)
				if err != nil {
					t.Fatalf("NewAppTokenProvider(): %v", err)
				}
				tok, err := p.GetGitReadToken("acme", "widget")
				if err != nil || tok != "tok-ok" {
					t.Fatalf("GetGitReadToken(acme, widget) = (%q, %v), want (tok-ok, nil)", tok, err)
				}
			})
		}
	})

	t.Run("rejects missing or none contents permission with wrapped sentinel and remediation", func(t *testing.T) {
		cases := []struct {
			name  string
			perms string
		}{
			{name: "missing contents", perms: `{"administration":"write","actions":"read","metadata":"read"}`},
			{name: "contents none", perms: `{"contents":"none","metadata":"read"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var mintCount atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mintCount.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					exp := now.Add(time.Hour).Format(time.RFC3339)
					_, _ = fmt.Fprintf(w, `{"token":"tok-no-contents","expires_at":%q,"permissions":%s}`, exp, tc.perms)
				}))
				defer srv.Close()

				p, err := github.NewAppTokenProvider(
					4242,
					func() ([]byte, error) { return append([]byte(nil), pkcs1PEM...), nil },
					github.WithAppBaseURL(srv.URL),
					github.WithAppHTTPClient(srv.Client()),
					github.WithAppClock(func() time.Time { return now }),
					github.WithAppInstallations(map[string]int64{"acme": 500}),
				)
				if err != nil {
					t.Fatalf("NewAppTokenProvider(): %v", err)
				}

				if tok, err := p.GetToken("acme"); err != nil || tok != "tok-no-contents" {
					t.Fatalf("GetToken(acme) = (%q, %v), want (tok-no-contents, nil)", tok, err)
				}
				_, err = p.GetGitReadToken("acme", "widget")
				if !errors.Is(err, auth.ErrGitReadPermissionMissing) {
					t.Fatalf("GetGitReadToken err = %v, want auth.ErrGitReadPermissionMissing", err)
				}
				if got := mintCount.Load(); got != 1 {
					t.Fatalf("mintCount = %d, want 1 (cached permissions should be reused)", got)
				}
				msg := err.Error()
				for _, want := range []string{"4242", "acme", "metadata"} {
					if !strings.Contains(msg, want) {
						t.Fatalf("error message %q missing %q", msg, want)
					}
				}
			})
		}
	})
}
