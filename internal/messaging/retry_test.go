package messaging

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func openRetryTestStore(t *testing.T, clock *manualClock) *sqlite.Store {
	t.Helper()
	store := openMessagingTestStore(t, clock.Now())
	account, err := store.GetAccount("account-1")
	if err != nil {
		t.Fatalf("GetAccount(): %v", err)
	}
	account.BridgeKey = "whatsmeow"
	if err := store.UpsertAccount(account); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	return store
}

func signedOutError(operation string) error {
	return bridge.OpError{
		Class:     bridge.FailureReauthRequired,
		Operation: operation,
		Dispatch:  bridge.DispatchNotCalled,
		Cause:     errors.New("signed out"),
	}
}

func mustDispatchOne(t *testing.T, service *MessageService) {
	t.Helper()
	if processed, err := service.DispatchDue(context.Background(), 8); err != nil || processed != 1 {
		t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
	}
}

func TestRetrySendsARefusedFileAgainOnceAsTheSameMessage(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openRetryTestStore(t, clock)
	seedMessagingMessage(t, store, clock, sqlite.Message{
		MessageID:       "message-replied-to",
		ConversationID:  "conversation-1",
		AccountID:       "account-1",
		RemoteMessageID: "remote-replied-to",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "reply target",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    clock.Now().UnixMilli(),
	})
	sender := &scriptedMediaSender{steps: []sendStep{
		{err: signedOutError("send_media")},
		{result: bridge.SendResult{RemoteMessageID: "remote-sent"}},
	}}
	registry := newScriptedRegistry("retry-media", nil)
	registry.setMediaSender(sender)
	registry.setAvailable(true)
	blobs, _ := newMessagingTestBlobStore(t)
	service := newMessagingTestServiceWithBlobs(t, store, registry, blobs, clock)
	sent := mustSendMedia(t, service, SendMediaCommand{
		CommonCommand:    testCommonCommand("retry-media"),
		Content:          bytes.NewReader([]byte("image")),
		Filename:         "photo.png",
		MIME:             "image/png",
		ReplyToMessageID: "message-replied-to",
	})
	mustDispatchOne(t, service)
	if got := mustOutboxItem(t, service, sent.OutboxID).State; got != OutboxRejected {
		t.Fatalf("state after the refusal = %q, want rejected", got)
	}
	clock.Advance(time.Minute)

	changed := service.changeChannel()
	drainSendAgainWake(service)
	delivery, err := service.Retry(context.Background(), sent.OutboxID)
	if err != nil || delivery.State != OutboxQueued || delivery.OutboxID != sent.OutboxID {
		t.Fatalf("Retry() = %+v, %v; want the same send queued", delivery, err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("Retry did not signal a delivery change")
	}
	select {
	case <-service.wake:
	default:
		t.Fatal("Retry did not wake the dispatcher")
	}
	if _, err := service.Retry(context.Background(), sent.OutboxID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("second Retry() = %v, want ErrInvalidState", err)
	}
	mustDispatchOne(t, service)
	if _, err := service.Retry(context.Background(), sent.OutboxID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("Retry() of a sent message = %v, want ErrInvalidState", err)
	}

	requests := sender.snapshotRequests()
	if len(requests) != 2 {
		t.Fatalf("transport got %d requests, want 2", len(requests))
	}
	first, second := requests[0], requests[1]
	if second.RequestID == "" || second.RequestID != first.RequestID || second.Filename != "photo.png" ||
		second.ReplyTo == nil || second.ReplyTo.RemoteID != "remote-replied-to" {
		t.Fatalf("retried request = %+v, first = %+v", second, first)
	}
	if got := mustOutboxItem(t, service, sent.OutboxID).State; got != OutboxConfirmed {
		t.Fatalf("state after the retry = %q, want confirmed", got)
	}
}

func TestRetryRefusesWhatMayHaveBeenSentOrCannotWork(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want OutboxState
	}{
		{name: "uncertain", err: sendAgainUncertainError("send_text"), want: OutboxUncertain},
		{name: "refused for good", err: sendAgainRejectedError("send_text"), want: OutboxRejected},
		{name: "other people", want: OutboxRejected, err: bridge.OpError{
			Class: bridge.FailureRecipientMismatch, Operation: "send_text",
			Dispatch: bridge.DispatchNotCalled, Cause: errors.New("other people"),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := newManualClock(messagingTestTime)
			sender := &scriptedTextSender{steps: []sendStep{{err: signedOutError("send_text")}, {err: test.err}}}
			registry := newScriptedRegistry("retry-text", sender)
			registry.setAvailable(true)
			service := newMessagingTestService(t, openRetryTestStore(t, clock), registry, clock)
			sent := mustSendText(t, service, SendTextCommand{CommonCommand: testCommonCommand("retry-text"), Body: "hello"})
			mustDispatchOne(t, service)
			if _, err := service.Retry(context.Background(), sent.OutboxID); err != nil {
				t.Fatalf("Retry() after a sign-in refusal: %v", err)
			}
			mustDispatchOne(t, service)

			before := mustOutboxItem(t, service, sent.OutboxID)
			if before.State != test.want {
				t.Fatalf("state = %q, want %q", before.State, test.want)
			}
			if _, err := service.Retry(context.Background(), sent.OutboxID); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("Retry() = %v, want ErrInvalidState", err)
			}
			if got := mustOutboxItem(t, service, sent.OutboxID).State; got != test.want {
				t.Fatalf("state after the refused retry = %q, want %q", got, test.want)
			}
		})
	}
}

// A Retry can land after SendAgain has read the refused send and before it
// stores the new one. Only one of them may go out.
func TestSendAgainGivesWayToARetryThatLandsFirst(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	sender := &scriptedTextSender{steps: []sendStep{{err: signedOutError("send_text")}}}
	registry := newScriptedRegistry("retry-race", sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, openRetryTestStore(t, clock), registry, clock)
	sent := mustSendText(t, service, SendTextCommand{CommonCommand: testCommonCommand("retry-race"), Body: "hello"})
	mustDispatchOne(t, service)

	ids, retried := service.ids, false
	service.ids = IDSourceFunc(func() (string, error) {
		if !retried {
			retried = true
			if _, err := service.Retry(context.Background(), sent.OutboxID); err != nil {
				t.Errorf("Retry(): %v", err)
			}
		}
		return ids.NewID()
	})
	if _, err := service.SendAgain(context.Background(), sent.OutboxID, "retry-race-again"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("SendAgain() = %v, want ErrInvalidState", err)
	}
	if !retried {
		t.Fatal("SendAgain() made no IDs, so no Retry landed")
	}
}

// A waiting send to a Google group may go out after someone joins. A retried one
// may not, whether the store or only the phone knows who joined.
func TestARetriedGroupSendGoesOnlyToThePeopleItWasWrittenTo(t *testing.T) {
	for _, joins := range []bool{false, true} {
		t.Run(map[bool]string{false: "same people", true: "someone joins after Retry"}[joins], func(t *testing.T) {
			clock := newManualClock(messagingTestTime)
			store := openRetryTestStore(t, clock)
			account, err := store.GetAccount("account-1")
			if err != nil {
				t.Fatalf("GetAccount(): %v", err)
			}
			account.BridgeKey = "google_messages"
			if err := store.UpsertAccount(account); err != nil {
				t.Fatalf("UpsertAccount(): %v", err)
			}
			conversation, err := store.GetConversation("conversation-1")
			if err != nil {
				t.Fatalf("GetConversation(): %v", err)
			}
			conversation.Kind = sqlite.ConversationKindGroup
			if err := store.UpsertConversation(conversation); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}
			seedRosterForDispatch(t, store)
			sender := &scriptedTextSender{steps: []sendStep{
				{err: signedOutError("send_text")},
				{result: bridge.SendResult{RemoteMessageID: "remote-sent"}},
			}}
			registry := newScriptedRegistry(bridge.PlatformGoogle, sender)
			registry.setAvailable(true)
			service := newMessagingTestService(t, store, registry, clock)
			command := testCommonCommand("retry-group")
			command.ExpectedTarget = &sqlite.ExpectedTarget{
				Kind: sqlite.ConversationKindGroup, RemoteConversationID: conversation.RemoteConversationID,
				PeerIdentityIDs: []string{"identity-peer"},
			}
			sent := mustSendText(t, service, SendTextCommand{CommonCommand: command, Body: "hello"})
			mustDispatchOne(t, service)
			if _, err := service.Retry(context.Background(), sent.OutboxID); err != nil {
				t.Fatalf("Retry(): %v", err)
			}
			if joins {
				var people []sqlite.ConversationParticipant
				for _, id := range []string{"identity-self", "identity-peer", "identity-departed"} {
					people = append(people, sqlite.ConversationParticipant{
						IdentityID: id, Role: sqlite.ParticipantRoleMember, IsActive: true,
					})
				}
				if err := store.ReplaceConversationParticipants("conversation-1", people); err != nil {
					t.Fatalf("ReplaceConversationParticipants(): %v", err)
				}
			}
			mustDispatchOne(t, service)

			requests, item := sender.snapshotRequests(), mustOutboxItem(t, service, sent.OutboxID)
			if joins {
				if len(requests) != 1 || item.State != OutboxRejected ||
					stringValue(item.ErrorClass) != string(bridge.FailureRecipientMismatch) {
					t.Fatalf("%d requests, row %+v; want the retry refused before the transport", len(requests), item)
				}
				return
			}
			if len(requests) != 2 || item.State != OutboxConfirmed {
				t.Fatalf("%d requests, state %q; want the retry sent", len(requests), item.State)
			}
			if requests[0].Conversation.ExactPeers || !requests[1].Conversation.ExactPeers {
				t.Fatalf("exact people = %t then %t, want the phone held to them only on the retry",
					requests[0].Conversation.ExactPeers, requests[1].Conversation.ExactPeers)
			}
		})
	}
}
