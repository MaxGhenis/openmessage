package importer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

func setupSignalDesktopPhotoGuardTest(t *testing.T, exported signalDesktopExport) (*SignalDesktop, *db.Store, string) {
	t.Helper()

	tempDir := t.TempDir()
	store, err := db.New(filepath.Join(tempDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	supportDir := filepath.Join(tempDir, "Signal")
	if err := os.MkdirAll(filepath.Join(supportDir, "sql"), 0o700); err != nil {
		t.Fatalf("mkdir sql: %v", err)
	}
	if err := os.WriteFile(filepath.Join(supportDir, "sql", "db.sqlite"), []byte("stub"), 0o600); err != nil {
		t.Fatalf("write stub db: %v", err)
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
	t.Cleanup(func() {
		runSignalDesktopHelper = originalRunHelper
		signalDesktopNodePathFn = originalNodePath
		signalDesktopAddonPathFn = originalAddonPath
		signalDesktopSQLKeyFn = originalSQLKey
		writeSignalDesktopHelperFn = originalWriteHelper
	})

	runSignalDesktopHelper = func(context.Context, string, string, string, ...string) ([]byte, error) {
		return raw, nil
	}
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/sqlcipher.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "0123456789abcdef", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }

	imp := &SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550000000",
		SinceMS:    -1,
	}
	return imp, store, supportDir
}

func writeDesktopAttachmentFile(t *testing.T, supportDir, relPath, content string) string {
	t.Helper()
	fullPath := filepath.Join(supportDir, "attachments.noindex", filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		t.Fatalf("mkdir attachment dir: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write attachment %s: %v", fullPath, err)
	}
	return fullPath
}

func TestSignalDesktopImportPreservesExistingWorkingPhoto(t *testing.T) {
	const (
		convoID = "signal:+15551234567"
		sender  = "+15551234567"
	)

	workingLocal := filepath.Join(t.TempDir(), "existing.jpg")
	if err := os.WriteFile(workingLocal, []byte("working-photo"), 0o600); err != nil {
		t.Fatalf("write workingLocal: %v", err)
	}

	cases := []struct {
		name      string
		ts        int64
		isFromMe  bool
		msgID     string
		mediaID   string
		mimeType  string
		desktopAt string
	}{
		{
			name:      "v2blob outgoing canonical",
			ts:        10_000,
			isFromMe:  true,
			msgID:     "signal:10000",
			mediaID:   "v2blob:0123456789abcdef",
			mimeType:  "image/jpeg",
			desktopAt: "aa/out.jpg",
		},
		{
			name:      "signalatt incoming",
			ts:        20_000,
			isFromMe:  false,
			msgID:     func() string { id, _ := signalDesktopMessageIDs(convoID, sender, 20_000, "[Photo]", false); return id }(),
			mediaID:   "signalatt:att-live-1",
			mimeType:  "image/webp",
			desktopAt: "bb/in.jpg",
		},
		{
			name:      "working signallocal",
			ts:        30_000,
			isFromMe:  false,
			msgID:     func() string { id, _ := signalDesktopMessageIDs(convoID, sender, 30_000, "[Photo]", false); return id }(),
			mediaID:   encodeSignalDesktopLocalAttachment(workingLocal),
			mimeType:  "image/png",
			desktopAt: "cc/other.jpg",
		},
	}

	var exportMsgs []signalDesktopMessageRow
	for i, tc := range cases {
		msgType := "incoming"
		src := sender
		if tc.isFromMe {
			msgType = "outgoing"
			src = ""
		}
		exportMsgs = append(exportMsgs, signalDesktopMessageRow{
			ID:             "desktop-" + strconv.Itoa(i),
			ConversationID: "priv-peer",
			Type:           msgType,
			SentAt:         tc.ts,
			Source:         src,
			ContentType:    "image/jpeg",
			AttachmentPath: tc.desktopAt,
		})
	}

	imp, store, supportDir := setupSignalDesktopPhotoGuardTest(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID:              "priv-peer",
			Type:            "private",
			ProfileFullName: "Peer",
			E164:            sender,
		}},
		Messages: exportMsgs,
	})

	for _, tc := range cases {
		writeDesktopAttachmentFile(t, supportDir, tc.desktopAt, "desktop-copy")
		if err := store.UpsertMessage(&db.Message{
			MessageID:      tc.msgID,
			ConversationID: convoID,
			SenderNumber:   sender,
			Body:           "[Photo]",
			TimestampMS:    tc.ts,
			Status:         "received",
			IsFromMe:       tc.isFromMe,
			MediaID:        tc.mediaID,
			MimeType:       tc.mimeType,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("%s: seed UpsertMessage: %v", tc.name, err)
		}
	}

	if _, err := imp.ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}

	for _, tc := range cases {
		got, err := store.GetMessageByID(tc.msgID)
		if err != nil || got == nil {
			t.Fatalf("%s: GetMessageByID(%s) = %v, %v", tc.name, tc.msgID, got, err)
		}
		if got.MediaID != tc.mediaID {
			t.Errorf("%s: MediaID = %q, want preserved %q", tc.name, got.MediaID, tc.mediaID)
		}
		if got.MimeType != tc.mimeType {
			t.Errorf("%s: MimeType = %q, want preserved %q", tc.name, got.MimeType, tc.mimeType)
		}
	}
}

func TestSignalDesktopImportAdoptsUnencryptedDesktopFileWhenStoredPhotoMissingOrBroken(t *testing.T) {
	const (
		convoID = "signal:+15551234567"
		sender  = "+15551234567"
	)

	emptyFile := filepath.Join(t.TempDir(), "empty.jpg")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatalf("write emptyFile: %v", err)
	}
	missingFile := filepath.Join(t.TempDir(), "does-not-exist.jpg")

	cases := []struct {
		name      string
		ts        int64
		mediaID   string
		desktopAt string
	}{
		{
			name:      "empty media_id",
			ts:        10_000,
			mediaID:   "",
			desktopAt: "aa/empty-media.jpg",
		},
		{
			name:      "missing signallocal file",
			ts:        20_000,
			mediaID:   encodeSignalDesktopLocalAttachment(missingFile),
			desktopAt: "bb/missing-file.jpg",
		},
		{
			name:      "zero-byte signallocal file",
			ts:        30_000,
			mediaID:   encodeSignalDesktopLocalAttachment(emptyFile),
			desktopAt: "cc/zero-byte.jpg",
		},
		{
			name:      "empty signalatt ref",
			ts:        40_000,
			mediaID:   "signalatt:",
			desktopAt: "dd/empty-signalatt.jpg",
		},
	}

	var exportMsgs []signalDesktopMessageRow
	for i, tc := range cases {
		exportMsgs = append(exportMsgs, signalDesktopMessageRow{
			ID:             "desktop-" + strconv.Itoa(i),
			ConversationID: "priv-peer",
			Type:           "incoming",
			SentAt:         tc.ts,
			Source:         sender,
			ContentType:    "image/jpeg",
			AttachmentPath: tc.desktopAt,
		})
	}

	imp, store, supportDir := setupSignalDesktopPhotoGuardTest(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID:              "priv-peer",
			Type:            "private",
			ProfileFullName: "Peer",
			E164:            sender,
		}},
		Messages: exportMsgs,
	})

	wantMediaIDs := make(map[string]string)
	for _, tc := range cases {
		desktopFull := writeDesktopAttachmentFile(t, supportDir, tc.desktopAt, "desktop-bytes")
		msgID, _ := signalDesktopMessageIDs(convoID, sender, tc.ts, "[Photo]", false)
		wantMediaIDs[msgID] = encodeSignalDesktopLocalAttachment(desktopFull)

		if err := store.UpsertMessage(&db.Message{
			MessageID:      msgID,
			ConversationID: convoID,
			SenderNumber:   sender,
			Body:           "[Photo]",
			TimestampMS:    tc.ts,
			Status:         "received",
			MediaID:        tc.mediaID,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("%s: seed UpsertMessage: %v", tc.name, err)
		}
	}

	if _, err := imp.ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}

	for _, tc := range cases {
		msgID, _ := signalDesktopMessageIDs(convoID, sender, tc.ts, "[Photo]", false)
		got, err := store.GetMessageByID(msgID)
		if err != nil || got == nil {
			t.Fatalf("%s: GetMessageByID(%s) = %v, %v", tc.name, msgID, got, err)
		}
		if got.MediaID != wantMediaIDs[msgID] {
			t.Errorf("%s: MediaID = %q, want %q", tc.name, got.MediaID, wantMediaIDs[msgID])
		}
		if got.MimeType != "image/jpeg" {
			t.Errorf("%s: MimeType = %q, want image/jpeg", tc.name, got.MimeType)
		}
	}
}

func TestSignalDesktopImportSkipsEncryptedDesktopFiles(t *testing.T) {
	const (
		convoID = "signal:+15551234567"
		sender  = "+15551234567"
	)

	imp, store, supportDir := setupSignalDesktopPhotoGuardTest(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{{
			ID:              "priv-peer",
			Type:            "private",
			ProfileFullName: "Peer",
			E164:            sender,
		}},
		Messages: []signalDesktopMessageRow{
			{
				ID:                  "desktop-new-encrypted",
				ConversationID:      "priv-peer",
				Type:                "incoming",
				SentAt:              10_000,
				Source:              sender,
				ContentType:         "image/jpeg",
				AttachmentPath:      "aa/encrypted-new.bin",
				AttachmentEncrypted: true,
			},
			{
				ID:                  "desktop-existing-encrypted",
				ConversationID:      "priv-peer",
				Type:                "incoming",
				SentAt:              20_000,
				Source:              sender,
				ContentType:         "image/jpeg",
				AttachmentPath:      "bb/encrypted-existing.bin",
				AttachmentEncrypted: true,
			},
		},
	})

	writeDesktopAttachmentFile(t, supportDir, "aa/encrypted-new.bin", "ciphertext-1")
	writeDesktopAttachmentFile(t, supportDir, "bb/encrypted-existing.bin", "ciphertext-2")

	existingID, _ := signalDesktopMessageIDs(convoID, sender, 20_000, "[Photo]", false)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      existingID,
		ConversationID: convoID,
		SenderNumber:   sender,
		Body:           "[Photo]",
		TimestampMS:    20_000,
		Status:         "received",
		MediaID:        "",
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed UpsertMessage: %v", err)
	}

	if _, err := imp.ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}

	newID, _ := signalDesktopMessageIDs(convoID, sender, 10_000, "[Photo]", false)
	gotNew, err := store.GetMessageByID(newID)
	if err != nil || gotNew == nil {
		t.Fatalf("GetMessageByID(new) = %v, %v", gotNew, err)
	}
	if gotNew.MediaID != "" {
		t.Errorf("new encrypted message MediaID = %q, want empty", gotNew.MediaID)
	}
	if gotNew.Body != "[Photo]" {
		t.Errorf("new encrypted message Body = %q, want [Photo]", gotNew.Body)
	}

	gotExisting, err := store.GetMessageByID(existingID)
	if err != nil || gotExisting == nil {
		t.Fatalf("GetMessageByID(existing) = %v, %v", gotExisting, err)
	}
	if gotExisting.MediaID != "" {
		t.Errorf("existing message with encrypted Desktop file MediaID = %q, want empty", gotExisting.MediaID)
	}
}

func TestSignalDesktopExportLocalKeyEndToEnd(t *testing.T) {
	schema := `
		CREATE TABLE conversations (id TEXT, type TEXT, name TEXT, profileName TEXT, profileFamilyName TEXT,
			profileFullName TEXT, e164 TEXT, serviceId TEXT, groupId TEXT, members TEXT, active_at INTEGER);
		CREATE TABLE message_attachments (messageId TEXT, contentType TEXT, path TEXT, fileName TEXT, caption TEXT, localKey TEXT);
		` + signalTestMessagesTable + `
		INSERT INTO conversations (id, type, profileFullName, e164, active_at) VALUES ('ann', 'private', 'Ann', '+15551230001', 4000);
		INSERT INTO messages (id, conversationId, type, body, sent_at, source, json) VALUES
			('enc', 'ann', 'incoming', '', 1000, '+15551230001', '{}'),
			('nullkey', 'ann', 'incoming', '', 2000, '+15551230001', '{}'),
			('emptykey', 'ann', 'incoming', '', 3000, '+15551230001', '{}'),
			('emptyblob', 'ann', 'incoming', '', 4000, '+15551230001', '{}');
		INSERT INTO message_attachments (messageId, contentType, path, localKey) VALUES
			('enc', 'image/jpeg', 'aa/enc.jpg', 'base64-local-key'),
			('nullkey', 'image/jpeg', 'bb/null.jpg', NULL),
			('emptykey', 'image/jpeg', 'cc/empty.jpg', ''),
			('emptyblob', 'image/jpeg', 'dd/blob.jpg', X'');`

	dbPath, store := newSignalDesktopLinuxProfile(t, "closed", schema)
	supportDir := filepath.Dir(filepath.Dir(dbPath))

	writeDesktopAttachmentFile(t, supportDir, "aa/enc.jpg", "ciphertext")
	nullPath := writeDesktopAttachmentFile(t, supportDir, "bb/null.jpg", "plain-null")
	emptyPath := writeDesktopAttachmentFile(t, supportDir, "cc/empty.jpg", "plain-empty")
	blobPath := writeDesktopAttachmentFile(t, supportDir, "dd/blob.jpg", "plain-blob")

	imp := &SignalDesktop{
		SupportDir: supportDir,
		MyName:     "Me",
		MyAddress:  "+15550000000",
		SinceMS:    -1,
	}
	if _, err := imp.ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}

	const convoID = "signal:+15551230001"
	const sender = "+15551230001"
	cases := []struct {
		name      string
		ts        int64
		wantMedia string
	}{
		{"encrypted localKey", 1000, ""},
		{"null localKey", 2000, encodeSignalDesktopLocalAttachment(nullPath)},
		{"empty string localKey", 3000, encodeSignalDesktopLocalAttachment(emptyPath)},
		{"empty blob localKey", 4000, encodeSignalDesktopLocalAttachment(blobPath)},
	}

	for _, tc := range cases {
		msgID, _ := signalDesktopMessageIDs(convoID, sender, tc.ts, "[Photo]", false)
		got, err := store.GetMessageByID(msgID)
		if err != nil || got == nil {
			t.Fatalf("%s: GetMessageByID(%s) = %v, %v", tc.name, msgID, got, err)
		}
		if got.MediaID != tc.wantMedia {
			t.Errorf("%s: MediaID = %q, want %q", tc.name, got.MediaID, tc.wantMedia)
		}
	}
}
