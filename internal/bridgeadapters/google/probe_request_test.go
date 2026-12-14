package google

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
)

// libgm only logs a 401 on its background acks, so before probe requests an
// expired session looked connected until the next scheduled probe, which the
// repair harness puts an hour away. These tests drive the request through the
// real adapter and the real supervisor.

type ack401 struct{}

func (ack401) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{Request: req, StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: http.NoBody}, nil
}

// relay401 answers one of cli's relay RPCs with HTTP 401, as Google does once
// the session's cookies expire, and returns the error libgm builds from it.
func relay401(t *testing.T, cli *client.Client) error {
	t.Helper()
	const url = "https://instantmessaging-pa.googleapis.com/$rpc/google.internal.communications.instantmessaging.v1.Messaging/AckMessages"
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cli.ObserveRPCs(ack401{}).RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("relay response %v, error %v", resp, err)
	}
	resp.Body.Close()
	return fmt.Errorf("send message: %w", events.HTTPError{Resp: resp})
}

func rejectAck(t *testing.T, cli *client.Client) { t.Helper(); relay401(t, cli) }

// longProbes gives a requested probe the harness's full timeout, so a slow
// runner can't time it out before the test answers it.
func longProbes(policy *bridge.Policy) { policy.ProbeTimeout = repairHealTimeout }

// awaitProbes waits until fake's Probe has been entered n times.
func awaitProbes(t *testing.T, fake *fakeTransport, n int) {
	t.Helper()
	for deadline := time.Now().Add(repairHealTimeout); fake.probeCount() < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("probe %d never reached the transport", n)
		}
	}
}

// syncSupervisor waits until the supervisor has handled everything already
// queued for it, then returns its snapshot.
func syncSupervisor(t *testing.T, h *repairHealHarness) bridge.Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), repairHealTimeout)
	defer cancel()
	if err := h.supervisor.Sync(ctx); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	return h.supervisor.Snapshot()
}

func TestRelay401ProbesNowAndOnlyItsOwnGeneration(t *testing.T) {
	h := newRepairHealHarness(t, longProbes)
	h.start(t)
	old, first := h.host.GetClient(), h.transport(0)
	first.mu.Lock()
	first.probeErr = errors.New("HTTP 401: 16: Request had invalid authentication credentials.")
	first.mu.Unlock()

	rejectAck(t, old)
	var trigger bridge.OpError
	select {
	case trigger = <-h.repairStarted:
	case <-time.After(repairHealTimeout):
		t.Fatalf("no repair started; the scheduled probe is an hour away: %+v", h.supervisor.Snapshot())
	}
	if trigger.Operation != "probe" || trigger.Class != bridge.FailureCredentialsExpired || first.probeCount() != 1 {
		t.Fatalf("repair trigger = %+v after %d probes, want one probe's credentials_expired", trigger, first.probeCount())
	}
	// No send or ping reported the 401; the status shows the expiry the
	// supervisor is repairing.
	if status := h.host.GoogleStatus(); !status.AuthExpired || status.Connected {
		t.Fatalf("status during the probe's repair = %+v, want auth_expired and disconnected", status)
	}

	h.repairResult <- nil
	h.awaitTransport(t, 1).emit(&gmproto.Conversation{ConversationID: "ready-again"})
	h.awaitState(t, "repaired generation 2 online", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateOnline && snapshot.Generation == 2
	})
	successor, next := h.host.GetClient(), h.transport(1)
	if successor == nil || successor == old {
		t.Fatal("generation 2 did not install its own client")
	}

	// A 401 that reaches the retired client late fills only that client's slot,
	// and a send that reports it late through either entry point is ignored.
	stale := relay401(t, old)
	if h.adapter.ReportError(stale) {
		t.Fatal("ReportError took generation 1's 401 as generation 2's failure")
	}
	if !h.host.HandleGoogleAuthExpiredError(stale) {
		t.Fatal("generation 1's 401 is no longer classified as auth expiry")
	}
	if s := syncSupervisor(t, h); s.State != bridge.StateOnline || s.Generation != 2 || next.probeCount() != 0 {
		t.Fatalf("the retired client's 401 reached generation 2: %+v after %d probes", s, next.probeCount())
	}
	if status := h.host.GoogleStatus(); !status.Connected || status.AuthExpired {
		t.Fatalf("status after the retired client's late 401 = %+v, want connected", status)
	}
	if got := len(old.ProbeRequests()); got != 1 {
		t.Fatalf("retired client's pending requests = %d, want 1", got)
	}

	// The successor's own 401 still starts its probe.
	rejectAck(t, successor)
	if s := syncSupervisor(t, h); s.State != bridge.StateDegraded || s.Generation != 2 {
		t.Fatalf("generation 2's own 401 did not start its probe: %+v", s)
	}
}

func TestRelay401WithHealthyProbeKeepsGeneration(t *testing.T) {
	h := newRepairHealHarness(t, longProbes)
	h.start(t)
	cli, fake := h.host.GetClient(), h.transport(0)
	answer := make(chan *libgm.IncomingRPCMessage, 1)
	fake.mu.Lock()
	fake.probeResponse = answer
	fake.mu.Unlock()

	rejectAck(t, cli)
	if s := syncSupervisor(t, h); s.State != bridge.StateDegraded || s.Generation != 1 {
		t.Fatalf("snapshot after the 401 = %+v, want generation 1 probing", s)
	}
	answer <- nil
	h.awaitState(t, "generation 1 back online", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateOnline && snapshot.Generation == 1
	})
	if fake.probeCount() != 1 || fake.disconnectCount() != 0 || h.transport(1) != nil || h.host.GetClient() != cli {
		t.Fatalf("a healthy probe still replaced the session: %d probes, %d disconnects", fake.probeCount(), fake.disconnectCount())
	}

	// Within ProbeEvery (an hour here) the same generation gets no second
	// requested probe, however often the relay refuses it.
	rejectAck(t, cli)
	if s := syncSupervisor(t, h); s.State != bridge.StateOnline || fake.probeCount() != 1 {
		t.Fatalf("a second 401 within ProbeEvery probed again: %+v after %d probes", s, fake.probeCount())
	}
}

// The 401 that requests a probe usually also ends the generation through
// main's own path (a send's ReportError, or a PingFailed event). The probe it
// started must then report the generation's credentials_expired rather than
// "generation ended", or the supervisor could reconnect on dead cookies.
func TestProbeEndedByGenerations401ReportsCredentialsExpired(t *testing.T) {
	host := newTestApp(t)
	fake := &fakeTransport{probeResponse: make(chan *libgm.IncomingRPCMessage)}
	a := newTestAdapter(t, host, fake)
	run, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	probeDone := make(chan error, 1)
	go func() {
		_, probeErr := run.Probe(context.Background())
		probeDone <- probeErr
	}()
	// The probe is already waiting on the phone when the 401 ends the generation.
	awaitProbes(t, fake, 1)
	a.ReportError(errors.New("HTTP 401: 16: Request had invalid authentication credentials."))
	select {
	case probeErr := <-probeDone:
		if failure, ok := asOpError(probeErr); !ok || failure.Class != bridge.FailureCredentialsExpired {
			t.Fatalf("Probe error = %v, want the generation's credentials_expired", probeErr)
		}
	case <-time.After(repairHealTimeout):
		t.Fatal("Probe did not stop with its generation")
	}
	terminalError(t, run.Done(), bridge.FailureCredentialsExpired)
}

// A probe that saw its own 401 keeps that failure when the generation chose a
// transient one: the supervisor repairs instead of reconnecting on dead cookies.
// An admitted callback holds the generation open, so Done cannot win first.
func TestProbeKeepsItsOwn401OverATransientChoice(t *testing.T) {
	host := newTestApp(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	host.OnStatusChange = func(connected bool) {
		if connected {
			once.Do(func() { close(entered) })
			<-release
		}
	}
	fake := &fakeTransport{probeErr: errors.New("HTTP 401: 16: Request had invalid authentication credentials.")}
	a := newTestAdapter(t, host, fake)
	run, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	go fake.emit(&gmproto.Conversation{ConversationID: "held-ready"})
	<-entered
	if !a.ReportError(errors.New("temporary disconnect")) {
		t.Fatal("ReportError() did not end the generation")
	}
	_, probeErr := run.Probe(context.Background())
	if failure, ok := asOpError(probeErr); !ok || failure.Class != bridge.FailureCredentialsExpired {
		t.Fatalf("Probe error = %v, want its own credentials_expired", probeErr)
	}
	close(release)
	terminalError(t, run.Done(), bridge.FailureTransient)
}

// A probe whose connection fails after the generation chose a 401 reports the
// 401, so the supervisor repairs rather than reconnecting on dead cookies. An
// admitted callback holds the generation open, so the probe's own connection
// error arrives while it still waits on the transport.
func TestProbeReportsTheChosen401OverItsConnectionError(t *testing.T) {
	host := newTestApp(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	host.OnStatusChange = func(connected bool) {
		if connected {
			once.Do(func() { close(entered) })
			<-release
		}
	}
	answer := make(chan *libgm.IncomingRPCMessage)
	fake := &fakeTransport{probeResponse: answer}
	a := newTestAdapter(t, host, fake)
	run, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	go fake.emit(&gmproto.Conversation{ConversationID: "held-ready"})
	<-entered

	probeDone := make(chan error, 1)
	go func() {
		_, probeErr := run.Probe(context.Background())
		probeDone <- probeErr
	}()
	awaitProbes(t, fake, 1)
	if !a.ReportError(errors.New("HTTP 401: 16: Request had invalid authentication credentials.")) {
		t.Fatal("ReportError() did not end the generation")
	}
	select {
	case probeErr := <-probeDone:
		t.Fatalf("Probe returned %v before its connection failed", probeErr)
	default:
	}
	close(answer) // libgm.ErrConnectionClosed, a transient failure of the probe's own
	select {
	case probeErr := <-probeDone:
		if failure, ok := asOpError(probeErr); !ok || failure.Class != bridge.FailureCredentialsExpired {
			t.Fatalf("Probe error = %v, want the generation's credentials_expired", probeErr)
		}
	case <-time.After(repairHealTimeout):
		t.Fatal("Probe did not return after its connection failed")
	}
	close(release)
	terminalError(t, run.Done(), bridge.FailureCredentialsExpired)
}

// A probe that a 401 requested and that fails for another reason, here a reset
// connection, proves nothing about the session: the generation stays up, and
// the 401's own report still repairs it.
func TestRequestedProbeConnectionErrorLeavesTheGenerationToIts401(t *testing.T) {
	h := newRepairHealHarness(t, longProbes)
	h.start(t)
	cli, fake := h.host.GetClient(), h.transport(0)
	answer := make(chan *libgm.IncomingRPCMessage)
	fake.mu.Lock()
	fake.probeResponse = answer
	fake.mu.Unlock()

	rejectAck(t, cli)
	awaitProbes(t, fake, 1)
	close(answer) // libgm.ErrConnectionClosed
	h.awaitState(t, "generation 1 online again", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateOnline && snapshot.Generation == 1
	})
	if fake.disconnectCount() != 0 || h.transport(1) != nil || h.host.GetClient() != cli {
		t.Fatalf("an inconclusive requested probe replaced the session: %d disconnects", fake.disconnectCount())
	}

	if !h.adapter.ReportError(relay401(t, cli)) {
		t.Fatal("ReportError() ignored the generation's own 401")
	}
	h.awaitHealed(t, 0)
}

// failureClass reads a nested failure the way the supervisor's
// classifyFailure does: the first OpError pointer wins over an outer value.
func TestFailureClassReadsErrorsAsTheSupervisorDoes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bridge.FailureClass
	}{
		{"transient value wrapping a reauth pointer",
			bridge.OpError{Class: bridge.FailureTransient, Cause: &bridge.OpError{Class: bridge.FailureReauthRequired}},
			bridge.FailureReauthRequired},
		{"credentials value", bridge.OpError{Class: bridge.FailureCredentialsExpired}, bridge.FailureCredentialsExpired},
		{"unclassified error", errors.New("connection reset"), bridge.FailureTransient},
		{"empty class", &bridge.OpError{}, bridge.FailureTransient},
	} {
		if got := failureClass(tc.err); got != tc.want {
			t.Errorf("%s: failureClass = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// ReportError acts only on its own generation's responses.
func TestReportErrorIgnoresAnotherClientsResponse(t *testing.T) {
	host := newTestApp(t)
	fake := &fakeTransport{}
	a := newTestAdapter(t, host, fake)
	run, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if a.ReportError(relay401(t, newLegacyClient(t))) {
		t.Fatal("ReportError() ended the generation on another client's 401")
	}
	select {
	case err := <-run.Done():
		t.Fatalf("generation ended on another client's 401: %v", err)
	default:
	}
	if !a.ReportError(relay401(t, host.GetClient())) {
		t.Fatal("ReportError() ignored its own client's 401")
	}
	terminalError(t, run.Done(), bridge.FailureCredentialsExpired)
}

// Both incident paths still reach credential repair while the probe their
// 401 requested is in flight.
func TestIncident401sHealWithRequestedProbeInFlight(t *testing.T) {
	const expired = "HTTP 401: 16: Request had invalid authentication credentials."
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, h *repairHealHarness)
	}{
		{"send", func(t *testing.T, h *repairHealHarness) {
			installTextSendClient(t, h.host.GetClient(), &fakeTextSendClient{conversationErr: errors.New(expired)})
			_, err := h.adapter.SendText(context.Background(), bridge.TextRequest{
				Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
				Body:         "queued text",
				RequestID:    "request-1",
			})
			if failure := requireTextOpError(t, err); failure.Class != bridge.FailureCredentialsExpired {
				t.Fatalf("send failure = %+v, want credentials_expired", failure)
			}
		}},
		{"ping", func(t *testing.T, h *repairHealHarness) {
			h.transport(0).emit(&events.PingFailed{ErrorCount: 1, Error: errors.New("failed to notify ditto activity: " + expired)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRepairHealHarness(t, longProbes)
			h.start(t)
			rejectAck(t, h.host.GetClient())
			if s := syncSupervisor(t, h); s.State != bridge.StateDegraded {
				t.Fatalf("snapshot after the 401 = %+v, want the requested probe in flight", s)
			}
			awaitProbes(t, h.transport(0), 1)
			tc.end(t, h)
			h.awaitHealed(t, 0)
		})
	}
}
