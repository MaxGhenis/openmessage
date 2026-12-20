package web

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const readReceiptSettingsFilename = "read_receipts.sqlite3"

// ErrGlobalDefaultMismatch indicates an optimistic-concurrency conflict on
// expected_global_default when updating read-receipt settings.
var ErrGlobalDefaultMismatch = errors.New("read receipt global_default changed concurrently")

// ReadReceiptSettingsSnapshot is the client-visible global read-receipt state.
type ReadReceiptSettingsSnapshot struct {
	GlobalDefault  bool   `json:"global_default"`
	Revision       uint64 `json:"revision"`
	InstanceID     string `json:"instance_id,omitempty"`
	TemporaryPause bool   `json:"temporary_pause,omitempty"`
	LastMutationID string `json:"last_mutation_id,omitempty"`
}

// ReadReceiptMutationOptions configures optimistic concurrency checks and
// mutation correlation when updating global read-receipt settings.
type ReadReceiptMutationOptions struct {
	ExpectedGlobalDefault *bool
	ExpectedRevision      *uint64
	ExpectedInstanceID    string
	MutationID            string
}

// ReadReceiptSettingsStore persists the global read-receipt toggle in a
// dedicated sidecar SQLite database with fail-closed opt-out and context
// cancellation for in-flight dispatches.
type ReadReceiptSettingsStore struct {
	writeMu        sync.Mutex
	mu             sync.Mutex
	db             *sql.DB
	instanceID     string
	globalDefault  bool
	dispatchPaused bool
	temporaryPause bool
	revision       uint64
	lastMutationID string
	closed         bool
	nextSendID     uint64
	activeSends    map[uint64]context.CancelFunc
}

func newReadReceiptInstanceID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

// OpenReadReceiptSettingsStore opens read_receipts.sqlite3 in dataDir (0600),
// or an isolated in-memory database when dataDir is empty.
func OpenReadReceiptSettingsStore(dataDir string) (*ReadReceiptSettingsStore, error) {
	dsn := ":memory:"
	if dataDir != "" {
		absDir, err := filepath.Abs(dataDir)
		if err != nil {
			return nil, fmt.Errorf("resolve read receipt settings dir: %w", err)
		}
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return nil, fmt.Errorf("create read receipt settings dir: %w", err)
		}
		dbPath := filepath.Join(absDir, readReceiptSettingsFilename)
		f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open read receipt settings file: %w", err)
		}
		_ = f.Close()
		if err := os.Chmod(dbPath, 0o600); err != nil {
			return nil, fmt.Errorf("secure read receipt settings file: %w", err)
		}
		q := make(url.Values)
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "journal_mode(DELETE)")
		q.Add("_pragma", "synchronous(FULL)")
		normalized := filepath.ToSlash(dbPath)
		if len(normalized) >= 3 && normalized[1] == ':' && normalized[2] == '/' {
			normalized = "/" + normalized
		}
		dsn = (&url.URL{Scheme: "file", Path: normalized, RawQuery: q.Encode()}).String()
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open read receipt settings db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS read_receipt_global (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		enabled INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init read receipt settings schema: %w", err)
	}

	var enabledInt int
	err = db.QueryRow(`SELECT enabled FROM read_receipt_global WHERE id = 1`).Scan(&enabledInt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = db.Close()
		return nil, fmt.Errorf("load read receipt settings: %w", err)
	}

	return &ReadReceiptSettingsStore{
		db:            db,
		instanceID:    newReadReceiptInstanceID(),
		globalDefault: err == nil && enabledInt != 0,
		revision:      1,
		activeSends:   make(map[uint64]context.CancelFunc),
	}, nil
}

// Close cancels active send contexts and closes the sidecar database.
func (s *ReadReceiptSettingsStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	s.cancelActiveLocked()
	db := s.db
	s.db = nil
	s.mu.Unlock()
	if db != nil {
		return db.Close()
	}
	return nil
}

// Snapshot returns the current effective global setting and monotonic revision.
func (s *ReadReceiptSettingsStore) Snapshot() ReadReceiptSettingsSnapshot {
	if s == nil {
		return ReadReceiptSettingsSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// GlobalEnabled reports whether outbound read receipts are currently enabled.
func (s *ReadReceiptSettingsStore) GlobalEnabled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.globalEnabledLocked()
}

// SetGlobalDefault updates the global toggle with optional optimistic concurrency
// checking. Turning receipts off latches fail-closed in-memory pause and cancels
// active send contexts even if SQLite persistence fails.
func (s *ReadReceiptSettingsStore) SetGlobalDefault(enabled bool, expected *bool) (ReadReceiptSettingsSnapshot, error) {
	return s.SetGlobalDefaultWithOptions(enabled, ReadReceiptMutationOptions{
		ExpectedGlobalDefault: expected,
	})
}

// SetGlobalDefaultWithOptions updates the global toggle with atomic checks on
// expected global_default, revision, and instance_id, and records MutationID
// on the resulting snapshot so callers can correlate SSE confirmations.
func (s *ReadReceiptSettingsStore) SetGlobalDefaultWithOptions(enabled bool, opts ReadReceiptMutationOptions) (ReadReceiptSettingsSnapshot, error) {
	if s == nil {
		return ReadReceiptSettingsSnapshot{}, errors.New("read receipt settings store unavailable")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	if opts.ExpectedInstanceID != "" && opts.ExpectedInstanceID != s.instanceID {
		snap := s.snapshotLocked()
		s.mu.Unlock()
		return snap, ErrGlobalDefaultMismatch
	}
	if opts.ExpectedRevision != nil && *opts.ExpectedRevision != s.revision {
		snap := s.snapshotLocked()
		s.mu.Unlock()
		return snap, ErrGlobalDefaultMismatch
	}
	current := s.globalEnabledLocked()
	if opts.ExpectedGlobalDefault != nil && *opts.ExpectedGlobalDefault != current {
		snap := s.snapshotLocked()
		s.mu.Unlock()
		return snap, ErrGlobalDefaultMismatch
	}
	if !enabled {
		// Latch in-memory opt-out and cancel active sends before SQLite
		// persistence so busy-timeout contention cannot let in-flight receipts
		// proceed, without publishing an intermediate temporary_pause snapshot.
		s.dispatchPaused = true
		s.cancelActiveLocked()
	}
	closed := s.closed
	db := s.db
	s.mu.Unlock()

	var err error
	if closed || db == nil {
		err = errors.New("read receipt settings store is closed")
	} else {
		enabledVal := 0
		if enabled {
			enabledVal = 1
		}
		_, err = db.Exec(
			`INSERT INTO read_receipt_global (id, enabled, updated_at) VALUES (1, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`,
			enabledVal,
			time.Now().UnixMilli(),
		)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatchPaused = false
	if err != nil {
		if !enabled {
			s.temporaryPause = true
			s.cancelActiveLocked()
			s.revision++
			s.lastMutationID = opts.MutationID
		}
		return s.snapshotLocked(), fmt.Errorf("persist read receipt settings: %w", err)
	}

	s.globalDefault = enabled
	s.temporaryPause = false
	s.revision++
	s.lastMutationID = opts.MutationID
	if !enabled {
		s.cancelActiveLocked()
	}
	return s.snapshotLocked(), nil
}

// ContextForSend returns a child context of parent that is cancelled
// synchronously when GlobalEnabled transitions to false or Close is called.
func (s *ReadReceiptSettingsStore) ContextForSend(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if s == nil {
		cancel()
		return ctx, cancel
	}
	s.mu.Lock()
	if s.closed || !s.globalEnabledLocked() {
		s.mu.Unlock()
		cancel()
		return ctx, cancel
	}
	id := s.nextSendID
	s.nextSendID++
	s.activeSends[id] = cancel
	s.mu.Unlock()

	return ctx, func() {
		s.mu.Lock()
		delete(s.activeSends, id)
		s.mu.Unlock()
		cancel()
	}
}

func (s *ReadReceiptSettingsStore) globalEnabledLocked() bool {
	return !s.closed && s.globalDefault && !s.dispatchPaused && !s.temporaryPause
}

func (s *ReadReceiptSettingsStore) snapshotLocked() ReadReceiptSettingsSnapshot {
	return ReadReceiptSettingsSnapshot{
		GlobalDefault:  !s.closed && s.globalDefault && !s.temporaryPause,
		Revision:       s.revision,
		InstanceID:     s.instanceID,
		TemporaryPause: s.temporaryPause,
		LastMutationID: s.lastMutationID,
	}
}

func (s *ReadReceiptSettingsStore) cancelActiveLocked() {
	for id, cancel := range s.activeSends {
		cancel()
		delete(s.activeSends, id)
	}
}
