package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// mergeDuplicateMessage merges duplicateID into survivorID, two rows holding
// the same message, so that deleting the duplicate afterwards neither trips a
// NO ACTION foreign key nor cascades away state recorded on it. The caller
// deletes the duplicate. It covers every table with a foreign key to
// messages; outbox.local_message_id has none, and callers keep a row an
// unfinished send names out of the duplicate's place. Both rows must exist in
// one account; the survivor may be in another conversation (a repair keeps the
// copy in the thread the message belongs to). The rules:
//   - read_cursors are repointed when both rows are in one conversation. A
//     cursor's foreign key is (conversation_id, last_read_message_id), so it
//     can't follow its message into another conversation; the merge then
//     fails instead.
//   - outbox_reactions and outbox_read_receipts target the same logical
//     message, so they're repointed, and their outbox row takes the
//     survivor's conversation: the dispatcher refuses a target outside its
//     intent's conversation.
//   - reactions: when both rows have one for the same reactor, the newer one
//     stays and the other is deleted (the survivor's stays on an exact tie).
//     If either row has a reaction_snapshot_fences row, the message's
//     reactions come from full embedded snapshots. ReplaceEmbeddedReactions
//     orders those by source_seq_ms and stamps occurred_at_ms with the write
//     time, so newer means a larger (source_seq_ms, occurred_at_ms). Then,
//     as applying the newest snapshot would, a reactor still active below
//     the merged fence is tombstoned, because that snapshot didn't list it
//     (see tombstoneReactionsBelowFence for how that tombstone ranks).
//     Without a fence the rows are deltas, and newer means a larger
//     (occurred_at_ms, source_seq_ms). ApplyReaction orders deltas by
//     occurred_at_ms and lets a later write replace an equal-time row.
//     source_seq_ms is the frame's receive time in milliseconds, so the
//     larger one is the later write whenever frames were applied in the
//     order they arrived and arrived in different milliseconds. Otherwise (a
//     replay, or two frames in one millisecond) the rows don't record which
//     write one message would have kept: updated_at_ms doesn't either,
//     because rewriting a row with what it already holds leaves it
//     untouched. Moved rows take the survivor's conversation.
//   - reaction_snapshot_fences keeps the larger source_seq_ms.
//   - message_attachments: per ordinal, a downloaded survivor row stays.
//     Otherwise the duplicate's row replaces the survivor's, since a pending
//     row holds no bytes.
//
// Losing survivor rows are deleted here, and losing duplicate rows go with
// the duplicate. If both rows have the same fence, a reactor active in one
// stays active unless the other holds a tombstone for it written later at
// that fence.
func mergeDuplicateMessage(
	ctx context.Context,
	tx *sql.Tx,
	duplicateID, survivorID string,
	nowMS int64,
) error {
	if err := mergeDuplicateRows(ctx, tx, duplicateID, survivorID, nowMS); err != nil {
		return err
	}
	return tombstoneReactionsBelowFence(ctx, tx, survivorID, nowMS)
}

// mergeDuplicateRows is mergeDuplicateMessage without its last step, the
// tombstone of reactors still active below the merged fence. A caller that
// merges several duplicates into one survivor runs that step once, after the
// last of them (tombstoneReactionsBelowFence), so that every comparison is
// between rows the writers stored and a removed reactor keeps the row that
// removed it.
type mergeDuplicateOptions struct {
	excludedSelfRemotes         map[string]bool
	excludedSelfMessageIDs      map[string]bool
	excludedSelfACIs            map[string]bool
	excludedSelfTimestamps      map[int64]bool
	preserveExistingAttachments bool
}

func mergeDuplicateRows(
	ctx context.Context,
	tx *sql.Tx,
	duplicateID, survivorID string,
	nowMS int64,
) error {
	return mergeDuplicateRowsWithOptions(ctx, tx, duplicateID, survivorID, nowMS, mergeDuplicateOptions{})
}

func mergeDuplicateRowsWithOptions(
	ctx context.Context,
	tx *sql.Tx,
	duplicateID, survivorID string,
	nowMS int64,
	opts mergeDuplicateOptions,
) error {
	if duplicateID == survivorID {
		return fmt.Errorf("message %q is its own survivor", duplicateID)
	}
	duplicateAccountID, duplicateConversationID, err := messageLocation(ctx, tx, duplicateID)
	if err != nil {
		return fmt.Errorf("read duplicate %q: %w", duplicateID, err)
	}
	survivorAccountID, survivorConversationID, err := messageLocation(ctx, tx, survivorID)
	if err != nil {
		return fmt.Errorf("read survivor %q: %w", survivorID, err)
	}
	if survivorAccountID != duplicateAccountID {
		return fmt.Errorf(
			"survivor %q is in account %q, duplicate %q in account %q",
			survivorID,
			survivorAccountID,
			duplicateID,
			duplicateAccountID,
		)
	}
	if survivorConversationID != duplicateConversationID {
		deviceID, found, err := readCursorDeviceOutside(ctx, tx, duplicateID, survivorConversationID)
		if err != nil {
			return err
		}
		if found {
			return fmt.Errorf(
				"the read cursor of device %q names message %q, and a cursor can't follow it into conversation %q",
				deviceID,
				duplicateID,
				survivorConversationID,
			)
		}
	}
	var (
		survivorDirection  MessageDirection
		survivorRemoteID   string
		survivorSender     sql.NullString
		survivorAuthorACI  sql.NullString
		survivorState      MessageState
		survivorEditAtMS   sql.NullInt64
		survivorBody       string
		survivorReplyTo    sql.NullString
		duplicateDirection MessageDirection
		duplicateRemoteID  string
		duplicateSender    sql.NullString
		duplicateAuthorACI sql.NullString
		duplicateState     MessageState
		duplicateEditAtMS  sql.NullInt64
		duplicateBody      string
		duplicateReplyTo   sql.NullString
	)
	if err := tx.QueryRowContext(ctx, `SELECT direction, remote_message_id, sender_identity_id, signal_author_aci, state, signal_last_edit_at_ms, body, reply_to_remote_id FROM messages WHERE message_id = ?`, survivorID).Scan(&survivorDirection, &survivorRemoteID, &survivorSender, &survivorAuthorACI, &survivorState, &survivorEditAtMS, &survivorBody, &survivorReplyTo); err != nil {
		return fmt.Errorf("read survivor sender ownership %q: %w", survivorID, err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT direction, remote_message_id, sender_identity_id, signal_author_aci, state, signal_last_edit_at_ms, body, reply_to_remote_id FROM messages WHERE message_id = ?`, duplicateID).Scan(&duplicateDirection, &duplicateRemoteID, &duplicateSender, &duplicateAuthorACI, &duplicateState, &duplicateEditAtMS, &duplicateBody, &duplicateReplyTo); err != nil {
		return fmt.Errorf("read duplicate sender ownership %q: %w", duplicateID, err)
	}
	allowConflictingAttachmentReplace := !opts.preserveExistingAttachments
	duplicateStrictlyOlderEdit := false
	if survivorState == MessageStateEdited {
		if duplicateState == MessageStateActive {
			allowConflictingAttachmentReplace = false
		} else if duplicateState == MessageStateEdited {
			if !survivorEditAtMS.Valid || !duplicateEditAtMS.Valid || duplicateEditAtMS.Int64 <= survivorEditAtMS.Int64 {
				allowConflictingAttachmentReplace = false
				if survivorEditAtMS.Valid && duplicateEditAtMS.Valid && duplicateEditAtMS.Int64 < survivorEditAtMS.Int64 {
					duplicateStrictlyOlderEdit = true
				}
			}
		}
	}
	allowMoveUnoccupiedAttachments := allowConflictingAttachmentReplace
	if !allowConflictingAttachmentReplace && !duplicateStrictlyOlderEdit && survivorBody == duplicateBody {
		// Align with the projection guard: at equal/unorderable watermarks (or
		// multi-representation confirmation), admit duplicate attachments only
		// when the survivor currently holds no attachments, preventing mixed
		// attachment sets across versions.
		var survivorAttCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_attachments WHERE message_id = ?`, survivorID).Scan(&survivorAttCount); err != nil {
			return fmt.Errorf("check survivor attachment count %q: %w", survivorID, err)
		}
		allowMoveUnoccupiedAttachments = survivorAttCount == 0
	}
	transferReplyTo := ""
	if survivorConversationID == duplicateConversationID &&
		(!survivorReplyTo.Valid || strings.TrimSpace(survivorReplyTo.String) == "") &&
		duplicateReplyTo.Valid {
		candReply := strings.TrimSpace(duplicateReplyTo.String)
		if candReply != "" &&
			candReply != strings.TrimSpace(survivorRemoteID) &&
			candReply != strings.TrimSpace(duplicateRemoteID) &&
			!opts.excludedSelfRemotes[candReply] {
			validCand := true
			if strings.HasPrefix(candReply, "signal-pending-aci:") {
				pendingACI, pendingTS, ok := ParseSignalPendingACIReply(candReply)
				if !ok {
					validCand = false
				} else if opts.excludedSelfACIs[pendingACI] && opts.excludedSelfTimestamps[pendingTS] {
					validCand = false
				}
			}
			if validCand {
				var targetMsgID string
				qErr := tx.QueryRowContext(ctx, `
					SELECT message_id
					FROM messages
					WHERE account_id = ?
					  AND conversation_id = ?
					  AND remote_message_id = ?
				`, survivorAccountID, survivorConversationID, candReply).Scan(&targetMsgID)
				if qErr == nil && (targetMsgID == survivorID || targetMsgID == duplicateID || opts.excludedSelfMessageIDs[targetMsgID]) {
					validCand = false
				} else if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
					return fmt.Errorf("validate duplicate reply target %q: %w", candReply, qErr)
				}
			}
			if validCand {
				transferReplyTo = candReply
			}
		}
	}
	compatible, err := messageAuthorsCompatibleForMergeTx(
		ctx,
		tx,
		survivorAccountID,
		survivorDirection,
		survivorSender,
		survivorAuthorACI,
		duplicateDirection,
		duplicateSender,
		duplicateAuthorACI,
	)
	if err != nil {
		return fmt.Errorf("validate duplicate sender ownership %q -> %q: %w", duplicateID, survivorID, err)
	}
	if !compatible && survivorDirection == MessageDirectionOutgoing && duplicateDirection == MessageDirectionOutgoing {
		// Delayed confirmation after an account switch can merge a senderless
		// outgoing composite into a displaced historical sender (or vice versa)
		// when the composite hash affirmatively proves ownership through the
		// recorded sender's verified bidirectional aliases.
		var ownedByComposite bool
		if survivorSender.Valid && strings.TrimSpace(survivorSender.String) != "" && (!duplicateSender.Valid || strings.TrimSpace(duplicateSender.String) == "") {
			ownedByComposite, err = outgoingSenderOwnsCompositeTx(ctx, tx, survivorAccountID, survivorConversationID, survivorSender.String, duplicateRemoteID)
		} else if duplicateSender.Valid && strings.TrimSpace(duplicateSender.String) != "" && (!survivorSender.Valid || strings.TrimSpace(survivorSender.String) == "") {
			ownedByComposite, err = outgoingSenderOwnsCompositeTx(ctx, tx, survivorAccountID, survivorConversationID, duplicateSender.String, survivorRemoteID)
		}
		if err != nil {
			return fmt.Errorf("validate composite ownership %q -> %q: %w", duplicateID, survivorID, err)
		}
		if ownedByComposite {
			compatible = true
		}
	}
	if !compatible {
		return fmt.Errorf(
			"cannot merge duplicate message %q (direction=%q sender=%q) into survivor %q (direction=%q sender=%q)",
			duplicateID,
			duplicateDirection,
			duplicateSender.String,
			survivorID,
			survivorDirection,
			survivorSender.String,
		)
	}
	if err := retargetMessageIntents(ctx, tx, duplicateID, survivorConversationID, nowMS); err != nil {
		return err
	}

	var fence sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT MAX(source_seq_ms)
		FROM reaction_snapshot_fences
		WHERE message_id IN (?, ?)
	`, duplicateID, survivorID).Scan(&fence); err != nil {
		return fmt.Errorf("read reaction snapshot fences: %w", err)
	}
	duplicateReactionIsNewer := `(duplicate.occurred_at_ms, duplicate.source_seq_ms) >
		(reactions.occurred_at_ms, reactions.source_seq_ms)`
	if fence.Valid {
		duplicateReactionIsNewer = `(duplicate.source_seq_ms, duplicate.occurred_at_ms) >
			(reactions.source_seq_ms, reactions.occurred_at_ms)`
	}

	arguments := []any{
		sql.Named("survivor_conversation_id", survivorConversationID),
		sql.Named("duplicate_id", duplicateID),
		sql.Named("survivor_id", survivorID),
		sql.Named("now_ms", nowMS),
		sql.Named("transfer_reply_to", transferReplyTo),
	}
	steps := []struct {
		name  string
		query string
	}{
		{
			name: "repoint read cursors",
			query: `
				UPDATE read_cursors
				SET last_read_message_id = :survivor_id,
					updated_at_ms = MAX(updated_at_ms, :now_ms)
				WHERE conversation_id = :survivor_conversation_id
				  AND last_read_message_id = :duplicate_id
			`,
		},
		{
			name: "repoint reaction intents",
			query: `
				UPDATE outbox_reactions
				SET target_message_id = :survivor_id
				WHERE target_message_id = :duplicate_id
			`,
		},
		{
			name: "repoint read-receipt intents",
			query: `
				UPDATE outbox_read_receipts
				SET last_read_message_id = :survivor_id
				WHERE last_read_message_id = :duplicate_id
			`,
		},
		{
			name: "drop survivor reactions the duplicate supersedes",
			query: `
				DELETE FROM reactions
				WHERE message_id = :survivor_id
				  AND EXISTS (
					SELECT 1
					FROM reactions AS duplicate
					WHERE duplicate.message_id = :duplicate_id
					  AND duplicate.reactor_key = reactions.reactor_key
					  AND ` + duplicateReactionIsNewer + `
				  )
			`,
		},
		{
			name: "move reactions",
			query: `
				UPDATE reactions
				SET message_id = :survivor_id,
					conversation_id = :survivor_conversation_id,
					updated_at_ms = MAX(updated_at_ms, :now_ms)
				WHERE message_id = :duplicate_id
				  AND NOT EXISTS (
					SELECT 1
					FROM reactions AS survivor
					WHERE survivor.message_id = :survivor_id
					  AND survivor.reactor_key = reactions.reactor_key
				  )
			`,
		},
		{
			name: "merge signal edit timestamps",
			query: `
				INSERT OR IGNORE INTO signal_message_edits (account_id, conversation_id, message_id, edit_at_ms)
				SELECT account_id, :survivor_conversation_id, :survivor_id, edit_at_ms
				FROM signal_message_edits
				WHERE message_id = :duplicate_id
			`,
		},
		{
			name: "preserve edited duplicate content and signal provenance",
			query: `
				UPDATE messages
				SET body = COALESCE((
						SELECT d.body
						FROM messages AS d
						WHERE d.message_id = :duplicate_id
						  AND d.state = 'edited'
						  AND (
							messages.state = 'active'
							OR (
								messages.signal_last_edit_at_ms IS NOT NULL
								AND d.signal_last_edit_at_ms IS NOT NULL
								AND d.signal_last_edit_at_ms > messages.signal_last_edit_at_ms
							)
						  )
					), body),
					state = CASE
						WHEN messages.state = 'active' AND EXISTS (
							SELECT 1 FROM messages AS d WHERE d.message_id = :duplicate_id AND d.state = 'edited'
						) THEN 'edited'
						ELSE state
					END,
					sender_identity_id = COALESCE(sender_identity_id, (
						SELECT d.sender_identity_id FROM messages AS d WHERE d.message_id = :duplicate_id
					)),
					reply_to_remote_id = CASE
						WHEN (reply_to_remote_id IS NULL OR trim(reply_to_remote_id) = '')
							AND :transfer_reply_to != ''
							AND :transfer_reply_to != remote_message_id
						THEN :transfer_reply_to
						ELSE reply_to_remote_id
					END,
					signal_author_aci = COALESCE(signal_author_aci, (
						SELECT d.signal_author_aci FROM messages AS d WHERE d.message_id = :duplicate_id
					)),
					signal_last_edit_at_ms = CASE
						WHEN messages.state = 'edited' AND messages.signal_last_edit_at_ms IS NULL THEN NULL
						WHEN (SELECT d.signal_last_edit_at_ms FROM messages AS d WHERE d.message_id = :duplicate_id) IS NULL THEN signal_last_edit_at_ms
						WHEN signal_last_edit_at_ms IS NULL THEN (SELECT d.signal_last_edit_at_ms FROM messages AS d WHERE d.message_id = :duplicate_id)
						ELSE MAX(signal_last_edit_at_ms, (SELECT d.signal_last_edit_at_ms FROM messages AS d WHERE d.message_id = :duplicate_id))
					END,
					updated_at_ms = MAX(updated_at_ms, :now_ms)
				WHERE message_id = :survivor_id
				  AND state != 'deleted'
			`,
		},
		{
			name: "merge reaction snapshot fence",
			query: `
				INSERT INTO reaction_snapshot_fences (message_id, source_seq_ms, updated_at_ms)
				SELECT :survivor_id, source_seq_ms, :now_ms
				FROM reaction_snapshot_fences
				WHERE message_id = :duplicate_id
				ON CONFLICT(message_id) DO UPDATE SET
					source_seq_ms = excluded.source_seq_ms,
					updated_at_ms = MAX(reaction_snapshot_fences.updated_at_ms, excluded.updated_at_ms)
				WHERE excluded.source_seq_ms > reaction_snapshot_fences.source_seq_ms
			`,
		},
	}
	if allowConflictingAttachmentReplace {
		steps = append(steps, struct {
			name  string
			query string
		}{
			name: "drop pending survivor attachments the duplicate covers",
			query: `
				DELETE FROM message_attachments
				WHERE message_id = :survivor_id
				  AND blob_hash IS NULL
				  AND EXISTS (
					SELECT 1
					FROM message_attachments AS duplicate
					WHERE duplicate.message_id = :duplicate_id
					  AND duplicate.ordinal = message_attachments.ordinal
				  )
			`,
		})
	}
	if allowMoveUnoccupiedAttachments {
		steps = append(steps, struct {
			name  string
			query string
		}{
			name: "move attachments",
			query: `
				UPDATE message_attachments
				SET message_id = :survivor_id,
					updated_at_ms = MAX(updated_at_ms, :now_ms)
				WHERE message_id = :duplicate_id
				  AND NOT EXISTS (
					SELECT 1
					FROM message_attachments AS survivor
					WHERE survivor.message_id = :survivor_id
					  AND survivor.ordinal = message_attachments.ordinal
				  )
			`,
		})
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step.query, arguments...); err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
	}
	return nil
}

// inferredTombstoneOccurredAtMS is the occurred_at_ms of a tombstone the merge
// infers from a fence. No snapshot wrote that removal: the merge concludes it
// because the newest snapshot it has seen didn't list the reactor. Snapshot
// rows carry the time they were written, and this is the smallest value the
// schema allows, so the tombstone ranks below any row a snapshot wrote at the
// same fence (it would only tie one written in the first millisecond of
// 1970). If a copy merged later, in this plan or a later repair, holds a
// reaction a snapshot at that fence did list, that reaction wins. Stamped
// with the merge time instead, the tombstone would outrank it and an active
// reaction would be lost.
//
// Nothing else depends on the value. Reads select active reactions only.
// ApplyReaction does compare occurred_at_ms, so a later add would revive the
// reactor, but the ingest worker sends Google reactions through
// ReplaceEmbeddedReactions only, and fences originate only there: a merge
// copies a duplicate's fence to its survivor, it never invents one.
const inferredTombstoneOccurredAtMS = 1

// tombstoneReactionsBelowFence marks removed every reaction on messageID that
// is still active below the message's snapshot fence: the newest snapshot
// didn't list that reactor. It is a no-op for a message without a fence.
func tombstoneReactionsBelowFence(ctx context.Context, tx *sql.Tx, messageID string, nowMS int64) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE reactions
		SET state = 'removed',
			occurred_at_ms = :inferred_occurred_at_ms,
			source_seq_ms = fence.source_seq_ms,
			updated_at_ms = MAX(reactions.updated_at_ms, :now_ms)
		FROM reaction_snapshot_fences AS fence
		WHERE fence.message_id = :message_id
		  AND reactions.message_id = :message_id
		  AND reactions.state = 'active'
		  AND reactions.source_seq_ms < fence.source_seq_ms
	`,
		sql.Named("message_id", messageID),
		sql.Named("now_ms", nowMS),
		sql.Named("inferred_occurred_at_ms", inferredTombstoneOccurredAtMS),
	); err != nil {
		return fmt.Errorf("tombstone reactions the newest snapshot omitted on message %q: %w", messageID, err)
	}
	return nil
}

// retargetMessageIntents gives every reaction and read-receipt intent that
// targets messageID the conversation messageID is moving to. The dispatcher
// resolves an intent's target only inside the intent's own conversation, so
// an intent left behind would fail its pre-call check on every retry.
func retargetMessageIntents(
	ctx context.Context,
	tx *sql.Tx,
	messageID, conversationID string,
	nowMS int64,
) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE outbox
		SET conversation_id = :conversation_id,
			updated_at_ms = MAX(updated_at_ms, :now_ms)
		WHERE conversation_id <> :conversation_id
		  AND outbox_id IN (
			SELECT outbox_id FROM outbox_reactions WHERE target_message_id = :message_id
			UNION ALL
			SELECT outbox_id FROM outbox_read_receipts WHERE last_read_message_id = :message_id
		  )
	`,
		sql.Named("conversation_id", conversationID),
		sql.Named("message_id", messageID),
		sql.Named("now_ms", nowMS),
	); err != nil {
		return fmt.Errorf("retarget intents on message %q to conversation %q: %w", messageID, conversationID, err)
	}
	return nil
}

// messageLocation returns a message's account and conversation, wrapping
// ErrNotFound when the row doesn't exist.
func messageLocation(ctx context.Context, tx *sql.Tx, messageID string) (string, string, error) {
	var accountID, conversationID string
	err := tx.QueryRowContext(ctx, `
		SELECT account_id, conversation_id FROM messages WHERE message_id = ?
	`, messageID).Scan(&accountID, &conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", notFound("message", messageID)
	}
	if err != nil {
		return "", "", err
	}
	return accountID, conversationID, nil
}

// readCursorDeviceOutside reports a device whose read cursor names messageID
// in a conversation other than conversationID: a cursor that would break if
// the message left its conversation.
func readCursorDeviceOutside(ctx context.Context, tx *sql.Tx, messageID, conversationID string) (string, bool, error) {
	var deviceID string
	err := tx.QueryRowContext(
		ctx, readCursorDeviceOutsideQuery, messageID, conversationID, messageID,
	).Scan(&deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("check read cursors on message %q: %w", messageID, err)
	}
	return deviceID, true, nil
}

// readCursorDeviceOutsideQuery finds such a cursor without an index on
// last_read_message_id: the cursor's composite foreign key
// (conversation_id, last_read_message_id) -> messages(conversation_id,
// message_id) puts any cursor naming the message in the message's own
// conversation, so the lookup seeks read_cursors_conversation_idx there
// instead of scanning every cursor.
const readCursorDeviceOutsideQuery = `
	SELECT device_id FROM read_cursors
	WHERE conversation_id = (SELECT conversation_id FROM messages WHERE message_id = ?)
	  AND conversation_id <> ?
	  AND last_read_message_id = ?
	ORDER BY device_id
	LIMIT 1
`

// messageAuthorsCompatibleForMergeTx reports whether two message rows in the
// same account represent compatible ownership for duplicate/echo merging.
// Directions must match, populated signal_author_aci values must agree,
// conflicting non-self identities never merge, and a senderless outgoing row
// (active self) never merges with a non-self (displaced previous-account) row.
func messageAuthorsCompatibleForMergeTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	dirA MessageDirection,
	senderA sql.NullString,
	aciA sql.NullString,
	dirB MessageDirection,
	senderB sql.NullString,
	aciB sql.NullString,
) (bool, error) {
	var bridgeKey string
	if err := tx.QueryRowContext(ctx, `SELECT bridge_key FROM accounts WHERE account_id = ?`, accountID).Scan(&bridgeKey); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	idA := ""
	if senderA.Valid {
		idA = strings.TrimSpace(senderA.String)
	}
	idB := ""
	if senderB.Valid {
		idB = strings.TrimSpace(senderB.String)
	}
	if !isSignalBridgeKey(bridgeKey) {
		if idA != "" && idB != "" && idA != idB {
			return false, nil
		}
		return true, nil
	}
	if dirA != dirB {
		return false, nil
	}
	normACIA := strings.ToLower(strings.TrimSpace(aciA.String))
	normACIB := strings.ToLower(strings.TrimSpace(aciB.String))
	if aciA.Valid && aciB.Valid && normACIA != "" && normACIB != "" && normACIA != normACIB {
		return false, nil
	}
	if idA == "" && idB == "" {
		if dirA == MessageDirectionOutgoing {
			_, _, hasSelf, unique, err := resolveActiveSignalSelfClassStateTx(ctx, tx, accountID)
			if err != nil {
				return false, err
			}
			if hasSelf && !unique {
				return false, nil
			}
		}
		return true, nil
	}
	if idA != "" && idB != "" && idA == idB {
		return true, nil
	}
	lookupIdentity := func(identityID string) (canonical string, isSelf bool, ok bool, err error) {
		var isSelfInt int
		qErr := tx.QueryRowContext(ctx, `
			SELECT canonical_value, is_self
			FROM identities
			WHERE identity_id = ? AND account_id = ?
		`, identityID, accountID).Scan(&canonical, &isSelfInt)
		if errors.Is(qErr, sql.ErrNoRows) {
			return "", false, false, nil
		}
		if qErr != nil {
			return "", false, false, qErr
		}
		return strings.TrimSpace(canonical), isSelfInt != 0, true, nil
	}
	if idA != "" && idB != "" {
		canonA, _, okA, err := lookupIdentity(idA)
		if err != nil {
			return false, err
		}
		canonB, _, okB, err := lookupIdentity(idB)
		if err != nil {
			return false, err
		}
		if !okA || !okB {
			return false, nil
		}
		// Two distinct Signal sender identities are compatible on outgoing
		// messages ONLY when their canonical values match or share a verified
		// unambiguous 1:1 bidirectional cross-kind alias (treating unrelated
		// active self identities as distinct owners while preserving delayed
		// confirmation for displaced historical accounts).
		if dirA == MessageDirectionOutgoing {
			lowA := strings.ToLower(canonA)
			lowB := strings.ToLower(canonB)
			if lowA != "" && lowA == lowB {
				return true, nil
			}
			if lowA != "" && lowB != "" && strings.HasPrefix(lowA, "+") != strings.HasPrefix(lowB, "+") {
				edges, eErr := loadSignalCrossKindAliasEdgesTx(ctx, tx, accountID)
				if eErr != nil {
					return false, eErr
				}
				if peers := edges[lowA]; len(peers) == 1 && peers[lowB] && len(edges[lowB]) == 1 {
					return true, nil
				}
			}
		}
		return false, nil
	}
	nonEmptyID := idA
	if nonEmptyID == "" {
		nonEmptyID = idB
	}
	if dirA == MessageDirectionOutgoing {
		canon, isSelf, ok, err := lookupIdentity(nonEmptyID)
		if err != nil {
			return false, err
		}
		if !ok || !isSelf {
			return false, nil
		}
		selfPhone, selfACI, unique, err := resolveUniqueActiveSignalSelfClassTx(ctx, tx, accountID)
		if err != nil {
			return false, err
		}
		if !unique {
			return false, nil
		}
		low := strings.ToLower(canon)
		return low != "" && (low == selfPhone || low == selfACI), nil
	}
	return true, nil
}

func outgoingSenderOwnsCompositeTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	conversationID string,
	senderID string,
	remoteMessageID string,
) (bool, error) {
	if _, _, isComp := parseSignalCompositeRemoteID(remoteMessageID); !isComp {
		return false, nil
	}
	var remoteConvID string
	if err := tx.QueryRowContext(ctx, `
		SELECT remote_conversation_id
		FROM conversations
		WHERE conversation_id = ? AND account_id = ?
	`, conversationID, accountID).Scan(&remoteConvID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	seeds, err := resolveSignalDispatchSenderSeedsTx(ctx, tx, accountID, sql.NullString{String: senderID, Valid: true})
	if err != nil {
		return false, err
	}
	_, owned := signalCompositeOwnedByAnySeed(remoteConvID, remoteMessageID, seeds)
	return owned, nil
}
