package gitmirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMirrorSyncFailsClosedWithoutRemoteURLBuilder(t *testing.T) {
	m := New(t.TempDir())
	err := m.Sync(context.Background(), "acme", "app", "tok")
	if err == nil {
		t.Fatal("Sync without remote URL builder succeeded, want error")
	}
}

func TestMirrorSyncRejectsEmptyOrInvalidRemoteURL(t *testing.T) {
	mEmpty := New(t.TempDir(), WithRemoteURL(func(string, string) string {
		return "   "
	}))
	if err := mEmpty.Sync(context.Background(), "acme", "app", "tok"); err == nil {
		t.Fatal("Sync with empty remote URL succeeded, want error")
	}

	mNoHost := New(t.TempDir(), WithRemoteURL(func(string, string) string {
		return "/local/path/repo.git"
	}))
	if err := mNoHost.Sync(context.Background(), "acme", "app", "tok"); err == nil {
		t.Fatal("Sync with scheme-less remote URL succeeded, want error")
	}
}

func TestHardenedGitEnvOmitsAuthHeaderWhenRemoteHostEmpty(t *testing.T) {
	env := HardenedGitEnv([]string{"PATH=/usr/bin"}, "", "secret-tok", false)
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "extraheader") {
		t.Fatalf("HardenedGitEnv with empty remoteHost must not inject extraheader:\n%s", joined)
	}
	if !strings.Contains(joined, "GIT_CONFIG_COUNT=4") {
		t.Fatalf("expected 4 security config entries without auth header:\n%s", joined)
	}
}

func TestMirrorSyncWrapsRepoNotFoundOrUnauthorizedWithoutLeakingToken(t *testing.T) {
	const secretToken = "synthetic-secret-token-987654"
	cases := []struct {
		name      string
		output    string
		wantMatch bool
	}{
		{name: "repository not found", output: "remote: Repository not found.", wantMatch: true},
		{name: "authentication failed", output: "fatal: Authentication failed for 'https://example.invalid/acme/app.git/'", wantMatch: true},
		{name: "could not read username", output: "fatal: could not read Username for 'https://example.invalid': No such device or address", wantMatch: true},
		{name: "generic network failure", output: "fatal: unable to access: Operation timed out", wantMatch: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			fakeGit := filepath.Join(binDir, "fake-git.sh")
			script := "#!/bin/sh\nif [ \"$1\" = \"init\" ]; then mkdir -p \"$3\" && : > \"$3/HEAD\"; exit 0; fi\necho \"" + tc.output + "\" >&2\nexit 128\n"
			if err := os.WriteFile(fakeGit, []byte(script), 0o700); err != nil {
				t.Fatalf("write fake git: %v", err)
			}

			m := New(filepath.Join(t.TempDir(), "mirrors"), WithRemoteURL(func(owner, repo string) string {
				return "https://example.invalid/" + owner + "/" + repo + ".git"
			}))
			m.GitBin = fakeGit

			err := m.Sync(context.Background(), "acme", "app", secretToken)
			if err == nil {
				t.Fatal("Sync() = nil, want error")
			}
			if strings.Contains(err.Error(), secretToken) {
				t.Fatalf("Sync() error leaked token: %v", err)
			}
			if got := errors.Is(err, ErrRepoNotFoundOrUnauthorized); got != tc.wantMatch {
				t.Fatalf("errors.Is(err, ErrRepoNotFoundOrUnauthorized) = %v, want %v (err=%v)", got, tc.wantMatch, err)
			}
		})
	}
}
