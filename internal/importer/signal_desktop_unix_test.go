//go:build unix

package importer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSnapshotSQLiteFilesRejectsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db.sqlite")
	if err := os.WriteFile(dbPath, []byte("main-db"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	fifoPath := dbPath + "-wal"
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, cleanup, err := snapshotSQLiteFiles(context.Background(), dbPath)
		if cleanup != nil {
			cleanup()
		}
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected regular-file error for FIFO, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("snapshotSQLiteFiles blocked opening a FIFO")
	}
}

func TestRunSignalDesktopHelperPassesKeyViaStdinNotArgv(t *testing.T) {
	dir := t.TempDir()
	fakeNode := filepath.Join(dir, "node")
	const secretKey = "deadbeefcafebabe00112233445566778899aabbccddeeff0011223344556677"

	script := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    *` + secretKey + `*)
      echo "SECRET_IN_ARGV:$arg" >&2
      exit 99
      ;;
  esac
done
stdin_key=$(cat)
if [ "$stdin_key" != "` + secretKey + `" ]; then
  echo "WRONG_STDIN:$stdin_key" >&2
  exit 98
fi
echo '{"ok":true}'
`
	if err := os.WriteFile(fakeNode, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake node: %v", err)
	}

	out, err := runSignalDesktopHelper(
		context.Background(),
		"/tmp/helper.cjs",
		fakeNode,
		secretKey,
		filepath.Join(dir, "db.sqlite"),
		"--key-stdin",
		filepath.Join(dir, "addon.node"),
		"0",
	)
	if err != nil {
		t.Fatalf("runSignalDesktopHelper: %v (output=%s)", err, string(out))
	}
	if strings.TrimSpace(string(out)) != `{"ok":true}` {
		t.Fatalf("unexpected helper output: %q", string(out))
	}
}
