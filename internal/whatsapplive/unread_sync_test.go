package whatsapplive

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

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

func newUnreadSyncTestBridgeWithPath(t *testing.T) (*Bridge, *db.Store, string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	store, err := db.New(dbPath)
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
				ID:   &ownJID,
				LIDs: &wastore.NoopStore{},
			},
		},
		callbacks: Callbacks{
			OnConversationsChange: func() { convChanges.Add(1) },
			OnMessagesChange:      func(string) { msgChanges.Add(1) },
		},
	}
	return b, store, dbPath, &convChanges, &msgChanges
}

func newUnreadSyncTestBridge(t *testing.T) (*Bridge, *db.Store, *atomic.Int32, *atomic.Int32) {
	b, store, _, convChanges, msgChanges := newUnreadSyncTestBridgeWithPath(t)
	return b, store, convChanges, msgChanges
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
	b, store, dbPath, _, _ := newUnreadSyncTestBridgeWithPath(t)
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()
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
	var readStateRows int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM whatsapp_read_state WHERE message_id = 'whatsapp:page-m1'`).Scan(&readStateRows); err != nil {
		t.Fatalf("query whatsapp_read_state: %v", err)
	}
	if readStateRows != 0 {
		t.Fatalf("whatsapp_read_state rows for page-m1 after MarkConversationRead = %d, want 0", readStateRows)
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

func TestRevokedMessageTombstonePreventsLateUnreadAndCrossChatDelivery(t *testing.T) {
	b, store, dbPath, _, _ := newUnreadSyncTestBridgeWithPath(t)
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()

	peerA := watypes.NewJID("15557000001", watypes.DefaultUserServer)
	peerB := watypes.NewJID("15557000002", watypes.DefaultUserServer)
	convA := waConversationID(peerA)
	convB := waConversationID(peerB)

	// Case 1: Revoke arrives before the message itself; late copy is stored as
	// main does, but must not be marked unread.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peerA, Sender: peerA},
			ID:            "revoke-before-arrival",
			Timestamp:     time.UnixMilli(1700000010000),
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: waE2E.ProtocolMessage_REVOKE.Enum(),
				Key:  &waCommon.MessageKey{RemoteJID: proto.String(peerA.String()), ID: proto.String("late-tombstoned-1")},
			},
		},
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peerA, Sender: peerA},
			ID:            "late-tombstoned-1",
			Timestamp:     time.UnixMilli(1700000010500),
		},
		Message: &waE2E.Message{Conversation: strPtr("ghost")},
	})
	if stored, err := store.GetMessageByID("whatsapp:late-tombstoned-1"); err != nil || stored == nil {
		t.Fatalf("expected late tombstoned message to be stored like main, got %+v (%v)", stored, err)
	}
	convoA, _ := store.GetConversation(convA)
	if convoA.UnreadCount != 0 {
		t.Fatalf("UnreadCount after tombstoned late arrival = %d, want 0", convoA.UnreadCount)
	}

	// Case 2: Unread message arrives under convA, then arrives again under convB.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peerA, Sender: peerA},
			ID:            "cross-chat-1",
			Timestamp:     time.UnixMilli(1700000011000),
		},
		Message: &waE2E.Message{Conversation: strPtr("moved chat")},
	})
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peerB, Sender: peerB},
			ID:            "cross-chat-seed-b",
			Timestamp:     time.UnixMilli(1700000011500),
		},
		Message: &waE2E.Message{Conversation: strPtr("seed b")},
	})
	if err := store.StoreWhatsAppEchoAndDeliveryEvidenceWithUnread(&db.Message{
		MessageID:      "whatsapp:cross-chat-1",
		ConversationID: convB,
		Body:           "moved chat",
		TimestampMS:    1700000011000,
		SourcePlatform: "whatsapp",
		SourceID:       "cross-chat-1",
	}, true, ""); err != nil {
		t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidenceWithUnread(cross-chat): %v", err)
	}
	convoA, _ = store.GetConversation(convA)
	convoB, _ := store.GetConversation(convB)
	if convoA.UnreadCount != 0 || convoB.UnreadCount != 2 {
		t.Fatalf("cross-chat unread counts = (%d, %d), want (0, 2)", convoA.UnreadCount, convoB.UnreadCount)
	}

	// Case 3: Leaving a group deletes its whatsapp_read_state rows via trigger.
	groupJID := watypes.NewJID("120363000000009999", watypes.GroupServer)
	groupConvID := waConversationID(groupJID)
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: groupJID, Sender: peerA, IsGroup: true},
			ID:            "group-leave-msg-1",
			Timestamp:     time.UnixMilli(1700000012000),
		},
		Message: &waE2E.Message{Conversation: strPtr("hi group")},
	})
	ownJID := watypes.NewJID("15550000100", watypes.DefaultUserServer)
	b.handleGroupInfo(&waevents.GroupInfo{
		JID:   groupJID,
		Leave: []watypes.JID{ownJID},
	})
	if _, err := store.GetConversation(groupConvID); err == nil {
		t.Fatalf("expected left group %s to be deleted", groupConvID)
	}
	var orphanUnread int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM whatsapp_read_state WHERE message_id = 'whatsapp:group-leave-msg-1'`).Scan(&orphanUnread); err != nil {
		t.Fatalf("query orphan read state: %v", err)
	}
	if orphanUnread != 0 {
		t.Fatalf("orphan read state count after leaving group = %d, want 0", orphanUnread)
	}
}

func assertWhatsAppUnreadInvariants(t *testing.T, rawDB *sql.DB, step int, action string) {
	t.Helper()
	rows, err := rawDB.Query(`
		SELECT c.conversation_id,
		       c.unread_count,
		       (
		           SELECT COUNT(*)
		           FROM whatsapp_read_state rs
		           JOIN messages m ON m.message_id = rs.message_id
		           WHERE m.conversation_id = c.conversation_id
		             AND rs.unread = 1
		       ) AS row_cnt
		FROM conversations c
		WHERE c.source_platform = 'whatsapp' OR c.conversation_id LIKE 'whatsapp:%'
	`)
	if err != nil {
		t.Fatalf("step %d (%s): query conversation counts: %v", step, action, err)
	}
	defer rows.Close()
	for rows.Next() {
		var convID string
		var unreadCount, rowCnt int
		if err := rows.Scan(&convID, &unreadCount, &rowCnt); err != nil {
			t.Fatalf("step %d (%s): scan conversation count: %v", step, action, err)
		}
		if unreadCount != rowCnt {
			t.Fatalf("step %d (%s): chat %s unread_count=%d != row_cnt=%d", step, action, convID, unreadCount, rowCnt)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("step %d (%s): iterate conversation counts: %v", step, action, err)
	}

	var orphanUnread int
	if err := rawDB.QueryRow(`
		SELECT COUNT(*)
		FROM whatsapp_read_state rs
		WHERE rs.unread = 1
		  AND NOT EXISTS (
		      SELECT 1 FROM messages m WHERE m.message_id = rs.message_id
		  )
	`).Scan(&orphanUnread); err != nil {
		t.Fatalf("step %d (%s): query orphan unread rows: %v", step, action, err)
	}
	if orphanUnread != 0 {
		t.Fatalf("step %d (%s): found %d unread=1 rows without a message", step, action, orphanUnread)
	}
}

func TestRandomWhatsAppUnreadInvariants(t *testing.T) {
	b, store, dbPath, _, _ := newUnreadSyncTestBridgeWithPath(t)
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()

	rng := rand.New(rand.NewSource(20270101))
	ownJID := watypes.NewJID("15550000100", watypes.DefaultUserServer)
	senderPeer := watypes.NewJID("15559000001", watypes.DefaultUserServer)

	dmChats := []watypes.JID{
		watypes.NewJID("15551110001", watypes.DefaultUserServer),
		watypes.NewJID("15551110002", watypes.DefaultUserServer),
		watypes.NewJID("15551110003", watypes.DefaultUserServer),
		watypes.NewJID("99000000001", watypes.HiddenUserServer),
		watypes.NewJID("99000000002", watypes.HiddenUserServer),
	}
	activeChats := append([]watypes.JID(nil), dmChats...)
	nextGroupNum := 1
	activeGroups := []watypes.JID{
		watypes.NewJID("120363000000000001", watypes.GroupServer),
		watypes.NewJID("120363000000000002", watypes.GroupServer),
	}
	activeChats = append(activeChats, activeGroups...)

	type trackedMsg struct {
		id      string
		chatJID watypes.JID
		ts      int64
		body    string
	}
	var knownMsgs []trackedMsg
	var pendingIDs []string
	var blockedPlaceholderIDs []string
	nextMsgSeq := 1
	baseTS := int64(1700000100000)

	pickChat := func() watypes.JID {
		return activeChats[rng.Intn(len(activeChats))]
	}
	pickMsgID := func() string {
		if len(knownMsgs) > 0 && (len(pendingIDs) == 0 || rng.Intn(4) != 0) {
			return knownMsgs[rng.Intn(len(knownMsgs))].id
		}
		if len(pendingIDs) > 0 && rng.Intn(2) == 0 {
			return pendingIDs[rng.Intn(len(pendingIDs))]
		}
		id := fmt.Sprintf("rnd-early-%d", nextMsgSeq)
		nextMsgSeq++
		pendingIDs = append(pendingIDs, id)
		return id
	}

	const totalSteps = 400
	for step := 1; step <= totalSteps; step++ {
		ts := baseTS + int64(step*100)
		var action string

		switch rng.Intn(7) {
		case 0: // New message (incoming, placeholder+media, outgoing, or history sync)
			chat := pickChat()
			var id string
			if len(pendingIDs) > 0 && rng.Intn(3) == 0 {
				idx := rng.Intn(len(pendingIDs))
				id = pendingIDs[idx]
				pendingIDs = append(pendingIDs[:idx], pendingIDs[idx+1:]...)
			} else {
				id = fmt.Sprintf("rnd-m-%d", nextMsgSeq)
				nextMsgSeq++
			}
			isFromMe := rng.Intn(5) == 0
			isHistory := !isFromMe && rng.Intn(6) == 0
			isPlaceholder := !isFromMe && !isHistory && rng.Intn(5) == 0
			body := fmt.Sprintf("msg %s", id)
			if isPlaceholder {
				body = "[Audio]"
			}
			src := watypes.MessageSource{Chat: chat, Sender: chat, IsFromMe: isFromMe, IsGroup: chat.Server == watypes.GroupServer}
			if src.IsGroup && !isFromMe {
				src.Sender = senderPeer
			}
			evt := &waevents.Message{
				Info: watypes.MessageInfo{
					MessageSource: src,
					ID:            watypes.MessageID(id),
					Timestamp:     time.UnixMilli(ts),
				},
				Message: &waE2E.Message{Conversation: strPtr(body)},
			}
			if isHistory {
				b.handleMessageWithoutIngress(evt)
				action = "new-history-msg"
			} else {
				b.handleMessage(evt)
				action = "new-msg"
			}
			if isPlaceholder && rng.Intn(3) == 0 && len(blockedPlaceholderIDs) < 3 {
				trigName := fmt.Sprintf("block_ph_%d", step)
				if _, err := rawDB.Exec(fmt.Sprintf(`
					CREATE TRIGGER %s BEFORE DELETE ON messages
					WHEN OLD.message_id = 'whatsapp:%s'
					BEGIN
						SELECT RAISE(ABORT, 'blocked');
					END
				`, trigName, id)); err == nil {
					blockedPlaceholderIDs = append(blockedPlaceholderIDs, id)
				}
			}
			if isPlaceholder && rng.Intn(2) == 0 {
				mediaID := fmt.Sprintf("rnd-media-%d", nextMsgSeq)
				nextMsgSeq++
				b.handleMessage(&waevents.Message{
					Info: watypes.MessageInfo{
						MessageSource: src,
						ID:            watypes.MessageID(mediaID),
						Timestamp:     time.UnixMilli(ts),
					},
					Message: &waE2E.Message{
						AudioMessage: &waE2E.AudioMessage{
							Mimetype:      strPtr("audio/ogg"),
							URL:           strPtr("https://cdn.example.test/" + mediaID),
							DirectPath:    strPtr("/mms/" + mediaID),
							MediaKey:      []byte{0x01, 0x02},
							FileEncSHA256: []byte{0x03, 0x04},
							FileSHA256:    []byte{0x05, 0x06},
							FileLength:    uint64Ptr(9),
						},
					},
				})
				knownMsgs = append(knownMsgs, trackedMsg{id: mediaID, chatJID: chat, ts: ts, body: "[Audio]"})
				action = "new-media-replacing-ph"
			}
			knownMsgs = append(knownMsgs, trackedMsg{id: id, chatJID: chat, ts: ts, body: body})

		case 1: // Same message again (same chat or different chat ID)
			if len(knownMsgs) == 0 {
				action = "dup-noop"
				break
			}
			km := knownMsgs[rng.Intn(len(knownMsgs))]
			targetChat := km.chatJID
			if rng.Intn(3) == 0 {
				targetChat = pickChat()
			}
			src := watypes.MessageSource{Chat: targetChat, Sender: targetChat, IsGroup: targetChat.Server == watypes.GroupServer}
			if src.IsGroup {
				src.Sender = senderPeer
			}
			b.handleMessage(&waevents.Message{
				Info: watypes.MessageInfo{
					MessageSource: src,
					ID:            watypes.MessageID(km.id),
					Timestamp:     time.UnixMilli(km.ts),
				},
				Message: &waE2E.Message{Conversation: strPtr(km.body)},
			})
			action = "dup-msg"

		case 2: // Receipt (self-read for 1..3 IDs)
			count := 1 + rng.Intn(3)
			ids := make([]watypes.MessageID, 0, count)
			for range count {
				ids = append(ids, watypes.MessageID(pickMsgID()))
			}
			chat := pickChat()
			rtype := watypes.ReceiptTypeReadSelf
			isFromMe := false
			if rng.Intn(2) == 0 {
				rtype = watypes.ReceiptTypeRead
				isFromMe = true
			}
			b.handleReceipt(&waevents.Receipt{
				MessageSource: watypes.MessageSource{Chat: chat, Sender: chat, IsFromMe: isFromMe},
				MessageIDs:    ids,
				Timestamp:     time.UnixMilli(ts),
				Type:          rtype,
			})
			action = "receipt"

		case 3: // Deleted message (revoke)
			targetID := pickMsgID()
			chat := pickChat()
			b.handleMessage(&waevents.Message{
				Info: watypes.MessageInfo{
					MessageSource: watypes.MessageSource{Chat: chat, Sender: chat, IsGroup: chat.Server == watypes.GroupServer},
					ID:            watypes.MessageID(fmt.Sprintf("rnd-rev-%d", nextMsgSeq)),
					Timestamp:     time.UnixMilli(ts),
				},
				Message: &waE2E.Message{
					ProtocolMessage: &waE2E.ProtocolMessage{
						Type: waE2E.ProtocolMessage_REVOKE.Enum(),
						Key:  &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), ID: proto.String(targetID)},
					},
				},
			})
			nextMsgSeq++
			action = "delete-msg"

		case 4: // Read on page
			chat := pickChat()
			if err := store.MarkConversationRead(waConversationID(chat)); err != nil {
				t.Fatalf("step %d MarkConversationRead: %v", step, err)
			}
			action = "read-on-page"

		case 5: // Merge two chats
			if len(activeChats) < 2 {
				action = "merge-noop"
				break
			}
			i := rng.Intn(len(activeChats))
			j := rng.Intn(len(activeChats))
			if i == j {
				j = (i + 1) % len(activeChats)
			}
			srcID := waConversationID(activeChats[i])
			dstID := waConversationID(activeChats[j])
			if err := store.MergeConversationIDs(srcID, dstID); err != nil {
				t.Fatalf("step %d MergeConversationIDs: %v", step, err)
			}
			action = "merge-chats"

		case 6: // Group left
			if len(activeGroups) == 0 {
				nextGroupNum++
				g := watypes.NewJID(fmt.Sprintf("12036300000000%04d", nextGroupNum), watypes.GroupServer)
				activeGroups = append(activeGroups, g)
				activeChats = append(activeChats, g)
				action = "spawn-group"
				break
			}
			gIdx := rng.Intn(len(activeGroups))
			g := activeGroups[gIdx]
			b.handleGroupInfo(&waevents.GroupInfo{
				JID:   g,
				Leave: []watypes.JID{ownJID},
			})
			activeGroups = append(activeGroups[:gIdx], activeGroups[gIdx+1:]...)
			for k := range activeChats {
				if activeChats[k] == g {
					activeChats = append(activeChats[:k], activeChats[k+1:]...)
					break
				}
			}
			action = "leave-group"
		}

		assertWhatsAppUnreadInvariants(t, rawDB, step, action)
	}
}

func TestRedeliveredMediaSupersedesLatePlaceholderAndReconcilesUnread(t *testing.T) {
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

	peer := watypes.NewJID("15558880003", watypes.DefaultUserServer)
	convID := waConversationID(peer)
	ts := time.UnixMilli(1700000050000)

	sendMedia := func() {
		b.handleMessage(&waevents.Message{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
				ID:            "audio-msg-1",
				Timestamp:     ts,
			},
			Message: &waE2E.Message{
				AudioMessage: &waE2E.AudioMessage{
					Mimetype:      strPtr("audio/ogg"),
					URL:           strPtr("https://cdn.example.test/audio-msg-1"),
					DirectPath:    strPtr("/mms/audio-msg-1"),
					MediaKey:      []byte{0x01, 0x02},
					FileEncSHA256: []byte{0x03, 0x04},
					FileSHA256:    []byte{0x05, 0x06},
					FileLength:    uint64Ptr(9),
				},
			},
		})
	}

	// 1. Audio message M arrives with its media. Count is 1.
	sendMedia()
	convo, err := store.GetConversation(convID)
	if err != nil || convo == nil || convo.UnreadCount != 1 {
		t.Fatalf("after step 1 UnreadCount = %+v (%v), want 1", convo, err)
	}

	// 2. Placeholder P arrives in the same chat with text "[Audio]" and same time. Count is 2.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "audio-ph-1",
			Timestamp:     ts,
		},
		Message: &waE2E.Message{Conversation: strPtr("[Audio]")},
	})
	convo, err = store.GetConversation(convID)
	if err != nil || convo == nil || convo.UnreadCount != 2 {
		t.Fatalf("after step 2 UnreadCount = %+v (%v), want 2", convo, err)
	}

	// 3. M arrives again. P is removed and UnreadCount must reconcile to 1.
	sendMedia()
	if ph, err := store.GetMessageByID("whatsapp:audio-ph-1"); err != nil || ph != nil {
		t.Fatalf("expected placeholder P to be removed, got %+v (%v)", ph, err)
	}
	if m, err := store.GetMessageByID("whatsapp:audio-msg-1"); err != nil || m == nil || m.MediaID == "" {
		t.Fatalf("expected media message M to remain, got %+v (%v)", m, err)
	}
	convo, err = store.GetConversation(convID)
	if err != nil || convo == nil || convo.UnreadCount != 1 {
		t.Fatalf("after step 3 UnreadCount = %+v (%v), want 1", convo, err)
	}
}

func TestUnreadStateErrorRollsBackSavepointAndKeepsMessage(t *testing.T) {
	b, store, dbPath, _, _ := newUnreadSyncTestBridgeWithPath(t)
	var logs bytes.Buffer
	store.SetLogger(zerolog.New(&logs))

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()

	if _, err := rawDB.Exec(`
		CREATE TRIGGER block_unread_insert BEFORE INSERT ON whatsapp_read_state
		WHEN NEW.message_id = 'whatsapp:savepoint-kept'
		BEGIN
			SELECT RAISE(ABORT, 'blocked unread insert');
		END
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	peer := watypes.NewJID("15558880077", watypes.DefaultUserServer)
	convID := waConversationID(peer)
	ts := time.UnixMilli(1700000900000)

	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer},
			ID:            "savepoint-kept",
			Timestamp:     ts,
		},
		Message: &waE2E.Message{Conversation: strPtr("kept despite unread error")},
	})

	msg, err := store.GetMessageByID("whatsapp:savepoint-kept")
	if err != nil || msg == nil {
		t.Fatalf("expected message to be stored despite unread error, got %+v (%v)", msg, err)
	}
	convo, err := store.GetConversation(convID)
	if err != nil || convo == nil {
		t.Fatalf("GetConversation: %+v (%v)", convo, err)
	}
	if convo.LastMessageTS != ts.UnixMilli() {
		t.Fatalf("LastMessageTS = %d, want %d", convo.LastMessageTS, ts.UnixMilli())
	}
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount = %d, want 0 after savepoint rollback", convo.UnreadCount)
	}
	var readStateCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM whatsapp_read_state WHERE message_id = 'whatsapp:savepoint-kept'`).Scan(&readStateCount); err != nil {
		t.Fatalf("query whatsapp_read_state: %v", err)
	}
	if readStateCount != 0 {
		t.Fatalf("whatsapp_read_state rows = %d, want 0", readStateCount)
	}
	if !strings.Contains(logs.String(), "Failed to update WhatsApp unread state") {
		t.Fatalf("expected error log from savepoint rollback, got %q", logs.String())
	}
}

func TestPlaceholderAliasMatchesSameSideOnly(t *testing.T) {
	b, store, _, _, _ := newUnreadSyncTestBridgeWithPath(t)
	peer := watypes.NewJID("15558880088", watypes.DefaultUserServer)
	own := *b.client.Store.ID
	convID := waConversationID(peer)
	ts := time.UnixMilli(1700000910000)

	// Outgoing text "❤️" at timestamp T.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: own, IsFromMe: true},
			ID:            "self-heart-1",
			Timestamp:     ts,
		},
		Message: &waE2E.Message{Conversation: strPtr("❤️")},
	})

	// Incoming photo with caption "❤️" at the same timestamp T.
	b.handleMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{Chat: peer, Sender: peer, IsFromMe: false},
			ID:            "peer-photo-heart-1",
			Timestamp:     ts,
		},
		Message: &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				Caption:       strPtr("❤️"),
				Mimetype:      strPtr("image/jpeg"),
				URL:           strPtr("https://cdn.example.test/peer-photo-heart-1"),
				DirectPath:    strPtr("/mms/peer-photo-heart-1"),
				MediaKey:      []byte{0x01, 0x02},
				FileEncSHA256: []byte{0x03, 0x04},
				FileSHA256:    []byte{0x05, 0x06},
				FileLength:    uint64Ptr(9),
			},
		},
	})

	selfMsg, err := store.GetMessageByID("whatsapp:self-heart-1")
	if err != nil || selfMsg == nil {
		t.Fatalf("expected outgoing text message to be preserved, got %+v (%v)", selfMsg, err)
	}
	peerPhoto, err := store.GetMessageByID("whatsapp:peer-photo-heart-1")
	if err != nil || peerPhoto == nil || peerPhoto.MediaID == "" {
		t.Fatalf("expected incoming photo to be stored with media, got %+v (%v)", peerPhoto, err)
	}
	convo, err := store.GetConversation(convID)
	if err != nil || convo == nil {
		t.Fatalf("GetConversation: %+v (%v)", convo, err)
	}
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount = %d, want 1", convo.UnreadCount)
	}
}
