package db

import (
	"strconv"
	"strings"
	"time"
)

// signalDuplicateRanks ranks the Signal rows that share a conversation, sender
// and timestamp, best first: most reactions, then longest body, then lowest
// message_id. Before v0.2.9 the Signal message_id hash included the body, so
// one message could be stored twice; (conversation, sender, timestamp) is its
// true identity.
const signalDuplicateRanks = `
	SELECT
		message_id,
		ROW_NUMBER() OVER (
			PARTITION BY conversation_id, sender_number, timestamp_ms
			ORDER BY length(reactions) DESC, length(body) DESC, message_id ASC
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
	var dropped bool
	err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal'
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

// SignalReplyReadGraceMS guards against simultaneous-send races or minor clock
// skew when inferring that a 1:1 peer's incoming reply proves earlier outgoing
// Signal messages were seen.
const SignalReplyReadGraceMS = 5000

func signalStatusRankSQL(column string) string {
	norm := "UPPER(TRIM(" + column + "))"
	return `CASE
		WHEN ` + norm + ` IN ('READ', 'OUTGOING_READ', 'VIEWED') THEN 3
		WHEN ` + norm + ` IN ('DELIVERED', 'OUTGOING_DELIVERED') THEN 2
		WHEN ` + norm + ` IN ('SENT', 'OUTGOING_SENT', 'OUTGOING_COMPLETE', 'FAILED', 'OUTGOING_FAILED') OR ` + norm + ` LIKE 'OUTGOING_FAILED%' THEN 1
		ELSE 0
	END`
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

// backfillSignalReadByReplies upgrades historical 1:1 outgoing Signal messages
// to "read" once per database that contains Signal rows, when a later incoming
// message from the recipient already exists.
func (s *Store) backfillSignalReadByReplies() error {
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS db_migrations (
			name TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL DEFAULT 0
		)
	`); err != nil {
		return err
	}
	const migrationName = "signal_read_by_replies_v1"
	var alreadyApplied bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM db_migrations WHERE name = ?)`, migrationName).Scan(&alreadyApplied); err != nil || alreadyApplied {
		return err
	}
	var hasSignalRows bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM messages WHERE source_platform = 'signal' AND timestamp_ms > 0)`).Scan(&hasSignalRows); err != nil || !hasSignalRows {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`
		WITH latest_incoming AS (
			SELECT conversation_id, MAX(timestamp_ms) AS max_ts
			FROM messages
			WHERE source_platform = 'signal'
			  AND is_from_me = 0
			  AND conversation_id >= 'signal:' AND conversation_id < 'signal;'
			  AND timestamp_ms > 0
			GROUP BY conversation_id
		)
		UPDATE messages
		SET status = 'read'
		WHERE source_platform = 'signal'
		  AND is_from_me = 1
		  AND conversation_id >= 'signal:' AND conversation_id < 'signal;'
		  AND timestamp_ms > 0
		  AND (`+signalStatusLowerThanRankPredicate("status", 3)+`)
		  AND EXISTS (
			SELECT 1 FROM latest_incoming li
			WHERE li.conversation_id = messages.conversation_id
			  AND messages.timestamp_ms <= li.max_ts - ?
		  )
	`, SignalReplyReadGraceMS); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO db_migrations (name, applied_at) VALUES (?, ?)`, migrationName, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
