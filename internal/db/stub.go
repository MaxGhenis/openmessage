package db

import (
	"database/sql"
	"strings"
)

// pendingStatusMarkers indicate a message whose content may still arrive (media
// downloading, message sending, etc.). An empty body for one of these is a
// placeholder, not a stub, so it must be kept.
var pendingStatusMarkers = []string{
	"DOWNLOADING", "UPLOADING", "SENDING", "YET_TO_SEND",
	"PROCESSING", "VALIDATING", "RESENDING", "QUEUED",
}

// IsEmptyStubMessage reports whether a message is a contentless "stub": no body,
// no media, and no reactions, with a terminal/complete status. These show up as
// "Empty message" in the thread (and wrongly surface conversations) and arise
// when group activity leaks an empty message into a 1:1 thread. Placeholders
// (still downloading/sending), system tombstones, and messages with no status
// recorded at all (Status "", as imports leave it) are NOT stubs. A Google
// frame without a MessageStatus is recorded as "unknown"
// (client.MessageStatusString), which counts as terminal, so a contentless one
// IS a stub.
func IsEmptyStubMessage(m *Message) bool {
	if m == nil {
		return false
	}
	if strings.TrimSpace(m.Body) != "" ||
		strings.TrimSpace(m.MediaID) != "" ||
		strings.TrimSpace(m.Reactions) != "" {
		return false
	}
	status := strings.ToUpper(strings.TrimSpace(m.Status))
	if status == "" || strings.HasPrefix(status, "TOMBSTONE") {
		return false
	}
	for _, marker := range pendingStatusMarkers {
		if strings.Contains(status, marker) {
			return false
		}
	}
	return true
}

// emptyStubSQLPredicate is the SQL form of IsEmptyStubMessage, used for the bulk
// repair. Keep it in sync with IsEmptyStubMessage / pendingStatusMarkers above.
const emptyStubSQLPredicate = `
	TRIM(body) = '' AND TRIM(COALESCE(media_id,'')) = '' AND TRIM(COALESCE(reactions,'')) = ''
	AND TRIM(status) != ''
	AND upper(status) NOT LIKE 'TOMBSTONE%'
	AND upper(status) NOT LIKE '%DOWNLOADING%' AND upper(status) NOT LIKE '%UPLOADING%'
	AND upper(status) NOT LIKE '%SENDING%' AND upper(status) NOT LIKE '%YET_TO_SEND%'
	AND upper(status) NOT LIKE '%PROCESSING%' AND upper(status) NOT LIKE '%VALIDATING%'
	AND upper(status) NOT LIKE '%RESENDING%' AND upper(status) NOT LIKE '%QUEUED%'
`

const msgEffUSExpr = `CASE WHEN timestamp_us > 0 THEN timestamp_us ELSE timestamp_ms * 1000 END`

type recencyWatermark struct {
	ts int64
	us int64
}

func recordRecencyWatermark(watermarks map[string]recencyWatermark, convID string, ts, us int64) {
	if convID == "" {
		return
	}
	effUS := effectiveTimestampUS(ts, us)
	if ts <= 0 && effUS <= 0 {
		return
	}
	prev := watermarks[convID]
	if ts > prev.ts {
		prev.ts = ts
	}
	if effUS > prev.us {
		prev.us = effUS
	}
	watermarks[convID] = prev
}

// RepairEmptyStubMessages deletes existing empty-stub messages (in a single
// batched statement) and recomputes the recency of conversations they were
// inflating. Conversations whose last_message_ts sits above the deleted stubs
// (e.g. legitimately ahead from metadata) are left alone. Returns the count.
func (s *Store) RepairEmptyStubMessages() (int, error) {
	// Affected conversations and the newest stub timestamps in each, BEFORE delete.
	rows, err := s.db.Query(`SELECT conversation_id, MAX(timestamp_ms), MAX(` + msgEffUSExpr + `) FROM messages WHERE ` + emptyStubSQLPredicate + ` GROUP BY conversation_id`)
	if err != nil {
		return 0, err
	}
	maxStub := map[string]recencyWatermark{}
	for rows.Next() {
		var conv string
		var wm recencyWatermark
		if err := rows.Scan(&conv, &wm.ts, &wm.us); err != nil {
			rows.Close()
			return 0, err
		}
		maxStub[conv] = wm
	}
	rows.Close()
	if len(maxStub) == 0 {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	res, err := s.deleteMessages(tx, emptyStubSQLPredicate)
	if err != nil {
		return 0, err
	}
	if err := recomputeConversationLastMessageTSIfAtMostTx(tx, maxStub); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// recomputeConversationLastMessageTSIfAtMostTx refreshes last_message_ts and
// last_message_us for each conversation whose stored recency sat at or below
// the removed messages' watermark.
func recomputeConversationLastMessageTSIfAtMostTx(tx *sql.Tx, maxRemovedByConv map[string]recencyWatermark) error {
	for conv, wm := range maxRemovedByConv {
		if _, err := tx.Exec(`
			UPDATE conversations
			SET last_message_ts = COALESCE((SELECT MAX(timestamp_ms) FROM messages WHERE conversation_id = ?), 0),
				last_message_us = COALESCE((SELECT MAX(`+msgEffUSExpr+`) FROM messages WHERE conversation_id = ?), 0)
			WHERE conversation_id = ?
				AND last_message_ts <= ?
				AND (last_message_us = 0 OR last_message_us <= ?)
		`, conv, conv, conv, wm.ts, wm.us); err != nil {
			return err
		}
	}
	return nil
}
