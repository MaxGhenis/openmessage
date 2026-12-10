package signallive

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const (
	maxPendingSignalReceipts = 256
	pendingSignalReceiptTTL  = 10 * time.Minute
)

// Note: Delivery and read receipt updates in this file target the legacy /
// v2wire-projected store (`b.store`), matching WhatsApp's retained receipt model.
// In v2-primary mode, outgoing message status is currently derived strictly from
// the v2 outbox (`internal/v2read/map.go`) across all platforms until v2 adds
// peer delivery/read receipt tracking (`internal/ingest/worker.go`).

type signalReceiptMessage struct {
	When       int64   `json:"when"`
	Type       string  `json:"type"`
	IsDelivery bool    `json:"isDelivery"`
	IsRead     bool    `json:"isRead"`
	IsViewed   bool    `json:"isViewed"`
	Timestamps []int64 `json:"timestamps"`
}

type pendingSignalReceipt struct {
	account     string
	senderAddrs []string
	nextStatus  string
	receivedAt  time.Time
}

func (b *Bridge) ensureOutgoingObserver() {
	if b == nil || b.store == nil {
		return
	}
	b.mu.Lock()
	if b.closed || b.outgoingObserverAttached {
		b.mu.Unlock()
		return
	}
	b.outgoingObserverAttached = true
	b.mu.Unlock()
	b.store.SetSignalOutgoingObserver(func(msg *db.Message) {
		b.reconcilePendingReceiptsForMessage(msg)
	})
}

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
	type candidateBatch struct {
		ts            int64
		candidates    []*db.Message
		fromPending   bool
		pendingSender pendingSignalReceipt
	}
	var candidateBatches []candidateBatch
	var unmatchedTimestamps []int64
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
			candidateBatches = append(candidateBatches, candidateBatch{ts: ts, candidates: candidates})
		} else {
			unmatchedTimestamps = append(unmatchedTimestamps, ts)
		}
	}

	if len(unmatchedTimestamps) > 0 {
		// Buffer fast/out-of-order receipts without running contact refresh RPCs
		// so unrelated unmatched timestamps never issue signal-cli calls.
		pendingAddrs, pendingSelf := b.signalReceiptSenderAddresses(account, env, nil)
		if !pendingSelf && len(pendingAddrs) > 0 {
			b.storePendingReceipts(unmatchedTimestamps, account, pendingAddrs, nextStatus)
			pendingEntry := pendingSignalReceipt{
				account:     normalizeSignalAddress(account),
				senderAddrs: pendingAddrs,
				nextStatus:  nextStatus,
			}
			// Re-check after enqueueing so an outgoing send committing between the
			// initial lookup and storePendingReceipts never leaves an entry stranded.
			for _, ts := range unmatchedTimestamps {
				rechecked, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", ts)
				if err != nil {
					return err
				}
				if len(rechecked) > 0 {
					candidateBatches = append(candidateBatches, candidateBatch{
						ts:            ts,
						candidates:    rechecked,
						fromPending:   true,
						pendingSender: pendingEntry,
					})
				}
			}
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
		b.refreshContacts(account)
	}
	refreshedGroups := false
	refreshGroupsOnce := func() {
		if refreshedGroups || strings.TrimSpace(b.configDir) == "" {
			return
		}
		refreshedGroups = true
		b.refreshGroupNames(account)
	}

	senderAddrs, isSelf := b.signalReceiptSenderAddresses(account, env, refreshOnce)
	if isSelf || len(senderAddrs) == 0 {
		for _, batch := range candidateBatches {
			if batch.fromPending {
				b.deletePendingReceiptEntry(batch.ts, batch.pendingSender)
			}
		}
		return nil
	}

	groupCache := map[string]bool{}
	updatedConversations := map[string]struct{}{}
	for _, batch := range candidateBatches {
		target, err := b.selectReceiptTarget(account, batch.candidates, senderAddrs, refreshOnce, refreshGroupsOnce, groupCache)
		if err != nil {
			return err
		}
		if target == nil {
			continue
		}
		if db.ShouldUpgradeSignalStatus(target.Status, nextStatus) {
			upgraded, err := b.store.UpgradeSignalMessageStatus(target.MessageID, nextStatus)
			if err != nil {
				return err
			}
			if upgraded {
				updatedConversations[target.ConversationID] = struct{}{}
			}
		}
		if batch.fromPending {
			b.deletePendingReceiptEntry(batch.ts, batch.pendingSender)
		}
	}

	b.emitReceiptChanges(updatedConversations)
	return nil
}

func (b *Bridge) emitReceiptChanges(updatedConversations map[string]struct{}) {
	if len(updatedConversations) == 0 {
		return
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
}

func (b *Bridge) storePendingReceipts(timestamps []int64, account string, senderAddrs []string, nextStatus string) {
	if b == nil || len(timestamps) == 0 || len(senderAddrs) == 0 {
		return
	}
	account = normalizeSignalAddress(account)
	copiedAddrs := append([]string(nil), senderAddrs...)
	nowTime := now()

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.prunePendingReceiptsLocked(nowTime)
	if b.pendingReceipts == nil {
		b.pendingReceipts = make(map[int64][]pendingSignalReceipt)
	}
	for _, ts := range timestamps {
		if ts <= 0 {
			continue
		}
		entries, exists := b.pendingReceipts[ts]
		if !exists {
			for len(b.pendingReceiptOrder) >= maxPendingSignalReceipts {
				evictTS := b.pendingReceiptOrder[0]
				b.pendingReceiptOrder = b.pendingReceiptOrder[1:]
				delete(b.pendingReceipts, evictTS)
			}
			b.pendingReceiptOrder = append(b.pendingReceiptOrder, ts)
		}
		merged := false
		for i := range entries {
			if strings.EqualFold(entries[i].account, account) && stringSlicesFoldEqual(entries[i].senderAddrs, copiedAddrs) {
				if db.ShouldUpgradeSignalStatus(entries[i].nextStatus, nextStatus) {
					entries[i].nextStatus = nextStatus
				}
				entries[i].receivedAt = nowTime
				merged = true
				break
			}
		}
		if !merged && len(entries) < 16 {
			entries = append(entries, pendingSignalReceipt{
				account:     account,
				senderAddrs: append([]string(nil), copiedAddrs...),
				nextStatus:  nextStatus,
				receivedAt:  nowTime,
			})
		}
		b.pendingReceipts[ts] = entries
	}
	b.mu.Unlock()

	b.ensureOutgoingObserver()
}

func (b *Bridge) prunePendingReceiptsLocked(nowTime time.Time) {
	if len(b.pendingReceipts) == 0 {
		return
	}
	keptOrder := b.pendingReceiptOrder[:0]
	for _, ts := range b.pendingReceiptOrder {
		entries := b.pendingReceipts[ts]
		kept := entries[:0]
		for _, entry := range entries {
			if nowTime.Sub(entry.receivedAt) <= pendingSignalReceiptTTL {
				kept = append(kept, entry)
			}
		}
		if len(kept) == 0 {
			delete(b.pendingReceipts, ts)
			continue
		}
		b.pendingReceipts[ts] = kept
		keptOrder = append(keptOrder, ts)
	}
	b.pendingReceiptOrder = keptOrder
}

func (b *Bridge) snapshotPendingReceipts(ts int64) []pendingSignalReceipt {
	if b == nil || ts <= 0 {
		return nil
	}
	nowTime := now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || len(b.pendingReceipts) == 0 {
		return nil
	}
	b.prunePendingReceiptsLocked(nowTime)
	entries := b.pendingReceipts[ts]
	if len(entries) == 0 {
		return nil
	}
	out := make([]pendingSignalReceipt, len(entries))
	for i, entry := range entries {
		out[i] = pendingSignalReceipt{
			account:     entry.account,
			senderAddrs: append([]string(nil), entry.senderAddrs...),
			nextStatus:  entry.nextStatus,
			receivedAt:  entry.receivedAt,
		}
	}
	return out
}

func (b *Bridge) deletePendingReceiptEntry(ts int64, target pendingSignalReceipt) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entries := b.pendingReceipts[ts]
	if len(entries) == 0 {
		return
	}
	kept := entries[:0]
	for _, entry := range entries {
		if strings.EqualFold(entry.account, target.account) && stringSlicesFoldEqual(entry.senderAddrs, target.senderAddrs) {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == 0 {
		delete(b.pendingReceipts, ts)
		for i, item := range b.pendingReceiptOrder {
			if item == ts {
				b.pendingReceiptOrder = append(b.pendingReceiptOrder[:i], b.pendingReceiptOrder[i+1:]...)
				break
			}
		}
		return
	}
	b.pendingReceipts[ts] = kept
}

func (b *Bridge) applyPendingReceiptsToMessage(msg *db.Message) {
	if b == nil || msg == nil || !msg.IsFromMe || msg.SourcePlatform != "signal" {
		return
	}
	ts, ok := signalMessageProtocolTimestamp(msg)
	if !ok {
		return
	}
	pending := b.snapshotPendingReceipts(ts)
	if len(pending) == 0 {
		return
	}

	candidates := []*db.Message{msg}
	if b.store != nil {
		if existing, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", ts); err == nil {
			for _, row := range existing {
				if row != nil && row.MessageID != msg.MessageID {
					candidates = append(candidates, row)
				}
			}
		}
	}

	// Never run synchronous signal-cli RPCs or delete pending receipts before
	// DB persistence commits: post-commit reconcilePendingReceiptsForMessage
	// confirms the DB upgrade and consumes the entry safely.
	for _, entry := range pending {
		resolvedAddrs, isSelf := b.resolvePendingReceiptSenders(entry.account, entry.senderAddrs, nil)
		if isSelf || len(resolvedAddrs) == 0 {
			continue
		}
		groupCache := map[string]bool{}
		target, err := b.selectReceiptTarget(entry.account, candidates, resolvedAddrs, nil, nil, groupCache)
		if err != nil || target == nil || target.MessageID != msg.MessageID {
			continue
		}
		if db.ShouldUpgradeSignalStatus(msg.Status, entry.nextStatus) {
			msg.Status = entry.nextStatus
		}
	}
}

func (b *Bridge) reconcilePendingReceiptsForMessage(msg *db.Message) {
	b.reconcilePendingReceiptsWithAsync(msg, true)
}

func (b *Bridge) reconcilePendingReceiptsWithAsync(msg *db.Message, allowAsyncRefresh bool) {
	if b == nil || b.store == nil || msg == nil || !msg.IsFromMe || msg.SourcePlatform != "signal" {
		return
	}
	ts, ok := signalMessageProtocolTimestamp(msg)
	if !ok {
		return
	}
	pending := b.snapshotPendingReceipts(ts)
	if len(pending) == 0 {
		return
	}

	candidates, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", ts)
	if err != nil || len(candidates) == 0 {
		return
	}

	needsContactRefresh := false
	needsGroupRefresh := false
	updatedConversations := map[string]struct{}{}
	for _, entry := range pending {
		// Isolate group verification cache per pending entry because each entry
		// may originate from a different sender. Never issue synchronous CLI
		// RPCs inside the post-commit DB hook; use cached addresses/rosters and
		// trigger a single tracked background refresh if any ACI/group is missing.
		resolvedAddrs, isSelf := b.resolvePendingReceiptSenders(entry.account, entry.senderAddrs, nil)
		if isSelf || len(resolvedAddrs) == 0 {
			b.deletePendingReceiptEntry(ts, entry)
			continue
		}
		groupCache := map[string]bool{}
		target, err := b.selectReceiptTarget(entry.account, candidates, resolvedAddrs, nil, nil, groupCache)
		if err != nil {
			continue
		}
		if target == nil {
			if hasUncachedSignalAddress(resolvedAddrs) {
				needsContactRefresh = true
			}
			for _, cand := range candidates {
				if cand != nil && strings.HasPrefix(cand.ConversationID, "signal-group:") {
					needsGroupRefresh = true
				}
			}
			continue
		}
		if db.ShouldUpgradeSignalStatus(target.Status, entry.nextStatus) {
			upgraded, err := b.store.UpgradeSignalMessageStatus(target.MessageID, entry.nextStatus)
			if err != nil {
				continue
			}
			if upgraded {
				target.Status = entry.nextStatus
				updatedConversations[target.ConversationID] = struct{}{}
			}
		}
		b.deletePendingReceiptEntry(ts, entry)
	}

	b.emitReceiptChanges(updatedConversations)

	if allowAsyncRefresh && (needsContactRefresh || needsGroupRefresh) && strings.TrimSpace(b.configDir) != "" && b.activeDaemon() != nil {
		b.scheduleAsyncPendingReceiptRefresh(ts, msg, needsContactRefresh, needsGroupRefresh)
	}
}

func (b *Bridge) scheduleAsyncPendingReceiptRefresh(ts int64, msg *db.Message, refreshContacts, refreshGroups bool) {
	if b == nil || msg == nil || ts <= 0 {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if b.pendingAsyncRefresh == nil {
		b.pendingAsyncRefresh = map[int64]struct{}{}
	}
	if _, active := b.pendingAsyncRefresh[ts]; active {
		b.mu.Unlock()
		return
	}
	b.pendingAsyncRefresh[ts] = struct{}{}
	b.mu.Unlock()

	copied := *msg
	b.goTracked(func() {
		defer func() {
			b.mu.Lock()
			if b.pendingAsyncRefresh != nil {
				delete(b.pendingAsyncRefresh, ts)
			}
			b.mu.Unlock()
		}()
		b.mu.RLock()
		closed := b.closed
		b.mu.RUnlock()
		if closed {
			return
		}
		if refreshContacts {
			b.refreshContacts("")
		}
		if refreshGroups {
			b.refreshGroupNames("")
		}
		b.reconcilePendingReceiptsWithAsync(&copied, false)
	})
}

func hasUncachedSignalAddress(addrs []string) bool {
	for _, addr := range addrs {
		addr = normalizeSignalAddress(addr)
		if addr != "" && !strings.HasPrefix(addr, "+") {
			return true
		}
	}
	return false
}

func (b *Bridge) resolvePendingReceiptSenders(account string, rawAddrs []string, refreshOnce func()) ([]string, bool) {
	return b.collectResolvedSenderAddresses(account, rawAddrs, refreshOnce)
}

func stringSlicesFoldEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func signalReceiptStatus(receipt *signalReceiptMessage) (string, bool) {
	return receipt.NormalizedStatus()
}

// NormalizedStatus maps a Signal receipt message onto "delivered" or "read".
func (r *signalReceiptMessage) NormalizedStatus() (string, bool) {
	if r == nil {
		return "", false
	}
	receiptType := strings.TrimSpace(r.Type)
	if r.IsRead || r.IsViewed || strings.EqualFold(receiptType, "READ") || strings.EqualFold(receiptType, "VIEWED") {
		return "read", true
	}
	if r.IsDelivery || strings.EqualFold(receiptType, "DELIVERY") {
		return "delivered", true
	}
	return "", false
}

// ValidTimestamps returns deduplicated positive millisecond timestamps referenced by the receipt.
func (r *signalReceiptMessage) ValidTimestamps() []int64 {
	if r == nil || len(r.Timestamps) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(r.Timestamps))
	out := make([]int64, 0, len(r.Timestamps))
	for _, ts := range r.Timestamps {
		if ts <= 0 {
			continue
		}
		if _, exists := seen[ts]; exists {
			continue
		}
		seen[ts] = struct{}{}
		out = append(out, ts)
	}
	return out
}

// OccurredAtMS returns the receipt's millisecond timestamp when positive.
func (r *signalReceiptMessage) OccurredAtMS() int64 {
	if r == nil || r.When <= 0 {
		return 0
	}
	return r.When
}

func isSignalFailedStatus(status string) bool {
	upper := strings.ToUpper(strings.TrimSpace(status))
	return strings.Contains(upper, "FAILED") || strings.Contains(upper, "CANCELED")
}

func isAllASCIIUintDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func signalMessageProtocolTimestamp(msg *db.Message) (int64, bool) {
	if msg == nil {
		return 0, false
	}
	sourceID := strings.TrimSpace(msg.SourceID)
	if isAllASCIIUintDigits(sourceID) {
		if ts, err := strconv.ParseInt(sourceID, 10, 64); err == nil && ts > 0 {
			return ts, true
		}
	}
	if strings.HasPrefix(sourceID, "sent:") {
		suffix := strings.TrimPrefix(sourceID, "sent:")
		if isAllASCIIUintDigits(suffix) {
			if ts, err := strconv.ParseInt(suffix, 10, 64); err == nil && ts > 0 {
				return ts, true
			}
		}
	}
	msgID := strings.TrimSpace(msg.MessageID)
	if strings.HasPrefix(msgID, "signal:") {
		suffix := strings.TrimPrefix(msgID, "signal:")
		if isAllASCIIUintDigits(suffix) {
			if ts, err := strconv.ParseInt(suffix, 10, 64); err == nil && ts > 0 {
				return ts, true
			}
		}
	}
	if strings.HasPrefix(sourceID, "sent-local:") && msg.TimestampMS > 0 {
		if convID := strings.TrimSpace(msg.ConversationID); convID != "" && sourceID == v2keys.SignalSentLocalAlias(convID, msg.TimestampMS) {
			return msg.TimestampMS, true
		}
	}
	if msg.TimestampMS > 0 &&
		!strings.HasPrefix(sourceID, "local:") &&
		!strings.HasPrefix(sourceID, "sent-local:") &&
		!strings.HasPrefix(sourceID, "received:") &&
		!strings.HasPrefix(sourceID, signalMissingEditSourcePrefix) &&
		!strings.HasPrefix(msgID, "signal:local:") &&
		!strings.HasPrefix(msgID, "signal:received:") {
		return msg.TimestampMS, true
	}
	return 0, false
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
	return b.collectResolvedSenderAddresses(account, signalEnvelopeRawSources(env), refreshOnce)
}

func (b *Bridge) collectResolvedSenderAddresses(account string, rawSources []string, refreshOnce func()) ([]string, bool) {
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
	for _, raw := range rawSources {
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

func (b *Bridge) selectReceiptTarget(account string, candidates []*db.Message, senderAddrs []string, refreshOnce, refreshGroupsOnce func(), groupCache map[string]bool) (*db.Message, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	var matched []*db.Message
	for _, msg := range candidates {
		if msg == nil {
			continue
		}
		if strings.HasPrefix(msg.ConversationID, "signal-group:") {
			if msgTS, ok := signalMessageProtocolTimestamp(msg); ok {
				rosterMatch, hasRoster := b.sendRecipientsMatch(msgTS, account, senderAddrs, refreshOnce)
				if rosterMatch {
					matched = append(matched, msg)
					continue
				}
				// When an explicit send-time recipient roster exists for msgTS,
				// never fall back to broader group/participant matching for senders outside it.
				if hasRoster {
					continue
				}
			}
		}
		verified, err := b.senderVerifiedForConversation(account, msg.ConversationID, senderAddrs, refreshOnce, refreshGroupsOnce, groupCache)
		if err != nil {
			return nil, err
		}
		if verified {
			matched = append(matched, msg)
		}
	}
	// Signal receipts carry no groupId; require a single unambiguous verified
	// outgoing match so colliding timestamps never advance two threads.
	if len(matched) == 1 {
		return matched[0], nil
	}
	return nil, nil
}

func (b *Bridge) sendRecipientsMatch(msgTS int64, account string, senderAddrs []string, refreshOnce func()) (matched bool, hasRoster bool) {
	if b == nil || msgTS <= 0 {
		return false, false
	}
	b.mu.RLock()
	recipients := append([]string(nil), b.groupSendRecipients[msgTS]...)
	b.mu.RUnlock()
	if len(recipients) == 0 {
		return false, false
	}
	for _, recipient := range recipients {
		addr := normalizeSignalAddress(recipient)
		if addr == "" || addressesMatch(addr, account) {
			continue
		}
		hasRoster = true
		if b.addressMatchesReceiptSender(addr, senderAddrs, refreshOnce) {
			return true, true
		}
	}
	return false, hasRoster
}

func (b *Bridge) groupMembersSnapshot(groupID string) []string {
	members, _ := b.groupMembersLookup(groupID)
	return members
}

func (b *Bridge) groupMembersLookup(groupID string) ([]string, bool) {
	if b == nil || groupID == "" {
		return nil, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if members, ok := b.groupMembers[groupID]; ok {
		return append([]string(nil), members...), true
	}
	return nil, false
}

func (b *Bridge) senderVerifiedForConversation(account, conversationID string, senderAddrs []string, refreshOnce, refreshGroupsOnce func(), groupCache map[string]bool) (bool, error) {
	switch {
	case strings.HasPrefix(conversationID, "signal:"):
		peer := normalizeSignalAddress(strings.TrimPrefix(conversationID, "signal:"))
		return b.addressMatchesReceiptSender(peer, senderAddrs, refreshOnce), nil
	case strings.HasPrefix(conversationID, "signal-group:"):
		if groupCache != nil {
			if cached, ok := groupCache[conversationID]; ok {
				return cached, nil
			}
		}
		verified, err := b.verifyGroupReceiptSender(account, conversationID, senderAddrs, refreshOnce, refreshGroupsOnce)
		if err != nil {
			return false, err
		}
		if groupCache != nil {
			groupCache[conversationID] = verified
		}
		return verified, nil
	default:
		return false, nil
	}
}

func (b *Bridge) verifyGroupReceiptSender(account, conversationID string, senderAddrs []string, refreshOnce, refreshGroupsOnce func()) (bool, error) {
	if b == nil || b.store == nil {
		return false, nil
	}
	// Refresh live group rosters before checking stored participants so ex-members
	// removed in Signal cannot remain authorized via a stale DB participant JSON.
	if refreshGroupsOnce != nil {
		refreshGroupsOnce()
	}

	groupID := strings.TrimPrefix(conversationID, "signal-group:")
	if members, hasLiveSnapshot := b.groupMembersLookup(groupID); hasLiveSnapshot {
		for _, member := range members {
			addr := normalizeSignalAddress(member)
			if addr == "" || addressesMatch(addr, account) {
				continue
			}
			if b.addressMatchesReceiptSender(addr, senderAddrs, refreshOnce) {
				return true, nil
			}
		}
		return false, nil
	}

	convo, getErr := b.store.GetConversation(conversationID)
	if getErr != nil {
		if errors.Is(getErr, sql.ErrNoRows) {
			return false, nil
		}
		return false, getErr
	}
	if convo == nil {
		return false, nil
	}
	var participants []participantJSON
	rawParticipants := strings.TrimSpace(convo.Participants)
	if rawParticipants != "" && rawParticipants != "[]" {
		if jsonErr := json.Unmarshal([]byte(rawParticipants), &participants); jsonErr == nil {
			for _, participant := range participants {
				num := normalizeSignalAddress(participant.Number)
				if num == "" || participant.IsMe || addressesMatch(num, account) {
					continue
				}
				if b.addressMatchesReceiptSender(num, senderAddrs, refreshOnce) {
					return true, nil
				}
			}
		}
	}
	return false, nil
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
	if quoteTS := quote.targetTimestamp(); quoteTS > 0 && b.quoteTargetsSelf(conversationID, account, quote) {
		if msgs, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", quoteTS); err == nil {
			var scoped []*db.Message
			for _, msg := range msgs {
				if msg != nil && msg.ConversationID == conversationID {
					scoped = append(scoped, msg)
				}
			}
			if len(scoped) == 1 && !isSignalFailedStatus(scoped[0].Status) && db.ShouldUpgradeSignalStatus(scoped[0].Status, "read") {
				if _, err := b.store.UpgradeSignalMessageStatus(scoped[0].MessageID, "read"); err != nil {
					b.logger.Debug().Err(err).Str("msg_id", scoped[0].MessageID).Msg("Failed to mark quoted Signal message read")
				}
			}
		}
	}
	quoteTargetsOther := quote != nil && quote.targetTimestamp() > 0 && len(quote.authorCandidates()) > 0 && !b.quoteTargetsSelf(conversationID, account, quote)
	if !quoteTargetsOther && strings.HasPrefix(conversationID, "signal:") && incomingTimestampMS > db.SignalReplyReadGraceMS {
		if _, err := b.store.MarkOutgoingSignalReadBefore(conversationID, incomingTimestampMS-db.SignalReplyReadGraceMS); err != nil {
			b.logger.Debug().Err(err).Str("conversation_id", conversationID).Msg("Failed to advance prior Signal messages to read on reply")
		}
	}
}

func (m *signalDataMessage) isConversationalReply() bool {
	if m == nil {
		return false
	}
	if m.IsExpirationUpdate ||
		signalRawMessagePresent(m.RemoteDelete) ||
		signalRawMessagePresent(m.AdminDelete) ||
		signalRawMessagePresent(m.PinMessage) ||
		signalRawMessagePresent(m.UnpinMessage) ||
		signalIsGroupUpdate(m.GroupInfo) {
		return false
	}
	return strings.TrimSpace(m.Message) != "" ||
		len(m.Attachments) > 0 ||
		(m.Quote != nil && m.Quote.targetTimestamp() > 0) ||
		m.ViewOnce ||
		signalRawMessagePresent(m.Sticker) ||
		len(m.Contacts) > 0 ||
		signalRawMessagePresent(m.Payment) ||
		signalRawMessagePresent(m.PollCreate) ||
		signalRawMessagePresent(m.PollVote) ||
		signalRawMessagePresent(m.PollTerminate) ||
		signalRawMessagePresent(m.StoryContext) ||
		len(m.Previews) > 0
}

func (b *Bridge) addressesMatchAccount(account string, candidates ...string) bool {
	for _, raw := range candidates {
		addr := normalizeSignalAddress(raw)
		if addr == "" {
			continue
		}
		if addressesMatch(addr, account) {
			return true
		}
		if !strings.HasPrefix(addr, "+") {
			if resolved := b.resolveContactAddressAtCapture(addr); resolved != "" && addressesMatch(resolved, account) {
				return true
			}
		}
	}
	return false
}

func (b *Bridge) quoteTargetsSelf(conversationID, account string, quote *signalQuotedMessage) bool {
	if quote == nil {
		return false
	}
	isGroup := strings.HasPrefix(conversationID, "signal-group:")
	authors := quote.authorCandidates()
	if len(authors) == 0 {
		if isGroup || b == nil || b.store == nil {
			return false
		}
		quoteTS := quote.targetTimestamp()
		if quoteTS <= 0 {
			return false
		}
		candidates, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", quoteTS)
		if err != nil {
			return false
		}
		var scoped []*db.Message
		for _, cand := range candidates {
			if cand != nil && cand.ConversationID == conversationID {
				scoped = append(scoped, cand)
			}
		}
		return len(scoped) == 1
	}
	return b.addressesMatchAccount(account, authors...)
}

func (b *Bridge) markIncomingReactionRead(targetMessage *db.Message, reaction *signalReaction, actorID, account string) bool {
	if b == nil || b.store == nil || targetMessage == nil || reaction == nil || reaction.IsRemove {
		return false
	}
	if !targetMessage.IsFromMe || targetMessage.SourcePlatform != "signal" || isSignalFailedStatus(targetMessage.Status) {
		return false
	}
	actorID = normalizeSignalAddress(actorID)
	if actorID == "" || addressesMatch(actorID, account) {
		return false
	}
	targetTS := signalReactionTargetTimestamp(reaction)
	if targetTS <= 0 {
		return false
	}
	// Require explicit verified self authorship and an exact unambiguous
	// wire-timestamp match so ±15s fuzzy reaction fallback hits cannot mark an
	// unrelated message as read.
	if !b.addressesMatchAccount(account, signalReactionExplicitTargetAuthors(reaction)...) {
		return false
	}
	protoTS, ok := signalMessageProtocolTimestamp(targetMessage)
	if !ok || protoTS != targetTS {
		return false
	}
	matches, err := b.store.GetOutgoingMessagesByPlatformAtTimestamp("signal", targetTS)
	if err != nil {
		return false
	}
	var scoped []*db.Message
	for _, m := range matches {
		if m != nil && m.ConversationID == targetMessage.ConversationID {
			scoped = append(scoped, m)
		}
	}
	if len(scoped) != 1 || scoped[0].MessageID != targetMessage.MessageID {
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
