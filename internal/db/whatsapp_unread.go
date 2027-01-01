package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const whatsappReadStateRetention = 30 * 24 * time.Hour

func (s *Store) pruneExpiredWhatsAppReadState() error {
	return pruneExpiredWhatsAppReadStateExec(s.db, time.Now().UnixMilli())
}

func pruneExpiredWhatsAppReadStateExec(exec sqlExecer, nowMS int64) error {
	cutoffMS := nowMS - whatsappReadStateRetention.Milliseconds()
	_, err := exec.Exec(`DELETE FROM whatsapp_read_state WHERE unread = 0 AND at_ms < ?`, cutoffMS)
	return err
}

func reconcileConversationUnreadCountTx(tx *sql.Tx, conversationID string) (bool, error) {
	if strings.TrimSpace(conversationID) == "" {
		return false, nil
	}
	res, err := tx.Exec(`
		WITH remaining AS (
			SELECT COUNT(*) AS cnt
			FROM whatsapp_read_state rs
			JOIN messages m ON m.message_id = rs.message_id
			WHERE m.conversation_id = ?
			  AND rs.unread = 1
		)
		UPDATE conversations
		SET unread_count = (SELECT cnt FROM remaining)
		WHERE conversation_id = ?
		  AND unread_count <> (SELECT cnt FROM remaining)
	`, conversationID, conversationID)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// StoreWhatsAppEchoAndDeliveryEvidenceWithUnread atomically stores an incoming
// or self-echo WhatsApp message, updates whatsapp_read_state (skipping messages
// that were already stored, tombstoned as deleted, or already have an early
// read marker, and transferring any unread marker from a superseded
// placeholder), reconciles unread_count for all involved chats, and bumps
// last_message_ts in the same SQLite transaction.
func (s *Store) StoreWhatsAppEchoAndDeliveryEvidenceWithUnread(m *Message, countUnread bool, replacingPlaceholderID string) error {
	if m == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var alreadyExists int
	err = tx.QueryRow(`SELECT 1 FROM messages WHERE message_id = ? LIMIT 1`, m.MessageID).Scan(&alreadyExists)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	msgExists := err == nil

	if err := s.storeWhatsAppEchoAndDeliveryEvidenceTx(tx, m); err != nil {
		return err
	}
	if err := bumpConversationTimestampExec(tx, m.ConversationID, m.TimestampMS); err != nil {
		return err
	}

	if err := s.applyWhatsAppUnreadOnStoreTx(tx, m, msgExists, countUnread, replacingPlaceholderID); err != nil {
		s.logger.Error().
			Err(err).
			Str("message_id", m.MessageID).
			Str("conversation_id", m.ConversationID).
			Msg("Failed to update WhatsApp unread state; keeping stored message")
	}

	return tx.Commit()
}

func (s *Store) applyWhatsAppUnreadOnStoreTx(tx *sql.Tx, m *Message, msgExists, countUnread bool, replacingPlaceholderID string) error {
	if _, err := tx.Exec(`SAVEPOINT whatsapp_unread_sync`); err != nil {
		return err
	}
	rollback := func(err error) error {
		_, _ = tx.Exec(`ROLLBACK TO SAVEPOINT whatsapp_unread_sync`)
		_, _ = tx.Exec(`RELEASE SAVEPOINT whatsapp_unread_sync`)
		return err
	}

	if !m.IsFromMe && !msgExists {
		var tombstoned int
		err := tx.QueryRow(`SELECT 1 FROM deleted_message_tombstones WHERE message_id = ? LIMIT 1`, m.MessageID).Scan(&tombstoned)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return rollback(err)
		}
		isTombstoned := err == nil

		resEarly, err := tx.Exec(`DELETE FROM whatsapp_read_state WHERE message_id = ? AND unread = 0`, m.MessageID)
		if err != nil {
			return rollback(err)
		}
		earlyReadRows, err := resEarly.RowsAffected()
		if err != nil {
			return rollback(err)
		}
		hadEarlyRead := earlyReadRows > 0

		nowMS := time.Now().UnixMilli()
		if replacingPlaceholderID != "" {
			resPH, err := tx.Exec(`DELETE FROM whatsapp_read_state WHERE message_id = ? AND unread = 1`, replacingPlaceholderID)
			if err != nil {
				return rollback(err)
			}
			phUnreadRows, err := resPH.RowsAffected()
			if err != nil {
				return rollback(err)
			}
			if phUnreadRows > 0 && !hadEarlyRead && !isTombstoned {
				if _, err := tx.Exec(`
					INSERT INTO whatsapp_read_state (message_id, unread, at_ms)
					VALUES (?, 1, ?)
					ON CONFLICT(message_id) DO NOTHING
				`, m.MessageID, nowMS); err != nil {
					return rollback(err)
				}
			}
		} else if countUnread && !hadEarlyRead && !isTombstoned {
			if _, err := tx.Exec(`
				INSERT INTO whatsapp_read_state (message_id, unread, at_ms)
				VALUES (?, 1, ?)
				ON CONFLICT(message_id) DO NOTHING
			`, m.MessageID, nowMS); err != nil {
				return rollback(err)
			}
		}
	}

	if _, err := reconcileConversationUnreadCountTx(tx, m.ConversationID); err != nil {
		return rollback(err)
	}
	if _, err := tx.Exec(`RELEASE SAVEPOINT whatsapp_unread_sync`); err != nil {
		return rollback(err)
	}
	return nil
}

// ApplyWhatsAppSelfReadReceipt removes whatsapp_read_state rows for stored
// messages, records unread=0 markers for messages that have not arrived yet,
// prunes expired unread=0 rows, and reconciles each involved conversation's
// unread_count to its remaining unread=1 rows.
func (s *Store) ApplyWhatsAppSelfReadReceipt(messageIDs []string) (bool, error) {
	uniqueIDs := dedupeNonEmptyStrings(messageIDs)
	if len(uniqueIDs) == 0 {
		return false, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	nowMS := time.Now().UnixMilli()
	if err := pruneExpiredWhatsAppReadStateExec(tx, nowMS); err != nil {
		return false, err
	}

	involvedConvs := make(map[string]struct{})
	for _, msgID := range uniqueIDs {
		var convID string
		err := tx.QueryRow(`SELECT conversation_id FROM messages WHERE message_id = ? LIMIT 1`, msgID).Scan(&convID)
		if err == nil {
			if _, err := tx.Exec(`DELETE FROM whatsapp_read_state WHERE message_id = ?`, msgID); err != nil {
				return false, err
			}
			if convID != "" {
				involvedConvs[convID] = struct{}{}
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if _, err := tx.Exec(`
			INSERT INTO whatsapp_read_state (message_id, unread, at_ms)
			VALUES (?, 0, ?)
			ON CONFLICT(message_id) DO UPDATE SET
				unread = 0,
				at_ms = excluded.at_ms
		`, msgID, nowMS); err != nil {
			return false, err
		}
	}

	changed := false
	for convID := range involvedConvs {
		convChanged, err := reconcileConversationUnreadCountTx(tx, convID)
		if err != nil {
			return false, err
		}
		if convChanged {
			changed = true
		}
	}

	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed, nil
}

// DeleteWhatsAppMessage deletes a WhatsApp message along with any
// whatsapp_read_state entry and reconciles the conversation's unread_count
// against remaining unread=1 rows in the same transaction.
func (s *Store) DeleteWhatsAppMessage(messageID string) (string, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()

	var conversationID string
	err = tx.QueryRow(`SELECT conversation_id FROM messages WHERE message_id = ? LIMIT 1`, messageID).Scan(&conversationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	if _, err := tx.Exec(`DELETE FROM whatsapp_read_state WHERE message_id = ?`, messageID); err != nil {
		return "", false, err
	}
	if err := s.deleteMessageByIDTx(tx, messageID, true); err != nil {
		return "", false, err
	}

	unreadChanged := false
	if conversationID != "" {
		unreadChanged, err = reconcileConversationUnreadCountTx(tx, conversationID)
		if err != nil {
			return "", false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return conversationID, unreadChanged, nil
}

func dedupeNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}
