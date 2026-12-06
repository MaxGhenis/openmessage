package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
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
	if err != nil || cursor != nil {
		t.Fatalf("cursor after transport failure = %+v, err=%v; want nil", cursor, err)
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
