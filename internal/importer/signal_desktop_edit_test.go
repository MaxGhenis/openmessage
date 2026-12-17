package importer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSignalDesktopImportSyncsEditsAndEditTimes(t *testing.T) {
	const (
		conversationID = "signal-group:group-edit"
		sender         = "+15551230099"
		sentAt         = int64(1_700_000_000_000)
		edit1          = sentAt + 10_000
		edit2          = sentAt + 20_000
		edit3          = sentAt + 30_000
	)
	sourceID := v2keys.SignalIncomingSourceID(conversationID, sender, sentAt)
	messageID := "signal:" + sourceID

	schema := signalTestSchema + signalTestMessagesTable + fmt.Sprintf(`
		INSERT INTO conversations (id, type, name, groupId, active_at)
		VALUES ('group', 'group', 'Edit Group', 'group-edit', %d);
		INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, source, json)
		VALUES (
			'desktop-1',
			'group',
			'incoming',
			'desktop edit 2',
			%d,
			%d,
			'%s',
			'{"editMessageTimestamp":%d,"editHistory":[{"body":"original","timestamp":%d},{"body":"desktop edit 1","timestamp":%d}]}'
		);`, sentAt, sentAt, sentAt, sender, edit2, sentAt, edit1)

	dbPath, store := newSignalDesktopLinuxProfile(t, "closed", schema)
	desktop := &SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: -1}

	// Seed the original unedited message as if live signal-cli stored it before going offline.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      messageID,
		ConversationID: conversationID,
		SenderName:     "Ann",
		SenderNumber:   sender,
		Body:           "original",
		TimestampMS:    sentAt,
		Status:         "received",
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Desktop has an edit live never saw: updates text and records edit times, unedited as on main, and increments MessagesUpdated.
	res, err := desktop.ImportFromDB(store)
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("first ImportFromDB: %+v, err=%v", res, err)
	}
	if res.MessagesImported != 0 || res.MessagesUpdated != 1 || res.MessagesDuplicate != 1 {
		t.Fatalf("first ImportFromDB = %+v, want imported=0 updated=1 duplicate=1", res)
	}
	got, err := store.GetMessageByID(messageID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Body != "desktop edit 2" || got.Edited {
		t.Fatalf("after desktop edit: body=%q edited=%v, want 'desktop edit 2', unedited", got.Body, got.Edited)
	}
	for _, at := range []int64{edit1, edit2} {
		matches, err := store.SignalMessagesEditedAt(conversationID, at)
		if err != nil || len(matches) != 1 || matches[0].MessageID != messageID {
			t.Fatalf("SignalMessagesEditedAt(%d) = %v, %v, want %s", at, matches, err, messageID)
		}
	}
	if matches, err := store.SignalMessagesEditedAt(conversationID, sentAt); err != nil || len(matches) != 0 {
		t.Fatalf("SignalMessagesEditedAt(sentAt) = %v, %v, want none", matches, err)
	}

	// 2. Re-importing with no newer edit does not report MessagesUpdated again.
	res2, err := desktop.ImportFromDB(store)
	if err != nil || len(res2.Errors) > 0 {
		t.Fatalf("second ImportFromDB: %+v, err=%v", res2, err)
	}
	if res2.MessagesUpdated != 0 {
		t.Fatalf("second ImportFromDB MessagesUpdated = %d, want 0", res2.MessagesUpdated)
	}

	// 3. Incremental SinceMS after sentAt still exports the message because editMessageTimestamp >= SinceMS.
	inc := &SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: sentAt + 15_000}
	if err := store.UpsertSignalEdit(&db.Message{
		MessageID:      messageID,
		ConversationID: conversationID,
		SenderName:     "Ann",
		SenderNumber:   sender,
		Body:           "live edit 3",
		TimestampMS:    sentAt,
		Status:         "received",
		Edited:         true,
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}, edit3, true); err != nil {
		t.Fatal(err)
	}
	res3, err := inc.ImportFromDB(store)
	if err != nil || len(res3.Errors) > 0 {
		t.Fatalf("incremental ImportFromDB: %+v, err=%v", res3, err)
	}
	if res3.MessagesUpdated != 0 || res3.MessagesDuplicate != 1 {
		t.Fatalf("incremental ImportFromDB = %+v, want updated=0 duplicate=1", res3)
	}
	got, _ = store.GetMessageByID(messageID)
	if got.Body != "live edit 3" || !got.Edited {
		t.Fatalf("after newer live edit: body=%q edited=%v, want 'live edit 3', true", got.Body, got.Edited)
	}
}

// A live row stored under an older ID, edited, must survive Desktop's copy of
// an older edit with longer text: if that copy were stored too, the startup
// cleanup would keep the longer text and delete the newer live edit.
func TestSignalDesktopEditDoesNotDisplaceAnEditedOlderIDRow(t *testing.T) {
	const (
		conversationID = "signal-group:group-dedupe-edit"
		sender         = "+15551230099"
		sentAt         = int64(1_700_000_050_000)
		editAt         = sentAt + 2_000
	)
	schema := signalTestSchema + signalTestMessagesTable + fmt.Sprintf(`
		INSERT INTO conversations (id, type, name, groupId, active_at)
		VALUES ('group', 'group', 'Dedupe Edit Group', 'group-dedupe-edit', %d);
		INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, source, json)
		VALUES ('desktop-edited', 'group', 'incoming', 'older and longer edit text', %d, %d, '%s',
			'{"editMessageTimestamp":%d}');`, sentAt, sentAt, sentAt, sender, editAt)

	dbPath, store := newSignalDesktopLinuxProfile(t, "closed", schema)
	desktop := &SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: -1}

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:legacy-edited",
		ConversationID: conversationID,
		SenderName:     "Ann",
		SenderNumber:   sender,
		Body:           "OK",
		TimestampMS:    sentAt,
		Status:         "received",
		Edited:         true,
		SourcePlatform: "signal",
		SourceID:       "legacy-edited",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := desktop.ImportFromDB(store)
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("ImportFromDB: %+v, err=%v", res, err)
	}
	if res.MessagesImported != 0 || res.MessagesDuplicate != 1 {
		t.Fatalf("ImportFromDB = %+v, want Desktop's copy skipped as a duplicate", res)
	}
	canonicalID := "signal:" + v2keys.SignalIncomingSourceID(conversationID, sender, sentAt)
	if got, _ := store.GetMessageByID(canonicalID); got != nil {
		t.Fatalf("Desktop's copy was stored as %s (%q); the startup cleanup would delete the live edit", canonicalID, got.Body)
	}
	got, err := store.GetMessageByID("signal:legacy-edited")
	if err != nil || got == nil || got.Body != "OK" || !got.Edited {
		t.Fatalf("live row = %+v, %v; want 'OK', edited", got, err)
	}
}

// Desktop's edit times go on a row only when Desktop knows the message by its
// sent time. A received time can belong to another message from the sender.
func TestSignalDesktopKeepsNoEditTimesForAReceivedTime(t *testing.T) {
	const (
		conversationID = "signal-group:group-received"
		sender         = "+15551230099"
		receivedAt     = int64(1_700_000_100_000)
		editAt         = receivedAt + 5_000
	)
	schema := signalTestSchema + signalTestMessagesTable + fmt.Sprintf(`
		INSERT INTO conversations (id, type, name, groupId, active_at)
		VALUES ('group', 'group', 'Received Group', 'group-received', %d);
		INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, source, json)
		VALUES ('desktop-received', 'group', 'incoming', 'edited text', NULL, %d, '%s',
			'{"editMessageTimestamp":%d}');`, receivedAt, receivedAt, sender, editAt)

	dbPath, store := newSignalDesktopLinuxProfile(t, "closed", schema)
	desktop := &SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: -1}
	res, err := desktop.ImportFromDB(store)
	if err != nil || len(res.Errors) > 0 || res.MessagesImported != 1 {
		t.Fatalf("ImportFromDB = %+v, %v; want one message imported", res, err)
	}
	if matches, err := store.SignalMessagesEditedAt(conversationID, editAt); err != nil || len(matches) != 0 {
		t.Fatalf("SignalMessagesEditedAt(%d) = %v, %v; want none", editAt, matches, err)
	}
}

// An incremental import takes messages sent before its cutoff that were edited
// at or after it, and only those.
func TestSignalDesktopIncrementalImportTakesEditsFromTheCutoff(t *testing.T) {
	const (
		conversationID = "signal-group:group-cutoff"
		sender         = "+15551230099"
		cutoff         = int64(1_700_000_200_000)
	)
	edits := []int64{cutoff - 1, cutoff, cutoff + 1}
	schema := signalTestSchema + signalTestMessagesTable + fmt.Sprintf(`
		INSERT INTO conversations (id, type, name, groupId, active_at)
		VALUES ('group', 'group', 'Cutoff Group', 'group-cutoff', %d);`, cutoff)
	ids := make([]string, len(edits))
	for i, editAt := range edits {
		sentAt := cutoff - 60_000 + int64(i)*1_000
		schema += fmt.Sprintf(`
			INSERT INTO messages (id, conversationId, type, body, sent_at, received_at, source, json)
			VALUES ('desktop-%d', 'group', 'incoming', 'edited %d', %d, %d, '%s', '{"editMessageTimestamp":%d}');`,
			i, i, sentAt, sentAt, sender, editAt)
		sourceID := v2keys.SignalIncomingSourceID(conversationID, sender, sentAt)
		ids[i] = "signal:" + sourceID
	}

	dbPath, store := newSignalDesktopLinuxProfile(t, "closed", schema)
	for i := range edits {
		sentAt := cutoff - 60_000 + int64(i)*1_000
		if err := store.UpsertMessage(&db.Message{
			MessageID: ids[i], ConversationID: conversationID, SenderName: "Ann", SenderNumber: sender,
			Body: fmt.Sprintf("original %d", i), TimestampMS: sentAt, Status: "received",
			SourcePlatform: "signal", SourceID: strings.TrimPrefix(ids[i], "signal:"),
		}); err != nil {
			t.Fatal(err)
		}
	}

	inc := &SignalDesktop{SupportDir: filepath.Dir(filepath.Dir(dbPath)), SinceMS: cutoff}
	res, err := inc.ImportFromDB(store)
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("incremental ImportFromDB: %+v, err=%v", res, err)
	}
	if res.MessagesUpdated != 2 {
		t.Fatalf("incremental ImportFromDB = %+v, want updated=2", res)
	}
	for i, want := range []string{"original 0", "edited 1", "edited 2"} {
		got, err := store.GetMessageByID(ids[i])
		if err != nil || got == nil || got.Body != want {
			t.Fatalf("message edited at %d = %+v, %v; want %q", edits[i], got, err, want)
		}
	}
}
