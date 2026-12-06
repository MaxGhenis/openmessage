package v2wire

import (
	"context"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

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
	if err := SubmitMarkReadV2(context.Background(), deps, "signal:+15551112222", true, now); err != nil {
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
	if err := SubmitMarkReadV2(context.Background(), deps, "v2-sig-conv", true, now.Add(time.Second)); err != nil {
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
	if err := SubmitMarkReadV2(context.Background(), deps, "v2-sig-conv", false, now.Add(3*time.Second)); err != nil {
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
