package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSendMessageInProcessV2PrimaryEnsuresAndDeliversBrandNewSMS(t *testing.T) {
	prev := getOrCreateGoogleConversation
	t.Cleanup(func() { getOrCreateGoogleConversation = prev })
	getOrCreateGoogleConversation = func(_ *app.App, phone string) (*gmproto.Conversation, error) {
		return &gmproto.Conversation{
			ConversationID: "3105",
			Name:           "Alex Rivera",
			Participants: []*gmproto.Participant{{
				FullName:        "Alex Rivera",
				FormattedNumber: phone,
				ID:              &gmproto.SmallInfo{Number: phone},
			}},
		}, nil
	}

	harness := newV2ToolHarness(t, v2ToolSendStep{
		result: bridge.SendResult{RemoteMessageID: "gm-remote-1"},
	})
	deps := harness.deps
	deps.V2Primary = true
	handler := sendMessageHandler(harness.app, &deps)

	req := v2ToolCall(map[string]any{
		"recipient": "+15555550101",
		"message":   "See you at 6pm",
	})
	result, err := handler(harness.ctx, req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected confirmed v2 send, got error result: %+v", result)
	}
	payload := structuredMap(t, result)
	if payload["ok"] != true || payload["remote_message_id"] != "gm-remote-1" {
		t.Fatalf("payload = %v, want confirmed delivery gm-remote-1", payload)
	}

	wantV2ID := v2keys.DeriveID("conversation", "google-primary", "3105")
	conv, err := deps.V2Store.GetConversation(wantV2ID)
	if err != nil {
		t.Fatalf("v2Store.GetConversation(%q): %v", wantV2ID, err)
	}
	if conv.RemoteConversationID != "3105" {
		t.Fatalf("remote_conversation_id = %q, want 3105", conv.RemoteConversationID)
	}

	harness.sender.mu.Lock()
	defer harness.sender.mu.Unlock()
	if len(harness.sender.requests) != 1 || harness.sender.requests[0].Conversation.RemoteID != "3105" {
		t.Fatalf("sender requests = %+v, want 1 request to remote 3105", harness.sender.requests)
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

	req := v2ToolCall(map[string]any{
		"recipient": "+15555550101",
		"message":   "hello",
	})
	result, err := handler(harness.ctx, req)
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
	harness.sender.mu.Lock()
	defer harness.sender.mu.Unlock()
	if len(harness.sender.requests) != 0 {
		t.Fatalf("expected 0 send requests, got %d", len(harness.sender.requests))
	}
}

func TestSendGroupMessageEmptyIDAndDistinctRecipientGuards(t *testing.T) {
	t.Run("rejects duplicate recipients before calling Google", func(t *testing.T) {
		prev := getOrCreateGoogleGroupConversationV2
		t.Cleanup(func() { getOrCreateGoogleGroupConversationV2 = prev })
		called := false
		getOrCreateGoogleGroupConversationV2 = func(_ *app.App, _ []string) (*gmproto.Conversation, error) {
			called = true
			return &gmproto.Conversation{ConversationID: "900"}, nil
		}

		harness := newV2ToolHarness(t)
		deps := harness.deps
		deps.V2Primary = true
		handler := sendGroupMessageHandler(harness.app, &deps)

		req := v2ToolCall(map[string]any{
			"phone_numbers": `["+15555550101", "+1 (555) 555-0101"]`,
			"message":       "hello group",
		})
		result, err := handler(harness.ctx, req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !result.IsError {
			t.Fatalf("expected error for duplicate numbers, got %+v", result)
		}
		if called {
			t.Fatal("Google GetOrCreateConversation must not be called for <2 distinct numbers")
		}
	})

	t.Run("v2-primary empty conversation id does not write or send", func(t *testing.T) {
		prev := getOrCreateGoogleGroupConversationV2
		t.Cleanup(func() { getOrCreateGoogleGroupConversationV2 = prev })
		getOrCreateGoogleGroupConversationV2 = func(_ *app.App, _ []string) (*gmproto.Conversation, error) {
			return &gmproto.Conversation{ConversationID: "   ", IsGroupChat: true}, nil
		}

		harness := newV2ToolHarness(t)
		deps := harness.deps
		deps.V2Primary = true
		handler := sendGroupMessageHandler(harness.app, &deps)

		req := v2ToolCall(map[string]any{
			"phone_numbers": `["+15555550101", "+15555550102"]`,
			"message":       "hello group",
		})
		result, err := handler(harness.ctx, req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !result.IsError {
			t.Fatalf("expected error for empty group conversation_id, got %+v", result)
		}
		convs, err := deps.V2Store.ListConversationsByRecency("google-primary")
		if err != nil {
			t.Fatalf("ListConversationsByRecency(): %v", err)
		}
		if len(convs) != 0 {
			t.Fatalf("expected 0 v2 conversations written, got %+v", convs)
		}
		harness.sender.mu.Lock()
		defer harness.sender.mu.Unlock()
		if len(harness.sender.requests) != 0 {
			t.Fatalf("expected 0 sends, got %d", len(harness.sender.requests))
		}
	})

	t.Run("v2-non-primary empty conversation id does not write or send", func(t *testing.T) {
		prev := getOrCreateGoogleGroupConversationV2
		t.Cleanup(func() { getOrCreateGoogleGroupConversationV2 = prev })
		getOrCreateGoogleGroupConversationV2 = func(_ *app.App, _ []string) (*gmproto.Conversation, error) {
			return &gmproto.Conversation{ConversationID: ""}, nil
		}

		harness := newV2ToolHarness(t)
		deps := harness.deps
		deps.V2Primary = false
		handler := sendGroupMessageHandler(harness.app, &deps)

		req := v2ToolCall(map[string]any{
			"phone_numbers": `["+15555550101", "+15555550102"]`,
			"message":       "hello group",
		})
		result, err := handler(harness.ctx, req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !result.IsError {
			t.Fatalf("expected error for empty group conversation_id, got %+v", result)
		}
		if conv, err := harness.app.Store.GetConversation(""); err == nil && conv != nil {
			t.Fatalf("expected no empty conversation written to legacy store, got %+v", conv)
		}
		harness.sender.mu.Lock()
		defer harness.sender.mu.Unlock()
		if len(harness.sender.requests) != 0 {
			t.Fatalf("expected 0 sends, got %d", len(harness.sender.requests))
		}
	})

	t.Run("v2-primary preserves confirmed direct kind from Google", func(t *testing.T) {
		prev := getOrCreateGoogleGroupConversationV2
		t.Cleanup(func() { getOrCreateGoogleGroupConversationV2 = prev })
		getOrCreateGoogleGroupConversationV2 = func(_ *app.App, _ []string) (*gmproto.Conversation, error) {
			return &gmproto.Conversation{
				ConversationID: "8801",
				IsGroupChat:    false,
				Participants: []*gmproto.Participant{{
					FullName: "Jordan Lee",
					ID:       &gmproto.SmallInfo{Number: "+15555550102"},
				}},
			}, nil
		}

		harness := newV2ToolHarness(t, v2ToolSendStep{
			result: bridge.SendResult{RemoteMessageID: "gm-group-1"},
		})
		deps := harness.deps
		deps.V2Primary = true
		handler := sendGroupMessageHandler(harness.app, &deps)

		req := v2ToolCall(map[string]any{
			"phone_numbers": `["+15555550101", "+15555550102"]`,
			"message":       "hello",
		})
		result, err := handler(harness.ctx, req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if result.IsError {
			t.Fatalf("expected confirmed send, got %+v", result)
		}
		wantV2ID := v2keys.DeriveID("conversation", "google-primary", "8801")
		conv, err := deps.V2Store.GetConversation(wantV2ID)
		if err != nil {
			t.Fatalf("GetConversation(): %v", err)
		}
		if conv.Kind != sqlite.ConversationKindDirect {
			t.Fatalf("conv.Kind = %q, want direct (confirmed by Google)", conv.Kind)
		}
	})
}

func TestSendMessageInProcessV2PrimaryWhatsAppNormalizesPeerToE164(t *testing.T) {
	harness := newV2ToolHarness(t, v2ToolSendStep{
		result: bridge.SendResult{RemoteMessageID: "wa-remote-1"},
	})
	// Route whatsapp-primary through the harness registry.
	waRegistry := &v2ToolRegistry{
		accountID: "whatsapp-primary",
		text:      harness.sender,
		media:     harness.media,
	}
	_ = waRegistry // verified directly via EnsureConversation in v2wire tests; verify sendMessageHandler creates e164 peer:
	deps := harness.deps
	deps.V2Primary = true
	handler := sendMessageHandler(harness.app, &deps)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"recipient": "+15555550105",
		"platform":  "whatsapp",
		"message":   "hello",
	}
	// Send will hit ErrUnsupported on the google-only harness registry, AFTER
	// ensuring the v2 conversation — verify the persisted peer identity is e164.
	_, _ = handler(harness.ctx, req)
	wantV2ID := v2keys.DeriveID("conversation", "whatsapp-primary", "whatsapp:15555550105@s.whatsapp.net")
	peers, err := deps.V2Store.ListConversationPeerIdentities("whatsapp-primary", wantV2ID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 1 || peers[0].Kind != sqlite.IdentityKindE164 || peers[0].CanonicalValue != "+15555550105" {
		t.Fatalf("whatsapp peers = %+v, want e164 +15555550105", peers)
	}
}
