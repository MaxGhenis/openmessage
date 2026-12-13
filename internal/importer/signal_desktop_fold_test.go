package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

// The fold tests reuse the Desktop harness's account and peer. foldSentAt is
// the timestamp Signal gave the message under test.
const (
	foldConversation = desktopReactionConversation
	foldSentAt       = desktopReactionSentAt
)

func newFoldStore(t *testing.T) *db.Store {
	t.Helper()
	return openFoldStore(t, filepath.Join(t.TempDir(), "messages.db"))
}

func openFoldStore(t *testing.T, path string) *db.Store {
	t.Helper()
	store, err := db.New(path)
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: foldConversation, Name: "Peer", SourcePlatform: "signal", Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	return store
}

// desktopText is an outgoing text as Signal Desktop's archive holds it.
func desktopText(sentAt int64, body string) signalDesktopMessageRow {
	return signalDesktopMessageRow{
		ID: fmt.Sprintf("desktop-%d", sentAt), ConversationID: "priv-peer", Type: "outgoing", Body: body, SentAt: sentAt,
	}
}

// scanDesktop runs one Signal Desktop scan over rows, named as the app's
// 30-second scan names the account holder.
func scanDesktop(t *testing.T, store *db.Store, rows ...signalDesktopMessageRow) *ImportResult {
	t.Helper()
	return scanDesktopAs(t, store, "Max", rows...)
}

func scanDesktopAs(t *testing.T, store *db.Store, name string, rows ...signalDesktopMessageRow) *ImportResult {
	t.Helper()
	supportDir := stubSignalDesktopExport(t, signalDesktopExport{
		Conversations: []signalDesktopConversationRow{
			{ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: desktopReactionPeer},
			{ID: "group-row", Type: "group", Name: "Group", GroupID: "group-1"},
		},
		Messages: rows,
	})
	result, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: name, MyAddress: desktopReactionAccount, SinceMS: -1,
	}).ImportFromDB(store)
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", result, err)
	}
	return result
}

func desktopRowID(conversationID string, sentAt int64) string {
	id, _ := signalDesktopMessageIDs(conversationID, "", sentAt, "", true)
	return id
}

func canonicalRowID(sentAt int64) string { return "signal:" + strconv.FormatInt(sentAt, 10) }

// storeAppSend stores the message (*signallive.Bridge).SendText returns.
func storeAppSend(t *testing.T, store *db.Store, conversationID, body string, sentAt int64) {
	t.Helper()
	remoteID := strconv.FormatInt(sentAt, 10)
	if err := store.RecordOutgoingMessage(&db.Message{
		MessageID: "signal:" + remoteID, ConversationID: conversationID, SenderName: "Me", SenderNumber: desktopReactionAccount,
		Body: body, TimestampMS: sentAt, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: remoteID,
	}, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage: %v", err)
	}
}

func storedMessageIDs(t *testing.T, store *db.Store, conversationID string) []string {
	t.Helper()
	rows, err := store.GetMessagesByConversation(conversationID, 100)
	if err != nil {
		t.Fatalf("GetMessagesByConversation: %v", err)
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.MessageID)
	}
	slices.Sort(ids)
	return ids
}

func wantStoredIDs(t *testing.T, store *db.Store, conversationID, when string, want ...string) {
	t.Helper()
	want = slices.Sorted(slices.Values(want))
	if got := storedMessageIDs(t, store, conversationID); !slices.Equal(got, want) {
		t.Fatalf("rows %s = %v, want %v", when, got, want)
	}
}

// The app's row comes first: Desktop's copy joins it, and the same text sent
// four seconds earlier keeps its own row.
func TestCanonicalSendTextDesktopSyncIdempotency(t *testing.T) {
	store := newFoldStore(t)
	storeAppSend(t, store, foldConversation, "ok", foldSentAt)
	for run, want := range []ImportResult{{MessagesImported: 1, MessagesDuplicate: 1}, {MessagesDuplicate: 2}} {
		result := scanDesktop(t, store, desktopText(foldSentAt-4_000, "ok"), desktopText(foldSentAt, "ok"))
		if !reflect.DeepEqual(*result, want) {
			t.Fatalf("scan %d = %+v, want %+v", run+1, *result, want)
		}
		wantStoredIDs(t, store, foldConversation, fmt.Sprintf("after scan %d", run+1),
			desktopRowID(foldConversation, foldSentAt-4_000), canonicalRowID(foldSentAt))
	}
}

// Way b, legacy send: a Desktop scan stores the message before SendText's
// caller does.
func TestSignalDesktopImportFoldsDesktopRowIntoAppSend(t *testing.T) {
	store := newFoldStore(t)
	scanDesktop(t, store, desktopText(foldSentAt, "on my way"))
	storeAppSend(t, store, foldConversation, "on my way", foldSentAt)

	scanDesktop(t, store, desktopText(foldSentAt, "on my way"))
	wantStoredIDs(t, store, foldConversation, "after the scan", canonicalRowID(foldSentAt))
}

// Way b, v2 send: the projector stores the app's row with no sender and with
// the outbox's time, so not even the store-open cleanup joins the pair.
func TestSignalDesktopImportFoldsDesktopRowIntoV2Send(t *testing.T) {
	store := newFoldStore(t)
	scanDesktop(t, store, desktopText(foldSentAt, "on my way"))
	projectV2Send(t, store, "on my way", foldSentAt)
	projected, err := store.GetMessageByID(canonicalRowID(foldSentAt))
	if err != nil || projected == nil || projected.SenderNumber != "" || projected.TimestampMS == foldSentAt {
		t.Fatalf("projected row = %+v, %v; want one with no sender and the outbox's time", projected, err)
	}

	scanDesktop(t, store, desktopText(foldSentAt, "on my way"))
	wantStoredIDs(t, store, foldConversation, "after the scan", canonicalRowID(foldSentAt))
	kept, err := store.GetMessageByID(canonicalRowID(foldSentAt))
	if err != nil || kept == nil || kept.TimestampMS != foldSentAt || kept.SenderNumber != desktopReactionAccount {
		t.Fatalf("kept row = %+v, %v; want Signal's time and the account as sender", kept, err)
	}
}

// projectV2Send sends body through the v2 service over a scripted Signal
// account that answers with sentAt, and lets the real projector store it.
func projectV2Send(t *testing.T, legacy *db.Store, body string, sentAt int64) {
	t.Helper()
	v2, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("open v2 store: %v", err)
	}
	t.Cleanup(func() { v2.Close() })
	accountID, conversationID, err := v2wire.MirrorConversation(legacy, v2, foldConversation)
	if err != nil {
		t.Fatalf("MirrorConversation: %v", err)
	}
	signal := scripted.New(accountID, bridge.PlatformSignal)
	signal.EnqueueTextResult(bridge.SendResult{RemoteMessageID: strconv.FormatInt(sentAt, 10)})
	registry := bridge.NewRegistry()
	if err := registry.Register(signal); err != nil {
		t.Fatalf("Register: %v", err)
	}
	service, err := messaging.NewMessageService(v2, registry, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatalf("NewMessageService: %v", err)
	}
	if _, err := service.SendText(context.Background(), messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{AccountID: accountID, ConversationID: conversationID, IdempotencyKey: "send-1"},
		Body:          body,
	}); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if processed, err := service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue = %d, %v; want 1, nil", processed, err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	projector := &v2wire.Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Service: service, Logger: zerolog.Nop()}
	go func() { done <- projector.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if row, err := legacy.GetMessageByID(canonicalRowID(sentAt)); err == nil && row != nil {
			return
		}
	}
	t.Fatal("the projector did not store the confirmed send")
}

// Way c: signal-cli hands over the linked-device transcript of a text after
// Desktop stored it and 25 newer rows, so the bridge misses Desktop's row and
// stores the text again.
func TestSignalDesktopImportFoldsDesktopRowIntoLateTranscript(t *testing.T) {
	store := newFoldStore(t)
	desktop := []signalDesktopMessageRow{desktopText(foldSentAt, "sent from my phone")}
	for i := int64(1); i <= 25; i++ {
		desktop = append(desktop, desktopText(foldSentAt+i*60_000, fmt.Sprintf("later text %d", i)))
	}
	scanDesktop(t, store, desktop...)
	receiveTranscript(t, store, "sent from my phone", foldSentAt)

	scanDesktop(t, store, desktop...)
	if got := storedMessageIDs(t, store, foldConversation); len(got) != len(desktop) || !slices.Contains(got, canonicalRowID(foldSentAt)) {
		t.Fatalf("%d rows after the scan, transcript row kept = %t; want %d rows, the transcript's among them",
			len(got), slices.Contains(got, canonicalRowID(foldSentAt)), len(desktop))
	}
}

// receiveTranscript replays a linked-device transcript through a real Signal
// bridge. TMPDIR keeps the bridge's temp sweeps inside the test.
func receiveTranscript(t *testing.T, store *db.Store, body string, sentAt int64) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("OPENMESSAGES_SIGNAL_CLI", filepath.Join(t.TempDir(), "no-signal-cli"))
	configDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(configDir, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	accounts := fmt.Sprintf(`{"accounts":[{"number":%q}],"version":2}`, desktopReactionAccount)
	if err := os.WriteFile(filepath.Join(configDir, "data", "accounts.json"), []byte(accounts), 0o600); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(map[string]any{
		"timestamp_ms": sentAt, "account": desktopReactionAccount, "reason": "test",
		"raw": fmt.Sprintf(
			`{"account":%q,"envelope":{"timestamp":%d,"syncMessage":{"sentMessage":{"timestamp":%d,"message":%q,"destinationNumber":%q}}}}`,
			desktopReactionAccount, sentAt, sentAt, body, desktopReactionPeer),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "signal-receive-recovery.ndjson"), append(record, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	live, err := signallive.New(configDir, store, zerolog.Nop(), signallive.Callbacks{})
	if err != nil {
		t.Fatalf("signallive.New: %v", err)
	}
	defer live.Close()
	if err := live.ReplayReceiveRecoveryQueue(); err != nil {
		t.Fatalf("ReplayReceiveRecoveryQueue: %v", err)
	}
	if row, err := store.GetMessageByID(canonicalRowID(sentAt)); err != nil || row == nil || row.Body != body {
		t.Fatalf("transcript row = %+v, %v; want the bridge to store it under Signal's timestamp", row, err)
	}
}

func storedRow(t *testing.T, store *db.Store, id string) db.Message {
	t.Helper()
	row, err := store.GetMessageByID(id)
	if err != nil || row == nil {
		t.Fatalf("GetMessageByID(%q) = %+v, %v", id, row, err)
	}
	return *row
}

// A fold keeps what hung on Desktop's row, in a group as in a direct chat: the
// replies to it, its reactions and its own reply link. Search finds one row.
func TestSignalDesktopImportFoldKeepsRepliesReactionsAndSearch(t *testing.T) {
	for _, conversationID := range []string{foldConversation, "signal-group:group-1"} {
		t.Run(conversationID, func(t *testing.T) {
			store := newFoldStore(t)
			desktop := desktopText(foldSentAt, "on my way")
			desktop.QuoteJSON = `{"id":1699999990000,"author":"+15551234567","text":"where are you?"}`
			if conversationID != foldConversation {
				desktop.ConversationID = "group-row"
			}
			scanDesktop(t, store, desktop)
			localID := desktopRowID(conversationID, foldSentAt)
			quoted := storedRow(t, store, localID).ReplyToID
			if quoted == "" {
				t.Fatal("the Desktop row stored no reply link")
			}
			if err := store.UpdateMessageReactions(localID, `[{"emoji":"👍","count":1}]`); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertMessage(&db.Message{
				MessageID: "signal:reply", ConversationID: conversationID, SenderName: "Peer", Body: "great",
				TimestampMS: foldSentAt + 60_000, ReplyToID: localID, SourcePlatform: "signal",
			}); err != nil {
				t.Fatal(err)
			}
			storeAppSend(t, store, conversationID, "on my way", foldSentAt)

			if result := scanDesktop(t, store, desktop); result.MessagesUpdated != 1 || result.MessagesImported != 0 {
				t.Fatalf("scan = %+v, want one message updated and none imported", result)
			}
			wantStoredIDs(t, store, conversationID, "after the scan", canonicalRowID(foldSentAt), "signal:reply")
			kept := storedRow(t, store, canonicalRowID(foldSentAt))
			if kept.Reactions != `[{"emoji":"👍","count":1}]` || kept.ReplyToID != quoted || kept.Edited {
				t.Fatalf("kept row = %+v, want the Desktop row's reactions and reply link, not edited", kept)
			}
			if reply := storedRow(t, store, "signal:reply"); reply.ReplyToID != kept.MessageID {
				t.Fatalf("reply points at %q, want the kept row", reply.ReplyToID)
			}
			if hits, err := store.SearchMessages("on my way", "", 10); err != nil || len(hits) != 1 || hits[0].MessageID != kept.MessageID {
				t.Fatalf("search = %+v, %v; want the kept row alone", hits, err)
			}
			kept.ReplyToID = "signal:quoted"
			if err := store.UpsertMessage(&kept); err != nil {
				t.Fatal(err)
			}
			scanDesktop(t, store, desktop)
			if kept := storedRow(t, store, kept.MessageID); kept.ReplyToID != "signal:quoted" {
				t.Fatalf("reply link after a later scan = %q, want the app's own", kept.ReplyToID)
			}
		})
	}
}

// The app's row takes the text of Desktop's, unless the app's row was edited
// first. Then both rows stay until Desktop has the edit too.
func TestSignalDesktopImportFoldsEditedText(t *testing.T) {
	const first, edit = "at 7", "at 8, not 7"
	localID, appID := desktopRowID(foldConversation, foldSentAt), canonicalRowID(foldSentAt)
	wantKept := func(t *testing.T, store *db.Store, when string) {
		t.Helper()
		wantStoredIDs(t, store, foldConversation, when, appID)
		if kept := storedRow(t, store, appID); kept.Body != edit {
			t.Fatalf("kept text %s = %q, want the edit", when, kept.Body)
		}
	}
	t.Run("Desktop has the edit before the app stores the first text", func(t *testing.T) {
		store := newFoldStore(t)
		scanDesktop(t, store, desktopText(foldSentAt, edit))
		storeAppSend(t, store, foldConversation, first, foldSentAt)
		scanDesktop(t, store, desktopText(foldSentAt, edit))
		wantKept(t, store, "after the scan")
	})
	t.Run("the bridge put the edit on Desktop's row", func(t *testing.T) {
		store := newFoldStore(t)
		scanDesktop(t, store, desktopText(foldSentAt, first))
		storeAppSend(t, store, foldConversation, first, foldSentAt)
		if err := store.EditMessage(localID, edit); err != nil {
			t.Fatal(err)
		}
		for run := 1; run <= 2; run++ {
			scanDesktop(t, store, desktopText(foldSentAt, first))
			wantKept(t, store, fmt.Sprintf("after scan %d", run))
		}
	})
	t.Run("the app's row has the edit", func(t *testing.T) {
		store := newFoldStore(t)
		scanDesktop(t, store, desktopText(foldSentAt, first))
		storeAppSend(t, store, foldConversation, first, foldSentAt)
		if err := store.EditMessage(appID, edit); err != nil {
			t.Fatal(err)
		}
		scanDesktop(t, store, desktopText(foldSentAt, first))
		wantStoredIDs(t, store, foldConversation, "while Desktop lacks the edit", appID, localID)
		scanDesktop(t, store, desktopText(foldSentAt, edit))
		wantKept(t, store, "once Desktop has the edit")
	})
}

// Rows with an attachment or a transcript never fold, whichever row has it and
// even when Desktop has lost the file, so its row looks like plain text. Nor
// does a Desktop row without a sent time: its time is not Signal's name for it.
func TestSignalDesktopImportNeverFoldsMediaTranscriptsOrUnsentTimes(t *testing.T) {
	localID, appID := desktopRowID(foldConversation, foldSentAt), canonicalRowID(foldSentAt)
	photo := func(caption string) signalDesktopMessageRow {
		row := desktopText(foldSentAt, caption)
		row.ContentType, row.AttachmentPath = "image/png", "ab/missing.png"
		return row
	}
	receivedOnly := desktopText(foldSentAt, "on my way")
	receivedOnly.SentAt, receivedOnly.ReceivedAt = 0, foldSentAt
	for _, test := range []struct {
		name    string
		desktop signalDesktopMessageRow
		body    string
		change  func(*testing.T, *db.Store)
	}{
		{"no sent time", receivedOnly, "on my way", nil},
		{"photo", photo(""), "[Photo]", func(t *testing.T, store *db.Store) { attachPhoto(t, store, appID) }},
		{"captioned photo", photo("the view"), "the view", func(t *testing.T, store *db.Store) { attachPhoto(t, store, appID) }},
		{"captioned photo the app has no file for", photo("the view"), "the view", nil},
		{"attachment on the app row", desktopText(foldSentAt, "the view"), "the view",
			func(t *testing.T, store *db.Store) { attachPhoto(t, store, appID) }},
		{"attachment on the Desktop row", desktopText(foldSentAt, "the view"), "the view",
			func(t *testing.T, store *db.Store) { attachPhoto(t, store, localID) }},
		{"transcript on the app row", desktopText(foldSentAt, "the view"), "the view",
			func(t *testing.T, store *db.Store) { transcribe(t, store, appID) }},
		{"transcript on the Desktop row", desktopText(foldSentAt, "the view"), "the view",
			func(t *testing.T, store *db.Store) { transcribe(t, store, localID) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newFoldStore(t)
			scanDesktop(t, store, test.desktop)
			storeAppSend(t, store, foldConversation, test.body, foldSentAt)
			if test.change != nil {
				test.change(t, store)
			}
			for run := 1; run <= 2; run++ {
				if result := scanDesktop(t, store, test.desktop); result.MessagesUpdated != 0 {
					t.Fatalf("scan %d = %+v, want nothing folded", run, result)
				}
				wantStoredIDs(t, store, foldConversation, fmt.Sprintf("after scan %d", run), appID, localID)
			}
		})
	}
}

func attachPhoto(t *testing.T, store *db.Store, id string) {
	t.Helper()
	row := storedRow(t, store, id)
	row.MediaID, row.MimeType = "signal-attachment:1", "image/png"
	if err := store.UpsertMessage(&row); err != nil {
		t.Fatal(err)
	}
}

func transcribe(t *testing.T, store *db.Store, id string) {
	t.Helper()
	if err := store.SetMessageTranscript(id, "spoken words", nil); err != nil {
		t.Fatal(err)
	}
}

// A refused fold leaves the app's row as it was. With Desktop's sender and time
// on it, the pair would look like duplicates to the store-open cleanup, which
// would delete one of the two messages' rows at the next start.
func TestSignalDesktopImportRefusedFoldSurvivesRestart(t *testing.T) {
	localID, appID := desktopRowID(foldConversation, foldSentAt), canonicalRowID(foldSentAt)
	for _, test := range []struct {
		name, before, after string
		app                 db.Message
		change              func(*db.Store) error
	}{
		{"photo whose attachment Desktop lost", "our cat", "our cat", db.Message{Body: "our cat", MediaID: "v2blob:abc", MimeType: "image/jpeg"},
			func(store *db.Store) error {
				return store.UpdateMessageReactions(localID, `[{"emoji":"👍","count":1}]`)
			}},
		{"one edit in the app, then one on the phone", "at 6", "at 8", db.Message{Body: "at 6"},
			func(store *db.Store) error {
				return errors.Join(store.EditMessage(appID, "at 7 at the old place"), store.EditMessage(localID, "at 8"))
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "messages.db")
			store := openFoldStore(t, path)
			scanDesktop(t, store, desktopText(foldSentAt, test.before))
			// As the v2 projector stores it: no sender, and the outbox's time.
			app := test.app
			app.MessageID, app.ConversationID, app.TimestampMS = appID, foldConversation, foldSentAt+1_700
			app.Status, app.IsFromMe, app.SourcePlatform = "sent", true, "signal"
			if err := errors.Join(store.RecordOutgoingMessage(&app, ""), test.change(store)); err != nil {
				t.Fatal(err)
			}
			want := storedRow(t, store, appID)

			scanDesktop(t, store, desktopText(foldSentAt, test.after))
			if got := storedRow(t, store, appID); got != want {
				t.Errorf("app row after a refused fold = %+v, want it unchanged: %+v", got, want)
			}
			store.Close()
			store = openFoldStore(t, path)
			wantStoredIDs(t, store, foldConversation, "after a restart", appID, localID)
			if got := storedRow(t, store, localID).Body; got != test.after {
				t.Fatalf("Desktop row's text after a restart = %q, want %q", got, test.after)
			}
		})
	}
}

// Two messages with the same text seconds apart stay two rows when Desktop
// holds only the first, whoever stored the second: nothing in a row v0.2.9's
// SendText dated by its own clock tells it from a second message.
func TestSignalDesktopImportKeepsIdenticalTexts(t *testing.T) {
	first, second := desktopText(foldSentAt, "ok"), desktopText(foldSentAt+5_000, "ok")
	firstID, secondID := desktopRowID(foldConversation, foldSentAt), desktopRowID(foldConversation, foldSentAt+5_000)
	for _, test := range []struct {
		name  string
		store func(*testing.T, *db.Store)
	}{
		{"second sent from v0.2.9", func(t *testing.T, store *db.Store) {
			if err := store.RecordOutgoingMessage(&db.Message{
				MessageID: secondID, ConversationID: foldConversation, SenderName: "Me", SenderNumber: desktopReactionAccount,
				Body: "ok", TimestampMS: foldSentAt + 5_000, Status: "sent", IsFromMe: true, SourcePlatform: "signal",
			}, ""); err != nil {
				t.Fatal(err)
			}
		}},
		// The 30-minute full scan has no name to give, so it writes "Me".
		{"both scanned, second deleted in Desktop", func(t *testing.T, store *db.Store) {
			scanDesktop(t, store, second)
			scanDesktopAs(t, store, "", second, first)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newFoldStore(t)
			test.store(t, store)
			for run := 1; run <= 2; run++ {
				scanDesktop(t, store, first)
				wantStoredIDs(t, store, foldConversation, fmt.Sprintf("after scan %d", run), firstID, secondID)
			}
		})
	}
}

// Once the pair is one row, later scans leave every row as it is and report
// nothing to publish.
func TestSignalDesktopImportLeavesFoldedRowsAlone(t *testing.T) {
	store := newFoldStore(t)
	desktop := []signalDesktopMessageRow{desktopText(foldSentAt, "on my way"), desktopText(foldSentAt+60_000, "here")}
	scanDesktop(t, store, desktop...)
	storeAppSend(t, store, foldConversation, "on my way", foldSentAt)
	scanDesktop(t, store, desktop...)
	before, err := store.GetMessagesByConversation(foldConversation, 10)
	if err != nil || len(before) != 2 {
		t.Fatalf("rows after the fold = %+v, %v; want two", before, err)
	}
	for run := 1; run <= 2; run++ {
		result := scanDesktop(t, store, desktop...)
		if want := (ImportResult{MessagesDuplicate: 2}); !reflect.DeepEqual(*result, want) {
			t.Fatalf("scan %d = %+v, want %+v", run, *result, want)
		}
		if after, err := store.GetMessagesByConversation(foldConversation, 10); err != nil || !reflect.DeepEqual(after, before) {
			t.Fatalf("scan %d changed the rows: %+v, %v; want %+v", run, after, err, before)
		}
	}
}
