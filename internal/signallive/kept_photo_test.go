package signallive

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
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
			{"an unknown size", "all of it!", ""},
		} {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				var k *keptPhoto
				if kind == "sent" {
					k = newSentPhoto(t, keptPhotoTime)
				} else {
					k = newImportedPhoto(t)
				}
				if tc.file != "" {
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
	t.Run("the stored message has a later edit", func(t *testing.T) {
		k := newSentPhoto(t, keptPhotoTime+500)
		k.download("all of it!")
		msg, err := k.store.GetMessageByID(k.id)
		if err != nil {
			t.Fatal(err)
		}
		msg.Body, msg.Edited = "new caption", true
		if err := k.store.UpsertSignalMessage(msg, keptPhotoTime+60_000); err != nil {
			t.Fatal(err)
		}
		k.receive("sent", `,"size":10`)
		k.wantKept()
	})
}
