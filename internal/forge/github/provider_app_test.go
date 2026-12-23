package github_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
)

type stubTokenProvider map[string]string

func (s stubTokenProvider) GetToken(owner string) (string, error) {
	if tok, ok := s[owner]; ok {
		return tok, nil
	}
	return "", auth.ErrTokenNotFound
}

func (s stubTokenProvider) ListOwners() ([]auth.OwnerTokenMeta, error) {
	out := make([]auth.OwnerTokenMeta, 0, len(s))
	for owner := range s {
		out = append(out, auth.OwnerTokenMeta{Owner: owner})
	}
	return out, nil
}

func TestProviderAppWiringAndAuthModes(t *testing.T) {
	p := github.NewProvider()

	foundApp := false
	for _, m := range p.AuthMethods() {
		if m.Name == "app" {
			foundApp = true
		}
	}
	if !foundApp {
		t.Fatal("Provider.AuthMethods() missing app auth method")
	}

	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			_, _ = w.Write([]byte(`{"slug":"wired-app"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/700/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"app-tok-700","expires_at":%q}`, now.Add(time.Hour).Format(time.RFC3339))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	slug, _, err := p.NewAppValidator(42, srv.URL, github.WithAppValidatorHTTPClient(srv.Client())).Validate(context.Background(), pkcs1PEM)
	if err != nil || slug != "wired-app" {
		t.Fatalf("Provider.NewAppValidator().Validate() = (%q, %v), want (wired-app, nil)", slug, err)
	}

	secrets := auth.NewSecretStore(filepath.Join(t.TempDir(), "secrets.d"), auth.WithSecretTmpfsChecker(func(string) error { return nil }))
	if err := secrets.Set(github.AppSecretNamespace, github.AppPrivateKeySecret, pkcs1PEM); err != nil {
		t.Fatalf("secrets.Set(): %v", err)
	}
	patFallback := stubTokenProvider{"acme": "pat-acme", "beta": "pat-beta"}
	opts := []github.AppTokenProviderOption{
		github.WithAppBaseURL(srv.URL),
		github.WithAppHTTPClient(srv.Client()),
		github.WithAppClock(func() time.Time { return now }),
	}

	t.Run("auto mode prefers App and falls back to PAT", func(t *testing.T) {
		cfg, err := config.Parse([]byte("forge:\n  github:\n    app_id: 42\n    auth_mode: auto\n    installations:\n      acme: 700\n"))
		if err != nil {
			t.Fatalf("config.Parse(): %v", err)
		}
		tp, err := p.NewTokenProvider(cfg, secrets, patFallback, opts...)
		if err != nil {
			t.Fatalf("NewTokenProvider(auto): %v", err)
		}
		if tok, err := tp.GetToken("acme"); err != nil || tok != "app-tok-700" {
			t.Fatalf("auto GetToken(acme) = (%q, %v), want (app-tok-700, nil)", tok, err)
		}
		if tok, err := tp.GetToken("beta"); err != nil || tok != "pat-beta" {
			t.Fatalf("auto GetToken(beta) = (%q, %v), want (pat-beta, nil)", tok, err)
		}
	})

	t.Run("app mode uses App only without PAT fallback", func(t *testing.T) {
		cfg, err := config.Parse([]byte("forge:\n  github:\n    app_id: 42\n    auth_mode: app\n    installations:\n      acme: 700\n"))
		if err != nil {
			t.Fatalf("config.Parse(): %v", err)
		}
		tp, err := p.NewTokenProvider(cfg, secrets, patFallback, opts...)
		if err != nil {
			t.Fatalf("NewTokenProvider(app): %v", err)
		}
		if tok, err := tp.GetToken("acme"); err != nil || tok != "app-tok-700" {
			t.Fatalf("app GetToken(acme) = (%q, %v), want (app-tok-700, nil)", tok, err)
		}
		if _, err := tp.GetToken("beta"); err == nil {
			t.Fatal("app GetToken(beta) = nil, want error without PAT fallback")
		}
	})

	t.Run("pat mode ignores App and uses PAT fallback", func(t *testing.T) {
		cfg, err := config.Parse([]byte("forge:\n  github:\n    app_id: 42\n    auth_mode: pat\n    installations:\n      acme: 700\n"))
		if err != nil {
			t.Fatalf("config.Parse(): %v", err)
		}
		tp, err := p.NewTokenProvider(cfg, secrets, patFallback, opts...)
		if err != nil {
			t.Fatalf("NewTokenProvider(pat): %v", err)
		}
		if tok, err := tp.GetToken("acme"); err != nil || tok != "pat-acme" {
			t.Fatalf("pat GetToken(acme) = (%q, %v), want (pat-acme, nil)", tok, err)
		}
	})
}

func TestProviderAppGitReadTokenFallbackOnMissingContentsPermission(t *testing.T) {
	p := github.NewProvider()
	_, pkcs1PEM, _ := generateTestRSAKey(t, 2048)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/app/installations/700/access_tokens" {
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"app-tok-no-contents","expires_at":%q,"permissions":{"administration":"write","actions":"read","metadata":"read"}}`, now.Add(time.Hour).Format(time.RFC3339))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	secrets := auth.NewSecretStore(filepath.Join(t.TempDir(), "secrets.d"), auth.WithSecretTmpfsChecker(func(string) error { return nil }))
	if err := secrets.Set(github.AppSecretNamespace, github.AppPrivateKeySecret, pkcs1PEM); err != nil {
		t.Fatalf("secrets.Set(): %v", err)
	}
	patFallback := stubTokenProvider{"acme": "pat-acme"}
	opts := []github.AppTokenProviderOption{
		github.WithAppBaseURL(srv.URL),
		github.WithAppHTTPClient(srv.Client()),
		github.WithAppClock(func() time.Time { return now }),
	}

	t.Run("auto mode falls back to unlocked PAT when App lacks contents permission", func(t *testing.T) {
		cfg, err := config.Parse([]byte("forge:\n  github:\n    app_id: 42\n    auth_mode: auto\n    installations:\n      acme: 700\n"))
		if err != nil {
			t.Fatalf("config.Parse(): %v", err)
		}
		tp, err := p.NewTokenProvider(cfg, secrets, patFallback, opts...)
		if err != nil {
			t.Fatalf("NewTokenProvider(auto): %v", err)
		}
		gitTP, ok := tp.(auth.GitReadTokenProvider)
		if !ok {
			t.Fatalf("auto TokenProvider (%T) does not implement auth.GitReadTokenProvider", tp)
		}
		if tok, err := tp.GetToken("acme"); err != nil || tok != "app-tok-no-contents" {
			t.Fatalf("auto GetToken(acme) = (%q, %v), want (app-tok-no-contents, nil)", tok, err)
		}
		if tok, err := gitTP.GetGitReadToken("acme", "widget"); err != nil || tok != "pat-acme" {
			t.Fatalf("auto GetGitReadToken(acme, widget) = (%q, %v), want (pat-acme, nil)", tok, err)
		}
	})

	t.Run("app mode fails with ErrGitReadPermissionMissing without PAT fallback", func(t *testing.T) {
		cfg, err := config.Parse([]byte("forge:\n  github:\n    app_id: 42\n    auth_mode: app\n    installations:\n      acme: 700\n"))
		if err != nil {
			t.Fatalf("config.Parse(): %v", err)
		}
		tp, err := p.NewTokenProvider(cfg, secrets, patFallback, opts...)
		if err != nil {
			t.Fatalf("NewTokenProvider(app): %v", err)
		}
		gitTP, ok := tp.(auth.GitReadTokenProvider)
		if !ok {
			t.Fatalf("app TokenProvider (%T) does not implement auth.GitReadTokenProvider", tp)
		}
		if _, err := gitTP.GetGitReadToken("acme", "widget"); !errors.Is(err, auth.ErrGitReadPermissionMissing) {
			t.Fatalf("app GetGitReadToken(acme, widget) err = %v, want auth.ErrGitReadPermissionMissing", err)
		}
	})
}
