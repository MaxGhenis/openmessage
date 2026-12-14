// Package google adapts the pinned libgm connection lifecycle to one
// generation-owned bridge.Run. Legacy web operations continue to use
// app.App.GetClient; durable media dispatch reaches that retained client
// through the adapter shim in send.go.
package google

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/ingest"
)

type transportClient interface {
	SetEventHandler(libgm.EventHandler)
	Connect(ctx context.Context) error
	Disconnect()
	Probe(ctx context.Context) error
}

type relayAwareTransport interface {
	ProbeWithRelayHook(ctx context.Context, onRelayAccepted func()) error
}

type clientFactory func() (*client.Client, transportClient, error)

// Adapter owns Google connection generations while leaving the legacy
// transport operations installed on App.
type Adapter struct {
	accountID string
	host      *app.App
	canRepair func() bool
	newClient clientFactory

	mu       sync.Mutex
	current  *run
	starting bool

	ingressErrors atomic.Uint64

	// silence holds Google intents while the phone is not answering them
	// (phone_silence.go).
	silence phoneSilence

	// Test seam for deterministic whole-call deadline tests without sleeping.
	lookupTimeoutOverride time.Duration
	// Test seam to pause the auth-expired observer before run admission.
	beforeObservedAuthExpired func()
}

func (a *Adapter) lookupTimeout() time.Duration {
	if a != nil && a.lookupTimeoutOverride > 0 {
		return a.lookupTimeoutOverride
	}
	return client.WholeCallTimeout
}

// isHTTPTransportError reports whether err came from the HTTP relay leg
// (TCP/TLS/header/body failure or an HTTP error status) rather than from
// waiting for the phone after Google's relay accepted the request.
func isHTTPTransportError(err error) bool {
	if err == nil {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var httpErr events.HTTPError
	if errors.As(err, &httpErr) {
		return true
	}
	var reqErr events.RequestError
	if errors.As(err, &reqErr) {
		return true
	}
	return strings.Contains(err.Error(), "failed to read response body")
}

// isPhoneWaitCanceled reports whether err came from libgm's explicit
// post-relay phone wait exiting via context cancellation or deadline (after
// Google's relay already returned 200 OK).
func isPhoneWaitCanceled(err error) bool {
	var waitErr *libgm.PhoneWaitCanceledError
	return errors.As(err, &waitErr)
}

// isPhoneWaitDeadline reports whether a child context deadline expired while
// waiting for the phone after Google's relay accepted the HTTP POST (never
// firing on HTTP 401, 5xx retry backoff, stalled bodies, *url.Error, or
// payload-less response errors).
func isPhoneWaitDeadline(callCtx, parentCtx context.Context, err error) bool {
	return err != nil &&
		callCtx.Err() == context.DeadlineExceeded &&
		parentCtx.Err() == nil &&
		isPhoneWaitCanceled(err) &&
		errors.Is(err, context.DeadlineExceeded) &&
		!isHTTPTransportError(err)
}

func New(accountID string, host *app.App, canRepair func() bool) *Adapter {
	a := &Adapter{accountID: accountID, host: host, canRepair: canRepair}
	a.newClient = a.loadClient
	return a
}

func (a *Adapter) AccountID() string { return a.accountID }

func (a *Adapter) Platform() bridge.Platform { return bridge.PlatformGoogle }

func (a *Adapter) DeclaredCapabilities() bridge.CapabilitySet {
	return bridge.CapabilitySet{
		StartConversation: true,
		TextSend:          true,
		MediaSend:         true,
		Reactions:         true,
		ReadReceipts:      true,
		PairQR:            true,
		MediaDownload:     true,
	}
}

// IngressErrorCount returns the number of Google tee failures absorbed by
// this one-account adapter while preserving legacy event delivery.
func (a *Adapter) IngressErrorCount() uint64 {
	if a == nil {
		return 0
	}
	return a.ingressErrors.Load()
}

func (a *Adapter) loadClient() (*client.Client, transportClient, error) {
	data, err := client.LoadSession(a.host.SessionPath)
	if err != nil {
		return nil, nil, fmt.Errorf("load Google session: %w", err)
	}
	legacy, err := client.NewFromSession(data, a.host.Logger)
	if err != nil {
		return nil, nil, fmt.Errorf("create Google client: %w", err)
	}
	return legacy, gmTransport{legacy.GM}, nil
}

func (a *Adapter) Start(
	ctx context.Context,
	req bridge.StartRequest,
	sink bridge.ConnectionSink,
) (bridge.Run, error) {
	overlapFailure := func() bridge.OpError {
		return bridge.OpError{
			Class:       bridge.FailureMisconfigured,
			Operation:   "connect",
			Fingerprint: "overlapping_google_generation",
			Cause:       errors.New("a Google generation is already active"),
		}
	}
	if ctx == nil {
		return nil, errors.New("google lifecycle: nil start context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a == nil {
		return nil, bridge.OpError{
			Class:       bridge.FailureMisconfigured,
			Operation:   "connect",
			Fingerprint: "google_adapter_unconfigured",
			Cause:       errors.New("Google lifecycle adapter is nil"),
		}
	}
	if req.AccountID != a.accountID {
		return nil, fmt.Errorf("google lifecycle: account %q does not match %q", req.AccountID, a.accountID)
	}
	if a.host == nil || a.newClient == nil {
		return nil, bridge.OpError{
			Class:       bridge.FailureMisconfigured,
			Operation:   "connect",
			Fingerprint: "google_adapter_unconfigured",
			Cause:       errors.New("Google lifecycle adapter is not configured"),
		}
	}

	// Reserve the only start slot before loading or installing a client. The
	// supervisor is the production caller, but this guard also prevents a
	// concurrent accidental Start from replacing App's active generation
	// before the overlap is detected.
	a.mu.Lock()
	if a.current != nil || a.starting {
		a.mu.Unlock()
		return nil, overlapFailure()
	}
	a.starting = true
	a.mu.Unlock()
	installed := false
	defer func() {
		if installed {
			return
		}
		a.mu.Lock()
		a.starting = false
		a.mu.Unlock()
	}()

	legacy, transport, err := a.newClient()
	if err != nil {
		failure := classifyStartError(err)
		if a.host.GooglePaired() {
			a.host.FlagGoogleNeedsRepair()
		}
		return nil, failure
	}
	if legacy == nil || transport == nil {
		return nil, bridge.OpError{
			Class:       bridge.FailureMisconfigured,
			Operation:   "connect",
			Fingerprint: "google_client_factory_nil",
			Cause:       errors.New("Google client factory returned a nil client"),
		}
	}
	r := &run{
		adapter:         a,
		request:         req,
		sink:            sink,
		legacy:          legacy,
		transport:       transport,
		ready:           make(chan struct{}),
		done:            make(chan error, 1),
		stopped:         make(chan struct{}),
		finish:          make(chan error, 1),
		activity:        make(chan struct{}),
		admitting:       true,
		admittingLogout: true,
	}
	// Catch-ups that fetch with this generation's client hand their history to
	// this run, which commits it under this generation's fence.
	r.generation = a.host.BeginGoogleGenerationWithHistory(legacy, r)
	generation := r.generation
	transport.SetEventHandler(r.handleEvent)
	// Observe HTTP 401 on any authenticated Google Messages RPC (including
	// background ack retries and best-effort calls that libgm only logs without
	// emitting a fatal event) so expired cookies transition to credential repair
	// immediately instead of stalling until a ping or user send fails. Register
	// before Connect so 401s on initial RPCs during Connect are not missed.
	legacy.SetOnAuthExpired(func(err error) {
		if a.beforeObservedAuthExpired != nil {
			a.beforeObservedAuthExpired()
		}
		if app.IsGoogleAuthExpiredError(err) {
			r.reportObservedAuthExpired(err)
		}
	})
	a.mu.Lock()
	a.current = r
	a.starting = false
	installed = true
	a.mu.Unlock()
	// A new client may well reach a phone the old one could not; don't hold
	// its first sends for the rest of the old probe window.
	a.phoneRecovered("new_generation")

	if err := transport.Connect(ctx); err != nil {
		failure := a.classifyTransportError(err, "connect", "connect_failed")
		r.closeAdmission()
		legacy.SetOnAuthExpired(nil)
		r.disconnectAndCloseLogoutAdmission()
		r.callbacks.Wait()
		sticky := r.collectStickyTerminal()
		if sticky != nil && stickyTerminalRank(*sticky) > stickyTerminalRank(failure) {
			failure = *sticky
		}
		if !r.alreadyPublishedStatus(failure) {
			r.applyFailureStatus(failure)
		}
		generation.Release()
		a.clearCurrent(r)
		return nil, failure
	}
	go r.coordinate(ctx)
	return r, nil
}

// ReportError terminates the current generation from an unchanged legacy
// operation path (notably a send/read HTTP 401). The supervisor remains the
// sole owner of repair and reconnect.
func (a *Adapter) ReportError(err error) bool {
	if err == nil {
		return false
	}
	return a.currentRun().reportError(err)
}

// ReportErrorForClient terminates the generation that owns cli, ignoring stale
// clients after a newer generation has started.
func (a *Adapter) ReportErrorForClient(cli *client.Client, err error) bool {
	if err == nil {
		return false
	}
	if cli == nil {
		return a.ReportError(err)
	}
	return a.runForClient(cli).reportError(err)
}

func (a *Adapter) runForClient(cli *client.Client) *run {
	if a == nil || cli == nil {
		return nil
	}
	a.mu.Lock()
	r := a.current
	a.mu.Unlock()
	if r == nil || r.legacy != cli {
		return nil
	}
	return r
}

func (a *Adapter) activeClientRun() (*client.Client, *run) {
	if a == nil || a.host == nil || !a.host.Connected.Load() {
		return nil, nil
	}
	cli := a.host.GetClient()
	if cli == nil || cli.GM == nil {
		return nil, nil
	}
	return cli, a.runForClient(cli)
}

func (r *run) reportError(err error) bool {
	if r == nil || err == nil || !r.admitCallback() {
		return false
	}
	defer r.callbacks.Done()
	return r.applyClassifiedError(err, true)
}

// reportObservedAuthExpired records an HTTP 401 observed on the transport
// even if a concurrent probe retirement already closed callback admission before
// the observer goroutine ran. coordinate() drains SetOnAuthExpired(nil) before
// setting terminalCollected, so any already-triggered observer still lands its
// classification on this run while retiring.
func (r *run) reportObservedAuthExpired(err error) bool {
	if r == nil || err == nil {
		return false
	}
	admitted := r.admitCallback()
	if admitted {
		defer r.callbacks.Done()
	}
	return r.applyClassifiedError(err, admitted)
}

func (r *run) applyClassifiedError(err error, admitted bool) bool {
	failure := r.adapter.classifyTransportError(err, "operation", "operation_failed")
	if r.beforeApplyFailureStatus != nil {
		r.beforeApplyFailureStatus()
	}
	recorded := r.recordTerminalFailure(failure)
	if !admitted && !recorded {
		return false
	}
	if !r.outrankedTerminalFailure(failure) {
		r.applyFailureStatus(failure)
	}
	r.requestFinish(failure)
	return true
}

// ParkCurrent reports a terminal blocked condition such as a known-dead
// linked session for which no automatic cookie refresh is available.
func (a *Adapter) ParkCurrent(err error) bool {
	if err == nil {
		err = errors.New("Google connection requires manual repair")
	}
	r := a.currentRun()
	if r == nil || !r.admitCallback() {
		return false
	}
	defer r.callbacks.Done()
	failure := bridge.OpError{
		Class:       bridge.FailureUpgradeRequired,
		Operation:   "repair",
		Fingerprint: "google_manual_repair_required",
		Cause:       err,
	}
	r.recordTerminalFailure(failure)
	r.applyFailureStatus(failure)
	r.requestFinish(failure)
	return true
}

func (a *Adapter) currentRun() *run {
	a.mu.Lock()
	r := a.current
	a.mu.Unlock()
	return r
}

func (a *Adapter) clearCurrent(candidate *run) {
	a.mu.Lock()
	if a.current == candidate {
		a.current = nil
	}
	a.mu.Unlock()
}

func (a *Adapter) repairAvailable() bool {
	return a.canRepair != nil && a.canRepair()
}

func (a *Adapter) classifyTransportError(err error, operation, fingerprint string) bridge.OpError {
	if err == nil {
		err = errors.New("Google transport ended without an error")
	}
	if failure, ok := asOpError(err); ok {
		return failure
	}
	if app.IsGoogleAuthExpiredError(err) {
		class := bridge.FailureCredentialsExpired
		if !a.repairAvailable() {
			class = bridge.FailureUpgradeRequired
		}
		return bridge.OpError{
			Class:       class,
			Operation:   operation,
			Fingerprint: "google_auth_expired",
			Cause:       err,
		}
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "no auth token") || strings.Contains(lower, "not logged in") {
		return bridge.OpError{
			Class:       bridge.FailureReauthRequired,
			Operation:   operation,
			Fingerprint: "google_session_invalid",
			Cause:       err,
		}
	}
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   operation,
		Fingerprint: fingerprint,
		Cause:       err,
	}
}

func classifyStartError(err error) bridge.OpError {
	class := bridge.FailureReauthRequired
	fingerprint := "google_session_unusable"
	if !errors.Is(err, os.ErrNotExist) && !strings.Contains(strings.ToLower(err.Error()), "unmarshal") {
		class = bridge.FailureMisconfigured
		fingerprint = "google_session_load_failed"
	}
	return bridge.OpError{
		Class:       class,
		Operation:   "load_credentials",
		Fingerprint: fingerprint,
		Cause:       err,
	}
}

func asOpError(err error) (bridge.OpError, bool) {
	var pointer *bridge.OpError
	if errors.As(err, &pointer) && pointer != nil {
		return *pointer, true
	}
	var value bridge.OpError
	if errors.As(err, &value) {
		return value, true
	}
	return bridge.OpError{}, false
}

type run struct {
	adapter    *Adapter
	request    bridge.StartRequest
	sink       bridge.ConnectionSink
	legacy     *client.Client
	transport  transportClient
	generation *app.GoogleGeneration

	ready      chan struct{}
	done       chan error
	stopped    chan struct{}
	finish     chan error
	readyOnce  sync.Once
	finishOnce sync.Once

	terminalMu               sync.Mutex
	terminalFailure          *bridge.OpError
	terminalCollected        bool
	publishedStatus          bool
	publishedStatusRank      int
	beforeApplyFailureStatus func()

	admissionMu     sync.Mutex
	admitting       bool
	admittingLogout bool
	callbacks       sync.WaitGroup
	logoutAdmitted  atomic.Bool
	lateLogoutOnce  sync.Once

	activityMu         sync.Mutex
	activity           chan struct{}
	lastActivityAt     time.Time
	lastActivityDetail string
	phoneNotResponding bool
}

func (r *run) Ready() <-chan struct{} { return r.ready }

func (r *run) Done() <-chan error { return r.done }

func (r *run) Probe(ctx context.Context) (bridge.Liveness, error) {
	if ctx == nil {
		return bridge.Liveness{}, errors.New("google probe: nil context")
	}
	_, initialActivity := r.probeActivity()

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	relayAware, hasRelayHook := r.transport.(relayAwareTransport)
	relayAcceptedCh := make(chan struct{})
	var relayAccepted atomic.Bool
	var activityCh <-chan struct{}
	if !hasRelayHook {
		// Non-relay-aware test fakes do not run a real HTTP relay leg.
		relayAccepted.Store(true)
		close(relayAcceptedCh)
		activityCh = initialActivity
	}

	probeDone := make(chan error, 1)
	go func() {
		if hasRelayHook {
			var once sync.Once
			probeDone <- relayAware.ProbeWithRelayHook(probeCtx, func() {
				once.Do(func() {
					relayAccepted.Store(true)
					close(relayAcceptedCh)
				})
			})
			return
		}
		probeDone <- r.transport.Probe(probeCtx)
	}()

	handleProbeResult := func(err error) (bridge.Liveness, error) {
		if err == nil {
			return bridge.Liveness{AliveAt: time.Now(), Detail: "is_bugle_default"}, nil
		}
		if errors.Is(err, libgm.ErrPhoneNotResponding) {
			// libgm only returns ErrPhoneNotResponding after Google's relay
			// accepted the probe HTTP POST (200 OK) and the phone failed to
			// answer within ResponseHardTimeout (35 s). Keep the healthy
			// linked-device generation alive even if libgm's 4-minute pinger
			// has not emitted PhoneNotResponding yet.
			return bridge.Liveness{AliveAt: time.Now(), Detail: "phone_not_responding"}, nil
		}
		if ctx.Err() != nil && (isPhoneWaitCanceled(err) || (!hasRelayHook && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)))) && !isHTTPTransportError(err) {
			if cur, _ := r.probeActivity(); cur.Detail == "phone_not_responding" {
				return cur, nil
			}
			return bridge.Liveness{}, ctx.Err()
		}
		// Surface underlying RPC errors (including HTTP 401, stalled 401
		// bodies, 5xx retry timeouts, and stalled relay dial/TLS/header
		// timeouts) intact so classifyTransportError routes expired cookies
		// to credential repair and retires dead relay connections.
		failure := r.adapter.classifyTransportError(err, "probe", "google_probe_send_failed")
		return bridge.Liveness{}, failure
	}

	var waitRelay <-chan struct{}
	if hasRelayHook {
		waitRelay = relayAcceptedCh
	}
	return r.awaitProbe(ctx, probeDone, waitRelay, activityCh, initialActivity, &relayAccepted, handleProbeResult)
}

func (r *run) awaitProbe(
	ctx context.Context,
	probeDone <-chan error,
	waitRelay <-chan struct{},
	activityCh <-chan struct{},
	initialActivity <-chan struct{},
	relayAccepted *atomic.Bool,
	handleProbeResult func(error) (bridge.Liveness, error),
) (bridge.Liveness, error) {
	for {
		select {
		case err := <-probeDone:
			return handleProbeResult(err)
		case <-waitRelay:
			// Google's relay returned 200 OK for our probe POST, so auth and
			// the relay link are verified; concurrent pinger or long-poll
			// activity may now safely shortcut waiting for the phone.
			waitRelay = nil
			activityCh = initialActivity
		case <-activityCh:
			cur, _ := r.probeActivity()
			return cur, nil
		case <-r.stopped:
			return bridge.Liveness{}, errors.New("Google generation ended during liveness probe")
		case <-ctx.Done():
			// Prefer any already-delivered terminal probe error (e.g. HTTP 401)
			// over context expiry.
			select {
			case err := <-probeDone:
				return handleProbeResult(err)
			default:
			}
			if relayAccepted != nil && relayAccepted.Load() {
				if cur, _ := r.probeActivity(); cur.Detail == "phone_not_responding" {
					return cur, nil
				}
			}
			return bridge.Liveness{}, ctx.Err()
		}
	}
}

func (r *run) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("google run: nil stop context")
	}
	r.requestFinish(nil)
	select {
	case <-r.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *run) coordinate(ctx context.Context) {
	var terminal error
	select {
	case terminal = <-r.finish:
	case <-ctx.Done():
		terminal = ctx.Err()
	}

	r.closeAdmission()
	if r.legacy != nil {
		r.legacy.SetOnAuthExpired(nil)
	}
	r.disconnectAndCloseLogoutAdmission()
	r.callbacks.Wait()
	sticky := r.collectStickyTerminal()
	if sticky != nil {
		var current bridge.OpError
		if !errors.As(terminal, &current) || stickyTerminalRank(*sticky) > stickyTerminalRank(current) {
			terminal = *sticky
		}
	}
	if terminal == nil || errors.Is(terminal, context.Canceled) {
		r.generation.ConnectionLost()
	}
	r.generation.Release()
	r.adapter.clearCurrent(r)
	r.done <- terminal
	close(r.done)
	close(r.stopped)
}

func stickyTerminalRank(failure bridge.OpError) int {
	switch failure.Class {
	case bridge.FailureReauthRequired, bridge.FailureUnpaired:
		return 3
	case bridge.FailureUpgradeRequired, bridge.FailureMisconfigured, bridge.FailureUnsupported:
		return 2
	case bridge.FailureCredentialsExpired:
		return 1
	default:
		return 0
	}
}

func isStickyTerminalFailure(failure bridge.OpError) bool {
	return stickyTerminalRank(failure) > 0
}

func (r *run) recordTerminalFailure(failure bridge.OpError) bool {
	rank := stickyTerminalRank(failure)
	if rank == 0 {
		return false
	}
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	if r.terminalCollected {
		return false
	}
	if r.terminalFailure == nil || rank > stickyTerminalRank(*r.terminalFailure) {
		copyFailure := failure
		r.terminalFailure = &copyFailure
		return true
	}
	return false
}

func (r *run) outrankedTerminalFailure(failure bridge.OpError) bool {
	rank := stickyTerminalRank(failure)
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	return r.terminalFailure != nil && stickyTerminalRank(*r.terminalFailure) > rank
}

func (r *run) collectStickyTerminal() *bridge.OpError {
	r.terminalMu.Lock()
	r.terminalCollected = true
	sticky := r.terminalFailure
	r.terminalMu.Unlock()
	return sticky
}

func (r *run) requestFinish(err error) {
	r.finishOnce.Do(func() {
		// Make the terminal decision close callback admission immediately. This
		// prevents a second libgm or legacy-operation callback from racing in
		// with a different failure class before the supervisor retires the run.
		r.closeAdmission()
		r.finish <- err
	})
}

func (r *run) closeAdmission() {
	r.admissionMu.Lock()
	r.admitting = false
	r.admissionMu.Unlock()
}

func (r *run) closeLogoutAdmission() {
	r.admissionMu.Lock()
	r.admitting = false
	r.admittingLogout = false
	r.admissionMu.Unlock()
}

func (r *run) disconnectAndCloseLogoutAdmission() {
	defer r.closeLogoutAdmission()
	r.transport.Disconnect()
}

func (r *run) admitCallback() bool {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()
	if !r.admitting {
		return false
	}
	r.callbacks.Add(1)
	return true
}

// admitEvent admits regular transport events while the run is admitting, and
// still lets a current-generation GaiaLoggedOut through after normal admission
// closes (e.g. from an unrelated background 401 observer) until Disconnect
// returns and logout admission closes before callbacks.Wait().
func (r *run) admitEvent(evt any) bool {
	_, isLogout := evt.(*events.GaiaLoggedOut)
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()
	if !r.admitting && !(isLogout && r.admittingLogout) {
		return false
	}
	if isLogout {
		r.logoutAdmitted.Store(true)
	}
	r.callbacks.Add(1)
	return true
}

func (r *run) reportLateLogout() {
	if r == nil || r.sink == nil {
		return
	}
	lateSink, ok := r.sink.(bridge.LateFailureSink)
	if !ok || lateSink == nil {
		return
	}
	r.lateLogoutOnce.Do(func() {
		failure, _ := r.classifyEvent(&events.GaiaLoggedOut{})
		lateSink.ReportLateFailure(r.request.Generation, failure, func() {
			if r.generation != nil {
				r.generation.InvalidateSessionAfterTeardown()
			}
		})
	})
}

func (r *run) handleEvent(evt any) {
	if !r.admitEvent(evt) {
		if _, isLogout := evt.(*events.GaiaLoggedOut); isLogout && !r.logoutAdmitted.Load() {
			r.reportLateLogout()
		}
		return
	}
	defer r.callbacks.Done()
	defer func() {
		if recovered := recover(); recovered != nil {
			r.adapter.host.Logger.Error().
				Interface("panic", recovered).
				Bytes("stack", debug.Stack()).
				Msg("Recovered from panic in Google Messages event handler")
			r.generation.SyncInterrupted()
			r.requestFinish(bridge.OpError{
				Class:       bridge.FailureTransient,
				Operation:   "event",
				Fingerprint: "google_event_handler_panic",
				Cause:       fmt.Errorf("panic in Google Messages event handler: %v", recovered),
			})
		}
	}()

	eventAt := time.Now()
	if eventProvidesLiveness(evt) {
		detail := googleEventDetail(evt)
		r.recordActivity(evt, eventAt, detail)
		if r.sink != nil {
			r.sink.Beat(r.request.Generation, eventAt, detail)
		}
	}
	if eventMakesReady(evt) {
		r.readyOnce.Do(func() {
			if r.generation.Ready() {
				close(r.ready)
			}
		})
	}

	r.teeIngress(evt, eventAt)
	r.generation.Handler.Handle(evt)
	if failure, terminal := r.classifyEvent(evt); terminal {
		r.recordTerminalFailure(failure)
		if (failure.Class == bridge.FailureCredentialsExpired ||
			failure.Class == bridge.FailureUpgradeRequired) &&
			!r.outrankedTerminalFailure(failure) {
			r.applyFailureStatus(failure)
		}
		r.requestFinish(failure)
	}
}

func (r *run) teeIngress(evt any, receivedAt time.Time) {
	if r.sink == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			r.recordIngressError(evt, fmt.Errorf(
				"panic in Google ingest tee: %v\n%s",
				recovered,
				debug.Stack(),
			))
		}
	}()

	var err error
	switch event := evt.(type) {
	case *libgm.WrappedMessage:
		var record bridge.RawIngressRecord
		record, err = ingest.GoogleMessageRecord(r.request.AccountID, r.request.Generation, event, receivedAt)
		if err == nil {
			err = r.sink.AppendIngress(context.Background(), record)
		}
	case *gmproto.Conversation:
		var record bridge.RawIngressRecord
		record, err = ingest.GoogleConversationRecord(r.request.AccountID, r.request.Generation, event, receivedAt)
		if err == nil {
			err = r.sink.AppendIngress(context.Background(), record)
		}
	case *gmproto.TypingData:
		number := event.GetUser().GetNumber()
		err = r.sink.EmitEphemeral(context.Background(), bridge.EphemeralEvent{
			AccountID:  r.request.AccountID,
			Generation: r.request.Generation,
			Typing: &bridge.TypingEvent{
				RemoteConversationID: event.GetConversationID(),
				Actor: bridge.IdentityRef{
					Raw:       number,
					Canonical: number,
				},
				Typing: event.GetType() == gmproto.TypingTypes_STARTED_TYPING,
			},
		})
	default:
		return
	}
	if err == nil {
		return
	}
	r.recordIngressError(evt, err)
}

func (r *run) recordIngressError(evt any, err error) {
	r.adapter.ingressErrors.Add(1)
	if recorder, ok := r.sink.(interface{ RecordIngressError(string) }); ok && recorder != nil {
		recorder.RecordIngressError(r.request.AccountID)
	}
	r.adapter.host.Logger.Warn().
		Err(err).
		Str("account_id", r.request.AccountID).
		Uint64("generation", uint64(r.request.Generation)).
		Type("event_type", evt).
		Msg("Google ingest tee failed; continuing legacy event handling")
}

// AppendHistoryConversation commits one conversation a catch-up listed with
// this generation's client, as a history frame (app.GoogleHistoryIngress).
func (r *run) AppendHistoryConversation(ctx context.Context, conversation *gmproto.Conversation) error {
	return r.appendHistory(ctx, func(receivedAt time.Time) (bridge.RawIngressRecord, error) {
		return ingest.GoogleHistoryConversationRecord(
			r.request.AccountID,
			r.request.Generation,
			conversation,
			receivedAt,
		)
	})
}

// AppendHistoryMessage commits one message a catch-up fetched from
// conversationID with this generation's client, as a history frame carrying
// the conversation snapshot it was fetched under (app.GoogleHistoryIngress).
func (r *run) AppendHistoryMessage(
	ctx context.Context,
	conversationID string,
	conversation *gmproto.Conversation,
	message *gmproto.Message,
) error {
	return r.appendHistory(ctx, func(receivedAt time.Time) (bridge.RawIngressRecord, error) {
		return ingest.GoogleHistoryMessageRecord(
			r.request.AccountID,
			r.request.Generation,
			conversationID,
			conversation,
			message,
			receivedAt,
		)
	})
}

// appendHistory admits the hand-off like a libgm callback, so Stop joins it
// and nothing commits once the generation has closed admission; the supervisor
// fence rejects a late commit again. History goes through the sink's history
// path, which records no connection activity.
func (r *run) appendHistory(
	ctx context.Context,
	build func(time.Time) (bridge.RawIngressRecord, error),
) error {
	if ctx == nil {
		return errors.New("google history: nil context")
	}
	if !r.admitCallback() {
		return fmt.Errorf("google generation %d ended: %w", r.request.Generation, app.ErrGoogleHistoryClosed)
	}
	defer r.callbacks.Done()
	if r.sink == nil {
		return nil
	}
	history, ok := r.sink.(bridge.HistoryIngressSink)
	if !ok {
		return bridge.ErrHistoryIngressMissing
	}
	record, err := build(time.Now())
	if err != nil {
		return err
	}
	if err := history.AppendHistoryIngress(ctx, record); err != nil {
		if errors.Is(err, bridge.ErrStaleGeneration) {
			return fmt.Errorf("google generation %d retired: %w: %w", r.request.Generation, app.ErrGoogleHistoryClosed, err)
		}
		if errors.Is(err, bridge.ErrHistoryIngressDisabled) {
			return fmt.Errorf("%w: %w", app.ErrGoogleHistoryDisabled, err)
		}
		return err
	}
	return nil
}

func (r *run) classifyEvent(evt any) (bridge.OpError, bool) {
	switch event := evt.(type) {
	case *events.ListenFatalError:
		// ListenFatalError still keeps the stored linked-device session. Its
		// cause decides whether the supervisor retries that session directly or
		// repairs expired Google cookies before starting a new generation.
		return r.adapter.classifyTransportError(
			event.Error,
			"listen",
			"google_listen_fatal",
		), true
	case *events.GaiaLoggedOut:
		return bridge.OpError{
			Class:       bridge.FailureReauthRequired,
			Operation:   "listen",
			Fingerprint: "google_gaia_logged_out",
			Cause:       errors.New("Google account logged out server-side"),
		}, true
	case *events.PingFailed:
		// A ping (or set-active-session) rejected with HTTP 401 means Google
		// no longer accepts the session cookies. That is one answer, not a
		// flaky phone: route it to credential repair now. Waiting for three
		// failures kept SMS dead for minutes, then spent a transient reconnect
		// only to learn the same thing from the new generation's long poll.
		if app.IsGoogleAuthExpiredError(event.Error) {
			return r.adapter.classifyTransportError(event.Error, "ping", "google_ping_auth_expired"), true
		}
		if event.ErrorCount >= 3 {
			return bridge.OpError{
				Class:       bridge.FailureTransient,
				Operation:   "ping",
				Fingerprint: "google_ping_failed",
				Cause:       event.Error,
			}, true
		}
	}
	return bridge.OpError{}, false
}

func (r *run) alreadyPublishedStatus(failure bridge.OpError) bool {
	rank := stickyTerminalRank(failure)
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	return r.publishedStatus && r.publishedStatusRank >= rank
}

func (r *run) applyFailureStatus(failure bridge.OpError) {
	// Consume readyOnce before publishing terminal auth/failure status so a
	// readiness event admitted concurrently cannot run Ready() afterward (and
	// any Ready() already running finishes before AuthExpired takes effect).
	r.readyOnce.Do(func() {})
	rank := stickyTerminalRank(failure)
	r.terminalMu.Lock()
	r.publishedStatus = true
	if rank > r.publishedStatusRank {
		r.publishedStatusRank = rank
	}
	r.terminalMu.Unlock()
	switch failure.Class {
	case bridge.FailureCredentialsExpired:
		r.generation.AuthExpired(failure.Cause)
	case bridge.FailureUpgradeRequired, bridge.FailureMisconfigured, bridge.FailureUnsupported:
		if app.IsGoogleAuthExpiredError(failure.Cause) {
			r.generation.AuthExpired(failure.Cause)
		}
		r.adapter.host.FlagGoogleNeedsRepair()
	case bridge.FailureReauthRequired:
		// GaiaLoggedOut is applied by the legacy handler, which also preserves
		// the exact session deletion behavior. Other reauth failures merely end
		// the generation and park the still-present stored session for the UI.
		if r.adapter.host.GooglePaired() {
			r.adapter.host.FlagGoogleNeedsRepair()
		}
	default:
		r.generation.ConnectionLost()
	}
}

func eventMakesReady(evt any) bool {
	switch evt.(type) {
	case *events.ListenRecovered, *events.PhoneNotResponding,
		*events.PhoneRespondingAgain, *events.NoDataReceived,
		*libgm.WrappedMessage, *gmproto.Conversation, *gmproto.TypingData:
		return true
	default:
		return false
	}
}

func eventProvidesLiveness(evt any) bool {
	switch evt.(type) {
	case *libgm.WrappedMessage, *gmproto.Conversation, *gmproto.TypingData,
		*events.ListenRecovered, *events.PhoneNotResponding,
		*events.PhoneRespondingAgain, *events.NoDataReceived:
		return true
	default:
		return false
	}
}

func (r *run) recordActivity(evt any, at time.Time, detail string) {
	r.activityMu.Lock()
	r.lastActivityAt = at
	r.lastActivityDetail = detail
	switch evt.(type) {
	case *events.PhoneNotResponding:
		r.phoneNotResponding = true
	case *events.PhoneRespondingAgain:
		r.phoneNotResponding = false
		// libgm's pinger got an answer: release intents held while the phone
		// was silent instead of waiting out the probe window.
		r.adapter.phoneRecovered("phone_responding_again")
	}
	close(r.activity)
	r.activity = make(chan struct{})
	r.activityMu.Unlock()
}

func (r *run) probeActivity() (bridge.Liveness, <-chan struct{}) {
	r.activityMu.Lock()
	defer r.activityMu.Unlock()
	liveness := bridge.Liveness{
		AliveAt: r.lastActivityAt,
		Detail:  r.lastActivityDetail,
	}
	if r.phoneNotResponding {
		liveness.AliveAt = time.Now()
		liveness.Detail = "phone_not_responding"
	}
	return liveness, r.activity
}

func googleEventDetail(evt any) string {
	return fmt.Sprintf("event:%T", evt)
}

var (
	_ bridge.Adapter            = (*Adapter)(nil)
	_ bridge.CapabilityDeclarer = (*Adapter)(nil)
	_ bridge.Run                = (*run)(nil)
	_ app.GoogleHistoryIngress  = (*run)(nil)
)
