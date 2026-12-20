package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	googleadapter "github.com/maxghenis/openmessage/internal/bridgeadapters/google"
	signaladapter "github.com/maxghenis/openmessage/internal/bridgeadapters/signal"
	whatsappadapter "github.com/maxghenis/openmessage/internal/bridgeadapters/whatsapp"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/dataversion"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

type v2StackDeps struct {
	Logger  zerolog.Logger
	DataDir string

	// These concrete adapter pointer types are a compile-time fence: metadata-only
	// adapters from bridgeadapters/legacy.go cannot be registered for dispatch.
	Google   *googleadapter.Adapter
	WhatsApp *whatsappadapter.Adapter
	Signal   *signaladapter.Adapter
}

type v2Stack struct {
	Store    *sqlite.Store
	Blobs    *blob.BlobStore
	Registry *bridge.AccountRegistry
	Service  *messaging.MessageService
	Media    *media.Service
	Sink     *ingest.Sink
	Counters *ingest.Counters

	outbox    *sqlite.OutboxRepository
	worker    *ingest.Worker
	storePath string
	logger    zerolog.Logger
	// notifierFallbackInterval overrides the primary notifier's fallback
	// period when positive; tests shorten it.
	notifierFallbackInterval time.Duration

	registerMu           sync.Mutex
	signalActiveMu       sync.Mutex
	signalActiveAccounts map[string]string
}

func v2SendEnabled() bool {
	return v2FlagEnabled("OPENMESSAGES_V2_SEND")
}

func v2IngestEnabled() bool {
	return v2FlagEnabled("OPENMESSAGES_V2_INGEST")
}

func v2PrimaryEnabled() bool {
	return v2FlagEnabled("OPENMESSAGES_V2_PRIMARY")
}

func v2FlagEnabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

type v2RuntimeMode struct {
	Primary bool
	Send    bool
	Ingest  bool
}

func resolveV2RuntimeMode(isDemo bool, dataDir string) (v2RuntimeMode, error) {
	mode := v2RuntimeMode{
		Primary: v2PrimaryEnabled(),
		Send:    v2SendEnabled(),
		Ingest:  v2IngestEnabled(),
	}
	if !mode.Primary {
		return mode, nil
	}
	if isDemo {
		return v2RuntimeMode{}, errors.New("OPENMESSAGES_V2_PRIMARY is not available in demo mode")
	}
	if v2FlagExplicitlyDisabled("OPENMESSAGES_V2_SEND") ||
		v2FlagExplicitlyDisabled("OPENMESSAGES_V2_INGEST") {
		return v2RuntimeMode{}, errors.New("OPENMESSAGES_V2_PRIMARY requires v2 send and ingest; unset OPENMESSAGES_V2_SEND=0/OPENMESSAGES_V2_INGEST=0")
	}

	storePath := filepath.Join(dataDir, "v2", "store.sqlite3")
	info, err := os.Stat(storePath)
	if err != nil {
		if os.IsNotExist(err) {
			return v2RuntimeMode{}, fmt.Errorf("v2-primary selected but no migrated store at %s; run: openmessage migrate", storePath)
		}
		return v2RuntimeMode{}, fmt.Errorf("v2-primary selected but cannot access migrated store at %s: %w", storePath, err)
	}
	if !info.Mode().IsRegular() {
		return v2RuntimeMode{}, fmt.Errorf("v2-primary selected but no migrated store at %s; run: openmessage migrate", storePath)
	}

	mode.Send = true
	mode.Ingest = true
	return mode, nil
}

func v2FlagExplicitlyDisabled(name string) bool {
	value, ok := os.LookupEnv(name)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "no", "off":
		return true
	default:
		return false
	}
}

func shouldStartLegacyScheduler(v2Primary bool) bool {
	return !v2Primary
}

func startLegacyScheduler(v2Primary bool, start func()) {
	if shouldStartLegacyScheduler(v2Primary) && start != nil {
		start()
	}
}

type v2LiveAccountSpec struct {
	bridgeKey   string
	displayName string
}

func liveAccountSpec(platform bridge.Platform) (v2LiveAccountSpec, error) {
	switch platform {
	case bridge.PlatformGoogle:
		return v2LiveAccountSpec{bridgeKey: "google_messages", displayName: "Google Messages"}, nil
	case bridge.PlatformWhatsApp:
		return v2LiveAccountSpec{bridgeKey: "whatsmeow", displayName: "WhatsApp"}, nil
	case bridge.PlatformSignal:
		return v2LiveAccountSpec{bridgeKey: "signal_cli", displayName: "Signal"}, nil
	default:
		return v2LiveAccountSpec{}, fmt.Errorf("unsupported live account platform %q", platform)
	}
}

// RegisterAdapter query-first bootstraps the adapter's account row, then adds
// the adapter to the dispatch registry. Existing account metadata is preserved
// verbatim. Registration is serialized so the validity/duplicate preflight
// makes the final Register deterministic for concrete adapters.
func (s *v2Stack) RegisterAdapter(adapter bridge.Adapter) error {
	if s == nil || s.Store == nil || s.Registry == nil {
		return fmt.Errorf("register v2 adapter: stack is incomplete")
	}

	s.registerMu.Lock()
	defer s.registerMu.Unlock()

	probe := bridge.NewRegistry()
	if err := probe.Register(adapter); err != nil {
		return fmt.Errorf("register v2 adapter: %w", err)
	}
	accountID := adapter.AccountID()
	platform := adapter.Platform()
	if _, exists := s.Registry.Snapshot(accountID); exists {
		return fmt.Errorf("register v2 adapter: %w: %q", bridge.ErrAccountAlreadyExists, accountID)
	}
	spec, err := liveAccountSpec(platform)
	if err != nil {
		return fmt.Errorf("register v2 adapter %q: %w", accountID, err)
	}

	if _, err := s.Store.GetAccount(accountID); err != nil {
		if !errors.Is(err, sqlite.ErrNotFound) {
			return fmt.Errorf("register v2 adapter %q: load account: %w", accountID, err)
		}
		nowMS := time.Now().UnixMilli()
		if err := s.Store.UpsertAccount(sqlite.Account{
			AccountID:   accountID,
			BridgeKey:   spec.bridgeKey,
			DisplayName: spec.displayName,
			Mode:        sqlite.AccountModeLive,
			Enabled:     true,
			ConfigJSON:  "{}",
			CreatedAtMS: nowMS,
			UpdatedAtMS: nowMS,
		}); err != nil {
			return fmt.Errorf("register v2 adapter %q: bootstrap account: %w", accountID, err)
		}
	}
	if err := s.Registry.Register(adapter); err != nil {
		return fmt.Errorf("register v2 adapter %q after preflight: %w", accountID, err)
	}
	if observable, ok := adapter.(interface {
		SetActiveAccountObserver(func(accountID, connectedAccount string) error) error
	}); ok && platform == bridge.PlatformSignal {
		if err := observable.SetActiveAccountObserver(func(acctID, connectedAccount string) error {
			if err := s.Store.ReconcileActiveSignalSelf(acctID, connectedAccount); err != nil {
				return err
			}
			s.signalActiveMu.Lock()
			w := s.worker
			if s.signalActiveAccounts == nil {
				s.signalActiveAccounts = map[string]string{}
			}
			s.signalActiveAccounts[acctID] = connectedAccount
			s.signalActiveMu.Unlock()
			if w != nil {
				w.SetActiveSignalAccount(acctID, connectedAccount)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("register v2 adapter %q: reconcile active Signal self: %w", accountID, err)
		}
	}
	return nil
}

func newV2Stack(deps v2StackDeps) (_ *v2Stack, resultErr error) {
	v2Dir := filepath.Join(deps.DataDir, "v2")
	if err := os.MkdirAll(v2Dir, 0o700); err != nil {
		return nil, fmt.Errorf("configure v2 stack: create data directory %q: %w", v2Dir, err)
	}

	storePath := filepath.Join(v2Dir, "store.sqlite3")
	store, err := sqlite.Open(storePath)
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: open store %q: %w", storePath, err)
	}
	closeStore := true
	defer func() {
		if !closeStore {
			return
		}
		if err := store.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close v2 store after configuration failure: %w", err))
		}
	}()

	blobPath := filepath.Join(v2Dir, "blobs")
	blobs, err := blob.New(blobPath)
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create blob store %q: %w", blobPath, err)
	}

	stack := &v2Stack{
		Store:     store,
		Blobs:     blobs,
		Registry:  bridge.NewRegistry(),
		storePath: storePath,
		logger:    deps.Logger,
	}
	if deps.Google != nil {
		if err := stack.RegisterAdapter(deps.Google); err != nil {
			return nil, fmt.Errorf("configure v2 stack: register Google adapter: %w", err)
		}
	}
	if deps.WhatsApp != nil {
		if err := stack.RegisterAdapter(deps.WhatsApp); err != nil {
			return nil, fmt.Errorf("configure v2 stack: register WhatsApp adapter: %w", err)
		}
	}
	if deps.Signal != nil {
		if err := stack.RegisterAdapter(deps.Signal); err != nil {
			return nil, fmt.Errorf("configure v2 stack: register Signal adapter: %w", err)
		}
	}

	clock := messaging.SystemClock{}
	service, err := messaging.NewMessageService(
		store,
		stack.Registry,
		blobs,
		clock,
		messaging.CryptoIDSource{},
	)
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create message service: %w", err)
	}
	messages, err := sqlite.NewMessageRepository(store, clock.Now)
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create ingest message repository: %w", err)
	}
	reactions, err := sqlite.NewReactionRepository(store, clock.Now)
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create ingest reaction repository: %w", err)
	}
	counters := &ingest.Counters{}
	worker, err := ingest.NewWorker(ingest.WorkerConfig{
		Store:        store,
		Messages:     messages,
		Reactions:    reactions,
		EchoObserver: service,
		Counters:     counters,
		Logger:       deps.Logger,
		Decoders: []ingest.DecoderRegistration{
			{
				Codec:    ingest.GoogleCodec,
				Platform: bridge.PlatformGoogle,
				Decoder:  ingest.NewGoogleDecoder(counters),
			},
			{
				// Catch-up history: same envelope, insert-only semantics, and a
				// codec the live-delivery monitors do not count.
				Codec:    ingest.GoogleHistoryCodec,
				Platform: bridge.PlatformGoogle,
				Decoder:  ingest.NewGoogleDecoder(counters),
				History:  true,
			},
			ingest.NewWhatsAppDecoderRegistration(),
			{
				Codec:    ingest.SignalJSONRPCCodec,
				Platform: bridge.PlatformSignal,
				Decoder:  ingest.NewSignalDecoder(),
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create ingest worker: %w", err)
	}
	sink, err := ingest.NewSink(ingest.SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create ingest sink: %w", err)
	}
	outbox, err := sqlite.NewOutboxRepository(store, clock.Now)
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create projector outbox: %w", err)
	}
	mediaService, err := media.NewService(store, stack.Registry, blobs, clock)
	if err != nil {
		return nil, fmt.Errorf("configure v2 stack: create media service: %w", err)
	}

	closeStore = false
	stack.Service = service
	stack.Media = mediaService
	stack.Sink = sink
	stack.Counters = counters
	stack.outbox = outbox
	stack.signalActiveMu.Lock()
	stack.worker = worker
	for acctID, connected := range stack.signalActiveAccounts {
		worker.SetActiveSignalAccount(acctID, connected)
	}
	stack.signalActiveMu.Unlock()
	return stack, nil
}

type namedRevisionProbe struct {
	name string
	*dataversion.Probe
}

// primaryNotifierProbes watches every store the v2-primary web client reads.
// The notifier's sources cover sends and ingest; these probes catch every
// other commit, from this process or another, so its fallback tick publishes
// only when something committed. The v2 store holds conversations, messages
// and the outbox. Drafts still live in the legacy store, and the draft_message
// MCP tool writes them there without publishing, usually from an MCP client
// process.
func (s *v2Stack) primaryNotifierProbes(legacy *db.Store) []namedRevisionProbe {
	v2Path := s.storePath
	if s.Store != nil {
		if opened := s.Store.Path(); opened != "" {
			v2Path = opened
		}
	}
	probes := []namedRevisionProbe{{name: "v2", Probe: dataversion.New(v2Path)}}
	if legacy != nil {
		if path := legacy.Path(); path != "" && path != ":memory:" {
			probes = append(probes, namedRevisionProbe{name: "legacy", Probe: dataversion.New(path)})
		}
	}
	return probes
}

func (s *v2Stack) Start(
	ctx context.Context,
	legacy *db.Store,
	events v2wire.EventPublisher,
	v2Primary bool,
) (stop func()) {
	runCtx, cancel := context.WithCancel(ctx)

	var runWG sync.WaitGroup
	runnerCount := 2
	if !v2Primary {
		runnerCount++
	}
	if v2Primary {
		runnerCount++
	}
	runWG.Add(runnerCount)
	// Repair direct conversations that message-frame projection minted without
	// participants (#155) before any reader can observe them nameless. Additive
	// and idempotent, so it is safe on every start; the daemon owns it, exactly
	// like the legacy startup repair sweeps.
	if report, err := s.worker.BackfillDirectParticipants(); err != nil {
		s.logger.Warn().Err(err).Msg("Failed to backfill direct-conversation participants")
	} else if report.Linked > 0 || report.Unresolved > 0 {
		s.logger.Info().
			Int("scanned", report.Scanned).
			Int("linked", report.Linked).
			Int("unresolved", report.Unresolved).
			Msg("Backfilled participants for direct conversations missing them")
	}
	// Merge Google echo rows that projected beside their sent message because
	// the phone echoed it without its TmpID. Runs before the worker and the
	// dispatcher start, so nothing races it; idempotent, so safe on every
	// start. Only on v2-primary: a merge stamps the send's outbox row as
	// updated now, and the legacy projector would re-mirror weeks-old sends
	// with that time.
	if v2Primary {
		report, err := s.Service.RepairUncorrelatedEchoDuplicates(runCtx)
		if err != nil {
			s.logger.Warn().Err(err).Int("failed_groups", report.Failed).Msg("Some Google echo duplicates could not be merged")
		}
		if report.Merged > 0 {
			s.logger.Info().
				Int("groups", report.Groups).
				Int("merged", report.Merged).
				Msg("Merged Google echo duplicates into their sent messages")
		}
	}
	if !v2Primary && legacy != nil {
		s.Service.SetReplyAliasResolver(v2wire.NewLegacyReplyAliasResolver(legacy, s.Store))
	}
	go func() {
		defer runWG.Done()
		if err := s.worker.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Error().Err(err).Msg("V2 ingest worker stopped")
		}
	}()
	// Run retries a failed pass on its own and returns only on shutdown; the
	// hook puts each failure in the log (and /api/status v2_dispatch counts
	// them).
	s.Service.OnPassFailure(func(err error, pass messaging.FailedDispatchPass) {
		s.logger.Error().Err(err).
			Int64("consecutive", pass.Consecutive).
			Int64("retry_at_ms", pass.RetryAtMS).
			Msg("V2 message dispatch pass failed; retrying")
	})
	// The store sets aside a due row whose lease fails on the row itself, to
	// retry, and the rows behind it still send; the hook logs each such row
	// (and /api/status v2_dispatch counts each failed lease). When the store
	// cannot set the row aside either, its pass fails too, and the hook above
	// logs that.
	s.Service.OnLeaseFailure(func(lease messaging.FailedLease) {
		if lease.SetAsideError != "" {
			s.logger.Error().
				Str("outbox_id", lease.OutboxID).
				Str("error", lease.Error).
				Str("set_aside_error", lease.SetAsideError).
				Msg("Failed to lease V2 outbox item or set it aside; sending the rest")
			return
		}
		s.logger.Warn().
			Str("outbox_id", lease.OutboxID).
			Str("error", lease.Error).
			Int64("retry_at_ms", lease.RetryAtMS).
			Msg("Failed to lease V2 outbox item; set it aside to retry")
	})
	// The store leaves an expired lease whose recovery fails on the row itself
	// as it was, still dispatching, so nothing sends it, and recovers the
	// others; the pass goes on to send. The hook logs each such failure (and
	// /api/status v2_dispatch counts it). Every pass tries the row again.
	s.Service.OnRecoveryFailure(func(recovery messaging.FailedRecovery) {
		s.logger.Error().
			Str("outbox_id", recovery.OutboxID).
			Str("error", recovery.Error).
			Bool("transport_called", recovery.TransportCalled).
			Msg("Failed to recover expired lease of V2 outbox item; retrying it next pass")
	})
	go func() {
		defer runWG.Done()
		if err := s.Service.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Error().Err(err).Msg("V2 message dispatcher stopped")
		}
	}()
	if !v2Primary {
		projector := &v2wire.Projector{
			V2Store: s.Store,
			Outbox:  s.outbox,
			Legacy:  legacy,
			Blobs:   s.Blobs,
			Events:  events,
			Service: s.Service,
			Logger:  s.logger,
		}
		go func() {
			defer runWG.Done()
			if err := projector.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				s.logger.Error().Err(err).Msg("V2 legacy projector stopped")
			}
		}()
	}
	if v2Primary {
		probes := s.primaryNotifierProbes(legacy)
		revisions := make([]v2wire.PrimaryNotifierRevision, 0, len(probes))
		for _, probe := range probes {
			revisions = append(revisions, v2wire.PrimaryNotifierRevision{Name: probe.name, Read: probe.Read})
		}
		notifier := &v2wire.PrimaryNotifier{
			Sources: []func() <-chan struct{}{
				s.Service.Changes,
				s.worker.Changes,
			},
			Revisions:        revisions,
			Events:           events,
			Logger:           s.logger,
			FallbackInterval: s.notifierFallbackInterval,
		}
		go func() {
			defer runWG.Done()
			defer func() {
				for _, probe := range probes {
					if err := probe.Close(); err != nil {
						s.logger.Warn().Err(err).Str("store", probe.name).Msg("Failed to close store revision probe")
					}
				}
			}()
			if err := notifier.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				s.logger.Error().Err(err).Msg("V2 primary notifier stopped")
			}
		}()
	}

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			cancel()
			runWG.Wait()
			if err := s.Store.Close(); err != nil {
				s.logger.Warn().Err(err).Msg("Failed to close v2 message store")
			}
		})
	}
}
