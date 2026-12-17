package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	OutgoingSendStatusSending          = "sending"
	OutgoingSendStatusSent             = "sent"
	OutgoingSendStatusFailed           = "failed"
	OutgoingSendStatusLocalStoreFailed = "local_store_failed"
)

type OutgoingSendKey struct {
	Key            string
	ConversationID string
	MessageID      string
	Status         string
	CreatedAtMS    int64
	UpdatedAtMS    int64
}

// ClaimOutgoingSendKey reserves key for one send. If another send already has
// it, the result is false and that send. Both statements share a transaction:
// a send that released the key between them would leave nothing to return, and
// the caller would report a message that never went out as sent.
func (s *Store) ClaimOutgoingSendKey(key, conversationID string) (bool, *OutgoingSendKey, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO outgoing_send_keys
			(idempotency_key, conversation_id, message_id, status, created_at, updated_at)
		VALUES (?, ?, '', ?, ?, ?)
	`, key, conversationID, OutgoingSendStatusSending, now, now)
	if err != nil {
		return false, nil, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, nil, err
	}
	item, err := scanOutgoingSendKey(tx.QueryRow(selectOutgoingSendKey, key))
	if err != nil {
		return false, nil, err
	}
	return rows > 0, item, tx.Commit()
}

// ReclaimOutgoingSendKey takes over a send that never finished or that failed,
// so it can be sent again. It reports false if the key has changed since
// changedAtMS, so one decision to send again can't send twice. The time always
// moves forward, even if the clock was set back.
func (s *Store) ReclaimOutgoingSendKey(key string, changedAtMS int64) (bool, error) {
	res, err := s.db.Exec(`
		UPDATE outgoing_send_keys
		SET status = ?, updated_at = MAX(?, updated_at + 1)
		WHERE idempotency_key = ? AND status IN (?, ?) AND updated_at = ?
	`, OutgoingSendStatusSending, time.Now().UnixMilli(), key, OutgoingSendStatusSending, OutgoingSendStatusFailed, changedAtMS)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	return rows > 0, err
}

func (s *Store) GetOutgoingSendKey(key string) (*OutgoingSendKey, error) {
	return scanOutgoingSendKey(s.db.QueryRow(selectOutgoingSendKey, key))
}

const selectOutgoingSendKey = `
		SELECT idempotency_key, conversation_id, message_id, status, created_at, updated_at
		FROM outgoing_send_keys
		WHERE idempotency_key = ?
	`

func scanOutgoingSendKey(row *sql.Row) (*OutgoingSendKey, error) {
	var item OutgoingSendKey
	if err := row.Scan(&item.Key, &item.ConversationID, &item.MessageID, &item.Status, &item.CreatedAtMS, &item.UpdatedAtMS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

// CompleteOutgoingSendKey records how the send holding key ended. Its time never
// moves back, so an earlier decision to send again can't match it.
func (s *Store) CompleteOutgoingSendKey(key, messageID, status string) error {
	nowMS := time.Now().UnixMilli()
	if status != OutgoingSendStatusFailed && strings.HasPrefix(strings.TrimSpace(messageID), "tmp_") {
		_, err := s.db.Exec(`
			UPDATE outgoing_send_keys
			SET message_id = COALESCE((
				SELECT echoed_message_id
				FROM outgoing_tmp_aliases
				WHERE local_message_id = ?
					AND echoed_message_id != ''
					AND match_kind = 'exact'
				ORDER BY matched_at DESC, created_at DESC, rowid DESC
				LIMIT 1
			), ?),
			status = ?,
			updated_at = MAX(?, updated_at)
			WHERE idempotency_key = ?
		`, strings.TrimSpace(messageID), messageID, status, nowMS, key)
		return err
	}
	_, err := s.db.Exec(`
		UPDATE outgoing_send_keys
		SET message_id = ?, status = ?, updated_at = MAX(?, updated_at)
		WHERE idempotency_key = ?
	`, messageID, status, nowMS, key)
	return err
}

// OutgoingSendWentOut reports whether the conversation's send holding key is known
// to have gone out: the send said so, or the phone later reported a message
// carrying that send's own ID. A message that only looks the same doesn't count.
func (s *Store) OutgoingSendWentOut(conversationID, key string) (bool, error) {
	var sent bool
	err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM outgoing_send_keys k
			WHERE k.idempotency_key = ?
				AND k.conversation_id = ?
				AND (
					k.status IN (?, ?)
					OR EXISTS (
						SELECT 1
						FROM outgoing_tmp_aliases a
						WHERE a.echoed_message_id != ''
							AND a.match_kind = ?
							AND (
								a.local_message_id IN (k.message_id, k.idempotency_key)
								OR a.echoed_message_id = k.message_id
							)
					)
				)
		)
	`, key, conversationID, OutgoingSendStatusSent, OutgoingSendStatusLocalStoreFailed, tmpMatchExact).Scan(&sent)
	return sent, err
}

func (s *Store) ReleaseOutgoingSendKey(key string) error {
	_, err := s.db.Exec(`DELETE FROM outgoing_send_keys WHERE idempotency_key = ?`, key)
	return err
}
