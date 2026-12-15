package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSignalMessagesNamedByUsesItsIndexes(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+signalMessagesNamedByQuery, "c", 1, "c", ",1,", "c", ",1,", "c", "signal:1")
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
	// Without the edit and send indexes, every edit and reaction reads the whole chat.
	for _, index := range []string{"idx_messages_conv_ts (conversation_id=? AND timestamp_ms=?)", "idx_messages_signal_edits (conversation_id=?)", "idx_messages_signal_sends (conversation_id=?)"} {
		if !strings.Contains(strings.Join(plan, "\n"), index) {
			t.Errorf("query plan doesn't use %s:\n%s", index, strings.Join(plan, "\n"))
		}
	}
}

type signalCopy struct {
	body, reactions string
	edits           []int64
	sentAt          int64 // a send time, which isn't an edit
}

const copiesStart = int64(1_700_000_000_000)

// keptAfterRestart stores the copies of one message, reopens the store, and
// returns it with the copy the cleanup kept.
func keptAfterRestart(t *testing.T, copies map[string]signalCopy) (*Store, *Message) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	for id, c := range copies {
		if err := store.UpsertSignalSend(&Message{
			MessageID: id, ConversationID: "signal:+1", SenderNumber: "+1", TimestampMS: copiesStart, SourcePlatform: "signal",
			Body: c.body, Reactions: c.reactions, Edited: true,
		}, c.sentAt, c.edits...); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = New(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	kept, err := store.GetMessagesByConversation("signal:+1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 {
		t.Fatalf("kept %d copies", len(kept))
	}
	return store, kept[0]
}

// Two copies of one message can each have some of its edits. The cleanup at
// startup keeps the copy with the latest one, even if its text is shorter or
// it knows of fewer edits, and keeps the other copies' edit times with it.
func TestStartupKeepsTheCopyWithTheLatestSignalEdit(t *testing.T) {
	const s = copiesStart
	store, kept := keptAfterRestart(t, map[string]signalCopy{
		"signal:a": {body: "a longer text from earlier edits", edits: []int64{s + 500, s + 1_000, s + 2_000}},
		"signal:b": {body: "the latest", edits: []int64{s + 1_500, s + 3_000}},
		"signal:c": {body: "the longest text, from an edit whose time isn't known"},
	})
	if kept.Body != "the latest" {
		t.Fatalf("kept %q", kept.Body)
	}
	// A later edit that names an edit only the deleted copy knew of still finds it.
	named, err := store.SignalMessagesNamedBy("signal:+1", s+500)
	if err != nil {
		t.Fatal(err)
	}
	if len(named) != 1 || named[0].MessageID != kept.MessageID {
		t.Errorf("an edit naming %d finds %d messages", s+500, len(named))
	}
	if times, err := store.SignalEditTimes(kept.MessageID); err != nil || len(times) == 0 || times[0] != s+3_000 {
		t.Errorf("latest edit is %v, %v", times, err)
	}
}

// Copies that have the same latest edit show the same text, so the cleanup
// keeps the one with reactions, however many earlier edits the other knows.
func TestStartupKeepsTheReactedCopyWhenTheLatestEditsMatch(t *testing.T) {
	const s = copiesStart
	_, kept := keptAfterRestart(t, map[string]signalCopy{
		"signal:a": {body: "C", edits: []int64{s + 60_000, s + 120_000}},
		"signal:b": {body: "C", edits: []int64{s + 120_000}, reactions: `[{"emoji":"👍","count":1}]`},
	})
	if kept.MessageID != "signal:b" {
		t.Errorf("kept %s, not the copy with the reaction", kept.MessageID)
	}
}

// A send time is when Signal says a message was sent, which can differ from the
// time it was stored with. It names the message but isn't an edit.
func TestASignalSendTimeIsNotAnEdit(t *testing.T) {
	const s = copiesStart
	store, kept := keptAfterRestart(t, map[string]signalCopy{
		"signal:a": {body: "OK", edits: []int64{s + 3_000}, sentAt: s + 12_000},
		"signal:b": {body: "Actually, Tuesday", edits: []int64{s + 3_000, s + 7_000}},
	})
	if kept.Body != "Actually, Tuesday" {
		t.Fatalf("kept %q, whose send time is later than the other's edit", kept.Body)
	}
	named, err := store.SignalMessagesNamedBy("signal:+1", s+12_000)
	if err != nil || len(named) != 1 {
		t.Fatalf("the send time names %d messages, %v", len(named), err)
	}
	// An edit made before the send time still applies.
	m := &Message{MessageID: "signal:send", ConversationID: "signal:+2", SenderNumber: "+1", TimestampMS: s, SourcePlatform: "signal", Body: "OK"}
	if err := store.UpsertSignalSend(m, s+10_000); err != nil {
		t.Fatal(err)
	}
	if _, err := store.editMessageAt(m.MessageID, "B", s+5_000); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetMessageByID(m.MessageID); err != nil || got == nil || got.Body != "B" {
		t.Errorf("after an edit at %d, the message is %+v, %v", s+5_000, got, err)
	}
}
