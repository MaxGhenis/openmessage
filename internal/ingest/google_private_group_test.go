package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// With v2 on, a text queued in a private thread could go to a group (#380):
// ingest turned the thread into the group, and dispatch reads the thread when
// it sends. These tests run the real worker, store and dispatcher.

const (
	privateGroupAlice = "+15550100001"
	privateGroupBob   = "+15550100002"
)

type privateGroupHarness struct {
	*googleEchoHarness
	script *idsScript
	seq    int
}

func newPrivateGroupHarness(t *testing.T) *privateGroupHarness {
	t.Helper()
	script := &idsScript{}
	h := &privateGroupHarness{googleEchoHarness: newGoogleEchoHarness(t, script), script: script}
	i01WaitFor(t, "the worker to start", h.worker.Running)
	return h
}

// receive ingests one frame from the phone.
func (h *privateGroupHarness) receive(t *testing.T, events ...bridge.Event) {
	t.Helper()
	h.seq++
	name := fmt.Sprintf("frame-%d", h.seq)
	h.script.add(name, events...)
	h.appendRecord(t, bridge.RawIngressRecord{
		AccountID: googleEchoAccountID, Generation: 1, DedupeKey: name,
		Codec: GoogleCodec, CodecVersion: GoogleCodecVersion,
		ReceivedAt: h.clock.Now(), Payload: []byte(name),
	})
	if err := h.worker.Sync(context.Background()); err != nil {
		t.Fatalf("Sync(): %v", err)
	}
	if got := h.counters.Snapshot(googleEchoAccountID).Quarantined; got != 0 {
		t.Fatalf("quarantined = %d, want 0", got)
	}
}

func (h *privateGroupHarness) thread(t *testing.T, remoteID string) sqlite.Conversation {
	t.Helper()
	conversation, err := h.store.GetConversationByRemote(googleEchoAccountID, remoteID)
	if err != nil {
		t.Fatalf("GetConversationByRemote(%q): %v", remoteID, err)
	}
	return conversation
}

func (h *privateGroupHarness) common(conversationID, key string) messaging.CommonCommand {
	return messaging.CommonCommand{AccountID: googleEchoAccountID, ConversationID: conversationID, IdempotencyKey: key}
}

func TestGooglePrivateSendsNeverReachAGroup(t *testing.T) {
	alice := idsConversationEvent("100", "direct", "Alice", privateGroupAlice)
	group := func(remoteID string) bridge.Event {
		return idsConversationEvent(remoteID, "group", "Party", privateGroupAlice, privateGroupBob)
	}
	from := func(remoteID, sender string) bridge.Event {
		return idsIncoming(remoteID, "m1", sender, "party on Friday", googleEchoNow.UnixMilli())
	}
	for _, test := range []struct {
		name   string
		number string       // of the thread the user writes in
		thread bridge.Event // what makes that thread
		then   []bridge.Event
		want   []string // the phone's thread for each send
	}{
		{"her group message comes before the group's update", "100", alice, []bridge.Event{from("200", privateGroupAlice), group("200")}, nil},
		{"the group's update names no one", "100", alice, []bridge.Event{from("200", privateGroupAlice), idsConversationEvent("200", "group", "Party")}, nil},
		{"a new phone gives her number to a group", "100", alice, []bridge.Event{group("100")}, nil},
		{"the thread was guessed from a group message", "200", from("200", privateGroupBob), []bridge.Event{group("200")}, nil},
		{"her own thread moved to a new number", "100", alice, []bridge.Event{from("150", privateGroupAlice)}, []string{"150", "150", "150"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newPrivateGroupHarness(t)
			h.receive(t, test.thread)
			private := h.thread(t, test.number)

			ctx := context.Background()
			scheduled := h.common(private.ConversationID, "scheduled")
			scheduled.NotBefore = h.clock.Now().Add(time.Hour)
			_, textErr := h.service.SendText(ctx, messaging.SendTextCommand{
				CommonCommand: h.common(private.ConversationID, "queued"), Body: "just us",
			})
			_, scheduledErr := h.service.SendText(ctx, messaging.SendTextCommand{CommonCommand: scheduled, Body: "just us, later"})
			_, mediaErr := h.service.SendMedia(ctx, messaging.SendMediaCommand{
				CommonCommand: h.common(private.ConversationID, "image"),
				Content:       bytes.NewReader(sentImage), Filename: "image.png", MIME: "image/png",
			})
			if err := errors.Join(textErr, scheduledErr, mediaErr); err != nil {
				t.Fatalf("queue sends: %v", err)
			}

			for _, event := range test.then {
				h.receive(t, event)
			}
			h.clock.Set(h.clock.Now().Add(2 * time.Hour))
			if processed, err := h.service.DispatchDue(ctx, 10); err != nil || processed != 3 {
				t.Fatalf("DispatchDue() = %d, %v; want 3, nil", processed, err)
			}
			if !reflect.DeepEqual(h.sender.remoteIDs, test.want) {
				t.Fatalf("sends went to threads %v, want %v", h.sender.remoteIDs, test.want)
			}
			if got, err := h.store.GetConversation(private.ConversationID); err != nil || got.Kind != sqlite.ConversationKindDirect {
				t.Fatalf("private thread = %+v (err %v), want it still direct", got, err)
			}
		})
	}
}

// Someone without a private thread writes first in a new group, and nothing is
// queued before the group's update: the group takes the message over, with its
// reaction and read state, under an ID of its own. A page that still shows the
// person's name can't send there.
func TestGoogleThreadGuessedFromAGroupMessageBecomesTheGroup(t *testing.T) {
	h := newPrivateGroupHarness(t)
	ctx := context.Background()
	nowMS := googleEchoNow.UnixMilli()
	h.receive(t,
		idsIncoming("200", "m1", privateGroupBob, "party on Friday", nowMS),
		bridge.Event{Kind: bridge.EventReaction, Reaction: &bridge.ReactionEvent{
			RemoteConversationID: "200", TargetRemoteMessageID: "m1",
			Actor: bridge.IdentityRef{Raw: privateGroupBob}, Emoji: "👍", Action: bridge.ReactionAdd,
			OccurredAt: googleEchoNow,
		}},
	)
	guessed := h.thread(t, "200")
	message, err := h.messages.GetMessageByRemote(ctx, googleEchoAccountID, guessed.ConversationID, "m1")
	if err != nil {
		t.Fatalf("GetMessageByRemote(): %v", err)
	}
	if err := h.store.UpsertDevice(sqlite.Device{
		DeviceID: "mac", AccountID: googleEchoAccountID, Kind: sqlite.DeviceKindLocalInstallation,
		State: sqlite.DeviceStateActive, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertDevice(): %v", err)
	}
	if _, err := h.service.MarkRead(ctx, messaging.MarkReadCommand{
		CommonCommand: h.common(guessed.ConversationID, "read"), DeviceID: "mac", LastReadMessageID: message.MessageID,
	}); err != nil {
		t.Fatalf("MarkRead(): %v", err)
	}

	h.receive(t, idsConversationEvent("200", "group", "Party", privateGroupAlice, privateGroupBob))

	group := h.thread(t, "200")
	if group.ConversationID == guessed.ConversationID || group.Kind != sqlite.ConversationKindGroup || group.Title != "Party" {
		t.Fatalf("group = %+v, want its own ID, not the guessed thread's %q", group, guessed.ConversationID)
	}
	for _, table := range []struct {
		name string
		want int
	}{{"messages", 1}, {"reactions", 1}, {"read_cursors", 1}, {"outbox", 1}, {"conversation_participants", 3}} {
		query := "SELECT COUNT(*) FROM " + table.name + " WHERE conversation_id = ?"
		if got := countSQLiteRows(t, h.storePath, query, group.ConversationID); got != table.want {
			t.Errorf("the group's %s = %d, want %d", table.name, got, table.want)
		}
	}
	if _, err := h.service.SendText(ctx, messaging.SendTextCommand{
		CommonCommand: h.common(guessed.ConversationID, "stale page"), Body: "just us",
	}); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("SendText() from a page that still shows Bob = %v, want ErrNotFound", err)
	}

	// Nor later: another group with the number doesn't get the old ID either.
	h.receive(t, idsConversationEvent("200", "group", "Book club", "+15550100003", "+15550100004"))
	if got := h.thread(t, "200").ConversationID; got == guessed.ConversationID || got == group.ConversationID {
		t.Fatalf("the next group's ID = %q, want a new one", got)
	}
}

// A text sent from a guessed thread ended with an unknown outcome. Sending it
// again after the group's update must not reach the group, so a thread that
// anything was sent from stays apart too.
func TestGoogleSendAgainFromAGuessedThreadIsRefused(t *testing.T) {
	h := newPrivateGroupHarness(t)
	ctx := context.Background()
	h.receive(t, idsIncoming("200", "m1", privateGroupBob, "party on Friday", googleEchoNow.UnixMilli()))
	h.sender.uncertain = true
	text, err := h.service.SendText(ctx, messaging.SendTextCommand{
		CommonCommand: h.common(h.thread(t, "200").ConversationID, "text"), Body: "just us",
	})
	if err != nil {
		t.Fatalf("SendText(): %v", err)
	}
	if processed, err := h.service.DispatchDue(ctx, 10); err != nil || processed != 1 {
		t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
	}
	h.sender.remoteIDs = nil

	h.receive(t, idsConversationEvent("200", "group", "Party", privateGroupAlice, privateGroupBob))

	if _, err := h.service.SendAgain(ctx, text.OutboxID, "again"); !errors.Is(err, messaging.ErrInvalidState) {
		t.Errorf("SendAgain() = %v, want ErrInvalidState", err)
	}
	if _, err := h.service.DispatchDue(ctx, 10); err != nil || h.sender.remoteIDs != nil {
		t.Fatalf("sends went to threads %v (err %v), want none", h.sender.remoteIDs, err)
	}
}

// A thread the phone has named, or one that came from another number, holds a
// person's own messages: the group must not take them.
func TestGoogleGroupUpdateLeavesPrivateMessagesAlone(t *testing.T) {
	secret := idsIncoming("100", "p1", privateGroupAlice, "a secret", googleEchoNow.UnixMilli())
	for _, test := range []struct {
		name, number string
		events       []bridge.Event
	}{
		{"named", "100", []bridge.Event{idsConversationEvent("100", "direct", "Alice", privateGroupAlice), secret}},
		{"moved from another number", "200", []bridge.Event{secret, idsIncoming("200", "m1", privateGroupAlice, "party on Friday", googleEchoNow.UnixMilli())}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newPrivateGroupHarness(t)
			for _, event := range test.events {
				h.receive(t, event)
			}
			private := h.thread(t, test.number)
			h.receive(t, idsConversationEvent(test.number, "group", "Party", privateGroupAlice, privateGroupBob))
			query := "SELECT COUNT(*) FROM messages WHERE remote_message_id = 'p1' AND conversation_id = ?"
			if got := countSQLiteRows(t, h.storePath, query, private.ConversationID); got != 1 {
				t.Errorf("her message in the private thread = %d, want 1", got)
			}
			if got := countSQLiteRows(t, h.storePath, query, h.thread(t, test.number).ConversationID); got != 0 {
				t.Errorf("her message in the group = %d, want 0", got)
			}
		})
	}
}

// Someone opens a group with a photo that is still downloading when the group's
// update arrives. Its first frame is in their private thread by then; the
// finished photo, and a reaction to it, must show in the group.
func TestGooglePhotoFinishedAfterTheGroupsUpdateShowsInTheGroup(t *testing.T) {
	alice := idsConversationEvent("100", "direct", "Alice", privateGroupAlice)
	group := idsConversationEvent("200", "group", "Party", privateGroupAlice, privateGroupBob)
	downloading := idsIncoming("200", "m1", privateGroupAlice, "look at this", googleEchoNow.UnixMilli())
	finished := idsIncoming("200", "m1", privateGroupAlice, "look at this", googleEchoNow.UnixMilli())
	finished.Message.Attachments = []bridge.Attachment{{
		RemoteID: "photo", RemoteRef: []byte("ref"), Filename: "photo.jpg", MIME: "image/jpeg", Size: 10,
	}}
	reaction := bridge.Event{Kind: bridge.EventReaction, Reaction: &bridge.ReactionEvent{
		RemoteConversationID: "200", TargetRemoteMessageID: "m1",
		Actor: bridge.IdentityRef{Raw: privateGroupBob}, Emoji: "👍", Action: bridge.ReactionAdd,
		OccurredAt: googleEchoNow,
	}}

	for _, test := range []struct {
		name   string
		before []bridge.Event
		queue  bool // something in the thread the photo waits in
		then   []bridge.Event
	}{
		{"the group's update comes next", []bridge.Event{alice}, false, nil},
		{"her own thread is announced first", []bridge.Event{alice}, false, []bridge.Event{alice}},
		{"a guessed thread with a text queued", nil, true, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newPrivateGroupHarness(t)
			for _, event := range append(test.before, downloading) {
				h.receive(t, event)
			}
			private := h.thread(t, "200")
			if test.queue {
				if _, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
					CommonCommand: h.common(private.ConversationID, "queued"), Body: "just us",
				}); err != nil {
					t.Fatalf("SendText(): %v", err)
				}
			}
			for _, event := range append(test.then, group, finished) {
				h.receive(t, event)
			}
			h.receive(t, finished, reaction) // a reaction comes with its message

			for _, thread := range []struct {
				name, id          string
				photos, reactions int
			}{{"the group", h.thread(t, "200").ConversationID, 1, 1}, {"the private thread", private.ConversationID, 0, 0}} {
				query := `SELECT COUNT(*) FROM messages JOIN message_attachments USING (message_id) WHERE conversation_id = ?`
				if got := countSQLiteRows(t, h.storePath, query, thread.id); got != thread.photos {
					t.Errorf("photos in %s = %d, want %d", thread.name, got, thread.photos)
				}
				query = `SELECT COUNT(*) FROM reactions WHERE conversation_id = ?`
				if got := countSQLiteRows(t, h.storePath, query, thread.id); got != thread.reactions {
					t.Errorf("reactions in %s = %d, want %d", thread.name, got, thread.reactions)
				}
			}
		})
	}
}
