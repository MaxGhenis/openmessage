package whatsapplive

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func newTestBackfillBridge(t *testing.T) *Bridge {
	t.Helper()
	b := &Bridge{
		sessionPath: filepath.Join(t.TempDir(), "whatsapp-session.db"),
		logger:      zerolog.Nop(),
	}
	if err := b.initRuntimeState(); err != nil {
		t.Fatalf("initRuntimeState: %v", err)
	}
	t.Cleanup(func() {
		b.runtimeMu.Lock()
		db := b.runtimeDB
		b.runtimeDB = nil
		b.runtimeMu.Unlock()
		if db != nil {
			_ = db.Close()
		}
	})
	return b
}

func TestHandleUndecryptableMessageFiltersAndDedupes(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	broadcast := watypes.NewJID("status", watypes.BroadcastServer)
	newsletter := watypes.NewJID("12345", watypes.NewsletterServer)

	// Ignored events.
	b.handleUndecryptableMessage(nil)
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info:            watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "VO1"},
		IsUnavailable:   true,
		UnavailableType: waevents.UnavailableTypeViewOnce,
	})
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: broadcast}, ID: "BC1"},
	})
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: newsletter}, ID: "NL1"},
	})
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: ""},
	})

	b.mu.RLock()
	if got := len(b.pendingUndecryptableBackfill); got != 0 {
		b.mu.RUnlock()
		t.Fatalf("expected 0 pending entries after filtered events, got %d", got)
	}
	b.mu.RUnlock()

	t1 := time.Unix(1797646418, 0)
	t2 := time.Unix(1797646485, 0)
	// Same msg ID twice (retry) should count once.
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M1", Timestamp: t2},
	})
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M1", Timestamp: t2},
	})
	// Second distinct msg ID with earlier timestamp updates EarliestTSMS and increments count.
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M2", Timestamp: t1},
	})

	b.mu.RLock()
	st := b.pendingUndecryptableBackfill[chat.String()]
	b.mu.RUnlock()
	if st == nil {
		t.Fatalf("expected pending entry for %s", chat.String())
	}
	if st.MissedCount != 2 {
		t.Fatalf("expected MissedCount=2, got %d", st.MissedCount)
	}
	if st.EarliestTSMS != t1.UnixMilli() {
		t.Fatalf("expected EarliestTSMS=%d, got %d", t1.UnixMilli(), st.EarliestTSMS)
	}

	// Reload into a fresh Bridge sharing the same runtime DB to verify persistence.
	reloaded := &Bridge{sessionPath: b.sessionPath, logger: zerolog.Nop()}
	if err := reloaded.initRuntimeState(); err != nil {
		t.Fatalf("reload initRuntimeState: %v", err)
	}
	defer func() {
		reloaded.runtimeMu.Lock()
		db := reloaded.runtimeDB
		reloaded.runtimeDB = nil
		reloaded.runtimeMu.Unlock()
		if db != nil {
			_ = db.Close()
		}
	}()
	reloaded.mu.RLock()
	got := reloaded.pendingUndecryptableBackfill[chat.String()]
	reloaded.mu.RUnlock()
	if got == nil || got.MissedCount != 2 || got.EarliestTSMS != t1.UnixMilli() {
		t.Fatalf("expected persisted marker after reload, got %+v", got)
	}
}

func TestUndecryptableBackfillTriggersViaSendPeerMessageAndClears(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	lidChat := watypes.NewJID("270781078569027", watypes.HiddenUserServer)
	groupChat := watypes.NewJID("120363421977423583", watypes.GroupServer)
	b.client = &whatsmeow.Client{}

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	reqCh := make(chan *waE2E.Message, 4)
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
		reqCh <- message
		return whatsmeow.SendResponse{}, nil
	}

	// Reaction message should NOT trigger backfill.
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "DROPPED1", Timestamp: time.Unix(1797646418, 0)},
	})
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "REACT1", Timestamp: time.Unix(1797646500, 0)},
		Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}},
	})
	b.mu.RLock()
	if st := b.pendingUndecryptableBackfill[chat.String()]; st == nil || st.Attempts != 0 || st.InFlight {
		b.mu.RUnlock()
		t.Fatalf("reaction message should not trigger backfill, got %+v", st)
	}
	b.mu.RUnlock()

	// Normal LID-addressed incoming message matching a PN-normalized marker keeps raw LID ChatJID.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: lidChat, Sender: lidChat}, ID: "ANCHOR_LID", Timestamp: time.Unix(1797650000, 0)},
		Message: &waE2E.Message{Conversation: proto.String("good morning")},
	})

	msg := <-reqCh
	hsReq := msg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if hsReq == nil {
		t.Fatalf("expected HistorySyncOnDemandRequest, got %+v", msg)
	}
	if hsReq.GetChatJID() != lidChat.String() || hsReq.GetOldestMsgID() != "ANCHOR_LID" || hsReq.GetOldestMsgFromMe() || hsReq.GetOnDemandMsgCount() != undecryptableBackfillBaseCount {
		t.Fatalf("unexpected LID HistorySyncOnDemandRequest: %+v", hsReq)
	}

	// Wait for marker cleanup.
	cleared := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.RLock()
		_, exists := b.pendingUndecryptableBackfill[chat.String()]
		b.mu.RUnlock()
		if !exists {
			cleared = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cleared {
		t.Fatal("expected pending backfill marker to be cleared after success")
	}

	// Group chat with outgoing (IsFromMe=true) anchor uses SendPeerMessage with Group ChatJID.
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: groupChat, IsGroup: true}, ID: "GRPDROP1", Timestamp: time.Unix(1797646420, 0)},
	})
	b.maybeTriggerUndecryptableBackfill(nil, groupChat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: groupChat, IsGroup: true, IsFromMe: true}, ID: "GRPANCHOR1", Timestamp: time.Unix(1797650100, 0)},
		Message: &waE2E.Message{Conversation: proto.String("hi group")},
	})

	grpMsg := <-reqCh
	grpReq := grpMsg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if grpReq == nil || grpReq.GetChatJID() != groupChat.String() || grpReq.GetOldestMsgID() != "GRPANCHOR1" || !grpReq.GetOldestMsgFromMe() {
		t.Fatalf("unexpected group HistorySyncOnDemandRequest: %+v", grpReq)
	}
}

func TestUndecryptableBackfillNoClientDoesNotBurnAttempts(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)

	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "DROPPED1", Timestamp: time.Unix(1797646418, 0)},
	})
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: time.Unix(1797650000, 0)},
		Message: &waE2E.Message{Conversation: proto.String("hi")},
	})

	b.mu.RLock()
	st := b.pendingUndecryptableBackfill[chat.String()]
	b.mu.RUnlock()
	if st == nil || st.Attempts != 0 || st.LastAttemptMS != 0 || st.InFlight {
		t.Fatalf("expected nil client to leave marker untouched, got %+v", st)
	}
}

func TestUndecryptableBackfillMidFlightMissResetsAttempts(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	b.client = &whatsmeow.Client{}

	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "DROPPED1", Timestamp: time.Unix(1797646418, 0)},
	})

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	entered := make(chan struct{})
	proceed := make(chan struct{})
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, _ *waE2E.Message) (whatsmeow.SendResponse, error) {
		close(entered)
		<-proceed
		return whatsmeow.SendResponse{}, nil
	}

	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: time.Unix(1797650000, 0)},
		Message: &waE2E.Message{Conversation: proto.String("hi")},
	})
	<-entered
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "DROPPED2", Timestamp: time.Unix(1797650005, 0)},
	})
	close(proceed)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.RLock()
		st := b.pendingUndecryptableBackfill[chat.String()]
		if st != nil && !st.InFlight {
			cp := *st
			b.mu.RUnlock()
			if cp.MissedCount != 1 || cp.Attempts != 0 || cp.LastAttemptMS != 0 {
				t.Fatalf("expected mid-flight miss to remain with reset attempts/cooldown, got %+v", cp)
			}
			return
		}
		b.mu.RUnlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for mid-flight backfill release")
}

func TestUndecryptableBackfillRetriesCooldownAndDeletesAtMaxAttempts(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	b.client = &whatsmeow.Client{}

	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "DROPPED1", Timestamp: time.Unix(1797646418, 0)},
	})

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	var mu sync.Mutex
	calls := 0
	doneCh := make(chan struct{}, undecryptableBackfillMaxAttempts)
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, _ *waE2E.Message) (whatsmeow.SendResponse, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		doneCh <- struct{}{}
		return whatsmeow.SendResponse{}, errors.New("offline")
	}

	anchor := &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: time.Unix(1797650000, 0)},
		Message: &waE2E.Message{Conversation: proto.String("hi")},
	}

	for attempt := 1; attempt <= undecryptableBackfillMaxAttempts; attempt++ {
		if attempt > 1 {
			// Within cooldown: must not send.
			b.maybeTriggerUndecryptableBackfill(nil, chat, anchor)
			mu.Lock()
			gotCalls := calls
			mu.Unlock()
			if gotCalls != attempt-1 {
				t.Fatalf("attempt %d: expected cooldown to suppress send, got calls=%d", attempt, gotCalls)
			}
			b.mu.Lock()
			b.pendingUndecryptableBackfill[chat.String()].LastAttemptMS = time.Now().Add(-undecryptableBackfillCooldown - time.Second).UnixMilli()
			b.mu.Unlock()
		}
		b.maybeTriggerUndecryptableBackfill(nil, chat, anchor)
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for attempt %d", attempt)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			b.mu.RLock()
			st := b.pendingUndecryptableBackfill[chat.String()]
			done := st == nil || !st.InFlight
			b.mu.RUnlock()
			if done {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	b.mu.RLock()
	_, exists := b.pendingUndecryptableBackfill[chat.String()]
	b.mu.RUnlock()
	if exists {
		t.Fatal("expected marker to be removed from memory after max attempts")
	}
	var count int
	dbDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(dbDeadline) {
		if err := b.runtimeDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM openmessage_whatsapp_undecryptable_backfill WHERE chat_key = ?`, chat.String()).Scan(&count); err != nil {
			t.Fatalf("count persisted rows: %v", err)
		}
		if count == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected persisted row to be deleted after max attempts, got %d", count)
}
