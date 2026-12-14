//go:build linux

package signallive

import (
	"fmt"
	"os"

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
	var ptyNum uint32
	var ioctlErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		ptyNum, ioctlErr = unix.IoctlGetUint32(int(fd), unix.TIOCGPTN)
		if ioctlErr != nil {
			return
		}
		ioctlErr = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0)
	}); ctrlErr != nil {
		return nil, nil, ctrlErr
	}
	if ioctlErr != nil {
		return nil, nil, ioctlErr
	}

	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptyNum), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	closeMaster = false
	return master, slave, nil
}
