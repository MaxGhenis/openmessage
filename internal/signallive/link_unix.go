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
)

var signalLinkDrainGrace = 2 * time.Second

// signalLinkDrainLimit bounds what is read after the deadline. It is larger
// than a PTY's queue (64 KiB of tty buffers and the 4 KiB line discipline on
// Linux, less on macOS), so everything written before the cutoff is read, but a
// helper that keeps writing can't hold the reader open.
const signalLinkDrainLimit = 256 << 10

type ptyReadCloser struct {
	file    *os.File
	drain   syscall.RawConn
	drained int
}

func (p *ptyReadCloser) Read(b []byte) (n int, err error) {
	if p.drain == nil {
		n, err = p.file.Read(b)
		if errors.Is(err, syscall.EIO) {
			return 0, io.EOF
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
		// Go checks the deadline before reading, so drain queued bytes without waiting for more.
		if p.drain, err = p.file.SyscallConn(); err != nil {
			return 0, err
		}
		if err := p.file.SetReadDeadline(time.Time{}); err != nil {
			return 0, err
		}
	}
	if p.drained >= signalLinkDrainLimit {
		return 0, io.EOF
	}
	if len(b) > signalLinkDrainLimit-p.drained {
		b = b[:signalLinkDrainLimit-p.drained]
	}
	if rawErr := p.drain.Read(func(fd uintptr) bool {
		n, err = syscall.Read(int(fd), b)
		return true
	}); rawErr != nil {
		return 0, rawErr
	}
	if err == syscall.EAGAIN || err == syscall.EIO || (n == 0 && err == nil) {
		return 0, io.EOF
	}
	n = max(n, 0)
	p.drained += n
	return n, err
}

func (p *ptyReadCloser) Close() error {
	return p.file.Close()
}

func startSignalLinkDirect(ctx context.Context, configDir string) (io.ReadCloser, func() error, error) {
	executable := signalCLIExecutable()
	tmpDir, cleanup, tmpErr := newSignalRunTmpDir()
	if tmpErr != nil {
		tmpDir = ""
		cleanup = func() {}
	}

	ptm, pts, err := openPTY()
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open PTY for signal-cli link: %w", err)
	}

	linkArgs := append(signalCLITmpDirArgs(executable, tmpDir), "--config", configDir, "link", "-n", "OpenMessage")
	cmd := exec.CommandContext(ctx, executable, linkArgs...)
	if tmpErr == nil {
		cmd.Env = signalCLIEnv(os.Environ(), tmpDir)
	}
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	// A wrapper can leave helpers behind whether it exits on TERM or on its own.
	cleanGroup := sync.OnceFunc(func() {
		tree := daemonProcessTree{pid: cmd.Process.Pid}
		tree.ensureCleaned(time.Now().Add(signalStopGrace))
	})
	cmd.Cancel = func() error {
		cleanGroup()
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond

	if err := cmd.Start(); err != nil {
		_ = pts.Close()
		_ = ptm.Close()
		cleanup()
		return nil, nil, err
	}
	_ = pts.Close()

	// A helper can keep the PTY slave open after the wrapper exits. Reap the
	// wrapper and clean its group while the caller is still draining output.
	done := make(chan error, 1)
	drainGrace := signalLinkDrainGrace
	go func() {
		err := cmd.Wait()
		cleanGroup()
		_ = ptm.SetReadDeadline(time.Now().Add(drainGrace))
		done <- err
	}()
	wait := func() error {
		err := <-done
		_ = ptm.Close()
		cleanup()
		return err
	}
	return &ptyReadCloser{file: ptm}, wait, nil
}
