package db

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// SignalSyncState records verified sent-timestamp, edit ordering, placeholder
// provenance, and Signal Desktop archive row identity for a Signal message.
type SignalSyncState struct {
	MessageID            string
	LiveEditedAtMS       int64
	EditCount            int
	SentAtVerified       bool
	BodySynthesized      bool
	BodySynthesizedKnown bool
	DesktopMessageID     string
}

// SignalDesktopReconcileParams supplies inputs for atomically reconciling a
// Signal Desktop message row against stored live/projected/Desktop messages.
type SignalDesktopReconcileParams struct {
	Message          *Message
	DesktopMessageID string
	HasSentAt        bool
	ResolveAccount   func(raw string) string
}

type signalQueryRower interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

type messageTranscriptSnapshot struct {
	transcript      string
	transcribedAtMS int64
	transcriptModel string
}

func (t messageTranscriptSnapshot) hasValue() bool {
	return strings.TrimSpace(t.transcript) != "" || t.transcribedAtMS != 0 || strings.TrimSpace(t.transcriptModel) != ""
}

func signalSyncBoolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func signalSyncStateIsZero(st *SignalSyncState) bool {
	if st == nil {
		return true
	}
	return st.LiveEditedAtMS == 0 &&
		st.EditCount == 0 &&
		!st.SentAtVerified &&
		!st.BodySynthesized &&
		!st.BodySynthesizedKnown &&
		strings.TrimSpace(st.DesktopMessageID) == ""
}

func cloneSignalSyncState(st *SignalSyncState, messageID string) *SignalSyncState {
	out := &SignalSyncState{MessageID: messageID}
	if st == nil {
		return out
	}
	*out = *st
	out.MessageID = messageID
	return out
}

func mergeSignalSyncStates(base, extra *SignalSyncState, targetID string) *SignalSyncState {
	out := cloneSignalSyncState(base, targetID)
	if extra == nil {
		return out
	}
	if extra.LiveEditedAtMS > out.LiveEditedAtMS {
		out.LiveEditedAtMS = extra.LiveEditedAtMS
	}
	if extra.EditCount > out.EditCount {
		out.EditCount = extra.EditCount
	}
	if extra.SentAtVerified {
		out.SentAtVerified = true
	}
	if !out.BodySynthesizedKnown && extra.BodySynthesizedKnown {
		out.BodySynthesized = extra.BodySynthesized
		out.BodySynthesizedKnown = true
	} else if out.BodySynthesizedKnown && extra.BodySynthesizedKnown && !extra.BodySynthesized {
		out.BodySynthesized = false
	}
	if strings.TrimSpace(out.DesktopMessageID) == "" && strings.TrimSpace(extra.DesktopMessageID) != "" {
		out.DesktopMessageID = strings.TrimSpace(extra.DesktopMessageID)
	}
	return out
}

// GetSignalSyncState loads the stored SignalSyncState for messageID, returning
// a zeroed state with MessageID populated when no row exists.
func (s *Store) GetSignalSyncState(messageID string) (*SignalSyncState, error) {
	return getSignalSyncStateTx(s.db, messageID)
}

func getSignalSyncStateTx(q signalQueryRower, messageID string) (*SignalSyncState, error) {
	st := &SignalSyncState{MessageID: messageID}
	if strings.TrimSpace(messageID) == "" {
		return st, nil
	}
	var sentAtVerified, bodySynthesized, bodySynthesizedKnown int
	err := q.QueryRow(`
		SELECT live_edited_at_ms, edit_count, sent_at_verified, body_synthesized, body_synthesized_known, desktop_message_id
		FROM signal_sync_state
		WHERE message_id = ?
	`, messageID).Scan(
		&st.LiveEditedAtMS,
		&st.EditCount,
		&sentAtVerified,
		&bodySynthesized,
		&bodySynthesizedKnown,
		&st.DesktopMessageID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.SentAtVerified = sentAtVerified != 0
	st.BodySynthesized = bodySynthesized != 0
	st.BodySynthesizedKnown = bodySynthesizedKnown != 0
	return st, nil
}

func upsertSignalSyncStateTx(exec sqlExecer, st *SignalSyncState) error {
	if st == nil || strings.TrimSpace(st.MessageID) == "" || signalSyncStateIsZero(st) {
		return nil
	}
	_, err := exec.Exec(`
		INSERT INTO signal_sync_state (
			message_id, live_edited_at_ms, edit_count, sent_at_verified,
			body_synthesized, body_synthesized_known, desktop_message_id
		)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			live_edited_at_ms = excluded.live_edited_at_ms,
			edit_count = excluded.edit_count,
			sent_at_verified = excluded.sent_at_verified,
			body_synthesized = excluded.body_synthesized,
			body_synthesized_known = excluded.body_synthesized_known,
			desktop_message_id = excluded.desktop_message_id
	`,
		st.MessageID,
		st.LiveEditedAtMS,
		st.EditCount,
		signalSyncBoolInt(st.SentAtVerified),
		signalSyncBoolInt(st.BodySynthesized),
		signalSyncBoolInt(st.BodySynthesizedKnown),
		strings.TrimSpace(st.DesktopMessageID),
	)
	return err
}

func recordSignalFoldedIDTx(tx *sql.Tx, oldID, canonicalID string) error {
	oldID = strings.TrimSpace(oldID)
	canonicalID = strings.TrimSpace(canonicalID)
	if oldID == "" || canonicalID == "" || oldID == canonicalID {
		return nil
	}
	if _, err := tx.Exec(`DELETE FROM signal_folded_ids WHERE old_id = ?`, canonicalID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE signal_folded_ids SET canonical_id = ? WHERE canonical_id = ?`, canonicalID, oldID); err != nil {
		return err
	}
	_, err := tx.Exec(`
		INSERT INTO signal_folded_ids (old_id, canonical_id)
		VALUES (?, ?)
		ON CONFLICT(old_id) DO UPDATE SET canonical_id = excluded.canonical_id
	`, oldID, canonicalID)
	return err
}

func resolveSignalFoldedIDQuery(q signalQueryRower, messageID string) (string, error) {
	cur := strings.TrimSpace(messageID)
	if cur == "" {
		return "", nil
	}
	for hop := 0; hop < 8; hop++ {
		var next string
		err := q.QueryRow(`SELECT canonical_id FROM signal_folded_ids WHERE old_id = ?`, cur).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			if hop == 0 {
				return "", nil
			}
			return cur, nil
		}
		if err != nil {
			return "", err
		}
		next = strings.TrimSpace(next)
		if next == "" || next == cur {
			return cur, nil
		}
		cur = next
	}
	return cur, nil
}

// ResolveSignalMessageByID fetches messageID from messages, following
// signal_folded_ids when a duplicate row was previously folded into a winner.
func (s *Store) ResolveSignalMessageByID(messageID string) (*Message, error) {
	msg, err := s.GetMessageByID(messageID)
	if err != nil || msg != nil {
		return msg, err
	}
	foldedID, err := resolveSignalFoldedIDQuery(s.db, messageID)
	if err != nil || foldedID == "" || foldedID == messageID {
		return nil, err
	}
	return s.GetMessageByID(foldedID)
}

func getMessageByIDQuery(q signalQueryRower, messageID string) (*Message, error) {
	if strings.TrimSpace(messageID) == "" {
		return nil, nil
	}
	m, err := scanMessageRow(q.QueryRow(`SELECT `+messageColumns+` FROM messages WHERE message_id = ?`, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

func signalMessageExistsQuery(q signalQueryRower, messageID string) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false
	}
	var exists bool
	if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE message_id = ?)`, messageID).Scan(&exists); err != nil {
		return false
	}
	return exists
}

func parseSignalTimestampMessageID(messageID string) (int64, bool) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(messageID), "signal:")
	if !ok || raw == "" || len(raw) > 18 || raw[0] < '1' || raw[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ts <= 0 {
		return 0, false
	}
	return ts, true
}

func isCanonicalSignalNumericID(messageID string) bool {
	_, ok := parseSignalTimestampMessageID(messageID)
	return ok
}

func isSignalReceivedOnlyRow(m *Message) bool {
	if m == nil {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") ||
		strings.HasPrefix(strings.TrimSpace(m.MessageID), "signal:received:")
}

func signalEffectiveSendTimestamp(m *Message) (int64, bool) {
	if m == nil || m.SourcePlatform != "signal" || strings.TrimSpace(m.MessageID) == "" || m.TimestampMS <= 0 {
		return 0, false
	}
	if isSignalReceivedOnlyRow(m) {
		return 0, false
	}
	if !m.IsFromMe && v2keys.NormalizeSignalAccount(m.SenderNumber) == "" {
		return 0, false
	}
	if m.IsFromMe {
		if ts, ok := parseSignalTimestampMessageID(m.MessageID); ok {
			return ts, true
		}
	}
	return m.TimestampMS, true
}

func signalRowsHoldDifferentTranscripts(a, b *Message) bool {
	if a == nil || b == nil {
		return false
	}
	ta := strings.TrimSpace(a.Transcript)
	tb := strings.TrimSpace(b.Transcript)
	return ta != "" && tb != "" && ta != tb
}

// signalMessageOutranks imposes a strict deterministic preference order across
// duplicate Signal rows: canonical numeric signal:<T> IDs win first so temporary
// or Desktop IDs never delete the canonical row, then edited rows, then most
// reactions, then longest body (counted in runes like SQLite length()), then
// lowest message_id.
func signalMessageOutranks(a, b *Message) bool {
	aCanon := a.IsFromMe && isCanonicalSignalNumericID(a.MessageID)
	bCanon := b.IsFromMe && isCanonicalSignalNumericID(b.MessageID)
	if aCanon != bCanon {
		return aCanon
	}
	if a.Edited != b.Edited {
		return a.Edited
	}
	ar, br := utf8.RuneCountInString(a.Reactions), utf8.RuneCountInString(b.Reactions)
	if ar != br {
		return ar > br
	}
	ab, bb := utf8.RuneCountInString(a.Body), utf8.RuneCountInString(b.Body)
	if ab != bb {
		return ab > bb
	}
	return a.MessageID < b.MessageID
}

func pickPreferredSignalSender(a, b string) string {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if ta == "" {
		return tb
	}
	if tb == "" {
		return ta
	}
	if strings.HasPrefix(ta, "+") && !strings.HasPrefix(tb, "+") {
		return ta
	}
	if strings.HasPrefix(tb, "+") && !strings.HasPrefix(ta, "+") {
		return tb
	}
	return ta
}

func copySignalTranscriptIfMissing(dst, src *Message) {
	if dst == nil || src == nil {
		return
	}
	if strings.TrimSpace(dst.Transcript) == "" && strings.TrimSpace(src.Transcript) != "" {
		dst.Transcript = src.Transcript
		dst.TranscribedAtMS = src.TranscribedAtMS
		dst.TranscriptModel = src.TranscriptModel
	}
}

func selectValidReplyToID(primary, fallback, selfID string, exists func(string) bool) string {
	p := strings.TrimSpace(primary)
	f := strings.TrimSpace(fallback)
	if p != "" && p != selfID && exists(p) {
		return p
	}
	if f != "" && f != selfID && exists(f) {
		return f
	}
	if p != "" && p != selfID {
		return p
	}
	if f != "" && f != selfID {
		return f
	}
	return ""
}

type signalCandKey struct {
	conversationID string
	outgoing       bool
	effectiveTS    int64
}

// dedupeSignalMessages merges metadata and references from losing duplicate
// Signal rows into the canonical winning row of each duplicate group and
// deletes the losers with their search index entries. Clean stores take only
// fast index-backed EXISTS checks and return immediately.
func (s *Store) dedupeSignalMessages() error {
	var foundSameTS bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE source_platform = 'signal'
				AND timestamp_ms > 0
				AND trim(message_id) != ''
				AND source_id NOT LIKE 'received:%'
				AND message_id NOT LIKE 'signal:received:%'
				AND (is_from_me != 0 OR trim(sender_number) != '')
			GROUP BY conversation_id, (is_from_me != 0), timestamp_ms
			HAVING count(*) > 1
		)`).Scan(&foundSameTS); err != nil {
		return err
	}
	var foundShiftedNumeric bool
	if !foundSameTS {
		if err := s.db.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM messages m1
				WHERE m1.source_platform = 'signal'
					AND m1.is_from_me != 0
					AND m1.message_id GLOB 'signal:[1-9]*'
					AND length(m1.message_id) <= 25
					AND substr(m1.message_id, 8) NOT GLOB '*[^0-9]*'
					AND CAST(substr(m1.message_id, 8) AS INTEGER) != m1.timestamp_ms
					AND EXISTS (
						SELECT 1 FROM messages m2
						WHERE m2.source_platform = 'signal'
							AND m2.conversation_id = m1.conversation_id
							AND m2.is_from_me != 0
							AND m2.timestamp_ms = CAST(substr(m1.message_id, 8) AS INTEGER)
							AND m2.message_id != m1.message_id
					)
			)`).Scan(&foundShiftedNumeric); err != nil {
			return err
		}
	}
	if !foundSameTS && !foundShiftedNumeric {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	targetKeys := map[signalCandKey]struct{}{}
	keyRows, err := tx.Query(`
		SELECT conversation_id, (is_from_me != 0) AS outgoing, timestamp_ms
		FROM messages
		WHERE source_platform = 'signal'
			AND timestamp_ms > 0
			AND trim(message_id) != ''
			AND source_id NOT LIKE 'received:%'
			AND message_id NOT LIKE 'signal:received:%'
			AND (is_from_me != 0 OR trim(sender_number) != '')
		GROUP BY conversation_id, (is_from_me != 0), timestamp_ms
		HAVING count(*) > 1
	`)
	if err != nil {
		return err
	}
	for keyRows.Next() {
		var conv string
		var outInt int
		var ts int64
		if err := keyRows.Scan(&conv, &outInt, &ts); err != nil {
			keyRows.Close()
			return err
		}
		targetKeys[signalCandKey{conversationID: conv, outgoing: outInt != 0, effectiveTS: ts}] = struct{}{}
	}
	if err := keyRows.Err(); err != nil {
		keyRows.Close()
		return err
	}
	keyRows.Close()

	shiftedRows, err := tx.Query(`
		SELECT m1.conversation_id, CAST(substr(m1.message_id, 8) AS INTEGER)
		FROM messages m1
		WHERE m1.source_platform = 'signal'
			AND m1.is_from_me != 0
			AND m1.message_id GLOB 'signal:[1-9]*'
			AND substr(m1.message_id, 8) NOT GLOB '*[^0-9]*'
			AND CAST(substr(m1.message_id, 8) AS INTEGER) != m1.timestamp_ms
			AND EXISTS (
				SELECT 1 FROM messages m2
				WHERE m2.source_platform = 'signal'
					AND m2.conversation_id = m1.conversation_id
					AND m2.is_from_me != 0
					AND m2.timestamp_ms = CAST(substr(m1.message_id, 8) AS INTEGER)
					AND m2.message_id != m1.message_id
			)
	`)
	if err != nil {
		return err
	}
	for shiftedRows.Next() {
		var conv string
		var ts int64
		if err := shiftedRows.Scan(&conv, &ts); err != nil {
			shiftedRows.Close()
			return err
		}
		if ts > 0 {
			targetKeys[signalCandKey{conversationID: conv, outgoing: true, effectiveTS: ts}] = struct{}{}
		}
	}
	if err := shiftedRows.Err(); err != nil {
		shiftedRows.Close()
		return err
	}
	shiftedRows.Close()

	if len(targetKeys) == 0 {
		return nil
	}

	orderedKeys := make([]signalCandKey, 0, len(targetKeys))
	for k := range targetKeys {
		orderedKeys = append(orderedKeys, k)
	}
	sort.Slice(orderedKeys, func(i, j int) bool {
		if orderedKeys[i].conversationID != orderedKeys[j].conversationID {
			return orderedKeys[i].conversationID < orderedKeys[j].conversationID
		}
		if orderedKeys[i].outgoing != orderedKeys[j].outgoing {
			return !orderedKeys[i].outgoing
		}
		return orderedKeys[i].effectiveTS < orderedKeys[j].effectiveTS
	})

	type foldGroup struct {
		winner     *Message
		origWinner Message
		losers     []*Message
		nextState  *SignalSyncState
	}
	var groups []*foldGroup
	loserToWinner := map[string]string{}
	var loserIDs []string

	for _, key := range orderedKeys {
		candidates, err := loadSignalCandidatesAtEffectiveTSTx(tx, key.conversationID, key.outgoing, key.effectiveTS)
		if err != nil {
			return err
		}
		if len(candidates) < 2 {
			continue
		}
		buckets := partitionSignalSenderBuckets(candidates, key.outgoing)
		for _, bucket := range buckets {
			if len(bucket) < 2 {
				continue
			}
			sort.Slice(bucket, func(i, j int) bool {
				return signalMessageOutranks(bucket[i], bucket[j])
			})
			winner := bucket[0]
			origWinner := *winner
			winnerState, err := getSignalSyncStateTx(tx, winner.MessageID)
			if err != nil {
				return err
			}
			mergedState := cloneSignalSyncState(winnerState, winner.MessageID)
			var accepted []*Message
			for _, loser := range bucket[1:] {
				if isCanonicalSignalNumericID(winner.MessageID) && isCanonicalSignalNumericID(loser.MessageID) {
					continue
				}
				loserState, err := getSignalSyncStateTx(tx, loser.MessageID)
				if err != nil {
					return err
				}
				if !canFoldSignalDuplicatePair(&origWinner, winner, loser, loserState) {
					continue
				}
				mergeSignalLoserIntoWinner(winner, loser)
				mergedState = mergeSignalSyncStates(mergedState, loserState, winner.MessageID)
				accepted = append(accepted, loser)
				loserToWinner[loser.MessageID] = winner.MessageID
				loserIDs = append(loserIDs, loser.MessageID)
			}
			if len(accepted) > 0 {
				if winner.IsFromMe {
					if ts, ok := parseSignalTimestampMessageID(winner.MessageID); ok && ts > 0 {
						winner.TimestampMS = ts
						mergedState.SentAtVerified = true
					}
				}
				groups = append(groups, &foldGroup{
					winner:     winner,
					origWinner: origWinner,
					losers:     accepted,
					nextState:  mergedState,
				})
			}
		}
	}

	if len(loserIDs) == 0 {
		return nil
	}

	resolveRef := func(id string) string {
		cur := strings.TrimSpace(id)
		for hop := 0; hop < len(loserToWinner) && cur != ""; hop++ {
			next, ok := loserToWinner[cur]
			if !ok || next == "" || next == cur {
				break
			}
			cur = next
		}
		return cur
	}
	loserSet := make(map[string]struct{}, len(loserIDs))
	for _, id := range loserIDs {
		loserSet[id] = struct{}{}
	}
	existsAfterDelete := func(id string) bool {
		id = strings.TrimSpace(id)
		if id == "" {
			return false
		}
		if _, deleted := loserSet[id]; deleted {
			return false
		}
		return signalMessageExistsQuery(tx, id)
	}

	for _, g := range groups {
		bestReply := selectValidReplyToID(resolveRef(g.winner.ReplyToID), "", g.winner.MessageID, existsAfterDelete)
		for _, loser := range g.losers {
			bestReply = selectValidReplyToID(bestReply, resolveRef(loser.ReplyToID), g.winner.MessageID, existsAfterDelete)
			finalTarget := resolveRef(g.winner.MessageID)
			if err := migrateMessageReferencesTx(tx, loser.MessageID, finalTarget); err != nil {
				return err
			}
			if err := recordSignalFoldedIDTx(tx, loser.MessageID, finalTarget); err != nil {
				return err
			}
		}
		g.winner.ReplyToID = bestReply
	}

	if err := deleteMessageIDsBatchTx(s, tx, loserIDs); err != nil {
		return err
	}

	for _, g := range groups {
		if err := s.persistMergedSignalWinnerTx(tx, g.winner, g.origWinner); err != nil {
			return err
		}
		if err := upsertSignalSyncStateTx(tx, g.nextState); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func loadSignalCandidatesAtEffectiveTSTx(q signalQueryRower, conversationID string, outgoing bool, effectiveTS int64) ([]*Message, error) {
	outInt := 0
	if outgoing {
		outInt = 1
	}
	rows, err := q.Query(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE conversation_id = ?
			AND timestamp_ms = ?
			AND source_platform = 'signal'
			AND (is_from_me != 0) = ?
	`, conversationID, effectiveTS, outInt)
	if err != nil {
		return nil, err
	}
	msgs, scanErr := scanMessages(rows)
	rows.Close()
	if scanErr != nil {
		return nil, scanErr
	}

	seen := make(map[string]struct{}, len(msgs)+1)
	var out []*Message
	for _, m := range msgs {
		ts, ok := signalEffectiveSendTimestamp(m)
		if !ok || ts != effectiveTS {
			continue
		}
		seen[m.MessageID] = struct{}{}
		out = append(out, m)
	}
	if outgoing {
		canonID := "signal:" + strconv.FormatInt(effectiveTS, 10)
		if _, already := seen[canonID]; !already {
			canon, err := getMessageByIDQuery(q, canonID)
			if err != nil {
				return nil, err
			}
			if canon != nil && canon.ConversationID == conversationID && canon.IsFromMe && canon.SourcePlatform == "signal" {
				if ts, ok := signalEffectiveSendTimestamp(canon); ok && ts == effectiveTS {
					out = append(out, canon)
				}
			}
		}
	}
	return out, nil
}

func partitionSignalSenderBuckets(candidates []*Message, outgoing bool) [][]*Message {
	if !outgoing {
		byNorm := map[string][]*Message{}
		var order []string
		for _, m := range candidates {
			norm := v2keys.NormalizeSignalAccount(m.SenderNumber)
			if norm == "" {
				continue
			}
			if _, exists := byNorm[norm]; !exists {
				order = append(order, norm)
			}
			byNorm[norm] = append(byNorm[norm], m)
		}
		out := make([][]*Message, 0, len(order))
		for _, norm := range order {
			out = append(out, byNorm[norm])
		}
		return out
	}

	byNorm := map[string][]*Message{}
	var order []string
	var senderless []*Message
	for _, m := range candidates {
		norm := v2keys.NormalizeSignalAccount(m.SenderNumber)
		if norm == "" {
			senderless = append(senderless, m)
			continue
		}
		if _, exists := byNorm[norm]; !exists {
			order = append(order, norm)
		}
		byNorm[norm] = append(byNorm[norm], m)
	}
	if len(order) == 1 && len(senderless) > 0 {
		only := order[0]
		byNorm[only] = append(byNorm[only], senderless...)
		senderless = nil
	}
	out := make([][]*Message, 0, len(order)+1)
	for _, norm := range order {
		out = append(out, byNorm[norm])
	}
	if len(senderless) > 0 {
		out = append(out, senderless)
	}
	return out
}

func canFoldSignalDuplicatePair(origWinner, currentWinner, loser *Message, loserState *SignalSyncState) bool {
	if origWinner == nil || currentWinner == nil || loser == nil {
		return false
	}
	if signalRowsHoldDifferentTranscripts(currentWinner, loser) {
		return false
	}
	if isCanonicalSignalNumericID(origWinner.MessageID) &&
		strings.HasPrefix(loser.MessageID, "signal:local:") &&
		(loserState == nil || !loserState.SentAtVerified) {
		wb := strings.TrimSpace(origWinner.Body)
		lb := strings.TrimSpace(loser.Body)
		if !origWinner.Edited && !loser.Edited && wb != "" && lb != "" && wb != lb {
			return false
		}
	}
	return true
}

func mergeSignalLoserIntoWinner(winner, loser *Message) {
	if winner == nil || loser == nil {
		return
	}
	winner.SenderNumber = pickPreferredSignalSender(winner.SenderNumber, loser.SenderNumber)
	if strings.TrimSpace(winner.SenderName) == "" && strings.TrimSpace(loser.SenderName) != "" {
		winner.SenderName = loser.SenderName
	}
	if loser.Edited && !winner.Edited && strings.TrimSpace(loser.Body) != "" {
		winner.Body = loser.Body
		winner.Edited = true
	} else if strings.TrimSpace(winner.Body) == "" && strings.TrimSpace(loser.Body) != "" {
		winner.Body = loser.Body
	}
	if loser.Edited {
		winner.Edited = true
	}
	if strings.TrimSpace(winner.MediaID) == "" && strings.TrimSpace(loser.MediaID) != "" {
		winner.MediaID = loser.MediaID
		if strings.TrimSpace(winner.MimeType) == "" {
			winner.MimeType = loser.MimeType
		}
		if strings.TrimSpace(winner.DecryptionKey) == "" {
			winner.DecryptionKey = loser.DecryptionKey
		}
	} else if strings.TrimSpace(winner.MimeType) == "" && strings.TrimSpace(loser.MimeType) != "" {
		winner.MimeType = loser.MimeType
	}
	if strings.TrimSpace(winner.Reactions) == "" && strings.TrimSpace(loser.Reactions) != "" {
		winner.Reactions = loser.Reactions
	}
	copySignalTranscriptIfMissing(winner, loser)
	if loser.MentionsMe {
		winner.MentionsMe = true
	}
	if strings.TrimSpace(winner.SourceID) == "" && strings.TrimSpace(loser.SourceID) != "" {
		winner.SourceID = loser.SourceID
	}
}

func (s *Store) persistMergedSignalWinnerTx(tx *sql.Tx, winner *Message, orig Message) error {
	if *winner == orig {
		return nil
	}
	execUpdate := func(includeBody bool) error {
		cols := []string{
			"sender_name = ?",
			"sender_number = ?",
			"timestamp_ms = ?",
			"edited = ?",
			"mentions_me = ?",
			"media_id = ?",
			"mime_type = ?",
			"decryption_key = ?",
			"reactions = ?",
			"reply_to_id = ?",
			"source_id = ?",
			"transcript = ?",
			"transcribed_at = ?",
			"transcript_model = ?",
		}
		args := []any{
			winner.SenderName,
			winner.SenderNumber,
			winner.TimestampMS,
			winner.Edited,
			winner.MentionsMe,
			winner.MediaID,
			winner.MimeType,
			winner.DecryptionKey,
			winner.Reactions,
			winner.ReplyToID,
			winner.SourceID,
			winner.Transcript,
			winner.TranscribedAtMS,
			winner.TranscriptModel,
		}
		if includeBody {
			cols = append(cols, "body = ?")
			args = append(args, winner.Body)
		}
		args = append(args, winner.MessageID)
		_, err := tx.Exec(`UPDATE messages SET `+strings.Join(cols, ", ")+` WHERE message_id = ?`, args...)
		return err
	}
	if winner.Body != orig.Body {
		return s.withSearchIndexSyncTx(tx, winner.MessageID, func(existed bool) (bool, error) {
			if !existed {
				return false, nil
			}
			err := execUpdate(true)
			return err == nil, err
		})
	}
	return execUpdate(false)
}

func deleteMessageIDsBatchTx(s *Store, tx *sql.Tx, ids []string) error {
	const batchSize = 500
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := s.deleteMessages(tx, fmt.Sprintf("message_id IN (%s)", placeholders), args...); err != nil {
			return err
		}
	}
	return nil
}

// SignalDuplicateWouldBeDropped reports whether inserting m under a new
// message_id would lose to an existing stored row in dedupeSignalMessages.
func (s *Store) SignalDuplicateWouldBeDropped(m *Message) (bool, error) {
	winner, err := findWinningSignalDuplicateQuery(s.db, m)
	if err != nil {
		return false, err
	}
	return winner != nil, nil
}

func findWinningSignalDuplicateQuery(q signalQueryRower, m *Message) (*Message, error) {
	effectiveTS, ok := signalEffectiveSendTimestamp(m)
	if !ok {
		return nil, nil
	}
	stored, err := loadSignalCandidatesAtEffectiveTSTx(q, m.ConversationID, m.IsFromMe, effectiveTS)
	if err != nil || len(stored) == 0 {
		return nil, err
	}
	all := make([]*Message, 0, len(stored)+1)
	for _, cand := range stored {
		if cand.MessageID != m.MessageID {
			all = append(all, cand)
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	probe := *m
	all = append(all, &probe)
	buckets := partitionSignalSenderBuckets(all, m.IsFromMe)
	for _, bucket := range buckets {
		containsProbe := false
		for _, item := range bucket {
			if item == &probe {
				containsProbe = true
				break
			}
		}
		if !containsProbe || len(bucket) < 2 {
			continue
		}
		sort.Slice(bucket, func(i, j int) bool {
			return signalMessageOutranks(bucket[i], bucket[j])
		})
		winner := bucket[0]
		if winner == &probe {
			return nil, nil
		}
		if isCanonicalSignalNumericID(winner.MessageID) && isCanonicalSignalNumericID(probe.MessageID) {
			return nil, nil
		}
		probeState := &SignalSyncState{MessageID: probe.MessageID, SentAtVerified: !isSignalReceivedOnlyRow(&probe)}
		// Check whether any earlier member of the bucket already supplies a
		// conflicting transcript before probe would be reached.
		curWinner := *winner
		for _, item := range bucket[1:] {
			if item == &probe {
				break
			}
			st, err := getSignalSyncStateTx(q, item.MessageID)
			if err != nil {
				return nil, err
			}
			if canFoldSignalDuplicatePair(winner, &curWinner, item, st) {
				mergeSignalLoserIntoWinner(&curWinner, item)
			}
		}
		if !canFoldSignalDuplicatePair(winner, &curWinner, &probe, probeState) {
			return nil, nil
		}
		return winner, nil
	}
	return nil, nil
}

func (s *Store) countFoldableSignalDuplicates() (int, error) {
	rows, err := s.db.Query(`
		SELECT ` + messageColumns + `
		FROM messages
		WHERE source_platform = 'signal' AND timestamp_ms > 0
	`)
	if err != nil {
		return 0, err
	}
	msgs, scanErr := scanMessages(rows)
	rows.Close()
	if scanErr != nil {
		return 0, scanErr
	}
	byKey := map[signalCandKey][]*Message{}
	for _, m := range msgs {
		ts, ok := signalEffectiveSendTimestamp(m)
		if !ok {
			continue
		}
		k := signalCandKey{conversationID: m.ConversationID, outgoing: m.IsFromMe, effectiveTS: ts}
		byKey[k] = append(byKey[k], m)
	}
	count := 0
	for k, cands := range byKey {
		if len(cands) < 2 {
			continue
		}
		for _, bucket := range partitionSignalSenderBuckets(cands, k.outgoing) {
			if len(bucket) < 2 {
				continue
			}
			sort.Slice(bucket, func(i, j int) bool {
				return signalMessageOutranks(bucket[i], bucket[j])
			})
			origWinner := *bucket[0]
			curWinner := *bucket[0]
			for _, loser := range bucket[1:] {
				if isCanonicalSignalNumericID(origWinner.MessageID) && isCanonicalSignalNumericID(loser.MessageID) {
					continue
				}
				st, err := getSignalSyncStateTx(s.db, loser.MessageID)
				if err != nil {
					return 0, err
				}
				if canFoldSignalDuplicatePair(&origWinner, &curWinner, loser, st) {
					mergeSignalLoserIntoWinner(&curWinner, loser)
					count++
				}
			}
		}
	}
	return count, nil
}

func (s *Store) foldMatchingSignalLocalOnOutgoingTx(tx *sql.Tx, canonical *Message) (messageTranscriptSnapshot, error) {
	var snap messageTranscriptSnapshot
	if canonical == nil || !canonical.IsFromMe || canonical.SourcePlatform != "signal" {
		return snap, nil
	}
	ts, ok := parseSignalTimestampMessageID(canonical.MessageID)
	if !ok || ts <= 0 || canonical.TimestampMS != ts {
		return snap, nil
	}
	localID := "signal:" + v2keys.SignalLocalAlias(canonical.ConversationID, ts)
	if localID == canonical.MessageID {
		return snap, nil
	}
	local, err := getMessageByIDQuery(tx, localID)
	if err != nil || local == nil {
		return snap, err
	}
	if local.ConversationID != canonical.ConversationID || !local.IsFromMe || local.SourcePlatform != "signal" || isSignalReceivedOnlyRow(local) {
		return snap, nil
	}
	ca := strings.TrimSpace(canonical.SenderNumber)
	la := strings.TrimSpace(local.SenderNumber)
	if ca != "" && la != "" && !v2keys.SignalAccountsMatch(ca, la) && !v2keys.SignalPhoneNationalSuffixMatch(ca, la) {
		return snap, nil
	}
	if signalRowsHoldDifferentTranscripts(canonical, local) {
		return snap, nil
	}
	localState, err := getSignalSyncStateTx(tx, localID)
	if err != nil {
		return snap, err
	}
	if !canFoldSignalDuplicatePair(canonical, canonical, local, localState) {
		return snap, nil
	}

	canonical.SenderNumber = pickPreferredSignalSender(canonical.SenderNumber, local.SenderNumber)
	if strings.TrimSpace(canonical.SenderName) == "" {
		canonical.SenderName = local.SenderName
	}
	if local.Edited && !canonical.Edited && strings.TrimSpace(local.Body) != "" {
		canonical.Body = local.Body
		canonical.Edited = true
	}
	if strings.TrimSpace(canonical.MediaID) == "" && strings.TrimSpace(local.MediaID) != "" {
		canonical.MediaID = local.MediaID
		canonical.MimeType = local.MimeType
		canonical.DecryptionKey = local.DecryptionKey
	}
	if strings.TrimSpace(canonical.Reactions) == "" && strings.TrimSpace(local.Reactions) != "" {
		canonical.Reactions = local.Reactions
	}
	canonical.ReplyToID = selectValidReplyToID(canonical.ReplyToID, local.ReplyToID, canonical.MessageID, func(id string) bool {
		return id != localID && signalMessageExistsQuery(tx, id)
	})
	if local.MentionsMe {
		canonical.MentionsMe = true
	}
	if strings.TrimSpace(canonical.Transcript) == "" && strings.TrimSpace(local.Transcript) != "" {
		snap = messageTranscriptSnapshot{
			transcript:      local.Transcript,
			transcribedAtMS: local.TranscribedAtMS,
			transcriptModel: local.TranscriptModel,
		}
	}

	if err := migrateMessageReferencesTx(tx, localID, canonical.MessageID); err != nil {
		return messageTranscriptSnapshot{}, err
	}
	if err := recordSignalFoldedIDTx(tx, localID, canonical.MessageID); err != nil {
		return messageTranscriptSnapshot{}, err
	}
	canonState, err := getSignalSyncStateTx(tx, canonical.MessageID)
	if err != nil {
		return messageTranscriptSnapshot{}, err
	}
	mergedState := mergeSignalSyncStates(canonState, localState, canonical.MessageID)
	mergedState.SentAtVerified = true
	if _, err := s.deleteMessages(tx, `message_id = ?`, localID); err != nil {
		return messageTranscriptSnapshot{}, err
	}
	if err := upsertSignalSyncStateTx(tx, mergedState); err != nil {
		return messageTranscriptSnapshot{}, err
	}
	return snap, nil
}

func signalDesktopLocalSlotMatches(
	localCand *Message,
	localState *SignalSyncState,
	incoming *Message,
	desktopMessageID string,
	resolveAccount func(string) string,
) bool {
	if localCand == nil {
		return true
	}
	if localCand.ConversationID != incoming.ConversationID || localCand.SourcePlatform != "signal" || !localCand.IsFromMe {
		return false
	}
	storedDesktopID := ""
	if localState != nil {
		storedDesktopID = strings.TrimSpace(localState.DesktopMessageID)
	}
	desktopMessageID = strings.TrimSpace(desktopMessageID)
	if storedDesktopID != "" && desktopMessageID != "" {
		return storedDesktopID == desktopMessageID
	}

	la := resolveAccount(localCand.SenderNumber)
	ia := resolveAccount(incoming.SenderNumber)
	if la == "" || ia == "" || v2keys.SignalAccountsMatch(la, ia) || v2keys.SignalPhoneNationalSuffixMatch(la, ia) {
		return true
	}
	// Pre-upgrade signal:local: rows lack DesktopMessageID. Match when the
	// message content matches so a full rescan of the same Desktop archive after
	// relinking signal-cli relabels the existing rows instead of duplicating
	// history, while isolating a different account's distinct message at the
	// same millisecond (#390).
	if localCand.Edited || strings.TrimSpace(localCand.Body) == strings.TrimSpace(incoming.Body) {
		return true
	}
	return false
}

func signalCanonicalMatchesDesktopImport(
	canon *Message,
	existingLocal *Message,
	incoming *Message,
	resolveAccount func(string) string,
) bool {
	if canon == nil || canon.ConversationID != incoming.ConversationID || canon.SourcePlatform != "signal" || !canon.IsFromMe {
		return false
	}
	if existingLocal != nil && signalRowsHoldDifferentTranscripts(existingLocal, canon) {
		return false
	}
	ca := resolveAccount(canon.SenderNumber)
	ia := resolveAccount(incoming.SenderNumber)
	checkExistingLocal := func() bool {
		if existingLocal == nil {
			return true
		}
		la := resolveAccount(existingLocal.SenderNumber)
		return la == "" || ca == "" || v2keys.SignalAccountsMatch(la, ca) || v2keys.SignalPhoneNationalSuffixMatch(la, ca)
	}
	if ca == "" || ia == "" || v2keys.SignalAccountsMatch(ca, ia) {
		return checkExistingLocal()
	}
	if v2keys.SignalPhoneNationalSuffixMatch(ca, ia) || !v2keys.SignalSendersDefinitelyConflict(ca, ia) {
		if canon.Edited || strings.TrimSpace(canon.Body) == strings.TrimSpace(incoming.Body) {
			return checkExistingLocal()
		}
	}
	return false
}

// ReconcileSignalDesktopMessage atomically imports or merges a Signal Desktop
// message inside a single transaction, adopting compatible canonical signal:<T>
// sends without overwriting another account's message (#390) or duplicating
// sent history across rescans.
func (s *Store) ReconcileSignalDesktopMessage(p SignalDesktopReconcileParams) (bool, bool, error) {
	if p.Message == nil {
		return false, false, nil
	}
	msg := *p.Message
	desktopID := strings.TrimSpace(p.DesktopMessageID)
	resolveAcct := func(raw string) string {
		if p.ResolveAccount != nil {
			return strings.TrimSpace(p.ResolveAccount(raw))
		}
		return strings.TrimSpace(raw)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()

	existsTx := func(id string) bool {
		return signalMessageExistsQuery(tx, id)
	}

	if !msg.IsFromMe {
		existing, err := getMessageByIDQuery(tx, msg.MessageID)
		if err != nil {
			return false, false, err
		}
		if existing == nil {
			if p.HasSentAt {
				winner, err := findWinningSignalDuplicateQuery(tx, &msg)
				if err != nil {
					return false, false, err
				}
				if winner != nil {
					updated, err := s.mergeDesktopMetadataIntoWinnerTx(tx, winner, &msg, desktopID, existsTx)
					if err != nil {
						return false, false, err
					}
					if err := recordSignalFoldedIDTx(tx, msg.MessageID, winner.MessageID); err != nil {
						return false, false, err
					}
					if err := tx.Commit(); err != nil {
						return false, false, err
					}
					return false, updated, nil
				}
			}
			if err := s.upsertMessageAndIndexTx(tx, &msg); err != nil {
				return false, false, err
			}
			if err := upsertSignalSyncStateTx(tx, &SignalSyncState{
				MessageID:        msg.MessageID,
				SentAtVerified:   p.HasSentAt,
				DesktopMessageID: desktopID,
			}); err != nil {
				return false, false, err
			}
			if err := tx.Commit(); err != nil {
				return false, false, err
			}
			return true, false, nil
		}

		updated, err := s.upsertDesktopIntoTargetTx(tx, existing, &msg, p.HasSentAt, desktopID, false, existsTx)
		if err != nil {
			return false, false, err
		}
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return false, updated, nil
	}

	// Outgoing Desktop row: check the shared signal:local: slot first.
	localCand, err := getMessageByIDQuery(tx, msg.MessageID)
	if err != nil {
		return false, false, err
	}
	var localState *SignalSyncState
	if localCand != nil {
		localState, err = getSignalSyncStateTx(tx, localCand.MessageID)
		if err != nil {
			return false, false, err
		}
	}

	var existingLocal *Message
	preserveTargetPlusSender := false
	if localCand != nil {
		if signalDesktopLocalSlotMatches(localCand, localState, &msg, desktopID, resolveAcct) {
			existingLocal = localCand
			la := resolveAcct(localCand.SenderNumber)
			ma := resolveAcct(msg.SenderNumber)
			if v2keys.SignalPhoneNationalSuffixMatch(la, ma) && strings.HasPrefix(strings.TrimSpace(localCand.SenderNumber), "+") {
				preserveTargetPlusSender = true
			}
		} else {
			scope := "desktop:" + desktopID
			if desktopID == "" {
				scope = "desktop-account:" + v2keys.NormalizeSignalAccount(msg.SenderNumber)
			}
			hash := v2keys.SignalIncomingSourceID(msg.ConversationID, scope, msg.TimestampMS)
			msg.MessageID = "signal:local:" + hash
			if p.HasSentAt {
				msg.SourceID = "local:" + hash
			} else {
				msg.SourceID = "received:" + hash
			}
			existingLocal, err = getMessageByIDQuery(tx, msg.MessageID)
			if err != nil {
				return false, false, err
			}
			if existingLocal != nil {
				localState, err = getSignalSyncStateTx(tx, existingLocal.MessageID)
				if err != nil {
					return false, false, err
				}
			} else {
				localState = nil
			}
		}
	}

	var canon *Message
	if p.HasSentAt && msg.TimestampMS > 0 {
		canonID := "signal:" + strconv.FormatInt(msg.TimestampMS, 10)
		cand, err := getMessageByIDQuery(tx, canonID)
		if err != nil {
			return false, false, err
		}
		if signalCanonicalMatchesDesktopImport(cand, existingLocal, &msg, resolveAcct) {
			canon = cand
		}
	}

	if canon != nil {
		foldedLocal := false
		var foldedTranscript messageTranscriptSnapshot
		canonState, err := getSignalSyncStateTx(tx, canon.MessageID)
		if err != nil {
			return false, false, err
		}
		if existingLocal != nil && existingLocal.MessageID != canon.MessageID {
			foldedLocal = true
			if localState != nil {
				canonState = mergeSignalSyncStates(canonState, localState, canon.MessageID)
			}
			if strings.TrimSpace(msg.SenderNumber) == "" && strings.TrimSpace(canon.SenderNumber) == "" {
				msg.SenderNumber = existingLocal.SenderNumber
			}
			if strings.TrimSpace(canon.SenderName) == "" && strings.TrimSpace(existingLocal.SenderName) != "" && msg.SenderName == "Me" {
				msg.SenderName = existingLocal.SenderName
			}
			if existingLocal.Edited && !canon.Edited {
				msg.Body = existingLocal.Body
				msg.Edited = true
			}
			if strings.TrimSpace(msg.MediaID) == "" && strings.TrimSpace(canon.MediaID) == "" && strings.TrimSpace(existingLocal.MediaID) != "" {
				msg.MediaID = existingLocal.MediaID
				msg.MimeType = existingLocal.MimeType
				msg.DecryptionKey = existingLocal.DecryptionKey
			}
			if strings.TrimSpace(msg.Reactions) == "" && strings.TrimSpace(canon.Reactions) == "" && strings.TrimSpace(existingLocal.Reactions) != "" {
				msg.Reactions = existingLocal.Reactions
			}
			if existingLocal.MentionsMe {
				msg.MentionsMe = true
			}
			msg.ReplyToID = selectValidReplyToID(msg.ReplyToID, existingLocal.ReplyToID, canon.MessageID, func(id string) bool {
				return id != existingLocal.MessageID && existsTx(id)
			})
			if strings.TrimSpace(canon.Transcript) == "" && strings.TrimSpace(existingLocal.Transcript) != "" {
				foldedTranscript = messageTranscriptSnapshot{
					transcript:      existingLocal.Transcript,
					transcribedAtMS: existingLocal.TranscribedAtMS,
					transcriptModel: existingLocal.TranscriptModel,
				}
			}
			if err := migrateMessageReferencesTx(tx, existingLocal.MessageID, canon.MessageID); err != nil {
				return false, false, err
			}
			if err := recordSignalFoldedIDTx(tx, existingLocal.MessageID, canon.MessageID); err != nil {
				return false, false, err
			}
			if _, err := s.deleteMessages(tx, `message_id = ?`, existingLocal.MessageID); err != nil {
				return false, false, err
			}
			if err := upsertSignalSyncStateTx(tx, canonState); err != nil {
				return false, false, err
			}
		}

		ca := resolveAcct(canon.SenderNumber)
		ma := resolveAcct(msg.SenderNumber)
		keepCanonPlus := strings.HasPrefix(strings.TrimSpace(canon.SenderNumber), "+") &&
			!strings.HasPrefix(strings.TrimSpace(msg.SenderNumber), "+") &&
			(v2keys.SignalPhoneNationalSuffixMatch(ca, ma) || !v2keys.SignalSendersDefinitelyConflict(ca, ma))

		msg.MessageID = canon.MessageID
		msg.SourceID = canon.SourceID
		updated, err := s.upsertDesktopIntoTargetTx(tx, canon, &msg, true, desktopID, keepCanonPlus, existsTx)
		if err != nil {
			return false, false, err
		}
		if foldedTranscript.hasValue() {
			if _, err := tx.Exec(`
				UPDATE messages
				SET transcript = ?, transcribed_at = ?, transcript_model = ?
				WHERE message_id = ? AND trim(transcript) = ''
			`, foldedTranscript.transcript, foldedTranscript.transcribedAtMS, foldedTranscript.transcriptModel, canon.MessageID); err != nil {
				return false, false, err
			}
			updated = true
		}
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return false, updated || foldedLocal, nil
	}

	if existingLocal != nil {
		updated, err := s.upsertDesktopIntoTargetTx(tx, existingLocal, &msg, p.HasSentAt, desktopID, preserveTargetPlusSender, existsTx)
		if err != nil {
			return false, false, err
		}
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return false, updated, nil
	}

	if p.HasSentAt {
		winner, err := findWinningSignalDuplicateQuery(tx, &msg)
		if err != nil {
			return false, false, err
		}
		if winner != nil {
			updated, err := s.mergeDesktopMetadataIntoWinnerTx(tx, winner, &msg, desktopID, existsTx)
			if err != nil {
				return false, false, err
			}
			if err := recordSignalFoldedIDTx(tx, msg.MessageID, winner.MessageID); err != nil {
				return false, false, err
			}
			if err := tx.Commit(); err != nil {
				return false, false, err
			}
			return false, updated, nil
		}
	}

	if err := s.upsertMessageAndIndexTx(tx, &msg); err != nil {
		return false, false, err
	}
	if err := upsertSignalSyncStateTx(tx, &SignalSyncState{
		MessageID:        msg.MessageID,
		SentAtVerified:   p.HasSentAt,
		DesktopMessageID: desktopID,
	}); err != nil {
		return false, false, err
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func (s *Store) upsertDesktopIntoTargetTx(
	tx *sql.Tx,
	target *Message,
	msg *Message,
	hasSentAt bool,
	desktopID string,
	preserveTargetPlusSender bool,
	existsTx func(string) bool,
) (bool, error) {
	msg.MessageID = target.MessageID
	if strings.TrimSpace(target.SourceID) != "" && isCanonicalSignalNumericID(target.MessageID) {
		msg.SourceID = target.SourceID
	}
	if preserveTargetPlusSender && strings.TrimSpace(target.SenderNumber) != "" {
		msg.SenderNumber = target.SenderNumber
	}
	msg.ReplyToID = selectValidReplyToID(msg.ReplyToID, target.ReplyToID, target.MessageID, existsTx)
	msg.MentionsMe = target.MentionsMe || (msg.MentionsMe && !target.Edited)

	if err := s.upsertMessageAndIndexTx(tx, msg); err != nil {
		return false, err
	}

	st, err := getSignalSyncStateTx(tx, target.MessageID)
	if err != nil {
		return false, err
	}
	nextState := cloneSignalSyncState(st, target.MessageID)
	if hasSentAt {
		nextState.SentAtVerified = true
	}
	if desktopID != "" {
		nextState.DesktopMessageID = desktopID
	}
	if err := upsertSignalSyncStateTx(tx, nextState); err != nil {
		return false, err
	}

	after, err := getMessageByIDQuery(tx, target.MessageID)
	if err != nil || after == nil {
		return false, err
	}
	return *after != *target, nil
}

func (s *Store) mergeDesktopMetadataIntoWinnerTx(
	tx *sql.Tx,
	winner *Message,
	msg *Message,
	desktopID string,
	existsTx func(string) bool,
) (bool, error) {
	orig := *winner
	winner.SenderNumber = pickPreferredSignalSender(winner.SenderNumber, msg.SenderNumber)
	if strings.TrimSpace(winner.SenderName) == "" && strings.TrimSpace(msg.SenderName) != "" {
		winner.SenderName = msg.SenderName
	}
	if strings.TrimSpace(winner.MediaID) == "" && strings.TrimSpace(msg.MediaID) != "" {
		winner.MediaID = msg.MediaID
		if strings.TrimSpace(winner.MimeType) == "" {
			winner.MimeType = msg.MimeType
		}
	} else if strings.TrimSpace(winner.MimeType) == "" && strings.TrimSpace(msg.MimeType) != "" {
		winner.MimeType = msg.MimeType
	}
	if strings.TrimSpace(msg.Reactions) != "" {
		winner.Reactions = msg.Reactions
	}
	winner.ReplyToID = selectValidReplyToID(winner.ReplyToID, msg.ReplyToID, winner.MessageID, existsTx)
	if msg.MentionsMe && !winner.Edited {
		winner.MentionsMe = true
	}

	st, err := getSignalSyncStateTx(tx, winner.MessageID)
	if err != nil {
		return false, err
	}
	nextState := cloneSignalSyncState(st, winner.MessageID)
	nextState.SentAtVerified = true
	if desktopID != "" && strings.TrimSpace(nextState.DesktopMessageID) == "" {
		nextState.DesktopMessageID = desktopID
	}
	if err := upsertSignalSyncStateTx(tx, nextState); err != nil {
		return false, err
	}

	if *winner == orig {
		return false, nil
	}
	if err := s.persistMergedSignalWinnerTx(tx, winner, orig); err != nil {
		return false, err
	}
	return true, nil
}
