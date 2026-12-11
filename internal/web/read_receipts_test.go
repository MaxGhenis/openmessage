package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func waitUntil(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

func TestMarkReadGoogleSendsLatestCanonicalMessageAndDeduplicates(t *testing.T) {
	orig := googleMarkRead
	t.Cleanup(func() { googleMarkRead = orig })

	var mu sync.Mutex
	type call struct {
		convID string
		msgID  string
	}
	var calls []call
	googleMarkRead = func(_ context.Context, _ *client.Client, convID, msgID string) error {
		mu.Lock()
		calls = append(calls, call{convID: convID, msgID: msgID})
		mu.Unlock()
		return nil
	}

	fakeCli := &client.Client{GM: &libgm.Client{}}
	ts := newTestServerWithOptions(t, APIOptions{
		Client: func() *client.Client { return fakeCli },
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "gm-1",
		SourcePlatform: "sms",
		UnreadCount:    1,
		LastMessageTS:  2000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "gm-msg-1",
		ConversationID: "gm-1",
		Body:           "hello",
		TimestampMS:    1500,
		IsFromMe:       false,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "tmp_local_1",
		ConversationID: "gm-1",
		Body:           "pending",
		TimestampMS:    2000,
		IsFromMe:       false,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) == 1
	})
	if calls[0].convID != "gm-1" || calls[0].msgID != "gm-msg-1" {
		t.Fatalf("googleMarkRead call = %+v, want conv=gm-1 msg=gm-msg-1", calls[0])
	}

	// Repeat mark-read with no new messages must not resend.
	resp2, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("calls after repeat = %d, want 1", len(calls))
	}
}

func TestMarkReadWhatsAppBatchesGroupBySender(t *testing.T) {
	var mu sync.Mutex
	type waCall struct {
		convID string
		ids    []string
		sender string
	}
	var calls []waCall

	ts := newTestServerWithOptions(t, APIOptions{
		MarkWhatsAppRead: func(convID string, messageIDs []string, senderID string, _ time.Time) error {
			mu.Lock()
			calls = append(calls, waCall{
				convID: convID,
				ids:    slices.Clone(messageIDs),
				sender: senderID,
			})
			mu.Unlock()
			return nil
		},
	})

	const convID = "whatsapp:120363019999999999@g.us"
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		IsGroup:        true,
		SourcePlatform: "whatsapp",
		UnreadCount:    3,
		LastMessageTS:  3000,
	}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*db.Message{
		{MessageID: "whatsapp:m1", SourceID: "m1", ConversationID: convID, SenderNumber: "+15551110001", TimestampMS: 1000, SourcePlatform: "whatsapp"},
		{MessageID: "whatsapp:m2", SourceID: "m2", ConversationID: convID, SenderNumber: "+15551110002", TimestampMS: 2000, SourcePlatform: "whatsapp"},
		{MessageID: "whatsapp:m3", SourceID: "m3", ConversationID: convID, SenderNumber: "+15551110001", TimestampMS: 3000, SourcePlatform: "whatsapp"},
	} {
		if err := ts.store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	resp, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+convID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) == 2
	})
	if calls[0].sender != "+15551110001" || !slices.Equal(calls[0].ids, []string{"m1", "m3"}) {
		t.Fatalf("batch[0] = %+v, want sender=+15551110001 ids=[m1 m3]", calls[0])
	}
	if calls[1].sender != "+15551110002" || !slices.Equal(calls[1].ids, []string{"m2"}) {
		t.Fatalf("batch[1] = %+v, want sender=+15551110002 ids=[m2]", calls[1])
	}
}

func TestMarkReadSignalAndTransportFailureKeepsLocalRead(t *testing.T) {
	const convID = "signal:+15551234567"
	srcID := v2keys.SignalIncomingSourceID(convID, "+15551234567", 5000)

	var mu sync.Mutex
	shouldFail := true
	var gotTargets []signallive.ReadReceiptTarget

	ts := newTestServerWithOptions(t, APIOptions{
		MarkSignalRead: func(cID string, targets []signallive.ReadReceiptTarget) error {
			mu.Lock()
			defer mu.Unlock()
			gotTargets = append(gotTargets, targets...)
			if shouldFail {
				return errors.New("signal offline")
			}
			return nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		SourcePlatform: "signal",
		UnreadCount:    1,
		LastMessageTS:  5000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "signal:" + srcID,
		SourceID:       srcID,
		ConversationID: convID,
		SenderNumber:   "+15551234567",
		TimestampMS:    5000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	// Transport fails: HTTP 200, local unread cleared, cursor NOT advanced.
	resp, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+convID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(gotTargets) == 1
	})
	convo, err := ts.store.GetConversation(convID)
	if err != nil || convo.UnreadCount != 0 {
		t.Fatalf("convo = %+v, err=%v; want UnreadCount=0", convo, err)
	}
	cursor, err := ts.store.GetReadReceiptCursor(convID)
	if err != nil || cursor == nil || cursor.LastMessageTS != 0 || cursor.PendingSinceTS != 5000 {
		t.Fatalf("cursor after transport failure = %+v, err=%v; want LastMessageTS=0 PendingSinceTS=5000", cursor, err)
	}
}

func TestSettingsTogglePausesOutboundReadReceipts(t *testing.T) {
	var mu sync.Mutex
	var waCalls int
	ts := newTestServerWithOptions(t, APIOptions{
		MarkWhatsAppRead: func(string, []string, string, time.Time) error {
			mu.Lock()
			waCalls++
			mu.Unlock()
			return nil
		},
	})

	// Default status & settings report send_read_receipts=true.
	resp, err := http.Get(ts.server.URL + "/api/settings")
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&settings); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if settings["send_read_receipts"] != true {
		t.Fatalf("initial settings = %+v, want send_read_receipts=true", settings)
	}

	// Pause via POST /api/settings.
	postResp, err := http.Post(ts.server.URL+"/api/settings", "application/json", strings.NewReader(`{"send_read_receipts":false}`))
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != 200 {
		t.Fatalf("POST /api/settings status = %d, want 200", postResp.StatusCode)
	}

	const convID = "whatsapp:15551112222@s.whatsapp.net"
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		SourcePlatform: "whatsapp",
		UnreadCount:    1,
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:m1",
		SourceID:       "m1",
		ConversationID: convID,
		SenderNumber:   "+15551112222",
		TimestampMS:    1000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	mr, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+convID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	mr.Body.Close()
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	if waCalls != 0 {
		mu.Unlock()
		t.Fatalf("waCalls while paused = %d, want 0", waCalls)
	}
	mu.Unlock()

	// Re-enabling does NOT retroactively send m1, only future m2.
	reEnable, err := http.Post(ts.server.URL+"/api/settings", "application/json", strings.NewReader(`{"send_read_receipts":true}`))
	if err != nil {
		t.Fatal(err)
	}
	reEnable.Body.Close()
	mr2, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+convID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	mr2.Body.Close()
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	if waCalls != 0 {
		mu.Unlock()
		t.Fatalf("waCalls for already-read paused m1 = %d, want 0", waCalls)
	}
	mu.Unlock()

	if err := ts.store.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:m2",
		SourceID:       "m2",
		ConversationID: convID,
		SenderNumber:   "+15551112222",
		TimestampMS:    2000,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	mr3, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+convID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	mr3.Body.Close()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return waCalls == 1
	})
}

type testReadRegistry struct {
	caps map[string]bridge.CapabilitySet
}

func (r testReadRegistry) Snapshot(string) (bridge.Snapshot, bool) {
	return bridge.Snapshot{}, false
}

func (r testReadRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	return r.caps[accountID]
}

func (r testReadRegistry) Acquire(context.Context, string, bridge.Capability) (*bridge.DispatchLease, error) {
	return nil, bridge.ErrCapabilityUnavailable
}

func TestMarkReadV2PrimaryEnqueuesOutboxReceipt(t *testing.T) {
	v2, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2.Close() })

	nowMS := time.Now().UnixMilli()
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID:   "whatsapp-primary",
		BridgeKey:   "whatsmeow",
		DisplayName: "WhatsApp",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-wa-conv",
		AccountID:            "whatsapp-primary",
		RemoteConversationID: "whatsapp:15551112222@s.whatsapp.net",
		Kind:                 sqlite.ConversationKindDirect,
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		LastMessageAtMS:      nowMS,
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	inboxID, err := repo.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID:      "inbox-1",
		AccountID:    "whatsapp-primary",
		DedupeKey:    "inbox-1",
		Codec:        "test",
		CodecVersion: 1,
		Payload:      []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ProjectMessage(context.Background(), sqlite.MessageProjection{
		InboxID: inboxID,
		Message: sqlite.Message{
			MessageID:       "v2-wa-msg-1",
			ConversationID:  "v2-wa-conv",
			AccountID:       "whatsapp-primary",
			RemoteMessageID: "wa-remote-1",
			Direction:       sqlite.MessageDirectionIncoming,
			Body:            "hi",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    nowMS - 1000,
		},
	}); err != nil {
		t.Fatal(err)
	}

	reg := testReadRegistry{caps: map[string]bridge.CapabilitySet{"whatsapp-primary": {ReadReceipts: true}}}
	svc, err := messaging.NewMessageService(
		v2,
		reg,
		nil,
		messaging.SystemClock{},
		messaging.CryptoIDSource{},
	)
	if err != nil {
		t.Fatal(err)
	}
	ts := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2: &V2Options{
			V2Store:  v2,
			Service:  svc,
			Registry: reg,
		},
	})

	resp, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-wa-conv"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	pending, err := svc.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Kind != sqlite.OutboxKindRead {
		t.Fatalf("pending = %+v, want 1 read receipt outbox item", pending)
	}
}

func TestMarkReadReturnsNotFoundAndDrainsConcurrentSameSecondBursts(t *testing.T) {
	ts := newTestServerWithOptions(t, APIOptions{})
	resp, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"missing-conv"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("legacy missing conv status = %d, want 404", resp.StatusCode)
	}

	// Concurrent same-second WhatsApp arrivals while first receipt is in flight must queue and drain.
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var calls [][]string

	ts2 := newTestServerWithOptions(t, APIOptions{
		MarkWhatsAppRead: func(_ string, ids []string, _ string, _ time.Time) error {
			mu.Lock()
			callIdx := len(calls)
			calls = append(calls, slices.Clone(ids))
			mu.Unlock()
			if callIdx == 0 {
				close(started)
				<-release
			}
			return nil
		},
	})

	const convID = "whatsapp:15551112222@s.whatsapp.net"
	const sameTS = int64(1_900_000_000_000)
	if err := ts2.store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		SourcePlatform: "whatsapp",
		UnreadCount:    1,
		LastMessageTS:  sameTS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts2.store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:zzz-1", SourceID: "zzz-1", ConversationID: convID,
		SenderNumber: "+15551112222", TimestampMS: sameTS, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}

	mr1, err := http.Post(ts2.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+convID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	mr1.Body.Close()
	<-started

	// Second message lands in the EXACT same second while mr1's transport call is in flight.
	if err := ts2.store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:aaa-2", SourceID: "aaa-2", ConversationID: convID,
		SenderNumber: "+15551112222", TimestampMS: sameTS, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts2.store.IncrementConversationUnread(convID); err != nil {
		t.Fatal(err)
	}
	mr2, err := http.Post(ts2.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+convID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	mr2.Body.Close()
	close(release)

	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) == 2
	})
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(calls[0], []string{"zzz-1"}) || !slices.Equal(calls[1], []string{"aaa-2"}) {
		t.Fatalf("calls = %+v, want [[zzz-1] [aaa-2]]", calls)
	}

	// Signal partial unsupported advances cursor after valid batch sends.
	const sigConv = "signal:+15559990000"
	sigSrc := v2keys.SignalIncomingSourceID(sigConv, "+15559990000", 7000)
	var sigCalls int
	tsSig := newTestServerWithOptions(t, APIOptions{
		MarkSignalRead: func(string, []signallive.ReadReceiptTarget) error {
			sigCalls++
			return &signallive.PartialReadReceiptUnsupportedError{Cause: signallive.ErrReadReceiptTargetUnsupported}
		},
	})
	if err := tsSig.store.UpsertConversation(&db.Conversation{
		ConversationID: sigConv, SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 7000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tsSig.store.UpsertMessage(&db.Message{
		MessageID: "signal:" + sigSrc, SourceID: sigSrc, ConversationID: sigConv,
		SenderNumber: "+15559990000", TimestampMS: 7000, SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	sigResp, err := http.Post(tsSig.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+sigConv+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	sigResp.Body.Close()
	waitUntil(t, func() bool {
		c, err := tsSig.store.GetReadReceiptCursor(sigConv)
		return err == nil && c != nil && c.LastMessageTS == 7000
	})
	if sigCalls != 1 {
		t.Fatalf("sigCalls = %d, want 1", sigCalls)
	}
}

func TestMarkReadLegacyFailureRetriesPendingFloorAndDrainsOver50Messages(t *testing.T) {
	const sigConv = "signal:+15557778888"
	sigSrc := v2keys.SignalIncomingSourceID(sigConv, "+15557778888", 5000)

	var sigCalls atomic.Int32
	ts := newTestServerWithOptions(t, APIOptions{
		MarkSignalRead: func(_ string, targets []signallive.ReadReceiptTarget) error {
			n := sigCalls.Add(1)
			if n == 1 {
				return errors.New("temporary offline")
			}
			return nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: sigConv, SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "signal:" + sigSrc, SourceID: sigSrc, ConversationID: sigConv,
		SenderNumber: "+15557778888", TimestampMS: 5000, SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	// Open 1 fails: UnreadCount=0 locally, cursor has LastMessageTS=0 and PendingSinceTS=5000.
	r1, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+sigConv+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	r1.Body.Close()
	waitUntil(t, func() bool { return sigCalls.Load() == 1 })
	c1, _ := ts.store.GetReadReceiptCursor(sigConv)
	if c1 == nil || c1.LastMessageTS != 0 || c1.PendingSinceTS != 5000 {
		t.Fatalf("cursor after transient failure = %+v, want LastMessageTS=0 PendingSinceTS=5000", c1)
	}

	// Open 2 retries successfully and advances cursor cleanly to 5000.
	r2, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+sigConv+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	waitUntil(t, func() bool {
		c, _ := ts.store.GetReadReceiptCursor(sigConv)
		return c != nil && c.LastMessageTS == 5000 && c.PendingSinceTS == 0
	})
	if sigCalls.Load() != 2 {
		t.Fatalf("sigCalls = %d, want 2", sigCalls.Load())
	}

	// WhatsApp >50 message burst drains all 75 in 2 sequential chunks + skips unknown sender batch cleanly.
	const waConv = "whatsapp:15551230000@g.us"
	var mu sync.Mutex
	var waSentIDs []string
	var waBatches int
	tsWA := newTestServerWithOptions(t, APIOptions{
		MarkWhatsAppRead: func(_ string, ids []string, senderID string, _ time.Time) error {
			mu.Lock()
			defer mu.Unlock()
			waBatches++
			waSentIDs = append(waSentIDs, ids...)
			if senderID == "Me" {
				return whatsapplive.ErrReadReceiptSenderUnknown
			}
			return nil
		},
	})
	if err := tsWA.store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, IsGroup: true, SourcePlatform: "whatsapp", UnreadCount: 75, LastMessageTS: 75000,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 75; i++ {
		sender := "+15550001111"
		if i == 75 {
			sender = "Me"
		}
		if err := tsWA.store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("whatsapp:m%02d", i), SourceID: fmt.Sprintf("m%02d", i),
			ConversationID: waConv, SenderNumber: sender, TimestampMS: int64(i * 1000), SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}
	}
	rWA, err := http.Post(tsWA.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+waConv+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	rWA.Body.Close()
	waitUntil(t, func() bool {
		c, err := tsWA.store.GetReadReceiptCursor(waConv)
		return err == nil && c != nil && c.LastMessageTS == 75000
	})
	mu.Lock()
	defer mu.Unlock()
	if len(waSentIDs) != 75 || waBatches < 2 {
		t.Fatalf("waSentIDs len=%d batches=%d, want all 75 IDs across >=2 batches", len(waSentIDs), waBatches)
	}
}

func TestDualWriteDoesNotPoisonV2CursorAndV1OutboxExcludesReadRows(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-dual.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	now := time.Now()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	orig := googleMarkRead
	t.Cleanup(func() { googleMarkRead = orig })
	var failGoogle atomic.Bool
	failGoogle.Store(true)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	googleMarkRead = func(context.Context, *client.Client, string, string) error {
		once.Do(func() { close(started) })
		<-release
		if failGoogle.Load() {
			return errors.New("google disconnected")
		}
		return nil
	}

	ts := newTestServerWithOptions(t, APIOptions{
		V2:     &V2Options{V2Store: v2Store},
		Client: func() *client.Client { return &client.Client{GM: &libgm.Client{}} },
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "gm-dual", SourcePlatform: "sms", UnreadCount: 1, LastMessageTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertMessage(&db.Message{
		MessageID: "gm-msg-1", ConversationID: "gm-dual", Body: "hi", TimestampMS: 2000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "imessage-legacy", SourcePlatform: "imessage", UnreadCount: 1, LastMessageTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}

	// Non-v2 platform marks read cleanly without error or poisoning.
	imResp, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"imessage-legacy"}`))
	if err != nil {
		t.Fatal(err)
	}
	imResp.Body.Close()
	if imResp.StatusCode != http.StatusOK {
		t.Fatalf("imessage mark-read status = %d, want 200", imResp.StatusCode)
	}

	// 1. Legacy dual-write failure must NOT poison v2 read_cursors after transport fails.
	failStarted := make(chan struct{})
	failDone := make(chan struct{})
	googleMarkRead = func(context.Context, *client.Client, string, string) error {
		close(failStarted)
		defer close(failDone)
		return errors.New("google disconnected")
	}
	rFail, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-dual"}`))
	if err != nil {
		t.Fatal(err)
	}
	rFail.Body.Close()
	<-failStarted
	<-failDone
	if _, err := v2Store.GetReadCursor("local-primary:google-primary", "gm-dual"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("v2 read cursor poisoned after failed legacy send: %v", err)
	}
	if cur, err := ts.store.GetReadReceiptCursor("gm-dual"); err != nil || cur == nil || cur.LastMessageTS != 0 || cur.PendingSinceTS != 2000 {
		t.Fatalf("legacy cursor after failed dual-write = %+v, err=%v; want PendingSinceTS=2000", cur, err)
	}

	// 2. Concurrent send_receipt=false arriving while send_receipt=true is in flight serializes behind it.
	googleMarkRead = func(context.Context, *client.Client, string, string) error {
		once.Do(func() { close(started) })
		<-release
		if failGoogle.Load() {
			return errors.New("google disconnected")
		}
		return nil
	}
	resp1, err := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-dual"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	<-started

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp2, postErr := http.Post(ts.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-dual","send_receipt":false}`))
		if postErr == nil {
			resp2.Body.Close()
		}
	}()
	close(release)
	wg.Wait()
	waitUntil(t, func() bool {
		c, err := v2Store.GetReadCursor("local-primary:google-primary", "gm-dual")
		return err == nil && c.LastReadAtMS == 2000
	})

	// V1 outbox excludes kind='read' rows from tray responses while retaining queryable direct access.
	h := newA3Harness(t, true)
	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: a3GoogleConversationID, AccountID: "google-primary", RemoteConversationID: a3GoogleConversationID,
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: now.UnixMilli(), CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.UpsertDevice(sqlite.Device{
		DeviceID: v2keys.LocalInstallationDeviceID("google-primary"), AccountID: "google-primary",
		Kind: sqlite.DeviceKindLocalInstallation, State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	msgRepo, _ := sqlite.NewMessageRepository(h.v2, func() time.Time { return now })
	_ = msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "tray-in-msg", ConversationID: a3GoogleConversationID, AccountID: "google-primary",
			RemoteMessageID: "tray-remote", Direction: sqlite.MessageDirectionIncoming,
			State: sqlite.MessageStateActive, OccurredAtMS: now.UnixMilli(),
		},
	})
	trayReadSvc, err := messaging.NewMessageService(h.v2, readCapRegistry{}, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trayReadSvc.MarkReadBatch(context.Background(), messaging.MarkReadBatchCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID: "google-primary", ConversationID: a3GoogleConversationID, IdempotencyKey: "mark-read:tray",
		},
		DeviceID:         v2keys.LocalInstallationDeviceID("google-primary"),
		TargetMessageIDs: []string{"tray-in-msg"},
		ReadAt:           now,
	}); err != nil {
		t.Fatal(err)
	}
	trayResp := h.request(t, http.MethodGet, "/api/v1/outbox?limit=500", "", nil)
	assertA3Status(t, trayResp, http.StatusOK)
	var trayItems []map[string]any
	if err := json.Unmarshal(trayResp.body, &trayItems); err != nil {
		t.Fatal(err)
	}
	for _, row := range trayItems {
		if row["kind"] == "read" {
			t.Fatalf("/api/v1/outbox leaked hidden read row into tray: %s", trayResp.body)
		}
	}
}

func TestPR332HardeningFailClosedPauseSilenceGuardFallbackV2AliasAndStrictJSON(t *testing.T) {
	orig := googleMarkRead
	t.Cleanup(func() { googleMarkRead = orig })

	// 1. P0 #1 (fail closed on corrupt setting) + P2 (strict single JSON validation).
	tsCorrupt := newTestServerWithOptions(t, APIOptions{
		MarkWhatsAppRead: func(string, []string, string, time.Time) error {
			t.Fatal("MarkWhatsAppRead must fail closed on corrupt send_read_receipts value")
			return nil
		},
	})
	if err := tsCorrupt.store.SetSetting(db.SettingSendReadReceipts, "corrupted_value"); err != nil {
		t.Fatal(err)
	}
	if err := tsCorrupt.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551110000@s.whatsapp.net", SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tsCorrupt.store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:m-corrupt", SourceID: "m-corrupt", ConversationID: "whatsapp:15551110000@s.whatsapp.net",
		SenderNumber: "+15551110000", TimestampMS: 1000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	mrBadJSON, err := http.Post(tsCorrupt.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"whatsapp:15551110000@s.whatsapp.net"}{"extra":true}`))
	if err != nil {
		t.Fatal(err)
	}
	mrBadJSON.Body.Close()
	if mrBadJSON.StatusCode != http.StatusBadRequest {
		t.Fatalf("/api/mark-read trailing JSON status = %d, want 400", mrBadJSON.StatusCode)
	}
	setBadJSON, err := http.Post(tsCorrupt.server.URL+"/api/settings", "application/json", strings.NewReader(`{"send_read_receipts":true} trailing`))
	if err != nil {
		t.Fatal(err)
	}
	setBadJSON.Body.Close()
	if setBadJSON.StatusCode != http.StatusBadRequest {
		t.Fatalf("/api/settings trailing JSON status = %d, want 400", setBadJSON.StatusCode)
	}
	mrCorrupt, err := http.Post(tsCorrupt.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"whatsapp:15551110000@s.whatsapp.net"}`))
	if err != nil {
		t.Fatal(err)
	}
	mrCorrupt.Body.Close()
	if mrCorrupt.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", mrCorrupt.StatusCode)
	}
	time.Sleep(30 * time.Millisecond)

	// 2. P0 #2: Pausing mid multi-sender WhatsApp dispatch cancels remaining batches,
	//    advances pending floor, and cancels queued v2 outbox read rows.
	batch1Started := make(chan struct{})
	releaseBatch1 := make(chan struct{})
	var waSenders []string
	var waMu sync.Mutex
	hPause := newA3Harness(t, true)
	v2PausedNow := time.Now()
	if err := hPause.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: v2PausedNow.UnixMilli(), UpdatedAtMS: v2PausedNow.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := hPause.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: "gm-pause-v2", AccountID: "google-primary", RemoteConversationID: "gm-pause-remote",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: v2PausedNow.UnixMilli(), CreatedAtMS: v2PausedNow.UnixMilli(), UpdatedAtMS: v2PausedNow.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := hPause.v2.UpsertDevice(sqlite.Device{
		DeviceID: v2keys.LocalInstallationDeviceID("google-primary"), AccountID: "google-primary",
		Kind: sqlite.DeviceKindLocalInstallation, State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: v2PausedNow.UnixMilli(), UpdatedAtMS: v2PausedNow.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	msgRepoPause, _ := sqlite.NewMessageRepository(hPause.v2, func() time.Time { return v2PausedNow })
	_ = msgRepoPause.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "v2-pause-msg", ConversationID: "gm-pause-v2", AccountID: "google-primary",
			RemoteMessageID: "v2-pause-remote-msg", Direction: sqlite.MessageDirectionIncoming,
			State: sqlite.MessageStateActive, OccurredAtMS: v2PausedNow.UnixMilli(),
		},
	})
	pauseReadSvc, err := messaging.NewMessageService(hPause.v2, readCapRegistry{}, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatal(err)
	}
	subsPause, err := pauseReadSvc.MarkReadBatch(context.Background(), messaging.MarkReadBatchCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID: "google-primary", ConversationID: "gm-pause-v2", IdempotencyKey: "mark-read:pause-v2",
		},
		DeviceID:         v2keys.LocalInstallationDeviceID("google-primary"),
		TargetMessageIDs: []string{"v2-pause-msg"},
		ReadAt:           v2PausedNow,
	})
	if err != nil || len(subsPause) != 1 {
		t.Fatalf("MarkReadBatch(pause) = %+v, %v", subsPause, err)
	}

	tsPause := newTestServerWithOptions(t, APIOptions{
		V2: &V2Options{
			Service: pauseReadSvc, V2Store: hPause.v2, Blobs: nil, Registry: readCapRegistry{},
		},
		MarkWhatsAppRead: func(_ string, _ []string, senderID string, _ time.Time) error {
			waMu.Lock()
			waSenders = append(waSenders, senderID)
			n := len(waSenders)
			waMu.Unlock()
			if n == 1 {
				close(batch1Started)
				<-releaseBatch1
			}
			return nil
		},
	})
	const waGrp = "whatsapp:120363011122233344@g.us"
	_ = tsPause.store.UpsertConversation(&db.Conversation{
		ConversationID: waGrp, IsGroup: true, SourcePlatform: "whatsapp", UnreadCount: 2, LastMessageTS: 2000,
	})
	_ = tsPause.store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:g1", SourceID: "g1", ConversationID: waGrp, SenderNumber: "+15550000001", TimestampMS: 1000, SourcePlatform: "whatsapp",
	})
	_ = tsPause.store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:g2", SourceID: "g2", ConversationID: waGrp, SenderNumber: "+15550000002", TimestampMS: 2000, SourcePlatform: "whatsapp",
	})
	rGrp, err := http.Post(tsPause.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"`+waGrp+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	rGrp.Body.Close()
	<-batch1Started

	rPauseSetting, err := http.Post(tsPause.server.URL+"/api/settings", "application/json", strings.NewReader(`{"send_read_receipts":false}`))
	if err != nil {
		t.Fatal(err)
	}
	rPauseSetting.Body.Close()
	close(releaseBatch1)
	time.Sleep(40 * time.Millisecond)

	waMu.Lock()
	sentCount := len(waSenders)
	waMu.Unlock()
	if sentCount != 1 {
		t.Fatalf("WA group sender batches sent after pause = %d (%v), want 1 (stopped before batch 2)", sentCount, waSenders)
	}
	pauseDeliv, _ := pauseReadSvc.Get(context.Background(), subsPause[0].OutboxID)
	if pauseDeliv.State != messaging.OutboxCanceled {
		t.Fatalf("v2 outbox read row after POST /api/settings false = %s, want canceled", pauseDeliv.State)
	}

	// 3. P0 #5 (no fallback to suppressed M1) + P1 #13 (phone-silence hold & recovery).
	var phoneResponding atomic.Bool
	phoneResponding.Store(false)
	var gmCalls []string
	var gmMu sync.Mutex
	googleMarkRead = func(_ context.Context, _ *client.Client, convID, msgID string) error {
		gmMu.Lock()
		gmCalls = append(gmCalls, msgID)
		gmMu.Unlock()
		return nil
	}
	fakeCli := &client.Client{GM: &libgm.Client{}}
	tsGM := newTestServerWithOptions(t, APIOptions{
		Client:                func() *client.Client { return fakeCli },
		GooglePhoneResponding: phoneResponding.Load,
	})
	_ = tsGM.store.UpsertConversation(&db.Conversation{
		ConversationID: "gm-guard", SourcePlatform: "sms", UnreadCount: 1, LastMessageTS: 1000,
	})
	_ = tsGM.store.UpsertMessage(&db.Message{
		MessageID: "gm-m1", ConversationID: "gm-guard", TimestampMS: 1000, SourcePlatform: "sms",
	})
	// Phone silent: holds receipt without advancing cursor.
	rHeld, err := http.Post(tsGM.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-guard"}`))
	if err != nil {
		t.Fatal(err)
	}
	rHeld.Body.Close()
	time.Sleep(30 * time.Millisecond)
	gmMu.Lock()
	heldCalls := len(gmCalls)
	gmMu.Unlock()
	if heldCalls != 0 {
		t.Fatalf("googleMarkRead calls while phone silent = %d, want 0", heldCalls)
	}

	// Phone recovers: retrying /api/mark-read delivers gm-m1 and advances cursor.
	phoneResponding.Store(true)
	rRec, err := http.Post(tsGM.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-guard"}`))
	if err != nil {
		t.Fatal(err)
	}
	rRec.Body.Close()
	waitUntil(t, func() bool {
		gmMu.Lock()
		defer gmMu.Unlock()
		return len(gmCalls) == 1
	})

	// P0 #5: UnreadCount bumps before M2 arrives in SQLite -> suppressed M1 must NOT re-fire.
	_ = tsGM.store.IncrementConversationUnread("gm-guard")
	rNoFallback, err := http.Post(tsGM.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-guard"}`))
	if err != nil {
		t.Fatal(err)
	}
	rNoFallback.Body.Close()
	time.Sleep(30 * time.Millisecond)
	gmMu.Lock()
	afterNoFallback := len(gmCalls)
	gmMu.Unlock()
	if afterNoFallback != 1 {
		t.Fatalf("googleMarkRead calls after M1 suppressed & M2 unsynced = %d, want 1", afterNoFallback)
	}

	// 4. P0 #6: V2Primary /api/mark-read syncs legacy UnreadCount + read_receipt_cursors across WA JID/E.164 alias.
	v2pNow := time.Now()
	v2pStore, err := sqlite.Open(filepath.Join(t.TempDir(), "v2p.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2pStore.Close() })
	_ = v2pStore.UpsertAccount(sqlite.Account{
		AccountID: "whatsapp-primary", BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: v2pNow.UnixMilli(), UpdatedAtMS: v2pNow.UnixMilli(),
	})
	_ = v2pStore.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-wa-alias", AccountID: "whatsapp-primary", RemoteConversationID: "whatsapp:+15554443333",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 5000, CreatedAtMS: v2pNow.UnixMilli(), UpdatedAtMS: v2pNow.UnixMilli(),
	})
	v2pService, err := messaging.NewMessageService(v2pStore, hPause.registry, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatal(err)
	}
	tsV2P := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{Service: v2pService, V2Store: v2pStore, Registry: hPause.registry},
	})
	const legacyWA = "whatsapp:15554443333@s.whatsapp.net"
	_ = tsV2P.store.UpsertConversation(&db.Conversation{
		ConversationID: legacyWA, SourcePlatform: "whatsapp", UnreadCount: 2, LastMessageTS: 5000,
	})
	_ = tsV2P.store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:wa-alias-msg", SourceID: "wa-alias-msg", ConversationID: legacyWA, TimestampMS: 5000, SourcePlatform: "whatsapp",
	})
	rAlias, err := http.Post(tsV2P.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-wa-alias"}`))
	if err != nil {
		t.Fatal(err)
	}
	rAlias.Body.Close()
	if rAlias.StatusCode != http.StatusOK {
		t.Fatalf("v2Primary /api/mark-read status = %d, want 200", rAlias.StatusCode)
	}
	legacyAfter, err := tsV2P.store.GetConversation(legacyWA)
	if err != nil || legacyAfter.UnreadCount != 0 {
		t.Fatalf("legacy alias UnreadCount = %+v, err=%v; want 0", legacyAfter, err)
	}
	legacyCursor, err := tsV2P.store.GetReadReceiptCursor(legacyWA)
	if err != nil || legacyCursor == nil || legacyCursor.LastMessageTS != 5000 {
		t.Fatalf("legacy alias read_receipt_cursor = %+v, err=%v; want LastMessageTS=5000", legacyCursor, err)
	}
}

type cancelOnEOFBody struct {
	reader *strings.Reader
	cancel context.CancelFunc
}

func (b *cancelOnEOFBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if errors.Is(err, io.EOF) && b.cancel != nil {
		b.cancel()
	}
	return n, err
}

func (b *cancelOnEOFBody) Close() error { return nil }

func TestRound2WebReadReceiptFixes(t *testing.T) {
	// 1. P1 #2 + P1 #6: MarkWhatsAppReadContext receives ctx AND bounded >50 burst does not sweep 66th message arriving during page 1.
	var mu sync.Mutex
	var waIDs []string
	var sawCtx bool
	inserted66 := false
	var storeRef *db.Store

	tsWA := newTestServerWithOptions(t, APIOptions{
		MarkWhatsAppReadContext: func(ctx context.Context, _ string, messageIDs []string, _ string, _ time.Time) error {
			mu.Lock()
			if ctx != nil {
				sawCtx = true
			}
			waIDs = append(waIDs, messageIDs...)
			needInsert := !inserted66 && storeRef != nil
			if needInsert {
				inserted66 = true
			}
			mu.Unlock()
			if needInsert {
				_ = storeRef.UpsertMessage(&db.Message{
					MessageID: "whatsapp:r2-066", SourceID: "r2-066", ConversationID: "whatsapp:15559990001@s.whatsapp.net",
					SenderNumber: "+15559990001", TimestampMS: 90_000, SourcePlatform: "whatsapp",
				})
			}
			return nil
		},
	})
	storeRef = tsWA.store
	const waConv = "whatsapp:15559990001@s.whatsapp.net"
	_ = tsWA.store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, SourcePlatform: "whatsapp", UnreadCount: 65, LastMessageTS: 65_000,
	})
	for i := 1; i <= 65; i++ {
		_ = tsWA.store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("whatsapp:r2-%03d", i), SourceID: fmt.Sprintf("r2-%03d", i),
			ConversationID: waConv, SenderNumber: "+15559990001", TimestampMS: int64(1000 * i),
			SourcePlatform: "whatsapp",
		})
	}
	rWA, err := http.Post(tsWA.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"whatsapp:15559990001@s.whatsapp.net"}`))
	if err != nil {
		t.Fatal(err)
	}
	rWA.Body.Close()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(waIDs) >= 65
	})
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	gotWA := append([]string(nil), waIDs...)
	gotCtx := sawCtx
	mu.Unlock()
	if !gotCtx || len(gotWA) != 65 {
		t.Fatalf("WA bounded burst got (%d IDs, ctx=%v), want 65 IDs and ctx=true (must exclude r2-066)", len(gotWA), gotCtx)
	}

	// 2. P2 #2: Google phone offline returns receipt_held=true in JSON response.
	phoneResponding := false
	tsGM := newTestServerWithOptions(t, APIOptions{
		GooglePhoneResponding: func() bool { return phoneResponding },
	})
	_ = tsGM.store.UpsertConversation(&db.Conversation{
		ConversationID: "gm-held-resp", SourcePlatform: "sms", UnreadCount: 1, LastMessageTS: 1000,
	})
	_ = tsGM.store.UpsertMessage(&db.Message{
		MessageID: "gm-held-m1", ConversationID: "gm-held-resp", TimestampMS: 1000, SourcePlatform: "sms",
	})
	rHeld, err := http.Post(tsGM.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"gm-held-resp"}`))
	if err != nil {
		t.Fatal(err)
	}
	var heldPayload map[string]any
	_ = json.NewDecoder(rHeld.Body).Decode(&heldPayload)
	rHeld.Body.Close()
	if rHeld.StatusCode != http.StatusOK || heldPayload["receipt_held"] != true {
		t.Fatalf("/api/mark-read held payload = (%d, %+v), want 200 with receipt_held=true", rHeld.StatusCode, heldPayload)
	}

	// 3. P2 #6 + P3 #3: v2Primary Signal ACI UUID syncs legacy E.164 thread, AND canceled client request context in POST /api/settings still pauses v2 outbox.
	now := time.Now()
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "r2_v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID: "signal-primary", BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertIdentity(sqlite.Identity{
		IdentityID: "peer-sig-aci", AccountID: "signal-primary", Kind: "phone",
		CanonicalValue: "+15557778888", RawValue: "+15557778888", DisplayName: "Peer",
		MetadataJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-sig-aci", AccountID: "signal-primary", RemoteConversationID: "signal:aci-uuid-1234",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 4000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.ReplaceConversationParticipants("v2-sig-aci", []sqlite.ConversationParticipant{{
		AccountID: "signal-primary", ConversationID: "v2-sig-aci", IdentityID: "peer-sig-aci",
		Role: sqlite.ParticipantRoleMember, IsActive: true,
	}}); err != nil {
		t.Fatal(err)
	}
	repo, err := sqlite.NewMessageRepository(v2Store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	inboxID, err := repo.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: "r2-sig-inbox", AccountID: "signal-primary", Generation: 0,
		DedupeKey: "r2-sig-inbox", Codec: "signal.live", CodecVersion: 1, Payload: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ProjectMessage(context.Background(), sqlite.MessageProjection{
		InboxID: inboxID,
		Message: sqlite.Message{
			MessageID: "v2-sig-m1", ConversationID: "v2-sig-aci", AccountID: "signal-primary",
			RemoteMessageID: "1700000004000", Direction: sqlite.MessageDirectionIncoming,
			Body: "hi", State: sqlite.MessageStateActive, OccurredAtMS: 4000,
		},
	}); err != nil {
		t.Fatal(err)
	}

	svc, err := messaging.NewMessageService(v2Store, readCapRegistry{}, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatal(err)
	}
	tsV2Opts := APIOptions{
		V2Primary: true,
		V2:        &V2Options{Service: svc, V2Store: v2Store, Registry: readCapRegistry{}},
	}
	tsV2 := newTestServerWithOptions(t, tsV2Opts)
	handler := APIHandlerWithOptions(tsV2.store, nil, zerolog.Nop(), nil, tsV2Opts)
	const legacySig = "signal:+15557778888"
	_ = tsV2.store.UpsertConversation(&db.Conversation{
		ConversationID: legacySig, SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 4000,
	})
	_ = tsV2.store.UpsertMessage(&db.Message{
		MessageID: "signal:1700000004000", SourceID: "1700000004000", ConversationID: legacySig,
		TimestampMS: 4000, SourcePlatform: "signal",
	})
	rSig, err := http.Post(tsV2.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-sig-aci"}`))
	if err != nil {
		t.Fatal(err)
	}
	rSig.Body.Close()
	if rSig.StatusCode != http.StatusOK {
		t.Fatalf("v2Primary Signal ACI /api/mark-read status = %d, want 200", rSig.StatusCode)
	}
	legacySigAfter, err := tsV2.store.GetConversation(legacySig)
	if err != nil || legacySigAfter.UnreadCount != 0 {
		t.Fatalf("legacy Signal alias UnreadCount = %+v, err=%v; want 0", legacySigAfter, err)
	}

	// Cancel HTTP request context right as body finishes reading -> PauseReadReceipts still runs via detached timeout ctx.
	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://127.0.0.1/api/settings", &cancelOnEOFBody{
		reader: strings.NewReader(`{"send_read_receipts":false}`),
		cancel: cancelReq,
	})
	req.Host = "127.0.0.1"
	req.Header.Set("Origin", "http://127.0.0.1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/settings(canceled post-EOF) status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	pendingAfterPause, _ := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-sig-aci", Limit: 10})
	if len(pendingAfterPause) != 0 {
		t.Fatalf("pending v2 receipts after post-EOF canceled pause = %d, want 0", len(pendingAfterPause))
	}
	genAfterPause, err := v2Store.GetReadReceiptPauseGeneration(context.Background())
	if err != nil || genAfterPause != 1 {
		t.Fatalf("pause_generation after post-EOF canceled pause = (%d, %v), want (1, nil)", genAfterPause, err)
	}
}

func TestRound3WebReadReceiptFixes(t *testing.T) {
	// 1. P1 #2: dispatchAtSeq downgrades under lock if pausedSeq advanced, and checkMore aborts on pause.
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const waConv = "whatsapp:15551110001@s.whatsapp.net"
	_ = store.UpsertConversation(&db.Conversation{
		ConversationID: waConv, SourcePlatform: "whatsapp", UnreadCount: 55, LastMessageTS: 55_000,
	})
	for i := 1; i <= 55; i++ {
		_ = store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("whatsapp:r3-%03d", i), SourceID: fmt.Sprintf("r3-%03d", i),
			ConversationID: waConv, SenderNumber: "+15551110001", TimestampMS: int64(1000 * i), SourcePlatform: "whatsapp",
		})
	}
	page1Started := make(chan struct{}, 1)
	releasePage1 := make(chan struct{})
	var pageCalls atomic.Int32
	var waIDs []string
	var waMu sync.Mutex
	dispatcher := newReadReceiptDispatcher(
		store,
		zerolog.Nop(),
		nil,
		nil,
		nil,
		func(_ string, messageIDs []string, _ string, _ time.Time) error {
			waMu.Lock()
			waIDs = append(waIDs, messageIDs...)
			waMu.Unlock()
			if pageCalls.Add(1) == 1 {
				select {
				case page1Started <- struct{}{}:
				default:
				}
				<-releasePage1
			}
			return nil
		},
		nil,
		nil,
		nil,
		nil,
		nil,
	)
	batch1, err := store.MarkConversationReadAndSelectReceiptBatch(waConv, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher.dispatchAtSeq(waConv, batch1, true, dispatcher.currentPausedSeq())
	<-page1Started
	dispatcher.suppressPending()
	close(releasePage1)
	waitUntil(t, func() bool {
		dispatcher.mu.Lock()
		defer dispatcher.mu.Unlock()
		return !dispatcher.inFlight[waConv]
	})
	if pageCalls.Load() != 1 {
		t.Fatalf("WhatsApp ReadReceipt calls across paused page1 = %d, want 1 (page 2 must not dispatch)", pageCalls.Load())
	}

	// Pre-claim pause seq mismatch downgrades dispatchAtSeq to local-only.
	const waRaceConv = "whatsapp:15551110002@s.whatsapp.net"
	_ = store.UpsertConversation(&db.Conversation{
		ConversationID: waRaceConv, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 2000,
	})
	_ = store.UpsertMessage(&db.Message{
		MessageID: "whatsapp:r3-race", SourceID: "r3-race", ConversationID: waRaceConv,
		SenderNumber: "+15551110002", TimestampMS: 2000, SourcePlatform: "whatsapp",
	})
	staleSeq := dispatcher.currentPausedSeq()
	raceBatch, err := store.MarkConversationReadAndSelectReceiptBatch(waRaceConv, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher.suppressPending()
	dispatcher.dispatchAtSeq(waRaceConv, raceBatch, true, staleSeq)
	waitUntil(t, func() bool {
		dispatcher.mu.Lock()
		defer dispatcher.mu.Unlock()
		return !dispatcher.inFlight[waRaceConv]
	})
	if pageCalls.Load() != 1 {
		t.Fatalf("stale dispatchAtSeq dispatched receipt unexpectedly (calls=%d, want 1)", pageCalls.Load())
	}
	if cur, curErr := store.GetReadReceiptCursor(waRaceConv); curErr != nil || cur == nil || cur.PendingSinceTS != 0 || cur.SuppressedRowID <= 0 {
		t.Fatalf("cursor after stale dispatchAtSeq = %+v, err=%v; want PendingSinceTS=0 and SuppressedRowID>0", cur, curErr)
	}

	// 2. P1 #3: Pending merge keeps local-only batch suppressed while allowing newer sendReceipt=true targets,
	//    and filterAlreadyAcked enforces cursor.SuppressedRowID.
	const sigMergeConv = "signal:+15551110003"
	_ = store.UpsertConversation(&db.Conversation{
		ConversationID: sigMergeConv, SourcePlatform: "signal", UnreadCount: 0, LastMessageTS: 2000,
	})
	inFlightGate := make(chan struct{})
	inFlightStarted := make(chan struct{}, 1)
	var sigMu sync.Mutex
	var sentRemoteIDs []string
	var sigCalls atomic.Int32
	sigDisp := newReadReceiptDispatcher(
		store,
		zerolog.Nop(),
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		func(_ context.Context, _ string, targets []signallive.ReadReceiptTarget) error {
			n := sigCalls.Load()
			if n == 0 {
				sigCalls.Add(1)
				select {
				case inFlightStarted <- struct{}{}:
				default:
				}
				<-inFlightGate
				return nil
			}
			sigMu.Lock()
			for _, tgt := range targets {
				sentRemoteIDs = append(sentRemoteIDs, tgt.RemoteID)
			}
			sigMu.Unlock()
			sigCalls.Add(1)
			return nil
		},
		nil,
		nil,
	)
	sigID1 := v2keys.SignalIncomingSourceID(sigMergeConv, "+15551110003", 1000)
	sigID2 := v2keys.SignalIncomingSourceID(sigMergeConv, "+15551110003", 2000)
	sigID3 := v2keys.SignalIncomingSourceID(sigMergeConv, "+15551110003", 3000)
	sigDisp.dispatch(sigMergeConv, &db.UnreadReceiptBatch{
		Conversation: &db.Conversation{ConversationID: sigMergeConv, SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 1000},
		Targets: []*db.Message{{
			MessageID: "signal:" + sigID1, SourceID: sigID1, ConversationID: sigMergeConv,
			SenderNumber: "+15551110003", TimestampMS: 1000, SourcePlatform: "signal",
		}},
		TargetRowIDs: map[string]int64{"signal:" + sigID1: 1},
		MaxTS:        1000, LatestCanonicalID: "signal:" + sigID1, SnapshotMaxRowID: 1,
	}, true)
	<-inFlightStarted
	sigDisp.dispatch(sigMergeConv, &db.UnreadReceiptBatch{
		Conversation: &db.Conversation{ConversationID: sigMergeConv, SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 2000},
		Targets: []*db.Message{{
			MessageID: "signal:" + sigID2, SourceID: sigID2, ConversationID: sigMergeConv,
			SenderNumber: "+15551110003", TimestampMS: 2000, SourcePlatform: "signal",
		}},
		TargetRowIDs: map[string]int64{"signal:" + sigID2: 2},
		MaxTS:        2000, LatestCanonicalID: "signal:" + sigID2, SnapshotMaxRowID: 2,
	}, false)
	sigDisp.dispatch(sigMergeConv, &db.UnreadReceiptBatch{
		Conversation: &db.Conversation{ConversationID: sigMergeConv, SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 3000},
		Targets: []*db.Message{
			{MessageID: "signal:" + sigID2, SourceID: sigID2, ConversationID: sigMergeConv, SenderNumber: "+15551110003", TimestampMS: 2000, SourcePlatform: "signal"},
			{MessageID: "signal:" + sigID3, SourceID: sigID3, ConversationID: sigMergeConv, SenderNumber: "+15551110003", TimestampMS: 3000, SourcePlatform: "signal"},
		},
		TargetRowIDs: map[string]int64{"signal:" + sigID2: 2, "signal:" + sigID3: 3},
		MaxTS:        3000, LatestCanonicalID: "signal:" + sigID3, SnapshotMaxRowID: 3,
	}, true)
	close(inFlightGate)
	waitUntil(t, func() bool { return sigCalls.Load() >= 2 })
	sigMu.Lock()
	gotSigIDs := append([]string(nil), sentRemoteIDs...)
	sigMu.Unlock()
	if !slices.Equal(gotSigIDs, []string{sigID3}) {
		t.Fatalf("merged pending Signal targets = %v, want [%s] (%s must stay suppressed)", gotSigIDs, sigID3, sigID2)
	}

	_ = store.UpsertReadReceiptCursor(db.ReadReceiptCursor{
		ConversationID: "supp-filter", LastMessageTS: 0, SuppressedRowID: 15,
	})
	filtered := sigDisp.filterAlreadyAcked("supp-filter", &db.UnreadReceiptBatch{
		Targets: []*db.Message{
			{MessageID: "m-10", TimestampMS: 5000},
			{MessageID: "m-20", TimestampMS: 6000},
		},
		TargetRowIDs:     map[string]int64{"m-10": 10, "m-20": 20},
		SnapshotMaxRowID: 20,
	}, 0)
	if len(filtered.Targets) != 1 || filtered.Targets[0].MessageID != "m-20" {
		t.Fatalf("filterAlreadyAcked(SuppressedRowID=15) = %+v, want [m-20]", filtered.Targets)
	}

	// 3. P2: onSendFailed emits EventTypeReadReceiptFailed SSE on transient transport failure.
	events := NewEventBroker()
	subID, subCh := events.Subscribe()
	defer events.Unsubscribe(subID)
	tsFailSSE := newTestServerWithOptions(t, APIOptions{
		Events: events,
		MarkSignalReadContext: func(context.Context, string, []signallive.ReadReceiptTarget) error {
			return errors.New("signal transient error")
		},
	})
	_ = tsFailSSE.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551110004", SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 4000,
	})
	failSigID := v2keys.SignalIncomingSourceID("signal:+15551110004", "+15551110004", 4000)
	_ = tsFailSSE.store.UpsertMessage(&db.Message{
		MessageID: "signal:" + failSigID, SourceID: failSigID, ConversationID: "signal:+15551110004",
		SenderNumber: "+15551110004", TimestampMS: 4000, SourcePlatform: "signal",
	})
	respFail, err := http.Post(tsFailSSE.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"signal:+15551110004"}`))
	if err != nil {
		t.Fatal(err)
	}
	respFail.Body.Close()
	sawFailEvent := false
	deadline := time.After(2 * time.Second)
	for !sawFailEvent {
		select {
		case evt := <-subCh:
			if evt.Type == EventTypeReadReceiptFailed && evt.ConversationID == "signal:+15551110004" {
				sawFailEvent = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventTypeReadReceiptFailed SSE event")
		}
	}

	// 4. P1 #7 + P2 + V2 fail-closed:
	//    - V2 group mark-read must NOT clear 1:1 DM unread count.
	//    - V2 Signal ACI resolves legacy E.164 thread via unified_contacts when peer phone isn't cached.
	//    - Broken pause_generation in V2Primary falls back to local-only mark-read (0 outbox items).
	//    - /api/settings(false) returns HTTP 500 if SuppressPendingReadReceipts fails.
	now := time.Now()
	v2Path := filepath.Join(t.TempDir(), "r3_v2.sqlite3")
	v2Store, err := sqlite.Open(v2Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	for _, acc := range []sqlite.Account{
		{AccountID: "whatsapp-primary", BridgeKey: "whatsmeow", DisplayName: "WhatsApp", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()},
		{AccountID: "signal-primary", BridgeKey: "signal_cli", DisplayName: "Signal", Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli()},
	} {
		_ = v2Store.UpsertAccount(acc)
	}
	if err := v2Store.UpsertIdentity(sqlite.Identity{
		IdentityID: "wa-peer", AccountID: "whatsapp-primary", Kind: "phone",
		CanonicalValue: "+15552223333", RawValue: "+15552223333", MetadataJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-wa-group", AccountID: "whatsapp-primary", RemoteConversationID: "whatsapp:grp-1@g.us",
		Kind: sqlite.ConversationKindGroup, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 2000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.ReplaceConversationParticipants("v2-wa-group", []sqlite.ConversationParticipant{{
		AccountID: "whatsapp-primary", ConversationID: "v2-wa-group", IdentityID: "wa-peer",
		Role: sqlite.ParticipantRoleMember, IsActive: true,
	}}); err != nil {
		t.Fatal(err)
	}
	// Cold Signal ACI thread (NO phone peer identity stored on v2 conversation).
	const coldACI = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	_ = v2Store.UpsertIdentity(sqlite.Identity{
		IdentityID: "sig-aci-peer", AccountID: "signal-primary", Kind: "signal_aci",
		CanonicalValue: coldACI, RawValue: coldACI, MetadataJSON: "{}",
		CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	_ = v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID: "v2-sig-cold-aci", AccountID: "signal-primary", RemoteConversationID: coldACI,
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		LastMessageAtMS: 3000, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	})
	_ = v2Store.ReplaceConversationParticipants("v2-sig-cold-aci", []sqlite.ConversationParticipant{{
		AccountID: "signal-primary", ConversationID: "v2-sig-cold-aci", IdentityID: "sig-aci-peer",
		Role: sqlite.ParticipantRoleMember, IsActive: true,
	}})
	repo, err := sqlite.NewMessageRepository(v2Store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	inboxID, err := repo.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: "r3-inbox", AccountID: "signal-primary", Generation: 0,
		DedupeKey: "r3-inbox", Codec: "signal.live", CodecVersion: 1, Payload: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = repo.ProjectMessage(context.Background(), sqlite.MessageProjection{
		InboxID: inboxID,
		Message: sqlite.Message{
			MessageID: "v2-cold-m1", ConversationID: "v2-sig-cold-aci", AccountID: "signal-primary",
			RemoteMessageID: "1700000005000", Direction: sqlite.MessageDirectionIncoming,
			Body: "cold aci", State: sqlite.MessageStateActive, OccurredAtMS: 5000,
		},
	})

	svc, err := messaging.NewMessageService(v2Store, readCapRegistry{}, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatal(err)
	}
	tsV2 := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{Service: svc, V2Store: v2Store, Registry: readCapRegistry{}},
	})
	const dmConv = "whatsapp:+15552223333"
	_ = tsV2.store.UpsertConversation(&db.Conversation{
		ConversationID: dmConv, SourcePlatform: "whatsapp", UnreadCount: 3, LastMessageTS: 1000,
	})
	rGrp, err := http.Post(tsV2.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-wa-group"}`))
	if err != nil {
		t.Fatal(err)
	}
	rGrp.Body.Close()
	if rGrp.StatusCode != http.StatusOK {
		t.Fatalf("group /api/mark-read status = %d, want 200", rGrp.StatusCode)
	}
	if dmAfter, dmErr := tsV2.store.GetConversation(dmConv); dmErr != nil || dmAfter.UnreadCount != 3 {
		t.Fatalf("1:1 DM UnreadCount after group mark-read = %+v, err=%v; want 3", dmAfter, dmErr)
	}

	const legacyColdSig = "signal:+15558889999"
	_ = tsV2.store.UpsertConversation(&db.Conversation{
		ConversationID: legacyColdSig, SourcePlatform: "signal", UnreadCount: 2, LastMessageTS: 5000,
	})
	_ = tsV2.store.UpsertUnifiedContact(&db.UnifiedContact{
		UnifiedID:   "uc-cold-sig",
		DisplayName: "Cold Signal",
		Identifiers: fmt.Sprintf(`[{"platform":"signal","value":%q},{"platform":"signal","value":"+15558889999"}]`, coldACI),
	})
	// Break read_receipt_state -> /api/mark-read still resolves unified alias AND fails closed to local-only!
	rawV2SQL, err := sql.Open("sqlite", v2Path)
	if err != nil {
		t.Fatal(err)
	}
	defer rawV2SQL.Close()
	if _, err := rawV2SQL.Exec(`ALTER TABLE read_receipt_state RENAME TO read_receipt_state_off`); err != nil {
		t.Fatal(err)
	}
	rCold, err := http.Post(tsV2.server.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-sig-cold-aci"}`))
	if err != nil {
		t.Fatal(err)
	}
	rCold.Body.Close()
	if rCold.StatusCode != http.StatusOK {
		t.Fatalf("cold Signal ACI /api/mark-read status = %d, want 200", rCold.StatusCode)
	}
	if pendingCold, _ := svc.ListPending(context.Background(), messaging.ListPendingQuery{ConversationID: "v2-sig-cold-aci", Limit: 10}); len(pendingCold) != 0 {
		t.Fatalf("pendingCold when pause_generation errored = %d, want 0 (fail-closed local-only)", len(pendingCold))
	}
	if sigAfter, sErr := tsV2.store.GetConversation(legacyColdSig); sErr != nil || sigAfter.UnreadCount != 0 {
		t.Fatalf("legacy Cold Signal UnreadCount = %+v, err=%v; want 0", sigAfter, sErr)
	}

	// /api/settings(false) fails HTTP 500 when v2 CancelPendingReadReceipts fails (table still broken above)
	// and leaves SendReadReceiptsEnabled true because persistence happens last.
	rPauseErr, err := http.Post(tsV2.server.URL+"/api/settings", "application/json", strings.NewReader(`{"send_read_receipts":false}`))
	if err != nil {
		t.Fatal(err)
	}
	rPauseErr.Body.Close()
	if rPauseErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("POST /api/settings(false) with broken v2 pause table = %d, want 500", rPauseErr.StatusCode)
	}
	if enabled, gErr := tsV2.store.SendReadReceiptsEnabled(); gErr != nil || !enabled {
		t.Fatalf("SendReadReceiptsEnabled after 500 pause = (%v, %v), want (true, nil)", enabled, gErr)
	}
	_, _ = rawV2SQL.Exec(`ALTER TABLE read_receipt_state_off RENAME TO read_receipt_state`)
}

func TestRound4WebReadReceiptFixes(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Now().UnixMilli()

	// 1. P2 #2, P2 #7, P3 #1 via HTTP API with file-backed legacy + v2 stores.
	legacyPath := filepath.Join(t.TempDir(), "legacy-r4.db")
	legacyStore, err := db.New(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacyStore.Close() })
	rawLegacy, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawLegacy.Close() })

	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-r4.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	for _, acc := range []sqlite.Account{
		{
			AccountID: "whatsapp-primary", BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			AccountID: "signal-primary", BridgeKey: "signal_cli", DisplayName: "Signal",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
	} {
		if err := v2Store.UpsertAccount(acc); err != nil {
			t.Fatal(err)
		}
	}
	if err := v2Store.UpsertDevice(sqlite.Device{
		DeviceID: v2keys.LocalInstallationDeviceID("signal-primary"), AccountID: "signal-primary",
		Kind: sqlite.DeviceKindLocalInstallation, State: sqlite.DeviceStateActive, IsCurrent: true,
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	for _, conv := range []sqlite.Conversation{
		{
			ConversationID: "v2-wa-r4", AccountID: "whatsapp-primary",
			RemoteConversationID: "whatsapp:15554440001@s.whatsapp.net",
			Kind:                 sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: "{}", LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: "v2-sig-p2-7", AccountID: "signal-primary",
			RemoteConversationID: "signal:+15557770001",
			Kind:                 sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: "{}", LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
		{
			ConversationID: "v2-sig-p3-1", AccountID: "signal-primary",
			RemoteConversationID: "signal:+15559990001",
			Kind:                 sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: "{}", LastMessageAtMS: nowMS, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		},
	} {
		if err := v2Store.UpsertConversation(conv); err != nil {
			t.Fatal(err)
		}
	}

	repo, err := sqlite.NewMessageRepository(v2Store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	project := func(id, accID, convID, remoteID string, occurredAt int64) {
		t.Helper()
		inboxID, iErr := repo.AppendInbox(ctx, sqlite.InboxRecord{
			InboxID: "in-" + id, AccountID: accID, DedupeKey: "in-" + id,
			Codec: "test", CodecVersion: 1, Payload: []byte("{}"),
		})
		if iErr != nil {
			t.Fatal(iErr)
		}
		if pErr := repo.ProjectMessage(ctx, sqlite.MessageProjection{
			InboxID: inboxID,
			Message: sqlite.Message{
				MessageID: id, ConversationID: convID, AccountID: accID, RemoteMessageID: remoteID,
				Direction: sqlite.MessageDirectionIncoming, Body: id, State: sqlite.MessageStateActive,
				OccurredAtMS: occurredAt,
			},
		}); pErr != nil {
			t.Fatal(pErr)
		}
	}
	project("v2-wa-m1", "whatsapp-primary", "v2-wa-r4", "wa-r4-1", nowMS-1000)
	// P2 #7: Insert newer live message FIRST, then older live message SECOND, then set clamped self-read cursor.
	project("v2-sig-newer", "signal-primary", "v2-sig-p2-7", "sig-newer", nowMS)
	project("v2-sig-older", "signal-primary", "v2-sig-p2-7", "sig-older", nowMS-60_000)
	p27Rows, err := repo.GetMessageRowIDs(ctx, []string{"v2-sig-newer"})
	if err != nil || p27Rows["v2-sig-newer"] <= 0 {
		t.Fatalf("GetMessageRowIDs(v2-sig-newer) = (%+v, %v)", p27Rows, err)
	}
	olderSelfReadID := "v2-sig-older"
	if err := v2Store.UpsertReadCursor(sqlite.ReadCursor{
		AccountID:         "signal-primary",
		DeviceID:          v2keys.LocalInstallationDeviceID("signal-primary"),
		ConversationID:    "v2-sig-p2-7",
		LastReadMessageID: &olderSelfReadID,
		LastReadAtMS:      nowMS - 60_000,
		LastReadRowID:     p27Rows["v2-sig-newer"] - 1,
		UpdatedAtMS:       nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	project("v2-sig-p3-m1", "signal-primary", "v2-sig-p3-1", "sig-p3-1", nowMS)

	reg := testReadRegistry{caps: map[string]bridge.CapabilitySet{
		"whatsapp-primary": {ReadReceipts: true},
		"signal-primary":   {ReadReceipts: true},
	}}
	svc, err := messaging.NewMessageService(v2Store, reg, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(APIHandlerWithOptions(legacyStore, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store, Service: svc, Registry: reg},
	}))
	t.Cleanup(srv.Close)

	// Enqueue v2 read receipt on v2-wa-r4, then break legacy read_receipt_cursors before /api/settings(false).
	if r, rErr := http.Post(srv.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-wa-r4"}`)); rErr != nil {
		t.Fatal(rErr)
	} else {
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/mark-read(v2-wa-r4) = %d", r.StatusCode)
		}
	}
	if _, err := rawLegacy.Exec(`ALTER TABLE read_receipt_cursors RENAME TO read_receipt_cursors_off`); err != nil {
		t.Fatal(err)
	}
	rPauseFail, err := http.Post(srv.URL+"/api/settings", "application/json", strings.NewReader(`{"send_read_receipts":false}`))
	if err != nil {
		t.Fatal(err)
	}
	rPauseFail.Body.Close()
	if rPauseFail.StatusCode != http.StatusInternalServerError {
		t.Fatalf("POST /api/settings(false) with broken legacy cursors = %d, want 500", rPauseFail.StatusCode)
	}
	if gen, gErr := v2Store.GetReadReceiptPauseGeneration(ctx); gErr != nil || gen != 1 {
		t.Fatalf("v2 pause_generation after failed legacy suppress = (%d, %v), want (1, nil)", gen, gErr)
	}
	if pending, pErr := svc.ListPending(ctx, messaging.ListPendingQuery{ConversationID: "v2-wa-r4", Limit: 10}); pErr != nil || len(pending) != 0 {
		t.Fatalf("pending v2 receipts after pause = (%+v, %v), want empty", pending, pErr)
	}
	if enabled, eErr := legacyStore.SendReadReceiptsEnabled(); eErr != nil || !enabled {
		t.Fatalf("legacy SendReadReceiptsEnabled after 500 suppress = (%v, %v), want (true, nil)", enabled, eErr)
	}
	if _, err := rawLegacy.Exec(`ALTER TABLE read_receipt_cursors_off RENAME TO read_receipt_cursors`); err != nil {
		t.Fatal(err)
	}

	// Verify P2 #7: marking v2-sig-p2-7 read still enqueues v2-sig-newer because self-read was clamped.
	if r, rErr := http.Post(srv.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-sig-p2-7"}`)); rErr != nil {
		t.Fatal(rErr)
	} else {
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/mark-read(v2-sig-p2-7) = %d", r.StatusCode)
		}
	}
	pendingP27, err := svc.ListPending(ctx, messaging.ListPendingQuery{ConversationID: "v2-sig-p2-7", Limit: 10})
	if err != nil || len(pendingP27) != 1 {
		t.Fatalf("pending v2-sig-p2-7 after self-read of older msg = (%+v, %v), want 1 read item", pendingP27, err)
	}

	// Verify P3 #1: non-Signal unified_contacts identifier does not clear unrelated Signal legacy conversation.
	const otherSignalConv = "signal:+15559990002"
	if err := legacyStore.UpsertConversation(&db.Conversation{
		ConversationID: otherSignalConv, SourcePlatform: "signal", UnreadCount: 3, LastMessageTS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacyStore.UpsertUnifiedContact(&db.UnifiedContact{
		UnifiedID:   "uc-sig-sms-only",
		DisplayName: "Mixed Contact",
		Identifiers: `[{"platform":"signal","value":"+15559990001"},{"platform":"sms","value":"+15559990002"}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if r, rErr := http.Post(srv.URL+"/api/mark-read", "application/json", strings.NewReader(`{"conversation_id":"v2-sig-p3-1"}`)); rErr != nil {
		t.Fatal(rErr)
	} else {
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/mark-read(v2-sig-p3-1) = %d", r.StatusCode)
		}
	}
	otherAfter, err := legacyStore.GetConversation(otherSignalConv)
	if err != nil {
		t.Fatal(err)
	}
	if otherAfter.UnreadCount != 3 {
		t.Fatalf("unrelated legacy Signal conversation UnreadCount = %d, want 3", otherAfter.UnreadCount)
	}

	// 2. P2 #4: completeAndPopNext passes suppressedMaxRowID into checkMore & filterAlreadyAcked.
	dispStore, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dispStore.Close() })
	const waPageConv = "whatsapp:15558880001@s.whatsapp.net"
	if err := dispStore.UpsertConversation(&db.Conversation{
		ConversationID: waPageConv, SourcePlatform: "whatsapp", UnreadCount: 55, LastMessageTS: 55_000,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 55; i++ {
		if err := dispStore.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("whatsapp:p24-%03d", i), SourceID: fmt.Sprintf("p24-%03d", i),
			ConversationID: waPageConv, SenderNumber: "+15558880001", TimestampMS: int64(1000 * i), SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}
	}
	page1Started := make(chan struct{}, 1)
	releasePage1 := make(chan struct{})
	var waMu sync.Mutex
	var waSent []string
	var pageCalls atomic.Int32
	disp := newReadReceiptDispatcher(
		dispStore, zerolog.Nop(), nil, nil, nil,
		func(_ string, messageIDs []string, _ string, _ time.Time) error {
			waMu.Lock()
			waSent = append(waSent, messageIDs...)
			waMu.Unlock()
			if pageCalls.Add(1) == 1 {
				select {
				case page1Started <- struct{}{}:
				default:
				}
				<-releasePage1
			}
			return nil
		},
		nil, nil, nil, nil, nil,
	)

	all55, err := dispStore.SelectUnreadReceiptBatch(waPageConv, 55)
	if err != nil || len(all55.Targets) != 55 {
		t.Fatalf("SelectUnreadReceiptBatch(55) = (%d, %v)", len(all55.Targets), err)
	}
	page1Batch, err := dispStore.SelectUnreadReceiptBatch(waPageConv, 50)
	if err != nil || len(page1Batch.Targets) != 50 || !page1Batch.HasMore {
		t.Fatalf("page1Batch = (%d, hasMore=%v, err=%v)", len(page1Batch.Targets), page1Batch.HasMore, err)
	}

	disp.dispatch(waPageConv, page1Batch, true)
	<-page1Started

	// Queue local-only suppression through message 53, followed by sendReceipt=true for 54..55.
	row53 := all55.TargetRowIDs["whatsapp:p24-053"]
	batch51_53 := &db.UnreadReceiptBatch{
		Conversation: all55.Conversation,
		Targets:      all55.Targets[50:53],
		TargetRowIDs: map[string]int64{
			"whatsapp:p24-051": all55.TargetRowIDs["whatsapp:p24-051"],
			"whatsapp:p24-052": all55.TargetRowIDs["whatsapp:p24-052"],
			"whatsapp:p24-053": row53,
		},
		MaxTS:               53_000,
		LatestCanonicalID:   "whatsapp:p24-053",
		LastTargetRowID:     row53,
		BackdatedFloorRowID: row53,
		SnapshotMaxRowID:    row53,
	}
	batch54_55 := &db.UnreadReceiptBatch{
		Conversation: all55.Conversation,
		Targets:      all55.Targets[53:55],
		TargetRowIDs: map[string]int64{
			"whatsapp:p24-054": all55.TargetRowIDs["whatsapp:p24-054"],
			"whatsapp:p24-055": all55.TargetRowIDs["whatsapp:p24-055"],
		},
		MaxTS:               55_000,
		LatestCanonicalID:   "whatsapp:p24-055",
		LastTargetRowID:     all55.TargetRowIDs["whatsapp:p24-055"],
		BackdatedFloorRowID: all55.TargetRowIDs["whatsapp:p24-055"],
		SnapshotMaxRowID:    all55.SnapshotMaxRowID,
	}
	disp.dispatch(waPageConv, batch51_53, false)
	disp.dispatch(waPageConv, batch54_55, true)
	close(releasePage1)

	waitUntil(t, func() bool {
		disp.mu.Lock()
		defer disp.mu.Unlock()
		return !disp.inFlight[waPageConv]
	})
	waMu.Lock()
	sentCopy := slices.Clone(waSent)
	waMu.Unlock()
	for _, forbidden := range []string{"p24-051", "p24-052", "p24-053"} {
		if slices.Contains(sentCopy, forbidden) {
			t.Fatalf("suppressed message %s leaked onto page 2 receipt: sent=%v", forbidden, sentCopy)
		}
	}
	for _, want := range []string{"p24-054", "p24-055"} {
		if !slices.Contains(sentCopy, want) {
			t.Fatalf("unsuppressed message %s missing from page 2 receipt: sent=%v", want, sentCopy)
		}
	}
}

type readCapRegistry struct{}

func (readCapRegistry) Snapshot(string) (bridge.Snapshot, bool) { return bridge.Snapshot{}, false }
func (readCapRegistry) Acquire(context.Context, string, bridge.Capability) (*bridge.DispatchLease, error) {
	return nil, bridge.ErrCapabilityUnavailable
}
func (readCapRegistry) Capabilities(string) bridge.CapabilitySet {
	return bridge.CapabilitySet{ReadReceipts: true}
}

func TestRound5WebReadReceiptFixes(t *testing.T) {
	// 1. P2 #2: cloneUnreadBatch preserves BackdatedFloorRowID so async dispatch persists it cleanly.
	orig := &db.UnreadReceiptBatch{
		Conversation: &db.Conversation{
			ConversationID: "whatsapp:15550001111@s.whatsapp.net",
			SourcePlatform: "whatsapp",
		},
		Targets: []*db.Message{{
			MessageID:      "whatsapp:r5-target",
			SourceID:       "r5-target",
			ConversationID: "whatsapp:15550001111@s.whatsapp.net",
			SenderNumber:   "+15550001111",
			TimestampMS:    20_000,
			SourcePlatform: "whatsapp",
		}},
		TargetRowIDs:        map[string]int64{"whatsapp:r5-target": 2048},
		MaxTS:               20_000,
		LatestCanonicalID:   "whatsapp:r5-target",
		LastTargetRowID:     2048,
		BackdatedFloorRowID: 4096,
		SnapshotMaxRowID:    4096,
		HasMore:             true,
	}
	cloned := cloneUnreadBatch(orig)
	if cloned == nil || cloned.BackdatedFloorRowID != orig.BackdatedFloorRowID ||
		cloned.LastTargetRowID != orig.LastTargetRowID || cloned.SnapshotMaxRowID != orig.SnapshotMaxRowID ||
		cloned.MaxTS != orig.MaxTS || cloned.LatestCanonicalID != orig.LatestCanonicalID ||
		!cloned.HasMore || cloned.TargetRowIDs["whatsapp:r5-target"] != 2048 {
		t.Fatalf("cloneUnreadBatch() = %+v, want exact field copy of %+v", cloned, orig)
	}
	orig.TargetRowIDs["whatsapp:r5-target"] = 9999
	if cloned.TargetRowIDs["whatsapp:r5-target"] != 2048 {
		t.Fatalf("cloneUnreadBatch() aliased TargetRowIDs: got %d, want 2048", cloned.TargetRowIDs["whatsapp:r5-target"])
	}
	mergedSmallerTS := mergeUnreadBatches(
		&db.UnreadReceiptBatch{
			Conversation:        &db.Conversation{ConversationID: orig.Conversation.ConversationID, SourcePlatform: "whatsapp"},
			Targets:             orig.Targets,
			TargetRowIDs:        map[string]int64{"whatsapp:r5-target": 2048},
			MaxTS:               20_000,
			LatestCanonicalID:   "whatsapp:r5-target",
			LastTargetRowID:     2048,
			BackdatedFloorRowID: 2048,
			SnapshotMaxRowID:    2048,
		},
		&db.UnreadReceiptBatch{
			Conversation:        &db.Conversation{ConversationID: orig.Conversation.ConversationID, SourcePlatform: "whatsapp"},
			Targets:             orig.Targets,
			TargetRowIDs:        map[string]int64{"whatsapp:r5-target-2": 3000},
			MaxTS:               19_000,
			LatestCanonicalID:   "whatsapp:r5-target-2",
			LastTargetRowID:     3000,
			BackdatedFloorRowID: 4096,
			SnapshotMaxRowID:    4096,
		},
	)
	if mergedSmallerTS.BackdatedFloorRowID != 2048 {
		t.Fatalf("mergeUnreadBatches(smaller MaxTS).BackdatedFloorRowID = %d, want 2048", mergedSmallerTS.BackdatedFloorRowID)
	}
	mergedLargerFloor := mergeUnreadBatches(
		&db.UnreadReceiptBatch{
			Conversation:        &db.Conversation{ConversationID: orig.Conversation.ConversationID, SourcePlatform: "whatsapp"},
			Targets:             orig.Targets,
			TargetRowIDs:        map[string]int64{"whatsapp:r5-target": 2048},
			MaxTS:               20_000,
			LatestCanonicalID:   "whatsapp:r5-target",
			LastTargetRowID:     2048,
			BackdatedFloorRowID: 2048,
			SnapshotMaxRowID:    2048,
		},
		&db.UnreadReceiptBatch{
			Conversation:        &db.Conversation{ConversationID: orig.Conversation.ConversationID, SourcePlatform: "whatsapp"},
			Targets:             orig.Targets,
			TargetRowIDs:        map[string]int64{"whatsapp:r5-target-2": 3000},
			MaxTS:               20_000,
			LatestCanonicalID:   "whatsapp:r5-target-2",
			LastTargetRowID:     3000,
			BackdatedFloorRowID: 4096,
			SnapshotMaxRowID:    4096,
		},
	)
	if mergedLargerFloor.BackdatedFloorRowID != 4096 {
		t.Fatalf("mergeUnreadBatches().BackdatedFloorRowID = %d, want 4096", mergedLargerFloor.BackdatedFloorRowID)
	}

	dispStore, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dispStore.Close() })
	const backdatedConv = "whatsapp:15557778888@s.whatsapp.net"
	if err := dispStore.UpsertConversation(&db.Conversation{
		ConversationID: backdatedConv, SourcePlatform: "whatsapp", UnreadCount: 2, LastMessageTS: 20_000,
	}); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []*db.Message{
		{MessageID: "whatsapp:r5-bd-anchor", SourceID: "r5-bd-anchor", ConversationID: backdatedConv, SenderNumber: "+15557778888", TimestampMS: 20_000, SourcePlatform: "whatsapp"},
		{MessageID: "whatsapp:r5-bd-old", SourceID: "r5-bd-old", ConversationID: backdatedConv, SenderNumber: "+15557778888", TimestampMS: 10_000, SourcePlatform: "whatsapp"},
	} {
		if err := dispStore.UpsertMessage(msg); err != nil {
			t.Fatal(err)
		}
	}
	batchBD, err := dispStore.SelectUnreadReceiptBatch(backdatedConv, 50)
	if err != nil || len(batchBD.Targets) != 2 {
		t.Fatalf("SelectUnreadReceiptBatch(backdatedConv) = (%+v, %v)", batchBD, err)
	}
	// Simulate dispatching only an older-timestamp subset whose BackdatedFloorRowID exceeds LastTargetRowID.
	anchorRow := batchBD.TargetRowIDs["whatsapp:r5-bd-anchor"]
	oldRow := batchBD.TargetRowIDs["whatsapp:r5-bd-old"]
	if oldRow <= anchorRow {
		t.Fatalf("expected oldRow (%d) > anchorRow (%d)", oldRow, anchorRow)
	}
	subBatch := &db.UnreadReceiptBatch{
		Conversation:        batchBD.Conversation,
		Targets:             []*db.Message{batchBD.Targets[1]},
		TargetRowIDs:        map[string]int64{"whatsapp:r5-bd-anchor": anchorRow},
		MaxTS:               20_000,
		LatestCanonicalID:   "whatsapp:r5-bd-anchor",
		LastTargetRowID:     anchorRow,
		BackdatedFloorRowID: oldRow,
		SnapshotMaxRowID:    oldRow,
	}
	dispBD := newReadReceiptDispatcher(
		dispStore, zerolog.Nop(), nil, nil, nil,
		func(_ string, _ []string, _ string, _ time.Time) error { return nil },
		nil, nil, nil, nil, nil,
	)
	dispBD.dispatch(backdatedConv, subBatch, true)
	waitUntil(t, func() bool {
		cur, cErr := dispStore.GetReadReceiptCursor(backdatedConv)
		return cErr == nil && cur != nil && cur.LastMessageRowID == anchorRow
	})
	curBD, err := dispStore.GetReadReceiptCursor(backdatedConv)
	if err != nil || curBD == nil || curBD.BackdatedFloorRowID != oldRow {
		t.Fatalf("cursor after cloned async dispatch = (%+v, %v), want BackdatedFloorRowID=%d", curBD, err, oldRow)
	}
	afterBD, err := dispStore.SelectUnreadReceiptBatch(backdatedConv, 50)
	if err != nil || len(afterBD.Targets) != 0 {
		t.Fatalf("SelectUnreadReceiptBatch(after BackdatedFloorRowID) = (%+v, %v), want 0 targets", afterBD, err)
	}

	// 2. P2 #1 & P3 #1: POST /api/settings(false) acquires exclusive settingsMu, cancels/suppresses queued work, and unlocks cleanly.
	dispLock := newReadReceiptDispatcher(dispStore, zerolog.Nop(), nil, nil, nil, nil, nil, nil, nil, nil, nil)
	dispLock.rlockSettings()
	lockedCh := make(chan struct{})
	go func() {
		dispLock.lockSettings()
		close(lockedCh)
		dispLock.unlockSettings()
	}()
	select {
	case <-lockedCh:
		t.Fatal("lockSettings acquired while rlockSettings was held")
	case <-time.After(25 * time.Millisecond):
	}
	dispLock.runlockSettings()
	select {
	case <-lockedCh:
	case <-time.After(time.Second):
		t.Fatal("lockSettings blocked after runlockSettings")
	}

	legacyStore, err := db.New(filepath.Join(t.TempDir(), "legacy-r5-settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacyStore.Close() })
	const wa1, wa3 = "whatsapp:15551110001@s.whatsapp.net", "whatsapp:15551110003@s.whatsapp.net"
	for i, cid := range []string{wa1, wa3} {
		_ = legacyStore.UpsertConversation(&db.Conversation{
			ConversationID: cid, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 1000 + int64(i),
		})
		_ = legacyStore.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("whatsapp:r5-%d", i+1), SourceID: fmt.Sprintf("r5-%d", i+1),
			ConversationID: cid, SenderNumber: fmt.Sprintf("+1555111000%d", i+1),
			TimestampMS: 1000 + int64(i), SourcePlatform: "whatsapp",
		})
	}
	started1 := make(chan struct{}, 1)
	release1 := make(chan struct{})
	finished1 := make(chan struct{}, 1)
	var waSentMu sync.Mutex
	var waSentIDs []string
	srv := httptest.NewServer(APIHandlerWithOptions(legacyStore, nil, zerolog.Nop(), nil, APIOptions{
		MarkWhatsAppRead: func(convID string, msgIDs []string, _ string, _ time.Time) error {
			waSentMu.Lock()
			waSentIDs = append(waSentIDs, msgIDs...)
			waSentMu.Unlock()
			if convID == wa1 && slices.Contains(msgIDs, "r5-1") {
				select {
				case started1 <- struct{}{}:
				default:
				}
				<-release1
				select {
				case finished1 <- struct{}{}:
				default:
				}
			}
			return nil
		},
	}))
	t.Cleanup(srv.Close)

	postJSON := func(path, payload string) int {
		t.Helper()
		resp, postErr := http.Post(srv.URL+path, "application/json", strings.NewReader(payload))
		if postErr != nil {
			t.Fatal(postErr)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := postJSON("/api/mark-read", `{"conversation_id":"`+wa1+`"}`); code != http.StatusOK {
		t.Fatalf("POST /api/mark-read(wa1) = %d", code)
	}
	<-started1
	// Enqueue a follow-up message on wa1 behind the active worker before disabling read receipts.
	_ = legacyStore.UpsertMessage(&db.Message{
		MessageID: "whatsapp:r5-1b", SourceID: "r5-1b",
		ConversationID: wa1, SenderNumber: "+15551110001",
		TimestampMS: 2000, SourcePlatform: "whatsapp",
	})
	_ = legacyStore.UpsertConversation(&db.Conversation{
		ConversationID: wa1, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 2000,
	})
	if code := postJSON("/api/mark-read", `{"conversation_id":"`+wa1+`"}`); code != http.StatusOK {
		t.Fatalf("POST /api/mark-read(wa1 follow-up) = %d", code)
	}
	if code := postJSON("/api/settings", `{"send_read_receipts":false}`); code != http.StatusOK {
		t.Fatalf("POST /api/settings(false) = %d", code)
	}
	close(release1)
	<-finished1
	if code := postJSON("/api/mark-read", `{"conversation_id":"`+wa3+`"}`); code != http.StatusOK {
		t.Fatalf("POST /api/mark-read(wa3) = %d", code)
	}
	time.Sleep(40 * time.Millisecond)
	waSentMu.Lock()
	gotIDs := slices.Clone(waSentIDs)
	waSentMu.Unlock()
	if !slices.Equal(gotIDs, []string{"r5-1"}) {
		t.Fatalf("WhatsApp read receipts dispatched after settings(false) = %v, want only [r5-1]", gotIDs)
	}
}

func TestMergeUnreadBatchesKeepsOlderMaxTSFloorWhenNewerBatchHasSmallerMaxTS(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "merge-floor.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const convID = "signal:+15557770001"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID, SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}
	// Cursor at TS=1000.
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:m-anchor", SourceID: "1000", ConversationID: convID,
		SenderNumber: "+15557770001", TimestampMS: 1000, SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReadReceiptCursor(db.ReadReceiptCursor{
		ConversationID: convID, LastMessageTS: 1000, LastMessageID: "signal:m-anchor",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate 55 unread rows up to TS=2000, then late X at TS=1500 and Y at TS=900.
	for i := 0; i < 55; i++ {
		ts := int64(1100 + i)
		if i >= 50 {
			ts = int64(1600 + (i-50)*100)
		}
		id := fmt.Sprintf("signal:m-%02d", i)
		if err := store.UpsertMessage(&db.Message{
			MessageID: id, SourceID: fmt.Sprintf("src-%02d", i), ConversationID: convID,
			SenderNumber: "+15557770001", TimestampMS: ts, SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
	}

	prevBatch, err := store.SelectUnreadReceiptBatch(convID, 60)
	if err != nil {
		t.Fatal(err)
	}
	if prevBatch.MaxTS != 2000 || prevBatch.HasMore {
		t.Fatalf("unexpected prevBatch: MaxTS=%d HasMore=%v, want MaxTS=2000 HasMore=false", prevBatch.MaxTS, prevBatch.HasMore)
	}

	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:m-X", SourceID: "src-X", ConversationID: convID,
		SenderNumber: "+15557770001", TimestampMS: 1500, SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: "signal:m-Y", SourceID: "src-Y", ConversationID: convID,
		SenderNumber: "+15557770001", TimestampMS: 900, SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	nextBatch, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if !nextBatch.HasMore || nextBatch.MaxTS >= prevBatch.MaxTS {
		t.Fatalf("unexpected nextBatch: HasMore=%v MaxTS=%d (want HasMore=true, MaxTS < %d)", nextBatch.HasMore, nextBatch.MaxTS, prevBatch.MaxTS)
	}
	if nextBatch.BackdatedFloorRowID <= prevBatch.BackdatedFloorRowID {
		t.Fatalf("expected nextBatch.BackdatedFloorRowID (%d) > prev (%d)", nextBatch.BackdatedFloorRowID, prevBatch.BackdatedFloorRowID)
	}

	merged := mergeUnreadBatches(prevBatch, nextBatch)
	if merged.MaxTS != prevBatch.MaxTS {
		t.Fatalf("merged.MaxTS = %d, want %d", merged.MaxTS, prevBatch.MaxTS)
	}
	if merged.BackdatedFloorRowID != prevBatch.BackdatedFloorRowID {
		t.Fatalf("merged.BackdatedFloorRowID = %d, want %d (must not take newer floor from smaller MaxTS)", merged.BackdatedFloorRowID, prevBatch.BackdatedFloorRowID)
	}

	d := &readReceiptDispatcher{store: store}
	if !d.advanceCursor(convID, merged, false) {
		t.Fatal("advanceCursor(merged, false) returned false")
	}

	afterBatch, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	foundX := false
	for _, msg := range afterBatch.Targets {
		if msg != nil && msg.MessageID == "signal:m-X" {
			foundX = true
			break
		}
	}
	if !foundX {
		t.Fatalf("delayed message signal:m-X was skipped after merged commit; got %d targets", len(afterBatch.Targets))
	}

	// Reversed queue order (tab 2 with smaller MaxTS and higher floor queues first,
	// stalled tab 1 with higher MaxTS and lower floor queues second) must still take
	// the floor from the batch supplying MaxTS so X is not skipped.
	mergedReversed := mergeUnreadBatches(nextBatch, prevBatch)
	if mergedReversed.MaxTS != prevBatch.MaxTS {
		t.Fatalf("mergedReversed.MaxTS = %d, want %d", mergedReversed.MaxTS, prevBatch.MaxTS)
	}
	if mergedReversed.BackdatedFloorRowID != prevBatch.BackdatedFloorRowID {
		t.Fatalf("mergedReversed.BackdatedFloorRowID = %d, want %d (must take floor from batch supplying MaxTS)", mergedReversed.BackdatedFloorRowID, prevBatch.BackdatedFloorRowID)
	}

	// When nextBatch has equal or larger MaxTS, taking the floor from the batch supplying MaxTS is preserved.
	wantEqualFloor := prevBatch.BackdatedFloorRowID + 10
	equalTS := &db.UnreadReceiptBatch{MaxTS: 2000, BackdatedFloorRowID: wantEqualFloor}
	if got := mergeUnreadBatches(prevBatch, equalTS); got.BackdatedFloorRowID != wantEqualFloor {
		t.Fatalf("equal MaxTS floor = %d, want %d", got.BackdatedFloorRowID, wantEqualFloor)
	}
	wantHigherFloor := prevBatch.BackdatedFloorRowID + 20
	higherTS := &db.UnreadReceiptBatch{MaxTS: 2100, BackdatedFloorRowID: wantHigherFloor}
	if got := mergeUnreadBatches(prevBatch, higherTS); got.BackdatedFloorRowID != wantHigherFloor {
		t.Fatalf("higher MaxTS floor = %d, want %d", got.BackdatedFloorRowID, wantHigherFloor)
	}
	// When higherTS has a smaller BackdatedFloorRowID than prevBatch, higherTS still supplies the floor.
	lowerFloorAtHigherTS := prevBatch.BackdatedFloorRowID - 1
	higherTSLowerFloor := &db.UnreadReceiptBatch{MaxTS: 2100, BackdatedFloorRowID: lowerFloorAtHigherTS}
	if got := mergeUnreadBatches(prevBatch, higherTSLowerFloor); got.BackdatedFloorRowID != lowerFloorAtHigherTS {
		t.Fatalf("higher MaxTS with lower floor = %d, want %d", got.BackdatedFloorRowID, lowerFloorAtHigherTS)
	}
}

func TestLatestGoogleReadTargetSelectsNewestByTimestampThenSequence(t *testing.T) {
	t.Parallel()

	targets := []*db.Message{
		{MessageID: "msg-a", TimestampMS: 1100},
		{MessageID: "msg-f", TimestampMS: 2000},
		{MessageID: "msg-x", TimestampMS: 1050},
	}
	rowIDs := map[string]int64{
		"msg-a": 1024,
		"msg-f": 2048,
		"msg-x": 3072, // delayed older timestamp stored last with highest sequence
	}
	if got := latestGoogleReadTarget(targets, rowIDs, ""); got != "msg-f" {
		t.Fatalf("latestGoogleReadTarget(delayed X after F) = %q, want msg-f", got)
	}

	// Tie on TimestampMS picks higher sequence rather than slice order.
	tiedTargets := []*db.Message{
		{MessageID: "msg-high-seq", TimestampMS: 2000},
		{MessageID: "msg-low-seq", TimestampMS: 2000},
	}
	tiedRows := map[string]int64{
		"msg-high-seq": 4096,
		"msg-low-seq":  1024,
	}
	if got := latestGoogleReadTarget(tiedTargets, tiedRows, ""); got != "msg-high-seq" {
		t.Fatalf("latestGoogleReadTarget(tied ts) = %q, want msg-high-seq", got)
	}

	// Verify mergeUnreadBatches + prepareAction picks msg-f (2000), not delayed msg-x (1050).
	batch1 := &db.UnreadReceiptBatch{
		Conversation: &db.Conversation{ConversationID: "google-conv", SourcePlatform: "sms"},
		Targets: []*db.Message{
			{MessageID: "msg-a", TimestampMS: 1100},
			{MessageID: "msg-f", TimestampMS: 2000},
		},
		TargetRowIDs: map[string]int64{"msg-a": 1024, "msg-f": 2048},
		MaxTS:        2000,
	}
	batch2 := &db.UnreadReceiptBatch{
		Conversation: &db.Conversation{ConversationID: "google-conv", SourcePlatform: "sms"},
		Targets: []*db.Message{
			{MessageID: "msg-x", TimestampMS: 1050},
		},
		TargetRowIDs: map[string]int64{"msg-x": 3072},
		MaxTS:        1050,
	}
	merged := mergeUnreadBatches(batch1, batch2)
	d := &readReceiptDispatcher{}
	action := d.prepareAction("google-conv", merged, true)
	if action.kind != readActionAsync || action.platform != "google" || action.googleMsgID != "msg-f" {
		t.Fatalf("prepareAction(merged) = %+v, want googleMsgID=msg-f", action)
	}
}
