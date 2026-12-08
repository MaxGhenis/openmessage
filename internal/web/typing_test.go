package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

	// Disable send_typing_indicators via POST /api/settings and verify /api/typing skips dispatch.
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
	if len(calls) != 1 {
		t.Fatalf("calls after opt-out = %+v, want no extra calls", calls)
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
