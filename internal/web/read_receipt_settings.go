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

const (
	readReceiptSettingsFilename = "read_receipts.sqlite3"

	ReadReceiptModeDefault = "default"
	ReadReceiptModeOn      = "on"
	ReadReceiptModeOff     = "off"
)

// ReadReceiptOverrideKey identifies a conversation's per-chat override by
// normalized platform and remote conversation ID.
type ReadReceiptOverrideKey struct {
	Platform             string
	RemoteConversationID string
}

// ReadReceiptSettingsSnapshot is the server-wide global read-receipt setting
// and any active per-conversation overrides.
type ReadReceiptSettingsSnapshot struct {
	GlobalDefault bool              `json:"global_default"`
	Overrides     map[string]string `json:"overrides,omitempty"`
}

type activeReadReceiptSend struct {
	keys   []ReadReceiptOverrideKey
	cancel context.CancelFunc
}

// ReadReceiptSettingsStore persists the global read-receipt toggle and per-chat
// overrides in a dedicated sidecar SQLite database and cancels in-flight
// dispatch contexts when effective consent turns off or the store closes.
type ReadReceiptSettingsStore struct {
	mu            sync.Mutex
	db            *sql.DB
	globalDefault bool
	overrides     map[ReadReceiptOverrideKey]string
	failedOff     map[ReadReceiptOverrideKey]bool
	closed        bool
	nextSendID    uint64
	activeSends   map[uint64]activeReadReceiptSend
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
	);
	CREATE TABLE IF NOT EXISTS read_receipt_overrides (
		platform TEXT NOT NULL,
		remote_conversation_id TEXT NOT NULL,
		mode TEXT NOT NULL CHECK (mode IN ('on', 'off')),
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (platform, remote_conversation_id)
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

	overrides := make(map[ReadReceiptOverrideKey]string)
	rows, err := db.Query(`SELECT platform, remote_conversation_id, mode FROM read_receipt_overrides`)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("load read receipt overrides: %w", err)
	}
	for rows.Next() {
		var platform, remoteID, mode string
		if scanErr := rows.Scan(&platform, &remoteID, &mode); scanErr != nil {
			_ = rows.Close()
			_ = db.Close()
			return nil, fmt.Errorf("scan read receipt override: %w", scanErr)
		}
		if key, ok := normalizeOverrideKey(platform, remoteID); ok && (mode == ReadReceiptModeOn || mode == ReadReceiptModeOff) {
			overrides[key] = mode
		}
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("iterate read receipt overrides: %w", rowsErr)
	}

	return &ReadReceiptSettingsStore{
		db:            db,
		globalDefault: enabledInt != 0,
		overrides:     overrides,
		failedOff:     make(map[ReadReceiptOverrideKey]bool),
		activeSends:   make(map[uint64]activeReadReceiptSend),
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
// contexts whose effective consent is now false even if SQLite persistence fails.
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
			s.cancelDisabledLocked()
		}
		return s.snapshotLocked(), fmt.Errorf("persist read receipt settings: %w", err)
	}

	s.globalDefault = enabled
	if !enabled {
		s.cancelDisabledLocked()
	}
	return s.snapshotLocked(), nil
}

// SetConversationOverride updates or clears the per-conversation override keyed
// by normalized (platform, remoteConversationID). If persisting 'off' fails, an
// in-memory fail-closed pause is latched for that conversation and active sends
// for it are canceled.
func (s *ReadReceiptSettingsStore) SetConversationOverride(platform, remoteConversationID, mode string) error {
	return s.SetConversationOverrideForPeers(platform, []string{remoteConversationID}, mode)
}

// SetConversationOverrideForPeers updates or clears per-conversation overrides
// in a single transaction, treating remoteConversationIDs[0] as the chosen chat
// and any remaining entries as linked peer chats:
//   - 'off': writes 'off' to all keys (and latches failedOff on all keys on error)
//   - 'on': writes 'on' only to the chosen chat and deletes linked peer rows
//   - 'default': deletes all keys
func (s *ReadReceiptSettingsStore) SetConversationOverrideForPeers(platform string, remoteConversationIDs []string, mode string) error {
	if s == nil {
		return errors.New("read receipt settings store unavailable")
	}
	if mode != ReadReceiptModeDefault && mode != ReadReceiptModeOn && mode != ReadReceiptModeOff {
		return fmt.Errorf("invalid read receipt mode %q", mode)
	}
	p := normalizeReadReceiptPlatform(platform)
	if p != "" && !supportsPerChatReadReceiptOverridePlatform(p) {
		return fmt.Errorf("per-chat read receipt overrides are not supported for platform %q", p)
	}
	if len(remoteConversationIDs) == 0 {
		return errors.New("platform and remote_conversation_id are required")
	}
	if _, ok := normalizeOverrideKey(platform, remoteConversationIDs[0]); !ok {
		return errors.New("platform and remote_conversation_id are required")
	}
	keys := normalizeOverrideKeys(platform, remoteConversationIDs)
	if len(keys) == 0 {
		return errors.New("platform and remote_conversation_id are required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var err error
	if s.closed || s.db == nil {
		err = errors.New("read receipt settings store is closed")
	} else {
		var tx *sql.Tx
		tx, err = s.db.Begin()
		if err == nil {
			now := time.Now().UnixMilli()
			for i, key := range keys {
				if mode == ReadReceiptModeDefault || (mode == ReadReceiptModeOn && i > 0) {
					_, err = tx.Exec(
						`DELETE FROM read_receipt_overrides WHERE platform = ? AND remote_conversation_id = ?`,
						key.Platform,
						key.RemoteConversationID,
					)
				} else {
					_, err = tx.Exec(
						`INSERT INTO read_receipt_overrides (platform, remote_conversation_id, mode, updated_at) VALUES (?, ?, ?, ?)
						 ON CONFLICT(platform, remote_conversation_id) DO UPDATE SET mode = excluded.mode, updated_at = excluded.updated_at`,
						key.Platform,
						key.RemoteConversationID,
						mode,
						now,
					)
				}
				if err != nil {
					break
				}
			}
			if err != nil {
				_ = tx.Rollback()
			} else {
				err = tx.Commit()
			}
		}
	}
	if err != nil {
		if mode == ReadReceiptModeOff {
			for _, key := range keys {
				s.failedOff[key] = true
				s.overrides[key] = ReadReceiptModeOff
			}
			s.cancelDisabledLocked()
		}
		return fmt.Errorf("persist conversation read receipt override: %w", err)
	}

	for i, key := range keys {
		delete(s.failedOff, key)
		if mode == ReadReceiptModeDefault || (mode == ReadReceiptModeOn && i > 0) {
			delete(s.overrides, key)
		} else {
			s.overrides[key] = mode
		}
	}
	s.cancelDisabledLocked()
	return nil
}

// OverrideMode returns the effective override mode ('default', 'on', or 'off')
// for (platform, remoteConversationID).
func (s *ReadReceiptSettingsStore) OverrideMode(platform, remoteConversationID string) string {
	return s.OverrideModeForPeers(platform, []string{remoteConversationID})
}

// OverrideModeForPeers returns the effective override mode across
// remoteConversationIDs using fail-closed precedence: 'off' wins over 'on',
// which wins over 'default'.
func (s *ReadReceiptSettingsStore) OverrideModeForPeers(platform string, remoteConversationIDs []string) string {
	if s == nil {
		return ReadReceiptModeDefault
	}
	keys := normalizeOverrideKeys(platform, remoteConversationIDs)
	if len(keys) == 0 {
		return ReadReceiptModeDefault
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.overrideModeForKeysLocked(keys)
}

// Overrides returns a copy of all active per-conversation overrides keyed by
// normalized (platform, remote_conversation_id).
func (s *ReadReceiptSettingsStore) Overrides() map[ReadReceiptOverrideKey]string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.overrides) == 0 && len(s.failedOff) == 0 {
		return nil
	}
	out := make(map[ReadReceiptOverrideKey]string, len(s.overrides)+len(s.failedOff))
	for k, v := range s.overrides {
		out[k] = v
	}
	for k := range s.failedOff {
		out[k] = ReadReceiptModeOff
	}
	return out
}

// EffectiveEnabled reports whether outbound read receipts are enabled for
// (platform, remoteConversationID).
func (s *ReadReceiptSettingsStore) EffectiveEnabled(platform, remoteConversationID string) bool {
	return s.EffectiveEnabledForPeers(platform, []string{remoteConversationID})
}

// EffectiveEnabledForPeers reports whether outbound read receipts are enabled
// across remoteConversationIDs using fail-closed precedence: 'off' wins over
// 'on', which wins over globalDefault.
func (s *ReadReceiptSettingsStore) EffectiveEnabledForPeers(platform string, remoteConversationIDs []string) bool {
	if s == nil {
		return true
	}
	keys := normalizeOverrideKeys(platform, remoteConversationIDs)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveEnabledKeysLocked(keys)
}

// ContextForSend returns a child context of parent that is canceled
// synchronously when GlobalEnabled becomes false or Close is called.
func (s *ReadReceiptSettingsStore) ContextForSend(parent context.Context) (context.Context, context.CancelFunc) {
	return s.ContextForConversationSend(parent, "", "")
}

// ContextForConversationSend returns a child context of parent that is canceled
// synchronously when effective consent for (platform, remoteConversationID) turns
// false or Close is called.
func (s *ReadReceiptSettingsStore) ContextForConversationSend(parent context.Context, platform, remoteConversationID string) (context.Context, context.CancelFunc) {
	return s.ContextForConversationSendPeers(parent, platform, []string{remoteConversationID})
}

// ContextForConversationSendPeers returns a child context of parent that is
// canceled synchronously when effective consent across remoteConversationIDs
// turns false or Close is called.
func (s *ReadReceiptSettingsStore) ContextForConversationSendPeers(parent context.Context, platform string, remoteConversationIDs []string) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if s == nil {
		cancel()
		return ctx, cancel
	}
	keys := normalizeOverrideKeys(platform, remoteConversationIDs)
	s.mu.Lock()
	if !s.effectiveEnabledKeysLocked(keys) {
		s.mu.Unlock()
		cancel()
		return ctx, cancel
	}
	id := s.nextSendID
	s.nextSendID++
	s.activeSends[id] = activeReadReceiptSend{keys: keys, cancel: cancel}
	s.mu.Unlock()

	return ctx, func() {
		s.mu.Lock()
		delete(s.activeSends, id)
		s.mu.Unlock()
		cancel()
	}
}

func supportsPerChatReadReceiptOverridePlatform(platform string) bool {
	return platform == "whatsapp" || platform == "signal"
}

func normalizeOverrideKey(platform, remoteConversationID string) (ReadReceiptOverrideKey, bool) {
	p := normalizeReadReceiptPlatform(platform)
	r := strings.TrimSpace(remoteConversationID)
	if !supportsPerChatReadReceiptOverridePlatform(p) || r == "" {
		return ReadReceiptOverrideKey{}, false
	}
	return ReadReceiptOverrideKey{Platform: p, RemoteConversationID: r}, true
}

func normalizeOverrideKeys(platform string, remoteConversationIDs []string) []ReadReceiptOverrideKey {
	if len(remoteConversationIDs) == 0 {
		return nil
	}
	seen := make(map[ReadReceiptOverrideKey]struct{}, len(remoteConversationIDs))
	var keys []ReadReceiptOverrideKey
	for _, rid := range remoteConversationIDs {
		if key, ok := normalizeOverrideKey(platform, rid); ok {
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys
}

func mergeReadReceiptMode(existing, incoming string) string {
	if existing == ReadReceiptModeOff || incoming == ReadReceiptModeOff {
		return ReadReceiptModeOff
	}
	if existing == ReadReceiptModeOn || incoming == ReadReceiptModeOn {
		return ReadReceiptModeOn
	}
	return incoming
}

func (s *ReadReceiptSettingsStore) overrideModeForKeysLocked(keys []ReadReceiptOverrideKey) string {
	sawOn := false
	for _, key := range keys {
		if s.failedOff[key] {
			return ReadReceiptModeOff
		}
		switch s.overrides[key] {
		case ReadReceiptModeOff:
			return ReadReceiptModeOff
		case ReadReceiptModeOn:
			sawOn = true
		}
	}
	if sawOn {
		return ReadReceiptModeOn
	}
	return ReadReceiptModeDefault
}

func (s *ReadReceiptSettingsStore) effectiveEnabledKeysLocked(keys []ReadReceiptOverrideKey) bool {
	if s.closed {
		return false
	}
	switch s.overrideModeForKeysLocked(keys) {
	case ReadReceiptModeOff:
		return false
	case ReadReceiptModeOn:
		return true
	default:
		return s.globalDefault
	}
}

func (s *ReadReceiptSettingsStore) snapshotLocked() ReadReceiptSettingsSnapshot {
	return ReadReceiptSettingsSnapshot{
		GlobalDefault: !s.closed && s.globalDefault,
	}
}

func (s *ReadReceiptSettingsStore) cancelActiveLocked() {
	for id, send := range s.activeSends {
		send.cancel()
		delete(s.activeSends, id)
	}
}

func (s *ReadReceiptSettingsStore) cancelDisabledLocked() {
	for id, send := range s.activeSends {
		if !s.effectiveEnabledKeysLocked(send.keys) {
			send.cancel()
			delete(s.activeSends, id)
		}
	}
}
