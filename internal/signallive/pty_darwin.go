//go:build darwin

package signallive

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPTY() (ptm, pts *os.File, err error) {
	ptm, err = os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = ptm.Close()
		}
	}()

	raw, err := ptm.SyscallConn()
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

	pts, err = os.OpenFile(unix.ByteSliceToString(nameBuf[:]), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	return ptm, pts, nil
}
