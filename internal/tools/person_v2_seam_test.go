package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// The person tools against a real v2 store, on the shape the fakes can only
// imitate: a titleless direct thread whose self participant sorts before the
// peer (ListParticipants orders by identity_id). The label must name the
// peer, never the account owner.
func TestPersonToolsLabelTitlelessV2DirectThreadByPeer(t *testing.T) {
	a := testApp(t)
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: "wa-account", BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: "conv-direct", AccountID: "wa-account", RemoteConversationID: "remote-direct",
		Kind: sqlite.ConversationKindDirect, Title: "", NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", LastMessageAtMS: now, CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	for _, identity := range []sqlite.Identity{
		{IdentityID: "identity-aaa-self", AccountID: "wa-account", Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009999", RawValue: "+15550009999", DisplayName: "Me", IsSelf: true,
			MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now},
		{IdentityID: "identity-zzz-peer", AccountID: "wa-account", Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550000001", RawValue: "+15550000001", DisplayName: "Real Peer",
			MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now},
	} {
		if err := store.UpsertIdentity(identity); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", identity.IdentityID, err)
		}
	}
	if err := store.ReplaceConversationParticipants("conv-direct", []sqlite.ConversationParticipant{
		{AccountID: "wa-account", ConversationID: "conv-direct", IdentityID: "identity-aaa-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "wa-account", ConversationID: "conv-direct", IdentityID: "identity-zzz-peer", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(): %v", err)
	}
	messages, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	peerID := "identity-zzz-peer"
	if err := messages.ImportMessage(context.Background(), sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "msg-1", ConversationID: "conv-direct", AccountID: "wa-account", RemoteMessageID: "remote-msg-1",
		SenderIdentityID: &peerID, Direction: sqlite.MessageDirectionIncoming, Body: "hello from the peer",
		State: sqlite.MessageStateActive, OccurredAtMS: now,
	}}); err != nil {
		t.Fatalf("ImportMessage(): %v", err)
	}

	options := Options{Reads: v2read.New(store), V2Primary: true}
	for name, handler := range map[string]func() (string, error){
		"get_person_messages": func() (string, error) {
			result, err := getPersonMessagesHandler(a, options)(context.Background(), toolRequest(map[string]any{"name": "real peer"}))
			if err != nil {
				return "", err
			}
			return resultText(t, result), nil
		},
		"get_person_messages_range": func() (string, error) {
			day := time.UnixMilli(now)
			result, err := getPersonMessagesRangeHandler(a, options)(context.Background(), toolRequest(map[string]any{
				"name":   "real peer",
				"after":  day.Add(-24 * time.Hour).Format("2006-01-02"),
				"before": day.Add(24 * time.Hour).Format("2006-01-02"),
			}))
			if err != nil {
				return "", err
			}
			return resultText(t, result), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			text, err := handler()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text, "hello from the peer") {
				t.Fatalf("%s did not serve the v2 message: %q", name, text)
			}
			if !strings.Contains(text, "Real Peer [whatsapp]") {
				t.Fatalf("%s did not label the titleless thread by its peer: %q", name, text)
			}
			if strings.Contains(text, "Me [whatsapp]") || strings.Contains(text, "+15550009999 [whatsapp]") {
				t.Fatalf("%s labelled the thread with the account owner: %q", name, text)
			}
		})
	}
}

func TestPersonToolsFindNumberTitledV2DirectChatViaLegacyAddressBook(t *testing.T) {
	a := testApp(t)
	if err := a.Store.UpsertContact(&db.Contact{
		ContactID: "contact-alex",
		Name:      "Alex Example",
		Number:    "+1 (555) 000-1111",
	}); err != nil {
		t.Fatalf("UpsertContact(): %v", err)
	}

	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: "wa-account", BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}

	for _, identity := range []sqlite.Identity{
		{IdentityID: "id-self", AccountID: "wa-account", Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009999", RawValue: "+15550009999", DisplayName: "Me", IsSelf: true,
			MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now},
		{IdentityID: "id-alex", AccountID: "wa-account", Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "",
			MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now},
		{IdentityID: "id-other", AccountID: "wa-account", Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550002222", RawValue: "+15550002222", DisplayName: "Jordan",
			MetadataJSON: "{}", CreatedAtMS: now, UpdatedAtMS: now},
	} {
		if err := store.UpsertIdentity(identity); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", identity.IdentityID, err)
		}
	}

	// Direct chat in v2 titled only with Alex's number.
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: "conv-alex-direct", AccountID: "wa-account", RemoteConversationID: "remote-alex-direct",
		Kind: sqlite.ConversationKindDirect, Title: "+15550001111", NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", LastMessageAtMS: now, CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertConversation(direct): %v", err)
	}
	if err := store.ReplaceConversationParticipants("conv-alex-direct", []sqlite.ConversationParticipant{
		{AccountID: "wa-account", ConversationID: "conv-alex-direct", IdentityID: "id-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "wa-account", ConversationID: "conv-alex-direct", IdentityID: "id-alex", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(direct): %v", err)
	}

	// Group chat containing Alex's number as a member must NOT match via number.
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: "conv-weekend-group", AccountID: "wa-account", RemoteConversationID: "remote-weekend-group",
		Kind: sqlite.ConversationKindGroup, Title: "Weekend Crew", NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", LastMessageAtMS: now - 1000, CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertConversation(group): %v", err)
	}
	if err := store.ReplaceConversationParticipants("conv-weekend-group", []sqlite.ConversationParticipant{
		{AccountID: "wa-account", ConversationID: "conv-weekend-group", IdentityID: "id-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "wa-account", ConversationID: "conv-weekend-group", IdentityID: "id-alex", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "wa-account", ConversationID: "conv-weekend-group", IdentityID: "id-other", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(group): %v", err)
	}

	// Displaced direct chat with Alex's number still holds Alex's history and
	// must be returned by read tools (only sends withhold displaced routes).
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: "conv-alex-displaced", AccountID: "wa-account", RemoteConversationID: sqlite.DisplacedRemoteIDPrefix + "old-alex",
		Kind: sqlite.ConversationKindDirect, Title: "+15550001111", NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", LastMessageAtMS: now - 2000, CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertConversation(displaced): %v", err)
	}
	if err := store.ReplaceConversationParticipants("conv-alex-displaced", []sqlite.ConversationParticipant{
		{AccountID: "wa-account", ConversationID: "conv-alex-displaced", IdentityID: "id-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "wa-account", ConversationID: "conv-alex-displaced", IdentityID: "id-alex", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(displaced): %v", err)
	}

	// Direct chat titled with Jordan's name directly (no legacy contact needed).
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: "conv-jordan-named", AccountID: "wa-account", RemoteConversationID: "remote-jordan",
		Kind: sqlite.ConversationKindDirect, Title: "Jordan", NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", LastMessageAtMS: now - 3000, CreatedAtMS: now, UpdatedAtMS: now,
	}); err != nil {
		t.Fatalf("UpsertConversation(named): %v", err)
	}
	if err := store.ReplaceConversationParticipants("conv-jordan-named", []sqlite.ConversationParticipant{
		{AccountID: "wa-account", ConversationID: "conv-jordan-named", IdentityID: "id-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "wa-account", ConversationID: "conv-jordan-named", IdentityID: "id-other", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(named): %v", err)
	}

	messages, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	alexID := "id-alex"
	selfID := "id-self"
	otherID := "id-other"
	for _, msg := range []sqlite.Message{
		{
			MessageID: "msg-alex-in", ConversationID: "conv-alex-direct", AccountID: "wa-account", RemoteMessageID: "r-alex-in",
			SenderIdentityID: &alexID, Direction: sqlite.MessageDirectionIncoming, Body: "incoming from alex",
			State: sqlite.MessageStateActive, OccurredAtMS: now - 500,
		},
		{
			MessageID: "msg-alex-out", ConversationID: "conv-alex-direct", AccountID: "wa-account", RemoteMessageID: "r-alex-out",
			SenderIdentityID: &selfID, Direction: sqlite.MessageDirectionOutgoing, Body: "outgoing reply to alex",
			State: sqlite.MessageStateActive, OccurredAtMS: now,
		},
		{
			MessageID: "msg-group-leak", ConversationID: "conv-weekend-group", AccountID: "wa-account", RemoteMessageID: "r-group-leak",
			SenderIdentityID: &alexID, Direction: sqlite.MessageDirectionIncoming, Body: "group secret should not match by number",
			State: sqlite.MessageStateActive, OccurredAtMS: now - 1000,
		},
		{
			MessageID: "msg-displaced", ConversationID: "conv-alex-displaced", AccountID: "wa-account", RemoteMessageID: "r-displaced",
			SenderIdentityID: &alexID, Direction: sqlite.MessageDirectionIncoming, Body: "displaced thread message",
			State: sqlite.MessageStateActive, OccurredAtMS: now - 2000,
		},
		{
			MessageID: "msg-jordan", ConversationID: "conv-jordan-named", AccountID: "wa-account", RemoteMessageID: "r-jordan",
			SenderIdentityID: &otherID, Direction: sqlite.MessageDirectionIncoming, Body: "direct named match jordan",
			State: sqlite.MessageStateActive, OccurredAtMS: now - 3000,
		},
	} {
		if err := messages.ImportMessage(context.Background(), sqlite.MessageProjection{Message: msg}); err != nil {
			t.Fatalf("ImportMessage(%s): %v", msg.MessageID, err)
		}
	}

	options := Options{Reads: v2read.New(store), V2Primary: true}
	day := time.UnixMilli(now)
	after := day.Add(-24 * time.Hour).Format("2006-01-02")
	before := day.Add(24 * time.Hour).Format("2006-01-02")

	for toolName, call := range map[string]func(query string) string{
		"get_person_messages": func(query string) string {
			result, err := getPersonMessagesHandler(a, options)(context.Background(), toolRequest(map[string]any{"name": query}))
			if err != nil {
				t.Fatalf("get_person_messages(%q): %v", query, err)
			}
			if result.IsError {
				t.Fatalf("get_person_messages(%q) error: %s", query, resultText(t, result))
			}
			return resultText(t, result)
		},
		"get_person_messages_range": func(query string) string {
			result, err := getPersonMessagesRangeHandler(a, options)(context.Background(), toolRequest(map[string]any{
				"name":   query,
				"after":  after,
				"before": before,
			}))
			if err != nil {
				t.Fatalf("get_person_messages_range(%q): %v", query, err)
			}
			if result.IsError {
				t.Fatalf("get_person_messages_range(%q) error: %s", query, resultText(t, result))
			}
			return resultText(t, result)
		},
	} {
		t.Run(toolName, func(t *testing.T) {
			text := call("Alex")
			if !strings.Contains(text, "incoming from alex") || !strings.Contains(text, "outgoing reply to alex") {
				t.Fatalf("%s(Alex) missing bidirectional direct messages: %q", toolName, text)
			}
			if strings.Contains(text, "group secret should not match by number") || strings.Contains(text, "Weekend Crew") {
				t.Fatalf("%s(Alex) leaked group chat via number match: %q", toolName, text)
			}
			if !strings.Contains(text, "displaced thread message") {
				t.Fatalf("%s(Alex) dropped displaced thread history: %q", toolName, text)
			}

			if got := call("Nobody Here"); !strings.Contains(got, "No conversations found") {
				t.Fatalf("%s(Nobody Here) = %q, want 'No conversations found'", toolName, got)
			}

			if got := call("Jordan"); !strings.Contains(got, "direct named match jordan") {
				t.Fatalf("%s(Jordan) missed direct name-matched thread: %q", toolName, got)
			}
		})
	}
}
