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

func (s *Store) ClaimOutgoingSendKey(key, conversationID string) (bool, *OutgoingSendKey, error) {
	now := time.Now().UnixMilli()
	res, err := s.db.Exec(`
		INSERT OR IGNORE INTO outgoing_send_keys
			(idempotency_key, conversation_id, message_id, status, created_at, updated_at)
		VALUES (?, ?, '', ?, ?, ?)
	`, key, conversationID, OutgoingSendStatusSending, now, now)
	if err != nil {
		return false, nil, err
	}
	if rows, err := res.RowsAffected(); err == nil && rows > 0 {
		return true, &OutgoingSendKey{
			Key:            key,
			ConversationID: conversationID,
			Status:         OutgoingSendStatusSending,
			CreatedAtMS:    now,
			UpdatedAtMS:    now,
		}, nil
	}
	existing, err := s.GetOutgoingSendKey(key)
	return false, existing, err
}

func (s *Store) GetOutgoingSendKey(key string) (*OutgoingSendKey, error) {
	row := s.db.QueryRow(`
		SELECT idempotency_key, conversation_id, message_id, status, created_at, updated_at
		FROM outgoing_send_keys
		WHERE idempotency_key = ?
	`, key)
	var item OutgoingSendKey
	if err := row.Scan(&item.Key, &item.ConversationID, &item.MessageID, &item.Status, &item.CreatedAtMS, &item.UpdatedAtMS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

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
			updated_at = ?
			WHERE idempotency_key = ?
		`, strings.TrimSpace(messageID), messageID, status, nowMS, key)
		return err
	}
	_, err := s.db.Exec(`
		UPDATE outgoing_send_keys
		SET message_id = ?, status = ?, updated_at = ?
		WHERE idempotency_key = ?
	`, messageID, status, nowMS, key)
	return err
}

func (s *Store) ReleaseOutgoingSendKey(key string) error {
	_, err := s.db.Exec(`DELETE FROM outgoing_send_keys WHERE idempotency_key = ?`, key)
	return err
}

// AttachMessageIdempotencyKeys populates IdempotencyKey on outgoing messages
// from outgoing_send_keys (both direct message_id matches and provisional
// outgoing_tmp_aliases echoes), skipping internal draft claims.
func (s *Store) AttachMessageIdempotencyKeys(msgs []*Message) error {
	if s == nil || s.db == nil || len(msgs) == 0 {
		return nil
	}
	byID := make(map[string][]*Message)
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if m == nil || !m.IsFromMe || m.MessageID == "" {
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
			WHERE message_id IN (`+placeholders+`)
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
			rows, err := s.db.Query(`
				SELECT a.echoed_message_id, k.idempotency_key
				FROM outgoing_tmp_aliases a
				JOIN outgoing_send_keys k
					ON (
						k.message_id = a.local_message_id
						OR (k.message_id = '' AND k.idempotency_key = a.local_message_id)
					)
				WHERE a.echoed_message_id IN (`+placeholders+`)
					AND k.idempotency_key NOT LIKE 'internal/%'
				ORDER BY a.matched_at ASC, a.rowid ASC, k.updated_at ASC, k.rowid ASC
			`, args...)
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
