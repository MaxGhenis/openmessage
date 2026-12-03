package localapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEnsureConversation(t *testing.T) {
	t.Run("returns conversation target", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api/new-conversation" {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			var req map[string]string
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if req["phone_number"] != "+15105049554" || req["platform"] != "sms" {
				t.Fatalf("payload = %v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"conversation_id": "abc123def456",
				"name":            "David Charron",
			})
		}))
		defer server.Close()

		client := &Client{BaseURL: server.URL, HTTP: server.Client()}
		target, err := client.EnsureConversation(context.Background(), "+15105049554", "sms")
		if err != nil {
			t.Fatalf("EnsureConversation(): %v", err)
		}
		if target.ConversationID != "abc123def456" || target.Name != "David Charron" {
			t.Fatalf("target = %+v", target)
		}
	})

	t.Run("rejects empty conversation id", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"conversation_id": "",
				"name":            "David Charron",
			})
		}))
		defer server.Close()

		client := &Client{BaseURL: server.URL, HTTP: server.Client()}
		_, err := client.EnsureConversation(context.Background(), "+15105049554", "sms")
		if err == nil || !strings.Contains(err.Error(), "conversation_id") {
			t.Fatalf("err = %v, want missing conversation_id error", err)
		}
	})
}
