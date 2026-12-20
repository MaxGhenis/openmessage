package db

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
)

// signalDuplicateEligible selects Signal rows eligible for sent-time
// deduplication: rows with a positive timestamp, not missing-edit placeholders,
// not marked "received:", not distinct composite collision fallbacks
// ("signal:<T>:<hash>"), and not carrying an authoritative numeric send ID
// ("signal:<T1>") that disagrees with the stored confirmation timestamp_ms.
const signalDuplicateEligible = `source_platform = 'signal'
	AND timestamp_ms > 0
	AND message_id NOT LIKE 'signal:missing-edit:%'
	AND trim(source_id) NOT LIKE 'received:%'
	AND (NOT (message_id GLOB 'signal:[0-9]*' AND substr(message_id, 8) NOT GLOB '*[^0-9]*')
		OR message_id = 'signal:' || timestamp_ms)
	AND NOT (message_id GLOB 'signal:[0-9]*:*'
		AND length(substr(message_id, 8, instr(substr(message_id, 8), ':') - 1)) > 0
		AND substr(message_id, 8, instr(substr(message_id, 8), ':') - 1) NOT GLOB '*[^0-9]*')`

// signalDuplicateEditRankExpr ranks live edits (2) ahead of Desktop-only edits
// (1) ahead of unedited rows (0) so a live edit is never displaced by a longer
// Desktop copy while a shorter Desktop edit still beats an unedited original.
const signalDuplicateEditRankExpr = `CASE WHEN edited != 0 THEN 2 WHEN EXISTS (SELECT 1 FROM signal_desktop_edited d WHERE d.message_id = messages.message_id) THEN 1 ELSE 0 END`

// signalDuplicateMaxEditTSExpr extracts the latest known edit timestamp for a
// row within its edit tier: live-edited rows (edited != 0) use only their
// applied live signal_edit_times (never unapplied Desktop edit timestamps),
// while Desktop-only edited rows use signal_desktop_edited.edit_ts.
const signalDuplicateMaxEditTSExpr = `CASE WHEN edited != 0 THEN (CASE WHEN signal_edit_times LIKE ',%,%' THEN CAST(substr(signal_edit_times, 2, instr(substr(signal_edit_times, 2), ',') - 1) AS INTEGER) ELSE 0 END) ELSE COALESCE((SELECT d.edit_ts FROM signal_desktop_edited d WHERE d.message_id = messages.message_id), 0) END`

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender
// and timestamp, best first: live-edited rows first, then Desktop-edited rows,
// then latest edit timestamp, then most reactions, then longest body, then
// lowest message_id. kept_id is the best one's message_id.
const signalDuplicateRanks = `
	SELECT
		message_id, conversation_id, sender_number, timestamp_ms, media_id, mime_type, decryption_key, source_id, reply_to_id,
		signal_edit_times, reactions, signal_reaction_server_ts,
		ROW_NUMBER() OVER ranked AS rn,
		FIRST_VALUE(message_id) OVER ranked AS kept_id,
		FIRST_VALUE(source_id) OVER ranked AS kept_source_id
	FROM messages
	WHERE ` + signalDuplicateEligible + `
	WINDOW ranked AS (
		PARTITION BY conversation_id, sender_number, timestamp_ms
		ORDER BY ` + signalDuplicateEditRankExpr + ` DESC, ` + signalDuplicateMaxEditTSExpr + ` DESC, length(reactions) DESC, length(body) DESC, message_id ASC
	)`

func signalMessageHasIncompatibleNumericSendID(messageID string, timestampMS int64) bool {
	raw, ok := strings.CutPrefix(strings.TrimSpace(messageID), "signal:")
	if !ok || raw == "" {
		return false
	}
	if before, after, hasSep := strings.Cut(raw, ":"); hasSep {
		if before == "" || after == "" {
			return false
		}
		for i := 0; i < len(before); i++ {
			if before[i] < '0' || before[i] > '9' {
				return false
			}
		}
		// Distinct composite collision fallbacks ("signal:<ts>:<hash>") are
		// never eligible for sent-time deduplication against other rows.
		return true
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return raw != strconv.FormatInt(timestampMS, 10)
}

// dedupeSignalMessages keeps the best-ranked row of each group of Signal rows
// that share a conversation, sender and timestamp, and deletes the rest with
// their search index entries. If only another row has the photo or file, the
// kept row takes it. Replies to a deleted row link to the kept one. With
// nothing to delete, which is the usual case, it only reads: the Signal
// Desktop importer skips any message this would delete (see
// SignalDuplicateWouldBeDropped).
func (s *Store) dedupeSignalMessages() error {
	// Reads idx_messages_signal_identity in group order; ranking the rows, as
	// the delete below does, would sort every Signal message on every open.
	var found bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE ` + signalDuplicateEligible + `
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

	// Materialize the ranked survivor/loser mapping once so subsequent reaction
	// and edit-history merges cannot alter length(reactions) or edit timestamps
	// and flip the survivor mid-transaction.
	if _, err := tx.Exec(`DROP TABLE IF EXISTS temp._signal_dedupe_ranks`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE _signal_dedupe_ranks AS ` + signalDuplicateRanks); err != nil {
		return err
	}
	const duplicates = `message_id IN (SELECT message_id FROM _signal_dedupe_ranks WHERE rn > 1)`

	if _, err := tx.Exec(`
		WITH attachment AS (
			SELECT *, MIN(rn) FROM _signal_dedupe_ranks WHERE media_id != ''
			GROUP BY conversation_id, sender_number, timestamp_ms
		)
		UPDATE messages SET media_id = attachment.media_id, mime_type = attachment.mime_type, decryption_key = attachment.decryption_key
		FROM attachment
		WHERE messages.message_id = attachment.kept_id
			AND messages.media_id = ''`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE messages SET reply_to_id = copy.kept_id
		FROM _signal_dedupe_ranks AS copy
		WHERE copy.rn > 1
			AND messages.conversation_id = copy.conversation_id
			AND messages.message_id != copy.kept_id
			AND messages.reply_to_id = copy.message_id
			AND copy.message_id NOT LIKE 'signal:missing-edit:%'
			AND copy.kept_id NOT LIKE 'signal:missing-edit:%'
			AND trim(copy.source_id) NOT LIKE 'received:%'
			AND trim(copy.kept_source_id) NOT LIKE 'received:%'
			AND (NOT (copy.message_id GLOB 'signal:[0-9]*' AND substr(copy.message_id, 8) NOT GLOB '*[^0-9]*')
				OR copy.message_id = 'signal:' || copy.timestamp_ms)
			AND NOT (copy.message_id GLOB 'signal:[0-9]*:*'
				AND length(substr(copy.message_id, 8, instr(substr(copy.message_id, 8), ':') - 1)) > 0
				AND substr(copy.message_id, 8, instr(substr(copy.message_id, 8), ':') - 1) NOT GLOB '*[^0-9]*')
			AND (NOT (copy.kept_id GLOB 'signal:[0-9]*' AND substr(copy.kept_id, 8) NOT GLOB '*[^0-9]*')
				OR copy.kept_id = 'signal:' || copy.timestamp_ms)
			AND NOT (copy.kept_id GLOB 'signal:[0-9]*:*'
				AND length(substr(copy.kept_id, 8, instr(substr(copy.kept_id, 8), ':') - 1)) > 0
				AND substr(copy.kept_id, 8, instr(substr(copy.kept_id, 8), ':') - 1) NOT GLOB '*[^0-9]*')`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE scheduled_messages SET reply_to_id = copy.kept_id
		FROM _signal_dedupe_ranks AS copy
		WHERE copy.rn > 1
			AND scheduled_messages.conversation_id = copy.conversation_id
			AND scheduled_messages.reply_to_id = copy.message_id
			AND copy.message_id NOT LIKE 'signal:missing-edit:%'
			AND copy.kept_id NOT LIKE 'signal:missing-edit:%'
			AND trim(copy.source_id) NOT LIKE 'received:%'
			AND trim(copy.kept_source_id) NOT LIKE 'received:%'`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE messages SET reply_to_id = ''
		WHERE source_platform = 'signal'
			AND reply_to_id IN (SELECT message_id FROM _signal_dedupe_ranks WHERE rn > 1)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		WITH parent_link AS (
			SELECT
				copy.kept_id,
				MIN(m.reply_to_id) AS reply_to_id
			FROM _signal_dedupe_ranks AS copy
			JOIN messages AS m ON m.message_id = copy.message_id
			WHERE copy.rn > 1
				AND m.reply_to_id != ''
				AND m.reply_to_id != copy.kept_id
				AND copy.message_id NOT LIKE 'signal:missing-edit:%'
				AND copy.kept_id NOT LIKE 'signal:missing-edit:%'
				AND EXISTS (
					SELECT 1 FROM messages AS target
					WHERE target.message_id = m.reply_to_id
						AND target.source_platform = 'signal'
						AND target.conversation_id = copy.conversation_id
						AND trim(target.source_id) NOT LIKE 'received:%'
						AND target.message_id NOT LIKE 'signal:missing-edit:%'
						AND target.message_id NOT IN (SELECT message_id FROM _signal_dedupe_ranks WHERE rn > 1)
				)
			GROUP BY copy.kept_id
			HAVING COUNT(DISTINCT m.reply_to_id) = 1
		)
		UPDATE messages SET reply_to_id = parent_link.reply_to_id
		FROM parent_link
		WHERE messages.message_id = parent_link.kept_id
			AND (
				messages.reply_to_id = ''
				OR NOT EXISTS (
					SELECT 1 FROM messages AS cur
					WHERE cur.message_id = messages.reply_to_id
						AND cur.message_id != messages.message_id
						AND cur.source_platform = 'signal'
						AND cur.conversation_id = messages.conversation_id
						AND trim(cur.source_id) NOT LIKE 'received:%'
						AND cur.message_id NOT LIKE 'signal:missing-edit:%'
						AND cur.message_id NOT IN (SELECT message_id FROM _signal_dedupe_ranks WHERE rn > 1)
				)
			)`); err != nil {
		return err
	}
	// Preserve edit history (signal_edit_times) and newer/non-empty reaction
	// state from losing duplicate rows onto kept_id before deleting them.
	type dupMerge struct {
		keptID         string
		editTimes      string
		reactions      string
		reactionServTS int64
	}
	mergeRows, err := tx.Query(`
		SELECT kept_id, signal_edit_times, reactions, signal_reaction_server_ts
		FROM _signal_dedupe_ranks
		WHERE rn > 1`)
	if err != nil {
		return err
	}
	var merges []dupMerge
	for mergeRows.Next() {
		var dm dupMerge
		if err := mergeRows.Scan(&dm.keptID, &dm.editTimes, &dm.reactions, &dm.reactionServTS); err != nil {
			mergeRows.Close()
			return err
		}
		merges = append(merges, dm)
	}
	if err := mergeRows.Close(); err != nil {
		return err
	}
	if err := mergeRows.Err(); err != nil {
		return err
	}
	for _, dm := range merges {
		for _, editTS := range parseSignalEditTimes(dm.editTimes) {
			if err := addSignalEditTime(tx, dm.keptID, editTS); err != nil {
				return err
			}
		}
		if dm.reactionServTS > 0 || strings.TrimSpace(dm.reactions) != "" {
			var keptReactions string
			var keptServTS int64
			if err := tx.QueryRow(`SELECT reactions, signal_reaction_server_ts FROM messages WHERE message_id = ?`, dm.keptID).Scan(&keptReactions, &keptServTS); err == nil {
				if dm.reactionServTS > keptServTS {
					if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_reaction_server_ts = ? WHERE message_id = ?`, dm.reactions, dm.reactionServTS, dm.keptID); err != nil {
						return err
					}
				} else if strings.TrimSpace(keptReactions) == "" && keptServTS == 0 && strings.TrimSpace(dm.reactions) != "" {
					if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, dm.reactions, dm.keptID); err != nil {
						return err
					}
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
	}
	if _, err := tx.Exec(`
		UPDATE signal_nearby_reaction_targets
		SET message_id = copy.kept_id
		FROM _signal_dedupe_ranks AS copy
		WHERE copy.rn > 1
			AND signal_nearby_reaction_targets.message_id = copy.message_id`); err != nil {
		return err
	}
	if _, err := s.deleteMessages(tx, duplicates); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM signal_desktop_edited WHERE message_id NOT IN (SELECT message_id FROM messages)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS temp._signal_dedupe_ranks`); err != nil {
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
	survivorID, _, err := s.SignalDuplicateSurvivor(m)
	return survivorID != "", err
}

// SignalDuplicateSurvivor returns the surviving (message_id, source_id) that
// would outrank m in dedupeSignalMessages, or ("", "", nil) if m would survive.
func (s *Store) SignalDuplicateSurvivor(m *Message) (string, string, error) {
	return s.SignalDuplicateSurvivorWithEdited(m, 0)
}

// SignalDuplicateSurvivorWithEdited is SignalDuplicateSurvivor taking into
// account Signal Desktop edit provenance and timestamp (stored in
// signal_desktop_edited rather than messages.edited).
func (s *Store) SignalDuplicateSurvivorWithEdited(m *Message, desktopEditTS int64) (string, string, error) {
	if m.SourcePlatform != "signal" || m.TimestampMS <= 0 ||
		strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") ||
		signalMessageHasIncompatibleNumericSendID(m.MessageID, m.TimestampMS) {
		return "", "", nil
	}
	editedRank := 0
	if m.Edited {
		editedRank = 2
	} else if desktopEditTS > 0 {
		editedRank = 1
	}
	var survivorID, survivorSourceID string
	err := s.db.QueryRow(`
		SELECT message_id, source_id FROM messages
		WHERE `+signalDuplicateEligible+`
			AND message_id NOT LIKE 'signal:missing-edit:%'
			AND conversation_id = ? AND sender_number = ? AND timestamp_ms = ?
			AND message_id != ?
			AND (`+signalDuplicateEditRankExpr+` > ?
				OR (`+signalDuplicateEditRankExpr+` = ?
					AND (`+signalDuplicateMaxEditTSExpr+` > ?
						OR (`+signalDuplicateMaxEditTSExpr+` = ?
							AND (length(reactions) > length(?)
								OR (length(reactions) = length(?)
									AND (length(body) > length(?)
										OR (length(body) = length(?) AND message_id < ?))))))))
		ORDER BY `+signalDuplicateEditRankExpr+` DESC, `+signalDuplicateMaxEditTSExpr+` DESC, length(reactions) DESC, length(body) DESC, message_id ASC
		LIMIT 1`,
		m.ConversationID, m.SenderNumber, m.TimestampMS,
		m.MessageID,
		editedRank, editedRank,
		desktopEditTS, desktopEditTS,
		m.Reactions, m.Reactions,
		m.Body, m.Body, m.MessageID,
	).Scan(&survivorID, &survivorSourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return survivorID, survivorSourceID, nil
}
