package web

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const outboundReadReceiptTimeout = 30 * time.Second

var googleMarkRead = func(ctx context.Context, cli *client.Client, conversationID, messageID string) error {
	return cli.GM.MarkRead(ctx, conversationID, messageID)
}

type readReceiptDispatcher struct {
	store                 *db.Store
	logger                zerolog.Logger
	getClient             func() *client.Client
	markGoogleAuthExpired func(error) bool
	markWhatsAppRead      func(conversationID string, messageIDs []string, senderID string, readAt time.Time) error
	markSignalRead        func(conversationID string, targets []signallive.ReadReceiptTarget) error

	mu       sync.Mutex
	inFlight map[string]int64
}

func newReadReceiptDispatcher(
	store *db.Store,
	logger zerolog.Logger,
	getClient func() *client.Client,
	markGoogleAuthExpired func(error) bool,
	markWhatsAppRead func(conversationID string, messageIDs []string, senderID string, readAt time.Time) error,
	markSignalRead func(conversationID string, targets []signallive.ReadReceiptTarget) error,
) *readReceiptDispatcher {
	return &readReceiptDispatcher{
		store:                 store,
		logger:                logger,
		getClient:             getClient,
		markGoogleAuthExpired: markGoogleAuthExpired,
		markWhatsAppRead:      markWhatsAppRead,
		markSignalRead:        markSignalRead,
		inFlight:              make(map[string]int64),
	}
}

func (d *readReceiptDispatcher) sendEnabled() bool {
	if d == nil || d.store == nil {
		return true
	}
	enabled, err := d.store.SendReadReceiptsEnabled()
	if err != nil {
		d.logger.Warn().Err(err).Msg("Failed to read outbound read-receipt setting; defaulting enabled")
		return true
	}
	return enabled
}

func (d *readReceiptDispatcher) advanceCursor(conversationID string, maxTS int64, latestCanonicalID string) {
	if d == nil || d.store == nil || maxTS <= 0 {
		return
	}
	if err := d.store.UpsertReadReceiptCursor(db.ReadReceiptCursor{
		ConversationID: conversationID,
		LastMessageTS:  maxTS,
		LastMessageID:  latestCanonicalID,
	}); err != nil {
		d.logger.Debug().Err(err).Str("conv_id", conversationID).Msg("Failed to advance read-receipt cursor")
	}
}

func (d *readReceiptDispatcher) dispatch(
	conversationID string,
	convo *db.Conversation,
	targets []*db.Message,
	maxTS int64,
	latestCanonicalID string,
	sendReceipt bool,
) {
	if d == nil || d.store == nil || convo == nil {
		return
	}
	if !sendReceipt {
		d.advanceCursor(conversationID, maxTS, latestCanonicalID)
		return
	}

	platform := resolveReadReceiptPlatform(conversationID, convo)
	if platform == "google" {
		msgID := latestGoogleReadTarget(targets, latestCanonicalID, convo.UnreadCount > 0)
		if msgID == "" {
			d.advanceCursor(conversationID, maxTS, latestCanonicalID)
			return
		}
		if !d.claimInFlight(conversationID, maxTS) {
			return
		}
		go func() {
			defer d.releaseInFlight(conversationID, maxTS)
			if d.sendGoogleRead(conversationID, msgID) {
				d.advanceCursor(conversationID, maxTS, latestCanonicalID)
			}
		}()
		return
	}

	if platform == "whatsapp" {
		batches := buildWhatsAppReadBatches(targets)
		if len(batches) == 0 {
			d.advanceCursor(conversationID, maxTS, latestCanonicalID)
			return
		}
		if d.markWhatsAppRead == nil {
			return
		}
		if !d.claimInFlight(conversationID, maxTS) {
			return
		}
		readAt := time.Now()
		go func() {
			defer d.releaseInFlight(conversationID, maxTS)
			if d.sendWhatsAppRead(conversationID, batches, readAt) {
				d.advanceCursor(conversationID, maxTS, latestCanonicalID)
			}
		}()
		return
	}

	if platform == "signal" {
		signalTargets := buildSignalReadTargets(targets)
		if len(signalTargets) == 0 {
			d.advanceCursor(conversationID, maxTS, latestCanonicalID)
			return
		}
		if d.markSignalRead == nil {
			return
		}
		if !d.claimInFlight(conversationID, maxTS) {
			return
		}
		go func() {
			defer d.releaseInFlight(conversationID, maxTS)
			if d.sendSignalRead(conversationID, signalTargets) {
				d.advanceCursor(conversationID, maxTS, latestCanonicalID)
			}
		}()
		return
	}

	d.advanceCursor(conversationID, maxTS, latestCanonicalID)
}

func (d *readReceiptDispatcher) claimInFlight(conversationID string, maxTS int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.inFlight[conversationID]; ok && cur >= maxTS {
		return false
	}
	d.inFlight[conversationID] = maxTS
	return true
}

func (d *readReceiptDispatcher) releaseInFlight(conversationID string, maxTS int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.inFlight[conversationID]; ok && cur == maxTS {
		delete(d.inFlight, conversationID)
	}
}

func (d *readReceiptDispatcher) sendGoogleRead(conversationID, messageID string) bool {
	if d.getClient == nil {
		return false
	}
	cli := d.getClient()
	if cli == nil || cli.GM == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), outboundReadReceiptTimeout)
	defer cancel()
	if err := googleMarkRead(ctx, cli, conversationID, messageID); err != nil {
		if d.markGoogleAuthExpired != nil {
			d.markGoogleAuthExpired(err)
		}
		d.logger.Warn().Err(err).Str("conv_id", conversationID).Str("msg_id", messageID).Msg("Failed to send Google outbound read receipt")
		return false
	}
	return true
}

type whatsAppReadBatch struct {
	senderID   string
	messageIDs []string
}

func (d *readReceiptDispatcher) sendWhatsAppRead(conversationID string, batches []whatsAppReadBatch, readAt time.Time) bool {
	for _, batch := range batches {
		if err := d.markWhatsAppRead(conversationID, batch.messageIDs, batch.senderID, readAt); err != nil {
			d.logger.Warn().Err(err).Str("conv_id", conversationID).Msg("Failed to send WhatsApp outbound read receipt")
			return false
		}
	}
	return true
}

func (d *readReceiptDispatcher) sendSignalRead(conversationID string, targets []signallive.ReadReceiptTarget) bool {
	if err := d.markSignalRead(conversationID, targets); err != nil {
		d.logger.Warn().Err(err).Str("conv_id", conversationID).Msg("Failed to send Signal outbound read receipt")
		return false
	}
	return true
}

func resolveReadReceiptPlatform(conversationID string, convo *db.Conversation) string {
	if strings.HasPrefix(conversationID, "whatsapp:") {
		return "whatsapp"
	}
	if strings.HasPrefix(conversationID, "signal:") || strings.HasPrefix(conversationID, "signal-group:") {
		return "signal"
	}
	if convo != nil {
		switch strings.ToLower(strings.TrimSpace(convo.SourcePlatform)) {
		case "whatsapp":
			return "whatsapp"
		case "signal":
			return "signal"
		case "", "sms", "rcs":
			return "google"
		default:
			return strings.ToLower(strings.TrimSpace(convo.SourcePlatform))
		}
	}
	return "google"
}

func latestGoogleReadTarget(targets []*db.Message, latestCanonicalID string, hasUnread bool) string {
	for i := len(targets) - 1; i >= 0; i-- {
		msg := targets[i]
		if msg == nil {
			continue
		}
		id := strings.TrimSpace(msg.MessageID)
		if id != "" && !strings.HasPrefix(id, "tmp_") {
			return id
		}
	}
	if hasUnread && latestCanonicalID != "" && !strings.HasPrefix(latestCanonicalID, "tmp_") {
		return latestCanonicalID
	}
	return ""
}

func buildWhatsAppReadBatches(targets []*db.Message) []whatsAppReadBatch {
	var batches []whatsAppReadBatch
	bySender := make(map[string]int, len(targets))
	for _, msg := range targets {
		if msg == nil || msg.IsFromMe {
			continue
		}
		remoteID := strings.TrimSpace(msg.SourceID)
		if remoteID == "" {
			remoteID = strings.TrimPrefix(strings.TrimSpace(msg.MessageID), "whatsapp:")
		}
		if remoteID == "" || strings.HasPrefix(remoteID, "tmp_") {
			continue
		}
		sender := strings.TrimSpace(msg.SenderNumber)
		idx, ok := bySender[sender]
		if !ok {
			idx = len(batches)
			bySender[sender] = idx
			batches = append(batches, whatsAppReadBatch{senderID: sender})
		}
		batches[idx].messageIDs = append(batches[idx].messageIDs, remoteID)
	}
	return batches
}

func buildSignalReadTargets(targets []*db.Message) []signallive.ReadReceiptTarget {
	out := make([]signallive.ReadReceiptTarget, 0, len(targets))
	for _, msg := range targets {
		if msg == nil || msg.IsFromMe || msg.TimestampMS <= 0 {
			continue
		}
		remoteID := strings.TrimSpace(msg.SourceID)
		if remoteID == "" {
			remoteID = strings.TrimPrefix(strings.TrimSpace(msg.MessageID), "signal:")
		}
		if !v2keys.IsSignalIncomingSourceID(remoteID) {
			continue
		}
		out = append(out, signallive.ReadReceiptTarget{
			RemoteID: remoteID,
			AuthorID: strings.TrimSpace(msg.SenderNumber),
			Outgoing: false,
			SentAt:   time.UnixMilli(msg.TimestampMS),
		})
	}
	return out
}
