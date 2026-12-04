package db

import (
	"database/sql"
	"strings"
	"time"
)

const googlePendingSchema = `
	CREATE TABLE IF NOT EXISTS google_pending_texts (
		tmp_id TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL,
		body TEXT NOT NULL,
		reply_to_id TEXT NOT NULL,
		started_at INTEGER NOT NULL,
		acknowledged INTEGER NOT NULL DEFAULT 0,
		canonical_id TEXT NOT NULL DEFAULT '',
		next_pull INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS google_pending_texts_thread
		ON google_pending_texts(conversation_id, started_at);
	CREATE UNIQUE INDEX IF NOT EXISTS google_pending_texts_echo
		ON google_pending_texts(canonical_id) WHERE canonical_id != '';
`

// StageGoogleText records an invisible receipt before dispatch so an echo
// received before the ACK can still reconcile. No recovery path dispatches it.
func (s *Store) StageGoogleText(tmpID, thread, body, replyTo string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	if _, err := tx.Exec(`DELETE FROM google_pending_texts WHERE started_at < ?
		AND (acknowledged = 0 OR canonical_id != '')`, now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO google_pending_texts (tmp_id, conversation_id, body, reply_to_id, started_at)
		VALUES (?, ?, ?, ?, ?)`, tmpID, thread, body, replyTo, now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) AbandonGoogleText(tmpID string) error {
	_, err := s.db.Exec(`DELETE FROM google_pending_texts WHERE tmp_id = ? AND acknowledged = 0`, tmpID)
	return err
}

// AcknowledgeGoogleText makes the submitted body visible, retires its draft
// (if any) and completes the send key in a single transaction. A matched echo
// needs no pending bubble. The retained receipt prevents reusing that echo.
func (s *Store) AcknowledgeGoogleText(tmpID, draftID, key string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.Exec(`UPDATE google_pending_texts SET acknowledged = 1,
		body = CASE WHEN canonical_id = '' THEN body ELSE '' END, next_pull = ?
		WHERE tmp_id = ?`, now+5000, tmpID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if draftID != "" {
		if _, err := tx.Exec(`DELETE FROM drafts WHERE draft_id = ?`, draftID); err != nil {
			return err
		}
	}
	if key != "" {
		if _, err := tx.Exec(`UPDATE outgoing_send_keys SET message_id = ?, status = ?, updated_at = ?
			WHERE idempotency_key = ?`, tmpID, OutgoingSendStatusSent, now, key); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// StoreGoogleEcho persists canonical Google history and reconciles its
// separate pending record atomically. An untagged echo must match exactly one
// recent attempt (thread, body, reply, and sender), otherwise leave it alone.
func (s *Store) StoreGoogleEcho(m *Message, tmpID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return err
	}
	if m.IsFromMe && m.MessageID != "" && m.MessageID != tmpID && !strings.HasPrefix(m.MessageID, "tmp_") {
		var match string
		if tmpID != "" {
			match = tmpID
		} else if m.Body != "" && m.MediaID == "" && m.MimeType == "" && m.TimestampMS > 0 {
			err := tx.QueryRow(`SELECT CASE WHEN COUNT(*) = 1 THEN MIN(tmp_id) ELSE '' END
				FROM google_pending_texts
				WHERE conversation_id = ? AND body = ? AND reply_to_id = ? AND canonical_id = ''
				AND started_at BETWEEN ? AND ?`, m.ConversationID, m.Body, m.ReplyToID,
				m.TimestampMS-30000, m.TimestampMS+2000).Scan(&match)
			if err != nil {
				return err
			}
		}
		if match != "" {
			if _, err := tx.Exec(`UPDATE google_pending_texts
				SET canonical_id = ?, body = CASE WHEN acknowledged = 1 THEN '' ELSE body END
				WHERE tmp_id = ? AND conversation_id = ? AND canonical_id = ''
				AND NOT EXISTS (SELECT 1 FROM google_pending_texts WHERE canonical_id = ?)`,
				m.MessageID, match, m.ConversationID, m.MessageID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

const googleAckPendingStatus = "GOOGLE_ACK_PENDING"

// LatestWebMessages reads the history page and acknowledged overlay in one
// SQLite snapshot, so an echo racing a refresh cannot produce a gap or a
// second bubble. The paging limit still applies only to canonical messages.
func (s *Store) LatestWebMessages(thread string, limit int) ([]*Message, error) {
	rows, err := s.db.Query(`
		SELECT * FROM (SELECT `+messageColumns+` FROM messages
			WHERE conversation_id = ? ORDER BY timestamp_ms DESC, message_id DESC LIMIT ?)
		UNION ALL
		SELECT tmp_id, conversation_id, '', '', body, started_at, ?, 1, 0,
			'', '', '', '', reply_to_id, 'sms', '', '', 0, ''
		FROM google_pending_texts WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = ''
		ORDER BY timestamp_ms DESC, message_id DESC`, thread, limit, googleAckPendingStatus, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages, err := scanMessages(rows)
	for _, msg := range messages {
		msg.AcknowledgedPending = msg.Status == googleAckPendingStatus
	}
	return messages, err
}

// GooglePendingTexts is a presentation-only overlay, never FTS/history.
func (s *Store) GooglePendingTexts(thread string) ([]*Message, error) {
	rows, err := s.db.Query(`SELECT tmp_id, body, reply_to_id, started_at
		FROM google_pending_texts WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = ''
		ORDER BY started_at DESC, tmp_id DESC`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []*Message
	for rows.Next() {
		m := &Message{ConversationID: thread, IsFromMe: true, Status: googleAckPendingStatus, AcknowledgedPending: true}
		if err := rows.Scan(&m.MessageID, &m.Body, &m.ReplyToID, &m.TimestampMS); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

// DueGooglePendingThreads bounds recovery to recent unresolved attempts.
func (s *Store) DueGooglePendingThreads(now time.Time, limit int) ([]string, error) {
	cutoff := now.Add(-24 * time.Hour).UnixMilli()
	rows, err := s.db.Query(`SELECT conversation_id FROM google_pending_texts
		WHERE acknowledged = 1 AND canonical_id = '' AND started_at >= ? AND next_pull <= ?
		GROUP BY conversation_id ORDER BY MIN(next_pull), conversation_id LIMIT ?`,
		cutoff, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var threads []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		threads = append(threads, id)
	}
	return threads, rows.Err()
}

func (s *Store) DeferGooglePendingPull(thread string, now, next time.Time) error {
	_, err := s.db.Exec(`UPDATE google_pending_texts SET next_pull = ? WHERE conversation_id = ?
		AND acknowledged = 1 AND canonical_id = '' AND next_pull <= ?`, next.UnixMilli(), thread, now.UnixMilli())
	return err
}
