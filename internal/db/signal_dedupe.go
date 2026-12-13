package db

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender
// and timestamp, best first: edited rows first, then most reactions, then
// longest body, then lowest message_id.
const signalDuplicateRanks = `
	SELECT
		message_id,
		ROW_NUMBER() OVER (
			PARTITION BY conversation_id, sender_number, timestamp_ms
			ORDER BY (edited != 0) DESC, length(reactions) DESC, length(body) DESC, message_id ASC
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

// FoldOutgoingSignalText folds dropID, the row a Signal Desktop scan stored for
// an outgoing text, into keepID, the app's row for the same message. The kept
// row takes the dropped row's sender, time and text, and its reactions and
// reply link where it has none of its own. Every stored reference to dropID
// moves to keepID.
//
// It reports false and changes nothing unless both are outgoing Signal rows of
// one conversation, neither has an attachment or a transcript, and neither
// replies to the other. If keepID was edited, the texts must already agree:
// nothing says which of the two is newer.
func (s *Store) FoldOutgoingSignalText(dropID, keepID string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	folded := false
	if err := s.withSearchIndexSyncTx(tx, keepID, func(bool) (bool, error) {
		res, err := tx.Exec(`
			UPDATE messages SET
				sender_name = dropped.sender_name,
				sender_number = COALESCE(NULLIF(dropped.sender_number, ''), messages.sender_number),
				timestamp_ms = dropped.timestamp_ms,
				body = dropped.body,
				edited = messages.edited != 0 OR dropped.edited != 0,
				reactions = COALESCE(NULLIF(messages.reactions, ''), dropped.reactions),
				reply_to_id = COALESCE(NULLIF(messages.reply_to_id, ''), dropped.reply_to_id)
			FROM messages AS dropped
			WHERE messages.message_id = ? AND dropped.message_id = ?
				AND messages.message_id != dropped.message_id
				AND messages.source_platform = 'signal' AND dropped.source_platform = 'signal'
				AND messages.is_from_me != 0 AND dropped.is_from_me != 0
				AND messages.conversation_id = dropped.conversation_id
				AND (messages.edited = 0 OR messages.body = dropped.body)
				AND messages.media_id = '' AND messages.mime_type = '' AND messages.transcript = ''
				AND dropped.media_id = '' AND dropped.mime_type = '' AND dropped.transcript = ''
				AND messages.reply_to_id != dropped.message_id AND dropped.reply_to_id != messages.message_id
		`, keepID, dropID)
		if err != nil {
			return false, err
		}
		matched, err := res.RowsAffected()
		folded = matched > 0
		return folded, err
	}); err != nil || !folded {
		return false, err
	}
	if err := migrateMessageReferencesTx(tx, dropID, keepID); err != nil {
		return false, err
	}
	if _, err := s.deleteMessages(tx, `message_id = ?`, dropID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
