package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/localapi"
)

func daemonClientFor(t *testing.T, handler http.Handler) *localapi.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &localapi.Client{BaseURL: server.URL, HTTP: server.Client()}
}

func deadDaemonClient() *localapi.Client {
	return localapi.NewClient("http://127.0.0.1:1", "")
}

func v2DaemonHandler(t *testing.T, deliveryState string) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"v2_send": true, "v2_primary": true, "connected": true})
	})
	mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode new-conversation: %v", err)
		}
		if request["phone_number"] == "" {
			http.Error(w, `{"error":"phone_number is required"}`, http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"conversation_id": "11111111111111111111111111111111",
			"name":            request["phone_number"],
			"source_platform": request["platform"],
		})
	})
	mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode submission: %v", err)
		}
		if request["conversation_id"] == "" || request["idempotency_key"] == "" {
			t.Errorf("submission missing fields: %v", request)
		}
		json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "queued"})
	})
	mux.HandleFunc("/api/v1/outbox/out-1", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"outbox_id":         "out-1",
			"state":             deliveryState,
			"remote_message_id": "remote-9",
		})
	})
	return mux
}

func TestDaemonSendToConversationConfirmed(t *testing.T) {
	options := Options{V2Primary: true, Daemon: daemonClientFor(t, v2DaemonHandler(t, "confirmed"))}
	handler := daemonSendToConversationHandler(options)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"conversation_id": "conv-1",
		"message":         "hello",
		"idempotency_key": "key-123",
	}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success, got error result: %+v", result)
	}
	payload := structuredMap(t, result)
	if payload["ok"] != true {
		t.Fatalf("payload.ok = %v, want true", payload["ok"])
	}
	if payload["outbox_id"] != "out-1" {
		t.Fatalf("payload.outbox_id = %v", payload["outbox_id"])
	}
	if payload["idempotency_key"] != "key-123" {
		t.Fatalf("payload.idempotency_key = %v", payload["idempotency_key"])
	}
	if payload["remote_message_id"] != "remote-9" {
		t.Fatalf("payload.remote_message_id = %v", payload["remote_message_id"])
	}
}

func TestDaemonSendToConversationDaemonDown(t *testing.T) {
	options := Options{Daemon: deadDaemonClient()}
	handler := daemonSendToConversationHandler(options)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"conversation_id": "conv-1", "message": "hello"}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected error result when the daemon is down")
	}
	payload := structuredMap(t, result)
	message, _ := payload["error"].(string)
	if !strings.Contains(message, "isn't running") || !strings.Contains(message, "transportless") {
		t.Fatalf("daemon-down error is not actionable: %q", message)
	}
}

func TestDaemonSendToConversationDeterministicRejection(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"v2_send": true})
	})
	mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "conversation not found", http.StatusNotFound)
	})
	options := Options{Daemon: daemonClientFor(t, mux)}
	handler := daemonSendToConversationHandler(options)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"conversation_id": "missing", "message": "hello"}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected deterministic rejection to be an error result")
	}
	payload := structuredMap(t, result)
	message, _ := payload["error"].(string)
	if !strings.Contains(message, "send rejected by the app") {
		t.Fatalf("rejection message = %q", message)
	}
}

func TestDaemonSendToConversationAmbiguousSubmitIsNotAnErrorResult(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"v2_send": true})
	})
	mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("response writer does not support hijacking")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		conn.Close()
	})
	options := Options{Daemon: daemonClientFor(t, mux)}
	handler := daemonSendToConversationHandler(options)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"conversation_id": "conv-1",
		"message":         "hello",
		"idempotency_key": "replay-key",
	}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if result.IsError {
		t.Fatal("ambiguous submission must not be an error result (it invites a blind resend)")
	}
	payload := structuredMap(t, result)
	if payload["ambiguous"] != true {
		t.Fatalf("payload.ambiguous = %v, want true", payload["ambiguous"])
	}
	if payload["idempotency_key"] != "replay-key" {
		t.Fatalf("payload.idempotency_key = %v, want replay-key", payload["idempotency_key"])
	}
}

func TestDaemonSendToConversationLegacyDaemon(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"connected": true})
	})
	mux.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode legacy send: %v", err)
		}
		if request["conversation_id"] != "conv-legacy" {
			t.Errorf("legacy send conversation_id = %v", request["conversation_id"])
		}
		json.NewEncoder(w).Encode(map[string]any{"message_id": "msg-7", "status": "SUCCESS", "success": true})
	})
	options := Options{Daemon: daemonClientFor(t, mux)}
	handler := daemonSendToConversationHandler(options)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"conversation_id": "conv-legacy", "message": "hello"}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success, got error result: %+v", result)
	}
	payload := structuredMap(t, result)
	if payload["ok"] != true || payload["message_id"] != "msg-7" {
		t.Fatalf("legacy payload = %v", payload)
	}
}

func TestDaemonSendMessageResolvesPlatformsWithoutTransports(t *testing.T) {
	options := Options{Daemon: daemonClientFor(t, v2DaemonHandler(t, "confirmed"))}

	t.Run("whatsapp and signal typed recipients resolve canonical v2 ids via daemon", func(t *testing.T) {
		cases := []struct {
			name          string
			platform      string
			recipient     string
			wantEnsureArg string
			wantV2ID      string
		}{
			{
				name:          "whatsapp phone",
				platform:      "whatsapp",
				recipient:     "+15555550100",
				wantEnsureArg: "whatsapp:15555550100@s.whatsapp.net",
				wantV2ID:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
			{
				name:          "whatsapp lid",
				platform:      "whatsapp",
				recipient:     "whatsapp:999000111@lid",
				wantEnsureArg: "whatsapp:999000111@lid",
				wantV2ID:      "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			},
			{
				name:          "whatsapp group",
				platform:      "whatsapp",
				recipient:     "whatsapp:1203630000@g.us",
				wantEnsureArg: "whatsapp:1203630000@g.us",
				wantV2ID:      "cccccccccccccccccccccccccccccccc",
			},
			{
				name:          "signal aci",
				platform:      "signal",
				recipient:     "8f31e572-719f-4e4a-a77c-d5f4b8607ce6",
				wantEnsureArg: "signal:8f31e572-719f-4e4a-a77c-d5f4b8607ce6",
				wantV2ID:      "dddddddddddddddddddddddddddddddd",
			},
			{
				name:          "signal group",
				platform:      "signal",
				recipient:     "signal-group:group-alpha=",
				wantEnsureArg: "signal-group:group-alpha=",
				wantV2ID:      "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotEnsureRecipient, gotEnsurePlatform, submittedConvID string
				mux := http.NewServeMux()
				mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(map[string]any{"v2_send": true, "v2_primary": true, "connected": true})
				})
				mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
					var req map[string]string
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode new-conversation: %v", err)
					}
					gotEnsureRecipient = req["recipient"]
					gotEnsurePlatform = req["platform"]
					json.NewEncoder(w).Encode(map[string]any{
						"conversation_id": tc.wantV2ID,
						"name":            tc.name,
						"source_platform": tc.platform,
					})
				})
				mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
					var req map[string]any
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode submission: %v", err)
					}
					submittedConvID, _ = req["conversation_id"].(string)
					if submittedConvID != tc.wantV2ID {
						http.Error(w, "raw remote ID rejected", http.StatusNotFound)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "queued"})
				})
				mux.HandleFunc("/api/v1/outbox/out-1", func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "confirmed"})
				})

				h := daemonSendMessageHandler(Options{Daemon: daemonClientFor(t, mux)})
				req := mcp.CallToolRequest{}
				req.Params.Arguments = map[string]any{
					"recipient": tc.recipient,
					"platform":  tc.platform,
					"message":   "hi",
				}
				result, err := h(context.Background(), req)
				if err != nil {
					t.Fatalf("handler: %v", err)
				}
				if result.IsError {
					t.Fatalf("expected success, got %+v", result)
				}
				if gotEnsureRecipient != tc.wantEnsureArg || gotEnsurePlatform != tc.platform {
					t.Fatalf("ensure = (%q, %q), want (%q, %q)", gotEnsureRecipient, gotEnsurePlatform, tc.wantEnsureArg, tc.platform)
				}
				if submittedConvID != tc.wantV2ID {
					t.Fatalf("submitted conversation_id = %q, want %q", submittedConvID, tc.wantV2ID)
				}
			})
		}
	})

	t.Run("sms resolves mode-incompatible cached legacy id through daemon in v2-primary mode", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("create db: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "2655",
			Name:           "Alex Rivera",
			Participants:   `[{"name":"Alex Rivera","number":"+15555550101"}]`,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("seed legacy sms conversation: %v", err)
		}
		const canonicalV2ID = "0123456789abcdef0123456789abcdef"
		var submittedConvID string
		var ensured bool
		mux := http.NewServeMux()
		mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"v2_send": true, "v2_primary": true, "connected": true})
		})
		mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
			ensured = true
			json.NewEncoder(w).Encode(map[string]any{"conversation_id": canonicalV2ID, "name": "Alex Rivera", "source_platform": "sms"})
		})
		mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			submittedConvID, _ = req["conversation_id"].(string)
			json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "queued"})
		})
		mux.HandleFunc("/api/v1/outbox/out-1", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "confirmed"})
		})

		h := daemonSendMessageHandler(Options{Daemon: daemonClientFor(t, mux), Reads: store})
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"recipient": "+15555550101", "message": "hi"}
		result, err := h(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if result.IsError {
			t.Fatalf("expected success, got %+v", result)
		}
		if !ensured || submittedConvID != canonicalV2ID {
			t.Fatalf("ensured=%v submittedConvID=%q, want true/%q", ensured, submittedConvID, canonicalV2ID)
		}
	})

	t.Run("empty daemon ensure response sends zero outbox requests", func(t *testing.T) {
		sendCalls := 0
		mux := http.NewServeMux()
		mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"v2_send": true, "v2_primary": true, "connected": true})
		})
		mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"conversation_id": "", "name": "Empty"})
		})
		mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
			sendCalls++
			json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "queued"})
		})

		h := daemonSendMessageHandler(Options{Daemon: daemonClientFor(t, mux)})
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"recipient": "+15555550101", "platform": "whatsapp", "message": "hi"}
		result, err := h(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !result.IsError {
			t.Fatalf("expected error on empty conversation_id, got %+v", result)
		}
		if sendCalls != 0 {
			t.Fatalf("sendCalls = %d, want 0", sendCalls)
		}
	})

	t.Run("non-canonical daemon ensure response in v2-primary mode sends zero outbox requests", func(t *testing.T) {
		sendCalls := 0
		mux := http.NewServeMux()
		mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"v2_send": true, "v2_primary": true, "connected": true})
		})
		mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"conversation_id": "2655", "name": "Pre-PR Daemon Legacy ID"})
		})
		mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
			sendCalls++
			json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "queued"})
		})

		h := daemonSendMessageHandler(Options{Daemon: daemonClientFor(t, mux)})
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"recipient": "+15555550101", "platform": "whatsapp", "message": "hi"}
		result, err := h(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !result.IsError {
			t.Fatalf("expected error on non-canonical conversation_id in v2-primary mode, got %+v", result)
		}
		if sendCalls != 0 {
			t.Fatalf("sendCalls = %d, want 0", sendCalls)
		}
	})

	t.Run("sms without existing conversation creates via daemon", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("create db: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		const wantNewV2ID = "22222222222222222222222222222222"
		var submittedConvID string
		mux := http.NewServeMux()
		mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"v2_send": true, "v2_primary": true, "connected": true})
		})
		mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
			var req map[string]string
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode new-conversation: %v", err)
			}
			if req["phone_number"] != "+16505550100" || req["platform"] != "sms" {
				t.Errorf("new-conversation payload = %v", req)
			}
			json.NewEncoder(w).Encode(map[string]any{"conversation_id": wantNewV2ID, "name": "New Contact"})
		})
		mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode submission: %v", err)
			}
			submittedConvID, _ = req["conversation_id"].(string)
			json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "queued"})
		})
		mux.HandleFunc("/api/v1/outbox/out-1", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "confirmed"})
		})
		handler := daemonSendMessageHandler(Options{
			Daemon: daemonClientFor(t, mux),
			Reads:  store,
		})

		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{
			"recipient": "+16505550100",
			"message":   "hi",
		}
		result, err := handler(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if result.IsError {
			t.Fatalf("expected brand-new SMS send to succeed via daemon /api/new-conversation, got %+v", result)
		}
		if submittedConvID != wantNewV2ID {
			t.Fatalf("submitted conversation_id = %q, want %s", submittedConvID, wantNewV2ID)
		}
	})

	t.Run("sms never matches digits straddling two participant numbers", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("create db: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		// Concatenated participant digits are 1650555010|0123456789, which
		// contains the target 6505550100 straddling the two numbers — yet
		// neither participant is the target line. A substring match over
		// joined digits would send to this wrong conversation.
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "conv-straddle",
			Name:           "Wrong people",
			Participants:   `[{"name":"A","number":"+1650555010"},{"name":"B","number":"+0123456789"}]`,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("seed conversation: %v", err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"v2_send": true, "v2_primary": true, "connected": true})
		})
		mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"not connected"}`, http.StatusServiceUnavailable)
		})
		mux.HandleFunc("/api/v1/outbox/messages", func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("must not send to straddling conversation")
			http.Error(w, "unexpected", http.StatusInternalServerError)
		})
		handler := daemonSendMessageHandler(Options{
			Daemon: daemonClientFor(t, mux),
			Reads:  store,
		})

		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{
			"recipient": "+16505550100",
			"message":   "hi",
		}
		result, err := handler(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !result.IsError {
			t.Fatal("straddling digit sequence must not resolve to a conversation")
		}
	})

	t.Run("sms with existing conversation", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("create db: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "conv-1",
			Name:           "Alice",
			Participants:   `[{"name":"Alice","number":"+1 (650) 555-0100"}]`,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("seed conversation: %v", err)
		}
		withReads := options
		withReads.Reads = store
		handler := daemonSendMessageHandler(withReads)

		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{
			"recipient": "6505550100",
			"message":   "hi",
		}
		result, err := handler(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if result.IsError {
			t.Fatalf("expected success via existing conversation, got %+v", result)
		}
		payload := structuredMap(t, result)
		if payload["ok"] != true {
			t.Fatalf("payload = %v", payload)
		}
	})

	// Every direct chat lists your own number, so a note to yourself must not
	// go to the newest chat that lists it. Stored chats don't always flag your
	// own number, and when Google can't say which chat it is, nothing is sent.
	for _, mode := range []struct {
		name       string
		status     map[string]any
		bobID      string
		sendPath   string
		accepted   map[string]any
		wantSelfID string
	}{
		{"v2", map[string]any{"v2_send": true, "v2_primary": true, "connected": true}, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "/api/v1/outbox/messages", map[string]any{"outbox_id": "out-1", "state": "queued"}, "33333333333333333333333333333333"},
		{"v2 sending, legacy reads", map[string]any{"v2_send": true, "v2_primary": false, "connected": true}, "bob-legacy", "/api/v1/outbox/messages", map[string]any{"outbox_id": "out-1", "state": "queued"}, "self-legacy"},
		{"legacy", map[string]any{"connected": true}, "bob-legacy", "/api/send", map[string]any{"message_id": "sent-1"}, "self-legacy"},
	} {
		for _, owner := range []struct{ name, participant string }{
			{"flagged", `{"name":"Me","number":"+15550009999","is_me":true}`},
			{"unflagged", `{"name":"Me","number":"+15550009999"}`},
		} {
			for _, lookupFails := range []bool{false, true} {
				name := "sms to your own number asks Google, not another person's chat (" + mode.name + ", owner " + owner.name
				if lookupFails {
					name += ", Google can't say"
				}
				t.Run(name+")", func(t *testing.T) {
					store, err := db.New(":memory:")
					if err != nil {
						t.Fatalf("create db: %v", err)
					}
					t.Cleanup(func() { store.Close() })
					if err := store.UpsertConversation(&db.Conversation{
						ConversationID: mode.bobID,
						Name:           "Bob",
						Participants:   `[{"name":"Bob","number":"+15550000001"},` + owner.participant + `]`,
						SourcePlatform: "sms",
					}); err != nil {
						t.Fatalf("seed Bob's chat: %v", err)
					}
					var asked, sentTo []string
					mux := http.NewServeMux()
					mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
						json.NewEncoder(w).Encode(mode.status)
					})
					mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
						var req map[string]string
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Errorf("decode new-conversation: %v", err)
						}
						asked = append(asked, req["phone_number"])
						if lookupFails {
							http.Error(w, `{"error":"not connected"}`, http.StatusServiceUnavailable)
							return
						}
						json.NewEncoder(w).Encode(map[string]any{"conversation_id": mode.wantSelfID, "name": "Me"})
					})
					for _, path := range []string{"/api/v1/outbox/messages", "/api/send"} {
						mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
							var req map[string]any
							if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
								t.Errorf("decode send: %v", err)
							}
							id, _ := req["conversation_id"].(string)
							sentTo = append(sentTo, path+" "+id)
							if path != mode.sendPath {
								http.Error(w, "unexpected send path", http.StatusInternalServerError)
								return
							}
							json.NewEncoder(w).Encode(mode.accepted)
						})
					}
					mux.HandleFunc("/api/v1/outbox/out-1", func(w http.ResponseWriter, r *http.Request) {
						json.NewEncoder(w).Encode(map[string]any{"outbox_id": "out-1", "state": "confirmed"})
					})
					handler := daemonSendMessageHandler(Options{Daemon: daemonClientFor(t, mux), Reads: store})
					req := mcp.CallToolRequest{}
					req.Params.Arguments = map[string]any{"recipient": "+15550009999", "message": "note to self"}
					result, err := handler(context.Background(), req)
					if err != nil {
						t.Fatalf("handler: %v", err)
					}
					if strings.Join(asked, ",") != "+15550009999" {
						t.Fatalf("asked Google for %q, want +15550009999 once", asked)
					}
					if lookupFails {
						if !result.IsError || len(sentTo) != 0 {
							t.Fatalf("IsError=%v, sent %q; want an error and nothing sent (Bob's chat is %q)", result.IsError, sentTo, mode.bobID)
						}
						return
					}
					if result.IsError {
						t.Fatalf("send failed: %+v", result)
					}
					if want := mode.sendPath + " " + mode.wantSelfID; strings.Join(sentTo, ",") != want {
						t.Fatalf("sent %q, want only %q (Bob's chat is %q)", sentTo, want, mode.bobID)
					}
				})
			}
		}
	}
}

func TestDaemonSendGroupMessageAlwaysDirectsToApp(t *testing.T) {
	handler := daemonSendGroupMessageHandler()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"phone_numbers": []any{"+15551", "+15552"}, "message": "hi"}
	result, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected group creation to be refused in client mode")
	}
}

func TestDaemonReactToMessage(t *testing.T) {
	t.Run("routes through the app", func(t *testing.T) {
		reacted := false
		mux := http.NewServeMux()
		mux.HandleFunc("/api/react", func(w http.ResponseWriter, r *http.Request) {
			reacted = true
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode react: %v", err)
			}
			if request["message_id"] != "msg-1" || request["emoji"] != "👍" {
				t.Errorf("react payload = %v", request)
			}
			json.NewEncoder(w).Encode(map[string]any{"success": true})
		})
		options := Options{Daemon: daemonClientFor(t, mux)}
		handler := daemonReactToMessageHandler(options)

		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"message_id": "msg-1", "emoji": "👍"}
		result, err := handler(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if result.IsError {
			t.Fatalf("expected success, got %+v", result)
		}
		if !reacted {
			t.Fatal("daemon /api/react was never called")
		}
	})

	t.Run("daemon down", func(t *testing.T) {
		options := Options{Daemon: deadDaemonClient()}
		handler := daemonReactToMessageHandler(options)
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"message_id": "msg-1", "emoji": "👍"}
		result, err := handler(context.Background(), req)
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !result.IsError {
			t.Fatal("expected error result when the daemon is down")
		}
	})
}

func TestDaemonGetStatus(t *testing.T) {
	t.Run("daemon reachable serves daemon truth", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"connected":  true,
				"v2_primary": true,
				"v2_send":    true,
				"whatsapp":   map[string]any{"connected": true, "paired": true},
			})
		})
		a := testApp(t)
		options := Options{Reads: a.Store, Daemon: daemonClientFor(t, mux)}
		handler := daemonGetStatusHandler(a, options)

		result, err := handler(context.Background(), mcp.CallToolRequest{})
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if result.IsError {
			t.Fatalf("expected success, got %+v", result)
		}
		payload := structuredMap(t, result)
		if payload["daemon_reachable"] != true || payload["mcp_mode"] != "client" {
			t.Fatalf("payload = %v", payload)
		}
		text := resultText(t, result)
		if !strings.Contains(text, "RUNNING") || !strings.Contains(text, "WhatsApp: connected=true") {
			t.Fatalf("status text = %q", text)
		}
	})

	t.Run("answering-but-erroring daemon is not reported as closed", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "control token rejected", http.StatusUnauthorized)
		})
		a := testApp(t)
		options := Options{Reads: a.Store, Daemon: daemonClientFor(t, mux)}
		handler := daemonGetStatusHandler(a, options)

		result, err := handler(context.Background(), mcp.CallToolRequest{})
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		payload := structuredMap(t, result)
		if payload["daemon_reachable"] != true {
			t.Fatalf("payload = %v", payload)
		}
		text := resultText(t, result)
		if strings.Contains(text, "NOT RUNNING") {
			t.Fatalf("an answering daemon must not be reported as closed: %q", text)
		}
		if !strings.Contains(text, "ANSWERING but status unavailable") {
			t.Fatalf("status text = %q", text)
		}
	})

	t.Run("daemon down reports local-only mode", func(t *testing.T) {
		a := testApp(t)
		options := Options{Reads: a.Store, Daemon: deadDaemonClient()}
		handler := daemonGetStatusHandler(a, options)

		result, err := handler(context.Background(), mcp.CallToolRequest{})
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
		if result.IsError {
			t.Fatalf("status must not be an error result when the app is closed, got %+v", result)
		}
		payload := structuredMap(t, result)
		if payload["daemon_reachable"] != false {
			t.Fatalf("payload = %v", payload)
		}
		text := resultText(t, result)
		if !strings.Contains(text, "NOT RUNNING") {
			t.Fatalf("status text = %q", text)
		}
	})
}
