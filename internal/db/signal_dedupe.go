package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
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

// signalDuplicateAuthorPartitionExpr keeps rows with conflicting proven author
// ACIs at the same (conversation_id, sender_number, timestamp_ms) in separate
// deduplication partitions so startup cleanup never deletes or conflates two
// distinct authors separated during ingestion, while continuing to fold copies
// of a single author (0 or 1 distinct ACI across the slot).
const signalDuplicateAuthorPartitionExpr = `CASE
	WHEN (
		SELECT COUNT(DISTINCT lower(a2.author_aci))
		FROM messages AS m2
		INNER JOIN signal_message_author_acis AS a2 ON a2.message_id = m2.message_id
		WHERE m2.conversation_id = messages.conversation_id
		  AND m2.is_from_me = messages.is_from_me
		  AND m2.sender_number = messages.sender_number
		  AND m2.timestamp_ms = messages.timestamp_ms
		  AND m2.source_platform = 'signal'
		  AND m2.timestamp_ms > 0
		  AND m2.message_id NOT LIKE 'signal:missing-edit:%'
		  AND trim(m2.source_id) NOT LIKE 'received:%'
	) > 1
	THEN COALESCE(
		(SELECT 'aci:' || lower(a.author_aci) FROM signal_message_author_acis AS a WHERE a.message_id = messages.message_id),
		'unproven:' || messages.message_id
	)
	ELSE ''
END`

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender,
// timestamp, and compatible author provenance, best first: live-edited rows
// first, then Desktop-edited rows, then latest edit timestamp, then most
// reactions, then longest body, then lowest message_id. kept_id is the best
// one's message_id.
const signalDuplicateRanks = `
	SELECT
		message_id, conversation_id, sender_number, timestamp_ms, media_id, mime_type, decryption_key, source_id, reply_to_id,
		signal_edit_times, reactions, signal_reaction_server_ts, signal_desktop_reaction_server_ts,
		ROW_NUMBER() OVER ranked AS rn,
		FIRST_VALUE(message_id) OVER ranked AS kept_id,
		FIRST_VALUE(source_id) OVER ranked AS kept_source_id
	FROM messages
	WHERE ` + signalDuplicateEligible + `
	WINDOW ranked AS (
		PARTITION BY conversation_id, is_from_me, sender_number, timestamp_ms, ` + signalDuplicateAuthorPartitionExpr + `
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
			GROUP BY conversation_id, is_from_me, sender_number, timestamp_ms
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
			GROUP BY kept_id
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
	// Preserve edit history (signal_edit_times) and merge reaction state per
	// actor (respecting removal tombstones and ordering) from losing duplicate
	// rows onto kept_id before deleting them.
	type dupMerge struct {
		msgID          string
		keptID         string
		timestampMS    int64
		editTimes      string
		reactions      string
		reactionServTS int64
		desktopServTS  int64
	}
	mergeRows, err := tx.Query(`
		SELECT message_id, kept_id, timestamp_ms, signal_edit_times, reactions, signal_reaction_server_ts, signal_desktop_reaction_server_ts
		FROM _signal_dedupe_ranks
		WHERE rn > 1`)
	if err != nil {
		return err
	}
	byKept := map[string][]dupMerge{}
	var keptOrder []string
	for mergeRows.Next() {
		var dm dupMerge
		if err := mergeRows.Scan(&dm.msgID, &dm.keptID, &dm.timestampMS, &dm.editTimes, &dm.reactions, &dm.reactionServTS, &dm.desktopServTS); err != nil {
			mergeRows.Close()
			return err
		}
		if _, seen := byKept[dm.keptID]; !seen {
			keptOrder = append(keptOrder, dm.keptID)
		}
		byKept[dm.keptID] = append(byKept[dm.keptID], dm)
	}
	if err := mergeRows.Close(); err != nil {
		return err
	}
	if err := mergeRows.Err(); err != nil {
		return err
	}
	for _, keptID := range keptOrder {
		dups := byKept[keptID]
		for _, dm := range dups {
			for _, editTS := range parseSignalEditTimes(dm.editTimes) {
				if err := addSignalEditTime(tx, keptID, editTS); err != nil {
					return err
				}
			}
		}
		var keptReactions string
		var keptTS, keptServTS, keptDesktopTS int64
		if err := tx.QueryRow(`SELECT timestamp_ms, reactions, signal_reaction_server_ts, signal_desktop_reaction_server_ts FROM messages WHERE message_id = ?`, keptID).Scan(&keptTS, &keptReactions, &keptServTS, &keptDesktopTS); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		keptSendTS := keptTS
		if authTS, ok := signalAuthoritativeSendTSFromID(keptID); ok && authTS > 0 {
			keptSendTS = authTS
		}
		sources := make([]signalReactionCopy, 0, len(dups)+1)
		sources = append(sources, signalReactionCopy{
			messageID: keptID,
			sendTS:    keptSendTS,
			reactions: keptReactions,
			serverTS:  keptServTS,
			desktopTS: keptDesktopTS,
		})
		for _, dm := range dups {
			dupSendTS := dm.timestampMS
			if authTS, ok := signalAuthoritativeSendTSFromID(dm.msgID); ok && authTS > 0 {
				dupSendTS = authTS
			}
			sources = append(sources, signalReactionCopy{
				messageID: dm.msgID,
				sendTS:    dupSendTS,
				reactions: dm.reactions,
				serverTS:  dm.reactionServTS,
				desktopTS: dm.desktopServTS,
			})
		}
		mergedReactions, mergedServTS, mergedDesktopTS, err := mergeSignalDuplicateReactionsTx(tx, sources)
		if err != nil {
			return err
		}
		if mergedReactions != keptReactions || mergedServTS != keptServTS || mergedDesktopTS != keptDesktopTS {
			if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_reaction_server_ts = ?, signal_desktop_reaction_server_ts = ? WHERE message_id = ?`, mergedReactions, mergedServTS, mergedDesktopTS, keptID); err != nil {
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
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO signal_genuine_sends (message_id)
		SELECT DISTINCT copy.kept_id
		FROM _signal_dedupe_ranks AS copy
		INNER JOIN signal_genuine_sends AS g ON g.message_id = copy.message_id
		WHERE copy.rn > 1`); err != nil {
		return err
	}
	// Transfer consistent durable author ACI evidence from losing duplicates to
	// their survivor before deleting duplicates, while rejecting conflicting
	// author ACI claims across any copies in the same deduped group.
	if _, err := tx.Exec(`
		DELETE FROM signal_message_author_acis
		WHERE message_id IN (
			SELECT grp.message_id
			FROM _signal_dedupe_ranks AS grp
			WHERE grp.kept_id IN (
				SELECT copy.kept_id
				FROM _signal_dedupe_ranks AS copy
				INNER JOIN signal_message_author_acis AS a ON a.message_id = copy.message_id
				GROUP BY copy.kept_id
				HAVING COUNT(DISTINCT lower(a.author_aci)) > 1
			)
		)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci)
		SELECT
			kept.message_id,
			kept.conversation_id,
			kept.timestamp_ms,
			MIN(lower(a.author_aci))
		FROM _signal_dedupe_ranks AS copy
		INNER JOIN signal_message_author_acis AS a ON a.message_id = copy.message_id
		INNER JOIN messages AS kept ON kept.message_id = copy.kept_id
		GROUP BY copy.kept_id
		HAVING COUNT(DISTINCT lower(a.author_aci)) = 1`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE messages
		SET signal_desktop_reaction_server_ts = MAX(
			signal_desktop_reaction_server_ts,
			COALESCE((
				SELECT MAX(m2.signal_desktop_reaction_server_ts)
				FROM _signal_dedupe_ranks AS copy
				INNER JOIN messages AS m2 ON m2.message_id = copy.message_id
				WHERE copy.kept_id = messages.message_id AND copy.rn > 1
			), 0)
		)
		WHERE message_id IN (SELECT DISTINCT kept_id FROM _signal_dedupe_ranks WHERE rn > 1)`); err != nil {
		return err
	}
	// Preserve historical Desktop-only edit timestamps from losing duplicates
	// on their surviving message without promoting them to live signal_edit_times
	// or to signal_desktop_edited.edit_ts.
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO signal_desktop_edit_history (message_id, edit_ts)
		SELECT copy.kept_id, d.edit_ts
		FROM _signal_dedupe_ranks AS copy
		INNER JOIN signal_desktop_edited AS d ON d.message_id = copy.message_id
		WHERE copy.rn > 1 AND d.edit_ts > 0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO signal_desktop_edit_history (message_id, edit_ts)
		SELECT copy.kept_id, h.edit_ts
		FROM _signal_dedupe_ranks AS copy
		INNER JOIN signal_desktop_edit_history AS h ON h.message_id = copy.message_id
		WHERE copy.rn > 1 AND h.edit_ts > 0`); err != nil {
		return err
	}
	if _, err := s.deleteMessages(tx, duplicates); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM signal_desktop_edited WHERE message_id NOT IN (SELECT message_id FROM messages)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM signal_desktop_edit_history WHERE message_id NOT IN (SELECT message_id FROM messages)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM signal_genuine_sends WHERE message_id NOT IN (SELECT message_id FROM messages)`); err != nil {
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
	return s.SignalDuplicateSurvivorWithEditedAndACI(m, desktopEditTS, "")
}

// SignalDuplicateSurvivorWithEditedAndACI behaves like
// SignalDuplicateSurvivorWithEdited while ensuring conflicting proven author
// ACIs at the same (conversation_id, sender_number, timestamp_ms) are never
// folded into the same duplicate group.
func (s *Store) SignalDuplicateSurvivorWithEditedAndACI(m *Message, desktopEditTS int64, authorACI string) (string, string, error) {
	if m.SourcePlatform != "signal" || m.TimestampMS <= 0 ||
		strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") ||
		signalMessageHasIncompatibleNumericSendID(m.MessageID, m.TimestampMS) {
		return "", "", nil
	}
	normACI := strings.ToLower(strings.TrimSpace(authorACI))
	if strings.HasPrefix(normACI, "+") {
		normACI = ""
	}
	if normACI == "" && !m.IsFromMe {
		if sender := strings.ToLower(strings.TrimSpace(m.SenderNumber)); sender != "" && !strings.HasPrefix(sender, "+") {
			normACI = sender
		}
	}
	// Evaluate the author partition as it would exist AFTER inserting m with
	// normACI so survivor prediction exactly matches dedupeSignalMessages.
	requireMatchingACI := false
	if normACI == "" {
		var distinctACIs int
		if err := s.db.QueryRow(`
			SELECT COUNT(DISTINCT lower(a.author_aci))
			FROM messages AS m2
			INNER JOIN signal_message_author_acis AS a ON a.message_id = m2.message_id
			WHERE m2.conversation_id = ?
			  AND m2.is_from_me = ?
			  AND m2.sender_number = ?
			  AND m2.timestamp_ms = ?
			  AND m2.message_id != ?
			  AND m2.source_platform = 'signal'
			  AND m2.timestamp_ms > 0
			  AND m2.message_id NOT LIKE 'signal:missing-edit:%'
			  AND trim(m2.source_id) NOT LIKE 'received:%'`,
			m.ConversationID, m.IsFromMe, m.SenderNumber, m.TimestampMS, m.MessageID,
		).Scan(&distinctACIs); err != nil {
			return "", "", err
		}
		if distinctACIs > 1 {
			return "", "", nil
		}
	} else {
		// If any other proven author ACI already exists in this slot, inserting
		// m would push the slot over 1 distinct ACI; startup dedupe would then
		// split unproven rows into singletons and partition proven rows by ACI,
		// so only a row positively proven to belong to normACI can outrank m.
		if err := s.db.QueryRow(`
			SELECT EXISTS (
				SELECT 1
				FROM messages AS m2
				INNER JOIN signal_message_author_acis AS a2 ON a2.message_id = m2.message_id
				WHERE m2.conversation_id = ?
				  AND m2.is_from_me = ?
				  AND m2.sender_number = ?
				  AND m2.timestamp_ms = ?
				  AND m2.message_id != ?
				  AND m2.source_platform = 'signal'
				  AND m2.timestamp_ms > 0
				  AND m2.message_id NOT LIKE 'signal:missing-edit:%'
				  AND trim(m2.source_id) NOT LIKE 'received:%'
				  AND lower(a2.author_aci) != ?
			)`,
			m.ConversationID, m.IsFromMe, m.SenderNumber, m.TimestampMS, m.MessageID, normACI,
		).Scan(&requireMatchingACI); err != nil {
			return "", "", err
		}
	}
	editedRank := 0
	if m.Edited {
		editedRank = 2
	} else if desktopEditTS > 0 {
		editedRank = 1
	}
	requireMatchingFlag := 0
	if requireMatchingACI {
		requireMatchingFlag = 1
	}
	var survivorID, survivorSourceID string
	err := s.db.QueryRow(`
		SELECT message_id, source_id FROM messages
		WHERE `+signalDuplicateEligible+`
			AND message_id NOT LIKE 'signal:missing-edit:%'
			AND conversation_id = ? AND is_from_me = ? AND sender_number = ? AND timestamp_ms = ?
			AND message_id != ?
			AND (
				? = 0
				OR EXISTS (
					SELECT 1 FROM signal_message_author_acis AS a
					WHERE a.message_id = messages.message_id
					  AND lower(a.author_aci) = ?
				)
			)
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
		m.ConversationID, m.IsFromMe, m.SenderNumber, m.TimestampMS,
		m.MessageID,
		requireMatchingFlag, normACI,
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

type signalReactionCopy struct {
	messageID string
	sendTS    int64
	reactions string
	serverTS  int64
	desktopTS int64
}

type signalDedupeReactionItem struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

func mergeSignalDuplicateReactionsTx(tx *sql.Tx, copies []signalReactionCopy) (string, int64, int64, error) {
	if len(copies) == 0 {
		return "", 0, 0, nil
	}
	maxServTS := copies[0].serverTS
	maxDesktopTS := copies[0].desktopTS
	for _, c := range copies[1:] {
		if c.serverTS > maxServTS {
			maxServTS = c.serverTS
		}
		if c.desktopTS > maxDesktopTS {
			maxDesktopTS = c.desktopTS
		}
	}
	type actorMeta struct {
		emoji   string
		removed bool
		lastTS  int64
	}
	tombstones := map[string]actorMeta{}
	for _, c := range copies {
		rows, err := tx.Query(`SELECT actor_id, emoji, removed, last_server_ts, is_exact, target_timestamp FROM signal_nearby_reaction_targets WHERE message_id = ?`, c.messageID)
		if err != nil {
			return "", 0, 0, err
		}
		for rows.Next() {
			var actorID, emoji string
			var removed, isExact int
			var lastTS, targetTS int64
			if err := rows.Scan(&actorID, &emoji, &removed, &lastTS, &isExact, &targetTS); err != nil {
				rows.Close()
				return "", 0, 0, err
			}
			// A retired guessed redirect/tombstone (not marked exact AND whose
			// target_timestamp disagrees with the message's own send timestamp)
			// belongs to some other missing target message and must never
			// suppress an independent Desktop or live reaction on this message.
			// Pre-upgrade exact removals where is_exact defaulted to 0 still
			// match target_timestamp == c.sendTS and remain honored.
			isExactTarget := isExact != 0 || (c.sendTS > 0 && targetTS == c.sendTS)
			if removed != 0 && !isExactTarget {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(actorID))
			if key == "" {
				continue
			}
			prev, ok := tombstones[key]
			// If an actor has both a retired record (removed=1) and an
			// independent active record (removed=0) on this message group, the
			// active record must remain active rather than being suppressed by
			// the unrelated retired redirect.
			if !ok {
				tombstones[key] = actorMeta{
					emoji:   strings.TrimSpace(emoji),
					removed: removed != 0,
					lastTS:  lastTS,
				}
			} else if prev.removed && removed == 0 {
				tombstones[key] = actorMeta{
					emoji:   strings.TrimSpace(emoji),
					removed: false,
					lastTS:  lastTS,
				}
			} else if !prev.removed && removed != 0 {
				// Keep the independent active record active.
			} else if lastTS > prev.lastTS {
				tombstones[key] = actorMeta{
					emoji:   strings.TrimSpace(emoji),
					removed: removed != 0,
					lastTS:  lastTS,
				}
			}
		}
		if err := rows.Close(); err != nil {
			return "", 0, 0, err
		}
		if err := rows.Err(); err != nil {
			return "", 0, 0, err
		}
	}

	// Process copies from newest effective reaction timestamp (max of live
	// watermark and Desktop progress, tie-broken by live watermark) to oldest
	// so newer Desktop or live emoji choices per actor take precedence while
	// keeping live and Desktop progress columns separate.
	ordered := make([]signalReactionCopy, len(copies))
	copy(ordered, copies)
	effectiveTS := func(c signalReactionCopy) int64 {
		if c.desktopTS > c.serverTS {
			return c.desktopTS
		}
		return c.serverTS
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		ei, ej := effectiveTS(ordered[i]), effectiveTS(ordered[j])
		if ei != ej {
			return ei > ej
		}
		return ordered[i].serverTS > ordered[j].serverTS
	})

	type actorChoice struct {
		raw   string
		emoji string
		ts    int64
	}
	actorChoices := map[string]actorChoice{}
	unattributedByEmoji := map[string]int{}
	unattributedLocked := false
	hasAnyActor := false
	for _, c := range ordered {
		cEffTS := effectiveTS(c)
		raw := strings.TrimSpace(c.reactions)
		if raw == "" || raw == "null" || raw == "[]" {
			if !unattributedLocked && len(actorChoices) == 0 && cEffTS > 0 {
				// A strictly newer empty reaction state supersedes older
				// unattributed-only reactions (e.g. a newer removal).
				unattributedLocked = true
			}
			continue
		}
		var items []signalDedupeReactionItem
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			continue
		}
		rowHasUnattributed := false
		for _, item := range items {
			emoji := strings.TrimSpace(item.Emoji)
			if emoji == "" {
				continue
			}
			validActors := 0
			for _, actor := range item.Actors {
				actorTrim := strings.TrimSpace(actor)
				if actorTrim == "" {
					continue
				}
				validActors++
				hasAnyActor = true
				key := strings.ToLower(actorTrim)
				if _, exists := actorChoices[key]; !exists {
					actorChoices[key] = actorChoice{raw: actorTrim, emoji: emoji, ts: cEffTS}
				}
			}
			unattr := item.Count - validActors
			if unattr > 0 {
				rowHasUnattributed = true
				if !unattributedLocked {
					if unattr > unattributedByEmoji[emoji] {
						unattributedByEmoji[emoji] = unattr
					}
				}
			}
		}
		if rowHasUnattributed && !unattributedLocked {
			unattributedLocked = true
		}
	}

	if !hasAnyActor && len(unattributedByEmoji) == 0 {
		return "", maxServTS, maxDesktopTS, nil
	}

	// Reconcile per-actor choices against durable per-actor ordering records.
	// Durable per-actor tombstones/updates take strict precedence over
	// message-level timestamps (an unrelated actor reacting on a stale copy
	// advances that copy's message-level timestamp without re-adding another
	// actor's removed reaction).
	byEmoji := map[string][]string{}
	for key, choice := range actorChoices {
		emoji := choice.emoji
		if meta, ok := tombstones[key]; ok {
			if meta.removed {
				continue
			}
			if meta.emoji != "" {
				emoji = meta.emoji
			}
		}
		byEmoji[emoji] = append(byEmoji[emoji], choice.raw)
	}
	emojiSet := map[string]struct{}{}
	for emoji := range byEmoji {
		emojiSet[emoji] = struct{}{}
	}
	for emoji, cnt := range unattributedByEmoji {
		if cnt > 0 {
			emojiSet[emoji] = struct{}{}
		}
	}
	if len(emojiSet) == 0 {
		return "", maxServTS, maxDesktopTS, nil
	}
	emojis := make([]string, 0, len(emojiSet))
	for emoji := range emojiSet {
		emojis = append(emojis, emoji)
	}
	sort.Strings(emojis)
	result := make([]signalDedupeReactionItem, 0, len(emojis))
	for _, emoji := range emojis {
		actors := byEmoji[emoji]
		sort.Strings(actors)
		count := len(actors) + unattributedByEmoji[emoji]
		if count <= 0 {
			continue
		}
		item := signalDedupeReactionItem{
			Emoji: emoji,
			Count: count,
		}
		if len(actors) > 0 {
			item.Actors = actors
		}
		result = append(result, item)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return "", 0, 0, err
	}
	return string(encoded), maxServTS, maxDesktopTS, nil
}
