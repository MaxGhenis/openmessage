package importer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

func TestSignalDesktopImportRespectsLiveObservedPhoneAmbiguityAndAuthorACI(t *testing.T) {
	const (
		sharedPhone = "+15558887777"
		aciA        = "11111111-aaaa-4444-8888-111111111111"
		aciB        = "22222222-bbbb-4444-8888-222222222222"
		groupID     = "ZGVza3RvcC1hbWJpZy1ncm91cA=="
		groupConvID = "signal-group:" + groupID
		origTS      = int64(1_700_000_050_000)
	)
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Live ingestion previously stored A's phone-keyed group message with
	// durable explicit author ACI A, and observed BOTH (sharedPhone, aciA) and
	// (sharedPhone, aciB).
	origSourceID := v2keys.SignalIncomingSourceID(groupConvID, sharedPhone, origTS)
	origMsgID := "signal:" + origSourceID
	if err := store.UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACI(
		&db.Message{
			MessageID:      origMsgID,
			ConversationID: groupConvID,
			SenderName:     "A",
			SenderNumber:   sharedPhone,
			Body:           "A phone-keyed message",
			TimestampMS:    origTS,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       origSourceID,
		},
		&db.Conversation{
			ConversationID: groupConvID,
			Name:           "Ambig Group",
			IsGroup:        true,
			LastMessageTS:  origTS,
			SourcePlatform: "signal",
			Participants:   "[]",
		},
		"",
		true,
		nil,
		aciA,
	); err != nil {
		t.Fatalf("seed A message with author ACI: %v", err)
	}
	if err := store.RecordSignalObservedPhoneACI(sharedPhone, aciA); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSignalObservedPhoneACI(sharedPhone, aciB); err != nil {
		t.Fatal(err)
	}

	// Incremental Desktop export only carries a private conversation for B -> P,
	// plus two replies in the group: one quoting (P, B) and one quoting (P, A).
	// B's quote must NOT link to A's message, while A's quote MUST link to A's
	// phone-keyed message (verified via signal_message_author_acis inside the
	// checked update transaction).
	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "peer-b", Type: "private", ProfileFullName: "Peer B", E164: sharedPhone, ServiceID: aciB},
			{ID: "grp", Type: "group", Name: "Ambig Group", GroupID: groupID},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:              "orig-a-rescan",
				ConversationID:  "grp",
				Type:            "incoming",
				Source:          sharedPhone,
				SourceServiceID: aciA,
				Body:            "A phone-keyed message",
				SentAt:          origTS,
			},
			{
				ID:             "reply-quoting-b",
				ConversationID: "grp",
				Type:           "incoming",
				Source:         "+15551110001",
				Body:           "reply quoting B",
				SentAt:         origTS + 1_000,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"author":%q,"authorAci":%q,"text":"A phone-keyed message"}`, origTS, sharedPhone, aciB),
			},
			{
				ID:             "reply-quoting-a",
				ConversationID: "grp",
				Type:           "incoming",
				Source:         "+15551110002",
				Body:           "reply quoting A",
				SentAt:         origTS + 2_000,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"author":%q,"authorAci":%q,"text":"A phone-keyed message"}`, origTS, sharedPhone, aciA),
			},
		},
	})
	if _, err := (&SignalDesktop{SupportDir: supportDir, SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB(): %v", err)
	}
	replyBID := "signal:" + v2keys.SignalIncomingSourceID(groupConvID, "+15551110001", origTS+1_000)
	if gotB, err := store.GetMessageByID(replyBID); err != nil || gotB == nil || gotB.ReplyToID != "" {
		t.Fatalf("B quote wrongly linked to A's phone-keyed message: %+v, err=%v", gotB, err)
	}
	replyAID := "signal:" + v2keys.SignalIncomingSourceID(groupConvID, "+15551110002", origTS+2_000)
	if gotA, err := store.GetMessageByID(replyAID); err != nil || gotA == nil || gotA.ReplyToID != origMsgID {
		t.Fatalf("A quote did not link to A's ACI-proven phone-keyed message: %+v, want ReplyToID=%q, err=%v", gotA, origMsgID, err)
	}
	// Rescanning A's original message under phone ambiguity must reuse the
	// existing phone-keyed row rather than duplicating an ACI-keyed copy.
	grpMsgs, err := store.GetMessagesByConversation(groupConvID, 20)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(groupConvID): %v", err)
	}
	if len(grpMsgs) != 3 {
		t.Fatalf("group message count after Desktop rescan = %d, want 3 (no duplicate for A)", len(grpMsgs))
	}

	// Desktop-originated group message carrying (phone, ACI A) without any
	// private contact record must persist BOTH signal_message_author_acis AND
	// signal_observed_phone_acis so a later incremental export with B -> phone
	// resolves ACI-only quotes of A while blocking B's quote from linking to A.
	const (
		deskPhone = "+15558886666"
		deskACIA  = "33333333-aaaa-4444-8888-333333333333"
		deskACIB  = "44444444-bbbb-4444-8888-444444444444"
		deskTS    = int64(1_700_000_055_000)
	)
	export1Dir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "grp", Type: "group", Name: "Ambig Group", GroupID: groupID},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:              "desk-orig-a",
				ConversationID:  "grp",
				Type:            "incoming",
				Source:          deskPhone,
				SourceServiceID: deskACIA,
				Body:            "Desktop A message without contact",
				SentAt:          deskTS,
			},
		},
	})
	if _, err := (&SignalDesktop{SupportDir: export1Dir, SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB(export1): %v", err)
	}
	deskOrigID := "signal:" + v2keys.SignalIncomingSourceID(groupConvID, deskPhone, deskTS)
	export2Dir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "peer-b2", Type: "private", ProfileFullName: "Peer B2", E164: deskPhone, ServiceID: deskACIB},
			{ID: "grp", Type: "group", Name: "Ambig Group", GroupID: groupID},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "desk-quote-a-only",
				ConversationID: "grp",
				Type:           "incoming",
				Source:         "+15551110003",
				Body:           "aci-only quote of A",
				SentAt:         deskTS + 1_000,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q,"text":"Desktop A message without contact"}`, deskTS, deskACIA),
			},
			{
				ID:             "desk-quote-b",
				ConversationID: "grp",
				Type:           "incoming",
				Source:         "+15551110004",
				Body:           "quote of B must not match A",
				SentAt:         deskTS + 2_000,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"author":%q,"authorAci":%q,"text":"Desktop A message without contact"}`, deskTS, deskPhone, deskACIB),
			},
		},
	})
	if _, err := (&SignalDesktop{SupportDir: export2Dir, SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB(export2): %v", err)
	}
	deskQuoteAID := "signal:" + v2keys.SignalIncomingSourceID(groupConvID, "+15551110003", deskTS+1_000)
	if gotQA, err := store.GetMessageByID(deskQuoteAID); err != nil || gotQA == nil || gotQA.ReplyToID != deskOrigID {
		t.Fatalf("ACI-only quote of Desktop A message = %+v, want ReplyToID=%q, err=%v", gotQA, deskOrigID, err)
	}
	deskQuoteBID := "signal:" + v2keys.SignalIncomingSourceID(groupConvID, "+15551110004", deskTS+2_000)
	if gotQB, err := store.GetMessageByID(deskQuoteBID); err != nil || gotQB == nil || gotQB.ReplyToID != "" {
		t.Fatalf("B quote in export2 wrongly matched Desktop A message: %+v, err=%v", gotQB, err)
	}

	// Skipped legacy duplicate survivor path: when a longer legacy row already
	// exists without author ACI, importing Desktop's copy carrying explicit ACI
	// must record that ACI on the validated survivor so a later ACI-only quote
	// resolves after phone reuse.
	const (
		survPhone = "+15558885555"
		survACIA  = "55555555-aaaa-4444-8888-555555555555"
		survACIB  = "66666666-bbbb-4444-8888-666666666666"
		survTS    = int64(1_700_000_056_000)
		survID    = "signal:555555555555555555555555555555555555a001"
	)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      survID,
		ConversationID: groupConvID,
		SenderName:     "A Legacy",
		SenderNumber:   survPhone,
		Body:           "longer pre-existing legacy survivor body",
		TimestampMS:    survTS,
		Status:         "received",
		IsFromMe:       false,
		SourcePlatform: "signal",
		SourceID:       "555555555555555555555555555555555555a001",
	}); err != nil {
		t.Fatal(err)
	}
	survExportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "grp", Type: "group", Name: "Ambig Group", GroupID: groupID},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:              "desk-shorter-dup",
				ConversationID:  "grp",
				Type:            "incoming",
				Source:          survPhone,
				SourceServiceID: survACIA,
				Body:            "short dup",
				SentAt:          survTS,
			},
		},
	})
	if _, err := (&SignalDesktop{SupportDir: survExportDir, SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB(survExport): %v", err)
	}
	// A second identical import must NOT overwrite the winning longer legacy body.
	if _, err := (&SignalDesktop{SupportDir: survExportDir, SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB(survExport repeat): %v", err)
	}
	if gotSurv, err := store.GetMessageByID(survID); err != nil || gotSurv == nil || gotSurv.Body != "longer pre-existing legacy survivor body" {
		t.Fatalf("repeat Desktop import overwrote winning legacy survivor body: %+v, err=%v", gotSurv, err)
	}
	if err := store.RecordSignalObservedPhoneACI(survPhone, survACIB); err != nil {
		t.Fatal(err)
	}
	survQuoteDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "grp", Type: "group", Name: "Ambig Group", GroupID: groupID},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "surv-quote-a",
				ConversationID: "grp",
				Type:           "incoming",
				Source:         "+15551110005",
				Body:           "aci-only quote of legacy survivor",
				SentAt:         survTS + 1_000,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q,"text":"longer pre-existing legacy survivor body"}`, survTS, survACIA),
			},
		},
	})
	if _, err := (&SignalDesktop{SupportDir: survQuoteDir, SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB(survQuote): %v", err)
	}
	survQuoteID := "signal:" + v2keys.SignalIncomingSourceID(groupConvID, "+15551110005", survTS+1_000)
	if gotSQ, err := store.GetMessageByID(survQuoteID); err != nil || gotSQ == nil || gotSQ.ReplyToID != survID {
		t.Fatalf("ACI-only quote of skipped legacy survivor = %+v, want ReplyToID=%q, err=%v", gotSQ, survID, err)
	}

	// DM rescan + reply linking after incremental phone ambiguity: A's prior DM
	// lives exclusively in signal:dmPhone; after B reuses dmPhone, rescanning
	// A's DM + a new reply quoting A keeps both in signal:dmPhone (no duplicate
	// in signal:dmACIA and reply links cleanly to A's original), while B's DM
	// stays isolated in signal:dmACIB.
	const (
		dmPhone  = "+15558884444"
		dmConvP  = "signal:" + dmPhone
		dmACIA   = "77777777-aaaa-4444-8888-777777777777"
		dmACIB   = "88888888-bbbb-4444-8888-888888888888"
		dmOrigTS = int64(1_700_000_058_000)
	)
	dmOrigSrc := v2keys.SignalIncomingSourceID(dmConvP, dmPhone, dmOrigTS)
	dmOrigID := "signal:" + dmOrigSrc
	if err := store.UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACI(
		&db.Message{
			MessageID:      dmOrigID,
			ConversationID: dmConvP,
			SenderName:     "DM A",
			SenderNumber:   dmPhone,
			Body:           "DM A original",
			TimestampMS:    dmOrigTS,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       dmOrigSrc,
		},
		&db.Conversation{
			ConversationID: dmConvP,
			Name:           "DM A",
			IsGroup:        false,
			LastMessageTS:  dmOrigTS,
			SourcePlatform: "signal",
			Participants:   "[]",
		},
		"",
		true,
		nil,
		dmACIA,
	); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSignalObservedPhoneACI(dmPhone, dmACIA); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSignalObservedPhoneACI(dmPhone, dmACIB); err != nil {
		t.Fatal(err)
	}
	dmRescanDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "dm-a", Type: "private", ProfileFullName: "DM A", E164: dmPhone, ServiceID: dmACIA},
			{ID: "dm-b", Type: "private", ProfileFullName: "DM B", E164: dmPhone, ServiceID: dmACIB},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID:              "dm-a-orig-rescan",
				ConversationID:  "dm-a",
				Type:            "incoming",
				Source:          dmPhone,
				SourceServiceID: dmACIA,
				Body:            "DM A original",
				SentAt:          dmOrigTS,
			},
			{
				ID:             "dm-a-reply",
				ConversationID: "dm-a",
				Type:           "outgoing",
				Body:           "replying to DM A",
				SentAt:         dmOrigTS + 1_000,
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"author":%q,"authorAci":%q,"text":"DM A original"}`, dmOrigTS, dmPhone, dmACIA),
			},
			{
				ID:              "dm-b-msg",
				ConversationID:  "dm-b",
				Type:            "incoming",
				Source:          dmPhone,
				SourceServiceID: dmACIB,
				Body:            "DM B isolated",
				SentAt:          dmOrigTS + 2_000,
			},
		},
	})
	if _, err := (&SignalDesktop{SupportDir: dmRescanDir, SinceMS: -1}).ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB(dmRescan): %v", err)
	}
	dmPMsgs, err := store.GetMessagesByConversation(dmConvP, 20)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(dmConvP): %v", err)
	}
	if len(dmPMsgs) != 2 {
		t.Fatalf("DM signal:%s message count after rescan+reply = %d, want 2", dmPhone, len(dmPMsgs))
	}
	var dmAReply *db.Message
	for _, m := range dmPMsgs {
		if m.Body == "replying to DM A" {
			dmAReply = m
		}
	}
	if dmAReply == nil || dmAReply.ReplyToID != dmOrigID {
		t.Fatalf("DM A reply = %+v, want ReplyToID=%q in %q", dmAReply, dmOrigID, dmConvP)
	}
	if dmACIAMsgs, err := store.GetMessagesByConversation("signal:"+dmACIA, 20); err != nil || len(dmACIAMsgs) != 0 {
		t.Fatalf("DM A rescan leaked messages into signal:%s: %+v, %v", dmACIA, dmACIAMsgs, err)
	}
	if dmACIBMsgs, err := store.GetMessagesByConversation("signal:"+dmACIB, 20); err != nil || len(dmACIBMsgs) != 1 || dmACIBMsgs[0].Body != "DM B isolated" {
		t.Fatalf("DM B was not isolated in signal:%s: %+v, %v", dmACIB, dmACIBMsgs, err)
	}
}
