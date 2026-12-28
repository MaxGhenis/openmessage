//go:build unix

package migration

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The final fsync historically works with read access on Linux and macOS.
func TestSyncStagedSQLiteFileUsesReadAccessOnUnix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stage")
	if err := os.WriteFile(path, []byte("fixture"), 0o400); err != nil {
		t.Fatal(err)
	}
	probe, err := os.OpenFile(path, os.O_RDWR, 0)
	if err == nil {
		probe.Close()
		t.Skip("test user can open a read-only fixture for writing")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unexpected write-access probe error: %v", err)
	}
	if err := syncStagedSQLiteFile(path); err != nil {
		t.Fatal(err)
	}
}
