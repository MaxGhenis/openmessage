package importer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

// signalRowsAt returns the IDs of the stored rows of desktopReactionExport's
// first message: its conversation, sender and sent time.
func signalRowsAt(t *testing.T, store *db.Store) []string {
	t.Helper()
	rows, err := store.GetMessagesByConversationAtTimestamp(desktopReactionConversation, desktopReactionSentAt, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversationAtTimestamp(): %v", err)
	}
	var ids []string
	for _, row := range rows {
		if row.SenderNumber == desktopReactionPeer {
			ids = append(ids, row.MessageID)
		}
	}
	return ids
}

func reopenStore(t *testing.T, store *db.Store, path string) *db.Store {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	reopened, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	return reopened
}

// The store already holds a Desktop message under another ID, with a reaction
// the Desktop row lacks, so the store-open cleanup would delete an imported
// copy. Every import skips the copy and counts it as already stored, instead
// of storing it, reporting it recovered, and losing it again at the next open.
func TestSignalDesktopImportSkipsACopyTheCleanupWouldDrop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer func() { store.Close() }()
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:stored-copy", ConversationID: desktopReactionConversation,
		SenderName: "Peer", SenderNumber: desktopReactionPeer, Body: "sent time known",
		TimestampMS: desktopReactionSentAt, Status: "received", Reactions: `[{"emoji":"👍"}]`,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed the stored copy: %v", err)
	}

	for run := 0; run < 2; run++ {
		result := importDesktopReactionFixture(t, store)
		wantImported := 0
		if run == 0 {
			wantImported = 1 // the row without a sent time
		}
		if result.MessagesImported != wantImported || result.MessagesDuplicate != 2-wantImported {
			t.Fatalf("import %d = %+v, want %d imported and the stored copy counted as a duplicate", run+1, result, wantImported)
		}
		store = reopenStore(t, store, path)
		if got := signalRowsAt(t, store); len(got) != 1 || got[0] != "signal:stored-copy" {
			t.Fatalf("after import %d and a reopen, rows for the message = %v, want only the stored copy", run+1, got)
		}
	}
}

// When the Desktop row outranks the stored copy, the import stores it, the
// next open's cleanup deletes the weaker copy, and later imports find the
// Desktop row in place.
func TestSignalDesktopImportReplacesAWeakerCopyOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer func() { store.Close() }()
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:stored-copy", ConversationID: desktopReactionConversation,
		SenderName: "Peer", SenderNumber: desktopReactionPeer, Body: "sent",
		TimestampMS: desktopReactionSentAt, Status: "received", SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed the stored copy: %v", err)
	}

	if result := importDesktopReactionFixture(t, store); result.MessagesImported != 2 || result.MessagesDuplicate != 0 {
		t.Fatalf("first import = %+v, want both Desktop rows imported", result)
	}
	store = reopenStore(t, store, path)
	desktopRows := signalRowsAt(t, store)
	if len(desktopRows) != 1 || desktopRows[0] == "signal:stored-copy" {
		t.Fatalf("rows for the message after a reopen = %v, want only the Desktop row", desktopRows)
	}
	if result := importDesktopReactionFixture(t, store); result.MessagesImported != 0 || result.MessagesDuplicate != 2 {
		t.Fatalf("second import = %+v, want both Desktop rows already stored", result)
	}
	if got := signalRowsAt(t, store); len(got) != 1 || got[0] != desktopRows[0] {
		t.Fatalf("rows for the message after the second import = %v, want %v", got, desktopRows)
	}
}

func TestSignalDesktopImportWithV2ProjectedRowAndStartupDedupe(t *testing.T) {
	const (
		account    = desktopReactionAccount
		peer       = desktopReactionPeer
		directConv = "signal:" + peer
		groupID    = "group-v2-dedupe"
		groupConv  = "signal-group:" + groupID
		v2FirstTS  = int64(1_700_000_010_000)
		deskFirst  = int64(1_700_000_020_000)
		groupTS    = int64(1_700_000_030_000)
	)
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 1. Order A: v2 projected row exists first (with a live reaction), then Desktop rescans.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000010000",
		ConversationID: directConv,
		SenderName:     "Me",
		SenderNumber:   account,
		Body:           "v2 first",
		TimestampMS:    v2FirstTS,
		Status:         "sent",
		IsFromMe:       true,
		Reactions:      `[{"emoji":"❤️","count":1,"actors":["` + account + `"]}]`,
		SourcePlatform: "signal",
		SourceID:       "1700000010000",
	}); err != nil {
		t.Fatalf("seed v2-first row: %v", err)
	}

	// 2. Group outgoing v2 projected row sharing TimestampMS with a senderless incoming group message.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000030000",
		ConversationID: groupConv,
		SenderName:     "Me",
		SenderNumber:   account,
		Body:           "group v2 outgoing",
		TimestampMS:    groupTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000030000",
	}); err != nil {
		t.Fatalf("seed group v2 row: %v", err)
	}

	// First import: Desktop has v2FirstTS (no reactions yet), deskFirst (Desktop arrives before v2),
	// and a senderless incoming group message at groupTS.
	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "priv", Type: "private", ProfileFullName: "Peer", E164: peer, ActiveAt: deskFirst},
			{ID: "grp", Type: "group", Name: "Group", GroupID: groupID, ActiveAt: groupTS},
		},
		Messages: []signalDesktopMessageRow{
			{ID: "d1", ConversationID: "priv", Type: "outgoing", Body: "v2 first", SentAt: v2FirstTS},
			{ID: "d2", ConversationID: "priv", Type: "outgoing", Body: "desktop first", SentAt: deskFirst},
			{ID: "d3", ConversationID: "grp", Type: "incoming", Body: "senderless group reply", SentAt: groupTS},
		},
	})
	imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: account, SinceMS: -1}
	res, err := imp.ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB() = %+v, %v", res, err)
	}

	// Live reaction on v2-first row survives Desktop rescan and no duplicate was created.
	v2FirstRows, err := store.GetMessagesByConversationAtTimestamp(directConv, v2FirstTS, 10)
	if err != nil || len(v2FirstRows) != 1 || v2FirstRows[0].MessageID != "signal:1700000010000" {
		t.Fatalf("v2-first rows = %+v, err=%v; want single canonical row", v2FirstRows, err)
	}
	if !strings.Contains(v2FirstRows[0].Reactions, "❤️") {
		t.Fatalf("live reaction lost on Desktop rescan: %+v", v2FirstRows[0])
	}

	// Senderless incoming group message was NOT discarded by SignalDuplicateWouldBeDropped.
	groupRows, err := store.GetMessagesByConversationAtTimestamp(groupConv, groupTS, 10)
	if err != nil || len(groupRows) != 2 {
		t.Fatalf("group rows at %d = %+v, err=%v; want both outgoing and incoming", groupTS, groupRows, err)
	}

	// Order B: now v2 projects deskFirst after Desktop already stored its local hash row.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000020000",
		ConversationID: directConv,
		SenderName:     "Me",
		SenderNumber:   account,
		Body:           "desktop first",
		TimestampMS:    deskFirst,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000020000",
	}); err != nil {
		t.Fatalf("project deskFirst v2 row: %v", err)
	}

	store = reopenStore(t, store, path)
	deskFirstRows, err := store.GetMessagesByConversationAtTimestamp(directConv, deskFirst, 10)
	if err != nil || len(deskFirstRows) != 1 || deskFirstRows[0].MessageID != "signal:1700000020000" {
		t.Fatalf("deskFirst rows after startup dedupe = %+v, err=%v; want single canonical row", deskFirstRows, err)
	}
	// Group row still keeps both outgoing and senderless incoming after startup dedupe.
	groupRowsAfter, err := store.GetMessagesByConversationAtTimestamp(groupConv, groupTS, 10)
	if err != nil || len(groupRowsAfter) != 2 {
		t.Fatalf("group rows after startup dedupe = %+v, err=%v; want 2", groupRowsAfter, err)
	}
}

func TestSignalDesktopImportPreservesLiveReactionsV2BlobAndDistinctOutgoing(t *testing.T) {
	const (
		account    = desktopReactionAccount
		peer       = desktopReactionPeer
		directConv = "signal:" + peer
		mediaTS    = int64(1_700_000_040_000)
		distinctTS = int64(1_700_000_050_000)
	)
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Seed v2-projected media row with v2blob: and a live reaction ❤️, plus an unedited text row at distinctTS.
	for _, m := range []*db.Message{
		{
			MessageID:      "signal:1700000040000",
			ConversationID: directConv,
			SenderName:     "Me",
			SenderNumber:   account,
			Body:           "",
			TimestampMS:    mediaTS,
			Status:         "sent",
			IsFromMe:       true,
			MediaID:        "v2blob:cafebabe",
			MimeType:       "image/jpeg",
			Reactions:      `[{"emoji":"❤️","count":1,"actors":["` + account + `"]}]`,
			SourcePlatform: "signal",
			SourceID:       "1700000040000",
		},
		{
			MessageID:      "signal:1700000050000",
			ConversationID: directConv,
			SenderName:     "Me",
			SenderNumber:   account,
			Body:           "first unedited message",
			TimestampMS:    distinctTS,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000050000",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed %s: %v", m.MessageID, err)
		}
	}

	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "priv", Type: "private", ProfileFullName: "Peer", E164: peer, ActiveAt: distinctTS},
		},
		Messages: []signalDesktopMessageRow{
			{
				ID: "d-media", ConversationID: "priv", Type: "outgoing",
				SentAt: mediaTS, ContentType: "image/jpeg", AttachmentPath: "att/photo.jpg",
				ReactionsJSON: `[{"emoji":"👍","fromId":"` + peer + `"}]`,
			},
			{
				ID: "d-distinct", ConversationID: "priv", Type: "outgoing",
				Body: "second distinct message", SentAt: distinctTS,
			},
		},
	})
	attPath := filepath.Join(supportDir, "attachments.noindex", "att", "photo.jpg")
	if err := os.MkdirAll(filepath.Dir(attPath), 0o700); err != nil {
		t.Fatalf("mkdir att: %v", err)
	}
	if err := os.WriteFile(attPath, []byte("jpg"), 0o600); err != nil {
		t.Fatalf("write att: %v", err)
	}

	imp := &SignalDesktop{SupportDir: supportDir, MyName: "Me", MyAddress: account, SinceMS: -1}
	res, err := imp.ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB() = %+v, %v", res, err)
	}

	mediaRow, err := store.GetMessageByID("signal:1700000040000")
	if err != nil || mediaRow == nil {
		t.Fatalf("GetMessageByID(media) = %+v, %v", mediaRow, err)
	}
	if mediaRow.MediaID != "v2blob:cafebabe" {
		t.Fatalf("MediaID = %q, want v2blob:cafebabe preserved", mediaRow.MediaID)
	}
	if !strings.Contains(mediaRow.Reactions, "❤️") || !strings.Contains(mediaRow.Reactions, "👍") {
		t.Fatalf("Reactions = %q, want both live ❤️ and Desktop 👍", mediaRow.Reactions)
	}

	distinctRows, err := store.GetMessagesByConversationAtTimestamp(directConv, distinctTS, 10)
	if err != nil || len(distinctRows) != 2 {
		t.Fatalf("distinct outgoing rows at %d = %+v, err=%v; want 2 separate rows", distinctTS, distinctRows, err)
	}
}
