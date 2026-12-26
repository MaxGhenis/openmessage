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
	for _, kind := range []string{"sent", "received"} {
		for _, tc := range []struct{ name, file, size string }{
			{"the download failed", "", `,"size":10`},
			{"half a file", "half!", `,"size":10`},
			{"no size and no file", "", ""},
			{"no size and an empty file", " ", ""},
			{"a size of zero and an empty file", " ", `,"size":0`},
		} {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				k := newPhotoFor(t, kind)
				switch tc.file {
				case "":
				case " ":
					k.download("")
				default:
					k.download(tc.file)
				}
				k.receive(kind, tc.size)
				k.wantKept()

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

// newPhotoFor stores the photo that a message of this kind is a copy of.
func newPhotoFor(t *testing.T, kind string) *keptPhoto {
	t.Helper()
	if strings.HasPrefix(kind, "sent") {
		return newSentPhoto(t, keptPhotoTime)
	}
	return newImportedPhoto(t)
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
			for _, size := range []string{"", `,"size":0`} {
				t.Run(kind+", "+tc.name+", size "+size, func(t *testing.T) {
					k := newPhotoFor(t, kind)
					if tc.gone {
						if err := os.Remove(k.path); err != nil {
							t.Fatal(err)
						}
					}
					k.download("all of it!")
					k.receive(kind, size)
					k.wantReplaced()
					if _, err := os.Stat(k.path); kind == "sent" && !os.IsNotExist(err) {
						t.Fatalf("our copy of the sent photo is still there: %v", err)
					}
				})
			}
		}
	}
}

// A stored copy whose file has gone doesn't hold back signal-cli's, even
// before signal-cli has it, so a file put back later is found, as before.
func TestSignalDropsAKeptCopyThatHasGone(t *testing.T) {
	for _, kind := range []string{"sent", "received"} {
		for _, how := range []string{"removed", "emptied", "a folder", "no reference"} {
			t.Run(kind+", "+how, func(t *testing.T) {
				var k *keptPhoto
				if how == "no reference" {
					k = newPhotoWithoutReference(t, kind)
				} else {
					k = newPhotoFor(t, kind)
				}
				var err error
				switch how {
				case "removed":
					err = os.Remove(k.path)
				case "emptied":
					err = os.WriteFile(k.path, nil, 0o600)
				case "a folder":
					if err = os.Remove(k.path); err == nil {
						err = os.Mkdir(k.path, 0o700)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				k.receive(kind, `,"size":10`)
				k.wantReplaced()
			})
		}
	}
}

// newPhotoWithoutReference stores the message of this kind with no reference
// to its photo, as when Signal Desktop no longer had the file at import.
func newPhotoWithoutReference(t *testing.T, kind string) *keptPhoto {
	t.Helper()
	k := newKeptPhoto(t)
	if strings.HasPrefix(kind, "sent") {
		k.id = fmt.Sprintf("signal:%d", keptPhotoTime)
		k.save(&db.Message{SenderNumber: keptPhotoAccount, TimestampMS: keptPhotoTime, Status: "sent", IsFromMe: true, SourceID: fmt.Sprint(keptPhotoTime)})
		return k
	}
	source := signalIncomingSourceID(keptPhotoChat, keptPhotoContact, keptPhotoTime, "")
	k.id = "signal:" + source
	k.save(&db.Message{SenderNumber: keptPhotoContact, TimestampMS: keptPhotoTime, Status: "received", SourceID: source})
	return k
}

// A copy of the message that names another of signal-cli's files switches to
// it, as on main, even before signal-cli has it: only a copy that isn't
// signal-cli's own is kept.
func TestSignalSwitchesBetweenSignalCLIsOwnPhotos(t *testing.T) {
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
	k.wantReplaced()
}

// A stored reference that can't be checked stays when signal-cli's download
// failed: another kind of reference, or a file whose folder can't be read.
func TestSignalKeepsAPhotoItCantCheck(t *testing.T) {
	t.Run("a v2 blob", func(t *testing.T) {
		k := newImportedPhoto(t)
		if err := k.store.UpsertMessage(&db.Message{
			MessageID: k.id, ConversationID: keptPhotoChat, SourcePlatform: "signal", SourceID: strings.TrimPrefix(k.id, "signal:"),
			SenderNumber: keptPhotoContact, TimestampMS: keptPhotoTime, Status: "received",
			Body: "[Photo]", MimeType: "image/png", MediaID: "v2blob:0123abcd",
		}); err != nil {
			t.Fatal(err)
		}
		k.receive("received", `,"size":10`)
		if msg, err := k.store.GetMessageByID(k.id); err != nil || msg == nil || msg.MediaID != "v2blob:0123abcd" {
			t.Fatalf("message = %+v, %v; want the v2 blob kept", msg, err)
		}
	})
	t.Run("a folder it can't read", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads any folder")
		}
		k := newImportedPhoto(t)
		dir := filepath.Dir(k.path)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		k.receive("received", `,"size":10`)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		k.wantKept()
	})
}

// A transcript replayed after newer messages still finds the message it's a
// copy of, and keeps its photo until signal-cli has the file.
func TestSignalKeepsASentPhotoBehindNewerMessages(t *testing.T) {
	k := newSentPhoto(t, keptPhotoTime)
	for i := int64(1); i <= 30; i++ {
		if err := k.store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:%d", keptPhotoTime+i*1_000), ConversationID: keptPhotoChat, SourcePlatform: "signal",
			SenderNumber: keptPhotoContact, TimestampMS: keptPhotoTime + i*1_000, Status: "received", Body: fmt.Sprintf("reply %d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	k.receive("sent", `,"size":10`)
	k.wantKept()
}

// An edit switches to signal-cli's copy whether or not it has the file, as on
// main. It never removes the file we kept.
func TestSignalEditsSwitchPhotosAsBefore(t *testing.T) {
	for _, kind := range []string{"sent-edit", "edited"} {
		for _, file := range []string{"", "all of it!"} {
			t.Run(fmt.Sprintf("%s, downloaded %v", kind, file != ""), func(t *testing.T) {
				k := newPhotoFor(t, kind)
				if file != "" {
					k.download(file)
				}
				k.receive(kind, `,"size":10`)
				k.wantReplaced()
				if msg, err := k.store.GetMessageByID(k.id); err != nil || msg.Body != "new caption" {
					t.Fatalf("message = %+v, %v; want the edit", msg, err)
				}
				if _, err := os.Stat(k.path); err != nil {
					t.Fatalf("our copy of the photo removed: %v", err)
				}
			})
		}
	}
}

// An edit whose own message isn't stored leaves a nearby photo of mine alone.
// The next copy of my message then keeps it too, and my own edit of it names
// its own file, as on main. The file I kept stays on disk.
func TestSignalEditOfAnotherMessageNearMyPhoto(t *testing.T) {
	other, editTime := keptPhotoTime+5_000, keptPhotoTime+60_000
	another := fmt.Sprintf(`{"account":%q,"envelope":{"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"other caption","attachments":[{"contentType":"image/jpeg","id":"other.jpg","size":10}]}}}}}}`,
		keptPhotoAccount, keptPhotoAccount, editTime, keptPhotoContact, editTime, other, editTime)
	for _, next := range []struct{ name, line, media, body string }{
		{"then its own copy", fmt.Sprintf(`{"account":%q,"envelope":{"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"message":"","attachments":[{"contentType":"image/jpeg","id":"mine.jpg","size":10}]}}}}`,
			keptPhotoAccount, keptPhotoAccount, keptPhotoTime, keptPhotoContact, keptPhotoTime), "", ""},
		{"then its own edit", fmt.Sprintf(`{"account":%q,"envelope":{"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"my caption","attachments":[{"contentType":"image/jpeg","id":"mine2.jpg","size":10}]}}}}}}`,
			keptPhotoAccount, keptPhotoAccount, editTime+10_000, keptPhotoContact, editTime+10_000, keptPhotoTime, editTime+10_000), "signalatt:mine2.jpg", "my caption"},
	} {
		t.Run(next.name, func(t *testing.T) {
			k := newSentPhoto(t, keptPhotoTime)
			storeSignalAttachmentForTest(t, k.bridge.configDir, "other.jpg", "all of it!")
			for _, step := range []struct{ line, media, body string }{{another, "", ""}, {next.line, next.media, next.body}} {
				if err := k.bridge.handleReceiveOutput(keptPhotoAccount, []byte(step.line+"\n")); err != nil {
					t.Fatal(err)
				}
				msg, err := k.store.GetMessageByID(k.id)
				media := firstNonEmpty(step.media, encodeSignalLocalAttachmentRef(k.path))
				if err != nil || msg == nil || msg.MediaID != media {
					t.Fatalf("message = %+v, %v; want %s", msg, err, media)
				}
				if step.body != "" && msg.Body != step.body {
					t.Fatalf("caption = %q, want %q", msg.Body, step.body)
				}
			}
			if _, err := os.Stat(k.path); err != nil {
				t.Fatalf("the file I kept was removed: %v", err)
			}
		})
	}
}

// A message of mine in another chat, sent in the same millisecond, is another
// message, so Signal's copy of it leaves this photo's file alone.
func TestSignalSentPhotoInAnotherChatAtTheSameTime(t *testing.T) {
	k := newSentPhoto(t, keptPhotoTime)
	storeSignalAttachmentForTest(t, k.bridge.configDir, "other.jpg", "all of it!")
	line := fmt.Sprintf(`{"account":%q,"envelope":{"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"message":"","attachments":[{"contentType":"image/jpeg","id":"other.jpg","size":10}]}}}}`,
		keptPhotoAccount, keptPhotoAccount, keptPhotoTime, "+15559876543", keptPhotoTime)
	if err := k.bridge.handleReceiveOutput(keptPhotoAccount, []byte(line+"\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(k.path); err != nil {
		t.Fatalf("the other chat's message removed this photo's file: %v", err)
	}
}

// A photo of mine whose caption I edited before the import doesn't match
// Signal's copy, which has the first caption, so that copy is saved on its own,
// as on main. The import keeps its caption and its photo.
func TestSignalEditedImportIsMatchedAsBefore(t *testing.T) {
	k := newKeptPhoto(t)
	k.path = filepath.Join(t.TempDir(), "desktop-photo")
	if err := os.WriteFile(k.path, []byte("my photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	k.id = localOutgoingMessageID(keptPhotoChat, keptPhotoTime, "")
	if err := k.store.UpsertMessage(&db.Message{
		MessageID: k.id, ConversationID: keptPhotoChat, SourcePlatform: "signal", SourceID: strings.TrimPrefix(k.id, "signal:"),
		SenderNumber: keptPhotoAccount, TimestampMS: keptPhotoTime, Status: "sent", IsFromMe: true,
		Body: "short", MimeType: "image/png", MediaID: encodeSignalLocalAttachmentRef(k.path),
	}); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"account":%q,"envelope":{"source":%q,"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":%q,"timestamp":%d,"message":"the first caption","attachments":[{"contentType":"image/jpeg","id":"remote.jpg","size":10}]}}}}`,
		keptPhotoAccount, keptPhotoAccount, keptPhotoTime, keptPhotoContact, keptPhotoTime)
	if err := k.bridge.handleReceiveOutput(keptPhotoAccount, []byte(line+"\n")); err != nil {
		t.Fatal(err)
	}
	msgs, err := k.store.GetMessagesByConversation(keptPhotoChat, 10)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("messages = %d, %v; want the import and Signal's copy", len(msgs), err)
	}
	if msg := k.wantKept(); msg.Body != "short" {
		t.Fatalf("body = %q, want the edited caption", msg.Body)
	}
}

// Two photos I sent seconds apart, found first by the Signal Desktop import,
// are matched to Signal's copies of them as on main: to the newest message
// with the same text within 15 seconds, which can be the other photo. No copy
// is saved on its own, and neither of the import's files is removed.
func TestSignalSentPhotosFromTheImportAreMatchedAsBefore(t *testing.T) {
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
	if msgs, err := k.store.GetMessagesByConversation(keptPhotoChat, 10); err != nil || len(msgs) != 2 {
		t.Fatalf("messages = %d, %v; want the two imported photos", len(msgs), err)
	}
	for at, path := range files {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the import's file for %d was removed: %v", at, err)
		}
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
