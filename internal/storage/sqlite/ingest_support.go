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
// as signal_last_edit_at_ms (preventing stale replays and undated edits from
// overwriting newer or unknown-order edited text), and marks inboxID processed
// in the same transaction. When expectedDirection is non-empty, only targets
// with that direction are eligible.
func (r *MessageRepository) ApplySignalEditMutation(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteMessageID string,
	expectedDirection MessageDirection,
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

	var inboxAccountID string
	if err := tx.QueryRowContext(ctx, `
		SELECT account_id
		FROM inbox
		WHERE inbox_id = ?
	`, inboxID).Scan(&inboxAccountID); errors.Is(err, sql.ErrNoRows) {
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
		lastEditAtMS sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `
		SELECT message_id, direction, state, signal_last_edit_at_ms
		FROM messages
		WHERE account_id = ?
		  AND conversation_id = ?
		  AND remote_message_id = ?
	`, accountID, conversationID, remoteMessageID).Scan(&messageID, &direction, &state, &lastEditAtMS)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf(
			"apply signal edit mutation to message (%q, %q, %q): load target: %w",
			accountID,
			conversationID,
			remoteMessageID,
			err,
		)
	}

	directionMatches := expectedDirection == "" || direction == string(expectedDirection)
	updated := false
	if err == nil && state != string(MessageStateDeleted) && directionMatches {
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

		hasWatermark := lastEditAtMS.Valid && lastEditAtMS.Int64 > 0
		allowBodyUpdate := false
		switch {
		case hasWatermark:
			// Monotonic guard: once a positive watermark exists, reject both
			// older edits and undated/unorderable edits (editAtMS <= 0).
			allowBodyUpdate = editAtMS > 0 && editAtMS >= lastEditAtMS.Int64
		case state == string(MessageStateEdited):
			// Ordering of this pre-0015 edited row could not be proven during
			// upgrade backfill; protect its body from replays or unorderable edits.
			allowBodyUpdate = false
		default:
			// First edit on an active (unedited) message.
			allowBodyUpdate = true
		}

		if allowBodyUpdate {
			var nextLastEdit any
			if editAtMS > 0 {
				nextLastEdit = editAtMS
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

// backfillSignalProvenanceFromInbox runs once inside migration 0015's atomic
// transaction to recover provable Signal edit timestamps, watermarks, and
// incoming author ACIs from already-processed v14 signal.jsonrpc inbox frames
// without ORDER BY sorting or repeated per-message scans.
func backfillSignalProvenanceFromInbox(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT account_id, payload
		FROM inbox
		WHERE codec = 'signal.jsonrpc'
		  AND processed_at_ms IS NOT NULL
	`)
	if err != nil {
		return fmt.Errorf("query processed signal.jsonrpc inbox frames: %w", err)
	}
	type editEdge struct {
		accountID    string
		remoteConvID string
		direction    MessageDirection
		authorSource string
		authorACI    string
		editAccount  string
		targetTS     int64
		editTS       int64
	}
	type incomingACIHint struct {
		accountID    string
		remoteConvID string
		source       string
		aci          string
		occurredAtMS int64
	}
	var (
		edges    []editEdge
		aciHints []incomingACIHint
	)
	for rows.Next() {
		var (
			accountID string
			payload   []byte
		)
		if err := rows.Scan(&accountID, &payload); err != nil {
			rows.Close()
			return fmt.Errorf("scan signal.jsonrpc inbox frame: %w", err)
		}
		var frame struct {
			Account                string          `json:"account"`
			Line                   json.RawMessage `json:"line"`
			ResolvedSource         string          `json:"resolved_source"`
			ResolvedDestination    string          `json:"resolved_destination"`
			ResolvedConversationID string          `json:"resolved_conversation_id"`
		}
		if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
			continue
		}
		type groupBlock struct {
			GroupID string `json:"groupId"`
		}
		type dataBlock struct {
			Timestamp int64           `json:"timestamp"`
			Reaction  json.RawMessage `json:"reaction"`
			GroupInfo *groupBlock     `json:"groupInfo"`
		}
		type editBlock struct {
			TargetSentTimestamp int64      `json:"targetSentTimestamp"`
			DataMessage         *dataBlock `json:"dataMessage"`
		}
		type envProbe struct {
			SourceNumber    string     `json:"sourceNumber"`
			SourceServiceID string     `json:"sourceServiceId"`
			SourceUUID      string     `json:"sourceUuid"`
			Timestamp       int64      `json:"timestamp"`
			DataMessage     *dataBlock `json:"dataMessage"`
			EditMessage     *editBlock `json:"editMessage"`
			SyncMessage     *struct {
				SentMessage *struct {
					Timestamp         int64       `json:"timestamp"`
					Destination       string      `json:"destination"`
					DestinationNumber string      `json:"destinationNumber"`
					DestinationUUID   string      `json:"destinationUuid"`
					GroupInfo         *groupBlock `json:"groupInfo"`
					EditMessage       *editBlock  `json:"editMessage"`
				} `json:"sentMessage"`
			} `json:"syncMessage"`
		}
		var probe struct {
			Account  string   `json:"account"`
			Envelope envProbe `json:"envelope"`
			Result   *struct {
				Account  string   `json:"account"`
				Envelope envProbe `json:"envelope"`
			} `json:"result"`
		}
		if err := json.Unmarshal(frame.Line, &probe); err != nil {
			continue
		}
		env := probe.Envelope
		envAccount := strings.TrimSpace(probe.Account)
		if env.DataMessage == nil && env.EditMessage == nil && env.SyncMessage == nil && probe.Result != nil {
			env = probe.Result.Envelope
			if envAccount == "" {
				envAccount = strings.TrimSpace(probe.Result.Account)
			}
		}
		if envAccount == "" {
			envAccount = strings.TrimSpace(frame.Account)
		}
		candACI := strings.ToLower(strings.TrimSpace(env.SourceServiceID))
		if candACI == "" {
			candACI = strings.ToLower(strings.TrimSpace(env.SourceUUID))
		}
		if strings.HasPrefix(candACI, "+") {
			candACI = ""
		}
		candSource := strings.TrimSpace(frame.ResolvedSource)
		if candSource == "" {
			candSource = strings.TrimSpace(env.SourceNumber)
		}
		if candSource == "" {
			candSource = candACI
		}

		// Collect incoming data-message ACI hints.
		if env.DataMessage != nil && candACI != "" {
			trimmedReaction := strings.TrimSpace(string(env.DataMessage.Reaction))
			if trimmedReaction == "" || trimmedReaction == "null" {
				msgTS := env.DataMessage.Timestamp
				if msgTS <= 0 {
					msgTS = env.Timestamp
				}
				if msgTS > 0 {
					grp := ""
					if env.DataMessage.GroupInfo != nil {
						grp = strings.TrimSpace(env.DataMessage.GroupInfo.GroupID)
					}
					remoteConv := ""
					if grp != "" {
						remoteConv = "signal-group:" + grp
					} else if rc := strings.TrimSpace(frame.ResolvedConversationID); rc != "" {
						remoteConv = rc
					} else if candSource != "" {
						remoteConv = "signal:" + candSource
					}
					if remoteConv != "" {
						aciHints = append(aciHints, incomingACIHint{
							accountID:    accountID,
							remoteConvID: remoteConv,
							source:       candSource,
							aci:          candACI,
							occurredAtMS: msgTS,
						})
					}
				}
			}
		}

		// Collect incoming edit edges.
		if env.EditMessage != nil && env.EditMessage.DataMessage != nil && env.EditMessage.TargetSentTimestamp > 0 {
			editTS := env.EditMessage.DataMessage.Timestamp
			if editTS <= 0 {
				editTS = env.Timestamp
			}
			if editTS > 0 {
				grp := ""
				if env.EditMessage.DataMessage.GroupInfo != nil {
					grp = strings.TrimSpace(env.EditMessage.DataMessage.GroupInfo.GroupID)
				}
				remoteConv := ""
				if grp != "" {
					remoteConv = "signal-group:" + grp
				} else if rc := strings.TrimSpace(frame.ResolvedConversationID); rc != "" {
					remoteConv = rc
				} else if candSource != "" {
					remoteConv = "signal:" + candSource
				}
				if remoteConv != "" && (candSource != "" || candACI != "") {
					edges = append(edges, editEdge{
						accountID:    accountID,
						remoteConvID: remoteConv,
						direction:    MessageDirectionIncoming,
						authorSource: candSource,
						authorACI:    candACI,
						targetTS:     env.EditMessage.TargetSentTimestamp,
						editTS:       editTS,
					})
				}
			}
		}

		// Collect synced outgoing edit edges with strict destination matching.
		if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil &&
			env.SyncMessage.SentMessage.EditMessage != nil &&
			env.SyncMessage.SentMessage.EditMessage.DataMessage != nil &&
			env.SyncMessage.SentMessage.EditMessage.TargetSentTimestamp > 0 {
			sent := env.SyncMessage.SentMessage
			eb := sent.EditMessage
			editTS := eb.DataMessage.Timestamp
			if editTS <= 0 {
				editTS = sent.Timestamp
			}
			if editTS <= 0 {
				editTS = env.Timestamp
			}
			if editTS > 0 {
				grp := ""
				if eb.DataMessage.GroupInfo != nil {
					grp = strings.TrimSpace(eb.DataMessage.GroupInfo.GroupID)
				}
				if grp == "" && sent.GroupInfo != nil {
					grp = strings.TrimSpace(sent.GroupInfo.GroupID)
				}
				dest := strings.TrimSpace(frame.ResolvedDestination)
				if dest == "" {
					dest = strings.TrimSpace(sent.DestinationNumber)
				}
				if dest == "" {
					dest = strings.TrimSpace(sent.Destination)
				}
				if dest == "" {
					dest = strings.TrimSpace(sent.DestinationUUID)
				}
				remoteConv := ""
				if grp != "" {
					remoteConv = "signal-group:" + grp
				} else if rc := strings.TrimSpace(frame.ResolvedConversationID); rc != "" {
					remoteConv = rc
				} else if dest != "" {
					remoteConv = "signal:" + dest
				}
				if remoteConv != "" {
					edges = append(edges, editEdge{
						accountID:    accountID,
						remoteConvID: remoteConv,
						direction:    MessageDirectionOutgoing,
						editAccount:  envAccount,
						targetTS:     eb.TargetSentTimestamp,
						editTS:       editTS,
					})
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate signal.jsonrpc inbox frames: %w", err)
	}
	rows.Close()

	if len(aciHints) == 0 && len(edges) == 0 {
		return nil
	}

	// Load existing Signal messages once for in-memory matching.
	msgRows, err := tx.QueryContext(ctx, `
		SELECT
			m.message_id,
			m.account_id,
			m.conversation_id,
			c.remote_conversation_id,
			m.remote_message_id,
			m.direction,
			m.state,
			m.occurred_at_ms,
			m.signal_author_aci,
			COALESCE(i.canonical_value, ''),
			COALESCE(i.is_self, 0)
		FROM messages AS m
		JOIN conversations AS c
			ON c.conversation_id = m.conversation_id
			AND c.account_id = m.account_id
		JOIN accounts AS a
			ON a.account_id = m.account_id
		LEFT JOIN identities AS i
			ON i.identity_id = m.sender_identity_id
			AND i.account_id = m.account_id
		WHERE a.bridge_key = 'signal_cli'
		  AND m.remote_message_id NOT LIKE 'missing-edit:%'
		  AND trim(m.remote_message_id) NOT LIKE 'received:%'
	`)
	if err != nil {
		return fmt.Errorf("load signal messages for migration 0015 backfill: %w", err)
	}
	type msgRow struct {
		messageID    string
		accountID    string
		convID       string
		remoteConvID string
		remoteMsgID  string
		direction    MessageDirection
		state        MessageState
		occurredAtMS int64
		authorACI    string
		senderVal    string
		senderIsSelf bool
	}
	var msgs []msgRow
	for msgRows.Next() {
		var (
			mr      msgRow
			dir, st string
			aciNull sql.NullString
			selfInt int
		)
		if err := msgRows.Scan(
			&mr.messageID, &mr.accountID, &mr.convID, &mr.remoteConvID,
			&mr.remoteMsgID, &dir, &st, &mr.occurredAtMS, &aciNull,
			&mr.senderVal, &selfInt,
		); err != nil {
			msgRows.Close()
			return fmt.Errorf("scan signal message for migration 0015 backfill: %w", err)
		}
		mr.direction = MessageDirection(dir)
		mr.state = MessageState(st)
		if aciNull.Valid {
			mr.authorACI = strings.ToLower(strings.TrimSpace(aciNull.String))
		}
		mr.senderVal = strings.TrimSpace(mr.senderVal)
		mr.senderIsSelf = selfInt != 0
		msgs = append(msgs, mr)
	}
	if err := msgRows.Err(); err != nil {
		msgRows.Close()
		return fmt.Errorf("iterate signal messages for migration 0015 backfill: %w", err)
	}
	msgRows.Close()

	// 1. Backfill signal_author_aci for incoming messages where unique hint matches.
	for i := range msgs {
		m := &msgs[i]
		if m.direction != MessageDirectionIncoming || m.authorACI != "" {
			continue
		}
		matchedACI := ""
		ambiguous := false
		for _, h := range aciHints {
			if h.accountID != m.accountID || h.remoteConvID != m.remoteConvID || h.occurredAtMS != m.occurredAtMS {
				continue
			}
			if m.senderVal != "" && !strings.EqualFold(m.senderVal, h.source) && !strings.EqualFold(m.senderVal, h.aci) {
				continue
			}
			if matchedACI != "" && !strings.EqualFold(matchedACI, h.aci) {
				ambiguous = true
				break
			}
			matchedACI = h.aci
		}
		if !ambiguous && matchedACI != "" {
			m.authorACI = matchedACI
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET signal_author_aci = ?
				WHERE message_id = ? AND signal_author_aci IS NULL
			`, matchedACI, m.messageID); err != nil {
				return fmt.Errorf("backfill signal_author_aci for %q: %w", m.messageID, err)
			}
		}
	}

	// 2. Backfill signal_message_edits and signal_last_edit_at_ms per message.
	for i := range msgs {
		m := &msgs[i]
		if m.occurredAtMS <= 0 {
			continue
		}
		var relevant []editEdge
		for _, e := range edges {
			if e.accountID != m.accountID || e.remoteConvID != m.remoteConvID || e.direction != m.direction {
				continue
			}
			if m.direction == MessageDirectionOutgoing {
				if m.senderVal != "" {
					if e.editAccount != "" && !strings.EqualFold(m.senderVal, e.editAccount) {
						continue
					}
				} else if e.editAccount == "" {
					continue
				}
			} else {
				if m.authorACI != "" && e.authorACI != "" && !strings.EqualFold(m.authorACI, e.authorACI) {
					continue
				}
				matched := false
				if m.authorACI != "" && e.authorACI != "" && strings.EqualFold(m.authorACI, e.authorACI) {
					matched = true
				} else if m.senderVal != "" {
					if (e.authorACI != "" && strings.EqualFold(m.senderVal, e.authorACI)) ||
						(e.authorSource != "" && strings.EqualFold(m.senderVal, e.authorSource)) {
						matched = true
					}
				}
				if !matched {
					continue
				}
			}
			relevant = append(relevant, e)
		}
		if len(relevant) == 0 {
			continue
		}
		reachable := map[int64]bool{m.occurredAtMS: true}
		var maxEditTS int64
		for progress := true; progress; {
			progress = false
			for _, e := range relevant {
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
					`, m.accountID, m.convID, m.messageID, e.editTS); err != nil {
						return fmt.Errorf("backfill signal_message_edits for %q: %w", m.messageID, err)
					}
				}
			}
		}
		if maxEditTS > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET signal_last_edit_at_ms = CASE
					WHEN signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms THEN ?
					ELSE signal_last_edit_at_ms
				END
				WHERE message_id = ?
			`, maxEditTS, maxEditTS, m.messageID); err != nil {
				return fmt.Errorf("backfill signal_last_edit_at_ms for %q: %w", m.messageID, err)
			}
		}
	}
	return nil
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
				WHEN ? > 0 AND (signal_last_edit_at_ms IS NULL OR ? >= signal_last_edit_at_ms) THEN ?
				ELSE signal_last_edit_at_ms
			END,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE message_id = ?
		  AND account_id = ?
		  AND conversation_id = ?
		  AND state != 'deleted'
		  AND body = ?
		  AND (? <= 0 OR signal_last_edit_at_ms IS NULL OR ? >= signal_last_edit_at_ms)
	`, body, editAtMS, editAtMS, editAtMS, nowMS, messageID, accountID, conversationID, expectedBody, editAtMS, editAtMS)
	if err != nil {
		return fmt.Errorf("apply outbound edit to message %q: %w", messageID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("apply outbound edit to message %q: read rows affected: %w", messageID, err)
	}
	if affected == 0 {
		var (
			state        string
			storedBody   string
			lastEditAtMS sql.NullInt64
		)
		scanErr := tx.QueryRowContext(ctx, `
			SELECT state, body, signal_last_edit_at_ms
			FROM messages
			WHERE message_id = ?
			  AND account_id = ?
			  AND conversation_id = ?
		`, messageID, accountID, conversationID).Scan(&state, &storedBody, &lastEditAtMS)
		if scanErr == nil {
			if MessageState(state) == MessageStateDeleted {
				return fmt.Errorf("message %q in account %q conversation %q: %w", messageID, accountID, conversationID, ErrMessageDeleted)
			}
			if editAtMS > 0 && storedBody == expectedBody && lastEditAtMS.Valid && editAtMS < lastEditAtMS.Int64 {
				if _, eErr := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO signal_message_edits (
						account_id,
						conversation_id,
						message_id,
						edit_at_ms
					) VALUES (?, ?, ?, ?)
				`, accountID, conversationID, messageID, editAtMS); eErr != nil {
					return fmt.Errorf("apply outbound edit to message %q: record stale edit timestamp: %w", messageID, eErr)
				}
				if cErr := tx.Commit(); cErr != nil {
					return fmt.Errorf("apply outbound edit to message %q: commit stale edit timestamp: %w", messageID, cErr)
				}
				return nil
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
