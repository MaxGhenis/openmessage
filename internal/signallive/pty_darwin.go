//go:build darwin

package signallive

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	closeMaster := true
	defer func() {
		if closeMaster {
			_ = master.Close()
		}
	}()

	raw, err := master.SyscallConn()
	if err != nil {
		return nil, nil, err
	}
	var nameBuf [128]byte
	var ioctlErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		if ioctlErr = unix.IoctlSetInt(int(fd), unix.TIOCPTYGRANT, 0); ioctlErr != nil {
			return
		}
		if ioctlErr = unix.IoctlSetInt(int(fd), unix.TIOCPTYUNLK, 0); ioctlErr != nil {
			return
		}
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&nameBuf[0])))
		if errno != 0 {
			ioctlErr = errno
		}
	}); ctrlErr != nil {
		return nil, nil, ctrlErr
	}
	if ioctlErr != nil {
		return nil, nil, ioctlErr
	}

	slave, err := os.OpenFile(unix.ByteSliceToString(nameBuf[:]), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	closeMaster = false
	return master, slave, nil
}
