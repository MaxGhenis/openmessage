package db

import (
	"path/filepath"
	"reflect"
	"testing"
)

const (
	foldTestConversation = "signal:+15551234567"
	foldTestDrop         = "signal:local:copy"
	foldTestKeep         = "signal:1700000000123"
)

// foldTestStore holds two copies of one outgoing Signal text, the second with
// the text from before an edit, and, for each column that can name a message, a
// row that names the first copy.
func foldTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	for _, m := range []*Message{
		{MessageID: foldTestDrop, SourceID: "local:copy", SenderName: "Max", SenderNumber: "+15550001111", Body: "on my way", IsFromMe: true, Reactions: `[{"emoji":"👍"}]`, ReplyToID: "signal:question", Edited: true},
		{MessageID: foldTestKeep, SourceID: "1700000000123", Body: "on my wya", IsFromMe: true},
		{MessageID: "signal:reply", Body: "great", ReplyToID: foldTestDrop},
	} {
		m.ConversationID, m.TimestampMS, m.Status, m.SourcePlatform = foldTestConversation, 1_700_000_000_123, "sent", "signal"
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", m.MessageID, err)
		}
	}
	if err := store.CreateScheduledMessage(&ScheduledMessage{ID: "sched", ConversationID: foldTestConversation, ReplyToID: foldTestDrop, SentMessageID: foldTestDrop}); err != nil {
		t.Fatalf("CreateScheduledMessage: %v", err)
	}
	if _, _, err := store.ClaimOutgoingSendKey("key", foldTestConversation); err != nil {
		t.Fatalf("ClaimOutgoingSendKey: %v", err)
	}
	if err := store.CompleteOutgoingSendKey("key", foldTestDrop, OutgoingSendStatusSent); err != nil {
		t.Fatalf("CompleteOutgoingSendKey: %v", err)
	}
	return store
}

func foldTestRows(t *testing.T, store *Store) map[string]Message {
	t.Helper()
	messages, err := store.GetMessagesByConversation(foldTestConversation, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	rows := map[string]Message{}
	for _, m := range messages {
		rows[m.MessageID] = *m
	}
	return rows
}

func TestFoldOutgoingSignalTextMovesEveryReference(t *testing.T) {
	store := foldTestStore(t)
	want := foldTestRows(t, store)[foldTestDrop]
	if folded, err := store.FoldOutgoingSignalText(foldTestDrop, foldTestKeep); err != nil || !folded {
		t.Fatalf("FoldOutgoingSignalText = %t, %v; want a fold", folded, err)
	}

	rows := foldTestRows(t, store)
	want.MessageID, want.SourceID = foldTestKeep, "1700000000123"
	if len(rows) != 2 || rows[foldTestKeep] != want {
		t.Fatalf("rows after the fold = %+v, want the reply and %+v", rows, want)
	}
	if rows["signal:reply"].ReplyToID != foldTestKeep {
		t.Fatalf("reply points at %q, want the kept copy", rows["signal:reply"].ReplyToID)
	}
	scheduled, err := store.GetScheduledMessage("sched")
	if err != nil || scheduled.ReplyToID != foldTestKeep || scheduled.SentMessageID != foldTestKeep {
		t.Fatalf("scheduled message = %+v, %v; want both links on the kept copy", scheduled, err)
	}
	if key, err := store.GetOutgoingSendKey("key"); err != nil || key.MessageID != foldTestKeep {
		t.Fatalf("send key = %+v, %v; want the kept copy", key, err)
	}
	if inSync, err := searchIndexInSync(store.db); err != nil || !inSync {
		t.Fatalf("search index in sync = %t, %v", inSync, err)
	}
	if _, err := store.db.Exec(`INSERT INTO ` + searchIndexTable + `(` + searchIndexTable + `, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Fatalf("search index integrity check: %v", err)
	}
	if folded, err := store.FoldOutgoingSignalText(foldTestDrop, foldTestKeep); err != nil || folded {
		t.Fatalf("second fold = %t, %v; want nothing to do", folded, err)
	}
}

// The kept row's own reactions and reply link win, and an import that doesn't
// know the account leaves its sender number. Once edited, it folds when the
// texts agree.
func TestFoldOutgoingSignalTextKeepsTheKeptRowsFields(t *testing.T) {
	store := foldTestStore(t)
	if err := store.EditMessage(foldTestKeep, "on my way"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET reactions = 'own', reply_to_id = 'signal:own', sender_number = '+15550001111' WHERE message_id = ?`, foldTestKeep); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET sender_number = '' WHERE message_id = ?`, foldTestDrop); err != nil {
		t.Fatal(err)
	}
	if folded, err := store.FoldOutgoingSignalText(foldTestDrop, foldTestKeep); err != nil || !folded {
		t.Fatalf("FoldOutgoingSignalText = %t, %v; want a fold", folded, err)
	}
	if kept := foldTestRows(t, store)[foldTestKeep]; kept.Reactions != "own" || kept.ReplyToID != "signal:own" || kept.SenderNumber != "+15550001111" {
		t.Fatalf("kept row = %+v, want its own reactions, reply link and sender number", kept)
	}
}

// Any difference that could make the two rows two messages, or that the kept
// row can't hold, leaves the store as it was.
func TestFoldOutgoingSignalTextRefuses(t *testing.T) {
	for _, set := range []string{
		`body = 'on my way!'`,
		`body = 'On my way'`,
		`conversation_id = 'signal:+15557654321'`,
		`is_from_me = 0`,
		`source_platform = 'whatsapp'`,
		`media_id = 'signal-attachment:1'`,
		`mime_type = 'image/png'`,
		`transcript = 'spoken words'`,
		`reply_to_id = CASE message_id WHEN '` + foldTestDrop + `' THEN '` + foldTestKeep + `' ELSE '` + foldTestDrop + `' END`,
	} {
		for _, changed := range []string{foldTestDrop, foldTestKeep} {
			t.Run(changed+" "+set, func(t *testing.T) {
				store := foldTestStore(t)
				if err := store.EditMessage(foldTestKeep, "on my way"); err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.Exec(`UPDATE messages SET `+set+` WHERE message_id = ?`, changed); err != nil {
					t.Fatal(err)
				}
				before := foldTestRows(t, store)
				if folded, err := store.FoldOutgoingSignalText(foldTestDrop, foldTestKeep); err != nil || folded {
					t.Fatalf("FoldOutgoingSignalText = %t, %v; want a refusal", folded, err)
				}
				if after := foldTestRows(t, store); !reflect.DeepEqual(after, before) {
					t.Fatalf("a refused fold changed the rows: %+v, want %+v", after, before)
				}
				if key, err := store.GetOutgoingSendKey("key"); err != nil || key.MessageID != foldTestDrop {
					t.Fatalf("send key after a refused fold = %+v, %v", key, err)
				}
			})
		}
	}
	store := foldTestStore(t)
	for _, pair := range [][2]string{{foldTestKeep, foldTestKeep}, {foldTestDrop, "signal:missing"}, {"signal:missing", foldTestKeep}} {
		if folded, err := store.FoldOutgoingSignalText(pair[0], pair[1]); err != nil || folded {
			t.Fatalf("FoldOutgoingSignalText(%q, %q) = %t, %v; want a refusal", pair[0], pair[1], folded, err)
		}
	}
	if rows := foldTestRows(t, store); len(rows) != 3 {
		t.Fatalf("rows after the refusals = %+v, want all three", rows)
	}
}
