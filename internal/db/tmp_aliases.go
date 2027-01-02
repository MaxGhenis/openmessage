package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
)

const (
	// Google echoes arrive ~0.3s-2.2s after SendMessage in practice; allow a
	// generous window for clock skew and carrier/RCS queuing without merging
	// unrelated historical sends.
	tmpEchoLookbackMS  int64 = 10_000
	tmpEchoLookaheadMS int64 = 300_000
	tmpAliasRetention        = 24 * time.Hour
	tmpEchoRetention         = 30 * 24 * time.Hour
	tmpSQLBatchSize          = 200

	tmpMatchExact       = "exact"
	tmpMatchProvisional = "provisional"

	selectTmpAliasByEchoedIDSQL = `
		SELECT a.wire_tmp_id, a.match_kind,
			CASE
				WHEN a.after_seq >= 0 THEN a.after_seq
				WHEN w.retired = 0 AND w.after_seq >= 0 THEN w.after_seq
				ELSE a.after_seq
			END
		FROM outgoing_tmp_aliases a
		LEFT JOIN outgoing_wire_watermarks w ON w.wire_tmp_id = a.wire_tmp_id
		WHERE a.echoed_message_id = ? AND a.echoed_message_id != ''
	`
	deleteExactTmpAliasByEchoedIDSQL    = `DELETE FROM outgoing_tmp_aliases WHERE echoed_message_id = ? AND echoed_message_id != '' AND match_kind = ?`
	selectExpectedTmpAliasByRemoteIDSQL = `
		SELECT a.wire_tmp_id, a.conversation_id, COALESCE(p.conversation_id, '')
		FROM outgoing_tmp_aliases a
		LEFT JOIN messages p ON p.message_id = a.local_message_id
		WHERE a.expected_remote_id = ? AND a.expected_remote_id != '' AND a.echoed_message_id = ''
		ORDER BY a.created_at ASC, a.rowid ASC
	`
	existsResolvedSendKeyForWireSQL = `
		SELECT EXISTS(
			SELECT 1 FROM outgoing_send_keys
			WHERE wire_id = ?
				AND wire_id != ''
				AND delivery_status != ''
		)
	`

	// GoogleGeneratedPlaceholderPrefix is used for newly allocated local
	// placeholders so UI/API idempotency keys can never collide with prior
	// message rows.
	GoogleGeneratedPlaceholderPrefix = "tmp_om_"
	// GoogleV2PlaceholderPrefix gives projected V2 Google placeholders a tmp_
	// prefix so legacy web polling prunes them cleanly once replaced.
	GoogleV2PlaceholderPrefix = "tmp_v2_"

	confirmedGoogleOutgoingStatusSQL = `('OUTGOING_COMPLETE', 'OUTGOING_DELIVERED', 'OUTGOING_DISPLAYED', 'OUTGOING_SENT')`

	// unpairedTmpPlaceholderPredicate matches locally-created SMS/RCS outgoing
	// placeholders (either case-sensitive tmp_-prefixed or tracked as an
	// un-echoed entry in outgoing_tmp_aliases, such as V2Send projections).
	unpairedTmpPlaceholderPredicate = `
		is_from_me = 1
		AND (
			message_id GLOB 'tmp_*'
			OR EXISTS (
				SELECT 1 FROM outgoing_tmp_aliases a
				WHERE a.local_message_id = messages.message_id AND a.echoed_message_id = ''
			)
		)
		AND status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
		AND IFNULL(source_platform, 'sms') IN ('', 'sms')
	`

	expiredTmpAliasPredicate = `
		(echoed_message_id = '' AND created_at > 0 AND created_at < ?)
		OR (
			echoed_message_id != ''
			AND (CASE WHEN matched_at > 0 THEN matched_at ELSE created_at END) > 0
			AND (CASE WHEN matched_at > 0 THEN matched_at ELSE created_at END) < ?
		)
	`

	pruneableExpiredTmpAliasPredicate = `(` + expiredTmpAliasPredicate + `)
		AND NOT (
			echoed_message_id = ''
			AND EXISTS (
				SELECT 1 FROM messages m
				WHERE m.message_id = outgoing_tmp_aliases.local_message_id
			)
		)
		AND NOT (
			match_kind = 'provisional'
			AND provisional_msg_json != ''
			AND echoed_message_id != ''
			AND EXISTS (
				SELECT 1 FROM messages c
				WHERE c.message_id = outgoing_tmp_aliases.echoed_message_id
			)
		)
		AND NOT (
			echoed_message_id != ''
			AND EXISTS (
				SELECT 1
				FROM messages c
				WHERE c.message_id = outgoing_tmp_aliases.echoed_message_id
					AND (
						EXISTS (
							SELECT 1 FROM messages p
							WHERE p.conversation_id = c.conversation_id
								AND p.message_id != c.message_id
								AND p.is_from_me = 1
								AND (
									p.message_id GLOB 'tmp_*'
									OR EXISTS (
										SELECT 1 FROM outgoing_tmp_aliases pa
										WHERE pa.local_message_id = p.message_id AND pa.echoed_message_id = ''
									)
								)
								AND p.status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
								AND IFNULL(p.source_platform, 'sms') IN ('', 'sms')
								AND p.timestamp_ms BETWEEN c.timestamp_ms - ? AND c.timestamp_ms + ?
						)
						OR EXISTS (
							SELECT 1 FROM outgoing_tmp_aliases pa
							WHERE pa.match_kind = 'provisional'
								AND pa.provisional_msg_json != ''
								AND EXISTS (
									SELECT 1 FROM messages pc
									WHERE pc.message_id = pa.echoed_message_id
								)
								AND json_extract(pa.provisional_msg_json, '$.conversation_id') = c.conversation_id
								AND CAST(json_extract(pa.provisional_msg_json, '$.timestamp_ms') AS INTEGER) BETWEEN c.timestamp_ms - ? AND c.timestamp_ms + ?
						)
					)
			)
		)
	`
)

// GoogleReconcileResult reports changes and possible edits from a Google delivery.
type GoogleReconcileResult struct {
	SavedReplay           bool
	EditCandidates        []*Message
	DeletedPlaceholderIDs []string
	MatchedAlias          bool
	MatchedFallback       bool
	RecordedEarlyAlias    bool
	RestoredPlaceholderID string
}

// GoogleV2ProjectionResult summarizes an atomic V2 Google outbox projection
// into the legacy Store.
type GoogleV2ProjectionResult struct {
	ResolvedID            string
	NotifyEvents          bool
	DeletedPlaceholderIDs []string
	RestoredPlaceholderID string
}

type provisionalPlaceholderSnapshot struct {
	MessageID       string `json:"message_id"`
	ConversationID  string `json:"conversation_id"`
	SenderName      string `json:"sender_name,omitempty"`
	SenderNumber    string `json:"sender_number,omitempty"`
	Body            string `json:"body,omitempty"`
	TimestampMS     int64  `json:"timestamp_ms"`
	Status          string `json:"status,omitempty"`
	IsFromMe        bool   `json:"is_from_me"`
	MentionsMe      bool   `json:"mentions_me,omitempty"`
	MediaID         string `json:"media_id,omitempty"`
	MimeType        string `json:"mime_type,omitempty"`
	DecryptionKey   string `json:"decryption_key,omitempty"`
	Reactions       string `json:"reactions,omitempty"`
	ReplyToID       string `json:"reply_to_id,omitempty"`
	SourcePlatform  string `json:"source_platform,omitempty"`
	SourceID        string `json:"source_id,omitempty"`
	Transcript      string `json:"transcript,omitempty"`
	TranscribedAtMS int64  `json:"transcribed_at_ms,omitempty"`
	TranscriptModel string `json:"transcript_model,omitempty"`
	IngestSeq       int64  `json:"ingest_seq"`
}

// GoogleV2PlaceholderID returns the tmp_-prefixed legacy placeholder message_id
// for a V2 TransportRequestID so web clients prune it cleanly on replacement.
func GoogleV2PlaceholderID(requestID string) string {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ""
	}
	if strings.HasPrefix(requestID, "tmp_") {
		return requestID
	}
	return GoogleV2PlaceholderPrefix + requestID
}

func isConfirmedGoogleOutgoingStatus(status string) bool {
	switch status {
	case "OUTGOING_COMPLETE", "OUTGOING_DELIVERED", "OUTGOING_DISPLAYED", "OUTGOING_SENT":
		return true
	default:
		return false
	}
}

func hasMatchableTmpContent(body, mime string) bool {
	return strings.TrimSpace(body) != "" || normalizeTmpMime(mime) != ""
}

func isSyntheticAliasWireID(wireTmpID string) bool {
	return strings.HasPrefix(wireTmpID, "unpaired:") || strings.HasPrefix(wireTmpID, "repair:")
}

func expectedAliasMatchesConversation(aliasConv, placeholderConv, targetConv string) bool {
	aliasConv = strings.TrimSpace(aliasConv)
	placeholderConv = strings.TrimSpace(placeholderConv)
	targetConv = strings.TrimSpace(targetConv)
	if targetConv == "" {
		return false
	}
	if aliasConv != "" && aliasConv != targetConv {
		return false
	}
	if placeholderConv != "" && placeholderConv != targetConv {
		return false
	}
	return aliasConv == targetConv || placeholderConv == targetConv
}

func recordWireWatermarkTx(tx *sql.Tx, wireTmpID string, afterSeq, nowMS int64) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	if wireTmpID == "" || isSyntheticAliasWireID(wireTmpID) {
		return nil
	}
	_, err := tx.Exec(`
		INSERT INTO outgoing_wire_watermarks (wire_tmp_id, after_seq, retired, created_at)
		VALUES (?, ?, 0, ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			after_seq = CASE
				WHEN excluded.after_seq >= 0 THEN excluded.after_seq
				ELSE outgoing_wire_watermarks.after_seq
			END,
			retired = 0,
			created_at = CASE
				WHEN outgoing_wire_watermarks.created_at = 0 THEN excluded.created_at
				ELSE outgoing_wire_watermarks.created_at
			END
	`, wireTmpID, afterSeq, nowMS)
	return err
}

func markWireRetiredTx(tx *sql.Tx, wireTmpID string, nowMS int64) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	if wireTmpID == "" || isSyntheticAliasWireID(wireTmpID) {
		return nil
	}
	_, err := tx.Exec(`
		INSERT INTO outgoing_wire_watermarks (wire_tmp_id, after_seq, retired, created_at)
		VALUES (?, -1, 1, ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET retired = 1
	`, wireTmpID, nowMS)
	return err
}

func upsertRegisteredTmpAliasTx(tx *sql.Tx, wireTmpID, localMessageID, conversationID string, afterSeq, nowMS int64) error {
	if _, err := tx.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, provisional_msg_json, after_seq, created_at, matched_at)
		VALUES (?, ?, '', ?, '', '', ?, ?, 0)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			local_message_id = excluded.local_message_id,
			echoed_message_id = '',
			conversation_id = COALESCE(NULLIF(excluded.conversation_id, ''), outgoing_tmp_aliases.conversation_id),
			match_kind = '',
			provisional_msg_json = '',
			after_seq = excluded.after_seq,
			created_at = excluded.created_at,
			matched_at = 0
	`, wireTmpID, localMessageID, strings.TrimSpace(conversationID), afterSeq, nowMS); err != nil {
		return err
	}
	return recordWireWatermarkTx(tx, wireTmpID, afterSeq, nowMS)
}

func canReuseTmpPlaceholderIDTx(tx *sql.Tx, candidateID, conversationID string) (bool, error) {
	if !strings.HasPrefix(candidateID, "tmp_") {
		return false, nil
	}
	if strings.HasPrefix(candidateID, GoogleGeneratedPlaceholderPrefix) || strings.HasPrefix(candidateID, GoogleV2PlaceholderPrefix) {
		return false, nil
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE message_id = ?)`, candidateID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM outgoing_tmp_aliases WHERE local_message_id = ?)`, candidateID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM outgoing_send_keys WHERE message_id = ?)`, candidateID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM scheduled_messages WHERE sent_message_id = ? OR reply_to_id = ?)`, candidateID, candidateID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	var keyConvID, keyMsgID, keyStatus string
	err := tx.QueryRow(`
		SELECT conversation_id, message_id, status
		FROM outgoing_send_keys
		WHERE idempotency_key = ?
	`, candidateID).Scan(&keyConvID, &keyMsgID, &keyStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if conversationID != "" && keyConvID != conversationID {
		return false, nil
	}
	if keyMsgID != "" {
		return false, nil
	}
	return keyStatus == "" || keyStatus == OutgoingSendStatusSending, nil
}

// ReserveGoogleTmpAlias atomically selects a collision-free local placeholder
// message_id (reusing a fresh Web UI tmp_ key only when unowned in messages,
// outgoing_tmp_aliases, and outgoing_send_keys, otherwise allocating
// "tmp_om_"+wireTmpID) and registers wireTmpID -> local_message_id with the
// current ingest sequence watermark.
func (s *Store) ReserveGoogleTmpAlias(wireTmpID, candidateOrKey, conversationID string) (string, error) {
	return s.ReserveGoogleTmpAliasForSendKey(wireTmpID, candidateOrKey, "", conversationID)
}

// ReserveGoogleTmpAliasForSendKey reserves a Google placeholder alias like
// ReserveGoogleTmpAlias and, when sendKey is non-empty, atomically binds
// wireTmpID onto outgoing_send_keys.wire_id inside the same transaction
// (failing closed if sendKey does not name an unbound 'sending' row).
func (s *Store) ReserveGoogleTmpAliasForSendKey(wireTmpID, candidateOrKey, sendKey, conversationID string) (string, error) {
	wireTmpID = strings.TrimSpace(wireTmpID)
	candidateOrKey = strings.TrimSpace(candidateOrKey)
	sendKey = strings.TrimSpace(sendKey)
	conversationID = strings.TrimSpace(conversationID)
	if wireTmpID == "" {
		return "", errors.New("reserve google tmp alias: empty wireTmpID")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	if sendKey != "" {
		if err := bindOutgoingSendKeyWireIDExec(tx, sendKey, wireTmpID); err != nil {
			return "", err
		}
	}

	afterSeq, err := currentSequenceTx(tx, sequenceMessageIngest)
	if err != nil {
		return "", err
	}

	localID := GoogleGeneratedPlaceholderPrefix + wireTmpID
	if strings.HasPrefix(candidateOrKey, "tmp_") {
		safe, serr := canReuseTmpPlaceholderIDTx(tx, candidateOrKey, conversationID)
		if serr != nil {
			return "", serr
		}
		if safe {
			localID = candidateOrKey
		}
	}

	if strings.HasPrefix(localID, GoogleGeneratedPlaceholderPrefix) {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE message_id = ?)`, localID).Scan(&exists); err != nil {
			return "", err
		}
		if exists {
			return "", errors.New("reserve google tmp alias: generated placeholder id already exists")
		}
	}

	if err := upsertRegisteredTmpAliasTx(tx, wireTmpID, localID, conversationID, afterSeq, time.Now().UnixMilli()); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return localID, nil
}

// RegisterOutgoingTmpAlias maps a wire-level TmpID (UUID sent to Google
// Messages) to the local placeholder message_id stored in messages.db and
// snapshots the current ingest sequence watermark so out-of-order untagged echo
// detection only considers rows inserted after dispatch begins.
func (s *Store) RegisterOutgoingTmpAlias(wireTmpID, localMessageID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	localMessageID = strings.TrimSpace(localMessageID)
	if wireTmpID == "" || localMessageID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	afterSeq, err := currentSequenceTx(tx, sequenceMessageIngest)
	if err != nil {
		return err
	}
	if err := upsertRegisteredTmpAliasTx(tx, wireTmpID, localMessageID, "", afterSeq, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// EnsureOutgoingTmpAlias inserts a non-clobbering alias for projected outbox
// placeholders (e.g. V2Send replay on startup) without resetting an already
// recorded echoed_message_id.
func (s *Store) EnsureOutgoingTmpAlias(wireTmpID, localMessageID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	localMessageID = strings.TrimSpace(localMessageID)
	if wireTmpID == "" || localMessageID == "" {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, provisional_msg_json, after_seq, created_at, matched_at)
		VALUES (?, ?, '', COALESCE((SELECT conversation_id FROM messages WHERE message_id = ?), ''), '', '', -1, ?, 0)
		ON CONFLICT(wire_tmp_id) DO NOTHING
	`, wireTmpID, localMessageID, localMessageID, time.Now().UnixMilli())
	return err
}

// EnsureOutgoingTmpAliasEchoed records an echoed canonical message_id for an
// early wireTmpID whose local placeholder had not been projected/inserted yet,
// without clobbering any previously recorded echoed_message_id and reassigning
// any provisional heuristic claim on canonicalMessageID if necessary.
func (s *Store) EnsureOutgoingTmpAliasEchoed(wireTmpID, canonicalMessageID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	canonicalMessageID = strings.TrimSpace(canonicalMessageID)
	if wireTmpID == "" || canonicalMessageID == "" || wireTmpID == canonicalMessageID {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, _, err := s.claimExactTmpAliasTx(tx, wireTmpID, wireTmpID, canonicalMessageID, time.Now().UnixMilli(), false); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteOutgoingTmpAlias removes an alias for a send that failed or was
// rejected before reaching Google Messages.
func (s *Store) DeleteOutgoingTmpAlias(wireTmpID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	if wireTmpID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = ? AND echoed_message_id = ''`, wireTmpID)
	if err != nil {
		return err
	}
	if rows, rerr := res.RowsAffected(); rerr == nil && rows > 0 {
		if err := markWireRetiredTx(tx, wireTmpID, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetEchoedMessageIDForTmp returns the canonical message_id if a send's exact
// echo already arrived and reconciled localMessageID.
func (s *Store) GetEchoedMessageIDForTmp(localMessageID string) (string, error) {
	localMessageID = strings.TrimSpace(localMessageID)
	if localMessageID == "" {
		return "", nil
	}
	var echoedID string
	err := s.db.QueryRow(`
		SELECT echoed_message_id
		FROM outgoing_tmp_aliases
		WHERE local_message_id = ? AND echoed_message_id != '' AND match_kind = ?
		ORDER BY matched_at DESC, created_at DESC, rowid DESC
		LIMIT 1
	`, localMessageID, tmpMatchExact).Scan(&echoedID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return echoedID, err
}

func snapshotPlaceholderByIDTx(tx *sql.Tx, messageID string) (string, error) {
	var snap provisionalPlaceholderSnapshot
	err := tx.QueryRow(`
		SELECT m.message_id, m.conversation_id, m.sender_name, m.sender_number, m.body, m.timestamp_ms, m.status,
		       m.is_from_me, m.mentions_me, m.media_id, m.mime_type, m.decryption_key, m.reactions, m.reply_to_id,
		       IFNULL(m.source_platform, 'sms'), IFNULL(m.source_id, ''),
		       IFNULL(m.transcript, ''), IFNULL(m.transcribed_at, 0), IFNULL(m.transcript_model, ''),
		       COALESCE(s.ingest_seq, 0)
		FROM messages m
		LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
		WHERE m.message_id = ?
	`, messageID).Scan(
		&snap.MessageID, &snap.ConversationID, &snap.SenderName, &snap.SenderNumber, &snap.Body, &snap.TimestampMS, &snap.Status,
		&snap.IsFromMe, &snap.MentionsMe, &snap.MediaID, &snap.MimeType, &snap.DecryptionKey, &snap.Reactions, &snap.ReplyToID,
		&snap.SourcePlatform, &snap.SourceID,
		&snap.Transcript, &snap.TranscribedAtMS, &snap.TranscriptModel,
		&snap.IngestSeq,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(&snap)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func snapshotPlaceholderFromMessage(m *Message, ingestSeq int64) (string, error) {
	if m == nil || strings.TrimSpace(m.MessageID) == "" {
		return "", nil
	}
	snap := provisionalPlaceholderSnapshot{
		MessageID:       m.MessageID,
		ConversationID:  m.ConversationID,
		SenderName:      m.SenderName,
		SenderNumber:    m.SenderNumber,
		Body:            m.Body,
		TimestampMS:     m.TimestampMS,
		Status:          m.Status,
		IsFromMe:        m.IsFromMe,
		MentionsMe:      m.MentionsMe,
		MediaID:         m.MediaID,
		MimeType:        m.MimeType,
		DecryptionKey:   m.DecryptionKey,
		Reactions:       m.Reactions,
		ReplyToID:       m.ReplyToID,
		SourcePlatform:  m.SourcePlatform,
		SourceID:        m.SourceID,
		Transcript:      m.Transcript,
		TranscribedAtMS: m.TranscribedAtMS,
		TranscriptModel: m.TranscriptModel,
		IngestSeq:       ingestSeq,
	}
	encoded, err := json.Marshal(&snap)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (s *Store) restoreProvisionalPlaceholderTx(tx *sql.Tx, snapshotJSON string) (string, error) {
	if strings.TrimSpace(snapshotJSON) == "" {
		return "", nil
	}
	var snap provisionalPlaceholderSnapshot
	if err := json.Unmarshal([]byte(snapshotJSON), &snap); err != nil {
		return "", err
	}
	if strings.TrimSpace(snap.MessageID) == "" {
		return "", nil
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE message_id = ?)`, snap.MessageID).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return "", nil
	}
	seq := snap.IngestSeq
	if seq <= 0 {
		var err error
		seq, err = allocSequenceTx(tx, sequenceMessageIngest)
		if err != nil {
			return "", err
		}
	}
	restored := &Message{
		MessageID:       snap.MessageID,
		ConversationID:  snap.ConversationID,
		SenderName:      snap.SenderName,
		SenderNumber:    snap.SenderNumber,
		Body:            snap.Body,
		TimestampMS:     snap.TimestampMS,
		Status:          snap.Status,
		IsFromMe:        snap.IsFromMe,
		MentionsMe:      snap.MentionsMe,
		MediaID:         snap.MediaID,
		MimeType:        snap.MimeType,
		DecryptionKey:   snap.DecryptionKey,
		Reactions:       snap.Reactions,
		ReplyToID:       snap.ReplyToID,
		SourcePlatform:  snap.SourcePlatform,
		SourceID:        snap.SourceID,
		Transcript:      snap.Transcript,
		TranscribedAtMS: snap.TranscribedAtMS,
		TranscriptModel: snap.TranscriptModel,
	}
	if _, err := s.upsertMessageAndIndexStateTx(tx, restored, seq); err != nil {
		return "", err
	}
	if snap.Transcript != "" || snap.TranscribedAtMS != 0 || snap.TranscriptModel != "" {
		if _, err := tx.Exec(`
			UPDATE messages
			SET transcript = ?, transcribed_at = ?, transcript_model = ?
			WHERE message_id = ?
		`, snap.Transcript, snap.TranscribedAtMS, snap.TranscriptModel, snap.MessageID); err != nil {
			return "", err
		}
	}
	return restored.MessageID, nil
}

// claimExactTmpAliasTx marks wireTmpID as exact owner of canonicalID,
// reassigning any prior provisional claim on canonicalID or wireTmpID,
// restoring a displaced distinct placeholder row if needed, and retargeting
// durable local placeholder references to canonicalID.
func (s *Store) claimExactTmpAliasTx(tx *sql.Tx, wireTmpID, localID, canonicalID string, nowMS int64, allowRetireExactClaim bool) (restoredID string, claimed bool, err error) {
	wireTmpID = strings.TrimSpace(wireTmpID)
	localID = strings.TrimSpace(localID)
	canonicalID = strings.TrimSpace(canonicalID)
	if wireTmpID == "" || canonicalID == "" || wireTmpID == canonicalID {
		return "", false, nil
	}
	if localID == "" {
		localID = wireTmpID
	}

	var existingLocalID, currentEchoed, currentMatchKind string
	err = tx.QueryRow(`
		SELECT local_message_id, echoed_message_id, match_kind
		FROM outgoing_tmp_aliases
		WHERE wire_tmp_id = ?
	`, wireTmpID).Scan(&existingLocalID, &currentEchoed, &currentMatchKind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	// Preserve an already recorded authoritative exact echo for this wireTmpID.
	if currentEchoed != "" && currentEchoed != canonicalID && currentMatchKind == tmpMatchExact {
		return "", false, nil
	}
	effectiveLocalID := strings.TrimSpace(existingLocalID)
	if effectiveLocalID == "" {
		effectiveLocalID = localID
	}

	var ownerWireID, ownerLocalID, ownerMatchKind, ownerSnapshot string
	err = tx.QueryRow(`
		SELECT wire_tmp_id, local_message_id, match_kind, provisional_msg_json
		FROM outgoing_tmp_aliases
		WHERE echoed_message_id = ? AND echoed_message_id != '' AND wire_tmp_id != ?
	`, canonicalID, wireTmpID).Scan(&ownerWireID, &ownerLocalID, &ownerMatchKind, &ownerSnapshot)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	if ownerWireID != "" {
		if ownerMatchKind != tmpMatchProvisional {
			if !allowRetireExactClaim {
				// Expected-ID lookups and projections must never evict another send's
				// exact tagged claim on canonicalID after a Google ID reset.
				return "", false, nil
			}
			// A tagged echo with a newer wireTmpID proves Google reassigned
			// canonicalID (e.g. after a Bugle ID reset): retire the superseded
			// exact alias so the new claim can delete its placeholder cleanly.
			if err := markWireRetiredTx(tx, ownerWireID, nowMS); err != nil {
				return "", false, err
			}
			if _, err := tx.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, ownerWireID); err != nil {
				return "", false, err
			}
		} else {
			if err := clearAliasClaimTx(tx, ownerWireID); err != nil {
				return "", false, err
			}
			if ownerSnapshot != "" && ownerLocalID != effectiveLocalID {
				restoredID, err = s.restoreProvisionalPlaceholderTx(tx, ownerSnapshot)
				if err != nil {
					return "", false, err
				}
			}
		}
	}

	// Clear any stale synthetic/provisional claim that mapped effectiveLocalID
	// to a different canonical row so a later exact claim on that row cannot
	// restore effectiveLocalID alongside canonicalID.
	if effectiveLocalID != "" {
		staleRows, qerr := tx.Query(`
			SELECT wire_tmp_id
			FROM outgoing_tmp_aliases
			WHERE local_message_id = ?
				AND wire_tmp_id != ?
				AND match_kind = ?
		`, effectiveLocalID, wireTmpID, tmpMatchProvisional)
		if qerr != nil {
			return "", false, qerr
		}
		var staleWires []string
		for staleRows.Next() {
			var w string
			if serr := staleRows.Scan(&w); serr != nil {
				staleRows.Close()
				return "", false, serr
			}
			staleWires = append(staleWires, w)
		}
		if rerr := staleRows.Err(); rerr != nil {
			staleRows.Close()
			return "", false, rerr
		}
		staleRows.Close()
		for _, w := range staleWires {
			if err := clearAliasClaimTx(tx, w); err != nil {
				return "", false, err
			}
		}
	}

	_, err = tx.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, provisional_msg_json, after_seq, created_at, matched_at)
		VALUES (?, ?, ?, COALESCE((SELECT conversation_id FROM messages WHERE message_id = ?), ''), ?, '',
			COALESCE((SELECT w.after_seq FROM outgoing_wire_watermarks w WHERE w.wire_tmp_id = ? AND w.retired = 0 AND w.after_seq >= 0), -1),
			?, ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			local_message_id = CASE
				WHEN outgoing_tmp_aliases.local_message_id = '' THEN excluded.local_message_id
				ELSE outgoing_tmp_aliases.local_message_id
			END,
			conversation_id = CASE
				WHEN outgoing_tmp_aliases.conversation_id = '' THEN excluded.conversation_id
				ELSE outgoing_tmp_aliases.conversation_id
			END,
			echoed_message_id = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' OR outgoing_tmp_aliases.match_kind != ? THEN excluded.echoed_message_id
				ELSE outgoing_tmp_aliases.echoed_message_id
			END,
			match_kind = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' OR outgoing_tmp_aliases.match_kind != ? THEN excluded.match_kind
				ELSE outgoing_tmp_aliases.match_kind
			END,
			provisional_msg_json = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' OR outgoing_tmp_aliases.match_kind != ? THEN ''
				ELSE outgoing_tmp_aliases.provisional_msg_json
			END,
			after_seq = CASE
				WHEN outgoing_tmp_aliases.after_seq < 0 AND excluded.after_seq >= 0 THEN excluded.after_seq
				ELSE outgoing_tmp_aliases.after_seq
			END,
			matched_at = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' OR outgoing_tmp_aliases.match_kind != ? THEN excluded.matched_at
				ELSE outgoing_tmp_aliases.matched_at
			END
	`, wireTmpID, effectiveLocalID, canonicalID, canonicalID, tmpMatchExact, wireTmpID, nowMS, nowMS,
		tmpMatchExact, tmpMatchExact, tmpMatchExact, tmpMatchExact)
	if err != nil {
		return "", false, err
	}

	var recordedEchoed, recordedKind string
	if err := tx.QueryRow(`SELECT echoed_message_id, match_kind FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireTmpID).
		Scan(&recordedEchoed, &recordedKind); err != nil {
		return "", false, err
	}
	if recordedEchoed != canonicalID || recordedKind != tmpMatchExact {
		return "", false, nil
	}
	if err := promoteLocalMessageReferencesTx(tx, wireTmpID, effectiveLocalID, canonicalID); err != nil {
		return "", false, err
	}
	return restoredID, true, nil
}

func clearAliasClaimTx(tx *sql.Tx, wireTmpID string) error {
	if isSyntheticAliasWireID(wireTmpID) {
		_, err := tx.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireTmpID)
		return err
	}
	_, err := tx.Exec(`
		UPDATE outgoing_tmp_aliases
		SET echoed_message_id = '',
			match_kind = '',
			provisional_msg_json = '',
			matched_at = 0
		WHERE wire_tmp_id = ?
	`, wireTmpID)
	return err
}

func promoteLocalMessageReferencesTx(tx *sql.Tx, wireTmpID, localID, canonicalID string) error {
	if localID == "" || localID == canonicalID {
		return nil
	}
	var sharedPending bool
	if err := tx.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM outgoing_tmp_aliases
			WHERE local_message_id = ? AND wire_tmp_id != ? AND echoed_message_id = ''
		)
	`, localID, wireTmpID).Scan(&sharedPending); err != nil {
		return err
	}
	if sharedPending {
		return nil
	}
	targets := []string{localID}
	if localID == wireTmpID {
		if v2ID := GoogleV2PlaceholderID(wireTmpID); v2ID != "" && v2ID != localID {
			targets = append(targets, v2ID)
		}
	}
	for _, oldID := range targets {
		if err := migrateMessageReferencesTx(tx, oldID, canonicalID); err != nil {
			return err
		}
	}
	return nil
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func migrateMessageReferencesTx(tx *sql.Tx, oldID, newID string) error {
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	if oldID == "" || newID == "" || oldID == newID {
		return nil
	}
	if _, err := tx.Exec(`UPDATE outgoing_send_keys SET message_id = ? WHERE message_id = ?`, newID, oldID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE scheduled_messages SET sent_message_id = ? WHERE sent_message_id = ?`, newID, oldID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE scheduled_messages SET reply_to_id = ? WHERE reply_to_id = ?`, newID, oldID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET reply_to_id = ? WHERE reply_to_id = ?`, newID, oldID); err != nil {
		return err
	}
	return nil
}

func markTmpAliasProvisionalTx(tx *sql.Tx, fallbackWirePrefix, wireTmpID, localID, canonicalID, snapshotJSON string, nowMS int64) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	localID = strings.TrimSpace(localID)
	canonicalID = strings.TrimSpace(canonicalID)
	if canonicalID == "" || (wireTmpID == "" && localID == "") {
		return nil
	}
	if wireTmpID != "" {
		res, err := tx.Exec(`
			UPDATE outgoing_tmp_aliases
			SET echoed_message_id = ?,
				match_kind = ?,
				provisional_msg_json = ?,
				matched_at = ?
			WHERE wire_tmp_id = ? AND echoed_message_id = ''
		`, canonicalID, tmpMatchProvisional, snapshotJSON, nowMS, wireTmpID)
		if err != nil {
			return err
		}
		if updated, uerr := res.RowsAffected(); uerr == nil && updated > 0 {
			return nil
		}
	} else {
		res, err := tx.Exec(`
			UPDATE outgoing_tmp_aliases
			SET echoed_message_id = ?,
				match_kind = ?,
				provisional_msg_json = ?,
				matched_at = ?
			WHERE rowid = (
				SELECT rowid FROM outgoing_tmp_aliases
				WHERE local_message_id = ? AND echoed_message_id = ''
				ORDER BY after_seq ASC, created_at ASC, rowid ASC
				LIMIT 1
			)
		`, canonicalID, tmpMatchProvisional, snapshotJSON, nowMS, localID)
		if err != nil {
			return err
		}
		if updated, uerr := res.RowsAffected(); uerr == nil && updated > 0 {
			return nil
		}
	}

	insertWireID := wireTmpID
	if insertWireID == "" || fallbackWirePrefix != "" {
		insertWireID = fallbackWirePrefix + localID
	}
	if localID == "" {
		localID = wireTmpID
	}
	_, err := tx.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, conversation_id, match_kind, provisional_msg_json, after_seq, created_at, matched_at)
		VALUES (?, ?, ?, COALESCE((SELECT conversation_id FROM messages WHERE message_id = ?), ''), ?, ?, -1, ?, ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			conversation_id = CASE
				WHEN outgoing_tmp_aliases.conversation_id = '' THEN excluded.conversation_id
				ELSE outgoing_tmp_aliases.conversation_id
			END,
			echoed_message_id = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' THEN excluded.echoed_message_id
				ELSE outgoing_tmp_aliases.echoed_message_id
			END,
			match_kind = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' THEN excluded.match_kind
				ELSE outgoing_tmp_aliases.match_kind
			END,
			provisional_msg_json = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' THEN excluded.provisional_msg_json
				ELSE outgoing_tmp_aliases.provisional_msg_json
			END,
			matched_at = CASE
				WHEN outgoing_tmp_aliases.echoed_message_id = '' THEN excluded.matched_at
				ELSE outgoing_tmp_aliases.matched_at
			END
	`, insertWireID, localID, canonicalID, canonicalID, tmpMatchProvisional, snapshotJSON, nowMS, nowMS)
	return err
}

func forEachStringBatch(ids []string, batchSize int, fn func(placeholders string, args []any) error) error {
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		placeholders := strings.Repeat("?,", len(batch)-1) + "?"
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		if err := fn(placeholders, args); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) deleteTargetPlaceholderIDsTx(tx *sql.Tx, conversationID, canonicalID string, allowFailedNonTmp bool, candidateIDs ...string) ([]string, error) {
	seen := make(map[string]struct{}, len(candidateIDs))
	targets := make([]string, 0, len(candidateIDs))
	for _, id := range candidateIDs {
		id = strings.TrimSpace(id)
		if id == "" || id == canonicalID {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		targets = append(targets, id)
	}
	if len(targets) == 0 {
		return nil, nil
	}

	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" && strings.TrimSpace(canonicalID) != "" {
		_ = tx.QueryRow(`SELECT conversation_id FROM messages WHERE message_id = ?`, canonicalID).Scan(&conversationID)
		conversationID = strings.TrimSpace(conversationID)
	}

	var deletedIDs []string
	if err := forEachStringBatch(targets, tmpSQLBatchSize, func(placeholders string, args []any) error {
		query := `
			SELECT message_id
			FROM messages
			WHERE message_id IN (` + placeholders + `)
				AND is_from_me = 1
				AND IFNULL(source_platform, 'sms') IN ('', 'sms')
				AND (? = '' OR conversation_id = ?)
				AND (
					message_id GLOB 'tmp_*'
					OR (? != '' AND (status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')`
		if allowFailedNonTmp {
			query += ` OR status LIKE 'OUTGOING_FAILED%'`
		}
		query += `))
				)`
		fullArgs := append(args, conversationID, conversationID, conversationID)
		rows, err := tx.Query(query, fullArgs...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				rows.Close()
				return serr
			}
			deletedIDs = append(deletedIDs, id)
		}
		if rerr := rows.Err(); rerr != nil {
			rows.Close()
			return rerr
		}
		rows.Close()
		return nil
	}); err != nil {
		return nil, err
	}
	if len(deletedIDs) == 0 {
		return nil, nil
	}

	if err := forEachStringBatch(deletedIDs, tmpSQLBatchSize, func(placeholders string, args []any) error {
		_, derr := s.deleteMessages(tx, `message_id IN (`+placeholders+`)`, args...)
		return derr
	}); err != nil {
		return nil, err
	}
	return deletedIDs, nil
}

func (s *Store) resolveExactTmpPlaceholderTx(tx *sql.Tx, conversationID, wireTmpID, canonicalMessageID string, nowMS int64, allowRetireExactClaim bool) (deletedIDs []string, aliasMatched bool, claimed bool, restoredID string, err error) {
	wireTmpID = strings.TrimSpace(wireTmpID)
	canonicalMessageID = strings.TrimSpace(canonicalMessageID)
	if wireTmpID == "" || wireTmpID == canonicalMessageID {
		return nil, false, false, "", nil
	}

	var localID, aliasConv string
	if qerr := tx.QueryRow(`
		SELECT local_message_id, conversation_id
		FROM outgoing_tmp_aliases
		WHERE wire_tmp_id = ?
	`, wireTmpID).Scan(&localID, &aliasConv); qerr == nil {
		aliasMatched = true
		if conversationID != "" && aliasConv != "" && aliasConv != conversationID {
			return nil, true, false, "", nil
		}
	} else if !errors.Is(qerr, sql.ErrNoRows) {
		return nil, false, false, "", qerr
	}

	claimLocal := localID
	if claimLocal == "" {
		claimLocal = wireTmpID
	}
	if canonicalMessageID != "" {
		restoredID, claimed, err = s.claimExactTmpAliasTx(tx, wireTmpID, claimLocal, canonicalMessageID, nowMS, allowRetireExactClaim)
		if err != nil {
			return nil, false, false, "", err
		}
		if !claimed {
			return nil, aliasMatched, false, "", nil
		}
		if convID := strings.TrimSpace(conversationID); convID != "" && aliasConv == "" {
			if _, err := tx.Exec(`UPDATE outgoing_tmp_aliases SET conversation_id = ? WHERE wire_tmp_id = ? AND conversation_id = ''`, convID, wireTmpID); err != nil {
				return nil, false, false, "", err
			}
		}
	}

	deletedIDs, err = s.deleteTargetPlaceholderIDsTx(tx, conversationID, canonicalMessageID, false, wireTmpID, localID, GoogleV2PlaceholderID(wireTmpID))
	if err != nil {
		return nil, false, false, "", err
	}
	return deletedIDs, aliasMatched, claimed, restoredID, nil
}

// ResolveAndDeleteTmpPlaceholder removes any local placeholder row matching
// wireTmpID (directly or via outgoing_tmp_aliases) when Google echoes a sent
// message under canonicalMessageID, and marks the alias as echoed so an
// out-of-order RecordOutgoingMessage cannot re-insert a stale placeholder.
func (s *Store) ResolveAndDeleteTmpPlaceholder(wireTmpID, canonicalMessageID string) (deleted int64, aliasMatched bool, err error) {
	wireTmpID = strings.TrimSpace(wireTmpID)
	canonicalMessageID = strings.TrimSpace(canonicalMessageID)
	if wireTmpID == "" {
		return 0, false, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	deletedIDs, matched, _, _, err := s.resolveExactTmpPlaceholderTx(tx, "", wireTmpID, canonicalMessageID, time.Now().UnixMilli(), false)
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return int64(len(deletedIDs)), matched, nil
}

// StoreGoogleMessageAndReconcile atomically upserts m, optionally advances
// conversation recency, and reconciles any matching Google tmp_ placeholder
// within the same SQLite transaction.
func (s *Store) StoreGoogleMessageAndReconcile(m *Message, wireTmpID string, advanceRecency bool) (*GoogleReconcileResult, error) {
	return s.StoreGoogleLiveMessageAndReconcile(m, wireTmpID, advanceRecency, false)
}

// StoreGoogleLiveMessageAndReconcile behaves like StoreGoogleMessageAndReconcile
// and, when isLive is true, also marks the conversation unread (at least 1) if
// a newly inserted, incoming, content-bearing, non-tombstone message strictly
// advances the conversation's latest recency.
func (s *Store) StoreGoogleLiveMessageAndReconcile(m *Message, wireTmpID string, advanceRecency, isLive bool) (*GoogleReconcileResult, error) {
	res := &GoogleReconcileResult{}
	if m == nil {
		return res, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	res, err = s.storeGoogleMessageAndReconcileTx(tx, m, wireTmpID, advanceRecency, isLive)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return res, nil
}

// ReconcileGoogleEmptyStubStatus reconciles a contentless Google outgoing
// status update (such as OUTGOING_DELIVERED, OUTGOING_COMPLETE,
// OUTGOING_FAILED*, or OUTGOING_AWAITING_RETRY) when it matches a known
// attempt, alias, or existing Google outgoing message, returning handled=false
// for unrelated empty stubs so callers can drop them without inserting empty rows.
// It never calls storeGoogleMessageAndReconcileTx or overwrites body/conversation_id.
func (s *Store) ReconcileGoogleEmptyStubStatus(m *Message, wireTmpID string, advanceRecency bool) (bool, error) {
	if m == nil || !m.IsFromMe || m.MessageID == "" || strings.HasPrefix(m.MessageID, "tmp_") || !isGooglePlatform(m.SourcePlatform) {
		return false, nil
	}
	if bridge.ClassifySendEvidence(m.Status) == bridge.SendEvidenceNone {
		return false, nil
	}
	wireTmpID = strings.TrimSpace(wireTmpID)
	isTagged := wireTmpID != "" && wireTmpID != m.MessageID
	nowMS := time.Now().UnixMilli()

	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	beforeMsg, beforeIngestSeq, err := loadMessageWithSeqTx(tx, m.MessageID)
	if err != nil {
		return false, err
	}
	if beforeMsg != nil {
		if !beforeMsg.IsFromMe || !isGooglePlatform(beforeMsg.SourcePlatform) ||
			(beforeMsg.ConversationID != "" && m.ConversationID != "" && beforeMsg.ConversationID != m.ConversationID) {
			return false, nil
		}
	}

	var ownerWire, ownerKind string
	var ownerAfterSeq int64
	if err := tx.QueryRow(selectTmpAliasByEchoedIDSQL, m.MessageID).Scan(&ownerWire, &ownerKind, &ownerAfterSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	updateBeforeMsgInPlace := func(effectiveStatus string, nextTS int64) error {
		if effectiveStatus != beforeMsg.Status || nextTS != beforeMsg.TimestampMS {
			if _, err := tx.Exec(`UPDATE messages SET status = ?, timestamp_ms = ? WHERE message_id = ?`, effectiveStatus, nextTS, beforeMsg.MessageID); err != nil {
				return err
			}
		}
		if advanceRecency && beforeMsg.ConversationID != "" {
			recMsg := *beforeMsg
			recMsg.Status = effectiveStatus
			recMsg.TimestampMS = nextTS
			if err := advanceConversationRecencyTx(tx, &recMsg); err != nil {
				return err
			}
		}
		return nil
	}

	if isTagged {
		var wmAfterSeq int64
		var wmRetired int
		wmErr := tx.QueryRow(`SELECT after_seq, retired FROM outgoing_wire_watermarks WHERE wire_tmp_id = ?`, wireTmpID).Scan(&wmAfterSeq, &wmRetired)
		if wmErr != nil && !errors.Is(wmErr, sql.ErrNoRows) {
			return false, wmErr
		}
		hasWM := wmErr == nil
		if hasWM && wmRetired != 0 {
			return false, nil
		}

		var aliasLocalID, aliasEchoed, aliasKind, aliasConv string
		var aliasAfterSeq int64
		aliasErr := tx.QueryRow(`
			SELECT local_message_id, echoed_message_id, match_kind, conversation_id, after_seq
			FROM outgoing_tmp_aliases
			WHERE wire_tmp_id = ?
		`, wireTmpID).Scan(&aliasLocalID, &aliasEchoed, &aliasKind, &aliasConv, &aliasAfterSeq)
		if aliasErr != nil && !errors.Is(aliasErr, sql.ErrNoRows) {
			return false, aliasErr
		}
		aliasExists := aliasErr == nil

		var keyConv string
		keyErr := tx.QueryRow(`SELECT conversation_id FROM outgoing_send_keys WHERE wire_id = ? AND wire_id != ''`, wireTmpID).Scan(&keyConv)
		if keyErr != nil && !errors.Is(keyErr, sql.ErrNoRows) {
			return false, keyErr
		}
		keyExists := keyErr == nil
		knownAttempt := aliasExists || keyExists

		if knownAttempt {
			if m.ConversationID != "" && ((aliasConv != "" && aliasConv != m.ConversationID) || (keyConv != "" && keyConv != m.ConversationID)) {
				return false, nil
			}
			if beforeMsg != nil && beforeMsg.ConversationID != "" && ((aliasConv != "" && aliasConv != beforeMsg.ConversationID) || (keyConv != "" && keyConv != beforeMsg.ConversationID)) {
				return false, nil
			}
			if aliasExists && aliasEchoed != "" && aliasEchoed != m.MessageID && aliasKind == tmpMatchExact {
				return false, nil
			}
		}

		var incomingAfterSeq int64
		hasIncomingAfterSeq := false
		if aliasExists && aliasAfterSeq >= 0 {
			incomingAfterSeq = aliasAfterSeq
			hasIncomingAfterSeq = true
		} else if hasWM && wmRetired == 0 && wmAfterSeq >= 0 {
			incomingAfterSeq = wmAfterSeq
			hasIncomingAfterSeq = true
		}

		if beforeMsg != nil {
			if ownerWire != "" && ownerWire != wireTmpID && ownerKind != tmpMatchProvisional {
				// Another exact attempt already owns beforeMsg: a status-only stub
				// must never retire ownerWire or attach A's body to B.
				if knownAttempt && (!hasIncomingAfterSeq || ownerAfterSeq < 0 || incomingAfterSeq >= ownerAfterSeq) {
					if err := recordSendKeyDeliveryTx(tx, wireTmpID, "", m.Status, m.TimestampMS); err != nil {
						return false, err
					}
					if err := tx.Commit(); err != nil {
						return false, err
					}
					return true, nil
				}
				return false, nil
			}

			sameLogicalMsg := false
			if ownerWire == wireTmpID && ownerKind != tmpMatchProvisional {
				sameLogicalMsg = isSameGoogleMessageForStatusUpdateWithOwner(beforeMsg, m, true)
			} else if knownAttempt {
				sameLogicalMsg = hasIncomingAfterSeq && beforeIngestSeq > incomingAfterSeq && isSameGoogleMessageForStatusUpdateWithOwner(beforeMsg, m, false)
			} else if ownerWire == "" {
				// Phone-originated message already stored without an OpenMessage alias.
				sameLogicalMsg = isSameGoogleMessageForStatusUpdateWithOwner(beforeMsg, m, false)
			}
			if !sameLogicalMsg {
				if knownAttempt && keyExists && (!hasIncomingAfterSeq || beforeIngestSeq <= incomingAfterSeq) {
					// Known attempt received a status-only stub whose canonical ID
					// currently holds an older unrelated message: record wire
					// evidence without associating or mutating beforeMsg.
					if err := recordSendKeyDeliveryTx(tx, wireTmpID, "", m.Status, m.TimestampMS); err != nil {
						return false, err
					}
					if err := tx.Commit(); err != nil {
						return false, err
					}
					return true, nil
				}
				return false, nil
			}

			if knownAttempt && (ownerWire != wireTmpID || ownerKind == tmpMatchProvisional) {
				if _, _, claimed, _, rerr := s.resolveExactTmpPlaceholderTx(tx, firstNonEmptyString(m.ConversationID, beforeMsg.ConversationID, aliasConv, keyConv), wireTmpID, m.MessageID, nowMS, false); rerr != nil {
					return false, rerr
				} else if !claimed {
					return false, nil
				}
				if convID := firstNonEmptyString(m.ConversationID, beforeMsg.ConversationID, aliasConv, keyConv); convID != "" {
					if _, err := tx.Exec(`UPDATE outgoing_tmp_aliases SET conversation_id = ? WHERE wire_tmp_id = ? AND conversation_id = ''`, convID, wireTmpID); err != nil {
						return false, err
					}
				}
			}

			effectiveStatus := strongerGoogleOutgoingStatus(beforeMsg.Status, m.Status, beforeMsg.TimestampMS, m.TimestampMS)
			nextTS := beforeMsg.TimestampMS
			if effectiveStatus == m.Status && m.TimestampMS > nextTS {
				nextTS = m.TimestampMS
			}
			if err := updateBeforeMsgInPlace(effectiveStatus, nextTS); err != nil {
				return false, err
			}
			if knownAttempt {
				if err := recordSendKeyDeliveryTx(tx, wireTmpID, m.MessageID, effectiveStatus, nextTS); err != nil {
					return false, err
				}
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return true, nil
		}

		// beforeMsg == nil: no canonical row in messages yet.
		if !knownAttempt {
			return false, nil
		}
		if ownerWire != "" && ownerWire != wireTmpID && ownerKind != tmpMatchProvisional {
			if hasIncomingAfterSeq && ownerAfterSeq >= 0 && incomingAfterSeq < ownerAfterSeq {
				return false, nil
			}
			if err := recordSendKeyDeliveryTx(tx, wireTmpID, "", m.Status, m.TimestampMS); err != nil {
				return false, err
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return true, nil
		}
		if _, claimed, cerr := s.claimExactTmpAliasTx(tx, wireTmpID, firstNonEmptyString(aliasLocalID, wireTmpID), m.MessageID, nowMS, false); cerr != nil {
			return false, cerr
		} else if !claimed {
			return false, nil
		}
		if convID := firstNonEmptyString(m.ConversationID, aliasConv, keyConv); convID != "" {
			if _, err := tx.Exec(`UPDATE outgoing_tmp_aliases SET conversation_id = ? WHERE wire_tmp_id = ? AND conversation_id = ''`, convID, wireTmpID); err != nil {
				return false, err
			}
		}
		if err := recordSendKeyDeliveryTx(tx, wireTmpID, m.MessageID, m.Status, m.TimestampMS); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}

	// Untagged contentless stub.
	if beforeMsg != nil {
		hasExactOwner := ownerWire != "" && ownerKind == tmpMatchExact
		if !isSameGoogleMessageForStatusUpdateWithOwner(beforeMsg, m, hasExactOwner) {
			return false, nil
		}
		effectiveStatus := strongerGoogleOutgoingStatus(beforeMsg.Status, m.Status, beforeMsg.TimestampMS, m.TimestampMS)
		nextTS := beforeMsg.TimestampMS
		if effectiveStatus == m.Status && m.TimestampMS > nextTS {
			nextTS = m.TimestampMS
		}
		if err := updateBeforeMsgInPlace(effectiveStatus, nextTS); err != nil {
			return false, err
		}
		if hasExactOwner {
			if err := recordSendKeyDeliveryTx(tx, ownerWire, m.MessageID, effectiveStatus, nextTS); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}

	var matchedWireID string
	if err := tx.QueryRow(`
		SELECT a.wire_tmp_id
		FROM outgoing_tmp_aliases a
		JOIN outgoing_send_keys k ON k.wire_id = a.wire_tmp_id
		WHERE (
			(a.echoed_message_id = ? AND a.echoed_message_id != '' AND a.match_kind = ?)
			OR (a.expected_remote_id = ? AND a.expected_remote_id != '' AND a.echoed_message_id = '')
		)
			AND k.wire_id != ''
			AND (? = '' OR a.conversation_id = '' OR a.conversation_id = ?)
		ORDER BY a.matched_at DESC, a.created_at DESC, a.rowid DESC
		LIMIT 1
	`, m.MessageID, tmpMatchExact, m.MessageID, m.ConversationID, m.ConversationID).Scan(&matchedWireID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if matchedWireID != "" {
		if err := recordSendKeyDeliveryTx(tx, matchedWireID, m.MessageID, m.Status, m.TimestampMS); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func loadMessageWithSeqTx(tx *sql.Tx, messageID string) (*Message, int64, error) {
	msg, err := loadMessageByIDTx(tx, messageID)
	if err != nil || msg == nil {
		return msg, 0, err
	}
	var ingestSeq int64
	if err := tx.QueryRow(`
		SELECT COALESCE(m.thumbnail_media_id, ''), COALESCE(s.ingest_seq, 0)
		FROM messages m
		LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
		WHERE m.message_id = ?
	`, messageID).Scan(&msg.ThumbnailMediaID, &ingestSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}
	return msg, ingestSeq, nil
}

func (s *Store) storeGoogleMessageAndReconcileTx(tx *sql.Tx, m *Message, wireTmpID string, advanceRecency, isLive bool) (*GoogleReconcileResult, error) {
	res := &GoogleReconcileResult{}
	if googleTextForSavedID(m) {
		_, _, saved, err := storedMessageBodyAndRowIDTx(tx, savedMessageID(m))
		if err != nil {
			return nil, err
		}
		if saved {
			return &GoogleReconcileResult{SavedReplay: true}, nil
		}
	}
	wireTmpID = strings.TrimSpace(wireTmpID)
	isCanonicalID := m.MessageID != "" && !strings.HasPrefix(m.MessageID, "tmp_")
	checkReconcile := m.IsFromMe && isCanonicalID
	isTagged := checkReconcile && wireTmpID != "" && wireTmpID != m.MessageID

	var (
		beforeMsg            *Message
		beforeIngestSeq      int64
		currentOwnerWireID   string
		currentOwnerKind     string
		currentOwnerAfterSeq int64
		allowRetireExact     bool
		wmAfterSeq           int64
		wmRetired            int
		hasWM                bool
	)
	if isCanonicalID {
		var err error
		beforeMsg, beforeIngestSeq, err = loadMessageWithSeqTx(tx, m.MessageID)
		if err != nil {
			return nil, err
		}
		if err := tx.QueryRow(selectTmpAliasByEchoedIDSQL, m.MessageID).Scan(&currentOwnerWireID, &currentOwnerKind, &currentOwnerAfterSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if !m.IsFromMe && isCanonicalID && beforeMsg != nil && currentOwnerWireID != "" && currentOwnerKind == tmpMatchExact {
		if m.TimestampMS > 0 && beforeMsg.TimestampMS > 0 && m.TimestampMS <= beforeMsg.TimestampMS {
			// Demonstrably older incoming backfill frame reusing canon_X:
			// preserve the current exact owner and message.
			return res, nil
		}
	}
	if checkReconcile && isTagged {
		wmErr := tx.QueryRow(`
			SELECT after_seq, retired
			FROM outgoing_wire_watermarks
			WHERE wire_tmp_id = ?
		`, wireTmpID).Scan(&wmAfterSeq, &wmRetired)
		if wmErr != nil && !errors.Is(wmErr, sql.ErrNoRows) {
			return nil, wmErr
		}
		hasWM = wmErr == nil

		if currentOwnerWireID != "" && currentOwnerWireID != wireTmpID && currentOwnerKind != tmpMatchProvisional {
			var err error
			allowRetireExact, err = s.canRetireExactTmpOwnerTx(tx, wireTmpID, currentOwnerAfterSeq, m, beforeMsg)
			if err != nil {
				return nil, err
			}
			if !allowRetireExact {
				// Superseded earlier send replaying an echo onto a canonical ID
				// now owned by a newer exact claim: skip upsert, placeholder
				// deletion, alias mutation, and delivery evidence recording.
				return res, nil
			}
		} else if beforeMsg != nil && hasWM && wmRetired != 0 {
			// Retained retirement evidence blocks conflicting tagged frames from
			// overwriting canon_X even when canon_X currently has no exact owner.
			return res, nil
		}
	}

	mToStore := m
	effectiveStatus := m.Status
	sameLogicalMsg := false
	hasExactOwner := currentOwnerWireID != "" && currentOwnerKind == tmpMatchExact
	if checkReconcile {
		if beforeMsg != nil {
			if isTagged {
				if currentOwnerWireID == wireTmpID && currentOwnerKind != tmpMatchProvisional {
					sameLogicalMsg = true
				} else if (currentOwnerWireID == "" || currentOwnerKind == tmpMatchProvisional) &&
					isSameGoogleMessageForStatusUpdateWithOwner(beforeMsg, m, false) {
					var incomingAfterSeq int64
					hasIncomingAfterSeq := false
					if err := tx.QueryRow(`SELECT after_seq FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireTmpID).Scan(&incomingAfterSeq); err == nil {
						hasIncomingAfterSeq = true
					} else if !errors.Is(err, sql.ErrNoRows) {
						return nil, err
					}
					if (!hasIncomingAfterSeq || incomingAfterSeq < 0) && hasWM && wmRetired == 0 && wmAfterSeq >= 0 {
						incomingAfterSeq = wmAfterSeq
						hasIncomingAfterSeq = true
					}
					if hasIncomingAfterSeq && incomingAfterSeq >= 0 && beforeIngestSeq > incomingAfterSeq {
						sameLogicalMsg = true
					}
				}
			} else {
				sameLogicalMsg = isSameGoogleMessageForStatusUpdateWithOwner(beforeMsg, m, hasExactOwner)
			}
			if sameLogicalMsg {
				effectiveStatus = strongerGoogleOutgoingStatus(beforeMsg.Status, m.Status, beforeMsg.TimestampMS, m.TimestampMS)
				if effectiveStatus != m.Status || (effectiveStatus == beforeMsg.Status && beforeMsg.TimestampMS > m.TimestampMS) {
					copyMsg := *m
					copyMsg.Status = effectiveStatus
					if effectiveStatus == beforeMsg.Status && beforeMsg.TimestampMS > 0 {
						copyMsg.TimestampMS = beforeMsg.TimestampMS
					}
					mToStore = &copyMsg
				}
			}
		} else if isTagged {
			if currentOwnerWireID == "" || currentOwnerWireID == wireTmpID {
				var rerr error
				mToStore, effectiveStatus, rerr = reconcileGoogleStatusWithSendKeyTx(tx, wireTmpID, m)
				if rerr != nil {
					return nil, rerr
				}
			}
		} else if hasExactOwner {
			compatible, olderBackfill, cerr := s.isCompatibleExactOwnerPlaceholderTx(tx, currentOwnerWireID, m)
			if cerr != nil {
				return nil, cerr
			}
			if olderBackfill {
				return res, nil
			}
			if compatible {
				sameLogicalMsg = true
				var rerr error
				mToStore, effectiveStatus, rerr = reconcileGoogleStatusWithSendKeyTx(tx, currentOwnerWireID, m)
				if rerr != nil {
					return nil, rerr
				}
			}
		}
	}

	if checkReconcile && !isTagged && beforeMsg != nil && currentOwnerWireID != "" && currentOwnerKind == tmpMatchExact && !sameLogicalMsg {
		if m.TimestampMS > 0 && beforeMsg.TimestampMS > 0 && m.TimestampMS <= beforeMsg.TimestampMS {
			// Demonstrably older conflicting untagged frame (e.g. backfill copy
			// of a superseded send): preserve the current exact owner and message.
			return res, nil
		}
	}

	state, err := s.upsertMessageAndIndexStateTx(tx, mToStore, 0)
	if err != nil {
		return nil, err
	}
	if state.SavedReplay {
		return &GoogleReconcileResult{SavedReplay: true}, nil
	}
	if advanceRecency {
		// A number that the store already holds never marks the chat unread. After a
		// change of phone it can belong to another message, but nothing here tells a
		// new message from an old one that comes again with a corrected time.
		if isLive && !state.Existed && shouldMarkLiveGoogleIncomingUnread(mToStore) {
			if err := advanceConversationRecencyAndMarkUnreadTx(tx, mToStore); err != nil {
				return nil, err
			}
		} else if err := advanceConversationRecencyTx(tx, mToStore); err != nil {
			return nil, err
		}
	}

	nowMS := time.Now().UnixMilli()
	if !m.IsFromMe && isCanonicalID {
		if _, err := tx.Exec(`
			UPDATE outgoing_wire_watermarks
			SET retired = 1
			WHERE wire_tmp_id IN (
				SELECT wire_tmp_id FROM outgoing_tmp_aliases
				WHERE echoed_message_id = ? AND echoed_message_id != '' AND match_kind = ?
			)
		`, m.MessageID, tmpMatchExact); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(deleteExactTmpAliasByEchoedIDSQL, m.MessageID, tmpMatchExact); err != nil {
			return nil, err
		}
	}

	collectEditCandidates := func() {
		if !advanceRecency || state.Existed || wireTmpID != "" || res.MatchedAlias || !isSettledGoogleText(m) {
			return
		}
		if candidates, cerr := googleEditCandidatesTx(tx, m); cerr == nil {
			res.EditCandidates = candidates
		}
	}

	if checkReconcile {
		if isTagged {
			deletedIDs, aliasMatched, claimed, restoredID, rerr := s.resolveExactTmpPlaceholderTx(tx, m.ConversationID, wireTmpID, m.MessageID, nowMS, allowRetireExact)
			if rerr != nil {
				return nil, rerr
			}
			if claimed {
				if err := recordSendKeyDeliveryTx(tx, wireTmpID, m.MessageID, effectiveStatus, mToStore.TimestampMS); err != nil {
					return nil, err
				}
			}
			res.DeletedPlaceholderIDs = deletedIDs
			res.MatchedAlias = aliasMatched && claimed
			res.RestoredPlaceholderID = restoredID
			if !aliasMatched && len(deletedIDs) == 0 && claimed {
				res.RecordedEarlyAlias = true
			}
			return res, nil
		}

		conflictingUntaggedReuse := false
		if currentOwnerWireID != "" && currentOwnerKind == tmpMatchExact {
			if sameLogicalMsg {
				if beforeMsg == nil {
					deletedIDs, aliasMatched, claimed, restoredID, rerr := s.resolveExactTmpPlaceholderTx(tx, m.ConversationID, currentOwnerWireID, m.MessageID, nowMS, false)
					if rerr != nil {
						return nil, rerr
					}
					if claimed {
						if err := recordSendKeyDeliveryTx(tx, currentOwnerWireID, m.MessageID, effectiveStatus, mToStore.TimestampMS); err != nil {
							return nil, err
						}
					}
					res.DeletedPlaceholderIDs = deletedIDs
					res.MatchedAlias = aliasMatched && claimed
					res.RestoredPlaceholderID = restoredID
					return res, nil
				}
				if err := recordSendKeyDeliveryTx(tx, currentOwnerWireID, m.MessageID, effectiveStatus, mToStore.TimestampMS); err != nil {
					return nil, err
				}
			} else {
				conflictingUntaggedReuse = true
				// Google reused canonical MessageID for a different untagged
				// message: retire the stale exact alias without altering the
				// older send's delivery_status.
				if err := markWireRetiredTx(tx, currentOwnerWireID, nowMS); err != nil {
					return nil, err
				}
				if _, err := tx.Exec(`
					DELETE FROM outgoing_tmp_aliases
					WHERE wire_tmp_id = ? AND echoed_message_id = ? AND echoed_message_id != '' AND match_kind = ?
				`, currentOwnerWireID, m.MessageID, tmpMatchExact); err != nil {
					return nil, err
				}
			}
		}

		// Untagged arrival: check authoritative V2 expected_remote_id within the same conversation before heuristic fallback.
		var expectedWireID string
		qrows, err := tx.Query(selectExpectedTmpAliasByRemoteIDSQL, m.MessageID)
		if err != nil {
			return nil, err
		}
		for qrows.Next() {
			var wireID, aliasConv, placeholderConv string
			if serr := qrows.Scan(&wireID, &aliasConv, &placeholderConv); serr != nil {
				qrows.Close()
				return nil, serr
			}
			if expectedAliasMatchesConversation(aliasConv, placeholderConv, m.ConversationID) {
				expectedWireID = wireID
				break
			}
		}
		if rerr := qrows.Err(); rerr != nil {
			qrows.Close()
			return nil, rerr
		}
		qrows.Close()
		if expectedWireID != "" && (conflictingUntaggedReuse || beforeMsg != nil) {
			ok, cerr := corroboratesExpectedAliasTx(tx, expectedWireID, m)
			if cerr != nil {
				return nil, cerr
			}
			if !ok && beforeMsg != nil && !hasMatchableTmpContent(m.Body, m.MimeType) {
				ok, cerr = corroboratesExpectedAliasTx(tx, expectedWireID, beforeMsg)
				if cerr != nil {
					return nil, cerr
				}
			}
			if !ok {
				if beforeMsg != nil || (conflictingUntaggedReuse && hasMatchableTmpContent(m.Body, m.MimeType)) {
					if _, uerr := tx.Exec(`
						UPDATE outgoing_tmp_aliases
						SET expected_remote_id = ''
						WHERE wire_tmp_id = ? AND expected_remote_id = ? AND echoed_message_id = ''
					`, expectedWireID, m.MessageID); uerr != nil {
						return nil, uerr
					}
				}
				expectedWireID = ""
			}
		}
		if expectedWireID != "" {
			deletedIDs, aliasMatched, claimed, restoredID, rerr := s.resolveExactTmpPlaceholderTx(tx, m.ConversationID, expectedWireID, m.MessageID, nowMS, false)
			if rerr != nil {
				return nil, rerr
			}
			res.DeletedPlaceholderIDs = deletedIDs
			res.MatchedAlias = aliasMatched && claimed
			res.RestoredPlaceholderID = restoredID
			collectEditCandidates()
			return res, nil
		}

		mergedMsg, merr := loadMessageByIDTx(tx, m.MessageID)
		if merr != nil {
			return nil, merr
		}
		if mergedMsg == nil {
			mergedMsg = m
		}
		shouldTryFallback := state.NewlyReconcilable
		if !shouldTryFallback && tmpMatchFieldsChanged(beforeMsg, mergedMsg) {
			claimed, cerr := hasEchoedAliasForCanonicalTx(tx, mergedMsg.MessageID)
			if cerr != nil {
				return nil, cerr
			}
			if !claimed && isConfirmedGoogleOutgoingStatus(mergedMsg.Status) && hasMatchableTmpContent(mergedMsg.Body, mergedMsg.MimeType) {
				shouldTryFallback = true
			}
		}
		if shouldTryFallback {
			deletedID, ferr := s.matchUnpairedTmpPlaceholderTx(tx, mergedMsg, state.IngestSeq, nowMS)
			if ferr != nil {
				return nil, ferr
			}
			if deletedID != "" {
				res.MatchedFallback = true
				res.DeletedPlaceholderIDs = []string{deletedID}
			}
		}
	}

	collectEditCandidates()
	return res, nil
}

func isSettledGoogleText(m *Message) bool {
	if m.SourcePlatform != "sms" || m.ConversationID == "" || m.MessageID == "" ||
		strings.HasPrefix(m.MessageID, "tmp_") || strings.HasPrefix(m.MessageID, savedMessagePrefix) ||
		strings.TrimSpace(m.Body) == "" || m.MediaID != "" || m.MimeType != "" {
		return false
	}
	if m.IsFromMe {
		return isConfirmedGoogleOutgoingStatus(m.Status)
	}
	return m.Status == "INCOMING_COMPLETE" && strings.TrimSpace(m.SenderNumber) != ""
}

// The phone gives an edit a fresh ID, usually one millisecond after the original.
func googleEditCandidatesTx(tx *sql.Tx, m *Message) ([]*Message, error) {
	rows, err := tx.Query(`SELECT `+messageColumns+` FROM messages
		WHERE message_id IS NOT NULL AND message_id != '' AND message_id NOT LIKE 'saved:%'
		AND conversation_id = ? AND timestamp_ms BETWEEN ? AND ?
		AND is_from_me = ? AND (is_from_me = 1 OR sender_number = ?) AND replaced_by = ''
		AND NOT (`+unpairedTmpPlaceholderPredicate+`)`,
		m.ConversationID, m.TimestampMS-10, m.TimestampMS-1, m.IsFromMe, m.SenderNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(candidates, func(row *Message) bool { return !isSettledGoogleText(row) }), nil
}

func (s *Store) MarkGoogleMessageReplaced(original *Message, replacementID string) (bool, error) {
	result, err := s.db.Exec(`UPDATE messages SET replaced_by = ?
		WHERE message_id = ? AND conversation_id = ? AND timestamp_ms = ? AND body = ? AND replaced_by = ''`,
		replacementID, original.MessageID, original.ConversationID, original.TimestampMS, original.Body)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func corroboratesExpectedAliasTx(tx *sql.Tx, wireID string, m *Message) (bool, error) {
	if m == nil || !hasMatchableTmpContent(m.Body, m.MimeType) || m.TimestampMS <= 0 {
		return false, nil
	}
	var localID string
	if err := tx.QueryRow(`SELECT local_message_id FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireID).Scan(&localID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	candIDs := []string{wireID}
	if localID != "" && localID != wireID {
		candIDs = append(candIDs, localID)
	}
	if v2ID := GoogleV2PlaceholderID(wireID); v2ID != "" && v2ID != wireID && v2ID != localID {
		candIDs = append(candIDs, v2ID)
	}
	placeholders := strings.Repeat("?,", len(candIDs)-1) + "?"
	args := make([]any, 0, len(candIDs)+1)
	for _, id := range candIDs {
		args = append(args, id)
	}
	args = append(args, m.ConversationID)
	rows, err := tx.Query(`
		SELECT message_id, conversation_id, body, timestamp_ms, mime_type, reply_to_id, 0
		FROM messages
		WHERE message_id IN (`+placeholders+`)
			AND conversation_id = ?
			AND is_from_me = 1
			AND IFNULL(source_platform, 'sms') IN ('', 'sms')
	`, args...)
	if err != nil {
		return false, err
	}
	cands, err := scanTmpCandidates(rows)
	if err != nil {
		return false, err
	}
	canon := tmpCandidateFromMessage(m)
	for _, cand := range cands {
		if tmpMatchesCanonical(cand, canon) {
			return true, nil
		}
	}
	return false, nil
}

func loadMessageByIDTx(tx *sql.Tx, messageID string) (*Message, error) {
	if strings.TrimSpace(messageID) == "" {
		return nil, nil
	}
	m, err := scanMessageRow(tx.QueryRow(`SELECT `+messageColumns+` FROM messages WHERE message_id = ?`, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return m, err
}

func googleDeliveredStatusRank(status string) int {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "OUTGOING_COMPLETE":
		return 1
	case "OUTGOING_DELIVERED":
		return 2
	case "OUTGOING_DISPLAYED", "OUTGOING_READ":
		return 3
	default:
		return 0
	}
}

func strongerGoogleOutgoingStatus(prev, next string, prevTS, nextTS int64) string {
	prevRank := googleDeliveredStatusRank(prev)
	nextRank := googleDeliveredStatusRank(next)
	if prevRank > 0 && prevRank >= nextRank {
		return prev
	}
	if bridge.ClassifySendEvidence(prev) == bridge.SendEvidenceDelivered &&
		bridge.ClassifySendEvidence(next) != bridge.SendEvidenceDelivered {
		return prev
	}
	olderSnapshot := prevTS > 0 && nextTS > 0 && nextTS < prevTS
	if bridge.ClassifySendEvidence(prev) == bridge.SendEvidenceFailed {
		if bridge.ClassifySendEvidence(next) == bridge.SendEvidenceDelivered {
			return next
		}
		if bridge.IsRetryingSendStatus(next) && !olderSnapshot {
			return next
		}
		return prev
	}
	if bridge.IsRetryingSendStatus(prev) {
		if bridge.ClassifySendEvidence(next) == bridge.SendEvidenceDelivered {
			return next
		}
		if bridge.ClassifySendEvidence(next) == bridge.SendEvidenceFailed {
			if olderSnapshot {
				return prev
			}
			return next
		}
		if bridge.ClassifySendEvidence(next) == bridge.SendEvidenceSending && (!bridge.IsRetryingSendStatus(next) || olderSnapshot) {
			return prev
		}
	}
	return next
}

func isGooglePlatform(platform string) bool {
	p := strings.TrimSpace(platform)
	return p == "" || p == "sms"
}

func isSameGoogleMessageForStatusUpdate(before, incoming *Message) bool {
	return isSameGoogleMessageForStatusUpdateWithOwner(before, incoming, false)
}

func googleMediaMatches(before, incoming *Message) bool {
	if before.MediaID != "" && incoming.MediaID != "" && before.MediaID != incoming.MediaID {
		if before.ThumbnailMediaID != "" && incoming.ThumbnailMediaID != "" && before.ThumbnailMediaID != incoming.ThumbnailMediaID {
			return false
		}
		if incoming.ThumbnailMediaID != "" && incoming.ThumbnailMediaID != before.MediaID && incoming.ThumbnailMediaID != before.ThumbnailMediaID {
			return false
		}
		beforeWasThumb := before.ThumbnailMediaID != "" && before.MediaID == before.ThumbnailMediaID
		incomingHasSameThumb := incoming.ThumbnailMediaID != "" && incoming.ThumbnailMediaID == before.MediaID
		if !beforeWasThumb && !incomingHasSameThumb {
			return false
		}
	}
	return true
}

func googleMessageMetadataMatches(before, incoming *Message) bool {
	if before == nil || incoming == nil {
		return false
	}
	if !before.IsFromMe || !incoming.IsFromMe {
		return false
	}
	if !isGooglePlatform(before.SourcePlatform) || !isGooglePlatform(incoming.SourcePlatform) {
		return false
	}
	if before.ConversationID != "" && incoming.ConversationID != "" && before.ConversationID != incoming.ConversationID {
		return false
	}
	if !googleMediaMatches(before, incoming) {
		return false
	}
	if r1, r2 := strings.TrimSpace(before.ReplyToID), strings.TrimSpace(incoming.ReplyToID); r1 != "" && r2 != "" && r1 != r2 {
		return false
	}
	if hasMatchableTmpContent(before.Body, before.MimeType) && hasMatchableTmpContent(incoming.Body, incoming.MimeType) {
		if strings.TrimSpace(before.Body) != strings.TrimSpace(incoming.Body) {
			return false
		}
		if normalizeTmpMime(before.MimeType) != normalizeTmpMime(incoming.MimeType) {
			return false
		}
	}
	return true
}

func reconcileGoogleStatusWithSendKeyTx(tx *sql.Tx, wireID string, m *Message) (*Message, string, error) {
	if m == nil {
		return nil, "", nil
	}
	wireID = strings.TrimSpace(wireID)
	if wireID == "" {
		return m, m.Status, nil
	}
	var deliveryStatus string
	var evidenceTS int64
	err := tx.QueryRow(`
		SELECT delivery_status, evidence_ts_ms
		FROM outgoing_send_keys
		WHERE wire_id = ? AND wire_id != ''
	`, wireID).Scan(&deliveryStatus, &evidenceTS)
	if errors.Is(err, sql.ErrNoRows) {
		return m, m.Status, nil
	}
	if err != nil {
		return nil, "", err
	}
	var priorStatus string
	switch deliveryStatus {
	case OutgoingSendDeliveryDelivered:
		priorStatus = "OUTGOING_DELIVERED"
	case OutgoingSendDeliveryFailed:
		priorStatus = "OUTGOING_FAILED_GENERIC"
	case OutgoingSendDeliveryRetrying:
		priorStatus = "OUTGOING_AWAITING_RETRY"
	default:
		return m, m.Status, nil
	}
	effectiveStatus := strongerGoogleOutgoingStatus(priorStatus, m.Status, evidenceTS, m.TimestampMS)
	if effectiveStatus != m.Status || (effectiveStatus == priorStatus && evidenceTS > m.TimestampMS) {
		copyMsg := *m
		copyMsg.Status = effectiveStatus
		if effectiveStatus == priorStatus && evidenceTS > m.TimestampMS {
			copyMsg.TimestampMS = evidenceTS
		}
		return &copyMsg, effectiveStatus, nil
	}
	return m, effectiveStatus, nil
}

func (s *Store) isCompatibleExactOwnerPlaceholderTx(tx *sql.Tx, ownerWireID string, m *Message) (compatible bool, olderBackfill bool, err error) {
	var aliasLocalID, aliasConv string
	if err := tx.QueryRow(`
		SELECT local_message_id, conversation_id
		FROM outgoing_tmp_aliases
		WHERE wire_tmp_id = ?
	`, ownerWireID).Scan(&aliasLocalID, &aliasConv); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, false, nil
		}
		return false, false, err
	}
	var keyConv string
	if err := tx.QueryRow(`
		SELECT conversation_id
		FROM outgoing_send_keys
		WHERE wire_id = ? AND wire_id != ''
	`, ownerWireID).Scan(&keyConv); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, false, err
	}
	if m.ConversationID != "" {
		if (aliasConv != "" && aliasConv != m.ConversationID) || (keyConv != "" && keyConv != m.ConversationID) {
			return false, false, nil
		}
	}
	var placeholderMsg *Message
	for _, candID := range []string{aliasLocalID, ownerWireID, GoogleV2PlaceholderID(ownerWireID)} {
		candID = strings.TrimSpace(candID)
		if candID == "" || candID == m.MessageID {
			continue
		}
		msg, lerr := loadMessageByIDTx(tx, candID)
		if lerr != nil {
			return false, false, lerr
		}
		if msg != nil {
			placeholderMsg = msg
			break
		}
	}
	if placeholderMsg == nil {
		return true, false, nil
	}
	if placeholderMsg.TimestampMS > 0 && m.TimestampMS > 0 && m.TimestampMS < placeholderMsg.TimestampMS-tmpEchoLookbackMS {
		return false, true, nil
	}
	if !googleMessageMetadataMatches(placeholderMsg, m) {
		return false, false, nil
	}
	return true, false, nil
}

// isSameGoogleMessageForStatusUpdateWithOwner reports whether incoming is a
// status or enrichment frame for the same logical Google outgoing message as
// before, rather than a reused Bugle message ID from a different send.
func isSameGoogleMessageForStatusUpdateWithOwner(before, incoming *Message, hasActiveExactOwner bool) bool {
	if !googleMessageMetadataMatches(before, incoming) {
		return false
	}
	isContentlessIncoming := !hasMatchableTmpContent(incoming.Body, incoming.MimeType) &&
		strings.TrimSpace(incoming.MediaID) == "" &&
		strings.TrimSpace(incoming.ThumbnailMediaID) == "" &&
		strings.TrimSpace(incoming.ReplyToID) == ""
	if before.TimestampMS > 0 && incoming.TimestampMS > 0 {
		diff := incoming.TimestampMS - before.TimestampMS
		if diff < 0 {
			diff = -diff
		}
		if diff > tmpEchoLookaheadMS {
			allowLateContentless := hasActiveExactOwner && isContentlessIncoming && incoming.TimestampMS >= before.TimestampMS
			if !allowLateContentless {
				return false
			}
		}
	}
	return true
}

// canRetireExactTmpOwnerTx decides whether an incoming tagged Google echo for
// wireTmpID is a genuinely newer send taking over an active exact-owned
// canonical ID (e.g. after a Bugle ID reset), as opposed to a delayed replay
// of a superseded earlier send whose own alias row may already have been
// deleted when the newer send claimed m.MessageID.
func (s *Store) canRetireExactTmpOwnerTx(tx *sql.Tx, wireTmpID string, ownerAfterSeq int64, m, beforeMsg *Message) (bool, error) {
	if beforeMsg == nil || m == nil || m.TimestampMS <= beforeMsg.TimestampMS {
		return false, nil
	}
	var wmAfterSeq int64
	var wmRetired int
	wmErr := tx.QueryRow(`
		SELECT after_seq, retired
		FROM outgoing_wire_watermarks
		WHERE wire_tmp_id = ?
	`, wireTmpID).Scan(&wmAfterSeq, &wmRetired)
	if wmErr != nil && !errors.Is(wmErr, sql.ErrNoRows) {
		return false, wmErr
	}
	if wmErr == nil && wmRetired != 0 {
		return false, nil
	}

	var existingEchoed, existingKind, existingConv string
	var existingAfterSeq int64
	err := tx.QueryRow(`
		SELECT echoed_message_id, match_kind, conversation_id, after_seq
		FROM outgoing_tmp_aliases
		WHERE wire_tmp_id = ?
	`, wireTmpID).Scan(&existingEchoed, &existingKind, &existingConv, &existingAfterSeq)
	if err == nil {
		if existingEchoed != "" && existingEchoed != m.MessageID && existingKind == tmpMatchExact {
			return false, nil
		}
		if existingConv != "" && m.ConversationID != "" && existingConv != m.ConversationID {
			return false, nil
		}
		if existingAfterSeq < 0 && wmErr == nil && wmAfterSeq >= 0 {
			existingAfterSeq = wmAfterSeq
		}
		if existingAfterSeq >= 0 && ownerAfterSeq >= 0 && existingAfterSeq < ownerAfterSeq {
			return false, nil
		}
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if !hasMatchableTmpContent(m.Body, m.MimeType) {
		return false, nil
	}
	if wmErr == nil {
		if wmAfterSeq >= 0 && ownerAfterSeq >= 0 && wmAfterSeq < ownerAfterSeq {
			return false, nil
		}
		return true, nil
	}
	var alreadyResolved bool
	if err := tx.QueryRow(existsResolvedSendKeyForWireSQL, wireTmpID).Scan(&alreadyResolved); err != nil {
		return false, err
	}
	return !alreadyResolved, nil
}

func tmpMatchFieldsChanged(before, after *Message) bool {
	if after == nil {
		return false
	}
	if before == nil {
		return true
	}
	return before.ConversationID != after.ConversationID ||
		before.IsFromMe != after.IsFromMe ||
		strings.TrimSpace(before.Body) != strings.TrimSpace(after.Body) ||
		normalizeTmpMime(before.MimeType) != normalizeTmpMime(after.MimeType) ||
		strings.TrimSpace(before.ReplyToID) != strings.TrimSpace(after.ReplyToID) ||
		before.TimestampMS != after.TimestampMS ||
		strings.TrimSpace(before.SourcePlatform) != strings.TrimSpace(after.SourcePlatform)
}

func hasEchoedAliasForCanonicalTx(tx *sql.Tx, canonicalID string) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM outgoing_tmp_aliases WHERE echoed_message_id = ? AND echoed_message_id != '')`, canonicalID).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func hasExactEchoedAliasForCanonicalTx(tx *sql.Tx, canonicalID string) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM outgoing_tmp_aliases WHERE echoed_message_id = ? AND echoed_message_id != '' AND match_kind != ?)`, canonicalID, tmpMatchProvisional).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

type messageSlotState struct {
	exists         bool
	conversationID string
	isFromMe       bool
	sourcePlatform string
	status         string
}

func loadMessageSlotStateTx(tx *sql.Tx, messageID string) (messageSlotState, error) {
	var st messageSlotState
	if strings.TrimSpace(messageID) == "" {
		return st, nil
	}
	err := tx.QueryRow(`
		SELECT conversation_id, is_from_me, IFNULL(source_platform, 'sms'), status
		FROM messages
		WHERE message_id = ?
	`, messageID).Scan(&st.conversationID, &st.isFromMe, &st.sourcePlatform, &st.status)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.exists = true
	return st, nil
}

func (st messageSlotState) ownedByGoogleConversation(conversationID string) bool {
	if !st.exists {
		return false
	}
	plat := strings.TrimSpace(st.sourcePlatform)
	return st.conversationID == conversationID && st.isFromMe && (plat == "" || plat == "sms")
}

// ErrLegacyConversationUnavailable signals that a legacy conversation or its
// participant roster was temporarily missing inside a guarded projection write
// transaction so the caller can retry later.
var ErrLegacyConversationUnavailable = errors.New("legacy conversation temporarily unavailable for guarded projection")

// ProjectGoogleV2OutgoingMessage projects a confirmed Google V2 outgoing
// outbox item into the legacy Store while reconciling pre-upgrade bare
// TransportRequestID placeholders and existing ResultRemoteID canonical echoes.
func (s *Store) ProjectGoogleV2OutgoingMessage(m *Message, bareRequestID, resultRemoteID string) (GoogleV2ProjectionResult, error) {
	return s.ProjectGoogleV2OutgoingMessageWithGuard(m, bareRequestID, resultRemoteID, nil)
}

// ProjectGoogleV2OutgoingMessageWithGuard runs ProjectGoogleV2OutgoingMessage
// while validating the legacy conversation's (participants, is_group,
// source_platform) inside the same SQLite write transaction when guard is
// non-nil.
func (s *Store) ProjectGoogleV2OutgoingMessageWithGuard(
	m *Message,
	bareRequestID, resultRemoteID string,
	guard func(participants string, isGroup bool, sourcePlatform string) (allow bool, retryable bool),
) (GoogleV2ProjectionResult, error) {
	if m == nil {
		return GoogleV2ProjectionResult{}, errors.New("project google v2 outgoing message: nil message")
	}

	bareRequestID = strings.TrimSpace(bareRequestID)
	resultRemoteID = strings.TrimSpace(resultRemoteID)
	prefixedID := m.MessageID
	nowMS := time.Now().UnixMilli()

	tx, err := s.db.Begin()
	if err != nil {
		return GoogleV2ProjectionResult{}, err
	}
	defer tx.Rollback()

	if guard != nil {
		var participants string
		var isGroup bool
		var sourcePlatform string
		err := tx.QueryRow(`SELECT participants, is_group, COALESCE(source_platform, '') FROM conversations WHERE conversation_id = ?`, m.ConversationID).Scan(&participants, &isGroup, &sourcePlatform)
		if errors.Is(err, sql.ErrNoRows) {
			return GoogleV2ProjectionResult{}, ErrLegacyConversationUnavailable
		}
		if err != nil {
			return GoogleV2ProjectionResult{}, err
		}
		allow, retryable := guard(participants, isGroup, sourcePlatform)
		if !allow {
			if retryable {
				return GoogleV2ProjectionResult{}, ErrLegacyConversationUnavailable
			}
			return GoogleV2ProjectionResult{NotifyEvents: false}, nil
		}
	}

	prefixedSlot, err := loadMessageSlotStateTx(tx, prefixedID)
	if err != nil {
		return GoogleV2ProjectionResult{}, err
	}
	if prefixedSlot.exists && !prefixedSlot.ownedByGoogleConversation(m.ConversationID) {
		return GoogleV2ProjectionResult{}, nil
	}

	bareSlot, err := loadMessageSlotStateTx(tx, bareRequestID)
	if err != nil {
		return GoogleV2ProjectionResult{}, err
	}

	expectedRemote := ""
	if resultRemoteID != "" && resultRemoteID != bareRequestID && resultRemoteID != prefixedID {
		expectedRemote = resultRemoteID
	}

	if bareRequestID != "" && prefixedID != "" {
		if _, err := tx.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, expected_remote_id, conversation_id, match_kind, provisional_msg_json, after_seq, created_at, matched_at)
			VALUES (?, ?, '', ?, ?, '', '', -1, ?, 0)
			ON CONFLICT(wire_tmp_id) DO UPDATE SET
				local_message_id = CASE
					WHEN outgoing_tmp_aliases.echoed_message_id = '' THEN excluded.local_message_id
					ELSE outgoing_tmp_aliases.local_message_id
				END,
				expected_remote_id = CASE
					WHEN outgoing_tmp_aliases.expected_remote_id = '' THEN excluded.expected_remote_id
					ELSE outgoing_tmp_aliases.expected_remote_id
				END,
				conversation_id = CASE
					WHEN outgoing_tmp_aliases.conversation_id = '' THEN excluded.conversation_id
					ELSE outgoing_tmp_aliases.conversation_id
				END
		`, bareRequestID, prefixedID, expectedRemote, strings.TrimSpace(m.ConversationID), nowMS); err != nil {
			return GoogleV2ProjectionResult{}, err
		}
	}

	candidateIDs := []string{prefixedID}
	if bareRequestID != "" && bareSlot.ownedByGoogleConversation(m.ConversationID) {
		candidateIDs = append(candidateIDs, bareRequestID)
	}

	if expectedRemote != "" {
		resultSlot, rerr := loadMessageSlotStateTx(tx, resultRemoteID)
		if rerr != nil {
			return GoogleV2ProjectionResult{}, rerr
		}
		if resultSlot.ownedByGoogleConversation(m.ConversationID) {
			canonMsg, cerr := loadMessageByIDTx(tx, resultRemoteID)
			if cerr != nil {
				return GoogleV2ProjectionResult{}, cerr
			}
			corroborated := false
			if canonMsg != nil {
				corroborated = tmpMatchesCanonical(tmpCandidateFromMessage(m), tmpCandidateFromMessage(canonMsg))
				if !corroborated && bareRequestID != "" {
					corroborated, cerr = corroboratesExpectedAliasTx(tx, bareRequestID, canonMsg)
					if cerr != nil {
						return GoogleV2ProjectionResult{}, cerr
					}
				}
			}
			if !corroborated {
				if bareRequestID != "" {
					if _, uerr := tx.Exec(`
						UPDATE outgoing_tmp_aliases
						SET expected_remote_id = ''
						WHERE wire_tmp_id = ? AND expected_remote_id = ? AND echoed_message_id = ''
					`, bareRequestID, expectedRemote); uerr != nil {
						return GoogleV2ProjectionResult{}, uerr
					}
				}
			} else {
				var claimed bool
				var restoredID string
				if bareRequestID != "" {
					restoredID, claimed, err = s.claimExactTmpAliasTx(tx, bareRequestID, prefixedID, resultRemoteID, nowMS, false)
					if err != nil {
						return GoogleV2ProjectionResult{}, err
					}
				} else {
					hasExactClaim, herr := hasExactEchoedAliasForCanonicalTx(tx, resultRemoteID)
					if herr != nil {
						return GoogleV2ProjectionResult{}, herr
					}
					claimed = !hasExactClaim
				}
				// Only short-circuit when the alias actually claimed resultRemoteID;
				// if another send owns resultRemoteID, fall through and insert the
				// V2 placeholder so the legacy thread does not lose the send.
				if claimed {
					deletedIDs, derr := s.deleteTargetPlaceholderIDsTx(tx, m.ConversationID, resultRemoteID, false, candidateIDs...)
					if derr != nil {
						return GoogleV2ProjectionResult{}, derr
					}
					if bareRequestID != "" && bareRequestID != resultRemoteID && containsString(deletedIDs, bareRequestID) {
						if merr := migrateMessageReferencesTx(tx, bareRequestID, resultRemoteID); merr != nil {
							return GoogleV2ProjectionResult{}, merr
						}
					}
					if err := bumpConversationTimestampExec(tx, m.ConversationID, m.TimestampMS); err != nil {
						return GoogleV2ProjectionResult{}, err
					}
					if err := tx.Commit(); err != nil {
						return GoogleV2ProjectionResult{}, err
					}
					return GoogleV2ProjectionResult{
						ResolvedID:            resultRemoteID,
						NotifyEvents:          len(deletedIDs) > 0 || restoredID != "",
						DeletedPlaceholderIDs: deletedIDs,
						RestoredPlaceholderID: restoredID,
					}, nil
				}
			}
		}
	}

	if !strings.HasPrefix(m.Status, "OUTGOING_FAILED") {
		echoedID, resolved, rerr := s.resolveOutOfOrderGoogleEchoTx(tx, m, bareRequestID)
		if rerr != nil {
			return GoogleV2ProjectionResult{}, rerr
		}
		if resolved {
			deletedIDs, derr := s.deleteTargetPlaceholderIDsTx(tx, m.ConversationID, echoedID, false, candidateIDs...)
			if derr != nil {
				return GoogleV2ProjectionResult{}, derr
			}
			if bareRequestID != "" && bareRequestID != echoedID && containsString(deletedIDs, bareRequestID) {
				if merr := migrateMessageReferencesTx(tx, bareRequestID, echoedID); merr != nil {
					return GoogleV2ProjectionResult{}, merr
				}
			}
			if err := bumpConversationTimestampExec(tx, m.ConversationID, m.TimestampMS); err != nil {
				return GoogleV2ProjectionResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return GoogleV2ProjectionResult{}, err
			}
			return GoogleV2ProjectionResult{
				ResolvedID:            echoedID,
				NotifyEvents:          len(deletedIDs) > 0,
				DeletedPlaceholderIDs: deletedIDs,
			}, nil
		}
	}

	if bareRequestID != "" && bareRequestID != prefixedID && bareSlot.ownedByGoogleConversation(m.ConversationID) &&
		isConfirmedGoogleOutgoingStatus(bareSlot.status) && bareSlot.status != "OUTGOING_SENT" {
		if err := tx.Commit(); err != nil {
			return GoogleV2ProjectionResult{}, err
		}
		return GoogleV2ProjectionResult{
			ResolvedID: bareRequestID,
		}, nil
	}

	var deletedIDs []string
	if bareRequestID != "" && bareRequestID != prefixedID {
		var derr error
		deletedIDs, derr = s.deleteTargetPlaceholderIDsTx(tx, m.ConversationID, prefixedID, true, bareRequestID)
		if derr != nil {
			return GoogleV2ProjectionResult{}, derr
		}
		if len(deletedIDs) > 0 {
			if merr := migrateMessageReferencesTx(tx, bareRequestID, prefixedID); merr != nil {
				return GoogleV2ProjectionResult{}, merr
			}
		}
	}
	if strings.HasPrefix(m.ReplyToID, "tmp_v2_") {
		var echoedReplyID string
		rerr := tx.QueryRow(`
			SELECT a.echoed_message_id
			FROM outgoing_tmp_aliases a
			WHERE a.local_message_id = ?
				AND a.echoed_message_id != ''
				AND a.match_kind = ?
				AND EXISTS (
					SELECT 1 FROM messages c
					WHERE c.message_id = a.echoed_message_id
						AND c.conversation_id = ?
				)
			ORDER BY a.matched_at DESC, a.created_at DESC, a.rowid DESC
			LIMIT 1
		`, m.ReplyToID, tmpMatchExact, m.ConversationID).Scan(&echoedReplyID)
		if rerr == nil && echoedReplyID != "" {
			m.ReplyToID = echoedReplyID
		} else if rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
			return GoogleV2ProjectionResult{}, rerr
		}
	}
	if err := s.upsertMessageAndIndexTx(tx, m); err != nil {
		return GoogleV2ProjectionResult{}, err
	}
	if err := bumpConversationTimestampExec(tx, m.ConversationID, m.TimestampMS); err != nil {
		return GoogleV2ProjectionResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return GoogleV2ProjectionResult{}, err
	}
	return GoogleV2ProjectionResult{
		ResolvedID:            m.MessageID,
		NotifyEvents:          true,
		DeletedPlaceholderIDs: deletedIDs,
	}, nil
}

func (s *Store) resolveOutOfOrderGoogleEchoTx(tx *sql.Tx, m *Message, wireTmpID string) (string, bool, error) {
	if wireTmpID == "" {
		if strings.TrimSpace(m.MessageID) == "" {
			return "", false, nil
		}
		var echoedID string
		err := tx.QueryRow(`
			SELECT a.echoed_message_id
			FROM outgoing_tmp_aliases a
			WHERE a.local_message_id = ?
				AND a.echoed_message_id != ''
				AND a.match_kind = ?
				AND EXISTS (
					SELECT 1 FROM messages c
					WHERE c.message_id = a.echoed_message_id
						AND c.conversation_id = ?
				)
			ORDER BY a.matched_at DESC, a.created_at DESC, a.rowid DESC
			LIMIT 1
		`, m.MessageID, tmpMatchExact, m.ConversationID).Scan(&echoedID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return echoedID, echoedID != "", nil
	}

	var localID, echoedID, matchKind, expectedRemoteID string
	var afterSeq int64
	if err := tx.QueryRow(`
		SELECT local_message_id, echoed_message_id, match_kind, expected_remote_id, after_seq
		FROM outgoing_tmp_aliases
		WHERE wire_tmp_id = ?
	`, wireTmpID).Scan(&localID, &echoedID, &matchKind, &expectedRemoteID, &afterSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}

	if echoedID != "" {
		var exists bool
		if err := tx.QueryRow(`
			SELECT EXISTS(
				SELECT 1 FROM messages c
				WHERE c.message_id = ? AND c.conversation_id = ?
			)
		`, echoedID, m.ConversationID).Scan(&exists); err != nil {
			return "", false, err
		}
		if exists {
			if matchKind == tmpMatchExact {
				return echoedID, true, nil
			}
			// Provisional alias already suppressed m.MessageID without replacing
			// durable references; keep callers pointing at m.MessageID until
			// an authoritative exact match confirms the canonical ID.
			return m.MessageID, true, nil
		}
		return "", false, nil
	}

	if expectedRemoteID != "" {
		slot, err := loadMessageSlotStateTx(tx, expectedRemoteID)
		if err != nil {
			return "", false, err
		}
		if slot.ownedByGoogleConversation(m.ConversationID) {
			canonMsg, cerr := loadMessageByIDTx(tx, expectedRemoteID)
			if cerr != nil {
				return "", false, cerr
			}
			corroborated := false
			if canonMsg != nil {
				corroborated = tmpMatchesCanonical(tmpCandidateFromMessage(m), tmpCandidateFromMessage(canonMsg))
				if !corroborated {
					corroborated, cerr = corroboratesExpectedAliasTx(tx, wireTmpID, canonMsg)
					if cerr != nil {
						return "", false, cerr
					}
				}
			}
			if !corroborated {
				if _, uerr := tx.Exec(`
					UPDATE outgoing_tmp_aliases
					SET expected_remote_id = ''
					WHERE wire_tmp_id = ? AND expected_remote_id = ? AND echoed_message_id = ''
				`, wireTmpID, expectedRemoteID); uerr != nil {
					return "", false, uerr
				}
			} else {
				_, claimed, cerr := s.claimExactTmpAliasTx(tx, wireTmpID, firstNonEmptyString(localID, m.MessageID), expectedRemoteID, time.Now().UnixMilli(), false)
				if cerr != nil {
					return "", false, cerr
				}
				if claimed {
					return expectedRemoteID, true, nil
				}
			}
		}
	}

	// Aliases with negative watermarks (e.g. V2Send projections) resolve only
	// through exact wireTmpID or expected_remote_id, never heuristic guessing.
	if afterSeq < 0 {
		return "", false, nil
	}
	if m.TimestampMS <= 0 || !hasMatchableTmpContent(m.Body, m.MimeType) {
		return "", false, nil
	}
	if plat := strings.TrimSpace(m.SourcePlatform); plat != "" && plat != "sms" {
		return "", false, nil
	}

	rows, qerr := tx.Query(`
		SELECT m.message_id, m.conversation_id, m.body, m.timestamp_ms, m.mime_type, m.reply_to_id, COALESCE(s.ingest_seq, 0)
		FROM messages m
		LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
		WHERE m.conversation_id = ?
			AND m.message_id != ?
			AND m.is_from_me = 1
			AND NOT (m.message_id GLOB 'tmp_*')
			AND m.status IN `+confirmedGoogleOutgoingStatusSQL+`
			AND IFNULL(m.source_platform, 'sms') IN ('', 'sms')
			AND COALESCE(s.ingest_seq, 0) > ?
			AND m.timestamp_ms BETWEEN ? AND ?
			AND NOT EXISTS (
				SELECT 1 FROM outgoing_tmp_aliases a
				WHERE a.echoed_message_id = m.message_id
					OR (a.echoed_message_id = '' AND a.local_message_id = m.message_id)
			)
		ORDER BY m.timestamp_ms ASC, m.message_id ASC
	`, m.ConversationID, m.MessageID, afterSeq, m.TimestampMS-tmpEchoLookbackMS, m.TimestampMS+tmpEchoLookaheadMS)
	if qerr != nil {
		return "", false, qerr
	}
	candidates, serr := scanTmpCandidates(rows)
	if serr != nil {
		return "", false, serr
	}

	tmp := tmpCandidateFromMessage(m)
	var matchedCanonID string
	for _, canon := range candidates {
		if tmpMatchesCanonical(tmp, canon) {
			matchedCanonID = canon.MessageID
			break
		}
	}
	if matchedCanonID == "" {
		return "", false, nil
	}

	existingSeq, err := allocSequenceTx(tx, sequenceMessageIngest)
	if err != nil {
		return "", false, err
	}
	_, _, _, storedSeq, existed, err := storedMessageStateTx(tx, m.MessageID)
	if err != nil {
		return "", false, err
	}
	if existed && storedSeq > 0 {
		existingSeq = storedSeq
	}
	snapshotJSON, err := snapshotPlaceholderFromMessage(m, existingSeq)
	if err != nil {
		return "", false, err
	}
	if err := markTmpAliasProvisionalTx(tx, "", wireTmpID, localID, matchedCanonID, snapshotJSON, time.Now().UnixMilli()); err != nil {
		return "", false, err
	}
	return m.MessageID, true, nil
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

type tmpCandidate struct {
	MessageID      string
	ConversationID string
	Body           string
	TimestampMS    int64
	MimeType       string
	ReplyToID      string
	IngestSeq      int64
}

func tmpCandidateFromMessage(m *Message) tmpCandidate {
	return tmpCandidate{
		MessageID:      m.MessageID,
		ConversationID: m.ConversationID,
		Body:           m.Body,
		TimestampMS:    m.TimestampMS,
		MimeType:       m.MimeType,
		ReplyToID:      m.ReplyToID,
	}
}

func scanTmpCandidates(rows *sql.Rows) ([]tmpCandidate, error) {
	defer rows.Close()
	var candidates []tmpCandidate
	for rows.Next() {
		var c tmpCandidate
		if err := rows.Scan(&c.MessageID, &c.ConversationID, &c.Body, &c.TimestampMS, &c.MimeType, &c.ReplyToID, &c.IngestSeq); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func normalizeTmpMime(mime string) string {
	mime = strings.TrimSpace(mime)
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	return strings.ToLower(mime)
}

func tmpMatchesCanonical(tmp, canon tmpCandidate) bool {
	if tmp.ConversationID != canon.ConversationID || tmp.ReplyToID != canon.ReplyToID {
		return false
	}
	if tmp.TimestampMS <= 0 || canon.TimestampMS <= 0 {
		return false
	}
	if canon.TimestampMS < tmp.TimestampMS-tmpEchoLookbackMS || canon.TimestampMS > tmp.TimestampMS+tmpEchoLookaheadMS {
		return false
	}
	tmpBody := strings.TrimSpace(tmp.Body)
	canonBody := strings.TrimSpace(canon.Body)
	if canonBody != tmpBody {
		return false
	}
	tmpMime := normalizeTmpMime(tmp.MimeType)
	canonMime := normalizeTmpMime(canon.MimeType)
	tmpHasMedia := tmpMime != ""
	canonHasMedia := canonMime != ""
	if tmpHasMedia != canonHasMedia {
		return false
	}
	if tmpHasMedia && tmpMime != canonMime {
		return false
	}
	return tmpBody != "" || tmpHasMedia
}

func (s *Store) matchUnpairedTmpPlaceholderTx(tx *sql.Tx, m *Message, canonSeq, nowMS int64) (string, error) {
	if m == nil || !m.IsFromMe || m.MessageID == "" || strings.HasPrefix(m.MessageID, "tmp_") {
		return "", nil
	}
	if !isConfirmedGoogleOutgoingStatus(m.Status) {
		return "", nil
	}
	if m.TimestampMS <= 0 || !hasMatchableTmpContent(m.Body, m.MimeType) {
		return "", nil
	}
	if plat := strings.TrimSpace(m.SourcePlatform); plat != "" && plat != "sms" {
		return "", nil
	}

	var alreadyUsed bool
	if err := tx.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM outgoing_tmp_aliases WHERE echoed_message_id = ? AND echoed_message_id != ''
		)
	`, m.MessageID).Scan(&alreadyUsed); err != nil {
		return "", err
	}
	if alreadyUsed {
		return "", nil
	}

	rows, err := tx.Query(`
		SELECT m.message_id, m.conversation_id, m.body, m.timestamp_ms, m.mime_type, m.reply_to_id, COALESCE(s.ingest_seq, 0)
		FROM messages m
		LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
		WHERE m.conversation_id = ?
			AND m.message_id != ?
			AND m.is_from_me = 1
			AND (
				m.message_id GLOB 'tmp_*'
				OR EXISTS (
					SELECT 1 FROM outgoing_tmp_aliases a
					WHERE a.local_message_id = m.message_id AND a.echoed_message_id = ''
				)
			)
			AND m.status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
			AND IFNULL(m.source_platform, 'sms') IN ('', 'sms')
			AND m.timestamp_ms BETWEEN ? AND ?
		ORDER BY m.timestamp_ms ASC, m.message_id ASC
	`, m.ConversationID, m.MessageID, m.TimestampMS-tmpEchoLookaheadMS, m.TimestampMS+tmpEchoLookbackMS)
	if err != nil {
		return "", err
	}
	candidates, err := scanTmpCandidates(rows)
	if err != nil {
		return "", err
	}
	if len(candidates) == 0 {
		return "", nil
	}

	aliasWatermark, hasAlias, err := loadUnEchoedAliasWatermarksTx(tx, candidates)
	if err != nil {
		return "", err
	}

	canon := tmpCandidateFromMessage(m)
	var matchedID string
	for _, cand := range candidates {
		if hasAlias[cand.MessageID] {
			afterSeq := aliasWatermark[cand.MessageID]
			if afterSeq < 0 || canonSeq <= afterSeq {
				continue
			}
		} else if cand.IngestSeq > 0 && canonSeq <= cand.IngestSeq {
			continue
		}
		if tmpMatchesCanonical(cand, canon) {
			matchedID = cand.MessageID
			break
		}
	}
	if matchedID == "" {
		return "", nil
	}

	snapshotJSON, err := snapshotPlaceholderByIDTx(tx, matchedID)
	if err != nil {
		return "", err
	}
	if _, err := s.deleteMessages(tx, `message_id = ?`, matchedID); err != nil {
		return "", err
	}
	if err := markTmpAliasProvisionalTx(tx, "unpaired:", "", matchedID, m.MessageID, snapshotJSON, nowMS); err != nil {
		return "", err
	}
	return matchedID, nil
}

// DeleteMatchingUnpairedTmpPlaceholder is the fallback when a fresh canonical
// outgoing Google echo arrives without a TmpID. It deletes at most one
// matching unpaired local placeholder (FIFO by timestamp) so repeated identical
// sends stay 1-to-1 and never falsely merge.
func (s *Store) DeleteMatchingUnpairedTmpPlaceholder(m *Message) (string, error) {
	if m == nil || !m.IsFromMe || m.MessageID == "" || strings.HasPrefix(m.MessageID, "tmp_") {
		return "", nil
	}
	if !isConfirmedGoogleOutgoingStatus(m.Status) {
		return "", nil
	}
	if m.TimestampMS <= 0 || !hasMatchableTmpContent(m.Body, m.MimeType) {
		return "", nil
	}
	if plat := strings.TrimSpace(m.SourcePlatform); plat != "" && plat != "sms" {
		return "", nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	_, _, _, canonSeq, existed, err := storedMessageStateTx(tx, m.MessageID)
	if err != nil {
		return "", err
	}
	if !existed || canonSeq <= 0 {
		curSeq, cerr := currentSequenceTx(tx, sequenceMessageIngest)
		if cerr != nil {
			return "", cerr
		}
		canonSeq = curSeq + 1
	}

	matchedID, err := s.matchUnpairedTmpPlaceholderTx(tx, m, canonSeq, time.Now().UnixMilli())
	if err != nil || matchedID == "" {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return matchedID, nil
}

// loadUnEchoedAliasWatermarksTx returns per-local_message_id un-echoed alias
// watermarks. If any un-echoed alias for local_message_id carries after_seq < 0
// (no dispatch watermark, e.g. V2Send), the aggregated watermark is < 0 so
// heuristic fallback skips it safely.
func loadUnEchoedAliasWatermarksTx(tx *sql.Tx, candidates []tmpCandidate) (map[string]int64, map[string]bool, error) {
	afterSeqByLocal := make(map[string]int64, len(candidates))
	hasAlias := make(map[string]bool, len(candidates))
	if len(candidates) == 0 {
		return afterSeqByLocal, hasAlias, nil
	}
	ids := make([]string, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		if _, ok := seen[c.MessageID]; ok {
			continue
		}
		seen[c.MessageID] = struct{}{}
		ids = append(ids, c.MessageID)
	}
	if err := forEachStringBatch(ids, tmpSQLBatchSize, func(placeholders string, args []any) error {
		rows, err := tx.Query(`
			SELECT local_message_id, after_seq
			FROM outgoing_tmp_aliases
			WHERE echoed_message_id = ''
				AND local_message_id IN (`+placeholders+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var localID string
			var afterSeq int64
			if serr := rows.Scan(&localID, &afterSeq); serr != nil {
				return serr
			}
			prev, ok := afterSeqByLocal[localID]
			hasAlias[localID] = true
			if !ok {
				afterSeqByLocal[localID] = afterSeq
				continue
			}
			if afterSeq < 0 || prev < 0 {
				afterSeqByLocal[localID] = -1
			} else if afterSeq < prev {
				afterSeqByLocal[localID] = afterSeq
			}
		}
		return rows.Err()
	}); err != nil {
		return nil, nil, err
	}
	return afterSeqByLocal, hasAlias, nil
}

// RepairOrphanOptions configures which orphaned local placeholders
// RepairOrphanTmpMessagesWithOptions is permitted to reconcile.
type RepairOrphanOptions struct {
	// IncludeHistoricalUnaliased enables heuristic matching of legacy pre-upgrade
	// placeholders (ingest_seq == 0) that have no outgoing_tmp_aliases row.
	// Startup repair leaves this false so ambiguous historical rows are preserved
	// unless explicitly requested.
	IncludeHistoricalUnaliased bool
	// RequireHistoricalCorroboration restricts IncludeHistoricalUnaliased
	// candidates to placeholders corroborated by an outgoing_send_keys (status='sent')
	// or scheduled_messages (status='sent', sent_message_id=...) record in the
	// same conversation.
	RequireHistoricalCorroboration bool
	// RequireCanonicalLink restricts IncludeHistoricalUnaliased matches to rows
	// with stored evidence linking the placeholder to the specific canonical ID
	// (e.g. outgoing_send_keys.idempotency_key = tmp_id AND message_id = canon_id),
	// skipping unlinked send-window heuristics.
	RequireCanonicalLink bool
}

// HistoricalTmpRepairPair describes a planned tmp_ placeholder and the
// confirmed canonical message that replaces it.
type HistoricalTmpRepairPair struct {
	ConversationID string `json:"conversation_id"`
	PlaceholderID  string `json:"placeholder_id"`
	CanonicalID    string `json:"canonical_id"`
	TimestampMS    int64  `json:"timestamp_ms"`
	Kind           string `json:"kind,omitempty"`
	WireTmpID      string `json:"wire_tmp_id,omitempty"`
}

// RepairOrphanTmpMessages removes orphaned local tmp_ outgoing placeholders
// that already have a watermarked outgoing_tmp_aliases boundary (or exact
// expected_remote_id correlation) matching a confirmed canonical SMS/RCS echo
// in the same conversation, then prunes stale outgoing_tmp_aliases inside the
// same transaction while preserving claims still guarding nearby live or
// provisionally displaced placeholders.
func (s *Store) RepairOrphanTmpMessages() (int, error) {
	return s.RepairOrphanTmpMessagesWithOptions(RepairOrphanOptions{})
}

// RepairHistoricalOrphanTmpMessages runs orphan cleanup with
// IncludeHistoricalUnaliased enabled to heuristically reconcile pre-upgrade
// un-aliased (ingest_seq == 0) placeholders alongside watermarked ones.
func (s *Store) RepairHistoricalOrphanTmpMessages() (int, error) {
	return s.RepairOrphanTmpMessagesWithOptions(RepairOrphanOptions{IncludeHistoricalUnaliased: true})
}

// RepairCorroboratedHistoricalOrphanTmpMessages runs historical orphan repair
// limited to un-aliased placeholders corroborated by outgoing_send_keys or
// scheduled_messages records.
func (s *Store) RepairCorroboratedHistoricalOrphanTmpMessages() (int, error) {
	return s.RepairOrphanTmpMessagesWithOptions(RepairOrphanOptions{
		IncludeHistoricalUnaliased:     true,
		RequireHistoricalCorroboration: true,
	})
}

// PlanCorroboratedHistoricalOrphanTmpMessages returns corroborated historical
// orphan tmp_ -> canonical pairs that RepairCorroboratedHistoricalOrphanTmpMessages
// would reconcile, without modifying the database.
func (s *Store) PlanCorroboratedHistoricalOrphanTmpMessages() ([]HistoricalTmpRepairPair, error) {
	return s.PlanTmpPlaceholderRepair(true)
}

// PlanTmpPlaceholderRepair builds an exact repair plan (expected_remote_id,
// watermarked aliases, canonically linked historical rows, and optionally
// corroborated pre-upgrade send-window pairs) without mutating the database.
// ApplyTmpPlaceholderRepair executes the returned plan verbatim.
func (s *Store) PlanTmpPlaceholderRepair(includeSendWindow bool) ([]HistoricalTmpRepairPair, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var plan []HistoricalTmpRepairPair
	plannedPlaceholders := make(map[string]bool)
	plannedCanonicals := make(map[string]bool)
	expectedWireByCanonical := make(map[string]string)

	expRows, err := tx.Query(`
		SELECT a.wire_tmp_id, p.message_id, a.expected_remote_id, c.conversation_id, COALESCE(p.timestamp_ms, 0),
		       p.body, p.mime_type, p.reply_to_id,
		       c.body, COALESCE(c.timestamp_ms, 0), c.mime_type, c.reply_to_id
		FROM outgoing_tmp_aliases a
		JOIN messages c ON c.message_id = a.expected_remote_id
		JOIN messages p ON p.conversation_id = c.conversation_id
		WHERE a.expected_remote_id != ''
			AND a.echoed_message_id = ''
			AND c.is_from_me = 1
			AND c.conversation_id != ''
			AND IFNULL(c.source_platform, 'sms') IN ('', 'sms')
			AND (a.conversation_id = '' OR a.conversation_id = c.conversation_id)
			AND NOT EXISTS (
				SELECT 1 FROM outgoing_tmp_aliases e
				WHERE e.echoed_message_id = c.message_id
					AND e.wire_tmp_id != a.wire_tmp_id
					AND e.match_kind != ?
			)
			AND p.message_id IN (a.wire_tmp_id, a.local_message_id, 'tmp_v2_' || a.wire_tmp_id)
			AND p.message_id != a.expected_remote_id
			AND p.is_from_me = 1
			AND IFNULL(p.source_platform, 'sms') IN ('', 'sms')
			AND (p.message_id GLOB 'tmp_*' OR p.status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', ''))
		ORDER BY p.timestamp_ms ASC, p.message_id ASC
	`, tmpMatchProvisional)
	if err != nil {
		return nil, err
	}
	for expRows.Next() {
		var wireID, placeholderID, expectedRemote, convID string
		var ts, canonTS int64
		var pBody, pMime, pReply, cBody, cMime, cReply string
		if serr := expRows.Scan(&wireID, &placeholderID, &expectedRemote, &convID, &ts,
			&pBody, &pMime, &pReply, &cBody, &canonTS, &cMime, &cReply); serr != nil {
			expRows.Close()
			return nil, serr
		}
		pCand := tmpCandidate{MessageID: placeholderID, ConversationID: convID, Body: pBody, TimestampMS: ts, MimeType: pMime, ReplyToID: pReply}
		cCand := tmpCandidate{MessageID: expectedRemote, ConversationID: convID, Body: cBody, TimestampMS: canonTS, MimeType: cMime, ReplyToID: cReply}
		if !tmpMatchesCanonical(pCand, cCand) {
			continue
		}
		if plannedPlaceholders[placeholderID] {
			continue
		}
		if prevWire := expectedWireByCanonical[expectedRemote]; prevWire != "" && prevWire != wireID {
			continue
		}
		plannedPlaceholders[placeholderID] = true
		plannedCanonicals[expectedRemote] = true
		expectedWireByCanonical[expectedRemote] = wireID
		plan = append(plan, HistoricalTmpRepairPair{
			ConversationID: convID,
			PlaceholderID:  placeholderID,
			CanonicalID:    expectedRemote,
			TimestampMS:    ts,
			Kind:           "expected_remote",
			WireTmpID:      wireID,
		})
	}
	if rerr := expRows.Err(); rerr != nil {
		expRows.Close()
		return nil, rerr
	}
	expRows.Close()

	pairs, _, err := s.computeRepairOrphanTmpPairsTx(tx, RepairOrphanOptions{
		IncludeHistoricalUnaliased:     true,
		RequireHistoricalCorroboration: true,
		RequireCanonicalLink:           !includeSendWindow,
	}, false)
	if err != nil {
		return nil, err
	}
	for _, p := range pairs {
		if plannedPlaceholders[p.tmpID] || plannedCanonicals[p.canonID] {
			continue
		}
		plannedPlaceholders[p.tmpID] = true
		plannedCanonicals[p.canonID] = true
		plan = append(plan, HistoricalTmpRepairPair{
			ConversationID: p.conversationID,
			PlaceholderID:  p.tmpID,
			CanonicalID:    p.canonID,
			TimestampMS:    p.tmpTS,
			Kind:           p.kind,
		})
	}
	return plan, nil
}

func loadRepairTmpCandidateTx(tx *sql.Tx, messageID, conversationID string, isPlaceholder bool) (*tmpCandidate, error) {
	where := `
		WHERE m.message_id = ?
			AND m.conversation_id = ?
			AND m.is_from_me = 1
			AND IFNULL(m.source_platform, 'sms') IN ('', 'sms')
	`
	if isPlaceholder {
		where += ` AND m.status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')`
	} else {
		where += `
			AND NOT (m.message_id GLOB 'tmp_*')
			AND m.status IN ` + confirmedGoogleOutgoingStatusSQL + `
			AND NOT EXISTS (
				SELECT 1 FROM outgoing_tmp_aliases a
				WHERE a.echoed_message_id = m.message_id
					OR (a.echoed_message_id = '' AND a.local_message_id = m.message_id)
			)
		`
	}
	rows, err := tx.Query(`
		SELECT m.message_id, m.conversation_id, m.body, m.timestamp_ms, m.mime_type, m.reply_to_id, COALESCE(s.ingest_seq, 0)
		FROM messages m
		LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
		`+where+`
		LIMIT 1
	`, messageID, conversationID)
	if err != nil {
		return nil, err
	}
	list, err := scanTmpCandidates(rows)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

func loadRepairCanonicalCandidatesByConvTx(tx *sql.Tx, convIDs []string) (map[string][]tmpCandidate, error) {
	canonByConv := make(map[string][]tmpCandidate, len(convIDs))
	if len(convIDs) == 0 {
		return canonByConv, nil
	}
	if err := forEachStringBatch(convIDs, tmpSQLBatchSize, func(placeholders string, args []any) error {
		cRows, qerr := tx.Query(`
			SELECT m.message_id, m.conversation_id, m.body, m.timestamp_ms, m.mime_type, m.reply_to_id, COALESCE(s.ingest_seq, 0)
			FROM messages m
			LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
			WHERE m.is_from_me = 1
				AND NOT (m.message_id GLOB 'tmp_*')
				AND m.status IN `+confirmedGoogleOutgoingStatusSQL+`
				AND IFNULL(m.source_platform, 'sms') IN ('', 'sms')
				AND m.conversation_id IN (`+placeholders+`)
				AND NOT EXISTS (
					SELECT 1 FROM outgoing_tmp_aliases a
					WHERE a.echoed_message_id = m.message_id
						OR (a.echoed_message_id = '' AND a.local_message_id = m.message_id)
				)
			ORDER BY m.timestamp_ms ASC, m.message_id ASC
		`, args...)
		if qerr != nil {
			return qerr
		}
		batchCanon, serr := scanTmpCandidates(cRows)
		if serr != nil {
			return serr
		}
		for _, c := range batchCanon {
			canonByConv[c.ConversationID] = append(canonByConv[c.ConversationID], c)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return canonByConv, nil
}

func stagePlannedHistoricalRepairPairTx(
	tx *sql.Tx,
	item HistoricalTmpRepairPair,
	reservedPlaceholders map[string]bool,
	reservedCanonicals map[string]bool,
	canonByConv map[string][]tmpCandidate,
	nowMS int64,
	toDelete *[]string,
	maxDeletedTSByConv map[string]int64,
) error {
	if reservedPlaceholders[item.PlaceholderID] || reservedCanonicals[item.CanonicalID] {
		return nil
	}
	tmpCand, err := loadRepairTmpCandidateTx(tx, item.PlaceholderID, item.ConversationID, true)
	if err != nil {
		return err
	}
	if tmpCand == nil || !hasMatchableTmpContent(tmpCand.Body, tmpCand.MimeType) {
		return nil
	}
	canonCand, err := loadRepairTmpCandidateTx(tx, item.CanonicalID, item.ConversationID, false)
	if err != nil {
		return err
	}
	if canonCand == nil || !tmpMatchesCanonical(*tmpCand, *canonCand) {
		return nil
	}
	switch item.Kind {
	case "watermarked_alias":
		afterSeqByID, hasAlias, werr := loadUnEchoedAliasWatermarksTx(tx, []tmpCandidate{*tmpCand})
		if werr != nil {
			return werr
		}
		if !hasAlias[tmpCand.MessageID] || afterSeqByID[tmpCand.MessageID] < 0 || canonCand.IngestSeq <= afterSeqByID[tmpCand.MessageID] {
			return nil
		}
	case "linked_send_key":
		linked, lerr := isCanonicalLinkedToHistoricalTmpTx(tx, *tmpCand, *canonCand)
		if lerr != nil {
			return lerr
		}
		if !linked {
			return nil
		}
	case "corroborated_send_window":
		_, corroborated, cerr := isHistoricalPlaceholderCorroboratedTx(tx, *tmpCand, *canonCand)
		if cerr != nil {
			return cerr
		}
		if !corroborated {
			return nil
		}
		for _, otherCanon := range canonByConv[item.ConversationID] {
			if otherCanon.MessageID == item.CanonicalID || reservedCanonicals[otherCanon.MessageID] {
				continue
			}
			if !tmpMatchesCanonical(*tmpCand, otherCanon) {
				continue
			}
			_, otherCorrob, ocerr := isHistoricalPlaceholderCorroboratedTx(tx, *tmpCand, otherCanon)
			if ocerr != nil {
				return ocerr
			}
			if otherCorrob {
				return nil
			}
		}
	default:
		return nil
	}

	snapJSON, serr := snapshotPlaceholderByIDTx(tx, item.PlaceholderID)
	if serr != nil {
		return serr
	}
	if err := markTmpAliasProvisionalTx(tx, "repair:", "", item.PlaceholderID, item.CanonicalID, snapJSON, nowMS); err != nil {
		return err
	}
	reservedPlaceholders[item.PlaceholderID] = true
	reservedCanonicals[item.CanonicalID] = true
	*toDelete = append(*toDelete, item.PlaceholderID)
	if prev, ok := maxDeletedTSByConv[item.ConversationID]; !ok || tmpCand.TimestampMS > prev {
		maxDeletedTSByConv[item.ConversationID] = tmpCand.TimestampMS
	}
	return nil
}

// ApplyTmpPlaceholderRepair executes only the exact pairs produced by
// PlanTmpPlaceholderRepair inside a single transaction, revalidating every
// planned pair before deleting its placeholder. Because an expected_remote item
// stores no fingerprint of the canonical row seen at planning time, callers
// must pass a fresh plan from PlanTmpPlaceholderRepair rather than reusing a
// stale plan across external mutations.
func (s *Store) ApplyTmpPlaceholderRepair(plan []HistoricalTmpRepairPair) (int, error) {
	if len(plan) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	nowMS := time.Now().UnixMilli()
	deleted := 0
	maxDeletedTSByConv := make(map[string]int64)
	reservedPlaceholders := make(map[string]bool)
	reservedCanonicals := make(map[string]bool)
	reservedExpectedWireByCanonical := make(map[string]string)
	var toDelete []string

	// Phase 1: apply expected_remote claims first so their canonicals are marked
	// before historical heuristic checks evaluate ambiguity. One wire_tmp_id may
	// have multiple planned placeholders (e.g. local_message_id and tmp_v2_<wire>).
	for _, item := range plan {
		if item.Kind != "expected_remote" || item.WireTmpID == "" {
			continue
		}
		if reservedPlaceholders[item.PlaceholderID] {
			continue
		}
		if prevWire := reservedExpectedWireByCanonical[item.CanonicalID]; prevWire != "" {
			if prevWire != item.WireTmpID {
				continue
			}
		} else if reservedCanonicals[item.CanonicalID] {
			continue
		}
		var aliasExpected, aliasEchoed, aliasMatchKind, aliasConv string
		qerr := tx.QueryRow(`
			SELECT expected_remote_id, echoed_message_id, match_kind, conversation_id
			FROM outgoing_tmp_aliases
			WHERE wire_tmp_id = ?
		`, item.WireTmpID).Scan(&aliasExpected, &aliasEchoed, &aliasMatchKind, &aliasConv)
		if errors.Is(qerr, sql.ErrNoRows) {
			continue
		}
		if qerr != nil {
			return 0, qerr
		}
		if aliasExpected != item.CanonicalID || (aliasConv != "" && aliasConv != item.ConversationID) {
			continue
		}
		if aliasEchoed != "" && (aliasEchoed != item.CanonicalID || aliasMatchKind != tmpMatchExact) {
			continue
		}
		canonSlot, cerr := loadMessageSlotStateTx(tx, item.CanonicalID)
		if cerr != nil {
			return 0, cerr
		}
		if !canonSlot.ownedByGoogleConversation(item.ConversationID) {
			continue
		}
		placeholderMsg, perr := loadMessageByIDTx(tx, item.PlaceholderID)
		if perr != nil {
			return 0, perr
		}
		canonMsg, merr := loadMessageByIDTx(tx, item.CanonicalID)
		if merr != nil {
			return 0, merr
		}
		if placeholderMsg == nil || canonMsg == nil || !tmpMatchesCanonical(tmpCandidateFromMessage(placeholderMsg), tmpCandidateFromMessage(canonMsg)) {
			continue
		}
		_, claimed, cerr := s.claimExactTmpAliasTx(tx, item.WireTmpID, item.PlaceholderID, item.CanonicalID, nowMS, false)
		if cerr != nil {
			return 0, cerr
		}
		if !claimed {
			continue
		}
		reservedCanonicals[item.CanonicalID] = true
		reservedExpectedWireByCanonical[item.CanonicalID] = item.WireTmpID
		reservedPlaceholders[item.PlaceholderID] = true
		deletedIDs, derr := s.deleteTargetPlaceholderIDsTx(tx, item.ConversationID, item.CanonicalID, false, item.PlaceholderID)
		if derr != nil {
			return 0, derr
		}
		for _, did := range deletedIDs {
			reservedPlaceholders[did] = true
		}
		if !strings.HasPrefix(item.PlaceholderID, "tmp_") && len(deletedIDs) > 0 {
			if merr := migrateMessageReferencesTx(tx, item.PlaceholderID, item.CanonicalID); merr != nil {
				return 0, merr
			}
		}
		deleted += len(deletedIDs)
		if len(deletedIDs) > 0 && item.TimestampMS > 0 {
			if prev, ok := maxDeletedTSByConv[item.ConversationID]; !ok || item.TimestampMS > prev {
				maxDeletedTSByConv[item.ConversationID] = item.TimestampMS
			}
		}
	}

	// Phase 2: apply higher-confidence deterministic pairs (linked_send_key,
	// then watermarked_alias) before rechecking send-window pairs.
	for _, kind := range []string{"linked_send_key", "watermarked_alias"} {
		for _, item := range plan {
			if item.Kind != kind {
				continue
			}
			if err := stagePlannedHistoricalRepairPairTx(tx, item, reservedPlaceholders, reservedCanonicals, nil, nowMS, &toDelete, maxDeletedTSByConv); err != nil {
				return 0, err
			}
		}
	}

	// Phase 3: apply corroborated_send_window pairs only after re-verifying
	// that no second eligible canonical row matches the placeholder.
	var windowConvIDs []string
	windowConvSeen := make(map[string]bool)
	for _, item := range plan {
		if item.Kind != "corroborated_send_window" || item.ConversationID == "" || windowConvSeen[item.ConversationID] {
			continue
		}
		windowConvSeen[item.ConversationID] = true
		windowConvIDs = append(windowConvIDs, item.ConversationID)
	}
	if len(windowConvIDs) > 0 {
		canonByConv, cerr := loadRepairCanonicalCandidatesByConvTx(tx, windowConvIDs)
		if cerr != nil {
			return 0, cerr
		}
		for _, item := range plan {
			if item.Kind != "corroborated_send_window" {
				continue
			}
			if err := stagePlannedHistoricalRepairPairTx(tx, item, reservedPlaceholders, reservedCanonicals, canonByConv, nowMS, &toDelete, maxDeletedTSByConv); err != nil {
				return 0, err
			}
		}
	}

	if len(toDelete) > 0 {
		if err := forEachStringBatch(toDelete, tmpSQLBatchSize, func(placeholders string, args []any) error {
			res, derr := s.deleteMessages(tx, `message_id IN (`+placeholders+`)`, args...)
			if derr != nil {
				return derr
			}
			if n, rerr := res.RowsAffected(); rerr == nil {
				deleted += int(n)
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}

	if deleted > 0 {
		if err := recomputeConversationLastMessageTSIfAtMostTx(tx, maxDeletedTSByConv); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

// RepairOrphanTmpMessagesWithOptions reconciles orphaned Google outgoing tmp_
// placeholders according to opts and prunes expired outgoing_tmp_aliases.
func (s *Store) RepairOrphanTmpMessagesWithOptions(opts RepairOrphanOptions) (int, error) {
	unpairedCutoffMS := time.Now().Add(-tmpAliasRetention).UnixMilli()
	echoCutoffMS := time.Now().Add(-tmpEchoRetention).UnixMilli()

	var hasWork bool
	if err := s.db.QueryRow(`
		SELECT
			EXISTS(SELECT 1 FROM messages WHERE `+unpairedTmpPlaceholderPredicate+`)
			OR EXISTS(
				SELECT 1 FROM outgoing_tmp_aliases a
				JOIN messages c ON c.message_id = a.expected_remote_id
				LEFT JOIN messages p ON p.message_id = a.local_message_id
				WHERE a.expected_remote_id != ''
					AND a.echoed_message_id = ''
					AND c.is_from_me = 1
					AND c.conversation_id != ''
					AND IFNULL(c.source_platform, 'sms') IN ('', 'sms')
					AND (a.conversation_id = '' OR a.conversation_id = c.conversation_id)
					AND (p.conversation_id IS NULL OR p.conversation_id = '' OR p.conversation_id = c.conversation_id)
					AND (a.conversation_id = c.conversation_id OR p.conversation_id = c.conversation_id)
					AND NOT EXISTS (
						SELECT 1 FROM outgoing_tmp_aliases e
						WHERE e.echoed_message_id = c.message_id
							AND e.wire_tmp_id != a.wire_tmp_id
							AND e.match_kind != ?
					)
			)
			OR EXISTS(SELECT 1 FROM outgoing_tmp_aliases WHERE `+pruneableExpiredTmpAliasPredicate+`)
			OR EXISTS(
				SELECT 1 FROM outgoing_wire_watermarks w
				WHERE w.created_at > 0 AND w.created_at < ?
					AND NOT EXISTS (
						SELECT 1 FROM outgoing_tmp_aliases a
						WHERE a.wire_tmp_id = w.wire_tmp_id
					)
			)
	`, tmpMatchProvisional, unpairedCutoffMS, echoCutoffMS, tmpEchoLookaheadMS, tmpEchoLookbackMS, tmpEchoLookaheadMS, tmpEchoLookbackMS, echoCutoffMS).Scan(&hasWork); err != nil {
		return 0, err
	}
	if !hasWork {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	deleted, err := s.repairOrphanTmpPlaceholdersTx(tx, opts)
	if err != nil {
		return 0, err
	}

	if _, err := tx.Exec(`DELETE FROM outgoing_tmp_aliases WHERE `+pruneableExpiredTmpAliasPredicate, unpairedCutoffMS, echoCutoffMS, tmpEchoLookaheadMS, tmpEchoLookbackMS, tmpEchoLookaheadMS, tmpEchoLookbackMS); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`
		DELETE FROM outgoing_wire_watermarks
		WHERE created_at > 0 AND created_at < ?
			AND NOT EXISTS (
				SELECT 1 FROM outgoing_tmp_aliases a
				WHERE a.wire_tmp_id = outgoing_wire_watermarks.wire_tmp_id
			)
	`, echoCutoffMS); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *Store) repairExpectedRemoteAliasesTx(tx *sql.Tx, nowMS int64, maxDeletedTSByConv map[string]int64) (int, error) {
	type expectedAlias struct {
		wireTmpID        string
		localMessageID   string
		expectedRemoteID string
		conversationID   string
		placeholderTS    int64
		placeholderConv  string
	}
	rows, err := tx.Query(`
		SELECT a.wire_tmp_id, a.local_message_id, a.expected_remote_id, c.conversation_id,
		       COALESCE(p.timestamp_ms, 0), COALESCE(p.conversation_id, '')
		FROM outgoing_tmp_aliases a
		JOIN messages c ON c.message_id = a.expected_remote_id
		LEFT JOIN messages p ON p.message_id = a.local_message_id
		WHERE a.expected_remote_id != ''
			AND a.echoed_message_id = ''
			AND c.is_from_me = 1
			AND c.conversation_id != ''
			AND IFNULL(c.source_platform, 'sms') IN ('', 'sms')
			AND (a.conversation_id = '' OR a.conversation_id = c.conversation_id)
			AND (p.conversation_id IS NULL OR p.conversation_id = '' OR p.conversation_id = c.conversation_id)
			AND (a.conversation_id = c.conversation_id OR p.conversation_id = c.conversation_id)
			AND NOT EXISTS (
				SELECT 1 FROM outgoing_tmp_aliases e
				WHERE e.echoed_message_id = c.message_id
					AND e.wire_tmp_id != a.wire_tmp_id
					AND e.match_kind != ?
			)
	`, tmpMatchProvisional)
	if err != nil {
		return 0, err
	}
	var items []expectedAlias
	for rows.Next() {
		var item expectedAlias
		if serr := rows.Scan(&item.wireTmpID, &item.localMessageID, &item.expectedRemoteID, &item.conversationID, &item.placeholderTS, &item.placeholderConv); serr != nil {
			rows.Close()
			return 0, serr
		}
		items = append(items, item)
	}
	if rerr := rows.Err(); rerr != nil {
		rows.Close()
		return 0, rerr
	}
	rows.Close()

	deleted := 0
	for _, item := range items {
		canonMsg, merr := loadMessageByIDTx(tx, item.expectedRemoteID)
		if merr != nil {
			return 0, merr
		}
		ok, cerr := corroboratesExpectedAliasTx(tx, item.wireTmpID, canonMsg)
		if cerr != nil {
			return 0, cerr
		}
		if !ok {
			continue
		}
		deletedIDs, _, _, _, rerr := s.resolveExactTmpPlaceholderTx(tx, item.conversationID, item.wireTmpID, item.expectedRemoteID, nowMS, false)
		if rerr != nil {
			return 0, rerr
		}
		deleted += len(deletedIDs)
		if len(deletedIDs) > 0 && item.placeholderConv == item.conversationID && item.placeholderTS > 0 {
			if prev, ok := maxDeletedTSByConv[item.conversationID]; !ok || item.placeholderTS > prev {
				maxDeletedTSByConv[item.conversationID] = item.placeholderTS
			}
		}
	}
	return deleted, nil
}

type repairMatchedPair struct {
	conversationID string
	tmpID          string
	canonID        string
	tmpTS          int64
	snapshotJSON   string
	kind           string
}

func isCanonicalLinkedToHistoricalTmpTx(tx *sql.Tx, cand tmpCandidate, canon tmpCandidate) (bool, error) {
	if !strings.HasPrefix(cand.MessageID, "tmp_") {
		return false, nil
	}
	var linked bool
	err := tx.QueryRow(`
		SELECT EXISTS(
			SELECT 1
			FROM outgoing_send_keys
			WHERE conversation_id = ?
				AND status = ?
				AND idempotency_key = ?
				AND message_id = ?
		)
	`, cand.ConversationID, OutgoingSendStatusSent, cand.MessageID, canon.MessageID).Scan(&linked)
	return linked, err
}

func isHistoricalPlaceholderCorroboratedTx(tx *sql.Tx, cand tmpCandidate, canon tmpCandidate) (kind string, ok bool, err error) {
	linked, lerr := isCanonicalLinkedToHistoricalTmpTx(tx, cand, canon)
	if lerr != nil {
		return "", false, lerr
	}
	if linked {
		return "linked_send_key", true, nil
	}
	if !strings.HasPrefix(cand.MessageID, "tmp_") {
		return "", false, nil
	}
	var keyMatched bool
	if err := tx.QueryRow(`
		SELECT EXISTS(
			SELECT 1
			FROM outgoing_send_keys
			WHERE conversation_id = ?
				AND status = ?
				AND (idempotency_key = ? OR message_id = ?)
				AND ? BETWEEN (created_at - ?) AND (MAX(created_at, updated_at) + ?)
		)
	`, cand.ConversationID, OutgoingSendStatusSent, cand.MessageID, cand.MessageID,
		canon.TimestampMS, tmpEchoLookbackMS, tmpEchoLookaheadMS).Scan(&keyMatched); err != nil {
		return "", false, err
	}
	if keyMatched {
		return "corroborated_send_window", true, nil
	}
	var schedMatched bool
	if err := tx.QueryRow(`
		SELECT EXISTS(
			SELECT 1
			FROM scheduled_messages
			WHERE conversation_id = ?
				AND status = ?
				AND sent_message_id = ?
		)
	`, cand.ConversationID, ScheduleStatusSent, cand.MessageID).Scan(&schedMatched); err != nil {
		return "", false, err
	}
	if schedMatched {
		return "corroborated_send_window", true, nil
	}
	return "", false, nil
}

func (s *Store) computeRepairOrphanTmpPairsTx(tx *sql.Tx, opts RepairOrphanOptions, withSnapshots bool) ([]repairMatchedPair, map[string][]tmpCandidate, error) {
	tmpRows, err := tx.Query(`
		SELECT m.message_id, m.conversation_id, m.body, m.timestamp_ms, m.mime_type, m.reply_to_id, COALESCE(s.ingest_seq, 0)
		FROM messages m
		LEFT JOIN message_ingest_seq s ON s.message_id = m.message_id
		WHERE m.is_from_me = 1
			AND (
				m.message_id GLOB 'tmp_*'
				OR EXISTS (
					SELECT 1 FROM outgoing_tmp_aliases a
					WHERE a.local_message_id = m.message_id AND a.echoed_message_id = ''
				)
			)
			AND m.status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
			AND IFNULL(m.source_platform, 'sms') IN ('', 'sms')
		ORDER BY m.timestamp_ms ASC, m.message_id ASC
	`)
	if err != nil {
		return nil, nil, err
	}
	rawTmps, err := scanTmpCandidates(tmpRows)
	if err != nil {
		return nil, nil, err
	}

	var contentTmps []tmpCandidate
	for _, c := range rawTmps {
		if hasMatchableTmpContent(c.Body, c.MimeType) {
			contentTmps = append(contentTmps, c)
		}
	}
	if len(contentTmps) == 0 {
		return nil, nil, nil
	}

	aliasWatermark, hasAlias, err := loadUnEchoedAliasWatermarksTx(tx, contentTmps)
	if err != nil {
		return nil, nil, err
	}

	var tmps []tmpCandidate
	convSet := make(map[string]struct{})
	for _, c := range contentTmps {
		if hasAlias[c.MessageID] {
			if aliasWatermark[c.MessageID] < 0 {
				continue
			}
		} else if !opts.IncludeHistoricalUnaliased || c.IngestSeq > 0 {
			continue
		}
		tmps = append(tmps, c)
		convSet[c.ConversationID] = struct{}{}
	}
	if len(tmps) == 0 {
		return nil, nil, nil
	}

	convIDs := make([]string, 0, len(convSet))
	for cid := range convSet {
		convIDs = append(convIDs, cid)
	}
	canonByConv, err := loadRepairCanonicalCandidatesByConvTx(tx, convIDs)
	if err != nil {
		return nil, nil, err
	}

	usedCanonical := make(map[string]bool)
	matchedPairByIdx := make([]*repairMatchedPair, len(tmps))

	// Pass 1: reserve ID-linked historical send keys first so an older
	// watermarked alias cannot claim a canonical row explicitly linked to a
	// later placeholder via outgoing_send_keys.
	if opts.RequireCanonicalLink || opts.RequireHistoricalCorroboration {
		for idx, tmp := range tmps {
			if hasAlias[tmp.MessageID] {
				continue
			}
			for i := range canonByConv[tmp.ConversationID] {
				canon := &canonByConv[tmp.ConversationID][i]
				if usedCanonical[canon.MessageID] || !tmpMatchesCanonical(tmp, *canon) {
					continue
				}
				linked, lerr := isCanonicalLinkedToHistoricalTmpTx(tx, tmp, *canon)
				if lerr != nil {
					return nil, nil, lerr
				}
				if !linked {
					continue
				}
				usedCanonical[canon.MessageID] = true
				matchedPairByIdx[idx] = &repairMatchedPair{
					conversationID: tmp.ConversationID,
					tmpID:          tmp.MessageID,
					canonID:        canon.MessageID,
					tmpTS:          tmp.TimestampMS,
					kind:           "linked_send_key",
				}
				break
			}
		}
	}

	// Pass 2: reserve watermarked aliases against remaining unreserved canonicals
	// before running unlinked send-window heuristics.
	for idx, tmp := range tmps {
		if matchedPairByIdx[idx] != nil || !hasAlias[tmp.MessageID] {
			continue
		}
		afterSeq := aliasWatermark[tmp.MessageID]
		for i := range canonByConv[tmp.ConversationID] {
			canon := &canonByConv[tmp.ConversationID][i]
			if usedCanonical[canon.MessageID] {
				continue
			}
			if canon.IngestSeq <= afterSeq || !tmpMatchesCanonical(tmp, *canon) {
				continue
			}
			usedCanonical[canon.MessageID] = true
			matchedPairByIdx[idx] = &repairMatchedPair{
				conversationID: tmp.ConversationID,
				tmpID:          tmp.MessageID,
				canonID:        canon.MessageID,
				tmpTS:          tmp.TimestampMS,
				kind:           "watermarked_alias",
			}
			break
		}
	}

	// Pass 3: match remaining unaliased historical placeholders using remaining
	// unreserved canonicals.
	if !opts.RequireCanonicalLink {
		for idx, tmp := range tmps {
			if matchedPairByIdx[idx] != nil || hasAlias[tmp.MessageID] {
				continue
			}
			var matchedCanon *tmpCandidate
			var matchedKind string
			ambiguous := false
			for i := range canonByConv[tmp.ConversationID] {
				canon := &canonByConv[tmp.ConversationID][i]
				if usedCanonical[canon.MessageID] {
					continue
				}
				if !tmpMatchesCanonical(tmp, *canon) {
					continue
				}
				kind := "historical_unaliased"
				if opts.RequireHistoricalCorroboration {
					corrobKind, corroborated, cerr := isHistoricalPlaceholderCorroboratedTx(tx, tmp, *canon)
					if cerr != nil {
						return nil, nil, cerr
					}
					if !corroborated {
						continue
					}
					kind = corrobKind
				}
				if matchedCanon != nil {
					ambiguous = true
					break
				}
				matchedCanon = canon
				matchedKind = kind
			}
			if ambiguous || matchedCanon == nil {
				continue
			}
			usedCanonical[matchedCanon.MessageID] = true
			matchedPairByIdx[idx] = &repairMatchedPair{
				conversationID: tmp.ConversationID,
				tmpID:          tmp.MessageID,
				canonID:        matchedCanon.MessageID,
				tmpTS:          tmp.TimestampMS,
				kind:           matchedKind,
			}
		}
	}

	var pairs []repairMatchedPair
	for _, p := range matchedPairByIdx {
		if p == nil {
			continue
		}
		if withSnapshots {
			snapshotJSON, serr := snapshotPlaceholderByIDTx(tx, p.tmpID)
			if serr != nil {
				return nil, nil, serr
			}
			p.snapshotJSON = snapshotJSON
		}
		pairs = append(pairs, *p)
	}
	return pairs, canonByConv, nil
}

func (s *Store) repairOrphanTmpPlaceholdersTx(tx *sql.Tx, opts RepairOrphanOptions) (int, error) {
	nowMS := time.Now().UnixMilli()
	maxDeletedTSByConv := make(map[string]int64)
	deleted, err := s.repairExpectedRemoteAliasesTx(tx, nowMS, maxDeletedTSByConv)
	if err != nil {
		return 0, err
	}

	pairs, _, err := s.computeRepairOrphanTmpPairsTx(tx, opts, true)
	if err != nil {
		return 0, err
	}
	if len(pairs) == 0 {
		if deleted > 0 {
			if err := recomputeConversationLastMessageTSIfAtMostTx(tx, maxDeletedTSByConv); err != nil {
				return 0, err
			}
		}
		return deleted, nil
	}

	toDelete := make([]string, 0, len(pairs))
	for _, p := range pairs {
		if prev, ok := maxDeletedTSByConv[p.conversationID]; !ok || p.tmpTS > prev {
			maxDeletedTSByConv[p.conversationID] = p.tmpTS
		}
		toDelete = append(toDelete, p.tmpID)
		if err := markTmpAliasProvisionalTx(tx, "repair:", "", p.tmpID, p.canonID, p.snapshotJSON, nowMS); err != nil {
			return 0, err
		}
	}

	if err := forEachStringBatch(toDelete, tmpSQLBatchSize, func(placeholders string, args []any) error {
		res, derr := s.deleteMessages(tx, `message_id IN (`+placeholders+`)`, args...)
		if derr != nil {
			return derr
		}
		if n, rerr := res.RowsAffected(); rerr == nil {
			deleted += int(n)
		}
		return nil
	}); err != nil {
		return 0, err
	}

	if err := recomputeConversationLastMessageTSIfAtMostTx(tx, maxDeletedTSByConv); err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *Store) migrateProvisionalAliasesConversationTx(tx *sql.Tx, sourceID, targetID string) error {
	if _, err := tx.Exec(`UPDATE outgoing_tmp_aliases SET conversation_id = ? WHERE conversation_id = ?`, targetID, sourceID); err != nil {
		return err
	}
	rows, err := tx.Query(`
		SELECT wire_tmp_id, provisional_msg_json
		FROM outgoing_tmp_aliases
		WHERE provisional_msg_json != ''
			AND json_extract(provisional_msg_json, '$.conversation_id') = ?
	`, sourceID)
	if err != nil {
		return err
	}
	type rowUpdate struct {
		wireTmpID string
		snapJSON  string
	}
	var updates []rowUpdate
	for rows.Next() {
		var wireID, rawJSON string
		if serr := rows.Scan(&wireID, &rawJSON); serr != nil {
			rows.Close()
			return serr
		}
		var snap provisionalPlaceholderSnapshot
		if uerr := json.Unmarshal([]byte(rawJSON), &snap); uerr != nil {
			rows.Close()
			return uerr
		}
		if snap.ConversationID != sourceID {
			continue
		}
		snap.ConversationID = targetID
		encoded, merr := json.Marshal(&snap)
		if merr != nil {
			rows.Close()
			return merr
		}
		updates = append(updates, rowUpdate{wireTmpID: wireID, snapJSON: string(encoded)})
	}
	if rerr := rows.Err(); rerr != nil {
		rows.Close()
		return rerr
	}
	rows.Close()

	for _, u := range updates {
		if _, err := tx.Exec(`UPDATE outgoing_tmp_aliases SET provisional_msg_json = ? WHERE wire_tmp_id = ?`, u.snapJSON, u.wireTmpID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) deleteAliasesForConversationTx(tx *sql.Tx, conversationID string) error {
	_, err := tx.Exec(`
		DELETE FROM outgoing_tmp_aliases
		WHERE conversation_id = ?
			OR local_message_id IN (SELECT message_id FROM messages WHERE conversation_id = ?)
			OR echoed_message_id IN (SELECT message_id FROM messages WHERE conversation_id = ?)
			OR (
				provisional_msg_json != ''
				AND json_extract(provisional_msg_json, '$.conversation_id') = ?
			)
	`, conversationID, conversationID, conversationID, conversationID)
	return err
}

// ListPendingGoogleBarePlaceholders returns legacy-store message IDs (and their
// conversations) for un-prefixed pending Google outgoing messages so V2 startup
// repair can reconcile pre-upgrade bare TransportRequestID rows.
func (s *Store) ListPendingGoogleBarePlaceholders() ([]Message, error) {
	rows, err := s.db.Query(`
		SELECT message_id, conversation_id, timestamp_ms, status
		FROM messages
		WHERE is_from_me = 1
			AND IFNULL(source_platform, 'sms') IN ('', 'sms')
			AND status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
			AND NOT (message_id GLOB 'tmp_*')
		ORDER BY timestamp_ms ASC, message_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if serr := rows.Scan(&m.MessageID, &m.ConversationID, &m.TimestampMS, &m.Status); serr != nil {
			return nil, serr
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
