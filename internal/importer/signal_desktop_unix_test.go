//go:build unix

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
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

	if count := countSignalSnapshotTempDirs(t, snapTempRoot); count != 0 {
		t.Fatalf("expected snapshot temp dirs cleaned up after cancel, found %d", count)
	}
}

func TestSignalImportLockHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SIGNAL_IMPORT_LOCK_HELPER") != "1" {
		return
	}
	lockPath := os.Getenv("SIGNAL_IMPORT_LOCK_PATH")
	readyFile := os.Getenv("SIGNAL_IMPORT_READY_FILE")
	releaseFile := os.Getenv("SIGNAL_IMPORT_RELEASE_FILE")
	f, err := openSignalImportLockFile(lockPath)
	if err != nil {
		os.Exit(2)
	}
	defer f.Close()
	if err := tryLockSignalImportFile(f); err != nil {
		os.Exit(3)
	}
	defer unlockSignalImportFile(f)
	if err := os.WriteFile(readyFile, []byte("locked"), 0o600); err != nil {
		os.Exit(4)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(releaseFile); err == nil {
			os.Exit(0)
		}
		time.Sleep(10 * time.Millisecond)
	}
	os.Exit(5)
}

func TestSignalDesktopImportFileLockSerializesAcrossProcesses(t *testing.T) {
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
	})
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
		})
	}

	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	lockPath := signalImportLockPath(store)
	readyFile := filepath.Join(dataDir, "ready")
	releaseFile := filepath.Join(dataDir, "release")

	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalImportLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_SIGNAL_IMPORT_LOCK_HELPER=1",
		"SIGNAL_IMPORT_LOCK_PATH="+lockPath,
		"SIGNAL_IMPORT_READY_FILE="+readyFile,
		"SIGNAL_IMPORT_RELEASE_FILE="+releaseFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("helper process did not acquire lock in time: %v", err)
	}

	// While child process holds the data-dir file lock, a canceled import unblocks with context.Canceled.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelWait()
	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDBContext(waitCtx, store); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ImportFromDBContext to block on cross-process lock until deadline, got %v", err)
	}

	// Release child lock and verify import now succeeds.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write release file: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process exited with error: %v", err)
	}
	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDBContext(context.Background(), store); err != nil {
		t.Fatalf("ImportFromDBContext after cross-process lock release: %v", err)
	}
}

func TestSignalDesktopTempSnapshotLockSerializesAcrossStoresAndProcesses(t *testing.T) {
	supportDir := t.TempDir()
	dbPath := filepath.Join(supportDir, "sql", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(dbPath, make([]byte, 512), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}

	snapTempRoot := t.TempDir()
	setTestTempRoot(t, snapTempRoot)

	origRunHelper := runSignalDesktopHelper
	origNodePath := signalDesktopNodePathFn
	origAddonPath := signalDesktopAddonPathFn
	origSQLKey := signalDesktopSQLKeyFn
	origWriteHelper := writeSignalDesktopHelperFn
	origMax := signalSnapshotMaxBytes
	origAvail := tempDirAvailableBytesFn
	t.Cleanup(func() {
		runSignalDesktopHelper = origRunHelper
		signalDesktopNodePathFn = origNodePath
		signalDesktopAddonPathFn = origAddonPath
		signalDesktopSQLKeyFn = origSQLKey
		writeSignalDesktopHelperFn = origWriteHelper
		signalSnapshotMaxBytes = origMax
		tempDirAvailableBytesFn = origAvail
	})
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "test-key", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }
	runSignalDesktopHelper = func(_ context.Context, _, _, _ string, _ ...string) ([]byte, error) {
		return json.Marshal(signalDesktopExport{
			SelfNumber: "+15550001111",
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 2000,
			}},
		})
	}

	// 1. Cross-process holder of the os.TempDir() lock blocks an import into a separate store.
	storeA, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New storeA: %v", err)
	}
	defer storeA.Close()

	tempLockPath := signalTempSnapshotLockPath(snapTempRoot)
	readyFile := filepath.Join(t.TempDir(), "ready")
	releaseFile := filepath.Join(t.TempDir(), "release")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalImportLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_SIGNAL_IMPORT_LOCK_HELPER=1",
		"SIGNAL_IMPORT_LOCK_PATH="+tempLockPath,
		"SIGNAL_IMPORT_READY_FILE="+readyFile,
		"SIGNAL_IMPORT_RELEASE_FILE="+releaseFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("helper process did not acquire temp lock in time: %v", err)
	}

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelWait()
	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDBContext(waitCtx, storeA); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ImportFromDBContext to block on shared temp lock until deadline, got %v", err)
	}

	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write release file: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process exited with error: %v", err)
	}

	// 2. Once released, import sees updated free space check and succeeds, while
	// insufficient free space rejects a second store without leaving temp dirs.
	signalSnapshotMaxBytes = 0
	t.Setenv("OPENMESSAGES_SIGNAL_MAX_SNAPSHOT_BYTES", "")
	tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
		return 1024, true, nil
	}
	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDBContext(context.Background(), storeA); err != nil {
		t.Fatalf("storeA import after temp lock release: %v", err)
	}

	storeB, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New storeB: %v", err)
	}
	defer storeB.Close()
	tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
		return 256, true, nil
	}
	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDBContext(context.Background(), storeB); err == nil || !strings.Contains(err.Error(), "available temp space") {
		t.Fatalf("expected storeB import to reject on insufficient temp space, got %v", err)
	}
	if count := countSignalSnapshotTempDirs(t, snapTempRoot); count != 0 {
		t.Fatalf("expected no temp snapshot dirs after rejection, found %d", count)
	}
}
