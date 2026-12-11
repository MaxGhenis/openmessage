//go:build windows

package importer

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func openSignalImportLockFile(lockPath string) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("Signal import lock path %s is not a regular file", lockPath)
	}
	return f, nil
}

func tryLockSignalImportFile(f *os.File) error {
	var ov windows.Overlapped
	if err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ov,
	); err != nil {
		if err == windows.ERROR_LOCK_VIOLATION {
			return errSignalImportLockBusy
		}
		return err
	}
	return nil
}

func unlockSignalImportFile(f *os.File) error {
	var ov windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ov)
}
