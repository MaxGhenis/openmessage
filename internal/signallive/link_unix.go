//go:build linux || darwin

package signallive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type ptyReadCloser struct {
	file *os.File
}

func (p *ptyReadCloser) Read(b []byte) (int, error) {
	n, err := p.file.Read(b)
	if errors.Is(err, syscall.EIO) {
		// On Linux/macOS, reading from the PTY master after the slave closes
		// returns EIO once buffered output is drained.
		return n, io.EOF
	}
	return n, err
}

func (p *ptyReadCloser) Close() error {
	return p.file.Close()
}

func startSignalLinkDirect(ctx context.Context, configDir string) (io.ReadCloser, func() error, error) {
	executable, err := resolveSignalCLIExecutable()
	if err != nil {
		return nil, nil, err
	}
	tmpDir, cleanup, tmpErr := newSignalRunTmpDir()
	if tmpErr != nil {
		return nil, nil, fmt.Errorf("create signal-cli temp dir: %w", tmpErr)
	}

	ptm, pts, err := openPTY()
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open PTY for signal-cli link: %w", err)
	}

	linkArgs := append(signalCLITmpDirArgs(executable, tmpDir), "--config", configDir, "link", "-n", "OpenMessage")
	cmd := exec.CommandContext(ctx, executable, linkArgs...)
	cmd.Env = signalCLIEnv(os.Environ(), tmpDir)
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	var mu sync.Mutex
	var reaped bool
	var killTimer *time.Timer
	cmd.Cancel = func() error {
		mu.Lock()
		defer mu.Unlock()
		if reaped || cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		if err := unix.Kill(-pid, unix.SIGTERM); err != nil {
			if errors.Is(err, unix.ESRCH) {
				return nil
			}
			if sigErr := cmd.Process.Signal(syscall.SIGTERM); sigErr != nil {
				return cmd.Process.Kill()
			}
		}
		killTimer = time.AfterFunc(signalStopGrace, func() {
			mu.Lock()
			defer mu.Unlock()
			if reaped {
				return
			}
			_ = unix.Kill(-pid, unix.SIGKILL)
		})
		return nil
	}
	cmd.WaitDelay = signalStopGrace + 500*time.Millisecond

	if err := cmd.Start(); err != nil {
		_ = pts.Close()
		_ = ptm.Close()
		cleanup()
		return nil, nil, err
	}
	_ = pts.Close()

	wait := func() error {
		err := cmd.Wait()
		mu.Lock()
		reaped = true
		if killTimer != nil {
			killTimer.Stop()
		}
		mu.Unlock()
		cleanup()
		return err
	}
	return &ptyReadCloser{file: ptm}, wait, nil
}
