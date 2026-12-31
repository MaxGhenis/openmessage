package whatsapplive

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waSyncAction "go.mau.fi/whatsmeow/proto/waSyncAction"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
)

func newUnreadSyncTestBridge(t *testing.T) (*Bridge, *db.Store, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var convChanges atomic.Int32
	var msgChanges atomic.Int32
	ownJID := watypes.NewJID("15550000100", watypes.DefaultUserServer)
	b := &Bridge{
		store: store,
		client: &whatsmeow.Client{
			Store: &wastore.Device{
				ID: &ownJID,
			},
		},
		callbacks: Callbacks{
			OnConversationsChange: func() { convChanges.Add(1) },
			OnMessagesChange:      func(string) { msgChanges.Add(1) },
		},
	}
	return b, store, &convChanges, &msgChanges
}

func TestLiveInboundMessagesIncrementAndDeduplicateUnreadCount(t *testing.T) {
	b, store, convChanges, _ := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15551234567", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	sendIncoming := func(id string, ts int64, msg *waE2E.Message) {
		b.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
				ID:            watypes.MessageID(id),
				Timestamp:     time.UnixMilli(ts),
			},
			Message: msg,
		})
	}

	sendIncoming("wa-in-1", 1700000001000, &waE2E.Message{Conversation: strPtr("hello")})
	convo, err := store.GetConversation(convID)
	if err != nil || convo == nil {
		t.Fatalf("GetConversation(1): %+v, %v", convo, err)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after 1st message = %d, want 1", convo.UnreadCount)
	}
	if convChanges.Load() != 1 {
		t.Fatalf("OnConversationsChange count = %d, want 1", convChanges.Load())
	}

	// Duplicate message ID must not double-increment.
	sendIncoming("wa-in-1", 1700000001000, &waE2E.Message{Conversation: strPtr("hello")})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after duplicate message = %d, want 1", convo.UnreadCount)
	}

	// Second distinct message increments to 2.
	sendIncoming("wa-in-2", 1700000002000, &waE2E.Message{Conversation: strPtr("world")})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after 2nd message = %d, want 2", convo.UnreadCount)
	}

	// Reaction and empty/protocol messages must not increment UnreadCount.
	sendIncoming("wa-react-1", 1700000003000, &waE2E.Message{
		ReactionMessage: &waE2E.ReactionMessage{
			Key:  &waCommon.MessageKey{RemoteJID: proto.String(peer.String()), ID: proto.String("wa-in-2")},
			Text: proto.String("👍"),
		},
	})
	sendIncoming("wa-empty-1", 1700000004000, &waE2E.Message{})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after reaction/empty = %d, want 2", convo.UnreadCount)
	}

	// Concurrent duplicate delivery of a new message ID increments exactly once.
	peer2 := watypes.NewJID("15559990001", watypes.DefaultUserServer)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.handleMessage(&waevents.Message{
				Info: watypes.MessageInfo{
					MessageSource: watypes.MessageSource{Chat: peer2, Sender: peer2},
					ID:            "wa-concurrent-1",
					Timestamp:     time.UnixMilli(1700000005000),
				},
				Message: &waE2E.Message{Conversation: strPtr("race check")},
			})
		}()
	}
	wg.Wait()
	convo2, err := store.GetConversation(waConversationID(peer2))
	if err != nil || convo2 == nil {
		t.Fatalf("GetConversation(peer2): %+v, %v", convo2, err)
	}
	if convo2.UnreadCount != 1 {
		t.Fatalf("UnreadCount after concurrent duplicate delivery = %d, want 1", convo2.UnreadCount)
	}
}

func TestHistorySyncDoesNotFalselyMarkOldChatsUnreadAndPreservesReadState(t *testing.T) {
	b, store, _, _ := newUnreadSyncTestBridge(t)
	oldChat := watypes.NewJID("15551110001", watypes.DefaultUserServer)
	unreadBootstrapChat := watypes.NewJID("15551110002", watypes.DefaultUserServer)
	alreadyReadChat := watypes.NewJID("15551110003", watypes.DefaultUserServer)
	onDemandChat := watypes.NewJID("15551110004", watypes.DefaultUserServer)

	// Seed alreadyReadChat as read at a newer timestamp than the history snapshot.
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: waConversationID(alreadyReadChat),
		Name:           "Already Read",
		LastMessageTS:  1700000500000,
		UnreadCount:    0,
		SourcePlatform: "whatsapp",
		Participants:   "[]",
	}); err != nil {
		t.Fatalf("seed alreadyReadChat: %v", err)
	}

	b.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
			Conversations: []*waHistorySync.Conversation{
				{
					ID:               proto.String(oldChat.String()),
					LastMsgTimestamp: proto.Uint64(1700000100),
					UnreadCount:      proto.Uint32(0),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									RemoteJID: proto.String(oldChat.String()),
									ID:        proto.String("hist-old-1"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(1700000100),
								Message:          &waE2E.Message{Conversation: strPtr("historical 1")},
							},
						},
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									RemoteJID: proto.String(oldChat.String()),
									ID:        proto.String("hist-old-2"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(1700000101),
								Message:          &waE2E.Message{Conversation: strPtr("historical 2")},
							},
						},
					},
				},
				{
					ID:               proto.String(unreadBootstrapChat.String()),
					LastMsgTimestamp: proto.Uint64(1700000200),
					UnreadCount:      proto.Uint32(3),
					Messages: []*waHistorySync.HistorySyncMsg{{
						Message: &waWeb.WebMessageInfo{
							Key: &waCommon.MessageKey{
								RemoteJID: proto.String(unreadBootstrapChat.String()),
								ID:        proto.String("hist-unread-1"),
								FromMe:    proto.Bool(false),
							},
							MessageTimestamp: proto.Uint64(1700000200),
							Message:          &waE2E.Message{Conversation: strPtr("unread on phone")},
						},
					}},
				},
				{
					ID:               proto.String(alreadyReadChat.String()),
					LastMsgTimestamp: proto.Uint64(1700000300),
					UnreadCount:      proto.Uint32(2),
					Messages: []*waHistorySync.HistorySyncMsg{{
						Message: &waWeb.WebMessageInfo{
							Key: &waCommon.MessageKey{
								RemoteJID: proto.String(alreadyReadChat.String()),
								ID:        proto.String("hist-read-1"),
								FromMe:    proto.Bool(false),
							},
							MessageTimestamp: proto.Uint64(1700000300),
							Message:          &waE2E.Message{Conversation: strPtr("older message")},
						},
					}},
				},
			},
		},
	})

	// ON_DEMAND backfill (e.g. undecryptable repair) must never mark chats unread.
	b.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID:               proto.String(onDemandChat.String()),
				LastMsgTimestamp: proto.Uint64(1700000400),
				UnreadCount:      proto.Uint32(4),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID: proto.String(onDemandChat.String()),
							ID:        proto.String("hist-ondemand-1"),
							FromMe:    proto.Bool(false),
						},
						MessageTimestamp: proto.Uint64(1700000400),
						Message:          &waE2E.Message{Conversation: strPtr("backfilled")},
					},
				}},
			}},
		},
	})

	if c, err := store.GetConversation(waConversationID(oldChat)); err != nil || c == nil || c.UnreadCount != 0 {
		t.Fatalf("oldChat = %+v (%v), want UnreadCount 0", c, err)
	}
	if c, err := store.GetConversation(waConversationID(unreadBootstrapChat)); err != nil || c == nil || c.UnreadCount != 3 {
		t.Fatalf("unreadBootstrapChat = %+v (%v), want UnreadCount 3", c, err)
	}
	if c, err := store.GetConversation(waConversationID(alreadyReadChat)); err != nil || c == nil || c.UnreadCount != 0 {
		t.Fatalf("alreadyReadChat = %+v (%v), want UnreadCount 0 (no resurrection)", c, err)
	}
	if c, err := store.GetConversation(waConversationID(onDemandChat)); err != nil || c == nil || c.UnreadCount != 0 {
		t.Fatalf("onDemandChat = %+v (%v), want UnreadCount 0", c, err)
	}

	// RECENT sync with MarkedAsUnread=true and UnreadCount=0 sets UnreadCount=1.
	markedChat := watypes.NewJID("15551110005", watypes.DefaultUserServer)
	b.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID:               proto.String(markedChat.String()),
				LastMsgTimestamp: proto.Uint64(1700000450),
				MarkedAsUnread:   proto.Bool(true),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID: proto.String(markedChat.String()),
							ID:        proto.String("hist-marked-1"),
							FromMe:    proto.Bool(false),
						},
						MessageTimestamp: proto.Uint64(1700000450),
						Message:          &waE2E.Message{Conversation: strPtr("marked unread")},
					},
				}},
			}},
		},
	})
	if c, err := store.GetConversation(waConversationID(markedChat)); err != nil || c == nil || c.UnreadCount != 1 {
		t.Fatalf("markedChat = %+v (%v), want UnreadCount 1", c, err)
	}
}

func TestLiveOutgoingSelfMessageAndSendClearUnreadCount(t *testing.T) {
	b, store, convChanges, _ := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15552220001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	// Incoming message sets UnreadCount = 1 at TS = 2000.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "wa-msg-in-1",
			Timestamp:     time.UnixMilli(1700000002000),
		},
		Message: &waE2E.Message{Conversation: strPtr("ping")},
	})

	// Older out-of-order IsFromMe message must preserve UnreadCount = 1.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
			ID:            "wa-msg-old-out",
			Timestamp:     time.UnixMilli(1700000001000),
		},
		Message: &waE2E.Message{Conversation: strPtr("older reply")},
	})
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after older outgoing echo = %d, want preserved 1", convo.UnreadCount)
	}

	// Newer live outgoing message from linked device clears UnreadCount to 0.
	beforeChanges := convChanges.Load()
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
			ID:            "wa-msg-out-1",
			Timestamp:     time.UnixMilli(1700000003000),
		},
		Message: &waE2E.Message{Conversation: strPtr("reply from phone")},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after linked-device reply = %d, want 0", convo.UnreadCount)
	}
	if convChanges.Load() <= beforeChanges {
		t.Fatalf("expected OnConversationsChange after clearing unread count")
	}

	// Another incoming message bumps UnreadCount back to 1; live self reaction clears it.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "wa-msg-in-2",
			Timestamp:     time.UnixMilli(1700000004000),
		},
		Message: &waE2E.Message{Conversation: strPtr("ping 2")},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after 2nd incoming = %d, want 1", convo.UnreadCount)
	}
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
			ID:            "wa-react-self",
			Timestamp:     time.UnixMilli(1700000005000),
		},
		Message: &waE2E.Message{
			ReactionMessage: &waE2E.ReactionMessage{
				Key:  &waCommon.MessageKey{RemoteJID: proto.String(peer.String()), ID: proto.String("wa-msg-in-2")},
				Text: proto.String("❤️"),
			},
		},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after live self reaction = %d, want 0", convo.UnreadCount)
	}

	// SendTextWithID from OpenMessage also clears UnreadCount to 0.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "wa-msg-in-3",
			Timestamp:     time.UnixMilli(1700000006000),
		},
		Message: &waE2E.Message{Conversation: strPtr("ping 3")},
	})
	origSend := sendTextMessage
	origConn := clientIsConnected
	defer func() {
		sendTextMessage = origSend
		clientIsConnected = origConn
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	sendTextMessage = func(*whatsmeow.Client, context.Context, watypes.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{
			ID:        "wa-msg-openmsg-1",
			Timestamp: time.UnixMilli(1700000007000),
		}, nil
	}
	b.connected = true
	if _, err := b.SendTextWithID(convID, "reply from openmessage", "", ""); err != nil {
		t.Fatalf("SendTextWithID(): %v", err)
	}
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after SendTextWithID = %d, want 0", convo.UnreadCount)
	}
}

func TestHandleReceiptReadSelfAndPlayedSelfSyncUnreadCount(t *testing.T) {
	b, store, convChanges, msgChanges := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15553330001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	var receiptCandidates atomic.Int32
	b.callbacks.OnReadReceiptCandidate = func(bridge.ReadReceiptCandidate) {
		receiptCandidates.Add(1)
	}

	// Two incoming messages: m1 at 1000, m2 at 2000.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m1",
			Timestamp:     time.UnixMilli(1700000001000),
		},
		Message: &waE2E.Message{Conversation: strPtr("first")},
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m2",
			Timestamp:     time.UnixMilli(1700000002000),
		},
		Message: &waE2E.Message{Conversation: strPtr("second")},
	})
	receiptCandidates.Store(0)

	// ReceiptTypeReadSelf naming only m1 leaves UnreadCount > 0 because m2 is newer.
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"m1"},
		Timestamp:     time.UnixMilli(1700000002500),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after partial ReadSelf(m1) = %d, want 2", convo.UnreadCount)
	}

	// Outgoing message after m2 does not block ReadSelf(m2) from clearing unread.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:out-after",
		ConversationID: convID,
		Body:           "out",
		TimestampMS:    1700000003000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "whatsapp",
		SourceID:       "out-after",
	}); err != nil {
		t.Fatalf("seed outgoing msg: %v", err)
	}
	if err := store.BumpConversationTimestamp(convID, 1700000003000); err != nil {
		t.Fatalf("bump ts: %v", err)
	}

	prevConvChanges := convChanges.Load()
	prevMsgChanges := msgChanges.Load()
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"m2"},
		Timestamp:     time.UnixMilli(1700000003500),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after ReadSelf(m2) = %d, want 0", convo.UnreadCount)
	}
	if convChanges.Load() <= prevConvChanges {
		t.Fatalf("expected OnConversationsChange to fire on ReadSelf")
	}
	if msgChanges.Load() != prevMsgChanges {
		t.Fatalf("OnMessagesChange fired unexpectedly on incoming ReadSelf")
	}
	m2, _ := store.GetMessageByID("whatsapp:m2")
	if m2.Status != "delivered" {
		t.Fatalf("incoming m2 status = %q, want delivered unchanged", m2.Status)
	}
	if receiptCandidates.Load() != 0 {
		t.Fatalf("OnReadReceiptCandidate calls = %d, want 0", receiptCandidates.Load())
	}

	// ReceiptTypePlayedSelf also clears UnreadCount.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m3",
			Timestamp:     time.UnixMilli(1700000004000),
		},
		Message: &waE2E.Message{Conversation: strPtr("voice/view-once")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"m3"},
		Timestamp:     time.UnixMilli(1700000004500),
		Type:          watypes.ReceiptTypePlayedSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after PlayedSelf(m3) = %d, want 0", convo.UnreadCount)
	}

	// Public read receipts enabled: ReceiptTypeRead with IsFromMe=true also clears UnreadCount.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m4",
			Timestamp:     time.UnixMilli(1700000005000),
		},
		Message: &waE2E.Message{Conversation: strPtr("public receipts on")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
		MessageIDs:    []watypes.MessageID{"m4"},
		Timestamp:     time.UnixMilli(1700000005500),
		Type:          watypes.ReceiptTypeRead,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after self ReceiptTypeRead = %d, want 0", convo.UnreadCount)
	}

	// Chat-level ReadSelf fallback when message ID is not stored: clears if timestamp >= LastMessageTS, ignores stale.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m5",
			Timestamp:     time.UnixMilli(1700000006000),
		},
		Message: &waE2E.Message{Conversation: strPtr("latest")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"unstored-id"},
		Timestamp:     time.UnixMilli(1700000005999),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after stale unstored ReadSelf = %d, want 1", convo.UnreadCount)
	}
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"unstored-id"},
		Timestamp:     time.UnixMilli(1700000006000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after fresh unstored ReadSelf = %d, want 0", convo.UnreadCount)
	}
}

func TestHandleMarkChatAsReadSyncsReadAndUnreadWithStaleGuards(t *testing.T) {
	b, store, convChanges, _ := newUnreadSyncTestBridge(t)
	lid := watypes.NewJID("134149377675278", watypes.HiddenUserServer)
	pn := watypes.NewJID("15554440001", watypes.DefaultUserServer)
	b.client.Store.LIDs = &testLIDStore{
		NoopStore: wastore.NoopStore{},
		lidToPN:   map[string]watypes.JID{lid.String(): pn},
	}
	convID := waConversationID(pn)

	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: pn, Sender: pn},
			ID:            "mark-1",
			Timestamp:     time.UnixMilli(1700000010000),
		},
		Message: &waE2E.Message{Conversation: strPtr("hello")},
	})

	// Stale FromFullSync read action (before LastMessageTS) must be ignored.
	b.applyEvent(&waevents.MarkChatAsRead{
		JID:          pn,
		Timestamp:    time.UnixMilli(1700000009000),
		FromFullSync: true,
		Action:       &waSyncAction.MarkChatAsReadAction{Read: boolPtr(true)},
	})
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after stale full-sync MarkChatAsRead = %d, want 1", convo.UnreadCount)
	}

	// Zero-timestamp FromFullSync must also be ignored.
	b.applyEvent(&waevents.MarkChatAsRead{
		JID:          pn,
		FromFullSync: true,
		Action:       &waSyncAction.MarkChatAsReadAction{Read: boolPtr(true)},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after zero-ts full-sync MarkChatAsRead = %d, want 1", convo.UnreadCount)
	}

	// Stale MessageRange (covering only up to 1700000005s < 1700000010s) must be ignored.
	b.applyEvent(&waevents.MarkChatAsRead{
		JID:       pn,
		Timestamp: time.UnixMilli(1700000012000),
		Action: &waSyncAction.MarkChatAsReadAction{
			Read: boolPtr(true),
			MessageRange: &waSyncAction.SyncActionMessageRange{
				LastMessageTimestamp: proto.Int64(1700000005),
			},
		},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after older MessageRange MarkChatAsRead = %d, want 1", convo.UnreadCount)
	}

	// Valid MarkChatAsRead (even addressed by LID JID) clears UnreadCount and fires callback.
	prevChanges := convChanges.Load()
	b.applyEvent(&waevents.MarkChatAsRead{
		JID:       lid,
		Timestamp: time.UnixMilli(1700000010000),
		Action: &waSyncAction.MarkChatAsReadAction{
			Read: boolPtr(true),
			MessageRange: &waSyncAction.SyncActionMessageRange{
				LastMessageTimestamp: proto.Int64(1700000010),
			},
		},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after valid MarkChatAsRead = %d, want 0", convo.UnreadCount)
	}
	if convChanges.Load() <= prevChanges {
		t.Fatalf("expected OnConversationsChange to fire on MarkChatAsRead(read=true)")
	}

	// Explicit mark-unread sets UnreadCount = 1 when UnreadCount == 0.
	prevChanges = convChanges.Load()
	b.applyEvent(&waevents.MarkChatAsRead{
		JID:       pn,
		Timestamp: time.UnixMilli(1700000011000),
		Action:    &waSyncAction.MarkChatAsReadAction{Read: boolPtr(false)},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after MarkChatAsRead(read=false) = %d, want 1", convo.UnreadCount)
	}
	if convChanges.Load() <= prevChanges {
		t.Fatalf("expected OnConversationsChange to fire on MarkChatAsRead(read=false)")
	}
}
