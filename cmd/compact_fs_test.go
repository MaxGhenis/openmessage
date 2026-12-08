package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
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

// openLiveWriter opens path the way a running app would, with automatic
// checkpoints off, and writes rows whose pages so far live only in the WAL.
// It returns the writer and the page count it sees.
func openLiveWriter(t *testing.T, path string) (*sql.DB, int64) {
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
	var pages int64
	if err := writer.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatalf("page_count: %v", err)
	}
	return writer, pages
}

// A dry run beside a live writer reads the pages that so far live only in
// the WAL, through the writer's own -wal and -shm, and creates no file.
func TestCompactDryRunReadsALiveWALWithoutCreatingFiles(t *testing.T) {
	dataDir, _ := buildBloatedLegacyStore(t)
	path := filepath.Join(dataDir, legacyDatabaseName)
	mainOnly := legacyStoreStats(t, path)
	_, livePages := openLiveWriter(t, path)
	if livePages <= mainOnly.Pages {
		t.Fatalf("writer sees %d pages, want more than the main file's %d", livePages, mainOnly.Pages)
	}
	entries := dirEntries(t, dataDir)
	mainFile := fileSHA256(t, path)

	deps := testCompactDependencies(t)
	deps.httpClient = answeringBackend()
	out, err := executeCompact(context.Background(), compactOptions{dataDir: dataDir}, deps)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if out.Before == nil || out.Before.Pages != livePages || out.Before.WALBytes == 0 {
		t.Fatalf("dry run Before = %+v, want the writer's %d pages and a non-empty WAL", out.Before, livePages)
	}
	if got := dirEntries(t, dataDir); !slices.Equal(got, entries) {
		t.Errorf("dry run changed the data directory: %v -> %v", entries, got)
	}
	if fileSHA256(t, path) != mainFile {
		t.Error("dry run changed the main file")
	}
}

// A WAL without its -shm cannot be read without creating the -shm, so a dry
// run refuses it and leaves the directory as it was; --apply, which holds the
// instance lock, may create it and compacts the store.
func TestCompactDryRunRefusesAWALWithoutItsSHM(t *testing.T) {
	sourceDir, _ := buildBloatedLegacyStore(t)
	source := filepath.Join(sourceDir, legacyDatabaseName)
	writer, livePages := openLiveWriter(t, source)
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
	if !out.Applied || out.Before == nil || out.Before.Pages != livePages {
		t.Fatalf("compact --apply = %+v, want it applied over the WAL's %d pages", out, livePages)
	}
}

// A dry run over the -wal and -shm that a crashed app left behind reads
// them read-only and leaves all three files as they were.
func TestCompactDryRunReadsALeftoverWALAndSHMWithoutChangingThem(t *testing.T) {
	sourceDir, _ := buildBloatedLegacyStore(t)
	source := filepath.Join(sourceDir, legacyDatabaseName)
	writer, livePages := openLiveWriter(t, source)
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
	if out.Before == nil || out.Before.Pages != livePages {
		t.Fatalf("dry run Before = %+v, want the WAL's %d pages", out.Before, livePages)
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
