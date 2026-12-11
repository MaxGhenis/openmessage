package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

const (
	SettingSendReadReceipts                           = "send_read_receipts"
	settingLegacyWhatsAppReadReceiptSuppressionSeeded = "legacy_whatsapp_read_receipt_suppression_seeded"
	readReceiptSkewWindowMS                           = int64(15 * 60 * 1000)
	readReceiptForwardPageCap                         = 200
	messageSeqExpr                                    = "(CASE WHEN ingest_seq > 0 THEN ingest_seq ELSE (rowid << 10) END)"
)

type dbQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

type dbExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func markLegacyWhatsAppReadReceiptSuppressionSeeded(exec dbExecer) error {
	_, err := exec.Exec(`
		INSERT INTO settings (key, value, updated_at)
		VALUES (?, '1', 0)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at
	`, settingLegacyWhatsAppReadReceiptSuppressionSeeded)
	return err
}

type ReadReceiptCursor struct {
	ConversationID      string
	LastMessageTS       int64
	LastMessageID       string
	LastMessageRowID    int64
	BackdatedFloorRowID int64
	AckedIDsAtTS        []string
	PendingSinceTS      int64
	PendingSinceRowID   int64
	PendingMaxRowID     int64
	SuppressedRowID     int64
	PreservePending     bool
	UpdatedAt           int64
}

type UnreadReceiptBatch struct {
	Conversation             *Conversation
	Cursor                   *ReadReceiptCursor
	Targets                  []*Message
	TargetRowIDs             map[string]int64
	MaxTS                    int64
	LatestCanonicalID        string
	FallbackGoogleTargetID   string
	LastTargetRowID          int64
	BackdatedFloorRowID      int64
	FirstTargetRowID         int64
	SnapshotMaxRowID         int64
	OverallMaxTS             int64
	OverallLatestCanonicalID string
	AckedIDsAtTS             []string
	HasMore                  bool
}

type messageWithRowID struct {
	rowID int64
	msg   *Message
}

// GetSetting returns a persisted setting value and whether it was present.
func (s *Store) GetSetting(key string) (string, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false, nil
	}
	var value string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// SetSetting persists a setting key-value pair.
func (s *Store) SetSetting(key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	nowMS := time.Now().UnixMilli()
	_, err := s.db.Exec(`
		INSERT INTO settings (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at
	`, key, value, nowMS)
	return err
}

// SendReadReceiptsEnabled reports whether outbound read receipts are enabled.
// When unset, outbound read receipts default to true.
func (s *Store) SendReadReceiptsEnabled() (bool, error) {
	raw, ok, err := s.GetSetting(SettingSendReadReceipts)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, nil
	}
}

// SetSendReadReceiptsEnabled persists whether outbound read receipts are enabled.
func (s *Store) SetSendReadReceiptsEnabled(enabled bool) error {
	value := "false"
	if enabled {
		value = "true"
	}
	return s.SetSetting(SettingSendReadReceipts, value)
}

func normalizeCursorIDs(ids []string, extraID string) []string {
	seen := make(map[string]struct{}, len(ids)+1)
	out := make([]string, 0, len(ids)+1)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || strings.HasPrefix(id, "tmp_") {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range ids {
		add(id)
	}
	add(extraID)
	sort.Strings(out)
	return out
}

func decodeCursorIDs(raw, fallbackID string) []string {
	var parsed []string
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &parsed)
	}
	return normalizeCursorIDs(parsed, fallbackID)
}

func encodeCursorIDs(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return ""
	}
	return string(b)
}

// GetReadReceiptCursor returns the last outbound read-receipt watermark for a conversation.
func (s *Store) GetReadReceiptCursor(conversationID string) (*ReadReceiptCursor, error) {
	return getReadReceiptCursorTx(s.db, conversationID)
}

func getReadReceiptCursorTx(q dbQueryer, conversationID string) (*ReadReceiptCursor, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, nil
	}
	cursor := &ReadReceiptCursor{}
	var rawAckedIDs string
	err := q.QueryRow(`
		SELECT conversation_id, last_message_ts, last_message_id, last_message_rowid, backdated_floor_rowid, acked_ids_at_ts,
		       pending_since_ts, pending_since_rowid, pending_max_rowid, suppressed_rowid, updated_at
		FROM read_receipt_cursors
		WHERE conversation_id = ?
	`, conversationID).Scan(
		&cursor.ConversationID,
		&cursor.LastMessageTS,
		&cursor.LastMessageID,
		&cursor.LastMessageRowID,
		&cursor.BackdatedFloorRowID,
		&rawAckedIDs,
		&cursor.PendingSinceTS,
		&cursor.PendingSinceRowID,
		&cursor.PendingMaxRowID,
		&cursor.SuppressedRowID,
		&cursor.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cursor.AckedIDsAtTS = decodeCursorIDs(rawAckedIDs, cursor.LastMessageID)
	return cursor, nil
}

// UpsertReadReceiptCursor monotonically advances the outbound read-receipt watermark.
func (s *Store) UpsertReadReceiptCursor(cursor ReadReceiptCursor) error {
	cursor.ConversationID = strings.TrimSpace(cursor.ConversationID)
	cursor.LastMessageID = strings.TrimSpace(cursor.LastMessageID)
	if cursor.ConversationID == "" || (cursor.LastMessageTS <= 0 && cursor.SuppressedRowID <= 0 && cursor.LastMessageRowID <= 0 && cursor.BackdatedFloorRowID <= 0) {
		return nil
	}
	if cursor.UpdatedAt <= 0 {
		cursor.UpdatedAt = time.Now().UnixMilli()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := upsertReadReceiptCursorTx(tx, cursor); err != nil {
		return err
	}
	return tx.Commit()
}

func lookupMessageRowIDAndTS(q dbQueryer, messageID string) (int64, int64) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return 0, 0
	}
	var rowID, ts int64
	if err := q.QueryRow(`SELECT `+messageSeqExpr+`, timestamp_ms FROM messages WHERE message_id = ?`, messageID).Scan(&rowID, &ts); err != nil {
		return 0, 0
	}
	return rowID, ts
}

func lookupConversationMaxRowID(q dbQueryer, conversationID string) int64 {
	var rowID sql.NullInt64
	if err := q.QueryRow(`SELECT MAX(`+messageSeqExpr+`) FROM messages WHERE conversation_id = ?`, conversationID).Scan(&rowID); err != nil || !rowID.Valid {
		return 0
	}
	return rowID.Int64
}

func upsertReadReceiptCursorTx(tx *sql.Tx, cursor ReadReceiptCursor) error {
	cursor.ConversationID = strings.TrimSpace(cursor.ConversationID)
	cursor.LastMessageID = strings.TrimSpace(cursor.LastMessageID)
	if cursor.ConversationID == "" || (cursor.LastMessageTS <= 0 && cursor.SuppressedRowID <= 0 && cursor.LastMessageRowID <= 0 && cursor.BackdatedFloorRowID <= 0) {
		return nil
	}
	if cursor.UpdatedAt <= 0 {
		cursor.UpdatedAt = time.Now().UnixMilli()
	}
	if cursor.LastMessageTS > 0 && cursor.LastMessageRowID <= 0 {
		if cursor.LastMessageID != "" {
			cursor.LastMessageRowID, _ = lookupMessageRowIDAndTS(tx, cursor.LastMessageID)
		}
		if cursor.LastMessageRowID <= 0 {
			cursor.LastMessageRowID = lookupConversationMaxRowID(tx, cursor.ConversationID)
		}
	}
	incomingIDs := normalizeCursorIDs(cursor.AckedIDsAtTS, cursor.LastMessageID)

	var existingTS, existingRowID, existingBackdatedFloorRowID, existingPendingTS, existingPendingRowID, existingPendingMaxRowID, existingSuppressedRowID int64
	var existingID, existingRawAcked string
	err := tx.QueryRow(`
		SELECT last_message_ts, last_message_id, last_message_rowid, backdated_floor_rowid, acked_ids_at_ts,
		       pending_since_ts, pending_since_rowid, pending_max_rowid, suppressed_rowid
		FROM read_receipt_cursors
		WHERE conversation_id = ?
	`, cursor.ConversationID).Scan(
		&existingTS, &existingID, &existingRowID, &existingBackdatedFloorRowID, &existingRawAcked,
		&existingPendingTS, &existingPendingRowID, &existingPendingMaxRowID, &existingSuppressedRowID,
	)
	nextSuppressedRowID := max(existingSuppressedRowID, cursor.SuppressedRowID)
	nextBackdatedFloorRowID := max(existingRowID, max(existingBackdatedFloorRowID, max(cursor.BackdatedFloorRowID, max(cursor.LastMessageRowID, nextSuppressedRowID))))
	nextPendingTS := int64(0)
	nextPendingRowID := int64(0)
	nextPendingMaxRowID := int64(0)
	if cursor.PreservePending {
		nextPendingTS = existingPendingTS
		nextPendingRowID = existingPendingRowID
		nextPendingMaxRowID = existingPendingMaxRowID
	}

	switch {
	case errors.Is(err, sql.ErrNoRows):
		initFloor := max(cursor.BackdatedFloorRowID, max(cursor.LastMessageRowID, cursor.SuppressedRowID))
		_, err = tx.Exec(`
			INSERT INTO read_receipt_cursors (
				conversation_id, last_message_ts, last_message_id, last_message_rowid, backdated_floor_rowid, acked_ids_at_ts,
				pending_since_ts, pending_since_rowid, pending_max_rowid, suppressed_rowid, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?)
		`, cursor.ConversationID, max(int64(0), cursor.LastMessageTS), cursor.LastMessageID, cursor.LastMessageRowID,
			initFloor, encodeCursorIDs(incomingIDs), cursor.SuppressedRowID, cursor.UpdatedAt)
		return err
	case err != nil:
		return err
	case cursor.LastMessageTS < existingTS:
		// Keep last_message_rowid tied strictly to existingTS; only advance
		// backdated_floor_rowid and suppressed_rowid monotonically.
		if nextBackdatedFloorRowID <= existingBackdatedFloorRowID && nextSuppressedRowID <= existingSuppressedRowID &&
			nextPendingTS == existingPendingTS && nextPendingMaxRowID == existingPendingMaxRowID {
			return nil
		}
		_, err = tx.Exec(`
			UPDATE read_receipt_cursors
			SET backdated_floor_rowid = ?, suppressed_rowid = ?,
			    pending_since_ts = ?, pending_since_rowid = ?, pending_max_rowid = ?,
			    updated_at = MAX(updated_at, ?)
			WHERE conversation_id = ?
		`, nextBackdatedFloorRowID, nextSuppressedRowID, nextPendingTS, nextPendingRowID, nextPendingMaxRowID, cursor.UpdatedAt, cursor.ConversationID)
		return err
	case cursor.LastMessageTS > existingTS:
		_, err = tx.Exec(`
			UPDATE read_receipt_cursors
			SET last_message_ts = ?, last_message_id = ?, last_message_rowid = ?, backdated_floor_rowid = ?, acked_ids_at_ts = ?,
			    pending_since_ts = ?, pending_since_rowid = ?, pending_max_rowid = ?, suppressed_rowid = ?, updated_at = ?
			WHERE conversation_id = ?
		`, cursor.LastMessageTS, cursor.LastMessageID, cursor.LastMessageRowID, nextBackdatedFloorRowID,
			encodeCursorIDs(incomingIDs), nextPendingTS, nextPendingRowID, nextPendingMaxRowID,
			nextSuppressedRowID, cursor.UpdatedAt, cursor.ConversationID)
		return err
	default:
		existingIDs := decodeCursorIDs(existingRawAcked, existingID)
		merged := make([]string, 0, len(existingIDs)+len(incomingIDs))
		merged = append(merged, existingIDs...)
		merged = append(merged, incomingIDs...)
		merged = normalizeCursorIDs(merged, "")

		nextID := existingID
		if cursor.LastMessageID != "" && (nextID == "" || cursor.LastMessageRowID > existingRowID) {
			nextID = cursor.LastMessageID
		}
		nextRowID := max(existingRowID, cursor.LastMessageRowID)
		mergedRaw := encodeCursorIDs(merged)
		if nextID == existingID && nextRowID == existingRowID &&
			nextBackdatedFloorRowID == existingBackdatedFloorRowID &&
			nextSuppressedRowID == existingSuppressedRowID &&
			nextPendingTS == existingPendingTS && nextPendingMaxRowID == existingPendingMaxRowID &&
			mergedRaw == encodeCursorIDs(existingIDs) && (existingRawAcked != "" || mergedRaw == "") {
			return nil
		}
		_, err = tx.Exec(`
			UPDATE read_receipt_cursors
			SET last_message_id = ?, last_message_rowid = ?, backdated_floor_rowid = ?, acked_ids_at_ts = ?,
			    pending_since_ts = ?, pending_since_rowid = ?, pending_max_rowid = ?,
			    suppressed_rowid = ?, updated_at = ?
			WHERE conversation_id = ?
		`, nextID, nextRowID, nextBackdatedFloorRowID, mergedRaw, nextPendingTS, nextPendingRowID, nextPendingMaxRowID,
			nextSuppressedRowID, cursor.UpdatedAt, cursor.ConversationID)
		return err
	}
}

func recordPendingReadReceiptFloorTx(tx *sql.Tx, conversationID string, pendingTS, pendingRowID, pendingMaxRowID, updatedAt int64) error {
	if conversationID == "" || (pendingTS <= 0 && pendingMaxRowID <= 0) {
		return nil
	}
	if updatedAt <= 0 {
		updatedAt = time.Now().UnixMilli()
	}
	var existingPendingTS, existingPendingRowID, existingPendingMaxRowID int64
	err := tx.QueryRow(`
		SELECT pending_since_ts, pending_since_rowid, pending_max_rowid
		FROM read_receipt_cursors
		WHERE conversation_id = ?
	`, conversationID).Scan(&existingPendingTS, &existingPendingRowID, &existingPendingMaxRowID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.Exec(`
			INSERT INTO read_receipt_cursors (
				conversation_id, last_message_ts, last_message_id, last_message_rowid, acked_ids_at_ts,
				pending_since_ts, pending_since_rowid, pending_max_rowid, suppressed_rowid, updated_at
			) VALUES (?, 0, '', 0, '', ?, ?, ?, 0, ?)
		`, conversationID, pendingTS, pendingRowID, pendingMaxRowID, updatedAt)
		return err
	case err != nil:
		return err
	default:
		nextTS := existingPendingTS
		nextRowID := existingPendingRowID
		if pendingTS > 0 && (nextTS == 0 || pendingTS < nextTS) {
			nextTS = pendingTS
			nextRowID = pendingRowID
		} else if pendingTS > 0 && pendingTS == nextTS && pendingRowID > 0 && (nextRowID == 0 || pendingRowID < nextRowID) {
			nextRowID = pendingRowID
		}
		nextMaxRowID := max(existingPendingMaxRowID, pendingMaxRowID)
		if nextTS == existingPendingTS && nextRowID == existingPendingRowID && nextMaxRowID == existingPendingMaxRowID {
			return nil
		}
		_, err = tx.Exec(`
			UPDATE read_receipt_cursors
			SET pending_since_ts = ?, pending_since_rowid = ?, pending_max_rowid = ?, updated_at = ?
			WHERE conversation_id = ?
		`, nextTS, nextRowID, nextMaxRowID, updatedAt, conversationID)
		return err
	}
}

func scanMessagesWithRowID(rows *sql.Rows) ([]messageWithRowID, error) {
	var out []messageWithRowID
	for rows.Next() {
		var rowID int64
		m := &Message{}
		if err := rows.Scan(
			&rowID,
			&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber,
			&m.Body, &m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe,
			&m.MediaID, &m.MimeType, &m.DecryptionKey, &m.Reactions,
			&m.ReplyToID, &m.SourcePlatform, &m.SourceID,
			&m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel, &m.Edited, &m.FromHistorySync,
		); err != nil {
			return nil, err
		}
		out = append(out, messageWithRowID{rowID: rowID, msg: m})
	}
	return out, rows.Err()
}

func recentMessagesWithRowIDTx(q dbQueryer, conversationID string, limit int) ([]messageWithRowID, error) {
	rows, err := q.Query(`
		SELECT `+messageSeqExpr+`, `+messageColumns+`
		FROM messages
		WHERE conversation_id = ?
		ORDER BY timestamp_ms DESC, `+messageSeqExpr+` DESC
		LIMIT ?
	`, conversationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessagesWithRowID(rows)
}

func forwardMessagesPageTx(q dbQueryer, conversationID string, sinceTS, afterRowID int64, limit int) ([]messageWithRowID, error) {
	query := `
		SELECT ` + messageSeqExpr + `, ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms >= ?
		ORDER BY timestamp_ms ASC, ` + messageSeqExpr + ` ASC
		LIMIT ?
	`
	args := []any{conversationID, sinceTS, limit}
	if afterRowID > 0 {
		query = `
			SELECT ` + messageSeqExpr + `, ` + messageColumns + `
			FROM messages
			WHERE conversation_id = ? AND (timestamp_ms, ` + messageSeqExpr + `) > (?, ?)
			ORDER BY timestamp_ms ASC, ` + messageSeqExpr + ` ASC
			LIMIT ?
		`
		args = []any{conversationID, sinceTS, afterRowID, limit}
	}
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessagesWithRowID(rows)
}

func backdatedSkewMessagesPageTx(q dbQueryer, conversationID string, sinceTS, beforeTS, afterSeq, maxSeq int64, limit int) ([]messageWithRowID, error) {
	query := `
		SELECT ` + messageSeqExpr + `, ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ?
		  AND ` + messageSeqExpr + ` > ?
		  AND timestamp_ms >= ? AND timestamp_ms < ?
	`
	args := []any{conversationID, afterSeq, sinceTS, beforeTS}
	if maxSeq > 0 {
		query += ` AND ` + messageSeqExpr + ` <= ?`
		args = append(args, maxSeq)
	}
	query += ` ORDER BY ` + messageSeqExpr + ` ASC LIMIT ?`
	args = append(args, limit)
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessagesWithRowID(rows)
}

// SelectUnreadReceiptBatch resolves the conversation and incoming messages that
// have not yet been acknowledged with an outbound read receipt.
func (s *Store) SelectUnreadReceiptBatch(conversationID string, limit int) (*UnreadReceiptBatch, error) {
	return selectUnreadReceiptBatchTx(s.db, conversationID, limit, 0, 0)
}

// SelectUnreadReceiptBatchBounded resolves unacknowledged incoming messages up
// to maxRowID (when positive) so follow-up pagination does not sweep newly
// arrived messages inserted after the initial batch snapshot.
func (s *Store) SelectUnreadReceiptBatchBounded(conversationID string, limit int, maxRowID int64) (*UnreadReceiptBatch, error) {
	return selectUnreadReceiptBatchTx(s.db, conversationID, limit, maxRowID, 0)
}

// SelectUnreadReceiptBatchBoundedWithSuppression resolves unacknowledged incoming
// messages up to maxRowID while also skipping any sequence <= minSuppressedRowID.
func (s *Store) SelectUnreadReceiptBatchBoundedWithSuppression(conversationID string, limit int, maxRowID, minSuppressedRowID int64) (*UnreadReceiptBatch, error) {
	return selectUnreadReceiptBatchTx(s.db, conversationID, limit, maxRowID, minSuppressedRowID)
}

// MarkConversationReadAndSelectReceiptBatch atomically selects unread receipt
// targets (recording a retry floor when persistPendingFloor is true, or
// advancing full-snapshot local suppression when false) and clears unread_count
// in one SQLite transaction.
func (s *Store) MarkConversationReadAndSelectReceiptBatch(conversationID string, limit int, persistPendingFloor bool) (*UnreadReceiptBatch, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, sql.ErrNoRows
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	snapshotMaxRowID := lookupConversationMaxRowID(tx, conversationID)
	batch, err := selectUnreadReceiptBatchTx(tx, conversationID, limit, snapshotMaxRowID, 0)
	if err != nil {
		return nil, err
	}
	nowMS := time.Now().UnixMilli()
	if persistPendingFloor && len(batch.Targets) > 0 {
		first := batch.Targets[0]
		if first != nil && first.TimestampMS > 0 {
			if err := recordPendingReadReceiptFloorTx(tx, conversationID, first.TimestampMS, batch.FirstTargetRowID, batch.SnapshotMaxRowID, nowMS); err != nil {
				return nil, err
			}
		}
	} else if !persistPendingFloor && (batch.SnapshotMaxRowID > 0 || batch.OverallMaxTS > 0 || batch.Conversation.UnreadCount > 0 || (batch.Cursor != nil && (batch.Cursor.PendingSinceTS > 0 || batch.Cursor.PendingMaxRowID > 0))) {
		if err := advanceCursorToMaxRowIDTx(tx, conversationID, batch.SnapshotMaxRowID, nowMS); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE conversations SET unread_count = 0 WHERE conversation_id = ?`, conversationID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return batch, nil
}

func selectUnreadReceiptBatchTx(q dbQueryer, conversationID string, limit int, maxRowID, minSuppressedRowID int64) (*UnreadReceiptBatch, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, sql.ErrNoRows
	}
	if limit <= 0 {
		limit = 50
	}
	convo, err := queryConversation(q, conversationID)
	if err != nil {
		return nil, err
	}
	cursor, err := getReadReceiptCursorTx(q, conversationID)
	if err != nil {
		return nil, err
	}
	effectiveSuppressed := minSuppressedRowID
	if cursor != nil && cursor.SuppressedRowID > effectiveSuppressed {
		effectiveSuppressed = cursor.SuppressedRowID
	}
	snapshotMaxRowID := lookupConversationMaxRowID(q, conversationID)
	if maxRowID > 0 && (snapshotMaxRowID == 0 || maxRowID < snapshotMaxRowID) {
		snapshotMaxRowID = maxRowID
	}

	recentWindow := max(limit*2, 100)
	if (cursor == nil || (cursor.LastMessageTS == 0 && cursor.PendingSinceTS == 0)) && convo.UnreadCount > 0 {
		recentWindow = max(recentWindow, convo.UnreadCount*2)
	}
	recentEntries, err := recentMessagesWithRowIDTx(q, conversationID, recentWindow)
	if err != nil {
		return nil, err
	}

	var overallMaxTS, overallLatestRowID int64
	var overallLatestCanonicalID string
	for _, entry := range recentEntries {
		if maxRowID > 0 && entry.rowID > maxRowID {
			continue
		}
		if entry.msg == nil || entry.msg.TimestampMS <= 0 || strings.HasPrefix(entry.msg.MessageID, "tmp_") {
			continue
		}
		overallMaxTS = entry.msg.TimestampMS
		overallLatestCanonicalID = entry.msg.MessageID
		overallLatestRowID = entry.rowID
		break
	}

	ackedSet := make(map[string]struct{})
	if cursor != nil && cursor.LastMessageTS > 0 {
		for _, id := range normalizeCursorIDs(cursor.AckedIDsAtTS, cursor.LastMessageID) {
			ackedSet[id] = struct{}{}
		}
	}

	var selectedEntries []messageWithRowID
	hasMore := false

	switch {
	case cursor != nil && cursor.LastMessageTS > 0:
		anchorTS := cursor.LastMessageTS
		anchorRowID := cursor.LastMessageRowID
		scanAnchorTS := anchorTS
		if cursor.LastMessageID != "" {
			msgRowID, msgTS := lookupMessageRowIDAndTS(q, cursor.LastMessageID)
			if anchorRowID <= 0 && msgRowID > 0 {
				anchorRowID = msgRowID
			}
			if msgTS > 0 && msgTS < scanAnchorTS {
				scanAnchorTS = msgTS
			}
		}
		sinceTS := max(int64(1), scanAnchorTS-readReceiptSkewWindowMS)
		if anchorRowID > 0 || cursor.BackdatedFloorRowID > 0 || effectiveSuppressed > 0 {
			afterBackdatedSeq := max(anchorRowID, max(cursor.BackdatedFloorRowID, effectiveSuppressed))
			for {
				page, pageErr := backdatedSkewMessagesPageTx(q, conversationID, sinceTS, anchorTS, afterBackdatedSeq, maxRowID, readReceiptForwardPageCap)
				if pageErr != nil {
					return nil, pageErr
				}
				if len(page) == 0 {
					break
				}
				for _, entry := range page {
					if entry.msg == nil || entry.msg.TimestampMS <= 0 {
						continue
					}
					afterBackdatedSeq = entry.rowID
					if entry.msg.IsFromMe || strings.HasPrefix(entry.msg.MessageID, "tmp_") || entry.msg.FromHistorySync {
						continue
					}
					if _, inAcked := ackedSet[entry.msg.MessageID]; inAcked {
						continue
					}
					if len(selectedEntries) >= limit {
						hasMore = true
						break
					}
					selectedEntries = append(selectedEntries, entry)
				}
				if hasMore || len(page) < readReceiptForwardPageCap {
					break
				}
			}
		}

		var lastScannedTS, lastScannedRowID int64
		sawOutgoingAtAnchorWithoutRow := false
		for !hasMore {
			pageTS := anchorTS
			if lastScannedTS > pageTS {
				pageTS = lastScannedTS
			}
			page, pageErr := forwardMessagesPageTx(q, conversationID, pageTS, lastScannedRowID, readReceiptForwardPageCap)
			if pageErr != nil {
				return nil, pageErr
			}
			if len(page) == 0 {
				break
			}
			for _, entry := range page {
				if entry.msg == nil || entry.msg.TimestampMS <= 0 {
					continue
				}
				lastScannedTS = entry.msg.TimestampMS
				lastScannedRowID = entry.rowID
				if maxRowID > 0 && entry.rowID > maxRowID {
					continue
				}
				if effectiveSuppressed > 0 && entry.rowID <= effectiveSuppressed {
					continue
				}

				_, inAcked := ackedSet[entry.msg.MessageID]
				if entry.msg.IsFromMe {
					if anchorRowID == 0 && entry.msg.TimestampMS == anchorTS && inAcked {
						sawOutgoingAtAnchorWithoutRow = true
					}
					continue
				}
				if strings.HasPrefix(entry.msg.MessageID, "tmp_") || entry.msg.FromHistorySync || inAcked {
					continue
				}

				afterCursor := false
				switch {
				case entry.msg.TimestampMS > anchorTS:
					afterCursor = true
				case entry.msg.TimestampMS == anchorTS:
					if anchorRowID > 0 {
						afterCursor = entry.rowID > anchorRowID
					} else if len(ackedSet) > 0 && !sawOutgoingAtAnchorWithoutRow {
						afterCursor = true
					}
				}
				if !afterCursor {
					continue
				}
				if len(selectedEntries) >= limit {
					hasMore = true
					break
				}
				selectedEntries = append(selectedEntries, entry)
			}
			if hasMore || len(page) < readReceiptForwardPageCap {
				break
			}
		}

	case cursor != nil && cursor.LastMessageTS == 0 && cursor.PendingSinceTS > 0:
		var lastScannedTS, lastScannedRowID int64
		for {
			pageTS := cursor.PendingSinceTS
			if lastScannedTS > pageTS {
				pageTS = lastScannedTS
			}
			page, pageErr := forwardMessagesPageTx(q, conversationID, pageTS, lastScannedRowID, readReceiptForwardPageCap)
			if pageErr != nil {
				return nil, pageErr
			}
			if len(page) == 0 {
				break
			}
			for _, entry := range page {
				if entry.msg == nil || entry.msg.TimestampMS <= 0 {
					continue
				}
				lastScannedTS = entry.msg.TimestampMS
				lastScannedRowID = entry.rowID
				if maxRowID > 0 && entry.rowID > maxRowID {
					continue
				}
				if effectiveSuppressed > 0 && entry.rowID <= effectiveSuppressed {
					continue
				}
				if entry.msg.IsFromMe || entry.msg.FromHistorySync || strings.HasPrefix(entry.msg.MessageID, "tmp_") {
					continue
				}
				if entry.msg.TimestampMS == cursor.PendingSinceTS && cursor.PendingSinceRowID > 0 && entry.rowID < cursor.PendingSinceRowID {
					continue
				}
				if len(selectedEntries) >= limit {
					hasMore = true
					break
				}
				selectedEntries = append(selectedEntries, entry)
			}
			if hasMore || len(page) < readReceiptForwardPageCap {
				break
			}
		}

	case convo.UnreadCount > 0:
		var allUnread []messageWithRowID
		var outgoingFloorRowID int64
		for _, entry := range recentEntries {
			if maxRowID > 0 && entry.rowID > maxRowID {
				continue
			}
			if effectiveSuppressed > 0 && entry.rowID <= effectiveSuppressed {
				continue
			}
			if entry.msg == nil || entry.msg.TimestampMS <= 0 || strings.HasPrefix(entry.msg.MessageID, "tmp_") {
				continue
			}
			if entry.msg.FromHistorySync {
				continue
			}
			if entry.msg.IsFromMe {
				if entry.rowID > outgoingFloorRowID {
					outgoingFloorRowID = entry.rowID
				}
				continue
			}
			if outgoingFloorRowID > 0 && entry.rowID <= outgoingFloorRowID {
				continue
			}
			allUnread = append(allUnread, entry)
			if len(allUnread) >= convo.UnreadCount {
				break
			}
		}
		for i, j := 0, len(allUnread)-1; i < j; i, j = i+1, j-1 {
			allUnread[i], allUnread[j] = allUnread[j], allUnread[i]
		}
		if len(allUnread) > limit {
			hasMore = true
			selectedEntries = allUnread[:limit]
		} else {
			selectedEntries = allUnread
		}
	}

	selected := make([]*Message, len(selectedEntries))
	selectedSet := make(map[string]struct{}, len(selectedEntries))
	targetRowIDs := make(map[string]int64, len(selectedEntries))
	var firstTargetRowID, lastTargetRowID, maxSelectedRowID int64
	for i, entry := range selectedEntries {
		selected[i] = entry.msg
		selectedSet[entry.msg.MessageID] = struct{}{}
		targetRowIDs[entry.msg.MessageID] = entry.rowID
		if i == 0 {
			firstTargetRowID = entry.rowID
		}
		lastTargetRowID = entry.rowID
		if entry.rowID > maxSelectedRowID {
			maxSelectedRowID = entry.rowID
		}
	}

	maxTS := overallMaxTS
	latestCanonicalID := overallLatestCanonicalID
	var backdatedFloorRowID int64
	if cursor != nil && cursor.BackdatedFloorRowID > backdatedFloorRowID {
		backdatedFloorRowID = cursor.BackdatedFloorRowID
	}
	if maxSelectedRowID > backdatedFloorRowID {
		backdatedFloorRowID = maxSelectedRowID
	}
	if hasMore && len(selectedEntries) > 0 {
		last := selectedEntries[len(selectedEntries)-1]
		maxTS = last.msg.TimestampMS
		latestCanonicalID = last.msg.MessageID
		// Keep tie anchor strictly scoped to maxTS so an earlier backdated row
		// with a higher sequence never blocks tied rows at maxTS on page 2.
		lastTargetRowID = maxRowIDAtTS(selectedEntries, maxTS)
	} else {
		if len(selectedEntries) > 0 {
			last := selectedEntries[len(selectedEntries)-1]
			if last.msg.TimestampMS > maxTS {
				maxTS = last.msg.TimestampMS
				latestCanonicalID = last.msg.MessageID
			}
		}
		lastTargetRowID = maxRowIDAtTS(selectedEntries, maxTS)
		if overallLatestRowID > lastTargetRowID && maxTS == overallMaxTS {
			lastTargetRowID = overallLatestRowID
		}
		if lastTargetRowID > backdatedFloorRowID {
			backdatedFloorRowID = lastTargetRowID
		}
	}

	var ackedAtMaxTS []string
	if maxTS > 0 {
		atMaxTS := recentEntries
		if hasMore {
			pageAtMax, err := forwardMessagesPageTx(q, conversationID, maxTS, 0, readReceiptForwardPageCap)
			if err == nil {
				atMaxTS = pageAtMax
			}
		}
		sawOutgoingAtMaxTS := false
		for _, entry := range atMaxTS {
			if entry.msg == nil || entry.msg.TimestampMS != maxTS || strings.HasPrefix(entry.msg.MessageID, "tmp_") {
				continue
			}
			if hasMore && lastTargetRowID > 0 && entry.rowID > lastTargetRowID {
				continue
			}
			if entry.msg.IsFromMe {
				sawOutgoingAtMaxTS = true
			}
			if len(selected) > 0 {
				_, inSelected := selectedSet[entry.msg.MessageID]
				_, inPriorAcked := ackedSet[entry.msg.MessageID]
				if entry.msg.IsFromMe || (!hasMore && sawOutgoingAtMaxTS) || inSelected || (cursor != nil && cursor.LastMessageTS == maxTS && inPriorAcked) {
					ackedAtMaxTS = append(ackedAtMaxTS, entry.msg.MessageID)
				}
			} else {
				ackedAtMaxTS = append(ackedAtMaxTS, entry.msg.MessageID)
			}
		}
		ackedAtMaxTS = normalizeCursorIDs(ackedAtMaxTS, latestCanonicalID)
	}

	var fallbackGoogleTargetID string
	for i := len(selectedEntries) - 1; i >= 0; i-- {
		m := selectedEntries[i].msg
		if m != nil && !m.IsFromMe && !m.FromHistorySync && m.MessageID != "" && !strings.HasPrefix(m.MessageID, "tmp_") {
			fallbackGoogleTargetID = m.MessageID
			break
		}
	}

	return &UnreadReceiptBatch{
		Conversation:             convo,
		Cursor:                   cursor,
		Targets:                  selected,
		TargetRowIDs:             targetRowIDs,
		MaxTS:                    maxTS,
		LatestCanonicalID:        latestCanonicalID,
		FallbackGoogleTargetID:   fallbackGoogleTargetID,
		LastTargetRowID:          lastTargetRowID,
		BackdatedFloorRowID:      backdatedFloorRowID,
		FirstTargetRowID:         firstTargetRowID,
		SnapshotMaxRowID:         snapshotMaxRowID,
		OverallMaxTS:             overallMaxTS,
		OverallLatestCanonicalID: overallLatestCanonicalID,
		AckedIDsAtTS:             ackedAtMaxTS,
		HasMore:                  hasMore,
	}, nil
}

func maxRowIDAtTS(entries []messageWithRowID, ts int64) int64 {
	var best int64
	for _, entry := range entries {
		if entry.msg != nil && entry.msg.TimestampMS == ts && entry.rowID > best {
			best = entry.rowID
		}
	}
	return best
}

// SelectUnreadReceiptTargets resolves the conversation and incoming messages that
// have not yet been acknowledged with an outbound read receipt.
func (s *Store) SelectUnreadReceiptTargets(conversationID string, limit int) (convo *Conversation, msgs []*Message, maxTS int64, latestCanonicalID string, err error) {
	batch, err := s.SelectUnreadReceiptBatch(conversationID, limit)
	if err != nil {
		return nil, nil, 0, "", err
	}
	return batch.Conversation, batch.Targets, batch.MaxTS, batch.LatestCanonicalID, nil
}

// ReconcileUnreadAfterSelfRead advances the outbound read-receipt watermark when
// messages in conversationID are read on the user's phone/other device and trims
// unread_count to any remaining newer un-receipted incoming messages in a
// single atomic transaction without truncating large unread counts.
func (s *Store) ReconcileUnreadAfterSelfRead(conversationID string, maxTS int64, latestID string, ackedIDs []string) (bool, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" || maxTS <= 0 {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if err := upsertReadReceiptCursorTx(tx, ReadReceiptCursor{
		ConversationID: conversationID,
		LastMessageTS:  maxTS,
		LastMessageID:  latestID,
		AckedIDsAtTS:   ackedIDs,
	}); err != nil {
		return false, err
	}
	convo, err := getConversationTx(tx, conversationID)
	if err != nil {
		return false, err
	}
	if convo == nil || convo.UnreadCount <= 0 {
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}
	batch, err := selectUnreadReceiptBatchTx(tx, conversationID, convo.UnreadCount+1, 0, 0)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return false, nil
		}
		return false, err
	}
	nextUnread := min(convo.UnreadCount, len(batch.Targets))
	changed := false
	if nextUnread < convo.UnreadCount {
		if _, err := tx.Exec(
			`UPDATE conversations SET unread_count = MIN(unread_count, ?) WHERE conversation_id = ?`,
			nextUnread,
			conversationID,
		); err != nil {
			return false, err
		}
		changed = true
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed, nil
}

// GetIncomingMessagesByPlatformAtTimestamp returns non-outgoing messages for a
// source platform at the given millisecond timestamp.
func (s *Store) GetIncomingMessagesByPlatformAtTimestamp(platform string, timestampMS int64) ([]*Message, error) {
	platform = strings.TrimSpace(platform)
	if platform == "" || timestampMS <= 0 {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE source_platform = ? AND is_from_me = 0 AND timestamp_ms = ?
		ORDER BY rowid ASC
	`, platform, timestampMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ResolveConversationID returns the stored legacy conversation_id matching any
// of candidates directly or by known WhatsApp/Signal identifier aliases.
func (s *Store) ResolveConversationID(candidates ...string) (string, error) {
	seen := make(map[string]struct{}, len(candidates)*2)
	var ordered []string
	addCandidate := func(id string) {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return
		}
		if _, ok := seen[trimmed]; !ok {
			seen[trimmed] = struct{}{}
			ordered = append(ordered, trimmed)
		}
	}
	for _, raw := range candidates {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		addCandidate(trimmed)
		switch {
		case strings.HasPrefix(trimmed, "whatsapp:+"):
			digits := strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return r
				}
				return -1
			}, strings.TrimPrefix(trimmed, "whatsapp:+"))
			if digits != "" {
				addCandidate("whatsapp:" + digits + "@s.whatsapp.net")
			}
		case strings.HasPrefix(trimmed, "whatsapp:") && strings.HasSuffix(trimmed, "@s.whatsapp.net"):
			user := strings.TrimSuffix(strings.TrimPrefix(trimmed, "whatsapp:"), "@s.whatsapp.net")
			if user != "" {
				if idx := strings.IndexAny(user, ".:"); idx > 0 {
					user = user[:idx]
				}
				addCandidate("whatsapp:+" + user)
			}
		case strings.HasPrefix(trimmed, "signal:"):
			addCandidate("signal:" + strings.TrimSpace(strings.TrimPrefix(trimmed, "signal:")))
		case strings.HasPrefix(trimmed, "signal-group:"):
			addCandidate("signal-group:" + strings.TrimSpace(strings.TrimPrefix(trimmed, "signal-group:")))
		}
	}
	for _, candidate := range ordered {
		var resolved string
		err := s.db.QueryRow(`SELECT conversation_id FROM conversations WHERE conversation_id = ?`, candidate).Scan(&resolved)
		if err == nil {
			return resolved, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return "", nil
}

// SuppressPendingReadReceipts advances legacy read-receipt cursors across any
// conversations with an active pending retry floor and clears all pending
// retry floors so pausing outbound read receipts will not replay already-read
// messages when receipts are later re-enabled.
func (s *Store) SuppressPendingReadReceipts() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT conversation_id, pending_max_rowid FROM read_receipt_cursors WHERE pending_since_ts > 0 OR pending_max_rowid > 0`)
	if err != nil {
		return err
	}
	type pendingConv struct {
		id       string
		maxRowID int64
	}
	var pending []pendingConv
	for rows.Next() {
		var item pendingConv
		if scanErr := rows.Scan(&item.id, &item.maxRowID); scanErr != nil {
			rows.Close()
			return scanErr
		}
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	nowMS := time.Now().UnixMilli()
	for _, item := range pending {
		if err := advanceCursorToMaxRowIDTx(tx, item.id, item.maxRowID, nowMS); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE read_receipt_cursors SET pending_since_ts = 0, pending_since_rowid = 0, pending_max_rowid = 0, updated_at = MAX(updated_at, ?) WHERE pending_since_ts > 0 OR pending_max_rowid > 0`, nowMS); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkConversationReadAndSyncCursor clears unread_count on conversationID and
// advances its legacy outbound read-receipt cursor to the latest known message
// so mode rollbacks or setting toggles do not replay receipts already handled.
func (s *Store) MarkConversationReadAndSyncCursor(conversationID string) error {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`UPDATE conversations SET unread_count = 0 WHERE conversation_id = ?`, conversationID); err != nil {
		return err
	}
	if err := advanceCursorToLatestTx(tx, conversationID, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func advanceCursorToLatestTx(tx *sql.Tx, conversationID string, nowMS int64) error {
	maxRowID := lookupConversationMaxRowID(tx, conversationID)
	return advanceCursorToMaxRowIDTx(tx, conversationID, maxRowID, nowMS)
}

func advanceCursorToMaxRowIDTx(tx *sql.Tx, conversationID string, maxRowID, nowMS int64) error {
	if maxRowID <= 0 {
		maxRowID = lookupConversationMaxRowID(tx, conversationID)
	}
	query := `
		SELECT ` + messageSeqExpr + `, ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ?
	`
	args := []any{conversationID}
	if maxRowID > 0 {
		query += ` AND ` + messageSeqExpr + ` <= ?`
		args = append(args, maxRowID)
	}
	query += ` ORDER BY timestamp_ms DESC, ` + messageSeqExpr + ` DESC LIMIT 50`
	rows, err := tx.Query(query, args...)
	if err != nil {
		return err
	}
	recent, err := scanMessagesWithRowID(rows)
	rows.Close()
	if err != nil {
		return err
	}
	var latestTS, latestRowAtTS int64
	var latestID string
	var ackedAtTS []string
	for _, entry := range recent {
		if entry.msg == nil || entry.msg.TimestampMS <= 0 || strings.HasPrefix(entry.msg.MessageID, "tmp_") {
			continue
		}
		if latestTS == 0 {
			latestTS = entry.msg.TimestampMS
			latestID = entry.msg.MessageID
			latestRowAtTS = entry.rowID
		}
		if entry.msg.TimestampMS == latestTS {
			if entry.rowID > latestRowAtTS {
				latestRowAtTS = entry.rowID
			}
			ackedAtTS = append(ackedAtTS, entry.msg.MessageID)
		} else if entry.msg.TimestampMS < latestTS {
			break
		}
	}
	if latestTS == 0 {
		var convoLastTS int64
		if err := tx.QueryRow(`SELECT last_message_ts FROM conversations WHERE conversation_id = ?`, conversationID).Scan(&convoLastTS); err == nil && convoLastTS > 0 {
			latestTS = convoLastTS
		}
		latestRowAtTS = maxRowID
	}
	if latestTS <= 0 && maxRowID <= 0 {
		return nil
	}
	return upsertReadReceiptCursorTx(tx, ReadReceiptCursor{
		ConversationID:      conversationID,
		LastMessageTS:       latestTS,
		LastMessageID:       latestID,
		LastMessageRowID:    latestRowAtTS,
		BackdatedFloorRowID: maxRowID,
		AckedIDsAtTS:        ackedAtTS,
		SuppressedRowID:     maxRowID,
		UpdatedAt:           nowMS,
	})
}

func suppressSourceRowsForMergeTx(tx *sql.Tx, sourceID string) error {
	src, err := getReadReceiptCursorTx(tx, sourceID)
	if err != nil || src == nil || src.SuppressedRowID <= 0 {
		return err
	}
	_, err = tx.Exec(
		`UPDATE messages SET from_history_sync = 1 WHERE conversation_id = ? AND `+messageSeqExpr+` <= ?`,
		sourceID,
		src.SuppressedRowID,
	)
	return err
}

func mergeReadReceiptCursorsTx(tx *sql.Tx, sourceID, targetID string, allowSrcSuppressed bool) error {
	src, err := getReadReceiptCursorTx(tx, sourceID)
	if err != nil || src == nil {
		return err
	}
	dst, err := getReadReceiptCursorTx(tx, targetID)
	if err != nil {
		return err
	}

	merged := *src
	merged.ConversationID = targetID
	if !allowSrcSuppressed {
		merged.SuppressedRowID = 0
		merged.BackdatedFloorRowID = 0
	}
	if dst != nil {
		switch {
		case dst.LastMessageTS > src.LastMessageTS:
			merged.LastMessageTS = dst.LastMessageTS
			merged.LastMessageID = dst.LastMessageID
			merged.LastMessageRowID = dst.LastMessageRowID
			merged.AckedIDsAtTS = append([]string(nil), dst.AckedIDsAtTS...)
		case dst.LastMessageTS == src.LastMessageTS:
			if dst.LastMessageID != "" && (merged.LastMessageID == "" || dst.LastMessageRowID > merged.LastMessageRowID) {
				merged.LastMessageID = dst.LastMessageID
			}
			merged.LastMessageRowID = max(src.LastMessageRowID, dst.LastMessageRowID)
			merged.AckedIDsAtTS = normalizeCursorIDs(append(append([]string(nil), src.AckedIDsAtTS...), dst.AckedIDsAtTS...), merged.LastMessageID)
		}
		if dst.PendingSinceTS > 0 && (merged.PendingSinceTS == 0 || dst.PendingSinceTS < merged.PendingSinceTS) {
			merged.PendingSinceTS = dst.PendingSinceTS
			merged.PendingSinceRowID = dst.PendingSinceRowID
		} else if dst.PendingSinceTS > 0 && dst.PendingSinceTS == merged.PendingSinceTS && dst.PendingSinceRowID > 0 &&
			(merged.PendingSinceRowID == 0 || dst.PendingSinceRowID < merged.PendingSinceRowID) {
			merged.PendingSinceRowID = dst.PendingSinceRowID
		}
		merged.PendingMaxRowID = max(src.PendingMaxRowID, dst.PendingMaxRowID)
		if allowSrcSuppressed {
			merged.SuppressedRowID = max(src.SuppressedRowID, dst.SuppressedRowID)
			merged.BackdatedFloorRowID = max(src.BackdatedFloorRowID, dst.BackdatedFloorRowID)
		} else {
			merged.SuppressedRowID = dst.SuppressedRowID
			merged.BackdatedFloorRowID = dst.BackdatedFloorRowID
		}
		merged.UpdatedAt = max(src.UpdatedAt, dst.UpdatedAt)
	}

	if _, err := tx.Exec(`
		INSERT INTO read_receipt_cursors (
			conversation_id, last_message_ts, last_message_id, last_message_rowid, backdated_floor_rowid, acked_ids_at_ts,
			pending_since_ts, pending_since_rowid, pending_max_rowid, suppressed_rowid, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET
			last_message_ts = excluded.last_message_ts,
			last_message_id = excluded.last_message_id,
			last_message_rowid = excluded.last_message_rowid,
			backdated_floor_rowid = excluded.backdated_floor_rowid,
			acked_ids_at_ts = excluded.acked_ids_at_ts,
			pending_since_ts = excluded.pending_since_ts,
			pending_since_rowid = excluded.pending_since_rowid,
			pending_max_rowid = excluded.pending_max_rowid,
			suppressed_rowid = excluded.suppressed_rowid,
			updated_at = excluded.updated_at
	`,
		merged.ConversationID, merged.LastMessageTS, merged.LastMessageID, merged.LastMessageRowID, merged.BackdatedFloorRowID,
		encodeCursorIDs(normalizeCursorIDs(merged.AckedIDsAtTS, merged.LastMessageID)),
		merged.PendingSinceTS, merged.PendingSinceRowID, merged.PendingMaxRowID, merged.SuppressedRowID,
		merged.UpdatedAt,
	); err != nil {
		return err
	}
	_, err = tx.Exec(`DELETE FROM read_receipt_cursors WHERE conversation_id = ?`, sourceID)
	return err
}

func (s *Store) seedLegacyWhatsAppReadReceiptSuppression() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var seeded string
	err = tx.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingLegacyWhatsAppReadReceiptSuppressionSeeded).Scan(&seeded)
	if err == nil && seeded == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	rows, err := tx.Query(`
		SELECT c.conversation_id, c.unread_count
		FROM conversations c
		WHERE (
			c.conversation_id LIKE 'whatsapp:%'
			OR c.source_platform = 'whatsapp'
			OR EXISTS (
				SELECT 1 FROM messages m
				WHERE m.conversation_id = c.conversation_id AND m.source_platform = 'whatsapp'
			)
		)
		AND NOT EXISTS (
			SELECT 1 FROM read_receipt_cursors r WHERE r.conversation_id = c.conversation_id
		)
	`)
	if err != nil {
		return err
	}
	type convRow struct {
		id     string
		unread int
	}
	var convs []convRow
	for rows.Next() {
		var c convRow
		if scanErr := rows.Scan(&c.id, &c.unread); scanErr != nil {
			rows.Close()
			return scanErr
		}
		convs = append(convs, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	nowMS := time.Now().UnixMilli()
	for _, conv := range convs {
		msgRows, err := tx.Query(`
			SELECT `+messageSeqExpr+`, `+messageColumns+`
			FROM messages
			WHERE conversation_id = ?
			ORDER BY timestamp_ms DESC, `+messageSeqExpr+` DESC
		`, conv.id)
		if err != nil {
			return err
		}
		entries, err := scanMessagesWithRowID(msgRows)
		msgRows.Close()
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			continue
		}
		if conv.unread <= 0 {
			var maxRowID int64
			for _, e := range entries {
				if e.rowID > maxRowID {
					maxRowID = e.rowID
				}
			}
			if err := advanceCursorToMaxRowIDTx(tx, conv.id, maxRowID, nowMS); err != nil {
				return err
			}
			continue
		}

		// Preserve only the newest unread_count contiguous incoming canonical messages.
		keptIDs := make(map[string]struct{}, conv.unread)
		minKeptRowID := int64(0)
		for _, e := range entries {
			if e.msg == nil || e.msg.TimestampMS <= 0 || e.msg.FromHistorySync || strings.HasPrefix(e.msg.MessageID, "tmp_") {
				continue
			}
			if e.msg.IsFromMe {
				break
			}
			keptIDs[e.msg.MessageID] = struct{}{}
			if minKeptRowID == 0 || e.rowID < minKeptRowID {
				minKeptRowID = e.rowID
			}
			if len(keptIDs) >= conv.unread {
				break
			}
		}

		var anchorTS, anchorRowID, maxSafeSuppressRowID int64
		var anchorID string
		var ackedIDs []string
		for _, e := range entries {
			if e.msg == nil {
				continue
			}
			if _, kept := keptIDs[e.msg.MessageID]; kept {
				continue
			}
			// Mark pre-upgrade excluded incoming WhatsApp rows whose rowid could
			// sit above a preserved unread row (out-of-order insertion) so skew
			// scans never surface pre-upgrade rows.
			if !e.msg.IsFromMe && minKeptRowID > 0 && e.rowID > minKeptRowID {
				if _, err := tx.Exec(`UPDATE messages SET from_history_sync = 1 WHERE message_id = ?`, e.msg.MessageID); err != nil {
					return err
				}
			} else if minKeptRowID == 0 || e.rowID < minKeptRowID {
				if e.rowID > maxSafeSuppressRowID {
					maxSafeSuppressRowID = e.rowID
				}
			}
			if e.msg.TimestampMS <= 0 || strings.HasPrefix(e.msg.MessageID, "tmp_") {
				continue
			}
			if anchorTS == 0 {
				anchorTS = e.msg.TimestampMS
				anchorID = e.msg.MessageID
				anchorRowID = e.rowID
			}
			if e.msg.TimestampMS == anchorTS {
				ackedIDs = append(ackedIDs, e.msg.MessageID)
			}
		}
		if anchorTS > 0 || maxSafeSuppressRowID > 0 {
			if err := upsertReadReceiptCursorTx(tx, ReadReceiptCursor{
				ConversationID:      conv.id,
				LastMessageTS:       anchorTS,
				LastMessageID:       anchorID,
				LastMessageRowID:    anchorRowID,
				BackdatedFloorRowID: maxSafeSuppressRowID,
				AckedIDsAtTS:        ackedIDs,
				SuppressedRowID:     maxSafeSuppressRowID,
				UpdatedAt:           nowMS,
			}); err != nil {
				return err
			}
		}
	}
	if err := markLegacyWhatsAppReadReceiptSuppressionSeeded(tx); err != nil {
		return err
	}
	return tx.Commit()
}
