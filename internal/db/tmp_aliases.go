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
	tmpSQLBatchSize          = 200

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

	canonicalGoogleEchoPredicate = `
		is_from_me = 1
		AND NOT (message_id GLOB 'tmp_*')
		AND status NOT LIKE 'OUTGOING_FAILED%'
		AND IFNULL(source_platform, 'sms') IN ('', 'sms')
	`

	unclaimedCanonicalEchoPredicate = `
		NOT EXISTS (
			SELECT 1 FROM outgoing_tmp_aliases a
			WHERE a.echoed_message_id = messages.message_id
				OR (a.echoed_message_id = '' AND a.local_message_id = messages.message_id)
		)
	`

	expiredTmpAliasPredicate = `
		created_at > 0 AND (
			(echoed_message_id = '' AND created_at < ?)
			OR (echoed_message_id != '' AND created_at < ?)
		)
	`

	pruneableExpiredTmpAliasPredicate = expiredTmpAliasPredicate + `
		AND NOT (
			echoed_message_id = ''
			AND EXISTS (
				SELECT 1 FROM messages m
				WHERE m.message_id = outgoing_tmp_aliases.local_message_id
			)
		)
	`
)

// RegisterOutgoingTmpAlias maps a wire-level TmpID (UUID sent to Google
// Messages) to the local placeholder message_id stored in messages.db and
// snapshots the current max messages.rowid so out-of-order untagged echo
// detection only considers rows inserted after dispatch begins.
func (s *Store) RegisterOutgoingTmpAlias(wireTmpID, localMessageID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	localMessageID = strings.TrimSpace(localMessageID)
	if wireTmpID == "" || localMessageID == "" {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, after_rowid, created_at)
		VALUES (?, ?, '', COALESCE((SELECT MAX(rowid) FROM messages), 0), ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			local_message_id = excluded.local_message_id,
			echoed_message_id = '',
			after_rowid = excluded.after_rowid,
			created_at = excluded.created_at
	`, wireTmpID, localMessageID, time.Now().UnixMilli())
	return err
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
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, after_rowid, created_at)
		VALUES (?, ?, '', -1, ?)
		ON CONFLICT(wire_tmp_id) DO NOTHING
	`, wireTmpID, localMessageID, time.Now().UnixMilli())
	return err
}

// EnsureOutgoingTmpAliasEchoed records an echoed canonical message_id for an
// early wireTmpID whose local placeholder had not been projected/inserted yet,
// without clobbering any previously recorded echoed_message_id.
func (s *Store) EnsureOutgoingTmpAliasEchoed(wireTmpID, canonicalMessageID string) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	canonicalMessageID = strings.TrimSpace(canonicalMessageID)
	if wireTmpID == "" || canonicalMessageID == "" || wireTmpID == canonicalMessageID {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, after_rowid, created_at)
		VALUES (?, ?, ?, -1, ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			echoed_message_id = CASE
				WHEN echoed_message_id = '' THEN excluded.echoed_message_id
				ELSE echoed_message_id
			END
	`, wireTmpID, wireTmpID, canonicalMessageID, time.Now().UnixMilli())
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
		ORDER BY created_at DESC, rowid DESC
		LIMIT 1
	`, localMessageID).Scan(&echoedID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return echoedID, err
}

func markTmpAliasEchoedTx(tx *sql.Tx, fallbackWirePrefix, wireTmpID, localID, canonicalID string, nowMS int64) error {
	wireTmpID = strings.TrimSpace(wireTmpID)
	localID = strings.TrimSpace(localID)
	canonicalID = strings.TrimSpace(canonicalID)
	if canonicalID == "" || (wireTmpID == "" && localID == "") {
		return nil
	}
	if wireTmpID != "" {
		res, err := tx.Exec(`
			UPDATE outgoing_tmp_aliases
			SET echoed_message_id = ?
			WHERE wire_tmp_id = ? AND echoed_message_id = ''
		`, canonicalID, wireTmpID)
		if err != nil {
			return err
		}
		if updated, uerr := res.RowsAffected(); uerr == nil && updated > 0 {
			return nil
		}
	} else {
		res, err := tx.Exec(`
			UPDATE outgoing_tmp_aliases
			SET echoed_message_id = ?
			WHERE rowid = (
				SELECT rowid FROM outgoing_tmp_aliases
				WHERE local_message_id = ? AND echoed_message_id = ''
				ORDER BY created_at DESC, rowid DESC
				LIMIT 1
			)
		`, canonicalID, localID)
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
		INSERT INTO outgoing_tmp_aliases (wire_tmp_id, local_message_id, echoed_message_id, after_rowid, created_at)
		VALUES (?, ?, ?, -1, ?)
		ON CONFLICT(wire_tmp_id) DO UPDATE SET
			echoed_message_id = CASE
				WHEN echoed_message_id = '' THEN excluded.echoed_message_id
				ELSE echoed_message_id
			END
	`, insertWireID, localID, canonicalID, nowMS)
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
		if err := forEachStringBatch(targetIDs, tmpSQLBatchSize, func(placeholders string, args []any) error {
			res, derr := s.deleteMessages(tx, `message_id IN (`+placeholders+`)`, args...)
			if derr != nil {
				return derr
			}
			if n, rerr := res.RowsAffected(); rerr == nil {
				deleted += n
			}
			return nil
		}); err != nil {
			return 0, false, err
		}
	}

	if canonicalMessageID != "" {
		if aliasMatched {
			if err := markTmpAliasEchoedTx(tx, "", wireTmpID, localID, canonicalMessageID, time.Now().UnixMilli()); err != nil {
				return 0, false, err
			}
		} else if deleted > 0 {
			if err := markTmpAliasEchoedTx(tx, "", wireTmpID, wireTmpID, canonicalMessageID, time.Now().UnixMilli()); err != nil {
				return 0, false, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return deleted, aliasMatched, nil
}

func resolveOutOfOrderGoogleEchoTx(tx *sql.Tx, m *Message, wireTmpID string) (string, bool, error) {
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
				AND EXISTS (
					SELECT 1 FROM messages c
					WHERE c.message_id = a.echoed_message_id
						AND c.conversation_id = ?
				)
			ORDER BY a.created_at DESC, a.rowid DESC
			LIMIT 1
		`, m.MessageID, m.ConversationID).Scan(&echoedID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return echoedID, echoedID != "", nil
	}

	var localID, echoedID string
	var afterRowID int64
	if err := tx.QueryRow(`
		SELECT local_message_id, echoed_message_id, after_rowid
		FROM outgoing_tmp_aliases
		WHERE wire_tmp_id = ?
	`, wireTmpID).Scan(&localID, &echoedID, &afterRowID); err != nil {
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
			return echoedID, true, nil
		}
		return "", false, nil
	}

	if m.TimestampMS <= 0 || (strings.TrimSpace(m.Body) == "" && strings.TrimSpace(m.MimeType) == "") {
		return "", false, nil
	}
	if plat := strings.TrimSpace(m.SourcePlatform); plat != "" && plat != "sms" {
		return "", false, nil
	}

	var extraFilter string
	var args []any
	if afterRowID >= 0 {
		extraFilter = `AND rowid > ?`
		args = []any{m.ConversationID, m.MessageID, afterRowID, m.TimestampMS - tmpEchoLookbackMS, m.TimestampMS + tmpEchoLookaheadMS}
	} else {
		extraFilter = `AND status IN ('OUTGOING_COMPLETE', 'OUTGOING_DELIVERED', 'OUTGOING_DISPLAYED', 'OUTGOING_SENT')`
		args = []any{m.ConversationID, m.MessageID, m.TimestampMS - tmpEchoLookbackMS, m.TimestampMS + tmpEchoLookaheadMS}
	}
	rows, qerr := tx.Query(`
		SELECT message_id, conversation_id, body, timestamp_ms, mime_type, reply_to_id
		FROM messages
		WHERE conversation_id = ?
			AND message_id != ?
			AND `+canonicalGoogleEchoPredicate+`
			`+extraFilter+`
			AND timestamp_ms BETWEEN ? AND ?
			AND `+unclaimedCanonicalEchoPredicate+`
		ORDER BY timestamp_ms ASC, message_id ASC
	`, args...)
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
	if err := markTmpAliasEchoedTx(tx, "", wireTmpID, localID, matchedCanonID, time.Now().UnixMilli()); err != nil {
		return "", false, err
	}
	return matchedCanonID, true, nil
}

type tmpCandidate struct {
	MessageID      string
	ConversationID string
	Body           string
	TimestampMS    int64
	MimeType       string
	ReplyToID      string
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
		if err := rows.Scan(&c.MessageID, &c.ConversationID, &c.Body, &c.TimestampMS, &c.MimeType, &c.ReplyToID); err != nil {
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
	if tmpBody != "" {
		return canonBody == tmpBody
	}
	// Media-only send: Google assigns a new server media_id on echo, so match
	// on empty body + matching normalized non-empty mime_type.
	return tmpHasMedia
}

// DeleteMatchingUnpairedTmpPlaceholder is the fallback when a fresh canonical
// outgoing Google echo arrives without a TmpID. It deletes at most one
// matching unpaired local placeholder (FIFO by timestamp) so repeated identical
// sends stay 1-to-1 and never falsely merge.
func (s *Store) DeleteMatchingUnpairedTmpPlaceholder(m *Message) (string, error) {
	if m == nil || !m.IsFromMe || m.MessageID == "" || strings.HasPrefix(m.MessageID, "tmp_") {
		return "", nil
	}
	if m.TimestampMS <= 0 || (strings.TrimSpace(m.Body) == "" && strings.TrimSpace(m.MimeType) == "") {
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
			AND message_id != ?
			AND `+unpairedTmpPlaceholderPredicate+`
			AND timestamp_ms BETWEEN ? AND ?
		ORDER BY timestamp_ms ASC, message_id ASC
	`, m.ConversationID, m.MessageID, m.TimestampMS-tmpEchoLookaheadMS, m.TimestampMS+tmpEchoLookbackMS)
	if err != nil {
		return "", err
	}
	candidates, err := scanTmpCandidates(rows)
	if err != nil {
		return "", err
	}

	canon := tmpCandidateFromMessage(m)
	var matchedID string
	for _, cand := range candidates {
		if tmpMatchesCanonical(cand, canon) {
			matchedID = cand.MessageID
			break
		}
	}
	if matchedID == "" {
		return "", nil
	}

	if _, err := s.deleteMessages(tx, `message_id = ?`, matchedID); err != nil {
		return "", err
	}
	if err := markTmpAliasEchoedTx(tx, "unpaired:", "", matchedID, m.MessageID, time.Now().UnixMilli()); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return matchedID, nil
}

// RepairOrphanTmpMessages removes orphaned local tmp_ outgoing placeholders
// that already have a confirmed canonical SMS/RCS outgoing echo in the same
// conversation (1-to-1 FIFO matching so genuinely pending or duplicate sends
// are never falsely merged), then prunes stale outgoing_tmp_aliases inside the
// same transaction while preserving aliases still referenced by live messages.
func (s *Store) RepairOrphanTmpMessages() (int, error) {
	unpairedCutoffMS := time.Now().Add(-tmpAliasRetention).UnixMilli()
	echoCutoffMS := time.Now().Add(-tmpEchoRetention).UnixMilli()

	var hasWork bool
	if err := s.db.QueryRow(`
		SELECT
			EXISTS(SELECT 1 FROM messages WHERE `+unpairedTmpPlaceholderPredicate+`)
			OR EXISTS(SELECT 1 FROM outgoing_tmp_aliases WHERE `+pruneableExpiredTmpAliasPredicate+`)
	`, unpairedCutoffMS, echoCutoffMS).Scan(&hasWork); err != nil {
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

	deleted, err := s.repairOrphanTmpPlaceholdersTx(tx)
	if err != nil {
		return 0, err
	}

	if _, err := tx.Exec(`DELETE FROM outgoing_tmp_aliases WHERE `+pruneableExpiredTmpAliasPredicate, unpairedCutoffMS, echoCutoffMS); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *Store) repairOrphanTmpPlaceholdersTx(tx *sql.Tx) (int, error) {
	tmpRows, err := tx.Query(`
		SELECT message_id, conversation_id, body, timestamp_ms, mime_type, reply_to_id
		FROM messages
		WHERE ` + unpairedTmpPlaceholderPredicate + `
		ORDER BY timestamp_ms ASC, message_id ASC
	`)
	if err != nil {
		return 0, err
	}
	rawTmps, err := scanTmpCandidates(tmpRows)
	if err != nil {
		return 0, err
	}

	var tmps []tmpCandidate
	convSet := make(map[string]struct{})
	for _, c := range rawTmps {
		if strings.TrimSpace(c.Body) == "" && strings.TrimSpace(c.MimeType) == "" {
			continue
		}
		tmps = append(tmps, c)
		convSet[c.ConversationID] = struct{}{}
	}
	if len(tmps) == 0 {
		return 0, nil
	}

	convIDs := make([]string, 0, len(convSet))
	for cid := range convSet {
		convIDs = append(convIDs, cid)
	}
	canonByConv := make(map[string][]tmpCandidate, len(convIDs))
	if err := forEachStringBatch(convIDs, tmpSQLBatchSize, func(placeholders string, args []any) error {
		cRows, qerr := tx.Query(`
			SELECT message_id, conversation_id, body, timestamp_ms, mime_type, reply_to_id
			FROM messages
			WHERE `+canonicalGoogleEchoPredicate+`
				AND conversation_id IN (`+placeholders+`)
				AND `+unclaimedCanonicalEchoPredicate+`
			ORDER BY timestamp_ms ASC, message_id ASC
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
		return 0, err
	}

	usedCanonical := make(map[string]bool)
	type matchedPair struct {
		tmpID   string
		canonID string
	}
	var pairs []matchedPair
	var toDelete []string
	maxDeletedTSByConv := make(map[string]int64)
	for _, tmp := range tmps {
		for _, canon := range canonByConv[tmp.ConversationID] {
			if usedCanonical[canon.MessageID] {
				continue
			}
			if tmpMatchesCanonical(tmp, canon) {
				usedCanonical[canon.MessageID] = true
				pairs = append(pairs, matchedPair{tmpID: tmp.MessageID, canonID: canon.MessageID})
				toDelete = append(toDelete, tmp.MessageID)
				if prev, ok := maxDeletedTSByConv[tmp.ConversationID]; !ok || tmp.TimestampMS > prev {
					maxDeletedTSByConv[tmp.ConversationID] = tmp.TimestampMS
				}
				break
			}
		}
	}

	if len(toDelete) == 0 {
		return 0, nil
	}

	nowMS := time.Now().UnixMilli()
	for _, p := range pairs {
		if err := markTmpAliasEchoedTx(tx, "repair:", "", p.tmpID, p.canonID, nowMS); err != nil {
			return 0, err
		}
	}

	deleted := 0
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
