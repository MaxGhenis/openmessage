package importer

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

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

func TestSignalDesktopImportReconcilesCanonicalMessageAndPreservesMetadata(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const ts = int64(1700000000123)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000000123",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "pic caption",
		TimestampMS:    ts,
		Status:         "delivered",
		IsFromMe:       true,
		MentionsMe:     true,
		MediaID:        "signallocal:kept.jpg",
		MimeType:       "image/jpeg",
		DecryptionKey:  "dek-1",
		ReplyToID:      "signal:reply-target",
		SourcePlatform: "signal",
		SourceID:       "1700000000123",
	}); err != nil {
		t.Fatalf("seed canonical message: %v", err)
	}

	importOnce := func(export signalDesktopExport) *ImportResult {
		supportDir := stubSignalDesktopExport(t, export)
		res, err := (&SignalDesktop{
			SupportDir: supportDir,
			MyName:     "Jonathan Backer",
			MyAddress:  "+15550001111",
			SinceMS:    -1,
		}).ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		return res
	}

	// Empty existing Reactions fills from Desktop while preserving canonical metadata
	// and ignoring Desktop's fallback [Attachment] body.
	res := importOnce(signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "media-1",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				SentAt:         ts,
				ReactionsJSON:  `[{"emoji":"❤️","fromId":"+15551234567"}]`,
			},
		},
	})
	if res.MessagesImported != 0 || res.MessagesDuplicate != 1 {
		t.Fatalf("first ImportFromDB = %+v, want 0 imported and 1 duplicate", res)
	}
	rows, err := store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows after first sync = %+v, %v; want 1 row", rows, err)
	}
	got := rows[0]
	if got.MessageID != "signal:1700000000123" ||
		got.SenderName != "Me" ||
		got.Body != "pic caption" ||
		got.Status != "delivered" ||
		!got.MentionsMe ||
		got.MediaID != "signallocal:kept.jpg" ||
		got.MimeType != "image/jpeg" ||
		got.DecryptionKey != "dek-1" ||
		got.ReplyToID != "signal:reply-target" ||
		got.SourceID != "1700000000123" ||
		!strings.Contains(got.Reactions, "❤️") {
		t.Fatalf("reconciled canonical message = %+v", got)
	}

	// Import #2 updates the same actor's Desktop reaction (❤️ -> 👍) while preserving
	// a separate live reaction and refusing to resurrect a live-removed reaction.
	if err := store.UpdateSignalMessageReactions(
		"signal:1700000000123",
		`[{"emoji":"❤️","count":1,"actors":["+15551234567"]},{"emoji":"😂","count":1,"actors":["+15559998888"]}]`,
		"+15559998888",
		"😂",
		ts+200,
	); err != nil {
		t.Fatalf("UpdateSignalMessageReactions(live add): %v", err)
	}
	if err := store.UpdateSignalMessageReactions(
		"signal:1700000000123",
		`[{"emoji":"❤️","count":1,"actors":["+15551234567"]},{"emoji":"😂","count":1,"actors":["+15559998888"]}]`,
		"+15557776666",
		"",
		ts+300,
	); err != nil {
		t.Fatalf("UpdateSignalMessageReactions(live remove): %v", err)
	}
	res = importOnce(signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "media-1",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				SentAt:         ts,
				ReactionsJSON:  `[{"emoji":"👍","fromId":"+15551234567"},{"emoji":"😮","fromId":"+15557776666","timestamp":` + fmt.Sprintf("%d", ts+100) + `}]`,
			},
		},
	})
	if res.MessagesImported != 0 || res.MessagesDuplicate != 1 || res.MessagesUpdated != 1 {
		t.Fatalf("second ImportFromDB = %+v, want 0 imported, 1 duplicate, 1 updated", res)
	}
	rows, err = store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows after second sync = %+v, %v", rows, err)
	}
	if !strings.Contains(rows[0].Reactions, "👍") || strings.Contains(rows[0].Reactions, "❤️") ||
		!strings.Contains(rows[0].Reactions, "😂") || strings.Contains(rows[0].Reactions, "😮") {
		t.Fatalf("merged Reactions = %q, want 👍 + 😂 preserved and ❤️ / stale 😮 absent", rows[0].Reactions)
	}

	// Clearing Desktop's own reaction removes it without touching the live 😂 reaction,
	// while keeping the live removal tombstone intact for future stale snapshots.
	res = importOnce(signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "media-1",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				SentAt:         ts,
				ReactionsJSON:  `[]`,
			},
		},
	})
	if res.MessagesUpdated != 1 {
		t.Fatalf("third ImportFromDB = %+v, want 1 updated after Desktop cleared its reaction", res)
	}
	rows, err = store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows after third sync = %+v, %v", rows, err)
	}
	if strings.Contains(rows[0].Reactions, "👍") || !strings.Contains(rows[0].Reactions, "😂") {
		t.Fatalf("Reactions after Desktop removal = %q, want 👍 cleared and live 😂 preserved", rows[0].Reactions)
	}

	// Import #4: stale Desktop snapshot still carrying pre-removal 😮 (at ts+100 < removeTS ts+300)
	// must NOT resurrect it even after the tombstone was omitted in Import #3.
	res = importOnce(signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "media-1",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				SentAt:         ts,
				ReactionsJSON:  `[{"emoji":"😮","fromId":"+15557776666","timestamp":` + fmt.Sprintf("%d", ts+100) + `}]`,
			},
		},
	})
	rows, err = store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows after stale snapshot = %+v, %v", rows, err)
	}
	if strings.Contains(rows[0].Reactions, "😮") || !strings.Contains(rows[0].Reactions, "😂") {
		t.Fatalf("stale snapshot resurrected removed reaction: got %q", rows[0].Reactions)
	}
}

func TestCanonicalSendTextDesktopSyncIdempotency(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const ts = int64(1700000000123)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.RecordOutgoingMessage(&db.Message{
		MessageID:      "signal:1700000000123",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "ok",
		TimestampMS:    ts,
		Status:         "delivered",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000000123",
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage: %v", err)
	}

	export := signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
		}},
		Messages: []signalDesktopMessageRow{
			{ID: "desktop-earlier", ConversationID: "priv-peer", Type: "outgoing", Body: "ok", SentAt: ts - 4_000},
			{ID: "desktop-echo", ConversationID: "priv-peer", Type: "outgoing", Body: "ok", SentAt: ts},
		},
	}

	runSync := func() *ImportResult {
		supportDir := stubSignalDesktopExport(t, export)
		res, err := (&SignalDesktop{
			SupportDir: supportDir,
			MyName:     "Jonathan Backer",
			MyAddress:  "+15550001111",
			SinceMS:    -1,
		}).ImportFromDB(store)
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		return res
	}

	if res := runSync(); res.MessagesImported != 1 || res.MessagesDuplicate != 1 {
		t.Fatalf("first Desktop sync = %+v, want 1 imported (earlier) and 1 duplicate (canonical echo)", res)
	}
	if res := runSync(); res.MessagesImported != 0 || res.MessagesDuplicate != 2 {
		t.Fatalf("second Desktop sync = %+v, want 0 imported and 2 duplicate", res)
	}

	rows, err := store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows after sync = %+v, %v; want 2 distinct rows", rows, err)
	}
	canonicalRow, err := store.GetMessageByID("signal:1700000000123")
	if err != nil || canonicalRow == nil || canonicalRow.SenderName != "Me" || canonicalRow.SourceID != "1700000000123" {
		t.Fatalf("canonical row after sync = %+v, %v", canonicalRow, err)
	}
}

func TestSignalDesktopImportRequiresSentAtForCanonicalMatchAndHandlesReverseOrder(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const canonicalTS = int64(1700000000500)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: canonicalTS, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Canonical send at t = canonicalTS.
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:1700000000500", ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "real send", TimestampMS: canonicalTS, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000000500",
	}); err != nil {
		t.Fatalf("seed canonical: %v", err)
	}

	// Outgoing Desktop row with SentAt == 0 falling back to ReceivedAt == canonicalTS must NOT merge.
	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: canonicalTS,
		}},
		Messages: []signalDesktopMessageRow{
			{ID: "no-sent", ConversationID: "priv-peer", Type: "outgoing", Body: "received-only", SentAt: 0, ReceivedAt: canonicalTS},
		},
	})
	res, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: "Jonathan Backer", MyAddress: "+15550001111", SinceMS: -1,
	}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB(SentAt=0) = %+v, %v", res, err)
	}
	if res.MessagesImported != 1 {
		t.Fatalf("SentAt=0 should import separately, got %+v", res)
	}

	// Reverse arrival order 1: Desktop imports first (signal:local:...), then RecordOutgoingMessage
	// projects signal:<ts> -> folds into one canonical row.
	revTS := int64(1700000010000)
	revLocalID, _ := signalDesktopMessageIDs(convoID, "+15550001111", revTS, "reverse order", true)
	supportDir = stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: revTS,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID: "rev-desktop", ConversationID: "priv-peer", Type: "outgoing", Body: "reverse order",
				SentAt: revTS, ReactionsJSON: `[{"emoji":"❤️","fromId":"+15551234567"}]`,
			},
		},
	})
	if res, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: "Jonathan Backer", MyAddress: "+15550001111", SinceMS: -1,
	}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB(reverse) = %+v, %v", res, err)
	}
	if err := store.RecordOutgoingMessage(&db.Message{
		MessageID: "signal:1700000010000", ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "reverse order", TimestampMS: revTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000010000",
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(reverse): %v", err)
	}
	if oldLocal, _ := store.GetMessageByID(revLocalID); oldLocal != nil {
		t.Fatalf("duplicate local row survived RecordOutgoingMessage: %+v", oldLocal)
	}
	canonicalRev, err := store.GetMessageByID("signal:1700000010000")
	if err != nil || canonicalRev == nil || !strings.Contains(canonicalRev.Reactions, "❤️") {
		t.Fatalf("canonical reverse row = %+v, %v; want reactions folded from local row", canonicalRev, err)
	}

	// Reverse arrival order 2: Both verified signal:local:... and signal:<ts> coexist when ImportFromDB runs ->
	// ImportFromDB folds both into canonical signal:<ts> and deletes signal:local:...
	bothTS := int64(1700000020000)
	bothLocalID, _ := signalDesktopMessageIDs(convoID, "+15550001111", bothTS, "coexist", true)
	supportDir = stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: bothTS,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID: "coexist", ConversationID: "priv-peer", Type: "outgoing", Body: "coexist",
				SentAt: bothTS, ReactionsJSON: `[{"emoji":"👍","fromId":"+15551234567"}]`,
			},
		},
	})
	if res, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: "Jonathan Backer", MyAddress: "+15550001111", SinceMS: -1,
	}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB(seed coexist) = %+v, %v", res, err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:1700000020000", ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "coexist", TimestampMS: bothTS, Status: "delivered", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000020000",
	}); err != nil {
		t.Fatalf("seed coexist canonical: %v", err)
	}
	res, err = (&SignalDesktop{
		SupportDir: supportDir, MyName: "Jonathan Backer", MyAddress: "+15550001111", SinceMS: -1,
	}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB(coexist) = %+v, %v", res, err)
	}
	if oldBoth, _ := store.GetMessageByID(bothLocalID); oldBoth != nil {
		t.Fatalf("coexisting local row survived ImportFromDB: %+v", oldBoth)
	}
	canonicalBoth, err := store.GetMessageByID("signal:1700000020000")
	if err != nil || canonicalBoth == nil || canonicalBoth.Status != "delivered" || !strings.Contains(canonicalBoth.Reactions, "👍") {
		t.Fatalf("coexist canonical row = %+v, %v", canonicalBoth, err)
	}
}

func TestSignalDesktopImportFixesProjectorTimestampMediaAndQuote(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const peerACI = "000a58a9-e8cc-4204-bf5e-e52c3d5b234c"
	const quoteTS = int64(1700000000000)
	const sentTS = int64(1700000030000)

	// Resolved E164 quoted message actually stored in DB, plus dangling ACI quote ID on outgoing row.
	resolvedQuoteID, _ := signalDesktopMessageIDs(convoID, "+15551234567", quoteTS, "target", false)
	danglingQuoteID, _ := signalDesktopMessageIDs(convoID, peerACI, quoteTS, "target", false)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: sentTS, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: resolvedQuoteID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
		Body: "target", TimestampMS: quoteTS, Status: "received", SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	const remoteAttTS = sentTS + 1000
	const encryptedAttTS = sentTS + 2000
	// Seed a missing local file path with stale decryption_key so Desktop repairs it.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000030000",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "real caption",
		TimestampMS:    sentTS + 2500, // outbox completion time from v2wire.Projector
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        encodeSignalDesktopLocalAttachment(filepath.Join(t.TempDir(), "missing.jpg")),
		MimeType:       "image/png",
		DecryptionKey:  "stale-key",
		ReplyToID:      danglingQuoteID,
		SourcePlatform: "signal",
		SourceID:       "1700000030000",
	}); err != nil {
		t.Fatalf("seed canonical: %v", err)
	}
	// Working signalatt: reference must NOT be overwritten by Desktop attachments.noindex.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      fmt.Sprintf("signal:%d", remoteAttTS),
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "[Photo]",
		TimestampMS:    remoteAttTS,
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        "signalatt:working-remote-id",
		MimeType:       "image/png",
		SourcePlatform: "signal",
		SourceID:       fmt.Sprintf("%d", remoteAttTS),
	}); err != nil {
		t.Fatalf("seed working signalatt message: %v", err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ServiceID: peerACI, ActiveAt: encryptedAttTS,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "desktop-media",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				SentAt:         sentTS,
				AttachmentPath: "ab/photo.jpg",
				ContentType:    "image/jpeg",
				QuoteJSON:      fmt.Sprintf(`{"id":%d,"authorAci":%q,"text":"target"}`, quoteTS, peerACI),
			},
			{
				ID:             "desktop-over-signalatt",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				SentAt:         remoteAttTS,
				AttachmentPath: "ab/photo.jpg",
				ContentType:    "image/jpeg",
			},
			{
				ID:                  "desktop-v2-encrypted",
				ConversationID:      "priv-peer",
				Type:                "incoming",
				SentAt:              encryptedAttTS,
				Source:              "+15551234567",
				AttachmentPath:      "ab/photo.jpg",
				AttachmentEncrypted: true,
				ContentType:         "image/jpeg",
			},
		},
	})
	desktopAttachment := filepath.Join(supportDir, "attachments.noindex", "ab", "photo.jpg")
	if err := os.MkdirAll(filepath.Dir(desktopAttachment), 0o700); err != nil {
		t.Fatalf("mkdir attachment dir: %v", err)
	}
	if err := os.WriteFile(desktopAttachment, []byte("jpeg-bytes"), 0o600); err != nil {
		t.Fatalf("write desktop attachment: %v", err)
	}

	res, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: "Jonathan Backer", MyAddress: "+15550001111", SinceMS: -1,
	}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", res, err)
	}
	if res.MessagesImported != 1 || res.MessagesUpdated != 1 || res.MessagesDuplicate != 2 {
		t.Fatalf("ImportFromDB = %+v, want 1 imported, 1 updated, and 2 duplicate", res)
	}
	got, err := store.GetMessageByID("signal:1700000030000")
	if err != nil || got == nil {
		t.Fatalf("GetMessageByID = %+v, %v", got, err)
	}
	if got.TimestampMS != sentTS {
		t.Fatalf("TimestampMS = %d, want Signal sent time %d", got.TimestampMS, sentTS)
	}
	if got.Body != "real caption" {
		t.Fatalf("Body = %q, want real caption preserved over [Photo] placeholder", got.Body)
	}
	wantMedia := encodeSignalDesktopLocalAttachment(desktopAttachment)
	if got.MediaID != wantMedia || got.DecryptionKey != "" {
		t.Fatalf("MediaID/DecryptionKey = (%q, %q), want repaired (%q, \"\")", got.MediaID, got.DecryptionKey, wantMedia)
	}
	if got.ReplyToID != resolvedQuoteID {
		t.Fatalf("ReplyToID = %q, want resolved %q", got.ReplyToID, resolvedQuoteID)
	}

	gotRemote, err := store.GetMessageByID(fmt.Sprintf("signal:%d", remoteAttTS))
	if err != nil || gotRemote == nil {
		t.Fatalf("GetMessageByID(signalatt) = %+v, %v", gotRemote, err)
	}
	if gotRemote.MediaID != "signalatt:working-remote-id" {
		t.Fatalf("working signalatt MediaID overwritten = %q, want signalatt:working-remote-id", gotRemote.MediaID)
	}

	encryptedID, _ := signalDesktopMessageIDs(convoID, "+15551234567", encryptedAttTS, "", false)
	gotEncrypted, err := store.GetMessageByID(encryptedID)
	if err != nil || gotEncrypted == nil {
		t.Fatalf("GetMessageByID(encrypted) = %+v, %v", gotEncrypted, err)
	}
	if gotEncrypted.MediaID != "" {
		t.Fatalf("v2 encrypted Desktop attachment MediaID = %q, want empty so ciphertext is never served as image", gotEncrypted.MediaID)
	}
	if !strings.Contains(gotEncrypted.Body, "Photo") {
		t.Fatalf("v2 encrypted body = %q, want [Photo]", gotEncrypted.Body)
	}
}

func TestSignalDesktopExportDoesNotEmitRawLocalKeys(t *testing.T) {
	scriptBytes, err := signalDesktopExportFS.ReadFile("signal_desktop_export.cjs")
	if err != nil {
		t.Fatalf("read signal_desktop_export.cjs: %v", err)
	}
	source := string(scriptBytes)
	if strings.Contains(source, "attachment_local_key") || strings.Contains(source, "local_key") {
		t.Fatal("signal_desktop_export.cjs must not emit raw attachment_local_key values")
	}
	if !strings.Contains(source, "attachment_encrypted") {
		t.Fatal("signal_desktop_export.cjs must emit boolean attachment_encrypted flag")
	}
}

func TestSignalDesktopExportSQLPredicateWithRealSQLite(t *testing.T) {
	scriptBytes, err := signalDesktopExportFS.ReadFile("signal_desktop_export.cjs")
	if err != nil {
		t.Fatalf("read signal_desktop_export.cjs: %v", err)
	}
	reMain := regexp.MustCompile("(?s)const messagesSQL = `(.*?)`;")
	matchesMain := reMain.FindSubmatch(scriptBytes)
	if len(matchesMain) != 2 {
		t.Fatalf("failed to extract messagesSQL from signal_desktop_export.cjs")
	}
	reSince := regexp.MustCompile("(?s)const messagesSinceClauseSQL = `(.*?)`;")
	matchesSince := reSince.FindSubmatch(scriptBytes)
	if len(matchesSince) != 2 {
		t.Fatalf("failed to extract messagesSinceClauseSQL from signal_desktop_export.cjs")
	}
	baseSQL := string(matchesMain[1]) + string(matchesSince[1])

	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()

	for _, stmt := range []string{
		`CREATE TABLE messages (id TEXT, conversationId TEXT, type TEXT, body TEXT, sent_at INTEGER, received_at INTEGER, source TEXT, sourceServiceId TEXT, json TEXT)`,
		`CREATE TABLE message_attachments (messageId TEXT, contentType TEXT, path TEXT, fileName TEXT, caption TEXT)`,
		// Old rows BEFORE sinceMS.
		`INSERT INTO messages VALUES ('old-text', 'c1', 'text', 'too old', 900, 900, '', '', '{}')`,
		`INSERT INTO messages VALUES ('old-in', 'c1', 'incoming', 'old incoming', 920, 920, '', '', '{}')`,
		`INSERT INTO messages VALUES ('old-out', 'c1', 'outgoing', 'too old out', 950, 950, '', '', '{}')`,
		// Post-cutoff incoming, non-standard 'text', and outgoing rows AT/AFTER sinceMS.
		`INSERT INTO messages VALUES ('new-in', 'c1', 'incoming', 'kept incoming', 1000, 1000, '', '', '{}')`,
		`INSERT INTO messages VALUES ('new-text', 'c1', 'text', 'kept text', 1050, 1050, '', '', '{}')`,
		// Ignored system notification type even with body AT/AFTER sinceMS.
		`INSERT INTO messages VALUES ('sys-keychange', 'c1', 'keychange', 'safety number changed', 1100, 1100, '', '', '{}')`,
		`INSERT INTO messages VALUES ('new-out', 'c1', 'outgoing', 'kept outgoing', 1150, 1150, '', '', '{}')`,
		// Empty type carrying attachment AT/AFTER sinceMS.
		`INSERT INTO messages VALUES ('att-only', 'c1', '', '', 1200, 1200, '', '', '{}')`,
		`INSERT INTO message_attachments VALUES ('att-only', 'image/png', 'ab/att.png', 'att.png', '')`,
	} {
		if _, err := sqlDB.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}

	rows, err := sqlDB.Query(baseSQL, int64(1000))
	if err != nil {
		t.Fatalf("query messagesSQL: %v", err)
	}
	defer rows.Close()

	var gotIDs []string
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("rows.Columns(): %v", err)
	}
	for rows.Next() {
		dest := make([]any, len(cols))
		var id string
		for i := range cols {
			if i == 0 {
				dest[i] = &id
			} else {
				var dummy any
				dest[i] = &dummy
			}
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("rows.Scan(): %v", err)
		}
		gotIDs = append(gotIDs, id)
	}
	want := []string{"new-in", "new-text", "new-out", "att-only"}
	if strings.Join(gotIDs, ",") != strings.Join(want, ",") {
		t.Fatalf("SQL predicate returned %v, want %v", gotIDs, want)
	}
}

func TestSignalDesktopImportEditHistoryProtectsLiveEdits(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const laggingTS = int64(1700000007001)
	const advancingTS = int64(1700000007002)
	laggingID, laggingSourceID := signalDesktopMessageIDs(convoID, "+15551234567", laggingTS, "", false)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: advancingTS, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      laggingID,
		ConversationID: convoID,
		SenderName:     "Peer",
		SenderNumber:   "+15551234567",
		Body:           "live v3",
		TimestampMS:    laggingTS,
		Status:         "received",
		SourcePlatform: "signal",
		SourceID:       laggingSourceID,
	}); err != nil {
		t.Fatalf("seed lagging message: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000007002",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "original v1",
		TimestampMS:    advancingTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000007002",
	}); err != nil {
		t.Fatalf("seed advancing message: %v", err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: advancingTS,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:              "desktop-lagging",
				ConversationID:  "priv-peer",
				Type:            "incoming",
				Body:            "lagging longer v2",
				SentAt:          laggingTS,
				EditHistoryJSON: `[{"body":"original v1"}]`,
			},
			{
				ID:              "desktop-advancing",
				ConversationID:  "priv-peer",
				Type:            "outgoing",
				Body:            "desktop edited v2",
				SentAt:          advancingTS,
				EditHistoryJSON: `[{"body":"original v1"}]`,
			},
		},
	})

	res, err := (&SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Jonathan Backer",
		MyAddress:  "+15550001111",
		SinceMS:    -1,
	}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", res, err)
	}
	if res.MessagesImported != 0 || res.MessagesDuplicate != 2 || res.MessagesUpdated != 1 {
		t.Fatalf("ImportFromDB counts = %+v, want imported=0 duplicate=2 updated=1", res)
	}

	gotLagging, err := store.GetMessageByID(laggingID)
	if err != nil || gotLagging == nil {
		t.Fatalf("GetMessageByID(lagging) = %+v, %v", gotLagging, err)
	}
	if gotLagging.Body != "live v3" {
		t.Fatalf("lagging Desktop reverted live edit: got %q, want %q", gotLagging.Body, "live v3")
	}

	gotAdvancing, err := store.GetMessageByID("signal:1700000007002")
	if err != nil || gotAdvancing == nil {
		t.Fatalf("GetMessageByID(advancing) = %+v, %v", gotAdvancing, err)
	}
	if gotAdvancing.Body != "desktop edited v2" {
		t.Fatalf("advancing Desktop edit did not update: got %q, want %q", gotAdvancing.Body, "desktop edited v2")
	}
}

func TestSignalDesktopImportEditCycleAndLiteralPlaceholderProtection(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const cycleTS = int64(1700000080001)
	const literalTS = int64(1700000080002)
	const textCapTS = int64(1700000080003)

	cycleID, cycleSrc := signalDesktopMessageIDs(convoID, "+15551234567", cycleTS, "", false)
	literalID, literalSrc := signalDesktopMessageIDs(convoID, "+15551234567", literalTS, "", false)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: textCapTS, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Simulate A -> B -> A live edit cycle so EditCount == 2 and stored body == "A".
	cycleMsg := &db.Message{
		MessageID: cycleID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
		Body: "A", TimestampMS: cycleTS, Status: "received", SourcePlatform: "signal", SourceID: cycleSrc,
	}
	if err := store.UpsertMessage(cycleMsg); err != nil {
		t.Fatalf("seed cycle message: %v", err)
	}
	cycleMsg.Body = "B"
	if err := store.UpdateSignalEditedMessage(cycleMsg, cycleTS+1000); err != nil {
		t.Fatalf("edit -> B: %v", err)
	}
	cycleMsg.Body = "A"
	if err := store.UpdateSignalEditedMessage(cycleMsg, cycleTS+2000); err != nil {
		t.Fatalf("edit -> A: %v", err)
	}

	// Seed a text-only message whose literal body is "[Photo]" (no media),
	// plus an existing "[Attachment]" body with no mediaID/mimeType.
	if err := store.UpsertMessage(&db.Message{
		MessageID: literalID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
		Body: "[Photo]", TimestampMS: literalTS, Status: "received", SourcePlatform: "signal", SourceID: literalSrc,
	}); err != nil {
		t.Fatalf("seed literal [Photo] message: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: fmt.Sprintf("signal:%d", textCapTS), ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "older text", TimestampMS: textCapTS, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", textCapTS),
	}); err != nil {
		t.Fatalf("seed textCap message: %v", err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: textCapTS,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:              "desktop-cycle-lag",
				ConversationID:  "priv-peer",
				Type:            "incoming",
				Body:            "B",
				SentAt:          cycleTS,
				EditHistoryJSON: `[{"body":"A"}]`,
			},
			{
				ID:             "desktop-literal",
				ConversationID: "priv-peer",
				Type:           "incoming",
				Body:           "different unedited text",
				SentAt:         literalTS,
			},
			{
				ID:              "desktop-explicit-photo-text",
				ConversationID:  "priv-peer",
				Type:            "outgoing",
				Body:            "[Photo]",
				SentAt:          textCapTS,
				EditHistoryJSON: `[{"body":"older text"}]`,
			},
		},
	})

	res, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: "Jonathan Backer", MyAddress: "+15550001111", SinceMS: -1,
	}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", res, err)
	}

	gotCycle, _ := store.GetMessageByID(cycleID)
	if gotCycle.Body != "A" {
		t.Fatalf("A -> B -> A reverted to %q, want A preserved", gotCycle.Body)
	}
	gotLiteral, _ := store.GetMessageByID(literalID)
	if gotLiteral.Body != "[Photo]" {
		t.Fatalf("text-only literal [Photo] overwritten with %q, want [Photo] preserved", gotLiteral.Body)
	}
	gotExplicit, _ := store.GetMessageByID(fmt.Sprintf("signal:%d", textCapTS))
	if gotExplicit.Body != "[Photo]" {
		t.Fatalf("explicit Desktop edit to [Photo] lost: got %q, want [Photo]", gotExplicit.Body)
	}
}

func TestSignalDesktopOutgoingWithoutSentAtDoesNotCollideWithRecordOutgoingMessage(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}

	const convoID = "signal:+15551234567"
	const sharedTS = int64(1700000090000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: sharedTS, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: sharedTS,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:             "desktop-out-no-sent-at",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				Body:           "received-time-only outgoing",
				SentAt:         0,
				ReceivedAt:     sharedTS,
			},
		},
	})

	res, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
	}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 || res.MessagesImported != 1 {
		t.Fatalf("ImportFromDB = %+v, %v; want 1 imported", res, err)
	}

	if err := store.RecordOutgoingMessage(&db.Message{
		MessageID:      fmt.Sprintf("signal:%d", sharedTS),
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "unrelated canonical send at same ms",
		TimestampMS:    sharedTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       fmt.Sprintf("%d", sharedTS),
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage: %v", err)
	}

	store = reopenStore(t, store, dbPath)
	defer store.Close()
	rows, err := store.GetMessagesByConversation(convoID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("stored rows after RecordOutgoingMessage + reopen = %d (%+v), want both distinct messages kept", len(rows), rows)
	}
}

func TestSignalDesktopRound3Regressions(t *testing.T) {
	t.Run("delayed v2 projection after Desktop edit preserves edited body across reimport", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const sentTS = int64(1700000200000)
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: sentTS,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:              "desktop-edited-first",
				ConversationID:  "priv-peer",
				Type:            "outgoing",
				Body:            "edited B",
				SentAt:          sentTS,
				EditHistoryJSON: `[{"body":"original A","timestamp":1700000200000}]`,
			}},
		})

		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 || res.MessagesImported != 1 {
			t.Fatalf("initial ImportFromDB = %+v, %v", res, err)
		}

		// Delayed v2 projector records canonical signal:<ts> with original body A.
		canonicalID := fmt.Sprintf("signal:%d", sentTS)
		if err := store.RecordOutgoingMessage(&db.Message{
			MessageID: canonicalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "original A", TimestampMS: sentTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", sentTS),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage: %v", err)
		}

		got, _ := store.GetMessageByID(canonicalID)
		if got == nil || got.Body != "edited B" {
			t.Fatalf("canonical after delayed projection = %+v, want edited B preserved", got)
		}

		// Subsequent Desktop import keeps edited B cleanly as well.
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("second ImportFromDB = %+v, %v", res, err)
		}
		gotAfter, _ := store.GetMessageByID(canonicalID)
		if gotAfter == nil || gotAfter.Body != "edited B" {
			t.Fatalf("canonical after second import = %+v, want edited B preserved", gotAfter)
		}
	})

	t.Run("pre-upgrade SentAt=0 outgoing row migrates cleanly onto signal:received without colliding", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := db.New(dbPath)
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}

		const convoID = "signal:+15551234567"
		const sharedTS = int64(1700000210000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: sharedTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		legacyLocalID, legacyLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", sharedTS, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: legacyLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "pre-upgrade received-only", TimestampMS: sharedTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: legacyLocalSrc,
		}); err != nil {
			t.Fatalf("seed pre-upgrade row: %v", err)
		}

		canonicalID := fmt.Sprintf("signal:%d", sharedTS)
		if err := store.RecordOutgoingMessage(&db.Message{
			MessageID: canonicalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "unrelated canonical", TimestampMS: sharedTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", sharedTS),
		}, ""); err != nil {
			t.Fatalf("RecordOutgoingMessage: %v", err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: sharedTS,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "desktop-pre-upgrade-0",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				Body:           "pre-upgrade received-only",
				SentAt:         0,
				ReceivedAt:     sharedTS,
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		if oldLocal, _ := store.GetMessageByID(legacyLocalID); oldLocal != nil {
			t.Fatalf("pre-upgrade signal:local row survived migration: %+v", oldLocal)
		}
		store = reopenStore(t, store, dbPath)
		defer store.Close()

		rows, _ := store.GetMessagesByConversation(convoID, 10)
		if len(rows) != 2 {
			t.Fatalf("rows after migration + reopen = %d (%+v), want both distinct messages", len(rows), rows)
		}
		var sawCanonical, sawReceived bool
		for _, r := range rows {
			if r.MessageID == canonicalID && r.Body == "unrelated canonical" {
				sawCanonical = true
			}
			if strings.HasPrefix(r.MessageID, "signal:received:") && strings.HasPrefix(r.SourceID, "received:") && r.Body == "pre-upgrade received-only" {
				sawReceived = true
			}
		}
		if !sawCanonical || !sawReceived {
			t.Fatalf("unexpected rows after migration: %+v", rows)
		}
	})

	t.Run("literal [Photo] caption on media row is protected and upgrade edit cycle checks LiveEditedAtMS", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const photoCaptionTS = int64(1700000220001)
		const cycleTS = int64(1700000220002)
		const advCycleTS = int64(1700000220003)

		// Import explicit literal "[Photo]" caption on an image attachment (BodySynthesized = false).
		attPath := filepath.Join("ab", "literal-photo.jpg")
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: advCycleTS,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "desktop-literal-caption",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				Caption:        "[Photo]",
				SentAt:         photoCaptionTS,
				AttachmentPath: attPath,
				ContentType:    "image/jpeg",
			}},
		})
		attDisk := filepath.Join(supportDir, "attachments.noindex", attPath)
		if err := os.MkdirAll(filepath.Dir(attDisk), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(attDisk, []byte("jpg"), 0o600); err != nil {
			t.Fatalf("write att: %v", err)
		}
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(seed caption) = %+v, %v", res, err)
		}
		literalLocalID, _ := signalDesktopMessageIDs(convoID, "+15550001111", photoCaptionTS, "", true)

		// Upgrade edit cycle: stored "A" has EditCount=1 and LiveEditedAtMS = cycleTS+2000,
		// while advancing target starts with "A" at LiveEditedAtMS = advCycleTS+1000.
		cycleID, cycleSrc := signalDesktopMessageIDs(convoID, "+15551234567", cycleTS, "", false)
		advID, advSrc := signalDesktopMessageIDs(convoID, "+15551234567", advCycleTS, "", false)
		for _, m := range []*db.Message{
			{
				MessageID: cycleID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
				Body: "B", TimestampMS: cycleTS, Status: "received", SourcePlatform: "signal", SourceID: cycleSrc,
			},
			{
				MessageID: advID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
				Body: "B", TimestampMS: advCycleTS, Status: "received", SourcePlatform: "signal", SourceID: advSrc,
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		if err := store.UpdateSignalEditedMessage(&db.Message{
			MessageID: cycleID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
			Body: "A", TimestampMS: cycleTS, Status: "received", SourcePlatform: "signal", SourceID: cycleSrc,
		}, cycleTS+2000); err != nil {
			t.Fatalf("live edit cycle -> A: %v", err)
		}
		if err := store.UpdateSignalEditedMessage(&db.Message{
			MessageID: advID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
			Body: "A", TimestampMS: advCycleTS, Status: "received", SourcePlatform: "signal", SourceID: advSrc,
		}, advCycleTS+1000); err != nil {
			t.Fatalf("live edit adv -> A: %v", err)
		}

		// Now import stale Desktop snapshot:
		// 1) Older caption "older text" against literal "[Photo]" media message (0 edits)
		// 2) Stale cycle [B@t1, A@t0] -> "C" with timestamps < LiveEditedAtMS (cycleTS+2000)
		// 3) Advancing Desktop edit [B@t0, A@LiveEditedAtMS] -> "D" (>= advCycleTS+1000)
		supportDir = stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: advCycleTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID:             "desktop-literal-caption",
					ConversationID: "priv-peer",
					Type:           "outgoing",
					Caption:        "older text",
					SentAt:         photoCaptionTS,
					AttachmentPath: attPath,
					ContentType:    "image/jpeg",
				},
				{
					ID:              "desktop-stale-cycle",
					ConversationID:  "priv-peer",
					Type:            "incoming",
					Body:            "C",
					SentAt:          cycleTS,
					EditHistoryJSON: fmt.Sprintf(`[{"body":"B","timestamp":%d},{"body":"A","timestamp":%d}]`, cycleTS+500, cycleTS),
				},
				{
					ID:              "desktop-advancing-cycle",
					ConversationID:  "priv-peer",
					Type:            "incoming",
					Body:            "D",
					SentAt:          advCycleTS,
					EditHistoryJSON: fmt.Sprintf(`[{"body":"B","timestamp":%d},{"body":"A","timestamp":%d}]`, advCycleTS, advCycleTS+1000),
				},
			},
		})
		imp.SupportDir = supportDir
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(stale + advancing) = %+v, %v", res, err)
		}

		gotLiteral, _ := store.GetMessageByID(literalLocalID)
		if gotLiteral == nil || gotLiteral.Body != "[Photo]" {
			t.Fatalf("literal [Photo] caption overwritten = %+v, want [Photo] preserved", gotLiteral)
		}
		gotCycle, _ := store.GetMessageByID(cycleID)
		if gotCycle == nil || gotCycle.Body != "A" {
			t.Fatalf("upgrade edit cycle reverted = %+v, want A preserved", gotCycle)
		}
		gotAdv, _ := store.GetMessageByID(advID)
		if gotAdv == nil || gotAdv.Body != "D" {
			t.Fatalf("advancing Desktop edit skipped = %+v, want D applied", gotAdv)
		}
	})

	t.Run("removing last reaction persists empty string in DB", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000230000)
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "desktop-last-react",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				Body:           "hello",
				SentAt:         ts,
				ReactionsJSON:  `[{"emoji":"❤️","fromId":"+15551234567"}]`,
			}},
		})
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(add reaction) = %+v, %v", res, err)
		}
		msgID, _ := signalDesktopMessageIDs(convoID, "+15550001111", ts, "", true)
		withReact, _ := store.GetMessageByID(msgID)
		if withReact == nil || !strings.Contains(withReact.Reactions, "❤️") {
			t.Fatalf("expected seeded Desktop reaction, got %+v", withReact)
		}

		// Now remove the last reaction on Desktop -> SQLite column must clear to "".
		imp.SupportDir = stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID:             "desktop-last-react",
				ConversationID: "priv-peer",
				Type:           "outgoing",
				Body:           "hello",
				SentAt:         ts,
				ReactionsJSON:  `[]`,
			}},
		})
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 || res.MessagesUpdated != 1 {
			t.Fatalf("ImportFromDB(clear last reaction) = %+v, %v", res, err)
		}
		cleared, _ := store.GetMessageByID(msgID)
		if cleared == nil || cleared.Reactions != "" {
			t.Fatalf("Reactions after clearing last reaction = %q, want empty string", cleared.Reactions)
		}
	})

	t.Run("missing signalatt file is repaired when SignalConfigDir is configured", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const missingTS = int64(1700000240001)
		const presentTS = int64(1700000240002)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: presentTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		signalConfigDir := t.TempDir()
		attStoreDir := filepath.Join(signalConfigDir, "attachments")
		if err := os.MkdirAll(attStoreDir, 0o700); err != nil {
			t.Fatalf("mkdir attachments: %v", err)
		}
		if err := os.WriteFile(filepath.Join(attStoreDir, "present-remote-id"), []byte("remote-ok"), 0o600); err != nil {
			t.Fatalf("write present attachment: %v", err)
		}

		for _, m := range []*db.Message{
			{
				MessageID: fmt.Sprintf("signal:%d", missingTS), ConversationID: convoID,
				SenderName: "Me", SenderNumber: "+15550001111", Body: "[Photo]",
				TimestampMS: missingTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:missing-remote-id", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", missingTS),
			},
			{
				MessageID: fmt.Sprintf("signal:%d", presentTS), ConversationID: convoID,
				SenderName: "Me", SenderNumber: "+15550001111", Body: "[Photo]",
				TimestampMS: presentTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:present-remote-id", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", presentTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		attRel := filepath.Join("ab", "repaired.jpg")
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: presentTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-repair-missing", ConversationID: "priv-peer", Type: "outgoing",
					SentAt: missingTS, AttachmentPath: attRel, ContentType: "image/jpeg",
				},
				{
					ID: "desktop-keep-present", ConversationID: "priv-peer", Type: "outgoing",
					SentAt: presentTS, AttachmentPath: attRel, ContentType: "image/jpeg",
				},
			},
		})
		attDisk := filepath.Join(supportDir, "attachments.noindex", attRel)
		if err := os.MkdirAll(filepath.Dir(attDisk), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(attDisk, []byte("desktop-plaintext-jpg"), 0o600); err != nil {
			t.Fatalf("write att: %v", err)
		}

		if res, err := (&SignalDesktop{
			SupportDir: supportDir, SignalConfigDir: signalConfigDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		repaired, _ := store.GetMessageByID(fmt.Sprintf("signal:%d", missingTS))
		if repaired == nil || repaired.MediaID != encodeSignalDesktopLocalAttachment(attDisk) {
			t.Fatalf("missing signalatt not repaired: got %+v", repaired)
		}
		preserved, _ := store.GetMessageByID(fmt.Sprintf("signal:%d", presentTS))
		if preserved == nil || preserved.MediaID != "signalatt:present-remote-id" {
			t.Fatalf("present signalatt overwritten: got %+v", preserved)
		}
	})
}

func TestSignalDesktopRound4Regressions(t *testing.T) {
	t.Run("verified Desktop import never folds unverified same-body signal:local row into canonical and migrates SentAt=0 first", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const sharedTS = int64(1700000250001)
		const orderTS = int64(1700000250002)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: orderTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Case 1: Unverified signal:local row with matching body "same body" coexists with canonical;
		// verified Desktop import at sharedTS must NOT fold/delete unverified legacyID.
		legacyID, legacySrc := signalDesktopMessageIDs(convoID, "+15550001111", sharedTS, "", true)
		canonicalID := fmt.Sprintf("signal:%d", sharedTS)
		for _, m := range []*db.Message{
			{
				MessageID: legacyID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "same body", TimestampMS: sharedTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: legacySrc,
			},
			{
				MessageID: canonicalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "same body", TimestampMS: sharedTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", sharedTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		// Case 2: Unverified signal:local at orderTS holds a SentAt=0 message while Desktop
		// export lists SentAt=orderTS BEFORE SentAt=0, ReceivedAt=orderTS -> SentAt=0 migrates first.
		orderLocalID, orderLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", orderTS, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: orderLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "recv only order", TimestampMS: orderTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: orderLocalSrc,
		}); err != nil {
			t.Fatalf("seed orderLocal: %v", err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: orderTS,
			}},
			Messages: []signalDesktopMessageRow{
				{ID: "desktop-shared-sent", ConversationID: "priv-peer", Type: "outgoing", Body: "same body", SentAt: sharedTS},
				{ID: "desktop-order-sent", ConversationID: "priv-peer", Type: "outgoing", Body: "verified sent order", SentAt: orderTS},
				{ID: "desktop-order-recv", ConversationID: "priv-peer", Type: "outgoing", Body: "recv only order", SentAt: 0, ReceivedAt: orderTS},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		if gotLegacy, _ := store.GetMessageByID(legacyID); gotLegacy == nil || gotLegacy.Body != "same body" {
			t.Fatalf("unverified same-body signal:local row folded/deleted: %+v", gotLegacy)
		}
		if gotOrderSent, _ := store.GetMessageByID(orderLocalID); gotOrderSent == nil || gotOrderSent.Body != "verified sent order" {
			t.Fatalf("verified sent row at orderTS = %+v, want verified sent order", gotOrderSent)
		}
		rows, _ := store.GetMessagesByConversation(convoID, 20)
		var sawMigratedRecv bool
		for _, r := range rows {
			if strings.HasPrefix(r.MessageID, "signal:received:") && r.Body == "recv only order" {
				sawMigratedRecv = true
			}
		}
		if !sawMigratedRecv {
			t.Fatalf("SentAt=0 row failed to migrate to signal:received: %+v", rows)
		}
	})

	t.Run("pre-upgrade literal [Photo] on media row is preserved across merge and fold", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const mergeTS = int64(1700000260001)
		const foldTS = int64(1700000260002)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: foldTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Seed pre-upgrade media rows (Body: "[Photo]", BodySynthesizedKnown = false).
		mergeID := fmt.Sprintf("signal:%d", mergeTS)
		foldCanonID := fmt.Sprintf("signal:%d", foldTS)
		for _, m := range []*db.Message{
			{
				MessageID: mergeID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: mergeTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:keep-1", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", mergeTS),
			},
			{
				MessageID: foldCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:keep-2", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", foldTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		// Verified local alias for foldTS carries non-placeholder caption "older local text",
		// while canonical has pre-upgrade unknown-provenance "[Photo]".
		foldLocalID, foldLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", foldTS, "", true)
		if _, _, err := store.ReconcileSignalDesktopMessage(&db.Message{
			MessageID: foldLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "older local text", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: foldLocalSrc,
		}, true, &db.SignalSyncState{
			SentAtVerified: true, BodySynthesized: false, BodySynthesizedKnown: true,
		}, func(existing, canonical *db.Message, existingState, canonicalState, state *db.SignalSyncState, hasMessage func(string) bool) (bool, string, *db.SignalSyncState) {
			return true, "", state
		}); err != nil {
			t.Fatalf("seed foldLocal: %v", err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: foldTS,
			}},
			Messages: []signalDesktopMessageRow{
				{ID: "desktop-merge-stale", ConversationID: "priv-peer", Type: "outgoing", Body: "older caption", SentAt: mergeTS},
				{ID: "desktop-fold-stale", ConversationID: "priv-peer", Type: "outgoing", Body: "older caption", SentAt: foldTS},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		gotMerge, _ := store.GetMessageByID(mergeID)
		if gotMerge == nil || gotMerge.Body != "[Photo]" {
			t.Fatalf("pre-upgrade [Photo] overwritten in merge = %+v, want [Photo]", gotMerge)
		}
		gotFold, _ := store.GetMessageByID(foldCanonID)
		if gotFold == nil || gotFold.Body != "[Photo]" {
			t.Fatalf("pre-upgrade [Photo] overwritten in fold = %+v, want [Photo]", gotFold)
		}
	})

	t.Run("zero-byte Desktop attachment does not overwrite missing signalatt reference", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000270000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		canonicalID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&db.Message{
			MessageID: canonicalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
			MediaID: "signalatt:remote-downloadable", MimeType: "image/jpeg",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed canonical: %v", err)
		}

		attRel := filepath.Join("ab", "zero-byte.jpg")
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-zero-byte", ConversationID: "priv-peer", Type: "outgoing",
				SentAt: ts, AttachmentPath: attRel, ContentType: "image/jpeg",
			}},
		})
		zeroFile := filepath.Join(supportDir, "attachments.noindex", attRel)
		if err := os.MkdirAll(filepath.Dir(zeroFile), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(zeroFile, nil, 0o600); err != nil {
			t.Fatalf("write zero-byte file: %v", err)
		}

		signalConfigDir := t.TempDir()
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, SignalConfigDir: signalConfigDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		got, _ := store.GetMessageByID(canonicalID)
		if got == nil || got.MediaID != "signalatt:remote-downloadable" {
			t.Fatalf("zero-byte Desktop attachment overwrote signalatt: got %+v", got)
		}
	})
}

func TestSignalDesktopRound5Regressions(t *testing.T) {
	t.Run("later Desktop caption edit updates pre-upgrade synthesized [Photo] while unedited snapshot preserves literal [Photo]", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const editedTS = int64(1700000430001)
		const literalTS = int64(1700000430002)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: literalTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		editedID := fmt.Sprintf("signal:%d", editedTS)
		literalID := fmt.Sprintf("signal:%d", literalTS)
		for _, m := range []*db.Message{
			{
				MessageID: editedID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: editedTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:pre-synth", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", editedTS),
			},
			{
				MessageID: literalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: literalTS, Status: "sent", IsFromMe: true,
				MediaID: "signalatt:pre-literal", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", literalTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: literalTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID:              "desktop-edited-caption",
					ConversationID:  "priv-peer",
					Type:            "outgoing",
					Body:            "caption added via edit",
					SentAt:          editedTS,
					EditHistoryJSON: fmt.Sprintf(`[{"body":"","timestamp":%d}]`, editedTS),
				},
				{
					ID:             "desktop-stale-literal",
					ConversationID: "priv-peer",
					Type:           "outgoing",
					Body:           "stale unedited caption",
					SentAt:         literalTS,
				},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		gotEdited, _ := store.GetMessageByID(editedID)
		if gotEdited == nil || gotEdited.Body != "caption added via edit" {
			t.Fatalf("pre-upgrade [Photo] with Desktop editHistory[\"\"]: got %+v, want updated caption", gotEdited)
		}
		gotLiteral, _ := store.GetMessageByID(literalID)
		if gotLiteral == nil || gotLiteral.Body != "[Photo]" {
			t.Fatalf("pre-upgrade literal [Photo] against unedited snapshot: got %+v, want [Photo] preserved", gotLiteral)
		}
	})

	t.Run("local winning edit in Desktop fold preserves canonical reaction tombstones and honors Unsupported Signal message provenance", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const foldTS = int64(1700000440001)
		const literalUnsupTS = int64(1700000440002)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: literalUnsupTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		localID, localSrc := signalDesktopMessageIDs(convoID, "+15550001111", foldTS, "", true)
		if _, _, err := store.ReconcileSignalDesktopMessage(&db.Message{
			MessageID: localID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "edited local", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: localSrc,
		}, true, &db.SignalSyncState{
			SentAtVerified: true, EditCount: 1, LiveEditedAtMS: foldTS + 2000, BodySynthesizedKnown: true,
		}, nil); err != nil {
			t.Fatalf("seed winning edited local: %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", foldTS)
		if err := store.UpsertMessage(&db.Message{
			MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "orig", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15551234567"]}]`,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", foldTS),
		}); err != nil {
			t.Fatalf("seed canonical: %v", err)
		}
		if err := store.UpdateSignalMessageReactions(canonID, "", "+15551234567", "", foldTS+500); err != nil {
			t.Fatalf("live remove reaction on canonical: %v", err)
		}

		unsupID := fmt.Sprintf("signal:%d", literalUnsupTS)
		if err := store.UpsertMessage(&db.Message{
			MessageID: unsupID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Unsupported Signal message]", TimestampMS: literalUnsupTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", literalUnsupTS),
		}); err != nil {
			t.Fatalf("seed explicit unsupported text: %v", err)
		}
		if err := store.SetSignalBodySynthesized(unsupID, false); err != nil {
			t.Fatalf("SetSignalBodySynthesized: %v", err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: literalUnsupTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-stale-react", ConversationID: "priv-peer", Type: "outgoing",
					Body: "orig", SentAt: foldTS, ReactionsJSON: fmt.Sprintf(`[{"emoji":"❤️","fromId":"+15551234567","timestamp":%d}]`, foldTS+100),
				},
				{
					ID: "desktop-stale-unsup", ConversationID: "priv-peer", Type: "outgoing",
					Body: "older text", SentAt: literalUnsupTS,
				},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		gotFolded, _ := store.GetMessageByID(canonID)
		if gotFolded == nil || gotFolded.Body != "edited local" || gotFolded.Reactions != "" {
			t.Fatalf("folded canonical lost edit or resurrected tombstone = %+v", gotFolded)
		}
		gotUnsup, _ := store.GetMessageByID(unsupID)
		if gotUnsup == nil || gotUnsup.Body != "[Unsupported Signal message]" {
			t.Fatalf("explicit literal [Unsupported Signal message] overwritten = %+v", gotUnsup)
		}
	})
}

func TestSignalDesktopRound7Regressions(t *testing.T) {
	t.Run("lagging Signal Desktop does not undo web-UI edit cycle A -> B -> A", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000640000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.RecordOutgoingMessage(&db.Message{
			MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "A", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("seed original A: %v", err)
		}

		// Step 1: Web-UI edit A -> B.
		if err := store.EditMessage(canonID, "B"); err != nil {
			t.Fatalf("EditMessage(B): %v", err)
		}
		// Step 2: Desktop syncs B (editHistory: [A]).
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-cycle", ConversationID: "priv-peer", Type: "outgoing",
				Body: "B", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"A","timestamp":%d}]`, ts-100),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(sync B) = %+v, %v", res, err)
		}

		// Step 3: Close Desktop, web-UI edits B -> A.
		if err := store.EditMessage(canonID, "A"); err != nil {
			t.Fatalf("EditMessage(A): %v", err)
		}
		// Step 4: Re-import stale Desktop snapshot B (editHistory: [A]); must keep A.
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(stale B) = %+v, %v", res, err)
		}

		got, _ := store.GetMessageByID(canonID)
		if got == nil || got.Body != "A" || !got.Edited {
			t.Fatalf("after web-UI edit cycle A -> B -> A and stale Desktop sync: got %+v, want body=A edited=true", got)
		}
	})

	t.Run("Desktop re-import folds pre-upgrade unverified captionless photo with matching attachment into canonical row while sparing unmatched collision", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const foldTS = int64(1700000650001)
		const keepTS = int64(1700000650002)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: keepTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		const relMatch = "r7/match.jpg"
		const relOther = "r7/other.jpg"
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: keepTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-match", ConversationID: "priv-peer", Type: "outgoing",
					Body: "", SentAt: foldTS, AttachmentPath: relMatch, ContentType: "image/jpeg",
				},
				{
					ID: "desktop-collision", ConversationID: "priv-peer", Type: "outgoing",
					Body: "", SentAt: keepTS, AttachmentPath: relOther, ContentType: "image/jpeg",
				},
			},
		})
		for _, rel := range []string{relMatch, relOther} {
			p := filepath.Join(supportDir, "attachments.noindex", rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatalf("mkdir attachment: %v", err)
			}
			if err := os.WriteFile(p, []byte("jpeg-bytes"), 0o600); err != nil {
				t.Fatalf("write attachment: %v", err)
			}
		}
		matchRef := encodeSignalDesktopLocalAttachment(filepath.Join(supportDir, "attachments.noindex", relMatch))

		// Seed unverified legacy captionless Desktop copy matching relMatch + canonical v2 row at foldTS.
		foldLocalID, foldLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", foldTS, "", true)
		foldCanonID := fmt.Sprintf("signal:%d", foldTS)
		// Also seed unverified collision row at keepTS with different attachment (must NOT be folded/deleted).
		keepLocalID, keepLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", keepTS, "", true)
		keepCanonID := fmt.Sprintf("signal:%d", keepTS)

		for _, m := range []*db.Message{
			{
				MessageID: foldLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
				MediaID: matchRef, MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: foldLocalSrc,
			},
			{
				MessageID: foldCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: foldTS, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:canon-match", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", foldTS),
			},
			{
				MessageID: keepLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: keepTS, Status: "sent", IsFromMe: true,
				MediaID: encodeSignalDesktopLocalAttachment("/tmp/unrelated-different-path.jpg"), MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: keepLocalSrc,
			},
			{
				MessageID: keepCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: keepTS, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:canon-keep", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", keepTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		if err := store.SetSignalBodySynthesized(foldCanonID, true); err != nil {
			t.Fatalf("SetSignalBodySynthesized(foldCanonID): %v", err)
		}

		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		if gone, _ := store.GetMessageByID(foldLocalID); gone != nil {
			t.Fatalf("pre-upgrade matching-attachment duplicate not folded: %+v", gone)
		}
		if keptCanon, _ := store.GetMessageByID(foldCanonID); keptCanon == nil || keptCanon.Body != "[Photo]" {
			t.Fatalf("folded canonical = %+v, want [Photo]", keptCanon)
		}
		if keptCollision, _ := store.GetMessageByID(keepLocalID); keptCollision == nil {
			t.Fatal("unverified unmatched-attachment signal:local row was unexpectedly deleted")
		}

		// Known synthesized provenance on foldCanonID must still survive so a later Desktop caption edit upgrades it.
		supportDirEdit := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: foldTS,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-match", ConversationID: "priv-peer", Type: "outgoing",
				Body: "beach sunset", SentAt: foldTS, AttachmentPath: relMatch, ContentType: "image/jpeg",
				EditHistoryJSON: fmt.Sprintf(`[{"body":"","timestamp":%d}]`, foldTS+100),
			}},
		})
		attEdit := filepath.Join(supportDirEdit, "attachments.noindex", relMatch)
		if err := os.MkdirAll(filepath.Dir(attEdit), 0o700); err != nil {
			t.Fatalf("mkdir attachment edit: %v", err)
		}
		if err := os.WriteFile(attEdit, []byte("jpeg-bytes"), 0o600); err != nil {
			t.Fatalf("write attachment edit: %v", err)
		}
		if res, err := (&SignalDesktop{
			SupportDir: supportDirEdit, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(caption edit) = %+v, %v", res, err)
		}
		afterEdit, _ := store.GetMessageByID(foldCanonID)
		if afterEdit == nil || afterEdit.Body != "beach sunset" {
			t.Fatalf("canonical caption after pre-upgrade fold + edit = %+v, want beach sunset", afterEdit)
		}
	})

	t.Run("keeps pre-upgrade edited row without sync state when Desktop lags", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000700000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		// Seed a pre-upgrade row that was edited A -> B -> A (edited=true) with no signal_sync_state row.
		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&db.Message{
			MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "A", TimestampMS: ts, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed pre-upgrade edited row: %v", err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-lagging-b", ConversationID: "priv-peer", Type: "outgoing",
				Body: "B", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"A","timestamp":%d}]`, ts-100),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		got, _ := store.GetMessageByID(canonID)
		if got == nil || got.Body != "A" || !got.Edited {
			t.Fatalf("pre-upgrade edited row after lagging Desktop import = %+v, want body=A edited=true", got)
		}
	})

	t.Run("folds pre-upgrade encrypted Desktop photo copy into canonical row", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000710000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		const relAtt = "enc/photo.jpg"
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-enc", ConversationID: "priv-peer", Type: "outgoing",
				Body: "", SentAt: ts, AttachmentPath: relAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
			}},
		})
		encFile := filepath.Join(supportDir, "attachments.noindex", relAtt)
		if err := os.MkdirAll(filepath.Dir(encFile), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(encFile, []byte("encrypted-bytes"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		localID, localSrc := signalDesktopMessageIDs(convoID, "+15550001111", ts, "", true)
		canonID := fmt.Sprintf("signal:%d", ts)
		for _, m := range []*db.Message{
			{
				MessageID: localID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
				MediaID: encodeSignalDesktopLocalAttachment(encFile), MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: localSrc,
			},
			{
				MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:canon-enc", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		if gone, _ := store.GetMessageByID(localID); gone != nil {
			t.Fatalf("encrypted pre-upgrade duplicate not folded: %+v", gone)
		}
		gotCanon, _ := store.GetMessageByID(canonID)
		if gotCanon == nil || gotCanon.MediaID != "v2blob:canon-enc" {
			t.Fatalf("canonical after encrypted fold = %+v, want MediaID=v2blob:canon-enc", gotCanon)
		}
	})

	t.Run("Desktop-imported incoming edit survives late original and equal-count rescan restores it", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "messages.db")
		store, err := db.New(dbPath)
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer func() {
			if store != nil {
				_ = store.Close()
			}
		}()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000720000)
		const ts2 = int64(1700000725000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts2, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Seed an older missing-edit placeholder B@ts2+500 before Desktop imports newer C@ts2+1000.
		oldPlaceholderID := "signal:missing-edit:late-inc-b"
		if err := store.UpdateSignalEditedMessageWithSynthesized(&db.Message{
			MessageID: oldPlaceholderID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
			Body: "B", TimestampMS: ts2, Status: "received", Edited: true,
			SourcePlatform: "signal", SourceID: "missing-edit:late-inc-b",
		}, ts2+500, false, true); err != nil {
			t.Fatalf("seed older placeholder B: %v", err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts2,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-inc-edit", ConversationID: "priv-peer", Type: "incoming",
					Source: "+15551234567", Body: "B", SentAt: ts,
					EditHistoryJSON: fmt.Sprintf(`[{"body":"A","timestamp":%d}]`, ts),
				},
				{
					ID: "desktop-inc-edit-c", ConversationID: "priv-peer", Type: "incoming",
					Source: "+15551234567", Body: "C longer edit", SentAt: ts2,
					EditHistoryJSON: fmt.Sprintf(`[{"body":"C longer edit","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, ts2+1000, ts2, ts2+500),
				},
			},
		})
		imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(initial) = %+v, %v", res, err)
		}

		incID, incSrc := signalDesktopMessageIDs(convoID, "+15551234567", ts, "", false)
		incID2, incSrc2 := signalDesktopMessageIDs(convoID, "+15551234567", ts2, "", false)
		// Late original A arrives via bridge; must NOT overwrite Desktop-imported B.
		if err := store.UpsertSignalIncomingMessage(&db.Message{
			MessageID: incID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
			Body: "A", TimestampMS: ts, Status: "received", SourcePlatform: "signal", SourceID: incSrc,
		}, false, ""); err != nil {
			t.Fatalf("UpsertSignalIncomingMessage(late A): %v", err)
		}
		got, _ := store.GetMessageByID(incID)
		if got == nil || got.Body != "B" || !got.Edited {
			t.Fatalf("after late original A = %+v, want body=B edited=true", got)
		}
		// Late original A2 merged with older placeholder B@ts2+500 must NOT overwrite Desktop-imported C@ts2+1000.
		if err := store.UpsertSignalIncomingMessage(&db.Message{
			MessageID: incID2, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
			Body: "B", TimestampMS: ts2, Status: "received", Edited: true, SourcePlatform: "signal", SourceID: incSrc2,
		}, false, oldPlaceholderID); err != nil {
			t.Fatalf("UpsertSignalIncomingMessage(late A2 with older placeholder): %v", err)
		}
		got2, _ := store.GetMessageByID(incID2)
		if got2 == nil || got2.Body != "C longer edit" || !got2.Edited {
			t.Fatalf("after late original A2 with older placeholder = %+v, want body=C longer edit edited=true", got2)
		}

		// Force the stored row back to unedited A at equal edit_count=1 so rescan must actually repair it.
		if err := store.Close(); err != nil {
			t.Fatalf("Close before raw overwrite: %v", err)
		}
		store = nil
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		if _, err := rawDB.Exec(`UPDATE messages SET body = 'A', edited = 0 WHERE message_id = ?`, incID); err != nil {
			_ = rawDB.Close()
			t.Fatalf("raw overwrite with A: %v", err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close rawDB: %v", err)
		}
		store, err = db.New(dbPath)
		if err != nil {
			t.Fatalf("reopen db.New: %v", err)
		}
		beforeRescan, _ := store.GetMessageByID(incID)
		if beforeRescan == nil || beforeRescan.Body != "A" || beforeRescan.Edited {
			t.Fatalf("before equal-count rescan = %+v, want unedited A", beforeRescan)
		}
		if res, err := imp.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(rescan) = %+v, %v", res, err)
		}
		restored, _ := store.GetMessageByID(incID)
		if restored == nil || restored.Body != "B" || !restored.Edited {
			t.Fatalf("after equal-count rescan = %+v, want body=B restored", restored)
		}
	})

	t.Run("Desktop-only edit C advances after web-UI edit B and intermediate Desktop import", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000730000)
		const tsB = ts + 500
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.RecordOutgoingMessage(&db.Message{
			MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "A", TimestampMS: ts, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}, ""); err != nil {
			t.Fatalf("seed A: %v", err)
		}

		// Desktop imports B first (between send and web-UI EditMessage), then web-UI EditMessage runs with Signal's tsB.
		supportDirB := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-b", ConversationID: "priv-peer", Type: "outgoing",
				Body: "B", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"A","timestamp":%d}]`, ts),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDirB, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(B) = %+v, %v", res, err)
		}
		if err := store.EditMessageWithTimestamp(canonID, "B", tsB); err != nil {
			t.Fatalf("EditMessageWithTimestamp(B): %v", err)
		}

		// Now Desktop edits B -> C (bridge misses C); Desktop has 2 history entries [A@ts, B@tsB].
		supportDirC := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-c", ConversationID: "priv-peer", Type: "outgoing",
				Body: "C", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, ts, tsB),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDirC, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(C) = %+v, %v", res, err)
		}
		got, _ := store.GetMessageByID(canonID)
		if got == nil || got.Body != "C" || !got.Edited {
			t.Fatalf("after Desktop-only C = %+v, want body=C edited=true", got)
		}
	})

	t.Run("pre-upgrade edit cycle survives progressive lagging Desktop snapshots until timestamped edit", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000740000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		// Pre-upgrade row edited X -> A -> B -> A on main (Edited=true, no signal_sync_state).
		canonID := fmt.Sprintf("signal:%d", ts)
		if err := store.UpsertMessage(&db.Message{
			MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "A", TimestampMS: ts, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
		}); err != nil {
			t.Fatalf("seed pre-upgrade A: %v", err)
		}

		// Lagging snapshot 1: Desktop only saw X -> A.
		supportDirA := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-snap-a", ConversationID: "priv-peer", Type: "outgoing",
				Body: "A", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"X","timestamp":%d}]`, ts),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDirA, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(snap A) = %+v, %v", res, err)
		}

		// Lagging snapshot 2: Desktop advances to intermediate B (X -> A -> B). Must STILL keep A!
		supportDirB := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-snap-b", ConversationID: "priv-peer", Type: "outgoing",
				Body: "B", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"X","timestamp":%d},{"body":"A","timestamp":%d}]`, ts, ts+200),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDirB, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(snap B) = %+v, %v", res, err)
		}
		gotAfterLag, _ := store.GetMessageByID(canonID)
		if gotAfterLag == nil || gotAfterLag.Body != "A" || !gotAfterLag.Edited {
			t.Fatalf("after progressive lagging snapshots A then B = %+v, want A preserved", gotAfterLag)
		}

		// Once a real timestamped edit C arrives, subsequent Desktop edit C -> D advances.
		const tsC = ts + 1000
		if err := store.EditMessageWithTimestamp(canonID, "C", tsC); err != nil {
			t.Fatalf("EditMessageWithTimestamp(C): %v", err)
		}
		supportDirD := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-snap-d", ConversationID: "priv-peer", Type: "outgoing",
				Body: "D", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"X","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d},{"body":"C","timestamp":%d}]`, ts, ts+200, ts+400, tsC),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDirD, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(snap D) = %+v, %v", res, err)
		}
		gotD, _ := store.GetMessageByID(canonID)
		if gotD == nil || gotD.Body != "D" {
			t.Fatalf("after timestamped edit C then Desktop D = %+v, want D", gotD)
		}
	})

	t.Run("Desktop import of C blocks WAL replay of B and v2 switch-back blocks lagging D", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000750000)
		const tsB = ts + 500
		const tsC = ts + 750
		const tsC1 = ts + 1000
		const tsC2 = ts + 2000
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Desktop imports incoming C (editHistory lists current C@tsC first, then A@ts, B@tsB) before WAL replays B.
		supportDirC := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-inc-c", ConversationID: "priv-peer", Type: "incoming",
				Source: "+15551234567", Body: "C", SentAt: ts,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"C","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, tsC, ts, tsB),
			}},
		})
		impC := &SignalDesktop{SupportDir: supportDirC, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if res, err := impC.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(C) = %+v, %v", res, err)
		}
		incID, _ := signalDesktopMessageIDs(convoID, "+15551234567", ts, "", false)
		if _, err := store.ApplySignalEdit(db.SignalEditParams{
			ConversationID: convoID, TargetTimestamp: ts, TargetAuthor: "+15551234567",
			Body: "B", EditedAtMS: tsB, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(WAL replay B): %v", err)
		}
		if res, err := impC.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(re-import C) = %+v, %v", res, err)
		}
		gotInc, _ := store.GetMessageByID(incID)
		if gotInc == nil || gotInc.Body != "C" || !gotInc.Edited {
			t.Fatalf("incoming C after WAL replay B = %+v, want C preserved", gotInc)
		}

		// v2-primary edit B -> C -> D -> C switched back via timestamped projection blocks lagging Desktop D.
		outTS := ts + 10000
		canonOutID := fmt.Sprintf("signal:%d", outTS)
		if err := store.RecordOutgoingMessageWithEditTimestamp(&db.Message{
			MessageID: canonOutID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "B", TimestampMS: outTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", outTS),
		}, "", 0); err != nil {
			t.Fatalf("seed B: %v", err)
		}
		if err := store.RecordOutgoingMessageWithEditTimestamp(&db.Message{
			MessageID: canonOutID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "C", TimestampMS: outTS, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", outTS),
		}, "", tsC2); err != nil {
			t.Fatalf("project v2 edit C: %v", err)
		}
		supportDirLagD := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: outTS,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-lag-d", ConversationID: "priv-peer", Type: "outgoing",
				Body: "D", SentAt: outTS,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"B","timestamp":%d},{"body":"C","timestamp":%d}]`, outTS, tsC1),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDirLagD, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(lagging D) = %+v, %v", res, err)
		}
		gotOut, _ := store.GetMessageByID(canonOutID)
		if gotOut == nil || gotOut.Body != "C" || !gotOut.Edited {
			t.Fatalf("after v2 switch-back + lagging Desktop D = %+v, want C preserved", gotOut)
		}
	})

	t.Run("folds pre-upgrade encrypted Desktop copy that originally had empty MediaID", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000760000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		const relAtt = "enc/later-saved.jpg"
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-enc-empty-ref", ConversationID: "priv-peer", Type: "outgoing",
				Body: "", SentAt: ts, AttachmentPath: relAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
			}},
		})
		encFile := filepath.Join(supportDir, "attachments.noindex", relAtt)
		if err := os.MkdirAll(filepath.Dir(encFile), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(encFile, []byte("encrypted-bytes"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		// Old main copy had empty MediaID because file was missing at earlier import time.
		localID, localSrc := signalDesktopMessageIDs(convoID, "+15550001111", ts, "", true)
		canonID := fmt.Sprintf("signal:%d", ts)
		for _, m := range []*db.Message{
			{
				MessageID: localID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
				MediaID: "", MimeType: "",
				SourcePlatform: "signal", SourceID: localSrc,
			},
			{
				MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:canon-enc-empty", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		if gone, _ := store.GetMessageByID(localID); gone != nil {
			t.Fatalf("empty-ref encrypted duplicate was not folded: %+v", gone)
		}
		gotCanon, _ := store.GetMessageByID(canonID)
		if gotCanon == nil || gotCanon.MediaID != "v2blob:canon-enc-empty" || gotCanon.Body != "[Photo]" {
			t.Fatalf("canonical after empty-ref encrypted fold = %+v", gotCanon)
		}
	})

	t.Run("does not fold unrelated pre-upgrade text A into captionless encrypted photo B", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000770000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		const relAtt = "enc/captionless.jpg"
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-photo-b", ConversationID: "priv-peer", Type: "outgoing",
				SentAt: ts, AttachmentPath: relAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
			}},
		})

		// Pre-upgrade unverified text A collided on timestamp T, while photo B already has signal:T.
		localTextAID, localTextASrc := signalDesktopMessageIDs(convoID, "+15550001111", ts, "", true)
		canonPhotoBID := fmt.Sprintf("signal:%d", ts)
		for _, m := range []*db.Message{
			{
				MessageID: localTextAID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "text A", TimestampMS: ts, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: localTextASrc,
			},
			{
				MessageID: canonPhotoBID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: ts, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:photo-b", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", ts),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		keptA, _ := store.GetMessageByID(localTextAID)
		if keptA == nil || keptA.Body != "text A" {
			t.Fatalf("unrelated text A deleted or altered = %+v, want preserved", keptA)
		}
		keptB, _ := store.GetMessageByID(canonPhotoBID)
		if keptB == nil || keptB.Body != "[Photo]" {
			t.Fatalf("captionless photo B overwritten = %+v, want [Photo]", keptB)
		}
	})

	t.Run("pre-upgrade empty-ref alias matching only older Desktop editHistory stays distinct when canonical exists", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const tsKeepCanon = int64(1700000775000)
		const tsKeepCanonPreUpgrade = int64(1700000775500)
		const tsNoCanon = int64(1700000776000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: tsNoCanon, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		const relAtt = "enc/hist-caption.jpg"
		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: tsNoCanon,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-enc-hist-canon", ConversationID: "priv-peer", Type: "outgoing",
					Body: "new caption", SentAt: tsKeepCanon, AttachmentPath: relAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"old caption","timestamp":%d}]`, tsKeepCanon),
				},
				{
					ID: "desktop-enc-hist-canon-preupgrade", ConversationID: "priv-peer", Type: "outgoing",
					Body: "new caption", SentAt: tsKeepCanonPreUpgrade, AttachmentPath: relAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"old caption","timestamp":%d}]`, tsKeepCanonPreUpgrade),
				},
				{
					ID: "desktop-enc-hist-nocanon", ConversationID: "priv-peer", Type: "outgoing",
					Body: "new caption", SentAt: tsNoCanon, AttachmentPath: relAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"old caption","timestamp":%d}]`, tsNoCanon),
				},
			},
		})

		localKeepID, localKeepSrc := signalDesktopMessageIDs(convoID, "+15550001111", tsKeepCanon, "", true)
		canonID := fmt.Sprintf("signal:%d", tsKeepCanon)
		localKeepPreID, localKeepPreSrc := signalDesktopMessageIDs(convoID, "+15550001111", tsKeepCanonPreUpgrade, "", true)
		canonPreID := fmt.Sprintf("signal:%d", tsKeepCanonPreUpgrade)
		localUpdateID, localUpdateSrc := signalDesktopMessageIDs(convoID, "+15550001111", tsNoCanon, "", true)
		for _, m := range []*db.Message{
			{
				MessageID: localKeepID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "old caption", TimestampMS: tsKeepCanon, Status: "sent", IsFromMe: true, Edited: true,
				MediaID: "", MimeType: "",
				SourcePlatform: "signal", SourceID: localKeepSrc,
			},
			{
				MessageID: canonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "new caption", TimestampMS: tsKeepCanon, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:canon-hist", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsKeepCanon),
			},
			{
				MessageID: localKeepPreID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "old caption", TimestampMS: tsKeepCanonPreUpgrade, Status: "sent", IsFromMe: true, Edited: false,
				MediaID: "", MimeType: "",
				SourcePlatform: "signal", SourceID: localKeepPreSrc,
			},
			{
				MessageID: canonPreID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "new caption", TimestampMS: tsKeepCanonPreUpgrade, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:canon-hist-pre", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsKeepCanonPreUpgrade),
			},
			{
				MessageID: localUpdateID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "old caption", TimestampMS: tsNoCanon, Status: "sent", IsFromMe: true,
				MediaID: "", MimeType: "",
				SourcePlatform: "signal", SourceID: localUpdateSrc,
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}

		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}
		if keptAlias, _ := store.GetMessageByID(localKeepID); keptAlias == nil || keptAlias.Body != "old caption" {
			t.Fatalf("edited alias matching only older Desktop revision was deleted or altered: %+v", keptAlias)
		}
		if keptPreAlias, _ := store.GetMessageByID(localKeepPreID); keptPreAlias == nil || keptPreAlias.Body != "old caption" {
			t.Fatalf("pre-upgrade alias matching only older Desktop revision was deleted or altered: %+v", keptPreAlias)
		}
		gotCanon, _ := store.GetMessageByID(canonID)
		if gotCanon == nil || gotCanon.Body != "new caption" || gotCanon.MediaID != "v2blob:canon-hist" {
			t.Fatalf("canonical after older-revision collision = %+v", gotCanon)
		}
		gotCanonPre, _ := store.GetMessageByID(canonPreID)
		if gotCanonPre == nil || gotCanonPre.Body != "new caption" || gotCanonPre.MediaID != "v2blob:canon-hist-pre" {
			t.Fatalf("canonical after pre-upgrade older-revision collision = %+v", gotCanonPre)
		}
		msgs, err := store.GetMessagesByConversation(convoID, 20)
		if err != nil {
			t.Fatalf("GetMessagesByConversation: %v", err)
		}
		if len(msgs) != 5 {
			t.Fatalf("got %d messages, want 5 (2 kept+canon pairs + 1 updated no-canon row): %+v", len(msgs), msgs)
		}
		if updatedLocal, _ := store.GetMessageByID(localUpdateID); updatedLocal == nil || updatedLocal.Body != "new caption" {
			t.Fatalf("unedited pre-upgrade local row without canonical = %+v, want new caption", updatedLocal)
		}
	})

	t.Run("Desktop editHistory including current edit lets live copy fill encrypted photo and accepts later live C over delayed B", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const ts = int64(1700000780000)
		const tsB = ts + 500
		const tsC = ts + 1000
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: ts, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// 1) Encrypted Desktop photo whose editHistory includes current edit B@tsB.
		supportPhoto := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-enc-edit", ConversationID: "priv-peer", Type: "incoming",
				Source: "+15551234567", Body: "B", SentAt: ts,
				AttachmentPath: "enc/photo.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
				EditHistoryJSON: fmt.Sprintf(`[{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, ts, tsB),
			}},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportPhoto, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(enc photo) = %+v, %v", res, err)
		}
		if _, err := store.ApplySignalEdit(db.SignalEditParams{
			ConversationID: convoID, TargetTimestamp: ts, TargetAuthor: "+15551234567",
			Body: "B", MediaID: "signalatt:live-photo", MimeType: "image/jpeg", ReplyToID: "signal:q-live",
			EditedAtMS: tsB, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(equal tsB): %v", err)
		}
		photoID, _ := signalDesktopMessageIDs(convoID, "+15551234567", ts, "", false)
		gotPhoto, _ := store.GetMessageByID(photoID)
		if gotPhoto == nil || gotPhoto.MediaID != "signalatt:live-photo" || gotPhoto.MimeType != "image/jpeg" || gotPhoto.ReplyToID != "signal:q-live" {
			t.Fatalf("encrypted photo missing live metadata after equal-ts ApplySignalEdit = %+v", gotPhoto)
		}
		stPhoto, err := store.GetSignalSyncState(photoID)
		if err != nil || stPhoto.EditCount != 2 {
			t.Fatalf("photo sync state = (%+v, %v), want EditCount=2", stPhoto, err)
		}

		// 2) Out-of-order: Desktop applied C@tsC before delayed B@tsB (current Body=B, editHistory has C@tsC and B@tsB).
		const ts2 = ts + 20000
		const ts2B = ts2 + 500
		const ts2C = ts2 + 1000
		supportOOO := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: ts2,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-ooo-b", ConversationID: "priv-peer", Type: "incoming",
				Source: "+15551234567", Body: "B", SentAt: ts2,
				EditHistoryJSON: fmt.Sprintf(`[{"body":"B","timestamp":%d},{"body":"A","timestamp":%d},{"body":"C","timestamp":%d}]`, ts2B, ts2, ts2C),
			}},
		})
		impOOO := &SignalDesktop{SupportDir: supportOOO, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1}
		if res, err := impOOO.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(OOO B) = %+v, %v", res, err)
		}
		if _, err := store.ApplySignalEdit(db.SignalEditParams{
			ConversationID: convoID, TargetTimestamp: ts2, TargetAuthor: "+15551234567",
			Body: "C", EditedAtMS: ts2C, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(live C): %v", err)
		}
		// Re-importing the same delayed Desktop B snapshot must not clobber live C.
		if res, err := impOOO.ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(rescan OOO B) = %+v, %v", res, err)
		}
		oooID, _ := signalDesktopMessageIDs(convoID, "+15551234567", ts2, "", false)
		gotOOO, _ := store.GetMessageByID(oooID)
		if gotOOO == nil || gotOOO.Body != "C" || !gotOOO.Edited {
			t.Fatalf("after Desktop delayed B + live C = %+v, want C", gotOOO)
		}
	})

	t.Run("pre-upgrade empty-ref [Photo] gets first caption without duplicating, and edited alias or mismatched audio stays distinct", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const photoTS = int64(1700000810000)
		const pathlessPhotoTS = int64(1700000815000)
		const collideTS = int64(1700000820000)
		const audioCollideTS = int64(1700000825000)
		const audioTranscriptTS = int64(1700000830000)
		const editedNoRefTS = int64(1700000835000)
		const editedNoRefPathlessTS = int64(1700000837000)
		const editedSignalAttTS = int64(1700000840000)
		const editedPathlessTS = int64(1700000845000)
		const pathlessCaptionCollideTS = int64(1700000850000)
		const captionRemovalCanonTS = int64(1700000855000)
		const captionRemovalNoCanonTS = int64(1700000860000)
		const editedHistoryTimeTS = int64(1700000865000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: editedHistoryTimeTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// 1) Pre-upgrade captionless [Photo] stored at signal:local: without MediaID.
		photoLocalID, photoLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", photoTS, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: photoLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: photoTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: photoLocalSrc,
		}); err != nil {
			t.Fatalf("seed photoLocalID: %v", err)
		}

		// 1b) Pre-upgrade captionless [Photo] stored without MediaID where Desktop exports ContentType only (no AttachmentPath).
		pathlessPhotoID, pathlessPhotoSrc := signalDesktopMessageIDs(convoID, "+15550001111", pathlessPhotoTS, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: pathlessPhotoID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "[Photo]", TimestampMS: pathlessPhotoTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: pathlessPhotoSrc,
		}); err != nil {
			t.Fatalf("seed pathlessPhotoID: %v", err)
		}

		// 2) Pre-upgrade edited text A carrying received time == collideTS, colliding with unedited photo B sent at collideTS with caption == A.Body.
		collideLocalID, collideLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", collideTS, "", true)
		if err := store.UpsertMessage(&db.Message{
			MessageID: collideLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "shared caption", TimestampMS: collideTS, Status: "sent", IsFromMe: true, Edited: true,
			SourcePlatform: "signal", SourceID: collideLocalSrc,
		}); err != nil {
			t.Fatalf("seed collideLocalID: %v", err)
		}

		// 3) Pre-upgrade [Audio] with transcript colliding with canonical photo receiving its first caption.
		audioLocalID, audioLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", audioCollideTS, "", true)
		photoCanonID := fmt.Sprintf("signal:%d", audioCollideTS)
		model := "whisper-tiny"
		for _, m := range []*db.Message{
			{
				MessageID: audioLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Audio]", TimestampMS: audioCollideTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: audioLocalSrc,
			},
			{
				MessageID: photoCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: audioCollideTS, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:photo-collide", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", audioCollideTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed audio/photo collision %s: %v", m.MessageID, err)
			}
		}
		if err := store.SetMessageTranscript(audioLocalID, "audio A transcript", &model); err != nil {
			t.Fatalf("SetMessageTranscript(audioLocal): %v", err)
		}
		if err := store.SetMessageTranscript(photoCanonID, "photo B transcript", &model); err != nil {
			t.Fatalf("SetMessageTranscript(photoCanon): %v", err)
		}

		// 4) Pre-upgrade [Audio] with transcript A colliding with distinct canonical [Audio] holding transcript B.
		audio2LocalID, audio2LocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", audioTranscriptTS, "", true)
		audio2CanonID := fmt.Sprintf("signal:%d", audioTranscriptTS)
		for _, m := range []*db.Message{
			{
				MessageID: audio2LocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Audio]", TimestampMS: audioTranscriptTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: audio2LocalSrc,
			},
			{
				MessageID: audio2CanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Audio]", TimestampMS: audioTranscriptTS, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:audio-collide", MimeType: "audio/ogg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", audioTranscriptTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed audio2 collision %s: %v", m.MessageID, err)
			}
		}
		if err := store.SetMessageTranscript(audio2LocalID, "voice note A", &model); err != nil {
			t.Fatalf("SetMessageTranscript(audio2Local): %v", err)
		}
		if err := store.SetMessageTranscript(audio2CanonID, "voice note B", &model); err != nil {
			t.Fatalf("SetMessageTranscript(audio2Canon): %v", err)
		}

		// 5) Pre-upgrade photo aliases with live edit B (with and without signalatt: ref, with and without path) before missed edit C.
		editedNoRefID, editedNoRefSrc := signalDesktopMessageIDs(convoID, "+15550001111", editedNoRefTS, "", true)
		editedNoRefPathlessID, editedNoRefPathlessSrc := signalDesktopMessageIDs(convoID, "+15550001111", editedNoRefPathlessTS, "", true)
		editedAttID, editedAttSrc := signalDesktopMessageIDs(convoID, "+15550001111", editedSignalAttTS, "", true)
		editedPathlessID, editedPathlessSrc := signalDesktopMessageIDs(convoID, "+15550001111", editedPathlessTS, "", true)
		for _, m := range []*db.Message{
			{
				MessageID: editedNoRefID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "A", TimestampMS: editedNoRefTS, Status: "sent", IsFromMe: true,
				Reactions:      `[{"emoji":"❤️","count":2,"actors":["+15551234567"]}]`,
				SourcePlatform: "signal", SourceID: editedNoRefSrc,
			},
			{
				MessageID: editedNoRefPathlessID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "A", TimestampMS: editedNoRefPathlessTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: editedNoRefPathlessSrc,
			},
			{
				MessageID: editedAttID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "A", TimestampMS: editedSignalAttTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: editedAttSrc,
			},
			{
				MessageID: editedPathlessID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "A", TimestampMS: editedPathlessTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: editedPathlessSrc,
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed edited alias %s: %v", m.MessageID, err)
			}
		}
		for _, p := range []db.SignalEditParams{
			{
				ConversationID: convoID, TargetTimestamp: editedNoRefTS, TargetAuthor: "+15550001111",
				Body: "B", EditedAtMS: editedNoRefTS + 500, WindowMS: 1000,
				AddressesMatch: func(a, b string) bool { return a == b },
			},
			{
				ConversationID: convoID, TargetTimestamp: editedNoRefPathlessTS, TargetAuthor: "+15550001111",
				Body: "B", EditedAtMS: editedNoRefPathlessTS + 500, WindowMS: 1000,
				AddressesMatch: func(a, b string) bool { return a == b },
			},
			{
				ConversationID: convoID, TargetTimestamp: editedSignalAttTS, TargetAuthor: "+15550001111",
				Body: "B", MediaID: "signalatt:live-b", MimeType: "image/jpeg", EditedAtMS: editedSignalAttTS + 500, WindowMS: 1000,
				AddressesMatch: func(a, b string) bool { return a == b },
			},
			{
				ConversationID: convoID, TargetTimestamp: editedPathlessTS, TargetAuthor: "+15550001111",
				Body: "B", MediaID: "signalatt:live-pathless-b", MimeType: "image/jpeg", EditedAtMS: editedPathlessTS + 500, WindowMS: 1000,
				AddressesMatch: func(a, b string) bool { return a == b },
			},
		} {
			if _, err := store.ApplySignalEdit(p); err != nil {
				t.Fatalf("ApplySignalEdit(%d): %v", p.TargetTimestamp, err)
			}
		}

		// 6) Pre-upgrade text A ("vacation", no sent time) colliding with canonical photo B ("vacation", pathless image/jpeg).
		vacTextID, vacTextSrc := signalDesktopMessageIDs(convoID, "+15550001111", pathlessCaptionCollideTS, "", true)
		vacCanonID := fmt.Sprintf("signal:%d", pathlessCaptionCollideTS)
		for _, m := range []*db.Message{
			{
				MessageID: vacTextID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "vacation", TimestampMS: pathlessCaptionCollideTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: vacTextSrc,
			},
			{
				MessageID: vacCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "vacation", TimestampMS: pathlessCaptionCollideTS, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:vac-photo", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", pathlessCaptionCollideTS),
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed pathless caption collision %s: %v", m.MessageID, err)
			}
		}

		// 7) Pre-upgrade [Photo] A colliding with canonical photo B whose caption was later removed.
		capRemLocalID, capRemLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", captionRemovalCanonTS, "", true)
		capRemCanonID := fmt.Sprintf("signal:%d", captionRemovalCanonTS)
		// 8) Pre-upgrade [Photo] A without canonical row when Desktop removed caption (in-place update preserved).
		capRemNoCanonID, capRemNoCanonSrc := signalDesktopMessageIDs(convoID, "+15550001111", captionRemovalNoCanonTS, "", true)
		// 9) Unrelated text A edited to "vacation" at T+5s vs distinct photo B (no canonical) with "vacation" at T+10s -> "beach".
		histTimeTextID, histTimeTextSrc := signalDesktopMessageIDs(convoID, "+15550001111", editedHistoryTimeTS, "", true)
		for _, m := range []*db.Message{
			{
				MessageID: capRemLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: captionRemovalCanonTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: capRemLocalSrc,
			},
			{
				MessageID: capRemCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: captionRemovalCanonTS, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:cap-rem", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", captionRemovalCanonTS),
			},
			{
				MessageID: capRemNoCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: captionRemovalNoCanonTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: capRemNoCanonSrc,
			},
			{
				MessageID: histTimeTextID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "initial text", TimestampMS: editedHistoryTimeTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: histTimeTextSrc,
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		if _, err := store.ApplySignalEdit(db.SignalEditParams{
			ConversationID: convoID, TargetTimestamp: editedHistoryTimeTS, TargetAuthor: "+15550001111",
			Body: "vacation", EditedAtMS: editedHistoryTimeTS + 5000, WindowMS: 1000,
			AddressesMatch: func(a, b string) bool { return a == b },
		}); err != nil {
			t.Fatalf("ApplySignalEdit(histTimeText): %v", err)
		}

		supportDir := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: editedHistoryTimeTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-photo-first-caption", ConversationID: "priv-peer", Type: "outgoing",
					Body: "vacation", SentAt: photoTS,
					AttachmentPath: "enc/vacation.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"vacation","timestamp":%d},{"body":"","timestamp":%d}]`, photoTS+500, photoTS),
				},
				{
					ID: "desktop-pathless-photo-first-caption", ConversationID: "priv-peer", Type: "outgoing",
					Body: "pathless vacation", SentAt: pathlessPhotoTS,
					ContentType:     "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"pathless vacation","timestamp":%d},{"body":"","timestamp":%d}]`, pathlessPhotoTS+500, pathlessPhotoTS),
				},
				{
					ID: "desktop-collide-photo", ConversationID: "priv-peer", Type: "outgoing",
					Body: "shared caption", SentAt: collideTS,
					AttachmentPath: "enc/collide.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
				},
				{
					ID: "desktop-photo-audio-collide", ConversationID: "priv-peer", Type: "outgoing",
					Body: "sunset caption", SentAt: audioCollideTS,
					AttachmentPath: "enc/sunset.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"sunset caption","timestamp":%d},{"body":"","timestamp":%d}]`, audioCollideTS+500, audioCollideTS),
				},
				{
					ID: "desktop-audio-transcript-collide", ConversationID: "priv-peer", Type: "outgoing",
					Body: "memo caption", SentAt: audioTranscriptTS,
					AttachmentPath: "enc/memo.ogg", AttachmentEncrypted: true, ContentType: "audio/ogg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"memo caption","timestamp":%d},{"body":"","timestamp":%d}]`, audioTranscriptTS+500, audioTranscriptTS),
				},
				{
					ID: "desktop-edited-noref-c", ConversationID: "priv-peer", Type: "outgoing",
					Body: "C", SentAt: editedNoRefTS,
					AttachmentPath: "enc/edited-noref.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"C","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, editedNoRefTS+1000, editedNoRefTS, editedNoRefTS+500),
				},
				{
					ID: "desktop-edited-noref-pathless-c", ConversationID: "priv-peer", Type: "outgoing",
					Body: "C", SentAt: editedNoRefPathlessTS,
					ContentType:     "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"C","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, editedNoRefPathlessTS+1000, editedNoRefPathlessTS, editedNoRefPathlessTS+500),
				},
				{
					ID: "desktop-edited-att-c", ConversationID: "priv-peer", Type: "outgoing",
					Body: "C", SentAt: editedSignalAttTS,
					AttachmentPath: "enc/edited-att.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"C","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, editedSignalAttTS+1000, editedSignalAttTS, editedSignalAttTS+500),
				},
				{
					ID: "desktop-edited-pathless-c", ConversationID: "priv-peer", Type: "outgoing",
					Body: "C", SentAt: editedPathlessTS,
					ContentType:     "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"C","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, editedPathlessTS+1000, editedPathlessTS, editedPathlessTS+500),
				},
				{
					ID: "desktop-pathless-caption-collide", ConversationID: "priv-peer", Type: "outgoing",
					Body: "vacation", SentAt: pathlessCaptionCollideTS,
					ContentType: "image/jpeg",
				},
				{
					ID: "desktop-caption-removed-canon", ConversationID: "priv-peer", Type: "outgoing",
					Body: "", SentAt: captionRemovalCanonTS,
					AttachmentPath: "enc/cap-rem.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"","timestamp":%d},{"body":"old caption","timestamp":%d}]`, captionRemovalCanonTS+500, captionRemovalCanonTS),
				},
				{
					ID: "desktop-caption-removed-nocanon", ConversationID: "priv-peer", Type: "outgoing",
					Body: "", SentAt: captionRemovalNoCanonTS,
					AttachmentPath: "enc/cap-rem-nocanon.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"","timestamp":%d},{"body":"old caption","timestamp":%d}]`, captionRemovalNoCanonTS+500, captionRemovalNoCanonTS),
				},
				{
					ID: "desktop-history-time-mismatch", ConversationID: "priv-peer", Type: "outgoing",
					Body: "beach", SentAt: editedHistoryTimeTS,
					ContentType:     "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"beach","timestamp":%d},{"body":"vacation","timestamp":%d}]`, editedHistoryTimeTS+20000, editedHistoryTimeTS+10000),
				},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDir, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB = %+v, %v", res, err)
		}

		msgs, err := store.GetMessagesByConversation(convoID, 30)
		if err != nil {
			t.Fatalf("GetMessagesByConversation: %v", err)
		}
		// Expect 19 messages total:
		// 1 (photoLocalID) + 1 (pathlessPhotoID) + 2 (collideLocalID + photo) + 2 (audioLocalID + photoCanonID) +
		// 2 (audio2LocalID + audio2CanonID) + 4 (editedNoRefID + editedNoRefPathlessID + editedAttID + editedPathlessID) +
		// 2 (vacTextID + vacCanonID) + 2 (capRemLocalID + capRemCanonID) + 1 (capRemNoCanonID) +
		// 2 (histTimeTextID + verified beach photo).
		if len(msgs) != 19 {
			t.Fatalf("got %d messages, want 19 (%+v)", len(msgs), msgs)
		}
		gotPhoto, _ := store.GetMessageByID(photoLocalID)
		if gotPhoto == nil || gotPhoto.Body != "vacation" || !gotPhoto.Edited {
			t.Fatalf("updated captionless photo = %+v, want Body=vacation Edited=true", gotPhoto)
		}
		gotPathless, _ := store.GetMessageByID(pathlessPhotoID)
		if gotPathless == nil || gotPathless.Body != "pathless vacation" || !gotPathless.Edited {
			t.Fatalf("updated pathless captionless photo = %+v, want Body=pathless vacation Edited=true", gotPathless)
		}
		gotEditedAlias, _ := store.GetMessageByID(collideLocalID)
		if gotEditedAlias == nil || gotEditedAlias.Body != "shared caption" || !gotEditedAlias.Edited {
			t.Fatalf("edited colliding alias = %+v, want preserved", gotEditedAlias)
		}
		gotAudio, _ := store.GetMessageByID(audioLocalID)
		if gotAudio == nil || gotAudio.Body != "[Audio]" || gotAudio.Transcript != "audio A transcript" {
			t.Fatalf("unrelated audio A altered or deleted = %+v, want [Audio] with transcript", gotAudio)
		}
		gotAudio2Local, _ := store.GetMessageByID(audio2LocalID)
		gotAudio2Canon, _ := store.GetMessageByID(audio2CanonID)
		if gotAudio2Local == nil || gotAudio2Local.Transcript != "voice note A" {
			t.Fatalf("audio2 local transcript lost = %+v, want voice note A", gotAudio2Local)
		}
		if gotAudio2Canon == nil || gotAudio2Canon.Body != "memo caption" || gotAudio2Canon.Transcript != "voice note B" {
			t.Fatalf("audio2 canonical = %+v, want memo caption + voice note B", gotAudio2Canon)
		}
		for _, tc := range []struct {
			name    string
			id      string
			mediaID string
		}{
			{name: "editedNoRefID", id: editedNoRefID, mediaID: ""},
			{name: "editedNoRefPathlessID", id: editedNoRefPathlessID, mediaID: ""},
			{name: "editedAttID", id: editedAttID, mediaID: "signalatt:live-b"},
			{name: "editedPathlessID", id: editedPathlessID, mediaID: "signalatt:live-pathless-b"},
		} {
			got, _ := store.GetMessageByID(tc.id)
			if got == nil || got.Body != "C" || !got.Edited || got.MediaID != tc.mediaID {
				t.Fatalf("%s = %+v, want Body=C Edited=true MediaID=%q", tc.name, got, tc.mediaID)
			}
		}
		gotEditedNoRefReactions, _ := store.GetMessageByID(editedNoRefID)
		if gotEditedNoRefReactions == nil || gotEditedNoRefReactions.Reactions != `[{"emoji":"❤️","count":2,"actors":["+15551234567"]}]` {
			t.Fatalf("editedNoRefID unnamed reaction count lost = %+v, want count=2 preserved", gotEditedNoRefReactions)
		}
		gotVacText, _ := store.GetMessageByID(vacTextID)
		gotVacCanon, _ := store.GetMessageByID(vacCanonID)
		if gotVacText == nil || gotVacText.Body != "vacation" || gotVacText.MediaID != "" {
			t.Fatalf("distinct text row on pathless caption match = %+v, want preserved", gotVacText)
		}
		if gotVacCanon == nil || gotVacCanon.Body != "vacation" || gotVacCanon.MediaID != "v2blob:vac-photo" {
			t.Fatalf("canonical photo row on pathless caption match = %+v, want preserved", gotVacCanon)
		}
		if gotCapRemLocal, _ := store.GetMessageByID(capRemLocalID); gotCapRemLocal == nil || gotCapRemLocal.Body != "[Photo]" {
			t.Fatalf("distinct [Photo] on caption removal with canonical = %+v, want preserved", gotCapRemLocal)
		}
		if gotCapRemNoCanon, _ := store.GetMessageByID(capRemNoCanonID); gotCapRemNoCanon == nil || gotCapRemNoCanon.Body != "[Photo]" {
			t.Fatalf("caption removal without canonical = %+v, want in-place [Photo] preserved", gotCapRemNoCanon)
		}
		if capRemState, err := store.GetSignalSyncState(capRemNoCanonID); err != nil || !capRemState.SentAtVerified {
			t.Fatalf("caption removal without canonical sync state = %+v, %v; want SentAtVerified=true", capRemState, err)
		}
		if gotHistText, _ := store.GetMessageByID(histTimeTextID); gotHistText == nil || gotHistText.Body != "vacation" {
			t.Fatalf("unrelated edited row overwritten on history time mismatch = %+v, want vacation preserved", gotHistText)
		}

		// Re-import editedNoRefID when Desktop newly names the second ❤️ reactor (+15559998888):
		// count must stay 2 (1 existing + 1 newly named, subtracting 1 from the unnamed count).
		supportDirNamed := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: editedHistoryTimeTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-edited-noref-c-react", ConversationID: "priv-peer", Type: "outgoing",
					Body: "C", SentAt: editedNoRefTS,
					AttachmentPath: "enc/edited-noref.jpg", AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"C","timestamp":%d},{"body":"A","timestamp":%d},{"body":"B","timestamp":%d}]`, editedNoRefTS+1000, editedNoRefTS, editedNoRefTS+500),
					ReactionsJSON:   fmt.Sprintf(`[{"emoji":"❤️","fromId":"+15559998888","targetTimestamp":%d,"timestamp":%d}]`, editedNoRefTS, editedNoRefTS+1200),
				},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportDirNamed, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(newly named reactor) = %+v, %v", res, err)
		}
		afterNamedReact, _ := store.GetMessageByID(editedNoRefID)
		if afterNamedReact == nil || afterNamedReact.Reactions != `[{"emoji":"❤️","count":2,"actors":["+15551234567","+15559998888"]}]` {
			t.Fatalf("reactions after Desktop newly names second reactor = %+v, want count=2 with both actors", afterNamedReact)
		}
	})

	t.Run("keeps received [Photo] over canonical literal [Photo] caption and keeps same-body edit-time mismatch across two scans", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		defer store.Close()

		const convoID = "signal:+15551234567"
		const literalPhotoTS = int64(1700000910000)
		const twoScanPhotoTS = int64(1700000920000)
		const twoScanTextTS = int64(1700000930000)
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: twoScanTextTS, Participants: "[]",
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// P2 #1: Photo A (received time T, reads "[Photo]") vs Photo B (sent time T, canonical row, Desktop path, literal caption "[Photo]").
		literalPhotoLocalID, literalPhotoLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", literalPhotoTS, "", true)
		literalPhotoCanonID := fmt.Sprintf("signal:%d", literalPhotoTS)
		// P2 #2 (photo): Text A (received time T1, live-edited to "vacation" at T1+5s) vs Photo B (no canonical, "vacation"@T1+10s -> "beach"@T1+20s).
		twoScanPhotoTextID, twoScanPhotoTextSrc := signalDesktopMessageIDs(convoID, "+15550001111", twoScanPhotoTS, "", true)
		// P2 #2 (text): Text A (received time T2, live-edited to "vacation" at T2+5s) vs Text B (no canonical, "vacation"@T2+10s -> "beach"@T2+20s).
		twoScanTextID, twoScanTextSrc := signalDesktopMessageIDs(convoID, "+15550001111", twoScanTextTS, "", true)

		for _, m := range []*db.Message{
			{
				MessageID: literalPhotoLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: literalPhotoTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: literalPhotoLocalSrc,
			},
			{
				MessageID: literalPhotoCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "[Photo]", TimestampMS: literalPhotoTS, Status: "sent", IsFromMe: true,
				MediaID: "v2blob:canon-literal-photo", MimeType: "image/jpeg",
				SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", literalPhotoTS),
			},
			{
				MessageID: twoScanPhotoTextID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "initial", TimestampMS: twoScanPhotoTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: twoScanPhotoTextSrc,
			},
			{
				MessageID: twoScanTextID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
				Body: "initial", TimestampMS: twoScanTextTS, Status: "sent", IsFromMe: true,
				SourcePlatform: "signal", SourceID: twoScanTextSrc,
			},
		} {
			if err := store.UpsertMessage(m); err != nil {
				t.Fatalf("seed %s: %v", m.MessageID, err)
			}
		}
		for _, p := range []db.SignalEditParams{
			{
				ConversationID: convoID, TargetTimestamp: twoScanPhotoTS, TargetAuthor: "+15550001111",
				Body: "vacation", EditedAtMS: twoScanPhotoTS + 5000, WindowMS: 1000,
				AddressesMatch: func(a, b string) bool { return a == b },
			},
			{
				ConversationID: convoID, TargetTimestamp: twoScanTextTS, TargetAuthor: "+15550001111",
				Body: "vacation", EditedAtMS: twoScanTextTS + 5000, WindowMS: 1000,
				AddressesMatch: func(a, b string) bool { return a == b },
			},
		} {
			if _, err := store.ApplySignalEdit(p); err != nil {
				t.Fatalf("ApplySignalEdit(%d): %v", p.TargetTimestamp, err)
			}
		}

		const relLitAtt = "enc/literal-photo.jpg"
		const relScanPhotoAtt = "enc/two-scan-photo.jpg"
		supportScan1 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: twoScanTextTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-literal-photo-caption", ConversationID: "priv-peer", Type: "outgoing",
					Body: "[Photo]", SentAt: literalPhotoTS,
					AttachmentPath: relLitAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
				},
				{
					ID: "desktop-two-scan-photo", ConversationID: "priv-peer", Type: "outgoing",
					Body: "vacation", SentAt: twoScanPhotoTS,
					AttachmentPath: relScanPhotoAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"vacation","timestamp":%d},{"body":"other","timestamp":%d}]`, twoScanPhotoTS+10000, twoScanPhotoTS),
				},
				{
					ID: "desktop-two-scan-text", ConversationID: "priv-peer", Type: "outgoing",
					Body: "vacation", SentAt: twoScanTextTS,
					EditHistoryJSON: fmt.Sprintf(`[{"body":"vacation","timestamp":%d},{"body":"other","timestamp":%d}]`, twoScanTextTS+10000, twoScanTextTS),
				},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportScan1, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(scan 1) = %+v, %v", res, err)
		}

		// Scan 1 must preserve literalPhotoLocalID and must NOT put T+10s on twoScanPhotoTextID / twoScanTextID.
		if keptLit, _ := store.GetMessageByID(literalPhotoLocalID); keptLit == nil || keptLit.Body != "[Photo]" {
			t.Fatalf("photo A deleted/altered by literal [Photo] caption = %+v, want preserved", keptLit)
		}
		if stPhotoText, err := store.GetSignalSyncState(twoScanPhotoTextID); err != nil || stPhotoText.LiveEditedAtMS != twoScanPhotoTS+5000 || stPhotoText.SentAtVerified {
			t.Fatalf("twoScanPhotoTextID state after scan 1 = (%+v, %v), want LiveEditedAtMS=%d SentAtVerified=false", stPhotoText, err, twoScanPhotoTS+5000)
		}
		if stText, err := store.GetSignalSyncState(twoScanTextID); err != nil || stText.LiveEditedAtMS != twoScanTextTS+5000 || stText.SentAtVerified {
			t.Fatalf("twoScanTextID state after scan 1 = (%+v, %v), want LiveEditedAtMS=%d SentAtVerified=false", stText, err, twoScanTextTS+5000)
		}

		// Scan 2: both B messages now edit from "vacation"@T+10s to "beach"@T+20s.
		supportScan2 := stubSignalDesktopExport(t, signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: twoScanTextTS,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "desktop-two-scan-photo", ConversationID: "priv-peer", Type: "outgoing",
					Body: "beach", SentAt: twoScanPhotoTS,
					AttachmentPath: relScanPhotoAtt, AttachmentEncrypted: true, ContentType: "image/jpeg",
					EditHistoryJSON: fmt.Sprintf(`[{"body":"beach","timestamp":%d},{"body":"vacation","timestamp":%d},{"body":"other","timestamp":%d}]`, twoScanPhotoTS+20000, twoScanPhotoTS+10000, twoScanPhotoTS),
				},
				{
					ID: "desktop-two-scan-text", ConversationID: "priv-peer", Type: "outgoing",
					Body: "beach", SentAt: twoScanTextTS,
					EditHistoryJSON: fmt.Sprintf(`[{"body":"beach","timestamp":%d},{"body":"vacation","timestamp":%d},{"body":"other","timestamp":%d}]`, twoScanTextTS+20000, twoScanTextTS+10000, twoScanTextTS),
				},
			},
		})
		if res, err := (&SignalDesktop{
			SupportDir: supportScan2, MyName: "Me", MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil || len(res.Errors) != 0 {
			t.Fatalf("ImportFromDB(scan 2) = %+v, %v", res, err)
		}
		if gotPhotoText, _ := store.GetMessageByID(twoScanPhotoTextID); gotPhotoText == nil || gotPhotoText.Body != "vacation" {
			t.Fatalf("twoScanPhotoTextID after scan 2 = %+v, want vacation preserved", gotPhotoText)
		}
		if gotText, _ := store.GetMessageByID(twoScanTextID); gotText == nil || gotText.Body != "vacation" {
			t.Fatalf("twoScanTextID after scan 2 = %+v, want vacation preserved", gotText)
		}
		verifiedSentID := func(ts int64) string {
			sum := sha1.Sum([]byte(strings.Join([]string{"sent", convoID, "me", strconv.FormatInt(ts, 10)}, "\x1f")))
			return "signal:sent:" + hex.EncodeToString(sum[:])
		}
		if gotBeachPhoto, _ := store.GetMessageByID(verifiedSentID(twoScanPhotoTS)); gotBeachPhoto == nil || gotBeachPhoto.Body != "beach" {
			t.Fatalf("verified beach photo after scan 2 = %+v, want beach", gotBeachPhoto)
		}
		if gotBeachText, _ := store.GetMessageByID(verifiedSentID(twoScanTextTS)); gotBeachText == nil || gotBeachText.Body != "beach" {
			t.Fatalf("verified beach text after scan 2 = %+v, want beach", gotBeachText)
		}
	})
}
