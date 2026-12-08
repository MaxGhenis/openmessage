package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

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
