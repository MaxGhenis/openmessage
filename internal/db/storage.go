package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// AutoVacuum is the store's PRAGMA auto_vacuum mode.
type AutoVacuum int

const (
	AutoVacuumNone        AutoVacuum = 0
	AutoVacuumFull        AutoVacuum = 1
	AutoVacuumIncremental AutoVacuum = 2
)

func (m AutoVacuum) String() string {
	switch m {
	case AutoVacuumNone:
		return "none"
	case AutoVacuumFull:
		return "full"
	case AutoVacuumIncremental:
		return "incremental"
	}
	return fmt.Sprintf("auto_vacuum(%d)", int(m))
}

// StorageStats is how the store's main file uses its pages. Deleted rows
// leave their pages on SQLite's freelist. Later writes reuse those pages, but
// the file only shrinks when VACUUM rewrites it or, in incremental mode,
// when ReclaimFreePages hands pages back.
type StorageStats struct {
	PageSize   int64
	PageCount  int64
	FreePages  int64
	AutoVacuum AutoVacuum
}

// FileBytes is the main file's size in SQLite's page count; the WAL is apart.
func (s StorageStats) FileBytes() int64 { return s.PageSize * s.PageCount }

// FreeBytes is the space the freelist holds.
func (s StorageStats) FreeBytes() int64 { return s.PageSize * s.FreePages }

// StorageStats reads the page counts and the auto-vacuum mode in one read
// transaction, so all four come from the same snapshot.
func (s *Store) StorageStats(ctx context.Context) (StorageStats, error) {
	return StorageStatsOf(ctx, s.db)
}

// StorageStatsOf is StorageStats for a database opened some other way, such
// as read-only, which never runs New's migrations.
func StorageStatsOf(ctx context.Context, database *sql.DB) (StorageStats, error) {
	tx, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return StorageStats{}, fmt.Errorf("read storage stats: %w", err)
	}
	defer tx.Rollback()
	return storageStats(ctx, tx)
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func storageStats(ctx context.Context, q rowQuerier) (StorageStats, error) {
	var stats StorageStats
	var mode int
	for _, read := range []struct {
		pragma string
		dest   any
	}{
		{"page_size", &stats.PageSize},
		{"page_count", &stats.PageCount},
		{"freelist_count", &stats.FreePages},
		{"auto_vacuum", &mode},
	} {
		if err := q.QueryRowContext(ctx, "PRAGMA "+read.pragma).Scan(read.dest); err != nil {
			return StorageStats{}, fmt.Errorf("read %s: %w", read.pragma, err)
		}
	}
	stats.AutoVacuum = AutoVacuum(mode)
	return stats, nil
}

// Checkpoint is the result row of PRAGMA wal_checkpoint.
type Checkpoint struct {
	// Busy reports that another connection kept the checkpoint from
	// finishing; a later checkpoint copies the remaining frames.
	Busy bool
	// LogFrames is the WAL's length in frames when the checkpoint ran, and
	// Checkpointed how many of them it copied into the main file.
	LogFrames    int64
	Checkpointed int64
}

// CompactReport is the store before and after Compact.
type CompactReport struct {
	Before     StorageStats
	After      StorageStats
	Checkpoint Checkpoint
	// Rewritten reports that VACUUM itself committed, even if a later
	// checkpoint or post-rewrite stats check returned an error.
	Rewritten bool
}

// DigestMismatchError reports that the live store's content diverged from the
// verified backup before VACUUM ran, so nothing was rewritten.
type DigestMismatchError struct {
	Tables []string
}

func (e *DigestMismatchError) Error() string {
	return fmt.Sprintf("store digest differs from expected backup in %d tables (%s)", len(e.Tables), strings.Join(e.Tables, ", "))
}

// Compact rewrites the store with VACUUM, which leaves no free pages, and
// switches it to incremental auto-vacuum, so ReclaimFreePages can hand back
// the pages that later deletes free without another rewrite. A TRUNCATE
// checkpoint then copies the rewritten pages into the main file, which
// shrinks it to the live pages, and empties the WAL.
//
// VACUUM holds the write lock until it finishes, and it needs free disk for
// a temporary copy of the live pages and for those pages again in the WAL.
// Another process's write waits busy_timeout and then fails, so only an owner
// that has ruled out a running daemon calls it (openmessage compact). Every
// row keeps its content. SQLite documents that VACUUM may renumber the rowids
// of a table without an INTEGER PRIMARY KEY. The search index messages_fts_v2
// finds messages by rowid, so openmessage compact's tests search a thinned
// store through that index after the rewrite to check that messages kept them.
func (s *Store) Compact(ctx context.Context) (CompactReport, error) {
	report, _, err := s.CompactVerified(ctx, nil)
	return report, err
}

// CompactVerified acquires SQLite's EXCLUSIVE locking mode on a pinned
// connection before reading the pre-rewrite digest so no external writer can
// commit between verifying expectedDigest and executing VACUUM. If
// expectedDigest is non-nil and any table differs, it returns a
// *DigestMismatchError before rewriting anything. It returns the post-rewrite
// content digest read under the same exclusive lock.
func (s *Store) CompactVerified(ctx context.Context, expectedDigest map[string]TableDigest) (CompactReport, map[string]TableDigest, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return CompactReport{}, nil, fmt.Errorf("compact: %w", err)
	}
	defer conn.Close()

	if expectedDigest != nil {
		var mode string
		if err := conn.QueryRowContext(ctx, "PRAGMA locking_mode=EXCLUSIVE").Scan(&mode); err != nil {
			return CompactReport{}, nil, fmt.Errorf("compact: set exclusive locking mode: %w", err)
		}
		if strings.ToLower(strings.TrimSpace(mode)) != "exclusive" {
			return CompactReport{}, nil, fmt.Errorf("compact: locking_mode = %q, want exclusive", mode)
		}
		defer func() {
			_, _ = conn.ExecContext(context.Background(), "PRAGMA locking_mode=NORMAL")
			// A statement after locking_mode=NORMAL releases the exclusive lock
			// immediately even before conn closes.
			_, _ = conn.ExecContext(context.Background(), "SELECT 1 FROM sqlite_schema LIMIT 1")
		}()
		// Acquire the EXCLUSIVE lock on the DB/WAL right now; under
		// locking_mode=EXCLUSIVE SQLite holds it across subsequent transactions
		// until locking_mode returns to NORMAL or conn closes.
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return CompactReport{}, nil, fmt.Errorf("compact: acquire exclusive lock: %w", err)
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return CompactReport{}, nil, fmt.Errorf("compact: acquire exclusive lock: %w", err)
		}
		digestBefore, err := contentDigestOnConn(ctx, conn)
		if err != nil {
			return CompactReport{}, nil, fmt.Errorf("compact: digest before rewrite: %w", err)
		}
		if changed := ChangedTables(expectedDigest, digestBefore); len(changed) > 0 {
			return CompactReport{}, nil, &DigestMismatchError{Tables: changed}
		}
	}

	var report CompactReport
	if report.Before, err = storageStats(ctx, conn); err != nil {
		return CompactReport{}, nil, fmt.Errorf("compact: %w", err)
	}
	// Turning auto-vacuum on (NONE -> INCREMENTAL) in a store that already has
	// tables takes effect only through the next VACUUM on this connection, so
	// it is set first and a failed or canceled rewrite leaves the store NONE.
	// A FULL -> INCREMENTAL change is written at once, without VACUUM, and the
	// two modes share one page format, so a FULL store switches only after
	// VACUUM commits: a failed or canceled rewrite leaves it FULL.
	switchAfterVacuum := report.Before.AutoVacuum == AutoVacuumFull
	if !switchAfterVacuum {
		if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return CompactReport{}, nil, fmt.Errorf("compact: set incremental auto-vacuum: %w", err)
		}
	}
	if s.beforeVacuumHook != nil {
		if err := s.beforeVacuumHook(ctx, conn); err != nil {
			return CompactReport{}, nil, fmt.Errorf("compact: before vacuum: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return report, nil, fmt.Errorf("compact: vacuum: %w", err)
	}
	report.Rewritten = true
	if switchAfterVacuum {
		if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return report, nil, fmt.Errorf("compact: set incremental auto-vacuum after the rewrite: %w", err)
		}
	}
	if s.afterVacuumHook != nil {
		if err := s.afterVacuumHook(ctx, conn); err != nil {
			return report, nil, fmt.Errorf("compact: after vacuum: %w", err)
		}
	}
	// A reader in another process that still holds an older snapshot keeps
	// the checkpoint from finishing. Each attempt waits busy_timeout for it,
	// so a few attempts ride out a slow reader; if one is still busy, the
	// next checkpoint copies the rest and shrinks the file then.
	for attempt := 1; ; attempt++ {
		if report.Checkpoint, err = checkpoint(ctx, conn, "TRUNCATE"); err != nil {
			return report, nil, fmt.Errorf("compact: checkpoint: %w", err)
		}
		if !report.Checkpoint.Busy || attempt == compactCheckpointAttempts {
			break
		}
	}
	if report.After, err = storageStats(ctx, conn); err != nil {
		return report, nil, fmt.Errorf("compact: %w", err)
	}
	if report.After.AutoVacuum != AutoVacuumIncremental {
		return report, nil, fmt.Errorf("compact: VACUUM left auto_vacuum %s, want incremental", report.After.AutoVacuum)
	}
	var digestAfter map[string]TableDigest
	if expectedDigest != nil {
		digestAfter, err = contentDigestOnConn(ctx, conn)
		if err != nil {
			return report, nil, fmt.Errorf("compact: digest after rewrite: %w", err)
		}
	}
	return report, digestAfter, nil
}

const (
	compactCheckpointAttempts = 3
	reclaimBusyTimeoutMS      = 100
)

func (s *Store) openMaintenanceDB(busyTimeoutMS int) (*sql.DB, error) {
	dsn := withJournalSizeLimit(withImmediateWriteTransactions(s.maintDSN))
	dsn = withDSNOption(dsn, fmt.Sprintf("_pragma=busy_timeout(%d)", busyTimeoutMS))
	maintDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	maintDB.SetMaxOpenConns(1)
	return maintDB, nil
}

// CheckpointTruncate runs a TRUNCATE WAL checkpoint (retrying up to
// compactCheckpointAttempts times if a reader briefly holds a snapshot) so an
// incremental store with zero free pages but an oversized main file or
// retained WAL can finish shrinking without needing a full backup/VACUUM.
func (s *Store) CheckpointTruncate(ctx context.Context) (Checkpoint, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("truncate checkpoint: %w", err)
	}
	defer conn.Close()
	var cp Checkpoint
	for attempt := 1; ; attempt++ {
		if cp, err = checkpoint(ctx, conn, "TRUNCATE"); err != nil {
			return Checkpoint{}, fmt.Errorf("truncate checkpoint: %w", err)
		}
		if !cp.Busy || attempt == compactCheckpointAttempts {
			break
		}
	}
	return cp, nil
}

// CheckpointPassive runs a non-blocking PASSIVE WAL checkpoint on a dedicated
// maintenance connection (for file-backed stores) so backfill and fsync I/O
// never stall the daemon's sole pooled legacy connection.
func (s *Store) CheckpointPassive(ctx context.Context) (Checkpoint, error) {
	targetDB := s.db
	if s.maintDSN != "" {
		maintDB, err := s.openMaintenanceDB(reclaimBusyTimeoutMS)
		if err != nil {
			return Checkpoint{}, fmt.Errorf("passive checkpoint: open maintenance connection: %w", err)
		}
		defer maintDB.Close()
		targetDB = maintDB
	}
	conn, err := targetDB.Conn(ctx)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("passive checkpoint: %w", err)
	}
	defer conn.Close()
	cp, err := checkpoint(ctx, conn, "PASSIVE")
	if err != nil {
		return Checkpoint{}, fmt.Errorf("passive checkpoint: %w", err)
	}
	return cp, nil
}

func checkpoint(ctx context.Context, conn *sql.Conn, mode string) (Checkpoint, error) {
	var busy int
	var result Checkpoint
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &result.LogFrames, &result.Checkpointed); err != nil {
		return Checkpoint{}, err
	}
	result.Busy = busy != 0
	return result, nil
}

// ReclaimFreePages hands up to maxPages free pages back to the filesystem
// with PRAGMA incremental_vacuum, which moves pages from the end of the file
// into free slots and truncates the file behind them, and returns how many
// pages left the freelist. For file-backed stores it runs inside a managed
// BEGIN IMMEDIATE transaction on a dedicated short-lived maintenance
// connection with a short lock wait (100 ms), so cancellation or lock
// contention can never stall or leave state behind on the daemon's sole pooled
// legacy connection, and freelist counting stays atomic with the vacuum. It
// returns only after that transaction has rolled back, even when ctx is
// canceled mid-transaction, so it never returns holding the write lock. The
// connection has closed by then too, because modernc.org/sqlite implements
// driver.SessionResetter and driver.Validator: database/sql then keeps the
// connection after a canceled transaction's rollback, conn.Close returns it
// to the maintenance pool, and that pool's deferred Close closes it, instead
// of database/sql discarding it on a goroutine of its own.
func (s *Store) ReclaimFreePages(ctx context.Context, maxPages int64) (int64, error) {
	// incremental_vacuum with a count of zero or less empties the whole
	// freelist in one statement.
	if maxPages <= 0 {
		return 0, nil
	}
	targetDB := s.db
	if s.maintDSN != "" {
		maintDB, err := s.openMaintenanceDB(reclaimBusyTimeoutMS)
		if err != nil {
			return 0, fmt.Errorf("reclaim free pages: open maintenance connection: %w", err)
		}
		defer maintDB.Close()
		targetDB = maintDB
	}
	// When ctx ends, database/sql rolls a transaction back on a goroutine of
	// its own. A transaction begun on targetDB itself would then hand its
	// connection back late, so the deferred Rollback and maintDB.Close could
	// return while SQLite still held the write lock. Begun on conn instead, it
	// holds a lock that conn.Close waits for until that rollback is done.
	conn, err := targetDB.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("reclaim free pages: %w", err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("reclaim free pages: begin immediate: %w", err)
	}
	defer tx.Rollback()
	if s.afterReclaimBeginHook != nil {
		if err := s.afterReclaimBeginHook(ctx); err != nil {
			return 0, fmt.Errorf("reclaim free pages: after begin: %w", err)
		}
	}

	before, err := storageStats(ctx, tx)
	if err != nil {
		return 0, fmt.Errorf("reclaim free pages: %w", err)
	}
	if before.AutoVacuum != AutoVacuumIncremental || before.FreePages == 0 {
		return 0, nil
	}
	// The pragma returns a row after each page it frees and frees the next
	// one only when stepped again. The driver's Exec steps a statement once,
	// so it would free a single page; reading every row frees them all.
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", maxPages))
	if err != nil {
		return 0, fmt.Errorf("reclaim free pages: %w", err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("reclaim free pages: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("reclaim free pages: %w", err)
	}
	var after int64
	if err := tx.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&after); err != nil {
		return 0, fmt.Errorf("reclaim free pages: read freelist_count: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("reclaim free pages: commit: %w", err)
	}
	return before.FreePages - after, nil
}

// TableDigest summarizes one table's rows: how many there are and a sum of
// one SHA-256 per row. The sum ignores row order and rowids, so a rewrite
// that keeps every row's values keeps the digest.
type TableDigest struct {
	Rows int64
	Sum  [sha256.Size]byte
}

// ContentDigest digests every ordinary table, the search index's shadow
// tables among them; virtual tables are skipped, since their rows live in
// those shadow tables. It reads one snapshot. openmessage compact compares
// the digests of the store, its backup, and the rewritten store.
func (s *Store) ContentDigest(ctx context.Context) (map[string]TableDigest, error) {
	return ContentDigestOf(ctx, s.db)
}

// ContentDigestOf is ContentDigest for a database opened some other way, such
// as a read-only backup.
func ContentDigestOf(ctx context.Context, database *sql.DB) (map[string]TableDigest, error) {
	tx, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("digest store content: %w", err)
	}
	defer tx.Rollback()
	return contentDigestFromQuerier(ctx, tx)
}

func contentDigestOnConn(ctx context.Context, conn *sql.Conn) (map[string]TableDigest, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("digest store content: %w", err)
	}
	defer tx.Rollback()
	return contentDigestFromQuerier(ctx, tx)
}

func contentDigestFromQuerier(ctx context.Context, tx rowQuerier) (map[string]TableDigest, error) {

	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_schema
		WHERE type = 'table' AND sql NOT LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("digest store content: list tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("digest store content: list tables: %w", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("digest store content: list tables: %w", err)
	}

	digests := make(map[string]TableDigest, len(tables)+1)
	schemaDigest, err := schemaDefinitionDigest(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("digest store content: sqlite_schema: %w", err)
	}
	digests["sqlite_schema"] = schemaDigest
	for _, table := range tables {
		digest, err := tableDigest(ctx, tx, table)
		if err != nil {
			return nil, fmt.Errorf("digest store content: %s: %w", table, err)
		}
		digests[table] = digest
	}
	return digests, nil
}

// schemaDefinitionDigest hashes every non-internal schema definition (tables,
// indexes, triggers, views) by (type, name, tbl_name, sql), omitting rootpage
// which VACUUM intentionally reassigns. This catches schema-only changes such
// as dropped or recreated indexes between backup and rewrite.
func schemaDefinitionDigest(ctx context.Context, q rowQuerier) (TableDigest, error) {
	rows, err := q.QueryContext(ctx, `SELECT type, name, tbl_name, sql FROM sqlite_schema WHERE sql IS NOT NULL`)
	if err != nil {
		return TableDigest{}, err
	}
	defer rows.Close()
	var digest TableDigest
	var lanes [sha256.Size / 8]uint64
	for rows.Next() {
		var kind, name, tblName, sqlText string
		if err := rows.Scan(&kind, &name, &tblName, &sqlText); err != nil {
			return TableDigest{}, err
		}
		hash := sha256.New()
		writeDigestValue(hash, kind)
		writeDigestValue(hash, name)
		writeDigestValue(hash, tblName)
		writeDigestValue(hash, sqlText)
		var rowSum [sha256.Size]byte
		hash.Sum(rowSum[:0])
		for i := range lanes {
			lanes[i] += binary.LittleEndian.Uint64(rowSum[i*8:])
		}
		digest.Rows++
	}
	if err := rows.Err(); err != nil {
		return TableDigest{}, err
	}
	for i, lane := range lanes {
		binary.LittleEndian.PutUint64(digest.Sum[i*8:], lane)
	}
	return digest, nil
}

func tableDigest(ctx context.Context, q rowQuerier, table string) (TableDigest, error) {
	rows, err := q.QueryContext(ctx, `SELECT * FROM "`+strings.ReplaceAll(table, `"`, `""`)+`"`)
	if err != nil {
		return TableDigest{}, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return TableDigest{}, err
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	var digest TableDigest
	var lanes [sha256.Size / 8]uint64
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return TableDigest{}, err
		}
		hash := sha256.New()
		for _, value := range values {
			writeDigestValue(hash, value)
		}
		var rowSum [sha256.Size]byte
		hash.Sum(rowSum[:0])
		// Adding the row hashes lane by lane, rather than hashing the rows
		// in sequence, makes the digest independent of row order.
		for i := range lanes {
			lanes[i] += binary.LittleEndian.Uint64(rowSum[i*8:])
		}
		digest.Rows++
	}
	if err := rows.Err(); err != nil {
		return TableDigest{}, err
	}
	for i, lane := range lanes {
		binary.LittleEndian.PutUint64(digest.Sum[i*8:], lane)
	}
	return digest, nil
}

// writeDigestValue writes a type tag and the value, length-prefixed where
// its length varies, so no two different rows serialize alike.
func writeDigestValue(hash interface{ Write([]byte) (int, error) }, value any) {
	var scratch [9]byte
	write := func(tag byte, payload []byte) {
		scratch[0] = tag
		binary.LittleEndian.PutUint64(scratch[1:], uint64(len(payload)))
		hash.Write(scratch[:])
		hash.Write(payload)
	}
	switch v := value.(type) {
	case nil:
		write('n', nil)
	case int64:
		var payload [8]byte
		binary.LittleEndian.PutUint64(payload[:], uint64(v))
		write('i', payload[:])
	case float64:
		var payload [8]byte
		binary.LittleEndian.PutUint64(payload[:], math.Float64bits(v))
		write('f', payload[:])
	case bool:
		payload := []byte{0}
		if v {
			payload[0] = 1
		}
		write('b', payload)
	case string:
		write('t', []byte(v))
	case []byte:
		write('x', v)
	case time.Time:
		write('d', []byte(v.UTC().Format(time.RFC3339Nano)))
	default:
		write('?', []byte(fmt.Sprintf("%T:%v", v, v)))
	}
}

// ChangedTables lists, sorted, the tables whose digests differ between two
// ContentDigest results, including a table present in only one of them.
func ChangedTables(before, after map[string]TableDigest) []string {
	var changed []string
	for table, digest := range before {
		if other, ok := after[table]; !ok || other != digest {
			changed = append(changed, table)
		}
	}
	for table := range after {
		if _, ok := before[table]; !ok {
			changed = append(changed, table)
		}
	}
	sort.Strings(changed)
	return changed
}
