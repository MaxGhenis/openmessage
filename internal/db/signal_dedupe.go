package db

import "database/sql"

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender
// and timestamp, best first: edited rows first, then the latest edit, then most
// reactions, then longest body, then lowest message_id. signal_edit_times
// starts with the latest edit, so the ranking reads only that one. Send times
// in signal_send_times aren't edits and don't count.
const signalDuplicateRanks = `
	SELECT
		message_id, conversation_id, sender_number, timestamp_ms, signal_edit_times, signal_send_times,
		COUNT(*) OVER (PARTITION BY conversation_id, sender_number, timestamp_ms) AS copies,
		ROW_NUMBER() OVER (
			PARTITION BY conversation_id, sender_number, timestamp_ms
			ORDER BY (edited != 0) DESC, ` + signalLatestEdit + ` DESC, length(reactions) DESC, length(body) DESC, message_id ASC
		) AS rn
	FROM messages
	WHERE source_platform = 'signal' AND timestamp_ms > 0`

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
			WHERE source_platform = 'signal' AND timestamp_ms > 0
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
	if err := keepSignalDuplicateTimes(tx); err != nil {
		return err
	}
	if _, err := s.deleteMessages(tx, duplicates); err != nil {
		return err
	}
	return tx.Commit()
}

// signalLatestEdit is the time of a row's latest edit, or 0 without one.
const signalLatestEdit = `CAST(substr(signal_edit_times, 2) AS INTEGER)`

// keepSignalDuplicateTimes gives the copy that dedupeSignalMessages keeps the
// edit and send times of the copies it deletes, so a later edit that names one
// of them still finds the message. The kept copy has the latest edit, so its
// latest stays the same.
func keepSignalDuplicateTimes(tx *sql.Tx) error {
	rows, err := tx.Query(`
		SELECT message_id, rn, signal_edit_times, signal_send_times
		FROM (` + signalDuplicateRanks + `)
		WHERE copies > 1
		ORDER BY conversation_id, sender_number, timestamp_ms, rn`)
	if err != nil {
		return err
	}
	type kept struct {
		id           string
		edits, sends []int64
	}
	var winners []kept
	for rows.Next() {
		var id, edits, sends string
		var rn int64
		if err := rows.Scan(&id, &rn, &edits, &sends); err != nil {
			rows.Close()
			return err
		}
		if rn == 1 {
			winners = append(winners, kept{id: id})
			continue
		}
		if len(winners) == 0 {
			continue
		}
		w := &winners[len(winners)-1]
		w.edits = append(w.edits, parseSignalTimes(edits)...)
		w.sends = append(w.sends, parseSignalTimes(sends)...)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, w := range winners {
		if err := addSignalTimes(tx, "signal_edit_times", w.id, w.edits); err != nil {
			return err
		}
		if err := addSignalTimes(tx, "signal_send_times", w.id, w.sends); err != nil {
			return err
		}
	}
	return nil
}

// SignalDuplicateWouldBeDropped reports whether a new row for m would lose to
// a stored row in dedupeSignalMessages, which would delete it at the next
// store open. Callers check it before inserting a message under an ID the
// store doesn't hold yet. It compares lengths in SQL, as the ranking does, so
// both count characters the same way. m has no edit times yet, so a stored row
// that has some ranks above it.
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
	editedInt := 0
	if m.Edited {
		editedInt = 1
	}
	var dropped bool
	err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal'
				AND conversation_id = ? AND sender_number = ? AND timestamp_ms = ?
				AND message_id != ?
				AND ((edited != 0) > ?
					OR ((edited != 0) = ?
						AND (signal_edit_times != ''
							OR length(reactions) > length(?)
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
