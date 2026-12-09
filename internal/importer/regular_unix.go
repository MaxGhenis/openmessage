//go:build unix

package importer

import (
	"fmt"
	"math"
	"os"
	"syscall"
)

// tempDirAvailableBytes returns unprivileged available bytes on dir's filesystem.
func tempDirAvailableBytes(dir string) (uint64, bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false, err
	}
	if st.Bsize <= 0 || st.Bavail == 0 {
		return 0, true, nil
	}
	bsize := uint64(st.Bsize)
	bavail := uint64(st.Bavail)
	if bavail > math.MaxUint64/bsize {
		return math.MaxUint64, true, nil
	}
	return bavail * bsize, true, nil
}

// openRegularFile opens path non-blockingly so FIFOs and blocking devices fail
// immediately, and verifies via fstat that the descriptor is a regular file.
func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("expected regular file for %s, got mode %s", path, info.Mode())
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		_ = f.Close()
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return f, info, nil
}
