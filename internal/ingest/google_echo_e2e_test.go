package ingest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

const (
	googleEchoAccountID            = "google-primary"
	googleEchoConversationID       = "google-echo-conversation"
	googleEchoRemoteConversationID = "google-remote-conversation"
)

var googleEchoNow = time.Date(2026, time.July, 17, 16, 0, 0, 0, time.UTC)

func TestGoogleEchoEndToEndOrderAEnrichesPlaceholder(t *testing.T) {
	harness := newGoogleEchoHarness(t, nil)
	submission, requestID := harness.enqueueAndConfirm(t, "order-a", "hello from v2")

	const permanentID = "google-permanent-order-a"
	harness.appendMessage(t, googleEchoMessage(
		permanentID,
		requestID,
		"hello from v2",
		true,
		googleEchoNow.Add(time.Minute),
	))
	harness.waitFor(t, "Order-A echo enrichment and projection", func(snapshot CounterSnapshot) bool {
		return snapshot.EchoEnriched == 1 && snapshot.Projected == 1
	})

	harness.assertSinglePermanentMessage(t, submission.LocalMessageID, requestID, permanentID)
	delivery, err := harness.service.Get(context.Background(), submission.OutboxID)
	if err != nil {
		t.Fatalf("MessageService.Get(): %v", err)
	}
	if delivery.State != messaging.OutboxConfirmed || delivery.RemoteMessageID != permanentID {
		t.Fatalf("delivery after echo = %+v, want confirmed at %q", delivery, permanentID)
	}
}

func TestGoogleEchoEndToEndOrderBEchoFirstReplayConverges(t *testing.T) {
	harness := newGoogleEchoHarness(t, nil)
	submission, requestID := harness.enqueue(t, "order-b", "echo wins the first race")

	const permanentID = "google-permanent-order-b"
	record := harness.messageRecord(t, googleEchoMessage(
		permanentID,
		requestID,
		"echo wins the first race",
		true,
		googleEchoNow.Add(2*time.Minute),
	))
	harness.appendRecord(t, record)
	harness.waitFor(t, "Order-B initial echo projection", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1 && snapshot.EchoNoop == 1
	})
	if got := harness.countV2Messages(t); got != 2 {
		t.Fatalf("messages after echo outran confirm = %d, want optimistic plus echoed rows", got)
	}

	// A Google send confirms provisionally with result_remote_id equal to its
	// transport request ID, so Confirm alone does not converge the two rows: the
	// repoint early-returns because the "real" id is still the request id.
	// Convergence is driven by re-delivery of the echo, which production
	// guarantees — Google re-delivers the same MessageID on every status
	// transition (sent -> delivered -> read), and the content hash in the dedupe
	// key lets those changed frames through. Re-delivery then takes the enrich
	// path: it deletes the projected collision, preserves the optimistic local
	// row, and the ensuing processed-inbox projection is a benign stale conflict.
	harness.confirm(t, submission.OutboxID)
	harness.appendRecord(t, record)
	harness.waitFor(t, "Order-B collision cleanup and stale replay", func(snapshot CounterSnapshot) bool {
		return snapshot.EchoEnriched == 1 && snapshot.StaleReplays == 1
	})

	harness.assertSinglePermanentMessage(t, submission.LocalMessageID, requestID, permanentID)
	if snapshot := harness.counters.Snapshot(googleEchoAccountID); snapshot.Deduped != 1 {
		t.Fatalf("Order-B counters = %+v, want one deduplicated frame replay", snapshot)
	}
}

func TestGoogleEchoUnknownTmpIDsAreSuccessfulNoops(t *testing.T) {
	tests := []struct {
		name  string
		tmpID string
		body  string
	}{
		{name: "phone-originated", tmpID: "phone-originated-request", body: "sent from the phone"},
		{name: "media-caption-second-payload", tmpID: "reqid:caption", body: "photo caption"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			harness := newGoogleEchoHarness(t, nil)
			remoteID := "google-" + test.name
			harness.appendMessage(t, googleEchoMessage(
				remoteID,
				test.tmpID,
				test.body,
				true,
				googleEchoNow.Add(3*time.Minute),
			))
			harness.waitFor(t, "unknown TmpID projection", func(snapshot CounterSnapshot) bool {
				return snapshot.EchoNotFound == 1 && snapshot.Projected == 1
			})

			message, err := harness.messages.GetMessageByRemote(
				context.Background(),
				googleEchoAccountID,
				googleEchoConversationID,
				remoteID,
			)
			if err != nil {
				t.Fatalf("GetMessageByRemote(): %v", err)
			}
			if message.Body != test.body || message.Direction != sqlite.MessageDirectionOutgoing {
				t.Fatalf("projected message = %+v", message)
			}
			if got := harness.countV2Messages(t); got != 1 {
				t.Fatalf("messages = %d, want one normally projected message", got)
			}
		})
	}
}

func TestGoogleEmbeddedReactionSnapshotsReconcileAbsenceAndStaleReplay(t *testing.T) {
	const (
		remoteMessageID  = "google-reaction-target"
		alice            = "+15550000001"
		bob              = "+15550000002"
		localParticipant = "+15550000003"
	)
	harness := newGoogleEchoHarness(t, nil)
	withReactions := func(
		occurredAt time.Time,
		reactions ...*gmproto.ReactionEntry,
	) *gmproto.Message {
		message := googleEchoMessage(
			remoteMessageID,
			"",
			"Google reaction target",
			false,
			occurredAt,
		)
		message.Reactions = reactions
		return message
	}
	fullSnapshot := func(occurredAt time.Time) *gmproto.Message {
		return withReactions(
			occurredAt,
			&gmproto.ReactionEntry{
				Data:           &gmproto.ReactionData{Unicode: "👍"},
				ParticipantIDs: []string{alice, bob},
			},
			&gmproto.ReactionEntry{
				Data:           &gmproto.ReactionData{Unicode: "❤️"},
				ParticipantIDs: []string{localParticipant},
			},
		)
	}

	harness.appendMessage(t, fullSnapshot(googleEchoNow))
	harness.waitFor(t, "initial Google reaction snapshot", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1 && snapshot.ReactionsApplied == 3
	})
	target, err := harness.messages.GetMessageByRemote(
		context.Background(),
		googleEchoAccountID,
		googleEchoConversationID,
		remoteMessageID,
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(Google reaction target): %v", err)
	}
	rows := activeReactionRows(t, harness.reactions, target.MessageID)
	if len(rows) != 3 {
		t.Fatalf("initial Google reaction rows = %+v, want three", rows)
	}
	assertReactionByCanonical(t, rows, map[string]string{
		alice: "👍", bob: "👍", localParticipant: "❤️",
	})
	if got := countSQLiteRows(t, harness.storePath, `
		SELECT COUNT(*)
		FROM reactions
		WHERE message_id = ?
		  AND reactor_key = 'self'
	`, target.MessageID); got != 0 {
		t.Fatalf("Google self-key reaction rows = %d, want participant identity key", got)
	}

	// Google identifies the local reactor by participant number, not "self";
	// a re-delivery must still converge to one row for that participant.
	harness.clock.Set(googleEchoNow.Add(time.Minute))
	harness.appendMessage(t, fullSnapshot(googleEchoNow.Add(time.Minute)))
	harness.waitFor(t, "idempotent Google own-reaction re-delivery", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 2 && snapshot.ReactionsApplied == 3 && snapshot.ReactionsRemoved == 0
	})
	rows = activeReactionRows(t, harness.reactions, target.MessageID)
	assertReactionByCanonical(t, rows, map[string]string{
		alice: "👍", bob: "👍", localParticipant: "❤️",
	})

	harness.clock.Set(googleEchoNow.Add(2 * time.Minute))
	harness.appendMessage(t, withReactions(
		googleEchoNow.Add(2*time.Minute),
		&gmproto.ReactionEntry{
			Data:           &gmproto.ReactionData{Unicode: "👍"},
			ParticipantIDs: []string{alice},
		},
	))
	harness.waitFor(t, "Google reaction removal by absence", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 3 && snapshot.ReactionsApplied == 3 && snapshot.ReactionsRemoved == 2
	})
	assertSingleActiveReaction(t, harness.reactions, target.MessageID, "👍", alice, false)
	if got := countSQLiteRows(t, harness.storePath, `
		SELECT COUNT(*)
		FROM reactions
		WHERE message_id = ? AND state = 'removed'
	`, target.MessageID); got != 2 {
		t.Fatalf("Google reaction tombstones = %d, want two removals by absence", got)
	}

	harness.clock.Set(googleEchoNow.Add(3 * time.Minute))
	harness.appendMessage(t, withReactions(
		googleEchoNow.Add(3*time.Minute),
		&gmproto.ReactionEntry{
			Data:           &gmproto.ReactionData{Unicode: "😂"},
			ParticipantIDs: []string{alice},
		},
	))
	harness.waitFor(t, "Google reaction emoji switch", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 4 && snapshot.ReactionsApplied == 4 && snapshot.ReactionsRemoved == 2
	})
	assertSingleActiveReaction(t, harness.reactions, target.MessageID, "😂", alice, false)

	// The inbox stores receipt order from the injected clock. A later-drained
	// frame with an older receipt sequence must not overwrite the current set.
	harness.clock.Set(googleEchoNow.Add(150 * time.Second))
	harness.appendMessage(t, withReactions(
		googleEchoNow.Add(3*time.Minute),
		&gmproto.ReactionEntry{
			Data:           &gmproto.ReactionData{Unicode: "😂"},
			ParticipantIDs: []string{bob},
		},
	))
	harness.waitFor(t, "stale Google reaction snapshot processing", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 5
	})
	assertSingleActiveReaction(t, harness.reactions, target.MessageID, "😂", alice, false)
	if snapshot := harness.counters.Snapshot(googleEchoAccountID); snapshot.ReactionsApplied != 4 || snapshot.ReactionsRemoved != 2 || snapshot.Quarantined != 0 {
		t.Fatalf("Google stale snapshot counters = %+v", snapshot)
	}
}

func TestGoogleTapbackReactionIsCountedOrphanNotQuarantined(t *testing.T) {
	harness := newGoogleEchoHarness(t, nil)
	message := googleEchoMessage(
		"google-tapback-message",
		"",
		`Liked "a quoted message"`,
		false,
		googleEchoNow,
	)
	harness.appendMessage(t, message)
	harness.waitFor(t, "Google tapback orphan", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1 && snapshot.ReactionsOrphaned == 1
	})
	snapshot := harness.counters.Snapshot(googleEchoAccountID)
	if snapshot.TapbackMessages != 1 || snapshot.Quarantined != 0 ||
		snapshot.ReactionsApplied != 0 || snapshot.ReactionsRemoved != 0 {
		t.Fatalf("Google tapback counters = %+v", snapshot)
	}
	i01AssertNoPending(t, harness.messages)
}

func TestGoogleReactionSnapshotBindsToRepointedOutgoingMessage(t *testing.T) {
	harness := newGoogleEchoHarness(t, nil)
	submission, requestID := harness.enqueueAndConfirm(
		t,
		"reaction-repoint",
		"outgoing Google reaction target",
	)
	message := googleEchoMessage(
		"google-reaction-repointed",
		requestID,
		"outgoing Google reaction target",
		true,
		googleEchoNow.Add(time.Minute),
	)
	message.Reactions = []*gmproto.ReactionEntry{{
		Data:           &gmproto.ReactionData{Unicode: "👍"},
		ParticipantIDs: []string{"+15550000005"},
	}}
	harness.appendMessage(t, message)
	harness.waitFor(t, "Google reaction on repointed outgoing message", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1 && snapshot.ReactionsApplied == 1
	})

	target, err := harness.messages.GetMessageByRemote(
		context.Background(),
		googleEchoAccountID,
		googleEchoConversationID,
		"google-reaction-repointed",
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(repointed reaction target): %v", err)
	}
	if target.MessageID != submission.LocalMessageID {
		t.Fatalf("repointed target ID = %q, want local ID %q", target.MessageID, submission.LocalMessageID)
	}
	assertSingleActiveReaction(
		t,
		harness.reactions,
		submission.LocalMessageID,
		"👍",
		"+15550000005",
		false,
	)
	if snapshot := harness.counters.Snapshot(googleEchoAccountID); snapshot.Quarantined != 0 {
		t.Fatalf("Google reaction repoint counters = %+v", snapshot)
	}
}

func TestGoogleIngestDoesNotFeedLegacyProjector(t *testing.T) {
	harness := newGoogleEchoHarness(t, nil)
	legacy, err := db.New(filepath.Join(t.TempDir(), "legacy.sqlite3"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })

	message := googleEchoMessage(
		"google-inbound-no-feedback",
		"",
		"inbound must stay v2-only",
		false,
		googleEchoNow.Add(4*time.Minute),
	)
	message.Reactions = []*gmproto.ReactionEntry{{
		Data:           &gmproto.ReactionData{Unicode: "👍"},
		ParticipantIDs: []string{"+15550000004"},
	}}
	harness.appendMessage(t, message)
	harness.waitFor(t, "inbound projection", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1 && snapshot.ReactionsApplied == 1
	})
	if got := harness.countOutboxRows(t); got != 0 {
		t.Fatalf("outbox rows after inbound ingest = %d, want zero", got)
	}

	outbox, err := sqlite.NewOutboxRepository(harness.store, harness.clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	projector := &v2wire.Projector{
		V2Store: harness.store,
		Outbox:  outbox,
		Legacy:  legacy,
		Blobs:   harness.blobs,
		Service: harness.service,
		Logger:  zerolog.Nop(),
		Now:     harness.clock.Now,
	}
	projectorCtx, cancelProjector := context.WithCancel(context.Background())
	projectorDone := make(chan error, 1)
	go func() { projectorDone <- projector.Run(projectorCtx) }()
	// Run scans immediately. Once it remains alive, it has reached its wait
	// loop with an empty confirmed-outbox selection.
	time.Sleep(25 * time.Millisecond)
	select {
	case err := <-projectorDone:
		t.Fatalf("Projector.Run() returned before cancellation: %v", err)
	default:
	}
	cancelProjector()
	if err := <-projectorDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Projector.Run() error = %v, want context.Canceled", err)
	}
	if got, err := legacy.MessageCount(""); err != nil {
		t.Fatalf("legacy MessageCount(): %v", err)
	} else if got != 0 {
		t.Fatalf("legacy messages after v2 inbound projection = %d, want zero", got)
	}
}

func TestGoogleFrameDedupeAndContentHash(t *testing.T) {
	harness := newGoogleEchoHarness(t, nil)
	first := harness.messageRecord(t, googleEchoMessage(
		"google-content-hash",
		"",
		"first content",
		false,
		googleEchoNow.Add(5*time.Minute),
	))
	harness.appendRecord(t, first)
	harness.waitFor(t, "first frame", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1
	})
	harness.appendRecord(t, first)
	harness.waitFor(t, "exact replay dedupe", func(snapshot CounterSnapshot) bool {
		return snapshot.Deduped == 1
	})
	if got := harness.countInboxRows(t); got != 1 {
		t.Fatalf("inbox rows after exact replay = %d, want one", got)
	}

	changed := harness.messageRecord(t, googleEchoMessage(
		"google-content-hash",
		"",
		"changed content",
		false,
		googleEchoNow.Add(5*time.Minute),
	))
	if changed.DedupeKey == first.DedupeKey {
		t.Fatalf("changed same-ID frames share dedupe key %q", changed.DedupeKey)
	}
	harness.appendRecord(t, changed)
	harness.waitFor(t, "changed frame append", func(snapshot CounterSnapshot) bool {
		return snapshot.Appended == 2 && snapshot.Projected >= 3
	})
	if got := harness.countInboxRows(t); got != 2 {
		t.Fatalf("inbox rows after changed same-ID frame = %d, want two", got)
	}
	if got := harness.countV2Messages(t); got != 1 {
		t.Fatalf("messages after changed same-ID frame = %d, want one natural-key row", got)
	}
	message, err := harness.messages.GetMessageByRemote(
		context.Background(),
		googleEchoAccountID,
		googleEchoConversationID,
		"google-content-hash",
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(): %v", err)
	}
	if message.Body != "changed content" {
		t.Fatalf("message body = %q, want changed content", message.Body)
	}
}

func TestGoogleDecoderPanicIsQuarantinedAndWorkerContinues(t *testing.T) {
	counters := &Counters{}
	decoder := &panicOnMalformedGoogleDecoder{delegate: NewGoogleDecoder(counters)}
	harness := newGoogleEchoHarness(t, decoder)
	harness.appendRecord(t, bridge.RawIngressRecord{
		AccountID:    googleEchoAccountID,
		Generation:   1,
		DedupeKey:    "malformed-google-envelope",
		Codec:        GoogleCodec,
		CodecVersion: GoogleCodecVersion,
		ReceivedAt:   googleEchoNow,
		Payload:      []byte(`{"kind":"message","proto_b64":`),
	})
	harness.waitFor(t, "decoder panic quarantine", func(snapshot CounterSnapshot) bool {
		return snapshot.Quarantined == 1
	})

	harness.appendMessage(t, googleEchoMessage(
		"google-after-decoder-panic",
		"",
		"worker stayed alive",
		false,
		googleEchoNow.Add(6*time.Minute),
	))
	harness.waitFor(t, "projection after decoder panic", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1
	})
	if pending, err := harness.messages.Unprocessed(context.Background()); err != nil {
		t.Fatalf("Unprocessed(): %v", err)
	} else if len(pending) != 0 {
		t.Fatalf("unprocessed frames = %+v, want panic quarantined and valid frame processed", pending)
	}
}

type googleEchoHarness struct {
	store     *sqlite.Store
	storePath string
	messages  *sqlite.MessageRepository
	reactions *sqlite.ReactionRepository
	service   *messaging.MessageService
	sink      *Sink
	worker    *Worker
	sender    *googleEchoTextSender
	counters  *Counters
	clock     *googleEchoClock
	blobs     *blob.BlobStore
	done      chan error
	cancel    context.CancelFunc

	inspectMu sync.Mutex
	inspect   *sql.DB
}

func (h *googleEchoHarness) inspector(t *testing.T) *sql.DB {
	t.Helper()
	h.inspectMu.Lock()
	defer h.inspectMu.Unlock()
	if h.inspect == nil {
		database := openSQLiteInspector(t, h.storePath)
		database.SetMaxOpenConns(1)
		h.inspect = database
	}
	return h.inspect
}

func (h *googleEchoHarness) countRows(t *testing.T, query string, args ...any) int {
	t.Helper()
	var count int
	if err := h.inspector(t).QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return count
}

func newGoogleEchoHarness(t *testing.T, decoder bridge.Decoder) *googleEchoHarness {
	t.Helper()
	return newGoogleEchoHarnessWithObserver(t, decoder, nil)
}

// newGoogleEchoHarnessWithObserver lets a test hand the worker a different
// echo observer built from the harness's service (nil keeps the service);
// with one, the service skips its stored-echo recheck too.
func newGoogleEchoHarnessWithObserver(
	t *testing.T,
	decoder bridge.Decoder,
	wrapObserver func(*messaging.MessageService) EchoObserver,
) *googleEchoHarness {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "v2.sqlite3")
	store := openCachedV2TestStore(t, storePath)
	clock := &googleEchoClock{now: googleEchoNow}
	seedGoogleEchoStore(t, store, clock.Now())
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	sender := &googleEchoTextSender{clock: clock}
	service, err := messaging.NewMessageService(
		store,
		&googleEchoRegistry{sender: sender},
		blobs,
		clock,
		&googleEchoIDs{},
	)
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	messages, err := sqlite.NewMessageRepository(store, clock.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	reactions, err := sqlite.NewReactionRepository(store, clock.Now)
	if err != nil {
		t.Fatalf("NewReactionRepository(): %v", err)
	}
	counters := &Counters{}
	if decoder == nil {
		decoder = NewGoogleDecoder(counters)
	}
	var echoObserver EchoObserver = service
	if wrapObserver != nil {
		echoObserver = wrapObserver(service)
		// Every wrapped observer here stands for a build before content
		// correlation, which also never paired a media send with the echo
		// stored while it was dispatching.
		service.SetStoredEchoRecheck(false)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:        store,
		Messages:     messages,
		Reactions:    reactions,
		EchoObserver: echoObserver,
		Counters:     counters,
		Logger:       zerolog.Nop(),
		Now:          clock.Now,
		Decoders: []DecoderRegistration{{
			Codec:    GoogleCodec,
			Platform: bridge.PlatformGoogle,
			Decoder:  decoder,
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker(): %v", err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
		IDs:      &googleEchoIDs{prefix: "inbox"},
	})
	if err != nil {
		t.Fatalf("NewSink(): %v", err)
	}
	workerCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(workerCtx) }()

	harness := &googleEchoHarness{
		store:     store,
		storePath: storePath,
		messages:  messages,
		reactions: reactions,
		service:   service,
		sink:      sink,
		worker:    worker,
		sender:    sender,
		counters:  counters,
		clock:     clock,
		blobs:     blobs,
		done:      done,
		cancel:    cancel,
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Worker.Run() cleanup error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("Worker.Run() did not stop")
		}
		harness.inspectMu.Lock()
		if harness.inspect != nil {
			_ = harness.inspect.Close()
			harness.inspect = nil
		}
		harness.inspectMu.Unlock()
		if err := store.Close(); err != nil {
			t.Errorf("Store.Close(): %v", err)
		}
	})
	return harness
}

func seedGoogleEchoStore(t *testing.T, store *sqlite.Store, now time.Time) {
	t.Helper()
	nowMS := now.UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   googleEchoAccountID,
		BridgeKey:   "google_messages",
		DisplayName: "Google Messages",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       googleEchoConversationID,
		AccountID:            googleEchoAccountID,
		RemoteConversationID: googleEchoRemoteConversationID,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Echo test",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         `{}`,
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
}

func (h *googleEchoHarness) enqueue(t *testing.T, key, body string) (messaging.Submission, string) {
	t.Helper()
	submission, err := h.service.SendText(context.Background(), messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      googleEchoAccountID,
			ConversationID: googleEchoConversationID,
			IdempotencyKey: "google-echo-" + key,
		},
		Body: body,
	})
	if err != nil {
		t.Fatalf("MessageService.SendText(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(h.store, h.clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	item, err := outbox.FindByID(context.Background(), submission.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(): %v", err)
	}
	return submission, item.TransportRequestID
}

func (h *googleEchoHarness) enqueueAndConfirm(
	t *testing.T,
	key string,
	body string,
) (messaging.Submission, string) {
	t.Helper()
	submission, requestID := h.enqueue(t, key, body)
	h.confirm(t, submission.OutboxID)
	return submission, requestID
}

func (h *googleEchoHarness) confirm(t *testing.T, outboxID string) {
	t.Helper()
	processed, err := h.service.DispatchDue(context.Background(), 1)
	if err != nil || processed != 1 {
		t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
	}
	delivery, err := h.service.Get(context.Background(), outboxID)
	if err != nil {
		t.Fatalf("MessageService.Get(): %v", err)
	}
	if delivery.State != messaging.OutboxConfirmed || delivery.RemoteMessageID == "" {
		t.Fatalf("provisional delivery = %+v, want confirmed with request ID", delivery)
	}
}

func (h *googleEchoHarness) appendMessage(t *testing.T, message *gmproto.Message) {
	t.Helper()
	h.appendRecord(t, h.messageRecord(t, message))
}

func (h *googleEchoHarness) appendRecord(t *testing.T, record bridge.RawIngressRecord) {
	t.Helper()
	if err := h.sink.AppendIngress(context.Background(), record); err != nil {
		t.Fatalf("AppendIngress(): %v", err)
	}
}

func (h *googleEchoHarness) messageRecord(
	t *testing.T,
	message *gmproto.Message,
) bridge.RawIngressRecord {
	t.Helper()
	protoBytes, err := proto.Marshal(message)
	if err != nil {
		t.Fatalf("proto.Marshal(): %v", err)
	}
	payload, err := json.Marshal(struct {
		Kind     string `json:"kind"`
		ProtoB64 []byte `json:"proto_b64"`
		IsOld    bool   `json:"is_old"`
	}{
		Kind:     "message",
		ProtoB64: protoBytes,
	})
	if err != nil {
		t.Fatalf("json.Marshal(): %v", err)
	}
	hash := sha256.Sum256(protoBytes)
	return bridge.RawIngressRecord{
		AccountID:    googleEchoAccountID,
		Generation:   1,
		DedupeKey:    "msg:" + message.GetMessageID() + ":" + hex.EncodeToString(hash[:])[:8],
		Codec:        GoogleCodec,
		CodecVersion: GoogleCodecVersion,
		ReceivedAt:   h.clock.Now(),
		Payload:      payload,
	}
}

func googleEchoMessage(
	remoteID string,
	tmpID string,
	body string,
	fromMe bool,
	occurredAt time.Time,
) *gmproto.Message {
	participant := &gmproto.Participant{
		IsMe:     fromMe,
		FullName: "Echo Sender",
		ID:       &gmproto.SmallInfo{Number: "+15551234567"},
	}
	status := gmproto.MessageStatusType_INCOMING_COMPLETE
	if fromMe {
		status = gmproto.MessageStatusType_OUTGOING_COMPLETE
	}
	return &gmproto.Message{
		MessageID:         remoteID,
		ConversationID:    googleEchoRemoteConversationID,
		TmpID:             tmpID,
		Timestamp:         occurredAt.UnixMilli() * 1000,
		SenderParticipant: participant,
		MessageStatus:     &gmproto.MessageStatus{Status: status},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: body},
			},
		}},
	}
}

func (h *googleEchoHarness) waitFor(
	t *testing.T,
	description string,
	condition func(CounterSnapshot) bool,
) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snapshot := h.counters.Snapshot(googleEchoAccountID)
		if condition(snapshot) {
			return
		}
		select {
		case err := <-h.done:
			t.Fatalf("Worker.Run() stopped while waiting for %s: %v", description, err)
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; counters=%+v", description, h.counters.Snapshot(googleEchoAccountID))
}

func (h *googleEchoHarness) assertSinglePermanentMessage(
	t *testing.T,
	wantLocalID string,
	placeholderID string,
	permanentID string,
) {
	t.Helper()
	message, err := h.messages.GetMessageByRemote(
		context.Background(),
		googleEchoAccountID,
		googleEchoConversationID,
		permanentID,
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(permanent): %v", err)
	}
	if message.MessageID != wantLocalID || message.RemoteMessageID != permanentID {
		t.Fatalf("permanent message = %+v, want local %q remote %q", message, wantLocalID, permanentID)
	}
	if _, err := h.messages.GetMessageByRemote(
		context.Background(),
		googleEchoAccountID,
		googleEchoConversationID,
		placeholderID,
	); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("GetMessageByRemote(placeholder) error = %v, want ErrNotFound", err)
	}
	if got := h.countV2Messages(t); got != 1 {
		t.Fatalf("messages after convergence = %d, want exactly one", got)
	}
}

func (h *googleEchoHarness) countV2Messages(t *testing.T) int {
	t.Helper()
	return h.countRows(t,
		"SELECT COUNT(*) FROM messages WHERE account_id = ? AND conversation_id = ?",
		googleEchoAccountID,
		googleEchoConversationID,
	)
}

func (h *googleEchoHarness) countInboxRows(t *testing.T) int {
	t.Helper()
	return h.countRows(t,
		"SELECT COUNT(*) FROM inbox WHERE account_id = ?",
		googleEchoAccountID,
	)
}

func (h *googleEchoHarness) countOutboxRows(t *testing.T) int {
	t.Helper()
	return h.countRows(t,
		"SELECT COUNT(*) FROM outbox WHERE account_id = ?",
		googleEchoAccountID,
	)
}

func countSQLiteRows(t *testing.T, path, query string, args ...any) int {
	t.Helper()
	inspection := openSQLiteInspector(t, path)
	defer inspection.Close()
	var count int
	if err := inspection.QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return count
}

type googleEchoTextSender struct {
	clock *googleEchoClock
	// uncertain makes sends end with an unknown outcome, as a timed-out
	// transport call does.
	uncertain bool
	// captions lists the caption of each image sent.
	captions []string
	// mediaErr, when set, is what an image send returns once its image is
	// out, as the Google adapter does when the caption that follows fails.
	mediaErr error
	// mediaSent, when set, is told once an image is out, and the send then
	// waits for releaseMedia, as a caption still being sent holds it. The
	// test's goroutine does the rest (echoes, the clock) meanwhile.
	mediaSent    chan<- struct{}
	releaseMedia <-chan struct{}
}

func (s *googleEchoTextSender) SendText(
	_ context.Context,
	request bridge.TextRequest,
) (bridge.SendResult, error) {
	if s.uncertain {
		return bridge.SendResult{}, bridge.OpError{
			Class:     bridge.FailureTransient,
			Operation: "send_text",
			Dispatch:  bridge.DispatchUncertain,
			Cause:     errors.New("transport call timed out"),
		}
	}
	return bridge.SendResult{
		RemoteMessageID: request.RequestID,
		AcceptedAt:      s.clock.Now(),
		EchoExpected:    true,
	}, nil
}

// SendMedia accepts an image send, reading its bytes, records its caption
// and reports the image out (MediaSent), as the Google adapter does before
// it sends the caption. It then waits for releaseMedia, if mediaSent is set,
// and returns mediaErr, if set.
func (s *googleEchoTextSender) SendMedia(
	_ context.Context,
	request bridge.MediaRequest,
) (bridge.SendResult, error) {
	if _, err := io.Copy(io.Discard, request.Reader); err != nil {
		return bridge.SendResult{}, err
	}
	s.captions = append(s.captions, request.Caption)
	if request.MediaSent != nil {
		request.MediaSent()
	}
	if s.mediaSent != nil {
		s.mediaSent <- struct{}{}
		<-s.releaseMedia
	}
	if s.mediaErr != nil {
		return bridge.SendResult{}, s.mediaErr
	}
	return bridge.SendResult{
		RemoteMessageID: request.RequestID,
		AcceptedAt:      s.clock.Now(),
		EchoExpected:    true,
	}, nil
}

type googleEchoRegistry struct {
	sender bridge.TextSender
}

func (r *googleEchoRegistry) Snapshot(accountID string) (bridge.Snapshot, bool) {
	if accountID != googleEchoAccountID {
		return bridge.Snapshot{}, false
	}
	return bridge.Snapshot{
		AccountID: googleEchoAccountID,
		Platform:  bridge.PlatformGoogle,
		State:     bridge.StateOnline,
	}, true
}

func (r *googleEchoRegistry) Acquire(
	ctx context.Context,
	accountID string,
	capability bridge.Capability,
) (*bridge.DispatchLease, error) {
	if ctx == nil {
		return nil, errors.New("nil acquire context")
	}
	if accountID != googleEchoAccountID {
		return nil, bridge.ErrAccountNotRegistered
	}
	media, sendsMedia := r.sender.(bridge.MediaSender)
	switch {
	case capability == bridge.CapabilityTextSend && r.sender != nil:
		return &bridge.DispatchLease{
			AccountID: googleEchoAccountID,
			Platform:  bridge.PlatformGoogle,
			Ctx:       ctx,
			Text:      r.sender,
		}, nil
	case capability == bridge.CapabilityMediaSend && sendsMedia:
		return &bridge.DispatchLease{
			AccountID: googleEchoAccountID,
			Platform:  bridge.PlatformGoogle,
			Ctx:       ctx,
			Media:     media,
		}, nil
	default:
		return nil, bridge.ErrCapabilityUnavailable
	}
}

func (r *googleEchoRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	_, sendsMedia := r.sender.(bridge.MediaSender)
	return bridge.CapabilitySet{
		TextSend:  accountID == googleEchoAccountID && r.sender != nil,
		MediaSend: accountID == googleEchoAccountID && sendsMedia,
	}
}

type googleEchoClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *googleEchoClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *googleEchoClock) Set(now time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

func (c *googleEchoClock) NewTimer(delay time.Duration) messaging.Timer {
	return googleEchoTimer{Timer: time.NewTimer(delay)}
}

type googleEchoTimer struct{ *time.Timer }

func (t googleEchoTimer) C() <-chan time.Time { return t.Timer.C }

type googleEchoIDs struct {
	mu     sync.Mutex
	prefix string
	next   int
}

func (s *googleEchoIDs) NewID() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	prefix := s.prefix
	if prefix == "" {
		prefix = "echo"
	}
	return fmt.Sprintf("%s-%03d", prefix, s.next), nil
}

type panicOnMalformedGoogleDecoder struct {
	delegate bridge.Decoder
}

func (d *panicOnMalformedGoogleDecoder) Decode(
	ctx context.Context,
	record bridge.RawIngressRecord,
) ([]bridge.Event, error) {
	if !json.Valid(record.Payload) {
		panic("malformed Google envelope")
	}
	return d.delegate.Decode(ctx, record)
}

// A group RCS message can arrive with a sender that has only a display name —
// the number lives in the conversation roster, not the message. The v2 ingest
// path must project it with a null sender rather than quarantining real content
// on an unresolvable identity (the legacy store tolerates an empty sender).
func TestGoogleIngestNumberlessSenderProjectsWithNullSender(t *testing.T) {
	harness := newGoogleEchoHarness(t, nil)

	const remoteID = "google-numberless-sender"
	message := &gmproto.Message{
		MessageID:      remoteID,
		ConversationID: googleEchoRemoteConversationID,
		Timestamp:      googleEchoNow.Add(time.Minute).UnixMilli() * 1000,
		SenderParticipant: &gmproto.Participant{
			IsMe:     false,
			FullName: "Roster Only",
			// No ID/Number: the identifying number is not on the message.
		},
		MessageStatus: &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "group message from a roster-only sender"},
			},
		}},
	}
	harness.appendRecord(t, harness.messageRecord(t, message))
	harness.waitFor(t, "numberless sender projection", func(snapshot CounterSnapshot) bool {
		return snapshot.Projected == 1
	})

	if snapshot := harness.counters.Snapshot(googleEchoAccountID); snapshot.Quarantined != 0 {
		t.Fatalf("numberless sender quarantined the message: counters=%+v", snapshot)
	}
	stored, err := harness.messages.GetMessageByRemote(
		context.Background(),
		googleEchoAccountID,
		googleEchoConversationID,
		remoteID,
	)
	if err != nil {
		t.Fatalf("GetMessageByRemote(numberless): %v", err)
	}
	if stored.Body != "group message from a roster-only sender" {
		t.Fatalf("projected body = %q, want the roster-only message", stored.Body)
	}
	if stored.SenderIdentityID != nil {
		t.Fatalf("sender_identity_id = %v, want NULL for an unresolvable sender", *stored.SenderIdentityID)
	}
	nullSenderRows := harness.countRows(t,
		"SELECT COUNT(*) FROM messages WHERE account_id = ? AND remote_message_id = ? AND sender_identity_id IS NULL",
		googleEchoAccountID, remoteID)
	if nullSenderRows != 1 {
		t.Fatalf("null-sender rows = %d, want 1", nullSenderRows)
	}
}
