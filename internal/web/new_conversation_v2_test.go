package web

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestNewConversationSMSRejectsEmptyGoogleConversationID(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(_ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "",
				Participants: []*gmproto.Participant{{
					FullName:        "David Charron",
					FormattedNumber: "+1 510-504-9554",
				}},
			},
		}, nil
	}

	ts := newTestServerWithOptions(t, APIOptions{
		Client: func() *client.Client { return &client.Client{} },
	})

	resp, err := http.Post(
		ts.server.URL+"/api/new-conversation",
		"application/json",
		strings.NewReader(`{"phone_number":"+15105049554","platform":"sms"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 502; body=%s", resp.StatusCode, raw)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "no conversation ID") {
		t.Fatalf("body = %q, want error mentioning no conversation ID", string(raw))
	}
	// Must never write an empty conversation_id row into legacy store.
	if conv, err := ts.store.GetConversation(""); err == nil && conv != nil {
		t.Fatalf("unexpected empty-ID conversation persisted in legacy store: %+v", conv)
	}
}

func TestNewConversationV2PrimarySMSEnsuresAndAcceptsOutboxSend(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(_ *client.Client, phone string) (*gmproto.GetOrCreateConversationResponse, error) {
		if phone != "+15105049554" {
			t.Fatalf("phone = %q, want +15105049554", phone)
		}
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "3105",
				Participants: []*gmproto.Participant{
					{
						IsMe: true,
						ID:   &gmproto.SmallInfo{Number: "+16506303657"},
					},
					{
						FullName:        "David Charron",
						FormattedNumber: "+1 510-504-9554",
						ID:              &gmproto.SmallInfo{Number: "+15105049554"},
					},
				},
			},
		}, nil
	}

	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	registry := &a3Registry{
		accountID: "google-primary",
		platform:  bridge.PlatformGoogle,
		online:    true,
		text:      &a3TextSender{},
		media:     a3MediaSender{},
	}
	service, err := messaging.NewMessageService(v2Store, registry, blobs, messaging.SystemClock{}, &a3IDs{})
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}

	ts := newV1RecorderHarness(t, APIOptions{
		V2Primary: true,
		V2: &V2Options{
			V2Store:  v2Store,
			Service:  service,
			Blobs:    blobs,
			Registry: registry,
		},
		Client: func() *client.Client { return &client.Client{} },
	})

	createReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/new-conversation",
		bytes.NewBufferString(`{"phone_number":"+15105049554","platform":"sms"}`),
	)
	createReq.Header.Set("Content-Type", "application/json")
	createResp := ts.do(t, createReq)
	defer createResp.Body.Close()

	if createResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(createResp.Body)
		t.Fatalf("new-conversation status = %d, want 200; body=%s", createResp.StatusCode, raw)
	}
	var created struct {
		ConversationID string `json:"conversation_id"`
		Name           string `json:"name"`
	}
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	wantV2ID := v2keys.DeriveID("conversation", "google-primary", "3105")
	if created.ConversationID != wantV2ID {
		t.Fatalf("conversation_id = %q, want v2 id %q", created.ConversationID, wantV2ID)
	}
	if created.Name != "David Charron" {
		t.Fatalf("name = %q, want David Charron", created.Name)
	}

	// Immediately submitting to /api/v1/outbox/messages with the returned v2 ID
	// must succeed in v2-primary mode.
	sendBody, _ := json.Marshal(map[string]any{
		"conversation_id": created.ConversationID,
		"body":            "See you at 6pm!",
		"idempotency_key": "new-sms-v2-send",
	})
	sendReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/v1/outbox/messages",
		bytes.NewReader(sendBody),
	)
	sendReq.Header.Set("Content-Type", "application/json")
	sendResp := ts.do(t, sendReq)
	defer sendResp.Body.Close()

	if sendResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(sendResp.Body)
		t.Fatalf("outbox submit status = %d, want 200; body=%s", sendResp.StatusCode, raw)
	}
	var submitted v1SubmissionResponse
	if err := json.NewDecoder(sendResp.Body).Decode(&submitted); err != nil {
		t.Fatal(err)
	}
	if submitted.OutboxID == "" {
		t.Fatalf("expected outbox_id, got %+v", submitted)
	}
}

func TestNewConversationV2PrimarySignalAndWhatsApp(t *testing.T) {
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	ts := newV1RecorderHarness(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store},
	})

	cases := []struct {
		platform string
		account  string
		remote   string
	}{
		{"signal", "signal-primary", "signal:+14155550777"},
		{"whatsapp", "whatsapp-primary", "whatsapp:14155550777@s.whatsapp.net"},
	}
	for _, tc := range cases {
		t.Run(tc.platform, func(t *testing.T) {
			req := httptest.NewRequest(
				http.MethodPost,
				"http://127.0.0.1/api/new-conversation",
				bytes.NewBufferString(`{"phone_number":"+14155550777","platform":"`+tc.platform+`"}`),
			)
			req.Header.Set("Content-Type", "application/json")
			resp := ts.do(t, req)
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
			}
			var got struct {
				ConversationID string `json:"conversation_id"`
				Name           string `json:"name"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			wantID := v2keys.DeriveID("conversation", tc.account, tc.remote)
			if got.ConversationID != wantID {
				t.Fatalf("conversation_id = %q, want %q", got.ConversationID, wantID)
			}
			conv, err := v2Store.GetConversation(got.ConversationID)
			if err != nil {
				t.Fatalf("v2Store.GetConversation(): %v", err)
			}
			if conv.RemoteConversationID != tc.remote {
				t.Fatalf("remote_conversation_id = %q, want %q", conv.RemoteConversationID, tc.remote)
			}
		})
	}
}
