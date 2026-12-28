//go:build windows

package cmd

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// errLockWouldBlock reports that another process already holds the lock.
var errLockWouldBlock = errors.New("lock held by another process")

// Windows uses the directory's ACL for access control. A custom data
// directory can inherit different permissions from the user's profile.
func setUmask(int) int { return 0 }

// Open the final component itself, including when another process changes
// the directory entry before the open. Do not truncate until it is checked.
func openInstanceLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0o600)
}

func instanceLockLinkCount(file *os.File, _ os.FileInfo) (uint64, error) {
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &data); err != nil {
		return 0, &os.PathError{Op: "inspect lock", Path: file.Name(), Err: err}
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return 0, &os.PathError{Op: "inspect lock", Path: file.Name(), Err: errors.New("lock file is a reparse point")}
	}
	return uint64(data.NumberOfLinks), nil
}

func lockFileExclusive(file *os.File) error {
	ol := new(windows.Overlapped)
	err := windows.LockFileEx(windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return errLockWouldBlock
	}
	return err
}

func unlockFile(file *os.File) error {
	ol := new(windows.Overlapped)
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, ol)
}

func filesystemAvailableBytes(path string) (uint64, error) {
	dir, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return 0, err
	}
	return free, nil
}
