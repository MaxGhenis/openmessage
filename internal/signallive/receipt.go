package signallive

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/maxghenis/openmessage/internal/db"
)

type signalReceiptMessage struct {
	When       int64   `json:"when"`
	Type       string  `json:"type"`
	IsDelivery bool    `json:"isDelivery"`
	IsRead     bool    `json:"isRead"`
	IsViewed   bool    `json:"isViewed"`
	Timestamps []int64 `json:"timestamps"`
}

type receiptMatchKind int

const (
	receiptMatchNone receiptMatchKind = iota
	receiptMatchUnverifiedGroup
	receiptMatchConfirmed
)

func (b *Bridge) handleReceiptMessage(account string, env *signalEnvelope) error {
	if b == nil || b.store == nil || env == nil || env.ReceiptMessage == nil || len(env.ReceiptMessage.Timestamps) == 0 {
		return nil
	}
	nextStatus, ok := signalReceiptStatus(env.ReceiptMessage)
	if !ok {
		return nil
	}
	if signalEnvelopeRawIsSelf(account, env) {
		return nil
	}

	seenTS := make(map[int64]struct{}, len(env.ReceiptMessage.Timestamps))
	var candidateBatches [][]*db.Message
	for _, ts := range env.ReceiptMessage.Timestamps {
		if ts <= 0 {
			continue
		}
		if _, seen := seenTS[ts]; seen {
			continue
		}
		seenTS[ts] = struct{}{}

		candidates, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", ts)
		if err != nil {
			return err
		}
		if len(candidates) > 0 {
			candidateBatches = append(candidateBatches, candidates)
		}
	}
	if len(candidateBatches) == 0 {
		return nil
	}

	refreshedContacts := false
	refreshOnce := func() {
		if refreshedContacts || strings.TrimSpace(b.configDir) == "" {
			return
		}
		refreshedContacts = true
		b.refreshContacts()
	}

	senderAddrs, isSelf := b.signalReceiptSenderAddresses(account, env, refreshOnce)
	if isSelf || len(senderAddrs) == 0 {
		return nil
	}

	updatedConversations := map[string]struct{}{}
	for _, candidates := range candidateBatches {
		targets, err := b.selectReceiptTargets(account, candidates, senderAddrs, refreshOnce)
		if err != nil {
			return err
		}
		for _, msg := range targets {
			if msg == nil || !db.ShouldUpgradeSignalStatus(msg.Status, nextStatus) {
				continue
			}
			upgraded, err := b.store.UpgradeSignalMessageStatus(msg.MessageID, nextStatus)
			if err != nil {
				return err
			}
			if upgraded {
				updatedConversations[msg.ConversationID] = struct{}{}
			}
		}
	}

	if len(updatedConversations) == 0 {
		return nil
	}
	if b.callbacks.OnMessagesChange != nil {
		conversationIDs := make([]string, 0, len(updatedConversations))
		for conversationID := range updatedConversations {
			conversationIDs = append(conversationIDs, conversationID)
		}
		sort.Strings(conversationIDs)
		for _, conversationID := range conversationIDs {
			b.callbacks.OnMessagesChange(conversationID)
		}
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	return nil
}

func signalReceiptStatus(receipt *signalReceiptMessage) (string, bool) {
	if receipt == nil {
		return "", false
	}
	receiptType := strings.TrimSpace(receipt.Type)
	if receipt.IsRead || receipt.IsViewed || strings.EqualFold(receiptType, "READ") || strings.EqualFold(receiptType, "VIEWED") {
		return "read", true
	}
	if receipt.IsDelivery || strings.EqualFold(receiptType, "DELIVERY") {
		return "delivered", true
	}
	return "", false
}

func signalEnvelopeRawSources(env *signalEnvelope) []string {
	if env == nil {
		return nil
	}
	return []string{env.SourceNumber, env.SourceServiceID, env.SourceUUID, env.Source}
}

func signalEnvelopeRawIsSelf(account string, env *signalEnvelope) bool {
	for _, raw := range signalEnvelopeRawSources(env) {
		if addressesMatch(raw, account) {
			return true
		}
	}
	return false
}

func (b *Bridge) signalReceiptSenderAddresses(account string, env *signalEnvelope, refreshOnce func()) ([]string, bool) {
	if env == nil {
		return nil, false
	}
	var addrs []string
	seen := map[string]struct{}{}
	hasE164 := false
	add := func(addr string) bool {
		addr = normalizeSignalAddress(addr)
		if addr == "" {
			return false
		}
		if addressesMatch(addr, account) {
			return true
		}
		if strings.HasPrefix(addr, "+") {
			hasE164 = true
		}
		key := strings.ToLower(addr)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			addrs = append(addrs, addr)
		}
		return false
	}

	var nonPhoneRaw []string
	for _, raw := range signalEnvelopeRawSources(env) {
		raw = normalizeSignalAddress(raw)
		if raw == "" {
			continue
		}
		if add(raw) {
			return nil, true
		}
		if !strings.HasPrefix(raw, "+") {
			nonPhoneRaw = append(nonPhoneRaw, raw)
			if resolved := b.resolveContactAddressAtCapture(raw); resolved != "" {
				if add(resolved) {
					return nil, true
				}
			}
		}
	}
	if !hasE164 && len(nonPhoneRaw) > 0 && refreshOnce != nil {
		refreshOnce()
		for _, raw := range nonPhoneRaw {
			if resolved := b.resolveContactAddressAtCapture(raw); resolved != "" {
				if add(resolved) {
					return nil, true
				}
			}
		}
	}
	return addrs, false
}

func (b *Bridge) selectReceiptTargets(account string, candidates []*db.Message, senderAddrs []string, refreshOnce func()) ([]*db.Message, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	var confirmed []*db.Message
	var unverifiedGroup []*db.Message
	for _, msg := range candidates {
		if msg == nil {
			continue
		}
		match, err := b.classifyReceiptCandidate(account, msg, senderAddrs, refreshOnce)
		if err != nil {
			return nil, err
		}
		switch match {
		case receiptMatchConfirmed:
			confirmed = append(confirmed, msg)
		case receiptMatchUnverifiedGroup:
			unverifiedGroup = append(unverifiedGroup, msg)
		}
	}
	if len(confirmed) > 0 {
		return confirmed, nil
	}
	// Only fall back to an unpopulated-roster group when it is unambiguous.
	if len(unverifiedGroup) == 1 {
		return unverifiedGroup, nil
	}
	return nil, nil
}

func (b *Bridge) classifyReceiptCandidate(account string, msg *db.Message, senderAddrs []string, refreshOnce func()) (receiptMatchKind, error) {
	if msg == nil {
		return receiptMatchNone, nil
	}
	switch {
	case strings.HasPrefix(msg.ConversationID, "signal:"):
		peer := normalizeSignalAddress(strings.TrimPrefix(msg.ConversationID, "signal:"))
		if b.addressMatchesReceiptSender(peer, senderAddrs, refreshOnce) {
			return receiptMatchConfirmed, nil
		}
		return receiptMatchNone, nil
	case strings.HasPrefix(msg.ConversationID, "signal-group:"):
		convo, err := b.store.GetConversation(msg.ConversationID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return receiptMatchNone, err
		}
		hasPeerParticipants := false
		if err == nil && convo != nil {
			var participants []participantJSON
			rawParticipants := strings.TrimSpace(convo.Participants)
			if rawParticipants != "" && rawParticipants != "[]" {
				if jsonErr := json.Unmarshal([]byte(rawParticipants), &participants); jsonErr == nil {
					for _, participant := range participants {
						num := normalizeSignalAddress(participant.Number)
						if num == "" || participant.IsMe || addressesMatch(num, account) {
							continue
						}
						hasPeerParticipants = true
						if b.addressMatchesReceiptSender(num, senderAddrs, refreshOnce) {
							return receiptMatchConfirmed, nil
						}
					}
				}
			}
		}
		senders, err := b.store.GetDistinctIncomingSenders(msg.ConversationID, 500)
		if err != nil {
			return receiptMatchNone, err
		}
		for _, sender := range senders {
			if b.addressMatchesReceiptSender(sender, senderAddrs, refreshOnce) {
				return receiptMatchConfirmed, nil
			}
		}
		if hasPeerParticipants {
			return receiptMatchNone, nil
		}
		// Live signal-cli groups are created with an empty participant list ("[]")
		// and Signal sends group receipts P2P without a groupId, so fall back to an
		// exact timestamp match on an unambiguous unpopulated group when no confirmed
		// match exists.
		return receiptMatchUnverifiedGroup, nil
	default:
		return receiptMatchNone, nil
	}
}

func (b *Bridge) addressMatchesReceiptSender(addr string, senderAddrs []string, refreshOnce func()) bool {
	addr = normalizeSignalAddress(addr)
	if addr == "" {
		return false
	}
	if signalAddressInSet(addr, senderAddrs) {
		return true
	}
	resolved := b.resolveContactAddressRefreshing(addr, refreshOnce)
	return resolved != "" && signalAddressInSet(resolved, senderAddrs)
}

func signalAddressInSet(addr string, set []string) bool {
	for _, candidate := range set {
		if addressesMatch(addr, candidate) {
			return true
		}
	}
	return false
}

func (b *Bridge) markIncomingSignalReplyRead(conversationID, account string, incomingTimestampMS int64, quote *signalQuotedMessage) {
	if b == nil || b.store == nil {
		return
	}
	if quote != nil && quote.Timestamp > 0 && b.quoteTargetsSelf(conversationID, account, quote) {
		if msgs, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", quote.Timestamp); err == nil {
			for _, msg := range msgs {
				if msg == nil || msg.ConversationID != conversationID {
					continue
				}
				if !db.ShouldUpgradeSignalStatus(msg.Status, "read") {
					continue
				}
				if _, err := b.store.UpgradeSignalMessageStatus(msg.MessageID, "read"); err != nil {
					b.logger.Debug().Err(err).Str("msg_id", msg.MessageID).Msg("Failed to mark quoted Signal message read")
				}
			}
		}
	}
	if strings.HasPrefix(conversationID, "signal:") && incomingTimestampMS > db.SignalReplyReadGraceMS {
		if _, err := b.store.MarkOutgoingSignalReadBefore(conversationID, incomingTimestampMS-db.SignalReplyReadGraceMS); err != nil {
			b.logger.Debug().Err(err).Str("conversation_id", conversationID).Msg("Failed to advance prior Signal messages to read on reply")
		}
	}
}

func (b *Bridge) quoteTargetsSelf(conversationID, account string, quote *signalQuotedMessage) bool {
	if quote == nil {
		return false
	}
	isGroup := strings.HasPrefix(conversationID, "signal-group:")
	authors := make([]string, 0, 2)
	for _, raw := range []string{quote.AuthorACI, quote.Author} {
		if trimmed := normalizeSignalAddress(raw); trimmed != "" {
			authors = append(authors, trimmed)
		}
	}
	if len(authors) == 0 {
		// In 1:1 conversations an omitted quote author is harmless, whereas in
		// groups we require an explicit author matching our own account to avoid
		// misattributing a quote of another participant's message on a timestamp tie.
		return !isGroup
	}
	for _, author := range authors {
		if addressesMatch(author, account) {
			return true
		}
		if !strings.HasPrefix(author, "+") {
			if resolved := b.resolveContactAddressAtCapture(author); resolved != "" && addressesMatch(resolved, account) {
				return true
			}
		}
	}
	return false
}

func (b *Bridge) markIncomingReactionRead(targetMessage *db.Message, reaction *signalReaction, actorID, account string) bool {
	if b == nil || b.store == nil || targetMessage == nil || reaction == nil || reaction.IsRemove {
		return false
	}
	if !targetMessage.IsFromMe || targetMessage.SourcePlatform != "signal" {
		return false
	}
	actorID = normalizeSignalAddress(actorID)
	if actorID == "" || addressesMatch(actorID, account) {
		return false
	}
	if !db.ShouldUpgradeSignalStatus(targetMessage.Status, "read") {
		return false
	}
	upgraded, err := b.store.UpgradeSignalMessageStatus(targetMessage.MessageID, "read")
	if err != nil {
		b.logger.Debug().Err(err).Str("msg_id", targetMessage.MessageID).Msg("Failed to mark reacted Signal message read")
		return false
	}
	if upgraded {
		targetMessage.Status = "read"
	}
	return upgraded
}
