package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const SettingSendReadReceipts = "send_read_receipts"

type ReadReceiptCursor struct {
	ConversationID string
	LastMessageTS  int64
	LastMessageID  string
	UpdatedAt      int64
}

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

// SendReadReceiptsEnabled reports whether outbound read receipts are enabled.
// When unset, outbound read receipts default to true.
func (s *Store) SendReadReceiptsEnabled() (bool, error) {
	raw, ok, err := s.GetSetting(SettingSendReadReceipts)
	if err != nil || !ok {
		return true, err
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false, nil
	default:
		return true, nil
	}
}

// SetSendReadReceiptsEnabled persists whether outbound read receipts are enabled.
func (s *Store) SetSendReadReceiptsEnabled(enabled bool) error {
	value := "false"
	if enabled {
		value = "true"
	}
	return s.SetSetting(SettingSendReadReceipts, value)
}

// GetReadReceiptCursor returns the last outbound read-receipt watermark for a conversation.
func (s *Store) GetReadReceiptCursor(conversationID string) (*ReadReceiptCursor, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, nil
	}
	cursor := &ReadReceiptCursor{}
	err := s.db.QueryRow(`
		SELECT conversation_id, last_message_ts, last_message_id, updated_at
		FROM read_receipt_cursors
		WHERE conversation_id = ?
	`, conversationID).Scan(&cursor.ConversationID, &cursor.LastMessageTS, &cursor.LastMessageID, &cursor.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cursor, nil
}

// UpsertReadReceiptCursor monotonically advances the outbound read-receipt watermark.
func (s *Store) UpsertReadReceiptCursor(cursor ReadReceiptCursor) error {
	cursor.ConversationID = strings.TrimSpace(cursor.ConversationID)
	if cursor.ConversationID == "" || cursor.LastMessageTS <= 0 {
		return nil
	}
	if cursor.UpdatedAt <= 0 {
		cursor.UpdatedAt = time.Now().UnixMilli()
	}
	_, err := s.db.Exec(`
		INSERT INTO read_receipt_cursors (conversation_id, last_message_ts, last_message_id, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET
			last_message_ts = excluded.last_message_ts,
			last_message_id = CASE
				WHEN excluded.last_message_ts > read_receipt_cursors.last_message_ts THEN excluded.last_message_id
				WHEN excluded.last_message_id != '' THEN excluded.last_message_id
				ELSE read_receipt_cursors.last_message_id
			END,
			updated_at = excluded.updated_at
		WHERE excluded.last_message_ts > read_receipt_cursors.last_message_ts
			OR (excluded.last_message_ts = read_receipt_cursors.last_message_ts AND read_receipt_cursors.last_message_id = '' AND excluded.last_message_id != '')
	`, cursor.ConversationID, cursor.LastMessageTS, cursor.LastMessageID, cursor.UpdatedAt)
	return err
}

// SelectUnreadReceiptTargets resolves the conversation and incoming messages that
// have not yet been acknowledged with an outbound read receipt. It must be
// called before MarkConversationRead clears unread_count.
//
// Returned messages are ordered oldest-to-newest. maxTS and latestCanonicalID
// record the newest canonical message timestamp/ID observed in the thread so the
// caller can advance the watermark even when no incoming receipt needs to be sent.
func (s *Store) SelectUnreadReceiptTargets(conversationID string, limit int) (convo *Conversation, msgs []*Message, maxTS int64, latestCanonicalID string, err error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, nil, 0, "", sql.ErrNoRows
	}
	if limit <= 0 {
		limit = 50
	}
	convo, err = s.GetConversation(conversationID)
	if err != nil {
		return nil, nil, 0, "", err
	}
	cursor, err := s.GetReadReceiptCursor(conversationID)
	if err != nil {
		return nil, nil, 0, "", err
	}

	queryLimit := max(limit*2, 100)
	recent, err := s.GetMessagesByConversation(conversationID, queryLimit)
	if err != nil {
		return nil, nil, 0, "", err
	}

	var lastOutgoingTS int64
	for _, msg := range recent {
		if msg == nil {
			continue
		}
		if !strings.HasPrefix(msg.MessageID, "tmp_") && msg.TimestampMS > maxTS {
			maxTS = msg.TimestampMS
			latestCanonicalID = msg.MessageID
		}
		if msg.IsFromMe && msg.TimestampMS > lastOutgoingTS {
			lastOutgoingTS = msg.TimestampMS
		}
	}

	var selected []*Message
	if cursor != nil && cursor.LastMessageTS > 0 {
		for _, msg := range recent {
			if msg == nil || msg.IsFromMe || msg.TimestampMS <= 0 {
				continue
			}
			if msg.TimestampMS > cursor.LastMessageTS {
				selected = append(selected, msg)
				if len(selected) >= limit {
					break
				}
			}
		}
	} else if convo.UnreadCount > 0 {
		targetCount := min(convo.UnreadCount, limit)
		for _, msg := range recent {
			if msg == nil || msg.IsFromMe || msg.TimestampMS <= 0 {
				continue
			}
			if lastOutgoingTS > 0 && msg.TimestampMS <= lastOutgoingTS {
				break
			}
			selected = append(selected, msg)
			if len(selected) >= targetCount {
				break
			}
		}
	}

	// Reverse newest-first selection to chronological order.
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	if len(selected) > 0 {
		last := selected[len(selected)-1]
		if last.TimestampMS > maxTS {
			maxTS = last.TimestampMS
		}
		if !strings.HasPrefix(last.MessageID, "tmp_") {
			latestCanonicalID = last.MessageID
		}
	}
	return convo, selected, maxTS, latestCanonicalID, nil
}
