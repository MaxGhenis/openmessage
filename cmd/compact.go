package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
)

// rewriteFailureExitCode reports that the rewrite itself failed after the
// backup was made and checked.
const rewriteFailureExitCode = 6

type compactOptions struct {
	dataDir   string
	backupDir string
	apply     bool
}

type compactDependencies struct {
	now            func() time.Time
	version        string
	commit         string
	probeURL       string
	httpClient     *http.Client
	availableBytes func(string) (uint64, error)
	quickCheck     func(string) (string, error)
	tempDir        func() string
	// beforeBackup runs once the backup directory and its empty file exist,
	// before VACUUM INTO writes the backup. Tests replace the directory here.
	beforeBackup func(backupDir string) error
	// afterBackup runs once the backup has passed quick_check, before the
	// store is compared with it. Tests write to the store here.
	afterBackup func() error
	// beforeRewrite runs after sourceDigest matched backupDigest, just before
	// opening the store for exclusive rewrite verification. Tests write here
	// to verify CompactVerified catches late writers before VACUUM.
	beforeRewrite func() error
	// compactStore overrides store.CompactVerified in tests.
	compactStore func(context.Context, *db.Store, map[string]db.TableDigest) (db.CompactReport, map[string]db.TableDigest, error)
}

// compactFiles is the legacy store's files and pages at one moment. It holds
// sizes and counts only: compact never prints message content.
type compactFiles struct {
	FileBytes  int64  `json:"file_bytes"`
	WALBytes   int64  `json:"wal_bytes"`
	PageSize   int64  `json:"page_size"`
	Pages      int64  `json:"pages"`
	FreePages  int64  `json:"free_pages"`
	FreeBytes  int64  `json:"free_bytes"`
	AutoVacuum string `json:"auto_vacuum"`
}

// liveBytes is the space the pages in use take, which is about what a
// rewrite writes.
func (f compactFiles) liveBytes() uint64 {
	if f.Pages <= f.FreePages || f.PageSize <= 0 {
		return 0
	}
	return uint64(f.Pages-f.FreePages) * uint64(f.PageSize)
}

type compactOutput struct {
	OK           bool          `json:"ok"`
	ExitCode     int           `json:"exit_code"`
	Applied      bool          `json:"applied"`
	DatabasePath string        `json:"database_path,omitempty"`
	Before       *compactFiles `json:"before,omitempty"`
	After        *compactFiles `json:"after,omitempty"`
	// RequiredFreeBytes is the free disk --apply needs, on all filesystems
	// together, and SpaceProblem says where a dry run found too little.
	RequiredFreeBytes uint64 `json:"required_free_bytes,omitempty"`
	SpaceProblem      string `json:"space_problem,omitempty"`
	NothingToDo       bool   `json:"nothing_to_do,omitempty"`
	CheckpointOnly    bool   `json:"checkpoint_only,omitempty"`
	BackupPath        string `json:"backup_path,omitempty"`
	// Tables and Rows count what the digests compared: every ordinary
	// table, the search index's among them.
	Tables         int     `json:"tables,omitempty"`
	Rows           int64   `json:"rows,omitempty"`
	RewriteSeconds float64 `json:"rewrite_seconds,omitempty"`
	CheckpointBusy bool    `json:"checkpoint_busy,omitempty"`
	QuickCheck     string  `json:"quick_check,omitempty"`
	Error          string  `json:"error,omitempty"`
}

// RunCompact handles "openmessage compact [--apply] [--backup-dir <dir>]
// [--json]".
//
// Without --apply it only reads. With --apply it rewrites the legacy store
// with VACUUM, which returns its free pages to the filesystem and switches it
// to incremental auto-vacuum, so the daemon can return the pages that later
// deletes free (legacyFreePageReclaimer). It refuses while the app runs,
// takes and checks a backup first, and shows that every row survived.
func RunCompact(_ zerolog.Logger, args ...string) error {
	return runCompactCommand(context.Background(), args, defaultCompactDependencies(), os.Stdout, os.Stderr)
}

func runCompactCommand(ctx context.Context, args []string, deps compactDependencies, stdout, stderr io.Writer) error {
	asJSON := hasFlag(args, "--json")
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: openmessage compact [--apply] [--backup-dir <directory>] [--json]")
		fmt.Fprintln(stderr, "  without --apply, reports the legacy store's free pages and changes nothing")
		fmt.Fprintln(stderr, "  --backup-dir defaults to <data-dir>/compact-backups/<UTC-stamp>")
	}
	var opts compactOptions
	fs.BoolVar(&opts.apply, "apply", false, "rewrite the store (quit the app first)")
	fs.StringVar(&opts.backupDir, "backup-dir", "", "directory for the backup taken before the rewrite")
	fs.BoolVar(&asJSON, "json", asJSON, "write one machine-readable JSON object")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		err = newBackupError(preflightExitCode, "parse compact options: %w", err)
		return writeCompactOutput(stdout, asJSON, compactOutput{}, err)
	}
	if fs.NArg() != 0 {
		err := newBackupError(preflightExitCode, "unexpected compact argument %q", fs.Arg(0))
		return writeCompactOutput(stdout, asJSON, compactOutput{}, err)
	}
	opts.dataDir = app.DefaultDataDir()
	out, err := executeCompact(ctx, opts, deps)
	return writeCompactOutput(stdout, asJSON, out, err)
}

func defaultCompactDependencies() compactDependencies {
	commit, _ := buildRevision()
	return compactDependencies{
		now:      time.Now,
		version:  Version(),
		commit:   commit,
		probeURL: defaultBackendProbeURL(),
		httpClient: &http.Client{
			Timeout: 750 * time.Millisecond,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		availableBytes: filesystemAvailableBytes,
		quickCheck:     sqliteQuickCheck,
		tempDir:        sqliteTempDir,
	}
}

// sqliteTempDir is where SQLite puts VACUUM's temporary copy: the first
// writable directory among SQLITE_TMPDIR, TMPDIR, /var/tmp, /usr/tmp, /tmp
// and the working directory, the order SQLite's unix VFS tries.
func sqliteTempDir() string {
	for _, dir := range []string{os.Getenv("SQLITE_TMPDIR"), os.Getenv("TMPDIR"), "/var/tmp", "/usr/tmp", "/tmp"} {
		if dir == "" {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() && syscall.Access(dir, 3) == nil {
			return dir
		}
	}
	return "."
}

func executeCompact(ctx context.Context, opts compactOptions, deps compactDependencies) (compactOutput, error) {
	var out compactOutput
	if deps.now == nil || deps.httpClient == nil || deps.availableBytes == nil || deps.quickCheck == nil || deps.tempDir == nil {
		return out, newBackupError(preflightExitCode, "compact dependencies are incomplete")
	}
	createdAt := deps.now().UTC().Truncate(time.Second)
	dataDir, err := canonicalExistingDirectory(opts.dataDir)
	if err != nil {
		return out, newBackupError(preflightExitCode, "resolve OpenMessage data directory %q: %w", opts.dataDir, err)
	}
	path := filepath.Join(dataDir, legacyDatabaseName)
	out.DatabasePath = path
	dbInfo, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, newBackupError(preflightExitCode, "legacy database not found at %s", path)
		}
		return out, newBackupError(preflightExitCode, "inspect legacy database %s: %w", path, err)
	}
	if !dbInfo.Mode().IsRegular() {
		return out, newBackupError(preflightExitCode, "legacy database path is not a regular file: %s", path)
	}

	if opts.apply {
		lockPath := filepath.Join(dataDir, instanceLockName)
		lock, err := acquireInstanceLockExcluding(lockPath, instanceLockRecord{
			PID:           os.Getpid(),
			Process:       "openmessage compact",
			StartedAt:     createdAt.Format(time.RFC3339),
			BuildID:       deps.version,
			Commit:        deps.commit,
			CanonicalPath: dataDir,
			ProbeURL:      deps.probeURL,
		}, dbInfo)
		if err != nil {
			if errors.Is(err, errInstanceLockHeld) {
				return out, newBackupError(refusedRunningExitCode, "OpenMessage state is in use: %s is locked; quit the app and retry", filepath.Join(dataDir, instanceLockName))
			}
			return out, newBackupError(preflightExitCode, "acquire OpenMessage instance lock: %w", err)
		}
		defer lock.Close()
		running, probeErr := probeBackend(ctx, deps.httpClient, deps.probeURL)
		if probeErr != nil {
			return out, newBackupError(refusedRunningExitCode, "cannot rule out a running OpenMessage backend at %s: %w; quit the app and retry", deps.probeURL, probeErr)
		}
		if running {
			return out, newBackupError(refusedRunningExitCode, "OpenMessage backend is running at %s; quit the app before compacting", deps.probeURL)
		}
	}

	before, err := readCompactFiles(ctx, path, opts.apply)
	if err != nil {
		return out, newBackupError(preflightExitCode, "read the legacy store's pages: %w", err)
	}
	out.Before = &before
	if before.FreePages == 0 && before.AutoVacuum == db.AutoVacuumIncremental.String() {
		if before.FileBytes <= before.Pages*before.PageSize && before.WALBytes == 0 {
			out.NothingToDo = true
			return out, nil
		}
		// Only take the checkpoint-only fast path when there is actually a
		// non-empty WAL to checkpoint. If the WAL is already empty while the
		// main file is physically larger than its logical page count, a
		// checkpoint has no frames to backfill and a full VACUUM is required.
		if before.WALBytes > 0 {
			out.CheckpointOnly = true
			if !opts.apply {
				return out, nil
			}
			store, err := db.OpenMaintenance(path)
			if err != nil {
				return out, newBackupError(rewriteFailureExitCode, "open the legacy store for checkpoint: %w", err)
			}
			defer store.Close()
			cp, err := store.CheckpointTruncate(ctx)
			if err != nil {
				return out, newBackupError(rewriteFailureExitCode, "checkpoint the legacy store: %w", err)
			}
			out.Applied = true
			out.CheckpointBusy = cp.Busy
			if err := store.Close(); err != nil {
				return out, newBackupError(rewriteFailureExitCode, "close the checkpointed store: %w", err)
			}
			result, err := deps.quickCheck(path)
			if err != nil {
				return out, newBackupError(verificationFailureExitCode, "run quick_check on the checkpointed store: %w", err)
			}
			out.QuickCheck = result
			if result != "ok" {
				return out, newBackupError(verificationFailureExitCode, "the checkpointed store failed quick_check: %s", result)
			}
			after, err := readCompactFiles(ctx, path, true)
			if err != nil {
				return out, newBackupError(verificationFailureExitCode, "read the checkpointed store's pages: %w", err)
			}
			out.After = &after
			if !cp.Busy && (after.WALBytes > 0 || after.FileBytes > after.Pages*after.PageSize) {
				return out, newBackupError(verificationFailureExitCode,
					"checkpoint finished without shrinking the store (main file %s for %d pages, WAL %s)",
					formatByteCount(uint64(after.FileBytes)), after.Pages, formatByteCount(uint64(after.WALBytes)))
			}
			return out, nil
		}
	}

	backupDir := opts.backupDir
	if backupDir == "" {
		backupDir = filepath.Join(dataDir, "compact-backups", createdAt.Format("20060102T150405Z"))
	}
	if backupDir, err = resolveBackupDestination(dataDir, backupDir, createdAt); err != nil {
		return out, newBackupError(preflightExitCode, "resolve backup directory: %w", err)
	}
	required, spaceErr := checkCompactSpace(compactSpaceNeeds(dataDir, backupDir, deps.tempDir(), before.liveBytes()), deps.availableBytes)
	out.RequiredFreeBytes = required
	if !opts.apply {
		if spaceErr != nil {
			out.SpaceProblem = spaceErr.Error()
		}
		return out, nil
	}
	if spaceErr != nil {
		return out, newBackupError(preflightExitCode, "%w", spaceErr)
	}
	if _, err := os.Lstat(backupDir); err == nil {
		return out, newBackupError(preflightExitCode, "backup directory already exists: %s (choose a new --backup-dir; compact never overwrites a backup)", backupDir)
	} else if !os.IsNotExist(err) {
		return out, newBackupError(preflightExitCode, "inspect backup directory %s: %w", backupDir, err)
	}

	// The backup comes first, read from the store without writing to it, so
	// it holds the store as the app left it. createBackupDestination walks to
	// backupDir without following symlinks, refuses an ancestor that another
	// user could change, creates backupDir (0700) and an empty backup file
	// (0600) exclusively, and holds both open; dest.verify confirms around
	// each SQLite step that the backup's path still leads to them.
	dest, err := createBackupDestination(backupDir)
	if err != nil {
		switch {
		case errors.Is(err, errBackupDirExists):
			return out, newBackupError(preflightExitCode, "backup directory already exists: %s (choose a new --backup-dir; compact never overwrites a backup)", backupDir)
		case errors.Is(err, errCreateBackupPath):
			return out, newBackupError(backupFailureExitCode, "%w", err)
		default:
			return out, newBackupError(preflightExitCode, "%w", err)
		}
	}
	defer dest.Close()
	backupDB := dest.filePath
	if deps.beforeBackup != nil {
		if err := deps.beforeBackup(backupDir); err != nil {
			return out, newBackupError(backupFailureExitCode, "compact interrupted before the backup: %w", err)
		}
	}
	if err := dest.verify(); err != nil {
		return out, newBackupError(verificationFailureExitCode, "backup directory changed before backup: %w", err)
	}
	if err := vacuumInto(ctx, path, backupDB); err != nil {
		return out, newBackupError(backupFailureExitCode, "back up the legacy store with VACUUM INTO: %w", err)
	}
	if err := dest.verifyWritten(); err != nil {
		return out, newBackupError(verificationFailureExitCode, "backup directory changed during backup: %w", err)
	}
	out.BackupPath = backupDB
	if result, err := deps.quickCheck(backupDB); err != nil {
		return out, newBackupError(verificationFailureExitCode, "run quick_check on the backup: %w", err)
	} else if result != "ok" {
		return out, newBackupError(verificationFailureExitCode, "the backup failed quick_check: %s", result)
	}
	backupDigest, err := snapshotContentDigest(ctx, backupDB)
	if err != nil {
		return out, newBackupError(verificationFailureExitCode, "digest the backup: %w", err)
	}
	if err := dest.verify(); err != nil {
		return out, newBackupError(verificationFailureExitCode, "backup directory changed during verification: %w", err)
	}
	if deps.afterBackup != nil {
		if err := deps.afterBackup(); err != nil {
			return out, newBackupError(backupFailureExitCode, "compact interrupted after the backup: %w", err)
		}
	}
	sourceDigest, err := readOnlyContentDigest(ctx, path)
	if err != nil {
		return out, newBackupError(verificationFailureExitCode, "digest the legacy store: %w", err)
	}
	if changed := db.ChangedTables(sourceDigest, backupDigest); len(changed) > 0 {
		return out, newBackupError(verificationFailureExitCode,
			"the backup does not match the store in %d tables (%s), so nothing was rewritten: another process wrote to the store; quit every OpenMessage process and retry",
			len(changed), strings.Join(changed, ", "))
	}
	if deps.beforeRewrite != nil {
		if err := deps.beforeRewrite(); err != nil {
			return out, newBackupError(backupFailureExitCode, "compact interrupted before rewrite: %w", err)
		}
	}

	// OpenMaintenance skips migrations and deduplication so compact never
	// modifies or deletes rows before rewriting, and URI-encodes the path
	// with mode=rw so special path characters (such as '?') target the exact
	// file that was backed up. CompactVerified acquires SQLite's EXCLUSIVE
	// locking mode before re-checking backupDigest and holds it through VACUUM
	// and digestAfter so no external writer can commit at the boundary.
	store, err := db.OpenMaintenance(path)
	if err != nil {
		return out, newBackupError(rewriteFailureExitCode, "open the legacy store: %w", err)
	}
	defer store.Close()
	compactFn := deps.compactStore
	if compactFn == nil {
		compactFn = func(ctx context.Context, s *db.Store, expected map[string]db.TableDigest) (db.CompactReport, map[string]db.TableDigest, error) {
			return s.CompactVerified(ctx, expected)
		}
	}
	started := deps.now()
	report, digestAfter, err := compactFn(ctx, store, backupDigest)
	if report.Rewritten {
		out.Applied = true
		out.RewriteSeconds = deps.now().Sub(started).Seconds()
	}
	if err != nil {
		var mismatch *db.DigestMismatchError
		if errors.As(err, &mismatch) {
			return out, newBackupError(verificationFailureExitCode,
				"the legacy store changed after the backup in %d tables (%s), so nothing was rewritten: another process wrote to the store; quit every OpenMessage process and retry",
				len(mismatch.Tables), strings.Join(mismatch.Tables, ", "))
		}
		if isSQLiteBusyError(err) {
			return out, newBackupError(refusedRunningExitCode,
				"could not acquire exclusive access to the legacy store: %w; close every OpenMessage and MCP client process holding messages.db open and retry (the backup is at %s)",
				err, backupDB)
		}
		return out, newBackupError(rewriteFailureExitCode, "rewrite the legacy store: %w (the backup is at %s)", err, backupDB)
	}
	out.CheckpointBusy = report.Checkpoint.Busy
	if changed := db.ChangedTables(backupDigest, digestAfter); len(changed) > 0 {
		return out, newBackupError(verificationFailureExitCode,
			"rows changed during the rewrite in %d tables (%s); the backup is at %s", len(changed), strings.Join(changed, ", "), backupDB)
	}
	out.Tables, out.Rows = digestTotals(digestAfter)
	if err := store.Close(); err != nil {
		return out, newBackupError(rewriteFailureExitCode, "close the rewritten store: %w", err)
	}
	result, err := deps.quickCheck(path)
	if err != nil {
		return out, newBackupError(verificationFailureExitCode, "run quick_check on the rewritten store: %w (the backup is at %s)", err, backupDB)
	}
	out.QuickCheck = result
	if result != "ok" {
		return out, newBackupError(verificationFailureExitCode, "the rewritten store failed quick_check: %s (the backup is at %s)", result, backupDB)
	}
	after, err := readCompactFiles(ctx, path, true)
	if err != nil {
		return out, newBackupError(verificationFailureExitCode, "read the rewritten store's pages: %w", err)
	}
	out.After = &after
	return out, nil
}

// compactReadAttempts bounds how often readCompactFiles reads again after
// the store changed under it, and compactReadRetryDelay is the pause between
// tries when an app that is closing the store may be part way through
// removing its -shm and -wal.
const (
	compactReadAttempts   = 5
	compactReadRetryDelay = 100 * time.Millisecond
)

// minSQLiteFileBytes is SQLite's smallest page. A WAL-mode store always holds
// at least its first page in the main file, because the switch to WAL mode
// writes page 1 there.
const minSQLiteFileBytes = 512

var errTruncatedStore = errors.New("the store's main file holds less than one SQLite page, as after an interrupted copy; compact stops before SQLite opens it, because SQLite deletes a write-ahead log beside a main file it takes for empty, even when it only reads, so keep the -wal and restore the store from a backup")

var errWALWithoutSHM = errors.New("the store has a write-ahead log but no shared-memory index (-shm), as after an unclean shutdown or a copy; a dry run cannot read it without creating that file, so open and quit OpenMessage once, or run compact --apply")

// readCompactFiles reads the store's page counts and file sizes. It never
// opens the live store immutable, which would skip SQLite's locks and could
// read a main file that a checkpoint is rewriting, and, unless mayCreateSHM,
// it never asks SQLite to create a sidecar file:
//   - With no -wal file, or an empty one, every committed page is in the main
//     file, and the counts come from its header (readStableHeaderFiles).
//   - With both -wal and -shm, SQLite reads through them with readonly_shm=1,
//     which takes its usual locks and sees committed WAL frames but opens the
//     -shm read-only, so it never creates it or writes to it.
//   - A -wal without its -shm cannot be read without creating the -shm. Only
//     --apply, which holds the instance lock and has ruled out a running
//     backend, passes mayCreateSHM and lets SQLite create it.
//
// Before SQLite sees the store, it refuses a main file shorter than one page
// (SQLite takes a 0- or 1-byte file for empty and deletes the -wal beside it)
// and a -wal or -shm that is not a regular file: SQLite opens them by name and
// blocks opening a FIFO.
//
// SQLite can still touch the sidecars' metadata: an app closing the store just
// as the read opens it can leave SQLite to create an empty -wal, which it
// treats the same as no WAL; its Unix VFS gives an empty -wal or -shm the
// store's permissions and, run as root, gives the -wal and -shm the store's
// owner and group; and on a filesystem where it falls back to dot-file
// locking, it briefly creates a .lock directory.
func readCompactFiles(ctx context.Context, path string, mayCreateSHM bool) (compactFiles, error) {
	if hot, err := hotRollbackJournal(path); err != nil {
		return compactFiles{}, err
	} else if hot {
		return compactFiles{}, fmt.Errorf("%s-journal holds an interrupted write that SQLite must roll back first; open and quit OpenMessage once, then retry", path)
	}
	for attempt := 1; attempt <= compactReadAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return compactFiles{}, ctx.Err()
			case <-time.After(compactReadRetryDelay):
			}
		}
		if main, err := os.Stat(path); err != nil {
			return compactFiles{}, err
		} else if main.Size() < minSQLiteFileBytes {
			return compactFiles{}, errTruncatedStore
		}
		walExists, walBytes, err := sidecarFile(path + "-wal")
		if err != nil {
			return compactFiles{}, err
		}
		// Check the -shm even without a WAL: --apply opens the store through
		// SQLite later, and that open reaches the -shm whatever the WAL held.
		shmExists, _, err := sidecarFile(path + "-shm")
		if err != nil {
			return compactFiles{}, err
		}
		if walBytes == 0 {
			files, stable, err := readStableHeaderFiles(path, nil)
			if err != nil {
				return compactFiles{}, err
			}
			if stable {
				return files, nil
			}
			continue
		}
		if !shmExists && !mayCreateSHM {
			// A closing app removes the -shm just before the -wal, so look
			// again before calling the store unreadable.
			if attempt < compactReadAttempts {
				continue
			}
			return compactFiles{}, errWALWithoutSHM
		}
		query := "mode=ro"
		if shmExists {
			query += "&readonly_shm=1"
		}
		files, err := readCompactFilesWithSQLite(ctx, path, query)
		if err == nil {
			return files, nil
		}
		// A last connection that closes checkpoints the WAL and removes both
		// sidecars, which can land between the checks above and SQLite's open.
		walNow, walErr := pathExists(path + "-wal")
		shmNow, shmErr := pathExists(path + "-shm")
		if walErr != nil || shmErr != nil || (walNow == walExists && shmNow == shmExists) {
			return compactFiles{}, err
		}
	}
	return compactFiles{}, fmt.Errorf("the store kept changing while compact read it; quit every OpenMessage process and retry")
}

func readCompactFilesWithSQLite(ctx context.Context, path, query string) (compactFiles, error) {
	database, err := openSQLite(ctx, path, query)
	if err != nil {
		return compactFiles{}, err
	}
	defer database.Close()
	stats, err := db.StorageStatsOf(ctx, database)
	if err != nil {
		return compactFiles{}, err
	}
	files := compactFiles{
		PageSize:   stats.PageSize,
		Pages:      stats.PageCount,
		FreePages:  stats.FreePages,
		FreeBytes:  stats.FreeBytes(),
		AutoVacuum: stats.AutoVacuum.String(),
	}
	if files.FileBytes, err = fileSizeOrZero(path); err != nil {
		return compactFiles{}, err
	}
	if files.WALBytes, err = fileSizeOrZero(path + "-wal"); err != nil {
		return compactFiles{}, err
	}
	return files, nil
}

// readOnlyContentDigest digests the live store through an ordinary read-only
// connection, which takes SQLite's locks and sees committed WAL frames. SQLite
// creates missing -wal and -shm files even for a read-only connection, so only
// --apply, after it has taken the instance lock, digests the live store.
func readOnlyContentDigest(ctx context.Context, path string) (map[string]db.TableDigest, error) {
	database, err := openReadOnlySQLite(ctx, path)
	if err != nil {
		return nil, err
	}
	defer database.Close()
	return db.ContentDigestOf(ctx, database)
}

// snapshotContentDigest digests a stable snapshot, the backup compact just
// wrote into a directory it created and holds, which nothing else writes. It
// opens the file immutable, so SQLite takes no locks and creates no sidecar.
func snapshotContentDigest(ctx context.Context, path string) (map[string]db.TableDigest, error) {
	database, err := openSQLite(ctx, path, "mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	defer database.Close()
	return db.ContentDigestOf(ctx, database)
}

func openReadOnlySQLite(ctx context.Context, path string) (*sql.DB, error) {
	return openSQLite(ctx, path, "mode=ro")
}

func openSQLite(ctx context.Context, path, query string) (*sql.DB, error) {
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query}).String()
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	if _, err := database.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

func isSQLiteBusyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "sqlite_busy")
}

func fileSizeOrZero(path string) (int64, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func digestTotals(digest map[string]db.TableDigest) (tables int, rows int64) {
	for name, table := range digest {
		if name == "sqlite_schema" {
			continue
		}
		tables++
		rows += table.Rows
	}
	return tables, rows
}

type spaceNeed struct {
	dir   string
	bytes uint64
	what  string
}

// compactSpaceNeeds says where --apply writes and about how much. VACUUM INTO
// writes a copy of the pages in use to the backup; VACUUM builds another copy
// in SQLite's temporary directory and then writes the rewritten pages
// through the WAL beside the store. Each gets a margin of a tenth plus 64 MiB.
func compactSpaceNeeds(dataDir, backupDir, tempDir string, liveBytes uint64) []spaceNeed {
	need := liveBytes + liveBytes/10 + 64<<20
	return []spaceNeed{
		{dir: backupDir, bytes: need, what: "the backup"},
		{dir: tempDir, bytes: need, what: "VACUUM's temporary copy"},
		{dir: dataDir, bytes: need, what: "the WAL during the rewrite"},
	}
}

// checkCompactSpace adds up the needs that share a filesystem and checks each
// filesystem's free space. It returns the total need.
func checkCompactSpace(needs []spaceNeed, availableBytes func(string) (uint64, error)) (uint64, error) {
	type filesystem struct {
		dir   string
		bytes uint64
		what  []string
	}
	var order []*filesystem
	byDevice := make(map[uint64]*filesystem)
	var total uint64
	for _, need := range needs {
		dir, err := nearestExistingDirectory(need.dir)
		if err != nil {
			return 0, fmt.Errorf("find the filesystem for %s: %w", need.what, err)
		}
		info, err := os.Stat(dir)
		if err != nil {
			return 0, fmt.Errorf("find the filesystem for %s: %w", need.what, err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, fmt.Errorf("find the filesystem for %s: no device for %s", need.what, dir)
		}
		fs := byDevice[uint64(stat.Dev)]
		if fs == nil {
			fs = &filesystem{dir: dir}
			byDevice[uint64(stat.Dev)] = fs
			order = append(order, fs)
		}
		fs.bytes += need.bytes
		fs.what = append(fs.what, need.what)
		total += need.bytes
	}
	for _, fs := range order {
		available, err := availableBytes(fs.dir)
		if err != nil {
			return total, fmt.Errorf("check free space at %s: %w", fs.dir, err)
		}
		if available < fs.bytes {
			verb := "needs"
			if len(fs.what) > 1 {
				verb = "need"
			}
			return total, fmt.Errorf("insufficient free space at %s: %s %s about %s, but only %s is available",
				fs.dir, strings.Join(fs.what, " and "), verb, formatByteCount(fs.bytes), formatByteCount(available))
		}
	}
	return total, nil
}

func writeCompactOutput(stdout io.Writer, asJSON bool, out compactOutput, commandErr error) error {
	out.OK = commandErr == nil
	out.ExitCode = ExitCode(commandErr)
	if commandErr != nil {
		out.Error = commandErr.Error()
	}
	if asJSON {
		if err := json.NewEncoder(stdout).Encode(out); err != nil && commandErr == nil {
			return newBackupError(backupFailureExitCode, "write JSON output: %w", err)
		}
		return commandErr
	}
	writeCompactSummary(stdout, out)
	return commandErr
}

func writeCompactSummary(w io.Writer, out compactOutput) {
	if out.Before == nil {
		return
	}
	before := out.Before
	fmt.Fprintf(w, "Legacy store: %s\n", out.DatabasePath)
	switch {
	case out.NothingToDo:
		fmt.Fprintf(w, "  main file    %s, no free pages, auto_vacuum %s\n", formatByteCount(uint64(before.FileBytes)), before.AutoVacuum)
		fmt.Fprintf(w, "  WAL          %s\n", formatByteCount(uint64(before.WALBytes)))
		fmt.Fprintln(w, "Nothing to compact: the daemon returns the pages later deletes free.")
	case out.After != nil && out.Error == "" && out.BackupPath == "":
		after := out.After
		fmt.Fprintln(w, "Checkpointed the store (already incremental with no free pages):")
		fmt.Fprintf(w, "  main file    %s -> %s\n", formatByteCount(uint64(before.FileBytes)), formatByteCount(uint64(after.FileBytes)))
		fmt.Fprintf(w, "  WAL          %s -> %s\n", formatByteCount(uint64(before.WALBytes)), formatByteCount(uint64(after.WALBytes)))
		fmt.Fprintf(w, "quick_check reports %s.\n", out.QuickCheck)
		if out.CheckpointBusy {
			fmt.Fprintln(w, "Another process was reading, so part of the WAL remains; close all readers and retry.")
		}
	case out.After != nil && out.Error == "":
		after := out.After
		fmt.Fprintf(w, "Backup: %s (quick_check ok; it holds the same rows as the store)\n", out.BackupPath)
		fmt.Fprintf(w, "Rewrote the store in %.1f s:\n", out.RewriteSeconds)
		fmt.Fprintf(w, "  main file    %s -> %s\n", formatByteCount(uint64(before.FileBytes)), formatByteCount(uint64(after.FileBytes)))
		fmt.Fprintf(w, "  free pages   %s -> %s\n", formatByteCount(uint64(before.FreeBytes)), formatByteCount(uint64(after.FreeBytes)))
		fmt.Fprintf(w, "  WAL          %s -> %s\n", formatByteCount(uint64(before.WALBytes)), formatByteCount(uint64(after.WALBytes)))
		fmt.Fprintf(w, "  auto_vacuum  %s -> %s\n", before.AutoVacuum, after.AutoVacuum)
		fmt.Fprintf(w, "All %d tables kept their %d rows, and quick_check reports %s.\n", out.Tables, out.Rows, out.QuickCheck)
		if out.CheckpointBusy {
			fmt.Fprintln(w, "Another process was reading, so part of the rewrite is still in the WAL; the next checkpoint shrinks the file.")
		}
	case out.Applied && out.CheckpointOnly:
		fmt.Fprintln(w, "The checkpoint ran, but its verification checks did not pass.")
	case out.Applied:
		fmt.Fprintf(w, "The rewrite ran, but its final steps or checks did not pass; the backup is at %s.\n", out.BackupPath)
	case out.BackupPath != "":
		fmt.Fprintf(w, "Nothing was rewritten; the backup is at %s.\n", out.BackupPath)
	case out.Error == "" && out.CheckpointOnly:
		fmt.Fprintf(w, "  main file    %s (%d pages of %d bytes)\n", formatByteCount(uint64(before.FileBytes)), before.Pages, before.PageSize)
		fmt.Fprintf(w, "  WAL          %s\n", formatByteCount(uint64(before.WALBytes)))
		fmt.Fprintf(w, "  auto_vacuum  %s\n", before.AutoVacuum)
		fmt.Fprintln(w, "--apply would run a TRUNCATE checkpoint to empty the WAL (no backup or full rewrite needed). Quit the app first.")
	case out.Error == "":
		fmt.Fprintf(w, "  main file    %s (%d pages of %d bytes)\n", formatByteCount(uint64(before.FileBytes)), before.Pages, before.PageSize)
		fmt.Fprintf(w, "  free pages   %s (%d pages)\n", formatByteCount(uint64(before.FreeBytes)), before.FreePages)
		fmt.Fprintf(w, "  WAL          %s\n", formatByteCount(uint64(before.WALBytes)))
		fmt.Fprintf(w, "  auto_vacuum  %s\n", before.AutoVacuum)
		fmt.Fprintf(w, "--apply would rewrite it to about %s, switch it to incremental auto-vacuum and empty the WAL.\n", formatByteCount(before.liveBytes()))
		fmt.Fprintf(w, "It needs about %s of free disk for the backup, VACUUM's temporary copy and the WAL. Quit the app first.\n", formatByteCount(out.RequiredFreeBytes))
		if out.SpaceProblem != "" {
			fmt.Fprintf(w, "--apply would refuse now: %s\n", out.SpaceProblem)
		}
	}
}
