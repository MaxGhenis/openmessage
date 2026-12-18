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
	OutgoingSendStatusDelivered        = "delivered"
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
// status is failed, since a timed-out send may still have delivered). If the
// resolved canonical message is already stored with a delivered or failed
// status, the send key records that outcome instead of "accepted".
func (s *Store) CompleteOutgoingSendKey(key, messageID, status string) error {
	nowMS := time.Now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	resolvedID := strings.TrimSpace(messageID)
	if strings.HasPrefix(resolvedID, "tmp_") {
		var echoedID string
		qerr := tx.QueryRow(`
			SELECT echoed_message_id
			FROM outgoing_tmp_aliases
			WHERE local_message_id = ?
				AND echoed_message_id != ''
				AND match_kind = 'exact'
			ORDER BY matched_at DESC, created_at DESC, rowid DESC
			LIMIT 1
		`, resolvedID).Scan(&echoedID)
		if qerr == nil && strings.TrimSpace(echoedID) != "" {
			resolvedID = strings.TrimSpace(echoedID)
		} else if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
	}

	effectiveStatus := status
	if resolvedID != "" && !strings.HasPrefix(resolvedID, "tmp_") {
		var storedStatus string
		qerr := tx.QueryRow(`SELECT status FROM messages WHERE message_id = ?`, resolvedID).Scan(&storedStatus)
		if qerr == nil {
			if bridge.IsFailedSendStatus(storedStatus) {
				effectiveStatus = OutgoingSendStatusFailed
			} else if isDeliveredSendMessageStatus(storedStatus) {
				effectiveStatus = OutgoingSendStatusDelivered
			} else if status == OutgoingSendStatusFailed && isAcceptedSendMessageStatus(storedStatus) {
				effectiveStatus = OutgoingSendStatusSent
			}
		} else if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
	}

	if _, err := tx.Exec(`
		UPDATE outgoing_send_keys
		SET message_id = ?, status = ?, updated_at = MAX(?, updated_at)
		WHERE idempotency_key = ?
	`, resolvedID, effectiveStatus, nowMS, key); err != nil {
		return err
	}
	return tx.Commit()
}

func isAcceptedSendMessageStatus(status string) bool {
	s := strings.ToUpper(strings.TrimSpace(status))
	return s == "SENT" || s == "OUTGOING_SENT"
}

func isDeliveredSendMessageStatus(status string) bool {
	if bridge.IsFailedSendStatus(status) {
		return false
	}
	s := strings.ToUpper(strings.TrimSpace(status))
	switch s {
	case "OUTGOING_COMPLETE", "OUTGOING_DELIVERED", "OUTGOING_DISPLAYED",
		"DELIVERED", "READ", "OUTGOING_READ":
		return true
	default:
		return false
	}
}

func syncOutgoingSendKeyStatusTx(tx *sql.Tx, messageID, msgStatus string, nowMS int64) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" || strings.HasPrefix(messageID, "tmp_") {
		return nil
	}
	switch {
	case bridge.IsFailedSendStatus(msgStatus):
		_, err := tx.Exec(`
			UPDATE outgoing_send_keys
			SET status = ?, updated_at = MAX(?, updated_at)
			WHERE message_id = ? AND status IN (?, ?, ?)
		`, OutgoingSendStatusFailed, nowMS, messageID,
			OutgoingSendStatusSending, OutgoingSendStatusSent, OutgoingSendStatusLocalStoreFailed)
		return err
	case isDeliveredSendMessageStatus(msgStatus):
		_, err := tx.Exec(`
			UPDATE outgoing_send_keys
			SET status = ?, updated_at = MAX(?, updated_at)
			WHERE message_id = ? AND status IN (?, ?, ?, ?)
		`, OutgoingSendStatusDelivered, nowMS, messageID,
			OutgoingSendStatusSending, OutgoingSendStatusSent, OutgoingSendStatusFailed, OutgoingSendStatusLocalStoreFailed)
		return err
	case isAcceptedSendMessageStatus(msgStatus):
		_, err := tx.Exec(`
			UPDATE outgoing_send_keys
			SET status = ?, updated_at = MAX(?, updated_at)
			WHERE message_id = ? AND status = ?
		`, OutgoingSendStatusSent, nowMS, messageID, OutgoingSendStatusFailed)
		return err
	default:
		return nil
	}
}

func (s *Store) ReleaseOutgoingSendKey(key string) error {
	_, err := s.db.Exec(`DELETE FROM outgoing_send_keys WHERE idempotency_key = ?`, key)
	return err
}
