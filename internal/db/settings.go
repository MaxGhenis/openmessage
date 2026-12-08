package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const SettingSendTypingIndicators = "send_typing_indicators"

// GetSetting returns a persisted setting value and whether it was present.
func (s *Store) GetSetting(key string) (string, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false, nil
	}
	var value string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// SetSetting persists a setting key-value pair.
func (s *Store) SetSetting(key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	nowMS := time.Now().UnixMilli()
	_, err := s.db.Exec(`
		INSERT INTO settings (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at
	`, key, value, nowMS)
	return err
}

// SendTypingIndicatorsEnabled reports whether outbound typing indicators are
// enabled. When unset, outbound typing indicators default to true.
func (s *Store) SendTypingIndicatorsEnabled() (bool, error) {
	raw, ok, err := s.GetSetting(SettingSendTypingIndicators)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, nil
	}
}

// SetSendTypingIndicatorsEnabled persists whether outbound typing indicators
// are enabled.
func (s *Store) SetSendTypingIndicatorsEnabled(enabled bool) error {
	value := "false"
	if enabled {
		value = "true"
	}
	return s.SetSetting(SettingSendTypingIndicators, value)
}
