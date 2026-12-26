package db

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender
// and timestamp, best first: edited rows first, then most reactions, then
// longest body, then lowest message_id.
const signalDuplicateRanks = `
	SELECT
		message_id, conversation_id, sender_number, timestamp_ms, media_id, mime_type, decryption_key,
		ROW_NUMBER() OVER (
			PARTITION BY conversation_id, sender_number, timestamp_ms
			ORDER BY (edited != 0) DESC, length(reactions) DESC, length(body) DESC, message_id ASC
		) AS rn
	FROM messages
	WHERE source_platform = 'signal' AND timestamp_ms > 0`

// dedupeSignalMessages keeps the best-ranked row of each group of Signal rows
// that share a conversation, sender and timestamp, and deletes the rest with
// their search index entries. If only another row has the photo or file, the
// kept row takes it. Replies to a deleted row lose their link, because a reply
// that links to a missing message can't be edited. With nothing to delete, which
// is the usual case, it only reads: the Signal Desktop importer skips any
// message this would delete (see SignalDuplicateWouldBeDropped).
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
	if _, err := tx.Exec(`
		WITH attachment AS (
			SELECT *, MIN(rn) FROM (` + signalDuplicateRanks + `) WHERE media_id != ''
			GROUP BY conversation_id, sender_number, timestamp_ms
		)
		UPDATE messages SET media_id = attachment.media_id, mime_type = attachment.mime_type, decryption_key = attachment.decryption_key
		FROM attachment
		WHERE messages.source_platform = 'signal' AND messages.timestamp_ms > 0 AND messages.media_id = ''
			AND messages.conversation_id = attachment.conversation_id
			AND messages.sender_number = attachment.sender_number
			AND messages.timestamp_ms = attachment.timestamp_ms`); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE messages SET reply_to_id = ''
		WHERE source_platform = 'signal' AND (conversation_id, reply_to_id) IN (
			SELECT conversation_id, message_id FROM (` + signalDuplicateRanks + `) WHERE rn > 1
		)`); err != nil {
		return err
	}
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
// again. A waiting edit doesn't count: the message takes it when it's stored.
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
				AND message_id != ? AND message_id NOT LIKE '`+signalStandInPrefix+`%'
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
