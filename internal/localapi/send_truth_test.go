package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSubmitTextSendsTTLAndForce(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/outbox/messages" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		json.NewEncoder(w).Encode(map[string]any{"outbox_id": "outbox-1", "state": "queued"})
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, "")
	ttlMS := int64(600_000)
	if _, err := client.SubmitText(context.Background(), TextSubmission{
		ConversationID:      "conversation-1",
		Body:                "windowed",
		IdempotencyKey:      "key-1",
		TTLMS:               &ttlMS,
		GuardNearDuplicates: true,
		Force:               true,
	}); err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if got, _ := received["ttl_ms"].(float64); int64(got) != ttlMS {
		t.Fatalf("ttl_ms = %v, want %d", received["ttl_ms"], ttlMS)
	}
	if got, _ := received["force"].(bool); !got {
		t.Fatalf("force = %v, want true", received["force"])
	}
	if got, _ := received["guard_near_duplicates"].(bool); !got {
		t.Fatalf("guard_near_duplicates = %v, want true", received["guard_near_duplicates"])
	}

	// Unset flags are omitted, so a daemon applies its own defaults.
	received = nil
	if _, err := client.SubmitText(context.Background(), TextSubmission{
		ConversationID: "conversation-1",
		Body:           "plain",
		IdempotencyKey: "key-2",
	}); err != nil {
		t.Fatalf("SubmitText(plain): %v", err)
	}
	for _, field := range []string{"guard_near_duplicates", "force", "ttl_ms"} {
		if _, present := received[field]; present {
			t.Fatalf("%s present in %v, want omitted", field, received)
		}
	}
}

func TestAsNearDuplicateRejection(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want NearDuplicateRejection
		ok   bool
	}{
		{
			name: "structured 409",
			err:  &ResponseError{StatusCode: http.StatusConflict, Body: `{"error":"messaging: near-duplicate send blocked: …","error_kind":"near_duplicate_blocked","duplicate_of_outbox_id":"outbox-prior","duplicate_state":"queued","duplicate_age_ms":120000}`},
			want: NearDuplicateRejection{
				Message:             "messaging: near-duplicate send blocked: …",
				Structured:          true,
				DuplicateOfOutboxID: "outbox-prior",
				DuplicateState:      "queued",
				DuplicateAgeMS:      120_000,
			},
			ok: true,
		},
		{
			name: "older daemon plain JSON 409",
			err:  &ResponseError{StatusCode: http.StatusConflict, Body: `{"error":"messaging: near-duplicate send blocked: a very similar message…"}`},
			want: NearDuplicateRejection{Message: "messaging: near-duplicate send blocked: a very similar message…"},
			ok:   true,
		},
		{
			name: "plain text 409",
			err:  &ResponseError{StatusCode: http.StatusConflict, Body: "near-duplicate send blocked"},
			want: NearDuplicateRejection{Message: "near-duplicate send blocked"},
			ok:   true,
		},
		{
			name: "error_kind is authoritative",
			err:  &ResponseError{StatusCode: http.StatusConflict, Body: `{"error":"mentions near-duplicate","error_kind":"idempotency_conflict"}`},
		},
		{
			name: "idempotency conflict",
			err:  &ResponseError{StatusCode: http.StatusConflict, Body: `{"error":"outbox idempotency conflict"}`},
		},
		{
			name: "not a conflict",
			err:  &ResponseError{StatusCode: http.StatusBadRequest, Body: `{"error":"near-duplicate","error_kind":"near_duplicate_blocked"}`},
		},
		{name: "not a response error", err: errors.New("near-duplicate")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := AsNearDuplicateRejection(fmt.Errorf("wrapped: %w", test.err))
			if ok != test.ok || got != test.want {
				t.Fatalf("AsNearDuplicateRejection() = %+v, %v; want %+v, %v", got, ok, test.want, test.ok)
			}
		})
	}
}

func TestDeliveryDecodesTransportFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"outbox_id":       "outbox-2",
			"account_id":      "google-primary",
			"conversation_id": "conversation-2",
			"platform":        "sms",
			"state":           "canceled",
			"error_class":     "ttl",
			"expires_at_ms":   1_700_000_000_000,
			"expired":         true,
		})
	}))
	t.Cleanup(server.Close)

	delivery, err := NewClient(server.URL, "").Delivery(context.Background(), "outbox-2")
	if err != nil {
		t.Fatalf("Delivery(): %v", err)
	}
	if delivery.Platform != "sms" || delivery.ConversationID != "conversation-2" ||
		delivery.ExpiresAtMS != 1_700_000_000_000 || !delivery.Expired {
		t.Fatalf("delivery = %+v", delivery)
	}
}

// transport_called decodes as a tri-state on every outbox DTO: present true,
// present false, and absent (an older daemon) must stay distinguishable,
// because absent plus dispatching has to be reported as possibly in flight.
func TestTransportCalledDecodesAsTriState(t *testing.T) {
	for _, test := range []struct {
		name     string
		fields   map[string]any
		want     *bool
		wantAtMS int64
	}{
		{"present true", map[string]any{"transport_called": true, "transport_called_at_ms": int64(1_700_000_000_123)}, boolPointer(true), 1_700_000_000_123},
		{"present false", map[string]any{"transport_called": false}, boolPointer(false), 0},
		{"absent (older daemon)", map[string]any{}, nil, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := map[string]any{"outbox_id": "outbox-tri", "state": "dispatching", "kind": "text"}
			for key, value := range test.fields {
				body[key] = value
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			list, err := json.Marshal([]map[string]any{body})
			if err != nil {
				t.Fatal(err)
			}
			var delivery Delivery
			var submission Submission
			var pending []PendingDelivery
			var react ReactResult
			for target, data := range map[any][]byte{&delivery: raw, &submission: raw, &pending: list, &react: raw} {
				if err := json.Unmarshal(data, target); err != nil {
					t.Fatalf("decode %T: %v", target, err)
				}
			}
			for name, got := range map[string]struct {
				called *bool
				atMS   int64
			}{
				"Delivery":        {delivery.TransportCalled, delivery.TransportCalledAtMS},
				"Submission":      {submission.TransportCalled, submission.TransportCalledAtMS},
				"PendingDelivery": {pending[0].TransportCalled, pending[0].TransportCalledAtMS},
				"ReactResult":     {react.TransportCalled, react.TransportCalledAtMS},
			} {
				if (got.called == nil) != (test.want == nil) || (got.called != nil && *got.called != *test.want) {
					t.Errorf("%s.TransportCalled = %v, want %v", name, describeBool(got.called), describeBool(test.want))
				}
				if got.atMS != test.wantAtMS {
					t.Errorf("%s.TransportCalledAtMS = %d, want %d", name, got.atMS, test.wantAtMS)
				}
			}
		})
	}
}

func boolPointer(value bool) *bool { return &value }

func describeBool(value *bool) string {
	if value == nil {
		return "absent"
	}
	return fmt.Sprint(*value)
}

func TestListPendingAndCancelDelivery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/outbox":
			if got := r.URL.Query().Get("conversation_id"); got != "conversation-3" {
				t.Fatalf("conversation_id query = %q", got)
			}
			if got := r.URL.Query().Get("limit"); got != "25" {
				t.Fatalf("limit query = %q", got)
			}
			json.NewEncoder(w).Encode([]map[string]any{{
				"outbox_id":       "outbox-3",
				"conversation_id": "conversation-3",
				"kind":            "text",
				"state":           "queued",
				"expires_at_ms":   1_700_000_000_000,
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/outbox/outbox-3/cancel":
			json.NewEncoder(w).Encode(map[string]any{"outbox_id": "outbox-3", "state": "canceled"})
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, "")
	pending, err := client.ListPending(context.Background(), "conversation-3", 25)
	if err != nil {
		t.Fatalf("ListPending(): %v", err)
	}
	if len(pending) != 1 || pending[0].OutboxID != "outbox-3" || pending[0].ExpiresAtMS != 1_700_000_000_000 {
		t.Fatalf("pending = %+v", pending)
	}

	delivery, err := client.CancelDelivery(context.Background(), "outbox-3")
	if err != nil {
		t.Fatalf("CancelDelivery(): %v", err)
	}
	if delivery.State != "canceled" {
		t.Fatalf("state = %q, want canceled", delivery.State)
	}
}

func TestSendCapabilityForDistinguishesUnknownFromUnavailable(t *testing.T) {
	old := DaemonStatus{}
	if _, known := old.SendCapabilityFor("whatsapp"); known {
		t.Fatal("daemon without a send block must report unknown, not unavailable")
	}
	status := DaemonStatus{Send: map[string]PlatformSendCapability{
		"whatsapp": {Available: false, Reason: "not paired"},
	}}
	capability, known := status.SendCapabilityFor("whatsapp")
	if !known || capability.Available {
		t.Fatalf("capability = %+v known=%v", capability, known)
	}
	if _, known := status.SendCapabilityFor("sms"); known {
		t.Fatal("platform missing from the send block must report unknown")
	}
}

func TestDaemonStatusDecodesSendCondition(t *testing.T) {
	var status DaemonStatus
	raw := `{"send":{"signal":{"available":false,"queueable":true,"reason":"r","condition":"account_recheck"},"sms":{"available":true}}}`
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		t.Fatal(err)
	}
	signal, known := status.SendCapabilityFor("signal")
	if !known || signal.Available || !signal.Queueable || signal.Reason != "r" || signal.Condition != "account_recheck" {
		t.Fatalf("signal = %+v known=%v, want the queueable account_recheck entry with its condition", signal, known)
	}
	if sms, _ := status.SendCapabilityFor("sms"); !sms.Available || sms.Condition != "" {
		t.Fatalf("sms = %+v, want available with no condition", sms)
	}
}
