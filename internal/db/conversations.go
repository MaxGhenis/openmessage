package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// conversationColumns is the canonical column list for SELECT queries on conversations.
const conversationColumns = `conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform, display_protocol, display_protocol_ts, is_favorite, notification_mode, tab`

type sqlExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
}

const (
	NotificationModeAll      = "all"
	NotificationModeMentions = "mentions"
	NotificationModeMuted    = "muted"
)

func explicitNotificationMode(mode string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "":
		return "", false
	case NotificationModeAll:
		return NotificationModeAll, true
	case "mention", NotificationModeMentions:
		return NotificationModeMentions, true
	case "mute", "muted", "none", "off":
		return NotificationModeMuted, true
	default:
		return NotificationModeAll, true
	}
}

func normalizeStoredNotificationMode(mode string) string {
	normalized, ok := explicitNotificationMode(mode)
	if !ok {
		return NotificationModeAll
	}
	return normalized
}

func parseNotificationMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case NotificationModeAll:
		return NotificationModeAll, nil
	case NotificationModeMentions:
		return NotificationModeMentions, nil
	case NotificationModeMuted:
		return NotificationModeMuted, nil
	default:
		return "", fmt.Errorf("invalid notification mode %q", mode)
	}
}

func (s *Store) UpsertConversation(c *Conversation) error {
	return upsertConversationExec(s.db, c, false)
}

// InsertConversationIfAbsent inserts a legacy conversation only when no row
// with the same conversation_id exists, preserving existing participants,
// unread counts, and recency untouched. Reports whether a row was inserted.
func (s *Store) InsertConversationIfAbsent(c *Conversation) (bool, error) {
	if c.SourcePlatform == "" {
		c.SourcePlatform = "sms"
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	notificationMode, _ := explicitNotificationMode(c.NotificationMode)
	res, err := s.db.Exec(`
		INSERT INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform, display_protocol, display_protocol_ts, is_favorite, notification_mode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'all'))
		ON CONFLICT(conversation_id) DO NOTHING
	`, c.ConversationID, c.Name, c.IsGroup, c.Participants, c.LastMessageTS, c.UnreadCount, c.SourcePlatform, c.DisplayProtocol, c.DisplayProtocolTS, c.IsFavorite, notificationMode)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *Store) GetConversation(id string) (*Conversation, error) {
	c := &Conversation{}
	err := s.db.QueryRow(`
		SELECT `+conversationColumns+`
		FROM conversations WHERE conversation_id = ?
		`, id).Scan(&c.ConversationID, &c.Name, &c.IsGroup, &c.Participants, &c.LastMessageTS, &c.UnreadCount, &c.SourcePlatform, &c.DisplayProtocol, &c.DisplayProtocolTS, &c.IsFavorite, &c.NotificationMode, &c.Tab)
	if err != nil {
		return nil, err
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	c.NotificationMode = normalizeStoredNotificationMode(c.NotificationMode)
	return c, nil
}

func (s *Store) UpdateConversationTimestamp(id string, ts int64) error {
	_, err := s.db.Exec(`UPDATE conversations SET last_message_ts = ? WHERE conversation_id = ?`, ts, id)
	return err
}

// UpdateConversationMetadata updates conversation display metadata without
// overwriting message recency timestamps, unread counters, or user preferences.
func (s *Store) UpdateConversationMetadata(id, name string, isGroup bool, participants, sourcePlatform string) error {
	return s.execConversationMetadataUpdate(id, name, isGroup, participants, sourcePlatform, nil)
}

// UpdateConversationMetadataWithSubjectState updates conversation display metadata
// and WhatsApp subject provenance without overwriting message recency timestamps,
// unread counters, or user preferences.
func (s *Store) UpdateConversationMetadataWithSubjectState(id, name string, isGroup bool, participants, sourcePlatform, subjectState string) error {
	return s.execConversationMetadataUpdate(id, name, isGroup, participants, sourcePlatform, &subjectState)
}

func (s *Store) execConversationMetadataUpdate(id, name string, isGroup bool, participants, sourcePlatform string, subjectState *string) error {
	if sourcePlatform == "" {
		sourcePlatform = "sms"
	}
	setClause := "name = ?, is_group = ?, participants = ?, source_platform = ?"
	args := []any{name, isGroup, participants, sourcePlatform}
	if subjectState != nil {
		setClause += ", subject_state = ?"
		args = append(args, *subjectState)
	}
	args = append(args, id)
	_, err := s.db.Exec(`UPDATE conversations SET `+setClause+` WHERE conversation_id = ?`, args...)
	return err
}

// GetConversationSubjectState returns the stored subject provenance marker for a conversation.
func (s *Store) GetConversationSubjectState(id string) (string, error) {
	var state string
	err := s.db.QueryRow(`SELECT subject_state FROM conversations WHERE conversation_id = ?`, id).Scan(&state)
	return state, err
}

// SetConversationSubjectState updates the stored subject provenance marker for a conversation.
func (s *Store) SetConversationSubjectState(id, subjectState string) error {
	_, err := s.db.Exec(`UPDATE conversations SET subject_state = ? WHERE conversation_id = ?`, subjectState, id)
	return err
}

func (s *Store) BumpConversationTimestamp(id string, ts int64) error {
	return bumpConversationTimestampExec(s.db, id, ts)
}

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func bumpConversationTimestampExec(exec sqlExecer, id string, ts int64) error {
	_, err := exec.Exec(`
		UPDATE conversations
		SET last_message_ts = CASE
			WHEN last_message_ts < ? THEN ?
			ELSE last_message_ts
		END
		WHERE conversation_id = ?
	`, ts, ts, id)
	return err
}

func (s *Store) MergeConversationIDs(sourceID, targetID string) error {
	if sourceID == "" || targetID == "" || sourceID == targetID {
		return nil
	}
	// Most calls find nothing to merge, so look before beginning: a write
	// transaction starts with BEGIN IMMEDIATE and waits for any other
	// process's writer.
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM conversations WHERE conversation_id = ?)`, sourceID).Scan(&exists); err != nil || !exists {
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	source, err := getConversationTx(tx, sourceID)
	if err != nil {
		return err
	}
	if source == nil {
		return tx.Commit()
	}
	target, err := getConversationTx(tx, targetID)
	if err != nil {
		return err
	}

	if _, err := tx.Exec(`UPDATE messages SET conversation_id = ? WHERE conversation_id = ?`, targetID, sourceID); err != nil {
		return err
	}
	if err := s.migrateProvisionalAliasesConversationTx(tx, sourceID, targetID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE drafts SET conversation_id = ? WHERE conversation_id = ?`, targetID, sourceID); err != nil {
		return err
	}

	merged := mergeConversationRecords(source, target, targetID)
	if err := upsertConversationTx(tx, merged); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM conversations WHERE conversation_id = ?`, sourceID); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) DeleteConversation(id string) error {
	if strings.TrimSpace(id) == "" {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.deleteAliasesForConversationTx(tx, id); err != nil {
		return err
	}
	if _, err := s.deleteMessages(tx, `conversation_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM drafts WHERE conversation_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM conversations WHERE conversation_id = ?`, id); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) MarkConversationRead(id string) error {
	_, err := s.db.Exec(`UPDATE conversations SET unread_count = 0 WHERE conversation_id = ?`, id)
	return err
}

func (s *Store) SetConversationNotificationMode(id, mode string) error {
	normalized, err := parseNotificationMode(mode)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE conversations SET notification_mode = ? WHERE conversation_id = ?`, normalized, id)
	return err
}

// SetConversationFavorite stores the local favorite state for a thread.
func (s *Store) SetConversationFavorite(id string, favorite bool) error {
	if strings.TrimSpace(id) == "" {
		return sql.ErrNoRows
	}
	result, err := s.db.Exec(`UPDATE conversations SET is_favorite = ? WHERE conversation_id = ?`, favorite, id)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func normalizeDisplayProtocol(protocol string) string {
	switch strings.ToUpper(strings.TrimSpace(protocol)) {
	case "RCS":
		return "RCS"
	case "TEXT", "SMS", "SMS/MMS":
		return "Text"
	default:
		return ""
	}
}

func (s *Store) SetConversationDisplayProtocol(id, protocol string) error {
	normalized := normalizeDisplayProtocol(protocol)
	if strings.TrimSpace(id) == "" || normalized == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE conversations SET display_protocol = ?, display_protocol_ts = last_message_ts WHERE conversation_id = ?`, normalized, id)
	return err
}

// InferConversationDisplayProtocol fills or advances an SMS/Google conversation's
// display_protocol from message-level evidence. When display_protocol is already
// populated, messages not strictly newer than display_protocol_ts do not overwrite
// it so historical backfills and same-millisecond SMS tombstones cannot clobber RCS.
func (s *Store) InferConversationDisplayProtocol(id, protocol string, timestampMS int64) error {
	_, err := inferConversationDisplayProtocolExec(s.db, id, protocol, timestampMS, false)
	return err
}

// InferConversationDisplayProtocolChanged behaves like InferConversationDisplayProtocol
// and also reports whether stored protocol state changed.
func (s *Store) InferConversationDisplayProtocolChanged(id, protocol string, timestampMS int64) (bool, error) {
	return inferConversationDisplayProtocolExec(s.db, id, protocol, timestampMS, false)
}

func inferConversationDisplayProtocolTx(tx *sql.Tx, id, protocol string, timestampMS int64) error {
	_, err := inferConversationDisplayProtocolExec(tx, id, protocol, timestampMS, false)
	return err
}

// UpdateConversationDisplayProtocolIfNewer updates an SMS/Google conversation's
// display_protocol from an authoritative conversation-level source when blank or
// at least as new as display_protocol_ts, reporting whether the row changed.
func (s *Store) UpdateConversationDisplayProtocolIfNewer(id, protocol string, timestampMS int64) (bool, error) {
	return inferConversationDisplayProtocolExec(s.db, id, protocol, timestampMS, true)
}

func inferConversationDisplayProtocolExec(exec sqlExecutor, id, protocol string, timestampMS int64, allowEqual bool) (bool, error) {
	normalized := normalizeDisplayProtocol(protocol)
	if strings.TrimSpace(id) == "" || normalized == "" {
		return false, nil
	}
	cmpOp := "<"
	if allowEqual {
		cmpOp = "<="
	}
	res, err := exec.Exec(`
		UPDATE conversations
		SET display_protocol = ?,
			display_protocol_ts = ?
		WHERE conversation_id = ?
			AND IFNULL(source_platform, 'sms') IN ('', 'sms')
			AND (IFNULL(display_protocol, '') = '' OR (? >= 0 AND display_protocol_ts `+cmpOp+` ?))
			AND (IFNULL(display_protocol, '') != ? OR display_protocol_ts != ?)
	`, normalized, timestampMS, id, timestampMS, timestampMS, normalized, timestampMS)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// Built-in tab identifiers. "" is the implicit Recent (inbox) tab.
const (
	TabInbox   = ""        // Recent threads
	TabArchive = "archive" // Archived threads
)

// SetConversationTab moves a single conversation into the given tab.
// An empty tab returns it to Recent (inbox).
func (s *Store) SetConversationTab(id, tab string) error {
	tab, err := s.validateConversationTab(tab)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE conversations SET tab = ? WHERE conversation_id = ?`, tab, id)
	return err
}

// SetConversationsTab moves multiple conversations into the given tab in one transaction.
func (s *Store) SetConversationsTab(ids []string, tab string) error {
	if len(ids) == 0 {
		return nil
	}
	tab, err := s.validateConversationTab(tab)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`UPDATE conversations SET tab = ? WHERE conversation_id = ?`)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()
	for _, id := range ids {
		if _, err := stmt.Exec(tab, id); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) validateConversationTab(tab string) (string, error) {
	tab = strings.TrimSpace(tab)
	switch tab {
	case TabInbox, TabArchive:
		return tab, nil
	}
	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM tabs WHERE tab_id = ?`, tab).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("unknown conversation tab %q", tab)
	}
	if err != nil {
		return "", err
	}
	return tab, nil
}

func (s *Store) ListConversations(limit int) ([]*Conversation, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.Query(`
		WITH recent AS (
			SELECT conversation_id
			FROM conversations
			ORDER BY last_message_ts DESC
			LIMIT ?
		)
		SELECT `+conversationColumns+`
		FROM conversations
		WHERE conversation_id IN (SELECT conversation_id FROM recent)
			OR is_favorite = 1
		ORDER BY last_message_ts DESC
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanConversations(rows)
}

// ConversationCount returns the total number of conversations, optionally filtered by source platform.
func (s *Store) ConversationCount(sourcePlatform string) (int, error) {
	var count int
	var err error
	if sourcePlatform != "" {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM conversations WHERE source_platform = ?`, sourcePlatform).Scan(&count)
	} else {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM conversations`).Scan(&count)
	}
	return count, err
}

// ListConversationsByPlatform lists conversations filtered by source platform.
func (s *Store) ListConversationsByPlatform(platform string, limit int) ([]*Conversation, error) {
	rows, err := s.db.Query(`
		SELECT `+conversationColumns+`
		FROM conversations
		WHERE source_platform = ?
		ORDER BY last_message_ts DESC
		LIMIT ?
	`, platform, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanConversations(rows)
}

func (s *Store) SearchConversationsByMetadata(query string, limit int) ([]*Conversation, error) {
	rows, err := s.db.Query(`
		SELECT DISTINCT `+conversationColumns+`
		FROM conversations
		WHERE name LIKE ?
			OR participants LIKE ?
			OR conversation_id IN (
				SELECT DISTINCT conversation_id
				FROM messages
				WHERE sender_name LIKE ? OR sender_number LIKE ?
			)
			OR conversation_id IN (
				SELECT DISTINCT m.conversation_id
				FROM messages m
				JOIN contacts c ON c.number = m.sender_number
				WHERE c.name LIKE ? OR c.number LIKE ?
			)
		ORDER BY last_message_ts DESC
		LIMIT ?
	`, "%"+query+"%", "%"+query+"%", "%"+query+"%", "%"+query+"%", "%"+query+"%", "%"+query+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanConversations(rows)
}

func scanConversations(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]*Conversation, error) {
	var convs []*Conversation
	for rows.Next() {
		c := &Conversation{}
		if err := rows.Scan(&c.ConversationID, &c.Name, &c.IsGroup, &c.Participants, &c.LastMessageTS, &c.UnreadCount, &c.SourcePlatform, &c.DisplayProtocol, &c.DisplayProtocolTS, &c.IsFavorite, &c.NotificationMode, &c.Tab); err != nil {
			return nil, err
		}
		c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
		c.NotificationMode = normalizeStoredNotificationMode(c.NotificationMode)
		convs = append(convs, c)
	}
	return convs, rows.Err()
}

func getConversationTx(tx *sql.Tx, id string) (*Conversation, error) {
	c := &Conversation{}
	err := tx.QueryRow(`
		SELECT `+conversationColumns+`
		FROM conversations WHERE conversation_id = ?
	`, id).Scan(&c.ConversationID, &c.Name, &c.IsGroup, &c.Participants, &c.LastMessageTS, &c.UnreadCount, &c.SourcePlatform, &c.DisplayProtocol, &c.DisplayProtocolTS, &c.IsFavorite, &c.NotificationMode, &c.Tab)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	c.NotificationMode = normalizeStoredNotificationMode(c.NotificationMode)
	return c, nil
}

func upsertConversationTx(tx *sql.Tx, c *Conversation) error {
	return upsertConversationExec(tx, c, false)
}

func upsertConversationExec(exec sqlExecutor, c *Conversation, snapshotMode bool) error {
	if c.SourcePlatform == "" {
		c.SourcePlatform = "sms"
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	notificationMode, hasNotificationMode := explicitNotificationMode(c.NotificationMode)

	args := []any{
		c.ConversationID,
		c.Name,
		c.IsGroup,
		c.Participants,
		c.LastMessageTS,
		c.UnreadCount,
		c.SourcePlatform,
		c.DisplayProtocol,
		c.DisplayProtocolTS,
		c.IsFavorite,
		notificationMode,
	}

	conflictSet := `
				last_message_ts=excluded.last_message_ts,
				unread_count=excluded.unread_count,
				source_platform=excluded.source_platform,
				display_protocol=CASE WHEN excluded.display_protocol != '' THEN excluded.display_protocol ELSE conversations.display_protocol END,
				display_protocol_ts=CASE WHEN excluded.display_protocol != '' THEN excluded.display_protocol_ts ELSE conversations.display_protocol_ts END,`
	if snapshotMode {
		nonAuthoritative := 0
		if c.NonAuthoritativeProtocol {
			nonAuthoritative = 1
		}
		conflictSet = `
				last_message_ts=MAX(conversations.last_message_ts, excluded.last_message_ts),
				unread_count=CASE
					WHEN excluded.unread_count > 0
						AND conversations.unread_count = 0
						AND excluded.last_message_ts <= conversations.last_message_ts
					THEN 0
					ELSE excluded.unread_count
				END,
				source_platform=excluded.source_platform,
				display_protocol=CASE
					WHEN excluded.display_protocol != ''
						AND (IFNULL(conversations.display_protocol, '') = '' OR (excluded.display_protocol_ts >= 0 AND (conversations.display_protocol_ts < excluded.display_protocol_ts OR (? = 0 AND conversations.display_protocol_ts = excluded.display_protocol_ts))))
					THEN excluded.display_protocol
					ELSE conversations.display_protocol
				END,
				display_protocol_ts=CASE
					WHEN excluded.display_protocol != ''
						AND (IFNULL(conversations.display_protocol, '') = '' OR (excluded.display_protocol_ts >= 0 AND (conversations.display_protocol_ts < excluded.display_protocol_ts OR (? = 0 AND conversations.display_protocol_ts = excluded.display_protocol_ts))))
					THEN excluded.display_protocol_ts
					ELSE conversations.display_protocol_ts
				END,`
		args = append(args, nonAuthoritative, nonAuthoritative)
	}

	args = append(
		args,
		maybeNotificationModeArg(hasNotificationMode, notificationMode),
		maybeNotificationModeArg(hasNotificationMode, notificationMode),
	)

	_, err := exec.Exec(`
			INSERT INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform, display_protocol, display_protocol_ts, is_favorite, notification_mode)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'all'))
			ON CONFLICT(conversation_id) DO UPDATE SET
				name=excluded.name,
				is_group=excluded.is_group,
				participants=excluded.participants,`+conflictSet+`
				is_favorite=CASE WHEN excluded.is_favorite THEN 1 ELSE conversations.is_favorite END,
				notification_mode=CASE WHEN ? != '' THEN ? ELSE conversations.notification_mode END
		`, args...)
	return err
}

func mergeConversationRecords(source, target *Conversation, targetID string) *Conversation {
	if target == nil {
		merged := *source
		merged.ConversationID = targetID
		merged.DisplayProtocol = normalizeDisplayProtocol(merged.DisplayProtocol)
		merged.NotificationMode = normalizeStoredNotificationMode(merged.NotificationMode)
		return &merged
	}

	merged := *target
	if merged.Name == "" {
		merged.Name = source.Name
	}
	merged.IsGroup = merged.IsGroup || source.IsGroup
	if merged.Participants == "" || merged.Participants == "[]" {
		merged.Participants = source.Participants
	}
	if source.LastMessageTS > merged.LastMessageTS {
		merged.LastMessageTS = source.LastMessageTS
	}
	if source.UnreadCount > merged.UnreadCount {
		merged.UnreadCount = source.UnreadCount
	}
	merged.IsFavorite = merged.IsFavorite || source.IsFavorite
	if merged.SourcePlatform == "" {
		merged.SourcePlatform = source.SourcePlatform
	}
	sourceProtocol := normalizeDisplayProtocol(source.DisplayProtocol)
	targetProtocol := normalizeDisplayProtocol(merged.DisplayProtocol)
	switch {
	case targetProtocol == "":
		merged.DisplayProtocol = sourceProtocol
		merged.DisplayProtocolTS = source.DisplayProtocolTS
	case sourceProtocol == "":
		merged.DisplayProtocol = targetProtocol
	case source.DisplayProtocolTS > merged.DisplayProtocolTS || (source.DisplayProtocolTS == merged.DisplayProtocolTS && source.LastMessageTS > target.LastMessageTS):
		merged.DisplayProtocol = sourceProtocol
		merged.DisplayProtocolTS = source.DisplayProtocolTS
	default:
		merged.DisplayProtocol = targetProtocol
	}
	if normalizeStoredNotificationMode(merged.NotificationMode) == NotificationModeAll && normalizeStoredNotificationMode(source.NotificationMode) != NotificationModeAll {
		merged.NotificationMode = normalizeStoredNotificationMode(source.NotificationMode)
	} else {
		merged.NotificationMode = normalizeStoredNotificationMode(merged.NotificationMode)
	}
	return &merged
}

func maybeNotificationModeArg(hasMode bool, mode string) string {
	if !hasMode {
		return ""
	}
	return mode
}

// ApplyConversationSnapshot atomically upserts a conversation from a
// platform-state snapshot (a Google Messages conversation event or backfill
// page) while guarding local state against stale snapshots:
//
//   - last_message_ts never moves backward, matching the recency rule used
//     for messages (AdvanceConversationRecency).
//   - A snapshot may set the unread flag only when it carries something
//     newer than what's stored. Clearing unread (read on phone) is honored.
//   - display_protocol / display_protocol_ts only update when non-empty and
//     at least as new as stored display_protocol_ts.
//
// Live-transport handlers that compute unread deltas themselves (WhatsApp,
// Signal) should keep using UpsertConversation directly.
func (s *Store) ApplyConversationSnapshot(c *Conversation) error {
	if c == nil || strings.TrimSpace(c.ConversationID) == "" {
		return nil
	}
	snap := *c
	snap.DisplayProtocol = normalizeDisplayProtocol(snap.DisplayProtocol)
	if snap.DisplayProtocol != "" && snap.DisplayProtocolTS == 0 && snap.LastMessageTS > 0 {
		snap.DisplayProtocolTS = snap.LastMessageTS
	}
	return upsertConversationExec(s.db, &snap, true)
}
