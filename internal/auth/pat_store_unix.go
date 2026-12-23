//go:build unix

package auth

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

func checkFileMode(info os.FileInfo, want os.FileMode) error {
	got := info.Mode().Perm()
	if got != want {
		return fmt.Errorf("%w: got %04o, want %04o", ErrBadPermissions, got, want)
	}
	return nil
}

func readFileNoFollow(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, ErrSymlink
		}
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if err := checkFileMode(info, patFileMode); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, 64*1024))
}

func scrubFileNoFollow(path string) error {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return ErrSymlink
		}
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	return scrubOpenFile(f)
}

func checkFileOwnership(info os.FileInfo, wantUID, wantGID uint32) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: unable to inspect file ownership", ErrBadOwnership)
	}
	if st.Uid != wantUID || st.Gid != wantGID {
		return fmt.Errorf("%w: got %d:%d, want %d:%d", ErrBadOwnership, st.Uid, st.Gid, wantUID, wantGID)
	}
	return nil
}

var currentEUID = func() uint32 { return uint32(os.Geteuid()) }

func checkFileOwnerEUID(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: unable to inspect file ownership", ErrBadOwnership)
	}
	wantUID := currentEUID()
	if st.Uid != wantUID {
		return fmt.Errorf("%w: got uid %d, want %d", ErrBadOwnership, st.Uid, wantUID)
	}
	return nil
}
