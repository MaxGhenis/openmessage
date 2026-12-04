package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEnsureConversation(t *testing.T) {
	t.Run("returns conversation target with bearer auth and extended timeout", func(t *testing.T) {
		var gotAuth string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api/new-conversation" {
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			gotAuth = r.Header.Get("Authorization")
			var req map[string]string
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if req["phone_number"] != "+15555550101" || req["recipient"] != "+15555550101" || req["platform"] != "sms" {
				t.Fatalf("payload = %v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"conversation_id": "0123456789abcdef0123456789abcdef",
				"name":            "Alex Rivera",
				"source_platform": "sms",
			})
		}))
		defer server.Close()

		client := NewClient(server.URL, "secret-token")
		if got := client.ensureConversationHTTP().Timeout; got < ensureConversationTimeout {
			t.Fatalf("ensureConversationHTTP().Timeout = %v, want >= %v", got, ensureConversationTimeout)
		}
		target, err := client.EnsureConversation(context.Background(), "+15555550101", "sms")
		if err != nil {
			t.Fatalf("EnsureConversation(): %v", err)
		}
		if gotAuth != "Bearer secret-token" {
			t.Fatalf("Authorization = %q, want Bearer secret-token", gotAuth)
		}
		if target.ConversationID != "0123456789abcdef0123456789abcdef" || target.Name != "Alex Rivera" || target.SourcePlatform != "sms" {
			t.Fatalf("target = %+v", target)
		}
	})

	t.Run("propagates typed HTTP ResponseError", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Google Messages returned no conversation ID", http.StatusBadGateway)
		}))
		defer server.Close()

		client := NewClient(server.URL, "secret-token")
		_, err := client.EnsureConversation(context.Background(), "+15555550101", "sms")
		respErr, ok := AsResponseError(err)
		if !ok || respErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("err = %v, want typed 502 ResponseError", err)
		}
	})

	t.Run("honors caller context cancellation", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		}))
		defer func() {
			close(release)
			server.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()
		client := NewClient(server.URL, "secret-token")
		_, err := client.EnsureConversation(ctx, "+15555550101", "sms")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("rejects empty conversation id", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"conversation_id": "   ",
				"name":            "Alex Rivera",
			})
		}))
		defer server.Close()

		client := &Client{BaseURL: server.URL, HTTP: &http.Client{Timeout: time.Second}, Token: "secret-token"}
		_, err := client.EnsureConversation(context.Background(), "+15555550101", "sms")
		if err == nil || !strings.Contains(err.Error(), "conversation_id") {
			t.Fatalf("err = %v, want missing conversation_id error", err)
		}
	})
}
