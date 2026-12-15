package signallive

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

const (
	keptPhotoAccount = "+15551230000"
	keptPhotoContact = "+15551234567"
	keptPhotoChat    = "signal:" + keptPhotoContact
	keptPhotoTime    = int64(1700000000123)
)

// keptPhoto is a stored message with a photo, and the bridge that receives
// Signal's own copy of that message.
type keptPhoto struct {
	t      *testing.T
	bridge *Bridge
	store  *db.Store
	dbPath string
	id     string
	path   string
	edits  int64
}

// newSentPhoto stores a photo sent from OpenMessage, which keeps its file.
func newSentPhoto(t *testing.T, rowTime int64) *keptPhoto {
	t.Helper()
	k := newKeptPhoto(t)
	path, err := k.bridge.writeLocalAttachmentReader(bytes.NewReader([]byte("my photo")), 8, "photo.png")
	if err != nil {
		t.Fatalf("stage the photo: %v", err)
	}
	k.path, k.id = path, fmt.Sprintf("signal:%d", keptPhotoTime)
	k.save(&db.Message{SenderNumber: keptPhotoAccount, TimestampMS: rowTime, Status: "sent", IsFromMe: true, SourceID: fmt.Sprint(keptPhotoTime)})
	return k
}

// newImportedPhoto stores a photo from someone else that the import of Signal
// Desktop's messages found first.
func newImportedPhoto(t *testing.T) *keptPhoto {
	t.Helper()
	k := newKeptPhoto(t)
	k.path = filepath.Join(t.TempDir(), "desktop-photo")
	if err := os.WriteFile(k.path, []byte("my photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := signalIncomingSourceID(keptPhotoChat, keptPhotoContact, keptPhotoTime, "")
	k.id = "signal:" + source
	k.save(&db.Message{SenderNumber: keptPhotoContact, TimestampMS: keptPhotoTime, Status: "received", SourceID: source})
	return k
}

func newKeptPhoto(t *testing.T) *keptPhoto {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return &keptPhoto{t: t, store: store, dbPath: dbPath, bridge: &Bridge{
		account: keptPhotoAccount, connected: true, configDir: t.TempDir(), store: store, logger: zerolog.Nop(),
	}}
}

func (k *keptPhoto) save(m *db.Message) {
	k.t.Helper()
	m.MessageID, m.ConversationID, m.SourcePlatform = k.id, keptPhotoChat, "signal"
	m.Body, m.MimeType, m.MediaID = "[Photo]", "image/png", encodeSignalLocalAttachmentRef(k.path)
	if err := k.store.UpsertMessage(m); err != nil {
		k.t.Fatalf("store the photo: %v", err)
	}
}

// receive handles Signal's copy of the message, whose photo is a 10-byte JPEG.
func (k *keptPhoto) receive(kind, size string) {
	k.t.Helper()
	attachments := fmt.Sprintf(`"attachments":[{"contentType":"image/jpeg","id":"remote.jpg"%s}]`, size)
	var envelope string
	switch kind {
	case "sent":
		envelope = fmt.Sprintf(`"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"message":"",%s}}`,
			keptPhotoAccount, keptPhotoTime, keptPhotoContact, keptPhotoTime, attachments)
	case "received":
		envelope = fmt.Sprintf(`"source":%q,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":"",%s}`,
			keptPhotoContact, keptPhotoTime, keptPhotoTime, attachments)
	case "sent-edit":
		k.edits++
		editTime := keptPhotoTime + k.edits*60_000
		envelope = fmt.Sprintf(`"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"new caption",%s}}}}`,
			keptPhotoAccount, editTime, keptPhotoContact, editTime, keptPhotoTime, editTime, attachments)
	case "edited":
		k.edits++
		editTime := keptPhotoTime + k.edits*60_000
		envelope = fmt.Sprintf(`"source":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"new caption",%s}}`,
			keptPhotoContact, editTime, keptPhotoTime, editTime, attachments)
	}
	line := fmt.Sprintf(`{"account":%q,"envelope":{%s}}`, keptPhotoAccount, envelope)
	if err := k.bridge.handleReceiveOutput(keptPhotoAccount, []byte(line+"\n")); err != nil {
		k.t.Fatalf("handleReceiveOutput(): %v", err)
	}
}

// download gives signal-cli its copy of the photo, or part of it.
func (k *keptPhoto) download(data string) {
	k.t.Helper()
	storeSignalAttachmentForTest(k.t, k.bridge.configDir, "remote.jpg", data)
}

func (k *keptPhoto) wantKept() *db.Message {
	k.t.Helper()
	msg, err := k.store.GetMessageByID(k.id)
	if err != nil || msg == nil {
		k.t.Fatalf("the message is gone: %v", err)
	}
	data, mime, err := k.bridge.DownloadMedia(msg)
	if err != nil || string(data) != "my photo" || mime != "image/png" {
		k.t.Fatalf("the photo is %q (%s), %v; want the kept copy", data, mime, err)
	}
	return msg
}

func (k *keptPhoto) wantReplaced() {
	k.t.Helper()
	msg, err := k.store.GetMessageByID(k.id)
	if err != nil || msg == nil || msg.MediaID != "signalatt:remote.jpg" || msg.MimeType != "image/jpeg" {
		k.t.Fatalf("message = %+v, %v; want Signal's copy of the photo", msg, err)
	}
}

// Signal's copy of a message replaces a photo we already have only when
// signal-cli has the whole file. It downloads each file once.
func TestSignalKeepsAPhotoUntilSignalCLIHasIt(t *testing.T) {
	for _, kind := range []string{"sent", "received", "edited"} {
		for _, tc := range []struct{ name, file, size string }{
			{"the download failed", "", `,"size":10`},
			{"half a file", "half!", `,"size":10`},
			{"no size and no file", "", ""},
			{"no size and an empty file", " ", ""},
			{"a size of zero and an empty file", " ", `,"size":0`},
		} {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				var k *keptPhoto
				if kind == "sent" {
					k = newSentPhoto(t, keptPhotoTime)
				} else {
					k = newImportedPhoto(t)
				}
				switch tc.file {
				case "":
				case " ":
					k.download("")
				default:
					k.download(tc.file)
				}
				k.receive(kind, tc.size)
				if msg := k.wantKept(); kind == "edited" && msg.Body != "new caption" {
					t.Fatalf("body = %q, want the edit", msg.Body)
				}

				k.download("all of it!")
				k.receive(kind, `,"size":10`)
				k.wantReplaced()
				_, err := os.Stat(k.path)
				if removed := os.IsNotExist(err); removed != (kind == "sent") {
					t.Fatalf("our copy of the photo removed = %v", removed)
				}
			})
		}
	}
}

// The kept file goes only after the message that replaces it is saved.
func TestSignalKeepsASentPhotoWhoseReplacementIsNotSaved(t *testing.T) {
	t.Run("the save is skipped", func(t *testing.T) {
		k := newSentPhoto(t, keptPhotoTime)
		k.download("all of it!")
		raw, err := sql.Open("sqlite", k.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`CREATE TRIGGER skip_update BEFORE UPDATE ON messages BEGIN SELECT RAISE(IGNORE); END`); err != nil {
			t.Fatal(err)
		}
		k.receive("sent", `,"size":10`)
		k.wantKept()
	})
	t.Run("the save fails", func(t *testing.T) {
		k := newSentPhoto(t, keptPhotoTime)
		k.download("all of it!")
		raw, err := sql.Open("sqlite", k.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec(`CREATE TRIGGER full_disk BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
			t.Fatal(err)
		}
		k.receive("sent", `,"size":10`)
		k.wantKept()
		if _, err := raw.Exec(`DROP TRIGGER full_disk`); err != nil {
			t.Fatal(err)
		}
		k.receive("sent", `,"size":10`)
		k.wantReplaced()
	})
}

// Without a size from Signal, signal-cli's file counts once it has any bytes,
// as before. A stored copy whose file has gone doesn't hold it back.
func TestSignalTakesAPhotoOfUnknownSize(t *testing.T) {
	for _, tc := range []struct {
		name string
		gone bool
	}{{"our copy is there", false}, {"our copy has gone", true}} {
		for _, kind := range []string{"sent", "received", "edited"} {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				var k *keptPhoto
				if kind == "sent" {
					k = newSentPhoto(t, keptPhotoTime)
				} else {
					k = newImportedPhoto(t)
				}
				if tc.gone {
					if err := os.Remove(k.path); err != nil {
						t.Fatal(err)
					}
				}
				k.download("all of it!")
				k.receive(kind, "")
				k.wantReplaced()
				if _, err := os.Stat(k.path); kind == "sent" && !os.IsNotExist(err) {
					t.Fatalf("our copy of the sent photo is still there: %v", err)
				}
			})
		}
	}
}

// A photo that signal-cli already has stays when a copy of the message names
// a file it doesn't have.
func TestSignalKeepsSignalCLIsOwnPhoto(t *testing.T) {
	k := newKeptPhoto(t)
	storeSignalAttachmentForTest(t, k.bridge.configDir, "old.jpg", "my photo")
	source := signalIncomingSourceID(keptPhotoChat, keptPhotoContact, keptPhotoTime, "")
	k.id = "signal:" + source
	if err := k.store.UpsertMessage(&db.Message{
		MessageID: k.id, ConversationID: keptPhotoChat, SourcePlatform: "signal", SourceID: source,
		SenderNumber: keptPhotoContact, TimestampMS: keptPhotoTime, Status: "received",
		Body: "[Photo]", MimeType: "image/png", MediaID: "signalatt:old.jpg",
	}); err != nil {
		t.Fatal(err)
	}
	k.receive("received", `,"size":10`)
	if msg := k.wantKept(); msg.MediaID != "signalatt:old.jpg" {
		t.Fatalf("media = %q, want signal-cli's own copy", msg.MediaID)
	}
}

// An edit from my other device that brings the whole photo removes the copy
// kept from the send, once it's saved.
func TestSignalSentEditRemovesTheKeptCopy(t *testing.T) {
	k := newSentPhoto(t, keptPhotoTime)
	k.download("half!")
	k.receive("sent", `,"size":10`)
	k.wantKept()
	k.download("all of it!")
	k.receive("sent-edit", `,"size":10`)
	k.wantReplaced()
	if _, err := os.Stat(k.path); !os.IsNotExist(err) {
		t.Fatalf("our copy of the photo is still there: %v", err)
	}
}

// Two photos I sent seconds apart, found first by the Signal Desktop import,
// each keep their own photo when Signal's copies of them come in.
func TestSignalSentPhotosFromTheImportKeepTheirOwnFiles(t *testing.T) {
	k := newKeptPhoto(t)
	first, second := keptPhotoTime, keptPhotoTime+5_000
	files := map[int64]string{}
	for _, at := range []int64{first, second} {
		path := filepath.Join(t.TempDir(), "desktop-photo")
		if err := os.WriteFile(path, []byte(fmt.Sprintf("photo %d", at)), 0o600); err != nil {
			t.Fatal(err)
		}
		files[at] = path
		id := localOutgoingMessageID(keptPhotoChat, at, "")
		if err := k.store.UpsertMessage(&db.Message{
			MessageID: id, ConversationID: keptPhotoChat, SourcePlatform: "signal", SourceID: strings.TrimPrefix(id, "signal:"),
			SenderNumber: keptPhotoAccount, TimestampMS: at, Status: "sent", IsFromMe: true,
			Body: "[Photo]", MimeType: "image/png", MediaID: encodeSignalLocalAttachmentRef(path),
		}); err != nil {
			t.Fatal(err)
		}
	}
	storeSignalAttachmentForTest(t, k.bridge.configDir, "first.jpg", "all of it!")
	for _, at := range []int64{first, second} {
		line := fmt.Sprintf(`{"account":%q,"envelope":{"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"message":"","attachments":[{"contentType":"image/jpeg","id":"%d.jpg","size":10}]}}}}`,
			keptPhotoAccount, keptPhotoAccount, at, keptPhotoContact, at, at)
		if at == first {
			line = strings.Replace(line, fmt.Sprintf(`"%d.jpg"`, at), `"first.jpg"`, 1)
		}
		if err := k.bridge.handleReceiveOutput(keptPhotoAccount, []byte(line+"\n")); err != nil {
			t.Fatal(err)
		}
	}
	got, err := k.store.GetMessageByID(localOutgoingMessageID(keptPhotoChat, first, ""))
	if err != nil || got == nil || got.MediaID != "signalatt:first.jpg" {
		t.Fatalf("first photo = %+v, %v; want Signal's copy of it", got, err)
	}
	got, err = k.store.GetMessageByID(localOutgoingMessageID(keptPhotoChat, second, ""))
	if err != nil || got == nil {
		t.Fatalf("second photo is gone: %v", err)
	}
	if data, _, err := k.bridge.DownloadMedia(got); err != nil || string(data) != fmt.Sprintf("photo %d", second) {
		t.Fatalf("second photo shows %q, %v; want its own", data, err)
	}
}

// The Signal Desktop import names a message of mine this way.
// TestSignalDesktopIDOfMyMessage in internal/importer pins the same ID.
func TestSignalImportedMessageIDOfMine(t *testing.T) {
	const want = "signal:local:ff9f0accc4bd325d662c082170f55eea5c1f550d"
	if got := localOutgoingMessageID("signal:+15551234567", 1700000000123, "[Photo]"); got != want {
		t.Fatalf("ID = %q, want %q", got, want)
	}
}
