package db

import (
	"strings"
	"testing"
)

func TestParseTapback(t *testing.T) {
	cases := []struct {
		body   string
		emoji  string
		quoted string
		remove bool
		ok     bool
	}{
		{`Loved "Great news!"`, "❤️", "Great news!", false, true},
		{`Liked "ok sounds good"`, "👍", "ok sounds good", false, true},
		{`Disliked "no way"`, "👎", "no way", false, true},
		{`Laughed at "lol"`, "😂", "lol", false, true},
		{`Emphasized "this is important"`, "‼️", "this is important", false, true},
		{`Questioned "really?"`, "❓", "really?", false, true},
		// Curly quotes (what iMessage actually sends)
		{"Loved “hello there”", "❤️", "hello there", false, true},
		// Removal
		{`Removed a heart from "hello"`, "❤️", "hello", true, true},
		// Newer iOS sends the actual emoji
		{`Reacted 🎉 to "we did it"`, "🎉", "we did it", false, true},
		// Not tapbacks
		{`Loved it`, "", "", false, false},
		{`Hey, are you free tonight?`, "", "", false, false},
		{``, "", "", false, false},
	}
	for _, tc := range cases {
		tb, ok := ParseTapback(tc.body)
		if ok != tc.ok {
			t.Errorf("ParseTapback(%q) ok = %v, want %v", tc.body, ok, tc.ok)
			continue
		}
		if !ok {
			continue
		}
		if tb.Emoji != tc.emoji || tb.Quoted != tc.quoted || tb.Remove != tc.remove {
			t.Errorf("ParseTapback(%q) = {%q, %q, remove=%v}, want {%q, %q, remove=%v}",
				tc.body, tb.Emoji, tb.Quoted, tb.Remove, tc.emoji, tc.quoted, tc.remove)
		}
	}
}

func TestApplyTapback(t *testing.T) {
	store := newTestStore(t)
	mustUpsert := func(m *Message) {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}

	// Original message in the thread.
	mustUpsert(&Message{MessageID: "m1", ConversationID: "c1", SenderName: "Me", Body: "dinner at 7?", TimestampMS: 1000, IsFromMe: true})

	// An iPhone "Loved" tapback arrives as SMS text.
	applied, err := store.ApplyTapback(&Message{
		MessageID: "t1", ConversationID: "c1", SenderName: "Sarah", SenderNumber: "+15551234567",
		Body: `Loved "dinner at 7?"`, TimestampMS: 2000,
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !applied {
		t.Fatal("expected tapback to be applied")
	}
	target, _ := store.GetMessageByID("m1")
	if target == nil || !strings.Contains(target.Reactions, "❤️") {
		t.Errorf("expected ❤️ reaction on m1, got reactions=%q", target.Reactions)
	}
	// The tapback text itself must NOT be stored as a standalone message.
	if got, _ := store.GetMessageByID("t1"); got != nil {
		t.Errorf("tapback message should not be stored as a regular message")
	}

	// Plain text is not a tapback.
	if applied, _ := store.ApplyTapback(&Message{ConversationID: "c1", Body: "see you then", TimestampMS: 3000}); applied {
		t.Error("plain text should not be treated as a tapback")
	}

	// A tapback whose quoted text matches nothing is not applied (caller keeps it).
	if applied, _ := store.ApplyTapback(&Message{ConversationID: "c1", Body: `Liked "nonexistent message"`, TimestampMS: 4000}); applied {
		t.Error("tapback with no matching target should not be applied")
	}

	// Truncated quote (long original) matches by prefix.
	mustUpsert(&Message{MessageID: "m2", ConversationID: "c1", Body: "This is a much longer message that iMessage truncates", TimestampMS: 5000})
	applied2, _ := store.ApplyTapback(&Message{ConversationID: "c1", SenderNumber: "+15551234567", Body: "Laughed at “This is a much longer message that…”", TimestampMS: 6000})
	if !applied2 {
		t.Error("expected truncated-quote tapback to match the original by prefix")
	}

	// Guard against false positives: a NON-truncated quote must match a message
	// in full. A user who literally types `Loved "hi"` must not have it silently
	// converted just because some earlier message starts with "hi".
	mustUpsert(&Message{MessageID: "m3", ConversationID: "c1", Body: "hi there, how are you?", TimestampMS: 7000})
	appliedFP, _ := store.ApplyTapback(&Message{ConversationID: "c1", SenderNumber: "+15551234567", Body: `Loved "hi"`, TimestampMS: 8000})
	if appliedFP {
		t.Error("a non-truncated quote must require an exact match, not a prefix match")
	}

	// Regression: a tapback on a message that ends in a period must still match.
	// The quoted text carries the trailing `.`, so a non-truncated comparison
	// must not strip it (it previously did, leaking the tapback through as the
	// literal text `Loved "see you then."`).
	mustUpsert(&Message{MessageID: "m4", ConversationID: "c1", Body: "see you then.", TimestampMS: 9000})
	appliedDot, _ := store.ApplyTapback(&Message{ConversationID: "c1", SenderNumber: "+15551234567", Body: `Loved "see you then."`, TimestampMS: 10000})
	if !appliedDot {
		t.Error("expected a tapback on a period-terminated message to match exactly")
	}
	if target, _ := store.GetMessageByID("m4"); target == nil || !strings.Contains(target.Reactions, "❤️") {
		t.Errorf("expected ❤️ reaction on m4 (period-terminated), got %v", target)
	}
}

func TestRepairTapbacks(t *testing.T) {
	store := newTestStore(t)
	must := func(m *Message) {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}
	must(&Message{MessageID: "a", ConversationID: "c1", Body: "great idea", TimestampMS: 1000, IsFromMe: true})
	must(&Message{MessageID: "b", ConversationID: "c1", SenderNumber: "+1555", Body: `Loved "great idea"`, TimestampMS: 2000})
	must(&Message{MessageID: "c", ConversationID: "c1", Body: "a normal reply", TimestampMS: 3000})
	must(&Message{MessageID: "d", ConversationID: "c1", SenderNumber: "+1555", Body: `Liked "no such message"`, TimestampMS: 4000})         // no target
	must(&Message{MessageID: "g", ConversationID: "c1", SenderNumber: "+1777", Body: `Laughed at "Loved "great idea""`, TimestampMS: 2500}) // a reaction to a reaction
	// Stored out of order: the like came first, and was taken back.
	must(&Message{MessageID: "e", ConversationID: "c1", SenderNumber: "+1555", Body: `Removed a like from "great idea"`, TimestampMS: 6000})
	must(&Message{MessageID: "f", ConversationID: "c1", SenderNumber: "+1555", Body: `Liked "great idea"`, TimestampMS: 5000})

	// v0.2.9's search table holds a copy of every text.
	if _, err := store.db.Exec(`CREATE VIRTUAL TABLE messages_fts USING fts5(message_id UNINDEXED, body); INSERT INTO messages_fts(message_id, body) SELECT message_id, body FROM messages`); err != nil {
		t.Fatal(err)
	}

	n, err := store.RepairTapbacks()
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	var kept, stale int
	if err := store.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(message_id IN ('b', 'e', 'f')), 0) FROM messages_fts`).Scan(&kept, &stale); err != nil || kept != 4 || stale != 0 {
		t.Errorf("old search table holds %d texts, %d of them deleted, %v; want 4 and 0", kept, stale, err)
	}
	if n != 3 {
		t.Errorf("repaired = %d, want 3", n)
	}
	// The matched tapback rows are gone, and their reactions live on the target.
	for _, id := range []string{"b", "e", "f"} {
		if got, _ := store.GetMessageByID(id); got != nil {
			t.Errorf("converted tapback message %s should be deleted", id)
		}
		var remembered int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM deleted_message_tombstones WHERE message_id = ?`, id).Scan(&remembered); err != nil || remembered != 1 {
			t.Errorf("deletion of %s is remembered %d times, %v", id, remembered, err)
		}
	}
	if target, _ := store.GetMessageByID("a"); target == nil || !strings.Contains(target.Reactions, "❤️") || strings.Contains(target.Reactions, "👍") {
		t.Errorf("reactions = %+v, want only ❤️", target)
	}
	// The unmatched tapbacks and normal messages are untouched.
	for _, id := range []string{"c", "d", "g"} {
		if got, _ := store.GetMessageByID(id); got == nil {
			t.Errorf("%s should be kept as a normal message", id)
		}
	}
}

func TestTapbacksSkipSignalAndWhatsAppLiteralTexts(t *testing.T) {
	for _, platform := range []string{"signal", "whatsapp"} {
		t.Run(platform, func(t *testing.T) {
			store := newTestStore(t)
			conv := platform + ":+15551234567"
			targetID := platform + ":1000"
			literalID := platform + ":2000"

			if err := store.UpsertMessage(&Message{
				MessageID:      targetID,
				ConversationID: conv,
				Body:           "see you at 8",
				TimestampMS:    1000,
				Status:         "received",
				SourcePlatform: platform,
				SourceID:       "1000",
			}); err != nil {
				t.Fatal(err)
			}

			literalTapback := &Message{
				MessageID:      literalID,
				ConversationID: conv,
				Body:           `Loved "see you at 8"`,
				TimestampMS:    2000,
				Status:         "sent",
				IsFromMe:       true,
				SourcePlatform: platform,
				SourceID:       "2000",
			}
			if applied, err := store.ApplyTapback(literalTapback); err != nil || applied {
				t.Fatalf("ApplyTapback(%s) = (%v, %v), want (false, nil)", platform, applied, err)
			}
			if err := store.UpsertMessage(literalTapback); err != nil {
				t.Fatal(err)
			}

			if n, err := store.RepairTapbacks(); err != nil || n != 0 {
				t.Fatalf("RepairTapbacks() = (%d, %v), want (0, nil)", n, err)
			}

			kept, err := store.GetMessageByID(literalID)
			if err != nil || kept == nil || kept.Body != `Loved "see you at 8"` {
				t.Fatalf("%s literal text deleted or altered by RepairTapbacks: %+v, err=%v", platform, kept, err)
			}
			target, err := store.GetMessageByID(targetID)
			if err != nil || target == nil || target.Reactions != "" {
				t.Fatalf("%s target message unexpectedly gained reactions: %+v, err=%v", platform, target, err)
			}
		})
	}
}

// The first start after v0.2.9 can be cut off after the reactions are stored
// and before the texts are deleted. The next start must end up the same.
func TestRepairTapbacksAfterACutOffStart(t *testing.T) {
	seed := func(t *testing.T) *Store {
		store := newTestStore(t)
		for i, m := range []*Message{
			{MessageID: "a", Body: "great idea", IsFromMe: true},
			{MessageID: "like-back", SenderNumber: "+1555", Body: `Removed a like from "great idea"`, TimestampMS: 6000},
			{MessageID: "like", SenderNumber: "+1555", Body: `Liked "great idea"`, TimestampMS: 5000},
			{MessageID: "love", SenderNumber: "+1555", Body: `Loved "great idea"`, TimestampMS: 2000},
			{MessageID: "love-2", SenderNumber: "+1777", Body: `Loved "great idea"`, TimestampMS: 3000},
			{MessageID: "plain", SenderNumber: "+1555", Body: "see you then", TimestampMS: 4000},
		} {
			m.ConversationID = "c1"
			if m.TimestampMS == 0 {
				m.TimestampMS = int64(1000 + i)
			}
			if err := store.UpsertMessage(m); err != nil {
				t.Fatal(err)
			}
		}
		return store
	}
	state := func(t *testing.T, store *Store) string {
		messages, err := store.GetMessagesByConversation("c1", 10)
		if err != nil {
			t.Fatal(err)
		}
		var rows []string
		for _, m := range messages {
			rows = append(rows, m.MessageID+" "+m.Body+" "+m.Reactions)
		}
		return strings.Join(rows, "; ")
	}
	whole := seed(t)
	if n, err := whole.RepairTapbacks(); err != nil || n != 4 {
		t.Fatalf("undisturbed repair = %d, %v, want 4", n, err)
	}
	want := state(t, whole)

	cut := seed(t)
	if _, err := cut.db.Exec(`CREATE TRIGGER cut_off BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT, 'cut off'); END`); err != nil {
		t.Fatal(err)
	}
	if n, err := cut.RepairTapbacks(); err != nil || n != 0 {
		t.Fatalf("cut-off repair = %d, %v, want nothing finished", n, err)
	}
	if got := state(t, cut); !strings.Contains(got, "great idea [{") || !strings.Contains(got, "Loved") {
		t.Fatalf("cut-off state = %q, want the reactions stored and the texts still there", got)
	}
	if _, err := cut.db.Exec(`DROP TRIGGER cut_off`); err != nil {
		t.Fatal(err)
	}
	if n, err := cut.RepairTapbacks(); err != nil || n != 4 {
		t.Fatalf("next repair = %d, %v, want 4", n, err)
	}
	if got := state(t, cut); got != want {
		t.Fatalf("after a cut-off start:\n%q\nundisturbed:\n%q", got, want)
	}
}
