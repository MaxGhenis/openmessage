package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// messageColumns is the canonical column list for SELECT queries on messages.
const messageColumns = `message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id, transcript, transcribed_at, transcript_model, edited`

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

func (s *Store) SetSignalOutgoingObserver(fn func(*Message)) {
	s.signalOutgoingMu.Lock()
	s.signalOutgoingObserver = fn
	s.signalOutgoingMu.Unlock()
}

func (s *Store) notifySignalOutgoing(m *Message) {
	if s == nil || m == nil || m.SourcePlatform != "signal" || !m.IsFromMe {
		return
	}
	s.signalOutgoingMu.RLock()
	fn := s.signalOutgoingObserver
	s.signalOutgoingMu.RUnlock()
	if fn == nil {
		return
	}
	copied := *m
	fn(&copied)
}

func (s *Store) UpsertMessage(m *Message) error {
	if m == nil {
		return errors.New("upsert message: nil message")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	copied := *m
	if err := s.upsertMessageAndIndexTx(tx, &copied); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notifySignalOutgoing(&copied)
	return nil
}

// PromoteSignalLocalMessage atomically promotes a reconciled Signal local row
// (for example "signal:local:...") to its canonical "signal:<ts>" ID and
// numeric source_id without ever leaving a "signal:local:..." row holding a
// bare numeric source_id. If another conversation already owns the canonical
// message_id or (source_platform, source_id), oldMessageID stays local-keyed.
func (s *Store) PromoteSignalLocalMessage(oldMessageID string, next *Message) (*Message, error) {
	if next == nil {
		return nil, nil
	}
	promoted := *next
	if strings.TrimSpace(promoted.SourcePlatform) == "" {
		promoted.SourcePlatform = "signal"
	}
	oldMessageID = strings.TrimSpace(oldMessageID)
	if oldMessageID == "" || oldMessageID == promoted.MessageID {
		if err := s.UpsertMessage(&promoted); err != nil {
			return nil, err
		}
		return &promoted, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	promotedPtr, err := s.promoteSignalLocalMessageTx(tx, oldMessageID, &promoted)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.notifySignalOutgoing(promotedPtr)
	return promotedPtr, nil
}

type signalRowMeta struct {
	convID          string
	status          string
	reactions       string
	replyTo         string
	mediaID         string
	mimeType        string
	decKey          string
	body            string
	senderName      string
	senderNum       string
	transcript      string
	transcribedAt   int64
	transcriptModel string
	edited          bool
	ok              bool
}

func (s *Store) promoteSignalLocalMessageTx(tx *sql.Tx, oldMessageID string, next *Message) (*Message, error) {
	promoted := *next
	if strings.TrimSpace(promoted.SourcePlatform) == "" {
		promoted.SourcePlatform = "signal"
	}

	lookupMeta := func(id string) (signalRowMeta, error) {
		var meta signalRowMeta
		err := tx.QueryRow(`
			SELECT conversation_id, status, reactions, reply_to_id, media_id, mime_type, decryption_key, body, sender_name, sender_number, transcript, transcribed_at, transcript_model, edited
			FROM messages
			WHERE message_id = ?
		`, id).Scan(
			&meta.convID, &meta.status, &meta.reactions, &meta.replyTo,
			&meta.mediaID, &meta.mimeType, &meta.decKey, &meta.body,
			&meta.senderName, &meta.senderNum,
			&meta.transcript, &meta.transcribedAt, &meta.transcriptModel, &meta.edited,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return signalRowMeta{}, nil
		}
		if err != nil {
			return signalRowMeta{}, err
		}
		meta.ok = true
		return meta, nil
	}

	oldMeta, err := lookupMeta(oldMessageID)
	if err != nil {
		return nil, err
	}
	canonMeta, err := lookupMeta(promoted.MessageID)
	if err != nil {
		return nil, err
	}

	sourceCollision := false
	if promoted.SourceID != "" {
		var ownerID, ownerConvID string
		err := tx.QueryRow(`
			SELECT message_id, conversation_id
			FROM messages
			WHERE source_platform = ? AND source_id = ? AND source_id != ''
			LIMIT 1
		`, promoted.SourcePlatform, promoted.SourceID).Scan(&ownerID, &ownerConvID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && ownerConvID != promoted.ConversationID {
			sourceCollision = true
		}
	}
	if (canonMeta.ok && canonMeta.convID != promoted.ConversationID) || sourceCollision {
		promoted.MessageID = oldMessageID
		promoted.SourceID = strings.TrimPrefix(oldMessageID, "signal:")
		if _, err := s.upsertMessageAndIndexCoreTx(tx, &promoted, 0, false); err != nil {
			return nil, err
		}
		return &promoted, nil
	}

	for _, meta := range []signalRowMeta{oldMeta, canonMeta} {
		if !meta.ok {
			continue
		}
		if ShouldUpgradeSignalStatus(promoted.Status, meta.status) {
			promoted.Status = meta.status
		}
		if promoted.Reactions == "" {
			promoted.Reactions = meta.reactions
		}
		if promoted.ReplyToID == "" {
			promoted.ReplyToID = meta.replyTo
		}
		if promoted.MediaID == "" && meta.mediaID != "" {
			promoted.MediaID = meta.mediaID
			if promoted.MimeType == "" {
				promoted.MimeType = meta.mimeType
			}
			if promoted.DecryptionKey == "" {
				promoted.DecryptionKey = meta.decKey
			}
		}
		if meta.edited && !promoted.Edited {
			promoted.Edited = true
			if strings.TrimSpace(meta.body) != "" {
				promoted.Body = meta.body
			}
		} else if strings.TrimSpace(promoted.Body) == "" {
			promoted.Body = meta.body
		}
		if promoted.SenderName == "" {
			promoted.SenderName = meta.senderName
		}
		if promoted.SenderNumber == "" {
			promoted.SenderNumber = meta.senderNum
		}
	}

	bestTranscript := ""
	var bestTranscribedAt int64
	bestTranscriptModel := ""
	for _, meta := range []signalRowMeta{canonMeta, oldMeta} {
		if !meta.ok {
			continue
		}
		if bestTranscript == "" && meta.transcript != "" {
			bestTranscript = meta.transcript
			bestTranscribedAt = meta.transcribedAt
			bestTranscriptModel = meta.transcriptModel
		} else {
			if bestTranscribedAt == 0 && meta.transcribedAt > 0 {
				bestTranscribedAt = meta.transcribedAt
			}
			if bestTranscriptModel == "" && meta.transcriptModel != "" {
				bestTranscriptModel = meta.transcriptModel
			}
		}
	}
	if bestTranscript != "" {
		promoted.Transcript = bestTranscript
		promoted.TranscribedAtMS = bestTranscribedAt
		promoted.TranscriptModel = bestTranscriptModel
	}

	if oldMeta.ok {
		if _, err := tx.Exec(`UPDATE messages SET reply_to_id = ? WHERE reply_to_id = ?`, promoted.MessageID, oldMessageID); err != nil {
			return nil, err
		}
		if _, err := s.deleteMessages(tx, `message_id = ?`, oldMessageID); err != nil {
			return nil, err
		}
	}
	if _, err := s.upsertMessageAndIndexCoreTx(tx, &promoted, 0, false); err != nil {
		return nil, err
	}
	if bestTranscript != "" || bestTranscribedAt > 0 || bestTranscriptModel != "" {
		if _, err := tx.Exec(`
			UPDATE messages
			SET transcript = ?, transcribed_at = ?, transcript_model = ?
			WHERE message_id = ?
		`, bestTranscript, bestTranscribedAt, bestTranscriptModel, promoted.MessageID); err != nil {
			return nil, err
		}
	}
	return &promoted, nil
}

// signalLocalPromotionCompatible avoids merging a canonical send into an older
// pre-PR Signal Desktop outgoing row whose received_at happened to equal ts.
func signalLocalPromotionCompatible(existingBody, existingMediaID, incomingBody, incomingMediaID string) bool {
	return strings.TrimSpace(existingMediaID) == strings.TrimSpace(incomingMediaID) &&
		strings.TrimSpace(existingBody) == strings.TrimSpace(incomingBody)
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

const (
	signalCanonLocalPromotionQuery = `
		SELECT message_id, source_id, body, media_id, sender_number
		FROM messages
		WHERE conversation_id = ?
		  AND source_platform = 'signal'
		  AND is_from_me = 1
		  AND substr(message_id, 1, 13) = 'signal:local:'
		  AND source_id IN (?, ?, ?, ?)
		  AND source_id != ''
		ORDER BY message_id ASC
		LIMIT 1
	`
	signalSentLocalPKLookupQuery = `
		SELECT message_id, source_id
		FROM messages
		WHERE message_id = ?
		  AND conversation_id = ?
		  AND source_platform = 'signal'
		  AND is_from_me = 1
	`
	signalSentLocalSourceLookupQuery = `
		SELECT message_id, source_id
		FROM messages
		WHERE source_platform = 'signal'
		  AND source_id = ?
		  AND source_id != ''
		  AND conversation_id = ?
		  AND is_from_me = 1
		ORDER BY message_id ASC
		LIMIT 1
	`
)

// upsertMessageAndIndexTx stores m and brings the search index in line with
// the body that ends up stored.
func (s *Store) upsertMessageAndIndexTx(tx *sql.Tx, m *Message) error {
	if m != nil && m.SourcePlatform == "signal" && m.IsFromMe && strings.TrimSpace(m.ConversationID) != "" {
		if strings.HasPrefix(m.MessageID, "signal:") {
			suffix := strings.TrimPrefix(m.MessageID, "signal:")
			if isAllDigits(suffix) {
				if ts, parseErr := strconv.ParseInt(suffix, 10, 64); parseErr == nil && ts > 0 {
					alias := v2keys.SignalLocalAlias(m.ConversationID, ts)
					sentAlias := v2keys.SignalSentLocalAlias(m.ConversationID, ts)
					var existingLocalID, existingSourceID, existingBody, existingMediaID, existingSenderNumber string
					err := tx.QueryRow(signalCanonLocalPromotionQuery, m.ConversationID, suffix, "sent:"+suffix, sentAlias, alias).Scan(&existingLocalID, &existingSourceID, &existingBody, &existingMediaID, &existingSenderNumber)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
					if err == nil && existingLocalID != "" &&
						(existingSourceID != alias ||
							(signalSenderNumbersMatch(existingSenderNumber, m.SenderNumber) &&
								signalLocalPromotionCompatible(existingBody, existingMediaID, m.Body, m.MediaID))) {
						promoted, promoteErr := s.promoteSignalLocalMessageTx(tx, existingLocalID, m)
						if promoteErr != nil {
							return promoteErr
						}
						if promoted != nil {
							*m = *promoted
						}
						return nil
					}
				}
			}
		}
		if strings.HasPrefix(m.MessageID, "signal:local:") && m.TimestampMS > 0 {
			trimmedSource := strings.TrimSpace(m.SourceID)
			if strings.HasPrefix(trimmedSource, "sent-local:") && trimmedSource == v2keys.SignalSentLocalAlias(m.ConversationID, m.TimestampMS) {
				tsStr := strconv.FormatInt(m.TimestampMS, 10)
				var canonID, canonSourceID string
				err := tx.QueryRow(signalSentLocalPKLookupQuery, "signal:"+tsStr, m.ConversationID).Scan(&canonID, &canonSourceID)
				if errors.Is(err, sql.ErrNoRows) {
					err = tx.QueryRow(signalSentLocalSourceLookupQuery, tsStr, m.ConversationID).Scan(&canonID, &canonSourceID)
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err == nil && canonID != "" {
					var storedSourceID string
					storedErr := tx.QueryRow(`SELECT source_id FROM messages WHERE message_id = ?`, m.MessageID).Scan(&storedSourceID)
					if storedErr != nil && !errors.Is(storedErr, sql.ErrNoRows) {
						return storedErr
					}
					if errors.Is(storedErr, sql.ErrNoRows) || strings.TrimSpace(storedSourceID) == trimmedSource {
						merged := *m
						merged.MessageID = canonID
						merged.SourceID = canonSourceID
						promoted, promoteErr := s.promoteSignalLocalMessageTx(tx, m.MessageID, &merged)
						if promoteErr != nil {
							return promoteErr
						}
						if promoted != nil {
							*m = *promoted
						}
						return nil
					}
					// Stored row at signal:local:H belongs to another source (such as
					// an older receive-only local:H row); leave it intact and write
					// directly to the canonical row.
					m.MessageID = canonID
					m.SourceID = canonSourceID
				}
			}
		}
	}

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
		INSERT INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id, edited)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			conversation_id=excluded.conversation_id,
			sender_name=CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE messages.sender_name END,
			sender_number=CASE WHEN excluded.sender_number != '' THEN excluded.sender_number ELSE messages.sender_number END,
			body=CASE WHEN excluded.body != '' AND (messages.edited = 0 OR excluded.edited != 0) THEN excluded.body ELSE messages.body END,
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
			source_id=CASE WHEN excluded.source_id != '' THEN excluded.source_id ELSE messages.source_id END,
			edited=CASE WHEN excluded.edited != 0 THEN 1 ELSE messages.edited END
	`, m.MessageID, m.ConversationID, m.SenderName, m.SenderNumber, m.Body, m.TimestampMS, m.Status, m.IsFromMe, m.MentionsMe, m.MediaID, m.MimeType, m.DecryptionKey, m.Reactions, m.ReplyToID, m.SourcePlatform, m.SourceID, m.Edited)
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

// execStatusUpdatePreservingSearchIndex runs a status-only UPDATE on messages
// without dirtying a clean FTS5 external-content index (trg_messages_search_index_update
// fires on status updates even though messages_fts_v2 only indexes message_id and body).
func (s *Store) execStatusUpdatePreservingSearchIndex(query string, args ...any) (int64, error) {
	if !s.ftsEnabled {
		res, err := s.db.Exec(query, args...)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	wasClean, err := searchIndexClean(tx)
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if affected > 0 && wasClean {
		if err := markSearchIndexCleanTx(tx); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return affected, nil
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
	affected, err := s.execStatusUpdatePreservingSearchIndex(`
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
	return affected > 0, nil
}

// MarkOutgoingSignalReadBefore upgrades prior 1:1 confirmed outgoing Signal
// messages (sent/delivered) in conversationID whose protocol send timestamp is
// <= beforeTimestampMS to "read" monotonically. Failed and sending/queued rows
// are not promoted via bulk reply inference.
func (s *Store) MarkOutgoingSignalReadBefore(conversationID string, beforeTimestampMS int64) (int64, error) {
	conversationID = strings.TrimSpace(conversationID)
	if !strings.HasPrefix(conversationID, "signal:") || beforeTimestampMS <= 0 {
		return 0, nil
	}
	return s.execStatusUpdatePreservingSearchIndex(`
		UPDATE messages
		SET status = 'read'
		WHERE conversation_id = ?
		  AND source_platform = 'signal'
		  AND is_from_me = 1
		  AND (`+signalProtocolSentTSExpr+`) > 0
		  AND (`+signalProtocolSentTSExpr+`) <= ?
		  AND (`+signalConfirmedPreReadStatusPredicate("status")+`)
	`, conversationID, beforeTimestampMS)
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
			if _, err := tx.Exec(`UPDATE conversations SET last_message_ts = MAX(last_message_ts, ?) WHERE conversation_id = ?`, m.TimestampMS, m.ConversationID); err != nil {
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

	copied := *m
	if err := s.upsertMessageAndIndexTx(tx, &copied); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE conversations SET last_message_ts = ? WHERE conversation_id = ?`, copied.TimestampMS, copied.ConversationID); err != nil {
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
	s.notifySignalOutgoing(&copied)
	return copied.MessageID, nil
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

func (s *Store) GetMessageByID(messageID string) (*Message, error) {
	row := s.db.QueryRow(`
		SELECT `+messageColumns+`
		FROM messages WHERE message_id = ?
	`, messageID)
	m, err := scanMessageRow(row)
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

// GetMessageByPlatformSourceID returns the message matching (source_platform,
// source_id), or nil when none exists.
func (s *Store) GetMessageByPlatformSourceID(sourcePlatform, sourceID string) (*Message, error) {
	sourcePlatform = strings.TrimSpace(sourcePlatform)
	sourceID = strings.TrimSpace(sourceID)
	if sourcePlatform == "" || sourceID == "" {
		return nil, nil
	}
	row := s.db.QueryRow(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE source_platform = ? AND source_id = ? AND source_id != ''
		LIMIT 1
	`, sourcePlatform, sourceID)
	msg, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return msg, nil
}

// GetOutgoingMessagesByPlatformAtTimestamp returns outgoing messages for a
// platform matching timestampMS by canonical remote ID ("<ts>" / "<platform>:<ts>")
// or by stored timestamp_ms when the row does not already carry a different
// canonical numeric wire ID (for example v2wire projections storing outbox update
// time as timestamp_ms). Each branch targets an indexed path.
func (s *Store) GetOutgoingMessagesByPlatformAtTimestamp(sourcePlatform string, timestampMS int64) ([]*Message, error) {
	sourcePlatform = strings.TrimSpace(sourcePlatform)
	if sourcePlatform == "" || timestampMS <= 0 {
		return nil, nil
	}
	tsStr := strconv.FormatInt(timestampMS, 10)
	sentAlias := "sent:" + tsStr
	canonicalID := sourcePlatform + ":" + tsStr
	query := `
		SELECT ` + messageColumns + `
		FROM (
			SELECT ` + messageColumns + `
			FROM messages
			WHERE source_platform = ? AND is_from_me = 1 AND timestamp_ms = ? AND timestamp_ms > 0
			  AND (source_id = '' OR source_id GLOB '*[^0-9]*')
			  AND substr(source_id, 1, 6) != 'local:'
			  AND substr(source_id, 1, 11) != 'sent-local:'
			  AND substr(source_id, 1, 14) != 'local-pending:'
			  AND substr(source_id, 1, 5) != 'sent:'
			  AND substr(source_id, 1, 9) != 'received:'
			  AND substr(source_id, 1, 13) != 'missing-edit:'
			  AND substr(message_id, 1, length(?)+7) != ? || ':local:'
			  AND substr(message_id, 1, length(?)+10) != ? || ':received:'
			  AND NOT (
				substr(message_id, 1, length(?)+1) = ? || ':'
				AND substr(message_id, length(?)+2) != ''
				AND substr(message_id, length(?)+2) NOT GLOB '*[^0-9]*'
			  )
			UNION
			SELECT ` + messageColumns + `
			FROM messages
			WHERE source_platform = ? AND is_from_me = 1 AND source_id IN (?, ?) AND source_id != ''
			UNION
			SELECT ` + messageColumns + `
			FROM messages
			WHERE source_platform = ? AND is_from_me = 1 AND message_id = ?
	`
	args := []any{
		sourcePlatform, timestampMS,
		sourcePlatform, sourcePlatform,
		sourcePlatform, sourcePlatform,
		sourcePlatform, sourcePlatform, sourcePlatform, sourcePlatform,
		sourcePlatform, tsStr, sentAlias,
		sourcePlatform, canonicalID,
	}
	if sourcePlatform == "signal" {
		query += `
			UNION
			SELECT ` + messageColumns + `
			FROM messages
			WHERE source_platform = 'signal' AND is_from_me = 1 AND timestamp_ms = ? AND timestamp_ms > 0
			  AND substr(source_id, 1, 11) = 'sent-local:'
		`
		args = append(args, timestampMS)
	}
	query += `
		)
		ORDER BY message_id ASC
	`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	msgs, err := scanMessages(rows)
	if err != nil || sourcePlatform != "signal" {
		return msgs, err
	}
	filtered := msgs[:0]
	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		src := strings.TrimSpace(msg.SourceID)
		if strings.HasPrefix(src, "sent-local:") {
			if msg.MessageID != canonicalID && src != tsStr && src != sentAlias && src != v2keys.SignalSentLocalAlias(msg.ConversationID, timestampMS) {
				continue
			}
		}
		filtered = append(filtered, msg)
	}
	return filtered, nil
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

func scanMessageRow(row interface {
	Scan(...any) error
}) (*Message, error) {
	m := &Message{}
	if err := row.Scan(&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber, &m.Body, &m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe, &m.MediaID, &m.MimeType, &m.DecryptionKey, &m.Reactions, &m.ReplyToID, &m.SourcePlatform, &m.SourceID, &m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel, &m.Edited); err != nil {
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
		m, err := scanMessageRow(rows)
		if err != nil {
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
