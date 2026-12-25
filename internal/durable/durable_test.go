package durable

import (
	"os"
	"path/filepath"
	"testing"
)

// On Windows a directory opened for reading cannot be flushed (Access is
// denied), which once broke every blob Put. SyncDir must succeed on an
// ordinary directory on every platform.
func TestSyncDirSucceedsOnADirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir(dir); err != nil {
		t.Fatalf("SyncDir(%q) = %v, want nil", dir, err)
	}
}

func TestSyncDirReportsAMissingDirectory(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	if err := SyncDir(missing); !os.IsNotExist(err) {
		t.Fatalf("SyncDir(missing) = %v, want a not-exist error", err)
	}
}
