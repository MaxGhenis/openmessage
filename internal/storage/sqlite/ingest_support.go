package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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
// in the same transaction. When expectedDirection, expectedMessageID, or
// expectedAuthorACI are non-empty, the selected row's direction, identity, and
// durable author ACI are revalidated inside the write transaction.
func (r *MessageRepository) ApplySignalEditMutation(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteMessageID string,
	expectedDirection MessageDirection,
	expectedMessageID string,
	expectedAuthorACI string,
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
		messageID       string
		direction       string
		state           string
		lastEditAtMS    sql.NullInt64
		storedAuthorACI sql.NullString
		senderCanonical sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT
			m.message_id,
			m.direction,
			m.state,
			m.signal_last_edit_at_ms,
			m.signal_author_aci,
			i.canonical_value
		FROM messages AS m
		LEFT JOIN identities AS i
			ON i.identity_id = m.sender_identity_id
			AND i.account_id = m.account_id
		WHERE m.account_id = ?
		  AND m.conversation_id = ?
		  AND m.remote_message_id = ?
	`, accountID, conversationID, remoteMessageID).Scan(
		&messageID, &direction, &state, &lastEditAtMS, &storedAuthorACI, &senderCanonical,
	)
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
	messageMatches := expectedMessageID == "" || messageID == expectedMessageID
	authorMatches := true
	if expectedACI := strings.ToLower(strings.TrimSpace(expectedAuthorACI)); expectedACI != "" && !strings.HasPrefix(expectedACI, "+") && direction == string(MessageDirectionIncoming) {
		if storedAuthorACI.Valid && strings.TrimSpace(storedAuthorACI.String) != "" {
			authorMatches = strings.EqualFold(storedAuthorACI.String, expectedACI)
		} else if senderCanonical.Valid && strings.TrimSpace(senderCanonical.String) != "" && !strings.HasPrefix(strings.TrimSpace(senderCanonical.String), "+") {
			authorMatches = strings.EqualFold(strings.TrimSpace(senderCanonical.String), expectedACI)
		}
	}
	updated := false
	if err == nil && state != string(MessageStateDeleted) && directionMatches && messageMatches && authorMatches {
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
// transaction to recover provable Signal edit timestamps, watermarks, edited
// content, and incoming author ACIs from already-processed v14 signal.jsonrpc
// inbox frames in O(N) time using in-memory hash indexes and BFS reachability.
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
		authorSource string
		authorACI    string
		editAccount  string
		targetTS     int64
		editTS       int64
		body         string
	}
	type hintKey struct {
		accountID    string
		remoteConvID string
		occurredAtMS int64
	}
	type incomingACIHint struct {
		source string
		aci    string
	}
	type edgeBucketKey struct {
		accountID    string
		remoteConvID string
		direction    MessageDirection
	}
	aciHintsByKey := make(map[hintKey][]incomingACIHint)
	edgesByBucket := make(map[edgeBucketKey]map[int64][]editEdge)
	addEdge := func(k edgeBucketKey, e editEdge) {
		byTarget := edgesByBucket[k]
		if byTarget == nil {
			byTarget = make(map[int64][]editEdge)
			edgesByBucket[k] = byTarget
		}
		byTarget[e.targetTS] = append(byTarget[e.targetTS], e)
	}
	firstNonEmptyStr := func(vals ...string) string {
		for _, v := range vals {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
		return ""
	}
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
			Message   string          `json:"message"`
			Reaction  json.RawMessage `json:"reaction"`
			GroupInfo *groupBlock     `json:"groupInfo"`
		}
		type editBlock struct {
			TargetSentTimestamp int64      `json:"targetSentTimestamp"`
			DataMessage         *dataBlock `json:"dataMessage"`
		}
		type envProbe struct {
			Source          string     `json:"source"`
			SourceNumber    string     `json:"sourceNumber"`
			SourceServiceID string     `json:"sourceServiceId"`
			SourceUUID      string     `json:"sourceUuid"`
			Timestamp       int64      `json:"timestamp"`
			DataMessage     *dataBlock `json:"dataMessage"`
			EditMessage     *editBlock `json:"editMessage"`
			SyncMessage     *struct {
				SentMessage *struct {
					Timestamp            int64       `json:"timestamp"`
					Destination          string      `json:"destination"`
					DestinationNumber    string      `json:"destinationNumber"`
					DestinationE164      string      `json:"destinationE164"`
					DestinationUUID      string      `json:"destinationUuid"`
					DestinationServiceID string      `json:"destinationServiceId"`
					GroupInfo            *groupBlock `json:"groupInfo"`
					EditMessage          *editBlock  `json:"editMessage"`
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
		// Match production signalEnvelopeSource precedence:
		// SourceNumber -> SourceServiceID -> SourceUUID -> Source.
		rawSource := firstNonEmptyStr(env.SourceNumber, env.SourceServiceID, env.SourceUUID, env.Source)
		candSource := firstNonEmptyStr(frame.ResolvedSource, rawSource)
		candACI := strings.ToLower(firstNonEmptyStr(env.SourceServiceID, env.SourceUUID))
		if candACI == "" {
			if rawSrc := strings.ToLower(strings.TrimSpace(env.Source)); rawSrc != "" && !strings.HasPrefix(rawSrc, "+") {
				candACI = rawSrc
			}
		}
		if strings.HasPrefix(candACI, "+") {
			candACI = ""
		}

		// Collect incoming data-message ACI hints indexed by (account, conv, ts).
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
						hk := hintKey{accountID: accountID, remoteConvID: remoteConv, occurredAtMS: msgTS}
						aciHintsByKey[hk] = append(aciHintsByKey[hk], incomingACIHint{source: candSource, aci: candACI})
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
					addEdge(edgeBucketKey{
						accountID:    accountID,
						remoteConvID: remoteConv,
						direction:    MessageDirectionIncoming,
					}, editEdge{
						authorSource: candSource,
						authorACI:    candACI,
						targetTS:     env.EditMessage.TargetSentTimestamp,
						editTS:       editTS,
						body:         env.EditMessage.DataMessage.Message,
					})
				}
			}
		}

		// Collect synced outgoing edit edges matching production signalSentTarget
		// precedence: DestinationNumber -> DestinationE164 -> DestinationUUID ->
		// DestinationServiceID -> Destination.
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
				dest := firstNonEmptyStr(
					frame.ResolvedDestination,
					sent.DestinationNumber,
					sent.DestinationE164,
					sent.DestinationUUID,
					sent.DestinationServiceID,
					sent.Destination,
				)
				remoteConv := ""
				if grp != "" {
					remoteConv = "signal-group:" + grp
				} else if rc := strings.TrimSpace(frame.ResolvedConversationID); rc != "" {
					remoteConv = rc
				} else if dest != "" {
					remoteConv = "signal:" + dest
				}
				if remoteConv != "" {
					addEdge(edgeBucketKey{
						accountID:    accountID,
						remoteConvID: remoteConv,
						direction:    MessageDirectionOutgoing,
					}, editEdge{
						editAccount: envAccount,
						targetTS:    eb.TargetSentTimestamp,
						editTS:      editTS,
						body:        eb.DataMessage.Message,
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

	if len(aciHintsByKey) == 0 && len(edgesByBucket) == 0 {
		return nil
	}

	// Load active self identities per Signal account so senderless outgoing
	// rows only accept edit history proven to belong to the active self account.
	selfByAccount := make(map[string]map[string]bool)
	selfRows, err := tx.QueryContext(ctx, `
		SELECT i.account_id, i.canonical_value
		FROM identities AS i
		JOIN accounts AS a ON a.account_id = i.account_id
		WHERE a.bridge_key = 'signal_cli' AND i.is_self = 1
	`)
	if err != nil {
		return fmt.Errorf("load signal self identities for migration 0015 backfill: %w", err)
	}
	for selfRows.Next() {
		var acctID, val string
		if err := selfRows.Scan(&acctID, &val); err != nil {
			selfRows.Close()
			return fmt.Errorf("scan signal self identity for migration 0015 backfill: %w", err)
		}
		if val = strings.ToLower(strings.TrimSpace(val)); val != "" {
			if selfByAccount[acctID] == nil {
				selfByAccount[acctID] = make(map[string]bool)
			}
			selfByAccount[acctID][val] = true
		}
	}
	if err := selfRows.Err(); err != nil {
		selfRows.Close()
		return fmt.Errorf("iterate signal self identities for migration 0015 backfill: %w", err)
	}
	selfRows.Close()

	// Load existing Signal messages once for O(N) hash-indexed matching.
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
			COALESCE(i.canonical_value, '')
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
	}
	var msgs []msgRow
	for msgRows.Next() {
		var (
			mr      msgRow
			dir, st string
			aciNull sql.NullString
		)
		if err := msgRows.Scan(
			&mr.messageID, &mr.accountID, &mr.convID, &mr.remoteConvID,
			&mr.remoteMsgID, &dir, &st, &mr.occurredAtMS, &aciNull,
			&mr.senderVal,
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
		msgs = append(msgs, mr)
	}
	if err := msgRows.Err(); err != nil {
		msgRows.Close()
		return fmt.Errorf("iterate signal messages for migration 0015 backfill: %w", err)
	}
	msgRows.Close()

	// 1. Backfill signal_author_aci via O(1) hash lookup.
	for i := range msgs {
		m := &msgs[i]
		if m.direction != MessageDirectionIncoming || m.authorACI != "" {
			continue
		}
		hints := aciHintsByKey[hintKey{accountID: m.accountID, remoteConvID: m.remoteConvID, occurredAtMS: m.occurredAtMS}]
		if len(hints) == 0 {
			continue
		}
		matchedACI := ""
		ambiguous := false
		for _, h := range hints {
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

	// parseAuthoritativeSignalSendTS extracts Signal's wire send timestamp from
	// a numeric remote ID ("<T>") or composite fallback ("<T>:<hash>"), falling
	// back to occurredAtMS only when remote_message_id carries no timestamp.
	parseAuthoritativeSignalSendTS := func(remoteMsgID string, occurredAtMS int64) int64 {
		raw := strings.TrimSpace(remoteMsgID)
		if idx := strings.IndexByte(raw, ':'); idx > 0 {
			raw = raw[:idx]
		}
		if ts, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil && ts > 0 && strconv.FormatInt(ts, 10) == raw {
			return ts
		}
		return occurredAtMS
	}

	// 2. Backfill signal_message_edits and watermarks via O(V+E) BFS per message.
	for i := range msgs {
		m := &msgs[i]
		if m.state == MessageStateDeleted {
			continue
		}
		byTarget := edgesByBucket[edgeBucketKey{
			accountID:    m.accountID,
			remoteConvID: m.remoteConvID,
			direction:    m.direction,
		}]
		if len(byTarget) == 0 {
			continue
		}
		seedTS := m.occurredAtMS
		if m.direction == MessageDirectionOutgoing {
			seedTS = parseAuthoritativeSignalSendTS(m.remoteMsgID, m.occurredAtMS)
		}
		if seedTS <= 0 {
			continue
		}

		visited := map[int64]bool{seedTS: true}
		queue := []int64{seedTS}
		var (
			maxEditTS      int64
			latestEditBody string
		)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, e := range byTarget[cur] {
				if m.direction == MessageDirectionOutgoing {
					if e.editAccount == "" {
						continue
					}
					if m.senderVal != "" {
						if !strings.EqualFold(m.senderVal, e.editAccount) {
							continue
						}
					} else {
						// Senderless outgoing row: require affirmative active self ownership.
						if !selfByAccount[m.accountID][strings.ToLower(e.editAccount)] {
							continue
						}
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
				if !visited[e.editTS] {
					visited[e.editTS] = true
					queue = append(queue, e.editTS)
					if e.editTS >= maxEditTS {
						maxEditTS = e.editTS
						latestEditBody = e.body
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
			if m.state == MessageStateActive {
				// Recover unapplied edit body/state alongside watermark (e.g.
				// pre-0015 synced outgoing edits skipped on origin/main) so
				// watermark never outruns unapplied active text.
				if latestEditBody != "" {
					if _, err := tx.ExecContext(ctx, `
						UPDATE messages
						SET body = ?,
							state = 'edited',
							signal_last_edit_at_ms = CASE
								WHEN signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms THEN ?
								ELSE signal_last_edit_at_ms
							END
						WHERE message_id = ? AND state = 'active'
					`, latestEditBody, maxEditTS, maxEditTS, m.messageID); err != nil {
						return fmt.Errorf("backfill active signal edit body/watermark for %q: %w", m.messageID, err)
					}
				}
			} else {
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
			// Transport already accepted editAtMS: preserve it in
			// signal_message_edits independently of body CAS / watermark so
			// replies quoting editAtMS remain resolvable, then return
			// ErrEditConflict so callers never report an unapplied body.
			if editAtMS > 0 {
				if _, eErr := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO signal_message_edits (
						account_id,
						conversation_id,
						message_id,
						edit_at_ms
					) VALUES (?, ?, ?, ?)
				`, accountID, conversationID, messageID, editAtMS); eErr != nil {
					return fmt.Errorf("apply outbound edit to message %q: record accepted edit timestamp: %w", messageID, eErr)
				}
				if cErr := tx.Commit(); cErr != nil {
					return fmt.Errorf("apply outbound edit to message %q: commit accepted edit timestamp: %w", messageID, cErr)
				}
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
