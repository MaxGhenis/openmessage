//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package importer

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func openSignalImportLockFile(lockPath string) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if linfo, lerr := os.Lstat(lockPath); lerr == nil && (!linfo.Mode().IsRegular() || !isOwnedLockFileFn(linfo)) {
			return nil, fmt.Errorf("%w: Signal import lock path %s is not a regular file owned by current user", errSignalLockNotOwned, lockPath)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || !isOwnedLockFileFn(info) {
		_ = f.Close()
		return nil, fmt.Errorf("%w: Signal import lock path %s is not a regular file owned by current user", errSignalLockNotOwned, lockPath)
	}
	return f, nil
}

func tryLockSignalImportFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return errSignalImportLockBusy
		}
		return err
	}
	return nil
}

func unlockSignalImportFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
