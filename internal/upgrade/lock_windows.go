//go:build windows

package upgrade

import (
	"fmt"
	"syscall"
)

type Lock struct{ handle syscall.Handle }

func AcquireLock(path string) (*Lock, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, fmt.Errorf("acquire lock %s: %w", path, err)
	}
	return &Lock{handle: h}, nil
}
func (l *Lock) Release() error {
	if l == nil || l.handle == 0 || l.handle == syscall.InvalidHandle {
		return nil
	}
	h := l.handle
	l.handle = 0
	return syscall.CloseHandle(h)
}
