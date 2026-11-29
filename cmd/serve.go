package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/rs/zerolog"
	"golang.org/x/term"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	googleadapter "github.com/maxghenis/openmessage/internal/bridgeadapters/google"
	signaladapter "github.com/maxghenis/openmessage/internal/bridgeadapters/signal"
	whatsappadapter "github.com/maxghenis/openmessage/internal/bridgeadapters/whatsapp"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/freshness"
	"github.com/maxghenis/openmessage/internal/googlecookies"
	"github.com/maxghenis/openmessage/internal/importer"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/localapi"
	"github.com/maxghenis/openmessage/internal/notify"
	"github.com/maxghenis/openmessage/internal/readsource"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/telemetry"
	"github.com/maxghenis/openmessage/internal/tools"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/web"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

type serveOptions struct {
	demo     bool
	web      bool
	mcpSSE   bool
	mcpStdio bool

	// transportsSet/transportsOn record an explicit --transports or
	// --no-transports override. When unset, transports follow the serve
	// shape: any daemon-like shape runs them, the MCP-stdio-only client
	// shape does not.
	transportsSet bool
	transportsOn  bool
}

// mcpClientShape reports the per-session MCP spawn shape: stdio as the only
// enabled transport. Claude and other MCP hosts spawn one such process per
// session, so this shape must never own live platform connections — a second
// process holding the same WhatsApp device credentials or signal-cli account
// logs the real daemon out ("401: logged out from another device").
func (o serveOptions) mcpClientShape() bool {
	return o.mcpStdio && !o.web && !o.mcpSSE
}

// transportsEnabled reports whether this process may start transport
// supervisors and the other daemon-only subsystems (v2 dispatcher, sync
// loops, scheduler, telemetry).
func (o serveOptions) transportsEnabled() bool {
	if o.transportsSet {
		return o.transportsOn
	}
	return !o.mcpClientShape()
}

func mcpV2Dependencies(stack *v2Stack) []*tools.V2Dependencies {
	if stack == nil {
		return nil
	}
	return []*tools.V2Dependencies{{
		Enabled:  true,
		Service:  stack.Service,
		V2Store:  stack.Store,
		Registry: stack.Registry,
		Media:    stack.Media,
	}}
}

func v2SendWebOptions(stack *v2Stack, enabled bool) *web.V2Options {
	if stack == nil || !enabled {
		return nil
	}
	return &web.V2Options{
		Service:  stack.Service,
		Media:    stack.Media,
		V2Store:  stack.Store,
		Blobs:    stack.Blobs,
		Registry: stack.Registry,
	}
}

// freshnessActivitySource picks the clock /api/status judges platform silence
// by, following where readers get their messages. On a v2-primary daemon that
// is the v2 inbox, where transport events land before decoding. Otherwise
// readers use the legacy store, which also takes rows that never pass through
// the inbox (backfills, desktop imports), so its incoming-message timestamps
// are the clock.
func freshnessActivitySource(stack *v2Stack, legacy *db.Store, v2Primary bool) freshness.ActivitySource {
	if v2Primary && stack != nil && stack.Store != nil {
		return freshness.NewInboxActivity(stack.Store, map[string]string{
			ingest.GoogleCodec:        "google",
			whatsapplive.IngressCodec: "whatsapp",
			ingest.SignalJSONRPCCodec: "signal",
		})
	}
	if legacy != nil {
		return freshness.NewMessageActivity(legacy, freshnessPlatformByStorage)
	}
	return nil
}

// freshnessPlatformByStorage maps stored message platforms to the status
// platform keys freshness reports under. Google Messages stores SMS and RCS;
// imports (gchat, imessage) have no live transport and no key.
var freshnessPlatformByStorage = map[string]string{
	"sms":      "google",
	"rcs":      "google",
	"whatsapp": "whatsapp",
	"signal":   "signal",
}

// googleSMSPathMonitor judges whether carrier SMS has stopped reaching the
// phone while RCS flows. Only the v2 inbox keeps the protobuf type that tells
// SMS from RCS, and only v2 ingest writes it, so without both there is
// nothing to judge.
func googleSMSPathMonitor(stack *v2Stack, ingestEnabled bool) *freshness.SMSPathMonitor {
	if stack == nil || stack.Store == nil || !ingestEnabled {
		return nil
	}
	return freshness.NewSMSPathMonitor(ingest.GoogleSMSPathLoader(stack.Store))
}

func v2IngestCountersProvider(stack *v2Stack) func() map[string]ingest.CounterSnapshot {
	if stack == nil {
		return nil
	}
	return func() map[string]ingest.CounterSnapshot {
		return stack.Counters.PerAccount()
	}
}

// buildVersion is the version string baked in at build time. SetVersion is
// called from main() with the value of main.version (set via -ldflags).
var buildVersion = "dev"

// SetVersion records the build-time version string for use in telemetry, MCP
// server identification, etc.
func SetVersion(v string) {
	if v != "" {
		buildVersion = v
	}
}

// Version returns the build-time version string. Defaults to "dev".
func Version() string {
	return buildVersion
}

func RunServe(logger zerolog.Logger, args ...string) error {
	previousUmask := syscall.Umask(0o077)
	defer syscall.Umask(previousUmask)

	opts, err := parseServeOptions(args)
	if err != nil {
		return err
	}
	restoreEnv := configureServeEnv(opts)
	defer restoreEnv()

	isDemo := app.DemoMode()

	// The MCP-stdio-only shape serves one Claude/MCP session and must never
	// run its own transport stack: it would connect with the same WhatsApp
	// device credentials and signal-cli account as the real daemon and log
	// it out. It becomes a transportless client of the running app instead.
	// Demo mode keeps the legacy path (it never starts transports anyway),
	// and --transports explicitly opts a standalone stdio deployment back in.
	if !isDemo && opts.mcpClientShape() && !opts.transportsEnabled() {
		return runServeMCPClient(logger, opts)
	}
	transports := opts.transportsEnabled()

	v2Mode, err := resolveV2RuntimeMode(isDemo, app.DefaultDataDir())
	if err != nil {
		return err
	}
	v2Primary := v2Mode.Primary
	v2Send := v2Mode.Send
	v2Ingest := v2Mode.Ingest

	a, err := app.New(logger)
	if err != nil {
		return fmt.Errorf("init app: %w", err)
	}
	defer a.Close()

	interactiveTerminal := term.IsTerminal(int(os.Stdin.Fd()))
	port := os.Getenv("OPENMESSAGES_PORT")
	if port == "" {
		port = "7007"
	}
	host := os.Getenv("OPENMESSAGES_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	listenAddr := net.JoinHostPort(host, port)
	baseURL := "http://" + net.JoinHostPort(publicHost(host), port)

	events := web.NewEventBroker()
	isConnected := func() bool {
		if isDemo {
			return true
		}
		return a.AnyConnected()
	}
	publishOverallStatus := func() {
		events.PublishStatus(isConnected())
	}
	a.OnConversationsChange = events.PublishConversations
	a.OnMessagesChange = events.PublishMessages
	a.OnStatusChange = func(bool) { publishOverallStatus() }
	a.OnTypingChange = events.PublishTyping
	a.OnWhatsAppStatusChange = func() {
		publishOverallStatus()
	}
	a.OnSignalStatusChange = func() {
		publishOverallStatus()
	}
	identityName := app.LocalIdentityName()
	macNotifier := notify.NewMacOSNotifier(logger, macOSNotificationsEnabled(interactiveTerminal), baseURL, a.Store, identityName)
	if macNotifier.Enabled() {
		logger.Info().Msg("Native macOS notifications enabled for fresh inbound messages")
	}
	a.OnIncomingMessage = macNotifier.NotifyIncomingMessage

	var googleLifecycle *googleadapter.Adapter
	var googleSupervisor *bridge.Supervisor
	var googleControl *googleSupervisorControl
	var whatsappLifecycle *whatsappadapter.Adapter
	var whatsappSupervisor *bridge.Supervisor
	var whatsappControl *whatsappSupervisorControl
	var signalLifecycle *signaladapter.Adapter
	var signalControl *signalSupervisorControl
	var stack *v2Stack
	var stopV2Stack func()

	// Google has one lifecycle owner. Transient retry, liveness probes,
	// credential repair, and terminal parking all flow through this supervisor;
	// the legacy Connected flag remains a UI projection only.
	if !isDemo && transports {
		googleLifecycle = googleadapter.New(googleAccountID, a, canRefreshGoogleCookies)
		a.SetGoogleLifecycleNotifier(googleLifecycle)
		if v2Send || v2Ingest {
			stack, err = newV2Stack(v2StackDeps{
				Logger:  logger,
				DataDir: a.DataDir,
				Google:  googleLifecycle,
			})
			if err != nil {
				return fmt.Errorf("init v2 stack: %w", err)
			}
			stopV2Stack = func() {
				if err := stack.Store.Close(); err != nil {
					logger.Warn().Err(err).Msg("Failed to close unstarted v2 message store")
				}
			}
			defer func() { stopV2Stack() }()
		} else {
			logger.Info().Msg("V2 stack disabled (flags off)")
		}
		// Pull health compares empty Google pulls against what readers see;
		// install the count before the supervisor can start a backfill.
		installGooglePullCounter(a, v2Primary, stack)
		repairer := newGoogleCredentialRepairer(
			a.SessionPath,
			canRefreshGoogleCookies,
			refreshGoogleSessionCookies,
			a.FlagGoogleNeedsRepair,
			a.ClearGoogleRepairFlag,
			logger,
		)
		// Paced repairs are the fast-cookie-revocation signal; publish the count
		// so /api/status and get_status show churn instead of it being silent.
		a.SetGoogleRepairPaceCounter(repairer.PacedRepairCount)
		newGoogleSupervisor := func() (*bridge.Supervisor, error) {
			supervisorOptions := []bridge.SupervisorOption{
				bridge.WithCredentialRepairer(repairer),
				bridge.WithSnapshotObserver(googleSupervisorObserver(logger, publishOverallStatus)),
			}
			if stack != nil {
				supervisorOptions = append(supervisorOptions, bridge.WithConnectionSink(stack.Sink))
			}
			return bridge.NewSupervisor(
				googleAccountID,
				bridge.PlatformGoogle,
				googleLifecycle,
				googleSupervisorPolicy(),
				googleWallClock{},
				googleRandom{},
				supervisorOptions...,
			)
		}
		googleSupervisor, err = newGoogleSupervisor()
		if err != nil {
			return fmt.Errorf("init Google Messages supervisor: %w", err)
		}
		googleControl = newGoogleSupervisorControl(googleSupervisor, a.SessionPath, newGoogleSupervisor)
		a.SetGoogleSupervisorStatus(func() (app.GoogleSupervisorStatus, bool) {
			snapshot, ok := googleControl.Snapshot()
			if !ok {
				return app.GoogleSupervisorStatus{}, false
			}
			return googleSupervisorStatus(snapshot), true
		})
		googleStartupCtx, cancelGoogleStartup := context.WithCancel(context.Background())
		var googleStartupWG sync.WaitGroup
		defer func() {
			cancelGoogleStartup()
			ctx, cancel := context.WithTimeout(context.Background(), googleSupervisorStopTimeout)
			defer cancel()
			if err := googleControl.Stop(ctx); err != nil {
				logger.Warn().Err(err).Msg("Failed to stop Google Messages supervisor cleanly")
			}
			googleStartupWG.Wait()
		}()

		if a.GooglePaired() {
			googleStartupWG.Add(1)
			go func(supervisor *bridge.Supervisor) {
				defer googleStartupWG.Done()
				ctx, cancel := context.WithTimeout(googleStartupCtx, googleSupervisorPolicy().ConnectTimeout)
				defer cancel()
				startErr := supervisor.Start(ctx, bridge.StartRequest{})
				waitErr := waitForGoogleOnline(ctx, supervisor)
				if waitErr != nil {
					logger.Warn().Err(errors.Join(startErr, waitErr)).Msg("Google Messages unavailable")
					return
				}
				select {
				case <-ctx.Done():
					return
				default:
				}
				startGoogleBackfill(a, logger)
			}(googleSupervisor)
		}
	} else if isDemo {
		logger.Info().Msg("Demo mode — skipping phone connection")
	} else {
		logger.Info().Msg("Transports disabled — skipping phone connection")
	}

	if !isDemo && transports {
		whatsappBridge, initialized := initializeWhatsAppForServe(logger, a.InitializeWhatsApp)
		if initialized {
			whatsappLifecycle = whatsappadapter.New(whatsappAccountID, whatsappBridge)
			a.SetWhatsAppLifecycleNotifier(whatsappLifecycle)
			if stack != nil {
				if err := stack.RegisterAdapter(whatsappLifecycle); err != nil {
					return fmt.Errorf("register WhatsApp adapter with v2 stack: %w", err)
				}
			}
			newWhatsAppSupervisor := func(initial bridge.State) (*bridge.Supervisor, error) {
				supervisorOptions := []bridge.SupervisorOption{
					bridge.WithPairer(whatsappLifecycle),
					bridge.WithInitialState(initial),
				}
				if stack != nil {
					supervisorOptions = append(supervisorOptions, bridge.WithConnectionSink(stack.Sink))
				}
				return bridge.NewSupervisor(
					whatsappAccountID,
					bridge.PlatformWhatsApp,
					whatsappLifecycle,
					whatsappSupervisorPolicy(),
					whatsappWallClock{},
					whatsappRandom{},
					supervisorOptions...,
				)
			}
			initialState := bridge.StateUnpaired
			if whatsappBridge.PairedAccount().Paired {
				initialState = bridge.StateStopped
			}
			whatsappSupervisor, err = newWhatsAppSupervisor(initialState)
			if err != nil {
				return fmt.Errorf("init WhatsApp supervisor: %w", err)
			}
			whatsappControl = newWhatsAppSupervisorControl(
				whatsappSupervisor,
				newWhatsAppSupervisor,
				func() bool { return whatsappBridge.PairedAccount().Paired },
			)
			whatsappStartupCtx, cancelWhatsAppStartup := context.WithCancel(context.Background())
			var whatsappStartupWG sync.WaitGroup
			defer func() {
				cancelWhatsAppStartup()
				ctx, cancel := context.WithTimeout(context.Background(), whatsappSupervisorStopTimeout)
				defer cancel()
				if err := whatsappControl.Stop(ctx); err != nil {
					logger.Warn().Err(err).Msg("WhatsApp supervisor stop timed out; waiting for generation teardown")
					// App.Close runs after this defer. Wait without a deadline so the
					// whatsmeow session store is never closed under a live generation.
					_ = whatsappControl.Stop(context.Background())
				}
				whatsappStartupWG.Wait()
			}()

			if initialState == bridge.StateStopped {
				whatsappStartupWG.Add(1)
				go func(supervisor *bridge.Supervisor) {
					defer whatsappStartupWG.Done()
					ctx, cancel := context.WithTimeout(whatsappStartupCtx, whatsappSupervisorPolicy().ConnectTimeout)
					defer cancel()
					if err := supervisor.Start(ctx, bridge.StartRequest{}); err != nil {
						logger.Warn().Err(err).Msg("WhatsApp live bridge unavailable")
					}
				}(whatsappSupervisor)
			}
		}
	} else if isDemo {
		logger.Info().Msg("Demo mode — skipping WhatsApp live bridge")
	} else {
		logger.Info().Msg("Transports disabled — skipping WhatsApp live bridge")
	}

	if !isDemo && transports {
		signalBridge, err := a.EnsureSignal()
		if err != nil {
			logger.Warn().Err(err).Msg("Signal live bridge unavailable")
		} else {
			signalLifecycle = signaladapter.New(signalAccountID, signalBridge)
			a.SetSignalLifecycleNotifier(signalLifecycle)
			if stack != nil {
				if err := stack.RegisterAdapter(signalLifecycle); err != nil {
					return fmt.Errorf("register Signal adapter with v2 stack: %w", err)
				}
			}
			newSignalSupervisor := func() (*bridge.Supervisor, error) {
				var supervisorOptions []bridge.SupervisorOption
				if stack != nil {
					supervisorOptions = append(supervisorOptions, bridge.WithConnectionSink(stack.Sink))
				}
				return bridge.NewSupervisor(
					signalAccountID,
					bridge.PlatformSignal,
					signalLifecycle,
					signalSupervisorPolicy(),
					signalWallClock{},
					signalRandom{},
					supervisorOptions...,
				)
			}
			signalSupervisor, err := newSignalSupervisor()
			if err != nil {
				return fmt.Errorf("init Signal supervisor: %w", err)
			}
			signalControl = newSignalSupervisorControl(
				signalSupervisor,
				newSignalSupervisor,
				signalLifecycle.InputFingerprint,
			)
			signalControl.StartParkRetest(signalParkRetestInterval, logger)
			signalStartupCtx, cancelSignalStartup := context.WithCancel(context.Background())
			var signalStartupWG sync.WaitGroup
			defer func() {
				cancelSignalStartup()
				ctx, cancel := context.WithTimeout(context.Background(), signalSupervisorStopTimeout)
				defer cancel()
				if err := signalControl.Stop(ctx); err != nil {
					logger.Warn().Err(err).Msg("Failed to stop Signal supervisor cleanly")
				}
				signalStartupWG.Wait()
			}()

			if signalBridge.Status().Paired {
				signalStartupWG.Add(1)
				go func() {
					defer signalStartupWG.Done()
					if err := signalSupervisor.Start(signalStartupCtx, bridge.StartRequest{}); err != nil &&
						!errors.Is(err, context.Canceled) &&
						!errors.Is(err, bridge.ErrSupervisorStopped) {
						logger.Warn().Err(err).Msg("Signal live bridge unavailable")
					}
				}()
			}
		}
	} else if isDemo {
		logger.Info().Msg("Demo mode — skipping Signal live bridge")
	} else {
		logger.Info().Msg("Transports disabled — skipping Signal live bridge")
	}

	if stack != nil {
		stopV2Stack = stack.Start(context.Background(), a.Store, events, v2Primary)
		logger.Info().
			Bool("primary", v2Primary).
			Bool("send", v2Send).
			Bool("ingest", v2Ingest).
			Msg("V2 stack enabled")
	}

	// Sync WhatsApp and iMessage periodically (every 30s, incremental)
	lastImportErr := map[string]string{}
	syncLocalPlatforms := func() {
		if app.Sandboxed() || isDemo {
			return
		}
		changed := false
		syncPlatform := func(platform, successMsg string, importFromDB func(*db.Store) (*importer.ImportResult, error)) {
			result, err := importFromDB(a.Store)
			if err != nil {
				logSyncError(logger, lastImportErr, platform, err)
				return
			}
			if result.MessagesImported == 0 {
				return
			}

			lastImportErr[platform] = ""
			changed = true
			logger.Info().
				Int("messages", result.MessagesImported).
				Int("conversations", result.ConversationsCreated).
				Msg(successMsg)
		}

		if !a.UsesWhatsAppLiveBridge() {
			syncPlatform("whatsapp", "WhatsApp sync complete", func(store *db.Store) (*importer.ImportResult, error) {
				return (&importer.WhatsAppNative{MyName: identityName}).ImportFromDB(store)
			})
		}
		if signalStatus := a.SignalStatus(); signalStatus.Paired {
			syncPlatform("signal", "Signal desktop sync complete", func(store *db.Store) (*importer.ImportResult, error) {
				return (&importer.SignalDesktop{
					MyName:    identityName,
					MyAddress: signalStatus.Account,
				}).ImportFromDB(store)
			})
		}
		if iMessageSyncSupported() {
			syncPlatform("imessage", "iMessage sync complete", func(store *db.Store) (*importer.ImportResult, error) {
				return (&importer.IMessage{MyName: identityName}).ImportFromDB(store)
			})
		}
		if changed {
			events.PublishConversations()
			events.PublishMessages("")
		}
	}

	// Run once immediately, then every 30 seconds. Each tick is wrapped in a
	// recover() so a panic from one bad row (corrupt iMessage chat.db entry,
	// nil map in an importer, etc.) can't take down the entire backend — we
	// just log, skip this tick, and try again next interval.
	safeSync := func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error().
					Interface("panic", r).
					Bytes("stack", debug.Stack()).
					Msg("local platform sync panicked; skipping this tick")
			}
		}()
		syncLocalPlatforms()
	}
	if transports {
		go func() {
			safeSync()
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for range ticker.C {
				safeSync()
			}
		}()
	}

	// Belt-and-suspenders: periodically force a full Signal Desktop rescan
	// so any drift that slipped past both the live signal-cli WebSocket AND
	// the 30-second incremental window is eventually recovered. The
	// incremental window is narrow by design (fast ticks), so rare
	// out-of-window losses depend on this wider sweep. 30 minutes balances
	// recovery lag against the cost of a full scan (~1–2s on a typical
	// archive of a few thousand rows).
	safeFullSignalSync := func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error().
					Interface("panic", r).
					Bytes("stack", debug.Stack()).
					Msg("periodic Signal full rescan panicked; will retry next interval")
			}
		}()
		if !a.SignalStatus().Paired {
			return
		}
		identityName := strings.TrimSpace(os.Getenv("OPENMESSAGES_MY_NAME"))
		imp := &importer.SignalDesktop{
			MyName:    identityName,
			MyAddress: a.SignalStatus().Account,
			SinceMS:   -1, // explicit full scan, ignore incremental window
		}
		result, err := imp.ImportFromDB(a.Store)
		if err != nil {
			logger.Debug().Err(err).Msg("Periodic Signal full rescan failed")
			return
		}
		if result.MessagesImported > 0 {
			logger.Info().
				Int("recovered", result.MessagesImported).
				Msg("Periodic Signal full rescan recovered drifted messages")
			events.PublishConversations()
			events.PublishMessages("")
		}
	}
	if transports {
		go func() {
			// First full rescan 2 minutes after startup so a crash-restart
			// cycle doesn't hammer the DB immediately, then every 30 minutes.
			time.Sleep(2 * time.Minute)
			safeFullSignalSync()
			ticker := time.NewTicker(30 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				safeFullSignalSync()
			}
		}()
	}

	var reads readsource.ReadSource = a.Store
	if v2Primary {
		if stack == nil {
			return errors.New("v2-primary selected but the v2 stack is unavailable")
		}
		reads = v2read.New(stack.Store)
	}

	// Create MCP server
	mcpSrv := mcpserver.NewMCPServer(
		"openmessage",
		buildVersion,
		mcpserver.WithToolCapabilities(true),
	)
	v2SendStack := stack
	if !v2Send {
		v2SendStack = nil
	}
	var mcpV2 *tools.V2Dependencies
	if dependencies := mcpV2Dependencies(v2SendStack); len(dependencies) > 0 {
		mcpV2 = dependencies[0]
	}
	tools.RegisterWithOptions(mcpSrv, a, tools.Options{
		Reads:     reads,
		V2Primary: v2Primary,
		V2:        mcpV2,
		// In-process send capability must agree with this process's
		// /api/status send block (sendCapabilityProvider below).
		TransportsEnabled: transports,
	})

	var mcpHTTPHandler http.Handler
	if opts.mcpSSE {
		mcpHTTPHandler = newMCPHTTPHandler(mcpSrv, baseURL)
	}

	googleStatus := func() any {
		if isDemo {
			return app.GoogleStatusSnapshot{Connected: true, Paired: true, NeedsPairing: false, PhoneResponding: true}
		}
		return a.GoogleStatus()
	}
	recordGoogleSend := a.RecordGoogleSendOutcome
	recordGoogleSendError := a.RecordGoogleSendError
	markGoogleAuthExpired := a.HandleGoogleAuthExpiredError
	reconnectGoogle := a.ReconnectGoogleMessages
	unpairGoogle := a.Unpair
	if googleControl != nil {
		reconnectGoogle = googleControl.Reconnect
		unpairGoogle = func() error {
			return googleControl.StopAndUnpair(a.Unpair)
		}
	}
	connectWhatsApp := a.StartWhatsAppConnect
	pairWhatsAppPhone := a.PairWhatsAppPhone
	unpairWhatsApp := a.UnpairWhatsApp
	if whatsappControl != nil {
		connectWhatsApp = whatsappControl.Reconnect
		pairWhatsAppPhone = whatsappControl.PairPhone
		unpairWhatsApp = func() error {
			return whatsappControl.StopAndUnpair(a.UnpairWhatsApp)
		}
	}
	var connectSignal func() error
	var unpairSignal func() error
	if signalControl != nil {
		connectSignal = signalControl.Connect
		unpairSignal = func() error {
			return signalControl.StopAndUnpair(signalLifecycle.Unpair)
		}
	}

	// Background loop that sends due scheduled ("send later") messages. Only
	// the transport-owning daemon may run it: a second scheduler over the
	// same store double-sends every due message.
	if transports {
		startLegacyScheduler(v2Primary, a.StartScheduler)
	}

	v2Options := v2SendWebOptions(stack, v2Send)
	v2IngestCounters := v2IngestCountersProvider(stack)
	// Demo data is a frozen fixture; judging its silence would only report a
	// demo platform as stalled.
	var freshnessActivity freshness.ActivitySource
	if !isDemo {
		freshnessActivity = freshnessActivitySource(stack, a.Store, v2Primary)
	}
	sendCapability := sendCapabilityProvider(a, stack, transports)

	httpEnabled := opts.web || opts.mcpSSE
	if httpEnabled {
		controlAuth, err := web.NewControlAuth(a.DataDir, logger)
		if err != nil {
			return fmt.Errorf("initialize local control authentication: %w", err)
		}
		httpHandler := http.Handler(nil)
		if opts.web {
			httpHandler = web.APIHandlerWithOptions(a.Store, nil, logger, mcpHTTPHandler, web.APIOptions{
				Auth:                  controlAuth,
				V2:                    v2Options,
				V2IngestCounters:      v2IngestCounters,
				SendCapability:        sendCapability,
				Activity:              freshnessActivity,
				GoogleSMSPath:         googleSMSPathMonitor(stack, v2Ingest),
				Reads:                 reads,
				V2Primary:             v2Primary,
				Client:                a.GetClient,
				Events:                events,
				IdentityName:          identityName,
				IsConnected:           isConnected,
				GoogleStatus:          googleStatus,
				RecordGoogleSend:      recordGoogleSend,
				RecordGoogleSendError: recordGoogleSendError,
				GooglePhoneResponding: a.GooglePhoneResponding,
				MarkGoogleAuthExpired: markGoogleAuthExpired,
				ReconnectGoogle:       reconnectGoogle,
				Unpair:                unpairGoogle,
				WhatsAppStatus:        func() any { return a.WhatsAppStatus() },
				ConnectWhatsApp:       connectWhatsApp,
				PairWhatsAppPhone:     pairWhatsAppPhone,
				UnpairWhatsApp:        unpairWhatsApp,
				SignalStatus:          func() any { return a.SignalStatus() },
				ConnectSignal:         connectSignal,
				ReplaySignalRecovery:  a.ReplaySignalRecoveryQueue,
				UnpairSignal:          unpairSignal,
				LeaveWhatsAppGroup:    a.LeaveWhatsAppGroup,
				WhatsAppQRCode: func() (any, error) {
					return a.WhatsAppQRCode()
				},
				SignalQRCode: func() (any, error) {
					return a.SignalQRCode()
				},
				SendWhatsAppText:      a.SendWhatsAppText,
				SendWhatsAppReaction:  a.SendWhatsAppReaction,
				SendSignalText:        a.SendSignalText,
				SendSignalMedia:       a.SendSignalMedia,
				SendSignalReaction:    a.SendSignalReaction,
				SendWhatsAppMedia:     a.SendWhatsAppMedia,
				WhatsAppAvatar:        a.WhatsAppAvatar,
				DownloadWhatsAppMedia: a.DownloadWhatsAppMedia,
				DownloadSignalMedia:   a.DownloadSignalMedia,
				StartDeepBackfill:     a.StartDeepBackfill,
				StartWindowBackfill:   a.StartGoogleWindowBackfill,
				BackfillStatus:        func() any { return a.GetBackfillProgress() },
				BackfillPhone:         a.BackfillConversationByPhone,
				SyncGoogleContacts:    a.SyncGoogleContacts,
			})
		} else {
			httpHandler = web.ProtectLocalControl(controlAuth.Handler(mcpHTTPHandler))
		}

		ln, err := net.Listen("tcp", listenAddr)
		if err != nil {
			return fmt.Errorf("listen on %s: %w", listenAddr, err)
		}
		srv := &http.Server{
			Handler:           httpHandler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    1 << 20,
		}
		go func() {
			if opts.web {
				logger.Info().Str("addr", listenAddr).Msg("Web UI available at " + baseURL)
				fmt.Fprintf(os.Stderr, "Open this single-use URL to authorize the web UI (it redirects without exposing the control token):\n%s\n", controlAuth.BootstrapURL(baseURL))
			}
			if opts.mcpSSE {
				logger.Info().Str("addr", listenAddr).Msg("MCP SSE available at " + baseURL + "/mcp/sse")
			}
			if err := srv.Serve(ln); err != nil {
				logger.Error().Err(err).Msg("HTTP server error")
			}
		}()
	}

	if opts.mcpStdio {
		if !httpEnabled {
			logger.Info().Msg("Starting MCP stdio transport")
			return mcpserver.ServeStdio(mcpSrv)
		}
		go func() {
			logger.Info().Msg("Starting MCP stdio transport")
			if err := mcpserver.ServeStdio(mcpSrv); err != nil {
				logger.Warn().Err(err).Msg("MCP stdio server exited")
			}
		}()
	}

	// Send anonymous heartbeat (opt-in only, off by default).
	// Enable with `OPENMESSAGE_TELEMETRY=1`. Skipped in demo mode and in
	// transportless processes (one heartbeat per install, not per client).
	if !isDemo && transports && os.Getenv("OPENMESSAGE_TELEMETRY") == "1" {
		go func() {
			tc := telemetry.New(app.DefaultDataDir(), buildVersion, true)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			tc.MaybeSend(ctx, telemetrySnapshot(a, googleStatus))
		}()
	}

	// Block until signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	logger.Info().Msg("Shutting down")
	return nil
}

// clientProbeTimeout bounds the startup daemon probe in MCP client mode so a
// hung daemon cannot stall MCP initialization.
const clientProbeTimeout = 3 * time.Second

// runServeMCPClient serves the MCP-stdio-only shape as a transportless client
// of the running OpenMessage daemon. It never starts transport supervisors,
// the v2 dispatcher/ingest stack, sync loops, schedulers, or telemetry:
// exactly one process (the app daemon) may own live platform connections,
// because WhatsApp and signal-cli treat a second concurrent login as
// credential theft and kill the session. Reads come from the local stores
// (see newMCPClientServer); sends and reactions route through the daemon's
// local HTTP API, mirroring the CLI send path.
func runServeMCPClient(logger zerolog.Logger, opts serveOptions) error {
	mcpSrv, cleanup, err := newMCPClientServer(logger, opts)
	if err != nil {
		return err
	}
	defer cleanup()
	logger.Info().Msg("Starting MCP stdio transport")
	return mcpserver.ServeStdio(mcpSrv)
}

// newMCPClientServer builds the transportless client's MCP server without
// serving it, so tests can drive its tools in-process. The caller must run
// cleanup once the server is done.
//
// The v2 store, when it serves reads, is attached with sqlite.OpenReadOnly:
// read-only and migration-free. The daemon is the only process that migrates
// it. A client built with a newer migration therefore serves an older store
// (down to sqlite.MinClientReadSchemaVersion) without changing it, and a
// client older than the store refuses to start with an "update the binary"
// error instead of misreading it. The legacy messages.db is opened
// repair-free via app.NewClient, because the daemon owns the startup repair
// sweeps; that open is not yet read-only (db.New still runs the legacy schema
// migrate step).
func newMCPClientServer(logger zerolog.Logger, _ serveOptions) (*mcpserver.MCPServer, func(), error) {
	// Probe before opening any store: daemon truth decides the read mode and,
	// when OPENMESSAGES_DATA_DIR is unset, which data directory this client
	// serves. The probe token comes from the pre-adoption data dir; the
	// daemon may report the authoritative dir in its status payload.
	daemon := localapi.NewClient("", localapi.LoadControlToken(app.DefaultDataDir()))
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), clientProbeTimeout)
	status, _, probeErr := daemon.Status(probeCtx)
	cancelProbe()
	daemonUp := probeErr == nil

	daemonDataDir := ""
	if daemonUp {
		daemonDataDir = strings.TrimSpace(status.Auth.DataDir)
		if _, pinned := os.LookupEnv("OPENMESSAGES_DATA_DIR"); !pinned && daemonDataDir != "" {
			if info, err := os.Stat(daemonDataDir); err == nil && info.IsDir() {
				_ = os.Setenv("OPENMESSAGES_DATA_DIR", daemonDataDir)
				logger.Info().Str("data_dir", daemonDataDir).Msg("MCP client mode: adopted the running app's data directory")
			}
		}
		daemon.Token = controlTokenFromDaemonStatus(status, daemon.Token)
	}

	// Read mode. Daemon truth applies only when the daemon serves this same
	// data directory; otherwise the environment decides, preserving the
	// CLI's fail-fast diagnostics for invalid flag combinations. All
	// refusals happen before the store opens so a refused startup leaves no
	// state behind.
	dataDir := app.DefaultDataDir()
	v2Primary := false
	if daemonUp && daemonDataDir != "" && samePath(daemonDataDir, dataDir) {
		v2Primary = status.V2Primary
	} else {
		mode, err := resolveV2RuntimeMode(false, dataDir)
		if err != nil {
			return nil, nil, err
		}
		v2Primary = mode.Primary
	}
	var v2Store *sqlite.Store
	closeV2Store := func() {
		if v2Store == nil {
			return
		}
		if err := v2Store.Close(); err != nil {
			logger.Warn().Err(err).Msg("Failed to close v2 read store")
		}
	}
	if v2Primary {
		v2StorePath := filepath.Join(dataDir, "v2", "store.sqlite3")
		// The daemon owns v2 provisioning; a client must attach to an
		// existing store, never create one.
		if _, err := os.Stat(v2StorePath); err != nil {
			return nil, nil, fmt.Errorf("v2-primary reads selected but no migrated store at %s: %w", v2StorePath, err)
		}
		opened, info, err := openV2ReadStore(v2StorePath)
		if err != nil {
			return nil, nil, err
		}
		v2Store = opened
		logger.Info().
			Str("store", v2StorePath).
			Int("store_schema_version", info.SchemaVersion).
			Int("build_schema_version", info.BuildSchemaVersion).
			Msg("MCP client mode: attached to the v2 store read-only; the running app owns migrations")
	}

	// NewClient, not New: MCP hosts spawn one of these processes per session,
	// and the daemon already repairs the shared store on its own startup —
	// N per-session repair sweeps against the live messages.db would be
	// redundant concurrent write bursts.
	a, err := app.NewClient(logger)
	if err != nil {
		closeV2Store()
		return nil, nil, fmt.Errorf("init app: %w", err)
	}
	cleanup := func() {
		a.Close()
		closeV2Store()
	}

	var reads readsource.ReadSource = a.Store
	if v2Store != nil {
		reads = v2read.New(v2Store)
	}

	mcpSrv := mcpserver.NewMCPServer(
		"openmessage",
		buildVersion,
		mcpserver.WithToolCapabilities(true),
	)
	tools.RegisterWithOptions(mcpSrv, a, tools.Options{
		Reads:     reads,
		V2Primary: v2Primary,
		Daemon:    daemon,
	})

	logger.Info().
		Bool("daemon_running", daemonUp).
		Bool("v2_primary_reads", v2Primary).
		Str("data_dir", a.DataDir).
		Msg("MCP client mode: transports disabled; sends route through the running app")
	return mcpSrv, cleanup, nil
}

// openV2ReadStore attaches a client (the MCP client, openmessage read and
// status) to the daemon-owned v2 store read-only, without migrating it. When
// the store is newer than this binary, the error names the executable to
// update, since MCP hosts often run a different openmessage than the app.
func openV2ReadStore(storePath string) (*sqlite.Store, sqlite.ReadOnlyInfo, error) {
	store, info, err := sqlite.OpenReadOnly(storePath)
	if err == nil {
		return store, info, nil
	}
	if errors.Is(err, sqlite.ErrSchemaNewer) {
		executable, exeErr := os.Executable()
		if exeErr != nil {
			executable = "(unknown path)"
		}
		err = fmt.Errorf("%w (this binary: %s)", err, executable)
	}
	return nil, info, fmt.Errorf("open v2 read store %q: %w", storePath, err)
}

// samePath reports whether two paths name the same directory, tolerating
// symlinks and cosmetic differences.
func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

func initializeWhatsAppForServe(
	logger zerolog.Logger,
	initialize func() (*whatsapplive.Bridge, error),
) (*whatsapplive.Bridge, bool) {
	whatsappBridge, err := initialize()
	if err != nil {
		logger.Warn().Err(err).Msg("WhatsApp live bridge unavailable")
		return nil, false
	}
	return whatsappBridge, true
}

func newMCPHTTPHandler(mcpSrv *mcpserver.MCPServer, baseURL string) http.Handler {
	streamableSrv := mcpserver.NewStreamableHTTPServer(mcpSrv, mcpserver.WithEndpointPath("/mcp"))
	sseSrv := mcpserver.NewSSEServer(mcpSrv,
		mcpserver.WithBaseURL(baseURL),
		mcpserver.WithStaticBasePath("/mcp"),
	)
	mux := http.NewServeMux()
	mux.Handle("/mcp", streamableSrv)
	mux.Handle("/mcp/", sseSrv)
	return mux
}

// telemetrySnapshot extracts the minimal pairing-status data sent in heartbeats.
// No conversation contents, contact info, or anything user-identifying.
func telemetrySnapshot(a *app.App, googleStatus func() any) telemetry.PlatformStatus {
	status := telemetry.PlatformStatus{}
	if g, ok := googleStatus().(app.GoogleStatusSnapshot); ok {
		status.GoogleMessages = g.Connected || g.Paired
	}
	if w := a.WhatsAppStatus(); w.Connected || w.Paired {
		status.WhatsApp = true
	}
	if s := a.SignalStatus(); s.Connected || s.Paired {
		status.Signal = true
	}
	return status
}

func RunDemo(logger zerolog.Logger) error {
	return RunServe(logger, "--demo")
}

func parseServeOptions(args []string) (serveOptions, error) {
	opts := serveOptions{web: true}
	transportFlagsSeen := false
	enableExplicitTransportMode := func() {
		if transportFlagsSeen {
			return
		}
		transportFlagsSeen = true
		opts.web = false
		opts.mcpSSE = false
		opts.mcpStdio = false
	}
	for _, arg := range args {
		switch arg {
		case "--demo":
			opts.demo = true
		case "--web":
			enableExplicitTransportMode()
			opts.web = true
		case "--no-web":
			enableExplicitTransportMode()
			opts.web = false
		case "--mcp-sse":
			enableExplicitTransportMode()
			opts.mcpSSE = true
		case "--no-mcp-sse":
			enableExplicitTransportMode()
			opts.mcpSSE = false
		case "--mcp-stdio":
			enableExplicitTransportMode()
			opts.mcpStdio = true
		case "--no-mcp-stdio":
			enableExplicitTransportMode()
			opts.mcpStdio = false
		case "--transports":
			opts.transportsSet = true
			opts.transportsOn = true
		case "--no-transports":
			opts.transportsSet = true
			opts.transportsOn = false
		case "":
		default:
			return serveOptions{}, fmt.Errorf("unknown serve option: %s", arg)
		}
	}
	if !opts.web && !opts.mcpSSE && !opts.mcpStdio {
		return serveOptions{}, fmt.Errorf("serve requires at least one enabled transport: web, mcp-sse, or mcp-stdio")
	}
	return opts, nil
}

func configureServeEnv(opts serveOptions) func() {
	if !opts.demo {
		return func() {}
	}
	previous, hadPrevious := os.LookupEnv("OPENMESSAGES_DEMO")
	_ = os.Setenv("OPENMESSAGES_DEMO", "1")
	return func() {
		if hadPrevious {
			_ = os.Setenv("OPENMESSAGES_DEMO", previous)
			return
		}
		_ = os.Unsetenv("OPENMESSAGES_DEMO")
	}
}

// LogLevel returns the zerolog level based on OPENMESSAGES_LOG_LEVEL env var.
func LogLevel() zerolog.Level {
	switch os.Getenv("OPENMESSAGES_LOG_LEVEL") {
	case "debug":
		return zerolog.DebugLevel
	case "warn":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	case "trace":
		return zerolog.TraceLevel
	default:
		return zerolog.InfoLevel
	}
}

func startupBackfillMode() string {
	mode := strings.ToLower(os.Getenv("OPENMESSAGES_STARTUP_BACKFILL"))
	switch mode {
	case "off", "shallow", "deep":
		return mode
	default:
		return "auto"
	}
}

const googleCookieRefreshTimeout = 20 * time.Second

// canRefreshGoogleCookies reports whether an expired Google session can be
// recovered automatically — either via a configured external refresh script or
// the built-in native refresh (macOS with a Chrome profile). When neither is
// available, the adapter classifies auth expiry as a blocked condition and the
// existing needs_repair status prompts a manual re-pair instead of spinning.
func canRefreshGoogleCookies() bool {
	if strings.TrimSpace(os.Getenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT")) != "" {
		return true
	}
	return googlecookies.NativeSupported()
}

// refreshGoogleSessionCookies rewrites the Google cookies in sessionPath. It
// prefers an explicitly configured OPENMESSAGE_COOKIE_REFRESH_SCRIPT (so the
// operator can override the mechanism), otherwise falls back to the built-in
// native refresh. The supervisor starts a new generation only after this
// function succeeds.
var refreshGoogleSessionCookies = func(ctx context.Context, sessionPath string) error {
	script := strings.TrimSpace(os.Getenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT"))
	if script != "" {
		if _, err := os.Stat(script); err != nil {
			return fmt.Errorf("refresh script unavailable at %s: %w", script, err)
		}
		cmd := exec.CommandContext(ctx, script, "--quiet", "--no-backup")
		cmd.Env = os.Environ()
		output, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return fmt.Errorf("refresh Google cookies timed out after %s", googleCookieRefreshTimeout)
		}
		if err != nil {
			detail := strings.TrimSpace(string(output))
			if detail == "" {
				return fmt.Errorf("refresh Google cookies: %w", err)
			}
			return fmt.Errorf("refresh Google cookies: %w: %s", err, detail)
		}
		return nil
	}

	if !googlecookies.NativeSupported() {
		return nil
	}
	stats, err := googlecookies.RefreshWithStats(ctx, googlecookies.DefaultChromeProfile(), sessionPath)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("refresh Google cookies timed out after %s", googleCookieRefreshTimeout)
		}
		return fmt.Errorf("refresh Google cookies: %w", err)
	}
	// Counts only, never values. changed=0 means Chrome holds the very
	// cookies Google just rejected, so the reconnect will likely fail too.
	zerolog.Ctx(ctx).Info().
		Int("cookies", stats.Cookies).
		Int("changed", stats.Changed).
		Msg("Refreshed Google session cookies from Chrome")
	return nil
}

func macOSNotificationsEnabled(interactive bool) bool {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("OPENMESSAGES_MACOS_NOTIFICATIONS")))
	switch mode {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}

	if !interactive {
		return false
	}
	return isDarwin()
}

func iMessageSyncSupported() bool {
	return isDarwin()
}

func isDarwin() bool {
	return strings.EqualFold(runtimeGOOS(), "darwin")
}

func publicHost(host string) string {
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		return "localhost"
	default:
		return host
	}
}

var runtimeGOOS = func() string {
	return runtime.GOOS
}

func logSyncError(logger zerolog.Logger, lastImportErr map[string]string, platform string, err error) {
	if err == nil {
		lastImportErr[platform] = ""
		return
	}
	msg := err.Error()
	if lastImportErr[platform] == msg {
		return
	}
	lastImportErr[platform] = msg

	lowerMsg := strings.ToLower(msg)
	event := logger.Warn().Err(err).Str("platform", platform)
	if strings.Contains(lowerMsg, "not found") {
		event = logger.Debug().Err(err).Str("platform", platform)
	}
	event.Msg("Local platform sync unavailable")
}

// installGooglePullCounter points pull health at the store readers use: v2 on
// a v2-primary install, else the legacy store.
func installGooglePullCounter(a *app.App, v2Primary bool, stack *v2Stack) {
	var reads readsource.ReadSource = a.Store
	if v2Primary && stack != nil {
		reads = v2read.New(stack.Store)
	}
	a.SetGoogleConversationCounter(func() (int, error) { return reads.ConversationCount("sms") })
}
