//go:build !windows

package signallive

import (
	"errors"
	"syscall"
)

func platformIsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
