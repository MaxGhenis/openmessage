package signallive

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestHandleTypingMessageSupportsDirectGroupIDAndResolvesContactName(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Swift",
		IsGroup:        false,
		SourcePlatform: "signal",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("UpsertConversation(dm): %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:abc+123=",
		Name:           "Hiking",
		IsGroup:        true,
		SourcePlatform: "signal",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("UpsertConversation(group): %v", err)
	}

	type typingEvt struct {
		conversationID string
		senderName     string
		senderNumber   string
		typing         bool
	}
	var got []typingEvt

	bridge := &Bridge{
		store:  store,
		logger: zerolog.Nop(),
		callbacks: Callbacks{
			OnTypingChange: func(conversationID, senderName, senderNumber string, typing bool) {
				got = append(got, typingEvt{conversationID, senderName, senderNumber, typing})
			},
		},
	}

	// signal-cli emits groupId directly on typingMessage (without groupInfo wrapper).
	groupLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"typingMessage":{"action":"STARTED","timestamp":1700000000123,"groupId":"abc+123="}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", groupLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(group typing) = (%v, %v), want (true, nil)", processed, err)
	}

	// Unknown peer with no envSourceName, participant entry, or DM conversation leaves senderName empty.
	unknownLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15559876543","timestamp":1700000000125,"typingMessage":{"action":"STARTED","groupId":"abc+123="}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", unknownLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(unknown typing) = (%v, %v), want (true, nil)", processed, err)
	}

	// Own-number typing echo must be ignored.
	selfLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15550001111","timestamp":1700000000124,"typingMessage":{"action":"STARTED"}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", selfLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(self typing) = (%v, %v), want (true, nil)", processed, err)
	}

	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].conversationID != "signal-group:abc+123=" {
		t.Fatalf("conversationID = %q, want signal-group:abc+123=", got[0].conversationID)
	}
	if got[0].senderName != "Taylor Swift" {
		t.Fatalf("senderName = %q, want Taylor Swift", got[0].senderName)
	}
	if !got[0].typing {
		t.Fatal("typing = false, want true")
	}
	if got[1].senderName != "" || got[1].senderNumber != "+15559876543" {
		t.Fatalf("got[1] = %+v, want empty senderName with preserved senderNumber", got[1])
	}
}

func TestSendTypingBuildsSignalCLIArgs(t *testing.T) {
	origRun := runSignalCLI
	t.Cleanup(func() { runSignalCLI = origRun })

	var calls [][]string
	runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		return nil, nil
	}

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}

	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", true); err != nil {
		t.Fatalf("SendTyping(dm, true): %v", err)
	}
	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", false); err != nil {
		t.Fatalf("SendTyping(dm, false): %v", err)
	}
	if err := bridge.SendTyping(context.Background(), "signal-group:grp123", true); err != nil {
		t.Fatalf("SendTyping(group, true): %v", err)
	}

	want := [][]string{
		{"-a", "+15550001111", "sendTyping", "+15551234567"},
		{"-a", "+15550001111", "sendTyping", "-s", "+15551234567"},
		{"-a", "+15550001111", "sendTyping", "--group-id", "grp123"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("signal-cli calls = %#v, want %#v", calls, want)
	}
}

func TestSendTypingYieldsImmediatelyWhenBusyOrDrainingOrPrioritized(t *testing.T) {
	origRun := runSignalCLI
	t.Cleanup(func() { runSignalCLI = origRun })

	var runCalls int
	runSignalCLI = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		runCalls++
		return nil, nil
	}

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}

	// 1. Disconnected bridge reports skipped not_connected without spawning signal-cli.
	disconnected := &Bridge{configDir: t.TempDir(), logger: zerolog.Nop(), account: "+15550001111"}
	err := disconnected.SendTyping(context.Background(), "signal:+15551234567", true)
	var skipper interface{ TypingSkipReason() string }
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "not_connected" {
		t.Fatalf("disconnected SendTyping error = %v, want TypingSkipReason=not_connected", err)
	}

	// 2. When commandMu is already held by a poll or send, SendTyping must drop immediately without waiting.
	bridge.commandMu.Lock()
	start := time.Now()
	err = bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	elapsed := time.Since(start)
	bridge.commandMu.Unlock()
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "busy" {
		t.Fatalf("busy SendTyping error = %v, want TypingSkipReason=busy", err)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("SendTyping blocked for %v while gate busy, want immediate drop", elapsed)
	}

	// 3. When a high-priority waiter is waiting on commandMu, SendTyping yields even if the slot just opened.
	bridge.commandMu.priorityWaiters.Store(1)
	err = bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	bridge.commandMu.priorityWaiters.Store(0)
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "busy" {
		t.Fatalf("prioritized waiter SendTyping error = %v, want TypingSkipReason=busy", err)
	}

	// 4. When receiveDraining is active, SendTyping drops immediately.
	bridge.receiveDraining.Store(true)
	err = bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	bridge.receiveDraining.Store(false)
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "busy" {
		t.Fatalf("draining SendTyping error = %v, want TypingSkipReason=busy", err)
	}

	if runCalls != 0 {
		t.Fatalf("runSignalCLI called %d times when skipped/busy, want 0", runCalls)
	}
}

func TestClearTypingWaitsBrieflyForGateAndYieldsToPriority(t *testing.T) {
	origRun := runSignalCLI
	t.Cleanup(func() { runSignalCLI = origRun })

	var calls [][]string
	runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		return nil, nil
	}

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}

	// Regular SendTyping drops immediately while gate is held, whereas ClearTyping
	// waits briefly for the gate to release and succeeds.
	bridge.commandMu.Lock()
	var skipper interface{ TypingSkipReason() string }
	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", false); !errors.As(err, &skipper) || skipper.TypingSkipReason() != "busy" {
		bridge.commandMu.Unlock()
		t.Fatalf("SendTyping while held = %v, want busy", err)
	}
	go func() {
		time.Sleep(40 * time.Millisecond)
		bridge.commandMu.Unlock()
	}()
	if err := bridge.ClearTyping(context.Background(), "signal:+15551234567"); err != nil {
		t.Fatalf("ClearTyping after brief gate wait = %v, want nil", err)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %#v, want 1 clear call", calls)
	}

	// ClearTyping still yields immediately when a priority waiter arrives.
	bridge.commandMu.priorityWaiters.Store(1)
	if err := bridge.ClearTyping(context.Background(), "signal:+15551234567"); !errors.As(err, &skipper) || skipper.TypingSkipReason() != "busy" {
		bridge.commandMu.priorityWaiters.Store(0)
		t.Fatalf("ClearTyping with priorityWaiters = %v, want busy", err)
	}
	bridge.commandMu.priorityWaiters.Store(0)

	// Cancelled typing runs attach signalTypingStopGrace (< signalStopGrace = 3s) so
	// they do not hold commandMu past opt-out drains or stop handoffs.
	var cmd exec.Cmd
	configureSignalStop(withSignalStopGrace(context.Background(), signalTypingStopGrace), &cmd, "", "")
	if cmd.WaitDelay != signalTypingStopGrace || cmd.WaitDelay >= signalStopGrace {
		t.Fatalf("typing cmd.WaitDelay = %v, want %v (< %v)", cmd.WaitDelay, signalTypingStopGrace, signalStopGrace)
	}

	// Parallel ClearTyping calls sharing an overall deadline wait past 400ms instead of
	// failing busy on the second call when the first holds the gate for 450ms.
	var callMu sync.Mutex
	calls = nil
	runSignalCLI = func(callCtx context.Context, _ string, args ...string) ([]byte, error) {
		if grace, ok := callCtx.Value(signalStopGraceKey{}).(time.Duration); !ok || grace != signalTypingStopGrace {
			t.Errorf("runSignalCLI typing grace = (%v, %v), want %v", grace, ok, signalTypingStopGrace)
		}
		time.Sleep(450 * time.Millisecond)
		callMu.Lock()
		calls = append(calls, append([]string(nil), args...))
		callMu.Unlock()
		return nil, nil
	}
	overallCtx, cancelOverall := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelOverall()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, target := range []string{"signal:+15551234567", "signal:+15559876543"} {
		i, target := i, target
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = bridge.ClearTyping(overallCtx, target)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("parallel ClearTyping errs = %v, want both nil", errs)
	}
	if len(calls) != 2 {
		t.Fatalf("parallel calls = %d, want 2", len(calls))
	}

	// ClearTyping still returns busy cleanly once caller deadline expires while gate is held.
	bridge.commandMu.Lock()
	defer bridge.commandMu.Unlock()
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancelShort()
	if err := bridge.ClearTyping(shortCtx, "signal:+15551234567"); !errors.As(err, &skipper) || skipper.TypingSkipReason() != "busy" {
		t.Fatalf("short-deadline ClearTyping err = %v, want busy", err)
	}
}
