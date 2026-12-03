package web

// The transport-call marker on the outbox routes: a client can tell a
// dispatching send whose transport call has started (in flight: it may
// already have arrived and can no longer be canceled) from one that was only
// leased, and the marker survives the wire into localapi unchanged.

import (
	"context"
	"encoding/json"
	"math/rand"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"testing/quick"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/localapi"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// parkingTextSender holds every transport call until release is closed, and
// closes entered when the first call arrives.
type parkingTextSender struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *parkingTextSender) SendText(_ context.Context, request bridge.TextRequest) (bridge.SendResult, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return bridge.SendResult{RemoteMessageID: "remote-" + request.RequestID}, nil
}

func rawJSONObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(body, &object); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return object
}

func assertTransportCalledWire(t *testing.T, what string, object map[string]any, wantCalled bool) {
	t.Helper()
	called, present := object["transport_called"].(bool)
	if !present {
		t.Fatalf("%s: transport_called missing (it must always be present); body=%v", what, object)
	}
	if called != wantCalled {
		t.Fatalf("%s: transport_called = %v, want %v; body=%v", what, called, wantCalled, object)
	}
	atMS, hasAt := object["transport_called_at_ms"].(float64)
	if wantCalled && (!hasAt || atMS <= 0) {
		t.Fatalf("%s: transport_called_at_ms = %v, want > 0; body=%v", what, object["transport_called_at_ms"], object)
	}
	if !wantCalled && hasAt {
		t.Fatalf("%s: transport_called_at_ms present before the call; body=%v", what, object)
	}
}

// TestOutboxRoutesReportTransportCalled drives one real row through the
// handler: queued (no call), parked inside the transport call, and confirmed
// (the marker cleared). The submission, delivery, pending-list and
// idempotent-replay answers all carry the marker.
func TestOutboxRoutesReportTransportCalled(t *testing.T) {
	h := newA3Harness(t, true)
	sender := &parkingTextSender{entered: make(chan struct{}), release: make(chan struct{})}
	h.registry.text = sender

	submitted := h.postText(t, "transport-called-key", "parked in the transport")
	assertA3Status(t, submitted, http.StatusOK)
	submission := rawJSONObject(t, submitted.body)
	assertTransportCalledWire(t, "fresh submission", submission, false)
	outboxID, _ := submission["outbox_id"].(string)

	queued := h.request(t, http.MethodGet, "/api/v1/outbox/"+outboxID, "", nil)
	assertA3Status(t, queued, http.StatusOK)
	assertTransportCalledWire(t, "queued delivery", rawJSONObject(t, queued.body), false)

	done := make(chan error, 1)
	go func() {
		_, err := h.service.DispatchDue(context.Background(), 4)
		done <- err
	}()
	released := false
	defer func() {
		if !released {
			close(sender.release)
			<-done
		}
	}()
	select {
	case <-sender.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the transport call never started")
	}

	inFlight := h.request(t, http.MethodGet, "/api/v1/outbox/"+outboxID, "", nil)
	assertA3Status(t, inFlight, http.StatusOK)
	inFlightBody := rawJSONObject(t, inFlight.body)
	if inFlightBody["state"] != string(messaging.OutboxDispatching) {
		t.Fatalf("parked state = %v, want dispatching", inFlightBody["state"])
	}
	assertTransportCalledWire(t, "parked delivery", inFlightBody, true)

	listed := h.request(t, http.MethodGet, "/api/v1/outbox", "", nil)
	assertA3Status(t, listed, http.StatusOK)
	var rows []map[string]any
	if err := json.Unmarshal(listed.body, &rows); err != nil || len(rows) != 1 {
		t.Fatalf("pending list = %s (%v), want one row", listed.body, err)
	}
	assertTransportCalledWire(t, "parked pending row", rows[0], true)

	replayed := h.postText(t, "transport-called-key", "parked in the transport")
	assertA3Status(t, replayed, http.StatusOK)
	replay := rawJSONObject(t, replayed.body)
	if replay["deduplicated"] != true || replay["state"] != string(messaging.OutboxDispatching) {
		t.Fatalf("replay = %v, want the deduplicated dispatching row", replay)
	}
	assertTransportCalledWire(t, "replayed submission", replay, true)

	close(sender.release)
	released = true
	if err := <-done; err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	confirmed := h.request(t, http.MethodGet, "/api/v1/outbox/"+outboxID, "", nil)
	assertA3Status(t, confirmed, http.StatusOK)
	confirmedBody := rawJSONObject(t, confirmed.body)
	if confirmedBody["state"] != string(messaging.OutboxConfirmed) {
		t.Fatalf("final state = %v, want confirmed", confirmedBody["state"])
	}
	assertTransportCalledWire(t, "confirmed delivery", confirmedBody, false)
}

// wireMillis draws a millisecond timestamp biased to the edges a lossy
// conversion would get wrong: zero (absent), 1 ms, and large values. Zero is
// the wire's "absent", so a zero draw stands for the zero time.Time.
func wireMillis(rng *rand.Rand) int64 {
	switch rng.Intn(6) {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return 1<<53 - 1
	default:
		return 1_600_000_000_000 + rng.Int63n(400_000_000_000)
	}
}

func timeFromWireMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

var wireStates = []messaging.OutboxState{
	messaging.OutboxQueued, messaging.OutboxDispatching, messaging.OutboxNotDispatched,
	messaging.OutboxUncertain, messaging.OutboxConfirmed, messaging.OutboxStoreFailed,
	messaging.OutboxRejected, messaging.OutboxCanceled,
}

func wireString(rng *rand.Rand, prefix string) string {
	switch rng.Intn(4) {
	case 0:
		return ""
	case 1:
		return prefix + " with \"quotes\", <tags> & ünïcödé"
	default:
		return prefix + "-" + time.UnixMilli(rng.Int63n(1<<40)).UTC().Format("150405.000")
	}
}

type wireDeliveryCase struct{ Delivery messaging.Delivery }

func (wireDeliveryCase) Generate(rng *rand.Rand, _ int) reflect.Value {
	errorClass := wireString(rng, "class")
	if rng.Intn(4) == 0 {
		errorClass = sqlite.TTLErrorClass
	}
	return reflect.ValueOf(wireDeliveryCase{Delivery: messaging.Delivery{
		OutboxID:          "outbox-" + wireString(rng, "id"),
		AccountID:         wireString(rng, "account"),
		ConversationID:    wireString(rng, "conversation"),
		State:             wireStates[rng.Intn(len(wireStates))],
		LocalMessageID:    wireString(rng, "local"),
		RemoteMessageID:   wireString(rng, "remote"),
		ErrorClass:        errorClass,
		ErrorCode:         wireString(rng, "code"),
		Warning:           wireString(rng, "warning"),
		ExpiresAt:         timeFromWireMillis(wireMillis(rng)),
		TransportCalledAt: timeFromWireMillis(wireMillis(rng)),
	}})
}

func wireMillisOf(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UnixMilli()
}

// TestQuickDeliveryWireRoundTrip: for every delivery at millisecond
// precision, the daemon's JSON decoded by localapi carries every field, and
// transport_called is always present (never the older-daemon "unknown").
// The tools side of the hop (deliveryFromLocalAPI) has its own property.
func TestQuickDeliveryWireRoundTrip(t *testing.T) {
	api := &v1API{}
	property := func(input wireDeliveryCase) bool {
		d := input.Delivery
		raw, err := json.Marshal(api.deliveryResponse(d))
		if err != nil {
			t.Logf("marshal: %v", err)
			return false
		}
		var decoded localapi.Delivery
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Logf("unmarshal %s: %v", raw, err)
			return false
		}
		want := localapi.Delivery{
			OutboxID:            d.OutboxID,
			AccountID:           d.AccountID,
			ConversationID:      d.ConversationID,
			State:               string(d.State),
			LocalMessageID:      d.LocalMessageID,
			RemoteMessageID:     d.RemoteMessageID,
			ErrorClass:          d.ErrorClass,
			ErrorCode:           d.ErrorCode,
			Warning:             d.Warning,
			ExpiresAtMS:         wireMillisOf(d.ExpiresAt),
			Expired:             d.Expired(),
			TransportCalled:     boolPointer(d.TransportCalled()),
			TransportCalledAtMS: wireMillisOf(d.TransportCalledAt),
		}
		if !reflect.DeepEqual(decoded, want) {
			t.Logf("delivery %+v\n wire %s\n decoded %+v\n want    %+v", d, raw, decoded, want)
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000, Rand: rand.New(rand.NewSource(20261129))}); err != nil {
		t.Fatal(err)
	}
}

type wireSubmissionCase struct{ Submission messaging.Submission }

func (wireSubmissionCase) Generate(rng *rand.Rand, _ int) reflect.Value {
	return reflect.ValueOf(wireSubmissionCase{Submission: messaging.Submission{
		OutboxID:          "outbox-" + wireString(rng, "id"),
		LocalMessageID:    wireString(rng, "local"),
		State:             wireStates[rng.Intn(len(wireStates))],
		ScheduledFor:      time.UnixMilli(1 + wireMillis(rng)),
		ExpiresAt:         timeFromWireMillis(wireMillis(rng)),
		TransportCalledAt: timeFromWireMillis(wireMillis(rng)),
		Deduplicated:      rng.Intn(2) == 0,
	}})
}

// TestQuickSubmissionWireRoundTrip is the delivery property for the submit
// routes' answer, which a client falls back on when no status read succeeds.
func TestQuickSubmissionWireRoundTrip(t *testing.T) {
	property := func(input wireSubmissionCase) bool {
		s := input.Submission
		raw, err := json.Marshal(submissionResponse(s))
		if err != nil {
			return false
		}
		var decoded localapi.Submission
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return false
		}
		want := localapi.Submission{
			OutboxID:            s.OutboxID,
			LocalMessageID:      s.LocalMessageID,
			State:               string(s.State),
			ScheduledForMS:      s.ScheduledFor.UnixMilli(),
			ExpiresAtMS:         wireMillisOf(s.ExpiresAt),
			TransportCalled:     boolPointer(!s.TransportCalledAt.IsZero()),
			TransportCalledAtMS: wireMillisOf(s.TransportCalledAt),
			Deduplicated:        s.Deduplicated,
		}
		if !reflect.DeepEqual(decoded, want) {
			t.Logf("submission %+v\n wire %s\n decoded %+v\n want    %+v", s, raw, decoded, want)
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000, Rand: rand.New(rand.NewSource(20261130))}); err != nil {
		t.Fatal(err)
	}
}

type wirePendingCase struct{ Pending messaging.PendingDelivery }

func (wirePendingCase) Generate(rng *rand.Rand, _ int) reflect.Value {
	return reflect.ValueOf(wirePendingCase{Pending: messaging.PendingDelivery{
		OutboxID:          "outbox-" + wireString(rng, "id"),
		AccountID:         wireString(rng, "account"),
		ConversationID:    wireString(rng, "conversation"),
		Kind:              []sqlite.OutboxKind{sqlite.OutboxKindText, sqlite.OutboxKindMedia, sqlite.OutboxKindReaction}[rng.Intn(3)],
		State:             wireStates[rng.Intn(len(wireStates))],
		ScheduledFor:      time.UnixMilli(1 + wireMillis(rng)),
		NextAttemptAt:     timeFromWireMillis(wireMillis(rng)),
		ExpiresAt:         timeFromWireMillis(wireMillis(rng)),
		TransportCalledAt: timeFromWireMillis(wireMillis(rng)),
		AttemptCount:      rng.Int63n(20),
		CreatedAt:         time.UnixMilli(1 + wireMillis(rng)),
		Summary:           wireString(rng, "summary"),
		ErrorClass:        wireString(rng, "class"),
		ErrorCode:         wireString(rng, "code"),
	}})
}

// TestQuickPendingWireRoundTrip is the same property for the outbox tray rows
// that list_outbox renders.
func TestQuickPendingWireRoundTrip(t *testing.T) {
	property := func(input wirePendingCase) bool {
		p := input.Pending
		raw, err := json.Marshal([]v1PendingResponse{pendingResponse(p)})
		if err != nil {
			return false
		}
		var decoded []localapi.PendingDelivery
		if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) != 1 {
			return false
		}
		want := localapi.PendingDelivery{
			OutboxID:            p.OutboxID,
			AccountID:           p.AccountID,
			ConversationID:      p.ConversationID,
			Kind:                string(p.Kind),
			State:               string(p.State),
			ScheduledForMS:      p.ScheduledFor.UnixMilli(),
			ExpiresAtMS:         wireMillisOf(p.ExpiresAt),
			TransportCalled:     boolPointer(!p.TransportCalledAt.IsZero()),
			TransportCalledAtMS: wireMillisOf(p.TransportCalledAt),
			AttemptCount:        p.AttemptCount,
			CreatedAtMS:         p.CreatedAt.UnixMilli(),
			Summary:             p.Summary,
			ErrorClass:          p.ErrorClass,
			ErrorCode:           p.ErrorCode,
		}
		if !p.NextAttemptAt.IsZero() {
			next := p.NextAttemptAt.UnixMilli()
			want.NextAttemptMS = &next
		}
		if !reflect.DeepEqual(decoded[0], want) {
			t.Logf("pending %+v\n wire %s\n decoded %+v\n want    %+v", p, raw, decoded[0], want)
			return false
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 2000, Rand: rand.New(rand.NewSource(20261131))}); err != nil {
		t.Fatal(err)
	}
}

func boolPointer(value bool) *bool { return &value }

// reactOutcome carries the same marker, so the /api/react compatibility route
// can tell an in-flight reaction from one still waiting for the transport.
func TestReactOutcomeCarriesTransportCalled(t *testing.T) {
	calledAt := time.UnixMilli(1_700_000_000_321)
	_, inFlight := reactOutcome(messaging.Delivery{OutboxID: "out", State: messaging.OutboxDispatching, TransportCalledAt: calledAt})
	if inFlight["transport_called"] != true || inFlight["transport_called_at_ms"] != calledAt.UnixMilli() {
		t.Fatalf("in-flight reaction body = %v", inFlight)
	}
	_, leased := reactOutcome(messaging.Delivery{OutboxID: "out", State: messaging.OutboxDispatching})
	if leased["transport_called"] != false {
		t.Fatalf("leased reaction body = %v, want transport_called false", leased)
	}
	if _, present := leased["transport_called_at_ms"]; present {
		t.Fatalf("leased reaction body = %v, want no transport_called_at_ms", leased)
	}
}
