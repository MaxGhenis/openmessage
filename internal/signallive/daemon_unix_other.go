//go:build !windows && !linux

package signallive

import "syscall"

func configureDaemonPdeathsig(*syscall.SysProcAttr) {}

func readLinuxProcCmdline(int) string { return "" }
