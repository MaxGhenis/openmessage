package readreceipts

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const settingSendReadReceipts = "send_read_receipts"

// ReceiptStatus records the outcome of an outbound read-receipt attempt for one
// canonical incoming message.
type ReceiptStatus string

const (
	StatusSent        ReceiptStatus = "sent"
	StatusUnsupported ReceiptStatus = "unsupported"
)

// Identity uniquely identifies an incoming message bound to its platform and
// receiving account so restored or reused remote message IDs on different
// senders, timestamps, or accounts never collide.
type Identity struct {
	Platform             string
	ReceivingAccount     string
	RemoteConversationID string
	RemoteMessageID      string
	SenderID             string
	OccurredAtMS         int64
}

// CanonicalKey returns a deterministic SHA-256 hex digest for id.
func CanonicalKey(id Identity) string {
	parts := []string{
		strings.ToLower(strings.TrimSpace(id.Platform)),
		strings.TrimSpace(id.ReceivingAccount),
		strings.TrimSpace(id.RemoteConversationID),
		strings.TrimSpace(id.RemoteMessageID),
		strings.TrimSpace(id.SenderID),
		strconv.FormatInt(id.OccurredAtMS, 10),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return hex.EncodeToString(sum[:])
}

// Store persists outbound read-receipt state and user opt-out preference in a
// dedicated sidecar SQLite database that is never watched by the v2
// dataversion.Probe, so receipt bookkeeping never triggers thread refreshes.
type Store struct {
	db                    *sql.DB
	mu                    sync.Mutex
	optOutFailedClosed    atomic.Bool
	beforeSettingsWriteFn func(enabled bool) error
}

// Open opens (or creates) the sidecar read-receipt SQLite store at path.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("open read receipts store: path is empty")
	}
	dsn := path
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		q := url.Values{}
		q.Set("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Set("_txlock", "immediate")
		dsn = "file:" + filepath.ToSlash(path) + "?" + q.Encode()
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open read receipts store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS receipt_settings (
			key           TEXT PRIMARY KEY CHECK (trim(key) <> ''),
			value         TEXT NOT NULL,
			updated_at_ms INTEGER NOT NULL CHECK (updated_at_ms >= 0)
		) STRICT;

		CREATE TABLE IF NOT EXISTS sent_read_receipts (
			canonical_key          TEXT PRIMARY KEY CHECK (length(canonical_key) = 64),
			platform               TEXT NOT NULL CHECK (platform IN ('whatsapp', 'signal')),
			receiving_account      TEXT NOT NULL CHECK (trim(receiving_account) <> ''),
			remote_conversation_id TEXT NOT NULL CHECK (trim(remote_conversation_id) <> ''),
			remote_message_id      TEXT NOT NULL CHECK (trim(remote_message_id) <> ''),
			sender_id              TEXT NOT NULL,
			occurred_at_ms         INTEGER NOT NULL CHECK (occurred_at_ms > 0),
			status                 TEXT NOT NULL CHECK (status IN ('sent', 'unsupported')),
			updated_at_ms          INTEGER NOT NULL CHECK (updated_at_ms > 0)
		) STRICT;
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize read receipts schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the underlying sidecar database connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SetBeforeSettingsWriteHookForTest installs a hook invoked inside
// SetSendReadReceiptsEnabled before committing, allowing tests to simulate
// durable persistence failures.
func (s *Store) SetBeforeSettingsWriteHookForTest(fn func(enabled bool) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeSettingsWriteFn = fn
}

// SendReadReceiptsEnabled reports whether outbound read receipts are enabled.
// It fails closed (returning false) on a nil store, prior failed opt-out
// persistence, unexpected stored value, or any database read error.
func (s *Store) SendReadReceiptsEnabled() (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("read receipts store unavailable")
	}
	if s.optOutFailedClosed.Load() {
		return false, nil
	}
	var raw string
	err := s.db.QueryRow(`SELECT value FROM receipt_settings WHERE key = ?`, settingSendReadReceipts).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		if s.optOutFailedClosed.Load() {
			return false, nil
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", settingSendReadReceipts, err)
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		if s.optOutFailedClosed.Load() {
			return false, nil
		}
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected %s value %q", settingSendReadReceipts, raw)
	}
}

// SetSendReadReceiptsEnabled durably persists the user's opt-in/opt-out choice.
// If turning receipts off fails to persist, the store latches fail-closed in
// memory so neither open tabs nor page reloads can resume sending.
func (s *Store) SetSendReadReceiptsEnabled(enabled bool) error {
	if s == nil || s.db == nil {
		return errors.New("read receipts store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	val := "false"
	if enabled {
		val = "true"
	}
	if s.beforeSettingsWriteFn != nil {
		if err := s.beforeSettingsWriteFn(enabled); err != nil {
			if !enabled {
				s.optOutFailedClosed.Store(true)
			}
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		if !enabled {
			s.optOutFailedClosed.Store(true)
		}
		return fmt.Errorf("begin settings write: %w", err)
	}
	defer tx.Rollback()

	nowMS := time.Now().UnixMilli()
	if nowMS < 0 {
		nowMS = 0
	}
	if _, err := tx.Exec(`
		INSERT INTO receipt_settings (key, value, updated_at_ms)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at_ms = excluded.updated_at_ms
	`, settingSendReadReceipts, val, nowMS); err != nil {
		if !enabled {
			s.optOutFailedClosed.Store(true)
		}
		return fmt.Errorf("persist %s: %w", settingSendReadReceipts, err)
	}
	if err := tx.Commit(); err != nil {
		if !enabled {
			s.optOutFailedClosed.Store(true)
		}
		return fmt.Errorf("commit %s: %w", settingSendReadReceipts, err)
	}
	s.optOutFailedClosed.Store(false)
	return nil
}

// HasRecorded reports whether id already has a recorded receipt outcome
// (sent or permanently unsupported).
func (s *Store) HasRecorded(id Identity) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("read receipts store unavailable")
	}
	key := CanonicalKey(id)
	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM sent_read_receipts WHERE canonical_key = ?`, key).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup read receipt %s: %w", key, err)
	}
	return true, nil
}

// RecordOutcome records a terminal receipt outcome (sent or unsupported) for id
// in the sidecar store without touching the main application databases.
func (s *Store) RecordOutcome(id Identity, status ReceiptStatus) error {
	if s == nil || s.db == nil {
		return errors.New("read receipts store unavailable")
	}
	if status != StatusSent && status != StatusUnsupported {
		return fmt.Errorf("invalid receipt status %q", status)
	}
	key := CanonicalKey(id)
	nowMS := time.Now().UnixMilli()
	if nowMS <= 0 {
		nowMS = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO sent_read_receipts (
			canonical_key,
			platform,
			receiving_account,
			remote_conversation_id,
			remote_message_id,
			sender_id,
			occurred_at_ms,
			status,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(canonical_key) DO UPDATE SET
			status = excluded.status,
			updated_at_ms = excluded.updated_at_ms
	`,
		key,
		strings.ToLower(strings.TrimSpace(id.Platform)),
		strings.TrimSpace(id.ReceivingAccount),
		strings.TrimSpace(id.RemoteConversationID),
		strings.TrimSpace(id.RemoteMessageID),
		strings.TrimSpace(id.SenderID),
		id.OccurredAtMS,
		string(status),
		nowMS,
	)
	if err != nil {
		return fmt.Errorf("record read receipt %s: %w", key, err)
	}
	return nil
}
