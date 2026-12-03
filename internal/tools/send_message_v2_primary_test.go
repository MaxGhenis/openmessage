package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSendMessageInProcessV2PrimaryEnsuresBrandNewSMS(t *testing.T) {
	prev := getOrCreateGoogleConversation
	t.Cleanup(func() { getOrCreateGoogleConversation = prev })
	getOrCreateGoogleConversation = func(_ *app.App, phone string) (*gmproto.Conversation, error) {
		return &gmproto.Conversation{
			ConversationID: "3105",
			Name:           "David Charron",
			Participants: []*gmproto.Participant{{
				FullName:        "David Charron",
				FormattedNumber: phone,
				ID:              &gmproto.SmallInfo{Number: phone},
			}},
		}, nil
	}

	harness := newV2ToolHarness(t)
	deps := harness.deps
	deps.V2Primary = true
	handler := sendMessageHandler(harness.app, &deps)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"recipient": "+15105049554",
		"message":   "See you at 6pm",
	}
	result, err := handler(ctx, req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected enqueued v2 send, got error result: %+v", result)
	}

	wantV2ID := v2keys.DeriveID("conversation", "google-primary", "3105")
	conv, err := deps.V2Store.GetConversation(wantV2ID)
	if err != nil {
		t.Fatalf("v2Store.GetConversation(%q): %v", wantV2ID, err)
	}
	if conv.RemoteConversationID != "3105" {
		t.Fatalf("remote_conversation_id = %q, want 3105", conv.RemoteConversationID)
	}
}

func TestSendMessageRejectsEmptyGoogleConversationID(t *testing.T) {
	prev := getOrCreateGoogleConversation
	t.Cleanup(func() { getOrCreateGoogleConversation = prev })
	getOrCreateGoogleConversation = func(_ *app.App, _ string) (*gmproto.Conversation, error) {
		return &gmproto.Conversation{ConversationID: ""}, nil
	}

	harness := newV2ToolHarness(t)
	deps := harness.deps
	deps.V2Primary = true
	handler := sendMessageHandler(harness.app, &deps)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"recipient": "+15105049554",
		"message":   "hello",
	}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected error for empty Google conversation_id, got %+v", result)
	}
	payload := structuredMap(t, result)
	if msg, _ := payload["error"].(string); !strings.Contains(msg, "no conversation ID") {
		t.Fatalf("error = %q, want no conversation ID", msg)
	}
}
