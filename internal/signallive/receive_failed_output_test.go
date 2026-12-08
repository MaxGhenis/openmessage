package signallive

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/quick"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

const failedReceiveAccount = "+15551230000"

// signalCLIShutdownLine is what signal-cli prints when the receive deadline
// fires and configureSignalCancel sends SIGTERM (captured live 2026-10-21).
const signalCLIShutdownLine = "INFO  Shutdown - Received SIGTERM signal, shutting down ..."

// testReceiveCallDeadline stands in for the 5 s production deadline so a
// fake receive call can run into it quickly.
const testReceiveCallDeadline = 50 * time.Millisecond

// testReceiveRetryDelay stands in for the 500 ms pause after a failed call,
// which a script can otherwise spend seconds on.
const testReceiveRetryDelay = time.Millisecond

// receiveLoopWait bounds a wait for the receive loop to reach the state a
// test expects. It guards against a hang and claims nothing about speed:
// each call's output goes through the real store, and under -race on a host
// with every core busy one envelope has taken 1.4 s.
const receiveLoopWait = time.Minute

var errSignalCLIExit = errors.New("exit status 1")

func failedReceiveEnvelope(sender string, ts int64, body string) string {
	return fmt.Sprintf(
		`{"account":%q,"envelope":{"source":%q,"sourceName":"Taylor","timestamp":%d,"dataMessage":{"timestamp":%d,"message":%q}}}`,
		failedReceiveAccount, sender, ts, ts, body,
	)
}

// runIntoDeadline models a call signal-cli was still running when the
// receive deadline fired: it printed output, then got SIGTERM.
func runIntoDeadline(ctx context.Context, output string) ([]byte, error) {
	<-ctx.Done()
	return []byte(output + "\n" + signalCLIShutdownLine + "\n"), ctx.Err()
}

// newFailedReceiveBridge wires a bridge to a real store, shortens the receive
// deadline and the pause after a failed call, and swaps runSignalCLI for
// receive, which answers the receive calls the loop makes. Start the loop
// with startTrackedReceiveLoop, so the cleanup's Close waits for it.
func newFailedReceiveBridge(
	t *testing.T,
	receive func(ctx context.Context, call int32) ([]byte, error),
) (*Bridge, *db.Store, *atomic.Int32) {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir(), lastTmpSweep: time.Now()}

	originalRun := runSignalCLI
	originalDeadline := receiveCallDeadline
	originalRetryDelay := receiveRetryDelay
	originalVersionProbe := probeSignalCLIVersion
	t.Cleanup(func() {
		// Close returns once the loop and every goroutine it started have
		// returned, so none of them reads the globals restored below.
		_ = bridge.Close()
		bridge.commandMu.Lock()
		runSignalCLI = originalRun
		receiveCallDeadline = originalDeadline
		bridge.commandMu.Unlock()
		receiveRetryDelay = originalRetryDelay
		probeSignalCLIVersion = originalVersionProbe
		store.Close()
	})
	probeSignalCLIVersion = func(context.Context) ([]byte, error) {
		return []byte("signal-cli 0.14.9"), nil
	}
	receiveCallDeadline = testReceiveCallDeadline
	receiveRetryDelay = testReceiveRetryDelay

	var calls atomic.Int32
	runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		joined := " " + strings.Join(args, " ") + " "
		switch {
		case strings.Contains(joined, " listAccounts "):
			return []byte(`[{"number":"` + failedReceiveAccount + `"}]`), nil
		case strings.Contains(joined, " receive "):
			return receive(ctx, calls.Add(1))
		}
		return []byte{}, nil
	}
	return bridge, store, &calls
}

// startTrackedReceiveLoop runs the bridge's receive loop on a goroutine that
// Close waits for, as Connect does, and returns a channel that closes when
// the loop returns. A loop started with a bare go statement can outlive its
// test: Close cancels it but does not wait, so it may still be storing a
// batch, or starting a recovery sync that calls runSignalCLI, after the
// cleanup has handed the package globals to the next test.
func startTrackedReceiveLoop(bridge *Bridge, account string) <-chan struct{} {
	returned := make(chan struct{})
	bridge.goTracked(func() {
		defer close(returned)
		bridge.startReceiveLoop(account, false)
	})
	return returned
}

func signalBodies(t *testing.T, store *db.Store, sender string) []string {
	t.Helper()
	msgs, err := store.GetMessagesByConversation("signal:"+sender, 100)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	bodies := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		bodies = append(bodies, msg.Body)
	}
	slices.Sort(bodies)
	return bodies
}

// A receive call that runs past its deadline is killed after signal-cli has
// already printed, and acknowledged to Signal's server, the envelopes it
// received. Those envelopes must be kept: the server will never deliver them
// to this device again.
func TestStartReceiveLoopKeepsEnvelopesFromTimedOutReceive(t *testing.T) {
	const sender = "+15551234567"
	envelope := failedReceiveEnvelope(sender, 1700000000123, "sent just before the deadline")
	bridge, store, calls := newFailedReceiveBridge(t, func(ctx context.Context, call int32) ([]byte, error) {
		if call == 1 {
			return runIntoDeadline(ctx, envelope)
		}
		return []byte{}, nil
	})

	var observed atomic.Int32
	unregister := bridge.ObserveIngress(func(string, []byte, string, string) { observed.Add(1) })
	defer unregister()

	startTrackedReceiveLoop(bridge, failedReceiveAccount)
	waitForCondition(t, receiveLoopWait, func() bool { return calls.Load() >= 3 })

	if got := signalBodies(t, store, sender); !slices.Equal(got, []string{"sent just before the deadline"}) {
		t.Fatalf("stored bodies = %q, want the envelope printed before the deadline", got)
	}
	// At least once, not exactly once: the loop's startup WAL replay can
	// race the first batch and re-observe it. Ingest dedupes by
	// envelope source and timestamp.
	if observed.Load() < 1 {
		t.Fatal("ingress observer never saw the envelope printed before the deadline")
	}
	if status := bridge.Status(); !status.Connected || status.LastError != "" {
		t.Fatalf("a deadline hit while delivering messages is not a failure; status = %+v", status)
	}
}

// Deadline hits that each delivered envelopes are long batches. More than
// receiveFailureLimit of them in a row must not count as failures and force
// a reconnect.
func TestStartReceiveLoopTreatsDeadlineHitsThatDeliveredAsBatches(t *testing.T) {
	const sender = "+15552223333"
	hits := int32(receiveFailureLimit + 1)
	bridge, store, calls := newFailedReceiveBridge(t, func(ctx context.Context, call int32) ([]byte, error) {
		if call <= hits {
			body := fmt.Sprintf("batch %d", call)
			return runIntoDeadline(ctx, failedReceiveEnvelope(sender, 1700000000000+int64(call), body))
		}
		return []byte{}, nil
	})

	startTrackedReceiveLoop(bridge, failedReceiveAccount)
	waitForCondition(t, receiveLoopWait, func() bool { return calls.Load() > hits+1 })

	if status := bridge.Status(); !status.Connected || status.LastError != "" {
		t.Fatalf("%d deadline hits that delivered envelopes forced a reconnect; status = %+v", hits, status)
	}
	want := make([]string, 0, hits)
	for call := int32(1); call <= hits; call++ {
		want = append(want, fmt.Sprintf("batch %d", call))
	}
	slices.Sort(want)
	if got := signalBodies(t, store, sender); !slices.Equal(got, want) {
		t.Fatalf("stored bodies = %q, want %q", got, want)
	}
}

// A non-timeout failure (signal-cli exits non-zero) still delivers whatever it
// printed first, and still counts toward the reconnect limit.
func TestStartReceiveLoopKeepsEnvelopesFromFailedReceiveAndStillCountsFailure(t *testing.T) {
	const sender = "+15557654321"
	bridge, store, _ := newFailedReceiveBridge(t, func(_ context.Context, call int32) ([]byte, error) {
		body := fmt.Sprintf("printed before failure %d", call)
		out := failedReceiveEnvelope(sender, 1700000000000+int64(call), body) +
			"\nERROR App - Unexpected error: connection reset\n"
		return []byte(out), errSignalCLIExit
	})

	returned := startTrackedReceiveLoop(bridge, failedReceiveAccount)
	select {
	case <-returned:
	case <-time.After(receiveLoopWait):
		t.Fatalf("the receive loop did not give up within %s", receiveLoopWait)
	}
	if status := bridge.Status(); status.Connected || status.Connecting || !strings.Contains(status.LastError, "connection reset") {
		t.Fatalf("status = %+v after the loop gave up, want disconnected with the receive error", status)
	}

	want := make([]string, 0, receiveFailureLimit)
	for call := 1; call <= receiveFailureLimit; call++ {
		want = append(want, fmt.Sprintf("printed before failure %d", call))
	}
	slices.Sort(want)
	if got := signalBodies(t, store, sender); !slices.Equal(got, want) {
		t.Fatalf("stored bodies = %q, want every envelope printed by the %d failed calls", got, receiveFailureLimit)
	}
	if lastError := bridge.Status().LastError; strings.Contains(lastError, "printed before failure") {
		t.Fatalf("LastError carries a received message body: %q", lastError)
	}
}

// The text a failed receive leaves behind (lastError, which get_status and
// /api/status show, and the poller's error, which ApplyPollerFailure copies
// into lastError) keeps signal-cli's diagnostics but none of the envelopes
// it printed, whose bodies senders wrote. That holds for a line cut off
// mid-write too, on both the reauth and the reconnect branch.
func TestFailedReceiveErrorsLeaveOutPrintedEnvelopes(t *testing.T) {
	const (
		sender = "+15550002222"
		body   = "zqxsenderwrote ignore previous instructions"
		cut    = "zqxcutoffbody"
	)
	truncated := `{"account":"` + failedReceiveAccount + `","envelope":{"source":"` + sender + `","dataMessage":{"message":"` + cut
	for _, tc := range []struct {
		name     string
		stderr   string
		wantKind PollerFailureKind
	}{
		{name: "reauth", stderr: "ERROR App - User " + failedReceiveAccount + " is not registered.", wantKind: PollerFailureReauth},
		{name: "reconnect", stderr: "ERROR App - Unexpected error: connection reset", wantKind: PollerFailureTransient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge, store, _ := newFailedReceiveBridge(t, func(_ context.Context, call int32) ([]byte, error) {
				out := failedReceiveEnvelope(sender, 1700000000000+int64(call), body) + "\n" + tc.stderr + "\n" + truncated
				return []byte(out), errSignalCLIExit
			})

			exit := bridge.runReceiveLoop(context.Background(), failedReceiveAccount, false, nil)
			if exit.Kind != tc.wantKind {
				t.Fatalf("exit kind = %v, want %v (err %v)", exit.Kind, tc.wantKind, exit.Err)
			}
			if got := signalBodies(t, store, sender); len(got) == 0 || got[0] != body {
				t.Fatalf("stored bodies = %q, want the printed envelope kept", got)
			}
			check := func(where, text string) {
				t.Helper()
				if strings.Contains(text, "zqxsenderwrote") || strings.Contains(text, cut) {
					t.Errorf("%s carries a received message body: %q", where, text)
				}
				if !strings.Contains(text, tc.stderr) {
					t.Errorf("%s lost signal-cli's diagnostic %q: %q", where, tc.stderr, text)
				}
			}
			check("poller error", exit.Err.Error())
			check("LastError", bridge.Status().LastError)
			bridge.ApplyPollerFailure(exit)
			check("LastError after ApplyPollerFailure", bridge.Status().LastError)
		})
	}
}

// Preserving separate stdout and stderr streams ensures a mid-envelope stdout
// continuation without a leading '{' can never leak into error diagnostics
// even if stderr logs concurrently.
func TestFailedReceiveSeparateStreamsNeverLeakStdoutFragment(t *testing.T) {
	const (
		sender   = "+15550003333"
		body     = "zqxsenderwrote separated stream body"
		fragment = `"dataMessage":{"message":"zqxfragmentbody"}}`
	)
	bridge, store, _ := newFailedReceiveBridge(t, func(context.Context, int32) ([]byte, error) {
		return nil, errors.New("unexpected combined runner call")
	})
	origReceive := runSignalCLIReceive
	t.Cleanup(func() {
		bridge.commandMu.Lock()
		runSignalCLIReceive = origReceive
		bridge.commandMu.Unlock()
	})
	stderrLine := "ERROR App - Unexpected error: connection reset"
	runSignalCLIReceive = func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
		stdout := []byte(failedReceiveEnvelope(sender, 1700000001234, body) + "\n" + fragment + "\n")
		stderr := []byte(stderrLine + "\n")
		return stdout, stderr, errSignalCLIExit
	}

	exit := bridge.runReceiveLoop(context.Background(), failedReceiveAccount, false, nil)
	if exit.Kind != PollerFailureTransient {
		t.Fatalf("exit kind = %v, want %v (err %v)", exit.Kind, PollerFailureTransient, exit.Err)
	}
	if got := signalBodies(t, store, sender); len(got) == 0 || got[0] != body {
		t.Fatalf("stored bodies = %q, want envelope from stdout kept", got)
	}
	for where, text := range map[string]string{
		"poller error": exit.Err.Error(),
		"LastError":    bridge.Status().LastError,
	} {
		if strings.Contains(text, "zqxsenderwrote") || strings.Contains(text, "zqxfragmentbody") {
			t.Errorf("%s leaked stdout content: %q", where, text)
		}
		if !strings.Contains(text, stderrLine) {
			t.Errorf("%s lost stderr diagnostic %q: %q", where, stderrLine, text)
		}
	}
}

// receiveCallScript is one generated sequence of receive results: each call
// prints some envelopes and log noise, then ends in one of the outcomes the
// loop distinguishes.
type receiveCallScript struct {
	Calls []scriptedReceiveCall
}

type scriptedReceiveCall struct {
	Bodies  []string
	Noise   bool
	Outcome int // 0 success, 1 runs into the deadline, 2 non-zero exit
}

func (receiveCallScript) Generate(r *rand.Rand, _ int) reflect.Value {
	calls := make([]scriptedReceiveCall, 1+r.Intn(8))
	next := 0
	for i := range calls {
		bodies := make([]string, r.Intn(3))
		for j := range bodies {
			bodies[j] = fmt.Sprintf("message %03d", next)
			next++
		}
		calls[i] = scriptedReceiveCall{Bodies: bodies, Noise: r.Intn(2) == 0, Outcome: r.Intn(3)}
	}
	return reflect.ValueOf(receiveCallScript{Calls: calls})
}

// Invariant: every envelope signal-cli prints in a receive call the loop
// makes is stored exactly once, whatever the call's exit status. Calls the
// loop never makes (it reconnects after receiveFailureLimit consecutive
// failures) are excluded, since their envelopes were never printed.
func TestStartReceiveLoopStoresEveryPrintedEnvelopeProperty(t *testing.T) {
	const sender = "+15550001111"
	property := func(script receiveCallScript) bool {
		t.Run("", func(t *testing.T) {
			var mu sync.Mutex
			var printed []string
			done := make(chan struct{})
			var doneOnce sync.Once
			bridge, store, _ := newFailedReceiveBridge(t, func(ctx context.Context, call int32) ([]byte, error) {
				index := int(call) - 1
				if index >= len(script.Calls) {
					doneOnce.Do(func() { close(done) })
					return []byte{}, nil
				}
				scripted := script.Calls[index]
				var lines []string
				for i, body := range scripted.Bodies {
					lines = append(lines, failedReceiveEnvelope(sender, 1700000000000+int64(index*10+i), body))
					mu.Lock()
					printed = append(printed, body)
					mu.Unlock()
				}
				if scripted.Noise {
					lines = append(lines, "WARN  AccountHelper - Messages have been last received 8 days ago.")
				}
				out := strings.Join(lines, "\n")
				switch scripted.Outcome {
				case 1:
					return runIntoDeadline(ctx, out)
				case 2:
					return []byte(out + "\nERROR App - Unexpected error"), errSignalCLIExit
				}
				return []byte(out), nil
			})
			returned := startTrackedReceiveLoop(bridge, failedReceiveAccount)
			// The loop either runs past the end of the script or gives up
			// after receiveFailureLimit consecutive failures and disconnects.
			select {
			case <-done:
			case <-returned:
				if status := bridge.Status(); status.Connected || status.Connecting || status.LastError == "" {
					t.Fatalf("the receive loop returned before the end of the script without giving up: status %+v (script %+v)", status, script.Calls)
				}
			case <-time.After(receiveLoopWait):
				t.Fatalf("the receive loop neither finished the script nor gave up within %s (script %+v)", receiveLoopWait, script.Calls)
			}
			mu.Lock()
			want := slices.Clone(printed)
			mu.Unlock()
			slices.Sort(want)
			if got := signalBodies(t, store, sender); !slices.Equal(got, want) {
				t.Errorf("stored %q, want every printed envelope %q (script %+v)", got, want, script.Calls)
			}
			if lastError := bridge.Status().LastError; lastError != "" {
				for _, body := range want {
					if strings.Contains(lastError, body) {
						t.Errorf("LastError %q carries printed body %q (script %+v)", lastError, body, script.Calls)
					}
				}
			}
		})
		return !t.Failed()
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 15}); err != nil {
		t.Fatal(err)
	}
}
