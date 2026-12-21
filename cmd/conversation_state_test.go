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

	"github.com/maxghenis/openmessage/internal/app"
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

// On v2-primary the list must show, for every chat, the last favorite, mode
// and archive state given to that chat, whatever came in between. Messages go
// in while the page writes, as they do in the daemon.
func TestV2PrimaryListShowsTheLastStateGivenToEachChat(t *testing.T) {
	const chats, steps = 4, 100
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			h := startV2StackHistoryHarness(t, true)
			a := &app.App{Store: h.legacy, Logger: zerolog.Nop()}
			configureIncomingMessages(a, false, "", "Max Ghenis", true, h.stack)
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
			waitIngested := func() {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					pending, err := h.messages.Unprocessed(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if len(pending) == 0 {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("%d frames were not ingested", len(pending))
					}
				}
			}

			remoteID := func(chat int) string { return fmt.Sprintf("chat-%d", chat) }
			peer := func(chat int) string { return fmt.Sprintf("+1555070010%d", chat) }
			for chat := range chats {
				mustUpsertConv(t, h.legacy, &db.Conversation{ConversationID: remoteID(chat), Name: remoteID(chat)})
				snapshot := v2StackHistoryConversation(remoteID(chat))
				snapshot.ConversationID = remoteID(chat)
				snapshot.Participants[0].ID.Number = peer(chat)
				appendFrame(ingest.GoogleConversationRecord(googleAccountID, 1, snapshot, time.Now()))
			}
			waitIngested()
			legacyBefore, err := h.legacy.ListConversations(chats)
			if err != nil {
				t.Fatal(err)
			}

			var v2ID [chats]string
			var want [chats]listedChat
			var received [chats]int
			for chat := range chats {
				conversation, err := h.stack.Store.GetConversationByRemote(googleAccountID, remoteID(chat))
				if err != nil {
					t.Fatal(err)
				}
				v2ID[chat] = conversation.ConversationID
				want[chat].Mode = db.NotificationModeAll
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
			for step := range steps {
				chat := r.Intn(chats)
				switch r.Intn(6) {
				case 0:
					want[chat].Favorite = r.Intn(2) == 0
					post(someID(chat)+"/favorite", fmt.Sprintf(`{"favorite":%t}`, want[chat].Favorite))
				case 1:
					want[chat].Mode = modes[r.Intn(len(modes))]
					post(someID(chat)+"/notification-mode", fmt.Sprintf(`{"notification_mode":%q}`, want[chat].Mode))
				case 2:
					want[chat].Tab = db.TabArchive
					post(someID(chat)+"/tab", `{"tab":"archive"}`)
				case 3:
					want[chat].Tab = db.TabInbox
					post(someID(chat)+"/tab", `{"tab":""}`)
				case 4:
					tab := []string{db.TabInbox, db.TabArchive}[r.Intn(2)]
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
				case 5:
					id, mention := fmt.Sprintf("message-%d", step), r.Intn(2) == 0
					trail = append(trail, fmt.Sprintf("%s in %s, mention %t", id, remoteID(chat), mention))
					message := v2StackHistoryMessage(id, "body of "+id, time.Now().UnixMilli())
					message.ConversationID = remoteID(chat)
					message.SenderParticipant.ID.Number = peer(chat)
					appendFrame(ingest.GoogleMessageRecord(googleAccountID, 1, &libgm.WrappedMessage{Message: message}, time.Now()))
					received[chat]++
					a.OnIncomingMessage(&db.Message{
						ConversationID: remoteID(chat), MessageID: id, Body: "body of " + id, MentionsMe: mention,
					})
					if mode := want[chat].Mode; mode == db.NotificationModeAll || mode == db.NotificationModeMentions && mention {
						want[chat].Tab = db.TabInbox
					}
				}
				check()
			}

			waitIngested()
			check()
			for chat := range chats {
				messages, err := reads.GetMessagesByConversation(v2ID[chat], steps)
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

// The legacy store has the opposite mode and tab for every chat, so reading or
// writing it instead of v2 fails.
func TestV2PrimaryIncomingMessageFollowsTheV2ModeAndArchive(t *testing.T) {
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
	changes := 0
	a.OnConversationsChange = func() { changes++ }
	reads := v2read.New(stack.Store)

	for _, tc := range []struct {
		name         string
		archived     bool
		mode         string
		mention      bool
		wantDisplays int32
		wantTab      string
		wantChanges  int
	}{
		{"archived", true, db.NotificationModeAll, false, 1, db.TabInbox, 1},
		{"archived-muted", true, db.NotificationModeMuted, true, 0, db.TabArchive, 0},
		{"archived-no-mention", true, db.NotificationModeMentions, false, 0, db.TabArchive, 0},
		{"archived-mentioned", true, db.NotificationModeMentions, true, 1, db.TabInbox, 1},
		{"recent", false, db.NotificationModeAll, false, 1, db.TabInbox, 0},
		{"recent-muted", false, db.NotificationModeMuted, true, 0, db.TabInbox, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := stack.Store.UpsertConversation(sqlite.Conversation{
				ConversationID: "v2-" + tc.name, AccountID: googleAccountID, RemoteConversationID: tc.name,
				Kind: sqlite.ConversationKindDirect, Title: tc.name, NotificationMode: sqlite.NotificationMode(tc.mode),
				MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatal(err)
			}
			if err := stack.Store.SetConversationArchived("v2-"+tc.name, tc.archived); err != nil {
				t.Fatal(err)
			}
			legacyMode, legacyTab := db.NotificationModeMuted, db.TabArchive
			if tc.mode == db.NotificationModeMuted {
				legacyMode = db.NotificationModeAll
			}
			if tc.archived {
				legacyTab = db.TabInbox
			}
			mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: tc.name, NotificationMode: legacyMode})
			if err := a.Store.SetConversationTab(tc.name, legacyTab); err != nil {
				t.Fatal(err)
			}
			legacyBefore, err := a.Store.GetConversation(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			displays.Store(0)
			changes = 0

			synctest.Test(t, func(t *testing.T) {
				a.OnIncomingMessage(&db.Message{
					ConversationID: tc.name, MessageID: "msg-" + tc.name, Body: "hello", MentionsMe: tc.mention,
				})
				synctest.Wait()
			})

			got, err := reads.GetConversation("v2-" + tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if displays.Load() != tc.wantDisplays || got.Tab != tc.wantTab || changes != tc.wantChanges {
				t.Fatalf("displays = %d, tab = %q, changes = %d, want %d, %q and %d",
					displays.Load(), got.Tab, changes, tc.wantDisplays, tc.wantTab, tc.wantChanges)
			}
			if got.NotificationMode != tc.mode {
				t.Fatalf("mode = %q, want %q", got.NotificationMode, tc.mode)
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
