package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestTypingSettingsAndOutboundTypingEndpoint(t *testing.T) {
	type typingCall struct {
		platform string
		convID   string
		typing   bool
	}
	var calls []typingCall

	ts := newTestServerWithOptions(t, APIOptions{
		SendTyping: func(_ context.Context, platform, conversationID string, typing bool) error {
			calls = append(calls, typingCall{
				platform: platform,
				convID:   conversationID,
				typing:   typing,
			})
			return nil
		},
	})

	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "whatsapp:15551234567@s.whatsapp.net",
		Name:           "Alice",
		SourcePlatform: "whatsapp",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	// Status defaults send_typing_indicators to true.
	resp, err := http.Get(ts.server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if enabled, ok := status["send_typing_indicators"].(bool); !ok || !enabled {
		t.Fatalf("status send_typing_indicators = %v (%T), want true", status["send_typing_indicators"], status["send_typing_indicators"])
	}

	// GET /api/settings returns true initially.
	resp, err = http.Get(ts.server.URL + "/api/settings")
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]bool
	if err := json.NewDecoder(resp.Body).Decode(&settings); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if !settings["send_typing_indicators"] {
		t.Fatalf("GET /api/settings = %+v, want send_typing_indicators=true", settings)
	}

	// Outbound POST /api/typing dispatches when enabled.
	resp, err = http.Post(
		ts.server.URL+"/api/typing",
		"application/json",
		bytes.NewBufferString(`{"conversation_id":"whatsapp:15551234567@s.whatsapp.net","typing":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/typing status = %d, want 200", resp.StatusCode)
	}
	if len(calls) != 1 || calls[0] != (typingCall{"whatsapp", "whatsapp:15551234567@s.whatsapp.net", true}) {
		t.Fatalf("typing calls = %+v, want whatsapp composing call", calls)
	}

	// Disable send_typing_indicators via POST /api/settings: server sends clearing stop
	// for active whatsapp indicator, and subsequent /api/typing skips dispatch as disabled.
	resp, err = http.Post(
		ts.server.URL+"/api/settings",
		"application/json",
		bytes.NewBufferString(`{"send_typing_indicators":false}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	settings = nil
	if err := json.NewDecoder(resp.Body).Decode(&settings); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if settings["send_typing_indicators"] {
		t.Fatalf("POST /api/settings = %+v, want false", settings)
	}
	if len(calls) != 2 || calls[1] != (typingCall{"whatsapp", "whatsapp:15551234567@s.whatsapp.net", false}) {
		t.Fatalf("calls after opt-out = %+v, want clearing stop dispatched from server", calls)
	}

	resp, err = http.Post(
		ts.server.URL+"/api/typing",
		"application/json",
		bytes.NewBufferString(`{"conversation_id":"whatsapp:15551234567@s.whatsapp.net","typing":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	var typingResp map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&typingResp); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(calls) != 2 {
		t.Fatalf("calls after extra typing = %+v, want no extra calls", calls)
	}
	if typingResp["skipped"] != "disabled" {
		t.Fatalf("typingResp after opt-out = %+v, want skipped=disabled", typingResp)
	}
}

func TestTypingEndpointResolvesV2PrimaryConversationToRemoteAndPlatform(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	nowMS := time.Now().UnixMilli()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID:   "signal-primary",
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-conv-sig",
		AccountID:            "signal-primary",
		RemoteConversationID: "signal:+15557778888",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Sam",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}

	var gotPlatform, gotConv string
	var gotTyping bool
	ts := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store},
		SendTyping: func(_ context.Context, platform, conversationID string, typing bool) error {
			gotPlatform = platform
			gotConv = conversationID
			gotTyping = typing
			return nil
		},
	})

	resp, err := http.Post(
		ts.server.URL+"/api/typing",
		"application/json",
		bytes.NewBufferString(`{"conversation_id":"v2-conv-sig","typing":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotPlatform != "signal_cli" || gotConv != "signal:+15557778888" || !gotTyping {
		t.Fatalf("resolved SendTyping = (%q, %q, %v), want (signal_cli, signal:+15557778888, true)", gotPlatform, gotConv, gotTyping)
	}
}

func TestTypingEndpointFailsClosedAndSkipsDisplacedOrUnknownV2Conversations(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	nowMS := time.Now().UnixMilli()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID:   "google-primary",
		BridgeKey:   "google_messages",
		DisplayName: "Google",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-conv-displaced",
		AccountID:            "google-primary",
		RemoteConversationID: sqlite.DisplacedRemoteIDPrefix + "old-remote:v2-conv-displaced",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Displaced",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}

	var calls int
	ts := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store},
		SendTyping: func(_ context.Context, _ string, _ string, _ bool) error {
			calls++
			return nil
		},
	})

	// Unknown v2 ID must not fall through to SendTyping / Google.
	resp, err := http.Post(
		ts.server.URL+"/api/typing",
		"application/json",
		bytes.NewBufferString(`{"conversation_id":"nonexistent-v2","typing":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body["skipped"] != "not_found" || calls != 0 {
		t.Fatalf("unknown v2 resp = %+v, calls = %d, want skipped=not_found and 0 calls", body, calls)
	}

	// Displaced v2 remote ID must be skipped cleanly.
	resp, err = http.Post(
		ts.server.URL+"/api/typing",
		"application/json",
		bytes.NewBufferString(`{"conversation_id":"v2-conv-displaced","typing":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	body = nil
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body["skipped"] != "displaced" || calls != 0 {
		t.Fatalf("displaced resp = %+v, calls = %d, want skipped=displaced and 0 calls", body, calls)
	}

	// Simulate settings DB failure: both /api/status and /api/typing must fail closed.
	_ = ts.store.Close()
	resp, err = http.Get(ts.server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if enabled, ok := status["send_typing_indicators"].(bool); !ok || enabled {
		t.Fatalf("status on closed DB = %+v, want send_typing_indicators=false", status["send_typing_indicators"])
	}

	resp, err = http.Post(
		ts.server.URL+"/api/typing",
		"application/json",
		bytes.NewBufferString(`{"conversation_id":"v2-conv-displaced","typing":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	body = nil
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body["skipped"] != "error" || calls != 0 {
		t.Fatalf("closed DB typing resp = %+v, calls = %d, want skipped=error and 0 calls", body, calls)
	}

	// Nil legacy store must also fail closed on /api/status and /api/typing.
	nilStoreSrv := httptest.NewServer(APIHandlerWithOptions(nil, nil, zerolog.Nop(), nil, APIOptions{
		SendTyping: func(_ context.Context, _ string, _ string, _ bool) error {
			calls++
			return nil
		},
	}))
	t.Cleanup(nilStoreSrv.Close)

	resp, err = http.Post(
		nilStoreSrv.URL+"/api/typing",
		"application/json",
		bytes.NewBufferString(`{"conversation_id":"c1","typing":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	body = nil
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body["skipped"] != "unavailable" || calls != 0 {
		t.Fatalf("nil store typing resp = %+v, calls = %d, want skipped=unavailable and 0 calls", body, calls)
	}
}

func TestConversationsAPIIncludesLastMessageIsFromMeInLegacyMode(t *testing.T) {
	ts := newTestServer(t)
	nowMS := time.Now().UnixMilli()
	for _, conv := range []*db.Conversation{
		{
			ConversationID: "conv-incoming",
			Name:           "Peer",
			SourcePlatform: "sms",
			LastMessageTS:  nowMS,
		},
		{
			ConversationID: "conv-outgoing",
			Name:           "Peer Out",
			SourcePlatform: "sms",
			LastMessageTS:  nowMS - 10,
		},
	} {
		if err := ts.store.UpsertConversation(conv); err != nil {
			t.Fatal(err)
		}
	}
	for _, msg := range []*db.Message{
		{
			MessageID:      "m-in-1",
			ConversationID: "conv-incoming",
			Body:           "Hi!",
			IsFromMe:       false,
			TimestampMS:    nowMS,
		},
		{
			MessageID:      "m-out-1",
			ConversationID: "conv-outgoing",
			Body:           "Hello!",
			IsFromMe:       true,
			TimestampMS:    nowMS - 10,
		},
	} {
		if err := ts.store.UpsertMessage(msg); err != nil {
			t.Fatal(err)
		}
	}

	resp, err := http.Get(ts.server.URL + "/api/conversations")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/conversations status = %d", resp.StatusCode)
	}
	var convos []db.Conversation
	if err := json.NewDecoder(resp.Body).Decode(&convos); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]*bool, len(convos))
	for _, c := range convos {
		got[c.ConversationID] = c.LastMessageIsFromMe
	}
	if got["conv-incoming"] == nil || *got["conv-incoming"] {
		t.Fatalf("conv-incoming LastMessageIsFromMe = %v, want false", got["conv-incoming"])
	}
	if got["conv-outgoing"] == nil || !*got["conv-outgoing"] {
		t.Fatalf("conv-outgoing LastMessageIsFromMe = %v, want true", got["conv-outgoing"])
	}
}

type testTypingSkipError string

func (e testTypingSkipError) Error() string            { return string(e) }
func (e testTypingSkipError) TypingSkipReason() string { return string(e) }

func TestTypingEndpointEnforcesEligibilityBoundsOptOutCancelAndCoalescing(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	nowMS := time.Now().UnixMilli()
	for _, acct := range []sqlite.Account{
		{
			AccountID:   "signal-live",
			BridgeKey:   "signal_cli",
			DisplayName: "Signal Live",
			Mode:        sqlite.AccountModeLive,
			Enabled:     true,
			ConfigJSON:  "{}",
			CreatedAtMS: nowMS,
			UpdatedAtMS: nowMS,
		},
		{
			AccountID:   "signal-disabled",
			BridgeKey:   "signal_cli",
			DisplayName: "Signal Disabled",
			Mode:        sqlite.AccountModeLive,
			Enabled:     false,
			ConfigJSON:  "{}",
			CreatedAtMS: nowMS,
			UpdatedAtMS: nowMS,
		},
		{
			AccountID:   "signal-archive",
			BridgeKey:   "signal_cli",
			DisplayName: "Signal Archive",
			Mode:        sqlite.AccountModeArchive,
			Enabled:     true,
			ConfigJSON:  "{}",
			CreatedAtMS: nowMS,
			UpdatedAtMS: nowMS,
		},
	} {
		if err := v2Store.UpsertAccount(acct); err != nil {
			t.Fatal(err)
		}
	}

	archivedAt := nowMS
	for _, conv := range []sqlite.Conversation{
		{
			ConversationID:       "v2-live",
			AccountID:            "signal-live",
			RemoteConversationID: "signal:+15551112222",
			Kind:                 sqlite.ConversationKindDirect,
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		},
		{
			ConversationID:       "v2-archived",
			AccountID:            "signal-live",
			RemoteConversationID: "signal:+15553334444",
			Kind:                 sqlite.ConversationKindDirect,
			ArchivedAtMS:         &archivedAt,
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		},
		{
			ConversationID:       "v2-acct-disabled",
			AccountID:            "signal-disabled",
			RemoteConversationID: "signal:+15555556666",
			Kind:                 sqlite.ConversationKindDirect,
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		},
		{
			ConversationID:       "v2-acct-archive",
			AccountID:            "signal-archive",
			RemoteConversationID: "signal:+15557778888",
			Kind:                 sqlite.ConversationKindDirect,
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		},
	} {
		if err := v2Store.UpsertConversation(conv); err != nil {
			t.Fatal(err)
		}
	}

	var calls atomic.Int32
	inFlightStarted := make(chan struct{})
	inFlightCanceled := make(chan struct{})
	var blockFirstStart atomic.Bool
	var sendErrToReturn error
	var gotReq app.TypingTargetRequest

	v2Srv := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store, Registry: bridge.NewRegistry()},
		SendTypingTarget: func(ctx context.Context, req app.TypingTargetRequest) error {
			calls.Add(1)
			gotReq = req
			if blockFirstStart.CompareAndSwap(true, false) {
				close(inFlightStarted)
				<-ctx.Done()
				close(inFlightCanceled)
				return ctx.Err()
			}
			return sendErrToReturn
		},
	})

	postJSONResp := func(url, body string) (*http.Response, map[string]any) {
		resp, err := http.Post(url, "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&decoded)
		resp.Body.Close()
		return resp, decoded
	}

	// 1. Oversized request bodies are rejected with 413 on both endpoints.
	huge := fmt.Sprintf(`{"conversation_id":"v2-live","padding":"%s"}`, strings.Repeat("x", maxControlJSONBodyBytes+512))
	for _, endpoint := range []string{"/api/typing", "/api/settings"} {
		resp, _ := postJSONResp(v2Srv.server.URL+endpoint, huge)
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s oversized status = %d, want 413", endpoint, resp.StatusCode)
		}
	}

	// 2. V2 eligibility: archived, disabled account, archive account, unregistered adapter all skipped.
	for _, tc := range []struct {
		convID string
		want   string
	}{
		{"v2-archived", "archived"},
		{"v2-acct-disabled", "account_disabled"},
		{"v2-acct-archive", "account_archive"},
		{"v2-live", "unavailable"}, // Registry empty -> account unregistered
	} {
		_, body := postJSONResp(v2Srv.server.URL+"/api/typing", fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, tc.convID))
		if body["skipped"] != tc.want || body["sent"] != false {
			t.Fatalf("v2 %s resp = %+v, want sent=false skipped=%q", tc.convID, body, tc.want)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("calls = %d, want 0", calls.Load())
	}

	// 3. Test Registry nil / valid dispatch -> skipped propagation, rate limit, and opt-out cancellation.
	v2LiveSrv := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store},
		SendTypingTarget: func(ctx context.Context, req app.TypingTargetRequest) error {
			calls.Add(1)
			gotReq = req
			if blockFirstStart.CompareAndSwap(true, false) {
				close(inFlightStarted)
				<-ctx.Done()
				close(inFlightCanceled)
				return ctx.Err()
			}
			return sendErrToReturn
		},
	})

	// Skipped transport reason surfaces sent=false with reason (P3).
	sendErrToReturn = testTypingSkipError("busy")
	_, body := postJSONResp(v2LiveSrv.server.URL+"/api/typing", `{"conversation_id":"v2-live","typing":true}`)
	if body["sent"] != false || body["skipped"] != "busy" {
		t.Fatalf("busy skip resp = %+v, want sent=false skipped=busy", body)
	}
	sendErrToReturn = nil

	// Valid dispatch succeeds with AccountID and ConversationRef, and rapid repeat is rate-limited.
	_, body = postJSONResp(v2LiveSrv.server.URL+"/api/typing", `{"conversation_id":"v2-live","typing":true}`)
	if body["sent"] != true || gotReq.AccountID != "signal-live" || gotReq.RemoteID != "signal:+15551112222" {
		t.Fatalf("first live typing = resp %+v req %+v", body, gotReq)
	}
	_, body = postJSONResp(v2LiveSrv.server.URL+"/api/typing", `{"conversation_id":"v2-live","typing":true}`)
	if body["sent"] != false || body["skipped"] != "rate_limited" {
		t.Fatalf("rapid duplicate typing = %+v, want sent=false skipped=rate_limited", body)
	}

	// Flipping opt-out while a dispatch is in-flight cancels it immediately.
	// Send typing=false first so the next typing=true starts cleanly without hitting rate_limited.
	_, _ = postJSONResp(v2LiveSrv.server.URL+"/api/typing", `{"conversation_id":"v2-live","typing":false}`)
	blockFirstStart.Store(true)
	inFlightRespCh := make(chan map[string]any, 1)
	go func() {
		_, b := postJSONResp(v2LiveSrv.server.URL+"/api/typing", `{"conversation_id":"v2-live","typing":true}`)
		inFlightRespCh <- b
	}()
	select {
	case <-inFlightStarted:
	case <-time.After(time.Second):
		t.Fatal("in-flight typing never started")
	}
	_, _ = postJSONResp(v2LiveSrv.server.URL+"/api/settings", `{"send_typing_indicators":false}`)
	select {
	case <-inFlightCanceled:
	case <-time.After(time.Second):
		t.Fatal("opt-out toggle did not cancel in-flight typing context")
	}
	if inFlightResp := <-inFlightRespCh; inFlightResp["sent"] != false {
		t.Fatalf("canceled in-flight resp = %+v, want sent=false", inFlightResp)
	}

	// 4. Legacy mode rejects missing, archived, or unverified whatsapp:/signal: IDs without store row.
	var legacyCalls atomic.Int32
	legacySrv := newTestServerWithOptions(t, APIOptions{
		SendTyping: func(_ context.Context, _ string, _ string, _ bool) error {
			legacyCalls.Add(1)
			return nil
		},
	})
	if err := legacySrv.store.UpsertConversation(&db.Conversation{
		ConversationID: "legacy-arch",
		Name:           "Archived",
		SourcePlatform: "whatsapp",
		LastMessageTS:  nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacySrv.store.SetConversationTab("legacy-arch", db.TabArchive); err != nil {
		t.Fatal(err)
	}
	if err := legacySrv.store.UpsertConversation(&db.Conversation{
		ConversationID: "legacy-telegram",
		Name:           "TG",
		SourcePlatform: "telegram",
		LastMessageTS:  nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		convID string
		want   string
	}{
		{"whatsapp:+15550001111", "not_found"},
		{"signal:+15550001111", "not_found"},
		{"legacy-arch", "archived"},
		{"legacy-telegram", "unsupported"},
	} {
		_, body := postJSONResp(legacySrv.server.URL+"/api/typing", fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, tc.convID))
		if body["sent"] != false || body["skipped"] != tc.want {
			t.Fatalf("legacy %s resp = %+v, want sent=false skipped=%q", tc.convID, body, tc.want)
		}
	}
	if legacyCalls.Load() != 0 {
		t.Fatalf("legacyCalls = %d, want 0", legacyCalls.Load())
	}
}

func TestTypingOptOutDrainsInFlightLeaseAndSendsClearingStop(t *testing.T) {
	started := make(chan struct{})
	var cleanedUp atomic.Bool
	var clearCalls []app.TypingTargetRequest
	var mu sync.Mutex

	ts := newTestServerWithOptions(t, APIOptions{
		SendTypingTarget: func(ctx context.Context, req app.TypingTargetRequest) error {
			if req.Typing {
				close(started)
				<-ctx.Done()
				time.Sleep(40 * time.Millisecond)
				cleanedUp.Store(true)
				return ctx.Err()
			}
			t.Errorf("unexpected SendTypingTarget(false) when ClearTypingTarget is wired: %+v", req)
			return nil
		},
		ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			if !cleanedUp.Load() {
				t.Errorf("ClearTypingTarget ran before in-flight lease finished cleanup")
			}
			mu.Lock()
			clearCalls = append(clearCalls, req)
			mu.Unlock()
			return nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551230001",
		Name:           "Peer",
		SourcePlatform: "signal",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	inFlightDone := make(chan int, 1)
	go func() {
		resp, err := http.Post(
			ts.server.URL+"/api/typing",
			"application/json",
			bytes.NewBufferString(`{"conversation_id":"signal:+15551230001","typing":true}`),
		)
		if err != nil {
			t.Error(err)
			inFlightDone <- 0
			return
		}
		resp.Body.Close()
		inFlightDone <- resp.StatusCode
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("in-flight typing start never ran")
	}

	resp, err := http.Post(
		ts.server.URL+"/api/settings",
		"application/json",
		bytes.NewBufferString(`{"send_typing_indicators":false}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("settings status = %d, want 200", resp.StatusCode)
	}
	if !cleanedUp.Load() {
		t.Fatal("/api/settings returned before in-flight typing lease finished draining")
	}
	mu.Lock()
	gotClears := append([]app.TypingTargetRequest(nil), clearCalls...)
	mu.Unlock()
	if len(gotClears) != 1 || gotClears[0].RemoteID != "signal:+15551230001" || gotClears[0].Typing {
		t.Fatalf("clearCalls = %+v, want 1 clearing stop with Typing=false", gotClears)
	}
	if code := <-inFlightDone; code != http.StatusOK {
		t.Fatalf("in-flight typing status = %d, want 200", code)
	}
}

func TestTypingCoordinatorOrderCoalescingPruningAndSemRelease(t *testing.T) {
	coord := newTypingDispatchCoordinator()
	reqTrue := app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15551230002", Typing: true}
	reqFalse := app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15551230002", Typing: false}

	// 1. Stop A is in flight; Start B cancels A and waits; newer Stop C arrives while A is shutting down.
	// C must NOT coalesce with A, B must exit superseded, and C must acquire cleanly.
	leaseA, skip := coord.acquire(context.Background(), "t1", reqFalse, typingEpochSnapshot{})
	if skip != "" {
		t.Fatalf("acquire(A) skip = %q", skip)
	}

	bDone := make(chan string, 1)
	go func() {
		l, s := coord.acquire(context.Background(), "t1", reqTrue, typingEpochSnapshot{})
		if s == "" {
			l.finish(true)
		}
		bDone <- s
	}()

	// Wait until B cancels A.
	select {
	case <-leaseA.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("B never canceled A")
	}

	cAcquired := make(chan string, 1)
	go func() {
		l, s := coord.acquire(context.Background(), "t1", reqFalse, typingEpochSnapshot{})
		if s == "" {
			l.finish(true)
		}
		cAcquired <- s
	}()

	// Let C register its latestSeq while A is still unwinding, then release A.
	time.Sleep(25 * time.Millisecond)
	leaseA.finish(false)

	if bSkip := <-bDone; bSkip != "superseded" {
		t.Fatalf("start B skip = %q, want superseded", bSkip)
	}
	if cSkip := <-cAcquired; cSkip != "" {
		t.Fatalf("stop C skip = %q, want \"\" (acquired cleanly after A)", cSkip)
	}

	// Idle stop entries are pruned from perTarget once inactive and without waiters.
	coord.mu.Lock()
	targetCount := len(coord.perTarget)
	coord.mu.Unlock()
	if targetCount != 0 {
		t.Fatalf("len(coord.perTarget) = %d after stop finish, want 0 (pruned)", targetCount)
	}

	// 2. Filling all semaphore slots with one active lease on target X, cancelling it with stop B,
	// and finishing A must release the semaphore slot before closing done so B never gets "busy".
	leases := make([]typingDispatchLease, 0, maxConcurrentTypingDispatch)
	for i := 0; i < maxConcurrentTypingDispatch; i++ {
		r := app.TypingTargetRequest{Platform: "signal", RemoteID: fmt.Sprintf("signal:+1555000%04d", i), Typing: true}
		l, s := coord.acquire(context.Background(), fmt.Sprintf("k-%d", i), r, typingEpochSnapshot{})
		if s != "" {
			t.Fatalf("fill sem %d skip = %q", i, s)
		}
		leases = append(leases, l)
	}
	defer func() {
		for _, l := range leases[1:] {
			l.finish(false)
		}
	}()

	stopRes := make(chan string, 1)
	go func() {
		r := app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15550000000", Typing: false}
		l, s := coord.acquire(context.Background(), "k-0", r, typingEpochSnapshot{})
		if s == "" {
			l.finish(true)
		}
		stopRes <- s
	}()
	select {
	case <-leases[0].ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("full-capacity stop never canceled active lease 0")
	}
	leases[0].finish(false)
	if s := <-stopRes; s != "" {
		t.Fatalf("woken waiter at full capacity got skip=%q, want \"\" (sem freed before close(done))", s)
	}
}

func TestTypingEndpointReacquiresOnV2TargetKeyChange(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	nowMS := time.Now().UnixMilli()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID:   "signal-primary",
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.UpsertConversation(sqlite.Conversation{
		ConversationID:       "v2-rebind",
		AccountID:            "signal-primary",
		RemoteConversationID: "signal:+15551110001",
		Kind:                 sqlite.ConversationKindDirect,
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatal(err)
	}

	firstStarted := make(chan struct{})
	firstCanceled := make(chan struct{})
	releaseFirst := make(chan struct{})
	var gotRemotes []string
	var mu sync.Mutex

	ts := newTestServerWithOptions(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store},
		SendTypingTarget: func(ctx context.Context, req app.TypingTargetRequest) error {
			mu.Lock()
			gotRemotes = append(gotRemotes, req.RemoteID)
			idx := len(gotRemotes)
			mu.Unlock()
			if idx == 1 {
				close(firstStarted)
				select {
				case <-ctx.Done():
					close(firstCanceled)
				case <-time.After(time.Second):
				}
				<-releaseFirst
				return ctx.Err()
			}
			return nil
		},
	})

	// 1. Start typing=true on initial remote ID and pause in flight.
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		resp, _ := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"v2-rebind","typing":true}`))
		if resp != nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first request did not enter SendTypingTarget")
	}

	// 2. While stop waits on the initial target key lease, rebind the conversation in v2 store
	// to a new remote ID. Stopping should detect the key change after acquiring and re-acquire
	// on the new target key before dispatching.
	stopRespCh := make(chan map[string]any, 1)
	go func() {
		resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"v2-rebind","typing":false}`))
		if err != nil {
			stopRespCh <- nil
			return
		}
		var b map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&b)
		resp.Body.Close()
		stopRespCh <- b
	}()
	select {
	case <-firstCanceled:
	case <-time.After(time.Second):
		t.Fatal("stop request did not cancel initial lease")
	}
	if err := v2Store.ReassignConversationRemoteID("signal-primary", "signal:+15559990002", "v2-rebind", nowMS+1); err != nil {
		t.Fatal(err)
	}
	close(releaseFirst)
	<-firstDone

	stopResp := <-stopRespCh
	if stopResp["sent"] != true {
		t.Fatalf("rebound stop resp = %+v, want sent=true", stopResp)
	}
	mu.Lock()
	remotes := append([]string(nil), gotRemotes...)
	mu.Unlock()
	if len(remotes) != 2 || remotes[0] != "signal:+15551110001" || remotes[1] != "signal:+15559990002" {
		t.Fatalf("dispatched remotes = %+v, want [signal:+15551110001 signal:+15559990002]", remotes)
	}
}

func TestControlJSONDecoderRejectsLargeAndTrailingPayloads(t *testing.T) {
	ts := newTestServer(t)

	// Small valid JSON object + large trailing whitespace must return 413.
	largeTrailing := `{"send_typing_indicators":true}` + strings.Repeat(" ", maxControlJSONBodyBytes+128)
	resp, err := http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(largeTrailing))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("large trailing whitespace status = %d, want 413", resp.StatusCode)
	}

	// Small valid JSON object + small trailing JSON token must return 400.
	resp, err = http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":true}{"extra":1}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("trailing JSON token status = %d, want 400", resp.StatusCode)
	}
}

func TestTypingCoordinatorWaitsForStopsAcrossCanceledStartAndFullSem(t *testing.T) {
	coord := newTypingDispatchCoordinator()
	reqTrue := app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15551230009", Typing: true}
	reqFalse := app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15551230009", Typing: false}

	// 1. A stop waiting past the 150ms start handoff window waits up to typingStopHandoffWait instead of returning busy.
	leaseA, skip := coord.acquire(context.Background(), "slow-target", reqTrue, typingEpochSnapshot{})
	if skip != "" {
		t.Fatalf("acquire(A) skip = %q", skip)
	}
	stopErrCh := make(chan string, 1)
	go func() {
		l, s := coord.acquire(context.Background(), "slow-target", reqFalse, typingEpochSnapshot{})
		if s == "" {
			l.finish(true)
		}
		stopErrCh <- s
	}()
	select {
	case <-leaseA.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("stop never canceled A")
	}
	time.Sleep(typingCancelHandoffWait + 60*time.Millisecond)
	leaseA.finish(false)
	if s := <-stopErrCh; s != "" {
		t.Fatalf("stop after >150ms unwind got skip=%q, want \"\"", s)
	}

	// 2. When all 16 semaphore slots are full on other targets, a stop waits briefly for capacity instead of dropping busy.
	otherLeases := make([]typingDispatchLease, 0, maxConcurrentTypingDispatch)
	for i := 0; i < maxConcurrentTypingDispatch; i++ {
		r := app.TypingTargetRequest{Platform: "signal", RemoteID: fmt.Sprintf("signal:+1555100%04d", i), Typing: true}
		l, s := coord.acquire(context.Background(), fmt.Sprintf("other-%d", i), r, typingEpochSnapshot{})
		if s != "" {
			t.Fatalf("fill sem %d skip = %q", i, s)
		}
		otherLeases = append(otherLeases, l)
	}
	defer func() {
		for _, l := range otherLeases[1:] {
			l.finish(false)
		}
	}()

	go func() {
		time.Sleep(45 * time.Millisecond)
		otherLeases[0].finish(false)
	}()
	stopLease, stopSkip := coord.acquire(context.Background(), "slow-target", reqFalse, typingEpochSnapshot{})
	if stopSkip != "" {
		t.Fatalf("stop at temporarily full sem got skip=%q, want \"\"", stopSkip)
	}
	stopLease.finish(true)
}

func TestTypingSettingsOptOutSerializesToggleAndRunsClearsInParallel(t *testing.T) {
	var mu sync.Mutex
	var events []string
	var inFlight atomic.Int32
	var clearEnds atomic.Int32
	bothClearsInFlight := make(chan struct{})
	releaseClears := make(chan struct{})
	var bothOnce sync.Once
	var clearsCompleted atomic.Bool

	ts := newTestServerWithOptions(t, APIOptions{
		SendTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			mu.Lock()
			events = append(events, fmt.Sprintf("send:%s:%v", req.ConversationID, req.Typing))
			mu.Unlock()
			return nil
		},
		ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			if inFlight.Add(1) == 2 {
				bothOnce.Do(func() { close(bothClearsInFlight) })
			}
			mu.Lock()
			events = append(events, fmt.Sprintf("clear-start:%s", req.ConversationID))
			mu.Unlock()
			select {
			case <-releaseClears:
			case <-time.After(time.Second):
			}
			inFlight.Add(-1)
			mu.Lock()
			events = append(events, fmt.Sprintf("clear-end:%s", req.ConversationID))
			mu.Unlock()
			if clearEnds.Add(1) == 2 {
				clearsCompleted.Store(true)
			}
			return nil
		},
	})

	nowMS := time.Now().UnixMilli()
	for _, id := range []string{"signal:+15550001111", "whatsapp:15550002222@s.whatsapp.net"} {
		platform := "signal"
		if strings.HasPrefix(id, "whatsapp:") {
			platform = "whatsapp"
		}
		if err := ts.store.UpsertConversation(&db.Conversation{
			ConversationID: id,
			Name:           id,
			SourcePlatform: platform,
			LastMessageTS:  nowMS,
		}); err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, id)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	// Disable and immediately race re-enable while clearing is in progress:
	// both clears must overlap concurrently AND re-enable must not finish until clears complete.
	disableDone := make(chan int, 1)
	go func() {
		resp, err := http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
		if err != nil {
			disableDone <- 0
			return
		}
		resp.Body.Close()
		disableDone <- resp.StatusCode
	}()

	select {
	case <-bothClearsInFlight:
	case <-time.After(time.Second):
		t.Fatal("clears did not run concurrently")
	}

	enableFinishedBeforeClears := atomic.Bool{}
	enableDone := make(chan int, 1)
	go func() {
		resp, err := http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":true}`))
		if err != nil {
			enableDone <- 0
			return
		}
		resp.Body.Close()
		if !clearsCompleted.Load() {
			enableFinishedBeforeClears.Store(true)
		}
		mu.Lock()
		events = append(events, "enable-returned")
		mu.Unlock()
		enableDone <- resp.StatusCode
	}()

	// Re-enable must remain blocked (and DB setting still false) while clearing stops are held open.
	select {
	case code := <-enableDone:
		t.Fatalf("re-enable returned prematurely (status=%d) while clears were still running", code)
	case <-time.After(45 * time.Millisecond):
	}
	if enabled, err := ts.store.SendTypingIndicatorsEnabled(); err != nil || enabled {
		t.Fatalf("setting became (%v, %v) while opt-out clears were still blocked, want (false, nil)", enabled, err)
	}
	close(releaseClears)

	if code := <-disableDone; code != http.StatusOK {
		t.Fatalf("disable status = %d, want 200", code)
	}
	if code := <-enableDone; code != http.StatusOK {
		t.Fatalf("enable status = %d, want 200", code)
	}
	if enableFinishedBeforeClears.Load() {
		t.Fatal("re-enable completed before opt-out clears finished")
	}

	// Send after re-enable works and is NOT erased by the prior disable.
	resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"signal:+15550001111","typing":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if body["sent"] != true {
		t.Fatalf("post-reenable typing resp = %+v, want sent=true", body)
	}
	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	if len(gotEvents) != 8 {
		t.Fatalf("events = %v, want 8 ordered events (2 sends, 2 clear-start, 2 clear-end, enable-returned, post-reenable send)", gotEvents)
	}
	// Both clear-starts must occur before the first clear-end, and enable-returned must follow both clear-ends.
	if !strings.HasPrefix(gotEvents[2], "clear-start:") || !strings.HasPrefix(gotEvents[3], "clear-start:") ||
		!strings.HasPrefix(gotEvents[4], "clear-end:") || !strings.HasPrefix(gotEvents[5], "clear-end:") ||
		gotEvents[6] != "enable-returned" {
		t.Fatalf("unexpected serialization/overlap order in events = %v", gotEvents)
	}
}

func TestTypingSettingsOptOutEnforcesOverallDeadlineAndCapsConcurrency(t *testing.T) {
	// 1. Single overall opt-out deadline bounds hanging clears cleanly.
	origTimeout := typingOptOutTotalTimeout
	typingOptOutTotalTimeout = 120 * time.Millisecond
	t.Cleanup(func() { typingOptOutTotalTimeout = origTimeout })

	clearCanceled := make(chan struct{}, 1)
	slowSrv := newTestServerWithOptions(t, APIOptions{
		SendTypingTarget: func(_ context.Context, _ app.TypingTargetRequest) error { return nil },
		ClearTypingTarget: func(ctx context.Context, _ app.TypingTargetRequest) error {
			<-ctx.Done()
			select {
			case clearCanceled <- struct{}{}:
			default:
			}
			return ctx.Err()
		},
	})
	if err := slowSrv.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15550009999",
		Name:           "Slow Clear",
		SourcePlatform: "signal",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(slowSrv.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"signal:+15550009999","typing":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	start := time.Now()
	resp, err = http.Post(slowSrv.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deadline opt-out status = %d, want 200", resp.StatusCode)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("deadline opt-out took %v, want bounded near %v", elapsed, typingOptOutTotalTimeout)
	}
	select {
	case <-clearCanceled:
	case <-time.After(time.Second):
		t.Fatal("overall deadline never canceled slow clear")
	}

	// 2. Opt-out clears share typingCoord.sem with held ordinary dispatches so total concurrency
	// stays capped at maxConcurrentTypingDispatch (16), and stale entries are ignored by CancelAll.
	typingOptOutTotalTimeout = 2500 * time.Millisecond
	origDrain := typingDrainWait
	typingDrainWait = 40 * time.Millisecond
	t.Cleanup(func() { typingDrainWait = origDrain })

	const heldStarts = 4
	var activeHeld, activeClears, peakClears, peakCombined, totalClears atomic.Int32
	allHeld := make(chan struct{})
	var heldOnce sync.Once
	releaseHeld := make(chan struct{})
	expectedClearsFull := make(chan struct{})
	var clearsFullOnce sync.Once
	releaseClears := make(chan struct{})

	recordPeak := func(peak *atomic.Int32, cur int32) {
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
	}

	capSrv := newTestServerWithOptions(t, APIOptions{
		SendTypingTarget: func(ctx context.Context, req app.TypingTargetRequest) error {
			if strings.HasPrefix(req.RemoteID, "signal:+1555222") {
				curHeld := activeHeld.Add(1)
				recordPeak(&peakCombined, curHeld+activeClears.Load())
				if curHeld == heldStarts {
					heldOnce.Do(func() { close(allHeld) })
				}
				<-releaseHeld
				activeHeld.Add(-1)
				return ctx.Err()
			}
			return nil
		},
		ClearTypingTarget: func(ctx context.Context, _ app.TypingTargetRequest) error {
			curClears := activeClears.Add(1)
			recordPeak(&peakClears, curClears)
			recordPeak(&peakCombined, curClears+activeHeld.Load())
			if curClears == int32(maxConcurrentTypingDispatch-heldStarts) {
				clearsFullOnce.Do(func() { close(expectedClearsFull) })
			}
			select {
			case <-releaseClears:
			case <-ctx.Done():
			}
			activeClears.Add(-1)
			totalClears.Add(1)
			return nil
		},
	})

	nowMS := time.Now().UnixMilli()
	var heldWG sync.WaitGroup
	var releaseHeldOnce, releaseClearsOnce sync.Once
	closeHeld := func() { releaseHeldOnce.Do(func() { close(releaseHeld) }) }
	closeClears := func() { releaseClearsOnce.Do(func() { close(releaseClears) }) }
	t.Cleanup(func() {
		closeHeld()
		closeClears()
		heldWG.Wait()
	})
	for i := 0; i < heldStarts; i++ {
		id := fmt.Sprintf("signal:+1555222%04d", i)
		if err := capSrv.store.UpsertConversation(&db.Conversation{
			ConversationID: id,
			Name:           id,
			SourcePlatform: "signal",
			LastMessageTS:  nowMS,
		}); err != nil {
			t.Fatal(err)
		}
		heldWG.Add(1)
		go func(convID string) {
			defer heldWG.Done()
			resp, err := http.Post(capSrv.server.URL+"/api/typing", "application/json", bytes.NewBufferString(fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, convID)))
			if err == nil {
				resp.Body.Close()
			}
		}(id)
	}
	select {
	case <-allHeld:
	case <-time.After(time.Second):
		closeHeld()
		t.Fatal("held ordinary dispatches did not start")
	}

	targetCount := maxConcurrentTypingDispatch
	for i := 0; i < targetCount; i++ {
		id := fmt.Sprintf("whatsapp:1555111%04d@s.whatsapp.net", i)
		if err := capSrv.store.UpsertConversation(&db.Conversation{
			ConversationID: id,
			Name:           id,
			SourcePlatform: "whatsapp",
			LastMessageTS:  nowMS,
		}); err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post(capSrv.server.URL+"/api/typing", "application/json", bytes.NewBufferString(fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, id)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	optOutStatus := make(chan int, 1)
	go func() {
		resp, err := http.Post(capSrv.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
		if err != nil {
			optOutStatus <- 0
			return
		}
		resp.Body.Close()
		optOutStatus <- resp.StatusCode
	}()

	select {
	case <-expectedClearsFull:
	case <-time.After(time.Second):
		closeHeld()
		closeClears()
		heldWG.Wait()
		t.Fatal("clears never filled remaining semaphore slots")
	}
	// Give any unthrottled extra clear workers time to overshoot if they bypassed typingCoord.sem.
	time.Sleep(30 * time.Millisecond)
	if peakWhileHeld := peakClears.Load(); peakWhileHeld > int32(maxConcurrentTypingDispatch-heldStarts) {
		closeHeld()
		closeClears()
		heldWG.Wait()
		t.Fatalf("peak concurrent clears while %d slots held = %d, want <= %d (clear workers bypassed typingCoord.sem)", heldStarts, peakWhileHeld, maxConcurrentTypingDispatch-heldStarts)
	}
	closeHeld()
	closeClears()
	heldWG.Wait()

	if status := <-optOutStatus; status != http.StatusOK {
		t.Fatalf("capped opt-out status = %d, want 200", status)
	}
	if peak := peakCombined.Load(); peak > maxConcurrentTypingDispatch {
		t.Fatalf("peak combined ordinary+clear concurrency = %d, want <= %d", peak, maxConcurrentTypingDispatch)
	}
	wantTotalClears := heldStarts + targetCount
	if total := int(totalClears.Load()); total != wantTotalClears {
		t.Fatalf("total clears = %d, want %d", total, wantTotalClears)
	}

	// CancelAll ignores stale targets whose last start exceeded typingTargetRetention.
	coord := newTypingDispatchCoordinator()
	coord.perTarget["stale"] = &typingTargetState{
		lastDelivered:    true,
		lastTyping:       true,
		lastDispatchedAt: time.Now().Add(-typingTargetRetention - time.Second),
		lastReq:          app.TypingTargetRequest{Platform: "whatsapp", RemoteID: "whatsapp:stale@s.whatsapp.net"},
	}
	coord.perTarget["stale-uncertain"] = &typingTargetState{
		lastUncertainStart: true,
		lastUncertainAt:    time.Now().Add(-typingTargetRetention - time.Second),
		lastReq:            app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15559990000"},
	}
	if cleared := coord.CancelAll(context.Background()); len(cleared) != 0 {
		t.Fatalf("CancelAll returned %+v for stale entries, want empty", cleared)
	}
}

type testPossiblyDeliveredError struct{}

func (testPossiblyDeliveredError) Error() string {
	return "send Signal typing: context deadline exceeded"
}
func (testPossiblyDeliveredError) TypingPossiblyDelivered() bool { return true }

func TestTypingOptOutClearsPossiblyDeliveredStartAfterTimeout(t *testing.T) {
	var (
		mu         sync.Mutex
		nextErr    error
		clearCalls []app.TypingTargetRequest
	)
	ts := newTestServerWithOptions(t, APIOptions{
		SendTypingTarget: func(_ context.Context, _ app.TypingTargetRequest) error {
			mu.Lock()
			err := nextErr
			mu.Unlock()
			return err
		},
		ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			mu.Lock()
			clearCalls = append(clearCalls, req)
			mu.Unlock()
			return nil
		},
	})

	convID := "signal:+15550004321"
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		Name:           "Slow Signal Peer",
		SourcePlatform: "signal",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	postJSON := func(path, body string) map[string]any {
		resp, err := http.Post(ts.server.URL+path, "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, resp.StatusCode)
		}
		return out
	}

	// 1. A start that times out after writing to daemon returns sent=false, yet opt-out still clears it.
	mu.Lock()
	nextErr = testPossiblyDeliveredError{}
	mu.Unlock()
	startResp := postJSON("/api/typing", fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, convID))
	if startResp["sent"] != false {
		t.Fatalf("timed-out start resp = %+v, want sent=false", startResp)
	}
	if _, hasSkipped := startResp["skipped"]; hasSkipped {
		t.Fatalf("timed-out start resp = %+v, want no skipped field", startResp)
	}
	postJSON("/api/settings", `{"send_typing_indicators":false}`)
	mu.Lock()
	gotClears := append([]app.TypingTargetRequest(nil), clearCalls...)
	clearCalls = nil
	mu.Unlock()
	if len(gotClears) != 1 || gotClears[0].RemoteID != convID || gotClears[0].Typing {
		t.Fatalf("opt-out clears after possibly-delivered start = %+v, want 1 stop for %s", gotClears, convID)
	}

	// 2. Re-enable, record a possibly-delivered start, then deliver a stop -> opt-out needs no extra clear.
	postJSON("/api/settings", `{"send_typing_indicators":true}`)
	postJSON("/api/typing", fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, convID))
	mu.Lock()
	nextErr = nil
	mu.Unlock()
	stopResp := postJSON("/api/typing", fmt.Sprintf(`{"conversation_id":%q,"typing":false}`, convID))
	if stopResp["sent"] != true {
		t.Fatalf("stop resp = %+v, want sent=true", stopResp)
	}
	postJSON("/api/settings", `{"send_typing_indicators":false}`)
	mu.Lock()
	gotClears = append([]app.TypingTargetRequest(nil), clearCalls...)
	clearCalls = nil
	mu.Unlock()
	if len(gotClears) != 0 {
		t.Fatalf("opt-out clears after delivered stop = %+v, want none", gotClears)
	}

	// 3. Re-enable, fail a start without possibly-delivered (e.g. skip/pre-write) -> opt-out sends no clear.
	postJSON("/api/settings", `{"send_typing_indicators":true}`)
	mu.Lock()
	nextErr = testTypingSkipError("busy")
	mu.Unlock()
	skipResp := postJSON("/api/typing", fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, convID))
	if skipResp["skipped"] != "busy" {
		t.Fatalf("skip start resp = %+v, want skipped=busy", skipResp)
	}
	postJSON("/api/settings", `{"send_typing_indicators":false}`)
	mu.Lock()
	gotClears = append([]app.TypingTargetRequest(nil), clearCalls...)
	mu.Unlock()
	if len(gotClears) != 0 {
		t.Fatalf("opt-out clears after skipped pre-write start = %+v, want none", gotClears)
	}

	// 4. Hard failure without TypingPossiblyDelivered does not trigger opt-out clear either.
	postJSON("/api/settings", `{"send_typing_indicators":true}`)
	mu.Lock()
	nextErr = errors.New("unregistered recipient")
	mu.Unlock()
	postJSON("/api/typing", fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, convID))
	postJSON("/api/settings", `{"send_typing_indicators":false}`)
	mu.Lock()
	gotClears = append([]app.TypingTargetRequest(nil), clearCalls...)
	mu.Unlock()
	if len(gotClears) != 0 {
		t.Fatalf("opt-out clears after non-uncertain error = %+v, want none", gotClears)
	}
}

func TestTypingOptOutClearsPendingBridgeTargetsAfterCoordinatorRetentionAndDefersOnDeadline(t *testing.T) {
	origTimeout := typingOptOutTotalTimeout
	typingOptOutTotalTimeout = 400 * time.Millisecond
	t.Cleanup(func() { typingOptOutTotalTimeout = origTimeout })

	var (
		mu             sync.Mutex
		clearCalls     []app.TypingTargetRequest
		deferredCalled atomic.Bool
		clearEntered   = make(chan struct{})
		enteredOnce    sync.Once
		releaseClear   = make(chan struct{})
	)
	t.Cleanup(func() { close(releaseClear) })

	ts := newTestServerWithOptions(t, APIOptions{
		SendTypingTarget: func(_ context.Context, _ app.TypingTargetRequest) error { return nil },
		ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			mu.Lock()
			clearCalls = append(clearCalls, req)
			mu.Unlock()
			enteredOnce.Do(func() { close(clearEntered) })
			<-releaseClear
			return nil
		},
		PendingTypingTargets: func() []app.TypingTargetRequest {
			return []app.TypingTargetRequest{
				{
					ConversationID: "signal:+15558889999",
					Platform:       "signal",
					RemoteID:       "signal:+15558889999",
				},
			}
		},
		DeferPendingTypingClears: func() {
			deferredCalled.Store(true)
		},
	})

	type postRes struct {
		status int
		err    error
	}
	postDone := make(chan postRes, 1)
	go func() {
		resp, err := http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
		if err != nil {
			postDone <- postRes{err: err}
			return
		}
		resp.Body.Close()
		postDone <- postRes{status: resp.StatusCode}
	}()

	select {
	case <-clearEntered:
	case <-time.After(time.Second):
		t.Fatal("ClearTypingTarget stub was not entered before timeout")
	}

	select {
	case res := <-postDone:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("opt-out status = %d, want 200", res.status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for opt-out POST to finish")
	}
	mu.Lock()
	got := append([]app.TypingTargetRequest(nil), clearCalls...)
	mu.Unlock()
	if len(got) != 1 || got[0].RemoteID != "signal:+15558889999" || got[0].Typing {
		t.Fatalf("opt-out clears = %+v, want pending bridge target stop", got)
	}
	if !deferredCalled.Load() {
		t.Fatal("expected DeferPendingTypingClears to be called when opt-out hit overall deadline")
	}
}

func TestTypingOptOutDisconnectSurvivesAndDeadlineSelectAlwaysDefers(t *testing.T) {
	origTimeout := typingOptOutTotalTimeout
	typingOptOutTotalTimeout = 200 * time.Millisecond
	origBeforeSelect := testBeforeOptOutClearSelect
	testBeforeOptOutClearSelect = func(ctx context.Context, clearsDone <-chan struct{}) {
		<-ctx.Done()
		<-clearsDone
	}
	t.Cleanup(func() {
		typingOptOutTotalTimeout = origTimeout
		testBeforeOptOutClearSelect = origBeforeSelect
	})

	// 1. When workers exit on optOutCtx.Done() and both clearsDone and optOutCtx.Done()
	// are ready before select runs, DeferPendingTypingClears must still be invoked every time.
	for iter := 0; iter < 8; iter++ {
		var deferredCalled atomic.Bool
		clearEntered := make(chan struct{})
		var enteredOnce sync.Once
		ts := newTestServerWithOptions(t, APIOptions{
			ClearTypingTarget: func(ctx context.Context, _ app.TypingTargetRequest) error {
				enteredOnce.Do(func() { close(clearEntered) })
				<-ctx.Done()
				return ctx.Err()
			},
			PendingTypingTargets: func() []app.TypingTargetRequest {
				return []app.TypingTargetRequest{{
					ConversationID: "signal:+15558889999",
					Platform:       "signal",
					RemoteID:       "signal:+15558889999",
				}}
			},
			DeferPendingTypingClears: func() {
				deferredCalled.Store(true)
			},
		})
		postDone := make(chan error, 1)
		go func() {
			resp, err := http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
			if err != nil {
				postDone <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				postDone <- fmt.Errorf("status = %d, want 200", resp.StatusCode)
				return
			}
			postDone <- nil
		}()
		select {
		case <-clearEntered:
		case <-time.After(time.Second):
			t.Fatalf("iter %d: ClearTypingTarget never entered", iter)
		}
		select {
		case err := <-postDone:
			if err != nil {
				t.Fatalf("iter %d: %v", iter, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("iter %d: POST timed out", iter)
		}
		if !deferredCalled.Load() {
			t.Fatalf("iter %d: DeferPendingTypingClears skipped when clearsDone and optOutCtx.Done raced", iter)
		}
	}

	// 2. Client HTTP disconnect right after saving false does not cancel server-side opt-out clears.
	testBeforeOptOutClearSelect = origBeforeSelect
	typingOptOutTotalTimeout = 500 * time.Millisecond
	clearEntered := make(chan struct{})
	var enteredOnce sync.Once
	clearFinished := make(chan struct{}, 1)
	allowFinish := make(chan struct{})
	ts := newTestServerWithOptions(t, APIOptions{
		ClearTypingTarget: func(ctx context.Context, _ app.TypingTargetRequest) error {
			enteredOnce.Do(func() { close(clearEntered) })
			<-allowFinish
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case clearFinished <- struct{}{}:
			default:
			}
			return nil
		},
		PendingTypingTargets: func() []app.TypingTargetRequest {
			return []app.TypingTargetRequest{{
				ConversationID: "signal:+15558889999",
				Platform:       "signal",
				RemoteID:       "signal:+15558889999",
			}}
		},
	})
	origHandler := ts.server.Config.Handler
	reqCanceled := make(chan struct{})
	var reqCancelOnce sync.Once
	ts.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/settings" && r.Method == http.MethodPost {
			go func(ctx context.Context) {
				<-ctx.Done()
				reqCancelOnce.Do(func() { close(reqCanceled) })
			}(r.Context())
		}
		origHandler.ServeHTTP(w, r)
	})
	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.server.URL+"/api/settings", bytes.NewBufferString(`{"send_typing_indicators":false}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	clientErrCh := make(chan error, 1)
	go func() {
		resp, reqErr := http.DefaultClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		clientErrCh <- reqErr
	}()
	select {
	case <-clearEntered:
	case <-time.After(time.Second):
		t.Fatal("ClearTypingTarget was not entered before client disconnect")
	}
	cancelReq()
	<-clientErrCh
	select {
	case <-reqCanceled:
	case <-time.After(time.Second):
		t.Fatal("server never observed HTTP request cancellation")
	}
	close(allowFinish)
	select {
	case <-clearFinished:
	case <-time.After(time.Second):
		t.Fatal("client disconnect canceled server-side opt-out clear")
	}
}

func TestTypingOptOutPassesSignalStartGenerationCap(t *testing.T) {
	var (
		mu       sync.Mutex
		gotReqs  []app.TypingTargetRequest
		genValue uint64 = 7
	)
	ts := newTestServerWithOptions(t, APIOptions{
		SendTypingTarget: func(_ context.Context, _ app.TypingTargetRequest) error { return nil },
		ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			mu.Lock()
			gotReqs = append(gotReqs, req)
			mu.Unlock()
			return nil
		},
		SignalTypingStartGeneration: func() uint64 {
			return genValue
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551112222",
		Name:           "Signal Peer",
		SourcePlatform: "signal",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"signal:+15551112222","typing":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("typing status = %d, want 200", resp.StatusCode)
	}

	resp, err = http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("opt-out status = %d, want 200", resp.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotReqs) != 1 || !gotReqs[0].HasMaxClearStartGen || gotReqs[0].MaxClearStartGen != 7 {
		t.Fatalf("ClearTypingTarget reqs = %+v, want HasMaxClearStartGen=true MaxClearStartGen=7", gotReqs)
	}
}

func TestSignalUnpairClearsWebCoordinatorSignalRecords(t *testing.T) {
	var (
		mu        sync.Mutex
		clearReqs []app.TypingTargetRequest
	)
	ts := newTestServerWithOptions(t, APIOptions{
		UnpairSignal: func() error { return nil },
		SignalStatus: func() any { return map[string]any{"connected": false} },
		SendTypingTarget: func(_ context.Context, _ app.TypingTargetRequest) error {
			return nil
		},
		ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			mu.Lock()
			clearReqs = append(clearReqs, req)
			mu.Unlock()
			return nil
		},
	})

	for _, conv := range []*db.Conversation{
		{
			ConversationID: "signal:+15551234567",
			Name:           "Signal Contact",
			SourcePlatform: "signal",
			LastMessageTS:  time.Now().UnixMilli(),
		},
		{
			ConversationID: "whatsapp:15557654321@s.whatsapp.net",
			Name:           "WA Contact",
			SourcePlatform: "whatsapp",
			LastMessageTS:  time.Now().UnixMilli(),
		},
	} {
		if err := ts.store.UpsertConversation(conv); err != nil {
			t.Fatal(err)
		}
	}

	for _, body := range []string{
		`{"conversation_id":"signal:+15551234567","typing":true}`,
		`{"conversation_id":"whatsapp:15557654321@s.whatsapp.net","typing":true}`,
	} {
		resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		var typingBody map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&typingBody); err != nil {
			resp.Body.Close()
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || typingBody["sent"] != true {
			t.Fatalf("typing status=%d body=%+v, want 200 sent=true", resp.StatusCode, typingBody)
		}
	}

	resp, err := http.Post(ts.server.URL+"/api/signal/unpair", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unpair status = %d, want 200", resp.StatusCode)
	}

	resp, err = http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("opt-out status = %d, want 200", resp.StatusCode)
	}

	mu.Lock()
	gotClears := append([]app.TypingTargetRequest(nil), clearReqs...)
	clearReqs = nil
	mu.Unlock()
	if len(gotClears) != 1 || gotClears[0].Platform != "whatsapp" || gotClears[0].RemoteID != "whatsapp:15557654321@s.whatsapp.net" {
		t.Fatalf("ClearTypingTarget after Signal unpair = %+v, want only whatsapp target", gotClears)
	}

	// Re-enable and verify a Signal start finishing after /api/signal/unpair is not retained.
	resp, err = http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-enable status = %d, want 200", resp.StatusCode)
	}

	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var enteredOnce sync.Once
	tsInFlight := newTestServerWithOptions(t, APIOptions{
		UnpairSignal: func() error { return nil },
		SignalStatus: func() any { return map[string]any{"connected": false} },
		SendTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			if req.Platform == "signal" {
				enteredOnce.Do(func() { close(inFlightEntered) })
				<-releaseInFlight
			}
			return nil
		},
		ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
			mu.Lock()
			clearReqs = append(clearReqs, req)
			mu.Unlock()
			return nil
		},
	})
	if err := tsInFlight.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Signal Contact",
		SourcePlatform: "signal",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() {
		r, err := http.Post(tsInFlight.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"signal:+15551234567","typing":true}`))
		if err != nil {
			startDone <- err
			return
		}
		r.Body.Close()
		startDone <- nil
	}()
	select {
	case <-inFlightEntered:
	case <-time.After(time.Second):
		t.Fatal("in-flight Signal start never entered SendTypingTarget")
	}

	resp, err = http.Post(tsInFlight.server.URL+"/api/signal/unpair", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("in-flight unpair status = %d, want 200", resp.StatusCode)
	}
	close(releaseInFlight)
	if err := <-startDone; err != nil {
		t.Fatal(err)
	}

	resp, err = http.Post(tsInFlight.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("in-flight opt-out status = %d, want 200", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(clearReqs) != 0 {
		t.Fatalf("ClearTypingTarget after post-unpair finishing Signal start = %+v, want none", clearReqs)
	}
}

func TestSignalTypingRequestRejectsMovedPlatformEpochAcrossPreLeaseAndAcquire(t *testing.T) {
	// 1. Coordinator unit checks: stale platform epoch in snapshot is rejected on entry,
	// in the handoff wait loop, after semaphore wait, and in finishOutcome.
	coord := newTypingDispatchCoordinator()
	reqTrue := app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15551230001", Typing: true}
	reqFalse := app.TypingTargetRequest{Platform: "signal", RemoteID: "signal:+15551230001", Typing: false}

	staleSnap := coord.currentEpochSnapshot()
	coord.ClearPlatform("signal")
	if _, skip := coord.acquire(context.Background(), "sig-1", reqTrue, staleSnap); skip != "unpaired" {
		t.Fatalf("acquire on entry with stale platform epoch = %q, want unpaired", skip)
	}

	// Loop rejection: waiter enters behind an active lease with fresh snapshot, then ClearPlatform runs.
	freshSnap := coord.currentEpochSnapshot()
	activeLease, skip := coord.acquire(context.Background(), "sig-loop", reqTrue, freshSnap)
	if skip != "" {
		t.Fatalf("acquire(active) skip = %q", skip)
	}
	loopSkipCh := make(chan string, 1)
	go func() {
		l, s := coord.acquire(context.Background(), "sig-loop", reqFalse, freshSnap)
		if s == "" {
			l.finish(true)
		}
		loopSkipCh <- s
	}()
	select {
	case <-activeLease.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("waiter never canceled active lease")
	}
	coord.ClearPlatform("signal")
	activeLease.finish(true)
	if s := <-loopSkipCh; s != "unpaired" {
		t.Fatalf("acquire in handoff loop after ClearPlatform = %q, want unpaired", s)
	}
	if retained := coord.CancelAll(context.Background()); len(retained) != 0 {
		t.Fatalf("finishOutcome after ClearPlatform retained %+v, want none", retained)
	}

	// Semaphore wait rejection: fill all 16 slots on other targets, wait on sem for a Signal stop,
	// call ClearPlatform("signal"), then free a slot. The stop must exit "unpaired" and free the slot.
	coordSem := newTypingDispatchCoordinator()
	semSnap := coordSem.currentEpochSnapshot()
	semLeases := make([]typingDispatchLease, 0, maxConcurrentTypingDispatch)
	for i := 0; i < maxConcurrentTypingDispatch; i++ {
		r := app.TypingTargetRequest{Platform: "whatsapp", RemoteID: fmt.Sprintf("whatsapp:1555000%04d@s.whatsapp.net", i), Typing: true}
		l, s := coordSem.acquire(context.Background(), fmt.Sprintf("wa-%d", i), r, semSnap)
		if s != "" {
			t.Fatalf("fill sem %d skip = %q", i, s)
		}
		semLeases = append(semLeases, l)
	}
	defer func() {
		for _, l := range semLeases[1:] {
			l.finish(false)
		}
	}()
	sigSemSnap := coordSem.currentEpochSnapshot()
	semStopCh := make(chan string, 1)
	go func() {
		l, s := coordSem.acquire(context.Background(), "sig-sem", reqFalse, sigSemSnap)
		if s == "" {
			l.finish(true)
		}
		semStopCh <- s
	}()
	deadline := time.Now().Add(time.Second)
	for {
		coordSem.mu.Lock()
		waiters := 0
		if entry := coordSem.perTarget["sig-sem"]; entry != nil {
			waiters = entry.waiters
		}
		coordSem.mu.Unlock()
		if waiters > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Signal stop never entered semaphore wait")
		}
		time.Sleep(5 * time.Millisecond)
	}
	coordSem.ClearPlatform("signal")
	semLeases[0].finish(false)
	if s := <-semStopCh; s != "unpaired" {
		t.Fatalf("acquire after sem wait + ClearPlatform = %q, want unpaired", s)
	}
	if len(coordSem.sem) != maxConcurrentTypingDispatch-1 {
		t.Fatalf("len(coordSem.sem) = %d, want %d (slot released on unpaired rejection)", len(coordSem.sem), maxConcurrentTypingDispatch-1)
	}

	// 2. HTTP pre-lease check: Signal typing request waiting before settings read must be rejected
	// if /api/signal/unpair runs before it acquires a lease.
	origBeforeSettings := testBeforeTypingSettingsRead
	settingsReached := make(chan struct{})
	releaseSettings := make(chan struct{})
	var settingsOnce sync.Once
	testBeforeTypingSettingsRead = func() {
		settingsOnce.Do(func() { close(settingsReached) })
		<-releaseSettings
	}
	t.Cleanup(func() { testBeforeTypingSettingsRead = origBeforeSettings })

	var sendCalls atomic.Int32
	ts := newTestServerWithOptions(t, APIOptions{
		UnpairSignal: func() error { return nil },
		SignalStatus: func() any { return map[string]any{"connected": false} },
		SendTypingTarget: func(_ context.Context, _ app.TypingTargetRequest) error {
			sendCalls.Add(1)
			return nil
		},
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551239999",
		Name:           "Signal Peer",
		SourcePlatform: "signal",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	respCh := make(chan map[string]any, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"signal:+15551239999","typing":true}`))
		if err != nil {
			errCh <- err
			return
		}
		var body map[string]any
		decErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if decErr != nil {
			errCh <- decErr
			return
		}
		respCh <- body
	}()

	select {
	case <-settingsReached:
	case <-time.After(time.Second):
		t.Fatal("/api/typing never reached pre-settings hook")
	}

	unpairResp, err := http.Post(ts.server.URL+"/api/signal/unpair", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	unpairResp.Body.Close()
	if unpairResp.StatusCode != http.StatusOK {
		t.Fatalf("unpair status = %d, want 200", unpairResp.StatusCode)
	}
	close(releaseSettings)

	select {
	case err := <-errCh:
		t.Fatal(err)
	case body := <-respCh:
		if body["sent"] != false || body["skipped"] != "unpaired" {
			t.Fatalf("pre-unpair typing response = %+v, want sent=false skipped=unpaired", body)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for /api/typing response")
	}
	if sendCalls.Load() != 0 {
		t.Fatalf("SendTypingTarget calls = %d, want 0", sendCalls.Load())
	}
}

func TestWhatsAppUnpairAndPhoneLogoutPairClearsWebCoordinatorRecords(t *testing.T) {
	t.Run("unpair route clears retained and in-flight whatsapp targets", func(t *testing.T) {
		var (
			mu              sync.Mutex
			clearReqs       []app.TypingTargetRequest
			inFlightEntered = make(chan struct{})
			releaseInFlight = make(chan struct{})
			enteredOnce     sync.Once
		)
		ts := newTestServerWithOptions(t, APIOptions{
			UnpairWhatsApp: func() error { return nil },
			WhatsAppStatus: func() any { return map[string]any{"connected": false, "paired": false} },
			SendTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
				if req.RemoteID == "whatsapp:15559990002@s.whatsapp.net" {
					enteredOnce.Do(func() { close(inFlightEntered) })
					<-releaseInFlight
				}
				return nil
			},
			ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
				mu.Lock()
				clearReqs = append(clearReqs, req)
				mu.Unlock()
				return nil
			},
		})
		for _, conv := range []*db.Conversation{
			{ConversationID: "whatsapp:15559990001@s.whatsapp.net", Name: "WA 1", SourcePlatform: "whatsapp", LastMessageTS: time.Now().UnixMilli()},
			{ConversationID: "whatsapp:15559990002@s.whatsapp.net", Name: "WA 2", SourcePlatform: "whatsapp", LastMessageTS: time.Now().UnixMilli()},
			{ConversationID: "signal:+15551234567", Name: "Signal", SourcePlatform: "signal", LastMessageTS: time.Now().UnixMilli()},
		} {
			if err := ts.store.UpsertConversation(conv); err != nil {
				t.Fatal(err)
			}
		}

		for _, convID := range []string{"whatsapp:15559990001@s.whatsapp.net", "signal:+15551234567"} {
			resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(fmt.Sprintf(`{"conversation_id":%q,"typing":true}`, convID)))
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				resp.Body.Close()
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || body["sent"] != true {
				t.Fatalf("typing %s status=%d body=%+v, want 200 sent=true", convID, resp.StatusCode, body)
			}
		}

		inFlightDone := make(chan error, 1)
		go func() {
			resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"whatsapp:15559990002@s.whatsapp.net","typing":true}`))
			if err != nil {
				inFlightDone <- err
				return
			}
			resp.Body.Close()
			inFlightDone <- nil
		}()
		select {
		case <-inFlightEntered:
		case <-time.After(time.Second):
			t.Fatal("in-flight WhatsApp start never entered SendTypingTarget")
		}

		resp, err := http.Post(ts.server.URL+"/api/whatsapp/unpair", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("whatsapp unpair status = %d, want 200", resp.StatusCode)
		}
		close(releaseInFlight)
		if err := <-inFlightDone; err != nil {
			t.Fatal(err)
		}

		resp, err = http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("opt-out status = %d, want 200", resp.StatusCode)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(clearReqs) != 1 || clearReqs[0].Platform != "signal" || clearReqs[0].RemoteID != "signal:+15551234567" {
			t.Fatalf("ClearTypingTarget after WhatsApp unpair = %+v, want only signal target", clearReqs)
		}
	})

	t.Run("pairing new account after phone logout clears retained whatsapp targets", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			path string
			body string
		}{
			{name: "pair-code", path: "/api/whatsapp/pair-code", body: `{"phone":"+15550009999"}`},
			{name: "unpaired-connect", path: "/api/whatsapp/connect", body: `{}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var (
					mu        sync.Mutex
					clearReqs []app.TypingTargetRequest
					paired    atomic.Bool
				)
				paired.Store(true)
				ts := newTestServerWithOptions(t, APIOptions{
					WhatsAppStatus: func() any {
						return map[string]any{"connected": paired.Load(), "paired": paired.Load()}
					},
					PairWhatsAppPhone: func(string) (string, error) { return "1234-5678", nil },
					ConnectWhatsApp:   func() error { return nil },
					SendTypingTarget:  func(_ context.Context, _ app.TypingTargetRequest) error { return nil },
					ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
						mu.Lock()
						clearReqs = append(clearReqs, req)
						mu.Unlock()
						return nil
					},
				})
				if err := ts.store.UpsertConversation(&db.Conversation{
					ConversationID: "whatsapp:15559990003@s.whatsapp.net",
					Name:           "WA Peer",
					SourcePlatform: "whatsapp",
					LastMessageTS:  time.Now().UnixMilli(),
				}); err != nil {
					t.Fatal(err)
				}

				resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"whatsapp:15559990003@s.whatsapp.net","typing":true}`))
				if err != nil {
					t.Fatal(err)
				}
				var typingBody map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&typingBody); err != nil {
					resp.Body.Close()
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK || typingBody["sent"] != true {
					t.Fatalf("typing status=%d body=%+v, want 200 sent=true", resp.StatusCode, typingBody)
				}

				// Simulate remote logout from phone without calling /api/whatsapp/unpair,
				// followed by initiating pairing for a new account.
				paired.Store(false)
				resp, err = http.Post(ts.server.URL+tc.path, "application/json", bytes.NewBufferString(tc.body))
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("%s status = %d, want 200", tc.path, resp.StatusCode)
				}

				resp, err = http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("opt-out status = %d, want 200", resp.StatusCode)
				}

				mu.Lock()
				got := append([]app.TypingTargetRequest(nil), clearReqs...)
				mu.Unlock()
				if len(got) != 0 {
					t.Fatalf("ClearTypingTarget after %s = %+v, want none", tc.name, got)
				}
			})
		}
	})

	t.Run("platform reset hook clears retained whatsapp targets on remote logout or pair success", func(t *testing.T) {
		var (
			mu        sync.Mutex
			clearReqs []app.TypingTargetRequest
			resetHook func(string)
		)
		ts := newTestServerWithOptions(t, APIOptions{
			SubscribeTypingPlatformReset: func(fn func(string)) {
				resetHook = fn
			},
			SendTypingTarget: func(_ context.Context, _ app.TypingTargetRequest) error { return nil },
			ClearTypingTarget: func(_ context.Context, req app.TypingTargetRequest) error {
				mu.Lock()
				clearReqs = append(clearReqs, req)
				mu.Unlock()
				return nil
			},
		})
		if resetHook == nil {
			t.Fatal("SubscribeTypingPlatformReset was not invoked")
		}
		if err := ts.store.UpsertConversation(&db.Conversation{
			ConversationID: "whatsapp:15559990004@s.whatsapp.net",
			Name:           "WA Hook Peer",
			SourcePlatform: "whatsapp",
			LastMessageTS:  time.Now().UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}

		resp, err := http.Post(ts.server.URL+"/api/typing", "application/json", bytes.NewBufferString(`{"conversation_id":"whatsapp:15559990004@s.whatsapp.net","typing":true}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("typing status = %d, want 200", resp.StatusCode)
		}

		resetHook("whatsapp")

		resp, err = http.Post(ts.server.URL+"/api/settings", "application/json", bytes.NewBufferString(`{"send_typing_indicators":false}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("opt-out status = %d, want 200", resp.StatusCode)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(clearReqs) != 0 {
			t.Fatalf("ClearTypingTarget after platform reset hook = %+v, want none", clearReqs)
		}
	})
}
