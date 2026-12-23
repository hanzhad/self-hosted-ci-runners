//go:build unix

package auth

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyRegularFile0600AndLoadAPITokenIgnoreUIDMismatch(t *testing.T) {
	origEUID := currentEUID
	t.Cleanup(func() { currentEUID = origEUID })
	// Simulate process running as a different UID (e.g., sudo reading a 65532-owned api.token).
	currentEUID = func() uint32 { return uint32(os.Geteuid()) + 1 }

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "api.token")
	raw := strings.Repeat("b", apiTokenHexLen)
	if err := os.WriteFile(tokenPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write api.token: %v", err)
	}

	if err := verifyRegularFile0600(tokenPath); err != nil {
		t.Fatalf("verifyRegularFile0600 returned error on UID mismatch: %v", err)
	}
	tok, err := LoadAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadAPIToken returned error on UID mismatch: %v", err)
	}
	if tok.Value() != raw {
		t.Fatalf("LoadAPIToken value mismatch: got len %d, want %d", len(tok.Value()), len(raw))
	}
	if err := verifyPATFile0600(tokenPath); !errors.Is(err, ErrBadOwnership) {
		t.Fatalf("verifyPATFile0600 err = %v, want ErrBadOwnership", err)
	}
}
