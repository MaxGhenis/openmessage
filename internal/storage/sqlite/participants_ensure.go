package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// EnsureConversationParticipant inserts one participant link if the
// (conversation, identity) pair is absent, leaving existing rows untouched.
// It reports whether a row was inserted. Account rules match
// ReplaceConversationParticipants: an empty account inherits the
// conversation's, a mismatched one is rejected.
func (s *Store) EnsureConversationParticipant(
	participant ConversationParticipant,
) (bool, error) {
	ctx := context.Background()
	conversationID := participant.ConversationID
	if conversationID == "" {
		return false, invalidParticipantError(nil, "participant names no conversation")
	}

	var conversationAccountID string
	if err := s.db.QueryRowContext(
		ctx,
		`SELECT account_id FROM conversations WHERE conversation_id = ?`,
		conversationID,
	).Scan(&conversationAccountID); errors.Is(err, sql.ErrNoRows) {
		return false, notFound("conversation", conversationID)
	} else if err != nil {
		return false, fmt.Errorf(
			"ensure participant for conversation %q: read account: %w", conversationID, err,
		)
	}

	accountID := participant.AccountID
	if accountID == "" {
		accountID = conversationAccountID
	}
	if accountID != conversationAccountID {
		return false, invalidParticipantError(
			ErrCrossAccountParticipant,
			"participant account %q does not match conversation account %q",
			accountID,
			conversationAccountID,
		)
	}

	result, err := s.db.ExecContext(ctx, `
		INSERT INTO conversation_participants (
			account_id,
			conversation_id,
			identity_id,
			role,
			display_name,
			is_active,
			joined_at_ms,
			left_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (conversation_id, identity_id) DO NOTHING
	`,
		accountID,
		conversationID,
		participant.IdentityID,
		participant.Role,
		participant.DisplayName,
		participant.IsActive,
		participant.JoinedAtMS,
		participant.LeftAtMS,
	)
	if err != nil {
		if isSQLiteConstraint(err) {
			return false, invalidParticipantConstraintError(
				nil,
				err,
				"ensure participant identity %q",
				participant.IdentityID,
			)
		}
		return false, fmt.Errorf(
			"ensure participant for conversation %q identity %q: %w",
			conversationID,
			participant.IdentityID,
			err,
		)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf(
			"ensure participant for conversation %q identity %q: rows affected: %w",
			conversationID,
			participant.IdentityID,
			err,
		)
	}
	return inserted > 0, nil
}

// AddConversationMembers makes each identity an active member of the
// conversation, leaving existing links untouched. It is one statement, so a call
// that is interrupted adds nobody rather than some of them.
func (s *Store) AddConversationMembers(conversationID string, identityIDs []string) error {
	list, err := json.Marshal(identityIDs)
	if err != nil {
		return fmt.Errorf("add members to conversation %q: %w", conversationID, err)
	}
	if _, err := s.db.ExecContext(context.Background(), `
		INSERT INTO conversation_participants (account_id, conversation_id, identity_id)
		SELECT c.account_id, c.conversation_id, member.value
		FROM conversations c, json_each(?) member
		WHERE c.conversation_id = ?
		ON CONFLICT (conversation_id, identity_id) DO NOTHING
	`, string(list), conversationID); err != nil {
		return fmt.Errorf("add members to conversation %q: %w", conversationID, mapConstraintError(err))
	}
	return nil
}

// EnsureConversationParticipantReconciling atomically ensures participant is
// active on the conversation and removes any superseded duplicate participant
// links named in replaceIdentityIDs in the same transaction. It preserves any
// non-empty display_name from a replaced row when participant.DisplayName is
// empty, and leaves identities rows untouched so message sender foreign keys
// remain valid.
func (s *Store) EnsureConversationParticipantReconciling(
	participant ConversationParticipant,
	replaceIdentityIDs []string,
) (bool, error) {
	if len(replaceIdentityIDs) == 0 {
		return s.EnsureConversationParticipant(participant)
	}
	ctx := context.Background()
	conversationID := participant.ConversationID
	if conversationID == "" {
		return false, invalidParticipantError(nil, "participant names no conversation")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("reconcile participant for conversation %q: begin: %w", conversationID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var conversationAccountID string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT account_id FROM conversations WHERE conversation_id = ?`,
		conversationID,
	).Scan(&conversationAccountID); errors.Is(err, sql.ErrNoRows) {
		return false, notFound("conversation", conversationID)
	} else if err != nil {
		return false, fmt.Errorf(
			"reconcile participant for conversation %q: read account: %w", conversationID, err,
		)
	}

	accountID := participant.AccountID
	if accountID == "" {
		accountID = conversationAccountID
	}
	if accountID != conversationAccountID {
		return false, invalidParticipantError(
			ErrCrossAccountParticipant,
			"participant account %q does not match conversation account %q",
			accountID,
			conversationAccountID,
		)
	}

	var targetCanonical, targetRaw string
	if err := tx.QueryRowContext(ctx, `
		SELECT canonical_value, raw_value
		FROM identities
		WHERE account_id = ? AND identity_id = ?
	`, accountID, participant.IdentityID).Scan(&targetCanonical, &targetRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf(
			"reconcile participant for conversation %q identity %q: read identity: %w",
			conversationID,
			participant.IdentityID,
			err,
		)
	}

	isAddressPlaceholder := func(name string) bool {
		return name == "" || name == targetCanonical || name == targetRaw
	}

	displayName := participant.DisplayName
	if isAddressPlaceholder(displayName) {
		for _, oldID := range replaceIdentityIDs {
			if oldID == "" || oldID == participant.IdentityID {
				continue
			}
			var existingName, oldCanonical, oldRaw string
			err := tx.QueryRowContext(ctx, `
				SELECT p.display_name, COALESCE(i.canonical_value, ''), COALESCE(i.raw_value, '')
				FROM conversation_participants p
				LEFT JOIN identities i
				  ON i.account_id = p.account_id AND i.identity_id = p.identity_id
				WHERE p.account_id = ? AND p.conversation_id = ? AND p.identity_id = ?
			`, accountID, conversationID, oldID).Scan(&existingName, &oldCanonical, &oldRaw)
			if err == nil && existingName != "" && existingName != oldCanonical && existingName != oldRaw && existingName != targetCanonical {
				displayName = existingName
				break
			}
		}
	}

	result, err := tx.ExecContext(ctx, `
		INSERT INTO conversation_participants (
			account_id,
			conversation_id,
			identity_id,
			role,
			display_name,
			is_active,
			joined_at_ms,
			left_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (conversation_id, identity_id) DO UPDATE SET
			is_active = 1,
			left_at_ms = NULL,
			display_name = CASE
				WHEN excluded.display_name <> ''
				  AND (conversation_participants.display_name = ''
				    OR conversation_participants.display_name = ?
				    OR conversation_participants.display_name = ?)
				THEN excluded.display_name
				ELSE conversation_participants.display_name
			END
	`,
		accountID,
		conversationID,
		participant.IdentityID,
		participant.Role,
		displayName,
		participant.IsActive,
		participant.JoinedAtMS,
		participant.LeftAtMS,
		targetCanonical,
		targetRaw,
	)
	if err != nil {
		if isSQLiteConstraint(err) {
			return false, invalidParticipantConstraintError(
				nil,
				err,
				"reconcile participant identity %q",
				participant.IdentityID,
			)
		}
		return false, fmt.Errorf(
			"reconcile participant for conversation %q identity %q: %w",
			conversationID,
			participant.IdentityID,
			err,
		)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf(
			"reconcile participant for conversation %q identity %q: rows affected: %w",
			conversationID,
			participant.IdentityID,
			err,
		)
	}

	for _, oldID := range replaceIdentityIDs {
		if oldID == "" || oldID == participant.IdentityID {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM conversation_participants
			WHERE account_id = ? AND conversation_id = ? AND identity_id = ?
		`, accountID, conversationID, oldID); err != nil {
			return false, fmt.Errorf(
				"reconcile participant for conversation %q remove duplicate %q: %w",
				conversationID,
				oldID,
				err,
			)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("reconcile participant for conversation %q: commit: %w", conversationID, err)
	}
	return inserted > 0, nil
}

// ListDirectConversationsWithoutParticipants returns direct conversations
// that carry no participant rows at all — the shape minted by message-frame
// projection before peers were ensured (issue #155).
func (s *Store) ListDirectConversationsWithoutParticipants() ([]Conversation, error) {
	rows, err := s.db.QueryContext(
		context.Background(),
		"SELECT "+conversationColumns+`
		 FROM conversations
		 WHERE kind = 'direct'
		   AND NOT EXISTS (
		       SELECT 1 FROM conversation_participants p
		       WHERE p.conversation_id = conversations.conversation_id
		   )
		 ORDER BY conversation_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("list direct conversations without participants: %w", err)
	}
	conversations, err := collectRows(rows, scanConversation)
	if err != nil {
		return nil, fmt.Errorf("list direct conversations without participants: %w", err)
	}
	return conversations, nil
}

// CountDistinctInboundSenders returns how many distinct sender identities have
// sent an inbound message in a conversation. Two or more is positive evidence
// that the thread is not a 1:1 — the one signal available for platforms whose
// remote conversation ID is opaque about shape (Google Messages).
func (s *Store) CountDistinctInboundSenders(conversationID string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(
		context.Background(),
		`SELECT COUNT(DISTINCT sender_identity_id)
		 FROM messages
		 WHERE conversation_id = ?
		   AND direction = 'incoming'
		   AND sender_identity_id IS NOT NULL`,
		conversationID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf(
			"count distinct inbound senders for conversation %q: %w", conversationID, err,
		)
	}
	return count, nil
}

// LatestInboundSenderIdentityID returns the sender identity of the most
// recent inbound message in a conversation, or ok=false when the
// conversation has no attributed inbound messages.
func (s *Store) LatestInboundSenderIdentityID(
	conversationID string,
) (string, bool, error) {
	var identityID string
	err := s.db.QueryRowContext(
		context.Background(),
		`SELECT sender_identity_id
		 FROM messages
		 WHERE conversation_id = ?
		   AND direction = 'incoming'
		   AND sender_identity_id IS NOT NULL
		 ORDER BY occurred_at_ms DESC, message_id
		 LIMIT 1`,
		conversationID,
	).Scan(&identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf(
			"latest inbound sender for conversation %q: %w", conversationID, err,
		)
	}
	return identityID, identityID != "", nil
}
