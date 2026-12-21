// Package sqlite provides the clean-slate OpenMessage SQLite store.
//
// No write moves updated_at_ms backward on the tables whose CHECK requires
// updated_at_ms >= created_at_ms (accounts, devices, identities, people,
// conversations, messages, outbox, message_attachments, reactions). An UPDATE
// sets MAX(updated_at_ms, now) and an upsert sets
// MAX(<table>.updated_at_ms, excluded.updated_at_ms). A writer's time can
// predate the row it changes: it read the clock before a concurrent insert
// committed, or the wall clock stepped back. A plain now would then fail the
// CHECK. If a correct clock set the stored value, MAX also keeps the better
// time, since the write commits after the one that set it. If a clock that ran
// ahead set it, MAX keeps it until the local clock passes it, and
// updated_at_ms runs ahead of the true time by no more than that clock's lead.
//
// An upsert also binds the row it would insert with updated_at_ms no lower
// than that row's created_at_ms. SQLite checks the CHECK on that row before it
// resolves the conflict, so the clamp in DO UPDATE never runs for a caller that
// reads a row, keeps its created_at_ms and stamps updated_at_ms with an earlier
// clock. The ingest worker does that when a message stamped ahead of the local
// clock created the conversation (issue #169).
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	_ "modernc.org/sqlite"
)

const busyTimeoutMS = 5000

// journalSizeLimitBytes caps the WAL file that a checkpoint leaves behind.
// After a checkpoint SQLite writes its WAL from the start again but never
// shrinks the file, so without a limit the file keeps the largest size it
// ever reached for as long as any process keeps the store open. Once a
// checkpoint has copied every frame back and no reader still needs them, the
// next write starts the WAL over, and with this limit set its commit
// truncates the file to the limit (or to that one transaction, if larger).
const journalSizeLimitBytes = 64 << 20

var openMu sync.Mutex

// Store owns a connection pool for an OpenMessage SQLite database.
type Store struct {
	db *sql.DB

	signalSelfMu        sync.Mutex
	signalSelfCache     map[string]signalSelfCacheEntry
	signalSelfVersions  map[string]uint64
	signalSelfFullScans atomic.Int64
}

// Open opens path, configures SQLite, and migrates the database to the latest
// embedded schema version.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("open sqlite store: path is empty")
	}
	// In-process callers can race while a blank file is switching to WAL.
	// Serializing the short open/migrate path avoids transient SQLITE_BUSY
	// failures there; BEGIN IMMEDIATE still protects migration decisions from
	// other processes.
	openMu.Lock()
	defer openMu.Unlock()

	db, err := sql.Open("sqlite", storeDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite store: %w", err)
	}

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite store connection: %w", err)
	}
	if err := enableWAL(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := verifyConnectionPragmas(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := runMigrations(ctx, db, embeddedMigrations); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sqlite store: %w", err)
	}

	return &Store{db: db}, nil
}

// Close closes the store's database connections.
func (s *Store) Close() error {
	return s.db.Close()
}

// Path returns the filesystem path of the main SQLite database opened by this
// store, or "" for an in-memory database.
func (s *Store) Path() string {
	if s == nil || s.db == nil {
		return ""
	}
	rows, err := s.db.QueryContext(context.Background(), `PRAGMA database_list`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err == nil && name == "main" {
			return file
		}
	}
	return ""
}

// StoreInstanceID returns the stable identifier assigned when the store was
// first initialized.
func (s *Store) StoreInstanceID() (string, error) {
	var id string
	if err := s.db.QueryRowContext(
		context.Background(),
		`SELECT store_instance_id FROM store_metadata WHERE singleton = 1`,
	).Scan(&id); err != nil {
		return "", fmt.Errorf("read store instance ID: %w", err)
	}
	return id, nil
}

func storeDSN(path string) string {
	normalizedPath := strings.ReplaceAll(path, `\`, "/")
	if isWindowsAbsolutePath(normalizedPath) {
		normalizedPath = "/" + normalizedPath
	}

	query := make(url.Values)
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS))
	query.Add("_pragma", "foreign_keys(ON)")
	query.Add("_pragma", "synchronous(NORMAL)")
	query.Add("_pragma", fmt.Sprintf("journal_size_limit(%d)", journalSizeLimitBytes))
	// modernc.org/sqlite maps this to BEGIN IMMEDIATE for writable
	// database/sql transactions. Migration state is therefore rechecked only
	// after acquiring SQLite's write reservation.
	query.Set("_txlock", "immediate")

	return (&url.URL{
		Scheme:   "file",
		Path:     normalizedPath,
		RawQuery: query.Encode(),
	}).String()
}

func enableWAL(ctx context.Context, db *sql.DB) error {
	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&journalMode); err != nil {
		return fmt.Errorf("set sqlite journal mode to WAL: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("set sqlite journal mode to WAL: got %q", journalMode)
	}
	return nil
}

func isWindowsAbsolutePath(path string) bool {
	if len(path) < 3 {
		return false
	}
	drive := path[0]
	return ((drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')) &&
		path[1] == ':' && path[2] == '/'
}

func verifyConnectionPragmas(ctx context.Context, db *sql.DB) error {
	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		return fmt.Errorf("verify sqlite journal mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("verify sqlite journal mode: got %q, want WAL", journalMode)
	}

	checks := []struct {
		pragma string
		want   int
	}{
		{pragma: "foreign_keys", want: 1},
		{pragma: "busy_timeout", want: busyTimeoutMS},
		{pragma: "synchronous", want: 1}, // NORMAL
		{pragma: "journal_size_limit", want: journalSizeLimitBytes},
	}
	for _, check := range checks {
		var got int
		if err := db.QueryRowContext(ctx, "PRAGMA "+check.pragma).Scan(&got); err != nil {
			return fmt.Errorf("verify sqlite %s pragma: %w", check.pragma, err)
		}
		if got != check.want {
			return fmt.Errorf(
				"verify sqlite %s pragma: got %d, want %d",
				check.pragma,
				got,
				check.want,
			)
		}
	}
	return nil
}
