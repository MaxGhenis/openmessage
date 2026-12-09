//go:build windows

package signallive

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var windowsPipeSeq atomic.Uint64

func configureDaemonCmdSysProcAttr(*exec.Cmd) {}

func windowsOwnerSecurityAttributes(inherit bool) (*windows.SecurityAttributes, error) {
	tokUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sddl := fmt.Sprintf("D:P(A;;GA;;;%s)", tokUser.User.Sid.String())
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, err
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	if inherit {
		sa.InheritHandle = 1
	}
	return sa, nil
}

// createDaemonStdinPipe opens an outbound overlapped named pipe restricted to the
// current user SID for the parent write handle so SetWriteDeadline works natively
// via Go's IOCP netpoller, paired with a synchronous inheritable read handle for
// the child process. Falls back to os.Pipe if named-pipe setup fails.
func createDaemonStdinPipe() (*os.File, *os.File, error) {
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	pipeName := fmt.Sprintf(
		`\\.\pipe\openmessage-signal-stdin-%d-%d-%s`,
		os.Getpid(),
		windowsPipeSeq.Add(1),
		hex.EncodeToString(nonce[:]),
	)
	pipeNamePtr, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return os.Pipe()
	}
	serverSA, err := windowsOwnerSecurityAttributes(false)
	if err != nil {
		return os.Pipe()
	}
	clientSA, err := windowsOwnerSecurityAttributes(true)
	if err != nil {
		return os.Pipe()
	}

	serverH, err := windows.CreateNamedPipe(
		pipeNamePtr,
		windows.PIPE_ACCESS_OUTBOUND|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1,
		64*1024,
		64*1024,
		0,
		serverSA,
	)
	if err != nil {
		return os.Pipe()
	}

	clientH, err := windows.CreateFile(
		pipeNamePtr,
		windows.GENERIC_READ,
		0,
		clientSA,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		_ = windows.CloseHandle(serverH)
		return os.Pipe()
	}

	ev, evErr := windows.CreateEvent(nil, 1, 0, nil)
	if evErr == nil {
		defer windows.CloseHandle(ev)
		var ov windows.Overlapped
		ov.HEvent = ev
		connErr := windows.ConnectNamedPipe(serverH, &ov)
		if connErr != nil && !errors.Is(connErr, windows.ERROR_PIPE_CONNECTED) {
			if errors.Is(connErr, windows.ERROR_IO_PENDING) {
				var done uint32
				if waitErr := windows.GetOverlappedResult(serverH, &ov, &done, true); waitErr != nil {
					_ = windows.CloseHandle(clientH)
					_ = windows.CloseHandle(serverH)
					return os.Pipe()
				}
			} else {
				_ = windows.CloseHandle(clientH)
				_ = windows.CloseHandle(serverH)
				return os.Pipe()
			}
		}
	}

	return os.NewFile(uintptr(clientH), pipeName), os.NewFile(uintptr(serverH), pipeName), nil
}

type daemonProcessTree struct {
	mu  sync.Mutex
	job windows.Handle
}

func newDaemonProcessTree() *daemonProcessTree {
	return &daemonProcessTree{}
}

func (t *daemonProcessTree) attach(cmd *exec.Cmd) error {
	if t == nil || cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil || job == 0 {
		if err == nil {
			err = errors.New("CreateJobObject returned null handle")
		}
		return fmt.Errorf("create Windows Job Object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("configure Windows Job Object: %w", err)
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("open Windows signal-cli process for Job Object: %w", err)
	}
	assignErr := windows.AssignProcessToJobObject(job, proc)
	_ = windows.CloseHandle(proc)
	if assignErr != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("assign Windows signal-cli process to Job Object: %w", assignErr)
	}
	t.mu.Lock()
	t.job = job
	t.mu.Unlock()
	return nil
}

func (t *daemonProcessTree) terminate() {
	if t == nil {
		return
	}
	t.mu.Lock()
	job := t.job
	t.job = 0
	t.mu.Unlock()
	if job != 0 {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
	}
}

func (t *daemonProcessTree) ensureCleaned(time.Time) {
	t.terminate()
}

func (t *daemonProcessTree) close() {
	t.terminate()
}

type windowsConfigFileLock struct {
	mu   sync.Mutex
	file *os.File
}

func (l *windowsConfigFileLock) Close() error {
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
	var ov windows.Overlapped
	unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ov)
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
	var ov windows.Overlapped
	if err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ov,
	); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("Signal config directory %s is locked by another live process: %w", configDir, err)
	}
	return &windowsConfigFileLock{file: f}, nil
}

// On Windows, closing stdin triggers signal-cli jsonRpc's EOF shutdown cleanly
// instead of immediately hard-killing the process.
func signalDaemonGraceful(_ *exec.Cmd, stdinW io.Closer) error {
	if stdinW != nil {
		return stdinW.Close()
	}
	return nil
}

func signalDaemonKill(cmd *exec.Cmd, tree *daemonProcessTree) error {
	if tree != nil {
		tree.terminate()
	}
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	err := cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func isProcessGroupLeader(int) bool { return false }

func isProcessGroupAlive(int) bool { return false }

func killDaemonProcessGroupPID(int, bool) {}

func killOrphanDaemonPID(int, bool, bool) {}

func readProcessCommandLine(context.Context, int) string { return "" }
