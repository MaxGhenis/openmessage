package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSignalMessagesEditedAtUsesItsIndex(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+signalMessagesEditedAtQuery, "c", ",1,")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	// Without it, an edit that names an edit reads the whole chat.
	if !strings.Contains(strings.Join(plan, "\n"), "idx_messages_signal_edits (conversation_id=?)") {
		t.Errorf("query plan doesn't use idx_messages_signal_edits:\n%s", strings.Join(plan, "\n"))
	}
}

// An edit's time stays with its message when another copy of the message is
// stored, and it names that message only by the whole time and in its own chat.
func TestSignalEditTimesNameTheirMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	original := func(id, conversation string) *Message {
		return &Message{MessageID: id, ConversationID: conversation, SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal", Body: "A"}
	}
	edited := original("signal:1000", "signal:+1")
	edited.Body, edited.Edited = "B", true
	if err := store.UpsertSignalEdit(edited, 61_000); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(original("signal:1000", "signal:+1")); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:1000", 121_000); err != nil {
		t.Fatal(err)
	}
	other := original("signal:other", "signal:+2")
	if err := store.UpsertSignalEdit(other, 61_000); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:missing", 61_000); err != nil {
		t.Fatalf("a missing message: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = New(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, tc := range []struct {
		at   int64
		want string
	}{{61_000, "signal:1000"}, {121_000, "signal:1000"}, {1_000, ""}, {21_000, ""}} {
		got, err := store.SignalMessagesEditedAt("signal:+1", tc.at)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, m := range got {
			ids = append(ids, m.MessageID)
		}
		if strings.Join(ids, " ") != tc.want {
			t.Errorf("edited at %d: %q, want %q", tc.at, ids, tc.want)
		}
	}
}

func TestSignalQuotedMessageID(t *testing.T) {
	const me, taylor, taylorACI, chat = "+15551230000", "+15551234567", "11111111-2222-3333-4444-555555555555", "signal:+15551234567"
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, m := range []*Message{
		{MessageID: "signal:0a", ConversationID: chat, SenderNumber: taylor},
		{MessageID: "signal:0b", ConversationID: chat, SenderNumber: taylorACI},
		{MessageID: "signal:1000", ConversationID: chat, SenderNumber: me, IsFromMe: true},
		{MessageID: "signal:2000", ConversationID: chat, IsFromMe: true},
		{MessageID: "signal:3000", ConversationID: "signal-group:g", SenderNumber: me, IsFromMe: true},
		{MessageID: "signal:4000", ConversationID: chat, SenderNumber: "+15559990000", IsFromMe: true},
		{MessageID: "signal:5000", ConversationID: "signal-group:g", IsFromMe: true},
		{MessageID: "signal:missing-edit:0c", ConversationID: chat, SenderNumber: taylor},
	} {
		m.SourcePlatform = "signal"
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	for id, at := range map[string]int64{"signal:0a": 61_000, "signal:missing-edit:0c": 71_000} {
		if err := store.AddSignalEditTime(id, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		ids     []string
		authors []string
		at      int64
		want    string
	}{
		{"mine", []string{"signal:1000"}, []string{me}, 1_000, "signal:1000"},
		{"mine, stored without its sender", []string{"signal:2000"}, []string{me}, 2_000, "signal:2000"},
		{"mine, in another chat", []string{"signal:3000"}, []string{me}, 3_000, ""},
		{"mine, in another chat and stored without its sender", []string{"signal:5000"}, []string{me}, 5_000, ""},
		{"mine, from an account I used before", []string{"signal:4000"}, []string{me}, 4_000, ""},
		{"Taylor's, by the second ID it can have", []string{"signal:gone", "signal:0a"}, []string{taylor}, 1_000, "signal:0a"},
		{"Taylor's, stored under their account ID", []string{"signal:0b"}, []string{taylor, taylorACI}, 1_000, "signal:0b"},
		{"Taylor's, when only mine is stored", []string{"signal:2000"}, []string{taylor}, 2_000, ""},
		{"Taylor's, by the time of its edit", nil, []string{taylor}, 61_000, "signal:0a"},
		{"mine, when Taylor edited then", nil, []string{me}, 61_000, ""},
		{"Taylor's edit, whose message hasn't arrived", nil, []string{taylor}, 71_000, ""},
	} {
		got, err := store.SignalQuotedMessageID(chat, tc.ids, tc.authors, tc.authors[0] == me, tc.at)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A database from before edit times were kept gains the column, and its
// messages start with none.
func TestSignalEditTimesColumnIsAddedToAnOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{MessageID: "signal:1000", ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal", Body: "A"}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP INDEX idx_messages_signal_edits", "ALTER TABLE messages DROP COLUMN signal_edit_times"} {
		if _, err := store.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = New(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var times string
	if err := store.db.QueryRow("SELECT signal_edit_times FROM messages WHERE message_id = 'signal:1000'").Scan(&times); err != nil {
		t.Fatal(err)
	}
	if times != "" {
		t.Errorf("edit times = %q, want none", times)
	}
	if err := store.AddSignalEditTime("signal:1000", 61_000); err != nil {
		t.Fatal(err)
	}
	got, err := store.SignalMessagesEditedAt("signal:+1", 61_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].MessageID != "signal:1000" {
		t.Errorf("edited at 61000: %v, want signal:1000", got)
	}
}

// When live holds a message under another ID than Desktop's copy, the startup
// cleanup must keep live's edit, even when Desktop's copy has longer text.
func TestSignalStartupCleanupKeepsALiveEditOverDesktopsCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertArchivedMessage(&Message{MessageID: "signal:desktop-copy",
		ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal",
		Body: "the longer text Desktop kept"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{MessageID: "signal:1000", ConversationID: "signal:+1",
		SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal", Body: "C", Edited: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, err := store.GetMessageByID("signal:1000"); err != nil || got == nil || got.Body != "C" {
		t.Fatalf("live edit after restart = %+v, %v; want C", got, err)
	}
	if got, _ := store.GetMessageByID("signal:desktop-copy"); got != nil {
		t.Fatalf("Desktop's copy survived the cleanup: %+v", got)
	}
}

// waitingSignalEdit is an edit of a message sent at 1000 that isn't stored yet.
func waitingSignalEdit(sender string, mine bool) *Message {
	return &Message{MessageID: signalStandInPrefix + "e", ConversationID: "signal:+1", SenderNumber: sender, IsFromMe: mine,
		TimestampMS: 1_000, SourcePlatform: "signal", Body: "after the edit", Edited: true}
}

// Whatever stores a message, it takes the edit that came first, with its time
// and the replies to it. A message sent from OpenMessage has no sender, and is
// stored at the time it was confirmed.
func TestSignalMessageTakesItsWaitingEdit(t *testing.T) {
	for name, write := range map[string]func(*Store, *Message) error{
		"live":    (*Store).UpsertMessage,
		"archive": (*Store).UpsertArchivedMessage,
		"direct":  func(s *Store, m *Message) error { return s.RecordOutgoingMessage(m, "") },
		"outbox":  (*Store).RecordConfirmedSend,
	} {
		t.Run(name, func(t *testing.T) {
			store, err := New(filepath.Join(t.TempDir(), "messages.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			edit := waitingSignalEdit("+2", true)
			if err := store.UpsertSignalEdit(edit, 61_000); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertMessage(&Message{MessageID: "signal:reply", ConversationID: "signal:+1", SenderNumber: "+1",
				TimestampMS: 70_000, SourcePlatform: "signal", Body: "reply", ReplyToID: edit.MessageID}); err != nil {
				t.Fatal(err)
			}
			if err := write(store, &Message{MessageID: "signal:1000", ConversationID: "signal:+1", IsFromMe: true,
				TimestampMS: 5_000, Status: "sent", SourcePlatform: "signal", Body: "before"}); err != nil {
				t.Fatal(err)
			}
			found, err := store.SearchMessages("after the edit", "", 10)
			if err != nil || len(found) != 1 || found[0].MessageID != "signal:1000" || !found[0].Edited || found[0].TimestampMS != 5_000 {
				t.Errorf("search = %+v, %v; want only the message, edited", found, err)
			}
			if times, err := store.SignalMessagesEditedAt("signal:+1", 61_000); err != nil || len(times) != 1 || times[0].MessageID != "signal:1000" {
				t.Errorf("edited at 61000: %+v, %v; want only the message", times, err)
			}
			if reply, err := store.GetMessageByID("signal:reply"); err != nil || reply.ReplyToID != "signal:1000" {
				t.Errorf("reply = %+v, %v; want it to link to the message", reply, err)
			}
		})
	}
}

// If the waiting edit can't be removed, the message isn't stored either, so
// both are tried again.
func TestSignalMessageAndItsWaitingEditMoveTogether(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	edit := waitingSignalEdit("+1", false)
	if err := store.UpsertSignalEdit(edit, 61_000); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER keep BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT, 'kept'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{MessageID: "signal:0a", ConversationID: "signal:+1", SenderNumber: "+1",
		TimestampMS: 1_000, SourcePlatform: "signal", Body: "before"}); err == nil {
		t.Error("the message was stored without an error")
	}
	if m, err := store.GetMessageByID("signal:0a"); err != nil || m != nil {
		t.Errorf("message = %+v, %v; want none", m, err)
	}
	if times, err := store.SignalMessagesEditedAt("signal:+1", 61_000); err != nil || len(times) != 1 || times[0].MessageID != edit.MessageID {
		t.Errorf("edited at 61000: %+v, %v; want the waiting edit", times, err)
	}
}

// Older versions stored a waiting edit without its time. It replaces the text
// of a message that has no edit, but not that of a recorded edit.
func TestSignalWaitingEditWithoutATime(t *testing.T) {
	for _, tc := range []struct {
		editedMS int64
		want     string
	}{{0, "after the edit"}, {61_000, "stored"}} {
		store, err := New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		message := &Message{MessageID: "signal:0a", ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: 1_000, SourcePlatform: "signal", Body: "stored"}
		if err := store.UpsertSignalEdit(message, tc.editedMS); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(waitingSignalEdit("+1", false)); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(message); err != nil {
			t.Fatal(err)
		}
		messages, err := store.GetMessagesByConversation("signal:+1", 10)
		if err != nil || len(messages) != 1 || messages[0].Body != tc.want {
			t.Errorf("edited at %d: %+v, %v; want only %q", tc.editedMS, messages, err, tc.want)
		}
	}
}

// A message sent from OpenMessage and confirmed at the time an edit names isn't
// the one it names.
func TestSignalEditIgnoresTheTimeASendWasConfirmed(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertMessage(&Message{MessageID: "signal:500", ConversationID: "signal:+1", IsFromMe: true,
		TimestampMS: 1_000, SourcePlatform: "signal", Body: "another"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalEdit(waitingSignalEdit("+2", true), 61_000); err != nil {
		t.Fatal(err)
	}
	if m, err := store.GetMessageByID("signal:500"); err != nil || m.Body != "another" || m.Edited {
		t.Errorf("message = %+v, %v; want it as it was", m, err)
	}
}

// A message that takes a waiting edit has both their reactions, one from each
// person, and an older list from Signal Desktop doesn't replace them.
func TestSignalWaitingEditKeepsItsReactions(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	edit := waitingSignalEdit("+1", false)
	edit.TimestampMS = 61_000 // names an edit made then
	message := &Message{MessageID: "signal:0a", ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: 1_000,
		SourcePlatform: "signal", Body: "before", Reactions: `[{"emoji":"👍","count":2,"actors":["+3","+4"]}]`}
	if err := store.UpsertSignalEdit(edit, 121_000); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(message); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateMessageReactionsWithServerTS(edit.MessageID, 130_000, func(string) (string, bool, error) {
		return `[{"emoji":"😂","count":2,"actors":["+4","+5"]}]`, true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:0a", 61_000); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReplaceSignalDesktopReactions("signal:0a", `[{"emoji":"👍","count":1,"actors":["+3"]}]`, 125_000); err != nil {
		t.Fatal(err)
	}
	want := `[{"emoji":"👍","count":1,"actors":["+3"]},{"emoji":"😂","count":2,"actors":["+4","+5"]}]`
	messages, err := store.GetMessagesByConversation("signal:+1", 10)
	if err != nil || len(messages) != 1 || messages[0].Body != "after the edit" || messages[0].Reactions != want {
		t.Errorf("messages = %+v, %v; want one with reactions %s", messages, err, want)
	}
}
