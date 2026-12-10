package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ApplyMessageMutation updates an existing normalized message and marks the
// mutation's durable source frame processed in the same transaction. updated
// reports whether the target message existed. A missing target is a benign
// no-op, but the source frame is still marked processed.
func (r *MessageRepository) ApplyMessageMutation(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteMessageID string,
	kind string,
	body string,
	inboxID string,
) (updated bool, err error) {
	if kind != "edit" && kind != "delete" {
		return false, fmt.Errorf("apply message mutation: unsupported kind %q", kind)
	}

	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf(
			"apply %s mutation to message (%q, %q, %q): begin transaction: %w",
			kind,
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	defer tx.Rollback()

	var inboxAccountID string
	if err := tx.QueryRowContext(ctx, `
		SELECT account_id
		FROM inbox
		WHERE inbox_id = ?
	`, inboxID).Scan(&inboxAccountID); errors.Is(err, sql.ErrNoRows) {
		return false, invalidMessageError(
			orphanMessageError(ErrOrphanMessageInbox),
			"mutation source inbox %q does not exist",
			inboxID,
		)
	} else if err != nil {
		return false, fmt.Errorf(
			"apply %s mutation to message (%q, %q, %q): read inbox %q: %w",
			kind,
			accountID,
			conversationID,
			remoteMessageID,
			inboxID,
			err,
		)
	}
	if inboxAccountID != accountID {
		return false, invalidMessageError(
			ErrCrossAccountMessage,
			"mutation source inbox %q account %q does not match message account %q",
			inboxID,
			inboxAccountID,
			accountID,
		)
	}

	nowMS, err := r.nowMS("apply message mutation")
	if err != nil {
		return false, err
	}

	var result sql.Result
	switch kind {
	case "edit":
		result, err = tx.ExecContext(ctx, `
			UPDATE messages
			SET body = ?, state = 'edited', updated_at_ms = MAX(updated_at_ms, ?)
			WHERE account_id = ?
			  AND conversation_id = ?
			  AND remote_message_id = ?
			  AND state != 'deleted'
		`, body, nowMS, accountID, conversationID, remoteMessageID)
	case "delete":
		result, err = tx.ExecContext(ctx, `
			UPDATE messages
			SET state = 'deleted', updated_at_ms = MAX(updated_at_ms, ?)
			WHERE account_id = ?
			  AND conversation_id = ?
			  AND remote_message_id = ?
		`, nowMS, accountID, conversationID, remoteMessageID)
	}
	if err != nil {
		if isSQLiteConstraint(err) {
			return false, invalidMessageConstraintError(
				nil,
				err,
				"apply %s mutation to message (%q, %q, %q)",
				kind,
				accountID,
				conversationID,
				remoteMessageID,
			)
		}
		return false, fmt.Errorf(
			"apply %s mutation to message (%q, %q, %q): %w",
			kind,
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf(
			"apply %s mutation to message (%q, %q, %q): read rows affected: %w",
			kind,
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	if affected != 0 && affected != 1 {
		return false, fmt.Errorf(
			"apply %s mutation to message (%q, %q, %q): affected %d rows, want at most 1",
			kind,
			accountID,
			conversationID,
			remoteMessageID,
			affected,
		)
	}

	if err := markInboxProcessed(ctx, tx, inboxID, accountID, nowMS); err != nil {
		return false, fmt.Errorf(
			"apply %s mutation to message (%q, %q, %q): %w",
			kind,
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	if err := tx.Commit(); err != nil {
		if isSQLiteConstraint(err) {
			return false, invalidMessageConstraintError(
				nil,
				err,
				"commit %s mutation to message (%q, %q, %q)",
				kind,
				accountID,
				conversationID,
				remoteMessageID,
			)
		}
		return false, fmt.Errorf(
			"apply %s mutation to message (%q, %q, %q): commit: %w",
			kind,
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	return affected == 1, nil
}

// ErrMessageDeleted reports that a message cannot be edited because it has already been deleted.
var ErrMessageDeleted = errors.New("message was deleted")

// ErrEditConflict reports that a message body changed concurrently before the
// outbound edit could be committed locally.
var ErrEditConflict = errors.New("message changed before edit completed")

// ApplyOutboundEdit updates an existing message's body and marks its state as
// 'edited' after a successful outbound edit dispatch, performing a
// compare-and-set on expectedBody so concurrent phone edits committed during
// dispatch are never overwritten. Deleted messages are never resurrected.
func (r *MessageRepository) ApplyOutboundEdit(
	ctx context.Context,
	accountID string,
	conversationID string,
	messageID string,
	expectedBody string,
	body string,
) error {
	return r.ApplyOutboundEditWithAcceptedAt(ctx, accountID, conversationID, messageID, expectedBody, body, 0)
}

// ApplyOutboundEditWithAcceptedAt behaves like ApplyOutboundEdit while also
// recording acceptedAtMS when the transport supplied a platform-accepted edit
// timestamp (for example Signal AcceptedAt) and clearing it otherwise.
func (r *MessageRepository) ApplyOutboundEditWithAcceptedAt(
	ctx context.Context,
	accountID string,
	conversationID string,
	messageID string,
	expectedBody string,
	body string,
	acceptedAtMS int64,
) error {
	nowMS, err := r.nowMS("apply outbound edit")
	if err != nil {
		return err
	}
	var acceptedAtArg *int64
	if acceptedAtMS > 0 {
		copied := acceptedAtMS
		acceptedAtArg = &copied
	}
	result, err := r.store.db.ExecContext(ctx, `
		UPDATE messages
		SET body = ?, state = 'edited', edit_accepted_at_ms = ?, updated_at_ms = MAX(updated_at_ms, ?)
		WHERE message_id = ?
		  AND account_id = ?
		  AND conversation_id = ?
		  AND state != 'deleted'
		  AND body = ?
	`, body, acceptedAtArg, nowMS, messageID, accountID, conversationID, expectedBody)
	if err != nil {
		return fmt.Errorf("apply outbound edit to message %q: %w", messageID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("apply outbound edit to message %q: read rows affected: %w", messageID, err)
	}
	if affected == 0 {
		var state string
		scanErr := r.store.db.QueryRowContext(ctx, `
			SELECT state
			FROM messages
			WHERE message_id = ?
			  AND account_id = ?
			  AND conversation_id = ?
		`, messageID, accountID, conversationID).Scan(&state)
		if scanErr == nil {
			if MessageState(state) == MessageStateDeleted {
				return fmt.Errorf("message %q in account %q conversation %q: %w", messageID, accountID, conversationID, ErrMessageDeleted)
			}
			return fmt.Errorf("message %q in account %q conversation %q: %w", messageID, accountID, conversationID, ErrEditConflict)
		}
		return fmt.Errorf("message %q in account %q conversation %q: %w", messageID, accountID, conversationID, ErrNotFound)
	}
	return nil
}

// GetLocalInstallationDevice resolves the account's persisted local device by
// its natural role instead of assuming a particular derived device ID.
func (s *Store) GetLocalInstallationDevice(
	ctx context.Context,
	accountID string,
) (Device, error) {
	device, err := scanDevice(s.db.QueryRowContext(ctx, `
		SELECT `+deviceColumns+`
		FROM devices
		WHERE account_id = ? AND kind = 'local_installation'
		ORDER BY is_current DESC, device_id
		LIMIT 1
	`, accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, fmt.Errorf(
			"local installation device for account %q: %w",
			accountID,
			ErrNotFound,
		)
	}
	if err != nil {
		return Device{}, fmt.Errorf(
			"get local installation device for account %q: %w",
			accountID,
			err,
		)
	}
	return device, nil
}

// BumpConversationRecency advances a conversation's last_message_at_ms to at
// least atMS. Message frames never re-upsert existing conversation rows (their
// titles and kinds are transport-refresh territory), so ingest recency flows
// through this targeted monotone update instead. A missing conversation is a
// no-op.
func (s *Store) BumpConversationRecency(conversationID string, atMS int64) error {
	if atMS <= 0 {
		return fmt.Errorf("bump conversation recency %q: time %d is not positive", conversationID, atMS)
	}
	_, err := s.db.Exec(
		`UPDATE conversations
		 SET last_message_at_ms = MAX(COALESCE(last_message_at_ms, 0), ?)
		 WHERE conversation_id = ?`,
		atMS,
		conversationID,
	)
	if err != nil {
		return fmt.Errorf("bump conversation recency %q: %w", conversationID, err)
	}
	return nil
}
