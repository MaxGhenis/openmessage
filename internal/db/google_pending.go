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
	CREATE TABLE IF NOT EXISTS google_pending_history_gaps (
		message_id TEXT PRIMARY KEY REFERENCES messages(message_id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS google_pending_inferred_echoes (
		canonical_id TEXT PRIMARY KEY REFERENCES messages(message_id) ON DELETE CASCADE
	);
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
		AND (acknowledged = 0 OR canonical_id != '')`, now.Add(-googlePendingRecoveryWindow).UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM google_pending_inferred_echoes WHERE NOT EXISTS (
		SELECT 1 FROM google_pending_texts p WHERE p.canonical_id = google_pending_inferred_echoes.canonical_id)`); err != nil {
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
		body = CASE WHEN canonical_id = '' OR EXISTS (
			SELECT 1 FROM google_pending_inferred_echoes WHERE canonical_id = google_pending_texts.canonical_id
		) THEN body ELSE '' END, next_pull = ?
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

// StoreGoogleEcho persists canonical history and settles a separate pending
// receipt only when its submitted text is actually in the canonical row.
func (s *Store) StoreGoogleEcho(m *Message, tmpID string) error {
	_, err := s.storeGoogleEcho(m, tmpID, false, nil)
	return err
}

// RecoverGoogleEcho stores only a matched echo. Hand it to the other history
// store before committing receipt settlement, so a failed handoff can retry.
func (s *Store) RecoverGoogleEcho(m *Message, tmpID string, offer func() error) (bool, error) {
	return s.storeGoogleEcho(m, tmpID, true, offer)
}

func (s *Store) storeGoogleEcho(m *Message, tmpID string, recoveryOnly bool, offer func() error) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var storedBody string
	err = tx.QueryRow(`SELECT body FROM messages WHERE message_id = ?`, m.MessageID).Scan(&storedBody)
	exists := err == nil
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	body := m.Body
	var match string
	if m.IsFromMe && m.MessageID != "" && m.MessageID != tmpID && !strings.HasPrefix(m.MessageID, "tmp_") {
		if tmpID != "" {
			if body == "" {
				body = storedBody
			}
			if body == "" && !exists {
				var pending bool
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM google_pending_texts
					WHERE tmp_id = ? AND conversation_id = ? AND canonical_id = '')`, tmpID, m.ConversationID).Scan(&pending); err != nil {
					return false, err
				}
				if pending {
					// There is no canonical content yet. Keep the receipt and
					// do not show a second, empty outgoing bubble.
					return false, nil
				}
			}
			if m.Body != "" && m.MediaID == "" && m.MimeType == "" {
				match = tmpID
			}
		} else if storedBody == "" && m.Body != "" && m.MediaID == "" && m.MimeType == "" {
			at := m.TimestampMS
			if at > 0 {
				// A replay of a content-bearing row is not a new echo. Pair
				// identical, otherwise indistinguishable sends one-to-one in
				// submission order, and never match a pre-staging history row.
				err := tx.QueryRow(`SELECT tmp_id FROM google_pending_texts
					WHERE conversation_id = ? AND body = ? AND reply_to_id = ? AND canonical_id = ''
					AND started_at BETWEEN ? AND ?
					ORDER BY started_at, rowid LIMIT 1`, m.ConversationID, m.Body, m.ReplyToID,
					at-30000, at).Scan(&match)
				if err != nil && err != sql.ErrNoRows {
					return false, err
				}
			}
		}
	}
	matched := false
	if match != "" {
		if tmpID != "" {
			if err := reconcileTaggedGoogleEcho(tx, m, tmpID); err != nil {
				return false, err
			}
		}
		result, err := tx.Exec(`UPDATE google_pending_texts
			SET canonical_id = ?, body = CASE WHEN acknowledged = 1 AND ? THEN '' ELSE body END
			WHERE tmp_id = ? AND conversation_id = ? AND body = ? AND canonical_id = ''
			AND NOT EXISTS (SELECT 1 FROM google_pending_texts WHERE canonical_id = ?)`,
			m.MessageID, tmpID != "", match, m.ConversationID, body, m.MessageID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		matched = n != 0
	}
	if recoveryOnly && !matched {
		return false, nil
	}
	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return false, err
	}
	if matched && tmpID == "" {
		if _, err := tx.Exec(`INSERT INTO google_pending_inferred_echoes (canonical_id) VALUES (?)`, m.MessageID); err != nil {
			return false, err
		}
	}
	if matched && offer != nil {
		if err := offer(); err != nil {
			return false, err
		}
	}
	if recoveryOnly && !exists {
		if _, err := tx.Exec(`INSERT INTO google_pending_history_gaps (message_id) VALUES (?)`, m.MessageID); err != nil {
			return false, err
		}
	}
	if recoveryOnly && m.TimestampMS > 0 {
		if _, err := tx.Exec(`UPDATE conversations SET last_message_ts = MAX(last_message_ts, ?)
			WHERE conversation_id = ?`, m.TimestampMS, m.ConversationID); err != nil {
			return false, err
		}
	}
	return matched, tx.Commit()
}

// A tag is stronger evidence than the earlier FIFO guess. Correct the
// pairing in the same transaction, without exposing duplicate web rows.
func reconcileTaggedGoogleEcho(tx *sql.Tx, m *Message, tmpID string) error {
	var previous string
	err := tx.QueryRow(`SELECT p.canonical_id FROM google_pending_texts p
		LEFT JOIN messages old ON old.message_id = p.canonical_id
		WHERE p.tmp_id = ? AND p.conversation_id = ? AND p.reply_to_id = ?
		AND (p.body = ? OR old.body = ?)`,
		tmpID, m.ConversationID, m.ReplyToID, m.Body, m.Body).Scan(&previous)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if previous == m.MessageID {
		_, err = tx.Exec(`DELETE FROM google_pending_inferred_echoes WHERE canonical_id = ?`, previous)
		return err
	}
	var inferred bool
	if previous != "" {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM google_pending_inferred_echoes WHERE canonical_id = ?)`, previous).Scan(&inferred); err != nil || !inferred {
			return err
		}
	}
	var displaced string
	err = tx.QueryRow(`SELECT p.tmp_id FROM google_pending_texts p
		JOIN google_pending_inferred_echoes i ON i.canonical_id = p.canonical_id
		WHERE p.canonical_id = ? AND p.conversation_id = ? AND p.reply_to_id = ?`,
		m.MessageID, m.ConversationID, m.ReplyToID).Scan(&displaced)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if displaced == "" {
		var claimed bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM google_pending_texts WHERE canonical_id = ?)`, m.MessageID).Scan(&claimed); err != nil || claimed {
			return err
		}
	}
	// Existing databases may have cleared the inferred receipt's body. Restore
	// it from the previously stored canonical row, not the incoming tag's body.
	if displaced != "" {
		if _, err := tx.Exec(`UPDATE google_pending_texts SET body = COALESCE(NULLIF(body, ''),
			(SELECT body FROM messages WHERE message_id = canonical_id), ''), canonical_id = ''
			WHERE tmp_id = ?`, displaced); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE google_pending_texts SET canonical_id = '', body = ? WHERE tmp_id = ?`, m.Body, tmpID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM google_pending_inferred_echoes WHERE canonical_id = ?`, m.MessageID); err != nil {
		return err
	}
	if previous == "" {
		return nil
	}
	_, err = tx.Exec(`UPDATE google_pending_texts AS p SET canonical_id = ?,
		body = CASE WHEN acknowledged = 1 THEN '' ELSE body END
		WHERE tmp_id = (SELECT r.tmp_id FROM google_pending_texts r JOIN messages old ON old.message_id = ?
			WHERE r.tmp_id != ? AND r.conversation_id = old.conversation_id AND r.body = old.body
			AND r.reply_to_id = old.reply_to_id AND r.canonical_id = ''
			AND r.started_at BETWEEN old.timestamp_ms - 30000 AND old.timestamp_ms
			ORDER BY r.started_at, r.rowid LIMIT 1)`, previous, previous, tmpID)
	return err
}

// GoogleHistoryBoundary excludes echoes stored ahead of a gap so a later
// ordinary history pull can still discover the intervening messages.
func (s *Store) GoogleHistoryBoundary(thread string) ([]*Message, error) {
	rows, err := s.db.Query(`SELECT `+messageColumns+` FROM messages
		WHERE conversation_id = ? AND message_id NOT IN (SELECT message_id FROM google_pending_history_gaps)
		ORDER BY timestamp_ms DESC, message_id DESC LIMIT 1`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ClearGoogleHistoryGap is called once an ordinary pull has reached the
// earlier history boundary and therefore filled the gap around this row.
func (s *Store) ClearGoogleHistoryGap(messageID string) error {
	_, err := s.db.Exec(`DELETE FROM google_pending_history_gaps WHERE message_id = ?`, messageID)
	return err
}

const (
	googleAckPendingStatus      = "GOOGLE_ACK_PENDING"
	googlePendingRecoveryWindow = 24 * time.Hour
)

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
		FROM google_pending_texts WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = '' AND started_at >= ?
		ORDER BY timestamp_ms DESC, message_id DESC`, thread, limit, googleAckPendingStatus, thread, time.Now().Add(-googlePendingRecoveryWindow).UnixMilli())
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
		FROM google_pending_texts WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = '' AND started_at >= ?
		ORDER BY started_at DESC, tmp_id DESC`, thread, time.Now().Add(-googlePendingRecoveryWindow).UnixMilli())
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
	cutoff := now.Add(-googlePendingRecoveryWindow).UnixMilli()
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
