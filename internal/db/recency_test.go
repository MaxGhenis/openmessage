package db

import "testing"

// TestMessageHasContent pins down what counts as "real" conversational content.
// Empty placeholder/reaction-artifact messages (no body, no media, no reactions)
// must not be treated as content, so they never advance a conversation's recency.
func TestMessageHasContent(t *testing.T) {
	cases := []struct {
		name string
		msg  *Message
		want bool
	}{
		{"nil", nil, false},
		{"empty", &Message{}, false},
		{"whitespace body only", &Message{Body: "   \n\t"}, false},
		{"body", &Message{Body: "hello"}, true},
		{"media only", &Message{MediaID: "media-123"}, true},
		{"reactions only", &Message{Reactions: `[{"emoji":"👍","count":1}]`}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MessageHasContent(tc.msg); got != tc.want {
				t.Errorf("MessageHasContent = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAdvanceConversationRecency is the core rule for the recents-ordering bug:
// a contentless message (e.g. an emoji reaction in a *group* arriving as an
// empty stub in the reactor's 1:1 thread) must NOT float that conversation up,
// while a real message must, and recency must never move backwards.
func TestAdvanceConversationRecency(t *testing.T) {
	store := newTestStore(t)
	if err := store.UpsertConversation(&Conversation{ConversationID: "c1", LastMessageTS: 1000}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	tsOf := func() int64 {
		c, err := store.GetConversation("c1")
		if err != nil {
			t.Fatalf("get conversation: %v", err)
		}
		return c.LastMessageTS
	}

	// A newer but contentless message must not advance recency.
	if err := store.AdvanceConversationRecency(&Message{ConversationID: "c1", TimestampMS: 5000}); err != nil {
		t.Fatalf("advance (contentless): %v", err)
	}
	if got := tsOf(); got != 1000 {
		t.Errorf("contentless message advanced recency to %d, want 1000", got)
	}

	// A newer message with real content must advance recency.
	if err := store.AdvanceConversationRecency(&Message{ConversationID: "c1", TimestampMS: 6000, Body: "hi"}); err != nil {
		t.Fatalf("advance (content): %v", err)
	}
	if got := tsOf(); got != 6000 {
		t.Errorf("content message did not advance recency: got %d, want 6000", got)
	}

	// Recency must never move backwards, even for a real older message.
	if err := store.AdvanceConversationRecency(&Message{ConversationID: "c1", TimestampMS: 2000, Body: "old"}); err != nil {
		t.Fatalf("advance (older content): %v", err)
	}
	if got := tsOf(); got != 6000 {
		t.Errorf("older message moved recency backwards: got %d, want 6000", got)
	}
}

// TestRepairContentlessRecency fixes conversations already corrupted by the bug:
// when a conversation's recency is being held up by a contentless top message,
// it should drop to its newest content-bearing message. Conversations whose
// recency comes from metadata (newer than any stored message — e.g. history not
// yet backfilled) must be left untouched.
func TestRepairContentlessRecency(t *testing.T) {
	store := newTestStore(t)

	seed := func(convID string, lastTS int64, msgs []*Message) {
		if err := store.UpsertConversation(&Conversation{ConversationID: convID, LastMessageTS: lastTS}); err != nil {
			t.Fatalf("seed conversation %s: %v", convID, err)
		}
		for _, m := range msgs {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed message: %v", err)
			}
		}
	}

	// "phantom": top message is contentless and is setting recency -> should drop.
	seed("phantom", 5000, []*Message{
		{MessageID: "p-real", ConversationID: "phantom", Body: "hey", TimestampMS: 1000},
		{MessageID: "p-empty", ConversationID: "phantom", Body: "", TimestampMS: 5000},
	})
	// "metadata": recency is ahead of all stored messages (backfill lag) -> untouched.
	seed("metadata", 9000, []*Message{
		{MessageID: "m-real", ConversationID: "metadata", Body: "yo", TimestampMS: 2000},
	})
	// "normal": recency already matches newest content -> unchanged.
	seed("normal", 3000, []*Message{
		{MessageID: "n-real", ConversationID: "normal", Body: "sup", TimestampMS: 3000},
	})

	n, err := store.RepairContentlessRecency()
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 conversation repaired, got %d", n)
	}

	want := map[string]int64{"phantom": 1000, "metadata": 9000, "normal": 3000}
	for id, exp := range want {
		c, err := store.GetConversation(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if c.LastMessageTS != exp {
			t.Errorf("%s: last_message_ts = %d, want %d", id, c.LastMessageTS, exp)
		}
	}
}

func TestStoreGoogleLiveMessageAndReconcile_UnreadEdgeCases(t *testing.T) {
	store := newTestStore(t)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "c1",
		Name:           "Alice",
		LastMessageTS:  5000,
		UnreadCount:    0,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed c1: %v", err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "c2",
		Name:           "Bob",
		LastMessageTS:  1000,
		UnreadCount:    2,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed c2: %v", err)
	}

	// Older incoming live message must not mark unread.
	if _, err := store.StoreGoogleLiveMessageAndReconcile(&Message{
		MessageID: "m-older", ConversationID: "c1", Body: "old", TimestampMS: 4000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 0 || c.LastMessageTS != 5000 {
		t.Fatalf("older live message mutated c1: %+v", c)
	}

	// Non-live (backfill / StoreGoogleMessageAndReconcile) must not mark unread even at newer TS.
	if _, err := store.StoreGoogleMessageAndReconcile(&Message{
		MessageID: "m-backfill", ConversationID: "c1", Body: "backfill", TimestampMS: 6000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 0 || c.LastMessageTS != 6000 {
		t.Fatalf("non-live message marked c1 unread: %+v", c)
	}

	// Same-millisecond live incoming message must leave existing unread_count untouched
	// (e.g. phone's Unread=false snapshot for T arrived before the message at T).
	if _, err := store.StoreGoogleLiveMessageAndReconcile(&Message{
		MessageID: "m-same-ms", ConversationID: "c1", Body: "new at same ms", TimestampMS: 6000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 0 {
		t.Fatalf("same-ms live message changed UnreadCount = %d, want 0", c.UnreadCount)
	}

	// Existing UnreadCount > 1 must be preserved (MAX(unread_count, 1)).
	if _, err := store.StoreGoogleLiveMessageAndReconcile(&Message{
		MessageID: "m-c2", ConversationID: "c2", Body: "another", TimestampMS: 2000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c2"); c.UnreadCount != 2 || c.LastMessageTS != 2000 {
		t.Fatalf("c2 UnreadCount/TS = %d/%d, want 2/2000", c.UnreadCount, c.LastMessageTS)
	}

	// Reused numeric Google MessageID across conversations must mark the target conversation unread on first live delivery, not on replay.
	if err := store.MarkConversationRead("c1"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "700", ConversationID: "c2", Body: "old in c2", TimestampMS: 1500, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	reused := &Message{
		MessageID: "700", ConversationID: "c1", Body: "fresh in c1", TimestampMS: 7000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}
	if _, err := store.StoreGoogleLiveMessageAndReconcile(reused, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 1 || c.LastMessageTS != 7000 {
		t.Fatalf("reused ID across conversations: c1 = %+v, want UnreadCount=1 TS=7000", c)
	}
	if err := store.MarkConversationRead("c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleLiveMessageAndReconcile(reused, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 0 {
		t.Fatalf("reused ID replay resurrected unread: %+v", c)
	}

	// Replaying a read message in the same chat with the same ID and a later time
	// must advance last_message_ts without marking the chat unread.
	reusedLater := &Message{
		MessageID: "700", ConversationID: "c1", Body: "fresh in c1", TimestampMS: 7500, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}
	if _, err := store.StoreGoogleLiveMessageAndReconcile(reusedLater, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 0 || c.LastMessageTS != 7500 {
		t.Fatalf("same-chat later replay: c1 = %+v, want UnreadCount=0 TS=7500", c)
	}

	// Same message (same ID, text, and timestamp) arriving under another conversation
	// is not a reused ID and must not mark the other conversation unread.
	if err := store.UpsertMessage(&Message{
		MessageID: "701", ConversationID: "c2", Body: "already read in c2", TimestampMS: 8000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	sameMsgOtherConv := &Message{
		MessageID: "701", ConversationID: "c1", Body: "already read in c2", TimestampMS: 8000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}
	if _, err := store.StoreGoogleLiveMessageAndReconcile(sameMsgOtherConv, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 0 {
		t.Fatalf("same message under another conversation marked c1 unread: %+v", c)
	}

	// Same text with a corrected/later timestamp arriving under another conversation
	// is still treated as the same moved message and must stay read.
	if err := store.UpsertMessage(&Message{
		MessageID: "702", ConversationID: "c2", Body: "already read in c2 (702)", TimestampMS: 8500, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	sameBodyLaterOtherConv := &Message{
		MessageID: "702", ConversationID: "c1", Body: "already read in c2 (702)", TimestampMS: 9000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}
	if _, err := store.StoreGoogleLiveMessageAndReconcile(sameBodyLaterOtherConv, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("c1"); c.UnreadCount != 0 {
		t.Fatalf("same text with later timestamp under another conversation marked c1 unread: %+v", c)
	}

	// Reused ID in chat B at a later time (8000) must not cause an older message
	// from chat A (7000) replayed with a slightly later timestamp (7500) to mark
	// chat A unread again, while still advancing chat A's last_message_ts to 7500.
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "cA",
		Name:           "Chat A",
		LastMessageTS:  7000,
		UnreadCount:    0,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed cA: %v", err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID: "cB",
		Name:           "Chat B",
		LastMessageTS:  1000,
		UnreadCount:    0,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed cB: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "703", ConversationID: "cA", Body: "msg in A", TimestampMS: 7000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreGoogleLiveMessageAndReconcile(&Message{
		MessageID: "703", ConversationID: "cB", Body: "msg in B", TimestampMS: 8000, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("cB"); c.UnreadCount != 1 || c.LastMessageTS != 8000 {
		t.Fatalf("reused ID in cB: cB = %+v, want UnreadCount=1 TS=8000", c)
	}
	if _, err := store.StoreGoogleLiveMessageAndReconcile(&Message{
		MessageID: "703", ConversationID: "cA", Body: "msg in A", TimestampMS: 7500, IsFromMe: false, Status: "INCOMING_COMPLETE", SourcePlatform: "sms",
	}, "", true, true); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.GetConversation("cA"); c.UnreadCount != 0 || c.LastMessageTS != 7500 {
		t.Fatalf("replayed older message in cA after reuse in cB: cA = %+v, want UnreadCount=0 TS=7500", c)
	}
}
