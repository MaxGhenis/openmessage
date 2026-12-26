package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func TestAdapterImplementsMediaSender(t *testing.T) {
	var _ bridge.MediaSender = (*Adapter)(nil)
}

func TestAdapterImplementsTextSender(t *testing.T) {
	var _ bridge.TextSender = (*Adapter)(nil)
}

func TestAdapterImplementsReactionSender(t *testing.T) {
	var _ bridge.ReactionSender = (*Adapter)(nil)
}

func TestNewWiresReactionRequestSeam(t *testing.T) {
	a := New("whatsapp-primary", &whatsapplive.Bridge{})
	if a.sendReactionRequest == nil {
		t.Fatal("New() did not wire the retained SendReactionRequest method")
	}
}

func TestSendTextRequiresReadyTransportWithoutLifecycleAction(t *testing.T) {
	var connectCalls, sendCalls int
	a := &Adapter{
		accountID: "whatsapp-primary",
		connect: func(context.Context) error {
			connectCalls++
			return nil
		},
		mediaReady: func() bool { return false },
		sendTextRequest: func(string, string, string, string) (string, time.Time, error) {
			sendCalls++
			return "", time.Time{}, nil
		},
	}

	result, err := a.SendText(context.Background(), bridge.TextRequest{})
	if result != (bridge.SendResult{}) {
		t.Fatalf("SendText() result = %+v, want zero result", result)
	}
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("SendText() error = %T %v, want bridge.OpError", err, err)
	}
	if failure.Class != bridge.FailureTransient ||
		failure.Dispatch != bridge.DispatchNotCalled ||
		failure.Operation != "send_text" ||
		failure.Fingerprint != "whatsapp_not_connected" ||
		!errors.Is(failure.Cause, whatsmeow.ErrNotConnected) {
		t.Fatalf("SendText() failure = %+v, want classified not-connected pre-call failure", failure)
	}
	if connectCalls != 0 {
		t.Fatalf("connect calls = %d, want zero", connectCalls)
	}
	if sendCalls != 0 {
		t.Fatalf("transport send calls = %d, want zero", sendCalls)
	}
}

func TestSendTextContextGuardsRunBeforeTransport(t *testing.T) {
	tests := []struct {
		name            string
		ctx             context.Context
		wantFingerprint string
		wantCause       error
	}{
		{
			name:            "nil context",
			ctx:             nil,
			wantFingerprint: "whatsapp_text_context_missing",
		},
		{
			name:            "done context",
			ctx:             canceledTextSendContext(),
			wantFingerprint: "whatsapp_text_context_done",
			wantCause:       context.Canceled,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var sendCalls int
			a := &Adapter{
				mediaReady: func() bool { return true },
				sendTextRequest: func(string, string, string, string) (string, time.Time, error) {
					sendCalls++
					return "unexpected", time.Time{}, nil
				},
			}

			_, err := a.SendText(test.ctx, bridge.TextRequest{})
			failure, ok := asOpError(err)
			if !ok || failure.Class != bridge.FailureTransient ||
				failure.Dispatch != bridge.DispatchNotCalled ||
				failure.Operation != "send_text" ||
				failure.Fingerprint != test.wantFingerprint {
				t.Fatalf("SendText() error = %v, want context pre-call failure %q", err, test.wantFingerprint)
			}
			if test.wantCause != nil && !errors.Is(failure.Cause, test.wantCause) {
				t.Fatalf("SendText() cause = %v, want %v", failure.Cause, test.wantCause)
			}
			if sendCalls != 0 {
				t.Fatalf("transport send calls = %d, want zero", sendCalls)
			}
		})
	}
}

func canceledTextSendContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestSendTextSuccessMapping(t *testing.T) {
	acceptedAt := time.Date(2026, time.July, 13, 15, 4, 5, 0, time.UTC)
	var gotConversationID, gotBody, gotReplyToID, gotRequestID string
	a := &Adapter{
		accountID:  "whatsapp-primary",
		mediaReady: func() bool { return true },
		sendTextRequest: func(conversationID, body, replyToID, requestID string) (string, time.Time, error) {
			gotConversationID = conversationID
			gotBody = body
			gotReplyToID = replyToID
			gotRequestID = requestID
			return "derived-whatsapp-message-id", acceptedAt, nil
		},
	}

	result, err := a.SendText(context.Background(), bridge.TextRequest{
		AccountID: "whatsapp-primary",
		Conversation: bridge.ConversationRef{
			RemoteID: "whatsapp:15551234567@s.whatsapp.net",
		},
		Body:      "hello from v2",
		ReplyTo:   &bridge.MessageRef{RemoteID: "whatsapp:reply-123"},
		RequestID: "outbox-request-123",
	})
	if err != nil {
		t.Fatalf("SendText() error = %v", err)
	}
	if result != (bridge.SendResult{
		RemoteMessageID: "derived-whatsapp-message-id",
		AcceptedAt:      acceptedAt,
		EchoExpected:    false,
	}) {
		t.Fatalf("SendText() result = %+v, want derived remote ID and transport timestamp", result)
	}
	if gotConversationID != "whatsapp:15551234567@s.whatsapp.net" ||
		gotBody != "hello from v2" ||
		gotReplyToID != "whatsapp:reply-123" ||
		gotRequestID != "outbox-request-123" {
		t.Fatalf("SendTextRequest args = conversation=%q body=%q reply=%q request=%q",
			gotConversationID, gotBody, gotReplyToID, gotRequestID)
	}
}

func TestSendTextTransportErrorClassification(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		wantDispatch    bridge.DispatchCertainty
		wantFingerprint string
	}{
		{
			name:            "connection disappeared before transport call",
			err:             fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsmeow.ErrNotConnected),
			wantDispatch:    bridge.DispatchNotCalled,
			wantFingerprint: "whatsapp_not_connected",
		},
		{
			name:            "validation failed before dispatch",
			err:             fmt.Errorf("%w: invalid WhatsApp conversation", whatsapplive.ErrSendNotDispatched),
			wantDispatch:    bridge.DispatchNotCalled,
			wantFingerprint: "whatsapp_send_text_failed",
		},
		{
			name:            "send returned not connected is uncertain",
			err:             fmt.Errorf("send WhatsApp message: %w", whatsmeow.ErrNotConnected),
			wantDispatch:    "",
			wantFingerprint: "whatsapp_send_text_failed",
		},
		{
			name:            "ambiguous send error is uncertain",
			err:             errors.New("websocket closed while awaiting response"),
			wantDispatch:    "",
			wantFingerprint: "whatsapp_send_text_failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := &Adapter{
				mediaReady: func() bool { return true },
				sendTextRequest: func(string, string, string, string) (string, time.Time, error) {
					return "", time.Time{}, test.err
				},
			}

			_, err := a.SendText(context.Background(), bridge.TextRequest{})
			failure, ok := asOpError(err)
			if !ok || failure.Class != bridge.FailureTransient ||
				failure.Dispatch != test.wantDispatch ||
				failure.Operation != "send_text" ||
				failure.Fingerprint != test.wantFingerprint ||
				!errors.Is(failure.Cause, test.err) {
				t.Fatalf("SendText() error = %v, want dispatch=%q fingerprint=%q",
					err, test.wantDispatch, test.wantFingerprint)
			}
		})
	}
}

// The adapter shim must never forward a text-send failure into the lifecycle.
// Reconnect-worthy transport errors are already reported from the retained
// core through its guarded reportConnectionError -> OnConnectionError chain.
func TestSendTextFailureDoesNotRetireReceiveGeneration(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{"ambiguous send failure", errors.New("ambiguous send failure")},
		{"not connected", fmt.Errorf("send WhatsApp message: %w", whatsmeow.ErrNotConnected)},
	} {
		t.Run(test.name, func(t *testing.T) {
			ready := make(chan struct{})
			close(ready)
			r := &run{
				ready:     ready,
				finish:    make(chan error, 1),
				admitting: true,
			}
			a := &Adapter{
				current:    r,
				mediaReady: func() bool { return true },
				sendTextRequest: func(string, string, string, string) (string, time.Time, error) {
					return "", time.Time{}, test.err
				},
			}

			_, err := a.SendText(context.Background(), bridge.TextRequest{})
			returnedFailure, ok := asOpError(err)
			if !ok || !errors.Is(returnedFailure.Cause, test.err) {
				t.Fatalf("SendText() error = %v, want classified transport failure", err)
			}
			select {
			case reported := <-r.finish:
				t.Fatalf("SendText() retired the receive generation with %v", reported)
			default:
			}
		})
	}
}

func TestSendReactionRequiresReadyTransportWithoutLifecycleAction(t *testing.T) {
	var connectCalls, sendCalls int
	a := &Adapter{
		accountID: "whatsapp-primary",
		connect: func(context.Context) error {
			connectCalls++
			return nil
		},
		mediaReady: func() bool { return false },
		sendReactionRequest: func(string, string, string, bool, string, string, string) (time.Time, error) {
			sendCalls++
			return time.Time{}, nil
		},
	}

	result, err := a.SendReaction(context.Background(), bridge.ReactionRequest{})
	if result != (bridge.SendResult{}) {
		t.Fatalf("SendReaction() result = %+v, want zero result", result)
	}
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("SendReaction() error = %T %v, want bridge.OpError", err, err)
	}
	if failure.Class != bridge.FailureTransient ||
		failure.Dispatch != bridge.DispatchNotCalled ||
		failure.Operation != "send_reaction" ||
		failure.Fingerprint != "whatsapp_not_connected" ||
		!errors.Is(failure.Cause, whatsmeow.ErrNotConnected) {
		t.Fatalf("SendReaction() failure = %+v, want classified not-connected pre-call failure", failure)
	}
	if connectCalls != 0 {
		t.Fatalf("connect calls = %d, want zero", connectCalls)
	}
	if sendCalls != 0 {
		t.Fatalf("transport send calls = %d, want zero", sendCalls)
	}
}

func TestSendReactionContextGuardsRunBeforeTransport(t *testing.T) {
	tests := []struct {
		name            string
		ctx             context.Context
		wantFingerprint string
		wantCause       error
	}{
		{
			name:            "nil context",
			ctx:             nil,
			wantFingerprint: "whatsapp_reaction_context_missing",
		},
		{
			name:            "done context",
			ctx:             canceledTextSendContext(),
			wantFingerprint: "whatsapp_reaction_context_done",
			wantCause:       context.Canceled,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var sendCalls int
			a := &Adapter{
				mediaReady: func() bool { return true },
				sendReactionRequest: func(string, string, string, bool, string, string, string) (time.Time, error) {
					sendCalls++
					return time.Time{}, nil
				},
			}

			_, err := a.SendReaction(test.ctx, bridge.ReactionRequest{})
			failure, ok := asOpError(err)
			if !ok || failure.Class != bridge.FailureTransient ||
				failure.Dispatch != bridge.DispatchNotCalled ||
				failure.Operation != "send_reaction" ||
				failure.Fingerprint != test.wantFingerprint {
				t.Fatalf("SendReaction() error = %v, want context pre-call failure %q", err, test.wantFingerprint)
			}
			if test.wantCause != nil && !errors.Is(failure.Cause, test.wantCause) {
				t.Fatalf("SendReaction() cause = %v, want %v", failure.Cause, test.wantCause)
			}
			if sendCalls != 0 {
				t.Fatalf("transport send calls = %d, want zero", sendCalls)
			}
		})
	}
}

func TestSendReactionSuccessAndActionMapping(t *testing.T) {
	tests := []struct {
		name       string
		action     bridge.ReactionAction
		wantAction string
		authorID   string
		outgoing   bool
		target     bridge.MessageRef // RemoteID and UnderRequestID
		wantTarget string
	}{
		{name: "add", action: bridge.ReactionAdd, wantAction: "add", authorID: "+15557654321"},
		{name: "remove", action: bridge.ReactionRemove, wantAction: "remove", authorID: "+15557654321"},
		{name: "switch", action: bridge.ReactionSwitch, wantAction: "switch", authorID: "+15557654321"},
		{name: "incoming with no stored sender", action: bridge.ReactionAdd, wantAction: "add"},
		// An own target can carry this account's identity as its author; the
		// direction, not the author, is what makes it this account's message.
		{name: "own target", action: bridge.ReactionAdd, wantAction: "add", authorID: "+15550001111", outgoing: true},
		// WhatsApp knows a message by the ID its send derived, not by the
		// outbox request ID the store keeps while the outcome is unknown.
		{
			name: "own target under its request ID", action: bridge.ReactionAdd, wantAction: "add", outgoing: true,
			target:     bridge.MessageRef{RemoteID: "outbox-request-123", UnderRequestID: true},
			wantTarget: "3EB05F7E578787F3196B49",
		},
	}
	sentAt := time.UnixMilli(1_780_000_000_950)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.wantTarget == "" {
				test.target.RemoteID, test.wantTarget = "target-remote-id", "target-remote-id"
			}
			var gotConversationID, gotTargetRemoteID, gotTargetAuthorID, gotEmoji, gotAction, gotRequestID string
			var gotOutgoing bool
			a := &Adapter{
				accountID:  "whatsapp-primary",
				mediaReady: func() bool { return true },
				sendReactionRequest: func(conversationID, targetRemoteID, targetAuthorID string, targetOutgoing bool, emoji, action, requestID string) (time.Time, error) {
					gotConversationID = conversationID
					gotTargetRemoteID = targetRemoteID
					gotTargetAuthorID = targetAuthorID
					gotOutgoing = targetOutgoing
					gotEmoji = emoji
					gotAction = action
					gotRequestID = requestID
					return sentAt, nil
				},
			}

			result, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
				AccountID: "whatsapp-primary",
				Conversation: bridge.ConversationRef{
					RemoteID: "whatsapp:120363019999999999@g.us",
				},
				Target: bridge.MessageRef{
					RemoteID:       test.target.RemoteID,
					UnderRequestID: test.target.UnderRequestID,
					AuthorID:       test.authorID,
					Outgoing:       test.outgoing,
				},
				Emoji:     "🔥",
				Action:    test.action,
				RequestID: "outbox-reaction-123",
			})
			if err != nil {
				t.Fatalf("SendReaction() error = %v", err)
			}
			// No remote ID; AcceptedAt is the reaction's own sender timestamp,
			// so the confirmation compares with later phone changes on the
			// clock the ingest path uses (review of #227).
			if result.RemoteMessageID != "" || !result.AcceptedAt.Equal(sentAt) {
				t.Fatalf("SendReaction() result = %+v, want no remote ID and AcceptedAt %v", result, sentAt)
			}
			if gotConversationID != "whatsapp:120363019999999999@g.us" ||
				gotTargetRemoteID != test.wantTarget ||
				gotTargetAuthorID != test.authorID ||
				gotOutgoing != test.outgoing ||
				gotEmoji != "🔥" ||
				gotAction != test.wantAction ||
				gotRequestID != "outbox-reaction-123" {
				t.Fatalf("SendReactionRequest args = conversation=%q target=%q author=%q outgoing=%t emoji=%q action=%q request=%q",
					gotConversationID, gotTargetRemoteID, gotTargetAuthorID, gotOutgoing, gotEmoji, gotAction, gotRequestID)
			}
		})
	}
}

// A target the transport cannot name (an incoming group message with no
// stored sender) is refused before anything is sent, and finally: retrying
// cannot name it either, so the dispatcher rejects the row instead of putting
// it back to retry every 5 s.
func TestSendReactionUnnamedTargetIsRefusedFinally(t *testing.T) {
	a := &Adapter{
		mediaReady: func() bool { return true },
		sendReactionRequest: func(string, string, string, bool, string, string, string) (time.Time, error) {
			return time.Time{}, fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsapplive.ErrReactionTargetAuthorUnknown)
		},
	}

	_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{})
	failure, ok := asOpError(err)
	if !ok || failure.Class != bridge.FailureUnsupported ||
		failure.Dispatch != bridge.DispatchNotCalled ||
		failure.Operation != "send_reaction" ||
		failure.Fingerprint != "whatsapp_reaction_target_author_unavailable" ||
		!errors.Is(failure.Cause, whatsapplive.ErrReactionTargetAuthorUnknown) {
		t.Fatalf("SendReaction() error = %v (%+v), want a final pre-call refusal", err, failure)
	}
}

func TestSendReactionTransportErrorClassification(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantDispatch bridge.DispatchCertainty
	}{
		{
			name:         "pre-send failure is safe to retry",
			err:          fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsmeow.ErrNotConnected),
			wantDispatch: bridge.DispatchNotCalled,
		},
		{
			name:         "send-boundary failure stays uncertain",
			err:          fmt.Errorf("send WhatsApp reaction: %w", whatsmeow.ErrNotConnected),
			wantDispatch: "",
		},
		{
			name:         "ambiguous acknowledgement failure stays uncertain",
			err:          errors.New("reaction acknowledgement lost"),
			wantDispatch: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := &Adapter{
				mediaReady: func() bool { return true },
				sendReactionRequest: func(string, string, string, bool, string, string, string) (time.Time, error) {
					return time.Time{}, test.err
				},
			}

			_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{})
			failure, ok := asOpError(err)
			if !ok || failure.Class != bridge.FailureTransient ||
				failure.Dispatch != test.wantDispatch ||
				failure.Operation != "send_reaction" ||
				failure.Fingerprint != "whatsapp_reaction_failed" ||
				!errors.Is(failure.Cause, test.err) {
				t.Fatalf("SendReaction() error = %v, want dispatch=%q reaction failure", err, test.wantDispatch)
			}
		})
	}
}

// The retained transport core owns its guarded reconnect report. The adapter
// shim must not independently retire the active receive generation for either
// a known disconnect or an otherwise ambiguous reaction failure.
func TestSendReactionFailureDoesNotRetireReceiveGeneration(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{"ambiguous send failure", errors.New("ambiguous reaction send failure")},
		{"not connected", fmt.Errorf("send WhatsApp reaction: %w", whatsmeow.ErrNotConnected)},
	} {
		t.Run(test.name, func(t *testing.T) {
			ready := make(chan struct{})
			close(ready)
			r := &run{
				ready:     ready,
				finish:    make(chan error, 1),
				admitting: true,
			}
			a := &Adapter{
				current:    r,
				mediaReady: func() bool { return true },
				sendReactionRequest: func(string, string, string, bool, string, string, string) (time.Time, error) {
					return time.Time{}, test.err
				},
			}

			_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{})
			returnedFailure, ok := asOpError(err)
			if !ok || !errors.Is(returnedFailure.Cause, test.err) {
				t.Fatalf("SendReaction() error = %v, want classified transport failure", err)
			}
			select {
			case reported := <-r.finish:
				t.Fatalf("SendReaction() retired the receive generation with %v", reported)
			default:
			}
		})
	}
}

func TestSendMediaRequiresReadyTransportWithoutLifecycleAction(t *testing.T) {
	var connectCalls, sendCalls int
	a := &Adapter{
		accountID: "whatsapp-primary",
		connect: func(context.Context) error {
			connectCalls++
			return nil
		},
		mediaReady: func() bool { return false },
		sendMediaRequest: func(string, []byte, string, string, string, string, string) (string, time.Time, error) {
			sendCalls++
			return "", time.Time{}, nil
		},
	}

	result, err := a.SendMedia(context.Background(), bridge.MediaRequest{
		Reader: strings.NewReader("png"),
		Size:   3,
	})
	if result != (bridge.SendResult{}) {
		t.Fatalf("SendMedia() result = %+v, want zero result", result)
	}
	failure, ok := asOpError(err)
	if !ok {
		t.Fatalf("SendMedia() error = %T %v, want bridge.OpError", err, err)
	}
	if failure.Class != bridge.FailureTransient ||
		failure.Dispatch != bridge.DispatchNotCalled ||
		failure.Operation != "send_media" ||
		failure.Fingerprint != "whatsapp_not_connected" ||
		!errors.Is(failure.Cause, whatsmeow.ErrNotConnected) {
		t.Fatalf("SendMedia() failure = %+v, want classified not-connected pre-call failure", failure)
	}
	if connectCalls != 0 {
		t.Fatalf("connect calls = %d, want zero", connectCalls)
	}
	if sendCalls != 0 {
		t.Fatalf("transport send calls = %d, want zero", sendCalls)
	}
}

func TestSendMediaBoundedSlurpAndSuccessMapping(t *testing.T) {
	acceptedAt := time.Date(2026, time.July, 13, 15, 4, 5, 0, time.UTC)
	var gotConversationID, gotFilename, gotMIME, gotCaption, gotReplyToID, gotRequestID string
	var gotData []byte
	a := &Adapter{
		accountID:  "whatsapp-primary",
		mediaReady: func() bool { return true },
		sendMediaRequest: func(conversationID string, data []byte, filename, mime, caption, replyToID, requestID string) (string, time.Time, error) {
			gotConversationID = conversationID
			gotData = append([]byte(nil), data...)
			gotFilename = filename
			gotMIME = mime
			gotCaption = caption
			gotReplyToID = replyToID
			gotRequestID = requestID
			return "raw-whatsapp-message-id", acceptedAt, nil
		},
	}

	result, err := a.SendMedia(context.Background(), bridge.MediaRequest{
		AccountID: "whatsapp-primary",
		Conversation: bridge.ConversationRef{
			RemoteID: "whatsapp:15551234567@s.whatsapp.net",
		},
		Reader:    strings.NewReader("png-bytes"),
		Size:      9,
		Filename:  "photo.png",
		MIME:      "image/png",
		Caption:   "look at this",
		ReplyTo:   &bridge.MessageRef{RemoteID: "whatsapp:reply-123"},
		RequestID: "outbox-request-123",
	})
	if err != nil {
		t.Fatalf("SendMedia() error = %v", err)
	}
	if result != (bridge.SendResult{
		RemoteMessageID: "raw-whatsapp-message-id",
		AcceptedAt:      acceptedAt,
		EchoExpected:    false,
	}) {
		t.Fatalf("SendMedia() result = %+v, want raw remote ID and transport timestamp", result)
	}
	if gotConversationID != "whatsapp:15551234567@s.whatsapp.net" ||
		string(gotData) != "png-bytes" ||
		gotFilename != "photo.png" ||
		gotMIME != "image/png" ||
		gotCaption != "look at this" ||
		gotReplyToID != "whatsapp:reply-123" ||
		gotRequestID != "outbox-request-123" {
		t.Fatalf("SendMediaRequest args = conversation=%q data=%q filename=%q mime=%q caption=%q reply=%q request=%q",
			gotConversationID, gotData, gotFilename, gotMIME, gotCaption, gotReplyToID, gotRequestID)
	}
}

func TestSendMediaRejectsReaderLengthMismatchBeforeTransport(t *testing.T) {
	tests := []struct {
		name string
		data string
		size int64
	}{
		{name: "reader longer than declared size", data: "four", size: 3},
		{name: "reader shorter than declared size", data: "to", size: 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var sendCalls int
			a := &Adapter{
				mediaReady: func() bool { return true },
				sendMediaRequest: func(string, []byte, string, string, string, string, string) (string, time.Time, error) {
					sendCalls++
					return "unexpected", time.Time{}, nil
				},
			}

			_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
				Reader: strings.NewReader(test.data),
				Size:   test.size,
			})
			failure, ok := asOpError(err)
			if !ok || failure.Class != bridge.FailureTransient ||
				failure.Dispatch != bridge.DispatchNotCalled ||
				failure.Operation != "send_media" ||
				failure.Fingerprint != "whatsapp_media_size_mismatch" {
				t.Fatalf("SendMedia() error = %v, want size-mismatch pre-call failure", err)
			}
			if sendCalls != 0 {
				t.Fatalf("transport send calls = %d, want zero", sendCalls)
			}
		})
	}
}

func TestSendMediaClassifiesReaderErrorAsNotDispatched(t *testing.T) {
	want := errors.New("blob read failed")
	a := &Adapter{
		mediaReady: func() bool { return true },
		sendMediaRequest: func(string, []byte, string, string, string, string, string) (string, time.Time, error) {
			t.Fatal("transport called after reader failure")
			return "", time.Time{}, nil
		},
	}

	_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
		Reader: errorReader{err: want},
		Size:   10,
	})
	failure, ok := asOpError(err)
	if !ok || failure.Class != bridge.FailureTransient ||
		failure.Dispatch != bridge.DispatchNotCalled ||
		failure.Fingerprint != "whatsapp_media_read_failed" ||
		!errors.Is(failure.Cause, want) {
		t.Fatalf("SendMedia() error = %v, want reader pre-call failure", err)
	}
}

func TestSendMediaTransportErrorClassification(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		wantClass       bridge.FailureClass
		wantDispatch    bridge.DispatchCertainty
		wantFingerprint string
	}{
		{
			name:            "connection disappeared before transport call",
			err:             fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsmeow.ErrNotConnected),
			wantClass:       bridge.FailureTransient,
			wantDispatch:    bridge.DispatchNotCalled,
			wantFingerprint: "whatsapp_not_connected",
		},
		{
			name:            "send returned not connected is uncertain",
			err:             fmt.Errorf("send WhatsApp media: %w", whatsmeow.ErrNotConnected),
			wantClass:       bridge.FailureTransient,
			wantDispatch:    "",
			wantFingerprint: "whatsapp_send_media_failed",
		},
		{
			name:            "upload failed before dispatch",
			err:             fmt.Errorf("%w: upload WhatsApp media: storage unavailable", whatsapplive.ErrSendNotDispatched),
			wantClass:       bridge.FailureTransient,
			wantDispatch:    bridge.DispatchNotCalled,
			wantFingerprint: "whatsapp_send_media_failed",
		},
		{
			name:            "send timeout is uncertain",
			err:             context.DeadlineExceeded,
			wantClass:       bridge.FailureTransient,
			wantDispatch:    "",
			wantFingerprint: "whatsapp_send_media_failed",
		},
		{
			name:            "ambiguous send error is uncertain",
			err:             errors.New("websocket closed while awaiting response"),
			wantClass:       bridge.FailureTransient,
			wantDispatch:    "",
			wantFingerprint: "whatsapp_send_media_failed",
		},
		{
			name:            "unsupported media before dispatch is terminal",
			err:             fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsapplive.ErrMediaUnsupported),
			wantClass:       bridge.FailureUnsupported,
			wantDispatch:    bridge.DispatchNotCalled,
			wantFingerprint: "whatsapp_media_unsupported",
		},
		{
			name:            "missing transcoder before dispatch is misconfigured",
			err:             fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsapplive.ErrMediaTranscoderUnavailable),
			wantClass:       bridge.FailureMisconfigured,
			wantDispatch:    bridge.DispatchNotCalled,
			wantFingerprint: "whatsapp_media_transcoder_unavailable",
		},
		{
			name:            "transient transcode error before dispatch stays retryable",
			err:             fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsapplive.ErrMediaTranscodeTransient),
			wantClass:       bridge.FailureTransient,
			wantDispatch:    bridge.DispatchNotCalled,
			wantFingerprint: "whatsapp_media_transcode_transient",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := &Adapter{
				mediaReady: func() bool { return true },
				sendMediaRequest: func(string, []byte, string, string, string, string, string) (string, time.Time, error) {
					return "", time.Time{}, test.err
				},
			}

			_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
				Reader: strings.NewReader("png"),
				Size:   3,
			})
			failure, ok := asOpError(err)
			if !ok || failure.Class != test.wantClass ||
				failure.Dispatch != test.wantDispatch ||
				failure.Operation != "send_media" ||
				failure.Fingerprint != test.wantFingerprint ||
				!errors.Is(failure.Cause, test.err) {
				t.Fatalf("SendMedia() error = %v, want class=%q dispatch=%q fingerprint=%q",
					err, test.wantClass, test.wantDispatch, test.wantFingerprint)
			}
		})
	}
}

// A media send failure must never retire the receive generation from the shim
// (the C4/C5/C6 lesson): a malformed conversation, a media-server 4xx, or an
// ambiguous transport error retrying every ~5s would otherwise bounce a healthy
// WhatsApp connection indefinitely — the throttle/ban vector the supervisor
// exists to prevent. Reconnect-worthy failures reach the adapter only through
// the transport core's guarded reportConnectionError -> OnConnectionError chain.
func TestSendMediaFailureDoesNotRetireReceiveGeneration(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{"ambiguous send failure", errors.New("ambiguous send failure")},
		{"not connected", fmt.Errorf("send WhatsApp media: %w", whatsmeow.ErrNotConnected)},
	} {
		t.Run(test.name, func(t *testing.T) {
			ready := make(chan struct{})
			close(ready)
			r := &run{
				ready:     ready,
				finish:    make(chan error, 1),
				admitting: true,
			}
			a := &Adapter{
				current:    r,
				mediaReady: func() bool { return true },
				sendMediaRequest: func(string, []byte, string, string, string, string, string) (string, time.Time, error) {
					return "", time.Time{}, test.err
				},
			}

			_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
				Reader: strings.NewReader("png"),
				Size:   3,
			})
			returnedFailure, ok := asOpError(err)
			if !ok || !errors.Is(returnedFailure.Cause, test.err) {
				t.Fatalf("SendMedia() error = %v, want classified transport failure", err)
			}
			select {
			case reported := <-r.finish:
				t.Fatalf("SendMedia() retired the receive generation with %v", reported)
			default:
			}
		})
	}
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestNewWiresSendMediaRequestContextAndPropagatesContext(t *testing.T) {
	wired := New("whatsapp-primary", &whatsapplive.Bridge{})
	if wired.sendMediaRequestContext == nil {
		t.Fatal("New() did not wire the retained SendMediaRequestContext method")
	}

	type ctxKey string
	const testKey ctxKey = "trace-id"
	wantCtx := context.WithValue(context.Background(), testKey, "media-ctx-42")
	acceptedAt := time.Date(2026, time.July, 13, 15, 4, 5, 0, time.UTC)

	var gotCtxVal any
	legacyCalled := false
	a := &Adapter{
		accountID:  "whatsapp-primary",
		mediaReady: func() bool { return true },
		sendMediaRequest: func(string, []byte, string, string, string, string, string) (string, time.Time, error) {
			legacyCalled = true
			return "", time.Time{}, errors.New("legacy seam must not be called when context seam is wired")
		},
		sendMediaRequestContext: func(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID, requestID string) (string, time.Time, error) {
			gotCtxVal = ctx.Value(testKey)
			if conversationID != "whatsapp:15551234567@s.whatsapp.net" || string(data) != "gif-data" || mime != "image/gif" || requestID != "req-ctx-1" {
				return "", time.Time{}, fmt.Errorf("unexpected args: conv=%q data=%q mime=%q req=%q", conversationID, data, mime, requestID)
			}
			return "wa-ctx-id", acceptedAt, nil
		},
	}

	res, err := a.SendMedia(wantCtx, bridge.MediaRequest{
		AccountID:    "whatsapp-primary",
		Conversation: bridge.ConversationRef{RemoteID: "whatsapp:15551234567@s.whatsapp.net"},
		Reader:       strings.NewReader("gif-data"),
		Size:         8,
		Filename:     "anim.gif",
		MIME:         "image/gif",
		RequestID:    "req-ctx-1",
	})
	if err != nil {
		t.Fatalf("SendMedia(): %v", err)
	}
	if legacyCalled {
		t.Fatal("legacy sendMediaRequest was called instead of sendMediaRequestContext")
	}
	if gotCtxVal != "media-ctx-42" {
		t.Fatalf("ctx value = %v, want media-ctx-42", gotCtxVal)
	}
	if res.RemoteMessageID != "wa-ctx-id" {
		t.Fatalf("RemoteMessageID = %q, want wa-ctx-id", res.RemoteMessageID)
	}
}

func TestEditMessageValidatesTargetWindowAndForwardsRequest(t *testing.T) {
	wired := New("whatsapp-primary", &whatsapplive.Bridge{})
	if wired.sendEditRequest == nil {
		t.Fatal("New() did not wire SendEditRequest")
	}
	if !wired.DeclaredCapabilities().EditMessage {
		t.Fatal("DeclaredCapabilities().EditMessage = false, want true")
	}

	fixedNow := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	var gotArgs []string
	a := &Adapter{
		accountID:  "whatsapp-primary",
		mediaReady: func() bool { return true },
		now:        func() time.Time { return fixedNow },
		sendEditRequest: func(conversationID, targetRemoteID, replyToID, body, requestID string) (time.Time, error) {
			gotArgs = []string{conversationID, targetRemoteID, replyToID, body, requestID}
			return fixedNow, nil
		},
	}

	res, err := a.EditMessage(context.Background(), bridge.EditRequest{
		AccountID:    "whatsapp-primary",
		Conversation: bridge.ConversationRef{RemoteID: "whatsapp:15551234567@s.whatsapp.net"},
		Target: bridge.MessageRef{
			RemoteID: "wa-msg-1",
			Outgoing: true,
			SentAt:   fixedNow.Add(-5 * time.Minute),
		},
		ReplyTo:   &bridge.MessageRef{RemoteID: "wa-reply-1"},
		Body:      "edited text",
		RequestID: "req-edit-1",
	})
	if err != nil {
		t.Fatalf("EditMessage(): %v", err)
	}
	if res.RemoteMessageID != "wa-msg-1" || !res.AcceptedAt.Equal(fixedNow) {
		t.Fatalf("result = %+v", res)
	}
	want := []string{"whatsapp:15551234567@s.whatsapp.net", "wa-msg-1", "wa-reply-1", "edited text", "req-edit-1"}
	if !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("sendEditRequest args = %v, want %v", gotArgs, want)
	}

	_, err = a.EditMessage(context.Background(), bridge.EditRequest{
		AccountID:    "whatsapp-primary",
		Conversation: bridge.ConversationRef{RemoteID: "whatsapp:15551234567@s.whatsapp.net"},
		Target: bridge.MessageRef{
			RemoteID: "wa-msg-old",
			Outgoing: true,
			SentAt:   fixedNow.Add(-16 * time.Minute),
		},
		Body: "too late",
	})
	var opErr bridge.OpError
	if !errors.As(err, &opErr) || opErr.Class != bridge.FailureUnsupported || opErr.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf("expired EditMessage() err = %+v, want unsupported not-dispatched OpError", err)
	}
}
