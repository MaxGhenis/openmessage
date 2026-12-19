package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func TestEventPayloadInvariant(t *testing.T) {
	tests := []struct {
		name  string
		event Event
	}{
		{
			name:  "conversation",
			event: Event{Kind: EventConversation, Conversation: &ConversationEvent{}},
		},
		{
			name:  "message",
			event: Event{Kind: EventMessage, Message: &MessageEvent{}},
		},
		{
			name:  "message mutation",
			event: Event{Kind: EventMessageMutation, MessageMutation: &MessageMutationEvent{}},
		},
		{
			name:  "reaction",
			event: Event{Kind: EventReaction, Reaction: &ReactionEvent{}},
		},
		{
			name:  "receipt",
			event: Event{Kind: EventReceipt, Receipt: &ReceiptEvent{}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !validEvent(tt.event) {
				t.Fatalf("validEvent(%+v) = false, want true", tt.event)
			}
		})
	}

	invalid := []Event{
		{Kind: EventMessage},
		{Kind: EventMessage, Conversation: &ConversationEvent{}},
		{Kind: EventMessage, Message: &MessageEvent{}, Receipt: &ReceiptEvent{}},
	}
	for _, event := range invalid {
		if validEvent(event) {
			t.Fatalf("validEvent(%+v) = true, want false", event)
		}
	}
}

func validEvent(event Event) bool {
	payloadCount := 0
	for _, present := range []bool{
		event.Conversation != nil,
		event.Message != nil,
		event.MessageMutation != nil,
		event.Reaction != nil,
		event.Receipt != nil,
	} {
		if present {
			payloadCount++
		}
	}

	if payloadCount != 1 {
		return false
	}

	switch event.Kind {
	case EventConversation:
		return event.Conversation != nil
	case EventMessage:
		return event.Message != nil
	case EventMessageMutation:
		return event.MessageMutation != nil
	case EventReaction:
		return event.Reaction != nil
	case EventReceipt:
		return event.Receipt != nil
	default:
		return false
	}
}

func TestOpErrorError(t *testing.T) {
	tests := []struct {
		name string
		err  OpError
		want string
	}{
		{
			name: "with cause",
			err: OpError{
				Class:     FailureRateLimited,
				Operation: "send_text",
				Cause:     errors.New("server busy"),
			},
			want: "send_text: rate_limited: server busy",
		},
		{
			name: "without cause",
			err: OpError{
				Class:     FailureUnsupported,
				Operation: "send_media",
			},
			want: "send_media: unsupported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Fatalf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOpErrorUnwrap(t *testing.T) {
	wrapped := fmt.Errorf("download: %w", OpError{
		Class:     FailureTransient,
		Operation: "download_media",
		Cause:     context.Canceled,
	})
	if !errors.Is(wrapped, context.Canceled) {
		t.Fatalf("errors.Is(wrapped, context.Canceled) = false, want true")
	}
	var opErr OpError
	if !errors.As(wrapped, &opErr) || opErr.Operation != "download_media" {
		t.Fatalf("errors.As(wrapped, &OpError) = %+v, want download_media", opErr)
	}
	if got := (OpError{Class: FailureUnsupported, Operation: "send_text"}).Unwrap(); got != nil {
		t.Fatalf("Unwrap() with nil cause = %v, want nil", got)
	}
}

func TestCapabilitySetJSONRoundTrip(t *testing.T) {
	want := CapabilitySet{
		StartConversation: true,
		TextSend:          true,
		MediaSend:         true,
		Reactions:         true,
		ReadReceipts:      true,
		PairQR:            true,
		PairPhone:         true,
		MediaDownload:     true,
		EditMessage:       true,
	}

	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	const wantJSON = `{"start_conversation":true,"text_send":true,"media_send":true,"reactions":true,"read_receipts":true,"pair_qr":true,"pair_phone":true,"media_download":true,"edit_message":true}`
	if string(encoded) != wantJSON {
		t.Fatalf("json.Marshal() = %s, want %s", encoded, wantJSON)
	}

	var got CapabilitySet
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

func TestClassifySendEvidenceAndAwaitingRetry(t *testing.T) {
	cases := []struct {
		status       string
		wantEvidence string
		wantSending  bool
		wantRetrying bool
		wantNonEdit  bool
	}{
		{"OUTGOING_COMPLETE", SendEvidenceDelivered, false, false, false},
		{"OUTGOING_DELIVERED", SendEvidenceDelivered, false, false, false},
		{"OUTGOING_DISPLAYED", SendEvidenceDelivered, false, false, false},
		{"delivered", SendEvidenceDelivered, false, false, false},
		{"read", SendEvidenceDelivered, false, false, false},
		{"OUTGOING_SENT", SendEvidenceNone, false, false, false},
		{"sent", SendEvidenceNone, false, false, false},
		{"", SendEvidenceNone, false, false, false},
		{"OUTGOING_SENDING", SendEvidenceSending, true, false, true},
		{"OUTGOING_RESENDING", SendEvidenceSending, true, true, true},
		{"OUTGOING_AWAITING_RETRY", SendEvidenceSending, true, true, true},
		{"OUTGOING_NOT_DELIVERED_YET", SendEvidenceSending, true, true, true},
		{"OUTGOING_FAILED_GENERIC", SendEvidenceFailed, false, false, true},
		{"OUTGOING_CANCELED", SendEvidenceFailed, false, false, true},
		{"failed", SendEvidenceFailed, false, false, true},
	}
	for _, tc := range cases {
		if got := ClassifySendEvidence(tc.status); got != tc.wantEvidence {
			t.Fatalf("ClassifySendEvidence(%q) = %q, want %q", tc.status, got, tc.wantEvidence)
		}
		if got := IsSendingSendStatus(tc.status); got != tc.wantSending {
			t.Fatalf("IsSendingSendStatus(%q) = %v, want %v", tc.status, got, tc.wantSending)
		}
		if got := IsRetryingSendStatus(tc.status); got != tc.wantRetrying {
			t.Fatalf("IsRetryingSendStatus(%q) = %v, want %v", tc.status, got, tc.wantRetrying)
		}
		if got := IsNonEditableSendStatus(tc.status); got != tc.wantNonEdit {
			t.Fatalf("IsNonEditableSendStatus(%q) = %v, want %v", tc.status, got, tc.wantNonEdit)
		}
	}
}
