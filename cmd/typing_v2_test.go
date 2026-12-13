package cmd

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/web"
)

func TestPublishV2TypingEphemeralSuppressesSelfAndResolvesPeerName(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	nowMS := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   "google-primary",
		BridgeKey:   "google_messages",
		DisplayName: "Google",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   "signal-primary",
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   "whatsapp-primary",
		BridgeKey:   "whatsmeow",
		DisplayName: "WhatsApp",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-google-self",
		AccountID:      "google-primary",
		Kind:           sqlite.IdentityKind("phone"),
		CanonicalValue: "+15550001111",
		RawValue:       "+15550001111",
		DisplayName:    "Me",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-google-alice",
		AccountID:      "google-primary",
		Kind:           sqlite.IdentityKind("phone"),
		CanonicalValue: "+15551234567",
		RawValue:       "+15551234567",
		DisplayName:    "Alice",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-gm-grp",
		AccountID:            "google-primary",
		RemoteConversationID: "gm-grp-1",
		Kind:                 sqlite.ConversationKindGroup,
		Title:                "Family",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceConversationParticipants("v2-gm-grp", []sqlite.ConversationParticipant{
		{AccountID: "google-primary", ConversationID: "v2-gm-grp", IdentityID: "id-google-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "google-primary", ConversationID: "v2-gm-grp", IdentityID: "id-google-alice", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-sig-bob",
		AccountID:      "signal-primary",
		Kind:           sqlite.IdentityKind("signal_aci"),
		CanonicalValue: "11111111-2222-3333-4444-555555555555",
		RawValue:       "11111111-2222-3333-4444-555555555555",
		DisplayName:    "Bob Signal",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-sig-grp",
		AccountID:            "signal-primary",
		RemoteConversationID: "signal-group:grp1",
		Kind:                 sqlite.ConversationKindGroup,
		Title:                "Signal Group",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceConversationParticipants("v2-sig-grp", []sqlite.ConversationParticipant{
		{AccountID: "signal-primary", ConversationID: "v2-sig-grp", IdentityID: "id-sig-bob", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatal(err)
	}

	type published struct {
		convID string
		name   string
		num    string
		typing bool
		media  string
	}
	var got []published
	publish := func(convID, name, num string, typing bool, media string) {
		got = append(got, published{convID, name, num, typing, media})
	}

	// Self typing with formatted phone number must be suppressed.
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "google-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "gm-grp-1",
			Actor:                bridge.IdentityRef{Raw: "+1 (555) 000-1111", Canonical: "+15550001111"},
			Typing:               true,
		},
	})
	if len(got) != 0 {
		t.Fatalf("expected self typing to be suppressed, got %+v", got)
	}

	// Peer Google typing with empty Actor.Name resolves "Alice" from v2 participant identity.
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "google-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "gm-grp-1",
			Actor:                bridge.IdentityRef{Raw: "+1 (555) 123-4567", Canonical: "+15551234567"},
			Typing:               true,
		},
	})
	// Signal group typing omitting sourceName resolves "Bob Signal" by Signal ACI UUID.
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "signal-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "signal-group:grp1",
			Actor:                bridge.IdentityRef{Raw: "11111111-2222-3333-4444-555555555555"},
			Typing:               true,
		},
	})

	// Signal ACI self-identity outside conversation participants must also be suppressed.
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-sig-self-aci",
		AccountID:      "signal-primary",
		Kind:           sqlite.IdentityKind("signal_aci"),
		CanonicalValue: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		RawValue:       "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		DisplayName:    "Self ACI",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "signal-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "signal-group:grp1",
			Actor:                bridge.IdentityRef{Raw: "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"},
			Typing:               true,
		},
	})

	// Account-level identity outside conversation participants resolves via targeted canonical lookup.
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-google-carol",
		AccountID:      "google-primary",
		Kind:           sqlite.IdentityKind("e164"),
		CanonicalValue: "+15559990000",
		RawValue:       "+15559990000",
		DisplayName:    "Carol Contact",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "google-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "gm-grp-1",
			Actor:                bridge.IdentityRef{Raw: "+1 (555) 999-0000"},
			Typing:               true,
		},
	})

	// WhatsApp ("whatsmeow") migrated jid identity matches E.164 actor, and LID resolves as kind=jid (not email).
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-wa-self-jid",
		AccountID:      "whatsapp-primary",
		Kind:           sqlite.IdentityKind("jid"),
		CanonicalValue: "15550009999@s.whatsapp.net",
		RawValue:       "15550009999@s.whatsapp.net",
		DisplayName:    "Me WA",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-wa-dana-jid",
		AccountID:      "whatsapp-primary",
		Kind:           sqlite.IdentityKind("jid"),
		CanonicalValue: "15555550105@s.whatsapp.net",
		RawValue:       "15555550105@s.whatsapp.net",
		DisplayName:    "Dana JID",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-wa-lid",
		AccountID:      "whatsapp-primary",
		Kind:           sqlite.IdentityKind("jid"),
		CanonicalValue: "987654321@lid",
		RawValue:       "987654321@lid",
		DisplayName:    "Eli LID",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-wa-grp",
		AccountID:            "whatsapp-primary",
		RemoteConversationID: "whatsapp:1203630111@g.us",
		Kind:                 sqlite.ConversationKindGroup,
		Title:                "WA Group",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "whatsapp-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "whatsapp:1203630111@g.us",
			Actor:                bridge.IdentityRef{Raw: "+15550009999"},
			Typing:               true,
		},
	})
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "whatsapp-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "whatsapp:1203630111@g.us",
			Actor:                bridge.IdentityRef{Raw: "+15555550105"},
			Typing:               true,
		},
	})
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "whatsapp-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "whatsapp:1203630111@g.us",
			Actor:                bridge.IdentityRef{Raw: "987654321@lid"},
			Typing:               true,
		},
	})
	if err := store.ReplaceConversationParticipants("v2-wa-grp", []sqlite.ConversationParticipant{
		{AccountID: "whatsapp-primary", ConversationID: "v2-wa-grp", IdentityID: "id-wa-dana-jid", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatal(err)
	}
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "whatsapp-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "whatsapp:1203630111@g.us",
			Actor:                bridge.IdentityRef{Canonical: "+15555550105", Raw: "+15555550105"},
			Typing:               true,
		},
	})

	if len(got) != 6 {
		t.Fatalf("got %d published typing events (%+v), want 6", len(got), got)
	}
	if got[0].convID != "v2-gm-grp" || got[0].name != "Alice" {
		t.Fatalf("google resolved event = %+v, want conv=v2-gm-grp name=Alice", got[0])
	}
	if got[1].convID != "v2-sig-grp" || got[1].name != "Bob Signal" {
		t.Fatalf("signal resolved event = %+v, want conv=v2-sig-grp name=Bob Signal", got[1])
	}
	if got[2].convID != "v2-gm-grp" || got[2].name != "Carol Contact" {
		t.Fatalf("account canonical resolved event = %+v, want conv=v2-gm-grp name=Carol Contact", got[2])
	}
	if got[3].convID != "v2-wa-grp" || got[3].name != "Dana JID" {
		t.Fatalf("whatsmeow E164->JID resolved event = %+v, want conv=v2-wa-grp name=Dana JID", got[3])
	}
	if got[4].convID != "v2-wa-grp" || got[4].name != "Eli LID" {
		t.Fatalf("whatsmeow LID resolved event = %+v, want conv=v2-wa-grp name=Eli LID", got[4])
	}
	if got[5].convID != "v2-wa-grp" || got[5].name != "Dana JID" {
		t.Fatalf("whatsmeow participant E164->JID resolved event = %+v, want conv=v2-wa-grp name=Dana JID", got[5])
	}
}

func TestAsyncV2TypingPublisherDropsExpiredPreservesTimestampsAndClosesCleanly(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now()
	nowMS := now.UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   "signal-primary",
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-sig-1",
		AccountID:            "signal-primary",
		RemoteConversationID: "signal:+15551234567",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Sam",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}

	type published struct {
		convID      string
		typing      bool
		timestampMS int64
		expiresAtMS int64
	}
	var mu sync.Mutex
	var events []published
	delivered := make(chan struct{}, 2)

	pub := newAsyncV2TypingPublisher(context.Background(), store, func(conversationID, _, _ string, typing bool, _ string, timestampMS, expiresAtMS int64) {
		mu.Lock()
		events = append(events, published{conversationID, typing, timestampMS, expiresAtMS})
		mu.Unlock()
		delivered <- struct{}{}
	})
	defer pub.Close()

	// Already expired typing start must be dropped before DB lookup/publish.
	pub.Enqueue(bridge.EphemeralEvent{
		AccountID: "signal-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "signal:+15551234567",
			Actor:                bridge.IdentityRef{Raw: "+15551234567"},
			Typing:               true,
			OccurredAt:           now.Add(-15 * time.Second),
			ExpiresAt:            now.Add(-1 * time.Second),
		},
	})

	// Fresh typing start delivers off-thread with preserved timestamps.
	occurred := now.Add(-500 * time.Millisecond)
	expires := now.Add(9500 * time.Millisecond)
	pub.Enqueue(bridge.EphemeralEvent{
		AccountID: "signal-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "signal:+15551234567",
			Actor:                bridge.IdentityRef{Raw: "+15551234567"},
			Typing:               true,
			OccurredAt:           occurred,
			ExpiresAt:            expires,
		},
	})

	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async v2 typing publisher")
	}
	pub.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("events = %+v, want 1", events)
	}
	if events[0].convID != "v2-sig-1" || !events[0].typing ||
		events[0].timestampMS != occurred.UnixMilli() || events[0].expiresAtMS != expires.UnixMilli() {
		t.Fatalf("published event = %+v, want occurred=%d expires=%d", events[0], occurred.UnixMilli(), expires.UnixMilli())
	}
}

func TestPublishV2IncomingTypingStopUsesFrameReceivedAtAndPreservesNewerStart(t *testing.T) {
	broker := web.NewEventBroker()
	id, ch := broker.Subscribe()
	defer broker.Unsubscribe(id)

	now := time.Now()
	olderReceivedAt := now.Add(-500 * time.Millisecond)

	// Contact starts typing a follow-up message after the earlier message frame arrived.
	broker.PublishTypingState("v2-conv-1", "Alice", "+15551234567", true, "", now.UnixMilli(), now.Add(10*time.Second).UnixMilli())

	// Projection of the earlier frame emits a stop stamped at ReceivedAt; it must not drop or overtake the newer start.
	publishV2IncomingTypingStop(broker.PublishTypingState, "v2-conv-1", "Alice", "+15551234567", olderReceivedAt)
	// Publish a sentinel event after the stop so we drain everything processed before it without a short fixed timer.
	broker.PublishConversations()

	var got []web.StreamEvent
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case evt := <-ch:
			if evt.Type == web.EventTypeConversations {
				goto done
			}
			got = append(got, evt)
		case <-timer.C:
			t.Fatalf("timed out waiting for broker barrier event; got %+v", got)
		}
	}
done:
	if len(got) != 1 || got[0].Typing == nil || !*got[0].Typing {
		t.Fatalf("events = %+v, want only the newer typing=true event (stale ReceivedAt stop dropped)", got)
	}
}

func TestPublishV2TypingEphemeralDropsMismatchedActorOnReusedGoogleDirectID(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	nowMS := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   "google-primary",
		BridgeKey:   "google_messages",
		DisplayName: "Google",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-google-self",
		AccountID:      "google-primary",
		Kind:           sqlite.IdentityKind("phone"),
		CanonicalValue: "+15550001111",
		RawValue:       "+15550001111",
		DisplayName:    "Me",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "id-google-bob",
		AccountID:      "google-primary",
		Kind:           sqlite.IdentityKind("phone"),
		CanonicalValue: "+15550002222",
		RawValue:       "+15550002222",
		DisplayName:    "Bob",
		IsSelf:         false,
		MetadataJSON:   "{}",
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-gm-bob",
		AccountID:            "google-primary",
		RemoteConversationID: "gm-reused-1",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Bob",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceConversationParticipants("v2-gm-bob", []sqlite.ConversationParticipant{
		{AccountID: "google-primary", ConversationID: "v2-gm-bob", IdentityID: "id-google-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: "google-primary", ConversationID: "v2-gm-bob", IdentityID: "id-google-bob", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatal(err)
	}

	// Thread with no stored peer keeps the direct-thread title fallback.
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-gm-no-peer",
		AccountID:            "google-primary",
		RemoteConversationID: "gm-no-peer-1",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Carol Fallback",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceConversationParticipants("v2-gm-no-peer", []sqlite.ConversationParticipant{
		{AccountID: "google-primary", ConversationID: "v2-gm-no-peer", IdentityID: "id-google-self", Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatal(err)
	}

	type published struct {
		convID string
		name   string
		num    string
		typing bool
	}
	var got []published
	publish := func(convID, name, num string, typing bool, _ string) {
		got = append(got, published{convID, name, num, typing})
	}

	// Reused remote ID before thread details arrive: Alice's number differs from Bob's stored peer -> drop start and stop.
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "google-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "gm-reused-1",
			Actor:                bridge.IdentityRef{Raw: "+15550003333", Canonical: "+15550003333"},
			Typing:               true,
		},
	})
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "google-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "gm-reused-1",
			Actor:                bridge.IdentityRef{Raw: "+15550003333", Canonical: "+15550003333"},
			Typing:               false,
		},
	})
	if len(got) != 0 {
		t.Fatalf("expected mismatched actor on reused Google direct ID to be dropped, got %+v", got)
	}

	// Matching peer number in Bob's direct thread still delivers.
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "google-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "gm-reused-1",
			Actor:                bridge.IdentityRef{Raw: "+1 (555) 000-2222", Canonical: "+15550002222"},
			Typing:               true,
		},
	})
	// Direct thread with no stored peer keeps the title fallback.
	publishV2TypingEphemeral(store, publish, bridge.EphemeralEvent{
		AccountID: "google-primary",
		Typing: &bridge.TypingEvent{
			RemoteConversationID: "gm-no-peer-1",
			Actor:                bridge.IdentityRef{Raw: "+15550004444", Canonical: "+15550004444"},
			Typing:               true,
		},
	})

	if len(got) != 2 {
		t.Fatalf("got %d published events (%+v), want 2", len(got), got)
	}
	if got[0].convID != "v2-gm-bob" || got[0].name != "Bob" || !got[0].typing {
		t.Fatalf("got[0] = %+v, want Bob on v2-gm-bob", got[0])
	}
	if got[1].convID != "v2-gm-no-peer" || got[1].name != "Carol Fallback" || !got[1].typing {
		t.Fatalf("got[1] = %+v, want Carol Fallback on v2-gm-no-peer", got[1])
	}
}
