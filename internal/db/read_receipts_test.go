package db

import (
	"testing"
)

func TestSendReadReceiptsSettingDefaultsTrueAndPersists(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	enabled, err := store.SendReadReceiptsEnabled()
	if err != nil {
		t.Fatalf("SendReadReceiptsEnabled() default err = %v", err)
	}
	if !enabled {
		t.Fatal("SendReadReceiptsEnabled() default = false, want true")
	}

	if err := store.SetSendReadReceiptsEnabled(false); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(false) err = %v", err)
	}
	enabled, err = store.SendReadReceiptsEnabled()
	if err != nil {
		t.Fatalf("SendReadReceiptsEnabled() after false err = %v", err)
	}
	if enabled {
		t.Fatal("SendReadReceiptsEnabled() after false = true, want false")
	}

	if err := store.SetSendReadReceiptsEnabled(true); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(true) err = %v", err)
	}
	enabled, err = store.SendReadReceiptsEnabled()
	if err != nil {
		t.Fatalf("SendReadReceiptsEnabled() after true err = %v", err)
	}
	if !enabled {
		t.Fatal("SendReadReceiptsEnabled() after true = false, want true")
	}
}

func TestReadReceiptCursorIsMonotonic(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "conv-1",
		LastMessageTS:  2000,
		LastMessageID:  "m2",
	}); err != nil {
		t.Fatal(err)
	}
	// Older timestamp must not regress cursor.
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "conv-1",
		LastMessageTS:  1000,
		LastMessageID:  "m1",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetReadReceiptCursor("conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.LastMessageTS != 2000 || got.LastMessageID != "m2" {
		t.Fatalf("cursor = %+v, want ts=2000 id=m2", got)
	}

	// Newer timestamp advances cursor.
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "conv-1",
		LastMessageTS:  3000,
		LastMessageID:  "m3",
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetReadReceiptCursor("conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.LastMessageTS != 3000 || got.LastMessageID != "m3" {
		t.Fatalf("cursor = %+v, want ts=3000 id=m3", got)
	}
}

func TestSelectUnreadReceiptTargets(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "signal:+15551112222",
		SourcePlatform: "signal",
		UnreadCount:    2,
		LastMessageTS:  4000,
	}); err != nil {
		t.Fatal(err)
	}
	seed := []*Message{
		{MessageID: "m1", ConversationID: "signal:+15551112222", SenderNumber: "+15551112222", Body: "old", TimestampMS: 1000, IsFromMe: false, SourcePlatform: "signal"},
		{MessageID: "m2", ConversationID: "signal:+15551112222", Body: "my reply", TimestampMS: 2000, IsFromMe: true, SourcePlatform: "signal"},
		{MessageID: "m3", ConversationID: "signal:+15551112222", SenderNumber: "+15551112222", Body: "new 1", TimestampMS: 3000, IsFromMe: false, SourcePlatform: "signal"},
		{MessageID: "m4", ConversationID: "signal:+15551112222", SenderNumber: "+15551112222", Body: "new 2", TimestampMS: 4000, IsFromMe: false, SourcePlatform: "signal"},
	}
	for _, m := range seed {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	// Without cursor: selects the 2 unread incoming messages after last outgoing, oldest-first.
	convo, msgs, maxTS, latestID, err := store.SelectUnreadReceiptTargets("signal:+15551112222", 50)
	if err != nil {
		t.Fatal(err)
	}
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount = %d, want 2", convo.UnreadCount)
	}
	if len(msgs) != 2 || msgs[0].MessageID != "m3" || msgs[1].MessageID != "m4" {
		t.Fatalf("selected msgs = %+v, want [m3, m4]", msgs)
	}
	if maxTS != 4000 || latestID != "m4" {
		t.Fatalf("maxTS=%d latestID=%q, want 4000, m4", maxTS, latestID)
	}

	// Advance cursor to 4000, clear unread_count; subsequent select returns no msgs.
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "signal:+15551112222",
		LastMessageTS:  maxTS,
		LastMessageID:  latestID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkConversationRead("signal:+15551112222"); err != nil {
		t.Fatal(err)
	}

	_, msgs, _, _, err = store.SelectUnreadReceiptTargets("signal:+15551112222", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("selected after cursor = %+v, want empty", msgs)
	}

	// A new incoming message after cursor (even if UnreadCount wasn't bumped) is selected.
	if err := store.UpsertMessage(&Message{
		MessageID:      "m5",
		ConversationID: "signal:+15551112222",
		SenderNumber:   "+15551112222",
		Body:           "newest",
		TimestampMS:    5000,
		IsFromMe:       false,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	_, msgs, maxTS, latestID, err = store.SelectUnreadReceiptTargets("signal:+15551112222", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].MessageID != "m5" || maxTS != 5000 || latestID != "m5" {
		t.Fatalf("selected new incoming = %+v maxTS=%d latestID=%q, want [m5], 5000, m5", msgs, maxTS, latestID)
	}
}
