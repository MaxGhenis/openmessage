package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/client"
)

func testGroupConversation(convID string) *gmproto.Conversation {
	return &gmproto.Conversation{
		ConversationID:       convID,
		Name:                 "Alice, Bob",
		IsGroupChat:          true,
		DefaultOutgoingID:    "2",
		LastMessageTimestamp: 1_700_000_000_000_000,
		Participants: []*gmproto.Participant{
			{
				IsMe:     true,
				FullName: "Me",
				ID:       &gmproto.SmallInfo{ParticipantID: "2", Number: "+15550009999"},
				SimPayload: &gmproto.SIMPayload{
					Two:       2,
					SIMNumber: 3,
				},
			},
			{FullName: "Alice", ID: &gmproto.SmallInfo{ParticipantID: "10", Number: "+15550101001"}},
			{FullName: "Bob", ID: &gmproto.SmallInfo{ParticipantID: "11", Number: "+15550101002"}},
		},
	}
}

func TestSendGroupMessageLegacyUpsertsConversationAndExtractsSIM(t *testing.T) {
	prevGet := getOrCreateGoogleGroupConversationLegacy
	prevSend := sendGoogleGroupMessageLegacy
	prevBackoff := groupSendRetryBackoff
	t.Cleanup(func() {
		getOrCreateGoogleGroupConversationLegacy = prevGet
		sendGoogleGroupMessageLegacy = prevSend
		groupSendRetryBackoff = prevBackoff
	})
	groupSendRetryBackoff = []time.Duration{0, 0}

	a := testApp(t)
	gen := a.BeginGoogleGeneration(&client.Client{})
	t.Cleanup(gen.Release)

	getOrCreateGoogleGroupConversationLegacy = func(_ context.Context, _ *client.Client, _ []string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status:       gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: testGroupConversation("grp-101"),
		}, nil
	}

	var captured *gmproto.SendMessageRequest
	sendGoogleGroupMessageLegacy = func(_ context.Context, _ *client.Client, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		captured = payload
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}

	handler := sendGroupMessageHandler(a)
	result, err := handler(context.Background(), v2ToolCall(map[string]any{
		"phone_numbers": `["+15550101001", "+15550101002"]`,
		"message":       "hello group",
	}))
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected tool error: %s", resultText(t, result))
	}
	if captured == nil {
		t.Fatal("expected SendMessage payload")
	}
	if captured.GetMessagePayload().GetParticipantID() != "+15550009999" {
		t.Errorf("ParticipantID = %q, want %q", captured.GetMessagePayload().GetParticipantID(), "+15550009999")
	}
	if captured.GetSIMPayload().GetSIMNumber() != 3 {
		t.Errorf("SIMPayload.SIMNumber = %d, want 3", captured.GetSIMPayload().GetSIMNumber())
	}

	conv, err := a.Store.GetConversation("grp-101")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if conv == nil || !conv.IsGroup {
		t.Fatalf("persisted conversation = %+v, want group conversation grp-101", conv)
	}
}

func TestSendGroupMessageLegacyRetriesTransientFailure3(t *testing.T) {
	prevGet := getOrCreateGoogleGroupConversationLegacy
	prevSend := sendGoogleGroupMessageLegacy
	prevBackoff := groupSendRetryBackoff
	t.Cleanup(func() {
		getOrCreateGoogleGroupConversationLegacy = prevGet
		sendGoogleGroupMessageLegacy = prevSend
		groupSendRetryBackoff = prevBackoff
	})
	groupSendRetryBackoff = []time.Duration{0, 0}

	a := testApp(t)
	gen := a.BeginGoogleGeneration(&client.Client{})
	t.Cleanup(gen.Release)

	getOrCreateGoogleGroupConversationLegacy = func(_ context.Context, _ *client.Client, _ []string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status:       gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: testGroupConversation("grp-102"),
		}, nil
	}

	attempts := 0
	sendGoogleGroupMessageLegacy = func(_ context.Context, _ *client.Client, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		attempts++
		if attempts == 1 {
			return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_3}, nil
		}
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}

	handler := sendGroupMessageHandler(a)
	result, err := handler(context.Background(), v2ToolCall(map[string]any{
		"phone_numbers": `["+15550101001", "+15550101002"]`,
		"message":       "retry test",
	}))
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success after transient retry, got error: %s", resultText(t, result))
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestSendGroupMessageLegacyPersistsConversationEvenWhenSendFails(t *testing.T) {
	prevGet := getOrCreateGoogleGroupConversationLegacy
	prevSend := sendGoogleGroupMessageLegacy
	prevBackoff := groupSendRetryBackoff
	t.Cleanup(func() {
		getOrCreateGoogleGroupConversationLegacy = prevGet
		sendGoogleGroupMessageLegacy = prevSend
		groupSendRetryBackoff = prevBackoff
	})
	groupSendRetryBackoff = []time.Duration{0, 0}

	a := testApp(t)
	gen := a.BeginGoogleGeneration(&client.Client{})
	t.Cleanup(gen.Release)

	getOrCreateGoogleGroupConversationLegacy = func(_ context.Context, _ *client.Client, _ []string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status:       gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: testGroupConversation("grp-103"),
		}, nil
	}

	attempts := 0
	sendGoogleGroupMessageLegacy = func(_ context.Context, _ *client.Client, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		attempts++
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_3}, nil
	}

	handler := sendGroupMessageHandler(a)
	result, err := handler(context.Background(), v2ToolCall(map[string]any{
		"phone_numbers": `["+15550101001", "+15550101002"]`,
		"message":       "will fail",
	}))
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if !result.IsError || !strings.Contains(resultText(t, result), "FAILURE_3") {
		t.Fatalf("expected FAILURE_3 error, got isError=%v text=%q", result.IsError, resultText(t, result))
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", attempts)
	}

	// Group conversation should remain persisted so callers can inspect or retry via send_to_conversation.
	conv, err := a.Store.GetConversation("grp-103")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if conv == nil || !conv.IsGroup {
		t.Fatalf("expected grp-103 to be persisted locally after send failure, got %+v", conv)
	}
}
