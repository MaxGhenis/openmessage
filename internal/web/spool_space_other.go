//go:build !unix

package web

import "errors"

var errSpoolFreeSpaceUnsupported = errors.New("filesystem free-space check unsupported on this OS")

func spoolAvailableBytes(string) (uint64, error) {
	return 0, errSpoolFreeSpaceUnsupported
}
