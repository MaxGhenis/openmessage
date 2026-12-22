package cmd

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/web"
)

// listedChat is what the page lists for a chat.
type listedChat struct {
	Favorite bool
	Mode     string
	Tab      string
}

// On v2-primary the list must show, for every chat, the last favorite and mode
// given to that chat, and the tab it was last moved to. A message brings an
// archived chat back to Recent if the chat then notifies for every message, and
// otherwise moves none. A mode change moves no chat. Messages go in while the
// page writes, as they do in the daemon.
func TestV2PrimaryListShowsTheLastStateGivenToEachChat(t *testing.T) {
	const chats, steps = 4, 100
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			h := startV2StackHistoryHarness(t, true)
			reads := v2read.New(h.stack.Store)
			handler := web.APIHandlerWithOptions(h.legacy, nil, zerolog.Nop(), nil, web.APIOptions{
				Reads: reads, V2Primary: true, V2: &web.V2Options{
					Service: h.stack.Service, Media: h.stack.Media, V2Store: h.stack.Store,
					Blobs: h.stack.Blobs, Registry: h.stack.Registry,
				},
			})
			appendFrame := func(record bridge.RawIngressRecord, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				if err := h.stack.Sink.AppendIngress(t.Context(), record); err != nil {
					t.Fatal(err)
				}
			}
			waitFor := func(what string, done func() bool) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%s was not ingested", what)
					}
				}
			}

			remoteID := func(chat int) string { return fmt.Sprintf("chat-%d", chat) }
			peer := func(chat int) string { return fmt.Sprintf("+1555070010%d", chat) }
			var v2ID [chats]string
			var want [chats]listedChat
			var received [chats]int
			sentAt := time.Now().Add(-time.Hour).UnixMilli()
			send := func(chat int, id string) {
				t.Helper()
				sentAt += 1000
				message := v2StackHistoryMessage(id, "body of "+id, sentAt)
				message.ConversationID = remoteID(chat)
				message.SenderParticipant.ID.Number = peer(chat)
				appendFrame(ingest.GoogleMessageRecord(googleAccountID, 1, &libgm.WrappedMessage{Message: message}, time.Now()))
				received[chat]++
				if want[chat].Mode == db.NotificationModeAll && want[chat].Tab == db.TabArchive {
					want[chat].Tab = db.TabInbox
				}
			}
			// The worker files a message first and then moves the chat's time.
			waitSent := func(chat int) {
				t.Helper()
				waitFor("a message in "+remoteID(chat), func() bool {
					conversation, err := h.stack.Store.GetConversation(v2ID[chat])
					if err != nil {
						t.Fatal(err)
					}
					return conversation.LastMessageAtMS == sentAt
				})
			}
			for chat := range chats {
				mustUpsertConv(t, h.legacy, &db.Conversation{ConversationID: remoteID(chat), Name: remoteID(chat)})
				snapshot := v2StackHistoryConversation(remoteID(chat))
				snapshot.ConversationID = remoteID(chat)
				snapshot.Participants[0].ID.Number = peer(chat)
				appendFrame(ingest.GoogleConversationRecord(googleAccountID, 1, snapshot, time.Now()))
				waitFor(remoteID(chat), func() bool {
					conversation, err := h.stack.Store.GetConversationByRemote(googleAccountID, remoteID(chat))
					v2ID[chat] = conversation.ConversationID
					return err == nil
				})
				want[chat].Mode = db.NotificationModeAll
				send(chat, "first-"+remoteID(chat))
				waitSent(chat)
			}
			work, err := h.legacy.CreateTab("Work")
			if err != nil {
				t.Fatal(err)
			}
			tabs := []string{db.TabInbox, db.TabArchive, work.TabID}
			legacyBefore, err := h.legacy.ListConversations(chats)
			if err != nil {
				t.Fatal(err)
			}

			var trail []string
			check := func() {
				t.Helper()
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/conversations", nil))
				var conversations []db.Conversation
				if err := json.Unmarshal(recorder.Body.Bytes(), &conversations); err != nil || recorder.Code != http.StatusOK {
					t.Fatalf("list = %d, %v: %s", recorder.Code, err, recorder.Body)
				}
				listed := map[string]listedChat{}
				for _, c := range conversations {
					listed[c.ConversationID] = listedChat{c.IsFavorite, c.NotificationMode, c.Tab}
				}
				wantListed := map[string]listedChat{}
				for chat := range chats {
					wantListed[v2ID[chat]] = want[chat]
				}
				if !reflect.DeepEqual(listed, wantListed) {
					t.Fatalf("listed = %+v\nwant %+v\nafter %s", listed, wantListed, strings.Join(trail, "\n"))
				}
			}
			post := func(path, body string) {
				t.Helper()
				trail = append(trail, path+" "+body)
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, httptest.NewRequest(
					http.MethodPost, "http://127.0.0.1/api/conversations/"+path, strings.NewReader(body),
				))
				if recorder.Code != http.StatusOK {
					t.Fatalf("%s %s = %d: %s", path, body, recorder.Code, recorder.Body)
				}
			}

			r := rand.New(rand.NewSource(seed))
			// The page sends v2 IDs; bookmarks and older clients send remote ones.
			someID := func(chat int) string {
				if r.Intn(3) == 0 {
					return remoteID(chat)
				}
				return v2ID[chat]
			}
			modes := []string{db.NotificationModeAll, db.NotificationModeMentions, db.NotificationModeMuted}
			setFavoriteOrMode := func(chat int) {
				t.Helper()
				if r.Intn(2) == 0 {
					want[chat].Favorite = r.Intn(2) == 0
					post(someID(chat)+"/favorite", fmt.Sprintf(`{"favorite":%t}`, want[chat].Favorite))
					return
				}
				want[chat].Mode = modes[r.Intn(len(modes))]
				post(someID(chat)+"/notification-mode", fmt.Sprintf(`{"notification_mode":%q}`, want[chat].Mode))
			}
			for step := range steps {
				chat := r.Intn(chats)
				switch r.Intn(5) {
				case 0:
					setFavoriteOrMode(chat)
				case 1, 2:
					tab := tabs[r.Intn(len(tabs))]
					want[chat].Tab = tab
					post(someID(chat)+"/tab", fmt.Sprintf(`{"tab":%q}`, tab))
				case 3:
					tab := tabs[r.Intn(len(tabs))]
					var ids []string
					for _, moved := range r.Perm(chats)[:1+r.Intn(chats)] {
						want[moved].Tab = tab
						ids = append(ids, someID(moved))
					}
					body, err := json.Marshal(map[string]any{"ids": ids, "tab": tab})
					if err != nil {
						t.Fatal(err)
					}
					post("move", string(body))
				case 4:
					id := fmt.Sprintf("message-%d", step)
					trail = append(trail, id+" in "+remoteID(chat))
					// Whether an archived chat comes back depends on which is
					// first, its message or a mode change, so there one waits.
					inArchive := want[chat].Tab == db.TabArchive
					send(chat, id)
					if inArchive {
						waitSent(chat)
					}
					setFavoriteOrMode(chat)
					waitSent(chat)
				}
				check()
			}

			for chat := range chats {
				messages, err := reads.GetMessagesByConversation(v2ID[chat], 2*steps)
				if err != nil || len(messages) != received[chat] {
					t.Fatalf("%s has %d messages, %v, want %d", remoteID(chat), len(messages), err, received[chat])
				}
			}
			legacyAfter, err := h.legacy.ListConversations(chats)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(legacyAfter, legacyBefore) {
				t.Fatalf("legacy conversations changed from %+v to %+v", legacyBefore, legacyAfter)
			}
		})
	}
}

// The legacy store has another mode for every chat and has them all archived,
// so reading the mode there, or bringing a chat back there, fails.
func TestV2PrimaryNotificationsFollowTheV2Mode(t *testing.T) {
	stack, err := newV2Stack(v2StackDeps{Logger: zerolog.Nop(), DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stack.Store.Close() })
	nowMS := time.Now().UnixMilli()
	if err := stack.Store.UpsertAccount(sqlite.Account{
		AccountID: googleAccountID, BridgeKey: "google_messages", DisplayName: "Google", Mode: sqlite.AccountModeLive,
		Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	a := newIncomingMessageApp(t, ":memory:", zerolog.Nop())
	var displays atomic.Int32
	configureIncomingMessages(a, true, "", "Max Ghenis", true, stack).SetCommandRunner(func(string, ...string) error {
		displays.Add(1)
		return nil
	})

	for _, tc := range []struct {
		name         string
		mode         string
		mention      bool
		wantDisplays int32
	}{
		{"all", db.NotificationModeAll, false, 1},
		{"muted", db.NotificationModeMuted, true, 0},
		{"no-mention", db.NotificationModeMentions, false, 0},
		{"mentioned", db.NotificationModeMentions, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := stack.Store.UpsertConversation(sqlite.Conversation{
				ConversationID: "v2-" + tc.name, AccountID: googleAccountID, RemoteConversationID: tc.name,
				Kind: sqlite.ConversationKindDirect, Title: tc.name, NotificationMode: sqlite.NotificationMode(tc.mode),
				MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatal(err)
			}
			legacyMode := db.NotificationModeMuted
			if tc.wantDisplays == 0 {
				legacyMode = db.NotificationModeAll
			}
			mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: tc.name, NotificationMode: legacyMode})
			if err := a.Store.SetConversationTab(tc.name, db.TabArchive); err != nil {
				t.Fatal(err)
			}
			legacyBefore, err := a.Store.GetConversation(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			displays.Store(0)

			synctest.Test(t, func(t *testing.T) {
				a.OnIncomingMessage(&db.Message{
					ConversationID: tc.name, MessageID: "msg-" + tc.name, Body: "hello", MentionsMe: tc.mention,
				})
				synctest.Wait()
			})

			if displays.Load() != tc.wantDisplays {
				t.Fatalf("displays = %d, want %d", displays.Load(), tc.wantDisplays)
			}
			legacyAfter, err := a.Store.GetConversation(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(legacyAfter, legacyBefore) {
				t.Fatalf("legacy row changed from %+v to %+v", legacyBefore, legacyAfter)
			}
		})
	}
}
