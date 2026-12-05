package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	// Google echoes arrive ~0.3s-2.2s after SendMessage in practice; allow a
	// generous window for clock skew and carrier/RCS queuing without merging
	// unrelated historical sends.
	tmpEchoLookbackMS  int64 = 10_000
	tmpEchoLookaheadMS int64 = 300_000
	tmpAliasRetention        = 24 * time.Hour
	tmpEchoRetention         = 30 * 24 * time.Hour
)

// RegisterOutgoingTmpAlias maps a wire-level TmpID (UUID sent to Google
// Messages) to the local placeholder message_id stored in messages.db.
// Recording this before SendMessage lets echo handling reconcile both
// normal-order and out-of-order echoes.
func (s *Store) RegisterOutgoingTmpAlias(wireTmpID, localMessageID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	localMessageID = strings.TrimSpace(localMessageID)
	if wireTmpID == "" || localMessageID == "" {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, created_at)
		VALUES (?, ?, '', ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			local_message_id = excluded.local_message_id,
			echoed_message_id = '',
			created_at = excluded.created_at
	`, wireTmpID, localMessageID, time.Now().UnixMilli())
	return err
}

// DeleteOutgoingTmpAlias removes an alias for a send that failed or was
// rejected before reaching Google Messages.
func (s *Store) DeleteOutgoingTmpAlias(wireTmpID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	if wireTmpID == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireTmpID)
	return err
}

// GetEchoedMessageIDForTmp returns the canonical message_id if a send's echo
// already arrived and reconciled localMessageID.
func (s *Store) GetEchoedMessageIDForTmp(localMessageID string) (string, error) {
	localMessageID = strings.TrimSpace(localMessageID)
	if localMessageID == "" {
		return "", nil
	}
	var echoedID string
	err := s.db.QueryRow(`
		SELECT echoed_message_id
		FROM outgoing_tmp_aliases
		WHERE local_message_id = ? AND echoed_message_id != ''
		ORDER BY created_at DESC
		LIMIT 1
	`, localMessageID).Scan(&echoedID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return echoedID, err
}

// MessageExists reports whether a message row currently exists for messageID.
func (s *Store) MessageExists(messageID string) (bool, error) {
	if strings.TrimSpace(messageID) == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE message_id = ?)`, messageID).Scan(&exists)
	return exists, err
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

	var localID string
	if err := tx.QueryRow(`
		SELECT local_message_id
		FROM outgoing_tmp_aliases
		WHERE wire_tmp_id = ?
	`, wireTmpID).Scan(&localID); err == nil {
		aliasMatched = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}

	targetIDs := make([]string, 0, 2)
	if wireTmpID != canonicalMessageID {
		targetIDs = append(targetIDs, wireTmpID)
	}
	if localID != "" && localID != wireTmpID && localID != canonicalMessageID {
		targetIDs = append(targetIDs, localID)
	}

	if len(targetIDs) > 0 {
		placeholders := strings.Repeat("?,", len(targetIDs)-1) + "?"
		args := make([]any, len(targetIDs))
		for i, id := range targetIDs {
			args[i] = id
		}
		res, err := s.deleteMessages(tx, `message_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return 0, false, err
		}
		if n, rerr := res.RowsAffected(); rerr == nil {
			deleted = n
		}
	}

	if canonicalMessageID != "" {
		if aliasMatched {
			if _, err := tx.Exec(`
				UPDATE outgoing_tmp_aliases
				SET echoed_message_id = ?
				WHERE wire_tmp_id = ? AND echoed_message_id = ''
			`, canonicalMessageID, wireTmpID); err != nil {
				return 0, false, err
			}
		} else if deleted > 0 {
			if _, err := tx.Exec(`
				INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, created_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(wire_tmp_id) DO UPDATE SET
					echoed_message_id = excluded.echoed_message_id
			`, wireTmpID, wireTmpID, canonicalMessageID, time.Now().UnixMilli()); err != nil {
				return 0, false, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return deleted, aliasMatched, nil
}

type tmpCandidate struct {
	MessageID      string
	ConversationID string
	Body           string
	TimestampMS    int64
	MimeType       string
	ReplyToID      string
}

func tmpMatchesCanonical(tmp, canon tmpCandidate) bool {
	if tmp.ConversationID != canon.ConversationID || tmp.ReplyToID != canon.ReplyToID {
		return false
	}
	if canon.TimestampMS < tmp.TimestampMS-tmpEchoLookbackMS || canon.TimestampMS > tmp.TimestampMS+tmpEchoLookaheadMS {
		return false
	}
	tmpBody := strings.TrimSpace(tmp.Body)
	canonBody := strings.TrimSpace(canon.Body)
	if tmpBody != "" {
		return canonBody == tmpBody
	}
	// Media-only send: Google assigns a new server media_id on echo, so match
	// on empty body + matching non-empty mime_type.
	return tmp.MimeType != "" && canon.MimeType == tmp.MimeType
}

// DeleteMatchingUnpairedTmpPlaceholder is the fallback when a fresh canonical
// outgoing Google echo arrives without a TmpID. It deletes at most one
// matching unpaired local placeholder (FIFO by timestamp) so repeated identical
// sends stay 1-to-1 and never falsely merge.
func (s *Store) DeleteMatchingUnpairedTmpPlaceholder(m *Message) (string, error) {
	if m == nil || !m.IsFromMe || m.MessageID == "" || strings.HasPrefix(m.MessageID, "tmp_") {
		return "", nil
	}
	if strings.TrimSpace(m.Body) == "" && strings.TrimSpace(m.MimeType) == "" {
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

	// Never match a canonical message that already consumed a placeholder.
	var alreadyUsed bool
	if err := tx.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM outgoing_tmp_aliases WHERE echoed_message_id = ?
		)
	`, m.MessageID).Scan(&alreadyUsed); err != nil {
		return "", err
	}
	if alreadyUsed {
		return "", nil
	}

	rows, err := tx.Query(`
		SELECT message_id, conversation_id, body, timestamp_ms, mime_type, reply_to_id
		FROM messages
		WHERE conversation_id = ?
			AND is_from_me = 1
			AND message_id != ?
			AND (
				message_id LIKE 'tmp\_%' ESCAPE '\'
				OR EXISTS (
					SELECT 1 FROM outgoing_tmp_aliases a
					WHERE a.local_message_id = messages.message_id AND a.echoed_message_id = ''
				)
			)
			AND status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
			AND IFNULL(source_platform, 'sms') IN ('', 'sms')
			AND timestamp_ms BETWEEN ? AND ?
		ORDER BY timestamp_ms ASC, message_id ASC
	`, m.ConversationID, m.MessageID, m.TimestampMS-tmpEchoLookaheadMS, m.TimestampMS+tmpEchoLookbackMS)
	if err != nil {
		return "", err
	}

	canon := tmpCandidate{
		MessageID:      m.MessageID,
		ConversationID: m.ConversationID,
		Body:           m.Body,
		TimestampMS:    m.TimestampMS,
		MimeType:       m.MimeType,
		ReplyToID:      m.ReplyToID,
	}
	var matchedID string
	for rows.Next() {
		var cand tmpCandidate
		if err := rows.Scan(&cand.MessageID, &cand.ConversationID, &cand.Body, &cand.TimestampMS, &cand.MimeType, &cand.ReplyToID); err != nil {
			rows.Close()
			return "", err
		}
		if tmpMatchesCanonical(cand, canon) {
			matchedID = cand.MessageID
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	rows.Close()

	if matchedID == "" {
		return "", nil
	}

	if _, err := s.deleteMessages(tx, `message_id = ?`, matchedID); err != nil {
		return "", err
	}
	res, err := tx.Exec(`
		UPDATE outgoing_tmp_aliases
		SET echoed_message_id = ?
		WHERE local_message_id = ? AND echoed_message_id = ''
	`, m.MessageID, matchedID)
	if err != nil {
		return "", err
	}
	if updated, uerr := res.RowsAffected(); uerr == nil && updated == 0 {
		if _, err := tx.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, created_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(wire_tmp_id) DO UPDATE SET
				echoed_message_id = excluded.echoed_message_id
		`, "unpaired:"+matchedID, matchedID, m.MessageID, time.Now().UnixMilli()); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return matchedID, nil
}

// RepairOrphanTmpMessages removes orphaned local tmp_ outgoing placeholders
// that already have a confirmed canonical SMS/RCS outgoing echo in the same
// conversation (1-to-1 FIFO matching so genuinely pending or duplicate sends
// are never falsely merged). Also prunes stale outgoing_tmp_aliases rows.
func (s *Store) RepairOrphanTmpMessages() (int, error) {
	unpairedCutoffMS := time.Now().Add(-tmpAliasRetention).UnixMilli()
	echoCutoffMS := time.Now().Add(-tmpEchoRetention).UnixMilli()
	var hasExpiredAliases bool
	if err := s.db.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM outgoing_tmp_aliases
			WHERE created_at > 0 AND (
				(echoed_message_id = '' AND created_at < ?)
				OR (echoed_message_id != '' AND created_at < ?)
			)
		)
	`, unpairedCutoffMS, echoCutoffMS).Scan(&hasExpiredAliases); err != nil {
		return 0, err
	}
	if hasExpiredAliases {
		if _, err := s.db.Exec(`
			DELETE FROM outgoing_tmp_aliases
			WHERE created_at > 0 AND (
				(echoed_message_id = '' AND created_at < ?)
				OR (echoed_message_id != '' AND created_at < ?)
			)
		`, unpairedCutoffMS, echoCutoffMS); err != nil {
			return 0, err
		}
	}

	var hasCandidates bool
	if err := s.db.QueryRow(`
		SELECT EXISTS(
			SELECT 1 FROM messages
			WHERE is_from_me = 1
				AND message_id LIKE 'tmp\_%' ESCAPE '\'
				AND status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
				AND IFNULL(source_platform, 'sms') IN ('', 'sms')
		)
	`).Scan(&hasCandidates); err != nil {
		return 0, err
	}
	if !hasCandidates {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	tmpRows, err := tx.Query(`
		SELECT message_id, conversation_id, body, timestamp_ms, mime_type, reply_to_id
		FROM messages
		WHERE is_from_me = 1
			AND message_id LIKE 'tmp\_%' ESCAPE '\'
			AND status IN ('OUTGOING_SENDING', 'OUTGOING_SENT', '')
			AND IFNULL(source_platform, 'sms') IN ('', 'sms')
		ORDER BY timestamp_ms ASC, message_id ASC
	`)
	if err != nil {
		return 0, err
	}
	var tmps []tmpCandidate
	convSet := make(map[string]struct{})
	for tmpRows.Next() {
		var c tmpCandidate
		if err := tmpRows.Scan(&c.MessageID, &c.ConversationID, &c.Body, &c.TimestampMS, &c.MimeType, &c.ReplyToID); err != nil {
			tmpRows.Close()
			return 0, err
		}
		if strings.TrimSpace(c.Body) == "" && strings.TrimSpace(c.MimeType) == "" {
			continue
		}
		tmps = append(tmps, c)
		convSet[c.ConversationID] = struct{}{}
	}
	if err := tmpRows.Err(); err != nil {
		tmpRows.Close()
		return 0, err
	}
	tmpRows.Close()

	if len(tmps) == 0 {
		return 0, nil
	}

	convIDs := make([]string, 0, len(convSet))
	for cid := range convSet {
		convIDs = append(convIDs, cid)
	}
	canonByConv := make(map[string][]tmpCandidate, len(convIDs))
	const chunkSize = 200
	for start := 0; start < len(convIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(convIDs) {
			end = len(convIDs)
		}
		batch := convIDs[start:end]
		placeholders := strings.Repeat("?,", len(batch)-1) + "?"
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		cRows, err := tx.Query(`
			SELECT message_id, conversation_id, body, timestamp_ms, mime_type, reply_to_id
			FROM messages
			WHERE is_from_me = 1
				AND message_id NOT LIKE 'tmp\_%' ESCAPE '\'
				AND status NOT LIKE 'OUTGOING_FAILED%'
				AND IFNULL(source_platform, 'sms') IN ('', 'sms')
				AND conversation_id IN (`+placeholders+`)
				AND NOT EXISTS (
					SELECT 1 FROM outgoing_tmp_aliases a
					WHERE a.echoed_message_id = messages.message_id
				)
			ORDER BY timestamp_ms ASC, message_id ASC
		`, args...)
		if err != nil {
			return 0, err
		}
		for cRows.Next() {
			var c tmpCandidate
			if err := cRows.Scan(&c.MessageID, &c.ConversationID, &c.Body, &c.TimestampMS, &c.MimeType, &c.ReplyToID); err != nil {
				cRows.Close()
				return 0, err
			}
			canonByConv[c.ConversationID] = append(canonByConv[c.ConversationID], c)
		}
		if err := cRows.Err(); err != nil {
			cRows.Close()
			return 0, err
		}
		cRows.Close()
	}

	usedCanonical := make(map[string]bool)
	type matchedPair struct {
		tmpID   string
		canonID string
	}
	var pairs []matchedPair
	var toDelete []string
	affectedConvs := make(map[string]struct{})
	for _, tmp := range tmps {
		for _, canon := range canonByConv[tmp.ConversationID] {
			if usedCanonical[canon.MessageID] {
				continue
			}
			if tmpMatchesCanonical(tmp, canon) {
				usedCanonical[canon.MessageID] = true
				pairs = append(pairs, matchedPair{tmpID: tmp.MessageID, canonID: canon.MessageID})
				toDelete = append(toDelete, tmp.MessageID)
				affectedConvs[tmp.ConversationID] = struct{}{}
				break
			}
		}
	}

	if len(toDelete) == 0 {
		return 0, nil
	}

	nowMS := time.Now().UnixMilli()
	for _, p := range pairs {
		if _, err := tx.Exec(`
			INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, created_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(wire_tmp_id) DO UPDATE SET
				echoed_message_id = excluded.echoed_message_id
		`, "repair:"+p.tmpID, p.tmpID, p.canonID, nowMS); err != nil {
			return 0, err
		}
	}

	deleted := 0
	for start := 0; start < len(toDelete); start += chunkSize {
		end := start + chunkSize
		if end > len(toDelete) {
			end = len(toDelete)
		}
		batch := toDelete[start:end]
		placeholders := strings.Repeat("?,", len(batch)-1) + "?"
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		res, err := s.deleteMessages(tx, `message_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return 0, err
		}
		if n, rerr := res.RowsAffected(); rerr == nil {
			deleted += int(n)
		}
	}

	for cid := range affectedConvs {
		if _, err := tx.Exec(`
			UPDATE conversations
			SET last_message_ts = COALESCE((
				SELECT MAX(timestamp_ms)
				FROM messages
				WHERE conversation_id = ?
			), 0)
			WHERE conversation_id = ?
		`, cid, cid); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}
