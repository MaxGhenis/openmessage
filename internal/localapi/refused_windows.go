//go:build windows

package localapi

import (
	"errors"

	"golang.org/x/sys/windows"
)

func isPlatformConnectionRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED)
}
