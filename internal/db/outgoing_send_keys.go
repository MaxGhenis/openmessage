package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	OutgoingSendStatusSending          = "sending"
	OutgoingSendStatusSent             = "sent"
	OutgoingSendStatusFailed           = "failed"
	OutgoingSendStatusLocalStoreFailed = "local_store_failed"

	defaultOutgoingSendLeaseTTL = 60 * time.Second
	draftSendKeyPrefix          = "internal/draft/"

	outgoingSendKeyColumns = `idempotency_key, conversation_id, message_id, status, owner_id, claim_token, lease_expires_at, created_at, updated_at`
)

// ErrSendClaimLost indicates an operation attempted to mutate or bind an
// outgoing_send_keys claim whose ownership or claim token is no longer active.
var ErrSendClaimLost = errors.New("outgoing send claim lost or no longer active")

type OutgoingSendKey struct {
	Key              string
	ConversationID   string
	MessageID        string
	Status           string
	OwnerID          string
	ClaimToken       string
	LeaseExpiresAtMS int64
	CreatedAtMS      int64
	UpdatedAtMS      int64
}

func newRandomSendID(fallbackPrefix string) string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("%s-%d", fallbackPrefix, time.Now().UnixNano())
}

func newStoreInstanceID() string {
	return newRandomSendID("inst")
}

func newSendClaimToken() string {
	return newRandomSendID("claim")
}

// InstanceID returns the per-Store instance identifier used to scope in-flight
// outgoing send claims across daemon restarts.
func (s *Store) InstanceID() string {
	if s == nil {
		return ""
	}
	return s.instanceID
}

// SetOutgoingSendLeaseTTL overrides the lease TTL for in-flight send claims.
// Primarily useful in tests; non-positive values revert to the default.
func (s *Store) SetOutgoingSendLeaseTTL(ttl time.Duration) {
	if s == nil {
		return
	}
	s.sendClaimMu.Lock()
	defer s.sendClaimMu.Unlock()
	s.sendClaimLeaseTTL = ttl
}

// SetOutgoingSendClock overrides the clock used for outgoing send claim leases.
// Primarily useful in tests; nil reverts to time.Now.
func (s *Store) SetOutgoingSendClock(now func() time.Time) {
	if s == nil {
		return
	}
	s.sendClaimMu.Lock()
	defer s.sendClaimMu.Unlock()
	s.nowFunc = now
}

// SendClaimHeartbeatInterval returns how often an active send should renew its
// lease to stay well ahead of expiry during slow uploads or RPCs.
func (s *Store) SendClaimHeartbeatInterval() time.Duration {
	if s == nil {
		return defaultOutgoingSendLeaseTTL / 3
	}
	ttl := s.sendLeaseTTL()
	interval := ttl / 3
	if interval < time.Millisecond {
		return time.Millisecond
	}
	return interval
}

func (s *Store) sendLeaseTTL() time.Duration {
	if s == nil {
		return defaultOutgoingSendLeaseTTL
	}
	s.sendClaimMu.RLock()
	ttl := s.sendClaimLeaseTTL
	s.sendClaimMu.RUnlock()
	if ttl > 0 {
		if ttl < time.Millisecond {
			return time.Millisecond
		}
		return ttl
	}
	return defaultOutgoingSendLeaseTTL
}

func (s *Store) nowMS() int64 {
	if s == nil {
		return time.Now().UnixMilli()
	}
	s.sendClaimMu.RLock()
	nowFn := s.nowFunc
	s.sendClaimMu.RUnlock()
	if nowFn != nil {
		return nowFn().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (s *Store) ClaimOutgoingSendKey(key, conversationID string) (bool, *OutgoingSendKey, error) {
	if s == nil {
		return false, nil, errors.New("claim outgoing send key: nil store")
	}
	key = strings.TrimSpace(key)
	conversationID = strings.TrimSpace(conversationID)
	if key == "" {
		return false, nil, errors.New("claim outgoing send key: empty idempotency key")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()

	nowMS := s.nowMS()
	leaseExpiresMS := nowMS + s.sendLeaseTTL().Milliseconds()
	claimToken := newSendClaimToken()
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO outgoing_send_keys
			(idempotency_key, conversation_id, message_id, status, owner_id, claim_token, lease_expires_at, created_at, updated_at)
		VALUES (?, ?, '', ?, ?, ?, ?, ?, ?)
	`, key, conversationID, OutgoingSendStatusSending, s.instanceID, claimToken, leaseExpiresMS, nowMS, nowMS)
	if err != nil {
		return false, nil, err
	}
	if rows, err := res.RowsAffected(); err == nil && rows > 0 {
		if err := tx.Commit(); err != nil {
			return false, nil, err
		}
		return true, &OutgoingSendKey{
			Key:              key,
			ConversationID:   conversationID,
			Status:           OutgoingSendStatusSending,
			OwnerID:          s.instanceID,
			ClaimToken:       claimToken,
			LeaseExpiresAtMS: leaseExpiresMS,
			CreatedAtMS:      nowMS,
			UpdatedAtMS:      nowMS,
		}, nil
	}

	existing, err := getOutgoingSendKeyTx(tx, key)
	if err != nil || existing == nil {
		return false, existing, err
	}
	if existing.Status != OutgoingSendStatusSending {
		if err := tx.Commit(); err != nil {
			return false, nil, err
		}
		return false, existing, nil
	}

	// Only reclaim an in-progress claim when its previous owner died/released
	// ownership (owner_id == "") or its bounded lease expired without heartbeat
	// renewal. Active sends in the live daemon keep their lease fresh.
	isStale := existing.OwnerID == "" || existing.LeaseExpiresAtMS <= nowMS
	if !isStale {
		if err := tx.Commit(); err != nil {
			return false, nil, err
		}
		return false, existing, nil
	}

	if resolvedID, alreadySent, err := resolveAlreadySentOutgoingSendTx(tx, existing); err != nil {
		return false, nil, err
	} else if alreadySent {
		if err := promoteOutgoingSendSentTx(tx, key, resolvedID, nowMS); err != nil {
			return false, nil, err
		}
		existing.MessageID = resolvedID
		existing.Status = OutgoingSendStatusSent
		existing.OwnerID = ""
		existing.ClaimToken = ""
		existing.LeaseExpiresAtMS = 0
		existing.UpdatedAtMS = nowMS
		if err := tx.Commit(); err != nil {
			return false, nil, err
		}
		return false, existing, nil
	}

	if _, err := tx.Exec(`
		UPDATE outgoing_send_keys
		SET conversation_id = COALESCE(NULLIF(?, ''), conversation_id),
			message_id = '',
			status = ?,
			owner_id = ?,
			claim_token = ?,
			lease_expires_at = ?,
			updated_at = ?
		WHERE idempotency_key = ?
	`, conversationID, OutgoingSendStatusSending, s.instanceID, claimToken, leaseExpiresMS, nowMS, key); err != nil {
		return false, nil, err
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	convID := existing.ConversationID
	if strings.TrimSpace(conversationID) != "" {
		convID = conversationID
	}
	return true, &OutgoingSendKey{
		Key:              key,
		ConversationID:   convID,
		Status:           OutgoingSendStatusSending,
		OwnerID:          s.instanceID,
		ClaimToken:       claimToken,
		LeaseExpiresAtMS: leaseExpiresMS,
		CreatedAtMS:      existing.CreatedAtMS,
		UpdatedAtMS:      nowMS,
	}, nil
}

// RecoverStaleOutgoingSendKeys recovers in-progress ('sending') claims whose
// lease expired or that carry no owner_id (e.g. legacy pre-migration rows).
// It is safe to run even when another Store instance is concurrently active on
// the same database because unexpired live claims are left untouched.
func (s *Store) RecoverStaleOutgoingSendKeys() (int, error) {
	return s.recoverOutgoingSendKeys(false)
}

// RecoverPriorInstanceOutgoingSendKeys recovers all in-progress ('sending')
// claims owned by any prior Store instance (owner_id != s.instanceID),
// including unexpired leases. Callers MUST hold an exclusive daemon/instance
// lock guaranteeing no prior instance is still active.
func (s *Store) RecoverPriorInstanceOutgoingSendKeys() (int, error) {
	return s.recoverOutgoingSendKeys(true)
}

func (s *Store) recoverOutgoingSendKeys(includeUnexpired bool) (int, error) {
	if s == nil {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	nowMS := s.nowMS()
	var (
		rows *sql.Rows
	)
	if includeUnexpired {
		rows, err = tx.Query(`
			SELECT `+outgoingSendKeyColumns+`
			FROM outgoing_send_keys
			WHERE status = ? AND owner_id != ?
		`, OutgoingSendStatusSending, s.instanceID)
	} else {
		rows, err = tx.Query(`
			SELECT `+outgoingSendKeyColumns+`
			FROM outgoing_send_keys
			WHERE status = ? AND owner_id != ? AND (owner_id = '' OR lease_expires_at <= ?)
		`, OutgoingSendStatusSending, s.instanceID, nowMS)
	}
	if err != nil {
		return 0, err
	}

	var stale []OutgoingSendKey
	for rows.Next() {
		item, serr := scanOutgoingSendKey(rows)
		if serr != nil {
			rows.Close()
			return 0, serr
		}
		stale = append(stale, *item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	recovered := 0
	for i := range stale {
		item := &stale[i]
		resolvedID, alreadySent, err := resolveAlreadySentOutgoingSendTx(tx, item)
		if err != nil {
			return 0, err
		}
		if alreadySent {
			if err := promoteOutgoingSendSentTx(tx, item.Key, resolvedID, nowMS); err != nil {
				return 0, err
			}
			recovered++
			continue
		}
		if item.OwnerID != "" || item.ClaimToken != "" || item.LeaseExpiresAtMS > 0 {
			if _, err := tx.Exec(`
				UPDATE outgoing_send_keys
				SET owner_id = '',
					claim_token = '',
					lease_expires_at = 0,
					updated_at = ?
				WHERE idempotency_key = ?
			`, nowMS, item.Key); err != nil {
				return 0, err
			}
			recovered++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return recovered, nil
}

func promoteOutgoingSendSentTx(tx *sql.Tx, key, resolvedID string, nowMS int64) error {
	if _, err := tx.Exec(`
		UPDATE outgoing_send_keys
		SET message_id = ?,
			status = ?,
			owner_id = '',
			claim_token = '',
			lease_expires_at = 0,
			updated_at = ?
		WHERE idempotency_key = ?
	`, resolvedID, OutgoingSendStatusSent, nowMS, key); err != nil {
		return err
	}
	if strings.HasPrefix(key, draftSendKeyPrefix) {
		draftID := strings.TrimPrefix(key, draftSendKeyPrefix)
		if draftID != "" {
			if _, err := tx.Exec(`DELETE FROM drafts WHERE draft_id = ?`, draftID); err != nil {
				return err
			}
		}
	}
	return nil
}

// BindOutgoingSendMessageID records the reserved local placeholder message_id on
// an active in-flight send claim before network dispatch so crash recovery can
// still correlate an out-of-order echo or persisted message if the daemon dies
// before CompleteOutgoingSendKey runs.
func (s *Store) BindOutgoingSendMessageID(key, claimToken, messageID string) error {
	return s.bindOutgoingSendMessageIDExec(s.db, key, claimToken, messageID)
}

func (s *Store) bindOutgoingSendMessageIDTx(tx *sql.Tx, key, claimToken, messageID string) error {
	return s.bindOutgoingSendMessageIDExec(tx, key, claimToken, messageID)
}

func (s *Store) bindOutgoingSendMessageIDExec(exec sqlExecer, key, claimToken, messageID string) error {
	if s == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	claimToken = strings.TrimSpace(claimToken)
	messageID = strings.TrimSpace(messageID)
	if key == "" || messageID == "" {
		return nil
	}
	nowMS := s.nowMS()
	var (
		res sql.Result
		err error
	)
	if claimToken != "" {
		res, err = exec.Exec(`
			UPDATE outgoing_send_keys
			SET message_id = ?, updated_at = ?
			WHERE idempotency_key = ?
			  AND status = ?
			  AND owner_id = ?
			  AND claim_token = ?
			  AND (message_id = '' OR message_id = ?)
		`, messageID, nowMS, key, OutgoingSendStatusSending, s.instanceID, claimToken, messageID)
		if err != nil {
			return err
		}
		if rows, rerr := res.RowsAffected(); rerr == nil && rows == 0 {
			return ErrSendClaimLost
		}
		return nil
	}
	_, err = exec.Exec(`
		UPDATE outgoing_send_keys
		SET message_id = ?, updated_at = ?
		WHERE idempotency_key = ?
		  AND status = ?
		  AND owner_id = ?
		  AND message_id = ''
	`, messageID, nowMS, key, OutgoingSendStatusSending, s.instanceID)
	return err
}

// RenewOutgoingSendKeyLease extends the lease of an active in-flight send
// claim owned by this Store instance and matching claimToken. Returns false if
// the claim is no longer active for this owner/token.
func (s *Store) RenewOutgoingSendKeyLease(key, claimToken string) (bool, error) {
	if s == nil {
		return false, nil
	}
	key = strings.TrimSpace(key)
	claimToken = strings.TrimSpace(claimToken)
	if key == "" {
		return false, nil
	}
	nowMS := s.nowMS()
	leaseExpiresMS := nowMS + s.sendLeaseTTL().Milliseconds()
	var (
		res sql.Result
		err error
	)
	if claimToken != "" {
		res, err = s.db.Exec(`
			UPDATE outgoing_send_keys
			SET lease_expires_at = ?, updated_at = ?
			WHERE idempotency_key = ?
			  AND status = ?
			  AND owner_id = ?
			  AND claim_token = ?
		`, leaseExpiresMS, nowMS, key, OutgoingSendStatusSending, s.instanceID, claimToken)
	} else {
		res, err = s.db.Exec(`
			UPDATE outgoing_send_keys
			SET lease_expires_at = ?, updated_at = ?
			WHERE idempotency_key = ?
			  AND status = ?
			  AND owner_id = ?
		`, leaseExpiresMS, nowMS, key, OutgoingSendStatusSending, s.instanceID)
	}
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	return err == nil && rows > 0, nil
}

func resolveAlreadySentOutgoingSendTx(tx *sql.Tx, item *OutgoingSendKey) (string, bool, error) {
	if item == nil {
		return "", false, nil
	}
	msgID := strings.TrimSpace(item.MessageID)
	convID := strings.TrimSpace(item.ConversationID)
	// Require a bound placeholder/message ID before treating a crashed claim as
	// already sent. Unbound claims never reached ReserveGoogleTmpAliasForClaim,
	// so promoting solely by idempotency_key would risk colliding with an older
	// unrelated message row.
	if msgID == "" {
		return "", false, nil
	}

	// 1. Authoritative exact echo recorded in outgoing_tmp_aliases.
	// Note: migrateMessageReferencesTx may have already promoted item.MessageID
	// from local_message_id to echoed_message_id, so match either column.
	var echoedID string
	err := tx.QueryRow(`
		SELECT echoed_message_id
		FROM outgoing_tmp_aliases
		WHERE (local_message_id = ? OR echoed_message_id = ?)
		  AND echoed_message_id != ''
		  AND match_kind = ?
		  AND (? = '' OR conversation_id = '' OR conversation_id = ?)
		ORDER BY matched_at DESC, created_at DESC, rowid DESC
		LIMIT 1
	`, msgID, msgID, tmpMatchExact, convID, convID).Scan(&echoedID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	if echoedID != "" {
		storedStatus, exists, merr := lookupMessageStatusTx(tx, echoedID, convID)
		if merr != nil {
			return "", false, merr
		}
		if !exists || !strings.HasPrefix(storedStatus, "OUTGOING_FAILED") {
			return echoedID, true, nil
		}
	}

	// 2. Outgoing message row already persisted in messages (excluding failed
	// OUTGOING_FAILED:* placeholder rows).
	storedStatus, exists, err := lookupMessageStatusTx(tx, msgID, convID)
	if err != nil || !exists {
		return "", false, err
	}
	if !strings.HasPrefix(storedStatus, "OUTGOING_FAILED") {
		return msgID, true, nil
	}

	return "", false, nil
}

func lookupMessageStatusTx(tx *sql.Tx, messageID, convID string) (string, bool, error) {
	var storedStatus string
	err := tx.QueryRow(`
		SELECT status
		FROM messages
		WHERE message_id = ?
		  AND (? = '' OR conversation_id = ?)
		LIMIT 1
	`, messageID, convID, convID).Scan(&storedStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return storedStatus, true, nil
}

func scanOutgoingSendKey(scanner interface{ Scan(...any) error }) (*OutgoingSendKey, error) {
	var item OutgoingSendKey
	if err := scanner.Scan(
		&item.Key, &item.ConversationID, &item.MessageID, &item.Status,
		&item.OwnerID, &item.ClaimToken, &item.LeaseExpiresAtMS, &item.CreatedAtMS, &item.UpdatedAtMS,
	); err != nil {
		return nil, err
	}
	return &item, nil
}

func getOutgoingSendKey(q interface{ QueryRow(string, ...any) *sql.Row }, key string) (*OutgoingSendKey, error) {
	row := q.QueryRow(`
		SELECT `+outgoingSendKeyColumns+`
		FROM outgoing_send_keys
		WHERE idempotency_key = ?
	`, key)
	item, err := scanOutgoingSendKey(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return item, nil
}

func getOutgoingSendKeyTx(tx *sql.Tx, key string) (*OutgoingSendKey, error) {
	return getOutgoingSendKey(tx, key)
}

func (s *Store) GetOutgoingSendKey(key string) (*OutgoingSendKey, error) {
	if s == nil {
		return nil, nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	return getOutgoingSendKey(s.db, key)
}

func (s *Store) CompleteOutgoingSendKey(key, messageID, status string) error {
	if s == nil {
		return nil
	}
	return s.completeOutgoingSendKeyExec(s.db, key, "", messageID, status, s.nowMS())
}

// CompleteOutgoingSendKeyForClaim finalizes an active in-flight claim only if
// it is still in 'sending' status and owned by this Store instance with
// claimToken, preventing a stalled caller from clobbering a reclaimed or
// already-completed key after lease loss.
func (s *Store) CompleteOutgoingSendKeyForClaim(key, claimToken, messageID, status string) error {
	if s == nil {
		return nil
	}
	return s.completeOutgoingSendKeyExec(s.db, key, claimToken, messageID, status, s.nowMS())
}

func (s *Store) completeOutgoingSendKeyTx(tx *sql.Tx, key, claimToken, messageID, status string, nowMS int64) error {
	return s.completeOutgoingSendKeyExec(tx, key, claimToken, messageID, status, nowMS)
}

func (s *Store) completeOutgoingSendKeyExec(exec sqlExecer, key, claimToken, messageID, status string, nowMS int64) error {
	if s == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	claimToken = strings.TrimSpace(claimToken)
	whereClause := `WHERE idempotency_key = ? AND (status != ? OR owner_id = '' OR owner_id = ?)`
	whereArgs := []any{key, OutgoingSendStatusSending, s.instanceID}
	if claimToken != "" {
		whereClause = `WHERE idempotency_key = ? AND status = ? AND owner_id = ? AND claim_token = ?`
		whereArgs = []any{key, OutgoingSendStatusSending, s.instanceID, claimToken}
	}

	msgExpr := `?`
	args := []any{messageID}
	if status != OutgoingSendStatusFailed && strings.HasPrefix(strings.TrimSpace(messageID), "tmp_") {
		msgExpr = `COALESCE((
			SELECT echoed_message_id
			FROM outgoing_tmp_aliases
			WHERE local_message_id = ?
				AND echoed_message_id != ''
				AND match_kind = ?
			ORDER BY matched_at DESC, created_at DESC, rowid DESC
			LIMIT 1
		), ?)`
		args = []any{strings.TrimSpace(messageID), tmpMatchExact, messageID}
	}
	args = append(args, status, nowMS)
	args = append(args, whereArgs...)
	_, err := exec.Exec(`
		UPDATE outgoing_send_keys
		SET message_id = `+msgExpr+`,
			status = ?,
			owner_id = '',
			claim_token = '',
			lease_expires_at = 0,
			updated_at = ?
		`+whereClause, args...)
	return err
}

func (s *Store) ReleaseOutgoingSendKey(key string) error {
	if s == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	_, err := s.db.Exec(`
		DELETE FROM outgoing_send_keys
		WHERE idempotency_key = ?
		  AND (status != ? OR owner_id = '' OR owner_id = ?)
	`, key, OutgoingSendStatusSending, s.instanceID)
	return err
}

// ReleaseOutgoingSendKeyForClaim releases an active in-flight claim only if it
// is still in 'sending' status and owned by this Store instance with claimToken.
func (s *Store) ReleaseOutgoingSendKeyForClaim(key, claimToken string) error {
	if s == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	claimToken = strings.TrimSpace(claimToken)
	if key == "" {
		return nil
	}
	if claimToken == "" {
		return s.ReleaseOutgoingSendKey(key)
	}
	_, err := s.db.Exec(`
		DELETE FROM outgoing_send_keys
		WHERE idempotency_key = ?
		  AND status = ?
		  AND owner_id = ?
		  AND claim_token = ?
	`, key, OutgoingSendStatusSending, s.instanceID, claimToken)
	return err
}
