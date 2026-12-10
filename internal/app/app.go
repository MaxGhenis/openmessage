package app

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

// BackfillPhase represents the current phase of a deep backfill.
type BackfillPhase string

const (
	BackfillPhaseIdle     BackfillPhase = ""
	BackfillPhaseFolders  BackfillPhase = "folders"
	BackfillPhaseMessages BackfillPhase = "messages"
	BackfillPhaseContacts BackfillPhase = "contacts"
	BackfillPhaseDone     BackfillPhase = "done"
)

const maxErrorDetails = 100

// BackfillSnapshot is a point-in-time copy of backfill progress, safe to
// pass and marshal by value.
type BackfillSnapshot struct {
	Running            bool          `json:"running"`
	Phase              BackfillPhase `json:"phase"`
	FoldersScanned     int           `json:"folders_scanned"`
	ConversationsFound int           `json:"conversations_found"`
	MessagesFound      int           `json:"messages_found"`
	ContactsChecked    int           `json:"contacts_checked"`
	Errors             int           `json:"errors"`
	ErrorDetails       []string      `json:"error_details,omitempty"`
	// HistoryTeed counts fetched conversations and messages handed to v2
	// ingest; HistoryTeeFailed counts hand-offs v2 refused. A refused item is
	// still written to the legacy store unless the refusal was the generation
	// closing, which stops the catch-up. Both stay zero when v2 ingest is not
	// running.
	HistoryTeed      int `json:"history_teed"`
	HistoryTeeFailed int `json:"history_tee_failed"`
}

// BackfillProgress tracks the current state of a deep backfill operation.
type BackfillProgress struct {
	mu sync.Mutex
	BackfillSnapshot
}

// reset clears all fields for a fresh backfill run.
func (p *BackfillProgress) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Running = true
	p.Phase = BackfillPhaseFolders
	p.FoldersScanned = 0
	p.ConversationsFound = 0
	p.MessagesFound = 0
	p.ContactsChecked = 0
	p.Errors = 0
	p.ErrorDetails = nil
	p.HistoryTeed = 0
	p.HistoryTeeFailed = 0
}

// setPhase updates the current phase.
func (p *BackfillProgress) setPhase(phase BackfillPhase) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Phase = phase
}

// finish marks the backfill as complete.
func (p *BackfillProgress) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Running = false
	p.Phase = BackfillPhaseDone
}

// addError increments the error count and optionally records a detail string.
func (p *BackfillProgress) addError(detail string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Errors++
	if detail != "" && len(p.ErrorDetails) < maxErrorDetails {
		p.ErrorDetails = append(p.ErrorDetails, detail)
	}
}

// addHistory counts hand-offs of fetched history to v2 ingest.
func (p *BackfillProgress) addHistory(teed, failed int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.HistoryTeed += teed
	p.HistoryTeeFailed += failed
}

// add increments the given counters atomically.
func (p *BackfillProgress) add(conversations, messages, contacts, folders int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ConversationsFound += conversations
	p.MessagesFound += messages
	p.ContactsChecked += contacts
	p.FoldersScanned += folders
}

func (p *BackfillProgress) snapshot() BackfillSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := p.BackfillSnapshot
	if len(p.ErrorDetails) > 0 {
		cp.ErrorDetails = append([]string(nil), p.ErrorDetails...)
	}
	return cp
}

type App struct {
	clientMu            sync.RWMutex
	Client              *client.Client
	googleGeneration    *GoogleGeneration
	Store               *db.Store
	EventHandler        *client.EventHandler
	Logger              zerolog.Logger
	DataDir             string
	SessionPath         string
	WhatsAppSessionPath string
	SignalConfigPath    string
	// sendTextOverride lets tests substitute the scheduler's send. Nil in prod.
	sendTextOverride func(conversationID, body, replyToID string) (*db.Message, error)
	// sendMediaOverride lets tests substitute the scheduler's media send. Nil in prod.
	sendMediaOverride      func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error)
	Connected              atomic.Bool
	OnConversationsChange  func()
	OnIncomingMessage      func(*db.Message)
	OnMessagesChange       func(string)
	OnStatusChange         func(bool)
	OnTypingChange         func(conversationID, senderName, senderNumber string, typing bool)
	OnWhatsAppStatusChange func()
	OnSignalStatusChange   func()

	// gmClient is used by backfill methods. If nil, it's derived from Client.GM.
	// Set this field directly in tests to inject a mock.
	gmClient GMClient
	// gmHistory pairs with gmClient in tests: the history ingress catch-ups
	// hand fetched history to while the mock client is installed.
	gmHistory                 GoogleHistoryIngress
	BackfillProgress          BackfillProgress
	backfillRunning           atomic.Bool
	reconcileRunning          atomic.Bool
	reconcileMu               sync.Mutex
	reconcilePending          bool
	reconcilePendingReason    string
	avatarSyncMu              sync.Mutex
	avatarSyncOnce            sync.Once
	avatarSyncWG              sync.WaitGroup
	avatarSyncClosed          bool
	avatarSyncQueue           chan db.ContactAvatarCandidate
	avatarSyncStop            chan struct{}
	schedulerMu               sync.Mutex
	schedulerOnce             sync.Once
	schedulerStop             chan struct{}
	schedulerClosed           bool
	schedulerWG               sync.WaitGroup
	whatsAppMu                sync.Mutex
	WhatsApp                  *whatsapplive.Bridge
	whatsAppLifecycleMu       sync.RWMutex
	whatsAppLifecycleNotifier WhatsAppLifecycleNotifier
	signalMu                  sync.Mutex
	Signal                    *signallive.Bridge
	statusMu                  sync.Mutex
	googleLastError           string
	// A lapsed Google Messages linked-device session keeps reporting
	// Connected=true while every send comes back UNKNOWN (the phone has
	// silently unlinked us). Count consecutive non-SUCCESS Google sends so
	// the UI can surface a re-pair affordance even while "connected".
	googleSendFailures        atomic.Int32
	googleNeedsRepair         atomic.Bool
	googleAuthExpired         atomic.Bool
	googlePhoneResponding     atomic.Bool
	googlePhoneRespondingSeen atomic.Bool
	googleLifecycleMu         sync.RWMutex
	googleLifecycleNotifier   GoogleLifecycleNotifier
	googleRepairPaceMu        sync.RWMutex
	googlePull                googlePullHealth
	googleRepairPaceCount     func() uint64
	googleSupervisorStatus    func() (GoogleSupervisorStatus, bool)
	signalLifecycleMu         sync.RWMutex
	signalLifecycleNotifier   SignalLifecycleNotifier
	tempDataDir               string
	pendingMediaMu            sync.Mutex
	pendingMedia              map[string]struct{}
	liveConvMu                sync.Mutex
	liveConvApplyMu           sync.Mutex
	liveConvSeq               atomic.Uint64
	liveConvAt                map[string][]liveConvMark
}

type liveConvMark struct {
	seq  uint64
	tsMS int64
}

type GoogleStatusSnapshot struct {
	Connected    bool `json:"connected"`
	Paired       bool `json:"paired"`
	NeedsPairing bool `json:"needs_pairing"`
	// ClientLoaded is set while the backend holds a Google Messages client.
	// Paired only says session.json exists: a client that is still loaded
	// keeps rewriting that file on token refresh and cookie rotation even
	// after it is deleted. Unpair drops the client.
	ClientLoaded bool `json:"client_loaded"`
	// NeedsRepair is set when automatic recovery has stopped and a person
	// must act: sends keep failing while connected (the phone has likely
	// unlinked the device), or the supervisor has parked the account
	// (Supervisor.State "blocked"), or the cookie refresh keeps failing
	// (RepairFailing). An expired cookie that is still being refreshed is
	// not this: see AuthExpired and Reconnecting.
	NeedsRepair bool   `json:"needs_repair,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	// AuthExpired is set when Google rejects the web session cookies. Unlike a
	// true unpair, a cookie refresh plus reconnect can recover it.
	AuthExpired bool `json:"auth_expired,omitempty"`
	// PhoneResponding is false after libgm reports PhoneNotResponding. Before
	// such an event is observed, unknown is treated as healthy.
	PhoneResponding bool `json:"phone_responding"`
	// RepairsPaced counts automatic credential repairs the supervisor delayed
	// to honour the minimum repair interval. 0 through the healthy ~15-minute
	// heal cycle; a climbing count means cookies are being revoked within
	// minutes, which the pacing floor is throttling rather than hiding.
	RepairsPaced uint64 `json:"repairs_paced,omitempty"`
	// Reconnecting is set while the supervisor is working its way back to a
	// connection (connecting, backing off, or refreshing credentials) and
	// nothing needs a person yet.
	Reconnecting bool `json:"reconnecting,omitempty"`
	// RepairFailing is set once the cookie refresh has failed
	// GoogleRepairAttentionAfter times in a row. The supervisor keeps
	// retrying, but a refresh that keeps failing (Chrome signed out of
	// Google, keychain access denied) needs a person, so it also sets
	// NeedsRepair. It is never a reason to re-pair.
	RepairFailing bool `json:"repair_failing,omitempty"`
	// Supervisor is the connection supervisor's own view, including the last
	// credential repair. Absent outside the transport-owning daemon.
	Supervisor *GoogleSupervisorStatus `json:"supervisor,omitempty"`
	// PullHealth reports recent catch-up pulls (conversation listings and
	// targeted lookups). Its empty_with_local_history flag is set when pulls
	// return no data while the store holds this account's conversations, the
	// state push-only health checks can't see. Absent before the first pull.
	PullHealth *GooglePullHealthSnapshot `json:"pull_health,omitempty"`
}

// GoogleSupervisorStatus is the Google connection supervisor's state as
// /api/status reports it. Times are Unix milliseconds; zero means never.
type GoogleSupervisorStatus struct {
	State            string `json:"state"`
	Generation       uint64 `json:"generation"`
	ErrorClass       string `json:"error_class,omitempty"`
	ErrorFingerprint string `json:"error_fingerprint,omitempty"`
	// BlockReason says why State is "blocked" (bridge.BlockReason*).
	BlockReason string `json:"block_reason,omitempty"`
	// RetryAtMS is when the next reconnect or repair attempt is due.
	RetryAtMS int64              `json:"retry_at_ms,omitempty"`
	Repair    GoogleRepairStatus `json:"repair"`
}

// GoogleRepairStatus describes credential repair: the attempts in the
// current expiry episode and how the newest attempt went.
type GoogleRepairStatus struct {
	Attempts int `json:"attempts"`
	// ConsecutiveFailures counts failed attempts since the last success.
	ConsecutiveFailures int    `json:"consecutive_failures"`
	LastStartedMS       int64  `json:"last_started_ms,omitempty"`
	LastFinishedMS      int64  `json:"last_finished_ms,omitempty"`
	LastOutcome         string `json:"last_outcome,omitempty"`
	LastError           string `json:"last_error,omitempty"`
}

// GoogleRepairAttentionAfter is how many consecutive failed cookie
// refreshes make status ask for a person (repair_failing, needs_repair). With
// the 90 s repair pace and backoff, the third failure lands 3 to 4.5 minutes
// after the expiry when each refresh fails fast, and up to a minute later if
// every attempt runs into the 20 s refresh timeout: past the healthy heal
// time of under 2.5 minutes. A single hiccup heals on its first retry without
// anyone seeing it.
const GoogleRepairAttentionAfter = 3

// googleSupervisorWorking lists the states in which the supervisor is still
// trying on its own.
var googleSupervisorWorking = map[string]bool{
	"connecting":            true,
	"backoff":               true,
	"repairing_credentials": true,
}

// googleRepairThreshold is how many consecutive failed Google sends (with no
// success in between) flip the session into the "needs re-pair" state.
const googleRepairThreshold = 3

// RecordGoogleSendOutcome tracks Google Messages send results so a silently
// unlinked session (Connected=true, every send UNKNOWN) becomes visible. A
// single success clears the flag.
func (a *App) RecordGoogleSendOutcome(success bool) {
	a.RecordGoogleSendOutcomeWithPhone(success, true)
}

func (a *App) RecordGoogleSendOutcomeWithPhone(success bool, phoneResponding bool) {
	if success {
		a.RecordGooglePhoneResponding(true)
		a.googleSendFailures.Store(0)
		a.googleNeedsRepair.Store(false)
		return
	}
	if !phoneResponding {
		return
	}
	if a.googleSendFailures.Add(1) >= googleRepairThreshold {
		a.markGoogleNeedsRepairAndPark(errGoogleSendsRepeatedlyFailed)
	}
}

// RecordGoogleSendError handles send failures that happen before Google
// returns a SendMessageResponse status. Only auth/dead-session failures mark
// the session for re-pair; transient network errors should remain recoverable.
func (a *App) RecordGoogleSendError(err error) {
	// An account-switch answer (IsGoogleAccountSwitchError) is deliberately not
	// counted here: needs_repair parks the transport, and in that state push
	// is the only delivery still working. pull_health.account_switch reports it.
	if isGoogleAuthInvalid(err) {
		a.markGoogleNeedsRepairAndPark(err)
	}
}

// ClearGoogleRepairFlag resets the stuck-session state, e.g. after a fresh
// (re)connect or pairing where sends haven't been attempted yet.
func (a *App) ClearGoogleRepairFlag() {
	a.googleSendFailures.Store(0)
	a.googleNeedsRepair.Store(false)
}

// FlagGoogleNeedsRepair marks the Google Messages session as needing a manual
// re-pair (cookies expired and no automated refresh is available), so the
// reconnect watchdog stops retrying and the UI surfaces a "Re-pair" banner. The
// status change is emitted only on the false->true transition to avoid
// re-arming the watchdog in a loop.
func (a *App) FlagGoogleNeedsRepair() {
	if a.googleNeedsRepair.CompareAndSwap(false, true) {
		a.emitStatusChange(a.Connected.Load())
	}
}

// RecordGooglePhoneResponding tracks whether the paired Android phone is
// currently answering Google Messages requests. This is distinct from
// NeedsRepair: a non-responding phone may simply be off or offline.
func (a *App) RecordGooglePhoneResponding(responding bool) {
	a.googlePhoneResponding.Store(responding)
	a.googlePhoneRespondingSeen.Store(true)
}

// GooglePhoneResponding reports true until libgm explicitly says otherwise.
func (a *App) GooglePhoneResponding() bool {
	if !a.GooglePaired() || !a.googlePhoneRespondingSeen.Load() {
		return true
	}
	return a.googlePhoneResponding.Load()
}

func DefaultDataDir() string {
	if dir := os.Getenv("OPENMESSAGES_DATA_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "openmessage")
}

func DemoMode() bool {
	value := strings.TrimSpace(os.Getenv("OPENMESSAGES_DEMO"))
	if value == "" {
		return false
	}
	switch strings.ToLower(value) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// New opens the app state for store-owning entrypoints — the daemon and
// one-shot commands that may write (send, import) — and runs the startup
// repair sweeps that clean legacy artifacts out of messages.db.
func New(logger zerolog.Logger) (*App, error) {
	return newApp(logger, true)
}

// NewClient opens the app state exactly like New — same data-dir resolution
// and permission hardening, same store open (including schema migration) —
// but skips the startup repair sweeps, the only write-y startup step beyond
// the SQLite open itself. Per-session client processes use it: MCP hosts
// spawn one `serve --mcp-stdio` per session, so with many sessions open the
// daemon's live messages.db would otherwise absorb N concurrent repair-sweep
// write bursts at every session start. The daemon still repairs on each of
// its own startups via New, so the sweeps run once per daemon lifecycle
// instead of once per client process. Demo mode still seeds its isolated
// per-process temp store.
func NewClient(logger zerolog.Logger) (*App, error) {
	return newApp(logger, false)
}

func newApp(logger zerolog.Logger, runRepairSweeps bool) (*App, error) {
	dataDir := DefaultDataDir()
	tempDataDir := ""
	if DemoMode() {
		tmpDir, err := os.MkdirTemp("", "openmessage-demo-*")
		if err != nil {
			return nil, fmt.Errorf("create temp dir: %w", err)
		}
		dataDir = tmpDir
		tempDataDir = tmpDir
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		if tempDataDir != "" {
			_ = os.RemoveAll(tempDataDir)
		}
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	if err := os.Chmod(dataDir, 0700); err != nil {
		if tempDataDir != "" {
			_ = os.RemoveAll(tempDataDir)
		}
		return nil, fmt.Errorf("secure data dir: %w", err)
	}

	dbPath := filepath.Join(dataDir, "messages.db")
	sessionPath := filepath.Join(dataDir, "session.json")
	whatsAppSessionPath := filepath.Join(dataDir, "whatsapp-session.db")
	signalConfigPath := filepath.Join(dataDir, "signal-cli")
	for _, path := range []string{
		dbPath,
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
		sessionPath,
		sessionPath + ".tmp",
		whatsAppSessionPath,
		whatsAppSessionPath + "-wal",
		whatsAppSessionPath + "-shm",
		whatsAppSessionPath + "-journal",
	} {
		if err := chmodIfExists(path, 0600); err != nil {
			if tempDataDir != "" {
				_ = os.RemoveAll(tempDataDir)
			}
			return nil, fmt.Errorf("secure state file %q: %w", path, err)
		}
	}
	store, err := db.New(dbPath)
	if err != nil {
		if tempDataDir != "" {
			_ = os.RemoveAll(tempDataDir)
		}
		return nil, fmt.Errorf("open db: %w", err)
	}
	store.SetLogger(logger)
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := chmodIfExists(path, 0600); err != nil {
			store.Close()
			if tempDataDir != "" {
				_ = os.RemoveAll(tempDataDir)
			}
			return nil, fmt.Errorf("secure database file %q: %w", path, err)
		}
	}
	if runRepairSweeps {
		repairStartupArtifacts(logger, store)
	}

	// Seed demo data
	if DemoMode() {
		if err := store.SeedDemo(); err != nil {
			store.Close()
			if tempDataDir != "" {
				_ = os.RemoveAll(tempDataDir)
			}
			return nil, fmt.Errorf("seed demo data: %w", err)
		}
		logger.Info().
			Str("data_dir", dataDir).
			Str("db", dbPath).
			Msg("Demo mode — using isolated fake data")
	}

	app := &App{
		Store:               store,
		Logger:              logger,
		DataDir:             dataDir,
		SessionPath:         sessionPath,
		WhatsAppSessionPath: whatsAppSessionPath,
		SignalConfigPath:    signalConfigPath,
		tempDataDir:         tempDataDir,
	}
	return app, nil
}

// repairStartupArtifacts runs the write-y startup repair sweeps that clean
// legacy artifacts out of the store. Every sweep is idempotent and
// best-effort: failures are logged, never fatal. Only store-owning
// entrypoints (New) run them; per-session clients (NewClient) must not.
func repairStartupArtifacts(logger zerolog.Logger, store *db.Store) {
	if report, err := store.RepairLegacyArtifacts(); err != nil {
		logger.Warn().Err(err).Msg("Failed to repair legacy message artifacts")
	} else {
		if report.DeletedWhatsAppReactionPlaceholders > 0 {
			logger.Info().
				Int("deleted", report.DeletedWhatsAppReactionPlaceholders).
				Msg("Removed legacy WhatsApp reaction placeholder rows")
		}
		if report.DeletedWhatsAppUnsupportedRows > 0 {
			logger.Info().
				Int("deleted", report.DeletedWhatsAppUnsupportedRows).
				Msg("Removed legacy WhatsApp unsupported placeholder rows")
		}
		if report.DeletedSignalReactionPlaceholders > 0 {
			logger.Info().
				Int("deleted", report.DeletedSignalReactionPlaceholders).
				Msg("Removed legacy Signal reaction placeholder rows")
		}
		if report.FixedSignalBlankMessages > 0 {
			logger.Info().
				Int("fixed", report.FixedSignalBlankMessages).
				Msg("Repaired blank legacy Signal message rows")
		}
		if report.RemainingWhatsAppMediaPlaceholders > 0 {
			logger.Info().
				Int("count", report.RemainingWhatsAppMediaPlaceholders).
				Msg("Legacy WhatsApp media placeholders remain without downloadable metadata")
		}
		if report.FixedGoogleOutgoingAttributionRows > 0 {
			logger.Info().
				Int("fixed", report.FixedGoogleOutgoingAttributionRows).
				Msg("Repaired legacy Google Messages outgoing attribution rows")
		}
		if report.FixedConversationDisplayProtocols > 0 {
			logger.Info().
				Int("fixed", report.FixedConversationDisplayProtocols).
				Msg("Backfilled missing conversation display protocols from message statuses")
		}
	}
	// Drop conversations that a contentless stub (e.g. a group reaction arriving
	// as an empty message in a 1:1 thread) wrongly floated to the top of recents.
	if fixed, err := store.RepairContentlessRecency(); err != nil {
		logger.Warn().Err(err).Msg("Failed to repair contentless conversation recency")
	} else if fixed > 0 {
		logger.Info().Int("fixed", fixed).Msg("Repaired conversations floated up by contentless messages")
	}
	if converted, err := store.RepairTapbacks(); err != nil {
		logger.Warn().Err(err).Msg("Failed to convert legacy iMessage tapbacks to reactions")
	} else if converted > 0 {
		logger.Info().Int("converted", converted).Msg("Converted iMessage tapback texts into reactions")
	}
	if removed, err := store.RepairEmptyStubMessages(); err != nil {
		logger.Warn().Err(err).Msg("Failed to remove empty stub messages")
	} else if removed > 0 {
		logger.Info().Int("removed", removed).Msg("Removed empty stub messages")
	}
	if removed, err := store.RepairOrphanTmpMessages(); err != nil {
		logger.Warn().Err(err).Msg("Failed to remove orphaned tmp outgoing placeholders")
	} else if removed > 0 {
		logger.Info().Int("removed", removed).Msg("Removed orphaned tmp outgoing placeholders")
	}
	if !Sandboxed() && LocalImportEnabled("whatsapp") {
		if mediaRepair, err := repairLegacyWhatsAppMedia(store); err != nil {
			logger.Warn().Err(err).Msg("Failed to repair legacy WhatsApp media placeholders")
		} else if mediaRepair.MessagesRepaired > 0 {
			logger.Info().
				Int("repaired", mediaRepair.MessagesRepaired).
				Int("skipped", mediaRepair.MessagesSkipped).
				Msg("Repaired legacy WhatsApp media placeholders from local desktop store")
		}
	}
}

func chmodIfExists(path string, mode os.FileMode) error {
	if err := os.Chmod(path, mode); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func LocalIdentityName() string {
	if name := os.Getenv("OPENMESSAGES_MY_NAME"); name != "" {
		return name
	}
	if currentUser, err := user.Current(); err == nil {
		if currentUser.Name != "" {
			return currentUser.Name
		}
		if currentUser.Username != "" {
			return currentUser.Username
		}
	}
	return "Me"
}

func Sandboxed() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("OPENMESSAGES_APP_SANDBOX")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("OPENMESSAGES_APP_SANDBOX")), "true")
}

func (a *App) GetClient() *client.Client {
	a.clientMu.RLock()
	defer a.clientMu.RUnlock()
	return a.Client
}

func (a *App) setClient(cli *client.Client) {
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	a.Client = cli
}

func (a *App) LoadAndConnect() error {
	sessionData, err := client.LoadSession(a.SessionPath)
	if err != nil {
		a.setGoogleLastError(err.Error())
		return fmt.Errorf("load session (run 'gmessages-mcp pair' first): %w", err)
	}

	cli, err := client.NewFromSession(sessionData, a.Logger)
	if err != nil {
		a.setGoogleLastError(err.Error())
		return fmt.Errorf("create client: %w", err)
	}
	a.setClient(cli)

	a.EventHandler = &client.EventHandler{
		Store:       a.Store,
		Logger:      a.Logger,
		SessionPath: a.SessionPath,
		Client:      cli,
		OnConversationsChange: func() {
			a.emitConversationsChange()
		},
		OnIncomingMessage: a.OnIncomingMessage,
		OnPendingMedia: func(conversationID, messageID string) {
			a.StartPendingMediaRefresh(conversationID, messageID)
		},
		OnMessagesChange: func(conversationID string) {
			a.emitMessagesChange(conversationID)
		},
		OnTypingChange:           a.OnTypingChange,
		OnGoogleAvatarCandidates: a.QueueGoogleAvatarCandidates,
		OnRealtimeGapRecovered: func(reason string) {
			a.StartRecentReconcile(reason)
		},
		OnLiveConversation:        a.recordLiveConversation,
		WithLiveConversationWrite: a.WithLiveConversationApply,
		OnPhoneRespondingChange: func(responding bool) {
			a.RecordGooglePhoneResponding(responding)
			if !responding {
				a.setGoogleLastError("Your phone isn't responding to OpenMessage right now; make sure it's on and online.")
			} else {
				a.clearGoogleLastErrorIf("Your phone isn't responding to OpenMessage right now; make sure it's on and online.")
			}
			a.emitStatusChange(a.Connected.Load())
		},
		OnConnectionLost: func() {
			// Transient: keep the session so the reconnect watchdog can
			// recover without a manual re-pair.
			a.Connected.Store(false)
			a.setGoogleLastError("Google Messages connection lost; reconnecting…")
			a.emitStatusChange(false)
			a.Logger.Warn().Msg("Google Messages connection lost; will attempt to reconnect")
		},
		OnSessionInvalid: func() {
			a.Connected.Store(false)
			a.setClient(nil)
			if err := os.Remove(a.SessionPath); err != nil && !os.IsNotExist(err) {
				a.Logger.Warn().Err(err).Msg("Failed to remove invalidated Google Messages session")
			}
			a.setGoogleLastError("Google Messages session invalidated; pair again")
			a.emitStatusChange(false)
			a.Logger.Warn().Msg("Disconnected from Google Messages")
		},
	}
	// Wrap the handler so a panic on a malformed event can't kill libgm's
	// single long-poll goroutine (it has no recover() of its own). A dead
	// goroutine would freeze SMS while Connected stayed true — the zombie. On
	// panic, mark disconnected so the reconnect watchdog re-establishes the
	// long-poll.
	cli.GM.SetEventHandler(func(evt any) {
		defer func() {
			if r := recover(); r != nil {
				a.Logger.Error().
					Interface("panic", r).
					Bytes("stack", debug.Stack()).
					Msg("Recovered from panic in Google Messages event handler")
				a.Connected.Store(false)
				a.setGoogleLastError("Google Messages sync interrupted; reconnecting…")
				a.emitStatusChange(false)
			}
		}()
		a.EventHandler.Handle(evt)
	})

	if err := cli.GM.Connect(context.Background()); err != nil {
		a.setGoogleLastError(err.Error())
		// A 401/UNAUTHENTICATED on connect or token refresh means the session
		// is genuinely dead — the phone unlinked this device. Retrying can't
		// recover it, so flag it for re-pair (the reconnect watchdog backs off
		// on this, and the UI surfaces a "Re-pair" banner) instead of looping
		// "reconnecting…" forever with a bare 401 the user can't act on.
		if isGoogleAuthInvalid(err) {
			a.googleNeedsRepair.Store(true)
		}
		return fmt.Errorf("connect: %w", err)
	}
	// A clean connect proves the session is alive; clear any prior stuck/dead
	// state (also covers the path right after re-pairing).
	a.ClearGoogleRepairFlag()
	a.googleAuthExpired.Store(false)
	a.RecordGooglePhoneResponding(true)
	a.Connected.Store(true)
	a.setGoogleLastError("")
	a.emitStatusChange(true)
	a.Logger.Info().Msg("Connected to Google Messages")
	a.StartGoogleContactSync()
	return nil
}

// isGoogleAuthInvalid reports whether a Google Messages connect/refresh error
// means the stored credentials are dead (re-pair required) rather than a
// transient network failure (reconnect will recover).
func isGoogleAuthInvalid(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "invalid authentication credentials") ||
		strings.Contains(m, "unauthenticated") ||
		strings.Contains(m, "http 401") ||
		(strings.Contains(m, "refresh auth token") && strings.Contains(m, "401"))
}

// Unpair deletes the session file so the app can re-pair.
func (a *App) Unpair() error {
	a.Connected.Store(false)
	a.setGoogleLastError("")
	a.emitStatusChange(false)
	if cli := a.GetClient(); cli != nil {
		cli.GM.Disconnect()
		a.setClient(nil)
	}
	if err := os.Remove(a.SessionPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove session: %w", err)
	}
	a.Logger.Info().Msg("Unpaired — session deleted")
	return nil
}

// getGMClient returns the GMClient for backfill operations.
// Uses the injected mock if set, otherwise wraps the real libgm client.
func (a *App) getGMClient() GMClient {
	if a.gmClient != nil {
		return a.gmClient
	}
	if cli := a.GetClient(); cli != nil {
		return newRealGMClient(cli.GM)
	}
	return nil
}

func (a *App) backfillClientStillCurrent(token any) bool {
	if token == nil {
		return false
	}
	if a.gmClient != nil {
		return a.gmClient == token
	}
	if cli := a.GetClient(); cli != nil {
		return cli.GM == token
	}
	return false
}

func (a *App) StartDeepBackfill() bool {
	if !a.beginBackfill() {
		return false
	}
	go a.deepBackfill()
	return true
}

func (a *App) StartRecentReconcile(reason string) bool {
	if reason == "supervisor_reconnected" {
		if gen := a.currentGoogleGeneration(); gen != nil && gen.hasInitialGap.Load() {
			if !gen.initialGapClaimed.CompareAndSwap(false, true) {
				return false
			}
		}
	}
	return a.queueOrStartRecentReconcile(reason)
}

func (a *App) startRecentReconcileForInitialGap(reason string, gen *GoogleGeneration) bool {
	if gen != nil && !gen.initialGapClaimed.CompareAndSwap(false, true) {
		return false
	}
	return a.queueOrStartRecentReconcile(reason)
}

func (a *App) queueOrStartRecentReconcile(reason string) bool {
	a.reconcileMu.Lock()
	if a.backfillRunning.Load() || !a.reconcileRunning.CompareAndSwap(false, true) {
		a.reconcilePending = true
		a.reconcilePendingReason = reason
		a.reconcileMu.Unlock()
		return false
	}
	a.reconcilePending = false
	a.reconcilePendingReason = ""
	a.reconcileMu.Unlock()
	go a.runRecentReconcileLoop(reason)
	return true
}

func (a *App) runRecentReconcileLoop(reason string) {
	for {
		a.reconcileRecentConversations(reason)
		a.reconcileMu.Lock()
		if !a.reconcilePending || a.backfillRunning.Load() {
			a.reconcileRunning.Store(false)
			a.reconcileMu.Unlock()
			return
		}
		reason = a.reconcilePendingReason
		a.reconcilePending = false
		a.reconcilePendingReason = ""
		a.reconcileMu.Unlock()
	}
}

func (a *App) currentGoogleGeneration() *GoogleGeneration {
	if a == nil {
		return nil
	}
	a.clientMu.RLock()
	gen := a.googleGeneration
	a.clientMu.RUnlock()
	return gen
}

// WithLiveConversationApply serializes live conversation sequence recording and
// ingress/store writes with reconcile's authoritative tie-breaking writes.
func (a *App) WithLiveConversationApply(fn func()) {
	if fn == nil {
		return
	}
	if a == nil {
		fn()
		return
	}
	a.liveConvApplyMu.Lock()
	defer a.liveConvApplyMu.Unlock()
	fn()
}

func (a *App) currentLiveConversationSeq() uint64 {
	if a == nil {
		return 0
	}
	return a.liveConvSeq.Load()
}

func (a *App) recordLiveConversation(convID string, protocolTS int64) {
	if a == nil {
		return
	}
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return
	}
	if protocolTS < 0 {
		protocolTS = 0
	}
	seq := a.liveConvSeq.Add(1)
	a.liveConvMu.Lock()
	if a.liveConvAt == nil {
		a.liveConvAt = make(map[string][]liveConvMark)
	}
	marks := a.liveConvAt[convID]
	for len(marks) > 0 && marks[len(marks)-1].tsMS <= protocolTS {
		marks = marks[:len(marks)-1]
	}
	marks = append(marks, liveConvMark{seq: seq, tsMS: protocolTS})
	if len(marks) > 64 {
		// Carry the highest timestamp from evicted marks into the oldest kept
		// mark so delayed older pushes cannot evict protection for a recent tie.
		excess := len(marks) - 64
		maxDroppedTS := marks[0].tsMS
		for _, dropped := range marks[1:excess] {
			if dropped.tsMS > maxDroppedTS {
				maxDroppedTS = dropped.tsMS
			}
		}
		if maxDroppedTS > marks[excess].tsMS {
			marks[excess].tsMS = maxDroppedTS
		}
		copy(marks, marks[excess:])
		marks = marks[:64]
	}
	a.liveConvAt[convID] = marks
	a.liveConvMu.Unlock()
}

func (a *App) hasLiveConversationSince(convID string, sinceSeq uint64, minProtocolTS int64) bool {
	if a == nil {
		return false
	}
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return false
	}
	if minProtocolTS < 0 {
		minProtocolTS = 0
	}
	a.liveConvMu.Lock()
	marks := a.liveConvAt[convID]
	var matched bool
	for _, mark := range marks {
		if mark.seq > sinceSeq && mark.tsMS >= minProtocolTS {
			matched = true
			break
		}
	}
	a.liveConvMu.Unlock()
	return matched
}

var pendingMediaRefreshSchedule = []time.Duration{
	0,
	2 * time.Second,
	6 * time.Second,
	15 * time.Second,
}

func (a *App) StartPendingMediaRefresh(conversationID, messageID string) bool {
	conversationID = strings.TrimSpace(conversationID)
	messageID = strings.TrimSpace(messageID)
	if conversationID == "" || messageID == "" || a.backfillRunning.Load() {
		return false
	}

	key := conversationID + "|" + messageID
	a.pendingMediaMu.Lock()
	if a.pendingMedia == nil {
		a.pendingMedia = make(map[string]struct{})
	}
	if _, exists := a.pendingMedia[key]; exists {
		a.pendingMediaMu.Unlock()
		return false
	}
	a.pendingMedia[key] = struct{}{}
	a.pendingMediaMu.Unlock()

	go func() {
		defer func() {
			a.pendingMediaMu.Lock()
			delete(a.pendingMedia, key)
			a.pendingMediaMu.Unlock()
		}()
		a.refreshPendingMediaMessageWithSchedule(conversationID, messageID, pendingMediaRefreshSchedule)
	}()
	return true
}

func (a *App) GooglePaired() bool {
	_, err := os.Stat(a.SessionPath)
	return err == nil
}

func (a *App) GoogleStatus() GoogleStatusSnapshot {
	a.statusMu.Lock()
	lastError := a.googleLastError
	a.statusMu.Unlock()
	connected := a.Connected.Load()
	paired := a.GooglePaired()
	supervisor := a.googleSupervisorSnapshot()
	blocked := supervisor != nil && supervisor.State == "blocked"
	repairFailing := paired && supervisor != nil && supervisor.State == "repairing_credentials" &&
		supervisor.Repair.ConsecutiveFailures >= GoogleRepairAttentionAfter
	needsRepair := paired && (a.googleNeedsRepair.Load() || blocked || repairFailing)
	return GoogleStatusSnapshot{
		Connected:    connected,
		Paired:       paired,
		NeedsPairing: !connected && !paired,
		ClientLoaded: a.GetClient() != nil,
		// needs_repair surfaces whenever automatic recovery has given up and
		// a session file still exists: a zombie (connected, sends fail), a
		// terminal failure, or a parked supervisor. An expired cookie that the
		// supervisor is still refreshing is auth_expired + reconnecting, not
		// this; telling the user to re-pair then risks pairing throttles for
		// nothing. A refresh that keeps failing counts too (repair_failing):
		// it needs a person, though not a re-pair.
		NeedsRepair:     needsRepair,
		LastError:       lastError,
		AuthExpired:     a.googleAuthExpired.Load(),
		PhoneResponding: a.GooglePhoneResponding(),
		RepairsPaced:    a.GoogleRepairsPaced(),
		Reconnecting: paired && !connected && !needsRepair &&
			supervisor != nil && googleSupervisorWorking[supervisor.State],
		RepairFailing: repairFailing,
		Supervisor:    supervisor,
		PullHealth:    a.GooglePullHealth(),
	}
}

// SetGoogleSupervisorStatus installs the reader of the Google supervisor's
// state for status surfaces. Only the transport-owning daemon has one.
func (a *App) SetGoogleSupervisorStatus(read func() (GoogleSupervisorStatus, bool)) {
	a.googleRepairPaceMu.Lock()
	a.googleSupervisorStatus = read
	a.googleRepairPaceMu.Unlock()
}

func (a *App) googleSupervisorSnapshot() *GoogleSupervisorStatus {
	a.googleRepairPaceMu.RLock()
	read := a.googleSupervisorStatus
	a.googleRepairPaceMu.RUnlock()
	if read == nil {
		return nil
	}
	status, ok := read()
	if !ok {
		return nil
	}
	return &status
}

// SetGoogleRepairPaceCounter installs the supervisor's paced-repair counter so
// status surfaces can report it. Only the transport-owning daemon builds a
// credential repairer; everyone else (client mode, demo) reports 0.
func (a *App) SetGoogleRepairPaceCounter(count func() uint64) {
	a.googleRepairPaceMu.Lock()
	a.googleRepairPaceCount = count
	a.googleRepairPaceMu.Unlock()
}

// GoogleRepairsPaced reports how many automatic Google credential repairs have
// been delayed by the minimum-repair-interval floor. See
// GoogleStatusSnapshot.RepairsPaced.
func (a *App) GoogleRepairsPaced() uint64 {
	a.googleRepairPaceMu.RLock()
	count := a.googleRepairPaceCount
	a.googleRepairPaceMu.RUnlock()
	if count == nil {
		return 0
	}
	return count()
}

func (a *App) AnyConnected() bool {
	if a.Connected.Load() {
		return true
	}
	if a.WhatsAppStatus().Connected {
		return true
	}
	if a.SignalStatus().Connected {
		return true
	}
	return false
}

func (a *App) ReconnectGoogleMessages() error {
	if a.Connected.Load() && a.GetClient() != nil {
		a.googleAuthExpired.Store(false)
		a.setGoogleLastError("")
		return nil
	}
	if cli := a.GetClient(); cli != nil {
		cli.GM.Disconnect()
		a.setClient(nil)
	}
	return a.LoadAndConnect()
}

func (a *App) setGoogleLastError(message string) {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	a.googleLastError = strings.TrimSpace(message)
}

func (a *App) clearGoogleLastErrorIf(message string) {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	if a.googleLastError == strings.TrimSpace(message) {
		a.googleLastError = ""
	}
}

func (a *App) beginBackfill() bool {
	return a.backfillRunning.CompareAndSwap(false, true)
}

func (a *App) endBackfill() {
	a.reconcileMu.Lock()
	a.backfillRunning.Store(false)
	var startReason string
	var start bool
	if a.reconcilePending && a.reconcileRunning.CompareAndSwap(false, true) {
		startReason = a.reconcilePendingReason
		a.reconcilePending = false
		a.reconcilePendingReason = ""
		start = true
	}
	a.reconcileMu.Unlock()
	if start {
		go a.runRecentReconcileLoop(startReason)
	}
}

func (a *App) emitConversationsChange() {
	if a.OnConversationsChange != nil {
		a.OnConversationsChange()
	}
}

func (a *App) emitMessagesChange(conversationID string) {
	if a.OnMessagesChange != nil {
		a.OnMessagesChange(conversationID)
	}
}

func (a *App) emitStatusChange(connected bool) {
	if a.OnStatusChange != nil {
		a.OnStatusChange(connected)
	}
}

func (a *App) IsDeepBackfillRunning() bool {
	return a.backfillRunning.Load()
}

// GetBackfillProgress returns a snapshot of the current backfill progress.
func (a *App) GetBackfillProgress() BackfillSnapshot {
	snap := a.BackfillProgress.snapshot()
	// A shallow Backfill (startup catch-up) holds the same mutual-exclusion
	// guard (backfillRunning) without populating the deep-backfill progress
	// struct. Reflect the guard here so status never reports "idle" while a
	// sync is actually running — otherwise a concurrent deep-backfill request
	// is rejected as "already running" while this status shows nothing going
	// on, which looks like a phantom/zombie state.
	if a.backfillRunning.Load() {
		snap.Running = true
	}
	return snap
}

func (a *App) Close() {
	a.StopScheduler()
	a.StopGoogleAvatarSync()
	if cli := a.GetClient(); cli != nil {
		cli.GM.Disconnect()
	}
	if signal := a.GetSignal(); signal != nil {
		if err := signal.Close(); err != nil {
			a.Logger.Warn().Err(err).Msg("Failed to close Signal bridge")
		}
	}
	if wa := a.GetWhatsApp(); wa != nil {
		if err := wa.Close(); err != nil {
			a.Logger.Warn().Err(err).Msg("Failed to close WhatsApp bridge")
		}
	}
	if a.Store != nil {
		a.Store.Close()
	}
	if a.tempDataDir != "" {
		if err := os.RemoveAll(a.tempDataDir); err != nil {
			a.Logger.Warn().Err(err).Str("dir", a.tempDataDir).Msg("Failed to remove demo temp data dir")
		}
	}
}
