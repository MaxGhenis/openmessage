package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func seedV2SignalPersonIdentity(
	t *testing.T,
	store *sqlite.Store,
	accountID string,
	e164 string,
	aci string,
	nowMS int64,
) {
	t.Helper()
	e164Key, err := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), e164)
	if err != nil {
		t.Fatalf("IdentityKey(e164): %v", err)
	}
	aciKey, err := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), aci)
	if err != nil {
		t.Fatalf("IdentityKey(aci): %v", err)
	}
	e164ID := sqlite.Identity{
		IdentityID:     v2keys.DeriveID("identity", accountID, e164Key.Kind+"\x1f"+e164Key.Canonical),
		AccountID:      accountID,
		Kind:           sqlite.IdentityKind(e164Key.Kind),
		RawValue:       e164,
		CanonicalValue: e164Key.Canonical,
		DisplayName:    "Peer E164",
		MetadataJSON:   `{}`,
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}
	aciID := sqlite.Identity{
		IdentityID:     v2keys.DeriveID("identity", accountID, aciKey.Kind+"\x1f"+aciKey.Canonical),
		AccountID:      accountID,
		Kind:           sqlite.IdentityKind(aciKey.Kind),
		RawValue:       aci,
		CanonicalValue: aciKey.Canonical,
		DisplayName:    "Peer ACI",
		MetadataJSON:   `{}`,
		CreatedAtMS:    nowMS,
		UpdatedAtMS:    nowMS,
	}
	if err := store.UpsertIdentity(e164ID); err != nil {
		t.Fatalf("UpsertIdentity(e164): %v", err)
	}
	if err := store.UpsertIdentity(aciID); err != nil {
		t.Fatalf("UpsertIdentity(aci): %v", err)
	}
	personID := v2keys.DeriveID("person", accountID, e164)
	if err := store.CreatePerson(sqlite.Person{
		PersonID:    personID,
		DisplayName: "Linked Peer",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("CreatePerson: %v", err)
	}
	for i, id := range []string{e164ID.IdentityID, aciID.IdentityID} {
		if err := store.LinkIdentityToPerson(sqlite.PersonIdentity{
			IdentityID: id,
			PersonID:   personID,
			Provenance: sqlite.IdentityProvenanceExplicit,
			Confidence: 1,
			IsPrimary:  i == 0,
			LinkedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("LinkIdentityToPerson(%s): %v", id, err)
		}
	}
}

func TestWorkerSignalReceiptsAndReadInferenceV2Primary(t *testing.T) {
	store := openCachedV2TestStore(t, filepath.Join(t.TempDir(), "v2-signal-receipts.sqlite3"))
	t.Cleanup(func() { _ = store.Close() })

	const (
		accountID = "signal-primary"
		selfNum   = "+15550000000"
		peerNum   = "+15551234567"
		peerACI   = "22222222-3333-4444-5555-666666666666"
		otherNum  = "+15559990000"
		nowMS     = int64(1_700_000_000_000)
		directCID = "conv-signal-direct"
		groupCID  = "conv-signal-group"
		waConvCID = "conv-whatsapp-direct"
		waAccount = "whatsapp-primary"
	)
	ctx := context.Background()
	for _, acct := range []sqlite.Account{
		{
			AccountID: accountID, BridgeKey: "signal_cli", Mode: sqlite.AccountModeLive,
			Enabled: true, ConfigJSON: `{}`, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			AccountID: waAccount, BridgeKey: "whatsmeow", Mode: sqlite.AccountModeLive,
			Enabled: true, ConfigJSON: `{}`, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
	} {
		if err := store.UpsertAccount(acct); err != nil {
			t.Fatalf("UpsertAccount(%s): %v", acct.AccountID, err)
		}
	}

	seedV2SignalPersonIdentity(t, store, accountID, peerNum, peerACI, nowMS)
	peerE164Key, err := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), peerNum)
	if err != nil {
		t.Fatalf("IdentityKey(peer): %v", err)
	}
	peerIdentity, err := store.GetIdentityByCanonical(accountID, sqlite.IdentityKind(peerE164Key.Kind), peerE164Key.Canonical)
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(peer): %v", err)
	}
	selfKey, err := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), selfNum)
	if err != nil {
		t.Fatalf("IdentityKey(self): %v", err)
	}
	selfIdentity := sqlite.Identity{
		IdentityID: "id-self", AccountID: accountID, Kind: sqlite.IdentityKind(selfKey.Kind),
		RawValue: selfNum, CanonicalValue: selfKey.Canonical, IsSelf: true,
		MetadataJSON: `{}`, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}
	if err := store.UpsertIdentity(selfIdentity); err != nil {
		t.Fatalf("UpsertIdentity(self): %v", err)
	}

	for _, conv := range []sqlite.Conversation{
		{
			ConversationID: directCID, AccountID: accountID,
			RemoteConversationID: "signal:" + peerNum, Kind: sqlite.ConversationKindDirect,
			Title: "Peer", NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: groupCID, AccountID: accountID,
			RemoteConversationID: "signal-group:group-token-v2", Kind: sqlite.ConversationKindGroup,
			Title: "Group", NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: waConvCID, AccountID: waAccount,
			RemoteConversationID: "whatsapp:15551234567@s.whatsapp.net", Kind: sqlite.ConversationKindDirect,
			Title: "WA Peer", NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
	} {
		if err := store.UpsertConversation(conv); err != nil {
			t.Fatalf("UpsertConversation(%s): %v", conv.ConversationID, err)
		}
	}
	for convID, list := range map[string][]sqlite.ConversationParticipant{
		directCID: {
			{AccountID: accountID, ConversationID: directCID, IdentityID: selfIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
			{AccountID: accountID, ConversationID: directCID, IdentityID: peerIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		},
		groupCID: {
			{AccountID: accountID, ConversationID: groupCID, IdentityID: selfIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
			{AccountID: accountID, ConversationID: groupCID, IdentityID: peerIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		},
	} {
		if err := store.ReplaceConversationParticipants(convID, list); err != nil {
			t.Fatalf("ReplaceConversationParticipants(%s): %v", convID, err)
		}
	}

	now := func() time.Time { return time.UnixMilli(nowMS) }
	messages, err := sqlite.NewMessageRepository(store, now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	reactions, err := sqlite.NewReactionRepository(store, now)
	if err != nil {
		t.Fatalf("NewReactionRepository(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(store, now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	counters := &Counters{}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Decoders: []DecoderRegistration{
			{Codec: SignalJSONRPCCodec, Platform: bridge.PlatformSignal, Decoder: NewSignalDecoder()},
			NewWhatsAppDecoderRegistration(),
		},
	})
	if err != nil {
		t.Fatalf("NewWorker(): %v", err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatalf("NewSink(): %v", err)
	}

	seedOutgoing := func(id, convID, acctID, remoteTS string, ts int64) {
		t.Helper()
		_, _, err := outbox.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
			OutboxID: "ob-" + id, AccountID: acctID, ConversationID: convID,
			Kind: sqlite.OutboxKindText, IdempotencyKey: "idem-" + id, PayloadHash: "hash-" + id,
			Operation: "send_text", LocalMessageID: id, TransportRequestID: "req-" + id,
		}, sqlite.Message{
			MessageID: id, ConversationID: convID, AccountID: acctID,
			RemoteMessageID: "req-" + id, Direction: sqlite.MessageDirectionOutgoing,
			Body: id, State: sqlite.MessageStateActive, OccurredAtMS: ts,
		})
		if err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
		leases, err := outbox.LeaseDue(ctx, sqlite.LeaseRequest{Owner: "t", Now: now(), Duration: time.Minute, Limit: 10})
		if err != nil {
			t.Fatalf("LeaseDue: %v", err)
		}
		for _, l := range leases {
			if l.OutboxID == "ob-"+id {
				if err := outbox.MarkTransportCalled(ctx, sqlite.Attempt{OutboxID: l.OutboxID, LeaseToken: *l.LeaseToken}); err != nil {
					t.Fatalf("MarkTransportCalled: %v", err)
				}
				if err := outbox.Confirm(ctx, sqlite.Confirmation{OutboxID: l.OutboxID, LeaseToken: *l.LeaseToken, ResultRemoteID: remoteTS}); err != nil {
					t.Fatalf("Confirm: %v", err)
				}
			}
		}
	}

	seedOutgoing("m-direct-1", directCID, accountID, "1700000010000", 1700000010000)
	seedOutgoing("m-direct-within-grace", directCID, accountID, "1700000048000", 1700000048000)
	seedOutgoing("m-direct-quote", directCID, accountID, "1700000049000", 1700000049000)
	seedOutgoing("m-direct-react", directCID, accountID, "1700000049500", 1700000049500)
	seedOutgoing("m-group-1", groupCID, accountID, "1700000020000", 1700000020000)
	seedOutgoing("m-wa-1", waConvCID, waAccount, "wa-out-1", 1700000030000)

	ingestLine := func(t *testing.T, line string) {
		t.Helper()
		rec, _, err := BuildSignalIngress(accountID, 1, selfNum, []byte(line), "", "", now())
		if err != nil {
			t.Fatalf("BuildSignalIngress: %v", err)
		}
		if err := sink.AppendIngress(ctx, *rec); err != nil {
			t.Fatalf("AppendIngress: %v", err)
		}
		worker.drain(ctx)
	}

	assertReceiptStatus := func(id, want string) {
		t.Helper()
		m, err := messages.GetMessage(ctx, id)
		if err != nil {
			t.Fatalf("GetMessage(%s): %v", id, err)
		}
		if m.ReceiptStatus != want {
			t.Fatalf("%s receipt_status = %q, want %q", id, m.ReceiptStatus, want)
		}
	}

	// 1. Signal delivery then read receipt updates 1:1 outgoing monotonically + notifies Changes().
	chBefore := worker.Changes()
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000011000,"receiptMessage":{"when":1700000011000,"isDelivery":true,"timestamps":[1700000010000]}}}`, selfNum, peerNum))
	select {
	case <-chBefore:
	default:
		t.Fatal("expected Changes() channel to signal on delivery receipt")
	}
	assertReceiptStatus("m-direct-1", "delivered")

	// Outsider cannot upgrade group message even if timestamp matches.
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000021000,"receiptMessage":{"when":1700000021000,"isRead":true,"timestamps":[1700000020000]}}}`, selfNum, otherNum))
	assertReceiptStatus("m-group-1", "")

	// Group member using ACI linked to E.164 participant via person_identities DOES upgrade group message;
	// subsequent stale delivery receipt does not downgrade read -> delivered.
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceServiceId":"%s","timestamp":1700000022000,"receiptMessage":{"when":1700000022000,"isRead":true,"timestamps":[1700000020000]}}}`, selfNum, peerACI))
	assertReceiptStatus("m-group-1", "read")
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000023000,"receiptMessage":{"when":1700000023000,"isDelivery":true,"timestamps":[1700000020000]}}}`, selfNum, peerNum))
	assertReceiptStatus("m-group-1", "read")

	// 2. Out-of-order receipt before SyncMessage.SentMessage applies cleanly when sent echo lands.
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000060000,"receiptMessage":{"when":1700000060000,"isRead":true,"timestamps":[1700000059000]}}}`, selfNum, peerNum))
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000059000,"syncMessage":{"sentMessage":{"timestamp":1700000059000,"destinationNumber":"%s","message":"from linked desktop"}}}}`, selfNum, selfNum, peerNum))
	syncMsg, err := messages.GetMessageByRemote(ctx, accountID, directCID, "1700000059000")
	if err != nil || syncMsg.ReceiptStatus != "read" {
		t.Fatalf("out-of-order synced outgoing message = (%+v, %v), want receipt_status=read", syncMsg, err)
	}

	// 3. Non-conversational marker does NOT bulk-mark earlier outgoing messages read.
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000049900,"dataMessage":{"timestamp":1700000049900,"isExpirationUpdate":true}}}`, selfNum, peerNum))
	assertReceiptStatus("m-direct-within-grace", "")
	assertReceiptStatus("m-direct-quote", "")

	// 4. Conversational 1:1 incoming reply with quote marks quoted message read (even inside 5s grace window)
	// and skips m-direct-within-grace (inside 5s grace window), while promoting m-direct-1 <= 1700000050000-5000.
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000050000,"dataMessage":{"timestamp":1700000050000,"message":"saw this!","quote":{"id":1700000049000,"authorNumber":"%s","text":"m-direct-quote"}}}}`, selfNum, peerNum, selfNum))
	assertReceiptStatus("m-direct-1", "read")
	assertReceiptStatus("m-direct-quote", "read")
	assertReceiptStatus("m-direct-within-grace", "")

	// 5. Reaction on outgoing Signal message marks target read.
	ingestLine(t, fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700000051000,"dataMessage":{"timestamp":1700000051000,"reaction":{"emoji":"👍","targetAuthorNumber":"%s","targetSentTimestamp":1700000049500}}}}`, selfNum, peerNum, selfNum))
	assertReceiptStatus("m-direct-react", "read")

	// 6. WhatsApp peer receipt also updates v2 receipt_status cleanly.
	waRec := bridge.RawIngressRecord{
		AccountID:    waAccount,
		Generation:   1,
		DedupeKey:    "wa-receipt-1",
		Codec:        WhatsAppCodec,
		CodecVersion: WhatsAppCodecVersion,
		ReceivedAt:   now(),
		Payload:      []byte(`{"kind":"receipt","chat_jid":"15551234567@s.whatsapp.net","sender_jid":"15551234567@s.whatsapp.net","timestamp_ms":1700000031000,"receipt_type":"read","message_ids":["wa-out-1"]}`),
	}
	if err := sink.AppendIngress(ctx, waRec); err != nil {
		t.Fatalf("AppendIngress(wa): %v", err)
	}
	worker.drain(ctx)
	assertReceiptStatus("m-wa-1", "read")
}

func TestWorkerSignalReceiptsPendingPersistSecurityAndAuthorlessQuote(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v2-signal-round4.sqlite3")
	store := openCachedV2TestStore(t, dbPath)

	const (
		accountID      = "signal-primary"
		selfNum        = "+15550000000"
		peerNum        = "+15551234567"
		peerACI        = "22222222-3333-4444-5555-666666666666"
		inactiveNum    = "+15557770001"
		directCID      = "conv-signal-direct"
		directTwoCID   = "conv-signal-direct-2"
		groupActiveCID = "conv-signal-group-active"
		groupEmptyCID  = "conv-signal-group-empty"
		nowMS          = int64(1_700_000_000_000)
	)
	ctx := context.Background()
	now := func() time.Time { return time.UnixMilli(nowMS) }
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: accountID, BridgeKey: "signal_cli", Mode: sqlite.AccountModeLive,
		Enabled: true, ConfigJSON: `{}`, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}

	seedV2SignalPersonIdentity(t, store, accountID, peerNum, peerACI, nowMS)
	peerE164Key, _ := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), peerNum)
	peerIdentity, _ := store.GetIdentityByCanonical(accountID, sqlite.IdentityKind(peerE164Key.Kind), peerE164Key.Canonical)
	inactiveKey, _ := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), inactiveNum)
	inactiveIdentity := sqlite.Identity{
		IdentityID: "id-inactive", AccountID: accountID, Kind: sqlite.IdentityKind(inactiveKey.Kind),
		RawValue: inactiveNum, CanonicalValue: inactiveKey.Canonical, DisplayName: "Inactive",
		MetadataJSON: `{}`, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}
	if err := store.UpsertIdentity(inactiveIdentity); err != nil {
		t.Fatalf("UpsertIdentity(inactive): %v", err)
	}
	selfKey, _ := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), selfNum)
	selfIdentity := sqlite.Identity{
		IdentityID: "id-self", AccountID: accountID, Kind: sqlite.IdentityKind(selfKey.Kind),
		RawValue: selfNum, CanonicalValue: selfKey.Canonical, IsSelf: true,
		MetadataJSON: `{}`, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}
	if err := store.UpsertIdentity(selfIdentity); err != nil {
		t.Fatalf("UpsertIdentity(self): %v", err)
	}

	for _, conv := range []sqlite.Conversation{
		{
			ConversationID: directCID, AccountID: accountID,
			RemoteConversationID: "signal:" + peerNum, Kind: sqlite.ConversationKindDirect,
			Title: "Peer", NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: directTwoCID, AccountID: accountID,
			RemoteConversationID: "signal:" + peerNum + "#dup", Kind: sqlite.ConversationKindDirect,
			Title: "Peer 2", NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: groupActiveCID, AccountID: accountID,
			RemoteConversationID: "signal-group:active-grp", Kind: sqlite.ConversationKindGroup,
			Title: "Active Group", NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: groupEmptyCID, AccountID: accountID,
			RemoteConversationID: "signal-group:empty-grp", Kind: sqlite.ConversationKindGroup,
			Title: "Empty Group", NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
	} {
		if err := store.UpsertConversation(conv); err != nil {
			t.Fatalf("UpsertConversation(%s): %v", conv.ConversationID, err)
		}
	}
	if err := store.ReplaceConversationParticipants(directCID, []sqlite.ConversationParticipant{
		{AccountID: accountID, ConversationID: directCID, IdentityID: selfIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: accountID, ConversationID: directCID, IdentityID: peerIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(direct): %v", err)
	}
	if err := store.ReplaceConversationParticipants(groupActiveCID, []sqlite.ConversationParticipant{
		{AccountID: accountID, ConversationID: groupActiveCID, IdentityID: selfIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: accountID, ConversationID: groupActiveCID, IdentityID: inactiveIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: false},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(groupActive): %v", err)
	}

	openHarness := func(s *sqlite.Store) (*sqlite.MessageRepository, *sqlite.OutboxRepository, *Worker, *Sink) {
		msgs, _ := sqlite.NewMessageRepository(s, now)
		reacts, _ := sqlite.NewReactionRepository(s, now)
		ob, _ := sqlite.NewOutboxRepository(s, now)
		counters := &Counters{}
		w, _ := NewWorker(WorkerConfig{
			Store: s, Messages: msgs, Reactions: reacts, Counters: counters,
			Decoders: []DecoderRegistration{{Codec: SignalJSONRPCCodec, Platform: bridge.PlatformSignal, Decoder: NewSignalDecoder()}},
		})
		sk, _ := NewSink(SinkConfig{Messages: msgs, Worker: w, Counters: counters})
		return msgs, ob, w, sk
	}
	msgs, outbox, worker, sink := openHarness(store)

	// Seed an unconfirmed outbox item (simulating EchoExpected=false where receipt arrives before Confirm).
	_, _, err := outbox.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
		OutboxID: "ob-early-sig", AccountID: accountID, ConversationID: directCID,
		Kind: sqlite.OutboxKindText, IdempotencyKey: "idem-early-sig", PayloadHash: "hash-early-sig",
		Operation: "send_text", LocalMessageID: "m-early-sig", TransportRequestID: "req-early-sig",
	}, sqlite.Message{
		MessageID: "m-early-sig", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: "req-early-sig", Direction: sqlite.MessageDirectionOutgoing,
		Body: "before confirm", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	if err != nil {
		t.Fatalf("enqueue early sig: %v", err)
	}
	leases, _ := outbox.LeaseDue(ctx, sqlite.LeaseRequest{Owner: "t", Now: now(), Duration: time.Minute, Limit: 10})
	if len(leases) != 1 {
		t.Fatalf("leases = %d, want 1", len(leases))
	}
	_ = outbox.MarkTransportCalled(ctx, sqlite.Attempt{OutboxID: leases[0].OutboxID, LeaseToken: *leases[0].LeaseToken})

	// Seed group messages for is_active=0 and rosterless group tests, plus ambiguous twin-conv messages.
	for _, m := range []sqlite.Message{
		{
			MessageID: "m-grp-inactive", ConversationID: groupActiveCID, AccountID: accountID,
			RemoteMessageID: "1700001010000", Direction: sqlite.MessageDirectionOutgoing,
			Body: "grp", State: sqlite.MessageStateActive, OccurredAtMS: 1700001010000,
		},
		{
			MessageID: "m-grp-empty", ConversationID: groupEmptyCID, AccountID: accountID,
			RemoteMessageID: "1700001020000", Direction: sqlite.MessageDirectionOutgoing,
			Body: "empty grp", State: sqlite.MessageStateActive, OccurredAtMS: 1700001020000,
		},
		{
			MessageID: "m-ambig-1", ConversationID: directCID, AccountID: accountID,
			RemoteMessageID: "1700001030000", Direction: sqlite.MessageDirectionOutgoing,
			Body: "twin 1", State: sqlite.MessageStateActive, OccurredAtMS: 1700001030000,
		},
		{
			MessageID: "m-ambig-2", ConversationID: directTwoCID, AccountID: accountID,
			RemoteMessageID: "1700001030000", Direction: sqlite.MessageDirectionOutgoing,
			Body: "twin 2", State: sqlite.MessageStateActive, OccurredAtMS: 1700001030000,
		},
	} {
		if err := msgs.ImportMessage(ctx, sqlite.MessageProjection{Message: m}); err != nil {
			t.Fatalf("ImportMessage(%s): %v", m.MessageID, err)
		}
	}

	ingest := func(line string) {
		rec, _, err := BuildSignalIngress(accountID, 1, selfNum, []byte(line), "", "", now())
		if err != nil {
			t.Fatalf("BuildSignalIngress: %v", err)
		}
		if err := sink.AppendIngress(ctx, *rec); err != nil {
			t.Fatalf("AppendIngress: %v", err)
		}
		worker.drain(ctx)
	}

	// 1. Early receipt arrives BEFORE Confirm and BEFORE process restart.
	ingest(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001001500,"receiptMessage":{"when":1700001001500,"isRead":true,"timestamps":[1700001001000]}}}`, selfNum, peerNum))
	// 2. Inactive group member receipt must be rejected.
	ingest(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001010500,"receiptMessage":{"when":1700001010500,"isRead":true,"timestamps":[1700001010000]}}}`, selfNum, inactiveNum))
	// 3. Rosterless group must reject receipts rather than falling back to allow-any.
	ingest(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001020500,"receiptMessage":{"when":1700001020500,"isRead":true,"timestamps":[1700001020000]}}}`, selfNum, peerNum))
	// 4. Multi-thread collision where >1 verified candidate exists updates neither row.
	ingest(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001030500,"receiptMessage":{"when":1700001030500,"isRead":true,"timestamps":[1700001030000]}}}`, selfNum, peerNum))

	for _, id := range []string{"m-grp-inactive", "m-grp-empty", "m-ambig-1", "m-ambig-2"} {
		row, err := msgs.GetMessage(ctx, id)
		if err != nil || row.ReceiptStatus != "" {
			t.Fatalf("%s receipt_status = (%q, %v), want empty", id, row.ReceiptStatus, err)
		}
	}
	// Rosterless group rejections must NOT pile up in pending_peer_receipts.
	_ = store.Close()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(dbPath): %v", err)
	}
	var grpPending int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_peer_receipts WHERE remote_message_id = '1700001020000'`).Scan(&grpPending); err != nil {
		_ = rawDB.Close()
		t.Fatalf("count pending for rosterless group: %v", err)
	}
	_ = rawDB.Close()
	if grpPending != 0 {
		t.Fatalf("pending_peer_receipts count for rosterless group = %d, want 0", grpPending)
	}

	// Simulate worker restart before Outbox.Confirm runs!
	reopened, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen sqlite.Open: %v", err)
	}
	defer reopened.Close()
	msgs2, outbox2, worker2, sink2 := openHarness(reopened)

	if err := outbox2.Confirm(ctx, sqlite.Confirmation{
		OutboxID: leases[0].OutboxID, LeaseToken: *leases[0].LeaseToken, ResultRemoteID: "1700001001000",
	}); err != nil {
		t.Fatalf("Confirm after restart: %v", err)
	}
	confirmedRow, err := msgs2.GetMessage(ctx, "m-early-sig")
	if err != nil || confirmedRow.ReceiptStatus != "read" {
		t.Fatalf("m-early-sig after Confirm = (%+v, %v), want receipt_status=read", confirmedRow, err)
	}

	// 4b. Retry Signal receipt upgrade when Outbox.Confirm deletes an echo duplicate mid-flight.
	const raceTS = "1700001035000"
	_, _, err = outbox2.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
		OutboxID: "ob-echo-race", AccountID: accountID, ConversationID: directCID,
		Kind: sqlite.OutboxKindText, IdempotencyKey: "idem-echo-race", PayloadHash: "hash-echo-race",
		Operation: "send_text", LocalMessageID: "m-local-race", TransportRequestID: "req-echo-race",
	}, sqlite.Message{
		MessageID: "m-local-race", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: "req-echo-race", Direction: sqlite.MessageDirectionOutgoing,
		Body: "echo race msg", State: sqlite.MessageStateActive, OccurredAtMS: 1700001035000,
	})
	if err != nil {
		t.Fatalf("enqueue echo race: %v", err)
	}
	raceLeases, err := outbox2.LeaseDue(ctx, sqlite.LeaseRequest{Owner: "t", Now: now(), Duration: time.Minute, Limit: 10})
	if err != nil || len(raceLeases) != 1 {
		t.Fatalf("LeaseDue(echo race): (%+v, %v)", raceLeases, err)
	}
	if err := outbox2.MarkTransportCalled(ctx, sqlite.Attempt{OutboxID: raceLeases[0].OutboxID, LeaseToken: *raceLeases[0].LeaseToken}); err != nil {
		t.Fatalf("MarkTransportCalled(echo race): %v", err)
	}
	if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "m-echo-race", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: raceTS, Direction: sqlite.MessageDirectionOutgoing,
		Body: "echo race msg", State: sqlite.MessageStateActive, OccurredAtMS: 1700001035000,
	}}); err != nil {
		t.Fatalf("ImportMessage(echo-race): %v", err)
	}
	worker2.fault = func(point string) error {
		if point == "before_signal_receipt_upgrade" {
			return outbox2.Confirm(ctx, sqlite.Confirmation{
				OutboxID: raceLeases[0].OutboxID, LeaseToken: *raceLeases[0].LeaseToken, ResultRemoteID: raceTS,
			})
		}
		return nil
	}
	raceRec, _, err := BuildSignalIngress(accountID, 1, selfNum, fmt.Appendf(nil, `{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001035500,"receiptMessage":{"when":1700001035500,"isRead":true,"timestamps":[%s]}}}`, selfNum, peerNum, raceTS), "", "", now())
	if err != nil {
		t.Fatalf("BuildSignalIngress(echo race): %v", err)
	}
	if err := sink2.AppendIngress(ctx, *raceRec); err != nil {
		t.Fatalf("AppendIngress(echo race): %v", err)
	}
	worker2.drain(ctx)
	worker2.fault = nil
	raceSurvivor, err := msgs2.GetMessage(ctx, "m-local-race")
	if err != nil || raceSurvivor.ReceiptStatus != "read" {
		t.Fatalf("m-local-race after Confirm echo deletion retry = (%+v, %v), want receipt_status=read", raceSurvivor, err)
	}

	// 5. Authorless 1:1 Signal quote resolves ReplyToRemoteID cleanly to peer message (sent with ACI, quoted without author) and own outgoing message.
	ingest2 := func(line string) {
		rec, _, err := BuildSignalIngress(accountID, 1, selfNum, []byte(line), "", "", now())
		if err != nil {
			t.Fatalf("BuildSignalIngress: %v", err)
		}
		if err := sink2.AppendIngress(ctx, *rec); err != nil {
			t.Fatalf("AppendIngress: %v", err)
		}
		worker2.drain(ctx)
	}
	// Peer sends incoming message in directCID (sourceNumber) and another linked-ACI peer message exists in directCID.
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001040000,"dataMessage":{"timestamp":1700001040000,"message":"peer parent"}}}`, selfNum, peerNum))
	// Outgoing message in directCID quotes peer parent WITHOUT quote author.
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001041000,"syncMessage":{"sentMessage":{"destinationNumber":"%s","timestamp":1700001041000,"message":"authorless reply to peer","quote":{"id":1700001040000,"text":"peer parent"}}}}}`, selfNum, selfNum, peerNum))
	// Linked-ACI peer message inside directCID (stored under peerACI source hash) quoted without author.
	wantLinkedACIRemote := v2keys.SignalIncomingSourceID("signal:"+peerACI, peerACI, 1700001045000)
	if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "m-peer-aci-parent", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: wantLinkedACIRemote, Direction: sqlite.MessageDirectionIncoming,
		Body: "peer ACI parent", State: sqlite.MessageStateActive, OccurredAtMS: 1700001045000,
	}}); err != nil {
		t.Fatalf("ImportMessage(peer-aci): %v", err)
	}
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001046000,"syncMessage":{"sentMessage":{"destinationNumber":"%s","timestamp":1700001046000,"message":"authorless reply to linked ACI","quote":{"id":1700001045000,"text":"peer ACI parent"}}}}}`, selfNum, selfNum, peerNum))
	// Incoming message quotes our own confirmed outgoing message WITHOUT quote author.
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001042000,"dataMessage":{"timestamp":1700001042000,"message":"authorless reply to self","quote":{"id":1700001041000,"text":"authorless reply to peer"}}}}`, selfNum, peerNum))
	// Explicit quote of an outgoing message kept under local:<hash> resolves ReplyToRemoteID to local:<hash>,
	// while NOT upgrading the legacy local:<hash> row's receipt_status (P2-4).
	const localQuoteTS = int64(1700001047000)
	localAliasID := v2keys.SignalLocalAlias("signal:"+peerNum, localQuoteTS)
	if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "m-local-quoted-out", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: localAliasID, Direction: sqlite.MessageDirectionOutgoing,
		Body: "outgoing under local alias", State: sqlite.MessageStateActive, OccurredAtMS: localQuoteTS,
	}}); err != nil {
		t.Fatalf("ImportMessage(local-alias): %v", err)
	}
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001048000,"dataMessage":{"timestamp":1700001048000,"message":"quote local alias","quote":{"id":%d,"authorNumber":"%s","text":"outgoing under local alias"}}}}`, selfNum, peerNum, localQuoteTS, selfNum))
	// Peer receipt and reaction targeting localQuoteTS must also NOT mark the legacy local: row read,
	// while reactions still attach to it.
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001048200,"receiptMessage":{"when":1700001048200,"isRead":true,"timestamps":[%d]}}}`, selfNum, peerNum, localQuoteTS))
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001048400,"dataMessage":{"timestamp":1700001048400,"reaction":{"emoji":"👍","targetAuthorNumber":"%s","targetSentTimestamp":%d}}}}`, selfNum, peerNum, selfNum, localQuoteTS))
	localAliasRow, err := msgs2.GetMessage(ctx, "m-local-quoted-out")
	if err != nil || localAliasRow.ReceiptStatus != "" {
		t.Fatalf("legacy local: alias row after quote+receipt+reaction = (%+v, %v), want empty receipt_status", localAliasRow, err)
	}
	reacts2, err := sqlite.NewReactionRepository(reopened, now)
	if err != nil {
		t.Fatalf("NewReactionRepository: %v", err)
	}
	assertSingleActiveReaction(t, reacts2, "m-local-quoted-out", "👍", peerNum, false)

	wantPeerRemote := v2keys.SignalIncomingSourceID("signal:"+peerNum, peerNum, 1700001040000)
	replyToPeer, err := msgs2.GetMessageByRemote(ctx, accountID, directCID, "1700001041000")
	if err != nil || replyToPeer.ReplyToRemoteID == nil || *replyToPeer.ReplyToRemoteID != wantPeerRemote {
		t.Fatalf("authorless reply to peer = (%+v, %v), want ReplyToRemoteID=%q", replyToPeer, err, wantPeerRemote)
	}
	replyToLinkedACI, err := msgs2.GetMessageByRemote(ctx, accountID, directCID, "1700001046000")
	if err != nil || replyToLinkedACI.ReplyToRemoteID == nil || *replyToLinkedACI.ReplyToRemoteID != wantLinkedACIRemote {
		t.Fatalf("authorless reply to linked ACI = (%+v, %v), want ReplyToRemoteID=%q", replyToLinkedACI, err, wantLinkedACIRemote)
	}
	wantReplyToSelfRemote := v2keys.SignalIncomingSourceID("signal:"+peerNum, peerNum, 1700001042000)
	replyToSelf, err := msgs2.GetMessageByRemote(ctx, accountID, directCID, wantReplyToSelfRemote)
	if err != nil || replyToSelf.ReplyToRemoteID == nil || *replyToSelf.ReplyToRemoteID != "1700001041000" {
		t.Fatalf("authorless reply to self = (%+v, %v), want ReplyToRemoteID=1700001041000", replyToSelf, err)
	}
	wantQuoteLocalRemote := v2keys.SignalIncomingSourceID("signal:"+peerNum, peerNum, 1700001048000)
	quoteLocal, err := msgs2.GetMessageByRemote(ctx, accountID, directCID, wantQuoteLocalRemote)
	if err != nil || quoteLocal.ReplyToRemoteID == nil || *quoteLocal.ReplyToRemoteID != localAliasID {
		t.Fatalf("explicit quote of local alias = (%+v, %v), want ReplyToRemoteID=%q", quoteLocal, err, localAliasID)
	}

	// 6. Direct-conversation timestamp collision keeps buffering early receipt while intended send still holds req_.
	const collisionTS = "1700001050000"
	const otherPeerNum = "+15558880001"
	const otherDirectCID = "conv-signal-other-peer"
	seedV2SignalPersonIdentity(t, reopened, accountID, otherPeerNum, "99999999-8888-7777-6666-555555555555", nowMS)
	otherKey, _ := v2keys.IdentityKey(accountID, string(bridge.PlatformSignal), otherPeerNum)
	otherIdentity, _ := reopened.GetIdentityByCanonical(accountID, sqlite.IdentityKind(otherKey.Kind), otherKey.Canonical)
	if err := reopened.UpsertConversation(sqlite.Conversation{
		ConversationID: otherDirectCID, AccountID: accountID,
		RemoteConversationID: "signal:" + otherPeerNum, Kind: sqlite.ConversationKindDirect,
		Title: "Other Peer", NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(otherDirect): %v", err)
	}
	if err := reopened.ReplaceConversationParticipants(otherDirectCID, []sqlite.ConversationParticipant{
		{AccountID: accountID, ConversationID: otherDirectCID, IdentityID: selfIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: accountID, ConversationID: otherDirectCID, IdentityID: otherIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(otherDirect): %v", err)
	}
	if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "m-other-collision", ConversationID: otherDirectCID, AccountID: accountID,
		RemoteMessageID: collisionTS, Direction: sqlite.MessageDirectionOutgoing,
		Body: "other peer msg at same ms", State: sqlite.MessageStateActive, OccurredAtMS: 1700001050000,
	}}); err != nil {
		t.Fatalf("ImportMessage(other-collision): %v", err)
	}
	_, _, err = outbox2.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
		OutboxID: "ob-colliding-direct", AccountID: accountID, ConversationID: directCID,
		Kind: sqlite.OutboxKindText, IdempotencyKey: "idem-colliding-direct", PayloadHash: "hash-colliding-direct",
		Operation: "send_text", LocalMessageID: "m-direct-collision", TransportRequestID: "req-colliding-direct",
	}, sqlite.Message{
		MessageID: "m-direct-collision", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: "req-colliding-direct", Direction: sqlite.MessageDirectionOutgoing,
		Body: "colliding send waiting for confirm", State: sqlite.MessageStateActive, OccurredAtMS: 1700001050000,
	})
	if err != nil {
		t.Fatalf("enqueue colliding direct: %v", err)
	}
	collLeases, err := outbox2.LeaseDue(ctx, sqlite.LeaseRequest{Owner: "t", Now: now(), Duration: time.Minute, Limit: 10})
	if err != nil || len(collLeases) != 1 {
		t.Fatalf("LeaseDue(colliding direct): (%+v, %v)", collLeases, err)
	}
	if err := outbox2.MarkTransportCalled(ctx, sqlite.Attempt{OutboxID: collLeases[0].OutboxID, LeaseToken: *collLeases[0].LeaseToken}); err != nil {
		t.Fatalf("MarkTransportCalled(colliding direct): %v", err)
	}
	// Peer sends early receipt for 1700001050000 while only otherDirectCID holds that ts.
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001050500,"receiptMessage":{"when":1700001050500,"isRead":true,"timestamps":[%s]}}}`, selfNum, peerNum, collisionTS))
	if otherRow, err := msgs2.GetMessage(ctx, "m-other-collision"); err != nil || otherRow.ReceiptStatus != "" {
		t.Fatalf("m-other-collision unexpectedly updated = (%+v, %v)", otherRow, err)
	}
	if err := outbox2.Confirm(ctx, sqlite.Confirmation{
		OutboxID: collLeases[0].OutboxID, LeaseToken: *collLeases[0].LeaseToken, ResultRemoteID: collisionTS,
	}); err != nil {
		t.Fatalf("Confirm(colliding direct): %v", err)
	}
	if collRow, err := msgs2.GetMessage(ctx, "m-direct-collision"); err != nil || collRow.ReceiptStatus != "read" {
		t.Fatalf("m-direct-collision after Confirm = (%+v, %v), want read", collRow, err)
	}

	// 7. Early receipt buffered BEFORE Outbox.Confirm for a rosterless v2 group is dropped during Confirm drain.
	const grpEarlyTS = "1700001051000"
	_, _, err = outbox2.EnqueueOutgoingMessage(ctx, sqlite.NewOutboxItem{
		OutboxID: "ob-grp-early", AccountID: accountID, ConversationID: groupEmptyCID,
		Kind: sqlite.OutboxKindText, IdempotencyKey: "idem-grp-early", PayloadHash: "hash-grp-early",
		Operation: "send_text", LocalMessageID: "m-grp-early", TransportRequestID: "req-grp-early",
	}, sqlite.Message{
		MessageID: "m-grp-early", ConversationID: groupEmptyCID, AccountID: accountID,
		RemoteMessageID: "req-grp-early", Direction: sqlite.MessageDirectionOutgoing,
		Body: "early grp msg", State: sqlite.MessageStateActive, OccurredAtMS: 1700001051000,
	})
	if err != nil {
		t.Fatalf("enqueue grp early: %v", err)
	}
	grpLeases, err := outbox2.LeaseDue(ctx, sqlite.LeaseRequest{Owner: "t", Now: now(), Duration: time.Minute, Limit: 10})
	if err != nil || len(grpLeases) != 1 {
		t.Fatalf("LeaseDue(grp early): (%+v, %v)", grpLeases, err)
	}
	if err := outbox2.MarkTransportCalled(ctx, sqlite.Attempt{OutboxID: grpLeases[0].OutboxID, LeaseToken: *grpLeases[0].LeaseToken}); err != nil {
		t.Fatalf("MarkTransportCalled(grp early): %v", err)
	}
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001051500,"receiptMessage":{"when":1700001051500,"isRead":true,"timestamps":[%s]}}}`, selfNum, peerNum, grpEarlyTS))
	if err := outbox2.Confirm(ctx, sqlite.Confirmation{
		OutboxID: grpLeases[0].OutboxID, LeaseToken: *grpLeases[0].LeaseToken, ResultRemoteID: grpEarlyTS,
	}); err != nil {
		t.Fatalf("Confirm(grp early): %v", err)
	}
	if grpRow, err := msgs2.GetMessage(ctx, "m-grp-early"); err != nil || grpRow.ReceiptStatus != "" {
		t.Fatalf("m-grp-early receipt_status = (%+v, %v), want empty", grpRow, err)
	}

	// 7b. Post-save recheck deletes newly persisted pending receipt when a rosterless group
	// outgoing message lands between initial lookup and SavePendingPeerReceipt (tested via
	// ImportMessage rather than Outbox.Confirm so Confirm's best-effort reconcile doesn't mask the worker fix).
	const grpRaceTS = "1700001051900"
	worker2.fault = func(point string) error {
		if point == "before_signal_pending_recheck" {
			return msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
				MessageID: "m-grp-recheck", ConversationID: groupEmptyCID, AccountID: accountID,
				RemoteMessageID: grpRaceTS, Direction: sqlite.MessageDirectionOutgoing,
				Body: "recheck grp msg", State: sqlite.MessageStateActive, OccurredAtMS: 1700001051900,
			}})
		}
		return nil
	}
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001051950,"receiptMessage":{"when":1700001051950,"isRead":true,"timestamps":[%s]}}}`, selfNum, peerNum, grpRaceTS))
	worker2.fault = nil
	if grpRecheckRow, err := msgs2.GetMessage(ctx, "m-grp-recheck"); err != nil || grpRecheckRow.ReceiptStatus != "" {
		t.Fatalf("m-grp-recheck receipt_status = (%+v, %v), want empty", grpRecheckRow, err)
	}
	preDrainDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(preDrain): %v", err)
	}
	var preDrainGrpRecheck int
	err = preDrainDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_peer_receipts WHERE remote_message_id = ?`, grpRaceTS).Scan(&preDrainGrpRecheck)
	_ = preDrainDB.Close()
	if err != nil || preDrainGrpRecheck != 0 {
		t.Fatalf("pending rows immediately after recheck = (%d, %v), want 0 (deleted by worker recheck)", preDrainGrpRecheck, err)
	}

	// 8. Worker.Run drains leftover pending_peer_receipts (e.g. from crash/timeout after Confirm commit).
	if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "m-startup-worker", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: "1700001052000", Direction: sqlite.MessageDirectionOutgoing,
		Body: "startup drain target", State: sqlite.MessageStateActive, OccurredAtMS: 1700001052000,
	}}); err != nil {
		t.Fatalf("ImportMessage(startup-worker): %v", err)
	}
	if err := msgs2.SavePendingPeerReceipt(ctx, sqlite.PendingPeerReceipt{
		AccountID: accountID, RemoteMessageID: "1700001052000", ActorRaw: peerNum, ReceiptStatus: "read",
	}); err != nil {
		t.Fatalf("SavePendingPeerReceipt(startup-worker): %v", err)
	}
	changeCh := worker2.Changes()
	runCtx, cancelRun := context.WithCancel(ctx)
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- worker2.Run(runCtx)
	}()
	select {
	case <-changeCh:
	case <-time.After(5 * time.Second):
		cancelRun()
		t.Fatal("timed out waiting for Worker.Run startup pending receipt drain change signal")
	}
	cancelRun()
	if runErr := <-runErrCh; runErr != nil {
		t.Fatalf("Worker.Run() err = %v", runErr)
	}
	startupRow, err := msgs2.GetMessage(ctx, "m-startup-worker")
	if err != nil || startupRow.ReceiptStatus != "read" {
		t.Fatalf("m-startup-worker after Worker.Run = (%+v, %v), want read", startupRow, err)
	}

	// 9. Round 9 P2-2: Unconfirmed local:<sha1> group send at T must stay in the
	// ambiguity count so a receipt from group member P at T never upgrades a
	// colliding direct send D to P at the same timestamp T (both live and via pending replay).
	const aliasAmbigTS = int64(1700001053000)
	const aliasAmbigTSStr = "1700001053000"
	const grpWithPeerCID = "conv-signal-group-with-peer"
	const grpWithPeerRemoteID = "signal-group:group-with-peer"
	if err := reopened.UpsertConversation(sqlite.Conversation{
		ConversationID: grpWithPeerCID, AccountID: accountID,
		RemoteConversationID: grpWithPeerRemoteID, Kind: sqlite.ConversationKindGroup,
		Title: "Group With Peer", NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: `{}`, LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(groupWithPeer): %v", err)
	}
	if err := reopened.ReplaceConversationParticipants(grpWithPeerCID, []sqlite.ConversationParticipant{
		{AccountID: accountID, ConversationID: grpWithPeerCID, IdentityID: selfIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: accountID, ConversationID: grpWithPeerCID, IdentityID: peerIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(groupWithPeer): %v", err)
	}
	grpAliasID := v2keys.SignalLocalAlias(grpWithPeerRemoteID, aliasAmbigTS)
	if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "m-grp-local-ambig", ConversationID: grpWithPeerCID, AccountID: accountID,
		RemoteMessageID: grpAliasID, Direction: sqlite.MessageDirectionOutgoing,
		Body: "group local send", State: sqlite.MessageStateActive, OccurredAtMS: aliasAmbigTS,
	}}); err != nil {
		t.Fatalf("ImportMessage(m-grp-local-ambig): %v", err)
	}
	if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "m-direct-local-ambig", ConversationID: directCID, AccountID: accountID,
		RemoteMessageID: aliasAmbigTSStr, Direction: sqlite.MessageDirectionOutgoing,
		Body: "direct colliding send", State: sqlite.MessageStateActive, OccurredAtMS: aliasAmbigTS,
	}}); err != nil {
		t.Fatalf("ImportMessage(m-direct-local-ambig): %v", err)
	}
	ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":1700001053500,"receiptMessage":{"when":1700001053500,"isRead":true,"timestamps":[%s]}}}`, selfNum, peerNum, aliasAmbigTSStr))
	if grpAliasRow, err := msgs2.GetMessage(ctx, "m-grp-local-ambig"); err != nil || grpAliasRow.ReceiptStatus != "" {
		t.Fatalf("m-grp-local-ambig after live receipt = (%+v, %v), want empty receipt_status", grpAliasRow, err)
	}
	if directAmbigRow, err := msgs2.GetMessage(ctx, "m-direct-local-ambig"); err != nil || directAmbigRow.ReceiptStatus != "" {
		t.Fatalf("m-direct-local-ambig after live receipt = (%+v, %v), want empty receipt_status (blocked by group alias ambiguity)", directAmbigRow, err)
	}
	// Pending replay path (DrainPendingPeerReceipts) must enforce the same ambiguity guard.
	if err := msgs2.SavePendingPeerReceipt(ctx, sqlite.PendingPeerReceipt{
		AccountID: accountID, RemoteMessageID: aliasAmbigTSStr, ActorRaw: peerNum, ReceiptStatus: "read",
	}); err != nil {
		t.Fatalf("SavePendingPeerReceipt(ambig): %v", err)
	}
	if applied, err := msgs2.DrainPendingPeerReceipts(ctx); err != nil || applied != 0 {
		t.Fatalf("DrainPendingPeerReceipts(ambig) = (%d, %v), want (0, nil)", applied, err)
	}
	if directAmbigRow, err := msgs2.GetMessage(ctx, "m-direct-local-ambig"); err != nil || directAmbigRow.ReceiptStatus != "" {
		t.Fatalf("m-direct-local-ambig after pending drain = (%+v, %v), want empty receipt_status", directAmbigRow, err)
	}

	// 10. Round 10 P2-2: If a group candidate G at timestamp T lacks an active roster
	// row for peer P (either rosterless group or active roster missing P), a colliding
	// direct send D to P at the same timestamp T must NOT be upgraded on either live
	// ingest or pending replay.
	type groupDirectCollisionCase struct {
		name    string
		groupID string
		ts      int64
		tsStr   string
		msgPref string
	}
	groupDirectCollisions := []groupDirectCollisionCase{
		{
			name:    "rosterless group",
			groupID: groupEmptyCID,
			ts:      1700001054000,
			tsStr:   "1700001054000",
			msgPref: "rosterless",
		},
		{
			name:    "active group roster missing peer",
			groupID: groupActiveCID,
			ts:      1700001055000,
			tsStr:   "1700001055000",
			msgPref: "missing-peer",
		},
	}
	for _, tc := range groupDirectCollisions {
		grpMsgID := "m-grp-" + tc.msgPref
		dirMsgID := "m-dir-" + tc.msgPref
		if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
			MessageID: grpMsgID, ConversationID: tc.groupID, AccountID: accountID,
			RemoteMessageID: tc.tsStr, Direction: sqlite.MessageDirectionOutgoing,
			Body: "group send", State: sqlite.MessageStateActive, OccurredAtMS: tc.ts,
		}}); err != nil {
			t.Fatalf("ImportMessage(%s): %v", grpMsgID, err)
		}
		if err := msgs2.ImportMessage(ctx, sqlite.MessageProjection{Message: sqlite.Message{
			MessageID: dirMsgID, ConversationID: directCID, AccountID: accountID,
			RemoteMessageID: tc.tsStr, Direction: sqlite.MessageDirectionOutgoing,
			Body: "direct send", State: sqlite.MessageStateActive, OccurredAtMS: tc.ts,
		}}); err != nil {
			t.Fatalf("ImportMessage(%s): %v", dirMsgID, err)
		}

		// Live worker path.
		ingest2(fmt.Sprintf(`{"account":"%s","envelope":{"sourceNumber":"%s","timestamp":%d,"receiptMessage":{"when":%d,"isRead":true,"timestamps":[%s]}}}`, selfNum, peerNum, tc.ts+500, tc.ts+500, tc.tsStr))
		if dirRow, err := msgs2.GetMessage(ctx, dirMsgID); err != nil || dirRow.ReceiptStatus != "" {
			t.Fatalf("%s live: %s receipt_status = (%+v, %v), want empty", tc.name, dirMsgID, dirRow, err)
		}
		if grpRow, err := msgs2.GetMessage(ctx, grpMsgID); err != nil || grpRow.ReceiptStatus != "" {
			t.Fatalf("%s live: %s receipt_status = (%+v, %v), want empty", tc.name, grpMsgID, grpRow, err)
		}

		// Pending replay path (DrainPendingPeerReceipts).
		if err := msgs2.SavePendingPeerReceipt(ctx, sqlite.PendingPeerReceipt{
			AccountID: accountID, RemoteMessageID: tc.tsStr, ActorRaw: peerNum, ReceiptStatus: "read",
		}); err != nil {
			t.Fatalf("%s SavePendingPeerReceipt: %v", tc.name, err)
		}
		if applied, err := msgs2.DrainPendingPeerReceipts(ctx); err != nil || applied != 0 {
			t.Fatalf("%s DrainPendingPeerReceipts = (%d, %v), want (0, nil)", tc.name, applied, err)
		}
		if dirRow, err := msgs2.GetMessage(ctx, dirMsgID); err != nil || dirRow.ReceiptStatus != "" {
			t.Fatalf("%s replay: %s receipt_status = (%+v, %v), want empty", tc.name, dirMsgID, dirRow, err)
		}
	}

	_ = reopened.Close()
	rawDB2, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(dbPath) final: %v", err)
	}
	defer rawDB2.Close()
	var leftGrp, leftGrpRecheck, leftStartup, leftAmbig int
	if err := rawDB2.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_peer_receipts WHERE remote_message_id = ?`, grpEarlyTS).Scan(&leftGrp); err != nil || leftGrp != 0 {
		t.Fatalf("pending rows for dropped rosterless group = (%d, %v), want 0", leftGrp, err)
	}
	if err := rawDB2.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_peer_receipts WHERE remote_message_id = ?`, grpRaceTS).Scan(&leftGrpRecheck); err != nil || leftGrpRecheck != 0 {
		t.Fatalf("pending rows for recheck-skipped rosterless group = (%d, %v), want 0", leftGrpRecheck, err)
	}
	if err := rawDB2.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_peer_receipts WHERE remote_message_id = '1700001052000'`).Scan(&leftStartup); err != nil || leftStartup != 0 {
		t.Fatalf("pending rows for startup-drained receipt = (%d, %v), want 0", leftStartup, err)
	}
	if err := rawDB2.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_peer_receipts WHERE remote_message_id = ?`, aliasAmbigTSStr).Scan(&leftAmbig); err != nil || leftAmbig != 0 {
		t.Fatalf("pending rows for ambiguous group-alias receipt = (%d, %v), want 0", leftAmbig, err)
	}
	for _, tc := range groupDirectCollisions {
		var pending int
		if err := rawDB2.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_peer_receipts WHERE remote_message_id = ?`, tc.tsStr).Scan(&pending); err != nil || pending != 0 {
			t.Fatalf("%s pending_peer_receipts count = (%d, %v), want 0", tc.name, pending, err)
		}
	}
}
