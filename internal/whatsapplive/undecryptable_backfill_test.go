package whatsapplive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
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
		b.mu.Lock()
		b.closed = true
		container := b.container
		b.container = nil
		b.mu.Unlock()
		if container != nil {
			_ = container.Close()
		}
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
	var gotMissed map[string]int64
	if got != nil {
		gotMissed = make(map[string]int64, len(got.Missed))
		for id, ts := range got.Missed {
			gotMissed[id] = ts
		}
	}
	reloaded.mu.RUnlock()
	if got == nil || got.MissedCount != 2 || got.EarliestTSMS != t1.UnixMilli() || got.LatestTSMS != t2.UnixMilli() ||
		len(gotMissed) != 2 || gotMissed["M1"] != t2.UnixMilli() || gotMissed["M2"] != t1.UnixMilli() {
		t.Fatalf("expected persisted marker after reload, got %+v missed=%v", got, gotMissed)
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

	// Normal LID-addressed incoming message matching a PN-normalized marker sends both PN and raw LID ChatJIDs.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: lidChat, Sender: lidChat}, ID: "ANCHOR_LID", Timestamp: time.Unix(1797650000, 0)},
		Message: &waE2E.Message{Conversation: proto.String("good morning")},
	})

	pnMsg := <-reqCh
	pnReq := pnMsg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if pnReq == nil {
		t.Fatalf("expected PN HistorySyncOnDemandRequest, got %+v", pnMsg)
	}
	if pnReq.GetChatJID() != chat.String() || pnReq.GetOldestMsgID() != "ANCHOR_LID" || pnReq.GetOldestMsgFromMe() || pnReq.GetOnDemandMsgCount() != undecryptableBackfillBaseCount || pnReq.GetOldestMsgTimestampMS() != time.Unix(1797650000, 0).UnixMilli() {
		t.Fatalf("unexpected PN HistorySyncOnDemandRequest: %+v", pnReq)
	}
	lidMsg := <-reqCh
	lidReq := lidMsg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if lidReq == nil {
		t.Fatalf("expected LID HistorySyncOnDemandRequest, got %+v", lidMsg)
	}
	if lidReq.GetChatJID() != lidChat.String() || lidReq.GetOldestMsgID() != "ANCHOR_LID" || lidReq.GetOldestMsgFromMe() || lidReq.GetOnDemandMsgCount() != undecryptableBackfillBaseCount || lidReq.GetOldestMsgTimestampMS() != time.Unix(1797650000, 0).UnixMilli() {
		t.Fatalf("unexpected LID HistorySyncOnDemandRequest: %+v", lidReq)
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
	doneCh := make(chan *waE2E.Message, undecryptableBackfillMaxAttempts)
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		doneCh <- message
		return whatsmeow.SendResponse{}, errors.New("offline")
	}

	anchor := &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: time.Unix(1797650000, 0)},
		Message: &waE2E.Message{Conversation: proto.String("hi")},
	}

	for attempt := 1; attempt <= undecryptableBackfillMaxAttempts; attempt++ {
		if attempt > 1 {
			// Within cooldown: must not send (check synchronously under b.mu so we don't race a spawned goroutine).
			b.maybeTriggerUndecryptableBackfill(nil, chat, anchor)
			b.mu.RLock()
			st := b.pendingUndecryptableBackfill[chat.String()]
			inFlight := st != nil && st.InFlight
			gotAttempts := -1
			if st != nil {
				gotAttempts = st.Attempts
			}
			b.mu.RUnlock()
			if inFlight || gotAttempts != attempt-1 {
				t.Fatalf("attempt %d: expected cooldown to suppress send (inFlight=%v attempts=%d)", attempt, inFlight, gotAttempts)
			}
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
		var req *waE2E.Message
		select {
		case req = <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for attempt %d", attempt)
		}
		hsReq := req.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
		if hsReq == nil {
			t.Fatalf("attempt %d: expected HistorySyncOnDemandRequest", attempt)
		}
		wantCount := int32(undecryptableBackfillBaseCount)
		if attempt > 1 {
			wantCount = undecryptableBackfillMaxCount
		}
		if hsReq.GetOnDemandMsgCount() != wantCount {
			t.Fatalf("attempt %d: expected count=%d, got %d", attempt, wantCount, hsReq.GetOnDemandMsgCount())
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

func TestUndecryptableBackfillSkipsOlderOrRetriedAnchorsAndDropsRecoveredIDs(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	b.client = &whatsmeow.Client{}

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	reqCh := make(chan *waE2E.Message, 4)
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
		reqCh <- message
		return whatsmeow.SendResponse{}, nil
	}

	t0 := time.Unix(1797646300, 0)
	t1 := time.Unix(1797646400, 0)
	tBetween := time.Unix(1797646430, 0)
	t2 := time.Unix(1797646460, 0)
	t3 := time.Unix(1797646520, 0)

	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M1", Timestamp: t1},
	})
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M2", Timestamp: t2},
	})

	// Anchor strictly between M1 and M2 must NOT trigger while M2 remains pending.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "M_BETWEEN", Timestamp: tBetween},
		Message: &waE2E.Message{Conversation: proto.String("between M1 and M2")},
	})
	// Equal-timestamp non-missed message at t2 must also NOT trigger while M2 is pending.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "M_SAME_SEC", Timestamp: t2},
		Message: &waE2E.Message{Conversation: proto.String("same second as M2")},
	})
	select {
	case req := <-reqCh:
		t.Fatalf("unexpected backfill request from between/equal-timestamp anchor: %+v", req)
	default:
	}
	b.mu.RLock()
	stMid := b.pendingUndecryptableBackfill[chat.String()]
	_, midHasM1 := stMid.Missed["M1"]
	_, midHasM2 := stMid.Missed["M2"]
	b.mu.RUnlock()
	if stMid == nil || !midHasM1 || !midHasM2 || stMid.MissedCount != 2 {
		t.Fatalf("expected both M1 and M2 to remain pending after between/equal-ts anchors, got st=%+v", stMid)
	}

	// Retried M1 arrives decrypted: M1 is dropped, M2 stays pending, and M1 does NOT anchor before M2.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "M1", Timestamp: t1},
		Message: &waE2E.Message{Conversation: proto.String("retried M1")},
	})

	// Older catch-up message M0 also must NOT anchor while M2 is pending.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "M0", Timestamp: t0},
		Message: &waE2E.Message{Conversation: proto.String("older catch-up")},
	})

	select {
	case req := <-reqCh:
		t.Fatalf("unexpected backfill request from older/retried anchor: %+v", req)
	default:
	}

	b.mu.RLock()
	st := b.pendingUndecryptableBackfill[chat.String()]
	var missedCount int
	var latestTS int64
	_, hasM1 := st.Missed["M1"]
	_, hasM2 := st.Missed["M2"]
	if st != nil {
		missedCount = st.MissedCount
		latestTS = st.LatestTSMS
	}
	b.mu.RUnlock()
	if st == nil || hasM1 || !hasM2 || missedCount != 1 || latestTS != t2.UnixMilli() {
		t.Fatalf("expected M2 to remain pending after M1 retry and M0 older msg, got st=%+v hasM1=%v hasM2=%v", st, hasM1, hasM2)
	}

	// Newer message M3 after M2 triggers backfill and clears M2.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "M3", Timestamp: t3},
		Message: &waE2E.Message{Conversation: proto.String("newer msg")},
	})
	req := <-reqCh
	hsReq := req.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if hsReq == nil || hsReq.GetOldestMsgID() != "M3" {
		t.Fatalf("expected M3 anchor request, got %+v", hsReq)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.RLock()
		_, exists := b.pendingUndecryptableBackfill[chat.String()]
		b.mu.RUnlock()
		if !exists {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// When the only missed message recovers via whatsmeow retry, no backfill is sent at all.
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "SOLO", Timestamp: t1},
	})
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "SOLO", Timestamp: t1},
		Message: &waE2E.Message{Conversation: proto.String("retried solo")},
	})
	select {
	case req := <-reqCh:
		t.Fatalf("expected no backfill request when solo missed msg recovered via retry, got %+v", req)
	default:
	}
	b.mu.RLock()
	_, exists := b.pendingUndecryptableBackfill[chat.String()]
	b.mu.RUnlock()
	if exists {
		t.Fatal("expected solo missed marker to clear when retried message arrived decrypted")
	}
}

func TestUndecryptableBackfillSkipsIneligibleAnchorMessages(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	groupChat := watypes.NewJID("120363421977423583", watypes.GroupServer)
	b.client = &whatsmeow.Client{}

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	calls := 0
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, _ *waE2E.Message) (whatsmeow.SendResponse, error) {
		calls++
		return whatsmeow.SendResponse{}, nil
	}

	tMiss := time.Unix(1797646400, 0)
	tLater := time.Unix(1797646500, 0)
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "DROPPED1", Timestamp: tMiss},
	})

	ineligible := []*waE2E.Message{
		{}, // empty body
		{PaymentInviteMessage: &waE2E.PaymentInviteMessage{ExpiryTimestamp: proto.Int64(1)}}, // [Unsupported message]
		{ImageMessage: &waE2E.ImageMessage{}},                                                // [Photo] placeholder
		{PollUpdateMessage: &waE2E.PollUpdateMessage{}},                                      // [Poll vote] placeholder
	}
	for i, msg := range ineligible {
		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: fmt.Sprintf("SKIP%d", i), Timestamp: tLater},
			Message: msg,
		})
	}

	// Suppressed left group should also not trigger backfill.
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: groupChat, IsGroup: true}, ID: "GRPDROP", Timestamp: tMiss},
	})
	b.mu.Lock()
	b.recentlyLeftGroups = map[string]time.Time{
		waConversationID(groupChat): time.Now().Add(time.Minute),
	}
	b.mu.Unlock()
	b.maybeTriggerUndecryptableBackfill(nil, groupChat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: groupChat, IsGroup: true, Sender: chat}, ID: "GRP_LEFT", Timestamp: tLater},
		Message: &waE2E.Message{Conversation: proto.String("left group msg")},
	})

	if calls != 0 {
		t.Fatalf("expected 0 backfill calls for ineligible messages, got %d", calls)
	}
	b.mu.RLock()
	stChat := b.pendingUndecryptableBackfill[chat.String()]
	stGroup := b.pendingUndecryptableBackfill[groupChat.String()]
	b.mu.RUnlock()
	if stChat == nil || stChat.InFlight || stChat.Attempts != 0 {
		t.Fatalf("expected direct chat marker untouched, got %+v", stChat)
	}
	if stGroup == nil || stGroup.InFlight || stGroup.Attempts != 0 {
		t.Fatalf("expected left-group marker untouched, got %+v", stGroup)
	}
}

func TestUndecryptableBackfillLargeBurstCapsAtWindowAndClears(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	b.client = &whatsmeow.Client{}

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	reqCh := make(chan *waE2E.Message, 4)
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
		reqCh <- message
		return whatsmeow.SendResponse{}, nil
	}

	const totalMisses = 60
	baseSec := int64(1797646000)
	for i := 1; i <= totalMisses; i++ {
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: chat},
				ID:            watypes.MessageID(fmt.Sprintf("BURST-%03d", i)),
				Timestamp:     time.Unix(baseSec+int64(i), 0),
			},
		})
	}

	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: time.Unix(baseSec+100, 0)},
		Message: &waE2E.Message{Conversation: proto.String("after burst")},
	})

	req1 := <-reqCh
	hs1 := req1.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if hs1 == nil || hs1.GetOnDemandMsgCount() != undecryptableBackfillMaxCount {
		t.Fatalf("expected capped request count=%d, got %+v", undecryptableBackfillMaxCount, hs1)
	}

	deadline := time.Now().Add(2 * time.Second)
	cleared := false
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
		t.Fatal("expected burst marker to clear after capped 50-message backfill request succeeded")
	}

	// A subsequent live message must NOT fire a futile second request claiming to reach past the 50-message window.
	b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR2", Timestamp: time.Unix(baseSec+101, 0)},
		Message: &waE2E.Message{Conversation: proto.String("second msg")},
	})
	select {
	case req2 := <-reqCh:
		t.Fatalf("expected no second backfill request after single capped window completed, got %+v", req2)
	default:
	}
}

func TestUndecryptableBackfillClearedOnUnpair(t *testing.T) {
	b := newTestBackfillBridge(t)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)

	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "DROPPED1", Timestamp: time.Unix(1797646418, 0)},
	})

	if err := b.Unpair(); err != nil {
		t.Fatalf("Unpair: %v", err)
	}

	b.mu.RLock()
	pendingLen := len(b.pendingUndecryptableBackfill)
	seenLen := len(b.undecryptableBackfillSeen)
	b.mu.RUnlock()
	if pendingLen != 0 || seenLen != 0 {
		t.Fatalf("expected memory backfill state cleared on Unpair, got pending=%d seen=%d", pendingLen, seenLen)
	}

	var count int
	if err := b.runtimeDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM openmessage_whatsapp_undecryptable_backfill`).Scan(&count); err != nil {
		t.Fatalf("count persisted rows after Unpair: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 persisted rows after Unpair, got %d", count)
	}

	// Stale client callback delivered after client replacement must not re-insert marker.
	staleCli := &whatsmeow.Client{}
	b.mu.Lock()
	b.client = &whatsmeow.Client{}
	b.mu.Unlock()
	b.applyEventWithSource(staleCli, &waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "STALE-DROP1", Timestamp: time.Unix(1797646420, 0)},
	})
	b.mu.RLock()
	pendingLen = len(b.pendingUndecryptableBackfill)
	b.mu.RUnlock()
	if pendingLen != 0 {
		t.Fatalf("expected stale source callback to be ignored, got pending=%d", pendingLen)
	}
}

func TestUndecryptableBackfillWiringApplyEventAndCommittedGate(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	ownJID := watypes.NewJID("15550009999", watypes.DefaultUserServer)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)

	b := &Bridge{
		sessionPath: filepath.Join(t.TempDir(), "whatsapp-session.db"),
		store:       store,
		logger:      zerolog.Nop(),
		client:      &whatsmeow.Client{Store: &wastore.Device{ID: &ownJID}},
	}
	if err := b.initRuntimeState(); err != nil {
		t.Fatalf("initRuntimeState: %v", err)
	}
	defer func() {
		b.mu.Lock()
		b.client = nil
		b.mu.Unlock()
		_ = b.Close()
	}()

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	reqCh := make(chan *waE2E.Message, 2)
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
		reqCh <- message
		return whatsmeow.SendResponse{}, nil
	}

	// 1. UndecryptableMessage delivered via applyEventWithSource records marker.
	b.applyEventWithSource(nil, &waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "WIRE-DROP1", Timestamp: time.Unix(1797646418, 0)},
	})

	b.mu.RLock()
	st := b.pendingUndecryptableBackfill[chat.String()]
	b.mu.RUnlock()
	if st == nil || st.MissedCount != 1 {
		t.Fatalf("expected applyEventWithSource to record UndecryptableMessage, got %+v", st)
	}

	// 2. Uncommitted message (ObserveIngress returns error -> committed=false) does NOT trigger backfill.
	unsubFail := b.ObserveIngress(func(IngressFrame) error {
		return errors.New("ingress not committed")
	}, true)
	handled := b.applyEventWithSource(nil, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "WIRE-UNCOMMITTED", PushName: "Alice", Timestamp: time.Unix(1797646500, 0)},
		Message: &waE2E.Message{Conversation: proto.String("uncommitted")},
	})
	unsubFail()
	if handled {
		t.Fatal("expected uncommitted message to return handled=false")
	}
	select {
	case req := <-reqCh:
		t.Fatalf("expected uncommitted message not to trigger backfill, got %+v", req)
	default:
	}

	// 3. Committed message (ObserveIngress returns nil -> committed=true) DOES trigger backfill.
	unsubOK := b.ObserveIngress(func(IngressFrame) error { return nil }, true)
	defer unsubOK()
	handled = b.applyEventWithSource(nil, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "WIRE-COMMITTED", PushName: "Alice", Timestamp: time.Unix(1797646510, 0)},
		Message: &waE2E.Message{Conversation: proto.String("committed")},
	})
	if !handled {
		t.Fatal("expected committed message to return handled=true")
	}

	req := <-reqCh
	hsReq := req.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if hsReq == nil || hsReq.GetOldestMsgID() != "WIRE-COMMITTED" {
		t.Fatalf("expected WIRE-COMMITTED anchor request, got %+v", hsReq)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.RLock()
		_, exists := b.pendingUndecryptableBackfill[chat.String()]
		b.mu.RUnlock()
		if !exists {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected marker to clear after committed message triggered backfill")
}

func TestUndecryptableBackfillFailurePathsPreserveUntargetedAndDeleteEmpty(t *testing.T) {
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)

	t.Run("max_attempts_failure_preserves_mid_flight_untargeted_miss", func(t *testing.T) {
		b := newTestBackfillBridge(t)
		b.client = &whatsmeow.Client{}

		t1 := time.Unix(1797646400, 0)
		tAnchor := time.Unix(1797646500, 0)
		t2 := time.Unix(1797646505, 0)

		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M1", Timestamp: t1},
		})
		// Pretend M1 already used 4 attempts and cooldown has elapsed.
		b.mu.Lock()
		st := b.pendingUndecryptableBackfill[chat.String()]
		st.Attempts = undecryptableBackfillMaxAttempts - 1
		st.LastAttemptMS = time.Now().Add(-undecryptableBackfillCooldown - time.Second).UnixMilli()
		b.mu.Unlock()

		origSendPeer := sendPeerMessage
		defer func() { sendPeerMessage = origSendPeer }()

		entered := make(chan struct{})
		proceed := make(chan struct{})
		sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, _ *waE2E.Message) (whatsmeow.SendResponse, error) {
			close(entered)
			<-proceed
			return whatsmeow.SendResponse{}, errors.New("offline")
		}

		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: tAnchor},
			Message: &waE2E.Message{Conversation: proto.String("anchor")},
		})
		<-entered
		// Fresh miss M2 arrives while M1's 5th attempt is in-flight.
		// Persisted attempts must reflect only completed attempts (4), not the in-flight 5th attempt.
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M2", Timestamp: t2},
		})
		var persistedAttempts int
		if err := b.runtimeDB.QueryRowContext(
			context.Background(),
			`SELECT attempts FROM openmessage_whatsapp_undecryptable_backfill WHERE chat_key = ?`,
			chat.String(),
		).Scan(&persistedAttempts); err != nil {
			t.Fatalf("query persisted attempts during in-flight send: %v", err)
		}
		if persistedAttempts != undecryptableBackfillMaxAttempts-1 {
			t.Fatalf("expected persisted attempts=%d while 5th attempt in-flight, got %d",
				undecryptableBackfillMaxAttempts-1, persistedAttempts)
		}
		close(proceed)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			b.mu.RLock()
			cur := b.pendingUndecryptableBackfill[chat.String()]
			if cur != nil && !cur.InFlight {
				_, hasM1 := cur.Missed["M1"]
				_, hasM2 := cur.Missed["M2"]
				missedCount := cur.MissedCount
				attempts := cur.Attempts
				lastAttempt := cur.LastAttemptMS
				latestTS := cur.LatestTSMS
				b.mu.RUnlock()
				if hasM1 || !hasM2 || missedCount != 1 || attempts != 0 || lastAttempt != 0 || latestTS != t2.UnixMilli() {
					t.Fatalf("expected M1 dropped and M2 retained with reset attempts/cooldown, got hasM1=%v hasM2=%v count=%d attempts=%d lastAttempt=%d latestTS=%d",
						hasM1, hasM2, missedCount, attempts, lastAttempt, latestTS)
				}
				return
			}
			b.mu.RUnlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for max-attempts failure release")
	})

	t.Run("mid_flight_recovery_followed_by_failure_deletes_empty_marker", func(t *testing.T) {
		b := newTestBackfillBridge(t)
		b.client = &whatsmeow.Client{}

		t1 := time.Unix(1797646400, 0)
		tAnchor := time.Unix(1797646500, 0)
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M1", Timestamp: t1},
		})

		origSendPeer := sendPeerMessage
		defer func() { sendPeerMessage = origSendPeer }()

		entered := make(chan struct{})
		proceed := make(chan struct{})
		var calls int
		sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, _ *waE2E.Message) (whatsmeow.SendResponse, error) {
			calls++
			if calls == 1 {
				close(entered)
				<-proceed
			}
			return whatsmeow.SendResponse{}, errors.New("offline")
		}

		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: tAnchor},
			Message: &waE2E.Message{Conversation: proto.String("anchor")},
		})
		<-entered
		// M1 recovers via retry while attempt 1 is still in-flight.
		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "M1", Timestamp: t1},
			Message: &waE2E.Message{Conversation: proto.String("retried M1")},
		})
		close(proceed)

		deadline := time.Now().Add(2 * time.Second)
		deleted := false
		for time.Now().Before(deadline) {
			b.mu.RLock()
			_, exists := b.pendingUndecryptableBackfill[chat.String()]
			b.mu.RUnlock()
			if !exists {
				deleted = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !deleted {
			t.Fatal("expected zero-miss marker to be deleted after failed in-flight attempt")
		}

		var dbCount int
		dbDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(dbDeadline) {
			if err := b.runtimeDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM openmessage_whatsapp_undecryptable_backfill WHERE chat_key = ?`, chat.String()).Scan(&dbCount); err != nil {
				t.Fatalf("count persisted rows: %v", err)
			}
			if dbCount == 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if dbCount != 0 {
			t.Fatalf("expected persisted row to be deleted, got %d", dbCount)
		}

		// Subsequent normal message must not trigger a spurious backfill.
		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR2", Timestamp: time.Unix(1797646600, 0)},
			Message: &waE2E.Message{Conversation: proto.String("normal msg")},
		})
		if calls != 1 {
			t.Fatalf("expected no spurious backfill after empty marker cleanup, got calls=%d", calls)
		}
	})
}

func TestUndecryptableBackfillLegacyWriteFailureRetainsMarker(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	// Close the store so handleLegacyMessageRecovering fails in legacy-only mode.
	_ = store.Close()

	ownJID := watypes.NewJID("15550009999", watypes.DefaultUserServer)
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)

	b := &Bridge{
		sessionPath: filepath.Join(t.TempDir(), "whatsapp-session.db"),
		store:       store,
		logger:      zerolog.Nop(),
		client:      &whatsmeow.Client{Store: &wastore.Device{ID: &ownJID}},
	}
	if err := b.initRuntimeState(); err != nil {
		t.Fatalf("initRuntimeState: %v", err)
	}
	defer func() {
		b.mu.Lock()
		b.client = nil
		b.mu.Unlock()
		_ = b.Close()
	}()

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	calls := 0
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, _ *waE2E.Message) (whatsmeow.SendResponse, error) {
		calls++
		return whatsmeow.SendResponse{}, nil
	}

	unsubNonDurable := b.ObserveIngress(func(IngressFrame) error { return nil }, false)
	defer unsubNonDurable()

	t1 := time.Unix(1797646418, 0)
	b.applyEventWithSource(nil, &waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "LEG-DROP1", Timestamp: t1},
	})

	// Legacy write fails when retried LEG-DROP1 arrives: marker must NOT be erased.
	b.applyEventWithSource(nil, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "LEG-DROP1", PushName: "Alice", Timestamp: t1},
		Message: &waE2E.Message{Conversation: proto.String("retried body")},
	})

	// Newer message whose legacy write also fails must NOT trigger backfill.
	b.applyEventWithSource(nil, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "LEG-ANCHOR", PushName: "Alice", Timestamp: time.Unix(1797646500, 0)},
		Message: &waE2E.Message{Conversation: proto.String("newer body")},
	})

	b.mu.RLock()
	st := b.pendingUndecryptableBackfill[chat.String()]
	_, hasDrop := st.Missed["LEG-DROP1"]
	missedCount := 0
	var inFlight bool
	var attempts int
	if st != nil {
		missedCount = st.MissedCount
		inFlight = st.InFlight
		attempts = st.Attempts
	}
	b.mu.RUnlock()
	if st == nil || !hasDrop || missedCount != 1 || inFlight || attempts != 0 || calls != 0 {
		t.Fatalf("expected failed legacy write to retain marker and skip backfill, got st=%+v hasDrop=%v inFlight=%v attempts=%d calls=%d",
			st, hasDrop, inFlight, attempts, calls)
	}
}

func TestUndecryptableBackfillEvictedAndInFlightTimestampGuards(t *testing.T) {
	chat := watypes.NewJID("12269786333", watypes.DefaultUserServer)

	t.Run("evicted_misses_keep_latest_timestamp_bound", func(t *testing.T) {
		b := newTestBackfillBridge(t)
		b.client = &whatsmeow.Client{}

		origSendPeer := sendPeerMessage
		defer func() { sendPeerMessage = origSendPeer }()

		reqCh := make(chan *waE2E.Message, 4)
		sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
			reqCh <- message
			return whatsmeow.SendResponse{}, nil
		}

		const total = undecryptableBackfillMaxMissedPerChat + 2
		baseSec := int64(1797646000)
		for i := 1; i <= total; i++ {
			b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
				Info: watypes.MessageInfo{
					MessageSource: watypes.MessageSource{Chat: chat},
					ID:            watypes.MessageID(fmt.Sprintf("EV-%03d", i)),
					Timestamp:     time.Unix(baseSec+int64(i), 0),
				},
			})
		}

		// Recover all 256 tracked IDs (EV-003..EV-258) via retry, leaving 2 evicted misses.
		for i := 3; i <= total; i++ {
			b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
				Info: watypes.MessageInfo{
					MessageSource: watypes.MessageSource{Chat: chat, Sender: chat},
					ID:            watypes.MessageID(fmt.Sprintf("EV-%03d", i)),
					Timestamp:     time.Unix(baseSec+int64(i), 0),
				},
				Message: &waE2E.Message{Conversation: proto.String("recovered")},
			})
		}

		expectedBoundMS := (baseSec + int64(total)) * 1000
		b.mu.RLock()
		st := b.pendingUndecryptableBackfill[chat.String()]
		var missedCount, trackedLen int
		var latestTS int64
		if st != nil {
			missedCount = st.MissedCount
			trackedLen = len(st.Missed)
			latestTS = st.LatestTSMS
		}
		b.mu.RUnlock()
		if st == nil || missedCount != 2 || trackedLen != 0 || latestTS != expectedBoundMS {
			t.Fatalf("expected conservative LatestTSMS=%d with 2 evicted misses, got count=%d tracked=%d latestTS=%d",
				expectedBoundMS, missedCount, trackedLen, latestTS)
		}

		// Older anchor must NOT trigger or clear the evicted misses.
		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "OLDER_ANCHOR", Timestamp: time.Unix(baseSec+100, 0)},
			Message: &waE2E.Message{Conversation: proto.String("older")},
		})
		select {
		case req := <-reqCh:
			t.Fatalf("unexpected backfill request from older anchor with evicted misses: %+v", req)
		default:
		}

		// Newer anchor triggers backfill and clears the remaining 2 evicted misses.
		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "NEWER_ANCHOR", Timestamp: time.Unix(baseSec+int64(total)+10, 0)},
			Message: &waE2E.Message{Conversation: proto.String("newer")},
		})
		req := <-reqCh
		hsReq := req.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
		if hsReq == nil || hsReq.GetOldestMsgID() != "NEWER_ANCHOR" {
			t.Fatalf("expected NEWER_ANCHOR backfill request, got %+v", hsReq)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			b.mu.RLock()
			_, exists := b.pendingUndecryptableBackfill[chat.String()]
			b.mu.RUnlock()
			if !exists {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("expected remaining evicted misses to clear after newer anchor succeeded")
	})

	t.Run("in_flight_retry_updating_timestamp_past_anchor_is_retained", func(t *testing.T) {
		b := newTestBackfillBridge(t)
		b.client = &whatsmeow.Client{}

		tAnchor := time.Unix(1797646500, 0)
		tUpdated := time.Unix(1797646510, 0)

		// Initially recorded without timestamp (ts=0), so ANCHOR1 covers M1.
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M1"},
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
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "ANCHOR1", Timestamp: tAnchor},
			Message: &waE2E.Message{Conversation: proto.String("anchor")},
		})
		<-entered
		// Retry updates M1's timestamp to > ANCHOR1 while request is in-flight.
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "M1", Timestamp: tUpdated},
		})
		close(proceed)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			b.mu.RLock()
			st := b.pendingUndecryptableBackfill[chat.String()]
			if st != nil && !st.InFlight {
				ts, hasM1 := st.Missed["M1"]
				missedCount := st.MissedCount
				latestTS := st.LatestTSMS
				b.mu.RUnlock()
				if !hasM1 || missedCount != 1 || ts != tUpdated.UnixMilli() || latestTS != tUpdated.UnixMilli() {
					t.Fatalf("expected M1 with updated timestamp > anchorTS to be retained, got hasM1=%v count=%d ts=%d latest=%d",
						hasM1, missedCount, ts, latestTS)
				}
				return
			}
			b.mu.RUnlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for in-flight backfill release")
	})

	t.Run("mid_flight_eviction_does_not_leave_phantom_count", func(t *testing.T) {
		b := newTestBackfillBridge(t)
		b.client = &whatsmeow.Client{}

		baseSec := int64(1797646000)
		for i := 1; i <= undecryptableBackfillMaxMissedPerChat; i++ {
			b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
				Info: watypes.MessageInfo{
					MessageSource: watypes.MessageSource{Chat: chat},
					ID:            watypes.MessageID(fmt.Sprintf("MF-%03d", i)),
					Timestamp:     time.Unix(baseSec+int64(i), 0),
				},
			})
		}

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
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "MF-ANCHOR", Timestamp: time.Unix(baseSec+300, 0)},
			Message: &waE2E.Message{Conversation: proto.String("anchor")},
		})
		<-entered

		// M257 arrives mid-flight with timestamp > anchor, evicting MF-001 (which was in CoveredIDs).
		tNew := time.Unix(baseSec+305, 0)
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "MF-257", Timestamp: tNew},
		})
		close(proceed)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			b.mu.RLock()
			st := b.pendingUndecryptableBackfill[chat.String()]
			if st != nil && !st.InFlight {
				missedCount := st.MissedCount
				trackedLen := len(st.Missed)
				_, has257 := st.Missed["MF-257"]
				latestTS := st.LatestTSMS
				b.mu.RUnlock()
				if missedCount != 1 || trackedLen != 1 || !has257 || latestTS != tNew.UnixMilli() {
					t.Fatalf("expected only MF-257 remaining with MissedCount=1, got count=%d tracked=%d has257=%v latest=%d",
						missedCount, trackedLen, has257, latestTS)
				}
				return
			}
			b.mu.RUnlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for mid-flight eviction backfill release")
	})

	t.Run("evicted_zero_ts_retry_updates_timestamp_bound", func(t *testing.T) {
		b := newTestBackfillBridge(t)
		b.client = &whatsmeow.Client{}

		origSendPeer := sendPeerMessage
		defer func() { sendPeerMessage = origSendPeer }()

		reqCh := make(chan *waE2E.Message, 2)
		sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
			reqCh <- message
			return whatsmeow.SendResponse{}, nil
		}

		// Record Z0 without timestamp (ts=0) followed by 255 timestamped misses.
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "Z0"},
		})
		baseSec := int64(1797646000)
		for i := 2; i <= undecryptableBackfillMaxMissedPerChat; i++ {
			b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
				Info: watypes.MessageInfo{
					MessageSource: watypes.MessageSource{Chat: chat},
					ID:            watypes.MessageID(fmt.Sprintf("ZT-%03d", i)),
					Timestamp:     time.Unix(baseSec+int64(i), 0),
				},
			})
		}
		// 257th miss evicts Z0 (ts=0).
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{
				MessageSource: watypes.MessageSource{Chat: chat},
				ID:            "ZT-257",
				Timestamp:     time.Unix(baseSec+257, 0),
			},
		})

		// Retry of Z0 arrives with a newer timestamp; LatestTSMS must reflect it.
		tZ0 := time.Unix(baseSec+500, 0)
		b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
			Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat}, ID: "Z0", Timestamp: tZ0},
		})

		b.mu.RLock()
		st := b.pendingUndecryptableBackfill[chat.String()]
		latestTS := st.LatestTSMS
		missedCount := st.MissedCount
		_, hasZ0 := st.Missed["Z0"]
		b.mu.RUnlock()
		if latestTS != tZ0.UnixMilli() || missedCount != undecryptableBackfillMaxMissedPerChat+1 || !hasZ0 {
			t.Fatalf("expected evicted ts=0 retry to update LatestTSMS=%d without double-counting, got latest=%d count=%d hasZ0=%v",
				tZ0.UnixMilli(), latestTS, missedCount, hasZ0)
		}

		// Older anchor at baseSec+400 must NOT trigger because Z0 is at baseSec+500.
		b.maybeTriggerUndecryptableBackfill(nil, chat, &waevents.Message{
			Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: chat, Sender: chat}, ID: "OLDER_THAN_Z0", Timestamp: time.Unix(baseSec+400, 0)},
			Message: &waE2E.Message{Conversation: proto.String("older")},
		})
		select {
		case req := <-reqCh:
			t.Fatalf("expected older anchor not to trigger after Z0 timestamp update, got %+v", req)
		default:
		}
	})
}

func TestUndecryptableBackfillPNAnchorFindsLIDMarkerAndSendsBoth(t *testing.T) {
	b := newTestBackfillBridge(t)
	b.client = &whatsmeow.Client{}

	pnChat := watypes.NewJID("12269786333", watypes.DefaultUserServer)
	lidChat := watypes.NewJID("998877665544", watypes.HiddenUserServer)

	// Record undecryptable miss under @lid before the LID->PN mapping exists.
	b.handleUndecryptableMessage(&waevents.UndecryptableMessage{
		Info: watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: lidChat}, ID: "LID-MISS1", Timestamp: time.Unix(1797646418, 0)},
	})

	// Add LID<->PN mapping to session store after the miss was recorded.
	sessionDB, err := sql.Open("sqlite", b.sessionPath)
	if err != nil {
		t.Fatalf("open session db: %v", err)
	}
	if _, err := sessionDB.Exec(`CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT NOT NULL)`); err != nil {
		_ = sessionDB.Close()
		t.Fatalf("create lid map: %v", err)
	}
	if _, err := sessionDB.Exec(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)`, lidChat.User, pnChat.User); err != nil {
		_ = sessionDB.Close()
		t.Fatalf("insert lid map: %v", err)
	}
	_ = sessionDB.Close()

	origSendPeer := sendPeerMessage
	defer func() { sendPeerMessage = origSendPeer }()

	reqCh := make(chan *waE2E.Message, 4)
	sendPeerMessage = func(_ *whatsmeow.Client, _ context.Context, message *waE2E.Message) (whatsmeow.SendResponse, error) {
		reqCh <- message
		return whatsmeow.SendResponse{}, nil
	}

	// Anchor arrives with PN JID in both chatJID and evt.Info.Chat.
	b.maybeTriggerUndecryptableBackfill(nil, pnChat, &waevents.Message{
		Info:    watypes.MessageInfo{MessageSource: watypes.MessageSource{Chat: pnChat, Sender: pnChat}, ID: "PN-ANCHOR1", Timestamp: time.Unix(1797646500, 0)},
		Message: &waE2E.Message{Conversation: proto.String("hello")},
	})

	gotChats := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case req := <-reqCh:
			hs := req.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
			if hs == nil {
				t.Fatalf("expected HistorySyncOnDemandRequest, got %+v", req)
			}
			gotChats[hs.GetChatJID()] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for target chat %d", i)
		}
	}
	if !gotChats[pnChat.String()] || !gotChats[lidChat.String()] {
		t.Fatalf("expected backfill requests for both PN and LID chats, got %+v", gotChats)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.RLock()
		_, exists := b.pendingUndecryptableBackfill[lidChat.String()]
		b.mu.RUnlock()
		if !exists {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected @lid marker to clear after PN anchor triggered backfill")
}
