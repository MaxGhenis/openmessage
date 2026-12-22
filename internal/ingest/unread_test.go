package ingest

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// newUnreadHarness is a Google store that the tests can date: it was made long
// before hwtStart, so with no cursor only the local device's date counts.
func newUnreadHarness(t *testing.T) *hwtHarness {
	t.Helper()
	h := newHWTHarness(t, false)
	h.exec(t, `UPDATE store_metadata SET created_at_ms = 1`)
	return h
}

func (h *hwtHarness) seedLocalDevice(t *testing.T, accountID string, createdMS int64) {
	t.Helper()
	if err := h.store.UpsertDevice(sqlite.Device{
		DeviceID: "device-" + accountID, AccountID: accountID, Kind: sqlite.DeviceKindLocalInstallation,
		State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: createdMS, UpdatedAtMS: createdMS,
	}); err != nil {
		t.Fatalf("UpsertDevice(%q): %v", accountID, err)
	}
}

// plainChat is what the store should hold for one chat. Every message of a chat
// has its own time.
type plainChat struct {
	account  string
	snapshot *gmproto.Conversation
	id       string
	times    []int // seconds after hwtStart still free for a message
	messages []sqlite.Message
	hasRead  bool
	readMS   int64
}

func (c *plainChat) read(atMS int64) {
	if !c.hasRead || atMS > c.readMS {
		c.hasRead, c.readMS = true, atMS
	}
}

func (c *plainChat) unread(deviceMS int64) int {
	afterMS := deviceMS
	if c.hasRead {
		afterMS = c.readMS
	}
	for _, message := range c.messages {
		if message.Direction == sqlite.MessageDirectionOutgoing {
			afterMS = max(afterMS, message.OccurredAtMS)
		}
	}
	count := 0
	for _, message := range c.messages {
		if message.Direction == sqlite.MessageDirectionIncoming && message.State != sqlite.MessageStateDeleted && message.OccurredAtMS > afterMS {
			count++
		}
	}
	return count
}

// TestUnreadCountsMatchAPlainCount drives two accounts with the same three chat
// IDs through random messages, deletions, mark-reads and Google snapshots, and
// compares every chat's count with a plain count after each step.
func TestUnreadCountsMatchAPlainCount(t *testing.T) {
	const span = 200 // seconds after hwtStart that hold every message
	for seed := int64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			h := newUnreadHarness(t)
			if err := h.store.UpsertAccount(sqlite.Account{
				AccountID: "account-second", BridgeKey: "google_messages", Mode: sqlite.AccountModeLive,
				Enabled: true, ConfigJSON: `{}`, CreatedAtMS: 1, UpdatedAtMS: 1,
			}); err != nil {
				t.Fatalf("UpsertAccount(): %v", err)
			}
			deviceMS := map[string]int64{
				i01AccountID:     hwtStart.UnixMilli() + 50_000,
				"account-second": hwtStart.UnixMilli() + 100_000,
			}
			send := func(chat *plainChat) {
				t.Helper()
				record, err := GoogleConversationRecord(chat.account, hwtGeneration, chat.snapshot, h.tick())
				if err != nil {
					t.Fatalf("GoogleConversationRecord(): %v", err)
				}
				i01MustAppend(t, h.sink, record)
				h.pump(t)
			}
			var chats []*plainChat
			var ids []string
			for _, account := range []string{i01AccountID, "account-second"} {
				h.seedLocalDevice(t, account, deviceMS[account])
				for i, peer := range []string{hwtKarl, hwtShoshana, hwtAda} {
					chat := &plainChat{account: account, snapshot: hwtConversation(fmt.Sprintf("zz-%d", i), hwtNames[peer], false, peer), times: random.Perm(span)}
					chat.snapshot.Unread = true
					send(chat)
					stored, err := h.store.GetConversationByRemote(account, chat.snapshot.GetConversationID())
					if err != nil {
						t.Fatalf("GetConversationByRemote(): %v", err)
					}
					chat.id = stored.ConversationID
					chats, ids = append(chats, chat), append(ids, chat.id)
				}
			}
			save := func(message sqlite.Message) {
				t.Helper()
				if err := h.messages.ImportMessage(context.Background(), sqlite.MessageProjection{Message: message}); err != nil {
					t.Fatalf("ImportMessage(): %v", err)
				}
			}

			for step := range 150 {
				chat := chats[random.Intn(len(chats))]
				var did string
				switch action := random.Intn(10); {
				case action < 6:
					atMS := hwtStart.UnixMilli() + int64(chat.times[0])*1000
					chat.times = chat.times[1:]
					id := fmt.Sprintf("%s-%d", chat.id, atMS)
					message := sqlite.Message{
						MessageID: id, RemoteMessageID: id, ConversationID: chat.id, AccountID: chat.account,
						Direction: sqlite.MessageDirectionIncoming, Body: "hello", State: sqlite.MessageStateActive, OccurredAtMS: atMS,
					}
					if random.Intn(8) == 0 {
						message.Direction = sqlite.MessageDirectionOutgoing
					}
					save(message)
					chat.messages = append(chat.messages, message)
					did = fmt.Sprintf("%s message at %d", message.Direction, atMS)
				case action == 6 && len(chat.messages) > 0:
					message := &chat.messages[random.Intn(len(chat.messages))]
					message.State = sqlite.MessageStateDeleted
					save(*message)
					did = fmt.Sprintf("delete of the message at %d", message.OccurredAtMS)
				case action == 7:
					upToMS := int64(math.MaxInt64)
					if random.Intn(4) > 0 {
						upToMS = hwtStart.UnixMilli() + int64(random.Intn(span))*1000
					}
					if err := h.store.MarkConversationRead(chat.id, upToMS); err != nil {
						t.Fatalf("MarkConversationRead(): %v", err)
					}
					for _, message := range chat.messages {
						if message.OccurredAtMS <= upToMS {
							chat.read(message.OccurredAtMS)
						}
					}
					did = fmt.Sprintf("mark-read up to %d", upToMS)
				default:
					atMS := hwtStart.UnixMilli() + int64(random.Intn(span))*1000
					chat.snapshot.Unread = random.Intn(3) == 0
					chat.snapshot.LastMessageTimestamp = atMS * 1000
					send(chat)
					if !chat.snapshot.Unread {
						chat.read(atMS)
					}
					did = fmt.Sprintf("Google snapshot at %d, unread %v", atMS, chat.snapshot.Unread)
				}

				want := map[string]int{}
				for _, chat := range chats {
					want[chat.id] = chat.unread(deviceMS[chat.account])
				}
				got, err := h.store.UnreadCounts(ids)
				if err != nil {
					t.Fatalf("UnreadCounts(): %v", err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("step %d, %s in %s: counts = %v, want %v", step, did, chat.id, got, want)
				}
			}
		})
	}
}

// TestGoogleSnapshotReadsAChatOnlyAsFarAsItProves sends one snapshot of a chat
// that has messages 1 and 2 seconds after hwtStart, both unread.
func TestGoogleSnapshotReadsAChatOnlyAsFarAsItProves(t *testing.T) {
	snapshot := func(unread bool, lastMessage time.Duration) *gmproto.Conversation {
		conversation := hwtConversation("zz-1", "Family", true, hwtKarl, hwtShoshana)
		conversation.Unread = unread
		if lastMessage > 0 {
			conversation.LastMessageTimestamp = hwtStart.Add(lastMessage).UnixMicro()
		}
		return conversation
	}
	otherThread := hwtConversation("zz-1", "Bea", false, hwtBea)
	otherThread.LastMessageTimestamp = hwtStart.Add(2 * time.Second).UnixMicro()

	for name, test := range map[string]struct {
		snapshot *gmproto.Conversation
		fetched  bool
		want     int
	}{
		"read":                               {snapshot(false, 2*time.Second), false, 0},
		"read, fetched in a catch-up":        {snapshot(false, 2*time.Second), true, 0},
		"unread":                             {snapshot(true, 2*time.Second), false, 2},
		"read, with no time":                 {snapshot(false, 0), false, 2},
		"read before the newest message":     {snapshot(false, time.Second), false, 1},
		"fetched, but of a different thread": {otherThread, true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			h := newUnreadHarness(t)
			h.seedLocalDevice(t, i01AccountID, hwtStart.UnixMilli())
			h.liveConversation(t, snapshot(true, 0))
			h.liveConversation(t, hwtConversation("zz-2", "Ada", false, hwtAda))
			for i := 1; i <= 2; i++ {
				at := hwtStart.Add(time.Duration(i) * time.Second)
				h.liveMessage(t, hwtMessage{id: fmt.Sprintf("m-%d", i), conversation: "zz-1", body: "hello", from: hwtKarl, at: at}.proto())
			}
			h.liveMessage(t, hwtMessage{id: "m-other", conversation: "zz-2", body: "hello", from: hwtAda, at: hwtStart.Add(time.Second)}.proto())
			h.pump(t)
			family, ada := h.conversation(t, "zz-1").ConversationID, h.conversation(t, "zz-2").ConversationID
			assertUnread := func(when string, want map[string]int) {
				t.Helper()
				got, err := h.store.UnreadCounts([]string{family, ada})
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("counts %s = %v (%v), want %v", when, got, err, want)
				}
			}
			assertUnread("before", map[string]int{family: 2, ada: 1})

			if test.fetched {
				h.historyConversation(t, test.snapshot)
			} else {
				h.liveConversation(t, test.snapshot)
			}
			h.pump(t)

			assertUnread("after", map[string]int{family: test.want, ada: 1})
			if counts := h.counts(); counts.Quarantined != 0 {
				t.Fatalf("counters = %+v, want nothing quarantined", counts)
			}
		})
	}
}

// TestWhatsAppHistoryIsReadAsFarAsThePhoneRead imports a chat, out of order,
// after its account's device was made: one message in each of the seconds 1 to 5,
// of which 2 is your own, and any extra incoming ones.
func TestWhatsAppHistoryIsReadAsFarAsThePhoneRead(t *testing.T) {
	const historyMS = 1_700_000_000_000
	for name, test := range map[string]struct {
		phoneUnread *uint32
		extra       []uint64
		want        int
	}{
		"no count":                             {nil, nil, 3},
		"all read":                             {proto.Uint32(0), nil, 0},
		"two unread":                           {proto.Uint32(2), nil, 2},
		"unread since your own":                {proto.Uint32(3), nil, 3},
		"more unread than was synced":          {proto.Uint32(9), nil, 3},
		"one unread of two in the last second": {proto.Uint32(1), []uint64{5}, 2},
		"two unread, one from a shared second": {proto.Uint32(2), []uint64{4}, 3},
		"two unread, after a shared second":    {proto.Uint32(2), []uint64{3}, 2},
		"all read, two of them in one second":  {proto.Uint32(0), []uint64{5}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWhatsAppWorkerHarness(t)
			database := i01OpenInspector(t, h.path)
			defer database.Close()
			if _, err := database.Exec(`UPDATE store_metadata SET created_at_ms = 1`); err != nil {
				t.Fatalf("date the store: %v", err)
			}
			if err := h.store.UpsertDevice(sqlite.Device{
				DeviceID: "device-1", AccountID: waWorkerAccountID, Kind: sqlite.DeviceKindLocalInstallation,
				State: sqlite.DeviceStateActive, IsCurrent: true, CreatedAtMS: 1, UpdatedAtMS: 1,
			}); err != nil {
				t.Fatalf("UpsertDevice(): %v", err)
			}
			chat := &waHistorySync.Conversation{ID: proto.String(waCanonicalChatJID), UnreadCount: test.phoneUnread}
			for i, second := range append([]uint64{4, 5, 1, 3, 2}, test.extra...) {
				chat.Messages = append(chat.Messages, &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
					Key: &waCommon.MessageKey{
						RemoteJID: proto.String(waCanonicalChatJID), FromMe: proto.Bool(second == 2), ID: proto.String(fmt.Sprintf("m-%d", i)),
					},
					Message:          &waE2E.Message{Conversation: proto.String("hello")},
					MessageTimestamp: proto.Uint64(historyMS/1000 + second),
				}})
			}
			i01MustAppend(t, h.sink, waHistoryWorkerRecord(t, &waHistorySync.HistorySync{
				SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(), Conversations: []*waHistorySync.Conversation{chat},
			}))
			// The worker takes records in order, so the history is done once this
			// message in another chat is stored.
			later := waBaseMessageEnvelope()
			later.ChatJID, later.SenderJID, later.MessageID = waSenderJID, waSenderJID, "later"
			record, _ := waMessageRecord(t, later, &waE2E.Message{Conversation: proto.String("hello")})
			record.AccountID, record.DedupeKey = waWorkerAccountID, "later"
			i01MustAppend(t, h.sink, record)
			i01WaitFor(t, "the later message", func() bool {
				return i01QueryInt64(t, h.path, `SELECT COUNT(*) FROM messages WHERE remote_message_id = 'later'`) == 1
			})

			stored, err := h.store.GetConversationByRemote(waWorkerAccountID, "whatsapp:"+waCanonicalChatJID)
			if err != nil {
				t.Fatalf("GetConversationByRemote(): %v", err)
			}
			got, err := h.store.UnreadCounts([]string{stored.ConversationID})
			if err != nil || got[stored.ConversationID] != test.want {
				t.Fatalf("unread = %v (%v), want %d", got, err, test.want)
			}
		})
	}
}
