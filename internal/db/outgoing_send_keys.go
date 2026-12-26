package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

const (
	OutgoingSendStatusSending          = "sending"
	OutgoingSendStatusSent             = "sent"
	OutgoingSendStatusFailed           = "failed"
	OutgoingSendStatusLocalStoreFailed = "local_store_failed"

	OutgoingSendDeliveryDelivered = bridge.SendEvidenceDelivered
	OutgoingSendDeliveryFailed    = bridge.SendEvidenceFailed
	OutgoingSendDeliveryRetrying  = bridge.SendEvidenceRetrying
)

type OutgoingSendKey struct {
	Key            string
	ConversationID string
	MessageID      string
	Status         string
	WireID         string
	DeliveryStatus string
	EvidenceTSMS   int64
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
			(idempotency_key, conversation_id, message_id, status, wire_id, delivery_status, evidence_ts_ms, created_at, updated_at)
		VALUES (?, ?, '', ?, '', '', 0, ?, ?)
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
// changedAtMS, if transport delivery evidence has already arrived, or if the
// phone is actively retrying delivery, so one decision to send again can't send
// twice and a delivered or actively retrying send can't be repeated. Reclaiming
// retires any prior wire_id and clears wire_id, delivery_status, and message_id
// so late frames from the superseded attempt cannot touch the new attempt.
func (s *Store) ReclaimOutgoingSendKey(key string, changedAtMS int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var oldWireID, convID string
	if err := tx.QueryRow(`
		SELECT wire_id, conversation_id
		FROM outgoing_send_keys
		WHERE idempotency_key = ?
			AND delivery_status NOT IN (?, ?)
			AND (status IN (?, ?) OR delivery_status = ?)
			AND updated_at = ?
	`, key,
		OutgoingSendDeliveryDelivered, OutgoingSendDeliveryRetrying,
		OutgoingSendStatusSending, OutgoingSendStatusFailed, OutgoingSendDeliveryFailed,
		changedAtMS).Scan(&oldWireID, &convID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	nowMS := time.Now().UnixMilli()
	if isGoogle, gerr := isGoogleSendWireTx(tx, oldWireID, convID); gerr != nil {
		return false, gerr
	} else if isGoogle {
		if err := markWireRetiredTx(tx, oldWireID, nowMS); err != nil {
			return false, err
		}
	}

	res, err := tx.Exec(`
		UPDATE outgoing_send_keys
		SET status = ?,
			message_id = '',
			wire_id = '',
			delivery_status = '',
			evidence_ts_ms = 0,
			updated_at = MAX(?, updated_at + 1)
		WHERE idempotency_key = ?
			AND delivery_status NOT IN (?, ?)
			AND (status IN (?, ?) OR delivery_status = ?)
			AND updated_at = ?
	`, OutgoingSendStatusSending, nowMS, key,
		OutgoingSendDeliveryDelivered, OutgoingSendDeliveryRetrying,
		OutgoingSendStatusSending, OutgoingSendStatusFailed, OutgoingSendDeliveryFailed,
		changedAtMS)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return rows > 0, nil
}

// BindOutgoingSendKeyWireID binds a unique per-attempt transport wire_id onto
// an in-progress ('sending') idempotency claim before wire dispatch, failing
// closed unless exactly one unbound 'sending' row is updated.
func (s *Store) BindOutgoingSendKeyWireID(key, wireID string) error {
	return bindOutgoingSendKeyWireIDExec(s.db, key, wireID)
}

func bindOutgoingSendKeyWireIDExec(exec sqlExecer, key, wireID string) error {
	key = strings.TrimSpace(key)
	wireID = strings.TrimSpace(wireID)
	if key == "" {
		return nil
	}
	if wireID == "" {
		return errors.New("bind outgoing send key wire_id: empty wire_id")
	}
	res, err := exec.Exec(`
		UPDATE outgoing_send_keys
		SET wire_id = ?
		WHERE idempotency_key = ? AND status = ? AND wire_id = ''
	`, wireID, key, OutgoingSendStatusSending)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("bind outgoing send key %q wire_id: expected 1 unbound sending row, updated %d", key, rows)
	}
	return nil
}

func (s *Store) GetOutgoingSendKey(key string) (*OutgoingSendKey, error) {
	return scanOutgoingSendKey(s.db.QueryRow(selectOutgoingSendKey, key))
}

const selectOutgoingSendKey = `
		SELECT idempotency_key, conversation_id, message_id, status, wire_id, delivery_status, evidence_ts_ms, created_at, updated_at
		FROM outgoing_send_keys
		WHERE idempotency_key = ?
	`

func isGoogleSendWireTx(tx *sql.Tx, wireID, convID string) (bool, error) {
	wireID = strings.TrimSpace(wireID)
	convID = strings.TrimSpace(convID)
	if wireID == "" {
		return false, nil
	}
	if strings.HasPrefix(wireID, "whatsapp:") || strings.HasPrefix(wireID, "signal:") ||
		strings.HasPrefix(convID, "whatsapp:") || strings.HasPrefix(convID, "signal:") {
		return false, nil
	}
	if convID != "" {
		var plat string
		err := tx.QueryRow(`SELECT IFNULL(source_platform, 'sms') FROM conversations WHERE conversation_id = ?`, convID).Scan(&plat)
		if err == nil {
			return isGooglePlatform(plat), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return true, nil
}

func scanOutgoingSendKey(row *sql.Row) (*OutgoingSendKey, error) {
	var item OutgoingSendKey
	if err := row.Scan(
		&item.Key,
		&item.ConversationID,
		&item.MessageID,
		&item.Status,
		&item.WireID,
		&item.DeliveryStatus,
		&item.EvidenceTSMS,
		&item.CreatedAtMS,
		&item.UpdatedAtMS,
	); err != nil {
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
// status is failed, since a timed-out send may still have delivered), and
// preserves any non-tmp canonical message_id already recorded by early
// delivery evidence. It never overwrites delivery_status or wire_id.
func (s *Store) CompleteOutgoingSendKey(key, messageID, status string) error {
	return s.CompleteOutgoingSendKeyForWire(key, "", messageID, status)
}

// CompleteOutgoingSendKeyForWire completes key like CompleteOutgoingSendKey and,
// when wireID is non-empty, fences the update on wire_id = wireID so a stale
// completion cannot overwrite a superseded attempt.
func (s *Store) CompleteOutgoingSendKeyForWire(key, wireID, messageID, status string) error {
	nowMS := time.Now().UnixMilli()
	wireID = strings.TrimSpace(wireID)
	trimmedMsgID := strings.TrimSpace(messageID)
	if strings.HasPrefix(trimmedMsgID, "tmp_") {
		_, err := s.db.Exec(`
			UPDATE outgoing_send_keys
			SET message_id = CASE
				WHEN delivery_status = ? AND message_id != '' AND NOT (message_id GLOB 'tmp_*') THEN message_id
				ELSE COALESCE((
					SELECT echoed_message_id
					FROM outgoing_tmp_aliases
					WHERE local_message_id = ?
						AND echoed_message_id != ''
						AND match_kind = 'exact'
					ORDER BY matched_at DESC, created_at DESC, rowid DESC
					LIMIT 1
				), CASE WHEN delivery_status = ? AND message_id != '' THEN message_id ELSE ? END)
			END,
			status = ?,
			updated_at = MAX(?, updated_at)
			WHERE idempotency_key = ? AND (? = '' OR wire_id = ?)
		`, OutgoingSendDeliveryDelivered, trimmedMsgID, OutgoingSendDeliveryDelivered, messageID, status, nowMS, key, wireID, wireID)
		return err
	}
	_, err := s.db.Exec(`
		UPDATE outgoing_send_keys
		SET message_id = CASE
			WHEN delivery_status = ? AND message_id != '' AND NOT (message_id GLOB 'tmp_*') THEN message_id
			WHEN ? != '' THEN ?
			ELSE message_id
		END,
		status = ?,
		updated_at = MAX(?, updated_at)
		WHERE idempotency_key = ? AND (? = '' OR wire_id = ?)
	`, OutgoingSendDeliveryDelivered, messageID, messageID, status, nowMS, key, wireID, wireID)
	return err
}

// ReleaseOutgoingSendKey gives back the claim of a send that sent nothing.
// takenOverAtMS is the time that ReclaimOutgoingSendKey took the claim over
// from, or 0 for a new claim. A new claim is deleted, so a retry sends the
// message. A claim that was taken over goes back to the earlier send, which may
// have gone out: it's failed again, and its time allows one repeat again.
func (s *Store) ReleaseOutgoingSendKey(key string, takenOverAtMS int64) error {
	return s.releaseOutgoingSendKey(key, takenOverAtMS,
		`delivery_status != ?`, OutgoingSendDeliveryDelivered)
}

// ReleaseUnboundOutgoingSendKey releases a pre-dispatch claim like
// ReleaseOutgoingSendKey, but only if no wire_id or delivery_status has been
// bound yet.
func (s *Store) ReleaseUnboundOutgoingSendKey(key string, takenOverAtMS int64) error {
	return s.releaseOutgoingSendKey(key, takenOverAtMS,
		`status = ? AND wire_id = '' AND delivery_status = ''`, OutgoingSendStatusSending)
}

func (s *Store) releaseOutgoingSendKey(key string, takenOverAtMS int64, condition, value string) error {
	if takenOverAtMS == 0 {
		_, err := s.db.Exec(`DELETE FROM outgoing_send_keys WHERE idempotency_key = ? AND `+condition, key, value)
		return err
	}
	_, err := s.db.Exec(`
		UPDATE outgoing_send_keys
		SET status = ?,
			message_id = '',
			wire_id = '',
			delivery_status = '',
			evidence_ts_ms = 0,
			updated_at = ?
		WHERE idempotency_key = ? AND `+condition,
		OutgoingSendStatusFailed, takenOverAtMS, key, value)
	return err
}

// RecordOutgoingDeliveryEvidence updates transport delivery_status on
// outgoing_send_keys strictly by per-attempt wire_id (never by message_id and
// never modifying HTTP status or updated_at).
func (s *Store) RecordOutgoingDeliveryEvidence(wireID, canonicalMessageID, messageStatus string) error {
	return recordSendKeyDeliveryTx(s.db, wireID, canonicalMessageID, messageStatus, 0)
}

func recordSendKeyDeliveryTx(exec sqlExecer, wireID, canonicalMessageID, messageStatus string, evidenceTSMS int64) error {
	wireID = strings.TrimSpace(wireID)
	canonicalMessageID = strings.TrimSpace(canonicalMessageID)
	if wireID == "" {
		return nil
	}
	if evidenceTSMS < 0 {
		evidenceTSMS = 0
	}
	switch bridge.ClassifySendEvidence(messageStatus) {
	case bridge.SendEvidenceDelivered:
		_, err := exec.Exec(`
			UPDATE outgoing_send_keys
			SET delivery_status = ?,
				message_id = CASE WHEN ? != '' THEN ? ELSE message_id END,
				evidence_ts_ms = CASE WHEN ? > evidence_ts_ms THEN ? ELSE evidence_ts_ms END
			WHERE wire_id = ? AND wire_id != ''
				AND (
					delivery_status != ?
					OR ((message_id = '' OR message_id GLOB 'tmp_*') AND ? != '')
				)
		`, OutgoingSendDeliveryDelivered, canonicalMessageID, canonicalMessageID, evidenceTSMS, evidenceTSMS,
			wireID, OutgoingSendDeliveryDelivered, canonicalMessageID)
		return err
	case bridge.SendEvidenceFailed:
		_, err := exec.Exec(`
			UPDATE outgoing_send_keys
			SET delivery_status = ?,
				message_id = CASE
					WHEN (message_id = '' OR message_id GLOB 'tmp_*') AND ? != '' THEN ?
					ELSE message_id
				END,
				evidence_ts_ms = CASE WHEN ? > evidence_ts_ms THEN ? ELSE evidence_ts_ms END
			WHERE wire_id = ? AND wire_id != ''
				AND delivery_status != ?
				AND NOT (delivery_status = ? AND ? > 0 AND evidence_ts_ms > 0 AND ? < evidence_ts_ms)
		`, OutgoingSendDeliveryFailed, canonicalMessageID, canonicalMessageID, evidenceTSMS, evidenceTSMS,
			wireID, OutgoingSendDeliveryDelivered, OutgoingSendDeliveryRetrying, evidenceTSMS, evidenceTSMS)
		return err
	case bridge.SendEvidenceSending:
		// Only genuine transport retry/fallback statuses (OUTGOING_RESENDING,
		// OUTGOING_AWAITING_RETRY, OUTGOING_NOT_DELIVERED_YET) supersede an
		// earlier failure and mark delivery_status='retrying' so timed-out
		// sends are not reclaimed while the phone is resending. A delayed
		// initial OUTGOING_SENDING snapshot must never erase 'failed', and
		// stale retry snapshots cannot overwrite newer failure evidence.
		if bridge.IsRetryingSendStatus(messageStatus) {
			_, err := exec.Exec(`
				UPDATE outgoing_send_keys
				SET delivery_status = ?,
					message_id = CASE
						WHEN (message_id = '' OR message_id GLOB 'tmp_*') AND ? != '' THEN ?
						ELSE message_id
					END,
					evidence_ts_ms = CASE WHEN ? > evidence_ts_ms THEN ? ELSE evidence_ts_ms END
				WHERE wire_id = ? AND wire_id != ''
					AND delivery_status != ?
					AND NOT (delivery_status IN (?, ?) AND ? > 0 AND evidence_ts_ms > 0 AND ? < evidence_ts_ms)
			`, OutgoingSendDeliveryRetrying, canonicalMessageID, canonicalMessageID, evidenceTSMS, evidenceTSMS,
				wireID, OutgoingSendDeliveryDelivered, OutgoingSendDeliveryFailed, OutgoingSendDeliveryRetrying, evidenceTSMS, evidenceTSMS)
			return err
		}
		if canonicalMessageID == "" {
			return nil
		}
		_, err := exec.Exec(`
			UPDATE outgoing_send_keys
			SET message_id = ?
			WHERE wire_id = ? AND wire_id != '' AND delivery_status = ''
				AND (message_id = '' OR message_id GLOB 'tmp_*')
		`, canonicalMessageID, wireID)
		return err
	default:
		return nil
	}
}

func attachGoogleIdempotencyKeysQuery(placeholders string) string {
	return `
		SELECT a.echoed_message_id, k.idempotency_key, k.conversation_id,
			COALESCE(m.body, ''), COALESCE(m.timestamp_ms, 0), COALESCE(m.media_id, '')
		FROM outgoing_tmp_aliases a
		JOIN outgoing_send_keys k ON k.wire_id = a.wire_tmp_id
		LEFT JOIN messages m ON m.message_id = a.echoed_message_id
		WHERE a.echoed_message_id IN (` + placeholders + `)
			AND a.echoed_message_id != ''
			AND a.match_kind = ?
			AND k.wire_id != ''
			AND NOT (k.idempotency_key GLOB 'internal/*')
			AND k.delivery_status = ?
	`
}

func attachOtherIdempotencyKeysQuery(placeholders string) string {
	return `
		SELECT k.message_id, k.idempotency_key, k.conversation_id,
			COALESCE(m.body, ''), COALESCE(m.timestamp_ms, 0), COALESCE(m.media_id, '')
		FROM outgoing_send_keys k
		LEFT JOIN messages m ON m.message_id = k.message_id
		WHERE k.message_id IN (` + placeholders + `)
			AND k.message_id != ''
			AND NOT (k.idempotency_key GLOB 'internal/*')
			AND (
				k.delivery_status = ?
				OR (k.status IN (?, ?) AND k.delivery_status NOT IN (?, ?))
			)
		ORDER BY k.updated_at DESC, k.created_at DESC, k.rowid DESC
	`
}

// AttachMessageIdempotencyKeys populates Message.IdempotencyKey on confirmed
// outgoing messages read from the legacy store so web clients can reconcile
// in-flight or timed-out sends:
//   - Internal keys ("internal/...") such as draft sends are never exposed.
//   - Google ("sms" / "") rows match strictly through active exact
//     outgoing_tmp_aliases (echoed_message_id -> wire_tmp_id = wire_id), with
//     no message_id fallback for pre-upgrade wire_id = ” rows so reused Bugle
//     IDs can never inherit an old claim's key.
//   - Non-Google (WhatsApp / Signal) rows match outgoing_send_keys.message_id.
func (s *Store) AttachMessageIdempotencyKeys(msgs []*Message) error {
	if s == nil || len(msgs) == 0 {
		return nil
	}
	return attachMessageIdempotencyKeysExec(s.db, msgs)
}

func attachMessageIdempotencyKeysExec(exec sqlExecer, msgs []*Message) error {
	if len(msgs) == 0 {
		return nil
	}

	googleByID := make(map[string][]*Message)
	var googleIDs []string
	otherByID := make(map[string][]*Message)
	var otherIDs []string

	for _, m := range msgs {
		if m == nil || !m.IsFromMe {
			continue
		}
		id := strings.TrimSpace(m.MessageID)
		if id == "" || strings.HasPrefix(id, "tmp_") {
			continue
		}
		if bridge.IsNonEditableSendStatus(m.Status) {
			continue
		}
		plat := strings.TrimSpace(m.SourcePlatform)
		if plat == "" || plat == "sms" {
			if bridge.ClassifySendEvidence(m.Status) != bridge.SendEvidenceDelivered {
				continue
			}
			if _, seen := googleByID[id]; !seen {
				googleIDs = append(googleIDs, id)
			}
			googleByID[id] = append(googleByID[id], m)
		} else {
			if _, seen := otherByID[id]; !seen {
				otherIDs = append(otherIDs, id)
			}
			otherByID[id] = append(otherByID[id], m)
		}
	}

	matchesStoredIdentity := func(target *Message, storedConv, storedBody string, storedTS int64, storedMediaID string) bool {
		if storedConv != "" && target.ConversationID != "" && storedConv != target.ConversationID {
			return false
		}
		if target.TimestampMS > 0 && storedTS > 0 && target.TimestampMS != storedTS {
			return false
		}
		if (target.Body != "" || target.MediaID != "") && (target.Body != storedBody || target.MediaID != storedMediaID) {
			return false
		}
		return true
	}

	if len(googleIDs) > 0 {
		if err := forEachStringBatch(googleIDs, tmpSQLBatchSize, func(placeholders string, args []any) error {
			query := attachGoogleIdempotencyKeysQuery(placeholders)
			fullArgs := append(append([]any{}, args...),
				tmpMatchExact,
				OutgoingSendDeliveryDelivered,
			)
			rows, err := exec.Query(query, fullArgs...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var msgID, key, convID, storedBody, storedMediaID string
				var storedTS int64
				if err := rows.Scan(&msgID, &key, &convID, &storedBody, &storedTS, &storedMediaID); err != nil {
					return err
				}
				for _, target := range googleByID[msgID] {
					if target.IdempotencyKey != "" {
						continue
					}
					if !matchesStoredIdentity(target, convID, storedBody, storedTS, storedMediaID) {
						continue
					}
					target.IdempotencyKey = key
				}
			}
			return rows.Err()
		}); err != nil {
			return err
		}
	}

	if len(otherIDs) > 0 {
		if err := forEachStringBatch(otherIDs, tmpSQLBatchSize, func(placeholders string, args []any) error {
			query := attachOtherIdempotencyKeysQuery(placeholders)
			fullArgs := append(append([]any{}, args...),
				OutgoingSendDeliveryDelivered,
				OutgoingSendStatusSent, OutgoingSendStatusLocalStoreFailed, OutgoingSendDeliveryFailed, OutgoingSendDeliveryRetrying,
			)
			rows, err := exec.Query(query, fullArgs...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var msgID, key, convID, storedBody, storedMediaID string
				var storedTS int64
				if err := rows.Scan(&msgID, &key, &convID, &storedBody, &storedTS, &storedMediaID); err != nil {
					return err
				}
				for _, target := range otherByID[msgID] {
					if target.IdempotencyKey != "" {
						continue
					}
					if !matchesStoredIdentity(target, convID, storedBody, storedTS, storedMediaID) {
						continue
					}
					target.IdempotencyKey = key
				}
			}
			return rows.Err()
		}); err != nil {
			return err
		}
	}

	return nil
}
