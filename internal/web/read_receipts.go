package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	watypes "go.mau.fi/whatsmeow/types"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/readreceipts"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

const (
	outboundReadReceiptTimeout = 30 * time.Second
	maxReadReceiptBatchItems   = 100
)

type readReceiptClaim struct {
	MessageID     string `json:"message_id"`
	SourceID      string `json:"source_id,omitempty"`
	TimestampMS   int64  `json:"timestamp_ms"`
	RenderedMedia bool   `json:"rendered_media,omitempty"`
}

type readReceiptRequestPayload struct {
	ConversationID string             `json:"conversation_id"`
	Messages       []readReceiptClaim `json:"messages"`
}

type storedReadTarget struct {
	AccountID            string
	Platform             string
	RemoteConversationID string
	RemoteMessageID      string
	SenderID             string
	ReceivingAccount     string
	Body                 string
	OccurredAtMS         int64
	HasRenderedMedia     bool
	MediaUnavailable     bool
	Outgoing             bool
}

type readReceiptDispatcher struct {
	store                    *db.Store
	v2                       *V2Options
	v2Primary                bool
	receipts                 *readreceipts.Store
	events                   *EventBroker
	logger                   zerolog.Logger
	whatsAppReceivingAccount func() string
	signalReceivingAccount   func() string
	markWhatsAppReadCtx      func(ctx context.Context, conversationID string, messageIDs []string, senderID string, readAt time.Time) error
	markSignalReadCtx        func(ctx context.Context, conversationID string, targets []signallive.ReadReceiptTarget) error

	settingsMu    sync.RWMutex
	mu            sync.Mutex
	nextReqID     uint64
	activeCancels map[uint64]context.CancelFunc
}

func newReadReceiptDispatcher(store *db.Store, opts APIOptions, logger zerolog.Logger) *readReceiptDispatcher {
	return &readReceiptDispatcher{
		store:                    store,
		v2:                       opts.V2,
		v2Primary:                opts.V2Primary,
		receipts:                 opts.ReadReceiptsStore,
		events:                   opts.Events,
		logger:                   logger,
		whatsAppReceivingAccount: opts.WhatsAppReceivingAccount,
		signalReceivingAccount:   opts.SignalReceivingAccount,
		markWhatsAppReadCtx:      opts.MarkWhatsAppReadContext,
		markSignalReadCtx:        opts.MarkSignalReadContext,
		activeCancels:            make(map[uint64]context.CancelFunc),
	}
}

func (d *readReceiptDispatcher) sendEnabled() bool {
	if d == nil || d.receipts == nil {
		return false
	}
	enabled, err := d.receipts.SendReadReceiptsEnabled()
	if err != nil {
		d.logger.Warn().Err(err).Msg("Failed to read outbound read-receipt preference; failing closed")
		return false
	}
	return enabled
}

func (d *readReceiptDispatcher) currentSendEnabled() bool {
	if d == nil {
		return false
	}
	d.settingsMu.RLock()
	enabled := d.sendEnabled()
	d.settingsMu.RUnlock()
	return enabled
}

func (d *readReceiptDispatcher) registerInFlight(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(parent, outboundReadReceiptTimeout)
	d.mu.Lock()
	d.nextReqID++
	id := d.nextReqID
	d.activeCancels[id] = cancel
	d.mu.Unlock()
	return ctx, func() {
		d.mu.Lock()
		delete(d.activeCancels, id)
		d.mu.Unlock()
		cancel()
	}
}

func (d *readReceiptDispatcher) cancelAllInFlight() {
	d.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(d.activeCancels))
	for _, cancel := range d.activeCancels {
		cancels = append(cancels, cancel)
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (d *readReceiptDispatcher) setSendEnabled(enabled bool) error {
	if d == nil || d.receipts == nil {
		return errors.New("read receipts store unavailable")
	}
	if !enabled {
		d.cancelAllInFlight()
	}
	d.settingsMu.Lock()
	defer d.settingsMu.Unlock()
	if !enabled {
		d.cancelAllInFlight()
	}
	err := d.receipts.SetSendReadReceiptsEnabled(enabled)
	if err != nil {
		if !enabled && d.events != nil {
			// Store latched fail-closed; notify open tabs immediately while still holding settingsMu
			// so SSE events cannot arrive out of order relative to subsequent toggles.
			d.events.PublishSettings(false)
		}
		return err
	}
	if d.events != nil {
		d.events.PublishSettings(enabled)
	}
	return nil
}

func (d *readReceiptDispatcher) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, map[string]any{"send_read_receipts": d.currentSendEnabled()})
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		var req struct {
			SendReadReceipts *bool `json:"send_read_receipts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.SendReadReceipts == nil {
			httpError(w, "send_read_receipts is required", http.StatusBadRequest)
			return
		}
		if err := d.setSendEnabled(*req.SendReadReceipts); err != nil {
			httpError(w, "save read-receipt setting: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"send_read_receipts": d.currentSendEnabled()})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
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

	if !d.currentSendEnabled() {
		writeJSON(w, map[string]any{"status": "ok", "disabled": true, "sent": 0, "done_ids": []string{}})
		return
	}

	ctx, cleanup := d.registerInFlight(r.Context())
	defer cleanup()

	convAccountID, platform, remoteConvID, err := d.loadConversationMeta(ctx, req.ConversationID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) || errors.Is(err, db.ErrMessageNotFound) {
			httpError(w, "conversation not found", http.StatusNotFound)
			return
		}
		httpError(w, "load conversation: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Stage 1 (#395): Google Messages' MarkRead is a cursor that cannot prove
	// earlier messages were shown when startup backfill keeps only 20 messages.
	// Explicitly skip Google and every non-WhatsApp/Signal platform.
	if platform != "whatsapp" && platform != "signal" {
		writeJSON(w, map[string]any{
			"status":           "ok",
			"skipped_platform": platform,
			"sent":             0,
			"done_ids":         []string{},
		})
		return
	}

	activeReceivingAccount := d.currentReceivingAccount(platform)
	if activeReceivingAccount == "" {
		writeJSON(w, map[string]any{
			"status":        "ok",
			"not_connected": true,
			"sent":          0,
			"done_ids":      []string{},
		})
		return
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

	type eligibleReceipt struct {
		claimID  string
		target   storedReadTarget
		identity readreceipts.Identity
	}
	var eligible []eligibleReceipt
	seenKeys := make(map[string]struct{}, len(req.Messages))

	for _, claim := range req.Messages {
		claimID := strings.TrimSpace(claim.MessageID)
		if claimID == "" {
			continue
		}
		target, found, err := d.loadTargetMessage(ctx, req.ConversationID, convAccountID, platform, remoteConvID, claimID)
		if err != nil {
			d.logger.Warn().Err(err).Str("message_id", claimID).Msg("Failed to load target message for read receipt")
			continue
		}
		if !found || target.Outgoing {
			markDone(claimID)
			continue
		}
		if target.RemoteMessageID == "" || target.OccurredAtMS <= 0 {
			markDone(claimID)
			continue
		}
		if claim.TimestampMS <= 0 || claim.TimestampMS != target.OccurredAtMS {
			continue
		}
		if claimSource := strings.TrimSpace(claim.SourceID); claimSource != "" {
			normalizedClaim := strings.TrimPrefix(strings.TrimPrefix(claimSource, "whatsapp:"), "signal:")
			normalizedTarget := strings.TrimPrefix(strings.TrimPrefix(target.RemoteMessageID, "whatsapp:"), "signal:")
			if normalizedClaim != normalizedTarget {
				continue
			}
		}
		if !receivingAccountMatches(platform, target.ReceivingAccount, activeReceivingAccount) {
			markDone(claimID)
			continue
		}

		id := readreceipts.Identity{
			Platform:             platform,
			ReceivingAccount:     canonicalReceivingAccount(platform, target.ReceivingAccount),
			RemoteConversationID: target.RemoteConversationID,
			RemoteMessageID:      target.RemoteMessageID,
			SenderID:             target.SenderID,
			OccurredAtMS:         target.OccurredAtMS,
		}
		if isUnsupportedTarget(platform, remoteConvID, target) {
			_ = d.receipts.RecordOutcome(id, readreceipts.StatusUnsupported)
			markDone(claimID)
			continue
		}
		if !targetContentShown(target, claim.RenderedMedia) {
			continue
		}

		key := readreceipts.CanonicalKey(id)
		if _, dup := seenKeys[key]; dup {
			markDone(claimID)
			continue
		}
		seenKeys[key] = struct{}{}

		recorded, err := d.receipts.HasRecorded(id)
		if err != nil {
			d.logger.Warn().Err(err).Msg("Failed to check sidecar read receipt store; failing closed")
			continue
		}
		if recorded {
			markDone(claimID)
			continue
		}
		eligible = append(eligible, eligibleReceipt{claimID: claimID, target: target, identity: id})
	}

	if len(eligible) == 0 {
		writeJSON(w, map[string]any{"status": "ok", "sent": 0, "done_ids": doneIDs})
		return
	}

	// Group eligible messages by sender so WhatsApp & Signal send one receipt
	// per sender batch, and verify opt-out + ctx right before each dispatch.
	type senderBatch struct {
		senderID string
		items    []eligibleReceipt
	}
	var batches []senderBatch
	batchIdxBySender := make(map[string]int, len(eligible))
	for _, item := range eligible {
		idx, ok := batchIdxBySender[item.target.SenderID]
		if !ok {
			idx = len(batches)
			batchIdxBySender[item.target.SenderID] = idx
			batches = append(batches, senderBatch{senderID: item.target.SenderID})
		}
		batches[idx].items = append(batches[idx].items, item)
	}

	sentCount := 0
	for _, batch := range batches {
		if ctx.Err() != nil {
			break
		}
		if !d.currentSendEnabled() {
			writeJSON(w, map[string]any{"status": "ok", "disabled": true, "sent": sentCount, "done_ids": doneIDs})
			return
		}
		if !receivingAccountMatches(platform, d.currentReceivingAccount(platform), activeReceivingAccount) {
			break
		}

		msgs := make([]bridge.MessageRef, 0, len(batch.items))
		for _, item := range batch.items {
			msgs = append(msgs, bridge.MessageRef{
				RemoteID: item.target.RemoteMessageID,
				AuthorID: item.target.SenderID,
				Outgoing: false,
				SentAt:   time.UnixMilli(item.target.OccurredAtMS),
			})
		}

		err := d.dispatchBatch(ctx, convAccountID, platform, remoteConvID, msgs, time.Now())
		if err != nil {
			if isUnsupportedReadReceiptErr(err) {
				for _, item := range batch.items {
					_ = d.receipts.RecordOutcome(item.identity, readreceipts.StatusUnsupported)
					markDone(item.claimID)
				}
				continue
			}
			d.logger.Warn().
				Err(err).
				Str("platform", platform).
				Str("conversation_id", req.ConversationID).
				Msg("Failed to dispatch outbound read receipt")
			continue
		}

		for _, item := range batch.items {
			if recErr := d.receipts.RecordOutcome(item.identity, readreceipts.StatusSent); recErr != nil {
				d.logger.Warn().Err(recErr).Msg("Failed to record sent read receipt in sidecar store")
			}
			markDone(item.claimID)
		}
		sentCount += len(batch.items)
	}

	writeJSON(w, map[string]any{"status": "ok", "sent": sentCount, "done_ids": doneIDs})
}

func (d *readReceiptDispatcher) loadConversationMeta(
	ctx context.Context,
	conversationID string,
) (accountID string, platform string, remoteConversationID string, err error) {
	if d.v2Primary && d.v2 != nil && d.v2.V2Store != nil {
		conv, err := d.v2.V2Store.GetConversation(conversationID)
		if err != nil {
			return "", "", "", err
		}
		account, err := d.v2.V2Store.GetAccount(conv.AccountID)
		if err != nil {
			return "", "", "", err
		}
		return conv.AccountID, v2read.PlatformForBridgeKey(account.BridgeKey), conv.RemoteConversationID, nil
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
	return "", strings.ToLower(strings.TrimSpace(conv.SourcePlatform)), conv.ConversationID, nil
}

func (d *readReceiptDispatcher) loadTargetMessage(
	ctx context.Context,
	conversationID string,
	convAccountID string,
	platform string,
	remoteConvID string,
	messageID string,
) (storedReadTarget, bool, error) {
	if d.v2Primary && d.v2 != nil && d.v2.V2Store != nil {
		msgRepo, err := sqlite.NewMessageRepository(d.v2.V2Store, time.Now)
		if err != nil {
			return storedReadTarget{}, false, err
		}
		msg, err := msgRepo.GetMessage(ctx, messageID)
		if errors.Is(err, sqlite.ErrNotFound) {
			return storedReadTarget{}, false, nil
		}
		if err != nil {
			return storedReadTarget{}, false, err
		}
		if msg.ConversationID != conversationID || msg.AccountID != convAccountID || msg.State == sqlite.MessageStateDeleted {
			return storedReadTarget{}, false, nil
		}
		senderID := ""
		if msg.SenderIdentityID != nil {
			identity, err := d.v2.V2Store.GetIdentity(*msg.SenderIdentityID)
			if err != nil {
				return storedReadTarget{}, false, err
			}
			senderID = strings.TrimSpace(identity.CanonicalValue)
		}
		receivingAccount := ""
		if msg.ReceivingAccount != nil {
			receivingAccount = strings.TrimSpace(*msg.ReceivingAccount)
		}
		attRepo, err := sqlite.NewMessageAttachmentRepository(d.v2.V2Store, time.Now)
		if err != nil {
			return storedReadTarget{}, false, err
		}
		hasMedia := false
		mediaUnavailable := false
		att, attErr := attRepo.GetForDownload(ctx, msg.MessageID, 0)
		if attErr == nil {
			_, unavailable := att.UnavailableReasonAt(time.Now())
			mediaUnavailable = unavailable
			hasMedia = !unavailable && att.State == "downloaded" && att.BlobHash != nil && strings.TrimSpace(*att.BlobHash) != ""
		} else if !errors.Is(attErr, sql.ErrNoRows) {
			return storedReadTarget{}, false, attErr
		}
		return storedReadTarget{
			AccountID:            convAccountID,
			Platform:             platform,
			RemoteConversationID: remoteConvID,
			RemoteMessageID:      strings.TrimSpace(msg.RemoteMessageID),
			SenderID:             senderID,
			ReceivingAccount:     receivingAccount,
			Body:                 msg.Body,
			OccurredAtMS:         msg.OccurredAtMS,
			HasRenderedMedia:     hasMedia,
			MediaUnavailable:     mediaUnavailable,
			Outgoing:             msg.Direction == sqlite.MessageDirectionOutgoing,
		}, true, nil
	}

	if d.store == nil {
		return storedReadTarget{}, false, errors.New("message store unavailable")
	}
	msg, err := d.store.GetMessageByID(messageID)
	if err != nil {
		return storedReadTarget{}, false, err
	}
	if msg == nil || msg.ConversationID != conversationID {
		return storedReadTarget{}, false, nil
	}
	remoteID := strings.TrimSpace(msg.SourceID)
	if remoteID == "" {
		remoteID = strings.TrimPrefix(strings.TrimSpace(msg.MessageID), platform+":")
	}
	hasMedia := strings.TrimSpace(msg.MediaID) != "" && strings.TrimSpace(msg.MediaUnavailable) == ""
	return storedReadTarget{
		Platform:             platform,
		RemoteConversationID: remoteConvID,
		RemoteMessageID:      remoteID,
		SenderID:             strings.TrimSpace(msg.SenderNumber),
		ReceivingAccount:     strings.TrimSpace(msg.ReceivingAccount),
		Body:                 msg.Body,
		OccurredAtMS:         msg.TimestampMS,
		HasRenderedMedia:     hasMedia,
		MediaUnavailable:     strings.TrimSpace(msg.MediaUnavailable) != "",
		Outgoing:             msg.IsFromMe,
	}, true, nil
}

func (d *readReceiptDispatcher) currentReceivingAccount(platform string) string {
	switch platform {
	case "whatsapp":
		if d.whatsAppReceivingAccount == nil {
			return ""
		}
		return canonicalReceivingAccount("whatsapp", d.whatsAppReceivingAccount())
	case "signal":
		if d.signalReceivingAccount == nil {
			return ""
		}
		return canonicalReceivingAccount("signal", d.signalReceivingAccount())
	default:
		return ""
	}
}

func (d *readReceiptDispatcher) dispatchBatch(
	ctx context.Context,
	accountID string,
	platform string,
	remoteConvID string,
	msgs []bridge.MessageRef,
	readAt time.Time,
) error {
	if d.v2 != nil && d.v2.Registry != nil && accountID != "" {
		if lease, err := d.v2.Registry.Acquire(ctx, accountID, bridge.CapabilityReadReceipts); err == nil {
			defer lease.Close()
			return lease.ReadReceipt.MarkRead(ctx, bridge.ReadReceiptRequest{
				AccountID:    accountID,
				Conversation: bridge.ConversationRef{RemoteID: remoteConvID},
				Messages:     msgs,
				ReadAt:       readAt,
			})
		} else if !errors.Is(err, bridge.ErrAccountNotRegistered) && !errors.Is(err, bridge.ErrCapabilityUnavailable) {
			return err
		}
	}

	switch platform {
	case "whatsapp":
		if d.markWhatsAppReadCtx == nil {
			return bridge.OpError{
				Class:       bridge.FailureUnsupported,
				Operation:   "mark_read",
				Fingerprint: "whatsapp_mark_read_unavailable",
				Dispatch:    bridge.DispatchNotCalled,
				Cause:       errors.New("WhatsApp read receipt sender unavailable"),
			}
		}
		ids := make([]string, 0, len(msgs))
		senderID := ""
		for _, m := range msgs {
			ids = append(ids, m.RemoteID)
			if senderID == "" {
				senderID = m.AuthorID
			}
		}
		return d.markWhatsAppReadCtx(ctx, remoteConvID, ids, senderID, readAt)
	case "signal":
		if d.markSignalReadCtx == nil {
			return bridge.OpError{
				Class:       bridge.FailureUnsupported,
				Operation:   "mark_read",
				Fingerprint: "signal_mark_read_unavailable",
				Dispatch:    bridge.DispatchNotCalled,
				Cause:       errors.New("Signal read receipt sender unavailable"),
			}
		}
		targets := make([]signallive.ReadReceiptTarget, 0, len(msgs))
		for _, m := range msgs {
			targets = append(targets, signallive.ReadReceiptTarget{
				RemoteID: m.RemoteID,
				AuthorID: m.AuthorID,
				Outgoing: m.Outgoing,
				SentAt:   m.SentAt,
			})
		}
		return d.markSignalReadCtx(ctx, remoteConvID, targets)
	default:
		return fmt.Errorf("unsupported read receipt platform %q", platform)
	}
}

func isUnsupportedTarget(platform, remoteConvID string, target storedReadTarget) bool {
	if strings.HasPrefix(target.RemoteMessageID, "received:") || strings.HasPrefix(target.RemoteMessageID, "local:") {
		return true
	}
	if platform == "signal" {
		normalized := strings.TrimPrefix(strings.TrimSpace(target.RemoteMessageID), "signal:")
		if !v2keys.IsSignalIncomingSourceID(normalized) {
			return true
		}
		if strings.HasPrefix(strings.TrimSpace(remoteConvID), "signal-group:") && strings.TrimSpace(target.SenderID) == "" {
			return true
		}
	}
	return false
}

func isUnsupportedReadReceiptErr(err error) bool {
	if errors.Is(err, signallive.ErrReadReceiptTargetUnsupported) || errors.Is(err, whatsapplive.ErrReadReceiptSenderUnknown) {
		return true
	}
	var opErr bridge.OpError
	return errors.As(err, &opErr) && opErr.Class == bridge.FailureUnsupported
}

func canonicalReceivingAccount(platform, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	switch platform {
	case "whatsapp":
		if jid, err := watypes.ParseJID(raw); err == nil && !jid.IsEmpty() {
			return strings.ToLower(jid.ToNonAD().String())
		}
		return strings.ToLower(raw)
	case "signal":
		if strings.HasPrefix(raw, "+") {
			var b strings.Builder
			b.WriteByte('+')
			for i := 1; i < len(raw); i++ {
				if raw[i] >= '0' && raw[i] <= '9' {
					b.WriteByte(raw[i])
				}
			}
			if b.Len() > 1 {
				return b.String()
			}
		}
		return strings.ToLower(raw)
	default:
		return raw
	}
}

func receivingAccountMatches(platform, msgAccount, activeAccount string) bool {
	a := canonicalReceivingAccount(platform, msgAccount)
	b := canonicalReceivingAccount(platform, activeAccount)
	return a != "" && b != "" && a == b
}

func targetContentShown(target storedReadTarget, clientRenderedMedia bool) bool {
	body := strings.TrimSpace(target.Body)
	if body == "" || isReadReceiptPlaceholderBody(body) {
		return target.HasRenderedMedia && !target.MediaUnavailable && clientRenderedMedia
	}
	return true
}

var readReceiptPlaceholderBodies = map[string]struct{}{
	"[photo]":                         {},
	"[video]":                         {},
	"[gif]":                           {},
	"[audio]":                         {},
	"[voice note]":                    {},
	"[sticker]":                       {},
	"[sticker pack]":                  {},
	"[attachment]":                    {},
	"[document]":                      {},
	"[media]":                         {},
	"[contact]":                       {},
	"[payment]":                       {},
	"[poll]":                          {},
	"[poll vote]":                     {},
	"[poll closed]":                   {},
	"[deleted message]":               {},
	"[deleted by admin]":              {},
	"[pinned message]":                {},
	"[unpinned message]":              {},
	"[group updated]":                 {},
	"[story reply]":                   {},
	"[disappearing messages updated]": {},
	"[view-once message]":             {},
	"[link preview]":                  {},
	"[album]":                         {},
	"[location]":                      {},
	"[live location]":                 {},
	"[event]":                         {},
	"[event invite]":                  {},
	"[group invite]":                  {},
	"[video call]":                    {},
	"[voice call]":                    {},
	"[comment]":                       {},
	"[interactive message]":           {},
	"[interactive response]":          {},
	"[buttons message]":               {},
	"[buttons response]":              {},
	"[list message]":                  {},
	"[list response]":                 {},
	"[template message]":              {},
	"[template reply]":                {},
	"[structured message]":            {},
	"[kept message]":                  {},
	"[product]":                       {},
	"[order]":                         {},
	"[invoice]":                       {},
	"[phone number request]":          {},
	"[newsletter admin invite]":       {},
	"[scheduled call]":                {},
	"[scheduled call update]":         {},
	"[unsupported message]":           {},
	"[unsupported signal message]":    {},
}

var readReceiptPlaceholderPrefixes = []string{
	"[sticker pack:",
	"[location:",
	"[poll:",
	"[event:",
	"[event canceled:",
	"[group invite:",
	"[newsletter admin invite:",
	"[scheduled call:",
}

func isReadReceiptPlaceholderBody(body string) bool {
	lower := strings.ToLower(strings.TrimSpace(body))
	if lower == "" {
		return true
	}
	if _, ok := readReceiptPlaceholderBodies[lower]; ok {
		return true
	}
	for _, prefix := range readReceiptPlaceholderPrefixes {
		if strings.HasPrefix(lower, prefix) && strings.HasSuffix(lower, "]") {
			return true
		}
	}
	return false
}
