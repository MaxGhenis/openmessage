package migration

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCheckpointBusyKeepsWALThenFinalizesPrivateStage(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stage.sqlite")
	writer, err := sql.Open("sqlite", path)
	mustNoError(t, err)
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	_, err = writer.Exec("PRAGMA journal_mode=WAL; CREATE TABLE sample(value INTEGER); INSERT INTO sample VALUES(1)")
	mustNoError(t, err)

	reader, err := sql.Open("sqlite", readOnlySQLiteDSN(path))
	mustNoError(t, err)
	defer reader.Close()
	tx, err := reader.Begin()
	mustNoError(t, err)
	defer tx.Rollback()
	var value int
	mustNoError(t, tx.QueryRow("SELECT value FROM sample").Scan(&value))
	_, err = writer.Exec("UPDATE sample SET value=2")
	mustNoError(t, err)
	if err := checkpointAndSyncSQLite(ctx, path); err == nil || !strings.Contains(err.Error(), "WAL checkpoint incomplete") {
		t.Fatalf("checkpoint with active snapshot = %v", err)
	}
	info, err := os.Stat(path + "-wal")
	mustNoError(t, err)
	if info.Size() == 0 {
		t.Fatal("busy checkpoint lost the pending WAL")
	}
	mustNoError(t, tx.Rollback())
	mustNoError(t, reader.Close())
	mustNoError(t, writer.Close())

	mustNoError(t, checkpointAndSyncSQLite(ctx, path))
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat %s after finalization = %v", suffix, err)
		}
	}
	info, err = os.Stat(path)
	mustNoError(t, err)
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("staged file mode = %o", info.Mode().Perm())
	}
	saved, err := sql.Open("sqlite", readOnlySQLiteDSN(path))
	mustNoError(t, err)
	defer saved.Close()
	mustNoError(t, saved.QueryRow("SELECT value FROM sample").Scan(&value))
	if value != 2 {
		t.Fatalf("finalized value = %d, want 2", value)
	}
}
