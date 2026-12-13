//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	if count, err := countSignalSnapshotTempDirs(snapTempRoot); err != nil {
		t.Fatal(err)
	} else if count != 0 {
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
	cacheRoot := t.TempDir()
	setTestCacheDir(t, cacheRoot)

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

	// 1. Cross-process holder of the per-user snapshot lock blocks an import even
	// when TMPDIR differs (e.g. daemon vs CLI with custom TMPDIR on the same disk).
	storeA, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New storeA: %v", err)
	}
	defer storeA.Close()

	otherTempRoot := t.TempDir()
	tempLockPath := signalTempSnapshotLockPath(snapTempRoot)
	if otherLockPath := signalTempSnapshotLockPath(otherTempRoot); otherLockPath != tempLockPath {
		t.Fatalf("expected fixed per-user snapshot lock across TMPDIRs: %s != %s", otherLockPath, tempLockPath)
	}
	if err := os.MkdirAll(filepath.Dir(tempLockPath), 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	readyFile := filepath.Join(t.TempDir(), "ready")
	releaseFile := filepath.Join(t.TempDir(), "release")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalImportLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"TMPDIR="+otherTempRoot,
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

	// Daemon polls set SkipIfLocked=true (incremental) or SkipIfFileLocked=true (full rescan)
	// so a suspended CLI import returns ErrSignalImportLocked instead of stalling.
	if _, err := (&SignalDesktop{
		SupportDir:   supportDir,
		MyName:       "Me",
		MyAddress:    "+15550001111",
		SinceMS:      -1,
		SkipIfLocked: true,
	}).ImportFromDBContext(context.Background(), storeA); !errors.Is(err, ErrSignalImportLocked) {
		t.Fatalf("expected ErrSignalImportLocked with SkipIfLocked=true, got %v", err)
	}
	if _, err := (&SignalDesktop{
		SupportDir:       supportDir,
		MyName:           "Me",
		MyAddress:        "+15550001111",
		SinceMS:          -1,
		SkipIfFileLocked: true,
	}).ImportFromDBContext(context.Background(), storeA); !errors.Is(err, ErrSignalImportLocked) {
		t.Fatalf("expected ErrSignalImportLocked with SkipIfFileLocked=true, got %v", err)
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
		return 4 << 20, true, nil
	}
	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDBContext(context.Background(), storeA); err != nil {
		t.Fatalf("storeA import after temp lock release: %v", err)
	}

	// 2b. With SkipIfFileLocked=true (used by periodic full rescan), an in-process
	// lock holder (like the 30s incremental poll) makes the full rescan wait under
	// ctx rather than returning ErrSignalImportLocked, while SkipIfLocked=true skips.
	origLockWaitHook := signalDesktopLockWaitHook
	t.Cleanup(func() {
		signalDesktopLockWaitHook = origLockWaitHook
		select {
		case <-signalDesktopImportLock:
		default:
		}
	})
	signalDesktopImportLock <- struct{}{}
	if _, err := (&SignalDesktop{
		SupportDir:   supportDir,
		MyName:       "Me",
		MyAddress:    "+15550001111",
		SinceMS:      -1,
		SkipIfLocked: true,
	}).ImportFromDBContext(context.Background(), storeA); !errors.Is(err, ErrSignalImportLocked) {
		<-signalDesktopImportLock
		t.Fatalf("expected ErrSignalImportLocked for SkipIfLocked on in-process lock, got %v", err)
	}
	waitCtx, cancelWaitInProc := context.WithCancel(context.Background())
	defer cancelWaitInProc()
	startedWaiting := make(chan struct{})
	signalDesktopLockWaitHook = func() {
		close(startedWaiting)
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := (&SignalDesktop{
			SupportDir:       supportDir,
			MyName:           "Me",
			MyAddress:        "+15550001111",
			SinceMS:          -1,
			SkipIfFileLocked: true,
		}).ImportFromDBContext(waitCtx, storeA)
		errCh <- err
	}()
	select {
	case <-startedWaiting:
	case err := <-errCh:
		signalDesktopLockWaitHook = origLockWaitHook
		t.Fatalf("ImportFromDBContext returned before lock wait hook: %v", err)
	case <-time.After(5 * time.Second):
		signalDesktopLockWaitHook = origLockWaitHook
		t.Fatal("timed out waiting for lock wait hook")
	}
	time.Sleep(15 * time.Millisecond)
	cancelWaitInProc()
	select {
	case err := <-errCh:
		signalDesktopLockWaitHook = origLockWaitHook
		if !errors.Is(err, context.Canceled) {
			<-signalDesktopImportLock
			t.Fatalf("expected context.Canceled for SkipIfFileLocked waiting on in-process lock, got %v", err)
		}
	case <-time.After(5 * time.Second):
		signalDesktopLockWaitHook = origLockWaitHook
		<-signalDesktopImportLock
		t.Fatal("ImportFromDBContext did not return after cancel while waiting on in-process lock")
	}
	go func() {
		time.Sleep(25 * time.Millisecond)
		<-signalDesktopImportLock
	}()
	if _, err := (&SignalDesktop{
		SupportDir:       supportDir,
		MyName:           "Me",
		MyAddress:        "+15550001111",
		SinceMS:          -1,
		SkipIfFileLocked: true,
	}).ImportFromDBContext(context.Background(), storeA); err != nil {
		t.Fatalf("expected SkipIfFileLocked to wait for in-process lock release and succeed, got %v", err)
	}

	storeB, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New storeB: %v", err)
	}
	defer storeB.Close()
	tempDirAvailableBytesFn = func(string) (uint64, bool, error) {
		return 512 << 10, true, nil
	}
	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDBContext(context.Background(), storeB); err == nil || !strings.Contains(err.Error(), "available temp space") {
		t.Fatalf("expected storeB import to reject on insufficient temp space, got %v", err)
	}
	if count, err := countSignalSnapshotTempDirs(snapTempRoot); err != nil {
		t.Fatal(err)
	} else if count != 0 {
		t.Fatalf("expected no temp snapshot dirs after rejection, found %d", count)
	}
}

func TestSignalDesktopTempSnapshotLockEdgeCases(t *testing.T) {
	t.Run("handles TMPDIR ending in a space when cache dir is unavailable", func(t *testing.T) {
		parent := t.TempDir()
		spacedTmp := filepath.Join(parent, "tmp with space ")
		if err := os.MkdirAll(spacedTmp, 0o700); err != nil {
			t.Fatalf("mkdir spaced tmp: %v", err)
		}
		setTestTempRoot(t, spacedTmp)
		setTestCacheDir(t, "")

		lockPath := signalTempSnapshotLockPath(os.TempDir())
		if filepath.Dir(lockPath) != filepath.Clean(spacedTmp) && filepath.Dir(lockPath) != spacedTmp {
			t.Fatalf("lockPath = %q, want under untrimmed %q", lockPath, spacedTmp)
		}
		lock, err := acquireSignalTempSnapshotLock(context.Background(), os.TempDir())
		if err != nil {
			t.Fatalf("acquireSignalTempSnapshotLock(spaced TMPDIR): %v", err)
		}
		if lock == nil {
			t.Fatal("expected non-nil temp snapshot lock")
		}
		if err := lock.Close(); err != nil {
			t.Fatalf("close temp snapshot lock: %v", err)
		}
	})

	t.Run("skips shared lock with warning when another user owns fallback lock file", func(t *testing.T) {
		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		setTestCacheDir(t, "")

		fallbackLock := signalTempSnapshotFallbackLockPath(snapTempRoot)
		if err := os.WriteFile(fallbackLock, []byte("other-user"), 0o600); err != nil {
			t.Fatalf("write lock file: %v", err)
		}

		origOwned := isOwnedLockFileFn
		origWarn := signalSnapshotWarnf
		t.Cleanup(func() {
			isOwnedLockFileFn = origOwned
			signalSnapshotWarnf = origWarn
		})
		isOwnedLockFileFn = func(os.FileInfo) bool { return false }
		var warned string
		signalSnapshotWarnf = func(format string, args ...any) {
			warned = fmt.Sprintf(format, args...)
		}

		lock, err := acquireSignalTempSnapshotLock(context.Background(), snapTempRoot)
		if err != nil {
			t.Fatalf("expected non-owned shared lock to be skipped, got err: %v", err)
		}
		if lock != nil {
			_ = lock.Close()
			t.Fatal("expected nil closer when shared lock is skipped")
		}
		if !strings.Contains(warned, "skipping shared Signal temp snapshot lock") {
			t.Fatalf("expected warning log when skipping non-owned lock, got %q", warned)
		}
	})

	t.Run("temp lock wait does not consume snapshot copy deadline", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
			t.Fatalf("write db: %v", err)
		}

		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		setTestCacheDir(t, t.TempDir())

		origTimeout := snapshotCopyTimeout
		t.Cleanup(func() { snapshotCopyTimeout = origTimeout })
		snapshotCopyTimeout = 60 * time.Millisecond

		signalSnapshotTempLock <- struct{}{}
		go func() {
			time.Sleep(90 * time.Millisecond)
			<-signalSnapshotTempLock
		}()

		snapDB, _, cleanup, err := snapshotSQLiteFilesWithMeta(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("expected snapshot copy to succeed after 90ms lock wait despite 60ms copy timeout, got %v", err)
		}
		defer cleanup()
		if _, err := os.Stat(snapDB); err != nil {
			t.Fatalf("stat snapDB: %v", err)
		}
	})

	t.Run("falls back to temp-root lock when cache-dir lock open fails with EROFS", func(t *testing.T) {
		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		cacheRoot := t.TempDir()
		setTestCacheDir(t, cacheRoot)

		cacheLockDir := filepath.Join(cacheRoot, "openmessage")
		if err := os.MkdirAll(cacheLockDir, 0o700); err != nil {
			t.Fatalf("mkdir cache lock dir: %v", err)
		}
		cacheLockPath := filepath.Join(cacheLockDir, ".signal-desktop-snapshot.lock")
		fallbackPath := signalTempSnapshotFallbackLockPath(snapTempRoot)

		origOpen := openSignalImportLockFileFn
		t.Cleanup(func() { openSignalImportLockFileFn = origOpen })
		var opened []string
		openSignalImportLockFileFn = func(path string) (*os.File, error) {
			opened = append(opened, path)
			if path == cacheLockPath {
				return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EROFS}
			}
			return origOpen(path)
		}

		lock, err := acquireSignalTempSnapshotLock(context.Background(), snapTempRoot)
		if err != nil {
			t.Fatalf("expected fallback to temp-root lock on cache EROFS, got %v", err)
		}
		if lock == nil {
			t.Fatal("expected non-nil fallback temp snapshot lock")
		}
		_ = lock.Close()

		if len(opened) != 2 || opened[0] != cacheLockPath || opened[1] != fallbackPath {
			t.Fatalf("opened lock paths = %v, want [%s %s]", opened, cacheLockPath, fallbackPath)
		}
	})

	t.Run("returns lock-wait error without falling back when cache-dir lock is contended", func(t *testing.T) {
		snapTempRoot := t.TempDir()
		setTestTempRoot(t, snapTempRoot)
		cacheRoot := t.TempDir()
		setTestCacheDir(t, cacheRoot)

		holder, err := acquireSignalTempSnapshotLock(context.Background(), snapTempRoot)
		if err != nil || holder == nil {
			t.Fatalf("acquire initial cache lock: lock=%v err=%v", holder, err)
		}
		defer holder.Close()

		waitCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		if _, err := acquireSignalTempSnapshotLock(waitCtx, snapTempRoot); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded when cache lock is contended, got %v", err)
		}
		fallbackPath := signalTempSnapshotFallbackLockPath(snapTempRoot)
		if _, err := os.Stat(fallbackPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected fallback lock %s not to be opened on lock-wait timeout, stat err=%v", fallbackPath, err)
		}
	})
}
