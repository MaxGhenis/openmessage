package v2wire

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

type editTestRegistry struct {
	caps   map[string]bridge.CapabilitySet
	sender bridge.EditSender
}

func (r editTestRegistry) Snapshot(string) (bridge.Snapshot, bool) { return bridge.Snapshot{}, false }

func (r editTestRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	return r.caps[accountID]
}

func (r editTestRegistry) Acquire(ctx context.Context, accountID string, capability bridge.Capability) (*bridge.DispatchLease, error) {
	if capability != bridge.CapabilityEditMessage || !r.caps[accountID].EditMessage || r.sender == nil {
		return nil, bridge.ErrCapabilityUnavailable
	}
	return &bridge.DispatchLease{
		AccountID: accountID,
		Ctx:       ctx,
		Edit:      r.sender,
	}, nil
}

type fakeEditSender struct {
	requests []bridge.EditRequest
	err      error
}

func (f *fakeEditSender) EditMessage(_ context.Context, req bridge.EditRequest) (bridge.SendResult, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return bridge.SendResult{}, f.err
	}
	return bridge.SendResult{RemoteMessageID: req.Target.RemoteID, AcceptedAt: time.Now()}, nil
}

func TestEditMessageV2UpdatesMessageAndEnforcesCapabilitiesAndConstraints(t *testing.T) {
	store := openV2TestStore(t)
	sender := &fakeEditSender{}
	registry := editTestRegistry{
		caps: map[string]bridge.CapabilitySet{
			"account-whatsapp": {TextSend: true, EditMessage: true},
			"account-google":   {TextSend: true, EditMessage: false},
		},
		sender: sender,
	}

	nowMS := time.Now().UnixMilli()
	for _, acct := range []string{"account-whatsapp", "account-google"} {
		if err := store.UpsertAccount(sqlite.Account{
			AccountID: acct, BridgeKey: "test", DisplayName: acct,
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(%q): %v", acct, err)
		}
	}
	for _, conv := range []sqlite.Conversation{
		{
			ConversationID: "conv-wa", AccountID: "account-whatsapp",
			RemoteConversationID: "whatsapp:15551234567@s.whatsapp.net",
			Kind:                 sqlite.ConversationKindDirect, Title: "Alice",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: "conv-google", AccountID: "account-google",
			RemoteConversationID: "1234",
			Kind:                 sqlite.ConversationKindDirect, Title: "Bob",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
	} {
		if err := store.UpsertConversation(conv); err != nil {
			t.Fatalf("UpsertConversation(%q): %v", conv.ConversationID, err)
		}
	}

	replyTo := "parent-remote-1"
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-wa-out", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-remote-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "original body", ReplyToRemoteID: &replyTo,
		State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-wa-in", ConversationID: "conv-wa", AccountID: "account-whatsapp",
		RemoteMessageID: "wa-remote-2", Direction: sqlite.MessageDirectionIncoming,
		Body: "incoming body", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})
	projectV2TestMessage(t, store, sqlite.Message{
		MessageID: "msg-google-out", ConversationID: "conv-google", AccountID: "account-google",
		RemoteMessageID: "gm-remote-1", Direction: sqlite.MessageDirectionOutgoing,
		Body: "sms body", State: sqlite.MessageStateActive, OccurredAtMS: nowMS,
	})

	deps := NativeDeps{V2: store, Registry: registry}
	res, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa",
		MessageID:      "msg-wa-out",
		Body:           "  updated body  ",
	})
	if err != nil {
		t.Fatalf("EditMessageV2() error = %v", err)
	}
	if res.Body != "updated body" || res.MessageID != "msg-wa-out" {
		t.Fatalf("result = %+v", res)
	}
	if len(sender.requests) != 1 || sender.requests[0].Target.RemoteID != "wa-remote-1" || sender.requests[0].ReplyToID != "parent-remote-1" {
		t.Fatalf("sender requests = %+v", sender.requests)
	}

	repo, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	got, err := repo.GetMessage(context.Background(), "msg-wa-out")
	if err != nil {
		t.Fatalf("GetMessage(): %v", err)
	}
	if got.Body != "updated body" || got.State != sqlite.MessageStateEdited {
		t.Fatalf("stored message = %+v, want updated body and edited state", got)
	}

	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-google", MessageID: "msg-google-out", Body: "edit sms",
	}); !errors.Is(err, ErrPlatformNotSendable) {
		t.Fatalf("google edit err = %v, want ErrPlatformNotSendable", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-in", Body: "edit incoming",
	}); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("incoming edit err = %v, want ErrEditNotEditable", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-google", MessageID: "msg-wa-out", Body: "wrong convo",
	}); !errors.Is(err, ErrEditTargetUnavailable) {
		t.Fatalf("wrong convo err = %v, want ErrEditTargetUnavailable", err)
	}
	if _, err := EditMessageV2(context.Background(), deps, EditInput{
		ConversationID: "conv-wa", MessageID: "msg-wa-out", Body: "   ",
	}); !errors.Is(err, messaging.ErrInvalidCommand) {
		t.Fatalf("empty body err = %v, want ErrInvalidCommand", err)
	}
}
