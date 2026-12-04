package web

import (
	"bytes"
	"context"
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
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestNewConversationSMSRejectsEmptyGoogleConversationID(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(ctx context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		if ctx == nil {
			t.Fatal("expected request context to be forwarded")
		}
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "",
				Participants: []*gmproto.Participant{{
					FullName:        "Alex Rivera",
					FormattedNumber: "+1 555-555-0101",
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
		strings.NewReader(`{"phone_number":"+15555550101","platform":"sms"}`),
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
	if conv, err := ts.store.GetConversation(""); err == nil && conv != nil {
		t.Fatalf("unexpected empty-ID conversation persisted in legacy store: %+v", conv)
	}
}

func TestNewConversationLegacySMSPreservesExistingRow(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(_ context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "3105",
			},
		}, nil
	}

	ts := newTestServerWithOptions(t, APIOptions{
		Client: func() *client.Client { return &client.Client{} },
	})
	if err := ts.store.UpsertConversation(&db.Conversation{
		ConversationID: "3105",
		Name:           "Existing Contact",
		Participants:   `[{"name":"Existing Contact","number":"+15555550101"}]`,
		LastMessageTS:  1700000000000,
		UnreadCount:    4,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed legacy conversation: %v", err)
	}

	resp, err := http.Post(
		ts.server.URL+"/api/new-conversation",
		"application/json",
		strings.NewReader(`{"phone_number":"+15555550101","platform":"sms"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, raw)
	}

	existing, err := ts.store.GetConversation("3105")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if existing.Name != "Existing Contact" || existing.UnreadCount != 4 || existing.LastMessageTS != 1700000000000 || !strings.Contains(existing.Participants, "+15555550101") {
		t.Fatalf("legacy conversation was overwritten: %+v", existing)
	}
}

func TestNewConversationV2PrimarySMSEnsuresAndAcceptsOutboxSend(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(ctx context.Context, _ *client.Client, phone string) (*gmproto.GetOrCreateConversationResponse, error) {
		if ctx == nil {
			t.Fatal("expected request context to be forwarded")
		}
		if phone != "+15555550101" {
			t.Fatalf("phone = %q, want +15555550101", phone)
		}
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "3105",
				Participants: []*gmproto.Participant{
					{
						IsMe: true,
						ID:   &gmproto.SmallInfo{Number: "+15555550199"},
					},
					{
						FullName:        "Alex Rivera",
						FormattedNumber: "+1 555-555-0101",
						ID:              &gmproto.SmallInfo{Number: "+15555550101"},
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
		bytes.NewBufferString(`{"phone_number":"+15555550101","platform":"sms"}`),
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
		SourcePlatform string `json:"source_platform"`
	}
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	wantV2ID := v2keys.DeriveID("conversation", "google-primary", "3105")
	if created.ConversationID != wantV2ID {
		t.Fatalf("conversation_id = %q, want v2 id %q", created.ConversationID, wantV2ID)
	}
	if created.Name != "Alex Rivera" || created.SourcePlatform != "sms" {
		t.Fatalf("created = %+v, want Alex Rivera / sms", created)
	}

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

func TestNewConversationV2PrimarySignalAndWhatsAppTypedTargets(t *testing.T) {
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
		name         string
		platform     string
		recipient    string
		account      string
		remote       string
		wantKind     sqlite.ConversationKind
		wantPeerKind sqlite.IdentityKind
		wantPeerVal  string
	}{
		{
			name:         "signal phone",
			platform:     "signal",
			recipient:    "+15555550103",
			account:      "signal-primary",
			remote:       "signal:+15555550103",
			wantKind:     sqlite.ConversationKindDirect,
			wantPeerKind: sqlite.IdentityKind("e164"),
			wantPeerVal:  "+15555550103",
		},
		{
			name:         "signal aci",
			platform:     "signal",
			recipient:    "signal:8f31e572-719f-4e4a-a77c-d5f4b8607ce6",
			account:      "signal-primary",
			remote:       "signal:8f31e572-719f-4e4a-a77c-d5f4b8607ce6",
			wantKind:     sqlite.ConversationKindDirect,
			wantPeerKind: sqlite.IdentityKind("signal_aci"),
			wantPeerVal:  "8f31e572-719f-4e4a-a77c-d5f4b8607ce6",
		},
		{
			name:      "signal group",
			platform:  "signal",
			recipient: "signal-group:group-alpha=",
			account:   "signal-primary",
			remote:    "signal-group:group-alpha=",
			wantKind:  sqlite.ConversationKindGroup,
		},
		{
			name:         "whatsapp phone uses e164 identity",
			platform:     "whatsapp",
			recipient:    "+15555550103",
			account:      "whatsapp-primary",
			remote:       "whatsapp:15555550103@s.whatsapp.net",
			wantKind:     sqlite.ConversationKindDirect,
			wantPeerKind: sqlite.IdentityKind("e164"),
			wantPeerVal:  "+15555550103",
		},
		{
			name:         "whatsapp lid",
			platform:     "whatsapp",
			recipient:    "whatsapp:999000111@lid",
			account:      "whatsapp-primary",
			remote:       "whatsapp:999000111@lid",
			wantKind:     sqlite.ConversationKindDirect,
			wantPeerKind: sqlite.IdentityKind("jid"),
			wantPeerVal:  "999000111@lid",
		},
		{
			name:      "whatsapp group",
			platform:  "whatsapp",
			recipient: "whatsapp:1203630000@g.us",
			account:   "whatsapp-primary",
			remote:    "whatsapp:1203630000@g.us",
			wantKind:  sqlite.ConversationKindGroup,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]string{
				"recipient": tc.recipient,
				"platform":  tc.platform,
			})
			req := httptest.NewRequest(
				http.MethodPost,
				"http://127.0.0.1/api/new-conversation",
				bytes.NewReader(body),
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
				SourcePlatform string `json:"source_platform"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if got.SourcePlatform != tc.platform {
				t.Fatalf("source_platform = %q, want %q", got.SourcePlatform, tc.platform)
			}
			wantID := v2keys.DeriveID("conversation", tc.account, tc.remote)
			if got.ConversationID != wantID {
				t.Fatalf("conversation_id = %q, want %q", got.ConversationID, wantID)
			}
			conv, err := v2Store.GetConversation(got.ConversationID)
			if err != nil {
				t.Fatalf("v2Store.GetConversation(): %v", err)
			}
			if conv.RemoteConversationID != tc.remote || conv.Kind != tc.wantKind {
				t.Fatalf("conv = %+v, want remote=%q kind=%q", conv, tc.remote, tc.wantKind)
			}
			if tc.wantPeerVal != "" {
				peers, err := v2Store.ListConversationPeerIdentities(tc.account, conv.ConversationID)
				if err != nil {
					t.Fatalf("ListConversationPeerIdentities(): %v", err)
				}
				if len(peers) != 1 || peers[0].Kind != tc.wantPeerKind || peers[0].CanonicalValue != tc.wantPeerVal {
					t.Fatalf("peers = %+v, want %q/%q", peers, tc.wantPeerKind, tc.wantPeerVal)
				}
			}
		})
	}
}

func TestNewConversationV2PrimaryIncompleteGoogleLocalFallbackNotSeededAsUsername(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(_ context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "5100",
				Participants: []*gmproto.Participant{{
					FullName:        "Local Format",
					FormattedNumber: "555-0104",
				}},
			},
		}, nil
	}

	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })

	ts := newV1RecorderHarness(t, APIOptions{
		V2Primary: true,
		V2:        &V2Options{V2Store: v2Store},
		Client:    func() *client.Client { return &client.Client{} },
	})

	// When Google returns only local-format "555-0104" AND the request itself is
	// also non-E.164, v2-primary must reject rather than create a peerless or
	// username-keyed Google thread.
	badReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/new-conversation",
		bytes.NewBufferString(`{"phone_number":"555-0104","platform":"sms"}`),
	)
	badReq.Header.Set("Content-Type", "application/json")
	badResp := ts.do(t, badReq)
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadGateway {
		raw, _ := io.ReadAll(badResp.Body)
		t.Fatalf("unverified local status = %d, want 502; body=%s", badResp.StatusCode, raw)
	}
	if _, err := v2Store.GetConversationByRemote("google-primary", "5100"); err == nil {
		t.Fatal("expected no v2 conversation persisted when no verified peer identity exists")
	}

	// When the request supplies canonical E.164 "+15555550104", the local-format
	// participant "555-0104" from Google must NOT suppress the E.164 fallback.
	goodReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/new-conversation",
		bytes.NewBufferString(`{"phone_number":"+15555550104","platform":"sms"}`),
	)
	goodReq.Header.Set("Content-Type", "application/json")
	goodResp := ts.do(t, goodReq)
	defer goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(goodResp.Body)
		t.Fatalf("e164 fallback status = %d, want 200; body=%s", goodResp.StatusCode, raw)
	}
	wantID := v2keys.DeriveID("conversation", "google-primary", "5100")
	peers, err := v2Store.ListConversationPeerIdentities("google-primary", wantID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 1 || peers[0].Kind != sqlite.IdentityKind("e164") || peers[0].CanonicalValue != "+15555550104" {
		t.Fatalf("peers = %+v, want single e164 +15555550104", peers)
	}

	// Contradicting roster for the same wire ID "5100" must return 409 Conflict
	// without mutating the stored conversation.
	conflictReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/new-conversation",
		bytes.NewBufferString(`{"phone_number":"+15555550109","platform":"sms"}`),
	)
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictResp := ts.do(t, conflictReq)
	defer conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		raw, _ := io.ReadAll(conflictResp.Body)
		t.Fatalf("conflict status = %d, want 409; body=%s", conflictResp.StatusCode, raw)
	}
}
