//go:build unix

package upgrade

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

type Lock struct{ file *os.File }

// AcquireLock opens path and takes a non-blocking exclusive flock without ever unlinking it.
func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("acquire flock %s: %w", path, err)
	}
	return &Lock{file: f}, nil
}
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
}
