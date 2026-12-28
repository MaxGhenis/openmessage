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

	// transportFlags records that a flag chose the web or MCP transports.
	transportFlags bool

	// transportsSet/transportsOn record an explicit --transports or
	// --no-transports override. When unset, transports follow the serve
	// shape: any daemon-like shape runs them, the MCP-stdio-only client
	// shape does not.
	transportsSet bool
	transportsOn  bool
}

// answerPipedStdin adds MCP over stdio to a plain "serve" that another program
// started with a pipe or a socket as its input. v0.2.9's instructions set MCP
// clients up that way.
func (o *serveOptions) answerPipedStdin(stdin *os.File) {
	info, err := stdin.Stat()
	if !o.transportFlags && err == nil && info.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 {
		o.mcpStdio = true
	}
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
	opts.answerPipedStdin(os.Stdin)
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

	dataDir := app.DefaultDataDir()
	// Demo gets a private temporary store. Every shared-store daemon must
	// hold the instance lock before opening either database and through cleanup.
	if !isDemo {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return fmt.Errorf("create data dir: %w", err)
		}
		if err := os.Chmod(dataDir, 0o700); err != nil {
			return fmt.Errorf("secure data dir: %w", err)
		}
		lock, err := acquireInstanceLock(filepath.Join(dataDir, instanceLockName), instanceLockRecord{
			PID:       os.Getpid(),
			Process:   "openmessage serve",
			StartedAt: time.Now().UTC().Format(time.RFC3339),
			BuildID:   buildVersion,
		})
		if errors.Is(err, errInstanceLockHeld) {
			return fmt.Errorf("OpenMessage state is in use. Stop the other backend or wait for maintenance to finish: %w", err)
		}
		if err != nil {
			return fmt.Errorf("acquire OpenMessage instance lock: %w", err)
		}
		defer lock.Close()
	}

	v2Mode, err := resolveV2RuntimeMode(isDemo, dataDir)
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
	a.KeepLeftGroups = v2Primary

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
	var receiptTracker *web.ReadReceiptTracker
	var googleReceipts *web.GoogleReadReceipts
	var receiptSettings *web.ReadReceiptSettingsStore
	if opts.web {
		receiptSettings, err = web.OpenReadReceiptSettingsStore(a.DataDir)
		if err != nil {
			return fmt.Errorf("initialize read receipt settings store: %w", err)
		}
		defer func() { _ = receiptSettings.Close() }()
		if !isDemo {
			receiptTracker = web.NewReadReceiptTracker()
			a.OnReadReceiptCandidate = receiptTracker.Add
			googleReceipts = web.NewGoogleReadReceipts()
			a.OnGoogleConversation = googleReceipts.Observe
		}
	}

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

	if isDemo || !transports {
		// The page can still connect WhatsApp, whose bridge copies this handler.
		configureIncomingMessages(a, macOSNotificationsEnabled(interactiveTerminal), baseURL, identityName, v2Primary, stack)
	}

	// Google has one lifecycle owner. Transient retry, liveness probes,
	// credential repair, and terminal parking all flow through this supervisor;
	// the legacy Connected flag remains a UI projection only.
	if !isDemo && transports {
		googleLifecycle = googleadapter.New(googleAccountID, a, canRefreshGoogleCookies)
		if profile := proactiveGoogleCookieProfile(logger, googlecookies.NativeSupported); profile != "" {
			googleLifecycle.SetCookieRefreshProfile(profile)
		}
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
		// The bridges copy this handler when they start, so it goes in first.
		configureIncomingMessages(a, macOSNotificationsEnabled(interactiveTerminal), baseURL, identityName, v2Primary, stack)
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

	// Sync WhatsApp, Signal Desktop, and iMessage periodically (every 30s,
	// incremental), plus Signal Desktop's belt-and-suspenders 30m full rescan.
	// Both respect OPENMESSAGES_DISABLE_LOCAL_IMPORT, sandbox mode, and demo mode.
	imessageSync := &imessageSyncScheduler{}
	localImports := &localImportRunner{
		policy:           app.LocalImportPolicyFromEnv(),
		sandboxed:        app.Sandboxed(),
		isDemo:           isDemo,
		logger:           logger,
		lastImportErr:    map[string]string{},
		usesWhatsAppLive: a.UsesWhatsAppLiveBridge,
		signalAccount: func() (string, bool) {
			status := a.SignalStatus()
			return status.Account, status.Paired
		},
		iMessageSupported: iMessageSyncSupported,
		importWhatsApp: func() (*importer.ImportResult, error) {
			return (&importer.WhatsAppNative{MyName: identityName}).ImportFromDB(a.Store)
		},
		importSignalIncremental: func(account string) (*importer.ImportResult, error) {
			return (&importer.SignalDesktop{
				MyName:    identityName,
				MyAddress: account,
			}).ImportFromDB(a.Store)
		},
		importSignalFull: func(account string) (*importer.ImportResult, error) {
			return (&importer.SignalDesktop{
				MyName:    strings.TrimSpace(os.Getenv("OPENMESSAGES_MY_NAME")),
				MyAddress: account,
				SinceMS:   -1, // explicit full scan, ignore incremental window
			}).ImportFromDB(a.Store)
		},
		importIMessage: func() (*importer.ImportResult, error) {
			incremental := imessageSync.shouldUseIncremental()
			result, err := (&importer.IMessage{
				MyName:      identityName,
				Incremental: incremental,
			}).ImportFromDB(a.Store)
			if err == nil && !incremental {
				imessageSync.recordFullSync()
			}
			return result, err
		},
		publish: func() {
			events.PublishConversations()
			events.PublishMessages("")
		},
	}

	localImportCtx, stopLocalImports := context.WithCancel(context.Background())
	var localImportWG sync.WaitGroup
	defer func() {
		stopLocalImports()
		if !waitForWaitGroup(&localImportWG, localImportStopTimeout) {
			logger.Warn().Msg("Timed out waiting for local import loops to stop; continuing shutdown")
		}
	}()

	// Run once immediately, then every 30 seconds. Each tick is wrapped in a
	// recover() so a panic from one bad row (corrupt iMessage chat.db entry,
	// nil map in an importer, etc.) can't take down the entire backend — we
	// just log, skip this tick, and try again next interval.
	if transports && localImports.shouldStartIncremental() {
		localImportWG.Add(1)
		go func() {
			defer localImportWG.Done()
			select {
			case <-localImportCtx.Done():
				return
			default:
			}
			localImports.safeSyncIncremental()
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-localImportCtx.Done():
					return
				case <-ticker.C:
					localImports.safeSyncIncremental()
				}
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
	if !isDemo && transports {
		// Cancelled and joined before a.Close and instance-lock release
		// (deferred calls run LIFO), so no pass stays open past shutdown.
		// ReclaimFreePages returns only after its transaction has rolled
		// back (and, with this driver, its maintenance connection has
		// closed), so the join also waits out a pass that the cancel
		// interrupts mid-transaction.
		reclaimCtx, cancelReclaim := context.WithCancel(context.Background())
		reclaimDone := make(chan struct{})
		defer func() {
			cancelReclaim()
			<-reclaimDone
		}()
		go func() {
			defer close(reclaimDone)
			newLegacyFreePageReclaimer(a.Store, logger).run(reclaimCtx, legacyReclaimFirstDelay, legacyReclaimInterval)
		}()
	}
	if transports && localImports.shouldStartSignalFull() {
		localImportWG.Add(1)
		go func() {
			defer localImportWG.Done()
			// First full rescan 2 minutes after startup so a crash-restart
			// cycle doesn't hammer the DB immediately, then every 30 minutes.
			timer := time.NewTimer(2 * time.Minute)
			select {
			case <-localImportCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			localImports.safeSyncSignalFull()
			ticker := time.NewTicker(30 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-localImportCtx.Done():
					return
				case <-ticker.C:
					localImports.safeSyncSignalFull()
				}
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

	httpEnabled := opts.web || opts.mcpSSE
	var shutdown <-chan struct{}
	if httpEnabled {
		controlAuth, err := web.NewControlAuth(a.DataDir, logger)
		if err != nil {
			return fmt.Errorf("initialize local control authentication: %w", err)
		}
		httpHandler := http.Handler(nil)
		if opts.web {
			httpHandler = web.APIHandlerWithOptions(a.Store, nil, logger, mcpHTTPHandler, web.APIOptions{
				Auth:                    controlAuth,
				DataDir:                 a.DataDir,
				V2:                      v2Options,
				V2IngestCounters:        v2IngestCounters,
				Activity:                freshnessActivity,
				GoogleSMSPath:           googleSMSPathMonitor(stack, v2Ingest),
				ReadReceiptSettings:     receiptSettings,
				ReadReceiptTracker:      receiptTracker,
				GoogleReadReceipts:      googleReceipts,
				GooglePhone:             googleLifecycle,
				SendWhatsAppReadReceipt: a.SendWhatsAppReadReceiptWithClient,
				SendSignalReadReceipt:   a.SendSignalReadReceiptWithClient,
				SignalContacts:          a.SignalContacts,
				Reads:                   reads,
				V2Primary:               v2Primary,
				Client:                  a.GetClient,
				Events:                  events,
				IdentityName:            identityName,
				IsConnected:             isConnected,
				GoogleStatus:            googleStatus,
				GooglePhoneProtocol:     a.PhoneProtocols.Label,
				RecordGoogleSend:        recordGoogleSend,
				RecordGoogleSendError:   recordGoogleSendError,
				GooglePhoneResponding:   a.GooglePhoneResponding,
				MarkGoogleAuthExpired:   markGoogleAuthExpired,
				ReconnectGoogle:         reconnectGoogle,
				Unpair:                  unpairGoogle,
				WhatsAppStatus:          func() any { return a.WhatsAppStatus() },
				ConnectWhatsApp:         connectWhatsApp,
				PairWhatsAppPhone:       pairWhatsAppPhone,
				UnpairWhatsApp:          unpairWhatsApp,
				SignalStatus:            func() any { return a.SignalStatus() },
				ConnectSignal:           connectSignal,
				ReplaySignalRecovery:    a.ReplaySignalRecoveryQueue,
				UnpairSignal:            unpairSignal,
				LeaveWhatsAppGroup:      a.LeaveWhatsAppGroup,
				WhatsAppQRCode: func() (any, error) {
					return a.WhatsAppQRCode()
				},
				SignalQRCode: func() (any, error) {
					return a.SignalQRCode()
				},
				SendWhatsAppText:                    a.SendWhatsAppText,
				SendWhatsAppTextWithID:              a.SendWhatsAppTextWithID,
				EditWhatsAppMessage:                 a.EditWhatsAppMessage,
				SendWhatsAppReaction:                a.SendWhatsAppReaction,
				SendSignalText:                      a.SendSignalText,
				EditSignalMessage:                   a.EditSignalMessage,
				SendSignalMedia:                     a.SendSignalMedia,
				SendSignalReaction:                  a.SendSignalReaction,
				SendWhatsAppMedia:                   a.SendWhatsAppMedia,
				SendWhatsAppMediaContext:            a.SendWhatsAppMediaContext,
				SendWhatsAppMediaContextWithID:      a.SendWhatsAppMediaContextWithID,
				WhatsAppGIFTranscoderReady:          whatsapplive.HasGIFTranscoder,
				WhatsAppAnimatedWebPTranscoderReady: whatsapplive.HasAnimatedWebPTranscoder,
				WhatsAppAvatar:                      a.WhatsAppAvatar,
				DownloadWhatsAppMedia:               a.DownloadWhatsAppMedia,
				DownloadSignalMedia:                 a.DownloadSignalMedia,
				StartDeepBackfill:                   a.StartDeepBackfill,
				StartWindowBackfill:                 a.StartGoogleWindowBackfill,
				BackfillStatus:                      func() any { return a.GetBackfillProgress() },
				BackfillPhone:                       a.BackfillConversationByPhone,
				SyncGoogleContacts:                  a.SyncGoogleContacts,
			})
		} else {
			httpHandler = web.ProtectLocalControl(controlAuth.Handler(mcpHTTPHandler))
		}

		if !isLoopbackListenHost(host) {
			logger.Warn().Str("addr", listenAddr).Msg("Listening beyond loopback: every API and MCP request needs the control token, and the web UI needs a loopback Host, so reach it through a loopback port forward")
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
		var stop func()
		shutdown, stop = bindHTTPShutdown(srv)
		defer stop()
		go func() {
			if opts.web {
				logger.Info().Str("addr", listenAddr).Msg("Web UI available at " + baseURL)
				fmt.Fprintf(os.Stderr, "Open this single-use URL to authorize the web UI (it redirects without exposing the control token):\n%s\n", controlAuth.BootstrapURL(baseURL))
			}
			if opts.mcpSSE {
				logger.Info().Str("addr", listenAddr).Msg("MCP SSE available at " + baseURL + "/mcp/sse")
			}
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
	// transportless processes (at most one best-effort attempt per daemon
	// launch that gets this far, not per MCP client process). The stdio-only
	// shape never gets here: with --transports it returned at ServeStdio above.
	if !isDemo && transports && os.Getenv("OPENMESSAGE_TELEMETRY") == "1" {
		go func() {
			tc := telemetry.New(app.DefaultDataDir(), buildVersion, true)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			tc.MaybeSend(ctx, telemetrySnapshot(a, googleStatus))
		}()
	}

	// Block until signal
	<-shutdown
	logger.Info().Msg("Shutting down")
	return nil
}

func bindHTTPShutdown(srv *http.Server) (<-chan struct{}, func()) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	return ctx.Done(), func() {
		stop()
		srv.Close() // Unblock stalled writes before waiting for the encoder.
		web.WaitForVideoConversion()
	}
}

// clientProbeTimeout bounds the startup daemon probe in MCP client mode so a
// hung daemon cannot stall MCP initialization.
const clientProbeTimeout = 3 * time.Second

// localImportStopTimeout bounds RunServe shutdown waiting for active local
// import loops so a slow or hung external DB import cannot wedge exit.
const localImportStopTimeout = 3 * time.Second

func waitForWaitGroup(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// runServeMCPClient serves the MCP-stdio-only shape as a transportless client
// of the running OpenMessage daemon. It never starts transport supervisors,
// the v2 dispatcher/ingest stack, sync loops, schedulers, or telemetry:
// exactly one process (the app daemon) may own live platform connections,
// because WhatsApp and signal-cli treat a second concurrent login as
// credential theft and kill the session. Reads come from the local store,
// opened repair-free (app.NewClient) because the daemon owns the startup
// repair sweeps; sends and reactions route through the daemon's local HTTP
// API, mirroring the CLI send path.
func runServeMCPClient(logger zerolog.Logger, opts serveOptions) error {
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
			return err
		}
		v2Primary = mode.Primary
	}
	var v2Store *sqlite.Store
	if v2Primary {
		v2StorePath := filepath.Join(dataDir, "v2", "store.sqlite3")
		// The daemon owns v2 provisioning; a client must attach to an
		// existing store, never create one.
		if _, err := os.Stat(v2StorePath); err != nil {
			return fmt.Errorf("v2-primary reads selected but no migrated store at %s: %w", v2StorePath, err)
		}
		// Never migrate here: the daemon owns the store, and a migration's
		// write lock would stall its writes for the whole index build.
		opened, err := sqlite.OpenWithoutMigrating(v2StorePath)
		if err != nil {
			return fmt.Errorf("open v2 read store %q: %w", v2StorePath, clientStoreOpenError(err))
		}
		v2Store = opened
		defer func() {
			if err := v2Store.Close(); err != nil {
				logger.Warn().Err(err).Msg("Failed to close v2 read store")
			}
		}()
	}

	// NewClient, not New: MCP hosts spawn one of these processes per session,
	// and the daemon already repairs the shared store on its own startup —
	// N per-session repair sweeps against the live messages.db would be
	// redundant concurrent write bursts.
	a, err := app.NewClient(logger)
	if err != nil {
		return fmt.Errorf("init app: %w", err)
	}
	defer a.Close()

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
	logger.Info().Msg("Starting MCP stdio transport")
	return mcpserver.ServeStdio(mcpSrv)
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

// isLoopbackListenHost reports whether OPENMESSAGES_HOST binds only this
// machine's loopback interface.
func isLoopbackListenHost(host string) bool {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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
	enableExplicitTransportMode := func() {
		if opts.transportFlags {
			return
		}
		opts.transportFlags = true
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
// the built-in native refresh (macOS or Linux with a Chrome profile). When
// neither is available, the adapter classifies auth expiry as a blocked
// condition and the existing needs_repair status prompts a manual re-pair
// instead of spinning.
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
		cmd.WaitDelay = 500 * time.Millisecond
		env := os.Environ()
		if sessionPath != "" {
			env = withEnvOverride(env, "OPENMESSAGE_SESSION_PATH", sessionPath)
		}
		cmd.Env = env
		output, err := cmd.CombinedOutput()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				if errors.Is(ctxErr, context.DeadlineExceeded) {
					return fmt.Errorf("refresh Google cookies timed out after %s: %w", googleCookieRefreshTimeout, ctxErr)
				}
				return fmt.Errorf("refresh Google cookies: %w", ctxErr)
			}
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
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return fmt.Errorf("refresh Google cookies timed out after %s: %w", googleCookieRefreshTimeout, ctxErr)
			}
			return fmt.Errorf("refresh Google cookies: %w", ctxErr)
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

func withEnvOverride(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
}

// configureIncomingMessages reads a chat's mode from the store the page shows:
// v2 on a v2-primary install, else the legacy store. The messages carry legacy
// conversation IDs, which the v2 reads accept. Only the legacy store needs a
// step to bring a chat back from Archive; the v2 reads work that out.
func configureIncomingMessages(a *app.App, enabled bool, baseURL, identityName string, v2Primary bool, stack *v2Stack) *notify.MacOSNotifier {
	conversation, unarchive := a.Store.GetConversation, true
	if v2Primary && stack != nil {
		conversation, unarchive = v2read.New(stack.Store).GetConversation, false
	}
	macNotifier := notify.NewMacOSNotifier(a.Logger, enabled, baseURL, conversation, identityName)
	if macNotifier.Enabled() {
		a.Logger.Info().Msg("Native macOS notifications enabled for fresh inbound messages")
	}
	installIncomingMessageHandler(a, macNotifier, unarchive)
	return macNotifier
}

func installIncomingMessageHandler(a *app.App, notifier *notify.MacOSNotifier, unarchive bool) {
	a.OnIncomingMessage = func(message *db.Message) {
		if !notifier.Accept(message) {
			return
		}
		if unarchive {
			changed, err := a.Store.UnarchiveConversation(message.ConversationID)
			if err != nil {
				a.Logger.Debug().Err(err).Str("conv_id", message.ConversationID).Msg("Failed to unarchive conversation")
			} else if changed && a.OnConversationsChange != nil {
				a.OnConversationsChange()
			}
		}
		notifier.ShowAccepted(message)
	}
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

func proactiveGoogleCookieProfile(logger zerolog.Logger, nativeSupported func() bool) string {
	if os.Getenv("OPENMESSAGE_GOOGLE_PROACTIVE_COOKIE_REFRESH") != "1" {
		return ""
	}
	profile := strings.TrimSpace(os.Getenv("OPENMESSAGE_CHROME_PROFILE"))
	switch {
	case runtimeGOOS() != "linux":
		logger.Warn().Msg("Proactive Google cookie refresh is available on Linux only")
	case profile == "" || !nativeSupported():
		logger.Warn().Msg("Proactive Google cookie refresh needs a readable OPENMESSAGE_CHROME_PROFILE")
	case strings.TrimSpace(os.Getenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT")) != "":
		logger.Warn().Msg("Proactive Google cookie refresh is unavailable with a custom refresh script")
	default:
		return profile
	}
	return ""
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
