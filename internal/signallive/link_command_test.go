package signallive

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveSignalCLIExecutable(t *testing.T) {
	origLookPath := signalCLILookPath
	origStat := signalCLIStat
	t.Cleanup(func() {
		signalCLILookPath = origLookPath
		signalCLIStat = origStat
	})

	t.Run("propagates exec.ErrDot without falling back", func(t *testing.T) {
		t.Setenv("OPENMESSAGES_SIGNAL_CLI", "")
		signalCLILookPath = func(string) (string, error) {
			return "./signal-cli", exec.ErrDot
		}
		signalCLIStat = func(string) (os.FileInfo, error) {
			t.Fatal("should not fall back to system paths after exec.ErrDot")
			return nil, os.ErrNotExist
		}

		_, err := resolveSignalCLIExecutable()
		if !errors.Is(err, exec.ErrDot) {
			t.Fatalf("err = %v, want exec.ErrDot", err)
		}
	})

	t.Run("errors instead of returning bare signal-cli when missing", func(t *testing.T) {
		t.Setenv("OPENMESSAGES_SIGNAL_CLI", "")
		signalCLILookPath = func(string) (string, error) {
			return "", exec.ErrNotFound
		}
		signalCLIStat = func(string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}

		if _, err := resolveSignalCLIExecutable(); err == nil {
			t.Fatal("expected error when signal-cli is missing")
		}
	})

	t.Run("rejects leading-dash or directory override", func(t *testing.T) {
		t.Setenv("OPENMESSAGES_SIGNAL_CLI", "-bad")
		if _, err := resolveSignalCLIExecutable(); err == nil {
			t.Fatal("expected error for leading-dash OPENMESSAGES_SIGNAL_CLI")
		}

		dir := t.TempDir()
		t.Setenv("OPENMESSAGES_SIGNAL_CLI", dir)
		signalCLIStat = os.Stat
		if _, err := resolveSignalCLIExecutable(); err == nil || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("expected directory error, got %v", err)
		}
	})

	t.Run("resolves valid override to clean absolute path", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "signal-cli")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatalf("write stub: %v", err)
		}
		t.Setenv("OPENMESSAGES_SIGNAL_CLI", bin)
		signalCLIStat = os.Stat

		got, err := resolveSignalCLIExecutable()
		if err != nil {
			t.Fatalf("resolveSignalCLIExecutable(): %v", err)
		}
		if got != bin {
			t.Fatalf("got %q, want %q", got, bin)
		}
	})
}

func TestNewSignalRunTmpDirRejectsSymlinkRoot(t *testing.T) {
	tempRoot := t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("TMP", tempRoot)
	t.Setenv("TEMP", tempRoot)

	target := t.TempDir()
	root := signalTmpRoot()
	if err := os.Symlink(target, root); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	dir, cleanup, err := newSignalRunTmpDir()
	if err != nil {
		t.Fatalf("newSignalRunTmpDir(): %v", err)
	}
	defer cleanup()

	if strings.HasPrefix(dir, root) {
		t.Fatalf("newSignalRunTmpDir followed symlinked root %q -> %q", root, dir)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatalf("readdir symlink target: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected nothing written through symlink target, got %d entries", len(entries))
	}
}
