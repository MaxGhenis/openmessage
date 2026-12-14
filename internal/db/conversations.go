package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// conversationColumns is the canonical column list for SELECT queries on conversations.
const conversationColumns = `conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform, display_protocol, phone_protocol, phone_protocol_peer, is_favorite, notification_mode, tab`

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
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := upsertConversationExec(tx, c); err != nil {
		return err
	}
	return tx.Commit()
}

// InsertConversationIfAbsent inserts a legacy conversation only when no row
// with the same conversation_id exists, preserving existing participants,
// unread counts, and recency untouched. Reports whether a row was inserted.
func (s *Store) InsertConversationIfAbsent(c *Conversation) (bool, error) {
	if c.SourcePlatform == "" {
		c.SourcePlatform = "sms"
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	phoneProtocol, phoneProtocolPeer, _ := prepareConversationPhoneProtocol(c)
	notificationMode, _ := explicitNotificationMode(c.NotificationMode)
	res, err := s.db.Exec(`
		INSERT INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform, display_protocol, phone_protocol, phone_protocol_peer, is_favorite, notification_mode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'all'))
		ON CONFLICT(conversation_id) DO NOTHING
	`, c.ConversationID, c.Name, c.IsGroup, c.Participants, c.LastMessageTS, c.UnreadCount, c.SourcePlatform, c.DisplayProtocol, phoneProtocol, phoneProtocolPeer, c.IsFavorite, notificationMode)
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
		`, id).Scan(&c.ConversationID, &c.Name, &c.IsGroup, &c.Participants, &c.LastMessageTS, &c.UnreadCount, &c.SourcePlatform, &c.DisplayProtocol, &c.PhoneProtocol, &c.PhoneProtocolPeer, &c.IsFavorite, &c.NotificationMode, &c.Tab)
	if err != nil {
		return nil, err
	}
	sanitizeConversationProtocol(c)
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
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	peerKey := ConversationPeerKey(sourcePlatform, isGroup, participants)
	clearDisplay, err := shouldClearExistingDisplayProtocol(tx, id, peerKey)
	if err != nil {
		return err
	}
	setClause := "name = ?, is_group = ?, participants = ?, source_platform = ?, " +
		"display_protocol = CASE WHEN ? THEN '' ELSE display_protocol END, " +
		"phone_protocol = CASE WHEN ? != '' AND phone_protocol_peer = ? THEN phone_protocol ELSE '' END, " +
		"phone_protocol_peer = CASE WHEN ? != '' AND phone_protocol_peer = ? THEN phone_protocol_peer ELSE '' END"
	args := []any{name, isGroup, participants, sourcePlatform, clearDisplay, peerKey, peerKey, peerKey, peerKey}
	if subjectState != nil {
		setClause += ", subject_state = ?"
		args = append(args, *subjectState)
	}
	args = append(args, id)
	if _, err := tx.Exec(`UPDATE conversations SET `+setClause+` WHERE conversation_id = ?`, args...); err != nil {
		return err
	}
	return tx.Commit()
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

type sqlQueryExecer interface {
	sqlExecer
	QueryRow(query string, args ...any) *sql.Row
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
	_, err := s.db.Exec(`UPDATE conversations SET display_protocol = ? WHERE conversation_id = ?`, normalized, id)
	return err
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

// UnarchiveConversation reports whether the thread moved from Archive to Recent.
func (s *Store) UnarchiveConversation(id string) (bool, error) {
	result, err := s.db.Exec(`UPDATE conversations SET tab = ? WHERE conversation_id = ? AND tab = ?`, TabInbox, id, TabArchive)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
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
		if err := rows.Scan(&c.ConversationID, &c.Name, &c.IsGroup, &c.Participants, &c.LastMessageTS, &c.UnreadCount, &c.SourcePlatform, &c.DisplayProtocol, &c.PhoneProtocol, &c.PhoneProtocolPeer, &c.IsFavorite, &c.NotificationMode, &c.Tab); err != nil {
			return nil, err
		}
		sanitizeConversationProtocol(c)
		convs = append(convs, c)
	}
	return convs, rows.Err()
}

func getConversationTx(tx *sql.Tx, id string) (*Conversation, error) {
	c := &Conversation{}
	err := tx.QueryRow(`
		SELECT `+conversationColumns+`
		FROM conversations WHERE conversation_id = ?
	`, id).Scan(&c.ConversationID, &c.Name, &c.IsGroup, &c.Participants, &c.LastMessageTS, &c.UnreadCount, &c.SourcePlatform, &c.DisplayProtocol, &c.PhoneProtocol, &c.PhoneProtocolPeer, &c.IsFavorite, &c.NotificationMode, &c.Tab)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	sanitizeConversationProtocol(c)
	return c, nil
}

func upsertConversationTx(tx *sql.Tx, c *Conversation) error {
	return upsertConversationExec(tx, c)
}

func upsertConversationExec(exec sqlQueryExecer, c *Conversation) error {
	if c.SourcePlatform == "" {
		c.SourcePlatform = "sms"
	}
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	phoneProtocol, phoneProtocolPeer, incomingPeer := prepareConversationPhoneProtocol(c)
	clearDisplay := false
	if c.DisplayProtocol == "" {
		var err error
		clearDisplay, err = shouldClearExistingDisplayProtocol(exec, c.ConversationID, incomingPeer)
		if err != nil {
			return err
		}
	}
	notificationMode, hasNotificationMode := explicitNotificationMode(c.NotificationMode)
	_, err := exec.Exec(`
			INSERT INTO conversations (conversation_id, name, is_group, participants, last_message_ts, unread_count, source_platform, display_protocol, phone_protocol, phone_protocol_peer, is_favorite, notification_mode)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'all'))
			ON CONFLICT(conversation_id) DO UPDATE SET
				name=excluded.name,
				is_group=excluded.is_group,
				participants=excluded.participants,
				last_message_ts=excluded.last_message_ts,
				unread_count=excluded.unread_count,
				source_platform=excluded.source_platform,
				display_protocol=CASE
					WHEN excluded.display_protocol != '' THEN excluded.display_protocol
					WHEN ? THEN ''
					ELSE conversations.display_protocol END,
				phone_protocol=CASE
					WHEN excluded.phone_protocol != '' THEN excluded.phone_protocol
					WHEN ? != '' AND conversations.phone_protocol_peer = ? THEN conversations.phone_protocol
					ELSE '' END,
				phone_protocol_peer=CASE
					WHEN excluded.phone_protocol != '' THEN excluded.phone_protocol_peer
					WHEN ? != '' AND conversations.phone_protocol_peer = ? THEN conversations.phone_protocol_peer
					ELSE '' END,
				is_favorite=CASE WHEN excluded.is_favorite THEN 1 ELSE conversations.is_favorite END,
				notification_mode=CASE WHEN ? != '' THEN ? ELSE conversations.notification_mode END
		`, c.ConversationID, c.Name, c.IsGroup, c.Participants, c.LastMessageTS, c.UnreadCount, c.SourcePlatform, c.DisplayProtocol, phoneProtocol, phoneProtocolPeer, c.IsFavorite, notificationMode, clearDisplay, incomingPeer, incomingPeer, incomingPeer, incomingPeer, maybeNotificationModeArg(hasNotificationMode, notificationMode), maybeNotificationModeArg(hasNotificationMode, notificationMode))
	return err
}

func shouldClearExistingDisplayProtocol(q sqlQueryExecer, id, incomingPeer string) (bool, error) {
	var sourcePlatform, participants, displayProto, phonePeer string
	var isGroup bool
	err := q.QueryRow(
		`SELECT source_platform, is_group, participants, display_protocol, phone_protocol_peer FROM conversations WHERE conversation_id = ?`,
		id,
	).Scan(&sourcePlatform, &isGroup, &participants, &displayProto, &phonePeer)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if displayProto == "" {
		return false, nil
	}
	if phonePeer != "" {
		return incomingPeer == "" || phonePeer != incomingPeer, nil
	}
	oldPeer := ConversationPeerKey(sourcePlatform, isGroup, participants)
	return oldPeer != "" && oldPeer != incomingPeer, nil
}

func mergeConversationRecords(source, target *Conversation, targetID string) *Conversation {
	if target == nil {
		merged := *source
		merged.ConversationID = targetID
		sanitizeConversationProtocol(&merged)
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
	mergedPeer := ConversationPeerKey(merged.SourcePlatform, merged.IsGroup, merged.Participants)
	sourcePeer := ConversationPeerKey(source.SourcePlatform, source.IsGroup, source.Participants)
	samePeer := sourcePeer != "" && sourcePeer == mergedPeer
	if merged.DisplayProtocol == "" && samePeer {
		merged.DisplayProtocol = normalizeDisplayProtocol(source.DisplayProtocol)
	} else {
		merged.DisplayProtocol = normalizeDisplayProtocol(merged.DisplayProtocol)
	}
	if merged.verifiedPhoneProtocol() == "" && source != nil && samePeer {
		merged.PhoneProtocol = source.PhoneProtocol
		merged.PhoneProtocolPeer = source.PhoneProtocolPeer
	}
	if normalizeStoredNotificationMode(merged.NotificationMode) == NotificationModeAll && normalizeStoredNotificationMode(source.NotificationMode) != NotificationModeAll {
		merged.NotificationMode = normalizeStoredNotificationMode(source.NotificationMode)
	} else {
		merged.NotificationMode = normalizeStoredNotificationMode(merged.NotificationMode)
	}
	sanitizeConversationProtocol(&merged)
	return &merged
}

// ConversationPeerKey returns a canonical peer-roster key for a Google
// conversation whose non-self peer roster can be positively identified.
// Returns "" for non-Google platforms, empty/malformed rosters, or any roster
// with no identifiable non-self peer (or any unidentifiable peer entry).
func ConversationPeerKey(sourcePlatform string, isGroup bool, participantsJSON string) string {
	if p := strings.TrimSpace(strings.ToLower(sourcePlatform)); p != "" && p != "sms" {
		return ""
	}
	raw := strings.TrimSpace(participantsJSON)
	if raw == "" || raw == "[]" {
		return ""
	}
	var participants []struct {
		Number    string `json:"number"`
		IsMe      bool   `json:"is_me"`
		IsMeCamel bool   `json:"isMe"`
	}
	if err := json.Unmarshal([]byte(raw), &participants); err != nil {
		return ""
	}
	candidates := make([]v2keys.RosterPeer, 0, len(participants))
	for _, p := range participants {
		isSelf := p.IsMe || p.IsMeCamel
		key, err := v2keys.IdentityKey("", "sms", p.Number)
		if err != nil {
			if isSelf {
				continue
			}
			return ""
		}
		candidates = append(candidates, v2keys.RosterPeer{Identity: key, IsSelf: isSelf})
	}
	return v2keys.PeerRosterKey(isGroup, v2keys.NonSelfPeers(candidates))
}

func prepareConversationPhoneProtocol(c *Conversation) (phoneProtocol, phoneProtocolPeer, incomingPeer string) {
	incomingPeer = ConversationPeerKey(c.SourcePlatform, c.IsGroup, c.Participants)
	if incomingPeer == "" {
		return "", "", ""
	}
	normalized := normalizeDisplayProtocol(c.PhoneProtocol)
	if normalized == "" {
		return "", "", incomingPeer
	}
	if c.PhoneProtocolPeer != "" && c.PhoneProtocolPeer != incomingPeer {
		return "", "", incomingPeer
	}
	return normalized, incomingPeer, incomingPeer
}

func sanitizeConversationProtocol(c *Conversation) {
	c.DisplayProtocol = normalizeDisplayProtocol(c.DisplayProtocol)
	c.NotificationMode = normalizeStoredNotificationMode(c.NotificationMode)
	if p := c.verifiedPhoneProtocol(); p != "" {
		c.PhoneProtocol = p
		return
	}
	if c.PhoneProtocolPeer != "" {
		c.DisplayProtocol = ""
	}
	c.PhoneProtocol = ""
	c.PhoneProtocolPeer = ""
}

const (
	metaPhoneProtocolKey     = "phone_protocol"
	metaPhoneProtocolPeerKey = "phone_protocol_peer"
)

func parseMetadataObject(metadataJSON string) (map[string]any, bool) {
	raw := strings.TrimSpace(metadataJSON)
	if raw == "" || raw == "{}" {
		return nil, false
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(raw), &meta); err != nil || meta == nil {
		return nil, false
	}
	return meta, true
}

// ParsePhoneProtocolMetadata extracts the stored phone protocol and bound peer
// key from a v2 conversation's metadata_json.
func ParsePhoneProtocolMetadata(metadataJSON string) (string, string) {
	meta, ok := parseMetadataObject(metadataJSON)
	if !ok {
		return "", ""
	}
	proto, _ := meta[metaPhoneProtocolKey].(string)
	peer, _ := meta[metaPhoneProtocolPeerKey].(string)
	proto = normalizeDisplayProtocol(proto)
	if proto == "" || peer == "" {
		return "", ""
	}
	return proto, peer
}

// HasPhoneProtocolMetadata reports whether metadataJSON carries either phone
// protocol key (even if invalid or unbound).
func HasPhoneProtocolMetadata(metadataJSON string) bool {
	meta, ok := parseMetadataObject(metadataJSON)
	if !ok {
		return false
	}
	_, hasProto := meta[metaPhoneProtocolKey]
	_, hasPeer := meta[metaPhoneProtocolPeerKey]
	return hasProto || hasPeer
}

// SetPhoneProtocolMetadata updates or clears the phone protocol keys inside a
// v2 conversation's metadata_json without disturbing unrelated metadata keys.
func SetPhoneProtocolMetadata(metadataJSON, protocol, peer string) string {
	protocol = normalizeDisplayProtocol(protocol)
	if protocol == "" || peer == "" {
		protocol = ""
		peer = ""
	}
	meta, ok := parseMetadataObject(metadataJSON)
	if protocol == "" {
		if !ok {
			if strings.TrimSpace(metadataJSON) == "" {
				return "{}"
			}
			return metadataJSON
		}
		_, hasProto := meta[metaPhoneProtocolKey]
		_, hasPeer := meta[metaPhoneProtocolPeerKey]
		if !hasProto && !hasPeer {
			return metadataJSON
		}
		delete(meta, metaPhoneProtocolKey)
		delete(meta, metaPhoneProtocolPeerKey)
	} else {
		if meta == nil {
			meta = map[string]any{}
		}
		meta[metaPhoneProtocolKey] = protocol
		meta[metaPhoneProtocolPeerKey] = peer
	}
	if len(meta) == 0 {
		return "{}"
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return metadataJSON
	}
	return string(encoded)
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
	if existing != nil {
		snapshotTS := c.LastMessageTS
		if snapshotTS < existing.LastMessageTS {
			c.LastMessageTS = existing.LastMessageTS
		}
		if c.UnreadCount > 0 && existing.UnreadCount == 0 && snapshotTS <= existing.LastMessageTS {
			c.UnreadCount = 0
		}
	}
	if err := upsertConversationExec(tx, c); err != nil {
		return err
	}
	return tx.Commit()
}
