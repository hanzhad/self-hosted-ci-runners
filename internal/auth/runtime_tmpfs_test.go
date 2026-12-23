package auth

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyRuntimeTmpfsRejectsSymlinkAndNonDir(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatalf("mkdir real: %v", err)
	}
	linkPath := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := VerifyRuntimeTmpfs(linkPath, uint32(os.Geteuid()), uint32(os.Getegid())); !errors.Is(err, ErrSymlink) {
		t.Fatalf("VerifyRuntimeTmpfs(symlink) err = %v, want ErrSymlink", err)
	}

	filePath := filepath.Join(base, "regular-file")
	if err := os.WriteFile(filePath, []byte("x"), 0o755); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if err := VerifyRuntimeTmpfs(filePath, uint32(os.Geteuid()), uint32(os.Getegid())); err == nil {
		t.Fatal("VerifyRuntimeTmpfs(regular file) succeeded, want error")
	}
}

func TestVerifyRuntimeTmpfsRejectsBadPermissionsAndOwnership(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "run-ci-runners")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod 0700: %v", err)
	}
	if err := VerifyRuntimeTmpfs(dir, uint32(os.Geteuid()), uint32(os.Getegid())); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("VerifyRuntimeTmpfs(0700) err = %v, want ErrBadPermissions", err)
	}

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatalf("chmod 0777: %v", err)
	}
	if err := VerifyRuntimeTmpfs(dir, uint32(os.Geteuid()), uint32(os.Getegid())); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("VerifyRuntimeTmpfs(0777) err = %v, want ErrBadPermissions", err)
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod 0755: %v", err)
	}
	wrongUID := uint32(os.Geteuid()) + 1
	if err := VerifyRuntimeTmpfs(dir, wrongUID, uint32(os.Getegid())); !errors.Is(err, ErrBadOwnership) {
		t.Fatalf("VerifyRuntimeTmpfs(wrong uid) err = %v, want ErrBadOwnership", err)
	}
	wrongGID := uint32(os.Getegid()) + 1
	if err := VerifyRuntimeTmpfs(dir, uint32(os.Geteuid()), wrongGID); !errors.Is(err, ErrBadOwnership) {
		t.Fatalf("VerifyRuntimeTmpfs(wrong gid) err = %v, want ErrBadOwnership", err)
	}
}

func TestVerifyRuntimeTmpfsChecksTmpfsBacking(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "run-ci-runners")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod 0755: %v", err)
	}
	err := VerifyRuntimeTmpfs(dir, uint32(os.Geteuid()), uint32(os.Getegid()))
	if tmpfsErr := defaultTmpfsChecker(dir); tmpfsErr != nil {
		if !errors.Is(err, ErrNotTmpfs) {
			t.Fatalf("VerifyRuntimeTmpfs(non-tmpfs) err = %v, want ErrNotTmpfs", err)
		}
	} else if err != nil {
		t.Fatalf("VerifyRuntimeTmpfs(valid tmpfs) unexpected err = %v", err)
	}
}

func TestErrBadOwnershipScopedToPATStoreAndNotAPIToken(t *testing.T) {
	if !errors.Is(ErrBadOwnership, ErrBadOwnership) {
		t.Fatal("ErrBadOwnership must be a non-nil sentinel error")
	}

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "api.token")
	raw := strings.Repeat("a", apiTokenHexLen)
	if err := os.WriteFile(tokenPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write api.token: %v", err)
	}
	tok, err := LoadAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadAPIToken failed: %v", err)
	}
	if errors.Is(err, ErrBadOwnership) {
		t.Fatal("LoadAPIToken must not fail with ErrBadOwnership")
	}
	if tok.Value() != raw {
		t.Fatalf("LoadAPIToken value mismatch: got len %d, want %d", len(tok.Value()), len(raw))
	}
}

type runtimeStubTokenProvider struct {
	getTokenFn   func(owner string) (string, error)
	listOwnersFn func() ([]OwnerTokenMeta, error)
}

func (s runtimeStubTokenProvider) GetToken(owner string) (string, error) {
	return s.getTokenFn(owner)
}

func (s runtimeStubTokenProvider) ListOwners() ([]OwnerTokenMeta, error) {
	return s.listOwnersFn()
}

func TestCompositeTokenProviderErrBadOwnershipIsFatal(t *testing.T) {
	if !isFatalTokenProviderError(ErrBadOwnership) {
		t.Fatal("isFatalTokenProviderError(ErrBadOwnership) = false, want true")
	}
	if !isFatalTokenProviderError(fmt.Errorf("pat dir: %w", ErrBadOwnership)) {
		t.Fatal("isFatalTokenProviderError(wrapped ErrBadOwnership) = false, want true")
	}

	fallbackCalled := false
	cp := NewCompositeTokenProvider(
		runtimeStubTokenProvider{
			getTokenFn: func(string) (string, error) {
				return "", fmt.Errorf("pat owner: %w", ErrBadOwnership)
			},
			listOwnersFn: func() ([]OwnerTokenMeta, error) {
				return nil, fmt.Errorf("pat dir: %w", ErrBadOwnership)
			},
		},
		runtimeStubTokenProvider{
			getTokenFn: func(string) (string, error) {
				fallbackCalled = true
				return "fallback-token", nil
			},
			listOwnersFn: func() ([]OwnerTokenMeta, error) {
				fallbackCalled = true
				return []OwnerTokenMeta{{Owner: "alpha"}}, nil
			},
		},
	)

	if _, err := cp.GetToken("alpha"); !errors.Is(err, ErrBadOwnership) {
		t.Fatalf("GetToken err = %v, want ErrBadOwnership", err)
	}
	if fallbackCalled {
		t.Fatal("GetToken fell back to secondary provider on ErrBadOwnership")
	}

	if _, err := cp.ListOwners(); !errors.Is(err, ErrBadOwnership) {
		t.Fatalf("ListOwners err = %v, want ErrBadOwnership", err)
	}
	if fallbackCalled {
		t.Fatal("ListOwners fell back to secondary provider on ErrBadOwnership")
	}
}

func TestPATStoreDeleteAndLock(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")
	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))

	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "2027-01-01"); err != nil {
		t.Fatalf("Set(alpha): %v", err)
	}
	if err := store.Set("beta", "synthetic-pat-beta-0002", "2027-02-02"); err != nil {
		t.Fatalf("Set(beta): %v", err)
	}

	if err := store.Delete("../invalid"); !errors.Is(err, ErrInvalidOwner) {
		t.Fatalf("Delete(invalid) err = %v, want ErrInvalidOwner", err)
	}
	if err := store.Delete("Alpha"); err != nil {
		t.Fatalf("Delete(Alpha) failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(patDir, "alpha")); !os.IsNotExist(err) {
		t.Fatalf("alpha token file still exists after Delete: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(patDir, "alpha.expiry")); !os.IsNotExist(err) {
		t.Fatalf("alpha expiry file still exists after Delete: %v", err)
	}
	if _, err := store.GetToken("alpha"); err == nil {
		t.Fatal("GetToken(alpha) succeeded after Delete, want error")
	}
	if got, err := store.GetToken("beta"); err != nil || got != "synthetic-pat-beta-0002" {
		t.Fatalf("GetToken(beta) = (%q, %v), want preserved token", got, err)
	}

	if err := store.Delete("missing"); err != nil {
		t.Fatalf("Delete(missing) err = %v, want nil", err)
	}

	if err := store.Lock(); err != nil {
		t.Fatalf("Lock failed: %v", err)
	}
	owners, err := store.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners after Lock: %v", err)
	}
	if len(owners) != 0 {
		t.Fatalf("ListOwners after Lock = %+v, want empty", owners)
	}
	if _, err := os.Lstat(filepath.Join(patDir, "beta")); !os.IsNotExist(err) {
		t.Fatalf("beta token file still exists after Lock: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(patDir, "beta.expiry")); !os.IsNotExist(err) {
		t.Fatalf("beta expiry file still exists after Lock: %v", err)
	}

	if err := store.Lock(); err != nil {
		t.Fatalf("second Lock on empty dir failed: %v", err)
	}
}

func TestPATStoreDeleteAndLockVerifyReadDirBeforeRemoval(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")
	allow := true
	store := NewPATStore(patDir, WithTmpfsChecker(func(_ string) error {
		if !allow {
			return fmt.Errorf("%w: injected failure", ErrNotTmpfs)
		}
		return nil
	}))

	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "2027-01-01"); err != nil {
		t.Fatalf("Set(alpha): %v", err)
	}

	allow = false
	if err := store.Delete("alpha"); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("Delete without tmpfs err = %v, want ErrNotTmpfs", err)
	}
	if err := store.Lock(); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("Lock without tmpfs err = %v, want ErrNotTmpfs", err)
	}

	allow = true
	if got, err := store.GetToken("alpha"); err != nil || got != "synthetic-pat-alpha-0001" {
		t.Fatalf("alpha token was removed despite verifyReadDir failure: (%q, %v)", got, err)
	}
}

func TestPATStoreLockPreservesSecretsDir(t *testing.T) {
	runDir := t.TempDir()
	patStore := NewPATStore(filepath.Join(runDir, "pat.d"), WithTmpfsChecker(okTmpfs))
	secretStore := NewSecretStore(filepath.Join(runDir, "secrets.d"), WithSecretTmpfsChecker(okTmpfs))

	pemPayload := []byte("synthetic-github-app-key-material")
	if err := patStore.Set("octo", "synthetic-pat-octo-0001", "2027-01-01"); err != nil {
		t.Fatalf("patStore.Set: %v", err)
	}
	if err := secretStore.Set("github-app", "12345.pem", pemPayload); err != nil {
		t.Fatalf("secretStore.Set: %v", err)
	}

	if err := patStore.Lock(); err != nil {
		t.Fatalf("patStore.Lock: %v", err)
	}
	owners, err := patStore.ListOwners()
	if err != nil {
		t.Fatalf("patStore.ListOwners: %v", err)
	}
	if len(owners) != 0 {
		t.Fatalf("expected pat.d empty after Lock, got %+v", owners)
	}

	gotSecret, err := secretStore.Get("github-app", "12345.pem")
	if err != nil {
		t.Fatalf("secretStore.Get after patStore.Lock failed: %v", err)
	}
	if !bytes.Equal(gotSecret, pemPayload) {
		t.Fatalf("secrets.d payload changed after patStore.Lock")
	}
}
