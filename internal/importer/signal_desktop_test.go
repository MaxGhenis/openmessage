package importer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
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
	attachmentPath := filepath.Join(supportDir, "attachments.noindex", "bd", "file.png")
	if err := os.MkdirAll(filepath.Dir(attachmentPath), 0o700); err != nil {
		t.Fatalf("mkdir attachment dir: %v", err)
	}
	if err := os.WriteFile(attachmentPath, []byte("png"), 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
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
				SentAt:          3_000,
				SourceServiceID: "000a58a9-e8cc-4204-bf5e-e52c3d5b234c",
				ContentType:     "image/png",
				AttachmentPath:  "bd/file.png",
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

	runSignalDesktopHelper = func(_ context.Context, helperPath, nodePath string, args ...string) ([]byte, error) {
		if helperPath != "/tmp/helper.cjs" {
			t.Fatalf("helperPath = %q", helperPath)
		}
		if nodePath != "/usr/bin/node" {
			t.Fatalf("nodePath = %q", nodePath)
		}
		if len(args) < 4 {
			t.Fatalf("expected helper args, got %v", args)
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

	groupID, _ := signalDesktopMessageIDs("signal-group:group-id-1", "000a58a9-e8cc-4204-bf5e-e52c3d5b234c", 3_000, "[Photo]", false)
	groupMsg, err := store.GetMessageByID(groupID)
	if err != nil {
		t.Fatalf("GetMessageByID group: %v", err)
	}
	if groupMsg.SenderName != "Paul" {
		t.Fatalf("group sender = %q, want Paul", groupMsg.SenderName)
	}
	if !strings.HasPrefix(groupMsg.MediaID, "signallocal:") {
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
}

func TestSignalDesktopImportPreservesCanonicalReadStatusAndSourceID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000090000",
		ConversationID: "signal:+15551234567",
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "canon read msg",
		TimestampMS:    1700000090000,
		Status:         "read",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000090000",
	}); err != nil {
		t.Fatalf("seed canonical read: %v", err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-ashley", Type: "private", ProfileFullName: "Ashley N", E164: "+15551234567", ActiveAt: 1700000095000,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "msg-canon",
				ConversationID: "priv-ashley",
				Type:           "outgoing",
				Body:           "canon read msg",
				SentAt:         1700000090000,
				ReactionsJSON:  `[{"emoji":"🔥","fromId":"+15551234567"}]`,
			},
			{
				ID:             "msg-desktop-only",
				ConversationID: "priv-ashley",
				Type:           "outgoing",
				Body:           "desktop only msg",
				SentAt:         1700000095000,
			},
		},
	})

	result, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Max",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}
	if result.MessagesImported != 1 || result.MessagesDuplicate != 1 {
		t.Fatalf("ImportFromDB result = %+v, want imported=1 duplicate=1", result)
	}

	reopened := reopenStore(t, store, dbPath)
	defer reopened.Close()

	rows, err := reopened.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows after reopen, want 2", len(rows))
	}
	canon, err := reopened.GetMessageByID("signal:1700000090000")
	if err != nil || canon == nil {
		t.Fatalf("GetMessageByID(canonical) = (%+v, %v)", canon, err)
	}
	if canon.Status != "read" || canon.SourceID != "1700000090000" || !strings.Contains(canon.Reactions, "🔥") {
		t.Fatalf("canonical after Desktop merge + reopen = %+v, want read/1700000090000/reactions", canon)
	}
	desktopOnlyID, _ := signalDesktopMessageIDs("signal:+15551234567", "+15550001111", 1700000095000, "desktop only msg", true)
	wantLocalSourceID := v2keys.SignalSentLocalAlias("signal:+15551234567", 1700000095000)
	desktopOnlyMsg, err := reopened.GetMessageByID(desktopOnlyID)
	if err != nil || desktopOnlyMsg == nil || desktopOnlyMsg.SourceID != wantLocalSourceID {
		t.Fatalf("desktop-only outgoing row = (%+v, %v), want confirmed sent-local source_id=%q", desktopOnlyMsg, err, wantLocalSourceID)
	}
	// Before canonical send arrives, Desktop-only SentAt > 0 rows are matched
	// by Signal timestamp receipt lookups.
	matchedBeforePromote, err := reopened.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000095000)
	if err != nil || len(matchedBeforePromote) != 1 || matchedBeforePromote[0].MessageID != desktopOnlyID {
		t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(desktopOnly) = (%+v, %v), want [%s]", matchedBeforePromote, err, desktopOnlyID)
	}
	// A subsequent canonical send/projection claiming ("signal", "1700000095000")
	// atomically promotes the Desktop local row without leaving duplicates or
	// hitting UNIQUE idx_messages_source collisions.
	if err := reopened.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000095000",
		ConversationID: "signal:+15551234567",
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "desktop only msg",
		TimestampMS:    1700000095000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000095000",
	}); err != nil {
		t.Fatalf("canonical write after desktop import failed: %v", err)
	}
	if oldDesktop, _ := reopened.GetMessageByID(desktopOnlyID); oldDesktop != nil {
		t.Fatalf("expected %s to promote into canonical signal:1700000095000, still exists: %+v", desktopOnlyID, oldDesktop)
	}
}

func TestSignalDesktopImportOutgoingMissingSentAtUsesReceivedPrefix(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()
	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "conv-1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: 1700000096000,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "out-no-sent-at",
				ConversationID: "conv-1",
				Type:           "outgoing",
				SentAt:         0,
				ReceivedAt:     1700000096000,
				Body:           "no sent_at outgoing",
			},
			{
				ID:             "out-with-sent-at",
				ConversationID: "conv-1",
				Type:           "outgoing",
				SentAt:         1700000096000,
				ReceivedAt:     1700000096000,
				Body:           "sent_at outgoing",
			},
		},
	})

	if _, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Max",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}

	_, localSourceID := signalDesktopMessageIDs("signal:+15551234567", "+15550001111", 1700000096000, "no sent_at outgoing", true)
	receivedMsgID := "signal:received:" + strings.TrimPrefix(localSourceID, "local:")
	msg, err := store.GetMessageByID(receivedMsgID)
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID(%s) = (%+v, %v)", receivedMsgID, msg, err)
	}
	if !strings.HasPrefix(msg.SourceID, "received:") {
		t.Fatalf("SourceID = %q, want received: prefix", msg.SourceID)
	}
	sentMsgID, _ := signalDesktopMessageIDs("signal:+15551234567", "+15550001111", 1700000096000, "sent_at outgoing", true)
	sentMsg, err := store.GetMessageByID(sentMsgID)
	if err != nil || sentMsg == nil || sentMsg.Body != "sent_at outgoing" {
		t.Fatalf("sent_at outgoing row = (%+v, %v), want preserved separately from receive-only row", sentMsg, err)
	}
	matched, err := store.GetOutgoingMessagesByPlatformAtTimestamp("signal", 1700000096000)
	if err != nil || len(matched) != 1 || matched[0].MessageID != sentMsgID {
		t.Fatalf("GetOutgoingMessagesByPlatformAtTimestamp(1700000096000) = (%+v, %v), want only %s", matched, err, sentMsgID)
	}
}

func TestSignalDesktopReimportLegacyReceiveOnlyOutgoingRow(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convID = "signal:+15551234567"
	const legacyTS = int64(1700000097000)
	const guardedTS = int64(1700000098000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Alice", SourcePlatform: "signal", LastMessageTS: guardedTS,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Main's importer stored no-account SentAt=0 outgoing rows under signal:local:H.
	legacyMsgID, legacySourceID := signalDesktopMessageIDs(convID, "", legacyTS, "legacy receive-only", true)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      legacyMsgID,
		ConversationID: convID,
		SenderName:     "Me",
		SenderNumber:   "",
		Body:           "legacy receive-only",
		TimestampMS:    legacyTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       legacySourceID,
	}); err != nil {
		t.Fatalf("seed legacy receive-only row: %v", err)
	}

	// A confirmed sent-local: owner at signal:local:H2 must remain untouched when a
	// SentAt=0 Desktop row happens to land on the same timestamp.
	guardedMsgID, _ := signalDesktopMessageIDs(convID, "", guardedTS, "confirmed send", true)
	guardedSourceID := v2keys.SignalSentLocalAlias(convID, guardedTS)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      guardedMsgID,
		ConversationID: convID,
		SenderName:     "Me",
		SenderNumber:   "",
		Body:           "confirmed send",
		TimestampMS:    guardedTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       guardedSourceID,
	}); err != nil {
		t.Fatalf("seed confirmed sent-local row: %v", err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "conv-1", Type: "private", ProfileFullName: "Alice", E164: "+15551234567", ActiveAt: guardedTS,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "legacy-no-sent-at",
				ConversationID: "conv-1",
				Type:           "outgoing",
				SentAt:         0,
				ReceivedAt:     legacyTS,
				Body:           "legacy receive-only",
			},
			{
				ID:             "colliding-no-sent-at",
				ConversationID: "conv-1",
				Type:           "outgoing",
				SentAt:         0,
				ReceivedAt:     guardedTS,
				Body:           "confirmed send",
			},
		},
	})

	result, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Max",
		MyAddress:  "",
		SinceMS:    -1,
	}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}
	if result.MessagesDuplicate != 1 || result.MessagesImported != 1 {
		t.Fatalf("ImportFromDB result = %+v, want duplicate=1 imported=1", result)
	}

	rows, err := store.GetMessagesByConversation(convID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows after re-import, want 3 (1 migrated legacy + 1 preserved sent-local + 1 new received)", len(rows))
	}
	if oldLegacy, _ := store.GetMessageByID(legacyMsgID); oldLegacy != nil {
		t.Fatalf("legacy row %s still exists after migration to received: %+v", legacyMsgID, oldLegacy)
	}
	receivedMsgID := "signal:received:" + strings.TrimPrefix(legacySourceID, "local:")
	migrated, err := store.GetMessageByID(receivedMsgID)
	if err != nil || migrated == nil || migrated.SourceID != "received:"+strings.TrimPrefix(legacySourceID, "local:") || migrated.Body != "legacy receive-only" {
		t.Fatalf("migrated row = (%+v, %v), want %s with received: source", migrated, err, receivedMsgID)
	}
	guardedAfter, err := store.GetMessageByID(guardedMsgID)
	if err != nil || guardedAfter == nil || guardedAfter.SourceID != guardedSourceID {
		t.Fatalf("guarded sent-local row = (%+v, %v), want untouched source_id=%q", guardedAfter, err, guardedSourceID)
	}
}
