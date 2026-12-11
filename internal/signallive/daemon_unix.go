//go:build !windows

package signallive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func platformIsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func isProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func configureDaemonCmdSysProcAttr(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	attr := &syscall.SysProcAttr{Setpgid: true}
	configureDaemonPdeathsig(attr)
	cmd.SysProcAttr = attr
}

func createDaemonStdinPipe() (*os.File, *os.File, error) {
	return os.Pipe()
}

type daemonProcessTree struct {
	mu  sync.Mutex
	pid int
}

func newDaemonProcessTree() *daemonProcessTree {
	return &daemonProcessTree{}
}

func (t *daemonProcessTree) attach(cmd *exec.Cmd) error {
	if t == nil || cmd == nil || cmd.Process == nil {
		return nil
	}
	t.mu.Lock()
	t.pid = cmd.Process.Pid
	t.mu.Unlock()
	return nil
}

func (t *daemonProcessTree) ensureCleaned(deadline time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	pid := t.pid
	t.mu.Unlock()
	if pid <= 0 || !isProcessGroupAlive(pid) {
		return
	}
	// If a wrapper exited leaving descendants in its process group still
	// holding the account lock or pipes, terminate the entire group cleanly.
	killDaemonProcessGroupPID(pid, false)
	for isProcessGroupAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if isProcessGroupAlive(pid) {
		killDaemonProcessGroupPID(pid, true)
		killWait := time.Now().Add(daemonPipeDrainGrace)
		for isProcessGroupAlive(pid) && time.Now().Before(killWait) {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func (t *daemonProcessTree) close() {}

type unixConfigFileLock struct {
	mu   sync.Mutex
	file *os.File
}

func (l *unixConfigFileLock) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	f := l.file
	l.file = nil
	l.mu.Unlock()
	if f == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	closeErr := f.Close()
	return errors.Join(unlockErr, closeErr)
}

func acquireSignalConfigLock(configDir string) (io.Closer, error) {
	configDir = strings.TrimSpace(configDir)
	if configDir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create Signal config dir for lock: %w", err)
	}
	lockPath := filepath.Join(configDir, signalConfigLockFileName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open Signal config lock %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("Signal config directory %s is locked by another live process", configDir)
		}
		return nil, fmt.Errorf("lock Signal config %s: %w", lockPath, err)
	}
	return &unixConfigFileLock{file: f}, nil
}

func signalDaemonGraceful(cmd *exec.Cmd, _ io.Closer) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		err := syscall.Kill(-pid, syscall.SIGTERM)
		if err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
	}
	err := cmd.Process.Signal(syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func signalDaemonKill(cmd *exec.Cmd, tree *daemonProcessTree) error {
	if tree != nil {
		tree.mu.Lock()
		pid := tree.pid
		tree.mu.Unlock()
		if pid > 0 {
			err := syscall.Kill(-pid, syscall.SIGKILL)
			if err == nil || errors.Is(err, syscall.ESRCH) {
				return nil
			}
		}
	}
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		err := syscall.Kill(-pid, syscall.SIGKILL)
		if err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
	}
	err := cmd.Process.Kill()
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func isProcessGroupLeader(pid int) bool {
	if pid <= 0 {
		return false
	}
	pgid, err := syscall.Getpgid(pid)
	return err == nil && pgid == pid
}

func killDaemonProcessGroupPID(pid int, force bool) {
	if pid <= 0 {
		return
	}
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(-pid, sig)
}

func killOrphanDaemonPID(pid int, groupLeader, force bool) {
	if pid <= 0 {
		return
	}
	if groupLeader {
		killDaemonProcessGroupPID(pid, force)
		return
	}
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	if err := syscall.Kill(-pid, sig); errors.Is(err, syscall.ESRCH) {
		// Only fall back to bare PID when the orphan was verified to live outside
		// its own process group; never bare-kill after a leader's group empties.
		if pgid, pgErr := syscall.Getpgid(pid); pgErr == nil && pgid != pid {
			_ = syscall.Kill(pid, sig)
		}
	}
}

func readProcessCommandLine(ctx context.Context, pid int) string {
	if cmdline := readLinuxProcCmdline(pid); cmdline != "" {
		return cmdline
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
