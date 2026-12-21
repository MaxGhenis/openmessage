package db

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/v2keys"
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
	if err := store.UpsertSignalEdit(edited, 61_000, true); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(original("signal:1000", "signal:+1")); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:1000", 121_000); err != nil {
		t.Fatal(err)
	}
	other := original("signal:other", "signal:+2")
	if err := store.UpsertSignalEdit(other, 61_000, true); err != nil {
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
		{MessageID: "signal:0r", ConversationID: chat, SenderNumber: taylor, SourceID: "received:0r"},
	} {
		m.SourcePlatform = "signal"
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	for id, at := range map[string]int64{"signal:0a": 61_000, "signal:missing-edit:0c": 71_000, "signal:0r": 81_000} {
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
		{"Taylor's, stored only with a received: source ID", []string{"signal:0r"}, []string{taylor}, 1_000, ""},
		{"Taylor's, received: row with an edit time", nil, []string{taylor}, 81_000, ""},
		{"Taylor's, by edit time even when a received: row collides on direct ID", []string{"signal:0r"}, []string{taylor}, 61_000, "signal:0a"},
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

func TestSetSignalReplyToIfUnresolved(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, m := range []*Message{
		{MessageID: "signal:target", ConversationID: "signal:+1", SenderNumber: "+1", Body: "target", TimestampMS: 1_000, SourcePlatform: "signal", SourceID: "1000"},
		{MessageID: "signal:other", ConversationID: "signal:+1", SenderNumber: "+1", Body: "other", TimestampMS: 1_500, SourcePlatform: "signal", SourceID: "1500"},
		{MessageID: "signal:rec", ConversationID: "signal:+1", SenderNumber: "+1", Body: "received-only", TimestampMS: 1_600, SourcePlatform: "signal", SourceID: "received:rec"},
		{MessageID: "signal:reply", ConversationID: "signal:+1", SenderNumber: "+1", Body: "reply", TimestampMS: 2_000, Reactions: `[{"emoji":"👍","count":1}]`, SourcePlatform: "signal"},
		{MessageID: "signal:dangling", ConversationID: "signal:+1", SenderNumber: "+1", Body: "dangling", TimestampMS: 2_500, ReplyToID: "signal:nonexistent-legacy-hash", SourcePlatform: "signal"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	// Self-link must be rejected.
	if changed, err := store.SetSignalReplyToIfUnresolved("signal:reply", "signal:reply"); err != nil || changed {
		t.Fatalf("self-link = (%v, %v), want (false, nil)", changed, err)
	}
	// Target marked received: must be rejected atomically even if resolved earlier.
	if changed, err := store.SetSignalReplyToIfUnresolved("signal:reply", "signal:rec"); err != nil || changed {
		t.Fatalf("received: target = (%v, %v), want (false, nil)", changed, err)
	}
	got, err := store.GetMessageByID("signal:reply")
	if err != nil || got == nil || got.ReplyToID != "" {
		t.Fatalf("after rejected attempts: %+v, %v", got, err)
	}

	// Intervening live reaction update before setting reply_to_id must survive,
	// and SetSignalReplyToIfUnresolved must not touch the reactions column at all.
	if _, err := store.UpdateMessageReactions("signal:reply", func(string) (string, bool, error) {
		return `[{"emoji":"🔥","count":2}]`, true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		CREATE TEMP TRIGGER no_touch_reactions
		BEFORE UPDATE OF reactions ON messages
		BEGIN
			SELECT RAISE(ABORT, 'reactions column updated');
		END`); err != nil {
		t.Fatal(err)
	}
	changed, err := store.SetSignalReplyToIfUnresolved("signal:reply", "signal:target")
	if err != nil || !changed {
		t.Fatalf("SetSignalReplyToIfUnresolved = (%v, %v), want (true, nil)", changed, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER no_touch_reactions`); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetMessageByID("signal:reply")
	if err != nil || got == nil {
		t.Fatalf("after SetSignalReplyToIfUnresolved: %+v, %v", got, err)
	}
	if got.ReplyToID != "signal:target" {
		t.Fatalf("ReplyToID = %q, want signal:target", got.ReplyToID)
	}
	if got.Reactions != `[{"emoji":"🔥","count":2}]` {
		t.Fatalf("Reactions = %q, want live update preserved", got.Reactions)
	}

	// Valid existing reply_to_id must not be overwritten.
	if changed, err := store.SetSignalReplyToIfUnresolved("signal:reply", "signal:other"); err != nil || changed {
		t.Fatalf("overwrite valid link = (%v, %v), want (false, nil)", changed, err)
	}
	got, err = store.GetMessageByID("signal:reply")
	if err != nil || got == nil || got.ReplyToID != "signal:target" {
		t.Fatalf("after second SetSignalReplyToIfUnresolved: %+v, %v", got, err)
	}

	// Dangling legacy hash must be replaced when a valid target exists.
	if changed, err := store.SetSignalReplyToIfUnresolved("signal:dangling", "signal:target"); err != nil || !changed {
		t.Fatalf("replace dangling link = (%v, %v), want (true, nil)", changed, err)
	}
	got, err = store.GetMessageByID("signal:dangling")
	if err != nil || got == nil || got.ReplyToID != "signal:target" {
		t.Fatalf("dangling after repair = %+v, %v", got, err)
	}

	// Pre-existing stored self-link must also be repaired when a valid target exists.
	if _, err := store.db.Exec(`UPDATE messages SET reply_to_id = message_id WHERE message_id = 'signal:dangling'`); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.SetSignalReplyToIfUnresolved("signal:dangling", "signal:target"); err != nil || !changed {
		t.Fatalf("repair self-link = (%v, %v), want (true, nil)", changed, err)
	}
	got, err = store.GetMessageByID("signal:dangling")
	if err != nil || got == nil || got.ReplyToID != "signal:target" {
		t.Fatalf("self-link after repair = %+v, %v", got, err)
	}

	// Live UpsertSignalMessage and UpsertSignalEdit must atomically strip
	// ReplyToID when the target was deleted between lookup and persistence, or
	// points to a received: row, a missing-edit row, or itself.
	for _, tc := range []struct {
		id, replyTo, want string
	}{
		{"signal:live-rec-target", "signal:rec", ""},
		{"signal:live-self", "signal:live-self", ""},
		{"signal:live-missing-edit", "signal:missing-edit:xyz", ""},
		{"signal:live-deleted-target", "signal:deleted-between-lookup-and-write", ""},
		{"signal:live-valid-target", "signal:target", "signal:target"},
	} {
		if err := store.UpsertSignalMessage(&Message{
			MessageID: tc.id, ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "live", TimestampMS: 3_000, ReplyToID: tc.replyTo, SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
		saved, err := store.GetMessageByID(tc.id)
		if err != nil || saved == nil {
			t.Fatalf("%s = %+v, %v", tc.id, saved, err)
		}
		if saved.ReplyToID != tc.want {
			t.Fatalf("UpsertSignalMessage(%s) ReplyToID = %q, want %q", tc.id, saved.ReplyToID, tc.want)
		}
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:live-edit-deleted-target", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "edited", TimestampMS: 3_500, Edited: true, ReplyToID: "signal:deleted-between-lookup-and-write", SourcePlatform: "signal",
	}, 3_600, true); err != nil {
		t.Fatal(err)
	}
	editedSaved, err := store.GetMessageByID("signal:live-edit-deleted-target")
	if err != nil || editedSaved == nil || editedSaved.ReplyToID != "" {
		t.Fatalf("UpsertSignalEdit with deleted target = %+v, %v; want empty ReplyToID", editedSaved, err)
	}

	// Conflict updates: once an existing row's reply target disappears, both
	// UpsertSignalMessage and UpsertSignalEdit must clear the stale ReplyToID
	// instead of preserving it via ON CONFLICT DO UPDATE; valid existing links
	// remain intact on replay with an empty incoming quote.
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:live-valid-target", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "replayed without quote", TimestampMS: 3_000, ReplyToID: "", SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	if stillValid, err := store.GetMessageByID("signal:live-valid-target"); err != nil || stillValid == nil || stillValid.ReplyToID != "signal:target" {
		t.Fatalf("valid existing ReplyToID after empty-quote replay = %+v, %v; want signal:target", stillValid, err)
	}
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:live-edit-conflict", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "before edit", TimestampMS: 3_200, ReplyToID: "signal:target", SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM messages WHERE message_id = 'signal:target'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:live-valid-target", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "replayed after target deleted", TimestampMS: 3_000, ReplyToID: "signal:target", SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	if clearedMsg, err := store.GetMessageByID("signal:live-valid-target"); err != nil || clearedMsg == nil || clearedMsg.ReplyToID != "" {
		t.Fatalf("UpsertSignalMessage conflict after target deleted = %+v, %v; want empty ReplyToID", clearedMsg, err)
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:live-edit-conflict", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "edited after target deleted", TimestampMS: 3_200, Edited: true, ReplyToID: "signal:target", SourcePlatform: "signal",
	}, 3_700, true); err != nil {
		t.Fatal(err)
	}
	if clearedEdit, err := store.GetMessageByID("signal:live-edit-conflict"); err != nil || clearedEdit == nil || clearedEdit.ReplyToID != "" {
		t.Fatalf("UpsertSignalEdit conflict after target deleted = %+v, %v; want empty ReplyToID", clearedEdit, err)
	}

	// CompleteSignalMissingEditPlaceholder must reject a missing target without
	// deleting the placeholder.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:keep-me", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "edit history only", TimestampMS: 4_000, Edited: true, SourcePlatform: "signal", SourceID: "missing-edit:keep-me",
	}, 4_500, true); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteSignalMissingEditPlaceholder("signal:missing-edit:keep-me", "signal:does-not-exist"); err == nil {
		t.Fatal("CompleteSignalMissingEditPlaceholder(missing target) = nil, want error")
	}
	if keptPH, err := store.GetMessageByID("signal:missing-edit:keep-me"); err != nil || keptPH == nil {
		t.Fatalf("placeholder was deleted despite missing target: %+v, %v", keptPH, err)
	}

	// Incoming received-only relocation must preserve transcript metadata and
	// live signal_reaction_server_ts, and SetSignalReplyToIfUnresolvedForSource
	// must route deferred received-only quotes to the relocated row.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:parent-for-reloc", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "parent", TimestampMS: 5_000, SourcePlatform: "signal", SourceID: "parent-for-reloc",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "voice note", TimestampMS: 5_100, SourcePlatform: "signal", SourceID: "received:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET transcript = 'hello world', transcribed_at = 5150, transcript_model = 'whisper', signal_reaction_server_ts = 5200 WHERE message_id = 'signal:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "genuine live text", TimestampMS: 5_100, SourcePlatform: "signal", SourceID: "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
	}); err != nil {
		t.Fatal(err)
	}
	// Deferred received-only quote targeting the original ID after concurrent
	// live relocation must attach to the relocated row, never the genuine row.
	if changed, err := store.SetSignalReplyToIfUnresolvedForSource(
		"signal:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
		"received:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
		"signal:parent-for-reloc",
	); err != nil || !changed {
		t.Fatalf("SetSignalReplyToIfUnresolvedForSource(relocated) = (%v, %v), want (true, nil)", changed, err)
	}
	if genRow, err := store.GetMessageByID("signal:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111"); err != nil || genRow == nil || genRow.ReplyToID != "" {
		t.Fatalf("genuine row after deferred received-only quote = %+v, %v; want empty ReplyToID", genRow, err)
	}
	relRow, err := store.GetMessageByID("signal:received:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111")
	if err != nil || relRow == nil || relRow.Transcript != "hello world" || relRow.TranscribedAtMS != 5150 || relRow.TranscriptModel != "whisper" || relRow.ReplyToID != "signal:parent-for-reloc" {
		t.Fatalf("relocated row metadata/reply = %+v, %v", relRow, err)
	}
	var relServerTS int64
	if err := store.db.QueryRow(`SELECT signal_reaction_server_ts FROM messages WHERE message_id = 'signal:received:aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111'`).Scan(&relServerTS); err != nil || relServerTS != 5200 {
		t.Fatalf("relocated signal_reaction_server_ts = (%d, %v), want 5200", relServerTS, err)
	}

	// UpsertSignalDesktopMessage must atomically read and merge the live
	// placeholder state (preserving concurrent edits and MentionsMe removal),
	// transfer edit history, delete the placeholder, and never let a fresh-insert
	// Desktop call overwrite newer live reactions.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:concurrent-ph", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "latest concurrent edit without mention", TimestampMS: 6_000, Edited: true, MentionsMe: false,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:concurrent-ph",
	}, 6_200, true); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:missing-edit:concurrent-ph", 6_100); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:desktop-orig-6000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "original with @me", TimestampMS: 6_000, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "desktop-orig-6000",
	}, "+1", nil, true, "", "", "", "signal:missing-edit:concurrent-ph", "", 0, 0); err != nil {
		t.Fatal(err)
	}
	gotMerged, err := store.GetMessageByID("signal:desktop-orig-6000")
	if err != nil || gotMerged == nil || gotMerged.Body != "latest concurrent edit without mention" || !gotMerged.Edited || gotMerged.MentionsMe {
		t.Fatalf("UpsertSignalDesktopMessage placeholder merge = %+v, %v; want edited body with MentionsMe=false", gotMerged, err)
	}
	if gonePH, err := store.GetMessageByID("signal:missing-edit:concurrent-ph"); err != nil || gonePH != nil {
		t.Fatalf("concurrent placeholder not deleted: %+v, %v", gonePH, err)
	}
	if byEdit, err := store.SignalMessagesEditedAt("signal:+1", 6_200); err != nil || len(byEdit) != 1 || byEdit[0].MessageID != "signal:desktop-orig-6000" {
		t.Fatalf("SignalMessagesEditedAt(6200) = %+v, %v", byEdit, err)
	}
	// UpsertSignalMissingEditPlaceholder must detect an already-arrived original
	// inside the transaction and avoid inserting a duplicate placeholder.
	if existingID, err := store.UpsertSignalMissingEditPlaceholder(&Message{
		MessageID: "signal:missing-edit:raced-orig", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "raced edit", TimestampMS: 6_000, Edited: true,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:raced-orig",
	}, 6_250, true, nil); err != nil || existingID != "signal:desktop-orig-6000" {
		t.Fatalf("UpsertSignalMissingEditPlaceholder(original exists) = (%q, %v), want (%q, nil)", existingID, err, "signal:desktop-orig-6000")
	}
	if ghostPH, err := store.GetMessageByID("signal:missing-edit:raced-orig"); err != nil || ghostPH != nil {
		t.Fatalf("raced placeholder was inserted despite existing original: %+v, %v", ghostPH, err)
	}
	// An unedited live replay of the already-edited row must preserve both its
	// edited body and edited MentionsMe=false flag.
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:desktop-orig-6000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "original with @me", TimestampMS: 6_000, MentionsMe: true, Edited: false,
		Status: "received", SourcePlatform: "signal", SourceID: "desktop-orig-6000",
	}); err != nil {
		t.Fatal(err)
	}
	if gotReplay, err := store.GetMessageByID("signal:desktop-orig-6000"); err != nil || gotReplay == nil ||
		gotReplay.Body != "latest concurrent edit without mention" || gotReplay.MentionsMe {
		t.Fatalf("unedited live replay reversed edited MentionsMe/body: %+v, %v", gotReplay, err)
	}
	// UpdateExistingSignalEdit must return ErrMessageNotFound and never
	// resurrect a completed placeholder.
	if err := store.UpdateExistingSignalEdit(&Message{
		MessageID: "signal:missing-edit:concurrent-ph", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "stale concurrent edit", TimestampMS: 6_000, Edited: true,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:concurrent-ph",
	}, 6_300, true); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("UpdateExistingSignalEdit(deleted placeholder) = %v, want ErrMessageNotFound", err)
	}
	if ghost, err := store.GetMessageByID("signal:missing-edit:concurrent-ph"); err != nil || ghost != nil {
		t.Fatalf("UpdateExistingSignalEdit resurrected deleted placeholder: %+v, %v", ghost, err)
	}

	// Concurrent live row with newer reaction timestamp must not be overwritten
	// by a Desktop call that passed non-empty msg.Reactions as a fresh insert.
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:race-rx-7000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "hello", TimestampMS: 7_000, Reactions: `[{"emoji":"🔥"}]`,
		Status: "received", SourcePlatform: "signal", SourceID: "race-rx-7000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 9000 WHERE message_id = 'signal:race-rx-7000'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:race-rx-7000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "hello", TimestampMS: 7_000, Reactions: `[{"emoji":"👍"}]`,
		Status: "received", SourcePlatform: "signal", SourceID: "race-rx-7000",
	}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍"}]`, 8000, 0); err != nil {
		t.Fatal(err)
	}
	if gotRx, err := store.GetMessageByID("signal:race-rx-7000"); err != nil || gotRx == nil || gotRx.Reactions != `[{"emoji":"🔥"}]` {
		t.Fatalf("fresh-insert Desktop upsert overwrote newer live reactions: %+v, %v", gotRx, err)
	}

	// Older placeholder reactions must not reverse a newer live reaction removal
	// (empty reactions JSON with higher signal_reaction_server_ts) on either
	// live completion or Desktop completion.
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:newer-removal-7500", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "orig", TimestampMS: 7_500, Reactions: "",
		Status: "received", SourcePlatform: "signal", SourceID: "newer-removal-7500",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 9800 WHERE message_id = 'signal:newer-removal-7500'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:older-rx", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "edited body", TimestampMS: 7_500, Edited: true, Reactions: `[{"emoji":"👍"}]`,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:older-rx",
	}, 7_600, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 8000 WHERE message_id = 'signal:missing-edit:older-rx'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalMessageCompletingPlaceholder(&Message{
		MessageID: "signal:newer-removal-7500", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "orig", TimestampMS: 7_500,
		Status: "received", SourcePlatform: "signal", SourceID: "newer-removal-7500",
	}, "signal:missing-edit:older-rx", true); err != nil {
		t.Fatal(err)
	}
	if gotNewerRm, err := store.GetMessageByID("signal:newer-removal-7500"); err != nil || gotNewerRm == nil || gotNewerRm.Reactions != "" {
		t.Fatalf("older placeholder reactions reversed newer live removal: %+v, %v", gotNewerRm, err)
	}

	// Placeholder whose live reaction was removed (empty JSON with newer serverTS)
	// must not be reversed by stale nonempty Desktop reactions.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:rx-removed", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "edited after reaction removed", TimestampMS: 8_000, Edited: true, Reactions: "",
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:rx-removed",
	}, 8_100, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 9500 WHERE message_id = 'signal:missing-edit:rx-removed'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:desktop-orig-8000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "original", TimestampMS: 8_000, Reactions: `[{"emoji":"👍"}]`,
		Status: "received", SourcePlatform: "signal", SourceID: "desktop-orig-8000",
	}, "+1", nil, true, "", "", "", "signal:missing-edit:rx-removed", `[{"emoji":"👍"}]`, 8500, 0); err != nil {
		t.Fatal(err)
	}
	if gotRm, err := store.GetMessageByID("signal:desktop-orig-8000"); err != nil || gotRm == nil || gotRm.Reactions != "" {
		t.Fatalf("stale Desktop reactions reversed placeholder reaction removal: %+v, %v", gotRm, err)
	}

	// Senderless Desktop upsert must not overwrite an identified outgoing row
	// inside the write transaction, and a concurrent identified import from
	// another account must redirect to its conflictFallbackID instead.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:9000", ConversationID: "signal:+1", SenderNumber: "+15559990000",
		Body: "identified original", TimestampMS: 9_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "9000",
	}); err != nil {
		t.Fatal(err)
	}
	skipRes, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:9000", ConversationID: "signal:+1", SenderNumber: "",
		Body: "senderless overwrite", TimestampMS: 9_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "9000",
	}, "", nil, true, "", "", "", "", "", 0, 0)
	if err != nil || !skipRes.Skipped {
		t.Fatalf("senderless UpsertSignalDesktopMessage = (%+v, %v), want Skipped=true", skipRes, err)
	}
	redirRes, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:9000", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "second account concurrent msg", TimestampMS: 9_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "9000",
	}, "+15551112222", []string{"+15551112222"}, true, "", "signal:9000:bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222", "", "", "", 0, 0)
	if err != nil || redirRes.Skipped || redirRes.FinalMessageID != "signal:9000:bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222" {
		t.Fatalf("concurrent second-account UpsertSignalDesktopMessage = (%+v, %v), want redirect", redirRes, err)
	}
	if keptOrig, err := store.GetMessageByID("signal:9000"); err != nil || keptOrig == nil || keptOrig.Body != "identified original" || keptOrig.SenderNumber != "+15559990000" {
		t.Fatalf("concurrent Desktop upsert overwrote identified outgoing row: %+v, %v", keptOrig, err)
	}
	if gotRedir, err := store.GetMessageByID("signal:9000:bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"); err != nil || gotRedir == nil || gotRedir.Body != "second account concurrent msg" {
		t.Fatalf("redirected second-account row = %+v, %v", gotRedir, err)
	}

	// Reverse-order placeholder completion: even when caller prefetched empty
	// placeholderID, UpsertSignalDesktopMessage must discover and merge a
	// matching missing-edit placeholder inside tx.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:reverse-ph", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "reverse race edited body", TimestampMS: 9_500, Edited: true,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:reverse-ph",
	}, 9_600, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:desktop-orig-9500", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "original 9500", TimestampMS: 9_500,
		Status: "received", SourcePlatform: "signal", SourceID: "desktop-orig-9500",
	}, "+1", nil, true, "", "", "", "", "", 0, 0); err != nil {
		t.Fatal(err)
	}
	if gotRev, err := store.GetMessageByID("signal:desktop-orig-9500"); err != nil || gotRev == nil || gotRev.Body != "reverse race edited body" || !gotRev.Edited {
		t.Fatalf("reverse-order placeholder discovery in tx failed: %+v, %v", gotRev, err)
	}
	if goneRev, err := store.GetMessageByID("signal:missing-edit:reverse-ph"); err != nil || goneRev != nil {
		t.Fatalf("reverse-order placeholder not deleted: %+v, %v", goneRev, err)
	}

	// UpsertSignalMissingEditPlaceholder must detect drifted numeric originals
	// AND chained edits whose signal_edit_times match the target timestamp.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:10000", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "drifted edited original", TimestampMS: 10_400, IsFromMe: true, Edited: true,
		Status: "sent", SourcePlatform: "signal", SourceID: "10000",
	}, 10_800, true); err != nil {
		t.Fatal(err)
	}
	if hitDrifted, err := store.UpsertSignalMissingEditPlaceholder(&Message{
		MessageID: "signal:missing-edit:drifted-check", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "should hit drifted", TimestampMS: 10_000, IsFromMe: true, Edited: true,
		Status: "sent", SourcePlatform: "signal", SourceID: "missing-edit:drifted-check",
	}, 10_900, true, nil); err != nil || hitDrifted != "signal:10000" {
		t.Fatalf("UpsertSignalMissingEditPlaceholder(drifted original) = (%q, %v), want signal:10000", hitDrifted, err)
	}
	if hitChained, err := store.UpsertSignalMissingEditPlaceholder(&Message{
		MessageID: "signal:missing-edit:chained-check", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "should hit chained edit", TimestampMS: 10_800, IsFromMe: true, Edited: true,
		Status: "sent", SourcePlatform: "signal", SourceID: "missing-edit:chained-check",
	}, 11_000, true, nil); err != nil || hitChained != "signal:10000" {
		t.Fatalf("UpsertSignalMissingEditPlaceholder(chained edit) = (%q, %v), want signal:10000", hitChained, err)
	}

	// UpsertSignalOutgoingMessage must atomically redirect to conflictFallbackID
	// when another conversation or account occupies signal:<ts>.
	outMsg := &Message{
		MessageID: "signal:10000", ConversationID: "signal:+2", SenderNumber: "+15551112222",
		Body: "concurrent cross-chat send", TimestampMS: 10_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "10000",
	}
	if err := store.UpsertSignalOutgoingMessage(outMsg, []string{"+15551112222"}, "signal:10000:cccc3333cccc3333cccc3333cccc3333cccc3333", "", true); err != nil {
		t.Fatal(err)
	}
	if outMsg.MessageID != "signal:10000:cccc3333cccc3333cccc3333cccc3333cccc3333" {
		t.Fatalf("UpsertSignalOutgoingMessage did not redirect on concurrent cross-chat conflict: %+v", outMsg)
	}
	if origChat1, err := store.GetMessageByID("signal:10000"); err != nil || origChat1 == nil || origChat1.ConversationID != "signal:+1" {
		t.Fatalf("concurrent outgoing upsert overwrote other chat's numeric row: %+v, %v", origChat1, err)
	}

	// UpsertSignalOutgoingMessage must revalidate the final fallback destination
	// and reject incompatible occupants instead of overwriting them.
	if err := store.UpsertSignalOutgoingMessage(&Message{
		MessageID: "signal:10000", ConversationID: "signal:+3", SenderNumber: "+15553334444",
		Body: "should fail occupied fallback", TimestampMS: 10_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "10000",
	}, []string{"+15553334444"}, "signal:10000:cccc3333cccc3333cccc3333cccc3333cccc3333", "", true); err == nil {
		t.Fatal("UpsertSignalOutgoingMessage overwrote incompatible occupied fallback, want error")
	}
	if keptFB, err := store.GetMessageByID("signal:10000:cccc3333cccc3333cccc3333cccc3333cccc3333"); err != nil || keptFB == nil || keptFB.ConversationID != "signal:+2" {
		t.Fatalf("occupied fallback was mutated: %+v, %v", keptFB, err)
	}

	// UpsertSignalOutgoingMessage for signal:T1 whose confirmation TimestampMS
	// drifted to T2 must NOT discover or consume a missing-edit placeholder at T2,
	// and must preserve concurrent Desktop-edited text inside the transaction.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:for-t2", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "edit for T2", TimestampMS: 12_400, IsFromMe: true, Edited: true,
		Status: "sent", SourcePlatform: "signal", SourceID: "missing-edit:for-t2",
	}, 12_900, true); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:12000", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "desktop edited T1", TimestampMS: 12_400, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "12000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalOutgoingMessage(&Message{
		MessageID: "signal:12000", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "original unedited T1 replay", TimestampMS: 12_400, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "12000",
	}, []string{"+15551112222"}, "", "", true); err != nil {
		t.Fatal(err)
	}
	if gotT1, err := store.GetMessageByID("signal:12000"); err != nil || gotT1 == nil || gotT1.Body != "desktop edited T1" {
		t.Fatalf("UpsertSignalOutgoingMessage(drifted T1) = %+v, %v; want preserved Desktop edit without consuming T2 placeholder", gotT1, err)
	}
	if keptT2PH, err := store.GetMessageByID("signal:missing-edit:for-t2"); err != nil || keptT2PH == nil {
		t.Fatalf("drifted T1 replay consumed T2 missing-edit placeholder: %+v, %v", keptT2PH, err)
	}

	// Concurrent genuine outgoing Desktop import colliding with a received-only
	// outgoing row at the same local ID must redirect to conflictFallbackID
	// instead of merging into the received-only row.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:local:rec-out-collide", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "received-only outgoing", TimestampMS: 13_000, IsFromMe: true, Status: "sent",
		Reactions: `[{"emoji":"🔥"}]`, SourcePlatform: "signal", SourceID: "received:local:rec-out-collide",
	}); err != nil {
		t.Fatal(err)
	}
	genOutRes, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:local:rec-out-collide", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "genuine outgoing", TimestampMS: 13_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "local:rec-out-collide",
	}, "+15551112222", []string{"+15551112222"}, true, "", "signal:13000:dddd4444dddd4444dddd4444dddd4444dddd4444", "", "", "", 0, 13_100)
	if err != nil || genOutRes.Skipped || genOutRes.FinalMessageID != "signal:13000:dddd4444dddd4444dddd4444dddd4444dddd4444" {
		t.Fatalf("genuine outgoing vs received-only outgoing = (%+v, %v), want redirect", genOutRes, err)
	}
	if keptRecOut, err := store.GetMessageByID("signal:local:rec-out-collide"); err != nil || keptRecOut == nil || keptRecOut.Body != "received-only outgoing" {
		t.Fatalf("received-only outgoing row was overwritten by genuine import: %+v, %v", keptRecOut, err)
	}
	if gotGenOut, err := store.GetMessageByID("signal:13000:dddd4444dddd4444dddd4444dddd4444dddd4444"); err != nil || gotGenOut == nil || gotGenOut.Reactions != "" {
		t.Fatalf("redirected genuine outgoing row inherited received-only reactions: %+v, %v", gotGenOut, err)
	}
	var desktopEditedCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_desktop_edited WHERE message_id = 'signal:13000:dddd4444dddd4444dddd4444dddd4444dddd4444'`).Scan(&desktopEditedCount); err != nil || desktopEditedCount != 1 {
		t.Fatalf("signal_desktop_edited count = (%d, %v), want 1", desktopEditedCount, err)
	}

	// Senderless genuine outgoing Desktop import colliding with a concurrent
	// received-only outgoing row must redirect via receivedOutgoingFallbackID
	// instead of silently skipping.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:local:senderless-rec-out", ConversationID: "signal:+1", SenderNumber: "",
		Body: "received-only senderless outgoing", TimestampMS: 13_500, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "received:local:senderless-rec-out",
	}); err != nil {
		t.Fatal(err)
	}
	senderlessGenRes, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:local:senderless-rec-out", ConversationID: "signal:+1", SenderNumber: "",
		Body: "genuine senderless outgoing", TimestampMS: 13_500, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "local:senderless-rec-out",
	}, "", nil, true, "", "", "signal:13500:eeee5555eeee5555eeee5555eeee5555eeee5555", "", "", 0, 0)
	if err != nil || senderlessGenRes.Skipped || senderlessGenRes.FinalMessageID != "signal:13500:eeee5555eeee5555eeee5555eeee5555eeee5555" {
		t.Fatalf("senderless genuine outgoing vs received-only = (%+v, %v), want redirect", senderlessGenRes, err)
	}
	if gotSenderlessGen, err := store.GetMessageByID("signal:13500:eeee5555eeee5555eeee5555eeee5555eeee5555"); err != nil || gotSenderlessGen == nil || gotSenderlessGen.Body != "genuine senderless outgoing" {
		t.Fatalf("redirected senderless genuine row = %+v, %v", gotSenderlessGen, err)
	}

	// Incoming live replay must preserve a Desktop-edited row's body (marked in
	// signal_desktop_edited), and relocating a received: row carrying a
	// signal_desktop_edited marker must move the marker to the relocated ID
	// without leaking it onto the genuine replacement at oldID.
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:in-desktop-edited-14000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "desktop edited incoming body", TimestampMS: 14_000, Status: "received",
		SourcePlatform: "signal", SourceID: "in-desktop-edited-14000",
	}, "+1", nil, true, "", "", "", "", "", 0, 14_100); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalIncomingMessageAndConversation(&Message{
		MessageID: "signal:in-desktop-edited-14000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "unedited incoming live replay", TimestampMS: 14_000, Status: "received",
		SourcePlatform: "signal", SourceID: "in-desktop-edited-14000",
	}, nil, "", true); err != nil {
		t.Fatal(err)
	}
	if gotInDE, err := store.GetMessageByID("signal:in-desktop-edited-14000"); err != nil || gotInDE == nil || gotInDE.Body != "desktop edited incoming body" {
		t.Fatalf("incoming live replay overwrote Desktop-edited row: %+v, %v", gotInDE, err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:ffff6666ffff6666ffff6666ffff6666ffff6666", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "received-only edited body", TimestampMS: 14_500, Status: "received",
		SourcePlatform: "signal", SourceID: "received:ffff6666ffff6666ffff6666ffff6666ffff6666",
	}, "+1", nil, false, "", "", "", "", "", 0, 14_600); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:ffff6666ffff6666ffff6666ffff6666ffff6666", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "genuine incoming body", TimestampMS: 14_500, Status: "received",
		SourcePlatform: "signal", SourceID: "ffff6666ffff6666ffff6666ffff6666ffff6666",
	}); err != nil {
		t.Fatal(err)
	}
	var oldMark, newMark int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_desktop_edited WHERE message_id = 'signal:ffff6666ffff6666ffff6666ffff6666ffff6666'`).Scan(&oldMark); err != nil || oldMark != 0 {
		t.Fatalf("signal_desktop_edited leaked to genuine replacement at oldID: count=%d, err=%v", oldMark, err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_desktop_edited WHERE message_id = 'signal:received:ffff6666ffff6666ffff6666ffff6666ffff6666'`).Scan(&newMark); err != nil || newMark != 1 {
		t.Fatalf("signal_desktop_edited was not transferred to relocated ID: count=%d, err=%v", newMark, err)
	}

	// Stale replayed nearby reaction add (serverTS <= last_server_ts) against a
	// retired redirect (removed=1) must be rejected and must not reactivate it,
	// while a genuinely newer add (serverTS > last_server_ts) may re-apply.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:nearby-stale-target", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "nearby target", TimestampMS: 15_000, SourcePlatform: "signal", SourceID: "nearby-stale-target",
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:nearby-stale-target", 15_100, "signal:+1", 15_050, "+1", "+2", "👍", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1}]`, true, nil }, nil,
	); err != nil || !changed {
		t.Fatalf("initial nearby reaction add = (%v, %v), want (true, nil)", changed, err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 15_050, "+1", "+2", 15_200,
		func(string, string) (string, bool, bool, error) { return "", true, true, nil },
	); err != nil || !handled || !changed {
		t.Fatalf("nearby reaction remove = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:nearby-stale-target", 15_100, "signal:+1", 15_050, "+1", "+2", "👍", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1}]`, true, nil }, nil,
	); err != nil || changed {
		t.Fatalf("stale replayed nearby add = (%v, %v), want (false, nil)", changed, err)
	}
	var retiredFlag int
	if err := store.db.QueryRow(`SELECT removed FROM signal_nearby_reaction_targets WHERE conversation_id = 'signal:+1' AND target_timestamp = 15050 AND target_author = '+1' AND actor_id = '+2'`).Scan(&retiredFlag); err != nil || retiredFlag != 1 {
		t.Fatalf("stale replayed nearby add reactivated redirect: removed=%d, err=%v", retiredFlag, err)
	}
	if gotStale, err := store.GetMessageByID("signal:nearby-stale-target"); err != nil || gotStale == nil || gotStale.Reactions != "" {
		t.Fatalf("stale replayed nearby add re-planted reaction: %+v, %v", gotStale, err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:nearby-stale-target", 15_300, "signal:+1", 15_050, "+1", "+2", "❤️", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"❤️","count":1}]`, true, nil }, nil,
	); err != nil || !changed {
		t.Fatalf("newer nearby reaction re-add = (%v, %v), want (true, nil)", changed, err)
	}
	if err := store.db.QueryRow(`SELECT removed FROM signal_nearby_reaction_targets WHERE conversation_id = 'signal:+1' AND target_timestamp = 15050 AND target_author = '+1' AND actor_id = '+2'`).Scan(&retiredFlag); err != nil || retiredFlag != 0 {
		t.Fatalf("newer nearby re-add did not reactivate redirect: removed=%d, err=%v", retiredFlag, err)
	}
	// Replaying the older removal (15_200) after the newer re-add (15_300) must
	// NOT erase the newer reaction.
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 15_050, "+1", "+2", 15_200,
		func(string, string) (string, bool, bool, error) { return "", true, true, nil },
	); err != nil || !handled || changed {
		t.Fatalf("stale replayed nearby remove = (%v, %v, %v), want (true, false, nil)", handled, changed, err)
	}
	if gotAfterStaleRm, err := store.GetMessageByID("signal:nearby-stale-target"); err != nil || gotAfterStaleRm == nil || gotAfterStaleRm.Reactions != `[{"emoji":"❤️","count":1}]` {
		t.Fatalf("stale replayed remove erased newer reaction: %+v, %v", gotAfterStaleRm, err)
	}
	// Exact-target transition with a stale replayed add (serverTS <= last_server_ts)
	// after a retired redirect must also be rejected.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:exact-arrived-15050", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "exact target arrived", TimestampMS: 15_050, SourcePlatform: "signal", SourceID: "exact-arrived-15050",
	}); err != nil {
		t.Fatal(err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 15_050, "+1", "+2", 15_400,
		func(string, string) (string, bool, bool, error) { return "", true, true, nil },
	); err != nil || !handled || !changed {
		t.Fatalf("newer nearby remove before exact transition = (%v, %v, %v)", handled, changed, err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:exact-arrived-15050", 15_100, "signal:+1", 15_050, "+1", "+2", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1}]`, true, nil }, nil,
	); err != nil || changed {
		t.Fatalf("stale replayed add on exact target = (%v, %v), want (false, nil)", changed, err)
	}
	if gotExact, err := store.GetMessageByID("signal:exact-arrived-15050"); err != nil || gotExact == nil || gotExact.Reactions != "" {
		t.Fatalf("stale add bypassed retired redirect onto exact target: %+v, %v", gotExact, err)
	}

	// Placeholder vs Desktop edit timestamp ordering:
	// (a) An older placeholder edit must NOT overwrite a newer Desktop edit,
	//     leaving Edited=false so later Desktop rescans can still update it.
	// (b) A newer placeholder edit MUST overwrite an older Desktop edit.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:older-than-desktop", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "older live edit", TimestampMS: 16_000, Edited: true, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:older-than-desktop",
	}, 16_100, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:desktop-newer-16000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "newer desktop edit", TimestampMS: 16_000, MentionsMe: false,
		Status: "received", SourcePlatform: "signal", SourceID: "desktop-newer-16000",
	}, "+1", nil, true, "", "", "", "signal:missing-edit:older-than-desktop", "", 0, 16_500); err != nil {
		t.Fatal(err)
	}
	if gotNewerDesk, err := store.GetMessageByID("signal:desktop-newer-16000"); err != nil || gotNewerDesk == nil ||
		gotNewerDesk.Body != "newer desktop edit" || gotNewerDesk.Edited || gotNewerDesk.MentionsMe {
		t.Fatalf("older placeholder overwrote newer Desktop edit: %+v, %v", gotNewerDesk, err)
	}
	if byEdit, err := store.SignalMessagesEditedAt("signal:+1", 16_100); err != nil || len(byEdit) != 1 || byEdit[0].MessageID != "signal:desktop-newer-16000" {
		t.Fatalf("SignalMessagesEditedAt(16100) = %+v, %v", byEdit, err)
	}
	if byDesk, err := store.SignalMessagesEditedAt("signal:+1", 16_500); err != nil || len(byDesk) != 0 {
		t.Fatalf("SignalMessagesEditedAt(desktop 16500) = %+v, %v; want none", byDesk, err)
	}
	var storedDeskEditTS int64
	if err := store.db.QueryRow(`SELECT edit_ts FROM signal_desktop_edited WHERE message_id = 'signal:desktop-newer-16000'`).Scan(&storedDeskEditTS); err != nil || storedDeskEditTS != 16_500 {
		t.Fatalf("signal_desktop_edited.edit_ts = (%d, %v), want 16500", storedDeskEditTS, err)
	}
	// An out-of-order older Desktop snapshot (16_200 < 16_500) must NOT
	// overwrite the newer Desktop edit body.
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:desktop-newer-16000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "stale older desktop snapshot", TimestampMS: 16_000, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "desktop-newer-16000",
	}, "+1", nil, true, "", "", "", "", "", 0, 16_200); err != nil {
		t.Fatal(err)
	}
	if gotAfterStaleDesk, err := store.GetMessageByID("signal:desktop-newer-16000"); err != nil || gotAfterStaleDesk == nil ||
		gotAfterStaleDesk.Body != "newer desktop edit" || gotAfterStaleDesk.MentionsMe {
		t.Fatalf("older Desktop snapshot overwrote newer Desktop edit: %+v, %v", gotAfterStaleDesk, err)
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:newer-than-desktop", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "newer live edit", TimestampMS: 17_000, Edited: true, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:newer-than-desktop",
	}, 17_800, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:desktop-older-17000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "older desktop edit", TimestampMS: 17_000, MentionsMe: false,
		Status: "received", SourcePlatform: "signal", SourceID: "desktop-older-17000",
	}, "+1", nil, true, "", "", "", "signal:missing-edit:newer-than-desktop", "", 0, 17_500); err != nil {
		t.Fatal(err)
	}
	if gotNewerLive, err := store.GetMessageByID("signal:desktop-older-17000"); err != nil || gotNewerLive == nil ||
		gotNewerLive.Body != "newer live edit" || !gotNewerLive.Edited || !gotNewerLive.MentionsMe {
		t.Fatalf("newer placeholder did not beat older Desktop edit: %+v, %v", gotNewerLive, err)
	}

	// UpsertSignalOutgoingMessage targeting a local row concurrently
	// reclassified as received: must return ErrSignalOutgoingReceivedConflict
	// and leave the received-only row untouched.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:local:reclassified-rec", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "received-only body", TimestampMS: 18_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "received:local:reclassified-rec",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalOutgoingMessage(&Message{
		MessageID: "signal:local:reclassified-rec", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "live genuine send", TimestampMS: 18_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "local:reclassified-rec",
	}, []string{"+15551112222"}, "signal:18000:aaaa9999aaaa9999aaaa9999aaaa9999aaaa9999", "", true); !errors.Is(err, ErrSignalOutgoingReceivedConflict) {
		t.Fatalf("UpsertSignalOutgoingMessage(reclassified received local) = %v, want ErrSignalOutgoingReceivedConflict", err)
	}
	if keptRec, err := store.GetMessageByID("signal:local:reclassified-rec"); err != nil || keptRec == nil || keptRec.SourceID != "received:local:reclassified-rec" || keptRec.Body != "received-only body" {
		t.Fatalf("reclassified received-only row was mutated: %+v, %v", keptRec, err)
	}
	// UpdateExistingSignalEdit targeting a row concurrently reclassified as
	// received: must return ErrMessageNotFound and never restore its old source_id.
	if err := store.UpdateExistingSignalEdit(&Message{
		MessageID: "signal:local:reclassified-rec", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "stale live edit", TimestampMS: 18_000, IsFromMe: true, Edited: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "local:reclassified-rec",
	}, 18_500, true); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("UpdateExistingSignalEdit(reclassified received) = %v, want ErrMessageNotFound", err)
	}
	if keptRec2, err := store.GetMessageByID("signal:local:reclassified-rec"); err != nil || keptRec2 == nil || keptRec2.SourceID != "received:local:reclassified-rec" || keptRec2.Body != "received-only body" {
		t.Fatalf("UpdateExistingSignalEdit mutated reclassified received-only row: %+v, %v", keptRec2, err)
	}

	// Exact-target transition must retain per-actor ordering protection:
	// nearby add at 100 -> exact replacement at 300 -> replay of add at 100
	// must be rejected so the exact target keeps the newer reaction.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:nearby-guard-orig", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "nearby orig", TimestampMS: 19_000, SourcePlatform: "signal", SourceID: "nearby-guard-orig",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:exact-guard-target", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "exact target", TimestampMS: 19_050, SourcePlatform: "signal", SourceID: "exact-guard-target",
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:nearby-guard-orig", 100, "signal:+1", 19_050, "+1", "+3", "👍", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1}]`, true, nil }, nil,
	); err != nil || !changed {
		t.Fatalf("nearby add at 100 = (%v, %v), want (true, nil)", changed, err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:exact-guard-target", 300, "signal:+1", 19_050, "+1", "+3", "🔥", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1}]`, true, nil },
		func(string, string) (string, bool, error) { return "", true, nil },
	); err != nil || !changed {
		t.Fatalf("exact replacement at 300 = (%v, %v), want (true, nil)", changed, err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:exact-guard-target", 100, "signal:+1", 19_050, "+1", "+3", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1}]`, true, nil }, nil,
	); err != nil || changed {
		t.Fatalf("stale replay at 100 after exact replacement at 300 = (%v, %v), want (false, nil)", changed, err)
	}
	if gotExact300, err := store.GetMessageByID("signal:exact-guard-target"); err != nil || gotExact300 == nil || gotExact300.Reactions != `[{"emoji":"🔥","count":1}]` {
		t.Fatalf("stale replay overwrote exact replacement reaction: %+v, %v", gotExact300, err)
	}

	// Direct removal received before its add (serverTS 300 -> delayed add at 100)
	// must persist a per-actor tombstone so the delayed add cannot resurrect it.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:rm-before-add-target", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "rm before add", TimestampMS: 19_500, SourcePlatform: "signal", SourceID: "rm-before-add-target",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-before-add-target", 300, "signal:+1", 19_500, "+1", "+4", "👍", false, false, true,
		func(string) (string, bool, error) { return "", false, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-before-add-target", 100, "signal:+1", 19_500, "+1", "+4", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1}]`, true, nil }, nil,
	); err != nil || changed {
		t.Fatalf("delayed add at 100 after removal at 300 = (%v, %v), want (false, nil)", changed, err)
	}
	if gotRmFirst, err := store.GetMessageByID("signal:rm-before-add-target"); err != nil || gotRmFirst == nil || gotRmFirst.Reactions != "" {
		t.Fatalf("delayed add resurrected reaction after prior removal: %+v, %v", gotRmFirst, err)
	}
	// A second newer removal on an already-retired record (100 -> 300) must
	// advance last_server_ts so a delayed add at 200 is still rejected.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:rm-advance-target", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "rm advance", TimestampMS: 19_600, SourcePlatform: "signal", SourceID: "rm-advance-target",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-advance-target", 100, "signal:+1", 19_600, "+1", "+5", "👍", false, false, true,
		func(string) (string, bool, error) { return "", false, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 19_600, "+1", "+5", 300,
		func(string, string) (string, bool, bool, error) { return "", false, true, nil },
	); err != nil || !handled || changed {
		t.Fatalf("second removal advancing tombstone = (%v, %v, %v), want (true, false, nil)", handled, changed, err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-advance-target", 200, "signal:+1", 19_600, "+1", "+5", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1}]`, true, nil }, nil,
	); err != nil || changed {
		t.Fatalf("delayed add at 200 after second removal at 300 = (%v, %v), want (false, nil)", changed, err)
	}

	// Live placeholder completion must compare against signal_desktop_edited.edit_ts
	// and preserve Desktop's newer body and MentionsMe=false when the placeholder
	// is older.
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:20000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "newer desktop edit 20500", TimestampMS: 20_000, MentionsMe: false,
		Status: "received", SourcePlatform: "signal", SourceID: "20000",
	}, "+1", nil, true, "", "", "", "", "", 0, 20_500); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:older-live-ph-20000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "older live placeholder 20100", TimestampMS: 20_000, Edited: true, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:older-live-ph-20000",
	}, 20_100, true); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:20000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "unedited original 20000", TimestampMS: 20_000, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "20000",
	}); err != nil {
		t.Fatal(err)
	}
	if gotLiveDesk, err := store.GetMessageByID("signal:20000"); err != nil || gotLiveDesk == nil ||
		gotLiveDesk.Body != "newer desktop edit 20500" || gotLiveDesk.Edited || gotLiveDesk.MentionsMe {
		t.Fatalf("live placeholder completion overwrote newer Desktop edit: %+v, %v", gotLiveDesk, err)
	}
	if goneOldPH, _ := store.GetMessageByID("signal:missing-edit:older-live-ph-20000"); goneOldPH != nil {
		t.Fatalf("older placeholder not cleaned up after live completion: %+v", goneOldPH)
	}

	// UpdateExistingSignalEdit must reject empty-to-identified sender transitions
	// so a stale edit selected from a senderless row cannot overwrite a row
	// concurrently assigned to a different account.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:21000", ConversationID: "signal:+1", SenderNumber: "+15559990000",
		Body: "assigned to other account", TimestampMS: 21_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "21000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateExistingSignalEdit(&Message{
		MessageID: "signal:21000", ConversationID: "signal:+1", SenderNumber: "",
		Body: "stale edit from senderless snapshot", TimestampMS: 21_000, IsFromMe: true, Edited: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "21000",
	}, 21_500, true); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("UpdateExistingSignalEdit(senderless -> identified) = %v, want ErrMessageNotFound", err)
	}
	if got21k, err := store.GetMessageByID("signal:21000"); err != nil || got21k == nil || got21k.Body != "assigned to other account" {
		t.Fatalf("UpdateExistingSignalEdit mutated row after sender assignment: %+v, %v", got21k, err)
	}

	// Three-way edit ordering: live edit at 21_200, live placeholder at 21_300,
	// and rejected Desktop edit at 21_400 — the rejected Desktop timestamp must
	// NOT suppress the newer live placeholder (21_300 > 21_200).
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:21200", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "live edit 21200", TimestampMS: 21_200, Edited: true,
		Status: "received", SourcePlatform: "signal", SourceID: "21200",
	}, 21_250, true); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:missing-edit:ph-21300", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "newer live placeholder 21300", TimestampMS: 21_200, Edited: true,
		Status: "received", SourcePlatform: "signal", SourceID: "missing-edit:ph-21300",
	}, 21_300, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:21200", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "rejected desktop edit 21400", TimestampMS: 21_200,
		Status: "received", SourcePlatform: "signal", SourceID: "21200",
	}, "+1", nil, true, "", "", "", "signal:missing-edit:ph-21300", "", 0, 21_400); err != nil {
		t.Fatal(err)
	}
	if got3Way, err := store.GetMessageByID("signal:21200"); err != nil || got3Way == nil || got3Way.Body != "newer live placeholder 21300" {
		t.Fatalf("rejected Desktop edit suppressed newer live placeholder: %+v, %v", got3Way, err)
	}

	// Desktop edit removing a photo caption (leaving "[Photo]") must survive
	// both an older Desktop snapshot and an unedited live replay carrying the
	// old caption, preserving MentionsMe=false as well.
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:22000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "[Photo]", TimestampMS: 22_000, MentionsMe: false,
		Status: "received", SourcePlatform: "signal", SourceID: "22000",
	}, "+1", nil, true, "", "", "", "", "", 0, 22_500); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:22000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "old caption before removal", TimestampMS: 22_000, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "22000",
	}, "+1", nil, true, "", "", "", "", "", 0, 22_100); err != nil {
		t.Fatal(err)
	}
	if gotCap1, err := store.GetMessageByID("signal:22000"); err != nil || gotCap1 == nil || gotCap1.Body != "[Photo]" || gotCap1.MentionsMe {
		t.Fatalf("older Desktop snapshot restored removed caption: %+v, %v", gotCap1, err)
	}
	if err := store.UpsertSignalMessage(&Message{
		MessageID: "signal:22000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "old caption from live replay", TimestampMS: 22_000, MentionsMe: true,
		Status: "received", SourcePlatform: "signal", SourceID: "22000",
	}); err != nil {
		t.Fatal(err)
	}
	if gotCap2, err := store.GetMessageByID("signal:22000"); err != nil || gotCap2 == nil || gotCap2.Body != "[Photo]" || gotCap2.MentionsMe {
		t.Fatalf("live replay restored removed caption: %+v, %v", gotCap2, err)
	}

	// In-transaction redirect target resolution: if a redirect moved to
	// signal:redir-exact-22500 before UpdateSignalMessageReactionsAndRedirect
	// began, a recordNearby call passing the stale guessed ID must atomically
	// update signal:redir-exact-22500 instead of splitting reactions.
	for _, m := range []*Message{
		{MessageID: "signal:redir-stale-22500", ConversationID: "signal:+1", SenderNumber: "+1", Body: "stale guess", TimestampMS: 22_400, SourcePlatform: "signal", SourceID: "redir-stale-22500"},
		{MessageID: "signal:redir-exact-22500", ConversationID: "signal:+1", SenderNumber: "+1", Body: "exact moved", TimestampMS: 22_500, SourcePlatform: "signal", SourceID: "redir-exact-22500"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:redir-exact-22500", 100, "signal:+1", 22_500, "+1", "+6", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+6"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:redir-stale-22500", 200, "signal:+1", 22_500, "+1", "+6", "🔥", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1,"actors":["+6"]}]`, true, nil }, nil,
	); err != nil || !changed {
		t.Fatalf("raced nearby write = (%v, %v), want (true, nil)", changed, err)
	}
	if gotStaleGuess, err := store.GetMessageByID("signal:redir-stale-22500"); err != nil || gotStaleGuess == nil || gotStaleGuess.Reactions != "" {
		t.Fatalf("raced nearby write mutated stale guessed row: %+v, %v", gotStaleGuess, err)
	}
	if gotMovedExact, err := store.GetMessageByID("signal:redir-exact-22500"); err != nil || gotMovedExact == nil || !strings.Contains(gotMovedExact.Reactions, "🔥") {
		t.Fatalf("raced nearby write did not update moved redirect target: %+v, %v", gotMovedExact, err)
	}

	// Mismatched direct removal (no prior redirect) against an active
	// Desktop-imported reaction must NOT write a removed=1 tombstone that
	// blocks a subsequent valid removal of the actual emoji.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:rm-mismatch-22600", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "desktop reaction target", TimestampMS: 22_600,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["+7"]}]`,
		SourcePlatform: "signal", SourceID: "rm-mismatch-22600",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-mismatch-22600", 100, "signal:+1", 22_600, "+1", "+7", "🔥", false, false, true,
		func(stored string) (string, bool, error) { return stored, false, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-mismatch-22600", 150, "signal:+1", 22_600, "+1", "+7", "👍", false, false, true,
		func(string) (string, bool, error) { return "", true, nil }, nil,
	); err != nil || !changed {
		t.Fatalf("valid removal after mismatched removal = (%v, %v), want (true, nil)", changed, err)
	}
	if gotAfterValidRm, err := store.GetMessageByID("signal:rm-mismatch-22600"); err != nil || gotAfterValidRm == nil || gotAfterValidRm.Reactions != "" {
		t.Fatalf("mismatched removal blocked valid removal: %+v, %v", gotAfterValidRm, err)
	}

	// Concurrent direct removal racing an add that just recorded a redirect to
	// signal:rm-race-b must resolve signal:rm-race-b inside tx instead of
	// stranding the reaction on B while writing a tombstone on A.
	for _, m := range []*Message{
		{MessageID: "signal:rm-race-a", ConversationID: "signal:+1", SenderNumber: "+1", Body: "race A", TimestampMS: 22_700, SourcePlatform: "signal", SourceID: "rm-race-a"},
		{MessageID: "signal:rm-race-b", ConversationID: "signal:+1", SenderNumber: "+1", Body: "race B", TimestampMS: 22_750, SourcePlatform: "signal", SourceID: "rm-race-b"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-race-b", 100, "signal:+1", 22_700, "+1", "+8", "👍", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+8"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-race-a", 200, "signal:+1", 22_700, "+1", "+8", "👍", false, false, true,
		func(string) (string, bool, error) { return "", true, nil }, nil,
	); err != nil || !changed {
		t.Fatalf("raced direct removal = (%v, %v), want (true, nil)", changed, err)
	}
	if gotRaceB, err := store.GetMessageByID("signal:rm-race-b"); err != nil || gotRaceB == nil || gotRaceB.Reactions != "" {
		t.Fatalf("raced direct removal stranded reaction on B: %+v, %v", gotRaceB, err)
	}

	// Desktop reaction refresh (serverTS=200 replacing 👍@100 with 🔥) must
	// reconcile signal_nearby_reaction_targets in the same tx so a later live
	// removal of 🔥@300 succeeds instead of failing an emoji mismatch.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:desk-rx-reconcile-22800", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "desktop rx reconcile", TimestampMS: 22_800, SourcePlatform: "signal", SourceID: "desk-rx-reconcile-22800",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:desk-rx-reconcile-22800", 100, "signal:+1", 22_800, "+1", "+9", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+9"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:desk-rx-reconcile-22800", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "desktop rx reconcile", TimestampMS: 22_800, SourcePlatform: "signal", SourceID: "desk-rx-reconcile-22800",
	}, "+1", nil, true, "", "", "", "", `[{"emoji":"🔥","count":1,"actors":["+9"]}]`, 200, 0); err != nil {
		t.Fatal(err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_800, "+1", "+9", 300,
		func(stored, prevEmoji string) (string, bool, bool, error) {
			if prevEmoji != "🔥" {
				return stored, false, false, nil
			}
			return "", true, true, nil
		},
	); err != nil || !handled || !changed {
		t.Fatalf("live removal of Desktop-replaced emoji = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}

	// Reversed order: guessed reaction targeting missing T lands on X, then
	// actor independently reacts directly to X (same emoji), then removal
	// targeting T arrives -> must retire T's redirect WITHOUT erasing X's reaction.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:indep-exact-22900", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "message X", TimestampMS: 22_900, SourcePlatform: "signal", SourceID: "indep-exact-22900",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:indep-exact-22900", 100, "signal:+1", 22_950, "+1", "+10", "👍", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+10"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:indep-exact-22900", 200, "signal:+1", 22_900, "+1", "+10", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+10"]}]`, false, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_950, "+1", "+10", 300,
		func(string, string) (string, bool, bool, error) { return "", true, true, nil },
	); err != nil || !handled || changed {
		t.Fatalf("removing guessed redirect while independent exact reaction exists = (%v, %v, %v), want (true, false, nil)", handled, changed, err)
	}
	if gotIndepX, err := store.GetMessageByID("signal:indep-exact-22900"); err != nil || gotIndepX == nil || !strings.Contains(gotIndepX.Reactions, "👍") {
		t.Fatalf("guessed removal erased independent exact reaction on X: %+v, %v", gotIndepX, err)
	}

	// Exact reaction A on X, then guessed reaction B targeting missing T lands
	// on X (replacing A). Removing B must restore A instead of leaving B visible;
	// a mismatched removal (emoji C) must not retire T's redirect.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:restore-x-22910", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "restore X", TimestampMS: 22_910, SourcePlatform: "signal", SourceID: "restore-x-22910",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:restore-x-22910", 100, "signal:+1", 22_910, "+1", "+11", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+11"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:restore-x-22910", 200, "signal:+1", 22_955, "+1", "+11", "🔥", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1,"actors":["+11"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	// Mismatched emoji removal must not retire T's redirect or alter X.
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_955, "+1", "+11", 250,
		func(stored, prevEmoji string) (string, bool, bool, error) {
			if prevEmoji != "🎉" {
				return stored, false, false, nil
			}
			return "", true, true, nil
		},
	); err != nil || !handled || changed {
		t.Fatalf("mismatched removal with surviving exact = (%v, %v, %v), want (true, false, nil)", handled, changed, err)
	}
	// Matching removal of 🔥 must retire T and restore 👍 on X.
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_955, "+1", "+11", 300,
		func(stored, prevEmoji string) (string, bool, bool, error) {
			if prevEmoji != "🔥" {
				return stored, false, false, nil
			}
			return "", true, true, nil
		},
	); err != nil || !handled || !changed {
		t.Fatalf("removing guessed 🔥 while exact 👍 exists = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}
	if gotRestored, err := store.GetMessageByID("signal:restore-x-22910"); err != nil || gotRestored == nil ||
		!strings.Contains(gotRestored.Reactions, "👍") || strings.Contains(gotRestored.Reactions, "🔥") {
		t.Fatalf("after removing guessed 🔥, X reactions = %+v, %v; want restored 👍 without 🔥", gotRestored, err)
	}

	// Retired guessed redirect on X + exact reaction on X + Desktop replaces
	// X's exact reaction with 🎉 -> Desktop reconciliation must NOT resurrect
	// the retired guessed redirect, so a subsequent live exact removal of 🎉
	// actually clears X's reaction.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:no-resurrect-22920", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "no resurrect X", TimestampMS: 22_920, SourcePlatform: "signal", SourceID: "no-resurrect-22920",
	}); err != nil {
		t.Fatal(err)
	}
	// 1) Guessed reaction on missing 22999 lands on X and is retired.
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:no-resurrect-22920", 100, "signal:+1", 22_999, "+1", "+12", "😮", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"😮","count":1,"actors":["+12"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_999, "+1", "+12", 150,
		func(string, string) (string, bool, bool, error) { return "", true, true, nil },
	); err != nil || !handled || !changed {
		t.Fatalf("retire guessed redirect = (%v, %v, %v)", handled, changed, err)
	}
	// 2) Exact reaction on X at 200, then Desktop replaces with 🎉 at 300.
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:no-resurrect-22920", 200, "signal:+1", 22_920, "+1", "+12", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+12"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:no-resurrect-22920", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "no resurrect X", TimestampMS: 22_920, SourcePlatform: "signal", SourceID: "no-resurrect-22920",
	}, "+1", nil, true, "", "", "", "", `[{"emoji":"🎉","count":1,"actors":["+12"]}]`, 300, 0); err != nil {
		t.Fatal(err)
	}
	// 3) Live exact removal of 🎉 at 400 must clear X cleanly (guessed 22999 stays retired).
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_920, "+1", "+12", 400,
		func(stored, prevEmoji string) (string, bool, bool, error) {
			if prevEmoji != "🎉" {
				return stored, false, false, nil
			}
			return "", true, true, nil
		},
	); err != nil || !handled || !changed {
		t.Fatalf("exact removal after Desktop replace with prior retired guess = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}
	if gotCleared, err := store.GetMessageByID("signal:no-resurrect-22920"); err != nil || gotCleared == nil || gotCleared.Reactions != "" {
		t.Fatalf("exact removal left resurrected reaction on X: %+v, %v", gotCleared, err)
	}

	// Desktop fresh insert completing a missing-edit placeholder with a newer
	// Desktop emoji must reconcile transferred placeholder reaction targets
	// (while keeping messages.signal_reaction_server_ts at the live watermark)
	// so later live removal of the Desktop emoji succeeds.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:missing-edit:22930", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "edited placeholder body", TimestampMS: 22_930, Edited: true,
		SourcePlatform: "signal", SourceID: "missing-edit:22930",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:missing-edit:22930", 100, "signal:+1", 22_930, "+1", "+13", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+13"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:orig-from-ph-22930", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "original body", TimestampMS: 22_930, SourcePlatform: "signal", SourceID: "orig-from-ph-22930",
	}, "+1", nil, true, "", "", "", "signal:missing-edit:22930", `[{"emoji":"🚀","count":1,"actors":["+13"]}]`, 250, 0); err != nil {
		t.Fatal(err)
	}
	var phCompletedTS int64
	if err := store.db.QueryRow(`SELECT signal_reaction_server_ts FROM messages WHERE message_id = 'signal:orig-from-ph-22930'`).Scan(&phCompletedTS); err != nil || phCompletedTS != 100 {
		t.Fatalf("placeholder-completed message live signal_reaction_server_ts = %d, %v; want 100", phCompletedTS, err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_930, "+1", "+13", 300,
		func(stored, prevEmoji string) (string, bool, bool, error) {
			if prevEmoji != "🚀" {
				return stored, false, false, nil
			}
			return "", true, true, nil
		},
	); err != nil || !handled || !changed {
		t.Fatalf("live removal of Desktop emoji after placeholder completion = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}
	if gotPHDone, err := store.GetMessageByID("signal:orig-from-ph-22930"); err != nil || gotPHDone == nil || gotPHDone.Reactions != "" {
		t.Fatalf("placeholder-completed reaction not cleared on live removal: %+v, %v", gotPHDone, err)
	}

	// Removal-before-add targeting missing T that resolves to nearby X must keep
	// is_exact=0 so Desktop replacement of an independent exact reaction on X
	// never reactivates T's tombstone.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:rm-before-nearby-22940", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "nearby rm-before-add X", TimestampMS: 22_940, SourcePlatform: "signal", SourceID: "rm-before-nearby-22940",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-before-nearby-22940", 100, "signal:+1", 22_998, "+1", "+14", "😮", false, false, false,
		func(stored string) (string, bool, error) { return stored, false, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:rm-before-nearby-22940", 200, "signal:+1", 22_940, "+1", "+14", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+14"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:rm-before-nearby-22940", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "nearby rm-before-add X", TimestampMS: 22_940, SourcePlatform: "signal", SourceID: "rm-before-nearby-22940",
	}, "+1", nil, true, "", "", "", "", `[{"emoji":"🎯","count":1,"actors":["+14"]}]`, 300, 0); err != nil {
		t.Fatal(err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_940, "+1", "+14", 400,
		func(stored, prevEmoji string) (string, bool, bool, error) {
			if prevEmoji != "🎯" {
				return stored, false, false, nil
			}
			return "", true, true, nil
		},
	); err != nil || !handled || !changed {
		t.Fatalf("exact removal after nearby removal-before-add + Desktop replace = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}
	if gotNearRm, err := store.GetMessageByID("signal:rm-before-nearby-22940"); err != nil || gotNearRm == nil || gotNearRm.Reactions != "" {
		t.Fatalf("exact removal left resurrected nearby tombstone reaction: %+v, %v", gotNearRm, err)
	}

	// Desktop-only reaction on X (no prior signal_nearby_reaction_targets row)
	// overwritten by a guessed reaction targeting missing T must be restored on
	// BOTH removal of T and relocation of T when T arrives.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:desk-only-x-22950", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "desktop-only rx X", TimestampMS: 22_950, Reactions: `[{"emoji":"❤️","count":1,"actors":["+15"]}]`,
		SourcePlatform: "signal", SourceID: "desk-only-x-22950",
	}); err != nil {
		t.Fatal(err)
	}
	// Guessed T1 lands on X, replacing Desktop ❤️ with 🔥; removing T1 restores ❤️.
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:desk-only-x-22950", 200, "signal:+1", 22_951, "+1", "+15", "🔥", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1,"actors":["+15"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 22_951, "+1", "+15", 250,
		func(stored, prevEmoji string) (string, bool, bool, error) {
			if prevEmoji != "🔥" {
				return stored, false, false, nil
			}
			return "", true, true, nil
		},
	); err != nil || !handled || !changed {
		t.Fatalf("remove guessed 🔥 over Desktop-only ❤️ = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}
	if gotDeskX, err := store.GetMessageByID("signal:desk-only-x-22950"); err != nil || gotDeskX == nil ||
		!strings.Contains(gotDeskX.Reactions, "❤️") || strings.Contains(gotDeskX.Reactions, "🔥") {
		t.Fatalf("removing guessed reaction did not restore Desktop-only ❤️: %+v, %v", gotDeskX, err)
	}
	// Guessed T2 lands on X, replacing ❤️ with 🎉; T2 arrives and exact add
	// relocates 🎉 to T2, restoring ❤️ on X.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:desk-only-t2-22952", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "arriving exact T2", TimestampMS: 22_952, SourcePlatform: "signal", SourceID: "desk-only-t2-22952",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:desk-only-x-22950", 300, "signal:+1", 22_952, "+1", "+15", "🎉", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"🎉","count":1,"actors":["+15"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:desk-only-t2-22952", 350, "signal:+1", 22_952, "+1", "+15", "🎉", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"🎉","count":1,"actors":["+15"]}]`, true, nil },
		func(string, string) (string, bool, error) { return "", true, nil },
	); err != nil {
		t.Fatal(err)
	}
	if gotDeskX2, err := store.GetMessageByID("signal:desk-only-x-22950"); err != nil || gotDeskX2 == nil ||
		!strings.Contains(gotDeskX2.Reactions, "❤️") || strings.Contains(gotDeskX2.Reactions, "🎉") {
		t.Fatalf("relocating guessed reaction did not restore Desktop-only ❤️ on X: %+v, %v", gotDeskX2, err)
	}

	// Concurrent direct removal (via UpdateSignalMessageReactionsAndRedirect)
	// matching a guessed redirect must share surviving-emoji restoration.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:conc-restore-x-22960", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "concurrent restore X", TimestampMS: 22_960, SourcePlatform: "signal", SourceID: "conc-restore-x-22960",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:conc-restore-x-22960", 100, "signal:+1", 22_960, "+1", "+16", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+16"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:conc-restore-x-22960", 200, "signal:+1", 22_965, "+1", "+16", "🔥", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1,"actors":["+16"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:conc-restore-x-22960", 300, "signal:+1", 22_965, "+1", "+16", "🔥", false, false, false,
		func(string) (string, bool, error) { return "", true, nil }, nil,
	); err != nil || !changed {
		t.Fatalf("concurrent direct removal restoring exact 👍 = (%v, %v), want (true, nil)", changed, err)
	}
	if gotConcX, err := store.GetMessageByID("signal:conc-restore-x-22960"); err != nil || gotConcX == nil ||
		!strings.Contains(gotConcX.Reactions, "👍") || strings.Contains(gotConcX.Reactions, "🔥") {
		t.Fatalf("concurrent direct removal did not restore 👍: %+v, %v", gotConcX, err)
	}

	// Permanent deletion (DeleteMessageByID and DeleteConversation) must remove
	// associated Signal metadata from signal_nearby_reaction_targets,
	// signal_genuine_sends, and signal_desktop_edited.
	if err := store.UpsertConversation(&Conversation{ConversationID: "signal:+delconv", Name: "Del", SourcePlatform: "signal"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:del-msg-1", ConversationID: "signal:+delconv", SenderNumber: "+1",
		Body: "delete me", TimestampMS: 23_001, SourcePlatform: "signal", SourceID: "23001",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkSignalGenuineSend("signal:del-msg-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO signal_desktop_edited (message_id, edit_ts) VALUES ('signal:del-msg-1', 23005)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:del-msg-1", 100, "signal:+delconv", 23_001, "+1", "+17", "👍", false, true, true,
		func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+17"]}]`, true, nil }, nil,
	); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteConversation("signal:+delconv"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM signal_nearby_reaction_targets WHERE conversation_id = 'signal:+delconv' OR message_id = 'signal:del-msg-1'`,
		`SELECT COUNT(*) FROM signal_genuine_sends WHERE message_id = 'signal:del-msg-1'`,
		`SELECT COUNT(*) FROM signal_desktop_edited WHERE message_id = 'signal:del-msg-1'`,
	} {
		var cnt int
		if err := store.db.QueryRow(q).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("DeleteConversation left stale metadata (%s): count=%d, err=%v", q, cnt, err)
		}
	}

	t.Run("guessed_replay_does_not_synthesize_exact", func(t *testing.T) {
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:replay-guess-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "replay X", TimestampMS: 24_000, SourcePlatform: "signal", SourceID: "replay-guess-x",
		}); err != nil {
			t.Fatal(err)
		}
		// Initial guessed add + replay of same guessed add on X -> removing T must clear X.
		for _, ts := range []int64{100, 150} {
			if _, err := store.UpdateSignalMessageReactionsAndRedirect(
				"signal:replay-guess-x", ts, "signal:+1", 24_050, "+1", "+18", "👍", true, false, false,
				func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+18"]}]`, true, nil }, nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
			"signal:+1", 24_050, "+1", "+18", 200,
			func(string, string) (string, bool, bool, error) { return "", true, true, nil },
		); err != nil || !handled || !changed {
			t.Fatalf("remove replayed guessed reaction = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
		}
		if got, err := store.GetMessageByID("signal:replay-guess-x"); err != nil || got == nil || got.Reactions != "" {
			t.Fatalf("replayed guessed reaction synthesized false exact baseline: %+v, %v", got, err)
		}
	})

	t.Run("older_desktop_snapshot_cannot_reverse_newer_desktop", func(t *testing.T) {
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:desk-order-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "desk order", TimestampMS: 24_100, SourcePlatform: "signal", SourceID: "desk-order-x",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:desk-order-x", 100, "signal:+1", 24_100, "+1", "+19", "👍", false, true, true,
			func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+19"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:desk-order-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "desk order", TimestampMS: 24_100, SourcePlatform: "signal", SourceID: "desk-order-x",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"❤️","count":1,"actors":["+19"]}]`, 900, 0); err != nil {
			t.Fatal(err)
		}
		// Older Desktop snapshot at 700 must be rejected even though 700 > live watermark 100.
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:desk-order-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "desk order", TimestampMS: 24_100, SourcePlatform: "signal", SourceID: "desk-order-x",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"😂","count":1,"actors":["+19"]}]`, 700, 0); err != nil {
			t.Fatal(err)
		}
		if got, err := store.GetMessageByID("signal:desk-order-x"); err != nil || got == nil || !strings.Contains(got.Reactions, "❤️") {
			t.Fatalf("older Desktop snapshot reversed newer Desktop reaction: %+v, %v", got, err)
		}
		// Equal Desktop snapshot at 900 can still repair a delayed live event at 500.
		if _, err := store.UpdateMessageReactionsWithServerTS("signal:desk-order-x", 500, func(string) (string, bool, error) {
			return `[{"emoji":"😮","count":1,"actors":["+19"]}]`, true, nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:desk-order-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "desk order", TimestampMS: 24_100, SourcePlatform: "signal", SourceID: "desk-order-x",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"❤️","count":1,"actors":["+19"]}]`, 900, 0); err != nil {
			t.Fatal(err)
		}
		if got, err := store.GetMessageByID("signal:desk-order-x"); err != nil || got == nil || !strings.Contains(got.Reactions, "❤️") {
			t.Fatalf("equal Desktop snapshot failed to repair delayed live reaction: %+v, %v", got, err)
		}
	})

	t.Run("unrecorded_nearby_removal_preserves_desktop_only_reaction", func(t *testing.T) {
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:desk-rm-protect-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "desk protect X", TimestampMS: 24_200, Reactions: `[{"emoji":"👍","count":1,"actors":["+20"]}]`,
			SourcePlatform: "signal", SourceID: "desk-rm-protect-x",
		}); err != nil {
			t.Fatal(err)
		}
		// Nearby removal-before-add for missing 24250 lands on X with no prior redirect:
		// must NOT erase X's independent Desktop 👍, and must record guessed tombstone (is_exact=0).
		if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:desk-rm-protect-x", 200, "signal:+1", 24_250, "+1", "+20", "👍", false, false, false,
			func(string) (string, bool, error) { return "", true, nil }, nil,
		); err != nil || changed {
			t.Fatalf("unrecorded nearby removal = (%v, %v), want (false, nil)", changed, err)
		}
		if got, err := store.GetMessageByID("signal:desk-rm-protect-x"); err != nil || got == nil || !strings.Contains(got.Reactions, "👍") {
			t.Fatalf("unrecorded nearby removal erased independent Desktop reaction: %+v, %v", got, err)
		}
		// Delayed add at 150 for missing 24250 must be blocked by the recorded tombstone.
		if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:desk-rm-protect-x", 150, "signal:+1", 24_250, "+1", "+20", "👍", true, false, false,
			func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+20"]}]`, true, nil }, nil,
		); err != nil || changed {
			t.Fatalf("delayed add after unrecorded nearby removal = (%v, %v), want (false, nil)", changed, err)
		}
	})

	t.Run("equal_desktop_ts_reconciles_durable_and_visible", func(t *testing.T) {
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:desk-eq-ts-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "equal ts", TimestampMS: 24_300, SourcePlatform: "signal", SourceID: "desk-eq-ts-x",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:desk-eq-ts-x", 100, "signal:+1", 24_300, "+1", "+21", "👍", false, true, true,
			func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+21"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:desk-eq-ts-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "equal ts", TimestampMS: 24_300, SourcePlatform: "signal", SourceID: "desk-eq-ts-x",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"❤️","count":1,"actors":["+21"]}]`, 900, 0); err != nil {
			t.Fatal(err)
		}
		// Second Desktop snapshot at the same timestamp 900 with changed emoji 😮
		// must update BOTH visible JSON and durable record so live removal succeeds.
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:desk-eq-ts-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "equal ts", TimestampMS: 24_300, SourcePlatform: "signal", SourceID: "desk-eq-ts-x",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"😮","count":1,"actors":["+21"]}]`, 900, 0); err != nil {
			t.Fatal(err)
		}
		if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
			"signal:+1", 24_300, "+1", "+21", 950,
			func(stored, prevEmoji string) (string, bool, bool, error) {
				if prevEmoji != "😮" {
					return stored, false, false, nil
				}
				return "", true, true, nil
			},
		); err != nil || !handled || !changed {
			t.Fatalf("live removal after equal-TS Desktop emoji change = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
		}
	})

	t.Run("desktop_reaction_after_guessed_add_survives_removal_and_relocation", func(t *testing.T) {
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:desk-after-guess-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "desk after guess X", TimestampMS: 24_400, SourcePlatform: "signal", SourceID: "desk-after-guess-x",
		}); err != nil {
			t.Fatal(err)
		}
		// 1) Guessed 👍 targeting missing 24450 lands on X.
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:desk-after-guess-x", 100, "signal:+1", 24_450, "+1", "+22", "👍", true, false, false,
			func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+22"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		// 2) Desktop reports independent exact 👍 by +22 on X at 200.
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:desk-after-guess-x", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "desk after guess X", TimestampMS: 24_400, SourcePlatform: "signal", SourceID: "desk-after-guess-x",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍","count":1,"actors":["+22"]}]`, 200, 0); err != nil {
			t.Fatal(err)
		}
		// 3) Removing missing 24450 must preserve X's independent Desktop 👍.
		if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
			"signal:+1", 24_450, "+1", "+22", 300,
			func(string, string) (string, bool, bool, error) { return "", true, true, nil },
		); err != nil || !handled || changed {
			t.Fatalf("remove guessed after Desktop exact = (%v, %v, %v), want (true, false, nil)", handled, changed, err)
		}
		if got, err := store.GetMessageByID("signal:desk-after-guess-x"); err != nil || got == nil || !strings.Contains(got.Reactions, "👍") {
			t.Fatalf("Desktop reaction after guessed add disappeared on removal: %+v, %v", got, err)
		}
	})

	t.Run("desktop_upsert_rejects_cross_conversation_reassignment", func(t *testing.T) {
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:24500", ConversationID: "signal:+convY", SenderNumber: "+1",
			Body: "conv Y numeric", TimestampMS: 24_500, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: "24500",
		}); err != nil {
			t.Fatal(err)
		}
		res, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:24500", ConversationID: "signal:+convX", SenderNumber: "+1",
			Body: "conv X must not overwrite conv Y", TimestampMS: 24_500, IsFromMe: true, Status: "sent",
			SourcePlatform: "signal", SourceID: "24500",
		}, "+1", []string{"+1"}, true, "", "signal:24500:convxfb", "", "", "", 0, 0)
		if err != nil || res.FinalMessageID != "signal:24500:convxfb" {
			t.Fatalf("cross-conversation Desktop upsert = (%+v, %v), want redirect to fallback", res, err)
		}
		if gotY, err := store.GetMessageByID("signal:24500"); err != nil || gotY == nil || gotY.ConversationID != "signal:+convY" || gotY.Body != "conv Y numeric" {
			t.Fatalf("conv Y numeric message was reassigned/overwritten: %+v, %v", gotY, err)
		}
	})

	t.Run("reaction_rejects_cross_conversation_and_same_conversation_owner_reassignment", func(t *testing.T) {
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:24600", ConversationID: "signal:+convY", SenderNumber: "+1",
			Body: "conv Y row", TimestampMS: 24_600, SourcePlatform: "signal", SourceID: "24600",
		}); err != nil {
			t.Fatal(err)
		}
		if changed, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:24600", 100, "signal:+convX", 24_600, "+1", "+23", "👍", false, true, true,
			func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+23"]}]`, true, nil }, nil,
		); err != nil || changed {
			t.Fatalf("cross-conversation reaction update = (%v, %v), want (false, nil)", changed, err)
		}
		if gotY, err := store.GetMessageByID("signal:24600"); err != nil || gotY == nil || gotY.Reactions != "" {
			t.Fatalf("cross-conversation reaction mutated conv Y row: %+v, %v", gotY, err)
		}
		// Same-conversation ownership reassignment: row was replaced by B
		// (+15552220000) before the transaction targeting A (+15551110000).
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:24650", ConversationID: "signal:+convX", SenderNumber: "+15552220000",
			Body: "account B numeric row", TimestampMS: 24_650, IsFromMe: true, SourcePlatform: "signal", SourceID: "24650",
		}); err != nil {
			t.Fatal(err)
		}
		if changed, err := store.UpdateSignalMessageReactionsAndRedirectForTarget(
			"signal:24650", true, "+15551110000", 150, "signal:+convX", 24_650, "+15551110000", "+23", "👍", false, true, true,
			func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+23"]}]`, true, nil }, nil,
		); err != nil || changed {
			t.Fatalf("same-conversation owner mismatch update = (%v, %v), want (false, nil)", changed, err)
		}
		if gotB, err := store.GetMessageByID("signal:24650"); err != nil || gotB == nil || gotB.Reactions != "" {
			t.Fatalf("same-conversation owner mismatch mutated B row: %+v, %v", gotB, err)
		}
		var bogusRows int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_nearby_reaction_targets WHERE message_id = 'signal:24650'`).Scan(&bogusRows); err != nil || bogusRows != 0 {
			t.Fatalf("same-conversation owner mismatch wrote redirect row: count=%d err=%v", bogusRows, err)
		}
	})

	t.Run("desktop_arrival_reconciles_parked_redirect_and_respects_newer_record", func(t *testing.T) {
		// Seed X with an independent exact reaction ❤️ from +24 before a guessed
		// reaction 👍 for missing T=24750 parks on X.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:park-x-24700", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "nearby X", TimestampMS: 24_700, SourcePlatform: "signal", SourceID: "park-x-24700",
			Reactions: `[{"emoji":"❤️","count":1,"actors":["+24"]}]`,
		}); err != nil {
			t.Fatal(err)
		}
		// 1) Guessed reaction 👍 for missing T=24750 parks on X (overwriting X's ❤️).
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:park-x-24700", 100, "signal:+1", 24_750, "+1", "+24", "👍", true, false, false,
			func(string) (string, bool, error) { return `[{"emoji":"👍","count":1,"actors":["+24"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		// 2) Desktop imports actual T=24750 with 👍 at 200 -> must retarget redirect
		// to T AND clear the moved guessed reaction from X while restoring X's ❤️!
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:actual-t-24750", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "actual T", TimestampMS: 24_750, SourcePlatform: "signal", SourceID: "actual-t-24750",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍","count":1,"actors":["+24"]}]`, 200, 0); err != nil {
			t.Fatal(err)
		}
		if gotX, err := store.GetMessageByID("signal:park-x-24700"); err != nil || gotX == nil || !strings.Contains(gotX.Reactions, "❤️") || strings.Contains(gotX.Reactions, "👍") {
			t.Fatalf("moving parked guessed reaction did not clear 👍 / restore ❤️ on X: %+v, %v", gotX, err)
		}
		// 3) Live removal of 👍 on T=24750 at 300 must remove from T (leaving X's ❤️ intact).
		if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
			"signal:+1", 24_750, "+1", "+24", 300,
			func(stored, prevEmoji string) (string, bool, bool, error) { return "", true, true, nil },
		); err != nil || !handled || !changed {
			t.Fatalf("remove reaction after Desktop imported T = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
		}
		if gotT, err := store.GetMessageByID("signal:actual-t-24750"); err != nil || gotT == nil || gotT.Reactions != "" {
			t.Fatalf("reaction remained visible on Desktop-imported T after removal: %+v, %v", gotT, err)
		}
		// 4) Two group authors A and B at same T=24780: B's Desktop import must
		// NOT steal or retire A's exact reaction record.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:grp-author-a-24780", ConversationID: "signal-group:g-same-t", SenderNumber: "+15550000011",
			Body: "A at T", TimestampMS: 24_780, SourcePlatform: "signal", SourceID: "grp-author-a-24780",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:grp-author-a-24780", 100, "signal-group:g-same-t", 24_780, "+15550000011", "+15550000033", "🔥", false, true, true,
			func(string) (string, bool, error) {
				return `[{"emoji":"🔥","count":1,"actors":["+15550000033"]}]`, true, nil
			}, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:grp-author-b-24780", ConversationID: "signal-group:g-same-t", SenderNumber: "+15550000022",
			Body: "B at T", TimestampMS: 24_780, SourcePlatform: "signal", SourceID: "grp-author-b-24780",
		}, "+15550000022", nil, true, "", "", "", "", `[{"emoji":"😂","count":1,"actors":["+15550000033"]}]`, 200, 0); err != nil {
			t.Fatal(err)
		}
		var aTargetMsg string
		var aRemoved int
		if err := store.db.QueryRow(`SELECT message_id, removed FROM signal_nearby_reaction_targets WHERE conversation_id='signal-group:g-same-t' AND target_timestamp=24780 AND target_author='+15550000011' AND actor_id='+15550000033'`).Scan(&aTargetMsg, &aRemoved); err != nil || aTargetMsg != "signal:grp-author-a-24780" || aRemoved != 0 {
			t.Fatalf("B Desktop import stole or retired A's exact reaction record: msg=%q removed=%d err=%v", aTargetMsg, aRemoved, err)
		}
		// 5) Retired guessed tombstone (removal-before-add) for missing T=24790
		// must be reconciled onto T when Desktop imports T with a newer active
		// reaction so a subsequent live removal clears T.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:tomb-x-24785", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "nearby X for tombstone", TimestampMS: 24_785, SourcePlatform: "signal", SourceID: "tomb-x-24785",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:tomb-x-24785", 100, "signal:+1", 24_790, "+1", "+26", "🎉", false, false, false,
			func(stored string) (string, bool, error) { return stored, false, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:actual-t-24790", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "actual T after tombstone", TimestampMS: 24_790, SourcePlatform: "signal", SourceID: "actual-t-24790",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"🎉","count":1,"actors":["+26"]}]`, 200, 0); err != nil {
			t.Fatal(err)
		}
		if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
			"signal:+1", 24_790, "+1", "+26", 300,
			func(stored, prevEmoji string) (string, bool, bool, error) { return "", true, true, nil },
		); err != nil || !handled || !changed {
			t.Fatalf("removal after Desktop reactivated retired guessed tombstone = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
		}
		if gotT2, err := store.GetMessageByID("signal:actual-t-24790"); err != nil || gotT2 == nil || gotT2.Reactions != "" {
			t.Fatalf("reaction remained on T after removal following tombstone reconciliation: %+v, %v", gotT2, err)
		}
		// 6) Older Desktop baseline at 900 must not overwrite a newer record at 950.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:baseline-guard-24800", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "baseline guard", TimestampMS: 24_800, SourcePlatform: "signal", SourceID: "baseline-guard-24800",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:baseline-guard-24800", 100, "signal:+1", 24_850, "+1", "+25", "🔥", true, false, false,
			func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1,"actors":["+25"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		// Seed a newer record at 950 for logical key (signal:+1, 24800, +1, +25) on another copy.
		if _, err := store.db.Exec(`
			INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
			VALUES ('signal:+1', 24800, '+1', '+25', 'signal:other-copy-24800', '🎉', 0, 950, 1)`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:baseline-guard-24800", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "baseline guard", TimestampMS: 24_800, SourcePlatform: "signal", SourceID: "baseline-guard-24800",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍","count":1,"actors":["+25"]}]`, 900, 0); err != nil {
			t.Fatal(err)
		}
		var recMsg, recEmoji string
		var recTS int64
		if err := store.db.QueryRow(`SELECT message_id, emoji, last_server_ts FROM signal_nearby_reaction_targets WHERE conversation_id='signal:+1' AND target_timestamp=24800 AND target_author='+1' AND actor_id='+25'`).Scan(&recMsg, &recEmoji, &recTS); err != nil || recMsg != "signal:other-copy-24800" || recEmoji != "🎉" || recTS != 950 {
			t.Fatalf("older Desktop baseline overwrote newer record: (%q, %q, %d), err=%v", recMsg, recEmoji, recTS, err)
		}
		// 7) Older Desktop snapshot (300) must NOT resurrect a reaction removed
		// at newer server time (400) via a tombstone parked on nearby X.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:old-snap-x-24820", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "nearby X for older Desktop snap", TimestampMS: 24_820, SourcePlatform: "signal", SourceID: "old-snap-x-24820",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:old-snap-x-24820", 400, "signal:+1", 24_830, "+1", "+27", "👍", false, false, false,
			func(stored string) (string, bool, error) { return stored, false, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:old-snap-t-24830", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "T from older Desktop snap", TimestampMS: 24_830, SourcePlatform: "signal", SourceID: "old-snap-t-24830",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍","count":1,"actors":["+27"]}]`, 300, 0); err != nil {
			t.Fatal(err)
		}
		if gotOldT, err := store.GetMessageByID("signal:old-snap-t-24830"); err != nil || gotOldT == nil || gotOldT.Reactions != "" {
			t.Fatalf("older Desktop snapshot resurrected removed reaction on T: %+v, %v", gotOldT, err)
		}
		// 8) Received-only Desktop row at receipt time T=24860 must NOT steal a
		// parked guessed redirect for T or mark it is_exact=1.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:rec-only-x-24850", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "nearby X before received-only", TimestampMS: 24_850, SourcePlatform: "signal", SourceID: "rec-only-x-24850",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:rec-only-x-24850", 100, "signal:+1", 24_860, "+1", "+28", "👏", true, false, false,
			func(string) (string, bool, error) { return `[{"emoji":"👏","count":1,"actors":["+28"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:rec-only-row-24860", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "received-only row at receipt T", TimestampMS: 24_860, SourcePlatform: "signal", SourceID: "received:rec-only-row-24860",
		}, "+1", nil, false, "", "", "", "", `[{"emoji":"👏","count":1,"actors":["+28"]}]`, 200, 0); err != nil {
			t.Fatal(err)
		}
		var recTargetID string
		var recIsExact int
		if err := store.db.QueryRow(`SELECT message_id, is_exact FROM signal_nearby_reaction_targets WHERE conversation_id='signal:+1' AND target_timestamp=24860 AND target_author='+1' AND actor_id='+28'`).Scan(&recTargetID, &recIsExact); err != nil || recTargetID != "signal:rec-only-x-24850" || recIsExact != 0 {
			t.Fatalf("received-only Desktop row stole parked redirect: target=%q is_exact=%d err=%v", recTargetID, recIsExact, err)
		}
		// 9) DeleteMessageByID on a Signal target must invalidate dependent
		// Signal reply_to_id links so a reassigned numeric ID is never targeted
		// silently and Desktop repair can relink once the original returns.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:24900", ConversationID: "signal:+1", SenderNumber: "+15551110000",
			Body: "A numeric original", TimestampMS: 24_900, IsFromMe: true, SourcePlatform: "signal", SourceID: "24900",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:reply-to-24900", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "reply to A", TimestampMS: 24_910, ReplyToID: "signal:24900", SourcePlatform: "signal", SourceID: "reply-to-24900",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteMessageByID("signal:24900"); err != nil {
			t.Fatal(err)
		}
		if gotRep, err := store.GetMessageByID("signal:reply-to-24900"); err != nil || gotRep == nil || gotRep.ReplyToID != "" {
			t.Fatalf("DeleteMessageByID left stale Signal reply_to_id pointing to deleted numeric target: %+v, %v", gotRep, err)
		}
		// 10) Rejected older Desktop snapshot (300 <= live 500 on T) must NOT
		// prematurely relocate/clear a newer parked reaction (R at 400 on X).
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:rej-x-24920", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "X with parked R", TimestampMS: 24_920, SourcePlatform: "signal", SourceID: "rej-x-24920",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:rej-x-24920", 400, "signal:+1", 24_930, "+1", "+29", "🔥", true, false, false,
			func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1,"actors":["+29"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:rej-t-24930", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "T arrived live", TimestampMS: 24_930, SourcePlatform: "signal", SourceID: "rej-t-24930",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:rej-t-24930", 500, "signal:+1", 24_930, "+1", "+30", "❤️", false, true, true,
			func(string) (string, bool, error) {
				return `[{"emoji":"❤️","count":1,"actors":["+30"]}]`, true, nil
			}, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:rej-t-24930", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "T arrived live", TimestampMS: 24_930, SourcePlatform: "signal", SourceID: "rej-t-24930",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍","count":1,"actors":["+29"]}]`, 300, 0); err != nil {
			t.Fatal(err)
		}
		if gotRejX, err := store.GetMessageByID("signal:rej-x-24920"); err != nil || gotRejX == nil || !strings.Contains(gotRejX.Reactions, "🔥") {
			t.Fatalf("rejected older Desktop snapshot prematurely cleared parked R on X: %+v, %v", gotRejX, err)
		}
		// 11) Desktop snapshot with desktopServerTS=0 must still honor newer
		// removal tombstones (last_server_ts > 0) and NOT resurrect removed reactions.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:ts0-x-24940", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "X for ts0 tombstone", TimestampMS: 24_940, SourcePlatform: "signal", SourceID: "ts0-x-24940",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:ts0-x-24940", 400, "signal:+1", 24_950, "+1", "+31", "👍", false, false, false,
			func(stored string) (string, bool, error) { return stored, false, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:ts0-t-24950", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "T from ts0 Desktop export", TimestampMS: 24_950, SourcePlatform: "signal", SourceID: "ts0-t-24950",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍","count":1,"actors":["+31"]}]`, 0, 0); err != nil {
			t.Fatal(err)
		}
		if gotTS0, err := store.GetMessageByID("signal:ts0-t-24950"); err != nil || gotTS0 == nil || gotTS0.Reactions != "" {
			t.Fatalf("desktopServerTS=0 snapshot resurrected removed reaction on T: %+v, %v", gotTS0, err)
		}
		// 12) SetSignalReplyToIfUnresolvedForSourceAndAuthor rejects committing
		// a reply link when the numeric target was concurrently reassigned to B.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:24960", ConversationID: "signal:+1", SenderNumber: "+15552220000",
			Body: "B reused numeric ID", TimestampMS: 24_960, IsFromMe: true, SourcePlatform: "signal", SourceID: "24960",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:reply-24960", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "reply quoting A", TimestampMS: 24_970, SourcePlatform: "signal", SourceID: "reply-24960",
		}); err != nil {
			t.Fatal(err)
		}
		if updated, err := store.SetSignalReplyToIfUnresolvedForSourceAndAuthor(
			"signal:reply-24960", "reply-24960", "signal:24960", []string{"+15551110000"}, false,
		); err != nil || updated {
			t.Fatalf("SetSignalReplyToIfUnresolvedForSourceAndAuthor(reassigned owner) = (%v, %v), want (false, nil)", updated, err)
		}
		if gotRep2, err := store.GetMessageByID("signal:reply-24960"); err != nil || gotRep2 == nil || gotRep2.ReplyToID != "" {
			t.Fatalf("reassigned numeric ID hijacked reply link: %+v, %v", gotRep2, err)
		}
		// 13) desktopServerTS=0 fresh Desktop import with a newer active parked
		// reaction (R at 400 on X) must relocate ownership onto T and clear X so
		// a later removal at 500 leaves both X and T empty.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:ts0-act-x-24980", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "X for ts0 active relocate", TimestampMS: 24_980, SourcePlatform: "signal", SourceID: "ts0-act-x-24980",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateSignalMessageReactionsAndRedirect(
			"signal:ts0-act-x-24980", 400, "signal:+1", 24_990, "+1", "+32", "🔥", true, false, false,
			func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1,"actors":["+32"]}]`, true, nil }, nil,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertSignalDesktopMessage(&Message{
			MessageID: "signal:ts0-act-t-24990", ConversationID: "signal:+1", SenderNumber: "+1",
			Body: "T from ts0 Desktop export", TimestampMS: 24_990, SourcePlatform: "signal", SourceID: "ts0-act-t-24990",
		}, "+1", nil, true, "", "", "", "", `[{"emoji":"👍","count":1,"actors":["+33"]}]`, 0, 0); err != nil {
			t.Fatal(err)
		}
		if gotActX, err := store.GetMessageByID("signal:ts0-act-x-24980"); err != nil || gotActX == nil || gotActX.Reactions != "" {
			t.Fatalf("ts0 fresh Desktop import left duplicate parked reaction on X: %+v, %v", gotActX, err)
		}
		if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
			"signal:+1", 24_990, "+1", "+32", 500,
			func(stored, prevEmoji string) (string, bool, bool, error) {
				next, chg, uErr := signalRemoveStoredReactionActor(stored, "+32", prevEmoji)
				return next, chg, true, uErr
			},
		); err != nil || !handled || !changed {
			t.Fatalf("removal after ts0 relocation = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
		}
		if gotActT, err := store.GetMessageByID("signal:ts0-act-t-24990"); err != nil || gotActT == nil || strings.Contains(gotActT.Reactions, "+32") {
			t.Fatalf("ts0 relocated reaction survived removal on T: %+v, %v", gotActT, err)
		}
		// 14) Live incoming reply with ReplyAuth rejects a concurrently
		// reassigned numeric target owned by B, and SetSignalReplyToIfUnresolvedChecked
		// rejects attaching A's deferred quote onto a replying row replaced by B.
		if err := store.UpsertSignalIncomingMessageAndConversationWithReplyAuth(
			&Message{
				MessageID: "signal:live-reply-24965", ConversationID: "signal:+1", SenderNumber: "+1",
				Body: "live reply quoting A", TimestampMS: 24_965, ReplyToID: "signal:24960",
				SourcePlatform: "signal", SourceID: "live-reply-24965",
			},
			&Conversation{ConversationID: "signal:+1", Name: "+1", SourcePlatform: "signal", LastMessageTS: 24_965},
			"", true,
			&SignalReplyTargetAuth{Authors: []string{"+15551110000"}, AllowSenderlessSelf: false},
		); err != nil {
			t.Fatal(err)
		}
		if gotLiveRep, err := store.GetMessageByID("signal:live-reply-24965"); err != nil || gotLiveRep == nil || gotLiveRep.ReplyToID != "" {
			t.Fatalf("live reply linked to reassigned numeric target owned by B: %+v, %v", gotLiveRep, err)
		}
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:24995", ConversationID: "signal:+1", SenderNumber: "+15552220000",
			Body: "B replaced A numeric reply row", TimestampMS: 24_995, IsFromMe: true, SourcePlatform: "signal", SourceID: "24995",
		}); err != nil {
			t.Fatal(err)
		}
		if updated, err := store.SetSignalReplyToIfUnresolvedChecked(
			"signal:24995", "24995", true, []string{"+15551110000"},
			"signal:24960", []string{"+15552220000"}, false,
		); err != nil || updated {
			t.Fatalf("SetSignalReplyToIfUnresolvedChecked(reassigned replying row) = (%v, %v), want (false, nil)", updated, err)
		}
		if gotReplacedRep, err := store.GetMessageByID("signal:24995"); err != nil || gotReplacedRep == nil || gotReplacedRep.ReplyToID != "" {
			t.Fatalf("deferred quote attached to replacement reply row owned by B: %+v, %v", gotReplacedRep, err)
		}
		// 15) SetSignalReplyToIfUnresolvedChecked also rejects a senderless
		// replacement of an originally identified replying row.
		if err := store.UpsertMessage(&Message{
			MessageID: "signal:24996", ConversationID: "signal:+1", SenderNumber: "",
			Body: "senderless replacement reply row", TimestampMS: 24_996, IsFromMe: true, SourcePlatform: "signal", SourceID: "24996",
		}); err != nil {
			t.Fatal(err)
		}
		if updated, err := store.SetSignalReplyToIfUnresolvedChecked(
			"signal:24996", "24996", true, []string{"+15551110000"},
			"signal:24960", []string{"+15552220000"}, false,
		); err != nil || updated {
			t.Fatalf("SetSignalReplyToIfUnresolvedChecked(senderless replacement) = (%v, %v), want (false, nil)", updated, err)
		}
		if gotSLRep, err := store.GetMessageByID("signal:24996"); err != nil || gotSLRep == nil || gotSLRep.ReplyToID != "" {
			t.Fatalf("deferred quote attached to senderless replacement row: %+v, %v", gotSLRep, err)
		}
	})

	// UpsertSignalOutgoingMessage with empty conflictFallbackID returns
	// ErrSignalOutgoingOwnerConflict when another account concurrently claimed
	// the target row so callers can retry without carrying over borrowed fields.
	if err := store.UpsertSignalOutgoingMessage(&Message{
		MessageID: "signal:21000", ConversationID: "signal:+1", SenderNumber: "+15551112222",
		Body: "account B retryable", TimestampMS: 21_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "21000",
	}, []string{"+15551112222"}, "", "", true); !errors.Is(err, ErrSignalOutgoingOwnerConflict) {
		t.Fatalf("UpsertSignalOutgoingMessage(owner conflict, empty fallback) = %v, want ErrSignalOutgoingOwnerConflict", err)
	}

	// Surviving pre-v0.2.9 legacy body-hashed message sent at T must beat
	// another message edited at T by the same author in SignalQuotedMessageID.
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:23000-edited-earlier", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "earlier message edited at 23000", TimestampMS: 22_900, Edited: true,
		SourcePlatform: "signal", SourceID: "23000-edited-earlier",
	}, 23_000, true); err != nil {
		t.Fatal(err)
	}
	legacyExactID := "signal:000000000000000000000000000000000000230a"
	if err := store.UpsertMessage(&Message{
		MessageID: legacyExactID, ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "legacy sent at 23000", TimestampMS: 23_000,
		SourcePlatform: "signal", SourceID: "000000000000000000000000000000000000230a",
	}); err != nil {
		t.Fatal(err)
	}
	if gotQuoted, err := store.SignalQuotedMessageID("signal:+1", []string{"signal:nonexistent"}, []string{"+1"}, false, 23_000); err != nil || gotQuoted != legacyExactID {
		t.Fatalf("SignalQuotedMessageID(legacy exact send vs edit at same TS) = (%q, %v), want %q", gotQuoted, err, legacyExactID)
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

	// A shorter Desktop-edited row (signal_desktop_edited without messages.edited)
	// must also beat an unedited longer numeric copy on startup dedupe and
	// SignalDuplicateSurvivorWithEdited, and startup dedupe must transfer
	// signal_nearby_reaction_targets.message_id from deleted duplicates to kept_id.
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:local:desktop-short", ConversationID: "signal:+1", SenderNumber: "+15550001111",
		Body: "short", TimestampMS: 2_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "local:desktop-short",
	}, "+15550001111", nil, true, "", "", "", "", "", 0, 2_500); err != nil {
		t.Fatal(err)
	}
	if surv, _, err := store.SignalDuplicateSurvivorWithEdited(&Message{
		MessageID: "signal:2000", ConversationID: "signal:+1", SenderNumber: "+15550001111",
		Body: "much longer unedited original", TimestampMS: 2_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "2000",
	}, 0); err != nil || surv != "signal:local:desktop-short" {
		t.Fatalf("SignalDuplicateSurvivorWithEdited = (%q, %v), want signal:local:desktop-short", surv, err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:2000", ConversationID: "signal:+1", SenderNumber: "+15550001111",
		Body: "much longer unedited original", TimestampMS: 2_000, IsFromMe: true, Status: "sent",
		SourcePlatform: "signal", SourceID: "2000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSignalEditTime("signal:2000", 2_550); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSignalMessageReactionsAndRedirect(
		"signal:2000", 2_600, "signal:+1", 2_010, "+15550001111", "+1", "🔥", true, false, false,
		func(string) (string, bool, error) { return `[{"emoji":"🔥","count":1}]`, true, nil }, nil,
	); err != nil {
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
	if gotKept, err := store.GetMessageByID("signal:local:desktop-short"); err != nil || gotKept == nil || gotKept.Body != "short" || gotKept.Reactions != `[{"emoji":"🔥","count":1}]` {
		t.Fatalf("Desktop-edited shorter row after startup dedupe = %+v, %v; want body \"short\" and migrated reaction", gotKept, err)
	}
	if byEdit, err := store.SignalMessagesEditedAt("signal:+1", 2_550); err != nil || len(byEdit) != 1 || byEdit[0].MessageID != "signal:local:desktop-short" {
		t.Fatalf("startup dedupe lost losing duplicate's signal_edit_times: %+v, %v", byEdit, err)
	}
	if goneNum, _ := store.GetMessageByID("signal:2000"); goneNum != nil {
		t.Fatalf("longer unedited numeric copy survived startup dedupe: %+v", goneNum)
	}
	var redirectedMsgID string
	var redirectedTS int64
	if err := store.db.QueryRow(`SELECT message_id, last_server_ts FROM signal_nearby_reaction_targets WHERE conversation_id = 'signal:+1' AND target_timestamp = 2010 AND target_author = '+15550001111' AND actor_id = '+1'`).Scan(&redirectedMsgID, &redirectedTS); err != nil || redirectedMsgID != "signal:local:desktop-short" || redirectedTS != 2_600 {
		t.Fatalf("nearby reaction redirect after startup dedupe = (%q, %d, %v), want (signal:local:desktop-short, 2600, nil)", redirectedMsgID, redirectedTS, err)
	}
	if handled, changed, err := store.RemoveSignalNearbyReactionTarget(
		"signal:+1", 2_010, "+15550001111", "+1", 2_700,
		func(string, string) (string, bool, bool, error) { return "", true, true, nil },
	); err != nil || !handled || !changed {
		t.Fatalf("removing migrated nearby reaction after dedupe = (%v, %v, %v), want (true, true, nil)", handled, changed, err)
	}
	if gotAfterRm, err := store.GetMessageByID("signal:local:desktop-short"); err != nil || gotAfterRm == nil || gotAfterRm.Reactions != "" {
		t.Fatalf("migrated reaction was not removed via transferred redirect: %+v, %v", gotAfterRm, err)
	}

	// Immutable dedupe mapping + latest-edit-ts precedence + scheduled_messages redirect:
	// (a) Survivor with reactions (serverTS=100) vs loser with newer empty removal
	//     (serverTS=200) must keep original survivor and redirect both messages
	//     and scheduled_messages replies to it without flipping survivor mid-tx.
	// (b) Within the same live-edit tier, a newer shorter edit (3500) must beat
	//     an older longer edit (3100) and retain both edit timestamps.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:3000", ConversationID: "signal:+1", SenderNumber: "+15550001111",
		Body: "keep-by-rx", TimestampMS: 3_000, IsFromMe: true, Status: "sent",
		Reactions: `[{"emoji":"👍","count":1}]`, SourcePlatform: "signal", SourceID: "3000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 100 WHERE message_id = 'signal:3000'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000", ConversationID: "signal:+1", SenderNumber: "+15550001111",
		Body: "loser-longer-body-with-newer-removal", TimestampMS: 3_000, IsFromMe: true, Status: "sent",
		Reactions: "", SourcePlatform: "signal", SourceID: "aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 200 WHERE message_id = 'signal:aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:reply-to-loser-3000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "reply to loser", TimestampMS: 3_100, ReplyToID: "signal:aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000",
		SourcePlatform: "signal", SourceID: "reply-to-loser-3000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO scheduled_messages (id, conversation_id, body, reply_to_id, send_at, status) VALUES ('sched-dedupe-1', 'signal:+1', 'scheduled reply', 'signal:aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000', 999999, 'pending')`); err != nil {
		t.Fatal(err)
	}
	// Live-edit timestamp precedence (newer shorter 4500 beats older longer 4100).
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:bbbb0000bbbb0000bbbb0000bbbb0000bbbb0000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "much longer older live edit", TimestampMS: 4_000, Edited: true,
		SourcePlatform: "signal", SourceID: "bbbb0000bbbb0000bbbb0000bbbb0000bbbb0000",
	}, 4_100, true); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:cccc0000cccc0000cccc0000cccc0000cccc0000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "new", TimestampMS: 4_000, Edited: true,
		SourcePlatform: "signal", SourceID: "cccc0000cccc0000cccc0000cccc0000cccc0000",
	}, 4_500, true); err != nil {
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
	if got3k, err := store.GetMessageByID("signal:3000"); err != nil || got3k == nil || got3k.Reactions != "" {
		t.Fatalf("immutable survivor signal:3000 = %+v, %v; want kept with newer empty reactions", got3k, err)
	}
	if goneLoser3k, _ := store.GetMessageByID("signal:aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000"); goneLoser3k != nil {
		t.Fatalf("loser row survived dedupe: %+v", goneLoser3k)
	}
	if gotRep3k, err := store.GetMessageByID("signal:reply-to-loser-3000"); err != nil || gotRep3k == nil || gotRep3k.ReplyToID != "signal:3000" {
		t.Fatalf("reply to loser after dedupe = %+v, %v; want ReplyToID=signal:3000", gotRep3k, err)
	}
	var schedReplyTo string
	if err := store.db.QueryRow(`SELECT reply_to_id FROM scheduled_messages WHERE id = 'sched-dedupe-1'`).Scan(&schedReplyTo); err != nil || schedReplyTo != "signal:3000" {
		t.Fatalf("scheduled_messages.reply_to_id after dedupe = (%q, %v), want signal:3000", schedReplyTo, err)
	}
	if gotNewerEdit, err := store.GetMessageByID("signal:cccc0000cccc0000cccc0000cccc0000cccc0000"); err != nil || gotNewerEdit == nil || gotNewerEdit.Body != "new" {
		t.Fatalf("newer shorter live edit lost dedupe: %+v, %v", gotNewerEdit, err)
	}
	if byOlderEdit, err := store.SignalMessagesEditedAt("signal:+1", 4_100); err != nil || len(byOlderEdit) != 1 || byOlderEdit[0].MessageID != "signal:cccc0000cccc0000cccc0000cccc0000cccc0000" {
		t.Fatalf("older live edit timestamp not unioned onto newer survivor: %+v, %v", byOlderEdit, err)
	}

	// Duplicate pairs for BOTH parent and child: when the discarded child was
	// the only copy carrying reply_to_id pointing at the discarded parent, the
	// surviving child must inherit the redirected link to the surviving parent.
	// Also, an unapplied Desktop edit (editTS=6400) against an already-live-edited
	// row (6200) must NOT promote the older live body over a newer live duplicate (6300).
	for _, m := range []*Message{
		{MessageID: "signal:5000", ConversationID: "signal:+1", SenderNumber: "+1", Body: "longer surviving parent", TimestampMS: 5_000, SourcePlatform: "signal", SourceID: "5000"},
		{MessageID: "signal:dddd0000dddd0000dddd0000dddd0000dddd0000", ConversationID: "signal:+1", SenderNumber: "+1", Body: "short parent", TimestampMS: 5_000, SourcePlatform: "signal", SourceID: "dddd0000dddd0000dddd0000dddd0000dddd0000"},
		{MessageID: "signal:5100", ConversationID: "signal:+1", SenderNumber: "+1", Body: "longer surviving child", TimestampMS: 5_100, SourcePlatform: "signal", SourceID: "5100"},
		{MessageID: "signal:eeee0000eeee0000eeee0000eeee0000eeee0000", ConversationID: "signal:+1", SenderNumber: "+1", Body: "short child", TimestampMS: 5_100, ReplyToID: "signal:dddd0000dddd0000dddd0000dddd0000dddd0000", SourcePlatform: "signal", SourceID: "eeee0000eeee0000eeee0000eeee0000eeee0000"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:6000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "older live edit 6200", TimestampMS: 6_000, Edited: true,
		SourcePlatform: "signal", SourceID: "6000",
	}, 6_200, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: "signal:6000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "rejected desktop edit 6400", TimestampMS: 6_000,
		SourcePlatform: "signal", SourceID: "6000",
	}, "+1", nil, true, "", "", "", "", "", 0, 6_400); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSignalEdit(&Message{
		MessageID: "signal:ffff0000ffff0000ffff0000ffff0000ffff0000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "new", TimestampMS: 6_000, Edited: true,
		SourcePlatform: "signal", SourceID: "ffff0000ffff0000ffff0000ffff0000ffff0000",
	}, 6_300, true); err != nil {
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
	if gotChild, err := store.GetMessageByID("signal:5100"); err != nil || gotChild == nil || gotChild.ReplyToID != "signal:5000" {
		t.Fatalf("duplicate parent+child survivor ReplyToID = %+v, %v; want signal:5000", gotChild, err)
	}
	if gotLiveNewer, err := store.GetMessageByID("signal:ffff0000ffff0000ffff0000ffff0000ffff0000"); err != nil || gotLiveNewer == nil || gotLiveNewer.Body != "new" {
		t.Fatalf("unapplied Desktop timestamp promoted older live edit: %+v, %v", gotLiveNewer, err)
	}

	// Startup dedupe must merge independent actor reactions across duplicate
	// copies while giving per-actor removal tombstones strict precedence even
	// when an unrelated actor advances the stale copy's message-level serverTS,
	// and while preserving unattributed reaction counts.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:7000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "longer survivor 7000", TimestampMS: 7_000,
		Reactions:      `[{"emoji":"👍","count":3,"actors":["+111","+333"]},{"emoji":"🎉","count":1}]`,
		SourcePlatform: "signal", SourceID: "7000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 300 WHERE message_id = 'signal:7000'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:7000a0007000a0007000a0007000a0007000a000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "short", TimestampMS: 7_000,
		Reactions:      `[{"emoji":"🔥","count":1,"actors":["+222"]}]`,
		SourcePlatform: "signal", SourceID: "7000a0007000a0007000a0007000a0007000a000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_reaction_server_ts = 200 WHERE message_id = 'signal:7000a0007000a0007000a0007000a0007000a000'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts)
		VALUES
			('signal:+1', 7000, '+1', '+111', 'signal:7000', '👍', 0, 100),
			('signal:+1', 7000, '+1', '+222', 'signal:7000a0007000a0007000a0007000a0007000a000', '🔥', 0, 200),
			('signal:+1', 7000, '+1', '+333', 'signal:7000', '👍', 1, 250)`); err != nil {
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
	got7k, err := store.GetMessageByID("signal:7000")
	if err != nil || got7k == nil {
		t.Fatalf("merged reaction survivor = %+v, %v", got7k, err)
	}
	if !strings.Contains(got7k.Reactions, "+111") || !strings.Contains(got7k.Reactions, "+222") ||
		strings.Contains(got7k.Reactions, "+333") || !strings.Contains(got7k.Reactions, `"count":2`) ||
		!strings.Contains(got7k.Reactions, "🎉") {
		t.Fatalf("per-actor merged reactions = %q, want +111, +222, unattributed count=2 on 👍 and 🎉 without removed +333", got7k.Reactions)
	}

	// Startup dedupe must transfer signal_genuine_sends from deleted duplicates
	// to the survivor and remove losing IDs so DeleteConversation leaves zero
	// orphaned genuine-send rows behind.
	if err := store.UpsertConversation(&Conversation{ConversationID: "signal:+dedupdel", Name: "DedupDel", SourcePlatform: "signal"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:8000", ConversationID: "signal:+dedupdel", SenderNumber: "+1",
		Body: "survivor longer 8000", TimestampMS: 8_000, IsFromMe: true, SourcePlatform: "signal", SourceID: "8000",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:local:8000loser", ConversationID: "signal:+dedupdel", SenderNumber: "+1",
		Body: "short", TimestampMS: 8_000, IsFromMe: true, SourcePlatform: "signal", SourceID: "local:8000loser",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkSignalGenuineSend("signal:local:8000loser"); err != nil {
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
	if isGen, err := store.IsSignalGenuineSend("signal:8000"); err != nil || !isGen {
		t.Fatalf("survivor genuine-send provenance = (%v, %v), want (true, nil)", isGen, err)
	}
	if isLostGen, err := store.IsSignalGenuineSend("signal:local:8000loser"); err != nil || isLostGen {
		t.Fatalf("deleted duplicate genuine-send provenance = (%v, %v), want (false, nil)", isLostGen, err)
	}
	if err := store.DeleteConversation("signal:+dedupdel"); err != nil {
		t.Fatal(err)
	}
	if isAfterDel, err := store.IsSignalGenuineSend("signal:8000"); err != nil || isAfterDel {
		t.Fatalf("DeleteConversation left survivor genuine-send provenance = (%v, %v), want (false, nil)", isAfterDel, err)
	}

	// Startup dedupe must (1) NOT let a retired guessed tombstone (is_exact=0,
	// removed=1) erase an independent Desktop reaction on the survivor, and
	// (2) select reaction content using Desktop progress when live timestamps
	// are zero so newer Desktop reactions win alongside Desktop progress.
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:9000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "edited survivor desktop 700", TimestampMS: 9_000, Edited: true,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["+444"]}]`,
		SourcePlatform: "signal", SourceID: "9000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_desktop_reaction_server_ts = 700 WHERE message_id = 'signal:9000'`); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:9000a0009000a0009000a0009000a0009000a000", ConversationID: "signal:+1", SenderNumber: "+1",
		Body: "unedited dup desktop 900", TimestampMS: 9_000,
		Reactions:      `[{"emoji":"❤️","count":1,"actors":["+444"]}]`,
		SourcePlatform: "signal", SourceID: "9000a0009000a0009000a0009000a0009000a000",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET signal_desktop_reaction_server_ts = 900 WHERE message_id = 'signal:9000a0009000a0009000a0009000a0009000a000'`); err != nil {
		t.Fatal(err)
	}
	// Add a retired guessed tombstone (is_exact=0, removed=1) for +444 on another
	// missing timestamp 9050 -> must NOT erase +444's independent Desktop reaction.
	if _, err := store.db.Exec(`
		INSERT INTO signal_nearby_reaction_targets (conversation_id, target_timestamp, target_author, actor_id, message_id, emoji, removed, last_server_ts, is_exact)
		VALUES ('signal:+1', 9050, '+1', '+444', 'signal:9000', '😮', 1, 800, 0)`); err != nil {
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
	got9k, err := store.GetMessageByID("signal:9000")
	if err != nil || got9k == nil || !strings.Contains(got9k.Reactions, "❤️") || strings.Contains(got9k.Reactions, "👍") {
		t.Fatalf("dedupe Desktop progress + guessed tombstone survivor = %+v, %v; want ❤️ preserved", got9k, err)
	}
	var got9kDeskTS int64
	if err := store.db.QueryRow(`SELECT signal_desktop_reaction_server_ts FROM messages WHERE message_id = 'signal:9000'`).Scan(&got9kDeskTS); err != nil || got9kDeskTS != 900 {
		t.Fatalf("dedupe survivor signal_desktop_reaction_server_ts = %d, %v; want 900", got9kDeskTS, err)
	}
}

func TestSignalQuotedMessageIDMatchesDesktopOnlyEditTimestamp(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "desktop-edit-quote.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const (
		convID   = "signal-group:ZGVza3RvcC1lZGl0LXF1b3Rl"
		sender   = "+15551234567"
		aciA     = "aaaaaaaa-1111-4444-8888-111111111111"
		sentTS   = int64(1_700_000_060_000)
		editTS   = int64(1_700_000_065_000)
		sourceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		msgID    = "signal:" + sourceID
	)
	if _, err := store.UpsertSignalDesktopMessageWithAuthorACI(
		&Message{
			MessageID:      msgID,
			ConversationID: convID,
			SenderName:     "Alice",
			SenderNumber:   sender,
			Body:           "edited on desktop only",
			TimestampMS:    sentTS,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       sourceID,
		},
		sender,
		[]string{sender},
		true,
		"", "", "", "", "", 0, editTS, aciA,
	); err != nil {
		t.Fatalf("UpsertSignalDesktopMessageWithAuthorACI(): %v", err)
	}
	gotByPhone, err := store.SignalQuotedMessageID(convID, nil, []string{sender}, false, editTS)
	if err != nil || gotByPhone != msgID {
		t.Fatalf("SignalQuotedMessageID(desktop editTS by phone) = (%q, %v), want %q", gotByPhone, err, msgID)
	}
	gotByACI, err := store.SignalQuotedMessageID(convID, nil, []string{aciA}, false, editTS)
	if err != nil || gotByACI != msgID {
		t.Fatalf("SignalQuotedMessageID(desktop editTS by author ACI) = (%q, %v), want %q", gotByACI, err, msgID)
	}
	gotWrongAuthor, err := store.SignalQuotedMessageID(convID, nil, []string{"bbbbbbbb-2222-4444-8888-222222222222"}, false, editTS)
	if err != nil || gotWrongAuthor != "" {
		t.Fatalf("SignalQuotedMessageID(desktop editTS wrong author) = (%q, %v), want empty", gotWrongAuthor, err)
	}

	// Composite outgoing collision fallback (signal:<sentTS>:<hash>) edited on
	// Desktop only must also resolve when quoted by its Desktop edit timestamp.
	const (
		compSentTS = int64(1_700_000_066_000)
		compEditTS = int64(1_700_000_068_000)
		compSender = "+15559990000"
		compSrcID  = "1700000066000:cccccccccccccccccccccccccccccccccccccccc"
		compMsgID  = "signal:" + compSrcID
	)
	if _, err := store.UpsertSignalDesktopMessage(
		&Message{
			MessageID:      compMsgID,
			ConversationID: convID,
			SenderName:     "Me",
			SenderNumber:   compSender,
			Body:           "composite outgoing edited on desktop",
			TimestampMS:    compSentTS,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       compSrcID,
		},
		compSender,
		[]string{compSender},
		true,
		"", "", "", "", "", 0, compEditTS,
	); err != nil {
		t.Fatalf("UpsertSignalDesktopMessage(composite outgoing): %v", err)
	}
	gotComp, err := store.SignalQuotedMessageID(convID, nil, []string{compSender}, true, compEditTS)
	if err != nil || gotComp != compMsgID {
		t.Fatalf("SignalQuotedMessageID(desktop editTS composite outgoing) = (%q, %v), want %q", gotComp, err, compMsgID)
	}
}

func TestSignalStartupDedupeTransfersConsistentAuthorACIAndRejectsConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dedupe-author-aci.db")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	const (
		convID  = "signal-group:ZGVkdXBlLWF1dGhvci1hY2k="
		phone   = "+15557776666"
		aciA    = "11111111-1111-4444-8888-111111111111"
		aciB    = "22222222-2222-4444-8888-222222222222"
		tsClean = int64(1_700_000_070_000)
		tsConf  = int64(1_700_000_071_000)
	)
	// Group 1: legacy survivor (longer body) outranks live copy carrying aciA;
	// startup dedupe must transfer aciA to the survivor.
	for _, m := range []*Message{
		{
			MessageID: "signal:100000000000000000000000000000000000a001", ConversationID: convID,
			SenderNumber: phone, Body: "longer legacy survivor body", TimestampMS: tsClean,
			SourcePlatform: "signal", SourceID: "100000000000000000000000000000000000a001",
		},
		{
			MessageID: "signal:100000000000000000000000000000000000a002", ConversationID: convID,
			SenderNumber: phone, Body: "short live", TimestampMS: tsClean,
			SourcePlatform: "signal", SourceID: "100000000000000000000000000000000000a002",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(
		`INSERT INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci) VALUES (?, ?, ?, ?)`,
		"signal:100000000000000000000000000000000000a002", convID, tsClean, aciA,
	); err != nil {
		t.Fatal(err)
	}
	// Group 2: two rows at the same (conv, phone, ts) carry conflicting proven
	// author ACIs (aciA vs aciB); startup dedupe must keep both authors separate
	// across reopen rather than deleting either copy or dropping their ACIs.
	for _, m := range []*Message{
		{
			MessageID: "signal:200000000000000000000000000000000000b001", ConversationID: convID,
			SenderNumber: phone, Body: "longer conflicting survivor", TimestampMS: tsConf,
			SourcePlatform: "signal", SourceID: "200000000000000000000000000000000000b001",
		},
		{
			MessageID: "signal:200000000000000000000000000000000000b002", ConversationID: convID,
			SenderNumber: phone, Body: "short conflicting", TimestampMS: tsConf,
			SourcePlatform: "signal", SourceID: "200000000000000000000000000000000000b002",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(
		`INSERT INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci) VALUES (?, ?, ?, ?), (?, ?, ?, ?)`,
		"signal:200000000000000000000000000000000000b001", convID, tsConf, aciA,
		"signal:200000000000000000000000000000000000b002", convID, tsConf, aciB,
	); err != nil {
		t.Fatal(err)
	}
	// Group 3: two copies of author A (A1 rank 1 with no media, A2 rank 2 with
	// image-A) alongside one copy of conflicting author B (B1 rank 1 with
	// image-B). Startup dedupe must transfer A2's attachment to A1 (grouped by
	// kept_id), delete A2, and preserve B1 intact.
	const tsAttach = int64(1_700_000_072_000)
	for _, m := range []*Message{
		{
			MessageID: "signal:300000000000000000000000000000000000c001", ConversationID: convID,
			SenderNumber: phone, Body: "author A surviving longer copy", TimestampMS: tsAttach,
			SourcePlatform: "signal", SourceID: "300000000000000000000000000000000000c001",
		},
		{
			MessageID: "signal:300000000000000000000000000000000000c002", ConversationID: convID,
			SenderNumber: phone, Body: "author A shorter", TimestampMS: tsAttach,
			MediaID: "signalatt:image-A", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: "300000000000000000000000000000000000c002",
		},
		{
			MessageID: "signal:300000000000000000000000000000000000c003", ConversationID: convID,
			SenderNumber: phone, Body: "author B message", TimestampMS: tsAttach,
			MediaID: "signalatt:image-B", MimeType: "image/png",
			SourcePlatform: "signal", SourceID: "300000000000000000000000000000000000c003",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(
		`INSERT INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci) VALUES (?, ?, ?, ?), (?, ?, ?, ?), (?, ?, ?, ?)`,
		"signal:300000000000000000000000000000000000c001", convID, tsAttach, aciA,
		"signal:300000000000000000000000000000000000c002", convID, tsAttach, aciA,
		"signal:300000000000000000000000000000000000c003", convID, tsAttach, aciB,
	); err != nil {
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

	foundClean, err := store.FindSignalMessageByAuthorACI(convID, aciA, tsClean)
	if err != nil || foundClean == nil || foundClean.MessageID != "signal:100000000000000000000000000000000000a001" {
		t.Fatalf("FindSignalMessageByAuthorACI(transferred) = (%+v, %v), want survivor", foundClean, err)
	}
	foundConfA, err := store.FindSignalMessageByAuthorACI(convID, aciA, tsConf)
	if err != nil || foundConfA == nil || foundConfA.MessageID != "signal:200000000000000000000000000000000000b001" {
		t.Fatalf("FindSignalMessageByAuthorACI(conflicting A) = (%+v, %v), want b001 preserved", foundConfA, err)
	}
	foundConfB, err := store.FindSignalMessageByAuthorACI(convID, aciB, tsConf)
	if err != nil || foundConfB == nil || foundConfB.MessageID != "signal:200000000000000000000000000000000000b002" {
		t.Fatalf("FindSignalMessageByAuthorACI(conflicting B) = (%+v, %v), want b002 preserved", foundConfB, err)
	}
	gotA1, err := store.GetMessageByID("signal:300000000000000000000000000000000000c001")
	if err != nil || gotA1 == nil || gotA1.MediaID != "signalatt:image-A" || gotA1.MimeType != "image/jpeg" {
		t.Fatalf("post-dedupe A1 = (%+v, %v), want inherited image-A", gotA1, err)
	}
	if gotA2, err := store.GetMessageByID("signal:300000000000000000000000000000000000c002"); err != nil || gotA2 != nil {
		t.Fatalf("post-dedupe A2 = (%+v, %v), want deleted", gotA2, err)
	}
	gotB1, err := store.GetMessageByID("signal:300000000000000000000000000000000000c003")
	if err != nil || gotB1 == nil || gotB1.MediaID != "signalatt:image-B" || gotB1.MimeType != "image/png" {
		t.Fatalf("post-dedupe B1 = (%+v, %v), want preserved image-B", gotB1, err)
	}

	// Survivor prediction with an existing proven A and longer unproven U in
	// the same slot must NOT fold incoming author B into U, because startup
	// dedupe would separate A, U, and B into three partitions once B exists.
	const tsPred = int64(1_700_000_073_000)
	for _, m := range []*Message{
		{
			MessageID: "signal:400000000000000000000000000000000000d001", ConversationID: convID,
			SenderNumber: phone, Body: "proven A", TimestampMS: tsPred,
			SourcePlatform: "signal", SourceID: "400000000000000000000000000000000000d001",
		},
		{
			MessageID: "signal:400000000000000000000000000000000000d002", ConversationID: convID,
			SenderNumber: phone, Body: "much longer unproven message U", TimestampMS: tsPred,
			SourcePlatform: "signal", SourceID: "400000000000000000000000000000000000d002",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(
		`INSERT INTO signal_message_author_acis (message_id, conversation_id, timestamp_ms, author_aci) VALUES (?, ?, ?, ?)`,
		"signal:400000000000000000000000000000000000d001", convID, tsPred, aciA,
	); err != nil {
		t.Fatal(err)
	}
	candB := &Message{
		MessageID: "signal:400000000000000000000000000000000000d003", ConversationID: convID,
		SenderNumber: phone, Body: "short B", TimestampMS: tsPred,
		SourcePlatform: "signal", SourceID: "400000000000000000000000000000000000d003",
	}
	if survID, _, err := store.SignalDuplicateSurvivorWithEditedAndACI(candB, 0, aciB); err != nil || survID != "" {
		t.Fatalf("SignalDuplicateSurvivorWithEditedAndACI(conflicting B against A+U) = (%q, %v), want \"\"", survID, err)
	}

	// P2-5: Startup dedupe must preserve a losing Desktop duplicate's edit
	// timestamp (200) in signal_desktop_edit_history without promoting it into
	// live signal_edit_times, so both quote and edit-time lookups find the
	// surviving live-edited message (edited at 300) after close/reopen.
	const tsDeskHist = int64(1_700_000_074_000)
	liveSurvID := "signal:500000000000000000000000000000000000e001"
	deskDupID := "signal:500000000000000000000000000000000000e002"
	for _, m := range []*Message{
		{
			MessageID: liveSurvID, ConversationID: convID, SenderNumber: phone,
			Body: "live edited at 300", TimestampMS: tsDeskHist, Edited: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(liveSurvID, "signal:"),
		},
		{
			MessageID: deskDupID, ConversationID: convID, SenderNumber: phone,
			Body: "desktop edited at 200", TimestampMS: tsDeskHist,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(deskDupID, "signal:"),
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AddSignalEditTime(liveSurvID, tsDeskHist+300); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO signal_desktop_edited (message_id, edit_ts) VALUES (?, ?)`, deskDupID, tsDeskHist+200); err != nil {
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

	if byLive, err := store.SignalMessagesEditedAt(convID, tsDeskHist+200); err != nil || len(byLive) != 0 {
		t.Fatalf("SignalMessagesEditedAt(losing desktop edit 200) = (%+v, %v), want none (not promoted)", byLive, err)
	}
	if byDesk, err := store.SignalMessagesDesktopEditedAt(convID, tsDeskHist+200); err != nil || len(byDesk) != 1 || byDesk[0].MessageID != liveSurvID {
		t.Fatalf("SignalMessagesDesktopEditedAt(preserved desktop edit 200) = (%+v, %v), want %q", byDesk, err, liveSurvID)
	}
	if quotedID, err := store.SignalQuotedMessageID(convID, nil, []string{phone}, false, tsDeskHist+200); err != nil || quotedID != liveSurvID {
		t.Fatalf("SignalQuotedMessageID(preserved desktop edit 200) = (%q, %v), want %q", quotedID, err, liveSurvID)
	}

	// P2-4: Direct quote match + second durable-ACI match at the same
	// (conv, ACI, ts) must fail closed as ambiguous rather than returning the
	// single reconstructible direct match.
	const tsAmbig = int64(1_700_000_075_000)
	directACIID := "signal:600000000000000000000000000000000000f001"
	phoneHistID := "signal:600000000000000000000000000000000000f002"
	for _, m := range []*Message{
		{
			MessageID: directACIID, ConversationID: convID, SenderNumber: aciA,
			Body: "aci-keyed", TimestampMS: tsAmbig, Status: "received",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(directACIID, "signal:"),
		},
		{
			MessageID: phoneHistID, ConversationID: convID, SenderNumber: "+15559998888",
			Body: "historical phone-keyed", TimestampMS: tsAmbig, Status: "received",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(phoneHistID, "signal:"),
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordSignalMessageAuthorACI(directACIID, convID, tsAmbig, aciA); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSignalMessageAuthorACI(phoneHistID, convID, tsAmbig, aciA); err != nil {
		t.Fatal(err)
	}
	if gotAmbig, err := store.SignalQuotedMessageIDWithExplicitACI(convID, []string{directACIID}, []string{aciA}, aciA, false, tsAmbig); err != nil || gotAmbig != "" {
		t.Fatalf("SignalQuotedMessageIDWithExplicitACI(direct + durable ACI collision) = (%q, %v), want \"\"", gotAmbig, err)
	}
}

func TestSignalQuotedMessageIDRejectsTiedLiveAndDesktopEditsAndUsesIndexedPlans(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "tied-edits-and-plans.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const (
		convID     = "signal-group:dGllZC1lZGl0cy10ZXN0"
		phone      = "+15558887654"
		aciA       = "aaaaaaaa-3333-4444-8888-333333333333"
		sent1TS    = int64(1_700_000_080_000)
		sent2TS    = int64(1_700_000_081_000)
		liveEditTS = int64(1_700_000_085_000)
		deskEditTS = int64(1_700_000_086_000)
	)
	// Seed two distinct messages from aciA: one phone-keyed (with durable ACI
	// provenance) and one ACI-keyed, both sharing liveEditTS and deskEditTS.
	live1ID := "signal:300000000000000000000000000000000000a001"
	live2ID := "signal:300000000000000000000000000000000000a002"
	for _, m := range []*Message{
		{
			MessageID: live1ID, ConversationID: convID, SenderNumber: phone,
			Body: "first phone-keyed", TimestampMS: sent1TS, Status: "received",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(live1ID, "signal:"),
		},
		{
			MessageID: live2ID, ConversationID: convID, SenderNumber: aciA,
			Body: "second aci-keyed", TimestampMS: sent2TS, Status: "received",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(live2ID, "signal:"),
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordSignalMessageAuthorACI(live1ID, convID, sent1TS, aciA); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{
			MessageID: live1ID, ConversationID: convID, SenderNumber: phone,
			Body: "first live edited", TimestampMS: sent1TS, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(live1ID, "signal:"),
		},
		{
			MessageID: live2ID, ConversationID: convID, SenderNumber: aciA,
			Body: "second live edited", TimestampMS: sent2TS, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(live2ID, "signal:"),
		},
	} {
		if err := store.UpdateExistingSignalEditWithReplyAuth(m, liveEditTS, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	if gotLiveTie, err := store.SignalQuotedMessageID(convID, nil, []string{aciA}, false, liveEditTS); err != nil || gotLiveTie != "" {
		t.Fatalf("SignalQuotedMessageID(tied live edit_ts) = (%q, %v), want empty fail-closed", gotLiveTie, err)
	}

	// Desktop-only tied edit_ts across two distinct messages must also fail closed.
	if _, err := store.db.Exec(
		`INSERT OR REPLACE INTO signal_desktop_edited (message_id, edit_ts) VALUES (?, ?), (?, ?)`,
		live1ID, deskEditTS, live2ID, deskEditTS,
	); err != nil {
		t.Fatal(err)
	}
	if gotDeskTie, err := store.SignalQuotedMessageID(convID, nil, []string{aciA}, false, deskEditTS); err != nil || gotDeskTie != "" {
		t.Fatalf("SignalQuotedMessageID(tied desktop edit_ts) = (%q, %v), want empty fail-closed", gotDeskTie, err)
	}

	// Verify bounded indexed query plans (no conversation-wide scans or temp B-trees).
	readPlan := func(query string, args ...any) string {
		t.Helper()
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
		}
		defer rows.Close()
		var parts []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			parts = append(parts, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("plan rows.Err(): %v", err)
		}
		return strings.Join(parts, " | ")
	}

	compPlan := readPlan(`
		SELECT `+messageColumns+`
		FROM messages
		WHERE message_id >= ? AND message_id < ?
			AND +conversation_id = ?
			AND source_platform = 'signal'
			AND is_from_me != 0
			AND trim(sender_number) != ''
			AND trim(source_id) NOT LIKE 'received:%'
		ORDER BY message_id ASC
	`, "signal:1700000080000:", "signal:1700000080000;", convID)
	if !strings.Contains(compPlan, "sqlite_autoindex_messages_1") || strings.Contains(compPlan, "TEMP B-TREE") || strings.Contains(compPlan, "idx_messages_conv_ts") {
		t.Fatalf("composite fallback plan = %q, want PK range scan without temp B-tree or idx_messages_conv_ts", compPlan)
	}

	aciLookupPlan := readPlan(`
		SELECT `+prefixedMessageColumns("m")+`
		FROM signal_message_author_acis AS a
		CROSS JOIN messages AS m ON m.message_id = a.message_id
		WHERE a.conversation_id = ? AND a.author_aci = ? AND a.timestamp_ms = ?
			AND +m.conversation_id = ?
		LIMIT 2
	`, convID, aciA, sent1TS, convID)
	if !strings.Contains(aciLookupPlan, "idx_signal_message_author_acis_lookup") || strings.Contains(aciLookupPlan, "TEMP B-TREE") || strings.Contains(aciLookupPlan, "idx_messages_conv_ts") {
		t.Fatalf("author ACI join plan = %q, want idx_signal_message_author_acis_lookup without TEMP B-TREE or idx_messages_conv_ts", aciLookupPlan)
	}

	deskLookupPlan := readPlan(`
		SELECT `+prefixedMessageColumns("m")+`
		FROM signal_desktop_edited AS e
		CROSS JOIN messages AS m ON m.message_id = e.message_id
		WHERE e.edit_ts = ?
			AND +m.conversation_id = ?
	`, deskEditTS, convID)
	if !strings.Contains(deskLookupPlan, "idx_signal_desktop_edited_edit_ts") || strings.Contains(deskLookupPlan, "TEMP B-TREE") || strings.Contains(deskLookupPlan, "idx_messages_conv_ts") {
		t.Fatalf("desktop edit_ts join plan = %q, want idx_signal_desktop_edited_edit_ts without TEMP B-TREE or idx_messages_conv_ts", deskLookupPlan)
	}

	// Undated edit (editedMS=0) must NOT overwrite a dated edit in legacy store.
	if err := store.UpdateExistingSignalEditWithAuthorAndReplyAuth(&Message{
		MessageID: live1ID, ConversationID: convID, SenderNumber: phone,
		Body: "undated overwrite attempt", TimestampMS: sent1TS, Status: "received", Edited: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(live1ID, "signal:"),
	}, 0, false, aciA, nil); err != nil {
		t.Fatalf("UpdateExistingSignalEditWithAuthorAndReplyAuth(undated): %v", err)
	}
	if gotAfterUndated, err := store.GetMessageByID(live1ID); err != nil || gotAfterUndated == nil || gotAfterUndated.Body != "first live edited" {
		t.Fatalf("legacy undated edit overwrote dated edit: (%+v, %v)", gotAfterUndated, err)
	}
	// Concurrent author ACI reassignment to B must cause A's edit transaction
	// to fail with ErrMessageNotFound rather than mutating B's row.
	const aciB = "bbbbbbbb-4444-4444-8888-444444444444"
	if err := store.RecordSignalMessageAuthorACI(live1ID, convID, sent1TS, aciB); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE signal_message_author_acis SET author_aci = ? WHERE message_id = ?`, aciB, live1ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateExistingSignalEditWithAuthorAndReplyAuth(&Message{
		MessageID: live1ID, ConversationID: convID, SenderNumber: phone,
		Body: "stale A edit racing B reassignment", TimestampMS: sent1TS, Status: "received", Edited: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(live1ID, "signal:"),
	}, liveEditTS+1_000, true, aciA, nil); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("UpdateExistingSignalEditWithAuthorAndReplyAuth(reassigned ACI) = %v, want ErrMessageNotFound", err)
	}
	if gotAfterRace, err := store.GetMessageByID(live1ID); err != nil || gotAfterRace == nil || gotAfterRace.Body != "first live edited" {
		t.Fatalf("reassigned row was mutated by stale A edit: (%+v, %v)", gotAfterRace, err)
	}

	// Missing-edit placeholder ACI provenance alone must NEVER authorize
	// ExclusiveSignalAuthorACIInConversation or HasExclusiveSignalAuthorACIInConversation.
	const phOnlyConv = "signal:+15550008888"
	if existingID, err := store.UpsertSignalMissingEditPlaceholderWithAuthorAndReplyAuth(&Message{
		MessageID:      "signal:missing-edit:ph-only-1",
		ConversationID: phOnlyConv,
		SenderNumber:   "+15550008888",
		Body:           "missing edit only",
		TimestampMS:    1_700_000_099_000,
		Status:         "received",
		IsFromMe:       false,
		Edited:         true,
		SourcePlatform: "signal",
		SourceID:       "missing-edit:ph-only-1",
	}, 1_700_000_099_500, true, nil, aciA, nil); err != nil || existingID != "" {
		t.Fatalf("UpsertSignalMissingEditPlaceholderWithAuthorAndReplyAuth = (%q, %v), want (\"\", nil)", existingID, err)
	}
	if sole, ok, err := store.ExclusiveSignalAuthorACIInConversation(phOnlyConv); err != nil || ok || sole != "" {
		t.Fatalf("ExclusiveSignalAuthorACIInConversation(placeholder-only) = (%q, %v, %v), want (\"\", false, nil)", sole, ok, err)
	}
	if hasExcl, err := store.HasExclusiveSignalAuthorACIInConversation(phOnlyConv, aciA); err != nil || hasExcl {
		t.Fatalf("HasExclusiveSignalAuthorACIInConversation(placeholder-only) = (%v, %v), want (false, nil)", hasExcl, err)
	}

	// Conflicting proven authors sharing a phone number and timestamp must
	// survive startup deduplication (dedupeSignalMessages on reopen) with both
	// messages, bodies, durable author ACIs, attachments, and reply links intact.
	const sepConv = "signal:+15550007777"
	const sepPhone = "+15550007777"
	const sepTS = int64(1_700_000_120_000)
	parentA := &Message{
		MessageID: "signal:sep-parent-a", ConversationID: sepConv, SenderNumber: sepPhone,
		Body: "parent A", TimestampMS: sepTS - 5_000, Status: "received",
		SourcePlatform: "signal", SourceID: "sep-parent-a",
	}
	if err := store.UpsertSignalMessage(parentA); err != nil {
		t.Fatal(err)
	}
	msgA := &Message{
		MessageID: "signal:sep-shared-slot", ConversationID: sepConv, SenderNumber: sepPhone,
		Body: "author A body", TimestampMS: sepTS, Status: "received",
		MediaID: "signalatt:a.jpg", MimeType: "image/jpeg", ReplyToID: parentA.MessageID,
		SourcePlatform: "signal", SourceID: "sep-shared-slot",
	}
	if err := store.UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACI(msgA, nil, "", false, nil, aciA); err != nil {
		t.Fatalf("upsert sep msgA: %v", err)
	}
	msgB := &Message{
		MessageID: "signal:sep-shared-slot", ConversationID: sepConv, SenderNumber: sepPhone,
		Body: "author B body", TimestampMS: sepTS, Status: "received",
		MediaID: "signalatt:b.jpg", MimeType: "image/jpeg",
		SourcePlatform: "signal", SourceID: "sep-shared-slot",
	}
	if err := store.UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACI(msgB, nil, "", false, nil, aciB); err != nil {
		t.Fatalf("upsert sep msgB: %v", err)
	}
	if msgB.MessageID == msgA.MessageID {
		t.Fatalf("conflicting author B was not separated from A: both %q", msgA.MessageID)
	}
	if err := store.dedupeSignalMessages(); err != nil {
		t.Fatalf("dedupeSignalMessages(conflicting authors): %v", err)
	}
	gotA, err := store.GetMessageByID(msgA.MessageID)
	if err != nil || gotA == nil || gotA.Body != "author A body" || gotA.MediaID != "signalatt:a.jpg" || gotA.ReplyToID != parentA.MessageID {
		t.Fatalf("post-dedupe msgA = (%+v, %v), want preserved body/media/reply", gotA, err)
	}
	gotB, err := store.GetMessageByID(msgB.MessageID)
	if err != nil || gotB == nil || gotB.Body != "author B body" || gotB.MediaID != "signalatt:b.jpg" {
		t.Fatalf("post-dedupe msgB = (%+v, %v), want preserved body/media", gotB, err)
	}
	if gotACIA, err := store.SignalMessageAuthorACI(msgA.MessageID); err != nil || gotACIA != aciA {
		t.Fatalf("post-dedupe msgA author_aci = (%q, %v), want %q", gotACIA, err, aciA)
	}
	if gotACIB, err := store.SignalMessageAuthorACI(msgB.MessageID); err != nil || gotACIB != aciB {
		t.Fatalf("post-dedupe msgB author_aci = (%q, %v), want %q", gotACIB, err, aciB)
	}

	// P2-3 + P2-4: Unverified senderless composite (owned by oldAcctA) edited at
	// editE with NO numeric row at editE must be rejected by BOTH
	// SignalQuotedMessageID (for newAcctB) AND UpsertSignalMissingEditPlaceholder
	// (preserving the missing-edit placeholder instead of returning the
	// displaced composite).
	const (
		oldAcctA = "+15551110001"
		newAcctB = "+15552220002"
		compT    = int64(1_700_000_130_000)
		compE    = int64(1_700_000_135_000)
	)
	oldCompID := fmt.Sprintf("signal:%d:%s", compT, v2keys.SignalIncomingSourceID(sepConv, oldAcctA, compT))
	if err := store.UpsertMessage(&Message{
		MessageID:      oldCompID,
		ConversationID: sepConv,
		SenderNumber:   "",
		Body:           "old account composite",
		TimestampMS:    compT,
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(oldCompID, "signal:"),
	}); err != nil {
		t.Fatalf("seed old composite: %v", err)
	}
	if err := store.AddSignalEditTime(oldCompID, compE); err != nil {
		t.Fatalf("AddSignalEditTime(old composite): %v", err)
	}
	if gotQuote, err := store.SignalQuotedMessageID(sepConv, nil, []string{newAcctB}, true, compE); err != nil || gotQuote != "" {
		t.Fatalf("SignalQuotedMessageID(unverified senderless composite at editE) = (%q, %v), want \"\"", gotQuote, err)
	}
	phMsg := &Message{
		MessageID:      fmt.Sprintf("signal:missing-edit:%d", compE),
		ConversationID: sepConv,
		SenderNumber:   newAcctB,
		Body:           "new account edit",
		TimestampMS:    compE,
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       fmt.Sprintf("missing-edit:%d", compE),
	}
	if existingID, err := store.UpsertSignalMissingEditPlaceholder(phMsg, compE+500, true, []string{newAcctB}); err != nil || existingID != "" {
		t.Fatalf("UpsertSignalMissingEditPlaceholder(displaced composite) = (%q, %v), want \"\" (preserve placeholder)", existingID, err)
	}
	if gotPH, err := store.GetMessageByID(phMsg.MessageID); err != nil || gotPH == nil {
		t.Fatalf("missing-edit placeholder was not preserved: (%+v, %v)", gotPH, err)
	}

	// P2-2: Placeholder recovery must check BOTH live signal_edit_times AND
	// Desktop edit history; when two same-sender messages match the target
	// edit time (one via live history, one via Desktop history), preserve the
	// placeholder instead of returning the first candidate.
	const ambEditTS = int64(1_700_000_139_000)
	ambLiveID := "signal:1700000138000"
	ambDeskID := "signal:1700000138100"
	for _, m := range []*Message{
		{
			MessageID: ambLiveID, ConversationID: sepConv, SenderNumber: newAcctB,
			Body: "live edited", TimestampMS: 1_700_000_138_000, IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: "1700000138000",
		},
		{
			MessageID: ambDeskID, ConversationID: sepConv, SenderNumber: newAcctB,
			Body: "desktop edited", TimestampMS: 1_700_000_138_100, IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700000138100",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed amb msg %s: %v", m.MessageID, err)
		}
	}
	if err := store.AddSignalEditTime(ambLiveID, ambEditTS); err != nil {
		t.Fatalf("AddSignalEditTime(ambLiveID): %v", err)
	}
	if err := store.RecordSignalDesktopEditHistory(ambDeskID, ambEditTS); err != nil {
		t.Fatalf("RecordSignalDesktopEditHistory(ambDeskID): %v", err)
	}
	ambPH := &Message{
		MessageID: fmt.Sprintf("signal:missing-edit:%d", ambEditTS), ConversationID: sepConv,
		SenderNumber: newAcctB, Body: "ambiguous edit", TimestampMS: ambEditTS, IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("missing-edit:%d", ambEditTS),
	}
	if existingID, err := store.UpsertSignalMissingEditPlaceholder(ambPH, ambEditTS+100, true, []string{newAcctB}); err != nil || existingID != "" {
		t.Fatalf("UpsertSignalMissingEditPlaceholder(live+desktop ambiguity) = (%q, %v), want \"\"", existingID, err)
	}

	// P2-4: Incoming parent with blank SenderNumber and matching durable ACI
	// must be accepted by UpdateSignalMessageReplyToWithAuthor.
	const blankParentID = "signal:blank-sender-aci-parent"
	const replyChildID = "signal:reply-to-blank-aci-parent"
	if err := store.UpsertMessage(&Message{
		MessageID: blankParentID, ConversationID: sepConv, SenderNumber: "",
		Body: "incoming with durable ACI only", TimestampMS: 1_700_000_140_000, IsFromMe: false,
		SourcePlatform: "signal", SourceID: "blank-sender-aci-parent",
	}); err != nil {
		t.Fatalf("seed blankParentID: %v", err)
	}
	if err := store.RecordSignalMessageAuthorACI(blankParentID, sepConv, 1_700_000_140_000, aciA); err != nil {
		t.Fatalf("RecordSignalMessageAuthorACI(blankParentID): %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: replyChildID, ConversationID: sepConv, SenderNumber: newAcctB,
		Body: "replying", TimestampMS: 1_700_000_140_500, IsFromMe: true,
		SourcePlatform: "signal", SourceID: "reply-to-blank-aci-parent",
	}); err != nil {
		t.Fatalf("seed replyChildID: %v", err)
	}
	if updated, err := store.SetSignalReplyToIfUnresolvedForSourceAndAuthor(replyChildID, "", blankParentID, []string{aciA}, false); err != nil || !updated {
		t.Fatalf("SetSignalReplyToIfUnresolvedForSourceAndAuthor(blank-sender durable ACI parent) = (%v, %v), want (true, nil)", updated, err)
	}

	// P2-3 + P2-4 + P2-5 + P2-6 + P2-7 (R76):
	// 1) RecordSignalDesktopSkippedDuplicateProvenance rejects mismatched
	//    conversations AND blank-sender replacements when candidate has a known sender.
	// 2) SignalDuplicateSurvivorWithEditedAndACI separates opposite directions.
	// 3) Equal-timestamp legacy UpdateExistingSignalEdit preserves existing body & media.
	if matched, err := store.RecordSignalDesktopSkippedDuplicateProvenance(ambDeskID, "signal:+19999999999", 1_700_000_138_100, true, newAcctB, []string{newAcctB}, "", ambEditTS+999); err != nil || matched {
		t.Fatalf("RecordSignalDesktopSkippedDuplicateProvenance(mismatched conv) = (%v, %v), want (false, nil)", matched, err)
	}
	if byWrong, err := store.SignalMessagesDesktopEditedAt(sepConv, ambEditTS+999); err != nil || len(byWrong) != 0 {
		t.Fatalf("mismatched conv wrote desktop history: (%+v, %v), want none", byWrong, err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET sender_number = '' WHERE message_id = ?`, ambDeskID); err != nil {
		t.Fatalf("blank sender for P2-3 check: %v", err)
	}
	if matched, err := store.RecordSignalDesktopSkippedDuplicateProvenance(ambDeskID, sepConv, 1_700_000_138_100, true, newAcctB, []string{newAcctB}, "", ambEditTS+888); err != nil || matched {
		t.Fatalf("RecordSignalDesktopSkippedDuplicateProvenance(blank-sender replacement) = (%v, %v), want (false, nil)", matched, err)
	}
	if byBlank, err := store.SignalMessagesDesktopEditedAt(sepConv, ambEditTS+888); err != nil || len(byBlank) != 0 {
		t.Fatalf("blank-sender replacement wrote desktop history: (%+v, %v), want none", byBlank, err)
	}
	if survID, _, err := store.SignalDuplicateSurvivorWithEditedAndACI(&Message{
		MessageID: "signal:incoming-same-ts-diff-dir", ConversationID: sepConv,
		SenderNumber: newAcctB, Body: "incoming at same ts", TimestampMS: 1_700_000_138_000,
		IsFromMe: false, SourcePlatform: "signal", SourceID: "incoming-same-ts-diff-dir",
	}, 0, ""); err != nil || survID != "" {
		t.Fatalf("SignalDuplicateSurvivorWithEditedAndACI(opposite direction) = (%q, %v), want \"\"", survID, err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "signal:eq-legacy-edit", ConversationID: sepConv,
		SenderNumber: newAcctB, Body: "before", MediaID: "old-media", MimeType: "image/jpeg",
		TimestampMS: 1_700_000_141_000, IsFromMe: true, Edited: true,
		SourcePlatform: "signal", SourceID: "eq-legacy-edit",
	}); err != nil {
		t.Fatalf("seed eq-legacy-edit: %v", err)
	}
	if err := store.AddSignalEditTime("signal:eq-legacy-edit", 1_700_000_141_800); err != nil {
		t.Fatalf("AddSignalEditTime(eq-legacy-edit): %v", err)
	}
	if err := store.UpdateExistingSignalEdit(&Message{
		MessageID: "signal:eq-legacy-edit", ConversationID: sepConv,
		SenderNumber: newAcctB, Body: "after", MediaID: "new-media", MimeType: "image/png",
		TimestampMS: 1_700_000_141_000, IsFromMe: true, Edited: true,
		SourcePlatform: "signal", SourceID: "eq-legacy-edit",
	}, 1_700_000_141_800, true); err != nil {
		t.Fatalf("UpdateExistingSignalEdit(equal timestamp): %v", err)
	}
	if gotEq, err := store.GetMessageByID("signal:eq-legacy-edit"); err != nil || gotEq == nil || gotEq.Body != "before" || gotEq.MediaID != "old-media" {
		t.Fatalf("equal-ts legacy edit overwrote content: (%+v, %v), want body='before' media='old-media'", gotEq, err)
	}

	// Round 77 P2-7: Equal-watermark Desktop snapshot replay must preserve
	// existing media fields (not just body), and equal-watermark placeholder
	// completion must preserve conflicting body and must not copy media.
	const deskEqID = "signal:desk-eq-media"
	const deskEqTS = int64(1_700_000_142_000)
	const deskEqEditTS = int64(1_700_000_142_500)
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: deskEqID, ConversationID: sepConv, SenderNumber: newAcctB,
		Body: "before", MediaID: "old-desk-media", MimeType: "image/jpeg",
		TimestampMS: deskEqTS, IsFromMe: true,
		SourcePlatform: "signal", SourceID: "desk-eq-media",
	}, newAcctB, []string{newAcctB}, true, "", "", "", "", "", 0, deskEqEditTS); err != nil {
		t.Fatalf("UpsertSignalDesktopMessage(seed): %v", err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: deskEqID, ConversationID: sepConv, SenderNumber: newAcctB,
		Body: "before", MediaID: "new-desk-media", MimeType: "image/png",
		TimestampMS: deskEqTS, IsFromMe: true,
		SourcePlatform: "signal", SourceID: "desk-eq-media",
	}, newAcctB, []string{newAcctB}, true, "", "", "", "", "", 0, deskEqEditTS); err != nil {
		t.Fatalf("UpsertSignalDesktopMessage(equal-ts replay): %v", err)
	}
	if gotDeskEq, err := store.GetMessageByID(deskEqID); err != nil || gotDeskEq == nil || gotDeskEq.Body != "before" || gotDeskEq.MediaID != "old-desk-media" || gotDeskEq.MimeType != "image/jpeg" {
		t.Fatalf("equal-ts Desktop replay overwrote media: (%+v, %v), want body='before' media='old-desk-media' mime='image/jpeg'", gotDeskEq, err)
	}

	const phEqTargetID = "signal:1700000143000"
	const phEqTS = int64(1_700_000_143_000)
	const phEqEditTS = int64(1_700_000_143_500)
	phEq := &Message{
		MessageID: fmt.Sprintf("signal:missing-edit:%d", phEqTS), ConversationID: sepConv,
		SenderNumber: newAcctB, Body: "ph conflicting body", MediaID: "ph-media", MimeType: "image/webp",
		TimestampMS: phEqTS, IsFromMe: true, Edited: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("missing-edit:%d", phEqTS),
	}
	if existingID, err := store.UpsertSignalMissingEditPlaceholder(phEq, phEqEditTS, true, []string{newAcctB}); err != nil || existingID != "" {
		t.Fatalf("UpsertSignalMissingEditPlaceholder(phEq) = (%q, %v), want \"\"", existingID, err)
	}
	if _, err := store.UpsertSignalDesktopMessage(&Message{
		MessageID: phEqTargetID, ConversationID: sepConv, SenderNumber: newAcctB,
		Body: "desktop winning body", TimestampMS: phEqTS, IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000143000",
	}, newAcctB, []string{newAcctB}, true, "", "", "", "", "", 0, phEqEditTS); err != nil {
		t.Fatalf("UpsertSignalDesktopMessage(equal-ts placeholder): %v", err)
	}
	if gotPHEq, err := store.GetMessageByID(phEqTargetID); err != nil || gotPHEq == nil || gotPHEq.Body != "desktop winning body" || gotPHEq.MediaID != "" {
		t.Fatalf("equal-ts placeholder overwrote body or copied media: (%+v, %v), want body='desktop winning body' media=''", gotPHEq, err)
	}

	// Round 79 P2-3: Replaying an unedited original with old media against an
	// exact-target dated live edit with new media must preserve the edited media.
	const exactEditMediaID = "signal:1700000144000"
	const exactEditMediaTS = int64(1_700_000_144_000)
	if err := store.UpsertMessage(&Message{
		MessageID: exactEditMediaID, ConversationID: sepConv, SenderNumber: newAcctB,
		Body: "original caption", MediaID: "old.jpg", MimeType: "image/jpeg",
		TimestampMS: exactEditMediaTS, IsFromMe: false,
		SourcePlatform: "signal", SourceID: "1700000144000",
	}); err != nil {
		t.Fatalf("seed exactEditMediaID: %v", err)
	}
	if err := store.UpdateExistingSignalEdit(&Message{
		MessageID: exactEditMediaID, ConversationID: sepConv, SenderNumber: newAcctB,
		Body: "edited caption", MediaID: "new.png", MimeType: "image/png",
		TimestampMS: exactEditMediaTS, IsFromMe: false, Edited: true,
		SourcePlatform: "signal", SourceID: "1700000144000",
	}, exactEditMediaTS+200, true); err != nil {
		t.Fatalf("UpdateExistingSignalEdit(exactEditMediaID): %v", err)
	}
	if err := store.UpsertSignalMessageCompletingPlaceholder(&Message{
		MessageID: exactEditMediaID, ConversationID: sepConv, SenderNumber: newAcctB,
		Body: "original caption", MediaID: "old.jpg", MimeType: "image/jpeg",
		TimestampMS: exactEditMediaTS, IsFromMe: false,
		SourcePlatform: "signal", SourceID: "1700000144000",
	}, "", true); err != nil {
		t.Fatalf("UpsertSignalMessageCompletingPlaceholder(replay original): %v", err)
	}
	if gotExact, err := store.GetMessageByID(exactEditMediaID); err != nil || gotExact == nil || gotExact.Body != "edited caption" || gotExact.MediaID != "new.png" || gotExact.MimeType != "image/png" {
		t.Fatalf("original replay overwrote exact edited media: (%+v, %v), want body='edited caption' media='new.png' mime='image/png'", gotExact, err)
	}

	if err := store.DeleteMessageByID(ambDeskID); err != nil {
		t.Fatalf("DeleteMessageByID(ambDeskID): %v", err)
	}
	var leftoverHist int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM signal_desktop_edit_history WHERE message_id = ?`, ambDeskID).Scan(&leftoverHist); err != nil || leftoverHist != 0 {
		t.Fatalf("signal_desktop_edit_history rows after DeleteMessageByID = (%d, %v), want 0", leftoverHist, err)
	}
}
