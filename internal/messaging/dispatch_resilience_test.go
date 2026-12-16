package messaging

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// resilienceFixture runs Run over one queued text while a trigger, created
// through a second connection, fails a chosen outbox write.
type resilienceFixture struct {
	clock      *notifyingReconcileClock
	service    *MessageService
	raw        *sql.DB
	sender     *scriptedTextSender
	submission Submission
	failures   chan FailedDispatchPass
	leases     chan FailedLease
	recoveries chan FailedRecovery

	stopped chan struct{}
	runErr  error
}

func newResilienceFixture(t *testing.T, key, trigger string) *resilienceFixture {
	t.Helper()
	f := prepareResilienceFixture(t, key, sendStep{result: bridge.SendResult{RemoteMessageID: "remote-" + key}})
	if _, err := f.raw.ExecContext(context.Background(), trigger); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
	f.submission = mustSendText(t, f.service, SendTextCommand{
		CommonCommand: testCommonCommand(key),
		Body:          "sent once the store recovers",
	})
	f.start(t)
	return f
}

// prepareResilienceFixture opens the store and the service, whose sender
// answers with steps in turn, and leaves the test to queue its rows before it
// starts Run.
func prepareResilienceFixture(t *testing.T, key string, steps ...sendStep) *resilienceFixture {
	t.Helper()
	clock := newNotifyingReconcileClock(messagingTestTime)
	store, raw := openReconcileTestStore(t, clock.Now())
	sender := &scriptedTextSender{steps: steps}
	registry := newScriptedRegistry(bridge.Platform("resilience-"+key), sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	// The manual clock does not drive timers, so keep the real waits short.
	service.pollDelay, service.maxPollDelay = 10*time.Millisecond, 40*time.Millisecond
	return &resilienceFixture{
		clock:      clock,
		service:    service,
		raw:        raw,
		sender:     sender,
		failures:   make(chan FailedDispatchPass, 64),
		leases:     make(chan FailedLease, 64),
		recoveries: make(chan FailedRecovery, 64),
		stopped:    make(chan struct{}),
	}
}

// start hooks the fixture's channels to the service and starts Run, which
// the test's cleanup stops.
func (f *resilienceFixture) start(t *testing.T) {
	t.Helper()
	drainTimerSignals(f.clock)
	f.service.OnPassFailure(func(err error, pass FailedDispatchPass) {
		if err == nil || err.Error() != pass.Error {
			t.Errorf("OnPassFailure(%v, %+v): error and pass disagree", err, pass)
		}
		select {
		case f.failures <- pass:
		default:
		}
	})
	f.service.OnLeaseFailure(func(lease FailedLease) {
		select {
		case f.leases <- lease:
		default:
		}
	})
	f.service.OnRecoveryFailure(func(recovery FailedRecovery) {
		select {
		case f.recoveries <- recovery:
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		f.runErr = f.service.Run(ctx)
		close(f.stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-f.stopped:
			if !errors.Is(f.runErr, context.Canceled) {
				t.Errorf("Run() error = %v, want context.Canceled", f.runErr)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run() did not stop after cancellation")
		}
	})
}

// passEnded waits until Run finishes a pass and arms its next timer, and
// fails the test if Run returns instead.
func (f *resilienceFixture) passEnded(t *testing.T) {
	t.Helper()
	select {
	case <-f.clock.timerCreated:
	case <-f.stopped:
		t.Fatalf("Run() returned %v; want it to keep dispatching after a failed pass", f.runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not finish a pass")
	}
}

func (f *resilienceFixture) dropTrigger(t *testing.T, name string) {
	t.Helper()
	if _, err := f.raw.ExecContext(context.Background(), `DROP TRIGGER `+name); err != nil {
		t.Fatalf("drop trigger %s: %v", name, err)
	}
}

// confirmed waits for the queued text to be confirmed while Run keeps
// running. Wait alone would return at not_dispatched, which lease recovery
// passes through on the way to a retry.
func (f *resilienceFixture) confirmed(t *testing.T) {
	t.Helper()
	f.confirmedOutbox(t, f.submission.OutboxID)
}

// confirmedOutbox waits for the text in outboxID to be confirmed while Run
// keeps running.
func (f *resilienceFixture) confirmedOutbox(t *testing.T, outboxID string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		changes := f.service.Changes()
		delivery, err := f.service.Get(context.Background(), outboxID)
		if err != nil {
			t.Fatalf("Get(): %v", err)
		}
		if delivery.State == OutboxConfirmed {
			return
		}
		select {
		case <-changes:
		case <-f.stopped:
			t.Fatalf("Run() returned %v before the text was confirmed", f.runErr)
		case <-deadline:
			t.Fatalf("text not confirmed; row = %+v", mustOutboxItem(t, f.service, outboxID))
		}
	}
}

// One failed lease must not stop the dispatcher. On 2026-11-03 LeaseDue's
// UPDATE failed a CHECK, Run returned the error, and no send left the outbox
// until the app restarted. Here the trigger fails every write to the text
// while it is due, so the store can neither lease it nor set it aside, and
// every pass fails until the test drops the trigger.
func TestRunKeepsDispatchingAfterAFailedLease(t *testing.T) {
	f := newResilienceFixture(t, "key-failed-lease", `
		CREATE TRIGGER fail_lease
		BEFORE UPDATE ON outbox
		WHEN OLD.state IN ('queued', 'not_dispatched')
		BEGIN
			SELECT RAISE(ABORT, 'injected lease failure');
		END
	`)
	// Two failed passes: Run retries, rather than surviving one failure.
	f.passEnded(t)
	f.passEnded(t)
	if got := mustOutboxItem(t, f.service, f.submission.OutboxID); got.State != sqlite.OutboxQueued || got.AttemptCount != 0 {
		t.Fatalf("row while leases fail = %+v, want queued with no attempt", got)
	}
	for want := int64(1); want <= 2; want++ {
		pass := <-f.failures
		if pass.Consecutive != want || !strings.Contains(pass.Error, "injected lease failure") {
			t.Fatalf("failed pass %d = %+v, want consecutive %d naming the injected failure", want, pass, want)
		}
		if pass.RetryAtMS <= pass.AtMS {
			t.Fatalf("failed pass %d retries at %d, not after it failed at %d", want, pass.RetryAtMS, pass.AtMS)
		}
		lease := <-f.leases
		if lease.OutboxID != f.submission.OutboxID || lease.RetryAtMS != 0 ||
			!strings.Contains(lease.Error, "injected lease failure") ||
			!strings.Contains(lease.SetAsideError, "injected lease failure") {
			t.Fatalf("failed lease %d = %+v, want the text neither leased nor set aside", want, lease)
		}
	}
	health := f.service.DispatchHealth()
	if health.FailedPasses < 2 || health.ConsecutiveFailedPasses < 2 || health.LastFailedPass == nil ||
		health.FailedLeases < 2 || health.LastFailedLease == nil || health.LastFailedLease.SetAsideError == "" {
		t.Fatalf("health while leases fail = %+v, want two or more failed passes and leases in a row", health)
	}

	f.dropTrigger(t, "fail_lease")
	f.confirmed(t)
	if got := f.sender.requestCount(); got != 1 {
		t.Fatalf("transport requests = %d, want 1", got)
	}
	// The pass that sent the text ended the run of failures; the history
	// stays.
	f.passEnded(t)
	recovered := f.service.DispatchHealth()
	if recovered.ConsecutiveFailedPasses != 0 || recovered.FailedPasses < health.FailedPasses || recovered.LastFailedPass == nil {
		t.Fatalf("health after recovery = %+v, want no current failures and the earlier ones kept", recovered)
	}
}

// The store sets aside a text whose lease fails on its own row, to retry,
// and the pass that met it does not fail. Run sends it once its retry time
// comes and its lease works.
func TestRunSetsAsideARowWhoseLeaseFails(t *testing.T) {
	f := newResilienceFixture(t, "key-set-aside", `
		CREATE TRIGGER fail_lease
		BEFORE UPDATE OF state ON outbox
		WHEN NEW.state = 'dispatching'
		BEGIN
			SELECT RAISE(ABORT, 'injected lease failure');
		END
	`)
	var lease FailedLease
	select {
	case lease = <-f.leases:
	case <-f.stopped:
		t.Fatalf("Run() returned %v before the lease failed", f.runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("no lease failed")
	}
	f.passEnded(t)
	row := mustOutboxItem(t, f.service, f.submission.OutboxID)
	if lease.OutboxID != f.submission.OutboxID || lease.SetAsideError != "" ||
		!strings.Contains(lease.Error, "injected lease failure") ||
		lease.RetryAtMS <= lease.AtMS || row.NextAttemptAtMS == nil || *row.NextAttemptAtMS != lease.RetryAtMS {
		t.Fatalf("failed lease = %+v for row %+v, want it set aside until its retry time", lease, row)
	}
	if row.State != sqlite.OutboxNotDispatched || row.AttemptCount != 0 || row.TransportCalledAtMS != nil ||
		row.ErrorClass == nil || *row.ErrorClass != string(bridge.FailureTransient) ||
		row.ErrorCode == nil || *row.ErrorCode != sqlite.LeaseFailedCode {
		t.Fatalf("row whose lease failed = %+v, want not_dispatched, transient, %q, never called", row, sqlite.LeaseFailedCode)
	}
	delivery, err := f.service.Get(context.Background(), f.submission.OutboxID)
	if err != nil {
		t.Fatalf("Get(): %v", err)
	}
	if delivery.State != OutboxNotDispatched || delivery.ErrorClass != string(bridge.FailureTransient) ||
		delivery.ErrorCode != sqlite.LeaseFailedCode {
		t.Fatalf("delivery = %+v, want not dispatched, transient, with the lease error", delivery)
	}
	health := f.service.DispatchHealth()
	if health.FailedLeases != 1 || health.LastFailedLease == nil || *health.LastFailedLease != lease ||
		health.FailedPasses != 0 || health.ConsecutiveFailedPasses != 0 {
		t.Fatalf("health after the set-aside = %+v, want one failed lease and no failed pass", health)
	}
	if got := f.sender.requestCount(); got != 0 {
		t.Fatalf("transport requests = %d, want 0", got)
	}

	f.dropTrigger(t, "fail_lease")
	f.clock.Advance(time.UnixMilli(lease.RetryAtMS).Sub(f.clock.Now()))
	f.confirmed(t)
	if got := f.sender.requestCount(); got != 1 {
		t.Fatalf("transport requests = %d, want 1", got)
	}
	if health := f.service.DispatchHealth(); health.FailedLeases != 1 || health.FailedPasses != 0 {
		t.Fatalf("health after the retry = %+v, want the one failed lease and no failed pass", health)
	}
}

func TestNextPassBackoffDoublesUpToTheLongestPollDelay(t *testing.T) {
	const shortest, longest = 10 * time.Millisecond, 45 * time.Millisecond
	var backoff time.Duration
	var got []time.Duration
	for range 5 {
		backoff = nextPassBackoff(backoff, shortest, longest)
		got = append(got, backoff)
	}
	want := []time.Duration{shortest, 20 * time.Millisecond, 40 * time.Millisecond, longest, longest}
	if !slices.Equal(got, want) {
		t.Fatalf("backoffs = %v, want %v", got, want)
	}
	if got := nextPassBackoff(0, time.Hour, time.Minute); got != time.Hour {
		t.Fatalf("backoff with the shortest delay above the longest = %v, want the shortest", got)
	}
	if got := nextPassBackoff(0, 0, time.Minute); got != defaultPollDelay {
		t.Fatalf("backoff with no shortest delay = %v, want %v", got, defaultPollDelay)
	}
}

// A pass that fails after leasing leaves its lease behind. Run must recover
// that lease once it expires and send the text without a restart. Before,
// only Run's startup recovered expired leases.
func TestRunRecoversALeaseItsFailedPassLeftBehind(t *testing.T) {
	f := newResilienceFixture(t, "key-stranded-lease", `
		CREATE TRIGGER fail_mark_called
		BEFORE UPDATE OF transport_called_at_ms ON outbox
		WHEN NEW.transport_called_at_ms IS NOT NULL
		BEGIN
			SELECT RAISE(ABORT, 'injected mark-called failure');
		END
	`)
	f.passEnded(t)
	if got := mustOutboxItem(t, f.service, f.submission.OutboxID); got.State != sqlite.OutboxDispatching {
		t.Fatalf("row after the failed pass = %+v, want its lease left dispatching", got)
	}

	f.dropTrigger(t, "fail_mark_called")
	f.passEnded(t)
	if got := mustOutboxItem(t, f.service, f.submission.OutboxID); got.State != sqlite.OutboxDispatching {
		t.Fatalf("row before its lease expires = %+v, want the lease kept", got)
	}
	if got := f.sender.requestCount(); got != 0 {
		t.Fatalf("transport requests before the lease expires = %d, want 0", got)
	}

	f.clock.Advance(f.service.leaseTime)
	f.confirmed(t)
	if got := f.sender.requestCount(); got != 1 {
		t.Fatalf("transport requests = %d, want 1", got)
	}
}

// An expired lease whose recovery write keeps failing must not fail the
// passes that meet it or hold the sends behind it. Run reports the row on
// every pass, through OnRecoveryFailure and DispatchHealth, sends the text
// queued after it, and recovers the row once its write works: the lease
// whose transport call never started sends once, and the one whose call
// started becomes uncertain and never sends.
func TestRunReportsALeaseWhoseRecoveryFailsAndSendsPastIt(t *testing.T) {
	stepClock := newRunStepClock(time.Minute)
	store, raw := openReconcileTestStore(t, stepClock.Now())
	sender := &scriptedTextSender{steps: []sendStep{
		{result: bridge.SendResult{RemoteMessageID: "remote-later"}},
		{result: bridge.SendResult{RemoteMessageID: "remote-stranded"}},
	}}
	registry := newScriptedRegistry(bridge.Platform("resilience-key-recovery"), sender)
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, stepClock)
	service.transportTimeout = 5 * time.Second
	service.pollDelay, service.maxPollDelay = time.Minute, 4*time.Minute

	failures := make(chan FailedDispatchPass, 64)
	recoveries := make(chan FailedRecovery, 64)
	service.OnPassFailure(func(err error, pass FailedDispatchPass) {
		if err == nil || err.Error() != pass.Error {
			t.Errorf("OnPassFailure(%v, %+v): error and pass disagree", err, pass)
		}
		select {
		case failures <- pass:
		default:
		}
	})
	service.OnRecoveryFailure(func(recovery FailedRecovery) {
		select {
		case recoveries <- recovery:
		default:
		}
	})

	strandClock := newManualClock(stepClock.Now())
	uncalled := strandTextLease(t, service, strandClock, "key-stranded-uncalled", false)
	called := strandTextLease(t, service, strandClock, "key-stranded-called", true)
	if _, err := raw.ExecContext(context.Background(), failRecoveryTrigger(uncalled.OutboxID, called.OutboxID)); err != nil {
		t.Fatalf("create recovery failure trigger: %v", err)
	}
	stepClock.set(strandClock.Now().Add(2*time.Second), 0)
	submission := mustSendText(t, service, SendTextCommand{
		CommonCommand: testCommonCommand("key-later"),
		Body:          "queued after the leases expired",
	})

	step := newSteppedRun(service, stepClock)
	t.Cleanup(func() {
		if err := step.stop(); err != nil {
			t.Error(err)
		}
	})

	// The first pass reports both rows, in expiry order, and still sends the
	// later text; steppedRun holds Run paused at the end of each pass so
	// DispatchHealth never observes a partially recorded next pass.
	if _, err := step.pass(); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if got := mustOutboxItem(t, service, submission.OutboxID); got.State != sqlite.OutboxConfirmed {
		t.Fatalf("later text after first pass = %+v, want confirmed", got)
	}
	nowMS := stepClock.Now().UnixMilli()
	for _, want := range []sqlite.OutboxItem{uncalled, called} {
		var recovery FailedRecovery
		select {
		case recovery = <-recoveries:
		case <-time.After(5 * time.Second):
			t.Fatalf("no recovery failure reported for %s", want.OutboxID)
		}
		wantCalled := want.TransportCalledAtMS != nil
		if recovery.OutboxID != want.OutboxID || recovery.TransportCalled != wantCalled || recovery.AtMS != nowMS ||
			!strings.Contains(recovery.Error, "injected recovery failure") {
			t.Fatalf("recovery failure = %+v, want %s (transport called %t) at %d", recovery, want.OutboxID, wantCalled, nowMS)
		}
	}

	// Each subsequent pass tries both rows again and counts both failed
	// attempts, ending on the called row while Run is held paused.
	before := service.DispatchHealth().FailedRecoveries
	if _, err := step.pass(); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	health := service.DispatchHealth()
	if health.FailedRecoveries != before+2 || health.LastFailedRecovery == nil ||
		health.LastFailedRecovery.OutboxID != called.OutboxID || !health.LastFailedRecovery.TransportCalled ||
		health.FailedPasses != 0 || health.ConsecutiveFailedPasses != 0 || health.FailedLeases != 0 {
		t.Fatalf("health while the recoveries fail = %+v, want both counted on every pass, the called row last, and no failed pass or lease", health)
	}
	for _, stranded := range []sqlite.OutboxItem{uncalled, called} {
		if got := mustOutboxItem(t, service, stranded.OutboxID); !reflect.DeepEqual(got, stranded) {
			t.Fatalf("row whose recovery fails = %+v, want it as it was, %+v", got, stranded)
		}
	}
	if got := sender.requestCount(); got != 1 {
		t.Fatalf("transport requests while the recoveries fail = %d, want 1 (the later text)", got)
	}

	if _, err := raw.ExecContext(context.Background(), `DROP TRIGGER fail_recovery`); err != nil {
		t.Fatalf("drop trigger fail_recovery: %v", err)
	}
	if _, err := step.pass(); err != nil {
		t.Fatalf("recovery pass: %v", err)
	}
	if got := mustOutboxItem(t, service, uncalled.OutboxID); got.State != sqlite.OutboxConfirmed {
		t.Fatalf("uncalled row once its recovery works = %+v, want confirmed", got)
	}
	if got := mustOutboxItem(t, service, called.OutboxID); got.State != sqlite.OutboxUncertain {
		t.Fatalf("called row once its recovery works = %+v, want uncertain", got)
	}
	requests := requestsByID(sender)
	if len(requests) != 2 || requests[uncalled.TransportRequestID] != 1 ||
		requests[mustOutboxItem(t, service, submission.OutboxID).TransportRequestID] != 1 {
		t.Fatalf("transport requests = %v, want one each for the later text and the uncalled row", requests)
	}
	// The count keeps its history and stops growing.
	settled := service.DispatchHealth()
	if _, err := step.pass(); err != nil {
		t.Fatalf("settled pass: %v", err)
	}
	if after := service.DispatchHealth(); after.FailedRecoveries != settled.FailedRecoveries ||
		after.LastFailedRecovery == nil || after.FailedPasses != 0 {
		t.Fatalf("health once the recoveries work = %+v, want the %d failed recoveries kept and no failed pass",
			after, settled.FailedRecoveries)
	}
	select {
	case pass := <-failures:
		t.Fatalf("a pass failed: %+v", pass)
	default:
	}
}

// A failed pass waits out its backoff even when a submission wakes the
// dispatcher. A wake that ended the wait would let a steady stream of sends
// turn a storage fault that persists into a tight retry loop. The trigger
// fails every write to a due row, so the pass can neither lease the text nor
// set it aside, and fails.
func TestRunWaitsOutItsBackoffWhenASubmissionWakesIt(t *testing.T) {
	clock := &waitProbeClock{
		splitReadClock: &splitReadClock{now: messagingTestTime},
		waits:          make(chan time.Duration, 8),
	}
	store, raw := openReconcileTestStore(t, clock.Now())
	registry := newScriptedRegistry("wake-probe", &scriptedTextSender{})
	registry.setAvailable(true)
	service := newMessagingTestService(t, store, registry, clock)
	service.pollDelay, service.maxPollDelay = time.Hour, 8*time.Hour
	if _, err := raw.ExecContext(context.Background(), `
		CREATE TRIGGER fail_lease
		BEFORE UPDATE ON outbox
		WHEN OLD.state IN ('queued', 'not_dispatched')
		BEGIN
			SELECT RAISE(ABORT, 'injected lease failure');
		END
	`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
	mustSendText(t, service, SendTextCommand{
		CommonCommand: testCommonCommand("key-before-the-fault"),
		Body:          "queued while leases fail",
	})
	drainReconcileWake(service)

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- service.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-stopped:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run() error = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run() did not stop after cancellation")
		}
	})

	select {
	case wait := <-clock.waits:
		if wait != service.pollDelay {
			t.Fatalf("Run waits %v after its first failed pass, want the poll delay %v", wait, service.pollDelay)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not finish its first pass")
	}
	mustSendText(t, service, SendTextCommand{
		CommonCommand: testCommonCommand("key-during-the-backoff"),
		Body:          "submitted while Run backs off",
	})
	select {
	case wait := <-clock.waits:
		t.Fatalf("the submission's wake ended the backoff: Run passed again and waits %v", wait)
	case err := <-stopped:
		t.Fatalf("Run() returned %v during its backoff", err)
	case <-time.After(500 * time.Millisecond):
	}
	if health := service.DispatchHealth(); health.FailedPasses != 1 {
		t.Fatalf("failed passes = %d during the backoff, want 1", health.FailedPasses)
	}
}

// waitProbeClock reports each wait of an hour or more, the waits Run starts
// when the test sets its poll delay to an hour, and never fires their timers,
// so only a wake or cancellation can end one. Shorter timers bound transport
// calls and run on the system clock.
type waitProbeClock struct {
	*splitReadClock
	waits chan time.Duration
}

func (c *waitProbeClock) NewTimer(delay time.Duration) Timer {
	if delay < time.Hour {
		return c.splitReadClock.NewTimer(delay)
	}
	select {
	case c.waits <- delay:
	default:
	}
	return heldTimer{}
}

// heldTimer never fires: a receive from its nil channel blocks forever.
type heldTimer struct{}

func (heldTimer) C() <-chan time.Time { return nil }

func (heldTimer) Stop() bool { return true }
