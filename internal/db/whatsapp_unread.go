package db

import (
	"database/sql"
	"errors"
	"strings"
)

const nonNoticeUnreadMessagePredicate = `is_from_me = 0
	AND UPPER(TRIM(status)) NOT LIKE 'TOMBSTONE%'
	AND UPPER(TRIM(status)) NOT LIKE 'MESSAGE_STATUS_TOMBSTONE%'`

func isNoticeStatus(status string) bool {
	upper := strings.ToUpper(strings.TrimSpace(status))
	return strings.HasPrefix(upper, "TOMBSTONE") || strings.HasPrefix(upper, "MESSAGE_STATUS_TOMBSTONE")
}

// StoreWhatsAppEchoAndDeliveryEvidenceWithUnread atomically stores an incoming
// or self-echo WhatsApp message, replaces any matching unresolved media
// placeholder, bumps last_message_ts, and optionally increments unread_count
// by 1 in the same SQLite transaction when the incoming message is new.
func (s *Store) StoreWhatsAppEchoAndDeliveryEvidenceWithUnread(m *Message, countUnread bool) error {
	if m == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var existed int
	err = tx.QueryRow(`SELECT 1 FROM messages WHERE message_id = ? LIMIT 1`, m.MessageID).Scan(&existed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	alreadyExists := err == nil

	var placeholderID string
	if m.MediaID != "" {
		placeholder, perr := findUnresolvedWhatsAppPlaceholderAlias(tx, m.ConversationID, m.TimestampMS, m.Body, m.SourceID)
		if perr != nil {
			return perr
		}
		if placeholder != nil {
			placeholderID = placeholder.MessageID
		}
	}

	if err := s.storeWhatsAppEchoAndDeliveryEvidenceTx(tx, m); err != nil {
		return err
	}
	if placeholderID != "" {
		if err := s.deleteMessageByIDTx(tx, placeholderID, true); err != nil {
			return err
		}
	}

	if countUnread && !m.IsFromMe && !alreadyExists && placeholderID == "" {
		if _, err := tx.Exec(`
			UPDATE conversations
			SET unread_count = unread_count + 1,
				last_message_ts = CASE
					WHEN last_message_ts < ? THEN ?
					ELSE last_message_ts
				END
			WHERE conversation_id = ?
		`, m.TimestampMS, m.TimestampMS, m.ConversationID); err != nil {
			return err
		}
	} else {
		if err := bumpConversationTimestampExec(tx, m.ConversationID, m.TimestampMS); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// LowerConversationUnreadCount lowers conversations.unread_count in a single
// SQL statement to at most the number of incoming non-notice messages that are
// either strictly newer than readTSMS or at readTSMS without appearing in
// readMessageIDs. Reports whether unread_count changed.
func (s *Store) LowerConversationUnreadCount(conversationID string, readTSMS int64, readMessageIDs []string) (bool, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" || readTSMS <= 0 {
		return false, nil
	}

	uniqueIDs := dedupeNonEmptyStrings(readMessageIDs)
	args := make([]any, 0, 4+len(uniqueIDs))
	args = append(args, conversationID)

	var timeClause string
	if len(uniqueIDs) == 0 {
		timeClause = `timestamp_ms >= ?`
		args = append(args, readTSMS)
	} else {
		placeholders := make([]string, len(uniqueIDs))
		args = append(args, readTSMS, readTSMS)
		for i, id := range uniqueIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		timeClause = `(timestamp_ms > ? OR (timestamp_ms = ? AND message_id NOT IN (` + strings.Join(placeholders, ",") + `)))`
	}
	args = append(args, conversationID)

	res, err := s.db.Exec(`
		WITH remaining AS (
			SELECT COUNT(*) AS cnt
			FROM messages
			WHERE conversation_id = ?
				AND `+nonNoticeUnreadMessagePredicate+`
				AND `+timeClause+`
		)
		UPDATE conversations
		SET unread_count = MIN(unread_count, (SELECT cnt FROM remaining))
		WHERE conversation_id = ?
			AND unread_count > (SELECT cnt FROM remaining)
	`, args...)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// DeleteWhatsAppMessageAndAdjustUnread deletes a revoked WhatsApp message and
// decrements unread_count by 1 in the same transaction when the removed
// message was an unread incoming non-notice message.
func (s *Store) DeleteWhatsAppMessageAndAdjustUnread(messageID string) (string, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()

	var (
		conversationID string
		isFromMe       bool
		timestampMS    int64
		status         string
		rowID          int64
		found          bool
	)
	err = tx.QueryRow(`
		SELECT conversation_id, is_from_me, timestamp_ms, status, rowid
		FROM messages
		WHERE message_id = ?
	`, messageID).Scan(&conversationID, &isFromMe, &timestampMS, &status, &rowID)
	if err == nil {
		found = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	var newerIncoming int
	shouldAdjustUnread := found && !isFromMe && !isNoticeStatus(status) && conversationID != ""
	if shouldAdjustUnread {
		if err := tx.QueryRow(`
			SELECT COUNT(*)
			FROM messages
			WHERE conversation_id = ?
				AND `+nonNoticeUnreadMessagePredicate+`
				AND (timestamp_ms > ? OR (timestamp_ms = ? AND rowid > ?))
		`, conversationID, timestampMS, timestampMS, rowID).Scan(&newerIncoming); err != nil {
			return "", false, err
		}
	}

	if err := s.deleteMessageByIDTx(tx, messageID, true); err != nil {
		return "", false, err
	}

	unreadChanged := false
	if shouldAdjustUnread {
		res, err := tx.Exec(`
			UPDATE conversations
			SET unread_count = unread_count - 1
			WHERE conversation_id = ?
				AND unread_count > ?
		`, conversationID, newerIncoming)
		if err != nil {
			return "", false, err
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return "", false, err
		}
		unreadChanged = rows > 0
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
