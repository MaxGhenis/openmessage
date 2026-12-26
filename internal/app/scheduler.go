package app

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

const (
	schedulerTickInterval = 20 * time.Second
	scheduleMaxAttempts   = 5
)

// errScheduledSendUnconfirmed marks a scheduled SMS/RCS or WhatsApp send that
// may have gone out: the request was never answered, a disconnect cut it off,
// or a network or server error ended it after it left. The message may still
// be delivered, so sending it again could deliver it twice, with a new message
// ID each time.
var errScheduledSendUnconfirmed = errors.New("the send was not confirmed, so it may have gone out; not retried")

const scheduledSendInterrupted = "OpenMessage stopped while sending this, so it may have gone out; not retried"

// googleSendStepError wraps an error from a scheduled send's SendMessage step.
// Only an auth rejection, or no client to send with, proves the request was
// not accepted; any other error is marked errScheduledSendUnconfirmed, as the
// legacy HTTP send treats it (it keeps its idempotency claim). A failed
// conversation lookup or upload before it sent nothing and stays retryable.
func googleSendStepError(err error) error {
	if IsGooglePreDispatchError(err) || IsGoogleAuthExpiredError(err) || isGoogleAuthInvalid(err) || strings.Contains(err.Error(), ErrNotConnected) {
		return fmt.Errorf("send message: %w", err)
	}
	return fmt.Errorf("send message: %w: %w", errScheduledSendUnconfirmed, err)
}

// whatsAppSendStepError marks a failed WhatsApp send errScheduledSendUnconfirmed
// unless the bridge says it never sent anything.
func whatsAppSendStepError(err error) error {
	if err == nil || errors.Is(err, whatsapplive.ErrSendNotDispatched) {
		return err
	}
	return fmt.Errorf("%w: %w", errScheduledSendUnconfirmed, err)
}

// StartScheduler launches the background loop that sends due scheduled messages.
// It catches up immediately on startup (for messages whose time passed while the
// app was closed), then ticks. StopScheduler stops the loop and waits for it
// to exit.
func (a *App) StartScheduler() {
	if a == nil {
		return
	}
	a.schedulerMu.Lock()
	if a.schedulerClosed {
		a.schedulerMu.Unlock()
		return
	}
	a.schedulerOnce.Do(func() {
		stop := make(chan struct{})
		a.schedulerStop = stop
		a.schedulerWG.Add(1)
		go func() {
			defer a.schedulerWG.Done()
			select {
			case <-stop:
				return
			default:
			}
			if err := a.Store.FailInterruptedScheduledMessages(scheduledSendInterrupted); err != nil {
				a.Logger.Warn().Err(err).Msg("Scheduler: failed to mark interrupted messages")
			}
			a.processDueScheduledMessagesWithStop(stop)
			ticker := time.NewTicker(schedulerTickInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					select {
					case <-stop:
						return
					default:
					}
					a.processDueScheduledMessagesWithStop(stop)
				}
			}
		}()
	})
	a.schedulerMu.Unlock()
}

// StopScheduler stops the background scheduler loop and waits for it to exit.
// It is safe to call multiple times or before StartScheduler.
func (a *App) StopScheduler() {
	if a == nil {
		return
	}
	a.schedulerMu.Lock()
	if !a.schedulerClosed {
		a.schedulerClosed = true
		if a.schedulerStop != nil {
			select {
			case <-a.schedulerStop:
			default:
				close(a.schedulerStop)
			}
		}
	}
	a.schedulerMu.Unlock()
	a.schedulerWG.Wait()
}

func (a *App) processDueScheduledMessages() {
	a.processDueScheduledMessagesWithStop(nil)
}

func (a *App) processDueScheduledMessagesWithStop(stop <-chan struct{}) {
	due, err := a.Store.GetDueScheduledMessages(time.Now().UnixMilli())
	if err != nil {
		a.Logger.Warn().Err(err).Msg("Scheduler: failed to load due messages")
		return
	}
	for _, sm := range due {
		select {
		case <-stop:
			return
		default:
		}
		a.sendScheduledMessage(sm)
	}
}

func (a *App) sendScheduledMessage(sm *db.ScheduledMessage) {
	// Atomic claim — only one worker/tick wins, so a message is sent once.
	claimed, err := a.Store.ClaimScheduledMessage(sm.ID)
	if err != nil || !claimed {
		return
	}

	// If the route's platform isn't connected, retry later (don't lose it),
	// unless we've already burned through the attempt budget.
	if !a.routeReady(sm.ConversationID) {
		a.retryOrFail(sm, "platform not connected")
		return
	}

	var msg *db.Message
	if sm.MediaFilename != "" {
		msg, err = a.sendScheduledMedia(sm)
	} else {
		send := a.sendScheduledText
		if a.sendTextOverride != nil {
			send = a.sendTextOverride
		}
		msg, err = send(sm.ConversationID, sm.Body, sm.ReplyToID)
	}
	if err != nil {
		a.Logger.Warn().Err(err).Str("scheduled_id", sm.ID).Msg("Scheduler: send failed")
		if errors.Is(err, db.ErrSavedMessageTarget) || errors.Is(err, db.ErrReplyTargetElsewhere) ||
			errors.Is(err, errScheduledSendUnconfirmed) ||
			(signallive.IsCommandError(err) && !signallive.IsSendNotDispatchedError(err)) {
			a.failScheduledMessage(sm, err.Error())
			return
		}
		a.retryOrFail(sm, err.Error())
		return
	}

	sentID := ""
	if msg != nil {
		sentID = msg.MessageID
	}
	if err := a.Store.MarkScheduledMessageSent(sm.ID, sentID); err != nil {
		a.Logger.Warn().Err(err).Str("scheduled_id", sm.ID).Msg("Scheduler: failed to mark sent")
	}
	a.emitMessagesChange(sm.ConversationID)
	a.emitConversationsChange()
	a.Logger.Info().Str("scheduled_id", sm.ID).Str("conv_id", sm.ConversationID).Msg("Scheduler: sent scheduled message")
}

// retryOrFail reverts a claimed message to pending (to retry on a later tick),
// or marks it permanently failed once attempts are exhausted.
func (a *App) retryOrFail(sm *db.ScheduledMessage, reason string) {
	if sm.Attempts+1 >= scheduleMaxAttempts {
		a.failScheduledMessage(sm, reason)
		return
	}
	_ = a.Store.RevertScheduledMessageToPending(sm.ID, reason)
}

// failScheduledMessage marks a message as failed for good. An open thread
// reloads its scheduled messages only when that thread changes, so say it did.
func (a *App) failScheduledMessage(sm *db.ScheduledMessage, reason string) {
	_ = a.Store.MarkScheduledMessageFailed(sm.ID, reason)
	a.emitMessagesChange(sm.ConversationID)
	a.emitConversationsChange()
}

// sendScheduledText sends a scheduled text message to an existing conversation,
// routing by platform (WhatsApp / Signal / SMS-RCS). Distinct from the
// CLI-facing SendTextToConversation in send.go: this one carries a reply-to ID
// and returns just the message, which is what the scheduler needs.
func (a *App) sendScheduledText(conversationID, body, replyToID string) (*db.Message, error) {
	switch a.conversationPlatform(conversationID) {
	case "whatsapp":
		msg, err := sendWhatsAppText(a, conversationID, body, replyToID)
		return a.recordScheduledSend(msg, whatsAppSendStepError(err))
	case "signal":
		return a.recordScheduledSend(a.SendSignalText(conversationID, body, replyToID))
	default:
		return a.sendSMSText(conversationID, body, replyToID)
	}
}

// sendScheduledMedia loads the stored blob and dispatches it to the right
// platform (or the test override).
func (a *App) sendScheduledMedia(sm *db.ScheduledMessage) (*db.Message, error) {
	data, err := a.Store.GetScheduledMediaData(sm.ID)
	if err != nil {
		return nil, fmt.Errorf("load media: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("scheduled media blob missing")
	}
	if a.sendMediaOverride != nil {
		return a.sendMediaOverride(sm.ConversationID, data, sm.MediaFilename, sm.MediaMime, sm.Body, sm.ReplyToID)
	}
	return a.SendMediaToConversation(sm.ConversationID, data, sm.MediaFilename, sm.MediaMime, sm.Body, sm.ReplyToID)
}

// SendMediaToConversation sends a media attachment (with optional caption) to an
// existing conversation, routing by platform (WhatsApp / Signal / SMS-RCS).
func (a *App) SendMediaToConversation(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
	switch a.conversationPlatform(conversationID) {
	case "whatsapp":
		msg, err := sendWhatsAppMedia(a, conversationID, data, filename, mime, caption, replyToID)
		return a.recordScheduledSend(msg, whatsAppSendStepError(err))
	case "signal":
		return a.recordScheduledSend(a.SendSignalMedia(conversationID, data, filename, mime, caption, replyToID))
	default:
		return a.sendSMSMedia(conversationID, data, filename, mime, caption, replyToID)
	}
}

// recordScheduledSend persists a WhatsApp/Signal message that the live bridges
// return but do not store themselves (the web send handlers record them
// separately). Without this, a scheduled WhatsApp/Signal send is delivered but
// never appears in the user's own thread.
func (a *App) recordScheduledSend(msg *db.Message, err error) (*db.Message, error) {
	if err != nil {
		return nil, err
	}
	if msg != nil {
		if rerr := a.Store.RecordOutgoingMessage(msg, ""); rerr != nil {
			a.Logger.Warn().Err(rerr).Msg("Scheduler: sent message but failed to record locally")
		}
	}
	return msg, nil
}

// sendSMSMedia uploads and sends a Google Messages (SMS/RCS) media attachment
// and records it locally. The SMS media payload carries no caption, so a
// non-empty caption is sent as a follow-up text (lossless).
func (a *App) sendSMSMedia(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
	if err := db.ValidateGoogleMessageTarget(replyToID); err != nil {
		return nil, err
	}
	if err := a.Store.CheckReplyTarget(conversationID, replyToID); err != nil {
		return nil, err
	}
	media, err := uploadGoogleMedia(a, data, filename, mime)
	if err != nil {
		return nil, fmt.Errorf("upload media: %w", err)
	}
	conv, err := getGoogleConversationForSend(a, conversationID)
	if err != nil {
		return nil, fmt.Errorf("get conversation: %w", err)
	}
	myParticipantID, simPayload := ExtractSIMAndParticipant(conv)
	dispatch, resp, err := DispatchGoogleWithTmpAlias(a.Store, a.Logger, conversationID, "", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
		payload := BuildSendMediaPayloadWithTmpID(conversationID, media, myParticipantID, simPayload, wireTmpID)
		return sendGoogleTextPayload(a, payload)
	})
	if err != nil {
		return nil, googleSendStepError(err)
	}
	if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		return nil, fmt.Errorf("send failed: %s", resp.GetStatus().String())
	}
	msg := &db.Message{
		MessageID:      dispatch.LocalMessageID,
		ConversationID: conversationID,
		Body:           "",
		IsFromMe:       true,
		TimestampMS:    time.Now().UnixMilli(),
		Status:         "OUTGOING_SENDING",
		MediaID:        media.MediaID,
		MimeType:       media.MimeType,
		DecryptionKey:  hex.EncodeToString(media.DecryptionKey),
	}
	if resolvedID, rerr := a.Store.RecordOutgoingMessageForWireTmpID(msg, dispatch.WireTmpID, ""); rerr != nil {
		a.Logger.Warn().Err(rerr).Msg("Scheduler: sent SMS media but failed to record locally")
	} else if resolvedID != "" {
		msg.MessageID = resolvedID
	}
	// Caption can't ride on the SMS media payload — send it as a follow-up text.
	if c := strings.TrimSpace(caption); c != "" {
		if _, err := a.sendSMSText(conversationID, c, replyToID); err != nil {
			a.Logger.Warn().Err(err).Msg("Scheduler: media sent but caption text failed")
		}
	}
	return msg, nil
}

func (a *App) conversationPlatform(conversationID string) string {
	switch {
	case strings.HasPrefix(conversationID, "whatsapp:"):
		return "whatsapp"
	case strings.HasPrefix(conversationID, "signal:"), strings.HasPrefix(conversationID, "signal-group:"):
		return "signal"
	}
	if conv, err := a.Store.GetConversation(conversationID); err == nil && conv != nil {
		switch conv.SourcePlatform {
		case "whatsapp":
			return "whatsapp"
		case "signal":
			return "signal"
		}
	}
	return "sms"
}

func (a *App) routeReady(conversationID string) bool {
	switch a.conversationPlatform(conversationID) {
	case "whatsapp":
		return whatsAppConnected(a)
	case "signal":
		return a.SignalStatus().Connected
	default:
		return a.Connected.Load()
	}
}

// sendSMSText sends a Google Messages (SMS/RCS) text and records it locally.
func (a *App) sendSMSText(conversationID, body, replyToID string) (*db.Message, error) {
	if err := db.ValidateGoogleMessageTarget(replyToID); err != nil {
		return nil, err
	}
	if err := a.Store.CheckReplyTarget(conversationID, replyToID); err != nil {
		return nil, err
	}
	conv, err := getGoogleConversationForSend(a, conversationID)
	if err != nil {
		return nil, fmt.Errorf("get conversation: %w", err)
	}
	myParticipantID, simPayload := ExtractSIMAndParticipant(conv)
	dispatch, resp, err := DispatchGoogleWithTmpAlias(a.Store, a.Logger, conversationID, "", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
		payload := BuildSendPayloadWithTmpID(conversationID, body, replyToID, myParticipantID, simPayload, wireTmpID)
		return sendGoogleTextPayload(a, payload)
	})
	if err != nil {
		return nil, googleSendStepError(err)
	}
	if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		return nil, fmt.Errorf("send failed: %s", resp.GetStatus().String())
	}
	msg := &db.Message{
		MessageID:      dispatch.LocalMessageID,
		ConversationID: conversationID,
		Body:           body,
		IsFromMe:       true,
		TimestampMS:    time.Now().UnixMilli(),
		Status:         "OUTGOING_SENT",
		ReplyToID:      replyToID,
	}
	if resolvedID, rerr := a.Store.RecordOutgoingMessageForWireTmpID(msg, dispatch.WireTmpID, ""); rerr != nil {
		a.Logger.Warn().Err(rerr).Msg("Scheduler: sent SMS but failed to record locally")
	} else if resolvedID != "" {
		msg.MessageID = resolvedID
	}
	return msg, nil
}
