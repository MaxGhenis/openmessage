package importer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestSignalDesktopImportFromDB(t *testing.T) {
	tempDir := t.TempDir()
	store, err := db.New(filepath.Join(tempDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	supportDir := filepath.Join(tempDir, "Signal")
	if err := os.MkdirAll(filepath.Join(supportDir, "sql"), 0o700); err != nil {
		t.Fatalf("mkdir sql dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(supportDir, "sql", "db.sqlite"), []byte("stub"), 0o600); err != nil {
		t.Fatalf("write stub db: %v", err)
	}
	attachmentDir := filepath.Join(tempDir, "desktop-media")
	attachmentPath := filepath.Join(attachmentDir, "bd", "file.png")
	if err := os.MkdirAll(filepath.Dir(attachmentPath), 0o700); err != nil {
		t.Fatalf("mkdir attachment dir: %v", err)
	}
	if err := os.WriteFile(attachmentPath, []byte("png"), 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	if err := os.Symlink(attachmentDir, filepath.Join(supportDir, "attachments.noindex")); err != nil {
		t.Fatalf("link attachment directory: %v", err)
	}

	exported := signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{
				ID:              "priv-ashley",
				Type:            "private",
				ProfileFullName: "Ashley N",
				E164:            "+15551234567",
				ServiceID:       "cdebb474-9b7a-4cb5-8bbc-b0ce740a513a",
				ActiveAt:        2_000,
			},
			{
				ID:              "priv-paul",
				Type:            "private",
				ProfileFullName: "Paul",
				ServiceID:       "000a58a9-e8cc-4204-bf5e-e52c3d5b234c",
				ActiveAt:        1_000,
			},
			{
				ID:       "group-row",
				Type:     "group",
				Name:     "Strategy Lab",
				GroupID:  "group-id-1",
				Members:  "cdebb474-9b7a-4cb5-8bbc-b0ce740a513a 000a58a9-e8cc-4204-bf5e-e52c3d5b234c",
				ActiveAt: 3_000,
			},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:              "msg-1",
				ConversationID:  "priv-ashley",
				Type:            "incoming",
				Body:            "hello there",
				ContentType:     "image/png",
				AttachmentPath:  "bd/missing.png",
				SentAt:          1_000,
				SourceServiceID: "cdebb474-9b7a-4cb5-8bbc-b0ce740a513a",
				ReactionsJSON:   `[{"emoji":"❤️","fromId":"cdebb474-9b7a-4cb5-8bbc-b0ce740a513a"}]`,
			},
			{
				ID:             "msg-2",
				ConversationID: "priv-ashley",
				Type:           "outgoing",
				Body:           "got it",
				SentAt:         2_000,
				QuoteJSON:      `{"id":1000,"authorAci":"cdebb474-9b7a-4cb5-8bbc-b0ce740a513a","text":"hello there"}`,
			},
			{
				ID:              "msg-3",
				ConversationID:  "group-row",
				Type:            "incoming",
				Body:            "photo caption",
				SentAt:          3_000,
				SourceServiceID: "000a58a9-e8cc-4204-bf5e-e52c3d5b234c",
				ContentType:     "image/png",
				AttachmentPath:  "bd/./file.png",
				ReactionsJSON:   `[{"emoji":"👍","fromId":"cdebb474-9b7a-4cb5-8bbc-b0ce740a513a"}]`,
			},
		},
	}

	raw, err := json.Marshal(exported)
	if err != nil {
		t.Fatalf("marshal export: %v", err)
	}

	originalRunHelper := runSignalDesktopHelper
	originalNodePath := signalDesktopNodePathFn
	originalAddonPath := signalDesktopAddonPathFn
	originalSQLKey := signalDesktopSQLKeyFn
	originalWriteHelper := writeSignalDesktopHelperFn
	defer func() {
		runSignalDesktopHelper = originalRunHelper
		signalDesktopNodePathFn = originalNodePath
		signalDesktopAddonPathFn = originalAddonPath
		signalDesktopSQLKeyFn = originalSQLKey
		writeSignalDesktopHelperFn = originalWriteHelper
	}()

	runSignalDesktopHelper = func(_ context.Context, helperPath, nodePath, sqlKey string, args ...string) ([]byte, error) {
		if helperPath != "/tmp/helper.cjs" {
			t.Fatalf("helperPath = %q", helperPath)
		}
		if nodePath != "/usr/bin/node" {
			t.Fatalf("nodePath = %q", nodePath)
		}
		want := []string{filepath.Join(supportDir, "sql", "db.sqlite"), "/tmp/addon.node", "0"}
		if sqlKey != "deadbeef" || !slices.Equal(args, want) {
			t.Fatalf("sqlKey = %q, args = %q; want deadbeef and %q", sqlKey, args, want)
		}
		return raw, nil
	}
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "deadbeef", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) {
		return "/tmp/helper.cjs", func() {}, nil
	}

	importer := &SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Max",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}
	result, err := importer.ImportFromDB(store)
	if err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}
	if result.ConversationsCreated != 2 {
		t.Fatalf("ConversationsCreated = %d, want 2", result.ConversationsCreated)
	}
	if result.MessagesImported != 3 {
		t.Fatalf("MessagesImported = %d, want 3", result.MessagesImported)
	}
	if result.MessagesDuplicate != 0 || len(result.Errors) != 0 {
		t.Fatalf("first import: %d duplicates, errors %v; want none", result.MessagesDuplicate, result.Errors)
	}

	directConvo, err := store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation direct: %v", err)
	}
	if directConvo.Name != "Ashley N" {
		t.Fatalf("direct convo name = %q, want Ashley N", directConvo.Name)
	}

	groupConvo, err := store.GetConversation("signal-group:group-id-1")
	if err != nil {
		t.Fatalf("GetConversation group: %v", err)
	}
	if groupConvo.Name != "Strategy Lab" {
		t.Fatalf("group convo name = %q, want Strategy Lab", groupConvo.Name)
	}
	if !strings.Contains(groupConvo.Participants, "Paul") {
		t.Fatalf("group participants missing resolved member name: %s", groupConvo.Participants)
	}

	incomingID, _ := signalDesktopMessageIDs("signal:+15551234567", "+15551234567", 1_000, "hello there", false)
	incomingMsg, err := store.GetMessageByID(incomingID)
	if err != nil {
		t.Fatalf("GetMessageByID incoming: %v", err)
	}
	if incomingMsg == nil || incomingMsg.Body != "hello there" || incomingMsg.MediaID != "" || incomingMsg.MimeType != "" {
		t.Fatalf("message with missing attachment should retain only its text: %+v", incomingMsg)
	}
	if incomingMsg.SenderName != "Ashley N" {
		t.Fatalf("incoming sender = %q, want Ashley N", incomingMsg.SenderName)
	}
	if !strings.Contains(incomingMsg.Reactions, "❤️") {
		t.Fatalf("incoming reactions = %q, want heart reaction", incomingMsg.Reactions)
	}

	outgoingID, _ := signalDesktopMessageIDs("signal:+15551234567", "+15550001111", 2_000, "got it", true)
	outgoingMsg, err := store.GetMessageByID(outgoingID)
	if err != nil {
		t.Fatalf("GetMessageByID outgoing: %v", err)
	}
	if outgoingMsg.ReplyToID != incomingID {
		t.Fatalf("outgoing ReplyToID = %q, want %q", outgoingMsg.ReplyToID, incomingID)
	}

	groupID, _ := signalDesktopMessageIDs("signal-group:group-id-1", "000a58a9-e8cc-4204-bf5e-e52c3d5b234c", 3_000, "photo caption", false)
	groupMsg, err := store.GetMessageByID(groupID)
	if err != nil {
		t.Fatalf("GetMessageByID group: %v", err)
	}
	if groupMsg == nil || groupMsg.Body != "photo caption" {
		t.Fatalf("message with valid attachment should retain its text: %+v", groupMsg)
	}
	if groupMsg.SenderName != "Paul" {
		t.Fatalf("group sender = %q, want Paul", groupMsg.SenderName)
	}
	expectedMediaID := encodeSignalDesktopLocalAttachment(filepath.Join(supportDir, "attachments.noindex", "bd", "file.png"))
	if groupMsg.MediaID != expectedMediaID {
		t.Fatalf("group media id = %q, want local signal attachment ref", groupMsg.MediaID)
	}
	if groupMsg.MimeType != "image/png" {
		t.Fatalf("group mime type = %q, want image/png", groupMsg.MimeType)
	}

	// Regression: re-importing after live canonical send + shortened edit must not duplicate or revert the edit.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:2000",
		ConversationID: "signal:+15551234567",
		SenderName:     "Max",
		SenderNumber:   "+15550001111",
		Body:           "longer unedited original text",
		TimestampMS:    2_000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "2000",
	}); err != nil {
		t.Fatalf("seed canonical outgoing msg: %v", err)
	}
	if err := store.DeleteMessageByID(outgoingID); err != nil {
		t.Fatalf("remove desktop copy before canonical edit test: %v", err)
	}
	if err := store.EditMessage("signal:2000", "ok"); err != nil {
		t.Fatalf("EditMessage(signal:2000): %v", err)
	}
	res2, err := importer.ImportFromDB(store)
	if err != nil {
		t.Fatalf("re-import ImportFromDB: %v", err)
	}
	if res2.MessagesImported != 0 {
		t.Fatalf("re-import MessagesImported = %d, want 0", res2.MessagesImported)
	}
	dupRow, err := store.GetMessageByID(outgoingID)
	if err != nil || dupRow != nil {
		t.Fatalf("desktop hash duplicate row %q unexpectedly created: %+v, err=%v", outgoingID, dupRow, err)
	}
	canonAfter, err := store.GetMessageByID("signal:2000")
	if err != nil || canonAfter == nil || canonAfter.Body != "ok" || !canonAfter.Edited {
		t.Fatalf("signal:2000 after desktop re-import = %+v, err=%v; want body=ok edited=true", canonAfter, err)
	}

	// Re-importing when an incoming/existing Desktop-keyed row was edited must also preserve the edited body.
	if err := store.EditMessage(incomingID, "edited incoming body"); err != nil {
		t.Fatalf("EditMessage(incomingID): %v", err)
	}
	res3, err := importer.ImportFromDB(store)
	if err != nil {
		t.Fatalf("re-import incoming ImportFromDB: %v", err)
	}
	if res3.MessagesImported != 0 {
		t.Fatalf("res3.MessagesImported = %d, want 0", res3.MessagesImported)
	}
	incomingAfter, err := store.GetMessageByID(incomingID)
	if err != nil || incomingAfter == nil || incomingAfter.Body != "edited incoming body" || !incomingAfter.Edited {
		t.Fatalf("incomingID after desktop re-import = %+v, err=%v; want edited incoming body/edited=true", incomingAfter, err)
	}

	// A broken link to the attachment folder costs only the media: a new
	// message still arrives with its text.
	if err := os.Rename(attachmentDir, attachmentDir+"-moved"); err != nil {
		t.Fatal(err)
	}
	exported.Messages = append(exported.Messages, signalDesktopMessageRow{
		ID:              "msg-4",
		ConversationID:  "priv-ashley",
		Type:            "incoming",
		Body:            "sent after the move",
		ContentType:     "image/png",
		AttachmentPath:  "bd/file.png",
		SentAt:          4_000,
		SourceServiceID: "cdebb474-9b7a-4cb5-8bbc-b0ce740a513a",
	})
	if raw, err = json.Marshal(exported); err != nil {
		t.Fatalf("marshal export: %v", err)
	}
	brokenLinkResult, err := importer.ImportFromDB(store)
	if err != nil {
		t.Fatalf("import with broken attachment link: %v", err)
	}
	if len(brokenLinkResult.Errors) != 1 || !strings.Contains(brokenLinkResult.Errors[0], "open Signal Desktop attachments") {
		t.Fatalf("import errors = %v, want one attachment directory error", brokenLinkResult.Errors)
	}
	if brokenLinkResult.MessagesImported != 1 {
		t.Fatalf("import with broken attachment link: MessagesImported = %d, want 1", brokenLinkResult.MessagesImported)
	}
	afterMoveID, _ := signalDesktopMessageIDs("signal:+15551234567", "+15551234567", 4_000, "sent after the move", false)
	afterMove, err := store.GetMessageByID(afterMoveID)
	if err != nil || afterMove == nil || afterMove.Body != "sent after the move" || afterMove.MediaID != "" || afterMove.MimeType != "" {
		t.Fatalf("message imported through a broken attachment link = %+v, err=%v; want its text and no media", afterMove, err)
	}
}

func TestSignalDesktopDarwinDefaultCutoff(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// Darwin polling overlaps the last incoming message by five minutes,
	// even when a newer outgoing message is already in the store.
	for _, msg := range []db.Message{
		{MessageID: "signal:in", SourcePlatform: "signal", TimestampMS: 1_700_000_300_123},
		{MessageID: "signal:out", SourcePlatform: "signal", TimestampMS: 1_700_000_900_000, IsFromMe: true},
	} {
		if err := store.UpsertMessage(&msg); err != nil {
			t.Fatal(err)
		}
	}
	goos, dir := signalDesktopGOOS, signalDesktopDefaultDir
	t.Cleanup(func() { signalDesktopGOOS, signalDesktopDefaultDir = goos, dir })
	signalDesktopGOOS = "darwin"
	signalDesktopDefaultDir = stubSignalDesktopExport(t, signalDesktopExport{})
	var got []string
	runSignalDesktopHelper = func(_ context.Context, _, _, key string, args ...string) ([]byte, error) {
		got = append([]string{key}, args...)
		return []byte("{}"), nil
	}
	if _, err := (&SignalDesktop{}).ImportFromDB(store); err != nil {
		t.Fatal(err)
	}
	want := []string{"deadbeef", filepath.Join(signalDesktopDefaultDir, "sql", "db.sqlite"), "/tmp/addon.node", "1700000000123"}
	if !slices.Equal(got, want) {
		t.Fatalf("helper key and args = %q, want %q", got, want)
	}
}

func TestSignalDesktopImportKeepsLiveRecencyAndUnread(t *testing.T) {
	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "ann", Type: "private", ProfileFullName: "New name", E164: "+15551230001"},
			{ID: "bob", Type: "private", ProfileFullName: "New name", E164: "+15551230002"},
		},
		Messages: []signalDesktopMessageRow{
			{ID: "1", ConversationID: "ann", Type: "incoming", Body: "older than the live chat", SentAt: 1000},
			{ID: "2", ConversationID: "bob", Type: "incoming", Body: "newer", SentAt: 9000},
		},
	})
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wantRecency := map[string]int64{"signal:+15551230001": 5000, "signal:+15551230002": 9000}
	for id := range wantRecency {
		if err := store.UpsertConversation(&db.Conversation{ConversationID: id, Name: "Old name", LastMessageTS: 5000, UnreadCount: 2, SourcePlatform: "signal"}); err != nil {
			t.Fatal(err)
		}
	}

	res, err := (&SignalDesktop{SupportDir: supportDir, SinceMS: -1}).ImportFromDB(store)
	if err != nil {
		t.Fatal(err)
	}
	if res.ConversationsUpdated != 2 {
		t.Errorf("ConversationsUpdated = %d, want 2", res.ConversationsUpdated)
	}
	for id, want := range wantRecency {
		got, err := store.GetConversation(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "New name" || got.LastMessageTS != want || got.UnreadCount != 2 {
			t.Errorf("conversation = %+v, want the new name, recency %d and 2 unread", got, want)
		}
	}

	// Second identical import must not report ConversationsUpdated.
	res2, err := (&SignalDesktop{SupportDir: supportDir, SinceMS: -1}).ImportFromDB(store)
	if err != nil {
		t.Fatal(err)
	}
	if res2.ConversationsUpdated != 0 {
		t.Errorf("second import ConversationsUpdated = %d, want 0", res2.ConversationsUpdated)
	}
}
