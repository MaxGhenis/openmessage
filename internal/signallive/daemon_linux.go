//go:build linux

package signallive

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

func configureDaemonPdeathsig(attr *syscall.SysProcAttr) {
	if attr != nil {
		attr.Pdeathsig = syscall.SIGTERM
	}
}

func readLinuxProcCmdline(pid int) string {
	if pid <= 0 {
		return ""
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(raw) == 0 {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", " "))
}
