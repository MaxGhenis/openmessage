package db

import (
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender
// and timestamp, best first: most reactions, then longest body, then lowest
// message_id. Before v0.2.9 the Signal message_id hash included the body, so
// one message could be stored twice; (conversation, sender, timestamp) is its
// true identity. Rows carrying only a receive-time marker ("received:") do not
// have a verified sent timestamp and must never participate in sent-time dedupe.
const signalDuplicateRanks = `
	SELECT
		message_id,
		ROW_NUMBER() OVER (
			PARTITION BY conversation_id, sender_number, timestamp_ms
			ORDER BY length(reactions) DESC, length(body) DESC, message_id ASC
		) AS rn
	FROM messages
	WHERE source_platform = 'signal'
		AND timestamp_ms > 0
		AND source_id NOT LIKE 'received:%'
		AND message_id NOT LIKE 'signal:received:%'`

// dedupeSignalMessages keeps the best-ranked row of each group of Signal rows
// that share a conversation, sender and timestamp, and deletes the rest with
// their search index entries. With nothing to delete, which is the usual case,
// it only reads: the Signal Desktop importer skips any message this would
// delete (see SignalDuplicateWouldBeDropped).
func (s *Store) dedupeSignalMessages() error {
	const duplicates = `message_id IN (SELECT message_id FROM (` + signalDuplicateRanks + `) WHERE rn > 1)`
	// Reads idx_messages_signal_identity in group order; ranking the rows, as
	// the delete below does, would sort every Signal message on every open.
	var found bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal'
				AND timestamp_ms > 0
				AND source_id NOT LIKE 'received:%'
				AND message_id NOT LIKE 'signal:received:%'
			GROUP BY conversation_id, sender_number, timestamp_ms
			HAVING count(*) > 1
		)`).Scan(&found); err != nil {
		return err
	}
	if !found {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.deleteMessages(tx, duplicates); err != nil {
		return err
	}
	return tx.Commit()
}

// SignalDuplicateWouldBeDropped reports whether a new row for m would lose to
// a stored row in dedupeSignalMessages, which would delete it at the next
// store open. Callers check it before inserting a message under an ID the
// store doesn't hold yet. It compares lengths in SQL, as the ranking does, so
// both count characters the same way.
//
// The store still holds some Signal messages under IDs from before v0.2.9,
// whose hash included the body. The importer derives another ID for each, and
// when the stored row ranks first (often only on the message_id tie-break),
// the cleanup deletes the imported copy. Skipping such a copy keeps every
// periodic full rescan from inserting rows that the next store open deletes
// again.
func (s *Store) SignalDuplicateWouldBeDropped(m *Message) (bool, error) {
	return signalDuplicateWouldBeDroppedQuery(s.db, m)
}

func signalDuplicateWouldBeDroppedQuery(q messageQueryRower, m *Message) (bool, error) {
	if m.SourcePlatform != "signal" || m.TimestampMS <= 0 ||
		strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") ||
		strings.HasPrefix(strings.TrimSpace(m.MessageID), "signal:received:") {
		return false, nil
	}
	var dropped bool
	err := q.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal'
				AND source_id NOT LIKE 'received:%'
				AND message_id NOT LIKE 'signal:received:%'
				AND conversation_id = ? AND sender_number = ? AND timestamp_ms = ?
				AND message_id != ?
				AND (length(reactions) > length(?)
					OR (length(reactions) = length(?)
						AND (length(body) > length(?)
							OR (length(body) = length(?) AND message_id < ?))))
		)`,
		m.ConversationID, m.SenderNumber, m.TimestampMS,
		m.MessageID,
		m.Reactions, m.Reactions,
		m.Body, m.Body, m.MessageID,
	).Scan(&dropped)
	return dropped, err
}

func parseSignalTimestampMessageID(messageID string) (int64, bool) {
	if !strings.HasPrefix(messageID, "signal:") {
		return 0, false
	}
	raw := strings.TrimPrefix(messageID, "signal:")
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ts <= 0 {
		return 0, false
	}
	return ts, true
}

func signalLocalOutgoingMessageID(conversationID string, timestampMS int64) string {
	sum := sha1.Sum([]byte(strings.Join([]string{
		strings.TrimSpace(conversationID),
		"me",
		strconv.FormatInt(timestampMS, 10),
	}, "\x1f")))
	return "signal:local:" + hex.EncodeToString(sum[:])
}

// SignalReactionState records provenance for one actor's reaction on a Signal
// message so Desktop re-imports merge updates without clobbering live reactions
// or resurrecting live removals.
type SignalReactionState struct {
	Source      string `json:"source"` // "live" or "desktop"
	Emoji       string `json:"emoji"`  // "" marks a live removal tombstone
	UpdatedAtMS int64  `json:"updated_at_ms,omitempty"`
}

// SignalSyncState holds per-message Signal edit and reaction provenance stored
// alongside messages in signal_sync_state.
type SignalSyncState struct {
	MessageID      string
	LiveEditedAtMS int64
	EditCount      int
	Reactions      map[string]SignalReactionState
}

// NormalizeSignalReactionActorKey canonicalizes a reaction actor address so
// live and Signal Desktop reaction state map to the same map key.
func NormalizeSignalReactionActorKey(actor string) string {
	return strings.ToLower(strings.TrimSpace(actor))
}

func cloneSignalSyncState(st *SignalSyncState, messageID string) *SignalSyncState {
	out := &SignalSyncState{
		MessageID: messageID,
		Reactions: map[string]SignalReactionState{},
	}
	if st == nil {
		return out
	}
	out.LiveEditedAtMS = st.LiveEditedAtMS
	out.EditCount = st.EditCount
	for k, v := range st.Reactions {
		out.Reactions[k] = v
	}
	return out
}

func mergeSignalSyncStates(base, extra *SignalSyncState, targetID string) *SignalSyncState {
	out := cloneSignalSyncState(base, targetID)
	if extra == nil {
		return out
	}
	if extra.LiveEditedAtMS > out.LiveEditedAtMS {
		out.LiveEditedAtMS = extra.LiveEditedAtMS
	}
	if extra.EditCount > out.EditCount {
		out.EditCount = extra.EditCount
	}
	for actorKey, extraMeta := range extra.Reactions {
		curMeta, ok := out.Reactions[actorKey]
		if !ok {
			out.Reactions[actorKey] = extraMeta
			continue
		}
		if extraMeta.UpdatedAtMS > curMeta.UpdatedAtMS ||
			(extraMeta.UpdatedAtMS == curMeta.UpdatedAtMS && extraMeta.Source == "live" && curMeta.Source != "live") {
			out.Reactions[actorKey] = extraMeta
		}
	}
	return out
}

func signalSyncStateEqual(a, b *SignalSyncState) bool {
	if a == nil && b == nil {
		return true
	}
	ca := cloneSignalSyncState(a, "")
	cb := cloneSignalSyncState(b, "")
	if ca.LiveEditedAtMS != cb.LiveEditedAtMS || ca.EditCount != cb.EditCount || len(ca.Reactions) != len(cb.Reactions) {
		return false
	}
	for k, va := range ca.Reactions {
		if vb, ok := cb.Reactions[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func getSignalSyncStateTx(q messageQueryRower, messageID string) (*SignalSyncState, error) {
	st := &SignalSyncState{
		MessageID: messageID,
		Reactions: map[string]SignalReactionState{},
	}
	if strings.TrimSpace(messageID) == "" {
		return st, nil
	}
	var raw string
	err := q.QueryRow(`
		SELECT live_edited_at_ms, edit_count, reaction_state
		FROM signal_sync_state
		WHERE message_id = ?
	`, messageID).Scan(&st.LiveEditedAtMS, &st.EditCount, &raw)
	if err != nil {
		if err == sql.ErrNoRows {
			return st, nil
		}
		return nil, err
	}
	if trimmed := strings.TrimSpace(raw); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &st.Reactions); err != nil {
			st.Reactions = map[string]SignalReactionState{}
		}
	}
	if st.Reactions == nil {
		st.Reactions = map[string]SignalReactionState{}
	}
	return st, nil
}

func upsertSignalSyncStateTx(q messageExecer, st *SignalSyncState) error {
	if st == nil || strings.TrimSpace(st.MessageID) == "" {
		return nil
	}
	if st.LiveEditedAtMS == 0 && st.EditCount == 0 && len(st.Reactions) == 0 {
		_, err := q.Exec(`DELETE FROM signal_sync_state WHERE message_id = ?`, st.MessageID)
		return err
	}
	reactions := st.Reactions
	if reactions == nil {
		reactions = map[string]SignalReactionState{}
	}
	raw, err := json.Marshal(reactions)
	if err != nil {
		return err
	}
	_, err = q.Exec(`
		INSERT INTO signal_sync_state (message_id, live_edited_at_ms, edit_count, reaction_state)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			live_edited_at_ms = excluded.live_edited_at_ms,
			edit_count = excluded.edit_count,
			reaction_state = excluded.reaction_state
	`, st.MessageID, st.LiveEditedAtMS, st.EditCount, string(raw))
	return err
}

func retargetSignalMessageReferencesTx(tx *sql.Tx, fromID, toID string) error {
	fromID = strings.TrimSpace(fromID)
	toID = strings.TrimSpace(toID)
	if fromID == "" || toID == "" || fromID == toID {
		return nil
	}
	for _, stmt := range []string{
		`UPDATE messages SET reply_to_id = ? WHERE reply_to_id = ?`,
		`UPDATE scheduled_messages SET reply_to_id = ? WHERE reply_to_id = ?`,
		`UPDATE scheduled_messages SET sent_message_id = ? WHERE sent_message_id = ?`,
		`UPDATE outgoing_send_keys SET message_id = ? WHERE message_id = ?`,
	} {
		if _, err := tx.Exec(stmt, toID, fromID); err != nil {
			return err
		}
	}
	fromState, err := getSignalSyncStateTx(tx, fromID)
	if err != nil {
		return err
	}
	if fromState.LiveEditedAtMS != 0 || fromState.EditCount != 0 || len(fromState.Reactions) > 0 {
		toState, err := getSignalSyncStateTx(tx, toID)
		if err != nil {
			return err
		}
		merged := mergeSignalSyncStates(toState, fromState, toID)
		if err := upsertSignalSyncStateTx(tx, merged); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM signal_sync_state WHERE message_id = ?`, fromID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) foldLocalSignalIntoCanonicalTx(tx *sql.Tx, canonical *Message, sentTS int64) error {
	localID := signalLocalOutgoingMessageID(canonical.ConversationID, sentTS)
	existingLocal, err := getMessageByIDQuery(tx, localID)
	if err != nil || existingLocal == nil || strings.HasPrefix(strings.TrimSpace(existingLocal.SourceID), "received:") {
		return err
	}
	if strings.TrimSpace(canonical.SenderName) == "" {
		canonical.SenderName = existingLocal.SenderName
	}
	if strings.TrimSpace(canonical.SenderNumber) == "" {
		canonical.SenderNumber = existingLocal.SenderNumber
	}
	if strings.TrimSpace(canonical.Body) == "" {
		canonical.Body = existingLocal.Body
	}
	if canonical.TimestampMS != sentTS && existingLocal.TimestampMS == sentTS {
		canonical.TimestampMS = sentTS
	}
	if existingLocal.MentionsMe {
		canonical.MentionsMe = true
	}
	if strings.TrimSpace(canonical.MediaID) == "" {
		canonical.MediaID = existingLocal.MediaID
		canonical.MimeType = existingLocal.MimeType
		canonical.DecryptionKey = existingLocal.DecryptionKey
	}
	if strings.TrimSpace(canonical.Reactions) == "" {
		canonical.Reactions = existingLocal.Reactions
	}
	if strings.TrimSpace(canonical.ReplyToID) == "" {
		canonical.ReplyToID = existingLocal.ReplyToID
	}
	if err := retargetSignalMessageReferencesTx(tx, localID, canonical.MessageID); err != nil {
		return err
	}
	if _, err := s.deleteMessages(tx, "message_id = ?", localID); err != nil {
		return err
	}
	return nil
}

// UpdateSignalEditedMessage persists an edited Signal message atomically with
// its incremented edit provenance so lagging Desktop imports cannot revert an
// edit cycle (e.g. A -> B -> A).
func (s *Store) UpdateSignalEditedMessage(m *Message, editedAtMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return err
	}
	st, err := getSignalSyncStateTx(tx, m.MessageID)
	if err != nil {
		return err
	}
	st.EditCount++
	if editedAtMS > st.LiveEditedAtMS {
		st.LiveEditedAtMS = editedAtMS
	}
	if err := upsertSignalSyncStateTx(tx, st); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateSignalMessageReactions updates stored reactions for messageID and
// records the acting user's live reaction state (or empty removal tombstone)
// inside the same SQLite write transaction.
func (s *Store) UpdateSignalMessageReactions(messageID, reactions, actorID, storedEmoji string, updatedAtMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, reactions, messageID); err != nil {
		return err
	}
	if actorKey := NormalizeSignalReactionActorKey(actorID); actorKey != "" {
		st, err := getSignalSyncStateTx(tx, messageID)
		if err != nil {
			return err
		}
		st.Reactions[actorKey] = SignalReactionState{
			Source:      "live",
			Emoji:       strings.TrimSpace(storedEmoji),
			UpdatedAtMS: updatedAtMS,
		}
		if err := upsertSignalSyncStateTx(tx, st); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReconcileSignalDesktopMessage atomically checks for existing local/canonical
// matches inside a write transaction, runs prepare when an existing row is
// found, and inserts, updates, retargets references, or drops msg accordingly.
func (s *Store) ReconcileSignalDesktopMessage(
	msg *Message,
	hasSentAt bool,
	initialState *SignalSyncState,
	prepare func(existing, canonical *Message, state *SignalSyncState, hasMessage func(string) bool) (persist bool, deleteID string, nextState *SignalSyncState),
) (imported bool, updated bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()

	existing, err := getMessageByIDQuery(tx, msg.MessageID)
	if err != nil {
		return false, false, err
	}
	var canonical *Message
	if hasSentAt && msg.IsFromMe && msg.SourcePlatform == "signal" && msg.TimestampMS > 0 {
		cand, err := getMessageByIDQuery(tx, fmt.Sprintf("signal:%d", msg.TimestampMS))
		if err != nil {
			return false, false, err
		}
		if cand != nil && cand.ConversationID == msg.ConversationID && cand.IsFromMe && cand.SourcePlatform == "signal" {
			canonical = cand
		}
	}

	if existing == nil && canonical == nil {
		dropped, err := signalDuplicateWouldBeDroppedQuery(tx, msg)
		if err != nil {
			return false, false, err
		}
		if dropped {
			return false, false, nil
		}
		if err := s.upsertMessageAndIndexTx(tx, msg); err != nil {
			return false, false, err
		}
		if initialState != nil {
			st := cloneSignalSyncState(initialState, msg.MessageID)
			if err := upsertSignalSyncStateTx(tx, st); err != nil {
				return false, false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return true, false, nil
	}

	var state *SignalSyncState
	if existing != nil && canonical != nil && existing.MessageID != canonical.MessageID {
		canonicalState, err := getSignalSyncStateTx(tx, canonical.MessageID)
		if err != nil {
			return false, false, err
		}
		existingState, err := getSignalSyncStateTx(tx, existing.MessageID)
		if err != nil {
			return false, false, err
		}
		state = mergeSignalSyncStates(canonicalState, existingState, canonical.MessageID)
	} else if canonical != nil {
		state, err = getSignalSyncStateTx(tx, canonical.MessageID)
		if err != nil {
			return false, false, err
		}
	} else {
		state, err = getSignalSyncStateTx(tx, existing.MessageID)
		if err != nil {
			return false, false, err
		}
	}

	hasMessage := func(id string) bool {
		id = strings.TrimSpace(id)
		if id == "" {
			return false
		}
		var exists bool
		_ = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM messages WHERE message_id = ?)`, id).Scan(&exists)
		return exists
	}

	persist, deleteID, nextState := prepare(existing, canonical, cloneSignalSyncState(state, state.MessageID), hasMessage)
	if !persist {
		if nextState != nil && !signalSyncStateEqual(state, nextState) {
			st := cloneSignalSyncState(nextState, state.MessageID)
			if err := upsertSignalSyncStateTx(tx, st); err != nil {
				return false, false, err
			}
			if err := tx.Commit(); err != nil {
				return false, false, err
			}
		}
		return false, false, nil
	}
	if deleteID != "" {
		if err := retargetSignalMessageReferencesTx(tx, deleteID, msg.MessageID); err != nil {
			return false, false, err
		}
		if _, err := s.deleteMessages(tx, "message_id = ?", deleteID); err != nil {
			return false, false, err
		}
	}
	if err := s.upsertMessageAndIndexTx(tx, msg); err != nil {
		return false, false, err
	}
	if nextState != nil {
		st := cloneSignalSyncState(nextState, msg.MessageID)
		if err := upsertSignalSyncStateTx(tx, st); err != nil {
			return false, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return false, true, nil
}

// SignalSentSyncParams supplies everything needed to atomically resolve,
// fold, retarget references, and persist a Signal sent-message sync transcript
// alongside its conversation inside one write transaction.
type SignalSentSyncParams struct {
	ConversationID     string
	TimestampMS        int64
	SentTimestampMS    int64
	SenderName         string
	SenderNumber       string
	Body               string
	BodyIsPlaceholder  bool
	ReplyToID          string
	BodyLocalID        string
	MediaID            string
	MimeType           string
	AttachmentReadable bool
	IsReadableMedia    func(mediaID string) bool
	IsPlaceholderBody  func(body, mediaID, mimeType string) bool
	MissingEditAccount string
	AddressesMatch     func(a, b string) bool
	BuildConversation  func(existing *Conversation, messageTimestamp int64) *Conversation
}

// SignalSentSyncResult reports the resolved row and any superseded bridge
// attachment ref that can safely be cleaned up after commit.
type SignalSentSyncResult struct {
	Message           *Message
	IsNewConversation bool
	IsNewMessage      bool
	CleanupMediaID    string
}

func (s *Store) RecordSignalSentSyncMessage(p SignalSentSyncParams) (*SignalSentSyncResult, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	placeholder, err := findSignalMissingEditAliasTx(tx, p.ConversationID, p.TimestampMS, p.MissingEditAccount, p.AddressesMatch)
	if err != nil {
		return nil, err
	}
	effectiveBody := p.Body
	bodyIsPlaceholder := p.BodyIsPlaceholder
	if placeholder != nil {
		if trimmed := strings.TrimSpace(placeholder.Body); trimmed != "" {
			effectiveBody = trimmed
			bodyIsPlaceholder = false
		}
	}

	canonicalID := ""
	if p.SentTimestampMS > 0 {
		canonicalID = "signal:" + strconv.FormatInt(p.SentTimestampMS, 10)
	}
	scopedLocalID := ""
	if p.TimestampMS > 0 {
		scopedLocalID = signalLocalOutgoingMessageID(p.ConversationID, p.TimestampMS)
	}

	findLocalCandidate := func() (*Message, error) {
		for _, id := range []string{scopedLocalID, p.BodyLocalID} {
			if strings.TrimSpace(id) == "" {
				continue
			}
			cand, err := getMessageByIDQuery(tx, id)
			if err != nil {
				return nil, err
			}
			if cand != nil && cand.ConversationID == p.ConversationID && cand.IsFromMe && cand.SourcePlatform == "signal" &&
				!strings.HasPrefix(strings.TrimSpace(cand.SourceID), "received:") {
				return cand, nil
			}
		}
		trimmedBody := strings.TrimSpace(effectiveBody)
		if trimmedBody == "" {
			return nil, nil
		}
		rows, err := tx.Query(`
			SELECT `+messageColumns+`
			FROM messages
			WHERE conversation_id = ?
			ORDER BY timestamp_ms DESC, message_id DESC
			LIMIT 25
		`, p.ConversationID)
		if err != nil {
			return nil, err
		}
		msgs, scanErr := scanMessages(rows)
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		for _, msg := range msgs {
			if msg == nil || !msg.IsFromMe || msg.SourcePlatform != "signal" {
				continue
			}
			if !strings.HasPrefix(msg.MessageID, "signal:local:") || strings.TrimSpace(msg.SourceID) != "" {
				continue
			}
			if strings.TrimSpace(msg.Body) != trimmedBody {
				continue
			}
			drift := msg.TimestampMS - p.TimestampMS
			if drift < 0 {
				drift = -drift
			}
			if drift <= 15000 {
				return msg, nil
			}
		}
		return nil, nil
	}

	var existing *Message
	var targetID string
	var foldDeleteID string

	if p.SentTimestampMS > 0 {
		canonCand, err := getMessageByIDQuery(tx, canonicalID)
		if err != nil {
			return nil, err
		}
		canonOwnedElsewhere := canonCand != nil && canonCand.ConversationID != "" && canonCand.ConversationID != p.ConversationID
		if !canonOwnedElsewhere {
			targetID = canonicalID
			if canonCand != nil && canonCand.ConversationID == p.ConversationID && canonCand.IsFromMe && canonCand.SourcePlatform == "signal" {
				existing = canonCand
			}
			localCand, err := findLocalCandidate()
			if err != nil {
				return nil, err
			}
			if existing == nil && localCand != nil {
				existing = localCand
				targetID = localCand.MessageID
			} else if existing != nil && localCand != nil && localCand.MessageID != existing.MessageID {
				foldDeleteID = localCand.MessageID
				if strings.TrimSpace(existing.Body) == "" && strings.TrimSpace(localCand.Body) != "" {
					existing.Body = localCand.Body
				}
				if strings.TrimSpace(existing.ReplyToID) == "" {
					existing.ReplyToID = localCand.ReplyToID
				}
				if strings.TrimSpace(existing.MediaID) == "" && strings.TrimSpace(localCand.MediaID) != "" {
					existing.MediaID = localCand.MediaID
					existing.MimeType = localCand.MimeType
					existing.DecryptionKey = localCand.DecryptionKey
				}
				if strings.TrimSpace(existing.Reactions) == "" {
					existing.Reactions = localCand.Reactions
				}
				if localCand.MentionsMe {
					existing.MentionsMe = true
				}
			}
		} else {
			// Multi-recipient send from a linked device shares one sent.Timestamp
			// across conversations; scope additional conversations cleanly.
			targetID = scopedLocalID
			if targetID == "" {
				targetID = p.BodyLocalID
			}
			localCand, err := findLocalCandidate()
			if err != nil {
				return nil, err
			}
			if localCand != nil {
				existing = localCand
				if targetID == "" {
					targetID = localCand.MessageID
				} else if localCand.MessageID != targetID {
					foldDeleteID = localCand.MessageID
				}
			}
		}
	} else {
		if p.TimestampMS > 0 {
			if cand, err := getMessageByIDQuery(tx, fmt.Sprintf("signal:%d", p.TimestampMS)); err != nil {
				return nil, err
			} else if cand != nil && cand.ConversationID == p.ConversationID && cand.IsFromMe && cand.SourcePlatform == "signal" {
				existing = cand
			}
		}
		if existing == nil {
			localCand, err := findLocalCandidate()
			if err != nil {
				return nil, err
			}
			existing = localCand
		}
		if existing != nil {
			targetID = existing.MessageID
		} else {
			targetID = p.BodyLocalID
		}
	}

	messageTimestamp := p.TimestampMS
	if targetID == canonicalID && p.SentTimestampMS > 0 {
		messageTimestamp = p.SentTimestampMS
	} else if existing != nil && existing.TimestampMS > 0 {
		messageTimestamp = existing.TimestampMS
	}

	replyToID := p.ReplyToID
	if replyToID == "" && existing != nil {
		replyToID = existing.ReplyToID
	}

	finalBody := effectiveBody
	if existing != nil && strings.TrimSpace(existing.Body) != "" {
		existingPlaceholder := p.IsPlaceholderBody != nil && p.IsPlaceholderBody(existing.Body, existing.MediaID, existing.MimeType)
		if bodyIsPlaceholder || !existingPlaceholder {
			finalBody = existing.Body
		}
	}

	sourceID := strings.TrimPrefix(targetID, "signal:")
	if targetID == canonicalID && p.SentTimestampMS > 0 {
		sourceID = strconv.FormatInt(p.SentTimestampMS, 10)
	} else if existing != nil && strings.TrimSpace(existing.SourceID) != "" {
		sourceID = existing.SourceID
	}

	msg := &Message{
		MessageID:      targetID,
		ConversationID: p.ConversationID,
		SenderName:     p.SenderName,
		SenderNumber:   p.SenderNumber,
		Body:           finalBody,
		TimestampMS:    messageTimestamp,
		Status:         "sent",
		IsFromMe:       true,
		ReplyToID:      replyToID,
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}
	if existing != nil {
		if strings.TrimSpace(existing.SenderName) != "" {
			msg.SenderName = existing.SenderName
		}
		if strings.TrimSpace(existing.SenderNumber) != "" {
			msg.SenderNumber = existing.SenderNumber
		}
		if existing.MentionsMe {
			msg.MentionsMe = true
		}
		if strings.TrimSpace(existing.Reactions) != "" {
			msg.Reactions = existing.Reactions
		}
	}

	var cleanupMediaID string
	if strings.TrimSpace(p.MediaID) != "" {
		existingV2Blob := existing != nil && strings.HasPrefix(strings.TrimSpace(existing.MediaID), "v2blob:")
		existingReadable := existing != nil && p.IsReadableMedia != nil && p.IsReadableMedia(existing.MediaID)
		if existingV2Blob || (existingReadable && !p.AttachmentReadable) {
			msg.MediaID = existing.MediaID
			msg.MimeType = existing.MimeType
			msg.DecryptionKey = existing.DecryptionKey
		} else {
			msg.MediaID = p.MediaID
			msg.MimeType = p.MimeType
			if existing != nil && strings.TrimSpace(existing.MediaID) != "" && existing.MediaID != p.MediaID && p.AttachmentReadable {
				cleanupMediaID = existing.MediaID
			}
		}
	} else if existing != nil && strings.TrimSpace(existing.MediaID) != "" {
		msg.MediaID = existing.MediaID
		msg.MimeType = existing.MimeType
		msg.DecryptionKey = existing.DecryptionKey
	}

	var placeholderDeleteID string
	if placeholder != nil {
		if tb := strings.TrimSpace(placeholder.Body); tb != "" {
			msg.Body = tb
		}
		if tr := strings.TrimSpace(placeholder.ReplyToID); tr != "" {
			msg.ReplyToID = tr
		}
		if placeholder.MentionsMe {
			msg.MentionsMe = true
		}
		if strings.TrimSpace(msg.MediaID) == "" {
			msg.MediaID = strings.TrimSpace(placeholder.MediaID)
		}
		if strings.TrimSpace(msg.MimeType) == "" {
			msg.MimeType = strings.TrimSpace(placeholder.MimeType)
		}
		if strings.TrimSpace(msg.DecryptionKey) == "" {
			msg.DecryptionKey = strings.TrimSpace(placeholder.DecryptionKey)
		}
		if strings.TrimSpace(msg.Reactions) == "" {
			msg.Reactions = strings.TrimSpace(placeholder.Reactions)
		}
		if placeholder.MessageID != msg.MessageID && placeholder.MessageID != foldDeleteID {
			placeholderDeleteID = placeholder.MessageID
		}
	}

	existingConvo, err := getConversationQuery(tx, p.ConversationID)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if err == sql.ErrNoRows {
		existingConvo = nil
	}
	if p.BuildConversation != nil {
		convo := p.BuildConversation(existingConvo, messageTimestamp)
		if convo != nil {
			if err := upsertConversationExec(tx, convo); err != nil {
				return nil, err
			}
		}
	}

	for _, delID := range []string{foldDeleteID, placeholderDeleteID} {
		if delID == "" || delID == msg.MessageID {
			continue
		}
		if err := retargetSignalMessageReferencesTx(tx, delID, msg.MessageID); err != nil {
			return nil, err
		}
		if _, err := s.deleteMessages(tx, "message_id = ?", delID); err != nil {
			return nil, err
		}
	}

	if err := s.upsertMessageAndIndexTx(tx, msg); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &SignalSentSyncResult{
		Message:           msg,
		IsNewConversation: existingConvo == nil,
		IsNewMessage:      existing == nil,
		CleanupMediaID:    cleanupMediaID,
	}, nil
}

func findSignalMissingEditAliasTx(
	tx *sql.Tx,
	conversationID string,
	timestampMS int64,
	senderNumber string,
	addressesMatch func(a, b string) bool,
) (*Message, error) {
	if strings.TrimSpace(conversationID) == "" || timestampMS == 0 {
		return nil, nil
	}
	rows, err := tx.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms = ?
		ORDER BY message_id ASC
		LIMIT 10
	`, conversationID, timestampMS)
	if err != nil {
		return nil, err
	}
	messages, err := scanMessages(rows)
	rows.Close()
	if err != nil {
		return nil, err
	}
	var alias *Message
	for _, message := range messages {
		if message == nil || !strings.HasPrefix(strings.TrimSpace(message.SourceID), "missing-edit:") || !message.IsFromMe {
			continue
		}
		if senderNumber != "" && addressesMatch != nil && !addressesMatch(message.SenderNumber, senderNumber) {
			continue
		}
		if alias != nil {
			return nil, nil
		}
		alias = message
	}
	return alias, nil
}
