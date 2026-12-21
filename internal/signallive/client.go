package signallive

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"rsc.io/qr"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const (
	receivePoisonLimit    = 2
	receiveRecoveryWindow = 30 * time.Second
	reactionMatchWindow   = 15 * time.Second
	sendTimeout           = 20 * time.Second
	syncRequestTimeout    = 10 * time.Second
	postLinkProbeTimeout  = 5 * time.Second
	versionProbeTimeout   = 5 * time.Second
	historySyncQuietAfter = 45 * time.Second

	// receiveAccountInvalidLimit is how many consecutive receive attempts must
	// report an account-invalid error ("not registered" / "authorization
	// failed" / "invalid account") before the generation parks reauth. Receive
	// errors are server-backed evidence, so the bar stays low — a genuinely
	// unlinked account fails every attempt and still parks within seconds —
	// but a single glitched invocation can no longer latch a permanent park.
	receiveAccountInvalidLimit = 2

	// accountProbeAttemptTimeout bounds one listAccounts invocation inside the
	// receive-start probe. The probe used to run on the bare generation
	// context; a signal-cli hang (account-db contention) would stall the
	// generation instead of failing an attempt that the retry loop can pace.
	accountProbeAttemptTimeout = 30 * time.Second

	// accountUnreadableStreakLimit is how many consecutive generations the
	// local account probe must stay empty — while accounts.json still lists a
	// linked account — before the bridge parks reauth under
	// SignalAccountUnreadableFingerprint. One empty probe is routine at boot
	// (signal-cli races its own account bootstrap); a persistent
	// listAccounts/accounts.json disagreement is real and must still surface.
	accountUnreadableStreakLimit = 3

	signalGetSenderPoisonFingerprint = "incoming_message_get_sender_content_null"
)

var minimumSignalCLIVersion = signalCLIVersion{major: 0, minor: 14, patch: 10}

type signalCLIVersion struct {
	major int
	minor int
	patch int
}

func parseSignalCLIVersion(output []byte) (signalCLIVersion, bool) {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(sanitizeSignalOutput(line))
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] != "signal-cli" {
				continue
			}
			parts := strings.Split(fields[i+1], ".")
			if len(parts) != 3 {
				continue
			}
			major, majorErr := strconv.Atoi(parts[0])
			minor, minorErr := strconv.Atoi(parts[1])
			patch, patchErr := strconv.Atoi(parts[2])
			if majorErr == nil && minorErr == nil && patchErr == nil {
				return signalCLIVersion{major: major, minor: minor, patch: patch}, true
			}
		}
	}
	return signalCLIVersion{}, false
}

func (v signalCLIVersion) less(other signalCLIVersion) bool {
	if v.major != other.major {
		return v.major < other.major
	}
	if v.minor != other.minor {
		return v.minor < other.minor
	}
	return v.patch < other.patch
}

func (v signalCLIVersion) String() string {
	return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
}

var (
	now = time.Now

	// accountProbeRetryDelays paces the in-generation listAccounts retries: a
	// transient failure of signal-cli's per-account check (network not up at
	// login-time autostart, a server hiccup) reports zero accounts with exit 0
	// (observed live 2026-07-24 and 2026-08-06: empty probe, link intact) and
	// usually recovers within seconds. Swapped by tests to keep them fast.
	accountProbeRetryDelays = []time.Duration{2 * time.Second, 4 * time.Second}

	signalCLILookPath     = exec.LookPath
	signalCLIStat         = os.Stat
	probeSignalCLIVersion = func(ctx context.Context) ([]byte, error) {
		executable := signalCLIExecutable()
		tmpDir, cleanupTmp, tmpErr := newSignalRunTmpDir()
		if tmpErr != nil {
			tmpDir = ""
		}
		cmd := exec.CommandContext(ctx, executable, append(signalCLITmpDirArgs(executable, tmpDir), "--version")...)
		if tmpErr == nil {
			cmd.Env = signalCLIEnv(os.Environ(), tmpDir)
			defer cleanupTmp()
		}
		configureSignalCancel(cmd)
		return cmd.CombinedOutput()
	}

	runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		executable := signalCLIExecutable()
		tmpDir, cleanupTmp, tmpErr := newSignalRunTmpDir()
		if tmpErr != nil {
			tmpDir = ""
		}
		commandArgs := append(signalCLITmpDirArgs(executable, tmpDir), "--config", configDir)
		cmd := exec.CommandContext(ctx, executable, append(commandArgs, args...)...)
		if tmpErr == nil {
			cmd.Env = signalCLIEnv(os.Environ(), tmpDir)
			defer cleanupTmp()
		}
		configureSignalCancel(cmd)
		return cmd.CombinedOutput()
	}

	startSignalLink = startSignalLinkDirect
)

// configureSignalCancel asks for a graceful stop before the hard kill so
// the JVM gets a chance to run its shutdown hooks (which include libsignal
// temp cleanup) and flush output when a context deadline fires.
const signalStopGrace = 3 * time.Second

func configureSignalCancel(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = signalStopGrace
}

type Callbacks struct {
	OnConversationsChange  func()
	OnIncomingMessage      func(*db.Message)
	OnReadReceiptCandidate func(bridge.ReadReceiptCandidate)
	OnMessagesChange       func(string)
	OnStatusChange         func()
	OnTypingChange         func(conversationID, senderName, senderNumber string, typing bool)
}

// PollerFailureKind is the transport-local terminal classification emitted by
// the retained signal-cli receive poller. The bridge adapter translates these
// values to bridge.FailureClass without making signallive depend on the generic
// bridge package.
type PollerFailureKind string

const (
	PollerFailureTransient PollerFailureKind = "transient"
	PollerFailureReauth    PollerFailureKind = "reauth_required"
	PollerFailureUpgrade   PollerFailureKind = "upgrade_required"
	PollerFailureUnpaired  PollerFailureKind = "unpaired"
)

const (
	SignalCLIVersionFingerprint        = "signal_cli_too_old"
	SignalAccountInvalidFingerprint    = "signal_account_invalid"
	SignalReceiveFailureFingerprint    = "signal_receive_failed"
	SignalAccountProbeFingerprint      = "signal_account_probe_failed"
	SignalReceivePanicFingerprint      = "signal_receive_panic"
	SignalPairingIncompleteFingerprint = "signal_pairing_incomplete"

	// SignalAccountProbeEmptyFingerprint marks a transient generation exit
	// where listAccounts succeeded but reported no accounts while
	// accounts.json still lists a linked one. The supervisor retries it on
	// ordinary backoff; it never trips the non-transient circuit.
	SignalAccountProbeEmptyFingerprint = "signal_account_probe_empty"

	// SignalAccountUnreadableFingerprint marks the reauth park reached only
	// after accountUnreadableStreakLimit consecutive generations of the probe
	// disagreeing with accounts.json. Unlike SignalAccountInvalidFingerprint
	// (server-backed receive failures, or an account missing from disk too)
	// its evidence is an ambiguous empty listAccounts — a transient failure
	// of signal-cli's account check looks identical to a deregistered device
	// — so the cmd-layer park retest is allowed to re-probe it periodically
	// instead of waiting forever for a manual /api/signal/connect. A genuine
	// deregistration stays cheap under that retest: signal-cli persists
	// "registered": false after the server 403, and every later probe fails
	// locally without network traffic.
	SignalAccountUnreadableFingerprint = "signal_account_unreadable"
)

// PollerExit is the terminal result of exactly one retained poller lifecycle.
// A zero Kind is a caller-requested stop.
type PollerExit struct {
	Kind        PollerFailureKind
	Operation   string
	Fingerprint string
	Err         error
}

// PollerActivity is evidence that the retained receive machinery advanced.
// Expected idle completions count: they prove signal-cli returned control to
// the poller even when the account had no incoming messages.
type PollerActivity struct {
	At     time.Time
	Detail string
}

// PollerRun is a token-bound view of one link/probe/receive generation. Done
// resolves only after the existing link/receive goroutine has returned.
type PollerRun interface {
	Ready() <-chan struct{}
	Activity() <-chan PollerActivity
	Done() <-chan PollerExit
	Stop(context.Context) error
}

type pollerRun struct {
	ready       chan struct{}
	activity    chan PollerActivity
	done        chan PollerExit
	stopped     chan struct{}
	cancel      context.CancelFunc
	readyOnce   sync.Once
	finishOnce  sync.Once
	stoppedOnce sync.Once
}

func newPollerRun(parent context.Context) (*pollerRun, context.Context) {
	ctx, cancel := context.WithCancel(parent)
	return &pollerRun{
		ready:    make(chan struct{}),
		activity: make(chan PollerActivity, 1),
		done:     make(chan PollerExit, 1),
		stopped:  make(chan struct{}),
		cancel:   cancel,
	}, ctx
}

func (r *pollerRun) Ready() <-chan struct{} { return r.ready }

func (r *pollerRun) Activity() <-chan PollerActivity { return r.activity }

func (r *pollerRun) Done() <-chan PollerExit { return r.done }

func (r *pollerRun) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("signal poller: nil stop context")
	}
	r.cancel()
	select {
	case <-r.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *pollerRun) markReady() {
	r.readyOnce.Do(func() { close(r.ready) })
}

// beatFunc is beat for a caller that may hold no run (the legacy loop).
func (r *pollerRun) beatFunc() func(detail string) {
	if r == nil {
		return nil
	}
	return r.beat
}

func (r *pollerRun) beat(detail string) {
	activity := PollerActivity{At: now(), Detail: detail}
	select {
	case r.activity <- activity:
		return
	default:
	}
	select {
	case <-r.activity:
	default:
	}
	select {
	case r.activity <- activity:
	default:
	}
}

func (r *pollerRun) finish(exit PollerExit) {
	r.finishOnce.Do(func() {
		r.done <- exit
		close(r.done)
		close(r.activity)
	})
}

func (r *pollerRun) markStopped() {
	r.stoppedOnce.Do(func() { close(r.stopped) })
}

type StatusSnapshot struct {
	Connected       bool   `json:"connected"`
	Connecting      bool   `json:"connecting"`
	Paired          bool   `json:"paired"`
	Pairing         bool   `json:"pairing"`
	Account         string `json:"account,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	QRAvailable     bool   `json:"qr_available"`
	QRUpdatedAt     int64  `json:"qr_updated_at,omitempty"`
	UpgradeRequired bool   `json:"upgrade_required,omitempty"`
	// NeedsReauth is set when signal-cli reports that the stored account is
	// no longer registered / authorized (e.g. user re-registered Signal on a
	// new phone, or the linked device was unlinked remotely). When true,
	// automatic reconnects stop — the user has to visit Platforms and
	// re-pair manually. The UI should surface this prominently; otherwise
	// Signal silently stops receiving with no indication. The one exception
	// is the signal_account_unreadable park, whose only evidence is local
	// (signal-cli could not read an account that accounts.json still lists):
	// the cmd-layer park retest re-probes that state on a slow cadence, so a
	// transient false park heals without a manual /api/signal/connect.
	NeedsReauth     bool                   `json:"needs_reauth,omitempty"`
	HistorySync     *HistorySyncSnapshot   `json:"history_sync,omitempty"`
	ReceiveRecovery *ReceiveRecoveryStatus `json:"receive_recovery,omitempty"`
}

type HistorySyncSnapshot struct {
	Running               bool  `json:"running"`
	StartedAt             int64 `json:"started_at,omitempty"`
	CompletedAt           int64 `json:"completed_at,omitempty"`
	ImportedConversations int   `json:"imported_conversations,omitempty"`
	ImportedMessages      int   `json:"imported_messages,omitempty"`
}

type ReceiveRecoveryStatus struct {
	PendingCount    int    `json:"pending_count"`
	LastIssueAt     int64  `json:"last_issue_at,omitempty"`
	LastIssueReason string `json:"last_issue_reason,omitempty"`
}

type QRSnapshot struct {
	UpdatedAt  int64  `json:"updated_at,omitempty"`
	PNGDataURL string `json:"png_data_url,omitempty"`

	URI string `json:"-"`
}

type participantJSON struct {
	Name   string `json:"name"`
	Number string `json:"number"`
	IsMe   bool   `json:"is_me,omitempty"`
}

type storedReaction struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

type Bridge struct {
	mu         sync.RWMutex
	recoveryMu sync.Mutex
	walMu      sync.Mutex
	walMemory  []signalReceiveRecoveryRecord
	daemonMu   sync.RWMutex
	daemon     SignalDaemon

	attachmentSemOnce sync.Once
	attachmentSem     chan struct{}

	store     *db.Store
	logger    zerolog.Logger
	configDir string
	callbacks Callbacks

	ingressObserver    func(IngressLine)
	ingressObserverID  uint64
	hadIngressObserver bool
	ingressRejected    atomic.Uint64
	walRetained        atomic.Bool

	connected  bool
	connecting bool
	pairing    bool
	account    string
	lastError  string
	qr         QRSnapshot
	// needsReauth is set when signal-cli reports the stored account is no
	// longer registered / authorized. Cleared on successful pair or
	// reconnect. While set, the lifecycle reports reauth_required so the
	// supervisor parks instead of retrying a known-bad account.
	needsReauth bool
	// upgradeRequired is a terminal receive state for an unsupported
	// signal-cli version or its known poison-envelope crash. Automatic
	// reconnects stay parked until a manual connect re-runs the version gate.
	upgradeRequired bool
	// probeEmptyStreak counts consecutive receive generations whose local
	// account probe stayed empty (or reported account-invalid text) while
	// accounts.json still listed a linked account. It gates the
	// signal_account_unreadable reauth park: one boot-time race must not park
	// a valid link, but a persistent listAccounts/accounts.json disagreement
	// still surfaces needs_reauth. Reset by a successful probe or an unpair.
	probeEmptyStreak int

	pairCancel        context.CancelFunc
	receiveCancel     context.CancelFunc
	receiveToken      uint64
	groupNames        map[string]string
	contactByACI      map[string]string
	observedPhoneACIs map[string]map[string]struct{}
	groupsLoaded      bool
	contactsLoaded    bool
	historySync       struct {
		startedAt             int64
		lastImportAt          int64
		importedConversations int
		importedMessages      int
	}
	lastReceiveRecoveryAt int64
	lastTmpSweep          time.Time

	// wg tracks background goroutines (link, receive loop, metadata refresh,
	// sweeps, sync requests) so Close can wait for them to finish. Without
	// the join, reuse of package state after Close — tests swapping stubs or
	// serve restarting a bridge — races with loops that are still draining.
	wg sync.WaitGroup
}

// goTracked runs fn on a goroutine that Close waits for.
func (b *Bridge) goTracked(fn func()) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		fn()
	}()
}

type signalReceiveRecoveryRecord struct {
	TimestampMS      int64             `json:"timestamp_ms"`
	Account          string            `json:"account,omitempty"`
	Reason           string            `json:"reason"`
	Error            string            `json:"error,omitempty"`
	AttachmentErrors map[string]string `json:"attachment_errors,omitempty"`
	Raw              string            `json:"raw"`
}

type signalReceivePayload struct {
	Account  string               `json:"account"`
	Envelope signalEnvelope       `json:"envelope"`
	Result   *signalReceiveResult `json:"result,omitempty"`
}

type signalReceiveResult struct {
	Account  string         `json:"account"`
	Envelope signalEnvelope `json:"envelope"`
}

type signalEnvelope struct {
	Source                  string               `json:"source"`
	SourceName              string               `json:"sourceName"`
	SourceNumber            string               `json:"sourceNumber"`
	SourceUUID              string               `json:"sourceUuid"`
	SourceServiceID         string               `json:"sourceServiceId"`
	Timestamp               int64                `json:"timestamp"`
	ServerReceivedTimestamp int64                `json:"serverReceivedTimestamp"`
	DataMessage             *signalDataMessage   `json:"dataMessage"`
	EditMessage             *signalEditMessage   `json:"editMessage"`
	SyncMessage             *signalSyncMessage   `json:"syncMessage"`
	TypingMessage           *signalTypingMessage `json:"typingMessage"`
}

type signalSyncMessage struct {
	SentMessage *signalSentMessage `json:"sentMessage"`
}

type signalDataMessage struct {
	Timestamp          int64                `json:"timestamp"`
	Message            string               `json:"message"`
	GroupInfo          *signalGroupInfo     `json:"groupInfo"`
	Attachments        []signalAttachment   `json:"attachments"`
	Mentions           []signalMention      `json:"mentions"`
	Reaction           *signalReaction      `json:"reaction"`
	Quote              *signalQuotedMessage `json:"quote"`
	IsExpirationUpdate bool                 `json:"isExpirationUpdate"`
	ViewOnce           bool                 `json:"viewOnce"`
	Payment            json.RawMessage      `json:"payment"`
	Previews           []json.RawMessage    `json:"previews"`
	Sticker            json.RawMessage      `json:"sticker"`
	RemoteDelete       json.RawMessage      `json:"remoteDelete"`
	Contacts           []json.RawMessage    `json:"contacts"`
	PollCreate         json.RawMessage      `json:"pollCreate"`
	PollVote           json.RawMessage      `json:"pollVote"`
	PollTerminate      json.RawMessage      `json:"pollTerminate"`
	StoryContext       json.RawMessage      `json:"storyContext"`
	PinMessage         json.RawMessage      `json:"pinMessage"`
	UnpinMessage       json.RawMessage      `json:"unpinMessage"`
	AdminDelete        json.RawMessage      `json:"adminDelete"`
}

type signalSentMessage struct {
	Timestamp            int64                `json:"timestamp"`
	Message              string               `json:"message"`
	Destination          string               `json:"destination"`
	DestinationNumber    string               `json:"destinationNumber"`
	DestinationE164      string               `json:"destinationE164"`
	DestinationUUID      string               `json:"destinationUuid"`
	DestinationServiceID string               `json:"destinationServiceId"`
	EditMessage          *signalEditMessage   `json:"editMessage"`
	GroupInfo            *signalGroupInfo     `json:"groupInfo"`
	Attachments          []signalAttachment   `json:"attachments"`
	Mentions             []signalMention      `json:"mentions"`
	Reaction             *signalReaction      `json:"reaction"`
	Quote                *signalQuotedMessage `json:"quote"`
	IsExpirationUpdate   bool                 `json:"isExpirationUpdate"`
	ViewOnce             bool                 `json:"viewOnce"`
	Payment              json.RawMessage      `json:"payment"`
	Previews             []json.RawMessage    `json:"previews"`
	Sticker              json.RawMessage      `json:"sticker"`
	RemoteDelete         json.RawMessage      `json:"remoteDelete"`
	Contacts             []json.RawMessage    `json:"contacts"`
	PollCreate           json.RawMessage      `json:"pollCreate"`
	PollVote             json.RawMessage      `json:"pollVote"`
	PollTerminate        json.RawMessage      `json:"pollTerminate"`
	StoryContext         json.RawMessage      `json:"storyContext"`
	PinMessage           json.RawMessage      `json:"pinMessage"`
	UnpinMessage         json.RawMessage      `json:"unpinMessage"`
	AdminDelete          json.RawMessage      `json:"adminDelete"`
}

type signalGroupInfo struct {
	GroupID   string `json:"groupId"`
	Title     string `json:"title"`
	GroupName string `json:"groupName"`
	Type      string `json:"type"`
}

type signalEditMessage struct {
	TargetSentTimestamp int64              `json:"targetSentTimestamp"`
	DataMessage         *signalDataMessage `json:"dataMessage"`
}

type signalAttachment struct {
	ContentType string `json:"contentType"`
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	Caption     string `json:"caption"`
	// Size is the sender's declared plaintext size; signal-cli prints null
	// when the pointer carries none.
	Size *int64 `json:"size"`
}

type signalMention struct {
	Number          string `json:"number"`
	RecipientNumber string `json:"recipientNumber"`
	Recipient       string `json:"recipient"`
}

type signalReaction struct {
	Emoji                 string `json:"emoji"`
	TargetAuthor          string `json:"targetAuthor"`
	TargetAuthorNumber    string `json:"targetAuthorNumber"`
	TargetAuthorUUID      string `json:"targetAuthorUuid"`
	TargetAuthorACI       string `json:"targetAuthorAci"`
	TargetAuthorServiceID string `json:"targetAuthorServiceId"`
	TargetSentTimestamp   int64  `json:"targetSentTimestamp"`
	IsRemove              bool   `json:"isRemove"`
	Target                struct {
		Timestamp       int64  `json:"timestamp"`
		Author          string `json:"author"`
		AuthorNumber    string `json:"authorNumber"`
		AuthorUUID      string `json:"authorUuid"`
		AuthorACI       string `json:"authorAci"`
		AuthorServiceID string `json:"authorServiceId"`
	} `json:"target"`
}

type signalQuotedMessage struct {
	SentAtMS     int64  `json:"id"` // signal-cli's name for the quoted message's time
	Author       string `json:"author"`
	AuthorNumber string `json:"authorNumber"`
	AuthorUUID   string `json:"authorUuid"`
}

type signalTypingMessage struct {
	Action    string           `json:"action"`
	GroupID   string           `json:"groupId"`
	GroupInfo *signalGroupInfo `json:"groupInfo"`
}

// Envelope is the pure signal-cli receive envelope shared by the retained
// legacy receiver and the v2 durable decoder. The alias deliberately keeps a
// single JSON shape instead of maintaining a second field-by-field parser.
type Envelope = signalEnvelope

// DataMessage, SentMessage, Reaction, and Attachment expose the nested pure
// envelope values needed by the v2 decoder without moving transport behavior
// out of signallive.
type DataMessage = signalDataMessage
type SentMessage = signalSentMessage
type QuotedMessage = signalQuotedMessage

// QuoteAuthor returns the normalized raw quote author address from q.
func QuoteAuthor(q *QuotedMessage) string {
	if q == nil {
		return ""
	}
	return normalizeSignalAddress(firstNonEmpty(q.AuthorNumber, q.AuthorUUID, q.Author))
}

type Reaction = signalReaction
type Attachment = signalAttachment

// IngressLine is one captured Signal receive line plus what the bridge
// learned about it while capturing it.
type IngressLine struct {
	Account                string
	Line                   []byte
	ResolvedSource         string
	ResolvedDestination    string
	ResolvedReactionTarget string
	ResolvedQuoteAuthor    string
	ResolvedConversationID string
	// AttachmentErrors maps an attachment id in Line to the failure signal-cli
	// logged while downloading it during the receive call that printed Line.
	// signal-cli prints and acknowledges the envelope after such a failure and
	// never downloads that attachment again (see ErrAttachmentNotStored). Nil
	// when every attachment downloaded, and for replayed lines, whose call
	// output is gone.
	AttachmentErrors map[string]string
}

// ObserveIngress installs the one pre-dispatch Signal receive observer. A
// later registration supersedes an earlier one; the returned function only
// removes the registration it created.
func (b *Bridge) ObserveIngress(observer func(account string, line []byte, resolvedSource string, resolvedDestination string)) func() {
	if observer == nil {
		return b.ObserveIngressLine(nil)
	}
	return b.ObserveIngressLine(func(captured IngressLine) {
		observer(captured.Account, captured.Line, captured.ResolvedSource, captured.ResolvedDestination)
	})
}

// ObserveIngressLine is ObserveIngress for observers that also want the
// capture-time detail IngressLine carries. Both install the same single
// observer slot.
func (b *Bridge) ObserveIngressLine(observer func(IngressLine)) func() {
	if b == nil {
		return func() {}
	}
	b.mu.Lock()
	b.ingressObserverID++
	registrationID := b.ingressObserverID
	b.ingressObserver = observer
	if observer != nil {
		b.hadIngressObserver = true
	}
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			if b.ingressObserverID == registrationID {
				b.ingressObserver = nil
			}
			b.mu.Unlock()
		})
	}
}

func (b *Bridge) ingressObserverState() (active, hadEver bool) {
	if b == nil {
		return false, false
	}
	b.mu.RLock()
	active = b.ingressObserver != nil
	hadEver = b.hadIngressObserver
	b.mu.RUnlock()
	return active, hadEver
}

func (b *Bridge) shouldPreserveWAL(rejectBefore uint64) bool {
	if b == nil {
		return false
	}
	active, hadObserver := b.ingressObserverState()
	return b.ingressRejected.Load() != rejectBefore || (hadObserver && !active)
}

func (b *Bridge) observeIngress(captured IngressLine) {
	if b == nil {
		return
	}
	b.mu.RLock()
	observer := b.ingressObserver
	hadObserver := b.hadIngressObserver
	b.mu.RUnlock()
	if observer == nil {
		if hadObserver {
			b.ingressRejected.Add(1)
		}
		return
	}
	captured.Line = bytes.Clone(captured.Line)
	defer func() {
		if recovered := recover(); recovered != nil {
			b.ingressRejected.Add(1)
			b.logger.Warn().
				Interface("panic", recovered).
				Bytes("stack", debug.Stack()).
				Msg("Recovered from panic in Signal ingress observer")
		}
	}()
	observer(captured)
}

// ReportIngressStale records that the active generation gate rejected an
// ingress frame (ErrStaleGeneration) during teardown so WAL replay preserves it.
func (b *Bridge) ReportIngressStale() {
	if b == nil {
		return
	}
	b.ingressRejected.Add(1)
}

// ReportIngressError lets the lifecycle adapter log an isolated durable-tee
// failure through the bridge's configured logger without coupling signallive
// to the generic bridge package.
func (b *Bridge) ReportIngressError(err error) {
	if b == nil || err == nil {
		return
	}
	b.ingressRejected.Add(1)
	b.logger.Warn().Err(err).Msg("Signal durable ingress tee failed; legacy receive continued")
}

func New(configDir string, store *db.Store, logger zerolog.Logger, callbacks Callbacks) (*Bridge, error) {
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return nil, fmt.Errorf("create Signal config dir: %w", err)
	}
	bridge := &Bridge{
		store:        store,
		logger:       logger,
		configDir:    configDir,
		callbacks:    callbacks,
		groupNames:   map[string]string{},
		contactByACI: map[string]string{},
	}
	bridge.account = bridge.firstStoredAccount()
	bridge.lastTmpSweep = now()
	bridge.goTracked(func() { sweepSignalTmpRoot(logger, signalRunTmpMaxAge) })
	if bridge.account != "" {
		// Only a paired install can have produced libsignal litter, so the
		// legacy system-temp sweep stays scoped to installs that ran the
		// bridge before per-run temp dirs existed.
		bridge.goTracked(func() { sweepLegacyLibsignalTemp(logger) })
	}
	return bridge, nil
}

func signalCLIExecutable() string {
	if override := strings.TrimSpace(os.Getenv("OPENMESSAGES_SIGNAL_CLI")); override != "" {
		return override
	}
	if resolved, err := signalCLILookPath("signal-cli"); err == nil && strings.TrimSpace(resolved) != "" {
		return resolved
	}
	for _, candidate := range []string{
		"/opt/homebrew/bin/signal-cli",
		"/usr/local/bin/signal-cli",
		"/opt/local/bin/signal-cli",
	} {
		if _, err := signalCLIStat(candidate); err == nil {
			return candidate
		}
	}
	return "signal-cli"
}

func (b *Bridge) ConnectIfPaired() error {
	b.mu.Lock()
	if b.pairing || b.connecting || b.connected || b.upgradeRequired {
		b.mu.Unlock()
		return nil
	}
	if b.account == "" {
		b.account = b.firstStoredAccount()
	}
	if b.account == "" {
		b.mu.Unlock()
		return nil
	}
	b.connecting = true
	b.lastError = ""
	account := b.account
	b.mu.Unlock()
	b.emitStatusChange()
	b.goTracked(func() { b.startReceiveLoop(account, false) })
	return nil
}

func (b *Bridge) Connect() error {
	b.mu.Lock()
	if b.account == "" {
		b.account = b.firstStoredAccount()
	}
	if b.account != "" {
		if b.pairing || b.connecting || b.connected {
			b.mu.Unlock()
			return nil
		}
		b.connecting = true
		b.needsReauth = false
		b.upgradeRequired = false
		b.lastError = ""
		account := b.account
		b.mu.Unlock()
		b.emitStatusChange()
		b.goTracked(func() { b.startReceiveLoop(account, false) })
		return nil
	}
	if b.pairing || b.connecting {
		b.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.pairCancel = cancel
	b.pairing = true
	b.connecting = true
	b.needsReauth = false
	b.upgradeRequired = false
	b.lastError = ""
	b.qr = QRSnapshot{}
	b.mu.Unlock()
	b.emitStatusChange()
	b.goTracked(func() { b.runLink(ctx) })
	return nil
}

// StartPoller starts one manual Signal lifecycle for bridge.Supervisor. It
// preserves Connect's behavior: an existing account re-runs the version gate
// and retained receive poller, while an unpaired account runs the existing QR
// link flow and hands directly into that same poller after a successful scan.
// The method returns after the tracked goroutine is admitted; signal-cli work
// remains asynchronous.
func (b *Bridge) StartPoller(ctx context.Context) (PollerRun, error) {
	if ctx == nil {
		return nil, errors.New("signal poller: nil start context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	b.mu.Lock()
	if b.account == "" {
		b.account = b.firstStoredAccount()
	}
	if b.pairing || b.connecting || b.connected {
		b.mu.Unlock()
		return nil, errors.New("signal poller lifecycle is already active")
	}

	run, runCtx := newPollerRun(ctx)
	account := b.account
	b.connecting = true
	b.needsReauth = false
	b.upgradeRequired = false
	b.lastError = ""
	if account == "" {
		b.pairing = true
		b.pairCancel = run.cancel
		b.qr = QRSnapshot{}
	}
	b.mu.Unlock()
	b.emitStatusChange()

	b.wg.Add(1)
	go func() {
		var exit PollerExit
		if account == "" {
			exit = b.runLinkPoller(runCtx, run)
		} else {
			exit = b.runReceiveLoop(runCtx, account, false, run)
		}
		// Done is the retained link/receive loop's terminal result. Metadata/WAL
		// replay remains host-scoped, as before, and Bridge.Close joins it before
		// App closes the store.
		run.finish(exit)
		b.wg.Done()
		run.markStopped()
	}()
	return run, nil
}

func (b *Bridge) Unpair() error {
	return b.UnpairContext(context.Background())
}

// UnpairContext bounds the join before signal-cli state is removed. The
// context-free Unpair method remains for legacy callers.
func (b *Bridge) UnpairContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("signal unpair: nil context")
	}
	b.cancelBackgroundWork(true)
	// Wait for in-flight loops before removing the config dir: a draining
	// receive poll may still be writing WAL/recovery files inside it, and
	// RemoveAll on a directory that's being written to fails part-way.
	joined := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := os.RemoveAll(b.configDir); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove Signal config dir: %w", err)
	}
	b.walMu.Lock()
	b.walMemory = nil
	b.walRetained.Store(false)
	b.walMu.Unlock()
	b.mu.Lock()
	b.connected = false
	b.connecting = false
	b.pairing = false
	b.account = ""
	b.needsReauth = false
	b.upgradeRequired = false
	b.probeEmptyStreak = 0
	b.lastError = ""
	b.qr = QRSnapshot{}
	b.hadIngressObserver = b.ingressObserver != nil
	b.walRetained.Store(false)
	clear(b.groupNames)
	clear(b.contactByACI)
	b.groupsLoaded = false
	b.contactsLoaded = false
	b.historySync = struct {
		startedAt             int64
		lastImportAt          int64
		importedConversations int
		importedMessages      int
	}{}
	b.lastReceiveRecoveryAt = 0
	b.mu.Unlock()
	b.emitStatusChange()
	return nil
}

func (b *Bridge) Status() StatusSnapshot {
	b.mu.RLock()
	account := b.account
	if account == "" {
		account = b.firstStoredAccount()
	}
	snapshot := StatusSnapshot{
		Connected:       b.connected,
		Connecting:      b.connecting,
		Paired:          account != "",
		Pairing:         b.pairing,
		Account:         account,
		LastError:       b.lastError,
		QRAvailable:     b.qr.URI != "",
		QRUpdatedAt:     b.qr.UpdatedAt,
		UpgradeRequired: b.upgradeRequired,
		NeedsReauth:     b.needsReauth,
		HistorySync:     b.historySyncSnapshotLocked(),
	}
	b.mu.RUnlock()
	snapshot.ReceiveRecovery = b.receiveRecoveryStatus()
	return snapshot
}

// InputFingerprint captures the paired account and signal-cli executable
// identity used by a blocked generation. It is intentionally cheap and does
// not execute signal-cli; a manual reconnect can therefore notice an upgraded
// binary without creating a second lifecycle owner.
func (b *Bridge) InputFingerprint() string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "config=%s\n", b.configDir)
	accountsPath := filepath.Join(b.configDir, "data", "accounts.json")
	if data, err := os.ReadFile(accountsPath); err == nil {
		_, _ = hash.Write(data)
	} else {
		_, _ = fmt.Fprintf(hash, "accounts_error=%v\n", err)
	}
	executable := signalCLIExecutable()
	_, _ = fmt.Fprintf(hash, "executable=%s\n", executable)
	if info, err := os.Stat(executable); err == nil {
		_, _ = fmt.Fprintf(
			hash,
			"mode=%s\nsize=%d\nmtime=%d\n",
			info.Mode(),
			info.Size(),
			info.ModTime().UnixNano(),
		)
	} else {
		_, _ = fmt.Fprintf(hash, "executable_error=%v\n", err)
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil))
}

// ApplyPollerFailure keeps the legacy Signal status projection aligned when a
// send path, rather than the receive loop, terminates the active generation.
// Cancellation/join remains the adapter's responsibility.
func (b *Bridge) ApplyPollerFailure(exit PollerExit) {
	if exit.Err == nil {
		return
	}
	b.mu.Lock()
	// Once the receive loop has established a terminal condition, a racing
	// ordinary send failure cannot downgrade it and accidentally resume churn.
	if b.upgradeRequired && exit.Kind != PollerFailureUpgrade {
		b.mu.Unlock()
		return
	}
	if b.needsReauth && exit.Kind == PollerFailureTransient {
		b.mu.Unlock()
		return
	}
	b.connected = false
	b.connecting = false
	b.lastError = exit.Err.Error()
	switch exit.Kind {
	case PollerFailureReauth:
		b.needsReauth = true
		b.upgradeRequired = false
	case PollerFailureUpgrade:
		b.needsReauth = false
		b.upgradeRequired = true
	case PollerFailureTransient:
		b.needsReauth = false
		b.upgradeRequired = false
	}
	b.mu.Unlock()
	b.emitStatusChange()
}

func (b *Bridge) ReplayReceiveRecoveryQueue() error {
	account, err := b.usableAccount()
	if err != nil {
		return err
	}
	b.replayReceiveRecoveryQueue(account)
	return nil
}

func (b *Bridge) QRCode() (QRSnapshot, error) {
	b.mu.RLock()
	snap := b.qr
	b.mu.RUnlock()
	if snap.URI == "" {
		return snap, fmt.Errorf("no active Signal QR code")
	}
	code, err := qr.Encode(snap.URI, qr.M)
	if err != nil {
		return QRSnapshot{}, fmt.Errorf("encode Signal QR: %w", err)
	}
	snap.PNGDataURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG())
	return snap, nil
}

const SignalEditWindow = bridge.SignalEditWindow

var (
	ErrEditTargetNotFound  = errors.New("signal edit target not found")
	ErrEditNotEditable     = errors.New("signal message cannot be edited")
	ErrEditWindowExpired   = errors.New("signal edit window expired")
	ErrReplyTargetNotFound = errors.New("signal reply target not found")
)

func (b *Bridge) SendText(conversationID, body, replyToID string) (*db.Message, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, errors.New("signal message body is required")
	}

	account, timestampMS, err := b.sendTextRequestWithAccount(conversationID, body, ReplyTarget{RemoteID: replyToID})
	if err != nil {
		return nil, err
	}

	remoteID := strconv.FormatInt(timestampMS, 10)
	messageID := "signal:" + remoteID
	senderName := firstNonEmpty(os.Getenv("OPENMESSAGES_MY_NAME"), "Me")
	msg := &db.Message{
		MessageID:      messageID,
		ConversationID: conversationID,
		SenderName:     senderName,
		SenderNumber:   account,
		Body:           body,
		TimestampMS:    timestampMS,
		Status:         "sent",
		IsFromMe:       true,
		ReplyToID:      strings.TrimSpace(replyToID),
		SourcePlatform: "signal",
		SourceID:       remoteID,
	}
	return msg, nil
}

// SendTextRequest sends one text message through signal-cli's structured JSON
// path and returns Signal's canonical outgoing identity. Signal uses the send
// timestamp as its message ID; the durable request ID remains local dedupe
// metadata until reconciliation can make uncertain retries safe. A zero reply
// sends no quote.
func (b *Bridge) SendTextRequest(conversationID, body string, reply ReplyTarget) (timestampMS int64, err error) {
	_, timestampMS, err = b.sendTextRequestWithAccount(conversationID, body, reply)
	return timestampMS, err
}

func (b *Bridge) sendTextRequestWithAccount(conversationID, body string, reply ReplyTarget) (account string, timestampMS int64, err error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", 0, errors.New("signal message body is required")
	}

	account, err = b.usableAccount()
	if err != nil {
		return "", 0, err
	}
	target, isGroup, err := b.resolveOutboundConversationTarget(conversationID)
	if err != nil {
		return "", 0, err
	}

	params := map[string]any{"account": account, "message": body}
	quoteSpec, err := b.replyQuoteSpec(conversationID, reply, account)
	if err != nil {
		return "", 0, err
	}
	applyQuoteRPCParams(params, quoteSpec)
	signalRecipientParams(params, target, isGroup)

	timestampMS, err = b.callDaemonSend("send Signal message", "parse Signal text send result", params)
	return account, timestampMS, err
}

var errSignalDaemonNotRunning = errors.New("signal daemon is not running")

func signalRecipientParams(params map[string]any, target string, isGroup bool) {
	if isGroup {
		params["groupId"] = target
	} else {
		params["recipients"] = []string{target}
	}
}

func (b *Bridge) callDaemon(timeout time.Duration, method string, params map[string]any) (json.RawMessage, []byte, error, bool) {
	return b.callDaemonContext(context.Background(), timeout, method, params)
}

func (b *Bridge) callDaemonContext(parent context.Context, timeout time.Duration, method string, params map[string]any) (json.RawMessage, []byte, error, bool) {
	return b.callDaemonContextWithDaemon(parent, b.activeDaemon(), timeout, method, params)
}

func (b *Bridge) callDaemonContextWithDaemon(parent context.Context, daemon SignalDaemon, timeout time.Duration, method string, params map[string]any) (json.RawMessage, []byte, error, bool) {
	if daemon == nil {
		return nil, nil, errSignalDaemonNotRunning, false
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	result, err := daemon.Call(ctx, method, params)
	if err != nil {
		timedOut := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil
		errData := extractRPCResponseData(err)
		if len(errData) == 0 {
			errData = []byte(err.Error())
		}
		return nil, errData, err, timedOut
	}
	return result, nil, nil, false
}

func (b *Bridge) callDaemonCommand(op, method string, params map[string]any) error {
	return b.callDaemonCommandContext(context.Background(), op, method, params)
}

func (b *Bridge) callDaemonCommandContext(ctx context.Context, op, method string, params map[string]any) error {
	return b.callDaemonCommandContextWithDaemon(ctx, b.activeDaemon(), op, method, params)
}

func (b *Bridge) callDaemonCommandContextWithDaemon(ctx context.Context, daemon SignalDaemon, op, method string, params map[string]any) error {
	_, errData, err, _ := b.callDaemonContextWithDaemon(ctx, daemon, sendTimeout, method, params)
	if err == nil {
		return nil
	}
	if errors.Is(err, errSignalDaemonNotRunning) || isDaemonPreWriteError(err) || isDaemonPreDispatchRPCError(err) {
		return commandNotDispatchedError(op, err, errData)
	}
	return commandError(op, err, errData)
}

func (b *Bridge) callDaemonSend(sendOp, parseOp string, params map[string]any) (int64, error) {
	result, errData, commandErr, timedOut := b.callDaemon(sendTimeout, "send", params)
	if errors.Is(commandErr, errSignalDaemonNotRunning) || isDaemonPreWriteError(commandErr) {
		return 0, commandNotDispatchedError(sendOp, commandErr, errData)
	}
	output := []byte(result)
	if commandErr != nil {
		output = errData
	}
	return classifySignalSendResult(sendOp, parseOp, output, commandErr, timedOut)
}

func classifySignalSendResult(sendOp, parseOp string, output []byte, commandErr error, timedOut bool) (int64, error) {
	timestampMS, resultErr := parseSignalSendResult(output)
	if commandErr != nil {
		if isDaemonPreWriteError(commandErr) ||
			(!timedOut && (signalSendConfirmedNotDispatched(resultErr) || isDaemonPreDispatchRPCError(commandErr))) {
			return 0, commandNotDispatchedError(
				sendOp,
				errors.Join(commandErr, resultErr),
				output,
			)
		}
		return 0, commandError(sendOp, commandErr, output)
	}
	if resultErr != nil {
		if signalSendConfirmedNotDispatched(resultErr) {
			return 0, commandNotDispatchedError(sendOp, resultErr, output)
		}
		var partial *signalSendRecipientResultsError
		if !errors.As(resultErr, &partial) || partial.allRecipientsFailed || timestampMS <= 0 {
			return 0, commandError(parseOp, resultErr, output)
		}
	}
	return timestampMS, nil
}

// SendEditRequest edits an existing Signal message via the Signal daemon
// JSON-RPC send path without reading or mutating legacy stored state.
func (b *Bridge) SendEditRequest(conversationID, targetRemoteID, newBody string, quote ReplyTarget) (int64, error) {
	return b.SendEditRequestForAuthor(conversationID, targetRemoteID, "", newBody, quote)
}

// SendEditRequestForAuthor validates that expectedAuthor (when non-empty)
// belongs to the exact account resolved for dispatch before sending the edit
// RPC, preventing a concurrent account switch between pre-check and send.
func (b *Bridge) SendEditRequestForAuthor(conversationID, targetRemoteID, expectedAuthor, newBody string, quote ReplyTarget) (int64, error) {
	account, err := b.usableAccount()
	if err != nil {
		return 0, err
	}
	if expectedAuthor = strings.TrimSpace(expectedAuthor); expectedAuthor != "" && !b.ownsAddressForAccount(expectedAuthor, account) {
		return 0, ErrEditNotEditable
	}
	return b.sendEditRequestForAccount(account, conversationID, targetRemoteID, newBody, quote)
}

func (b *Bridge) sendEditRequestForAccount(account, conversationID, targetRemoteID, newBody string, quote ReplyTarget) (int64, error) {
	newBody = strings.TrimSpace(newBody)
	if newBody == "" {
		return 0, errors.New("signal message body is required")
	}
	targetTS, ok := b.signalEditableTimestampForAccount(conversationID, account, targetRemoteID)
	if !ok {
		return 0, ErrEditNotEditable
	}
	target, isGroup, err := b.resolveOutboundConversationTarget(conversationID)
	if err != nil {
		return 0, err
	}

	params := map[string]any{
		"account":       account,
		"message":       newBody,
		"editTimestamp": targetTS,
	}
	if strings.TrimSpace(quote.RemoteID) != "" || !quote.SentAt.IsZero() {
		quoteSpec, quoteErr := b.replyQuoteSpec(conversationID, quote, account)
		if quoteErr != nil {
			return 0, quoteErr
		}
		applyQuoteRPCParams(params, quoteSpec)
	}
	signalRecipientParams(params, target, isGroup)
	return b.callDaemonSend("edit Signal message", "parse Signal edit send result", params)
}

// EditMessage sends an edit for an existing outgoing Signal text message and
// persists the updated body in the legacy store.
func (b *Bridge) EditMessage(conversationID, targetMessageID, newBody string) (*db.Message, error) {
	var store *db.Store
	var onMessages func(string)
	var onConversations func()
	if b != nil {
		store = b.store
		onMessages = b.callbacks.OnMessagesChange
		onConversations = b.callbacks.OnConversationsChange
	}
	account := b.snapshotAccount()
	var editedMS int64
	edited, err := store.EditPlatformMessage(db.PlatformEditParams{
		ConversationID:        conversationID,
		TargetMessageID:       targetMessageID,
		NewBody:               newBody,
		Platform:              "signal",
		EditWindow:            SignalEditWindow,
		Now:                   now,
		NonEditableSendStatus: bridge.IsNonEditableSendStatus,
		TargetNotFoundErr:     ErrEditTargetNotFound,
		NotEditableErr:        ErrEditNotEditable,
		WindowExpiredErr:      ErrEditWindowExpired,
		ResolveRemoteID: func(target *db.Message) (string, bool) {
			if !b.signalMessageOwnedByAccount(target, account) {
				return "", false
			}
			targetTS, ok := signalTimestampID(strings.TrimPrefix(strings.TrimSpace(target.MessageID), "signal:"))
			if !ok {
				targetTS, ok = signalTimestampID(target.SourceID)
			}
			if !ok {
				// Outgoing collision fallbacks store MessageID="signal:<ts>:<hash>"
				// and SourceID="<ts>:<hash>" in a namespace disjoint from incoming
				// "signal:<hash>" rows while keeping the send timestamp editable.
				if rawTS, suffix, hasSep := strings.Cut(strings.TrimSpace(target.SourceID), ":"); hasSep &&
					isLowerHexSHA1(suffix) {
					composite := rawTS + ":" + suffix
					msgSuffix := strings.TrimPrefix(strings.TrimSpace(target.MessageID), "signal:")
					if msgSuffix == composite {
						if account != "" {
							_, ok = b.signalEditableTimestampForAccount(target.ConversationID, account, composite)
						} else {
							_, _, ok = signalFallbackTimestamp(composite)
						}
						if ok {
							return composite, true
						}
					}
				}
			}
			if !ok {
				return "", false
			}
			return strconv.FormatInt(targetTS, 10), true
		},
		SendEdit: func(target *db.Message, remoteID, body string) error {
			resolvedAccount, err := b.usableAccount()
			if err != nil {
				return err
			}
			if account != "" && !addressesMatch(resolvedAccount, account) && !b.ownsAddressForAccount(resolvedAccount, account) {
				return ErrEditNotEditable
			}
			if !b.signalMessageOwnedByAccount(target, resolvedAccount) {
				return ErrEditNotEditable
			}
			ms, err := b.sendEditRequestForAccount(resolvedAccount, target.ConversationID, remoteID, body, ReplyTarget{RemoteID: target.ReplyToID})
			editedMS = ms
			return err
		},
		OnMessagesChange:      onMessages,
		OnConversationsChange: onConversations,
	})
	if err != nil {
		return nil, err
	}
	// A later edit on the phone names this one by Signal's time for it. If that
	// can't be stored, the later edit looks for a nearby message, as before.
	if err := store.AddSignalEditTime(edited.MessageID, editedMS); err != nil {
		b.logger.Warn().Err(err).Str("message_id", edited.MessageID).Msg("Failed to store the time of a Signal edit")
	}
	return edited, nil
}

func (b *Bridge) SendMedia(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
	if len(data) == 0 {
		return nil, errors.New("signal attachment is required")
	}
	result, err := b.sendMediaRequest(
		conversationID,
		bytes.NewReader(data),
		int64(len(data)),
		filename,
		caption,
		ReplyTarget{RemoteID: replyToID},
		true,
	)
	if err != nil {
		return nil, err
	}

	caption = strings.TrimSpace(caption)
	body := caption
	if body == "" {
		body = signalAttachmentPlaceholder([]signalAttachment{{ContentType: mime}})
	}
	remoteID := strconv.FormatInt(result.timestampMS, 10)
	messageID := "signal:" + remoteID
	senderName := firstNonEmpty(os.Getenv("OPENMESSAGES_MY_NAME"), "Me")
	msg := &db.Message{
		MessageID:      messageID,
		ConversationID: conversationID,
		SenderName:     senderName,
		SenderNumber:   result.account,
		Body:           body,
		TimestampMS:    result.timestampMS,
		Status:         "sent",
		IsFromMe:       true,
		ReplyToID:      strings.TrimSpace(replyToID),
		SourcePlatform: "signal",
		SourceID:       remoteID,
		MimeType:       strings.TrimSpace(mime),
		MediaID:        encodeSignalLocalAttachmentRef(result.attachmentPath),
	}
	return msg, nil
}

// SendMediaRequest streams one attachment to signal-cli and returns Signal's
// canonical outgoing identity. Signal uses the send timestamp as its message
// ID; the durable request ID remains local dedupe metadata until reconciliation
// can make uncertain retries safe. A zero reply sends no quote.
func (b *Bridge) SendMediaRequest(
	conversationID string,
	content io.Reader,
	size int64,
	filename, mime, caption string,
	reply ReplyTarget,
) (timestampMS int64, err error) {
	result, err := b.sendMediaRequest(
		conversationID,
		content,
		size,
		filename,
		caption,
		reply,
		false,
	)
	return result.timestampMS, err
}

type signalMediaRequestResult struct {
	account        string
	timestampMS    int64
	attachmentPath string
}

// sendMediaRequest is shared by the durable adapter path and the retained web
// path. The former removes its staged attachment and per-send directory on
// every outcome; the latter retains the successful file because its db.Message
// MediaID still serves that exact local attachment through the legacy download
// endpoint. Only a sync echo of the send, which normally comes only with a
// re-link history sync, replaces that reference and removes the file; nothing
// else sweeps it.
func (b *Bridge) sendMediaRequest(
	conversationID string,
	content io.Reader,
	size int64,
	filename, caption string,
	reply ReplyTarget,
	retainOnSuccess bool,
) (result signalMediaRequestResult, err error) {
	account, err := b.usableAccount()
	if err != nil {
		return result, err
	}
	target, isGroup, err := b.resolveOutboundConversationTarget(conversationID)
	if err != nil {
		return result, err
	}
	if b.activeDaemon() == nil {
		return result, commandNotDispatchedError("send Signal media", errSignalDaemonNotRunning, nil)
	}

	attachmentPath, err := b.writeLocalAttachmentReader(content, size, filename)
	if err != nil {
		return result, err
	}
	removeAttachment := true
	defer func() {
		if removeAttachment {
			removeStagedSignalAttachment(attachmentPath)
		}
	}()

	params := map[string]any{
		"account":     account,
		"attachments": []string{attachmentPath},
	}
	if caption = strings.TrimSpace(caption); caption != "" {
		params["message"] = caption
	}
	quoteSpec, err := b.replyQuoteSpec(conversationID, reply, account)
	if err != nil {
		return result, err
	}
	applyQuoteRPCParams(params, quoteSpec)
	signalRecipientParams(params, target, isGroup)

	timestampMS, err := b.callDaemonSend("send Signal media", "parse Signal media send result", params)
	if err != nil {
		return result, err
	}
	result = signalMediaRequestResult{
		account:        account,
		timestampMS:    timestampMS,
		attachmentPath: attachmentPath,
	}
	removeAttachment = !retainOnSuccess
	return result, nil
}

type signalSendResult struct {
	Timestamp int64 `json:"timestamp"`
	Results   []struct {
		RecipientAddress json.RawMessage `json:"recipientAddress"`
		Type             string          `json:"type"`
	} `json:"results"`
}

// parseSignalSendResult decodes signal-cli's --output=json send result
// from CombinedOutput. The buffer can carry stderr noise (signal-cli WARN
// lines, JVM notes) around the JSON object on a fully successful send, so a
// whole-buffer decode falls back to a per-line scan for the object carrying a
// timestamp — the same noise-tolerant convention parseSignalAccounts uses.
// On mixed per-recipient results the timestamp is returned ALONGSIDE the
// recipient-results error so callers can honor signal-cli's own exit-0
// semantics (>=1 success means the message went out).
func parseSignalSendResult(output []byte) (int64, error) {
	result, decodeErr := decodeSignalSendJSON(output)
	if decodeErr != nil {
		return 0, decodeErr
	}
	if result.Timestamp <= 0 {
		return 0, errors.New("Signal media send result has no valid timestamp")
	}
	if len(result.Results) == 0 {
		return 0, errors.New("Signal media send result has no recipient results")
	}

	successCount := 0
	hasNetworkFailure := false
	failures := make([]string, 0, len(result.Results))
	for index, recipient := range result.Results {
		address := bytes.TrimSpace(recipient.RecipientAddress)
		if len(address) == 0 || bytes.Equal(address, []byte("null")) {
			return 0, fmt.Errorf("Signal media recipient result %d has no address", index)
		}
		resultType := strings.TrimSpace(recipient.Type)
		switch resultType {
		case "SUCCESS":
			successCount++
		case "NETWORK_FAILURE":
			hasNetworkFailure = true
			failures = append(failures, fmt.Sprintf("recipient %d: %s", index, resultType))
		case "RATE_LIMIT_FAILURE", "UNREGISTERED_FAILURE",
			"IDENTITY_FAILURE", "INVALID_PRE_KEY_FAILURE":
			failures = append(failures, fmt.Sprintf("recipient %d: %s", index, resultType))
		default:
			if resultType == "" {
				resultType = "missing result type"
			}
			return 0, fmt.Errorf("Signal media recipient result %d has unknown type %s", index, resultType)
		}
	}
	if len(failures) > 0 {
		return result.Timestamp, &signalSendRecipientResultsError{
			failures:            failures,
			allRecipientsFailed: successCount == 0,
			hasAmbiguousFailure: hasNetworkFailure,
		}
	}
	return result.Timestamp, nil
}

func decodeSignalSendJSON(output []byte) (signalSendResult, error) {
	var result signalSendResult
	wholeErr := json.Unmarshal(output, &result)
	if wholeErr == nil {
		return result, nil
	}
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var candidate signalSendResult
		if err := json.Unmarshal([]byte(line), &candidate); err != nil {
			continue
		}
		if candidate.Timestamp > 0 {
			return candidate, nil
		}
	}
	return result, fmt.Errorf("decode Signal media send JSON: %w", wholeErr)
}

type signalSendRecipientResultsError struct {
	failures            []string
	allRecipientsFailed bool
	hasAmbiguousFailure bool
}

func (e *signalSendRecipientResultsError) Error() string {
	return "Signal media send failed for " + strings.Join(e.failures, ", ")
}

func signalSendAllRecipientsFailed(err error) bool {
	var resultErr *signalSendRecipientResultsError
	return errors.As(err, &resultErr) && resultErr.allRecipientsFailed
}

// signalSendConfirmedNotDispatched reports true only when all recipients failed
// and none failed with NETWORK_FAILURE (which signal-cli also emits on general
// post-dispatch I/O errors where the server may have accepted the send).
func signalSendConfirmedNotDispatched(err error) bool {
	var resultErr *signalSendRecipientResultsError
	return errors.As(err, &resultErr) && resultErr.allRecipientsFailed && !resultErr.hasAmbiguousFailure
}

// SendReactionRequest sends a reaction using only the durable request's
// description of its target. Unlike the legacy SendReaction path, it neither
// reads nor updates locally stored message state. The target's author and
// sent timestamp come from ReactionTargetArgs; a target it cannot name fails
// before signal-cli runs.
func (b *Bridge) SendReactionRequest(
	conversationID string,
	target ReactionTarget,
	emoji, action string,
) error {
	if strings.TrimSpace(target.RemoteID) == "" {
		return errors.New("signal target message is required")
	}
	emoji = strings.TrimSpace(emoji)
	if emoji == "" {
		return errors.New("signal reaction emoji is required")
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "add"
	}

	account, err := b.usableAccount()
	if err != nil {
		return err
	}
	recipient, isGroup, err := b.resolveOutboundConversationTarget(conversationID)
	if err != nil {
		return err
	}
	targetAuthor, targetTimestamp, err := resolveReactionTargetForAliases(conversationID, target, account, b.accountAliases(account))
	if err != nil {
		return err
	}
	if strings.HasPrefix(targetAuthor, "+") {
		ambiguous, ambErr := b.isAmbiguousPhoneNumberStrict(targetAuthor)
		if ambErr != nil {
			return fmt.Errorf("check Signal reaction target author ambiguity for %s: %w", targetAuthor, ambErr)
		}
		if !target.Outgoing && !target.DisplacedOutgoing {
			if durableACI := normalizeSignalAddress(target.AuthorACI); durableACI != "" && !strings.HasPrefix(durableACI, "+") {
				// Prefer durable incoming ACI whenever phone ambiguity exists
				// or current bridge contact state cannot positively establish
				// that targetAuthor currently belongs uniquely to durableACI
				// (including cold-cache operation after restart).
				verifiedPhone := normalizeSignalAddress(b.resolveUnambiguousContactAddress(durableACI))
				if ambiguous || !addressesMatch(verifiedPhone, targetAuthor) {
					targetAuthor = durableACI
					ambiguous = false
				}
			}
		}
		if ambiguous {
			resolvedACI := ""
			if b.store != nil && strings.TrimSpace(target.RemoteID) != "" {
				msgID := strings.TrimSpace(target.RemoteID)
				if !strings.HasPrefix(msgID, "signal:") {
					msgID = "signal:" + msgID
				}
				if aci, aciErr := b.store.SignalMessageAuthorACI(msgID); aciErr != nil {
					return fmt.Errorf("resolve ambiguous Signal reaction target author for %s: %w", msgID, aciErr)
				} else if aci != "" {
					resolvedACI = aci
				}
			}
			if resolvedACI == "" && !isGroup && !target.Outgoing && !target.DisplacedOutgoing && !strings.HasPrefix(recipient, "+") && strings.TrimSpace(recipient) != "" {
				resolvedACI = recipient
			}
			if resolvedACI == "" {
				return fmt.Errorf("ambiguous Signal reaction target author %s maps to multiple accounts; cannot target safely", targetAuthor)
			}
			targetAuthor = resolvedACI
		}
	}

	params := map[string]any{
		"account":         account,
		"emoji":           emoji,
		"targetAuthor":    targetAuthor,
		"targetTimestamp": targetTimestamp,
	}
	if action == "remove" {
		params["remove"] = true
	}
	// Signal has no native switch action: sending the new emoji without remove
	// overwrites the account's existing reaction.
	signalRecipientParams(params, recipient, isGroup)

	// There is no structured reaction result that can prove a daemon boundary
	// failure was not dispatched, so failures stay uncertain.
	return b.callDaemonCommand("send Signal reaction", "sendReaction", params)
}

func (b *Bridge) SendReaction(conversationID, targetMessageID, emoji, action string) error {
	targetMessageID = strings.TrimSpace(targetMessageID)
	if targetMessageID == "" {
		return errors.New("signal target message is required")
	}
	emoji = strings.TrimSpace(emoji)
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "add"
	}
	if emoji == "" {
		return errors.New("signal reaction emoji is required")
	}

	target, err := b.store.GetMessageByID(targetMessageID)
	if err != nil {
		return fmt.Errorf("load Signal reaction target: %w", err)
	}
	if target == nil || target.SourcePlatform != "signal" {
		return errors.New("signal reaction target not found")
	}
	if strings.TrimSpace(conversationID) == "" {
		conversationID = target.ConversationID
	}

	account, err := b.usableAccount()
	if err != nil {
		return err
	}
	targetConversationID := strings.TrimSpace(target.ConversationID)
	if targetConversationID == "" {
		targetConversationID = strings.TrimSpace(conversationID)
	}
	recipient, isGroup, err := b.resolveOutboundConversationTarget(targetConversationID)
	if err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimSpace(target.MessageID), "signal:missing-edit:") ||
		strings.HasPrefix(strings.TrimSpace(target.SourceID), "missing-edit:") ||
		strings.HasPrefix(strings.TrimSpace(target.SourceID), "signal:missing-edit:") ||
		strings.HasPrefix(strings.TrimSpace(target.SourceID), "received:") {
		return errors.New("signal reaction target timestamp is unavailable")
	}
	var durableACI string
	if !target.IsFromMe && b.store != nil {
		aci, aciErr := b.store.SignalMessageAuthorACI(target.MessageID)
		if aciErr != nil {
			return fmt.Errorf("resolve Signal reaction target author for %s: %w", target.MessageID, aciErr)
		}
		durableACI = normalizeSignalAddress(aci)
		if strings.HasPrefix(durableACI, "+") {
			durableACI = ""
		}
	}
	targetAuthor := b.resolveUnambiguousContactAddress(target.SenderNumber)
	if targetAuthor == "" && durableACI != "" {
		targetAuthor = durableACI
	}
	if strings.HasPrefix(targetAuthor, "+") {
		ambiguous, ambErr := b.isAmbiguousPhoneNumberStrict(targetAuthor)
		if ambErr != nil {
			return fmt.Errorf("check Signal reaction target author ambiguity for %s: %w", targetAuthor, ambErr)
		}
		if !target.IsFromMe && durableACI != "" {
			// Share the v2 cold-cache durable ACI policy: prefer durable
			// incoming ACI whenever phone ambiguity exists or current bridge
			// contact state cannot positively establish that targetAuthor
			// belongs uniquely to durableACI.
			verifiedPhone := normalizeSignalAddress(b.resolveUnambiguousContactAddress(durableACI))
			if ambiguous || !addressesMatch(verifiedPhone, targetAuthor) {
				targetAuthor = durableACI
				ambiguous = false
			}
		}
		if ambiguous {
			resolvedACI := ""
			if !isGroup && !target.IsFromMe && !strings.HasPrefix(recipient, "+") && strings.TrimSpace(recipient) != "" {
				resolvedACI = recipient
			}
			if resolvedACI == "" {
				return fmt.Errorf("ambiguous Signal reaction target author %s maps to multiple accounts; cannot target safely", targetAuthor)
			}
			targetAuthor = resolvedACI
		}
	}
	targetTimestamp := target.TimestampMS
	if ts, _, ok := legacySignalOutgoingTimestamp(target); ok {
		// Signal names a send by its send time, which a "signal:<T>" ID
		// carries; the row may store a later confirmation time.
		targetTimestamp = ts
		if targetAuthor == "" {
			// A v2-projected send stores no sender; this account sent it. A
			// stored sender stays the author, so a relinked account does not
			// claim an older account's sends. Other senderless rows, such as a
			// Desktop import made without its account, still fail below.
			targetAuthor = account
		}
	} else if target.IsFromMe {
		if _, _, isFB := signalFallbackTimestamp(target.SourceID); isFB {
			if ts, ok := b.signalEditableTimestampForAccount(targetConversationID, account, target.SourceID); ok {
				targetTimestamp = ts
				if targetAuthor == "" {
					targetAuthor = account
				}
			} else if targetAuthor != "" {
				// Displaced previous-account composite fallback: verify against
				// the recorded author's aliases rather than falling back to
				// confirmation TimestampMS.
				authorAliases := b.accountAliases(targetAuthor)
				if rawSender := normalizeSignalAddress(target.SenderNumber); rawSender != "" {
					authorAliases = append(authorAliases, rawSender)
				}
				if ts, ok := signalEditableTimestampForAliases(targetConversationID, authorAliases, target.SourceID); ok {
					targetTimestamp = ts
				} else {
					return errors.New("signal reaction target timestamp is unavailable")
				}
			} else {
				return errors.New("signal reaction target timestamp is unavailable")
			}
		}
	}
	if targetAuthor == "" {
		return errors.New("signal reaction target author is unavailable")
	}

	params := map[string]any{
		"account":         account,
		"emoji":           emoji,
		"targetAuthor":    targetAuthor,
		"targetTimestamp": targetTimestamp,
	}
	if action == "remove" {
		params["remove"] = true
	}
	signalRecipientParams(params, recipient, isGroup)

	if err := b.callDaemonCommand("send Signal reaction", "sendReaction", params); err != nil {
		return err
	}

	changed, err := b.store.UpdateMessageReactionsWithServerTS(target.MessageID, now().UnixMilli(), func(stored string) (string, bool, error) {
		return updateStoredReactions(stored, account, signalReactionStoreEmoji(emoji, action))
	})
	if err != nil {
		return fmt.Errorf("store Signal reaction update: %w", err)
	}
	if !changed {
		return nil
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(target.ConversationID)
	}
	return nil
}

func (b *Bridge) Close() error {
	b.cancelBackgroundWork(false)
	b.wg.Wait()

	b.walMu.Lock()
	defer b.walMu.Unlock()
	if len(b.walMemory) == 0 {
		return nil
	}
	if strings.TrimSpace(b.configDir) == "" {
		err := fmt.Errorf("flush %d in-memory Signal WAL record(s) on close: empty config dir", len(b.walMemory))
		b.logger.Error().Int("lost_records", len(b.walMemory)).Msg("Closing Signal bridge with unpersisted in-memory WAL records; incoming messages lost")
		return err
	}
	path := b.receiveWALPath()
	if err := appendReceiveWALRecordsLocked(path, b.walMemory, b.logger); err != nil {
		b.logger.Error().Err(err).Int("lost_records", len(b.walMemory)).Msg("Failed to flush in-memory Signal WAL records on close; incoming messages lost")
		return fmt.Errorf("flush %d in-memory Signal WAL record(s) on close: %w", len(b.walMemory), err)
	}
	b.logger.Info().Int("flushed_records", len(b.walMemory)).Msg("Flushed in-memory Signal WAL records to disk on close")
	b.walMemory = nil
	b.walRetained.Store(true)
	return nil
}

func (b *Bridge) runLink(ctx context.Context) {
	_ = b.runLinkPoller(ctx, nil)
}

func (b *Bridge) runLinkPoller(ctx context.Context, run *pollerRun) PollerExit {
	reader, wait, err := startSignalLink(ctx, b.configDir)
	if err != nil {
		b.mu.Lock()
		b.pairing = false
		b.connecting = false
		b.lastError = err.Error()
		b.pairCancel = nil
		b.mu.Unlock()
		b.emitStatusChange()
		return PollerExit{
			Kind:        PollerFailureUnpaired,
			Operation:   "pair",
			Fingerprint: SignalPairingIncompleteFingerprint,
			Err:         err,
		}
	}
	defer reader.Close()

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lastLine := ""
	for scanner.Scan() {
		line := sanitizeSignalOutput(scanner.Text())
		if uri := extractSignalLinkURI(line); uri != "" {
			b.mu.Lock()
			b.qr = QRSnapshot{
				URI:       uri,
				UpdatedAt: now().UnixMilli(),
			}
			b.mu.Unlock()
			b.emitStatusChange()
			if run != nil {
				run.beat("pairing_qr")
			}
			continue
		}
		if strings.TrimSpace(line) != "" {
			lastLine = strings.TrimSpace(line)
		}
	}
	waitErr := wait()
	if scanErr := scanner.Err(); scanErr != nil && waitErr == nil {
		waitErr = scanErr
	}

	var account string
	var accountErr error
	if ctx.Err() == nil {
		probeCtx, cancel := context.WithTimeout(ctx, postLinkProbeTimeout)
		account, accountErr = b.probeAccount(probeCtx, "")
		cancel()
	}
	b.mu.Lock()
	b.pairing = false
	b.connecting = account != ""
	if account == "" {
		b.pairCancel = nil
	}
	b.qr = QRSnapshot{}
	if account != "" {
		b.account = account
		b.lastError = ""
	} else {
		switch {
		case accountErr != nil:
			b.lastError = accountErr.Error()
		case lastLine != "":
			b.lastError = lastLine
		case waitErr != nil:
			b.lastError = waitErr.Error()
		default:
			b.lastError = "Signal pairing cancelled"
		}
	}
	b.mu.Unlock()
	b.emitStatusChange()
	if account != "" {
		return b.runReceiveLoop(ctx, account, true, run)
	}
	if ctx.Err() != nil {
		return PollerExit{Err: ctx.Err()}
	}
	detail := strings.TrimSpace(b.Status().LastError)
	if detail == "" {
		detail = "Signal pairing did not produce a linked account"
	}
	return PollerExit{
		Kind:        PollerFailureUnpaired,
		Operation:   "pair",
		Fingerprint: SignalPairingIncompleteFingerprint,
		Err:         errors.New(detail),
	}
}

func (b *Bridge) startReceiveLoop(account string, requestSync bool) {
	_ = b.runReceiveLoop(context.Background(), account, requestSync, nil)
}

func (b *Bridge) runReceiveLoop(
	parent context.Context,
	account string,
	requestSync bool,
	run *pollerRun,
) (exit PollerExit) {
	// A panic while parsing an attacker-influenced envelope (unchecked indexes
	// into attachments/reactions/quotes) would otherwise kill this goroutine
	// and leave connected=true — Signal silently freezes. Recover and report a
	// typed transient exit so the supervisor owns the eventual retry.
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	b.mu.Lock()
	b.pairCancel = nil
	if parent.Err() != nil {
		b.connecting = false
		b.mu.Unlock()
		return PollerExit{Err: parent.Err()}
	}
	if b.receiveCancel != nil {
		b.receiveCancel()
	}
	b.receiveToken++
	token := b.receiveToken
	b.receiveCancel = cancel
	b.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			b.logger.Error().
				Interface("panic", r).
				Bytes("stack", debug.Stack()).
				Msg("Recovered from panic in Signal receive loop")
			b.mu.Lock()
			b.connected = false
			b.connecting = false
			b.lastError = fmt.Sprintf("panic in Signal receive loop: %v", r)
			b.mu.Unlock()
			b.emitStatusChange()
			exit = PollerExit{
				Kind:        PollerFailureTransient,
				Operation:   "receive",
				Fingerprint: SignalReceivePanicFingerprint,
				Err:         fmt.Errorf("panic in Signal receive loop: %v", r),
			}
		}
		b.mu.Lock()
		if b.receiveToken == token {
			b.receiveCancel = nil
		}
		b.mu.Unlock()
	}()

	versionCtx, versionCancel := context.WithTimeout(ctx, versionProbeTimeout)
	versionOutput, versionErr := probeSignalCLIVersion(versionCtx)
	versionCancel()
	if ctx.Err() != nil {
		b.mu.Lock()
		if b.receiveToken == token {
			b.receiveCancel = nil
			b.connected = false
			b.connecting = false
		}
		b.mu.Unlock()
		return PollerExit{Err: ctx.Err()}
	}
	version, versionDetected := parseSignalCLIVersion(versionOutput)
	if versionDetected && version.less(minimumSignalCLIVersion) {
		detail := fmt.Sprintf(
			"signal-cli %s is below the required minimum %s; upgrade signal-cli to continue receiving messages",
			version, minimumSignalCLIVersion,
		)
		b.parkUpgradeRequired(token, detail)
		return PollerExit{
			Kind:        PollerFailureUpgrade,
			Operation:   "version_gate",
			Fingerprint: SignalCLIVersionFingerprint,
			Err:         errors.New(detail),
		}
	}
	if !versionDetected {
		detail := fmt.Sprintf(
			"unable to verify signal-cli >= %s from --version output; refusing to start receive daemon",
			minimumSignalCLIVersion,
		)
		if versionErr != nil {
			detail = fmt.Sprintf("signal-cli version probe failed (%v); unable to verify >= %s", versionErr, minimumSignalCLIVersion)
			b.mu.Lock()
			if b.receiveToken == token {
				b.connected = false
				b.connecting = false
				b.lastError = detail
			}
			b.mu.Unlock()
			b.emitStatusChange()
			b.logger.Warn().Err(versionErr).Str("output", strings.TrimSpace(string(versionOutput))).Msg("signal-cli version probe failed; failing closed without subscribing")
			return PollerExit{
				Kind:        PollerFailureTransient,
				Operation:   "version_gate",
				Fingerprint: SignalCLIVersionFingerprint,
				Err:         errors.New(detail),
			}
		}
		if output := strings.TrimSpace(string(versionOutput)); output != "" {
			detail = fmt.Sprintf(
				"unable to parse signal-cli version from %q (minimum required %s); upgrade signal-cli to continue receiving messages",
				output, minimumSignalCLIVersion,
			)
		}
		b.parkUpgradeRequired(token, detail)
		return PollerExit{
			Kind:        PollerFailureUpgrade,
			Operation:   "version_gate",
			Fingerprint: SignalCLIVersionFingerprint,
			Err:         errors.New(detail),
		}
	}

	return b.runDaemonReceiveLoop(ctx, token, account, requestSync, true, run)
}

// classifyFailedAccountProbe turns an exhausted account probe into the
// generation's terminal exit. An empty listAccounts is ambiguous evidence:
// signal-cli reports zero accounts (exit 0) for a transient failure of its
// per-account load check exactly as it does for a server-confirmed
// deregistration (a 403 there persists "registered": false into the account
// file, after which every later load throws NotRegisteredException before any
// network call — both observed live 2026-08-23). The probe output alone
// cannot distinguish "couldn't check the account this instant" from "the
// server unlinked this device", so parking reauth needs corroboration:
//
//   - accounts.json no longer lists any account: the link is locally gone, so
//     the pre-existing immediate reauth park stands.
//   - accounts.json still lists an account: count one strike and exit
//     transient so supervisor backoff retries a fresh generation. Only
//     accountUnreadableStreakLimit consecutive generations of the same
//     disagreement park reauth, under SignalAccountUnreadableFingerprint so
//     the cmd-layer park retest may re-probe it periodically.
//
// A probe error without account-invalid text stays a plain transient exit,
// exactly as before. Nothing here ever unpairs: unpair deletes signal-cli
// state (including CDN-expired media) and remains a manual-only action.
func (b *Bridge) classifyFailedAccountProbe(token uint64, probeErr error) PollerExit {
	locallyInvalid := probeErr == nil || isSignalAccountInvalid(probeErr, nil)
	storedAccount := ""
	if locallyInvalid {
		storedAccount = b.firstStoredAccount()
	}

	b.mu.Lock()
	b.connected = false
	b.connecting = false
	b.upgradeRequired = false
	exit := PollerExit{Operation: "probe_account"}
	switch {
	case !locallyInvalid:
		b.needsReauth = false
		b.lastError = probeErr.Error()
		exit.Kind = PollerFailureTransient
		exit.Fingerprint = SignalAccountProbeFingerprint
		exit.Err = probeErr
	case storedAccount == "":
		b.needsReauth = true
		if probeErr != nil {
			b.lastError = probeErr.Error()
		} else {
			b.lastError = "Signal account is not paired"
		}
		exit.Kind = PollerFailureReauth
		exit.Fingerprint = SignalAccountInvalidFingerprint
		exit.Err = errors.New(b.lastError)
	default:
		b.probeEmptyStreak++
		if b.probeEmptyStreak >= accountUnreadableStreakLimit {
			b.needsReauth = true
			b.lastError = fmt.Sprintf(
				"signal-cli cannot read the linked Signal account %s after %d consecutive attempts; the paced park retest will keep re-probing it",
				storedAccount, b.probeEmptyStreak,
			)
			exit.Kind = PollerFailureReauth
			exit.Fingerprint = SignalAccountUnreadableFingerprint
			exit.Err = errors.New(b.lastError)
		} else {
			b.needsReauth = false
			if probeErr != nil {
				b.lastError = probeErr.Error()
			} else {
				b.lastError = "signal-cli reported no linked Signal account; retrying"
			}
			exit.Kind = PollerFailureTransient
			exit.Fingerprint = SignalAccountProbeEmptyFingerprint
			exit.Err = errors.New(b.lastError)
		}
	}
	if b.receiveToken == token {
		b.receiveCancel = nil
	}
	b.mu.Unlock()
	b.emitStatusChange()
	return exit
}

func (b *Bridge) parkUpgradeRequired(token uint64, detail string) {
	detail = strings.TrimSpace(detail)
	b.mu.Lock()
	if b.receiveToken != token {
		b.mu.Unlock()
		return
	}
	b.receiveCancel = nil
	b.connected = false
	b.connecting = false
	b.needsReauth = false
	b.upgradeRequired = true
	b.lastError = detail
	account := b.account
	b.mu.Unlock()
	b.logger.Warn().Str("account", account).Msg(detail)
	b.emitStatusChange()
}

// maybeSweepTmp runs the crash-backstop sweeps at most once per
// signalTmpSweepInterval. Normal runs clean up after themselves, so the
// app-tmp sweep usually finds nothing; the legacy sweep keeps reaping
// system-temp dirs leaked by older builds as they age past the gate. Attachment
// staging temp files are swept only outside an active daemon lifecycle so
// in-flight slow downloads cannot have staging files removed mid-transfer.
func (b *Bridge) maybeSweepTmp() {
	b.mu.Lock()
	due := now().Sub(b.lastTmpSweep) >= signalTmpSweepInterval
	if due {
		b.lastTmpSweep = now()
	}
	b.mu.Unlock()
	if due {
		b.goTracked(func() {
			sweepSignalTmpRoot(b.logger, signalRunTmpMaxAge)
			sweepLegacyLibsignalTemp(b.logger)
		})
	}
}

func (b *Bridge) setDaemon(token uint64, daemon SignalDaemon) {
	b.daemonMu.Lock()
	b.mu.RLock()
	active := b.receiveToken == token
	b.mu.RUnlock()
	if active {
		b.daemon = daemon
	}
	b.daemonMu.Unlock()
}

func (b *Bridge) clearDaemon(token uint64, daemon SignalDaemon) {
	b.daemonMu.Lock()
	b.mu.RLock()
	active := b.receiveToken == token
	b.mu.RUnlock()
	if b.daemon == daemon || active {
		b.daemon = nil
	}
	b.daemonMu.Unlock()
}

func (b *Bridge) activeDaemon() SignalDaemon {
	if b == nil {
		return nil
	}
	b.daemonMu.RLock()
	daemon := b.daemon
	b.daemonMu.RUnlock()
	return daemon
}

func (b *Bridge) parkReceiveAccountInvalid(token uint64, err error, output []byte) PollerExit {
	b.mu.Lock()
	if b.receiveToken == token {
		b.receiveCancel = nil
	}
	b.connected = false
	b.connecting = false
	b.needsReauth = true
	b.lastError = cleanSignalCommandOutput(err, output)
	b.logger.Warn().Str("account", b.account).Msg("Signal account needs re-pairing (signal-cli reports unregistered/unauthorized)")
	b.mu.Unlock()
	b.emitStatusChange()
	return PollerExit{
		Kind:        PollerFailureReauth,
		Operation:   "receive",
		Fingerprint: SignalAccountInvalidFingerprint,
		Err:         commandError("receive Signal messages", err, output),
	}
}

func (b *Bridge) markReceiveConnected(probedAccount string, requestSync bool, run *pollerRun) {
	b.mu.Lock()
	b.account = probedAccount
	b.connected = true
	b.connecting = false
	b.needsReauth = false // successful connect clears any prior re-auth flag
	b.upgradeRequired = false
	b.probeEmptyStreak = 0
	b.lastError = ""
	b.mu.Unlock()
	b.emitStatusChange()
	if run != nil {
		run.beat("account_probe")
		run.markReady()
	}
	if requestSync {
		b.beginHistorySync()
		b.emitStatusChange()
		if err := b.requestSync(probedAccount); err != nil {
			b.logger.Debug().Err(err).Msg("Failed to request Signal device sync after pairing")
		}
	}
}

func (b *Bridge) clearReceiveCanceled(token uint64) {
	b.mu.Lock()
	if b.receiveToken == token {
		b.receiveCancel = nil
	}
	if !b.pairing {
		b.connected = false
	}
	b.connecting = false
	b.mu.Unlock()
	b.emitStatusChange()
}

func (b *Bridge) failReceiveLoopTransient(token uint64, err error, lastError string) PollerExit {
	b.mu.Lock()
	if b.receiveToken == token {
		b.receiveCancel = nil
	}
	b.connected = false
	b.connecting = false
	b.lastError = lastError
	b.mu.Unlock()
	b.emitStatusChange()
	return PollerExit{
		Kind:        PollerFailureTransient,
		Operation:   "receive",
		Fingerprint: SignalReceiveFailureFingerprint,
		Err:         err,
	}
}

func (b *Bridge) parkReceivePoison(token uint64) PollerExit {
	detail := fmt.Sprintf(
		"signal-cli repeatedly failed in IncomingMessageHandler.getSender() because content is null; upgrade signal-cli to %s or newer",
		minimumSignalCLIVersion,
	)
	b.parkUpgradeRequired(token, detail)
	return PollerExit{
		Kind:        PollerFailureUpgrade,
		Operation:   "receive",
		Fingerprint: signalGetSenderPoisonFingerprint,
		Err:         errors.New(detail),
	}
}

func (b *Bridge) requestSync(account string) error {
	account = normalizeSignalAddress(account)
	if account == "" {
		return errors.New("signal account is not paired")
	}
	_, errData, err, _ := b.callDaemon(syncRequestTimeout, "sendSyncRequest", map[string]any{"account": account})
	if err != nil {
		return commandError("request Signal device sync", err, errData)
	}
	return nil
}

func (b *Bridge) receiveWALPath() string {
	return filepath.Join(b.configDir, "signal-receive-wal.ndjson")
}

var (
	walFileStat = func(file *os.File) (os.FileInfo, error) {
		return file.Stat()
	}
	walFileWrite = func(file *os.File, payload []byte) (int, error) {
		return file.Write(payload)
	}
	walFileTruncate = func(file *os.File, size int64) error {
		return file.Truncate(size)
	}
)

func appendReceiveWALRecordsLocked(path string, records []signalReceiveRecoveryRecord, logger zerolog.Logger) error {
	if len(records) == 0 {
		return nil
	}
	var payload bytes.Buffer
	for _, record := range records {
		encoded, err := json.Marshal(record)
		if err != nil {
			return err
		}
		payload.Write(encoded)
		payload.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	info, statErr := walFileStat(file)
	if statErr != nil {
		return fmt.Errorf("stat Signal receive WAL: %w", statErr)
	}
	origSize := info.Size()
	rollback := func() {
		if truncErr := walFileTruncate(file, origSize); truncErr != nil {
			logger.Warn().Err(truncErr).Str("wal_path", path).Int64("orig_size", origSize).Msg("Failed to truncate partial Signal receive WAL after write error")
		}
	}
	if _, err := walFileWrite(file, payload.Bytes()); err != nil {
		rollback()
		return err
	}
	if err := file.Sync(); err != nil {
		rollback()
		return err
	}
	return nil
}

// appendReceiveWALNotifications writes every notification in batch to the WAL
// and calls Sync before acknowledging/processing, preserving both raw payload
// lines and receive-time attachment failure causes across crashes.
func appendReceiveWALNotificationsLocked(path, account string, batch []daemonReceiveNotification, logger zerolog.Logger) (bool, error) {
	if len(batch) == 0 {
		return false, nil
	}
	nowMS := now().UnixMilli()
	account = normalizeSignalAddress(account)
	records := make([]signalReceiveRecoveryRecord, 0, len(batch))
	for _, item := range batch {
		line := bytes.TrimSpace(item.Line)
		if len(line) == 0 {
			continue
		}
		records = append(records, signalReceiveRecoveryRecord{
			TimestampMS:      nowMS,
			Account:          account,
			Reason:           "wal",
			AttachmentErrors: item.AttachmentErrors,
			Raw:              string(line),
		})
	}
	if len(records) == 0 {
		return false, nil
	}
	return true, appendReceiveWALRecordsLocked(path, records, logger)
}

func appendReceiveWALNotifications(path, account string, batch []daemonReceiveNotification) (bool, error) {
	return appendReceiveWALNotificationsLocked(path, account, batch, zerolog.Nop())
}

func rewriteReceiveWALRecordsLocked(path string, records []signalReceiveRecoveryRecord) error {
	if len(records) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tempPath := path + ".tmp"
	file, err := os.OpenFile(tempPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	for _, record := range records {
		encoded, marshalErr := json.Marshal(record)
		if marshalErr != nil {
			_ = file.Close()
			_ = os.Remove(tempPath)
			return marshalErr
		}
		if _, writeErr := file.Write(append(encoded, '\n')); writeErr != nil {
			_ = file.Close()
			_ = os.Remove(tempPath)
			return writeErr
		}
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(tempPath)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return os.Rename(tempPath, path)
}

// drainReceiveWAL re-processes any WAL entries left over from a prior
// crash, shutdown, or transient ingress rejection, checkpointing committed
// entries so only still-unaccepted entries stay in the WAL.
func (b *Bridge) drainReceiveWAL(account string) {
	if b == nil {
		return
	}
	b.walMu.Lock()
	defer b.walMu.Unlock()
	b.drainReceiveWALLocked(account)
}

func (b *Bridge) retainMemoryWALNotificationsLocked(account string, batch []daemonReceiveNotification) {
	if b == nil || len(batch) == 0 {
		return
	}
	nowMS := now().UnixMilli()
	normalized := normalizeSignalAddress(account)
	for _, item := range batch {
		line := bytes.TrimSpace(item.Line)
		if len(line) == 0 {
			continue
		}
		b.walMemory = append(b.walMemory, signalReceiveRecoveryRecord{
			TimestampMS:      nowMS,
			Account:          normalized,
			Reason:           "wal",
			AttachmentErrors: maps.Clone(item.AttachmentErrors),
			Raw:              string(line),
		})
	}
}

func (b *Bridge) drainReceiveWALLocked(account string) {
	type walEntry struct {
		record     signalReceiveRecoveryRecord
		fromMemory bool
	}
	path := b.receiveWALPath()
	var entries []walEntry
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			b.walRetained.Store(true)
			b.logger.Debug().Err(err).Msg("Failed to read Signal receive WAL")
			return
		}
	} else if len(bytes.TrimSpace(raw)) == 0 {
		_ = os.Remove(path)
	} else {
		lines, scanErr := readNDJSONLines(raw)
		if scanErr != nil {
			b.walRetained.Store(true)
			b.logger.Debug().Err(scanErr).Msg("Failed to read Signal receive WAL lines")
			return
		}
		for _, line := range lines {
			var record signalReceiveRecoveryRecord
			if err := json.Unmarshal(line, &record); err != nil {
				continue
			}
			entries = append(entries, walEntry{record: record})
		}
	}
	if len(b.walMemory) > 0 {
		for _, record := range b.walMemory {
			entries = append(entries, walEntry{record: record, fromMemory: true})
		}
		b.walMemory = nil
	}
	if len(entries) == 0 {
		b.walRetained.Store(false)
		return
	}
	rawLines := make([]string, 0, len(entries))
	for _, entry := range entries {
		rawLines = append(rawLines, entry.record.Raw)
	}
	batchFailures := parseAttachmentDownloadFailures([]byte(strings.Join(rawLines, "\n")))
	retained := make([]signalReceiveRecoveryRecord, 0)
	retainedMem := make([]signalReceiveRecoveryRecord, 0)
	replayed := 0
	for _, entry := range entries {
		record := entry.record
		rejectBefore := b.ingressRejected.Load()
		replayAccount := firstNonEmpty(strings.TrimSpace(record.Account), normalizeSignalAddress(account))
		failures := batchFailures
		if len(record.AttachmentErrors) > 0 {
			failures = make(attachmentDownloadFailures, len(batchFailures)+len(record.AttachmentErrors))
			maps.Copy(failures, batchFailures)
			maps.Copy(failures, record.AttachmentErrors)
		}
		if _, err := b.processReceiveLineWithFailures(replayAccount, []byte(record.Raw), true, failures); err != nil {
			b.logger.Debug().Err(err).Msg("Failed to replay Signal WAL entry")
		}
		if b.shouldPreserveWAL(rejectBefore) {
			if len(record.AttachmentErrors) == 0 && len(failures) > 0 {
				if _, env, parseErr := ParseReceiveEnvelope(replayAccount, []byte(record.Raw)); parseErr == nil {
					if matched := failures.forEnvelope(&env); len(matched) > 0 {
						record.AttachmentErrors = matched
					}
				}
			}
			retained = append(retained, record)
			if entry.fromMemory {
				retainedMem = append(retainedMem, record)
			}
		}
		replayed++
	}
	if len(retained) > 0 {
		if err := rewriteReceiveWALRecordsLocked(path, retained); err != nil {
			b.logger.Warn().Err(err).Msg("Failed to checkpoint retained Signal WAL records — keeping memory-only records")
			b.walMemory = retainedMem
		}
		b.walRetained.Store(true)
	} else {
		_ = os.Remove(path)
		b.walMemory = nil
		b.walRetained.Store(false)
	}
	if replayed > 0 {
		b.logger.Info().Int("replayed", replayed).Int("retained", len(retained)).Msg("Drained Signal receive WAL")
	}
}

func (b *Bridge) processReceiveLine(account string, rawLine []byte, allowRecovery bool) (bool, error) {
	return b.processReceiveLineWithFailures(account, rawLine, allowRecovery, nil)
}

// processReceiveLineWithFailures is processReceiveLine for a line from a live
// receive call, whose output also reported the attachment downloads that
// failed while signal-cli handled its envelopes.
func (b *Bridge) processReceiveLineWithFailures(
	account string,
	rawLine []byte,
	allowRecovery bool,
	failures attachmentDownloadFailures,
) (bool, error) {
	return b.processReceiveLineWithOptions(account, rawLine, allowRecovery, failures, nil)
}

func (b *Bridge) processReceiveLineWithOptions(
	account string,
	rawLine []byte,
	allowRecovery bool,
	failures attachmentDownloadFailures,
	liveDaemon SignalDaemon,
) (bool, error) {
	line := bytes.TrimSpace(rawLine)
	if len(line) == 0 {
		return true, nil
	}
	if line[0] != '{' {
		return true, nil
	}
	payloadAccount, env, err := ParseReceiveEnvelope(account, line)
	if err != nil {
		if allowRecovery {
			b.recordReceiveRecoveryIssue(account, line, "unmarshal_failed", err)
		}
		return false, nil
	}
	b.observeEnvelopeIdentities(&env)
	resolvedSource := b.resolveEnvelopeActorAtCapture(&env)
	resolvedDestination := ""
	if env.SyncMessage != nil {
		resolvedDestination = b.resolveSentTargetAtCapture(env.SyncMessage.SentMessage)
	}
	resolvedReactionTarget := ""
	if env.DataMessage != nil && env.DataMessage.Reaction != nil {
		resolvedReactionTarget = b.resolveReactionTargetAtCapture(env.DataMessage.Reaction)
	} else if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil && env.SyncMessage.SentMessage.Reaction != nil {
		resolvedReactionTarget = b.resolveReactionTargetAtCapture(env.SyncMessage.SentMessage.Reaction)
	}
	resolvedQuoteAuthor := ""
	if env.DataMessage != nil && env.DataMessage.Quote != nil {
		resolvedQuoteAuthor = b.resolveQuoteAuthorAtCapture(env.DataMessage.Quote)
	} else if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil && env.SyncMessage.SentMessage.Quote != nil {
		resolvedQuoteAuthor = b.resolveQuoteAuthorAtCapture(env.SyncMessage.SentMessage.Quote)
	}
	resolvedConversationID := b.resolveDirectConversationAtCapture(&env, resolvedSource, resolvedDestination)
	attachmentErrors := failures.forEnvelope(&env)
	for attachmentID, cause := range attachmentErrors {
		b.logger.Warn().
			Str("attachment_id", attachmentID).
			Int64("envelope_timestamp", env.Timestamp).
			Str("cause", cause).
			Msg("signal-cli failed to download a Signal attachment while receiving it; it will not retry, so the attachment stays unavailable until restored by hand")
	}
	b.observeIngress(IngressLine{
		Account:                payloadAccount,
		Line:                   line,
		ResolvedSource:         resolvedSource,
		ResolvedDestination:    resolvedDestination,
		ResolvedReactionTarget: resolvedReactionTarget,
		ResolvedQuoteAuthor:    resolvedQuoteAuthor,
		ResolvedConversationID: resolvedConversationID,
		AttachmentErrors:       attachmentErrors,
	})
	if reason := signalEnvelopeRecoveryReason(&env); reason != "" {
		if allowRecovery {
			b.recordReceiveRecoveryIssue(payloadAccount, line, reason, nil)
		}
		return false, nil
	}
	if env.TypingMessage != nil {
		b.handleTypingMessage(payloadAccount, &env)
	}
	if env.EditMessage != nil {
		if err := b.handleEditMessage(payloadAccount, &env, !allowRecovery); err != nil {
			if allowRecovery {
				b.recordReceiveRecoveryIssue(payloadAccount, line, "handle_edit_message_failed", err)
			}
			return false, fmt.Errorf("apply Signal edit: %w", err)
		}
	}
	if env.DataMessage != nil {
		if err := b.handleDataMessageWithDaemon(payloadAccount, &env, liveDaemon); err != nil {
			if allowRecovery {
				b.recordReceiveRecoveryIssue(payloadAccount, line, "handle_data_message_failed", err)
			}
			return false, fmt.Errorf("store Signal message: %w", err)
		}
	}
	if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil {
		if err := b.handleSentMessage(payloadAccount, &env, !allowRecovery); err != nil {
			if allowRecovery {
				b.recordReceiveRecoveryIssue(payloadAccount, line, "handle_sent_message_failed", err)
			}
			return false, fmt.Errorf("store Signal sent sync message: %w", err)
		}
	}
	return true, nil
}

// ParseReceiveEnvelope decodes the exact receive payload shape used by
// processReceiveLine, including signal-cli's result-envelope fallback. It is
// pure so durable decoders can share the retained receiver's JSON contract.
func ParseReceiveEnvelope(fallbackAccount string, line []byte) (string, Envelope, error) {
	var payload signalReceivePayload
	if err := json.Unmarshal(line, &payload); err != nil {
		return "", Envelope{}, err
	}
	env := payload.Envelope
	payloadAccount := strings.TrimSpace(payload.Account)
	if payload.Result != nil {
		if payloadAccount == "" {
			payloadAccount = strings.TrimSpace(payload.Result.Account)
		}
		if env.Timestamp == 0 && env.Source == "" && env.SourceNumber == "" && env.SourceUUID == "" && env.SourceServiceID == "" && env.DataMessage == nil && env.EditMessage == nil && env.SyncMessage == nil && env.TypingMessage == nil {
			env = payload.Result.Envelope
		}
	}
	if payloadAccount == "" {
		payloadAccount = fallbackAccount
	}
	return payloadAccount, env, nil
}

func (b *Bridge) recordReceiveRecoveryIssue(account string, rawLine []byte, reason string, err error) {
	if err := b.appendReceiveRecoveryRecord(account, rawLine, reason, err); err != nil {
		b.logger.Warn().Err(err).Str("reason", reason).Msg("Failed to quarantine Signal receive payload")
	}
	if !b.shouldTriggerReceiveRecovery() {
		return
	}
	account = normalizeSignalAddress(account)
	if account == "" {
		return
	}
	b.beginHistorySync()
	b.emitStatusChange()
	b.goTracked(func() {
		if syncErr := b.requestSync(account); syncErr != nil {
			b.logger.Debug().Err(syncErr).Str("reason", reason).Msg("Failed to request Signal recovery sync")
		}
	})
}

func (b *Bridge) appendReceiveRecoveryRecord(account string, rawLine []byte, reason string, cause error) error {
	b.recoveryMu.Lock()
	defer b.recoveryMu.Unlock()
	account = normalizeSignalAddress(account)
	if err := os.MkdirAll(b.configDir, 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(b.receiveRecoveryPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	record := signalReceiveRecoveryRecord{
		TimestampMS: now().UnixMilli(),
		Account:     account,
		Reason:      strings.TrimSpace(reason),
		Raw:         string(rawLine),
	}
	if cause != nil {
		record.Error = cause.Error()
	}
	encoded, marshalErr := json.Marshal(record)
	if marshalErr != nil {
		return marshalErr
	}
	if _, writeErr := file.Write(append(encoded, '\n')); writeErr != nil {
		return writeErr
	}
	return nil
}

func (b *Bridge) replayReceiveRecoveryQueue(account string) {
	if b == nil {
		return
	}
	path := b.receiveRecoveryPath()
	b.recoveryMu.Lock()
	defer b.recoveryMu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			b.logger.Debug().Err(err).Msg("Failed to read Signal receive recovery queue")
		}
		return
	}

	lines, readErr := readNDJSONLines(raw)
	if readErr != nil {
		b.logger.Debug().Err(readErr).Msg("Failed to scan Signal receive recovery queue")
		return
	}
	remaining := make([][]byte, 0)
	recovered := 0
	for _, recordLine := range lines {
		var record signalReceiveRecoveryRecord
		if err := json.Unmarshal(recordLine, &record); err != nil {
			remaining = append(remaining, append([]byte(nil), recordLine...))
			continue
		}
		if strings.TrimSpace(record.Raw) == "{" {
			// Versions that ran `signal-cli receive` queued stray braces from
			// its output. They hold no message, so replay can't resolve them.
			continue
		}
		rejectBefore := b.ingressRejected.Load()
		replayAccount := firstNonEmpty(strings.TrimSpace(record.Account), normalizeSignalAddress(account))
		resolved, err := b.processReceiveLineWithFailures(replayAccount, []byte(record.Raw), false, record.AttachmentErrors)
		if err != nil {
			b.logger.Debug().Err(err).Str("reason", record.Reason).Msg("Failed to replay Signal recovery payload")
		}
		if resolved && !b.shouldPreserveWAL(rejectBefore) {
			recovered++
			continue
		}
		remaining = append(remaining, append([]byte(nil), recordLine...))
	}
	if err := rewriteRecoveryQueue(path, remaining); err != nil {
		b.logger.Warn().Err(err).Msg("Failed to rewrite Signal receive recovery queue")
		return
	}
	if recovered > 0 {
		b.logger.Debug().Int("recovered", recovered).Msg("Replayed Signal recovery payloads")
	}
}

func readNDJSONLines(raw []byte) ([][]byte, error) {
	reader := bufio.NewReaderSize(bytes.NewReader(raw), 64*1024)
	var lines [][]byte
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			lines = append(lines, trimmed)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return lines, nil
			}
			return lines, err
		}
	}
}

func rewriteRecoveryQueue(path string, lines [][]byte) error {
	if len(lines) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	tempPath := path + ".tmp"
	file, err := os.OpenFile(tempPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if _, err := file.Write(bytes.TrimSpace(line)); err != nil {
			file.Close()
			return err
		}
		if _, err := file.Write([]byte{'\n'}); err != nil {
			file.Close()
			return err
		}
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

func (b *Bridge) receiveRecoveryPath() string {
	return filepath.Join(b.configDir, "signal-receive-recovery.ndjson")
}

func (b *Bridge) receiveRecoveryStatus() *ReceiveRecoveryStatus {
	if b == nil {
		return nil
	}
	b.recoveryMu.Lock()
	defer b.recoveryMu.Unlock()
	raw, err := os.ReadFile(b.receiveRecoveryPath())
	if err != nil {
		return nil
	}
	lines, err := readNDJSONLines(raw)
	if err != nil {
		return nil
	}
	status := &ReceiveRecoveryStatus{}
	for _, line := range lines {
		status.PendingCount++
		var record signalReceiveRecoveryRecord
		if err := json.Unmarshal(line, &record); err != nil {
			if status.LastIssueAt == 0 && status.LastIssueReason == "" {
				status.LastIssueReason = "invalid_record"
			}
			continue
		}
		if record.TimestampMS >= status.LastIssueAt {
			status.LastIssueAt = record.TimestampMS
			status.LastIssueReason = strings.TrimSpace(record.Reason)
		}
	}
	if status.PendingCount == 0 {
		return nil
	}
	return status
}

func (b *Bridge) shouldTriggerReceiveRecovery() bool {
	nowMS := now().UnixMilli()
	b.mu.Lock()
	defer b.mu.Unlock()
	if nowMS-b.lastReceiveRecoveryAt < int64(receiveRecoveryWindow/time.Millisecond) {
		return false
	}
	b.lastReceiveRecoveryAt = nowMS
	return true
}

func signalEnvelopeRecoveryReason(env *signalEnvelope) string {
	if env == nil {
		return ""
	}
	if env.EditMessage != nil {
		groupID := ""
		if info := signalEditGroupInfo(env.EditMessage); info != nil {
			groupID = strings.TrimSpace(info.GroupID)
		}
		if signalEnvelopeSource(env) == "" && groupID == "" {
			return "missing_edit_message_source"
		}
	}
	if env.DataMessage != nil {
		groupID := ""
		if env.DataMessage.GroupInfo != nil {
			groupID = strings.TrimSpace(env.DataMessage.GroupInfo.GroupID)
		}
		if signalEnvelopeSource(env) == "" && groupID == "" {
			return "missing_data_message_source"
		}
	}
	if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil {
		groupID := ""
		if info := signalSentGroupInfo(env.SyncMessage.SentMessage); info != nil {
			groupID = strings.TrimSpace(info.GroupID)
		}
		if signalSentTarget(env.SyncMessage.SentMessage) == "" && groupID == "" {
			return "missing_sent_message_target"
		}
	}
	return ""
}

func (b *Bridge) handleTypingMessage(account string, env *signalEnvelope) {
	if env == nil || env.TypingMessage == nil || b.callbacks.OnTypingChange == nil {
		return
	}
	source := b.resolveUnambiguousContactAddress(signalEnvelopeSource(env))
	if source == "" || addressesMatch(source, account) {
		return
	}
	groupID := ""
	if env.TypingMessage.GroupInfo != nil {
		groupID = strings.TrimSpace(env.TypingMessage.GroupInfo.GroupID)
	}
	groupID = firstNonEmpty(groupID, env.TypingMessage.GroupID)
	conversationID := signalConversationID(source, groupID)
	typing := strings.EqualFold(strings.TrimSpace(env.TypingMessage.Action), "started")
	b.callbacks.OnTypingChange(conversationID, firstNonEmpty(strings.TrimSpace(env.SourceName), source), source, typing)
}

func (b *Bridge) handleDataMessage(account string, env *signalEnvelope) error {
	return b.handleDataMessageWithDaemon(account, env, nil)
}

func (b *Bridge) handleDataMessageWithDaemon(account string, env *signalEnvelope, liveDaemon SignalDaemon) error {
	if env == nil || env.DataMessage == nil {
		return nil
	}

	source := b.resolveEnvelopeActor(env)
	groupID := ""
	groupTitle := ""
	if env.DataMessage.GroupInfo != nil {
		groupID = strings.TrimSpace(env.DataMessage.GroupInfo.GroupID)
		groupTitle = signalGroupTitle(env.DataMessage.GroupInfo)
	}
	if groupTitle == "" && groupID != "" {
		groupTitle = b.groupName(groupID)
	}
	if source == "" && groupID == "" {
		return nil
	}

	explicitACI := normalizeSignalAddress(firstNonEmpty(
		strings.TrimSpace(env.SourceServiceID),
		strings.TrimSpace(env.SourceUUID),
	))
	if strings.HasPrefix(explicitACI, "+") {
		explicitACI = ""
	}
	conversationID := b.directConversationIDForPeer(source, env.SourceNumber, explicitACI, groupID)
	if env.DataMessage.Reaction != nil {
		return b.applyReactionToConversation(conversationID, env.DataMessage.Reaction, b.resolveEnvelopeActor(env), account, env.ServerReceivedTimestamp)
	}

	isFromMe := source != "" && addressesMatch(source, account)
	if isFromMe {
		return nil
	}

	timestamp := env.DataMessage.Timestamp
	if timestamp == 0 {
		timestamp = env.Timestamp
	}
	body := env.DataMessage.displayBody()
	name := firstNonEmpty(strings.TrimSpace(env.SourceName), source)
	var (
		msg         *db.Message
		existing    *db.Conversation
		insertedNew bool
	)
	for attempt := 0; attempt < 3; attempt++ {
		attemptConvID := conversationID
		sourceID := signalIncomingSourceID(attemptConvID, source, timestamp, body)
		messageID := "signal:" + sourceID
		existingMsg, _ := b.store.GetMessageByID(messageID)
		if existingMsg != nil && strings.HasPrefix(strings.TrimSpace(existingMsg.SourceID), "received:") {
			// A colliding received-only row is a separate message that
			// UpsertSignalMessage will relocate; never inherit its attachment or
			// suppress unread count / incoming callbacks for the genuine message.
			existingMsg = nil
		}
		if existingMsg != nil && !existingMsg.IsFromMe && explicitACI != "" && timestamp > 0 {
			// If another ACI already owns this phone-keyed slot, resolve this
			// author's distinct ACI-specific destination BEFORE computing unread
			// count or inheriting attachment metadata.
			if existingACI, aErr := b.store.SignalMessageAuthorACI(existingMsg.MessageID); aErr == nil &&
				existingACI != "" && !strings.EqualFold(existingACI, explicitACI) {
				sourceID = signalIncomingSourceID(attemptConvID, strings.ToLower(explicitACI), timestamp, "")
				messageID = "signal:" + sourceID
				existingMsg, _ = b.store.GetMessageByID(messageID)
				if existingMsg != nil && strings.HasPrefix(strings.TrimSpace(existingMsg.SourceID), "received:") {
					existingMsg = nil
				}
			}
		}
		if existingMsg == nil && explicitACI != "" && timestamp > 0 {
			// If this message originally arrived when its phone was unambiguous
			// (stored under the phone hash — and for direct chats, under the phone
			// conversation ID) and is replayed after another ACI made the phone
			// ambiguous, reuse the original stored conversation and message ID so
			// replays update in place instead of creating a duplicate row.
			byACI, aciErr := b.store.FindSignalMessageByAuthorACI(attemptConvID, explicitACI, timestamp)
			if aciErr == nil && byACI == nil && groupID == "" {
				if rawPhone := normalizeSignalAddress(env.SourceNumber); rawPhone != "" {
					if phoneConv := signalConversationID(rawPhone, ""); phoneConv != "" && phoneConv != attemptConvID {
						byACI, aciErr = b.store.FindSignalMessageByAuthorACI(phoneConv, explicitACI, timestamp)
					}
				}
			}
			if aciErr == nil && byACI != nil {
				attemptConvID = byACI.ConversationID
				existingMsg = byACI
				messageID = byACI.MessageID
				sourceID = byACI.SourceID
			}
		}

		existing, _ = b.store.GetConversation(attemptConvID)
		convo := &db.Conversation{
			ConversationID: attemptConvID,
			Name:           name,
			IsGroup:        groupID != "",
			LastMessageTS:  timestamp,
			UnreadCount:    1,
			SourcePlatform: "signal",
			Participants:   "[]",
		}
		if existing != nil {
			*convo = *existing
			convo.LastMessageTS = maxInt64(existing.LastMessageTS, timestamp)
			convo.IsGroup = groupID != ""
			convo.SourcePlatform = "signal"
			convo.UnreadCount = existing.UnreadCount
			if existingMsg == nil {
				convo.UnreadCount = existing.UnreadCount + 1
			}
		}
		if convo.IsGroup {
			if groupTitle != "" {
				convo.Name = groupTitle
			} else if convo.Name == "" {
				convo.Name = "Signal Group"
			}
		} else {
			if convo.Name == "" {
				convo.Name = source
			}
			if participants, err := marshalParticipants([]participantJSON{{
				Name:   firstNonEmpty(name, source),
				Number: source,
			}}); err == nil {
				convo.Participants = participants
			}
		}

		replyToID, replyAuth := b.signalQuoteReplyTarget(attemptConvID, env.DataMessage.Quote, account)
		if replyToID == messageID {
			replyToID = ""
			replyAuth = nil
		}
		msg = &db.Message{
			MessageID:      messageID,
			ConversationID: attemptConvID,
			SenderName:     firstNonEmpty(name, convo.Name, source),
			SenderNumber:   source,
			Body:           body,
			TimestampMS:    timestamp,
			Status:         "received",
			IsFromMe:       false,
			MentionsMe:     signalMentionsMe(env.DataMessage.Mentions, account),
			ReplyToID:      replyToID,
			SourcePlatform: "signal",
			SourceID:       sourceID,
		}
		b.setSignalAttachment(msg, existingMsg, env.DataMessage.Attachments)
		placeholderID := ""
		if placeholder := b.findSignalMissingEditAliasWithACI(attemptConvID, timestamp, source, explicitACI, false); placeholder != nil && placeholder.MessageID != msg.MessageID {
			placeholderID = placeholder.MessageID
		}
		var upsertErr error
		insertedNew, upsertErr = b.store.UpsertSignalIncomingMessageAndConversationWithReplyAuthAndACIResult(msg, convo, placeholderID, true, replyAuth, explicitACI, true)
		if upsertErr != nil {
			if attempt < 2 && errors.Is(upsertErr, db.ErrSignalIncomingAuthorConflict) {
				continue
			}
			return upsertErr
		}
		conversationID = attemptConvID
		break
	}
	b.recordHistorySyncProgress(existing == nil, insertedNew)
	if liveDaemon != nil && b.callbacks.OnReadReceiptCandidate != nil &&
		timestamp > 0 && source != "" && !bridge.IsReadReceiptPlaceholderBody(msg.Body) {
		b.callbacks.OnReadReceiptCandidate(bridge.ReadReceiptCandidate{
			Platform:             "signal",
			RemoteConversationID: conversationID,
			RemoteMessageID:      msg.SourceID,
			SenderID:             source,
			TimestampMS:          timestamp,
			Client:               liveDaemon,
		})
	}
	if insertedNew && b.callbacks.OnIncomingMessage != nil {
		b.callbacks.OnIncomingMessage(msg)
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(conversationID)
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	return nil
}

func (b *Bridge) handleEditMessage(account string, env *signalEnvelope, synthesizeOnMissing bool) error {
	if env == nil || env.EditMessage == nil || env.EditMessage.DataMessage == nil {
		return nil
	}

	source := b.resolveEnvelopeActor(env)
	groupID := ""
	groupTitle := ""
	if info := signalEditGroupInfo(env.EditMessage); info != nil {
		groupID = strings.TrimSpace(info.GroupID)
		groupTitle = signalGroupTitle(info)
	}
	if groupTitle == "" && groupID != "" {
		groupTitle = b.groupName(groupID)
	}
	if source == "" && groupID == "" {
		return nil
	}
	if source != "" && addressesMatch(source, account) {
		return nil
	}
	editACI := normalizeSignalAddress(firstNonEmpty(strings.TrimSpace(env.SourceServiceID), strings.TrimSpace(env.SourceUUID)))
	if strings.HasPrefix(editACI, "+") {
		editACI = ""
	}
	conversationID := b.directConversationIDForPeer(source, env.SourceNumber, editACI, groupID)
	if err := b.ensureSignalConversation(conversationID, source, groupID, groupTitle, firstNonEmpty(strings.TrimSpace(env.SourceName), source), env.Timestamp, "signal", 0); err != nil {
		return err
	}
	editedMS := cmp.Or(env.EditMessage.DataMessage.Timestamp, env.Timestamp)
	err := b.applySignalEdit(conversationID, env.EditMessage.TargetSentTimestamp, editedMS, source, editACI, env.EditMessage.DataMessage, account)
	if err == nil || !errors.Is(err, errSignalEditTargetNotFound) || !synthesizeOnMissing {
		return err
	}
	replyID, replyAuth := b.signalQuoteReplyTarget(conversationID, env.EditMessage.DataMessage.Quote, account)
	return b.materializeMissingSignalEdit(signalMissingEditArgs{
		ConversationID: conversationID,
		TimestampMS:    env.EditMessage.TargetSentTimestamp,
		EditedMS:       editedMS,
		SenderName:     firstNonEmpty(strings.TrimSpace(env.SourceName), source),
		SenderNumber:   source,
		AuthorACI:      editACI,
		Body:           env.EditMessage.DataMessage.displayBody(),
		ReplyToID:      replyID,
		ReplyAuth:      replyAuth,
		DataMessage:    env.EditMessage.DataMessage,
		Account:        account,
		IsFromMe:       false,
		Status:         "received",
	})
}

func (b *Bridge) handleSentMessage(account string, env *signalEnvelope, synthesizeOnMissing bool) error {
	if env == nil || env.SyncMessage == nil || env.SyncMessage.SentMessage == nil {
		return nil
	}

	sent := env.SyncMessage.SentMessage
	if sent.EditMessage != nil {
		return b.handleSentEditMessage(account, env, synthesizeOnMissing)
	}
	groupID := ""
	groupTitle := ""
	if info := signalSentGroupInfo(sent); info != nil {
		groupID = strings.TrimSpace(info.GroupID)
		groupTitle = signalGroupTitle(info)
	}
	if groupTitle == "" && groupID != "" {
		groupTitle = b.groupName(groupID)
	}
	target := b.resolveSentTarget(sent)
	if target == "" && groupID == "" {
		return nil
	}

	sentDestPhone := firstNonEmpty(strings.TrimSpace(sent.DestinationNumber), strings.TrimSpace(sent.DestinationE164))
	sentDestACI := normalizeSignalAddress(firstNonEmpty(strings.TrimSpace(sent.DestinationServiceID), strings.TrimSpace(sent.DestinationUUID)))
	if strings.HasPrefix(sentDestACI, "+") {
		sentDestACI = ""
	}
	conversationID := b.directConversationIDForPeer(target, sentDestPhone, sentDestACI, groupID)
	if sent.Reaction != nil {
		return b.applyReactionToConversation(conversationID, sent.Reaction, b.resolveUnambiguousContactAddress(account), account, env.ServerReceivedTimestamp)
	}

	timestamp := sent.Timestamp
	if timestamp == 0 {
		timestamp = env.Timestamp
	}
	origBody := sent.displayBody()
	body := origBody

	var existingMsg *db.Message
	var existing *db.Conversation
	for attempt := 0; attempt < 2; attempt++ {
		var exactMatch bool
		existingMsg, exactMatch = b.matchLocalOutgoingMessageForAccount(conversationID, origBody, account, timestamp)
		if existingMsg != nil && !exactMatch {
			if ph := b.findSignalMissingEditAlias(conversationID, timestamp, account, true); ph != nil {
				// Never let a fuzzy body+drift match on a separate message at
				// T+delta consume an explicit missing-edit placeholder for T.
				existingMsg = nil
			}
		}
		messageID := localOutgoingMessageID(conversationID, timestamp, body)
		sourceID := strings.TrimPrefix(messageID, "signal:")
		if existingMsg == nil && timestamp > 0 {
			messageID = "signal:" + strconv.FormatInt(timestamp, 10)
			sourceID = strconv.FormatInt(timestamp, 10)
			if occupied, err := b.store.GetMessageByID(messageID); err == nil && occupied != nil &&
				(occupied.ConversationID != conversationID ||
					strings.HasPrefix(strings.TrimSpace(occupied.SourceID), "received:") ||
					!b.signalMessageOwnedByAccountAtCapture(occupied, account)) {
				fallbackHash := signalIncomingSourceID(conversationID, normalizeSignalAddress(account), timestamp, "")
				sourceID = strconv.FormatInt(timestamp, 10) + ":" + fallbackHash
				messageID = "signal:" + sourceID
			}
		}
		messageTimestamp := timestamp
		replyToID, replyAuth := b.signalQuoteReplyTarget(conversationID, sent.Quote, account)
		if existingMsg != nil {
			messageID = existingMsg.MessageID
			sourceID = firstNonEmpty(strings.TrimSpace(existingMsg.SourceID), strings.TrimPrefix(messageID, "signal:"))
			if existingMsg.TimestampMS > 0 {
				messageTimestamp = existingMsg.TimestampMS
			}
			if exactMatch {
				// Deterministic matches keep any valid existing link directly
				// from current transactional state (avoid writing a pre-read
				// snapshot back without revalidation if the target was deleted
				// and reassigned), repairing only when currently empty/invalid.
				if existingReply := strings.TrimSpace(existingMsg.ReplyToID); existingReply != "" {
					if valid, err := b.store.HasValidSignalReplyTarget(conversationID, messageID, existingReply); err == nil && valid {
						replyToID = ""
						replyAuth = nil
					}
				}
			} else {
				// The match can be a guess by text, so leave reply_to_id empty
				// to preserve the current transactional link in SQLite.
				replyToID = ""
				replyAuth = nil
			}
		}
		if replyToID == messageID {
			replyToID = ""
			replyAuth = nil
		}

		if attempt == 0 {
			existing, _ = b.store.GetConversation(conversationID)
			convo := &db.Conversation{
				ConversationID: conversationID,
				Name:           target,
				IsGroup:        groupID != "",
				LastMessageTS:  maxInt64(messageTimestamp, timestamp),
				UnreadCount:    0,
				SourcePlatform: "signal",
				Participants:   "[]",
			}
			if existing != nil {
				*convo = *existing
				convo.LastMessageTS = maxInt64(existing.LastMessageTS, maxInt64(messageTimestamp, timestamp))
				convo.IsGroup = groupID != ""
				convo.SourcePlatform = "signal"
			}
			if convo.IsGroup {
				if groupTitle != "" {
					convo.Name = groupTitle
				} else if convo.Name == "" {
					convo.Name = "Signal Group"
				}
			} else {
				if convo.Name == "" {
					convo.Name = target
				}
				if participants, err := marshalParticipants([]participantJSON{{
					Name:   firstNonEmpty(convo.Name, target),
					Number: target,
				}}); err == nil {
					convo.Participants = participants
				}
			}
			if err := b.store.UpsertConversationDelta(convo, 0); err != nil {
				return err
			}
		}

		senderName := firstNonEmpty(os.Getenv("OPENMESSAGES_MY_NAME"), "Me")
		msg := &db.Message{
			MessageID:      messageID,
			ConversationID: conversationID,
			SenderName:     senderName,
			SenderNumber:   account,
			Body:           body,
			TimestampMS:    messageTimestamp,
			Status:         "sent",
			IsFromMe:       true,
			ReplyToID:      replyToID,
			SourcePlatform: "signal",
			SourceID:       sourceID,
		}
		b.setSignalAttachment(msg, existingMsg, sent.Attachments)
		placeholderID := ""
		if existingMsg == nil || exactMatch {
			if placeholder := b.findSignalMissingEditAlias(conversationID, timestamp, account, true); placeholder != nil && placeholder.MessageID != msg.MessageID {
				placeholderID = placeholder.MessageID
			}
		}
		// An unedited sentMessage replay carries only the original send text, never
		// a later Desktop edit. When matching an existing numeric, composite, or
		// Desktop-edited outgoing row that already holds non-placeholder text and
		// no live placeholder edit is being merged, keep the existing text instead
		// of overwriting it with the replay.
		if existingMsg != nil && placeholderID == "" {
			_, isNum := signalTimestampID(existingMsg.SourceID)
			_, _, isFB := signalFallbackTimestamp(existingMsg.SourceID)
			desktopEdited, _ := b.store.IsSignalDesktopEdited(existingMsg.MessageID)
			if strings.TrimSpace(existingMsg.Body) != "" &&
				(desktopEdited || ((isNum || isFB) && !bridge.IsReadReceiptPlaceholderBody(existingMsg.Body))) {
				msg.Body = existingMsg.Body
			}
		}
		conflictFallbackID := ""
		// Only permit in-tx fallback redirection when msg was constructed fresh
		// from the sync transcript (existingMsg == nil); if existingMsg was
		// matched before tx began and another account concurrently claimed it,
		// return ErrSignalOutgoingOwnerConflict so we retry cleanly without
		// copying the other account's body/attachment/reply onto our fallback.
		if existingMsg == nil && timestamp > 0 {
			if normAcct := normalizeSignalAddress(account); normAcct != "" {
				conflictFallbackID = "signal:" + strconv.FormatInt(timestamp, 10) + ":" + signalIncomingSourceID(conversationID, normAcct, timestamp, "")
			}
		}
		if err := b.store.UpsertSignalOutgoingMessageWithReplyAuth(msg, b.accountAliases(account), conflictFallbackID, placeholderID, existingMsg == nil || exactMatch, replyAuth); err != nil {
			if (errors.Is(err, db.ErrSignalOutgoingReceivedConflict) || errors.Is(err, db.ErrSignalOutgoingOwnerConflict)) && attempt == 0 {
				continue
			}
			return err
		}
		break
	}
	if len(sent.Attachments) > 0 {
		b.cleanupReplacedSignalAttachment(existingMsg)
	}
	b.recordHistorySyncProgress(existing == nil, existingMsg == nil)
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(conversationID)
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	return nil
}

func (b *Bridge) handleSentEditMessage(account string, env *signalEnvelope, synthesizeOnMissing bool) error {
	if env == nil || env.SyncMessage == nil || env.SyncMessage.SentMessage == nil || env.SyncMessage.SentMessage.EditMessage == nil {
		return nil
	}

	sent := env.SyncMessage.SentMessage
	groupID := ""
	groupTitle := ""
	if info := signalSentGroupInfo(sent); info != nil {
		groupID = strings.TrimSpace(info.GroupID)
		groupTitle = signalGroupTitle(info)
	}
	if groupTitle == "" && groupID != "" {
		groupTitle = b.groupName(groupID)
	}
	target := b.resolveSentTarget(sent)
	if target == "" && groupID == "" {
		return nil
	}
	sentEditDestPhone := firstNonEmpty(strings.TrimSpace(sent.DestinationNumber), strings.TrimSpace(sent.DestinationE164))
	sentEditDestACI := normalizeSignalAddress(firstNonEmpty(strings.TrimSpace(sent.DestinationServiceID), strings.TrimSpace(sent.DestinationUUID)))
	if strings.HasPrefix(sentEditDestACI, "+") {
		sentEditDestACI = ""
	}
	conversationID := b.directConversationIDForPeer(target, sentEditDestPhone, sentEditDestACI, groupID)
	if err := b.ensureSignalConversation(conversationID, target, groupID, groupTitle, target, env.Timestamp, "signal", 0); err != nil {
		return err
	}
	if sent.EditMessage.DataMessage == nil {
		return nil
	}
	editedMS := cmp.Or(sent.EditMessage.DataMessage.Timestamp, env.Timestamp)
	err := b.applySignalEdit(conversationID, sent.EditMessage.TargetSentTimestamp, editedMS, b.resolveUnambiguousContactAddress(account), "", sent.EditMessage.DataMessage, account)
	if err == nil || !errors.Is(err, errSignalEditTargetNotFound) || !synthesizeOnMissing {
		return err
	}
	replyID, replyAuth := b.signalQuoteReplyTarget(conversationID, sent.EditMessage.DataMessage.Quote, account)
	return b.materializeMissingSignalEdit(signalMissingEditArgs{
		ConversationID: conversationID,
		TimestampMS:    sent.EditMessage.TargetSentTimestamp,
		EditedMS:       editedMS,
		SenderName:     firstNonEmpty(os.Getenv("OPENMESSAGES_MY_NAME"), "Me"),
		SenderNumber:   account,
		Body:           sent.EditMessage.DataMessage.displayBody(),
		ReplyToID:      replyID,
		ReplyAuth:      replyAuth,
		DataMessage:    sent.EditMessage.DataMessage,
		Account:        account,
		IsFromMe:       true,
		Status:         "sent",
	})
}

func (b *Bridge) ensureSignalConversation(conversationID, target, groupID, groupTitle, fallbackName string, timestamp int64, platform string, unreadDelta int) error {
	if b == nil || b.store == nil || conversationID == "" {
		return nil
	}
	existing, _ := b.store.GetConversation(conversationID)
	convo := &db.Conversation{
		ConversationID: conversationID,
		Name:           fallbackName,
		IsGroup:        groupID != "",
		LastMessageTS:  timestamp,
		UnreadCount:    maxInt(0, unreadDelta),
		SourcePlatform: platform,
		Participants:   "[]",
	}
	if existing != nil {
		*convo = *existing
		convo.LastMessageTS = maxInt64(existing.LastMessageTS, timestamp)
		convo.IsGroup = groupID != ""
		convo.SourcePlatform = platform
		convo.UnreadCount = maxInt(0, existing.UnreadCount+unreadDelta)
	}
	if convo.IsGroup {
		if groupTitle != "" {
			convo.Name = groupTitle
		} else if convo.Name == "" {
			convo.Name = "Signal Group"
		}
	} else {
		if convo.Name == "" {
			convo.Name = target
		}
		if participants, err := marshalParticipants([]participantJSON{{
			Name:   firstNonEmpty(convo.Name, fallbackName, target),
			Number: target,
		}}); err == nil {
			convo.Participants = participants
		}
	}
	return b.store.UpsertConversationDelta(convo, unreadDelta)
}

func (b *Bridge) applySignalEdit(conversationID string, targetTimestamp, editedMS int64, targetAuthor, explicitAuthorACI string, dataMessage *signalDataMessage, account string) error {
	if b == nil || b.store == nil || targetTimestamp == 0 || dataMessage == nil {
		return nil
	}
	resolvedAuthor := b.resolveUnambiguousContactAddress(targetAuthor)
	explicitAuthorACI = normalizeSignalAddress(explicitAuthorACI)
	if strings.HasPrefix(explicitAuthorACI, "+") {
		explicitAuthorACI = ""
	}
	for attempt := 0; attempt < 2; attempt++ {
		targetMessage, match, err := b.findTimestampTargetWithACI(conversationID, targetTimestamp, resolvedAuthor, explicitAuthorACI, account, true)
		if err != nil {
			return err
		}
		if targetMessage == nil {
			return errSignalEditTargetNotFound
		}
		replyToID, replyAuth := b.signalQuoteReplyTarget(conversationID, dataMessage.Quote, account)
		if match == signalTargetNearby && replyToID != "" && replyToID == targetMessage.MessageID {
			// The nearby heuristic selected the very message this edit quotes;
			// a reply cannot quote itself, so fail closed and let the caller
			// preserve the edit in a separate placeholder without overwriting
			// the quoted original.
			return errSignalEditTargetNotFound
		}
		updated := *targetMessage
		// Leave Reactions empty on edit upserts so ON CONFLICT preserves the live
		// reactions column inside the transaction rather than resurrecting a
		// reaction removed concurrently between lookup and upsert.
		updated.Reactions = ""
		updated.Body = dataMessage.displayBody()
		updated.Edited = true
		updated.MentionsMe = signalMentionsMe(dataMessage.Mentions, account)
		// A guess at the nearest message keeps its link: it can be the very message
		// that the edit quotes. Also reject self-links (e.g. an earlier send whose
		// confirmation time collided with a missing reply's sent timestamp).
		// When the edit does not supply a fresh validated quote, leave
		// updated.ReplyToID empty so the SQL UPDATE preserves the current
		// transactional reply_to_id rather than restoring a stale pre-read link
		// after target deletion/reassignment.
		var editReplyAuth *db.SignalReplyTargetAuth
		if replyToID != "" && replyToID != updated.MessageID && match != signalTargetNearby {
			updated.ReplyToID = replyToID
			editReplyAuth = replyAuth
		} else {
			updated.ReplyToID = ""
		}
		if len(dataMessage.Attachments) > 0 {
			updated.MimeType = strings.TrimSpace(dataMessage.Attachments[0].ContentType)
			updated.MediaID = encodeSignalAttachmentRef(dataMessage.Attachments[0].ID)
		}
		// The next edit names the message by this time. A guess at the nearest
		// message doesn't keep it: the message the edit names may not be stored yet.
		// Require the selected target row (and its durable author ACI when the
		// edit author is an ACI) to still match inside the transaction so an
		// edit racing placeholder completion or concurrent ACI reassignment
		// never overwrites another author's row.
		expectedAuthorACI := ""
		if !updated.IsFromMe {
			if explicitAuthorACI != "" {
				expectedAuthorACI = explicitAuthorACI
			} else if cand := normalizeSignalAddress(resolvedAuthor); cand != "" && !strings.HasPrefix(cand, "+") {
				expectedAuthorACI = cand
			} else if cand := normalizeSignalAddress(targetAuthor); cand != "" && !strings.HasPrefix(cand, "+") {
				expectedAuthorACI = cand
			}
		}
		err = b.store.UpdateExistingSignalEditWithAuthorAndReplyAuth(&updated, editedMS, match != signalTargetNearby, expectedAuthorACI, editReplyAuth)
		if errors.Is(err, db.ErrMessageNotFound) {
			if attempt == 0 {
				continue
			}
			return errSignalEditTargetNotFound
		}
		if err != nil {
			return err
		}
		break
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(conversationID)
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	return nil
}

var errSignalEditTargetNotFound = errors.New("signal edit target not found")

type signalMissingEditArgs struct {
	ConversationID string
	TimestampMS    int64
	EditedMS       int64
	SenderName     string
	SenderNumber   string
	AuthorACI      string
	Body           string
	ReplyToID      string
	ReplyAuth      *db.SignalReplyTargetAuth
	DataMessage    *signalDataMessage
	Account        string
	IsFromMe       bool
	Status         string
}

func (b *Bridge) materializeMissingSignalEdit(args signalMissingEditArgs) error {
	if b == nil || b.store == nil || strings.TrimSpace(args.ConversationID) == "" || args.DataMessage == nil {
		return nil
	}
	timestamp := args.TimestampMS
	if timestamp == 0 {
		timestamp = args.DataMessage.Timestamp
	}
	if timestamp == 0 {
		timestamp = now().UnixMilli()
	}
	placeholderSenderKey := args.SenderNumber
	if !args.IsFromMe {
		if normACI := strings.ToLower(strings.TrimSpace(args.AuthorACI)); normACI != "" && !strings.HasPrefix(normACI, "+") {
			placeholderSenderKey = normACI
		}
	}
	sourceID := signalMissingEditSourceID(args.ConversationID, placeholderSenderKey, timestamp)
	msg := &db.Message{
		MessageID:      "signal:" + sourceID,
		ConversationID: args.ConversationID,
		SenderName:     firstNonEmpty(strings.TrimSpace(args.SenderName), strings.TrimSpace(args.SenderNumber)),
		SenderNumber:   strings.TrimSpace(args.SenderNumber),
		Body:           strings.TrimSpace(args.Body),
		TimestampMS:    timestamp,
		Status:         firstNonEmpty(strings.TrimSpace(args.Status), "received"),
		IsFromMe:       args.IsFromMe,
		Edited:         true,
		MentionsMe:     signalMentionsMe(args.DataMessage.Mentions, args.Account),
		ReplyToID:      strings.TrimSpace(args.ReplyToID),
		SourcePlatform: "signal",
		SourceID:       sourceID,
	}
	if msg.Body == "" {
		msg.Body = args.DataMessage.displayBody()
	}
	if len(args.DataMessage.Attachments) > 0 {
		msg.MimeType = strings.TrimSpace(args.DataMessage.Attachments[0].ContentType)
		msg.MediaID = encodeSignalAttachmentRef(args.DataMessage.Attachments[0].ID)
	}
	var senderAliases []string
	if args.IsFromMe {
		senderAliases = b.accountAliases(args.Account)
	} else if resolved := b.resolveUnambiguousContactAddress(args.SenderNumber); resolved != "" {
		senderAliases = []string{resolved}
	}
	existingTargetID, err := b.store.UpsertSignalMissingEditPlaceholderWithAuthorAndReplyAuth(msg, args.EditedMS, args.EditedMS > 0, senderAliases, args.AuthorACI, args.ReplyAuth)
	if err != nil {
		return err
	}
	if existingTargetID != "" {
		// Original message arrived concurrently before placeholder creation;
		// apply the edit directly to the original instead.
		return b.applySignalEdit(args.ConversationID, timestamp, args.EditedMS, args.SenderNumber, args.AuthorACI, args.DataMessage, args.Account)
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(args.ConversationID)
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	return nil
}

func (b *Bridge) findSignalMissingEditAlias(conversationID string, timestampMS int64, senderNumber string, isFromMe bool) *db.Message {
	return b.findSignalMissingEditAliasWithACI(conversationID, timestampMS, senderNumber, "", isFromMe)
}

func (b *Bridge) findSignalMissingEditAliasWithACI(conversationID string, timestampMS int64, senderNumber, explicitACI string, isFromMe bool) *db.Message {
	if b == nil || b.store == nil || strings.TrimSpace(conversationID) == "" || timestampMS == 0 {
		return nil
	}
	messages, err := b.store.GetAllMessagesByConversationAtTimestamp(conversationID, timestampMS)
	if err != nil {
		return nil
	}
	senderNumber = normalizeSignalAddress(senderNumber)
	normTargetACI := strings.ToLower(strings.TrimSpace(explicitACI))
	if strings.HasPrefix(normTargetACI, "+") {
		normTargetACI = ""
	}
	if normTargetACI == "" && !isFromMe && senderNumber != "" && !strings.HasPrefix(senderNumber, "+") {
		normTargetACI = strings.ToLower(senderNumber)
	}
	var alias *db.Message
	for _, message := range messages {
		if message == nil || !strings.HasPrefix(strings.TrimSpace(message.SourceID), signalMissingEditSourcePrefix) {
			continue
		}
		if message.IsFromMe != isFromMe {
			continue
		}
		aciMatched := false
		if phACI, aErr := b.store.SignalMessageAuthorACI(message.MessageID); aErr != nil {
			return nil
		} else if phACI != "" {
			if isFromMe || normTargetACI == "" || !strings.EqualFold(phACI, normTargetACI) {
				continue
			}
			aciMatched = true
		}
		if !aciMatched && senderNumber != "" && !addressesMatch(normalizeSignalAddress(message.SenderNumber), senderNumber) {
			continue
		}
		if alias != nil {
			return nil
		}
		alias = message
	}
	return alias
}

func (b *Bridge) applyReactionToConversation(conversationID string, reaction *signalReaction, actorID, account string, serverReceivedTS int64) error {
	if reaction == nil || b == nil || b.store == nil {
		return nil
	}
	targetTimestamp := signalReactionTargetTimestamp(reaction)
	if targetTimestamp == 0 {
		return nil
	}
	targetAuthor := b.resolveReactionTargetAuthor(reaction, account)
	normTargetAuthor := strings.ToLower(normalizeSignalAddress(targetAuthor))
	normActorID := strings.ToLower(strings.TrimSpace(actorID))

	action := ""
	if reaction.IsRemove {
		action = "remove"
	}
	// If an earlier reaction add landed on a guessed nearby message, direct its
	// removal (including duplicate, mismatched-emoji, and post-restart removals)
	// exclusively to that durably recorded message without falling through.
	// Once removed, the redirect is marked removed=1 so a duplicate removal
	// never erases a subsequent independent reaction on that row.
	if reaction.IsRemove {
		handled, changed, err := b.store.RemoveSignalNearbyReactionTarget(
			conversationID,
			targetTimestamp,
			normTargetAuthor,
			normActorID,
			serverReceivedTS,
			func(stored, prevEmoji string) (string, bool, bool, error) {
				reqEmoji := strings.TrimSpace(reaction.Emoji)
				if reqEmoji != "" {
					if strings.TrimSpace(prevEmoji) != "" && reqEmoji != strings.TrimSpace(prevEmoji) {
						return stored, false, false, nil
					}
					if !storedReactionsContainActorEmoji(stored, actorID, reqEmoji) {
						return stored, false, true, nil
					}
				}
				next, chg, uErr := updateStoredReactions(stored, actorID, signalReactionStoreEmoji(reaction.Emoji, action))
				return next, chg, true, uErr
			},
		)
		if err != nil {
			return err
		}
		if handled {
			if changed && b.callbacks.OnMessagesChange != nil {
				b.callbacks.OnMessagesChange(conversationID)
			}
			return nil
		}
	}

	targetMessage, match, err := b.findTimestampTarget(conversationID, targetTimestamp, targetAuthor, account, false)
	if err != nil {
		return err
	}
	if targetMessage == nil {
		return nil
	}
	// If a replayed or updated reaction add still only matches via nearby guess
	// and a durable redirect was already recorded for this key, apply it to the
	// recorded target rather than planting a duplicate reaction on a newly
	// arrived nearer message.
	// Resolve any existing nearby redirect inside the SQLite transaction while
	// always revalidating ownership (is_from_me + sender_number on direct hits,
	// author compatibility on transactional redirects) so a concurrently deleted
	// and reassigned numeric row can never receive another account's reaction.
	changeFn := func(stored string) (string, bool, error) {
		if reaction.IsRemove && strings.TrimSpace(reaction.Emoji) != "" &&
			!storedReactionsContainActorEmoji(stored, actorID, reaction.Emoji) {
			return stored, false, nil
		}
		return updateStoredReactions(stored, actorID, signalReactionStoreEmoji(reaction.Emoji, action))
	}
	removePrevFn := func(prevStored, prevEmoji string) (string, bool, error) {
		expectedEmoji := strings.TrimSpace(prevEmoji)
		if expectedEmoji == "" {
			expectedEmoji = strings.TrimSpace(reaction.Emoji)
		}
		if expectedEmoji != "" &&
			!storedReactionsContainActorEmoji(prevStored, actorID, expectedEmoji) {
			return prevStored, false, nil
		}
		return updateStoredReactions(prevStored, actorID, "")
	}
	changed, err := b.store.UpdateSignalMessageReactionsAndRedirectForTarget(
		targetMessage.MessageID,
		targetMessage.IsFromMe,
		targetMessage.SenderNumber,
		serverReceivedTS,
		conversationID,
		targetTimestamp,
		normTargetAuthor,
		normActorID,
		reaction.Emoji,
		!reaction.IsRemove && match == signalTargetNearby,
		!reaction.IsRemove && match != signalTargetNearby,
		match != signalTargetNearby,
		changeFn,
		removePrevFn,
	)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(targetMessage.ConversationID)
	}
	return nil
}

func storedReactionsContainActorEmoji(existingJSON, actorID, emoji string) bool {
	reactions, err := parseStoredReactions(existingJSON)
	if err != nil {
		return false
	}
	actorID = strings.TrimSpace(actorID)
	emoji = strings.TrimSpace(emoji)
	if actorID == "" {
		return false
	}
	for _, r := range reactions {
		if emoji != "" && strings.TrimSpace(r.Emoji) != emoji {
			continue
		}
		if reactionActorIndex(r.Actors, actorID) >= 0 {
			return true
		}
	}
	return false
}

// findReactionTarget doesn't use edit times. A reaction can arrive before the
// edit it names and go to the author's nearest message; its removal, after the
// edit, would then go to the edited message and leave the reaction behind.
func (b *Bridge) findReactionTarget(conversationID string, reaction *signalReaction, account string) (*db.Message, error) {
	targetTimestamp := signalReactionTargetTimestamp(reaction)
	if reaction == nil || targetTimestamp == 0 {
		return nil, nil
	}
	targetAuthor := b.resolveReactionTargetAuthor(reaction, account)
	target, _, err := b.findTimestampTarget(conversationID, targetTimestamp, targetAuthor, account, false)
	return target, err
}

// signalTargetMatch says how findTimestampTarget found a message.
type signalTargetMatch int

const (
	signalTargetSent   signalTargetMatch = iota // sent at the named time
	signalTargetEdited                          // edited at the named time
	signalTargetNearby                          // the author's nearest message, a guess
)

// findTimestampTarget returns the message that an edit or a reaction names by
// targetTimestamp: the author's message sent then, else, with useEditTimes, the
// author's message edited then, else the author's nearest message. A payload
// that names no author can't use edit times, which could be anyone's in a group.
func (b *Bridge) findTimestampTarget(conversationID string, targetTimestamp int64, targetAuthor, account string, useEditTimes bool) (*db.Message, signalTargetMatch, error) {
	return b.findTimestampTargetWithACI(conversationID, targetTimestamp, targetAuthor, "", account, useEditTimes)
}

func (b *Bridge) findTimestampTargetWithACI(conversationID string, targetTimestamp int64, targetAuthor, explicitACI, account string, useEditTimes bool) (*db.Message, signalTargetMatch, error) {
	if b == nil || b.store == nil || targetTimestamp == 0 {
		return nil, signalTargetNearby, nil
	}
	explicitACI = normalizeSignalAddress(explicitACI)
	if strings.HasPrefix(explicitACI, "+") {
		explicitACI = ""
	}
	if explicitACI == "" && targetAuthor != "" && !strings.HasPrefix(targetAuthor, "+") {
		explicitACI = normalizeSignalAddress(targetAuthor)
	}
	aliasSnap := b.newSignalAliasSnapshot()
	isSelfAuthor := account != "" && targetAuthor != "" && aliasSnap.ownsAddress(targetAuthor, account)
	var authCandidates []*db.Message
	if useEditTimes && targetAuthor != "" && targetTimestamp > 0 {
		// For edits, prioritize authoritative verified send IDs ("signal:<T>"
		// and "signal:<T>:<aliasHash>") before timestamp proximity so a message
		// whose stored confirmation TimestampMS drifted cannot be beaten by an
		// unrelated nearby message. Collect ALL matching authoritative,
		// composite-fallback, and eligible senderless self candidates into one
		// union before deciding uniqueness so two verified candidates fail closed.
		tsStr := strconv.FormatInt(targetTimestamp, 10)
		authIDs := []string{"signal:" + tsStr}
		seenAuthID := map[string]bool{"signal:" + tsStr: true}
		for _, alias := range aliasSnap.aliases(targetAuthor) {
			spellings := []string{alias}
			if lower := strings.ToLower(alias); lower != alias {
				spellings = append(spellings, lower)
			}
			if upper := strings.ToUpper(alias); upper != alias {
				spellings = append(spellings, upper)
			}
			for _, seed := range spellings {
				cid := "signal:" + tsStr + ":" + signalIncomingSourceID(conversationID, seed, targetTimestamp, "")
				if !seenAuthID[cid] {
					seenAuthID[cid] = true
					authIDs = append(authIDs, cid)
				}
			}
		}
		var senderlessSelf []*db.Message
		for _, id := range authIDs {
			if m, gErr := b.store.GetMessageByID(id); gErr == nil && m != nil &&
				m.ConversationID == conversationID &&
				m.SourcePlatform == "signal" &&
				!signalMessageSentAtConflicts(m, targetTimestamp) {
				if strings.TrimSpace(m.SenderNumber) == "" {
					if isSelfAuthor && m.IsFromMe {
						senderlessSelf = append(senderlessSelf, m)
					}
					continue
				}
				authCandidates = append(authCandidates, m)
			}
		}
		if isSelfAuthor {
			ownedFB, fbCount := b.findUniqueOwnedSignalFallbackWithSnap(conversationID, account, targetTimestamp, aliasSnap)
			if fbCount > 1 {
				// Multiple composite fallbacks owned by this account exist at
				// targetTimestamp: fail closed instead of picking the first.
				return nil, signalTargetNearby, nil
			}
			if fbCount == 1 && ownedFB != nil && !signalMessageSentAtConflicts(ownedFB, targetTimestamp) && !seenAuthID[ownedFB.MessageID] {
				if strings.TrimSpace(ownedFB.SenderNumber) == "" {
					senderlessSelf = append(senderlessSelf, ownedFB)
				} else {
					authCandidates = append(authCandidates, ownedFB)
				}
			}
		}
		resolvedTarget := normalizeSignalAddress(aliasSnap.resolve(targetAuthor))
		var matchedAuth []*db.Message
		seenMatchedAuth := map[string]bool{}
		addAuth := func(m *db.Message) {
			if m == nil || seenMatchedAuth[m.MessageID] {
				return
			}
			seenMatchedAuth[m.MessageID] = true
			matchedAuth = append(matchedAuth, m)
		}
		for _, m := range authCandidates {
			if m == nil || seenMatchedAuth[m.MessageID] {
				continue
			}
			sender := normalizeSignalAddress(m.SenderNumber)
			resolvedSender := ""
			if sender != "" {
				resolvedSender = normalizeSignalAddress(aliasSnap.resolve(sender))
			}
			if addressesMatch(sender, targetAuthor) ||
				(resolvedSender != "" && resolvedTarget != "" && addressesMatch(resolvedSender, resolvedTarget)) {
				addAuth(m)
			}
		}
		for _, m := range senderlessSelf {
			addAuth(m)
		}
		if len(matchedAuth) > 1 {
			return nil, signalTargetNearby, nil
		}
		if len(matchedAuth) == 1 {
			return matchedAuth[0], signalTargetSent, nil
		}
	}
	// Load every row at exact targetTimestamp without truncation so crowded
	// timestamps never hide a second exact candidate or trigger speculative
	// nearby editing.
	messages, err := b.store.GetAllMessagesByConversationAtTimestamp(conversationID, targetTimestamp)
	if err != nil {
		return nil, signalTargetNearby, err
	}
	exactCandidates := make([]*db.Message, 0, len(messages))
	for _, m := range messages {
		if !signalMessageSentAtConflicts(m, targetTimestamp) {
			exactCandidates = append(exactCandidates, m)
		}
	}
	// Construct the full union of eligible exact matches before returning,
	// requiring a single distinct proven message rather than picking the first
	// match or letting an unproven phone row mask a proven ACI match.
	var exactUnion []*db.Message
	seenExact := map[string]bool{}
	addExact := func(m *db.Message) {
		if m == nil || seenExact[m.MessageID] {
			return
		}
		seenExact[m.MessageID] = true
		exactUnion = append(exactUnion, m)
	}
	resolvedTargetExact := ""
	if targetAuthor != "" {
		resolvedTargetExact = normalizeSignalAddress(aliasSnap.resolve(targetAuthor))
	}
	if explicitACI != "" {
		for _, m := range exactCandidates {
			if m == nil {
				continue
			}
			if !m.IsFromMe {
				storedACI, aErr := b.store.SignalMessageAuthorACI(m.MessageID)
				if aErr != nil {
					return nil, signalTargetNearby, aErr
				}
				if storedACI != "" {
					if strings.EqualFold(storedACI, explicitACI) {
						addExact(m)
					}
					continue
				}
				sender := normalizeSignalAddress(m.SenderNumber)
				if sender != "" && !strings.HasPrefix(sender, "+") && strings.EqualFold(sender, explicitACI) {
					addExact(m)
				}
				continue
			}
			if targetAuthor != "" {
				sender := normalizeSignalAddress(m.SenderNumber)
				resolvedSender := ""
				if sender != "" {
					resolvedSender = normalizeSignalAddress(aliasSnap.resolve(sender))
				}
				if addressesMatch(sender, targetAuthor) ||
					(resolvedSender != "" && resolvedTargetExact != "" && addressesMatch(resolvedSender, resolvedTargetExact)) {
					addExact(m)
				}
			}
		}
		byACI, aciErr := b.store.FindSignalMessageByAuthorACI(conversationID, explicitACI, targetTimestamp)
		if aciErr != nil {
			return nil, signalTargetNearby, aciErr
		}
		if byACI != nil && !signalMessageSentAtConflicts(byACI, targetTimestamp) {
			addExact(byACI)
		}
		if len(exactUnion) == 1 {
			return exactUnion[0], signalTargetSent, nil
		}
		if len(exactUnion) > 1 {
			return nil, signalTargetNearby, nil
		}
	} else {
		if targetAuthor == "" {
			for _, m := range exactCandidates {
				addExact(m)
			}
		} else {
			for _, m := range exactCandidates {
				if m == nil {
					continue
				}
				sender := normalizeSignalAddress(m.SenderNumber)
				resolvedSender := ""
				if sender != "" {
					resolvedSender = normalizeSignalAddress(aliasSnap.resolve(sender))
				}
				if addressesMatch(sender, targetAuthor) ||
					(resolvedSender != "" && resolvedTargetExact != "" && addressesMatch(resolvedSender, resolvedTargetExact)) {
					addExact(m)
				}
			}
		}
		if len(exactUnion) == 1 {
			return exactUnion[0], signalTargetSent, nil
		}
		if len(exactUnion) > 1 {
			return nil, signalTargetNearby, nil
		}
	}
	var editedCandidates []*db.Message
	if useEditTimes && (targetAuthor != "" || explicitACI != "") {
		liveEdited, err := b.store.SignalMessagesEditedAt(conversationID, targetTimestamp)
		if err != nil {
			return nil, signalTargetNearby, err
		}
		desktopEdited, err := b.store.SignalMessagesDesktopEditedAt(conversationID, targetTimestamp)
		if err != nil {
			return nil, signalTargetNearby, err
		}
		edited := make([]*db.Message, 0, len(liveEdited)+len(desktopEdited))
		seenEditedID := map[string]bool{}
		for _, m := range liveEdited {
			if m != nil && !seenEditedID[m.MessageID] {
				seenEditedID[m.MessageID] = true
				edited = append(edited, m)
			}
		}
		for _, m := range desktopEdited {
			if m != nil && !seenEditedID[m.MessageID] {
				seenEditedID[m.MessageID] = true
				edited = append(edited, m)
			}
		}
		editedCandidates = edited
		// Collect all matching edited messages across direct sender matching,
		// durable SignalMessageAuthorACI matching, and eligible senderless self
		// rows before checking cardinality, applying the same affirmative
		// explicit-ACI predicate as exact-send lookup.
		var unionMatches []*db.Message
		seenMatch := map[string]bool{}
		addMatch := func(m *db.Message) {
			if m == nil || seenMatch[m.MessageID] {
				return
			}
			seenMatch[m.MessageID] = true
			unionMatches = append(unionMatches, m)
		}
		if explicitACI != "" {
			for _, m := range edited {
				if m == nil {
					continue
				}
				if !m.IsFromMe {
					if m.ConversationID != conversationID || m.SourcePlatform != "signal" ||
						strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
						continue
					}
					storedACI, aErr := b.store.SignalMessageAuthorACI(m.MessageID)
					if aErr != nil {
						return nil, signalTargetNearby, aErr
					}
					if storedACI != "" {
						if strings.EqualFold(storedACI, explicitACI) {
							addMatch(m)
						}
						continue
					}
					sender := normalizeSignalAddress(m.SenderNumber)
					if sender != "" && !strings.HasPrefix(sender, "+") && strings.EqualFold(sender, explicitACI) {
						addMatch(m)
					}
					continue
				}
				if targetAuthor != "" {
					sender := normalizeSignalAddress(m.SenderNumber)
					resolvedSender := ""
					if sender != "" {
						resolvedSender = normalizeSignalAddress(aliasSnap.resolve(sender))
					}
					if addressesMatch(sender, targetAuthor) ||
						(resolvedSender != "" && resolvedTargetExact != "" && addressesMatch(resolvedSender, resolvedTargetExact)) {
						addMatch(m)
					}
				}
			}
		} else if targetAuthor == "" {
			if directTarget := pickReactionTargetMessage(edited, targetAuthor, targetTimestamp, aliasSnap.resolve); directTarget != nil {
				addMatch(directTarget)
			}
		} else {
			for _, m := range edited {
				if m == nil {
					continue
				}
				sender := normalizeSignalAddress(m.SenderNumber)
				resolvedSender := ""
				if sender != "" {
					resolvedSender = normalizeSignalAddress(aliasSnap.resolve(sender))
				}
				if addressesMatch(sender, targetAuthor) ||
					(resolvedSender != "" && resolvedTargetExact != "" && addressesMatch(resolvedSender, resolvedTargetExact)) {
					addMatch(m)
				}
			}
		}
		if isSelfAuthor {
			selfAliases := aliasSnap.aliases(account)
			if targetAuthor != "" {
				selfAliases = append(append([]string{}, selfAliases...), targetAuthor)
			}
			for _, m := range edited {
				if m != nil && m.ConversationID == conversationID && m.SourcePlatform == "signal" &&
					m.IsFromMe && strings.TrimSpace(m.SenderNumber) == "" {
					if fbTS, suffix, isFB := signalFallbackTimestamp(m.SourceID); isFB {
						hashMatches := false
						for _, alias := range selfAliases {
							if alias = strings.TrimSpace(alias); alias != "" &&
								v2keys.SignalCompositeHashMatchesSeed(conversationID, alias, fbTS, suffix) {
								hashMatches = true
								break
							}
						}
						if !hashMatches {
							continue
						}
					}
					addMatch(m)
				}
			}
		}
		if len(unionMatches) == 1 {
			return unionMatches[0], signalTargetEdited, nil
		}
		if len(unionMatches) > 1 {
			return nil, signalTargetNearby, nil
		}
	}
	if useEditTimes {
		var compositeCandidates []*db.Message
		if targetTimestamp > 0 {
			if cands, cErr := b.store.GetSignalCompositeFallbacksBySentTimestamp(conversationID, targetTimestamp); cErr == nil {
				compositeCandidates = cands
			}
		}
		if hasUnresolvedExactEditCandidate(authCandidates, exactCandidates, editedCandidates, compositeCandidates, targetAuthor, isSelfAuthor) {
			// An exact-timestamp, edit-time, or composite-fallback candidate
			// exists with unresolved or conflicting ownership (e.g. cold
			// contact cache with an ACI sender): fail closed rather than
			// speculatively editing an unrelated nearby message.
			return nil, signalTargetNearby, nil
		}
	}
	windowMS := int64(reactionMatchWindow / time.Millisecond)
	messages, err = b.store.GetMessagesByConversationBetween(conversationID, targetTimestamp-windowMS, targetTimestamp+windowMS, 50)
	if err != nil {
		return nil, signalTargetNearby, err
	}
	filtered := make([]*db.Message, 0, len(messages))
	for _, m := range messages {
		if m == nil || strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
			continue
		}
		if useEditTimes && signalMessageHasDriftedSendTimestamp(m) {
			continue
		}
		filtered = append(filtered, m)
	}
	messages = filtered
	// Do not expand speculative nearby matches across aliases or trigger
	// synchronous contact refreshes during candidate iteration.
	return pickReactionTargetMessage(messages, targetAuthor, targetTimestamp, nil), signalTargetNearby, nil
}

// signalAuthoritativeSendTimestamp extracts the authoritative send timestamp
// embedded in a numeric ("signal:<T>") or composite ("signal:<T>:<40-hex>")
// Signal message ID.
func signalAuthoritativeSendTimestamp(messageID string) (int64, bool) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(messageID), "signal:")
	if !ok || raw == "" {
		return 0, false
	}
	if ts, ok := signalTimestampID(raw); ok {
		return ts, true
	}
	if ts, _, ok := signalFallbackTimestamp(raw); ok {
		return ts, true
	}
	return 0, false
}

// signalMessageSentAtConflicts reports whether m cannot have been sent at
// targetTimestamp: either it only records a received timestamp, or its
// authoritative numeric/composite send ID names a different timestamp.
func signalMessageSentAtConflicts(m *db.Message, targetTimestamp int64) bool {
	if m == nil {
		return true
	}
	if strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
		return true
	}
	if ts, ok := signalAuthoritativeSendTimestamp(m.MessageID); ok && ts != targetTimestamp {
		return true
	}
	return false
}

// signalMessageHasDriftedSendTimestamp reports whether m is either received-only
// or carries an authoritative send ID whose timestamp disagrees with its stored
// confirmation TimestampMS (indicating a confirmation-time collision that must
// not win nearby edit fallback at the drifted confirmation timestamp).
func signalMessageHasDriftedSendTimestamp(m *db.Message) bool {
	if m == nil {
		return true
	}
	if strings.HasPrefix(strings.TrimSpace(m.SourceID), "received:") {
		return true
	}
	if ts, ok := signalAuthoritativeSendTimestamp(m.MessageID); ok && m.TimestampMS > 0 && ts != m.TimestampMS {
		return true
	}
	return false
}

func pickReactionTargetMessage(messages []*db.Message, targetAuthor string, targetTimestamp int64, resolve func(string) string) *db.Message {
	if len(messages) == 0 {
		return nil
	}
	resolvedTarget := targetAuthor
	if resolve != nil && targetAuthor != "" {
		resolvedTarget = normalizeSignalAddress(resolve(targetAuthor))
	}
	var best *db.Message
	bestDelta := int64(-1)
	bestAuthorMatch := false
	for _, message := range messages {
		if message == nil {
			continue
		}
		sender := normalizeSignalAddress(message.SenderNumber)
		resolvedSender := sender
		if resolve != nil && sender != "" {
			resolvedSender = normalizeSignalAddress(resolve(sender))
		}
		authorMatch := targetAuthor != "" && (addressesMatch(sender, targetAuthor) ||
			(resolvedSender != "" && resolvedTarget != "" && addressesMatch(resolvedSender, resolvedTarget)))
		if targetAuthor != "" && !authorMatch {
			continue
		}
		delta := absInt64(message.TimestampMS - targetTimestamp)
		if best == nil || delta < bestDelta || (!bestAuthorMatch && authorMatch) {
			best = message
			bestDelta = delta
			bestAuthorMatch = authorMatch
		}
	}
	if best != nil || targetAuthor != "" {
		return best
	}
	for _, message := range messages {
		if message != nil {
			return message
		}
	}
	return nil
}

func (b *Bridge) emitStatusChange() {
	if b.callbacks.OnStatusChange != nil {
		b.callbacks.OnStatusChange()
	}
}

func (b *Bridge) beginHistorySync() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.historySync.startedAt = now().UnixMilli()
	b.historySync.lastImportAt = 0
	b.historySync.importedConversations = 0
	b.historySync.importedMessages = 0
}

func (b *Bridge) recordHistorySyncProgress(newConversation, newMessage bool) {
	if !newConversation && !newMessage {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.historySync.startedAt == 0 {
		return
	}
	if newConversation {
		b.historySync.importedConversations++
	}
	if newMessage {
		b.historySync.importedMessages++
	}
	b.historySync.lastImportAt = now().UnixMilli()
}

func (b *Bridge) historySyncSnapshotLocked() *HistorySyncSnapshot {
	if b.historySync.startedAt == 0 {
		return nil
	}
	activityAt := b.historySync.startedAt
	if b.historySync.lastImportAt > activityAt {
		activityAt = b.historySync.lastImportAt
	}
	running := now().UnixMilli()-activityAt < int64(historySyncQuietAfter/time.Millisecond)
	snapshot := &HistorySyncSnapshot{
		Running:               running,
		StartedAt:             b.historySync.startedAt,
		ImportedConversations: b.historySync.importedConversations,
		ImportedMessages:      b.historySync.importedMessages,
	}
	if !running {
		snapshot.CompletedAt = activityAt
	}
	return snapshot
}

func (b *Bridge) cancelBackgroundWork(clearPairQR bool) {
	b.mu.Lock()
	if b.pairCancel != nil {
		b.pairCancel()
		b.pairCancel = nil
	}
	if b.receiveCancel != nil {
		b.receiveCancel()
		b.receiveCancel = nil
	}
	if clearPairQR {
		b.qr = QRSnapshot{}
	}
	b.mu.Unlock()
}

func (b *Bridge) usableAccount() (string, error) {
	b.mu.RLock()
	account := b.account
	b.mu.RUnlock()
	if account == "" {
		account = b.firstStoredAccount()
	}
	if account == "" {
		return "", errors.New("signal is not paired")
	}
	return account, nil
}

func matchProbedAccount(accounts []string, expected string) string {
	if expected = normalizeSignalAddress(expected); expected != "" {
		for _, account := range accounts {
			if addressesMatch(account, expected) {
				return account
			}
		}
		return ""
	}
	if len(accounts) > 0 {
		return accounts[0]
	}
	return ""
}

func (b *Bridge) probeAccount(ctx context.Context, expected string) (string, error) {
	output, err := runSignalCLI(ctx, b.configDir, "--output", "json", "listAccounts")
	accounts := parseSignalAccounts(output)
	if err != nil && len(accounts) == 0 {
		return "", commandError("list Signal accounts", err, output)
	}
	return matchProbedAccount(accounts, expected), nil
}

func (b *Bridge) groupName(groupID string) string {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return ""
	}
	b.mu.RLock()
	name := strings.TrimSpace(b.groupNames[groupID])
	b.mu.RUnlock()
	if name != "" {
		return name
	}
	b.refreshGroupNames("")
	b.mu.RLock()
	defer b.mu.RUnlock()
	return strings.TrimSpace(b.groupNames[groupID])
}

func (b *Bridge) refreshGroupNames(account string) {
	_ = b.refreshGroupNamesContext(context.Background(), account)
}

func (b *Bridge) refreshGroupNamesContext(ctx context.Context, account string) error {
	if b == nil || b.store == nil || b.activeDaemon() == nil {
		return nil
	}
	if account = normalizeSignalAddress(account); account == "" {
		account, _ = b.usableAccount()
	}
	if account == "" {
		return nil
	}
	output, errData, err, _ := b.callDaemonContext(ctx, 5*time.Second, "listGroups", map[string]any{"account": account})
	if err != nil {
		cmdErr := commandError("list Signal groups", err, errData)
		b.logger.Debug().Err(cmdErr).Msg("Failed to refresh Signal groups")
		return cmdErr
	}
	groups := parseSignalGroups(output)
	b.mu.Lock()
	if b.groupNames == nil {
		b.groupNames = map[string]string{}
	}
	for id, name := range groups {
		b.groupNames[id] = name
	}
	b.groupsLoaded = true
	b.mu.Unlock()
	if len(groups) == 0 {
		return nil
	}

	count, err := b.store.ConversationCount("signal")
	if err != nil || count == 0 {
		return nil
	}
	conversations, err := b.store.ListConversationsByPlatform("signal", count)
	if err != nil {
		return nil
	}
	changed := false
	for _, convo := range conversations {
		if convo == nil || !strings.HasPrefix(convo.ConversationID, "signal-group:") {
			continue
		}
		groupID := strings.TrimPrefix(convo.ConversationID, "signal-group:")
		name := strings.TrimSpace(groups[groupID])
		if name == "" || name == strings.TrimSpace(convo.Name) {
			continue
		}
		updated := *convo
		updated.Name = name
		if err := b.store.UpsertConversation(&updated); err != nil {
			continue
		}
		changed = true
	}
	if changed && b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	return nil
}

func (b *Bridge) resolveContactAddress(value string) string {
	value = normalizeSignalAddress(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "+") {
		return value
	}
	b.mu.RLock()
	resolved := normalizeSignalAddress(b.contactByACI[value])
	b.mu.RUnlock()
	if resolved != "" {
		return resolved
	}
	b.refreshContacts("")
	b.mu.RLock()
	defer b.mu.RUnlock()
	if resolved = normalizeSignalAddress(b.contactByACI[value]); resolved != "" {
		return resolved
	}
	return value
}

// resolveUnambiguousContactAddress warms the contact cache when needed and
// then resolves value strictly through bidirectional 1:1 unique aliases across
// cached and persisted mappings so conflicting ACIs never collapse to a shared
// phone number.
func (b *Bridge) resolveUnambiguousContactAddress(value string) string {
	norm := normalizeSignalAddress(value)
	if norm == "" {
		return ""
	}
	if strings.HasPrefix(norm, "+") {
		return norm
	}
	if b != nil {
		_ = b.resolveContactAddress(norm)
		return b.resolveContactOrPersistedAddressAtCapture(norm)
	}
	return norm
}

// resolveContactAddressAtCapture resolves only from the already-loaded contact
// cache and persisted unambiguous 1:1 aliases. Unlike resolveContactAddress, it
// must not refresh contacts: capture is on the durable tee boundary, where
// running signal-cli or mutating state would make observation change receive
// behavior. Ambiguous mappings (e.g. two ACIs sharing a phone) return "" so
// callers preserve explicit ACI identities.
func (b *Bridge) resolveContactAddressAtCapture(value string) string {
	value = normalizeSignalAddress(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "+") {
		return value
	}
	if resolved := b.resolveContactOrPersistedAddressAtCapture(value); resolved != "" && !addressesMatch(resolved, value) {
		return resolved
	}
	return ""
}

func (b *Bridge) refreshContacts(account string) {
	_ = b.refreshContactsContext(context.Background(), account)
}

func (b *Bridge) refreshContactsContext(ctx context.Context, account string) error {
	if b == nil || b.activeDaemon() == nil {
		return nil
	}
	if account = normalizeSignalAddress(account); account == "" {
		account, _ = b.usableAccount()
	}
	if account == "" {
		return nil
	}
	output, errData, err, _ := b.callDaemonContext(ctx, 5*time.Second, "listContacts", map[string]any{"account": account})
	if err != nil {
		cmdErr := commandError("list Signal contacts", err, errData)
		b.logger.Debug().Err(cmdErr).Msg("Failed to refresh Signal contacts")
		return cmdErr
	}
	b.applyContactsOutput(output)
	b.mu.Lock()
	b.contactsLoaded = true
	b.mu.Unlock()
	return nil
}

func (b *Bridge) applyContactsOutput(output []byte) {
	contacts := parseSignalContacts(output)
	if len(contacts) == 0 {
		return
	}
	b.mu.Lock()
	if b.contactByACI == nil {
		b.contactByACI = map[string]string{}
	}
	for aci, number := range contacts {
		b.contactByACI[aci] = number
	}
	b.mu.Unlock()
}

func (b *Bridge) firstStoredAccount() string {
	path := filepath.Join(b.configDir, "data", "accounts.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return firstSignalAccount(raw)
}

func parseSignalAccounts(raw []byte) []string {
	accounts := decodedSignalAccounts(raw)
	if len(accounts) > 0 {
		sort.Strings(accounts)
		return accounts
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := normalizeSignalAddress(scanner.Text())
		if isSignalAccountAddress(line) {
			accounts = append(accounts, line)
		}
	}
	sort.Strings(accounts)
	return accounts
}

func firstSignalAccount(raw []byte) string {
	accounts := decodedSignalAccounts(raw)
	if len(accounts) == 0 {
		return ""
	}
	return accounts[0]
}

func decodedSignalAccounts(raw []byte) []string {
	type signalAccount struct {
		Number string `json:"number"`
	}
	seen := map[string]struct{}{}
	accounts := make([]string, 0, 4)
	appendAccount := func(number string) {
		account := normalizeSignalAddress(number)
		if !isSignalAccountAddress(account) {
			return
		}
		if _, ok := seen[account]; ok {
			return
		}
		seen[account] = struct{}{}
		accounts = append(accounts, account)
	}

	// The buffer comes from CombinedOutput, so signal-cli's stderr is mixed in
	// with its --output=json payload. A whole-buffer decode is therefore only
	// the happy path: any WARN line ahead of the JSON makes it fail. Try the
	// whole buffer first (cheapest, and correct when signal-cli was quiet),
	// then each line on its own -- the same noise-tolerant convention
	// decodeSignalSendJSON already uses on the send path.
	for _, chunk := range append([][]byte{raw}, jsonCandidateLines(raw)...) {
		var list []signalAccount
		if err := json.Unmarshal(chunk, &list); err == nil {
			for _, item := range list {
				appendAccount(item.Number)
			}
		}

		var wrapped struct {
			Accounts []signalAccount `json:"accounts"`
		}
		if err := json.Unmarshal(chunk, &wrapped); err == nil {
			for _, item := range wrapped.Accounts {
				appendAccount(item.Number)
			}
		}
		if len(accounts) > 0 {
			break
		}
	}

	return accounts
}

// jsonCandidateLines returns the lines of raw that could be a JSON array or
// object, so a decoder can retry them individually when the whole buffer is
// not valid JSON. signal-cli prints one JSON document per line, so a line is
// the right unit.
func jsonCandidateLines(raw []byte) [][]byte {
	var out [][]byte
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] != '[' && line[0] != '{' {
			continue
		}
		out = append(out, append([]byte(nil), line...))
	}
	return out
}

func updateStoredReactions(existingJSON, actorID, emoji string) (string, bool, error) {
	reactions, err := parseStoredReactions(existingJSON)
	if err != nil {
		return "", false, err
	}

	actorID = strings.TrimSpace(actorID)
	emoji = strings.TrimSpace(emoji)
	changed := false

	if actorID != "" {
		for i := range reactions {
			if idx := reactionActorIndex(reactions[i].Actors, actorID); idx >= 0 {
				reactions[i].Actors = append(reactions[i].Actors[:idx], reactions[i].Actors[idx+1:]...)
				if reactions[i].Count > 0 {
					reactions[i].Count--
				}
				changed = true
			}
		}
	}

	if emoji != "" {
		found := false
		for i := range reactions {
			if strings.TrimSpace(reactions[i].Emoji) != emoji {
				continue
			}
			found = true
			if actorID != "" && reactionActorIndex(reactions[i].Actors, actorID) < 0 {
				reactions[i].Actors = append(reactions[i].Actors, actorID)
			}
			reactions[i].Emoji = emoji
			reactions[i].Count++
			changed = true
			break
		}
		if !found {
			entry := storedReaction{
				Emoji: emoji,
				Count: 1,
			}
			if actorID != "" {
				entry.Actors = []string{actorID}
			}
			reactions = append(reactions, entry)
			changed = true
		}
	}

	compacted := make([]storedReaction, 0, len(reactions))
	for _, reaction := range reactions {
		reaction.Emoji = strings.TrimSpace(reaction.Emoji)
		if reaction.Emoji == "" || reaction.Count <= 0 {
			continue
		}
		compacted = append(compacted, reaction)
	}
	reactions = compacted

	sort.Slice(reactions, func(i, j int) bool {
		return reactions[i].Emoji < reactions[j].Emoji
	})

	if !changed {
		return existingJSON, false, nil
	}
	if len(reactions) == 0 {
		return "", true, nil
	}

	data, err := json.Marshal(reactions)
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

func parseStoredReactions(value string) ([]storedReaction, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	var reactions []storedReaction
	if err := json.Unmarshal([]byte(value), &reactions); err != nil {
		return nil, err
	}
	return reactions, nil
}

func reactionActorIndex(actors []string, actorID string) int {
	actorID = strings.TrimSpace(actorID)
	for i, actor := range actors {
		if strings.EqualFold(strings.TrimSpace(actor), actorID) {
			return i
		}
	}
	return -1
}

func parseSignalGroups(raw []byte) map[string]string {
	groups := map[string]string{}
	if trimmed := bytes.TrimSpace(raw); bytes.HasPrefix(trimmed, []byte("[")) {
		var items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if json.Unmarshal(trimmed, &items) == nil {
			for _, item := range items {
				if id, name := strings.TrimSpace(item.ID), strings.TrimSpace(item.Name); id != "" && name != "" {
					groups[id] = name
				}
			}
			return groups
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "Id: ") {
			continue
		}
		rest := strings.TrimPrefix(line, "Id: ")
		nameIndex := strings.Index(rest, " Name: ")
		if nameIndex == -1 {
			continue
		}
		groupID := strings.TrimSpace(rest[:nameIndex])
		namePart := rest[nameIndex+len(" Name: "):]
		activeIndex := strings.Index(namePart, "  Active: ")
		if activeIndex != -1 {
			namePart = namePart[:activeIndex]
		}
		name := strings.TrimSpace(namePart)
		if groupID == "" || name == "" {
			continue
		}
		groups[groupID] = name
	}
	return groups
}

func parseSignalContacts(raw []byte) map[string]string {
	contacts := map[string]string{}
	if trimmed := bytes.TrimSpace(raw); bytes.HasPrefix(trimmed, []byte("[")) {
		var items []struct {
			Number string `json:"number"`
			UUID   string `json:"uuid"`
		}
		if json.Unmarshal(trimmed, &items) == nil {
			for _, item := range items {
				if aci, number := normalizeSignalAddress(item.UUID), normalizeSignalAddress(item.Number); aci != "" && number != "" {
					contacts[aci] = number
				}
			}
			return contacts
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "Number: ") {
			continue
		}
		rest := strings.TrimPrefix(line, "Number: ")
		aciIndex := strings.Index(rest, " ACI: ")
		if aciIndex == -1 {
			continue
		}
		number := normalizeSignalAddress(strings.TrimSpace(rest[:aciIndex]))
		remainder := rest[aciIndex+len(" ACI: "):]
		nameIndex := strings.Index(remainder, " Name: ")
		if nameIndex == -1 {
			continue
		}
		aci := normalizeSignalAddress(strings.TrimSpace(remainder[:nameIndex]))
		if aci == "" || number == "" {
			continue
		}
		contacts[aci] = number
	}
	return contacts
}

func (b *Bridge) resolveOutboundConversationTarget(conversationID string) (target string, isGroup bool, err error) {
	target, isGroup, err = parseConversationTarget(conversationID)
	if err != nil || isGroup || !strings.HasPrefix(target, "+") || b == nil {
		return target, isGroup, err
	}
	ambiguous, ambErr := b.isAmbiguousPhoneNumberStrict(target)
	if ambErr != nil {
		return "", false, fmt.Errorf("check Signal recipient ambiguity for %s: %w", target, ambErr)
	}
	if !ambiguous {
		return target, false, nil
	}
	if b.store != nil {
		aci, ok, aciErr := b.store.ExclusiveSignalAuthorACIInConversation(conversationID)
		if aciErr != nil {
			return "", false, fmt.Errorf("resolve ambiguous Signal recipient %s: %w", target, aciErr)
		}
		if ok && aci != "" {
			return aci, false, nil
		}
	}
	return "", false, fmt.Errorf("ambiguous Signal phone recipient %s maps to multiple accounts; cannot route safely", target)
}

func (b *Bridge) resolveDirectConversationAtCapture(env *signalEnvelope, resolvedSource, resolvedDestination string) string {
	if b == nil || env == nil {
		return ""
	}
	hasGroup := (env.DataMessage != nil && env.DataMessage.GroupInfo != nil && strings.TrimSpace(env.DataMessage.GroupInfo.GroupID) != "") ||
		(env.EditMessage != nil && signalEditGroupInfo(env.EditMessage) != nil && strings.TrimSpace(signalEditGroupInfo(env.EditMessage).GroupID) != "") ||
		(env.SyncMessage != nil && env.SyncMessage.SentMessage != nil && signalSentGroupInfo(env.SyncMessage.SentMessage) != nil && strings.TrimSpace(signalSentGroupInfo(env.SyncMessage.SentMessage).GroupID) != "") ||
		(env.TypingMessage != nil && ((env.TypingMessage.GroupInfo != nil && strings.TrimSpace(env.TypingMessage.GroupInfo.GroupID) != "") || strings.TrimSpace(env.TypingMessage.GroupID) != ""))
	if hasGroup {
		return ""
	}
	var resolvedAddr, rawPhone, explicitACI string
	if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil {
		sent := env.SyncMessage.SentMessage
		resolvedAddr = firstNonEmpty(strings.TrimSpace(resolvedDestination), signalSentTarget(sent))
		rawPhone = firstNonEmpty(strings.TrimSpace(sent.DestinationNumber), strings.TrimSpace(sent.DestinationE164))
		explicitACI = normalizeSignalAddress(firstNonEmpty(strings.TrimSpace(sent.DestinationServiceID), strings.TrimSpace(sent.DestinationUUID)))
	} else {
		resolvedAddr = firstNonEmpty(strings.TrimSpace(resolvedSource), signalEnvelopeSource(env))
		rawPhone = strings.TrimSpace(env.SourceNumber)
		explicitACI = normalizeSignalAddress(firstNonEmpty(strings.TrimSpace(env.SourceServiceID), strings.TrimSpace(env.SourceUUID)))
	}
	if strings.HasPrefix(explicitACI, "+") {
		explicitACI = ""
	}
	selected := b.directConversationIDForPeer(resolvedAddr, rawPhone, explicitACI, "")
	defaultConv := signalConversationID(resolvedAddr, "")
	if selected != "" && selected != defaultConv {
		return selected
	}
	return ""
}

func (b *Bridge) directConversationIDForPeer(resolvedAddr, rawPhone, explicitACI, groupID string) string {
	if groupID = strings.TrimSpace(groupID); groupID != "" {
		return "signal-group:" + groupID
	}
	normPhone := normalizeSignalAddress(rawPhone)
	explicitACI = normalizeSignalAddress(explicitACI)
	if b != nil && b.store != nil && strings.HasPrefix(normPhone, "+") &&
		explicitACI != "" && !strings.HasPrefix(explicitACI, "+") &&
		b.isAmbiguousPhoneNumber(normPhone) {
		phoneConv := "signal:" + normPhone
		if exclusive, err := b.store.HasExclusiveSignalAuthorACIInConversation(phoneConv, explicitACI); err == nil && exclusive {
			return phoneConv
		}
	}
	return signalConversationID(resolvedAddr, "")
}

func parseConversationTarget(conversationID string) (target string, isGroup bool, err error) {
	conversationID = strings.TrimSpace(conversationID)
	switch {
	case strings.HasPrefix(conversationID, "signal-group:"):
		target = strings.TrimSpace(strings.TrimPrefix(conversationID, "signal-group:"))
		isGroup = true
	case strings.HasPrefix(conversationID, "signal:"):
		target = normalizeSignalAddress(strings.TrimPrefix(conversationID, "signal:"))
	default:
		err = fmt.Errorf("invalid Signal conversation id %q", conversationID)
	}
	if strings.TrimSpace(target) == "" && err == nil {
		err = fmt.Errorf("missing Signal conversation target")
	}
	return
}

// ParseConversationTarget exposes the retained Signal conversation parser to
// lifecycle adapters that must turn a Wave-4 media remote_ref into the exact
// getAttachment recipient/group arguments. Keep parsing centralized here so
// send and download paths cannot drift on signal:/signal-group: semantics.
func ParseConversationTarget(conversationID string) (target string, isGroup bool, err error) {
	return parseConversationTarget(conversationID)
}

func signalConversationID(address, groupID string) string {
	if groupID = strings.TrimSpace(groupID); groupID != "" {
		return "signal-group:" + groupID
	}
	return "signal:" + normalizeSignalAddress(address)
}

// SignalConversationID exposes the retained conversation-id mapping as a pure
// helper for the durable decoder.
func SignalConversationID(address, groupID string) string {
	return signalConversationID(address, groupID)
}

func normalizeSignalAddress(value string) string {
	return strings.TrimSpace(value)
}

func isSignalAccountAddress(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) < 3 || value[0] != '+' {
		return false
	}
	for _, r := range value[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// signalIncomingSourceID computes a stable SHA-1 message id from a Signal
// envelope. The body is deliberately NOT part of the hash: Signal identifies
// a message by (sender, sent-timestamp) and an edit arrives as an update to
// that same logical message. Hashing in the body would produce a different
// id for each edit and manifest as duplicate rows in the thread. The body
// argument remains for call-site symmetry but is unused — retained so all
// call sites still pass it as a reminder that body changes must not shift
// the identity.
func signalIncomingSourceID(conversationID, sender string, timestamp int64, body string) string {
	_ = body
	sum := sha1.Sum([]byte(strings.Join([]string{
		strings.TrimSpace(conversationID),
		strings.TrimSpace(sender),
		strconv.FormatInt(timestamp, 10),
	}, "\x1f")))
	return hex.EncodeToString(sum[:])
}

func localOutgoingMessageID(conversationID string, timestamp int64, body string) string {
	return "signal:local:" + signalIncomingSourceID(conversationID, "me", timestamp, body)
}

func signalMissingEditSourceID(conversationID, sender string, timestamp int64) string {
	sum := sha1.Sum([]byte(strings.Join([]string{
		"missing-edit",
		strings.TrimSpace(conversationID),
		strings.TrimSpace(sender),
		strconv.FormatInt(timestamp, 10),
	}, "\x1f")))
	return signalMissingEditSourcePrefix + hex.EncodeToString(sum[:])
}

func isLowerHexSHA1(s string) bool {
	if len(s) != sha1.Size*2 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func (b *Bridge) snapshotAccount() string {
	if b == nil {
		return ""
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return strings.TrimSpace(b.account)
}

// signalFallbackTimestamp parses a "<ts>:<40-lowercase-hex>" collision-fallback
// source ID without stripping any "signal:" prefix.
func signalFallbackTimestamp(raw string) (int64, string, bool) {
	trimmed := strings.TrimSpace(raw)
	rawTS, suffix, hasSep := strings.Cut(trimmed, ":")
	if !hasSep || !isLowerHexSHA1(suffix) {
		return 0, "", false
	}
	ts, ok := signalTimestampID(rawTS)
	if !ok {
		return 0, "", false
	}
	return ts, suffix, true
}

// hasUnresolvedExactEditCandidate reports whether exact-timestamp, edit-time,
// or composite-fallback candidates exist whose ownership relative to
// targetAuthor is unresolved or conflicting, so edit dispatch must fail closed
// instead of speculatively editing a nearby message.
func hasUnresolvedExactEditCandidate(authCandidates, exactCandidates, editedCandidates, compositeCandidates []*db.Message, targetAuthor string, isSelfAuthor bool) bool {
	normTarget := normalizeSignalAddress(targetAuthor)
	targetIsPhone := strings.HasPrefix(normTarget, "+")
	for _, m := range authCandidates {
		if m != nil && m.IsFromMe == isSelfAuthor {
			return true
		}
	}
	checkUnresolved := func(cands []*db.Message) bool {
		for _, m := range cands {
			if m == nil {
				continue
			}
			// Any unmatched outgoing candidate at exact targetTimestamp (even a
			// senderless Desktop signal:local: row, since verified senderless
			// numeric outbox rows already returned above) must stop speculative
			// nearby editing of an unrelated send.
			if m.IsFromMe && isSelfAuthor {
				return true
			}
			sender := normalizeSignalAddress(m.SenderNumber)
			if sender == "" {
				continue
			}
			if normTarget != "" && strings.HasPrefix(sender, "+") != targetIsPhone {
				return true
			}
		}
		return false
	}
	return checkUnresolved(exactCandidates) || checkUnresolved(editedCandidates) || checkUnresolved(compositeCandidates)
}

type signalAliasSnapshot struct {
	edges           map[string]map[string]string
	ambiguousPhones map[string]bool
}

// newSignalAliasSnapshot builds one immutable in-memory snapshot of verified
// Signal aliases and ambiguous phone numbers so candidate loops resolve
// addresses in O(1) without rescanning SQLite alias tables per candidate.
func (b *Bridge) newSignalAliasSnapshot() *signalAliasSnapshot {
	snap := &signalAliasSnapshot{
		edges:           map[string]map[string]string{},
		ambiguousPhones: map[string]bool{},
	}
	if b == nil {
		return snap
	}
	phoneACIs := map[string]map[string]struct{}{}
	recordPhoneACI := func(phone, aci string) {
		normPhone := normalizeSignalAddress(phone)
		normACI := strings.ToLower(normalizeSignalAddress(aci))
		if normPhone == "" || !strings.HasPrefix(normPhone, "+") || normACI == "" || strings.HasPrefix(normACI, "+") {
			return
		}
		pKey := strings.ToLower(normPhone)
		if phoneACIs[pKey] == nil {
			phoneACIs[pKey] = map[string]struct{}{}
		}
		phoneACIs[pKey][normACI] = struct{}{}
	}
	addEdge := func(a, c string) {
		aNorm, cNorm := normalizeSignalAddress(a), normalizeSignalAddress(c)
		if aNorm == "" || cNorm == "" || addressesMatch(aNorm, cNorm) {
			return
		}
		aKey, cKey := strings.ToLower(aNorm), strings.ToLower(cNorm)
		if snap.edges[aKey] == nil {
			snap.edges[aKey] = map[string]string{}
		}
		snap.edges[aKey][cKey] = cNorm
		if snap.edges[cKey] == nil {
			snap.edges[cKey] = map[string]string{}
		}
		snap.edges[cKey][aKey] = aNorm
		if strings.HasPrefix(aNorm, "+") {
			recordPhoneACI(aNorm, cNorm)
		} else if strings.HasPrefix(cNorm, "+") {
			recordPhoneACI(cNorm, aNorm)
		}
	}
	b.mu.RLock()
	for aci, phone := range b.contactByACI {
		addEdge(aci, phone)
	}
	for phoneKey, acis := range b.observedPhoneACIs {
		for aci := range acis {
			recordPhoneACI(phoneKey, aci)
		}
	}
	b.mu.RUnlock()
	if b.store != nil {
		if pairs, err := b.store.SignalAccountAliasPairs(); err == nil {
			for _, p := range pairs {
				addEdge(p[0], p[1])
			}
		}
		if obsPairs, err := b.store.SignalObservedPhoneACIPairs(); err == nil {
			for _, p := range obsPairs {
				recordPhoneACI(p[0], p[1])
			}
		}
	}
	for pKey, acis := range phoneACIs {
		if len(acis) > 1 {
			snap.ambiguousPhones[pKey] = true
		}
	}
	return snap
}

func (s *signalAliasSnapshot) aliases(account string) []string {
	normAccount := normalizeSignalAddress(account)
	if normAccount == "" {
		return nil
	}
	aliases := []string{normAccount}
	if s == nil {
		return aliases
	}
	key := strings.ToLower(normAccount)
	if peers := s.edges[key]; len(peers) == 1 {
		var peerKey, peerVal string
		for k, v := range peers {
			peerKey, peerVal = k, v
		}
		if len(s.edges[peerKey]) == 1 {
			phoneToCheck := ""
			if strings.HasPrefix(normAccount, "+") {
				phoneToCheck = normAccount
			} else if strings.HasPrefix(peerVal, "+") {
				phoneToCheck = peerVal
			}
			if phoneToCheck == "" || !s.ambiguousPhones[strings.ToLower(phoneToCheck)] {
				if !strings.EqualFold(peerVal, normAccount) {
					aliases = append(aliases, peerVal)
				}
			}
		}
	}
	return aliases
}

func (s *signalAliasSnapshot) resolve(addr string) string {
	norm := normalizeSignalAddress(addr)
	if norm == "" {
		return ""
	}
	aliases := s.aliases(norm)
	for _, a := range aliases {
		if strings.HasPrefix(a, "+") {
			return a
		}
	}
	if len(aliases) > 1 {
		best := aliases[0]
		for _, a := range aliases[1:] {
			if strings.ToLower(a) < strings.ToLower(best) {
				best = a
			}
		}
		return best
	}
	return norm
}

func (s *signalAliasSnapshot) ownsAddress(addr, account string) bool {
	addr = strings.TrimSpace(addr)
	account = strings.TrimSpace(account)
	if addr == "" || account == "" {
		return false
	}
	resolved := s.resolve(addr)
	for _, alias := range s.aliases(account) {
		if addressesMatch(addr, alias) || (resolved != "" && addressesMatch(resolved, alias)) {
			return true
		}
	}
	return false
}

func (s *signalAliasSnapshot) messageOwnedByAccount(m *db.Message, account string) bool {
	if m == nil {
		return false
	}
	sender := strings.TrimSpace(m.SenderNumber)
	account = strings.TrimSpace(account)
	if sender == "" || account == "" {
		return true
	}
	resolvedSender := s.resolve(sender)
	resolvedAccount := s.resolve(account)
	return addressesMatch(resolvedSender, resolvedAccount)
}

// accountAliases returns account along with any unambiguous verified ACI/phone
// aliases known to the bridge (from the contact cache or persisted
// signal_account_aliases) in deterministic order.
func (b *Bridge) accountAliases(account string) []string {
	return b.newSignalAliasSnapshot().aliases(account)
}

// resolveContactOrPersistedAddressAtCapture resolves addr using the contact
// cache or unambiguous 1:1 persisted signal_account_aliases without issuing
// synchronous contact RPCs.
func (b *Bridge) resolveContactOrPersistedAddressAtCapture(addr string) string {
	norm := normalizeSignalAddress(addr)
	if norm == "" {
		return ""
	}
	aliases := b.accountAliases(norm)
	for _, a := range aliases {
		if strings.HasPrefix(a, "+") {
			return a
		}
	}
	if len(aliases) > 1 {
		best := aliases[0]
		for _, a := range aliases[1:] {
			if strings.ToLower(a) < strings.ToLower(best) {
				best = a
			}
		}
		return best
	}
	return norm
}

// signalEditableTimestampForAliases validates a numeric timestamp or verifies
// that a "<ts>:<40-lowercase-hex>" collision-fallback source ID belongs to
// (conversationID, alias, ts) for one of the verified account aliases (checking
// original, lowercase, and uppercase ACI spellings). It does not strip
// "signal:" prefixes.
func signalEditableTimestampForAliases(conversationID string, aliases []string, raw string) (int64, bool) {
	if ts, ok := signalTimestampID(raw); ok {
		return ts, true
	}
	ts, suffix, ok := signalFallbackTimestamp(raw)
	if !ok || strings.TrimSpace(conversationID) == "" {
		return 0, false
	}
	for _, alias := range aliases {
		norm := normalizeSignalAddress(alias)
		if norm == "" {
			continue
		}
		if v2keys.SignalCompositeHashMatchesSeed(conversationID, norm, ts, suffix) {
			return ts, true
		}
	}
	return 0, false
}

// signalEditableTimestampForAccount validates a numeric timestamp or verifies
// that a "<ts>:<40-lowercase-hex>" collision-fallback source ID belongs to
// (conversationID, account, ts). It does not strip "signal:" prefixes.
func signalEditableTimestampForAccount(conversationID, account, raw string) (int64, bool) {
	return signalEditableTimestampForAliases(conversationID, []string{account}, raw)
}

func (b *Bridge) signalEditableTimestampForAccount(conversationID, account, raw string) (int64, bool) {
	return signalEditableTimestampForAliases(conversationID, b.accountAliases(account), raw)
}

func (b *Bridge) signalMessageOwnedByAccount(m *db.Message, account string) bool {
	if m == nil {
		return false
	}
	sender := strings.TrimSpace(m.SenderNumber)
	account = strings.TrimSpace(account)
	if sender == "" || account == "" {
		return true
	}
	if addressesMatch(sender, account) {
		return true
	}
	// Warm the contact cache when needed, then enforce unified bidirectional
	// 1:1 alias uniqueness across cached and persisted mappings so conflicting
	// aliases never authorize cross-account edits.
	_ = b.resolveContactAddress(sender)
	_ = b.resolveContactAddress(account)
	return b.ownsAddressForAccount(sender, account)
}

// OwnsAccountAddress reports whether addr matches the connected Signal account
// or any of its cached/persisted unambiguous aliases (e.g. ACI <-> E.164).
func (b *Bridge) OwnsAccountAddress(addr string) bool {
	if b == nil {
		return false
	}
	account := strings.TrimSpace(b.Status().Account)
	return b.ownsAddressForAccount(addr, account)
}

func (b *Bridge) ownsAddressForAccount(addr, account string) bool {
	if b == nil {
		return false
	}
	addr = strings.TrimSpace(addr)
	account = strings.TrimSpace(account)
	if addr == "" || account == "" {
		return false
	}
	resolved := b.resolveContactOrPersistedAddressAtCapture(addr)
	for _, alias := range b.accountAliases(account) {
		if addressesMatch(addr, alias) || (resolved != "" && addressesMatch(resolved, alias)) {
			return true
		}
	}
	return false
}

// signalMessageOwnedByAccountAtCapture checks account ownership using only
// cached contact aliases and persisted 1:1 aliases (never issuing synchronous
// listContacts RPCs during receive-batch candidate iteration).
func (b *Bridge) signalMessageOwnedByAccountAtCapture(m *db.Message, account string) bool {
	if m == nil {
		return false
	}
	sender := strings.TrimSpace(m.SenderNumber)
	account = strings.TrimSpace(account)
	if sender == "" || account == "" {
		return true
	}
	resolvedSender := b.resolveContactOrPersistedAddressAtCapture(sender)
	resolvedAccount := b.resolveContactOrPersistedAddressAtCapture(account)
	return addressesMatch(resolvedSender, resolvedAccount)
}

func (b *Bridge) matchLocalOutgoingMessage(conversationID, body string, timestamp int64) *db.Message {
	if b == nil {
		return nil
	}
	msg, _ := b.matchLocalOutgoingMessageForAccount(conversationID, body, b.account, timestamp)
	return msg
}

// findUniqueOwnedSignalFallback searches all stored composite fallbacks
// ("signal:<timestamp>:<40-hex>") for (conversationID, timestamp) in SQLite
// without truncation or contact RPCs, returning (row, 1) when uniquely owned
// by non-empty account, (nil, 0) when none match, or (nil, 2) when ambiguous.
func (b *Bridge) findUniqueOwnedSignalFallback(conversationID, account string, timestamp int64) (*db.Message, int) {
	return b.findUniqueOwnedSignalFallbackWithSnap(conversationID, account, timestamp, b.newSignalAliasSnapshot())
}

func (b *Bridge) findUniqueOwnedSignalFallbackWithSnap(conversationID, account string, timestamp int64, snap *signalAliasSnapshot) (*db.Message, int) {
	if b == nil || b.store == nil || timestamp <= 0 {
		return nil, 0
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, 0
	}
	if snap == nil {
		snap = b.newSignalAliasSnapshot()
	}
	candidates, err := b.store.GetSignalCompositeFallbacksBySentTimestamp(conversationID, timestamp)
	if err != nil {
		return nil, 0
	}
	accountAliases := snap.aliases(account)
	tsStr := strconv.FormatInt(timestamp, 10)
	var ownedFallback *db.Message
	for _, candidate := range candidates {
		if candidate == nil || !candidate.IsFromMe || candidate.SourcePlatform != "signal" {
			continue
		}
		fbTS, suffix, ok := signalFallbackTimestamp(candidate.SourceID)
		if !ok || fbTS != timestamp || candidate.MessageID != "signal:"+tsStr+":"+suffix {
			continue
		}
		if strings.TrimSpace(candidate.SenderNumber) == "" {
			// Accept senderless composite fallbacks only when their suffix
			// cryptographically matches an account alias (checking case variants).
			hashMatches := false
			for _, alias := range accountAliases {
				if v2keys.SignalCompositeHashMatchesSeed(conversationID, alias, timestamp, suffix) {
					hashMatches = true
					break
				}
			}
			if !hashMatches {
				continue
			}
		} else if !snap.messageOwnedByAccount(candidate, account) {
			continue
		}
		if ownedFallback != nil {
			return nil, 2
		}
		ownedFallback = candidate
	}
	if ownedFallback == nil {
		return nil, 0
	}
	return ownedFallback, 1
}

func (b *Bridge) matchLocalOutgoingMessageForAccount(conversationID, body, account string, timestamp int64) (*db.Message, bool) {
	if b == nil || b.store == nil {
		return nil, false
	}
	// Exact identity first: web-sent media rows persist the transport timestamp
	// as their MessageID ("signal:<ts>"), and a SentMessage sync transcript
	// carries that same sender timestamp — a deterministic match, stronger than
	// the body+drift heuristic below and immune to caption/placeholder drift.
	// Without this, every web-sent media message duplicates on history sync.
	// It's looked up directly, so a transcript replayed after newer messages
	// still finds its message and the photo kept for it.
	timestampID := "signal:" + strconv.FormatInt(timestamp, 10)
	numericConflict := false
	if exact, err := b.store.GetMessageByID(timestampID); err == nil && exact != nil {
		if exact.ConversationID == conversationID && exact.IsFromMe && exact.SourcePlatform == "signal" &&
			b.signalMessageOwnedByAccountAtCapture(exact, account) {
			return exact, true
		}
		numericConflict = true
	}
	if timestamp > 0 {
		tsStr := strconv.FormatInt(timestamp, 10)
		for _, alias := range b.accountAliases(account) {
			fallbackID := "signal:" + tsStr + ":" + signalIncomingSourceID(conversationID, alias, timestamp, "")
			if exact, err := b.store.GetMessageByID(fallbackID); err == nil && exact != nil &&
				exact.ConversationID == conversationID && exact.IsFromMe && exact.SourcePlatform == "signal" &&
				b.signalMessageOwnedByAccountAtCapture(exact, account) {
				return exact, true
			}
		}
		// Even when the bridge's ACI alias cache is incomplete, an existing
		// ACI-hashed composite fallback whose SenderNumber was normalized to
		// account's E.164 still lives at (conversationID, timestamp) with a
		// positive, matching SenderNumber. Match it cleanly without issuing
		// any contact refresh RPC.
		if ownedFallback, fbCount := b.findUniqueOwnedSignalFallback(conversationID, account, timestamp); fbCount == 1 && ownedFallback != nil {
			return ownedFallback, true
		}
	}
	// Check exact deterministic Desktop local row ("signal:local:<hash>") before
	// falling through to the 15-second body+drift heuristic so exact owned local
	// rows with matching content are matched deterministically (preserving valid
	// replayed quotes without overwriting edited Desktop imports). When the
	// numeric slot had a cross-account/chat conflict, require a positive stored
	// SenderNumber so senderless local rows are never overwritten.
	trimmedBody := strings.TrimSpace(body)
	if timestamp > 0 {
		localID := localOutgoingMessageID(conversationID, timestamp, "")
		if exact, err := b.store.GetMessageByID(localID); err == nil && exact != nil &&
			exact.ConversationID == conversationID && exact.IsFromMe && exact.SourcePlatform == "signal" &&
			!strings.HasPrefix(strings.TrimSpace(exact.SourceID), "received:") &&
			(!numericConflict || strings.TrimSpace(exact.SenderNumber) != "") &&
			b.signalMessageOwnedByAccountAtCapture(exact, account) {
			exactBody := strings.TrimSpace(exact.Body)
			desktopEdited, _ := b.store.IsSignalDesktopEdited(exact.MessageID)
			if desktopEdited ||
				(trimmedBody != "" && exactBody == trimmedBody) ||
				(numericConflict && (trimmedBody == "" || exactBody == "")) {
				return exact, true
			}
		}
	}
	if numericConflict {
		return nil, false
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, false
	}
	msgs, err := b.store.GetMessagesByConversation(conversationID, 25)
	if err != nil {
		return nil, false
	}
	var nearestDriftMS int64 = -1
	bodyMismatchSample := ""
	for _, msg := range msgs {
		if msg == nil || !msg.IsFromMe || msg.SourcePlatform != "signal" {
			continue
		}
		if !strings.HasPrefix(msg.MessageID, "signal:local:") {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(msg.SourceID), "received:") {
			continue
		}
		if !b.signalMessageOwnedByAccountAtCapture(msg, account) {
			continue
		}
		trimmed := strings.TrimSpace(msg.Body)
		drift := absInt64(msg.TimestampMS - timestamp)
		if trimmed != body {
			if bodyMismatchSample == "" && drift <= int64(30*time.Second/time.Millisecond) {
				bodyMismatchSample = trimmed
			}
			continue
		}
		if drift > int64(15*time.Second/time.Millisecond) {
			if nearestDriftMS < 0 || drift < nearestDriftMS {
				nearestDriftMS = drift
			}
			continue
		}
		return msg, false
	}
	if nearestDriftMS > 0 || bodyMismatchSample != "" {
		b.logger.Warn().
			Str("conversation", conversationID).
			Int64("incoming_ts_ms", timestamp).
			Int64("nearest_drift_ms", nearestDriftMS).
			Str("body_preview", truncateForLog(body, 80)).
			Str("local_body_preview", truncateForLog(bodyMismatchSample, 80)).
			Msg("Signal outgoing dedup missed — may produce duplicate media/text row")
	}
	return nil, false
}

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// signalQuoteReplyID returns the ID of the message that a reply quotes, or ""
// if it isn't stored. It doesn't guess the ID the message would have: a link to
// a missing message stops the reply from being edited.
func (b *Bridge) signalQuoteReplyID(conversationID string, quote *signalQuotedMessage, account string) string {
	id, _ := b.signalQuoteReplyTarget(conversationID, quote, account)
	return id
}

func (b *Bridge) signalQuoteReplyTarget(conversationID string, quote *signalQuotedMessage, account string) (string, *db.SignalReplyTargetAuth) {
	if quote == nil || quote.SentAtMS == 0 {
		return "", nil
	}
	// The author's messages can be stored under a number or an account ID.
	// When both a phone number and an explicit ACI are present and the phone
	// maps ambiguously to multiple ACIs, preserve only the explicit ACI so the
	// quote never selects another contact's message stored under that phone.
	explicitACI := normalizeSignalAddress(quote.AuthorUUID)
	if explicitACI == "" {
		if candidate := normalizeSignalAddress(quote.Author); candidate != "" && !strings.HasPrefix(candidate, "+") {
			explicitACI = candidate
		}
	}
	quotePhone := normalizeSignalAddress(quote.AuthorNumber)
	if quotePhone == "" {
		if candidate := normalizeSignalAddress(quote.Author); strings.HasPrefix(candidate, "+") {
			quotePhone = candidate
		}
	}
	var rawAuthors []string
	if explicitACI != "" && quotePhone != "" && b.isAmbiguousPhoneNumber(quotePhone) {
		rawAuthors = []string{explicitACI}
	} else {
		known := b.resolveContactOrPersistedAddressAtCapture(firstNonEmpty(quote.AuthorUUID, quote.Author))
		rawAuthors = []string{quote.AuthorNumber, quote.AuthorUUID, quote.Author, known}
	}
	var authors, ids []string
	mine := false
	for _, author := range rawAuthors {
		if author = normalizeSignalAddress(author); author == "" {
			continue
		}
		authors = append(authors, author)
		ids = append(ids, "signal:"+signalIncomingSourceID(conversationID, author, quote.SentAtMS, ""))
		mine = mine || addressesMatch(author, account) || b.ownsAddressForAccount(author, account)
	}
	tsStr := strconv.FormatInt(quote.SentAtMS, 10)
	addCompositeSpellings := func(seed string, seenSeed map[string]bool) {
		seed = strings.TrimSpace(seed)
		if seed == "" {
			return
		}
		variants := []string{seed}
		if lower := strings.ToLower(seed); lower != seed {
			variants = append(variants, lower)
		}
		if upper := strings.ToUpper(seed); upper != seed {
			variants = append(variants, upper)
		}
		for _, v := range variants {
			if seenSeed[v] {
				continue
			}
			seenSeed[v] = true
			ids = append(ids, "signal:"+tsStr+":"+signalIncomingSourceID(conversationID, v, quote.SentAtMS, ""))
		}
	}
	if mine {
		// Prefer verified account-specific numeric and composite fallback IDs
		// before falling back to senderless local:<hash> aliases.
		ids = append(ids, "signal:"+tsStr)
		candidates := append(append([]string{}, authors...), b.accountAliases(account)...)
		seenFB := map[string]bool{}
		seenAuthor := map[string]bool{}
		for _, author := range candidates {
			author = normalizeSignalAddress(author)
			if author == "" {
				continue
			}
			if !seenAuthor[strings.ToLower(author)] {
				seenAuthor[strings.ToLower(author)] = true
				authors = append(authors, author)
			}
			addCompositeSpellings(author, seenFB)
		}
		ownedFallback, fbCount := b.findUniqueOwnedSignalFallback(conversationID, account, quote.SentAtMS)
		if fbCount > 1 {
			return "", nil
		}
		if fbCount == 1 && ownedFallback != nil {
			ids = append(ids, ownedFallback.MessageID)
			if fbSender := normalizeSignalAddress(ownedFallback.SenderNumber); fbSender != "" {
				authors = append(authors, fbSender)
			}
		}
		ids = append(ids, localOutgoingMessageID(conversationID, quote.SentAtMS, ""))
	} else if len(authors) > 0 {
		// A reply may also quote an outgoing message from a previously linked
		// account (stored under signal:<ts>, its author-hashed composite
		// fallback, or signal:local:<hash>). Expand through unambiguous verified
		// phone <-> ACI aliases while keeping mine=false so senderless rows
		// remain restricted to the current account.
		ids = append(ids, "signal:"+tsStr)
		expanded := append([]string{}, authors...)
		for _, a := range authors {
			expanded = append(expanded, b.accountAliases(a)...)
		}
		seenFB := map[string]bool{}
		seenAuthor := map[string]bool{}
		for _, author := range expanded {
			author = normalizeSignalAddress(author)
			if author == "" {
				continue
			}
			if !seenAuthor[strings.ToLower(author)] {
				seenAuthor[strings.ToLower(author)] = true
				authors = append(authors, author)
			}
			addCompositeSpellings(author, seenFB)
		}
		ids = append(ids, localOutgoingMessageID(conversationID, quote.SentAtMS, ""))
	}
	id, err := b.store.SignalQuotedMessageIDWithExplicitACI(conversationID, ids, authors, explicitACI, mine, quote.SentAtMS)
	if err != nil {
		b.logger.Warn().Err(err).Msg("Failed to look up the message a Signal reply quotes")
	}
	if id == "" {
		return "", nil
	}
	return id, &db.SignalReplyTargetAuth{
		Authors:             authors,
		ExplicitAuthorACI:   explicitACI,
		AllowSenderlessSelf: mine,
	}
}

func signalMentionsMe(mentions []signalMention, account string) bool {
	account = normalizeSignalAddress(account)
	if account == "" {
		return false
	}
	for _, mention := range mentions {
		targets := []string{
			mention.Number,
			mention.RecipientNumber,
			mention.Recipient,
		}
		for _, target := range targets {
			if addressesMatch(target, account) {
				return true
			}
		}
	}
	return false
}

func (b *Bridge) observePhoneACI(phone, aci string) {
	if b == nil {
		return
	}
	normPhone := normalizeSignalAddress(phone)
	normACI := strings.ToLower(normalizeSignalAddress(aci))
	if normPhone == "" || !strings.HasPrefix(normPhone, "+") || normACI == "" || strings.HasPrefix(normACI, "+") {
		return
	}
	phoneKey := strings.ToLower(normPhone)
	b.mu.Lock()
	if b.observedPhoneACIs == nil {
		b.observedPhoneACIs = map[string]map[string]struct{}{}
	}
	if b.observedPhoneACIs[phoneKey] == nil {
		b.observedPhoneACIs[phoneKey] = map[string]struct{}{}
	}
	b.observedPhoneACIs[phoneKey][normACI] = struct{}{}
	store := b.store
	b.mu.Unlock()
	if store != nil {
		_ = store.RecordSignalObservedPhoneACI(normPhone, normACI)
	}
}

func (b *Bridge) observeEnvelopeIdentities(env *signalEnvelope) {
	if b == nil || env == nil {
		return
	}
	observeDataMessage := func(dm *signalDataMessage) {
		if dm == nil {
			return
		}
		if q := dm.Quote; q != nil {
			b.observePhoneACI(q.AuthorNumber, q.AuthorUUID)
		}
		if r := dm.Reaction; r != nil {
			b.observePhoneACI(
				firstNonEmpty(r.Target.AuthorNumber, r.TargetAuthorNumber),
				firstNonEmpty(r.Target.AuthorACI, r.Target.AuthorServiceID, r.Target.AuthorUUID, r.TargetAuthorACI, r.TargetAuthorServiceID, r.TargetAuthorUUID),
			)
		}
	}
	b.observePhoneACI(env.SourceNumber, firstNonEmpty(env.SourceServiceID, env.SourceUUID))
	observeDataMessage(env.DataMessage)
	if env.EditMessage != nil {
		observeDataMessage(env.EditMessage.DataMessage)
	}
	if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil {
		sent := env.SyncMessage.SentMessage
		b.observePhoneACI(firstNonEmpty(sent.DestinationNumber, sent.DestinationE164), firstNonEmpty(sent.DestinationServiceID, sent.DestinationUUID))
		if q := sent.Quote; q != nil {
			b.observePhoneACI(q.AuthorNumber, q.AuthorUUID)
		}
		if r := sent.Reaction; r != nil {
			b.observePhoneACI(
				firstNonEmpty(r.Target.AuthorNumber, r.TargetAuthorNumber),
				firstNonEmpty(r.Target.AuthorACI, r.Target.AuthorServiceID, r.Target.AuthorUUID, r.TargetAuthorACI, r.TargetAuthorServiceID, r.TargetAuthorUUID),
			)
		}
		if sent.EditMessage != nil {
			observeDataMessage(sent.EditMessage.DataMessage)
		}
	}
}

func (b *Bridge) isAmbiguousPhoneNumber(phone string) bool {
	ambiguous, _ := b.isAmbiguousPhoneNumberStrict(phone)
	return ambiguous
}

func (b *Bridge) isAmbiguousPhoneNumberStrict(phone string) (bool, error) {
	normPhone := normalizeSignalAddress(phone)
	if b == nil || normPhone == "" || !strings.HasPrefix(normPhone, "+") {
		return false, nil
	}
	acis := map[string]struct{}{}
	b.mu.RLock()
	for aci, mapped := range b.contactByACI {
		if addressesMatch(mapped, normPhone) {
			if normACI := strings.ToLower(normalizeSignalAddress(aci)); normACI != "" && !strings.HasPrefix(normACI, "+") {
				acis[normACI] = struct{}{}
			}
		}
	}
	for aci := range b.observedPhoneACIs[strings.ToLower(normPhone)] {
		acis[aci] = struct{}{}
	}
	b.mu.RUnlock()
	if len(acis) > 1 {
		return true, nil
	}
	if b.store != nil {
		pairs, err := b.store.SignalObservedPhoneACIPairs()
		if err != nil {
			return false, err
		}
		for _, p := range pairs {
			if addressesMatch(p[0], normPhone) && p[1] != "" && !strings.HasPrefix(p[1], "+") {
				acis[strings.ToLower(p[1])] = struct{}{}
			}
		}
		aliasPairs, err := b.store.SignalAccountAliasPairs()
		if err != nil {
			return false, err
		}
		for _, p := range aliasPairs {
			a, c := normalizeSignalAddress(p[0]), normalizeSignalAddress(p[1])
			if addressesMatch(a, normPhone) && c != "" && !strings.HasPrefix(c, "+") {
				acis[strings.ToLower(c)] = struct{}{}
			} else if addressesMatch(c, normPhone) && a != "" && !strings.HasPrefix(a, "+") {
				acis[strings.ToLower(a)] = struct{}{}
			}
		}
	}
	return len(acis) > 1, nil
}

func (b *Bridge) resolveSentTarget(sent *signalSentMessage) string {
	if sent == nil {
		return ""
	}
	phone := normalizeSignalAddress(firstNonEmpty(
		strings.TrimSpace(sent.DestinationNumber),
		strings.TrimSpace(sent.DestinationE164),
	))
	aci := normalizeSignalAddress(firstNonEmpty(
		strings.TrimSpace(sent.DestinationServiceID),
		strings.TrimSpace(sent.DestinationUUID),
	))
	if aci != "" && !strings.HasPrefix(aci, "+") && phone != "" && b.isAmbiguousPhoneNumber(phone) {
		return aci
	}
	return b.resolveUnambiguousContactAddress(signalSentTarget(sent))
}

func (b *Bridge) resolveEnvelopeActorAtCapture(env *signalEnvelope) string {
	if env == nil {
		return ""
	}
	phone := normalizeSignalAddress(env.SourceNumber)
	aci := normalizeSignalAddress(firstNonEmpty(
		strings.TrimSpace(env.SourceServiceID),
		strings.TrimSpace(env.SourceUUID),
	))
	if aci != "" && !strings.HasPrefix(aci, "+") && phone != "" && b.isAmbiguousPhoneNumber(phone) {
		return aci
	}
	return b.resolveContactAddressAtCapture(signalEnvelopeSource(env))
}

func (b *Bridge) resolveSentTargetAtCapture(sent *signalSentMessage) string {
	if sent == nil {
		return ""
	}
	phone := normalizeSignalAddress(firstNonEmpty(
		strings.TrimSpace(sent.DestinationNumber),
		strings.TrimSpace(sent.DestinationE164),
	))
	aci := normalizeSignalAddress(firstNonEmpty(
		strings.TrimSpace(sent.DestinationServiceID),
		strings.TrimSpace(sent.DestinationUUID),
	))
	if aci != "" && !strings.HasPrefix(aci, "+") && phone != "" && b.isAmbiguousPhoneNumber(phone) {
		return aci
	}
	return b.resolveContactAddressAtCapture(signalSentTarget(sent))
}

func (b *Bridge) resolveQuoteAuthorAtCapture(quote *signalQuotedMessage) string {
	if quote == nil {
		return ""
	}
	phone := normalizeSignalAddress(quote.AuthorNumber)
	if phone == "" {
		if cand := normalizeSignalAddress(quote.Author); strings.HasPrefix(cand, "+") {
			phone = cand
		}
	}
	aci := normalizeSignalAddress(quote.AuthorUUID)
	if aci == "" {
		if cand := normalizeSignalAddress(quote.Author); cand != "" && !strings.HasPrefix(cand, "+") {
			aci = cand
		}
	}
	if aci != "" && !strings.HasPrefix(aci, "+") {
		if phone != "" {
			if b.isAmbiguousPhoneNumber(phone) {
				return aci
			}
			return ""
		}
		return b.resolveContactAddressAtCapture(aci)
	}
	return ""
}

func (b *Bridge) resolveReactionTargetAtCapture(reaction *signalReaction) string {
	if reaction == nil {
		return ""
	}
	phone := normalizeSignalAddress(firstNonEmpty(
		reaction.Target.AuthorNumber,
		reaction.TargetAuthorNumber,
	))
	aci := normalizeSignalAddress(firstNonEmpty(
		reaction.Target.AuthorACI,
		reaction.Target.AuthorServiceID,
		reaction.Target.AuthorUUID,
		reaction.TargetAuthorACI,
		reaction.TargetAuthorServiceID,
		reaction.TargetAuthorUUID,
	))
	if aci != "" && !strings.HasPrefix(aci, "+") {
		if phone != "" {
			if b.isAmbiguousPhoneNumber(phone) {
				return aci
			}
			return ""
		}
		return b.resolveContactAddressAtCapture(aci)
	}
	return ""
}

func (b *Bridge) resolveEnvelopeActor(env *signalEnvelope) string {
	if env == nil {
		return ""
	}
	phone := normalizeSignalAddress(env.SourceNumber)
	aci := normalizeSignalAddress(firstNonEmpty(
		strings.TrimSpace(env.SourceServiceID),
		strings.TrimSpace(env.SourceUUID),
	))
	if aci != "" && !strings.HasPrefix(aci, "+") && phone != "" && b.isAmbiguousPhoneNumber(phone) {
		return aci
	}
	return b.resolveUnambiguousContactAddress(signalEnvelopeSource(env))
}

func (b *Bridge) resolveReactionTargetAuthor(reaction *signalReaction, account string) string {
	if reaction == nil {
		return ""
	}
	phone := normalizeSignalAddress(firstNonEmpty(
		reaction.Target.AuthorNumber,
		reaction.TargetAuthorNumber,
	))
	aci := normalizeSignalAddress(firstNonEmpty(
		reaction.Target.AuthorACI,
		reaction.Target.AuthorServiceID,
		reaction.Target.AuthorUUID,
		reaction.TargetAuthorACI,
		reaction.TargetAuthorServiceID,
		reaction.TargetAuthorUUID,
	))
	if aci != "" && !strings.HasPrefix(aci, "+") && phone != "" && b.isAmbiguousPhoneNumber(phone) {
		return aci
	}
	return b.resolveUnambiguousContactAddress(signalReactionTargetAuthor(reaction, account))
}

func signalReactionActorID(env *signalEnvelope) string {
	if env == nil {
		return ""
	}
	return signalEnvelopeSource(env)
}

func signalReactionTargetAuthor(reaction *signalReaction, account string) string {
	if reaction == nil {
		return ""
	}
	return firstNonEmpty(
		reaction.Target.AuthorNumber,
		reaction.Target.AuthorACI,
		reaction.Target.AuthorServiceID,
		reaction.Target.AuthorUUID,
		reaction.Target.Author,
		reaction.TargetAuthorNumber,
		reaction.TargetAuthorACI,
		reaction.TargetAuthorServiceID,
		reaction.TargetAuthorUUID,
		reaction.TargetAuthor,
		account,
	)
}

// ReactionTargetAuthor applies the retained nested/legacy reaction target
// precedence without duplicating it in the durable decoder.
func ReactionTargetAuthor(reaction *Reaction, account string) string {
	return signalReactionTargetAuthor(reaction, account)
}

func signalReactionTargetTimestamp(reaction *signalReaction) int64 {
	if reaction == nil {
		return 0
	}
	if reaction.TargetSentTimestamp != 0 {
		return reaction.TargetSentTimestamp
	}
	return reaction.Target.Timestamp
}

// ReactionTargetTimestamp applies the retained reaction timestamp fallback.
func ReactionTargetTimestamp(reaction *Reaction) int64 {
	return signalReactionTargetTimestamp(reaction)
}

func signalEnvelopeSource(env *signalEnvelope) string {
	if env == nil {
		return ""
	}
	return firstNonEmpty(
		strings.TrimSpace(env.SourceNumber),
		strings.TrimSpace(env.SourceServiceID),
		strings.TrimSpace(env.SourceUUID),
		strings.TrimSpace(env.Source),
	)
}

// EnvelopeSource applies the retained E.164/service-id source precedence.
func EnvelopeSource(env *Envelope) string {
	return signalEnvelopeSource(env)
}

func signalSentTarget(sent *signalSentMessage) string {
	if sent == nil {
		return ""
	}
	return firstNonEmpty(
		strings.TrimSpace(sent.DestinationNumber),
		strings.TrimSpace(sent.DestinationE164),
		strings.TrimSpace(sent.DestinationUUID),
		strings.TrimSpace(sent.DestinationServiceID),
		strings.TrimSpace(sent.Destination),
	)
}

// SentTarget applies the retained destination precedence for sync transcripts.
func SentTarget(sent *SentMessage) string {
	return signalSentTarget(sent)
}

func signalEditGroupInfo(edit *signalEditMessage) *signalGroupInfo {
	if edit == nil || edit.DataMessage == nil {
		return nil
	}
	return edit.DataMessage.GroupInfo
}

func signalSentGroupInfo(sent *signalSentMessage) *signalGroupInfo {
	if sent == nil {
		return nil
	}
	if sent.GroupInfo != nil {
		return sent.GroupInfo
	}
	return signalEditGroupInfo(sent.EditMessage)
}

func signalGroupTitle(info *signalGroupInfo) string {
	if info == nil {
		return ""
	}
	return firstNonEmpty(strings.TrimSpace(info.GroupName), strings.TrimSpace(info.Title))
}

func signalReactionStoreEmoji(emoji, action string) string {
	if strings.EqualFold(strings.TrimSpace(action), "remove") {
		return ""
	}
	return strings.TrimSpace(emoji)
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

const (
	signalUnsupportedMessagePlaceholder = "[Unsupported Signal message]"
	signalMissingEditSourcePrefix       = "missing-edit:"
)

type signalUnsupportedContentFlags struct {
	IsExpirationUpdate bool
	ViewOnce           bool
	HasPayment         bool
	HasPreview         bool
	HasSticker         bool
	HasRemoteDelete    bool
	HasContacts        bool
	HasPollCreate      bool
	HasPollVote        bool
	HasPollTerminate   bool
	HasStoryContext    bool
	HasPinMessage      bool
	HasUnpinMessage    bool
	HasAdminDelete     bool
	HasGroupUpdate     bool
}

func (m *signalDataMessage) displayBody() string {
	if m == nil {
		return signalUnsupportedMessagePlaceholder
	}
	body := strings.TrimSpace(m.Message)
	if body != "" {
		return body
	}
	return signalUnsupportedContentPlaceholder(m.Attachments, signalUnsupportedContentFlags{
		IsExpirationUpdate: m.IsExpirationUpdate,
		ViewOnce:           m.ViewOnce,
		HasPayment:         signalRawMessagePresent(m.Payment),
		HasPreview:         len(m.Previews) > 0,
		HasSticker:         signalRawMessagePresent(m.Sticker),
		HasRemoteDelete:    signalRawMessagePresent(m.RemoteDelete),
		HasContacts:        len(m.Contacts) > 0,
		HasPollCreate:      signalRawMessagePresent(m.PollCreate),
		HasPollVote:        signalRawMessagePresent(m.PollVote),
		HasPollTerminate:   signalRawMessagePresent(m.PollTerminate),
		HasStoryContext:    signalRawMessagePresent(m.StoryContext),
		HasPinMessage:      signalRawMessagePresent(m.PinMessage),
		HasUnpinMessage:    signalRawMessagePresent(m.UnpinMessage),
		HasAdminDelete:     signalRawMessagePresent(m.AdminDelete),
		HasGroupUpdate:     signalIsGroupUpdate(m.GroupInfo),
	})
}

// DisplayBody applies the retained visible-body/placeholder semantics.
func (m *signalDataMessage) DisplayBody() string {
	return m.displayBody()
}

func (m *signalSentMessage) displayBody() string {
	if m == nil {
		return signalUnsupportedMessagePlaceholder
	}
	body := strings.TrimSpace(m.Message)
	if body != "" {
		return body
	}
	return signalUnsupportedContentPlaceholder(m.Attachments, signalUnsupportedContentFlags{
		IsExpirationUpdate: m.IsExpirationUpdate,
		ViewOnce:           m.ViewOnce,
		HasPayment:         signalRawMessagePresent(m.Payment),
		HasPreview:         len(m.Previews) > 0,
		HasSticker:         signalRawMessagePresent(m.Sticker),
		HasRemoteDelete:    signalRawMessagePresent(m.RemoteDelete),
		HasContacts:        len(m.Contacts) > 0,
		HasPollCreate:      signalRawMessagePresent(m.PollCreate),
		HasPollVote:        signalRawMessagePresent(m.PollVote),
		HasPollTerminate:   signalRawMessagePresent(m.PollTerminate),
		HasStoryContext:    signalRawMessagePresent(m.StoryContext),
		HasPinMessage:      signalRawMessagePresent(m.PinMessage),
		HasUnpinMessage:    signalRawMessagePresent(m.UnpinMessage),
		HasAdminDelete:     signalRawMessagePresent(m.AdminDelete),
		HasGroupUpdate:     signalIsGroupUpdate(m.GroupInfo),
	})
}

// DisplayBody applies the retained sent-message body/placeholder semantics.
func (m *signalSentMessage) DisplayBody() string {
	return m.displayBody()
}

func signalUnsupportedContentPlaceholder(attachments []signalAttachment, flags signalUnsupportedContentFlags) string {
	if body := signalAttachmentPlaceholder(attachments); body != "" {
		return body
	}
	switch {
	case flags.HasSticker:
		return "[Sticker]"
	case flags.HasContacts:
		return "[Contact]"
	case flags.HasPayment:
		return "[Payment]"
	case flags.HasPollCreate:
		return "[Poll]"
	case flags.HasPollVote:
		return "[Poll vote]"
	case flags.HasPollTerminate:
		return "[Poll closed]"
	case flags.HasRemoteDelete:
		return "[Deleted message]"
	case flags.HasPinMessage:
		return "[Pinned message]"
	case flags.HasUnpinMessage:
		return "[Unpinned message]"
	case flags.HasAdminDelete:
		return "[Deleted by admin]"
	case flags.HasGroupUpdate:
		return "[Group updated]"
	case flags.HasStoryContext:
		return "[Story reply]"
	case flags.IsExpirationUpdate:
		return "[Disappearing messages updated]"
	case flags.ViewOnce:
		return "[View-once message]"
	case flags.HasPreview:
		return "[Link preview]"
	default:
		return signalUnsupportedMessagePlaceholder
	}
}

func signalRawMessagePresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func signalIsGroupUpdate(info *signalGroupInfo) bool {
	return info != nil && strings.EqualFold(strings.TrimSpace(info.Type), "UPDATE")
}

func signalAttachmentPlaceholder(attachments []signalAttachment) string {
	if len(attachments) == 0 {
		return ""
	}
	mime := strings.ToLower(strings.TrimSpace(attachments[0].ContentType))
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "[Photo]"
	case strings.HasPrefix(mime, "video/"):
		return "[Video]"
	case strings.HasPrefix(mime, "audio/"):
		return "[Audio]"
	default:
		return "[Attachment]"
	}
}

const signalAttachmentPrefix = "signalatt:"
const signalLocalAttachmentPrefix = "signallocal:"

// setSignalAttachment points msg at the first attachment. signal-cli downloads
// an attachment once, while receiving it. If its file is missing, or shorter
// than Signal says, a copy that the stored message already names, other than
// one of signal-cli's own, stays in use while that copy's file is there.
// Without a size from Signal, a file that isn't empty counts, as before.
func (b *Bridge) setSignalAttachment(msg, stored *db.Message, attachments []signalAttachment) {
	if len(attachments) == 0 {
		return
	}
	want := int64(1)
	if size := attachments[0].Size; size != nil && *size > 0 {
		want = *size
	}
	if stored != nil && !strings.HasPrefix(stored.MediaID, signalAttachmentPrefix) &&
		!signalAttachmentHas(b.configDir, attachments[0].ID, want) && signalMediaFileThere(stored.MediaID) {
		msg.MimeType, msg.MediaID = stored.MimeType, stored.MediaID
		return
	}
	msg.MimeType = strings.TrimSpace(attachments[0].ContentType)
	msg.MediaID = encodeSignalAttachmentRef(attachments[0].ID)
}

// signalMediaFileThere says whether a stored reference may still have its
// file. A local file that is missing, empty or not a regular file counts as
// gone, as does no reference. Other references, and a file that can't be
// checked, are kept, as before.
func signalMediaFileThere(mediaID string) bool {
	if strings.TrimSpace(mediaID) == "" {
		return false
	}
	path, err := decodeSignalLocalAttachmentRef(mediaID)
	if err != nil {
		return true
	}
	info, err := os.Stat(path)
	return !os.IsNotExist(err) && (err != nil || (info.Mode().IsRegular() && info.Size() > 0))
}

func encodeSignalAttachmentRef(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	return signalAttachmentPrefix + id
}

func encodeSignalLocalAttachmentRef(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	return signalLocalAttachmentPrefix + base64.RawURLEncoding.EncodeToString([]byte(path))
}

func decodeSignalAttachmentRef(value string) (string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, signalAttachmentPrefix) {
		return "", errors.New("invalid Signal attachment reference")
	}
	id := strings.TrimSpace(strings.TrimPrefix(value, signalAttachmentPrefix))
	if id == "" {
		return "", errors.New("empty Signal attachment reference")
	}
	return id, nil
}

func decodeSignalLocalAttachmentRef(value string) (string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, signalLocalAttachmentPrefix) {
		return "", errors.New("invalid Signal local attachment reference")
	}
	raw := strings.TrimSpace(strings.TrimPrefix(value, signalLocalAttachmentPrefix))
	if raw == "" {
		return "", errors.New("empty Signal local attachment reference")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", fmt.Errorf("decode Signal local attachment reference: %w", err)
	}
	path := strings.TrimSpace(string(decoded))
	if path == "" {
		return "", errors.New("empty Signal local attachment path")
	}
	return path, nil
}

func (b *Bridge) DownloadMedia(msg *db.Message) ([]byte, string, error) {
	if msg == nil {
		return nil, "", errors.New("signal media message is required")
	}
	if localPath, err := decodeSignalLocalAttachmentRef(msg.MediaID); err == nil {
		data, readErr := os.ReadFile(localPath)
		if readErr != nil {
			return nil, "", fmt.Errorf("read local Signal attachment: %w", readErr)
		}
		mimeType := strings.TrimSpace(msg.MimeType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		return data, mimeType, nil
	}
	attachmentID, err := decodeSignalAttachmentRef(msg.MediaID)
	if err != nil {
		return nil, "", err
	}
	account, err := b.usableAccount()
	if err != nil {
		return nil, "", err
	}
	target, isGroup, err := b.resolveOutboundConversationTarget(msg.ConversationID)
	if err != nil {
		return nil, "", err
	}
	data, err := b.downloadSignalAttachment(account, attachmentID, target, isGroup)
	if err != nil {
		return nil, "", err
	}
	return data, msg.MimeType, nil
}

// DownloadMediaRef is the store-free retained entry point used by the M4b
// lifecycle adapter. Signal's transport reports no MIME, so the adapter falls
// back to bridge.MediaRef.MIME after this returns an empty MIME string.
func (b *Bridge) DownloadMediaRef(
	account, kind, attachmentID, path, target string,
	isGroup bool,
) ([]byte, string, error) {
	switch strings.TrimSpace(kind) {
	case "local":
		if strings.TrimSpace(path) == "" {
			return nil, "", errors.New("Signal local attachment path is required")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, "", fmt.Errorf("read local Signal attachment: %w", err)
		}
		return data, "", nil
	case "remote":
		account = strings.TrimSpace(account)
		attachmentID = strings.TrimSpace(attachmentID)
		target = strings.TrimSpace(target)
		if account == "" || attachmentID == "" || target == "" {
			return nil, "", errors.New("Signal remote attachment account, id, and target are required")
		}
		if !isGroup && strings.HasPrefix(target, "+") {
			resolvedTarget, _, err := b.resolveOutboundConversationTarget("signal:" + target)
			if err != nil {
				return nil, "", err
			}
			target = resolvedTarget
		}
		data, err := b.downloadSignalAttachment(account, attachmentID, target, isGroup)
		if err != nil {
			return nil, "", err
		}
		return data, "", nil
	default:
		return nil, "", fmt.Errorf("unsupported Signal attachment kind %q", kind)
	}
}

const maxConcurrentSignalAttachmentDownloads = 4

func (b *Bridge) acquireAttachmentDownloadSlot(timeout time.Duration) (func(), error) {
	b.attachmentSemOnce.Do(func() {
		b.attachmentSem = make(chan struct{}, maxConcurrentSignalAttachmentDownloads)
	})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case b.attachmentSem <- struct{}{}:
		return func() { <-b.attachmentSem }, nil
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}
}

func (b *Bridge) readStoredLocalAttachment(attachmentID string) ([]byte, bool) {
	if b == nil || strings.TrimSpace(b.configDir) == "" {
		return nil, false
	}
	attachmentID = strings.TrimSpace(attachmentID)
	if attachmentID == "" {
		return nil, false
	}
	attachmentsDir := filepath.Join(b.configDir, "attachments")
	for _, candidate := range []string{attachmentID, sanitizeSignalAttachmentID(attachmentID)} {
		base := filepath.Base(candidate)
		if base == "." || base == ".." || base == string(filepath.Separator) || base != candidate {
			continue
		}
		fullPath := filepath.Join(attachmentsDir, base)
		info, err := os.Stat(fullPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		data, readErr := os.ReadFile(fullPath)
		if readErr == nil {
			return data, true
		}
	}
	return nil, false
}

// downloadSignalAttachment is the store-free signal-cli getAttachment core
// shared by the legacy db.Message downloader and the ref-shaped M4b path.
func (b *Bridge) downloadSignalAttachment(
	account, attachmentID, target string,
	isGroup bool,
) ([]byte, error) {
	if b.activeDaemon() == nil {
		if data, ok := b.readStoredLocalAttachment(attachmentID); ok {
			return data, nil
		}
		return nil, commandError("download Signal attachment", errSignalDaemonNotRunning, nil)
	}

	release, slotErr := b.acquireAttachmentDownloadSlot(sendTimeout)
	if slotErr != nil {
		return nil, commandError("download Signal attachment", slotErr, nil)
	}
	defer release()

	params := map[string]any{
		"account": account,
		"id":      attachmentID,
	}
	if isGroup {
		params["groupId"] = target
	} else {
		params["recipient"] = target
	}

	result, errData, err, _ := b.callDaemon(sendTimeout, "getAttachment", params)
	if err != nil {
		failure := commandError("download Signal attachment", err, errData)
		if isSignalAttachmentNotStored(errData) || isSignalAttachmentNotStored([]byte(err.Error())) {
			return nil, fmt.Errorf("%w: %w", ErrAttachmentNotStored, failure)
		}
		return nil, failure
	}
	var rpcPayload struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(result, &rpcPayload); err != nil {
		return nil, fmt.Errorf("read Signal attachment: %w", err)
	}
	payload := strings.TrimSpace(rpcPayload.Data)
	if payload == "" {
		return nil, errors.New("signal attachment is empty")
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(payload)
		if err != nil {
			return nil, fmt.Errorf("decode Signal attachment: %w", err)
		}
	}
	return data, nil
}

func (b *Bridge) signalQuoteSpec(conversationID, replyToID, account string) (signalQuoteSpec, error) {
	replyToID = strings.TrimSpace(replyToID)
	if replyToID == "" {
		return signalQuoteSpec{}, nil
	}
	if b == nil || b.store == nil {
		return signalQuoteSpec{}, nil
	}
	target, err := b.store.GetMessageByID(replyToID)
	if err != nil {
		return signalQuoteSpec{}, fmt.Errorf("load Signal reply target: %w", err)
	}
	if target == nil && !strings.HasPrefix(replyToID, "signal:") {
		target, err = b.store.GetMessageByID("signal:" + replyToID)
		if err != nil {
			return signalQuoteSpec{}, fmt.Errorf("load Signal reply target: %w", err)
		}
	}
	if target == nil || target.SourcePlatform != "signal" {
		return signalQuoteSpec{}, ErrReplyTargetNotFound
	}
	if strings.HasPrefix(strings.TrimSpace(target.MessageID), "signal:missing-edit:") ||
		strings.HasPrefix(strings.TrimSpace(target.SourceID), "received:") ||
		strings.HasPrefix(strings.TrimSpace(target.SourceID), "missing-edit:") ||
		strings.HasPrefix(strings.TrimSpace(target.SourceID), "signal:missing-edit:") {
		return signalQuoteSpec{}, errors.New("signal reply target timestamp is unavailable")
	}
	if target.TimestampMS == 0 {
		return signalQuoteSpec{}, errors.New("signal reply target timestamp is unavailable")
	}
	quoteConv := strings.TrimSpace(conversationID)
	if quoteConv == "" {
		quoteConv = target.ConversationID
	} else if strings.TrimSpace(target.ConversationID) != "" && strings.TrimSpace(target.ConversationID) != quoteConv {
		return signalQuoteSpec{}, ErrReplyTargetNotFound
	}
	replyTarget := legacyReplyTarget(target)
	if !target.IsFromMe && b.store != nil {
		aci, aciErr := b.store.SignalMessageAuthorACI(target.MessageID)
		if aciErr != nil {
			return signalQuoteSpec{}, fmt.Errorf("resolve Signal quote author for %s: %w", target.MessageID, aciErr)
		}
		if durableACI := normalizeSignalAddress(aci); durableACI != "" && !strings.HasPrefix(durableACI, "+") {
			replyTarget.AuthorACI = durableACI
		}
	}
	if target.IsFromMe && !b.signalMessageOwnedByAccount(target, account) {
		if numericTS, _, isNumeric := legacySignalOutgoingTimestamp(target); isNumeric {
			replyTarget.Outgoing = false
			replyTarget.DisplacedOutgoing = true
			replyTarget.AuthorID = target.SenderNumber
			replyTarget.RemoteID = ""
			replyTarget.SentAt = time.UnixMilli(numericTS)
		} else if _, _, isFB := signalFallbackTimestamp(target.SourceID); isFB && strings.TrimSpace(target.SenderNumber) != "" {
			replyTarget.Outgoing = false
			replyTarget.DisplacedOutgoing = true
			replyTarget.AuthorID = target.SenderNumber
		} else if strings.HasPrefix(strings.TrimSpace(target.MessageID), "signal:local:") {
			replyTarget.Outgoing = false
			replyTarget.DisplacedOutgoing = true
			replyTarget.AuthorID = target.SenderNumber
			replyTarget.RemoteID = ""
		}
	}
	return b.resolveQuoteSpecWithStore(quoteConv, replyTarget, account)
}

func (b *Bridge) writeLocalAttachmentReader(content io.Reader, size int64, filename string) (string, error) {
	if content == nil {
		return "", errors.New("Signal attachment reader is required")
	}
	if size <= 0 {
		return "", errors.New("Signal attachment size must be positive")
	}
	cacheDir := filepath.Join(b.configDir, signalOutgoingAttachmentDir)
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", fmt.Errorf("create Signal attachment cache: %w", err)
	}
	// signal-cli names an attachment after its file's base name, and
	// recipients see that name. Stage the file under the sender's filename
	// inside a directory of its own, so the name survives and two sends of
	// the same name never collide.
	sendDir, err := os.MkdirTemp(cacheDir, signalSendDirPrefix+"*")
	if err != nil {
		return "", fmt.Errorf("create Signal attachment temp dir: %w", err)
	}
	path := filepath.Join(sendDir, signalAttachmentFilename(filename))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		_ = os.RemoveAll(sendDir)
		return "", fmt.Errorf("create Signal attachment temp file: %w", err)
	}
	remove := true
	defer func() {
		_ = file.Close()
		if remove {
			_ = os.RemoveAll(sendDir)
		}
	}()
	written, err := io.Copy(file, io.LimitReader(content, size+1))
	if err != nil {
		return "", fmt.Errorf("write Signal attachment temp file: %w", err)
	}
	if written > size {
		return "", fmt.Errorf("Signal attachment exceeds declared size %d", size)
	}
	if written < size {
		return "", fmt.Errorf("Signal attachment ended at %d bytes; expected %d", written, size)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close Signal attachment temp file: %w", err)
	}
	remove = false
	return path, nil
}

const (
	// signalOutgoingAttachmentDir, under the Signal config dir, holds the
	// attachments staged for signal-cli sends.
	signalOutgoingAttachmentDir = "outgoing-attachments"
	// signalSendDirPrefix names the per-send directory each staged
	// attachment sits in.
	signalSendDirPrefix = "signal-"
	// signalAttachmentFallbackName stands in for a filename with no usable
	// base name.
	signalAttachmentFallbackName = "attachment"
	// maxSignalAttachmentNameBytes is NAME_MAX on Linux file systems such as
	// ext4, which count bytes. APFS allows 255 characters, so a 255-byte cap
	// fits both. The outbox allows 512-byte filenames.
	maxSignalAttachmentNameBytes = 255
)

// signalAttachmentFilename reduces a caller's filename to the base name the
// staged file gets: the last element after either path separator, without
// control characters or surrounding space, capped at the file system's name
// limit with its extension kept. A name with nothing usable left, such as
// "", "..", or "dir/", becomes "attachment".
func signalAttachmentFilename(filename string) string {
	if i := strings.LastIndexAny(filename, `/\`); i >= 0 {
		filename = filename[i+1:]
	}
	filename = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, filename)
	filename = strings.TrimSpace(filename)
	if filename == "" || filename == "." || filename == ".." {
		return signalAttachmentFallbackName
	}
	if len(filename) <= maxSignalAttachmentNameBytes {
		return filename
	}
	ext := filepath.Ext(filename)
	if len(ext) > maxSignalAttachmentNameBytes/4 {
		ext = ""
	}
	stem := filename[:len(filename)-len(ext)]
	cut := maxSignalAttachmentNameBytes - len(ext)
	for cut > 0 && !utf8.RuneStart(stem[cut]) {
		cut--
	}
	// A cut can land after a space. Drop it: a name ending in whitespace
	// reads badly to recipients, and the legacy path's MediaID trims the
	// path, so it would name a file that does not exist.
	name := strings.TrimRightFunc(stem[:cut], unicode.IsSpace) + ext
	if name == "" || name == "." || name == ".." {
		return signalAttachmentFallbackName
	}
	return name
}

// isSignalSendDir reports whether dir is a per-send staging directory that
// writeLocalAttachmentReader created.
func isSignalSendDir(dir string) bool {
	return strings.HasPrefix(filepath.Base(dir), signalSendDirPrefix) &&
		filepath.Base(filepath.Dir(dir)) == signalOutgoingAttachmentDir
}

// removeStagedSignalAttachment removes a send's staged attachment together
// with its per-send directory.
func removeStagedSignalAttachment(path string) {
	if dir := filepath.Dir(path); isSignalSendDir(dir) {
		_ = os.RemoveAll(dir)
		return
	}
	_ = os.Remove(path)
}

// cleanupReplacedSignalAttachment removes the copy kept from a send once the
// saved message names another file. It reads the message back, so a save that
// didn't happen keeps the copy.
func (b *Bridge) cleanupReplacedSignalAttachment(previous *db.Message) {
	if b == nil || b.store == nil || previous == nil || previous.MediaID == "" {
		return
	}
	if stored, err := b.store.GetMessageByID(previous.MessageID); err == nil && stored != nil && stored.MediaID != previous.MediaID {
		b.cleanupLocalSignalAttachment(previous.MediaID)
	}
}

// cleanupLocalSignalAttachment removes the retained copy of a legacy web
// send once its sync echo serves the attachment from Signal. The path comes
// from a stored MediaID, which is not always one this bridge staged: the
// Signal Desktop importer stores signallocal: references to Signal Desktop's
// own attachment files, and its rows can match a sync echo. So only a file
// this bridge staged is removed: one directly in outgoing-attachments (rows
// written before per-send directories) or one inside a signal-* per-send
// directory there, whose directory is then removed if it is empty.
func (b *Bridge) cleanupLocalSignalAttachment(mediaID string) {
	path, err := decodeSignalLocalAttachmentRef(mediaID)
	if err != nil || path == "" || b == nil || strings.TrimSpace(b.configDir) == "" {
		return
	}
	cacheDir := filepath.Join(b.configDir, signalOutgoingAttachmentDir)
	rel, err := filepath.Rel(cacheDir, filepath.Clean(path))
	if err != nil {
		return
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return
		}
	}
	switch {
	case len(parts) == 1:
		_ = os.Remove(filepath.Join(cacheDir, parts[0]))
	case len(parts) == 2 && strings.HasPrefix(parts[0], signalSendDirPrefix):
		sendDir := filepath.Join(cacheDir, parts[0])
		_ = os.Remove(filepath.Join(sendDir, parts[1]))
		_ = os.Remove(sendDir) // non-recursive: only once it is empty
	}
}

func sanitizeSignalOutput(line string) string {
	line = strings.ReplaceAll(line, "\r", "")
	for {
		start := strings.Index(line, "\x1b")
		if start == -1 {
			return strings.TrimSpace(line)
		}
		end := start + 1
		for end < len(line) {
			ch := line[end]
			if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
				end++
				break
			}
			end++
		}
		line = line[:start] + line[end:]
	}
}

func extractSignalLinkURI(line string) string {
	idx := strings.Index(line, "sgnl://linkdevice?")
	if idx == -1 {
		return ""
	}
	return strings.TrimSpace(line[idx:])
}

// CommandError identifies a signal-cli subprocess failure. App-level send
// wrappers use this marker to notify the lifecycle owner without turning local
// validation, file, or database errors into reconnects.
type CommandError struct {
	message string
}

func (e *CommandError) Error() string { return e.message }

func commandError(prefix string, err error, output []byte) error {
	return &CommandError{message: fmt.Sprintf("%s: %s", prefix, cleanSignalCommandOutput(err, output))}
}

type signalSendNotDispatchedError struct {
	err error
}

func (e *signalSendNotDispatchedError) Error() string { return e.err.Error() }

func (e *signalSendNotDispatchedError) Unwrap() error { return e.err }

func (*signalSendNotDispatchedError) SignalSendNotDispatched() {}

func commandNotDispatchedError(prefix string, err error, output []byte) error {
	return &signalSendNotDispatchedError{err: commandError(prefix, err, output)}
}

// NewCommandError builds a signal-cli command-failure marker carrying message as
// its text. Production send paths use the internal commandError constructor;
// this exported form lets callers and tests synthesize the exact marker that App
// send wrappers hand to the lifecycle owner via ReportError.
func NewCommandError(message string) *CommandError {
	return &CommandError{message: message}
}

func IsCommandError(err error) bool {
	var commandErr *CommandError
	return errors.As(err, &commandErr)
}

// IsSendNotDispatchedError reports whether a complete signal-cli result proves
// that every recipient failed before any message was dispatched. The marker is
// deliberately narrower than CommandError: mixed recipient results, malformed
// output, and timeouts remain uncertain.
func IsSendNotDispatchedError(err error) bool {
	var marker interface{ SignalSendNotDispatched() }
	return errors.As(err, &marker)
}

func IsAccountInvalidError(err error) bool {
	return isSignalAccountInvalid(err, nil)
}

// IsSendAccountInvalidError reports whether a signal-cli *send* failure
// unambiguously indicts the local account's own credentials rather than the
// message recipient. signal-cli reports an unregistered recipient with the same
// "not registered" phrasing it uses for an unregistered local account, so send
// paths must NOT treat that phrase as a local-account fault: the account-scoped
// receive probe (probe_account -> PollerFailureReauth) is the authoritative
// detector and — after its in-generation retries and accounts.json
// corroboration — still parks a genuinely missing account within seconds.
// "authorization failed" and "invalid account" name the local
// account/credentials and never a recipient, so they stay safe to act on from
// a send. See isSignalAccountInvalid for the broader receive/probe matcher
// that also accepts "not registered".
func IsSendAccountInvalidError(err error) bool {
	return isSignalSendAccountInvalid(err, nil)
}

func cleanSignalCommandOutput(err error, output []byte) string {
	lines := []string{}
	if err != nil {
		lines = append(lines, strings.TrimSpace(err.Error()))
	}
	for _, line := range strings.Split(string(output), "\n") {
		line = sanitizeSignalOutput(line)
		if line == "" || strings.HasPrefix(line, "████") {
			continue
		}
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(uniqueStrings(lines), ": "))
}

func isSignalAccountInvalid(err error, output []byte) bool {
	text := strings.ToLower(cleanSignalCommandOutput(err, output))
	return hasSignalSendAccountInvalidPhrase(text) || strings.Contains(text, "not registered")
}

// isSignalSendAccountInvalid is the send-context subset of isSignalAccountInvalid:
// it matches only the phrases that unambiguously indict the local account and
// omits "not registered", which a send commonly reports for an unregistered
// *recipient*. Keep this list a strict subset of isSignalAccountInvalid.
func isSignalSendAccountInvalid(err error, output []byte) bool {
	return hasSignalSendAccountInvalidPhrase(strings.ToLower(cleanSignalCommandOutput(err, output)))
}

func hasSignalSendAccountInvalidPhrase(text string) bool {
	return strings.Contains(text, "authorization failed") ||
		strings.Contains(text, "invalid account") ||
		strings.Contains(text, "specified account does not exist") ||
		strings.Contains(text, "method requires valid account parameter")
}

func signalReceivePoisonFingerprint(err error, output []byte) string {
	text := strings.ToLower(cleanSignalCommandOutput(err, output))
	text = strings.NewReplacer(`"`, "", `'`, "", `\`, "").Replace(text)
	if strings.Contains(text, "getsender") &&
		strings.Contains(text, "content is null") {
		return signalGetSenderPoisonFingerprint
	}
	return ""
}

func uniqueStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

func marshalParticipants(items []participantJSON) (string, error) {
	data, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func addressesMatch(a, b string) bool {
	a = normalizeSignalAddress(a)
	b = normalizeSignalAddress(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

// AddressesMatch exposes the retained Signal address comparison to the pure
// durable decoder.
func AddressesMatch(a, b string) bool {
	return addressesMatch(a, b)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
