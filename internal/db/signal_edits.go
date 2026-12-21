package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

// A Signal edit names the message it changes by a time: when the message was
// sent or, for a message that was edited before, when its last edit was made.
// So each Signal message keeps the times of its edits in signal_edit_times,
// latest first, with a comma before and after each one.

const signalMessagesEditedAtQuery = `
	SELECT ` + messageColumns + `
	FROM messages
	WHERE conversation_id = ? AND signal_edit_times != '' AND instr(signal_edit_times, ?) > 0
	ORDER BY message_id ASC`

// ErrSignalOutgoingReceivedConflict reports that an outgoing Signal message
// targeted a local row that was concurrently reclassified as received-only.
var ErrSignalOutgoingReceivedConflict = errors.New("signal outgoing destination occupied by received-only row")

// ErrSignalOutgoingOwnerConflict reports that an outgoing Signal message
// targeted a row concurrently claimed by another conversation or account.
var ErrSignalOutgoingOwnerConflict = errors.New("signal outgoing destination occupied by incompatible conversation or sender")

// ErrSignalIncomingAuthorConflict reports that an incoming Signal message
// targeted a phone-keyed slot concurrently claimed by another proven author ACI.
var ErrSignalIncomingAuthorConflict = errors.New("signal incoming destination occupied by another author ACI")

// IsSignalDesktopEdited reports whether messageID carries Signal Desktop edit
// provenance in signal_desktop_edited.
func (s *Store) IsSignalDesktopEdited(messageID string) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM signal_desktop_edited WHERE message_id = ?)`, messageID).Scan(&exists)
	return exists, err
}

// SignalMessagesEditedAt returns the messages in a conversation that have a
// live edit made at exactly timeMS (signal_edit_times).
func (s *Store) SignalMessagesEditedAt(conversationID string, timeMS int64) ([]*Message, error) {
	rows, err := s.db.Query(signalMessagesEditedAtQuery, conversationID, formatSignalEditTimes([]int64{timeMS}))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// SignalMessagesDesktopEditedAt returns the Signal messages in conversationID
// whose Desktop-only edit timestamp (in signal_desktop_edited or preserved
// historical signal_desktop_edit_history) equals timeMS.
func (s *Store) SignalMessagesDesktopEditedAt(conversationID string, timeMS int64) ([]*Message, error) {
	if timeMS <= 0 || strings.TrimSpace(conversationID) == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT `+prefixedMessageColumns("m")+`
		FROM (
			SELECT message_id FROM signal_desktop_edited WHERE edit_ts = ?
			UNION
			SELECT message_id FROM signal_desktop_edit_history WHERE edit_ts = ?
		) AS e
		CROSS JOIN messages AS m
			ON m.message_id = e.message_id
		WHERE +m.conversation_id = ?
			AND m.source_platform = 'signal'
			AND trim(m.source_id) NOT LIKE 'received:%'
			AND m.message_id NOT LIKE 'signal:missing-edit:%'
		ORDER BY m.message_id ASC`,
		timeMS, timeMS, conversationID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// SignalQuotedMessageID returns the ID of the stored message that a reply
// quotes, or "" if it isn't stored. Signal names that message by its author and
// the time it was sent or last edited. ids are the IDs it can have if it was
// sent at timeMS, and authors are the author's number and account ID. If mine,
// the author is this account, whose sends can be stored without a sender.
func (s *Store) SignalQuotedMessageID(conversationID string, ids, authors []string, mine bool, timeMS int64) (string, error) {
	return s.SignalQuotedMessageIDWithExplicitACI(conversationID, ids, authors, "", mine, timeMS)
}

// SignalQuotedMessageIDWithExplicitACI behaves like SignalQuotedMessageID while
// keeping explicitACI separate from fallback phone aliases: candidates with
// contradictory durable signal_message_author_acis are rejected before phone
// matching, and all eligible authoritative IDs are collected before deciding
// uniqueness.
func (s *Store) SignalQuotedMessageIDWithExplicitACI(conversationID string, ids, authors []string, explicitACI string, mine bool, timeMS int64) (string, error) {
	normExplicitACI := strings.ToLower(strings.TrimSpace(explicitACI))
	if strings.HasPrefix(normExplicitACI, "+") {
		normExplicitACI = ""
	}
	contradictsExplicitACI := func(m *Message) (bool, error) {
		if normExplicitACI == "" || m == nil || m.IsFromMe {
			return false, nil
		}
		storedACI, aErr := s.SignalMessageAuthorACI(m.MessageID)
		if aErr != nil {
			return false, aErr
		}
		if storedACI != "" && !strings.EqualFold(storedACI, normExplicitACI) {
			return true, nil
		}
		return false, nil
	}
	numericConflict := false
	if mine && timeMS > 0 {
		if numRow, err := s.GetMessageByID("signal:" + strconv.FormatInt(timeMS, 10)); err == nil && numRow != nil {
			if numRow.ConversationID != conversationID {
				numericConflict = true
			} else if numSender := strings.TrimSpace(numRow.SenderNumber); numSender != "" &&
				!slices.ContainsFunc(authors, func(author string) bool { return strings.EqualFold(author, numSender) }) {
				numericConflict = true
			}
		}
	}
	signalMessageCompositeOwnershipForAuthors := func(m *Message) (isComposite bool, verified bool) {
		if m == nil || m.SourcePlatform != "signal" {
			return false, false
		}
		raw, ok := strings.CutPrefix(strings.TrimSpace(m.MessageID), "signal:")
		if !ok {
			return false, false
		}
		before, suffix, hasSep := strings.Cut(raw, ":")
		if !hasSep || before == "" || suffix == "" || !v2keys.IsSignalIncomingSourceID(suffix) {
			return false, false
		}
		fbTS, parseErr := strconv.ParseInt(before, 10, 64)
		if parseErr != nil || fbTS <= 0 || strconv.FormatInt(fbTS, 10) != before {
			return false, false
		}
		if !m.IsFromMe {
			return true, false
		}
		for _, author := range authors {
			if author = strings.TrimSpace(author); author != "" &&
				v2keys.SignalCompositeHashMatchesSeed(conversationID, author, fbTS, suffix) {
				return true, true
			}
		}
		return true, false
	}
	quoted := func(m *Message) bool {
		if m == nil || m.ConversationID != conversationID {
			return false
		}
		// A Signal Desktop row with no sent timestamp keeps the hash of its
		// received time, marked with "received:" in SourceID. Signal quotes
		// name a message by its sent or edit time, never its received time.
		if strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
			return false
		}
		sender := strings.TrimSpace(m.SenderNumber)
		if sender == "" {
			if isComposite, verified := signalMessageCompositeOwnershipForAuthors(m); isComposite {
				return mine && m.IsFromMe && verified
			}
			if numericConflict {
				return false
			}
			return mine && m.IsFromMe
		}
		return slices.ContainsFunc(authors, func(author string) bool { return strings.EqualFold(author, sender) })
	}
	directMatches := make(map[string]struct{})
	seenID := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seenID[id] {
			continue
		}
		seenID[id] = true
		m, err := s.GetMessageByID(id)
		if err != nil {
			return "", err
		}
		if !quoted(m) {
			continue
		}
		contradicts, cErr := contradictsExplicitACI(m)
		if cErr != nil {
			return "", cErr
		}
		if contradicts {
			continue
		}
		directMatches[m.MessageID] = struct{}{}
	}
	// Union eligible direct matches with durable signal_message_author_acis
	// provenance before deciding uniqueness so a single reconstructible direct
	// match never hides a second proven message at the same (conv, ACI, ts).
	if timeMS > 0 {
		seenACI := map[string]bool{}
		aciCandidates := authors
		if normExplicitACI != "" {
			aciCandidates = []string{normExplicitACI}
		}
		for _, author := range aciCandidates {
			normACI := strings.ToLower(strings.TrimSpace(author))
			if normACI == "" || strings.HasPrefix(normACI, "+") || seenACI[normACI] {
				continue
			}
			seenACI[normACI] = true
			byACI, byAmbig, aciErr := s.findSignalMessageByAuthorACIStatus(conversationID, normACI, timeMS)
			if aciErr != nil {
				return "", aciErr
			}
			if byAmbig {
				return "", nil
			}
			if byACI != nil {
				directMatches[byACI.MessageID] = struct{}{}
			}
		}
	}
	if len(directMatches) > 1 {
		return "", nil
	}
	if len(directMatches) == 1 {
		for id := range directMatches {
			return id, nil
		}
	}
	// Fallback for surviving pre-v0.2.9 body-hashed Signal rows: check unique
	// eligible exact-send candidates at (conversation, timestamp_ms) BEFORE
	// edit-time candidates so a legacy survivor sent at timeMS is never
	// shadowed by another message edited at timeMS.
	if timeMS > 0 {
		rows, err := s.db.Query(`
			SELECT `+messageColumns+`
			FROM messages
			WHERE `+signalDuplicateEligible+`
				AND conversation_id = ? AND timestamp_ms = ?
			ORDER BY message_id ASC`,
			conversationID, timeMS,
		)
		if err != nil {
			return "", err
		}
		candidates, scanErr := scanMessages(rows)
		rows.Close()
		if scanErr != nil {
			return "", scanErr
		}
		var legacyMatch string
		legacyAmbiguous := false
		for _, m := range candidates {
			if !quoted(m) {
				continue
			}
			contradicts, cErr := contradictsExplicitACI(m)
			if cErr != nil {
				return "", cErr
			}
			if contradicts {
				continue
			}
			raw, ok := strings.CutPrefix(strings.TrimSpace(m.MessageID), "signal:")
			if !ok || len(raw) != 40 || strings.Contains(raw, ":") {
				continue
			}
			isLowerHex := true
			hasHexLetter := false
			for i := 0; i < len(raw); i++ {
				c := raw[i]
				if c >= '0' && c <= '9' {
					continue
				}
				if c >= 'a' && c <= 'f' {
					hasHexLetter = true
					continue
				}
				isLowerHex = false
				break
			}
			if !isLowerHex || !hasHexLetter {
				continue
			}
			if legacyMatch != "" {
				legacyMatch = ""
				legacyAmbiguous = true
				break
			}
			legacyMatch = m.MessageID
		}
		if legacyAmbiguous {
			return "", nil
		}
		if legacyMatch != "" {
			return legacyMatch, nil
		}
	}
	// Collect all matching edited parents across BOTH live signal_edit_times
	// and Desktop signal_desktop_edited (and across both direct author matches
	// and durable signal_message_author_acis provenance), failing closed when
	// more than one distinct message matches.
	editMatches := make(map[string]struct{})
	checkEditedCandidate := func(m *Message) error {
		if m == nil || strings.HasPrefix(m.MessageID, "signal:missing-edit:") {
			return nil
		}
		if _, already := editMatches[m.MessageID]; already {
			return nil
		}
		contradicts, cErr := contradictsExplicitACI(m)
		if cErr != nil {
			return cErr
		}
		if contradicts {
			return nil
		}
		ok := quoted(m)
		if !ok {
			var aciErr error
			aciList := authors
			if normExplicitACI != "" {
				aciList = []string{normExplicitACI}
			}
			ok, aciErr = s.messageMatchesAuthorACI(s.db, m.MessageID, aciList)
			if aciErr != nil {
				return aciErr
			}
		}
		if ok {
			editMatches[m.MessageID] = struct{}{}
		}
		return nil
	}
	edited, err := s.SignalMessagesEditedAt(conversationID, timeMS)
	if err != nil {
		return "", err
	}
	for _, m := range edited {
		if err := checkEditedCandidate(m); err != nil {
			return "", err
		}
		if len(editMatches) > 1 {
			return "", nil
		}
	}
	// Quotes naming a Desktop-only edit timestamp (persisted in
	// signal_desktop_edited or preserved signal_desktop_edit_history) still
	// resolve through the same eligibility (including validated composite
	// outgoing fallbacks) and author checks.
	if timeMS > 0 {
		foundMsgs, dErr := s.SignalMessagesDesktopEditedAt(conversationID, timeMS)
		if dErr != nil {
			return "", dErr
		}
		for _, m := range foundMsgs {
			if err := checkEditedCandidate(m); err != nil {
				return "", err
			}
			if len(editMatches) > 1 {
				return "", nil
			}
		}
	}
	if len(editMatches) == 1 {
		for id := range editMatches {
			return id, nil
		}
	}
	return "", nil
}

// SetSignalReplyToIfUnresolved atomically sets reply_to_id on messageID when
// its current reply_to_id is empty or does not point to an eligible stored
// Signal message in the same conversation, and replyToID itself points to an
// eligible stored Signal message in that conversation. It modifies only
// reply_to_id so concurrent updates to other columns (such as reactions) are
// preserved.
func (s *Store) SetSignalReplyToIfUnresolved(messageID, replyToID string) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	replyToID = strings.TrimSpace(replyToID)
	if messageID == "" || replyToID == "" || messageID == replyToID {
		return false, nil
	}
	res, err := s.db.Exec(`
		UPDATE messages
		SET reply_to_id = ?
		WHERE message_id = ?
			AND source_platform = 'signal'
			AND reply_to_id != ?
			AND (
				reply_to_id = ''
				OR NOT EXISTS (
					SELECT 1 FROM messages AS cur
					WHERE cur.message_id = messages.reply_to_id
						AND cur.message_id != messages.message_id
						AND cur.source_platform = 'signal'
						AND cur.conversation_id = messages.conversation_id
						AND trim(cur.source_id) NOT LIKE 'received:%'
						AND cur.message_id NOT LIKE 'signal:missing-edit:%'
				)
			)
			AND EXISTS (
				SELECT 1 FROM messages AS target
				WHERE target.message_id = ?
					AND target.source_platform = 'signal'
					AND target.conversation_id = messages.conversation_id
					AND trim(target.source_id) NOT LIKE 'received:%'
					AND target.message_id NOT LIKE 'signal:missing-edit:%'
			)`,
		replyToID, messageID, replyToID, replyToID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SignalReplyTargetAuth carries the expected author ownership of a resolved
// Signal reply target so write transactions can fail closed if the target ID
// (e.g. a reused numeric timestamp) was concurrently deleted and claimed by
// another account before commit.
type SignalReplyTargetAuth struct {
	Authors             []string
	ExplicitAuthorACI   string
	AllowSenderlessSelf bool
}

// SetSignalReplyToIfUnresolvedForSource atomically sets reply_to_id on
// messageID (or on its relocated "signal:<expectedSourceID>" row if a
// concurrent live arrival relocated a received-only incoming row) while
// verifying that the target row still carries expectedSourceID.
func (s *Store) SetSignalReplyToIfUnresolvedForSource(messageID, expectedSourceID, replyToID string) (bool, error) {
	return s.setSignalReplyToIfUnresolvedChecked(messageID, expectedSourceID, false, false, nil, replyToID, nil, false, false)
}

// SetSignalReplyToIfUnresolvedForSourceAndAuthor behaves like
// SetSignalReplyToIfUnresolvedForSource while also verifying inside the
// transaction that replyToID still belongs to one of expectedAuthors (or is a
// senderless outgoing self row when allowSenderlessSelf is true), preventing a
// deleted-and-reassigned numeric ID from silently hijacking the reply link.
func (s *Store) SetSignalReplyToIfUnresolvedForSourceAndAuthor(
	messageID, expectedSourceID, replyToID string,
	expectedAuthors []string,
	allowSenderlessSelf bool,
) (bool, error) {
	return s.setSignalReplyToIfUnresolvedChecked(messageID, expectedSourceID, false, false, nil, replyToID, expectedAuthors, allowSenderlessSelf, true)
}

// SetSignalReplyToIfUnresolvedChecked verifies BOTH the replying row's
// direction/sender ownership AND the quoted target row's author ownership
// inside the SQLite transaction before writing reply_to_id.
func (s *Store) SetSignalReplyToIfUnresolvedChecked(
	messageID, expectedSourceID string,
	expectedReplyIsFromMe bool,
	expectedReplySenders []string,
	replyToID string,
	expectedTargetAuthors []string,
	allowTargetSenderlessSelf bool,
) (bool, error) {
	return s.setSignalReplyToIfUnresolvedChecked(
		messageID, expectedSourceID, true, expectedReplyIsFromMe, expectedReplySenders,
		replyToID, expectedTargetAuthors, allowTargetSenderlessSelf, true,
	)
}

func (s *Store) setSignalReplyToIfUnresolvedChecked(
	messageID, expectedSourceID string,
	checkReplyOwner bool,
	expectedReplyIsFromMe bool,
	expectedReplySenders []string,
	replyToID string,
	expectedAuthors []string,
	allowSenderlessSelf bool,
	checkAuthor bool,
) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	expectedSourceID = strings.TrimSpace(expectedSourceID)
	replyToID = strings.TrimSpace(replyToID)
	if messageID == "" || replyToID == "" {
		return false, nil
	}
	if expectedSourceID == "" && !checkAuthor && !checkReplyOwner {
		return s.SetSignalReplyToIfUnresolved(messageID, replyToID)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	targetMsgID := messageID
	var curSourceID, msgConv, msgSender string
	var msgIsFromMe bool
	err = tx.QueryRow(`SELECT source_id, conversation_id, sender_number, is_from_me FROM messages WHERE message_id = ?`, messageID).Scan(&curSourceID, &msgConv, &msgSender, &msgIsFromMe)
	if errors.Is(err, sql.ErrNoRows) {
		if strings.HasPrefix(expectedSourceID, "received:") {
			targetMsgID = "signal:" + expectedSourceID
			if err := tx.QueryRow(`SELECT source_id, conversation_id, sender_number, is_from_me FROM messages WHERE message_id = ?`, targetMsgID).Scan(&curSourceID, &msgConv, &msgSender, &msgIsFromMe); errors.Is(err, sql.ErrNoRows) {
				return false, nil
			} else if err != nil {
				return false, err
			}
		} else {
			return false, nil
		}
	} else if err != nil {
		return false, err
	} else if expectedSourceID != "" && strings.TrimSpace(curSourceID) != expectedSourceID {
		if strings.HasPrefix(expectedSourceID, "received:") {
			targetMsgID = "signal:" + expectedSourceID
			if err := tx.QueryRow(`SELECT source_id, conversation_id, sender_number, is_from_me FROM messages WHERE message_id = ?`, targetMsgID).Scan(&curSourceID, &msgConv, &msgSender, &msgIsFromMe); errors.Is(err, sql.ErrNoRows) {
				return false, nil
			} else if err != nil {
				return false, err
			}
		} else {
			return false, nil
		}
	}
	if targetMsgID == replyToID {
		return false, nil
	}
	if checkReplyOwner {
		if msgIsFromMe != expectedReplyIsFromMe {
			return false, nil
		}
		trimmedReplySender := strings.TrimSpace(msgSender)
		hasExpectedSender := false
		for _, cand := range expectedReplySenders {
			if strings.TrimSpace(cand) != "" {
				hasExpectedSender = true
				break
			}
		}
		if trimmedReplySender == "" {
			if hasExpectedSender {
				// Original replying row had an explicit sender; reject if
				// concurrently replaced by a senderless outgoing row.
				return false, nil
			}
		} else if !hasExpectedSender {
			// Original replying row was senderless; reject if concurrently
			// replaced by an explicitly identified message from another account.
			return false, nil
		} else {
			matched := false
			for _, cand := range expectedReplySenders {
				if trimmed := strings.TrimSpace(cand); trimmed != "" && strings.EqualFold(trimmed, trimmedReplySender) {
					matched = true
					break
				}
			}
			if !matched {
				return false, nil
			}
		}
	}
	if checkAuthor {
		var tgtConv, tgtPlatform, tgtSourceID, tgtSender string
		var tgtIsFromMe bool
		if qErr := tx.QueryRow(
			`SELECT conversation_id, source_platform, source_id, sender_number, is_from_me FROM messages WHERE message_id = ?`,
			replyToID,
		).Scan(&tgtConv, &tgtPlatform, &tgtSourceID, &tgtSender, &tgtIsFromMe); errors.Is(qErr, sql.ErrNoRows) {
			return false, nil
		} else if qErr != nil {
			return false, qErr
		}
		if tgtPlatform != "signal" || tgtConv != msgConv || strings.HasPrefix(strings.TrimSpace(tgtSourceID), "received:") || strings.HasPrefix(replyToID, "signal:missing-edit:") {
			return false, nil
		}
		tgtSender = strings.TrimSpace(tgtSender)
		if !tgtIsFromMe {
			var storedACI string
			if aciErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, replyToID).Scan(&storedACI); aciErr == nil {
				storedACI = strings.ToLower(strings.TrimSpace(storedACI))
				if storedACI != "" {
					hasExplicitACI := false
					aciMatch := false
					for _, cand := range expectedAuthors {
						if trimmed := strings.TrimSpace(cand); trimmed != "" && !strings.HasPrefix(trimmed, "+") {
							hasExplicitACI = true
							if strings.EqualFold(trimmed, storedACI) {
								aciMatch = true
								break
							}
						}
					}
					if hasExplicitACI && !aciMatch {
						return false, nil
					}
				}
			} else if !errors.Is(aciErr, sql.ErrNoRows) {
				return false, aciErr
			}
		}
		if tgtSender == "" {
			if tgtIsFromMe {
				if !allowSenderlessSelf {
					return false, nil
				}
			} else {
				var aciMatched bool
				aciMatched, err = messageMatchesAuthorACIQueryer(tx, replyToID, expectedAuthors)
				if err != nil {
					return false, err
				}
				if !aciMatched {
					return false, nil
				}
			}
		} else {
			matched := false
			for _, cand := range expectedAuthors {
				if trimmed := strings.TrimSpace(cand); trimmed != "" && strings.EqualFold(trimmed, tgtSender) {
					matched = true
					break
				}
			}
			if !matched {
				var aciMatched bool
				aciMatched, err = messageMatchesAuthorACIQueryer(tx, replyToID, expectedAuthors)
				if err != nil {
					return false, err
				}
				if !aciMatched {
					return false, nil
				}
			}
		}
	}
	var res sql.Result
	if expectedSourceID != "" {
		res, err = tx.Exec(`
		UPDATE messages
		SET reply_to_id = ?
		WHERE message_id = ?
			AND source_platform = 'signal'
			AND trim(source_id) = ?
			AND reply_to_id != ?
			AND (
				reply_to_id = ''
				OR NOT EXISTS (
					SELECT 1 FROM messages AS cur
					WHERE cur.message_id = messages.reply_to_id
						AND cur.message_id != messages.message_id
						AND cur.source_platform = 'signal'
						AND cur.conversation_id = messages.conversation_id
						AND trim(cur.source_id) NOT LIKE 'received:%'
						AND cur.message_id NOT LIKE 'signal:missing-edit:%'
				)
			)
			AND EXISTS (
				SELECT 1 FROM messages AS target
				WHERE target.message_id = ?
					AND target.source_platform = 'signal'
					AND target.conversation_id = messages.conversation_id
					AND trim(target.source_id) NOT LIKE 'received:%'
					AND target.message_id NOT LIKE 'signal:missing-edit:%'
			)`,
			replyToID, targetMsgID, expectedSourceID, replyToID, replyToID,
		)
	} else {
		res, err = tx.Exec(`
		UPDATE messages
		SET reply_to_id = ?
		WHERE message_id = ?
			AND source_platform = 'signal'
			AND reply_to_id != ?
			AND (
				reply_to_id = ''
				OR NOT EXISTS (
					SELECT 1 FROM messages AS cur
					WHERE cur.message_id = messages.reply_to_id
						AND cur.message_id != messages.message_id
						AND cur.source_platform = 'signal'
						AND cur.conversation_id = messages.conversation_id
						AND trim(cur.source_id) NOT LIKE 'received:%'
						AND cur.message_id NOT LIKE 'signal:missing-edit:%'
				)
			)
			AND EXISTS (
				SELECT 1 FROM messages AS target
				WHERE target.message_id = ?
					AND target.source_platform = 'signal'
					AND target.conversation_id = messages.conversation_id
					AND trim(target.source_id) NOT LIKE 'received:%'
					AND target.message_id NOT LIKE 'signal:missing-edit:%'
			)`,
			replyToID, targetMsgID, replyToID, replyToID,
		)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ClearSignalRepliesTo clears reply_to_id on Signal messages that point to
// messageID (e.g. when a previously unmarked row is reclassified as received:)
// and returns the IDs of messages whose reply link was cleared.
func (s *Store) ClearSignalRepliesTo(messageID string) ([]string, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return nil, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(
		`SELECT message_id FROM messages WHERE source_platform = 'signal' AND reply_to_id = ?`,
		messageID,
	)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(
		`UPDATE messages SET reply_to_id = '' WHERE source_platform = 'signal' AND reply_to_id = ?`,
		messageID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

type signalReplyTargetQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// validateSignalReplyTarget returns replyToID only if it currently points to
// an existing, eligible Signal message in conversationID (not self, not
// received:-only, not a missing-edit placeholder), or "" otherwise.
func validateSignalReplyTarget(q signalReplyTargetQuerier, conversationID, messageID, replyToID string) (string, error) {
	replyToID = strings.TrimSpace(replyToID)
	if replyToID == "" || replyToID == strings.TrimSpace(messageID) || strings.HasPrefix(replyToID, "signal:missing-edit:") {
		return "", nil
	}
	var targetSourceID, targetConvoID, targetPlatform string
	err := q.QueryRow(
		`SELECT source_id, conversation_id, source_platform FROM messages WHERE message_id = ?`,
		replyToID,
	).Scan(&targetSourceID, &targetConvoID, &targetPlatform)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if targetPlatform != "signal" || targetConvoID != conversationID || strings.HasPrefix(strings.TrimSpace(targetSourceID), "received:") {
		return "", nil
	}
	return replyToID, nil
}

func validateSignalReplyTargetTx(tx *sql.Tx, conversationID, messageID, replyToID string) (string, error) {
	return validateSignalReplyTargetForAuthorTx(tx, conversationID, messageID, replyToID, nil)
}

func validateSignalReplyTargetForAuthorTx(tx *sql.Tx, conversationID, messageID, replyToID string, auth *SignalReplyTargetAuth) (string, error) {
	replyToID = strings.TrimSpace(replyToID)
	if replyToID == "" || replyToID == strings.TrimSpace(messageID) || strings.HasPrefix(replyToID, "signal:missing-edit:") {
		return "", nil
	}
	if auth == nil {
		return validateSignalReplyTarget(tx, conversationID, messageID, replyToID)
	}
	var targetSourceID, targetConvoID, targetPlatform, targetSender string
	var targetIsFromMe bool
	err := tx.QueryRow(
		`SELECT source_id, conversation_id, source_platform, sender_number, is_from_me FROM messages WHERE message_id = ?`,
		replyToID,
	).Scan(&targetSourceID, &targetConvoID, &targetPlatform, &targetSender, &targetIsFromMe)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if targetPlatform != "signal" || targetConvoID != conversationID || strings.HasPrefix(strings.TrimSpace(targetSourceID), "received:") {
		return "", nil
	}
	targetSender = strings.TrimSpace(targetSender)
	normExplicitACI := strings.ToLower(strings.TrimSpace(auth.ExplicitAuthorACI))
	if strings.HasPrefix(normExplicitACI, "+") {
		normExplicitACI = ""
	}
	if !targetIsFromMe && normExplicitACI != "" {
		var storedACI string
		if aciErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, replyToID).Scan(&storedACI); aciErr == nil {
			if storedACI = strings.ToLower(strings.TrimSpace(storedACI)); storedACI != "" && !strings.EqualFold(storedACI, normExplicitACI) {
				return "", nil
			}
		} else if !errors.Is(aciErr, sql.ErrNoRows) {
			return "", aciErr
		}
	}
	if targetSender == "" {
		if targetIsFromMe {
			if !auth.AllowSenderlessSelf {
				return "", nil
			}
			return replyToID, nil
		}
		if matched, aciErr := messageMatchesAuthorACIQueryer(tx, replyToID, auth.Authors); aciErr != nil {
			return "", aciErr
		} else if matched {
			return replyToID, nil
		}
		return "", nil
	}
	for _, cand := range auth.Authors {
		if trimmed := strings.TrimSpace(cand); trimmed != "" && strings.EqualFold(trimmed, targetSender) {
			return replyToID, nil
		}
	}
	if matched, aciErr := messageMatchesAuthorACIQueryer(tx, replyToID, auth.Authors); aciErr != nil {
		return "", aciErr
	} else if matched {
		return replyToID, nil
	}
	return "", nil
}

// HasValidSignalReplyTarget reports whether replyToID currently points to an
// existing, eligible Signal message in conversationID.
func (s *Store) HasValidSignalReplyTarget(conversationID, messageID, replyToID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, nil
	}
	valid, err := validateSignalReplyTarget(s.db, conversationID, messageID, replyToID)
	if err != nil {
		return false, err
	}
	return valid != "", nil
}

// pruneInvalidSignalReplyTx clears any stored reply_to_id on messageID that no
// longer points to an existing, eligible Signal target in conversationID. This
// prevents a pre-existing dangling or received:-only reply link from surviving
// a conflict upsert when the incoming message carried no quote or an invalid one.
func pruneInvalidSignalReplyTx(tx *sql.Tx, conversationID, messageID string) error {
	var storedReply string
	err := tx.QueryRow(`SELECT reply_to_id FROM messages WHERE message_id = ?`, messageID).Scan(&storedReply)
	if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(storedReply) == "" {
		return nil
	}
	if err != nil {
		return err
	}
	valid, err := validateSignalReplyTargetTx(tx, conversationID, messageID, storedReply)
	if err != nil {
		return err
	}
	if valid == "" {
		_, err = tx.Exec(`UPDATE messages SET reply_to_id = '' WHERE message_id = ?`, messageID)
		return err
	}
	return nil
}

func markSignalGenuineSendTx(tx *sql.Tx, m *Message) error {
	if m == nil || m.SourcePlatform != "signal" {
		return nil
	}
	id := strings.TrimSpace(m.MessageID)
	if id == "" || strings.HasPrefix(id, "signal:missing-edit:") || strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
		return nil
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO signal_genuine_sends (message_id) VALUES (?)`, id)
	return err
}

// relocateReceivedIncomingTx atomically moves a colliding received-only
// incoming row occupying replacement.MessageID to "signal:<source_id>" using
// the live row read inside tx (preserving concurrent reactions, reaction server
// timestamps, and edit times), then deletes replacement.MessageID so the
// replacement inserts cleanly with zero contamination.
func (s *Store) relocateReceivedIncomingTx(tx *sql.Tx, replacement *Message) (string, error) {
	if replacement == nil || replacement.SourcePlatform != "signal" || replacement.IsFromMe ||
		strings.HasPrefix(strings.TrimSpace(replacement.SourceID), "received:") {
		return "", nil
	}
	oldID := strings.TrimSpace(replacement.MessageID)
	if oldID == "" {
		return "", nil
	}
	var cur Message
	var editTimes string
	var reactionServerTS, desktopReactionServerTS int64
	err := tx.QueryRow(
		`SELECT `+messageColumns+`, signal_edit_times, signal_reaction_server_ts, signal_desktop_reaction_server_ts FROM messages WHERE message_id = ?`,
		oldID,
	).Scan(
		&cur.MessageID, &cur.ConversationID, &cur.SenderName, &cur.SenderNumber,
		&cur.Body, &cur.TimestampMS, &cur.Status, &cur.IsFromMe, &cur.MentionsMe,
		&cur.MediaID, &cur.MimeType, &cur.DecryptionKey, &cur.Reactions, &cur.ReplyToID,
		&cur.SourcePlatform, &cur.SourceID, &cur.Transcript, &cur.TranscribedAtMS,
		&cur.TranscriptModel, &cur.Edited, &cur.ReplacedBy,
		&editTimes, &reactionServerTS, &desktopReactionServerTS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if cur.SourcePlatform != "signal" || cur.IsFromMe || !strings.HasPrefix(strings.TrimSpace(cur.SourceID), "received:") {
		return "", nil
	}
	newID := "signal:" + strings.TrimSpace(cur.SourceID)
	if newID == oldID {
		return "", nil
	}
	var destSourceID string
	destErr := tx.QueryRow(`SELECT source_id FROM messages WHERE message_id = ?`, newID).Scan(&destSourceID)
	if destErr != nil && !errors.Is(destErr, sql.ErrNoRows) {
		return "", destErr
	}
	if destErr == nil && strings.TrimSpace(destSourceID) != strings.TrimSpace(cur.SourceID) {
		return "", fmt.Errorf("cannot relocate received incoming message %s to %s: destination occupied by source %q", oldID, newID, destSourceID)
	}
	var thumbID string
	if err := tx.QueryRow(`SELECT thumbnail_media_id FROM messages WHERE message_id = ?`, oldID).Scan(&thumbID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// Delete oldID first to release UNIQUE (source_platform, source_id) before
	// inserting the relocated copy at newID.
	if _, err := s.deleteMessages(tx, `message_id = ?`, oldID); err != nil {
		return "", err
	}
	if destErr == nil {
		if _, err := s.deleteMessages(tx, `message_id = ?`, newID); err != nil {
			return "", err
		}
	}
	cur.MessageID = newID
	cur.ThumbnailMediaID = thumbID
	if err := s.upsertMessageAndIndexTx(tx, &cur); err != nil {
		return "", err
	}
	if editTimes != "" || reactionServerTS != 0 || desktopReactionServerTS != 0 || cur.ReplacedBy != "" || cur.Transcript != "" || cur.TranscribedAtMS != 0 || cur.TranscriptModel != "" {
		if _, err := tx.Exec(
			`UPDATE messages SET signal_edit_times = ?, signal_reaction_server_ts = ?, signal_desktop_reaction_server_ts = ?, replaced_by = ?, transcript = ?, transcribed_at = ?, transcript_model = ? WHERE message_id = ?`,
			editTimes, reactionServerTS, desktopReactionServerTS, cur.ReplacedBy, cur.Transcript, cur.TranscribedAtMS, cur.TranscriptModel, newID,
		); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(`UPDATE signal_nearby_reaction_targets SET message_id = ? WHERE message_id = ?`, newID, oldID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE OR IGNORE signal_desktop_edited SET message_id = ? WHERE message_id = ?`, newID, oldID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`DELETE FROM signal_desktop_edited WHERE message_id = ?`, oldID); err != nil {
		return "", err
	}
	return newID, nil
}

// SignalDesktopUpsertResult reports the final identity and side effects of an
// atomic UpsertSignalDesktopMessage transaction.
type SignalDesktopUpsertResult struct {
	FinalMessageID string
	FinalSourceID  string
	RelocatedTo    string
	ClearedReplies []string
	Skipped        bool
}

func placeholderAuthorACICompatibleTx(tx *sql.Tx, placeholderID string, target *Message, targetAuthorACI string) (compatible bool, aciMatched bool, err error) {
	if tx == nil || strings.TrimSpace(placeholderID) == "" || target == nil {
		return true, false, nil
	}
	var phACI string
	err = tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, placeholderID).Scan(&phACI)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	phACI = strings.ToLower(strings.TrimSpace(phACI))
	if phACI == "" {
		return true, false, nil
	}
	if target.IsFromMe {
		return false, false, nil
	}
	normSuppliedACI := strings.ToLower(strings.TrimSpace(targetAuthorACI))
	if strings.HasPrefix(normSuppliedACI, "+") {
		normSuppliedACI = ""
	}
	var existingTargetACI string
	if eErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, target.MessageID).Scan(&existingTargetACI); eErr == nil {
		existingTargetACI = strings.ToLower(strings.TrimSpace(existingTargetACI))
	} else if !errors.Is(eErr, sql.ErrNoRows) {
		return false, false, eErr
	}
	if existingTargetACI != "" && normSuppliedACI != "" && !strings.EqualFold(existingTargetACI, normSuppliedACI) {
		return false, false, nil
	}
	effectiveTargetACI := existingTargetACI
	if effectiveTargetACI == "" {
		effectiveTargetACI = normSuppliedACI
	}
	if effectiveTargetACI == "" {
		if sender := strings.ToLower(strings.TrimSpace(target.SenderNumber)); sender != "" && !strings.HasPrefix(sender, "+") {
			effectiveTargetACI = sender
		}
	}
	if effectiveTargetACI == "" || strings.HasPrefix(effectiveTargetACI, "+") {
		return false, false, nil
	}
	if strings.EqualFold(phACI, effectiveTargetACI) {
		return true, true, nil
	}
	return false, false, nil
}

func loadAndMergePlaceholderTx(tx *sql.Tx, target *Message, placeholderID string, copyReplyTo bool, existingEditTimes string, incomingEditTS int64, targetAuthorACI string) (merged bool, applied bool, phEditTimes string, phReactionServerTS int64, phReactions string, err error) {
	placeholderID = strings.TrimSpace(placeholderID)
	if target == nil || placeholderID == "" || placeholderID == strings.TrimSpace(target.MessageID) {
		return false, false, "", 0, "", nil
	}
	var ph Message
	err = tx.QueryRow(
		`SELECT `+messageColumns+`, signal_edit_times, signal_reaction_server_ts FROM messages WHERE message_id = ?`,
		placeholderID,
	).Scan(
		&ph.MessageID, &ph.ConversationID, &ph.SenderName, &ph.SenderNumber,
		&ph.Body, &ph.TimestampMS, &ph.Status, &ph.IsFromMe, &ph.MentionsMe,
		&ph.MediaID, &ph.MimeType, &ph.DecryptionKey, &ph.Reactions, &ph.ReplyToID,
		&ph.SourcePlatform, &ph.SourceID, &ph.Transcript, &ph.TranscribedAtMS,
		&ph.TranscriptModel, &ph.Edited, &ph.ReplacedBy,
		&phEditTimes, &phReactionServerTS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, "", 0, "", nil
	}
	if err != nil {
		return false, false, "", 0, "", err
	}
	if ph.SourcePlatform != "signal" || !strings.HasPrefix(ph.MessageID, "signal:missing-edit:") || ph.ConversationID != target.ConversationID {
		return false, false, "", 0, "", nil
	}
	aciOK, _, aciErr := placeholderAuthorACICompatibleTx(tx, placeholderID, target, targetAuthorACI)
	if aciErr != nil {
		return false, false, "", 0, "", aciErr
	}
	if !aciOK {
		return false, false, "", 0, "", nil
	}
	targetTS := target.TimestampMS
	if authTS, ok := signalAuthoritativeSendTSFromID(target.MessageID); ok && authTS > 0 {
		targetTS = authTS
	}
	if ph.TimestampMS > 0 && targetTS > 0 && targetTS != ph.TimestampMS {
		return false, false, "", 0, "", nil
	}
	exTimes := parseSignalEditTimes(existingEditTimes)
	phTimes := parseSignalEditTimes(phEditTimes)
	var baseMaxEditTS int64
	if len(exTimes) > 0 {
		baseMaxEditTS = exTimes[0]
	}
	if incomingEditTS > baseMaxEditTS {
		baseMaxEditTS = incomingEditTS
	}
	phStrictlyNewer := baseMaxEditTS == 0 || (len(phTimes) > 0 && phTimes[0] > baseMaxEditTS)
	phEqualWatermark := baseMaxEditTS > 0 && len(phTimes) > 0 && phTimes[0] == baseMaxEditTS
	applyEdits := phStrictlyNewer
	if applyEdits {
		if body := strings.TrimSpace(ph.Body); body != "" {
			target.Body = body
		}
		if copyReplyTo {
			phReply := strings.TrimSpace(ph.ReplyToID)
			if phReply == strings.TrimSpace(target.MessageID) {
				phReply = ""
			}
			if phReply != "" {
				target.ReplyToID = phReply
			}
		}
		if strings.TrimSpace(target.ReplyToID) == strings.TrimSpace(target.MessageID) {
			target.ReplyToID = ""
		}
		if ph.Edited {
			target.Edited = true
		}
		target.MentionsMe = ph.MentionsMe
		if strings.TrimSpace(target.MediaID) == "" && strings.TrimSpace(ph.MediaID) != "" {
			target.MediaID = strings.TrimSpace(ph.MediaID)
			target.MimeType = strings.TrimSpace(ph.MimeType)
			target.DecryptionKey = strings.TrimSpace(ph.DecryptionKey)
		}
	} else if phEqualWatermark {
		// At an equal watermark, preserve the existing content version on
		// conflict and permit only non-conflicting missing-field enrichment.
		if copyReplyTo && strings.TrimSpace(target.ReplyToID) == "" {
			phReply := strings.TrimSpace(ph.ReplyToID)
			if phReply != "" && phReply != strings.TrimSpace(target.MessageID) {
				target.ReplyToID = phReply
			}
		}
		if strings.TrimSpace(target.ReplyToID) == strings.TrimSpace(target.MessageID) {
			target.ReplyToID = ""
		}
		if strings.TrimSpace(target.Body) == strings.TrimSpace(ph.Body) &&
			strings.TrimSpace(target.MediaID) == "" &&
			strings.TrimSpace(ph.MediaID) != "" {
			target.MediaID = strings.TrimSpace(ph.MediaID)
			target.MimeType = strings.TrimSpace(ph.MimeType)
			target.DecryptionKey = strings.TrimSpace(ph.DecryptionKey)
		}
	}
	return true, applyEdits, phEditTimes, phReactionServerTS, strings.TrimSpace(ph.Reactions), nil
}

func (s *Store) finishPlaceholderCompletionTx(tx *sql.Tx, placeholderID, targetID, phEditTimes string) error {
	placeholderID = strings.TrimSpace(placeholderID)
	targetID = strings.TrimSpace(targetID)
	if placeholderID == "" || targetID == "" || placeholderID == targetID {
		return nil
	}
	var toStored string
	if err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, targetID).Scan(&toStored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMessageNotFound
		}
		return err
	}
	if fromTimes := parseSignalEditTimes(phEditTimes); len(fromTimes) > 0 {
		combined := append(parseSignalEditTimes(toStored), fromTimes...)
		if _, err := tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`, formatSignalEditTimes(combined), targetID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE signal_nearby_reaction_targets SET message_id = ? WHERE message_id = ?`, targetID, placeholderID); err != nil {
		return err
	}
	_, err := s.deleteMessages(tx, `message_id = ?`, placeholderID)
	return err
}

// UpsertSignalMessage stores a live Signal message while atomically relocating
// any colliding received-only incoming row, persisting genuine-send provenance,
// and validating that any ReplyToID still points to an existing, eligible
// target message in the same conversation.
func (s *Store) UpsertSignalMessage(m *Message) error {
	return s.UpsertSignalMessageCompletingPlaceholder(m, "", false)
}

// RecordSignalAccountAlias durably records an independently verified Signal
// account <-> alias association (e.g. from Signal Desktop's self conversation
// record or live account profile metadata).
func (s *Store) RecordSignalAccountAlias(account, alias string) error {
	account = strings.TrimSpace(account)
	alias = strings.TrimSpace(alias)
	if account == "" || alias == "" || strings.EqualFold(account, alias) {
		return nil
	}
	_, err := s.db.Exec(
		`INSERT OR IGNORE INTO signal_account_aliases (account, alias) VALUES (?, ?)`,
		account, alias,
	)
	return err
}

// SignalAccountAliasPairs returns all persisted (account, alias) pairs from
// signal_account_aliases.
func (s *Store) SignalAccountAliasPairs() ([][2]string, error) {
	rows, err := s.db.Query(`SELECT account, alias FROM signal_account_aliases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pairs [][2]string
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		a = strings.TrimSpace(a)
		b = strings.TrimSpace(b)
		if a == "" || b == "" || strings.EqualFold(a, b) {
			continue
		}
		pairs = append(pairs, [2]string{a, b})
	}
	return pairs, rows.Err()
}

// RecordSignalObservedPhoneACI durably records a peer (phone, ACI) pair seen
// on live Signal envelopes for ambiguity detection across restarts, without
// polluting verified signal_account_aliases.
func (s *Store) RecordSignalObservedPhoneACI(phone, aci string) error {
	phone = strings.TrimSpace(phone)
	aci = strings.ToLower(strings.TrimSpace(aci))
	if phone == "" || !strings.HasPrefix(phone, "+") || aci == "" || strings.HasPrefix(aci, "+") {
		return nil
	}
	_, err := s.db.Exec(
		`INSERT OR IGNORE INTO signal_observed_phone_acis (phone, aci) VALUES (?, ?)`,
		phone, aci,
	)
	return err
}

// SignalObservedPhoneACIPairs returns all persisted (phone, aci) pairs from
// signal_observed_phone_acis.
func (s *Store) SignalObservedPhoneACIPairs() ([][2]string, error) {
	rows, err := s.db.Query(`SELECT phone, aci FROM signal_observed_phone_acis`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pairs [][2]string
	for rows.Next() {
		var phone, aci string
		if err := rows.Scan(&phone, &aci); err != nil {
			return nil, err
		}
		phone = strings.TrimSpace(phone)
		aci = strings.ToLower(strings.TrimSpace(aci))
		if phone == "" || !strings.HasPrefix(phone, "+") || aci == "" || strings.HasPrefix(aci, "+") {
			continue
		}
		pairs = append(pairs, [2]string{phone, aci})
	}
	return pairs, rows.Err()
}

// FindSignalMessageByAuthorACI returns the unique eligible stored Signal
// message in conversationID at timestampMS carrying the durable explicit
// authorACI association in signal_message_author_acis, or (nil, nil) when no
// unique match exists.
func (s *Store) FindSignalMessageByAuthorACI(conversationID, authorACI string, timestampMS int64) (*Message, error) {
	msg, _, err := s.findSignalMessageByAuthorACIStatus(conversationID, authorACI, timestampMS)
	return msg, err
}

func (s *Store) findSignalMessageByAuthorACIStatus(conversationID, authorACI string, timestampMS int64) (*Message, bool, error) {
	conversationID = strings.TrimSpace(conversationID)
	authorACI = strings.ToLower(strings.TrimSpace(authorACI))
	if s == nil || s.db == nil || conversationID == "" || authorACI == "" || strings.HasPrefix(authorACI, "+") || timestampMS <= 0 {
		return nil, false, nil
	}
	rows, err := s.db.Query(`
		SELECT `+prefixedMessageColumns("m")+`
		FROM signal_message_author_acis AS a
		CROSS JOIN messages AS m
			ON m.message_id = a.message_id
		WHERE a.conversation_id = ?
			AND a.author_aci = ?
			AND a.timestamp_ms = ?
			AND +m.conversation_id = ?
			AND m.source_platform = 'signal'
			AND m.timestamp_ms > 0
			AND m.message_id NOT LIKE 'signal:missing-edit:%'
			AND trim(m.source_id) NOT LIKE 'received:%'
			AND (NOT (m.message_id GLOB 'signal:[0-9]*' AND substr(m.message_id, 8) NOT GLOB '*[^0-9]*')
				OR m.message_id = 'signal:' || m.timestamp_ms)
			AND NOT (m.message_id GLOB 'signal:[0-9]*:*'
				AND length(substr(m.message_id, 8, instr(substr(m.message_id, 8), ':') - 1)) > 0
				AND substr(m.message_id, 8, instr(substr(m.message_id, 8), ':') - 1) NOT GLOB '*[^0-9]*')
		LIMIT 2`,
		conversationID, authorACI, timestampMS, conversationID,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	matches, err := scanMessages(rows)
	if err != nil {
		return nil, false, err
	}
	if len(matches) == 0 {
		return nil, false, nil
	}
	if len(matches) > 1 {
		return nil, true, nil
	}
	return matches[0], false, nil
}

func prefixedMessageColumns(alias string) string {
	parts := strings.Split(messageColumns, ",")
	for i, part := range parts {
		parts[i] = alias + "." + strings.TrimSpace(part)
	}
	return strings.Join(parts, ", ")
}

func (s *Store) messageMatchesAuthorACI(q signalReplyTargetQuerier, messageID string, authors []string) (bool, error) {
	return messageMatchesAuthorACIQueryer(q, messageID, authors)
}

func messageMatchesAuthorACIQueryer(q signalReplyTargetQuerier, messageID string, authors []string) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" || len(authors) == 0 {
		return false, nil
	}
	var storedACI string
	err := q.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, messageID).Scan(&storedACI)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	storedACI = strings.TrimSpace(storedACI)
	if storedACI == "" {
		return false, nil
	}
	for _, author := range authors {
		trimmed := strings.TrimSpace(author)
		if trimmed != "" && !strings.HasPrefix(trimmed, "+") && strings.EqualFold(trimmed, storedACI) {
			return true, nil
		}
	}
	return false, nil
}

// RecordSignalMessageAuthorACI durably associates an eligible Signal message
// with an explicit incoming author ACI when no author ACI is already recorded
// on that message (using INSERT OR IGNORE so existing author proof is never
// silently overwritten by another ACI).
func (s *Store) RecordSignalMessageAuthorACI(messageID, conversationID string, timestampMS int64, authorACI string) error {
	if s == nil || s.db == nil {
		return nil
	}
	messageID = strings.TrimSpace(messageID)
	conversationID = strings.TrimSpace(conversationID)
	authorACI = strings.ToLower(strings.TrimSpace(authorACI))
	if messageID == "" || conversationID == "" || timestampMS <= 0 ||
		authorACI == "" || strings.HasPrefix(authorACI, "+") ||
		strings.HasPrefix(messageID, "signal:missing-edit:") {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT OR IGNORE INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci)
		VALUES (?, ?, ?, ?)`,
		messageID, conversationID, timestampMS, authorACI,
	)
	return err
}

// ExclusiveSignalAuthorACIInConversation returns the sole durable author ACI
// recorded on genuine incoming Signal messages in conversationID when at least
// one such message carries an author ACI and every such record agrees on the
// same ACI. Missing-edit placeholders and received-only rows are excluded.
func (s *Store) ExclusiveSignalAuthorACIInConversation(conversationID string) (string, bool, error) {
	if s == nil || s.db == nil {
		return "", false, nil
	}
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return "", false, nil
	}
	rows, err := s.db.Query(`
		SELECT DISTINCT lower(a.author_aci)
		FROM signal_message_author_acis AS a
		CROSS JOIN messages AS m
			ON m.message_id = a.message_id
		WHERE a.conversation_id = ?
			AND +m.conversation_id = ?
			AND m.source_platform = 'signal'
			AND m.is_from_me = 0
			AND m.message_id NOT LIKE 'signal:missing-edit:%'
			AND trim(m.source_id) NOT LIKE 'received:%'
		LIMIT 2`,
		conversationID, conversationID,
	)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	var acis []string
	for rows.Next() {
		var aci string
		if err := rows.Scan(&aci); err != nil {
			return "", false, err
		}
		if aci = strings.TrimSpace(aci); aci != "" {
			acis = append(acis, aci)
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if len(acis) != 1 {
		return "", false, nil
	}
	return acis[0], true, nil
}

// SignalMessageAuthorACI returns the durable explicit author ACI recorded for
// messageID, or ("", nil) if none exists.
func (s *Store) SignalMessageAuthorACI(messageID string) (string, error) {
	if s == nil || s.db == nil {
		return "", nil
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return "", nil
	}
	var aci string
	err := s.db.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, messageID).Scan(&aci)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(aci), nil
}

// HasExclusiveSignalAuthorACIInConversation reports whether conversationID
// already holds at least one durable author-ACI record on a genuine incoming
// Signal message for authorACI and ZERO records for any other author ACI.
func (s *Store) HasExclusiveSignalAuthorACIInConversation(conversationID, authorACI string) (bool, error) {
	authorACI = strings.ToLower(strings.TrimSpace(authorACI))
	if authorACI == "" || strings.HasPrefix(authorACI, "+") {
		return false, nil
	}
	sole, ok, err := s.ExclusiveSignalAuthorACIInConversation(conversationID)
	if err != nil {
		return false, err
	}
	return ok && strings.EqualFold(sole, authorACI), nil
}

func recordSignalMessageAuthorACITx(tx *sql.Tx, m *Message, authorACI string) error {
	if m == nil || m.SourcePlatform != "signal" {
		return nil
	}
	authorACI = strings.ToLower(strings.TrimSpace(authorACI))
	id := strings.TrimSpace(m.MessageID)
	if authorACI == "" || strings.HasPrefix(authorACI, "+") || id == "" || m.TimestampMS <= 0 ||
		strings.HasPrefix(id, "signal:missing-edit:") || strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
		return nil
	}
	_, err := tx.Exec(`
		INSERT OR IGNORE INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci)
		VALUES (?, ?, ?, ?)`,
		id, m.ConversationID, m.TimestampMS, authorACI,
	)
	return err
}

// GetVerifiedSignalAliases returns unambiguous 1:1 verified Signal aliases for
// addr from signal_account_aliases (checking both directions). If addr maps to
// multiple distinct peers (or its peer maps to multiple distinct peers), nil is
// returned so ambiguous links never conflate separate accounts.
func (s *Store) GetVerifiedSignalAliases(addr string) ([]string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT account, alias FROM signal_account_aliases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	edges := map[string]map[string]string{}
	addEdge := func(a, b string) {
		aTrim, bTrim := strings.TrimSpace(a), strings.TrimSpace(b)
		if aTrim == "" || bTrim == "" || strings.EqualFold(aTrim, bTrim) {
			return
		}
		aLower, bLower := strings.ToLower(aTrim), strings.ToLower(bTrim)
		if edges[aLower] == nil {
			edges[aLower] = map[string]string{}
		}
		edges[aLower][bLower] = bTrim
		if edges[bLower] == nil {
			edges[bLower] = map[string]string{}
		}
		edges[bLower][aLower] = aTrim
	}
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		addEdge(a, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	set := edges[strings.ToLower(addr)]
	if len(set) != 1 {
		return nil, nil
	}
	var peerKey, peerVal string
	for k, v := range set {
		peerKey, peerVal = k, v
	}
	if len(edges[peerKey]) != 1 {
		return nil, nil
	}
	return []string{peerVal}, nil
}

func isSignalPlaceholderBody(body string) bool {
	switch strings.TrimSpace(body) {
	case "", "[Photo]", "[Video]", "[Audio]", "[Voice Note]", "[File]", "[Attachment]", "[Sticker]", "[GIF]", "[Media]", "[Contact]":
		return true
	default:
		return false
	}
}

func signalAuthoritativeSendTSFromID(messageID string) (int64, bool) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(messageID), "signal:")
	if !ok || raw == "" {
		return 0, false
	}
	tsPart := raw
	if before, after, hasSep := strings.Cut(raw, ":"); hasSep {
		if before == "" || after == "" {
			return 0, false
		}
		tsPart = before
	}
	parsed, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil || parsed <= 0 || strconv.FormatInt(parsed, 10) != tsPart {
		return 0, false
	}
	return parsed, true
}

// UpsertSignalMessageCompletingPlaceholder atomically relocates any colliding
// received-only incoming row, reads and merges the live state of placeholderID
// (when non-empty), validates ReplyToID, writes the message, records
// genuine-send provenance, transfers placeholder edit history, and deletes
// placeholderID in one SQLite transaction.
func (s *Store) UpsertSignalMessageCompletingPlaceholder(m *Message, placeholderID string, copyReplyTo bool) error {
	_, err := s.upsertSignalMessageWithConvo(m, nil, nil, "", placeholderID, copyReplyTo, false, nil, "", false)
	return err
}

// UpsertSignalOutgoingMessage atomically revalidates outgoing conversation and
// account ownership inside the transaction (redirecting to conflictFallbackID
// if another chat or account concurrently claimed the numeric slot, and
// rejecting any incompatible occupant on the final destination), protects
// existing non-placeholder body text against unedited replays, discovers or
// completes any matching missing-edit placeholder using the authoritative send
// timestamp, and persists the message.
func (s *Store) UpsertSignalOutgoingMessage(m *Message, allowedAliases []string, conflictFallbackID, placeholderID string, copyReplyTo bool) error {
	_, err := s.upsertSignalMessageWithConvo(m, nil, allowedAliases, conflictFallbackID, placeholderID, copyReplyTo, true, nil, "", false)
	return err
}

// UpsertSignalOutgoingMessageWithReplyAuth behaves like
// UpsertSignalOutgoingMessage while revalidating reply target ownership inside
// the SQLite transaction.
func (s *Store) UpsertSignalOutgoingMessageWithReplyAuth(m *Message, allowedAliases []string, conflictFallbackID, placeholderID string, copyReplyTo bool, replyAuth *SignalReplyTargetAuth) error {
	_, err := s.upsertSignalMessageWithConvo(m, nil, allowedAliases, conflictFallbackID, placeholderID, copyReplyTo, true, replyAuth, "", false)
	return err
}

// UpsertSignalIncomingMessageAndConversation commits an incoming Signal message
// (including any received-only relocation and placeholder completion) together
// with its transactional conversation update and unread increment in a single
// SQLite transaction.
func (s *Store) UpsertSignalIncomingMessageAndConversation(m *Message, convo *Conversation, placeholderID string, copyReplyTo bool) error {
	_, err := s.upsertSignalMessageWithConvo(m, convo, nil, "", placeholderID, copyReplyTo, false, nil, "", false)
	return err
}

// UpsertSignalIncomingMessageAndConversationWithReplyAuth behaves like
// UpsertSignalIncomingMessageAndConversation while revalidating reply target
// ownership inside the SQLite transaction.
func (s *Store) UpsertSignalIncomingMessageAndConversationWithReplyAuth(m *Message, convo *Conversation, placeholderID string, copyReplyTo bool, replyAuth *SignalReplyTargetAuth) error {
	_, err := s.upsertSignalMessageWithConvo(m, convo, nil, "", placeholderID, copyReplyTo, false, replyAuth, "", false)
	return err
}

// UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACI behaves like
// UpsertSignalIncomingMessageAndConversationWithReplyAuth while atomically
// persisting an explicit incoming author ACI association in
// signal_message_author_acis so later phone ambiguity never breaks quote
// lookups or replay deduplication.
func (s *Store) UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACI(m *Message, convo *Conversation, placeholderID string, copyReplyTo bool, replyAuth *SignalReplyTargetAuth, authorACI string) error {
	_, err := s.upsertSignalMessageWithConvo(m, convo, nil, "", placeholderID, copyReplyTo, false, replyAuth, authorACI, false)
	return err
}

// UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACIResult behaves
// like UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACI while
// returning whether the final destination row was newly inserted and optionally
// rejecting a mid-flight incoming author-ACI collision so callers can rebuild
// attachment inheritance from a fresh projection.
func (s *Store) UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACIResult(m *Message, convo *Conversation, placeholderID string, copyReplyTo bool, replyAuth *SignalReplyTargetAuth, authorACI string, rejectOnAuthorConflict bool) (bool, error) {
	return s.upsertSignalMessageWithConvo(m, convo, nil, "", placeholderID, copyReplyTo, false, replyAuth, authorACI, rejectOnAuthorConflict)
}

func findMatchingMissingEditPlaceholderTx(
	tx *sql.Tx,
	target *Message,
	ownerSender string,
	allowedAliases []string,
	requirePositiveOwner bool,
	targetAuthorACI string,
) (string, error) {
	if target == nil || target.TimestampMS <= 0 || strings.TrimSpace(target.ConversationID) == "" {
		return "", nil
	}
	if strings.HasPrefix(strings.TrimSpace(target.SourceID), "received:") ||
		strings.HasPrefix(strings.TrimSpace(target.MessageID), "signal:missing-edit:") {
		return "", nil
	}
	// Always match placeholders by the authoritative send timestamp embedded in
	// numeric/composite IDs when present, so a drifted confirmation timestamp
	// on signal:T1 (TimestampMS=T2) never consumes a placeholder for T2.
	searchTS := target.TimestampMS
	if authTS, ok := signalAuthoritativeSendTSFromID(target.MessageID); ok {
		searchTS = authTS
	}
	rows, err := tx.Query(`
		SELECT message_id, sender_number, is_from_me
		FROM messages
		WHERE conversation_id = ?
			AND source_platform = 'signal'
			AND timestamp_ms = ?
			AND message_id LIKE 'signal:missing-edit:%'
		ORDER BY message_id ASC`,
		target.ConversationID, searchTS,
	)
	if err != nil {
		return "", err
	}
	type phRow struct {
		id       string
		sender   string
		isFromMe bool
	}
	var cands []phRow
	for rows.Next() {
		var r phRow
		if err := rows.Scan(&r.id, &r.sender, &r.isFromMe); err != nil {
			rows.Close()
			return "", err
		}
		cands = append(cands, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	rows.Close()
	ownerSender = strings.TrimSpace(ownerSender)
	var matched string
	for _, cand := range cands {
		if cand.id == target.MessageID || cand.isFromMe != target.IsFromMe {
			continue
		}
		aciOK, aciMatched, aciErr := placeholderAuthorACICompatibleTx(tx, cand.id, target, targetAuthorACI)
		if aciErr != nil {
			return "", aciErr
		}
		if !aciOK {
			continue
		}
		candSender := strings.TrimSpace(cand.sender)
		if !aciMatched && candSender != "" {
			if requirePositiveOwner {
				if ownerSender == "" || !signalSenderMatchesAliases(candSender, ownerSender, allowedAliases) {
					continue
				}
			} else if !signalSenderMatchesAliases(candSender, ownerSender, allowedAliases) {
				continue
			}
		}
		if matched != "" {
			return "", nil
		}
		matched = cand.id
	}
	return matched, nil
}

func (s *Store) upsertSignalMessageWithConvo(m *Message, convo *Conversation, allowedAliases []string, conflictFallbackID, placeholderID string, copyReplyTo, preserveExistingBody bool, replyAuth *SignalReplyTargetAuth, authorACI string, rejectOnAuthorConflict bool) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	copyMsg := *m
	conflictFallbackID = strings.TrimSpace(conflictFallbackID)
	checkOutgoingDest := func(id string) (incompatible bool, isReceived bool, err error) {
		var exConv, exSender, exSourceID string
		var exIsFromMe bool
		cErr := tx.QueryRow(
			`SELECT conversation_id, sender_number, is_from_me, source_id FROM messages WHERE message_id = ?`,
			id,
		).Scan(&exConv, &exSender, &exIsFromMe, &exSourceID)
		if errors.Is(cErr, sql.ErrNoRows) {
			return false, false, nil
		}
		if cErr != nil {
			return false, false, cErr
		}
		isReceived = strings.HasPrefix(strings.TrimSpace(exSourceID), "received:")
		incompatible = isReceived || exConv != copyMsg.ConversationID || !exIsFromMe || !signalSenderMatchesAliases(exSender, copyMsg.SenderNumber, allowedAliases)
		return incompatible, isReceived, nil
	}
	if copyMsg.IsFromMe {
		incompat, isRec, err := checkOutgoingDest(copyMsg.MessageID)
		if err != nil {
			return false, err
		}
		if isRec && strings.HasPrefix(strings.TrimSpace(copyMsg.MessageID), "signal:local:") {
			return false, ErrSignalOutgoingReceivedConflict
		}
		if incompat {
			if conflictFallbackID != "" && conflictFallbackID != copyMsg.MessageID {
				copyMsg.MessageID = conflictFallbackID
				copyMsg.SourceID = strings.TrimPrefix(conflictFallbackID, "signal:")
				incompat, isRec, err = checkOutgoingDest(copyMsg.MessageID)
				if err != nil {
					return false, err
				}
			}
			if isRec {
				return false, ErrSignalOutgoingReceivedConflict
			}
			if incompat {
				return false, fmt.Errorf("%w: %s", ErrSignalOutgoingOwnerConflict, copyMsg.MessageID)
			}
		}
	}
	if !copyMsg.IsFromMe && copyMsg.TimestampMS > 0 {
		if normACI := strings.ToLower(strings.TrimSpace(authorACI)); normACI != "" && !strings.HasPrefix(normACI, "+") {
			var existingACI string
			if aErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, copyMsg.MessageID).Scan(&existingACI); aErr == nil {
				if existingACI = strings.ToLower(strings.TrimSpace(existingACI)); existingACI != "" && !strings.EqualFold(existingACI, normACI) {
					if rejectOnAuthorConflict {
						return false, fmt.Errorf("%w: %s", ErrSignalIncomingAuthorConflict, copyMsg.MessageID)
					}
					// Another ACI already owns this phone-keyed slot: store this
					// incoming message under its own ACI-specific ID so neither
					// author's content nor author provenance is overwritten,
					// and independently validate the redirected destination too.
					aciSourceID := v2keys.SignalIncomingSourceID(copyMsg.ConversationID, normACI, copyMsg.TimestampMS)
					aciMessageID := "signal:" + aciSourceID
					if aciMessageID == copyMsg.MessageID {
						return false, fmt.Errorf("%w: %s", ErrSignalIncomingAuthorConflict, copyMsg.MessageID)
					}
					var destACI string
					if dErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, aciMessageID).Scan(&destACI); dErr == nil {
						if destACI = strings.ToLower(strings.TrimSpace(destACI)); destACI != "" && !strings.EqualFold(destACI, normACI) {
							return false, fmt.Errorf("%w: %s", ErrSignalIncomingAuthorConflict, aciMessageID)
						}
					} else if !errors.Is(dErr, sql.ErrNoRows) {
						return false, dErr
					}
					copyMsg.SourceID = aciSourceID
					copyMsg.MessageID = aciMessageID
				}
			} else if !errors.Is(aErr, sql.ErrNoRows) {
				return false, aErr
			}
		}
	}
	if _, err := s.relocateReceivedIncomingTx(tx, &copyMsg); err != nil {
		return false, err
	}
	var exBody, exReactions, exEditTimes, exMediaID, exMimeType, exDecryptionKey, exThumbnailMediaID string
	var exReactionServerTS int64
	var exEdited, exMentionsMe bool
	exErr := tx.QueryRow(
		`SELECT body, reactions, signal_edit_times, signal_reaction_server_ts, edited, mentions_me, media_id, mime_type, decryption_key, thumbnail_media_id FROM messages WHERE message_id = ?`,
		copyMsg.MessageID,
	).Scan(&exBody, &exReactions, &exEditTimes, &exReactionServerTS, &exEdited, &exMentionsMe, &exMediaID, &exMimeType, &exDecryptionKey, &exThumbnailMediaID)
	if exErr != nil && !errors.Is(exErr, sql.ErrNoRows) {
		return false, exErr
	}
	existedInTx := exErr == nil
	var exDesktopEdited bool
	var exDesktopEditTS int64
	if existedInTx && !exEdited {
		deErr := tx.QueryRow(`SELECT edit_ts FROM signal_desktop_edited WHERE message_id = ?`, copyMsg.MessageID).Scan(&exDesktopEditTS)
		if deErr == nil {
			exDesktopEdited = true
		} else if !errors.Is(deErr, sql.ErrNoRows) {
			return false, deErr
		}
	}
	// Always resolve the complete eligible placeholder set inside the
	// transaction so a concurrent second placeholder cannot be bypassed by a
	// stale caller preselection hint.
	discoveredPH, dErr := findMatchingMissingEditPlaceholderTx(tx, &copyMsg, copyMsg.SenderNumber, allowedAliases, false, authorACI)
	if dErr != nil {
		return false, dErr
	}
	placeholderID = discoveredPH
	phMerged, phApplied, phEditTimes, phReactionServerTS, phReactions, err := loadAndMergePlaceholderTx(tx, &copyMsg, placeholderID, copyReplyTo, exEditTimes, exDesktopEditTS, authorACI)
	if err != nil {
		return false, err
	}
	// Protect existing Desktop-edited body text (and MentionsMe) inside the
	// transaction for both incoming and outgoing Signal replays even when the
	// edited body is a placeholder token (e.g. a removed photo caption leaving
	// "[Photo]"), as well as older unmarked outgoing numeric/composite rows
	// carrying non-placeholder text.
	if existedInTx && !phApplied && !copyMsg.Edited && strings.TrimSpace(exBody) != "" {
		_, hasAuthTS := signalAuthoritativeSendTSFromID(copyMsg.MessageID)
		if exDesktopEdited || (preserveExistingBody && hasAuthTS && !isSignalPlaceholderBody(exBody)) {
			copyMsg.Body = exBody
			if exDesktopEdited {
				copyMsg.MentionsMe = exMentionsMe
				copyMsg.MediaID = exMediaID
				copyMsg.MimeType = exMimeType
				copyMsg.DecryptionKey = exDecryptionKey
				copyMsg.ThumbnailMediaID = exThumbnailMediaID
			}
		}
	}
	// Preserve authoritative edited media when an unedited original is replayed
	// against an exact, dated edit (exEditTimes non-empty), while allowing a
	// live copy to reclaim media from an undated nearby-message heuristic edit.
	if existedInTx && !phApplied && !copyMsg.Edited && exEdited && len(parseSignalEditTimes(exEditTimes)) > 0 && strings.TrimSpace(exMediaID) != "" {
		copyMsg.MediaID = exMediaID
		copyMsg.MimeType = exMimeType
		copyMsg.DecryptionKey = exDecryptionKey
		copyMsg.ThumbnailMediaID = exThumbnailMediaID
	}
	if !existedInTx && phMerged && strings.TrimSpace(copyMsg.Reactions) == "" && phReactions != "" {
		copyMsg.Reactions = phReactions
	}
	if copyMsg.ReplyToID != "" {
		validReply, err := validateSignalReplyTargetForAuthorTx(tx, copyMsg.ConversationID, copyMsg.MessageID, copyMsg.ReplyToID, replyAuth)
		if err != nil {
			return false, err
		}
		copyMsg.ReplyToID = validReply
	}
	if err := s.upsertMessageAndIndexTx(tx, &copyMsg); err != nil {
		return false, err
	}
	if copyMsg.ReplyToID == "" {
		if err := pruneInvalidSignalReplyTx(tx, copyMsg.ConversationID, copyMsg.MessageID); err != nil {
			return false, err
		}
	}
	if phMerged {
		if !existedInTx {
			if phReactionServerTS > 0 {
				if _, err := tx.Exec(`UPDATE messages SET signal_reaction_server_ts = ? WHERE message_id = ?`, phReactionServerTS, copyMsg.MessageID); err != nil {
					return false, err
				}
			}
		} else if phReactionServerTS > exReactionServerTS {
			// Reconcile both reactions and timestamp together (including empty
			// removal states) so older placeholders never reverse newer removals
			// and newer placeholder removals always supersede stale reactions.
			if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_reaction_server_ts = ? WHERE message_id = ?`, phReactions, phReactionServerTS, copyMsg.MessageID); err != nil {
				return false, err
			}
		} else if exReactionServerTS == 0 && strings.TrimSpace(exReactions) == "" && phReactions != "" {
			if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, phReactions, copyMsg.MessageID); err != nil {
				return false, err
			}
		}
	}
	if err := markSignalGenuineSendTx(tx, &copyMsg); err != nil {
		return false, err
	}
	if err := recordSignalMessageAuthorACITx(tx, &copyMsg, authorACI); err != nil {
		return false, err
	}
	if phMerged {
		if err := s.finishPlaceholderCompletionTx(tx, placeholderID, copyMsg.MessageID, phEditTimes); err != nil {
			return false, err
		}
	}
	if convo != nil {
		unreadDelta := 0
		if !existedInTx {
			unreadDelta = 1
		}
		if err := upsertIncomingConversationDeltaTx(tx, convo, unreadDelta); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	*m = copyMsg
	return !existedInTx, nil
}

func signalSenderMatchesAliases(storedSender, importSender string, allowedAliases []string) bool {
	storedSender = strings.TrimSpace(storedSender)
	if storedSender == "" {
		return true
	}
	importSender = strings.TrimSpace(importSender)
	if importSender == "" {
		return false
	}
	if strings.EqualFold(storedSender, importSender) {
		return true
	}
	for _, alias := range allowedAliases {
		if trimmed := strings.TrimSpace(alias); trimmed != "" && strings.EqualFold(storedSender, trimmed) {
			return true
		}
	}
	return false
}

// UpsertSignalDesktopMessage atomically writes a Signal Desktop message:
//   - When !isGenuine and receivedCollisionID is set, checks inside tx whether a
//     genuine row (proven via signal_genuine_sends, edited flag, numeric source,
//     or distinct body/media) concurrently occupies m.MessageID and redirects to
//     receivedCollisionID instead of overwriting it.
//   - When isGenuine, relocates any colliding received-only incoming row using
//     its live DB state inside tx.
//   - When placeholderID is set, reads and merges the live placeholder inside
//     tx (preserving concurrent edits and MentionsMe changes), transfers edit
//     history, and deletes the placeholder atomically.
//   - Preserves archived mention-flag reconciliation (matching UpsertArchivedMessage)
//     when no placeholder edit superseded MentionsMe.
//   - Reconciles Desktop reactions against live signal_reaction_server_ts inside
//     tx even if the row arrived concurrently before the transaction began.
//   - Records genuine-send provenance when isGenuine, and clears replies pointing
//     to a received-only row inside the same transaction.
func (s *Store) UpsertSignalDesktopMessage(m *Message, importSender string, allowedSenderAliases []string, isGenuine bool, receivedCollisionID, conflictFallbackID, receivedOutgoingFallbackID, placeholderID, desktopReactions string, desktopServerTS int64, desktopEditTS int64) (SignalDesktopUpsertResult, error) {
	return s.upsertSignalDesktopMessage(m, importSender, allowedSenderAliases, isGenuine, receivedCollisionID, conflictFallbackID, receivedOutgoingFallbackID, placeholderID, desktopReactions, desktopServerTS, desktopEditTS, "")
}

// UpsertSignalDesktopMessageWithAuthorACI behaves like
// UpsertSignalDesktopMessage while atomically persisting an explicit incoming
// author ACI association in signal_message_author_acis.
func (s *Store) UpsertSignalDesktopMessageWithAuthorACI(m *Message, importSender string, allowedSenderAliases []string, isGenuine bool, receivedCollisionID, conflictFallbackID, receivedOutgoingFallbackID, placeholderID, desktopReactions string, desktopServerTS int64, desktopEditTS int64, authorACI string) (SignalDesktopUpsertResult, error) {
	return s.upsertSignalDesktopMessage(m, importSender, allowedSenderAliases, isGenuine, receivedCollisionID, conflictFallbackID, receivedOutgoingFallbackID, placeholderID, desktopReactions, desktopServerTS, desktopEditTS, authorACI)
}

func (s *Store) upsertSignalDesktopMessage(m *Message, importSender string, allowedSenderAliases []string, isGenuine bool, receivedCollisionID, conflictFallbackID, receivedOutgoingFallbackID, placeholderID, desktopReactions string, desktopServerTS int64, desktopEditTS int64, authorACI string) (SignalDesktopUpsertResult, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return SignalDesktopUpsertResult{}, err
	}
	defer tx.Rollback()
	copyMsg := *m
	importSender = strings.TrimSpace(importSender)
	receivedCollisionID = strings.TrimSpace(receivedCollisionID)
	conflictFallbackID = strings.TrimSpace(conflictFallbackID)
	receivedOutgoingFallbackID = strings.TrimSpace(receivedOutgoingFallbackID)
	if !isGenuine && receivedCollisionID != "" && receivedCollisionID != copyMsg.MessageID {
		var exSourceID, exBody, exMediaID string
		var exEdited bool
		err := tx.QueryRow(
			`SELECT source_id, body, media_id, edited FROM messages WHERE message_id = ?`,
			copyMsg.MessageID,
		).Scan(&exSourceID, &exBody, &exMediaID, &exEdited)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SignalDesktopUpsertResult{}, err
		}
		if err == nil && !strings.HasPrefix(strings.TrimSpace(exSourceID), "received:") {
			var isProven int
			provErr := tx.QueryRow(`SELECT 1 FROM signal_genuine_sends WHERE message_id = ?`, copyMsg.MessageID).Scan(&isProven)
			if provErr != nil && !errors.Is(provErr, sql.ErrNoRows) {
				return SignalDesktopUpsertResult{}, provErr
			}
			distinct := provErr == nil ||
				exEdited ||
				strings.TrimSpace(exSourceID) == strconv.FormatInt(copyMsg.TimestampMS, 10) ||
				(strings.TrimSpace(exMediaID) != "" && strings.TrimSpace(copyMsg.MediaID) != "" &&
					strings.TrimSpace(exMediaID) != strings.TrimSpace(copyMsg.MediaID)) ||
				(strings.TrimSpace(exBody) != "" && strings.TrimSpace(copyMsg.Body) != "" &&
					strings.TrimSpace(exBody) != strings.TrimSpace(copyMsg.Body))
			if distinct {
				copyMsg.MessageID = receivedCollisionID
				copyMsg.SourceID = strings.TrimPrefix(receivedCollisionID, "signal:")
			}
		}
	}
	// Resolve conflicting incoming author ACI BEFORE received-only relocation
	// and existing-row inspection so the redirected ACI-specific destination
	// receives full relocation and ownership validation.
	if !copyMsg.IsFromMe && copyMsg.TimestampMS > 0 {
		if normACI := strings.ToLower(strings.TrimSpace(authorACI)); normACI != "" && !strings.HasPrefix(normACI, "+") {
			var existingACI string
			if aErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, copyMsg.MessageID).Scan(&existingACI); aErr == nil {
				if existingACI = strings.ToLower(strings.TrimSpace(existingACI)); existingACI != "" && !strings.EqualFold(existingACI, normACI) {
					aciSourceID := v2keys.SignalIncomingSourceID(copyMsg.ConversationID, normACI, copyMsg.TimestampMS)
					copyMsg.SourceID = aciSourceID
					copyMsg.MessageID = "signal:" + aciSourceID
					var destACI string
					if dErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, copyMsg.MessageID).Scan(&destACI); dErr == nil {
						if destACI = strings.ToLower(strings.TrimSpace(destACI)); destACI != "" && !strings.EqualFold(destACI, normACI) {
							return SignalDesktopUpsertResult{
								FinalMessageID: copyMsg.MessageID,
								FinalSourceID:  copyMsg.SourceID,
								Skipped:        true,
							}, nil
						}
					} else if !errors.Is(dErr, sql.ErrNoRows) {
						return SignalDesktopUpsertResult{}, dErr
					}
				}
			} else if !errors.Is(aErr, sql.ErrNoRows) {
				return SignalDesktopUpsertResult{}, aErr
			}
		}
	}
	relocatedTo, err := s.relocateReceivedIncomingTx(tx, &copyMsg)
	if err != nil {
		return SignalDesktopUpsertResult{}, err
	}
	loadExisting := func(id string) (existed, isFromMe, mentionsMe, edited bool, convID, platform, senderNum, sourceID, body, reactions, editTimes, mediaID, mimeType, decryptionKey, thumbnailMediaID string, rxTS, deskRxTS int64, err error) {
		qErr := tx.QueryRow(
			`SELECT conversation_id, source_platform, is_from_me, sender_number, source_id, body, mentions_me, edited, reactions, signal_edit_times, media_id, mime_type, decryption_key, thumbnail_media_id, signal_reaction_server_ts, signal_desktop_reaction_server_ts FROM messages WHERE message_id = ?`,
			id,
		).Scan(&convID, &platform, &isFromMe, &senderNum, &sourceID, &body, &mentionsMe, &edited, &reactions, &editTimes, &mediaID, &mimeType, &decryptionKey, &thumbnailMediaID, &rxTS, &deskRxTS)
		if errors.Is(qErr, sql.ErrNoRows) {
			return false, false, false, false, "", "", "", "", "", "", "", "", "", "", "", 0, 0, nil
		}
		if qErr != nil {
			return false, false, false, false, "", "", "", "", "", "", "", "", "", "", "", 0, 0, qErr
		}
		return true, isFromMe, mentionsMe, edited, convID, platform, senderNum, sourceID, body, reactions, editTimes, mediaID, mimeType, decryptionKey, thumbnailMediaID, rxTS, deskRxTS, nil
	}
	existedInTx, exIsFromMe, exMentionsMe, exEdited, exConversationID, exSourcePlatform, exSenderNumber, exSourceID, exBody, exReactions, exEditTimes, exMediaID, exMimeType, exDecryptionKey, exThumbnailMediaID, exReactionServerTS, exDesktopReactionServerTS, err := loadExisting(copyMsg.MessageID)
	if err != nil {
		return SignalDesktopUpsertResult{}, err
	}
	// Revalidate conversation, platform, direction, outgoing account ownership,
	// and received-only separation inside tx so neither a reassigned numeric
	// row in another conversation, a senderless import, a concurrent identified
	// import from another account, nor a concurrent received-only outgoing row
	// can overwrite a distinct message.
	if existedInTx && !copyMsg.IsFromMe && (exConversationID != copyMsg.ConversationID ||
		exSourcePlatform != copyMsg.SourcePlatform || exIsFromMe) {
		return SignalDesktopUpsertResult{
			FinalMessageID: copyMsg.MessageID,
			FinalSourceID:  copyMsg.SourceID,
			Skipped:        true,
		}, nil
	}
	outgoingReceivedCollision := isGenuine && existedInTx && copyMsg.IsFromMe && exIsFromMe &&
		exConversationID == copyMsg.ConversationID && exSourcePlatform == copyMsg.SourcePlatform &&
		strings.HasPrefix(strings.TrimSpace(exSourceID), "received:")
	outgoingOwnerConflict := existedInTx && copyMsg.IsFromMe && (exConversationID != copyMsg.ConversationID ||
		exSourcePlatform != copyMsg.SourcePlatform ||
		!exIsFromMe ||
		!signalSenderMatchesAliases(exSenderNumber, importSender, allowedSenderAliases))
	if outgoingOwnerConflict || outgoingReceivedCollision {
		targetFallback := conflictFallbackID
		if !outgoingOwnerConflict && outgoingReceivedCollision && targetFallback == "" {
			targetFallback = receivedOutgoingFallbackID
		}
		if targetFallback != "" && targetFallback != copyMsg.MessageID {
			copyMsg.MessageID = targetFallback
			copyMsg.SourceID = strings.TrimPrefix(targetFallback, "signal:")
			existedInTx, exIsFromMe, exMentionsMe, exEdited, exConversationID, exSourcePlatform, exSenderNumber, exSourceID, exBody, exReactions, exEditTimes, exMediaID, exMimeType, exDecryptionKey, exThumbnailMediaID, exReactionServerTS, exDesktopReactionServerTS, err = loadExisting(copyMsg.MessageID)
			if err != nil {
				return SignalDesktopUpsertResult{}, err
			}
			if existedInTx && (exConversationID != copyMsg.ConversationID ||
				exSourcePlatform != copyMsg.SourcePlatform ||
				!exIsFromMe ||
				!signalSenderMatchesAliases(exSenderNumber, importSender, allowedSenderAliases) ||
				(isGenuine && strings.HasPrefix(strings.TrimSpace(exSourceID), "received:"))) {
				return SignalDesktopUpsertResult{
					FinalMessageID: copyMsg.MessageID,
					FinalSourceID:  copyMsg.SourceID,
					Skipped:        true,
				}, nil
			}
		} else {
			return SignalDesktopUpsertResult{
				FinalMessageID: copyMsg.MessageID,
				FinalSourceID:  copyMsg.SourceID,
				Skipped:        true,
			}, nil
		}
	}
	if isGenuine {
		discoveredPH, dErr := findMatchingMissingEditPlaceholderTx(tx, &copyMsg, importSender, allowedSenderAliases, true, authorACI)
		if dErr != nil {
			return SignalDesktopUpsertResult{}, dErr
		}
		placeholderID = discoveredPH
	} else {
		placeholderID = ""
	}
	var exDesktopEditTS int64
	if existedInTx && !exEdited {
		if deErr := tx.QueryRow(`SELECT edit_ts FROM signal_desktop_edited WHERE message_id = ?`, copyMsg.MessageID).Scan(&exDesktopEditTS); deErr != nil && !errors.Is(deErr, sql.ErrNoRows) {
			return SignalDesktopUpsertResult{}, deErr
		}
	}
	var effectiveDesktopEditTS int64
	if !(existedInTx && exEdited) {
		effectiveDesktopEditTS = desktopEditTS
		if exDesktopEditTS > effectiveDesktopEditTS {
			effectiveDesktopEditTS = exDesktopEditTS
		}
	}
	phMerged, phApplied, phEditTimes, phReactionServerTS, phReactions, err := loadAndMergePlaceholderTx(tx, &copyMsg, placeholderID, true, exEditTimes, effectiveDesktopEditTS, authorACI)
	if err != nil {
		return SignalDesktopUpsertResult{}, err
	}
	if !phApplied && existedInTx {
		// Preserve the entire existing content version (body, mentions, and
		// media) whenever a Desktop snapshot is strictly older than or
		// conflicts at an equal watermark with an existing edit. Only pure
		// missing-media enrichment with matching body at equal watermark is
		// permitted.
		exLiveTimes := parseSignalEditTimes(exEditTimes)
		var exLiveMaxTS int64
		if len(exLiveTimes) > 0 {
			exLiveMaxTS = exLiveTimes[0]
		}
		preserveExistingMedia := func() {
			copyMsg.MediaID = exMediaID
			copyMsg.MimeType = exMimeType
			copyMsg.DecryptionKey = exDecryptionKey
			copyMsg.ThumbnailMediaID = exThumbnailMediaID
		}
		if exEdited {
			if strings.TrimSpace(exMediaID) != "" ||
				(exLiveMaxTS > 0 && desktopEditTS < exLiveMaxTS) ||
				strings.TrimSpace(exBody) != strings.TrimSpace(copyMsg.Body) {
				preserveExistingMedia()
			}
			copyMsg.MentionsMe = exMentionsMe
		} else if exDesktopEditTS > 0 && desktopEditTS < exDesktopEditTS {
			if strings.TrimSpace(exBody) != "" {
				copyMsg.Body = exBody
			}
			copyMsg.MentionsMe = exMentionsMe
			preserveExistingMedia()
		} else if exDesktopEditTS > 0 && desktopEditTS == exDesktopEditTS {
			bodyConflicts := strings.TrimSpace(exBody) != strings.TrimSpace(copyMsg.Body)
			if bodyConflicts {
				if strings.TrimSpace(exBody) != "" {
					copyMsg.Body = exBody
				}
				copyMsg.MentionsMe = exMentionsMe
				preserveExistingMedia()
			} else if strings.TrimSpace(exMediaID) != "" {
				copyMsg.MentionsMe = exMentionsMe
				preserveExistingMedia()
			} else {
				copyMsg.MentionsMe = exMentionsMe || copyMsg.MentionsMe
			}
		} else {
			copyMsg.MentionsMe = exMentionsMe || (copyMsg.MentionsMe && !exEdited)
		}
	}
	if copyMsg.ReplyToID != "" {
		validReply, err := validateSignalReplyTargetTx(tx, copyMsg.ConversationID, copyMsg.MessageID, copyMsg.ReplyToID)
		if err != nil {
			return SignalDesktopUpsertResult{}, err
		}
		copyMsg.ReplyToID = validReply
	}
	effectiveDesktopReactions := desktopReactions
	if strings.TrimSpace(desktopReactions) != "" {
		filteredDesktop, fErr := filterDesktopReactionsByNewerRecordsTx(
			tx, copyMsg.MessageID, copyMsg.ConversationID, copyMsg.TimestampMS, copyMsg.SenderNumber, copyMsg.SourceID,
			desktopReactions, desktopServerTS,
		)
		if fErr != nil {
			return SignalDesktopUpsertResult{}, fErr
		}
		effectiveDesktopReactions = filteredDesktop
	}
	if existedInTx {
		// Never let upsertMessageTx overwrite existing live reactions even if
		// the caller classified this row as a fresh insert before tx began.
		copyMsg.Reactions = ""
	} else {
		if phMerged && phReactionServerTS > 0 && phReactionServerTS >= desktopServerTS {
			// Honor placeholder's newer live reaction state even when empty
			// (e.g. a live reaction was added and subsequently removed).
			copyMsg.Reactions = phReactions
		} else if strings.TrimSpace(desktopReactions) != "" {
			copyMsg.Reactions = effectiveDesktopReactions
		} else if phMerged && phReactions != "" {
			copyMsg.Reactions = phReactions
		}
	}
	if err := s.upsertMessageAndIndexTx(tx, &copyMsg); err != nil {
		return SignalDesktopUpsertResult{}, err
	}
	// Complete the missing-edit placeholder (merging edit times and relocating
	// reaction target rows from placeholderID -> copyMsg.MessageID) BEFORE
	// reconciling Desktop reactions so transferred placeholder targets are
	// reconciled on both fresh-insert and update paths.
	if phMerged {
		if err := s.finishPlaceholderCompletionTx(tx, placeholderID, copyMsg.MessageID, phEditTimes); err != nil {
			return SignalDesktopUpsertResult{}, err
		}
		// Re-filter after placeholder reaction target rows move onto copyMsg.MessageID.
		if strings.TrimSpace(desktopReactions) != "" {
			filteredDesktop, fErr := filterDesktopReactionsByNewerRecordsTx(
				tx, copyMsg.MessageID, copyMsg.ConversationID, copyMsg.TimestampMS, copyMsg.SenderNumber, copyMsg.SourceID,
				desktopReactions, desktopServerTS,
			)
			if fErr != nil {
				return SignalDesktopUpsertResult{}, fErr
			}
			if !existedInTx && !(phReactionServerTS > 0 && phReactionServerTS >= desktopServerTS) && filteredDesktop != effectiveDesktopReactions {
				if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, filteredDesktop, copyMsg.MessageID); err != nil {
					return SignalDesktopUpsertResult{}, err
				}
			}
			effectiveDesktopReactions = filteredDesktop
		}
	}
	if existedInTx {
		curReactions := exReactions
		curServerTS := exReactionServerTS
		if phMerged && phReactionServerTS > curServerTS {
			curServerTS = phReactionServerTS
			curReactions = phReactions
			if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_reaction_server_ts = ? WHERE message_id = ?`, curReactions, curServerTS, copyMsg.MessageID); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		} else if strings.TrimSpace(curReactions) == "" && curServerTS == 0 && phMerged && phReactions != "" {
			curReactions = phReactions
			if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, curReactions, copyMsg.MessageID); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
		if strings.TrimSpace(desktopReactions) != "" && desktopServerTS > curServerTS && desktopServerTS >= exDesktopReactionServerTS {
			if effectiveDesktopReactions != curReactions {
				if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_desktop_reaction_server_ts = MAX(signal_desktop_reaction_server_ts, ?) WHERE message_id = ?`, effectiveDesktopReactions, desktopServerTS, copyMsg.MessageID); err != nil {
					return SignalDesktopUpsertResult{}, err
				}
			} else if desktopServerTS > exDesktopReactionServerTS {
				if _, err := tx.Exec(`UPDATE messages SET signal_desktop_reaction_server_ts = MAX(signal_desktop_reaction_server_ts, ?) WHERE message_id = ?`, desktopServerTS, copyMsg.MessageID); err != nil {
					return SignalDesktopUpsertResult{}, err
				}
			}
			if err := reconcileDesktopReactionsTargetsTx(tx, copyMsg.MessageID, effectiveDesktopReactions, desktopServerTS); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
	} else {
		if phMerged && phReactionServerTS > 0 {
			if _, err := tx.Exec(`UPDATE messages SET signal_reaction_server_ts = MAX(signal_reaction_server_ts, ?) WHERE message_id = ?`, phReactionServerTS, copyMsg.MessageID); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
		if strings.TrimSpace(desktopReactions) != "" && (desktopServerTS > phReactionServerTS || (desktopServerTS == 0 && phReactionServerTS == 0)) {
			if desktopServerTS > 0 {
				if _, err := tx.Exec(`UPDATE messages SET signal_desktop_reaction_server_ts = MAX(signal_desktop_reaction_server_ts, ?) WHERE message_id = ?`, desktopServerTS, copyMsg.MessageID); err != nil {
					return SignalDesktopUpsertResult{}, err
				}
			}
			if err := reconcileDesktopReactionsTargetsTx(tx, copyMsg.MessageID, effectiveDesktopReactions, desktopServerTS); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
	}
	if isGenuine {
		if err := markSignalGenuineSendTx(tx, &copyMsg); err != nil {
			return SignalDesktopUpsertResult{}, err
		}
		if !copyMsg.IsFromMe && strings.TrimSpace(authorACI) != "" {
			if err := recordSignalMessageAuthorACITx(tx, &copyMsg, authorACI); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
	}
	// Preserve validated historical Desktop edit timestamps (both any prior
	// signal_desktop_edited watermark being superseded and the incoming
	// desktopEditTS, even when a live-edited row rejects Desktop's body) in
	// signal_desktop_edit_history without promoting the applied-content
	// watermark in signal_desktop_edited.
	if !strings.HasPrefix(strings.TrimSpace(copyMsg.SourceID), "received:") {
		if exDesktopEditTS > 0 {
			if _, err := tx.Exec(
				`INSERT OR IGNORE INTO signal_desktop_edit_history (message_id, edit_ts) VALUES (?, ?)`,
				copyMsg.MessageID, exDesktopEditTS,
			); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
		if desktopEditTS > 0 {
			if _, err := tx.Exec(
				`INSERT OR IGNORE INTO signal_desktop_edit_history (message_id, edit_ts) VALUES (?, ?)`,
				copyMsg.MessageID, desktopEditTS,
			); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
	}
	// Persist Desktop edit provenance and timestamp in signal_desktop_edited
	// only when Desktop's edit is actually represented on the row (never when
	// an already live-edited row rejected Desktop's body) so migration marks
	// the v2 row edited, startup dedupe ranks it accurately, and live
	// SignalMessagesEditedAt lookups remain unchanged.
	if !(existedInTx && exEdited) && !copyMsg.Edited &&
		(desktopEditTS > 0 || (existedInTx &&
			strings.TrimSpace(exBody) != "" && strings.TrimSpace(copyMsg.Body) != "" &&
			!isSignalPlaceholderBody(exBody) && strings.TrimSpace(exBody) != strings.TrimSpace(copyMsg.Body))) {
		if _, err := tx.Exec(`
			INSERT INTO signal_desktop_edited (message_id, edit_ts) VALUES (?, ?)
			ON CONFLICT(message_id) DO UPDATE SET edit_ts = MAX(signal_desktop_edited.edit_ts, excluded.edit_ts)`,
			copyMsg.MessageID, desktopEditTS,
		); err != nil {
			return SignalDesktopUpsertResult{}, err
		}
	}
	var clearedReplies []string
	if strings.HasPrefix(strings.TrimSpace(copyMsg.SourceID), "received:") {
		rows, err := tx.Query(
			`SELECT message_id FROM messages WHERE source_platform = 'signal' AND reply_to_id = ?`,
			copyMsg.MessageID,
		)
		if err != nil {
			return SignalDesktopUpsertResult{}, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return SignalDesktopUpsertResult{}, err
			}
			clearedReplies = append(clearedReplies, id)
		}
		if err := rows.Close(); err != nil {
			return SignalDesktopUpsertResult{}, err
		}
		if err := rows.Err(); err != nil {
			return SignalDesktopUpsertResult{}, err
		}
		if len(clearedReplies) > 0 {
			if _, err := tx.Exec(
				`UPDATE messages SET reply_to_id = '' WHERE source_platform = 'signal' AND reply_to_id = ?`,
				copyMsg.MessageID,
			); err != nil {
				return SignalDesktopUpsertResult{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return SignalDesktopUpsertResult{}, err
	}
	return SignalDesktopUpsertResult{
		FinalMessageID: copyMsg.MessageID,
		FinalSourceID:  copyMsg.SourceID,
		RelocatedTo:    relocatedTo,
		ClearedReplies: clearedReplies,
	}, nil
}

// RecordSignalDesktopSkippedDuplicateProvenance atomically revalidates a
// selected survivor's conversation, timestamp, direction, non-received status,
// sender compatibility, and non-conflicting durable ACI inside one transaction
// before recording explicitACI and/or desktopEditTS history. It returns
// matched=false if the survivor vanished or changed incompatibly so the caller
// can fall back to normal insertion instead of silently skipping the message.
func (s *Store) RecordSignalDesktopSkippedDuplicateProvenance(
	survivorID string,
	expectedConvID string,
	expectedTimestampMS int64,
	expectedIsFromMe bool,
	candidateSender string,
	allowedSenderAliases []string,
	explicitACI string,
	desktopEditTS int64,
) (bool, error) {
	survivorID = strings.TrimSpace(survivorID)
	expectedConvID = strings.TrimSpace(expectedConvID)
	normACI := strings.ToLower(strings.TrimSpace(explicitACI))
	if strings.HasPrefix(normACI, "+") {
		normACI = ""
	}
	if survivorID == "" || expectedConvID == "" || expectedTimestampMS <= 0 {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var (
		convID   string
		tsMS     int64
		isFromMe bool
		sender   string
		platform string
		sourceID string
	)
	if qErr := tx.QueryRow(`
		SELECT conversation_id, timestamp_ms, is_from_me, sender_number, source_platform, source_id
		FROM messages
		WHERE message_id = ?`,
		survivorID,
	).Scan(&convID, &tsMS, &isFromMe, &sender, &platform, &sourceID); errors.Is(qErr, sql.ErrNoRows) {
		return false, nil
	} else if qErr != nil {
		return false, qErr
	}
	if platform != "signal" ||
		strings.TrimSpace(convID) != expectedConvID ||
		tsMS != expectedTimestampMS ||
		isFromMe != expectedIsFromMe ||
		strings.HasPrefix(strings.TrimSpace(sourceID), "received:") {
		return false, nil
	}
	sender = strings.TrimSpace(sender)
	candSender := strings.TrimSpace(candidateSender)
	var storedACI string
	if !isFromMe {
		if aErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, survivorID).Scan(&storedACI); aErr != nil && !errors.Is(aErr, sql.ErrNoRows) {
			return false, aErr
		}
		storedACI = strings.ToLower(strings.TrimSpace(storedACI))
		if normACI != "" && storedACI != "" && storedACI != normACI {
			return false, nil
		}
	}
	if sender != "" && candSender != "" {
		if !signalSenderMatchesAliases(sender, candSender, allowedSenderAliases) {
			return false, nil
		}
	} else if sender == "" && candSender != "" {
		// Survivor has a blank sender while the duplicate has a known sender:
		// require independent affirmative provenance (durable ACI match for
		// incoming, or verified composite hash match for outgoing) rather than
		// attaching history to a blank-sender replacement.
		if !isFromMe {
			if normACI == "" || storedACI != normACI {
				return false, nil
			}
		} else {
			compositeOwned := false
			if raw, ok := strings.CutPrefix(survivorID, "signal:"); ok {
				if before, suffix, hasSep := strings.Cut(raw, ":"); hasSep && before != "" && suffix != "" && v2keys.IsSignalIncomingSourceID(suffix) {
					if fbTS, parseErr := strconv.ParseInt(before, 10, 64); parseErr == nil && fbTS > 0 && strconv.FormatInt(fbTS, 10) == before {
						if v2keys.SignalCompositeHashMatchesSeed(expectedConvID, candSender, fbTS, suffix) {
							compositeOwned = true
						} else {
							for _, al := range allowedSenderAliases {
								if a := strings.TrimSpace(al); a != "" && v2keys.SignalCompositeHashMatchesSeed(expectedConvID, a, fbTS, suffix) {
									compositeOwned = true
									break
								}
							}
						}
					}
				}
			}
			if !compositeOwned {
				return false, nil
			}
		}
	}
	if !isFromMe && normACI != "" {
		if _, err := tx.Exec(`
			INSERT OR IGNORE INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci)
			VALUES (?, ?, ?, ?)`,
			survivorID, convID, tsMS, normACI,
		); err != nil {
			return false, err
		}
	}
	if desktopEditTS > 0 {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO signal_desktop_edit_history (message_id, edit_ts) VALUES (?, ?)`,
			survivorID, desktopEditTS,
		); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RecordSignalDesktopEditHistory preserves a validated historical Signal
// Desktop edit timestamp for an existing non-received Signal message without
// promoting its applied-content watermark in signal_desktop_edited.
func (s *Store) RecordSignalDesktopEditHistory(messageID string, editTS int64) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" || editTS <= 0 {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT OR IGNORE INTO signal_desktop_edit_history (message_id, edit_ts)
		SELECT message_id, ?
		FROM messages
		WHERE message_id = ?
		  AND source_platform = 'signal'
		  AND source_id NOT LIKE 'received:%'`,
		editTS, messageID,
	)
	return err
}

// UpsertSignalEdit stores m, the result of an edit made at editedMS, and, if
// keepTime, remembers that time. If the message already has a later edit, an
// edit that arrives late doesn't replace its text, and only adds its time, so
// a later edit can still name it.
func (s *Store) UpsertSignalEdit(m *Message, editedMS int64, keepTime bool) error {
	return s.upsertSignalEditCore(m, editedMS, keepTime, false, "", nil)
}

// UpdateExistingSignalEdit applies an edit transactionally only when m.MessageID
// still exists in messages. If a concurrent placeholder completion deleted
// m.MessageID before this transaction began, it returns ErrMessageNotFound
// without recreating the deleted row.
func (s *Store) UpdateExistingSignalEdit(m *Message, editedMS int64, keepTime bool) error {
	return s.upsertSignalEditCore(m, editedMS, keepTime, true, "", nil)
}

// UpdateExistingSignalEditWithReplyAuth behaves like UpdateExistingSignalEdit
// while revalidating reply target author ownership inside the transaction.
func (s *Store) UpdateExistingSignalEditWithReplyAuth(m *Message, editedMS int64, keepTime bool, replyAuth *SignalReplyTargetAuth) error {
	return s.upsertSignalEditCore(m, editedMS, keepTime, true, "", replyAuth)
}

// UpdateExistingSignalEditWithAuthorAndReplyAuth behaves like
// UpdateExistingSignalEditWithReplyAuth while also revalidating durable
// signal_message_author_acis provenance for expectedAuthorACI inside the
// transaction.
func (s *Store) UpdateExistingSignalEditWithAuthorAndReplyAuth(m *Message, editedMS int64, keepTime bool, expectedAuthorACI string, replyAuth *SignalReplyTargetAuth) error {
	return s.upsertSignalEditCore(m, editedMS, keepTime, true, expectedAuthorACI, replyAuth)
}

// UpsertSignalMissingEditPlaceholder transactionally verifies that no
// non-placeholder original message already arrived in placeholder.ConversationID
// at placeholder.TimestampMS (or carrying that edit time) for a compatible
// sender before inserting or updating the placeholder. When an original already
// exists inside the transaction, it returns that original's message ID without
// inserting the placeholder so the caller can re-apply the edit to the original.
func (s *Store) UpsertSignalMissingEditPlaceholder(placeholder *Message, editedMS int64, keepTime bool, senderAliases []string) (string, error) {
	return s.UpsertSignalMissingEditPlaceholderWithReplyAuth(placeholder, editedMS, keepTime, senderAliases, nil)
}

// UpsertSignalMissingEditPlaceholderWithReplyAuth behaves like
// UpsertSignalMissingEditPlaceholder while revalidating reply target author
// ownership inside the transaction.
func (s *Store) UpsertSignalMissingEditPlaceholderWithReplyAuth(placeholder *Message, editedMS int64, keepTime bool, senderAliases []string, replyAuth *SignalReplyTargetAuth) (string, error) {
	return s.UpsertSignalMissingEditPlaceholderWithAuthorAndReplyAuth(placeholder, editedMS, keepTime, senderAliases, "", replyAuth)
}

// UpsertSignalMissingEditPlaceholderWithAuthorAndReplyAuth behaves like
// UpsertSignalMissingEditPlaceholderWithReplyAuth while persisting and
// validating explicit authorACI provenance on incoming missing-edit
// placeholders.
func (s *Store) UpsertSignalMissingEditPlaceholderWithAuthorAndReplyAuth(placeholder *Message, editedMS int64, keepTime bool, senderAliases []string, authorACI string, replyAuth *SignalReplyTargetAuth) (string, error) {
	normAuthorACI := strings.ToLower(strings.TrimSpace(authorACI))
	if strings.HasPrefix(normAuthorACI, "+") {
		normAuthorACI = ""
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if placeholder != nil && placeholder.TimestampMS > 0 && strings.TrimSpace(placeholder.ConversationID) != "" {
		editToken := formatSignalEditTimes([]int64{placeholder.TimestampMS})
		tsStr := strconv.FormatInt(placeholder.TimestampMS, 10)
		exactNumID := "signal:" + tsStr
		compPrefix := "signal:" + tsStr + ":%"
		checkCandidate := func(candID, candSender, candSource, candEditTimes string, candIsFromMe, candDesktopEditedAt bool) bool {
			if candIsFromMe != placeholder.IsFromMe {
				return false
			}
			if strings.HasPrefix(strings.TrimSpace(candSource), "received:") {
				return false
			}
			matchesEditTime := (candEditTimes != "" && strings.Contains(candEditTimes, editToken)) || candDesktopEditedAt
			if !matchesEditTime {
				if raw, ok := strings.CutPrefix(strings.TrimSpace(candID), "signal:"); ok && raw != "" {
					tsPart := raw
					if before, _, hasSep := strings.Cut(raw, ":"); hasSep {
						tsPart = before
					}
					if parsed, pErr := strconv.ParseInt(tsPart, 10, 64); pErr == nil && parsed > 0 && strconv.FormatInt(parsed, 10) == tsPart && parsed != placeholder.TimestampMS {
						return false
					}
				}
			}
			candSender = strings.TrimSpace(candSender)
			if normAuthorACI != "" && !candIsFromMe {
				var storedACI string
				aciErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, candID).Scan(&storedACI)
				if aciErr == nil && strings.TrimSpace(storedACI) != "" {
					return strings.EqualFold(strings.TrimSpace(storedACI), normAuthorACI)
				}
				if candSender != "" && !strings.HasPrefix(candSender, "+") {
					return strings.EqualFold(candSender, normAuthorACI)
				}
				return false
			}
			if candSender == "" {
				if !candIsFromMe {
					return false
				}
				if raw, ok := strings.CutPrefix(strings.TrimSpace(candID), "signal:"); ok {
					if before, suffix, hasSep := strings.Cut(raw, ":"); hasSep && before != "" && suffix != "" && v2keys.IsSignalIncomingSourceID(suffix) {
						if fbTS, parseErr := strconv.ParseInt(before, 10, 64); parseErr == nil && fbTS > 0 && strconv.FormatInt(fbTS, 10) == before {
							if s := strings.TrimSpace(placeholder.SenderNumber); s != "" &&
								v2keys.SignalCompositeHashMatchesSeed(placeholder.ConversationID, s, fbTS, suffix) {
								return true
							}
							for _, alias := range senderAliases {
								if a := strings.TrimSpace(alias); a != "" &&
									v2keys.SignalCompositeHashMatchesSeed(placeholder.ConversationID, a, fbTS, suffix) {
									return true
								}
							}
							return false
						}
					}
				}
				return candID == exactNumID || matchesEditTime
			}
			return signalSenderMatchesAliases(candSender, placeholder.SenderNumber, senderAliases)
		}
		rows, err := tx.Query(`
			SELECT message_id, sender_number, source_id, signal_edit_times, is_from_me,
				(EXISTS (SELECT 1 FROM signal_desktop_edited AS de WHERE de.message_id = messages.message_id AND de.edit_ts = ?)
				 OR EXISTS (SELECT 1 FROM signal_desktop_edit_history AS dh WHERE dh.message_id = messages.message_id AND dh.edit_ts = ?))
			FROM messages
			WHERE conversation_id = ?
				AND source_platform = 'signal'
				AND message_id NOT LIKE 'signal:missing-edit:%'
				AND (timestamp_ms = ?
					OR message_id = ?
					OR message_id LIKE ?
					OR (signal_edit_times != '' AND instr(signal_edit_times, ?) > 0)
					OR EXISTS (SELECT 1 FROM signal_desktop_edited AS de WHERE de.message_id = messages.message_id AND de.edit_ts = ?)
					OR EXISTS (SELECT 1 FROM signal_desktop_edit_history AS dh WHERE dh.message_id = messages.message_id AND dh.edit_ts = ?))
			ORDER BY message_id ASC`,
			placeholder.TimestampMS, placeholder.TimestampMS,
			placeholder.ConversationID, placeholder.TimestampMS, exactNumID, compPrefix, editToken,
			placeholder.TimestampMS, placeholder.TimestampMS,
		)
		if err != nil {
			return "", err
		}
		type candRow struct {
			id, sender, source, editTimes string
			isFromMe                      bool
			desktopEditedAt               bool
		}
		var candRows []candRow
		for rows.Next() {
			var r candRow
			if err := rows.Scan(&r.id, &r.sender, &r.source, &r.editTimes, &r.isFromMe, &r.desktopEditedAt); err != nil {
				rows.Close()
				return "", err
			}
			candRows = append(candRows, r)
		}
		if err := rows.Close(); err != nil {
			return "", err
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		var existingID string
		matchCount := 0
		for _, r := range candRows {
			if checkCandidate(r.id, r.sender, r.source, r.editTimes, r.isFromMe, r.desktopEditedAt) {
				existingID = r.id
				matchCount++
				if matchCount > 1 {
					break
				}
			}
		}
		if matchCount == 1 {
			return existingID, nil
		}
	}
	var stored, exBody, exMediaID string
	var exEdited bool
	exPlaceholderExists := false
	if err := tx.QueryRow(`SELECT signal_edit_times, edited, body, media_id FROM messages WHERE message_id = ?`, placeholder.MessageID).Scan(&stored, &exEdited, &exBody, &exMediaID); err == nil {
		exPlaceholderExists = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	times := parseSignalEditTimes(stored)
	allowPlaceholderWrite := !exPlaceholderExists ||
		(len(times) == 0 && (!exEdited || editedMS > 0)) ||
		(editedMS > 0 && len(times) > 0 && editedMS > times[0]) ||
		(editedMS > 0 && len(times) > 0 && editedMS == times[0] &&
			placeholder.Body == exBody && (exMediaID == "" || placeholder.MediaID == "" || placeholder.MediaID == exMediaID))
	if allowPlaceholderWrite {
		copyMsg := *placeholder
		if copyMsg.ReplyToID != "" {
			validReply, err := validateSignalReplyTargetForAuthorTx(tx, copyMsg.ConversationID, copyMsg.MessageID, copyMsg.ReplyToID, replyAuth)
			if err != nil {
				return "", err
			}
			copyMsg.ReplyToID = validReply
		}
		if err := s.upsertMessageAndIndexTx(tx, &copyMsg); err != nil {
			return "", err
		}
		if copyMsg.ReplyToID == "" {
			if err := pruneInvalidSignalReplyTx(tx, copyMsg.ConversationID, copyMsg.MessageID); err != nil {
				return "", err
			}
		}
	}
	if normAuthorACI != "" && placeholder != nil && !placeholder.IsFromMe && placeholder.TimestampMS > 0 {
		if _, err := tx.Exec(`
			INSERT OR IGNORE INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci)
			VALUES (?, ?, ?, ?)`,
			placeholder.MessageID, placeholder.ConversationID, placeholder.TimestampMS, normAuthorACI,
		); err != nil {
			return "", err
		}
	}
	if keepTime {
		if err := addSignalEditTime(tx, placeholder.MessageID, editedMS); err != nil {
			return "", err
		}
	}
	return "", tx.Commit()
}

func (s *Store) upsertSignalEditCore(m *Message, editedMS int64, keepTime, requireExisting bool, expectedAuthorACI string, replyAuth *SignalReplyTargetAuth) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stored, exConv, exSender, exSourceID, exBody, exMediaID string
	var exIsFromMe, exEdited bool
	err = tx.QueryRow(`SELECT signal_edit_times, conversation_id, sender_number, is_from_me, source_id, edited, body, media_id FROM messages WHERE message_id = ?`, m.MessageID).
		Scan(&stored, &exConv, &exSender, &exIsFromMe, &exSourceID, &exEdited, &exBody, &exMediaID)
	if errors.Is(err, sql.ErrNoRows) {
		if requireExisting {
			return ErrMessageNotFound
		}
	} else if err != nil {
		return err
	} else if requireExisting {
		// Revalidate that the existing target was not concurrently reclassified
		// as received-only or reassigned to another conversation/direction/sender
		// or another author ACI in signal_message_author_acis.
		if strings.HasPrefix(strings.TrimSpace(exSourceID), "received:") ||
			exConv != m.ConversationID ||
			exIsFromMe != m.IsFromMe ||
			!strings.EqualFold(strings.TrimSpace(exSender), strings.TrimSpace(m.SenderNumber)) {
			return ErrMessageNotFound
		}
		if expectedACI := strings.ToLower(strings.TrimSpace(expectedAuthorACI)); expectedACI != "" && !strings.HasPrefix(expectedACI, "+") {
			var storedACI string
			aciErr := tx.QueryRow(`SELECT author_aci FROM signal_message_author_acis WHERE message_id = ?`, m.MessageID).Scan(&storedACI)
			if aciErr != nil && !errors.Is(aciErr, sql.ErrNoRows) {
				return aciErr
			}
			storedACI = strings.ToLower(strings.TrimSpace(storedACI))
			if storedACI != "" {
				if !strings.EqualFold(storedACI, expectedACI) {
					return ErrMessageNotFound
				}
			} else if !strings.EqualFold(strings.TrimSpace(exSender), expectedACI) {
				// Phone-keyed target expected to belong to expectedACI lost its
				// durable ACI provenance concurrently; abort mutation.
				return ErrMessageNotFound
			}
		}
	}
	var exDesktopEditTS int64
	if !exEdited {
		if deErr := tx.QueryRow(`SELECT edit_ts FROM signal_desktop_edited WHERE message_id = ?`, m.MessageID).Scan(&exDesktopEditTS); deErr != nil && !errors.Is(deErr, sql.ErrNoRows) {
			return deErr
		}
	}
	var maxExistingEditTS int64
	if times := parseSignalEditTimes(stored); len(times) > 0 {
		maxExistingEditTS = times[0]
	}
	if exDesktopEditTS > maxExistingEditTS {
		maxExistingEditTS = exDesktopEditTS
	}
	// Monotonic guard: once a dated edit watermark exists (or the row is
	// already marked edited), require a strictly newer edit timestamp to replace
	// body or media content. Equal-timestamp replays may enrich missing metadata
	// (such as reply_to_id or missing media on an identical body) without
	// overwriting conflicting body or attachment content.
	allowContentReplace := (maxExistingEditTS == 0 && (!exEdited || editedMS > 0)) ||
		(editedMS > 0 && maxExistingEditTS > 0 && editedMS > maxExistingEditTS)
	allowEqualEnrich := !allowContentReplace && editedMS > 0 && maxExistingEditTS == editedMS
	if allowContentReplace || allowEqualEnrich {
		copyMsg := *m
		if copyMsg.ReplyToID != "" {
			validReply, err := validateSignalReplyTargetForAuthorTx(tx, copyMsg.ConversationID, copyMsg.MessageID, copyMsg.ReplyToID, replyAuth)
			if err != nil {
				return err
			}
			copyMsg.ReplyToID = validReply
		}
		if allowEqualEnrich {
			// Equal-timestamp replay: preserve existing body and existing media
			// on conflict; allow filling empty reply_to_id or missing media on
			// an identical body.
			enrichMedia := copyMsg.Body == exBody && strings.TrimSpace(exMediaID) == "" && strings.TrimSpace(copyMsg.MediaID) != ""
			if err := s.withSearchIndexSyncTx(tx, copyMsg.MessageID, func(bool) (bool, error) {
				_, uErr := tx.Exec(`
					UPDATE messages
					SET edited = CASE WHEN ? != 0 THEN 1 ELSE edited END,
						reply_to_id = CASE WHEN ? != '' AND (reply_to_id IS NULL OR trim(reply_to_id) = '') THEN ? ELSE reply_to_id END,
						media_id = CASE WHEN ? != 0 THEN ? ELSE media_id END,
						mime_type = CASE WHEN ? != 0 THEN ? ELSE mime_type END
					WHERE message_id = ?`,
					copyMsg.Edited,
					copyMsg.ReplyToID, copyMsg.ReplyToID,
					enrichMedia, copyMsg.MediaID,
					enrichMedia, copyMsg.MimeType,
					copyMsg.MessageID,
				)
				return uErr == nil, uErr
			}); err != nil {
				return err
			}
		} else if requireExisting {
			// Update only edit-owned columns so concurrent metadata (source_id,
			// reactions, signal_reaction_server_ts, transcript) cannot be
			// overwritten by a stale target snapshot.
			if err := s.withSearchIndexSyncTx(tx, copyMsg.MessageID, func(bool) (bool, error) {
				_, uErr := tx.Exec(`
					UPDATE messages
					SET body = CASE WHEN ? != '' THEN ? ELSE body END,
						edited = CASE WHEN ? != 0 THEN 1 ELSE edited END,
						mentions_me = ?,
						reply_to_id = CASE WHEN ? != '' THEN ? ELSE reply_to_id END,
						media_id = CASE WHEN ? != '' THEN ? ELSE media_id END,
						mime_type = CASE WHEN ? != '' THEN ? ELSE mime_type END
					WHERE message_id = ?`,
					copyMsg.Body, copyMsg.Body,
					copyMsg.Edited,
					copyMsg.MentionsMe,
					copyMsg.ReplyToID, copyMsg.ReplyToID,
					copyMsg.MediaID, copyMsg.MediaID,
					copyMsg.MimeType, copyMsg.MimeType,
					copyMsg.MessageID,
				)
				return uErr == nil, uErr
			}); err != nil {
				return err
			}
		} else {
			if err := s.upsertMessageAndIndexTx(tx, &copyMsg); err != nil {
				return err
			}
		}
		if copyMsg.ReplyToID == "" {
			if err := pruneInvalidSignalReplyTx(tx, copyMsg.ConversationID, copyMsg.MessageID); err != nil {
				return err
			}
		}
		if err := markSignalGenuineSendTx(tx, &copyMsg); err != nil {
			return err
		}
	}
	if keepTime {
		if err := addSignalEditTime(tx, m.MessageID, editedMS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddSignalEditTime remembers that a stored message was edited at editedMS.
func (s *Store) AddSignalEditTime(messageID string, editedMS int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := addSignalEditTime(tx, messageID, editedMS); err != nil {
		return err
	}
	return tx.Commit()
}

// CompleteSignalMissingEditPlaceholder atomically transfers any edit timestamps
// recorded on placeholderID onto targetID and deletes placeholderID in the same
// SQLite transaction. Requires targetID to exist; otherwise returns an error
// and preserves placeholderID so edit history is never lost.
func (s *Store) CompleteSignalMissingEditPlaceholder(placeholderID, targetID string) error {
	placeholderID = strings.TrimSpace(placeholderID)
	targetID = strings.TrimSpace(targetID)
	if placeholderID == "" || targetID == "" || placeholderID == targetID {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var toStored string
	if err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, targetID).Scan(&toStored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMessageNotFound
		}
		return err
	}
	var fromStored string
	if err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, placeholderID).Scan(&fromStored); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if fromTimes := parseSignalEditTimes(fromStored); len(fromTimes) > 0 {
		combined := append(parseSignalEditTimes(toStored), fromTimes...)
		if _, err := tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`, formatSignalEditTimes(combined), targetID); err != nil {
			return err
		}
	}
	if _, err := s.deleteMessages(tx, `message_id = ?`, placeholderID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkSignalGenuineSend durably records that messageID originated from a row
// with a genuine sent timestamp so later partial Desktop rescans do not
// reclassify it in place as a received-only collision.
func (s *Store) MarkSignalGenuineSend(messageID string) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO signal_genuine_sends (message_id) VALUES (?)`, messageID)
	return err
}

// IsSignalGenuineSend reports whether messageID was durably recorded as a
// genuine sent-timestamp Signal message.
func (s *Store) IsSignalGenuineSend(messageID string) (bool, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false, nil
	}
	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM signal_genuine_sends WHERE message_id = ?`, messageID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// UpdateSignalMessageReactionsAndRedirect atomically applies a reaction update
// on messageID and updates the durable nearby reaction redirect row in the same
// SQLite transaction. When recordNearby is true, INSERT OR IGNORE preserves an
// existing redirect so replayed adds after a nearer message arrives never
// overwrite the original target association.
func (s *Store) UpdateSignalMessageReactionsAndRedirect(
	messageID string,
	serverTS int64,
	redirectConv string,
	targetTS int64,
	targetAuthor string,
	actorID string,
	emoji string,
	recordNearby bool,
	clearRedirect bool,
	isExactMatch bool,
	change func(stored string) (string, bool, error),
	removePrevious func(stored, prevEmoji string) (string, bool, error),
) (bool, error) {
	return s.updateSignalMessageReactionsAndRedirect(
		messageID, false, false, "",
		serverTS, redirectConv, targetTS, targetAuthor, actorID, emoji,
		recordNearby, clearRedirect, isExactMatch, change, removePrevious,
	)
}

// UpdateSignalMessageReactionsAndRedirectForTarget behaves like
// UpdateSignalMessageReactionsAndRedirect while also revalidating inside the
// transaction that messageID (when not redirected to a previously recorded row)
// still carries expectedIsFromMe and expectedSender, preventing same-conversation
// numeric-row reassignment across accounts.
func (s *Store) UpdateSignalMessageReactionsAndRedirectForTarget(
	messageID string,
	expectedIsFromMe bool,
	expectedSender string,
	serverTS int64,
	redirectConv string,
	targetTS int64,
	targetAuthor string,
	actorID string,
	emoji string,
	recordNearby bool,
	clearRedirect bool,
	isExactMatch bool,
	change func(stored string) (string, bool, error),
	removePrevious func(stored, prevEmoji string) (string, bool, error),
) (bool, error) {
	return s.updateSignalMessageReactionsAndRedirect(
		messageID, true, expectedIsFromMe, expectedSender,
		serverTS, redirectConv, targetTS, targetAuthor, actorID, emoji,
		recordNearby, clearRedirect, isExactMatch, change, removePrevious,
	)
}

func (s *Store) updateSignalMessageReactionsAndRedirect(
	messageID string,
	checkOwner bool,
	expectedIsFromMe bool,
	expectedSender string,
	serverTS int64,
	redirectConv string,
	targetTS int64,
	targetAuthor string,
	actorID string,
	emoji string,
	recordNearby bool,
	clearRedirect bool,
	isExactMatch bool,
	change func(stored string) (string, bool, error),
	removePrevious func(stored, prevEmoji string) (string, bool, error),
) (bool, error) {
	origMessageID := messageID
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Reject stale replayed events (nearby adds, exact-target transitions, and
	// out-of-order removals) against an existing or retired per-actor record so
	// an older event cannot reactivate removed=0, re-plant a removed reaction,
	// or overwrite a newer reaction. Also resolve any recorded redirect target
	// inside the transaction for both nearby adds AND direct removals so a
	// concurrent redirect write never splits or strands reactions.
	matchedPrevEmoji := ""
	matchedPrevRecord := false
	if targetTS != 0 {
		var prevMsgID, prevEmoji string
		var prevRemoved int
		var prevLastTS int64
		rErr := tx.QueryRow(`
			SELECT message_id, emoji, removed, last_server_ts FROM signal_nearby_reaction_targets
			WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
			redirectConv, targetTS, targetAuthor, actorID,
		).Scan(&prevMsgID, &prevEmoji, &prevRemoved, &prevLastTS)
		if rErr != nil && !errors.Is(rErr, sql.ErrNoRows) {
			return false, rErr
		}
		if rErr == nil {
			if recordNearby || clearRedirect {
				if prevRemoved != 0 && (serverTS <= 0 || (prevLastTS > 0 && serverTS <= prevLastTS)) {
					return false, nil
				}
				if prevRemoved == 0 && prevLastTS > 0 && serverTS > 0 && serverTS < prevLastTS {
					return false, nil
				}
				if recordNearby && strings.TrimSpace(prevMsgID) != "" {
					messageID = strings.TrimSpace(prevMsgID)
				}
			} else {
				// Direct removal path: if a concurrent add recorded a redirect
				// after the caller's initial lookup, resolve it transactionally.
				if prevRemoved != 0 {
					if serverTS > prevLastTS {
						if _, err := tx.Exec(`
							UPDATE signal_nearby_reaction_targets
							SET last_server_ts = MAX(last_server_ts, ?)
							WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
							serverTS, redirectConv, targetTS, targetAuthor, actorID,
						); err != nil {
							return false, err
						}
						if err := tx.Commit(); err != nil {
							return false, err
						}
					}
					return false, nil
				}
				if prevLastTS > 0 && serverTS > 0 && serverTS < prevLastTS {
					return false, nil
				}
				if strings.TrimSpace(prevMsgID) != "" {
					if reqEmoji := strings.TrimSpace(emoji); reqEmoji != "" && strings.TrimSpace(prevEmoji) != "" && reqEmoji != strings.TrimSpace(prevEmoji) {
						return false, nil
					}
					messageID = strings.TrimSpace(prevMsgID)
					matchedPrevEmoji = prevEmoji
					matchedPrevRecord = true
				}
			}
		}
	}

	var stored, msgConv, msgPlatform, msgSender string
	var msgTS, storedServerTS int64
	var msgIsFromMe bool
	err = tx.QueryRow(`SELECT reactions, signal_reaction_server_ts, conversation_id, source_platform, timestamp_ms, sender_number, is_from_me FROM messages WHERE message_id = ?`, messageID).
		Scan(&stored, &storedServerTS, &msgConv, &msgPlatform, &msgTS, &msgSender, &msgIsFromMe)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(redirectConv) != "" && (msgConv != redirectConv || msgPlatform != "signal") {
		// Target message was concurrently reassigned to another conversation or
		// platform; fail closed instead of updating a foreign row.
		return false, nil
	}
	if checkOwner && messageID == origMessageID {
		if msgIsFromMe != expectedIsFromMe || !strings.EqualFold(strings.TrimSpace(msgSender), strings.TrimSpace(expectedSender)) {
			// Target message was concurrently replaced in the same conversation
			// with incompatible direction or sender ownership; fail closed.
			return false, nil
		}
	} else if checkOwner && messageID != origMessageID && strings.TrimSpace(targetAuthor) != "" && strings.TrimSpace(msgSender) != "" {
		compatible, cErr := signalReactionAuthorCompatibleTx(tx, targetAuthor, msgSender)
		if cErr != nil {
			return false, cErr
		}
		if !compatible {
			return false, nil
		}
	}
	// If a guessed nearby reaction is about to overwrite a Desktop-only (or
	// pre-existing) exact reaction on messageID that has no durable ownership
	// row yet, record that exact baseline before mutating messages.reactions so
	// removing or relocating the guessed reaction later restores it cleanly.
	// Check ALL active rows (including the current redirect) so replaying or
	// updating an existing guessed redirect never synthesizes a false exact row.
	if recordNearby && targetTS != 0 {
		if prevDirectEmoji := signalStoredReactionActorEmoji(stored, actorID); prevDirectEmoji != "" {
			var existingActive int
			if cErr := tx.QueryRow(`
				SELECT COUNT(*) FROM signal_nearby_reaction_targets
				WHERE message_id = ? AND actor_id = ? AND removed = 0`,
				messageID, actorID,
			).Scan(&existingActive); cErr != nil {
				return false, cErr
			}
			if existingActive == 0 {
				msgSendTS := msgTS
				if authTS, ok := signalAuthoritativeSendTSFromID(messageID); ok && authTS > 0 {
					msgSendTS = authTS
				}
				msgAuthor := strings.ToLower(strings.TrimSpace(msgSender))
				if msgSendTS > 0 && !(msgConv == redirectConv && msgSendTS == targetTS && msgAuthor == targetAuthor) {
					if _, err := tx.Exec(`
						INSERT OR IGNORE INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
						VALUES (?, ?, ?, ?, ?, ?, 0, ?, 1)`,
						msgConv, msgSendTS, msgAuthor, actorID, messageID, prevDirectEmoji, storedServerTS,
					); err != nil {
						return false, err
					}
				}
			}
		}
	}

	// An unrecorded nearby removal-before-add (no prior redirect for targetTS)
	// must never erase an independent Desktop/live reaction already on messageID:
	// record the guessed removal tombstone (is_exact=0) without mutating stored.
	if !recordNearby && !clearRedirect && !isExactMatch && !matchedPrevRecord {
		if targetTS != 0 && serverTS > 0 {
			if _, err := tx.Exec(`
				INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
				VALUES (?, ?, ?, ?, ?, ?, 1, ?, 0)
				ON CONFLICT(conversation_id, target_timestamp, target_author, actor_id)
				DO UPDATE SET
					message_id = excluded.message_id,
					emoji = excluded.emoji,
					removed = 1,
					last_server_ts = MAX(signal_nearby_reaction_targets.last_server_ts, excluded.last_server_ts)`,
				redirectConv, targetTS, targetAuthor, actorID, messageID, strings.TrimSpace(emoji), serverTS,
			); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}

	reactions, changed, err := change(stored)
	if err != nil {
		return false, err
	}
	// Shared removal restoration path: if a direct removal matched a concurrent
	// redirect (or removed an exact reaction while another active record exists),
	// restore any surviving active reaction on messageID instead of dropping it.
	if !recordNearby && !clearRedirect && targetTS != 0 && changed {
		removedEmoji := matchedPrevEmoji
		if strings.TrimSpace(removedEmoji) == "" {
			removedEmoji = emoji
		}
		reactions, changed, err = applySurvivingReactionRestoreTx(
			tx, messageID, redirectConv, targetTS, targetAuthor, actorID, removedEmoji, stored, reactions, changed,
		)
		if err != nil {
			return false, err
		}
	}
	nextServerTS := storedServerTS
	if serverTS > nextServerTS {
		nextServerTS = serverTS
	}
	if changed {
		if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_reaction_server_ts = ? WHERE message_id = ?`, reactions, nextServerTS, messageID); err != nil {
			return false, err
		}
	} else if nextServerTS > storedServerTS {
		if _, err := tx.Exec(`UPDATE messages SET signal_reaction_server_ts = ? WHERE message_id = ?`, nextServerTS, messageID); err != nil {
			return false, err
		}
	}
	if targetTS != 0 {
		if recordNearby && changed {
			if _, err := tx.Exec(`
				INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
				VALUES (?, ?, ?, ?, ?, ?, 0, ?, 0)
				ON CONFLICT(conversation_id, target_timestamp, target_author, actor_id)
				DO UPDATE SET
					emoji = excluded.emoji,
					removed = 0,
					last_server_ts = MAX(signal_nearby_reaction_targets.last_server_ts, excluded.last_server_ts)
				WHERE signal_nearby_reaction_targets.message_id = excluded.message_id`,
				redirectConv, targetTS, targetAuthor, actorID, messageID, strings.TrimSpace(emoji), serverTS,
			); err != nil {
				return false, err
			}
		} else if clearRedirect {
			var prevID, prevEmoji string
			var prevRemoved int
			prevErr := tx.QueryRow(`
				SELECT message_id, emoji, removed FROM signal_nearby_reaction_targets
				WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
				redirectConv, targetTS, targetAuthor, actorID,
			).Scan(&prevID, &prevEmoji, &prevRemoved)
			if prevErr != nil && !errors.Is(prevErr, sql.ErrNoRows) {
				return false, prevErr
			}
			if prevErr == nil && prevRemoved == 0 && prevID != "" && prevID != messageID && removePrevious != nil {
				var prevStored string
				if err := tx.QueryRow(`SELECT reactions FROM messages WHERE message_id = ?`, prevID).Scan(&prevStored); err == nil {
					nextPrev, prevChanged, err := removePrevious(prevStored, prevEmoji)
					if err != nil {
						return false, err
					}
					if prevChanged {
						nextPrev, prevChanged, err = applySurvivingReactionRestoreTx(
							tx, prevID, redirectConv, targetTS, targetAuthor, actorID, prevEmoji, prevStored, nextPrev, prevChanged,
						)
						if err != nil {
							return false, err
						}
					}
					if prevChanged {
						if _, err := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, nextPrev, prevID); err != nil {
							return false, err
						}
						changed = true
					}
				} else if !errors.Is(err, sql.ErrNoRows) {
					return false, err
				}
			}
			// Retain per-actor ordering state pointing at the exact message so
			// later stale replays (e.g. an older nearby add from before this
			// exact replacement) cannot overwrite the newer exact reaction.
			if prevErr == nil || serverTS > 0 {
				if _, err := tx.Exec(`
					INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
					VALUES (?, ?, ?, ?, ?, ?, 0, ?, 1)
					ON CONFLICT(conversation_id, target_timestamp, target_author, actor_id)
					DO UPDATE SET
						message_id = excluded.message_id,
						emoji = excluded.emoji,
						removed = 0,
						is_exact = 1,
						last_server_ts = MAX(signal_nearby_reaction_targets.last_server_ts, excluded.last_server_ts)`,
					redirectConv, targetTS, targetAuthor, actorID, messageID, strings.TrimSpace(emoji), serverTS,
				); err != nil {
					return false, err
				}
			}
		} else if matchedPrevRecord || (serverTS > 0 && (changed || !signalStoredReactionsContainActor(stored, actorID))) {
			// Direct removal (or concurrent-redirect removal): persist a
			// per-actor removal tombstone preserving exact vs guessed provenance
			// so a nearby removal-before-add is never mistaken for exact.
			exactFlag := 0
			if isExactMatch {
				exactFlag = 1
			}
			if _, err := tx.Exec(`
				INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
				VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?)
				ON CONFLICT(conversation_id, target_timestamp, target_author, actor_id)
				DO UPDATE SET
					message_id = excluded.message_id,
					emoji = excluded.emoji,
					removed = 1,
					last_server_ts = MAX(signal_nearby_reaction_targets.last_server_ts, excluded.last_server_ts)`,
				redirectConv, targetTS, targetAuthor, actorID, messageID, strings.TrimSpace(emoji), serverTS, exactFlag,
			); err != nil {
				return false, err
			}
			if isExactMatch && changed {
				// Also retire any synthetic Desktop baseline exact row for the
				// same (message_id, target_timestamp, actor_id) whose stored
				// author spelling differed from targetAuthor.
				if _, err := tx.Exec(`
					UPDATE signal_nearby_reaction_targets
					SET removed = 1, last_server_ts = MAX(last_server_ts, ?)
					WHERE message_id = ? AND actor_id = ? AND target_timestamp = ? AND is_exact = 1 AND removed = 0`,
					serverTS, messageID, actorID, targetTS,
				); err != nil {
					return false, err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed, nil
}

// RemoveSignalNearbyReactionTarget atomically removes a previously guessed
// nearby reaction from its recorded target and marks the redirect row removed=1
// so a subsequent duplicate removal never erases an independent reaction on
// that row and never falls through to a nearer message.
func (s *Store) RemoveSignalNearbyReactionTarget(
	conversationID string,
	targetTS int64,
	targetAuthor string,
	actorID string,
	serverTS int64,
	remove func(stored, prevEmoji string) (next string, changed bool, matched bool, err error),
) (handled bool, changed bool, err error) {
	if targetTS == 0 {
		return false, false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()

	var messageID, prevEmoji string
	var removed int
	var prevLastTS int64
	qErr := tx.QueryRow(`
		SELECT message_id, emoji, removed, last_server_ts FROM signal_nearby_reaction_targets
		WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
		conversationID, targetTS, targetAuthor, actorID,
	).Scan(&messageID, &prevEmoji, &removed, &prevLastTS)
	if errors.Is(qErr, sql.ErrNoRows) {
		return false, false, nil
	}
	if qErr != nil {
		return false, false, qErr
	}
	if removed != 0 || strings.TrimSpace(messageID) == "" {
		// Advance the tombstone timestamp when a newer removal arrives on an
		// already-retired record without touching messages.reactions.
		if removed != 0 && serverTS > prevLastTS {
			if _, err := tx.Exec(`
				UPDATE signal_nearby_reaction_targets
				SET last_server_ts = MAX(last_server_ts, ?)
				WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
				serverTS, conversationID, targetTS, targetAuthor, actorID,
			); err != nil {
				return false, false, err
			}
			if err := tx.Commit(); err != nil {
				return false, false, err
			}
		}
		return true, false, nil
	}
	if prevLastTS > 0 && serverTS > 0 && serverTS < prevLastTS {
		return true, false, nil
	}
	var stored string
	var storedServerTS int64
	mErr := tx.QueryRow(`SELECT reactions, signal_reaction_server_ts FROM messages WHERE message_id = ?`, messageID).Scan(&stored, &storedServerTS)
	if errors.Is(mErr, sql.ErrNoRows) {
		if _, err := tx.Exec(`
			UPDATE signal_nearby_reaction_targets
			SET removed = 1, last_server_ts = MAX(last_server_ts, ?)
			WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
			serverTS, conversationID, targetTS, targetAuthor, actorID,
		); err != nil {
			return true, false, err
		}
		return true, false, tx.Commit()
	}
	if mErr != nil {
		return false, false, mErr
	}
	// Validate the requested removal before retiring the record so a mismatched
	// emoji removal never silently retires an active redirect.
	nextReactions, didChange, matched, err := remove(stored, prevEmoji)
	if err != nil {
		return false, false, err
	}
	if !didChange && !matched {
		return true, false, nil
	}
	nextReactions, didChange, err = applySurvivingReactionRestoreTx(
		tx, messageID, conversationID, targetTS, targetAuthor, actorID, prevEmoji, stored, nextReactions, didChange,
	)
	if err != nil {
		return false, false, err
	}
	nextServerTS := storedServerTS
	if serverTS > nextServerTS {
		nextServerTS = serverTS
	}
	if didChange {
		if _, err := tx.Exec(`UPDATE messages SET reactions = ?, signal_reaction_server_ts = ? WHERE message_id = ?`, nextReactions, nextServerTS, messageID); err != nil {
			return false, false, err
		}
	} else if nextServerTS > storedServerTS {
		if _, err := tx.Exec(`UPDATE messages SET signal_reaction_server_ts = ? WHERE message_id = ?`, nextServerTS, messageID); err != nil {
			return false, false, err
		}
	}
	// Retire the redirect whenever the removal matches the guessed reaction
	// (even if the emoji was already absent) so a duplicate removal can never
	// erase a later independent reaction with the same emoji on that row.
	if _, err := tx.Exec(`
		UPDATE signal_nearby_reaction_targets
		SET removed = 1, last_server_ts = MAX(last_server_ts, ?)
		WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
		serverTS, conversationID, targetTS, targetAuthor, actorID,
	); err != nil {
		return false, false, err
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, didChange, nil
}

// SetSignalNearbyReactionTarget durably records which message received a
// guessed nearby reaction so later removals (including replays and restarts)
// target that exact row.
func (s *Store) SetSignalNearbyReactionTarget(conversationID string, targetTS int64, targetAuthor, actorID, messageID string) error {
	if targetTS == 0 || strings.TrimSpace(messageID) == "" {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(conversation_id, target_timestamp, target_author, actor_id)
		DO UPDATE SET message_id = excluded.message_id`,
		conversationID, targetTS, targetAuthor, actorID, messageID,
	)
	return err
}

// GetSignalNearbyReactionTarget looks up the durably recorded message ID for a
// previously guessed nearby reaction target, or "" if none was recorded.
func (s *Store) GetSignalNearbyReactionTarget(conversationID string, targetTS int64, targetAuthor, actorID string) (string, error) {
	if targetTS == 0 {
		return "", nil
	}
	var messageID string
	err := s.db.QueryRow(`
		SELECT message_id FROM signal_nearby_reaction_targets
		WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
		conversationID, targetTS, targetAuthor, actorID,
	).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return messageID, err
}

// DeleteSignalNearbyReactionTarget clears a recorded nearby reaction target
// when an exact reaction match supersedes it.
func (s *Store) DeleteSignalNearbyReactionTarget(conversationID string, targetTS int64, targetAuthor, actorID string) error {
	if targetTS == 0 {
		return nil
	}
	_, err := s.db.Exec(`
		DELETE FROM signal_nearby_reaction_targets
		WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
		conversationID, targetTS, targetAuthor, actorID,
	)
	return err
}

func addSignalEditTime(tx *sql.Tx, messageID string, editedMS int64) error {
	if editedMS <= 0 {
		return nil
	}
	var stored string
	err := tx.QueryRow(`SELECT signal_edit_times FROM messages WHERE message_id = ?`, messageID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE messages SET signal_edit_times = ? WHERE message_id = ?`,
		formatSignalEditTimes(append(parseSignalEditTimes(stored), editedMS)), messageID)
	return err
}

func parseSignalEditTimes(stored string) []int64 {
	var times []int64
	for _, field := range strings.Split(stored, ",") {
		if timeMS, err := strconv.ParseInt(field, 10, 64); err == nil {
			times = append(times, timeMS)
		}
	}
	return times
}

func filterDesktopReactionsByNewerRecordsTx(
	tx *sql.Tx,
	messageID, msgConv string,
	msgTS int64,
	msgSender, msgSourceID, desktopReactions string,
	desktopServerTS int64,
) (string, error) {
	if strings.TrimSpace(desktopReactions) == "" {
		return desktopReactions, nil
	}
	if desktopServerTS < 0 {
		desktopServerTS = 0
	}
	isReceivedOnly := strings.HasPrefix(strings.TrimSpace(msgSourceID), "received:")
	if authTS, ok := signalAuthoritativeSendTSFromID(messageID); ok && authTS > 0 {
		msgTS = authTS
	}
	type newerRec struct {
		msgID    string
		targetTS int64
		author   string
		actorID  string
		emoji    string
		removed  int
		isExact  int
	}
	var rows *sql.Rows
	var err error
	if !isReceivedOnly && msgConv != "" && msgTS > 0 {
		rows, err = tx.Query(`
			SELECT message_id, target_timestamp, target_author, actor_id, emoji, removed, is_exact
			FROM signal_nearby_reaction_targets
			WHERE (message_id = ? OR (conversation_id = ? AND target_timestamp = ?))
				AND last_server_ts > ?
			ORDER BY last_server_ts ASC`,
			messageID, msgConv, msgTS, desktopServerTS,
		)
	} else {
		rows, err = tx.Query(`
			SELECT message_id, target_timestamp, target_author, actor_id, emoji, removed, is_exact
			FROM signal_nearby_reaction_targets
			WHERE message_id = ? AND last_server_ts > ?
			ORDER BY last_server_ts ASC`,
			messageID, desktopServerTS,
		)
	}
	if err != nil {
		return "", err
	}
	var recs []newerRec
	for rows.Next() {
		var r newerRec
		if err := rows.Scan(&r.msgID, &r.targetTS, &r.author, &r.actorID, &r.emoji, &r.removed, &r.isExact); err != nil {
			rows.Close()
			return "", err
		}
		recs = append(recs, r)
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	filtered := desktopReactions
	for _, r := range recs {
		if r.msgID != messageID {
			compatible, cErr := signalReactionAuthorCompatibleTx(tx, r.author, msgSender)
			if cErr != nil {
				return "", cErr
			}
			if !compatible {
				continue
			}
		} else if r.isExact == 0 && (isReceivedOnly || (msgTS > 0 && r.targetTS != msgTS)) {
			// Unrelated guessed redirect for another timestamp parked on messageID.
			continue
		}
		if r.removed != 0 {
			next, _, rErr := signalRemoveStoredReactionActor(filtered, r.actorID, "")
			if rErr != nil {
				return "", rErr
			}
			filtered = next
		} else if strings.TrimSpace(r.emoji) != "" {
			preferred := signalStoredReactionActorSpelling(filtered, r.actorID)
			next, rErr := restoreSignalReactionActor(filtered, preferred, r.actorID, r.emoji)
			if rErr != nil {
				return "", rErr
			}
			filtered = next
		}
	}
	return filtered, nil
}

func reconcileDesktopReactionsTargetsTx(tx *sql.Tx, messageID, desktopReactions string, desktopServerTS int64) error {
	if desktopServerTS < 0 {
		return nil
	}
	desktopByActor := map[string]string{}
	if desktopServerTS > 0 {
		if trimmed := strings.TrimSpace(desktopReactions); trimmed != "" {
			var items []struct {
				Emoji  string   `json:"emoji"`
				Actors []string `json:"actors"`
			}
			if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
				return nil
			}
			for _, item := range items {
				emoji := strings.TrimSpace(item.Emoji)
				if emoji == "" {
					continue
				}
				for _, actor := range item.Actors {
					key := strings.ToLower(strings.TrimSpace(actor))
					if key != "" {
						desktopByActor[key] = emoji
					}
				}
			}
		}
	}
	var msgConv, msgSender, msgSourceID string
	var msgTS int64
	_ = tx.QueryRow(`SELECT conversation_id, timestamp_ms, sender_number, source_id FROM messages WHERE message_id = ?`, messageID).Scan(&msgConv, &msgTS, &msgSender, &msgSourceID)
	isReceivedOnly := strings.HasPrefix(strings.TrimSpace(msgSourceID), "received:")
	if authTS, ok := signalAuthoritativeSendTSFromID(messageID); ok && authTS > 0 {
		msgTS = authTS
	}
	type targetRow struct {
		convID   string
		targetTS int64
		author   string
		actorID  string
		removed  int
		lastTS   int64
		isExact  int
	}
	rows, err := tx.Query(`
		SELECT conversation_id, target_timestamp, target_author, actor_id, removed, last_server_ts, is_exact
		FROM signal_nearby_reaction_targets
		WHERE message_id = ?`, messageID)
	if err != nil {
		return err
	}
	var targets []targetRow
	for rows.Next() {
		var r targetRow
		if err := rows.Scan(&r.convID, &r.targetTS, &r.author, &r.actorID, &r.removed, &r.lastTS, &r.isExact); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	hasExactForActor := map[string]bool{}
	hasActiveGuessedForActor := map[string]bool{}
	for _, r := range targets {
		isExactTarget := !isReceivedOnly && (r.isExact != 0 || (msgTS > 0 && r.targetTS == msgTS))
		key := strings.ToLower(strings.TrimSpace(r.actorID))
		if isExactTarget {
			hasExactForActor[key] = true
		} else if r.removed == 0 {
			hasActiveGuessedForActor[key] = true
		}
		// Allow equal desktopServerTS to reconcile (since Desktop snapshots can
		// change reaction emojis while sharing the archive's max message
		// timestamp; strictly newer live reactions already blocked Desktop in
		// UpsertSignalDesktopMessage).
		if desktopServerTS <= 0 || r.lastTS > desktopServerTS {
			continue
		}
		if newEmoji, active := desktopByActor[key]; active {
			// Desktop snapshots represent exact reactions on messageID. Never
			// reactivate or overwrite unrelated guessed redirects for other
			// target timestamps.
			if !isExactTarget {
				continue
			}
			if _, err := tx.Exec(`
				UPDATE signal_nearby_reaction_targets
				SET emoji = ?, removed = 0, is_exact = 1, last_server_ts = ?
				WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
				newEmoji, desktopServerTS, r.convID, r.targetTS, r.author, r.actorID,
			); err != nil {
				return err
			}
		} else if r.removed == 0 {
			if _, err := tx.Exec(`
				UPDATE signal_nearby_reaction_targets
				SET removed = 1, last_server_ts = ?
				WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
				desktopServerTS, r.convID, r.targetTS, r.author, r.actorID,
			); err != nil {
				return err
			}
		}
	}
	// Also reconcile any guessed redirects (active or retired tombstones,
	// strictly is_exact = 0) targeting this message's exact logical key
	// (conversation_id, msgTS, compatible author) that were parked on a nearby
	// message before Desktop imported messageID, atomically clearing any moved
	// or retired guessed reaction from its original nearby message while
	// preserving independent reactions on that nearby message.
	// Received-only Desktop rows carry receipt times rather than sent times and
	// must NEVER claim sent-time reaction ownership.
	if !isReceivedOnly && msgConv != "" && msgTS > 0 {
		type parkedRow struct {
			msgID    string
			convID   string
			targetTS int64
			author   string
			actorID  string
			emoji    string
			removed  int
			lastTS   int64
		}
		lRows, lErr := tx.Query(`
			SELECT message_id, conversation_id, target_timestamp, target_author, actor_id, emoji, removed, last_server_ts
			FROM signal_nearby_reaction_targets
			WHERE conversation_id = ? AND target_timestamp = ? AND message_id != ? AND is_exact = 0`,
			msgConv, msgTS, messageID,
		)
		if lErr != nil {
			return lErr
		}
		var parked []parkedRow
		for lRows.Next() {
			var r parkedRow
			if err := lRows.Scan(&r.msgID, &r.convID, &r.targetTS, &r.author, &r.actorID, &r.emoji, &r.removed, &r.lastTS); err != nil {
				lRows.Close()
				return err
			}
			parked = append(parked, r)
		}
		if err := lRows.Close(); err != nil {
			return err
		}
		if err := lRows.Err(); err != nil {
			return err
		}
		for _, r := range parked {
			compatible, cErr := signalReactionAuthorCompatibleTx(tx, r.author, msgSender)
			if cErr != nil {
				return cErr
			}
			if !compatible {
				continue
			}
			clearParkedOrigin := func() error {
				if r.removed != 0 || strings.TrimSpace(r.msgID) == "" {
					return nil
				}
				var prevStored string
				if qErr := tx.QueryRow(`SELECT reactions FROM messages WHERE message_id = ?`, r.msgID).Scan(&prevStored); qErr != nil {
					if errors.Is(qErr, sql.ErrNoRows) {
						return nil
					}
					return qErr
				}
				nextPrev, prevChanged, rErr := signalRemoveStoredReactionActor(prevStored, r.actorID, r.emoji)
				if rErr != nil {
					return rErr
				}
				if prevChanged {
					nextPrev, prevChanged, rErr = applySurvivingReactionRestoreTx(
						tx, r.msgID, r.convID, r.targetTS, r.author, r.actorID, r.emoji, prevStored, nextPrev, prevChanged,
					)
					if rErr != nil {
						return rErr
					}
				}
				if prevChanged {
					if _, uErr := tx.Exec(`UPDATE messages SET reactions = ? WHERE message_id = ?`, nextPrev, r.msgID); uErr != nil {
						return uErr
					}
				}
				return nil
			}
			key := strings.ToLower(strings.TrimSpace(r.actorID))
			if r.lastTS > desktopServerTS {
				// Only relocate a newer active parked guessed redirect AFTER the
				// Desktop snapshot (already merged with r.emoji by
				// filterDesktopReactionsByNewerRecordsTx) has been accepted on
				// messageID, preserving r's newer emoji and timestamp.
				if r.removed == 0 {
					if _, err := tx.Exec(`
						UPDATE signal_nearby_reaction_targets
						SET message_id = ?, is_exact = 1
						WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
						messageID, r.convID, r.targetTS, r.author, r.actorID,
					); err != nil {
						return err
					}
					if err := clearParkedOrigin(); err != nil {
						return err
					}
					hasExactForActor[key] = true
				}
				continue
			}
			if desktopServerTS <= 0 {
				continue
			}
			if newEmoji, active := desktopByActor[key]; active {
				if _, err := tx.Exec(`
					UPDATE signal_nearby_reaction_targets
					SET message_id = ?, emoji = ?, removed = 0, is_exact = 1, last_server_ts = ?
					WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
					messageID, newEmoji, desktopServerTS, r.convID, r.targetTS, r.author, r.actorID,
				); err != nil {
					return err
				}
				if err := clearParkedOrigin(); err != nil {
					return err
				}
				hasExactForActor[key] = true
			} else if r.removed == 0 {
				if _, err := tx.Exec(`
					UPDATE signal_nearby_reaction_targets
					SET removed = 1, last_server_ts = ?
					WHERE conversation_id = ? AND target_timestamp = ? AND target_author = ? AND actor_id = ?`,
					desktopServerTS, r.convID, r.targetTS, r.author, r.actorID,
				); err != nil {
					return err
				}
				if err := clearParkedOrigin(); err != nil {
					return err
				}
			}
		}
	}
	// If Desktop reports an exact reaction on messageID for an actor currently
	// represented ONLY by active guessed redirect(s), establish an independent
	// exact ownership record (without overwriting any newer record on conflict)
	// so later removing or relocating the guessed redirect preserves Desktop's
	// reaction on messageID. Exclude received-only rows whose timestamp is a
	// receipt time rather than a Signal send time.
	if desktopServerTS > 0 && !isReceivedOnly && msgConv != "" && msgTS > 0 {
		msgAuthor := strings.ToLower(strings.TrimSpace(msgSender))
		for actorKey, newEmoji := range desktopByActor {
			if !hasActiveGuessedForActor[actorKey] || hasExactForActor[actorKey] {
				continue
			}
			if _, err := tx.Exec(`
				INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
				VALUES (?, ?, ?, ?, ?, ?, 0, ?, 1)
				ON CONFLICT(conversation_id, target_timestamp, target_author, actor_id)
				DO UPDATE SET
					message_id = excluded.message_id,
					emoji = excluded.emoji,
					removed = 0,
					is_exact = 1,
					last_server_ts = MAX(signal_nearby_reaction_targets.last_server_ts, excluded.last_server_ts)
				WHERE signal_nearby_reaction_targets.last_server_ts <= excluded.last_server_ts`,
				msgConv, msgTS, msgAuthor, actorKey, messageID, newEmoji, desktopServerTS,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

type signalStoredReactionEntry struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

func applySurvivingReactionRestoreTx(
	tx *sql.Tx,
	messageID, conversationID string,
	targetTS int64,
	targetAuthor, actorID, removedEmoji, stored, nextReactions string,
	didChange bool,
) (string, bool, error) {
	var survivingEmoji string
	sErr := tx.QueryRow(`
		SELECT emoji FROM signal_nearby_reaction_targets
		WHERE message_id = ? AND actor_id = ? AND removed = 0
			AND NOT (conversation_id = ? AND target_timestamp = ? AND target_author = ?)
			AND NOT (target_timestamp = ? AND is_exact = 1)
		ORDER BY is_exact DESC, last_server_ts DESC
		LIMIT 1`,
		messageID, actorID, conversationID, targetTS, targetAuthor, targetTS,
	).Scan(&survivingEmoji)
	if errors.Is(sErr, sql.ErrNoRows) {
		return nextReactions, didChange, nil
	}
	if sErr != nil {
		return "", false, sErr
	}
	if strings.TrimSpace(survivingEmoji) == strings.TrimSpace(removedEmoji) || strings.TrimSpace(survivingEmoji) == "" {
		return stored, false, nil
	}
	if !didChange {
		return nextReactions, false, nil
	}
	preferredActor := signalStoredReactionActorSpelling(stored, actorID)
	restored, rErr := restoreSignalReactionActor(nextReactions, preferredActor, actorID, survivingEmoji)
	if rErr != nil {
		return "", false, rErr
	}
	return restored, true, nil
}

func signalStoredReactionActorEmoji(stored, actorID string) string {
	actorID = strings.TrimSpace(actorID)
	stored = strings.TrimSpace(stored)
	if actorID == "" || stored == "" || stored == "null" || stored == "[]" {
		return ""
	}
	var items []signalStoredReactionEntry
	if err := json.Unmarshal([]byte(stored), &items); err != nil {
		return ""
	}
	for _, item := range items {
		for _, a := range item.Actors {
			if strings.EqualFold(strings.TrimSpace(a), actorID) {
				return strings.TrimSpace(item.Emoji)
			}
		}
	}
	return ""
}

func signalStoredReactionActorSpelling(stored, actorID string) string {
	actorID = strings.TrimSpace(actorID)
	stored = strings.TrimSpace(stored)
	if actorID == "" || stored == "" || stored == "null" || stored == "[]" {
		return actorID
	}
	var items []signalStoredReactionEntry
	if err := json.Unmarshal([]byte(stored), &items); err != nil {
		return actorID
	}
	for _, item := range items {
		for _, a := range item.Actors {
			if strings.EqualFold(strings.TrimSpace(a), actorID) {
				return strings.TrimSpace(a)
			}
		}
	}
	return actorID
}

func restoreSignalReactionActor(existingJSON, preferredActor, actorID, emoji string) (string, error) {
	emoji = strings.TrimSpace(emoji)
	actor := strings.TrimSpace(preferredActor)
	if actor == "" {
		actor = strings.TrimSpace(actorID)
	}
	if emoji == "" || actor == "" {
		return existingJSON, nil
	}
	var items []signalStoredReactionEntry
	trimmed := strings.TrimSpace(existingJSON)
	if trimmed != "" && trimmed != "null" && trimmed != "[]" {
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return "", err
		}
	}
	// Remove any existing entry for actorID (case-insensitively) first.
	filtered := items[:0]
	for _, item := range items {
		nextActors := make([]string, 0, len(item.Actors))
		removed := 0
		for _, a := range item.Actors {
			if strings.EqualFold(strings.TrimSpace(a), actor) {
				removed++
				continue
			}
			nextActors = append(nextActors, a)
		}
		item.Actors = nextActors
		if removed > 0 {
			item.Count -= removed
			if item.Count < 0 {
				item.Count = 0
			}
		}
		if item.Count < len(item.Actors) {
			item.Count = len(item.Actors)
		}
		if item.Count > 0 {
			filtered = append(filtered, item)
		}
	}
	items = filtered
	found := false
	for i := range items {
		if strings.TrimSpace(items[i].Emoji) != emoji {
			continue
		}
		found = true
		items[i].Actors = append(items[i].Actors, actor)
		items[i].Count++
		break
	}
	if !found {
		items = append(items, signalStoredReactionEntry{
			Emoji:  emoji,
			Count:  1,
			Actors: []string{actor},
		})
	}
	data, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func signalReactionAuthorCompatibleTx(tx *sql.Tx, recAuthor, rowAuthor string) (bool, error) {
	rec := strings.ToLower(strings.TrimSpace(recAuthor))
	row := strings.ToLower(strings.TrimSpace(rowAuthor))
	if rec == row {
		return true, nil
	}
	if rec == "" || row == "" {
		return false, nil
	}
	rows, err := tx.Query(`SELECT account, alias FROM signal_account_aliases`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	edges := map[string]map[string]struct{}{}
	addEdge := func(a, b string) {
		aLower := strings.ToLower(strings.TrimSpace(a))
		bLower := strings.ToLower(strings.TrimSpace(b))
		if aLower == "" || bLower == "" || aLower == bLower {
			return
		}
		if edges[aLower] == nil {
			edges[aLower] = map[string]struct{}{}
		}
		edges[aLower][bLower] = struct{}{}
		if edges[bLower] == nil {
			edges[bLower] = map[string]struct{}{}
		}
		edges[bLower][aLower] = struct{}{}
	}
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return false, err
		}
		addEdge(a, b)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(edges[row]) != 1 || len(edges[rec]) != 1 {
		return false, nil
	}
	_, linked := edges[row][rec]
	return linked, nil
}

func signalRemoveStoredReactionActor(existingJSON, actorID, expectedEmoji string) (string, bool, error) {
	actor := strings.TrimSpace(actorID)
	trimmed := strings.TrimSpace(existingJSON)
	if actor == "" || trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return existingJSON, false, nil
	}
	expectedEmoji = strings.TrimSpace(expectedEmoji)
	if expectedEmoji != "" && signalStoredReactionActorEmoji(trimmed, actor) != expectedEmoji {
		return existingJSON, false, nil
	}
	var items []signalStoredReactionEntry
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return "", false, err
	}
	changed := false
	filtered := items[:0]
	for _, item := range items {
		if expectedEmoji != "" && strings.TrimSpace(item.Emoji) != expectedEmoji {
			filtered = append(filtered, item)
			continue
		}
		nextActors := make([]string, 0, len(item.Actors))
		removed := 0
		for _, a := range item.Actors {
			if strings.EqualFold(strings.TrimSpace(a), actor) {
				removed++
				changed = true
				continue
			}
			nextActors = append(nextActors, a)
		}
		item.Actors = nextActors
		if removed > 0 {
			item.Count -= removed
			if item.Count < 0 {
				item.Count = 0
			}
		}
		if item.Count < len(item.Actors) {
			item.Count = len(item.Actors)
		}
		if item.Count > 0 {
			filtered = append(filtered, item)
		}
	}
	if !changed {
		return existingJSON, false, nil
	}
	if len(filtered) == 0 {
		return "", true, nil
	}
	data, err := json.Marshal(filtered)
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

func signalStoredReactionsContainActor(stored, actorID string) bool {
	actorID = strings.TrimSpace(actorID)
	stored = strings.TrimSpace(stored)
	if actorID == "" || stored == "" || stored == "null" || stored == "[]" {
		return false
	}
	var items []struct {
		Actors []string `json:"actors"`
	}
	if err := json.Unmarshal([]byte(stored), &items); err != nil {
		return false
	}
	for _, item := range items {
		for _, a := range item.Actors {
			if strings.EqualFold(strings.TrimSpace(a), actorID) {
				return true
			}
		}
	}
	return false
}

func formatSignalEditTimes(times []int64) string {
	times = slices.Clone(times)
	slices.Sort(times)
	var out strings.Builder
	out.WriteString(",")
	for _, timeMS := range slices.Backward(slices.Compact(times)) {
		out.WriteString(strconv.FormatInt(timeMS, 10) + ",")
	}
	return out.String()
}
