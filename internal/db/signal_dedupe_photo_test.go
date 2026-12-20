package db

import (
	"path/filepath"
	"testing"
)

// The cleanup at startup keeps one of several copies of a Signal message. The
// photo can be on a copy that it removes, and replies can link to one.
func TestStartupKeepsThePhotoAndRepliesOfADuplicateSignalMessage(t *testing.T) {
	row := func(id, body string, edited bool, media string) Message {
		m := Message{MessageID: "signal:" + id, Body: body, Edited: edited}
		if media != "" {
			m.MediaID, m.MimeType, m.DecryptionKey = media, "type of "+media, "key of "+media
		}
		return m
	}
	for _, tc := range []struct {
		name            string
		stored          []Message
		wantID, wantPic string
	}{
		{"on the copy that goes", []Message{row("a", "[Photo]", false, ""), row("b", "[Photo]", false, "photo")}, "signal:a", "photo"},
		{"on the original of an edited caption", []Message{row("a", "old caption", false, "photo"), row("b", "new", true, "")}, "signal:b", "photo"},
		{"on both", []Message{row("a", "[Photo]", false, "first"), row("b", "[Photo]", false, "second")}, "signal:a", "first"},
		{"on two copies that go", []Message{row("a", "longest", false, ""), row("b", "long", false, "best"), row("c", "lon", false, "other")}, "signal:a", "best"},
		{"on two copies that go, worst first", []Message{row("a", "lon", false, "other"), row("b", "long", false, "best"), row("c", "longest", false, "")}, "signal:c", "best"},
		{"only on the worst of three", []Message{row("a", "longest", false, ""), row("b", "long", false, ""), row("c", "lon", false, "photo")}, "signal:a", "photo"},
		{"on the original, and the edit has a type but no file", []Message{row("a", "old caption", false, "photo"), {MessageID: "signal:b", Body: "new", Edited: true, MimeType: "image/jpeg"}}, "signal:b", "photo"},
		{"on none", []Message{row("a", "hello", false, ""), row("b", "hello", false, "")}, "signal:a", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "messages.db")
			store, err := New(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { store.Close() }()
			save := func(m Message) {
				t.Helper()
				if m.SourcePlatform == "" {
					m.SourcePlatform = "signal"
				}
				if err := store.UpsertMessage(&m); err != nil {
					t.Fatal(err)
				}
			}
			for i, m := range tc.stored {
				m.ConversationID, m.SenderNumber, m.TimestampMS = "signal:chat", "+1555", 1700000000123
				save(m)
				save(Message{MessageID: "reply to " + m.MessageID, ConversationID: "signal:chat", SenderNumber: "+1666", TimestampMS: 1700000001000 + int64(i), ReplyToID: m.MessageID})
			}
			// Each of these differs from the duplicates in one way, and has no photo.
			others := []Message{
				{MessageID: "other chat", ConversationID: "signal:other", SenderNumber: "+1555", TimestampMS: 1700000000123},
				{MessageID: "other sender", ConversationID: "signal:chat", SenderNumber: "+1666", TimestampMS: 1700000000123},
				{MessageID: "other time", ConversationID: "signal:chat", SenderNumber: "+1555", TimestampMS: 1700000000124},
				{MessageID: "other app", ConversationID: "signal:chat", SenderNumber: "+1555", TimestampMS: 1700000000123, SourcePlatform: "whatsapp"},
			}
			for _, m := range others {
				m.Body = "text"
				save(m)
			}
			// A message of its own in the same chat, with its own photo.
			alone := row("alone", "text", false, "alone")
			alone.ConversationID, alone.SenderNumber, alone.TimestampMS = "signal:chat", "+1555", 1700000000999
			alone.ReplyToID = "other time"
			save(alone)

			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if store, err = New(path); err != nil {
				t.Fatal(err)
			}
			for _, m := range tc.stored {
				if reply, err := store.GetMessageByID("reply to " + m.MessageID); err != nil || reply == nil || reply.ReplyToID != tc.wantID {
					t.Fatalf("the reply to %s = %+v, %v, want a link to %s", m.MessageID, reply, err, tc.wantID)
				}
				got, err := store.GetMessageByID(m.MessageID)
				if err != nil {
					t.Fatal(err)
				}
				if (got != nil) != (m.MessageID == tc.wantID) {
					t.Fatalf("%s kept = %v, want only %s", m.MessageID, got != nil, tc.wantID)
				}
				if got == nil {
					continue
				}
				want := row("", "", false, tc.wantPic)
				if got.MediaID != want.MediaID || got.MimeType != want.MimeType || got.DecryptionKey != want.DecryptionKey || got.Body != m.Body {
					t.Fatalf("kept %+v, want its own text and the photo %q", got, tc.wantPic)
				}
			}
			for _, m := range others {
				got, err := store.GetMessageByID(m.MessageID)
				if err != nil || got == nil || got.MediaID != "" || got.MimeType != "" {
					t.Fatalf("%s = %+v, %v; want it unchanged", m.MessageID, got, err)
				}
			}
			if got, err := store.GetMessageByID(alone.MessageID); err != nil || got == nil || got.MediaID != "alone" || got.MimeType != alone.MimeType || got.ReplyToID != alone.ReplyToID {
				t.Fatalf("the message on its own = %+v, %v; want its own photo and link", got, err)
			}
		})
	}
}

// Startup duplicate cleanup must not redirect a reply onto a different Signal
// send that only shares TimestampMS (e.g., an earlier outgoing signal:<T1>
// confirmed at T2 colliding with signal:<T2>, or a received:-only row).
func TestStartupDoesNotRedirectRepliesAcrossIncompatibleSignalSends(t *testing.T) {
	const (
		chat   = "signal:+1555"
		sender = "+15551230000"
		t2     = int64(1700000004000)
	)
	for _, tc := range []struct {
		name              string
		rows              []Message
		replyTarget       string
		wantRedirect      string
		wantSurvive       []string
		wantDeleted       []string
		wantSurvivorReply map[string]string
	}{
		{
			name: "earlier confirmed send survives alongside newer send at same stored timestamp",
			rows: []Message{
				{MessageID: "signal:1700000000000", Body: "short", TimestampMS: t2, IsFromMe: true},
				{MessageID: "signal:1700000004000", Body: "longer newer send", TimestampMS: t2, IsFromMe: true},
			},
			replyTarget:  "signal:1700000000000",
			wantRedirect: "signal:1700000000000",
			wantSurvive:  []string{"signal:1700000000000", "signal:1700000004000"},
		},
		{
			name: "newer send survives alongside earlier confirmed send at same stored timestamp",
			rows: []Message{
				{MessageID: "signal:1700000000000", Body: "longer earlier send", TimestampMS: t2, IsFromMe: true},
				{MessageID: "signal:1700000004000", Body: "short", TimestampMS: t2, IsFromMe: true},
			},
			replyTarget:  "signal:1700000004000",
			wantRedirect: "signal:1700000004000",
			wantSurvive:  []string{"signal:1700000000000", "signal:1700000004000"},
		},
		{
			name: "received-only row does not compete with or delete sent row at same timestamp",
			rows: []Message{
				{MessageID: "signal:local:rec", SourceID: "received:local:rec", Body: "much longer received-only body", TimestampMS: t2, IsFromMe: true},
				{MessageID: "signal:1700000004000", Body: "short real send", TimestampMS: t2, IsFromMe: true},
			},
			replyTarget:  "signal:1700000004000",
			wantRedirect: "signal:1700000004000",
			wantSurvive:  []string{"signal:local:rec", "signal:1700000004000"},
		},
		{
			name: "compatible local hash copy redirects to matching numeric send ID",
			rows: []Message{
				{MessageID: "signal:local:same", SourceID: "local:same", Body: "short", TimestampMS: t2, IsFromMe: true},
				{MessageID: "signal:1700000004000", Body: "longer same send", TimestampMS: t2, IsFromMe: true},
			},
			replyTarget:  "signal:local:same",
			wantRedirect: "signal:1700000004000",
			wantSurvive:  []string{"signal:1700000004000"},
			wantDeleted:  []string{"signal:local:same"},
		},
		{
			name: "surviving row pointing to its discarded duplicate clears link instead of self-linking",
			rows: []Message{
				{MessageID: "signal:local:same", SourceID: "local:same", Body: "short", TimestampMS: t2, IsFromMe: true},
				{MessageID: "signal:1700000004000", Body: "longer same send", TimestampMS: t2, IsFromMe: true, ReplyToID: "signal:local:same"},
			},
			replyTarget:       "signal:local:same",
			wantRedirect:      "signal:1700000004000",
			wantSurvive:       []string{"signal:1700000004000"},
			wantDeleted:       []string{"signal:local:same"},
			wantSurvivorReply: map[string]string{"signal:1700000004000": ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "messages.db")
			store, err := New(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { store.Close() }()

			for _, m := range tc.rows {
				m.ConversationID = chat
				m.SenderNumber = sender
				m.SourcePlatform = "signal"
				if err := store.UpsertMessage(&m); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.UpsertMessage(&Message{
				MessageID:      "signal:reply",
				ConversationID: chat,
				SenderNumber:   "+1666",
				Body:           "reply",
				TimestampMS:    t2 + 1000,
				ReplyToID:      tc.replyTarget,
				SourcePlatform: "signal",
			}); err != nil {
				t.Fatal(err)
			}

			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if store, err = New(path); err != nil {
				t.Fatal(err)
			}
			reply, err := store.GetMessageByID("signal:reply")
			if err != nil || reply == nil {
				t.Fatalf("reply = %+v, %v", reply, err)
			}
			if reply.ReplyToID != tc.wantRedirect {
				t.Fatalf("reply.ReplyToID = %q, want %q", reply.ReplyToID, tc.wantRedirect)
			}
			for _, id := range tc.wantSurvive {
				got, err := store.GetMessageByID(id)
				if err != nil || got == nil {
					t.Fatalf("expected %s to survive startup dedupe: got=%+v, err=%v", id, got, err)
				}
				if got.ReplyToID == got.MessageID {
					t.Fatalf("surviving row %s self-linked after dedupe: ReplyToID=%q", id, got.ReplyToID)
				}
				if wantReply, ok := tc.wantSurvivorReply[id]; ok && got.ReplyToID != wantReply {
					t.Fatalf("surviving row %s ReplyToID = %q, want %q", id, got.ReplyToID, wantReply)
				}
			}
			for _, id := range tc.wantDeleted {
				if got, err := store.GetMessageByID(id); err != nil || got != nil {
					t.Fatalf("expected %s to be deleted by startup dedupe: got=%+v, err=%v", id, got, err)
				}
			}
		})
	}
}

func TestDedupeSignalMessagesPreservesDiscardedDuplicateReplyLink(t *testing.T) {
	const thread = "signal:+15551234567"
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{
			MessageID: "signal:parent", ConversationID: thread, SenderNumber: "+15551234567",
			Body: "parent", TimestampMS: 1700000000000, SourcePlatform: "signal", SourceID: "parent",
		},
		// Shorter local copy carries valid ReplyToID; longer numeric copy wins dedupe without one.
		{
			MessageID: "signal:local:short", ConversationID: thread, SenderNumber: "+15551230000",
			Body: "short", TimestampMS: 1700000005000, IsFromMe: true, ReplyToID: "signal:parent",
			SourcePlatform: "signal", SourceID: "local:short",
		},
		{
			MessageID: "signal:1700000005000", ConversationID: thread, SenderNumber: "+15551230000",
			Body: "longer surviving numeric copy", TimestampMS: 1700000005000, IsFromMe: true,
			ReplyToID:      "signal:deleted-dangling-parent",
			SourcePlatform: "signal", SourceID: "1700000005000",
		},
		// Drifted composite fallback (sent at 1700000001000, confirmed at 1700000008000)
		// must survive alongside a longer genuine send at 1700000008000.
		{
			MessageID: "signal:1700000001000:abcd1234abcd1234abcd1234abcd1234abcd1234", ConversationID: thread, SenderNumber: "+15551230000",
			Body: "short drifted composite", TimestampMS: 1700000008000, IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700000001000:abcd1234abcd1234abcd1234abcd1234abcd1234",
		},
		{
			MessageID: "signal:1700000008000", ConversationID: thread, SenderNumber: "+15551230000",
			Body: "longer genuine send at 8000", TimestampMS: 1700000008000, IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700000008000",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	kept, err := store.GetMessageByID("signal:1700000005000")
	if err != nil || kept == nil {
		t.Fatalf("surviving row = %+v, %v", kept, err)
	}
	if kept.ReplyToID != "signal:parent" {
		t.Fatalf("surviving row ReplyToID = %q, want %q", kept.ReplyToID, "signal:parent")
	}
	if gone, err := store.GetMessageByID("signal:local:short"); err != nil || gone != nil {
		t.Fatalf("discarded copy still present: %+v, %v", gone, err)
	}
	if comp, err := store.GetMessageByID("signal:1700000001000:abcd1234abcd1234abcd1234abcd1234abcd1234"); err != nil || comp == nil {
		t.Fatalf("drifted composite fallback was wrongly deduped: %+v, %v", comp, err)
	}
	if gen8, err := store.GetMessageByID("signal:1700000008000"); err != nil || gen8 == nil {
		t.Fatalf("genuine send at 8000 missing: %+v, %v", gen8, err)
	}
}
