package ingest

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestWorkerChangesBroadcastAfterProjectedDrain(t *testing.T) {
	decoder := i01DecoderFunc(func(
		_ context.Context,
		_ bridge.RawIngressRecord,
	) ([]bridge.Event, error) {
		return i01OutgoingMessageEvents("changes-projected", "projected body", ""), nil
	})
	harness := i01NewHarness(t, decoder, nil)
	changes := harness.worker.Changes()

	i01MustAppend(t, harness.sink, i01IngressRecord(
		"changes:projected",
		[]byte("projected"),
	))
	harness.worker.drain(context.Background())

	message, err := i01GetMessage(harness.messages, "changes-projected")
	if err != nil {
		t.Fatalf("GetMessageByRemote() after drain: %v", err)
	}
	if message.Body != "projected body" {
		t.Fatalf("projected message body = %q, want projected body", message.Body)
	}
	assertWorkerChangeClosed(t, changes, "projected drain")

	next := harness.worker.Changes()
	if next == changes {
		t.Fatal("Changes() did not replace the closed broadcast channel")
	}
	assertWorkerChangeOpen(t, next, "replacement channel")
}

// A storage fault keeps failing through every attempt of the startup drain and
// of the first retry. Nothing else arrives, so only Run's repeated retries can
// store the message.
func TestRunRetriesAFrameLeftUnprocessedOnAQuietAccount(t *testing.T) {
	harness := i01NewHarness(t, i01DecoderFunc(func(
		context.Context,
		bridge.RawIngressRecord,
	) ([]bridge.Event, error) {
		return append([]bridge.Event{{
			Kind: bridge.EventConversation,
			Conversation: &bridge.ConversationEvent{
				RemoteConversationID: i01RemoteConversationID, Kind: "direct", Title: "Ann",
			},
		}}, i01OutgoingMessageEvents("retried", "body", "")...), nil
	}), nil)
	busy := hpTransientError(t)
	var failures atomic.Int32
	harness.worker.fault = func(point string) error {
		if point == "conversation-upserted" && failures.Add(1) <= 2*(maxTransientRetries+1) {
			return busy
		}
		return nil
	}
	harness.worker.retryEvery = 20 * time.Millisecond
	// Straight into the inbox: the sink would also wake the worker.
	if _, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: "inbox-retried", AccountID: i01AccountID, Generation: 1,
		Codec: i01Codec, CodecVersion: 1, Payload: []byte("frame"),
	}); err != nil {
		t.Fatal(err)
	}

	i01StartWorker(t, harness.worker)
	i01WaitFor(t, "the message after the database freed up", func() bool {
		message, err := i01GetMessage(harness.messages, "retried")
		return err == nil && message.Body == "body"
	})
	if failed := failures.Load(); failed <= 2*(maxTransientRetries+1) {
		t.Fatalf("attempts = %d, want the startup drain and the first retry to fail first", failed)
	}
}

// A queued replay of an older frame must run before a newer frame is applied,
// so the timer's drain waits while anything is queued.
func TestRetryDrainWaitsForQueuedWork(t *testing.T) {
	var decoded atomic.Int32
	harness := i01NewHarness(t, i01DecoderFunc(func(
		context.Context,
		bridge.RawIngressRecord,
	) ([]bridge.Event, error) {
		decoded.Add(1)
		return nil, nil
	}), nil)
	if _, err := harness.messages.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: "inbox-newer", AccountID: i01AccountID, Generation: 1,
		Codec: i01Codec, CodecVersion: 1, Payload: []byte("newer"),
	}); err != nil {
		t.Fatal(err)
	}

	harness.worker.work <- workItem{replay: true}
	harness.worker.retryDrain(context.Background())
	if got := decoded.Load(); got != 0 {
		t.Fatalf("decoded %d frames with a replay still queued, want 0", got)
	}

	<-harness.worker.work
	harness.worker.retryDrain(context.Background())
	if got := decoded.Load(); got != 1 {
		t.Fatalf("decoded %d frames with nothing queued, want 1", got)
	}
}

func TestWorkerChangesDoesNotBroadcastForQuarantinedOrNoopDrain(t *testing.T) {
	tests := []struct {
		name   string
		record bridge.RawIngressRecord
	}{
		{
			name: "quarantined",
			record: func() bridge.RawIngressRecord {
				record := i01IngressRecord(
					"changes:quarantined",
					[]byte("quarantined"),
				)
				record.Codec = "changes.unknown"
				return record
			}(),
		},
		{
			name: "no events",
			record: i01IngressRecord(
				"changes:no-events",
				[]byte("no-events"),
			),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoder := i01DecoderFunc(func(
				_ context.Context,
				_ bridge.RawIngressRecord,
			) ([]bridge.Event, error) {
				return nil, nil
			})
			harness := i01NewHarness(t, decoder, nil)
			changes := harness.worker.Changes()

			i01MustAppend(t, harness.sink, test.record)
			harness.worker.drain(context.Background())

			i01AssertNoPending(t, harness.messages)
			assertWorkerChangeOpen(t, changes, test.name+" drain")
		})
	}
}

func assertWorkerChangeClosed(t *testing.T, changes <-chan struct{}, description string) {
	t.Helper()
	// The worker broadcasts after the drain pass that advanced the counters a
	// caller waited on, so closure is guaranteed but not yet observable; block
	// rather than snapshot.
	select {
	case <-changes:
	case <-time.After(10 * time.Second):
		t.Fatalf("Changes() channel remained open after %s", description)
	}
}

func assertWorkerChangeOpen(t *testing.T, changes <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-changes:
		t.Fatalf("Changes() channel closed after %s", description)
	default:
	}
}

func TestWorkerSyncLifecycleAndDrain(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var blockDecode atomic.Bool
	decoder := i01DecoderFunc(func(
		_ context.Context,
		record bridge.RawIngressRecord,
	) ([]bridge.Event, error) {
		if blockDecode.Load() {
			close(started)
			<-release
		}
		return i01OutgoingMessageEvents("sync-"+record.DedupeKey, "body-"+record.DedupeKey, ""), nil
	})
	harness := i01NewHarness(t, decoder, nil)

	// Before Run starts, Sync fails immediately even without a deadline.
	if err := harness.worker.Sync(context.Background()); err == nil {
		t.Fatal("Sync() before Run = nil, want not-running error")
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- harness.worker.Run(runCtx) }()

	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	var stopOnce sync.Once
	stopWorker := func() {
		stopOnce.Do(func() {
			cancelRun()
			closeRelease()
			select {
			case err := <-runDone:
				if err != nil {
					t.Errorf("Worker.Run(): %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("Worker.Run() did not stop")
			}
		})
	}
	t.Cleanup(stopWorker)

	for !harness.worker.Running() {
		select {
		case err := <-runDone:
			t.Fatalf("Worker.Run() exited before starting: %v", err)
		default:
			runtime.Gosched()
		}
	}

	// Normal drain and deduplicated replay complete before Sync returns nil.
	rec := i01IngressRecord("sync:first", []byte("first"))
	i01MustAppend(t, harness.sink, rec)
	i01MustAppend(t, harness.sink, rec) // replay
	syncCtx, cancelSync := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSync()
	if err := harness.worker.Sync(syncCtx); err != nil {
		t.Fatalf("Sync() after append+replay: %v", err)
	}
	i01AssertNoPending(t, harness.messages)
	msg, err := i01GetMessage(harness.messages, "sync-sync:first")
	if err != nil || msg.Body != "body-sync:first" {
		t.Fatalf("GetMessageByRemote() = (%+v, %v), want projected message", msg, err)
	}

	// If Run stops mid-drain while a Sync marker is queued, Sync returns an error.
	blockDecode.Store(true)
	i01MustAppend(t, harness.sink, i01IngressRecord("sync:midstop", []byte("midstop")))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("decoder did not block")
	}
	syncErr := make(chan error, 1)
	go func() { syncErr <- harness.worker.Sync(context.Background()) }()
	for len(harness.worker.work) == 0 && harness.worker.Running() {
		runtime.Gosched()
	}
	stopWorker()
	select {
	case err := <-syncErr:
		if err == nil {
			t.Fatal("Sync() after Run cancellation = nil, want error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Sync() blocked after Run cancellation")
	}

	// After Run exits, Sync fails immediately again.
	if err := harness.worker.Sync(context.Background()); err == nil {
		t.Fatal("Sync() after Run stopped = nil, want not-running error")
	}

	// If both req.done and stop are ready concurrently, awaitSync must still
	// return the completed drain outcome instead of "worker stopped".
	closedStop := make(chan struct{})
	close(closedStop)
	for i := 0; i < 100; i++ {
		req := &syncRequest{done: make(chan error, 1)}
		req.done <- nil
		if err := awaitSync(context.Background(), closedStop, req); err != nil {
			t.Fatalf("awaitSync(closedStop, nil outcome) iteration %d = %v, want nil", i, err)
		}
	}
}
