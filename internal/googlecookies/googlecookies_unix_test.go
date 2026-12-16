//go:build unix

package googlecookies

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSnapshotCookieDBRejectsSymlinksAndFIFOs(t *testing.T) {
	t.Run("rejects symlinked cookie file escaping profile", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "outside-secret")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(profile, "Network", "Cookies")); err != nil {
			t.Fatal(err)
		}
		if cookieDBPath(profile) != "" {
			t.Fatal("cookieDBPath() accepted symlinked Cookies file, want empty")
		}
		if _, _, err := snapshotCookieDB(context.Background(), profile); err == nil {
			t.Fatal("snapshotCookieDB() accepted symlinked Cookies file, want error")
		}
	})

	t.Run("rejects symlinked Network dir escaping profile", func(t *testing.T) {
		outsideDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outsideDir, "Cookies"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(profile, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(profile, "Network")); err != nil {
			t.Fatal(err)
		}
		if cookieDBPath(profile) != "" {
			t.Fatal("cookieDBPath() followed symlinked Network dir, want empty")
		}
		if _, _, err := snapshotCookieDB(context.Background(), profile); err == nil {
			t.Fatal("snapshotCookieDB() followed symlinked Network dir, want error")
		}
	})

	t.Run("rejects FIFO without blocking", func(t *testing.T) {
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(profile, "Network", "Cookies")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if cookieDBPath(profile) != "" {
			t.Fatal("cookieDBPath() accepted FIFO, want empty")
		}
		if _, _, err := snapshotCookieDB(context.Background(), profile); err == nil {
			t.Fatal("snapshotCookieDB() accepted FIFO, want error")
		}
	})

	t.Run("rejects FIFO sidecar without blocking", func(t *testing.T) {
		profile := filepath.Join(t.TempDir(), "Default")
		if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(profile, "Network", "Cookies")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(dbPath+"-wal", 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := snapshotCookieDB(context.Background(), profile); err == nil {
			t.Fatal("snapshotCookieDB() accepted FIFO -wal sidecar, want error")
		}
	})
}
