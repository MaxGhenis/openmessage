package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const googlePendingSchema = `
	CREATE TABLE IF NOT EXISTS google_pending_texts (
		tmp_id TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL,
		body TEXT NOT NULL,
		reply_to_id TEXT NOT NULL,
		started_at INTEGER NOT NULL,
		acknowledged INTEGER NOT NULL DEFAULT 0,
		canonical_id TEXT NOT NULL DEFAULT '',
		next_pull INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS google_pending_texts_thread
		ON google_pending_texts(conversation_id, started_at);
	CREATE TABLE IF NOT EXISTS google_pending_history_gaps (
		message_id TEXT PRIMARY KEY REFERENCES messages(message_id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS google_pending_inferred_echoes (
		canonical_id TEXT PRIMARY KEY REFERENCES messages(message_id) ON DELETE CASCADE
	);
	CREATE UNIQUE INDEX IF NOT EXISTS google_pending_texts_echo
		ON google_pending_texts(canonical_id) WHERE canonical_id != '';
	CREATE TABLE IF NOT EXISTS google_pending_retries (
		conversation_id TEXT PRIMARY KEY,
		next_pull INTEGER NOT NULL DEFAULT 0
	);
`

// StageGoogleText records an invisible receipt before dispatch so an echo
// received before the ACK can still reconcile. No recovery path dispatches it.
func (s *Store) StageGoogleText(tmpID, thread, body, replyTo string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	if _, err := tx.Exec(`DELETE FROM google_pending_texts WHERE started_at < ?
		AND (acknowledged = 0 OR canonical_id != '')`, now.Add(-googlePendingCleanupAge).UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM google_pending_inferred_echoes WHERE NOT EXISTS (
		SELECT 1 FROM google_pending_texts p WHERE p.canonical_id = google_pending_inferred_echoes.canonical_id)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO google_pending_texts (tmp_id, conversation_id, body, reply_to_id, started_at)
		VALUES (?, ?, ?, ?, ?)`, tmpID, thread, body, replyTo, now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) AbandonGoogleText(tmpID string) error {
	_, err := s.db.Exec(`DELETE FROM google_pending_texts WHERE tmp_id = ? AND acknowledged = 0`, tmpID)
	return err
}

// AcknowledgeGoogleText makes the submitted body visible, retires its draft
// (if any) and completes the send key in a single transaction. A matched echo
// needs no pending bubble. The retained receipt prevents reusing that echo.
func (s *Store) AcknowledgeGoogleText(tmpID, draftID, key string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.Exec(`UPDATE google_pending_texts SET acknowledged = 1,
		body = CASE WHEN canonical_id = '' OR EXISTS (
			SELECT 1 FROM google_pending_inferred_echoes WHERE canonical_id = google_pending_texts.canonical_id
		) THEN body ELSE '' END, next_pull = ?
		WHERE tmp_id = ?`, now+5000, tmpID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if draftID != "" {
		if _, err := tx.Exec(`DELETE FROM drafts WHERE draft_id = ?`, draftID); err != nil {
			return err
		}
	}
	if key != "" {
		sendKeyMsgID := tmpID
		var canonicalID string
		if err := tx.QueryRow(`SELECT CASE WHEN canonical_id != '' AND NOT EXISTS (
				SELECT 1 FROM google_pending_inferred_echoes WHERE canonical_id = google_pending_texts.canonical_id
			) THEN canonical_id ELSE '' END
			FROM google_pending_texts WHERE tmp_id = ?`, tmpID).Scan(&canonicalID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if canonicalID != "" {
			sendKeyMsgID = canonicalID
		}
		if _, err := tx.Exec(`UPDATE outgoing_send_keys SET message_id = ?, status = ?, updated_at = ?
			WHERE idempotency_key = ?`, sendKeyMsgID, OutgoingSendStatusSent, now, key); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// StoreGoogleEcho persists canonical history and settles a separate pending
// receipt only when its submitted text is actually in the canonical row.
func (s *Store) StoreGoogleEcho(m *Message, tmpID string) error {
	_, err := s.storeGoogleMessageReconciled(m, tmpID, false, false, nil)
	return err
}

// RecoverGoogleEcho stores only a matched echo. Hand it to the other history
// store before committing receipt settlement, so a failed handoff can retry.
func (s *Store) RecoverGoogleEcho(m *Message, tmpID string, offer func() error) (bool, error) {
	res, err := s.storeGoogleMessageReconciled(m, tmpID, true, true, offer)
	if err != nil {
		return false, err
	}
	return res.MatchedPending, nil
}

func messageMateriallyChanged(before, after *Message) bool {
	if after == nil {
		return false
	}
	if before == nil {
		return true
	}
	return before.ConversationID != after.ConversationID ||
		before.SenderName != after.SenderName ||
		before.SenderNumber != after.SenderNumber ||
		before.Body != after.Body ||
		before.TimestampMS != after.TimestampMS ||
		before.Status != after.Status ||
		before.IsFromMe != after.IsFromMe ||
		before.MentionsMe != after.MentionsMe ||
		before.MediaID != after.MediaID ||
		before.MimeType != after.MimeType ||
		before.DecryptionKey != after.DecryptionKey ||
		before.Reactions != after.Reactions ||
		before.ReplyToID != after.ReplyToID ||
		before.Edited != after.Edited
}

func (s *Store) storeGoogleMessageReconciled(m *Message, wireTmpID string, advanceRecency, recoveryOnly bool, offer func() error) (*GoogleReconcileResult, error) {
	res := &GoogleReconcileResult{}
	if m == nil {
		return res, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// a. Resolve pendingTmpID via outgoing_tmp_aliases when wireTmpID is set.
	wireTmpID = strings.TrimSpace(wireTmpID)
	pendingTmpID := wireTmpID
	if wireTmpID != "" {
		var localID, aliasConv string
		qerr := tx.QueryRow(`SELECT local_message_id, conversation_id FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireTmpID).Scan(&localID, &aliasConv)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return nil, qerr
		}
		if qerr == nil && strings.TrimSpace(localID) != "" && (aliasConv == "" || aliasConv == m.ConversationID) {
			pendingTmpID = strings.TrimSpace(localID)
		}
	}

	// b. Load existing row before any upsert.
	beforeMsg, err := loadMessageByIDTx(tx, m.MessageID)
	if err != nil {
		return nil, err
	}
	exists := beforeMsg != nil
	var storedBody string
	if beforeMsg != nil {
		storedBody = beforeMsg.Body
	}

	// c. Pending receipt matching and settlement.
	body := m.Body
	var match string
	if m.IsFromMe && m.MessageID != "" && m.MessageID != pendingTmpID && !strings.HasPrefix(m.MessageID, "tmp_") {
		if pendingTmpID != "" {
			if body == "" {
				body = storedBody
			}
			if body == "" && !exists {
				var pending bool
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM google_pending_texts
					WHERE tmp_id = ? AND conversation_id = ? AND canonical_id = '')`, pendingTmpID, m.ConversationID).Scan(&pending); err != nil {
					return nil, err
				}
				if pending {
					// There is no canonical content yet. Keep the receipt and
					// do not show a second, empty outgoing bubble.
					return res, nil
				}
			}
			if m.Body != "" && m.MediaID == "" && m.MimeType == "" {
				match = pendingTmpID
			}
		} else {
			wasConfirmedText := exists && storedBody != "" && beforeMsg.MediaID == "" && beforeMsg.MimeType == "" &&
				isConfirmedGoogleOutgoingStatus(beforeMsg.Status)
			effBody := firstNonEmptyString(m.Body, storedBody)
			effMediaID := m.MediaID
			effMimeType := m.MimeType
			effReplyTo := m.ReplyToID
			effTS := m.TimestampMS
			effStatus := m.Status
			if exists {
				effMediaID = firstNonEmptyString(m.MediaID, beforeMsg.MediaID)
				effMimeType = firstNonEmptyString(m.MimeType, beforeMsg.MimeType)
				effReplyTo = firstNonEmptyString(m.ReplyToID, beforeMsg.ReplyToID)
				if effTS <= 0 {
					effTS = beforeMsg.TimestampMS
				}
				effStatus = firstNonEmptyString(m.Status, beforeMsg.Status)
			}
			if !wasConfirmedText && effBody != "" && effMediaID == "" && effMimeType == "" &&
				isConfirmedGoogleOutgoingStatus(effStatus) && effTS > 0 {
				body = effBody
				lower := effTS - tmpEchoLookaheadMS
				upper := effTS
				if !exists {
					upper = effTS + GooglePendingTrailingClockMS
				}
				// A replay of an already-confirmed content-bearing row is not a
				// new echo. Pair identical, otherwise indistinguishable sends
				// one-to-one in submission order. Unseen rows allow up to five
				// minutes of fast phone clock skew and two minutes of slow phone
				// clock skew; existing rows reaching a confirmed status keep
				// upper bounded at effTS so pre-staging rows cannot match.
				err := tx.QueryRow(`SELECT tmp_id FROM google_pending_texts
					WHERE conversation_id = ? AND body = ? AND reply_to_id = ? AND canonical_id = ''
					AND started_at BETWEEN ? AND ?
					AND NOT EXISTS (
						SELECT 1 FROM outgoing_tmp_aliases a
						WHERE a.echoed_message_id = ?
					)
					ORDER BY started_at, rowid LIMIT 1`, m.ConversationID, effBody, effReplyTo,
					lower, upper, m.MessageID).Scan(&match)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
			}
		}
	}
	if match != "" {
		if pendingTmpID != "" {
			if err := reconcileTaggedGoogleEcho(tx, m, pendingTmpID); err != nil {
				return nil, err
			}
		}
		result, err := tx.Exec(`UPDATE google_pending_texts
			SET canonical_id = ?, body = CASE WHEN acknowledged = 1 AND ? THEN '' ELSE body END
			WHERE tmp_id = ? AND conversation_id = ? AND body = ? AND canonical_id = ''
			AND NOT EXISTS (SELECT 1 FROM google_pending_texts WHERE canonical_id = ?)`,
			m.MessageID, pendingTmpID != "", match, m.ConversationID, body, m.MessageID)
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		res.MatchedPending = n != 0
	}
	if recoveryOnly && !res.MatchedPending {
		return &GoogleReconcileResult{}, nil
	}

	// d. Upsert message and record whether it was newly inserted or materially changed.
	state, err := s.upsertMessageAndIndexStateTx(tx, m, 0)
	if err != nil {
		return nil, err
	}
	afterMsg, err := loadMessageByIDTx(tx, m.MessageID)
	if err != nil {
		return nil, err
	}
	res.MessageChanged = !state.Existed || messageMateriallyChanged(beforeMsg, afterMsg)

	// e. Record inferred echo, offer to secondary store, record gap, and advance recency.
	if res.MatchedPending && wireTmpID == "" {
		if _, err := tx.Exec(`INSERT INTO google_pending_inferred_echoes (canonical_id) VALUES (?)`, m.MessageID); err != nil {
			return nil, err
		}
	}
	if res.MatchedPending && offer != nil {
		if err := offer(); err != nil {
			return nil, err
		}
	}
	if recoveryOnly && !exists {
		if _, err := tx.Exec(`INSERT INTO google_pending_history_gaps (message_id) VALUES (?)`, m.MessageID); err != nil {
			return nil, err
		}
	}
	if advanceRecency && m.TimestampMS > 0 && (recoveryOnly || MessageHasContent(m)) {
		r, err := tx.Exec(`UPDATE conversations SET last_message_ts = ?
			WHERE conversation_id = ? AND last_message_ts < ?`,
			m.TimestampMS, m.ConversationID, m.TimestampMS)
		if err != nil {
			return nil, err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n > 0 {
			res.RecencyChanged = true
		}
	}

	// f. Alias and placeholder reconciliation.
	nowMS := time.Now().UnixMilli()
	checkReconcile := m.IsFromMe && m.MessageID != "" && !strings.HasPrefix(m.MessageID, "tmp_")
	if checkReconcile {
		if wireTmpID != "" && wireTmpID != m.MessageID {
			deletedIDs, aliasMatched, claimed, restoredID, rerr := s.resolveExactTmpPlaceholderTx(tx, m.ConversationID, wireTmpID, m.MessageID, nowMS, true)
			if rerr != nil {
				return nil, rerr
			}
			res.DeletedPlaceholderIDs = deletedIDs
			res.MatchedAlias = aliasMatched && claimed
			res.RestoredPlaceholderID = restoredID
			if !aliasMatched && len(deletedIDs) == 0 && claimed {
				res.RecordedEarlyAlias = true
			}
		} else if !res.MatchedPending {
			// Untagged arrival: check authoritative V2 expected_remote_id within the same conversation before heuristic fallback.
			var expectedWireID string
			qrows, err := tx.Query(`
				SELECT a.wire_tmp_id, a.conversation_id, COALESCE(p.conversation_id, '')
				FROM outgoing_tmp_aliases a
				LEFT JOIN messages p ON p.message_id = a.local_message_id
				WHERE a.expected_remote_id = ? AND a.echoed_message_id = ''
				ORDER BY a.created_at ASC, a.rowid ASC
			`, m.MessageID)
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
			if expectedWireID != "" {
				deletedIDs, aliasMatched, claimed, restoredID, rerr := s.resolveExactTmpPlaceholderTx(tx, m.ConversationID, expectedWireID, m.MessageID, nowMS, false)
				if rerr != nil {
					return nil, rerr
				}
				res.DeletedPlaceholderIDs = deletedIDs
				res.MatchedAlias = aliasMatched && claimed
				res.RestoredPlaceholderID = restoredID
			} else {
				mergedMsg := afterMsg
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
		}
	}

	// g. Commit and return result.
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return res, nil
}

// A tag is stronger evidence than the earlier FIFO guess. Correct the
// pairing in the same transaction, without exposing duplicate web rows.
func reconcileTaggedGoogleEcho(tx *sql.Tx, m *Message, tmpID string) error {
	var previous string
	err := tx.QueryRow(`SELECT p.canonical_id FROM google_pending_texts p
		LEFT JOIN messages old ON old.message_id = p.canonical_id
		WHERE p.tmp_id = ? AND p.conversation_id = ? AND p.reply_to_id = ?
		AND (p.body = ? OR old.body = ?)`,
		tmpID, m.ConversationID, m.ReplyToID, m.Body, m.Body).Scan(&previous)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if previous == m.MessageID {
		_, err = tx.Exec(`DELETE FROM google_pending_inferred_echoes WHERE canonical_id = ?`, previous)
		return err
	}
	var inferred bool
	if previous != "" {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM google_pending_inferred_echoes WHERE canonical_id = ?)`, previous).Scan(&inferred); err != nil || !inferred {
			return err
		}
	}
	var displaced string
	err = tx.QueryRow(`SELECT p.tmp_id FROM google_pending_texts p
		JOIN google_pending_inferred_echoes i ON i.canonical_id = p.canonical_id
		WHERE p.canonical_id = ? AND p.tmp_id != ?`,
		m.MessageID, tmpID).Scan(&displaced)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if displaced == "" {
		// After a phone ID reset, an older exact receipt can own m.MessageID.
		// Delete that settled receipt first so the new tagged receipt can claim it.
		if _, err := tx.Exec(`DELETE FROM google_pending_texts
			WHERE canonical_id = ? AND tmp_id != ?
			AND NOT EXISTS (
				SELECT 1 FROM google_pending_inferred_echoes i WHERE i.canonical_id = google_pending_texts.canonical_id
			)`, m.MessageID, tmpID); err != nil {
			return err
		}
		var claimed bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM google_pending_texts WHERE canonical_id = ?)`, m.MessageID).Scan(&claimed); err != nil || claimed {
			return err
		}
	}
	// Existing databases may have cleared the inferred receipt's body. Restore
	// it from the previously stored canonical row, not the incoming tag's body.
	if displaced != "" {
		if _, err := tx.Exec(`UPDATE google_pending_texts SET body = COALESCE(NULLIF(body, ''),
			(SELECT body FROM messages WHERE message_id = canonical_id), ''), canonical_id = ''
			WHERE tmp_id = ?`, displaced); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE google_pending_texts SET canonical_id = '', body = ? WHERE tmp_id = ?`, m.Body, tmpID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM google_pending_inferred_echoes WHERE canonical_id = ?`, m.MessageID); err != nil {
		return err
	}
	if previous == "" {
		return nil
	}
	res, err := tx.Exec(`UPDATE google_pending_texts AS p SET canonical_id = ?,
		body = CASE WHEN acknowledged = 1 THEN '' ELSE body END
		WHERE tmp_id = (SELECT r.tmp_id FROM google_pending_texts r
			JOIN messages old ON old.message_id = ?
			LEFT JOIN message_ingest_seq s ON s.message_id = old.message_id
			WHERE r.tmp_id != ? AND r.conversation_id = old.conversation_id AND r.body = old.body
			AND r.reply_to_id = old.reply_to_id AND r.canonical_id = ''
			AND old.status IN `+confirmedGoogleOutgoingStatusSQL+`
			AND r.started_at BETWEEN old.timestamp_ms - ? AND old.timestamp_ms + ?
			AND NOT EXISTS (
				SELECT 1 FROM outgoing_tmp_aliases a
				WHERE a.local_message_id = r.tmp_id
				AND (a.after_seq < 0 OR COALESCE(s.ingest_seq, 0) <= a.after_seq)
			)
			ORDER BY r.started_at, r.rowid LIMIT 1)`,
		previous, previous, tmpID, tmpEchoLookaheadMS, GooglePendingTrailingClockMS)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		if _, err := tx.Exec(`DELETE FROM google_pending_inferred_echoes WHERE canonical_id = ?`, previous); err != nil {
			return err
		}
	}
	return nil
}

// GoogleHistoryBoundary excludes echoes stored ahead of a gap so a later
// ordinary history pull can still discover the intervening messages.
func (s *Store) GoogleHistoryBoundary(thread string) ([]*Message, error) {
	rows, err := s.db.Query(`SELECT `+messageColumns+` FROM messages
		WHERE conversation_id = ? AND message_id NOT IN (SELECT message_id FROM google_pending_history_gaps)
		ORDER BY timestamp_ms DESC, message_id DESC LIMIT 1`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ClearGoogleHistoryGap is called once an ordinary pull has reached the
// earlier history boundary and therefore filled the gap around this row.
func (s *Store) ClearGoogleHistoryGap(messageID string) error {
	_, err := s.db.Exec(`DELETE FROM google_pending_history_gaps WHERE message_id = ?`, messageID)
	return err
}

const (
	googleAckPendingStatus       = "GOOGLE_ACK_PENDING"
	googlePendingCleanupAge      = 24 * time.Hour
	GooglePendingTrailingClockMS = int64(2 * 60 * 1000)
)

// ResolveGoogleTmpAlias maps a wire tmp_id to its local receipt/message ID when
// an alias exists for the thread, or returns the trimmed wireTmpID unchanged.
func (s *Store) ResolveGoogleTmpAlias(thread, wireTmpID string) (string, error) {
	wireTmpID = strings.TrimSpace(wireTmpID)
	if wireTmpID == "" {
		return "", nil
	}
	var localID, aliasConv string
	err := s.db.QueryRow(`SELECT local_message_id, conversation_id FROM outgoing_tmp_aliases WHERE wire_tmp_id = ?`, wireTmpID).Scan(&localID, &aliasConv)
	if errors.Is(err, sql.ErrNoRows) {
		return wireTmpID, nil
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(localID) != "" && (aliasConv == "" || aliasConv == thread) {
		return strings.TrimSpace(localID), nil
	}
	return wireTmpID, nil
}

// LatestWebMessages reads the history page and acknowledged overlay in one
// SQLite snapshot, so an echo racing a refresh cannot produce a gap or a
// second bubble. The paging limit still applies only to canonical messages.
func (s *Store) LatestWebMessages(thread string, limit int) ([]*Message, error) {
	rows, err := s.db.Query(`
		SELECT * FROM (SELECT `+messageColumns+` FROM messages
			WHERE conversation_id = ? ORDER BY timestamp_ms DESC, message_id DESC LIMIT ?)
		UNION ALL
		SELECT tmp_id, conversation_id, '', '', body, started_at, ?, 1, 0,
			'', '', '', '', reply_to_id, 'sms', '', '', 0, '', 0
		FROM google_pending_texts WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = ''
		ORDER BY timestamp_ms DESC, message_id DESC`, thread, limit, googleAckPendingStatus, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages, err := scanMessages(rows)
	for _, msg := range messages {
		msg.AcknowledgedPending = msg.Status == googleAckPendingStatus
	}
	return messages, err
}

// GooglePendingTexts is a presentation-only overlay, never FTS/history.
func (s *Store) GooglePendingTexts(thread string) ([]*Message, error) {
	rows, err := s.db.Query(`SELECT tmp_id, body, reply_to_id, started_at
		FROM google_pending_texts WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = ''
		ORDER BY started_at DESC, tmp_id DESC`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []*Message
	for rows.Next() {
		m := &Message{ConversationID: thread, IsFromMe: true, Status: googleAckPendingStatus, AcknowledgedPending: true}
		if err := rows.Scan(&m.MessageID, &m.Body, &m.ReplyToID, &m.TimestampMS); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

// DueGooglePendingThreads bounds each pass, not the age of an unresolved receipt.
func (s *Store) DueGooglePendingThreads(now time.Time, limit int) ([]string, error) {
	nowMS := now.UnixMilli()
	rows, err := s.db.Query(`SELECT conversation_id FROM (
			SELECT conversation_id, next_pull FROM google_pending_texts
			WHERE acknowledged = 1 AND canonical_id = '' AND next_pull <= ?
			UNION ALL
			SELECT conversation_id, next_pull FROM google_pending_retries
			WHERE next_pull <= ?
		)
		GROUP BY conversation_id ORDER BY MIN(next_pull), conversation_id LIMIT ?`,
		nowMS, nowMS, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var threads []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		threads = append(threads, id)
	}
	return threads, rows.Err()
}

func (s *Store) ScheduleGooglePendingRetry(thread string, now, next time.Time) error {
	if strings.TrimSpace(thread) == "" {
		return nil
	}
	nextMS := next.UnixMilli()
	if next.IsZero() {
		nextMS = now.UnixMilli()
	}
	_, err := s.db.Exec(`INSERT INTO google_pending_retries (conversation_id, next_pull) VALUES (?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET next_pull = excluded.next_pull`,
		thread, nextMS)
	return err
}

func (s *Store) ClearGooglePendingRetry(thread string) error {
	_, err := s.db.Exec(`DELETE FROM google_pending_retries WHERE conversation_id = ?`, thread)
	return err
}

func (s *Store) DeferGooglePendingPull(thread string, now, next time.Time) error {
	cutoff := now.Add(-googlePendingCleanupAge).UnixMilli()
	slowNext := now.Add(time.Hour).UnixMilli()
	nextMS := next.UnixMilli()
	nowMS := now.UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE google_pending_texts
		SET next_pull = CASE WHEN started_at < ? THEN MAX(?, ?) ELSE ? END
		WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = '' AND next_pull <= ?`,
		cutoff, nextMS, slowNext, nextMS, thread, nowMS); err != nil {
		return err
	}
	// The retry row mirrors the thread's effective next_pull (the slowest
	// remaining receipt, or the defer's next when no receipt remains) so a
	// deferred thread stays due at the same boundary.
	retryNext := nextMS
	if thread != "" {
		var minNext sql.NullInt64
		if err := tx.QueryRow(`SELECT MIN(next_pull) FROM google_pending_texts
			WHERE conversation_id = ? AND acknowledged = 1 AND canonical_id = ''`, thread).Scan(&minNext); err != nil {
			return err
		}
		if minNext.Valid && minNext.Int64 > retryNext {
			retryNext = minNext.Int64
		}
	}
	if _, err := tx.Exec(`INSERT INTO google_pending_retries (conversation_id, next_pull) VALUES (?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET next_pull = excluded.next_pull`,
		thread, retryNext); err != nil {
		return err
	}
	return tx.Commit()
}
