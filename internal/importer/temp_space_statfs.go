//go:build linux || darwin

package importer

import (
	"math"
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
