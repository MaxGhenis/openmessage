package web

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

const (
	outboundReadReceiptTimeout = 30 * time.Second
	maxReadReceiptBatchItems   = 100
	maxPendingReadReceipts     = 10000
)

type readReceiptKey struct {
	platform             string
	remoteConversationID string
	remoteMessageID      string
}

// ReadReceiptTracker keeps the in-memory list of live incoming WhatsApp and
// Signal messages eligible for outbound read receipts, pinned to the receiving
// transport client. History sync, imports, and pre-restart messages are absent.
type ReadReceiptTracker struct {
	mu       sync.Mutex
	entries  map[readReceiptKey]bridge.ReadReceiptCandidate
	order    *list.List
	orderIdx map[readReceiptKey]*list.Element
	inFlight map[readReceiptKey]int
}

func NewReadReceiptTracker() *ReadReceiptTracker {
	return &ReadReceiptTracker{
		entries:  make(map[readReceiptKey]bridge.ReadReceiptCandidate),
		order:    list.New(),
		orderIdx: make(map[readReceiptKey]*list.Element),
		inFlight: make(map[readReceiptKey]int),
	}
}

func normalizeReadReceiptPlatform(platform string) string {
	return strings.ToLower(strings.TrimSpace(platform))
}

func normalizeRemoteMessageID(platform, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if platform == "whatsapp" || platform == "signal" {
		trimmed = strings.TrimPrefix(trimmed, platform+":")
	}
	return strings.TrimSpace(trimmed)
}

func (t *ReadReceiptTracker) Add(candidate bridge.ReadReceiptCandidate) {
	if t == nil {
		return
	}
	platform := normalizeReadReceiptPlatform(candidate.Platform)
	if platform != "whatsapp" && platform != "signal" {
		return
	}
	convID := strings.TrimSpace(candidate.RemoteConversationID)
	msgID := normalizeRemoteMessageID(platform, candidate.RemoteMessageID)
	if convID == "" || msgID == "" || candidate.TimestampMS <= 0 || candidate.Client == nil {
		return
	}
	candidate.Platform = platform
	candidate.RemoteConversationID = convID
	candidate.RemoteMessageID = msgID
	candidate.SenderID = strings.TrimSpace(candidate.SenderID)

	key := readReceiptKey{
		platform:             platform,
		remoteConversationID: convID,
		remoteMessageID:      msgID,
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.putLocked(key, candidate)
}

func (t *ReadReceiptTracker) Take(platform, remoteConvID, remoteMsgID string, timestampMS int64) (entry bridge.ReadReceiptCandidate, found bool, inFlight bool) {
	if t == nil {
		return bridge.ReadReceiptCandidate{}, false, false
	}
	platform = normalizeReadReceiptPlatform(platform)
	remoteConvID = strings.TrimSpace(remoteConvID)
	remoteMsgID = normalizeRemoteMessageID(platform, remoteMsgID)
	if remoteConvID == "" || remoteMsgID == "" {
		return bridge.ReadReceiptCandidate{}, false, false
	}
	key := readReceiptKey{
		platform:             platform,
		remoteConversationID: remoteConvID,
		remoteMessageID:      remoteMsgID,
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[key]
	if !ok {
		return bridge.ReadReceiptCandidate{}, false, t.inFlight[key] > 0
	}
	if timestampMS <= 0 || entry.TimestampMS != timestampMS {
		return bridge.ReadReceiptCandidate{}, false, true
	}
	delete(t.entries, key)
	if elem, ok := t.orderIdx[key]; ok {
		t.order.Remove(elem)
		delete(t.orderIdx, key)
	}
	t.inFlight[key]++
	return entry, true, false
}

func (t *ReadReceiptTracker) FinishSend(entry bridge.ReadReceiptCandidate, putBack bool) {
	if t == nil {
		return
	}
	key := readReceiptKey{
		platform:             entry.Platform,
		remoteConversationID: entry.RemoteConversationID,
		remoteMessageID:      entry.RemoteMessageID,
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if count := t.inFlight[key]; count <= 1 {
		delete(t.inFlight, key)
	} else {
		t.inFlight[key] = count - 1
	}
	if putBack {
		if _, exists := t.entries[key]; !exists {
			t.putLocked(key, entry)
		}
	}
}

func (t *ReadReceiptTracker) putLocked(key readReceiptKey, candidate bridge.ReadReceiptCandidate) {
	if t.entries == nil {
		t.entries = make(map[readReceiptKey]bridge.ReadReceiptCandidate)
	}
	if t.order == nil {
		t.order = list.New()
	}
	if t.orderIdx == nil {
		t.orderIdx = make(map[readReceiptKey]*list.Element)
	}
	if t.inFlight == nil {
		t.inFlight = make(map[readReceiptKey]int)
	}
	t.entries[key] = candidate
	if elem, exists := t.orderIdx[key]; exists {
		t.order.MoveToBack(elem)
	} else {
		t.orderIdx[key] = t.order.PushBack(key)
	}
	for len(t.entries) > maxPendingReadReceipts && t.order.Len() > 0 {
		front := t.order.Front()
		oldest := front.Value.(readReceiptKey)
		t.order.Remove(front)
		delete(t.orderIdx, oldest)
		if oldest != key {
			delete(t.entries, oldest)
		}
	}
}

type readReceiptClaim struct {
	MessageID   string `json:"message_id"`
	SourceID    string `json:"source_id,omitempty"`
	TimestampMS int64  `json:"timestamp_ms"`
}

type readReceiptRequestPayload struct {
	ConversationID string             `json:"conversation_id"`
	Messages       []readReceiptClaim `json:"messages"`
}

type takenReadReceipt struct {
	claimID string
	entry   bridge.ReadReceiptCandidate
}

type readReceiptDispatcher struct {
	store                   *db.Store
	v2                      *V2Options
	v2Primary               bool
	settings                *ReadReceiptSettingsStore
	peerLookup              *readReceiptPeerLookup
	tracker                 *ReadReceiptTracker
	googleReceipts          *GoogleReadReceipts
	googlePhone             GoogleReadPhone
	logger                  zerolog.Logger
	sendWhatsAppReadReceipt func(ctx context.Context, client any, conversationID string, messageIDs []string, senderID string, readAt time.Time) error
	sendSignalReadReceipt   func(ctx context.Context, client any, conversationID string, targets []signallive.ReadReceiptTarget) error
}

func newReadReceiptDispatcher(store *db.Store, opts APIOptions, peerLookup *readReceiptPeerLookup, logger zerolog.Logger) *readReceiptDispatcher {
	return &readReceiptDispatcher{
		store:                   store,
		v2:                      opts.V2,
		v2Primary:               opts.V2Primary,
		settings:                opts.ReadReceiptSettings,
		peerLookup:              peerLookup,
		tracker:                 opts.ReadReceiptTracker,
		googleReceipts:          opts.GoogleReadReceipts,
		googlePhone:             opts.GooglePhone,
		logger:                  logger,
		sendWhatsAppReadReceipt: opts.SendWhatsAppReadReceipt,
		sendSignalReadReceipt:   opts.SendSignalReadReceipt,
	}
}

func (d *readReceiptDispatcher) candidateRemoteIDs(platform, accountID, remoteConvID string) ([]string, error) {
	if d.peerLookup == nil {
		return []string{remoteConvID}, nil
	}
	return d.peerLookup.expand(platform, accountID, remoteConvID)
}

func (d *readReceiptDispatcher) effectiveEnabled(platform, accountID, remoteConvID string) (bool, error) {
	if d.settings == nil {
		return true, nil
	}
	candidates, err := d.candidateRemoteIDs(platform, accountID, remoteConvID)
	if err != nil {
		return false, err
	}
	return d.settings.EffectiveEnabledForPeers(platform, candidates), nil
}

func (d *readReceiptDispatcher) handleReadReceipts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req readReceiptRequestPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.ConversationID = strings.TrimSpace(req.ConversationID)
	if req.ConversationID == "" {
		httpError(w, "conversation_id is required", http.StatusBadRequest)
		return
	}
	if len(req.Messages) == 0 {
		writeJSON(w, map[string]any{"status": "ok", "sent": 0, "done_ids": []string{}})
		return
	}
	if len(req.Messages) > maxReadReceiptBatchItems {
		req.Messages = req.Messages[:maxReadReceiptBatchItems]
	}

	ctx, cancel := context.WithTimeout(r.Context(), outboundReadReceiptTimeout)
	defer cancel()

	platform, accountID, remoteConvID, err := d.loadConversationMeta(ctx, req.ConversationID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) || errors.Is(err, db.ErrMessageNotFound) {
			httpError(w, "conversation not found", http.StatusNotFound)
			return
		}
		httpError(w, "load conversation: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if platform != "whatsapp" && platform != "signal" && platform != "sms" {
		writeJSON(w, map[string]any{
			"status":           "ok",
			"skipped_platform": platform,
			"sent":             0,
			"done_ids":         []string{},
		})
		return
	}
	var initialCandidates []string
	if d.settings != nil {
		initialCandidates, err = d.candidateRemoteIDs(platform, accountID, remoteConvID)
		if err != nil {
			httpError(w, "check linked chats: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if !d.settings.EffectiveEnabledForPeers(platform, initialCandidates) {
			writeJSON(w, map[string]any{"status": "ok", "disabled": true, "sent": 0, "done_ids": []string{}})
			return
		}
	}

	doneIDs := make([]string, 0, len(req.Messages))
	doneSeen := make(map[string]struct{}, len(req.Messages))
	markDone := func(id string) {
		if id == "" {
			return
		}
		if _, exists := doneSeen[id]; exists {
			return
		}
		doneSeen[id] = struct{}{}
		doneIDs = append(doneIDs, id)
	}

	if platform == "sms" {
		sent := d.googleReceipts.sendWithSettings(ctx, d.googlePhone, remoteConvID, req.Messages, markDone, d.settings)
		resp := map[string]any{"status": "ok", "sent": sent, "done_ids": doneIDs}
		if sent == 0 {
			if enabled, peerErr := d.effectiveEnabled(platform, accountID, remoteConvID); peerErr == nil && !enabled {
				resp["disabled"] = true
			}
		}
		writeJSON(w, resp)
		return
	}
	if d.tracker == nil {
		writeJSON(w, map[string]any{"status": "ok", "sent": 0, "done_ids": doneIDs})
		return
	}

	var taken []takenReadReceipt
	for _, claim := range req.Messages {
		claimID := strings.TrimSpace(claim.MessageID)
		if claimID == "" {
			continue
		}
		sourceID := normalizeRemoteMessageID(platform, claim.SourceID)
		if sourceID == "" {
			continue
		}
		entry, found, inFlight := d.tracker.Take(platform, remoteConvID, sourceID, claim.TimestampMS)
		if !found {
			if !inFlight {
				markDone(claimID)
			}
			continue
		}
		taken = append(taken, takenReadReceipt{claimID: claimID, entry: entry})
	}

	if len(taken) == 0 {
		writeJSON(w, map[string]any{"status": "ok", "sent": 0, "done_ids": doneIDs})
		return
	}

	type senderBatch struct {
		senderID string
		client   any
		items    []takenReadReceipt
	}
	var batches []senderBatch
	for _, item := range taken {
		idx := -1
		for i := range batches {
			if batches[i].senderID == item.entry.SenderID && sameReadReceiptClient(batches[i].client, item.entry.Client) {
				idx = i
				break
			}
		}
		if idx == -1 {
			idx = len(batches)
			batches = append(batches, senderBatch{
				senderID: item.entry.SenderID,
				client:   item.entry.Client,
			})
		}
		batches[idx].items = append(batches[idx].items, item)
	}

	dispatchCtx := ctx
	if d.settings != nil {
		var stopSend context.CancelFunc
		dispatchCtx, stopSend = d.settings.ContextForConversationSendPeers(ctx, platform, initialCandidates)
		defer stopSend()
	}

	sentCount := 0
	for i, batch := range batches {
		enabled, peerErr := d.effectiveEnabled(platform, accountID, remoteConvID)
		if peerErr != nil {
			for j := i; j < len(batches); j++ {
				for _, item := range batches[j].items {
					d.tracker.FinishSend(item.entry, true)
				}
			}
			if sentCount == 0 {
				httpError(w, "check linked chats: "+peerErr.Error(), http.StatusInternalServerError)
				return
			}
			break
		}
		if dispatchCtx.Err() != nil || !enabled {
			for j := i; j < len(batches); j++ {
				for _, item := range batches[j].items {
					d.tracker.FinishSend(item.entry, true)
				}
			}
			break
		}

		err := d.dispatchBatch(dispatchCtx, platform, batch.client, remoteConvID, batch.senderID, batch.items, time.Now())
		if err == nil {
			for _, item := range batch.items {
				d.tracker.FinishSend(item.entry, false)
				markDone(item.claimID)
			}
			sentCount += len(batch.items)
			continue
		}

		if isClientChangedOrUnsupportedErr(err) {
			for _, item := range batch.items {
				d.tracker.FinishSend(item.entry, false)
				markDone(item.claimID)
			}
			continue
		}

		putBack := nothingWentOut(err)
		for _, item := range batch.items {
			d.tracker.FinishSend(item.entry, putBack)
			if !putBack {
				markDone(item.claimID)
			}
		}
		d.logger.Warn().
			Err(err).
			Str("platform", platform).
			Str("conversation_id", req.ConversationID).
			Bool("restored", putBack).
			Msg("Failed to dispatch outbound read receipt")
	}

	resp := map[string]any{"status": "ok", "sent": sentCount, "done_ids": doneIDs}
	if sentCount == 0 {
		if enabled, peerErr := d.effectiveEnabled(platform, accountID, remoteConvID); peerErr == nil && !enabled {
			resp["disabled"] = true
		}
	}
	writeJSON(w, resp)
}

func sameReadReceiptClient(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func (d *readReceiptDispatcher) loadConversationMeta(
	_ context.Context,
	conversationID string,
) (platform string, accountID string, remoteConversationID string, err error) {
	if d.v2Primary && d.v2 != nil && d.v2.V2Store != nil {
		conv, err := d.v2.V2Store.GetConversation(conversationID)
		if err != nil {
			return "", "", "", err
		}
		account, err := d.v2.V2Store.GetAccount(conv.AccountID)
		if err != nil {
			return "", "", "", err
		}
		return platformForV2BridgeKey(account.BridgeKey), conv.AccountID, conv.RemoteConversationID, nil
	}
	if d.store == nil {
		return "", "", "", errors.New("conversation store unavailable")
	}
	conv, err := d.store.GetConversation(conversationID)
	if err != nil {
		return "", "", "", err
	}
	if conv == nil {
		return "", "", "", db.ErrMessageNotFound
	}
	return strings.ToLower(strings.TrimSpace(conv.SourcePlatform)), "", conv.ConversationID, nil
}

func platformForV2BridgeKey(bridgeKey string) string {
	switch strings.TrimSpace(bridgeKey) {
	case "google_messages":
		return "sms"
	case "whatsmeow":
		return "whatsapp"
	case "signal_cli":
		return "signal"
	default:
		return strings.TrimSpace(bridgeKey)
	}
}

func (d *readReceiptDispatcher) dispatchBatch(
	ctx context.Context,
	platform string,
	client any,
	remoteConvID string,
	senderID string,
	items []takenReadReceipt,
	readAt time.Time,
) error {
	switch platform {
	case "whatsapp":
		if d.sendWhatsAppReadReceipt == nil {
			return bridge.OpError{
				Class:       bridge.FailureUnsupported,
				Operation:   "mark_read",
				Fingerprint: "whatsapp_mark_read_unavailable",
				Dispatch:    bridge.DispatchNotCalled,
				Cause:       errors.New("WhatsApp read receipt sender unavailable"),
			}
		}
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.entry.RemoteMessageID)
		}
		return d.sendWhatsAppReadReceipt(ctx, client, remoteConvID, ids, senderID, readAt)
	case "signal":
		if d.sendSignalReadReceipt == nil {
			return bridge.OpError{
				Class:       bridge.FailureUnsupported,
				Operation:   "mark_read",
				Fingerprint: "signal_mark_read_unavailable",
				Dispatch:    bridge.DispatchNotCalled,
				Cause:       errors.New("Signal read receipt sender unavailable"),
			}
		}
		targets := make([]signallive.ReadReceiptTarget, 0, len(items))
		for _, item := range items {
			targets = append(targets, signallive.ReadReceiptTarget{
				RemoteID: item.entry.RemoteMessageID,
				AuthorID: item.entry.SenderID,
				Outgoing: false,
				SentAt:   time.UnixMilli(item.entry.TimestampMS),
			})
		}
		return d.sendSignalReadReceipt(ctx, client, remoteConvID, targets)
	default:
		return fmt.Errorf("unsupported read receipt platform %q", platform)
	}
}

func isClientChangedOrUnsupportedErr(err error) bool {
	if errors.Is(err, whatsapplive.ErrReadReceiptClientChanged) ||
		errors.Is(err, signallive.ErrReadReceiptClientChanged) ||
		errors.Is(err, signallive.ErrReadReceiptTargetUnsupported) ||
		errors.Is(err, whatsapplive.ErrReadReceiptSenderUnknown) {
		return true
	}
	var opErr bridge.OpError
	return errors.As(err, &opErr) && opErr.Class == bridge.FailureUnsupported
}

// signalSendNeverLeft reports whether a failed Signal send is known not to have
// gone out. Signal's bridge wraps every failure from its daemon in a
// CommandError, so any other error came before the daemon was asked.
func signalSendNeverLeft(err error) bool {
	return !signallive.IsCommandError(err) || signallive.IsSendNotDispatchedError(err)
}

func nothingWentOut(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, whatsapplive.ErrSendNotDispatched) || signallive.IsSendNotDispatchedError(err) {
		return true
	}
	var opErr bridge.OpError
	return errors.As(err, &opErr) && opErr.Dispatch == bridge.DispatchNotCalled
}
