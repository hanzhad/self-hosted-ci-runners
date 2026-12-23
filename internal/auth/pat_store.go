package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

const (
	// TmpfsMagic is the Linux statfs filesystem type magic for tmpfs.
	TmpfsMagic = 0x01021994

	patDirMode  os.FileMode = 0o700
	patFileMode os.FileMode = 0o600
)

var (
	// ErrInvalidOwner indicates an owner name failed GitHub owner syntax validation.
	ErrInvalidOwner = errors.New("invalid owner name")
	// ErrNotTmpfs indicates a PAT directory is not backed by tmpfs.
	ErrNotTmpfs = errors.New("path is not backed by tmpfs")
	// ErrSymlink indicates an unexpected symbolic link was encountered.
	ErrSymlink = errors.New("symbolic links are not permitted")
	// ErrBadPermissions indicates a directory or file has unsafe permissions.
	ErrBadPermissions = errors.New("unsafe file permissions")
	// ErrBadOwnership indicates a directory or file has unexpected ownership.
	ErrBadOwnership = errors.New("unexpected file ownership")
)

// OwnerTokenMeta describes a stored owner PAT without exposing the token value.
type OwnerTokenMeta struct {
	Owner   string  `json:"owner"`
	Expires *string `json:"expires"`
}

// TokenProvider supplies per-owner GitHub tokens and redacted owner metadata.
type TokenProvider interface {
	GetToken(owner string) (string, error)
	ListOwners() ([]OwnerTokenMeta, error)
}

// TmpfsChecker verifies whether path resides on a tmpfs filesystem.
type TmpfsChecker func(path string) error

// PATStoreOption configures optional behavior on PATStore.
type PATStoreOption func(*PATStore)

// WithTmpfsChecker overrides the tmpfs verification function (intended for non-root tests).
func WithTmpfsChecker(fn TmpfsChecker) PATStoreOption {
	return func(s *PATStore) {
		if fn != nil {
			s.tmpfsChecker = fn
		}
	}
}

// PATStore manages per-owner GitHub PAT files in a tmpfs-backed pat.d directory.
type PATStore struct {
	baseDir      string
	patDir       string
	tmpfsChecker TmpfsChecker
}

// NewPATStore creates a PATStore rooted at patDir (typically /run/ci-runners/pat.d).
func NewPATStore(patDir string, opts ...PATStoreOption) *PATStore {
	cleanPatDir := filepath.Clean(patDir)
	s := &PATStore{
		baseDir:      filepath.Dir(cleanPatDir),
		patDir:       cleanPatDir,
		tmpfsChecker: defaultTmpfsChecker,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// NormalizeOwner validates owner against GitHub owner syntax and returns its lowercase key.
func NormalizeOwner(owner string) (string, error) {
	norm, err := config.NormalizeOwner(owner)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidOwner, err)
	}
	return norm, nil
}

// Set validates and atomically writes the PAT and expiry metadata for owner.
func (s *PATStore) Set(owner, token, expires string) error {
	normOwner, err := NormalizeOwner(owner)
	if err != nil {
		return err
	}

	trimmedToken := strings.TrimSpace(token)
	if trimmedToken == "" {
		return errors.New("token must not be empty")
	}

	expiryContent, err := normalizeExpiryInput(expires)
	if err != nil {
		return err
	}

	if err := s.ensureWriteDir(); err != nil {
		return err
	}

	tokenPath := filepath.Join(s.patDir, normOwner)
	expiryPath := filepath.Join(s.patDir, normOwner+".expiry")

	if err := rejectExistingSymlinkOrDir(tokenPath); err != nil {
		return err
	}
	if err := rejectExistingSymlinkOrDir(expiryPath); err != nil {
		return err
	}

	if err := writeFileAtomic0600(s.patDir, tokenPath, []byte(trimmedToken)); err != nil {
		return fmt.Errorf("write token for owner %q: %w", normOwner, err)
	}
	if err := writeFileAtomic0600(s.patDir, expiryPath, []byte(expiryContent)); err != nil {
		return fmt.Errorf("write expiry for owner %q: %w", normOwner, err)
	}
	return nil
}

// GetToken verifies directory/file safety and tmpfs backing, then returns owner's PAT.
func (s *PATStore) GetToken(owner string) (string, error) {
	normOwner, err := NormalizeOwner(owner)
	if err != nil {
		return "", err
	}

	if err := s.verifyReadDir(); err != nil {
		return "", err
	}

	tokenPath := filepath.Join(s.patDir, normOwner)
	if err := verifyPATFile0600(tokenPath); err != nil {
		return "", fmt.Errorf("token for owner %q: %w", normOwner, err)
	}

	data, err := readFileNoFollow(tokenPath)
	if err != nil {
		return "", fmt.Errorf("read token for owner %q: %w", normOwner, err)
	}

	val := strings.TrimRight(string(data), "\r\n")
	if strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("token for owner %q is empty", normOwner)
	}
	return val, nil
}

// ListOwners verifies directory safety and tmpfs backing, then returns redacted owner metadata.
func (s *PATStore) ListOwners() ([]OwnerTokenMeta, error) {
	if err := s.verifyReadDir(); err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(s.patDir)
	if err != nil {
		return nil, fmt.Errorf("read pat dir: %w", err)
	}

	owners := make([]OwnerTokenMeta, 0)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".expiry") {
			continue
		}
		normOwner, err := NormalizeOwner(name)
		if err != nil || normOwner != name {
			continue
		}

		tokenPath := filepath.Join(s.patDir, name)
		if err := verifyPATFile0600(tokenPath); err != nil {
			return nil, fmt.Errorf("token file %q: %w", name, err)
		}

		exp, err := readExpiryFile(filepath.Join(s.patDir, name+".expiry"))
		if err != nil {
			return nil, fmt.Errorf("expiry file for %q: %w", name, err)
		}

		owners = append(owners, OwnerTokenMeta{
			Owner:   name,
			Expires: exp,
		})
	}

	sort.Slice(owners, func(i, j int) bool {
		return owners[i].Owner < owners[j].Owner
	})
	return owners, nil
}

func (s *PATStore) verifyBaseDir() error {
	info, err := os.Lstat(s.baseDir)
	if err != nil {
		return fmt.Errorf("stat base dir %q: %w", s.baseDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("base dir %q: %w", s.baseDir, ErrSymlink)
	}
	if !info.IsDir() {
		return fmt.Errorf("base dir %q is not a directory", s.baseDir)
	}
	return nil
}

func (s *PATStore) ensureWriteDir() error {
	if err := s.verifyBaseDir(); err != nil {
		return err
	}
	if err := s.tmpfsChecker(s.baseDir); err != nil {
		return err
	}

	info, err := os.Lstat(s.patDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("stat pat dir %q: %w", s.patDir, err)
		}
		if mkErr := os.Mkdir(s.patDir, patDirMode); mkErr != nil && !os.IsExist(mkErr) {
			return fmt.Errorf("create pat dir %q: %w", s.patDir, mkErr)
		}
		if chErr := os.Chmod(s.patDir, patDirMode); chErr != nil {
			return fmt.Errorf("chmod pat dir %q: %w", s.patDir, chErr)
		}
		info, err = os.Lstat(s.patDir)
		if err != nil {
			return fmt.Errorf("stat pat dir %q: %w", s.patDir, err)
		}
	}

	if err := verifyPATDirInfo(s.patDir, info); err != nil {
		return err
	}
	return s.tmpfsChecker(s.patDir)
}

func (s *PATStore) verifyReadDir() error {
	if err := s.verifyBaseDir(); err != nil {
		return err
	}
	info, err := os.Lstat(s.patDir)
	if err != nil {
		return fmt.Errorf("stat pat dir %q: %w", s.patDir, err)
	}
	if err := verifyPATDirInfo(s.patDir, info); err != nil {
		return err
	}
	return s.tmpfsChecker(s.patDir)
}

// VerifyRuntimeTmpfs verifies that path is a non-symlink directory with mode 0755,
// exact ownership wantUID:wantGID, and is backed by tmpfs.
func VerifyRuntimeTmpfs(path string, wantUID, wantGID uint32) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("stat runtime dir %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("runtime dir %q: %w", path, ErrSymlink)
	}
	if !info.IsDir() {
		return fmt.Errorf("runtime dir %q is not a directory", path)
	}
	if err := checkFileMode(info, 0o755); err != nil {
		return fmt.Errorf("runtime dir %q: %w", path, err)
	}
	if err := checkFileOwnership(info, wantUID, wantGID); err != nil {
		return fmt.Errorf("runtime dir %q: %w", path, err)
	}
	return defaultTmpfsChecker(path)
}

// Delete verifies directory safety and tmpfs backing, then scrubs and removes
// owner PAT and expiry files. Missing files are treated as already deleted.
func (s *PATStore) Delete(owner string) error {
	normOwner, err := NormalizeOwner(owner)
	if err != nil {
		return err
	}
	if err := s.verifyReadDir(); err != nil {
		return err
	}
	if err := scrubAndRemovePATFile(filepath.Join(s.patDir, normOwner)); err != nil {
		return fmt.Errorf("delete token for owner %q: %w", normOwner, err)
	}
	if err := scrubAndRemovePATFile(filepath.Join(s.patDir, normOwner+".expiry")); err != nil {
		return fmt.Errorf("delete expiry for owner %q: %w", normOwner, err)
	}
	return nil
}

// Lock verifies directory safety and tmpfs backing, then scrubs and removes
// all PAT files inside pat.d without touching sibling directories such as secrets.d.
func (s *PATStore) Lock() error {
	if err := s.verifyReadDir(); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.patDir)
	if err != nil {
		return fmt.Errorf("read pat dir: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		p := filepath.Join(s.patDir, entry.Name())
		if err := scrubAndRemovePATFile(p); err != nil {
			return fmt.Errorf("remove pat entry %q: %w", entry.Name(), err)
		}
	}
	return nil
}

func scrubAndRemovePATFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ErrSymlink
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if err := checkFileOwnerEUID(info); err != nil {
		return err
	}
	if err := scrubFileNoFollow(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func verifyPATDirInfo(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("pat dir %q: %w", path, ErrSymlink)
	}
	if !info.IsDir() {
		return fmt.Errorf("pat dir %q is not a directory", path)
	}
	if err := checkFileMode(info, patDirMode); err != nil {
		return fmt.Errorf("pat dir %q: %w", path, err)
	}
	if err := checkFileOwnerEUID(info); err != nil {
		return fmt.Errorf("pat dir %q: %w", path, err)
	}
	return nil
}

func verifyRegularFile0600(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ErrSymlink
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return checkFileMode(info, patFileMode)
}

func verifyPATFile0600(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ErrSymlink
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if err := checkFileMode(info, patFileMode); err != nil {
		return err
	}
	return checkFileOwnerEUID(info)
}

func rejectExistingSymlinkOrDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q: %w", filepath.Base(path), ErrSymlink)
	}
	if info.IsDir() {
		return fmt.Errorf("%q is a directory", filepath.Base(path))
	}
	return nil
}

func readExpiryFile(path string) (*string, error) {
	if err := verifyPATFile0600(path); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	data, err := readFileNoFollow(path)
	if err != nil {
		return nil, err
	}
	val := strings.TrimSpace(string(data))
	if val == "" || strings.EqualFold(val, "unknown") {
		return nil, nil
	}
	return &val, nil
}

func normalizeExpiryInput(expires string) (string, error) {
	trimmed := strings.TrimSpace(expires)
	if trimmed == "" || strings.EqualFold(trimmed, "unknown") {
		return "unknown", nil
	}
	if _, err := time.Parse("2006-01-02", trimmed); err != nil {
		return "", fmt.Errorf("invalid expiry date %q: expected YYYY-MM-DD or unknown", trimmed)
	}
	return trimmed, nil
}

func writeFileAtomic0600(dir, targetPath string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(patFileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
