package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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

	// Non-empty existing Reactions stays preserved on subsequent imports.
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
				ReactionsJSON:  `[{"emoji":"👍","fromId":"+15551234567"}]`,
			},
		},
	})
	if res.MessagesImported != 0 || res.MessagesDuplicate != 1 {
		t.Fatalf("second ImportFromDB = %+v, want 0 imported and 1 duplicate", res)
	}
	rows, err = store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows after second sync = %+v, %v", rows, err)
	}
	if !strings.Contains(rows[0].Reactions, "❤️") || strings.Contains(rows[0].Reactions, "👍") {
		t.Fatalf("existing Reactions overwritten = %q, want original heart preserved", rows[0].Reactions)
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
	revLocalID, revLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", revTS, "reverse order", true)
	if err := store.UpsertMessage(&db.Message{
		MessageID: revLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
		Body: "reverse order", TimestampMS: revTS, Status: "sent", IsFromMe: true,
		Reactions: `[{"emoji":"❤️","count":1}]`, SourcePlatform: "signal", SourceID: revLocalSrc,
	}); err != nil {
		t.Fatalf("seed reverse local: %v", err)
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

	// Reverse arrival order 2: Both signal:local:... and signal:<ts> coexist when ImportFromDB runs ->
	// ImportFromDB folds both into canonical signal:<ts> and deletes signal:local:...
	bothTS := int64(1700000020000)
	bothLocalID, bothLocalSrc := signalDesktopMessageIDs(convoID, "+15550001111", bothTS, "coexist", true)
	for _, m := range []*db.Message{
		{
			MessageID: bothLocalID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "coexist", TimestampMS: bothTS, Status: "sent", IsFromMe: true,
			Reactions: `[{"emoji":"👍","count":1}]`, SourcePlatform: "signal", SourceID: bothLocalSrc,
		},
		{
			MessageID: "signal:1700000020000", ConversationID: convoID, SenderName: "Me", SenderNumber: "+15550001111",
			Body: "coexist", TimestampMS: bothTS, Status: "delivered", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700000020000",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed coexist %s: %v", m.MessageID, err)
		}
	}
	supportDir = stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ActiveAt: bothTS,
		}},
		Messages: []signalDesktopMessageRow{
			{ID: "coexist", ConversationID: "priv-peer", Type: "outgoing", Body: "coexist", SentAt: bothTS},
		},
	})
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
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000030000",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "real caption",
		TimestampMS:    sentTS + 2500, // outbox completion time from v2wire.Projector
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        "signalatt:unavailable-remote-id",
		MimeType:       "image/png",
		DecryptionKey:  "stale-key",
		ReplyToID:      danglingQuoteID,
		SourcePlatform: "signal",
		SourceID:       "1700000030000",
	}); err != nil {
		t.Fatalf("seed canonical: %v", err)
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: "+15551234567", ServiceID: peerACI, ActiveAt: sentTS,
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
	if res.MessagesUpdated != 1 || res.MessagesDuplicate != 1 {
		t.Fatalf("ImportFromDB = %+v, want 1 updated and 1 duplicate", res)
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
}

func TestSignalDesktopExportSQLPredicateWithRealSQLite(t *testing.T) {
	scriptBytes, err := signalDesktopExportFS.ReadFile("signal_desktop_export.cjs")
	if err != nil {
		t.Fatalf("read signal_desktop_export.cjs: %v", err)
	}
	re := regexp.MustCompile("(?s)const messagesSQL = `(.*?)`;")
	matches := re.FindSubmatch(scriptBytes)
	if len(matches) != 2 {
		t.Fatalf("failed to extract messagesSQL from signal_desktop_export.cjs")
	}
	baseSQL := string(matches[1]) + `
		AND (CASE WHEN COALESCE(m.sent_at, 0) > 0 THEN m.sent_at ELSE m.received_at END) >= ?
		ORDER BY (CASE WHEN COALESCE(m.sent_at, 0) > 0 THEN m.sent_at ELSE m.received_at END) ASC, m.id ASC
	`

	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()

	for _, stmt := range []string{
		`CREATE TABLE messages (id TEXT, conversationId TEXT, type TEXT, body TEXT, sent_at INTEGER, received_at INTEGER, source TEXT, sourceServiceId TEXT, json TEXT)`,
		`CREATE TABLE message_attachments (messageId TEXT, contentType TEXT, path TEXT, fileName TEXT, caption TEXT)`,
		// Old non-standard 'text' row BEFORE sinceMS (regression guard for missing parentheses).
		`INSERT INTO messages VALUES ('old-text', 'c1', 'text', 'too old', 900, 900, '', '', '{}')`,
		// Old outgoing row BEFORE sinceMS.
		`INSERT INTO messages VALUES ('old-out', 'c1', 'outgoing', 'too old out', 950, 950, '', '', '{}')`,
		// Non-standard 'text' row AT sinceMS.
		`INSERT INTO messages VALUES ('new-text', 'c1', 'text', 'kept text', 1000, 1000, '', '', '{}')`,
		// Ignored system notification type even with body AT/AFTER sinceMS.
		`INSERT INTO messages VALUES ('sys-keychange', 'c1', 'keychange', 'safety number changed', 1100, 1100, '', '', '{}')`,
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
	want := []string{"new-text", "att-only"}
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
