//go:build windows

package signallive

import (
	"context"
	"io"
	"os/exec"
)

func configureDaemonCmdSysProcAttr(*exec.Cmd) {}

// On Windows, closing stdin triggers signal-cli jsonRpc's EOF shutdown cleanly
// instead of immediately hard-killing the process.
func signalDaemonGraceful(_ *exec.Cmd, stdinW io.Closer) error {
	if stdinW != nil {
		return stdinW.Close()
	}
	return nil
}

func signalDaemonKill(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func killDaemonProcessGroupPID(int, bool) {}

func readProcessCommandLine(context.Context, int) string { return "" }
