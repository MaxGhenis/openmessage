package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

// ApplySignalEditMutation atomically records editAtMS in signal_message_edits,
// updates the target message body/state only when editAtMS is at least as new
// as signal_last_edit_at_ms (preventing stale replays from overwriting newer
// edits), and marks inboxID processed in the same transaction.
func (r *MessageRepository) ApplySignalEditMutation(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteMessageID string,
	body string,
	inboxID string,
	editAtMS int64,
) (bool, error) {
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf(
			"apply signal edit mutation to message (%q, %q, %q): begin transaction: %w",
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	defer tx.Rollback()

	var (
		inboxAccountID     string
		inboxProcessedAtMS sql.NullInt64
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT account_id, processed_at_ms
		FROM inbox
		WHERE inbox_id = ?
	`, inboxID).Scan(&inboxAccountID, &inboxProcessedAtMS); errors.Is(err, sql.ErrNoRows) {
		return false, invalidMessageError(
			ErrOrphanMessage,
			"signal edit source inbox %q does not exist",
			inboxID,
		)
	} else if err != nil {
		return false, fmt.Errorf(
			"apply signal edit mutation to message (%q, %q, %q): load inbox %q: %w",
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
			"signal edit source inbox %q account %q does not match message account %q",
			inboxID,
			inboxAccountID,
			accountID,
		)
	}

	nowMS, err := r.nowMS("apply signal edit mutation")
	if err != nil {
		return false, err
	}

	var (
		messageID    string
		direction    string
		state        string
		occurredAtMS int64
		lastEditAtMS sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `
		SELECT message_id, direction, state, occurred_at_ms, signal_last_edit_at_ms
		FROM messages
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND remote_message_id = ?
	`, accountID, conversationID, remoteMessageID).Scan(&messageID, &direction, &state, &occurredAtMS, &lastEditAtMS)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf(
			"apply signal edit mutation to message (%q, %q, %q): load target: %w",
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}

	updated := false
	if err == nil && state != string(MessageStateDeleted) {
		if editAtMS > 0 {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO signal_message_edits (
					account_id,
					conversation_id,
					message_id,
					edit_at_ms
				) VALUES (?, ?, ?, ?)
			`, accountID, conversationID, messageID, editAtMS); err != nil {
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): record edit timestamp: %w",
					accountID,
					conversationID,
					remoteMessageID,
					err,
				)
			}
		}

		// Protect pre-0015 edited rows whose signal_last_edit_at_ms is still
		// NULL by backfilling provable edit history from durable inbox frames;
		// if ordering remains unknown, never overwrite the existing edited body.
		effectiveWatermark := int64(0)
		hasWatermark := lastEditAtMS.Valid && lastEditAtMS.Int64 > 0
		if hasWatermark {
			effectiveWatermark = lastEditAtMS.Int64
		} else if state == string(MessageStateEdited) {
			provenMax, bfErr := backfillPre0015SignalEditHistory(ctx, tx, accountID, conversationID, messageID, direction, occurredAtMS)
			if bfErr != nil {
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): backfill pre-0015 edits: %w",
					accountID,
					conversationID,
					remoteMessageID,
					bfErr,
				)
			}
			if provenMax > 0 {
				effectiveWatermark = provenMax
				hasWatermark = true
				if _, wErr := tx.ExecContext(ctx, `
					UPDATE messages
					SET signal_last_edit_at_ms = ?
					WHERE message_id = ? AND signal_last_edit_at_ms IS NULL
				`, provenMax, messageID); wErr != nil {
					return false, fmt.Errorf(
						"apply signal edit mutation to message (%q, %q, %q): persist backfilled watermark: %w",
						accountID,
						conversationID,
						remoteMessageID,
						wErr,
					)
				}
			}
		}

		allowBodyUpdate := false
		switch {
		case hasWatermark:
			// Monotonic guard: once a positive watermark exists, reject both
			// older edits and undated/unorderable edits (editAtMS <= 0).
			allowBodyUpdate = editAtMS > 0 && editAtMS >= effectiveWatermark
		case state == string(MessageStateEdited):
			// Ordering of this pre-0015 edited row could not be proven from
			// inbox history; protect its body from replays or unorderable edits.
			allowBodyUpdate = false
		default:
			// First edit on an active (unedited) message.
			allowBodyUpdate = !inboxProcessedAtMS.Valid || editAtMS > 0
		}

		if allowBodyUpdate {
			var nextLastEdit any
			if editAtMS > 0 {
				nextLastEdit = editAtMS
			} else if hasWatermark {
				nextLastEdit = effectiveWatermark
			}
			result, uErr := tx.ExecContext(ctx, `
				UPDATE messages
				SET body = ?,
					state = 'edited',
					signal_last_edit_at_ms = ?,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE message_id = ?
				  AND state != 'deleted'
			`, body, nextLastEdit, nowMS, messageID)
			if uErr != nil {
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): update target: %w",
					accountID,
					conversationID,
					remoteMessageID,
					uErr,
				)
			}
			affected, rErr := result.RowsAffected()
			if rErr != nil {
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): rows affected: %w",
					accountID,
					conversationID,
					remoteMessageID,
					rErr,
				)
			}
			updated = affected == 1
		}
	}

	if err := markInboxProcessed(ctx, tx, inboxID, accountID, nowMS); err != nil {
		return false, fmt.Errorf(
			"apply signal edit mutation to message (%q, %q, %q): %w",
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf(
			"apply signal edit mutation to message (%q, %q, %q): commit: %w",
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}
	return updated, nil
}

// ErrMessageDeleted reports that a message cannot be edited because it has already been deleted.
var ErrMessageDeleted = errors.New("message was deleted")

// ErrEditConflict reports that a message body changed concurrently before the
// outbound edit could be committed locally.
var ErrEditConflict = errors.New("message changed before edit completed")

func backfillPre0015SignalEditHistory(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	conversationID string,
	messageID string,
	direction string,
	occurredAtMS int64,
) (int64, error) {
	if occurredAtMS <= 0 {
		return 0, nil
	}
	var (
		remoteConvID string
		senderVal    sql.NullString
		authorACI    sql.NullString
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(c.remote_conversation_id, ''),
			i.canonical_value,
			m.signal_author_aci
		FROM messages AS m
		JOIN conversations AS c
			ON c.conversation_id = m.conversation_id
			AND c.account_id = m.account_id
		LEFT JOIN identities AS i
			ON i.identity_id = m.sender_identity_id
			AND i.account_id = m.account_id
		WHERE m.message_id = ?
	`, messageID).Scan(&remoteConvID, &senderVal, &authorACI); err != nil {
		return 0, err
	}
	remoteConvID = strings.TrimSpace(remoteConvID)
	wantGroupID, isGroup := strings.CutPrefix(remoteConvID, "signal-group:")

	rows, err := tx.QueryContext(ctx, `
		SELECT payload
		FROM inbox
		WHERE account_id = ?
		  AND codec = 'signal_jsonrpc'
		  AND processed_at_ms IS NOT NULL
		ORDER BY received_at_ms ASC, inbox_id ASC
	`, accountID)
	if err != nil {
		return 0, err
	}
	type editEdge struct {
		targetTS int64
		editTS   int64
	}
	var edges []editEdge
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			rows.Close()
			return 0, err
		}
		var frame struct {
			Line                   json.RawMessage `json:"line"`
			ResolvedSource         string          `json:"resolved_source"`
			ResolvedDestination    string          `json:"resolved_destination"`
			ResolvedConversationID string          `json:"resolved_conversation_id"`
		}
		if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
			continue
		}
		type editData struct {
			Timestamp int64 `json:"timestamp"`
			GroupInfo *struct {
				GroupID string `json:"groupId"`
			} `json:"groupInfo"`
		}
		type editBlock struct {
			TargetSentTimestamp int64     `json:"targetSentTimestamp"`
			DataMessage         *editData `json:"dataMessage"`
		}
		type envProbe struct {
			SourceNumber    string     `json:"sourceNumber"`
			SourceServiceID string     `json:"sourceServiceId"`
			SourceUUID      string     `json:"sourceUuid"`
			Timestamp       int64      `json:"timestamp"`
			EditMessage     *editBlock `json:"editMessage"`
			SyncMessage     *struct {
				SentMessage *struct {
					Destination       string     `json:"destination"`
					DestinationNumber string     `json:"destinationNumber"`
					DestinationUUID   string     `json:"destinationUuid"`
					EditMessage       *editBlock `json:"editMessage"`
				} `json:"sentMessage"`
			} `json:"syncMessage"`
		}
		var probe struct {
			Envelope envProbe `json:"envelope"`
			Result   *struct {
				Envelope envProbe `json:"envelope"`
			} `json:"result"`
		}
		if err := json.Unmarshal(frame.Line, &probe); err != nil {
			continue
		}
		env := probe.Envelope
		if env.EditMessage == nil && env.SyncMessage == nil && probe.Result != nil {
			env = probe.Result.Envelope
		}
		var eb *editBlock
		isOutgoingEdit := false
		if env.EditMessage != nil && env.EditMessage.DataMessage != nil {
			eb = env.EditMessage
		} else if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil &&
			env.SyncMessage.SentMessage.EditMessage != nil && env.SyncMessage.SentMessage.EditMessage.DataMessage != nil {
			eb = env.SyncMessage.SentMessage.EditMessage
			isOutgoingEdit = true
		}
		if eb == nil || eb.TargetSentTimestamp <= 0 {
			continue
		}
		if (direction == string(MessageDirectionOutgoing)) != isOutgoingEdit {
			continue
		}
		editTS := eb.DataMessage.Timestamp
		if editTS <= 0 {
			editTS = env.Timestamp
		}
		if editTS <= 0 {
			continue
		}
		grp := ""
		if eb.DataMessage.GroupInfo != nil {
			grp = strings.TrimSpace(eb.DataMessage.GroupInfo.GroupID)
		}
		if isGroup {
			if grp != strings.TrimSpace(wantGroupID) {
				continue
			}
		} else {
			if grp != "" {
				continue
			}
			if rc := strings.TrimSpace(frame.ResolvedConversationID); rc != "" && rc != remoteConvID {
				continue
			}
		}
		if !isOutgoingEdit {
			candSource := strings.TrimSpace(frame.ResolvedSource)
			if candSource == "" {
				candSource = strings.TrimSpace(env.SourceNumber)
			}
			candACI := strings.TrimSpace(env.SourceServiceID)
			if candACI == "" {
				candACI = strings.TrimSpace(env.SourceUUID)
			}
			matchedAuthor := false
			if authorACI.Valid && authorACI.String != "" && candACI != "" && strings.EqualFold(authorACI.String, candACI) {
				matchedAuthor = true
			}
			if !matchedAuthor && senderVal.Valid && senderVal.String != "" {
				if (candSource != "" && strings.EqualFold(senderVal.String, candSource)) ||
					(candACI != "" && strings.EqualFold(senderVal.String, candACI)) {
					matchedAuthor = true
				}
			}
			if !matchedAuthor {
				continue
			}
		}
		edges = append(edges, editEdge{targetTS: eb.TargetSentTimestamp, editTS: editTS})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	reachable := map[int64]bool{occurredAtMS: true}
	var maxEditTS int64
	for progress := true; progress; {
		progress = false
		for _, e := range edges {
			if reachable[e.targetTS] && !reachable[e.editTS] {
				reachable[e.editTS] = true
				progress = true
				if e.editTS > maxEditTS {
					maxEditTS = e.editTS
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO signal_message_edits (
						account_id, conversation_id, message_id, edit_at_ms
					) VALUES (?, ?, ?, ?)
				`, accountID, conversationID, messageID, e.editTS); err != nil {
					return 0, err
				}
			}
		}
	}
	return maxEditTS, nil
}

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
	return r.ApplyOutboundEditWithTimestamp(ctx, accountID, conversationID, messageID, expectedBody, body, 0)
}

// ApplyOutboundEditWithTimestamp extends ApplyOutboundEdit by atomically
// recording editAtMS in signal_message_edits and advancing
// signal_last_edit_at_ms when editAtMS > 0.
func (r *MessageRepository) ApplyOutboundEditWithTimestamp(
	ctx context.Context,
	accountID string,
	conversationID string,
	messageID string,
	expectedBody string,
	body string,
	editAtMS int64,
) error {
	tx, err := r.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("apply outbound edit to message %q: begin transaction: %w", messageID, err)
	}
	defer tx.Rollback()

	nowMS, err := r.nowMS("apply outbound edit")
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET body = ?,
			state = 'edited',
			signal_last_edit_at_ms = CASE
				WHEN ? > 0 AND (signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms) THEN ?
				ELSE signal_last_edit_at_ms
			END,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE message_id = ?
		  AND account_id = ?
		  AND conversation_id = ?
		  AND state != 'deleted'
		  AND body = ?
	`, body, editAtMS, editAtMS, editAtMS, nowMS, messageID, accountID, conversationID, expectedBody)
	if err != nil {
		return fmt.Errorf("apply outbound edit to message %q: %w", messageID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("apply outbound edit to message %q: read rows affected: %w", messageID, err)
	}
	if affected == 0 {
		var state string
		scanErr := tx.QueryRowContext(ctx, `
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
	if editAtMS > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO signal_message_edits (
				account_id,
				conversation_id,
				message_id,
				edit_at_ms
			) VALUES (?, ?, ?, ?)
		`, accountID, conversationID, messageID, editAtMS); err != nil {
			return fmt.Errorf("apply outbound edit to message %q: record edit timestamp: %w", messageID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("apply outbound edit to message %q: commit: %w", messageID, err)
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
