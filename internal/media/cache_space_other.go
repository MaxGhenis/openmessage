//go:build !unix

package media

import (
	"errors"
	"os"
)

var errCacheFreeSpaceUnsupported = errors.New("filesystem free-space check unsupported on this OS")

func fileAllocatedBytes(info os.FileInfo) int64 {
	if info == nil || info.Size() < 0 {
		return 0
	}
	return info.Size()
}

func cacheAvailableBytes(string) (uint64, error) {
	return 0, errCacheFreeSpaceUnsupported
}
