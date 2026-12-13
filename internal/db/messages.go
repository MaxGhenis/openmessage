package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// messageColumns is the canonical column list for SELECT queries on messages.
const messageColumns = `message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id, transcript, transcribed_at, transcript_model, edited, timestamp_us, media_placeholder, literal_text, pending_outgoing_sync`

// messageSentinelColumns supplies typed placeholder literals matching messageColumns
// for UNION ALL sentinel queries (kept in lockstep with messageScanDest).
const messageSentinelColumns = `'', '', '', '', '', 0, '', 0, 0, '', '', '', '', '', '', '', '', 0, '', 0, 0, 0, 0, 0`

func messageScanDest(m *Message) []any {
	return []any{
		&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber, &m.Body,
		&m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe, &m.MediaID,
		&m.MimeType, &m.DecryptionKey, &m.Reactions, &m.ReplyToID,
		&m.SourcePlatform, &m.SourceID, &m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel,
		&m.Edited, &m.TimestampUS, &m.MediaPlaceholder, &m.LiteralText, &m.PendingOutgoingSync,
	}
}

// MessageStoreOptions controls optional unarchive and recency behaviors when
// persisting a message inside StoreMessageWithOptions.
type MessageStoreOptions struct {
	AllowUnarchive          bool
	AdvanceRecency          bool
	IgnoreExistingID        string
	DisallowSameTSUnarchive bool  // When true, exact-timestamp ties against a non-zero watermark never unarchive.
	MaxTieArchivedWallTS    int64 // When positive (backfill/reconcile), suppress equal-timestamp ties if user archived at or after this wall-clock time (or after recorded qualifying activity).
	SkipQualifyingActivity  bool  // When true (e.g. WhatsApp pin/keep/poll-vote control frames), do not advance qualifying activity watermarks or unarchive.
}

var ErrMessageNotFound = errors.New("message not found")

const (
	MaxTranscriptBytes      = 64 << 10
	MaxTranscriptModelBytes = 128
	sequenceMessageIngest   = "message_ingest"
)

func currentSequenceTx(tx *sql.Tx, name string) (int64, error) {
	var val int64
	err := tx.QueryRow(`SELECT next_value FROM db_sequences WHERE name = ?`, name).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return val, nil
}

func allocSequenceTx(tx *sql.Tx, name string) (int64, error) {
	var next int64
	if err := tx.QueryRow(`
		INSERT INTO db_sequences (name, next_value)
		VALUES (?, 1)
		ON CONFLICT(name) DO UPDATE SET next_value = db_sequences.next_value + 1
		RETURNING next_value
	`, name).Scan(&next); err != nil {
		return 0, err
	}
	return next, nil
}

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

type messageUpsertState struct {
	Existed           bool
	NewlyReconcilable bool
	IngestSeq         int64
}

func shouldTrackIngestSeq(m *Message) bool {
	if m == nil {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(m.MessageID), "tmp_") {
		return true
	}
	if !m.IsFromMe {
		return false
	}
	plat := strings.TrimSpace(m.SourcePlatform)
	return plat == "" || plat == "sms"
}

// StoreMessageAndMaybeUnarchive atomically upserts m, updates the FTS index,
// optionally advances conversation recency when m carries content, and—when
// allowUnarchive is true and the stored message transitions from absent or
// contentless to content-bearing (without matching ignoreExistingID)—moves
// an archived conversation (keep_archived == 0) back to Recent (TabInbox).
type sqlQuerier interface {
	sqlRowQuerier
	Query(query string, args ...any) (*sql.Rows, error)
}

// StoreTx exposes store operations within a single SQLite transaction so
// multi-step message and conversation updates commit atomically.
type StoreTx struct {
	s  *Store
	tx *sql.Tx
}

// InTx runs fn within a single database transaction, rolling back on error or
// panic and committing otherwise.
func (s *Store) InTx(fn func(*StoreTx) error) error {
	if fn == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&StoreTx{s: s, tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

func (t *StoreTx) FindConversation(id string) (*Conversation, error) {
	return getConversationTx(t.tx, id)
}

func (t *StoreTx) UpsertConversation(c *Conversation) error {
	return upsertConversationTx(t.tx, c)
}

func (t *StoreTx) GetMessageByID(messageID string) (*Message, error) {
	return getMessageByIDWith(t.tx, messageID)
}

func (t *StoreTx) GetMessagesByConversation(conversationID string, limit int) ([]*Message, error) {
	return getMessagesByConversationWith(t.tx, conversationID, limit)
}

func (t *StoreTx) GetMessagesByConversationAtTimestamp(conversationID string, timestampMS int64, limit int) ([]*Message, error) {
	return getMessagesByConversationAtTimestampWith(t.tx, conversationID, timestampMS, limit)
}

func (t *StoreTx) FindUnresolvedWhatsAppPlaceholderAliasForMessage(m *Message) (*Message, error) {
	if m == nil {
		return nil, nil
	}
	return findUnresolvedWhatsAppPlaceholderAliasWith(t.tx, m.ConversationID, m.TimestampMS, m.Body, m.SourceID, true, m.IsFromMe, m.SenderNumber)
}

func (t *StoreTx) DeleteMessageByID(messageID string) error {
	_, err := t.s.deleteMessages(t.tx, `message_id = ?`, messageID)
	return err
}

func (t *StoreTx) UpsertMessage(m *Message) error {
	return t.s.upsertMessageAndIndexTx(t.tx, m)
}

func (t *StoreTx) UnarchiveConversation(id string) (bool, error) {
	return unarchiveConversationResultWith(t.tx, id)
}

func (t *StoreTx) UpdateMessageReactions(messageID, reactions string) error {
	return updateMessageReactionsWith(t.tx, messageID, reactions)
}

func (t *StoreTx) StoreMessageAndMaybeUnarchive(m *Message, allowUnarchive, advanceRecency bool, ignoreExistingID string) (bool, error) {
	return storeMessageAtomicTx(t.s, t.tx, m, MessageStoreOptions{
		AllowUnarchive:   allowUnarchive,
		AdvanceRecency:   advanceRecency,
		IgnoreExistingID: ignoreExistingID,
	})
}

// StoreMessageWithOptions atomically persists m inside t using opts.
func (t *StoreTx) StoreMessageWithOptions(m *Message, opts MessageStoreOptions) (bool, error) {
	return storeMessageAtomicTx(t.s, t.tx, m, opts)
}

// StoreMessageWithOptions atomically persists m using opts in one transaction.
func (s *Store) StoreMessageWithOptions(m *Message, opts MessageStoreOptions) (bool, error) {
	if m == nil {
		return false, nil
	}
	var unarchived bool
	err := s.InTx(func(t *StoreTx) error {
		var err error
		unarchived, err = storeMessageAtomicTx(s, t.tx, m, opts)
		return err
	})
	return unarchived, err
}

// It reports whether an archived conversation was unarchived.
func (s *Store) StoreMessageAndMaybeUnarchive(m *Message, allowUnarchive, advanceRecency bool, ignoreExistingID string) (bool, error) {
	return s.StoreMessageWithOptions(m, MessageStoreOptions{
		AllowUnarchive:   allowUnarchive,
		AdvanceRecency:   advanceRecency,
		IgnoreExistingID: ignoreExistingID,
	})
}

func effectiveTimestampUS(ms, us int64) int64 {
	if us > 0 {
		return us
	}
	return ms * 1000
}

func shouldUnarchiveOnMessageTx(tx *sql.Tx, m *Message, opts MessageStoreOptions, existingMsg *Message, extraIgnoreIDs ...string) (bool, error) {
	if m == nil {
		return false, nil
	}
	qualifyingIncoming := !opts.SkipQualifyingActivity && MessageHasQualifyingContent(m)
	allowUnarchive := opts.AllowUnarchive && !opts.SkipQualifyingActivity
	if !allowUnarchive || !qualifyingIncoming {
		return false, nil
	}
	hydratingPendingExisting := existingMsg != nil && !MessageHasQualifyingContent(existingMsg)
	if existingMsg != nil && !hydratingPendingExisting {
		return false, nil
	}
	if m.IsFromMe {
		for _, id := range append([]string{opts.IgnoreExistingID}, extraIgnoreIDs...) {
			id = strings.TrimSpace(id)
			if id == "" || id == m.MessageID {
				continue
			}
			tmpMsg, err := getMessageByIDWith(tx, id)
			if err != nil {
				return false, err
			}
			if tmpMsg != nil {
				return false, nil
			}
		}
	}
	conv, err := getConversationTx(tx, m.ConversationID)
	if err != nil {
		return false, err
	}
	if conv == nil ||
		conv.Tab != TabArchive ||
		conv.KeepArchived ||
		conv.RestrictedFolder ||
		strings.EqualFold(strings.TrimSpace(conv.NotificationMode), NotificationModeMuted) {
		return false, nil
	}
	msgUS := effectiveTimestampUS(m.TimestampMS, m.TimestampUS)
	baselineUS := max(conv.ArchivedUS, conv.ArchivedTS*1000, conv.QualifyingActivityUS, conv.QualifyingActivityTS*1000)
	convLastUS := max(conv.LastMessageUS, conv.LastMessageTS*1000)
	// When pre-upgrade archived_us backfill rounded up to *1000+999,
	// a distinct ms-only live message (TimestampUS == 0) in that
	// millisecond shares the baseline millisecond and should run the
	// equal-timestamp tie guard rather than falling below baselineUS.
	msTieWithoutUS := m.TimestampUS <= 0 && m.TimestampMS > 0 && baselineUS > 0 && baselineUS/1000 == m.TimestampMS
	switch {
	case baselineUS == 0:
		return msgUS >= convLastUS, nil
	case msgUS > baselineUS:
		return true, nil
	case msgUS == baselineUS || msTieWithoutUS:
		if hydratingPendingExisting {
			return true, nil
		}
		if !opts.DisallowSameTSUnarchive &&
			(opts.MaxTieArchivedWallTS == 0 ||
				(conv.ArchivedWallTS < opts.MaxTieArchivedWallTS &&
					(conv.ArchivedWallTS == 0 || conv.QualifyingActivityUS < baselineUS))) {
			return hasOtherQualifyingStoredMessageAtTx(tx, m.ConversationID, m.TimestampMS, msgUS, m.MessageID, opts.IgnoreExistingID, msTieWithoutUS)
		}
	}
	return false, nil
}

func recordQualifyingActivityTx(tx *sql.Tx, m *Message, opts MessageStoreOptions) error {
	if m == nil {
		return nil
	}
	qualifyingIncoming := !opts.SkipQualifyingActivity && MessageHasQualifyingContent(m)
	allowUnarchive := opts.AllowUnarchive && !opts.SkipQualifyingActivity
	msgUS := effectiveTimestampUS(m.TimestampMS, m.TimestampUS)
	if (opts.AdvanceRecency || allowUnarchive) && qualifyingIncoming && msgUS > 0 {
		if _, err := tx.Exec(
			`UPDATE conversations SET qualifying_activity_ts = CASE WHEN qualifying_activity_ts < ? THEN ? ELSE qualifying_activity_ts END, qualifying_activity_us = CASE WHEN qualifying_activity_us < ? THEN ? ELSE qualifying_activity_us END WHERE conversation_id = ?`,
			m.TimestampMS, m.TimestampMS, msgUS, msgUS, m.ConversationID,
		); err != nil {
			return err
		}
	}
	return nil
}

func storeMessageAtomicTx(s *Store, tx *sql.Tx, m *Message, opts MessageStoreOptions) (bool, error) {
	if m == nil {
		return false, nil
	}

	qualifyingIncoming := !opts.SkipQualifyingActivity && MessageHasQualifyingContent(m)
	allowUnarchive := opts.AllowUnarchive && !opts.SkipQualifyingActivity
	msgUS := effectiveTimestampUS(m.TimestampMS, m.TimestampUS)
	shouldUnarchive := false
	if allowUnarchive && qualifyingIncoming {
		existingMsg, err := getMessageByIDWith(tx, m.MessageID)
		if err != nil {
			return false, err
		}
		shouldUnarchive, err = shouldUnarchiveOnMessageTx(tx, m, opts, existingMsg)
		if err != nil {
			return false, err
		}
	}

	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return false, err
	}
	if opts.AdvanceRecency && MessageHasContent(m) {
		if err := bumpConversationTimestampUSWith(tx, m.ConversationID, m.TimestampMS, msgUS); err != nil {
			return false, err
		}
	}
	if err := recordQualifyingActivityTx(tx, m, opts); err != nil {
		return false, err
	}
	unarchived := false
	if shouldUnarchive {
		var err error
		unarchived, err = unarchiveConversationResultWith(tx, m.ConversationID)
		if err != nil {
			return false, err
		}
	}
	return unarchived, nil
}

func hasOtherQualifyingStoredMessageAtTx(q sqlQuerier, conversationID string, timestampMS, targetUS int64, excludeID, ignoreID string, matchMillisecond bool) (bool, error) {
	rows, err := q.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ? AND timestamp_ms = ? AND message_id <> ?
		ORDER BY message_id ASC
	`, conversationID, timestampMS, excludeID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	msgs, err := scanMessages(rows)
	if err != nil {
		return false, err
	}
	ignoreID = strings.TrimSpace(ignoreID)
	for _, msg := range msgs {
		if ignoreID != "" && msg.MessageID == ignoreID {
			continue
		}
		if !matchMillisecond && effectiveTimestampUS(msg.TimestampMS, msg.TimestampUS) != targetUS {
			continue
		}
		if MessageHasQualifyingContent(msg) {
			return true, nil
		}
	}
	return false, nil
}

// upsertMessageAndIndexTx stores m and brings the search index in line with
// the body that ends up stored.
func (s *Store) upsertMessageAndIndexTx(tx *sql.Tx, m *Message) error {
	_, err := s.upsertMessageAndIndexCoreTx(tx, m, 0, false)
	return err
}

func (s *Store) upsertMessageAndIndexStateTx(tx *sql.Tx, m *Message, fixedIngestSeq int64) (messageUpsertState, error) {
	return s.upsertMessageAndIndexCoreTx(tx, m, fixedIngestSeq, fixedIngestSeq > 0 || shouldTrackIngestSeq(m))
}

func (s *Store) upsertMessageAndIndexCoreTx(tx *sql.Tx, m *Message, fixedIngestSeq int64, wantState bool) (messageUpsertState, error) {
	var (
		beforeBody, beforeMime, beforeStatus string
		beforeExisted                        bool
		afterBody, afterMime, afterStatus    string
		ingestSeq                            int64
	)
	if wantState {
		var err error
		_, beforeBody, beforeMime, beforeStatus, _, beforeExisted, err = storedMessageStateAndRowIDTx(tx, m.MessageID)
		if err != nil {
			return messageUpsertState{}, err
		}
	}
	if err := s.withSearchIndexSyncTx(tx, m.MessageID, func(existed bool) (bool, error) {
		beforeExisted = existed
		// Record ingest_seq only at first storage for tracked Google-outgoing
		// (or explicitly restored) rows; a pre-existing row stored without
		// outgoing attribution keeps ingest_seq=0 so later updates stay
		// unknown-order and cannot match subsequent dispatches heuristically.
		if !existed && (fixedIngestSeq > 0 || shouldTrackIngestSeq(m)) {
			insertSeq := fixedIngestSeq
			if insertSeq <= 0 {
				var err error
				insertSeq, err = allocSequenceTx(tx, sequenceMessageIngest)
				if err != nil {
					return false, err
				}
			}
			if _, err := tx.Exec(`
				INSERT INTO message_ingest_seq (message_id, ingest_seq)
				VALUES (?, ?)
				ON CONFLICT(message_id) DO UPDATE SET ingest_seq = excluded.ingest_seq
			`, m.MessageID, insertSeq); err != nil {
				return false, err
			}
		}
		if err := upsertMessageTx(tx, m); err != nil {
			return false, err
		}
		if wantState {
			var err error
			_, afterBody, afterMime, afterStatus, ingestSeq, _, err = storedMessageStateAndRowIDTx(tx, m.MessageID)
			if err != nil {
				return false, err
			}
		}
		return true, nil
	}); err != nil {
		return messageUpsertState{}, err
	}
	if !wantState {
		return messageUpsertState{Existed: beforeExisted}, nil
	}
	beforeReconcilable := beforeExisted && hasMatchableTmpContent(beforeBody, beforeMime) && isConfirmedGoogleOutgoingStatus(beforeStatus)
	afterReconcilable := hasMatchableTmpContent(afterBody, afterMime) && isConfirmedGoogleOutgoingStatus(afterStatus)
	return messageUpsertState{
		Existed:           beforeExisted,
		NewlyReconcilable: afterReconcilable && !beforeReconcilable,
		IngestSeq:         ingestSeq,
	}, nil
}

// withSearchIndexSyncTx executes mutate inside tx and syncs messages_fts_v2
// around the message body change when mutate reports that a write occurred.
func (s *Store) withSearchIndexSyncTx(tx *sql.Tx, messageID string, mutate func(existed bool) (bool, error)) error {
	wasClean := false
	if s.ftsEnabled {
		var err error
		wasClean, err = searchIndexClean(tx)
		if err != nil {
			return err
		}
	}
	beforeRowID, beforeBody, existed, err := storedMessageBodyAndRowIDTx(tx, messageID)
	if err != nil {
		return err
	}
	apply, err := mutate(existed)
	if err != nil || !apply {
		return err
	}
	afterRowID, afterBody, err := messageSearchBodyAndRowIDTx(tx, messageID)
	if err != nil {
		return err
	}
	if err := s.updateMessageSearchIndex(tx, messageID, existed, wasClean, beforeRowID, beforeBody, afterRowID, afterBody); err != nil {
		return err
	}
	if wasClean {
		if err := markSearchIndexCleanTx(tx); err != nil {
			return err
		}
	}
	return nil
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
		INSERT INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id, edited, timestamp_us, media_placeholder, literal_text, pending_outgoing_sync)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			conversation_id=excluded.conversation_id,
			sender_name=CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE messages.sender_name END,
			sender_number=CASE WHEN excluded.sender_number != '' THEN excluded.sender_number ELSE messages.sender_number END,
			body=CASE WHEN excluded.body != '' AND (messages.edited = 0 OR excluded.edited != 0) THEN excluded.body ELSE messages.body END,
			timestamp_ms=CASE WHEN excluded.timestamp_ms > 0 THEN excluded.timestamp_ms ELSE messages.timestamp_ms END,
			status=excluded.status,
			is_from_me=excluded.is_from_me,
			mentions_me=excluded.mentions_me,
			media_id=CASE WHEN excluded.media_id != '' THEN excluded.media_id ELSE messages.media_id END,
			mime_type=CASE WHEN excluded.mime_type != '' THEN excluded.mime_type ELSE messages.mime_type END,
			decryption_key=CASE WHEN excluded.decryption_key != '' THEN excluded.decryption_key ELSE messages.decryption_key END,
			reactions=CASE WHEN excluded.reactions != '' THEN excluded.reactions ELSE messages.reactions END,
			reply_to_id=CASE WHEN excluded.reply_to_id != '' THEN excluded.reply_to_id ELSE messages.reply_to_id END,
			source_platform=excluded.source_platform,
			source_id=CASE WHEN excluded.source_id != '' THEN excluded.source_id ELSE messages.source_id END,
			edited=CASE WHEN excluded.edited != 0 THEN 1 ELSE messages.edited END,
			timestamp_us=CASE WHEN excluded.timestamp_us > 0 THEN excluded.timestamp_us ELSE messages.timestamp_us END,
			media_placeholder=CASE WHEN excluded.media_id != '' THEN 0 ELSE excluded.media_placeholder END,
			literal_text=CASE WHEN excluded.media_id != '' THEN 0 ELSE excluded.literal_text END,
			pending_outgoing_sync=excluded.pending_outgoing_sync
	`, m.MessageID, m.ConversationID, m.SenderName, m.SenderNumber, m.Body, m.TimestampMS, m.Status, m.IsFromMe, m.MentionsMe, m.MediaID, m.MimeType, m.DecryptionKey, m.Reactions, m.ReplyToID, m.SourcePlatform, m.SourceID, m.Edited, m.TimestampUS, m.MediaPlaceholder, m.LiteralText, m.PendingOutgoingSync)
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
func updateMessageReactionsWith(exec sqlExecer, messageID, reactions string) error {
	_, err := exec.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, reactions, messageID)
	return err
}

func (s *Store) UpdateMessageReactions(messageID, reactions string) error {
	return updateMessageReactionsWith(s.db, messageID, reactions)
}

// EditMessage updates an existing message's body, marks it edited, and keeps
// the FTS index in sync.
func (s *Store) EditMessage(messageID, body string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.withSearchIndexSyncTx(tx, messageID, func(existed bool) (bool, error) {
		if !existed {
			return false, ErrMessageNotFound
		}
		if _, err := tx.Exec(`UPDATE messages SET body = ?, edited = 1 WHERE message_id = ?`, body, messageID); err != nil {
			return false, err
		}
		return true, nil
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// PlatformEditParams configures validation, transport dispatch, and store
// persistence for an outgoing platform message edit.
type PlatformEditParams struct {
	ConversationID        string
	TargetMessageID       string
	NewBody               string
	Platform              string
	EditWindow            time.Duration
	Now                   func() time.Time
	NonEditableSendStatus func(string) bool
	TargetNotFoundErr     error
	NotEditableErr        error
	WindowExpiredErr      error
	ResolveRemoteID       func(*Message) (string, bool)
	SendEdit              func(target *Message, remoteID, newBody string) error
	OnMessagesChange      func(string)
	OnConversationsChange func()
}

// EditPlatformMessage validates target ownership, editability, remote ID, and
// platform edit window, dispatches SendEdit, persists the edited body, and fires
// UI change callbacks.
func (s *Store) EditPlatformMessage(params PlatformEditParams) (*Message, error) {
	targetMessageID := strings.TrimSpace(params.TargetMessageID)
	newBody := strings.TrimSpace(params.NewBody)
	if targetMessageID == "" || newBody == "" {
		return nil, errors.New("message_id and body are required")
	}
	if s == nil {
		return nil, fmt.Errorf("%s store is unavailable", params.Platform)
	}

	target, err := s.GetMessageByID(targetMessageID)
	if err != nil {
		return nil, fmt.Errorf("load %s edit target: %w", params.Platform, err)
	}
	prefix := params.Platform + ":"
	if target == nil && !strings.HasPrefix(targetMessageID, prefix) {
		target, err = s.GetMessageByID(prefix + targetMessageID)
		if err != nil {
			return nil, fmt.Errorf("load %s edit target: %w", params.Platform, err)
		}
	}
	if target == nil || target.SourcePlatform != params.Platform {
		return nil, params.TargetNotFoundErr
	}
	if conversationID := strings.TrimSpace(params.ConversationID); conversationID != "" && target.ConversationID != conversationID {
		return nil, params.TargetNotFoundErr
	}
	nonEditableStatus := params.NonEditableSendStatus != nil && params.NonEditableSendStatus(target.Status)
	if !target.IsFromMe || target.MediaID != "" || target.MimeType != "" || nonEditableStatus {
		return nil, params.NotEditableErr
	}
	remoteID, ok := params.ResolveRemoteID(target)
	if !ok || strings.TrimSpace(remoteID) == "" {
		return nil, params.NotEditableErr
	}
	nowFn := params.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if target.TimestampMS <= 0 || nowFn().Sub(time.UnixMilli(target.TimestampMS)) > params.EditWindow {
		return nil, params.WindowExpiredErr
	}

	if err := params.SendEdit(target, remoteID, newBody); err != nil {
		return nil, err
	}
	if err := s.EditMessage(target.MessageID, newBody); err != nil {
		return nil, fmt.Errorf("store %s edit: %w", params.Platform, err)
	}
	target.Body = newBody
	target.Edited = true
	if params.OnMessagesChange != nil {
		params.OnMessagesChange(target.ConversationID)
	}
	if params.OnConversationsChange != nil {
		params.OnConversationsChange()
	}
	return target, nil
}

func (s *Store) RecordOutgoingMessage(m *Message, deleteDraftID string) error {
	_, err := s.RecordOutgoingMessageForWireTmpID(m, "", deleteDraftID)
	return err
}

// RecordOutgoingMessageForWireTmpID persists m (or skips inserting a stale
// OUTGOING_SENDING placeholder if its canonical Google echo already arrived out
// of order — either reconciled under wireTmpID/local_message_id or matching as
// an unclaimed post-dispatch canonical echo) and returns the effective
// message_id.
func (s *Store) RecordOutgoingMessageForWireTmpID(m *Message, wireTmpID, deleteDraftID string) (string, error) {
	if m == nil {
		return "", errors.New("record outgoing message: nil message")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	wireTmpID = strings.TrimSpace(wireTmpID)
	sendWallTS, err := lookupAliasReservationTS(tx, wireTmpID, m.MessageID)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(m.Status, "OUTGOING_FAILED") {
		echoedID, resolved, rerr := s.resolveOutOfOrderGoogleEchoTx(tx, m, wireTmpID)
		if rerr != nil {
			return "", rerr
		}
		if resolved {
			if m.MessageID != "" {
				if _, err := s.deleteMessages(tx, `message_id = ? AND conversation_id = ?`, m.MessageID, m.ConversationID); err != nil {
					return "", err
				}
			}
			unarchive, uerr := computeLegacyOutgoingUnarchiveTx(tx, m, sendWallTS, echoedID)
			if uerr != nil {
				return "", uerr
			}
			if _, err := applyOutgoingConversationActivityTx(tx, m, unarchive); err != nil {
				return "", err
			}
			if deleteDraftID != "" {
				if _, err := tx.Exec(`DELETE FROM drafts WHERE draft_id = ?`, deleteDraftID); err != nil {
					return "", err
				}
			}
			if err := tx.Commit(); err != nil {
				return "", err
			}
			return echoedID, nil
		}
	}

	outgoing := m
	if strings.EqualFold(strings.TrimSpace(m.SourcePlatform), "signal") && strings.HasPrefix(m.MessageID, "signal:local:") {
		copied := *m
		copied.PendingOutgoingSync = true
		outgoing = &copied
	}
	unarchive, err := computeLegacyOutgoingUnarchiveTx(tx, outgoing, sendWallTS, "")
	if err != nil {
		return "", err
	}
	if err := s.recordOutgoingMessageTx(tx, outgoing, deleteDraftID, unarchive); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return m.MessageID, nil
}

// RecordProjectedOutgoingMessage projects a confirmed v2 outbox message into
// the legacy store. It records outboxID so startup/window replays within the
// projector lookback never re-unarchive a conversation after the user archives it.
func (s *Store) RecordProjectedOutgoingMessage(m *Message, outboxID string, allowUnarchive bool) error {
	return s.RecordProjectedOutgoingMessageAt(m, outboxID, 0, allowUnarchive)
}

// RecordProjectedOutgoingMessageAt projects a confirmed v2 outbox message into
// the legacy store while comparing the send's creation/schedule host timestamp
// sendWallTS (when positive) against conv.ArchivedWallTS so archiving after a
// send was created or scheduled suppresses unarchive even before prior messages
// projected.
func (s *Store) RecordProjectedOutgoingMessageAt(m *Message, outboxID string, sendWallTS int64, allowUnarchive bool) error {
	if m == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	unarchive, err := computeProjectedOutgoingUnarchiveTx(tx, m, outboxID, sendWallTS, allowUnarchive, m.MessageID)
	if err != nil {
		return err
	}

	if err := s.recordOutgoingMessageTx(tx, m, "", unarchive); err != nil {
		return err
	}
	return tx.Commit()
}

func computeProjectedOutgoingUnarchiveTx(tx *sql.Tx, m *Message, outboxID string, sendWallTS int64, allowUnarchive bool, candidateIDs ...string) (bool, error) {
	return computeProjectedOutgoingUnarchiveForModeTx(tx, m, outboxID, sendWallTS, allowUnarchive, false, candidateIDs...)
}

func computeProjectedOutgoingUnarchiveForModeTx(tx *sql.Tx, m *Message, outboxID string, sendWallTS int64, allowUnarchive, hasStoredEcho bool, candidateIDs ...string) (bool, error) {
	firstProjection := true
	if trimmedID := strings.TrimSpace(outboxID); trimmedID != "" {
		res, err := tx.Exec(`INSERT OR IGNORE INTO v2_projected_outbox (outbox_id) VALUES (?)`, trimmedID)
		if err != nil {
			return false, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		firstProjection = affected > 0
	}
	if !allowUnarchive || !firstProjection || strings.HasPrefix(strings.TrimSpace(m.Status), "OUTGOING_FAILED") {
		return false, nil
	}
	for _, id := range candidateIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		var existingConvID string
		err := tx.QueryRow(`SELECT conversation_id FROM messages WHERE message_id = ?`, id).Scan(&existingConvID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err == nil && existingConvID == m.ConversationID {
			return false, nil
		}
	}
	conv, err := getConversationTx(tx, m.ConversationID)
	if err != nil {
		return false, err
	}
	if conv == nil {
		return true, nil
	}
	msgUS := effectiveTimestampUS(m.TimestampMS, m.TimestampUS)
	archivedUS := max(conv.ArchivedUS, conv.ArchivedTS*1000)
	qualifyingUS := max(conv.QualifyingActivityUS, conv.QualifyingActivityTS*1000)
	beforeBaseline := msgUS < archivedUS || msgUS < qualifyingUS
	if m.TimestampUS <= 0 && m.TimestampMS > 0 {
		beforeBaseline = m.TimestampMS < archivedUS/1000 || m.TimestampMS < qualifyingUS/1000
	}
	folderLockedBySendWall := lockedByFolderLockWall(conv, sendWallTS)
	if hasStoredEcho {
		folderLockedBySendWall = conv.FolderLockWallTS > 0 && sendWallTS > 0 && (conv.KeepArchived || conv.RestrictedFolder) && sendWallTS <= conv.FolderLockWallTS
	}
	if m.TimestampMS < conv.LastMessageTS ||
		beforeBaseline ||
		lockedByFolderLock(conv, m.TimestampMS, m.TimestampUS) ||
		folderLockedBySendWall ||
		(sendWallTS > 0 && conv.ArchivedWallTS > 0 && sendWallTS <= conv.ArchivedWallTS) {
		return false, nil
	}
	return true, nil
}

func lookupAliasReservationTS(tx *sql.Tx, wireTmpID, localMessageID string) (int64, error) {
	var createdAt int64
	if wireTmpID != "" {
		err := tx.QueryRow(`SELECT created_at FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireTmpID).Scan(&createdAt)
		if err == nil {
			return createdAt, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	if localID := strings.TrimSpace(localMessageID); localID != "" {
		err := tx.QueryRow(`
			SELECT created_at
			FROM outgoing_tmp_aliases
			WHERE local_message_id = ?
			ORDER BY created_at DESC, rowid DESC
			LIMIT 1
		`, localID).Scan(&createdAt)
		if err == nil {
			return createdAt, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	return 0, nil
}

func computeLegacyOutgoingUnarchiveTx(tx *sql.Tx, m *Message, sendWallTS int64, storedEchoID string) (bool, error) {
	if m == nil || strings.HasPrefix(strings.TrimSpace(m.Status), "OUTGOING_FAILED") {
		return false, nil
	}
	if storedEchoID != "" {
		suppress, err := shouldSuppressUnarchiveForStoredEchoTx(tx, m, storedEchoID)
		if err != nil {
			return false, err
		}
		if suppress {
			return false, nil
		}
	}
	conv, err := getConversationTx(tx, m.ConversationID)
	if err != nil {
		return false, err
	}
	if conv == nil {
		return true, nil
	}
	if conv.RestrictedFolder {
		return false, nil
	}
	if sendWallTS > 0 {
		if conv.ArchivedWallTS > 0 && sendWallTS <= conv.ArchivedWallTS {
			return false, nil
		}
		if storedEchoID != "" {
			if conv.FolderLockWallTS > 0 {
				if (conv.KeepArchived || conv.RestrictedFolder) && sendWallTS <= conv.FolderLockWallTS {
					return false, nil
				}
			} else if lockedByFolderLock(conv, sendWallTS, 0) {
				return false, nil
			}
		} else if lockedByFolderLockWall(conv, sendWallTS) {
			return false, nil
		}
	}
	if storedEchoID == "" && lockedByFolderLock(conv, m.TimestampMS, m.TimestampUS) {
		return false, nil
	}
	return true, nil
}

func lockedByFolderLock(conv *Conversation, tsMS, tsUS int64) bool {
	if conv == nil || (!conv.KeepArchived && !conv.RestrictedFolder) || conv.FolderLockUS <= 0 {
		return false
	}
	if tsUS <= 0 && tsMS > 0 {
		return tsMS <= conv.FolderLockUS/1000
	}
	return effectiveTimestampUS(tsMS, tsUS) <= conv.FolderLockUS
}

func lockedByFolderLockWall(conv *Conversation, sendWallTS int64) bool {
	if conv == nil || (!conv.KeepArchived && !conv.RestrictedFolder) || sendWallTS <= 0 {
		return false
	}
	if conv.FolderLockWallTS > 0 && sendWallTS <= conv.FolderLockWallTS {
		return true
	}
	return lockedByFolderLock(conv, sendWallTS, 0)
}

func applyOutgoingConversationActivityTx(tx *sql.Tx, m *Message, unarchive bool) (bool, error) {
	if m == nil {
		return false, nil
	}
	msgUS := effectiveTimestampUS(m.TimestampMS, m.TimestampUS)
	if unarchive {
		var folderChanged bool
		if err := tx.QueryRow(
			`SELECT EXISTS(
				SELECT 1 FROM conversations
				WHERE conversation_id = ?
				  AND restricted_folder = 0
				  AND (tab = ? OR (tab IN (?, ?) AND (keep_archived != 0 OR folder_lock_us != 0 OR folder_lock_wall_ts != 0)))
			)`,
			m.ConversationID, TabArchive, TabArchive, TabInbox,
		).Scan(&folderChanged); err != nil {
			return false, err
		}
		_, err := tx.Exec(
			`UPDATE conversations
			 SET last_message_ts = CASE WHEN last_message_ts < ? THEN ? ELSE last_message_ts END,
			     last_message_us = CASE WHEN last_message_us < ? THEN ? ELSE last_message_us END,
			     qualifying_activity_ts = CASE WHEN qualifying_activity_ts < ? THEN ? ELSE qualifying_activity_ts END,
			     qualifying_activity_us = CASE WHEN qualifying_activity_us < ? THEN ? ELSE qualifying_activity_us END,
			     tab = CASE WHEN tab = ? AND restricted_folder = 0 THEN ? ELSE tab END,
			     keep_archived = CASE WHEN restricted_folder = 0 AND tab IN (?, ?) THEN 0 ELSE keep_archived END,
			     folder_lock_us = CASE WHEN restricted_folder = 0 AND tab IN (?, ?) THEN 0 ELSE folder_lock_us END,
			     folder_lock_wall_ts = CASE WHEN restricted_folder = 0 AND tab IN (?, ?) THEN 0 ELSE folder_lock_wall_ts END
			 WHERE conversation_id = ?`,
			m.TimestampMS, m.TimestampMS, msgUS, msgUS, m.TimestampMS, m.TimestampMS, msgUS, msgUS, TabArchive, TabInbox, TabArchive, TabInbox, TabArchive, TabInbox, TabArchive, TabInbox, m.ConversationID,
		)
		return folderChanged && err == nil, err
	}
	_, err := tx.Exec(
		`UPDATE conversations
		 SET last_message_ts = CASE WHEN last_message_ts < ? THEN ? ELSE last_message_ts END,
		     last_message_us = CASE WHEN last_message_us < ? THEN ? ELSE last_message_us END,
		     qualifying_activity_ts = CASE WHEN qualifying_activity_ts < ? THEN ? ELSE qualifying_activity_ts END,
		     qualifying_activity_us = CASE WHEN qualifying_activity_us < ? THEN ? ELSE qualifying_activity_us END
		 WHERE conversation_id = ?`,
		m.TimestampMS, m.TimestampMS, msgUS, msgUS, m.TimestampMS, m.TimestampMS, msgUS, msgUS, m.ConversationID,
	)
	return false, err
}

func (s *Store) recordOutgoingMessageTx(tx *sql.Tx, m *Message, deleteDraftID string, unarchive bool) error {
	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return err
	}
	if _, err := applyOutgoingConversationActivityTx(tx, m, unarchive); err != nil {
		return err
	}
	if deleteDraftID != "" {
		if _, err := tx.Exec(`DELETE FROM drafts WHERE draft_id = ?`, deleteDraftID); err != nil {
			return err
		}
	}
	return nil
}

func messageSearchBodyAndRowIDTx(tx *sql.Tx, messageID string) (int64, string, error) {
	var rowID int64
	var body string
	if err := tx.QueryRow(`SELECT rowid, body FROM messages WHERE message_id = ?`, messageID).Scan(&rowID, &body); err != nil {
		return 0, "", err
	}
	return rowID, body, nil
}

// storedMessageBodyAndRowIDTx returns the rowid and body stored for messageID
// and whether a row exists for it.
func storedMessageBodyAndRowIDTx(tx *sql.Tx, messageID string) (int64, string, bool, error) {
	rowID, body, err := messageSearchBodyAndRowIDTx(tx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return rowID, body, true, nil
}

func storedMessageStateAndRowIDTx(tx *sql.Tx, messageID string) (rowID int64, body, mime, status string, ingestSeq int64, existed bool, err error) {
	err = tx.QueryRow(`
		SELECT m.rowid, m.body, m.mime_type, m.status, COALESCE(s.ingest_seq, 0)
		FROM messages m
		LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
		WHERE m.message_id = ?
	`, messageID).Scan(&rowID, &body, &mime, &status, &ingestSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", "", 0, false, nil
	}
	if err != nil {
		return 0, "", "", "", 0, false, err
	}
	return rowID, body, mime, status, ingestSeq, true, nil
}

func storedMessageStateTx(tx *sql.Tx, messageID string) (body, mime, status string, ingestSeq int64, existed bool, err error) {
	_, body, mime, status, ingestSeq, existed, err = storedMessageStateAndRowIDTx(tx, messageID)
	return body, mime, status, ingestSeq, existed, err
}

func (s *Store) GetMessagesByConversation(conversationID string, limit int) ([]*Message, error) {
	return getMessagesByConversationWith(s.db, conversationID, limit)
}

func getMessagesByConversationWith(q sqlQuerier, conversationID string, limit int) ([]*Message, error) {
	rows, err := q.Query(`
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

type sqlRowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func getMessageByIDWith(q sqlRowQuerier, messageID string) (*Message, error) {
	row := q.QueryRow(`
		SELECT `+messageColumns+`
		FROM messages WHERE message_id = ?
	`, messageID)
	m := &Message{}
	err := row.Scan(messageScanDest(m)...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return m, nil
}

func (s *Store) GetMessageByID(messageID string) (*Message, error) {
	return getMessageByIDWith(s.db, messageID)
}

func (s *Store) GetMessagesByConversationAtTimestamp(conversationID string, timestampMS int64, limit int) ([]*Message, error) {
	return getMessagesByConversationAtTimestampWith(s.db, conversationID, timestampMS, limit)
}

func getMessagesByConversationAtTimestampWith(q sqlQuerier, conversationID string, timestampMS int64, limit int) ([]*Message, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := q.Query(`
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

// IsWhatsAppPlaceholderBody reports whether body is one of WhatsApp live's
// synthetic unresolved media placeholder strings.
func IsWhatsAppPlaceholderBody(body string) bool {
	switch strings.TrimSpace(body) {
	case "[Photo]", "[Video]", "[Audio]", "[Voice note]", "[Sticker]", "[Document]", "[Media]", "[Attachment]":
		return true
	default:
		return false
	}
}

func normalizeWhatsAppPlaceholderSender(sender string) string {
	sender = strings.TrimSpace(sender)
	if sender == "" {
		return ""
	}
	if at := strings.IndexByte(sender, '@'); at >= 0 {
		sender = sender[:at]
	}
	if colon := strings.IndexByte(sender, ':'); colon >= 0 {
		sender = sender[:colon]
	}
	sender = strings.TrimSpace(sender)
	if sender == "" {
		return ""
	}
	var digits strings.Builder
	allPhoneChars := true
	for _, r := range sender {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == '+' || r == '-' || r == ' ' || r == '(' || r == ')' || r == '.':
		default:
			allPhoneChars = false
		}
	}
	if allPhoneChars && digits.Len() > 0 {
		return digits.String()
	}
	return strings.ToLower(sender)
}

func (s *Store) FindUnresolvedWhatsAppPlaceholderAlias(conversationID string, timestampMS int64, body, sourceID string) (*Message, error) {
	return findUnresolvedWhatsAppPlaceholderAliasWith(s.db, conversationID, timestampMS, body, sourceID, false, false, "")
}

func findUnresolvedWhatsAppPlaceholderAliasWith(q sqlQuerier, conversationID string, timestampMS int64, body, sourceID string, filterSender, isFromMe bool, senderNumber string) (*Message, error) {
	trimmedBody := strings.TrimSpace(body)
	if !IsWhatsAppPlaceholderBody(trimmedBody) {
		return nil, nil
	}
	normalizedSender := normalizeWhatsAppPlaceholderSender(senderNumber)
	if filterSender && !isFromMe && normalizedSender == "" {
		return nil, nil
	}

	query := `
		SELECT ` + messageColumns + `
		FROM messages
		WHERE source_platform = 'whatsapp'
			AND conversation_id = ?
			AND timestamp_ms = ?
			AND body = ?
			AND IFNULL(media_id, '') = ''
			AND IFNULL(source_id, '') <> ?
		ORDER BY media_placeholder DESC, message_id ASC
	`
	rows, err := q.Query(query, conversationID, timestampMS, trimmedBody, strings.TrimSpace(sourceID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	// Count main's full candidate set before applying reaction, literal,
	// marked, or sender filters so pre-upgrade unmarked multi-sender buckets
	// never narrow down to a single row and delete a real text message.
	totalMainCandidates := len(messages)
	matchesSender := func(candidate *Message) bool {
		if !filterSender {
			return true
		}
		if candidate.IsFromMe != isFromMe {
			return false
		}
		candidateSender := normalizeWhatsAppPlaceholderSender(candidate.SenderNumber)
		if !isFromMe {
			return candidateSender == normalizedSender
		}
		return normalizedSender == "" || candidateSender == "" || candidateSender == normalizedSender
	}
	isEligibleBase := func(candidate *Message) bool {
		return !candidate.LiteralText && strings.TrimSpace(candidate.Reactions) == ""
	}
	isEligibleUnmarked := func(candidate *Message) bool {
		return isEligibleBase(candidate) &&
			strings.TrimSpace(candidate.MimeType) == "" &&
			strings.TrimSpace(candidate.DecryptionKey) == "" &&
			strings.TrimSpace(candidate.Transcript) == ""
	}

	var markedMatchedAll []*Message
	var markedMatchedEligible []*Message
	for _, candidate := range messages {
		if candidate == nil || !candidate.MediaPlaceholder || !matchesSender(candidate) {
			continue
		}
		markedMatchedAll = append(markedMatchedAll, candidate)
		if isEligibleBase(candidate) {
			markedMatchedEligible = append(markedMatchedEligible, candidate)
		}
	}
	if len(markedMatchedAll) > 0 {
		if len(markedMatchedAll) == 1 && len(markedMatchedEligible) == 1 {
			return markedMatchedEligible[0], nil
		}
		return nil, nil
	}
	if totalMainCandidates != 1 {
		return nil, nil
	}
	candidate := messages[0]
	if candidate != nil && !candidate.MediaPlaceholder && matchesSender(candidate) && isEligibleUnmarked(candidate) {
		return candidate, nil
	}
	return nil, nil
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

func scanMessageRow(row interface {
	Scan(...any) error
}) (*Message, error) {
	m := &Message{}
	if err := row.Scan(&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber, &m.Body, &m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe, &m.MediaID, &m.MimeType, &m.DecryptionKey, &m.Reactions, &m.ReplyToID, &m.SourcePlatform, &m.SourceID, &m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel, &m.Edited, &m.TimestampUS, &m.MediaPlaceholder, &m.LiteralText, &m.PendingOutgoingSync); err != nil {
		return nil, err
	}
	return m, nil
}

func scanMessages(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]*Message, error) {
	var msgs []*Message
	for rows.Next() {
		m := &Message{}
		if err := rows.Scan(messageScanDest(m)...); err != nil {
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

// updateMessageSearchIndex brings the external-content search index in line
// with a message whose stored (rowid, body) went from (beforeRowID, before) to
// (afterRowID, after). When the index is already dirty (from a concurrent older
// writer), we skip incremental external-content updates on searchIndexTable
// while still scrubbing any changed body from legacy messages_fts best-effort.
func (s *Store) updateMessageSearchIndex(tx *sql.Tx, messageID string, existed, wasClean bool, beforeRowID int64, before string, afterRowID int64, after string) error {
	if !s.ftsEnabled || (existed && beforeRowID == afterRowID && before == after) {
		return nil
	}
	legacyOK := false
	if existed {
		legacyOK = scrubLegacyFTSMessageTx(tx, messageID)
		if legacyOK {
			_, _ = tx.Exec(`INSERT INTO messages_fts(message_id, body) VALUES (?, ?)`, messageID, after)
		}
	}
	if !wasClean {
		return nil
	}
	if existed {
		if _, err := tx.Exec(
			`INSERT INTO `+searchIndexTable+`(`+searchIndexTable+`, rowid, message_id, body) VALUES('delete', ?, ?, ?)`,
			beforeRowID, messageID, before,
		); err != nil {
			return err
		}
	}
	_, err := tx.Exec(
		`INSERT INTO `+searchIndexTable+`(rowid, message_id, body) VALUES (?, ?, ?)`,
		afterRowID, messageID, after,
	)
	return err
}

func (s *Store) deleteMessages(tx *sql.Tx, where string, args ...any) (sql.Result, error) {
	var hasIngestSeq bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM message_ingest_seq)`).Scan(&hasIngestSeq); err != nil {
		return nil, err
	}
	if hasIngestSeq {
		if _, err := tx.Exec(`DELETE FROM message_ingest_seq WHERE message_id IN (SELECT message_id FROM messages WHERE `+where+`)`, args...); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM signal_synced_messages WHERE message_id IN (SELECT message_id FROM messages WHERE `+where+`)`, args...); err != nil {
		return nil, err
	}
	wasClean := false
	if s.ftsEnabled {
		var err error
		wasClean, err = searchIndexClean(tx)
		if err != nil {
			return nil, err
		}
		if wasClean {
			if _, err := tx.Exec(
				`INSERT INTO `+searchIndexTable+`(`+searchIndexTable+`, rowid, message_id, body) SELECT 'delete', rowid, message_id, body FROM messages WHERE `+where,
				args...,
			); err != nil {
				return nil, err
			}
		}
		scrubLegacyFTSByWhereTx(tx, where, args...)
	}
	res, err := tx.Exec(`DELETE FROM messages WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	if wasClean {
		if err := markSearchIndexCleanTx(tx); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// RecordSignalSyncedMessage records an exact Signal transport timestamp mapping
// for messageID without mutating messages.source_id.
func (t *StoreTx) RecordSignalSyncedMessage(conversationID string, timestampMS int64, messageID string) error {
	if strings.TrimSpace(conversationID) == "" || timestampMS <= 0 || strings.TrimSpace(messageID) == "" {
		return nil
	}
	_, err := t.tx.Exec(
		`INSERT OR REPLACE INTO signal_synced_messages (conversation_id, timestamp_ms, message_id) VALUES (?, ?, ?)`,
		conversationID, timestampMS, messageID,
	)
	return err
}

// FindSignalSyncedTimestamp returns the transport timestamp recorded in
// signal_synced_messages for messageID in conversationID.
func (s *Store) FindSignalSyncedTimestamp(conversationID, messageID string) (int64, bool, error) {
	if strings.TrimSpace(conversationID) == "" || strings.TrimSpace(messageID) == "" {
		return 0, false, nil
	}
	var timestampMS int64
	err := s.db.QueryRow(
		`SELECT timestamp_ms FROM signal_synced_messages WHERE conversation_id = ? AND message_id = ? LIMIT 1`,
		conversationID, messageID,
	).Scan(&timestampMS)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return timestampMS, timestampMS > 0, nil
}

func (s *Store) FindSignalOutgoingExact(conversationID string, timestampMS int64, timestampID, exactLocalID, syncedSourceID, missingEditPrefix string) (*Message, error) {
	return findSignalOutgoingExactWith(s.db, conversationID, timestampMS, timestampID, exactLocalID, syncedSourceID, missingEditPrefix)
}

func (t *StoreTx) FindSignalOutgoingExact(conversationID string, timestampMS int64, timestampID, exactLocalID, syncedSourceID, missingEditPrefix string) (*Message, error) {
	return findSignalOutgoingExactWith(t.tx, conversationID, timestampMS, timestampID, exactLocalID, syncedSourceID, missingEditPrefix)
}

func findSignalOutgoingExactWith(q sqlQuerier, conversationID string, timestampMS int64, timestampID, exactLocalID, syncedSourceID, missingEditPrefix string) (*Message, error) {
	for _, candidateID := range []string{timestampID, exactLocalID} {
		if strings.TrimSpace(candidateID) == "" {
			continue
		}
		msg, err := getMessageByIDWith(q, candidateID)
		if err != nil {
			return nil, err
		}
		if msg != nil && msg.ConversationID == conversationID && msg.IsFromMe && msg.SourcePlatform == "signal" &&
			(missingEditPrefix == "" || !strings.HasPrefix(strings.TrimSpace(msg.SourceID), missingEditPrefix)) {
			return msg, nil
		}
	}
	if timestampMS > 0 {
		var syncedMessageID string
		err := q.QueryRow(`
			SELECT message_id FROM signal_synced_messages
			WHERE conversation_id = ? AND timestamp_ms = ?
		`, conversationID, timestampMS).Scan(&syncedMessageID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if syncedMessageID != "" {
			msg, err := getMessageByIDWith(q, syncedMessageID)
			if err != nil {
				return nil, err
			}
			if msg != nil && msg.ConversationID == conversationID && msg.IsFromMe && msg.SourcePlatform == "signal" &&
				(missingEditPrefix == "" || !strings.HasPrefix(strings.TrimSpace(msg.SourceID), missingEditPrefix)) {
				return msg, nil
			}
		}
	}
	if strings.TrimSpace(syncedSourceID) != "" {
		rows, err := q.Query(`
			SELECT `+messageColumns+`
			FROM messages
			WHERE source_platform = 'signal' AND source_id = ? AND conversation_id = ? AND is_from_me = 1
			LIMIT 1
		`, syncedSourceID, conversationID)
		if err != nil {
			return nil, err
		}
		msgs, scanErr := scanMessages(rows)
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		if len(msgs) > 0 && (missingEditPrefix == "" || !strings.HasPrefix(strings.TrimSpace(msgs[0].SourceID), missingEditPrefix)) {
			return msgs[0], nil
		}
	}
	if timestampMS > 0 {
		rows, err := q.Query(`
			SELECT `+messageColumns+`
			FROM messages
			WHERE conversation_id = ? AND source_platform = 'signal' AND is_from_me = 1 AND timestamp_ms = ?
				AND message_id NOT LIKE 'signal:local:%' AND IFNULL(source_id, '') NOT LIKE ?
			ORDER BY message_id ASC
			LIMIT 1
		`, conversationID, timestampMS, missingEditPrefix+"%")
		if err != nil {
			return nil, err
		}
		msgs, scanErr := scanMessages(rows)
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		if len(msgs) > 0 {
			return msgs[0], nil
		}
	}
	return nil, nil
}

func (s *Store) ListPendingSignalOutgoingMessages(conversationID string, minTS, maxTS int64, missingEditPrefix, syncedPrefix string) ([]*Message, error) {
	return listPendingSignalOutgoingMessagesWith(s.db, conversationID, minTS, maxTS, missingEditPrefix, syncedPrefix)
}

func (t *StoreTx) ListPendingSignalOutgoingMessages(conversationID string, minTS, maxTS int64, missingEditPrefix, syncedPrefix string) ([]*Message, error) {
	return listPendingSignalOutgoingMessagesWith(t.tx, conversationID, minTS, maxTS, missingEditPrefix, syncedPrefix)
}

func listPendingSignalOutgoingMessagesWith(q sqlQuerier, conversationID string, minTS, maxTS int64, missingEditPrefix, syncedPrefix string) ([]*Message, error) {
	rows, err := q.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ?
			AND source_platform = 'signal'
			AND is_from_me = 1
			AND pending_outgoing_sync = 1
			AND message_id LIKE 'signal:local:%'
			AND IFNULL(source_id, '') NOT LIKE ?
			AND IFNULL(source_id, '') NOT LIKE ?
			AND timestamp_ms BETWEEN ? AND ?
		ORDER BY timestamp_ms DESC, message_id DESC
	`, conversationID, missingEditPrefix+"%", syncedPrefix+"%", minTS, maxTS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}
