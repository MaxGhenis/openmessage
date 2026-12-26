package tools

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2wire"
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

func TestSendGroupMessageGuardsInV2AndLegacyModes(t *testing.T) {
	t.Run("rejects duplicate recipients with and without leading plus", func(t *testing.T) {
		prev := getOrCreateGoogleGroupConversationV2
		t.Cleanup(func() { getOrCreateGoogleGroupConversationV2 = prev })
		called := false
		getOrCreateGoogleGroupConversationV2 = func(_ *app.App, _ []string) (*gmproto.Conversation, error) {
			called = true
			return &gmproto.Conversation{ConversationID: "900", IsGroupChat: true}, nil
		}

		harness := newV2ToolHarness(t)
		deps := harness.deps
		deps.V2Primary = true
		handler := sendGroupMessageHandler(harness.app, &deps)

		for _, rawPhones := range []string{
			`["+15555550101", "+1 (555) 555-0101"]`,
			`["+15555550101", "15555550101"]`,
		} {
			req := v2ToolCall(map[string]any{
				"phone_numbers": rawPhones,
				"message":       "hello group",
			})
			result, err := handler(harness.ctx, req)
			if err != nil {
				t.Fatalf("handler(%s): %v", rawPhones, err)
			}
			if !result.IsError {
				t.Fatalf("expected error for duplicate numbers %s, got %+v", rawPhones, result)
			}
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

	t.Run("v2-primary rejects direct thread returned for group request", func(t *testing.T) {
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
		if !result.IsError {
			t.Fatalf("expected error when Google returned direct thread instead of group, got %+v", result)
		}
		convs, err := deps.V2Store.ListConversationsByRecency("google-primary")
		if err != nil {
			t.Fatalf("ListConversationsByRecency(): %v", err)
		}
		if len(convs) != 0 {
			t.Fatalf("expected 0 v2 conversations written on direct-thread rejection, got %+v", convs)
		}
		harness.sender.mu.Lock()
		defer harness.sender.mu.Unlock()
		if len(harness.sender.requests) != 0 {
			t.Fatalf("expected 0 sends on direct-thread rejection, got %d", len(harness.sender.requests))
		}
	})

	t.Run("pure legacy mode rejects empty id and direct thread with zero writes or sends", func(t *testing.T) {
		prevGet := getOrCreateGoogleGroupConversationLegacy
		prevSend := sendGoogleGroupMessageLegacy
		t.Cleanup(func() {
			getOrCreateGoogleGroupConversationLegacy = prevGet
			sendGoogleGroupMessageLegacy = prevSend
		})
		sendCalls := 0
		sendGoogleGroupMessageLegacy = func(_ context.Context, _ *client.Client, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
			sendCalls++
			return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
		}

		a := testApp(t)
		gen := a.BeginGoogleGeneration(&client.Client{})
		t.Cleanup(gen.Release)
		handler := sendGroupMessageHandler(a) // v2 == nil (pure legacy branch)

		for _, tc := range []struct {
			name string
			conv *gmproto.Conversation
		}{
			{name: "empty id", conv: &gmproto.Conversation{ConversationID: "", IsGroupChat: true}},
			{name: "direct thread", conv: &gmproto.Conversation{ConversationID: "9901", IsGroupChat: false}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				getOrCreateGoogleGroupConversationLegacy = func(_ context.Context, _ *client.Client, _ []string) (*gmproto.GetOrCreateConversationResponse, error) {
					return &gmproto.GetOrCreateConversationResponse{
						Status:       gmproto.GetOrCreateConversationResponse_SUCCESS,
						Conversation: tc.conv,
					}, nil
				}
				req := v2ToolCall(map[string]any{
					"phone_numbers": `["+15555550101", "+15555550102"]`,
					"message":       "hello group",
				})
				result, err := handler(context.Background(), req)
				if err != nil {
					t.Fatalf("handler: %v", err)
				}
				if !result.IsError {
					t.Fatalf("expected error result in pure legacy mode for %s, got %+v", tc.name, result)
				}
				if conv, err := a.Store.GetConversation(tc.conv.GetConversationID()); err == nil && conv != nil {
					t.Fatalf("expected no legacy conversation written for %s, got %+v", tc.name, conv)
				}
			})
		}
		if sendCalls != 0 {
			t.Fatalf("legacy sendCalls = %d, want 0", sendCalls)
		}
	})

	t.Run("v2-primary group dedup preserves verified E164 regardless of order and avoids partial displaced rebind", func(t *testing.T) {
		prev := getOrCreateGoogleGroupConversationV2
		t.Cleanup(func() { getOrCreateGoogleGroupConversationV2 = prev })

		harness := newV2ToolHarness(t,
			v2ToolSendStep{result: bridge.SendResult{RemoteMessageID: "gm-order-1"}},
			v2ToolSendStep{result: bridge.SendResult{RemoteMessageID: "gm-partial-2"}},
		)
		deps := harness.deps
		deps.V2Primary = true
		handler := sendGroupMessageHandler(harness.app, &deps)

		// 1. Plain digits BEFORE "+" form on a confirmed group with empty provider
		// participants must preserve the E.164 spellings and succeed.
		getOrCreateGoogleGroupConversationV2 = func(_ *app.App, phones []string) (*gmproto.Conversation, error) {
			if len(phones) != 2 || phones[0] != "+15555550101" || phones[1] != "+15555550102" {
				t.Errorf("deduped phones = %v, want [+15555550101 +15555550102]", phones)
			}
			return &gmproto.Conversation{
				ConversationID: "grp-empty-peers",
				IsGroupChat:    true,
			}, nil
		}
		req := v2ToolCall(map[string]any{
			"phone_numbers": `["15555550101", "+15555550101", "15555550102", "+15555550102"]`,
			"message":       "order independent",
		})
		result, err := handler(harness.ctx, req)
		if err != nil {
			t.Fatalf("handler(order): %v", err)
		}
		if result.IsError {
			t.Fatalf("expected order-independent E164 dedup to succeed, got error: %+v", result)
		}

		// 2. Displace a 2-member group [A, B], then attempt to send to a 3-member
		// group [A, B, C] where Google returns C in local format ("555-0106") OR
		// omits C completely. Both must fail closed (error, 0 DB writes, 0 sends,
		// displaced [A, B] untouched) so no partial group row is ever seeded.
		displacedOrig, err := v2wire.EnsureConversation(deps.V2Store, v2wire.ConversationSeed{
			Platform:             "sms",
			RemoteConversationID: "grp-ab-old",
			Title:                "AB Old",
			IsGroup:              true,
			Participants: []v2wire.ParticipantSeed{
				{Raw: "+15555550101", Name: "Alice"},
				{Raw: "+15555550102", Name: "Bob"},
			},
		})
		if err != nil {
			t.Fatalf("EnsureConversation(grp-ab-old): %v", err)
		}
		if _, err := deps.V2Store.DisplaceConversationRemoteID("google-primary", "grp-ab-old", 2000); err != nil {
			t.Fatalf("DisplaceConversationRemoteID(): %v", err)
		}
		for _, tc := range []struct {
			name string
			conv *gmproto.Conversation
		}{
			{
				name: "ambiguous local member",
				conv: &gmproto.Conversation{
					ConversationID: "grp-abc-local",
					IsGroupChat:    true,
					Participants: []*gmproto.Participant{
						{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15555550101"}},
						{FullName: "Bob", ID: &gmproto.SmallInfo{Number: "+15555550102"}},
						{FullName: "Carol", ID: &gmproto.SmallInfo{Number: "555-0106"}},
					},
				},
			},
			{
				name: "whitespace ID.Number with E.164 FormattedNumber",
				conv: &gmproto.Conversation{
					ConversationID: "grp-abc-whitespace",
					IsGroupChat:    true,
					Participants: []*gmproto.Participant{
						{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15555550101"}},
						{FullName: "Bob", ID: &gmproto.SmallInfo{Number: "+15555550102"}},
						{FullName: "Carol", ID: &gmproto.SmallInfo{Number: "   "}, FormattedNumber: "+15555550106"},
					},
				},
			},
			{
				name: "omitted requested member",
				conv: &gmproto.Conversation{
					ConversationID: "grp-abc-omitted",
					IsGroupChat:    true,
					Participants: []*gmproto.Participant{
						{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15555550101"}},
						{FullName: "Bob", ID: &gmproto.SmallInfo{Number: "+15555550102"}},
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				getOrCreateGoogleGroupConversationV2 = func(_ *app.App, _ []string) (*gmproto.Conversation, error) {
					return tc.conv, nil
				}
				partialReq := v2ToolCall(map[string]any{
					"phone_numbers": `["+15555550101", "+15555550102", "+15555550106"]`,
					"message":       "hello abc",
				})
				partialRes, err := handler(harness.ctx, partialReq)
				if err != nil {
					t.Fatalf("handler(%s): %v", tc.name, err)
				}
				if !partialRes.IsError {
					t.Fatalf("expected fail-closed error for %s, got %+v", tc.name, partialRes)
				}
				if _, err := deps.V2Store.GetConversationByRemote("google-primary", tc.conv.GetConversationID()); err == nil {
					t.Fatalf("expected no partial group row written for %s", tc.name)
				}
			})
		}
		harness.sender.mu.Lock()
		sentCount := len(harness.sender.requests)
		harness.sender.mu.Unlock()
		if sentCount != 1 {
			t.Fatalf("sentCount = %d, want only the 1 valid order-independent send (0 sends from rejected group cases)", sentCount)
		}
		stillOrig, err := deps.V2Store.GetConversation(displacedOrig.ConversationID)
		if err != nil {
			t.Fatalf("GetConversation(displacedOrig): %v", err)
		}
		if !strings.HasPrefix(stillOrig.RemoteConversationID, sqlite.DisplacedRemoteIDPrefix) {
			t.Fatalf("displacedOrig remote ID = %q, want still displaced", stillOrig.RemoteConversationID)
		}
	})
}

func TestSendMessageInProcessV2PrimaryWhatsAppNormalizesPeerToE164(t *testing.T) {
	harness := newV2ToolHarness(t, v2ToolSendStep{
		result: bridge.SendResult{RemoteMessageID: "wa-remote-1"},
	})
	deps := harness.deps
	deps.V2Primary = true
	handler := sendMessageHandler(harness.app, &deps)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"recipient": "15555550105.0:2@s.whatsapp.net",
		"platform":  "whatsapp",
		"message":   "hello",
	}
	_, _ = handler(harness.ctx, req)
	wantV2ID := v2keys.DeriveID("conversation", "whatsapp-primary", "whatsapp:15555550105@s.whatsapp.net")
	peers, err := deps.V2Store.ListConversationPeerIdentities("whatsapp-primary", wantV2ID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 1 || peers[0].Kind != sqlite.IdentityKind("e164") || peers[0].CanonicalValue != "+15555550105" {
		t.Fatalf("whatsapp peers = %+v, want e164 +15555550105", peers)
	}
}

// A chat can be stored with nobody in it. Sending to the number adds the person
// the phone names, but not while it also lists somebody without an address.
func TestEnsureV2GoogleConversationAddsThePersonToAChatStoredWithNobody(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: "chat", AccountID: "google-primary", RemoteConversationID: "3106",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	people := func() int {
		t.Helper()
		peers, err := store.ListConversationPeerIdentities("google-primary", "chat")
		if err != nil {
			t.Fatal(err)
		}
		return len(peers)
	}
	alex := []*gmproto.Participant{
		{IsMe: true, ID: &gmproto.SmallInfo{Number: "+15555550199"}},
		{FullName: "Alex Rivera", ID: &gmproto.SmallInfo{Number: "+15555550101"}},
	}
	phone := &gmproto.Conversation{ConversationID: "3106", Participants: append(slices.Clone(alex), &gmproto.Participant{FullName: "Sam"})}
	deps := &V2Dependencies{V2Store: store}
	if _, err := ensureV2GoogleConversation(t.Context(), deps, phone, "+15555550101"); !errors.Is(err, sqlite.ErrConversationBindingConflict) || people() != 0 {
		t.Fatalf("with somebody without an address = %v and %d people, want ErrConversationBindingConflict and nobody", err, people())
	}
	phone.Participants = alex
	if id, err := ensureV2GoogleConversation(t.Context(), deps, phone, "+15555550101"); err != nil || id != "chat" || people() != 1 {
		t.Fatalf("with one person = %q, %v and %d people, want the stored chat and one", id, err, people())
	}
}
