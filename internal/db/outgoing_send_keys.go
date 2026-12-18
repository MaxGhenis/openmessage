package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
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
//
// When messageID is a temporary placeholder ("tmp_..."), it resolves to any
// already-echoed canonical ID via exact-only outgoing_tmp_aliases (even if
// status is failed, since a timed-out send may still have delivered).
func (s *Store) CompleteOutgoingSendKey(key, messageID, status string) error {
	nowMS := time.Now().UnixMilli()
	if strings.HasPrefix(strings.TrimSpace(messageID), "tmp_") {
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

func (s *Store) ReleaseOutgoingSendKey(key string) error {
	_, err := s.db.Exec(`DELETE FROM outgoing_send_keys WHERE idempotency_key = ?`, key)
	return err
}

// AttachMessageIdempotencyKeys populates IdempotencyKey on delivered outgoing
// messages from outgoing_send_keys (both direct message_id matches and exact
// outgoing_tmp_aliases echoes), skipping internal draft claims as well as
// failed or still-sending messages. Failed claims in outgoing_send_keys are
// included because a timed-out/errored send may still have been delivered.
func (s *Store) AttachMessageIdempotencyKeys(msgs []*Message) error {
	if s == nil || s.db == nil || len(msgs) == 0 {
		return nil
	}
	byID := make(map[string][]*Message)
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if m == nil || !m.IsFromMe || m.MessageID == "" ||
			bridge.IsFailedSendStatus(m.Status) || bridge.IsSendingSendStatus(m.Status) {
			continue
		}
		if _, seen := byID[m.MessageID]; !seen {
			ids = append(ids, m.MessageID)
		}
		byID[m.MessageID] = append(byID[m.MessageID], m)
	}
	if len(ids) == 0 {
		return nil
	}
	matched := make(map[string]string, len(ids))
	if err := forEachStringBatch(ids, tmpSQLBatchSize, func(placeholders string, args []any) error {
		rows, err := s.db.Query(`
			SELECT message_id, idempotency_key
			FROM outgoing_send_keys
			WHERE message_id != ''
				AND message_id IN (`+placeholders+`)
				AND idempotency_key NOT LIKE 'internal/%'
			ORDER BY updated_at ASC, rowid ASC
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var msgID, key string
			if err := rows.Scan(&msgID, &key); err != nil {
				return err
			}
			if key != "" {
				matched[msgID] = key
			}
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	var unresolved []string
	for _, id := range ids {
		if matched[id] == "" {
			unresolved = append(unresolved, id)
		}
	}
	if len(unresolved) > 0 {
		if err := forEachStringBatch(unresolved, tmpSQLBatchSize, func(placeholders string, args []any) error {
			doubleArgs := make([]any, 0, len(args)*2)
			doubleArgs = append(doubleArgs, args...)
			doubleArgs = append(doubleArgs, args...)
			rows, err := s.db.Query(`
				SELECT echoed_message_id, idempotency_key FROM (
					SELECT a.echoed_message_id, k.idempotency_key,
						a.matched_at, a.rowid AS a_rowid, k.updated_at, k.rowid AS k_rowid
					FROM outgoing_tmp_aliases a
					JOIN outgoing_send_keys k
						ON k.message_id != '' AND k.message_id = a.local_message_id
					WHERE a.echoed_message_id != ''
						AND a.echoed_message_id IN (`+placeholders+`)
						AND a.match_kind = 'exact'
						AND k.idempotency_key NOT LIKE 'internal/%'
					UNION ALL
					SELECT a.echoed_message_id, k.idempotency_key,
						a.matched_at, a.rowid AS a_rowid, k.updated_at, k.rowid AS k_rowid
					FROM outgoing_tmp_aliases a
					JOIN outgoing_send_keys k
						ON k.message_id = '' AND k.idempotency_key = a.local_message_id
					WHERE a.echoed_message_id != ''
						AND a.echoed_message_id IN (`+placeholders+`)
						AND a.match_kind = 'exact'
						AND k.idempotency_key NOT LIKE 'internal/%'
				)
				ORDER BY matched_at ASC, a_rowid ASC, updated_at ASC, k_rowid ASC
			`, doubleArgs...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var echoedID, key string
				if err := rows.Scan(&echoedID, &key); err != nil {
					return err
				}
				if key != "" {
					matched[echoedID] = key
				}
			}
			return rows.Err()
		}); err != nil {
			return err
		}
	}

	for id, key := range matched {
		if key == "" {
			continue
		}
		for _, m := range byID[id] {
			m.IdempotencyKey = key
		}
	}
	return nil
}
