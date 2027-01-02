package importer

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/whatsappmedia"

	_ "modernc.org/sqlite"
)

func TestRepairLegacyMediaPlaceholders(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "ChatStorage.sqlite")
	waDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open whatsapp db: %v", err)
	}
	defer waDB.Close()
	if _, err := waDB.Exec(`
		CREATE TABLE ZWAMESSAGE (Z_PK INTEGER PRIMARY KEY, ZSTANZAID VARCHAR, ZMEDIAITEM INTEGER);
		CREATE TABLE ZWAMEDIAITEM (Z_PK INTEGER PRIMARY KEY, ZMEDIALOCALPATH VARCHAR);
		INSERT INTO ZWAMEDIAITEM (Z_PK, ZMEDIALOCALPATH) VALUES (7, 'Media/jenn/photo.jpg');
		INSERT INTO ZWAMESSAGE (Z_PK, ZSTANZAID, ZMEDIAITEM) VALUES (1, 'abc123', 7);
	`); err != nil {
		t.Fatalf("seed whatsapp db: %v", err)
	}

	mediaPath := filepath.Join(root, "Message", "Media", "jenn")
	if err := os.MkdirAll(mediaPath, 0o755); err != nil {
		t.Fatalf("mkdir media path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaPath, "photo.jpg"), []byte("jpeg-bytes"), 0o644); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:14695550142@s.whatsapp.net",
		Name:           "Jenn",
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:abc123",
		ConversationID: "whatsapp:14695550142@s.whatsapp.net",
		Body:           "[Photo]",
		TimestampMS:    1,
		SourcePlatform: "whatsapp",
		SourceID:       "abc123",
	}); err != nil {
		t.Fatalf("seed placeholder message: %v", err)
	}

	result, err := (&WhatsAppNative{DBPath: dbPath}).RepairLegacyMediaPlaceholders(store)
	if err != nil {
		t.Fatalf("RepairLegacyMediaPlaceholders(): %v", err)
	}
	if result.MessagesRepaired != 1 {
		t.Fatalf("MessagesRepaired = %d, want 1", result.MessagesRepaired)
	}

	msg, err := store.GetMessageByID("whatsapp:abc123")
	if err != nil {
		t.Fatalf("GetMessageByID(): %v", err)
	}
	if msg == nil {
		t.Fatal("expected repaired message")
	}
	if msg.MimeType != "image/jpeg" {
		t.Fatalf("mime_type = %q, want image/jpeg", msg.MimeType)
	}
	relativePath, err := whatsappmedia.DecodeLocalMediaRef(msg.MediaID)
	if err != nil {
		t.Fatalf("DecodeLocalMediaRef(): %v", err)
	}
	if relativePath != "Media/jenn/photo.jpg" {
		t.Fatalf("relative path = %q", relativePath)
	}
}

func TestInferWhatsAppMediaMIME(t *testing.T) {
	if got := inferWhatsAppMediaMIME("Media/jenn/voice.opus", "[Audio]"); got != "audio/ogg" {
		t.Fatalf("got %q, want audio/ogg", got)
	}
	if got := inferWhatsAppMediaMIME("Media/jenn/photo.jpg", "[Photo]"); !strings.HasPrefix(got, "image/") {
		t.Fatalf("got %q, want image/*", got)
	}
}

func TestIsRawGroupJIDName(t *testing.T) {
	cases := []struct {
		name string
		jid  string
		want bool
	}{
		// Exact match: stored name is the full JID
		{"16154856400-1585405251@g.us", "16154856400-1585405251@g.us", true},
		// Stored name is just the local part (before @)
		{"16154856400-1585405251", "16154856400-1585405251@g.us", true},
		// Real group subject that happens to contain digits and a hyphen
		{"2023-2024 Reunion", "16154856400-1585405251@g.us", false},
		// Normal group name
		{"Family", "16154856400-1585405251@g.us", false},
		// Empty name
		{"", "16154856400-1585405251@g.us", false},
	}
	for _, tc := range cases {
		got := isRawGroupJIDName(tc.name, tc.jid)
		if got != tc.want {
			t.Errorf("isRawGroupJIDName(%q, %q) = %v, want %v", tc.name, tc.jid, got, tc.want)
		}
	}
}

func TestDeriveGroupName(t *testing.T) {
	cases := []struct {
		name         string
		participants []map[string]string
		want         string
	}{
		{
			name: "display names preferred over phones, sorted",
			participants: []map[string]string{
				{"name": "Bob", "number": "+19998887777"},
				{"name": "+12223334444", "number": "+12223334444"},
				{"name": "Alice", "number": "+1111111111"},
			},
			want: "Alice, Bob",
		},
		{
			name: "falls back to phone numbers when no display names, sorted",
			participants: []map[string]string{
				{"name": "+19998887777", "number": "+19998887777"},
				{"name": "+12223334444", "number": "+12223334444"},
			},
			want: "+12223334444, +19998887777",
		},
		{
			name: "deduplicates names",
			participants: []map[string]string{
				{"name": "Alice", "number": "+1111111111"},
				{"name": "Alice", "number": "+2222222222"},
				{"name": "Bob", "number": "+3333333333"},
			},
			want: "Alice, Bob",
		},
		{
			name: "caps at 5 names with +N more suffix",
			participants: []map[string]string{
				{"name": "Charlie", "number": "+1111111111"},
				{"name": "Alice", "number": "+2222222222"},
				{"name": "Frank", "number": "+3333333333"},
				{"name": "Eve", "number": "+4444444444"},
				{"name": "Bob", "number": "+5555555555"},
				{"name": "Dave", "number": "+6666666666"},
			},
			want: "Alice, Bob, Charlie, Dave, Eve, +1 more",
		},
		{
			name:         "empty participants",
			participants: nil,
			want:         "",
		},
	}
	for _, tc := range cases {
		got := deriveGroupName(tc.participants)
		if got != tc.want {
			t.Errorf("%s: deriveGroupName() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestIsPhoneNumber(t *testing.T) {
	cases := []struct {
		input string
		want  bool
	}{
		{"+12223334444", true},
		{"+19998887777", true},
		{"12223334444", true},
		// Too short (under 7 digits)
		{"1", false},
		{"123", false},
		{"123456", false},
		// Exactly 7 digits (minimum E.164)
		{"1234567", true},
		// Exactly 15 digits (maximum E.164)
		{"123456789012345", true},
		// 16 digits (too long)
		{"1234567890123456", false},
		// Non-numeric
		{"Alice", false},
		{"2023-2024", false},
		{"", false},
	}
	for _, tc := range cases {
		got := isPhoneNumber(tc.input)
		if got != tc.want {
			t.Errorf("isPhoneNumber(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}


func TestLoadChatsGroupNameFallback(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "ChatStorage.sqlite")
	waDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open whatsapp db: %v", err)
	}
	defer waDB.Close()

	if _, err := waDB.Exec(`
		CREATE TABLE ZWACHATSESSION (
			Z_PK INTEGER PRIMARY KEY,
			ZCONTACTJID VARCHAR,
			ZPARTNERNAME VARCHAR,
			ZLASTMESSAGEDATE REAL,
			ZREMOVED INTEGER
		);
		CREATE TABLE ZWAGROUPMEMBER (
			Z_PK INTEGER PRIMARY KEY,
			ZCHATSESSION INTEGER,
			ZMEMBERJID VARCHAR,
			ZCONTACTNAME VARCHAR
		);
		CREATE TABLE ZWAMESSAGE (
			Z_PK INTEGER PRIMARY KEY,
			ZSTANZAID VARCHAR,
			ZTEXT VARCHAR,
			ZMESSAGEDATE REAL,
			ZISFROMME INTEGER,
			ZFROMJID VARCHAR,
			ZPUSHNAME VARCHAR,
			ZCHATSESSION INTEGER,
			ZMEDIAITEM INTEGER
		);
		CREATE TABLE ZWAMEDIAITEM (Z_PK INTEGER PRIMARY KEY, ZMEDIALOCALPATH VARCHAR);
		-- Group with no name (ZPARTNERNAME = raw JID base)
		INSERT INTO ZWACHATSESSION VALUES (1, '16154856400-1585405251@g.us', '16154856400-1585405251', 1000, 0);
		-- Group members
		INSERT INTO ZWAGROUPMEMBER VALUES (1, 1, '15551234567@s.whatsapp.net', 'Alice');
		INSERT INTO ZWAGROUPMEMBER VALUES (2, 1, '15559876543@s.whatsapp.net', 'Bob');
		-- A message so the chat is kept
		INSERT INTO ZWAMESSAGE VALUES (1, 'msg1', 'hello', 1000, 0, '15551234567@s.whatsapp.net', '', 1, NULL);
	`); err != nil {
		t.Fatalf("seed whatsapp db: %v", err)
	}

	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	importer := &WhatsAppNative{DBPath: dbPath, SinceMS: -1}
	result, err := importer.ImportFromDB(store)
	if err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}
	if result.ConversationsCreated != 1 {
		t.Fatalf("ConversationsCreated = %d, want 1", result.ConversationsCreated)
	}

	convs, err := store.ListConversations(10)
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(convs) != 1 {
		t.Fatalf("got %d conversations, want 1", len(convs))
	}

	name := convs[0].Name
	if name == "16154856400-1585405251" || name == "16154856400-1585405251@g.us" {
		t.Errorf("group name is still the raw JID: %q", name)
	}
	if name != "Alice, Bob" {
		t.Errorf("group name = %q, want %q", name, "Alice, Bob")
	}
}

func TestLoadChatsRealSubjectNotOverwritten(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "ChatStorage.sqlite")
	waDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open whatsapp db: %v", err)
	}
	defer waDB.Close()

	if _, err := waDB.Exec(`
		CREATE TABLE ZWACHATSESSION (
			Z_PK INTEGER PRIMARY KEY,
			ZCONTACTJID VARCHAR,
			ZPARTNERNAME VARCHAR,
			ZLASTMESSAGEDATE REAL,
			ZREMOVED INTEGER
		);
		CREATE TABLE ZWAGROUPMEMBER (
			Z_PK INTEGER PRIMARY KEY,
			ZCHATSESSION INTEGER,
			ZMEMBERJID VARCHAR,
			ZCONTACTNAME VARCHAR
		);
		CREATE TABLE ZWAMESSAGE (
			Z_PK INTEGER PRIMARY KEY,
			ZSTANZAID VARCHAR,
			ZTEXT VARCHAR,
			ZMESSAGEDATE REAL,
			ZISFROMME INTEGER,
			ZFROMJID VARCHAR,
			ZPUSHNAME VARCHAR,
			ZCHATSESSION INTEGER,
			ZMEDIAITEM INTEGER
		);
		CREATE TABLE ZWAMEDIAITEM (Z_PK INTEGER PRIMARY KEY, ZMEDIALOCALPATH VARCHAR);
		-- Group with a real subject that contains digits and a hyphen
		INSERT INTO ZWACHATSESSION VALUES (1, '16154856400-1585405251@g.us', '2023-2024 Reunion', 1000, 0);
		INSERT INTO ZWAGROUPMEMBER VALUES (1, 1, '15551234567@s.whatsapp.net', 'Alice');
		INSERT INTO ZWAMESSAGE VALUES (1, 'msg1', 'hello', 1000, 0, '15551234567@s.whatsapp.net', '', 1, NULL);
	`); err != nil {
		t.Fatalf("seed whatsapp db: %v", err)
	}

	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	importer := &WhatsAppNative{DBPath: dbPath, SinceMS: -1}
	if _, err := importer.ImportFromDB(store); err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}

	convs, err := store.ListConversations(10)
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(convs) != 1 {
		t.Fatalf("got %d conversations, want 1", len(convs))
	}

	if got := convs[0].Name; got != "2023-2024 Reunion" {
		t.Errorf("real group subject was overwritten: got %q, want %q", got, "2023-2024 Reunion")
	}
}

func TestWhatsAppNativeImportPreservesUnreadCountAndReadState(t *testing.T) {
	root := t.TempDir()
	waDBPath := filepath.Join(root, "ChatStorage.sqlite")
	waDB, err := sql.Open("sqlite", waDBPath)
	if err != nil {
		t.Fatalf("open whatsapp db: %v", err)
	}
	defer waDB.Close()

	if _, err := waDB.Exec(`
		CREATE TABLE ZWACHATSESSION (
			Z_PK INTEGER PRIMARY KEY,
			ZCONTACTJID VARCHAR,
			ZPARTNERNAME VARCHAR,
			ZLASTMESSAGEDATE REAL,
			ZREMOVED INTEGER
		);
		CREATE TABLE ZWAGROUPMEMBER (
			Z_PK INTEGER PRIMARY KEY,
			ZCHATSESSION INTEGER,
			ZMEMBERJID VARCHAR,
			ZCONTACTNAME VARCHAR
		);
		CREATE TABLE ZWAMESSAGE (
			Z_PK INTEGER PRIMARY KEY,
			ZSTANZAID VARCHAR,
			ZTEXT VARCHAR,
			ZMESSAGEDATE REAL,
			ZISFROMME INTEGER,
			ZFROMJID VARCHAR,
			ZPUSHNAME VARCHAR,
			ZCHATSESSION INTEGER,
			ZMEDIAITEM INTEGER
		);
		CREATE TABLE ZWAMEDIAITEM (Z_PK INTEGER PRIMARY KEY, ZMEDIALOCALPATH VARCHAR);
		INSERT INTO ZWACHATSESSION VALUES (1, '15551234567@s.whatsapp.net', 'Alice Updated', 100, 0);
		INSERT INTO ZWAMESSAGE VALUES (1, 'imported-old-1', 'old message', 100, 0, '15551234567@s.whatsapp.net', 'Alice Updated', 1, NULL);
	`); err != nil {
		t.Fatalf("seed whatsapp db: %v", err)
	}

	storePath := filepath.Join(root, "messages.db")
	store, err := db.New(storePath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const convID = "whatsapp:15551234567@s.whatsapp.net"
	if err := store.SaveConversationMetadata(&db.Conversation{
		ConversationID: convID,
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15551234567"}]`,
		LastMessageTS:  2000000000000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("SaveConversationMetadata: %v", err)
	}
	if err := store.SetConversationFavorite(convID, true); err != nil {
		t.Fatalf("SetConversationFavorite: %v", err)
	}
	if err := store.SetConversationNotificationMode(convID, db.NotificationModeMuted); err != nil {
		t.Fatalf("SetConversationNotificationMode: %v", err)
	}
	for i, id := range []string{"whatsapp:live-unread-1", "whatsapp:live-unread-2"} {
		if err := store.StoreWhatsAppEchoAndDeliveryEvidenceWithUnread(&db.Message{
			MessageID:      id,
			ConversationID: convID,
			Body:           "unread",
			TimestampMS:    2000000000000 + int64(i),
			SourcePlatform: "whatsapp",
		}, true, ""); err != nil {
			t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidenceWithUnread(%s): %v", id, err)
		}
	}

	result, err := (&WhatsAppNative{DBPath: waDBPath, SinceMS: -1}).ImportFromDB(store)
	if err != nil {
		t.Fatalf("ImportFromDB: %v", err)
	}
	if result.ConversationsCreated != 1 || result.MessagesImported != 1 {
		t.Fatalf("unexpected import result: %+v", result)
	}

	convo, err := store.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after import = %d, want 2", convo.UnreadCount)
	}
	if convo.LastMessageTS != 2000000000001 {
		t.Fatalf("LastMessageTS after import = %d, want 2000000000001", convo.LastMessageTS)
	}
	if !convo.IsFavorite || convo.NotificationMode != db.NotificationModeMuted {
		t.Fatalf("local preferences clobbered: favorite=%v notification_mode=%q", convo.IsFavorite, convo.NotificationMode)
	}
	if convo.Name != "Alice Updated" {
		t.Fatalf("Name after import = %q, want %q", convo.Name, "Alice Updated")
	}

	rawDB, err := sql.Open("sqlite", "file:"+storePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()
	var unreadRows int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM whatsapp_read_state WHERE unread = 1`).Scan(&unreadRows); err != nil {
		t.Fatalf("query whatsapp_read_state: %v", err)
	}
	if unreadRows != 2 {
		t.Fatalf("whatsapp_read_state unread=1 rows after import = %d, want 2", unreadRows)
	}

	changed, err := store.ApplyWhatsAppSelfReadReceipt([]string{"whatsapp:live-unread-1", "whatsapp:live-unread-2"})
	if err != nil {
		t.Fatalf("ApplyWhatsAppSelfReadReceipt: %v", err)
	}
	if !changed {
		t.Fatal("expected ApplyWhatsAppSelfReadReceipt to report changed")
	}
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after reading imported chat = %d, want 0", convo.UnreadCount)
	}
}
