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

// setUmask is a no-op on Windows, which has no umask. The data directory is
// created under the user's profile, which other users cannot read by default.
func setUmask(int) int { return 0 }

// openInstanceLockFile refuses to open a lock path that is a symlink or
// reparse point, matching the O_NOFOLLOW behavior on Unix.
func openInstanceLockFile(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("lock path is a symlink")}
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}

func hardLinkCount(info os.FileInfo) uint64 {
	// os.FileInfo on Windows does not expose the link count; os.SameFile
	// checks in the caller still guard against aliasing a database file.
	return 1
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
