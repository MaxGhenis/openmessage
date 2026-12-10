//go:build unix

package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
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

func TestImportFromDBContextCancelCleansUpSnapshotAndKillsHelper(t *testing.T) {
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

	snapTempRoot := t.TempDir()
	t.Setenv("TMPDIR", snapTempRoot)
	t.Setenv("TMP", snapTempRoot)
	t.Setenv("TEMP", snapTempRoot)

	fakeNode := filepath.Join(t.TempDir(), "node")
	startedMarker := filepath.Join(t.TempDir(), "started")
	script := "#!/bin/sh\ntouch " + startedMarker + "\nsleep 30\n"
	if err := os.WriteFile(fakeNode, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake node: %v", err)
	}

	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	t.Cleanup(func() {
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
	})
	signalDesktopNodePathFn = func() (string, error) { return fakeNode, nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := (&SignalDesktop{
			SupportDir: supportDir,
			MyName:     "Me",
			MyAddress:  "+15550001111",
			SinceMS:    -1,
		}).ImportFromDBContext(ctx, store)
		done <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedMarker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(startedMarker); err != nil {
		cancel()
		t.Fatalf("fake node did not start in time: %v", err)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on shutdown cancel, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ImportFromDBContext did not abort promptly on context cancel")
	}

	leftovers, err := os.ReadDir(snapTempRoot)
	if err != nil {
		t.Fatalf("readdir snapTempRoot: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("expected snapshot temp dirs cleaned up after cancel, found %d", len(leftovers))
	}
}
