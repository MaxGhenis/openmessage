//go:build unix

package cmd

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"golang.org/x/sys/unix"
)

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

// liveWriter is what openLiveWriter wrote: the page count and free-page
// count the writer sees once its rows are in the WAL.
type liveWriter struct {
	pages, freePages int64
}

// openLiveWriter opens path the way a running app would, with automatic
// checkpoints off, and writes rows whose pages so far live only in the WAL.
// The rows reuse the bloated store's free pages, so the page count may stay
// the same while the free-page count falls.
func openLiveWriter(t *testing.T, path string) (*sql.DB, liveWriter) {
	t.Helper()
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	writer.SetMaxOpenConns(1)
	t.Cleanup(func() { writer.Close() })
	for _, statement := range []string{
		`PRAGMA wal_autocheckpoint=0`,
		`CREATE TABLE IF NOT EXISTS wal_only (id INTEGER PRIMARY KEY, payload BLOB)`,
	} {
		if _, err := writer.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for i := 0; i < 40; i++ {
		if _, err := writer.Exec(`INSERT INTO wal_only (payload) VALUES (randomblob(3000))`); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	var live liveWriter
	if err := writer.QueryRow(`PRAGMA page_count`).Scan(&live.pages); err != nil {
		t.Fatalf("page_count: %v", err)
	}
	if err := writer.QueryRow(`PRAGMA freelist_count`).Scan(&live.freePages); err != nil {
		t.Fatalf("freelist_count: %v", err)
	}
	return writer, live
}

// requireWALOnlyWrites fails the test unless the writer's view differs from
// the main file's, so a read that saw only the main file would be caught.
func requireWALOnlyWrites(t *testing.T, mainOnly compactFiles, live liveWriter) {
	t.Helper()
	if live.freePages >= mainOnly.FreePages {
		t.Fatalf("writer sees %d free pages, want fewer than the main file's %d", live.freePages, mainOnly.FreePages)
	}
}

func sameAsLiveWriter(stats *compactFiles, live liveWriter) bool {
	return stats != nil && stats.Pages == live.pages && stats.FreePages == live.freePages
}

const liveWriterTimeout = time.Minute

const liveWriterHelperEnv = "OPENMESSAGE_COMPACT_LIVE_WRITER"

// TestLiveWriterHelperProcess is not a test on its own: startLiveWriterProcess
// runs it in a child process, so the dry run meets a writer in another
// process, which has its own file locks and maps the -shm itself, as the app
// does. It writes, prints "ready <pages> <free pages>", and holds the store
// open until its stdin closes.
func TestLiveWriterHelperProcess(t *testing.T) {
	path := os.Getenv(liveWriterHelperEnv)
	if path == "" {
		t.Skip("run by startLiveWriterProcess")
	}
	writer, live := openLiveWriter(t, path)
	fmt.Printf("ready %d %d\n", live.pages, live.freePages)
	_, _ = io.Copy(io.Discard, os.Stdin)
	writer.Close()
}

// startLiveWriterProcess starts TestLiveWriterHelperProcess on path and
// waits until its rows are in the WAL. The child closes the store when the
// test ends.
func startLiveWriterProcess(t *testing.T, path string) liveWriter {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLiveWriterHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), liveWriterHelperEnv+"="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// A wedged child is killed after liveWriterTimeout rather than hanging
	// the test binary.
	wait := sync.OnceValue(func() error {
		stdin.Close()
		done := make(chan error, 1)
		go func() {
			_, _ = io.Copy(io.Discard, stdout)
			done <- cmd.Wait()
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(liveWriterTimeout):
			_ = cmd.Process.Kill()
			return fmt.Errorf("did not exit within %v and was killed: %v", liveWriterTimeout, <-done)
		}
	})
	t.Cleanup(func() {
		if err := wait(); err != nil {
			t.Errorf("live writer process: %v\n%s", err, stderr.String())
		}
	})
	ready := make(chan liveWriter, 1)
	go func() {
		defer close(ready)
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			var live liveWriter
			if _, err := fmt.Sscanf(lines.Text(), "ready %d %d", &live.pages, &live.freePages); err == nil {
				ready <- live
				return
			}
		}
	}()
	select {
	case live, ok := <-ready:
		if ok {
			return live
		}
	case <-time.After(liveWriterTimeout):
		_ = cmd.Process.Kill()
	}
	waitErr := wait()
	t.Fatalf("live writer process never became ready: %v\n%s", waitErr, stderr.String())
	return liveWriter{}
}

// A dry run beside a live writer in another process reads the pages that so
// far live only in the WAL, through the writer's own -wal and -shm, and
// creates or changes no file.
func TestCompactDryRunReadsALiveWALWithoutCreatingFiles(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	mainOnly := legacyStoreStats(t, path)
	live := startLiveWriterProcess(t, path)
	requireWALOnlyWrites(t, mainOnly, live)
	entries := dirEntries(t, dataDir)
	sums := map[string]string{}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		sums[suffix] = fileSHA256(t, path+suffix)
	}

	deps := testCompactDependencies(t)
	deps.httpClient = answeringBackend()
	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir}, deps)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !sameAsLiveWriter(out.Before, live) || out.Before.WALBytes == 0 {
		t.Fatalf("dry run Before = %+v, want the writer's %+v and a non-empty WAL", out.Before, live)
	}
	if got := dirEntries(t, dataDir); !slices.Equal(got, entries) {
		t.Errorf("dry run changed the data directory: %v -> %v", entries, got)
	}
	for suffix, sum := range sums {
		if fileSHA256(t, path+suffix) != sum {
			t.Errorf("dry run changed %s", path+suffix)
		}
	}
}

// A WAL without its -shm cannot be read without creating the -shm, so a dry
// run refuses it and leaves the directory as it was; --apply, which holds the
// instance lock, may create it and compacts the store.
func TestCompactDryRunRefusesAWALWithoutItsSHM(t *testing.T) {
	sourceDir, _ := buildBloatedLegacyStore(t)
	source := filepath.Join(sourceDir, legacyDatabaseName)
	mainOnly := legacyStoreStats(t, source)
	writer, live := openLiveWriter(t, source)
	requireWALOnlyWrites(t, mainOnly, live)
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, legacyDatabaseName)
	for _, suffix := range []string{"", "-wal"} {
		contents, err := os.ReadFile(source + suffix)
		if err != nil {
			t.Fatalf("read %s: %v", source+suffix, err)
		}
		if err := os.WriteFile(path+suffix, contents, 0o600); err != nil {
			t.Fatalf("write %s: %v", path+suffix, err)
		}
	}
	writer.Close()
	entries := dirEntries(t, dataDir)

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir}, testCompactDependencies(t))
	if got := ExitCode(err); got != preflightExitCode || !errors.Is(err, errWALWithoutSHM) {
		t.Fatalf("dry run = exit %d (%v), want %d for a WAL without its -shm", got, err, preflightExitCode)
	}
	if got := dirEntries(t, dataDir); !slices.Equal(got, entries) {
		t.Fatalf("dry run changed the data directory: %v -> %v", entries, got)
	}

	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, testCompactDependencies(t))
	if err != nil {
		t.Fatalf("compact --apply: %v", err)
	}
	if !out.Applied || !sameAsLiveWriter(out.Before, live) {
		t.Fatalf("compact --apply = %+v, want it applied over the WAL's %+v", out, live)
	}
}

// A dry run over the -wal and -shm that a crashed app left behind reads
// them read-only and leaves all three files as they were.
func TestCompactDryRunReadsALeftoverWALAndSHMWithoutChangingThem(t *testing.T) {
	sourceDir, _ := buildBloatedLegacyStore(t)
	source := filepath.Join(sourceDir, legacyDatabaseName)
	mainOnly := legacyStoreStats(t, source)
	writer, live := openLiveWriter(t, source)
	requireWALOnlyWrites(t, mainOnly, live)
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, legacyDatabaseName)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		contents, err := os.ReadFile(source + suffix)
		if err != nil {
			t.Fatalf("read %s: %v", source+suffix, err)
		}
		if err := os.WriteFile(path+suffix, contents, 0o600); err != nil {
			t.Fatalf("write %s: %v", path+suffix, err)
		}
	}
	writer.Close()
	entries := dirEntries(t, dataDir)
	sums := map[string]string{}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		sums[suffix] = fileSHA256(t, path+suffix)
	}

	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir}, testCompactDependencies(t))
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !sameAsLiveWriter(out.Before, live) {
		t.Fatalf("dry run Before = %+v, want the WAL's %+v", out.Before, live)
	}
	if got := dirEntries(t, dataDir); !slices.Equal(got, entries) {
		t.Errorf("dry run changed the data directory: %v -> %v", entries, got)
	}
	for suffix, sum := range sums {
		if fileSHA256(t, path+suffix) != sum {
			t.Errorf("dry run changed %s", path+suffix)
		}
	}
}

// copyWALStore copies a store whose newest rows are only in its WAL into a
// new data directory, taking the main file and the sidecars named by
// suffixes, as a crash or a copy can leave them. It returns the directory and
// the copied store's path.
func copyWALStore(t *testing.T, suffixes ...string) (string, string) {
	t.Helper()
	sourceDir, _ := buildBloatedLegacyStore(t)
	source := filepath.Join(sourceDir, legacyDatabaseName)
	mainOnly := legacyStoreStats(t, source)
	writer, live := openLiveWriter(t, source)
	requireWALOnlyWrites(t, mainOnly, live)
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, legacyDatabaseName)
	for _, suffix := range append([]string{""}, suffixes...) {
		contents, err := os.ReadFile(source + suffix)
		if err != nil {
			t.Fatalf("read %s: %v", source+suffix, err)
		}
		if err := os.WriteFile(path+suffix, contents, 0o600); err != nil {
			t.Fatalf("write %s: %v", path+suffix, err)
		}
	}
	writer.Close()
	return dataDir, path
}

// SQLite takes a 0- or 1-byte main file for empty and deletes the WAL beside
// it, even on a read-only connection, so compact refuses a main file shorter
// than one page before SQLite opens it and leaves the WAL, which may be all
// that is left of the store.
func TestCompactRefusesATruncatedMainFileAndKeepsItsWAL(t *testing.T) {
	for _, size := range []int64{0, 1, minSQLiteFileBytes - 1} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			dataDir, path := copyWALStore(t, "-wal", "-shm")
			if err := os.Truncate(path, size); err != nil {
				t.Fatalf("truncate the main file: %v", err)
			}
			sums := map[string]string{}
			for _, suffix := range []string{"-wal", "-shm"} {
				sums[suffix] = fileSHA256(t, path+suffix)
			}
			for _, apply := range []bool{false, true} {
				_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: apply}, testCompactDependencies(t))
				if got := ExitCode(err); got != preflightExitCode || !errors.Is(err, errTruncatedStore) {
					t.Fatalf("compact (apply %v) = exit %d (%v), want %d for a truncated main file", apply, got, err, preflightExitCode)
				}
				for suffix, sum := range sums {
					if _, err := os.Stat(path + suffix); err != nil {
						t.Fatalf("compact (apply %v) removed %s: %v", apply, path+suffix, err)
					}
					if fileSHA256(t, path+suffix) != sum {
						t.Errorf("compact (apply %v) changed %s", apply, path+suffix)
					}
				}
			}
		})
	}
}

// SQLite opens the -wal and -shm by name and blocks opening a FIFO, so
// compact refuses a sidecar that is not a regular file before SQLite sees it,
// in a dry run and in --apply, with or without a WAL.
func TestCompactRefusesASidecarThatIsNotARegularFile(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T) (string, string){
		"a FIFO at -wal": func(t *testing.T) (string, string) {
			dataDir, _ := buildBloatedLegacyStore(t)
			path := filepath.Join(dataDir, legacyDatabaseName)
			if err := unix.Mkfifo(path+"-wal", 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			return dataDir, path
		},
		"a FIFO at -shm": func(t *testing.T) (string, string) {
			dataDir, path := copyWALStore(t, "-wal")
			if err := unix.Mkfifo(path+"-shm", 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			return dataDir, path
		},
		// Without a WAL a dry run reads only the header, but --apply opens the
		// store through SQLite. A read-only FIFO makes SQLite's read-write
		// open of the -shm fail, and its read-only retry waits for a writer.
		"a read-only FIFO at -shm without a WAL": func(t *testing.T) (string, string) {
			dataDir, _ := buildBloatedLegacyStore(t)
			path := filepath.Join(dataDir, legacyDatabaseName)
			if err := unix.Mkfifo(path+"-shm", 0o400); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			return dataDir, path
		},
		"a symlink at -shm": func(t *testing.T) (string, string) {
			dataDir, path := copyWALStore(t, "-wal")
			target := filepath.Join(t.TempDir(), "shm")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatalf("write symlink target: %v", err)
			}
			if err := os.Symlink(target, path+"-shm"); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			return dataDir, path
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir, path := setup(t)
			entries := dirEntries(t, dataDir)
			for _, apply := range []bool{false, true} {
				deps := testCompactDependencies(t)
				done := make(chan error, 1)
				go func() {
					_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: apply}, deps)
					done <- err
				}()
				var err error
				select {
				case err = <-done:
				case <-time.After(30 * time.Second):
					// SQLite blocks opening a FIFO while it holds its
					// process-wide mutex. Open the FIFO for writing to release
					// that open, so the failure doesn't hang every later test
					// in the package.
					for _, suffix := range []string{"-wal", "-shm"} {
						if info, err := os.Lstat(path + suffix); err == nil && info.Mode()&os.ModeNamedPipe != 0 {
							_ = os.Chmod(path+suffix, 0o600)
							if f, err := os.OpenFile(path+suffix, os.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
								f.Close()
							}
						}
					}
					select {
					case <-done:
					case <-time.After(10 * time.Second):
					}
					t.Fatalf("compact (apply %v) hung opening the store", apply)
				}
				if got := ExitCode(err); got != preflightExitCode || err == nil || !strings.Contains(err.Error(), "is not a regular file") {
					t.Fatalf("compact (apply %v) = exit %d (%v), want %d refusing a sidecar that is not a regular file", apply, got, err, preflightExitCode)
				}
				// --apply takes the instance lock, which creates instance.lock,
				// before it reads the store.
				got := slices.DeleteFunc(dirEntries(t, dataDir), func(name string) bool {
					return apply && name == instanceLockName
				})
				if !slices.Equal(got, entries) {
					t.Errorf("compact (apply %v) changed the data directory: %v -> %v", apply, entries, got)
				}
			}
		})
	}
}

// A header read while a checkpoint grows the main file can count more pages
// than the size taken just before it. That is a change to retry, not a
// corrupt header; only a header that stays wrong is an error.
func TestReadStableHeaderFilesRetriesAHeaderThatOutgrewTheFile(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	pageSize := int(binary.BigEndian.Uint16(full[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	if err := os.WriteFile(path, full[:len(full)-pageSize], 0o600); err != nil {
		t.Fatalf("cut the last page: %v", err)
	}
	if _, _, err := readStableHeaderFiles(path, nil); err == nil {
		t.Fatal("readStableHeaderFiles() on a file shorter than its header = no error, want one")
	}
	restore := func() {
		if err := os.WriteFile(path, full, 0o600); err != nil {
			t.Fatalf("restore the last page: %v", err)
		}
	}
	if _, stable, err := readStableHeaderFiles(path, restore); err != nil || stable {
		t.Fatalf("readStableHeaderFiles() while the file grows = stable %v, err %v; want unstable, no error", stable, err)
	}
	if _, stable, err := readStableHeaderFiles(path, nil); err != nil || !stable {
		t.Fatalf("readStableHeaderFiles() once the file is whole = stable %v, err %v; want stable", stable, err)
	}
}

// The header read gives up on a snapshot that changed while it read, as a
// writer or a checkpoint would leave it.
func TestReadStableHeaderFilesNoticesAChangeDuringTheRead(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	if _, stable, err := readStableHeaderFiles(path, nil); err != nil || !stable {
		t.Fatalf("readStableHeaderFiles() on a closed store = stable %v, err %v; want stable", stable, err)
	}
	for name, change := range map[string]func(){
		"the WAL gains a frame": func() {
			if err := os.WriteFile(path+"-wal", []byte("frame"), 0o600); err != nil {
				t.Fatalf("create WAL: %v", err)
			}
		},
		"the main file is rewritten": func() {
			if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("touch main file: %v", err)
			}
		},
	} {
		if _, stable, err := readStableHeaderFiles(path, change); err != nil || stable {
			t.Errorf("%s: readStableHeaderFiles() = stable %v, err %v; want unstable", name, stable, err)
		}
		os.Remove(path + "-wal")
	}
}

// The header gives what SQLite reports for a store with no WAL, whatever the
// page size, auto-vacuum mode and number of free pages.
func TestSQLiteHeaderStatsMatchSQLite(t *testing.T) {
	ctx := context.Background()
	for _, pageSize := range []int{1024, 4096, 65536} {
		for _, mode := range []string{"NONE", "FULL", "INCREMENTAL"} {
			for _, vacuum := range []bool{false, true} {
				name := fmt.Sprintf("page %d %s vacuum %v", pageSize, mode, vacuum)
				path := filepath.Join(t.TempDir(), "store.db")
				raw, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatalf("%s: open: %v", name, err)
				}
				raw.SetMaxOpenConns(1)
				statements := []string{
					fmt.Sprintf("PRAGMA page_size=%d", pageSize),
					"PRAGMA auto_vacuum=" + mode,
					"PRAGMA journal_mode=WAL",
					"CREATE TABLE t (id INTEGER PRIMARY KEY, payload BLOB)",
					"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 300) INSERT INTO t (payload) SELECT randomblob(700) FROM n",
					"DELETE FROM t WHERE id % 3 != 0",
				}
				if vacuum {
					statements = append(statements, "VACUUM")
				}
				for _, statement := range statements {
					if _, err := raw.Exec(statement); err != nil {
						raw.Close()
						t.Fatalf("%s: %s: %v", name, statement, err)
					}
				}
				if err := raw.Close(); err != nil {
					t.Fatalf("%s: close: %v", name, err)
				}
				files, stable, err := readStableHeaderFiles(path, nil)
				if err != nil || !stable {
					t.Fatalf("%s: readStableHeaderFiles() = stable %v, err %v", name, stable, err)
				}
				snapshot, err := openSQLite(ctx, path, "mode=ro&immutable=1")
				if err != nil {
					t.Fatalf("%s: open snapshot: %v", name, err)
				}
				want, err := db.StorageStatsOf(ctx, snapshot)
				snapshot.Close()
				if err != nil {
					t.Fatalf("%s: StorageStatsOf(): %v", name, err)
				}
				if files.PageSize != want.PageSize || files.Pages != want.PageCount || files.FreePages != want.FreePages || files.AutoVacuum != want.AutoVacuum.String() {
					t.Errorf("%s: header gives %+v, SQLite gives %+v", name, files, want)
				}
			}
		}
	}
}

// The walk to the backup directory never follows a symlink, even a relative
// one that stays inside the filesystem, and creates nothing through one.
func TestOpenTrustedDirRefusesASymlinkedAncestor(t *testing.T) {
	base := canonicalTempDir(t)
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink("real", filepath.Join(base, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if dir, err := openTrustedDir(filepath.Join(base, "link", "child"), true); err == nil {
		dir.Close()
		t.Fatal("openTrustedDir() followed a symlinked ancestor")
	}
	if _, err := os.Lstat(filepath.Join(real, "child")); !os.IsNotExist(err) {
		t.Fatalf("openTrustedDir() created a directory through the symlink: %v", err)
	}

	dir, err := openTrustedDir(filepath.Join(real, "child", "grandchild"), true)
	if err != nil {
		t.Fatalf("openTrustedDir() on a plain path: %v", err)
	}
	dir.Close()
	info, err := os.Stat(filepath.Join(real, "child", "grandchild"))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("created directory = %v (err %v), want a private directory", info, err)
	}
}

// A destination under an untrusted ancestor is refused before any missing
// directory below that ancestor is created.
func TestCompactRefusesAnUntrustedAncestorBeforeCreatingParents(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	shared := filepath.Join(canonicalTempDir(t), "shared")
	if err := os.Mkdir(shared, 0o775); err != nil {
		t.Fatalf("mkdir shared: %v", err)
	}
	if err := os.Chmod(shared, 0o775); err != nil {
		t.Fatalf("chmod shared: %v", err)
	}
	backupDir := filepath.Join(shared, "missing", "parents", "backup")

	_, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, backupDir: backupDir, apply: true}, testCompactDependencies(t))
	if got := ExitCode(err); got != preflightExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, preflightExitCode, err)
	}
	if _, statErr := os.Lstat(filepath.Join(shared, "missing")); !os.IsNotExist(statErr) {
		t.Fatalf("compact created a parent under the untrusted directory: %v", statErr)
	}
}

// If the backup directory is swapped after compact creates it, compact stops
// before VACUUM INTO writes anything, in either directory, and leaves the
// store alone.
func TestCompactStopsWhenTheBackupDirectoryIsReplaced(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	store := fileSHA256(t, path)
	deps := testCompactDependencies(t)
	var moved string
	deps.beforeBackup = func(backupDir string) error {
		moved = backupDir + ".moved"
		if err := os.Rename(backupDir, moved); err != nil {
			return err
		}
		if err := os.Mkdir(backupDir, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(backupDir, legacyDatabaseName), nil, 0o600)
	}

	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir, apply: true}, deps)
	if got := ExitCode(err); got != verificationFailureExitCode {
		t.Fatalf("ExitCode = %d, want %d (%v)", got, verificationFailureExitCode, err)
	}
	if out.Applied || out.BackupPath != "" {
		t.Fatalf("compact went on after the swap: %+v", out)
	}
	for _, dir := range []string{strings.TrimSuffix(moved, ".moved"), moved} {
		info, err := os.Stat(filepath.Join(dir, legacyDatabaseName))
		if err != nil || info.Size() != 0 {
			t.Errorf("%s holds %v (err %v), want the empty file compact or the swap made", dir, info, err)
		}
	}
	if fileSHA256(t, path) != store {
		t.Error("compact changed the store after the swap")
	}
}

// Only a hot rollback journal stops compact: SQLite ignores a -journal that
// is empty or starts with a zero byte, as a finished transaction can leave
// one, so compact reads past it.
func TestCompactReadsPastAColdRollbackJournal(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	want := legacyStoreStats(t, path)
	for name, contents := range map[string][]byte{
		"empty":             {},
		"zeroed header":     make([]byte, 512),
		"hot (nonzero 1st)": append([]byte{0xd9}, make([]byte, 511)...),
	} {
		if err := os.WriteFile(path+"-journal", contents, 0o600); err != nil {
			t.Fatalf("%s: write journal: %v", name, err)
		}
		hot := len(contents) > 0 && contents[0] != 0
		if got, err := hotRollbackJournal(path); err != nil || got != hot {
			t.Errorf("%s: hotRollbackJournal() = %v, %v; want %v", name, got, err, hot)
		}
		got, err := readCompactFiles(context.Background(), path, false)
		if hot {
			if err == nil {
				t.Errorf("%s: readCompactFiles() read past a hot journal", name)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%s: readCompactFiles() = %+v, %v; want %+v", name, got, err, want)
		}
	}
}
