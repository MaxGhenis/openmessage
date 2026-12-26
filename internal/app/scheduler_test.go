package app

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
)

func newSchedulerTestApp(t *testing.T) *App {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "c1", SourcePlatform: "sms"}); err != nil {
		t.Fatalf("conv: %v", err)
	}
	a := &App{Store: store, Logger: zerolog.Nop()}
	a.Connected.Store(true) // SMS route "ready"
	return a
}

func seedDue(t *testing.T, a *App, id string) {
	t.Helper()
	now := time.Now().UnixMilli()
	if err := a.Store.CreateScheduledMessage(&db.ScheduledMessage{
		ID: id, ConversationID: "c1", Body: "scheduled hi", SendAt: now - 1000,
		Status: db.ScheduleStatusPending, CreatedAt: now,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func TestRecordScheduledSendPersists(t *testing.T) {
	a := newSchedulerTestApp(t)
	msg := &db.Message{
		MessageID:      "wa-sched-1",
		ConversationID: "whatsapp:123@g.us",
		Body:           "scheduled hi",
		IsFromMe:       true,
		TimestampMS:    1000,
		Status:         "OUTGOING_SENT",
	}
	got, err := a.recordScheduledSend(msg, nil)
	if err != nil {
		t.Fatalf("recordScheduledSend: %v", err)
	}
	if got != msg {
		t.Fatal("expected the sent message to be returned")
	}
	// The core of B1: a WhatsApp/Signal scheduled send must be persisted
	// locally, or it never appears in the user's own thread.
	stored, err := a.Store.GetMessageByID("wa-sched-1")
	if err != nil {
		t.Fatalf("GetMessageByID: %v", err)
	}
	if stored == nil {
		t.Fatal("recordScheduledSend must persist the message locally")
	}
	// A send error passes through and persists nothing.
	if _, err := a.recordScheduledSend(nil, fmt.Errorf("send failed")); err == nil {
		t.Fatal("expected the send error to pass through")
	}
}

func TestProcessDueScheduledMessages_Sends(t *testing.T) {
	a := newSchedulerTestApp(t)
	seedDue(t, a, "s1")
	var gotBody string
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		gotBody = body
		return &db.Message{MessageID: "m99"}, nil
	}

	a.processDueScheduledMessages()

	if gotBody != "scheduled hi" {
		t.Errorf("send called with body=%q, want %q", gotBody, "scheduled hi")
	}
	got, _ := a.Store.GetScheduledMessage("s1")
	if got.Status != db.ScheduleStatusSent || got.SentMessageID != "m99" {
		t.Errorf("after send = %+v, want sent with m99", got)
	}
}

func TestProcessDueScheduledMessages_OfflineRetries(t *testing.T) {
	a := newSchedulerTestApp(t)
	a.Connected.Store(false) // SMS route NOT ready
	seedDue(t, a, "s1")
	called := false
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		called = true
		return &db.Message{MessageID: "x"}, nil
	}

	a.processDueScheduledMessages()

	if called {
		t.Error("send must not be attempted while the route is offline")
	}
	got, _ := a.Store.GetScheduledMessage("s1")
	if got.Status != db.ScheduleStatusPending || got.Attempts != 1 {
		t.Errorf("offline message should revert to pending (attempt 1), got %+v", got)
	}
}

func TestProcessDueScheduledMessages_FailsAfterMaxAttempts(t *testing.T) {
	a := newSchedulerTestApp(t)
	seedDue(t, a, "s1")
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		return nil, fmt.Errorf("send rejected")
	}

	// Each tick claims, fails, and either retries or (eventually) marks failed.
	for i := 0; i < scheduleMaxAttempts+1; i++ {
		a.processDueScheduledMessages()
	}

	got, _ := a.Store.GetScheduledMessage("s1")
	if got.Status != db.ScheduleStatusFailed {
		t.Errorf("after exhausting retries, status = %q, want failed", got.Status)
	}
	if got.LastError == "" {
		t.Errorf("expected a recorded error")
	}
}

func TestProcessDueScheduledMessages_UncertainSignalCommandErrorDoesNotRetry(t *testing.T) {
	a := newSchedulerTestApp(t)
	seedDue(t, a, "s1")
	calls := 0
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		calls++
		return nil, signallive.NewCommandError("parse Signal text send result: decode Signal media send JSON")
	}

	for i := 0; i < 3; i++ {
		a.processDueScheduledMessages()
	}

	if calls != 1 {
		t.Fatalf("send calls = %d, want 1 (uncertain post-dispatch Signal error must not retry)", calls)
	}
	got, _ := a.Store.GetScheduledMessage("s1")
	if got.Status != db.ScheduleStatusFailed || got.LastError == "" {
		t.Fatalf("after uncertain Signal failure = %+v, want failed status", got)
	}
}

type fakeSignalNotDispatchedError struct {
	err error
}

func (e fakeSignalNotDispatchedError) Error() string            { return e.err.Error() }
func (e fakeSignalNotDispatchedError) Unwrap() error            { return e.err }
func (e fakeSignalNotDispatchedError) SignalSendNotDispatched() {}

func TestProcessDueScheduledMessages_SignalLaunchFailureStillRetries(t *testing.T) {
	a := newSchedulerTestApp(t)
	seedDue(t, a, "s1")
	calls := 0
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		calls++
		if calls == 1 {
			return nil, fakeSignalNotDispatchedError{
				err: signallive.NewCommandError("send Signal message: daemon not running"),
			}
		}
		return &db.Message{MessageID: "signal:1700000000123"}, nil
	}

	a.processDueScheduledMessages()
	got, _ := a.Store.GetScheduledMessage("s1")
	if got.Status != db.ScheduleStatusPending || got.Attempts != 1 {
		t.Fatalf("after not-dispatched failure = %+v, want pending with 1 attempt recorded for retry", got)
	}

	a.processDueScheduledMessages()
	got, _ = a.Store.GetScheduledMessage("s1")
	if got.Status != db.ScheduleStatusSent || got.SentMessageID != "signal:1700000000123" || calls != 2 {
		t.Fatalf("after retry = %+v (calls=%d), want sent", got, calls)
	}
}

func TestStartStopScheduler(t *testing.T) {
	a := newSchedulerTestApp(t)
	seedDue(t, a, "s1")

	sending := make(chan struct{})
	release := make(chan struct{})
	calls := make(chan struct{}, 4)
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		calls <- struct{}{}
		close(sending)
		<-release
		return &db.Message{MessageID: "m1"}, nil
	}

	a.StartScheduler()
	select {
	case <-sending:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler did not run initial catch-up tick")
	}

	a.schedulerMu.Lock()
	stopCh := a.schedulerStop
	a.schedulerMu.Unlock()

	stopped := make(chan struct{})
	go func() {
		a.StopScheduler()
		close(stopped)
	}()

	select {
	case <-stopCh:
	case <-time.After(5 * time.Second):
		t.Fatal("StopScheduler did not close schedulerStop")
	}

	select {
	case <-stopped:
		t.Fatal("StopScheduler returned while in-flight send was still running")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopScheduler did not return after in-flight send finished")
	}

	// Idempotent stop and no-op start after stop.
	a.StopScheduler()
	seedDue(t, a, "s2")
	a.StartScheduler()
	select {
	case <-calls:
		// drain the single initial call
		select {
		case <-calls:
			t.Fatal("scheduler ran after StopScheduler")
		case <-time.After(50 * time.Millisecond):
		}
	default:
		t.Fatal("expected initial send call")
	}
}

// A message the last run was sending when it stopped may have gone out, so it
// is reported as failed and not sent again. Others are sent as usual.
func TestStartSchedulerFailsMessagesCutOffByTheLastStop(t *testing.T) {
	a := newSchedulerTestApp(t)
	for _, id := range []string{"cut-off", "due"} {
		seedDue(t, a, id)
	}
	if claimed, err := a.Store.ClaimScheduledMessage("cut-off"); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	sent := make(chan struct{}, 4)
	a.sendTextOverride = func(string, string, string) (*db.Message, error) {
		sent <- struct{}{}
		return &db.Message{MessageID: "m1"}, nil
	}

	a.StartScheduler()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the due message was not sent")
	}
	a.StopScheduler()

	if len(sent) != 0 {
		t.Fatal("more than the due message was sent")
	}
	for id, want := range map[string]string{"cut-off": db.ScheduleStatusFailed, "due": db.ScheduleStatusSent} {
		got, err := a.Store.GetScheduledMessage(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status != want || (want == db.ScheduleStatusFailed) != strings.Contains(got.LastError, "may have gone out") {
			t.Errorf("%s = %+v, want %s, saying it may have gone out only if it failed", id, got, want)
		}
	}
}

func TestStopSchedulerSkipsRemainingDueBatch(t *testing.T) {
	a := newSchedulerTestApp(t)
	seedDue(t, a, "s1")
	seedDue(t, a, "s2")

	sending := make(chan struct{})
	release := make(chan struct{})
	var sendCount int
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		sendCount++
		if sendCount == 1 {
			close(sending)
			<-release
		}
		return &db.Message{MessageID: fmt.Sprintf("m%d", sendCount)}, nil
	}

	a.StartScheduler()
	select {
	case <-sending:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler did not start sending first due message")
	}

	a.schedulerMu.Lock()
	stopCh := a.schedulerStop
	a.schedulerMu.Unlock()

	stopped := make(chan struct{})
	go func() {
		a.StopScheduler()
		close(stopped)
	}()

	// Wait until StopScheduler has closed schedulerStop so release is
	// deterministically ordered after the stop signal.
	select {
	case <-stopCh:
	case <-time.After(5 * time.Second):
		t.Fatal("StopScheduler did not close schedulerStop")
	}

	select {
	case <-stopped:
		t.Fatal("StopScheduler returned while in-flight send was still running")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopScheduler did not return after in-flight send finished")
	}

	s1, err := a.Store.GetScheduledMessage("s1")
	if err != nil {
		t.Fatalf("GetScheduledMessage(s1): %v", err)
	}
	s2, err := a.Store.GetScheduledMessage("s2")
	if err != nil {
		t.Fatalf("GetScheduledMessage(s2): %v", err)
	}
	sentCount := 0
	pendingCount := 0
	for _, sm := range []*db.ScheduledMessage{s1, s2} {
		switch sm.Status {
		case db.ScheduleStatusSent:
			sentCount++
		case db.ScheduleStatusPending:
			pendingCount++
		}
	}
	if sendCount != 1 || sentCount != 1 || pendingCount != 1 {
		t.Fatalf("after mid-batch stop: sendCount=%d s1=%+v s2=%+v, want 1 sent and 1 remaining pending", sendCount, s1, s2)
	}
}

func TestAppCloseStopsScheduler(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{ConversationID: "c1", SourcePlatform: "sms"}); err != nil {
		store.Close()
		t.Fatalf("conv: %v", err)
	}
	a := &App{Store: store, Logger: zerolog.Nop()}
	a.Connected.Store(true)
	seedDue(t, a, "s1")

	sending := make(chan struct{})
	release := make(chan struct{})
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		close(sending)
		<-release
		return &db.Message{MessageID: "m1"}, nil
	}

	a.StartScheduler()
	select {
	case <-sending:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler did not run initial tick")
	}

	a.schedulerMu.Lock()
	stopCh := a.schedulerStop
	a.schedulerMu.Unlock()

	closed := make(chan struct{})
	go func() {
		a.Close()
		close(closed)
	}()

	select {
	case <-stopCh:
	case <-time.After(5 * time.Second):
		t.Fatal("App.Close did not close schedulerStop")
	}

	// If App.Close skipped StopScheduler, it would return immediately and
	// close the store underneath the in-flight send.
	select {
	case <-closed:
		t.Fatal("App.Close returned while scheduler send was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("App.Close did not return after in-flight send finished")
	}

	// Calling Close before StartScheduler must prevent later StartScheduler calls.
	store2, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("store2: %v", err)
	}
	a2 := &App{Store: store2, Logger: zerolog.Nop()}
	a2.Close()
	a2.StartScheduler()
	a2.schedulerMu.Lock()
	schedulerClosed := a2.schedulerClosed
	schedulerStop := a2.schedulerStop
	a2.schedulerMu.Unlock()
	if !schedulerClosed || schedulerStop != nil {
		t.Fatalf("after Close+StartScheduler: schedulerClosed=%v schedulerStop=%v, want true, nil", schedulerClosed, schedulerStop)
	}
}

func TestGoogleSendStepErrorPreDispatchRemainsRetryable(t *testing.T) {
	preErr := googleSendStepError(fmt.Errorf("reserve tmp alias: %w", ErrGooglePreDispatch))
	if !errors.Is(preErr, ErrGooglePreDispatch) {
		t.Fatalf("expected ErrGooglePreDispatch to be preserved, got %v", preErr)
	}
	if errors.Is(preErr, errScheduledSendUnconfirmed) {
		t.Fatalf("pre-dispatch error must not be wrapped with errScheduledSendUnconfirmed: %v", preErr)
	}
	ambigErr := googleSendStepError(errors.New("network timeout"))
	if !errors.Is(ambigErr, errScheduledSendUnconfirmed) {
		t.Fatalf("ambiguous error must wrap errScheduledSendUnconfirmed: %v", ambigErr)
	}

	a := newSchedulerTestApp(t)
	seedDue(t, a, "s-pre")
	a.sendTextOverride = func(cid, body, rt string) (*db.Message, error) {
		return nil, preErr
	}
	a.processDueScheduledMessages()
	got, err := a.Store.GetScheduledMessage("s-pre")
	if err != nil || got == nil || got.Status != db.ScheduleStatusPending || got.Attempts != 1 {
		t.Fatalf("scheduled message after pre-dispatch failure = (%+v, %v), want pending with Attempts=1", got, err)
	}
}
