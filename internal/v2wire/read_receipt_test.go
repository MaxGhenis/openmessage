package v2wire

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func projectV2TestMessageWithHistory(t *testing.T, v2 *sqlite.Store, msg sqlite.Message) {
	t.Helper()
	projectV2TestMessage(t, v2, msg)
}

func TestSubmitMarkReadV2EnqueuesReceiptAndAdvancesCursor(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.UnixMilli(1_900_000_010_000)
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID:   "signal-primary",
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: now.UnixMilli(),
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-sig-conv",
		AccountID:            "signal-primary",
		RemoteConversationID: "signal:+15551112222",
		Kind:                 sqlite.ConversationKindDirect,
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		LastMessageAtMS:      1_900_000_005_000,
		CreatedAtMS:          now.UnixMilli(),
		UpdatedAtMS:          now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID:       "v2-msg-old",
		ConversationID:  "v2-sig-conv",
		AccountID:       "signal-primary",
		RemoteMessageID: "old-remote",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "old",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_900_000_001_000,
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID:       "v2-msg-new",
		ConversationID:  "v2-sig-conv",
		AccountID:       "signal-primary",
		RemoteMessageID: "new-remote",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "new",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_900_000_005_000,
	})

	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		"signal-primary": {ReadReceipts: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := NativeDeps{V2: v2, Service: service, Registry: registry}

	// Without prior cursor: acknowledges only the latest incoming message.
	if _, err := SubmitMarkReadV2(context.Background(), deps, "signal:+15551112222", true, now); err != nil {
		t.Fatalf("SubmitMarkReadV2(initial) err = %v", err)
	}
	pending, err := service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Kind != sqlite.OutboxKindRead {
		t.Fatalf("pending outbox = %+v, want 1 read item", pending)
	}

	// Repeating without new messages does not enqueue duplicates.
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-sig-conv", true, now.Add(time.Second)); err != nil {
		t.Fatalf("SubmitMarkReadV2(repeat) err = %v", err)
	}
	pending, err = service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending count after repeat = %d, want 1", len(pending))
	}

	// When paused (sendReceipt=false), advances cursor without enqueuing an outbox item.
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID:       "v2-msg-paused",
		ConversationID:  "v2-sig-conv",
		AccountID:       "signal-primary",
		RemoteMessageID: "paused-remote",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "paused",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    now.Add(2 * time.Second).UnixMilli(),
	})
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-sig-conv", false, now.Add(3*time.Second)); err != nil {
		t.Fatalf("SubmitMarkReadV2(paused) err = %v", err)
	}
	pending, err = service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending count when paused = %d, want 1", len(pending))
	}
}

func TestSubmitMarkReadV2ReusesMigratedDeviceSkipsRepliedAndUsesMessageTimestamps(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.UnixMilli(1_900_000_050_000)
	const accountID = "whatsapp-primary"
	migratedDeviceID := v2keys.LocalInstallationDeviceID(accountID)

	if err := v2.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   "whatsmeow",
		DisplayName: "WhatsApp",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: now.UnixMilli(),
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2.UpsertDevice(sqlite.Device{
		DeviceID:    migratedDeviceID,
		AccountID:   accountID,
		Kind:        sqlite.DeviceKindLocalInstallation,
		DisplayName: "OpenMessage",
		State:       sqlite.DeviceStateActive,
		IsCurrent:   true,
		CreatedAtMS: now.UnixMilli(),
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	// Conversation 1: migrated thread with an outgoing reply at the end and no read cursor yet.
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-replied",
		AccountID:            accountID,
		RemoteConversationID: "whatsapp:+15550001111",
		Kind:                 sqlite.ConversationKindDirect,
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		LastMessageAtMS:      1_900_000_002_000,
		CreatedAtMS:          now.UnixMilli(),
		UpdatedAtMS:          now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "replied-in", ConversationID: "v2-replied", AccountID: accountID,
		RemoteMessageID: "wa-in", Direction: sqlite.MessageDirectionIncoming, Body: "hi", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_001_000,
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "replied-out", ConversationID: "v2-replied", AccountID: accountID,
		RemoteMessageID: "wa-out", Direction: sqlite.MessageDirectionOutgoing, Body: "hey", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_002_000,
	})

	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		accountID: {ReadReceipts: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := NativeDeps{V2: v2, Service: service, Registry: registry}

	remoteID, err := SubmitMarkReadV2(context.Background(), deps, "v2-replied", true, now)
	if err != nil {
		t.Fatalf("SubmitMarkReadV2(replied) err = %v", err)
	}
	if remoteID != "whatsapp:+15550001111" {
		t.Fatalf("remoteID = %q, want whatsapp:+15550001111", remoteID)
	}
	if _, err := v2.GetDevice("local-primary:" + accountID); err == nil {
		t.Fatal("created duplicate local-primary device alongside migrated device")
	}
	pending, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
	if len(pending) != 0 {
		t.Fatalf("replied thread enqueued unsolicited receipt: %+v", pending)
	}
	cursor, err := v2.GetReadCursor(migratedDeviceID, "v2-replied")
	if err != nil {
		t.Fatal(err)
	}
	if cursor.LastReadAtMS != 1_900_000_002_000 {
		t.Fatalf("cursor.LastReadAtMS = %d, want 1_900_000_002_000 (not wall-clock now %d)", cursor.LastReadAtMS, now.UnixMilli())
	}

	// Same-second WhatsApp arrival with smaller MessageID after initial cursor still gets receipted.
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "aaa-same-sec", ConversationID: "v2-replied", AccountID: accountID,
		RemoteMessageID: "wa-same-sec", Direction: sqlite.MessageDirectionIncoming, Body: "same sec", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_002_000,
	})
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-replied", true, now.Add(time.Second)); err != nil {
		t.Fatalf("SubmitMarkReadV2(same-sec) err = %v", err)
	}
	pending, _ = service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
	if len(pending) != 1 {
		t.Fatalf("pending after same-second incoming = %d, want 1", len(pending))
	}
}

func TestSubmitMarkReadV2GoogleSameMSWhatsAppBurstAndClockSkew(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.UnixMilli(1_900_000_010_000)

	// 1. Google same-ms [M1, M2] must enqueue M2 on open 1 and NOT backwards-receipt M1 on open 2.
	for _, acc := range []sqlite.Account{
		{AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()},
		{AccountID: "whatsapp-primary", BridgeKey: "whatsmeow", DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()},
	} {
		if err := v2.UpsertAccount(acc); err != nil {
			t.Fatal(err)
		}
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "gm-same-ms", AccountID: "google-primary", RemoteConversationID: "gm-remote-1",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 1_900_000_000_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "gm-m1", ConversationID: "gm-same-ms", AccountID: "google-primary", RemoteMessageID: "r-gm1",
		Direction: sqlite.MessageDirectionIncoming, Body: "1", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000,
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "gm-m2", ConversationID: "gm-same-ms", AccountID: "google-primary", RemoteMessageID: "r-gm2",
		Direction: sqlite.MessageDirectionIncoming, Body: "2", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000,
	})

	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		"google-primary":   {ReadReceipts: true},
		"whatsapp-primary": {ReadReceipts: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := NativeDeps{V2: v2, Service: service, Registry: registry}

	if _, err := SubmitMarkReadV2(context.Background(), deps, "gm-same-ms", true, now); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitMarkReadV2(context.Background(), deps, "gm-same-ms", true, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	pending, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "gm-same-ms", Limit: 10})
	if len(pending) != 1 {
		t.Fatalf("gm-same-ms pending = %d, want exactly 1 (must not backwards-receipt M1)", len(pending))
	}
	// Uniform idempotency key prefix even for 1-item Google batch.
	outboxRepo, err := sqlite.NewOutboxRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	obItem, err := outboxRepo.FindByID(context.Background(), pending[0].OutboxID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "mark-read:" + v2keys.LocalInstallationDeviceID("google-primary") + ":gm-m2"; obItem.IdempotencyKey != want {
		t.Fatalf("single-target outbox idempotency_key = %q, want uniform %q", obItem.IdempotencyKey, want)
	}

	// 2. WhatsApp same-ms [X, OUT, Y] must receipt only Y and never leak past OUT on re-open.
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "wa-same-sec-out", AccountID: "whatsapp-primary", RemoteConversationID: "whatsapp:15551110000@s.whatsapp.net",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 1_900_000_000_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []sqlite.Message{
		{MessageID: "wa-x", ConversationID: "wa-same-sec-out", AccountID: "whatsapp-primary", RemoteMessageID: "rx", Direction: sqlite.MessageDirectionIncoming, Body: "x", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000},
		{MessageID: "wa-out", ConversationID: "wa-same-sec-out", AccountID: "whatsapp-primary", RemoteMessageID: "rout", Direction: sqlite.MessageDirectionOutgoing, Body: "out", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000},
		{MessageID: "wa-y", ConversationID: "wa-same-sec-out", AccountID: "whatsapp-primary", RemoteMessageID: "ry", Direction: sqlite.MessageDirectionIncoming, Body: "y", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000},
	} {
		projectV2TestMessage(t, v2, msg)
	}
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-same-sec-out", true, now); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-same-sec-out", true, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	waPending, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "wa-same-sec-out", Limit: 10})
	if len(waPending) != 1 {
		t.Fatalf("wa-same-sec-out pending = %d, want 1 (only Y, never X)", len(waPending))
	}

	// 3. Cursored burst > 50 (65 unread messages) + future-skewed timestamp followed by earlier-clocked arrivals.
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "wa-burst", AccountID: "whatsapp-primary", RemoteConversationID: "whatsapp:15559998888@s.whatsapp.net",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 1_900_000_000_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "burst-00", ConversationID: "wa-burst", AccountID: "whatsapp-primary", RemoteMessageID: "rb0",
		Direction: sqlite.MessageDirectionIncoming, Body: "anchor", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000,
	})
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-burst", true, now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 65; i++ {
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: fmt.Sprintf("burst-%02d", i), ConversationID: "wa-burst", AccountID: "whatsapp-primary", RemoteMessageID: fmt.Sprintf("rb%d", i),
			Direction: sqlite.MessageDirectionIncoming, Body: "msg", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_000_000 + int64(i*1000),
		})
	}
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-burst", true, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	burstPending, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "wa-burst", Limit: 100})
	if len(burstPending) != 66 {
		t.Fatalf("burstPending = %d, want 66 (1 anchor + all 65 new messages, no dropped head)", len(burstPending))
	}

	// Future-skewed message followed by two earlier-clocked messages still triggers receipts once and never loops.
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "burst-future", ConversationID: "wa-burst", AccountID: "whatsapp-primary", RemoteMessageID: "rfut",
		Direction: sqlite.MessageDirectionIncoming, Body: "future", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_120_000,
	})
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-burst", true, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "burst-skew1", ConversationID: "wa-burst", AccountID: "whatsapp-primary", RemoteMessageID: "rskew1",
		Direction: sqlite.MessageDirectionIncoming, Body: "skew1", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_100_000,
	})
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-burst", true, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "burst-skew2", ConversationID: "wa-burst", AccountID: "whatsapp-primary", RemoteMessageID: "rskew2",
		Direction: sqlite.MessageDirectionIncoming, Body: "skew2", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_110_000,
	})
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-burst", true, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitMarkReadV2(context.Background(), deps, "wa-burst", true, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	skewPending, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "wa-burst", Limit: 100})
	if len(skewPending) != 69 {
		t.Fatalf("skewPending = %d, want 69 (exact one receipt per message, no duplicate on future message)", len(skewPending))
	}
	_ = strings.TrimSpace("")
}

func TestSubmitMarkReadV2SeedsCrossDeviceCursorAndIgnoresErrUnsupported(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.UnixMilli(1_900_000_200_000)
	const accountID = "signal-primary"

	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: accountID, BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	// Seed a non-local migrated device holding an existing cursor at ts=2000.
	if err := v2.UpsertDevice(sqlite.Device{
		DeviceID: "migrated-other-device", AccountID: accountID, Kind: sqlite.DeviceKindRemoteEndpoint,
		DisplayName: "Phone", State: sqlite.DeviceStateActive, IsCurrent: false,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-cross-dev", AccountID: accountID, RemoteConversationID: "signal:+15553339999",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 2000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "cross-m1", ConversationID: "v2-cross-dev", AccountID: accountID, RemoteMessageID: "rcm1",
		Direction: sqlite.MessageDirectionIncoming, Body: "old read", State: sqlite.MessageStateActive, OccurredAtMS: 2000,
	})
	oldID := "cross-m1"
	if err := v2.UpsertReadCursor(sqlite.ReadCursor{
		AccountID: accountID, DeviceID: "migrated-other-device", ConversationID: "v2-cross-dev",
		LastReadMessageID: &oldID, LastReadAtMS: 2000, UpdatedAtMS: 2000,
	}); err != nil {
		t.Fatal(err)
	}

	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		accountID: {ReadReceipts: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := NativeDeps{V2: v2, Service: service, Registry: registry}

	// Opening on a fresh local device must seed from migrated-other-device and NOT re-receipt cross-m1.
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-cross-dev", true, now); err != nil {
		t.Fatalf("SubmitMarkReadV2(cross-device) err = %v", err)
	}
	pending, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-cross-dev", Limit: 10})
	if len(pending) != 0 {
		t.Fatalf("cross-device pending = %d, want 0", len(pending))
	}
	localCur, err := v2.GetReadCursor(v2keys.LocalInstallationDeviceID(accountID), "v2-cross-dev")
	if err != nil || localCur.LastReadAtMS != 2000 {
		t.Fatalf("seeded local cursor = %+v, err=%v; want LastReadAtMS=2000", localCur, err)
	}

	// When deps.Registry claims ReadReceipts=true but service's bridge registry rejects with ErrUnsupported,
	// SubmitMarkReadV2 still advances the local cursor and returns nil.
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "cross-m2", ConversationID: "v2-cross-dev", AccountID: accountID, RemoteMessageID: "rcm2",
		Direction: sqlite.MessageDirectionIncoming, Body: "new", State: sqlite.MessageStateActive, OccurredAtMS: 3000,
	})
	disabledService := newSubmitTestService(t, v2, submitTestRegistry{caps: map[string]bridge.CapabilitySet{}}, nil)
	depsMismatch := NativeDeps{V2: v2, Service: disabledService, Registry: registry}
	if _, err := SubmitMarkReadV2(context.Background(), depsMismatch, "v2-cross-dev", true, now.Add(time.Second)); err != nil {
		t.Fatalf("SubmitMarkReadV2(ErrUnsupported) err = %v, want nil", err)
	}
	updatedCur, err := v2.GetReadCursor(v2keys.LocalInstallationDeviceID(accountID), "v2-cross-dev")
	if err != nil || updatedCur.LastReadAtMS != 3000 {
		t.Fatalf("updated local cursor after ErrUnsupported = %+v, err=%v; want LastReadAtMS=3000", updatedCur, err)
	}
}

func TestSubmitMarkReadV2Round2Hardening(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.UnixMilli(1_900_000_500_000)
	const (
		sigAcc = "signal-primary"
		waAcc  = "whatsapp-primary"
	)
	for _, acc := range []sqlite.Account{
		{AccountID: sigAcc, BridgeKey: "signal_cli", DisplayName: "Signal", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()},
		{AccountID: waAcc, BridgeKey: "whatsmeow", DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()},
	} {
		if err := v2.UpsertAccount(acc); err != nil {
			t.Fatal(err)
		}
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		sigAcc: {ReadReceipts: true},
		waAcc:  {ReadReceipts: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := NativeDeps{V2: v2, Service: service, Registry: registry}

	// 1. P1 #4: Backdated live message read locally (sendReceipt=false) advances LastReadRowID so later resume stays suppressed.
	_ = v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-backdate", AccountID: waAcc, RemoteConversationID: "whatsapp:15551112222@s.whatsapp.net",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 20_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "bd-m2", ConversationID: "v2-backdate", AccountID: waAcc, RemoteMessageID: "r-bd-2",
		Direction: sqlite.MessageDirectionIncoming, Body: "newer", State: sqlite.MessageStateActive, OccurredAtMS: 20_000,
	})
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-backdate", true, now); err != nil {
		t.Fatal(err)
	}
	// Backdated arrival (earlier timestamp than 20_000, higher rowid).
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "bd-m1-backdated", ConversationID: "v2-backdate", AccountID: waAcc, RemoteMessageID: "r-bd-1",
		Direction: sqlite.MessageDirectionIncoming, Body: "backdated", State: sqlite.MessageStateActive, OccurredAtMS: 19_000,
	})
	// Local-only open (paused/disabled) must bump LastReadRowID past bd-m1-backdated.
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-backdate", false, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Resuming with sendReceipt=true must NOT receipt bd-m1-backdated.
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-backdate", true, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	pendingBD, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-backdate", Limit: 10})
	if len(pendingBD) != 1 {
		t.Fatalf("pendingBD = %d, want 1 (only original bd-m2, backdated local-only row must stay suppressed)", len(pendingBD))
	}

	// 2. P1 #7: Pre-0012 migrated cursor (LastReadRowID=0) with out-of-order SQLite rowid uses MessageID > tie-breaker
	//    and skips older pre-migration rows and FromHistorySync rows.
	_ = v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-mig-tie", AccountID: waAcc, RemoteConversationID: "whatsapp:15553334444@s.whatsapp.net",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 50_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	// Insert pre-migration rows deliberately out of MessageID order vs migration positions:
	//   msg-z (unread at 50_000) gets LOWER rowid than msg-m (anchor at 50_000)
	//   msg-old (read at 40_000) gets HIGHER rowid than msg-m!
	//   msg-hs (newer FromHistorySync at 60_000) must also be skipped!
	for _, msg := range []sqlite.Message{
		{MessageID: "msg-z-unread", ConversationID: "v2-mig-tie", AccountID: waAcc, RemoteMessageID: "rz", Direction: sqlite.MessageDirectionIncoming, Body: "unread", State: sqlite.MessageStateActive, OccurredAtMS: 50_000},
		{MessageID: "msg-m-anchor", ConversationID: "v2-mig-tie", AccountID: waAcc, RemoteMessageID: "rm", Direction: sqlite.MessageDirectionIncoming, Body: "anchor", State: sqlite.MessageStateActive, OccurredAtMS: 50_000},
		{MessageID: "msg-a-old", ConversationID: "v2-mig-tie", AccountID: waAcc, RemoteMessageID: "ra", Direction: sqlite.MessageDirectionIncoming, Body: "old", State: sqlite.MessageStateActive, OccurredAtMS: 40_000},
		{MessageID: "msg-hs", ConversationID: "v2-mig-tie", AccountID: waAcc, RemoteMessageID: "rhs", Direction: sqlite.MessageDirectionIncoming, Body: "history", State: sqlite.MessageStateActive, FromHistorySync: true, OccurredAtMS: 60_000},
	} {
		projectV2TestMessage(t, v2, msg)
	}
	repo, err := sqlite.NewMessageRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	// Obtain actual CreatedAtMS stored for migrated rows and seed a pre-0012 cursor (LastReadRowID: 0).
	anchorMsg, err := repo.GetMessage(context.Background(), "msg-m-anchor")
	if err != nil {
		t.Fatal(err)
	}
	devID := v2keys.LocalInstallationDeviceID(waAcc)
	_ = v2.UpsertDevice(sqlite.Device{
		DeviceID: devID, AccountID: waAcc, Kind: sqlite.DeviceKindLocalInstallation,
		DisplayName: "OpenMessage", State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	anchorID := "msg-m-anchor"
	if err := v2.UpsertReadCursor(sqlite.ReadCursor{
		AccountID: waAcc, DeviceID: devID, ConversationID: "v2-mig-tie",
		LastReadMessageID: &anchorID, LastReadAtMS: 50_000, LastReadRowID: 0,
		UpdatedAtMS: anchorMsg.UpdatedAtMS + 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-mig-tie", true, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	pendingTie, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-mig-tie", Limit: 10})
	if len(pendingTie) != 1 {
		t.Fatalf("pendingTie = %d, want exactly 1 (msg-z-unread only, skipping msg-a-old and msg-hs)", len(pendingTie))
	}
	obRepoTie, err := sqlite.NewOutboxRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	recTie, err := obRepoTie.GetOutboxReadReceipt(context.Background(), pendingTie[0].OutboxID)
	if err != nil || recTie.LastReadMessageID != "msg-z-unread" {
		t.Fatalf("pendingTie target = %+v, err=%v; want msg-z-unread", recTie, err)
	}

	// 3. P3 #1: Zero cursor (LastReadAtMS=0, LastReadRowID=0) is treated as uncursored (newest group only).
	_ = v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-zero-cur", AccountID: sigAcc, RemoteConversationID: "signal:+15556667777",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 90_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "zc-old", ConversationID: "v2-zero-cur", AccountID: sigAcc, RemoteMessageID: "rzc1",
		Direction: sqlite.MessageDirectionIncoming, Body: "old", State: sqlite.MessageStateActive, OccurredAtMS: 10_000,
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "zc-new", ConversationID: "v2-zero-cur", AccountID: sigAcc, RemoteMessageID: "rzc2",
		Direction: sqlite.MessageDirectionIncoming, Body: "new", State: sqlite.MessageStateActive, OccurredAtMS: 90_000,
	})
	sigDev := v2keys.LocalInstallationDeviceID(sigAcc)
	_ = v2.UpsertDevice(sqlite.Device{
		DeviceID: sigDev, AccountID: sigAcc, Kind: sqlite.DeviceKindLocalInstallation,
		DisplayName: "OpenMessage", State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	if err := v2.UpsertReadCursor(sqlite.ReadCursor{
		AccountID: sigAcc, DeviceID: sigDev, ConversationID: "v2-zero-cur",
		LastReadMessageID: nil, LastReadAtMS: 0, LastReadRowID: 0, UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitMarkReadV2(context.Background(), deps, "v2-zero-cur", true, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	pendingZC, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-zero-cur", Limit: 10})
	if len(pendingZC) != 1 {
		t.Fatalf("pendingZC = %d, want 1 (uncursored newest TS only, not zc-old backlog)", len(pendingZC))
	}

	// 4. P1 #1: Generation mismatch in SubmitMarkReadV2AtGeneration falls back cleanly to local-only cursor.
	_ = v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-gen-race", AccountID: sigAcc, RemoteConversationID: "signal:+15559991111",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 75_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "gr-m1", ConversationID: "v2-gen-race", AccountID: sigAcc, RemoteMessageID: "rgr1",
		Direction: sqlite.MessageDirectionIncoming, Body: "hi", State: sqlite.MessageStateActive, OccurredAtMS: 75_000,
	})
	genBeforePause, err := v2.GetReadReceiptPauseGeneration(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := service.CancelPendingReadReceipts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitMarkReadV2AtGeneration(context.Background(), deps, "v2-gen-race", true, &genBeforePause, now.Add(5*time.Second)); err != nil {
		t.Fatalf("SubmitMarkReadV2AtGeneration(stale gen) err = %v, want nil local fallback", err)
	}
	pendingGR, _ := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-gen-race", Limit: 10})
	if len(pendingGR) != 0 {
		t.Fatalf("pendingGR after pause generation race = %d, want 0", len(pendingGR))
	}
	curGR, err := v2.GetReadCursor(sigDev, "v2-gen-race")
	if err != nil || curGR.LastReadAtMS != 75_000 || curGR.LastReadRowID <= 0 {
		t.Fatalf("curGR fallback = %+v, err=%v; want local cursor advanced to 75000 with LastReadRowID > 0", curGR, err)
	}
}

func TestSubmitMarkReadV2Round3ChunkOrderAndSnapshotBound(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.UnixMilli(1_900_000_600_000)
	const waAcc = "whatsapp-primary"
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: waAcc, BridgeKey: "whatsmeow", DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	waDev := v2keys.LocalInstallationDeviceID(waAcc)
	_ = v2.UpsertDevice(sqlite.Device{
		DeviceID: waDev, AccountID: waAcc, Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage",
		State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	_ = v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-wa-chunks", AccountID: waAcc, RemoteConversationID: "whatsapp:15554443333@s.whatsapp.net",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 200_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	// Anchor cursor at ts=100_000, then insert 55 backdated skew messages (ts=90_001..90_055)
	// whose ingest_seq values exceed the anchor's ingest_seq.
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "wc-anchor", ConversationID: "v2-wa-chunks", AccountID: waAcc, RemoteMessageID: "rwc-0",
		Direction: sqlite.MessageDirectionIncoming, Body: "anchor", State: sqlite.MessageStateActive, OccurredAtMS: 100_000,
	})
	if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{
		V2: v2, Service: newSubmitTestService(t, v2, submitTestRegistry{caps: map[string]bridge.CapabilitySet{waAcc: {ReadReceipts: true}}}, nil),
		Registry: submitTestRegistry{caps: map[string]bridge.CapabilitySet{waAcc: {ReadReceipts: true}}},
	}, "v2-wa-chunks", false, now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 55; i++ {
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: fmt.Sprintf("wc-%02d", i), ConversationID: "v2-wa-chunks", AccountID: waAcc,
			RemoteMessageID: fmt.Sprintf("rwc-%02d", i), Direction: sqlite.MessageDirectionIncoming,
			Body: "skew", State: sqlite.MessageStateActive, OccurredAtMS: int64(90_000 + i),
		})
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{waAcc: {ReadReceipts: true}}}
	service := newSubmitTestService(t, v2, registry, nil)
	if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{V2: v2, Service: service, Registry: registry}, "v2-wa-chunks", true, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	pending, err := service.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-wa-chunks", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 55 {
		t.Fatalf("pending count across chunked mark-read = %d, want 55", len(pending))
	}
	cur, err := v2.GetReadCursor(waDev, "v2-wa-chunks")
	if err != nil {
		t.Fatal(err)
	}
	msgRepo, err := sqlite.NewMessageRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	maxSeq, err := msgRepo.GetMaxMessageRowID(context.Background(), "v2-wa-chunks")
	if err != nil || cur.LastReadRowID != maxSeq || cur.LastReadAtMS != 100_000 {
		t.Fatalf("cursor = %+v (maxSeq=%d, err=%v), want LastReadAtMS=100000 and LastReadRowID=%d", cur, maxSeq, err, maxSeq)
	}
}

func TestSubmitMarkReadV2SkipsClampedMessageIDsAndPrunes(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.UnixMilli(1_900_000_700_000)
	const sigAcc = "signal-primary"
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: sigAcc, BridgeKey: "signal_cli", DisplayName: "Signal", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	sigDev := v2keys.LocalInstallationDeviceID(sigAcc)
	_ = v2.UpsertDevice(sqlite.Device{
		DeviceID: sigDev, AccountID: sigAcc, Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage",
		State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	const linkedDev = "signal-linked-phone"
	_ = v2.UpsertDevice(sqlite.Device{
		DeviceID: linkedDev, AccountID: sigAcc, Kind: sqlite.DeviceKindRemoteEndpoint, DisplayName: "Phone",
		State: sqlite.DeviceStateActive, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	const convID = "v2-sig-clamped"
	_ = v2.UpsertConversation(sqlite.Conversation{
		ConversationID: convID, AccountID: sigAcc, RemoteConversationID: "signal:+15551234567",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 5_000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})

	for _, msg := range []sqlite.Message{
		{MessageID: "sig-anchor", RemoteMessageID: "rm-anchor", OccurredAtMS: 5_000},
		{MessageID: "sig-gap", RemoteMessageID: "rm-gap", OccurredAtMS: 3_000},
		{MessageID: "sig-clamp-1", RemoteMessageID: "rm-clamp-1", OccurredAtMS: 2_000},
		{MessageID: "sig-clamp-2", RemoteMessageID: "rm-clamp-2", OccurredAtMS: 1_500},
	} {
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: msg.MessageID, ConversationID: convID, AccountID: sigAcc, RemoteMessageID: msg.RemoteMessageID,
			Direction: sqlite.MessageDirectionIncoming, Body: msg.MessageID, State: sqlite.MessageStateActive, OccurredAtMS: msg.OccurredAtMS,
		})
	}
	msgRepo, err := sqlite.NewMessageRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	rowIDs, err := msgRepo.GetMessageRowIDs(context.Background(), []string{"sig-anchor", "sig-gap", "sig-clamp-1", "sig-clamp-2"})
	if err != nil {
		t.Fatal(err)
	}
	anchorID := "sig-anchor"
	// Seed clamped cursor on linked-phone to verify both cross-device seeding and clamped filtering.
	if err := v2.UpsertReadCursor(sqlite.ReadCursor{
		AccountID:         sigAcc,
		DeviceID:          linkedDev,
		ConversationID:    convID,
		LastReadMessageID: &anchorID,
		LastReadAtMS:      5_000,
		LastReadRowID:     rowIDs["sig-gap"] - 1,
		ClampedMessageIDs: []string{"sig-clamp-1", "sig-clamp-2"},
		UpdatedAtMS:       now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	reg := submitTestRegistry{caps: map[string]bridge.CapabilitySet{sigAcc: {ReadReceipts: true}}}
	svc := newSubmitTestService(t, v2, reg, nil)
	if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{V2: v2, Service: svc, Registry: reg}, convID, true, now.Add(time.Second)); err != nil {
		t.Fatalf("SubmitMarkReadV2(): %v", err)
	}

	pending, err := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending read receipts = %+v, want exactly 1 item (clamped IDs skipped)", pending)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	obItem, err := outboxRepo.FindByID(context.Background(), pending[0].OutboxID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "mark-read:" + sigDev + ":sig-gap"; obItem.IdempotencyKey != want {
		t.Fatalf("outbox item IdempotencyKey = %q, want %q (only sig-gap queued)", obItem.IdempotencyKey, want)
	}
	cur, err := v2.GetReadCursor(sigDev, convID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.LastReadRowID != rowIDs["sig-clamp-2"] || len(cur.ClampedMessageIDs) != 0 {
		t.Fatalf("post-ack cursor = %+v, want LastReadRowID=%d and pruned empty ClampedMessageIDs", cur, rowIDs["sig-clamp-2"])
	}
}

func TestSubmitMarkReadV2UncursoredSelectsDelayedIncomingStoredAfterReply(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	v2 := openV2TestStore(t)
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: googleAccountID, BridgeKey: "google_messages", DisplayName: "Google",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	googleDev := v2keys.LocalInstallationDeviceID(googleAccountID)
	if err := v2.UpsertDevice(sqlite.Device{
		DeviceID: googleDev, AccountID: googleAccountID, Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage",
		State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	const convID = "v2-gm-delayed"
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: convID, AccountID: googleAccountID, RemoteConversationID: "gm-delayed",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 1000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-reply incoming at 800, live reply at 1000, then delayed arrival at 900.
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "gm-in-800", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-in-800",
		Direction: sqlite.MessageDirectionIncoming, Body: "old", State: sqlite.MessageStateActive, OccurredAtMS: 800,
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "gm-out-1000", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-out-1000",
		Direction: sqlite.MessageDirectionOutgoing, Body: "reply", State: sqlite.MessageStateActive, OccurredAtMS: 1000,
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "gm-in-900", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-in-900",
		Direction: sqlite.MessageDirectionIncoming, Body: "delayed", State: sqlite.MessageStateActive, OccurredAtMS: 900,
	})

	reg := submitTestRegistry{caps: map[string]bridge.CapabilitySet{googleAccountID: {ReadReceipts: true}}}
	svc := newSubmitTestService(t, v2, reg, nil)
	if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{V2: v2, Service: svc, Registry: reg}, convID, true, now.Add(time.Second)); err != nil {
		t.Fatalf("SubmitMarkReadV2(): %v", err)
	}

	pending, err := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending read receipts = %+v, want 1 item for gm-in-900", pending)
	}
	outboxRepo, err := sqlite.NewOutboxRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	obItem, err := outboxRepo.FindByID(context.Background(), pending[0].OutboxID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "mark-read:" + googleDev + ":gm-in-900"; obItem.IdempotencyKey != want {
		t.Fatalf("outbox item IdempotencyKey = %q, want %q", obItem.IdempotencyKey, want)
	}
}

type chunkInterruptRegistry struct {
	mu       sync.Mutex
	caps     map[string]bridge.CapabilitySet
	capCalls int
	onCall   func(call int)
}

func (r *chunkInterruptRegistry) Snapshot(string) (bridge.Snapshot, bool) {
	return bridge.Snapshot{}, false
}

func (r *chunkInterruptRegistry) Acquire(context.Context, string, bridge.Capability) (*bridge.DispatchLease, error) {
	return nil, bridge.ErrCapabilityUnavailable
}

func (r *chunkInterruptRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	r.mu.Lock()
	r.capCalls++
	call := r.capCalls
	r.mu.Unlock()
	if r.onCall != nil {
		r.onCall(call)
	}
	return r.caps[accountID]
}

func TestSubmitMarkReadV2PromotedPendingTargetTraces(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("cursor covers promoted row only by time beyond skew window", func(t *testing.T) {
		v2 := openV2TestStore(t)
		if err := v2.UpsertAccount(sqlite.Account{
			AccountID: googleAccountID, BridgeKey: "google_messages", DisplayName: "Google",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		googleDev := v2keys.LocalInstallationDeviceID(googleAccountID)
		_ = v2.UpsertDevice(sqlite.Device{
			DeviceID: googleDev, AccountID: googleAccountID, Kind: sqlite.DeviceKindLocalInstallation,
			DisplayName: "OpenMessage", State: sqlite.DeviceStateActive, IsCurrent: true,
			CreatedAtMS: base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		})
		const convID = "v2-promote-time-only"
		_ = v2.UpsertConversation(sqlite.Conversation{
			ConversationID: convID, AccountID: googleAccountID, RemoteConversationID: "gm-time-only",
			Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			LastMessageAtMS: base.Add(30 * time.Minute).UnixMilli(),
			CreatedAtMS:     base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		})

		// Seed cursor on an older row at t+30m (small rowid), then insert history row X at t+5m
		// (25m below cursor, larger rowid -> cursor covers X ONLY by time, not rowid).
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: "gm-cur-30m", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-cur-30m",
			Direction: sqlite.MessageDirectionIncoming, Body: "cursor", State: sqlite.MessageStateActive,
			OccurredAtMS: base.Add(30 * time.Minute).UnixMilli(),
		})
		repo, err := sqlite.NewMessageRepository(v2, func() time.Time { return base })
		if err != nil {
			t.Fatal(err)
		}
		curMsgID := "gm-cur-30m"
		rowIDs, err := repo.GetMessageRowIDs(context.Background(), []string{curMsgID})
		if err != nil {
			t.Fatal(err)
		}
		if err := v2.UpsertReadCursor(sqlite.ReadCursor{
			AccountID: googleAccountID, DeviceID: googleDev, ConversationID: convID,
			LastReadMessageID: &curMsgID, LastReadAtMS: base.Add(30 * time.Minute).UnixMilli(),
			LastReadRowID: rowIDs[curMsgID], UpdatedAtMS: base.Add(30 * time.Minute).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: "gm-hist-x", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-hist-x",
			Direction: sqlite.MessageDirectionIncoming, Body: "delayed history", State: sqlite.MessageStateActive,
			FromHistorySync: true, OccurredAtMS: base.Add(5 * time.Minute).UnixMilli(),
		})

		promoted, err := repo.PromoteHistoryMessageToLive(context.Background(), "gm-hist-x")
		if err != nil || !promoted {
			t.Fatalf("PromoteHistoryMessageToLive = (%v, %v), want (true, nil)", promoted, err)
		}

		reg := submitTestRegistry{caps: map[string]bridge.CapabilitySet{googleAccountID: {ReadReceipts: true}}}
		svc := newSubmitTestService(t, v2, reg, nil)
		if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{V2: v2, Service: svc, Registry: reg}, convID, true, base.Add(31*time.Minute)); err != nil {
			t.Fatalf("SubmitMarkReadV2(): %v", err)
		}
		pending, err := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 1 {
			t.Fatalf("pending = %+v, want 1 receipt for gm-hist-x", pending)
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, func() time.Time { return base })
		if err != nil {
			t.Fatal(err)
		}
		obItem, err := outboxRepo.FindByID(context.Background(), pending[0].OutboxID)
		if err != nil {
			t.Fatal(err)
		}
		if want := "mark-read:" + googleDev + ":gm-hist-x"; obItem.IdempotencyKey != want {
			t.Fatalf("IdempotencyKey = %q, want %q", obItem.IdempotencyKey, want)
		}
		curAfter, err := v2.GetReadCursor(googleDev, convID)
		if err != nil {
			t.Fatal(err)
		}
		if len(curAfter.PendingTargetIDs) != 0 {
			t.Fatalf("PendingTargetIDs after mark-read = %v, want empty", curAfter.PendingTargetIDs)
		}
	})

	t.Run("mark-read before promotion advances rowid and promotion still receipts X", func(t *testing.T) {
		v2 := openV2TestStore(t)
		if err := v2.UpsertAccount(sqlite.Account{
			AccountID: googleAccountID, BridgeKey: "google_messages", DisplayName: "Google",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		googleDev := v2keys.LocalInstallationDeviceID(googleAccountID)
		_ = v2.UpsertDevice(sqlite.Device{
			DeviceID: googleDev, AccountID: googleAccountID, Kind: sqlite.DeviceKindLocalInstallation,
			DisplayName: "OpenMessage", State: sqlite.DeviceStateActive, IsCurrent: true,
			CreatedAtMS: base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		})
		const convID = "v2-promote-race"
		_ = v2.UpsertConversation(sqlite.Conversation{
			ConversationID: convID, AccountID: googleAccountID, RemoteConversationID: "gm-race",
			Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			LastMessageAtMS: base.Add(30 * time.Minute).UnixMilli(),
			CreatedAtMS:     base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		})

		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: "race-cur-30m", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-race-30m",
			Direction: sqlite.MessageDirectionIncoming, Body: "cursor", State: sqlite.MessageStateActive,
			OccurredAtMS: base.Add(30 * time.Minute).UnixMilli(),
		})
		repo, err := sqlite.NewMessageRepository(v2, func() time.Time { return base })
		if err != nil {
			t.Fatal(err)
		}
		curID := "race-cur-30m"
		rowIDs, err := repo.GetMessageRowIDs(context.Background(), []string{curID})
		if err != nil {
			t.Fatal(err)
		}
		if err := v2.UpsertReadCursor(sqlite.ReadCursor{
			AccountID: googleAccountID, DeviceID: googleDev, ConversationID: convID,
			LastReadMessageID: &curID, LastReadAtMS: base.Add(30 * time.Minute).UnixMilli(),
			LastReadRowID: rowIDs[curID], UpdatedAtMS: base.Add(30 * time.Minute).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: "race-hist-x", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-race-x",
			Direction: sqlite.MessageDirectionIncoming, Body: "history x", State: sqlite.MessageStateActive,
			FromHistorySync: true, OccurredAtMS: base.Add(5 * time.Minute).UnixMilli(),
		})

		// Scan runs BEFORE promotion and writes back larger LastReadRowID covering race-hist-x.
		reg := submitTestRegistry{caps: map[string]bridge.CapabilitySet{googleAccountID: {ReadReceipts: true}}}
		svc := newSubmitTestService(t, v2, reg, nil)
		if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{V2: v2, Service: svc, Registry: reg}, convID, true, base.Add(31*time.Minute)); err != nil {
			t.Fatalf("pre-promote SubmitMarkReadV2(): %v", err)
		}
		if pending, _ := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 10}); len(pending) != 0 {
			t.Fatalf("pre-promote pending = %d, want 0", len(pending))
		}

		// Now promotion runs after cursor rowid already covers X; next open still receipts X.
		if promoted, err := repo.PromoteHistoryMessageToLive(context.Background(), "race-hist-x"); err != nil || !promoted {
			t.Fatalf("PromoteHistoryMessageToLive = (%v, %v), want (true, nil)", promoted, err)
		}
		if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{V2: v2, Service: svc, Registry: reg}, convID, true, base.Add(32*time.Minute)); err != nil {
			t.Fatalf("post-promote SubmitMarkReadV2(): %v", err)
		}
		pending, _ := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 10})
		if len(pending) != 1 {
			t.Fatalf("post-promote pending = %+v, want 1 receipt for race-hist-x", pending)
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, func() time.Time { return base })
		if err != nil {
			t.Fatal(err)
		}
		obItem, err := outboxRepo.FindByID(context.Background(), pending[0].OutboxID)
		if err != nil {
			t.Fatal(err)
		}
		if want := "mark-read:" + googleDev + ":race-hist-x"; obItem.IdempotencyKey != want {
			t.Fatalf("IdempotencyKey = %q, want %q", obItem.IdempotencyKey, want)
		}
	})

	t.Run("pause reads newer Y silently then resume promotes older X without receipting Y", func(t *testing.T) {
		v2 := openV2TestStore(t)
		if err := v2.UpsertAccount(sqlite.Account{
			AccountID: googleAccountID, BridgeKey: "google_messages", DisplayName: "Google",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		googleDev := v2keys.LocalInstallationDeviceID(googleAccountID)
		_ = v2.UpsertDevice(sqlite.Device{
			DeviceID: googleDev, AccountID: googleAccountID, Kind: sqlite.DeviceKindLocalInstallation,
			DisplayName: "OpenMessage", State: sqlite.DeviceStateActive, IsCurrent: true,
			CreatedAtMS: base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		})
		const convID = "v2-pause-resume-y"
		_ = v2.UpsertConversation(sqlite.Conversation{
			ConversationID: convID, AccountID: googleAccountID, RemoteConversationID: "gm-pause-y",
			Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			LastMessageAtMS: base.Add(15 * time.Minute).UnixMilli(),
			CreatedAtMS:     base.UnixMilli(), UpdatedAtMS: base.UnixMilli(),
		})

		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: "py-old", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-py-old",
			Direction: sqlite.MessageDirectionIncoming, Body: "old", State: sqlite.MessageStateActive,
			OccurredAtMS: base.UnixMilli(),
		})
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: "py-hist-x", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-py-x",
			Direction: sqlite.MessageDirectionIncoming, Body: "older x", State: sqlite.MessageStateActive,
			FromHistorySync: true, OccurredAtMS: base.Add(5 * time.Minute).UnixMilli(),
		})
		reg := submitTestRegistry{caps: map[string]bridge.CapabilitySet{googleAccountID: {ReadReceipts: true}}}
		svc := newSubmitTestService(t, v2, reg, nil)
		deps := NativeDeps{V2: v2, Service: svc, Registry: reg}
		if _, err := SubmitMarkReadV2(context.Background(), deps, convID, true, base.Add(6*time.Minute)); err != nil {
			t.Fatal(err)
		}

		// Pause: newer live message Y arrives and user opens thread locally (sendReceipt=false).
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: "py-live-y", ConversationID: convID, AccountID: googleAccountID, RemoteMessageID: "rm-py-y",
			Direction: sqlite.MessageDirectionIncoming, Body: "newer y", State: sqlite.MessageStateActive,
			OccurredAtMS: base.Add(15 * time.Minute).UnixMilli(),
		})
		if _, err := SubmitMarkReadV2(context.Background(), deps, convID, false, base.Add(16*time.Minute)); err != nil {
			t.Fatal(err)
		}

		// Resume: older history X is promoted; cursor rowid/time must remain past Y.
		repo, err := sqlite.NewMessageRepository(v2, func() time.Time { return base })
		if err != nil {
			t.Fatal(err)
		}
		rowIDs, err := repo.GetMessageRowIDs(context.Background(), []string{"py-live-y"})
		if err != nil {
			t.Fatal(err)
		}
		if promoted, err := repo.PromoteHistoryMessageToLive(context.Background(), "py-hist-x"); err != nil || !promoted {
			t.Fatalf("PromoteHistoryMessageToLive = (%v, %v), want (true, nil)", promoted, err)
		}
		curAfterPromote, err := v2.GetReadCursor(googleDev, convID)
		if err != nil {
			t.Fatal(err)
		}
		if curAfterPromote.LastReadRowID < rowIDs["py-live-y"] || curAfterPromote.LastReadAtMS != base.Add(15*time.Minute).UnixMilli() {
			t.Fatalf("cursor changed on promote: %+v, want rowid >= %d and ts=%d", curAfterPromote, rowIDs["py-live-y"], base.Add(15*time.Minute).UnixMilli())
		}

		// Next open after resume must receipt ONLY py-hist-x (never py-live-y).
		if _, err := SubmitMarkReadV2(context.Background(), deps, convID, true, base.Add(17*time.Minute)); err != nil {
			t.Fatal(err)
		}
		pending, err := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 2 {
			t.Fatalf("pending count = %d, want 2 (py-old before pause + py-hist-x, never py-live-y)", len(pending))
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, func() time.Time { return base })
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range pending {
			rec, err := outboxRepo.GetOutboxReadReceipt(context.Background(), item.OutboxID)
			if err != nil {
				t.Fatal(err)
			}
			if rec.LastReadMessageID == "py-live-y" {
				t.Fatalf("py-live-y received an outbound receipt after resume: %+v", rec)
			}
		}
	})
}

func TestSubmitMarkReadV2ChunkInterruptionWithZeroPriorTimeCapsCursorAtOldestRemaining(t *testing.T) {
	v2 := openV2TestStore(t)
	now := time.Date(2026, 12, 10, 12, 5, 0, 0, time.UTC)
	const sigAcc = "signal-primary"
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: sigAcc, BridgeKey: "signal_cli", DisplayName: "Signal", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	sigDev := v2keys.LocalInstallationDeviceID(sigAcc)
	_ = v2.UpsertDevice(sqlite.Device{
		DeviceID: sigDev, AccountID: sigAcc, Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage",
		State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	const convID = "v2-sig-zero-chunk-interrupt"
	noonMS := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	tenAMMS := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	_ = v2.UpsertConversation(sqlite.Conversation{
		ConversationID: convID, AccountID: sigAcc, RemoteConversationID: "signal:+15559990000",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: noonMS, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})

	// 51 unread migrated Signal rows: first 50 at 12:00, 51st at 10:00 (2h older).
	for i := 1; i <= 50; i++ {
		projectV2TestMessage(t, v2, sqlite.Message{
			MessageID: fmt.Sprintf("mig-noon-%02d", i), ConversationID: convID, AccountID: sigAcc,
			RemoteMessageID: fmt.Sprintf("r-noon-%02d", i), Direction: sqlite.MessageDirectionIncoming,
			Body: "noon", State: sqlite.MessageStateActive, OccurredAtMS: noonMS,
		})
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "mig-10am-51", ConversationID: convID, AccountID: sigAcc,
		RemoteMessageID: "r-10am-51", Direction: sqlite.MessageDirectionIncoming,
		Body: "delayed 10am", State: sqlite.MessageStateActive, OccurredAtMS: tenAMMS,
	})
	repo, err := sqlite.NewMessageRepository(v2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	rowIDs, err := repo.GetMessageRowIDs(context.Background(), []string{"mig-noon-01"})
	if err != nil {
		t.Fatal(err)
	}
	// Synthetic migrated zero-time cursor right before first unread row.
	if err := v2.UpsertReadCursor(sqlite.ReadCursor{
		AccountID: sigAcc, DeviceID: sigDev, ConversationID: convID,
		LastReadMessageID: nil, LastReadAtMS: 0, LastReadRowID: rowIDs["mig-noon-01"] - 1,
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Capabilities is checked once in submitMarkReadCursoredV2, once in MarkReadBatch chunk 1,
	// and on the 3rd call (chunk 2) we cancel ctx so chunk 2 aborts after chunk 1 committed.
	reg := &chunkInterruptRegistry{
		caps: map[string]bridge.CapabilitySet{sigAcc: {ReadReceipts: true}},
		onCall: func(call int) {
			if call == 3 {
				cancel()
			}
		},
	}
	svc := newSubmitTestService(t, v2, reg, nil)
	if _, err := SubmitMarkReadV2(ctx, NativeDeps{V2: v2, Service: svc, Registry: reg}, convID, true, now); err == nil {
		t.Fatal("SubmitMarkReadV2 unexpectedly succeeded when chunk 2 was interrupted")
	}

	pending1, err := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending1) != 50 {
		t.Fatalf("pending after chunk 1 interruption = %d, want 50", len(pending1))
	}
	curMid, err := v2.GetReadCursor(sigDev, convID)
	if err != nil {
		t.Fatal(err)
	}
	if curMid.LastReadAtMS != tenAMMS {
		t.Fatalf("mid-chunk cursor LastReadAtMS = %d, want %d (oldest remaining 10:00)", curMid.LastReadAtMS, tenAMMS)
	}

	// Next scan must pick up the 10:00 delayed row rather than skipping it.
	stableReg := submitTestRegistry{caps: map[string]bridge.CapabilitySet{sigAcc: {ReadReceipts: true}}}
	stableSvc := newSubmitTestService(t, v2, stableReg, nil)
	if _, err := SubmitMarkReadV2(context.Background(), NativeDeps{V2: v2, Service: stableSvc, Registry: stableReg}, convID, true, now.Add(time.Minute)); err != nil {
		t.Fatalf("retry SubmitMarkReadV2(): %v", err)
	}
	pendingAll, err := stableSvc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: convID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(pendingAll) != 51 {
		t.Fatalf("pending after retry = %d, want 51 (including delayed 10am row)", len(pendingAll))
	}
}
