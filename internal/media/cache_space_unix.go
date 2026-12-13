//go:build unix

package media

import (
	"fmt"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func fileAllocatedBytes(info os.FileInfo) int64 {
	if info == nil {
		return 0
	}
	sz := info.Size()
	if sz < 0 {
		sz = 0
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil && st.Blocks > 0 {
		if st.Blocks > math.MaxInt64/512 {
			return math.MaxInt64
		}
		if alloc := st.Blocks * 512; alloc > sz {
			return alloc
		}
	}
	return sz
}

func cacheAvailableBytes(dir string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, fmt.Errorf("invalid filesystem block size %d", stat.Bsize)
	}
	blockSize := uint64(stat.Bsize)
	availableBlocks := uint64(stat.Bavail)
	if availableBlocks > math.MaxUint64/blockSize {
		return 0, fmt.Errorf("filesystem free-space value overflows uint64")
	}
	return availableBlocks * blockSize, nil
}
