package ingest

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// One stored frame can hold several changes, each its own commit. If the app
// stops in between, the next start must finish the frame.

// quitAt returns a context that ends when the worker reaches point, as it does
// when the app quits there.
func quitAt(worker *Worker, point string) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	worker.fault = func(at string) error {
		if at != point {
			return nil
		}
		cancel()
		return ctx.Err()
	}
	return ctx
}

func TestWhatsAppHistoryFinishesAfterAQuitPartway(t *testing.T) {
	path, store, messages := openWhatsAppWorkerStore(t)
	first := newStoppedWhatsAppWorkerHarness(t, path, store, messages)
	record := waHistoryWorkerRecord(t, waHistoryFixture())
	record.DedupeKey = "hist:" + waHash8(record.Payload)
	record.ReceivedAt = waWorkerNow
	i01MustAppend(t, first.sink, record)
	first.worker.drain(quitAt(first.worker, "message-projected"))

	conversation, err := store.GetConversationByRemote(waWorkerAccountID, "whatsapp:"+waCanonicalChatJID)
	if err != nil {
		t.Fatalf("GetConversationByRemote(): %v", err)
	}
	stored := func(remoteID string) error {
		_, err := messages.GetMessageByRemote(context.Background(), waWorkerAccountID, conversation.ConversationID, remoteID)
		return err
	}
	if err := stored("history-first"); err != nil {
		t.Fatalf("first message at the quit: %v", err)
	}
	if err := stored("history-second"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("second message at the quit: error = %v, want not found", err)
	}

	newWhatsAppWorkerHarnessForStore(t, path, store, messages)
	i01AssertNoPending(t, messages)
	for _, remoteID := range []string{"history-first", "history-second"} {
		if err := stored(remoteID); err != nil {
			t.Errorf("%s after the restart: %v", remoteID, err)
		}
	}
	if got := i01QueryInt64(t, path, `SELECT COUNT(*) FROM messages`); got != 2 {
		t.Errorf("messages after the restart = %d, want 2", got)
	}
}

func TestGoogleMessageFinishesAfterAQuitPartway(t *testing.T) {
	h := newHWTHarness(t, false)
	h.liveConversation(t, hwtConversation("partway", "Karl", false, hwtKarl))
	h.pump(t)
	at := hwtStart.Add(-time.Minute)
	h.liveMessage(t, hwtMessage{
		id: "partway-1", conversation: "partway", body: "hello", from: hwtKarl, at: at,
		reactions: []hwtReaction{{"👍", hwtKarl}},
	}.proto())
	h.worker.drain(quitAt(h.worker, "message-projected"))

	stored := h.message(t, "partway", "partway-1")
	assertNoActiveReactions(t, h.reactions, stored.MessageID)
	if got := h.conversation(t, "partway").LastMessageAtMS; got == at.UnixMilli() {
		t.Fatal("the chat moved up before the quit, so this doesn't test the restart")
	}

	h.worker.fault = nil
	h.pump(t)
	assertSingleActiveReaction(t, h.reactions, stored.MessageID, "👍", hwtKarl, false)
	if got := h.conversation(t, "partway").LastMessageAtMS; got != at.UnixMilli() {
		t.Fatalf("chat's last message time after the restart = %d, want %d", got, at.UnixMilli())
	}
}

// A frame that waited for a busy database can finish after a newer one. Its
// older reactions must not come back.
func TestAFrameThatFinishesLateKeepsNewerReactions(t *testing.T) {
	h := newHWTHarness(t, false)
	h.liveConversation(t, hwtConversation("late", "Weekend", true, hwtKarl, hwtShoshana))
	h.pump(t)
	busy, attempts := hpTransientError(t), 0
	h.worker.fault = func(point string) error {
		if point == "message-projected" {
			if attempts++; attempts <= maxTransientRetries+1 {
				return busy
			}
		}
		return nil
	}
	message := hwtMessage{
		id: "late-1", conversation: "late", body: "hello", from: hwtKarl, at: hwtStart.Add(-time.Minute),
		reactions: []hwtReaction{{"👍", hwtKarl}},
	}
	h.liveMessage(t, message.proto())
	message.reactions = []hwtReaction{{"🎉", hwtShoshana}}
	h.liveMessage(t, message.proto())
	h.worker.drain(context.Background())

	stored := h.message(t, "late", "late-1")
	assertSingleActiveReaction(t, h.reactions, stored.MessageID, "🎉", hwtShoshana, false)
	pending, err := h.messages.Unprocessed(context.Background())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending frames = %d (%v), want the older one", len(pending), err)
	}

	h.pump(t)
	assertSingleActiveReaction(t, h.reactions, stored.MessageID, "🎉", hwtShoshana, false)
}

// The first attempt stores the reaction and only its mark fails. The retry finds
// the reaction already there, and the screen must still show it.
func TestAReactionStoredBeforeARetryIsShown(t *testing.T) {
	path, store, messages := openWhatsAppWorkerStore(t)
	h := newStoppedWhatsAppWorkerHarness(t, path, store, messages)
	receive := func(id string, message *waE2E.Message) {
		t.Helper()
		envelope := waBaseMessageEnvelope()
		envelope.MessageID = id
		record, protoBytes := waMessageRecord(t, envelope, message)
		record.AccountID = waWorkerAccountID
		record.DedupeKey = id + ":" + waHash8(protoBytes)
		record.ReceivedAt = waWorkerNow
		i01MustAppend(t, h.sink, record)
	}
	receive("target", &waE2E.Message{Conversation: proto.String("react to this")})
	h.worker.drain(context.Background())

	busy, attempts := hpTransientError(t), 0
	h.worker.fault = func(point string) error {
		if point == "frame-applied" {
			if attempts++; attempts == 1 {
				return busy
			}
		}
		return nil
	}
	changes := h.worker.Changes()
	receive("reaction", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key:  &waCommon.MessageKey{ID: proto.String("target")},
		Text: proto.String("👍"),
	}})
	h.worker.drain(context.Background())
	if attempts != 2 || h.counters.Snapshot(waWorkerAccountID).ReactionsApplied != 1 {
		t.Fatalf("attempts = %d, counters = %+v; want two attempts and one applied reaction", attempts, h.counters.Snapshot(waWorkerAccountID))
	}
	assertWorkerChangeClosed(t, changes, "a reaction stored before a retry")
	i01AssertNoPending(t, messages)
}

// When only the mark fails, the message is stored, so the screen must show it.
func TestAStoredMessageShowsWhileItsFrameWaits(t *testing.T) {
	h := newHWTHarness(t, false)
	h.liveConversation(t, hwtConversation("mark", "Karl", false, hwtKarl))
	h.pump(t)
	busy := hpTransientError(t)
	h.worker.fault = func(point string) error {
		if point == "frame-applied" {
			return busy
		}
		return nil
	}
	changes := h.worker.Changes()
	h.liveMessage(t, hwtMessage{
		id: "mark-1", conversation: "mark", body: "hello", from: hwtKarl, at: hwtStart.Add(-time.Minute),
	}.proto())
	h.worker.drain(context.Background())
	h.message(t, "mark", "mark-1")
	assertWorkerChangeClosed(t, changes, "a stored message whose frame couldn't be marked")
	if pending, err := h.messages.Unprocessed(context.Background()); err != nil || len(pending) != 1 {
		t.Fatalf("pending frames = %d (%v), want the one that couldn't be marked", len(pending), err)
	}

	h.worker.fault = nil
	h.pump(t)
}
