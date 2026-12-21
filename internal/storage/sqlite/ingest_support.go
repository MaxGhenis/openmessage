package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/maxghenis/openmessage/internal/v2keys"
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
// in the same transaction. When expectedDirection, expectedMessageID,
// enforceSenderIdentity, or expectedAuthor are supplied, the selected row's
// direction, identity, sender ownership, and durable/inbox author provenance
// are affirmatively revalidated inside the write transaction.
func (r *MessageRepository) ApplySignalEditMutation(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteMessageID string,
	expectedDirection MessageDirection,
	expectedMessageID string,
	expectedSenderIdentityID string,
	enforceSenderIdentity bool,
	expectedAuthor string,
	body string,
	inboxID string,
	editAtMS int64,
) (bool, error) {
	return r.ApplySignalEditMutationWithReply(
		ctx,
		accountID,
		conversationID,
		remoteMessageID,
		expectedDirection,
		expectedMessageID,
		expectedSenderIdentityID,
		enforceSenderIdentity,
		expectedAuthor,
		body,
		"",
		inboxID,
		editAtMS,
	)
}

// ApplySignalEditMutationWithReply extends ApplySignalEditMutation by
// optionally setting a validated reply_to_remote_id when the target message
// does not already have one, preserving existing links.
func (r *MessageRepository) ApplySignalEditMutationWithReply(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteMessageID string,
	expectedDirection MessageDirection,
	expectedMessageID string,
	expectedSenderIdentityID string,
	enforceSenderIdentity bool,
	expectedAuthor string,
	body string,
	replyToRemoteID string,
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
		occurredAtMS    int64
		remoteConvID    string
		lastEditAtMS    sql.NullInt64
		storedAuthorACI sql.NullString
		senderIdentID   sql.NullString
		senderCanonical sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT
			m.message_id,
			m.direction,
			m.state,
			m.occurred_at_ms,
			c.remote_conversation_id,
			m.signal_last_edit_at_ms,
			m.signal_author_aci,
			m.sender_identity_id,
			i.canonical_value
		FROM messages AS m
		JOIN conversations AS c
			ON c.conversation_id = m.conversation_id
			AND c.account_id = m.account_id
		LEFT JOIN identities AS i
			ON i.identity_id = m.sender_identity_id
			AND i.account_id = m.account_id
		WHERE m.account_id = ?
		  AND m.conversation_id = ?
		  AND m.remote_message_id = ?
	`, accountID, conversationID, remoteMessageID).Scan(
		&messageID, &direction, &state, &occurredAtMS, &remoteConvID,
		&lastEditAtMS, &storedAuthorACI, &senderIdentID, &senderCanonical,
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
	actualSenderID := ""
	if senderIdentID.Valid {
		actualSenderID = strings.TrimSpace(senderIdentID.String)
	}
	senderMatches := !enforceSenderIdentity || actualSenderID == strings.TrimSpace(expectedSenderIdentityID)
	authorMatches := true
	if err == nil {
		trimmedExpectedAuthor := strings.TrimSpace(expectedAuthor)
		if direction == string(MessageDirectionIncoming) && trimmedExpectedAuthor != "" && !strings.HasPrefix(trimmedExpectedAuthor, "+") {
			expectedACI := strings.ToLower(trimmedExpectedAuthor)
			// Require affirmative ownership proof inside the write transaction;
			// never fail open on NULL signal_author_aci with a phone or missing sender.
			authorMatches = false
			if storedAuthorACI.Valid && strings.TrimSpace(storedAuthorACI.String) != "" {
				authorMatches = strings.EqualFold(strings.TrimSpace(storedAuthorACI.String), expectedACI)
			} else if senderCanonical.Valid && strings.TrimSpace(senderCanonical.String) != "" && !strings.HasPrefix(strings.TrimSpace(senderCanonical.String), "+") {
				authorMatches = strings.EqualFold(strings.TrimSpace(senderCanonical.String), expectedACI)
			} else if senderCanonical.Valid && strings.TrimSpace(senderCanonical.String) != "" {
				proven, pErr := signalInboxProvesAuthorACIQueryer(
					ctx,
					tx,
					accountID,
					remoteConvID,
					strings.TrimSpace(senderCanonical.String),
					expectedACI,
					occurredAtMS,
				)
				if pErr != nil {
					return false, pErr
				}
				authorMatches = proven
			}
		} else if direction == string(MessageDirectionOutgoing) && trimmedExpectedAuthor != "" {
			// Derive current, unambiguous cross-kind (e164 <-> signal_aci)
			// aliases and active self identities inside this write transaction
			// rather than trusting caller-supplied pre-transaction aliases.
			idRows, sErr := tx.QueryContext(ctx, `
				SELECT kind, canonical_value, is_self, metadata_json
				FROM identities
				WHERE account_id = ?
			`, accountID)
			if sErr != nil {
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): load account identities: %w",
					accountID,
					conversationID,
					remoteMessageID,
					sErr,
				)
			}
			type identRec struct {
				kind     string
				canon    string
				isSelf   bool
				metaJSON string
			}
			var idents []identRec
			for idRows.Next() {
				var rec identRec
				var isSelfInt int
				if scanErr := idRows.Scan(&rec.kind, &rec.canon, &isSelfInt, &rec.metaJSON); scanErr != nil {
					idRows.Close()
					return false, fmt.Errorf(
						"apply signal edit mutation to message (%q, %q, %q): scan account identity: %w",
						accountID,
						conversationID,
						remoteMessageID,
						scanErr,
					)
				}
				rec.kind = strings.TrimSpace(rec.kind)
				rec.canon = strings.TrimSpace(rec.canon)
				rec.isSelf = isSelfInt != 0
				if rec.canon != "" {
					idents = append(idents, rec)
				}
			}
			if rErr := idRows.Err(); rErr != nil {
				idRows.Close()
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): iterate account identities: %w",
					accountID,
					conversationID,
					remoteMessageID,
					rErr,
				)
			}
			idRows.Close()

			// Build bidirectional cross-kind alias graph (e164 <-> signal_aci)
			// and accept only unambiguous 1:1 links.
			edges := map[string]map[string]bool{}
			addCrossKindEdge := func(a, b string) {
				ak, bk := strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
				if ak == "" || bk == "" || ak == bk {
					return
				}
				aPhone := strings.HasPrefix(ak, "+")
				bPhone := strings.HasPrefix(bk, "+")
				if aPhone == bPhone {
					return
				}
				if edges[ak] == nil {
					edges[ak] = map[string]bool{}
				}
				edges[ak][bk] = true
				if edges[bk] == nil {
					edges[bk] = map[string]bool{}
				}
				edges[bk][ak] = true
			}
			for _, rec := range idents {
				var meta struct {
					SignalAliases []string `json:"signal_aliases"`
				}
				if json.Unmarshal([]byte(rec.metaJSON), &meta) == nil {
					for _, alias := range meta.SignalAliases {
						addCrossKindEdge(rec.canon, alias)
					}
				}
			}
			expKey := strings.ToLower(trimmedExpectedAuthor)
			allowed := map[string]bool{expKey: true}
			if peers := edges[expKey]; len(peers) == 1 {
				for peerKey := range peers {
					if len(edges[peerKey]) == 1 {
						allowed[peerKey] = true
					}
				}
			}
			if senderCanonical.Valid && strings.TrimSpace(senderCanonical.String) != "" {
				authorMatches = allowed[strings.ToLower(strings.TrimSpace(senderCanonical.String))]
			} else {
				// Senderless outgoing row: affirmatively revalidate active self
				// account ownership inside the write transaction, and for a
				// senderless composite ("<ts>:<hash>") also verify the embedded
				// owner hash against the conversation and verified aliases.
				selfMatched := false
				selfConflict := false
				var verifiedSeeds []string
				verifiedSeeds = append(verifiedSeeds, trimmedExpectedAuthor)
				for k := range allowed {
					verifiedSeeds = append(verifiedSeeds, k)
				}
				for _, rec := range idents {
					if allowed[strings.ToLower(rec.canon)] {
						verifiedSeeds = append(verifiedSeeds, rec.canon)
					}
					if !rec.isSelf {
						continue
					}
					if allowed[strings.ToLower(rec.canon)] {
						selfMatched = true
					} else {
						selfConflict = true
					}
				}
				if _, _, isComp := parseSignalCompositeRemoteID(remoteMessageID); isComp {
					var remoteConvID string
					rcErr := tx.QueryRowContext(ctx, `
						SELECT remote_conversation_id
						FROM conversations
						WHERE conversation_id = ? AND account_id = ?
					`, conversationID, accountID).Scan(&remoteConvID)
					if rcErr != nil && !errors.Is(rcErr, sql.ErrNoRows) {
						return false, fmt.Errorf(
							"apply signal edit mutation to message (%q, %q, %q): read conversation remote ID: %w",
							accountID,
							conversationID,
							remoteMessageID,
							rcErr,
						)
					}
					_, owned := signalCompositeOwnedByAnySeed(remoteConvID, remoteMessageID, verifiedSeeds)
					authorMatches = selfMatched && owned
				} else if selfConflict || !selfMatched {
					authorMatches = false
				}
			}
		}
	}
	updated := false
	if err == nil && state != string(MessageStateDeleted) && directionMatches && messageMatches && senderMatches && authorMatches {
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
			// Monotonic guard: once a positive watermark exists, require a
			// strictly newer edit timestamp so equal-timestamp replays cannot
			// overwrite conflicting content depending on delivery order.
			allowBodyUpdate = editAtMS > 0 && editAtMS > lastEditAtMS.Int64
		case state == string(MessageStateEdited):
			// Ordering of this pre-0015 edited row could not be proven during
			// upgrade backfill; protect its body from replays or unorderable edits.
			allowBodyUpdate = false
		default:
			// First edit on an active (unedited) message.
			allowBodyUpdate = true
		}

		trimmedReply := strings.TrimSpace(replyToRemoteID)
		if trimmedReply != "" && trimmedReply == strings.TrimSpace(remoteMessageID) {
			trimmedReply = ""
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
					reply_to_remote_id = CASE
						WHEN ? != '' AND ? != remote_message_id AND (reply_to_remote_id IS NULL OR trim(reply_to_remote_id) = '') THEN ?
						ELSE reply_to_remote_id
					END,
					signal_last_edit_at_ms = ?,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE message_id = ?
				  AND state != 'deleted'
			`, body, trimmedReply, trimmedReply, trimmedReply, nextLastEdit, nowMS, messageID)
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
		} else if trimmedReply != "" && (!hasWatermark || (editAtMS > 0 && editAtMS >= lastEditAtMS.Int64)) {
			// Allow an equal-timestamp edit replay to establish a missing
			// validated reply link without overwriting content or existing links.
			result, uErr := tx.ExecContext(ctx, `
				UPDATE messages
				SET reply_to_remote_id = ?,
					updated_at_ms = MAX(updated_at_ms, ?)
				WHERE message_id = ?
				  AND state != 'deleted'
				  AND ? != remote_message_id
				  AND (reply_to_remote_id IS NULL OR trim(reply_to_remote_id) = '')
			`, trimmedReply, nowMS, messageID, trimmedReply)
			if uErr != nil {
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): enrich missing reply target: %w",
					accountID,
					conversationID,
					remoteMessageID,
					uErr,
				)
			}
			affected, rErr := result.RowsAffected()
			if rErr != nil {
				return false, fmt.Errorf(
					"apply signal edit mutation to message (%q, %q, %q): enrich missing reply rows affected: %w",
					accountID,
					conversationID,
					remoteMessageID,
					rErr,
				)
			}
			if affected > 0 {
				updated = true
			}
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
// inbox frames in strict O(N + E) time using author-keyed hash indexes and
// level-by-level single-visit multi-source BFS with authoritative-send
// precedence.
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
		authorKey    string
		allKeys      []string
		targetTS     int64
		editTS       int64
		body         string
	}
	type hintLookupKey struct {
		accountID    string
		remoteConvID string
		occurredAtMS int64
		authorVal    string // lowercased source or ACI, or "" for senderless bucket
	}
	const ambiguousHintSentinel = "\x00AMBIGUOUS"
	aciHintUnique := make(map[hintLookupKey]string)
	recordACIHint := func(k hintLookupKey, aci string) {
		prev, exists := aciHintUnique[k]
		if !exists {
			aciHintUnique[k] = aci
		} else if prev != ambiguousHintSentinel && !strings.EqualFold(prev, aci) {
			aciHintUnique[k] = ambiguousHintSentinel
		}
	}
	var allEdges []editEdge
	firstNonEmptyStr := func(vals ...string) string {
		for _, v := range vals {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
		return ""
	}
	rawPresent := func(raw json.RawMessage) bool {
		trimmed := bytes.TrimSpace(raw)
		return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
	}
	type attachmentBlock struct {
		ContentType string `json:"contentType"`
	}
	type groupBlock struct {
		GroupID string `json:"groupId"`
		Type    string `json:"type"`
	}
	type dataBlock struct {
		Timestamp          int64             `json:"timestamp"`
		Message            string            `json:"message"`
		Attachments        []attachmentBlock `json:"attachments"`
		Reaction           json.RawMessage   `json:"reaction"`
		GroupInfo          *groupBlock       `json:"groupInfo"`
		IsExpirationUpdate bool              `json:"isExpirationUpdate"`
		ViewOnce           bool              `json:"viewOnce"`
		Payment            json.RawMessage   `json:"payment"`
		Previews           []json.RawMessage `json:"previews"`
		Sticker            json.RawMessage   `json:"sticker"`
		RemoteDelete       json.RawMessage   `json:"remoteDelete"`
		Contacts           []json.RawMessage `json:"contacts"`
		PollCreate         json.RawMessage   `json:"pollCreate"`
		PollVote           json.RawMessage   `json:"pollVote"`
		PollTerminate      json.RawMessage   `json:"pollTerminate"`
		StoryContext       json.RawMessage   `json:"storyContext"`
		PinMessage         json.RawMessage   `json:"pinMessage"`
		UnpinMessage       json.RawMessage   `json:"unpinMessage"`
		AdminDelete        json.RawMessage   `json:"adminDelete"`
	}
	// Matches production signallive (*signalDataMessage).DisplayBody semantics
	// so removed captions and attachment-only/unsupported edits recover their
	// exact display placeholder alongside their edit timestamps.
	const unsupportedSignalPlaceholder = "[Unsupported Signal message]"
	dataBlockDisplayBody := func(m *dataBlock) string {
		if m == nil {
			return unsupportedSignalPlaceholder
		}
		if body := strings.TrimSpace(m.Message); body != "" {
			return body
		}
		if len(m.Attachments) > 0 {
			mime := strings.ToLower(strings.TrimSpace(m.Attachments[0].ContentType))
			switch {
			case strings.HasPrefix(mime, "image/"):
				return "[Photo]"
			case strings.HasPrefix(mime, "video/"):
				return "[Video]"
			case strings.HasPrefix(mime, "audio/"):
				return "[Audio]"
			default:
				return "[Attachment]"
			}
		}
		switch {
		case rawPresent(m.Sticker):
			return "[Sticker]"
		case len(m.Contacts) > 0:
			return "[Contact]"
		case rawPresent(m.Payment):
			return "[Payment]"
		case rawPresent(m.PollCreate):
			return "[Poll]"
		case rawPresent(m.PollVote):
			return "[Poll vote]"
		case rawPresent(m.PollTerminate):
			return "[Poll closed]"
		case rawPresent(m.RemoteDelete):
			return "[Deleted message]"
		case rawPresent(m.PinMessage):
			return "[Pinned message]"
		case rawPresent(m.UnpinMessage):
			return "[Unpinned message]"
		case rawPresent(m.AdminDelete):
			return "[Deleted by admin]"
		case m.GroupInfo != nil && strings.EqualFold(strings.TrimSpace(m.GroupInfo.Type), "UPDATE"):
			return "[Group updated]"
		case rawPresent(m.StoryContext):
			return "[Story reply]"
		case m.IsExpirationUpdate:
			return "[Disappearing messages updated]"
		case m.ViewOnce:
			return "[View-once message]"
		case len(m.Previews) > 0:
			return "[Link preview]"
		default:
			return unsupportedSignalPlaceholder
		}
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

		// Collect incoming data-message ACI hints indexed in O(1) by author value.
		if env.DataMessage != nil && candACI != "" {
			if !rawPresent(env.DataMessage.Reaction) {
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
						recordACIHint(hintLookupKey{accountID: accountID, remoteConvID: remoteConv, occurredAtMS: msgTS, authorVal: candACI}, candACI)
						recordACIHint(hintLookupKey{
							accountID:    accountID,
							remoteConvID: remoteConv,
							occurredAtMS: msgTS,
							authorVal:    "rid:" + v2keys.SignalIncomingSourceID(remoteConv, candACI, msgTS),
						}, candACI)
						if upperACI := strings.ToUpper(candACI); upperACI != candACI {
							recordACIHint(hintLookupKey{
								accountID:    accountID,
								remoteConvID: remoteConv,
								occurredAtMS: msgTS,
								authorVal:    "rid:" + v2keys.SignalIncomingSourceID(remoteConv, upperACI, msgTS),
							}, candACI)
						}
						if lowSrc := strings.ToLower(candSource); lowSrc != "" && lowSrc != candACI {
							recordACIHint(hintLookupKey{accountID: accountID, remoteConvID: remoteConv, occurredAtMS: msgTS, authorVal: lowSrc}, candACI)
							recordACIHint(hintLookupKey{
								accountID:    accountID,
								remoteConvID: remoteConv,
								occurredAtMS: msgTS,
								authorVal:    "rid:" + v2keys.SignalIncomingSourceID(remoteConv, candSource, msgTS),
							}, candACI)
						}
					}
				}
			}
		}

		// Collect incoming edit edges keyed strictly by explicit ACI when present,
		// or source address when no explicit ACI was supplied.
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
				authorKey := ""
				var edgeKeys []string
				if candACI != "" {
					authorKey = "aci:" + candACI
					edgeKeys = append(edgeKeys, authorKey)
				}
				if lowSrc := strings.ToLower(candSource); lowSrc != "" {
					srcKey := "src:" + lowSrc
					if authorKey == "" {
						authorKey = srcKey
					}
					edgeKeys = append(edgeKeys, srcKey)
				}
				if remoteConv != "" && authorKey != "" {
					allEdges = append(allEdges, editEdge{
						accountID:    accountID,
						remoteConvID: remoteConv,
						direction:    MessageDirectionIncoming,
						authorKey:    authorKey,
						allKeys:      edgeKeys,
						targetTS:     env.EditMessage.TargetSentTimestamp,
						editTS:       editTS,
						body:         dataBlockDisplayBody(env.EditMessage.DataMessage),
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
				if remoteConv != "" && envAccount != "" {
					acctKey := "acct:" + strings.ToLower(envAccount)
					allEdges = append(allEdges, editEdge{
						accountID:    accountID,
						remoteConvID: remoteConv,
						direction:    MessageDirectionOutgoing,
						authorKey:    acctKey,
						allKeys:      []string{acctKey},
						targetTS:     eb.TargetSentTimestamp,
						editTS:       editTS,
						body:         dataBlockDisplayBody(eb.DataMessage),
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

	if len(aciHintUnique) == 0 && len(allEdges) == 0 {
		return nil
	}

	// Load self identities per Signal account. Require a uniquely established
	// self identity before authorizing senderless outgoing rows so multiple
	// historical self accounts never qualify simultaneously.
	selfValuesByAccount := make(map[string]map[string]bool)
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
			if selfValuesByAccount[acctID] == nil {
				selfValuesByAccount[acctID] = make(map[string]bool)
			}
			selfValuesByAccount[acctID][val] = true
		}
	}
	if err := selfRows.Err(); err != nil {
		selfRows.Close()
		return fmt.Errorf("iterate signal self identities for migration 0015 backfill: %w", err)
	}
	selfRows.Close()
	uniqueSelfByAccount := make(map[string]string, len(selfValuesByAccount))
	aliasEdgesByAccount := make(map[string]map[string]map[string]bool)
	for acctID, vals := range selfValuesByAccount {
		if len(vals) == 1 {
			for sole := range vals {
				uniqueSelfByAccount[acctID] = sole
			}
			continue
		}
		// Collapse verified bidirectional 1:1 cross-kind aliases (e.g. phone P
		// and reciprocal ACI A) into equivalence classes so a single Signal
		// account with both self identities materialized still qualifies.
		edges, eErr := loadSignalCrossKindAliasEdgesTx(ctx, tx, acctID)
		if eErr != nil {
			return fmt.Errorf("load signal self alias graph for %q: %w", acctID, eErr)
		}
		aliasEdgesByAccount[acctID] = edges
		if len(vals) == 2 {
			pair := make([]string, 0, 2)
			for v := range vals {
				pair = append(pair, v)
			}
			a, b := pair[0], pair[1]
			if peers := edges[a]; len(peers) == 1 && peers[b] && len(edges[b]) == 1 {
				if strings.HasPrefix(a, "+") {
					uniqueSelfByAccount[acctID] = a
				} else {
					uniqueSelfByAccount[acctID] = b
				}
			}
		}
	}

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
			m.body,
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
		body         string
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
			&mr.remoteMsgID, &dir, &st, &mr.body, &mr.occurredAtMS, &aciNull,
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

	// 1. Backfill signal_author_aci via O(1) author-keyed hash lookup.
	// Senderless incoming rows require an author-derived remote_message_id
	// match so unrelated group messages at the same timestamp never inherit
	// another author's ACI.
	for i := range msgs {
		m := &msgs[i]
		if m.direction != MessageDirectionIncoming || m.authorACI != "" {
			continue
		}
		lookupAuthor := strings.ToLower(m.senderVal)
		if lookupAuthor == "" {
			if !v2keys.IsSignalIncomingSourceID(strings.TrimSpace(m.remoteMsgID)) {
				continue
			}
			lookupAuthor = "rid:" + strings.TrimSpace(m.remoteMsgID)
		}
		hintACI := aciHintUnique[hintLookupKey{
			accountID:    m.accountID,
			remoteConvID: m.remoteConvID,
			occurredAtMS: m.occurredAtMS,
			authorVal:    lookupAuthor,
		}]
		if hintACI != "" && hintACI != ambiguousHintSentinel {
			m.authorACI = hintACI
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET signal_author_aci = ?
				WHERE message_id = ? AND signal_author_aci IS NULL
			`, hintACI, m.messageID); err != nil {
				return fmt.Errorf("backfill signal_author_aci for %q: %w", m.messageID, err)
			}
		}
	}

	if len(allEdges) == 0 {
		return nil
	}

	// parseAuthoritativeOutgoingSendTS extracts Signal's wire send timestamp
	// ONLY from validated numeric IDs ("<T>") or owner-verified composite IDs
	// ("<T>:<sha1>") matching any verified alias seed of the owner account.
	parseAuthoritativeOutgoingSendTS := func(remoteMsgID, remoteConvID string, ownerSeeds []string) (int64, bool) {
		raw := strings.TrimSpace(remoteMsgID)
		if raw == "" {
			return 0, false
		}
		if idx := strings.IndexByte(raw, ':'); idx > 0 {
			tsPart := raw[:idx]
			suffix := raw[idx+1:]
			ts, parseErr := strconv.ParseInt(tsPart, 10, 64)
			if parseErr != nil || ts <= 0 || strconv.FormatInt(ts, 10) != tsPart {
				return 0, false
			}
			if !v2keys.IsSignalIncomingSourceID(suffix) {
				return 0, false
			}
			for _, seed := range ownerSeeds {
				if seed != "" && v2keys.SignalCompositeHashMatchesSeed(remoteConvID, seed, ts, suffix) {
					return ts, true
				}
			}
			return 0, false
		}
		ts, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr == nil && ts > 0 && strconv.FormatInt(ts, 10) == raw {
			return ts, true
		}
		return 0, false
	}

	expandOutgoingOwnerSeeds := func(accountID, ownerAcct string) ([]string, error) {
		ownerAcct = strings.TrimSpace(ownerAcct)
		if ownerAcct == "" {
			return nil, nil
		}
		edges, loaded := aliasEdgesByAccount[accountID]
		if !loaded {
			var eErr error
			edges, eErr = loadSignalCrossKindAliasEdgesTx(ctx, tx, accountID)
			if eErr != nil {
				return nil, eErr
			}
			aliasEdgesByAccount[accountID] = edges
		}
		seeds := []string{ownerAcct}
		low := strings.ToLower(ownerAcct)
		if peers := edges[low]; len(peers) == 1 {
			for peerKey := range peers {
				if len(edges[peerKey]) == 1 && peerKey != low {
					seeds = append(seeds, peerKey)
				}
			}
		}
		return seeds, nil
	}

	// 2. Register authoritative original sends by (account, conv, direction,
	// authorKey, sendTS) in strict O(1) per key (no linear scan of existing
	// slices) while retaining complete provenance for backward verification.
	origSeeds := make(map[signalEditGraphNodeKey][]int)
	origOverflow := make(map[signalEditGraphNodeKey]bool)
	msgAuthorKeys := make([][]string, len(msgs))
	for i := range msgs {
		m := &msgs[i]
		if m.state == MessageStateDeleted {
			continue
		}
		if m.direction == MessageDirectionOutgoing {
			ownerAcct := m.senderVal
			if ownerAcct == "" {
				ownerAcct = uniqueSelfByAccount[m.accountID]
			}
			if ownerAcct == "" {
				continue
			}
			ownerSeeds, sErr := expandOutgoingOwnerSeeds(m.accountID, ownerAcct)
			if sErr != nil {
				return fmt.Errorf("expand outgoing signal aliases for %q: %w", m.messageID, sErr)
			}
			seedTS, ok := parseAuthoritativeOutgoingSendTS(m.remoteMsgID, m.remoteConvID, ownerSeeds)
			if !ok {
				continue
			}
			aks := make([]string, 0, len(ownerSeeds))
			for _, seed := range ownerSeeds {
				aks = append(aks, "acct:"+strings.ToLower(seed))
			}
			dedup, _ := appendSignalEditBackfillOriginal(
				origSeeds,
				origOverflow,
				m.accountID,
				m.remoteConvID,
				MessageDirectionOutgoing,
				seedTS,
				aks,
				i,
			)
			msgAuthorKeys[i] = dedup
		} else {
			if m.occurredAtMS <= 0 {
				continue
			}
			var aks []string
			if m.authorACI != "" {
				aks = append(aks, "aci:"+m.authorACI)
			}
			if lowSrc := strings.ToLower(m.senderVal); lowSrc != "" {
				if !strings.HasPrefix(lowSrc, "+") && m.authorACI == "" {
					aks = append(aks, "aci:"+lowSrc)
				}
				aks = append(aks, "src:"+lowSrc)
			}
			if len(aks) == 0 {
				continue
			}
			dedup, _ := appendSignalEditBackfillOriginal(
				origSeeds,
				origOverflow,
				m.accountID,
				m.remoteConvID,
				MessageDirectionIncoming,
				m.occurredAtMS,
				aks,
				i,
			)
			msgAuthorKeys[i] = dedup
		}
	}

	// 3. Run strict O(N + E) bounded 2-witness concrete-owner propagation.
	// Each node and edge records at most 2 distinct reaching originals and only
	// expands through each witness's own author keys into reachable target
	// keys, guaranteeing order independence, linear time/space even under
	// high-degree shared historical phones, and isolation of unrelated authors.
	graphEdges := make([]signalEditGraphEdge, len(allEdges))
	for i, e := range allEdges {
		graphEdges[i] = signalEditGraphEdge{
			accountID:    e.accountID,
			remoteConvID: e.remoteConvID,
			direction:    e.direction,
			authorKey:    e.authorKey,
			allKeys:      e.allKeys,
			targetTS:     e.targetTS,
			editTS:       e.editTS,
		}
	}
	edgeOwner, _ := resolveSignalEditBackfillGraph(msgAuthorKeys, origSeeds, origOverflow, graphEdges)

	// 4. Aggregate uniquely owned edits per message and apply monotonically.
	type msgRecovery struct {
		editTimes     map[int64]bool
		inboxBodies   map[string]bool
		maxEditTS     int64
		latestBody    string
		bodyAmbiguous bool
	}
	recoveries := make(map[int]*msgRecovery)
	for idx, owner := range edgeOwner {
		if owner < 0 {
			continue
		}
		e := allEdges[idx]
		rec := recoveries[owner]
		if rec == nil {
			rec = &msgRecovery{
				editTimes:   make(map[int64]bool),
				inboxBodies: make(map[string]bool),
			}
			recoveries[owner] = rec
		}
		rec.editTimes[e.editTS] = true
		rec.inboxBodies[e.body] = true
		if e.editTS > rec.maxEditTS {
			rec.maxEditTS = e.editTS
			rec.latestBody = e.body
			rec.bodyAmbiguous = false
		} else if e.editTS == rec.maxEditTS && e.body != rec.latestBody {
			rec.bodyAmbiguous = true
		}
	}

	for msgIdx, rec := range recoveries {
		m := &msgs[msgIdx]
		for editTS := range rec.editTimes {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO signal_message_edits (
					account_id, conversation_id, message_id, edit_at_ms
				) VALUES (?, ?, ?, ?)
			`, m.accountID, m.convID, m.messageID, editTS); err != nil {
				return fmt.Errorf("backfill signal_message_edits for %q: %w", m.messageID, err)
			}
		}
		if rec.maxEditTS <= 0 {
			continue
		}
		if m.state == MessageStateActive {
			if !rec.bodyAmbiguous && rec.latestBody != "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE messages
					SET body = ?,
						state = 'edited',
						signal_last_edit_at_ms = CASE
							WHEN signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms THEN ?
							ELSE signal_last_edit_at_ms
						END
					WHERE message_id = ? AND state = 'active'
				`, rec.latestBody, rec.maxEditTS, rec.maxEditTS, m.messageID); err != nil {
					return fmt.Errorf("backfill active signal edit body/watermark for %q: %w", m.messageID, err)
				}
			}
		} else if m.state == MessageStateEdited {
			// Only assign an applied-content watermark when the stored body is
			// provably part of this recovered inbox edit chain (and the latest
			// recovered body is unambiguous). Unknown-order bodies (e.g. a
			// Desktop or local outbound edit not in inbox) keep their historical
			// timestamps in signal_message_edits while leaving
			// signal_last_edit_at_ms NULL so ApplySignalEditMutation protects
			// them against equal-timestamp replays.
			if !rec.bodyAmbiguous && rec.latestBody != "" && rec.inboxBodies[m.body] {
				if m.body != rec.latestBody {
					if _, err := tx.ExecContext(ctx, `
						UPDATE messages
						SET body = ?,
							signal_last_edit_at_ms = CASE
								WHEN signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms THEN ?
								ELSE signal_last_edit_at_ms
							END
						WHERE message_id = ? AND state = 'edited'
					`, rec.latestBody, rec.maxEditTS, rec.maxEditTS, m.messageID); err != nil {
						return fmt.Errorf("backfill stale edited signal body/watermark for %q: %w", m.messageID, err)
					}
				} else {
					if _, err := tx.ExecContext(ctx, `
						UPDATE messages
						SET signal_last_edit_at_ms = CASE
							WHEN signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms THEN ?
							ELSE signal_last_edit_at_ms
						END
						WHERE message_id = ?
					`, rec.maxEditTS, rec.maxEditTS, m.messageID); err != nil {
						return fmt.Errorf("backfill signal_last_edit_at_ms for %q: %w", m.messageID, err)
					}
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
				WHEN ? > 0 AND (signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms) THEN ?
				ELSE signal_last_edit_at_ms
			END,
			updated_at_ms = MAX(updated_at_ms, ?)
		WHERE message_id = ?
		  AND account_id = ?
		  AND conversation_id = ?
		  AND state != 'deleted'
		  AND body = ?
		  AND (? <= 0 OR signal_last_edit_at_ms IS NULL OR ? > signal_last_edit_at_ms)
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
			state           string
			storedBody      string
			storedWatermark sql.NullInt64
		)
		scanErr := tx.QueryRowContext(ctx, `
			SELECT state, body, signal_last_edit_at_ms
			FROM messages
			WHERE message_id = ?
			  AND account_id = ?
			  AND conversation_id = ?
		`, messageID, accountID, conversationID).Scan(&state, &storedBody, &storedWatermark)
		if scanErr == nil {
			if MessageState(state) == MessageStateDeleted {
				return fmt.Errorf("message %q in account %q conversation %q: %w", messageID, accountID, conversationID, ErrMessageDeleted)
			}
			// Transport already accepted editAtMS: preserve it in
			// signal_message_edits independently of body CAS / watermark so
			// replies quoting editAtMS remain resolvable.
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
			// If a synced edit echo already persisted the exact accepted body
			// at this watermark before local persistence completed, treat as
			// idempotent success rather than reporting a false conflict.
			if MessageState(state) == MessageStateEdited && storedBody == body &&
				(editAtMS <= 0 || (storedWatermark.Valid && storedWatermark.Int64 == editAtMS)) {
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

// appendSignalEditBackfillOriginal deduplicates a single original's author
// keys and appends msgIdx to origSeeds in O(len(aks)) time (without scanning
// previously registered originals), returning the deduplicated key slice and
// the number of registration operations performed. Callers must register
// originals in monotonically non-decreasing msgIdx order.
func appendSignalEditBackfillOriginal(
	origSeeds map[signalEditGraphNodeKey][]int,
	origOverflow map[signalEditGraphNodeKey]bool,
	accountID, remoteConvID string,
	direction MessageDirection,
	ts int64,
	aks []string,
	msgIdx int,
) ([]string, int) {
	work := 0
	dedup := make([]string, 0, len(aks))
	for _, ak := range aks {
		work++
		if ak == "" {
			continue
		}
		dup := false
		for _, prev := range dedup {
			if prev == ak {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		dedup = append(dedup, ak)
		k := signalEditGraphNodeKey{
			accountID:    accountID,
			remoteConvID: remoteConvID,
			direction:    direction,
			authorKey:    ak,
			ts:           ts,
		}
		lst := origSeeds[k]
		if n := len(lst); n > 0 && lst[n-1] == msgIdx {
			continue
		}
		lst = append(lst, msgIdx)
		origSeeds[k] = lst
		if len(lst) > 2 {
			origOverflow[k] = true
		}
	}
	return dedup, work
}

type signalEditGraphNodeKey struct {
	accountID    string
	remoteConvID string
	direction    MessageDirection
	authorKey    string
	ts           int64
}

type signalEditGraphEdge struct {
	accountID    string
	remoteConvID string
	direction    MessageDirection
	authorKey    string
	allKeys      []string
	targetTS     int64
	editTS       int64
}

// loadSignalCrossKindAliasEdgesTx builds the current bidirectional cross-kind
// (e164 <-> signal_aci) alias graph for accountID inside an active transaction.
func loadSignalCrossKindAliasEdgesTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
) (map[string]map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT canonical_value, metadata_json
		FROM identities
		WHERE account_id = ?
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	edges := map[string]map[string]bool{}
	addCrossKindEdge := func(a, b string) {
		ak, bk := strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
		if ak == "" || bk == "" || ak == bk {
			return
		}
		if strings.HasPrefix(ak, "+") == strings.HasPrefix(bk, "+") {
			return
		}
		if edges[ak] == nil {
			edges[ak] = map[string]bool{}
		}
		edges[ak][bk] = true
		if edges[bk] == nil {
			edges[bk] = map[string]bool{}
		}
		edges[bk][ak] = true
	}
	for rows.Next() {
		var canon, metaJSON string
		if err := rows.Scan(&canon, &metaJSON); err != nil {
			return nil, err
		}
		var meta struct {
			SignalAliases []string `json:"signal_aliases"`
		}
		if json.Unmarshal([]byte(metaJSON), &meta) == nil {
			for _, alias := range meta.SignalAliases {
				addCrossKindEdge(canon, alias)
			}
		}
	}
	return edges, rows.Err()
}

// resolveSignalEditBackfillGraph resolves edit-chain ownership in strict
// O(N + E) time and space (no sorting) using two-phase bounded 2-witness
// propagation plus Union-Find component-scoped backward verification:
//   - Author keys paired on any original are grouped into connected components
//     via Union-Find (O(N alpha(N))), so unrelated authors never share taint or
//     verification budgets even when their edits land on the same timestamp.
//   - Phase 1 runs global 2-witness + overflow propagation (<= 3*E edge visits,
//     delivering at most the first 2 witnesses plus overflow per key).
//   - Component-scoped taint propagation (<= E edge visits) marks only
//     (component, ts) pairs reachable from an overflowed edge.
//   - Phase 2 verifies still-non-ambiguous edges starting at a tainted
//     (component, ts) via backward BFS over complete uncapped original indexes,
//     with per-component linear work budgets so exhaustion in one component
//     fails closed only on that component and never suppresses unrelated chains.
func resolveSignalEditBackfillGraph(
	msgAuthorKeys [][]string,
	origSeeds map[signalEditGraphNodeKey][]int,
	origOverflow map[signalEditGraphNodeKey]bool,
	edges []signalEditGraphEdge,
) ([]int, int) {
	const (
		ambiguousOwner = -2
		overflowToken  = -3
	)

	type authorKeyID struct {
		accountID    string
		remoteConvID string
		direction    MessageDirection
		authorKey    string
	}
	dsuParent := make(map[authorKeyID]authorKeyID)
	dsuFind := func(x authorKeyID) authorKeyID {
		r := x
		for {
			p, ok := dsuParent[r]
			if !ok || p == r {
				break
			}
			r = p
		}
		for {
			p, ok := dsuParent[x]
			if !ok || p == r {
				break
			}
			dsuParent[x] = r
			x = p
		}
		return r
	}
	dsuUnion := func(a, b authorKeyID) {
		ra, rb := dsuFind(a), dsuFind(b)
		if ra != rb {
			dsuParent[rb] = ra
		}
	}

	type origInfo struct {
		accountID    string
		remoteConvID string
		direction    MessageDirection
		ts           int64
	}
	allOrigs := make(map[int]origInfo)
	for k, owners := range origSeeds {
		for _, o := range owners {
			if _, exists := allOrigs[o]; !exists {
				allOrigs[o] = origInfo{
					accountID:    k.accountID,
					remoteConvID: k.remoteConvID,
					direction:    k.direction,
					ts:           k.ts,
				}
			}
		}
	}

	type pairScope struct {
		accountID    string
		remoteConvID string
		direction    MessageDirection
		k1           string
		k2           string
	}
	type pairTSScope struct {
		accountID    string
		remoteConvID string
		direction    MessageDirection
		k1           string
		k2           string
		ts           int64
	}
	pairExists := make(map[pairScope]bool)
	pairNeighbors := make(map[authorKeyID][]string)
	origsByKeyTS := make(map[signalEditGraphNodeKey][]int)
	origsByPairTS := make(map[pairTSScope][]int)
	appendCappedOrig := func(lst []int, o int) []int {
		for _, ex := range lst {
			if ex == o {
				return lst
			}
		}
		if len(lst) < 3 {
			return append(lst, o)
		}
		return lst
	}
	for o, info := range allOrigs {
		if o < 0 || o >= len(msgAuthorKeys) {
			continue
		}
		aks := msgAuthorKeys[o]
		for _, k1 := range aks {
			akID := authorKeyID{
				accountID:    info.accountID,
				remoteConvID: info.remoteConvID,
				direction:    info.direction,
				authorKey:    k1,
			}
			if _, exists := dsuParent[akID]; !exists {
				dsuParent[akID] = akID
			}
			nk := signalEditGraphNodeKey{
				accountID:    info.accountID,
				remoteConvID: info.remoteConvID,
				direction:    info.direction,
				authorKey:    k1,
				ts:           info.ts,
			}
			origsByKeyTS[nk] = appendCappedOrig(origsByKeyTS[nk], o)
		}
		for i := 0; i < len(aks); i++ {
			for j := i + 1; j < len(aks); j++ {
				a, b := aks[i], aks[j]
				if a == b {
					continue
				}
				if b < a {
					a, b = b, a
				}
				akA := authorKeyID{accountID: info.accountID, remoteConvID: info.remoteConvID, direction: info.direction, authorKey: a}
				akB := authorKeyID{accountID: info.accountID, remoteConvID: info.remoteConvID, direction: info.direction, authorKey: b}
				dsuUnion(akA, akB)
				ps := pairScope{
					accountID:    info.accountID,
					remoteConvID: info.remoteConvID,
					direction:    info.direction,
					k1:           a,
					k2:           b,
				}
				if !pairExists[ps] {
					pairExists[ps] = true
					pairNeighbors[akA] = append(pairNeighbors[akA], b)
					pairNeighbors[akB] = append(pairNeighbors[akB], a)
				}
				ptk := pairTSScope{
					accountID:    info.accountID,
					remoteConvID: info.remoteConvID,
					direction:    info.direction,
					k1:           a,
					k2:           b,
					ts:           info.ts,
				}
				origsByPairTS[ptk] = appendCappedOrig(origsByPairTS[ptk], o)
			}
		}
	}

	keyComp := func(accountID, remoteConvID string, dir MessageDirection, ak string) authorKeyID {
		k := authorKeyID{accountID: accountID, remoteConvID: remoteConvID, direction: dir, authorKey: ak}
		if _, ok := dsuParent[k]; !ok {
			return k
		}
		return dsuFind(k)
	}

	compMsgs := make(map[authorKeyID]int)
	for o, info := range allOrigs {
		if o >= 0 && o < len(msgAuthorKeys) && len(msgAuthorKeys[o]) > 0 {
			c := keyComp(info.accountID, info.remoteConvID, info.direction, msgAuthorKeys[o][0])
			compMsgs[c]++
		}
	}

	type compTSScope struct {
		comp authorKeyID
		ts   int64
	}
	edgesByTarget := make(map[signalEditGraphNodeKey][]int, len(edges))
	edgesByTargetCompTS := make(map[compTSScope][]int)
	compEdges := make(map[authorKeyID]int)
	for idx, e := range edges {
		tk := signalEditGraphNodeKey{
			accountID:    e.accountID,
			remoteConvID: e.remoteConvID,
			direction:    e.direction,
			authorKey:    e.authorKey,
			ts:           e.targetTS,
		}
		edgesByTarget[tk] = append(edgesByTarget[tk], idx)
		c := keyComp(e.accountID, e.remoteConvID, e.direction, e.authorKey)
		compEdges[c]++
		ctk := compTSScope{comp: c, ts: e.targetTS}
		edgesByTargetCompTS[ctk] = append(edgesByTargetCompTS[ctk], idx)
	}

	edgeWitnesses := make([][2]int, len(edges))
	edgeWitnessCount := make([]int, len(edges))
	edgeOverflowed := make([]bool, len(edges))
	type nodeWitness struct {
		owners       [2]int
		count        int
		overflowSent bool
	}
	editWitnesses := make(map[signalEditGraphNodeKey]*nodeWitness)
	type queueItem struct {
		key   signalEditGraphNodeKey
		token int
	}
	var queue []queueItem
	overflowedCompTS := make(map[compTSScope]bool)
	totalWork := 0

	deliverNode := func(k signalEditGraphNodeKey, token int) {
		if _, isOrig := origSeeds[k]; isOrig {
			return
		}
		if len(edgesByTarget[k]) == 0 {
			return
		}
		w := editWitnesses[k]
		if w == nil {
			w = &nodeWitness{}
			editWitnesses[k] = w
		}
		if token == overflowToken {
			if w.overflowSent {
				return
			}
			w.overflowSent = true
			queue = append(queue, queueItem{key: k, token: overflowToken})
			return
		}
		if (w.count >= 1 && w.owners[0] == token) || (w.count >= 2 && w.owners[1] == token) {
			return
		}
		if w.count < 2 {
			w.owners[w.count] = token
			w.count++
			queue = append(queue, queueItem{key: k, token: token})
		} else if !w.overflowSent {
			w.overflowSent = true
			queue = append(queue, queueItem{key: k, token: overflowToken})
		}
	}

	var deliverEdge func(edgeIdx int, token int)
	deliverEdge = func(edgeIdx int, token int) {
		totalWork++
		e := edges[edgeIdx]
		if token == overflowToken {
			if edgeOverflowed[edgeIdx] {
				return
			}
			edgeOverflowed[edgeIdx] = true
			c := keyComp(e.accountID, e.remoteConvID, e.direction, e.authorKey)
			overflowedCompTS[compTSScope{comp: c, ts: e.editTS}] = true
			deliverNode(signalEditGraphNodeKey{
				accountID:    e.accountID,
				remoteConvID: e.remoteConvID,
				direction:    e.direction,
				authorKey:    e.authorKey,
				ts:           e.editTS,
			}, overflowToken)
			return
		}
		cnt := edgeWitnessCount[edgeIdx]
		if (cnt >= 1 && edgeWitnesses[edgeIdx][0] == token) || (cnt >= 2 && edgeWitnesses[edgeIdx][1] == token) {
			return
		}
		if cnt < 2 {
			edgeWitnesses[edgeIdx][cnt] = token
			edgeWitnessCount[edgeIdx] = cnt + 1
			for _, ak := range msgAuthorKeys[token] {
				deliverNode(signalEditGraphNodeKey{
					accountID:    e.accountID,
					remoteConvID: e.remoteConvID,
					direction:    e.direction,
					authorKey:    ak,
					ts:           e.editTS,
				}, token)
			}
		} else {
			deliverEdge(edgeIdx, overflowToken)
		}
	}

	for idx, e := range edges {
		tk := signalEditGraphNodeKey{
			accountID:    e.accountID,
			remoteConvID: e.remoteConvID,
			direction:    e.direction,
			authorKey:    e.authorKey,
			ts:           e.targetTS,
		}
		owners := origSeeds[tk]
		limit := len(owners)
		if limit > 2 {
			limit = 2
		}
		for i := 0; i < limit; i++ {
			deliverEdge(idx, owners[i])
		}
		if len(owners) > 2 || origOverflow[tk] {
			deliverEdge(idx, overflowToken)
		}
	}

	for head := 0; head < len(queue); head++ {
		item := queue[head]
		for _, nextEdgeIdx := range edgesByTarget[item.key] {
			deliverEdge(nextEdgeIdx, item.token)
		}
	}

	// Component-scoped taint propagation (strictly <= E edge visits): only
	// edges in the same connected author-key component as an overflowed edge
	// can ever be tainted.
	taintedCompTS := make(map[compTSScope]bool, len(overflowedCompTS))
	if len(overflowedCompTS) > 0 {
		tQueue := make([]compTSScope, 0, len(overflowedCompTS))
		for ctk := range overflowedCompTS {
			taintedCompTS[ctk] = true
			tQueue = append(tQueue, ctk)
		}
		for tHead := 0; tHead < len(tQueue); tHead++ {
			ctk := tQueue[tHead]
			for _, idx := range edgesByTargetCompTS[ctk] {
				totalWork++
				e := edges[idx]
				nextCTK := compTSScope{comp: ctk.comp, ts: e.editTS}
				if !taintedCompTS[nextCTK] {
					taintedCompTS[nextCTK] = true
					tQueue = append(tQueue, nextCTK)
				}
			}
		}
	}

	suspectByComp := make(map[authorKeyID][]int)
	suspectNodes := make(map[signalEditGraphNodeKey]bool)
	if len(taintedCompTS) > 0 {
		for idx, e := range edges {
			if edgeOverflowed[idx] || edgeWitnessCount[idx] >= 2 {
				continue
			}
			c := keyComp(e.accountID, e.remoteConvID, e.direction, e.authorKey)
			if taintedCompTS[compTSScope{comp: c, ts: e.targetTS}] {
				suspectByComp[c] = append(suspectByComp[c], idx)
				suspectNodes[signalEditGraphNodeKey{
					accountID:    e.accountID,
					remoteConvID: e.remoteConvID,
					direction:    e.direction,
					authorKey:    e.authorKey,
					ts:           e.targetTS,
				}] = true
			}
		}
	}

	if len(suspectByComp) > 0 {
		edgesByEditCompTS := make(map[compTSScope][]int)
		edgesByEditKey := make(map[signalEditGraphNodeKey][]int)
		type tsKeyPresence struct {
			first string
			multi bool
		}
		tsKeysPresent := make(map[compTSScope]tsKeyPresence)
		markTSKey := func(c authorKeyID, ts int64, ak string) {
			ctk := compTSScope{comp: c, ts: ts}
			p := tsKeysPresent[ctk]
			if p.first == "" {
				p.first = ak
				tsKeysPresent[ctk] = p
			} else if !p.multi && p.first != ak {
				p.multi = true
				tsKeysPresent[ctk] = p
			}
		}
		allSingleKeyNodes := make(map[signalEditGraphNodeKey]authorKeyID)
		for idx, e := range edges {
			c := keyComp(e.accountID, e.remoteConvID, e.direction, e.authorKey)
			if _, hasSuspects := suspectByComp[c]; !hasSuspects {
				continue
			}
			ctk := compTSScope{comp: c, ts: e.editTS}
			edgesByEditCompTS[ctk] = append(edgesByEditCompTS[ctk], idx)
			tk := signalEditGraphNodeKey{
				accountID:    e.accountID,
				remoteConvID: e.remoteConvID,
				direction:    e.direction,
				authorKey:    e.authorKey,
				ts:           e.targetTS,
			}
			ek := signalEditGraphNodeKey{
				accountID:    e.accountID,
				remoteConvID: e.remoteConvID,
				direction:    e.direction,
				authorKey:    e.authorKey,
				ts:           e.editTS,
			}
			edgesByEditKey[ek] = append(edgesByEditKey[ek], idx)
			markTSKey(c, e.targetTS, e.authorKey)
			markTSKey(c, e.editTS, e.authorKey)
			allSingleKeyNodes[tk] = c
			allSingleKeyNodes[ek] = c
		}
		for nk := range origSeeds {
			c := keyComp(nk.accountID, nk.remoteConvID, nk.direction, nk.authorKey)
			if _, hasSuspects := suspectByComp[c]; hasSuspects {
				markTSKey(c, nk.ts, nk.authorKey)
				allSingleKeyNodes[nk] = c
			}
		}

		// O(1) membership helper for origSeeds (builds a hash set lazily only
		// when a single (key, ts) has >4 colliding originals).
		origSeedSet := make(map[signalEditGraphNodeKey]map[int]bool)
		origOwnsSeed := func(k signalEditGraphNodeKey, o int) bool {
			lst := origSeeds[k]
			if len(lst) == 0 {
				return false
			}
			if len(lst) <= 4 {
				for _, x := range lst {
					if x == o {
						return true
					}
				}
				return false
			}
			m := origSeedSet[k]
			if m == nil {
				m = make(map[int]bool, len(lst))
				for _, x := range lst {
					m[x] = true
				}
				origSeedSet[k] = m
			}
			return m[o]
		}

		// Single reverse O(E) BFS from all suspect target timestamps to find
		// timestamps that can actually reach at least one suspect edge.
		// Originals outside this set were already completely propagated by
		// Phase 1 and cannot affect any suspect edge.
		canReachSuspectTS := make(map[compTSScope]bool)
		var revSuspectQ []compTSScope
		for comp, compSuspects := range suspectByComp {
			for _, sIdx := range compSuspects {
				ctk := compTSScope{comp: comp, ts: edges[sIdx].targetTS}
				if !canReachSuspectTS[ctk] {
					canReachSuspectTS[ctk] = true
					revSuspectQ = append(revSuspectQ, ctk)
				}
			}
		}
		for rHead := 0; rHead < len(revSuspectQ); rHead++ {
			ctk := revSuspectQ[rHead]
			totalWork++
			for _, eIdx := range edgesByEditCompTS[ctk] {
				totalWork++
				prevCTK := compTSScope{comp: ctk.comp, ts: edges[eIdx].targetTS}
				if !canReachSuspectTS[prevCTK] {
					canReachSuspectTS[prevCTK] = true
					revSuspectQ = append(revSuspectQ, prevCTK)
				}
			}
		}

		// Collect originals that have at least one outgoing edit edge AND can
		// reach a suspect timestamp in a suspect component, indexed by author key.
		compOrigTS := make(map[compTSScope]bool)
		activeOrigsByKey := make(map[authorKeyID][]int)
		for o, info := range allOrigs {
			if o < 0 || o >= len(msgAuthorKeys) || len(msgAuthorKeys[o]) == 0 {
				continue
			}
			c := keyComp(info.accountID, info.remoteConvID, info.direction, msgAuthorKeys[o][0])
			if _, hasSuspects := suspectByComp[c]; !hasSuspects {
				continue
			}
			compOrigTS[compTSScope{comp: c, ts: info.ts}] = true
			if !canReachSuspectTS[compTSScope{comp: c, ts: info.ts}] {
				continue
			}
			hasOutgoing := false
			for _, ak := range msgAuthorKeys[o] {
				nk := signalEditGraphNodeKey{
					accountID:    info.accountID,
					remoteConvID: info.remoteConvID,
					direction:    info.direction,
					authorKey:    ak,
					ts:           info.ts,
				}
				if origOwnsSeed(nk, o) && len(edgesByTarget[nk]) > 0 {
					hasOutgoing = true
					break
				}
			}
			if !hasOutgoing {
				continue
			}
			for _, ak := range msgAuthorKeys[o] {
				akID := authorKeyID{
					accountID:    info.accountID,
					remoteConvID: info.remoteConvID,
					direction:    info.direction,
					authorKey:    ak,
				}
				activeOrigsByKey[akID] = append(activeOrigsByKey[akID], o)
			}
		}

		// O(E) dead-end & dead-start peeling per single key: non-port nodes
		// (not in origSeeds, touched by only one author key in the component,
		// and not a suspect target) with 0 live outgoing or 0 live incoming
		// single-key edges can never lie on any path between ports. Peeling
		// them collapses branched terminal trees into compressible chains.
		isPortNode := func(c authorKeyID, nk signalEditGraphNodeKey) bool {
			if _, isOrig := origSeeds[nk]; isOrig {
				return true
			}
			if suspectNodes[nk] {
				return true
			}
			p := tsKeysPresent[compTSScope{comp: c, ts: nk.ts}]
			return p.multi
		}
		deadNode := make(map[signalEditGraphNodeKey]bool)
		liveOutDeg := make(map[signalEditGraphNodeKey]int, len(allSingleKeyNodes))
		liveInDeg := make(map[signalEditGraphNodeKey]int, len(allSingleKeyNodes))
		type peelItem struct {
			c  authorKeyID
			nk signalEditGraphNodeKey
		}
		var peelQ []peelItem
		for nk, c := range allSingleKeyNodes {
			od := len(edgesByTarget[nk])
			id := len(edgesByEditKey[nk])
			liveOutDeg[nk] = od
			liveInDeg[nk] = id
			if !isPortNode(c, nk) && (od == 0 || id == 0) {
				deadNode[nk] = true
				peelQ = append(peelQ, peelItem{c: c, nk: nk})
			}
		}
		for pHead := 0; pHead < len(peelQ); pHead++ {
			item := peelQ[pHead]
			totalWork++
			for _, eIdx := range edgesByEditKey[item.nk] {
				pk := item.nk
				pk.ts = edges[eIdx].targetTS
				if deadNode[pk] {
					continue
				}
				liveOutDeg[pk]--
				if !isPortNode(item.c, pk) && liveOutDeg[pk] == 0 {
					deadNode[pk] = true
					peelQ = append(peelQ, peelItem{c: item.c, nk: pk})
				}
			}
			for _, eIdx := range edgesByTarget[item.nk] {
				nxtk := item.nk
				nxtk.ts = edges[eIdx].editTS
				if deadNode[nxtk] {
					continue
				}
				liveInDeg[nxtk]--
				if !isPortNode(item.c, nxtk) && liveInDeg[nxtk] == 0 {
					deadNode[nxtk] = true
					peelQ = append(peelQ, peelItem{c: item.c, nk: nxtk})
				}
			}
		}

		// Materialize filtered live adjacency slices ONCE in O(E) after peeling
		// so degree selection, chain compression, bidirectional search, and
		// Tarjan SCC never rescan peeled dead edges.
		liveEdgesByTarget := make(map[signalEditGraphNodeKey][]int)
		liveEdgesByEditKey := make(map[signalEditGraphNodeKey][]int)
		liveEdgesByEditCompTS := make(map[compTSScope][]int)
		liveKeysAtCompTS := make(map[compTSScope]map[string]struct{})
		for idx, e := range edges {
			c := keyComp(e.accountID, e.remoteConvID, e.direction, e.authorKey)
			if _, hasSuspects := suspectByComp[c]; !hasSuspects {
				continue
			}
			tk := signalEditGraphNodeKey{
				accountID:    e.accountID,
				remoteConvID: e.remoteConvID,
				direction:    e.direction,
				authorKey:    e.authorKey,
				ts:           e.targetTS,
			}
			ek := signalEditGraphNodeKey{
				accountID:    e.accountID,
				remoteConvID: e.remoteConvID,
				direction:    e.direction,
				authorKey:    e.authorKey,
				ts:           e.editTS,
			}
			if deadNode[tk] || deadNode[ek] {
				continue
			}
			liveEdgesByTarget[tk] = append(liveEdgesByTarget[tk], idx)
			liveEdgesByEditKey[ek] = append(liveEdgesByEditKey[ek], idx)
			ectk := compTSScope{comp: c, ts: e.editTS}
			liveEdgesByEditCompTS[ectk] = append(liveEdgesByEditCompTS[ectk], idx)
			tctk := compTSScope{comp: c, ts: e.targetTS}
			if liveKeysAtCompTS[tctk] == nil {
				liveKeysAtCompTS[tctk] = make(map[string]struct{})
			}
			liveKeysAtCompTS[tctk][e.authorKey] = struct{}{}
			if liveKeysAtCompTS[ectk] == nil {
				liveKeysAtCompTS[ectk] = make(map[string]struct{})
			}
			liveKeysAtCompTS[ectk][e.authorKey] = struct{}{}
		}

		// Pure single-key chain compression over live (non-dead) edges:
		// contract maximal unbranched single-key internal chains so
		// bidirectional reachability crosses arbitrary-length shared chains in O(1).
		type chainPos struct {
			cid int
			pos int
		}
		chainNext := make(map[signalEditGraphNodeKey]int64)
		chainPrev := make(map[signalEditGraphNodeKey]int64)
		chainInfo := make(map[signalEditGraphNodeKey]chainPos)
		liveSinglePred := make(map[signalEditGraphNodeKey]int64)
		liveSingleSucc := make(map[signalEditGraphNodeKey]int64)
		isLivePureInternal := func(c authorKeyID, k signalEditGraphNodeKey) bool {
			if deadNode[k] {
				return false
			}
			if _, isOrig := origSeeds[k]; isOrig {
				return false
			}
			p := tsKeysPresent[compTSScope{comp: c, ts: k.ts}]
			if p.multi || p.first != k.authorKey {
				return false
			}
			inc := liveEdgesByEditKey[k]
			out := liveEdgesByTarget[k]
			if len(inc) != 1 || len(out) != 1 {
				return false
			}
			pTS := edges[inc[0]].targetTS
			nTS := edges[out[0]].editTS
			if pTS == k.ts || nTS == k.ts {
				return false
			}
			liveSinglePred[k] = pTS
			liveSingleSucc[k] = nTS
			return true
		}
		visitedChain := make(map[signalEditGraphNodeKey]bool)
		nextChainID := 1
		for k, c := range allSingleKeyNodes {
			if visitedChain[k] || !isLivePureInternal(c, k) {
				continue
			}
			cur := k
			seenWalk := map[int64]bool{cur.ts: true}
			var headTS int64
			for {
				prevTS := liveSinglePred[cur]
				prevKey := cur
				prevKey.ts = prevTS
				if seenWalk[prevTS] || !isLivePureInternal(c, prevKey) {
					headTS = prevTS
					break
				}
				seenWalk[prevTS] = true
				cur = prevKey
			}
			var nodes []signalEditGraphNodeKey
			seenFwd := make(map[int64]bool)
			for !seenFwd[cur.ts] && isLivePureInternal(c, cur) {
				seenFwd[cur.ts] = true
				visitedChain[cur] = true
				nodes = append(nodes, cur)
				cur.ts = liveSingleSucc[cur]
			}
			tailTS := cur.ts
			cid := nextChainID
			nextChainID++
			for pos, nk := range nodes {
				chainInfo[nk] = chainPos{cid: cid, pos: pos}
				chainNext[nk] = tailTS
				chainPrev[nk] = headTS
			}
		}

		// Backward pure-incoming single-key DAG/SCC boundary contraction across
		// the component (independent of outgoing multi-key exits): any
		// non-original timestamp whose live incoming edges ALL share one key k
		// belongs to V_pure(k). Using iterative Tarjan SCC in strictly O(N+E),
		// contract chains, shortcuts, diamonds, AND cycles inside V_pure(k)
		// directly to their exact boundary ports (up to maxPureBoundary ports)
		// so evalTarjan never re-traverses shared-key subgraphs per ACI.
		const maxPureBoundary = 16
		type bwdPureBoundaryEntry struct {
			key   string
			ports []int64
		}
		pureInKey := make(map[compTSScope]string)
		pureInPreds := make(map[compTSScope][]int64)
		for ctk, inc := range liveEdgesByEditCompTS {
			if compOrigTS[ctk] || len(inc) == 0 {
				continue
			}
			k0 := edges[inc[0]].authorKey
			sameKey := true
			for _, eIdx := range inc[1:] {
				if edges[eIdx].authorKey != k0 {
					sameKey = false
					break
				}
			}
			if !sameKey {
				continue
			}
			pureInKey[ctk] = k0
			var preds []int64
			if len(inc) == 1 {
				if p0 := edges[inc[0]].targetTS; p0 != ctk.ts {
					preds = []int64{p0}
				}
			} else {
				seenP := make(map[int64]bool, len(inc))
				for _, eIdx := range inc {
					p := edges[eIdx].targetTS
					if p != ctk.ts && !seenP[p] {
						seenP[p] = true
						preds = append(preds, p)
					}
				}
			}
			pureInPreds[ctk] = preds
		}
		bwdPureBoundary := make(map[compTSScope]bwdPureBoundaryEntry)
		bwdPureOverflow := make(map[compTSScope]bool)
		pIdxMap := make(map[compTSScope]int, len(pureInKey))
		pLowMap := make(map[compTSScope]int, len(pureInKey))
		pOnSCC := make(map[compTSScope]bool, len(pureInKey))
		var pSCCStack []compTSScope
		pNextIdx := 0
		type pureTarjanFrame struct {
			v        compTSScope
			pos      int
			hasChild bool
			child    compTSScope
		}
		for startV, k0 := range pureInKey {
			if _, seen := pIdxMap[startV]; seen {
				continue
			}
			pIdxMap[startV] = pNextIdx
			pLowMap[startV] = pNextIdx
			pNextIdx++
			pOnSCC[startV] = true
			pSCCStack = append(pSCCStack, startV)
			callStack := []pureTarjanFrame{{v: startV}}
			for len(callStack) > 0 {
				top := &callStack[len(callStack)-1]
				v := top.v
				if top.hasChild {
					ch := top.child
					top.hasChild = false
					if pOnSCC[ch] && pLowMap[ch] < pLowMap[v] {
						pLowMap[v] = pLowMap[ch]
					}
				}
				preds := pureInPreds[v]
				if top.pos >= len(preds) {
					callStack = callStack[:len(callStack)-1]
					if pLowMap[v] == pIdxMap[v] {
						var scc []compTSScope
						for {
							w := pSCCStack[len(pSCCStack)-1]
							pSCCStack = pSCCStack[:len(pSCCStack)-1]
							delete(pOnSCC, w)
							scc = append(scc, w)
							if w == v {
								break
							}
						}
						sccSet := make(map[int64]bool, len(scc))
						for _, w := range scc {
							sccSet[w.ts] = true
						}
						var ports []int64
						portSeen := make(map[int64]bool)
						ov := false
						for _, w := range scc {
							for _, pTS := range pureInPreds[w] {
								totalWork++
								if sccSet[pTS] {
									continue
								}
								pCTK := compTSScope{comp: v.comp, ts: pTS}
								if pureInKey[pCTK] == k0 {
									if bwdPureOverflow[pCTK] {
										ov = true
										break
									}
									for _, bTS := range bwdPureBoundary[pCTK].ports {
										if !portSeen[bTS] {
											portSeen[bTS] = true
											ports = append(ports, bTS)
											if len(ports) > maxPureBoundary {
												ov = true
												break
											}
										}
									}
									if ov {
										break
									}
								} else {
									if !portSeen[pTS] {
										portSeen[pTS] = true
										ports = append(ports, pTS)
										if len(ports) > maxPureBoundary {
											ov = true
											break
										}
									}
								}
							}
							if ov {
								break
							}
						}
						if ov {
							for _, w := range scc {
								bwdPureOverflow[w] = true
							}
						} else {
							entry := bwdPureBoundaryEntry{key: k0, ports: ports}
							for _, w := range scc {
								bwdPureBoundary[w] = entry
							}
						}
					}
					continue
				}
				pTS := preds[top.pos]
				top.pos++
				totalWork++
				pCTK := compTSScope{comp: v.comp, ts: pTS}
				if pureInKey[pCTK] != k0 {
					continue
				}
				if pIdx, seen := pIdxMap[pCTK]; !seen {
					pIdxMap[pCTK] = pNextIdx
					pLowMap[pCTK] = pNextIdx
					pNextIdx++
					pOnSCC[pCTK] = true
					pSCCStack = append(pSCCStack, pCTK)
					top.hasChild = true
					top.child = pCTK
					callStack = append(callStack, pureTarjanFrame{v: pCTK})
				} else if pOnSCC[pCTK] && pIdx < pLowMap[v] {
					pLowMap[v] = pIdx
				}
			}
		}

		// Lazy shared single-key backward reachability cache: when multiple
		// distinct originals query the same targetTS through a shared key k
		// (e.g., a diamond or cyclic shared-phone subgraph), materialize the
		// exact set of timestamps reaching targetTS via k-only edges ONCE so
		// all subsequent originals resolve in O(1).
		sharedBwdReach := make(map[signalEditGraphNodeKey]map[int64]bool)
		getOrBuildSharedBwd := func(skey signalEditGraphNodeKey) map[int64]bool {
			if reached, ok := sharedBwdReach[skey]; ok {
				return reached
			}
			reached := map[int64]bool{skey.ts: true}
			bq := []int64{skey.ts}
			for bHead := 0; bHead < len(bq); bHead++ {
				v := bq[bHead]
				vk := skey
				vk.ts = v
				if head, hasChain := chainPrev[vk]; hasChain {
					totalWork++
					if !reached[head] {
						reached[head] = true
						hk := skey
						hk.ts = head
						if _, isOrig := origSeeds[hk]; !isOrig {
							bq = append(bq, head)
						}
					}
					continue
				}
				for _, eIdx := range liveEdgesByEditKey[vk] {
					totalWork++
					pts := edges[eIdx].targetTS
					pk := skey
					pk.ts = pts
					if !reached[pts] {
						reached[pts] = true
						if _, isOrig := origSeeds[pk]; !isOrig {
							bq = append(bq, pts)
						}
					}
				}
			}
			sharedBwdReach[skey] = reached
			return reached
		}

		// Symmetric lazy shared single-key forward reachability cache at
		// convergence hubs: when distinct originals traverse a shared-key
		// subgraph toward distinct exit timestamps (which defeat exact-target
		// sharedBwdReach and mixed-key chain compression), materialize the
		// k-reachable set and sparse other-key exit timestamps ONCE.
		type sharedFwdEntry struct {
			reached      map[int64]bool
			exitsByOther map[string][]int64
		}
		sharedFwdReach := make(map[signalEditGraphNodeKey]*sharedFwdEntry)
		sharedFwdVisits := make(map[signalEditGraphNodeKey]int)
		sharedFwdCacheWork := make(map[authorKeyID]int)
		getOrBuildSharedFwd := func(comp authorKeyID, skey signalEditGraphNodeKey) *sharedFwdEntry {
			if entry, ok := sharedFwdReach[skey]; ok {
				return entry
			}
			cacheBudget := 16 * (compMsgs[comp] + compEdges[comp] + 1)
			if sharedFwdCacheWork[comp] > cacheBudget {
				return nil
			}
			reached := map[int64]bool{skey.ts: true}
			exitsByOther := make(map[string][]int64)
			recordExits := func(ts int64) {
				keysAt := liveKeysAtCompTS[compTSScope{comp: comp, ts: ts}]
				if len(keysAt) <= 1 {
					return
				}
				for k2 := range keysAt {
					if k2 == skey.authorKey {
						continue
					}
					sharedFwdCacheWork[comp]++
					exitsByOther[k2] = append(exitsByOther[k2], ts)
				}
			}
			recordExits(skey.ts)
			fq := []int64{skey.ts}
			for fHead := 0; fHead < len(fq); fHead++ {
				if sharedFwdCacheWork[comp] > cacheBudget {
					return nil
				}
				u := fq[fHead]
				uk := skey
				uk.ts = u
				if tail, hasChain := chainNext[uk]; hasChain {
					totalWork++
					sharedFwdCacheWork[comp]++
					if !reached[tail] {
						reached[tail] = true
						recordExits(tail)
						tk := skey
						tk.ts = tail
						if _, isOrig := origSeeds[tk]; !isOrig {
							fq = append(fq, tail)
						}
					}
					continue
				}
				for _, eIdx := range liveEdgesByTarget[uk] {
					totalWork++
					sharedFwdCacheWork[comp]++
					nxt := edges[eIdx].editTS
					if !reached[nxt] {
						reached[nxt] = true
						recordExits(nxt)
						nk := skey
						nk.ts = nxt
						if _, isOrig := origSeeds[nk]; !isOrig {
							fq = append(fq, nxt)
						}
					}
				}
			}
			entry := &sharedFwdEntry{reached: reached, exitsByOther: exitsByOther}
			sharedFwdReach[skey] = entry
			return entry
		}

		// Per-original positive reachability cache: timestamps proven reachable
		// from original o via >=1 valid edit edge.
		origReachYes := make(map[int]map[int64]bool)
		markOrigReach := func(o int, ts int64) {
			m := origReachYes[o]
			if m == nil {
				m = make(map[int64]bool)
				origReachYes[o] = m
			}
			m[ts] = true
		}
		targetQueryCount := make(map[compTSScope]int)

		// Bidirectional min-degree BFS with dead-end pruning, single-key chain
		// jumping, and lazy shared-key backward reachability caching.
		origReachesTarget := func(o int, acct, rconv string, dir MessageDirection, targetAK string, targetTS int64, comp authorKeyID) (bool, bool) {
			startKey := signalEditGraphNodeKey{
				accountID:    acct,
				remoteConvID: rconv,
				direction:    dir,
				authorKey:    targetAK,
				ts:           targetTS,
			}
			if _, isOrig := origSeeds[startKey]; isOrig {
				return origOwnsSeed(startKey, o), false
			}
			if origReachYes[o][targetTS] {
				return true, false
			}
			info := allOrigs[o]
			aks := msgAuthorKeys[o]
			mkKey := func(ak string, ts int64) signalEditGraphNodeKey {
				return signalEditGraphNodeKey{
					accountID:    acct,
					remoteConvID: rconv,
					direction:    dir,
					authorKey:    ak,
					ts:           ts,
				}
			}
			targetQueryCount[compTSScope{comp: comp, ts: targetTS}]++
			for _, k := range aks {
				if sbr := sharedBwdReach[mkKey(k, targetTS)]; sbr != nil && sbr[info.ts] && info.ts != targetTS && origOwnsSeed(mkKey(k, info.ts), o) {
					markOrigReach(o, targetTS)
					return true, false
				}
			}
			hitsSharedBwd := func(ts int64) bool {
				for _, k2 := range aks {
					if sbr := sharedBwdReach[mkKey(k2, targetTS)]; sbr != nil && sbr[ts] {
						if _, isOrig := origSeeds[mkKey(k2, ts)]; !isOrig {
							return true
						}
					}
				}
				return false
			}
			targetChain, targetOnChain := chainInfo[startKey]

			fwdVis := make(map[int64]bool)
			var fwdQ []int64
			for _, k := range aks {
				sk := mkKey(k, info.ts)
				if !origOwnsSeed(sk, o) {
					continue
				}
				for _, eIdx := range liveEdgesByTarget[sk] {
					totalWork++
					nxt := edges[eIdx].editTS
					nk := mkKey(k, nxt)
					if nxt == targetTS || hitsSharedBwd(nxt) {
						markOrigReach(o, targetTS)
						return true, false
					}
					if !fwdVis[nxt] {
						fwdVis[nxt] = true
						markOrigReach(o, nxt)
						fwdQ = append(fwdQ, nxt)
					}
					if tail, hasChain := chainNext[nk]; hasChain {
						if targetOnChain && k == targetAK {
							if cInfo := chainInfo[nk]; cInfo.cid == targetChain.cid && cInfo.pos <= targetChain.pos {
								markOrigReach(o, targetTS)
								return true, false
							}
						}
						if tail == targetTS || hitsSharedBwd(tail) {
							markOrigReach(o, targetTS)
							return true, false
						}
						if !fwdVis[tail] {
							fwdVis[tail] = true
							markOrigReach(o, tail)
							fwdQ = append(fwdQ, tail)
						}
					}
				}
			}
			if len(fwdQ) == 0 {
				return false, false
			}

			bwdVis := map[int64]bool{targetTS: true}
			bwdQ := []int64{targetTS}
			fwdDeg := func(u int64) int {
				d := 0
				for _, k := range aks {
					uk := mkKey(k, u)
					if _, isOrig := origSeeds[uk]; !isOrig {
						d += len(liveEdgesByTarget[uk])
					}
				}
				return d
			}
			bwdDeg := func(v int64) int {
				d := 0
				for _, k := range aks {
					d += len(liveEdgesByEditKey[mkKey(k, v)])
				}
				return d
			}

			budget := 64 * (compMsgs[comp] + compEdges[comp] + 1)
			work := 0
			builtShared := false
			fwdHead, bwdHead := 0, 0
			for fwdHead < len(fwdQ) && bwdHead < len(bwdQ) {
				if work > budget {
					return false, true
				}
				if !builtShared && work > 16 && targetQueryCount[compTSScope{comp: comp, ts: targetTS}] >= 2 {
					builtShared = true
					for _, k := range aks {
						akID := authorKeyID{accountID: acct, remoteConvID: rconv, direction: dir, authorKey: k}
						if len(activeOrigsByKey[akID]) <= 1 {
							continue
						}
						skey := mkKey(k, targetTS)
						if _, exists := sharedBwdReach[skey]; exists {
							continue
						}
						sbr := getOrBuildSharedBwd(skey)
						if sbr[info.ts] && info.ts != targetTS && origOwnsSeed(mkKey(k, info.ts), o) {
							markOrigReach(o, targetTS)
							return true, false
						}
						for fu := range fwdVis {
							if sbr[fu] {
								if _, isOrig := origSeeds[mkKey(k, fu)]; !isOrig {
									markOrigReach(o, targetTS)
									return true, false
								}
							}
						}
					}
				}
				if fwdDeg(fwdQ[fwdHead]) <= bwdDeg(bwdQ[bwdHead]) {
					u := fwdQ[fwdHead]
					fwdHead++
					for _, k := range aks {
						uk := mkKey(k, u)
						if _, isOrig := origSeeds[uk]; isOrig {
							continue
						}
						if tail, hasChain := chainNext[uk]; hasChain {
							work++
							totalWork++
							if targetOnChain && k == targetAK {
								if cInfo := chainInfo[uk]; cInfo.cid == targetChain.cid && cInfo.pos <= targetChain.pos {
									markOrigReach(o, targetTS)
									return true, false
								}
							}
							if bwdVis[tail] || hitsSharedBwd(tail) {
								markOrigReach(o, targetTS)
								return true, false
							}
							if !fwdVis[tail] {
								fwdVis[tail] = true
								markOrigReach(o, tail)
								fwdQ = append(fwdQ, tail)
							}
							continue
						}
						akID := authorKeyID{accountID: acct, remoteConvID: rconv, direction: dir, authorKey: k}
						if len(activeOrigsByKey[akID]) > 1 && len(liveEdgesByEditCompTS[compTSScope{comp: comp, ts: u}]) >= 2 && len(liveEdgesByTarget[uk]) > 0 {
							sfr := sharedFwdReach[uk]
							if sfr == nil {
								sharedFwdVisits[uk]++
								if sharedFwdVisits[uk] >= 2 {
									sfr = getOrBuildSharedFwd(comp, uk)
								}
							}
							if sfr != nil {
								work++
								totalWork++
								if sfr.reached[targetTS] {
									markOrigReach(o, targetTS)
									return true, false
								}
								if len(bwdVis) <= len(sfr.reached) {
									for bv := range bwdVis {
										if sfr.reached[bv] {
											markOrigReach(o, targetTS)
											return true, false
										}
									}
								} else {
									for rv := range sfr.reached {
										if bwdVis[rv] {
											markOrigReach(o, targetTS)
											return true, false
										}
									}
								}
								for _, k2 := range aks {
									if k2 == k {
										continue
									}
									for _, ex := range sfr.exitsByOther[k2] {
										if !fwdVis[ex] {
											fwdVis[ex] = true
											markOrigReach(o, ex)
											fwdQ = append(fwdQ, ex)
										}
									}
								}
								continue
							}
						}
						for _, eIdx := range liveEdgesByTarget[uk] {
							work++
							totalWork++
							if work > budget {
								return false, true
							}
							nxt := edges[eIdx].editTS
							nk := mkKey(k, nxt)
							if bwdVis[nxt] || hitsSharedBwd(nxt) {
								markOrigReach(o, targetTS)
								return true, false
							}
							if !fwdVis[nxt] {
								fwdVis[nxt] = true
								markOrigReach(o, nxt)
								fwdQ = append(fwdQ, nxt)
							}
							if tail, hasChain := chainNext[nk]; hasChain {
								if targetOnChain && k == targetAK {
									if cInfo := chainInfo[nk]; cInfo.cid == targetChain.cid && cInfo.pos <= targetChain.pos {
										markOrigReach(o, targetTS)
										return true, false
									}
								}
								if bwdVis[tail] || hitsSharedBwd(tail) {
									markOrigReach(o, targetTS)
									return true, false
								}
								if !fwdVis[tail] {
									fwdVis[tail] = true
									markOrigReach(o, tail)
									fwdQ = append(fwdQ, tail)
								}
							}
						}
					}
				} else {
					v := bwdQ[bwdHead]
					bwdHead++
					for _, k := range aks {
						vk := mkKey(k, v)
						if head, hasChain := chainPrev[vk]; hasChain {
							work++
							totalWork++
							hk := mkKey(k, head)
							if _, isOrig := origSeeds[hk]; isOrig {
								if origOwnsSeed(hk, o) {
									markOrigReach(o, targetTS)
									return true, false
								}
								continue
							}
							if fwdVis[head] || origReachYes[o][head] {
								markOrigReach(o, targetTS)
								return true, false
							}
							if !bwdVis[head] {
								bwdVis[head] = true
								bwdQ = append(bwdQ, head)
							}
							continue
						}
						for _, eIdx := range liveEdgesByEditKey[vk] {
							work++
							totalWork++
							if work > budget {
								return false, true
							}
							prev := edges[eIdx].targetTS
							pk := mkKey(k, prev)
							if _, isOrig := origSeeds[pk]; isOrig {
								if origOwnsSeed(pk, o) {
									markOrigReach(o, targetTS)
									return true, false
								}
								continue
							}
							if fwdVis[prev] || origReachYes[o][prev] {
								markOrigReach(o, targetTS)
								return true, false
							}
							if !bwdVis[prev] {
								bwdVis[prev] = true
								bwdQ = append(bwdQ, prev)
							}
							if head, hasChain := chainPrev[pk]; hasChain {
								hk := mkKey(k, head)
								if _, isOrig := origSeeds[hk]; isOrig {
									if origOwnsSeed(hk, o) {
										markOrigReach(o, targetTS)
										return true, false
									}
								} else if fwdVis[head] || origReachYes[o][head] {
									markOrigReach(o, targetTS)
									return true, false
								} else if !bwdVis[head] {
									bwdVis[head] = true
									bwdQ = append(bwdQ, head)
								}
							}
						}
					}
				}
			}
			return false, false
		}

		type backState struct {
			ts   int64
			req1 string
			req2 string
		}
		type backResult struct {
			owners [2]int
			count  int
			ambig  bool
		}
		addBackOwner := func(r *backResult, o int) {
			if r.ambig {
				return
			}
			if (r.count >= 1 && r.owners[0] == o) || (r.count >= 2 && r.owners[1] == o) {
				return
			}
			if r.count < 2 {
				r.owners[r.count] = o
				r.count++
				if r.count >= 2 {
					r.ambig = true
				}
			} else {
				r.ambig = true
			}
		}
		mergeBackResult := func(dst *backResult, src backResult) {
			if dst.ambig {
				return
			}
			if src.ambig {
				dst.ambig = true
				return
			}
			for i := 0; i < src.count; i++ {
				addBackOwner(dst, src.owners[i])
				if dst.ambig {
					return
				}
			}
		}

		// Zero-copy cursor over live predecessor slices and O(1) pure-incoming
		// boundary jumps (no slice copying).
		type predCursor struct {
			mode      uint8 // 0: two keys (req1, req2); 1: req1 + pairNeighbors; 2: compList filtered; 3: bwdPureBoundary ports; 4: exhausted
			acct      string
			rconv     string
			dir       MessageDirection
			st        backState
			nbrs      []string
			compList  []int
			curSlice  []int
			jumpKey   string
			jumpPorts []int64
			listIdx   int // -1 before req1, 0..len(nbrs)-1 for mode 1; 0/1 for mode 0
			elemIdx   int
		}
		initPredCursor := func(comp authorKeyID, acct, rconv string, dir MessageDirection, st backState) predCursor {
			cur := predCursor{
				acct:  acct,
				rconv: rconv,
				dir:   dir,
				st:    st,
			}
			if boundary, ok := bwdPureBoundary[compTSScope{comp: comp, ts: st.ts}]; ok {
				allowed := false
				if st.req2 != "" {
					allowed = boundary.key == st.req1 || boundary.key == st.req2
				} else if boundary.key == st.req1 {
					allowed = true
				} else {
					a, b := st.req1, boundary.key
					if b < a {
						a, b = b, a
					}
					allowed = pairExists[pairScope{
						accountID: acct, remoteConvID: rconv, direction: dir, k1: a, k2: b,
					}]
				}
				if !allowed || len(boundary.ports) == 0 {
					cur.mode = 4
					return cur
				}
				cur.mode = 3
				cur.jumpKey = boundary.key
				cur.jumpPorts = boundary.ports
				return cur
			}
			if st.req2 != "" {
				cur.mode = 0
				cur.curSlice = liveEdgesByEditKey[signalEditGraphNodeKey{
					accountID: acct, remoteConvID: rconv, direction: dir, authorKey: st.req1, ts: st.ts,
				}]
				cur.listIdx = 0
				return cur
			}
			akID := authorKeyID{accountID: acct, remoteConvID: rconv, direction: dir, authorKey: st.req1}
			nbrs := pairNeighbors[akID]
			compList := liveEdgesByEditCompTS[compTSScope{comp: comp, ts: st.ts}]
			if 1+len(nbrs) <= len(compList) {
				cur.mode = 1
				cur.nbrs = nbrs
				cur.curSlice = liveEdgesByEditKey[signalEditGraphNodeKey{
					accountID: acct, remoteConvID: rconv, direction: dir, authorKey: st.req1, ts: st.ts,
				}]
				cur.listIdx = -1
				return cur
			}
			cur.mode = 2
			cur.compList = compList
			return cur
		}
		nextPred := func(c *predCursor, compWork, localWork *int, compBudget, localMinBudget int) (string, int64, bool, bool) {
			for {
				switch c.mode {
				case 4:
					return "", 0, false, false
				case 3:
					if c.elemIdx >= len(c.jumpPorts) {
						return "", 0, false, false
					}
					portTS := c.jumpPorts[c.elemIdx]
					c.elemIdx++
					*compWork++
					*localWork++
					totalWork++
					if *compWork > compBudget && *localWork > localMinBudget {
						return "", 0, false, true
					}
					return c.jumpKey, portTS, true, false
				case 0:
					if c.elemIdx < len(c.curSlice) {
						pe := edges[c.curSlice[c.elemIdx]]
						c.elemIdx++
						*compWork++
						*localWork++
						totalWork++
						if *compWork > compBudget && *localWork > localMinBudget {
							return "", 0, false, true
						}
						return pe.authorKey, pe.targetTS, true, false
					}
					if c.listIdx == 0 {
						c.listIdx = 1
						c.elemIdx = 0
						c.curSlice = liveEdgesByEditKey[signalEditGraphNodeKey{
							accountID: c.acct, remoteConvID: c.rconv, direction: c.dir, authorKey: c.st.req2, ts: c.st.ts,
						}]
						continue
					}
					return "", 0, false, false
				case 1:
					if c.elemIdx < len(c.curSlice) {
						pe := edges[c.curSlice[c.elemIdx]]
						c.elemIdx++
						*compWork++
						*localWork++
						totalWork++
						if *compWork > compBudget && *localWork > localMinBudget {
							return "", 0, false, true
						}
						return pe.authorKey, pe.targetTS, true, false
					}
					c.listIdx++
					if c.listIdx >= len(c.nbrs) {
						return "", 0, false, false
					}
					*compWork++
					*localWork++
					totalWork++
					if *compWork > compBudget && *localWork > localMinBudget {
						return "", 0, false, true
					}
					c.elemIdx = 0
					c.curSlice = liveEdgesByEditKey[signalEditGraphNodeKey{
						accountID: c.acct, remoteConvID: c.rconv, direction: c.dir, authorKey: c.nbrs[c.listIdx], ts: c.st.ts,
					}]
				case 2:
					if c.elemIdx >= len(c.compList) {
						return "", 0, false, false
					}
					pe := edges[c.compList[c.elemIdx]]
					c.elemIdx++
					*compWork++
					*localWork++
					totalWork++
					if *compWork > compBudget && *localWork > localMinBudget {
						return "", 0, false, true
					}
					pak := pe.authorKey
					if pak == c.st.req1 {
						return pak, pe.targetTS, true, false
					}
					a, b := c.st.req1, pak
					if b < a {
						a, b = b, a
					}
					if pairExists[pairScope{
						accountID: c.acct, remoteConvID: c.rconv, direction: c.dir, k1: a, k2: b,
					}] {
						return pak, pe.targetTS, true, false
					}
				}
			}
		}

		for comp, compSuspects := range suspectByComp {
			const maxDirectOrigCandidates = 8
			var lowSuspects, highSuspects []int
			for _, sIdx := range compSuspects {
				se := edges[sIdx]
				startKey := signalEditGraphNodeKey{
					accountID:    se.accountID,
					remoteConvID: se.remoteConvID,
					direction:    se.direction,
					authorKey:    se.authorKey,
					ts:           se.targetTS,
				}
				if origOverflow[startKey] || len(origSeeds[startKey]) > 2 {
					edgeOverflowed[sIdx] = true
					continue
				}
				if _, isOrig := origSeeds[startKey]; isOrig {
					var res backResult
					for _, o := range origsByKeyTS[startKey] {
						addBackOwner(&res, o)
					}
					if res.ambig {
						edgeOverflowed[sIdx] = true
					} else if res.count == 1 {
						edgeWitnesses[sIdx][0] = res.owners[0]
						edgeWitnessCount[sIdx] = 1
					}
					continue
				}
				akID := authorKeyID{
					accountID:    se.accountID,
					remoteConvID: se.remoteConvID,
					direction:    se.direction,
					authorKey:    se.authorKey,
				}
				cands := activeOrigsByKey[akID]
				if len(cands) == 0 {
					continue
				}
				if len(cands) <= maxDirectOrigCandidates {
					lowSuspects = append(lowSuspects, sIdx)
				} else {
					highSuspects = append(highSuspects, sIdx)
				}
			}

			// Sort low-candidate suspects by targetTS ascending so positive
			// reachability along chains caches in O(1) per subsequent edit.
			sort.Slice(lowSuspects, func(i, j int) bool {
				return edges[lowSuspects[i]].targetTS < edges[lowSuspects[j]].targetTS
			})
			for _, sIdx := range lowSuspects {
				se := edges[sIdx]
				akID := authorKeyID{
					accountID:    se.accountID,
					remoteConvID: se.remoteConvID,
					direction:    se.direction,
					authorKey:    se.authorKey,
				}
				cands := activeOrigsByKey[akID]
				var res backResult
				abortedAny := false
				for _, o := range cands {
					hit, aborted := origReachesTarget(o, se.accountID, se.remoteConvID, se.direction, se.authorKey, se.targetTS, comp)
					if aborted {
						abortedAny = true
						break
					}
					if hit {
						addBackOwner(&res, o)
						if res.ambig {
							break
						}
					}
				}
				if abortedAny || res.ambig {
					edgeOverflowed[sIdx] = true
				} else if res.count == 1 {
					edgeWitnesses[sIdx][0] = res.owners[0]
					edgeWitnessCount[sIdx] = 1
				}
			}

			if len(highSuspects) == 0 {
				continue
			}

			compBudget := 64 * (compMsgs[comp] + compEdges[comp] + 1)
			const localMinBudget = 64
			compWork := 0
			memo := make(map[backState]backResult)

			// Iterative Tarjan SCC condensation over backState: memoizes every
			// acyclic state AND every strongly connected cycle exactly in one
			// pass, so unrelated non-increasing edges elsewhere in the component
			// never disable memoization.
			type tarjanFrame struct {
				st         backState
				cursor     predCursor
				hasChild   bool
				childState backState
			}
			evalTarjan := func(acct, rconv string, dir MessageDirection, root backState) (backResult, bool) {
				if cached, ok := memo[root]; ok {
					return cached, false
				}
				localWork := 0
				nextIdx := 0
				idxMap := map[backState]int{root: 0}
				lowMap := map[backState]int{root: 0}
				nextIdx = 1
				onSCC := map[backState]bool{root: true}
				sccStack := []backState{root}
				accMap := map[backState]backResult{root: {}}
				callStack := []tarjanFrame{{
					st:     root,
					cursor: initPredCursor(comp, acct, rconv, dir, root),
				}}

				for len(callStack) > 0 {
					top := &callStack[len(callStack)-1]
					st := top.st
					if top.hasChild {
						ch := top.childState
						top.hasChild = false
						acc := accMap[st]
						if cached, ok := memo[ch]; ok {
							mergeBackResult(&acc, cached)
						} else {
							if lowMap[ch] < lowMap[st] {
								lowMap[st] = lowMap[ch]
							}
							mergeBackResult(&acc, accMap[ch])
						}
						accMap[st] = acc
					}

					// Short-circuit a high-fan-in state once ambiguity is proven
					// and it has no open back-edge into a strict ancestor SCC.
					if accMap[st].ambig && lowMap[st] == idxMap[st] {
						callStack = callStack[:len(callStack)-1]
						ambigRes := backResult{ambig: true}
						for {
							w := sccStack[len(sccStack)-1]
							sccStack = sccStack[:len(sccStack)-1]
							delete(onSCC, w)
							memo[w] = ambigRes
							if w == st {
								break
							}
						}
						continue
					}

					pak, prevTS, hasNext, aborted := nextPred(&top.cursor, &compWork, &localWork, compBudget, localMinBudget)
					if aborted {
						return backResult{}, true
					}
					if !hasNext {
						callStack = callStack[:len(callStack)-1]
						if lowMap[st] == idxMap[st] {
							var sccNodes []backState
							var sccAcc backResult
							for {
								w := sccStack[len(sccStack)-1]
								sccStack = sccStack[:len(sccStack)-1]
								delete(onSCC, w)
								sccNodes = append(sccNodes, w)
								mergeBackResult(&sccAcc, accMap[w])
								if w == st {
									break
								}
							}
							for _, w := range sccNodes {
								memo[w] = sccAcc
							}
						}
						continue
					}

					nr1, nr2 := st.req1, st.req2
					if nr2 == "" && pak != nr1 {
						a, b := nr1, pak
						if b < a {
							a, b = b, a
						}
						nr1, nr2 = a, b
					}
					acc := accMap[st]
					if nr2 == "" {
						nk := signalEditGraphNodeKey{
							accountID:    acct,
							remoteConvID: rconv,
							direction:    dir,
							authorKey:    nr1,
							ts:           prevTS,
						}
						if origOverflow[nk] || len(origSeeds[nk]) > 2 {
							acc.ambig = true
						} else {
							for _, o := range origsByKeyTS[nk] {
								addBackOwner(&acc, o)
								if acc.ambig {
									break
								}
							}
						}
					} else {
						ptk := pairTSScope{
							accountID:    acct,
							remoteConvID: rconv,
							direction:    dir,
							k1:           nr1,
							k2:           nr2,
							ts:           prevTS,
						}
						for _, o := range origsByPairTS[ptk] {
							addBackOwner(&acc, o)
							if acc.ambig {
								break
							}
						}
					}
					accMap[st] = acc
					if acc.ambig && lowMap[st] == idxMap[st] {
						continue
					}

					peStartKey := signalEditGraphNodeKey{
						accountID:    acct,
						remoteConvID: rconv,
						direction:    dir,
						authorKey:    pak,
						ts:           prevTS,
					}
					if _, isOrig := origSeeds[peStartKey]; !isOrig {
						child := backState{ts: prevTS, req1: nr1, req2: nr2}
						if cached, ok := memo[child]; ok {
							mergeBackResult(&acc, cached)
							accMap[st] = acc
						} else if onSCC[child] {
							if idxMap[child] < lowMap[st] {
								lowMap[st] = idxMap[child]
							}
						} else {
							idxMap[child] = nextIdx
							lowMap[child] = nextIdx
							nextIdx++
							sccStack = append(sccStack, child)
							onSCC[child] = true
							accMap[child] = backResult{}
							top.hasChild = true
							top.childState = child
							callStack = append(callStack, tarjanFrame{
								st:     child,
								cursor: initPredCursor(comp, acct, rconv, dir, child),
							})
						}
					}
				}
				return memo[root], false
			}

			for _, sIdx := range highSuspects {
				se := edges[sIdx]
				initState := backState{ts: se.targetTS, req1: se.authorKey, req2: ""}
				res, aborted := evalTarjan(se.accountID, se.remoteConvID, se.direction, initState)
				if aborted || res.ambig {
					edgeOverflowed[sIdx] = true
				} else if res.count == 1 {
					edgeWitnesses[sIdx][0] = res.owners[0]
					edgeWitnessCount[sIdx] = 1
				}
			}
		}
	}

	edgeOwner := make([]int, len(edges))
	for i := range edges {
		if edgeOverflowed[i] || edgeWitnessCount[i] >= 2 {
			edgeOwner[i] = ambiguousOwner
		} else if edgeWitnessCount[i] == 1 {
			edgeOwner[i] = edgeWitnesses[i][0]
		} else {
			edgeOwner[i] = -1
		}
	}
	return edgeOwner, totalWork
}
