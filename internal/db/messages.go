package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// messageColumns is the canonical column list for SELECT queries on messages.
const messageColumns = `message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id, transcript, transcribed_at, transcript_model`

var ErrMessageNotFound = errors.New("message not found")

const (
	MaxTranscriptBytes      = 64 << 10
	MaxTranscriptModelBytes = 128
)

func (s *Store) UpsertMessage(m *Message) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return err
	}
	return tx.Commit()
}

// upsertMessageAndIndexTx stores m and brings the search index in line with
// the body that ends up stored.
func (s *Store) upsertMessageAndIndexTx(tx *sql.Tx, m *Message) error {
	before, existed, err := storedMessageBodyTx(tx, m.MessageID)
	if err != nil {
		return err
	}
	if err := upsertMessageTx(tx, m); err != nil {
		return err
	}
	after, err := messageSearchBodyTx(tx, m.MessageID)
	if err != nil {
		return err
	}
	return s.updateMessageSearchIndex(tx, m.MessageID, existed, before, after)
}

func upsertMessageTx(tx *sql.Tx, m *Message) error {
	if strings.TrimSpace(m.SourcePlatform) == "" {
		m.SourcePlatform = "sms"
	}
	// On conflict we must NOT blindly overwrite content columns with the
	// incoming row: the live bridges re-deliver the same message_id for
	// status-only updates (delivery/read receipts), where media_id /
	// decryption_key / reactions / body come back empty. Overwriting then
	// permanently wipes media references and reactions on an already-complete
	// row. So for content fields, keep the existing value when the incoming
	// one is empty (an edit carries a non-empty body and still updates).
	// Volatile fields (status, is_from_me, mentions_me, timestamp) are
	// last-writer-wins because that's exactly what a status update changes.
	_, err := tx.Exec(`
		INSERT INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			conversation_id=excluded.conversation_id,
			sender_name=CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE messages.sender_name END,
			sender_number=CASE WHEN excluded.sender_number != '' THEN excluded.sender_number ELSE messages.sender_number END,
			body=CASE WHEN excluded.body != '' THEN excluded.body ELSE messages.body END,
			timestamp_ms=CASE WHEN excluded.timestamp_ms > 0 THEN excluded.timestamp_ms ELSE messages.timestamp_ms END,
			status=CASE
				WHEN excluded.source_platform = 'signal' AND excluded.is_from_me = 1
				 AND (`+signalStatusRankSQL("messages.status")+`) > (`+signalStatusRankSQL("excluded.status")+`)
				THEN messages.status
				ELSE excluded.status
			END,
			is_from_me=excluded.is_from_me,
			mentions_me=excluded.mentions_me,
			media_id=CASE WHEN excluded.media_id != '' THEN excluded.media_id ELSE messages.media_id END,
			mime_type=CASE WHEN excluded.mime_type != '' THEN excluded.mime_type ELSE messages.mime_type END,
			decryption_key=CASE WHEN excluded.decryption_key != '' THEN excluded.decryption_key ELSE messages.decryption_key END,
			reactions=CASE WHEN excluded.reactions != '' THEN excluded.reactions ELSE messages.reactions END,
			reply_to_id=CASE WHEN excluded.reply_to_id != '' THEN excluded.reply_to_id ELSE messages.reply_to_id END,
			source_platform=excluded.source_platform,
			source_id=CASE WHEN excluded.source_id != '' THEN excluded.source_id ELSE messages.source_id END
	`, m.MessageID, m.ConversationID, m.SenderName, m.SenderNumber, m.Body, m.TimestampMS, m.Status, m.IsFromMe, m.MentionsMe, m.MediaID, m.MimeType, m.DecryptionKey, m.Reactions, m.ReplyToID, m.SourcePlatform, m.SourceID)
	if err != nil {
		return err
	}
	if protocol := DisplayProtocolFromStatus(m.Status); protocol != "" && strings.TrimSpace(m.ConversationID) != "" {
		if _, err := tx.Exec(`UPDATE conversations SET display_protocol = ? WHERE conversation_id = ?`, protocol, m.ConversationID); err != nil {
			return err
		}
	}
	return nil
}

func DisplayProtocolFromStatus(status string) string {
	upper := strings.ToUpper(strings.TrimSpace(status))
	if upper == "" {
		return ""
	}
	if strings.Contains(upper, "RCS") {
		return "RCS"
	}
	if strings.Contains(upper, "TEXT") || strings.Contains(upper, "SMS") {
		return "Text"
	}
	return ""
}

// UpdateMessageReactions explicitly sets the reactions JSON for a message,
// including clearing it (empty string) when the last reaction is removed.
// Reaction changes go through this dedicated path rather than UpsertMessage
// because UpsertMessage deliberately preserves existing reactions when handed
// an empty value (to survive status-only re-deliveries) — which would
// otherwise make reaction removal impossible. Reactions are not part of the
// FTS body, so no search-index sync is needed.
func (s *Store) UpdateMessageReactions(messageID, reactions string) error {
	_, err := s.db.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, reactions, messageID)
	return err
}

// UpgradeSignalMessageStatus atomically advances an outgoing Signal message's
// status when nextStatus has a strictly higher monotonic rank than the stored
// status. Returns true if the row was updated.
func (s *Store) UpgradeSignalMessageStatus(messageID, nextStatus string) (bool, error) {
	nextStatus = strings.ToLower(strings.TrimSpace(nextStatus))
	rank := SignalStatusRank(nextStatus)
	if strings.TrimSpace(messageID) == "" || rank <= 0 {
		return false, nil
	}
	res, err := s.db.Exec(`
		UPDATE messages
		SET status = ?
		WHERE message_id = ?
		  AND source_platform = 'signal'
		  AND is_from_me = 1
		  AND (`+signalStatusLowerThanRankPredicate("status", rank)+`)
	`, nextStatus, messageID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// MarkOutgoingSignalReadBefore upgrades prior 1:1 outgoing Signal messages in
// conversationID with timestamp_ms <= beforeTimestampMS from pre-read states
// to "read" monotonically.
func (s *Store) MarkOutgoingSignalReadBefore(conversationID string, beforeTimestampMS int64) (int64, error) {
	conversationID = strings.TrimSpace(conversationID)
	if !strings.HasPrefix(conversationID, "signal:") || beforeTimestampMS <= 0 {
		return 0, nil
	}
	res, err := s.db.Exec(`
		UPDATE messages
		SET status = 'read'
		WHERE conversation_id = ?
		  AND source_platform = 'signal'
		  AND is_from_me = 1
		  AND timestamp_ms > 0
		  AND timestamp_ms <= ?
		  AND (`+signalStatusLowerThanRankPredicate("status", 3)+`)
	`, conversationID, beforeTimestampMS)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) RecordOutgoingMessage(m *Message, deleteDraftID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE conversations SET last_message_ts = ? WHERE conversation_id = ?`, m.TimestampMS, m.ConversationID); err != nil {
		return err
	}
	if deleteDraftID != "" {
		if _, err := tx.Exec(`DELETE FROM drafts WHERE draft_id = ?`, deleteDraftID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func messageSearchBodyTx(tx *sql.Tx, messageID string) (string, error) {
	var body string
	if err := tx.QueryRow(`SELECT body FROM messages WHERE message_id = ?`, messageID).Scan(&body); err != nil {
		return "", err
	}
	return body, nil
}

// storedMessageBodyTx returns the body stored for messageID and whether a row
// exists for it.
func storedMessageBodyTx(tx *sql.Tx, messageID string) (string, bool, error) {
	body, err := messageSearchBodyTx(tx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return body, true, nil
}

func (s *Store) GetMessagesByConversation(conversationID string, limit int) ([]*Message, error) {
	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ?
		ORDER BY timestamp_ms DESC, message_id DESC
		LIMIT ?
	`, conversationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) GetMessagesByConversationBefore(conversationID string, beforeMS int64, beforeID string, limit int) ([]*Message, error) {
	query := `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms < ?
		ORDER BY timestamp_ms DESC, message_id DESC
		LIMIT ?
	`
	args := []any{conversationID, beforeMS, limit}
	if beforeID != "" {
		query = `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ? AND (timestamp_ms < ? OR (timestamp_ms = ? AND message_id < ?))
		ORDER BY timestamp_ms DESC, message_id DESC
		LIMIT ?
	`
		args = []any{conversationID, beforeMS, beforeMS, beforeID, limit}
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) GetMessagesByConversationAfter(conversationID string, afterMS int64, afterID string, limit int) ([]*Message, error) {
	query := `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms > ?
		ORDER BY timestamp_ms ASC, message_id ASC
		LIMIT ?
	`
	args := []any{conversationID, afterMS, limit}
	if afterID != "" {
		query = `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE conversation_id = ? AND (timestamp_ms > ? OR (timestamp_ms = ? AND message_id > ?))
		ORDER BY timestamp_ms ASC, message_id ASC
		LIMIT ?
	`
		args = []any{conversationID, afterMS, afterMS, afterID, limit}
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) GetMessages(phoneNumber string, afterMS, beforeMS int64, limit int) ([]*Message, error) {
	var conditions []string
	var args []any

	if phoneNumber != "" {
		conditions = append(conditions, "sender_number = ?")
		args = append(args, phoneNumber)
	}
	if afterMS > 0 {
		conditions = append(conditions, "timestamp_ms >= ?")
		args = append(args, afterMS)
	}
	if beforeMS > 0 {
		conditions = append(conditions, "timestamp_ms <= ?")
		args = append(args, beforeMS)
	}

	query := `SELECT ` + messageColumns + ` FROM messages`
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY timestamp_ms DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query messages: %w", err)
	}
	defer rows.Close()
	return scanMessages(rows)
}

// SearchFilter narrows a text search beyond the query string. Zero values mean
// "no constraint": empty Phone, zero SinceMS/UntilMS, and Limit<=0 → default.
type SearchFilter struct {
	Phone          string // restrict to this sender number
	ConversationID string // restrict to one conversation
	SinceMS        int64  // only messages at/after this ms (0 = no lower bound)
	UntilMS        int64  // only messages at/before this ms (0 = no upper bound)
	Limit          int    // max rows (<=0 → 20)
}

// ParseDayBound parses a since/until value into a millisecond timestamp for
// SearchFilter. It accepts a bare date (YYYY-MM-DD), a date-time, or RFC3339,
// all in local time. An empty string returns 0 (no bound). When endOfDay is
// true, a bare date resolves to 23:59:59.999 so that "until 2026-05-28"
// includes all of that day rather than stopping at midnight.
func ParseDayBound(s string, endOfDay bool) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		if endOfDay {
			t = t.Add(24*time.Hour - time.Millisecond)
		}
		return t.UnixMilli(), nil
	}
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("invalid date %q (use YYYY-MM-DD)", s)
}

func (s *Store) SearchMessages(query, phoneNumber string, limit int) ([]*Message, error) {
	return s.SearchMessagesFiltered(query, SearchFilter{Phone: phoneNumber, Limit: limit})
}

// SearchMessagesFiltered runs a text search constrained by f. It tries FTS first
// (when enabled) and falls back to a LIKE scan if FTS is unavailable or finds
// nothing. The same filter conditions are applied on both paths so results are
// consistent regardless of which backend answers.
func (s *Store) SearchMessagesFiltered(query string, f SearchFilter) ([]*Message, error) {
	if f.Limit <= 0 {
		f.Limit = 20
	}
	if f.SinceMS > 0 && f.UntilMS > 0 && f.UntilMS < f.SinceMS {
		f.SinceMS, f.UntilMS = f.UntilMS, f.SinceMS
	}
	if s.ftsEnabled {
		msgs, err := s.searchMessagesFTS(query, f)
		if err == nil && len(msgs) > 0 {
			return msgs, nil
		}
	}
	return s.searchMessagesLike(query, f)
}

func (s *Store) searchMessagesFTS(query string, f SearchFilter) ([]*Message, error) {
	conditions := []string{"f.body MATCH ?"}
	args := []any{`"` + strings.ReplaceAll(query, `"`, `""`) + `"`}

	if f.Phone != "" {
		conditions = append(conditions, "m.sender_number = ?")
		args = append(args, f.Phone)
	}
	if f.ConversationID != "" {
		conditions = append(conditions, "m.conversation_id = ?")
		args = append(args, f.ConversationID)
	}
	if f.SinceMS > 0 {
		conditions = append(conditions, "m.timestamp_ms >= ?")
		args = append(args, f.SinceMS)
	}
	if f.UntilMS > 0 {
		conditions = append(conditions, "m.timestamp_ms <= ?")
		args = append(args, f.UntilMS)
	}
	args = append(args, f.Limit)

	q := `SELECT m.` + messageColumns + `
		FROM messages_fts f
		JOIN messages m ON m.message_id = f.message_id
		WHERE ` + strings.Join(conditions, " AND ") + `
		ORDER BY m.timestamp_ms DESC, m.message_id DESC
		LIMIT ?`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) searchMessagesLike(query string, f SearchFilter) ([]*Message, error) {
	conditions := []string{"body LIKE ?"}
	args := []any{"%" + query + "%"}

	if f.Phone != "" {
		conditions = append(conditions, "sender_number = ?")
		args = append(args, f.Phone)
	}
	if f.ConversationID != "" {
		conditions = append(conditions, "conversation_id = ?")
		args = append(args, f.ConversationID)
	}
	if f.SinceMS > 0 {
		conditions = append(conditions, "timestamp_ms >= ?")
		args = append(args, f.SinceMS)
	}
	if f.UntilMS > 0 {
		conditions = append(conditions, "timestamp_ms <= ?")
		args = append(args, f.UntilMS)
	}

	q := `SELECT ` + messageColumns + ` FROM messages WHERE ` +
		strings.Join(conditions, " AND ") +
		` ORDER BY timestamp_ms DESC, message_id DESC LIMIT ?`
	args = append(args, f.Limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) GetMessageByID(messageID string) (*Message, error) {
	row := s.db.QueryRow(`
		SELECT `+messageColumns+`
		FROM messages WHERE message_id = ?
	`, messageID)
	m := &Message{}
	err := row.Scan(&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber, &m.Body, &m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe, &m.MediaID, &m.MimeType, &m.DecryptionKey, &m.Reactions, &m.ReplyToID, &m.SourcePlatform, &m.SourceID, &m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return m, nil
}

func (s *Store) GetMessagesByConversationAtTimestamp(conversationID string, timestampMS int64, limit int) ([]*Message, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms = ?
		ORDER BY message_id ASC
		LIMIT ?
	`, conversationID, timestampMS, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// GetOutgoingMessagesByPlatformAtTimestamp returns outgoing messages for a
// platform matching timestampMS either by stored timestamp_ms or by canonical
// remote ID ("<ts>" / "<platform>:<ts>"). Each branch targets an indexed path.
func (s *Store) GetOutgoingMessagesByPlatformAtTimestamp(sourcePlatform string, timestampMS int64) ([]*Message, error) {
	sourcePlatform = strings.TrimSpace(sourcePlatform)
	if sourcePlatform == "" || timestampMS <= 0 {
		return nil, nil
	}
	tsStr := strconv.FormatInt(timestampMS, 10)
	canonicalID := sourcePlatform + ":" + tsStr
	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM (
			SELECT `+messageColumns+`
			FROM messages
			WHERE source_platform = ? AND is_from_me = 1 AND timestamp_ms = ?
			UNION
			SELECT `+messageColumns+`
			FROM messages
			WHERE source_platform = ? AND is_from_me = 1 AND source_id = ? AND source_id != ''
			UNION
			SELECT `+messageColumns+`
			FROM messages
			WHERE source_platform = ? AND is_from_me = 1 AND message_id = ?
		)
		ORDER BY message_id ASC
	`, sourcePlatform, timestampMS, sourcePlatform, tsStr, sourcePlatform, canonicalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// GetDistinctIncomingSenders returns distinct non-empty sender addresses from
// incoming messages in conversationID.
func (s *Store) GetDistinctIncomingSenders(conversationID string, limit int) ([]string, error) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.Query(`
		SELECT DISTINCT sender_number
		FROM messages
		WHERE conversation_id = ? AND is_from_me = 0 AND sender_number != ''
		ORDER BY sender_number ASC
		LIMIT ?
	`, conversationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var senders []string
	for rows.Next() {
		var sender string
		if err := rows.Scan(&sender); err != nil {
			return nil, err
		}
		senders = append(senders, sender)
	}
	return senders, rows.Err()
}

func (s *Store) GetMessagesByConversationBetween(conversationID string, startMS, endMS int64, limit int) ([]*Message, error) {
	if limit <= 0 {
		limit = 25
	}
	if endMS < startMS {
		startMS, endMS = endMS, startMS
	}
	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ?
			AND timestamp_ms >= ?
			AND timestamp_ms <= ?
		ORDER BY timestamp_ms ASC, message_id ASC
		LIMIT ?
	`, conversationID, startMS, endMS, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) GetMessagesAroundMessage(conversationID, messageID string, before, after int) ([]*Message, error) {
	if before < 0 {
		before = 0
	}
	if after < 0 {
		after = 0
	}
	if before == 0 {
		before = 40
	}
	if after == 0 {
		after = 40
	}
	anchor, err := s.GetMessageByID(messageID)
	if err != nil {
		return nil, err
	}
	if anchor == nil {
		return nil, ErrMessageNotFound
	}
	if anchor.ConversationID != conversationID {
		return nil, ErrMessageNotFound
	}
	beforeRows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ?
			AND (timestamp_ms < ? OR (timestamp_ms = ? AND message_id < ?))
		ORDER BY timestamp_ms DESC, message_id DESC
		LIMIT ?
	`, conversationID, anchor.TimestampMS, anchor.TimestampMS, anchor.MessageID, before)
	if err != nil {
		return nil, err
	}
	beforeMsgs, err := scanMessages(beforeRows)
	beforeRows.Close()
	if err != nil {
		return nil, err
	}
	afterRows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ?
			AND (timestamp_ms > ? OR (timestamp_ms = ? AND message_id > ?))
		ORDER BY timestamp_ms ASC, message_id ASC
		LIMIT ?
	`, conversationID, anchor.TimestampMS, anchor.TimestampMS, anchor.MessageID, after)
	if err != nil {
		return nil, err
	}
	afterMsgs, err := scanMessages(afterRows)
	afterRows.Close()
	if err != nil {
		return nil, err
	}
	result := make([]*Message, 0, len(beforeMsgs)+1+len(afterMsgs))
	for i := len(beforeMsgs) - 1; i >= 0; i-- {
		result = append(result, beforeMsgs[i])
	}
	result = append(result, anchor)
	result = append(result, afterMsgs...)
	return result, nil
}

func (s *Store) ListLegacyWhatsAppMediaPlaceholders(limit int) ([]*Message, error) {
	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE source_platform = 'whatsapp'
			AND body IN ('[Photo]', '[Video]', '[Audio]', '[Voice note]', '[Sticker]')
			AND IFNULL(media_id, '') = ''
		ORDER BY timestamp_ms DESC, message_id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) FindUnresolvedWhatsAppPlaceholderAlias(conversationID string, timestampMS int64, body, sourceID string) (*Message, error) {
	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE source_platform = 'whatsapp'
			AND conversation_id = ?
			AND timestamp_ms = ?
			AND body = ?
			AND IFNULL(media_id, '') = ''
			AND IFNULL(source_id, '') <> ?
		ORDER BY message_id ASC
		LIMIT 2
	`, conversationID, timestampMS, strings.TrimSpace(body), strings.TrimSpace(sourceID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	if len(messages) != 1 {
		return nil, nil
	}
	return messages[0], nil
}

// GetMessagesByConversations returns messages from multiple conversations,
// ordered by timestamp ascending. Useful for cross-platform person queries.
func (s *Store) GetMessagesByConversations(conversationIDs []string, limit int) ([]*Message, error) {
	if len(conversationIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(conversationIDs))
	args := make([]any, len(conversationIDs))
	for i, id := range conversationIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	args = append(args, limit)

	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM (
			SELECT `+messageColumns+`
			FROM messages
			WHERE conversation_id IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY timestamp_ms DESC, message_id DESC
			LIMIT ?
		)
		ORDER BY timestamp_ms ASC, message_id ASC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// GetMessagesByConversationsRange returns messages from multiple conversations
// within a time range, ordered by timestamp ascending.
func (s *Store) GetMessagesByConversationsRange(conversationIDs []string, afterMS, beforeMS int64, limit int) ([]*Message, error) {
	if len(conversationIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(conversationIDs))
	args := make([]any, len(conversationIDs))
	for i, id := range conversationIDs {
		placeholders[i] = "?"
		args[i] = id
	}

	conditions := "conversation_id IN (" + strings.Join(placeholders, ",") + ")"
	if afterMS > 0 {
		conditions += " AND timestamp_ms >= ?"
		args = append(args, afterMS)
	}
	if beforeMS > 0 {
		conditions += " AND timestamp_ms <= ?"
		args = append(args, beforeMS)
	}
	args = append(args, limit)

	rows, err := s.db.Query(`
		SELECT `+messageColumns+`
		FROM (
			SELECT `+messageColumns+`
			FROM messages
			WHERE `+conditions+`
			ORDER BY timestamp_ms DESC, message_id DESC
			LIMIT ?
		)
		ORDER BY timestamp_ms ASC, message_id ASC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// DeleteTmpMessages removes locally-created tmp_ messages for a conversation.
// Called when the server echo arrives with a real message ID.
func (s *Store) DeleteTmpMessages(conversationID string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	result, err := s.deleteMessages(tx, `conversation_id = ? AND message_id LIKE 'tmp_%'`, conversationID)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) DeleteMessageByID(messageID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := s.deleteMessages(tx, `message_id = ?`, messageID); err != nil {
		return err
	}
	return tx.Commit()
}

// MessageCount returns the total number of messages, optionally filtered by source platform.
func (s *Store) MessageCount(sourcePlatform string) (int, error) {
	var count int
	var err error
	if sourcePlatform != "" {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE source_platform = ?`, sourcePlatform).Scan(&count)
	} else {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&count)
	}
	return count, err
}

// LatestTimestamp returns the most recent timestamp_ms for a given source platform.
// Returns 0 if no messages exist for that platform.
func (s *Store) LatestTimestamp(sourcePlatform string) (int64, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(
		`SELECT MAX(timestamp_ms) FROM messages WHERE source_platform = ?`,
		sourcePlatform,
	).Scan(&ts)
	if err != nil || !ts.Valid {
		return 0, err
	}
	return ts.Int64, nil
}

// LatestReceivedTimestamp returns the most recent timestamp_ms for incoming
// messages on the given source platform. Used by incremental importers so
// that a user's own recent outgoing timestamp doesn't hide gaps in incoming
// coverage (e.g. a reply sent from the phone that was received by Signal
// Desktop but missed by signal-cli's live WebSocket during a restart).
// Returns 0 if no incoming messages exist for that platform.
func (s *Store) LatestReceivedTimestamp(sourcePlatform string) (int64, error) {
	var ts sql.NullInt64
	err := s.db.QueryRow(
		`SELECT MAX(timestamp_ms) FROM messages WHERE source_platform = ? AND is_from_me = 0`,
		sourcePlatform,
	).Scan(&ts)
	if err != nil || !ts.Valid {
		return 0, err
	}
	return ts.Int64, nil
}

func (s *Store) LatestConversationPreviews(conversationIDs []string) (map[string]string, error) {
	ids := make([]string, 0, len(conversationIDs))
	seen := map[string]struct{}{}
	for _, id := range conversationIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	previews := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return previews, nil
	}

	stmt, err := s.db.Prepare(`
		SELECT body, media_id, mime_type, is_from_me
		FROM messages
		WHERE conversation_id = ?
		ORDER BY timestamp_ms DESC, message_id DESC
		LIMIT 1
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	for _, conversationID := range ids {
		var body, mediaID, mimeType string
		var isFromMe bool
		err := stmt.QueryRow(conversationID).Scan(&body, &mediaID, &mimeType, &isFromMe)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		previews[conversationID] = formatLastMessagePreview(body, mediaID, mimeType, isFromMe)
	}
	return previews, nil
}

func formatLastMessagePreview(body, mediaID, mimeType string, isFromMe bool) string {
	const previewRuneLimit = 120

	preview := strings.Join(strings.Fields(body), " ")
	if preview == "" && strings.TrimSpace(mediaID) != "" {
		switch {
		case strings.HasPrefix(strings.ToLower(mimeType), "image/"):
			preview = "Photo"
		case strings.HasPrefix(strings.ToLower(mimeType), "video/"):
			preview = "Video"
		case strings.HasPrefix(strings.ToLower(mimeType), "audio/"):
			preview = "Audio"
		default:
			preview = "Attachment"
		}
	}
	if preview == "" {
		return ""
	}
	if isFromMe {
		preview = "You: " + preview
	}
	return truncateRunes(preview, previewRuneLimit)
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit-1]) + "…"
}

// PlatformStat summarizes stored message coverage for one source platform.
type PlatformStat struct {
	Platform     string
	Count        int
	LatestMS     int64 // most recent message (sent or received), 0 if none
	LatestRecvMS int64 // most recent received message, 0 if none
}

// PlatformLatest is a PlatformStat without the message count, for callers that
// only judge freshness and should not pay for counting every message.
type PlatformLatest struct {
	Platform     string
	LatestMS     int64 // most recent message (sent or received), 0 if none
	LatestRecvMS int64 // most recent received message, 0 if none
}

// PlatformStats returns per-platform message counts and the latest sent/received
// timestamps in a single GROUP BY pass, ordered most-recent-activity first.
//
// It powers "openmessage status": a one-shot freshness check that reveals stale
// coverage (a platform that stopped syncing) without starting any live
// transports. Tracking received separately matters because your own outgoing
// timestamps can mask gaps in incoming coverage. Blank/unknown platforms are
// bucketed under "unknown" rather than dropped.
func (s *Store) PlatformStats() ([]PlatformStat, error) {
	rows, err := s.db.Query(`
		SELECT
			source_platform,
			COUNT(*),
			COALESCE(MAX(timestamp_ms), 0),
			COALESCE(MAX(CASE WHEN is_from_me = 0 THEN timestamp_ms END), 0)
		FROM messages
		GROUP BY source_platform
		ORDER BY 3 DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []PlatformStat
	for rows.Next() {
		var st PlatformStat
		var platform sql.NullString
		if err := rows.Scan(&platform, &st.Count, &st.LatestMS, &st.LatestRecvMS); err != nil {
			return nil, err
		}
		st.Platform = strings.TrimSpace(platform.String)
		if st.Platform == "" {
			st.Platform = "unknown"
		}
		stats = append(stats, st)
	}
	return stats, rows.Err()
}

// LatestIncomingMessageTimestamp returns the newest timestamp, at or before
// notAfterMS, of an incoming (not from me) message on any of the given source
// platforms, or 0. It walks the timestamp index from notAfterMS down and stops
// at the first match; for a platform with no incoming rows that walk covers the
// whole index. Freshness uses it as the activity clock when readers use the
// legacy store. Outgoing rows are skipped because the app writes them itself,
// so a send (even a failed one) must not read as the platform delivering, and
// rows stamped in the future (a skewed sender clock) must not hide a silence.
func (s *Store) LatestIncomingMessageTimestamp(ctx context.Context, platforms []string, notAfterMS int64) (int64, error) {
	if len(platforms) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(platforms)+1)
	args = append(args, notAfterMS)
	for _, platform := range platforms {
		args = append(args, platform)
	}
	var ts int64
	err := s.db.QueryRowContext(ctx, `
		SELECT timestamp_ms
		FROM messages
		WHERE timestamp_ms <= ?
			AND is_from_me = 0
			AND source_platform IN (`+strings.TrimSuffix(strings.Repeat("?,", len(platforms)), ",")+`)
		ORDER BY timestamp_ms DESC
		LIMIT 1
	`, args...).Scan(&ts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return ts, err
}

// IncomingMessageTimestampsBetween returns the timestamps (ms, ascending) of
// incoming messages from the given source platforms inside [fromMS, toMS].
// The timestamp index bounds the scan to the window.
func (s *Store) IncomingMessageTimestampsBetween(ctx context.Context, platforms []string, fromMS, toMS int64) ([]int64, error) {
	if len(platforms) == 0 || toMS < fromMS {
		return nil, nil
	}
	args := make([]any, 0, len(platforms)+2)
	args = append(args, fromMS, toMS)
	for _, platform := range platforms {
		args = append(args, platform)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT timestamp_ms
		FROM messages
		WHERE timestamp_ms BETWEEN ? AND ?
			AND is_from_me = 0
			AND source_platform IN (`+strings.TrimSuffix(strings.Repeat("?,", len(platforms)), ",")+`)
		ORDER BY timestamp_ms
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var timestamps []int64
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return nil, err
		}
		timestamps = append(timestamps, ts)
	}
	return timestamps, rows.Err()
}

func scanMessages(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]*Message, error) {
	var msgs []*Message
	for rows.Next() {
		m := &Message{}
		if err := rows.Scan(&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber, &m.Body, &m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe, &m.MediaID, &m.MimeType, &m.DecryptionKey, &m.Reactions, &m.ReplyToID, &m.SourcePlatform, &m.SourceID, &m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// SetMessageTranscript writes a transcript for an existing message. It does
// not modify the message's body, media_id, or mime_type.
func (s *Store) SetMessageTranscript(messageID, transcript string, model *string) error {
	if messageID == "" {
		return fmt.Errorf("SetMessageTranscript: empty message_id")
	}
	if err := ValidateMessageTranscript(transcript, model); err != nil {
		return err
	}
	msg, err := s.GetMessageByID(messageID)
	if err != nil {
		return fmt.Errorf("SetMessageTranscript: get message: %w", err)
	}
	if msg == nil {
		return ErrMessageNotFound
	}

	nowMS := msg.TranscribedAtMS
	modelToSave := msg.TranscriptModel
	if model != nil {
		modelToSave = *model
	}
	if transcript == "" {
		if msg.Transcript == "" && msg.TranscribedAtMS == 0 && msg.TranscriptModel == "" {
			return nil
		}
		nowMS = 0
		modelToSave = ""
	} else {
		if msg.Transcript == transcript && msg.TranscriptModel == modelToSave && msg.TranscribedAtMS != 0 {
			return nil
		}
		nowMS = time.Now().UnixMilli()
		if nowMS <= msg.TranscribedAtMS {
			nowMS = msg.TranscribedAtMS + 1
		}
	}
	res, err := s.db.Exec(`
		UPDATE messages
		   SET transcript = ?, transcribed_at = ?, transcript_model = ?
		 WHERE message_id = ?
	`, transcript, nowMS, modelToSave, messageID)
	if err != nil {
		return fmt.Errorf("SetMessageTranscript: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("SetMessageTranscript: rows affected: %w", err)
	}
	if n == 0 {
		return ErrMessageNotFound
	}
	return nil
}

func ValidateMessageTranscript(transcript string, model *string) error {
	if len(transcript) > MaxTranscriptBytes {
		return fmt.Errorf("transcript exceeds %d bytes", MaxTranscriptBytes)
	}
	if model != nil && len(*model) > MaxTranscriptModelBytes {
		return fmt.Errorf("transcript model exceeds %d bytes", MaxTranscriptModelBytes)
	}
	return nil
}

// updateMessageSearchIndex brings the search index in line with a message
// whose stored body went from before (if the row existed) to after.
//
// The index can't find a row by message ID: messages_fts declares message_id
// UNINDEXED, so `DELETE ... WHERE message_id = ?` scans every index row, about
// 15 ms a save on an 80,000-message store (BenchmarkSaveIntoLargeStore). Most
// saves re-deliver or re-import a message whose body hasn't changed (the
// periodic Signal Desktop rescan and the Google recent reconcile re-save
// thousands of stored messages an hour), so those leave the index alone. A new
// row has no index entry to remove, so it only inserts one. Only a changed body
// pays for the scan.
func (s *Store) updateMessageSearchIndex(tx *sql.Tx, messageID string, existed bool, before, after string) error {
	if !s.ftsEnabled || (existed && before == after) {
		return nil
	}
	if existed {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id = ?`, messageID); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`INSERT INTO messages_fts(message_id, body) VALUES (?, ?)`, messageID, after)
	return err
}

func (s *Store) deleteMessages(tx *sql.Tx, where string, args ...any) (sql.Result, error) {
	if s.ftsEnabled {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE message_id IN (SELECT message_id FROM messages WHERE `+where+`)`, args...); err != nil {
			return nil, err
		}
	}
	return tx.Exec(`DELETE FROM messages WHERE `+where, args...)
}
