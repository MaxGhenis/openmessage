package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// conversationColumns is the canonical column list for SELECT queries on conversations.
const conversationColumns = `conversation_id, name, is_group, participants, last_message_ts, last_message_us, phone_last_message_us, unread_count, source_platform, display_protocol, is_favorite, notification_mode, tab, keep_archived, restricted_folder, folder_lock_us, folder_lock_wall_ts, archived_ts, qualifying_activity_ts, archived_us, qualifying_activity_us, archived_wall_ts`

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

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func upsertConversationWith(exec sqlExecer, c *Conversation) error {
	if c.SourcePlatform == "" {
		c.SourcePlatform = "sms"
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	notificationMode, hasNotificationMode := explicitNotificationMode(c.NotificationMode)
	keepArchived := c.KeepArchived || c.RestrictedFolder
	lastUS := effectiveTimestampUS(c.LastMessageTS, c.LastMessageUS)
	folderLockUS := c.FolderLockUS
	folderLockWallTS := c.FolderLockWallTS
	if keepArchived && folderLockUS == 0 {
		folderLockUS = lastUS
	} else if !keepArchived {
		folderLockUS = 0
		folderLockWallTS = 0
	}
	archivedTS := c.ArchivedTS
	if c.Tab == TabArchive && archivedTS == 0 {
		archivedTS = max(c.LastMessageTS, c.QualifyingActivityTS)
	}
	archivedUS := c.ArchivedUS
	if archivedUS == 0 {
		if c.ArchivedTS > 0 {
			archivedUS = c.ArchivedTS * 1000
			if c.Tab == TabArchive && c.ArchivedTS == c.LastMessageTS && lastUS > archivedUS {
				archivedUS = lastUS
			}
		} else if c.Tab == TabArchive {
			archivedUS = max(archivedTS*1000, lastUS, c.QualifyingActivityUS, c.QualifyingActivityTS*1000)
		}
	}
	qualifyingUS := c.QualifyingActivityUS
	if qualifyingUS == 0 && c.QualifyingActivityTS > 0 {
		qualifyingUS = c.QualifyingActivityTS * 1000
	}
	_, err := exec.Exec(`
			INSERT INTO conversations (conversation_id, name, is_group, participants, last_message_ts, last_message_us, phone_last_message_us, unread_count, source_platform, display_protocol, is_favorite, notification_mode, tab, keep_archived, restricted_folder, folder_lock_us, folder_lock_wall_ts, archived_ts, qualifying_activity_ts, archived_us, qualifying_activity_us, archived_wall_ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'all'), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(conversation_id) DO UPDATE SET
				name=excluded.name,
				is_group=excluded.is_group,
				participants=excluded.participants,
				last_message_ts=excluded.last_message_ts,
				last_message_us=CASE
					WHEN excluded.last_message_ts = conversations.last_message_ts THEN MAX(conversations.last_message_us, excluded.last_message_us)
					ELSE excluded.last_message_us
				END,
				unread_count=excluded.unread_count,
				source_platform=excluded.source_platform,
				display_protocol=CASE WHEN excluded.display_protocol != '' THEN excluded.display_protocol ELSE conversations.display_protocol END,
				is_favorite=CASE WHEN excluded.is_favorite THEN 1 ELSE conversations.is_favorite END,
				notification_mode=CASE WHEN ? != '' THEN ? ELSE conversations.notification_mode END
		`, c.ConversationID, c.Name, c.IsGroup, c.Participants, c.LastMessageTS, lastUS, c.PhoneLastMessageUS, c.UnreadCount, c.SourcePlatform, c.DisplayProtocol, c.IsFavorite, notificationMode, c.Tab, keepArchived, c.RestrictedFolder, folderLockUS, folderLockWallTS, archivedTS, c.QualifyingActivityTS, archivedUS, qualifyingUS, c.ArchivedWallTS, maybeNotificationModeArg(hasNotificationMode, notificationMode), maybeNotificationModeArg(hasNotificationMode, notificationMode))
	return err
}

func unarchiveConversationResultWith(exec sqlExecer, id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, nil
	}
	res, err := exec.Exec(
		`UPDATE conversations SET tab = ? WHERE conversation_id = ? AND tab = ? AND keep_archived = 0 AND restricted_folder = 0 AND LOWER(TRIM(IFNULL(notification_mode, ''))) != ?`,
		TabInbox, id, TabArchive, NotificationModeMuted,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func unarchiveConversationWith(exec sqlExecer, id string) error {
	_, err := unarchiveConversationResultWith(exec, id)
	return err
}

func (s *Store) UpsertConversation(c *Conversation) error {
	return upsertConversationWith(s.db, c)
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
		INSERT INTO conversations (conversation_id, name, is_group, participants, last_message_ts, last_message_us, unread_count, source_platform, display_protocol, is_favorite, notification_mode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'all'))
		ON CONFLICT(conversation_id) DO NOTHING
	`, c.ConversationID, c.Name, c.IsGroup, c.Participants, c.LastMessageTS, effectiveTimestampUS(c.LastMessageTS, c.LastMessageUS), c.UnreadCount, c.SourcePlatform, c.DisplayProtocol, c.IsFavorite, notificationMode)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func scanConversation(row interface{ Scan(...any) error }, c *Conversation) error {
	if err := row.Scan(
		&c.ConversationID, &c.Name, &c.IsGroup, &c.Participants,
		&c.LastMessageTS, &c.LastMessageUS, &c.PhoneLastMessageUS, &c.UnreadCount, &c.SourcePlatform,
		&c.DisplayProtocol, &c.IsFavorite, &c.NotificationMode, &c.Tab,
		&c.KeepArchived, &c.RestrictedFolder, &c.FolderLockUS, &c.FolderLockWallTS, &c.ArchivedTS, &c.QualifyingActivityTS,
		&c.ArchivedUS, &c.QualifyingActivityUS, &c.ArchivedWallTS,
	); err != nil {
		return err
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	c.NotificationMode = normalizeStoredNotificationMode(c.NotificationMode)
	return nil
}

func getConversationWith(q sqlRowQuerier, id string) (*Conversation, error) {
	c := &Conversation{}
	row := q.QueryRow(`SELECT `+conversationColumns+` FROM conversations WHERE conversation_id = ?`, id)
	if err := scanConversation(row, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *Store) GetConversation(id string) (*Conversation, error) {
	return getConversationWith(s.db, id)
}

// FindConversation returns the conversation for id, or (nil, nil) when no row
// matches.
func (s *Store) FindConversation(id string) (*Conversation, error) {
	c, err := getConversationWith(s.db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func (s *Store) UpdateConversationTimestamp(id string, ts int64) error {
	_, err := s.db.Exec(`UPDATE conversations SET last_message_ts = ?, last_message_us = ? WHERE conversation_id = ?`, ts, ts*1000, id)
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

func bumpConversationTimestampExec(exec sqlExecer, id string, ts int64) error {
	return bumpConversationTimestampWith(exec, id, ts)
}

func bumpConversationTimestampWith(exec sqlExecer, id string, ts int64) error {
	return bumpConversationTimestampUSWith(exec, id, ts, ts*1000)
}

func bumpConversationTimestampUSWith(exec sqlExecer, id string, ts, tsUS int64) error {
	effectiveUS := effectiveTimestampUS(ts, tsUS)
	_, err := exec.Exec(`
		UPDATE conversations
		SET last_message_ts = CASE
				WHEN last_message_ts < ? THEN ?
				ELSE last_message_ts
			END,
			last_message_us = CASE
				WHEN last_message_us < ? THEN ?
				ELSE last_message_us
			END
		WHERE conversation_id = ?
	`, ts, ts, effectiveUS, effectiveUS, id)
	return err
}

func (s *Store) BumpConversationTimestamp(id string, ts int64) error {
	return bumpConversationTimestampWith(s.db, id, ts)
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

	return s.InTx(func(t *StoreTx) error {
		return s.mergeConversationIDsTx(t.tx, sourceID, targetID)
	})
}

// MergeConversationIDs merges sourceID into targetID inside the active store transaction.
func (t *StoreTx) MergeConversationIDs(sourceID, targetID string) error {
	return t.s.mergeConversationIDsTx(t.tx, sourceID, targetID)
}

func (s *Store) mergeConversationIDsTx(tx *sql.Tx, sourceID, targetID string) error {
	if sourceID == "" || targetID == "" || sourceID == targetID {
		return nil
	}
	source, err := getConversationTx(tx, sourceID)
	if err != nil {
		return err
	}
	if source == nil {
		return nil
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
	if _, err := tx.Exec(`INSERT OR IGNORE INTO signal_synced_messages (conversation_id, timestamp_ms, message_id) SELECT ?, timestamp_ms, message_id FROM signal_synced_messages WHERE conversation_id = ?`, targetID, sourceID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM signal_synced_messages WHERE conversation_id = ?`, sourceID); err != nil {
		return err
	}

	merged := mergeConversationRecords(source, target, targetID)
	if err := upsertConversationTx(tx, merged); err != nil {
		return err
	}
	if target != nil {
		if _, err := tx.Exec(
			`UPDATE conversations SET tab = ?, keep_archived = ?, restricted_folder = ?, folder_lock_us = ?, folder_lock_wall_ts = ?, archived_ts = ?, qualifying_activity_ts = ?, archived_us = ?, qualifying_activity_us = ?, archived_wall_ts = ?, phone_last_message_us = ? WHERE conversation_id = ?`,
			merged.Tab, merged.KeepArchived, merged.RestrictedFolder, merged.FolderLockUS, merged.FolderLockWallTS, merged.ArchivedTS, merged.QualifyingActivityTS, merged.ArchivedUS, merged.QualifyingActivityUS, merged.ArchivedWallTS, merged.PhoneLastMessageUS, targetID,
		); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM conversations WHERE conversation_id = ?`, sourceID); err != nil {
		return err
	}
	return nil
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
	_, err := s.db.Exec(`UPDATE conversations SET display_protocol = ? WHERE conversation_id = ?`, normalized, id)
	return err
}

// Built-in tab identifiers. "" is the implicit Recent (inbox) tab.
const (
	TabInbox   = ""        // Recent threads
	TabArchive = "archive" // Archived threads
)

// UnarchiveConversation moves an archived conversation back to Recent (inbox)
// while leaving custom tabs untouched.
func (s *Store) UnarchiveConversation(id string) error {
	return unarchiveConversationWith(s.db, id)
}

// SetConversationTab moves a single conversation into the given tab.
// An empty tab returns it to Recent (inbox).
func (s *Store) SetConversationTab(id, tab string) error {
	tab, err := s.validateConversationTab(tab)
	if err != nil {
		return err
	}
	if tab == TabArchive {
		nowMS := s.nowMS()
		_, err = s.db.Exec(
			`UPDATE conversations SET tab = ?, archived_ts = MAX(archived_ts, last_message_ts, qualifying_activity_ts), archived_us = MAX(archived_us, last_message_us, last_message_ts * 1000, qualifying_activity_us), archived_wall_ts = MAX(archived_wall_ts, ?) WHERE conversation_id = ?`,
			tab, nowMS, id,
		)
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
	if tab == TabArchive {
		nowMS := s.nowMS()
		stmt, err := tx.Prepare(`UPDATE conversations SET tab = ?, archived_ts = MAX(archived_ts, last_message_ts, qualifying_activity_ts), archived_us = MAX(archived_us, last_message_us, last_message_ts * 1000, qualifying_activity_us), archived_wall_ts = MAX(archived_wall_ts, ?) WHERE conversation_id = ?`)
		if err != nil {
			tx.Rollback()
			return err
		}
		defer stmt.Close()
		for _, id := range ids {
			if _, err := stmt.Exec(tab, nowMS, id); err != nil {
				tx.Rollback()
				return err
			}
		}
		return tx.Commit()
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
		if err := scanConversation(rows, c); err != nil {
			return nil, err
		}
		convs = append(convs, c)
	}
	return convs, rows.Err()
}

func getConversationTx(tx *sql.Tx, id string) (*Conversation, error) {
	c, err := getConversationWith(tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func upsertConversationTx(tx *sql.Tx, c *Conversation) error {
	return upsertConversationWith(tx, c)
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
	targetLastUS := effectiveTimestampUS(target.LastMessageTS, target.LastMessageUS)
	sourceLastUS := effectiveTimestampUS(source.LastMessageTS, source.LastMessageUS)
	merged.LastMessageUS = max(targetLastUS, sourceLastUS)
	merged.PhoneLastMessageUS = max(target.PhoneLastMessageUS, source.PhoneLastMessageUS)
	if source.UnreadCount > merged.UnreadCount {
		merged.UnreadCount = source.UnreadCount
	}
	merged.IsFavorite = merged.IsFavorite || source.IsFavorite
	if merged.SourcePlatform == "" {
		merged.SourcePlatform = source.SourcePlatform
	}
	if merged.DisplayProtocol == "" {
		merged.DisplayProtocol = normalizeDisplayProtocol(source.DisplayProtocol)
	} else {
		merged.DisplayProtocol = normalizeDisplayProtocol(merged.DisplayProtocol)
	}
	if normalizeStoredNotificationMode(merged.NotificationMode) == NotificationModeAll && normalizeStoredNotificationMode(source.NotificationMode) != NotificationModeAll {
		merged.NotificationMode = normalizeStoredNotificationMode(source.NotificationMode)
	} else {
		merged.NotificationMode = normalizeStoredNotificationMode(merged.NotificationMode)
	}
	merged.RestrictedFolder = target.RestrictedFolder || source.RestrictedFolder
	merged.KeepArchived = target.KeepArchived || source.KeepArchived || merged.RestrictedFolder
	if merged.KeepArchived || merged.RestrictedFolder {
		merged.FolderLockUS = max(target.FolderLockUS, source.FolderLockUS)
		if merged.FolderLockUS == 0 {
			if target.KeepArchived || target.RestrictedFolder {
				merged.FolderLockUS = max(merged.FolderLockUS, targetLastUS)
			}
			if source.KeepArchived || source.RestrictedFolder {
				merged.FolderLockUS = max(merged.FolderLockUS, sourceLastUS)
			}
		}
		if target.KeepArchived || target.RestrictedFolder {
			merged.FolderLockWallTS = max(merged.FolderLockWallTS, target.FolderLockWallTS)
		}
		if source.KeepArchived || source.RestrictedFolder {
			merged.FolderLockWallTS = max(merged.FolderLockWallTS, source.FolderLockWallTS)
		}
	} else {
		merged.FolderLockUS = 0
		merged.FolderLockWallTS = 0
	}
	merged.ArchivedTS = max(target.ArchivedTS, source.ArchivedTS)
	if merged.ArchivedTS == 0 {
		if target.Tab == TabArchive {
			merged.ArchivedTS = max(merged.ArchivedTS, target.LastMessageTS)
		}
		if source.Tab == TabArchive {
			merged.ArchivedTS = max(merged.ArchivedTS, source.LastMessageTS)
		}
	}
	merged.QualifyingActivityTS = max(target.QualifyingActivityTS, source.QualifyingActivityTS)
	merged.ArchivedUS = max(target.ArchivedUS, source.ArchivedUS, merged.ArchivedTS*1000)
	if merged.ArchivedUS == 0 {
		if target.Tab == TabArchive {
			merged.ArchivedUS = max(merged.ArchivedUS, targetLastUS)
		}
		if source.Tab == TabArchive {
			merged.ArchivedUS = max(merged.ArchivedUS, sourceLastUS)
		}
	}
	merged.QualifyingActivityUS = max(target.QualifyingActivityUS, source.QualifyingActivityUS, merged.QualifyingActivityTS*1000)
	merged.ArchivedWallTS = max(target.ArchivedWallTS, source.ArchivedWallTS)
	targetIsCustom := target.Tab != TabInbox && target.Tab != TabArchive
	sourceIsCustom := source.Tab != TabInbox && source.Tab != TabArchive
	switch {
	case targetIsCustom:
		merged.Tab = target.Tab
	case sourceIsCustom:
		merged.Tab = source.Tab
	case merged.RestrictedFolder || merged.KeepArchived || target.Tab == TabArchive || source.Tab == TabArchive:
		merged.Tab = TabArchive
	default:
		merged.Tab = TabInbox
	}
	return &merged
}

func maybeNotificationModeArg(hasMode bool, mode string) string {
	if !hasMode {
		return ""
	}
	return mode
}

// ApplyConversationSnapshot upserts a conversation from a platform-state
// snapshot (a Google Messages conversation event or a backfill page) while
// guarding local state against stale snapshots:
//
//   - last_message_ts never moves backward, matching the recency rule used
//     for messages (AdvanceConversationRecency).
//   - A snapshot may set the unread flag only when it carries something
//     newer than what's stored. The phone re-sends conversation state on
//     unrelated events, and a snapshot that is no newer than local state
//     must not resurrect unread on a conversation already read locally.
//     Clearing unread (the user read it on the phone) is always honored.
//   - Remote folder/keep-archived state (KeepArchived) is tracked so live
//     messages do not auto-unarchive KEEP_ARCHIVED/SPAM/BLOCKED/TRASH threads;
//     snapshot timestamps alone never unarchive locally archived threads.
//
// Live-transport handlers that compute unread deltas themselves (WhatsApp,
// Signal) should keep using UpsertConversation directly.
func (s *Store) ApplyConversationSnapshot(c *Conversation) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	existing, err := getConversationTx(tx, c.ConversationID)
	if err != nil {
		return err
	}
	nowMS := s.nowMS()
	snapshot := *c
	snapshotTS := snapshot.LastMessageTS
	snapshotLastUS := effectiveTimestampUS(snapshot.LastMessageTS, snapshot.LastMessageUS)
	isStale := false
	isNewer := false
	targetKeepArchived := snapshot.KeepArchived || snapshot.RestrictedFolder
	targetRestricted := snapshot.RestrictedFolder
	targetFolderLockUS := int64(0)
	targetFolderLockWallTS := int64(0)
	if targetKeepArchived {
		targetFolderLockUS = snapshotLastUS
		targetFolderLockWallTS = nowMS
	}
	moveInboxToArchive := false
	updateFolderFlags := false
	var existingLastUS int64
	if existing != nil {
		existingLastUS = effectiveTimestampUS(existing.LastMessageTS, existing.LastMessageUS)
		if snapshot.LastMessageUS > 0 && existing.LastMessageUS > 0 {
			isStale = snapshotLastUS < existingLastUS
			isNewer = snapshotLastUS > existingLastUS
		} else {
			isStale = snapshotTS < existing.LastMessageTS
			isNewer = snapshotTS > existing.LastMessageTS
		}
		if isStale {
			snapshot.LastMessageTS = existing.LastMessageTS
			snapshot.LastMessageUS = existingLastUS
		} else if snapshot.LastMessageUS == 0 && existingLastUS > snapshotLastUS {
			snapshot.LastMessageUS = existingLastUS
		}
		if snapshot.UnreadCount > 0 && existing.UnreadCount == 0 && !isNewer {
			snapshot.UnreadCount = 0
		}
		hasLock := existing.KeepArchived || existing.RestrictedFolder
		lockUS := existing.FolderLockUS
		if hasLock && lockUS == 0 {
			lockUS = existingLastUS
		}
		existingPhoneUS := existing.PhoneLastMessageUS
		folderIsStale := existingPhoneUS > 0 && snapshotLastUS < existingPhoneUS
		if snapshot.FolderStatusKnown && ((!hasLock && !folderIsStale) || (hasLock && snapshotLastUS >= lockUS)) {
			nextKeep := targetKeepArchived
			nextRestricted := targetRestricted
			nextFolderLockUS := lockUS
			nextFolderLockWallTS := existing.FolderLockWallTS
			newerThanLock := !hasLock || snapshotLastUS > lockUS
			if !newerThanLock {
				// Delayed ACTIVE snapshots at or before the lock snapshot timestamp
				// (folder moves carry no separate timestamp) must never clear an
				// existing Spam/Blocked or KEEP_ARCHIVED lock; only allow tightening.
				nextRestricted = existing.RestrictedFolder || targetRestricted
				nextKeep = existing.KeepArchived || targetKeepArchived || nextRestricted
			}
			if nextKeep || nextRestricted {
				if !hasLock || snapshotLastUS > lockUS {
					nextFolderLockUS = snapshotLastUS
					nextFolderLockWallTS = nowMS
				} else if !existing.RestrictedFolder && nextRestricted {
					nextFolderLockWallTS = max(existing.FolderLockWallTS, nowMS)
				}
			} else {
				nextFolderLockUS = 0
				nextFolderLockWallTS = 0
			}
			targetKeepArchived = nextKeep
			targetRestricted = nextRestricted
			targetFolderLockUS = nextFolderLockUS
			targetFolderLockWallTS = nextFolderLockWallTS
			if existing.KeepArchived != targetKeepArchived || existing.RestrictedFolder != targetRestricted || existing.FolderLockUS != targetFolderLockUS || existing.FolderLockWallTS != targetFolderLockWallTS {
				updateFolderFlags = true
			}
			if (targetKeepArchived && !existing.KeepArchived && existing.Tab == TabInbox) ||
				(targetRestricted && !existing.RestrictedFolder && existing.Tab == TabInbox) {
				moveInboxToArchive = true
			}
		}
	} else {
		if snapshot.PhoneLastMessageUS == 0 {
			snapshot.PhoneLastMessageUS = snapshotLastUS
		}
		snapshot.KeepArchived = targetKeepArchived
		snapshot.FolderLockUS = targetFolderLockUS
		if targetKeepArchived && snapshot.FolderLockWallTS == 0 {
			snapshot.FolderLockWallTS = targetFolderLockWallTS
		} else if !targetKeepArchived {
			snapshot.FolderLockWallTS = 0
		}
		if snapshot.Tab == TabArchive {
			if snapshot.ArchivedTS == 0 {
				snapshot.ArchivedTS = max(snapshot.LastMessageTS, snapshot.QualifyingActivityTS)
			}
			if snapshot.ArchivedUS == 0 {
				snapshot.ArchivedUS = max(snapshot.ArchivedTS*1000, snapshotLastUS, snapshot.QualifyingActivityUS, snapshot.QualifyingActivityTS*1000)
			}
		}
	}
	if err := upsertConversationTx(tx, &snapshot); err != nil {
		return err
	}
	if existing != nil && snapshotLastUS > existing.PhoneLastMessageUS {
		if _, err := tx.Exec(
			`UPDATE conversations SET phone_last_message_us = MAX(phone_last_message_us, ?) WHERE conversation_id = ?`,
			snapshotLastUS, snapshot.ConversationID,
		); err != nil {
			return err
		}
	}
	if existing != nil && updateFolderFlags {
		if _, err := tx.Exec(
			`UPDATE conversations SET keep_archived = ?, restricted_folder = ?, folder_lock_us = ?, folder_lock_wall_ts = ? WHERE conversation_id = ?`,
			targetKeepArchived, targetRestricted, targetFolderLockUS, targetFolderLockWallTS, snapshot.ConversationID,
		); err != nil {
			return err
		}
	}
	if moveInboxToArchive {
		latchTS := max(existing.LastMessageTS, snapshotTS)
		latchUS := max(existingLastUS, snapshotLastUS, latchTS*1000)
		if _, err := tx.Exec(
			`UPDATE conversations SET tab = ?, archived_ts = MAX(archived_ts, qualifying_activity_ts, ?), archived_us = MAX(archived_us, qualifying_activity_us, ?) WHERE conversation_id = ? AND tab = ?`,
			TabArchive, latchTS, latchUS, snapshot.ConversationID, TabInbox,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}
