package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/setup"
)

func TestCLILockAllAndSingleOwner(t *testing.T) {
	patDir := filepath.Join(t.TempDir(), "pat.d")
	okTmpfs := func(string) error { return nil }
	store := auth.NewPATStore(patDir, auth.WithTmpfsChecker(okTmpfs))

	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "2027-01-01"); err != nil {
		t.Fatalf("Set(alpha): %v", err)
	}
	if err := store.Set("beta", "synthetic-pat-beta-0002", "2027-02-02"); err != nil {
		t.Fatalf("Set(beta): %v", err)
	}

	deps := defaultCLIDeps()
	deps.defaultPATDir = patDir
	deps.tmpfsChecker = okTmpfs

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"lock", "--owner", "alpha", "--pat-dir", patDir}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("lock --owner alpha exit = %d, stderr = %s", code, stderr.String())
	}
	if _, err := store.GetToken("alpha"); err == nil {
		t.Fatal("alpha token still present after lock --owner alpha")
	}
	if got, err := store.GetToken("beta"); err != nil || got != "synthetic-pat-beta-0002" {
		t.Fatalf("beta token = (%q, %v), want preserved", got, err)
	}

	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"lock", "--pat-dir", patDir}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("lock (all) exit = %d, stderr = %s", code, stderr.String())
	}
	owners, err := store.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners: %v", err)
	}
	if len(owners) != 0 {
		t.Fatalf("ListOwners after lock = %+v, want empty", owners)
	}
}

func TestCLILockRejectsInvalidOwnerAndPositionalArgs(t *testing.T) {
	patDir := filepath.Join(t.TempDir(), "pat.d")
	deps := defaultCLIDeps()
	deps.defaultPATDir = patDir
	deps.tmpfsChecker = func(string) error { return nil }

	var stdout, stderr bytes.Buffer
	if code := runCLI([]string{"lock", "--owner", "../bad", "--pat-dir", patDir}, strings.NewReader(""), &stdout, &stderr, deps); code == 0 {
		t.Fatal("expected non-zero exit for invalid owner")
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"lock", "extra-arg"}, strings.NewReader(""), &stdout, &stderr, deps); code == 0 {
		t.Fatal("expected non-zero exit for positional argument")
	}
}

func TestCLISetupRuntimeDirFlags(t *testing.T) {
	t.Run("print-runtime-dir", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		deps := defaultCLIDeps()
		code := runCLI([]string{"setup", "--print-runtime-dir"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("setup --print-runtime-dir exit = %d, stderr = %s", code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			`run-ci\x2drunners.mount`,
			"/etc/tmpfiles.d/ci-runners.conf",
			"d /run/ci-runners 0755 65532 65532 -",
			"uid=65532,gid=65532",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("stdout missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "D /run/ci-runners") {
			t.Fatalf("stdout must never contain tmpfiles 'D' rule:\n%s", out)
		}
	})

	t.Run("mutually-exclusive-flags", func(t *testing.T) {
		deps := defaultCLIDeps()
		var stdout, stderr bytes.Buffer
		if code := runCLI([]string{"setup", "--print-runtime-dir", "--install-runtime-dir"}, strings.NewReader(""), &stdout, &stderr, deps); code == 0 {
			t.Fatal("expected non-zero exit when both --print-runtime-dir and --install-runtime-dir are set")
		}
		stdout.Reset()
		stderr.Reset()
		if code := runCLI([]string{"setup", "--json", "--print-runtime-dir"}, strings.NewReader(""), &stdout, &stderr, deps); code == 0 {
			t.Fatal("expected non-zero exit when --json is combined with --print-runtime-dir")
		}
	})

	t.Run("install-runtime-dir", func(t *testing.T) {
		called := false
		deps := defaultCLIDeps()
		deps.runtimeDirInstaller = func(context.Context, setup.RuntimeDirInstallOptions) error {
			called = true
			return nil
		}
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"setup", "--install-runtime-dir"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("setup --install-runtime-dir exit = %d, stderr = %s", code, stderr.String())
		}
		if !called {
			t.Fatal("expected runtimeDirInstaller to be invoked")
		}
	})
}
