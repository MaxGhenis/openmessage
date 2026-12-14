package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

const signalCanonicalNumericIDExpr = `(message_id GLOB 'signal:*' AND substr(message_id, 8) GLOB '[1-9]*' AND substr(message_id, 8) NOT GLOB '*[^0-9]*')`

const signalDedupeBodyExpr = `(CASE
	WHEN TRIM(body) IN ('', '[Photo]', '[Video]', '[Audio]', '[Attachment]', '[Sticker]') THEN ''
	ELSE TRIM(body)
END)`

const signalDuplicateBase = `
	SELECT
		message_id,
		conversation_id,
		(is_from_me != 0) AS outgoing,
		CASE WHEN is_from_me != 0 THEN '' ELSE sender_number END AS dedupe_sender,
		timestamp_ms,
		edited,
		reactions,
		body,
		` + signalDedupeBodyExpr + ` AS dedupe_body,
		MAX(edited != 0) OVER (
			PARTITION BY
				conversation_id,
				(is_from_me != 0),
				CASE WHEN is_from_me != 0 THEN '' ELSE sender_number END,
				timestamp_ms
		) AS has_edited
	FROM messages
	WHERE source_platform = 'signal'
		AND timestamp_ms > 0
		AND (is_from_me != 0 OR sender_number != '')`

// signalDuplicateRanks ranks Signal rows that belong to the same message
// duplicate group, best first: edited rows first, then canonical numeric
// signal:<ts> IDs, then most reactions, then longest body, then lowest
// message_id.
//
// Incoming rows without a sender_number are excluded so senderless incoming
// group messages never collide with outgoing rows or with one another. Outgoing
// rows share one sender bucket so an empty sender (e.g. legacy/CLI import or an
// unlinked projection) aligns with the account's own address. Unedited rows
// with distinct non-placeholder bodies are kept separate so distinct messages
// that share a millisecond are not deleted.
const signalDuplicateRanks = `
	SELECT
		message_id,
		conversation_id,
		outgoing,
		dedupe_sender,
		timestamp_ms,
		CASE WHEN outgoing = 0 OR has_edited != 0 THEN '' ELSE dedupe_body END AS group_body,
		ROW_NUMBER() OVER (
			PARTITION BY
				conversation_id,
				outgoing,
				dedupe_sender,
				timestamp_ms,
				CASE WHEN outgoing = 0 OR has_edited != 0 THEN '' ELSE dedupe_body END
			ORDER BY
				(edited != 0) DESC,
				` + signalCanonicalNumericIDExpr + ` DESC,
				length(reactions) DESC,
				length(body) DESC,
				message_id ASC
		) AS rn
	FROM (` + signalDuplicateBase + `)`

type signalDedupeGroupKey struct {
	conversationID string
	outgoing       bool
	dedupeSender   string
	timestampMS    int64
	groupBody      string
}

type signalDedupeGroup struct {
	winner     *Message
	origWinner Message
	losers     []*Message
}

// dedupeSignalMessages merges unique metadata and references from losing Signal
// duplicates into the winning row of each group and deletes the duplicates with
// their search index entries. With nothing to inspect, which is the usual case,
// it only reads the Signal identity indexes.
func (s *Store) dedupeSignalMessages() error {
	var foundOutgoing bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal' AND timestamp_ms > 0 AND is_from_me != 0
			GROUP BY conversation_id, timestamp_ms
			HAVING count(*) > 1
		)`).Scan(&foundOutgoing); err != nil {
		return err
	}
	var foundIncoming bool
	if !foundOutgoing {
		if err := s.db.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM messages
				WHERE source_platform = 'signal' AND timestamp_ms > 0
					AND is_from_me = 0 AND sender_number != ''
				GROUP BY conversation_id, sender_number, timestamp_ms
				HAVING count(*) > 1
			)`).Scan(&foundIncoming); err != nil {
			return err
		}
	}
	if !foundOutgoing && !foundIncoming {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`
		WITH ranked AS (` + signalDuplicateRanks + `),
		dup_groups AS (
			SELECT DISTINCT conversation_id, outgoing, dedupe_sender, timestamp_ms, group_body
			FROM ranked
			WHERE rn > 1
		)
		SELECT
			r.conversation_id, r.outgoing, r.dedupe_sender, r.timestamp_ms, r.group_body, r.rn,
			` + qualifiedMessageColumns("m") + `
		FROM ranked r
		JOIN dup_groups d
			ON r.conversation_id = d.conversation_id
			AND r.outgoing = d.outgoing
			AND r.dedupe_sender = d.dedupe_sender
			AND r.timestamp_ms = d.timestamp_ms
			AND r.group_body = d.group_body
		JOIN messages m ON m.message_id = r.message_id
		ORDER BY r.conversation_id, r.outgoing, r.dedupe_sender, r.timestamp_ms, r.group_body, r.rn ASC`)
	if err != nil {
		return err
	}

	var groups []*signalDedupeGroup
	groupIndex := map[signalDedupeGroupKey]*signalDedupeGroup{}
	for rows.Next() {
		var (
			key         signalDedupeGroupKey
			outgoingInt int
			rn          int
			m           = &Message{}
		)
		scanArgs := append(
			[]any{&key.conversationID, &outgoingInt, &key.dedupeSender, &key.timestampMS, &key.groupBody, &rn},
			messageScanTargets(m)...,
		)
		if err := rows.Scan(scanArgs...); err != nil {
			rows.Close()
			return err
		}
		key.outgoing = outgoingInt != 0
		g := groupIndex[key]
		if g == nil {
			g = &signalDedupeGroup{}
			groupIndex[key] = g
			groups = append(groups, g)
		}
		if rn == 1 && g.winner == nil {
			g.winner = m
			g.origWinner = *m
		} else {
			g.losers = append(g.losers, m)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if len(groups) == 0 {
		return nil
	}

	var loserIDs []string
	loserToWinner := map[string]string{}
	for _, g := range groups {
		if g.winner == nil || len(g.losers) == 0 {
			continue
		}
		for _, loser := range g.losers {
			mergeSignalDuplicateIntoWinner(g.winner, loser)
			loserIDs = append(loserIDs, loser.MessageID)
			loserToWinner[loser.MessageID] = g.winner.MessageID
			if err := migrateMessageReferencesTx(tx, loser.MessageID, g.winner.MessageID); err != nil {
				return err
			}
			if g.winner.ReplyToID == loser.MessageID || g.winner.ReplyToID == g.winner.MessageID {
				g.winner.ReplyToID = ""
			}
		}
	}
	if len(loserIDs) == 0 {
		return nil
	}

	// Rewrite any in-memory winner.ReplyToID that pointed to a deleted loser
	// from another duplicate group before persistMergedSignalWinnerTx writes it.
	for _, g := range groups {
		if g.winner == nil || len(g.losers) == 0 || g.winner.ReplyToID == "" {
			continue
		}
		for steps := 0; steps < len(loserToWinner); steps++ {
			next, ok := loserToWinner[g.winner.ReplyToID]
			if !ok {
				break
			}
			g.winner.ReplyToID = next
		}
		if g.winner.ReplyToID == g.winner.MessageID {
			g.winner.ReplyToID = ""
		}
	}

	// Delete losers before updating winners so transferring a unique source_id
	// onto a winner cannot collide with idx_messages_source.
	if err := deleteMessageIDsTx(s, tx, loserIDs); err != nil {
		return err
	}

	for _, g := range groups {
		if g.winner == nil || len(g.losers) == 0 {
			continue
		}
		if err := s.persistMergedSignalWinnerTx(tx, g.winner, g.origWinner); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func mergeSignalDuplicateIntoWinner(winner, loser *Message) {
	if winner == nil || loser == nil {
		return
	}
	if winner.SenderName == "" && loser.SenderName != "" {
		winner.SenderName = loser.SenderName
	}
	if winner.SenderNumber == "" && loser.SenderNumber != "" {
		winner.SenderNumber = loser.SenderNumber
	}
	if !winner.Edited && strings.TrimSpace(winner.Body) == "" && strings.TrimSpace(loser.Body) != "" {
		winner.Body = loser.Body
	}
	winner.Reactions = MergeSignalReactionsJSON(winner.Reactions, loser.Reactions)
	if winner.ReplyToID == "" && loser.ReplyToID != "" &&
		loser.ReplyToID != winner.MessageID && loser.ReplyToID != loser.MessageID {
		winner.ReplyToID = loser.ReplyToID
	}
	if winner.MediaID == "" && loser.MediaID != "" {
		winner.MediaID = loser.MediaID
		if winner.MimeType == "" {
			winner.MimeType = loser.MimeType
		}
		if winner.DecryptionKey == "" {
			winner.DecryptionKey = loser.DecryptionKey
		}
	} else if winner.MimeType == "" && loser.MimeType != "" {
		winner.MimeType = loser.MimeType
	}
	if winner.Transcript == "" && loser.Transcript != "" {
		winner.Transcript = loser.Transcript
		winner.TranscribedAtMS = loser.TranscribedAtMS
		winner.TranscriptModel = loser.TranscriptModel
	}
	winner.MentionsMe = winner.MentionsMe || loser.MentionsMe
	if winner.SourceID == "" && loser.SourceID != "" {
		winner.SourceID = loser.SourceID
	}
}

func (s *Store) persistMergedSignalWinnerTx(tx *sql.Tx, winner *Message, orig Message) error {
	if *winner == orig {
		return nil
	}
	updateWinner := func(includeBody bool) error {
		assignments := []string{
			"sender_name = ?",
			"sender_number = ?",
			"mentions_me = ?",
			"media_id = ?",
			"mime_type = ?",
			"decryption_key = ?",
			"reactions = ?",
			"reply_to_id = ?",
			"source_id = ?",
			"transcript = ?",
			"transcribed_at = ?",
			"transcript_model = ?",
		}
		args := []any{
			winner.SenderName,
			winner.SenderNumber,
			winner.MentionsMe,
			winner.MediaID,
			winner.MimeType,
			winner.DecryptionKey,
			winner.Reactions,
			winner.ReplyToID,
			winner.SourceID,
			winner.Transcript,
			winner.TranscribedAtMS,
			winner.TranscriptModel,
		}
		if includeBody {
			assignments = append(assignments, "body = ?")
			args = append(args, winner.Body)
		}
		args = append(args, winner.MessageID)
		_, err := tx.Exec(`UPDATE messages SET `+strings.Join(assignments, ", ")+` WHERE message_id = ?`, args...)
		return err
	}
	if winner.Body != orig.Body {
		return s.withSearchIndexSyncTx(tx, winner.MessageID, func(existed bool) (bool, error) {
			if !existed {
				return false, nil
			}
			err := updateWinner(true)
			return err == nil, err
		})
	}
	// Omit body from SET so trg_messages_search_index_update does not mark
	// search_index_state dirty when only non-indexed metadata changed.
	return updateWinner(false)
}

func deleteMessageIDsTx(s *Store, tx *sql.Tx, ids []string) error {
	const batchSize = 500
	for start := 0; start < len(ids); start += batchSize {
		end := min(start+batchSize, len(ids))
		batch := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		if _, err := s.deleteMessages(tx, fmt.Sprintf("message_id IN (%s)", placeholders), args...); err != nil {
			return err
		}
	}
	return nil
}

// MergeSignalReactionsJSON merges reaction entries from incomingJSON into
// existingJSON without duplicating actors or dropping unattributed counts.
func MergeSignalReactionsJSON(existingJSON, incomingJSON string) string {
	existingTrimmed := strings.TrimSpace(existingJSON)
	incomingTrimmed := strings.TrimSpace(incomingJSON)
	if incomingTrimmed == "" {
		return existingJSON
	}
	if existingTrimmed == "" {
		return incomingJSON
	}
	var existing, incoming []tapbackReaction
	if err := json.Unmarshal([]byte(existingTrimmed), &existing); err != nil {
		return existingJSON
	}
	if err := json.Unmarshal([]byte(incomingTrimmed), &incoming); err != nil {
		return existingJSON
	}

	type mergedEntry struct {
		emoji        string
		actors       []string
		unattributed int
	}
	var order []string
	byEmoji := map[string]*mergedEntry{}
	add := func(list []tapbackReaction) {
		for _, item := range list {
			emoji := strings.TrimSpace(item.Emoji)
			if emoji == "" || item.Count <= 0 {
				continue
			}
			entry := byEmoji[emoji]
			if entry == nil {
				entry = &mergedEntry{emoji: emoji}
				byEmoji[emoji] = entry
				order = append(order, emoji)
			}
			uniqueItemActors := 0
			seenItem := map[string]struct{}{}
			for _, actor := range item.Actors {
				actor = strings.TrimSpace(actor)
				if actor == "" {
					continue
				}
				if _, ok := seenItem[actor]; !ok {
					seenItem[actor] = struct{}{}
					uniqueItemActors++
				}
				if indexOfString(entry.actors, actor) < 0 {
					entry.actors = append(entry.actors, actor)
				}
			}
			if itemUnattributed := item.Count - uniqueItemActors; itemUnattributed > entry.unattributed {
				entry.unattributed = itemUnattributed
			}
		}
	}
	add(existing)
	add(incoming)

	if len(order) == 0 {
		return existingJSON
	}
	merged := make([]tapbackReaction, 0, len(order))
	for _, emoji := range order {
		entry := byEmoji[emoji]
		count := len(entry.actors) + entry.unattributed
		if count <= 0 {
			continue
		}
		merged = append(merged, tapbackReaction{
			Emoji:  entry.emoji,
			Count:  count,
			Actors: entry.actors,
		})
	}
	if len(merged) == 0 {
		return ""
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return existingJSON
	}
	return string(b)
}

func isCanonicalSignalNumericID(messageID string) int {
	raw, ok := strings.CutPrefix(messageID, "signal:")
	if !ok || raw == "" || raw[0] < '1' || raw[0] > '9' {
		return 0
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0
		}
	}
	return 1
}

// SignalDedupeBody normalizes a Signal message body for duplicate matching,
// collapsing empty bodies and attachment placeholders into "".
func SignalDedupeBody(body string) string {
	trimmed := strings.Trim(body, " ")
	switch trimmed {
	case "", "[Photo]", "[Video]", "[Audio]", "[Attachment]", "[Sticker]":
		return ""
	default:
		return trimmed
	}
}

// SignalDuplicateWouldBeDropped reports whether a new row for m would lose to
// a stored row in dedupeSignalMessages, which would delete it at the next
// store open. Callers check it before inserting a message under an ID the
// store doesn't hold yet. It compares lengths in SQL, as the ranking does, so
// both count characters the same way.
func (s *Store) SignalDuplicateWouldBeDropped(m *Message) (bool, error) {
	if m == nil || m.SourcePlatform != "signal" || m.TimestampMS <= 0 {
		return false, nil
	}
	if !m.IsFromMe && m.SenderNumber == "" {
		return false, nil
	}
	outgoingInt := 0
	if m.IsFromMe {
		outgoingInt = 1
	}
	editedInt := 0
	if m.Edited {
		editedInt = 1
	}
	canonInt := isCanonicalSignalNumericID(m.MessageID)
	dedupeBody := SignalDedupeBody(m.Body)

	var dropped bool
	err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal'
				AND conversation_id = ?
				AND (is_from_me != 0) = ?
				AND (? != 0 OR sender_number = ?)
				AND timestamp_ms = ?
				AND (is_from_me != 0 OR sender_number != '')
				AND message_id != ?
				AND (
					? = 0
					OR edited != 0
					OR (? = 0 AND `+signalDedupeBodyExpr+` = ?)
				)
				AND ((edited != 0) > ?
					OR ((edited != 0) = ?
						AND (`+signalCanonicalNumericIDExpr+` > ?
							OR (`+signalCanonicalNumericIDExpr+` = ?
								AND (length(reactions) > length(?)
									OR (length(reactions) = length(?)
										AND (length(body) > length(?)
											OR (length(body) = length(?) AND message_id < ?))))))))
		)`,
		m.ConversationID,
		outgoingInt,
		outgoingInt, m.SenderNumber,
		m.TimestampMS,
		m.MessageID,
		outgoingInt,
		editedInt, dedupeBody,
		editedInt, editedInt,
		canonInt, canonInt,
		m.Reactions, m.Reactions,
		m.Body, m.Body, m.MessageID,
	).Scan(&dropped)
	return dropped, err
}
