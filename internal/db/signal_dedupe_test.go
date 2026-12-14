package db

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDedupeSignalMessagesMergesOutgoingV2AndDesktopPreservingUniqueData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	const (
		convID     = "signal:+15551234567"
		sendTimeMS = int64(1_700_000_000_123)
		desktopID  = "signal:local:deadbeef0001"
		canonID    = "signal:1700000000123"
		replyID    = "signal:1700000000050"
	)

	if err := store.UpsertConversation(&Conversation{
		ConversationID: convID, Name: "Friend", SourcePlatform: "signal", LastMessageTS: sendTimeMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	// Seed quoted parent and child reply referencing the Desktop row ID.
	for _, m := range []*Message{
		{
			MessageID: replyID, ConversationID: convID, SenderNumber: "+15551234567",
			Body: "parent", TimestampMS: 1_700_000_000_050, Status: "received", SourcePlatform: "signal",
		},
		{
			// Desktop imported the outgoing media message first with sender, reaction,
			// reply link, and synthesized placeholder body "[Photo]".
			MessageID: desktopID, ConversationID: convID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: sendTimeMS, Status: "sent", IsFromMe: true,
			Reactions: `[{"emoji":"👍","count":1,"actors":["+15551234567"]}]`,
			ReplyToID: replyID, SourcePlatform: "signal", SourceID: "local:deadbeef0001",
		},
		{
			// V2 projected the same send at sendTimeMS without sender or body caption,
			// carrying the v2blob media ref and a live reaction added before restart.
			MessageID: canonID, ConversationID: convID, Body: "", TimestampMS: sendTimeMS,
			Status: "sent", IsFromMe: true, MediaID: "v2blob:abc123", MimeType: "image/jpeg",
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15550001111"]}]`,
			SourcePlatform: "signal", SourceID: "1700000000123",
		},
		{
			MessageID: "signal:1700000000200", ConversationID: convID, SenderNumber: "+15551234567",
			Body: "replying to desktop id", TimestampMS: 1_700_000_000_200,
			Status: "received", ReplyToID: desktopID, SourcePlatform: "signal",
		},
		// Two distinct unedited outgoing messages sharing the same timestamp must BOTH survive.
		{
			MessageID: "signal:1700000000300", ConversationID: convID, SenderNumber: "+15550001111",
			Body: "first distinct text", TimestampMS: 1_700_000_000_300,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000000300",
		},
		{
			MessageID: "signal:local:distincthash", ConversationID: convID, SenderNumber: "+15550001111",
			Body: "second distinct text", TimestampMS: 1_700_000_000_300,
			Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "local:distincthash",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", m.MessageID, err)
		}
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	store, err = New(path)
	if err != nil {
		t.Fatalf("reopen db.New(): %v", err)
	}

	if gone, err := store.GetMessageByID(desktopID); err != nil || gone != nil {
		t.Fatalf("Desktop duplicate %s survived startup dedupe: %+v, err=%v", desktopID, gone, err)
	}
	kept, err := store.GetMessageByID(canonID)
	if err != nil || kept == nil {
		t.Fatalf("canonical row %s missing after dedupe: %+v, err=%v", canonID, kept, err)
	}
	if kept.MediaID != "v2blob:abc123" || kept.MimeType != "image/jpeg" {
		t.Fatalf("kept media = (%q, %q), want v2blob:abc123 / image/jpeg", kept.MediaID, kept.MimeType)
	}
	if kept.Body != "[Photo]" {
		t.Fatalf("kept body = %q, want [Photo]", kept.Body)
	}
	if kept.SenderName != "Me" || kept.SenderNumber != "+15550001111" {
		t.Fatalf("kept sender = (%q, %q), want (Me, +15550001111)", kept.SenderName, kept.SenderNumber)
	}
	if kept.ReplyToID != replyID {
		t.Fatalf("kept ReplyToID = %q, want %q", kept.ReplyToID, replyID)
	}

	var reactions []tapbackReaction
	if err := json.Unmarshal([]byte(kept.Reactions), &reactions); err != nil {
		t.Fatalf("unmarshal merged reactions %q: %v", kept.Reactions, err)
	}
	if len(reactions) != 2 {
		t.Fatalf("merged reactions = %+v, want both ❤️ and 👍", reactions)
	}

	child, err := store.GetMessageByID("signal:1700000000200")
	if err != nil || child == nil || child.ReplyToID != canonID {
		t.Fatalf("child ReplyToID = %+v, err=%v; want migrated to %s", child, err, canonID)
	}

	if m1, _ := store.GetMessageByID("signal:1700000000300"); m1 == nil {
		t.Fatal("distinct outgoing message 1 was deleted")
	}
	if m2, _ := store.GetMessageByID("signal:local:distincthash"); m2 == nil {
		t.Fatal("distinct outgoing message 2 was deleted")
	}

	if store.ftsEnabled {
		if got, want := searchIndexEntries(t, store), messageEntries(t, store); !reflect.DeepEqual(got, want) {
			t.Fatalf("search index out of sync after dedupe:\nindex=%q\nmsgs=%q", got, want)
		}
	}
}

func TestSignalTapbackTextNotDeletedByTapbackRepair(t *testing.T) {
	store := newTestStore(t)

	const (
		signalConv = "signal:+15551234567"
		smsConv    = "sms:+15557654321"
	)
	for _, m := range []*Message{
		{
			MessageID: "signal:1700000000100", ConversationID: signalConv,
			SenderNumber: "+15550001111", Body: "dinner at 7?",
			TimestampMS: 1_700_000_000_100, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: "1700000000100",
		},
		{
			// Incoming Signal message sent between submit/send T and confirm U that
			// happens to match iMessage tapback phrasing must never be deleted.
			MessageID: "signal:incoming-loved", ConversationID: signalConv,
			SenderNumber: "+15551234567", Body: `Loved "dinner at 7?"`,
			TimestampMS: 1_700_000_000_150, IsFromMe: false, Status: "received",
			SourcePlatform: "signal", SourceID: "incoming-loved",
		},
		{
			MessageID: "sms:target", ConversationID: smsConv,
			Body: "dinner at 7?", TimestampMS: 1_700_000_000_100,
			IsFromMe: true, SourcePlatform: "sms",
		},
		{
			MessageID: "sms:tapback", ConversationID: smsConv,
			SenderNumber: "+15557654321", Body: `Loved "dinner at 7?"`,
			TimestampMS: 1_700_000_000_150, IsFromMe: false, SourcePlatform: "sms",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", m.MessageID, err)
		}
	}

	applied, err := store.ApplyTapback(&Message{
		MessageID: "signal:live-loved", ConversationID: signalConv,
		SenderNumber: "+15551234567", Body: `Loved "dinner at 7?"`,
		TimestampMS: 1_700_000_000_200, SourcePlatform: "signal",
	})
	if err != nil || applied {
		t.Fatalf("ApplyTapback(signal) = (%v, %v), want (false, nil)", applied, err)
	}

	repaired, err := store.RepairTapbacks()
	if err != nil {
		t.Fatalf("RepairTapbacks(): %v", err)
	}
	if repaired != 1 {
		t.Fatalf("RepairTapbacks() = %d, want 1 (SMS only)", repaired)
	}

	sigTapback, err := store.GetMessageByID("signal:incoming-loved")
	if err != nil || sigTapback == nil {
		t.Fatalf("incoming Signal tapback text was deleted: %+v, err=%v", sigTapback, err)
	}
	sigTarget, err := store.GetMessageByID("signal:1700000000100")
	if err != nil || sigTarget == nil || sigTarget.Reactions != "" {
		t.Fatalf("Signal target unexpectedly mutated: %+v, err=%v", sigTarget, err)
	}
	if smsTapback, _ := store.GetMessageByID("sms:tapback"); smsTapback != nil {
		t.Fatalf("SMS tapback row should have been converted, got %+v", smsTapback)
	}
	smsTarget, _ := store.GetMessageByID("sms:target")
	if smsTarget == nil || !strings.Contains(smsTarget.Reactions, "❤️") {
		t.Fatalf("SMS target did not receive tapback reaction: %+v", smsTarget)
	}
}

func TestDedupeSignalMessagesNeverDropsIncomingGroupMessageWithoutSender(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	const (
		groupConv = "signal-group:group-1"
		ts        = int64(1_700_000_000_500)
	)
	if err := store.UpsertConversation(&Conversation{
		ConversationID: groupConv, Name: "Group", IsGroup: true, SourcePlatform: "signal", LastMessageTS: ts,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	// Outgoing message (even with empty sender_number) at ts.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:1700000000500", ConversationID: groupConv,
		SenderNumber: "", Body: "longer outgoing body", TimestampMS: ts,
		IsFromMe: true, Status: "sent", Edited: true,
		SourcePlatform: "signal", SourceID: "1700000000500",
	}); err != nil {
		t.Fatalf("UpsertMessage(outgoing): %v", err)
	}

	incomingA := &Message{
		MessageID: "signal:local:group-in-a", ConversationID: groupConv,
		SenderNumber: "", Body: "hi", TimestampMS: ts,
		IsFromMe: false, Status: "received", SourcePlatform: "signal", SourceID: "local:group-in-a",
	}
	incomingB := &Message{
		MessageID: "signal:local:group-in-b", ConversationID: groupConv,
		SenderNumber: "", Body: "ok", TimestampMS: ts,
		IsFromMe: false, Status: "received", SourcePlatform: "signal", SourceID: "local:group-in-b",
	}
	for _, inc := range []*Message{incomingA, incomingB} {
		dropped, err := store.SignalDuplicateWouldBeDropped(inc)
		if err != nil {
			t.Fatalf("SignalDuplicateWouldBeDropped(%s): %v", inc.MessageID, err)
		}
		if dropped {
			t.Fatalf("incoming group message %s was wrongly flagged to drop", inc.MessageID)
		}
		if err := store.UpsertMessage(inc); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", inc.MessageID, err)
		}
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	store, err = New(path)
	if err != nil {
		t.Fatalf("reopen db.New(): %v", err)
	}

	for _, id := range []string{"signal:1700000000500", incomingA.MessageID, incomingB.MessageID} {
		if m, err := store.GetMessageByID(id); err != nil || m == nil {
			t.Fatalf("message %s missing after reopen: %+v, err=%v", id, m, err)
		}
	}
}

func TestDedupeSignalMessagesRewritesCrossGroupReplyToWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	const convID = "signal:+15551234567"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: convID, Name: "Friend", SourcePlatform: "signal", LastMessageTS: 1_700_000_000_200,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	for _, m := range []*Message{
		// Group 1 (ts=100): winner signal:100, loser signal:local:100.
		{
			MessageID: "signal:100", ConversationID: convID, SenderNumber: "+15550001111",
			Body: "first", TimestampMS: 100, IsFromMe: true, Status: "sent", SourcePlatform: "signal", SourceID: "100",
		},
		{
			MessageID: "signal:local:100", ConversationID: convID, SenderNumber: "+15550001111",
			Body: "first", TimestampMS: 100, IsFromMe: true, Status: "sent", SourcePlatform: "signal", SourceID: "local:100",
		},
		// Group 2 (ts=200): winner signal:200 has ReplyToID pointing to Group 1's loser
		// AND merges Reactions from loser2 so persistMergedSignalWinnerTx updates it.
		{
			MessageID: "signal:200", ConversationID: convID, SenderNumber: "+15550001111",
			Body: "reply", TimestampMS: 200, IsFromMe: true, Status: "sent",
			ReplyToID: "signal:local:100", SourcePlatform: "signal", SourceID: "200",
		},
		{
			MessageID: "signal:local:200", ConversationID: convID, SenderNumber: "+15550001111",
			Body: "reply", TimestampMS: 200, IsFromMe: true, Status: "sent",
			Reactions:      `[{"emoji":"👍","count":1,"actors":["+15551234567"]}]`,
			SourcePlatform: "signal", SourceID: "local:200",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", m.MessageID, err)
		}
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	store, err = New(path)
	if err != nil {
		t.Fatalf("reopen db.New(): %v", err)
	}

	kept2, err := store.GetMessageByID("signal:200")
	if err != nil || kept2 == nil {
		t.Fatalf("GetMessageByID(signal:200) = %+v, %v", kept2, err)
	}
	if kept2.ReplyToID != "signal:100" {
		t.Fatalf("cross-group ReplyToID = %q, want signal:100 (rewritten from deleted signal:local:100)", kept2.ReplyToID)
	}
	if !strings.Contains(kept2.Reactions, "👍") {
		t.Fatalf("merged Reactions = %q, want 👍", kept2.Reactions)
	}
}

func TestMergeSignalReactionsJSON(t *testing.T) {
	cases := []struct {
		name     string
		existing string
		incoming string
		want     []tapbackReaction
		wantRaw  string
	}{
		{
			name:     "deduplicates overlapping actor on same emoji",
			existing: `[{"emoji":"❤️","count":1,"actors":["+15550001111"]}]`,
			incoming: `[{"emoji":"❤️","count":1,"actors":["+15550001111"]}]`,
			want:     []tapbackReaction{{Emoji: "❤️", Count: 1, Actors: []string{"+15550001111"}}},
		},
		{
			name:     "preserves unattributed count while adding named actor",
			existing: `[{"emoji":"👍","count":2,"actors":["+15550001111"]}]`,
			incoming: `[{"emoji":"👍","count":1,"actors":["+15551234567"]}]`,
			want:     []tapbackReaction{{Emoji: "👍", Count: 3, Actors: []string{"+15550001111", "+15551234567"}}},
		},
		{
			name:     "invalid json falls back to existing",
			existing: `[{"emoji":"❤️","count":1,"actors":["+15550001111"]}]`,
			incoming: `not-json`,
			wantRaw:  `[{"emoji":"❤️","count":1,"actors":["+15550001111"]}]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MergeSignalReactionsJSON(tc.existing, tc.incoming)
			if tc.wantRaw != "" {
				if got != tc.wantRaw {
					t.Fatalf("MergeSignalReactionsJSON() = %q, want %q", got, tc.wantRaw)
				}
				return
			}
			var parsed []tapbackReaction
			if err := json.Unmarshal([]byte(got), &parsed); err != nil {
				t.Fatalf("unmarshal %q: %v", got, err)
			}
			if !reflect.DeepEqual(parsed, tc.want) {
				t.Fatalf("MergeSignalReactionsJSON() = %+v, want %+v", parsed, tc.want)
			}
		})
	}
}
