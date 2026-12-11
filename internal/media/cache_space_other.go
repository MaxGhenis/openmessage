//go:build !unix

package media

import "errors"

var errCacheFreeSpaceUnsupported = errors.New("filesystem free-space check unsupported on this OS")

func cacheAvailableBytes(string) (uint64, error) {
	return 0, errCacheFreeSpaceUnsupported
}
