package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
)

func sentKeysResponse(handler http.Handler, conversationID string, keys ...string) *httptest.ResponseRecorder {
	query := url.Values{"conversation_id": {conversationID}, "key": keys}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/sent-keys?"+query.Encode(), nil))
	return response
}

func expectSentKeys(t *testing.T, handler http.Handler, want []string, conversationID string, keys ...string) {
	t.Helper()
	response := sentKeysResponse(handler, conversationID, keys...)
	var got struct {
		Sent []string `json:"sent"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || response.Code != http.StatusOK || got.Sent == nil {
		t.Fatalf("sent keys = %d %s, want 200 with a list", response.Code, response.Body)
	}
	if !slices.Equal(got.Sent, want) {
		t.Fatalf("sent keys of %v in %s = %v, want %v", keys, conversationID, got.Sent, want)
	}
}

func TestSentKeysOfDirectSends(t *testing.T) {
	const conversationID, key, wireID = "c1", "tmp_sent_key", "aaaaaaaa-0000-4000-8000-00000000000a"
	complete := func(status string) func(*testing.T, *db.Store, string) {
		return func(t *testing.T, store *db.Store, localID string) {
			if err := store.CompleteOutgoingSendKey(key, localID, status); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The phone reports the message, with or without the ID it was sent with.
	report := func(tag string) func(*testing.T, *db.Store, string) {
		return func(t *testing.T, store *db.Store, _ string) {
			if _, err := store.StoreGoogleMessageAndReconcile(&db.Message{
				MessageID: "reported", ConversationID: conversationID, Body: "On my way", IsFromMe: true,
				Status: "OUTGOING_DELIVERED", TimestampMS: time.Now().UnixMilli() + 50, SourcePlatform: "sms",
			}, tag, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The message the server stores once Google took the send.
	placeholder := func(t *testing.T, store *db.Store, localID string) {
		if _, err := store.RecordOutgoingMessageForWireTmpID(&db.Message{
			MessageID: localID, ConversationID: conversationID, Body: "On my way", IsFromMe: true,
			Status: "OUTGOING_SENDING", TimestampMS: time.Now().UnixMilli(), SourcePlatform: "sms",
		}, wireID, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name  string
		steps []func(*testing.T, *db.Store, string)
		want  bool
		// The server picks its own local ID when the key is already a message's.
		ownLocalID bool
	}{
		{name: "sent", steps: []func(*testing.T, *db.Store, string){complete(db.OutgoingSendStatusSent)}, want: true},
		{name: "sent but not stored", steps: []func(*testing.T, *db.Store, string){complete(db.OutgoingSendStatusLocalStoreFailed)}, want: true},
		{name: "failed", steps: []func(*testing.T, *db.Store, string){complete(db.OutgoingSendStatusFailed)}},
		{name: "never finished"},
		{name: "never finished, then reported", steps: []func(*testing.T, *db.Store, string){report(wireID)}, want: true},
		{name: "failed, then reported", steps: []func(*testing.T, *db.Store, string){complete(db.OutgoingSendStatusFailed), report(wireID)}, want: true},
		{name: "failed, then reported, under its own local ID", steps: []func(*testing.T, *db.Store, string){complete(db.OutgoingSendStatusFailed), report(wireID)}, want: true, ownLocalID: true},
		{name: "failed, with a lookalike", steps: []func(*testing.T, *db.Store, string){complete(db.OutgoingSendStatusFailed), report("")}},
		{name: "stored but never finished, with a lookalike", steps: []func(*testing.T, *db.Store, string){placeholder, report("")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ts := newTestServer(t)
			if err := ts.store.UpsertConversation(&db.Conversation{ConversationID: conversationID, Name: "Alice", SourcePlatform: "sms"}); err != nil {
				t.Fatal(err)
			}
			if claimed, _, err := ts.store.ClaimOutgoingSendKey(key, conversationID); err != nil || !claimed {
				t.Fatalf("claim = %v, %v", claimed, err)
			}
			candidate := key
			if test.ownLocalID {
				candidate = ""
			}
			localID, err := ts.store.ReserveGoogleTmpAlias(wireID, candidate, conversationID)
			if err != nil || (localID == key) == test.ownLocalID {
				t.Fatalf("local ID = %q, %v", localID, err)
			}
			for _, step := range test.steps {
				step(t, ts.store, localID)
			}
			want := []string{}
			if test.want {
				want = append(want, key)
			}
			expectSentKeys(t, ts.server.Config.Handler, want, conversationID, "tmp_unknown", key)
			expectSentKeys(t, ts.server.Config.Handler, []string{}, "c2", key)
		})
	}
}

func TestSentKeysOfOutboxSends(t *testing.T) {
	h := newA3Harness(t, false)
	const otherConversation = "google-thread-a3-other"
	if err := h.legacy.UpsertConversation(&db.Conversation{
		ConversationID: otherConversation, Name: "Other", Participants: `[]`, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	conversations := map[string]string{}
	for legacyID, key := range map[string]string{a3GoogleConversationID: "tmp_first", otherConversation: "tmp_second"} {
		response := h.postTextToConversation(t, legacyID, key, "hello")
		assertA3Status(t, response, http.StatusOK)
		row, err := h.outbox.FindByID(context.Background(), decodeA3JSON[v1SubmissionResponse](t, response.body).OutboxID)
		if err != nil {
			t.Fatal(err)
		}
		conversations[key] = row.ConversationID
	}
	expectSentKeys(t, h.handler, []string{"tmp_first"}, conversations["tmp_first"], "tmp_first", "tmp_second", "tmp_unknown")
	expectSentKeys(t, h.handler, []string{"tmp_second"}, conversations["tmp_second"], "tmp_first", "tmp_second")
	expectSentKeys(t, h.handler, []string{}, "unknown", "tmp_first")
}

func TestSentKeysRejectsBadRequests(t *testing.T) {
	handler := newTestServer(t).server.Config.Handler
	for name, response := range map[string]*httptest.ResponseRecorder{
		"no key":          sentKeysResponse(handler, "c1"),
		"no conversation": sentKeysResponse(handler, "", "tmp_key"),
		"too many keys":   sentKeysResponse(handler, "c1", make([]string, maxSentKeys+1)...),
	} {
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, response.Code)
		}
	}
}
