package db

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

const signalDedupeSenderExpr = `CASE WHEN is_from_me = 1 THEN '' ELSE sender_number END`

const signalDedupeWireTSExpr = `CASE
	WHEN is_from_me = 1 AND source_id != '' AND source_id NOT GLOB '*[^0-9]*' AND CAST(source_id AS INTEGER) > 0
		THEN CAST(source_id AS INTEGER)
	WHEN is_from_me = 1 AND substr(source_id, 1, 5) = 'sent:' AND substr(source_id, 6) != '' AND substr(source_id, 6) NOT GLOB '*[^0-9]*' AND CAST(substr(source_id, 6) AS INTEGER) > 0
		THEN CAST(substr(source_id, 6) AS INTEGER)
	WHEN is_from_me = 1 AND substr(message_id, 1, 7) = 'signal:' AND substr(message_id, 8) != '' AND substr(message_id, 8) NOT GLOB '*[^0-9]*' AND CAST(substr(message_id, 8) AS INTEGER) > 0
		THEN CAST(substr(message_id, 8) AS INTEGER)
	ELSE timestamp_ms
END`

const signalDedupePriorityExpr = `CASE
	WHEN is_from_me = 1 AND message_id = 'signal:' || CAST((` + signalDedupeWireTSExpr + `) AS TEXT) THEN 0
	WHEN is_from_me = 1 AND (
		(source_id != '' AND source_id NOT GLOB '*[^0-9]*' AND CAST(source_id AS INTEGER) > 0)
		OR (substr(source_id, 1, 5) = 'sent:' AND substr(source_id, 6) != '' AND substr(source_id, 6) NOT GLOB '*[^0-9]*' AND CAST(substr(source_id, 6) AS INTEGER) > 0)
		OR substr(source_id, 1, 11) = 'sent-local:'
	) THEN 1
	WHEN is_from_me = 1 AND (
		substr(message_id, 1, 13) = 'signal:local:'
		OR substr(message_id, 1, 16) = 'signal:received:'
		OR substr(source_id, 1, 6) = 'local:'
		OR substr(source_id, 1, 9) = 'received:'
	) THEN 3
	ELSE 2
END`

// signalDuplicateRanks ranks Signal rows that share a conversation, sender
// (normalized across outgoing rows), and wire/message timestamp: canonical
// outgoing "signal:<wire_ts>" first (0), confirmed anchored outgoing rows next
// (1), regular rows next (2), and unanchored "signal:local:..."/"received:..."
// aliases last (3); within each tier, edited rows, then most reactions, then
// longest body, then lowest message_id wins.
const signalDuplicateRanks = `
	SELECT
		message_id,
		conversation_id AS part_conv,
		is_from_me AS part_from_me,
		(` + signalDedupeSenderExpr + `) AS part_sender,
		(` + signalDedupeWireTSExpr + `) AS part_ts,
		COUNT(*) OVER (
			PARTITION BY conversation_id, is_from_me, (` + signalDedupeSenderExpr + `), (` + signalDedupeWireTSExpr + `)
		) AS grp_count,
		ROW_NUMBER() OVER (
			PARTITION BY conversation_id, is_from_me, (` + signalDedupeSenderExpr + `), (` + signalDedupeWireTSExpr + `)
			ORDER BY (` + signalDedupePriorityExpr + `) ASC, (edited != 0) DESC, length(reactions) DESC, length(body) DESC, message_id ASC
		) AS rn
	FROM messages
	WHERE source_platform = 'signal' AND timestamp_ms > 0`

// dedupeSignalMessages keeps the best-ranked row of each group of Signal rows
// that share a conversation, sender and timestamp, and deletes the rest with
// their search index entries. It also repairs any legacy "signal:local:..."
// rows still holding bare numeric source_id values.
func (s *Store) dedupeSignalMessages() error {
	// Fast pre-checks avoid sorting every Signal row on normal store opens.
	var hasIncomingOrExactDup bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal' AND timestamp_ms > 0
			GROUP BY conversation_id, sender_number, timestamp_ms
			HAVING count(*) > 1
		)`).Scan(&hasIncomingOrExactDup); err != nil {
		return err
	}
	var hasOutgoingDup bool
	if !hasIncomingOrExactDup {
		if err := s.db.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM messages
				WHERE source_platform = 'signal' AND is_from_me = 1 AND timestamp_ms > 0
				GROUP BY conversation_id, (` + signalDedupeWireTSExpr + `)
				HAVING count(*) > 1
			)`).Scan(&hasOutgoingDup); err != nil {
			return err
		}
	}
	hasDups := hasIncomingOrExactDup || hasOutgoingDup

	var hasSquatters bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal'
			  AND substr(message_id, 1, 13) = 'signal:local:'
			  AND source_id != ''
			  AND source_id NOT GLOB '*[^0-9]*'
			  AND CAST(source_id AS INTEGER) > 0
		)`).Scan(&hasSquatters); err != nil {
		return err
	}
	if !hasDups && !hasSquatters {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	wasClean := false
	if s.ftsEnabled {
		wasClean, err = searchIndexClean(tx)
		if err != nil {
			return err
		}
	}

	if hasDups {
		pres, err := collectSignalDedupePreservations(tx)
		if err != nil {
			return err
		}
		retargetMap := make(map[string]string, len(pres.replyRetargets))
		for _, pair := range pres.replyRetargets {
			retargetMap[pair.loserID] = pair.winnerID
		}
		resolveRetarget := func(id string) string {
			if id == "" {
				return ""
			}
			cur := id
			for steps := 0; steps < len(retargetMap); steps++ {
				next, ok := retargetMap[cur]
				if !ok || next == "" || next == cur {
					break
				}
				cur = next
			}
			return cur
		}
		for _, upgrade := range pres.winnerUpgrades {
			replyTo := resolveRetarget(upgrade.replyTo)
			var beforeRowID int64
			if upgrade.bodyChanged && s.ftsEnabled {
				beforeRowID, _, _, err = storedMessageBodyAndRowIDTx(tx, upgrade.messageID)
				if err != nil {
					return err
				}
			}
			if _, err := tx.Exec(`
				UPDATE messages
				SET status = ?,
					reactions = ?,
					reply_to_id = ?,
					body = ?,
					media_id = ?,
					mime_type = ?,
					decryption_key = ?,
					transcript = ?,
					transcribed_at = ?,
					transcript_model = ?
				WHERE message_id = ?
			`, upgrade.status, upgrade.reactions, replyTo, upgrade.body, upgrade.mediaID, upgrade.mimeType, upgrade.decryptionKey, upgrade.transcript, upgrade.transcribedAt, upgrade.transcriptModel, upgrade.messageID); err != nil {
				return err
			}
			if upgrade.bodyChanged {
				afterRowID := beforeRowID
				if s.ftsEnabled {
					afterRowID, _, err = messageSearchBodyAndRowIDTx(tx, upgrade.messageID)
					if err != nil {
						return err
					}
				}
				if err := s.updateMessageSearchIndex(tx, upgrade.messageID, true, wasClean, beforeRowID, upgrade.origBody, afterRowID, upgrade.body); err != nil {
					return err
				}
			}
		}
		if wasClean {
			// Restore clean state before deleteMessages/repair so they still see
			// searchIndexClean == true and incrementally maintain messages_fts_v2.
			if err := markSearchIndexCleanTx(tx); err != nil {
				return err
			}
		}
		for _, pair := range pres.replyRetargets {
			if _, err := tx.Exec(`UPDATE messages SET reply_to_id = ? WHERE reply_to_id = ?`, pair.winnerID, pair.loserID); err != nil {
				return err
			}
		}
		const deleteBatchSize = 500
		for start := 0; start < len(pres.loserIDs); start += deleteBatchSize {
			end := start + deleteBatchSize
			if end > len(pres.loserIDs) {
				end = len(pres.loserIDs)
			}
			batch := pres.loserIDs[start:end]
			placeholders := strings.TrimRight(strings.Repeat("?,", len(batch)), ",")
			args := make([]any, len(batch))
			for i, id := range batch {
				args[i] = id
			}
			if _, err := s.deleteMessages(tx, `message_id IN (`+placeholders+`)`, args...); err != nil {
				return err
			}
		}
		for _, transfer := range pres.sourceTransfers {
			var taken bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM messages WHERE source_platform = 'signal' AND source_id = ? AND source_id != '')`, transfer.sourceID).Scan(&taken); err != nil {
				return err
			}
			if taken {
				continue
			}
			if _, err := tx.Exec(`UPDATE messages SET source_id = ? WHERE message_id = ?`, transfer.sourceID, transfer.messageID); err != nil {
				return err
			}
		}
	}
	if err := s.repairSquattingSignalLocalRowsTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type signalDedupeWinnerUpgrade struct {
	messageID       string
	status          string
	reactions       string
	replyTo         string
	body            string
	origBody        string
	bodyChanged     bool
	mediaID         string
	mimeType        string
	decryptionKey   string
	transcript      string
	transcribedAt   int64
	transcriptModel string
}

type signalDedupeSourceTransfer struct {
	messageID string
	sourceID  string
}

type signalDedupeReplyRetarget struct {
	loserID  string
	winnerID string
}

type signalDedupePreservations struct {
	winnerUpgrades  []signalDedupeWinnerUpgrade
	sourceTransfers []signalDedupeSourceTransfer
	replyRetargets  []signalDedupeReplyRetarget
	loserIDs        []string
}

func collectSignalDedupePreservations(tx *sql.Tx) (signalDedupePreservations, error) {
	rows, err := tx.Query(`
		WITH ranked AS (` + signalDuplicateRanks + `)
		SELECT r.part_conv, r.part_from_me, r.part_sender, r.part_ts, r.rn, r.message_id,
		       m.sender_number, (m.edited != 0), m.status, m.source_id, m.reactions, m.reply_to_id, m.body, m.media_id, m.mime_type, m.decryption_key,
		       m.transcript, m.transcribed_at, m.transcript_model
		FROM ranked r
		JOIN messages m ON m.message_id = r.message_id
		WHERE r.grp_count > 1
		ORDER BY r.part_conv, r.part_from_me, r.part_sender, r.part_ts, r.rn ASC
	`)
	if err != nil {
		return signalDedupePreservations{}, err
	}
	defer rows.Close()

	type groupKey struct {
		convID string
		fromMe bool
		sender string
		ts     int64
	}
	type groupState struct {
		winnerID              string
		winnerFromMe          bool
		winnerSender          string
		winnerEdited          bool
		winnerStatus          string
		winnerSourceID        string
		winnerReact           string
		winnerReplyTo         string
		winnerBody            string
		winnerMediaID         string
		winnerMIME            string
		winnerDecKey          string
		winnerTranscript      string
		winnerTranscribedAt   int64
		winnerTranscriptModel string

		bestStatus          string
		bestSourceID        string
		bestReactions       string
		bestReplyTo         string
		bestBody            string
		bestMediaID         string
		bestMIME            string
		bestDecKey          string
		bestTranscript      string
		bestTranscribedAt   int64
		bestTranscriptModel string
		loserIDs            []string
	}
	groups := map[groupKey]*groupState{}
	var order []groupKey
	for rows.Next() {
		var key groupKey
		var rn int
		var senderNumber, msgID, status, sourceID, reactions, replyTo, body, mediaID, mimeType, decKey string
		var transcript, transcriptModel string
		var edited bool
		var transcribedAt int64
		if err := rows.Scan(
			&key.convID, &key.fromMe, &key.sender, &key.ts, &rn, &msgID,
			&senderNumber, &edited, &status, &sourceID, &reactions, &replyTo, &body, &mediaID, &mimeType, &decKey,
			&transcript, &transcribedAt, &transcriptModel,
		); err != nil {
			return signalDedupePreservations{}, err
		}
		st := groups[key]
		if st == nil {
			st = &groupState{}
			groups[key] = st
			order = append(order, key)
		}
		if rn == 1 {
			st.winnerID = msgID
			st.winnerFromMe = key.fromMe
			st.winnerSender = senderNumber
			st.winnerEdited = edited
			st.winnerStatus = status
			st.winnerSourceID = strings.TrimSpace(sourceID)
			st.winnerReact = reactions
			st.winnerReplyTo = replyTo
			st.winnerBody = body
			st.winnerMediaID = mediaID
			st.winnerMIME = mimeType
			st.winnerDecKey = decKey
			st.winnerTranscript = transcript
			st.winnerTranscribedAt = transcribedAt
			st.winnerTranscriptModel = transcriptModel

			st.bestStatus = status
			st.bestReactions = reactions
			st.bestReplyTo = replyTo
			st.bestBody = body
			st.bestMediaID = mediaID
			st.bestMIME = mimeType
			st.bestDecKey = decKey
			st.bestTranscript = transcript
			st.bestTranscribedAt = transcribedAt
			st.bestTranscriptModel = transcriptModel
		} else {
			winnerUnanchored := isSignalUnanchoredLocalAlias(key.fromMe, st.winnerID, st.winnerSourceID, key.convID, key.ts)
			loserUnanchored := isSignalUnanchoredLocalAlias(key.fromMe, msgID, sourceID, key.convID, key.ts)
			if winnerUnanchored && !loserUnanchored {
				// Never delete an anchored outgoing row under an unanchored row.
				continue
			}
			if (winnerUnanchored || loserUnanchored) &&
				!signalUnanchoredAliasMergeable(senderNumber, body, mediaID, st.winnerSender, st.winnerBody, st.winnerMediaID, st.winnerEdited) {
				// Leave incompatible pre-PR Desktop outgoing rows (keyed at received_at == ts)
				// intact instead of folding or deleting them under another send at ts.
				continue
			}
			st.loserIDs = append(st.loserIDs, msgID)
		}
		if key.fromMe && SignalStatusRank(status) > SignalStatusRank(st.bestStatus) {
			st.bestStatus = status
		}
		trimmedSource := strings.TrimSpace(sourceID)
		if isAllDigits(trimmedSource) && st.bestSourceID == "" {
			st.bestSourceID = trimmedSource
		}
		if st.bestReactions == "" && reactions != "" {
			st.bestReactions = reactions
		}
		if st.bestReplyTo == "" && replyTo != "" {
			st.bestReplyTo = replyTo
		}
		if strings.TrimSpace(st.bestBody) == "" && strings.TrimSpace(body) != "" {
			st.bestBody = body
		}
		if st.bestMediaID == "" && mediaID != "" {
			st.bestMediaID = mediaID
			if st.bestMIME == "" {
				st.bestMIME = mimeType
			}
			if st.bestDecKey == "" {
				st.bestDecKey = decKey
			}
		}
		if st.bestTranscript == "" && transcript != "" {
			st.bestTranscript = transcript
			st.bestTranscribedAt = transcribedAt
			st.bestTranscriptModel = transcriptModel
		} else {
			if st.bestTranscribedAt == 0 && transcribedAt > 0 {
				st.bestTranscribedAt = transcribedAt
			}
			if st.bestTranscriptModel == "" && transcriptModel != "" {
				st.bestTranscriptModel = transcriptModel
			}
		}
	}
	if err := rows.Err(); err != nil {
		return signalDedupePreservations{}, err
	}

	var out signalDedupePreservations
	for _, key := range order {
		st := groups[key]
		if st.winnerID == "" {
			continue
		}
		for _, loserID := range st.loserIDs {
			out.loserIDs = append(out.loserIDs, loserID)
			out.replyRetargets = append(out.replyRetargets, signalDedupeReplyRetarget{
				loserID:  loserID,
				winnerID: st.winnerID,
			})
		}
		nextStatus := st.winnerStatus
		if st.winnerFromMe && SignalStatusRank(st.bestStatus) > SignalStatusRank(st.winnerStatus) {
			nextStatus = st.bestStatus
		}
		if nextStatus != st.winnerStatus ||
			st.bestReactions != st.winnerReact ||
			st.bestReplyTo != st.winnerReplyTo ||
			st.bestBody != st.winnerBody ||
			st.bestMediaID != st.winnerMediaID ||
			st.bestTranscript != st.winnerTranscript ||
			st.bestTranscribedAt != st.winnerTranscribedAt ||
			st.bestTranscriptModel != st.winnerTranscriptModel {
			out.winnerUpgrades = append(out.winnerUpgrades, signalDedupeWinnerUpgrade{
				messageID:       st.winnerID,
				status:          nextStatus,
				reactions:       st.bestReactions,
				replyTo:         st.bestReplyTo,
				body:            st.bestBody,
				origBody:        st.winnerBody,
				bodyChanged:     st.bestBody != st.winnerBody,
				mediaID:         st.bestMediaID,
				mimeType:        st.bestMIME,
				decryptionKey:   st.bestDecKey,
				transcript:      st.bestTranscript,
				transcribedAt:   st.bestTranscribedAt,
				transcriptModel: st.bestTranscriptModel,
			})
		}
		// Never assign bare numeric source_id onto a signal:local: row. Only
		// transfer it when the surviving ID matches canonical "signal:<ts>".
		if !isAllDigits(st.winnerSourceID) && st.bestSourceID != "" && st.winnerID == "signal:"+st.bestSourceID {
			out.sourceTransfers = append(out.sourceTransfers, signalDedupeSourceTransfer{
				messageID: st.winnerID,
				sourceID:  st.bestSourceID,
			})
		}
	}
	return out, nil
}

func (s *Store) repairSquattingSignalLocalRowsTx(tx *sql.Tx) error {
	rows, err := tx.Query(`
		SELECT ` + messageColumns + `
		FROM messages
		WHERE source_platform = 'signal'
		  AND substr(message_id, 1, 13) = 'signal:local:'
		  AND source_id != ''
		  AND source_id NOT GLOB '*[^0-9]*'
		  AND CAST(source_id AS INTEGER) > 0
		ORDER BY message_id ASC
	`)
	if err != nil {
		return err
	}
	squatters, err := scanMessages(rows)
	rows.Close()
	if err != nil {
		return err
	}
	for _, row := range squatters {
		promoted := *row
		promoted.MessageID = "signal:" + strings.TrimSpace(row.SourceID)
		if _, err := s.promoteSignalLocalMessageTx(tx, row.MessageID, &promoted); err != nil {
			return err
		}
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSignalUnanchoredLocalAlias(fromMe bool, msgID, sourceID, convID string, wireTS int64) bool {
	if !fromMe {
		return false
	}
	trimmed := strings.TrimSpace(sourceID)
	if !strings.HasPrefix(msgID, "signal:local:") &&
		!strings.HasPrefix(msgID, "signal:received:") &&
		!strings.HasPrefix(trimmed, "local:") &&
		!strings.HasPrefix(trimmed, "received:") &&
		!strings.HasPrefix(trimmed, "sent-local:") {
		return false
	}
	if isAllDigits(trimmed) {
		return false
	}
	if strings.HasPrefix(trimmed, "sent:") && isAllDigits(strings.TrimPrefix(trimmed, "sent:")) {
		return false
	}
	if strings.HasPrefix(trimmed, "sent-local:") && convID != "" && trimmed == v2keys.SignalSentLocalAlias(convID, wireTS) {
		return false
	}
	return true
}

func signalSenderNumbersMatch(a, b string) bool {
	trimmedA := strings.TrimSpace(a)
	trimmedB := strings.TrimSpace(b)
	return trimmedA != "" && trimmedA == trimmedB
}

func signalUnanchoredAliasMergeable(candidateSender, candidateBody, candidateMediaID, winnerSender, winnerBody, winnerMediaID string, winnerEdited bool) bool {
	if !signalSenderNumbersMatch(candidateSender, winnerSender) {
		return false
	}
	if strings.TrimSpace(candidateMediaID) != strings.TrimSpace(winnerMediaID) {
		return false
	}
	return winnerEdited || strings.TrimSpace(candidateBody) == strings.TrimSpace(winnerBody)
}

func signalDedupeCandidateKeys(m *Message) (partSender string, wireTS int64, priority int) {
	if m == nil {
		return "", 0, 2
	}
	wireTS = m.TimestampMS
	trimmedSource := strings.TrimSpace(m.SourceID)
	if m.IsFromMe {
		if isAllDigits(trimmedSource) {
			if parsed, err := strconv.ParseInt(trimmedSource, 10, 64); err == nil && parsed > 0 {
				wireTS = parsed
			}
		} else if strings.HasPrefix(trimmedSource, "sent:") {
			suffix := strings.TrimPrefix(trimmedSource, "sent:")
			if isAllDigits(suffix) {
				if parsed, err := strconv.ParseInt(suffix, 10, 64); err == nil && parsed > 0 {
					wireTS = parsed
				}
			}
		} else if strings.HasPrefix(m.MessageID, "signal:") {
			suffix := strings.TrimPrefix(m.MessageID, "signal:")
			if isAllDigits(suffix) {
				if parsed, err := strconv.ParseInt(suffix, 10, 64); err == nil && parsed > 0 {
					wireTS = parsed
				}
			}
		}
	}
	if !m.IsFromMe {
		partSender = m.SenderNumber
	}
	switch {
	case m.IsFromMe && wireTS > 0 && m.MessageID == "signal:"+strconv.FormatInt(wireTS, 10):
		priority = 0
	case m.IsFromMe && (isAllDigits(trimmedSource) ||
		(strings.HasPrefix(trimmedSource, "sent:") && isAllDigits(strings.TrimPrefix(trimmedSource, "sent:"))) ||
		(strings.HasPrefix(trimmedSource, "sent-local:") && m.ConversationID != "" && trimmedSource == v2keys.SignalSentLocalAlias(m.ConversationID, wireTS))):
		priority = 1
	case m.IsFromMe && (strings.HasPrefix(m.MessageID, "signal:local:") ||
		strings.HasPrefix(m.MessageID, "signal:received:") ||
		strings.HasPrefix(trimmedSource, "local:") ||
		strings.HasPrefix(trimmedSource, "received:") ||
		strings.HasPrefix(trimmedSource, "sent-local:")):
		priority = 3
	default:
		priority = 2
	}
	return partSender, wireTS, priority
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
	if m.SourcePlatform != "signal" || m.TimestampMS <= 0 {
		return false, nil
	}
	partSender, wireTS, priority := signalDedupeCandidateKeys(m)
	editedInt := 0
	if m.Edited {
		editedInt = 1
	}
	var winnerBody, winnerMediaID, winnerSender, winnerID, winnerSourceID string
	var winnerEdited bool
	err := s.db.QueryRow(`
		SELECT body, media_id, sender_number, (edited != 0), message_id, source_id FROM messages
		WHERE source_platform = 'signal'
		  AND timestamp_ms > 0
		  AND conversation_id = ?
		  AND is_from_me = ?
		  AND (`+signalDedupeSenderExpr+`) = ?
		  AND (`+signalDedupeWireTSExpr+`) = ?
		  AND message_id != ?
		  AND (
			(`+signalDedupePriorityExpr+`) < ?
			OR (
				(`+signalDedupePriorityExpr+`) = ?
				AND (
					(edited != 0) > ?
					OR (
						(edited != 0) = ?
						AND (
							length(reactions) > length(?)
							OR (length(reactions) = length(?)
								AND (length(body) > length(?)
									OR (length(body) = length(?) AND message_id < ?)))
						)
					)
				)
			)
		  )
		ORDER BY (`+signalDedupePriorityExpr+`) ASC, (edited != 0) DESC, length(reactions) DESC, length(body) DESC, message_id ASC
		LIMIT 1`,
		m.ConversationID, m.IsFromMe, partSender, wireTS,
		m.MessageID,
		priority, priority,
		editedInt, editedInt,
		m.Reactions, m.Reactions,
		m.Body, m.Body, m.MessageID,
	).Scan(&winnerBody, &winnerMediaID, &winnerSender, &winnerEdited, &winnerID, &winnerSourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	candUnanchored := isSignalUnanchoredLocalAlias(m.IsFromMe, m.MessageID, m.SourceID, m.ConversationID, wireTS)
	winnerUnanchored := isSignalUnanchoredLocalAlias(m.IsFromMe, winnerID, winnerSourceID, m.ConversationID, wireTS)
	if winnerUnanchored && !candUnanchored {
		return false, nil
	}
	if candUnanchored || winnerUnanchored {
		return signalUnanchoredAliasMergeable(m.SenderNumber, m.Body, m.MediaID, winnerSender, winnerBody, winnerMediaID, winnerEdited), nil
	}
	return true, nil
}

// SignalReplyReadGraceMS guards against simultaneous-send races or minor clock
// skew when inferring that a 1:1 peer's incoming reply proves earlier outgoing
// Signal messages were seen.
const SignalReplyReadGraceMS = 5000

const signalStatusTrimChars = `' ' || char(9) || char(10) || char(11) || char(12) || char(13)`

var signalNonConversationalBodies = []string{
	"[Disappearing messages updated]",
	"[Deleted message]",
	"[Deleted by admin]",
	"[Pinned message]",
	"[Unpinned message]",
	"[Group updated]",
	"[Unsupported Signal message]",
}

// IsSignalNonConversationalBody reports whether body is empty or one of
// Signal's non-conversational placeholder strings that do not prove a peer
// viewed earlier outgoing messages.
func IsSignalNonConversationalBody(body string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return true
	}
	for _, candidate := range signalNonConversationalBodies {
		if trimmed == candidate {
			return true
		}
	}
	return false
}

const signalProtocolSentTSExpr = `CASE
	WHEN source_id != '' AND source_id NOT GLOB '*[^0-9]*' AND CAST(source_id AS INTEGER) > 0 THEN CAST(source_id AS INTEGER)
	WHEN substr(source_id, 1, 5) = 'sent:' AND substr(source_id, 6) != '' AND substr(source_id, 6) NOT GLOB '*[^0-9]*' AND CAST(substr(source_id, 6) AS INTEGER) > 0 THEN CAST(substr(source_id, 6) AS INTEGER)
	WHEN substr(message_id, 1, 7) = 'signal:' AND substr(message_id, 8) != '' AND substr(message_id, 8) NOT GLOB '*[^0-9]*' AND CAST(substr(message_id, 8) AS INTEGER) > 0 THEN CAST(substr(message_id, 8) AS INTEGER)
	WHEN substr(source_id, 1, 11) = 'sent-local:' AND timestamp_ms > 0 THEN timestamp_ms
	WHEN substr(message_id, 1, 13) = 'signal:local:' OR substr(source_id, 1, 6) = 'local:'
	  OR substr(source_id, 1, 9) = 'received:' OR substr(message_id, 1, 16) = 'signal:received:'
	  OR substr(source_id, 1, 13) = 'missing-edit:' OR substr(message_id, 1, 20) = 'signal:missing-edit:'
	THEN 0
	ELSE timestamp_ms
END`

func signalNormalizedStatusSQL(column string) string {
	return "UPPER(TRIM(" + column + ", " + signalStatusTrimChars + "))"
}

func signalStatusRankSQL(column string) string {
	norm := signalNormalizedStatusSQL(column)
	return `CASE
		WHEN ` + norm + ` IN ('READ', 'OUTGOING_READ', 'VIEWED') THEN 3
		WHEN ` + norm + ` IN ('DELIVERED', 'OUTGOING_DELIVERED') THEN 2
		WHEN ` + norm + ` IN ('SENT', 'OUTGOING_SENT', 'OUTGOING_COMPLETE', 'FAILED', 'OUTGOING_FAILED') OR substr(` + norm + `, 1, 15) = 'OUTGOING_FAILED' THEN 1
		ELSE 0
	END`
}

func signalConfirmedPreReadStatusPredicate(column string) string {
	norm := signalNormalizedStatusSQL(column)
	return norm + ` IN ('SENT', 'OUTGOING_SENT', 'OUTGOING_COMPLETE', 'DELIVERED', 'OUTGOING_DELIVERED')`
}

func signalStatusLowerThanRankPredicate(column string, rank int) string {
	if rank <= 0 {
		return "0=1"
	}
	return "(" + signalStatusRankSQL(column) + ") < " + strconv.Itoa(rank)
}

// SignalStatusRank orders outgoing Signal message statuses monotonically:
// sending/unknown (0) < sent/failed (1) < delivered (2) < read/viewed (3).
func SignalStatusRank(status string) int {
	upper := strings.ToUpper(strings.TrimSpace(status))
	switch upper {
	case "", "SENDING", "OUTGOING_SENDING":
		return 0
	case "SENT", "OUTGOING_SENT", "OUTGOING_COMPLETE", "FAILED", "OUTGOING_FAILED":
		return 1
	case "DELIVERED", "OUTGOING_DELIVERED":
		return 2
	case "READ", "OUTGOING_READ", "VIEWED":
		return 3
	default:
		if strings.HasPrefix(upper, "OUTGOING_FAILED") {
			return 1
		}
		return 0
	}
}

// ShouldUpgradeSignalStatus reports whether next strictly advances current.
func ShouldUpgradeSignalStatus(current, next string) bool {
	return SignalStatusRank(next) > SignalStatusRank(current)
}
