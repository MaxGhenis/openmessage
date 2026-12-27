package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

// messageColumns is the canonical column list for SELECT queries on messages.
const messageColumns = `message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id, transcript, transcribed_at, transcript_model, edited, replaced_by`

var ErrMessageNotFound = errors.New("message not found")
var ErrSavedMessageTarget = errors.New("This message was kept from before a phone change and can't be replied to or reacted to.")

// ErrReplyTargetElsewhere refuses a reply that names a message of another
// conversation. Sending it could show one conversation's text to the other.
var ErrReplyTargetElsewhere = errors.New("The message being replied to is in another conversation, so nothing was sent.")

const (
	MaxTranscriptBytes      = 64 << 10
	MaxTranscriptModelBytes = 128
	sequenceMessageIngest   = "message_ingest"
	savedMessagePrefix      = "saved:"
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

// UpsertArchivedMessage stores a copy read from another app's archive. The
// archive can add a mention of you to a stored message but never remove one:
// the live connection may have seen a mention that the archive didn't record,
// and once a message is edited only the live connection's flag is current.
func (s *Store) UpsertArchivedMessage(m *Message) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var mentionsMe, edited bool
	err = tx.QueryRow(`SELECT mentions_me, edited FROM messages WHERE message_id = ?`, m.MessageID).Scan(&mentionsMe, &edited)
	if err == nil {
		m.MentionsMe = mentionsMe || (m.MentionsMe && !edited)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return err
	}
	return tx.Commit()
}

type messageUpsertState struct {
	Existed           bool
	SavedReplay       bool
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

// upsertMessageAndIndexTx stores m and brings the search index in line with
// the body that ends up stored. A Signal message takes the edit that waits for it.
func (s *Store) upsertMessageAndIndexTx(tx *sql.Tx, m *Message) error {
	if _, err := s.upsertMessageAndIndexCoreTx(tx, m, 0, false); err != nil || m.SourcePlatform != "signal" {
		return err
	}
	return s.foldSignalStandInTx(tx, m.MessageID, signalSentMS(m))
}

func (s *Store) upsertMessageAndIndexStateTx(tx *sql.Tx, m *Message, fixedIngestSeq int64) (messageUpsertState, error) {
	return s.upsertMessageAndIndexCoreTx(tx, m, fixedIngestSeq, fixedIngestSeq > 0 || shouldTrackIngestSeq(m))
}

// ValidateGoogleMessageTarget rejects local copies before any Google request.
func ValidateGoogleMessageTarget(id string) error {
	if strings.HasPrefix(strings.TrimSpace(id), savedMessagePrefix) {
		return ErrSavedMessageTarget
	}
	return nil
}

// CheckReplyTarget returns ErrReplyTargetElsewhere when the message being
// replied to is stored in another conversation than conversationID. A
// conversation that was merged into another counts as that one. ids names the
// message in the order the send looks it up, and the first one stored decides.
// A message that isn't stored passes, since there is no text to show.
func (s *Store) CheckReplyTarget(conversationID string, ids ...string) error {
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		target, err := s.GetMessageByID(id)
		if err != nil {
			return fmt.Errorf("load the message being replied to: %w", err)
		}
		if target == nil {
			continue
		}
		from, err := s.mergedConversation(target.ConversationID)
		if err != nil {
			return err
		}
		to, err := s.mergedConversation(conversationID)
		if err != nil {
			return err
		}
		if from != to {
			return ErrReplyTargetElsewhere
		}
		return nil
	}
	return nil
}

// mergedConversation returns the conversation that id was merged into, or id.
func (s *Store) mergedConversation(id string) (string, error) {
	merged, err := s.ResolveMergedConversationID(id)
	if err != nil {
		return "", fmt.Errorf("look up merged conversation: %w", err)
	}
	if merged != "" {
		return merged, nil
	}
	return strings.TrimSpace(id), nil
}

func savedMessageID(m *Message) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", m.ConversationID, m.TimestampMS, m.Body)))
	return fmt.Sprintf("%s%s:%x", savedMessagePrefix, m.MessageID, sum[:8])
}

func googleTextForSavedID(m *Message) bool {
	platform := strings.TrimSpace(m.SourcePlatform)
	if m.Edited || (platform != "" && platform != "sms") ||
		m.ConversationID == "" || m.TimestampMS <= 0 || strings.TrimSpace(m.Body) == "" {
		return false
	}
	_, err := strconv.ParseUint(m.MessageID, 10, 64)
	return err == nil
}

// A new phone can reuse a number. Keep a local copy of the old text while
// leaving the numbered row and all references to it for the usual upsert.
func (s *Store) saveReusedGoogleMessageTx(tx *sql.Tx, m *Message) error {
	old, err := loadMessageByIDTx(tx, m.MessageID)
	if err != nil || old == nil || old.SourcePlatform != "sms" || old.Edited ||
		old.ConversationID == "" || old.ConversationID == m.ConversationID ||
		old.TimestampMS <= 0 || old.TimestampMS == m.TimestampMS ||
		strings.TrimSpace(old.Body) == "" || old.Body == m.Body {
		return err
	}
	id := savedMessageID(old)
	return s.withSearchIndexSyncTx(tx, id, func(existed bool) (bool, error) {
		if existed {
			return false, nil
		}
		_, err := tx.Exec(`
			INSERT INTO messages (`+messageColumns+`, thumbnail_media_id, signal_edit_times, signal_reaction_server_ts)
			SELECT ?, conversation_id, sender_name, sender_number, body, timestamp_ms, status,
				is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id,
				source_platform, ?, transcript, transcribed_at, transcript_model, edited, replaced_by,
				thumbnail_media_id, signal_edit_times, signal_reaction_server_ts
			FROM messages WHERE message_id = ?`, id, id, m.MessageID)
		return true, err
	})
}

func (s *Store) upsertMessageAndIndexCoreTx(tx *sql.Tx, m *Message, fixedIngestSeq int64, wantState bool) (messageUpsertState, error) {
	googleText := googleTextForSavedID(m)
	if googleText {
		// The current holder of the number might already have been deleted, and
		// a saved copy can belong to an outgoing message as well as an incoming one.
		_, _, saved, err := storedMessageBodyAndRowIDTx(tx, savedMessageID(m))
		if err != nil || saved {
			return messageUpsertState{Existed: saved, SavedReplay: saved}, err
		}
	}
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
		if existed && googleText && !m.IsFromMe {
			if err := s.saveReusedGoogleMessageTx(tx, m); err != nil {
				return false, err
			}
		}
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

// What upsertMessageTx sets on a message it already has: each column and, in the
// same order, its value.
const upsertedMessageColumns = `
	replaced_by, conversation_id, sender_name, sender_number, body, timestamp_ms,
	status, is_from_me, mentions_me, media_id, mime_type, decryption_key,
	reactions, reply_to_id, source_platform, source_id, edited, thumbnail_media_id`

const upsertedMessageValues = `
	'',
	excluded.conversation_id,
	CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE messages.sender_name END,
	CASE WHEN excluded.sender_number != '' THEN excluded.sender_number ELSE messages.sender_number END,
	CASE WHEN excluded.body != '' AND (messages.edited = 0 OR excluded.edited != 0) THEN excluded.body ELSE messages.body END,
	CASE WHEN excluded.timestamp_ms > 0 THEN excluded.timestamp_ms ELSE messages.timestamp_ms END,
	excluded.status,
	excluded.is_from_me,
	excluded.mentions_me,
	CASE WHEN excluded.media_id != '' THEN excluded.media_id ELSE messages.media_id END,
	CASE WHEN excluded.mime_type != '' THEN excluded.mime_type ELSE messages.mime_type END,
	CASE WHEN excluded.decryption_key != '' THEN excluded.decryption_key ELSE messages.decryption_key END,
	CASE WHEN excluded.reactions != '' THEN excluded.reactions ELSE messages.reactions END,
	CASE WHEN excluded.reply_to_id != '' THEN excluded.reply_to_id ELSE messages.reply_to_id END,
	excluded.source_platform,
	CASE WHEN excluded.source_id != '' THEN excluded.source_id ELSE messages.source_id END,
	CASE WHEN excluded.edited != 0 THEN 1 ELSE messages.edited END,
	CASE WHEN excluded.thumbnail_media_id != '' THEN excluded.thumbnail_media_id ELSE messages.thumbnail_media_id END`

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
	// A row that would stay the same isn't written: the Signal Desktop import and
	// the Google catch-up store every message again each time they run.
	_, err := tx.Exec(`
		INSERT INTO messages (message_id, conversation_id, sender_name, sender_number, body, timestamp_ms, status, is_from_me, mentions_me, media_id, mime_type, decryption_key, reactions, reply_to_id, source_platform, source_id, edited, thumbnail_media_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET (`+upsertedMessageColumns+`) = (`+upsertedMessageValues+`)
		WHERE (`+upsertedMessageColumns+`) IS NOT (`+upsertedMessageValues+`)
	`, m.MessageID, m.ConversationID, m.SenderName, m.SenderNumber, m.Body, m.TimestampMS, m.Status, m.IsFromMe, m.MentionsMe, m.MediaID, m.MimeType, m.DecryptionKey, m.Reactions, m.ReplyToID, m.SourcePlatform, m.SourceID, m.Edited, m.ThumbnailMediaID)
	return err
}

// UpdateMessageReactions replaces a message's reactions JSON with what change
// returns for the stored one, which it can clear (empty string) when the last
// reaction is removed. It reads and writes in one transaction, so reactions
// that arrive at the same time don't overwrite each other. change must not use
// the store. UpdateMessageReactions reports whether the reactions changed, and
// leaves a message that's no longer stored alone.
// Reaction changes go through this dedicated path rather than UpsertMessage
// because UpsertMessage deliberately preserves existing reactions when handed
// an empty value (to survive status-only re-deliveries) — which would
// otherwise make reaction removal impossible. Reactions are not part of the
// FTS body, so no search-index sync is needed.
func (s *Store) UpdateMessageReactions(messageID string, change func(stored string) (string, bool, error)) (bool, error) {
	return s.UpdateMessageReactionsWithServerTS(messageID, 0, change)
}

// UpdateMessageReactionsWithServerTS updates a message's reactions via change
// and records the highest Signal serverReceivedTimestamp seen on a live
// reaction event (including idempotent deliveries where changed is false).
// Passing serverTS <= 0 preserves the stored timestamp.
func (s *Store) UpdateMessageReactionsWithServerTS(messageID string, serverTS int64, change func(stored string) (string, bool, error)) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var stored string
	var storedServerTS int64
	err = tx.QueryRow(`SELECT reactions, signal_reaction_server_ts FROM messages WHERE message_id = ?`, messageID).Scan(&stored, &storedServerTS)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	reactions, changed, err := change(stored)
	if err != nil {
		return false, err
	}
	nextServerTS := storedServerTS
	if serverTS > nextServerTS {
		nextServerTS = serverTS
	}
	if !changed {
		if nextServerTS > storedServerTS {
			if _, err := tx.Exec(`UPDATE messages SET signal_reaction_server_ts = ? WHERE message_id = ?`, nextServerTS, messageID); err != nil {
				return false, err
			}
			return false, tx.Commit()
		}
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_reaction_server_ts = ? WHERE message_id = ?`, reactions, nextServerTS, messageID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ReplaceSignalDesktopReactions replaces a message's stored reactions with
// Desktop's list if and only if desktopServerTS is strictly greater than the
// message's latest live reaction serverReceivedTimestamp. An empty list never
// replaces anything: Desktop reports the same empty value for a message whose
// reactions it never saw or couldn't parse, so it isn't evidence of a removal.
func (s *Store) ReplaceSignalDesktopReactions(messageID, reactions string, desktopServerTS int64) (bool, error) {
	if strings.TrimSpace(reactions) == "" {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var stored string
	var storedServerTS int64
	err = tx.QueryRow(`SELECT reactions, signal_reaction_server_ts FROM messages WHERE message_id = ?`, messageID).Scan(&stored, &storedServerTS)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if desktopServerTS <= storedServerTS {
		return false, nil
	}
	if reactions == stored {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, reactions, messageID); err != nil {
		return false, err
	}
	return true, tx.Commit()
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

	loadTarget := s.GetMessageByID
	if params.Platform == "whatsapp" {
		loadTarget = s.getMessageWithReplyQuoteStanzaByID
	}
	target, err := loadTarget(targetMessageID)
	if err != nil {
		return nil, fmt.Errorf("load %s edit target: %w", params.Platform, err)
	}
	prefix := params.Platform + ":"
	if target == nil && !strings.HasPrefix(targetMessageID, prefix) {
		target, err = loadTarget(prefix + targetMessageID)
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
			effectiveTS := m.TimestampMS
			if echoedID != "" {
				var echoedTS int64
				if err := tx.QueryRow(`SELECT timestamp_ms FROM messages WHERE message_id = ? AND conversation_id = ?`, echoedID, m.ConversationID).Scan(&echoedTS); err == nil && echoedTS > effectiveTS {
					effectiveTS = echoedTS
				} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return "", err
				}
			}
			if err := updateConversationOnOutgoingSendTx(tx, m.ConversationID, effectiveTS, !bridge.IsFailedSendStatus(m.Status)); err != nil {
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

	toStore := *m
	if bridge.ClassifySendEvidence(toStore.Status) != bridge.SendEvidenceDelivered {
		var existingStatus string
		if err := tx.QueryRow(`
			SELECT status FROM messages
			WHERE message_id = ? AND conversation_id = ? AND is_from_me = 1
		`, toStore.MessageID, toStore.ConversationID).Scan(&existingStatus); err == nil {
			switch bridge.ClassifySendEvidence(existingStatus) {
			case bridge.SendEvidenceDelivered:
				toStore.Status = existingStatus
			case bridge.SendEvidenceFailed:
				toStore.Status = existingStatus
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if bridge.ClassifySendEvidence(toStore.Status) != bridge.SendEvidenceDelivered && !isGooglePlatform(toStore.SourcePlatform) {
			var recordedEvidence string
			if err := tx.QueryRow(`
				SELECT delivery_status FROM outgoing_send_keys
				WHERE wire_id = ?
					AND wire_id != ''
					AND delivery_status IN (?, ?)
					AND (conversation_id = '' OR conversation_id = ?)
				LIMIT 1
			`, toStore.MessageID, OutgoingSendDeliveryDelivered, OutgoingSendDeliveryFailed, toStore.ConversationID).Scan(&recordedEvidence); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			switch recordedEvidence {
			case OutgoingSendDeliveryDelivered:
				toStore.Status = "delivered"
			case OutgoingSendDeliveryFailed:
				toStore.Status = "failed"
			}
		}
	}

	if err := s.upsertMessageAndIndexTx(tx, &toStore); err != nil {
		return "", err
	}
	isSent := !bridge.IsFailedSendStatus(toStore.Status)
	if err := updateConversationOnOutgoingSendTx(tx, m.ConversationID, m.TimestampMS, isSent); err != nil {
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
	return m.MessageID, nil
}

// updateConversationOnOutgoingSendTx advances last_message_ts forward and
// clears unread_count when a sent outgoing message is at least as new as both
// the conversation's latest activity and its newest stored incoming message.
func updateConversationOnOutgoingSendTx(tx *sql.Tx, conversationID string, ts int64, isSent bool) error {
	_, err := tx.Exec(`
		UPDATE conversations
		SET
			unread_count = CASE
				WHEN ? AND ? >= last_message_ts
				     AND ? >= COALESCE((
				         SELECT MAX(timestamp_ms) FROM messages
				         WHERE conversation_id = conversations.conversation_id AND is_from_me = 0
				     ), 0)
				THEN 0
				ELSE unread_count
			END,
			last_message_ts = MAX(last_message_ts, ?)
		WHERE conversation_id = ?
	`, isSent, ts, ts, ts, conversationID)
	return err
}

// StoreWhatsAppEchoAndDeliveryEvidence atomically stores an incoming/self-echo
// WhatsApp message and records outgoing delivery evidence in the same SQLite
// transaction so a concurrent reclaim cannot slip between them, while
// preserving any already-recorded read/delivered receipt status on the message row.
func (s *Store) StoreWhatsAppEchoAndDeliveryEvidence(m *Message) error {
	if m == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	toStore := *m
	if toStore.IsFromMe {
		var existingStatus string
		if err := tx.QueryRow(`
			SELECT status FROM messages
			WHERE message_id = ? AND conversation_id = ? AND is_from_me = 1
		`, toStore.MessageID, toStore.ConversationID).Scan(&existingStatus); err == nil {
			if strings.EqualFold(strings.TrimSpace(existingStatus), "read") ||
				strings.EqualFold(strings.TrimSpace(existingStatus), "OUTGOING_READ") {
				toStore.Status = existingStatus
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if strings.HasPrefix(toStore.ReplyToID, "whatsapp:") {
		stanzaID := strings.TrimSpace(strings.TrimPrefix(toStore.ReplyToID, "whatsapp:"))
		if stanzaID != "" {
			toStore.ReplyQuoteStanzaID = stanzaID
			resolvedReplyID, rerr := resolveWhatsAppReplyToIDTx(tx, toStore.ConversationID, toStore.MessageID, toStore.ReplyToID, stanzaID)
			if rerr != nil {
				return rerr
			}
			toStore.ReplyToID = resolvedReplyID
		}
	}

	if err := s.upsertMessageAndIndexTx(tx, &toStore); err != nil {
		return err
	}
	if toStore.ReplyQuoteStanzaID != "" {
		if err := upsertWhatsAppReplyQuoteStanzaTx(tx, toStore.ConversationID, toStore.MessageID, toStore.ReplyQuoteStanzaID); err != nil {
			return err
		}
	}
	if toStore.IsFromMe {
		if err := recordSendKeyDeliveryTx(tx, toStore.MessageID, toStore.MessageID, toStore.Status, 0); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecordConfirmedSend stores a send that the v2 outbox has confirmed. The
// projector stores the last day's sends again after every restart, and by then
// a receipt or an import may have updated the row. So a row stored in the same
// conversation keeps its time and status if it has both, and the conversation
// never moves back.
func (s *Store) RecordConfirmedSend(m *Message) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tombstoned int
	if terr := tx.QueryRow(`SELECT 1 FROM deleted_message_tombstones WHERE message_id = ? LIMIT 1`, m.MessageID).Scan(&tombstoned); terr == nil {
		return nil
	} else if !errors.Is(terr, sql.ErrNoRows) {
		return terr
	}
	send := *m
	err = tx.QueryRow(`SELECT timestamp_ms, status FROM messages
		WHERE message_id = ? AND conversation_id = ? AND timestamp_ms > 0 AND status != ''`,
		m.MessageID, m.ConversationID).Scan(&send.TimestampMS, &send.Status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := s.upsertMessageAndIndexTx(tx, &send); err != nil {
		return err
	}
	if err := bumpConversationTimestampExec(tx, send.ConversationID, send.TimestampMS); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordConfirmedSendPreservingConversation atomically records a confirmed send
// without moving an already-stored message out of its current conversation or
// overwriting an unrelated conversation's content on a cross-conversation ID
// conflict. It returns the conversation_id the row is stored under.
func (s *Store) RecordConfirmedSendPreservingConversation(m *Message) (string, error) {
	convID, _, err := s.RecordConfirmedSendPreservingConversationWithGuard(m, nil)
	return convID, err
}

// RecordConfirmedSendPreservingConversationWithGuard atomically records a
// confirmed send while optionally validating the target conversation's
// (participants, is_group, source_platform) inside the write transaction before
// inserting a new row. Returns (storedConvID, wroteOrKept, err); wroteOrKept is
// false when the guard permanently skips a confirmed recipient mismatch.
func (s *Store) RecordConfirmedSendPreservingConversationWithGuard(
	m *Message,
	guard func(participants string, isGroup bool, sourcePlatform string) (allow bool, retryable bool),
) (string, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	var tombstoned int
	if terr := tx.QueryRow(`SELECT 1 FROM deleted_message_tombstones WHERE message_id = ? LIMIT 1`, m.MessageID).Scan(&tombstoned); terr == nil {
		return "", false, nil
	} else if !errors.Is(terr, sql.ErrNoRows) {
		return "", false, terr
	}
	send := *m
	var existingConvID, existingStatus string
	var existingTS int64
	err = tx.QueryRow(`SELECT conversation_id, timestamp_ms, status FROM messages
		WHERE message_id = ?`, m.MessageID).Scan(&existingConvID, &existingTS, &existingStatus)
	if err == nil {
		if strings.TrimSpace(existingConvID) != "" && existingConvID != m.ConversationID {
			// A different conversation already owns this message ID: leave its
			// stored row and content completely untouched.
			return existingConvID, true, nil
		}
		if existingTS > 0 && existingStatus != "" {
			send.TimestampMS = existingTS
			send.Status = existingStatus
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	if guard != nil {
		var participants string
		var isGroup bool
		var sourcePlatform string
		gerr := tx.QueryRow(`SELECT participants, is_group, COALESCE(source_platform, '') FROM conversations WHERE conversation_id = ?`, send.ConversationID).Scan(&participants, &isGroup, &sourcePlatform)
		if errors.Is(gerr, sql.ErrNoRows) {
			return "", false, ErrLegacyConversationUnavailable
		}
		if gerr != nil {
			return "", false, gerr
		}
		allow, retryable := guard(participants, isGroup, sourcePlatform)
		if !allow {
			if retryable {
				return "", false, ErrLegacyConversationUnavailable
			}
			return "", false, nil
		}
	}
	if err := s.upsertMessageAndIndexTx(tx, &send); err != nil {
		return "", false, err
	}
	if send.ReplyQuoteStanzaID != "" {
		if err := upsertWhatsAppReplyQuoteStanzaTx(tx, send.ConversationID, send.MessageID, send.ReplyQuoteStanzaID); err != nil {
			return "", false, err
		}
	}
	if err := bumpConversationTimestampExec(tx, send.ConversationID, send.TimestampMS); err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return send.ConversationID, true, nil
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
	return getMessagesByConversationExec(s.db, conversationID, limit)
}

func getMessagesByConversationExec(exec sqlExecer, conversationID string, limit int) ([]*Message, error) {
	rows, err := exec.Query(`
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
	return getMessagesByConversationBeforeExec(s.db, conversationID, beforeMS, beforeID, limit)
}

func getMessagesByConversationBeforeExec(exec sqlExecer, conversationID string, beforeMS int64, beforeID string, limit int) ([]*Message, error) {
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
	rows, err := exec.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func (s *Store) GetMessagesByConversationAfter(conversationID string, afterMS int64, afterID string, limit int) ([]*Message, error) {
	return getMessagesByConversationAfterExec(s.db, conversationID, afterMS, afterID, limit)
}

func getMessagesByConversationAfterExec(exec sqlExecer, conversationID string, afterMS int64, afterID string, limit int) ([]*Message, error) {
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
	rows, err := exec.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// GetConversationMessagesWithIdempotencyKeys reads conversation messages and
// attaches confirmed outgoing idempotency keys within a single SQLite read-only
// snapshot so concurrent canonical ID reuse cannot pair a newer key with an
// older message snapshot without acquiring a SQLite write lock.
func (s *Store) GetConversationMessagesWithIdempotencyKeys(ctx context.Context, conversationID string, afterMS int64, afterID string, beforeMS int64, beforeID string, limit int, attachKeys bool) ([]*Message, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var msgs []*Message
	switch {
	case afterMS > 0:
		msgs, err = getMessagesByConversationAfterExec(tx, conversationID, afterMS, afterID, limit)
	case beforeMS > 0:
		msgs, err = getMessagesByConversationBeforeExec(tx, conversationID, beforeMS, beforeID, limit)
	default:
		msgs, err = getMessagesByConversationExec(tx, conversationID, limit)
	}
	if err != nil {
		return nil, err
	}
	if attachKeys && len(msgs) > 0 {
		if err := attachMessageIdempotencyKeysExec(tx, msgs); err != nil {
			return nil, err
		}
	}
	return msgs, nil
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

// getMessageWithReplyQuoteStanzaByID loads a message and its authoritative
// WhatsApp reply quote stanza in a single read transaction so concurrent
// conversation merges or deletes cannot split the two reads, and stanza lookup
// errors propagate instead of falling back to reply_to_id.
func (s *Store) getMessageWithReplyQuoteStanzaByID(messageID string) (*Message, error) {
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`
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
	if s.afterEditTargetMessageReadHook != nil {
		s.afterEditTargetMessageReadHook(m.MessageID)
	}
	var stanzaID string
	err = tx.QueryRow(`
		SELECT stanza_id
		FROM whatsapp_reply_quote_stanzas
		WHERE message_id = ?
		LIMIT 1
	`, m.MessageID).Scan(&stanzaID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("lookup whatsapp reply quote stanza for %q: %w", m.MessageID, err)
	}
	m.ReplyQuoteStanzaID = strings.TrimSpace(stanzaID)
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
	return s.deleteMessageByID(messageID, true)
}

// deleteMessageByID deletes one message. Cleaning v0.2.9's search table reads
// all of it, so a caller that deletes many messages leaves it out each time and
// calls cleanOldSearchTable once.
func (s *Store) deleteMessageByID(messageID string, cleanOldSearch bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := s.deleteMessagesTx(tx, cleanOldSearch, `message_id = ?`, messageID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM whatsapp_reply_quote_stanzas WHERE message_id = ?`, messageID); err != nil {
		return err
	}
	if trimmed := strings.TrimSpace(messageID); trimmed != "" &&
		!strings.HasPrefix(trimmed, "tmp_") &&
		!strings.HasPrefix(trimmed, "whatsapp:tmp_") &&
		!strings.HasPrefix(trimmed, "signal:tmp_") {
		if _, err := tx.Exec(`
			INSERT INTO deleted_message_tombstones (message_id, deleted_at_ms)
			VALUES (?, ?)
			ON CONFLICT(message_id) DO UPDATE SET deleted_at_ms = MAX(deleted_at_ms, excluded.deleted_at_ms)
		`, trimmed, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// cleanOldSearchTable removes text that no message has any more from v0.2.9's
// search table.
func (s *Store) cleanOldSearchTable() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	scrubLegacyFTSOrphansTx(tx)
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
	if err := row.Scan(&m.MessageID, &m.ConversationID, &m.SenderName, &m.SenderNumber, &m.Body, &m.TimestampMS, &m.Status, &m.IsFromMe, &m.MentionsMe, &m.MediaID, &m.MimeType, &m.DecryptionKey, &m.Reactions, &m.ReplyToID, &m.SourcePlatform, &m.SourceID, &m.Transcript, &m.TranscribedAtMS, &m.TranscriptModel, &m.Edited, &m.ReplacedBy); err != nil {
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
	// Keep the old text searchable under its saved ID in v0.2.9 as well.
	if (existed || strings.HasPrefix(messageID, savedMessagePrefix)) && scrubLegacyFTSMessageTx(tx, messageID) {
		_, _ = tx.Exec(`INSERT INTO messages_fts(message_id, body) VALUES (?, ?)`, messageID, after)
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
	return s.deleteMessagesTx(tx, true, where, args...)
}

func (s *Store) deleteMessagesTx(tx *sql.Tx, cleanOldSearch bool, where string, args ...any) (sql.Result, error) {
	if _, err := tx.Exec(`DELETE FROM whatsapp_reply_quote_stanzas WHERE message_id IN (SELECT message_id FROM messages WHERE `+where+`)`, args...); err != nil {
		return nil, err
	}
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
		if cleanOldSearch {
			scrubLegacyFTSByWhereTx(tx, where, args...)
		}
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

// GetMessageIDByConversationSourceID resolves the legacy message_id within
// conversationID matching platform source_id (used when a migrated message's
// legacy message_id differs from "<platform>:<source_id>").
func (s *Store) GetMessageIDByConversationSourceID(conversationID, sourceID string) (string, error) {
	if s == nil || s.db == nil || strings.TrimSpace(conversationID) == "" || strings.TrimSpace(sourceID) == "" {
		return "", nil
	}
	var messageID string
	err := s.db.QueryRow(`
		SELECT message_id
		FROM messages
		WHERE conversation_id = ? AND source_id = ?
		ORDER BY timestamp_ms ASC, message_id ASC
		LIMIT 1
	`, conversationID, sourceID).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup legacy message by conversation %q and source_id %q: %w", conversationID, sourceID, err)
	}
	return messageID, nil
}

func upsertWhatsAppReplyQuoteStanzaTx(tx *sql.Tx, conversationID, messageID, stanzaID string) error {
	conversationID = strings.TrimSpace(conversationID)
	messageID = strings.TrimSpace(messageID)
	stanzaID = strings.TrimPrefix(strings.TrimSpace(stanzaID), "whatsapp:")
	if conversationID == "" || messageID == "" || stanzaID == "" {
		return nil
	}
	_, err := tx.Exec(`
		INSERT INTO whatsapp_reply_quote_stanzas (message_id, conversation_id, stanza_id)
		VALUES (?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			conversation_id = excluded.conversation_id,
			stanza_id = excluded.stanza_id
	`, messageID, conversationID, stanzaID)
	return err
}

// GetWhatsAppReplyQuoteStanzaID returns the authoritative wire quote stanza ID
// stored independently of the local reply_to_id navigation link, keyed directly
// by message_id so concurrent conversation merges cannot cause false misses.
// found is false only when no separate stanza record exists (e.g. pre-upgrade rows).
func (s *Store) GetWhatsAppReplyQuoteStanzaID(messageID string) (stanzaID string, found bool, err error) {
	if s == nil || s.db == nil || strings.TrimSpace(messageID) == "" {
		return "", false, nil
	}
	err = s.db.QueryRow(`
		SELECT stanza_id
		FROM whatsapp_reply_quote_stanzas
		WHERE message_id = ?
		LIMIT 1
	`, messageID).Scan(&stanzaID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lookup whatsapp reply quote stanza for %q: %w", messageID, err)
	}
	return strings.TrimSpace(stanzaID), true, nil
}

func resolveWhatsAppReplyToIDTx(tx *sql.Tx, conversationID, messageID, candidateReplyID, stanzaID string) (string, error) {
	// 1. Prefer authoritative conversation-scoped source_id match: check exact
	// prefixed source_id first (e.g. migrated "whatsapp:<source>"), then bare stanzaID.
	for _, srcCandidate := range []string{candidateReplyID, stanzaID} {
		if srcCandidate == "" {
			continue
		}
		var bySource string
		err := tx.QueryRow(`
			SELECT message_id
			FROM messages
			WHERE conversation_id = ? AND source_id = ?
			ORDER BY timestamp_ms ASC, message_id ASC
			LIMIT 1
		`, conversationID, srcCandidate).Scan(&bySource)
		if err == nil && bySource != "" {
			return bySource, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}

	// 2. Validate candidateReplyID if a row exists under that exact message_id.
	var candidateSource string
	err := tx.QueryRow(`
		SELECT source_id
		FROM messages
		WHERE conversation_id = ? AND message_id = ?
		LIMIT 1
	`, conversationID, candidateReplyID).Scan(&candidateSource)
	if err == nil {
		trimmed := strings.TrimSpace(candidateSource)
		if trimmed == "" || trimmed == candidateReplyID || trimmed == stanzaID {
			return candidateReplyID, nil
		}
		// candidateReplyID collides with a distinct message (different source_id).
		return existingVerifiedReplyToIDTx(tx, conversationID, messageID, "")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	// 3. Candidate does not exist yet: preserve an existing verified reply link
	// on this message if present, otherwise keep candidateReplyID.
	return existingVerifiedReplyToIDTx(tx, conversationID, messageID, candidateReplyID)
}

func existingVerifiedReplyToIDTx(tx *sql.Tx, conversationID, messageID, fallback string) (string, error) {
	var existingReply string
	err := tx.QueryRow(`
		SELECT reply_to_id
		FROM messages
		WHERE conversation_id = ? AND message_id = ?
		LIMIT 1
	`, conversationID, messageID).Scan(&existingReply)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	if err != nil {
		return "", err
	}
	existingReply = strings.TrimSpace(existingReply)
	if existingReply == "" {
		return fallback, nil
	}
	var exists int
	err = tx.QueryRow(`
		SELECT 1
		FROM messages
		WHERE conversation_id = ? AND message_id = ?
		LIMIT 1
	`, conversationID, existingReply).Scan(&exists)
	if err == nil {
		return existingReply, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	return "", err
}
