package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

const (
	pendingPeerReceiptTTLMS     = int64(24 * time.Hour / time.Millisecond)
	maxPendingPeerReceipts      = 512
	maxTotalPendingPeerReceipts = 4096
	drainPendingBatchSize       = 256
)

// PendingPeerReceipt is an unmatched peer delivery/read receipt persisted so
// out-of-order outbox confirmation or late sync echoes can still claim it across
// both direct Confirm commits and process restarts.
type PendingPeerReceipt struct {
	AccountID            string
	RemoteMessageID      string
	ActorRaw             string
	RemoteConversationID string
	ReceiptStatus        string
	CreatedAtMS          int64
	UpdatedAtMS          int64
}

type sqlQueryExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SavePendingPeerReceipt persists an unmatched peer receipt keyed by
// (account_id, remote_message_id, actor_raw) so one sender can never overwrite
// another's pending receipt for the same remote message ID or timestamp.
func (r *MessageRepository) SavePendingPeerReceipt(
	ctx context.Context,
	receipt PendingPeerReceipt,
) error {
	if r == nil || r.store == nil || r.store.db == nil {
		return fmt.Errorf("save pending peer receipt: store is nil")
	}
	accountID := strings.TrimSpace(receipt.AccountID)
	remoteMessageID := strings.TrimSpace(receipt.RemoteMessageID)
	actorRaw := strings.TrimSpace(receipt.ActorRaw)
	normalizedStatus, ok := NormalizeReceiptStatus(receipt.ReceiptStatus)
	if accountID == "" || remoteMessageID == "" || actorRaw == "" || !ok {
		return nil
	}
	nowMS, err := r.nowMS("save pending peer receipt")
	if err != nil {
		return err
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save pending peer receipt: begin transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM pending_peer_receipts
		WHERE created_at_ms < ?
	`, nowMS-pendingPeerReceiptTTLMS); err != nil {
		return fmt.Errorf("prune expired pending peer receipts: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pending_peer_receipts (
			account_id,
			remote_message_id,
			actor_raw,
			remote_conversation_id,
			receipt_status,
			created_at_ms,
			updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, remote_message_id, actor_raw) DO UPDATE SET
			remote_conversation_id = CASE
				WHEN excluded.remote_conversation_id != '' THEN excluded.remote_conversation_id
				ELSE pending_peer_receipts.remote_conversation_id
			END,
			receipt_status = CASE
				WHEN excluded.receipt_status = 'read' THEN 'read'
				WHEN excluded.receipt_status = 'delivered' AND pending_peer_receipts.receipt_status = '' THEN 'delivered'
				ELSE pending_peer_receipts.receipt_status
			END,
			updated_at_ms = MAX(pending_peer_receipts.updated_at_ms, excluded.updated_at_ms)
	`,
		accountID,
		remoteMessageID,
		actorRaw,
		strings.TrimSpace(receipt.RemoteConversationID),
		normalizedStatus,
		nowMS,
		nowMS,
	); err != nil {
		return fmt.Errorf("upsert pending peer receipt: %w", mapConstraintError(err))
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM pending_peer_receipts
		WHERE account_id = ?
		  AND actor_raw = ?
		  AND remote_message_id IN (
			SELECT remote_message_id
			FROM pending_peer_receipts
			WHERE account_id = ?
			  AND actor_raw = ?
			ORDER BY created_at_ms DESC, updated_at_ms DESC, remote_message_id ASC
			LIMIT -1 OFFSET ?
		  )
	`, accountID, actorRaw, accountID, actorRaw, maxPendingPeerReceipts); err != nil {
		return fmt.Errorf("cap pending peer receipts: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM pending_peer_receipts
		WHERE rowid IN (
			SELECT rowid
			FROM pending_peer_receipts
			ORDER BY created_at_ms DESC, updated_at_ms DESC, account_id ASC, actor_raw ASC, remote_message_id ASC
			LIMIT -1 OFFSET ?
		)
	`, maxTotalPendingPeerReceipts); err != nil {
		return fmt.Errorf("cap total pending peer receipts: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save pending peer receipt: commit: %w", err)
	}
	return nil
}

// DeletePendingPeerReceipt deletes one consumed pending peer receipt key.
func (r *MessageRepository) DeletePendingPeerReceipt(
	ctx context.Context,
	accountID, remoteMessageID, actorRaw string,
) error {
	if r == nil || r.store == nil || r.store.db == nil {
		return nil
	}
	return deletePendingPeerReceiptExec(ctx, r.store.db, accountID, remoteMessageID, actorRaw)
}

func deletePendingPeerReceiptExec(
	ctx context.Context,
	exec sqlQueryExecutor,
	accountID, remoteMessageID, actorRaw string,
) error {
	accountID = strings.TrimSpace(accountID)
	remoteMessageID = strings.TrimSpace(remoteMessageID)
	actorRaw = strings.TrimSpace(actorRaw)
	if accountID == "" || remoteMessageID == "" || actorRaw == "" {
		return nil
	}
	if _, err := exec.ExecContext(ctx, `
		DELETE FROM pending_peer_receipts
		WHERE account_id = ? AND remote_message_id = ? AND actor_raw = ?
	`, accountID, remoteMessageID, actorRaw); err != nil {
		return fmt.Errorf("delete pending peer receipt: %w", err)
	}
	return nil
}

// ReconcilePendingPeerReceiptsForMessage drains any durable pending peer receipts
// targeting msg (for example from an earlier receipt before an echo landed) and
// reports whether msg's receipt_status advanced.
func (r *MessageRepository) ReconcilePendingPeerReceiptsForMessage(
	ctx context.Context,
	msg Message,
) (bool, error) {
	if r == nil || r.store == nil || r.store.db == nil {
		return false, nil
	}
	nowMS, err := r.nowMS("reconcile pending peer receipts")
	if err != nil {
		return false, err
	}
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("reconcile pending peer receipts: begin transaction: %w", err)
	}
	defer tx.Rollback()

	changed, err := r.store.reconcilePendingPeerReceiptsForMessageTx(ctx, tx, msg.AccountID, msg.MessageID, nowMS)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("reconcile pending peer receipts: commit: %w", err)
	}
	return changed, nil
}

// DrainPendingPeerReceipts replays non-expired pending peer receipts against
// already-confirmed outgoing messages (e.g. left behind if the process exited
// or reconciliation timed out after Outbox.Confirm committed).
func (r *MessageRepository) DrainPendingPeerReceipts(ctx context.Context) (int, error) {
	if r == nil || r.store == nil || r.store.db == nil {
		return 0, nil
	}
	nowMS, err := r.nowMS("drain pending peer receipts")
	if err != nil {
		return 0, err
	}
	if _, err := r.store.db.ExecContext(ctx, `
		DELETE FROM pending_peer_receipts
		WHERE created_at_ms < ?
	`, nowMS-pendingPeerReceiptTTLMS); err != nil {
		return 0, fmt.Errorf("prune expired pending peer receipts: %w", err)
	}

	applied := 0
	scanned := 0
	var (
		hasCursor     bool
		lastCreated   int64
		lastUpdated   int64
		lastAccountID string
		lastRemoteID  string
		lastActorRaw  string
	)
	for scanned < maxTotalPendingPeerReceipts {
		limit := drainPendingBatchSize
		if remaining := maxTotalPendingPeerReceipts - scanned; remaining < limit {
			limit = remaining
		}

		tx, err := r.store.db.BeginTx(ctx, nil)
		if err != nil {
			return applied, fmt.Errorf("drain pending peer receipts: begin transaction: %w", err)
		}

		var rows *sql.Rows
		if !hasCursor {
			rows, err = tx.QueryContext(ctx, `
				SELECT account_id, remote_message_id, actor_raw, remote_conversation_id, receipt_status, created_at_ms, updated_at_ms
				FROM pending_peer_receipts
				ORDER BY created_at_ms ASC, updated_at_ms ASC, account_id ASC, remote_message_id ASC, actor_raw ASC
				LIMIT ?
			`, limit)
		} else {
			rows, err = tx.QueryContext(ctx, `
				SELECT account_id, remote_message_id, actor_raw, remote_conversation_id, receipt_status, created_at_ms, updated_at_ms
				FROM pending_peer_receipts
				WHERE (created_at_ms > ?)
				   OR (created_at_ms = ? AND updated_at_ms > ?)
				   OR (created_at_ms = ? AND updated_at_ms = ? AND account_id > ?)
				   OR (created_at_ms = ? AND updated_at_ms = ? AND account_id = ? AND remote_message_id > ?)
				   OR (created_at_ms = ? AND updated_at_ms = ? AND account_id = ? AND remote_message_id = ? AND actor_raw > ?)
				ORDER BY created_at_ms ASC, updated_at_ms ASC, account_id ASC, remote_message_id ASC, actor_raw ASC
				LIMIT ?
			`, lastCreated, lastCreated, lastUpdated, lastCreated, lastUpdated, lastAccountID, lastCreated, lastUpdated, lastAccountID, lastRemoteID, lastCreated, lastUpdated, lastAccountID, lastRemoteID, lastActorRaw, limit)
		}
		if err != nil {
			_ = tx.Rollback()
			return applied, fmt.Errorf("list pending peer receipts for startup drain: %w", err)
		}
		pendingList, err := collectRows(rows, func(row rowScanner) (PendingPeerReceipt, error) {
			var p PendingPeerReceipt
			err := row.Scan(
				&p.AccountID,
				&p.RemoteMessageID,
				&p.ActorRaw,
				&p.RemoteConversationID,
				&p.ReceiptStatus,
				&p.CreatedAtMS,
				&p.UpdatedAtMS,
			)
			return p, err
		})
		if err != nil {
			_ = tx.Rollback()
			return applied, fmt.Errorf("scan pending peer receipts for startup drain: %w", err)
		}
		if len(pendingList) == 0 {
			_ = tx.Rollback()
			break
		}

		batchApplied := 0
		for _, pending := range pendingList {
			upgraded, _, drop, applyErr := applyPeerReceiptTx(ctx, tx, pending)
			if applyErr != nil {
				_ = tx.Rollback()
				return applied, applyErr
			}
			if drop {
				if err := deletePendingPeerReceiptExec(ctx, tx, pending.AccountID, pending.RemoteMessageID, pending.ActorRaw); err != nil {
					_ = tx.Rollback()
					return applied, err
				}
			}
			if upgraded {
				batchApplied++
			}
		}

		if err := tx.Commit(); err != nil {
			return applied, fmt.Errorf("drain pending peer receipts: commit: %w", err)
		}
		applied += batchApplied
		scanned += len(pendingList)
		last := pendingList[len(pendingList)-1]
		hasCursor = true
		lastCreated = last.CreatedAtMS
		lastUpdated = last.UpdatedAtMS
		lastAccountID = last.AccountID
		lastRemoteID = last.RemoteMessageID
		lastActorRaw = last.ActorRaw
		if len(pendingList) < limit {
			break
		}
	}
	return applied, nil
}

// IsSignalLocalAliasRemoteID reports whether remoteID is an unanchored Signal
// local:<sha1> alias that participates in receipt ambiguity checks without
// ever being upgraded itself.
func IsSignalLocalAliasRemoteID(remoteID string) bool {
	return strings.HasPrefix(strings.TrimSpace(remoteID), "local:")
}

// FindOutgoingSignalCandidatesForRemoteID returns outgoing messages in accountID
// matching rawRemoteID directly or via Signal's per-conversation local:<sha1>
// alias when rawRemoteID is a positive decimal timestamp. Unanchored local:<sha1>
// rows are returned so ambiguity checks count them instead of misattributing a
// colliding receipt to another chat, while receipt handlers still refuse to
// upgrade local:<sha1> rows themselves.
func (s *Store) FindOutgoingSignalCandidatesForRemoteID(
	ctx context.Context,
	accountID, rawRemoteID string,
) ([]Message, error) {
	return findOutgoingSignalCandidatesTx(ctx, s.db, accountID, rawRemoteID)
}

func findOutgoingSignalCandidatesTx(
	ctx context.Context,
	q sqlQueryExecutor,
	accountID, rawRemoteID string,
) ([]Message, error) {
	accountID = strings.TrimSpace(accountID)
	rawRemoteID = strings.TrimSpace(rawRemoteID)
	if accountID == "" || rawRemoteID == "" {
		return nil, nil
	}
	lookupIDs := []string{rawRemoteID}
	if ts, err := strconv.ParseInt(rawRemoteID, 10, 64); err == nil && ts > 0 {
		seen := map[string]struct{}{rawRemoteID: {}}
		rows, err := q.QueryContext(ctx, `
			SELECT remote_conversation_id
			FROM conversations
			WHERE account_id = ?
		`, accountID)
		if err != nil {
			return nil, fmt.Errorf("list conversations for signal alias lookup: %w", err)
		}
		var remoteConvIDs []string
		for rows.Next() {
			var remoteConvID string
			if scanErr := rows.Scan(&remoteConvID); scanErr != nil {
				rows.Close()
				return nil, fmt.Errorf("scan conversation remote id for signal alias: %w", scanErr)
			}
			remoteConvIDs = append(remoteConvIDs, remoteConvID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate conversation remote ids for signal alias: %w", err)
		}
		rows.Close()
		for _, remoteConvID := range remoteConvIDs {
			alias := v2keys.SignalLocalAlias(remoteConvID, ts)
			if _, exists := seen[alias]; !exists {
				seen[alias] = struct{}{}
				lookupIDs = append(lookupIDs, alias)
			}
		}
	}
	return findOutgoingMessagesByRemoteIDsTx(ctx, q, accountID, lookupIDs)
}

// VerifyReceiptSenderForConversation verifies whether actorRaw is permitted to
// send a peer receipt for conv. Group conversations require an active
// participant identity match; direct conversations match active peer
// participants, normalized remote conversation IDs, or linked person IDs.
func (s *Store) VerifyReceiptSenderForConversation(
	ctx context.Context,
	accountID, platform string,
	conv Conversation,
	receiptRemoteConversationID, actorRaw string,
) (bool, error) {
	return verifyReceiptSenderForConversationTx(
		ctx, s.db, accountID, platform, conv, receiptRemoteConversationID, actorRaw,
	)
}

func (s *Store) reconcilePendingPeerReceiptsForMessageTx(
	ctx context.Context,
	q sqlQueryExecutor,
	accountID, messageID string,
	nowMS int64,
) (bool, error) {
	accountID = strings.TrimSpace(accountID)
	messageID = strings.TrimSpace(messageID)
	if accountID == "" || messageID == "" {
		return false, nil
	}
	msg, err := scanMessage(q.QueryRowContext(ctx, `
		SELECT `+messageColumns+`
		FROM messages
		WHERE message_id = ? AND account_id = ?
	`, messageID, accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read message %q for pending receipt reconcile: %w", messageID, err)
	}
	if msg.Direction != MessageDirectionOutgoing || msg.State == MessageStateDeleted ||
		msg.ReceiptStatus == "failed" || msg.ReceiptStatus == "read" {
		return false, nil
	}

	var bridgeKey string
	err = q.QueryRowContext(ctx, `SELECT bridge_key FROM accounts WHERE account_id = ?`, accountID).Scan(&bridgeKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read account %q bridge key: %w", accountID, err)
	}
	platform := receiptPlatformForBridgeKey(bridgeKey)
	if platform != "signal" && platform != "whatsapp" {
		return false, nil
	}

	rows, err := q.QueryContext(ctx, `
		SELECT account_id, remote_message_id, actor_raw, remote_conversation_id, receipt_status, created_at_ms, updated_at_ms
		FROM pending_peer_receipts
		WHERE account_id = ?
		  AND remote_message_id = ?
		  AND created_at_ms >= ?
		ORDER BY created_at_ms ASC, updated_at_ms ASC
	`, accountID, msg.RemoteMessageID, nowMS-pendingPeerReceiptTTLMS)
	if err != nil {
		return false, fmt.Errorf("query pending peer receipts for %q: %w", messageID, err)
	}
	pendingList, err := collectRows(rows, func(row rowScanner) (PendingPeerReceipt, error) {
		var p PendingPeerReceipt
		err := row.Scan(
			&p.AccountID,
			&p.RemoteMessageID,
			&p.ActorRaw,
			&p.RemoteConversationID,
			&p.ReceiptStatus,
			&p.CreatedAtMS,
			&p.UpdatedAtMS,
		)
		return p, err
	})
	if err != nil {
		return false, fmt.Errorf("scan pending peer receipts for %q: %w", messageID, err)
	}
	if len(pendingList) == 0 {
		return false, nil
	}

	changed := false
	for _, pending := range pendingList {
		upgraded, _, drop, err := applyPeerReceiptTx(ctx, q, pending)
		if err != nil {
			return changed, err
		}
		if drop {
			if err := deletePendingPeerReceiptExec(ctx, q, pending.AccountID, pending.RemoteMessageID, pending.ActorRaw); err != nil {
				return changed, err
			}
		}
		if upgraded {
			changed = true
		}
	}
	return changed, nil
}

func applyPeerReceiptTx(
	ctx context.Context,
	q sqlQueryExecutor,
	pending PendingPeerReceipt,
) (applied bool, matched bool, drop bool, err error) {
	nextStatus, ok := NormalizeReceiptStatus(pending.ReceiptStatus)
	if !ok {
		return false, false, true, nil
	}
	var bridgeKey string
	err = q.QueryRowContext(ctx, `SELECT bridge_key FROM accounts WHERE account_id = ?`, pending.AccountID).Scan(&bridgeKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, err
	}
	platform := receiptPlatformForBridgeKey(bridgeKey)
	if platform == "whatsapp" {
		conv, err := getConversationByRemoteTx(ctx, q, pending.AccountID, v2keys.NormalizeRemoteConversationID(platform, pending.RemoteConversationID))
		if errors.Is(err, ErrNotFound) {
			return false, false, false, nil
		}
		if err != nil {
			return false, false, false, err
		}
		candidates, err := findOutgoingMessagesByRemoteIDsTx(ctx, q, pending.AccountID, []string{pending.RemoteMessageID})
		if err != nil {
			return false, false, false, err
		}
		var scoped []Message
		for _, candidate := range candidates {
			if candidate.ConversationID == conv.ConversationID {
				scoped = append(scoped, candidate)
			}
		}
		if len(scoped) != 1 {
			return false, false, false, nil
		}
		upgraded, err := upgradeOutgoingReceiptStatusByMessageIDTx(ctx, q, scoped[0].MessageID, nextStatus)
		return upgraded, true, true, err
	}
	if platform != "signal" {
		return false, false, false, nil
	}
	candidates, err := findOutgoingSignalCandidatesTx(ctx, q, pending.AccountID, pending.RemoteMessageID)
	if err != nil {
		return false, false, false, err
	}
	var verified []Message
	hasGroupCandidate := false
	hasUnverifiedGroupCandidate := false
	for _, candidate := range candidates {
		conv, convErr := getConversationTx(ctx, q, candidate.ConversationID)
		if errors.Is(convErr, ErrNotFound) {
			continue
		}
		if convErr != nil {
			return false, false, false, convErr
		}
		if conv.Kind == ConversationKindGroup {
			hasGroupCandidate = true
		}
		ok, verifyErr := verifyReceiptSenderForConversationTx(
			ctx, q, pending.AccountID, platform, conv, pending.RemoteConversationID, pending.ActorRaw,
		)
		if verifyErr != nil {
			return false, false, false, verifyErr
		}
		if ok {
			verified = append(verified, candidate)
		} else if conv.Kind == ConversationKindGroup {
			hasUnverifiedGroupCandidate = true
		}
	}
	if hasUnverifiedGroupCandidate || len(verified) > 1 {
		return false, false, true, nil
	}
	if len(verified) != 1 {
		// Drop unverified group candidates (e.g. rosterless v2 group or inactive
		// member) instead of leaving them in pending_peer_receipts for 24h, while
		// keeping rows where candidates only sit in other peers' direct chats.
		return false, false, hasGroupCandidate, nil
	}
	if IsSignalLocalAliasRemoteID(verified[0].RemoteMessageID) {
		return false, false, true, nil
	}
	upgraded, err := upgradeOutgoingReceiptStatusByMessageIDTx(ctx, q, verified[0].MessageID, nextStatus)
	return upgraded, true, true, err
}

func receiptPlatformForBridgeKey(bridgeKey string) string {
	switch strings.TrimSpace(bridgeKey) {
	case "signal_cli", "signal":
		return "signal"
	case "whatsmeow", "whatsapp":
		return "whatsapp"
	default:
		return strings.TrimSpace(bridgeKey)
	}
}

func verifyReceiptSenderForConversationTx(
	ctx context.Context,
	q sqlQueryExecutor,
	accountID, platform string,
	conv Conversation,
	receiptRemoteConversationID, actorRaw string,
) (bool, error) {
	actorRaw = strings.TrimSpace(actorRaw)
	if actorRaw == "" {
		return false, nil
	}
	actorPersonID := resolveActorPersonIDTx(ctx, q, accountID, platform, actorRaw)
	matchesValue := func(candidate string) bool {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return false
		}
		if platform == "signal" {
			return signalAddressesMatch(candidate, actorRaw)
		}
		return strings.EqualFold(candidate, actorRaw)
	}
	matchesPerson := func(identityID string) bool {
		if actorPersonID == "" {
			return false
		}
		personID, ok := getPersonIDForIdentityTx(ctx, q, identityID)
		return ok && personID == actorPersonID
	}

	rows, err := q.QueryContext(ctx, `
		SELECT i.identity_id, i.canonical_value, i.raw_value, i.is_self
		FROM conversation_participants AS cp
		JOIN identities AS i ON i.identity_id = cp.identity_id
		WHERE cp.conversation_id = ?
		  AND cp.is_active = 1
		ORDER BY i.identity_id
	`, conv.ConversationID)
	if err != nil {
		return false, fmt.Errorf("list active participants for %q: %w", conv.ConversationID, err)
	}
	type activeIdentity struct {
		identityID     string
		canonicalValue string
		rawValue       string
		isSelf         bool
	}
	peers, err := collectRows(rows, func(row rowScanner) (activeIdentity, error) {
		var item activeIdentity
		err := row.Scan(&item.identityID, &item.canonicalValue, &item.rawValue, &item.isSelf)
		return item, err
	})
	if err != nil {
		return false, fmt.Errorf("scan active participants for %q: %w", conv.ConversationID, err)
	}
	for _, peer := range peers {
		if peer.isSelf {
			continue
		}
		if matchesValue(peer.canonicalValue) || matchesValue(peer.rawValue) || matchesPerson(peer.identityID) {
			return true, nil
		}
	}

	// Signal groups have no groupId on receipt envelopes, so verification requires
	// an active verified peer member — never fall back on empty rosters.
	if conv.Kind == ConversationKindGroup {
		return false, nil
	}

	convRemote := v2keys.NormalizeRemoteConversationID(platform, conv.RemoteConversationID)
	directRemote := v2keys.NormalizeRemoteConversationID(platform, receiptRemoteConversationID)
	if convRemote != "" && directRemote != "" && strings.EqualFold(convRemote, directRemote) {
		return true, nil
	}
	convAddress := strings.TrimSpace(conv.RemoteConversationID)
	if platform == "signal" {
		convAddress = strings.TrimPrefix(convAddress, "signal:")
	}
	if matchesValue(convAddress) {
		return true, nil
	}
	if actorPersonID != "" && convAddress != "" {
		if convPersonID := resolveActorPersonIDTx(ctx, q, accountID, platform, convAddress); convPersonID != "" && convPersonID == actorPersonID {
			return true, nil
		}
	}
	return false, nil
}

func signalAddressesMatch(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

func resolveActorPersonIDTx(
	ctx context.Context,
	q sqlQueryExecutor,
	accountID, platform, rawActor string,
) string {
	rawActor = strings.TrimSpace(rawActor)
	if rawActor == "" {
		return ""
	}
	key, err := v2keys.IdentityKey(accountID, platform, rawActor)
	if err != nil {
		return ""
	}
	var identityID string
	err = q.QueryRowContext(ctx, `
		SELECT identity_id
		FROM identities
		WHERE account_id = ? AND kind = ? AND canonical_value = ?
	`, accountID, key.Kind, key.Canonical).Scan(&identityID)
	if err != nil {
		return ""
	}
	personID, ok := getPersonIDForIdentityTx(ctx, q, identityID)
	if !ok {
		return ""
	}
	return personID
}

func getPersonIDForIdentityTx(
	ctx context.Context,
	q sqlQueryExecutor,
	identityID string,
) (string, bool) {
	var personID string
	err := q.QueryRowContext(ctx, `
		SELECT person_id
		FROM person_identities
		WHERE identity_id = ?
	`, identityID).Scan(&personID)
	if err != nil {
		return "", false
	}
	return personID, true
}
