//go:build linux || darwin

package signallive

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const linkHelperLifetime = 30 * time.Second

type linkFixture struct {
	started             time.Time
	scanner             *bufio.Scanner
	cancel              context.CancelFunc
	wait                func() error
	childPID, helperPID int
	runDir              string
}

func startLinkFixture(t *testing.T, body string) *linkFixture {
	t.Helper()
	tmpRoot := t.TempDir()
	fakeCLI := filepath.Join(tmpRoot, "signal-cli")
	scriptBody := `#!/bin/sh
if [ ! -t 0 ] || [ ! -t 1 ] || [ ! -t 2 ]; then
  echo "missing-tty" >&2
  exit 2
fi
trap '' TERM HUP
` + body + "\nwait\n"
	if err := os.WriteFile(fakeCLI, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENMESSAGES_SIGNAL_CLI", fakeCLI)
	t.Setenv("TMPDIR", tmpRoot)
	t.Setenv("PATH", "/bin:/usr/bin")
	t.Setenv("HELPER_SECONDS", strconv.Itoa(int(linkHelperLifetime/time.Second)))

	ctx, cancel := context.WithCancel(context.Background())
	started := time.Now()
	reader, wait, err := startSignalLink(ctx, filepath.Join(tmpRoot, "config"))
	if err != nil {
		cancel()
		t.Fatalf("startSignalLink: %v", err)
	}
	f := &linkFixture{started: started, scanner: bufio.NewScanner(reader), cancel: cancel, wait: sync.OnceValue(wait)}
	t.Cleanup(func() {
		// Either PID may already have been reaped. Only signal the private
		// group if the helper still belongs to it, including on setup failure.
		if t.Failed() && f.childPID > 1 && f.helperPID > 1 {
			if pgid, err := syscall.Getpgid(f.helperPID); err == nil && pgid == f.childPID {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		}
		cancel()
		// A timed-out wait must not block cleanup in sync.OnceValue either.
		select {
		case <-f.waitAsync():
		case <-time.After(signalStopGrace + 2*time.Second):
			t.Error("timed out cleaning up link fixture")
		}
	})

	if !f.scanner.Scan() {
		t.Fatalf("missing wrapper and helper PIDs: %v", f.scanner.Err())
	}
	if _, err := fmt.Sscan(f.scanner.Text(), &f.childPID, &f.helperPID); err != nil || f.childPID <= 1 || f.helperPID <= 1 {
		t.Fatalf("invalid wrapper and helper PIDs %q", f.scanner.Text())
	}
	for _, pid := range []int{f.childPID, f.helperPID} {
		if pgid, err := syscall.Getpgid(pid); err != nil || pgid != f.childPID {
			t.Fatalf("Getpgid(%d) = (%d, %v), want wrapper PID %d", pid, pgid, err, f.childPID)
		}
	}
	dirs, err := filepath.Glob(filepath.Join(signalTmpRoot(), "run-*"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("expected one active run directory, got %v (err=%v)", dirs, err)
	}
	f.runDir = dirs[0]
	return f
}

func (f *linkFixture) waitAsync() <-chan error {
	done := make(chan error, 1)
	go func() { done <- f.wait() }()
	return done
}

func (f *linkFixture) waitWithin(t *testing.T, timeout <-chan time.Time) error {
	t.Helper()
	select {
	case err := <-f.waitAsync():
		return err
	case <-timeout:
		t.Fatal("timed out waiting for link command")
		return nil
	}
}

func (f *linkFixture) expectEOF(t *testing.T, timeout <-chan time.Time) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		for f.scanner.Scan() {
		}
		done <- f.scanner.Err()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("scan PTY output: %v", err)
		}
	case <-timeout:
		t.Fatal("timed out waiting for PTY EOF")
	}
}

// Container init may leave a dead, orphaned helper unreaped.
func linuxZombie(pid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	i := strings.LastIndexByte(string(stat), ')')
	return i >= 0 && strings.HasPrefix(string(stat[i+1:]), " Z ")
}

func (f *linkFixture) assertTerminated(t *testing.T) {
	t.Helper()
	if dirs, err := filepath.Glob(filepath.Join(signalTmpRoot(), "run-*")); err != nil || len(dirs) != 0 {
		t.Fatalf("expected run directory cleanup, got %v (err=%v)", dirs, err)
	}
	if err := syscall.Kill(f.childPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("wrapper %d was not reaped: %v", f.childPID, err)
	}
	if !linuxZombie(f.helperPID) {
		if err := syscall.Kill(f.helperPID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("helper %d survived wait: %v", f.helperPID, err)
		}
		if isProcessGroupAlive(f.childPID) {
			t.Fatalf("process group %d survived wait", f.childPID)
		}
	}
	if elapsed := time.Since(f.started); elapsed > linkHelperLifetime-5*time.Second {
		t.Fatalf("observed helper termination after %s, too close to natural expiry", elapsed)
	}
}

func TestStartSignalLinkDirectPTYCapturesStreamsAndKillsProcessGroup(t *testing.T) {
	f := startLinkFixture(t, `sleep "$HELPER_SECONDS" &
echo "$$ $!"
echo "sgnl://linkdevice?uuid=test-uuid"
echo "stderr-diagnostic-line" >&2`)

	for _, want := range []string{"sgnl://linkdevice?uuid=test-uuid", "stderr-diagnostic-line"} {
		if !f.scanner.Scan() || sanitizeSignalOutput(f.scanner.Text()) != want {
			t.Fatalf("expected %q on PTY, got %q (err=%v)", want, f.scanner.Text(), f.scanner.Err())
		}
	}
	timeout := time.After(signalStopGrace + 2*time.Second)
	f.cancel()
	f.expectEOF(t, timeout)
	if err := f.waitWithin(t, timeout); err == nil {
		t.Fatal("expected cancelled link command to return an error")
	}
	f.assertTerminated(t)
}

func TestStartSignalLinkDirectCleansGroupAfterWrapperExit(t *testing.T) {
	// The helper keeps the slave open after the wrapper exits on its own.
	f := startLinkFixture(t, `sleep "$HELPER_SECONDS" &
echo "$$ $!"
while [ ! -f "$TMPDIR/exit" ]; do sleep 0.05; done
exit 0`)
	timeout := time.After(signalStopGrace + 2*time.Second)
	if err := os.WriteFile(filepath.Join(f.runDir, "exit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.expectEOF(t, timeout)
	// Even if the PTY reports EOF early, cleanup must not depend on wait().
	for platformIsProcessAlive(f.helperPID) && !linuxZombie(f.helperPID) {
		select {
		case <-timeout:
			t.Fatal("helper survived wrapper exit")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := f.waitWithin(t, timeout); err != nil {
		t.Fatalf("wait(): %v", err)
	}
	f.assertTerminated(t)
}

func TestStartSignalLinkDirectDrainsDetachedHelper(t *testing.T) {
	if os.Getenv("GO_TEST_LINK_HELPER") != "" {
		if _, err := unix.Setsid(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(os.TempDir(), "exit"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(linkHelperLifetime)
		return
	}

	// Detach only after the fixture verifies group membership. The wrapper
	// exits once the helper has a separate session and still holds stdout.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_TEST_LINK_HELPER", exe)
	f := startLinkFixture(t, `(
  while [ ! -f "$TMPDIR/detach" ]; do sleep 0.05; done
  exec "$GO_TEST_LINK_HELPER" -test.run='^TestStartSignalLinkDirectDrainsDetachedHelper$'
) &
echo "$$ $!"
while [ ! -f "$TMPDIR/exit" ]; do sleep 0.05; done
exit 0`)
	t.Cleanup(func() {
		if sid, err := unix.Getsid(f.helperPID); err == nil && sid == f.helperPID {
			_ = syscall.Kill(f.helperPID, syscall.SIGKILL)
		}
	})
	timeout := time.After(signalLinkDrainGrace + 3*time.Second)
	if err := os.WriteFile(filepath.Join(f.runDir, "detach"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.expectEOF(t, timeout)
	if err := f.waitWithin(t, timeout); err != nil {
		t.Fatalf("wait(): %v", err)
	}
	if sid, err := unix.Getsid(f.helperPID); err != nil || sid != f.helperPID || linuxZombie(f.helperPID) {
		t.Fatalf("detached helper %d did not survive wait (sid=%d, err=%v)", f.helperPID, sid, err)
	}
}

// After the deadline the reader takes at most 256 KiB, then reports EOF even
// though the writer is still open and more output is queued.
func TestPTYReaderStopsAtTheDrainLimit(t *testing.T) {
	// The test pins the limit itself, so raising the constant fails here.
	const wantLimit = 256 << 10
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if err := r.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := &ptyReadCloser{file: r}

	// Write small chunks before each read, so every read finds queued bytes.
	const chunk = 4096
	buf := make([]byte, chunk)
	for left := wantLimit - 1; left > 0; {
		n := min(chunk, left)
		if _, err := w.Write([]byte(strings.Repeat("x", n))); err != nil {
			t.Fatal(err)
		}
		for got := 0; got < n; {
			k, err := reader.Read(buf[:n-got])
			if err != nil {
				t.Fatalf("read with %d bytes left in the budget: %v", left-got, err)
			}
			got += k
		}
		left -= n
	}

	if _, err := w.Write([]byte("ab")); err != nil {
		t.Fatal(err)
	}
	if n, err := reader.Read(buf); n != 1 || err != nil {
		t.Fatalf("last read in the budget = %d, %v; want 1, nil", n, err)
	}
	if n, err := reader.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read past the budget = %d, %v; want 0, EOF", n, err)
	}
}

// A detached helper that never stops writing can't keep the reader open past
// the drain limit, so the link reader still reaches EOF and wait returns.
func TestStartSignalLinkDirectStopsDrainingAFloodingHelper(t *testing.T) {
	if os.Getenv("GO_TEST_LINK_FLOOD") != "" {
		if _, err := unix.Setsid(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(os.TempDir(), "exit"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		line := []byte(strings.Repeat("\x1b[2Kdiagnostic ", 8) + "\n")
		for deadline := time.Now().Add(linkHelperLifetime); time.Now().Before(deadline); {
			if _, err := os.Stdout.Write(line); err != nil {
				return
			}
		}
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_TEST_LINK_FLOOD", exe)
	f := startLinkFixture(t, `(
  while [ ! -f "$TMPDIR/detach" ]; do sleep 0.05; done
  exec "$GO_TEST_LINK_FLOOD" -test.run='^TestStartSignalLinkDirectStopsDrainingAFloodingHelper$'
) &
echo "$$ $!"
while [ ! -f "$TMPDIR/exit" ]; do sleep 0.05; done
exit 0`)
	t.Cleanup(func() {
		if sid, err := unix.Getsid(f.helperPID); err == nil && sid == f.helperPID {
			_ = syscall.Kill(f.helperPID, syscall.SIGKILL)
		}
	})
	timeout := time.After(signalLinkDrainGrace + 5*time.Second)
	if err := os.WriteFile(filepath.Join(f.runDir, "detach"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.expectEOF(t, timeout)
	if err := f.waitWithin(t, timeout); err != nil {
		t.Fatalf("wait(): %v", err)
	}
}

func TestStartSignalLinkDirectCancelsProcessGroupDuringWait(t *testing.T) {
	// The helper inherits ignored TERM and HUP before the wrapper changes its trap.
	f := startLinkFixture(t, `sleep "$HELPER_SECONDS" </dev/null >/dev/null 2>&1 &
trap 'exit 0' TERM
echo "$$ $!"
exec 0</dev/null 1>/dev/null 2>&1`)
	// Linux reports EOF once the wrapper drops the PTY, but macOS keeps it open
	// while the session leader lives, so only drain it until cancellation.
	drained := make(chan error, 1)
	go func() {
		for f.scanner.Scan() {
		}
		drained <- f.scanner.Err()
	}()

	waitDone := f.waitAsync()
	select {
	case err := <-waitDone:
		t.Fatalf("wait returned before cancellation: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	drainTimeout := time.After(2 * time.Second)
	waitTimeout := time.After(signalStopGrace + 2*time.Second)
	f.cancel()
	select {
	case err := <-drained:
		// wait() closes the master, which can end the drain with ErrClosed.
		if err != nil && !errors.Is(err, os.ErrClosed) {
			t.Fatalf("scan PTY output: %v", err)
		}
	case <-drainTimeout:
		t.Fatal("PTY output stayed open after cancellation")
	}
	select {
	case err := <-waitDone:
		// A clean wrapper exit on TERM leaves only the context error.
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait() = %v, want context.Canceled", err)
		}
	case <-waitTimeout:
		t.Fatal("timed out cancelling link during wait")
	}
	f.assertTerminated(t)
}

func startCleanExitLink(t *testing.T) (*ptyReadCloser, func() error) {
	t.Helper()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	fakeCLI := filepath.Join(tmpRoot, "signal-cli")
	scriptBody := `#!/bin/sh
[ "$#" -eq 5 ] && [ "$1" = "--config" ] && [ "$2" = "$TEST_CONFIG" ] || exit 2
[ "$3" = "link" ] && [ "$4" = "-n" ] && [ "$5" = "OpenMessage" ] || exit 2
echo "sgnl://linkdevice?uuid=clean-exit"
`
	if err := os.WriteFile(fakeCLI, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write fake signal-cli: %v", err)
	}

	t.Setenv("OPENMESSAGES_SIGNAL_CLI", fakeCLI)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("TMPDIR", tmpRoot)
	t.Setenv("TEST_CONFIG", cfgDir)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	reader, wait, err := startSignalLink(ctx, cfgDir)
	if err != nil {
		t.Fatalf("startSignalLink: %v", err)
	}
	return reader.(*ptyReadCloser), wait
}

func TestStartSignalLinkDirectPTYCleanExitEOF(t *testing.T) {
	reader, wait := startCleanExitLink(t)
	var lines []string
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		lines = append(lines, sanitizeSignalOutput(scanner.Text()))
	}
	if err := wait(); err != nil {
		t.Fatalf("wait(): %v", err)
	}
	if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("read PTY after wait: %v, want os.ErrClosed", err)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("unexpected scanner error on clean PTY EOF: %v", err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "sgnl://linkdevice?uuid=clean-exit") {
		t.Fatalf("missing QR URI in PTY output: %v", lines)
	}
}

func TestStartSignalLinkDirectPTYQueuedURIAfterDeadline(t *testing.T) {
	original := signalLinkDrainGrace
	signalLinkDrainGrace = 20 * time.Millisecond
	t.Cleanup(func() { signalLinkDrainGrace = original })
	reader, wait := startCleanExitLink(t)
	defer func() {
		if err := wait(); err != nil {
			t.Errorf("wait(): %v", err)
		}
	}()

	// Observe the waiter's deadline without consuming any PTY output.
	raw, err := reader.file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	timeout := time.Now().Add(5 * time.Second)
	for {
		err := raw.Read(func(uintptr) bool { return true })
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(timeout) {
			t.Fatal("PTY read deadline did not expire")
		}
		time.Sleep(time.Millisecond)
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 8), 1024) // Force multiple reads after the deadline.
	if !scanner.Scan() || scanner.Text() != "sgnl://linkdevice?uuid=clean-exit" {
		t.Fatalf("missing queued QR URI, got %q (err=%v)", scanner.Text(), scanner.Err())
	}
	if scanner.Scan() || scanner.Err() != nil {
		t.Fatalf("expected clean EOF, got %q (err=%v)", scanner.Text(), scanner.Err())
	}
}
