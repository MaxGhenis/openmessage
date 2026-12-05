package ingest

import (
	"context"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// The live regression (#155): a Signal 1:1 thread only ever arrives as message
// frames — the decoder emits no ConversationEvent for it — so the projected
// conversation had zero participants and no title, and read surfaces rendered
// it as a nameless row with an empty roster.
func TestSignalDirectMessageProjectsPeerParticipant(t *testing.T) {
	harness := newSignalWorkerHarness(t, "direct-participants.sqlite3")
	harness.start(t)
	record := mustBuildSignalRecord(t, []byte(
		`{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor",`+
			`"timestamp":1700000000123,"dataMessage":{"message":"first message in a new 1:1"}}}`,
	))
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(): %v", err)
	}
	waitSignalCondition(t, "Signal direct message projected", func() bool {
		pending, err := harness.messages.Unprocessed(context.Background())
		return err == nil && len(pending) == 0
	})

	conversation, err := harness.store.GetConversationByRemote(
		signalDecoderAccountID, "signal:+15551234567",
	)
	if err != nil {
		t.Fatalf("GetConversationByRemote(): %v", err)
	}
	if conversation.Kind != sqlite.ConversationKindDirect {
		t.Fatalf("conversation kind = %q, want direct", conversation.Kind)
	}
	participants, err := harness.store.ListParticipants(conversation.ConversationID)
	if err != nil {
		t.Fatalf("ListParticipants(): %v", err)
	}
	if len(participants) != 1 {
		t.Fatalf("participants = %+v, want exactly the remote peer", participants)
	}
	identity, err := harness.store.GetIdentity(participants[0].IdentityID)
	if err != nil {
		t.Fatalf("GetIdentity(): %v", err)
	}
	if identity.CanonicalValue != "+15551234567" {
		t.Fatalf("peer canonical = %q, want %q", identity.CanonicalValue, "+15551234567")
	}
	if identity.IsSelf {
		t.Fatal("peer identity is flagged self")
	}

	// A second message in the same thread must not duplicate the link.
	second := mustBuildSignalRecord(t, []byte(
		`{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor",`+
			`"timestamp":1700000000456,"dataMessage":{"message":"second message"}}}`,
	))
	if err := harness.sink.AppendIngress(context.Background(), second); err != nil {
		t.Fatalf("AppendIngress() second: %v", err)
	}
	waitSignalCondition(t, "second Signal direct message projected", func() bool {
		pending, err := harness.messages.Unprocessed(context.Background())
		return err == nil && len(pending) == 0
	})
	participants, err = harness.store.ListParticipants(conversation.ConversationID)
	if err != nil {
		t.Fatalf("ListParticipants() after second message: %v", err)
	}
	if len(participants) != 1 {
		t.Fatalf("participants after second message = %+v, want no duplicate", participants)
	}
}

// An outgoing-only thread (sync from another device, or a message we sent first)
// carries no inbound sender, so the peer has to come from the remote
// conversation ID.
func TestSignalOutgoingOnlyThreadProjectsPeerFromRemoteID(t *testing.T) {
	harness := newSignalWorkerHarness(t, "outgoing-participants.sqlite3")
	harness.start(t)
	record := mustBuildSignalRecord(t, []byte(
		`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000001000,`+
			`"syncMessage":{"sentMessage":{"destinationNumber":"+15559998888","timestamp":1700000001000,`+
			`"message":"I messaged them first"}}}}`,
	))
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(): %v", err)
	}
	waitSignalCondition(t, "Signal outgoing message projected", func() bool {
		pending, err := harness.messages.Unprocessed(context.Background())
		return err == nil && len(pending) == 0
	})

	conversation, err := harness.store.GetConversationByRemote(
		signalDecoderAccountID, "signal:+15559998888",
	)
	if err != nil {
		t.Fatalf("GetConversationByRemote(): %v", err)
	}
	participants, err := harness.store.ListParticipants(conversation.ConversationID)
	if err != nil {
		t.Fatalf("ListParticipants(): %v", err)
	}
	if len(participants) != 1 {
		t.Fatalf("participants = %+v, want the peer derived from the remote ID", participants)
	}
	identity, err := harness.store.GetIdentity(participants[0].IdentityID)
	if err != nil {
		t.Fatalf("GetIdentity(): %v", err)
	}
	if identity.CanonicalValue != "+15559998888" {
		t.Fatalf("peer canonical = %q, want %q", identity.CanonicalValue, "+15559998888")
	}
}

// Group threads get their roster from ConversationEvent frames; the direct-peer
// path must never invent a participant for them.
func TestSignalGroupMessageDoesNotSynthesizeParticipant(t *testing.T) {
	harness := newSignalWorkerHarness(t, "group-participants.sqlite3")
	harness.start(t)
	record := mustBuildSignalRecord(t, []byte(
		`{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","sourceName":"Taylor",`+
			`"timestamp":1700000002000,"dataMessage":{"message":"group hello",`+
			`"groupInfo":{"groupId":"participant-test-group"}}}}`,
	))
	if err := harness.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(): %v", err)
	}
	waitSignalCondition(t, "Signal group message projected", func() bool {
		pending, err := harness.messages.Unprocessed(context.Background())
		return err == nil && len(pending) == 0
	})

	conversation, err := harness.store.GetConversationByRemote(
		signalDecoderAccountID, "signal-group:participant-test-group",
	)
	if err != nil {
		t.Fatalf("GetConversationByRemote(): %v", err)
	}
	if conversation.Kind != sqlite.ConversationKindGroup {
		t.Fatalf("conversation kind = %q, want group", conversation.Kind)
	}
	participants, err := harness.store.ListParticipants(conversation.ConversationID)
	if err != nil {
		t.Fatalf("ListParticipants(): %v", err)
	}
	if len(participants) != 0 {
		t.Fatalf("group participants = %+v, want none synthesized from a message frame", participants)
	}
}

func TestDirectPeerAddressOnlyAcceptsAddressShapedRemoteIDs(t *testing.T) {
	for _, test := range []struct {
		name     string
		platform bridge.Platform
		remoteID string
		want     string
	}{
		{"signal direct", bridge.PlatformSignal, "signal:+15551234567", "+15551234567"},
		{"signal ACI direct", bridge.PlatformSignal,
			"signal:8f31e572-719f-4e4a-a77c-d5f4b8607ce6", "8f31e572-719f-4e4a-a77c-d5f4b8607ce6"},
		{"signal group", bridge.PlatformSignal, "signal-group:AAAA=", ""},
		{"whatsapp direct", bridge.PlatformWhatsApp,
			"whatsapp:15551234567@s.whatsapp.net", "+15551234567"},
		{"whatsapp direct agent-qualified", bridge.PlatformWhatsApp,
			"whatsapp:15551234567.0:2@s.whatsapp.net", "+15551234567"},
		{"whatsapp lid", bridge.PlatformWhatsApp,
			"whatsapp:999000111:4@lid", "999000111@lid"},
		{"whatsapp group", bridge.PlatformWhatsApp, "whatsapp:1203630000@g.us", ""},
		{"whatsapp broadcast", bridge.PlatformWhatsApp, "whatsapp:status@broadcast", ""},
		// Google Messages thread ids name no addressable party: guessing one
		// would attach a fabricated peer to a real thread.
		{"google opaque thread", bridge.PlatformGoogle, "3031", ""},
		{"empty", bridge.PlatformSignal, "   ", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := directPeerAddress(test.platform, test.remoteID); got != test.want {
				t.Fatalf("directPeerAddress(%q, %q) = %q, want %q",
					test.platform, test.remoteID, got, test.want)
			}
		})
	}
}

func TestPlatformForBridgeKeyMapsStoredAccounts(t *testing.T) {
	for _, test := range []struct {
		bridgeKey string
		want      bridge.Platform
	}{
		{"signal_cli", bridge.PlatformSignal},
		{"whatsmeow", bridge.PlatformWhatsApp},
		{"google_messages", bridge.PlatformGoogle},
		{"gchat", bridge.Platform("gchat")},
	} {
		t.Run(test.bridgeKey, func(t *testing.T) {
			if got := platformForBridgeKey(test.bridgeKey); got != test.want {
				t.Fatalf("platformForBridgeKey(%q) = %q, want %q", test.bridgeKey, got, test.want)
			}
		})
	}
}

func TestWhatsAppOutgoingProjectionPreservesSingleE164Peer(t *testing.T) {
	harness := newSignalWorkerHarness(t, "wa-outgoing-peer.sqlite3")
	const accountID = "whatsapp-primary"
	const remoteID = "whatsapp:15555550105@s.whatsapp.net"
	if err := harness.store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   "whatsmeow",
		DisplayName: accountID,
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	conv := sqlite.Conversation{
		ConversationID:       "0123456789abcdef0123456789abcdef",
		AccountID:            accountID,
		RemoteConversationID: remoteID,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Alex Rivera",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          1000,
		UpdatedAtMS:          1000,
	}
	if err := harness.store.UpsertConversation(conv); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	// Seed the peer as e164 (as EnsureConversation does), then project an
	// outgoing message's remote-ID peer inference: must stay 1 active e164 peer.
	peerIdentity, err := harness.worker.resolveIdentity(accountID, bridge.PlatformWhatsApp, bridge.IdentityRef{Raw: "+15555550105"})
	if err != nil {
		t.Fatalf("resolveIdentity(e164): %v", err)
	}
	if err := harness.worker.ensureDirectPeerParticipant(conv, peerIdentity); err != nil {
		t.Fatalf("ensureDirectPeerParticipant(): %v", err)
	}
	if err := harness.worker.ensureDirectPeerFromRemoteID(accountID, bridge.PlatformWhatsApp, conv, remoteID); err != nil {
		t.Fatalf("ensureDirectPeerFromRemoteID(): %v", err)
	}
	peers, err := harness.store.ListConversationPeerIdentities(accountID, conv.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 1 || peers[0].Kind != sqlite.IdentityKind("e164") || peers[0].CanonicalValue != "+15555550105" {
		t.Fatalf("peers after first outgoing WhatsApp projection = %+v, want single e164 +15555550105", peers)
	}
}

func TestWhatsAppUpgradeReconcilesLegacyPhoneJIDPeerToSingleE164(t *testing.T) {
	harness := newSignalWorkerHarness(t, "wa-upgrade-peer.sqlite3")
	const accountID = "whatsapp-primary"
	const remoteID = "whatsapp:15555550105@s.whatsapp.net"
	if err := harness.store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   "whatsmeow",
		DisplayName: accountID,
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	conv := sqlite.Conversation{
		ConversationID:       "fedcba9876543210fedcba9876543210",
		AccountID:            accountID,
		RemoteConversationID: remoteID,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Alex Rivera",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          1000,
		UpdatedAtMS:          1000,
	}
	if err := harness.store.UpsertConversation(conv); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	// Simulate a pre-upgrade WhatsApp direct thread whose peer was stored as
	// kind="jid" ("15555550105@s.whatsapp.net") with a display name.
	legacyJID := sqlite.Identity{
		IdentityID:     "legacy-wa-jid-peer",
		AccountID:      accountID,
		Kind:           sqlite.IdentityKind("jid"),
		CanonicalValue: "15555550105@s.whatsapp.net",
		RawValue:       "15555550105@s.whatsapp.net",
		DisplayName:    "Alex Rivera",
		MetadataJSON:   "{}",
		CreatedAtMS:    1000,
		UpdatedAtMS:    1000,
	}
	if err := harness.store.UpsertIdentity(legacyJID); err != nil {
		t.Fatalf("UpsertIdentity(legacy jid): %v", err)
	}
	if _, err := harness.store.EnsureConversationParticipant(sqlite.ConversationParticipant{
		AccountID:      accountID,
		ConversationID: conv.ConversationID,
		IdentityID:     legacyJID.IdentityID,
		Role:           sqlite.ParticipantRoleMember,
		DisplayName:    "Alex Rivera",
		IsActive:       true,
	}); err != nil {
		t.Fatalf("EnsureConversationParticipant(legacy jid): %v", err)
	}

	// Next outgoing projection on upgraded worker normalizes remote ID to e164
	// and must reconcile away the duplicate legacy jid link atomically.
	if err := harness.worker.ensureDirectPeerFromRemoteID(accountID, bridge.PlatformWhatsApp, conv, remoteID); err != nil {
		t.Fatalf("ensureDirectPeerFromRemoteID(): %v", err)
	}
	peers, err := harness.store.ListConversationPeerIdentities(accountID, conv.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 1 || peers[0].Kind != sqlite.IdentityKind("e164") || peers[0].CanonicalValue != "+15555550105" {
		t.Fatalf("peers after upgrade reconciliation = %+v, want single e164 +15555550105", peers)
	}
	participants, err := harness.store.ListParticipants(conv.ConversationID)
	if err != nil {
		t.Fatalf("ListParticipants(): %v", err)
	}
	if len(participants) != 1 || participants[0].DisplayName != "Alex Rivera" {
		t.Fatalf("participants = %+v, want single participant preserving display name Alex Rivera", participants)
	}
	// Legacy identity row itself stays present so historical message FKs remain valid.
	if _, err := harness.store.GetIdentity(legacyJID.IdentityID); err != nil {
		t.Fatalf("GetIdentity(legacy jid): %v", err)
	}

	// Also verify the MCP-seeded case where the E.164 participant row ALREADY
	// exists with the bare phone number "+15555550105" as its display_name while
	// the legacy jid row holds the saved contact name "Jordan Lee".
	conv2 := conv
	conv2.ConversationID = "11223344556677881122334455667788"
	conv2.RemoteConversationID = "whatsapp:15555550108@s.whatsapp.net"
	if err := harness.store.UpsertConversation(conv2); err != nil {
		t.Fatalf("UpsertConversation(conv2): %v", err)
	}
	legacyJID2 := sqlite.Identity{
		IdentityID:     "legacy-wa-jid-peer-2",
		AccountID:      accountID,
		Kind:           sqlite.IdentityKind("jid"),
		CanonicalValue: "15555550108@s.whatsapp.net",
		RawValue:       "15555550108@s.whatsapp.net",
		DisplayName:    "Jordan Lee",
		MetadataJSON:   "{}",
		CreatedAtMS:    1000,
		UpdatedAtMS:    1000,
	}
	if err := harness.store.UpsertIdentity(legacyJID2); err != nil {
		t.Fatalf("UpsertIdentity(legacy jid 2): %v", err)
	}
	if _, err := harness.store.EnsureConversationParticipant(sqlite.ConversationParticipant{
		AccountID:      accountID,
		ConversationID: conv2.ConversationID,
		IdentityID:     legacyJID2.IdentityID,
		Role:           sqlite.ParticipantRoleMember,
		DisplayName:    "Jordan Lee",
		IsActive:       true,
	}); err != nil {
		t.Fatalf("EnsureConversationParticipant(legacy jid 2): %v", err)
	}
	e164Peer2, err := harness.worker.resolveIdentity(accountID, bridge.PlatformWhatsApp, bridge.IdentityRef{Raw: "+15555550108", Name: "+15555550108"})
	if err != nil {
		t.Fatalf("resolveIdentity(e164 2): %v", err)
	}
	if _, err := harness.store.EnsureConversationParticipant(sqlite.ConversationParticipant{
		AccountID:      accountID,
		ConversationID: conv2.ConversationID,
		IdentityID:     e164Peer2.IdentityID,
		Role:           sqlite.ParticipantRoleMember,
		DisplayName:    "+15555550108",
		IsActive:       true,
	}); err != nil {
		t.Fatalf("EnsureConversationParticipant(mcp phone placeholder): %v", err)
	}
	if err := harness.worker.ensureDirectPeerFromRemoteID(accountID, bridge.PlatformWhatsApp, conv2, conv2.RemoteConversationID); err != nil {
		t.Fatalf("ensureDirectPeerFromRemoteID(conv2): %v", err)
	}
	parts2, err := harness.store.ListParticipants(conv2.ConversationID)
	if err != nil {
		t.Fatalf("ListParticipants(conv2): %v", err)
	}
	if len(parts2) != 1 || parts2[0].IdentityID != e164Peer2.IdentityID || parts2[0].DisplayName != "Jordan Lee" {
		t.Fatalf("conv2 participants = %+v, want single e164 participant preserving saved contact name Jordan Lee", parts2)
	}
}

func TestCheckGoogleSendTargetAcceptsLegacyLocalAndFormattedE164AndRejectsWrongPeer(t *testing.T) {
	conv := &gmproto.Conversation{
		ConversationID: "5100",
		IsGroupChat:    false,
		Participants: []*gmproto.Participant{{
			FullName:        "Taylor Morgan",
			ID:              &gmproto.SmallInfo{Number: "555-0104"},
			FormattedNumber: "+15555550104",
		}},
	}
	// 1. Newly seeded thread stored as canonical E.164 matches FormattedNumber.
	e164Check := CheckGoogleSendTarget("google-primary", bridge.ConversationRef{
		RemoteID: "5100",
		Kind:     string(sqlite.ConversationKindDirect),
		Peers: []bridge.IdentityRef{{
			Kind:      "e164",
			Canonical: "+15555550104",
		}},
	}, conv)
	if e164Check.Contradicts || e164Check.Shared != 1 {
		t.Fatalf("CheckGoogleSendTarget(e164) = %+v, want Contradicts=false Shared=1", e164Check)
	}

	// 2. Pre-existing thread stored as legacy local username:555-0104 still matches ID.Number.
	legacyCheck := CheckGoogleSendTarget("google-primary", bridge.ConversationRef{
		RemoteID: "5100",
		Kind:     string(sqlite.ConversationKindDirect),
		Peers: []bridge.IdentityRef{{
			Kind:      "username",
			Canonical: "555-0104",
		}},
	}, conv)
	if legacyCheck.Contradicts || legacyCheck.Shared != 1 {
		t.Fatalf("CheckGoogleSendTarget(legacy username) = %+v, want Contradicts=false Shared=1", legacyCheck)
	}

	// 3. Different stored recipient must still be refused.
	wrongCheck := CheckGoogleSendTarget("google-primary", bridge.ConversationRef{
		RemoteID: "5100",
		Kind:     string(sqlite.ConversationKindDirect),
		Peers: []bridge.IdentityRef{{
			Kind:      "e164",
			Canonical: "+15555550199",
		}},
	}, conv)
	if !wrongCheck.Contradicts || wrongCheck.Shared != 0 {
		t.Fatalf("CheckGoogleSendTarget(wrong peer) = %+v, want Contradicts=true Shared=0", wrongCheck)
	}
}
