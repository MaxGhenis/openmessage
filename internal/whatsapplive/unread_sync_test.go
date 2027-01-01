package whatsapplive

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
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

func TestLiveInboundMessagesIncrementDeduplicateAndSkipStatusNewsletters(t *testing.T) {
	b, store, convChanges, _ := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15551234567", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	sendIncoming := func(chat, sender watypes.JID, id string, ts int64, msg *waE2E.Message) {
		b.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: chat, Sender: sender},
				ID:            watypes.MessageID(id),
				Timestamp:     time.UnixMilli(ts),
			},
			Message: msg,
		})
	}

	sendIncoming(peer, peer, "wa-in-1", 1700000001000, &waE2E.Message{Conversation: strPtr("hello")})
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

	// Mark favorite and mute locally; subsequent incoming messages and unread
	// lowering must touch only unread_count / last_message_ts, never clobbering
	// local conversation preferences.
	if err := store.SetConversationFavorite(convID, true); err != nil {
		t.Fatalf("SetConversationFavorite: %v", err)
	}
	if err := store.SetConversationNotificationMode(convID, db.NotificationModeMuted); err != nil {
		t.Fatalf("SetConversationNotificationMode: %v", err)
	}

	// Duplicate message ID must not double-increment.
	sendIncoming(peer, peer, "wa-in-1", 1700000001000, &waE2E.Message{Conversation: strPtr("hello")})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after duplicate message = %d, want 1", convo.UnreadCount)
	}

	// Second distinct message increments to 2 and preserves favorite/muted flags.
	sendIncoming(peer, peer, "wa-in-2", 1700000002000, &waE2E.Message{Conversation: strPtr("world")})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after 2nd message = %d, want 2", convo.UnreadCount)
	}
	if !convo.IsFavorite || convo.NotificationMode != db.NotificationModeMuted {
		t.Fatalf("local flags clobbered: favorite=%v notification_mode=%q", convo.IsFavorite, convo.NotificationMode)
	}

	// Reaction and empty/protocol messages must not increment.
	sendIncoming(peer, peer, "wa-react-1", 1700000003000, &waE2E.Message{
		ReactionMessage: &waE2E.ReactionMessage{
			Key:  &waCommon.MessageKey{RemoteJID: proto.String(peer.String()), ID: proto.String("wa-in-2")},
			Text: proto.String("👍"),
		},
	})
	sendIncoming(peer, peer, "wa-empty-1", 1700000004000, &waE2E.Message{})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after reaction/empty = %d, want 2", convo.UnreadCount)
	}

	// Status updates (BroadcastServer) and newsletters (NewsletterServer) must not increment UnreadCount.
	statusChat := watypes.NewJID("status", watypes.BroadcastServer)
	newsletterChat := watypes.NewJID("120363111111111111", watypes.NewsletterServer)
	sendIncoming(statusChat, peer, "wa-status-1", 1700000004500, &waE2E.Message{Conversation: strPtr("status update")})
	sendIncoming(newsletterChat, newsletterChat, "wa-news-1", 1700000004600, &waE2E.Message{Conversation: strPtr("newsletter post")})
	if c, err := store.GetConversation(waConversationID(statusChat)); err != nil || c == nil || c.UnreadCount != 0 {
		t.Fatalf("statusChat = %+v (%v), want UnreadCount 0", c, err)
	}
	if c, err := store.GetConversation(waConversationID(newsletterChat)); err != nil || c == nil || c.UnreadCount != 0 {
		t.Fatalf("newsletterChat = %+v (%v), want UnreadCount 0", c, err)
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

func TestHistorySyncDoesNotApplyUnreadCounts(t *testing.T) {
	b, store, _, _ := newUnreadSyncTestBridge(t)
	bootstrapChat := watypes.NewJID("15551110002", watypes.DefaultUserServer)
	recentMarkedChat := watypes.NewJID("15551110005", watypes.DefaultUserServer)
	onDemandChat := watypes.NewJID("15551110004", watypes.DefaultUserServer)

	b.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID:               proto.String(bootstrapChat.String()),
				LastMsgTimestamp: proto.Uint64(1700000200),
				UnreadCount:      proto.Uint32(3),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID: proto.String(bootstrapChat.String()),
							ID:        proto.String("hist-unread-1"),
							FromMe:    proto.Bool(false),
						},
						MessageTimestamp: proto.Uint64(1700000200),
						Message:          &waE2E.Message{Conversation: strPtr("unread on phone")},
					},
				}},
			}},
		},
	})

	b.handleHistorySync(&waevents.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID:               proto.String(recentMarkedChat.String()),
				LastMsgTimestamp: proto.Uint64(1700000450),
				MarkedAsUnread:   proto.Bool(true),
				Messages: []*waHistorySync.HistorySyncMsg{{
					Message: &waWeb.WebMessageInfo{
						Key: &waCommon.MessageKey{
							RemoteJID: proto.String(recentMarkedChat.String()),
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

	for name, jid := range map[string]watypes.JID{
		"bootstrapChat":    bootstrapChat,
		"recentMarkedChat": recentMarkedChat,
		"onDemandChat":     onDemandChat,
	} {
		if c, err := store.GetConversation(waConversationID(jid)); err != nil || c == nil || c.UnreadCount != 0 {
			t.Fatalf("%s = %+v (%v), want UnreadCount 0", name, c, err)
		}
	}
}

func TestOutgoingSendsPhoneEchoesAndReactionsLeaveUnreadCountAlone(t *testing.T) {
	b, store, _, _ := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15552220001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	// Incoming message sets UnreadCount = 1.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "wa-msg-in-1",
			Timestamp:     time.UnixMilli(1700000002000),
		},
		Message: &waE2E.Message{Conversation: strPtr("ping")},
	})

	// Own message echo from phone leaves UnreadCount = 1.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
			ID:            "wa-msg-out-1",
			Timestamp:     time.UnixMilli(1700000003000),
		},
		Message: &waE2E.Message{Conversation: strPtr("reply from phone")},
	})
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after phone echo = %d, want 1", convo.UnreadCount)
	}

	// Own reaction from phone leaves UnreadCount = 1.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
			ID:            "wa-react-self",
			Timestamp:     time.UnixMilli(1700000005000),
		},
		Message: &waE2E.Message{
			ReactionMessage: &waE2E.ReactionMessage{
				Key:  &waCommon.MessageKey{RemoteJID: proto.String(peer.String()), ID: proto.String("wa-msg-in-1")},
				Text: proto.String("❤️"),
			},
		},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after own reaction = %d, want 1", convo.UnreadCount)
	}

	// Scheduled/outgoing sends via SendTextWithID and SendMediaContextWithID leave UnreadCount = 1.
	origSend := sendTextMessage
	origUpload := uploadMedia
	origConn := clientIsConnected
	defer func() {
		sendTextMessage = origSend
		uploadMedia = origUpload
		clientIsConnected = origConn
	}()
	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	sendTextMessage = func(*whatsmeow.Client, context.Context, watypes.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{
			ID:        "wa-msg-scheduled-1",
			Timestamp: time.UnixMilli(1700000007000),
		}, nil
	}
	uploadMedia = func(*whatsmeow.Client, context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
		return whatsmeow.UploadResponse{URL: "https://example.test/media", DirectPath: "/media"}, nil
	}
	b.connected = true
	if _, err := b.SendTextWithID(convID, "scheduled morning message", "", ""); err != nil {
		t.Fatalf("SendTextWithID(): %v", err)
	}
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after SendTextWithID = %d, want 1", convo.UnreadCount)
	}
	if _, err := b.SendMediaContextWithID(context.Background(), convID, []byte("img"), "pic.png", "image/png", "morning pic", "", ""); err != nil {
		t.Fatalf("SendMediaContextWithID(): %v", err)
	}
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after SendMediaContextWithID = %d, want 1", convo.UnreadCount)
	}
}

func TestHandleReceiptReadSelfLowersCountSameSecondAndPendingBeforeMessage(t *testing.T) {
	b, store, convChanges, msgChanges := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15553330001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	var receiptCandidates atomic.Int32
	b.callbacks.OnReadReceiptCandidate = func(bridge.ReadReceiptCandidate) {
		receiptCandidates.Add(1)
	}

	// Two incoming messages across different seconds: m1 at 1s, m2 at 2s.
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

	// Partial ReadSelf(m1) lowers UnreadCount from 2 to 1 (leaving m2 unread).
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"m1"},
		Timestamp:     time.UnixMilli(1700000002500),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after partial ReadSelf(m1) = %d, want 1", convo.UnreadCount)
	}

	// A tombstone notice newer than m2 must not block lowering UnreadCount to 0.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:notice-1",
		ConversationID: convID,
		Body:           "notice",
		TimestampMS:    1700000002500,
		Status:         "TOMBSTONE_PROTOCOL_SWITCH_TO_RCS",
		IsFromMe:       false,
		SourcePlatform: "whatsapp",
		SourceID:       "notice-1",
	}); err != nil {
		t.Fatalf("seed notice: %v", err)
	}

	// ReadSelf(m2) lowers UnreadCount to 0 and fires OnConversationsChange without changing m2 status.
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

	// Two incoming messages in the SAME second (1700000010000ms):
	// receipt for only one leaves UnreadCount = 1; receipt for both lowers to 0.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "same-sec-1",
			Timestamp:     time.UnixMilli(1700000010000),
		},
		Message: &waE2E.Message{Conversation: strPtr("same second 1")},
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "same-sec-2",
			Timestamp:     time.UnixMilli(1700000010000),
		},
		Message: &waE2E.Message{Conversation: strPtr("same second 2")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"same-sec-1"},
		Timestamp:     time.UnixMilli(1700000010500),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after ReadSelf(same-sec-1) = %d, want 1", convo.UnreadCount)
	}
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"same-sec-2"},
		Timestamp:     time.UnixMilli(1700000011000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after sequential ReadSelf(same-sec-2) = %d, want 0", convo.UnreadCount)
	}

	// ReceiptTypePlayedSelf and public self ReceiptTypeRead lower UnreadCount to 0.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m3",
			Timestamp:     time.UnixMilli(1700000012000),
		},
		Message: &waE2E.Message{Conversation: strPtr("voice/view-once")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"m3"},
		Timestamp:     time.UnixMilli(1700000012500),
		Type:          watypes.ReceiptTypePlayedSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after PlayedSelf(m3) = %d, want 0", convo.UnreadCount)
	}

	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m4",
			Timestamp:     time.UnixMilli(1700000013000),
		},
		Message: &waE2E.Message{Conversation: strPtr("public receipts on")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
		MessageIDs:    []watypes.MessageID{"m4"},
		Timestamp:     time.UnixMilli(1700000013500),
		Type:          watypes.ReceiptTypeRead,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after self ReceiptTypeRead = %d, want 0", convo.UnreadCount)
	}

	// Receipt with an unstored ID must NOT fall back to receipt timestamp to clear
	// earlier unread messages, and when the late message arrives it must not count.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "m5",
			Timestamp:     time.UnixMilli(1700000014000),
		},
		Message: &waE2E.Message{Conversation: strPtr("still unread")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"late-m6"},
		Timestamp:     time.UnixMilli(1700000015000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after unstored ReadSelf(late-m6) = %d, want 1 (no timestamp fallback)", convo.UnreadCount)
	}
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "late-m6",
			Timestamp:     time.UnixMilli(1700000015000),
		},
		Message: &waE2E.Message{Conversation: strPtr("arrived after its receipt")},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after late-m6 arrival = %d, want 1 (pre-read not counted)", convo.UnreadCount)
	}
	storedLate, err := store.GetMessageByID("whatsapp:late-m6")
	if err != nil || storedLate == nil {
		t.Fatalf("expected late-m6 to be stored, got %+v (%v)", storedLate, err)
	}

	// Re-delivering the same receipt for late-m6 after late-m6 is stored must
	// leave m5 unread (UnreadCount == 1).
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"late-m6"},
		Timestamp:     time.UnixMilli(1700000015500),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after repeated ReadSelf(late-m6) = %d, want 1 (m5 still unread)", convo.UnreadCount)
	}

	// Empty MessageIDs is ignored without touching UnreadCount.
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		Timestamp:     time.UnixMilli(1700000016000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after empty-IDs ReadSelf = %d, want 1", convo.UnreadCount)
	}
}

func TestEarlyReadSurvivesReopenAndPrunesAfter30Days(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store1, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New(1): %v", err)
	}
	ownJID := watypes.NewJID("15550000100", watypes.DefaultUserServer)
	b1 := &Bridge{
		store:  store1,
		client: &whatsmeow.Client{Store: &wastore.Device{ID: &ownJID}},
	}

	peer := watypes.NewJID("15554440001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	// One unread message already in the chat, plus an early read receipt for a
	// message that hasn't arrived before restart.
	b1.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "still-unread-before-restart",
			Timestamp:     time.UnixMilli(1700000001000),
		},
		Message: &waE2E.Message{Conversation: strPtr("unread")},
	})
	b1.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"early-across-restart"},
		Timestamp:     time.UnixMilli(1700000002000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	if err := store1.Close(); err != nil {
		t.Fatalf("store1.Close(): %v", err)
	}

	// Seed an expired (>30d) unread=0 row and a fresh unread=0 row, then reopen
	// the store to verify expired unread=0 cleanup preserves active state.
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	staleMS := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	freshMS := time.Now().Add(-1 * time.Hour).UnixMilli()
	if _, err := rawDB.Exec(`
		INSERT INTO whatsapp_read_state (message_id, unread, at_ms) VALUES
			('whatsapp:expired-pre-read', 0, ?),
			('whatsapp:fresh-pre-read', 0, ?)
	`, staleMS, freshMS); err != nil {
		t.Fatalf("seed whatsapp_read_state: %v", err)
	}
	if _, err := rawDB.Exec(`UPDATE whatsapp_read_state SET at_ms = ? WHERE message_id = 'whatsapp:still-unread-before-restart'`, staleMS); err != nil {
		t.Fatalf("backdate unread=1 row: %v", err)
	}
	_ = rawDB.Close()

	store2, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New(2): %v", err)
	}
	defer store2.Close()
	b2 := &Bridge{
		store:  store2,
		client: &whatsmeow.Client{Store: &wastore.Device{ID: &ownJID}},
	}

	// Early read must survive the restart and prevent counting when the message arrives.
	b2.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "early-across-restart",
			Timestamp:     time.UnixMilli(1700000002000),
		},
		Message: &waE2E.Message{Conversation: strPtr("arrived after restart")},
	})
	convo, err := store2.GetConversation(convID)
	if err != nil || convo == nil {
		t.Fatalf("GetConversation: %+v (%v)", convo, err)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after early-read arrival post-restart = %d, want 1", convo.UnreadCount)
	}

	// Verify 30-day pruning removed expired unread=0 while preserving fresh unread=0 and old unread=1.
	rawDB2, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open(2): %v", err)
	}
	defer rawDB2.Close()
	var expiredCount, freshCount, unreadCount int
	_ = rawDB2.QueryRow(`SELECT COUNT(*) FROM whatsapp_read_state WHERE message_id = 'whatsapp:expired-pre-read'`).Scan(&expiredCount)
	_ = rawDB2.QueryRow(`SELECT COUNT(*) FROM whatsapp_read_state WHERE message_id = 'whatsapp:fresh-pre-read'`).Scan(&freshCount)
	_ = rawDB2.QueryRow(`SELECT COUNT(*) FROM whatsapp_read_state WHERE message_id = 'whatsapp:still-unread-before-restart' AND unread = 1`).Scan(&unreadCount)
	if expiredCount != 0 || freshCount != 1 || unreadCount != 1 {
		t.Fatalf("read state counts (expired=%d, fresh=%d, unread=%d), want (0, 1, 1)", expiredCount, freshCount, unreadCount)
	}
}

func TestMarkConversationReadOnPageThenSameSecondMessage(t *testing.T) {
	b, store, _, _ := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15557770001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "page-m1",
			Timestamp:     time.UnixMilli(1700000020000),
		},
		Message: &waE2E.Message{Conversation: strPtr("read on page")},
	})
	if err := store.MarkConversationRead(convID); err != nil {
		t.Fatalf("MarkConversationRead: %v", err)
	}
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after MarkConversationRead = %d, want 0", convo.UnreadCount)
	}

	// Second message arrives in the same second after reading on the page.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "page-m2",
			Timestamp:     time.UnixMilli(1700000020000),
		},
		Message: &waE2E.Message{Conversation: strPtr("arrived right after")},
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after same-second message = %d, want 1", convo.UnreadCount)
	}

	// A receipt for page-m1 must not clear page-m2.
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"page-m1"},
		Timestamp:     time.UnixMilli(1700000021000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after ReadSelf(page-m1) = %d, want 1", convo.UnreadCount)
	}

	// A receipt for page-m2 lowers UnreadCount to 0.
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"page-m2"},
		Timestamp:     time.UnixMilli(1700000022000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after ReadSelf(page-m2) = %d, want 0", convo.UnreadCount)
	}
}

func TestPlaceholderOwnIDWithoutSourceIDAndBlockedPlaceholderDelete(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ownJID := watypes.NewJID("15550000100", watypes.DefaultUserServer)
	b := &Bridge{
		store:  store,
		client: &whatsmeow.Client{Store: &wastore.Device{ID: &ownJID}},
	}

	peer := watypes.NewJID("15558880001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	// Case 1: Placeholder has the message's own ID and no source_id.
	// Store it via handleMessage so it is counted once, then clear source_id.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "own-ph-1",
			Timestamp:     time.UnixMilli(1700000030000),
		},
		Message: &waE2E.Message{Conversation: strPtr("[Audio]")},
	})
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.Exec(`UPDATE messages SET source_id = '' WHERE message_id = 'whatsapp:own-ph-1'`); err != nil {
		t.Fatalf("clear source_id: %v", err)
	}

	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "own-ph-1",
			Timestamp:     time.UnixMilli(1700000030000),
		},
		Message: &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				Mimetype:      strPtr("audio/ogg"),
				URL:           strPtr("https://cdn.example.test/own-ph-1"),
				DirectPath:    strPtr("/mms/own-ph-1"),
				MediaKey:      []byte{0x01, 0x02},
				FileEncSHA256: []byte{0x03, 0x04},
				FileSHA256:    []byte{0x05, 0x06},
				FileLength:    uint64Ptr(9),
			},
		},
	})
	filled, err := store.GetMessageByID("whatsapp:own-ph-1")
	if err != nil || filled == nil || filled.MediaID == "" || filled.SourceID != "own-ph-1" {
		t.Fatalf("expected own-ph-1 to stay and be filled in, got %+v (%v)", filled, err)
	}
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after own-ID placeholder fill = %d, want 1", convo.UnreadCount)
	}

	// Case 2: Distinct placeholder that fails to delete must not roll back the
	// repaired media message or double-count unread_count.
	peer2 := watypes.NewJID("15558880002", watypes.DefaultUserServer)
	convID2 := waConversationID(peer2)
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer2, Sender: peer2},
			ID:            "old-ph-blocked",
			Timestamp:     time.UnixMilli(1700000040000),
		},
		Message: &waE2E.Message{Conversation: strPtr("[Audio]")},
	})
	if _, err := rawDB.Exec(`
		CREATE TRIGGER block_placeholder_delete BEFORE DELETE ON messages
		WHEN OLD.message_id = 'whatsapp:old-ph-blocked'
		BEGIN
			SELECT RAISE(ABORT, 'blocked');
		END
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer2, Sender: peer2},
			ID:            "new-media-kept",
			Timestamp:     time.UnixMilli(1700000040000),
		},
		Message: &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				Mimetype:      strPtr("audio/ogg"),
				URL:           strPtr("https://cdn.example.test/new-media-kept"),
				DirectPath:    strPtr("/mms/new-media-kept"),
				MediaKey:      []byte{0x01, 0x02},
				FileEncSHA256: []byte{0x03, 0x04},
				FileSHA256:    []byte{0x05, 0x06},
				FileLength:    uint64Ptr(9),
			},
		},
	})

	kept, err := store.GetMessageByID("whatsapp:new-media-kept")
	if err != nil || kept == nil || kept.MediaID == "" {
		t.Fatalf("expected new-media-kept to be stored despite blocked delete, got %+v (%v)", kept, err)
	}
	if oldPH, err := store.GetMessageByID("whatsapp:old-ph-blocked"); err != nil || oldPH == nil {
		t.Fatalf("expected old-ph-blocked to remain when trigger blocks delete, got %+v (%v)", oldPH, err)
	}
	convo2, _ := store.GetConversation(convID2)
	if convo2.UnreadCount != 1 {
		t.Fatalf("UnreadCount after blocked placeholder replacement = %d, want 1", convo2.UnreadCount)
	}
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer2, Sender: peer2},
		MessageIDs:    []watypes.MessageID{"new-media-kept"},
		Timestamp:     time.UnixMilli(1700000041000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo2, _ = store.GetConversation(convID2)
	if convo2.UnreadCount != 0 {
		t.Fatalf("UnreadCount after reading new-media-kept = %d, want 0", convo2.UnreadCount)
	}

	// Case 3: Distinct unread placeholder that is deleted normally transfers its
	// unread mark to the replacement media message without double-counting.
	peer3 := watypes.NewJID("15558880003", watypes.DefaultUserServer)
	convID3 := waConversationID(peer3)
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer3, Sender: peer3},
			ID:            "old-ph-ok",
			Timestamp:     time.UnixMilli(1700000050000),
		},
		Message: &waE2E.Message{Conversation: strPtr("[Audio]")},
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer3, Sender: peer3},
			ID:            "new-media-ok",
			Timestamp:     time.UnixMilli(1700000050000),
		},
		Message: &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				Mimetype:      strPtr("audio/ogg"),
				URL:           strPtr("https://cdn.example.test/new-media-ok"),
				DirectPath:    strPtr("/mms/new-media-ok"),
				MediaKey:      []byte{0x01, 0x02},
				FileEncSHA256: []byte{0x03, 0x04},
				FileSHA256:    []byte{0x05, 0x06},
				FileLength:    uint64Ptr(9),
			},
		},
	})
	if oldPH, err := store.GetMessageByID("whatsapp:old-ph-ok"); err != nil || oldPH != nil {
		t.Fatalf("expected old-ph-ok to be deleted, got %+v (%v)", oldPH, err)
	}
	convo3, _ := store.GetConversation(convID3)
	if convo3.UnreadCount != 1 {
		t.Fatalf("UnreadCount after normal placeholder replacement = %d, want 1", convo3.UnreadCount)
	}
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer3, Sender: peer3},
		MessageIDs:    []watypes.MessageID{"new-media-ok"},
		Timestamp:     time.UnixMilli(1700000051000),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	convo3, _ = store.GetConversation(convID3)
	if convo3.UnreadCount != 0 {
		t.Fatalf("UnreadCount after reading new-media-ok = %d, want 0", convo3.UnreadCount)
	}
}

func TestRevokeUnreadMessageLowersCount(t *testing.T) {
	b, store, convChanges, msgChanges := newUnreadSyncTestBridge(t)
	peer := watypes.NewJID("15556660001", watypes.DefaultUserServer)
	convID := waConversationID(peer)

	// Seed an already-read older message, then two live unread messages.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "rev-old-read",
			Timestamp:     time.UnixMilli(1700000001000),
		},
		Message: &waE2E.Message{Conversation: strPtr("old read")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"rev-old-read"},
		Timestamp:     time.UnixMilli(1700000001500),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "rev-unread-1",
			Timestamp:     time.UnixMilli(1700000002000),
		},
		Message: &waE2E.Message{Conversation: strPtr("unread 1")},
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "rev-unread-2",
			Timestamp:     time.UnixMilli(1700000003000),
		},
		Message: &waE2E.Message{Conversation: strPtr("unread 2")},
	})
	// Also seed a newer already-read incoming message and an outgoing message
	// that will later be revoked.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "rev-newer-read",
			Timestamp:     time.UnixMilli(1700000003500),
		},
		Message: &waE2E.Message{Conversation: strPtr("newer read")},
	})
	b.handleReceipt(&waevents.Receipt{
		MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
		MessageIDs:    []watypes.MessageID{"rev-newer-read"},
		Timestamp:     time.UnixMilli(1700000003600),
		Type:          watypes.ReceiptTypeReadSelf,
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, IsFromMe: true},
			ID:            "rev-own-out",
			Timestamp:     time.UnixMilli(1700000004000),
		},
		Message: &waE2E.Message{Conversation: strPtr("mine")},
	})
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("initial UnreadCount = %d, want 2", convo.UnreadCount)
	}

	revoke := func(fromMe bool, targetID string, ts int64) {
		b.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer, IsFromMe: fromMe},
				ID:            watypes.MessageID("revoke-" + targetID),
				Timestamp:     time.UnixMilli(ts),
			},
			Message: &waE2E.Message{
				ProtocolMessage: &waE2E.ProtocolMessage{
					Type: waE2E.ProtocolMessage_REVOKE.Enum(),
					Key:  &waCommon.MessageKey{RemoteJID: proto.String(peer.String()), ID: proto.String(targetID)},
				},
			},
		})
	}

	// Revoking the already-read older and newer messages leaves UnreadCount = 2.
	revoke(false, "rev-old-read", 1700000005000)
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after revoking already-read older message = %d, want 2", convo.UnreadCount)
	}
	revoke(false, "rev-newer-read", 1700000005500)
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after revoking already-read newer message = %d, want 2", convo.UnreadCount)
	}

	// Revoking an outgoing message leaves UnreadCount = 2.
	revoke(true, "rev-own-out", 1700000006000)
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount after revoking outgoing message = %d, want 2", convo.UnreadCount)
	}

	// Revoking an unread incoming message lowers UnreadCount from 2 to 1 and fires callbacks.
	prevConvChanges := convChanges.Load()
	prevMsgChanges := msgChanges.Load()
	revoke(false, "rev-unread-2", 1700000007000)
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after revoking unread message = %d, want 1", convo.UnreadCount)
	}
	if convChanges.Load() <= prevConvChanges {
		t.Fatalf("expected OnConversationsChange on unread revoke")
	}
	if msgChanges.Load() <= prevMsgChanges {
		t.Fatalf("expected OnMessagesChange on revoke")
	}
	if gone, err := store.GetMessageByID("whatsapp:rev-unread-2"); err != nil || gone != nil {
		t.Fatalf("expected rev-unread-2 to be deleted, got %+v (%v)", gone, err)
	}

	// Duplicate revoke for the same deleted message does not double-decrement.
	revoke(false, "rev-unread-2", 1700000007500)
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after duplicate revoke = %d, want 1", convo.UnreadCount)
	}

	// Revoking the final unread message lowers UnreadCount to 0.
	revoke(false, "rev-unread-1", 1700000008000)
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after revoking last unread message = %d, want 0", convo.UnreadCount)
	}
}
