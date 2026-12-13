package db

import (
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// ErrSignalEditTargetNotFound indicates that an incoming or synced Signal edit
// did not match any stored message at the target timestamp.
var ErrSignalEditTargetNotFound = errors.New("signal edit target not found")

const signalVerifiedRankFilter = `
		source_platform = 'signal'
		-- Match Go's strings.TrimSpace / unicode.IsSpace so whitespace-only IDs
		-- are skipped consistently by both SQL cleanup and SignalDuplicateWouldBeDropped.
		AND trim(message_id, char(9,10,11,12,13,32,133,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288)) != ''
		AND timestamp_ms > 0
		AND source_id NOT LIKE 'received:%'
		AND message_id NOT LIKE 'signal:received:%'
		AND NOT (
			message_id LIKE 'signal:local:%'
			AND source_id LIKE 'local:%'
			AND NOT EXISTS (
				SELECT 1 FROM signal_sync_state sss
				WHERE sss.message_id = messages.message_id AND sss.sent_at_verified = 1
			)
		)`

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender
// and timestamp, best first: edited rows first, then most reactions, then
// longest body, then lowest message_id. Before v0.2.9 the Signal message_id
// hash included the body, so one message could be stored twice; (conversation,
// sender, timestamp) is its true identity. Rows carrying only a receive-time
// marker ("received:") or unverified pre-upgrade "signal:local:" Desktop rows do
// not have a verified sent timestamp and must never participate in sent-time dedupe.
const signalDuplicateRanks = `
	SELECT
		message_id,
		FIRST_VALUE(message_id) OVER (
			PARTITION BY conversation_id, sender_number, timestamp_ms
			ORDER BY (edited != 0) DESC, length(reactions) DESC, length(body) DESC, message_id ASC
		) AS winner_id,
		ROW_NUMBER() OVER (
			PARTITION BY conversation_id, sender_number, timestamp_ms
			ORDER BY (edited != 0) DESC, length(reactions) DESC, length(body) DESC, message_id ASC
		) AS rn
	FROM messages
	WHERE ` + signalVerifiedRankFilter

// dedupeSignalMessages keeps the best-ranked row of each group of Signal rows
// that share a conversation, sender and timestamp, and deletes the rest with
// their search index entries. With nothing to delete, which is the usual case,
// it only reads: the Signal Desktop importer skips any message this would
// delete (see SignalDuplicateWouldBeDropped).
func (s *Store) dedupeSignalMessages() error {
	// Reads idx_messages_signal_identity in group order; ranking the rows, as
	// the delete below does, would sort every Signal message on every open.
	var found bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE ` + signalVerifiedRankFilter + `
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

	// Resolve duplicate IDs once before deleting: deleteMessages deletes
	// signal_sync_state before messages, which would otherwise drop verified
	// signal:local: rows from signalVerifiedRankFilter before the messages delete runs.
	rows, err := tx.Query(`SELECT message_id, winner_id FROM (` + signalDuplicateRanks + `) WHERE rn > 1 ORDER BY winner_id, rn`)
	if err != nil {
		return err
	}
	var duplicates []dupFold
	var duplicateIDs []string
	winnerSeen := map[string]struct{}{}
	var winnerIDs []string
	for rows.Next() {
		var id, winnerID string
		if err := rows.Scan(&id, &winnerID); err != nil {
			rows.Close()
			return err
		}
		if id != "" {
			duplicates = append(duplicates, dupFold{dupID: id, winnerID: winnerID})
			duplicateIDs = append(duplicateIDs, id)
			if winnerID != "" && winnerID != id {
				if _, ok := winnerSeen[winnerID]; !ok {
					winnerSeen[winnerID] = struct{}{}
					winnerIDs = append(winnerIDs, winnerID)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if err := s.mergeSignalDuplicatesIntoWinnersTx(tx, duplicates, winnerIDs, duplicateIDs); err != nil {
		return err
	}
	if err := retargetSignalMessageReferencesBatchTx(tx, duplicates, winnerIDs); err != nil {
		return err
	}

	const batchSize = 500
	for start := 0; start < len(duplicateIDs); start += batchSize {
		end := start + batchSize
		if end > len(duplicateIDs) {
			end = len(duplicateIDs)
		}
		chunk := duplicateIDs[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		if _, err := s.deleteMessages(tx, "message_id IN ("+placeholders+")", args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type dupFold struct {
	dupID    string
	winnerID string
}

func loadMessagesByIDsTx(tx *sql.Tx, ids []string) (map[string]*Message, error) {
	out := make(map[string]*Message, len(ids))
	const batchSize = 500
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		rows, err := tx.Query(`SELECT `+messageColumns+` FROM messages WHERE message_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		msgs, scanErr := scanMessages(rows)
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		for _, m := range msgs {
			if m != nil {
				out[m.MessageID] = m
			}
		}
	}
	return out, nil
}

func loadSignalSyncStatesTx(tx *sql.Tx, ids []string) (map[string]*SignalSyncState, error) {
	out := make(map[string]*SignalSyncState, len(ids))
	const batchSize = 500
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		rows, err := tx.Query(`
			SELECT message_id, live_edited_at_ms, edit_count, reaction_state, sent_at_verified, body_synthesized, body_synthesized_known
			FROM signal_sync_state
			WHERE message_id IN (`+placeholders+`)
		`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var msgID, raw string
			var liveEditedAtMS int64
			var editCount, sentAtVerified, bodySynthesized, bodySynthesizedKnown int
			if err := rows.Scan(&msgID, &liveEditedAtMS, &editCount, &raw, &sentAtVerified, &bodySynthesized, &bodySynthesizedKnown); err != nil {
				rows.Close()
				return nil, err
			}
			st := buildSignalSyncState(msgID, liveEditedAtMS, editCount, raw, sentAtVerified, bodySynthesized, bodySynthesizedKnown)
			out[msgID] = st
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func (s *Store) mergeSignalDuplicatesIntoWinnersTx(tx *sql.Tx, duplicates []dupFold, winnerIDs, duplicateIDs []string) error {
	if len(duplicates) == 0 {
		return nil
	}
	allIDs := make([]string, 0, len(winnerIDs)+len(duplicateIDs))
	allIDs = append(allIDs, winnerIDs...)
	allIDs = append(allIDs, duplicateIDs...)

	msgsByID, err := loadMessagesByIDsTx(tx, allIDs)
	if err != nil {
		return err
	}
	statesByID, err := loadSignalSyncStatesTx(tx, allIDs)
	if err != nil {
		return err
	}

	mergedStates := map[string]*SignalSyncState{}
	for _, pair := range duplicates {
		if pair.winnerID == "" || pair.winnerID == pair.dupID {
			continue
		}
		dupState := statesByID[pair.dupID]
		if signalSyncStateIsZero(dupState) {
			continue
		}
		cur := mergedStates[pair.winnerID]
		if cur == nil {
			cur = cloneSignalSyncState(statesByID[pair.winnerID], pair.winnerID)
		}
		mergedStates[pair.winnerID] = mergeSignalSyncStates(cur, dupState, pair.winnerID)
	}
	for _, winnerID := range winnerIDs {
		if merged := mergedStates[winnerID]; merged != nil {
			if err := upsertSignalSyncStateTx(tx, merged); err != nil {
				return err
			}
		}
	}

	effectiveWinnerState := func(winnerID string) *SignalSyncState {
		if merged := mergedStates[winnerID]; merged != nil {
			return merged
		}
		return statesByID[winnerID]
	}
	replyTargetValid := func(id string) bool {
		return signalMessageExistsTx(tx, id)
	}

	dirtyWinners := map[string]bool{}
	dirtyBodyWinners := map[string]bool{}
	bodyWinnerState := make(map[string]*SignalSyncState, len(winnerIDs))
	for _, pair := range duplicates {
		if pair.winnerID == "" || pair.winnerID == pair.dupID {
			continue
		}
		winner := msgsByID[pair.winnerID]
		dup := msgsByID[pair.dupID]
		if winner == nil || dup == nil {
			continue
		}
		dupState := statesByID[pair.dupID]
		curBodyState, hasBodyState := bodyWinnerState[winner.MessageID]
		if !hasBodyState {
			curBodyState = statesByID[winner.MessageID]
		}
		dupBeatsWinner := signalPlaceholderBeatsExisting(dupState, curBodyState, dup.Edited, winner.Edited)
		dupHasEdit := dup.Edited || (dupState != nil && (dupState.EditCount > 0 || dupState.LiveEditedAtMS > 0))
		if dupHasEdit && !winner.Edited {
			winner.Edited = true
			dirtyWinners[winner.MessageID] = true
		}
		if (dupBeatsWinner || strings.TrimSpace(winner.Body) == "") && strings.TrimSpace(dup.Body) != "" && dup.Body != winner.Body {
			winner.Body = dup.Body
			dirtyWinners[winner.MessageID] = true
			dirtyBodyWinners[winner.MessageID] = true
		}
		if dupBeatsWinner {
			bodyWinnerState[winner.MessageID] = dupState
		}
		if strings.TrimSpace(winner.MediaID) == "" && strings.TrimSpace(dup.MediaID) != "" {
			winner.MediaID = dup.MediaID
			if strings.TrimSpace(dup.MimeType) != "" {
				winner.MimeType = dup.MimeType
			}
			winner.DecryptionKey = dup.DecryptionKey
			dirtyWinners[winner.MessageID] = true
		} else if strings.TrimSpace(winner.MimeType) == "" && strings.TrimSpace(dup.MimeType) != "" {
			winner.MimeType = dup.MimeType
			dirtyWinners[winner.MessageID] = true
		}
		prevT, prevAt, prevModel := winner.Transcript, winner.TranscribedAtMS, winner.TranscriptModel
		CopySignalTranscript(winner, dup)
		if winner.Transcript != prevT || winner.TranscribedAtMS != prevAt || winner.TranscriptModel != prevModel {
			dirtyWinners[winner.MessageID] = true
		}
		if strings.TrimSpace(dup.Reactions) != "" {
			mergedReactions := MergeSignalReactionsJSONByActor(winner.Reactions, dup.Reactions, effectiveWinnerState(winner.MessageID))
			if mergedReactions != winner.Reactions {
				winner.Reactions = mergedReactions
				dirtyWinners[winner.MessageID] = true
			}
		}
		if nextReply := mergeSignalReplyTarget(winner.ReplyToID, dup.ReplyToID, replyTargetValid); nextReply != winner.ReplyToID {
			winner.ReplyToID = nextReply
			dirtyWinners[winner.MessageID] = true
		}
		if dup.MentionsMe && !winner.MentionsMe {
			winner.MentionsMe = true
			dirtyWinners[winner.MessageID] = true
		}
	}

	updateWinner := func(w *Message) error {
		_, execErr := tx.Exec(`
			UPDATE messages
			SET body = ?, edited = ?,
				media_id = ?, mime_type = ?, decryption_key = ?,
				reactions = ?, reply_to_id = ?, mentions_me = ?,
				transcript = ?, transcribed_at = ?, transcript_model = ?
			WHERE message_id = ?
		`, w.Body, w.Edited, w.MediaID, w.MimeType, w.DecryptionKey, w.Reactions, w.ReplyToID, w.MentionsMe, w.Transcript, w.TranscribedAtMS, w.TranscriptModel, w.MessageID)
		return execErr
	}
	for _, winnerID := range winnerIDs {
		if !dirtyWinners[winnerID] {
			continue
		}
		w := msgsByID[winnerID]
		if w == nil {
			continue
		}
		if dirtyBodyWinners[winnerID] {
			if err := s.withSearchIndexSyncTx(tx, winnerID, func(existed bool) (bool, error) {
				if !existed {
					return false, nil
				}
				if err := updateWinner(w); err != nil {
					return false, err
				}
				return true, nil
			}); err != nil {
				return err
			}
			continue
		}
		if err := updateWinner(w); err != nil {
			return err
		}
	}
	return nil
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
	return signalDuplicateWouldBeDroppedQuery(s.db, m, false)
}

func signalDuplicateWouldBeDroppedQuery(q messageQueryRower, m *Message, assumeSentAtVerified bool) (bool, error) {
	if strings.TrimSpace(m.MessageID) == "" ||
		m.SourcePlatform != "signal" || m.TimestampMS <= 0 ||
		strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") ||
		strings.HasPrefix(strings.TrimSpace(m.MessageID), "signal:received:") {
		return false, nil
	}
	if !assumeSentAtVerified &&
		strings.HasPrefix(strings.TrimSpace(m.MessageID), "signal:local:") &&
		strings.HasPrefix(strings.TrimSpace(m.SourceID), "local:") {
		var verified bool
		if err := q.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM signal_sync_state
				WHERE message_id = ? AND sent_at_verified = 1
			)`, m.MessageID).Scan(&verified); err != nil {
			return false, err
		}
		if !verified {
			return false, nil
		}
	}
	editedInt := 0
	if m.Edited {
		editedInt = 1
	}
	var dropped bool
	err := q.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE `+signalVerifiedRankFilter+`
				AND conversation_id = ? AND sender_number = ? AND timestamp_ms = ?
				AND message_id != ?
				AND ((edited != 0) > ?
					OR ((edited != 0) = ?
						AND (length(reactions) > length(?)
							OR (length(reactions) = length(?)
								AND (length(body) > length(?)
									OR (length(body) = length(?) AND message_id < ?))))))
		)`,
		m.ConversationID, m.SenderNumber, m.TimestampMS,
		m.MessageID,
		editedInt, editedInt,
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

func signalVerifiedOutgoingMessageID(conversationID string, timestampMS int64) string {
	sum := sha1.Sum([]byte(strings.Join([]string{
		"sent",
		strings.TrimSpace(conversationID),
		"me",
		strconv.FormatInt(timestampMS, 10),
	}, "\x1f")))
	return "signal:sent:" + hex.EncodeToString(sum[:])
}

func signalRowIsCompatibleOutgoingCandidate(cand *Message, conversationID string) bool {
	return cand != nil &&
		cand.ConversationID == conversationID &&
		cand.IsFromMe &&
		cand.SourcePlatform == "signal" &&
		!strings.HasPrefix(strings.TrimSpace(cand.SourceID), "received:") &&
		!strings.HasPrefix(strings.TrimSpace(cand.MessageID), "signal:received:")
}

func resolveMultiRecipientSignalTargetIDTx(tx *sql.Tx, conversationID string, timestampMS int64) (string, error) {
	verifiedID := signalVerifiedOutgoingMessageID(conversationID, timestampMS)
	if verifiedCand, err := getMessageByIDQuery(tx, verifiedID); err != nil {
		return "", err
	} else if signalRowIsCompatibleOutgoingCandidate(verifiedCand, conversationID) {
		return verifiedID, nil
	}
	scopedID := signalLocalOutgoingMessageID(conversationID, timestampMS)
	scopedCand, err := getMessageByIDQuery(tx, scopedID)
	if err != nil {
		return "", err
	}
	if scopedCand == nil {
		return scopedID, nil
	}
	if !signalRowIsCompatibleOutgoingCandidate(scopedCand, conversationID) {
		return verifiedID, nil
	}
	scopedState, err := getSignalSyncStateTx(tx, scopedID)
	if err != nil {
		return "", err
	}
	if signalLocalRowUnverifiedForFold(scopedCand, scopedState) {
		return verifiedID, nil
	}
	return scopedID, nil
}

func mergeSignalReplyTarget(current, candidate string, hasMessage func(string) bool) string {
	trimmedCurrent := strings.TrimSpace(current)
	trimmedCandidate := strings.TrimSpace(candidate)
	if trimmedCandidate == "" {
		return current
	}
	if trimmedCurrent == "" {
		return candidate
	}
	if trimmedCurrent != trimmedCandidate && hasMessage != nil && !hasMessage(trimmedCurrent) && hasMessage(trimmedCandidate) {
		return candidate
	}
	return current
}

func preserveSignalCanonicalFieldsFromExisting(dst, existing *Message, existingState *SignalSyncState, hasMessage func(string) bool) {
	if dst == nil || existing == nil {
		return
	}
	hasEdits := existingState != nil && (existingState.EditCount > 0 || existingState.LiveEditedAtMS > 0)
	incomingEdited := dst.Edited
	if existing.Edited || hasEdits {
		dst.Edited = true
	}
	if strings.TrimSpace(existing.Body) != "" && (strings.TrimSpace(dst.Body) == "" || (!incomingEdited && (hasEdits || existing.Edited))) {
		dst.Body = existing.Body
	}
	dst.ReplyToID = mergeSignalReplyTarget(dst.ReplyToID, existing.ReplyToID, hasMessage)
	if strings.TrimSpace(dst.MediaID) == "" && strings.TrimSpace(existing.MediaID) != "" {
		dst.MediaID = existing.MediaID
		dst.MimeType = existing.MimeType
		dst.DecryptionKey = existing.DecryptionKey
	}
	if strings.TrimSpace(existing.Reactions) != "" {
		dst.Reactions = MergeSignalReactionsJSONByActor(dst.Reactions, existing.Reactions, existingState)
	}
	if existing.MentionsMe {
		dst.MentionsMe = true
	}
	CopySignalTranscript(dst, existing)
}

// SignalStoredReaction matches the JSON array elements stored in messages.reactions.
type SignalStoredReaction struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

// ActiveSignalActorReaction pairs a display actor identifier with their emoji.
type ActiveSignalActorReaction struct {
	Actor string
	Emoji string
}

// ParseSignalStoredReactions parses a stored messages.reactions JSON payload.
func ParseSignalStoredReactions(reactionsJSON string) ([]SignalStoredReaction, error) {
	trimmed := strings.TrimSpace(reactionsJSON)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var list []SignalStoredReaction
	if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
		return nil, err
	}
	return list, nil
}

func appendUniqueSignalActor(items []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return items
	}
	for _, existing := range items {
		if strings.EqualFold(strings.TrimSpace(existing), value) {
			return items
		}
	}
	return append(items, value)
}

// EncodeSignalStoredReactions serializes actor-level reactions into sorted JSON.
func EncodeSignalStoredReactions(byActor map[string]ActiveSignalActorReaction, unattributed []SignalStoredReaction) string {
	byEmoji := map[string]*SignalStoredReaction{}
	for _, item := range unattributed {
		emoji := strings.TrimSpace(item.Emoji)
		if emoji == "" || item.Count <= 0 {
			continue
		}
		if existing, ok := byEmoji[emoji]; ok {
			if item.Count > existing.Count {
				existing.Count = item.Count
			}
			continue
		}
		byEmoji[emoji] = &SignalStoredReaction{Emoji: emoji, Count: item.Count}
	}
	keys := make([]string, 0, len(byActor))
	for k := range byActor {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := byActor[k]
		if strings.TrimSpace(r.Emoji) == "" || strings.TrimSpace(r.Actor) == "" {
			continue
		}
		entry := byEmoji[r.Emoji]
		if entry == nil {
			entry = &SignalStoredReaction{Emoji: r.Emoji}
			byEmoji[r.Emoji] = entry
		}
		entry.Count++
		entry.Actors = appendUniqueSignalActor(entry.Actors, r.Actor)
	}
	if len(byEmoji) == 0 {
		return ""
	}
	out := make([]SignalStoredReaction, 0, len(byEmoji))
	for _, entry := range byEmoji {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Emoji < out[j].Emoji
	})
	data, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(data)
}

// UpdateSignalStoredReaction applies or removes actorID's emoji reaction inside
// a serialized messages.reactions JSON string, returning the updated JSON and
// whether the payload changed.
func UpdateSignalStoredReaction(existingJSON, actorID, emoji string) (string, bool, error) {
	reactions, err := ParseSignalStoredReactions(existingJSON)
	if err != nil {
		return "", false, err
	}

	actorID = strings.TrimSpace(actorID)
	emoji = strings.TrimSpace(emoji)
	changed := false

	if actorID != "" {
		for i := range reactions {
			removed := false
			kept := reactions[i].Actors[:0]
			for _, actor := range reactions[i].Actors {
				if actor == actorID {
					removed = true
					continue
				}
				kept = append(kept, actor)
			}
			if removed {
				reactions[i].Actors = kept
				if reactions[i].Count > 0 {
					reactions[i].Count--
				}
				changed = true
			}
		}
	}

	if emoji != "" {
		found := false
		for i := range reactions {
			if strings.TrimSpace(reactions[i].Emoji) != emoji {
				continue
			}
			found = true
			if actorID != "" {
				hasActor := false
				for _, actor := range reactions[i].Actors {
					if actor == actorID {
						hasActor = true
						break
					}
				}
				if !hasActor {
					reactions[i].Actors = append(reactions[i].Actors, actorID)
				}
			}
			reactions[i].Emoji = emoji
			reactions[i].Count++
			changed = true
			break
		}
		if !found {
			entry := SignalStoredReaction{
				Emoji: emoji,
				Count: 1,
			}
			if actorID != "" {
				entry.Actors = []string{actorID}
			}
			reactions = append(reactions, entry)
			changed = true
		}
	}

	compacted := make([]SignalStoredReaction, 0, len(reactions))
	for _, reaction := range reactions {
		reaction.Emoji = strings.TrimSpace(reaction.Emoji)
		if reaction.Emoji == "" || reaction.Count <= 0 {
			continue
		}
		compacted = append(compacted, reaction)
	}
	reactions = compacted

	sort.Slice(reactions, func(i, j int) bool {
		return reactions[i].Emoji < reactions[j].Emoji
	})

	if !changed {
		return existingJSON, false, nil
	}
	if len(reactions) == 0 {
		return "", true, nil
	}

	data, err := json.Marshal(reactions)
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

// MergeSignalReactionsJSONByActor combines aliasJSON reactions into canonJSON
// by normalized actor key while preserving canonical choices on conflict and
// honoring any live removal tombstones in state.
func MergeSignalReactionsJSONByActor(canonJSON, aliasJSON string, state *SignalSyncState) string {
	if strings.TrimSpace(aliasJSON) == "" {
		return canonJSON
	}
	aliasList, errAlias := ParseSignalStoredReactions(aliasJSON)
	if errAlias != nil {
		return canonJSON
	}
	canonList, errCanon := ParseSignalStoredReactions(canonJSON)
	if errCanon != nil {
		return canonJSON
	}
	byActor := map[string]ActiveSignalActorReaction{}
	var unattributed []SignalStoredReaction
	collect := func(items []SignalStoredReaction, skipLiveTombstone bool) {
		for _, item := range items {
			emoji := strings.TrimSpace(item.Emoji)
			if emoji == "" {
				continue
			}
			if len(item.Actors) == 0 {
				unattributed = append(unattributed, item)
				continue
			}
			itemActors := map[string]struct{}{}
			for _, actor := range item.Actors {
				key := NormalizeSignalReactionActorKey(actor)
				if key == "" {
					continue
				}
				itemActors[key] = struct{}{}
				if skipLiveTombstone && state != nil {
					if meta, ok := state.Reactions[key]; ok && meta.Source == "live" && meta.Emoji == "" {
						continue
					}
				}
				byActor[key] = ActiveSignalActorReaction{
					Actor: strings.TrimSpace(actor),
					Emoji: emoji,
				}
			}
			if extra := item.Count - len(itemActors); extra > 0 {
				unattributed = append(unattributed, SignalStoredReaction{
					Emoji: emoji,
					Count: extra,
				})
			}
		}
	}
	collect(aliasList, true)
	collect(canonList, false)
	if len(byActor) == 0 && len(unattributed) == 0 {
		if strings.TrimSpace(canonJSON) == "" {
			return ""
		}
		return canonJSON
	}
	return EncodeSignalStoredReactions(byActor, unattributed)
}

// CopySignalTranscript preserves a non-empty transcript on dst when dst lacks
// one or src carries a newer transcription timestamp.
func CopySignalTranscript(dst, src *Message) {
	if dst == nil || src == nil || strings.TrimSpace(src.Transcript) == "" {
		return
	}
	if strings.TrimSpace(dst.Transcript) == "" || src.TranscribedAtMS > dst.TranscribedAtMS {
		dst.Transcript = src.Transcript
		dst.TranscribedAtMS = src.TranscribedAtMS
		dst.TranscriptModel = src.TranscriptModel
	}
}

func persistMessageTranscriptIfNonEmptyTx(tx *sql.Tx, m *Message) error {
	if m == nil || (strings.TrimSpace(m.Transcript) == "" && m.TranscribedAtMS == 0 && strings.TrimSpace(m.TranscriptModel) == "") {
		return nil
	}
	_, err := tx.Exec(`
		UPDATE messages
		SET transcript = ?, transcribed_at = ?, transcript_model = ?
		WHERE message_id = ?
			AND (transcript = '' OR ? > transcribed_at)
	`, m.Transcript, m.TranscribedAtMS, m.TranscriptModel, m.MessageID, m.TranscribedAtMS)
	return err
}

func signalMessageExistsTx(tx *sql.Tx, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	var exists bool
	_ = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM messages WHERE message_id = ?)`, id).Scan(&exists)
	return exists
}

// SignalReactionState records provenance for one actor's reaction on a Signal
// message so Desktop re-imports merge updates without clobbering live reactions
// or resurrecting live removals.
type SignalReactionState struct {
	Source      string `json:"source"` // "live" or "desktop"
	Emoji       string `json:"emoji"`  // "" marks a live removal tombstone
	UpdatedAtMS int64  `json:"updated_at_ms,omitempty"`
}

// SignalSyncState holds per-message Signal edit, identity, placeholder, and
// reaction provenance stored alongside messages in signal_sync_state.
type SignalSyncState struct {
	MessageID            string
	LiveEditedAtMS       int64
	EditCount            int
	SentAtVerified       bool
	BodySynthesized      bool
	BodySynthesizedKnown bool
	Reactions            map[string]SignalReactionState
}

// NormalizeSignalReactionActorKey canonicalizes a reaction actor address so
// live and Signal Desktop reaction state map to the same map key.
func NormalizeSignalReactionActorKey(actor string) string {
	return strings.ToLower(strings.TrimSpace(actor))
}

func signalSyncStateIsZero(st *SignalSyncState) bool {
	if st == nil {
		return true
	}
	return st.LiveEditedAtMS == 0 &&
		st.EditCount == 0 &&
		!st.SentAtVerified &&
		!st.BodySynthesizedKnown &&
		len(st.Reactions) == 0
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
	out.SentAtVerified = st.SentAtVerified
	out.BodySynthesized = st.BodySynthesized
	out.BodySynthesizedKnown = st.BodySynthesizedKnown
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
	baseWinsEdit := out.LiveEditedAtMS > extra.LiveEditedAtMS ||
		(out.LiveEditedAtMS == extra.LiveEditedAtMS && out.EditCount > extra.EditCount)
	extraWinsEdit := extra.LiveEditedAtMS > out.LiveEditedAtMS ||
		(extra.LiveEditedAtMS == out.LiveEditedAtMS && extra.EditCount > out.EditCount)
	if extra.LiveEditedAtMS > out.LiveEditedAtMS {
		out.LiveEditedAtMS = extra.LiveEditedAtMS
	}
	if extra.EditCount > out.EditCount {
		out.EditCount = extra.EditCount
	}
	if extra.SentAtVerified {
		out.SentAtVerified = true
	}
	if extraWinsEdit {
		out.BodySynthesized = extra.BodySynthesized
		out.BodySynthesizedKnown = extra.BodySynthesizedKnown
	} else if !baseWinsEdit && !out.BodySynthesizedKnown && extra.BodySynthesizedKnown {
		out.BodySynthesized = extra.BodySynthesized
		out.BodySynthesizedKnown = true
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
	if ca.LiveEditedAtMS != cb.LiveEditedAtMS ||
		ca.EditCount != cb.EditCount ||
		ca.SentAtVerified != cb.SentAtVerified ||
		ca.BodySynthesized != cb.BodySynthesized ||
		ca.BodySynthesizedKnown != cb.BodySynthesizedKnown ||
		len(ca.Reactions) != len(cb.Reactions) {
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
	var liveEditedAtMS int64
	var editCount, sentAtVerified, bodySynthesized, bodySynthesizedKnown int
	err := q.QueryRow(`
		SELECT live_edited_at_ms, edit_count, reaction_state, sent_at_verified, body_synthesized, body_synthesized_known
		FROM signal_sync_state
		WHERE message_id = ?
	`, messageID).Scan(&liveEditedAtMS, &editCount, &raw, &sentAtVerified, &bodySynthesized, &bodySynthesizedKnown)
	if err != nil {
		if err == sql.ErrNoRows {
			return st, nil
		}
		return nil, err
	}
	return buildSignalSyncState(messageID, liveEditedAtMS, editCount, raw, sentAtVerified, bodySynthesized, bodySynthesizedKnown), nil
}

// GetSignalSyncState returns the stored Signal sync provenance state for messageID.
func (s *Store) GetSignalSyncState(messageID string) (*SignalSyncState, error) {
	return getSignalSyncStateTx(s.db, messageID)
}

func buildSignalSyncState(messageID string, liveEditedAtMS int64, editCount int, raw string, sentAtVerified, bodySynthesized, bodySynthesizedKnown int) *SignalSyncState {
	st := &SignalSyncState{
		MessageID:            messageID,
		LiveEditedAtMS:       liveEditedAtMS,
		EditCount:            editCount,
		SentAtVerified:       sentAtVerified != 0,
		BodySynthesized:      bodySynthesized != 0,
		BodySynthesizedKnown: bodySynthesizedKnown != 0,
		Reactions:            map[string]SignalReactionState{},
	}
	if trimmed := strings.TrimSpace(raw); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &st.Reactions); err != nil {
			st.Reactions = map[string]SignalReactionState{}
		}
	}
	if st.Reactions == nil {
		st.Reactions = map[string]SignalReactionState{}
	}
	return st
}

func signalSyncBoolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func upsertSignalSyncStateTx(q messageExecer, st *SignalSyncState) error {
	if st == nil || strings.TrimSpace(st.MessageID) == "" {
		return nil
	}
	if signalSyncStateIsZero(st) {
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
		INSERT INTO signal_sync_state (
			message_id, live_edited_at_ms, edit_count, reaction_state,
			sent_at_verified, body_synthesized, body_synthesized_known
		)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			live_edited_at_ms = excluded.live_edited_at_ms,
			edit_count = excluded.edit_count,
			reaction_state = excluded.reaction_state,
			sent_at_verified = excluded.sent_at_verified,
			body_synthesized = excluded.body_synthesized,
			body_synthesized_known = excluded.body_synthesized_known
	`, st.MessageID, st.LiveEditedAtMS, st.EditCount, string(raw),
		signalSyncBoolInt(st.SentAtVerified), signalSyncBoolInt(st.BodySynthesized), signalSyncBoolInt(st.BodySynthesizedKnown))
	return err
}

func retargetSignalMessageReferencesTx(tx *sql.Tx, fromID, toID string) error {
	fromID = strings.TrimSpace(fromID)
	toID = strings.TrimSpace(toID)
	if fromID == "" || toID == "" || fromID == toID {
		return nil
	}
	for _, stmt := range []string{
		`UPDATE messages SET reply_to_id = ? WHERE reply_to_id != '' AND reply_to_id = ?`,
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
	if !signalSyncStateIsZero(fromState) {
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
	if err := recordSignalFoldedIDTx(tx, fromID, toID); err != nil {
		return err
	}
	return nil
}

func retargetSignalMessageReferencesBatchTx(tx *sql.Tx, duplicates []dupFold, winnerIDs []string) error {
	pairs := make([]dupFold, 0, len(duplicates))
	for _, pair := range duplicates {
		fromID := strings.TrimSpace(pair.dupID)
		toID := strings.TrimSpace(pair.winnerID)
		if fromID == "" || toID == "" || fromID == toID {
			continue
		}
		pairs = append(pairs, dupFold{dupID: fromID, winnerID: toID})
	}
	if len(pairs) == 0 {
		return nil
	}
	const batchSize = 200
	for start := 0; start < len(pairs); start += batchSize {
		end := start + batchSize
		if end > len(pairs) {
			end = len(pairs)
		}
		chunk := pairs[start:end]
		if err := batchUpdateColumnMappingTx(tx, "messages", "reply_to_id", "reply_to_id != ''", chunk); err != nil {
			return err
		}
		if err := batchUpdateColumnMappingTx(tx, "scheduled_messages", "reply_to_id", "", chunk); err != nil {
			return err
		}
		if err := batchUpdateColumnMappingTx(tx, "scheduled_messages", "sent_message_id", "", chunk); err != nil {
			return err
		}
		if err := batchUpdateColumnMappingTx(tx, "outgoing_send_keys", "message_id", "", chunk); err != nil {
			return err
		}
		if err := batchRecordSignalFoldedIDsTx(tx, chunk); err != nil {
			return err
		}
	}
	const winnerBatch = 500
	for start := 0; start < len(winnerIDs); start += winnerBatch {
		end := start + winnerBatch
		if end > len(winnerIDs) {
			end = len(winnerIDs)
		}
		chunk := winnerIDs[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		if _, err := tx.Exec(`DELETE FROM signal_folded_ids WHERE old_id IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func batchUpdateColumnMappingTx(tx *sql.Tx, table, column, extraWhere string, pairs []dupFold) error {
	if len(pairs) == 0 {
		return nil
	}
	var b strings.Builder
	args := make([]any, 0, len(pairs)*3)
	b.WriteString("UPDATE ")
	b.WriteString(table)
	b.WriteString(" SET ")
	b.WriteString(column)
	b.WriteString(" = CASE ")
	b.WriteString(column)
	for _, pair := range pairs {
		b.WriteString(" WHEN ? THEN ?")
		args = append(args, pair.dupID, pair.winnerID)
	}
	b.WriteString(" ELSE ")
	b.WriteString(column)
	b.WriteString(" END WHERE ")
	if extraWhere != "" {
		b.WriteString(extraWhere)
		b.WriteString(" AND ")
	}
	b.WriteString(column)
	b.WriteString(" IN (")
	for i, pair := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args = append(args, pair.dupID)
	}
	b.WriteByte(')')
	_, err := tx.Exec(b.String(), args...)
	return err
}

func batchRecordSignalFoldedIDsTx(tx *sql.Tx, pairs []dupFold) error {
	if len(pairs) == 0 {
		return nil
	}
	var b strings.Builder
	args := make([]any, 0, len(pairs)*2)
	b.WriteString("INSERT INTO signal_folded_ids (old_id, canonical_id) VALUES ")
	for i, pair := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?, ?)")
		args = append(args, pair.dupID, pair.winnerID)
	}
	b.WriteString(" ON CONFLICT(old_id) DO UPDATE SET canonical_id = excluded.canonical_id")
	if _, err := tx.Exec(b.String(), args...); err != nil {
		return err
	}
	return batchUpdateColumnMappingTx(tx, "signal_folded_ids", "canonical_id", "", pairs)
}

func recordSignalFoldedIDTx(tx *sql.Tx, fromID, toID string) error {
	fromID = strings.TrimSpace(fromID)
	toID = strings.TrimSpace(toID)
	if fromID == "" || toID == "" || fromID == toID {
		return nil
	}
	if _, err := tx.Exec(`
		INSERT INTO signal_folded_ids (old_id, canonical_id)
		VALUES (?, ?)
		ON CONFLICT(old_id) DO UPDATE SET canonical_id = excluded.canonical_id
	`, fromID, toID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE signal_folded_ids SET canonical_id = ? WHERE canonical_id = ?`, toID, fromID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM signal_folded_ids WHERE old_id = ?`, toID); err != nil {
		return err
	}
	return nil
}

func resolveSignalFoldedIDTx(q messageQueryRower, messageID string) (string, error) {
	cur := strings.TrimSpace(messageID)
	if cur == "" {
		return "", nil
	}
	for range 8 {
		var next string
		err := q.QueryRow(`SELECT canonical_id FROM signal_folded_ids WHERE old_id = ?`, cur).Scan(&next)
		if err == sql.ErrNoRows {
			break
		}
		if err != nil {
			return "", err
		}
		next = strings.TrimSpace(next)
		if next == "" || next == cur {
			break
		}
		cur = next
	}
	if cur == strings.TrimSpace(messageID) {
		return "", nil
	}
	return cur, nil
}

// ResolveSignalMessageByID looks up messageID directly, falling back to any
// canonical row recorded when messageID was folded.
func (s *Store) ResolveSignalMessageByID(messageID string) (*Message, error) {
	msg, err := getMessageByIDQuery(s.db, messageID)
	if err != nil || msg != nil {
		return msg, err
	}
	resolvedID, err := resolveSignalFoldedIDTx(s.db, messageID)
	if err != nil || resolvedID == "" {
		return nil, err
	}
	return getMessageByIDQuery(s.db, resolvedID)
}

func signalLocalRowUnverifiedForFold(local *Message, localState *SignalSyncState) bool {
	if local == nil {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(local.SourceID), "local:") {
		return localState == nil || !localState.SentAtVerified
	}
	return false
}

func (s *Store) foldLocalSignalIntoCanonicalTx(tx *sql.Tx, canonical *Message, sentTS int64, canonState *SignalSyncState) error {
	for _, aliasID := range []string{
		signalLocalOutgoingMessageID(canonical.ConversationID, sentTS),
		signalVerifiedOutgoingMessageID(canonical.ConversationID, sentTS),
	} {
		if aliasID == "" || aliasID == canonical.MessageID {
			continue
		}
		existingLocal, err := getMessageByIDQuery(tx, aliasID)
		if err != nil {
			return err
		}
		if existingLocal == nil || !signalRowIsCompatibleOutgoingCandidate(existingLocal, canonical.ConversationID) {
			continue
		}
		localState, err := getSignalSyncStateTx(tx, aliasID)
		if err != nil {
			return err
		}
		if signalLocalRowUnverifiedForFold(existingLocal, localState) {
			continue
		}
		if strings.TrimSpace(canonical.SenderName) == "" {
			canonical.SenderName = existingLocal.SenderName
		}
		if strings.TrimSpace(canonical.SenderNumber) == "" {
			canonical.SenderNumber = existingLocal.SenderNumber
		}
		if canonState == nil {
			canonState, err = getSignalSyncStateTx(tx, canonical.MessageID)
			if err != nil {
				return err
			}
		}
		origCanonSynthesized := canonState.BodySynthesized
		origCanonKnown := canonState.BodySynthesizedKnown
		canonEdited := canonState.EditCount > 0 || canonState.LiveEditedAtMS > 0
		localHasEdits := localState.EditCount > 0 || localState.LiveEditedAtMS > 0
		localBeatsCanonEdit := localHasEdits && (!canonEdited ||
			localState.LiveEditedAtMS > canonState.LiveEditedAtMS ||
			(localState.LiveEditedAtMS == canonState.LiveEditedAtMS && localState.EditCount > canonState.EditCount))
		canonPlaceholderKnown := canonState.BodySynthesizedKnown && canonState.BodySynthesized
		localExplicitNonPlaceholder := localState.BodySynthesizedKnown && !localState.BodySynthesized
		canonBodyReplaced := false
		if existingLocal.Edited || localHasEdits {
			canonical.Edited = true
		}
		if strings.TrimSpace(existingLocal.Body) != "" &&
			(strings.TrimSpace(canonical.Body) == "" || localBeatsCanonEdit || (canonPlaceholderKnown && localExplicitNonPlaceholder)) {
			canonical.Body = existingLocal.Body
			canonBodyReplaced = true
			if localState.BodySynthesizedKnown {
				canonState.BodySynthesized = localState.BodySynthesized
				canonState.BodySynthesizedKnown = true
				if err := upsertSignalSyncStateTx(tx, canonState); err != nil {
					return err
				}
			}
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
		canonical.Reactions = MergeSignalReactionsJSONByActor(canonical.Reactions, existingLocal.Reactions, mergeSignalSyncStates(canonState, localState, canonical.MessageID))
		canonical.ReplyToID = mergeSignalReplyTarget(canonical.ReplyToID, existingLocal.ReplyToID, func(id string) bool {
			return signalMessageExistsTx(tx, id)
		})
		CopySignalTranscript(canonical, existingLocal)
		if err := retargetSignalMessageReferencesTx(tx, aliasID, canonical.MessageID); err != nil {
			return err
		}
		if !canonBodyReplaced && strings.TrimSpace(canonical.Body) != "" {
			mergedCanonState, err := getSignalSyncStateTx(tx, canonical.MessageID)
			if err != nil {
				return err
			}
			if mergedCanonState.BodySynthesized != origCanonSynthesized || mergedCanonState.BodySynthesizedKnown != origCanonKnown {
				mergedCanonState.BodySynthesized = origCanonSynthesized
				mergedCanonState.BodySynthesizedKnown = origCanonKnown
				if err := upsertSignalSyncStateTx(tx, mergedCanonState); err != nil {
					return err
				}
			}
			canonState = mergedCanonState
		} else {
			canonState, err = getSignalSyncStateTx(tx, canonical.MessageID)
			if err != nil {
				return err
			}
		}
		if _, err := s.deleteMessages(tx, "message_id = ?", aliasID); err != nil {
			return err
		}
	}
	return nil
}

// SignalEditParams describes an edit event to resolve and persist atomically
// inside a SQLite write transaction.
type SignalEditParams struct {
	ConversationID  string
	TargetTimestamp int64
	TargetAuthor    string
	TargetIsFromMe  bool
	Body            string
	BodySynthesized bool
	MentionsMe      bool
	ReplyToID       string
	MediaID         string
	MimeType        string
	EditedAtMS      int64
	WindowMS        int64
	AddressesMatch  func(a, b string) bool
	IsReadableMedia func(mediaID string) bool
}

// SignalMessageHasVerifiedSentTimestamp reports whether m carries a verified
// Signal sent timestamp rather than a receive-time or unverified local marker.
func SignalMessageHasVerifiedSentTimestamp(m *Message, sentAtVerified bool) bool {
	if m == nil || m.TimestampMS <= 0 {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") ||
		strings.HasPrefix(m.MessageID, "signal:received:") ||
		strings.HasPrefix(m.MessageID, "signal:missing-edit:") ||
		strings.HasPrefix(strings.TrimSpace(m.SourceID), "missing-edit:") {
		return false
	}
	if _, ok := parseSignalTimestampMessageID(m.MessageID); ok {
		return true
	}
	if strings.HasPrefix(m.MessageID, "signal:sent:") {
		return true
	}
	if strings.HasPrefix(m.MessageID, "signal:local:") {
		return sentAtVerified
	}
	return true
}

// SignalMessageTargetRank ranks Signal message rows when multiple messages
// share a timestamp or match within a window, preferring canonical/verified
// rows over unverified local aliases and receive-time fallbacks.
func SignalMessageTargetRank(m *Message, sentAtVerified bool) int {
	if m == nil {
		return 5
	}
	if strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") || strings.HasPrefix(m.MessageID, "signal:received:") {
		return 4
	}
	if _, ok := parseSignalTimestampMessageID(m.MessageID); ok {
		return 0
	}
	if strings.HasPrefix(m.MessageID, "signal:sent:") {
		return 1
	}
	if strings.HasPrefix(m.MessageID, "signal:local:") {
		if sentAtVerified {
			return 2
		}
		return 3
	}
	if strings.HasPrefix(m.MessageID, "signal:missing-edit:") || strings.HasPrefix(strings.TrimSpace(m.SourceID), "missing-edit:") {
		return 3
	}
	return 2
}

// GetSignalSentAtVerifiedMap reports sent_at_verified flags from
// signal_sync_state for any uncanonical signal:local: rows in messages.
func (s *Store) GetSignalSentAtVerifiedMap(messages []*Message) (map[string]bool, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	return signalSentAtVerifiedMapQuery(s.db, messages)
}

func signalSentAtVerifiedMapQuery(q messageQueryRower, messages []*Message) (map[string]bool, error) {
	var verified map[string]bool
	for _, m := range messages {
		if m == nil || !strings.HasPrefix(m.MessageID, "signal:local:") {
			continue
		}
		if verified == nil {
			verified = map[string]bool{}
		}
		if _, seen := verified[m.MessageID]; seen {
			continue
		}
		st, err := getSignalSyncStateTx(q, m.MessageID)
		if err != nil {
			return nil, err
		}
		verified[m.MessageID] = st.SentAtVerified
	}
	return verified, nil
}

// PickSignalTargetMessage chooses the best matching target row for a Signal
// edit or reaction targeting targetAuthor at targetTimestamp.
func PickSignalTargetMessage(
	messages []*Message,
	targetAuthor string,
	targetTimestamp int64,
	targetIsFromMe bool,
	addressesMatch func(a, b string) bool,
	sentAtVerified map[string]bool,
) *Message {
	if len(messages) == 0 {
		return nil
	}
	var best *Message
	bestExact := false
	bestUncertain := false
	bestDelta := int64(-1)
	bestAuthorMatch := false
	bestRank := 6
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		verified := SignalMessageHasVerifiedSentTimestamp(msg, sentAtVerified[msg.MessageID])
		authorMatch := targetAuthor != "" && addressesMatch != nil && addressesMatch(msg.SenderNumber, targetAuthor)
		verifiedOutgoingNoSender := targetIsFromMe && msg.IsFromMe && strings.TrimSpace(msg.SenderNumber) == "" && verified
		if targetAuthor != "" && !authorMatch && !verifiedOutgoingNoSender {
			continue
		}
		delta := msg.TimestampMS - targetTimestamp
		if delta < 0 {
			delta = -delta
		}
		exact := delta == 0
		uncertain := !exact && !verified
		rank := SignalMessageTargetRank(msg, sentAtVerified[msg.MessageID])
		better := best == nil
		if !better && exact != bestExact {
			better = exact
		}
		if !better && exact == bestExact {
			if exact {
				better = rank < bestRank || (rank == bestRank && !bestAuthorMatch && authorMatch)
			} else if uncertain != bestUncertain {
				better = uncertain
			} else if delta != bestDelta {
				better = delta < bestDelta
			} else if bestAuthorMatch != authorMatch {
				better = authorMatch
			} else {
				better = rank < bestRank
			}
		}
		if better {
			best = msg
			bestExact = exact
			bestUncertain = uncertain
			bestDelta = delta
			bestAuthorMatch = authorMatch
			bestRank = rank
		}
	}
	return best
}

func pickSignalEditTarget(messages []*Message, targetAuthor string, targetTimestamp int64, targetIsFromMe bool, addressesMatch func(a, b string) bool, sentAtVerified map[string]bool) *Message {
	return PickSignalTargetMessage(messages, targetAuthor, targetTimestamp, targetIsFromMe, addressesMatch, sentAtVerified)
}

func findSignalEditTargetTx(tx *sql.Tx, conversationID string, targetTimestamp int64, targetAuthor string, targetIsFromMe bool, windowMS int64, addressesMatch func(a, b string) bool) (*Message, error) {
	if strings.TrimSpace(conversationID) == "" || targetTimestamp == 0 {
		return nil, nil
	}
	rows, err := tx.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms = ?
		ORDER BY message_id ASC
		LIMIT 10
	`, conversationID, targetTimestamp)
	if err != nil {
		return nil, err
	}
	messages, scanErr := scanMessages(rows)
	rows.Close()
	if scanErr != nil {
		return nil, scanErr
	}
	verified, err := signalSentAtVerifiedMapQuery(tx, messages)
	if err != nil {
		return nil, err
	}
	if target := pickSignalEditTarget(messages, targetAuthor, targetTimestamp, targetIsFromMe, addressesMatch, verified); target != nil {
		return target, nil
	}
	if windowMS <= 0 {
		return nil, nil
	}
	rows, err = tx.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms >= ? AND timestamp_ms <= ?
		ORDER BY timestamp_ms DESC, message_id DESC
		LIMIT 50
	`, conversationID, targetTimestamp-windowMS, targetTimestamp+windowMS)
	if err != nil {
		return nil, err
	}
	messages, scanErr = scanMessages(rows)
	rows.Close()
	if scanErr != nil {
		return nil, scanErr
	}
	verified, err = signalSentAtVerifiedMapQuery(tx, messages)
	if err != nil {
		return nil, err
	}
	return pickSignalEditTarget(messages, targetAuthor, targetTimestamp, targetIsFromMe, addressesMatch, verified), nil
}

func signalMediaNeedsRepair(mediaID string, isReadable func(string) bool) bool {
	trimmed := strings.TrimSpace(mediaID)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "v2blob:") {
		return false
	}
	if isReadable != nil {
		return !isReadable(trimmed)
	}
	if strings.HasPrefix(trimmed, "signallocal:") {
		raw := strings.TrimSpace(strings.TrimPrefix(trimmed, "signallocal:"))
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil {
			return true
		}
		path := strings.TrimSpace(string(decoded))
		if path == "" {
			return true
		}
		info, err := os.Stat(path)
		return err != nil || !info.Mode().IsRegular() || info.Size() <= 0
	}
	return false
}

// ApplySignalEdit resolves the target row, updates its body/metadata, and
// bumps signal_sync_state edit provenance inside one SQLite write transaction.
func (s *Store) ApplySignalEdit(p SignalEditParams) (*Message, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	target, err := findSignalEditTargetTx(tx, p.ConversationID, p.TargetTimestamp, p.TargetAuthor, p.TargetIsFromMe, p.WindowMS, p.AddressesMatch)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, ErrSignalEditTargetNotFound
	}
	st, err := getSignalSyncStateTx(tx, target.MessageID)
	if err != nil {
		return nil, err
	}
	sameBody := strings.TrimSpace(target.Body) == strings.TrimSpace(p.Body)
	sameReply := strings.TrimSpace(p.ReplyToID) == "" || strings.TrimSpace(target.ReplyToID) == strings.TrimSpace(p.ReplyToID)
	sameMedia := strings.TrimSpace(p.MediaID) == "" || strings.TrimSpace(target.MediaID) == strings.TrimSpace(p.MediaID)
	if p.EditedAtMS > 0 && st.LiveEditedAtMS > 0 {
		if p.EditedAtMS < st.LiveEditedAtMS {
			return target, nil
		}
		if p.EditedAtMS == st.LiveEditedAtMS && (target.Edited || st.EditCount > 0) {
			updated := *target
			changed := false
			if updated.MentionsMe != p.MentionsMe {
				updated.MentionsMe = p.MentionsMe
				changed = true
			}
			if strings.TrimSpace(updated.ReplyToID) == "" && strings.TrimSpace(p.ReplyToID) != "" {
				updated.ReplyToID = strings.TrimSpace(p.ReplyToID)
				changed = true
			}
			if trimmedMedia := strings.TrimSpace(p.MediaID); trimmedMedia != "" &&
				strings.TrimSpace(updated.MediaID) != trimmedMedia &&
				signalMediaNeedsRepair(updated.MediaID, p.IsReadableMedia) {
				updated.MediaID = trimmedMedia
				if trimmedMime := strings.TrimSpace(p.MimeType); trimmedMime != "" {
					updated.MimeType = trimmedMime
				}
				updated.DecryptionKey = ""
				changed = true
			}
			if strings.TrimSpace(updated.MimeType) == "" && strings.TrimSpace(p.MimeType) != "" {
				updated.MimeType = strings.TrimSpace(p.MimeType)
				changed = true
			}
			if !changed {
				return target, nil
			}
			if err := s.upsertMessageAndIndexTx(tx, &updated); err != nil {
				return nil, err
			}
			if _, ok := parseSignalTimestampMessageID(updated.MessageID); ok && !st.SentAtVerified {
				st.SentAtVerified = true
				if err := upsertSignalSyncStateTx(tx, st); err != nil {
					return nil, err
				}
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return &updated, nil
		}
	}

	updated := *target
	updated.Body = p.Body
	updated.Edited = true
	updated.MentionsMe = p.MentionsMe
	if strings.TrimSpace(p.ReplyToID) != "" {
		updated.ReplyToID = strings.TrimSpace(p.ReplyToID)
	}
	if strings.TrimSpace(p.MediaID) != "" {
		updated.MimeType = strings.TrimSpace(p.MimeType)
		updated.MediaID = strings.TrimSpace(p.MediaID)
	}
	if err := s.upsertMessageAndIndexTx(tx, &updated); err != nil {
		return nil, err
	}
	alreadyCounted := (target.Edited || st.EditCount > 0 || st.LiveEditedAtMS > 0) && sameBody && sameReply && sameMedia
	if !alreadyCounted {
		st.EditCount++
	}
	if p.EditedAtMS > st.LiveEditedAtMS {
		st.LiveEditedAtMS = p.EditedAtMS
	}
	st.BodySynthesized = p.BodySynthesized
	st.BodySynthesizedKnown = true
	if _, ok := parseSignalTimestampMessageID(updated.MessageID); ok {
		st.SentAtVerified = true
	}
	if err := upsertSignalSyncStateTx(tx, st); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &updated, nil
}

// SetSignalBodySynthesized persists whether messageID's current body was
// synthesized as a fallback media/unsupported placeholder or written by a user.
func (s *Store) SetSignalBodySynthesized(messageID string, synthesized bool) error {
	if strings.TrimSpace(messageID) == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := getSignalSyncStateTx(tx, messageID)
	if err != nil {
		return err
	}
	st.BodySynthesized = synthesized
	st.BodySynthesizedKnown = true
	if err := upsertSignalSyncStateTx(tx, st); err != nil {
		return err
	}
	return tx.Commit()
}

func signalPlaceholderBeatsExisting(pst, est *SignalSyncState, placeholderEdited, existingEdited bool) bool {
	var pTS, eTS int64
	var pCount, eCount int
	if pst != nil {
		pTS = pst.LiveEditedAtMS
		pCount = pst.EditCount
	}
	if est != nil {
		eTS = est.LiveEditedAtMS
		eCount = est.EditCount
	}
	existingHasEdit := existingEdited || eCount > 0 || eTS > 0
	placeholderHasEdit := placeholderEdited || pCount > 0 || pTS > 0
	if !existingHasEdit {
		return placeholderHasEdit || pTS > 0
	}
	if !placeholderHasEdit {
		return false
	}
	if pTS > 0 && eTS > 0 {
		if pTS != eTS {
			return pTS > eTS
		}
		return pCount > eCount
	}
	if pTS > 0 && eTS <= 0 {
		return true
	}
	if eTS > 0 && pTS <= 0 {
		return false
	}
	return pCount > eCount
}

// UpsertSignalIncomingMessage atomically removes any superseded missing-edit
// placeholder, upserts an incoming Signal message, and records body provenance.
func (s *Store) UpsertSignalIncomingMessage(m *Message, bodySynthesized bool, deletePlaceholderID string) error {
	if m == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	existing, err := getMessageByIDQuery(tx, m.MessageID)
	if err != nil {
		return err
	}
	existingState, err := getSignalSyncStateTx(tx, m.MessageID)
	if err != nil {
		return err
	}
	var placeholderState *SignalSyncState
	keepPlaceholderBodyMeta := false
	hasDeletedPlaceholder := deletePlaceholderID != "" && deletePlaceholderID != m.MessageID
	if hasDeletedPlaceholder {
		pst, err := getSignalSyncStateTx(tx, deletePlaceholderID)
		if err != nil {
			return err
		}
		placeholderState = pst
		if pst.EditCount > 0 || pst.LiveEditedAtMS > 0 || pst.BodySynthesizedKnown {
			keepPlaceholderBodyMeta = true
		}
		if err := retargetSignalMessageReferencesTx(tx, deletePlaceholderID, m.MessageID); err != nil {
			return err
		}
		if _, err := s.deleteMessages(tx, "message_id = ?", deletePlaceholderID); err != nil {
			return err
		}
	}
	st, err := getSignalSyncStateTx(tx, m.MessageID)
	if err != nil {
		return err
	}
	preservedExistingEdit := false
	if existing != nil && (existing.Edited || existingState.EditCount > 0 || existingState.LiveEditedAtMS > 0) {
		if hasDeletedPlaceholder && !signalPlaceholderBeatsExisting(placeholderState, existingState, m.Edited, existing.Edited) && strings.TrimSpace(existing.Body) != "" {
			m.Body = existing.Body
		}
		preserveSignalCanonicalFieldsFromExisting(m, existing, st, func(id string) bool {
			return signalMessageExistsTx(tx, id)
		})
		preservedExistingEdit = true
	} else if existing != nil && hasDeletedPlaceholder && strings.TrimSpace(existing.Reactions) != "" {
		m.Reactions = MergeSignalReactionsJSONByActor(m.Reactions, existing.Reactions, st)
	}
	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return err
	}
	if (preservedExistingEdit || hasDeletedPlaceholder) && strings.TrimSpace(m.Reactions) == "" {
		if _, err := tx.Exec(`UPDATE messages SET reactions = '' WHERE message_id = ?`, m.MessageID); err != nil {
			return err
		}
	}
	if !preservedExistingEdit && (!keepPlaceholderBodyMeta || !st.BodySynthesizedKnown) {
		st.BodySynthesized = bodySynthesized
		st.BodySynthesizedKnown = true
	}
	if err := upsertSignalSyncStateTx(tx, st); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateSignalEditedMessage persists an edited Signal message atomically with
// its incremented edit provenance so lagging Desktop imports cannot revert an
// edit cycle (e.g. A -> B -> A).
func (s *Store) UpdateSignalEditedMessage(m *Message, editedAtMS int64) error {
	return s.UpdateSignalEditedMessageWithSynthesized(m, editedAtMS, false, false)
}

// UpdateSignalEditedMessageWithSynthesized persists an edited or missing-edit
// materialized Signal message atomically alongside body provenance.
func (s *Store) UpdateSignalEditedMessageWithSynthesized(m *Message, editedAtMS int64, bodySynthesized, bodySynthesizedKnown bool) error {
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
	if bodySynthesizedKnown {
		st.BodySynthesized = bodySynthesized
		st.BodySynthesizedKnown = true
	}
	if _, ok := parseSignalTimestampMessageID(m.MessageID); ok {
		st.SentAtVerified = true
	}
	if err := upsertSignalSyncStateTx(tx, st); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateSignalMessageReactions updates stored reactions for messageID (or its
// canonical row if folded) and records the acting user's live reaction state
// (or empty removal tombstone) inside the same SQLite write transaction.
func (s *Store) UpdateSignalMessageReactions(messageID, reactions, actorID, storedEmoji string, updatedAtMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	targetID := messageID
	target, err := getMessageByIDQuery(tx, targetID)
	if err != nil {
		return err
	}
	if target == nil {
		resolvedID, err := resolveSignalFoldedIDTx(tx, targetID)
		if err != nil {
			return err
		}
		if resolvedID != "" && resolvedID != targetID {
			target, err = getMessageByIDQuery(tx, resolvedID)
			if err != nil {
				return err
			}
			if target != nil {
				targetID = target.MessageID
			}
		}
	}
	if target == nil {
		return ErrMessageNotFound
	}
	actorKey := NormalizeSignalReactionActorKey(actorID)
	var st *SignalSyncState
	if actorKey != "" {
		st, err = getSignalSyncStateTx(tx, targetID)
		if err != nil {
			return err
		}
		if prev, ok := st.Reactions[actorKey]; ok && updatedAtMS > 0 && prev.UpdatedAtMS > updatedAtMS {
			return nil
		}
	}
	nextReactions := reactions
	updateReactions := true
	if strings.TrimSpace(actorID) != "" {
		computed, changed, err := UpdateSignalStoredReaction(target.Reactions, actorID, storedEmoji)
		if err != nil {
			return err
		}
		nextReactions = computed
		updateReactions = changed
	}
	if updateReactions {
		if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, nextReactions, targetID); err != nil {
			return err
		}
	}
	if actorKey != "" {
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

// SignalDesktopEditEntry pairs a Desktop edit history body with its edit timestamp.
type SignalDesktopEditEntry struct {
	Body      string
	Timestamp int64
}

// SignalDesktopReconcileOptions configures optional matching hints when
// reconciling a Signal Desktop message inside ReconcileSignalDesktopMessageWithOptions.
type SignalDesktopReconcileOptions struct {
	MatchMediaID       string
	DesktopEditBodies  []string
	DesktopEditHistory []SignalDesktopEditEntry
	HasSentAt          bool
	HasDesktopMedia    bool
	DesktopContentType string
	InitialState       *SignalSyncState
}

// SignalAttachmentPlaceholderForMIME returns Signal's fallback placeholder body
// for the given attachment MIME content type.
func SignalAttachmentPlaceholderForMIME(mimeType string) string {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return "[Photo]"
	case strings.HasPrefix(mimeType, "video/"):
		return "[Video]"
	case strings.HasPrefix(mimeType, "audio/"):
		return "[Audio]"
	default:
		return "[Attachment]"
	}
}

func isSignalMediaPlaceholderBody(body string) bool {
	switch strings.TrimSpace(body) {
	case "[Attachment]", "[Photo]", "[Video]", "[Audio]":
		return true
	default:
		return false
	}
}

func expectedDesktopPlaceholder(desktopContentType, desktopBody string, desktopBodySynthesized bool) string {
	if ct := strings.TrimSpace(desktopContentType); ct != "" {
		return SignalAttachmentPlaceholderForMIME(ct)
	}
	if desktopBodySynthesized && isSignalMediaPlaceholderBody(desktopBody) {
		return strings.TrimSpace(desktopBody)
	}
	return ""
}

func signalRowsHoldDifferentTranscripts(a, b *Message) bool {
	if a == nil || b == nil {
		return false
	}
	ta := strings.TrimSpace(a.Transcript)
	tb := strings.TrimSpace(b.Transcript)
	return ta != "" && tb != "" && ta != tb
}

func desktopCurrentBodyMatchesEditTime(
	existingEditTS int64,
	desktopBody string,
	desktopBodySynthesized bool,
	desktopEditHistory []SignalDesktopEditEntry,
	initialState *SignalSyncState,
) bool {
	if existingEditTS <= 0 {
		return true
	}
	trimmedDesktop := strings.TrimSpace(desktopBody)
	var matchedMax int64
	foundMatch := false
	for _, entry := range desktopEditHistory {
		trimmedHist := strings.TrimSpace(entry.Body)
		if trimmedHist != trimmedDesktop && !(desktopBodySynthesized && trimmedHist == "") {
			continue
		}
		foundMatch = true
		if entry.Timestamp > matchedMax {
			matchedMax = entry.Timestamp
		}
	}
	if foundMatch {
		if matchedMax <= 0 {
			return true
		}
		return matchedMax == existingEditTS
	}
	if len(desktopEditHistory) == 0 && initialState != nil && initialState.LiveEditedAtMS > 0 {
		return initialState.LiveEditedAtMS == existingEditTS
	}
	return true
}

func emptyRefBodyMatchesDesktop(
	existing *Message,
	existingState *SignalSyncState,
	desktopBody string,
	desktopSentAtMS int64,
	desktopEditHistory []SignalDesktopEditEntry,
	desktopBodySynthesized bool,
	desktopContentType string,
	hasCanonical bool,
	hasDesktopPathMedia bool,
) bool {
	if existing == nil {
		return false
	}
	aliasHasEdit := existing.Edited ||
		(existingState != nil && (existingState.EditCount > 0 || existingState.LiveEditedAtMS > 0))
	if aliasHasEdit && len(desktopEditHistory) == 0 {
		return false
	}
	if ct := strings.TrimSpace(desktopContentType); ct != "" && strings.TrimSpace(existing.MimeType) != "" {
		if SignalAttachmentPlaceholderForMIME(existing.MimeType) != SignalAttachmentPlaceholderForMIME(ct) {
			return false
		}
	}
	trimmedExisting := strings.TrimSpace(existing.Body)
	var existingEditTS int64
	if existingState != nil {
		existingEditTS = existingState.LiveEditedAtMS
	}
	hasEmptyHistory := false
	hasEmptyOriginalAtSentTime := false
	matchedHistoryRevision := false
	for _, entry := range desktopEditHistory {
		trimmedHist := strings.TrimSpace(entry.Body)
		if trimmedHist == "" {
			hasEmptyHistory = true
			if desktopSentAtMS <= 0 || entry.Timestamp <= 0 || entry.Timestamp == desktopSentAtMS {
				hasEmptyOriginalAtSentTime = true
			}
			continue
		}
		if trimmedExisting == trimmedHist &&
			(existingEditTS <= 0 || entry.Timestamp <= 0 || entry.Timestamp == existingEditTS) {
			matchedHistoryRevision = true
		}
	}
	existingIsPlaceholder := false
	if existingState != nil && existingState.BodySynthesizedKnown {
		existingIsPlaceholder = existingState.BodySynthesized
	} else if !aliasHasEdit {
		existingIsPlaceholder = isSignalMediaPlaceholderBody(trimmedExisting)
	}
	desktopHasEmptyOriginal := (desktopBodySynthesized && len(desktopEditHistory) == 0) || hasEmptyHistory
	if hasCanonical {
		desktopHasEmptyOriginal = (desktopBodySynthesized && len(desktopEditHistory) == 0) || hasEmptyOriginalAtSentTime
	}
	expectedPlaceholder := expectedDesktopPlaceholder(desktopContentType, desktopBody, desktopBodySynthesized)
	matchesPlaceholder := existingIsPlaceholder && desktopHasEmptyOriginal &&
		((expectedPlaceholder == "" && trimmedExisting == "[Attachment]") || (expectedPlaceholder != "" && trimmedExisting == expectedPlaceholder))
	if hasCanonical && (!hasDesktopPathMedia || existingIsPlaceholder || isSignalMediaPlaceholderBody(trimmedExisting)) {
		return matchesPlaceholder
	}
	if trimmedExisting == "" {
		return !aliasHasEdit || (existingState != nil && existingState.BodySynthesizedKnown && existingState.BodySynthesized)
	}
	if !desktopBodySynthesized &&
		trimmedExisting == strings.TrimSpace(desktopBody) &&
		desktopCurrentBodyMatchesEditTime(existingEditTS, desktopBody, desktopBodySynthesized, desktopEditHistory, nil) {
		return true
	}
	if matchedHistoryRevision && !hasCanonical {
		return true
	}
	return matchesPlaceholder
}

// ReconcileSignalDesktopMessage atomically checks for existing local/canonical
// matches inside a write transaction, runs prepare when an existing row is
// found, and inserts, updates, retargets references, or drops msg accordingly.
func (s *Store) ReconcileSignalDesktopMessage(
	msg *Message,
	hasSentAt bool,
	initialState *SignalSyncState,
	prepare func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (persist bool, deleteID string, nextState *SignalSyncState),
) (imported bool, updated bool, err error) {
	return s.ReconcileSignalDesktopMessageWithOptions(msg, SignalDesktopReconcileOptions{
		HasSentAt:    hasSentAt,
		InitialState: initialState,
	}, prepare)
}

// ReconcileSignalDesktopMessageWithMatchMedia behaves like
// ReconcileSignalDesktopMessage while also matching pre-upgrade unverified
// signal:local rows against matchMediaID when msg.MediaID is intentionally left
// empty (e.g., encrypted Signal Desktop attachments).
func (s *Store) ReconcileSignalDesktopMessageWithMatchMedia(
	msg *Message,
	matchMediaID string,
	hasSentAt bool,
	initialState *SignalSyncState,
	prepare func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (persist bool, deleteID string, nextState *SignalSyncState),
) (imported bool, updated bool, err error) {
	return s.ReconcileSignalDesktopMessageWithOptions(msg, SignalDesktopReconcileOptions{
		MatchMediaID: matchMediaID,
		HasSentAt:    hasSentAt,
		InitialState: initialState,
	}, prepare)
}

// ReconcileSignalDesktopMessageWithOptions behaves like
// ReconcileSignalDesktopMessageWithMatchMedia while carrying Desktop edit
// history bodies to safely constrain empty-ref alias folding.
func (s *Store) ReconcileSignalDesktopMessageWithOptions(
	msg *Message,
	opts SignalDesktopReconcileOptions,
	prepare func(existing, canonical *Message, existingState, canonicalState, state *SignalSyncState, hasMessage func(string) bool) (persist bool, deleteID string, nextState *SignalSyncState),
) (imported bool, updated bool, err error) {
	hasSentAt := opts.HasSentAt
	matchMediaID := opts.MatchMediaID
	initialState := opts.InitialState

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
		for _, candID := range []string{
			fmt.Sprintf("signal:%d", msg.TimestampMS),
			signalVerifiedOutgoingMessageID(msg.ConversationID, msg.TimestampMS),
		} {
			cand, err := getMessageByIDQuery(tx, candID)
			if err != nil {
				return false, false, err
			}
			if cand != nil && cand.ConversationID == msg.ConversationID && cand.IsFromMe && cand.SourcePlatform == "signal" {
				canonical = cand
				break
			}
		}
	}

	if hasSentAt && existing != nil && strings.HasPrefix(strings.TrimSpace(existing.SourceID), "local:") {
		existingState, err := getSignalSyncStateTx(tx, existing.MessageID)
		if err != nil {
			return false, false, err
		}
		if !existingState.SentAtVerified {
			effectiveDesktopMedia := strings.TrimSpace(matchMediaID)
			if effectiveDesktopMedia == "" {
				effectiveDesktopMedia = strings.TrimSpace(msg.MediaID)
			}
			desktopContentType := strings.TrimSpace(opts.DesktopContentType)
			if desktopContentType == "" {
				desktopContentType = strings.TrimSpace(msg.MimeType)
			}
			hasDesktopPathMedia := strings.HasPrefix(effectiveDesktopMedia, "signallocal:")
			hasDesktopAttachment := hasDesktopPathMedia || opts.HasDesktopMedia || desktopContentType != ""
			sameDesktopAttachment := hasDesktopPathMedia &&
				strings.TrimSpace(existing.MediaID) == effectiveDesktopMedia
			mismatchedAttachmentType := hasDesktopAttachment &&
				desktopContentType != "" &&
				strings.TrimSpace(existing.MimeType) != "" &&
				SignalAttachmentPlaceholderForMIME(existing.MimeType) != SignalAttachmentPlaceholderForMIME(desktopContentType)
			desktopBodySynthesized := initialState != nil && initialState.BodySynthesizedKnown && initialState.BodySynthesized
			existingMedia := strings.TrimSpace(existing.MediaID)
			eligibleAliasMedia := existingMedia == "" ||
				(canonical == nil && (!hasDesktopPathMedia || strings.HasPrefix(existingMedia, "signalatt:")))
			desktopEditHistory := opts.DesktopEditHistory
			if len(desktopEditHistory) == 0 && len(opts.DesktopEditBodies) > 0 {
				desktopEditHistory = make([]SignalDesktopEditEntry, 0, len(opts.DesktopEditBodies))
				for _, body := range opts.DesktopEditBodies {
					desktopEditHistory = append(desktopEditHistory, SignalDesktopEditEntry{Body: body})
				}
			}
			emptyRefForAttachment := hasDesktopAttachment &&
				!mismatchedAttachmentType &&
				eligibleAliasMedia &&
				emptyRefBodyMatchesDesktop(
					existing,
					existingState,
					msg.Body,
					msg.TimestampMS,
					desktopEditHistory,
					desktopBodySynthesized,
					desktopContentType,
					canonical != nil,
					hasDesktopPathMedia,
				)
			if canonical != nil {
				if (!sameDesktopAttachment && !emptyRefForAttachment) || signalRowsHoldDifferentTranscripts(existing, canonical) {
					// Never fold or delete an unverified legacy signal:local row when
					// a canonical sent row already exists; it may be a receive-time collision.
					existing = nil
				}
			} else if !sameDesktopAttachment && !emptyRefForAttachment &&
				(mismatchedAttachmentType ||
					(hasDesktopAttachment && existingMedia == "") ||
					(strings.TrimSpace(existing.Body) != "" &&
						(strings.TrimSpace(existing.Body) != strings.TrimSpace(msg.Body) ||
							!desktopCurrentBodyMatchesEditTime(existingState.LiveEditedAtMS, msg.Body, desktopBodySynthesized, desktopEditHistory, initialState)))) {
				// Preserve the incompatible unverified legacy row at signal:local and
				// promote this verified Desktop message onto a distinct verified ID.
				verifiedID := signalVerifiedOutgoingMessageID(msg.ConversationID, msg.TimestampMS)
				msg.MessageID = verifiedID
				msg.SourceID = strings.TrimPrefix(verifiedID, "signal:")
				existing = nil
			}
		}
	}

	var legacyLocalDeleteID string
	if existing == nil && canonical == nil && !hasSentAt && msg.IsFromMe && msg.SourcePlatform == "signal" && msg.TimestampMS > 0 {
		legacyID := signalLocalOutgoingMessageID(msg.ConversationID, msg.TimestampMS)
		if legacyID != msg.MessageID {
			legacyCand, err := getMessageByIDQuery(tx, legacyID)
			if err != nil {
				return false, false, err
			}
			if legacyCand != nil && legacyCand.ConversationID == msg.ConversationID && legacyCand.IsFromMe && legacyCand.SourcePlatform == "signal" &&
				strings.HasPrefix(strings.TrimSpace(legacyCand.SourceID), "local:") {
				legacyState, err := getSignalSyncStateTx(tx, legacyID)
				if err != nil {
					return false, false, err
				}
				if !legacyState.SentAtVerified && strings.TrimSpace(legacyCand.Body) == strings.TrimSpace(msg.Body) {
					existing = legacyCand
					legacyLocalDeleteID = legacyID
				}
			}
		}
	}

	if existing == nil && canonical == nil {
		dropped, err := signalDuplicateWouldBeDroppedQuery(tx, msg, hasSentAt)
		if err != nil {
			return false, false, err
		}
		if dropped {
			return false, false, nil
		}
		if err := s.upsertMessageAndIndexTx(tx, msg); err != nil {
			return false, false, err
		}
		if initialState != nil || hasSentAt {
			st := cloneSignalSyncState(initialState, msg.MessageID)
			if hasSentAt {
				st.SentAtVerified = true
			}
			if err := upsertSignalSyncStateTx(tx, st); err != nil {
				return false, false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return true, false, nil
	}

	var existingState, canonicalState, state *SignalSyncState
	if existing != nil && canonical != nil && existing.MessageID != canonical.MessageID {
		canonicalState, err = getSignalSyncStateTx(tx, canonical.MessageID)
		if err != nil {
			return false, false, err
		}
		existingState, err = getSignalSyncStateTx(tx, existing.MessageID)
		if err != nil {
			return false, false, err
		}
		existingBeatsCanonical := (existingState.LiveEditedAtMS > canonicalState.LiveEditedAtMS) ||
			(existingState.LiveEditedAtMS == canonicalState.LiveEditedAtMS && existingState.EditCount > canonicalState.EditCount)
		state = mergeSignalSyncStates(canonicalState, existingState, canonical.MessageID)
		if existingBeatsCanonical && strings.TrimSpace(existing.Body) != "" {
			canonCopy := *canonical
			canonCopy.Body = existing.Body
			canonical = &canonCopy
			canonicalState = existingState
		} else {
			state.BodySynthesized = canonicalState.BodySynthesized
			state.BodySynthesizedKnown = canonicalState.BodySynthesizedKnown
		}
	} else if canonical != nil {
		canonicalState, err = getSignalSyncStateTx(tx, canonical.MessageID)
		if err != nil {
			return false, false, err
		}
		state = cloneSignalSyncState(canonicalState, canonical.MessageID)
	} else {
		existingState, err = getSignalSyncStateTx(tx, existing.MessageID)
		if err != nil {
			return false, false, err
		}
		state = cloneSignalSyncState(existingState, existing.MessageID)
	}

	hasMessage := func(id string) bool {
		return signalMessageExistsTx(tx, id)
	}

	targetReceivedID := msg.MessageID
	targetReceivedSourceID := msg.SourceID
	persist, deleteID, nextState := prepare(existing, canonical, existingState, canonicalState, cloneSignalSyncState(state, state.MessageID), hasMessage)
	if legacyLocalDeleteID != "" {
		msg.MessageID = targetReceivedID
		msg.SourceID = targetReceivedSourceID
		deleteID = legacyLocalDeleteID
		persist = true
		if nextState == nil {
			nextState = cloneSignalSyncState(state, targetReceivedID)
		}
		nextState.SentAtVerified = false
	}
	if hasSentAt {
		if nextState == nil {
			nextState = cloneSignalSyncState(state, msg.MessageID)
		}
		nextState.SentAtVerified = true
	}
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
	CopySignalTranscript(msg, existing)
	CopySignalTranscript(msg, canonical)
	if (existing != nil && existing.Edited) || (canonical != nil && canonical.Edited) {
		msg.Edited = true
	}
	if err := s.upsertMessageAndIndexTx(tx, msg); err != nil {
		return false, false, err
	}
	if err := persistMessageTranscriptIfNonEmptyTx(tx, msg); err != nil {
		return false, false, err
	}
	if msg.Reactions == "" {
		if _, err := tx.Exec(`UPDATE messages SET reactions = '' WHERE message_id = ?`, msg.MessageID); err != nil {
			return false, false, err
		}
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
	verifiedScopedID := ""
	if p.SentTimestampMS > 0 {
		verifiedScopedID = signalVerifiedOutgoingMessageID(p.ConversationID, p.SentTimestampMS)
	} else if p.TimestampMS > 0 {
		verifiedScopedID = signalVerifiedOutgoingMessageID(p.ConversationID, p.TimestampMS)
	}

	findCompatibleByID := func(id string) (*Message, *SignalSyncState, bool, error) {
		if strings.TrimSpace(id) == "" {
			return nil, nil, false, nil
		}
		cand, err := getMessageByIDQuery(tx, id)
		if err != nil || cand == nil {
			return nil, nil, false, err
		}
		if !signalRowIsCompatibleOutgoingCandidate(cand, p.ConversationID) {
			return cand, nil, true, nil
		}
		candState, err := getSignalSyncStateTx(tx, cand.MessageID)
		if err != nil {
			return cand, nil, true, err
		}
		if signalLocalRowUnverifiedForFold(cand, candState) {
			return cand, candState, true, nil
		}
		return cand, candState, false, nil
	}

	findExactLocalCandidate := func(ids ...string) (*Message, error) {
		for _, id := range ids {
			cand, _, incompatible, err := findCompatibleByID(id)
			if err != nil {
				return nil, err
			}
			if cand != nil && !incompatible {
				return cand, nil
			}
		}
		return nil, nil
	}

	findFallbackLocalCandidate := func() (*Message, error) {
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
	foldReplacedBody := false

	foldCandidateMetadata := func(dst, localCand *Message) error {
		canonState, err := getSignalSyncStateTx(tx, dst.MessageID)
		if err != nil {
			return err
		}
		localState, err := getSignalSyncStateTx(tx, localCand.MessageID)
		if err != nil {
			return err
		}
		canonEdited := canonState.EditCount > 0 || canonState.LiveEditedAtMS > 0
		localBeatsCanon := (localState.EditCount > 0 || localState.LiveEditedAtMS > 0) &&
			(!canonEdited || localState.LiveEditedAtMS > canonState.LiveEditedAtMS ||
				(localState.LiveEditedAtMS == canonState.LiveEditedAtMS && localState.EditCount > canonState.EditCount))
		if localCand.Edited || localState.EditCount > 0 || localState.LiveEditedAtMS > 0 {
			dst.Edited = true
		}
		if strings.TrimSpace(localCand.Body) != "" && (strings.TrimSpace(dst.Body) == "" || localBeatsCanon) {
			dst.Body = localCand.Body
			foldReplacedBody = true
		}
		if strings.TrimSpace(dst.MediaID) == "" && strings.TrimSpace(localCand.MediaID) != "" {
			dst.MediaID = localCand.MediaID
			dst.MimeType = localCand.MimeType
			dst.DecryptionKey = localCand.DecryptionKey
		}
		dst.Reactions = MergeSignalReactionsJSONByActor(dst.Reactions, localCand.Reactions, mergeSignalSyncStates(canonState, localState, dst.MessageID))
		dst.ReplyToID = mergeSignalReplyTarget(dst.ReplyToID, localCand.ReplyToID, func(id string) bool {
			return signalMessageExistsTx(tx, id)
		})
		if localCand.MentionsMe {
			dst.MentionsMe = true
		}
		CopySignalTranscript(dst, localCand)
		return nil
	}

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
			var localCand *Message
			if existing != nil {
				// Canonical row already exists: fold only an exact scoped/body
				// local alias for this timestamp, never the 15s same-body fallback.
				localCand, err = findExactLocalCandidate(scopedLocalID, p.BodyLocalID, verifiedScopedID)
			} else {
				localCand, err = findExactLocalCandidate(scopedLocalID, p.BodyLocalID, verifiedScopedID)
				if err == nil && localCand == nil {
					localCand, err = findFallbackLocalCandidate()
				}
			}
			if err != nil {
				return nil, err
			}
			if existing == nil && localCand != nil {
				existing = localCand
				targetID = localCand.MessageID
			} else if existing != nil && localCand != nil && localCand.MessageID != existing.MessageID {
				foldDeleteID = localCand.MessageID
				if err := foldCandidateMetadata(existing, localCand); err != nil {
					return nil, err
				}
			}
		} else {
			// Multi-recipient send from a linked device shares one sent.Timestamp
			// across conversations; scope additional conversations cleanly without
			// overwriting an incompatible scoped row or sweeping unrelated sends.
			verifiedCand, _, verifiedIncompatible, err := findCompatibleByID(verifiedScopedID)
			if err != nil {
				return nil, err
			}
			if verifiedCand != nil && !verifiedIncompatible {
				existing = verifiedCand
				targetID = verifiedScopedID
				bodyCand, err := findExactLocalCandidate(p.BodyLocalID)
				if err != nil {
					return nil, err
				}
				if bodyCand != nil && bodyCand.MessageID != targetID {
					foldDeleteID = bodyCand.MessageID
					if err := foldCandidateMetadata(existing, bodyCand); err != nil {
						return nil, err
					}
				}
			} else {
				scopedCand, _, scopedIncompatible, err := findCompatibleByID(scopedLocalID)
				if err != nil {
					return nil, err
				}
				if scopedCand != nil && scopedIncompatible {
					targetID = verifiedScopedID
					if targetID == "" {
						targetID = p.BodyLocalID
					}
					bodyCand, err := findExactLocalCandidate(p.BodyLocalID)
					if err != nil {
						return nil, err
					}
					if bodyCand != nil {
						existing = bodyCand
						if targetID != "" && bodyCand.MessageID != targetID {
							foldDeleteID = bodyCand.MessageID
						} else if targetID == "" {
							targetID = bodyCand.MessageID
						}
					}
				} else if scopedCand != nil {
					existing = scopedCand
					targetID = scopedLocalID
					bodyCand, err := findExactLocalCandidate(p.BodyLocalID)
					if err != nil {
						return nil, err
					}
					if bodyCand != nil && bodyCand.MessageID != targetID {
						foldDeleteID = bodyCand.MessageID
						if err := foldCandidateMetadata(existing, bodyCand); err != nil {
							return nil, err
						}
					}
				} else {
					targetID = scopedLocalID
					if targetID == "" {
						targetID = p.BodyLocalID
					}
					localCand, err := findExactLocalCandidate(p.BodyLocalID)
					if err == nil && localCand == nil {
						localCand, err = findFallbackLocalCandidate()
					}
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
			localCand, err := findExactLocalCandidate(scopedLocalID, p.BodyLocalID, verifiedScopedID)
			if err == nil && localCand == nil {
				localCand, err = findFallbackLocalCandidate()
			}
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
	if existing != nil {
		replyToID = mergeSignalReplyTarget(replyToID, existing.ReplyToID, func(id string) bool {
			return signalMessageExistsTx(tx, id)
		})
	}

	var existingState *SignalSyncState
	if existing != nil {
		existingState, err = getSignalSyncStateTx(tx, existing.MessageID)
		if err != nil {
			return nil, err
		}
	}
	if foldDeleteID != "" && foldDeleteID != targetID {
		foldState, err := getSignalSyncStateTx(tx, foldDeleteID)
		if err != nil {
			return nil, err
		}
		var origSynthesized, origKnown bool
		if existingState != nil {
			origSynthesized = existingState.BodySynthesized
			origKnown = existingState.BodySynthesizedKnown
		}
		existingState = mergeSignalSyncStates(existingState, foldState, targetID)
		if !foldReplacedBody {
			existingState.BodySynthesized = origSynthesized
			existingState.BodySynthesizedKnown = origKnown
		}
	}
	var placeholderState *SignalSyncState
	if placeholder != nil {
		placeholderState, err = getSignalSyncStateTx(tx, placeholder.MessageID)
		if err != nil {
			return nil, err
		}
	}

	finalBody := effectiveBody
	finalBodySynthesized := bodyIsPlaceholder
	finalBodySynthesizedKnown := true
	if existing != nil && strings.TrimSpace(existing.Body) != "" {
		existingPlaceholder := strings.TrimSpace(existing.Body) == repairedSignalBlankMessageBody
		if existingState != nil && existingState.BodySynthesizedKnown {
			existingPlaceholder = existingState.BodySynthesized
		}
		existingBeatsPlaceholder := placeholder != nil &&
			(existing.Edited || (existingState != nil && (existingState.EditCount > 0 || existingState.LiveEditedAtMS > 0))) &&
			!signalPlaceholderBeatsExisting(
				placeholderState,
				existingState,
				placeholder.Edited || (placeholderState != nil && (placeholderState.EditCount > 0 || placeholderState.LiveEditedAtMS > 0)),
				existing.Edited,
			)
		if bodyIsPlaceholder || !existingPlaceholder || existingBeatsPlaceholder {
			finalBody = existing.Body
			finalBodySynthesized = existingPlaceholder
			if existingState != nil && existingState.BodySynthesizedKnown {
				finalBodySynthesizedKnown = true
			} else if p.IsPlaceholderBody == nil || !p.IsPlaceholderBody(existing.Body, existing.MediaID, existing.MimeType) {
				finalBodySynthesizedKnown = true
			} else if !bodyIsPlaceholder && strings.TrimSpace(existing.Body) == strings.TrimSpace(effectiveBody) {
				finalBodySynthesized = false
				finalBodySynthesizedKnown = true
			} else {
				finalBodySynthesizedKnown = false
			}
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
	mergedReactionState := mergeSignalSyncStates(existingState, placeholderState, targetID)
	if existing != nil {
		if strings.TrimSpace(existing.SenderName) != "" {
			msg.SenderName = existing.SenderName
		}
		if strings.TrimSpace(existing.SenderNumber) != "" {
			msg.SenderNumber = existing.SenderNumber
		}
		if existing.Edited {
			msg.Edited = true
		}
		if existing.MentionsMe {
			msg.MentionsMe = true
		}
		msg.Reactions = MergeSignalReactionsJSONByActor(msg.Reactions, existing.Reactions, mergedReactionState)
		CopySignalTranscript(msg, existing)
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
		placeholderHasEdit := placeholder.Edited || (placeholderState != nil && (placeholderState.EditCount > 0 || placeholderState.LiveEditedAtMS > 0))
		if placeholderHasEdit {
			msg.Edited = true
		}
		placeholderWinsBody := existing == nil ||
			signalPlaceholderBeatsExisting(placeholderState, existingState, placeholderHasEdit, existing.Edited)
		if tb := strings.TrimSpace(placeholder.Body); tb != "" && (strings.TrimSpace(msg.Body) == "" || placeholderWinsBody) {
			msg.Body = tb
			if placeholderState != nil && placeholderState.BodySynthesizedKnown {
				finalBodySynthesized = placeholderState.BodySynthesized
			} else {
				finalBodySynthesized = false
			}
			finalBodySynthesizedKnown = true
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
		msg.Reactions = MergeSignalReactionsJSONByActor(msg.Reactions, placeholder.Reactions, mergedReactionState)
		CopySignalTranscript(msg, placeholder)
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
	if strings.TrimSpace(msg.Reactions) == "" {
		if _, err := tx.Exec(`UPDATE messages SET reactions = '' WHERE message_id = ?`, msg.MessageID); err != nil {
			return nil, err
		}
	}
	if err := persistMessageTranscriptIfNonEmptyTx(tx, msg); err != nil {
		return nil, err
	}
	nextState, err := getSignalSyncStateTx(tx, msg.MessageID)
	if err != nil {
		return nil, err
	}
	nextState = mergeSignalSyncStates(nextState, existingState, msg.MessageID)
	if placeholderState != nil {
		nextState = mergeSignalSyncStates(nextState, placeholderState, msg.MessageID)
	}
	if p.SentTimestampMS > 0 {
		nextState.SentAtVerified = true
	}
	nextState.BodySynthesized = finalBodySynthesized
	nextState.BodySynthesizedKnown = finalBodySynthesizedKnown
	if err := upsertSignalSyncStateTx(tx, nextState); err != nil {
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
