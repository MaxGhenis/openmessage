package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
	"github.com/rs/zerolog"
)

// EchoObserver is the transport-neutral echo reconciliation seam implemented
// by messaging.MessageService.
type EchoObserver interface {
	ObserveTransportEcho(context.Context, messaging.TransportEcho) (messaging.EchoOutcome, error)
}

// UncorrelatedEchoObserver is an optional EchoObserver capability: it
// correlates an outgoing Google echo that carries no TmpID to its send by
// content. Observers without it leave such echoes uncorrelated.
type UncorrelatedEchoObserver interface {
	ObserveUncorrelatedEcho(context.Context, messaging.UncorrelatedEcho) (messaging.EchoOutcome, error)
}

// DecoderRegistration binds a durable codec to both its pure decoder and the
// platform needed for shared key derivation.
//
// History marks a codec whose frames were fetched on request (catch-up
// replies) rather than received live. History frames only fill gaps and never
// move a thread binding: a snapshot creates a conversation only when its
// remote ID is unbound and no existing thread already answers to its roster;
// a message is inserted only when v2 lacks it, and only into the thread its
// remote conversation ID is bound to, unless its sender contradicts that
// thread's direct peer. Reactions apply only to messages a frame inserted, and
// no existing row is updated. What history cannot place without moving a
// binding is skipped (history_skipped); the live channel owns the #176
// id-space repairs. History is supported for Google only.
type DecoderRegistration struct {
	Codec    string
	Platform bridge.Platform
	Decoder  bridge.Decoder
	History  bool
}

// WorkerConfig configures the single-goroutine projection worker.
type WorkerConfig struct {
	Store         *sqlite.Store
	Messages      *sqlite.MessageRepository
	Reactions     *sqlite.ReactionRepository
	EchoObserver  EchoObserver
	Counters      *Counters
	Logger        zerolog.Logger
	Now           func() time.Time
	QueueCapacity int
	// Decoders explicitly defines the codecs this worker can project.
	Decoders []DecoderRegistration
}

// errHistoryUnplaceable marks a history snapshot or message that v2 could only
// place by moving an existing thread binding, which history never does.
var errHistoryUnplaceable = errors.New("history frame cannot be placed without moving a thread binding")

// errHistoryContradicted marks a history snapshot whose bound thread is a
// different thread on the phone now (a stale binding after a device ID-space
// reset): the frame must not file anything under that remote ID.
var errHistoryContradicted = errors.New("history snapshot contradicts the thread its remote ID is bound to")

type registeredDecoder struct {
	platform bridge.Platform
	decoder  bridge.Decoder
	history  bool
}

type syncRequest struct {
	done chan error
}

type workItem struct {
	inboxID string
	record  bridge.RawIngressRecord
	replay  bool
	sync    *syncRequest
}

type googleReactionSnapshot struct {
	accountID      string
	conversationID string
	messageID      string
	entries        []sqlite.ReactionSnapshotEntry
}

const defaultWorkerRetryInterval = 30 * time.Second

// Worker drains durable inbox records and applies normalized events without
// touching the legacy store.
type Worker struct {
	store     *sqlite.Store
	messages  *sqlite.MessageRepository
	reactions *sqlite.ReactionRepository
	echoes    EchoObserver
	counters  *Counters
	logger    zerolog.Logger
	now       func() time.Time
	decoders  map[string]registeredDecoder
	work      chan workItem

	runMu     sync.Mutex
	runActive bool
	runStop   chan struct{}

	changeMu sync.Mutex
	changed  chan struct{}

	signalSwitchMu            sync.Mutex
	currentSignalGen          bridge.Generation
	currentSignalInboxID      string
	currentSignalReceivedAtMS int64
	currentSignalQuoteACI     string
	signalActiveMu            sync.Mutex
	signalConnectedAccount    map[string]string
	signalStartupRecoveryIDs  map[string]bool
	signalMaxGeneration       map[string]bridge.Generation

	// retryEvery is how often Run looks for frames left unprocessed.
	retryEvery time.Duration

	// fault lets tests inject a storage failure at a named point between two
	// of a frame's commits (see faultAt). Nil outside tests.
	fault func(point string) error
}

// faultAt returns the injected failure for point, if a test set one.
func (w *Worker) faultAt(point string) error {
	if w.fault == nil {
		return nil
	}
	return w.fault(point)
}

// NewWorker validates and copies its explicitly configured decoder
// registrations. Run starts no work until explicitly invoked by the owner.
func NewWorker(config WorkerConfig) (*Worker, error) {
	if config.Store == nil {
		return nil, fmt.Errorf("create ingest worker: store is nil")
	}
	if config.Messages == nil {
		return nil, fmt.Errorf("create ingest worker: message repository is nil")
	}
	if config.Reactions == nil {
		return nil, fmt.Errorf("create ingest worker: reaction repository is nil")
	}
	if config.Counters == nil {
		config.Counters = &Counters{}
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.QueueCapacity <= 0 {
		config.QueueCapacity = defaultWorkerQueueCapacity
	}

	decoders := make(map[string]registeredDecoder, len(config.Decoders))
	for index, registration := range config.Decoders {
		codec := strings.TrimSpace(registration.Codec)
		if codec == "" {
			return nil, fmt.Errorf("create ingest worker: decoder %d codec is empty", index)
		}
		if registration.Decoder == nil {
			return nil, fmt.Errorf("create ingest worker: decoder for codec %q is nil", codec)
		}
		switch registration.Platform {
		case bridge.PlatformGoogle, bridge.PlatformWhatsApp, bridge.PlatformSignal:
		default:
			return nil, fmt.Errorf(
				"create ingest worker: decoder for codec %q has invalid platform %q",
				codec,
				registration.Platform,
			)
		}
		if _, exists := decoders[codec]; exists {
			return nil, fmt.Errorf("create ingest worker: duplicate decoder codec %q", codec)
		}
		if registration.History && registration.Platform != bridge.PlatformGoogle {
			return nil, fmt.Errorf(
				"create ingest worker: history codec %q is only supported for %q",
				codec,
				bridge.PlatformGoogle,
			)
		}
		decoders[codec] = registeredDecoder{
			platform: registration.Platform,
			decoder:  registration.Decoder,
			history:  registration.History,
		}
	}

	return &Worker{
		store:     config.Store,
		messages:  config.Messages,
		reactions: config.Reactions,
		echoes:    config.EchoObserver,
		counters:  config.Counters,
		logger:    config.Logger,
		now:       config.Now,
		decoders:  decoders,
		work:      make(chan workItem, config.QueueCapacity),
		changed:   make(chan struct{}),

		retryEvery: defaultWorkerRetryInterval,
	}, nil
}

// Counters returns the worker's shared per-account counter set.
func (w *Worker) Counters() *Counters { return w.counters }

// Run performs a startup crash-recovery drain, then consumes non-blocking sink
// notifications. Only one Run call may be active at a time.
func (w *Worker) Run(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("run ingest worker: context is nil")
	}
	w.runMu.Lock()
	if w.runActive {
		w.runMu.Unlock()
		return fmt.Errorf("run ingest worker: already running")
	}
	stop := make(chan struct{})
	w.runActive = true
	w.runStop = stop
	w.runMu.Unlock()
	defer func() {
		w.runMu.Lock()
		w.runActive = false
		w.runStop = nil
		w.runMu.Unlock()
		close(stop)
	}()

	// A frame can outlast its retries while the database is busy and stay
	// unprocessed. Only a new frame, Sync or a restart would drain it again.
	retry := time.NewTicker(w.retryEvery)
	defer retry.Stop()

	// Snapshot any unprocessed Signal inbox rows already persisted before this
	// worker started so startup recovery never lets a pre-existing stale frame
	// self-promote over an established active Signal account before the live
	// Signal adapter connects. Retry with cancellation-aware backoff until the
	// snapshot succeeds so transient DB locks never permanently stop ingestion
	// while still preserving the snapshot-before-drain invariant.
	startupBackoff := 100 * time.Millisecond
	for {
		err := w.captureStartupSignalRecoveryIDs(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		w.logger.Warn().
			Err(err).
			Dur("retry_in", startupBackoff).
			Msg("Failed to snapshot unprocessed Signal inbox at startup; retrying before draining")
		timer := time.NewTimer(startupBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if startupBackoff < 2*time.Second {
			startupBackoff *= 2
			if startupBackoff > 2*time.Second {
				startupBackoff = 2 * time.Second
			}
		}
	}
	w.drain(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-retry.C:
			w.retryDrain(ctx)
		case item := <-w.work:
			if item.sync != nil {
				err := w.drainWithError(ctx)
				if err == nil && ctx.Err() != nil {
					err = ctx.Err()
				}
				item.sync.done <- err
				if ctx.Err() != nil {
					return nil
				}
				continue
			}
			// New records are loaded from durable storage. A deduplicated replay
			// is absent from Unprocessed once processed, so re-decode the stable
			// dedupe-equivalent frame to exercise stale-replay classification.
			if item.replay {
				rec := item.record
				skipReplay := false
				if rec.Codec == SignalJSONRPCCodec && w.messages != nil {
					// Reuse the original durable inbox payload on deduplicated
					// Signal replays (including legacy env:P:T -> env:P:A:T
					// upgrades) so drifted contact/ambiguity resolution on the
					// replayed envelope cannot re-attribute an already-stored
					// reaction or message under a second key. If the durable
					// lookup fails, fail closed and skip the replay rather than
					// decoding the newly captured payload.
					stored, err := w.messages.GetInboxRecord(ctx, item.inboxID)
					if err != nil {
						w.logger.Warn().
							Err(err).
							Str("account_id", rec.AccountID).
							Str("inbox_id", item.inboxID).
							Msg("Skipping Signal replay after durable inbox lookup failure")
						skipReplay = true
					} else {
						rec.Payload = stored.Payload
						rec.DedupeKey = stored.DedupeKey
						rec.Generation = bridge.Generation(stored.Generation)
						rec.Codec = stored.Codec
						rec.CodecVersion = uint32(stored.CodecVersion)
						rec.ReceivedAt = time.UnixMilli(stored.ReceivedAtMS).UTC()
					}
				}
				if !skipReplay {
					if w.handleRecord(ctx, item.inboxID, rec) {
						w.signalChange()
					}
				}
			}
			w.drain(ctx)
		}
	}
}

// retryDrain looks for frames left unprocessed, unless work is queued. Every
// queued item drains anyway, and a queued replay of an older frame must be
// handled before a drain applies a newer one, such as a later edit.
func (w *Worker) retryDrain(ctx context.Context) {
	if len(w.work) > 0 {
		return
	}
	w.drain(ctx)
}

// Running reports whether Run is currently active.
func (w *Worker) Running() bool {
	w.runMu.Lock()
	active := w.runActive
	w.runMu.Unlock()
	return active
}

// Sync waits until Run has processed all currently queued work items and
// completed an unprocessed inbox drain. It returns an error if the worker is
// not running, stops without a later Run completing the drain, or ctx ends.
func (w *Worker) Sync(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("sync ingest worker: context is nil")
	}
	w.runMu.Lock()
	if !w.runActive {
		w.runMu.Unlock()
		return fmt.Errorf("sync ingest worker: worker is not running")
	}
	stop := w.runStop
	w.runMu.Unlock()

	req := &syncRequest{done: make(chan error, 1)}
	select {
	case w.work <- workItem{sync: req}:
	case <-stop:
		return fmt.Errorf("sync ingest worker: worker stopped")
	case <-ctx.Done():
		return ctx.Err()
	}
	return awaitSync(ctx, stop, req)
}

func awaitSync(ctx context.Context, stop <-chan struct{}, req *syncRequest) error {
	select {
	case err := <-req.done:
		return syncOutcome(err)
	case <-stop:
		// If Run wrote req.done just before exiting, prefer its drain outcome
		// over reporting a spurious stop error.
		select {
		case err := <-req.done:
			return syncOutcome(err)
		default:
		}
		return fmt.Errorf("sync ingest worker: worker stopped")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func syncOutcome(err error) error {
	if err != nil {
		return fmt.Errorf("sync ingest worker: %w", err)
	}
	return nil
}

func (w *Worker) enqueue(item workItem) {
	select {
	case w.work <- item:
	default:
	}
}

func (w *Worker) signalChange() {
	w.changeMu.Lock()
	close(w.changed)
	w.changed = make(chan struct{})
	w.changeMu.Unlock()
}

func (w *Worker) changeChannel() <-chan struct{} {
	w.changeMu.Lock()
	defer w.changeMu.Unlock()
	return w.changed
}

// Changes returns the current ingest-change broadcast channel. The channel
// closes on the next change; callers must call Changes again after it closes.
func (w *Worker) Changes() <-chan struct{} {
	return w.changeChannel()
}

func (w *Worker) drain(ctx context.Context) {
	_ = w.drainWithError(ctx)
}

func (w *Worker) drainWithError(ctx context.Context) error {
	var records []sqlite.InboxRecord
	err := retryTransient(ctx, func() error {
		var err error
		records, err = w.messages.Unprocessed(ctx)
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			w.logger.Warn().Err(err).Msg("Failed to list unprocessed ingest frames")
		}
		return err
	}
	changed := false
	for _, record := range records {
		if ctx.Err() != nil {
			if changed {
				w.signalChange()
			}
			return ctx.Err()
		}
		if w.handleRecord(ctx, record.InboxID, rawIngressRecord(record)) {
			changed = true
		}
	}
	if changed {
		w.signalChange()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func rawIngressRecord(record sqlite.InboxRecord) bridge.RawIngressRecord {
	return bridge.RawIngressRecord{
		AccountID:    record.AccountID,
		Generation:   bridge.Generation(record.Generation),
		DedupeKey:    record.DedupeKey,
		Codec:        record.Codec,
		CodecVersion: uint32(record.CodecVersion),
		ReceivedAt:   time.UnixMilli(record.ReceivedAtMS),
		Payload:      record.Payload,
	}
}

func (w *Worker) handleRecord(
	ctx context.Context,
	inboxID string,
	record bridge.RawIngressRecord,
) (changed bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			changed = false
			w.markQuarantined(ctx, inboxID, record, fmt.Errorf(
				"ingest frame panic: %v\n%s",
				recovered,
				debug.Stack(),
			))
		}
	}()

	// One progress record spans every retry of this frame.
	progress := &historyFrameProgress{}
	err := retryTransient(ctx, func() error {
		var err error
		changed, err = w.processRecordAttempt(ctx, inboxID, record, progress)
		return err
	})
	if err == nil || ctx.Err() != nil {
		return changed
	}
	partialChanged := changed
	changed = false

	var stale staleReplayError
	if errors.As(err, &stale) {
		w.counters.account(record.AccountID).staleReplays.Add(1)
		w.logger.Debug().
			Err(stale.cause).
			Str("account_id", record.AccountID).
			Str("inbox_id", inboxID).
			Str("codec", record.Codec).
			Msg("Ignored stale ingest replay")
		return false
	}

	var deterministic quarantineError
	if errors.As(err, &deterministic) {
		w.markQuarantined(ctx, inboxID, record, deterministic.cause)
		return partialChanged
	}

	var exhausted transientExhaustedError
	if errors.As(err, &exhausted) || isTransientDBError(err) {
		w.logger.Warn().
			Err(err).
			Str("account_id", record.AccountID).
			Str("inbox_id", inboxID).
			Str("codec", record.Codec).
			Msg("Ingest projection exhausted transient retries; leaving frame unprocessed")
		return partialChanged
	}

	w.markQuarantined(ctx, inboxID, record, err)
	return partialChanged
}

func (w *Worker) markQuarantined(
	ctx context.Context,
	inboxID string,
	record bridge.RawIngressRecord,
	cause error,
) {
	err := retryTransient(ctx, func() error {
		return w.messages.MarkInboxProcessed(ctx, inboxID, record.AccountID)
	})
	if err != nil {
		if ctx.Err() == nil {
			w.logger.Warn().
				Err(err).
				Str("account_id", record.AccountID).
				Str("inbox_id", inboxID).
				Str("codec", record.Codec).
				Msg("Failed to mark quarantined ingest frame processed")
		}
		return
	}
	w.counters.account(record.AccountID).quarantined.Add(1)
	w.logger.Warn().
		Err(cause).
		Str("account_id", record.AccountID).
		Str("inbox_id", inboxID).
		Str("codec", record.Codec).
		Msg("Quarantined ingest frame")
}

func (w *Worker) processRecord(
	ctx context.Context,
	inboxID string,
	record bridge.RawIngressRecord,
) error {
	_, err := w.processRecordResult(ctx, inboxID, record)
	return err
}

func (w *Worker) processRecordResult(
	ctx context.Context,
	inboxID string,
	record bridge.RawIngressRecord,
) (bool, error) {
	return w.processRecordAttempt(ctx, inboxID, record, nil)
}

// historyFrameProgress remembers what earlier attempts of one history frame
// already committed. History's writes are separate commits (the thread, its
// roster, the message, its reactions, the inbox mark), and history skips
// whatever v2 already holds; without this, a retry after a transient storage
// error would find its own half-finished thread or message, skip it as
// existing, and never write the roster or reactions that follow.
type historyFrameProgress struct {
	// conversations maps a remote conversation ID this frame began creating
	// to whether its creation finished.
	conversations map[string]bool
	// messages holds the messages this frame inserted, by remote target key.
	messages map[string]sqlite.Message
}

func (p *historyFrameProgress) conversationState(remoteID string) (started, finished bool) {
	if p == nil {
		return false, false
	}
	finished, started = p.conversations[remoteID]
	return started, finished
}

func (p *historyFrameProgress) setConversation(remoteID string, finished bool) {
	if p == nil {
		return
	}
	if p.conversations == nil {
		p.conversations = make(map[string]bool)
	}
	p.conversations[remoteID] = finished
}

func (p *historyFrameProgress) insertedMessage(key string) (sqlite.Message, bool) {
	if p == nil {
		return sqlite.Message{}, false
	}
	message, ok := p.messages[key]
	return message, ok
}

func (p *historyFrameProgress) setInsertedMessage(key string, message sqlite.Message) {
	if p == nil {
		return
	}
	if p.messages == nil {
		p.messages = make(map[string]sqlite.Message)
	}
	p.messages[key] = message
}

func (w *Worker) processRecordAttempt(
	ctx context.Context,
	inboxID string,
	record bridge.RawIngressRecord,
	progress *historyFrameProgress,
) (bool, error) {
	registration, exists := w.decoders[record.Codec]
	if !exists {
		return false, quarantine(fmt.Errorf("unknown ingress codec %q", record.Codec))
	}
	events, err := decodeSafely(ctx, registration.decoder, record)
	if err != nil {
		return false, quarantine(err)
	}
	for index := range events {
		events[index].AccountID = record.AccountID
		events[index].SourceInboxID = inboxID
		if err := validateDecodedEvent(events[index]); err != nil {
			return false, quarantine(fmt.Errorf("decoded event %d: %w", index, err))
		}
	}
	w.counters.account(record.AccountID).decodedEvents.Add(uint64(len(events)))
	changed, err := w.applyEvents(ctx, registration.platform, registration.history, record, inboxID, events, progress)
	return changed, classifyApplyError(err)
}

func decodeSafely(
	ctx context.Context,
	decoder bridge.Decoder,
	record bridge.RawIngressRecord,
) (events []bridge.Event, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("decoder panic: %v\n%s", recovered, debug.Stack())
			events = nil
		}
	}()
	return decoder.Decode(ctx, record)
}

func validateDecodedEvent(event bridge.Event) error {
	payloads := 0
	if event.Conversation != nil {
		payloads++
	}
	if event.Message != nil {
		payloads++
	}
	if event.MessageMutation != nil {
		payloads++
	}
	if event.Reaction != nil {
		payloads++
	}
	if event.Receipt != nil {
		payloads++
	}
	if payloads != 1 {
		return fmt.Errorf("event has %d payloads, want exactly one", payloads)
	}
	switch event.Kind {
	case bridge.EventConversation:
		if event.Conversation == nil {
			return fmt.Errorf("conversation event has wrong payload")
		}
	case bridge.EventMessage:
		if event.Message == nil {
			return fmt.Errorf("message event has wrong payload")
		}
	case bridge.EventMessageMutation:
		if event.MessageMutation == nil {
			return fmt.Errorf("message mutation event has wrong payload")
		}
	case bridge.EventReaction:
		if event.Reaction == nil {
			return fmt.Errorf("reaction event has wrong payload")
		}
	case bridge.EventReceipt:
		if event.Receipt == nil {
			return fmt.Errorf("receipt event has wrong payload")
		}
	default:
		return fmt.Errorf("unknown event kind %q", event.Kind)
	}
	return nil
}

// SetActiveSignalAccount pins the authoritative connected Signal account for
// accountID so replaying an older account's durable ingress frame never undoes
// connection-time self-identity reconciliation.
func (w *Worker) SetActiveSignalAccount(accountID, connectedAccount string) {
	if w == nil {
		return
	}
	accountID = strings.TrimSpace(accountID)
	connectedAccount = strings.TrimSpace(connectedAccount)
	if accountID == "" {
		return
	}
	w.signalActiveMu.Lock()
	if connectedAccount == "" {
		delete(w.signalConnectedAccount, accountID)
	} else {
		if w.signalConnectedAccount == nil {
			w.signalConnectedAccount = map[string]string{}
		}
		w.signalConnectedAccount[accountID] = connectedAccount
	}
	w.signalActiveMu.Unlock()
}

func (w *Worker) captureStartupSignalRecoveryIDs(ctx context.Context) error {
	if w == nil || w.messages == nil {
		return nil
	}
	var records []sqlite.InboxRecord
	if err := retryTransient(ctx, func() error {
		var err error
		records, err = w.messages.Unprocessed(ctx)
		return err
	}); err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	w.signalActiveMu.Lock()
	if w.signalStartupRecoveryIDs == nil {
		w.signalStartupRecoveryIDs = map[string]bool{}
	}
	for _, rec := range records {
		if rec.Codec == SignalJSONRPCCodec && strings.TrimSpace(rec.InboxID) != "" {
			w.signalStartupRecoveryIDs[rec.InboxID] = true
		}
	}
	w.signalActiveMu.Unlock()
	return nil
}

func (w *Worker) isDisplacedByPinnedSignalAccount(accountID, candidateAccount string) bool {
	if w == nil || strings.TrimSpace(candidateAccount) == "" {
		return false
	}
	w.signalActiveMu.Lock()
	connected := strings.TrimSpace(w.signalConnectedAccount[accountID])
	w.signalActiveMu.Unlock()
	if connected == "" || signallive.AddressesMatch(candidateAccount, connected) {
		return false
	}
	// A verified bidirectional 1:1 cross-kind alias (e.g. signal_aci <-> e164)
	// of the pinned connected account belongs to the same account, not a
	// displaced one.
	if w.store != nil {
		connKey, connErr := v2keys.IdentityKey(accountID, "signal", connected)
		candKey, candErr := v2keys.IdentityKey(accountID, "signal", candidateAccount)
		crossKind := connErr == nil && candErr == nil &&
			((connKey.Kind == "e164" && candKey.Kind == "signal_aci") ||
				(connKey.Kind == "signal_aci" && candKey.Kind == "e164"))
		if crossKind {
			connAliases, _, cErr := w.signalSenderAliases(accountID, connected)
			candAliases, _, aErr := w.signalSenderAliases(accountID, candidateAccount)
			if cErr == nil && aErr == nil && len(connAliases) == 2 && len(candAliases) == 2 &&
				signallive.AddressesMatch(connAliases[1], candidateAccount) &&
				signallive.AddressesMatch(candAliases[1], connected) {
				return false
			}
		}
	}
	return true
}

// ReconcileActiveSignalAccount atomically serializes connection-time Signal
// self-identity and reaction-key reconciliation with live Signal frame
// ingestion so an in-flight stale frame cannot interleave between account
// switch preparation and commit.
func (w *Worker) ReconcileActiveSignalAccount(accountID, connectedAccount string) error {
	if w == nil {
		return nil
	}
	w.signalSwitchMu.Lock()
	defer w.signalSwitchMu.Unlock()
	if w.store != nil {
		if err := w.store.ReconcileActiveSignalSelf(accountID, connectedAccount); err != nil {
			return err
		}
	}
	w.SetActiveSignalAccount(accountID, connectedAccount)
	return nil
}

func (w *Worker) canReconcileSignalSelf(accountID, candidateAccount string, generation bridge.Generation) bool {
	if w == nil {
		return false
	}
	candidateAccount = strings.TrimSpace(candidateAccount)
	if candidateAccount == "" {
		return false
	}
	w.signalActiveMu.Lock()
	if generation == 0 {
		generation = w.currentSignalGen
	}
	inboxID := w.currentSignalInboxID
	receivedAtMS := w.currentSignalReceivedAtMS
	isStartupRecovery := inboxID != "" && w.signalStartupRecoveryIDs[inboxID]
	connected := strings.TrimSpace(w.signalConnectedAccount[accountID])
	prevGen := w.signalMaxGeneration[accountID]
	w.signalActiveMu.Unlock()

	if connected != "" {
		return !w.isDisplacedByPinnedSignalAccount(accountID, candidateAccount)
	}
	if generation > 0 && generation < prevGen {
		return false
	}
	if isStartupRecovery {
		if w.store != nil {
			// Pre-startup unprocessed Signal frames drained before the Signal
			// adapter connects must never demote an already-established active
			// self account or self-promote an old account over it. Conversely,
			// if the recovered frame already matches the established active
			// self account, allow it even when a newer Signal frame exists.
			selfIdents, err := w.store.ListSelfIdentities(accountID)
			if err != nil {
				return false
			}
			if len(selfIdents) > 0 {
				for _, ident := range selfIdents {
					if signallive.AddressesMatch(ident.CanonicalValue, candidateAccount) ||
						signalIdentityMetadataHasAlias(ident.MetadataJSON, candidateAccount) {
						return true
					}
				}
				return false
			}
		}
		if w.messages != nil && (generation > 0 || receivedAtMS > 0) {
			newer, err := w.messages.HasNewerProcessedSignalInbox(context.Background(), accountID, int64(generation), receivedAtMS)
			if err != nil || newer {
				return false
			}
		}
	}
	if generation > 0 {
		w.signalActiveMu.Lock()
		if w.signalMaxGeneration == nil {
			w.signalMaxGeneration = map[string]bridge.Generation{}
		}
		if generation < w.signalMaxGeneration[accountID] {
			w.signalActiveMu.Unlock()
			return false
		}
		w.signalMaxGeneration[accountID] = generation
		w.signalActiveMu.Unlock()
	}
	return true
}

func (w *Worker) applyEvents(
	ctx context.Context,
	platform bridge.Platform,
	history bool,
	record bridge.RawIngressRecord,
	inboxID string,
	events []bridge.Event,
	progress *historyFrameProgress,
) (bool, error) {
	if platform == bridge.PlatformSignal {
		w.signalSwitchMu.Lock()
		w.signalActiveMu.Lock()
		w.currentSignalGen = record.Generation
		w.currentSignalInboxID = inboxID
		if !record.ReceivedAt.IsZero() {
			w.currentSignalReceivedAtMS = record.ReceivedAt.UnixMilli()
		} else {
			w.currentSignalReceivedAtMS = 0
		}
		w.currentSignalQuoteACI = signalQuoteExplicitACIFromPayload(record.Payload)
		w.signalActiveMu.Unlock()
		defer func() {
			w.signalActiveMu.Lock()
			w.currentSignalGen = 0
			w.currentSignalInboxID = ""
			w.currentSignalReceivedAtMS = 0
			w.currentSignalQuoteACI = ""
			w.signalActiveMu.Unlock()
			w.signalSwitchMu.Unlock()
		}()
	}
	accountID := record.AccountID
	if !history && platform == bridge.PlatformSignal && len(record.Payload) > 0 {
		if capturedAccount := signalCapturedAccountFromPayload(record.Payload); capturedAccount != "" &&
			w.canReconcileSignalSelf(accountID, capturedAccount, record.Generation) {
			if err := w.reconcileActiveSignalSelf(accountID, capturedAccount); err != nil {
				return false, err
			}
		}
	}
	changed := false
	googleSnapshots := make(map[string]*googleReactionSnapshot)
	googleSnapshotOrder := make([]string, 0)
	// contradicted holds remote conversation IDs whose snapshot in this frame
	// says the bound thread is a different thread now; history files nothing
	// under them.
	contradicted := make(map[string]bool)
	for _, event := range events {
		if event.Kind != bridge.EventConversation {
			continue
		}
		if history {
			created, err := w.applyHistoryConversation(accountID, platform, *event.Conversation, progress)
			switch {
			case err == nil:
				if created {
					w.counters.account(accountID).historyConversations.Add(1)
					changed = true
				}
			case isTransientDBError(err):
				return false, err
			case errors.Is(err, errHistoryContradicted):
				contradicted[v2keys.NormalizeRemoteConversationID(string(platform), event.Conversation.RemoteConversationID)] = true
				w.counters.account(accountID).historySkipped.Add(1)
				// Debug: after a phone swap a deep backfill can hit this once
				// per fetched message of every stale thread; history_skipped
				// carries the count.
				w.logger.Debug().
					Str("account_id", accountID).
					Str("inbox_id", inboxID).
					Str("remote_conversation_id", event.Conversation.RemoteConversationID).
					Msg("ingest: history snapshot contradicts its bound thread (stale binding); left to the live channel")
			default:
				// Unplaceable, or unusable (for example a participant with no
				// valid address): skip the snapshot, never the frame. The
				// frame's message then needs a bound thread to be placed.
				w.counters.account(accountID).historySkipped.Add(1)
				w.logger.Debug().
					Err(err).
					Str("account_id", accountID).
					Str("inbox_id", inboxID).
					Str("remote_conversation_id", event.Conversation.RemoteConversationID).
					Msg("ingest: skipped history conversation snapshot")
			}
			continue
		}
		refreshed, err := w.refreshConversation(accountID, platform, *event.Conversation, true)
		if err != nil {
			return false, err
		}
		if refreshed.ConversationID != "" {
			changed = true
		}
	}

	messageCount := 0
	projected := false
	for _, event := range events {
		if event.Kind != bridge.EventMessage {
			continue
		}
		var projection sqlite.MessageProjection
		if history && contradicted[v2keys.NormalizeRemoteConversationID(string(platform), event.Message.RemoteConversationID)] {
			w.counters.account(accountID).historySkipped.Add(1)
			continue
		}
		if history {
			message, inserted, err := w.historyMessage(
				ctx,
				accountID,
				platform,
				inboxID,
				*event.Message,
				messageCount == 0,
				progress,
			)
			if err != nil {
				return false, err
			}
			if !inserted {
				continue
			}
			projection.Message = message
		} else {
			var duplicateOf *sqlite.Message
			var err error
			projection, duplicateOf, err = w.messageProjection(
				ctx,
				accountID,
				platform,
				inboxID,
				*event.Message,
				messageCount == 0,
				false,
				record.ReceivedAt,
			)
			if err != nil {
				return false, err
			}
			if duplicateOf != nil {
				// A re-delivery under a re-keyed remote ID: the message already
				// exists in its thread under the old ID. Do not project a second
				// row, but let the frame's reaction snapshot refresh the original.
				if platform == bridge.PlatformGoogle {
					key := reactionRemoteTargetKey(
						platform,
						event.Message.RemoteConversationID,
						event.Message.RemoteMessageID,
					)
					if _, exists := googleSnapshots[key]; !exists {
						googleSnapshotOrder = append(googleSnapshotOrder, key)
					}
					googleSnapshots[key] = &googleReactionSnapshot{
						accountID:      duplicateOf.AccountID,
						conversationID: duplicateOf.ConversationID,
						messageID:      duplicateOf.MessageID,
					}
				}
				continue
			}
			if platform == bridge.PlatformSignal && projection.Message.Direction == sqlite.MessageDirectionIncoming && len(record.Payload) > 0 {
				if authorACI := signalIncomingAuthorACIFromPayload(record.Payload); authorACI != "" {
					projection.Message.SignalAuthorACI = &authorACI
				}
			}
			projectOrImport := func(proj sqlite.MessageProjection) error {
				if messageCount == 0 {
					return w.messages.ProjectMessage(ctx, proj)
				}
				return w.messages.ImportMessage(ctx, proj)
			}
			if err := projectOrImport(projection); err != nil {
				if errors.Is(err, sqlite.ErrSignalAuthorConflict) &&
					platform == bridge.PlatformSignal &&
					projection.Message.Direction == sqlite.MessageDirectionIncoming &&
					projection.Message.SignalAuthorACI != nil &&
					strings.TrimSpace(*projection.Message.SignalAuthorACI) != "" {
					// Another ACI already owns this phone-keyed (conv, remote_id) slot:
					// store this message under its distinct ACI-keyed remote ID so
					// neither author's row, edit history, nor attachments collide.
					remoteConv := v2keys.NormalizeRemoteConversationID(string(platform), event.Message.RemoteConversationID)
					aciRemoteID := v2keys.SignalIncomingSourceID(
						remoteConv,
						strings.ToLower(strings.TrimSpace(*projection.Message.SignalAuthorACI)),
						projection.Message.OccurredAtMS,
					)
					if aciRemoteID != projection.Message.RemoteMessageID {
						projection.Message.RemoteMessageID = aciRemoteID
						projection.Message.MessageID = v2keys.DeriveID("message", accountID, remoteConv+"\x1f"+aciRemoteID)
						if strings.TrimSpace(event.Message.ReplyToRemoteID) == "" {
							// Never carry an inherited reply link from the
							// conflicting author's phone-keyed row onto this
							// author's distinct ACI-keyed row.
							projection.Message.ReplyToRemoteID = nil
							if existingACI, getErr := w.messages.GetMessageByRemote(ctx, accountID, projection.Message.ConversationID, aciRemoteID); getErr == nil && existingACI.ReplyToRemoteID != nil {
								if preserved := strings.TrimSpace(*existingACI.ReplyToRemoteID); preserved != "" && preserved != aciRemoteID {
									projection.Message.ReplyToRemoteID = &preserved
								}
							} else if getErr != nil && !errors.Is(getErr, sqlite.ErrNotFound) {
								return false, getErr
							}
						} else if projection.Message.ReplyToRemoteID != nil && *projection.Message.ReplyToRemoteID == aciRemoteID {
							projection.Message.ReplyToRemoteID = nil
						}
						err = projectOrImport(projection)
					}
				}
				if err != nil {
					return false, err
				}
			}
			if messageCount == 0 {
				projected = true
				w.counters.account(accountID).projected.Add(1)
			} else {
				w.counters.account(accountID).imported.Add(1)
			}
		}
		if platform == bridge.PlatformGoogle {
			// Message upserts preserve the first local primary key on a remote-key
			// conflict (including an optimistic outgoing row repointed by the echo
			// observer). Recover that effective parent before binding the embedded
			// snapshot; projection.MessageID is only the would-be derived key.
			effective, err := w.messages.GetMessageByRemote(
				ctx,
				projection.Message.AccountID,
				projection.Message.ConversationID,
				projection.Message.RemoteMessageID,
			)
			if err != nil {
				return false, err
			}
			projection.Message.MessageID = effective.MessageID
		}
		changed = true
		// Conversation rows are never re-upserted from message frames, so
		// recency advances through this targeted monotone bump instead.
		if err := w.store.BumpConversationRecency(
			projection.Message.ConversationID,
			projection.Message.OccurredAtMS,
		); err != nil {
			return false, err
		}
		if platform == bridge.PlatformGoogle {
			key := reactionRemoteTargetKey(
				platform,
				event.Message.RemoteConversationID,
				event.Message.RemoteMessageID,
			)
			if _, exists := googleSnapshots[key]; !exists {
				googleSnapshotOrder = append(googleSnapshotOrder, key)
			}
			googleSnapshots[key] = &googleReactionSnapshot{
				accountID:      projection.Message.AccountID,
				conversationID: projection.Message.ConversationID,
				messageID:      projection.Message.MessageID,
			}
		}
		messageCount++
	}

	for _, event := range events {
		if event.Kind != bridge.EventMessageMutation {
			continue
		}
		mutation := *event.MessageMutation
		if strings.TrimSpace(mutation.RemoteMessageID) == "" {
			return false, fmt.Errorf("message mutation remote ID is empty")
		}
		conversation, remoteConversationID, err := w.existingConversation(
			accountID,
			platform,
			mutation.RemoteConversationID,
		)
		conversationID := conversation.ConversationID
		if errors.Is(err, sqlite.ErrNotFound) {
			// A mutation whose conversation/message was never stored is the same
			// benign missing-target case handled by ApplyMessageMutation. Use the
			// canonical would-be PK without creating a conversation row.
			conversationID = v2keys.DeriveID("conversation", accountID, remoteConversationID)
		} else if err != nil {
			return false, err
		}
		targetRemoteID := strings.TrimSpace(mutation.RemoteMessageID)
		var updated bool
		if platform == bridge.PlatformSignal && mutation.Kind == "edit" {
			// Resolve the target row BEFORE calling ApplySignalEditMutation so
			// the mutation update, signal_message_edits insert, monotonic edit
			// guard, and inbox acknowledgment all commit in one transaction.
			var pAuthor, pExplicitACI string
			var pTargetTS, pEditAtMS int64
			if len(record.Payload) > 0 {
				pAuthor, pExplicitACI, pTargetTS, pEditAtMS = signalEditInfoFromPayload(record.Payload)
			}
			targetAuthor := strings.TrimSpace(mutation.TargetAuthor)
			targetTS := mutation.TargetTimestampMS
			if targetAuthor == "" {
				targetAuthor = pAuthor
			}
			if targetTS <= 0 {
				targetTS = pTargetTS
			}
			explicitACI := pExplicitACI
			if explicitACI == "" && targetAuthor != "" && !strings.HasPrefix(targetAuthor, "+") {
				explicitACI = targetAuthor
			}
			expectedMessageID := ""
			expectedSenderID := ""
			enforceSenderID := false
			suppressMutation := false
			if conversation.ConversationID != "" {
				// When explicitACI is present, ALWAYS resolve through
				// resolveSignalIncomingParentByACI first so unproven NULL-ACI
				// phone-hash hits and multi-row ACI ambiguities cannot slip past
				// proof and uniqueness checks.
				if explicitACI != "" && targetTS > 0 {
					incomingTarget, found, incErr := w.resolveSignalIncomingParentByACI(
						ctx,
						accountID,
						conversation.ConversationID,
						remoteConversationID,
						explicitACI,
						targetTS,
					)
					if errors.Is(incErr, sqlite.ErrAmbiguousSignalTarget) {
						suppressMutation = true
					} else if incErr != nil {
						return false, incErr
					} else if found {
						targetRemoteID = incomingTarget.RemoteMessageID
						expectedMessageID = incomingTarget.MessageID
						enforceSenderID = true
						if incomingTarget.SenderIdentityID != nil {
							expectedSenderID = strings.TrimSpace(*incomingTarget.SenderIdentityID)
						}
					} else {
						editedTarget, eFound, editErr := w.resolveSignalIncomingParentByEditTS(
							ctx,
							accountID,
							conversation.ConversationID,
							remoteConversationID,
							targetAuthor,
							explicitACI,
							targetTS,
						)
						if errors.Is(editErr, sqlite.ErrAmbiguousSignalTarget) {
							suppressMutation = true
						} else if editErr != nil {
							return false, editErr
						} else if eFound {
							targetRemoteID = editedTarget.RemoteMessageID
							expectedMessageID = editedTarget.MessageID
							enforceSenderID = true
							if editedTarget.SenderIdentityID != nil {
								expectedSenderID = strings.TrimSpace(*editedTarget.SenderIdentityID)
							}
						} else {
							suppressMutation = true
						}
					}
				} else {
					hit, getErr := w.messages.GetMessageByRemote(ctx, accountID, conversation.ConversationID, targetRemoteID)
					if getErr == nil {
						expectedMessageID = hit.MessageID
						enforceSenderID = true
						if hit.SenderIdentityID != nil {
							expectedSenderID = strings.TrimSpace(*hit.SenderIdentityID)
						}
					} else if errors.Is(getErr, sqlite.ErrNotFound) {
						if targetTS > 0 && targetAuthor != "" {
							editedTarget, eFound, editErr := w.resolveSignalIncomingParentByEditTS(
								ctx,
								accountID,
								conversation.ConversationID,
								remoteConversationID,
								targetAuthor,
								"",
								targetTS,
							)
							if errors.Is(editErr, sqlite.ErrAmbiguousSignalTarget) {
								suppressMutation = true
							} else if editErr != nil {
								return false, editErr
							} else if eFound {
								targetRemoteID = editedTarget.RemoteMessageID
								expectedMessageID = editedTarget.MessageID
								enforceSenderID = true
								if editedTarget.SenderIdentityID != nil {
									expectedSenderID = strings.TrimSpace(*editedTarget.SenderIdentityID)
								}
							}
						}
					} else {
						return false, getErr
					}
				}
			}
			editAtMS := mutation.OccurredAt.UnixMilli()
			if editAtMS <= 0 {
				editAtMS = pEditAtMS
			}
			if suppressMutation {
				// Target was rejected due to ambiguity or unproven/contradictory
				// ACI: acknowledge the inbox frame without mutating any message.
				if err := w.messages.MarkInboxProcessed(ctx, inboxID, accountID); err != nil {
					return false, err
				}
				updated = false
			} else {
				var editReplyRemoteID string
				if strings.TrimSpace(mutation.ReplyToRemoteID) != "" {
					var rErr error
					editReplyRemoteID, rErr = w.resolveSignalReplyTargetRemoteID(
						ctx,
						accountID,
						conversationID,
						remoteConversationID,
						targetRemoteID,
						mutation.ReplyToRemoteID,
						mutation.ReplyToAuthor,
						mutation.ReplyToTimestampMS,
					)
					if rErr != nil {
						return false, rErr
					}
				}
				updated, err = w.messages.ApplySignalEditMutationWithReply(
					ctx,
					accountID,
					conversationID,
					targetRemoteID,
					sqlite.MessageDirectionIncoming,
					expectedMessageID,
					expectedSenderID,
					enforceSenderID,
					explicitACI,
					mutation.Body,
					editReplyRemoteID,
					inboxID,
					editAtMS,
				)
				if err != nil {
					return false, err
				}
			}
		} else {
			updated, err = w.messages.ApplyMessageMutation(
				ctx,
				accountID,
				conversationID,
				targetRemoteID,
				mutation.Kind,
				mutation.Body,
				inboxID,
			)
			if err != nil {
				return false, err
			}
		}
		if updated {
			w.counters.account(accountID).mutations.Add(1)
			changed = true
		} else {
			w.logger.Debug().
				Str("account_id", accountID).
				Str("inbox_id", inboxID).
				Str("remote_message_id", mutation.RemoteMessageID).
				Msg("Ignored mutation for missing message")
		}
	}

	// Synced outgoing edits (sentMessage.editMessage) from linked devices
	// emit no bridge.Event from SignalDecoder, but must still record their
	// edit timestamps and update the owned outgoing row monotonically so
	// subsequent quotes to the outgoing edit timestamp resolve in v2.
	if !history && platform == bridge.PlatformSignal && len(events) == 0 && len(record.Payload) > 0 {
		if seConv, seAccount, seTargetTS, seEditAtMS, seBody, seReplyRemote, seReplyAuthor, seReplyTS, ok := signalSentEditInfoFromPayload(record.Payload); ok {
			conversation, remoteConversationID, cErr := w.existingConversation(accountID, platform, seConv)
			if cErr != nil && !errors.Is(cErr, sqlite.ErrNotFound) {
				return false, cErr
			}
			if cErr == nil && conversation.ConversationID != "" {
				tsStr := strconv.FormatInt(seTargetTS, 10)
				target, found, tErr := w.resolveSignalOutgoingReactionTarget(
					ctx,
					accountID,
					conversation.ConversationID,
					remoteConversationID,
					seTargetTS,
					tsStr,
					seAccount,
					false,
				)
				if errors.Is(tErr, sqlite.ErrAmbiguousSignalTarget) {
					// Multiple owned outgoing composite fallbacks exist: fail
					// closed without retrying edit-time resolution.
					found = false
					tErr = nil
				} else if tErr != nil {
					return false, tErr
				} else if !found {
					target, found, tErr = w.resolveSignalEditedOutgoingTarget(
						ctx,
						accountID,
						conversation.ConversationID,
						remoteConversationID,
						seTargetTS,
						seAccount,
						false,
					)
					if errors.Is(tErr, sqlite.ErrAmbiguousSignalTarget) {
						found = false
						tErr = nil
					}
					if tErr != nil {
						return false, tErr
					}
				}
				if found && target.Direction == sqlite.MessageDirectionOutgoing {
					expectedOutSender := ""
					if target.SenderIdentityID != nil {
						expectedOutSender = strings.TrimSpace(*target.SenderIdentityID)
					}
					var editReplyRemoteID string
					if strings.TrimSpace(seReplyRemote) != "" {
						var rErr error
						editReplyRemoteID, rErr = w.resolveSignalReplyTargetRemoteID(
							ctx,
							accountID,
							conversation.ConversationID,
							remoteConversationID,
							target.RemoteMessageID,
							seReplyRemote,
							seReplyAuthor,
							seReplyTS,
						)
						if rErr != nil {
							return false, rErr
						}
					}
					updated, uErr := w.messages.ApplySignalEditMutationWithReply(
						ctx,
						accountID,
						conversation.ConversationID,
						target.RemoteMessageID,
						sqlite.MessageDirectionOutgoing,
						target.MessageID,
						expectedOutSender,
						true,
						seAccount,
						seBody,
						editReplyRemoteID,
						inboxID,
						seEditAtMS,
					)
					if uErr != nil {
						return false, uErr
					}
					if updated {
						w.counters.account(accountID).mutations.Add(1)
						changed = true
					}
				}
			}
		}
	}

	if platform == bridge.PlatformGoogle {
		for _, event := range events {
			if event.Kind != bridge.EventReaction {
				continue
			}
			reaction := *event.Reaction
			key := reactionRemoteTargetKey(
				platform,
				reaction.RemoteConversationID,
				reaction.TargetRemoteMessageID,
			)
			snapshot, exists := googleSnapshots[key]
			if strings.TrimSpace(reaction.TargetRemoteMessageID) == "" || !exists {
				if history {
					// The target was skipped because v2 already had it (or the
					// reaction is a tapback with no resolvable target); either
					// way history has nothing to apply and nothing is lost.
					continue
				}
				w.countOrphanReaction(accountID, inboxID, reaction)
				continue
			}
			entry, ok, err := w.prepareReactionSnapshotEntryFor(accountID, platform, reaction, history)
			if err != nil {
				return changed, err
			}
			if !ok {
				continue
			}
			snapshot.entries = append(snapshot.entries, entry)
		}

		sourceSeqMS := record.ReceivedAt.UnixMilli()
		if sourceSeqMS <= 0 {
			return changed, fmt.Errorf("reaction snapshot source sequence is not positive")
		}
		for _, key := range googleSnapshotOrder {
			snapshot := googleSnapshots[key]
			changes, err := w.reactions.ReplaceEmbeddedReactions(
				ctx,
				snapshot.messageID,
				snapshot.accountID,
				snapshot.conversationID,
				snapshot.entries,
				sourceSeqMS,
			)
			if err != nil {
				return changed, err
			}
			if changes.Applied > 0 {
				w.counters.account(accountID).reactionsApplied.Add(uint64(changes.Applied))
			}
			if changes.Removed > 0 {
				w.counters.account(accountID).reactionsRemoved.Add(uint64(changes.Removed))
			}
			if changes.Applied > 0 || changes.Removed > 0 {
				changed = true
			}
		}
	} else {
		for _, event := range events {
			if event.Kind != bridge.EventReaction {
				continue
			}
			reaction := *event.Reaction
			target, found, err := w.resolveReactionTarget(
				ctx,
				accountID,
				platform,
				reaction,
			)
			if err != nil {
				return changed, err
			}
			if !found {
				w.countOrphanReaction(accountID, inboxID, reaction)
				continue
			}
			apply, err := w.prepareReactionApply(
				accountID,
				platform,
				target,
				reaction,
				record.ReceivedAt.UnixMilli(),
			)
			if err != nil {
				return changed, err
			}
			applied, err := w.reactions.ApplyReaction(ctx, apply)
			if err != nil {
				return changed, err
			}
			if !applied {
				continue
			}
			switch reaction.Action {
			case bridge.ReactionRemove:
				w.counters.account(accountID).reactionsRemoved.Add(1)
			default:
				w.counters.account(accountID).reactionsApplied.Add(1)
			}
			changed = true
		}
	}

	for _, event := range events {
		if event.Kind != bridge.EventReceipt {
			continue
		}
		if !event.Receipt.Actor.IsSelf {
			w.counters.account(accountID).receiptsDropped.Add(1)
			continue
		}
		// Only read-class self receipts advance the read cursor. A delivered
		// acknowledgement for an outgoing message says nothing about what the
		// local user has read.
		if event.Receipt.Status != "read" {
			w.counters.account(accountID).receiptsDropped.Add(1)
			continue
		}
		applied, err := w.advanceReadCursor(ctx, accountID, platform, *event.Receipt)
		if err != nil {
			return false, err
		}
		if applied {
			w.counters.account(accountID).receiptsSelf.Add(1)
			changed = true
		} else {
			// The conversation or local device is not known yet. That is an
			// ordering gap, not a defect: drop the cursor advance benignly
			// rather than quarantining a valid frame.
			w.counters.account(accountID).receiptsDropped.Add(1)
		}
	}

	if !projected {
		if err := w.messages.MarkInboxProcessed(ctx, inboxID, accountID); err != nil {
			return false, err
		}
	}
	return changed, nil
}

func (w *Worker) refreshConversation(
	accountID string,
	platform bridge.Platform,
	event bridge.ConversationEvent,
	rebind bool,
) (sqlite.Conversation, error) {
	remoteID := v2keys.NormalizeRemoteConversationID(string(platform), event.RemoteConversationID)
	if strings.TrimSpace(remoteID) == "" {
		return sqlite.Conversation{}, fmt.Errorf("conversation remote ID is empty")
	}
	type preparedParticipant struct {
		participant bridge.Participant
		role        sqlite.ParticipantRole
	}
	prepared := make([]preparedParticipant, 0, len(event.Participants))
	seenIdentities := make(map[string]int, len(event.Participants))
	deduplicated := 0
	for _, participant := range event.Participants {
		raw := identityRaw(participant.Identity)
		key, keyErr := v2keys.IdentityKey(accountID, string(platform), raw)
		if keyErr != nil {
			return sqlite.Conversation{}, keyErr
		}
		naturalKey := key.Kind + "\x1f" + key.Canonical
		role, roleErr := participantRole(participant.Role)
		if roleErr != nil {
			return sqlite.Conversation{}, roleErr
		}
		if index, duplicate := seenIdentities[naturalKey]; duplicate {
			// Google conversation snapshots can list the same identity twice
			// (observed live 2026-08-01: three group rosters carried the
			// account's own number both as the self entry and as a plain
			// member). Identical natural key means identical identity, so a
			// state-agreeing duplicate is benign: keep the first entry and
			// fold in IsSelf (same OR semantics as ensureIdentity). Only
			// duplicates that disagree on membership state (role/active) are
			// ambiguous enough to refuse the snapshot.
			kept := &prepared[index]
			if kept.role != role || kept.participant.Active != participant.Active {
				return sqlite.Conversation{}, fmt.Errorf(
					"conversation participant identity %q is duplicated with conflicting state",
					key.Canonical,
				)
			}
			kept.participant.Identity.IsSelf = kept.participant.Identity.IsSelf ||
				participant.Identity.IsSelf
			deduplicated++
			continue
		}
		seenIdentities[naturalKey] = len(prepared)
		prepared = append(prepared, preparedParticipant{participant: participant, role: role})
	}
	if deduplicated > 0 {
		w.logger.Warn().
			Str("account_id", accountID).
			Str("remote_conversation_id", remoteID).
			Int("deduplicated", deduplicated).
			Msg("Deduplicated conversation snapshot participants")
	}
	nowMS, err := w.nowMS()
	if err != nil {
		return sqlite.Conversation{}, err
	}

	conversation, err := w.store.GetConversationByRemote(accountID, remoteID)
	if platform == bridge.PlatformGoogle && rebind {
		// Google remote IDs are device-local and re-key on a phone swap or
		// restore; trust the event's roster over the stored numeric binding.
		conversation, err = w.googleConversationEventTarget(
			accountID,
			platform,
			event,
			remoteID,
			conversation,
			err,
		)
	}
	if err == nil && isStaleWhatsAppRevision(conversation.RemoteRevision, event.RemoteRevision) {
		return conversation, nil
	}
	existed := err == nil
	var existingParticipants []sqlite.ConversationParticipant
	var existingTitleDerived bool
	var existingHasLiveWaState bool
	if existed && platform == bridge.PlatformWhatsApp {
		existingHasLiveWaState = whatsAppConversationHasLiveState(conversation)
		if event.TitleProvenance == "history" || event.TitleProvenance == "derived" {
			var listErr error
			if existingParticipants, listErr = w.store.ListParticipants(conversation.ConversationID); listErr == nil {
				if whatsAppSubjectProvenance(conversation.MetadataJSON) == "" {
					existingTitleDerived = w.isUnannotatedDerivedWhatsAppTitle(conversation.Title, existingParticipants)
				}
			}
		}
	}
	if errors.Is(err, sqlite.ErrNotFound) {
		if event.UpdateOnlyIfExists {
			return sqlite.Conversation{}, nil
		}
		kind, kindErr := conversationKind(event.Kind, sqlite.ConversationKindDirect)
		if kindErr != nil {
			return sqlite.Conversation{}, kindErr
		}
		conversationID, mintErr := w.mintConversationID(accountID, remoteID)
		if mintErr != nil {
			return sqlite.Conversation{}, mintErr
		}
		title, metadataJSON := mergeConversationTitleAndMetadata(
			remoteID,
			"",
			"{}",
			event.Title,
			event.TitleProvenance,
			false,
		)
		conversation = sqlite.Conversation{
			ConversationID:       conversationID,
			AccountID:            accountID,
			RemoteConversationID: remoteID,
			Kind:                 kind,
			Title:                title,
			RemoteRevision:       optionalTrimmed(event.RemoteRevision),
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         metadataJSON,
			CreatedAtMS:          nowMS,
			UpdatedAtMS:          nowMS,
		}
	} else if err != nil {
		return sqlite.Conversation{}, err
	} else {
		if strings.TrimSpace(event.Kind) != "" {
			kind, kindErr := conversationKind(event.Kind, conversation.Kind)
			if kindErr != nil {
				return sqlite.Conversation{}, kindErr
			}
			conversation.Kind = kind
		}
		title, metadataJSON := mergeConversationTitleAndMetadata(
			remoteID,
			conversation.Title,
			conversation.MetadataJSON,
			event.Title,
			event.TitleProvenance,
			existingTitleDerived,
		)
		conversation.Title = title
		conversation.MetadataJSON = metadataJSON
		if event.TitleProvenance == "" {
			conversation.RemoteRevision = optionalTrimmed(event.RemoteRevision)
		} else if rev := optionalTrimmed(event.RemoteRevision); rev != nil {
			conversation.RemoteRevision = rev
		}
		conversation.UpdatedAtMS = nowMS
	}
	if err := w.store.UpsertConversation(conversation); err != nil {
		return sqlite.Conversation{}, err
	}
	if err := w.faultAt("conversation-upserted"); err != nil {
		return sqlite.Conversation{}, err
	}
	conversation, err = w.store.GetConversationByRemote(accountID, remoteID)
	if err != nil {
		return sqlite.Conversation{}, err
	}

	isHistorySnapshot := event.TitleProvenance == "history" &&
		!strings.HasPrefix(strings.TrimSpace(event.RemoteRevision), "wa:")
	skipHistoryParticipants := existed &&
		isHistorySnapshot &&
		(len(existingParticipants) > 0 || existingHasLiveWaState)
	if !skipHistoryParticipants {
		participants := make([]sqlite.ConversationParticipant, 0, len(prepared))
		createOnlyIdentity := !rebind || isHistorySnapshot
		for _, item := range prepared {
			// rebind is false for history mints and delayed HistorySync snapshots
			// never overwrite live identity names or self flags.
			identity, identityErr := w.resolveIdentityFor(accountID, platform, item.participant.Identity, createOnlyIdentity)
			if identityErr != nil {
				return sqlite.Conversation{}, identityErr
			}
			participants = append(participants, sqlite.ConversationParticipant{
				AccountID:      accountID,
				ConversationID: conversation.ConversationID,
				IdentityID:     identity.IdentityID,
				Role:           item.role,
				DisplayName:    item.participant.Identity.Name,
				IsActive:       item.participant.Active,
			})
		}
		if !event.KeepParticipantsIfEmpty || len(participants) > 0 {
			if err := w.store.ReplaceConversationParticipants(conversation.ConversationID, participants); err != nil {
				return sqlite.Conversation{}, err
			}
		}
	}
	return conversation, nil
}

const waSubjectProvenanceKey = "wa_subject_provenance"

func whatsAppSubjectProvenance(metadataJSON string) string {
	raw := strings.TrimSpace(metadataJSON)
	if raw == "" || raw == "{}" {
		return ""
	}
	meta := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		return ""
	}
	prov, _ := meta[waSubjectProvenanceKey].(string)
	return prov
}

func whatsAppConversationHasLiveState(conversation sqlite.Conversation) bool {
	if conversation.RemoteRevision != nil && strings.HasPrefix(strings.TrimSpace(*conversation.RemoteRevision), "wa:") {
		return true
	}
	switch whatsAppSubjectProvenance(conversation.MetadataJSON) {
	case "explicit", "cleared", "derived":
		return true
	default:
		return false
	}
}

func (w *Worker) isUnannotatedDerivedWhatsAppTitle(
	existingTitle string,
	existingParticipants []sqlite.ConversationParticipant,
) bool {
	if strings.TrimSpace(existingTitle) == "" || len(existingParticipants) == 0 {
		return false
	}
	inputs := make([]whatsapplive.GroupParticipantTitleInput, 0, len(existingParticipants))
	for _, participant := range existingParticipants {
		if !participant.IsActive {
			continue
		}
		var name, raw string
		var isSelf bool
		if identity, err := w.store.GetIdentity(participant.IdentityID); err == nil {
			name = strings.TrimSpace(identity.DisplayName)
			raw = strings.TrimSpace(identity.RawValue)
			if raw == "" {
				raw = strings.TrimSpace(identity.CanonicalValue)
			}
			isSelf = identity.IsSelf
		}
		if disp := strings.TrimSpace(participant.DisplayName); disp != "" && (name == "" || disp != raw) {
			name = disp
		}
		inputs = append(inputs, whatsapplive.GroupParticipantTitleInput{
			Name:   name,
			Raw:    raw,
			IsSelf: isSelf,
		})
	}
	return whatsapplive.IsDerivedWhatsAppGroupTitle(existingTitle, inputs)
}

func isStaleWhatsAppRevision(existing *string, incoming string) bool {
	if existing == nil {
		return false
	}
	cur := strings.TrimSpace(*existing)
	next := strings.TrimSpace(incoming)
	if !strings.HasPrefix(cur, "wa:") || !strings.HasPrefix(next, "wa:") {
		return false
	}
	return next < cur
}

func mergeConversationTitleAndMetadata(
	remoteID string,
	existingTitle string,
	existingMeta string,
	incomingTitle string,
	provenance string,
	existingTitleDerived bool,
) (string, string) {
	if strings.TrimSpace(provenance) == "" {
		return incomingTitle, existingMeta
	}
	meta := map[string]any{}
	if raw := strings.TrimSpace(existingMeta); raw != "" && raw != "{}" {
		_ = json.Unmarshal([]byte(raw), &meta)
	}
	existingProv, _ := meta[waSubjectProvenanceKey].(string)
	nextTitle := existingTitle
	nextProv := existingProv
	rawOrEmpty := whatsapplive.IsRawGroupIDTitle(remoteID, existingTitle)

	switch provenance {
	case "explicit", "cleared":
		nextTitle = incomingTitle
		nextProv = provenance
	case "history":
		alreadyKnown := existingProv == "explicit" ||
			existingProv == "cleared" ||
			(existingProv == "history" && !rawOrEmpty) ||
			(existingProv == "" && !rawOrEmpty && !existingTitleDerived)
		if !alreadyKnown && strings.TrimSpace(incomingTitle) != "" {
			nextTitle = incomingTitle
			nextProv = "history"
		}
	case "derived":
		keepExisting := existingProv == "explicit" ||
			(existingProv == "history" && !rawOrEmpty) ||
			(existingProv == "" && !rawOrEmpty && !existingTitleDerived)
		if !keepExisting && strings.TrimSpace(incomingTitle) != "" {
			nextTitle = incomingTitle
			if existingProv != "cleared" {
				nextProv = "derived"
			}
		}
	default:
		nextTitle = incomingTitle
	}

	if nextProv == existingProv {
		return nextTitle, existingMeta
	}
	meta[waSubjectProvenanceKey] = nextProv
	encoded, err := json.Marshal(meta)
	if err != nil {
		return nextTitle, existingMeta
	}
	return nextTitle, string(encoded)
}

func (w *Worker) ensureMessageConversation(
	accountID string,
	platform bridge.Platform,
	remoteConversationID string,
	occurredAtMS int64,
) (sqlite.Conversation, string, error) {
	conversation, remoteID, err := w.existingConversation(accountID, platform, remoteConversationID)
	if err == nil {
		return conversation, remoteID, nil
	}
	if !errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Conversation{}, "", err
	}
	if occurredAtMS <= 0 {
		occurredAtMS, err = w.nowMS()
		if err != nil {
			return sqlite.Conversation{}, "", err
		}
	}
	// Message events carry no kind, so infer it from the remote ID where that
	// is authoritative (Signal/WhatsApp); otherwise keep the direct default and
	// let a ConversationEvent correct it.
	kind := sqlite.ConversationKindDirect
	if inferred, ok := conversationKindForRemoteID(platform, remoteID); ok {
		kind = inferred
	}
	conversationID, err := w.mintConversationID(accountID, remoteID)
	if err != nil {
		return sqlite.Conversation{}, "", err
	}
	conversation = sqlite.Conversation{
		ConversationID:       conversationID,
		AccountID:            accountID,
		RemoteConversationID: remoteID,
		Kind:                 kind,
		NotificationMode:     sqlite.NotificationModeAll,
		LastMessageAtMS:      occurredAtMS,
		MetadataJSON:         "{}",
		CreatedAtMS:          occurredAtMS,
		UpdatedAtMS:          occurredAtMS,
	}
	if err := w.store.UpsertConversation(conversation); err != nil {
		return sqlite.Conversation{}, "", err
	}
	conversation, err = w.store.GetConversationByRemote(accountID, remoteID)
	return conversation, remoteID, err
}

func (w *Worker) existingConversation(
	accountID string,
	platform bridge.Platform,
	remoteConversationID string,
) (sqlite.Conversation, string, error) {
	remoteID := v2keys.NormalizeRemoteConversationID(string(platform), remoteConversationID)
	if strings.TrimSpace(remoteID) == "" {
		return sqlite.Conversation{}, "", fmt.Errorf("conversation remote ID is empty")
	}
	conversation, err := w.store.GetConversationByRemote(accountID, remoteID)
	return conversation, remoteID, err
}

// applyHistoryConversation applies a fetched conversation snapshot only when
// it creates a thread without moving any binding. A bound remote ID is left to
// the live channel. An unbound one whose roster an existing thread already
// answers to is ambiguous: #176 would rebind that thread, which takes its live
// remote ID away when the phone simply holds two threads with the same people
// (an old and a new one, or an SMS and an RCS thread), so the snapshot is
// skipped (errHistoryUnplaceable). Otherwise a fresh thread is minted from the
// participants that carry a usable address; one without (which libgm does
// deliver), or with one that cannot be keyed (such as a bare "+"), is left off
// the roster instead of making the whole snapshot unusable. That also keeps the
// stale-binding check from failing open on such an entry: an error there would
// skip the snapshot without marking its remote ID contradicted.
func (w *Worker) applyHistoryConversation(
	accountID string,
	platform bridge.Platform,
	event bridge.ConversationEvent,
	progress *historyFrameProgress,
) (bool, error) {
	usable := make([]bridge.Participant, 0, len(event.Participants))
	for _, participant := range event.Participants {
		raw := identityRaw(participant.Identity)
		if raw == "" {
			continue
		}
		if _, err := v2keys.IdentityKey(accountID, string(platform), raw); err != nil {
			continue
		}
		usable = append(usable, participant)
	}
	event.Participants = usable
	remoteID := v2keys.NormalizeRemoteConversationID(string(platform), event.RemoteConversationID)

	started, finished := progress.conversationState(remoteID)
	if finished {
		return false, nil
	}
	if !started {
		bound, _, err := w.existingConversation(accountID, platform, event.RemoteConversationID)
		if err == nil {
			contradicts, err := w.historySnapshotContradicts(accountID, platform, event, bound)
			if err != nil {
				return false, err
			}
			if contradicts {
				return false, errHistoryContradicted
			}
			return false, nil
		}
		if !errors.Is(err, sqlite.ErrNotFound) {
			return false, err
		}
		peers, err := w.resolveEventPeers(accountID, platform, event, true)
		if err != nil {
			return false, err
		}
		if len(peers) > 0 {
			direct := event.Kind != string(sqlite.ConversationKindGroup)
			_, findErr := w.findThreadByRoster(accountID, direct, peers)
			if findErr == nil {
				return false, errHistoryUnplaceable
			}
			if !errors.Is(findErr, sqlite.ErrNotFound) {
				return false, findErr
			}
		}
		progress.setConversation(remoteID, false)
	}
	// Either a fresh mint, or an earlier attempt of this frame committed the
	// thread row and failed before its roster: write both again.
	if _, err := w.refreshConversation(accountID, platform, event, false); err != nil {
		return false, err
	}
	progress.setConversation(remoteID, true)
	return true, nil
}

// historySnapshotContradicts reports whether a fetched snapshot names a
// different thread than the one its remote ID is bound to in v2. That is the
// signature of a stale binding after a phone swap or restore, which the live
// channel repairs by rebinding (#176) and history must not file into. A bound
// thread with no known peers proves nothing either way. Otherwise the kinds
// must agree and the rosters must pass #176's consistency rule (a direct
// thread's sole peer must match; group membership may change but a fully
// disjoint roster is a different group). Peers are looked up, not created.
func (w *Worker) historySnapshotContradicts(
	accountID string,
	platform bridge.Platform,
	event bridge.ConversationEvent,
	bound sqlite.Conversation,
) (bool, error) {
	storedPeers, err := w.store.ListConversationPeerIdentities(accountID, bound.ConversationID)
	if err != nil {
		return false, err
	}
	if len(storedPeers) == 0 {
		return false, nil
	}
	kind := sqlite.ConversationKindDirect
	if event.Kind == string(sqlite.ConversationKindGroup) {
		kind = sqlite.ConversationKindGroup
	}
	if kind != bound.Kind {
		return true, nil
	}
	eventPeers := make([]sqlite.Identity, 0, len(event.Participants))
	seen := make(map[string]struct{}, len(event.Participants))
	for _, participant := range event.Participants {
		if participant.Identity.IsSelf || identityRaw(participant.Identity) == "" {
			continue
		}
		key, err := v2keys.IdentityKey(accountID, string(platform), identityRaw(participant.Identity))
		if err != nil {
			return false, err
		}
		identityID := v2keys.DeriveID("identity", accountID, key.Kind+"\x1f"+key.Canonical)
		identity, err := w.store.GetIdentityByCanonical(accountID, sqlite.IdentityKind(key.Kind), key.Canonical)
		switch {
		case err == nil:
			if identity.IsSelf {
				continue
			}
			identityID = identity.IdentityID
		case !errors.Is(err, sqlite.ErrNotFound):
			return false, err
		}
		if _, duplicate := seen[identityID]; duplicate {
			continue
		}
		seen[identityID] = struct{}{}
		eventPeers = append(eventPeers, sqlite.Identity{IdentityID: identityID})
	}
	if len(eventPeers) == 0 {
		return false, nil
	}
	return !rostersConsistent(kind == sqlite.ConversationKindDirect, eventPeers, storedPeers), nil
}

// historyMessage places and inserts one fetched message under the history
// rules. inserted reports that this frame inserted the message, now or in an
// earlier attempt, so the caller finishes its reactions and recency; anything
// history must not or need not insert is counted here and reported false.
func (w *Worker) historyMessage(
	ctx context.Context,
	accountID string,
	platform bridge.Platform,
	inboxID string,
	event bridge.MessageEvent,
	routeEcho bool,
	progress *historyFrameProgress,
) (sqlite.Message, bool, error) {
	key := reactionRemoteTargetKey(platform, event.RemoteConversationID, event.RemoteMessageID)
	if message, ok := progress.insertedMessage(key); ok {
		return message, true, nil
	}
	exists, err := w.historyMessageExists(ctx, accountID, platform, event)
	if err != nil {
		return sqlite.Message{}, false, err
	}
	if exists {
		// Skip before projection so a re-fetch has no side effects: no
		// identity rewrite, no echo reconcile.
		w.counters.account(accountID).historyExisting.Add(1)
		return sqlite.Message{}, false, nil
	}
	projection, duplicateOf, err := w.messageProjection(ctx, accountID, platform, inboxID, event, routeEcho, true, time.Time{})
	if errors.Is(err, errHistoryUnplaceable) {
		w.counters.account(accountID).historySkipped.Add(1)
		w.logger.Debug().
			Str("account_id", accountID).
			Str("inbox_id", inboxID).
			Str("remote_conversation_id", event.RemoteConversationID).
			Str("remote_message_id", event.RemoteMessageID).
			Msg("ingest: skipped history message whose thread binding is missing or contradicts its sender")
		return sqlite.Message{}, false, nil
	}
	if err != nil {
		return sqlite.Message{}, false, err
	}
	if duplicateOf != nil {
		// History never refreshes an existing row, including its reactions;
		// the stored copy stays as the live channel left it.
		w.counters.account(accountID).historyExisting.Add(1)
		return sqlite.Message{}, false, nil
	}
	inserted, err := w.messages.InsertHistoricalMessage(ctx, projection)
	if err != nil {
		return sqlite.Message{}, false, err
	}
	if !inserted {
		// Another row already holds this message's primary or natural key
		// (for example under a thread a repair moved it to).
		w.counters.account(accountID).historyExisting.Add(1)
		return sqlite.Message{}, false, nil
	}
	w.counters.account(accountID).historyImported.Add(1)
	progress.setInsertedMessage(key, projection.Message)
	if err := w.faultAt("history-message-inserted"); err != nil {
		return sqlite.Message{}, false, err
	}
	return projection.Message, true, nil
}

// historyMessageConversation returns the thread a fetched message belongs to
// without moving any binding: the thread its remote conversation ID is bound
// to (by an earlier live frame or by the snapshot in the same history frame).
// An unbound ID, or an incoming sender who is not the bound direct thread's
// peer (a binding #176 would move), is errHistoryUnplaceable.
func (w *Worker) historyMessageConversation(
	accountID string,
	platform bridge.Platform,
	remoteConversationID string,
	sender *sqlite.Identity,
) (sqlite.Conversation, string, error) {
	conversation, remoteID, err := w.existingConversation(accountID, platform, remoteConversationID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Conversation{}, "", errHistoryUnplaceable
	}
	if err != nil {
		return sqlite.Conversation{}, "", err
	}
	if sender != nil && conversation.Kind == sqlite.ConversationKindDirect {
		peers, err := w.store.ListConversationPeerIdentities(accountID, conversation.ConversationID)
		if err != nil {
			return sqlite.Conversation{}, "", err
		}
		if len(peers) > 0 && !identitiesContain(peers, sender.IdentityID) {
			return sqlite.Conversation{}, "", errHistoryUnplaceable
		}
	}
	return conversation, remoteID, nil
}

// historyMessageExists reports whether v2 already holds the message a history
// frame carries: under the message ID derived from its wire identity (wherever
// a rebind or repair has since moved that row), or under its remote ID in the
// thread its wire conversation ID is bound to (an outbox echo re-keys a local
// send row to the remote ID while keeping its own message ID). A malformed
// event reports false so messageProjection rejects it exactly as it would a
// live frame.
func (w *Worker) historyMessageExists(
	ctx context.Context,
	accountID string,
	platform bridge.Platform,
	event bridge.MessageEvent,
) (bool, error) {
	remoteMessageID := strings.TrimSpace(event.RemoteMessageID)
	remoteConversationID := v2keys.NormalizeRemoteConversationID(string(platform), event.RemoteConversationID)
	if remoteMessageID == "" || strings.TrimSpace(remoteConversationID) == "" {
		return false, nil
	}
	derivedID := v2keys.DeriveID("message", accountID, remoteConversationID+"\x1f"+remoteMessageID)
	if _, err := w.messages.GetMessage(ctx, derivedID); err == nil {
		return true, nil
	} else if !errors.Is(err, sqlite.ErrNotFound) {
		return false, err
	}
	conversation, _, err := w.existingConversation(accountID, platform, event.RemoteConversationID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := w.messages.GetMessageByRemote(ctx, accountID, conversation.ConversationID, remoteMessageID); err == nil {
		return true, nil
	} else if !errors.Is(err, sqlite.ErrNotFound) {
		return false, err
	}
	return false, nil
}

func (w *Worker) resolveIdentity(
	accountID string,
	platform bridge.Platform,
	reference bridge.IdentityRef,
) (sqlite.Identity, error) {
	return w.resolveIdentityFor(accountID, platform, reference, false)
}

// resolveIdentityFor resolves (creating if needed) the identity a reference
// names. With createOnly, an identity that already exists is returned as
// stored: history frames use this so a fetched copy never rewrites a known
// contact's name, raw value or update time.
func (w *Worker) resolveIdentityFor(
	accountID string,
	platform bridge.Platform,
	reference bridge.IdentityRef,
	createOnly bool,
) (sqlite.Identity, error) {
	raw := identityRaw(reference)
	key, err := v2keys.IdentityKey(accountID, string(platform), raw)
	if err != nil {
		return sqlite.Identity{}, err
	}
	nowMS, err := w.nowMS()
	if err != nil {
		return sqlite.Identity{}, err
	}
	kind := sqlite.IdentityKind(key.Kind)
	identity, err := w.store.GetIdentityByCanonical(accountID, kind, key.Canonical)
	if err == nil && createOnly {
		return identity, nil
	}
	if errors.Is(err, sqlite.ErrNotFound) {
		identity = sqlite.Identity{
			IdentityID:     v2keys.DeriveID("identity", accountID, key.Kind+"\x1f"+key.Canonical),
			AccountID:      accountID,
			Kind:           kind,
			CanonicalValue: key.Canonical,
			RawValue:       raw,
			DisplayName:    strings.TrimSpace(reference.Name),
			IsSelf:         reference.IsSelf,
			MetadataJSON:   "{}",
			CreatedAtMS:    nowMS,
			UpdatedAtMS:    nowMS,
		}
	} else if err != nil {
		return sqlite.Identity{}, err
	} else {
		identity.RawValue = raw
		if name := strings.TrimSpace(reference.Name); name != "" {
			identity.DisplayName = name
		}
		identity.IsSelf = identity.IsSelf || reference.IsSelf
		identity.UpdatedAtMS = nowMS
	}
	if err := w.store.UpsertIdentity(identity); err != nil {
		return sqlite.Identity{}, err
	}
	return w.store.GetIdentityByCanonical(accountID, kind, key.Canonical)
}

func signalCapturedAccountFromPayload(payload []byte) string {
	var frame signalJSONRPCFrame
	if err := json.Unmarshal(payload, &frame); err != nil {
		return ""
	}
	if len(frame.Line) > 0 {
		if resolvedAccount, _, err := signallive.ParseReceiveEnvelope(frame.Account, frame.Line); err == nil {
			if trimmed := strings.TrimSpace(resolvedAccount); trimmed != "" {
				return trimmed
			}
		}
	}
	return strings.TrimSpace(frame.Account)
}

func signalIncomingAuthorACIFromPayload(payload []byte) string {
	var frame signalJSONRPCFrame
	if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
		return ""
	}
	_, env, err := signallive.ParseReceiveEnvelope(frame.Account, frame.Line)
	if err != nil || env.DataMessage == nil {
		return ""
	}
	aci := strings.ToLower(strings.TrimSpace(env.SourceServiceID))
	if aci == "" {
		aci = strings.ToLower(strings.TrimSpace(env.SourceUUID))
	}
	if aci == "" || strings.HasPrefix(aci, "+") {
		return ""
	}
	return aci
}

func signalEditInfoFromPayload(payload []byte) (targetAuthor string, explicitACI string, targetSentTS int64, editAtMS int64) {
	var frame signalJSONRPCFrame
	if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
		return "", "", 0, 0
	}
	_, env, err := signallive.ParseReceiveEnvelope(frame.Account, frame.Line)
	if err != nil || env.EditMessage == nil || env.EditMessage.DataMessage == nil {
		return "", "", 0, 0
	}
	targetAuthor = resolvedSignalAddress(frame.ResolvedSource, signallive.EnvelopeSource(&env))
	explicitACI = strings.ToLower(strings.TrimSpace(env.SourceServiceID))
	if explicitACI == "" {
		explicitACI = strings.ToLower(strings.TrimSpace(env.SourceUUID))
	}
	if strings.HasPrefix(explicitACI, "+") {
		explicitACI = ""
	}
	targetSentTS = env.EditMessage.TargetSentTimestamp
	editAtMS = env.EditMessage.DataMessage.Timestamp
	if editAtMS <= 0 {
		editAtMS = env.Timestamp
	}
	return targetAuthor, explicitACI, targetSentTS, editAtMS
}

func signalQuoteExplicitACIFromPayload(payload []byte) string {
	var frame signalJSONRPCFrame
	if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
		return ""
	}
	_, env, err := signallive.ParseReceiveEnvelope(frame.Account, frame.Line)
	if err != nil {
		return ""
	}
	var quote *signallive.QuotedMessage
	if env.EditMessage != nil && env.EditMessage.DataMessage != nil && env.EditMessage.DataMessage.Quote != nil {
		quote = env.EditMessage.DataMessage.Quote
	} else if env.DataMessage != nil && env.DataMessage.Quote != nil {
		quote = env.DataMessage.Quote
	} else if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil {
		if env.SyncMessage.SentMessage.EditMessage != nil &&
			env.SyncMessage.SentMessage.EditMessage.DataMessage != nil &&
			env.SyncMessage.SentMessage.EditMessage.DataMessage.Quote != nil {
			quote = env.SyncMessage.SentMessage.EditMessage.DataMessage.Quote
		} else if env.SyncMessage.SentMessage.Quote != nil {
			quote = env.SyncMessage.SentMessage.Quote
		}
	}
	if quote == nil {
		return ""
	}
	aci := strings.ToLower(strings.TrimSpace(quote.AuthorUUID))
	if aci == "" {
		if raw := strings.ToLower(strings.TrimSpace(quote.Author)); raw != "" && !strings.HasPrefix(raw, "+") {
			aci = raw
		}
	}
	if strings.HasPrefix(aci, "+") {
		return ""
	}
	return aci
}

func signalSentEditInfoFromPayload(payload []byte) (remoteConvID string, account string, targetSentTS int64, editAtMS int64, body string, replyToRemoteID string, replyToAuthor string, replyToTS int64, ok bool) {
	var frame signalJSONRPCFrame
	if err := json.Unmarshal(payload, &frame); err != nil || len(frame.Line) == 0 {
		return "", "", 0, 0, "", "", "", 0, false
	}
	resolvedAccount, env, err := signallive.ParseReceiveEnvelope(frame.Account, frame.Line)
	if err != nil || env.SyncMessage == nil || env.SyncMessage.SentMessage == nil ||
		env.SyncMessage.SentMessage.EditMessage == nil || env.SyncMessage.SentMessage.EditMessage.DataMessage == nil {
		return "", "", 0, 0, "", "", "", 0, false
	}
	sent := env.SyncMessage.SentMessage
	edit := sent.EditMessage
	if edit.TargetSentTimestamp <= 0 {
		return "", "", 0, 0, "", "", "", 0, false
	}
	groupID := ""
	if edit.DataMessage.GroupInfo != nil {
		groupID = strings.TrimSpace(edit.DataMessage.GroupInfo.GroupID)
	}
	if groupID == "" && sent.GroupInfo != nil {
		groupID = strings.TrimSpace(sent.GroupInfo.GroupID)
	}
	dest := resolvedSignalAddress(frame.ResolvedDestination, signallive.SentTarget(sent))
	if dest == "" && groupID == "" {
		return "", "", 0, 0, "", "", "", 0, false
	}
	remoteConvID = signallive.SignalConversationID(dest, groupID)
	if groupID == "" && strings.TrimSpace(frame.ResolvedConversationID) != "" {
		remoteConvID = strings.TrimSpace(frame.ResolvedConversationID)
	}
	editAtMS = edit.DataMessage.Timestamp
	if editAtMS <= 0 {
		editAtMS = sent.Timestamp
	}
	if editAtMS <= 0 {
		editAtMS = env.Timestamp
	}
	acct := strings.TrimSpace(resolvedAccount)
	replyRemote, replyAuthor, replyTS := decodeSignalQuoteReply(acct, remoteConvID, edit.DataMessage.Quote, frame.ResolvedQuoteAuthor)
	return remoteConvID, acct, edit.TargetSentTimestamp, editAtMS, edit.DataMessage.DisplayBody(), replyRemote, replyAuthor, replyTS, true
}

func (w *Worker) resolveSignalReplyTargetRemoteID(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	selfRemoteMessageID string,
	reply string,
	rawReplyAuthor string,
	replyTimestampMS int64,
) (string, error) {
	reply = strings.TrimSpace(reply)
	replyAuthor := strings.TrimSpace(rawReplyAuthor)
	selfRemoteMessageID = strings.TrimSpace(selfRemoteMessageID)
	if reply != "" && selfRemoteMessageID != "" && reply == selfRemoteMessageID {
		return "", nil
	}
	if reply == "" || replyTimestampMS <= 0 || replyAuthor == "" {
		return reply, nil
	}
	resolvedReply := reply
	tsStr := strconv.FormatInt(replyTimestampMS, 10)
	w.signalActiveMu.Lock()
	explicitQuoteACI := w.currentSignalQuoteACI
	w.signalActiveMu.Unlock()
	if explicitQuoteACI == "" && !strings.HasPrefix(replyAuthor, "+") {
		explicitQuoteACI = replyAuthor
	}
	outgoingCompatibleWithQuoteACI := func(target sqlite.Message) (bool, error) {
		if explicitQuoteACI == "" {
			return true, nil
		}
		if target.SenderIdentityID != nil && strings.TrimSpace(*target.SenderIdentityID) != "" {
			return w.signalRowOwnedBySender(target.SenderIdentityID, explicitQuoteACI)
		}
		if w.isDisplacedByPinnedSignalAccount(accountID, explicitQuoteACI) {
			return false, nil
		}
		authorCandidates, aciIsSelf, aliasErr := w.signalSenderAliases(accountID, explicitQuoteACI)
		if aliasErr != nil {
			return false, aliasErr
		}
		if isComp, owned := sqlite.SignalCompositeOwnedByAnySeed(remoteConversationID, target.RemoteMessageID, authorCandidates); isComp {
			return aciIsSelf && owned, nil
		}
		if !aciIsSelf {
			return false, nil
		}
		return w.signalHasUniqueSelfClass(ctx, accountID, explicitQuoteACI)
	}
	if reply == tsStr {
		if outTarget, found, outErr := w.resolveSignalOutgoingReactionTarget(
			ctx,
			accountID,
			conversationID,
			remoteConversationID,
			replyTimestampMS,
			tsStr,
			replyAuthor,
			false,
		); errors.Is(outErr, sqlite.ErrAmbiguousSignalTarget) {
			return "", nil
		} else if outErr != nil {
			return "", outErr
		} else if found {
			compat, cErr := outgoingCompatibleWithQuoteACI(outTarget)
			if cErr != nil {
				return "", cErr
			}
			if compat {
				if outTarget.RemoteMessageID != selfRemoteMessageID {
					return outTarget.RemoteMessageID, nil
				}
				return "", nil
			}
		} else if editedOut, eFound, eErr := w.resolveSignalEditedOutgoingTarget(
			ctx,
			accountID,
			conversationID,
			remoteConversationID,
			replyTimestampMS,
			replyAuthor,
			false,
		); errors.Is(eErr, sqlite.ErrAmbiguousSignalTarget) {
			return "", nil
		} else if eErr != nil {
			return "", eErr
		} else if eFound {
			compat, cErr := outgoingCompatibleWithQuoteACI(editedOut)
			if cErr != nil {
				return "", cErr
			}
			if compat {
				if editedOut.RemoteMessageID != selfRemoteMessageID {
					return editedOut.RemoteMessageID, nil
				}
				return "", nil
			}
		}
		// Out-of-order self quote with an explicit verified ACI: preserve
		// structured pending ACI provenance so late outgoing parents restore
		// the link once they arrive.
		if explicitQuoteACI != "" && !strings.HasPrefix(explicitQuoteACI, "+") {
			return sqlite.FormatSignalPendingACIReply(explicitQuoteACI, replyTimestampMS), nil
		}
		return "", nil
	}

	if explicitQuoteACI != "" {
		ambiguous := false
		matchedParent := false
		if w.messages != nil {
			if incomingTarget, found, incErr := w.resolveSignalIncomingParentByACI(
				ctx,
				accountID,
				conversationID,
				remoteConversationID,
				explicitQuoteACI,
				replyTimestampMS,
			); errors.Is(incErr, sqlite.ErrAmbiguousSignalTarget) {
				ambiguous = true
			} else if incErr != nil {
				return "", incErr
			} else if found && incomingTarget.RemoteMessageID != selfRemoteMessageID {
				resolvedReply = incomingTarget.RemoteMessageID
				matchedParent = true
			}
		}
		if !ambiguous && !matchedParent {
			if editedIn, eFound, eErr := w.resolveSignalIncomingParentByEditTS(
				ctx,
				accountID,
				conversationID,
				remoteConversationID,
				replyAuthor,
				explicitQuoteACI,
				replyTimestampMS,
			); errors.Is(eErr, sqlite.ErrAmbiguousSignalTarget) {
				ambiguous = true
			} else if eErr != nil {
				return "", eErr
			} else if eFound && editedIn.RemoteMessageID != selfRemoteMessageID {
				resolvedReply = editedIn.RemoteMessageID
				matchedParent = true
			}
		}
		if !ambiguous && !matchedParent {
			if outTarget, found, outErr := w.resolveSignalOutgoingReactionTarget(
				ctx,
				accountID,
				conversationID,
				remoteConversationID,
				replyTimestampMS,
				tsStr,
				replyAuthor,
				true,
			); errors.Is(outErr, sqlite.ErrAmbiguousSignalTarget) {
				ambiguous = true
			} else if outErr != nil {
				return "", outErr
			} else if found && outTarget.RemoteMessageID != selfRemoteMessageID {
				compat, cErr := outgoingCompatibleWithQuoteACI(outTarget)
				if cErr != nil {
					return "", cErr
				}
				if compat {
					resolvedReply = outTarget.RemoteMessageID
					matchedParent = true
				}
			}
		}
		if !ambiguous && !matchedParent {
			if editedOut, eFound, eErr := w.resolveSignalEditedOutgoingTarget(
				ctx,
				accountID,
				conversationID,
				remoteConversationID,
				replyTimestampMS,
				replyAuthor,
				true,
			); errors.Is(eErr, sqlite.ErrAmbiguousSignalTarget) {
				ambiguous = true
			} else if eErr != nil {
				return "", eErr
			} else if eFound && editedOut.RemoteMessageID != selfRemoteMessageID {
				compat, cErr := outgoingCompatibleWithQuoteACI(editedOut)
				if cErr != nil {
					return "", cErr
				}
				if compat {
					resolvedReply = editedOut.RemoteMessageID
					matchedParent = true
				}
			}
		}
		if ambiguous {
			return "", nil
		}
		if !matchedParent {
			if w.messages != nil && resolvedReply != "" {
				if _, existErr := w.messages.GetMessageByRemote(ctx, accountID, conversationID, resolvedReply); existErr == nil {
					// A row already occupies resolvedReply yet failed explicit
					// ACI provenance validation; clear rather than linking to it.
					return "", nil
				} else if !errors.Is(existErr, sqlite.ErrNotFound) {
					return "", existErr
				}
			}
			// Parent is genuinely absent: persist structured explicit-ACI quote
			// provenance so late parents are revalidated against durable ACI
			// ownership and uniqueness regardless of remote-ID representation.
			return sqlite.FormatSignalPendingACIReply(explicitQuoteACI, replyTimestampMS), nil
		}
		if selfRemoteMessageID != "" && resolvedReply == selfRemoteMessageID {
			return "", nil
		}
		return resolvedReply, nil
	}

	if w.messages != nil {
		if existing, getErr := w.messages.GetMessageByRemote(ctx, accountID, conversationID, resolvedReply); errors.Is(getErr, sqlite.ErrNotFound) {
			ambiguous := false
			if editedIn, eFound, eErr := w.resolveSignalIncomingParentByEditTS(
				ctx,
				accountID,
				conversationID,
				remoteConversationID,
				replyAuthor,
				"",
				replyTimestampMS,
			); errors.Is(eErr, sqlite.ErrAmbiguousSignalTarget) {
				ambiguous = true
			} else if eErr != nil {
				return "", eErr
			} else if eFound && editedIn.RemoteMessageID != selfRemoteMessageID {
				resolvedReply = editedIn.RemoteMessageID
			}
			if !ambiguous && resolvedReply == reply {
				if outTarget, found, outErr := w.resolveSignalOutgoingReactionTarget(
					ctx,
					accountID,
					conversationID,
					remoteConversationID,
					replyTimestampMS,
					tsStr,
					replyAuthor,
					true,
				); errors.Is(outErr, sqlite.ErrAmbiguousSignalTarget) {
					ambiguous = true
				} else if outErr != nil {
					return "", outErr
				} else if found && outTarget.RemoteMessageID != selfRemoteMessageID {
					resolvedReply = outTarget.RemoteMessageID
				}
			}
			if !ambiguous && resolvedReply == reply {
				if editedOut, eFound, eErr := w.resolveSignalEditedOutgoingTarget(
					ctx,
					accountID,
					conversationID,
					remoteConversationID,
					replyTimestampMS,
					replyAuthor,
					true,
				); errors.Is(eErr, sqlite.ErrAmbiguousSignalTarget) {
					ambiguous = true
				} else if eErr != nil {
					return "", eErr
				} else if eFound && editedOut.RemoteMessageID != selfRemoteMessageID {
					resolvedReply = editedOut.RemoteMessageID
				}
			}
			if ambiguous && resolvedReply == reply {
				resolvedReply = ""
			}
		} else if getErr != nil {
			return "", getErr
		} else if selfRemoteMessageID != "" && existing.RemoteMessageID == selfRemoteMessageID {
			resolvedReply = ""
		}
	}
	if selfRemoteMessageID != "" && resolvedReply == selfRemoteMessageID {
		return "", nil
	}
	return resolvedReply, nil
}

func (w *Worker) resolveSignalIncomingParentByACI(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	explicitACI string,
	targetTS int64,
) (sqlite.Message, bool, error) {
	explicitACI = strings.TrimSpace(explicitACI)
	if w == nil || w.messages == nil || explicitACI == "" || strings.HasPrefix(explicitACI, "+") || targetTS <= 0 {
		return sqlite.Message{}, false, nil
	}
	matches := make(map[string]sqlite.Message)
	// 1. Check durable provenance / inbox lookup. Propagate ambiguity so a
	//    direct ACI hash probe below can never turn an ambiguous set into a
	//    unique match.
	if foundMsg, found, err := w.messages.FindSignalIncomingTargetByAuthorACI(
		ctx,
		accountID,
		conversationID,
		remoteConversationID,
		explicitACI,
		targetTS,
	); err != nil {
		return sqlite.Message{}, false, err
	} else if found {
		matches[foundMsg.MessageID] = foundMsg
	}
	// 2. Also check direct ACI-keyed remote_message_id (rescues formerly
	//    ACI-only group messages whose author later gained a phone mapping).
	spellings := []string{explicitACI}
	if lower := strings.ToLower(explicitACI); lower != explicitACI {
		spellings = append(spellings, lower)
	}
	if upper := strings.ToUpper(explicitACI); upper != explicitACI {
		spellings = append(spellings, upper)
	}
	for _, spelling := range spellings {
		aciRemote := v2keys.SignalIncomingSourceID(remoteConversationID, spelling, targetTS)
		msg, err := w.messages.GetMessageByRemote(ctx, accountID, conversationID, aciRemote)
		if err == nil {
			if msg.Direction == sqlite.MessageDirectionIncoming &&
				!strings.HasPrefix(msg.RemoteMessageID, "missing-edit:") &&
				!strings.HasPrefix(strings.TrimSpace(msg.RemoteMessageID), "received:") &&
				(msg.SignalAuthorACI == nil || strings.EqualFold(*msg.SignalAuthorACI, explicitACI)) {
				matches[msg.MessageID] = msg
			}
		} else if !errors.Is(err, sqlite.ErrNotFound) {
			return sqlite.Message{}, false, err
		}
	}
	if len(matches) > 1 {
		return sqlite.Message{}, false, sqlite.ErrAmbiguousSignalTarget
	}
	if len(matches) == 0 {
		return sqlite.Message{}, false, nil
	}
	for _, msg := range matches {
		return msg, true, nil
	}
	return sqlite.Message{}, false, nil
}

func (w *Worker) resolveSignalIncomingParentByEditTS(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	targetAuthor string,
	explicitACI string,
	editTS int64,
) (sqlite.Message, bool, error) {
	if w == nil || w.messages == nil || editTS <= 0 {
		return sqlite.Message{}, false, nil
	}
	return w.messages.FindSignalTargetByEditTimestamp(
		ctx,
		accountID,
		conversationID,
		remoteConversationID,
		sqlite.MessageDirectionIncoming,
		targetAuthor,
		explicitACI,
		editTS,
		false,
		false,
		nil,
	)
}

func (w *Worker) reconcileActiveSignalSelf(accountID, activeRaw string, keepIdentityIDs ...string) error {
	if w == nil || w.store == nil {
		return nil
	}
	return w.store.ReconcileActiveSignalSelf(accountID, activeRaw, keepIdentityIDs...)
}

func identityRaw(reference bridge.IdentityRef) string {
	raw := strings.TrimSpace(reference.Raw)
	if raw == "" {
		raw = strings.TrimSpace(reference.Canonical)
	}
	return raw
}

type preparedReactionActor struct {
	key        string
	identityID *string
	isSelf     bool
	label      string
}

func (w *Worker) prepareReactionActor(
	accountID string,
	platform bridge.Platform,
	reference bridge.IdentityRef,
	emoji string,
	createOnly bool,
) (preparedReactionActor, error) {
	if reference.IsSelf {
		if platform == bridge.PlatformSignal {
			if actorRaw := identityRaw(reference); actorRaw != "" {
				if !w.canReconcileSignalSelf(accountID, actorRaw, 0) {
					// A replayed sent reaction from a previously linked Signal
					// account must bind to that account's non-self identity key
					// rather than colliding with the currently connected
					// account's SelfReactorKey.
					nonSelfRef := reference
					nonSelfRef.IsSelf = false
					identity, err := w.resolveIdentityFor(accountID, platform, nonSelfRef, createOnly)
					if err != nil {
						return preparedReactionActor{}, err
					}
					identityID := identity.IdentityID
					return preparedReactionActor{
						key:        identityID,
						identityID: &identityID,
					}, nil
				}
				identity, err := w.resolveIdentityFor(accountID, platform, reference, createOnly)
				if err != nil {
					return preparedReactionActor{}, err
				}
				identityID := identity.IdentityID
				return preparedReactionActor{
					key:        sqlite.SelfReactorKey,
					identityID: &identityID,
					isSelf:     true,
					label:      sqlite.SelfReactorLabel,
				}, nil
			}
		}
		return preparedReactionActor{
			key:    sqlite.SelfReactorKey,
			isSelf: true,
			label:  sqlite.SelfReactorLabel,
		}, nil
	}
	if identityRaw(reference) == "" {
		// On the delta path, an anonymous remove with an empty emoji derives
		// "anon:" and cannot correlate with an earlier "anon:<emoji>" add. This
		// is acceptable: well-formed WhatsApp/Signal frames carry an actor, while
		// Google snapshots remove absent reactors without using this key.
		return preparedReactionActor{key: "anon:" + emoji}, nil
	}
	identity, err := w.resolveIdentityFor(accountID, platform, reference, createOnly)
	if err != nil {
		return preparedReactionActor{}, err
	}
	identityID := identity.IdentityID
	return preparedReactionActor{
		key:        identityID,
		identityID: &identityID,
	}, nil
}

func (w *Worker) prepareReactionSnapshotEntry(
	accountID string,
	platform bridge.Platform,
	reaction bridge.ReactionEvent,
) (sqlite.ReactionSnapshotEntry, bool, error) {
	return w.prepareReactionSnapshotEntryFor(accountID, platform, reaction, false)
}

// prepareReactionSnapshotEntryFor is prepareReactionSnapshotEntry with the
// reactor's identity resolved create-only when the frame is history.
func (w *Worker) prepareReactionSnapshotEntryFor(
	accountID string,
	platform bridge.Platform,
	reaction bridge.ReactionEvent,
	createOnly bool,
) (sqlite.ReactionSnapshotEntry, bool, error) {
	emoji := strings.TrimSpace(reaction.Emoji)
	if emoji == "" {
		return sqlite.ReactionSnapshotEntry{}, false, nil
	}
	actor, err := w.prepareReactionActor(accountID, platform, reaction.Actor, emoji, createOnly)
	if err != nil {
		return sqlite.ReactionSnapshotEntry{}, false, err
	}
	return sqlite.ReactionSnapshotEntry{
		ReactorKey:        actor.key,
		ReactorIdentityID: actor.identityID,
		ReactorIsSelf:     actor.isSelf,
		ReactorLabel:      actor.label,
		Emoji:             emoji,
	}, true, nil
}

func (w *Worker) prepareReactionApply(
	accountID string,
	platform bridge.Platform,
	target sqlite.Message,
	reaction bridge.ReactionEvent,
	sourceSeqMS int64,
) (sqlite.ReactionApply, error) {
	actor, err := w.prepareReactionActor(accountID, platform, reaction.Actor, reaction.Emoji, false)
	if err != nil {
		return sqlite.ReactionApply{}, err
	}
	occurredAtMS := reaction.OccurredAt.UnixMilli()
	if occurredAtMS <= 0 {
		return sqlite.ReactionApply{}, fmt.Errorf("reaction occurrence time is not positive")
	}
	if sourceSeqMS <= 0 {
		return sqlite.ReactionApply{}, fmt.Errorf("reaction source sequence is not positive")
	}
	return sqlite.ReactionApply{
		AccountID:         accountID,
		ConversationID:    target.ConversationID,
		MessageID:         target.MessageID,
		ReactorKey:        actor.key,
		ReactorIdentityID: actor.identityID,
		ReactorIsSelf:     actor.isSelf,
		ReactorLabel:      actor.label,
		Emoji:             reaction.Emoji,
		Action:            reaction.Action,
		OccurredAtMS:      occurredAtMS,
		SourceSeqMS:       sourceSeqMS,
	}, nil
}

func (w *Worker) resolveReactionTarget(
	ctx context.Context,
	accountID string,
	platform bridge.Platform,
	reaction bridge.ReactionEvent,
) (sqlite.Message, bool, error) {
	conversation, remoteConversationID, err := w.existingConversation(
		accountID,
		platform,
		reaction.RemoteConversationID,
	)
	if errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Message{}, false, nil
	}
	if err != nil {
		return sqlite.Message{}, false, err
	}
	targetRemoteID := strings.TrimSpace(reaction.TargetRemoteMessageID)
	resolveSignalOutgoingTarget := func(ts int64, tsStr, targetAuthor string, requireKnownOwner bool) (sqlite.Message, bool, error) {
		msg, found, rErr := w.resolveSignalOutgoingReactionTarget(
			ctx,
			accountID,
			conversation.ConversationID,
			remoteConversationID,
			ts,
			tsStr,
			targetAuthor,
			requireKnownOwner,
		)
		if errors.Is(rErr, sqlite.ErrAmbiguousSignalTarget) {
			return sqlite.Message{}, false, nil
		}
		return msg, found, rErr
	}
	if platform == bridge.PlatformSignal {
		if timestamp, parseErr := strconv.ParseInt(targetRemoteID, 10, 64); parseErr == nil &&
			timestamp > 0 && strconv.FormatInt(timestamp, 10) == targetRemoteID {
			return resolveSignalOutgoingTarget(timestamp, targetRemoteID, strings.TrimSpace(reaction.TargetAuthor), false)
		}
	}
	target, err := w.messages.GetMessageByRemote(
		ctx,
		accountID,
		conversation.ConversationID,
		targetRemoteID,
	)
	if errors.Is(err, sqlite.ErrNotFound) {
		if platform == bridge.PlatformSignal && reaction.TargetTimestampMS > 0 && strings.TrimSpace(reaction.TargetAuthor) != "" {
			targetAuthor := strings.TrimSpace(reaction.TargetAuthor)
			if !strings.HasPrefix(targetAuthor, "+") && w.messages != nil {
				if incomingTarget, found, incErr := w.messages.FindSignalIncomingTargetByAuthorACI(
					ctx,
					accountID,
					conversation.ConversationID,
					remoteConversationID,
					targetAuthor,
					reaction.TargetTimestampMS,
				); errors.Is(incErr, sqlite.ErrAmbiguousSignalTarget) {
					return sqlite.Message{}, false, nil
				} else if incErr != nil {
					return sqlite.Message{}, false, incErr
				} else if found {
					return incomingTarget, true, nil
				}
			}
			return resolveSignalOutgoingTarget(reaction.TargetTimestampMS, strconv.FormatInt(reaction.TargetTimestampMS, 10), targetAuthor, true)
		}
		return sqlite.Message{}, false, nil
	}
	if err != nil {
		return sqlite.Message{}, false, err
	}
	return target, true, nil
}

func (w *Worker) resolveSignalOutgoingReactionTarget(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	ts int64,
	tsStr string,
	targetAuthor string,
	requireKnownOwner bool,
) (sqlite.Message, bool, error) {
	authorCandidates, targetAuthorIsSelf, aErr := w.signalSenderAliases(accountID, targetAuthor)
	if aErr != nil {
		return sqlite.Message{}, false, aErr
	}
	trimmedTargetAuthor := strings.TrimSpace(targetAuthor)
	allowSenderlessComposite := false
	allowSenderlessUnproven := false
	if trimmedTargetAuthor == "" {
		allowSenderlessComposite = !requireKnownOwner
		allowSenderlessUnproven = !requireKnownOwner
	} else if !w.isDisplacedByPinnedSignalAccount(accountID, trimmedTargetAuthor) {
		if targetAuthorIsSelf {
			allowSenderlessComposite = !requireKnownOwner || !strings.HasPrefix(trimmedTargetAuthor, "+")
			if allowSenderlessComposite {
				uniqueClass, uErr := w.signalHasUniqueSelfClass(ctx, accountID, trimmedTargetAuthor)
				if uErr != nil {
					return sqlite.Message{}, false, uErr
				}
				allowSenderlessUnproven = uniqueClass
			}
		} else if !requireKnownOwner {
			allowUnseeded := true
			if !w.canReconcileSignalSelf(accountID, trimmedTargetAuthor, 0) {
				allowUnseeded = false
			} else if w.store != nil {
				selfIdents, sErr := w.store.ListSelfIdentities(accountID)
				if sErr != nil {
					return sqlite.Message{}, false, sErr
				}
				if len(selfIdents) > 0 {
					allowUnseeded = false
				}
			}
			allowSenderlessComposite = allowUnseeded
			allowSenderlessUnproven = allowUnseeded
		}
	}
	matchedAuth := make(map[string]sqlite.Message)
	for _, candidateAuthor := range authorCandidates {
		spellings := []string{candidateAuthor}
		if lower := strings.ToLower(candidateAuthor); lower != candidateAuthor {
			spellings = append(spellings, lower)
		}
		if upper := strings.ToUpper(candidateAuthor); upper != candidateAuthor {
			spellings = append(spellings, upper)
		}
		for _, seed := range spellings {
			expectedFallbackID := tsStr + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, seed, ts)
			if fallback, ferr := w.messages.GetMessageByRemote(
				ctx,
				accountID,
				conversationID,
				expectedFallbackID,
			); ferr == nil {
				if fallback.Direction != sqlite.MessageDirectionOutgoing {
					continue
				}
				if !allowSenderlessComposite && (fallback.SenderIdentityID == nil || strings.TrimSpace(*fallback.SenderIdentityID) == "") {
					continue
				}
				owned, oerr := w.signalRowOwnedBySender(fallback.SenderIdentityID, targetAuthor)
				if oerr != nil {
					return sqlite.Message{}, false, oerr
				}
				if owned {
					matchedAuth[fallback.MessageID] = fallback
				}
			} else if !errors.Is(ferr, sqlite.ErrNotFound) {
				return sqlite.Message{}, false, ferr
			}
		}
	}
	displacedNumeric := false
	target, err := w.messages.GetMessageByRemote(
		ctx,
		accountID,
		conversationID,
		tsStr,
	)
	if err == nil {
		allowRow := target.Direction == sqlite.MessageDirectionOutgoing &&
			(allowSenderlessUnproven || (target.SenderIdentityID != nil && strings.TrimSpace(*target.SenderIdentityID) != ""))
		if allowRow {
			owned, derr := w.signalRowOwnedBySender(target.SenderIdentityID, targetAuthor)
			if derr != nil {
				return sqlite.Message{}, false, derr
			}
			if owned {
				matchedAuth[target.MessageID] = target
			} else {
				displacedNumeric = true
			}
		} else {
			displacedNumeric = true
		}
	} else if !errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Message{}, false, err
	}
	if len(matchedAuth) > 1 {
		return sqlite.Message{}, false, sqlite.ErrAmbiguousSignalTarget
	}
	if len(matchedAuth) == 1 {
		for _, m := range matchedAuth {
			return m, true, nil
		}
	}
	alias := v2keys.SignalLocalAlias(remoteConversationID, ts)
	target, err = w.messages.GetMessageByRemote(
		ctx,
		accountID,
		conversationID,
		alias,
	)
	if err == nil {
		if target.Direction != sqlite.MessageDirectionOutgoing {
			return sqlite.Message{}, false, nil
		}
		if (displacedNumeric || !allowSenderlessUnproven) && (target.SenderIdentityID == nil || strings.TrimSpace(*target.SenderIdentityID) == "") {
			return sqlite.Message{}, false, nil
		}
		owned, aerr := w.signalRowOwnedBySender(target.SenderIdentityID, targetAuthor)
		if aerr != nil {
			return sqlite.Message{}, false, aerr
		}
		if owned {
			return target, true, nil
		}
		return sqlite.Message{}, false, nil
	}
	if errors.Is(err, sqlite.ErrNotFound) {
		return sqlite.Message{}, false, nil
	}
	return sqlite.Message{}, false, err
}

func (w *Worker) resolveSignalEditedOutgoingTarget(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	editAtMS int64,
	targetAuthor string,
	requireKnownOwner bool,
) (sqlite.Message, bool, error) {
	authorCandidates, targetAuthorIsSelf, aErr := w.signalSenderAliases(accountID, targetAuthor)
	if aErr != nil {
		return sqlite.Message{}, false, aErr
	}
	trimmedTargetAuthor := strings.TrimSpace(targetAuthor)
	allowSenderlessComposite := false
	allowSenderlessUnproven := false
	if trimmedTargetAuthor == "" {
		allowSenderlessComposite = !requireKnownOwner
		allowSenderlessUnproven = !requireKnownOwner
	} else if !w.isDisplacedByPinnedSignalAccount(accountID, trimmedTargetAuthor) {
		if targetAuthorIsSelf {
			allowSenderlessComposite = !requireKnownOwner || !strings.HasPrefix(trimmedTargetAuthor, "+")
			if allowSenderlessComposite {
				uniqueClass, uErr := w.signalHasUniqueSelfClass(ctx, accountID, trimmedTargetAuthor)
				if uErr != nil {
					return sqlite.Message{}, false, uErr
				}
				allowSenderlessUnproven = uniqueClass
			}
		} else if !requireKnownOwner {
			allowUnseeded := true
			if !w.canReconcileSignalSelf(accountID, trimmedTargetAuthor, 0) {
				allowUnseeded = false
			} else if w.store != nil {
				selfIdents, sErr := w.store.ListSelfIdentities(accountID)
				if sErr != nil {
					return sqlite.Message{}, false, sErr
				}
				if len(selfIdents) > 0 {
					allowUnseeded = false
				}
			}
			allowSenderlessComposite = allowUnseeded
			allowSenderlessUnproven = allowUnseeded
		}
	}
	return w.messages.FindSignalTargetByEditTimestamp(
		ctx,
		accountID,
		conversationID,
		remoteConversationID,
		sqlite.MessageDirectionOutgoing,
		trimmedTargetAuthor,
		"",
		editAtMS,
		allowSenderlessUnproven,
		allowSenderlessComposite,
		authorCandidates,
	)
}

func (w *Worker) countOrphanReaction(
	accountID string,
	inboxID string,
	reaction bridge.ReactionEvent,
) {
	w.counters.account(accountID).reactionsOrphaned.Add(1)
	w.logger.Debug().
		Str("account_id", accountID).
		Str("inbox_id", inboxID).
		Str("remote_message_id", reaction.TargetRemoteMessageID).
		Msg("Ignored reaction for missing message")
}

func reactionRemoteTargetKey(
	platform bridge.Platform,
	remoteConversationID string,
	remoteMessageID string,
) string {
	return v2keys.NormalizeRemoteConversationID(string(platform), remoteConversationID) +
		"\x1f" + strings.TrimSpace(remoteMessageID)
}

// echoSeenAt is when this machine first had an echo frame: its inbox receipt,
// or now for a record that carries none.
func (w *Worker) echoSeenAt(receivedAt time.Time) time.Time {
	if receivedAt.IsZero() {
		return w.now()
	}
	return receivedAt
}

// observeUncorrelatedEcho correlates an outgoing Google echo whose TmpID is
// empty to its send (see sqlite.ReconcileUncorrelatedEcho): a text echo, or
// the echo of an image, which carries an attachment and no text. The
// attachment's type goes with it, so an attachment of another kind sent from
// the phone is never taken for a send's echo. Like a TmpID echo, it is
// best-effort: a fault is counted and the frame projects anyway. Echoes of
// messages sent from the phone itself match nothing and are not counted.
func (w *Worker) observeUncorrelatedEcho(
	ctx context.Context,
	accountID string,
	platform bridge.Platform,
	event bridge.MessageEvent,
	remoteMessageID string,
	receivedAt time.Time,
) {
	media := len(event.Attachments) > 0
	if platform != bridge.PlatformGoogle || media == (strings.TrimSpace(event.Body) != "") {
		return
	}
	observer, ok := w.echoes.(UncorrelatedEchoObserver)
	if !ok {
		return
	}
	var mime string
	if media {
		mime = event.Attachments[0].MIME
	}
	outcome, err := observer.ObserveUncorrelatedEcho(ctx, messaging.UncorrelatedEcho{
		AccountID:            accountID,
		RemoteConversationID: v2keys.NormalizeRemoteConversationID(string(platform), event.RemoteConversationID),
		RemoteMessageID:      remoteMessageID,
		Body:                 event.Body,
		Media:                media,
		MIME:                 mime,
		SeenAt:               w.echoSeenAt(receivedAt),
		OccurredAt:           event.OccurredAt,
	})
	switch {
	case err != nil:
		w.counters.account(accountID).echoErrors.Add(1)
		w.logger.Warn().
			Str("account_id", accountID).
			Str("remote_message_id", remoteMessageID).
			Err(err).
			Msg("ingest: uncorrelated echo reconcile failed; projecting anyway")
	case outcome == messaging.EchoReconciled || outcome == messaging.EchoEnriched:
		w.counters.account(accountID).echoContentMatched.Add(1)
	}
}

func (w *Worker) messageProjection(
	ctx context.Context,
	accountID string,
	platform bridge.Platform,
	inboxID string,
	event bridge.MessageEvent,
	routeEcho bool,
	history bool,
	receivedAt time.Time,
) (sqlite.MessageProjection, *sqlite.Message, error) {
	direction, err := messageDirection(event.Direction)
	if err != nil {
		return sqlite.MessageProjection{}, nil, err
	}
	remoteMessageID := strings.TrimSpace(event.RemoteMessageID)
	if remoteMessageID == "" {
		return sqlite.MessageProjection{}, nil, fmt.Errorf("message remote ID is empty")
	}

	observeEcho := func() error {
		if !routeEcho || direction != sqlite.MessageDirectionOutgoing {
			return nil
		}
		if strings.TrimSpace(event.ClientRequestID) == "" {
			w.observeUncorrelatedEcho(ctx, accountID, platform, event, remoteMessageID, receivedAt)
			return nil
		}
		if w.echoes == nil {
			return fmt.Errorf("echo observer is unavailable")
		}
		outcome, err := w.echoes.ObserveTransportEcho(ctx, messaging.TransportEcho{
			AccountID:          accountID,
			TransportRequestID: event.ClientRequestID,
			RemoteMessageID:    remoteMessageID,
		})
		switch {
		case err != nil:
			// Echo reconciliation is best-effort enrichment of outbound send
			// state. A reconcile fault (for example a concurrent confirm by
			// the dispatcher) must never block durable delivery of the
			// inbound message itself, so count it and keep projecting.
			w.counters.account(accountID).echoErrors.Add(1)
			w.logger.Warn().
				Str("account_id", accountID).
				Str("transport_request_id", event.ClientRequestID).
				Err(err).
				Msg("ingest: transport echo reconcile failed; projecting anyway")
		case outcome == messaging.EchoEnriched:
			w.counters.account(accountID).echoEnriched.Add(1)
		case outcome == messaging.EchoNotFound:
			w.counters.account(accountID).echoNotFound.Add(1)
		case outcome == messaging.EchoNoop:
			w.counters.account(accountID).echoNoop.Add(1)
		default:
			w.counters.account(accountID).echoReconciled.Add(1)
		}
		return nil
	}
	if !history {
		if err := observeEcho(); err != nil {
			return sqlite.MessageProjection{}, nil, err
		}
	}

	occurredAtMS := event.OccurredAt.UnixMilli()
	if occurredAtMS <= 0 {
		return sqlite.MessageProjection{}, nil, fmt.Errorf("message occurrence time is not positive")
	}
	// A transport may deliver a message whose sender carries only a display
	// name (group RCS puts the number in the conversation roster, not the
	// message). Legacy stores that as an empty sender rather than dropping the
	// message; the v2 path degrades the same way — project with a null sender
	// instead of quarantining real content on an unresolvable identity.
	var senderIdentity *sqlite.Identity
	if direction != sqlite.MessageDirectionOutgoing && !event.Sender.IsSelf && identityRaw(event.Sender) != "" {
		identity, identityErr := w.resolveIdentityFor(accountID, platform, event.Sender, history)
		if identityErr != nil {
			return sqlite.MessageProjection{}, nil, identityErr
		}
		senderIdentity = &identity
	}

	var conversation sqlite.Conversation
	var remoteConversationID string
	if history {
		// Fetched history never moves a binding (see historyMessageConversation).
		conversation, remoteConversationID, err = w.historyMessageConversation(
			accountID,
			platform,
			event.RemoteConversationID,
			senderIdentity,
		)
	} else if platform == bridge.PlatformGoogle && senderIdentity != nil {
		// Google thread ids are device-local; the sender, not the id, decides
		// which direct thread an inbound message belongs to.
		conversation, remoteConversationID, err = w.googleIncomingConversation(
			accountID,
			platform,
			event.RemoteConversationID,
			*senderIdentity,
			occurredAtMS,
		)
	} else {
		conversation, remoteConversationID, err = w.ensureMessageConversation(
			accountID,
			platform,
			event.RemoteConversationID,
			occurredAtMS,
		)
	}
	if err != nil {
		return sqlite.MessageProjection{}, nil, err
	}
	if history {
		// Only once the message is known to be placeable, so a skipped
		// history frame never touches the outbox.
		if err := observeEcho(); err != nil {
			return sqlite.MessageProjection{}, nil, err
		}
	}

	var existingSignalOutgoing *sqlite.Message
	if platform == bridge.PlatformSignal && direction == sqlite.MessageDirectionOutgoing {
		remoteMessageID, existingSignalOutgoing, err = w.signalOutgoingRemoteID(
			ctx,
			accountID,
			conversation.ConversationID,
			remoteConversationID,
			remoteMessageID,
			event.Sender.Raw,
		)
		if err != nil {
			return sqlite.MessageProjection{}, nil, err
		}
	}

	var senderIdentityID *string
	if senderIdentity != nil {
		senderIdentityID = &senderIdentity.IdentityID
		if !history {
			if err := w.ensureDirectPeerParticipant(conversation, *senderIdentity); err != nil {
				return sqlite.MessageProjection{}, nil, err
			}
		}
	} else {
		if existingSignalOutgoing != nil && existingSignalOutgoing.SenderIdentityID != nil {
			preservedSender := strings.TrimSpace(*existingSignalOutgoing.SenderIdentityID)
			if preservedSender != "" {
				senderIdentityID = &preservedSender
				// If a verified live outgoing transcript for the currently
				// connected account matches a previously displaced outgoing row
				// (e.g. after switching back post-migration), reconcile
				// IsSelf=true on the active account (and demote any unrelated
				// previously active Signal account) so edits, reactions, and
				// replies reflect the currently connected account.
				if !history && platform == bridge.PlatformSignal && direction == sqlite.MessageDirectionOutgoing && event.Sender.IsSelf && identityRaw(event.Sender) != "" &&
					w.canReconcileSignalSelf(accountID, identityRaw(event.Sender), 0) {
					ownIdentity, ownErr := w.resolveIdentityFor(accountID, platform, event.Sender, false)
					if ownErr != nil {
						return sqlite.MessageProjection{}, nil, ownErr
					}
					if rErr := w.reconcileActiveSignalSelf(accountID, identityRaw(event.Sender), ownIdentity.IdentityID, preservedSender); rErr != nil {
						return sqlite.MessageProjection{}, nil, rErr
					}
				}
			}
		} else if platform == bridge.PlatformSignal && direction == sqlite.MessageDirectionOutgoing && identityRaw(event.Sender) != "" {
			// Persist self account ownership on newly projected outgoing Signal
			// messages so a subsequent sync transcript from another Signal account
			// at the same (conversation, timestamp) cannot overwrite this row.
			// Resolved in this branch so self is never added as a direct peer.
			// Never promote a stale/replayed previous account to IsSelf=true.
			allowPromote := !history && event.Sender.IsSelf && w.canReconcileSignalSelf(accountID, identityRaw(event.Sender), 0)
			senderRef := event.Sender
			if !allowPromote {
				senderRef.IsSelf = false
			}
			ownIdentity, ownErr := w.resolveIdentityFor(accountID, platform, senderRef, history)
			if ownErr != nil {
				return sqlite.MessageProjection{}, nil, ownErr
			}
			ownID := strings.TrimSpace(ownIdentity.IdentityID)
			if ownID != "" {
				senderIdentityID = &ownID
			}
			if allowPromote {
				if rErr := w.reconcileActiveSignalSelf(accountID, identityRaw(event.Sender), ownID); rErr != nil {
					return sqlite.MessageProjection{}, nil, rErr
				}
			}
		}
		if !history && conversation.Kind == sqlite.ConversationKindDirect {
			if err := w.ensureDirectPeerFromRemoteID(
				accountID, platform, conversation, remoteConversationID,
			); err != nil {
				return sqlite.MessageProjection{}, nil, err
			}
		}
	}

	if platform == bridge.PlatformGoogle && strings.TrimSpace(event.Body) != "" {
		// After a device ID-space reset the phone re-serves stored history
		// under fresh remote ids; the natural key cannot dedupe that, so match
		// on content within the thread the message now resolves to.
		duplicate, found, dupErr := w.messages.FindMessageContentDuplicate(
			ctx,
			accountID,
			conversation.ConversationID,
			remoteMessageID,
			direction,
			senderIdentityID,
			occurredAtMS,
			event.Body,
		)
		if dupErr != nil {
			return sqlite.MessageProjection{}, nil, dupErr
		}
		if found {
			w.counters.account(accountID).contentDupesSkipped.Add(1)
			w.logger.Info().
				Str("account_id", accountID).
				Str("inbox_id", inboxID).
				Str("conversation_id", conversation.ConversationID).
				Str("remote_message_id", remoteMessageID).
				Str("duplicate_of_remote_message_id", duplicate.RemoteMessageID).
				Msg("ingest: skipped re-delivered message already stored under another remote id")
			return sqlite.MessageProjection{}, &duplicate, nil
		}
	}

	var replyToRemoteID *string
	if reply := strings.TrimSpace(event.ReplyToRemoteID); reply != "" {
		resolvedReply := reply
		if platform == bridge.PlatformSignal && event.ReplyToTimestampMS > 0 && strings.TrimSpace(event.ReplyToAuthor) != "" {
			var rErr error
			resolvedReply, rErr = w.resolveSignalReplyTargetRemoteID(
				ctx,
				accountID,
				conversation.ConversationID,
				remoteConversationID,
				remoteMessageID,
				reply,
				event.ReplyToAuthor,
				event.ReplyToTimestampMS,
			)
			if rErr != nil {
				return sqlite.MessageProjection{}, nil, rErr
			}
		}
		if resolvedReply != "" {
			replyToRemoteID = &resolvedReply
		}
	} else if existingSignalOutgoing != nil && existingSignalOutgoing.ReplyToRemoteID != nil {
		if preserved := strings.TrimSpace(*existingSignalOutgoing.ReplyToRemoteID); preserved != "" {
			replyToRemoteID = &preserved
		}
	} else if platform == bridge.PlatformSignal && direction == sqlite.MessageDirectionIncoming {
		if existingIn, getErr := w.messages.GetMessageByRemote(ctx, accountID, conversation.ConversationID, remoteMessageID); getErr == nil && existingIn.ReplyToRemoteID != nil {
			if preserved := strings.TrimSpace(*existingIn.ReplyToRemoteID); preserved != "" {
				replyToRemoteID = &preserved
			}
		} else if getErr != nil && !errors.Is(getErr, sqlite.ErrNotFound) {
			return sqlite.MessageProjection{}, nil, getErr
		}
	}
	attachments := make([]sqlite.MessageAttachment, 0, len(event.Attachments))
	for index, attachment := range event.Attachments {
		size := attachment.Size
		var lastError *string
		if report := strings.TrimSpace(attachment.TransportError); report != "" {
			note := sqlite.ReceiveAttachmentErrorPrefix + report
			lastError = &note
		}
		attachments = append(attachments, sqlite.MessageAttachment{
			RemoteID:  attachment.RemoteID,
			Ordinal:   int64(index),
			RemoteRef: attachment.RemoteRef,
			Filename:  attachment.Filename,
			MIME:      attachment.MIME,
			SizeBytes: &size,
			State:     "pending",
			LastError: lastError,
		})
	}

	return sqlite.MessageProjection{
		InboxID: inboxID,
		Message: sqlite.Message{
			MessageID:        v2keys.DeriveID("message", accountID, remoteConversationID+"\x1f"+remoteMessageID),
			ConversationID:   conversation.ConversationID,
			AccountID:        accountID,
			RemoteMessageID:  remoteMessageID,
			SenderIdentityID: senderIdentityID,
			Direction:        direction,
			Body:             event.Body,
			ReplyToRemoteID:  replyToRemoteID,
			State:            sqlite.MessageStateActive,
			OccurredAtMS:     occurredAtMS,
		},
		Attachments: attachments,
	}, nil, nil
}

func signalIdentityMetadataHasAlias(metadataJSON, candidate string) bool {
	metadataJSON = strings.TrimSpace(metadataJSON)
	candidate = strings.TrimSpace(candidate)
	if metadataJSON == "" || metadataJSON == "{}" || candidate == "" {
		return false
	}
	var payload struct {
		SignalAliases []string `json:"signal_aliases"`
	}
	if err := json.Unmarshal([]byte(metadataJSON), &payload); err != nil {
		return false
	}
	for _, alias := range payload.SignalAliases {
		if signallive.AddressesMatch(alias, candidate) {
			return true
		}
	}
	return false
}

func (w *Worker) signalRowOwnedBySender(identityID *string, senderRaw string) (bool, error) {
	if identityID == nil || strings.TrimSpace(*identityID) == "" || w.store == nil {
		return true, nil
	}
	identity, err := w.store.GetIdentity(strings.TrimSpace(*identityID))
	if errors.Is(err, sqlite.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if sender := strings.TrimSpace(senderRaw); sender != "" {
		if signallive.AddressesMatch(identity.CanonicalValue, sender) {
			return true, nil
		}
		if key, kerr := v2keys.IdentityKey(identity.AccountID, "signal", sender); kerr == nil {
			// Only an unambiguous verified bidirectional 1:1 E.164 <-> Signal
			// ACI alias pair may equate two distinct canonical values;
			// conflicting multi-aliases and distinct phones are separate owners.
			crossKind := (identity.Kind == sqlite.IdentityKind("e164") && key.Kind == "signal_aci") ||
				(identity.Kind == sqlite.IdentityKind("signal_aci") && key.Kind == "e164")
			if crossKind {
				hasCandidateEdge := signalIdentityMetadataHasAlias(identity.MetadataJSON, key.Canonical) ||
					signalIdentityMetadataHasAlias(identity.MetadataJSON, sender)
				if !hasCandidateEdge {
					senderIdentity, serr := w.store.GetIdentityByCanonical(
						identity.AccountID,
						sqlite.IdentityKind(key.Kind),
						key.Canonical,
					)
					if serr == nil && signalIdentityMetadataHasAlias(senderIdentity.MetadataJSON, identity.CanonicalValue) {
						hasCandidateEdge = true
					} else if serr != nil && !errors.Is(serr, sqlite.ErrNotFound) {
						return false, serr
					}
				}
				if hasCandidateEdge {
					peer, pErr := w.store.VerifiedSignalCrossKindAlias(identity.AccountID, identity.CanonicalValue)
					if pErr != nil {
						return false, pErr
					}
					return peer != "" && strings.EqualFold(peer, key.Canonical), nil
				}
			}
		}
		return false, nil
	}
	return identity.IsSelf, nil
}

func (w *Worker) signalSenderAliases(accountID, senderRaw string) ([]string, bool, error) {
	sender := strings.TrimSpace(senderRaw)
	if sender == "" {
		return nil, false, nil
	}
	candidates := []string{sender}
	addCandidate := func(val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		for _, existing := range candidates {
			if signallive.AddressesMatch(existing, val) {
				return
			}
		}
		candidates = append(candidates, val)
	}
	isSelf := false
	if w.store != nil {
		if key, kerr := v2keys.IdentityKey(accountID, "signal", sender); kerr == nil {
			needVerifiedAlias := false
			if ident, ierr := w.store.GetIdentityByCanonical(accountID, sqlite.IdentityKind(key.Kind), key.Canonical); ierr == nil {
				isSelf = ident.IsSelf
				if strings.Contains(ident.MetadataJSON, "signal_aliases") {
					needVerifiedAlias = true
				}
			} else if !errors.Is(ierr, sqlite.ErrNotFound) {
				return nil, false, ierr
			} else {
				needVerifiedAlias = true
			}
			selfIdents, serr := w.store.ListSelfIdentities(accountID)
			if serr != nil {
				return nil, false, serr
			}
			if !needVerifiedAlias && !isSelf {
				needVerifiedAlias = true
			}
			if !needVerifiedAlias {
				for _, selfIdent := range selfIdents {
					crossKind := (selfIdent.Kind == sqlite.IdentityKind("e164") && key.Kind == "signal_aci") ||
						(selfIdent.Kind == sqlite.IdentityKind("signal_aci") && key.Kind == "e164")
					if crossKind && (signalIdentityMetadataHasAlias(selfIdent.MetadataJSON, key.Canonical) ||
						signalIdentityMetadataHasAlias(selfIdent.MetadataJSON, sender)) {
						needVerifiedAlias = true
						break
					}
				}
			}
			// Expand ONLY a verified unambiguous bidirectional 1:1 cross-kind
			// alias so conflicting multi-aliases can never match another
			// account's composite row.
			if needVerifiedAlias {
				peer, pErr := w.store.VerifiedSignalCrossKindAlias(accountID, key.Canonical)
				if pErr != nil {
					return nil, false, pErr
				}
				if peer != "" {
					addCandidate(peer)
					if !isSelf {
						for _, selfIdent := range selfIdents {
							if strings.EqualFold(strings.TrimSpace(selfIdent.CanonicalValue), peer) {
								isSelf = true
								break
							}
						}
					}
				}
			}
		}
	}
	return candidates, isSelf, nil
}

// signalHasUniqueSelfClass reports whether candidateRaw belongs to the sole
// verified active self equivalence class on accountID, matching
// SignalAliasIndex.HasUniqueSelfClass so immediate ingestion never attributes
// unproven senderless numeric/local-alias rows across unrelated active self
// accounts.
func (w *Worker) signalHasUniqueSelfClass(ctx context.Context, accountID, candidateRaw string) (bool, error) {
	candidate := strings.TrimSpace(candidateRaw)
	if w == nil || w.store == nil || candidate == "" {
		return false, nil
	}
	norm := candidate
	if key, err := v2keys.IdentityKey(accountID, "signal", candidate); err == nil && strings.TrimSpace(key.Canonical) != "" {
		norm = strings.TrimSpace(key.Canonical)
	}
	selfIdents, err := w.store.ListSelfIdentities(accountID)
	if err != nil {
		return false, err
	}
	if len(selfIdents) == 0 {
		return false, nil
	}
	if len(selfIdents) == 1 && strings.EqualFold(strings.TrimSpace(selfIdents[0].CanonicalValue), norm) {
		return true, nil
	}
	aliasIdx, err := w.store.LoadSignalAliasIndex(ctx, accountID)
	if err != nil {
		return false, err
	}
	return aliasIdx.HasUniqueSelfClass(norm), nil
}

func (w *Worker) signalOutgoingRemoteID(
	ctx context.Context,
	accountID string,
	conversationID string,
	remoteConversationID string,
	remoteMessageID string,
	senderRaw string,
) (string, *sqlite.Message, error) {
	timestamp, err := strconv.ParseInt(remoteMessageID, 10, 64)
	if err != nil || timestamp <= 0 || strconv.FormatInt(timestamp, 10) != remoteMessageID {
		if existing, getErr := w.messages.GetMessageByRemote(ctx, accountID, conversationID, remoteMessageID); getErr == nil {
			return remoteMessageID, &existing, nil
		} else if errors.Is(getErr, sqlite.ErrNotFound) {
			return remoteMessageID, nil, nil
		} else {
			return "", nil, getErr
		}
	}
	sender := strings.TrimSpace(senderRaw)
	var expectedFallbackID string
	fallbackOccupiedByOther := false
	allowSenderlessClaim := true
	if sender != "" {
		expectedFallbackID = remoteMessageID + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, sender, timestamp)
		senderCandidates, senderIsSelf, aliasErr := w.signalSenderAliases(accountID, sender)
		if aliasErr != nil {
			return "", nil, aliasErr
		}
		// Require positive ownership before allowing a stale/displaced account
		// to claim a senderless outgoing outbox or Desktop row, while always
		// allowing the positively established active self account (unless
		// explicitly displaced by a pinned connected account) to claim its own
		// senderless row even during startup recovery of older frames.
		if w.isDisplacedByPinnedSignalAccount(accountID, sender) {
			allowSenderlessClaim = false
		} else if senderIsSelf {
			uniqueClass, uErr := w.signalHasUniqueSelfClass(ctx, accountID, sender)
			if uErr != nil {
				return "", nil, uErr
			}
			allowSenderlessClaim = uniqueClass
		} else {
			if !w.canReconcileSignalSelf(accountID, sender, 0) {
				allowSenderlessClaim = false
			} else if w.store != nil {
				selfIdents, sErr := w.store.ListSelfIdentities(accountID)
				if sErr != nil {
					return "", nil, sErr
				}
				if len(selfIdents) > 0 {
					allowSenderlessClaim = false
				}
			}
		}
		var ownedFallbacks []sqlite.Message
		seenFallback := map[string]bool{}
		for _, candidate := range senderCandidates {
			spellings := []string{candidate}
			if lower := strings.ToLower(candidate); lower != candidate {
				spellings = append(spellings, lower)
			}
			if upper := strings.ToUpper(candidate); upper != candidate {
				spellings = append(spellings, upper)
			}
			for _, seed := range spellings {
				candidateFallbackID := remoteMessageID + ":" + v2keys.SignalIncomingSourceID(remoteConversationID, seed, timestamp)
				if seenFallback[candidateFallbackID] {
					continue
				}
				seenFallback[candidateFallbackID] = true
				if fallback, ferr := w.messages.GetMessageByRemote(ctx, accountID, conversationID, candidateFallbackID); ferr == nil {
					owned, oerr := w.signalRowOwnedBySender(fallback.SenderIdentityID, sender)
					if oerr != nil {
						return "", nil, oerr
					}
					if fallback.Direction == sqlite.MessageDirectionOutgoing && owned {
						ownedFallbacks = append(ownedFallbacks, fallback)
					} else if candidateFallbackID == expectedFallbackID {
						fallbackOccupiedByOther = true
					}
				} else if !errors.Is(ferr, sqlite.ErrNotFound) {
					return "", nil, ferr
				}
			}
		}
		if len(ownedFallbacks) == 1 {
			return ownedFallbacks[0].RemoteMessageID, &ownedFallbacks[0], nil
		}
		if len(ownedFallbacks) > 1 {
			return "", nil, fmt.Errorf("ambiguous signal outgoing fallback rows for %s at %d", sender, timestamp)
		}
	}
	displacedNumeric := false
	if existing, getErr := w.messages.GetMessageByRemote(ctx, accountID, conversationID, remoteMessageID); getErr == nil {
		hasPositiveSender := existing.SenderIdentityID != nil && strings.TrimSpace(*existing.SenderIdentityID) != ""
		if existing.Direction == sqlite.MessageDirectionOutgoing && (hasPositiveSender || allowSenderlessClaim) {
			owned, derr := w.signalRowOwnedBySender(existing.SenderIdentityID, sender)
			if derr != nil {
				return "", nil, derr
			}
			if owned {
				return remoteMessageID, &existing, nil
			}
		}
		displacedNumeric = true
	} else if !errors.Is(getErr, sqlite.ErrNotFound) {
		return "", nil, getErr
	}
	alias := v2keys.SignalLocalAlias(remoteConversationID, timestamp)
	if aliased, aerr := w.messages.GetMessageByRemote(ctx, accountID, conversationID, alias); aerr == nil {
		// Require outgoing direction on all outgoing candidates, and when the
		// numeric row at this timestamp had an ownership/direction conflict or
		// the sender is displaced, require positive sender ownership before
		// reusing a local alias so a senderless row is never overwritten.
		hasPositiveSender := aliased.SenderIdentityID != nil && strings.TrimSpace(*aliased.SenderIdentityID) != ""
		if aliased.Direction == sqlite.MessageDirectionOutgoing && (hasPositiveSender || (!displacedNumeric && allowSenderlessClaim)) {
			owned, derr := w.signalRowOwnedBySender(aliased.SenderIdentityID, sender)
			if derr != nil {
				return "", nil, derr
			}
			if owned {
				return alias, &aliased, nil
			}
		}
		displacedNumeric = true
	} else if !errors.Is(aerr, sqlite.ErrNotFound) {
		return "", nil, aerr
	}
	if displacedNumeric {
		if expectedFallbackID != "" && !fallbackOccupiedByOther {
			return expectedFallbackID, nil, nil
		}
		if fallbackOccupiedByOther {
			return "", nil, fmt.Errorf("signal outgoing fallback %q occupied by another account", expectedFallbackID)
		}
		return alias, nil, nil
	}
	return remoteMessageID, nil, nil
}

func (w *Worker) advanceReadCursor(
	ctx context.Context,
	accountID string,
	platform bridge.Platform,
	event bridge.ReceiptEvent,
) (bool, error) {
	conversation, _, err := w.existingConversation(accountID, platform, event.RemoteConversationID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	device, err := w.store.GetLocalInstallationDevice(ctx, accountID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var lastReadMessageID *string
	for index := len(event.RemoteMessageIDs) - 1; index >= 0; index-- {
		remoteID := strings.TrimSpace(event.RemoteMessageIDs[index])
		if remoteID == "" {
			continue
		}
		message, getErr := w.messages.GetMessageByRemote(
			ctx,
			accountID,
			conversation.ConversationID,
			remoteID,
		)
		if errors.Is(getErr, sqlite.ErrNotFound) {
			break
		}
		if getErr != nil {
			return false, getErr
		}
		lastReadMessageID = &message.MessageID
		break
	}
	readAtMS := event.OccurredAt.UnixMilli()
	if readAtMS <= 0 {
		return false, fmt.Errorf("receipt occurrence time is not positive")
	}
	updatedAtMS, err := w.nowMS()
	if err != nil {
		return false, err
	}
	if err := w.store.UpsertReadCursor(sqlite.ReadCursor{
		AccountID:         accountID,
		DeviceID:          device.DeviceID,
		ConversationID:    conversation.ConversationID,
		LastReadMessageID: lastReadMessageID,
		LastReadAtMS:      readAtMS,
		UpdatedAtMS:       updatedAtMS,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (w *Worker) nowMS() (int64, error) {
	nowMS := w.now().UnixMilli()
	if nowMS <= 0 {
		return 0, fmt.Errorf("ingest worker clock is not positive")
	}
	return nowMS, nil
}

func conversationKind(value string, fallback sqlite.ConversationKind) (sqlite.ConversationKind, error) {
	switch kind := sqlite.ConversationKind(strings.TrimSpace(value)); kind {
	case "":
		return fallback, nil
	case sqlite.ConversationKindDirect,
		sqlite.ConversationKindGroup,
		sqlite.ConversationKindBroadcast,
		sqlite.ConversationKindSystem:
		return kind, nil
	default:
		return "", fmt.Errorf("invalid conversation kind %q", value)
	}
}

func participantRole(value string) (sqlite.ParticipantRole, error) {
	switch role := sqlite.ParticipantRole(strings.TrimSpace(value)); role {
	case "", sqlite.ParticipantRoleMember:
		return sqlite.ParticipantRoleMember, nil
	case sqlite.ParticipantRoleAdmin, sqlite.ParticipantRoleOwner, sqlite.ParticipantRoleUnknown:
		return role, nil
	default:
		return "", fmt.Errorf("invalid participant role %q", value)
	}
}

func messageDirection(value string) (sqlite.MessageDirection, error) {
	switch direction := sqlite.MessageDirection(strings.TrimSpace(value)); direction {
	case sqlite.MessageDirectionIncoming, sqlite.MessageDirectionOutgoing:
		return direction, nil
	default:
		return "", fmt.Errorf("invalid message direction %q", value)
	}
}

func optionalTrimmed(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}
