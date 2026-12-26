package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const readReceiptSettingsFilename = "read_receipts.sqlite3"

// ReadReceiptSettingsSnapshot is the server-wide global read-receipt setting.
type ReadReceiptSettingsSnapshot struct {
	GlobalDefault bool `json:"global_default"`
}

// ReadReceiptSettingsStore persists the global read-receipt toggle in a
// dedicated sidecar SQLite database and cancels in-flight dispatch contexts
// when disabled or closed.
type ReadReceiptSettingsStore struct {
	mu            sync.Mutex
	db            *sql.DB
	globalDefault bool
	closed        bool
	nextSendID    uint64
	activeSends   map[uint64]context.CancelFunc
}

// OpenReadReceiptSettingsStore opens read_receipts.sqlite3 in dataDir (0600),
// or an isolated in-memory database when dataDir is empty.
func OpenReadReceiptSettingsStore(dataDir string) (*ReadReceiptSettingsStore, error) {
	dsn := ":memory:"
	if trimmed := strings.TrimSpace(dataDir); trimmed != "" {
		absDir, err := filepath.Abs(trimmed)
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
		globalDefault: err == nil && enabledInt != 0,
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

// Snapshot returns the current effective global setting.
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
	return s.Snapshot().GlobalDefault
}

// SetGlobalDefault updates the global toggle using last-write-wins semantics.
// Disabling read receipts fails closed in memory and cancels active send
// contexts immediately even if SQLite persistence fails.
func (s *ReadReceiptSettingsStore) SetGlobalDefault(enabled bool) (ReadReceiptSettingsSnapshot, error) {
	if s == nil {
		return ReadReceiptSettingsSnapshot{}, errors.New("read receipt settings store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var err error
	if s.closed || s.db == nil {
		err = errors.New("read receipt settings store is closed")
	} else {
		enabledVal := 0
		if enabled {
			enabledVal = 1
		}
		_, err = s.db.Exec(
			`INSERT INTO read_receipt_global (id, enabled, updated_at) VALUES (1, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`,
			enabledVal,
			time.Now().UnixMilli(),
		)
	}
	if err != nil {
		if !enabled {
			s.globalDefault = false
			s.cancelActiveLocked()
		}
		return s.snapshotLocked(), fmt.Errorf("persist read receipt settings: %w", err)
	}

	s.globalDefault = enabled
	if !enabled {
		s.cancelActiveLocked()
	}
	return s.snapshotLocked(), nil
}

// ContextForSend returns a child context of parent that is canceled
// synchronously when GlobalEnabled becomes false or Close is called.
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
	if s.closed || !s.globalDefault {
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

func (s *ReadReceiptSettingsStore) snapshotLocked() ReadReceiptSettingsSnapshot {
	return ReadReceiptSettingsSnapshot{
		GlobalDefault: !s.closed && s.globalDefault,
	}
}

func (s *ReadReceiptSettingsStore) cancelActiveLocked() {
	for id, cancel := range s.activeSends {
		cancel()
		delete(s.activeSends, id)
	}
}
