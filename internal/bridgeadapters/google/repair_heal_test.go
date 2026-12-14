package google

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
)

// The 2026-10-22 incident: a v2 text send's conversation lookup got HTTP 401
// at 19:26:58, the supervisor started a cookie repair, the refresh failed, and
// the supervisor parked in Blocked with nothing to retry it. SMS stayed dead
// until a human refreshed the cookies and restarted the app. These tests drive
// that path through the real adapter and the real supervisor: the repair must
// be retried until it works, and the account must come back online.

const repairHealTimeout = 5 * time.Second

func TestIncidentSendPath401WithFailingRefreshHealsWithoutHelp(t *testing.T) {
	h := newRepairHealHarness(t)
	h.start(t)

	fake := &fakeTextSendClient{
		conversationErr: errors.New("HTTP 401: 16: Request had invalid authentication credentials."),
	}
	installTextSendClient(t, h.host.GetClient(), fake)
	_, err := h.adapter.SendText(context.Background(), bridge.TextRequest{
		Conversation: bridge.ConversationRef{RemoteID: "conversation-id"},
		Body:         "queued text",
		RequestID:    "request-1",
	})
	if failure := requireTextOpError(t, err); failure.Class != bridge.FailureCredentialsExpired {
		t.Fatalf("send failure = %+v, want credentials_expired", failure)
	}

	h.awaitHealed(t, 3)
	if status := h.host.GoogleStatus(); !status.Connected || status.AuthExpired {
		t.Fatalf("status after heal = %+v, want connected and auth_expired cleared", status)
	}
}

func TestPing401RoutesToCredentialRepairWithoutThreeFailures(t *testing.T) {
	h := newRepairHealHarness(t)
	h.start(t)

	h.transport(0).emit(&events.PingFailed{
		ErrorCount: 1,
		Error:      errors.New("failed to notify ditto activity: HTTP 401: 16: Request had invalid authentication credentials."),
	})
	h.awaitHealed(t, 0)
}

func install401TransportClient(t *testing.T, h *repairHealHarness) {
	t.Helper()
	h.adapter.newClient = func() (*client.Client, transportClient, error) {
		transport := &fakeTransport{}
		h.mu.Lock()
		h.transports = append(h.transports, transport)
		h.mu.Unlock()
		legacy, err := client.NewFromSessionWithOptions(
			&client.SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
			zerolog.Nop(),
			client.ClientOptions{
				TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
					return roundTripFunc(func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusUnauthorized,
							Status:     "401 Unauthorized",
							Header:     http.Header{},
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    req,
						}, nil
					})
				},
			},
		)
		if err != nil {
			t.Fatalf("NewFromSessionWithOptions() error = %v", err)
		}
		return legacy, transport, nil
	}
}

func TestHTTP401TransportObserverHealsThroughSupervisor(t *testing.T) {
	h := newRepairHealHarness(t)
	install401TransportClient(t, h)
	h.start(t)

	// Simulate an RPC that libgm logs without emitting an event (e.g., acks or
	// SetActiveSession): the HTTP 401 observer must immediately transition the
	// supervisor into credential repair and bring generation 2 online.
	if err := h.host.GetClient().GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}
	h.awaitHealed(t, 0)
	if status := h.host.GoogleStatus(); !status.Connected || status.AuthExpired {
		t.Fatalf("status after heal = %+v, want connected and auth_expired cleared", status)
	}
}

func TestHTTP401TransportObserverParksWhenRepairUnavailable(t *testing.T) {
	h := newRepairHealHarness(t)
	h.adapter.canRepair = func() bool { return false }
	install401TransportClient(t, h)
	h.start(t)

	if err := h.host.GetClient().GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}

	blocked := h.awaitState(t, "blocked without refresh mechanism", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateBlocked
	})
	if blocked.ErrorClass != bridge.FailureUpgradeRequired {
		t.Fatalf("blocked ErrorClass = %q, want %q", blocked.ErrorClass, bridge.FailureUpgradeRequired)
	}
	select {
	case unexpected := <-h.repairStarted:
		t.Fatalf("unexpected repair started when canRepair=false: %+v", unexpected)
	default:
	}
	if got := h.transportCount(); got != 1 {
		t.Fatalf("generations started = %d, want 1 (no reconnect storm when repair unavailable)", got)
	}
	if status := h.host.GoogleStatus(); status.Connected || !status.NeedsRepair || !status.AuthExpired {
		t.Fatalf("status when repair unavailable = %+v, want disconnected + needs_repair + auth_expired", status)
	}
}

func TestObserverAuthFailureSurvivesProbeRetirementWhileStatusBlocked(t *testing.T) {
	clock := newRepairHealManualClock(time.Now())
	h := newRepairHealHarnessWithClockAndPolicy(t, clock, bridge.Policy{
		ConnectTimeout:     repairHealTimeout,
		ProbeEvery:         15 * time.Millisecond,
		ProbeTimeout:       25 * time.Millisecond,
		LivenessTimeout:    30 * time.Millisecond,
		MinBackoff:         time.Millisecond,
		MaxBackoff:         20 * time.Millisecond,
		MaxSameFingerprint: 5,
		RepairRetryFloor:   5 * time.Millisecond,
	})
	install401TransportClient(t, h)
	h.start(t)

	authStatusEntered := make(chan struct{})
	releaseAuthStatus := make(chan struct{})
	var releaseOnce sync.Once
	releaseStatus := func() {
		releaseOnce.Do(func() { close(releaseAuthStatus) })
	}
	defer releaseStatus()
	var authOnce sync.Once
	h.host.OnStatusChange = func(connected bool) {
		if !connected && h.host.GoogleStatus().AuthExpired {
			authOnce.Do(func() {
				close(authStatusEntered)
				<-releaseAuthStatus
			})
		}
	}

	rpcDone := make(chan error, 1)
	go func() {
		rpcDone <- h.host.GetClient().GM.SetActiveSession(context.Background())
	}()

	select {
	case <-authStatusEntered:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for auth observer to enter OnStatusChange(false)")
	}

	// Keep OnStatusChange(false) blocked until the liveness probe times out and
	// retireCurrent() cancels the run context / calls Stop() -> closeAdmission().
	r := h.adapter.currentRun()
	if r == nil {
		t.Fatal("expected active generation 1 run")
	}
	syncCtx, syncCancel := context.WithTimeout(context.Background(), repairHealTimeout)
	defer syncCancel()
	if err := h.supervisor.Sync(syncCtx); err != nil {
		t.Fatalf("Sync() before probe advance error = %v", err)
	}
	clock.Advance(30 * time.Millisecond)
	h.awaitState(t, "probe degraded", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateDegraded
	})
	clock.Advance(25 * time.Millisecond)

	deadline := time.Now().Add(repairHealTimeout)
	for {
		r.admissionMu.Lock()
		admitting := r.admitting
		r.admissionMu.Unlock()
		if !admitting {
			break
		}
		if time.Now().After(deadline) {
			ft0 := h.transport(0)
			ft0.mu.Lock()
			probes, disconnects := ft0.probes, ft0.disconnects
			ft0.mu.Unlock()
			t.Fatalf("timed out waiting for probe retirement to close admission (admitting=%v finishLen=%d probes=%d disconnects=%d); supervisor %+v",
				admitting, len(r.finish), probes, disconnects, h.supervisor.Snapshot())
		}
		time.Sleep(time.Millisecond)
	}

	releaseStatus()
	select {
	case err := <-rpcDone:
		if err == nil {
			t.Fatal("expected SetActiveSession() to fail with HTTP 401")
		}
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for SetActiveSession() to return")
	}

	h.awaitHealed(t, 0)
	if status := h.host.GoogleStatus(); !status.Connected || status.AuthExpired {
		t.Fatalf("status after heal = %+v, want connected and auth_expired cleared", status)
	}
}

func TestObserverAuthFailureSurvivesProbeRetirementBeforeAdmission(t *testing.T) {
	clock := newRepairHealManualClock(time.Now())
	h := newRepairHealHarnessWithClockAndPolicy(t, clock, bridge.Policy{
		ConnectTimeout:     repairHealTimeout,
		ProbeEvery:         15 * time.Millisecond,
		ProbeTimeout:       25 * time.Millisecond,
		LivenessTimeout:    30 * time.Millisecond,
		MinBackoff:         time.Millisecond,
		MaxBackoff:         20 * time.Millisecond,
		MaxSameFingerprint: 5,
		RepairRetryFloor:   5 * time.Millisecond,
	})
	install401TransportClient(t, h)

	observerEntered := make(chan struct{})
	releaseObserver := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseObserver) })
	}
	defer release()
	var enterOnce sync.Once
	h.adapter.beforeObservedAuthExpired = func() {
		enterOnce.Do(func() {
			close(observerEntered)
			<-releaseObserver
		})
	}

	h.start(t)

	rpcDone := make(chan error, 1)
	go func() {
		rpcDone <- h.host.GetClient().GM.SetActiveSession(context.Background())
	}()

	select {
	case <-observerEntered:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for auth observer goroutine to start")
	}

	// Retire generation 1 via probe timeout BEFORE the already-triggered observer
	// goroutine enters reportObservedAuthExpired / admitCallback.
	r := h.adapter.currentRun()
	if r == nil {
		t.Fatal("expected active generation 1 run")
	}
	syncCtx, syncCancel := context.WithTimeout(context.Background(), repairHealTimeout)
	defer syncCancel()
	if err := h.supervisor.Sync(syncCtx); err != nil {
		t.Fatalf("Sync() before probe advance error = %v", err)
	}
	clock.Advance(30 * time.Millisecond)
	h.awaitState(t, "probe degraded", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateDegraded
	})
	clock.Advance(25 * time.Millisecond)

	deadline := time.Now().Add(repairHealTimeout)
	for {
		r.admissionMu.Lock()
		admitting := r.admitting
		r.admissionMu.Unlock()
		if !admitting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for probe retirement to close admission; supervisor %+v", h.supervisor.Snapshot())
		}
		time.Sleep(time.Millisecond)
	}

	release()
	select {
	case err := <-rpcDone:
		if err == nil {
			t.Fatal("expected SetActiveSession() to fail with HTTP 401")
		}
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for SetActiveSession() to return")
	}

	h.awaitHealed(t, 0)
	if status := h.host.GoogleStatus(); !status.Connected || status.AuthExpired {
		t.Fatalf("status after heal = %+v, want connected and auth_expired cleared", status)
	}
}

func TestLoggedOutOutranksCredentialRepairDuringProbeRetirement(t *testing.T) {
	clock := newRepairHealManualClock(time.Now())
	h := newRepairHealHarnessWithClockAndPolicy(t, clock, bridge.Policy{
		ConnectTimeout:     repairHealTimeout,
		ProbeEvery:         15 * time.Millisecond,
		ProbeTimeout:       25 * time.Millisecond,
		LivenessTimeout:    30 * time.Millisecond,
		MinBackoff:         time.Millisecond,
		MaxBackoff:         20 * time.Millisecond,
		MaxSameFingerprint: 5,
		RepairRetryFloor:   5 * time.Millisecond,
	})
	if err := client.SaveSession(h.host.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}
	install401TransportClient(t, h)
	h.start(t)

	authStatusEntered := make(chan struct{})
	releaseAuthStatus := make(chan struct{})
	var releaseOnce sync.Once
	releaseStatus := func() {
		releaseOnce.Do(func() { close(releaseAuthStatus) })
	}
	defer releaseStatus()
	var authOnce sync.Once
	h.host.OnStatusChange = func(connected bool) {
		if !connected && h.host.GoogleStatus().AuthExpired {
			authOnce.Do(func() {
				close(authStatusEntered)
				<-releaseAuthStatus
			})
		}
	}

	logoutInHandler := make(chan struct{})
	releaseLogout := make(chan struct{})
	var releaseLogoutOnce sync.Once
	releaseLogoutFn := func() {
		releaseLogoutOnce.Do(func() { close(releaseLogout) })
	}
	defer releaseLogoutFn()
	var logoutOnce sync.Once
	origSessionInvalid := h.host.EventHandler.OnSessionInvalid
	h.host.EventHandler.OnSessionInvalid = func() {
		logoutOnce.Do(func() {
			close(logoutInHandler)
			<-releaseLogout
		})
		if origSessionInvalid != nil {
			origSessionInvalid()
		}
	}

	// 1. Observer sees 401, records FailureCredentialsExpired, and pauses in
	// OnStatusChange(false) before requestFinish runs.
	rpcDone := make(chan error, 1)
	go func() {
		rpcDone <- h.host.GetClient().GM.SetActiveSession(context.Background())
	}()
	select {
	case <-authStatusEntered:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for auth observer to enter OnStatusChange(false)")
	}

	// 2. GaiaLoggedOut enters handleEvent (admitted!) and blocks inside
	// OnSessionInvalid on its own release gate before classifying.
	logoutDone := make(chan struct{})
	go func() {
		defer close(logoutDone)
		h.transport(0).emit(&events.GaiaLoggedOut{})
	}()
	select {
	case <-logoutInHandler:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for GaiaLoggedOut to enter session invalidation")
	}

	// 3. Probe retirement cancels the run and closes admission while
	// GaiaLoggedOut is still in-flight before classifyEvent.
	r := h.adapter.currentRun()
	if r == nil {
		t.Fatal("expected active generation 1 run")
	}
	syncCtx, syncCancel := context.WithTimeout(context.Background(), repairHealTimeout)
	defer syncCancel()
	if err := h.supervisor.Sync(syncCtx); err != nil {
		t.Fatalf("Sync() before probe advance error = %v", err)
	}
	clock.Advance(30 * time.Millisecond)
	h.awaitState(t, "probe degraded", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateDegraded
	})
	clock.Advance(25 * time.Millisecond)

	deadline := time.Now().Add(repairHealTimeout)
	for {
		r.admissionMu.Lock()
		admitting := r.admitting
		r.admissionMu.Unlock()
		if !admitting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for probe retirement to close admission; supervisor %+v", h.supervisor.Snapshot())
		}
		time.Sleep(time.Millisecond)
	}

	// 4. Confirm GaiaLoggedOut remained blocked during probe retirement, then
	// release both gates so GaiaLoggedOut deletes the session, classifies
	// FailureReauthRequired, and overrides the earlier FailureCredentialsExpired.
	select {
	case <-logoutDone:
		t.Fatal("GaiaLoggedOut finished before probe retirement was established")
	default:
	}
	releaseStatus()
	releaseLogoutFn()
	select {
	case <-logoutDone:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for GaiaLoggedOut handler to finish")
	}
	select {
	case err := <-rpcDone:
		if err == nil {
			t.Fatal("expected SetActiveSession() to fail with HTTP 401")
		}
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for SetActiveSession() to return")
	}

	blocked := h.awaitState(t, "blocked on explicit logout", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateBlocked
	})
	if blocked.ErrorClass != bridge.FailureReauthRequired || blocked.ErrorFingerprint != "google_gaia_logged_out" {
		t.Fatalf("blocked = %+v, want reauth_required/google_gaia_logged_out", blocked)
	}
	select {
	case unexpected := <-h.repairStarted:
		t.Fatalf("unexpected credential repair after explicit logout: %+v", unexpected)
	default:
	}
	if got := h.transportCount(); got != 1 {
		t.Fatalf("generations started = %d, want 1", got)
	}
	if _, err := os.Stat(h.host.SessionPath); !os.IsNotExist(err) {
		t.Fatalf("session file stat error = %v, want not exist after GaiaLoggedOut", err)
	}
	if st := h.host.GoogleStatus(); st.AuthExpired || st.LastError != "Google Messages session invalidated; pair again" {
		t.Fatalf("status after GaiaLoggedOut = %+v, want AuthExpired=false and pair-again error", st)
	}
}

func TestProbe401RespectsLogoutAdmittedDuringRetirement(t *testing.T) {
	clock := newRepairHealManualClock(time.Now())
	h := newRepairHealHarnessWithClockAndPolicy(t, clock, bridge.Policy{
		ConnectTimeout:     repairHealTimeout,
		ProbeEvery:         15 * time.Millisecond,
		ProbeTimeout:       25 * time.Millisecond,
		LivenessTimeout:    30 * time.Millisecond,
		MinBackoff:         time.Millisecond,
		MaxBackoff:         20 * time.Millisecond,
		MaxSameFingerprint: 5,
		RepairRetryFloor:   5 * time.Millisecond,
	})
	if err := client.SaveSession(h.host.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}
	install401TransportClient(t, h)
	h.start(t)

	ft0 := h.transport(0)
	ft0.mu.Lock()
	ft0.probeErr = errors.New("HTTP 401 Unauthorized")
	ft0.onDisconnect = func() {
		ft0.emit(&events.GaiaLoggedOut{})
	}
	ft0.mu.Unlock()

	syncCtx, syncCancel := context.WithTimeout(context.Background(), repairHealTimeout)
	defer syncCancel()
	if err := h.supervisor.Sync(syncCtx); err != nil {
		t.Fatalf("Sync() before probe advance error = %v", err)
	}
	clock.Advance(30 * time.Millisecond)

	blocked := h.awaitState(t, "blocked on logout admitted during probe retirement", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateBlocked
	})
	if blocked.ErrorClass != bridge.FailureReauthRequired || blocked.ErrorFingerprint != "google_gaia_logged_out" {
		t.Fatalf("blocked = %+v, want reauth_required/google_gaia_logged_out", blocked)
	}
	select {
	case unexpected := <-h.repairStarted:
		t.Fatalf("unexpected credential repair after explicit logout: %+v", unexpected)
	default:
	}
	if got := h.transportCount(); got != 1 {
		t.Fatalf("generations started = %d, want 1", got)
	}
	if _, err := os.Stat(h.host.SessionPath); !os.IsNotExist(err) {
		t.Fatalf("session file stat error = %v, want not exist after GaiaLoggedOut", err)
	}
	if st := h.host.GoogleStatus(); st.AuthExpired || st.LastError != "Google Messages session invalidated; pair again" {
		t.Fatalf("status after GaiaLoggedOut = %+v, want AuthExpired=false and pair-again error", st)
	}
}

func TestLoggedOutOutranksCredentialRepairAfterObserverFinishes(t *testing.T) {
	h := newRepairHealHarness(t)
	if err := client.SaveSession(h.host.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}
	install401TransportClient(t, h)
	h.start(t)

	logoutEntered := make(chan struct{})
	releaseLogout := make(chan struct{})
	var releaseOnce sync.Once
	releaseLogoutFn := func() {
		releaseOnce.Do(func() { close(releaseLogout) })
	}
	defer releaseLogoutFn()

	var logoutHookOnce sync.Once
	origSessionInvalid := h.host.EventHandler.OnSessionInvalid
	h.host.EventHandler.OnSessionInvalid = func() {
		logoutHookOnce.Do(func() {
			close(logoutEntered)
			<-releaseLogout
		})
		if origSessionInvalid != nil {
			origSessionInvalid()
		}
	}

	ft0 := h.transport(0)
	disconnectEntered := make(chan struct{})
	var disconnectOnce sync.Once
	ft0.mu.Lock()
	ft0.onDisconnect = func() {
		disconnectOnce.Do(func() { close(disconnectEntered) })
	}
	ft0.mu.Unlock()

	// 1. Logout enters handleEvent (admitted) and pauses in OnSessionInvalid.
	logoutDone := make(chan struct{})
	go func() {
		defer close(logoutDone)
		ft0.emit(&events.GaiaLoggedOut{})
	}()
	select {
	case <-logoutEntered:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for GaiaLoggedOut to enter OnSessionInvalid")
	}

	// 2. Observer sees 401 and finishes completely: coordinate() chooses
	// FailureCredentialsExpired from r.finish, drains SetOnAuthExpired(nil),
	// and reaches Disconnect() / callbacks.Wait().
	if err := h.host.GetClient().GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}
	select {
	case <-disconnectEntered:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for coordinate() to choose expiry and reach Disconnect()")
	}

	// 3. Release logout so it deletes the session and records FailureReauthRequired.
	releaseLogoutFn()
	select {
	case <-logoutDone:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for GaiaLoggedOut handler to finish")
	}

	// 4. Result must be reauthentication with no credential repair.
	blocked := h.awaitState(t, "blocked on explicit logout", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateBlocked
	})
	if blocked.ErrorClass != bridge.FailureReauthRequired || blocked.ErrorFingerprint != "google_gaia_logged_out" {
		t.Fatalf("blocked = %+v, want reauth_required/google_gaia_logged_out", blocked)
	}
	select {
	case unexpected := <-h.repairStarted:
		t.Fatalf("unexpected credential repair after explicit logout: %+v", unexpected)
	default:
	}
	if got := h.transportCount(); got != 1 {
		t.Fatalf("generations started = %d, want 1", got)
	}
	if _, err := os.Stat(h.host.SessionPath); !os.IsNotExist(err) {
		t.Fatalf("session file stat error = %v, want not exist after GaiaLoggedOut", err)
	}
	if h.host.GoogleStatus().AuthExpired {
		t.Fatalf("status after GaiaLoggedOut = %+v, want AuthExpired=false", h.host.GoogleStatus())
	}
}

func TestCurrentLogoutDeletesSessionAfterObserverClosesAdmission(t *testing.T) {
	h := newRepairHealHarness(t)
	if err := client.SaveSession(h.host.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}
	install401TransportClient(t, h)
	h.start(t)

	r := h.adapter.currentRun()
	if r == nil {
		t.Fatal("expected active generation 1 run")
	}

	disconnectEntered := make(chan struct{})
	releaseDisconnect := make(chan struct{})
	var releaseOnce sync.Once
	releaseDisconnectFn := func() {
		releaseOnce.Do(func() { close(releaseDisconnect) })
	}
	defer releaseDisconnectFn()

	ft0 := h.transport(0)
	var disconnectOnce sync.Once
	ft0.mu.Lock()
	ft0.onDisconnect = func() {
		disconnectOnce.Do(func() {
			close(disconnectEntered)
			<-releaseDisconnect
		})
	}
	ft0.mu.Unlock()

	// Background 401 observer fires first, closes normal admission via
	// requestFinish, and coordinate() pauses in Disconnect().
	if err := h.host.GetClient().GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}
	select {
	case <-disconnectEntered:
	case <-time.After(repairHealTimeout):
		t.Fatal("timed out waiting for coordinate() to enter Disconnect()")
	}

	r.admissionMu.Lock()
	admitting := r.admitting
	r.admissionMu.Unlock()
	if admitting {
		t.Fatal("expected normal callback admission to be closed after observer 401")
	}

	// An already-received GaiaLoggedOut entering handleEvent before Disconnect()
	// finishes must still be admitted, delete the session, and block repair.
	ft0.emit(&events.GaiaLoggedOut{})
	releaseDisconnectFn()

	blocked := h.awaitState(t, "blocked on explicit logout after background 401", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateBlocked
	})
	if blocked.ErrorClass != bridge.FailureReauthRequired || blocked.ErrorFingerprint != "google_gaia_logged_out" {
		t.Fatalf("blocked = %+v, want reauth_required/google_gaia_logged_out", blocked)
	}
	select {
	case unexpected := <-h.repairStarted:
		t.Fatalf("unexpected credential repair after explicit logout: %+v", unexpected)
	default:
	}
	if got := h.transportCount(); got != 1 {
		t.Fatalf("generations started = %d, want 1", got)
	}
	if _, err := os.Stat(h.host.SessionPath); !os.IsNotExist(err) {
		t.Fatalf("session file stat error = %v, want not exist after GaiaLoggedOut", err)
	}
	if h.host.GoogleStatus().AuthExpired {
		t.Fatalf("status after GaiaLoggedOut = %+v, want AuthExpired=false", h.host.GoogleStatus())
	}
}

func TestLateLogoutAfterDisconnectCancelsRepairBeforeSuccessor(t *testing.T) {
	t.Run("dispatched while repair is active before successor starts", func(t *testing.T) {
		h := newRepairHealHarness(t)
		if err := client.SaveSession(h.host.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
			t.Fatalf("SaveSession() error = %v", err)
		}
		install401TransportClient(t, h)
		h.start(t)

		gen1Run := h.adapter.currentRun()
		if gen1Run == nil {
			t.Fatal("expected active generation 1 run")
		}
		gen1Transport := h.transport(0)

		// Trigger 401 via background RPC observer so generation 1 tears down,
		// Disconnect returns, logout admission closes, and repair starts.
		if err := h.host.GetClient().GM.SetActiveSession(context.Background()); err == nil {
			t.Fatal("expected SetActiveSession() to fail with HTTP 401")
		}
		select {
		case trigger := <-h.repairStarted:
			if trigger.Class != bridge.FailureCredentialsExpired {
				t.Fatalf("repair trigger = %+v, want credentials_expired", trigger)
			}
		case <-time.After(repairHealTimeout):
			t.Fatalf("timed out waiting for credential repair to start; supervisor %+v", h.supervisor.Snapshot())
		}

		gen1Run.admissionMu.Lock()
		admittingLogout := gen1Run.admittingLogout
		gen1Run.admissionMu.Unlock()
		if admittingLogout {
			t.Fatal("expected logout admission to be closed after Disconnect returned")
		}

		// Now dispatch the already-decoded GaiaLoggedOut from generation 1's reader
		// before any successor generation starts.
		gen1Transport.emit(&events.GaiaLoggedOut{})

		blocked := h.awaitState(t, "blocked on late logout before successor", func(snapshot bridge.Snapshot) bool {
			return snapshot.State == bridge.StateBlocked
		})
		if blocked.ErrorClass != bridge.FailureReauthRequired || blocked.ErrorFingerprint != "google_gaia_logged_out" {
			t.Fatalf("blocked = %+v, want reauth_required/google_gaia_logged_out", blocked)
		}
		if got := h.transportCount(); got != 1 {
			t.Fatalf("generations started = %d, want 1 (canceled repair must not start successor)", got)
		}
		if _, err := os.Stat(h.host.SessionPath); !os.IsNotExist(err) {
			t.Fatalf("session file stat error = %v, want not exist after late GaiaLoggedOut", err)
		}
		st := h.host.GoogleStatus()
		if st.AuthExpired || st.Paired || !st.NeedsPairing || st.LastError != "Google Messages session invalidated; pair again" {
			t.Fatalf("status after late GaiaLoggedOut = %+v, want AuthExpired=false Paired=false NeedsPairing=true pair-again error", st)
		}
	})

	t.Run("dispatched after Disconnect while callbacks still draining", func(t *testing.T) {
		h := newRepairHealHarness(t)
		if err := client.SaveSession(h.host.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
			t.Fatalf("SaveSession() error = %v", err)
		}
		install401TransportClient(t, h)
		h.start(t)

		gen1Run := h.adapter.currentRun()
		if gen1Run == nil {
			t.Fatal("expected active generation 1 run")
		}
		gen1Transport := h.transport(0)

		// Pause an already-admitted event callback inside OnConversationsChange so
		// coordinate() finishes Disconnect() and closes logout admission, then waits
		// in callbacks.Wait().
		callbackInFlight := make(chan struct{})
		releaseCallback := make(chan struct{})
		var releaseCBOnce sync.Once
		releaseCB := func() { releaseCBOnce.Do(func() { close(releaseCallback) }) }
		defer releaseCB()
		var cbOnce sync.Once
		h.host.OnConversationsChange = func() {
			cbOnce.Do(func() {
				close(callbackInFlight)
				<-releaseCallback
			})
		}
		callbackDone := make(chan struct{})
		go func() {
			defer close(callbackDone)
			gen1Transport.emit(&gmproto.Conversation{ConversationID: "hold-callbacks-wait"})
		}()
		select {
		case <-callbackInFlight:
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for admitted conversation callback to pause")
		}

		disconnectReturned := make(chan struct{})
		gen1Transport.mu.Lock()
		gen1Transport.onDisconnect = func() { close(disconnectReturned) }
		gen1Transport.mu.Unlock()

		if err := h.host.GetClient().GM.SetActiveSession(context.Background()); err == nil {
			t.Fatal("expected SetActiveSession() to fail with HTTP 401")
		}
		select {
		case <-disconnectReturned:
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for Disconnect() during 401 teardown")
		}

		deadline := time.Now().Add(repairHealTimeout)
		for {
			gen1Run.admissionMu.Lock()
			admittingLogout := gen1Run.admittingLogout
			gen1Run.admissionMu.Unlock()
			if !admittingLogout {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for logout admission to close after Disconnect")
			}
			time.Sleep(time.Millisecond)
		}

		// Dispatch late GaiaLoggedOut while coordinate() is waiting on callbacks.Wait():
		// it must not touch callbacks.Add or deadlock, and once the held callback
		// finishes, the supervisor must block on reauth with the session deleted.
		gen1Transport.emit(&events.GaiaLoggedOut{})
		releaseCB()
		select {
		case <-callbackDone:
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for held conversation callback to return")
		}

		blocked := h.awaitState(t, "blocked on late logout during callbacks wait", func(snapshot bridge.Snapshot) bool {
			return snapshot.State == bridge.StateBlocked
		})
		if blocked.ErrorClass != bridge.FailureReauthRequired || blocked.ErrorFingerprint != "google_gaia_logged_out" {
			t.Fatalf("blocked = %+v, want reauth_required/google_gaia_logged_out", blocked)
		}
		select {
		case unexpected := <-h.repairStarted:
			t.Fatalf("unexpected credential repair after late logout: %+v", unexpected)
		default:
		}
		if got := h.transportCount(); got != 1 {
			t.Fatalf("generations started = %d, want 1", got)
		}
		if _, err := os.Stat(h.host.SessionPath); !os.IsNotExist(err) {
			t.Fatalf("session file stat error = %v, want not exist after late GaiaLoggedOut", err)
		}
		if st := h.host.GoogleStatus(); st.AuthExpired || st.Paired || !st.NeedsPairing {
			t.Fatalf("status = %+v, want AuthExpired=false Paired=false NeedsPairing=true", st)
		}
	})
}

func TestLateLogoutAfterSuccessorStartsIsDropped(t *testing.T) {
	h := newRepairHealHarness(t)
	if err := client.SaveSession(h.host.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}
	install401TransportClient(t, h)
	h.start(t)

	gen1Transport := h.transport(0)

	// Fail generation 1 via background 401 and let repair bring generation 2 online.
	if err := h.host.GetClient().GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}
	h.awaitHealed(t, 0)

	// A late GaiaLoggedOut from generation 1's reader after generation 2 owns the
	// session must be dropped without disturbing generation 2 or deleting SessionPath.
	gen1Transport.emit(&events.GaiaLoggedOut{})
	syncCtx, syncCancel := context.WithTimeout(context.Background(), repairHealTimeout)
	defer syncCancel()
	if err := h.supervisor.Sync(syncCtx); err != nil {
		t.Fatalf("Sync() after stale late logout error = %v", err)
	}

	if snap := h.supervisor.Snapshot(); snap.State != bridge.StateOnline || snap.Generation != 2 {
		t.Fatalf("generation 2 snapshot = %+v, want StateOnline at generation 2", snap)
	}
	if _, err := os.Stat(h.host.SessionPath); err != nil {
		t.Fatalf("session file stat error = %v, want preserved for generation 2", err)
	}
	if st := h.host.GoogleStatus(); !st.Connected || !st.Paired || st.AuthExpired {
		t.Fatalf("generation 2 status = %+v, want Connected=true Paired=true AuthExpired=false", st)
	}
}

func TestStaleGenerationAuthExpiredDoesNotAffectNewGeneration(t *testing.T) {
	h := newRepairHealHarness(t)
	h.start(t)

	gen1Run := h.adapter.currentRun()
	if gen1Run == nil {
		t.Fatal("expected active generation 1 run")
	}
	// Fail generation 1 via ping 401 and heal into generation 2.
	h.transport(0).emit(&events.PingFailed{
		ErrorCount: 1,
		Error:      errors.New("HTTP 401"),
	})
	h.awaitHealed(t, 0)

	// A delayed auth-expired callback from generation 1 must be ignored once
	// generation 1 retired and must not interrupt generation 2.
	if gen1Run.reportError(errors.New("google messages /$rpc/.../AckMessages: HTTP 401 Unauthorized")) {
		t.Fatal("stale generation 1 reportError() unexpectedly succeeded")
	}
	if snap := h.supervisor.Snapshot(); snap.State != bridge.StateOnline || snap.Generation != 2 {
		t.Fatalf("generation 2 snapshot = %+v, want StateOnline at generation 2", snap)
	}
}

type blocking401OperationClient struct {
	started     chan struct{}
	release     chan struct{}
	once        sync.Once
	blockUpload bool
}

func (c *blocking401OperationClient) blockAndFail() error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return errors.New("HTTP 401: invalid authentication credentials")
}

func (c *blocking401OperationClient) GetConversation(context.Context, string) (*gmproto.Conversation, error) {
	return &gmproto.Conversation{ConversationID: "conv-1"}, nil
}

func (c *blocking401OperationClient) SendMessage(context.Context, *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	return nil, c.blockAndFail()
}

func (c *blocking401OperationClient) UploadMedia(context.Context, []byte, string, string) (*gmproto.MediaContent, error) {
	if c.blockUpload {
		return nil, c.blockAndFail()
	}
	return &gmproto.MediaContent{MediaID: "media-1"}, nil
}

func (c *blocking401OperationClient) SendReaction(context.Context, *gmproto.SendReactionRequest) (*gmproto.SendReactionResponse, error) {
	return nil, c.blockAndFail()
}

func (c *blocking401OperationClient) MarkRead(context.Context, string, string) error {
	return c.blockAndFail()
}

func (c *blocking401OperationClient) DownloadMedia(context.Context, string, []byte) ([]byte, string, error) {
	return nil, "", c.blockAndFail()
}

func TestOldClientOperations401DoNotDropRepairedGeneration(t *testing.T) {
	runOldClientCase := func(t *testing.T, name string, invoke func(h *repairHealHarness, oldCli *client.Client, op *blocking401OperationClient) error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			h := newRepairHealHarness(t)
			h.start(t)

			oldCli := h.host.GetClient()
			if oldCli == nil {
				t.Fatal("expected generation 1 client")
			}
			op := &blocking401OperationClient{
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			errCh := make(chan error, 1)
			go func() {
				errCh <- invoke(h, oldCli, op)
			}()
			select {
			case <-op.started:
			case <-time.After(repairHealTimeout):
				t.Fatalf("%s never entered generation 1 client call", name)
			}

			// Generation 1 fails auth and heals into generation 2 while the old operation is in flight.
			h.transport(0).emit(&events.PingFailed{
				ErrorCount: 1,
				Error:      errors.New("HTTP 401 Unauthorized"),
			})
			h.awaitHealed(t, 0)

			// Now let the in-flight operation on oldCli finish with HTTP 401.
			close(op.release)
			select {
			case err := <-errCh:
				if err == nil {
					t.Fatalf("%s unexpectedly succeeded on 401", name)
				}
			case <-time.After(repairHealTimeout):
				t.Fatalf("%s did not return after release", name)
			}

			// Generation 2 must remain healthy and online.
			time.Sleep(15 * time.Millisecond)
			if snap := h.supervisor.Snapshot(); snap.State != bridge.StateOnline || snap.Generation != 2 {
				t.Fatalf("%s old-client 401 dropped generation 2: %+v", name, snap)
			}
			if status := h.host.GoogleStatus(); !status.Connected || status.AuthExpired {
				t.Fatalf("%s old-client 401 mutated generation 2 status: %+v", name, status)
			}
		})
	}

	runOldClientCase(t, "SendText", func(h *repairHealHarness, oldCli *client.Client, op *blocking401OperationClient) error {
		prev := textSendClientFor
		textSendClientFor = func(cli *client.Client) textSendClient {
			if cli == oldCli {
				return op
			}
			return prev(cli)
		}
		defer func() { textSendClientFor = prev }()
		_, err := h.adapter.SendText(context.Background(), bridge.TextRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
			Body:         "hello",
			RequestID:    "req-text",
		})
		return err
	})

	runOldClientCase(t, "SendMedia", func(h *repairHealHarness, oldCli *client.Client, op *blocking401OperationClient) error {
		prev := mediaSendClientFor
		mediaSendClientFor = func(cli *client.Client) mediaSendClient {
			if cli == oldCli {
				return op
			}
			return prev(cli)
		}
		defer func() { mediaSendClientFor = prev }()
		_, err := h.adapter.SendMedia(context.Background(), bridge.MediaRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
			Reader:       bytes.NewReader([]byte("img")),
			Size:         3,
			Filename:     "a.png",
			MIME:         "image/png",
			RequestID:    "req-media",
		})
		return err
	})

	runOldClientCase(t, "SendMediaUpload", func(h *repairHealHarness, oldCli *client.Client, op *blocking401OperationClient) error {
		op.blockUpload = true
		prev := mediaSendClientFor
		mediaSendClientFor = func(cli *client.Client) mediaSendClient {
			if cli == oldCli {
				return op
			}
			return prev(cli)
		}
		defer func() { mediaSendClientFor = prev }()
		_, err := h.adapter.SendMedia(context.Background(), bridge.MediaRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
			Reader:       bytes.NewReader([]byte("img")),
			Size:         3,
			Filename:     "a.png",
			MIME:         "image/png",
			RequestID:    "req-media-upload",
		})
		return err
	})

	runOldClientCase(t, "SendReaction", func(h *repairHealHarness, oldCli *client.Client, op *blocking401OperationClient) error {
		prev := reactionSendClientFor
		reactionSendClientFor = func(cli *client.Client) reactionSendClient {
			if cli == oldCli {
				return op
			}
			return prev(cli)
		}
		defer func() { reactionSendClientFor = prev }()
		_, err := h.adapter.SendReaction(context.Background(), bridge.ReactionRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
			Target:       bridge.MessageRef{RemoteID: "msg-1"},
			Emoji:        "👍",
			Action:       bridge.ReactionAdd,
			RequestID:    "req-react",
		})
		return err
	})

	runOldClientCase(t, "MarkRead", func(h *repairHealHarness, oldCli *client.Client, op *blocking401OperationClient) error {
		prev := readSendClientFor
		readSendClientFor = func(cli *client.Client) readSendClient {
			if cli == oldCli {
				return op
			}
			return prev(cli)
		}
		defer func() { readSendClientFor = prev }()
		return h.adapter.MarkRead(context.Background(), bridge.ReadReceiptRequest{
			Conversation: bridge.ConversationRef{RemoteID: "conv-1"},
			Messages:     []bridge.MessageRef{{RemoteID: "msg-1"}},
		})
	})

	runOldClientCase(t, "DownloadMedia", func(h *repairHealHarness, oldCli *client.Client, op *blocking401OperationClient) error {
		prev := downloadClientFor
		downloadClientFor = func(cli *client.Client) downloadClient {
			if cli == oldCli {
				return op
			}
			return prev(cli)
		}
		defer func() { downloadClientFor = prev }()
		_, err := h.adapter.DownloadMedia(context.Background(), "google-primary", bridge.MediaRef{
			Opaque: []byte(`{"v":1,"media_id":"m-1","decryption_key":"0011"}`),
		})
		return err
	})
}

type connectHookTransport struct {
	*fakeTransport
	onConnect func(ctx context.Context) error
}

func (c *connectHookTransport) Connect(ctx context.Context) error {
	if c.onConnect != nil {
		return c.onConnect(ctx)
	}
	return c.fakeTransport.Connect(ctx)
}

func TestStartRegistersAuthObserverBeforeConnectAndClearsOnError(t *testing.T) {
	t.Run("401 during Connect still triggers repair when Connect returns nil", func(t *testing.T) {
		h := newRepairHealHarness(t)
		var firstAttempt atomicBool
		h.adapter.newClient = func() (*client.Client, transportClient, error) {
			ft := &fakeTransport{}
			h.mu.Lock()
			h.transports = append(h.transports, ft)
			h.mu.Unlock()
			legacy, err := client.NewFromSessionWithOptions(
				&client.SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
				zerolog.Nop(),
				client.ClientOptions{
					TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
						return roundTripFunc(func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusUnauthorized,
								Status:     "401 Unauthorized",
								Header:     http.Header{},
								Body:       io.NopCloser(strings.NewReader("")),
								Request:    req,
							}, nil
						})
					},
				},
			)
			if err != nil {
				t.Fatalf("NewFromSessionWithOptions() error = %v", err)
			}
			if firstAttempt.swap(true) == false {
				return legacy, &connectHookTransport{
					fakeTransport: ft,
					onConnect: func(ctx context.Context) error {
						// Fire an RPC 401 before Connect returns.
						_ = legacy.GM.SetActiveSession(ctx)
						return nil
					},
				}, nil
			}
			return legacy, ft, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), repairHealTimeout)
		defer cancel()
		if err := h.supervisor.Start(ctx, bridge.StartRequest{}); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		h.awaitHealed(t, 0)
	})

	t.Run("Connect error clears auth observer", func(t *testing.T) {
		host := newTestApp(t)
		a := New("google-primary", host, func() bool { return true })
		var captured *client.Client
		ft := &fakeTransport{connectErr: errors.New("connect failed")}
		a.newClient = func() (*client.Client, transportClient, error) {
			var err error
			captured, err = client.NewFromSessionWithOptions(
				&client.SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
				zerolog.Nop(),
				client.ClientOptions{
					TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
						return roundTripFunc(func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusUnauthorized,
								Status:     "401 Unauthorized",
								Header:     http.Header{},
								Body:       io.NopCloser(strings.NewReader("")),
								Request:    req,
							}, nil
						})
					},
				},
			)
			if err != nil {
				t.Fatalf("NewFromSessionWithOptions() error = %v", err)
			}
			return captured, ft, nil
		}
		_, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
		if err == nil {
			t.Fatal("expected Start() error on Connect failure")
		}
		if captured == nil {
			t.Fatal("expected client to be constructed")
		}
		// Observer must have been cleared on Connect error so post-Connect 401s do not
		// fire the closed run's callback or mark o.triggered=true.
		if err := captured.GM.SetActiveSession(context.Background()); err == nil {
			t.Fatal("expected SetActiveSession() to fail with HTTP 401")
		}
		if host.GoogleStatus().AuthExpired {
			t.Fatal("cleared auth observer still marked host auth_expired after Connect error")
		}
		// Register a counting callback and send another qualifying RPC 401. If Start
		// failed to clear the observer on Connect error, the first 401 consumed the
		// one-shot trigger and this callback will never run.
		var callbackCount atomic.Int32
		callbackDone := make(chan struct{})
		var callbackOnce sync.Once
		captured.SetOnAuthExpired(func(error) {
			callbackCount.Add(1)
			callbackOnce.Do(func() { close(callbackDone) })
		})
		if err := captured.GM.SetActiveSession(context.Background()); err == nil {
			t.Fatal("expected second SetActiveSession() to fail with HTTP 401")
		}
		select {
		case <-callbackDone:
		case <-time.After(repairHealTimeout):
			t.Fatal("new auth observer callback did not fire (stale Connect-error observer was still attached)")
		}
		captured.SetOnAuthExpired(nil)
		if got := callbackCount.Load(); got != 1 {
			t.Fatalf("callbackCount = %d, want 1", got)
		}
	})

	t.Run("Connect error after observer 401 publishes failure status once", func(t *testing.T) {
		host := newTestApp(t)
		var statusCalls atomic.Int32
		host.OnStatusChange = func(connected bool) {
			if !connected {
				statusCalls.Add(1)
			}
		}
		a := New("google-primary", host, func() bool { return true })
		ft := &fakeTransport{}
		a.newClient = func() (*client.Client, transportClient, error) {
			legacy, err := client.NewFromSessionWithOptions(
				&client.SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
				zerolog.Nop(),
				client.ClientOptions{
					TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
						return roundTripFunc(func(req *http.Request) (*http.Response, error) {
							return &http.Response{
								StatusCode: http.StatusUnauthorized,
								Status:     "401 Unauthorized",
								Header:     http.Header{},
								Body:       io.NopCloser(strings.NewReader("")),
								Request:    req,
							}, nil
						})
					},
				},
			)
			if err != nil {
				t.Fatalf("NewFromSessionWithOptions() error = %v", err)
			}
			return legacy, &connectHookTransport{
				fakeTransport: ft,
				onConnect: func(ctx context.Context) error {
					_ = legacy.GM.SetActiveSession(ctx)
					return errors.New("HTTP 401 Unauthorized")
				},
			}, nil
		}

		_, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
		if err == nil {
			t.Fatal("expected Start() error")
		}
		if got := statusCalls.Load(); got != 1 {
			t.Fatalf("OnStatusChange(false) count = %d, want 1", got)
		}
	})
}

func TestReadyEventCannotUndoAuthFailure(t *testing.T) {
	t.Run("in-flight Ready finishes before AuthExpired", func(t *testing.T) {
		host := newTestApp(t)
		a := New("google-primary", host, func() bool { return true })
		ft := &fakeTransport{}
		a.newClient = func() (*client.Client, transportClient, error) {
			return client.NewForPairing(zerolog.Nop()), ft, nil
		}

		readyStarted := make(chan struct{})
		releaseReady := make(chan struct{})
		var readyOnce sync.Once
		var statusMu sync.Mutex
		var statusEvents []bool
		host.OnStatusChange = func(connected bool) {
			statusMu.Lock()
			statusEvents = append(statusEvents, connected)
			statusMu.Unlock()
			if connected {
				readyOnce.Do(func() {
					close(readyStarted)
					<-releaseReady
				})
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), repairHealTimeout)
		defer cancel()
		startedRun, err := a.Start(ctx, bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), repairHealTimeout)
			defer stopCancel()
			_ = startedRun.Stop(stopCtx)
		}()

		go ft.emit(&events.NoDataReceived{})
		select {
		case <-readyStarted:
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for Ready() to enter OnStatusChange")
		}

		applyEntered := make(chan struct{})
		var applyOnce sync.Once
		a.currentRun().beforeApplyFailureStatus = func() {
			applyOnce.Do(func() { close(applyEntered) })
		}

		reportDone := make(chan bool, 1)
		go func() {
			reportDone <- a.currentRun().reportError(errors.New("HTTP 401 Unauthorized"))
		}()
		select {
		case <-applyEntered:
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for reportError() to enter applyFailureStatus")
		}
		select {
		case <-reportDone:
			t.Fatal("reportError() returned while in-flight Ready() was still publishing")
		case <-time.After(25 * time.Millisecond):
		}

		// While Ready() is still blocked in OnStatusChange(true), the auth
		// failure must NOT have published yet.
		statusMu.Lock()
		midEvents := append([]bool(nil), statusEvents...)
		statusMu.Unlock()
		if !slices.Equal(midEvents, []bool{true}) {
			t.Fatalf("published status events while Ready() in-flight = %v, want [true]", midEvents)
		}
		if status := host.GoogleStatus(); !status.Connected || status.AuthExpired {
			t.Fatalf("status while Ready() in-flight = %+v, want Connected=true AuthExpired=false (auth failure published too early)", status)
		}

		close(releaseReady)
		select {
		case reported := <-reportDone:
			if !reported {
				t.Fatal("expected reportError() to report 401")
			}
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for reportError()")
		}

		statusMu.Lock()
		finalEvents := append([]bool(nil), statusEvents...)
		statusMu.Unlock()
		if !slices.Equal(finalEvents, []bool{true, false}) {
			t.Fatalf("published status events = %v, want [true false] in exact order", finalEvents)
		}
		status := host.GoogleStatus()
		if status.Connected || !status.AuthExpired {
			t.Fatalf("status = %+v, want Connected=false AuthExpired=true after Ready+401 race", status)
		}
	})

	t.Run("subsequent readiness event after AuthExpired is ignored", func(t *testing.T) {
		host := newTestApp(t)
		authStatusStarted := make(chan struct{})
		releaseAuthStatus := make(chan struct{})
		var authStatusOnce sync.Once
		var releaseOnce sync.Once
		releaseAuth := func() {
			releaseOnce.Do(func() { close(releaseAuthStatus) })
		}
		defer releaseAuth()
		var statusMu sync.Mutex
		var statusEvents []bool
		host.OnStatusChange = func(connected bool) {
			statusMu.Lock()
			statusEvents = append(statusEvents, connected)
			statusMu.Unlock()
			if !connected {
				authStatusOnce.Do(func() {
					close(authStatusStarted)
					<-releaseAuthStatus
				})
			}
		}
		a := New("google-primary", host, func() bool { return true })
		ft := &fakeTransport{}
		a.newClient = func() (*client.Client, transportClient, error) {
			return client.NewForPairing(zerolog.Nop()), ft, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), repairHealTimeout)
		defer cancel()
		startedRun, err := a.Start(ctx, bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), repairHealTimeout)
			defer stopCancel()
			_ = startedRun.Stop(stopCtx)
		}()

		r := startedRun.(*run)
		failureDone := make(chan struct{})
		go func() {
			defer close(failureDone)
			r.applyFailureStatus(bridge.OpError{
				Class:       bridge.FailureCredentialsExpired,
				Operation:   "operation",
				Fingerprint: "google_auth_expired",
				Cause:       errors.New("HTTP 401 Unauthorized"),
			})
		}()
		select {
		case <-authStatusStarted:
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for applyFailureStatus() to enter OnStatusChange(false)")
		}

		// Emit readiness while OnStatusChange(false) is paused. If readyOnce were
		// consumed after AuthExpired published, this would publish Ready(true)
		// (or block) before AuthExpired finished.
		emitDone := make(chan struct{})
		go func() {
			defer close(emitDone)
			ft.emit(&events.NoDataReceived{})
		}()
		select {
		case <-emitDone:
		case <-time.After(repairHealTimeout):
			t.Fatal("NoDataReceived blocked while OnStatusChange(false) paused (readyOnce not consumed before publishing)")
		}

		statusMu.Lock()
		midEvents := append([]bool(nil), statusEvents...)
		statusMu.Unlock()
		if !slices.Equal(midEvents, []bool{false}) {
			t.Fatalf("published status events while OnStatusChange(false) paused = %v, want [false]", midEvents)
		}
		if status := host.GoogleStatus(); status.Connected || !status.AuthExpired {
			t.Fatalf("status while OnStatusChange(false) paused = %+v, want Connected=false AuthExpired=true", status)
		}

		releaseAuth()
		select {
		case <-failureDone:
		case <-time.After(repairHealTimeout):
			t.Fatal("timed out waiting for applyFailureStatus() to finish")
		}

		statusMu.Lock()
		finalEvents := append([]bool(nil), statusEvents...)
		statusMu.Unlock()
		if !slices.Equal(finalEvents, []bool{false}) {
			t.Fatalf("published status events = %v, want [false] (late readiness must not publish)", finalEvents)
		}
		status := host.GoogleStatus()
		if status.Connected || !status.AuthExpired {
			t.Fatalf("status = %+v, want Connected=false AuthExpired=true after late readiness event", status)
		}
	})
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (b *atomicBool) swap(n bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	prev := b.v
	b.v = n
	return prev
}

// repairHealHarness wires one real Adapter to one real Supervisor on the wall
// clock with millisecond policy, plus a repairer that hands each attempt to
// the test, which fails a scripted number of them before one succeeds.
type repairHealHarness struct {
	host          *app.App
	adapter       *Adapter
	supervisor    *bridge.Supervisor
	repairStarted chan bridge.OpError
	repairResult  chan error

	mu         sync.Mutex
	transports []*fakeTransport
	repairs    int
	repairedAt []time.Time
}

func newRepairHealHarness(t *testing.T) *repairHealHarness {
	t.Helper()
	return newRepairHealHarnessWithClockAndPolicy(t, repairHealClock{}, bridge.Policy{
		ConnectTimeout:     repairHealTimeout,
		ProbeEvery:         time.Hour,
		ProbeTimeout:       time.Second,
		LivenessTimeout:    time.Hour,
		MinBackoff:         time.Millisecond,
		MaxBackoff:         20 * time.Millisecond,
		MaxSameFingerprint: 5,
		RepairRetryFloor:   5 * time.Millisecond,
	})
}

func newRepairHealHarnessWithClockAndPolicy(
	t *testing.T,
	clock bridge.Clock,
	policy bridge.Policy,
) *repairHealHarness {
	t.Helper()
	h := &repairHealHarness{
		host:          newTestApp(t),
		repairStarted: make(chan bridge.OpError),
		repairResult:  make(chan error),
	}
	h.adapter = New("google-primary", h.host, func() bool { return true })
	h.adapter.newClient = func() (*client.Client, transportClient, error) {
		transport := &fakeTransport{}
		h.mu.Lock()
		h.transports = append(h.transports, transport)
		h.mu.Unlock()
		return newLegacyClient(t), transport, nil
	}
	repairer := bridge.CredentialRepairFunc(func(ctx context.Context, _ string, failure bridge.OpError) error {
		h.mu.Lock()
		h.repairs++
		h.repairedAt = append(h.repairedAt, time.Now())
		h.mu.Unlock()
		select {
		case h.repairStarted <- failure:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-h.repairResult:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	supervisor, err := bridge.NewSupervisor(
		"google-primary",
		bridge.PlatformGoogle,
		h.adapter,
		policy,
		clock,
		&repairHealRandom{r: rand.New(rand.NewSource(1022))},
		bridge.WithCredentialRepairer(repairer),
	)
	if err != nil {
		t.Fatalf("NewSupervisor() error = %v", err)
	}
	h.supervisor = supervisor
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), repairHealTimeout)
		defer cancel()
		if err := supervisor.Stop(ctx); err != nil {
			t.Errorf("Supervisor.Stop() error = %v", err)
		}
	})
	return h
}

func (h *repairHealHarness) transport(index int) *fakeTransport {
	h.mu.Lock()
	defer h.mu.Unlock()
	if index >= len(h.transports) {
		return nil
	}
	return h.transports[index]
}

func (h *repairHealHarness) transportCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.transports)
}

// start brings generation 1 online the way libgm does: a long-poll event.
func (h *repairHealHarness) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), repairHealTimeout)
	defer cancel()
	if err := h.supervisor.Start(ctx, bridge.StartRequest{}); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	h.awaitTransport(t, 0).emit(&gmproto.Conversation{ConversationID: "ready"})
	h.awaitState(t, "generation 1 online", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateOnline && snapshot.Generation == 1
	})
}

// awaitHealed fails the first `failures` repair attempts the way the
// incident's refresh failed, lets the next one succeed, and waits for the
// repaired generation 2 to come online. Each failed attempt must be retried,
// never parked, and no generation may start before a repair succeeds.
func (h *repairHealHarness) awaitHealed(t *testing.T, failures int) {
	t.Helper()
	for attempt := 1; attempt <= failures+1; attempt++ {
		var trigger bridge.OpError
		select {
		case trigger = <-h.repairStarted:
		case <-time.After(repairHealTimeout):
			t.Fatalf("repair attempt %d never started; supervisor %+v", attempt, h.supervisor.Snapshot())
		}
		if trigger.Class != bridge.FailureCredentialsExpired || trigger.Fingerprint != "google_auth_expired" {
			t.Fatalf("attempt %d trigger = %+v, want credentials_expired/google_auth_expired", attempt, trigger)
		}
		repairing := h.supervisor.Snapshot()
		if repairing.State != bridge.StateRepairingCredentials || repairing.Generation != 1 ||
			repairing.RepairAttempts != attempt {
			t.Fatalf("attempt %d snapshot = %+v, want generation 1 repairing, attempt %d", attempt, repairing, attempt)
		}
		if status := h.host.GoogleStatus(); !status.AuthExpired || status.Connected {
			t.Fatalf("status during repair = %+v, want auth_expired and disconnected", status)
		}
		if h.transport(1) != nil {
			t.Fatalf("a generation started before any repair succeeded (attempt %d)", attempt)
		}
		if attempt <= failures {
			h.repairResult <- errors.New("refresh Google cookies: query cookies: database disk image is malformed")
			continue
		}
		h.repairResult <- nil
	}
	h.awaitTransport(t, 1).emit(&gmproto.Conversation{ConversationID: "ready-again"})
	online := h.awaitState(t, "repaired generation 2 online", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateOnline && snapshot.Generation == 2
	})
	if online.LastRepairOutcome != bridge.RepairOutcomeSucceeded {
		t.Fatalf("last repair outcome = %q, want succeeded", online.LastRepairOutcome)
	}
	h.mu.Lock()
	repairs, starts := h.repairs, len(h.transports)
	repairedAt := append([]time.Time(nil), h.repairedAt...)
	h.mu.Unlock()
	if repairs != failures+1 {
		t.Fatalf("repair attempts = %d, want %d failures then one success", repairs, failures+1)
	}
	if starts != 2 {
		t.Fatalf("generations started = %d, want 2 (none before the repair worked)", starts)
	}
	for i := 1; i < len(repairedAt); i++ {
		if gap := repairedAt[i].Sub(repairedAt[i-1]); gap < 5*time.Millisecond {
			t.Fatalf("repair %d retried %s after the last, under the 5ms floor", i+1, gap)
		}
	}
}

func (h *repairHealHarness) awaitTransport(t *testing.T, index int) *fakeTransport {
	t.Helper()
	deadline := time.Now().Add(repairHealTimeout)
	for time.Now().Before(deadline) {
		if transport := h.transport(index); transport != nil && transport.currentHandler() != nil {
			return transport
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("generation %d never started; supervisor %+v", index+1, h.supervisor.Snapshot())
	return nil
}

func (h *repairHealHarness) awaitState(
	t *testing.T,
	description string,
	predicate func(bridge.Snapshot) bool,
) bridge.Snapshot {
	t.Helper()
	deadline := time.Now().Add(repairHealTimeout)
	for {
		snapshot := h.supervisor.Snapshot()
		if predicate(snapshot) {
			return snapshot
		}
		if snapshot.State == bridge.StateBlocked {
			t.Fatalf("parked while waiting for %s: %+v", description, snapshot)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last snapshot %+v", description, snapshot)
		}
		time.Sleep(time.Millisecond)
	}
}

type repairHealClock struct{}

func (repairHealClock) Now() time.Time { return time.Now() }

func (repairHealClock) NewTimer(delay time.Duration) bridge.Timer {
	return repairHealTimer{timer: time.NewTimer(delay)}
}

type repairHealTimer struct{ timer *time.Timer }

func (t repairHealTimer) C() <-chan time.Time { return t.timer.C }
func (t repairHealTimer) Stop() bool          { return t.timer.Stop() }

type repairHealManualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*repairHealManualTimer]struct{}
}

func newRepairHealManualClock(now time.Time) *repairHealManualClock {
	return &repairHealManualClock{
		now:    now,
		timers: make(map[*repairHealManualTimer]struct{}),
	}
}

func (c *repairHealManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *repairHealManualClock) NewTimer(delay time.Duration) bridge.Timer {
	if delay < 0 {
		delay = 0
	}
	c.mu.Lock()
	timer := &repairHealManualTimer{
		clock:    c,
		deadline: c.now.Add(delay),
		channel:  make(chan time.Time, 1),
		active:   true,
	}
	due := delay == 0
	if due {
		timer.active = false
	} else {
		c.timers[timer] = struct{}{}
	}
	now := c.now
	c.mu.Unlock()
	if due {
		timer.channel <- now
	}
	return timer
}

func (c *repairHealManualClock) Advance(delta time.Duration) {
	if delta < 0 {
		panic("manual clock cannot move backward")
	}
	c.mu.Lock()
	c.now = c.now.Add(delta)
	now := c.now
	var due []*repairHealManualTimer
	for timer := range c.timers {
		if !now.Before(timer.deadline) {
			timer.active = false
			delete(c.timers, timer)
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.channel <- now
	}
}

type repairHealManualTimer struct {
	clock    *repairHealManualClock
	deadline time.Time
	channel  chan time.Time
	active   bool
}

func (t *repairHealManualTimer) C() <-chan time.Time { return t.channel }

func (t *repairHealManualTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if !t.active {
		return false
	}
	t.active = false
	delete(t.clock.timers, t)
	return true
}

type repairHealRandom struct {
	mu sync.Mutex
	r  *rand.Rand
}

func (r *repairHealRandom) Int63n(n int64) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Int63n(n)
}
