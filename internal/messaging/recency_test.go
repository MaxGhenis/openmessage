package messaging

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// openRecencyTestStore puts conversation-1 a minute below conversation-other.
func openRecencyTestStore(t *testing.T, clock *manualClock) *sqlite.Store {
	t.Helper()
	store := openMessagingTestStore(t, clock.Now())
	nowMS := clock.Now().UnixMilli()
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "conversation-other",
		AccountID:            "account-1",
		RemoteConversationID: "remote-other",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Other conversation",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         `{}`,
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	mustBumpRecency(t, store, "conversation-1", clock.Now().Add(-2*time.Minute))
	mustBumpRecency(t, store, "conversation-other", clock.Now().Add(-time.Minute))
	assertChatOrder(t, store, clock.Now().Add(-2*time.Minute), "conversation-other", "conversation-1")
	return store
}

func mustBumpRecency(t *testing.T, store *sqlite.Store, conversationID string, at time.Time) {
	t.Helper()
	if err := store.BumpConversationRecency(conversationID, at.UnixMilli()); err != nil {
		t.Fatalf("BumpConversationRecency(%q): %v", conversationID, err)
	}
}

// assertChatOrder checks the list from the top, and conversation-1's time.
func assertChatOrder(t *testing.T, store *sqlite.Store, at time.Time, want ...string) {
	t.Helper()
	conversations, err := store.ListConversationsByRecencyAllAccounts(10)
	if err != nil {
		t.Fatalf("ListConversationsByRecencyAllAccounts(): %v", err)
	}
	var got []string
	var gotMS int64
	for _, conversation := range conversations {
		got = append(got, conversation.ConversationID)
		if conversation.ConversationID == "conversation-1" {
			gotMS = conversation.LastMessageAtMS
		}
	}
	if !slices.Equal(got, want) || gotMS != at.UnixMilli() {
		t.Fatalf("chats = %v with conversation-1 at %d, want %v at %d", got, gotMS, want, at.UnixMilli())
	}
}

// No event from the platform follows the send, as on WhatsApp and Signal.
func TestASentMessageMovesItsChatToTheTop(t *testing.T) {
	for _, kind := range []string{"text", "photo"} {
		t.Run(kind, func(t *testing.T) {
			clock := newManualClock(messagingTestTime)
			store := openRecencyTestStore(t, clock)
			steps := []sendStep{{result: bridge.SendResult{RemoteMessageID: "remote-sent"}}}
			registry := newScriptedRegistry("recency", &scriptedTextSender{steps: steps})
			registry.setMediaSender(&scriptedMediaSender{steps: steps})
			registry.setAvailable(true)
			service := newMessagingTestService(t, store, registry, clock)

			var sent Submission
			if kind == "text" {
				sent = mustSendText(t, service, SendTextCommand{
					CommonCommand: testCommonCommand("recency"), Body: "hello",
				})
			} else {
				sent = mustSendMedia(t, service, SendMediaCommand{
					CommonCommand: testCommonCommand("recency"),
					Content:       bytes.NewReader([]byte("image")),
					Filename:      "photo.png",
					MIME:          "image/png",
				})
			}
			if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
			}
			if got := mustOutboxItem(t, service, sent.OutboxID).State; got != sqlite.OutboxConfirmed {
				t.Fatalf("state = %q, want confirmed", got)
			}
			message, err := service.messages.GetMessage(context.Background(), sent.LocalMessageID)
			if err != nil || message.OccurredAtMS != clock.Now().UnixMilli() {
				t.Fatalf("stored message = %+v, %v; want it at the time of the send", message, err)
			}
			assertChatOrder(t, store, clock.Now(), "conversation-1", "conversation-other")
		})
	}
}

func TestWritingAScheduledMessageLeavesItsChatInPlace(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openRecencyTestStore(t, clock)
	service := newMessagingTestService(t, store, newScriptedRegistry("recency", &scriptedTextSender{}), clock)
	command := testCommonCommand("recency-scheduled")
	command.NotBefore = clock.Now().Add(time.Hour)
	mustSendText(t, service, SendTextCommand{CommonCommand: command, Body: "later"})
	assertChatOrder(t, store, clock.Now().Add(-2*time.Minute), "conversation-other", "conversation-1")
}

func TestRepeatingASendWithItsKeyLeavesItsChatInPlace(t *testing.T) {
	clock := newManualClock(messagingTestTime)
	store := openRecencyTestStore(t, clock)
	service := newMessagingTestService(t, store, newScriptedRegistry("recency", &scriptedTextSender{}), clock)
	command := SendTextCommand{CommonCommand: testCommonCommand("recency-repeat"), Body: "once"}
	sentAt := clock.Now()
	first := mustSendText(t, service, command)
	assertChatOrder(t, store, sentAt, "conversation-1", "conversation-other")

	clock.Advance(time.Minute)
	mustBumpRecency(t, store, "conversation-other", clock.Now())
	clock.Advance(time.Minute)
	assertDeduplicatedSubmission(t, first, mustSendText(t, service, command))
	assertChatOrder(t, store, sentAt, "conversation-other", "conversation-1")
}
