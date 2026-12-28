package durable

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncDirRejectsRegularFileOnWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir(path); err == nil {
		t.Fatal("SyncDir accepted a regular file")
	}
}
