//go:build linux || darwin

package signallive

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func linuxProcessGroupAllZombies(pgid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	pgidStr := strconv.Itoa(pgid)
	var sawMember bool
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name[0] < '0' || name[0] > '9' {
			continue
		}
		rawStat, err := os.ReadFile(filepath.Join("/proc", name, "stat"))
		if err != nil {
			continue
		}
		rparen := strings.LastIndexByte(string(rawStat), ')')
		if rparen < 0 || rparen+1 >= len(rawStat) {
			continue
		}
		fields := strings.Fields(string(rawStat[rparen+1:]))
		// /proc/<pid>/stat after "(comm)": [0]=state, [1]=ppid, [2]=pgrp
		if len(fields) < 3 || fields[2] != pgidStr {
			continue
		}
		sawMember = true
		if fields[0] != "Z" {
			return false
		}
	}
	return sawMember
}

func assertProcessGroupTerminated(t *testing.T, childPID int) {
	t.Helper()
	if err := syscall.Kill(childPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("expected direct child %d to be reaped synchronously, kill(0) err=%v", childPID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(-childPID, 0)
		if errors.Is(err, syscall.ESRCH) || linuxProcessGroupAllZombies(childPID) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(-childPID, syscall.SIGKILL)
			t.Fatalf("expected process group -%d to be terminated, kill(0) err=%v", childPID, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartSignalLinkDirectPTYCapturesStreamsAndKillsProcessGroup(t *testing.T) {
	tmpRoot := t.TempDir()
	childPIDFile := filepath.Join(tmpRoot, "child.pid")
	fakeCLI := filepath.Join(tmpRoot, "signal-cli")
	scriptBody := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "signal-cli 0.14.9"
  exit 0
fi
if [ ! -t 0 ] || [ ! -t 1 ] || [ ! -t 2 ]; then
  echo "missing-tty" >&2
  exit 2
fi
trap '' TERM HUP
echo $$ > "` + childPIDFile + `"
sleep 30 &
echo "sgnl://linkdevice?uuid=test-uuid"
echo "stderr-diagnostic-line" >&2
wait
`
	if err := os.WriteFile(fakeCLI, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write fake signal-cli: %v", err)
	}

	t.Setenv("OPENMESSAGES_SIGNAL_CLI", fakeCLI)
	t.Setenv("TMPDIR", tmpRoot)

	cfgDir := filepath.Join(tmpRoot, "config")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	reader, wait, err := startSignalLink(ctx, cfgDir)
	if err != nil {
		t.Fatalf("startSignalLink: %v", err)
	}
	var waitOnce sync.Once
	var waitErr error
	finish := func() error {
		waitOnce.Do(func() {
			waitErr = wait()
		})
		return waitErr
	}
	t.Cleanup(func() {
		cancel()
		_ = reader.Close()
		_ = finish()
	})

	sigTmpRoot := signalTmpRoot()
	beforeEntries, err := os.ReadDir(sigTmpRoot)
	if err != nil {
		t.Fatalf("readdir signalTmpRoot before wait: %v", err)
	}
	var foundRunDir bool
	for _, entry := range beforeEntries {
		if strings.HasPrefix(entry.Name(), "run-") {
			foundRunDir = true
			break
		}
	}
	if !foundRunDir {
		t.Fatalf("expected active run-* dir under %q before wait(), entries=%v", sigTmpRoot, beforeEntries)
	}

	var lines []string
	var gotQR, gotStderr bool
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := sanitizeSignalOutput(scanner.Text())
		lines = append(lines, line)
		if strings.Contains(line, "sgnl://linkdevice?uuid=test-uuid") {
			gotQR = true
		}
		if strings.Contains(line, "stderr-diagnostic-line") {
			gotStderr = true
		}
		if gotQR && gotStderr {
			cancel()
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan PTY output: %v (lines=%v)", err, lines)
	}

	if err := finish(); err == nil {
		t.Fatal("expected cancelled link command to return non-nil error")
	}

	if !gotQR || !gotStderr {
		t.Fatalf("expected both QR stdout and stderr lines, gotQR=%v gotStderr=%v lines=%v", gotQR, gotStderr, lines)
	}

	rawChildPID, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatalf("read childPIDFile: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(rawChildPID)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child PID %q: %v", string(rawChildPID), err)
	}
	assertProcessGroupTerminated(t, childPID)

	entries, err := os.ReadDir(sigTmpRoot)
	if err != nil {
		t.Fatalf("readdir signalTmpRoot after wait: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "run-") {
			t.Fatalf("expected per-run temp dir %q under %q to be cleaned up", entry.Name(), sigTmpRoot)
		}
	}
}

func TestStartSignalLinkDirectPTYCleanExitEOF(t *testing.T) {
	tmpRoot := t.TempDir()
	fakeCLI := filepath.Join(tmpRoot, "signal-cli")
	scriptBody := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "signal-cli 0.14.9"
  exit 0
fi
echo "sgnl://linkdevice?uuid=clean-exit"
exit 0
`
	if err := os.WriteFile(fakeCLI, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write fake signal-cli: %v", err)
	}

	t.Setenv("OPENMESSAGES_SIGNAL_CLI", fakeCLI)
	t.Setenv("TMPDIR", tmpRoot)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	reader, wait, err := startSignalLink(ctx, filepath.Join(tmpRoot, "config"))
	if err != nil {
		t.Fatalf("startSignalLink: %v", err)
	}
	defer reader.Close()

	var lines []string
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		lines = append(lines, sanitizeSignalOutput(scanner.Text()))
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("unexpected scanner error on clean PTY EOF: %v", err)
	}
	if err := wait(); err != nil {
		t.Fatalf("wait(): %v", err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "sgnl://linkdevice?uuid=clean-exit") {
		t.Fatalf("missing QR URI in PTY output: %v", lines)
	}
}

func TestStartSignalLinkDirectCancelsProcessGroupDuringWait(t *testing.T) {
	tmpRoot := t.TempDir()
	childPIDFile := filepath.Join(tmpRoot, "child.pid")
	fakeCLI := filepath.Join(tmpRoot, "signal-cli")
	scriptBody := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "signal-cli 0.14.9"
  exit 0
fi
trap '' TERM HUP
echo $$ > "` + childPIDFile + `"
sleep 30 </dev/null >/dev/null 2>&1 &
exec 0</dev/null 1>/dev/null 2>/dev/null
wait
`
	if err := os.WriteFile(fakeCLI, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write fake signal-cli: %v", err)
	}

	t.Setenv("OPENMESSAGES_SIGNAL_CLI", fakeCLI)
	t.Setenv("TMPDIR", tmpRoot)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	reader, wait, err := startSignalLink(ctx, filepath.Join(tmpRoot, "config"))
	if err != nil {
		t.Fatalf("startSignalLink: %v", err)
	}
	var waitOnce sync.Once
	var waitErr error
	finish := func() error {
		waitOnce.Do(func() {
			waitErr = wait()
		})
		return waitErr
	}
	t.Cleanup(func() {
		cancel()
		_ = reader.Close()
		_ = finish()
	})

	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan PTY output before EOF: %v", err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- finish()
	}()

	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-waitDone:
		if err == nil {
			t.Fatal("expected cancelled wait() to return non-nil error")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("wait() hung instead of cancelling process group")
	}

	rawChildPID, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatalf("read childPIDFile: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(rawChildPID)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child PID %q: %v", string(rawChildPID), err)
	}
	assertProcessGroupTerminated(t, childPID)
}
