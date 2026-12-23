package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2wire"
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
	var payload struct {
		ConversationID string   `json:"conversation_id"`
		IsGroup        *bool    `json:"is_group"`
		ExpectedPeers  []string `json:"expected_peers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode /api/new-conversation response: %v", err)
	}
	if payload.ConversationID != "3105" || payload.IsGroup == nil || *payload.IsGroup || len(payload.ExpectedPeers) != 1 || payload.ExpectedPeers[0] != "+15555550101" {
		t.Fatalf("/api/new-conversation payload = %+v, want conversation_id=3105 is_group=false expected_peers=[+15555550101]", payload)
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
		media:     &a3MediaSender{},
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

func TestNewConversationV2PrimaryEmptyGoogleParticipantsRequiresE164Fallback(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(_ context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "5100",
				Participants: []*gmproto.Participant{{
					FullName: "Self",
					IsMe:     true,
					ID:       &gmproto.SmallInfo{Number: "+15555550100"},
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

	// When Google returns no usable peer participants AND the request itself is
	// non-E.164, v2-primary must reject rather than create a peerless or
	// guessed Google thread.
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

	// When Google returns no peer participants and the request supplies
	// canonical E.164 "+15555550104", the E.164 fallback seeds cleanly.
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

func TestNewConversationAcceptsUppercaseWhatsAppDomainAndFailsClosedOnAmbiguousLocalGoogleID(t *testing.T) {
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })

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

	// 1. Uppercase WhatsApp phone domain must still normalize cleanly to HTTP 200.
	waReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/new-conversation",
		bytes.NewBufferString(`{"phone_number":"15555550105@S.WHATSAPP.NET","platform":"whatsapp"}`),
	)
	waReq.Header.Set("Content-Type", "application/json")
	waResp := ts.do(t, waReq)
	defer waResp.Body.Close()
	if waResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(waResp.Body)
		t.Fatalf("uppercase whatsapp status = %d, want 200; body=%s", waResp.StatusCode, raw)
	}
	wantWAID := v2keys.DeriveID("conversation", "whatsapp-primary", "whatsapp:15555550105@s.whatsapp.net")
	waPeers, err := v2Store.ListConversationPeerIdentities("whatsapp-primary", wantWAID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(wa): %v", err)
	}
	if len(waPeers) != 1 || waPeers[0].Kind != sqlite.IdentityKind("e164") || waPeers[0].CanonicalValue != "+15555550105" {
		t.Fatalf("wa peers = %+v, want e164 +15555550105", waPeers)
	}

	// 2. Ambiguous dual-format Google participants — both 7-digit local
	// ("555-0104") and 4-digit national ("1234" alongside "+6901234"), plus
	// whitespace ID.Number — must fail closed (HTTP 502, 0 writes).
	for _, tc := range []struct {
		name string
		conv *gmproto.Conversation
	}{
		{
			name: "7-digit local with E.164 FormattedNumber",
			conv: &gmproto.Conversation{
				ConversationID: "5102",
				Participants: []*gmproto.Participant{{
					FullName:        "Ambiguous Local",
					ID:              &gmproto.SmallInfo{Number: "555-0104"},
					FormattedNumber: "+15555550104",
				}},
			},
		},
		{
			name: "4-digit national with E.164 FormattedNumber",
			conv: &gmproto.Conversation{
				ConversationID: "5103",
				Participants: []*gmproto.Participant{{
					FullName:        "Tokelau Local",
					ID:              &gmproto.SmallInfo{Number: "1234"},
					FormattedNumber: "+6901234",
				}},
			},
		},
		{
			name: "whitespace ID.Number with E.164 FormattedNumber",
			conv: &gmproto.Conversation{
				ConversationID: "5104",
				Participants: []*gmproto.Participant{{
					FullName:        "Whitespace ID",
					ID:              &gmproto.SmallInfo{Number: "   "},
					FormattedNumber: "+15555550104",
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getOrCreateGoogleConversationWeb = func(_ context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
				return &gmproto.GetOrCreateConversationResponse{
					Status:       gmproto.GetOrCreateConversationResponse_SUCCESS,
					Conversation: tc.conv,
				}, nil
			}
			ambigReq := httptest.NewRequest(
				http.MethodPost,
				"http://127.0.0.1/api/new-conversation",
				bytes.NewBufferString(`{"phone_number":"+15555550104","platform":"sms"}`),
			)
			ambigReq.Header.Set("Content-Type", "application/json")
			ambigResp := ts.do(t, ambigReq)
			defer ambigResp.Body.Close()
			if ambigResp.StatusCode != http.StatusBadGateway {
				raw, _ := io.ReadAll(ambigResp.Body)
				t.Fatalf("%s status = %d, want 502; body=%s", tc.name, ambigResp.StatusCode, raw)
			}
			if _, err := v2Store.GetConversationByRemote("google-primary", tc.conv.GetConversationID()); err == nil {
				t.Fatalf("expected no v2 conversation persisted for %s", tc.name)
			}
		})
	}
	if convs, err := v2Store.ListConversationsByRecency("google-primary"); err != nil || len(convs) != 0 {
		t.Fatalf("google conversations after rejected probes = (%+v, %v), want 0", convs, err)
	}

	// 2b. Blank direct provider participant fallback must NOT reactivate a
	// displaced direct row (creates a fresh row instead, leaving displaced untouched).
	dispConv, err := v2wire.EnsureConversation(v2Store, v2wire.ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "5099",
		Title:                "Displaced Direct",
		Participants:         []v2wire.ParticipantSeed{{Raw: "+15555550107", Name: "Displaced Direct"}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(dispConv): %v", err)
	}
	if _, err := v2Store.DisplaceConversationRemoteID("google-primary", "5099", 2000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(5099): %v", err)
	}
	getOrCreateGoogleConversationWeb = func(_ context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "5105",
				Participants:   []*gmproto.Participant{{FullName: "Blank Peer"}},
			},
		}, nil
	}
	blankReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/new-conversation",
		bytes.NewBufferString(`{"phone_number":"+15555550107","platform":"sms"}`),
	)
	blankReq.Header.Set("Content-Type", "application/json")
	blankResp := ts.do(t, blankReq)
	defer blankResp.Body.Close()
	if blankResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(blankResp.Body)
		t.Fatalf("blank peer fallback status = %d, want 200; body=%s", blankResp.StatusCode, raw)
	}
	freshConv, err := v2Store.GetConversationByRemote("google-primary", "5105")
	if err != nil {
		t.Fatalf("GetConversationByRemote(5105): %v", err)
	}
	if freshConv.ConversationID == dispConv.ConversationID {
		t.Fatalf("blank direct fallback reactivated displaced row %q", dispConv.ConversationID)
	}
	stillDisp, err := v2Store.GetConversation(dispConv.ConversationID)
	if err != nil || !strings.HasPrefix(stillDisp.RemoteConversationID, sqlite.DisplacedRemoteIDPrefix) {
		t.Fatalf("dispConv = (%+v, %v), want still displaced", stillDisp, err)
	}

	// 3. Canonical E.164 Google participant seeds e164:+15555550104, passes
	// CheckGoogleSendTarget, and survives both live Conversation snapshot
	// projection AND live incoming Message projection with zero displacement.
	googleConv := &gmproto.Conversation{
		ConversationID: "5101",
		Participants: []*gmproto.Participant{
			{
				FullName: "Local Self",
				IsMe:     true,
				ID:       &gmproto.SmallInfo{Number: "555-0109"},
			},
			{
				FullName: "Short National Self",
				IsMe:     true,
				ID:       &gmproto.SmallInfo{Number: "1234"},
			},
			{
				FullName:        "Taylor Morgan",
				ID:              &gmproto.SmallInfo{Number: "+15555550104"},
				FormattedNumber: "(555) 555-0104",
			},
		},
	}
	getOrCreateGoogleConversationWeb = func(_ context.Context, _ *client.Client, _ string) (*gmproto.GetOrCreateConversationResponse, error) {
		return &gmproto.GetOrCreateConversationResponse{
			Status:       gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: googleConv,
		}, nil
	}
	smsReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1/api/new-conversation",
		bytes.NewBufferString(`{"phone_number":"+15555550104","platform":"sms"}`),
	)
	smsReq.Header.Set("Content-Type", "application/json")
	smsResp := ts.do(t, smsReq)
	defer smsResp.Body.Close()
	if smsResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(smsResp.Body)
		t.Fatalf("sms status = %d, want 200; body=%s", smsResp.StatusCode, raw)
	}
	wantSMSID := v2keys.DeriveID("conversation", "google-primary", "5101")
	smsPeers, err := v2Store.ListConversationPeerIdentities("google-primary", wantSMSID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(sms): %v", err)
	}
	if len(smsPeers) != 1 || smsPeers[0].Kind != sqlite.IdentityKind("e164") || smsPeers[0].CanonicalValue != "+15555550104" {
		t.Fatalf("sms peers = %+v, want e164 +15555550104", smsPeers)
	}
	selfIDs, err := v2Store.ListSelfIdentities("google-primary")
	if err != nil {
		t.Fatalf("ListSelfIdentities(): %v", err)
	}
	for _, selfID := range selfIDs {
		if selfID.CanonicalValue == "555-0109" || selfID.CanonicalValue == "1234" {
			t.Fatalf("local-format or short self address %+v must not be stored as an account-wide self identity", selfID)
		}
	}
	targetCheck := ingest.CheckGoogleSendTarget("google-primary", bridge.ConversationRef{
		RemoteID: "5101",
		Kind:     string(sqlite.ConversationKindDirect),
		Peers: []bridge.IdentityRef{{
			Kind:      string(smsPeers[0].Kind),
			Canonical: smsPeers[0].CanonicalValue,
		}},
	}, googleConv)
	if targetCheck.Contradicts || targetCheck.Shared != 1 {
		t.Fatalf("CheckGoogleSendTarget() = %+v, want Contradicts=false Shared=1", targetCheck)
	}

	msgRepo, err := sqlite.NewMessageRepository(v2Store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	reactRepo, err := sqlite.NewReactionRepository(v2Store, time.Now)
	if err != nil {
		t.Fatalf("NewReactionRepository(): %v", err)
	}
	counters := &ingest.Counters{}
	worker, err := ingest.NewWorker(ingest.WorkerConfig{
		Store:     v2Store,
		Messages:  msgRepo,
		Reactions: reactRepo,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Decoders: []ingest.DecoderRegistration{{
			Codec:    ingest.GoogleCodec,
			Platform: bridge.PlatformGoogle,
			Decoder:  ingest.NewGoogleDecoder(counters),
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker(): %v", err)
	}
	sink, err := ingest.NewSink(ingest.SinkConfig{
		Messages: msgRepo,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatalf("NewSink(): %v", err)
	}
	workerCtx, stopWorker := context.WithCancel(context.Background())
	workerDone := make(chan error, 1)
	go func() { workerDone <- worker.Run(workerCtx) }()
	t.Cleanup(func() {
		stopWorker()
		<-workerDone
	})

	now := time.Now()
	liveConv := &gmproto.Conversation{
		ConversationID: "5101",
		Name:           "Taylor Morgan Live",
		Participants:   googleConv.Participants,
	}
	convRec, err := ingest.GoogleConversationRecord("google-primary", 1, liveConv, now)
	if err != nil {
		t.Fatalf("GoogleConversationRecord(): %v", err)
	}
	if err := sink.AppendIngress(context.Background(), convRec); err != nil {
		t.Fatalf("AppendIngress(conv): %v", err)
	}
	msgRec, err := ingest.GoogleMessageRecord("google-primary", 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "gm-live-5101-1",
			ConversationID: "5101",
			Timestamp:      now.Add(time.Second).UnixMicro(),
			ParticipantID:  "p-5101",
			SenderParticipant: &gmproto.Participant{
				FullName:        "Taylor Morgan",
				ID:              &gmproto.SmallInfo{Number: "+15555550104"},
				FormattedNumber: "(555) 555-0104",
			},
			MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "hello from e164"},
				},
			}},
		},
	}, now.Add(time.Second))
	if err != nil {
		t.Fatalf("GoogleMessageRecord(): %v", err)
	}
	if err := sink.AppendIngress(context.Background(), msgRec); err != nil {
		t.Fatalf("AppendIngress(msg): %v", err)
	}
	// Wait for BOTH the conversation snapshot (title update) and the incoming
	// message to project cleanly.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := counters.Snapshot("google-primary")
		conv, convErr := v2Store.GetConversation(wantSMSID)
		if snap.DecodedEvents >= 2 && snap.Projected >= 1 && convErr == nil && conv.Title == "Taylor Morgan Live" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	snap := counters.Snapshot("google-primary")
	if snap.DecodedEvents < 2 || snap.Projected < 1 || snap.Quarantined != 0 {
		t.Fatalf("ingest counters = %+v, want DecodedEvents>=2 Projected>=1 Quarantined=0", snap)
	}
	convs, err := v2Store.ListConversationsByRecency("google-primary")
	if err != nil {
		t.Fatalf("ListConversationsByRecency(): %v", err)
	}
	got5101, err := v2Store.GetConversationByRemote("google-primary", "5101")
	if err != nil {
		t.Fatalf("GetConversationByRemote(5101): %v", err)
	}
	if len(convs) != 3 || got5101.ConversationID != wantSMSID || got5101.RemoteConversationID != "5101" || got5101.Title != "Taylor Morgan Live" {
		t.Fatalf("conversations after live projection = (%+v, got5101=%+v), want undisplaced %q bound to 5101 with updated snapshot title and no extra rows", convs, got5101, wantSMSID)
	}
	msgs, err := msgRepo.ListMessagesByConversation(context.Background(), wantSMSID, 0, "", 10)
	if err != nil {
		t.Fatalf("ListMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 || msgs[0].Body != "hello from e164" {
		t.Fatalf("messages on seeded row = %+v, want 1 live incoming message", msgs)
	}
}

// A new number's first attempt can fail after the phone made the chat. Google's
// own line then arrives and stores the chat with nobody in it. The next attempt
// must return that chat, and a message to it must go out to the person.
func TestNewConversationV2PrimaryAddsThePersonToAChatStoredWithNobody(t *testing.T) {
	h := newA3Harness(t, true)
	phone := &gmproto.Conversation{
		ConversationID: "3105",
		Participants: []*gmproto.Participant{
			{IsMe: true, ID: &gmproto.SmallInfo{Number: "+15555550199"}},
			{FullName: "Alex Rivera", ID: &gmproto.SmallInfo{Number: "+15555550101"}},
		},
	}
	lookupErr := errors.New("HTTP 401: invalid authentication credentials")
	prev := getOrCreateGoogleConversationWeb
	t.Cleanup(func() { getOrCreateGoogleConversationWeb = prev })
	getOrCreateGoogleConversationWeb = func(context.Context, *client.Client, string) (*gmproto.GetOrCreateConversationResponse, error) {
		if lookupErr != nil {
			return nil, lookupErr
		}
		return &gmproto.GetOrCreateConversationResponse{Conversation: phone}, nil
	}
	h.handler = APIHandlerWithOptions(h.legacy, nil, zerolog.Nop(), nil, APIOptions{
		V2Primary: true,
		V2:        &V2Options{Service: h.service, V2Store: h.v2, Registry: h.registry},
		Client:    func() *client.Client { return &client.Client{} },
	})
	newConversation := func() a3HTTPResponse {
		t.Helper()
		return h.request(t, http.MethodPost, "/api/new-conversation", "application/json",
			[]byte(`{"phone_number":"+15555550101","platform":"sms"}`))
	}

	assertA3Status(t, newConversation(), http.StatusBadGateway)

	chatID := v2keys.DeriveID("conversation", "google-primary", "3105")
	if err := h.v2.UpsertAccount(sqlite.Account{
		AccountID: "google-primary", BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.v2.UpsertConversation(sqlite.Conversation{
		ConversationID: chatID, AccountID: "google-primary", RemoteConversationID: "3105",
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", CreatedAtMS: 1, UpdatedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(h.v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := messages.ImportMessage(t.Context(), sqlite.MessageProjection{Message: sqlite.Message{
		MessageID: "notice", ConversationID: chatID, AccountID: "google-primary", RemoteMessageID: "remote-notice",
		Direction: sqlite.MessageDirectionIncoming, Body: "Texting with +15555550101 (SMS/MMS)",
		State: sqlite.MessageStateActive, OccurredAtMS: time.Now().UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}

	lookupErr = nil
	// Somebody the phone gives no address for may be the chat's real person.
	alex := phone.Participants
	phone.Participants = append(slices.Clone(alex), &gmproto.Participant{FullName: "Sam"})
	assertA3Status(t, newConversation(), http.StatusConflict)
	phone.Participants = alex
	retry := newConversation()
	assertA3Status(t, retry, http.StatusOK)
	created := decodeA3JSON[map[string]string](t, retry.body)
	if created["conversation_id"] != chatID || created["name"] != "Alex Rivera" {
		t.Fatalf("new-conversation = %v, want the stored chat %q named Alex Rivera", created, chatID)
	}

	sent := h.postTextToConversation(t, chatID, "first-sms", "hello")
	assertA3Status(t, sent, http.StatusOK)
	if processed, err := h.service.DispatchDue(t.Context(), 1); err != nil || processed != 1 {
		t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
	}
	outboxID := decodeA3JSON[v1SubmissionResponse](t, sent.body).OutboxID
	if delivery := h.getDelivery(t, outboxID); delivery.State != messaging.OutboxConfirmed {
		t.Fatalf("delivery = %+v, want it confirmed", delivery)
	}
	requests := h.sender.snapshotRequests()
	if len(requests) != 1 {
		t.Fatalf("texts sent = %d, want 1", len(requests))
	}
	// The harness sender takes any text, so apply the Google adapter's check.
	if check := ingest.CheckGoogleSendTarget("google-primary", requests[0].Conversation, phone); check.Contradicts || check.Shared != 1 {
		t.Fatalf("CheckGoogleSendTarget() = %+v, want the one person on both sides", check)
	}
}
