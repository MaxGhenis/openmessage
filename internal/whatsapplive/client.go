package whatsapplive

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waHistorySync "go.mau.fi/whatsmeow/proto/waHistorySync"
	waSyncAction "go.mau.fi/whatsmeow/proto/waSyncAction"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"rsc.io/qr"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/whatsappmedia"
)

const recentIncomingWindow = 2 * time.Minute
const avatarCacheTTL = 30 * time.Minute
const unavailablePlaceholderRepairCooldown = 30 * time.Minute
const maxUnavailablePlaceholderRepairs = 25
const recentlyLeftGroupTTL = 6 * time.Hour
const unpairRemoteTimeout = 10 * time.Second
const unpairStoreTimeout = 10 * time.Second
const joinedGroupsSyncTimeout = 20 * time.Second

var groupEnrichCooldown = 2 * time.Minute
var permanentGroupEnrichCooldown = 30 * time.Minute
var groupEnrichMinSpacing = 250 * time.Millisecond
var maxGroupEnrichQueueWait = 10 * time.Second
var joinedGroupsReconcileCooldown = 15 * time.Second

// IngressCodec is the durable WhatsApp capture codec consumed by the v2
// ingest worker.
const IngressCodec = "whatsapp.event"

// IngressCodecVersion is the current version of IngressCodec envelopes.
const IngressCodecVersion uint32 = 1

var ErrProfilePhotoNotFound = errors.New("whatsapp profile photo not found")

var ErrTemporaryBanActive = errors.New("whatsapp temporary ban is still active")

// ErrSendNotDispatched marks failures that happened before whatsmeow's send
// call. Callers may safely retry those failures without treating the attempt as
// an ambiguous dispatch.
var ErrSendNotDispatched = errors.New("whatsapp send was not dispatched")

// ErrMediaCanceledPreDispatch marks a media send whose caller context was
// canceled before whatsmeow's SendMessage dispatch call began, letting HTTP
// handlers safely release idempotency claims without risking duplicate sends.
var ErrMediaCanceledPreDispatch = errors.New("whatsapp media send canceled before dispatch")

// ErrMediaNotDispatched is a forward-compat alias for the pre-rename exported
// symbol; no in-tree caller remains, but removing an exported marker would be
// a gratuitous API break.
var ErrMediaNotDispatched = ErrSendNotDispatched

var getGroupInfo = func(cli *whatsmeow.Client, ctx context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
	return fetchGroupInfoWithoutClientCache(cli, ctx, jid)
}

var getJoinedGroups = func(cli *whatsmeow.Client, ctx context.Context) ([]*watypes.GroupInfo, error) {
	return fetchJoinedGroupsWithoutClientCache(cli, ctx)
}

func fetchJoinedGroupsWithoutClientCache(cli *whatsmeow.Client, ctx context.Context) ([]*watypes.GroupInfo, error) {
	if cli == nil {
		return nil, whatsmeow.ErrNotConnected
	}
	resp, err := cli.DangerousInternals().SendGroupIQ(
		ctx,
		whatsmeow.DangerousInfoQueryType("get"),
		watypes.GroupServerJID,
		waBinary.Node{
			Tag: "participating",
			Content: []waBinary.Node{
				{Tag: "participants"},
				{Tag: "description"},
			},
		},
	)
	if err != nil {
		return nil, err
	}
	groups, ok := resp.GetOptionalChildByTag("groups")
	if !ok {
		return nil, &whatsmeow.ElementMissingError{Tag: "groups", In: "response to group list query"}
	}
	children := groups.GetChildren()
	infos := make([]*watypes.GroupInfo, 0, len(children))
	for _, child := range children {
		if child.Tag != "group" {
			if cli.Log != nil {
				cli.Log.Debugf("Unexpected child in group list response: %s", &child)
			}
			continue
		}
		parsed, parseErr := cli.DangerousInternals().ParseGroupNode(&child)
		if parseErr != nil && cli.Log != nil {
			cli.Log.Warnf("Error parsing group %s: %v", parsed.JID, parseErr)
		}
		infos = append(infos, parsed)
	}
	return infos, nil
}

func fetchGroupInfoWithoutClientCache(cli *whatsmeow.Client, ctx context.Context, jid watypes.JID) (*watypes.GroupInfo, error) {
	if cli == nil {
		return nil, whatsmeow.ErrNotConnected
	}
	res, err := cli.DangerousInternals().SendGroupIQ(
		ctx,
		whatsmeow.DangerousInfoQueryType("get"),
		jid,
		waBinary.Node{
			Tag:   "query",
			Attrs: waBinary.Attrs{"request": "interactive"},
		},
	)
	if errors.Is(err, whatsmeow.ErrIQNotFound) {
		return nil, fmt.Errorf("%w: %w", whatsmeow.ErrGroupNotFound, err)
	} else if errors.Is(err, whatsmeow.ErrIQForbidden) {
		return nil, fmt.Errorf("%w: %w", whatsmeow.ErrNotInGroup, err)
	} else if err != nil {
		return nil, err
	}
	groupNode, ok := res.GetOptionalChildByTag("group")
	if !ok {
		return nil, &whatsmeow.ElementMissingError{Tag: "groups", In: "response to group info query"}
	}
	return cli.DangerousInternals().ParseGroupNode(&groupNode)
}

var waitGroupEnrichSpacing = func(ctx context.Context, wait time.Duration, blockedCh <-chan struct{}) bool {
	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	case <-blockedCh:
		return false
	}
}

const whatsappRuntimeStateSchema = `
CREATE TABLE IF NOT EXISTS openmessage_whatsapp_runtime_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    blocked_until_ns INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO openmessage_whatsapp_runtime_state (singleton, blocked_until_ns)
VALUES (1, 0);
CREATE TABLE IF NOT EXISTS openmessage_whatsapp_undecryptable_backfill (
    chat_key TEXT PRIMARY KEY,
    earliest_ts_ms INTEGER NOT NULL DEFAULT 0,
    latest_ts_ms INTEGER NOT NULL DEFAULT 0,
    missed_count INTEGER NOT NULL DEFAULT 0,
    missed_json TEXT NOT NULL DEFAULT '',
    last_attempt_ms INTEGER NOT NULL DEFAULT 0,
    attempts INTEGER NOT NULL DEFAULT 0
);
`

var sendTextMessage = func(cli *whatsmeow.Client, ctx context.Context, to watypes.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	return cli.SendMessage(ctx, to, message, extra...)
}

var markReadMessages = func(cli *whatsmeow.Client, ctx context.Context, ids []watypes.MessageID, timestamp time.Time, chat, sender watypes.JID, receiptTypeExtra ...watypes.ReceiptType) error {
	return cli.MarkRead(ctx, ids, timestamp, chat, sender, receiptTypeExtra...)
}

var uploadMedia = func(cli *whatsmeow.Client, ctx context.Context, plaintext []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return cli.Upload(ctx, plaintext, mediaType)
}

var downloadMediaWithPath = func(cli *whatsmeow.Client, ctx context.Context, directPath string, encFileHash, fileHash, mediaKey []byte, mediaType whatsmeow.MediaType, mmsType string, allowNoHash bool) ([]byte, error) {
	return cli.DownloadMediaWithPath(ctx, directPath, encFileHash, fileHash, mediaKey, mediaType, mmsType, allowNoHash)
}

var connectClient = func(cli *whatsmeow.Client) error {
	return cli.Connect()
}

var connectClientContext = func(ctx context.Context, cli *whatsmeow.Client) error {
	return cli.ConnectContext(ctx)
}

// connectWithDetachedHandlers connects a lifecycle generation's client.
// whatsmeow keeps the context passed to ConnectContext and runs every node
// handler of the connection with it (message decryption, receipts, retry
// receipts, app-state sync, prekey uploads) until the socket closes. Those
// handlers write the session store in several statements with no enclosing
// transaction, and modernc.org/sqlite interrupts a statement whose context
// ends (and can report a committed one as failed), so cancelling that
// context when the generation is torn down leaves partial writes: an app-state
// version advanced without its value MACs, a logged-out session half deleted.
// The context handed to whatsmeow is therefore cancelled by ctx only while
// ConnectContext is dialing and handshaking, and never after it returns, the
// way whatsmeow's own Connect uses its never-cancelled BackgroundEventCtx.
// The socket still closes on teardown (DisconnectTransport), which ends the
// handler loop; a handler already running finishes its writes.
func connectWithDetachedHandlers(ctx context.Context, cli *whatsmeow.Client) error {
	handlerCtx, cancelHandlers := context.WithCancel(context.WithoutCancel(ctx))
	stopCancellingDial := context.AfterFunc(ctx, cancelHandlers)
	err := connectClientContext(handlerCtx, cli)
	if !stopCancellingDial() || err != nil {
		// ctx ended while ConnectContext ran (so handlerCtx is already
		// cancelled), or the dial failed and whatsmeow kept no handlers.
		cancelHandlers()
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			// Keep the caller's reason (a deadline, say) visible: the dial
			// only saw handlerCtx's cancellation.
			err = fmt.Errorf("%w: %w", ctxErr, err)
		}
	}
	return err
}

var logoutClient = func(ctx context.Context, cli *whatsmeow.Client) error {
	return cli.Logout(ctx)
}

var deleteClientStore = func(ctx context.Context, cli *whatsmeow.Client) error {
	return cli.Store.Delete(ctx)
}

var sendClientKeepAlive = func(ctx context.Context, cli *whatsmeow.Client) (bool, bool) {
	return cli.DangerousInternals().SendKeepAlive(ctx)
}

var launchConnect = func(b *Bridge, cli *whatsmeow.Client) {
	go b.runConnect(cli)
}

var clientIsConnected = func(cli *whatsmeow.Client) bool {
	return cli != nil && cli.IsConnected()
}

// groupAddressingMode reads whether a group addresses its members by phone
// number or by LID from whatsmeow's group cache, the record SendMessage reads
// to choose the identity it sends to the group with. On a miss it fetches the
// group's info, as SendMessage would.
var groupAddressingMode = func(cli *whatsmeow.Client, ctx context.Context, group watypes.JID) (watypes.AddressingMode, error) {
	data, err := cli.DangerousInternals().GetCachedGroupData(ctx, group)
	if err != nil || data == nil {
		return "", err
	}
	return data.AddressingMode, nil
}

var getProfilePictureInfo = func(cli *whatsmeow.Client, ctx context.Context, jid watypes.JID, params *whatsmeow.GetProfilePictureParams) (*watypes.ProfilePictureInfo, error) {
	return cli.GetProfilePictureInfo(ctx, jid, params)
}

var leaveGroup = func(cli *whatsmeow.Client, ctx context.Context, jid watypes.JID) error {
	return cli.LeaveGroup(ctx, jid)
}

var nowFunc = time.Now

const WhatsAppEditWindow = bridge.WhatsAppEditWindow

var (
	ErrEditTargetNotFound = errors.New("whatsapp edit target not found")
	ErrEditNotEditable    = errors.New("whatsapp message cannot be edited")
	ErrEditWindowExpired  = errors.New("whatsapp edit window expired")
)

var downloadProfilePhoto = func(ctx context.Context, rawURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if err != nil {
		return nil, "", err
	}
	mime := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if mime == "" && len(data) > 0 {
		mime = http.DetectContentType(data)
	}
	return data, mime, nil
}

type storedMediaRef struct {
	URL           string `json:"url,omitempty"`
	DirectPath    string `json:"direct_path,omitempty"`
	FileSHA256    string `json:"file_sha256,omitempty"`
	FileEncSHA256 string `json:"file_enc_sha256,omitempty"`
	FileLength    uint64 `json:"file_length,omitempty"`
}

// StoredMediaRef is an exported alias solely so the lifecycle adapter can
// pass its platform-owned Opaque fields into DownloadMediaRef. The wire codec
// remains in bridgeadapters/whatsapp; this type is only the retained transport
// input that already backed legacy stored-media downloads.
type StoredMediaRef = storedMediaRef

type Callbacks struct {
	OnConversationsChange  func()
	OnIncomingMessage      func(*db.Message)
	OnReadReceiptCandidate func(bridge.ReadReceiptCandidate)
	OnMessagesChange       func(string)
	OnConnectionError      func(error)
	OnStatusChange         func()
	OnTypingChange         func(conversationID, senderName, senderNumber string, typing bool)
}

// TemporaryBanError prevents every connection and pairing entry point from
// touching the network while a server-provided temporary ban is active.
// RetryAt is an absolute, durably stored deadline.
type TemporaryBanError struct {
	RetryAt time.Time
}

func (e *TemporaryBanError) Error() string {
	return fmt.Sprintf("%s until %s", ErrTemporaryBanActive, e.RetryAt.Format(time.RFC3339Nano))
}

func (e *TemporaryBanError) Is(target error) bool {
	return target == ErrTemporaryBanActive
}

// LifecycleEvent is the generation-safe event boundary consumed by the
// supervisor adapter. Raw is the real whatsmeow event. Paired is captured from
// the exact client that emitted Raw after the legacy status projection has
// been updated. PersistenceError is non-nil when a TemporaryBan could not be
// made durable; callers must park rather than risk an early reconnect.
type LifecycleEvent struct {
	Raw              any
	Paired           bool
	At               time.Time
	RetryAt          time.Time
	PersistenceError error
}

type lifecycleObservation struct {
	id       uint64
	callback func(LifecycleEvent)
}

// IngressFrame is a fully captured WhatsApp transport envelope. Payload owns
// no whatsmeow pointers and is safe to persist after the callback returns.
type IngressFrame struct {
	DedupeKey  string
	ReceivedAt time.Time
	Payload    []byte
}

type ingressObservation struct {
	id       uint64
	callback func(IngressFrame) error
	durable  bool
}

// ErrIngressNotObserved reports a message that arrived while a lifecycle
// adapter owns durable ingress but no generation is accepting it: the frame
// raced a generation's teardown. The message is reported to whatsmeow as not
// handled, so whatsmeow keeps its decrypted plaintext and sends no receipt,
// and the next generation receives it again.
var ErrIngressNotObserved = errors.New("whatsapp ingress: no lifecycle generation is accepting frames")

type whatsappMessageIngressEnvelope struct {
	Kind        string            `json:"kind"`
	ChatJID     string            `json:"chat_jid"`
	SenderJID   string            `json:"sender_jid"`
	MessageID   string            `json:"message_id"`
	TimestampMS int64             `json:"timestamp_ms"`
	IsFromMe    bool              `json:"is_from_me"`
	IsGroup     bool              `json:"is_group"`
	PushName    string            `json:"push_name"`
	Mentions    map[string]string `json:"mentions"`
	ProtoB64    []byte            `json:"proto_b64"`
	// MentionsMe is in the frame because only the bridge knows this account's
	// own JIDs. Every other frame keeps the bytes it had before the field.
	MentionsMe bool `json:"mentions_me,omitempty"`
}

type whatsappReceiptIngressEnvelope struct {
	Kind        string   `json:"kind"`
	ChatJID     string   `json:"chat_jid"`
	SenderJID   string   `json:"sender_jid"`
	ReceiptType string   `json:"receipt_type"`
	MessageIDs  []string `json:"message_ids"`
	TimestampMS int64    `json:"timestamp_ms"`
	// IsFromMe marks a receipt from another device of this account. With read
	// receipts on, its type is a plain "read", the same as a contact's.
	IsFromMe bool `json:"is_from_me,omitempty"`
}

type whatsappHistorySyncIngressEnvelope struct {
	Kind     string `json:"kind"`
	ProtoB64 []byte `json:"proto_b64"`
}

type whatsappConversationParticipant struct {
	Raw    string `json:"raw"`
	Name   string `json:"name,omitempty"`
	IsSelf bool   `json:"is_self,omitempty"`
}

type whatsappConversationIngressEnvelope struct {
	Kind                    string                            `json:"kind"`
	ChatJID                 string                            `json:"chat_jid"`
	Title                   string                            `json:"title,omitempty"`
	Participants            []whatsappConversationParticipant `json:"participants,omitempty"`
	KeepParticipantsIfEmpty bool                              `json:"keep_participants_if_empty,omitempty"`
	UpdateOnlyIfExists      bool                              `json:"update_only_if_exists,omitempty"`
	TitleProvenance         string                            `json:"title_provenance,omitempty"`
	RemoteRevision          string                            `json:"remote_revision,omitempty"`
}

// AccountInfo is the paired identity needed to build supervisor start and
// pairing results without exposing the underlying whatsmeow client.
type AccountInfo struct {
	Paired   bool
	JID      string
	PushName string
}

type StatusSnapshot struct {
	Connected   bool   `json:"connected"`
	Connecting  bool   `json:"connecting"`
	Paired      bool   `json:"paired"`
	Pairing     bool   `json:"pairing"`
	LoggedOut   bool   `json:"logged_out,omitempty"` // ended from outside, not by Unpair
	AccountJID  string `json:"account_jid,omitempty"`
	PushName    string `json:"push_name,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	QRAvailable bool   `json:"qr_available"`
	QREvent     string `json:"qr_event,omitempty"`
	QRUpdatedAt int64  `json:"qr_updated_at,omitempty"`
}

type QRSnapshot struct {
	Event      string `json:"event,omitempty"`
	Error      string `json:"error,omitempty"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
	ExpiresAt  int64  `json:"expires_at,omitempty"`
	PNGDataURL string `json:"png_data_url,omitempty"`

	Code string `json:"-"`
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

type avatarCacheEntry struct {
	ProfileID string
	MIME      string
	Data      []byte
	FetchedAt time.Time
	Missing   bool
}

type unavailableRepairTarget struct {
	chatJID   watypes.JID
	senderJID watypes.JID
}

type joinedGroupCacheEntry struct {
	info      *watypes.GroupInfo
	rev       uint64
	expiresAt time.Time
}

type groupSyncToken struct {
	ctx context.Context
	cli *whatsmeow.Client
	gen uint64
}

type groupPendingRefresh struct {
	chatJID         watypes.JID
	createIfMissing bool
}

type Bridge struct {
	mu          sync.RWMutex
	store       *db.Store
	logger      zerolog.Logger
	sessionPath string
	callbacks   Callbacks

	container *sqlstore.Container
	client    *whatsmeow.Client
	// clientGeneration changes whenever resetClientLocked installs a new
	// whatsmeow client. Event handler closures capture it so callbacks from a
	// retired client can never affect or terminate the replacement generation.
	clientGeneration      uint64
	observation           lifecycleObservation
	ingressObservation    ingressObservation
	nextObserverID        uint64
	nextIngressObserverID uint64
	// legacyAhead holds the ingress dedupe keys of messages the legacy store
	// took on a delivery whose v2 frame did not commit, with when. Their
	// redelivery (whatsmeow re-dispatches the buffered plaintext) skips the
	// legacy write: re-upserting would undo an edit, revoke or receipt status
	// applied to the row in between. The set lives in memory, so after a
	// restart a redelivery writes legacy again.
	legacyAheadMu sync.Mutex
	legacyAhead   map[string]time.Time
	// ingressOwned is whether the most recently installed ingress observer
	// commits frames to a durable inbox. While it is set, a message that finds
	// no observer (it raced a generation's teardown) is reported to whatsmeow
	// as not handled instead of being dropped from v2. Legacy-only installs
	// (no v2 sink) and processes that never observe ingress leave it unset.
	ingressOwned bool

	runtimeMu    sync.Mutex
	runtimeDB    *sql.DB
	blockedUntil time.Time

	connected                    bool
	connecting                   bool
	pairing                      bool
	lastError                    string
	loggedOut                    bool
	qr                           QRSnapshot
	avatars                      map[string]avatarCacheEntry
	unavailableRepairRequests    map[string]time.Time
	pendingUndecryptableBackfill map[string]*undecryptableBackfillState
	undecryptableBackfillSeen    map[string]struct{}
	undecryptableBackfillDBMu    sync.Mutex
	recentlyLeftGroups           map[string]time.Time
	KeepLeftGroups               bool // leaving a group deletes nothing from store
	convWriteMu                  sync.Mutex
	groupReconcileMu             sync.Mutex
	groupSyncTasksMu             sync.Mutex
	groupSyncTasks               map[chan struct{}]struct{}
	groupSyncCtx                 context.Context
	groupSyncCancel              context.CancelFunc
	groupSyncPaused              int
	v2SessionEpoch               int64
	closed                       bool
	groupEnrichMu                sync.Mutex
	groupEnrichGen               uint64
	groupEnrichInFlight          map[string]uint64
	groupEnrichPendingRefresh    map[string]groupPendingRefresh
	groupEnrichRetryTimer        *time.Timer
	groupEnrichCooldownUntil     map[string]time.Time
	groupEnrichBlockedUntil      time.Time
	groupEnrichBlockedCh         chan struct{}
	groupEnrichNextAt            time.Time
	groupEnrichLastDispatchAt    time.Time
	groupBulkLookupInFlight      bool
	groupBulkLookupDoneCh        chan struct{}
	groupRevision                map[string]uint64
	joinedGroupsCache            map[string]joinedGroupCacheEntry
	joinedGroupsCacheGen         uint64
	lastJoinedGroupsSyncAt       time.Time
	lastJoinedGroupsSyncGen      uint64
	emptyParticipantsSynced      map[string]bool
	emptyParticipantsAttempts    map[string]int
	v2GroupSyncedGen             map[string]uint64
	v2GroupEmitSeq               map[string]uint64
	v2GroupLastSuccessSeq        map[string]uint64
	v2GroupNeedsEmit             map[string]bool
	groupReconcileQueued         bool
}

func New(sessionPath string, store *db.Store, logger zerolog.Logger, callbacks Callbacks) (*Bridge, error) {
	bridge := &Bridge{
		store:                     store,
		logger:                    logger,
		sessionPath:               sessionPath,
		callbacks:                 callbacks,
		recentlyLeftGroups:        make(map[string]time.Time),
		v2SessionEpoch:            time.Now().UnixNano(),
		groupSyncTasks:            make(map[chan struct{}]struct{}),
		groupEnrichInFlight:       make(map[string]uint64),
		groupEnrichPendingRefresh: make(map[string]groupPendingRefresh),
		groupEnrichCooldownUntil:  make(map[string]time.Time),
		groupRevision:             make(map[string]uint64),
		joinedGroupsCache:         make(map[string]joinedGroupCacheEntry),
		emptyParticipantsSynced:   make(map[string]bool),
		emptyParticipantsAttempts: make(map[string]int),
		v2GroupSyncedGen:          make(map[string]uint64),
		v2GroupEmitSeq:            make(map[string]uint64),
		v2GroupLastSuccessSeq:     make(map[string]uint64),
		v2GroupNeedsEmit:          make(map[string]bool),
	}
	if err := bridge.initClientLocked(); err != nil {
		return nil, err
	}
	if err := bridge.initRuntimeState(); err != nil {
		_ = bridge.Close()
		return nil, err
	}
	return bridge, nil
}

func (b *Bridge) initClientLocked() error {
	if b.closed {
		return errors.New("WhatsApp bridge is closed")
	}
	if b.client != nil {
		return nil
	}
	container, err := sqlstore.New(context.Background(), "sqlite", sessionStoreDSN(b.sessionPath), waLog.Noop)
	if err != nil {
		return fmt.Errorf("open WhatsApp session store: %w", err)
	}
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		container.Close()
		return fmt.Errorf("load WhatsApp device store: %w", err)
	}
	// Route whatsmeow's internal logs through the bridge logger. Pairing
	// failures in particular (code-pair notification decrypt, stream errors)
	// are log-only — with a Noop logger they are invisible and a failed pair
	// just silently returns to idle.
	cli := whatsmeow.NewClient(deviceStore, waLog.Zerolog(b.logger.With().Str("component", "whatsmeow").Logger()))
	// The bridge Supervisor is the sole reconnect owner. In addition to the
	// normal reconnect toggles, DisableLoginAutoReconnect prevents whatsmeow's
	// implicit 515 reconnect after pairing from becoming a second owner.
	cli.EnableAutoReconnect = false
	cli.InitialAutoReconnect = false
	cli.DisableLoginAutoReconnect = true
	// Decrypt each message and buffer its plaintext in one session-store
	// transaction, and keep the plaintext until the event handler reports the
	// message handled. Without the buffer, a message whose Signal ratchet
	// advanced but whose event never reached a live ingress generation (a
	// generation teardown cancelling the decrypt's store writes, or retiring
	// the generation before dispatch) is lost: the server's redelivery decrypts
	// against the advanced session, fails with an old-counter error, and
	// whatsmeow acknowledges it.
	cli.EnableDecryptedEventBuffer = true
	b.clientGeneration++
	clientGeneration := b.clientGeneration
	cli.AddEventHandlerWithSuccessStatus(func(raw any) bool {
		return b.handleClientEvent(cli, clientGeneration, raw)
	})
	b.container = container
	b.client = cli
	return nil
}

func (b *Bridge) initRuntimeState() error {
	database, err := sql.Open("sqlite", sessionStoreDSN(b.sessionPath))
	if err != nil {
		return fmt.Errorf("open WhatsApp runtime state: %w", err)
	}
	database.SetMaxOpenConns(1)
	if _, err = database.ExecContext(context.Background(), whatsappRuntimeStateSchema); err != nil {
		_ = database.Close()
		return fmt.Errorf("initialize WhatsApp runtime state: %w", err)
	}
	var blockedUntilNS int64
	if err = database.QueryRowContext(
		context.Background(),
		`SELECT blocked_until_ns FROM openmessage_whatsapp_runtime_state WHERE singleton = 1`,
	).Scan(&blockedUntilNS); err != nil {
		_ = database.Close()
		return fmt.Errorf("load WhatsApp runtime state: %w", err)
	}

	b.runtimeMu.Lock()
	b.runtimeDB = database
	if blockedUntilNS > 0 {
		b.blockedUntil = time.Unix(0, blockedUntilNS)
	}
	b.runtimeMu.Unlock()
	if err := b.loadUndecryptableBackfillState(); err != nil {
		b.logger.Warn().Err(err).Msg("Failed to load WhatsApp undecryptable backfill markers")
	}
	return nil
}

// sessionStoreDSN opens the whatsmeow session store for writing.
// _txlock=immediate makes modernc.org/sqlite begin writable transactions with
// BEGIN IMMEDIATE, so a transaction takes SQLite's write reservation up front
// and waits for it under busy_timeout. whatsmeow decrypts each message in a
// transaction (EnableDecryptedEventBuffer) that reads the session before
// writing it; begun deferred, that read-to-write upgrade fails with
// SQLITE_BUSY at once, without waiting, whenever another connection is
// writing (whatsmeow's background buffer cleanup, push-name updates), and
// whatsmeow treats the failure as an undecryptable message.
func sessionStoreDSN(path string) string {
	return sessionStoreDSNWithQuery(path, "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
}

func sessionStoreReadOnlyDSN(path string) string {
	return sessionStoreDSNWithQuery(path, "mode=ro&_pragma=busy_timeout(5000)")
}

func sessionStoreDSNWithQuery(path string, rawQuery string) string {
	normalizedPath := strings.ReplaceAll(path, "\\", "/")
	if isWindowsAbsolutePath(normalizedPath) {
		normalizedPath = "/" + normalizedPath
	}
	return (&url.URL{
		Scheme:   "file",
		Path:     normalizedPath,
		RawQuery: rawQuery,
	}).String()
}

func isWindowsAbsolutePath(path string) bool {
	if len(path) < 3 {
		return false
	}
	drive := path[0]
	return ((drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')) &&
		path[1] == ':' &&
		path[2] == '/'
}

// TemporaryBanDeadline returns the greatest absolute ban deadline observed by
// this bridge, including the value loaded from a previous process.
func (b *Bridge) TemporaryBanDeadline() time.Time {
	b.runtimeMu.Lock()
	defer b.runtimeMu.Unlock()
	return b.blockedUntil
}

func (b *Bridge) temporaryBanError(now time.Time) error {
	retryAt := b.TemporaryBanDeadline()
	if retryAt.IsZero() || !now.Before(retryAt) {
		return nil
	}
	return &TemporaryBanError{RetryAt: retryAt}
}

func (b *Bridge) persistTemporaryBan(at time.Time, duration time.Duration) (time.Time, error) {
	b.runtimeMu.Lock()
	defer b.runtimeMu.Unlock()

	retryAt := b.blockedUntil
	if duration > 0 {
		candidate := at.Add(duration)
		if candidate.After(retryAt) {
			retryAt = candidate
			// Update memory before durable storage. If the write fails, every
			// entry point in this process still stays parked and the observer
			// receives PersistenceError so the supervisor cannot retry.
			b.blockedUntil = candidate
		}
	}
	if retryAt.IsZero() || b.runtimeDB == nil {
		return retryAt, nil
	}
	if _, err := b.runtimeDB.ExecContext(
		context.Background(),
		`UPDATE openmessage_whatsapp_runtime_state
		 SET blocked_until_ns = CASE
		     WHEN blocked_until_ns < ? THEN ?
		     ELSE blocked_until_ns
		 END
		 WHERE singleton = 1`,
		retryAt.UnixNano(),
		retryAt.UnixNano(),
	); err != nil {
		return retryAt, fmt.Errorf("persist WhatsApp temporary ban deadline: %w", err)
	}
	return retryAt, nil
}

// ObserveLifecycle installs the one active supervisor lifecycle observer and
// binds it to the current client generation. The returned removal function is
// idempotent with respect to replacement: it cannot clear a newer observer.
func (b *Bridge) ObserveLifecycle(callback func(LifecycleEvent)) func() {
	b.mu.Lock()
	b.nextObserverID++
	id := b.nextObserverID
	b.observation = lifecycleObservation{
		id:       id,
		callback: callback,
	}
	b.mu.Unlock()

	return func() {
		b.mu.Lock()
		if b.observation.id == id {
			b.observation = lifecycleObservation{}
		}
		b.mu.Unlock()
	}
}

// ObserveIngress installs the one active durable-ingress observer. The
// returned removal function cannot clear an observer that replaced it.
//
// The callback returns nil once the frame is durably committed (or the
// observer deliberately discards it, as a legacy-only sink does). A non-nil
// error means the frame was not committed and a later delivery can succeed;
// for a message, whatsmeow is then told the event was not handled, so it keeps
// the decrypted plaintext in its event buffer, sends no receipt, and the
// server redelivers it to a later generation. durable says whether the
// observer commits to a durable inbox; only then does a message that later
// finds no observer report not handled (see ingressOwned).
func (b *Bridge) ObserveIngress(callback func(IngressFrame) error, durable bool) func() {
	b.mu.Lock()
	b.nextIngressObserverID++
	id := b.nextIngressObserverID
	b.ingressObservation = ingressObservation{
		id:       id,
		callback: callback,
		durable:  durable,
	}
	b.ingressOwned = durable
	b.mu.Unlock()

	return func() {
		b.mu.Lock()
		if b.ingressObservation.id == id {
			b.ingressObservation = ingressObservation{}
		}
		b.mu.Unlock()
	}
}

// LogIngressError records an adapter-side append failure without feeding it
// back into the retained WhatsApp receive path.
func (b *Bridge) LogIngressError(err error, accountID string, generation uint64) {
	if err == nil {
		return
	}
	b.logger.Warn().
		Err(err).
		Str("account_id", strings.TrimSpace(accountID)).
		Uint64("generation", generation).
		Msg("Failed to append WhatsApp ingress frame")
}

func (b *Bridge) resetClientLocked() error {
	b.stopGroupSyncLocked()
	if b.client != nil {
		b.client.Disconnect()
		b.client = nil
	}
	if b.container != nil {
		if err := b.container.Close(); err != nil {
			b.logger.Warn().Err(err).Msg("Failed to close WhatsApp session store")
		}
		b.container = nil
	}
	err := b.initClientLocked()
	if err != nil {
		b.clientGeneration++
	}
	b.v2SessionEpoch = maxInt64(time.Now().UnixNano(), b.v2SessionEpoch+1)
	b.recentlyLeftGroups = make(map[string]time.Time)
	b.resetGroupEnrichStateLocked(b.clientGeneration)
	return err
}

func (b *Bridge) recoverPersistedSessionLocked() error {
	if err := b.initClientLocked(); err != nil {
		return err
	}
	if b.client == nil || b.client.Store == nil {
		return nil
	}
	if b.client.Store.Deleted {
		return b.resetClientLocked()
	}
	if b.client.Store.ID != nil {
		return nil
	}
	// A clean unpaired device must keep its identity for the active pairing
	// observation. Reset only when the database proves a paired identity was
	// persisted after this in-memory store was created.
	if deviceStore := b.pairedDeviceStoreLocked(); deviceStore != nil {
		return b.resetClientLocked()
	}
	return nil
}

func (b *Bridge) pairedDeviceStoreLocked() *wastore.Device {
	if b.client != nil && b.client.Store != nil && b.client.Store.ID != nil {
		return b.client.Store
	}
	if b.container == nil {
		return nil
	}
	deviceStore, err := b.container.GetFirstDevice(context.Background())
	if err != nil {
		b.logger.Debug().Err(err).Msg("Failed to inspect persisted WhatsApp session state")
		return nil
	}
	if deviceStore == nil || deviceStore.ID == nil {
		return nil
	}
	return deviceStore
}

func (b *Bridge) ConnectIfPaired() error {
	if err := b.temporaryBanError(time.Now()); err != nil {
		return err
	}
	b.mu.Lock()
	if err := b.recoverPersistedSessionLocked(); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.client == nil || clientIsConnected(b.client) || b.client.Store.ID == nil || b.pairing || b.connecting {
		b.mu.Unlock()
		return nil
	}
	cli := b.client
	b.lastError = ""
	b.connecting = true
	b.mu.Unlock()
	b.emitStatusChange()
	launchConnect(b, cli)
	return nil
}

func (b *Bridge) Connect() error {
	if err := b.temporaryBanError(time.Now()); err != nil {
		return err
	}
	b.mu.Lock()
	if err := b.recoverPersistedSessionLocked(); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.client == nil || clientIsConnected(b.client) || b.pairing || b.connecting {
		b.mu.Unlock()
		b.emitStatusChange()
		return nil
	}
	cli := b.client
	paired := cli.Store.ID != nil
	b.lastError = ""

	if !paired {
		qrChan, err := cli.GetQRChannel(context.Background())
		if err != nil {
			b.lastError = err.Error()
			b.mu.Unlock()
			b.emitStatusChange()
			return fmt.Errorf("start WhatsApp pairing: %w", err)
		}
		b.pairing = true
		b.connecting = true
		b.qr = QRSnapshot{}
		b.mu.Unlock()
		b.emitStatusChange()
		go b.consumeQR(qrChan)
		launchConnect(b, cli)
		return nil
	}

	b.connecting = true
	b.mu.Unlock()
	b.emitStatusChange()
	launchConnect(b, cli)
	return nil
}

// ConnectPaired synchronously starts one paired transport connection using the
// caller-owned context. It never launches a goroutine; the supervisor adapter
// is responsible for tracking the worker and joining it during Stop.
func (b *Bridge) ConnectPaired(ctx context.Context) error {
	if ctx == nil {
		return errors.New("connect WhatsApp: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.temporaryBanError(time.Now()); err != nil {
		return err
	}

	b.mu.Lock()
	if err := b.recoverPersistedSessionLocked(); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.client == nil || b.client.Store == nil || b.client.Store.ID == nil {
		b.mu.Unlock()
		return whatsmeow.ErrNotLoggedIn
	}
	if b.pairing || b.connecting {
		b.mu.Unlock()
		return errors.New("WhatsApp connection is already in progress")
	}
	if clientIsConnected(b.client) {
		b.mu.Unlock()
		return whatsmeow.ErrAlreadyConnected
	}
	cli := b.client
	b.connected = false
	b.connecting = true
	b.pairing = false
	b.lastError = ""
	b.mu.Unlock()
	b.emitStatusChange()

	if err := connectWithDetachedHandlers(ctx, cli); err != nil {
		b.finishConnectError(cli, err)
		return err
	}
	return nil
}

// PrepareQRPairing installs whatsmeow's QR listener before the pairing
// transport is connected. It changes only pairing status and never calls
// Connect; ConnectPairing is the sole synchronous network entry point.
func (b *Bridge) PrepareQRPairing(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	if ctx == nil {
		return nil, errors.New("prepare WhatsApp QR pairing: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.temporaryBanError(time.Now()); err != nil {
		return nil, err
	}

	b.mu.Lock()
	if err := b.recoverPersistedSessionLocked(); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	if b.client == nil || b.client.Store == nil {
		b.mu.Unlock()
		return nil, errors.New("WhatsApp client unavailable")
	}
	if b.client.Store.ID != nil {
		b.mu.Unlock()
		return nil, errors.New("WhatsApp is already paired")
	}
	if b.pairing || b.connecting || clientIsConnected(b.client) {
		b.mu.Unlock()
		return nil, errors.New("WhatsApp pairing is already in progress")
	}
	qrChan, err := b.client.GetQRChannel(ctx)
	if err != nil {
		b.lastError = err.Error()
		b.mu.Unlock()
		b.emitStatusChange()
		return nil, fmt.Errorf("start WhatsApp pairing: %w", err)
	}
	b.pairing = true
	b.connecting = true
	b.lastError = ""
	b.qr = QRSnapshot{}
	b.mu.Unlock()
	b.emitStatusChange()
	return qrChan, nil
}

// ConnectPairing synchronously connects a pairing transport prepared by
// PrepareQRPairing. PairPhoneContext performs the equivalent preparation for
// phone-code pairing itself.
func (b *Bridge) ConnectPairing(ctx context.Context) error {
	if ctx == nil {
		return errors.New("connect WhatsApp pairing transport: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.temporaryBanError(time.Now()); err != nil {
		return err
	}

	b.mu.RLock()
	cli := b.client
	pairing := b.pairing
	paired := cli != nil && cli.Store != nil && cli.Store.ID != nil
	b.mu.RUnlock()
	if cli == nil {
		return errors.New("WhatsApp client unavailable")
	}
	if paired {
		return errors.New("WhatsApp is already paired")
	}
	if !pairing {
		return errors.New("WhatsApp pairing was not prepared")
	}
	if clientIsConnected(cli) {
		return whatsmeow.ErrAlreadyConnected
	}
	if err := connectClientContext(ctx, cli); err != nil {
		b.finishConnectError(cli, err)
		return err
	}
	return nil
}

func (b *Bridge) finishConnectError(cli *whatsmeow.Client, err error) {
	b.logger.Warn().Err(err).Msg("WhatsApp connect failed")
	b.mu.Lock()
	if b.client == cli {
		b.connected = false
		b.connecting = false
		b.lastError = err.Error()
		if b.client.Store == nil || b.client.Store.ID == nil {
			b.pairing = false
		}
	}
	b.mu.Unlock()
	b.emitStatusChange()
}

// ApplyQRItem updates the unchanged legacy QR/status projection for one item
// consumed by the supervisor-owned pairing worker.
func (b *Bridge) ApplyQRItem(item whatsmeow.QRChannelItem) QRSnapshot {
	now := time.Now()
	snap := QRSnapshot{
		Event:     item.Event,
		UpdatedAt: now.UnixMilli(),
	}
	if item.Timeout > 0 {
		snap.ExpiresAt = now.Add(item.Timeout).UnixMilli()
	}
	if item.Error != nil {
		snap.Error = item.Error.Error()
	}
	if item.Event == whatsmeow.QRChannelEventCode {
		snap.Code = item.Code
	}

	b.mu.Lock()
	switch item.Event {
	case whatsmeow.QRChannelEventCode:
		b.qr = snap
	default:
		b.qr = snap
		b.pairing = false
		b.connecting = false
		if snap.Error != "" {
			b.lastError = snap.Error
		} else if item.Event != whatsmeow.QRChannelSuccess.Event {
			b.lastError = item.Event
		}
	}
	b.mu.Unlock()
	b.emitStatusChange()
	return snap
}

// DisconnectTransport disconnects only the current socket. It deliberately
// leaves the session database and a still-unpaired pairing affordance intact.
func (b *Bridge) DisconnectTransport() {
	b.mu.RLock()
	cli := b.client
	b.mu.RUnlock()
	if cli != nil {
		cli.Disconnect()
	}
	b.mu.Lock()
	if b.client == cli {
		b.connected = false
		b.connecting = false
		if cli == nil || cli.Store == nil || cli.Store.ID != nil {
			b.pairing = false
		}
		b.stopGroupSyncLocked()
	}
	b.mu.Unlock()
	b.emitStatusChange()
}

// ProbeKeepAlive performs a real WhatsApp websocket keepalive IQ and waits for
// the server response. No cached boolean is treated as liveness evidence.
func (b *Bridge) ProbeKeepAlive(ctx context.Context) error {
	if ctx == nil {
		return errors.New("probe WhatsApp: nil context")
	}
	b.mu.RLock()
	cli := b.client
	paired := cli != nil && cli.Store != nil && cli.Store.ID != nil
	b.mu.RUnlock()
	if !paired {
		return whatsmeow.ErrNotLoggedIn
	}
	ok, shouldContinue := sendClientKeepAlive(ctx, cli)
	if ok {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !shouldContinue {
		return errors.New("WhatsApp keepalive stopped because the transport ended")
	}
	return errors.New("WhatsApp keepalive timed out")
}

func (b *Bridge) PairedAccount() AccountInfo {
	b.mu.RLock()
	defer b.mu.RUnlock()
	deviceStore := b.pairedDeviceStoreLocked()
	if deviceStore == nil {
		return AccountInfo{}
	}
	return AccountInfo{
		Paired:   true,
		JID:      deviceStore.ID.String(),
		PushName: strings.TrimSpace(deviceStore.PushName),
	}
}

// pairPhoneDisplayName is the linked-device name sent during phone pairing.
// WhatsApp's server validates this against a `Browser (OS)` allowlist and
// returns "400 bad-request" for anything it doesn't recognize (e.g. a product
// name like "OpenMessage"), so it must be a real browser/OS pair. It matches
// PairClientChrome below and is what shows on the phone's linked-devices list.
const pairPhoneDisplayName = "Chrome (macOS)"

// PairPhone begins phone-number pairing: it connects the unpaired client and
// asks WhatsApp for an 8-character linking code the user types into their phone
// (WhatsApp > Linked devices > "Link with phone number instead"). Unlike the QR
// flow this has no ~2-minute scan window and needs no camera, so it survives
// coordination delays and can be driven from a text surface. Pairing completes
// over the same connection through the normal PairSuccess -> Connected events.
// phone must be in international format (a leading + is fine; it is stripped).
func (b *Bridge) PairPhone(phone string) (string, error) {
	if err := b.temporaryBanError(time.Now()); err != nil {
		return "", err
	}
	b.mu.Lock()
	if err := b.recoverPersistedSessionLocked(); err != nil {
		b.mu.Unlock()
		return "", err
	}
	if b.client == nil {
		b.mu.Unlock()
		return "", fmt.Errorf("WhatsApp client unavailable")
	}
	if b.client.Store.ID != nil {
		b.mu.Unlock()
		return "", fmt.Errorf("WhatsApp is already paired")
	}
	if b.pairing || b.connecting {
		b.mu.Unlock()
		return "", errors.New("WhatsApp pairing is already in progress")
	}
	cli := b.client
	needConnect := !clientIsConnected(cli)
	b.lastError = ""
	b.pairing = true
	b.connecting = true
	b.qr = QRSnapshot{}
	b.mu.Unlock()
	b.emitStatusChange()

	clearPairingState := func(msg string) {
		b.mu.Lock()
		if b.client == cli {
			b.pairing = false
			b.connecting = false
			b.lastError = msg
		}
		b.mu.Unlock()
		b.emitStatusChange()
	}

	if needConnect {
		if err := connectClient(cli); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			clearPairingState(err.Error())
			return "", fmt.Errorf("connect WhatsApp: %w", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code, err := cli.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, pairPhoneDisplayName)
	if err != nil {
		clearPairingState(err.Error())
		return "", fmt.Errorf("request WhatsApp pairing code: %w", err)
	}
	// Leave pairing=true: handlePairSuccess / handleConnected clear it once the
	// user enters the code on their phone.
	return code, nil
}

// PairPhoneContext is the cancelable supervisor-owned phone-code path. The
// legacy PairPhone method above intentionally retains its concrete protocol
// call for the F7 compatibility contract.
func (b *Bridge) PairPhoneContext(ctx context.Context, phone string) (string, error) {
	if ctx == nil {
		return "", errors.New("pair WhatsApp phone: nil context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := b.temporaryBanError(time.Now()); err != nil {
		return "", err
	}

	b.mu.Lock()
	if err := b.recoverPersistedSessionLocked(); err != nil {
		b.mu.Unlock()
		return "", err
	}
	if b.client == nil || b.client.Store == nil {
		b.mu.Unlock()
		return "", errors.New("WhatsApp client unavailable")
	}
	if b.client.Store.ID != nil {
		b.mu.Unlock()
		return "", errors.New("WhatsApp is already paired")
	}
	if b.pairing || b.connecting {
		b.mu.Unlock()
		return "", errors.New("WhatsApp pairing is already in progress")
	}
	cli := b.client
	needConnect := !clientIsConnected(cli)
	b.lastError = ""
	b.pairing = true
	b.connecting = true
	b.qr = QRSnapshot{}
	b.mu.Unlock()
	b.emitStatusChange()

	clearPairingState := func(message string) {
		b.mu.Lock()
		if b.client == cli {
			b.pairing = false
			b.connecting = false
			b.lastError = message
		}
		b.mu.Unlock()
		b.emitStatusChange()
	}

	if needConnect {
		if err := connectClientContext(ctx, cli); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			clearPairingState(err.Error())
			return "", fmt.Errorf("connect WhatsApp: %w", err)
		}
	}

	pairCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	code, err := cli.PairPhone(pairCtx, phone, true, whatsmeow.PairClientChrome, pairPhoneDisplayName)
	if err != nil {
		clearPairingState(err.Error())
		return "", fmt.Errorf("request WhatsApp pairing code: %w", err)
	}
	return code, nil
}

func (b *Bridge) runConnect(cli *whatsmeow.Client) {
	if err := connectClient(cli); err != nil {
		b.logger.Warn().Err(err).Msg("WhatsApp connect failed")
		b.mu.Lock()
		if b.client == cli {
			b.connecting = false
			b.lastError = err.Error()
			if b.client.Store.ID == nil {
				b.pairing = false
			}
		}
		b.mu.Unlock()
		b.emitStatusChange()
	}
}

func (b *Bridge) consumeQR(ch <-chan whatsmeow.QRChannelItem) {
	for item := range ch {
		b.ApplyQRItem(item)
	}
}

func (b *Bridge) Unpair() error {
	b.mu.Lock()
	if b.closed {
		pending := b.snapshotGroupSyncTasks()
		b.mu.Unlock()
		waitGroupSyncTasks(pending)
		return errors.New("WhatsApp bridge is closed")
	}
	// Stop admitting new group sync tasks, cancel the active sync context, and
	// wait for in-flight workers to exit before logout/store deletion can mutate cli.Store.
	b.groupSyncPaused++
	pauseReleased := false
	defer func() {
		if pauseReleased {
			return
		}
		b.mu.Lock()
		if b.groupSyncPaused > 0 {
			b.groupSyncPaused--
		}
		b.mu.Unlock()
	}()
	b.stopGroupSyncLocked()
	pending := b.snapshotGroupSyncTasks()
	cli := b.client
	b.mu.Unlock()

	waitGroupSyncTasks(pending)

	if cli != nil && cli.Store != nil && cli.Store.ID != nil {
		remoteCtx, cancelRemote := context.WithTimeout(context.Background(), unpairRemoteTimeout)
		connected := clientIsConnected(cli)
		if !connected {
			err := connectClientContext(remoteCtx, cli)
			if err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
				b.logger.Warn().Err(err).Msg("WhatsApp reconnect for logout failed; clearing local session anyway")
			} else {
				connected = true
			}
		}
		if connected {
			if err := logoutClient(remoteCtx, cli); err != nil {
				b.logger.Warn().Err(err).Msg("WhatsApp logout failed; clearing local session anyway")
			}
		}
		cancelRemote()

		// Logout clears the device store after the server confirms the unlink.
		// If reconnect or logout failed, force the documented local fallback so
		// callers can still re-pair without retaining stale credentials.
		if cli.Store.ID != nil {
			cli.Disconnect()
			storeCtx, cancelStore := context.WithTimeout(context.Background(), unpairStoreTimeout)
			if err := deleteClientStore(storeCtx, cli); err != nil {
				b.logger.Warn().Err(err).Msg("Failed to clear WhatsApp session store")
			}
			cancelStore()
		}
	}

	b.mu.Lock()
	if b.groupSyncPaused > 0 {
		b.groupSyncPaused--
	}
	pauseReleased = true
	if b.closed {
		rem := b.snapshotGroupSyncTasks()
		b.mu.Unlock()
		waitGroupSyncTasks(rem)
		return errors.New("WhatsApp bridge is closed")
	}
	b.connected = false
	b.connecting = false
	b.pairing = false
	b.loggedOut = false
	b.lastError = ""
	b.qr = QRSnapshot{}
	clear(b.pendingUndecryptableBackfill)
	clear(b.undecryptableBackfillSeen)
	err := b.resetClientLocked()
	rem := b.snapshotGroupSyncTasks()
	b.mu.Unlock()
	waitGroupSyncTasks(rem)
	b.clearUndecryptableBackfillDB()
	b.emitStatusChange()
	if err != nil {
		return fmt.Errorf("reset WhatsApp bridge: %w", err)
	}
	return nil
}

func (b *Bridge) Status() StatusSnapshot {
	b.mu.RLock()
	defer b.mu.RUnlock()

	status := StatusSnapshot{
		Connected:  b.connected && clientIsConnected(b.client),
		Connecting: b.connecting,
		Pairing:    b.pairing,
		LoggedOut:  b.loggedOut,
		LastError:  b.lastError,
	}
	if deviceStore := b.pairedDeviceStoreLocked(); deviceStore != nil {
		status.Paired = true
		status.AccountJID = deviceStore.ID.String()
		status.PushName = strings.TrimSpace(deviceStore.PushName)
	}
	status.QRAvailable = b.qr.Code != ""
	status.QREvent = b.qr.Event
	status.QRUpdatedAt = b.qr.UpdatedAt
	return status
}

func (b *Bridge) ensureSendClient() (*whatsmeow.Client, error) {
	if cli := b.currentSendClient(); cli != nil {
		return cli, nil
	}
	err := whatsmeow.ErrNotConnected
	b.reportConnectionError(err)
	return nil, err
}

func (b *Bridge) currentSendClient() *whatsmeow.Client {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.client == nil || !b.connected || !clientIsConnected(b.client) {
		return nil
	}
	return b.client
}

// ShouldReconnect reports whether an operation failure means the active
// transport generation must be retired. It never performs the reconnect.
func ShouldReconnect(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, whatsmeow.ErrNotConnected) ||
		errors.Is(err, whatsmeow.ErrNotLoggedIn) ||
		errors.Is(err, whatsmeow.ErrMessageTimedOut) ||
		errors.Is(err, wastore.ErrDeviceDeleted) {
		return true
	}
	var disconnected *whatsmeow.DisconnectedError
	if errors.As(err, &disconnected) {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "connection closed") ||
		strings.Contains(msg, "websocket") ||
		strings.Contains(msg, "not connected")
}

func shouldReconnectWhatsAppSend(err error) bool { return ShouldReconnect(err) }

func (b *Bridge) reportConnectionError(err error) {
	if err != nil && ShouldReconnect(err) && b.callbacks.OnConnectionError != nil {
		b.callbacks.OnConnectionError(err)
	}
}

func (b *Bridge) QRCode() (QRSnapshot, error) {
	b.mu.RLock()
	snap := b.qr
	b.mu.RUnlock()
	if snap.Code == "" {
		return snap, fmt.Errorf("no active WhatsApp QR code")
	}
	code, err := qr.Encode(snap.Code, qr.M)
	if err != nil {
		return QRSnapshot{}, fmt.Errorf("encode WhatsApp QR: %w", err)
	}
	snap.PNGDataURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG())
	return snap, nil
}

func (b *Bridge) UsesLiveSession() bool {
	status := b.Status()
	return status.Paired || status.Connected || status.Pairing
}

func (b *Bridge) Close() error {
	b.mu.Lock()
	b.closed = true
	b.clientGeneration++
	b.stopGroupSyncLocked()
	if b.client != nil {
		b.client.Disconnect()
		b.client = nil
	}
	b.connected = false
	b.connecting = false
	b.pairing = false
	var errs []error
	if b.container != nil {
		errs = append(errs, b.container.Close())
		b.container = nil
	}
	b.observation = lifecycleObservation{}
	b.resetGroupEnrichStateLocked(b.clientGeneration)
	pending := b.snapshotGroupSyncTasks()
	b.mu.Unlock()

	waitGroupSyncTasks(pending)

	b.runtimeMu.Lock()
	if b.runtimeDB != nil {
		errs = append(errs, b.runtimeDB.Close())
		b.runtimeDB = nil
	}
	b.runtimeMu.Unlock()
	return errors.Join(errs...)
}

type sendTextResult struct {
	remoteID  string
	timestamp time.Time
	client    *whatsmeow.Client
	body      string
	replyToID string
}

// SendTextRequest sends text with a stable caller-owned request ID and returns
// the transport identity used by the v2 dispatch path.
func (b *Bridge) SendTextRequest(conversationID, body, replyToID, requestID string) (remoteID string, ts time.Time, err error) {
	result, err := b.sendTextRequest(
		conversationID,
		body,
		replyToID,
		deriveWebMessageID(requestID),
		true,
	)
	if err != nil {
		return "", time.Time{}, err
	}
	return result.remoteID, result.timestamp, nil
}

func (b *Bridge) SendText(conversationID, body, replyToID string) (*db.Message, error) {
	return b.SendTextWithID(conversationID, body, replyToID, "")
}

// SendTextWithID sends a WhatsApp text message using a caller-supplied Web
// transport message ID when requestID is non-empty, or generates one before
// wire dispatch when requestID is empty.
func (b *Bridge) SendTextWithID(conversationID, body, replyToID, requestID string) (*db.Message, error) {
	if err := b.checkReplyConversation(conversationID, replyToID); err != nil {
		return nil, err
	}
	result, err := b.sendTextRequest(conversationID, body, replyToID, watypes.MessageID(strings.TrimSpace(requestID)), true)
	if err != nil {
		return nil, err
	}

	senderName := "Me"
	senderNumber := ""
	if result.client.Store != nil {
		if push := strings.TrimSpace(result.client.Store.PushName); push != "" {
			senderName = push
		}
		if result.client.Store.ID != nil {
			senderNumber = jidToPhone(*result.client.Store.ID)
		}
	}

	if b.store != nil {
		b.clearUnreadAfterOutgoingSend(conversationID, result.timestamp.UnixMilli())
	}

	return &db.Message{
		MessageID:      "whatsapp:" + result.remoteID,
		ConversationID: conversationID,
		SenderName:     senderName,
		SenderNumber:   senderNumber,
		Body:           result.body,
		TimestampMS:    result.timestamp.UnixMilli(),
		Status:         "sent",
		IsFromMe:       true,
		ReplyToID:      result.replyToID,
		SourcePlatform: "whatsapp",
		SourceID:       result.remoteID,
	}, nil
}

func (b *Bridge) sendTextRequest(conversationID, body, replyToID string, requestID watypes.MessageID, markPreDispatch bool) (sendTextResult, error) {
	body = strings.TrimSpace(body)
	if conversationID == "" || body == "" {
		return sendTextResult{}, markSendNotDispatched(errors.New("conversation_id and body are required"), markPreDispatch)
	}
	replyToID = normalizeReplyToID(replyToID)

	chatJID, err := parseConversationJID(conversationID)
	if err != nil {
		return sendTextResult{}, markSendNotDispatched(err, markPreDispatch)
	}

	cli, err := b.ensureSendClient()
	if err != nil {
		return sendTextResult{}, markSendNotDispatched(err, markPreDispatch)
	}

	if requestID == "" {
		requestID = cli.GenerateMessageID()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	resp, err := sendTextMessage(cli, ctx, chatJID, outgoingTextMessage(body, replyToID), whatsmeow.SendRequestExtra{
		ID: requestID,
	})
	if err != nil {
		b.reportConnectionError(err)
		return sendTextResult{}, MarkSendDispatched(string(requestID), fmt.Errorf("send WhatsApp message: %w", err))
	}

	acceptedAt := time.Now()
	if !resp.Timestamp.IsZero() {
		acceptedAt = resp.Timestamp
	}
	messageID := string(resp.ID)
	if messageID == "" {
		messageID = string(requestID)
	}

	return sendTextResult{
		remoteID:  messageID,
		timestamp: acceptedAt,
		client:    cli,
		body:      body,
		replyToID: replyToID,
	}, nil
}

type sendMediaResult struct {
	remoteID  string
	timestamp time.Time
	upload    whatsmeow.UploadResponse
	client    *whatsmeow.Client
	caption   string
	replyToID string
	mime      string
	isGIF     bool
}

func storedWhatsAppGIFMIME(rawMIME string) string {
	trimmed := strings.TrimSpace(rawMIME)
	if trimmed == "" {
		return "video/mp4; gif=1"
	}
	if strings.Contains(strings.ToLower(trimmed), "gif=1") {
		return trimmed
	}
	return trimmed + "; gif=1"
}

// SendMediaRequest sends media with a stable caller-owned request ID and
// returns the transport identity used by the v2 dispatch path.
func (b *Bridge) SendMediaRequest(conversationID string, data []byte, filename, mime, caption, replyToID, requestID string) (remoteID string, ts time.Time, err error) {
	return b.SendMediaRequestContext(context.Background(), conversationID, data, filename, mime, caption, replyToID, requestID)
}

// SendMediaRequestContext sends media with a stable caller-owned request ID
// under caller cancellation/deadline control.
func (b *Bridge) SendMediaRequestContext(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID, requestID string) (remoteID string, ts time.Time, err error) {
	result, err := b.sendMediaRequest(
		ctx,
		conversationID,
		data,
		filename,
		mime,
		caption,
		replyToID,
		deriveWebMessageID(requestID),
		true,
	)
	if err != nil {
		return "", time.Time{}, err
	}
	return result.remoteID, result.timestamp, nil
}

func (b *Bridge) SendMedia(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
	return b.SendMediaContext(context.Background(), conversationID, data, filename, mime, caption, replyToID)
}

func (b *Bridge) SendMediaContext(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
	return b.SendMediaContextWithID(ctx, conversationID, data, filename, mime, caption, replyToID, "")
}

// SendMediaContextWithID sends WhatsApp media using a caller-supplied Web
// transport message ID when requestID is non-empty, or generates one before
// wire dispatch when requestID is empty.
func (b *Bridge) SendMediaContextWithID(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID, requestID string) (*db.Message, error) {
	if err := b.checkReplyConversation(conversationID, replyToID); err != nil {
		return nil, err
	}
	result, err := b.sendMediaRequest(ctx, conversationID, data, filename, mime, caption, replyToID, watypes.MessageID(strings.TrimSpace(requestID)), true)
	if err != nil {
		return nil, err
	}
	senderName := "Me"
	senderNumber := ""
	if result.client.Store != nil {
		if push := strings.TrimSpace(result.client.Store.PushName); push != "" {
			senderName = push
		}
		if result.client.Store.ID != nil {
			senderNumber = jidToPhone(*result.client.Store.ID)
		}
	}
	storedMIME := result.mime
	if result.isGIF {
		storedMIME = storedWhatsAppGIFMIME(result.mime)
	}

	if b.store != nil {
		b.clearUnreadAfterOutgoingSend(conversationID, result.timestamp.UnixMilli())
	}

	return &db.Message{
		MessageID:      "whatsapp:" + result.remoteID,
		ConversationID: conversationID,
		SenderName:     senderName,
		SenderNumber:   senderNumber,
		Body:           result.caption,
		TimestampMS:    result.timestamp.UnixMilli(),
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        encodeStoredMediaRef(storedMediaRefFromUpload(result.upload)),
		MimeType:       storedMIME,
		DecryptionKey:  encodeBytes(result.upload.MediaKey),
		ReplyToID:      result.replyToID,
		SourcePlatform: "whatsapp",
		SourceID:       result.remoteID,
	}, nil
}

func (b *Bridge) sendMediaRequest(parentCtx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID string, requestID watypes.MessageID, markPreDispatch bool) (sendMediaResult, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := parentCtx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			err = markMediaCanceledPreDispatch(err)
		}
		return sendMediaResult{}, markSendNotDispatched(err, markPreDispatch)
	}
	if conversationID == "" || len(data) == 0 {
		return sendMediaResult{}, markSendNotDispatched(errors.New("conversation_id and file are required"), markPreDispatch)
	}
	caption = strings.TrimSpace(caption)
	replyToID = normalizeReplyToID(replyToID)
	chatJID, err := parseConversationJID(conversationID)
	if err != nil {
		return sendMediaResult{}, markSendNotDispatched(err, markPreDispatch)
	}
	isGIF := isWhatsAppGIFInput(mime, data)
	var mediaType whatsmeow.MediaType
	if isGIF {
		mediaType = whatsmeow.MediaVideo
	} else {
		mediaType, err = mediaTypeForMIME(mime)
		if err != nil {
			return sendMediaResult{}, markSendNotDispatched(err, markPreDispatch)
		}
	}

	cli, err := b.ensureSendClient()
	if err != nil {
		return sendMediaResult{}, markSendNotDispatched(err, markPreDispatch)
	}

	uploadData := data
	actualMIME := mime
	var preparedGIF preparedWhatsAppGIF
	if isGIF {
		preparedGIF, err = transcodeGIFToWhatsAppMP4(parentCtx, data, mime)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				err = markMediaCanceledPreDispatch(err)
			} else if errors.Is(err, context.DeadlineExceeded) && parentCtx.Err() == nil {
				err = fmt.Errorf("%w: GIF transcoding exceeded %s timeout", ErrMediaUnsupported, whatsappGIFTranscodeTimeout)
			}
			return sendMediaResult{}, markSendNotDispatched(err, markPreDispatch)
		}
		uploadData = preparedGIF.mp4Data
		actualMIME = "video/mp4"
	}
	if err := parentCtx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			err = markMediaCanceledPreDispatch(err)
		}
		return sendMediaResult{}, markSendNotDispatched(err, markPreDispatch)
	}

	uploadCtx, cancelUpload := context.WithTimeout(parentCtx, 90*time.Second)
	defer cancelUpload()

	upload, err := uploadMedia(cli, uploadCtx, uploadData, mediaType)
	if err != nil {
		b.reportConnectionError(err)
		wrapped := fmt.Errorf("upload WhatsApp media: %w", err)
		if errors.Is(err, context.Canceled) {
			wrapped = markMediaCanceledPreDispatch(wrapped)
		}
		return sendMediaResult{}, markSendNotDispatched(wrapped, markPreDispatch)
	}
	if err := parentCtx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			err = markMediaCanceledPreDispatch(err)
		}
		return sendMediaResult{}, markSendNotDispatched(err, markPreDispatch)
	}
	if requestID == "" {
		requestID = cli.GenerateMessageID()
	}
	sendCtx, cancelSend := context.WithTimeout(parentCtx, 45*time.Second)
	defer cancelSend()

	var wireMsg *waE2E.Message
	if isGIF {
		wireMsg = outgoingGIFMessage(upload, preparedGIF, caption, replyToID)
	} else {
		wireMsg = outgoingMediaMessage(upload, actualMIME, filename, mediaType, caption, replyToID)
	}
	resp, err := sendTextMessage(cli, sendCtx, chatJID, wireMsg, whatsmeow.SendRequestExtra{
		ID: requestID,
	})
	if err != nil {
		b.reportConnectionError(err)
		return sendMediaResult{}, MarkSendDispatched(string(requestID), fmt.Errorf("send WhatsApp media: %w", err))
	}

	acceptedAt := time.Now()
	if !resp.Timestamp.IsZero() {
		acceptedAt = resp.Timestamp
	}
	messageID := string(resp.ID)
	if messageID == "" {
		messageID = string(requestID)
	}

	return sendMediaResult{
		remoteID:  messageID,
		timestamp: acceptedAt,
		upload:    upload,
		client:    cli,
		caption:   caption,
		replyToID: replyToID,
		mime:      actualMIME,
		isGIF:     isGIF,
	}, nil
}

// NewWebMessageID allocates a fresh random WhatsApp Web transport message ID
// ("3EB0" + 9 random uppercase hex bytes).
func NewWebMessageID() (string, error) {
	var raw [9]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate WhatsApp message ID: %w", err)
	}
	return whatsmeow.WebMessageIDPrefix + strings.ToUpper(hex.EncodeToString(raw[:])), nil
}

// MessageIDForRequest returns the WhatsApp ID of a message this account sent
// under an outbox request ID. The send derives its ID the same way, so it is
// known even when the send's outcome isn't.
func MessageIDForRequest(requestID string) string {
	return string(deriveWebMessageID(requestID))
}

func deriveWebMessageID(requestID string) watypes.MessageID {
	digest := sha256.Sum256([]byte(requestID))
	return whatsmeow.WebMessageIDPrefix + strings.ToUpper(hex.EncodeToString(digest[:9]))
}

type sendNotDispatchedError struct {
	cause error
}

func markSendNotDispatched(err error, mark bool) error {
	if !mark || err == nil || errors.Is(err, ErrSendNotDispatched) {
		return err
	}
	return sendNotDispatchedError{cause: err}
}

func (e sendNotDispatchedError) Error() string { return e.cause.Error() }

func (e sendNotDispatchedError) Unwrap() error { return e.cause }

func (e sendNotDispatchedError) Is(target error) bool {
	return target == ErrSendNotDispatched
}

type sendDispatchedError struct {
	messageID string
	cause     error
}

// MarkSendDispatched attaches the transport request ID ("whatsapp:<requestID>")
// to an error from a WhatsApp send that was already dispatched on the wire.
func MarkSendDispatched(requestID string, cause error) error {
	if cause == nil || requestID == "" {
		return cause
	}
	return sendDispatchedError{
		messageID: "whatsapp:" + requestID,
		cause:     cause,
	}
}

func (e sendDispatchedError) Error() string { return e.cause.Error() }

func (e sendDispatchedError) Unwrap() error { return e.cause }

// DispatchedMessageID returns the local message ID ("whatsapp:<requestID>")
// when err came from a WhatsApp send that was already dispatched on the wire.
func DispatchedMessageID(err error) string {
	var dispatched sendDispatchedError
	if errors.As(err, &dispatched) {
		return dispatched.messageID
	}
	return ""
}

type preDispatchCancelError struct {
	cause error
}

func markMediaCanceledPreDispatch(err error) error {
	if err == nil || errors.Is(err, ErrMediaCanceledPreDispatch) {
		return err
	}
	return preDispatchCancelError{cause: err}
}

func (e preDispatchCancelError) Error() string { return e.cause.Error() }

func (e preDispatchCancelError) Unwrap() error { return e.cause }

func (e preDispatchCancelError) Is(target error) bool {
	return target == ErrMediaCanceledPreDispatch
}

// ErrReadReceiptSenderUnknown reports a read receipt for group messages whose
// stored sender is neither a user's JID nor a phone number (storedSenderJID).
// WhatsApp names the messages a group receipt covers by their sender as well
// as their IDs: whatsmeow's MarkRead puts the sender in the receipt's
// participant attribute, and its documentation requires one in a group. The
// receipt is not sent.
var ErrReadReceiptSenderUnknown = errors.New("whatsapp read receipt sender is not a user's JID or phone number")

// ErrReadReceiptClientChanged reports that the WhatsApp client that received
// the message is no longer the active client on the bridge.
var ErrReadReceiptClientChanged = errors.New("whatsapp read receipt client is no longer current")

// readReceiptAddressingTimeout bounds the group fetch a read receipt's
// addressing lookup makes when whatsmeow's cache does not hold the group, so
// an unanswered query leaves the receipt most of its deadline to go out naming
// the stored sender. It does not bound the wait for whatsmeow's group cache
// lock, which another caller holds across its own fetch.
var readReceiptAddressingTimeout = 10 * time.Second

// MarkReadRequest sends read receipts from v2 request data without loading
// locally stored messages. senderID is the stored sender of every message in
// messageIDs, since whatsmeow's MarkRead names one sender for all the messages
// a receipt covers. In a group it is named in the form the messages arrived
// with, the form whatsmeow's own delivery receipt for them named
// (groupSenderParticipant): a stored LID as stored, and a stored phone number
// as its LID when the group addresses members by LID. A group receipt whose
// stored sender is neither a user's JID nor a phone number is refused before
// anything is sent. An empty sender is sent as no participant, as before:
// this account's own messages are stored with no sender. MarkRead sends no
// participant in a 1:1 chat either way; in other chats an unparseable sender
// is left out, as a missing one is.
func (b *Bridge) MarkReadRequest(conversationID string, messageIDs []string, senderID string, readAt time.Time) error {
	return b.MarkReadRequestContext(context.Background(), conversationID, messageIDs, senderID, readAt)
}

// MarkReadRequestContext is MarkReadRequest bound to caller ctx so opt-out or
// request cancellation aborts in-flight group addressing and transport calls.
func (b *Bridge) MarkReadRequestContext(ctx context.Context, conversationID string, messageIDs []string, senderID string, readAt time.Time) error {
	chatJID, ids, senderJID, err := b.validateMarkReadRequest(ctx, conversationID, messageIDs, senderID, b.normalizeConversationJID)
	if err != nil {
		return err
	}
	cli, err := b.ensureSendClient()
	if err != nil {
		return markSendNotDispatched(err, true)
	}
	return b.sendMarkReadWithClient(ctx, cli, chatJID, ids, senderJID, readAt)
}

// MarkReadWithClient sends read receipts strictly through client and only when
// client is still the current WhatsApp client on b. Unlike MarkReadRequest, it
// uses canonicalJID without merging conversation records in b.store.
func (b *Bridge) MarkReadWithClient(ctx context.Context, client *whatsmeow.Client, conversationID string, messageIDs []string, senderID string, readAt time.Time) error {
	chatJID, ids, senderJID, err := b.validateMarkReadRequest(ctx, conversationID, messageIDs, senderID, b.canonicalJID)
	if err != nil {
		return err
	}
	b.mu.RLock()
	current := b.client
	connected := b.connected
	b.mu.RUnlock()
	if client == nil || current != client {
		return markSendNotDispatched(ErrReadReceiptClientChanged, true)
	}
	if !connected || !clientIsConnected(client) {
		return markSendNotDispatched(whatsmeow.ErrNotConnected, true)
	}
	return b.sendMarkReadWithClient(ctx, client, chatJID, ids, senderJID, readAt)
}

func (b *Bridge) validateMarkReadRequest(ctx context.Context, conversationID string, messageIDs []string, senderID string, resolveChat func(watypes.JID) watypes.JID) (watypes.JID, []watypes.MessageID, watypes.JID, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return watypes.EmptyJID, nil, watypes.EmptyJID, markSendNotDispatched(err, true)
	}
	if len(messageIDs) == 0 {
		return watypes.EmptyJID, nil, watypes.EmptyJID, markSendNotDispatched(errors.New("at least one WhatsApp message ID is required"), true)
	}

	chatJID, err := parseConversationJID(conversationID)
	if err != nil {
		return watypes.EmptyJID, nil, watypes.EmptyJID, markSendNotDispatched(err, true)
	}
	if resolveChat != nil {
		chatJID = resolveChat(chatJID)
	}

	ids := make([]watypes.MessageID, len(messageIDs))
	for i, messageID := range messageIDs {
		ids[i] = watypes.MessageID(messageID)
	}
	senderJID, named := storedSenderJID(senderID)
	if !named && strings.TrimSpace(senderID) != "" && chatJID.Server == watypes.GroupServer {
		return watypes.EmptyJID, nil, watypes.EmptyJID, markSendNotDispatched(ErrReadReceiptSenderUnknown, true)
	}
	return chatJID, ids, senderJID, nil
}

func (b *Bridge) sendMarkReadWithClient(ctx context.Context, cli *whatsmeow.Client, chatJID watypes.JID, ids []watypes.MessageID, senderJID watypes.JID, readAt time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	lookupCtx, cancelLookup := context.WithTimeout(opCtx, readReceiptAddressingTimeout)
	senderJID = b.groupSenderParticipant(cli, lookupCtx, chatJID, senderJID)
	cancelLookup()
	if err := opCtx.Err(); err != nil {
		return markSendNotDispatched(err, true)
	}
	if err := markReadMessages(cli, opCtx, ids, readAt, chatJID, senderJID); err != nil {
		b.reportConnectionError(err)
		return fmt.Errorf("mark WhatsApp messages read: %w", err)
	}
	return nil
}

// ErrReactionTargetAuthorUnknown reports a reaction to an incoming group
// message stored with no sender. WhatsApp names a group message by its sender
// as well as its ID, and whatsmeow reads an empty sender as this account, so
// the reaction would address a message of this account's that does not exist.
// It is not sent.
var ErrReactionTargetAuthorUnknown = errors.New("whatsapp reaction target author is unavailable")

// SendReactionRequest sends a reaction from the v2 request data without
// loading or updating the locally stored target message. targetOutgoing says
// the target is this account's own message. It returns the reaction's own
// sender timestamp (milliseconds), the time WhatsApp and the ingest path
// record for it, so a confirmation and a later change from the phone compare
// on the same clock.
func (b *Bridge) SendReactionRequest(conversationID, targetRemoteID, targetAuthorID string, targetOutgoing bool, emoji, action, requestID string) (time.Time, error) {
	chatJID, err := parseConversationJID(conversationID)
	if err != nil {
		return time.Time{}, markSendNotDispatched(err, true)
	}
	chatJID = b.normalizeConversationJID(chatJID)

	targetSenderJID, named := b.reactionRequestTargetSender(chatJID, targetAuthorID, targetOutgoing)
	if !named {
		return time.Time{}, markSendNotDispatched(ErrReactionTargetAuthorUnknown, true)
	}

	reactionText := emoji
	switch action {
	case "remove":
		reactionText = ""
	case "switch":
		// WhatsApp has no distinct switch action: sending the new emoji
		// overwrites the actor's existing reaction, just like an add.
		reactionText = emoji
	}
	reqID := deriveWebMessageID(requestID)

	cli, err := b.ensureSendClient()
	if err != nil {
		return time.Time{}, markSendNotDispatched(err, true)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	reaction := cli.BuildReaction(
		chatJID,
		b.groupSenderParticipant(cli, ctx, chatJID, targetSenderJID),
		watypes.MessageID(targetRemoteID),
		reactionText,
	)
	_, err = sendTextMessage(cli, ctx, chatJID, reaction, whatsmeow.SendRequestExtra{ID: reqID})
	if err != nil {
		b.reportConnectionError(err)
		return time.Time{}, fmt.Errorf("send WhatsApp reaction: %w", err)
	}
	var sentAt time.Time
	if ms := reaction.GetReactionMessage().GetSenderTimestampMS(); ms > 0 {
		sentAt = time.UnixMilli(ms)
	}
	return sentAt, nil
}

func (b *Bridge) SendReaction(conversationID, targetMessageID, emoji, action string) error {
	targetMessageID = strings.TrimSpace(targetMessageID)
	if targetMessageID == "" {
		return errors.New("whatsapp target message is required")
	}
	emoji = strings.TrimSpace(emoji)
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "add"
	}
	if emoji == "" {
		return errors.New("whatsapp reaction emoji is required")
	}

	target, err := b.store.GetMessageByID(targetMessageID)
	if err != nil {
		return fmt.Errorf("load WhatsApp reaction target: %w", err)
	}
	if target == nil && !strings.HasPrefix(targetMessageID, "whatsapp:") {
		target, err = b.store.GetMessageByID("whatsapp:" + targetMessageID)
		if err != nil {
			return fmt.Errorf("load WhatsApp reaction target: %w", err)
		}
	}
	if target == nil || target.SourcePlatform != "whatsapp" {
		return errors.New("whatsapp reaction target not found")
	}

	targetConversationID := strings.TrimSpace(target.ConversationID)
	if targetConversationID == "" {
		targetConversationID = strings.TrimSpace(conversationID)
	}
	if targetConversationID == "" {
		return errors.New("whatsapp reaction conversation is required")
	}

	chatJID, err := parseConversationJID(targetConversationID)
	if err != nil {
		return err
	}
	chatJID = b.normalizeConversationJID(chatJID)

	targetSourceID := strings.TrimSpace(target.SourceID)
	if targetSourceID == "" {
		targetSourceID = strings.TrimSpace(strings.TrimPrefix(target.MessageID, "whatsapp:"))
	}
	if targetSourceID == "" {
		return errors.New("whatsapp reaction target id is unavailable")
	}

	cli, err := b.ensureSendClient()
	if err != nil {
		return err
	}

	reactionText := emoji
	if action == "remove" {
		reactionText = ""
	}
	reqID := cli.GenerateMessageID()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	_, err = sendTextMessage(cli, ctx, chatJID, cli.BuildReaction(chatJID, b.reactionTargetSenderJID(target, chatJID), watypes.MessageID(targetSourceID), reactionText), whatsmeow.SendRequestExtra{
		ID: reqID,
	})
	if err != nil {
		b.reportConnectionError(err)
		return fmt.Errorf("send WhatsApp reaction: %w", err)
	}

	actorID := b.reactionActorIDForClient(cli)
	changed, err := b.store.UpdateMessageReactions(target.MessageID, func(stored string) (string, bool, error) {
		return updateStoredReactions(stored, actorID, reactionText)
	})
	if err != nil {
		return fmt.Errorf("store WhatsApp reaction update: %w", err)
	}
	if !changed {
		return nil
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(target.ConversationID)
	}
	return nil
}

// SendEditRequest edits an existing WhatsApp message without reading or
// mutating legacy stored state.
func (b *Bridge) SendEditRequest(conversationID, targetRemoteID, replyToID, newBody, requestID string) (time.Time, error) {
	return b.sendEditRequest(conversationID, targetRemoteID, replyToID, newBody, requestID, true)
}

func (b *Bridge) sendEditRequest(conversationID, targetRemoteID, replyToID, newBody, requestID string, markPreDispatch bool) (time.Time, error) {
	newBody = strings.TrimSpace(newBody)
	targetRemoteID = strings.TrimPrefix(strings.TrimSpace(targetRemoteID), "whatsapp:")
	if strings.TrimSpace(conversationID) == "" || targetRemoteID == "" || newBody == "" {
		return time.Time{}, markSendNotDispatched(errors.New("conversation_id, target message id, and body are required"), markPreDispatch)
	}
	chatJID, err := parseConversationJID(conversationID)
	if err != nil {
		return time.Time{}, markSendNotDispatched(err, markPreDispatch)
	}

	cli, err := b.ensureSendClient()
	if err != nil {
		return time.Time{}, markSendNotDispatched(err, markPreDispatch)
	}
	var reqID watypes.MessageID
	if strings.TrimSpace(requestID) != "" {
		reqID = deriveWebMessageID(requestID)
	} else {
		reqID = cli.GenerateMessageID()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	editMsg := cli.BuildEdit(chatJID, watypes.MessageID(targetRemoteID), outgoingTextMessage(newBody, replyToID))
	resp, err := sendTextMessage(cli, ctx, chatJID, editMsg, whatsmeow.SendRequestExtra{ID: reqID})
	if err != nil {
		b.reportConnectionError(err)
		return time.Time{}, fmt.Errorf("send WhatsApp edit: %w", err)
	}

	acceptedAt := nowFunc()
	if !resp.Timestamp.IsZero() {
		acceptedAt = resp.Timestamp
	}
	return acceptedAt, nil
}

// EditMessage sends an edit for an existing outgoing WhatsApp text message and
// persists the updated body in the legacy store.
func (b *Bridge) EditMessage(conversationID, targetMessageID, newBody string) (*db.Message, error) {
	var store *db.Store
	var onMessages func(string)
	var onConversations func()
	var ownPhone string
	if b != nil {
		b.mu.RLock()
		store = b.store
		onMessages = b.callbacks.OnMessagesChange
		onConversations = b.callbacks.OnConversationsChange
		cli := b.client
		if cli != nil && cli.Store != nil && cli.Store.ID != nil {
			ownPhone = strings.TrimSpace(jidToPhone(*cli.Store.ID))
		}
		b.mu.RUnlock()
	}
	return store.EditPlatformMessage(db.PlatformEditParams{
		ConversationID:        conversationID,
		TargetMessageID:       targetMessageID,
		NewBody:               newBody,
		Platform:              "whatsapp",
		EditWindow:            WhatsAppEditWindow,
		Now:                   nowFunc,
		NonEditableSendStatus: bridge.IsNonEditableSendStatus,
		TargetNotFoundErr:     ErrEditTargetNotFound,
		NotEditableErr:        ErrEditNotEditable,
		WindowExpiredErr:      ErrEditWindowExpired,
		ResolveRemoteID: func(target *db.Message) (string, bool) {
			if ownPhone != "" && strings.HasPrefix(strings.TrimSpace(target.SenderNumber), "+") && strings.TrimSpace(target.SenderNumber) != ownPhone {
				return "", false
			}
			id := firstNonEmpty(strings.TrimSpace(target.SourceID), strings.TrimPrefix(target.MessageID, "whatsapp:"))
			return id, id != ""
		},
		SendEdit: func(target *db.Message, remoteID, body string) error {
			replyToID := resolveWhatsAppEditReplyStanzaID(target)
			_, err := b.sendEditRequest(target.ConversationID, remoteID, replyToID, body, "", false)
			return err
		},
		OnMessagesChange:      onMessages,
		OnConversationsChange: onConversations,
	})
}

func (b *Bridge) LeaveGroup(conversationID string) error {
	if strings.TrimSpace(conversationID) == "" {
		return errors.New("conversation_id is required")
	}
	chatJID, err := parseConversationJID(conversationID)
	if err != nil {
		return err
	}
	chatJID = b.normalizeConversationJID(chatJID)
	// ParseJID reads some malformed IDs as another group's.
	if chatJID.Server != watypes.GroupServer || waConversationID(chatJID) != conversationID {
		return errors.New("conversation is not a WhatsApp group")
	}

	cli, err := b.ensureSendClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := leaveGroup(cli, ctx, chatJID); err != nil {
		b.reportConnectionError(err)
		return fmt.Errorf("leave WhatsApp group: %w", err)
	}

	b.markLeftGroup(conversationID)
	b.invalidateGroupCache(conversationID)
	if delErr := b.deleteConversationLocked(conversationID); delErr != nil {
		return fmt.Errorf("remove local WhatsApp group thread: %w", delErr)
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(conversationID)
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}

	return nil
}

func (b *Bridge) DownloadStoredMedia(msg *db.Message) ([]byte, string, error) {
	if msg == nil {
		return nil, "", errors.New("message not found")
	}
	if whatsappmedia.IsLocalMediaRef(msg.MediaID) {
		return downloadLocalWhatsAppMedia(msg.MediaID, msg.MimeType)
	}
	ref, err := decodeStoredMediaRef(msg.MediaID)
	if err != nil {
		return nil, "", err
	}
	mediaType, err := mediaTypeForMIME(msg.MimeType)
	if err != nil {
		return nil, "", err
	}
	mediaKey, err := decodeHexBytes(msg.DecryptionKey)
	if err != nil {
		return nil, "", fmt.Errorf("invalid WhatsApp media key: %w", err)
	}
	fileEncSHA256, err := decodeHexBytes(ref.FileEncSHA256)
	if err != nil {
		return nil, "", fmt.Errorf("invalid WhatsApp media enc hash: %w", err)
	}
	fileSHA256, err := decodeHexBytes(ref.FileSHA256)
	if err != nil {
		return nil, "", fmt.Errorf("invalid WhatsApp media hash: %w", err)
	}

	b.mu.RLock()
	cli := b.client
	connected := b.connected
	b.mu.RUnlock()
	if cli == nil || !connected || !clientIsConnected(cli) {
		return nil, "", errors.New("whatsapp live sync is not connected")
	}
	if ref.DirectPath == "" {
		return nil, "", errors.New("whatsapp media is missing a download path")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// allowNoHash preserves the pre-upgrade lenient behavior for stored refs
	// that lack a plaintext hash; when the hash is present it is verified.
	data, err := downloadMediaWithPath(cli, ctx, ref.DirectPath, fileEncSHA256, fileSHA256, mediaKey, mediaType, "", len(fileSHA256) == 0)
	if err != nil {
		return nil, "", fmt.Errorf("download WhatsApp media: %w", err)
	}
	return data, msg.MimeType, nil
}

// DownloadMediaRef is the store-free counterpart to DownloadStoredMedia. It
// accepts the ref-shaped fields supplied by the lifecycle adapter and reuses
// the same remote/local transport helpers without loading a legacy db.Message.
func (b *Bridge) DownloadMediaRef(kind string, ref storedMediaRef, mediaKeyHex, mime, localRef string) ([]byte, string, error) {
	switch kind {
	case "local":
		return downloadLocalWhatsAppMedia(localRef, mime)
	case "remote":
		// Continue below.
	default:
		return nil, "", fmt.Errorf("unsupported WhatsApp media ref kind %q", kind)
	}

	mediaType, err := mediaTypeForMIME(mime)
	if err != nil {
		return nil, "", err
	}
	mediaKey, err := decodeHexBytes(mediaKeyHex)
	if err != nil {
		return nil, "", fmt.Errorf("invalid WhatsApp media key: %w", err)
	}
	fileEncSHA256, err := decodeHexBytes(ref.FileEncSHA256)
	if err != nil {
		return nil, "", fmt.Errorf("invalid WhatsApp media enc hash: %w", err)
	}
	fileSHA256, err := decodeHexBytes(ref.FileSHA256)
	if err != nil {
		return nil, "", fmt.Errorf("invalid WhatsApp media hash: %w", err)
	}

	b.mu.RLock()
	cli := b.client
	connected := b.connected
	b.mu.RUnlock()
	if cli == nil || !connected || !clientIsConnected(cli) {
		return nil, "", errors.New("whatsapp live sync is not connected")
	}
	if ref.DirectPath == "" {
		return nil, "", errors.New("whatsapp media is missing a download path")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// An empty plaintext hash is an intentional legacy-compatible mode. The
	// adapter preserves that distinction from the versioned Opaque payload.
	data, err := downloadMediaWithPath(cli, ctx, ref.DirectPath, fileEncSHA256, fileSHA256, mediaKey, mediaType, "", len(fileSHA256) == 0)
	if err != nil {
		return nil, "", fmt.Errorf("download WhatsApp media: %w", err)
	}
	return data, mime, nil
}

func downloadLocalWhatsAppMedia(mediaID, currentMIME string) ([]byte, string, error) {
	path, err := whatsappmedia.ResolveLocalMediaPath("", mediaID)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("read local WhatsApp media: %w", err)
	}
	mimeType := strings.TrimSpace(currentMIME)
	if mimeType == "" {
		mimeType = mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	}
	if mimeType == "" && len(data) > 0 {
		mimeType = http.DetectContentType(data)
	}
	return data, mimeType, nil
}

func (b *Bridge) ProfilePhoto(conversationID string) ([]byte, string, error) {
	jid, err := parseConversationJID(conversationID)
	if err != nil {
		return nil, "", err
	}
	jid = b.canonicalJID(jid)
	cacheKey := waConversationID(jid)

	cached, hasCached := b.avatarCacheEntry(cacheKey)
	if hasCached && time.Since(cached.FetchedAt) < avatarCacheTTL {
		if cached.Missing {
			return nil, "", ErrProfilePhotoNotFound
		}
		if len(cached.Data) > 0 {
			return cloneBytes(cached.Data), cached.MIME, nil
		}
	}

	b.mu.RLock()
	cli := b.client
	connected := b.connected
	b.mu.RUnlock()
	if cli == nil || !connected || !clientIsConnected(cli) {
		if hasCached && len(cached.Data) > 0 {
			return cloneBytes(cached.Data), cached.MIME, nil
		}
		return nil, "", errors.New("whatsapp live sync is not connected")
	}

	params := &whatsmeow.GetProfilePictureParams{Preview: true}
	if hasCached && cached.ProfileID != "" {
		params.ExistingID = cached.ProfileID
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	info, err := getProfilePictureInfo(cli, ctx, jid, params)
	if err != nil {
		if hasCached && len(cached.Data) > 0 {
			return cloneBytes(cached.Data), cached.MIME, nil
		}
		return nil, "", fmt.Errorf("fetch WhatsApp profile photo: %w", err)
	}
	if info == nil {
		if hasCached && cached.ProfileID != "" && len(cached.Data) > 0 {
			b.storeAvatarCache(cacheKey, avatarCacheEntry{
				ProfileID: cached.ProfileID,
				MIME:      cached.MIME,
				Data:      cloneBytes(cached.Data),
				FetchedAt: time.Now(),
			})
			return cloneBytes(cached.Data), cached.MIME, nil
		}
		b.storeAvatarCache(cacheKey, avatarCacheEntry{
			FetchedAt: time.Now(),
			Missing:   true,
		})
		return nil, "", ErrProfilePhotoNotFound
	}
	if strings.TrimSpace(info.URL) == "" {
		b.storeAvatarCache(cacheKey, avatarCacheEntry{
			ProfileID: strings.TrimSpace(info.ID),
			FetchedAt: time.Now(),
			Missing:   true,
		})
		return nil, "", ErrProfilePhotoNotFound
	}

	data, mime, err := downloadProfilePhoto(ctx, info.URL)
	if err != nil {
		if hasCached && len(cached.Data) > 0 {
			return cloneBytes(cached.Data), cached.MIME, nil
		}
		return nil, "", fmt.Errorf("download WhatsApp profile photo: %w", err)
	}
	if len(data) == 0 {
		b.storeAvatarCache(cacheKey, avatarCacheEntry{
			ProfileID: strings.TrimSpace(info.ID),
			FetchedAt: time.Now(),
			Missing:   true,
		})
		return nil, "", ErrProfilePhotoNotFound
	}

	entry := avatarCacheEntry{
		ProfileID: strings.TrimSpace(info.ID),
		MIME:      mime,
		Data:      cloneBytes(data),
		FetchedAt: time.Now(),
	}
	b.storeAvatarCache(cacheKey, entry)
	return data, mime, nil
}

// handleClientEvent fences callbacks by the concrete whatsmeow client and its
// local generation. Temporary-ban persistence happens before either the
// compatibility status projection or the supervisor observer is notified.
//
// It returns whatsmeow's handler success status: false only for a message
// whose ingress frame was not committed and can be on a later delivery (see
// ObserveIngress). Every other event, and every event from a retired client,
// reports success.
func (b *Bridge) handleClientEvent(source *whatsmeow.Client, generation uint64, raw any) bool {
	b.mu.RLock()
	current := source == nil || (b.client == source && b.clientGeneration == generation)
	b.mu.RUnlock()
	if !current {
		return true
	}

	at := time.Now()
	var retryAt time.Time
	var persistenceErr error
	if event, ok := raw.(*waevents.TemporaryBan); ok && event != nil {
		retryAt, persistenceErr = b.persistTemporaryBan(at, event.Expire)
	}

	handled := b.applyEventWithSource(source, raw)

	b.mu.RLock()
	// Re-check after applying the event because a concurrent explicit unpair
	// may have replaced the client while the compatibility handler ran.
	current = source == nil || (b.client == source && b.clientGeneration == generation)
	paired := source != nil && source.Store != nil && source.Store.ID != nil
	if source == nil {
		paired = b.client != nil && b.client.Store != nil && b.client.Store.ID != nil
	}
	observer := b.observation.callback
	b.mu.RUnlock()
	if !current || observer == nil {
		return handled
	}
	observer(LifecycleEvent{
		Raw:              raw,
		Paired:           paired,
		At:               at,
		RetryAt:          retryAt,
		PersistenceError: persistenceErr,
	})
	return handled
}

// handleEvent remains the characterization-test entry point. Production
// whatsmeow callbacks always use handleClientEvent with a source generation.
func (b *Bridge) handleEvent(raw any) {
	b.handleClientEvent(nil, 0, raw)
}

// emitIngress hands one frame to the ingress observer and returns its result.
// With no observer it returns ErrIngressNotObserved when the last observer
// committed to a durable inbox, and nil otherwise (legacy-only installs, and
// processes that never observe ingress). A
// panicking observer is a bug that a redelivery would repeat, so it is logged
// and reported as handled, as before.
func (b *Bridge) emitIngress(frame IngressFrame) error {
	b.mu.RLock()
	observer := b.ingressObservation.callback
	durable := b.ingressObservation.durable
	owned := b.ingressOwned
	b.mu.RUnlock()
	return b.invokeIngressObserver(frame, observer, durable, owned)
}

type groupIngressEmitStatus uint8

const (
	groupIngressEmitOK groupIngressEmitStatus = iota
	groupIngressEmitRetired
	groupIngressEmitObserverChanged
)

func (b *Bridge) emitGroupIngressChecked(frame IngressFrame, expectedGen, expectedObserverID uint64) (groupIngressEmitStatus, error) {
	b.mu.RLock()
	closed := b.closed
	paused := b.groupSyncPaused > 0
	curGen := b.clientGeneration
	observer := b.ingressObservation.callback
	curObserverID := b.ingressObservation.id
	durable := b.ingressObservation.durable
	owned := b.ingressOwned
	b.groupEnrichMu.Lock()
	enrichGen := b.groupEnrichGen
	b.groupEnrichMu.Unlock()
	b.mu.RUnlock()

	if closed || paused || expectedGen != curGen || expectedGen < enrichGen {
		return groupIngressEmitRetired, nil
	}
	if expectedObserverID != 0 && curObserverID != expectedObserverID {
		if owned || durable {
			return groupIngressEmitObserverChanged, nil
		}
		return groupIngressEmitOK, nil
	}
	return groupIngressEmitOK, b.invokeIngressObserver(frame, observer, durable, owned)
}

func (b *Bridge) invokeIngressObserver(frame IngressFrame, observer func(IngressFrame) error, durable, owned bool) (err error) {
	if observer == nil {
		if owned {
			return ErrIngressNotObserved
		}
		return nil
	}
	frame.Payload = cloneBytes(frame.Payload)
	defer func() {
		if recovered := recover(); recovered != nil {
			b.logger.Warn().
				Str("panic", fmt.Sprint(recovered)).
				Msg("Recovered panic in WhatsApp ingress observer")
			err = nil
		}
	}()
	if err := observer(frame); err != nil && durable {
		return err
	}
	// A non-durable observer never commits a frame, so its errors cannot
	// become a later commit either.
	return nil
}

func (b *Bridge) wantsGroupIngress() (bool, uint64) {
	b.mu.RLock()
	wanted := b.ingressObservation.callback != nil || b.ingressOwned
	observerID := b.ingressObservation.id
	b.mu.RUnlock()
	return wanted, observerID
}

func (b *Bridge) hasIngressObserver() bool {
	b.mu.RLock()
	hasObserver := b.ingressObservation.callback != nil
	b.mu.RUnlock()
	return hasObserver
}

// wantsIngress reports whether a frame should be captured: an observer is
// installed, or the last observer was durable and must be told the frame missed.
func (b *Bridge) wantsIngress() bool {
	b.mu.RLock()
	wanted := b.ingressObservation.callback != nil || b.ingressOwned
	b.mu.RUnlock()
	return wanted
}

// captureMessageIngress returns a non-nil error only when the frame was built
// but not committed and a later delivery can succeed (see ObserveIngress). A
// frame that cannot be built (a marshal failure or a panic while building it)
// or that panics the observer would fail the same way again, so it is logged
// and reported as handled, as before.
func (b *Bridge) captureMessageIngress(evt *waevents.Message, chatJID watypes.JID) (dedupeKey string, deliveryErr error) {
	// Capture is strictly additive observation: a panic anywhere in the
	// capture body must not reach the whatsmeow callback or skip the legacy
	// handling that follows it.
	defer func() {
		if recovered := recover(); recovered != nil {
			b.logIngressCaptureError("message", fmt.Errorf("capture panic: %v", recovered))
			dedupeKey, deliveryErr = "", nil
		}
	}()
	if !b.wantsIngress() {
		return "", nil
	}
	receivedAt := time.Now()
	protoBytes, err := proto.Marshal(evt.Message)
	if err != nil {
		b.logIngressCaptureError("message", err)
		return "", nil
	}

	senderJID := b.canonicalJID(evt.Info.Sender).String()
	mentionMessage := evt.Message
	if protocolMessage := extractProtocolMessage(evt.Message); protocolMessage != nil &&
		protocolMessage.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT &&
		protocolMessage.GetEditedMessage() != nil {
		mentionMessage = protocolMessage.GetEditedMessage()
	}
	mentions := b.captureMentionLabels(mentionMessage, chatJID)
	payload, err := json.Marshal(whatsappMessageIngressEnvelope{
		Kind:        "message",
		ChatJID:     chatJID.String(),
		SenderJID:   senderJID,
		MessageID:   string(evt.Info.ID),
		TimestampMS: evt.Info.Timestamp.UnixMilli(),
		IsFromMe:    evt.Info.IsFromMe,
		IsGroup:     evt.Info.IsGroup,
		PushName:    evt.Info.PushName,
		Mentions:    mentions,
		ProtoB64:    protoBytes,
		MentionsMe:  b.messageMentionsOwnAccount(evt.Message),
	})
	if err != nil {
		b.logIngressCaptureError("message", err)
		return "", nil
	}
	dedupeKey = "msg:" + string(evt.Info.ID) + ":" + ingressHash8(protoBytes)
	return dedupeKey, b.emitIngress(IngressFrame{
		DedupeKey:  dedupeKey,
		ReceivedAt: receivedAt,
		Payload:    payload,
	})
}

func (b *Bridge) captureReceiptIngress(evt *waevents.Receipt) {
	// Capture is strictly additive observation: a panic anywhere in the
	// capture body must not reach the whatsmeow callback or skip the legacy
	// handling that follows it.
	defer func() {
		if recovered := recover(); recovered != nil {
			b.logIngressCaptureError("receipt", fmt.Errorf("capture panic: %v", recovered))
		}
	}()
	if !b.hasIngressObserver() {
		return
	}
	receivedAt := time.Now()
	// canonicalJID, not normalizeConversationJID: the latter merges legacy
	// conversation aliases as a side effect, and the legacy receipt path never
	// touches conversation JIDs. Capture must observe, never mutate.
	chatJID := b.canonicalJID(evt.Chat)
	senderJID := b.canonicalJID(evt.Sender)
	messageIDs := make([]string, len(evt.MessageIDs))
	for index, id := range evt.MessageIDs {
		messageIDs[index] = string(id)
	}
	payload, err := json.Marshal(whatsappReceiptIngressEnvelope{
		Kind:        "receipt",
		ChatJID:     chatJID.String(),
		SenderJID:   senderJID.String(),
		ReceiptType: ingressReceiptType(evt.Type),
		MessageIDs:  messageIDs,
		TimestampMS: evt.Timestamp.UnixMilli(),
		IsFromMe:    evt.IsFromMe,
	})
	if err != nil {
		b.logIngressCaptureError("receipt", err)
		return
	}
	// whatsmeow acknowledges a receipt before dispatching it (asynchronous
	// acks), so a delivery error here cannot become a redelivery.
	_ = b.emitIngress(IngressFrame{
		DedupeKey:  "rcpt:" + ingressHash8(payload),
		ReceivedAt: receivedAt,
		Payload:    payload,
	})
}

func (b *Bridge) captureHistorySyncIngress(evt *waevents.HistorySync) {
	// Capture is strictly additive observation: a panic anywhere in the
	// capture body must not reach the whatsmeow callback or skip the legacy
	// handling that follows it.
	defer func() {
		if recovered := recover(); recovered != nil {
			b.logIngressCaptureError("history_sync", fmt.Errorf("capture panic: %v", recovered))
		}
	}()
	if evt == nil || evt.Data == nil || !b.hasIngressObserver() {
		return
	}
	receivedAt := time.Now()
	protoBytes, err := proto.Marshal(evt.Data)
	if err != nil {
		b.logIngressCaptureError("history_sync", err)
		return
	}
	payload, err := json.Marshal(whatsappHistorySyncIngressEnvelope{
		Kind:     "history_sync",
		ProtoB64: protoBytes,
	})
	if err != nil {
		b.logIngressCaptureError("history_sync", err)
		return
	}
	// whatsmeow ignores the handler result for history sync and deletes the
	// blob from the server after dispatch, so a delivery error here cannot
	// become a redelivery.
	_ = b.emitIngress(IngressFrame{
		DedupeKey:  "hist:" + ingressHash8(payload),
		ReceivedAt: receivedAt,
		Payload:    payload,
	})
}

func (b *Bridge) captureMentionLabels(msg *waE2E.Message, chatJID watypes.JID) map[string]string {
	mentions := make(map[string]string)
	ctx := messageContextInfo(msg)
	if ctx == nil || len(ctx.GetMentionedJID()) == 0 {
		return mentions
	}
	var convo *db.Conversation
	if b.store != nil {
		convo, _ = b.store.GetConversation(waConversationID(chatJID))
	}
	for _, raw := range ctx.GetMentionedJID() {
		jid, err := watypes.ParseJID(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		label := b.whatsAppMentionLabel(jid, convo)
		if label == "" {
			continue
		}
		jid = jid.ToNonAD()
		if !jid.IsEmpty() {
			mentions[jid.String()] = label
		}
		canonical := b.canonicalJID(jid)
		if !canonical.IsEmpty() {
			mentions[canonical.String()] = label
		}
	}
	return mentions
}

func ingressReceiptType(receiptType watypes.ReceiptType) string {
	switch receiptType {
	case watypes.ReceiptTypeDelivered:
		return "delivered"
	case watypes.ReceiptTypeReadSelf:
		return "read_self"
	case watypes.ReceiptTypePlayedSelf:
		return "played_self"
	case watypes.ReceiptTypeServerError:
		return "server_error"
	default:
		return strings.ReplaceAll(string(receiptType), "-", "_")
	}
}

func ingressHash8(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:4])
}

func (b *Bridge) logIngressCaptureError(kind string, err error) {
	b.logger.Warn().Err(err).Str("kind", kind).Msg("Failed to capture WhatsApp ingress frame")
}

// applyEvent returns false only for a message whose ingress frame was not
// committed and can be on a later delivery.
func (b *Bridge) applyEvent(raw any) bool {
	return b.applyEventWithSource(nil, raw)
}

func (b *Bridge) applyEventWithSource(source *whatsmeow.Client, raw any) bool {
	switch evt := raw.(type) {
	case *waevents.Connected:
		b.handleConnected()
	case *waevents.Disconnected:
		b.handleDisconnected("")
	case *waevents.LoggedOut:
		b.mu.Lock()
		// Only the current client's logout counts. Unlinking here replaces the
		// client, and a logout from the old one can still be on its way.
		if source == nil || b.client == source {
			b.loggedOut = true
		}
		b.mu.Unlock()
		b.handleDisconnected(evt.PermanentDisconnectDescription())
	case *waevents.StreamReplaced:
		b.handleDisconnected("stream replaced")
	case *waevents.ClientOutdated:
		b.handleDisconnected("client outdated")
	case *waevents.ConnectFailure:
		b.handleDisconnected(evt.PermanentDisconnectDescription())
	case *waevents.TemporaryBan:
		b.handleDisconnected(evt.PermanentDisconnectDescription())
	case *waevents.ManualLoginReconnect:
		// DisableLoginAutoReconnect turns whatsmeow's implicit 515 reconnect
		// into this event. The adapter decides whether pairing is handing off or
		// an active lifecycle generation must be retired and retried.
		b.handleDisconnected("WhatsApp requested a supervised login reconnect")
	case *waevents.PairSuccess:
		b.handlePairSuccess(evt)
	case *waevents.PairError:
		b.handlePairError(evt.Error)
	case *waevents.PairPasskeyRequest:
		// The account has a passkey, and passkey-verified code linking needs a
		// companion-side WebAuthn assertion we cannot produce (the passkey
		// lives on the user's phone/keychain). Without this the pairing just
		// idles out silently and the phone shows "couldn't link device".
		b.handlePairError(fmt.Errorf("this WhatsApp account is protected by a passkey, which phone-number linking doesn't support yet — scan the QR code instead"))
	case *waevents.PairPasskeyError:
		b.handlePairError(fmt.Errorf("passkey pairing failed: %w", evt.Error))
	case *waevents.QRScannedWithoutMultidevice:
		b.handlePairError(fmt.Errorf("scan the QR code again after enabling multi-device support in WhatsApp"))
	case *waevents.Message:
		return b.handleMessageWithSource(source, evt)
	case *waevents.UndecryptableMessage:
		b.handleUndecryptableMessageWithSource(source, evt)
	case *waevents.Receipt:
		b.handleReceipt(evt)
	case *waevents.MarkChatAsRead:
		b.handleMarkChatAsRead(evt)
	case *waevents.ChatPresence:
		b.handleChatPresence(evt)
	case *waevents.GroupInfo:
		b.handleGroupInfo(evt)
	case *waevents.JoinedGroup:
		b.handleJoinedGroup(evt)
	case *waevents.HistorySync:
		b.captureHistorySyncIngress(evt)
		b.handleHistorySync(evt)
	default:
		b.logger.Debug().Type("type", evt).Msg("Unhandled WhatsApp event")
	}
	return true
}

func (b *Bridge) handleConnected() {
	b.mu.Lock()
	// An unpaired connection is only the transport we use to drive QR / phone-
	// code pairing — it is not a usable session. Keep the pairing state (and the
	// pairing affordance in the UI) alive until PairSuccess sets Store.ID; a
	// premature connected=true would flip the UI to "Connected" and hide the
	// code the user still needs to enter.
	if b.client != nil && b.client.Store != nil && b.client.Store.ID == nil {
		b.connecting = false
		b.mu.Unlock()
		b.emitStatusChange()
		return
	}
	b.connected = true
	b.connecting = false
	b.pairing = false
	b.lastError = ""
	b.qr = QRSnapshot{}
	cli := b.client
	b.mu.Unlock()

	if cli != nil {
		if err := cli.SendPresence(context.Background(), watypes.PresenceAvailable); err != nil {
			b.logger.Debug().Err(err).Msg("Failed to mark WhatsApp bridge as online for typing updates")
		}
	}
	go b.reconcileStoredDirectChats()
	b.spawnReconcileStoredGroupChats()
	go b.repairUnavailableMediaPlaceholdersAsync()
	b.emitStatusChange()
}

func (b *Bridge) handleDisconnected(reason string) {
	b.mu.Lock()
	b.connected = false
	b.connecting = false
	b.stopGroupSyncLocked()
	if b.client != nil && b.client.Store != nil && b.client.Store.ID == nil {
		b.pairing = false
	}
	if reason != "" {
		b.lastError = reason
	}
	b.mu.Unlock()
	b.emitStatusChange()
}

func (b *Bridge) handlePairSuccess(_ *waevents.PairSuccess) {
	b.mu.Lock()
	b.pairing = false
	b.loggedOut = false
	b.lastError = ""
	b.qr = QRSnapshot{}
	b.mu.Unlock()
	b.emitStatusChange()
}

func (b *Bridge) handlePairError(err error) {
	b.mu.Lock()
	b.pairing = false
	b.connecting = false
	b.connected = false
	b.qr = QRSnapshot{}
	if err != nil {
		b.lastError = err.Error()
	}
	b.mu.Unlock()
	b.emitStatusChange()
}

// handleProtocolMessage applies WhatsApp edits and revokes (deletions) to an
// already-stored message. These arrive as ProtocolMessage envelopes that
// extractMessageBody deliberately renders as "" — without this they'd be
// silently dropped, leaving edited text stale and deleted messages present
// forever. Returns true if the event was an edit/revoke (and thus consumed).
func (b *Bridge) handleProtocolMessage(evt *waevents.Message) bool {
	pm := extractProtocolMessage(evt.Message)
	if pm == nil {
		return false
	}
	switch pm.GetType() {
	case waE2E.ProtocolMessage_REVOKE:
		// REVOKE is the zero value, so only treat it as a deletion when there
		// is a real target key — otherwise let it fall through to be skipped.
		key := pm.GetKey()
		if key == nil || strings.TrimSpace(key.GetID()) == "" {
			return false
		}
		targetID := "whatsapp:" + key.GetID()
		if err := b.store.DeleteMessageByID(targetID); err != nil {
			b.logger.Debug().Err(err).Str("target_msg_id", targetID).Msg("Failed to delete revoked WhatsApp message")
		}
		if b.callbacks.OnMessagesChange != nil {
			b.callbacks.OnMessagesChange(waConversationID(b.normalizeConversationJID(evt.Info.Chat)))
		}
		return true
	case waE2E.ProtocolMessage_MESSAGE_EDIT:
		key := pm.GetKey()
		edited := pm.GetEditedMessage()
		if key == nil || edited == nil || strings.TrimSpace(key.GetID()) == "" {
			return true
		}
		targetID := "whatsapp:" + key.GetID()
		newBody := extractMessageBody(edited)
		if newBody == "" || newBody == "[Unsupported message]" {
			return true
		}
		existing, err := b.store.GetMessageByID(targetID)
		if err != nil || existing == nil {
			// Edit for a message we never stored — nothing to update.
			return true
		}
		conv, _ := b.store.GetConversation(existing.ConversationID)
		existing.Body = b.formatMentionedBody(newBody, edited, conv)
		existing.Edited = true
		if err := b.store.UpsertMessage(existing); err != nil {
			b.logger.Debug().Err(err).Str("target_msg_id", targetID).Msg("Failed to apply WhatsApp edit")
			return true
		}
		if b.callbacks.OnMessagesChange != nil {
			b.callbacks.OnMessagesChange(existing.ConversationID)
		}
		return true
	default:
		// Other protocol messages (ephemeral settings, history sync, app-state
		// key shares, …) are control traffic — let extractMessageBody skip them.
		return false
	}
}

// handleMessage reports false when the message's ingress frame was not
// committed and a later delivery can commit it (see ObserveIngress), so
// whatsmeow keeps it for redelivery. The legacy store takes the message on
// its first delivery either way, as before; a redelivery of a frame it
// already stored without a v2 commit skips the legacy write (see
// legacyAhead).
func (b *Bridge) handleMessage(evt *waevents.Message) bool {
	return b.handleMessageWithSource(nil, evt)
}

func (b *Bridge) handleMessageWithSource(source *whatsmeow.Client, evt *waevents.Message) bool {
	if evt == nil || evt.Message == nil {
		return true
	}
	chatJID := b.normalizeConversationJID(evt.Info.Chat)
	b.recordReadReceiptCandidate(source, chatJID, evt)
	dedupeKey, err := b.captureMessageIngress(evt, chatJID)
	committed := err == nil
	if !committed {
		b.logger.Warn().
			Err(err).
			Str("msg_id", string(evt.Info.ID)).
			Msg("WhatsApp message not committed to ingress; leaving it for redelivery")
	}
	var legacyErr error
	now := time.Now()
	if b.legacyTakesDelivery(dedupeKey, committed, now) {
		legacyErr = b.handleLegacyMessageRecovering(evt, chatJID)
		if legacyErr == nil && !committed {
			b.legacyTook(dedupeKey, now)
		}
	}
	b.mu.RLock()
	ingressOwned := b.ingressOwned
	b.mu.RUnlock()
	if committed && ((ingressOwned && dedupeKey != "") || legacyErr == nil) {
		b.maybeTriggerUndecryptableBackfill(source, chatJID, evt)
	}
	return committed
}

func (b *Bridge) recordReadReceiptCandidate(source *whatsmeow.Client, chatJID watypes.JID, evt *waevents.Message) {
	if b.callbacks.OnReadReceiptCandidate == nil || evt == nil || evt.Message == nil {
		return
	}
	if evt.Info.IsFromMe {
		return
	}
	convID := waConversationID(chatJID)
	if evt.Info.IsGroup && b.shouldSuppressLeftGroup(convID) {
		return
	}
	if extractReactionMessage(evt.Message) != nil || extractProtocolMessage(evt.Message) != nil || hasEncryptedReactionMessage(evt.Message) {
		return
	}
	body := extractMessageBody(evt.Message)
	if bridge.IsReadReceiptPlaceholderBody(body) {
		return
	}
	msgID := strings.TrimSpace(string(evt.Info.ID))
	tsMS := evt.Info.Timestamp.UnixMilli()
	if msgID == "" || tsMS <= 0 {
		return
	}
	cli := source
	if cli == nil {
		b.mu.RLock()
		cli = b.client
		b.mu.RUnlock()
	}
	if cli == nil {
		return
	}
	senderID := ""
	if !evt.Info.Sender.IsEmpty() {
		senderID = b.canonicalJID(evt.Info.Sender).String()
	}
	b.callbacks.OnReadReceiptCandidate(bridge.ReadReceiptCandidate{
		Platform:             "whatsapp",
		RemoteConversationID: convID,
		RemoteMessageID:      msgID,
		SenderID:             senderID,
		TimestampMS:          tsMS,
		Client:               cli,
	})
}

// handleLegacyMessageRecovering contains a panic in legacy handling. Left to
// whatsmeow's dispatcher, a panic would be recovered there as a handled event,
// and an uncommitted message would be acknowledged without reaching v2.
func (b *Bridge) handleLegacyMessageRecovering(evt *waevents.Message, chatJID watypes.JID) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			b.logger.Error().
				Str("panic", fmt.Sprint(recovered)).
				Str("msg_id", string(evt.Info.ID)).
				Msg("Recovered panic in WhatsApp legacy message handling")
			err = fmt.Errorf("legacy message handling panicked: %v", recovered)
		}
	}()
	return b.handleLegacyMessage(evt, chatJID)
}

// legacyAheadRetention bounds legacyAhead: whatsmeow drops buffered
// plaintext after 14 days (DeleteOldBufferedHashes), so no redelivery of an
// older entry can arrive.
const legacyAheadRetention = 15 * 24 * time.Hour

// legacyTakesDelivery reports whether the legacy store should take this
// delivery of a message frame: not when it already stored the frame on an
// uncommitted delivery (legacyTook) within the retention and no committed
// delivery has come since. A committed delivery clears that record.
func (b *Bridge) legacyTakesDelivery(dedupeKey string, committed bool, now time.Time) bool {
	if dedupeKey == "" {
		return true
	}
	b.legacyAheadMu.Lock()
	defer b.legacyAheadMu.Unlock()
	at, ahead := b.legacyAhead[dedupeKey]
	if ahead && now.Sub(at) > legacyAheadRetention {
		delete(b.legacyAhead, dedupeKey)
		ahead = false
	}
	if committed {
		delete(b.legacyAhead, dedupeKey)
	}
	return !ahead
}

// legacyTook records that the legacy store stored a frame on a delivery v2 did
// not commit, and prunes records past the retention.
func (b *Bridge) legacyTook(dedupeKey string, now time.Time) {
	if dedupeKey == "" {
		return
	}
	b.legacyAheadMu.Lock()
	defer b.legacyAheadMu.Unlock()
	if b.legacyAhead == nil {
		b.legacyAhead = make(map[string]time.Time)
	}
	for key, at := range b.legacyAhead {
		if now.Sub(at) > legacyAheadRetention {
			delete(b.legacyAhead, key)
		}
	}
	b.legacyAhead[dedupeKey] = now
}

type legacyMessageOptions struct {
	deferGroupEnrich bool
	fromHistorySync  bool
}

func (b *Bridge) handleMessageWithoutIngress(evt *waevents.Message) {
	if evt == nil || evt.Message == nil {
		return
	}
	chatJID := b.normalizeConversationJID(evt.Info.Chat)
	_ = b.handleLegacyMessageWithOptions(evt, chatJID, legacyMessageOptions{
		deferGroupEnrich: true,
		fromHistorySync:  true,
	})
}

// handleLegacyMessage writes one message event to the legacy store. It returns
// an error only when the message row could not be stored; events it skips on
// purpose (reactions, protocol messages, unsupported or empty bodies) return
// nil.
func (b *Bridge) handleLegacyMessage(evt *waevents.Message, chatJID watypes.JID) error {
	return b.handleLegacyMessageWithOptions(evt, chatJID, legacyMessageOptions{})
}

func (b *Bridge) handleLegacyMessageWithOptions(evt *waevents.Message, chatJID watypes.JID, opts legacyMessageOptions) error {
	if evt.Info.IsGroup && b.shouldSuppressLeftGroup(waConversationID(chatJID)) {
		return nil
	}
	if b.handleReactionMessageWithOptions(evt, opts.fromHistorySync) {
		return nil
	}
	if b.handleProtocolMessage(evt) {
		return nil
	}
	// Encrypted reactions (communities/newsletters). We don't decrypt these
	// yet — whatsmeow's cli.DecryptReaction returns a plain ReactionMessage
	// which we could then feed through handleReactionMessage. For now we
	// just drop them quietly with a debug log so they don't render as
	// [Unsupported message] on every reaction in a community thread.
	if hasEncryptedReactionMessage(evt.Message) {
		b.logger.Debug().
			Str("msg_id", string(evt.Info.ID)).
			Str("chat", evt.Info.Chat.String()).
			Msg("Skipping EncReactionMessage (decryption not yet implemented)")
		return nil
	}

	body := extractMessageBody(evt.Message)
	if body == "" {
		return nil
	}
	if body == "[Unsupported message]" {
		// Log what we saw so we can add a proper extractor next time. No
		// message content is logged, just the top-level proto field names.
		b.logger.Info().
			Str("msg_id", string(evt.Info.ID)).
			Str("chat", evt.Info.Chat.String()).
			Str("content_types", describeWhatsAppMessageContent(evt.Message)).
			Msg("Skipping unsupported WhatsApp message placeholder")
		return nil
	}

	conv, err := b.upsertConversationForMessageWithOptions(evt, opts.deferGroupEnrich)
	if err != nil {
		b.logger.Warn().Err(err).Str("chat", evt.Info.Chat.String()).Msg("Failed to upsert WhatsApp conversation")
	}
	body = b.formatMentionedBody(body, evt.Message, conv)
	senderName, senderNumber := b.resolveSender(evt, conv)
	msg := &db.Message{
		MessageID:      "whatsapp:" + string(evt.Info.ID),
		ConversationID: waConversationID(chatJID),
		SenderName:     senderName,
		SenderNumber:   senderNumber,
		Body:           body,
		TimestampMS:    evt.Info.Timestamp.UnixMilli(),
		Status:         "delivered",
		IsFromMe:       evt.Info.IsFromMe,
		MentionsMe:     b.messageMentionsOwnAccount(evt.Message),
		ReplyToID:      extractReplyToID(evt.Message),
		SourcePlatform: "whatsapp",
		SourceID:       string(evt.Info.ID),
	}
	if mediaRef, mediaKey, mimeType, ok := extractStoredMediaRef(evt.Message); ok {
		msg.MediaID = encodeStoredMediaRef(mediaRef)
		msg.DecryptionKey = encodeBytes(mediaKey)
		msg.MimeType = mimeType
	}

	if err := b.storeWhatsAppMessageAndUpdateUnread(msg, opts.fromHistorySync); err != nil {
		b.logger.Error().Err(err).Str("msg_id", msg.MessageID).Msg("Failed to store WhatsApp message")
		return err
	}
	b.clearUnavailableRepairRequestsForSource(msg.SourceID)

	if !msg.IsFromMe && isRecentMessage(evt.Info.Timestamp) && b.callbacks.OnIncomingMessage != nil {
		b.callbacks.OnIncomingMessage(msg)
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(msg.ConversationID)
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	return nil
}

func (b *Bridge) storeWhatsAppMessageAndUpdateUnread(msg *db.Message, fromHistorySync bool) error {
	if b == nil || b.store == nil || msg == nil {
		return nil
	}
	b.convWriteMu.Lock()
	defer b.convWriteMu.Unlock()

	alreadyExists := false
	var cachedPlaceholder *db.Message
	placeholderChecked := false
	if !fromHistorySync && !msg.IsFromMe {
		if prevMsg, err := b.store.GetMessageByID(msg.MessageID); err == nil && prevMsg != nil {
			alreadyExists = true
		} else if msg.MediaID != "" {
			placeholderChecked = true
			if placeholder, perr := b.store.FindUnresolvedWhatsAppPlaceholderAlias(msg.ConversationID, msg.TimestampMS, msg.Body, msg.SourceID); perr != nil {
				b.logger.Debug().Err(perr).Str("msg_id", msg.MessageID).Msg("Failed to look for WhatsApp placeholder alias")
			} else if placeholder != nil {
				cachedPlaceholder = placeholder
				alreadyExists = true
			}
		}
	}

	if err := b.store.StoreWhatsAppEchoAndDeliveryEvidence(msg); err != nil {
		return err
	}
	if msg.MediaID != "" {
		if !placeholderChecked {
			var err error
			cachedPlaceholder, err = b.store.FindUnresolvedWhatsAppPlaceholderAlias(msg.ConversationID, msg.TimestampMS, msg.Body, msg.SourceID)
			if err != nil {
				b.logger.Debug().Err(err).Str("msg_id", msg.MessageID).Msg("Failed to look for WhatsApp placeholder alias")
			}
		}
		if cachedPlaceholder != nil {
			if err := b.store.DeleteMessageByID(cachedPlaceholder.MessageID); err != nil {
				b.logger.Debug().Err(err).Str("placeholder_msg_id", cachedPlaceholder.MessageID).Msg("Failed to delete superseded WhatsApp placeholder")
			}
		}
	}
	if err := b.store.BumpConversationTimestamp(msg.ConversationID, msg.TimestampMS); err != nil {
		b.logger.Warn().Err(err).Str("conv_id", msg.ConversationID).Msg("Failed to update WhatsApp conversation timestamp")
	}

	if fromHistorySync {
		return nil
	}
	if msg.IsFromMe {
		if _, err := b.clearConversationUnreadIfReadUpToLocked(msg.ConversationID, msg.TimestampMS, true); err != nil {
			b.logger.Warn().Err(err).Str("conv_id", msg.ConversationID).Msg("Failed to clear WhatsApp unread count on outgoing message")
		}
		return nil
	}
	if alreadyExists {
		return nil
	}
	latestConv, err := b.store.GetConversation(msg.ConversationID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			b.logger.Warn().Err(err).Str("conv_id", msg.ConversationID).Msg("Failed to reload WhatsApp conversation for unread increment")
		}
		return nil
	}
	if latestConv != nil {
		latestConv.UnreadCount++
		if err := b.store.UpsertConversation(latestConv); err != nil {
			b.logger.Warn().Err(err).Str("conv_id", msg.ConversationID).Msg("Failed to persist WhatsApp unread increment")
		}
	}
	return nil
}

func (b *Bridge) handleReactionMessage(evt *waevents.Message) bool {
	return b.handleReactionMessageWithOptions(evt, false)
}

func (b *Bridge) handleReactionMessageWithOptions(evt *waevents.Message, fromHistorySync bool) bool {
	reaction := extractReactionMessage(evt.Message)
	if reaction == nil {
		return false
	}

	targetID := strings.TrimSpace(reaction.GetKey().GetID())
	if targetID == "" {
		return true
	}

	msg, err := b.store.GetMessageByID("whatsapp:" + targetID)
	if err != nil {
		b.logger.Warn().Err(err).Str("target_msg_id", targetID).Msg("Failed to load WhatsApp reaction target")
		return true
	}
	if msg == nil {
		b.logger.Debug().Str("target_msg_id", targetID).Msg("Skipping WhatsApp reaction for unknown target message")
		return true
	}

	actorID := b.reactionActorID(evt)
	changed, err := b.store.UpdateMessageReactions(msg.MessageID, func(stored string) (string, bool, error) {
		return updateStoredReactions(stored, actorID, reaction.GetText())
	})
	if err != nil {
		b.logger.Warn().Err(err).Str("target_msg_id", targetID).Msg("Failed to store WhatsApp reaction update")
		return true
	}
	if !changed {
		return true
	}
	if b.callbacks.OnMessagesChange != nil {
		b.callbacks.OnMessagesChange(msg.ConversationID)
	}
	if !fromHistorySync && evt.Info.IsFromMe {
		if cleared, cerr := b.clearConversationUnreadIfReadUpTo(msg.ConversationID, evt.Info.Timestamp.UnixMilli(), true); cerr != nil {
			b.logger.Warn().Err(cerr).Str("conv_id", msg.ConversationID).Msg("Failed to clear WhatsApp unread count on reaction")
		} else if cleared && b.callbacks.OnConversationsChange != nil {
			b.callbacks.OnConversationsChange()
		}
	}
	return true
}

func (b *Bridge) handleReceipt(evt *waevents.Receipt) {
	if evt == nil {
		return
	}
	isSelfRead := b.isSelfReadReceipt(evt)
	if len(evt.MessageIDs) == 0 && (!isSelfRead || evt.Chat.IsEmpty()) {
		return
	}
	if len(evt.MessageIDs) > 0 {
		b.captureReceiptIngress(evt)
	}
	if b.store == nil {
		return
	}
	nextStatus, ok := receiptStatus(evt.Type)
	if !ok {
		return
	}
	recordEvidence := evt.Type != watypes.ReceiptTypeReadSelf && evt.Type != watypes.ReceiptTypePlayedSelf

	updatedConversations := map[string]struct{}{}
	maxSelfReadTS := map[string]int64{}
	for _, id := range evt.MessageIDs {
		msgID := "whatsapp:" + string(id)
		if recordEvidence {
			if err := b.store.RecordOutgoingDeliveryEvidence(msgID, msgID, nextStatus); err != nil {
				b.logger.Warn().Err(err).Str("msg_id", msgID).Str("status", nextStatus).Msg("Failed to record WhatsApp receipt delivery evidence")
			}
		}
		msg, err := b.store.GetMessageByID(msgID)
		if err != nil {
			b.logger.Warn().Err(err).Str("msg_id", msgID).Msg("Failed to load WhatsApp message for receipt")
			continue
		}
		if msg == nil {
			continue
		}
		if !msg.IsFromMe {
			if isSelfRead {
				if prev := maxSelfReadTS[msg.ConversationID]; msg.TimestampMS > prev {
					maxSelfReadTS[msg.ConversationID] = msg.TimestampMS
				}
			}
			continue
		}
		if !shouldUpgradeStatus(msg.Status, nextStatus) {
			continue
		}
		msg.Status = nextStatus
		if err := b.store.UpsertMessage(msg); err != nil {
			b.logger.Warn().Err(err).Str("msg_id", msgID).Str("status", nextStatus).Msg("Failed to update WhatsApp message receipt status")
			continue
		}
		updatedConversations[msg.ConversationID] = struct{}{}
	}

	conversationsChanged := false
	if isSelfRead {
		if len(maxSelfReadTS) > 0 {
			for convID, maxTS := range maxSelfReadTS {
				cleared, err := b.clearConversationUnreadIfReadUpTo(convID, maxTS, false)
				if err != nil {
					b.logger.Warn().Err(err).Str("conv_id", convID).Msg("Failed to clear WhatsApp unread count from self read receipt")
					continue
				}
				if cleared {
					conversationsChanged = true
				}
			}
		} else if !evt.Chat.IsEmpty() && !evt.Timestamp.IsZero() {
			chatJID := b.normalizeConversationJID(evt.Chat)
			convID := waConversationID(chatJID)
			if !(chatJID.Server == watypes.GroupServer && b.shouldSuppressLeftGroup(convID)) {
				cleared, err := b.clearConversationUnreadIfReadUpTo(convID, evt.Timestamp.UnixMilli(), true)
				if err != nil {
					b.logger.Warn().Err(err).Str("conv_id", convID).Msg("Failed to clear WhatsApp unread count from chat-level self read receipt")
				} else if cleared {
					conversationsChanged = true
				}
			}
		}
	}

	if len(updatedConversations) == 0 && !conversationsChanged {
		return
	}
	if b.callbacks.OnMessagesChange != nil {
		for conversationID := range updatedConversations {
			b.callbacks.OnMessagesChange(conversationID)
		}
	}
	if b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
}

func (b *Bridge) isSelfReadReceipt(evt *waevents.Receipt) bool {
	if evt == nil {
		return false
	}
	switch evt.Type {
	case watypes.ReceiptTypeReadSelf, watypes.ReceiptTypePlayedSelf:
		return true
	case watypes.ReceiptTypeRead, watypes.ReceiptTypePlayed:
		return evt.IsFromMe || (!evt.Sender.IsEmpty() && b.matchesAnyJID(b.ownIdentityJIDs(), evt.Sender))
	default:
		return false
	}
}

func (b *Bridge) handleMarkChatAsRead(evt *waevents.MarkChatAsRead) {
	if b == nil || b.store == nil || evt == nil || evt.JID.IsEmpty() || evt.Action == nil {
		return
	}
	chatJID := b.normalizeConversationJID(evt.JID)
	conversationID := waConversationID(chatJID)
	if chatJID.Server == watypes.GroupServer && b.shouldSuppressLeftGroup(conversationID) {
		return
	}

	eventTSMS := int64(0)
	if !evt.Timestamp.IsZero() {
		eventTSMS = evt.Timestamp.UnixMilli()
	}
	rangeTSMS := markChatAsReadRangeTimestampMS(evt.Action.GetMessageRange())

	if b.applyMarkChatAsReadLocked(conversationID, evt.Action, eventTSMS, rangeTSMS, evt.FromFullSync) && b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
}

func (b *Bridge) applyMarkChatAsReadLocked(conversationID string, action *waSyncAction.MarkChatAsReadAction, eventTSMS, rangeTSMS int64, fromFullSync bool) bool {
	b.convWriteMu.Lock()
	defer b.convWriteMu.Unlock()

	convo, resolvedID, err := b.getConversationOrAliasLocked(conversationID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			b.logger.Warn().Err(err).Str("conv_id", conversationID).Msg("Failed to load WhatsApp conversation for MarkChatAsRead")
		}
		return false
	}
	if convo == nil {
		return false
	}
	conversationID = resolvedID

	// Ignore stale full-sync or out-of-order app-state mutations older than the
	// newest activity already recorded for this conversation.
	if fromFullSync && (eventTSMS <= 0 || eventTSMS < convo.LastMessageTS) {
		return false
	}
	if eventTSMS > 0 && eventTSMS < convo.LastMessageTS {
		return false
	}
	if rangeTSMS > 0 && rangeTSMS+999 < convo.LastMessageTS {
		return false
	}

	switch {
	case action.GetRead():
		readUpToMS := eventTSMS
		if rangeTSMS > 0 && rangeTSMS+999 > readUpToMS {
			readUpToMS = rangeTSMS + 999
		}
		cleared, cerr := b.clearConversationUnreadIfReadUpToLocked(conversationID, readUpToMS, false)
		if cerr != nil {
			b.logger.Warn().Err(cerr).Str("conv_id", conversationID).Msg("Failed to clear WhatsApp unread count on MarkChatAsRead")
			return false
		}
		return cleared
	case action.Read != nil && !*action.Read:
		if convo.UnreadCount == 0 {
			convo.UnreadCount = 1
			if uerr := b.store.UpsertConversation(convo); uerr != nil {
				b.logger.Warn().Err(uerr).Str("conv_id", conversationID).Msg("Failed to mark WhatsApp conversation unread on MarkChatAsRead")
				return false
			}
			return true
		}
	}
	return false
}

func (b *Bridge) getConversationOrAliasLocked(conversationID string) (*db.Conversation, string, error) {
	convo, err := b.store.GetConversation(conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		if resolved, rerr := b.store.ResolveMergedConversationID(conversationID); rerr == nil && resolved != "" {
			conversationID = resolved
			convo, err = b.store.GetConversation(conversationID)
		}
	}
	return convo, conversationID, err
}

func (b *Bridge) clearUnreadAfterOutgoingSend(conversationID string, sentTSMS int64) {
	cleared, err := b.clearConversationUnreadIfReadUpTo(conversationID, sentTSMS, true)
	if err != nil {
		b.logger.Warn().Err(err).Str("conv_id", conversationID).Msg("Failed to clear WhatsApp unread count after send")
		return
	}
	if cleared && b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
}

func (b *Bridge) clearConversationUnreadIfReadUpTo(conversationID string, readUpToMS int64, requireAtLeastLastTS bool) (bool, error) {
	if b == nil || b.store == nil || strings.TrimSpace(conversationID) == "" {
		return false, nil
	}
	b.convWriteMu.Lock()
	defer b.convWriteMu.Unlock()
	return b.clearConversationUnreadIfReadUpToLocked(conversationID, readUpToMS, requireAtLeastLastTS)
}

func (b *Bridge) clearConversationUnreadIfReadUpToLocked(conversationID string, readUpToMS int64, requireAtLeastLastTS bool) (bool, error) {
	if b == nil || b.store == nil || strings.TrimSpace(conversationID) == "" {
		return false, nil
	}
	convo, resolvedID, err := b.getConversationOrAliasLocked(conversationID)
	conversationID = resolvedID
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if convo == nil || convo.UnreadCount <= 0 {
		return false, nil
	}
	if requireAtLeastLastTS && readUpToMS < convo.LastMessageTS {
		return false, nil
	}
	if readUpToMS > 0 {
		newer, err := b.hasNewerIncomingMessageAfter(conversationID, readUpToMS)
		if err != nil {
			return false, err
		}
		if newer {
			return false, nil
		}
	}
	convo.UnreadCount = 0
	if err := b.store.UpsertConversation(convo); err != nil {
		return false, err
	}
	return true, nil
}

func (b *Bridge) hasNewerIncomingMessageAfter(conversationID string, afterMS int64) (bool, error) {
	if b == nil || b.store == nil || strings.TrimSpace(conversationID) == "" {
		return false, nil
	}
	const pageSize = 200
	cursorMS := afterMS
	cursorID := ""
	for {
		msgs, err := b.store.GetMessagesByConversationAfter(conversationID, cursorMS, cursorID, pageSize)
		if err != nil {
			return false, err
		}
		for _, m := range msgs {
			if m == nil {
				continue
			}
			if !m.IsFromMe && !isTombstoneMessageStatus(m.Status) {
				return true, nil
			}
		}
		if len(msgs) < pageSize {
			return false, nil
		}
		last := msgs[len(msgs)-1]
		cursorMS = last.TimestampMS
		cursorID = last.MessageID
	}
}

func isTombstoneMessageStatus(status string) bool {
	upper := strings.ToUpper(strings.TrimSpace(status))
	return strings.HasPrefix(upper, "TOMBSTONE_") || strings.HasPrefix(upper, "MESSAGE_STATUS_TOMBSTONE_")
}

func markChatAsReadRangeTimestampMS(r *waSyncAction.SyncActionMessageRange) int64 {
	if r == nil {
		return 0
	}
	ts := r.GetLastMessageTimestamp()
	for _, m := range r.GetMessages() {
		if m != nil && m.GetTimestamp() > ts {
			ts = m.GetTimestamp()
		}
	}
	return normalizeWhatsAppProtoTimestampMS(ts)
}

func normalizeWhatsAppProtoTimestampMS(ts int64) int64 {
	if ts <= 0 {
		return 0
	}
	if ts < 1_000_000_000_000 {
		return ts * 1000
	}
	return ts
}

func receiptStatus(receiptType watypes.ReceiptType) (string, bool) {
	switch receiptType {
	case watypes.ReceiptTypeDelivered, watypes.ReceiptTypeSender:
		return "delivered", true
	case watypes.ReceiptTypeRead, watypes.ReceiptTypeReadSelf, watypes.ReceiptTypePlayed, watypes.ReceiptTypePlayedSelf:
		return "read", true
	case watypes.ReceiptTypeServerError:
		return "failed", true
	default:
		return "", false
	}
}

func shouldUpgradeStatus(current, next string) bool {
	if strings.EqualFold(strings.TrimSpace(next), "failed") {
		return statusRank(current) <= 1
	}
	return statusRank(next) > statusRank(current)
}

func statusRank(status string) int {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "", "OUTGOING_SENDING":
		return 0
	case "SENT", "OUTGOING_SENT":
		return 1
	case "DELIVERED", "OUTGOING_DELIVERED":
		return 2
	case "READ", "OUTGOING_READ":
		return 3
	case "FAILED", "OUTGOING_FAILED":
		return 1
	default:
		return 0
	}
}

func (b *Bridge) handleChatPresence(evt *waevents.ChatPresence) {
	if evt == nil || b.callbacks.OnTypingChange == nil {
		return
	}
	conversationID := waConversationID(b.canonicalJID(evt.Chat))
	senderJID := b.canonicalJID(evt.Sender)
	senderNumber := b.addressForJID(senderJID)
	senderName := b.contactDisplayName(senderJID, "")
	if senderName == "" {
		senderName = strings.TrimSpace(senderJID.User)
	}
	typing := evt.State == watypes.ChatPresenceComposing
	b.callbacks.OnTypingChange(conversationID, senderName, senderNumber, typing)
}

func (b *Bridge) handleJoinedGroup(evt *waevents.JoinedGroup) {
	if b == nil || evt == nil || evt.JID.IsEmpty() {
		return
	}
	chatJID := b.normalizeConversationJID(evt.JID)
	if chatJID.Server != watypes.GroupServer {
		return
	}
	conversationID := waConversationID(chatJID)
	b.clearLeftGroup(conversationID)
	rev := b.invalidateGroupCacheAndBumpRevision(conversationID)
	b.mu.RLock()
	gen := b.clientGeneration
	b.mu.RUnlock()
	info := evt.GroupInfo
	info.JID = chatJID
	b.cacheJoinedGroupsForGenRev([]*watypes.GroupInfo{&info}, gen, map[string]uint64{conversationID: rev}, false)
	changed, ingressFrame, err := b.applySyncedGroupInfoWithTokenRev(nil, chatJID, &info, gen, rev, true, true, true)
	b.deliverGroupConversationIngress(chatJID, ingressFrame)
	if err != nil {
		b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to store joined WhatsApp group")
		return
	}
	if changed && b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
}

func (b *Bridge) handleGroupInfo(evt *waevents.GroupInfo) {
	if b == nil || evt == nil || evt.JID.IsEmpty() {
		return
	}
	chatJID := b.normalizeConversationJID(evt.JID)
	if chatJID.Server != watypes.GroupServer {
		return
	}
	conversationID := waConversationID(chatJID)
	ownJoined := b.didOwnAccountJoinGroup(evt)
	if ownJoined {
		b.clearLeftGroup(conversationID)
	} else if b.shouldSuppressLeftGroup(conversationID) {
		b.invalidateGroupCacheAndBumpRevision(conversationID)
		if delErr := b.deleteConversationLocked(conversationID); delErr != nil {
			b.logger.Debug().Err(delErr).Str("chat", chatJID.String()).Msg("Failed to delete suppressed WhatsApp group")
		}
		return
	}
	if b.didOwnAccountLeaveGroup(evt) {
		b.markLeftGroup(conversationID)
		b.invalidateGroupCacheAndBumpRevision(conversationID)
		if delErr := b.deleteConversationLocked(conversationID); delErr != nil {
			b.logger.Debug().Err(delErr).Str("chat", chatJID.String()).Msg("Failed to delete WhatsApp group after leave event")
			return
		}
		if b.callbacks.OnMessagesChange != nil {
			b.callbacks.OnMessagesChange(conversationID)
		}
		if b.callbacks.OnConversationsChange != nil {
			b.callbacks.OnConversationsChange()
		}
		return
	}
	hasSubject := evt.Name != nil
	membershipChanged := len(evt.Join) > 0 || len(evt.Leave) > 0
	if !hasSubject && !membershipChanged {
		return
	}
	rev := b.invalidateGroupCacheAndBumpRevision(conversationID)
	b.mu.RLock()
	gen := b.clientGeneration
	b.mu.RUnlock()
	subjectClearedNeedingEnrich := false
	if hasSubject || ownJoined {
		name := ""
		mode := subjectModeOmitted
		if evt.Name != nil {
			name = evt.Name.Name
			if strings.TrimSpace(name) != "" && !isRawGroupJIDTitle(chatJID, name) {
				mode = subjectModeExplicit
			} else {
				mode = subjectModeCleared
			}
		}
		createIfMissing := ownJoined || strings.TrimSpace(name) != ""
		changed, frame, err := b.upsertGroupConversationWithIngress(chatJID, name, groupUpsertOptions{
			subjectMode:     mode,
			createIfMissing: createIfMissing,
			expectedRev:     rev,
			checkRev:        true,
			forceEmitV2:     true,
		}, gen)
		b.deliverGroupConversationIngress(chatJID, frame)
		if err != nil {
			b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to update WhatsApp group metadata")
		} else if changed && b.callbacks.OnConversationsChange != nil {
			b.callbacks.OnConversationsChange()
		}
		if hasSubject && strings.TrimSpace(name) == "" {
			if existing, _ := b.getConversationLocked(conversationID); existing != nil && b.needsGroupEnrichment(chatJID, existing) {
				subjectClearedNeedingEnrich = true
			}
		}
	}
	if membershipChanged {
		if ownJoined {
			b.spawnGroupEnrich(chatJID, true, true)
		} else if existing, _ := b.getConversationLocked(conversationID); existing != nil {
			b.spawnGroupEnrich(chatJID, false, true)
		}
	} else if subjectClearedNeedingEnrich {
		b.spawnGroupEnrich(chatJID, ownJoined, false)
	}
}

func (b *Bridge) handleHistorySync(evt *waevents.HistorySync) {
	if evt == nil || evt.Data == nil {
		return
	}
	b.mu.RLock()
	cli := b.client
	gen := b.clientGeneration
	b.mu.RUnlock()
	if cli == nil {
		return
	}
	anyMetadataChanged := false
	touchedGroups := make(map[string]watypes.JID)
	totalMessages := 0
	parsedMessages := 0
	parseErrors := 0
	syncType := evt.Data.GetSyncType()
	applyHistoryUnread := syncType == waHistorySync.HistorySync_INITIAL_BOOTSTRAP || syncType == waHistorySync.HistorySync_RECENT
	for _, conversation := range evt.Data.GetConversations() {
		if conversation == nil {
			continue
		}
		rawID := conversation.GetID()
		rawName := conversation.GetName()
		rawDisplayName := conversation.GetDisplayName()
		if b.applyHistorySyncConversationMetadata(rawID, rawName, rawDisplayName, true) {
			anyMetadataChanged = true
		}

		historyUnread := 0
		var historyConvID string
		var existedBefore bool
		var prevLastTS int64
		if applyHistoryUnread {
			historyUnread = historySyncConversationUnreadCount(conversation)
			if historyUnread > 0 {
				if convJID, ok := b.parseNormalizedHistoryConversationJID(rawID, conversation.GetPnJID()); ok {
					historyConvID = waConversationID(convJID)
					if b.shouldSuppressLeftGroup(historyConvID) {
						historyConvID = ""
					} else if prevConv, err := b.getConversationLocked(historyConvID); err == nil && prevConv != nil {
						existedBefore = true
						prevLastTS = prevConv.LastMessageTS
					}
				}
			}
		}

		hadParsedMessage := false
		var maxParsedMS int64
		for _, item := range conversation.GetMessages() {
			webMsg := item.GetMessage()
			if webMsg == nil {
				continue
			}
			totalMessages++
			msgEvt, err := cli.ParseWebMessage(watypes.EmptyJID, webMsg)
			if err != nil {
				parseErrors++
				b.logger.Debug().Err(err).Msg("Failed to parse WhatsApp history sync message")
				continue
			}
			b.handleMessageWithoutIngress(msgEvt)
			parsedMessages++
			hadParsedMessage = true
			if msgTS := msgEvt.Info.Timestamp.UnixMilli(); msgTS > maxParsedMS {
				maxParsedMS = msgTS
			}
		}
		if historyUnread > 0 && historyConvID != "" && b.store != nil {
			historyLastMS := maxInt64(normalizeWhatsAppProtoTimestampMS(int64(conversation.GetLastMsgTimestamp())), maxParsedMS)
			b.convWriteMu.Lock()
			if convo, err := b.store.GetConversation(historyConvID); err == nil && convo != nil && convo.UnreadCount == 0 && (!existedBefore || historyLastMS > prevLastTS) {
				convo.UnreadCount = historyUnread
				if uerr := b.store.UpsertConversation(convo); uerr == nil {
					anyMetadataChanged = true
				}
			}
			b.convWriteMu.Unlock()
		}
		if hadParsedMessage {
			if chatJID, ok := b.parseNormalizedGroupJID(rawID); ok {
				conversationID := waConversationID(chatJID)
				if !b.shouldSuppressLeftGroup(conversationID) {
					if cached := b.cachedJoinedGroupEntryForGen(conversationID, gen); cached != nil && cached.info != nil {
						changed, frame, err := b.applySyncedGroupInfoWithTokenRev(nil, chatJID, cached.info, gen, cached.rev, true, false, false)
						b.deliverGroupConversationIngress(chatJID, frame)
						if err == nil && changed {
							anyMetadataChanged = true
						}
					} else {
						if b.applyHistorySyncConversationMetadata(rawID, rawName, rawDisplayName, true) {
							anyMetadataChanged = true
						}
						touchedGroups[conversationID] = chatJID
					}
				}
			}
		}
	}
	b.logger.Info().
		Str("sync_type", evt.Data.GetSyncType().String()).
		Int("conversations", len(evt.Data.GetConversations())).
		Int("messages", totalMessages).
		Int("parsed", parsedMessages).
		Int("parse_errors", parseErrors).
		Msg("Processed WhatsApp history sync payload")
	if anyMetadataChanged && b.callbacks.OnConversationsChange != nil {
		b.callbacks.OnConversationsChange()
	}
	if len(touchedGroups) > 0 && b.canStartAsyncGroupEnrich() {
		for conversationID, chatJID := range touchedGroups {
			convo, _ := b.getConversationLocked(conversationID)
			if convo != nil && b.needsGroupEnrichment(chatJID, convo) {
				b.spawnReconcileStoredGroupChats()
				break
			}
		}
	}
}

func (b *Bridge) parseNormalizedGroupJID(rawID string) (watypes.JID, bool) {
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return watypes.EmptyJID, false
	}
	chatJID, err := watypes.ParseJID(rawID)
	if err != nil {
		return watypes.EmptyJID, false
	}
	chatJID = b.normalizeConversationJID(chatJID)
	if chatJID.Server != watypes.GroupServer {
		return watypes.EmptyJID, false
	}
	return chatJID, true
}

func (b *Bridge) parseNormalizedHistoryConversationJID(rawID, rawPN string) (watypes.JID, bool) {
	rawID = strings.TrimSpace(rawID)
	rawPN = strings.TrimSpace(rawPN)
	var chosen watypes.JID
	if rawID != "" {
		if parsed, err := watypes.ParseJID(rawID); err == nil {
			chosen = parsed
		}
	}
	if rawPN != "" && (chosen.IsEmpty() || chosen.Server == watypes.HiddenUserServer) {
		if parsedPN, err := watypes.ParseJID(rawPN); err == nil && !parsedPN.IsEmpty() {
			chosen = parsedPN
		}
	}
	if chosen.IsEmpty() {
		return watypes.EmptyJID, false
	}
	return b.normalizeConversationJID(chosen), true
}

func historySyncConversationUnreadCount(conv *waHistorySync.Conversation) int {
	if conv == nil {
		return 0
	}
	if count := int(conv.GetUnreadCount()); count > 0 {
		return count
	}
	if conv.GetMarkedAsUnread() {
		return 1
	}
	return 0
}

func (b *Bridge) upsertConversationForMessage(evt *waevents.Message) (*db.Conversation, error) {
	return b.upsertConversationForMessageWithOptions(evt, false)
}

func (b *Bridge) upsertConversationForMessageWithOptions(evt *waevents.Message, deferGroupEnrich bool) (*db.Conversation, error) {
	chatJID := b.normalizeConversationJID(evt.Info.Chat)
	conversationID := waConversationID(chatJID)
	lastTS := evt.Info.Timestamp.UnixMilli()

	convo, needsEnrich, err := b.upsertConversationForMessageLocked(evt, chatJID, conversationID, lastTS)
	if err != nil {
		return nil, err
	}
	if needsEnrich && !deferGroupEnrich {
		b.spawnGroupEnrich(chatJID, true, false)
	}
	return convo, nil
}

func (b *Bridge) upsertConversationForMessageLocked(evt *waevents.Message, chatJID watypes.JID, conversationID string, lastTS int64) (*db.Conversation, bool, error) {
	b.convWriteMu.Lock()
	defer b.convWriteMu.Unlock()

	existing, _ := b.store.GetConversation(conversationID)

	convo := &db.Conversation{
		ConversationID: conversationID,
		IsGroup:        evt.Info.IsGroup,
		LastMessageTS:  lastTS,
		SourcePlatform: "whatsapp",
		Participants:   "[]",
	}
	if existing != nil {
		*convo = *existing
		convo.LastMessageTS = maxInt64(existing.LastMessageTS, lastTS)
		convo.IsGroup = evt.Info.IsGroup
		convo.SourcePlatform = "whatsapp"
	}

	if evt.Info.IsGroup {
		if convo.Name == "" {
			convo.Name = fallbackChatName(chatJID)
		}
		if convo.Participants == "" {
			convo.Participants = "[]"
		}
		if err := b.store.UpsertConversation(convo); err != nil {
			return nil, false, err
		}
		needsEnrich := chatJID.Server == watypes.GroupServer && (existing == nil || b.needsGroupEnrichment(chatJID, convo))
		return convo, needsEnrich, nil
	}

	name := b.contactDisplayName(chatJID, evt.Info.PushName)
	if shouldReplaceConversationName(convo.Name, name) {
		convo.Name = name
	}
	if strings.TrimSpace(convo.Name) == "" {
		// A LID with no known number, contact or push name has no name yet;
		// its JID stands in, as fallbackChatName gives a group, and a real
		// name replaces it when one arrives.
		convo.Name = fallbackChatName(chatJID)
	}
	if participants, err := marshalParticipants([]participantJSON{{
		Name:   firstNonEmpty(name, fallbackChatName(chatJID)),
		Number: b.addressForJID(chatJID),
	}}); err == nil && participants != "" {
		convo.Participants = participants
	}
	if err := b.store.UpsertConversation(convo); err != nil {
		return nil, false, err
	}
	return convo, false, nil
}

func (b *Bridge) canStartAsyncGroupEnrich() bool {
	b.mu.RLock()
	cli := b.client
	closed := b.closed
	paused := b.groupSyncPaused > 0
	connected := b.connected
	b.mu.RUnlock()
	return !closed && !paused && connected && cli != nil && clientIsConnected(cli)
}

func (b *Bridge) admitGroupSyncToken() (groupSyncToken, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.admitGroupSyncTokenLocked()
}

func (b *Bridge) admitGroupSyncTokenLocked() (groupSyncToken, bool) {
	if b.closed || b.groupSyncPaused > 0 || !b.connected || b.client == nil || !clientIsConnected(b.client) {
		return groupSyncToken{}, false
	}
	if b.groupSyncCtx == nil {
		b.groupSyncCtx, b.groupSyncCancel = context.WithCancel(context.Background())
	}
	return groupSyncToken{
		ctx: b.groupSyncCtx,
		cli: b.client,
		gen: b.clientGeneration,
	}, true
}

func (b *Bridge) stopGroupSyncLocked() {
	if b.groupSyncCancel != nil {
		b.groupSyncCancel()
		b.groupSyncCancel = nil
	}
	b.groupSyncCtx = nil
	b.groupEnrichMu.Lock()
	b.stopGroupRefreshTimerLocked()
	b.closeBulkLookupDoneLocked()
	b.groupEnrichMu.Unlock()
}

func (b *Bridge) isCurrentClientToken(token groupSyncToken) bool {
	if b == nil || token.cli == nil {
		return false
	}
	b.mu.RLock()
	current := !b.closed && b.groupSyncPaused == 0 && b.client == token.cli && b.clientGeneration == token.gen
	b.mu.RUnlock()
	return current
}

func (b *Bridge) isActiveGroupSyncToken(token groupSyncToken) bool {
	if token.ctx == nil || token.ctx.Err() != nil || token.cli == nil {
		return false
	}
	b.mu.RLock()
	active := !b.closed && b.groupSyncPaused == 0 && b.connected && b.client != nil && b.client == token.cli && b.clientGeneration == token.gen
	b.mu.RUnlock()
	return active && clientIsConnected(token.cli)
}

func (b *Bridge) isClosed() bool {
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	return closed
}

func (b *Bridge) nextSessionEpoch() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.v2SessionEpoch <= 0 {
		b.v2SessionEpoch = time.Now().UnixNano()
	}
	return b.v2SessionEpoch
}

func (b *Bridge) registerGroupSyncLocked() chan struct{} {
	done := make(chan struct{})
	b.groupSyncTasksMu.Lock()
	if b.groupSyncTasks == nil {
		b.groupSyncTasks = make(map[chan struct{}]struct{})
	}
	b.groupSyncTasks[done] = struct{}{}
	b.groupSyncTasksMu.Unlock()
	return done
}

func (b *Bridge) finishGroupSync(done chan struct{}) {
	b.groupSyncTasksMu.Lock()
	if b.groupSyncTasks != nil {
		delete(b.groupSyncTasks, done)
	}
	b.groupSyncTasksMu.Unlock()
	close(done)
}

func (b *Bridge) snapshotGroupSyncTasks() []chan struct{} {
	b.groupSyncTasksMu.Lock()
	defer b.groupSyncTasksMu.Unlock()
	if len(b.groupSyncTasks) == 0 {
		return nil
	}
	pending := make([]chan struct{}, 0, len(b.groupSyncTasks))
	for ch := range b.groupSyncTasks {
		pending = append(pending, ch)
	}
	return pending
}

func waitGroupSyncTasks(pending []chan struct{}) {
	for _, ch := range pending {
		<-ch
	}
}

func (b *Bridge) waitGroupSync() {
	waitGroupSyncTasks(b.snapshotGroupSyncTasks())
}

func (b *Bridge) isActiveGroupSyncTokenLocked(token groupSyncToken) bool {
	if token.ctx == nil || token.ctx.Err() != nil || token.cli == nil {
		return false
	}
	return !b.closed && b.groupSyncPaused == 0 && b.connected && b.client != nil && b.client == token.cli && b.clientGeneration == token.gen && clientIsConnected(token.cli)
}

func (b *Bridge) spawnReconcileStoredGroupChats() {
	if b == nil || b.store == nil {
		return
	}
	b.mu.Lock()
	token, ok := b.admitGroupSyncTokenLocked()
	if !ok {
		b.mu.Unlock()
		return
	}
	b.groupEnrichMu.Lock()
	if b.groupReconcileQueued {
		b.groupEnrichMu.Unlock()
		b.mu.Unlock()
		return
	}
	b.groupReconcileQueued = true
	b.groupEnrichMu.Unlock()
	done := b.registerGroupSyncLocked()
	b.mu.Unlock()

	go func() {
		changed, pendingIngress, fallbackTargets := func() (bool, []*groupConversationIngressFrame, []watypes.JID) {
			defer b.finishGroupSync(done)
			return b.reconcileStoredGroupChatsPhase(token)
		}()
		if !b.deliverGroupConversationIngressFrames(pendingIngress) {
			return
		}
		if changed && b.callbacks.OnConversationsChange != nil && !b.isClosed() {
			b.callbacks.OnConversationsChange()
		}
		for _, chatJID := range fallbackTargets {
			if b.isGroupEnrichGloballyBlocked() {
				break
			}
			b.mu.Lock()
			active := b.isActiveGroupSyncTokenLocked(token)
			var subDone chan struct{}
			if active {
				subDone = b.registerGroupSyncLocked()
			}
			b.mu.Unlock()
			if !active {
				break
			}
			subChanged, subFrames := func() (bool, []*groupConversationIngressFrame) {
				defer b.finishGroupSync(subDone)
				return b.enrichGroupConversationForTokenWithIngress(token, chatJID, false, false)
			}()
			if !b.deliverGroupConversationIngressFrames(subFrames) {
				break
			}
			if subChanged && b.callbacks.OnConversationsChange != nil && !b.isClosed() {
				b.callbacks.OnConversationsChange()
			}
		}
	}()
}

func (b *Bridge) spawnGroupEnrich(chatJID watypes.JID, createIfMissing, forceRefresh bool) {
	if b == nil || b.store == nil {
		return
	}
	b.mu.Lock()
	token, ok := b.admitGroupSyncTokenLocked()
	if !ok {
		b.mu.Unlock()
		return
	}
	b.spawnGroupEnrichLocked(token, chatJID, createIfMissing, forceRefresh)
	b.mu.Unlock()
}

func (b *Bridge) spawnGroupEnrichLocked(token groupSyncToken, chatJID watypes.JID, createIfMissing, forceRefresh bool) {
	done := b.registerGroupSyncLocked()
	go func() {
		changed, pendingIngress := func() (bool, []*groupConversationIngressFrame) {
			defer b.finishGroupSync(done)
			return b.enrichGroupConversationForTokenWithIngress(token, chatJID, createIfMissing, forceRefresh)
		}()
		b.deliverGroupConversationIngressFrames(pendingIngress)
		if changed && b.callbacks.OnConversationsChange != nil && !b.isClosed() {
			b.callbacks.OnConversationsChange()
		}
	}()
}

func (b *Bridge) getConversationLocked(conversationID string) (*db.Conversation, error) {
	if b == nil || b.store == nil {
		return nil, sql.ErrNoRows
	}
	b.convWriteMu.Lock()
	defer b.convWriteMu.Unlock()
	return b.store.GetConversation(conversationID)
}

func (b *Bridge) deleteConversationLocked(conversationID string) error {
	if b == nil || b.store == nil || b.KeepLeftGroups {
		return nil
	}
	b.convWriteMu.Lock()
	defer b.convWriteMu.Unlock()
	return b.store.DeleteConversation(conversationID)
}

func (b *Bridge) applyHistorySyncConversationMetadata(rawID, rawName, rawDisplayName string, onlyIfExists bool) bool {
	if b == nil || b.store == nil {
		return false
	}
	chatJID, ok := b.parseNormalizedGroupJID(rawID)
	if !ok {
		return false
	}
	conversationID := waConversationID(chatJID)
	if b.shouldSuppressLeftGroup(conversationID) {
		return false
	}
	name := ""
	for _, candidate := range []string{rawName, rawDisplayName} {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && !isRawGroupJIDTitle(chatJID, candidate) {
			name = candidate
			break
		}
	}
	if name == "" {
		return false
	}
	changed, err := b.upsertGroupConversationOptions(chatJID, name, groupUpsertOptions{
		subjectMode:     subjectModeHistory,
		createIfMissing: !onlyIfExists,
	})
	if err != nil {
		b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to apply WhatsApp history sync group name")
		return false
	}
	return changed
}

// reconcileStoredGroupChats refreshes stored WhatsApp group subjects and
// participants on connect using a single GetJoinedGroups query, falling back to
// rate-limited per-group lookups only for groups absent from that response.
func (b *Bridge) reconcileStoredGroupChats() {
	token, ok := b.admitGroupSyncToken()
	if !ok {
		return
	}
	changed, pendingIngress, fallbackTargets := b.reconcileStoredGroupChatsPhase(token)
	if !b.deliverGroupConversationIngressFrames(pendingIngress) {
		return
	}
	if b.runGroupFallbackTargetsSync(token, fallbackTargets) {
		changed = true
	}
	if changed && b.callbacks.OnConversationsChange != nil && !b.isClosed() {
		b.callbacks.OnConversationsChange()
	}
}

func (b *Bridge) reconcileStoredGroupChatsForToken(token groupSyncToken) bool {
	changed, pendingIngress, fallbackTargets := b.reconcileStoredGroupChatsPhase(token)
	if !b.deliverGroupConversationIngressFrames(pendingIngress) {
		return changed
	}
	if b.runGroupFallbackTargetsSync(token, fallbackTargets) {
		changed = true
	}
	return changed
}

func (b *Bridge) runGroupFallbackTargetsSync(token groupSyncToken, fallbackTargets []watypes.JID) bool {
	anyChanged := false
	for _, chatJID := range fallbackTargets {
		if !b.isActiveGroupSyncToken(token) || b.isGroupEnrichGloballyBlocked() {
			break
		}
		changed, subFrames := b.enrichGroupConversationForTokenWithIngress(token, chatJID, false, false)
		if changed {
			anyChanged = true
		}
		if !b.deliverGroupConversationIngressFrames(subFrames) {
			break
		}
	}
	return anyChanged
}

func (b *Bridge) reconcileStoredGroupChatsPhase(token groupSyncToken) (bool, []*groupConversationIngressFrame, []watypes.JID) {
	if b == nil || b.store == nil {
		return false, nil, nil
	}
	b.groupReconcileMu.Lock()
	defer b.groupReconcileMu.Unlock()

	b.groupEnrichMu.Lock()
	b.groupReconcileQueued = false
	b.groupEnrichMu.Unlock()

	if !b.isActiveGroupSyncToken(token) {
		return false, nil, nil
	}

	var groups []*watypes.GroupInfo
	var err error
	var revsAtStart map[string]uint64
	reusedFromCache := false
	if cachedMap, reuse := b.reusableJoinedGroupsSnapshot(token.gen); reuse {
		reusedFromCache = true
		groups = make([]*watypes.GroupInfo, 0, len(cachedMap))
		revsAtStart = make(map[string]uint64, len(cachedMap))
		for convID, entry := range cachedMap {
			if entry.info != nil {
				groups = append(groups, entry.info)
				revsAtStart[convID] = entry.rev
			}
		}
	} else {
		var claimed bool
		if b.waitForGroupRPCSlot(token) {
			revsAtStart, claimed = b.claimBulkGroupRPCDispatch(token)
		}
		if !claimed {
			err = whatsmeow.ErrIQRateOverLimit
		} else {
			rpcCtx, cancel := context.WithTimeout(token.ctx, joinedGroupsSyncTimeout)
			groups, err = getJoinedGroups(token.cli, rpcCtx)
			cancel()
			if !b.isActiveGroupSyncToken(token) {
				b.endBulkGroupLookup()
				return false, nil, nil
			}
			if err != nil {
				b.logger.Debug().Err(err).Msg("Failed to fetch joined WhatsApp groups for reconciliation")
				if isGroupRateLimitError(err) {
					b.recordGroupRateLimitBackoffForToken(token)
				}
				b.endBulkGroupLookup()
			} else {
				accepted := b.cacheJoinedGroupsForTokenRev(groups, &token, token.gen, revsAtStart, true)
				b.endBulkGroupLookup()
				b.persistGroupWhatsmeowIdentityMetadata(token, accepted)
			}
		}
	}

	joinedByID := make(map[string]*watypes.GroupInfo, len(groups))
	for _, group := range groups {
		if group == nil || group.JID.IsEmpty() {
			continue
		}
		chatJID := b.normalizeConversationJID(group.JID)
		if chatJID.Server != watypes.GroupServer {
			continue
		}
		joinedByID[waConversationID(chatJID)] = group
	}

	conversations, storeErr := b.store.ListConversationsByPlatform("whatsapp", 1000000)
	if storeErr != nil {
		b.logger.Debug().Err(storeErr).Msg("Failed to list WhatsApp conversations for group reconciliation")
		return false, nil, nil
	}

	anyChanged := false
	var pendingIngress []*groupConversationIngressFrame
	var fallbackTargets []watypes.JID
	for _, convo := range conversations {
		if !b.isActiveGroupSyncToken(token) {
			return anyChanged, pendingIngress, nil
		}
		if convo == nil || b.shouldSuppressLeftGroup(convo.ConversationID) {
			continue
		}
		chatJID, parseErr := parseConversationJID(convo.ConversationID)
		if parseErr != nil {
			continue
		}
		chatJID = b.normalizeConversationJID(chatJID)
		if chatJID.Server != watypes.GroupServer {
			continue
		}
		convID := waConversationID(chatJID)
		if group, ok := joinedByID[convID]; ok {
			changed, frame, upsertErr := b.applySyncedGroupInfoWithTokenRev(&token, chatJID, group, token.gen, revsAtStart[convID], true, false, !reusedFromCache)
			if frame != nil {
				pendingIngress = append(pendingIngress, frame)
			}
			if upsertErr != nil {
				b.logger.Debug().Err(upsertErr).Str("chat", chatJID.String()).Msg("Failed to reconcile WhatsApp group metadata")
				continue
			}
			if changed {
				anyChanged = true
			}
			continue
		}
		emittedV2 := false
		if isRawGroupJIDTitle(chatJID, convo.Name) && convo.Participants != "" && convo.Participants != "[]" {
			changed, frame, upsertErr := b.upsertGroupConversationWithIngress(chatJID, "", groupUpsertOptions{
				subjectMode:     subjectModeOmitted,
				createIfMissing: false,
				token:           &token,
			}, token.gen)
			if frame != nil {
				pendingIngress = append(pendingIngress, frame)
				emittedV2 = true
			}
			if upsertErr == nil && changed {
				anyChanged = true
				convo, _ = b.getConversationLocked(convo.ConversationID)
			}
		}
		if !emittedV2 && b.hasPendingV2GroupEmit(convID, token.gen) {
			_, frame, upsertErr := b.upsertGroupConversationWithIngress(chatJID, "", groupUpsertOptions{
				subjectMode:     subjectModeOmitted,
				createIfMissing: false,
				token:           &token,
				forceEmitV2:     true,
			}, token.gen)
			if frame != nil {
				pendingIngress = append(pendingIngress, frame)
			} else if upsertErr != nil {
				b.logger.Debug().Err(upsertErr).Str("chat", chatJID.String()).Msg("Failed to rebuild pending WhatsApp group v2 frame")
			}
		}
		if err == nil && convo != nil && b.needsGroupEnrichment(chatJID, convo) {
			fallbackTargets = append(fallbackTargets, chatJID)
		}
	}

	return anyChanged, pendingIngress, fallbackTargets
}

func (b *Bridge) enrichGroupConversation(chatJID watypes.JID) {
	b.enrichGroupConversationWithOptions(chatJID, true, false)
}

func (b *Bridge) enrichGroupConversationWithOptions(chatJID watypes.JID, createIfMissing, forceRefresh bool) {
	token, ok := b.admitGroupSyncToken()
	if !ok {
		return
	}
	changed, pendingIngress := b.enrichGroupConversationForTokenWithIngress(token, chatJID, createIfMissing, forceRefresh)
	b.deliverGroupConversationIngressFrames(pendingIngress)
	if changed && b.callbacks.OnConversationsChange != nil && !b.isClosed() {
		b.callbacks.OnConversationsChange()
	}
}

func (b *Bridge) enrichGroupConversationForToken(token groupSyncToken, chatJID watypes.JID, createIfMissing, forceRefresh bool) bool {
	changed, pendingIngress := b.enrichGroupConversationForTokenWithIngress(token, chatJID, createIfMissing, forceRefresh)
	b.deliverGroupConversationIngressFrames(pendingIngress)
	return changed
}

func (b *Bridge) enrichGroupConversationForTokenWithIngress(token groupSyncToken, chatJID watypes.JID, createIfMissing, forceRefresh bool) (bool, []*groupConversationIngressFrame) {
	if b == nil || b.store == nil {
		return false, nil
	}
	chatJID = b.normalizeConversationJID(chatJID)
	if chatJID.IsEmpty() || chatJID.Server != watypes.GroupServer {
		return false, nil
	}
	conversationID := waConversationID(chatJID)
	if !b.isActiveGroupSyncToken(token) || b.shouldSuppressLeftGroup(conversationID) {
		return false, nil
	}
	var pendingIngress []*groupConversationIngressFrame
	if !forceRefresh {
		if applied, changed, frame := b.applyCachedGroupInfoIfPresent(&token, chatJID, conversationID, token.gen, createIfMissing); applied {
			if frame != nil {
				pendingIngress = append(pendingIngress, frame)
			}
			return changed, pendingIngress
		}
		if b.waitForInFlightBulkLookup(token) {
			if !b.isActiveGroupSyncToken(token) || b.shouldSuppressLeftGroup(conversationID) {
				return false, pendingIngress
			}
			if applied, changed, frame := b.applyCachedGroupInfoIfPresent(&token, chatJID, conversationID, token.gen, createIfMissing); applied {
				if frame != nil {
					pendingIngress = append(pendingIngress, frame)
				}
				return changed, pendingIngress
			}
		}
	}

	const maxFollowUpPasses = 4
	anyChanged := false
	curCreateIfMissing := createIfMissing
	curForceRefresh := forceRefresh
	for pass := 0; pass < maxFollowUpPasses; pass++ {
		if !b.tryAcquireGroupEnrich(token, conversationID, chatJID, curCreateIfMissing, curForceRefresh) {
			return anyChanged, pendingIngress
		}
		attempted := false
		deferredForTimer := false
		var rpcErr error
		func() {
			defer func() {
				b.finishGroupEnrich(token, conversationID, attempted, rpcErr)
			}()
			if !curForceRefresh {
				if skip, changed, frame := b.trySatisfyGroupFromCacheOrDB(&token, chatJID, conversationID, curCreateIfMissing); skip {
					if frame != nil {
						pendingIngress = append(pendingIngress, frame)
					}
					if changed {
						anyChanged = true
					}
					return
				}
			}
			if !b.waitForGroupRPCSlot(token) {
				if curForceRefresh {
					b.queuePendingGroupRefresh(token, conversationID, chatJID, curCreateIfMissing)
					deferredForTimer = true
				}
				return
			}
			if !b.isActiveGroupSyncToken(token) || b.shouldSuppressLeftGroup(conversationID) {
				return
			}
			if !curForceRefresh {
				if b.waitForInFlightBulkLookup(token) {
					if !b.isActiveGroupSyncToken(token) || b.shouldSuppressLeftGroup(conversationID) {
						return
					}
				}
				if skip, changed, frame := b.trySatisfyGroupFromCacheOrDB(&token, chatJID, conversationID, curCreateIfMissing); skip {
					if frame != nil {
						pendingIngress = append(pendingIngress, frame)
					}
					if changed {
						anyChanged = true
					}
					return
				}
			}
			revAtStart, claimed := b.claimGroupRPCDispatchForGroup(token, conversationID)
			if !claimed {
				if curForceRefresh {
					b.queuePendingGroupRefresh(token, conversationID, chatJID, curCreateIfMissing)
					deferredForTimer = true
				}
				return
			}

			attempted = true
			rpcCtx, cancel := context.WithTimeout(token.ctx, joinedGroupsSyncTimeout)
			info, err := getGroupInfo(token.cli, rpcCtx, chatJID)
			cancel()
			rpcErr = err
			if err != nil {
				b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to fetch WhatsApp group info")
				if curForceRefresh && !b.shouldSkipGroupCooldown(&token, err) && (isGroupRateLimitError(err) || b.isGroupEnrichGloballyBlocked()) {
					b.queuePendingGroupRefresh(token, conversationID, chatJID, curCreateIfMissing)
					deferredForTimer = true
				}
				return
			}
			if info == nil || !b.isActiveGroupSyncToken(token) || b.shouldSuppressLeftGroup(conversationID) {
				return
			}
			cachedInfo := *info
			if cachedInfo.JID.IsEmpty() {
				cachedInfo.JID = chatJID
			}
			accepted := b.cacheJoinedGroupsForTokenRev([]*watypes.GroupInfo{&cachedInfo}, &token, token.gen, map[string]uint64{conversationID: revAtStart}, false)
			b.persistGroupWhatsmeowIdentityMetadata(token, accepted)
			changed, frame, err := b.applySyncedGroupInfoWithTokenRev(&token, chatJID, &cachedInfo, token.gen, revAtStart, true, curCreateIfMissing, true)
			if frame != nil {
				pendingIngress = append(pendingIngress, frame)
			}
			if err != nil {
				b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to store WhatsApp group info")
				return
			}
			if changed {
				anyChanged = true
			}
		}()

		if deferredForTimer {
			break
		}
		if pass+1 >= maxFollowUpPasses {
			b.armPendingGroupRefreshTimerIfQueued(token, conversationID)
			break
		}
		pending, hasPending := b.popEligiblePendingGroupRefresh(token, conversationID)
		if !hasPending {
			break
		}
		curCreateIfMissing = curCreateIfMissing || pending.createIfMissing
		curForceRefresh = true
	}
	return anyChanged, pendingIngress
}

func (b *Bridge) trySatisfyGroupFromCacheOrDB(token *groupSyncToken, chatJID watypes.JID, conversationID string, createIfMissing bool) (skip bool, changed bool, frame *groupConversationIngressFrame) {
	if applied, changed, frame := b.applyCachedGroupInfoIfPresent(token, chatJID, conversationID, token.gen, createIfMissing); applied {
		return true, changed, frame
	}
	existing, _ := b.getConversationLocked(conversationID)
	if existing != nil && !b.needsGroupEnrichment(chatJID, existing) {
		return true, false, nil
	}
	if existing == nil && !createIfMissing {
		return true, false, nil
	}
	return false, false, nil
}

func (b *Bridge) applyCachedGroupInfoIfPresent(token *groupSyncToken, chatJID watypes.JID, conversationID string, gen uint64, createIfMissing bool) (applied bool, changed bool, frame *groupConversationIngressFrame) {
	entry := b.cachedJoinedGroupEntryForGen(conversationID, gen)
	if entry == nil || entry.info == nil {
		return false, false, nil
	}
	if len(entry.info.Participants) == 0 && entry.info.ParticipantCount > 0 && !b.hasEmptyParticipantsSynced(conversationID) {
		existing, _ := b.getConversationLocked(conversationID)
		if existing != nil && !isRawGroupJIDTitle(chatJID, existing.Name) {
			return false, false, nil
		}
	}
	changed, frame, err := b.applySyncedGroupInfoWithTokenRev(token, chatJID, entry.info, gen, entry.rev, true, createIfMissing, false)
	if err != nil {
		b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to store cached WhatsApp group info")
		return true, false, frame
	}
	return true, changed, frame
}

func (b *Bridge) applySyncedGroupInfoWithTokenRev(
	token *groupSyncToken,
	chatJID watypes.JID,
	info *watypes.GroupInfo,
	gen uint64,
	expectedRev uint64,
	checkRev bool,
	createIfMissing bool,
	recordEmptyAttempt bool,
) (bool, *groupConversationIngressFrame, error) {
	if info == nil {
		return false, nil, nil
	}
	if token != nil && !b.isActiveGroupSyncToken(*token) {
		return false, nil, nil
	}
	b.groupEnrichMu.Lock()
	stale := gen < b.groupEnrichGen || (checkRev && b.groupRevision[waConversationID(chatJID)] != expectedRev)
	b.groupEnrichMu.Unlock()
	if stale {
		return false, nil, nil
	}
	conversationID := waConversationID(chatJID)
	subject := strings.TrimSpace(info.Name)
	mode := subjectModeOmitted
	if subject != "" && !isRawGroupJIDTitle(chatJID, subject) {
		mode = subjectModeExplicit
	}
	if subject != "" && !isRawGroupJIDTitle(chatJID, subject) && len(info.Participants) == 0 {
		if recordEmptyAttempt {
			b.recordEmptyParticipantsSyncedForGen(conversationID, gen, info.ParticipantCount)
		}
	} else if len(info.Participants) > 0 {
		b.clearEmptyParticipantsSyncedForGen(conversationID, gen)
	}
	return b.upsertGroupConversationWithIngress(chatJID, subject, groupUpsertOptions{
		subjectMode:     mode,
		participants:    info.Participants,
		createIfMissing: createIfMissing,
		token:           token,
		expectedRev:     expectedRev,
		checkRev:        checkRev,
		forceEmitV2:     true,
	}, gen)
}

func (b *Bridge) reserveGroupRPCSlot(token groupSyncToken) bool {
	if !b.waitForGroupRPCSlot(token) {
		return false
	}
	return b.claimGroupRPCDispatch(token)
}

func (b *Bridge) waitForGroupRPCSlot(token groupSyncToken) bool {
	if !b.isActiveGroupSyncToken(token) {
		return false
	}
	b.groupEnrichMu.Lock()
	now := time.Now()
	if token.gen < b.groupEnrichGen || (token.ctx != nil && token.ctx.Err() != nil) || now.Before(b.groupEnrichBlockedUntil) {
		b.groupEnrichMu.Unlock()
		return false
	}
	var wait time.Duration
	if now.Before(b.groupEnrichNextAt) {
		wait = b.groupEnrichNextAt.Sub(now)
		if maxGroupEnrichQueueWait > 0 && wait > maxGroupEnrichQueueWait {
			b.groupEnrichMu.Unlock()
			return false
		}
		b.groupEnrichNextAt = b.groupEnrichNextAt.Add(groupEnrichMinSpacing)
	} else {
		b.groupEnrichNextAt = now.Add(groupEnrichMinSpacing)
	}
	if !b.groupEnrichLastDispatchAt.IsZero() && groupEnrichMinSpacing > 0 {
		if elapsed := now.Sub(b.groupEnrichLastDispatchAt); elapsed < groupEnrichMinSpacing {
			if rem := groupEnrichMinSpacing - elapsed; rem > wait {
				wait = rem
			}
		}
	}
	if wait <= 0 {
		b.groupEnrichMu.Unlock()
		return true
	}
	blockedCh := b.ensureGroupBlockedChLocked()
	b.groupEnrichMu.Unlock()

	return waitGroupEnrichSpacing(token.ctx, wait, blockedCh)
}

func (b *Bridge) ensureGroupBlockedChLocked() chan struct{} {
	if b.groupEnrichBlockedCh == nil {
		b.groupEnrichBlockedCh = make(chan struct{})
	}
	return b.groupEnrichBlockedCh
}

func (b *Bridge) claimGroupRPCDispatch(token groupSyncToken) bool {
	return b.claimGroupRPCDispatchWithState(token, nil)
}

func (b *Bridge) claimBulkGroupRPCDispatch(token groupSyncToken) (map[string]uint64, bool) {
	var revsAtStart map[string]uint64
	ok := b.claimGroupRPCDispatchWithState(token, func() {
		revsAtStart = make(map[string]uint64, len(b.groupRevision))
		for k, v := range b.groupRevision {
			revsAtStart[k] = v
		}
		b.groupBulkLookupInFlight = true
		if b.groupBulkLookupDoneCh == nil {
			b.groupBulkLookupDoneCh = make(chan struct{})
		}
	})
	return revsAtStart, ok
}

func (b *Bridge) claimGroupRPCDispatchForGroup(token groupSyncToken, conversationID string) (uint64, bool) {
	var revAtStart uint64
	ok := b.claimGroupRPCDispatchWithState(token, func() {
		revAtStart = b.groupRevision[conversationID]
	})
	return revAtStart, ok
}

func (b *Bridge) claimGroupRPCDispatchWithState(token groupSyncToken, onClaimLocked func()) bool {
	for {
		if !b.isActiveGroupSyncToken(token) {
			return false
		}
		b.groupEnrichMu.Lock()
		now := time.Now()
		if (token.ctx != nil && token.ctx.Err() != nil) || token.gen < b.groupEnrichGen || now.Before(b.groupEnrichBlockedUntil) {
			b.groupEnrichMu.Unlock()
			return false
		}
		if !b.groupEnrichLastDispatchAt.IsZero() && groupEnrichMinSpacing > 0 {
			if elapsed := now.Sub(b.groupEnrichLastDispatchAt); elapsed < groupEnrichMinSpacing {
				rem := groupEnrichMinSpacing - elapsed
				blockedCh := b.ensureGroupBlockedChLocked()
				b.groupEnrichMu.Unlock()
				if !waitGroupEnrichSpacing(token.ctx, rem, blockedCh) {
					return false
				}
				continue
			}
		}
		b.groupEnrichLastDispatchAt = now
		if onClaimLocked != nil {
			onClaimLocked()
		}
		b.groupEnrichMu.Unlock()
		return true
	}
}

func (b *Bridge) tryAcquireGroupEnrich(token groupSyncToken, conversationID string, chatJID watypes.JID, createIfMissing, forceRefresh bool) bool {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	now := time.Now()
	if token.gen < b.groupEnrichGen || (token.ctx != nil && token.ctx.Err() != nil) {
		return false
	}
	if b.groupEnrichInFlight == nil {
		b.groupEnrichInFlight = make(map[string]uint64)
	}
	if b.groupEnrichCooldownUntil == nil {
		b.groupEnrichCooldownUntil = make(map[string]time.Time)
	}
	if now.Before(b.groupEnrichBlockedUntil) {
		if forceRefresh {
			b.recordPendingGroupRefreshLocked(token, conversationID, chatJID, createIfMissing, b.groupEnrichBlockedUntil.Sub(now))
		}
		return false
	}
	if inFlightGen, ok := b.groupEnrichInFlight[conversationID]; ok && inFlightGen >= token.gen {
		if forceRefresh {
			b.recordPendingGroupRefreshLocked(token, conversationID, chatJID, createIfMissing, 0)
		}
		return false
	}
	if !forceRefresh {
		if until, ok := b.groupEnrichCooldownUntil[conversationID]; ok && now.Before(until) {
			return false
		}
	} else if until, ok := b.groupEnrichCooldownUntil[conversationID]; ok && now.Before(until) {
		// Forced refresh takes precedence over normal stale cooldown once any active call finishes.
		delete(b.groupEnrichCooldownUntil, conversationID)
	}
	b.groupEnrichInFlight[conversationID] = token.gen
	return true
}

func (b *Bridge) queuePendingGroupRefresh(token groupSyncToken, conversationID string, chatJID watypes.JID, createIfMissing bool) {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if token.gen < b.groupEnrichGen {
		return
	}
	now := time.Now()
	var delay time.Duration
	if now.Before(b.groupEnrichBlockedUntil) {
		delay = b.groupEnrichBlockedUntil.Sub(now)
	} else {
		delay = groupEnrichMinSpacing
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
	}
	b.recordPendingGroupRefreshLocked(token, conversationID, chatJID, createIfMissing, delay)
}

func (b *Bridge) recordPendingGroupRefreshLocked(token groupSyncToken, conversationID string, chatJID watypes.JID, createIfMissing bool, retryDelay time.Duration) {
	if b.groupEnrichPendingRefresh == nil {
		b.groupEnrichPendingRefresh = make(map[string]groupPendingRefresh)
	}
	prev := b.groupEnrichPendingRefresh[conversationID]
	b.groupEnrichPendingRefresh[conversationID] = groupPendingRefresh{
		chatJID:         chatJID,
		createIfMissing: prev.createIfMissing || createIfMissing,
	}
	if retryDelay > 0 {
		b.schedulePendingGroupRefreshTimerLocked(token, retryDelay)
	}
}

func (b *Bridge) schedulePendingGroupRefreshTimerLocked(token groupSyncToken, delay time.Duration) {
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	b.stopGroupRefreshTimerLocked()
	b.groupEnrichRetryTimer = time.AfterFunc(delay, func() {
		b.runPendingGroupRefreshes(token)
	})
}

func (b *Bridge) stopGroupRefreshTimerLocked() {
	if b.groupEnrichRetryTimer != nil {
		b.groupEnrichRetryTimer.Stop()
		b.groupEnrichRetryTimer = nil
	}
}

func (b *Bridge) runPendingGroupRefreshes(token groupSyncToken) {
	if !b.isActiveGroupSyncToken(token) {
		return
	}
	b.groupEnrichMu.Lock()
	if token.gen < b.groupEnrichGen || len(b.groupEnrichPendingRefresh) == 0 {
		b.groupEnrichMu.Unlock()
		return
	}
	if now := time.Now(); now.Before(b.groupEnrichBlockedUntil) {
		b.schedulePendingGroupRefreshTimerLocked(token, b.groupEnrichBlockedUntil.Sub(now))
		b.groupEnrichMu.Unlock()
		return
	}
	pending := make([]groupPendingRefresh, 0, len(b.groupEnrichPendingRefresh))
	for convID, item := range b.groupEnrichPendingRefresh {
		delete(b.groupEnrichPendingRefresh, convID)
		pending = append(pending, item)
	}
	b.groupEnrichMu.Unlock()

	for _, item := range pending {
		b.mu.Lock()
		active := !b.closed && b.groupSyncPaused == 0 && b.connected && b.client == token.cli && b.clientGeneration == token.gen
		if active {
			b.spawnGroupEnrichLocked(token, item.chatJID, item.createIfMissing, true)
		}
		b.mu.Unlock()
	}
}

func (b *Bridge) armPendingGroupRefreshTimerIfQueued(token groupSyncToken, conversationID string) {
	if token.ctx != nil && token.ctx.Err() != nil {
		return
	}
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	now := time.Now()
	if token.gen < b.groupEnrichGen || (token.ctx != nil && token.ctx.Err() != nil) {
		return
	}
	if _, ok := b.groupEnrichPendingRefresh[conversationID]; !ok {
		return
	}
	var delay time.Duration
	if now.Before(b.groupEnrichBlockedUntil) {
		delay = b.groupEnrichBlockedUntil.Sub(now)
	} else {
		delay = groupEnrichMinSpacing
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
	}
	b.schedulePendingGroupRefreshTimerLocked(token, delay)
}

func (b *Bridge) popEligiblePendingGroupRefresh(token groupSyncToken, conversationID string) (groupPendingRefresh, bool) {
	if !b.isActiveGroupSyncToken(token) {
		return groupPendingRefresh{}, false
	}
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if token.gen < b.groupEnrichGen || time.Now().Before(b.groupEnrichBlockedUntil) {
		return groupPendingRefresh{}, false
	}
	pending, ok := b.groupEnrichPendingRefresh[conversationID]
	if !ok {
		return groupPendingRefresh{}, false
	}
	delete(b.groupEnrichPendingRefresh, conversationID)
	return pending, true
}

func (b *Bridge) hasPendingGroupRefresh(conversationID string) bool {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	_, ok := b.groupEnrichPendingRefresh[conversationID]
	return ok
}

func (b *Bridge) shouldSkipGroupCooldown(token *groupSyncToken, rpcErr error) bool {
	if errors.Is(rpcErr, context.Canceled) {
		return true
	}
	if token == nil {
		return false
	}
	if token.ctx != nil && token.ctx.Err() != nil {
		return true
	}
	if !b.isCurrentClientToken(*token) {
		return true
	}
	var disconnected *whatsmeow.DisconnectedError
	if errors.Is(rpcErr, whatsmeow.ErrNotConnected) || errors.As(rpcErr, &disconnected) {
		return !b.isActiveGroupSyncToken(*token)
	}
	return false
}

func (b *Bridge) finishGroupEnrich(token groupSyncToken, conversationID string, attempted bool, rpcErr error) {
	skipCooldown := attempted && b.shouldSkipGroupCooldown(&token, rpcErr)
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	now := time.Now()
	if inFlightGen, ok := b.groupEnrichInFlight[conversationID]; ok && inFlightGen == token.gen {
		delete(b.groupEnrichInFlight, conversationID)
	}
	if token.gen < b.groupEnrichGen || (token.ctx != nil && token.ctx.Err() != nil) {
		return
	}
	if attempted && !skipCooldown {
		if b.groupEnrichCooldownUntil == nil {
			b.groupEnrichCooldownUntil = make(map[string]time.Time)
		}
		cooldown := groupEnrichCooldown
		if isGroupRateLimitError(rpcErr) {
			b.setGroupRateLimitLocked(now)
			if len(b.groupEnrichPendingRefresh) > 0 {
				b.schedulePendingGroupRefreshTimerLocked(token, groupEnrichCooldown)
			}
		} else if isPermanentGroupInfoError(rpcErr) {
			cooldown = permanentGroupEnrichCooldown
		}
		b.groupEnrichCooldownUntil[conversationID] = now.Add(cooldown)
	}
}

func (b *Bridge) setGroupRateLimitLocked(now time.Time) {
	b.groupEnrichBlockedUntil = now.Add(groupEnrichCooldown)
	if b.groupEnrichBlockedCh != nil {
		close(b.groupEnrichBlockedCh)
		b.groupEnrichBlockedCh = nil
	}
}

func (b *Bridge) recordGroupRateLimitBackoffForToken(token groupSyncToken) {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if token.gen < b.groupEnrichGen || (token.ctx != nil && token.ctx.Err() != nil) {
		return
	}
	b.setGroupRateLimitLocked(time.Now())
	if len(b.groupEnrichPendingRefresh) > 0 {
		b.schedulePendingGroupRefreshTimerLocked(token, groupEnrichCooldown)
	}
}

func (b *Bridge) recordGroupRateLimitBackoffForGen(gen uint64) {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if gen < b.groupEnrichGen {
		return
	}
	b.setGroupRateLimitLocked(time.Now())
}

func (b *Bridge) isGroupEnrichGloballyBlocked() bool {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	return time.Now().Before(b.groupEnrichBlockedUntil)
}

func (b *Bridge) beginBulkGroupLookup() {
	b.groupEnrichMu.Lock()
	b.groupBulkLookupInFlight = true
	if b.groupBulkLookupDoneCh == nil {
		b.groupBulkLookupDoneCh = make(chan struct{})
	}
	b.groupEnrichMu.Unlock()
}

func (b *Bridge) endBulkGroupLookup() {
	b.groupEnrichMu.Lock()
	b.closeBulkLookupDoneLocked()
	b.groupEnrichMu.Unlock()
}

func (b *Bridge) closeBulkLookupDoneLocked() {
	b.groupBulkLookupInFlight = false
	if b.groupBulkLookupDoneCh != nil {
		close(b.groupBulkLookupDoneCh)
		b.groupBulkLookupDoneCh = nil
	}
}

func (b *Bridge) waitForInFlightBulkLookup(token groupSyncToken) bool {
	b.groupEnrichMu.Lock()
	if !b.groupBulkLookupInFlight || b.groupBulkLookupDoneCh == nil {
		b.groupEnrichMu.Unlock()
		return false
	}
	doneCh := b.groupBulkLookupDoneCh
	b.groupEnrichMu.Unlock()

	select {
	case <-doneCh:
		return true
	case <-token.ctx.Done():
		return true
	}
}

func (b *Bridge) currentGroupRevision(conversationID string) uint64 {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	return b.groupRevision[conversationID]
}

func (b *Bridge) snapshotGroupRevisions() map[string]uint64 {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	snap := make(map[string]uint64, len(b.groupRevision))
	for k, v := range b.groupRevision {
		snap[k] = v
	}
	return snap
}

func (b *Bridge) recordEmptyParticipantsSyncedForGen(conversationID string, gen uint64, participantCount int) {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if gen < b.groupEnrichGen {
		return
	}
	if b.emptyParticipantsAttempts == nil {
		b.emptyParticipantsAttempts = make(map[string]int)
	}
	if participantCount > 0 {
		b.emptyParticipantsAttempts[conversationID]++
		if b.emptyParticipantsAttempts[conversationID] < 2 {
			return
		}
	}
	if b.emptyParticipantsSynced == nil {
		b.emptyParticipantsSynced = make(map[string]bool)
	}
	b.emptyParticipantsSynced[conversationID] = true
}

func (b *Bridge) clearEmptyParticipantsSyncedForGen(conversationID string, gen uint64) {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if gen < b.groupEnrichGen {
		return
	}
	delete(b.emptyParticipantsSynced, conversationID)
	delete(b.emptyParticipantsAttempts, conversationID)
}

func (b *Bridge) hasEmptyParticipantsSynced(conversationID string) bool {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	return b.emptyParticipantsSynced[conversationID]
}

func (b *Bridge) invalidateGroupCache(conversationID string) {
	_ = b.invalidateGroupCacheAndBumpRevision(conversationID)
}

func (b *Bridge) invalidateGroupCacheAndBumpRevision(conversationID string) uint64 {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if b.groupRevision == nil {
		b.groupRevision = make(map[string]uint64)
	}
	b.groupRevision[conversationID]++
	rev := b.groupRevision[conversationID]
	delete(b.joinedGroupsCache, conversationID)
	delete(b.groupEnrichCooldownUntil, conversationID)
	delete(b.emptyParticipantsSynced, conversationID)
	delete(b.emptyParticipantsAttempts, conversationID)
	return rev
}

func (b *Bridge) resetGroupEnrichStateLocked(minGen uint64) {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if minGen > b.groupEnrichGen {
		b.groupEnrichGen = minGen
	}
	b.stopGroupRefreshTimerLocked()
	b.closeBulkLookupDoneLocked()
	b.groupEnrichInFlight = make(map[string]uint64)
	b.groupEnrichPendingRefresh = make(map[string]groupPendingRefresh)
	b.groupRevision = make(map[string]uint64)
	b.joinedGroupsCache = make(map[string]joinedGroupCacheEntry)
	b.joinedGroupsCacheGen = 0
	b.lastJoinedGroupsSyncAt = time.Time{}
	b.lastJoinedGroupsSyncGen = 0
	b.groupEnrichCooldownUntil = make(map[string]time.Time)
	b.emptyParticipantsSynced = make(map[string]bool)
	b.emptyParticipantsAttempts = make(map[string]int)
	b.v2GroupSyncedGen = make(map[string]uint64)
	b.v2GroupEmitSeq = make(map[string]uint64)
	b.v2GroupLastSuccessSeq = make(map[string]uint64)
	b.v2GroupNeedsEmit = make(map[string]bool)
	b.groupEnrichBlockedUntil = time.Time{}
	if b.groupEnrichBlockedCh != nil {
		close(b.groupEnrichBlockedCh)
		b.groupEnrichBlockedCh = nil
	}
	b.groupEnrichNextAt = time.Time{}
	b.groupEnrichLastDispatchAt = time.Time{}
	b.groupReconcileQueued = false
}

func isGroupRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, whatsmeow.ErrIQRateOverLimit) {
		return true
	}
	var iqErr *whatsmeow.IQError
	if errors.As(err, &iqErr) && iqErr.Code == 429 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "rate-overlimit") || strings.Contains(msg, "status 429")
}

func isPermanentGroupInfoError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, whatsmeow.ErrNotInGroup) || errors.Is(err, whatsmeow.ErrGroupNotFound) || errors.Is(err, whatsmeow.ErrGroupInviteLinkUnauthorized) {
		return true
	}
	var iqErr *whatsmeow.IQError
	if errors.As(err, &iqErr) {
		return iqErr.Code == 401 || iqErr.Code == 403 || iqErr.Code == 404
	}
	return false
}

func (b *Bridge) cacheJoinedGroups(groups []*watypes.GroupInfo) {
	b.mu.RLock()
	gen := b.clientGeneration
	b.mu.RUnlock()
	b.cacheJoinedGroupsForGen(groups, gen, false)
}

func (b *Bridge) cacheJoinedGroupsForGen(groups []*watypes.GroupInfo, gen uint64, fullSync bool) {
	b.cacheJoinedGroupsForGenRev(groups, gen, nil, fullSync)
}

type cachedWhatsmeowGroupEntry struct {
	convID      string
	chatJID     watypes.JID
	info        *watypes.GroupInfo
	expectedRev uint64
}

func (b *Bridge) cacheJoinedGroupsForGenRev(groups []*watypes.GroupInfo, gen uint64, revsAtStart map[string]uint64, fullSync bool) {
	_ = b.cacheJoinedGroupsForTokenRev(groups, nil, gen, revsAtStart, fullSync)
}

func (b *Bridge) cacheJoinedGroupsForTokenRev(groups []*watypes.GroupInfo, token *groupSyncToken, gen uint64, revsAtStart map[string]uint64, fullSync bool) []cachedWhatsmeowGroupEntry {
	normalized := make(map[string]*watypes.GroupInfo, len(groups))
	chatJIDByConv := make(map[string]watypes.JID, len(groups))
	for _, group := range groups {
		if group == nil || group.JID.IsEmpty() {
			continue
		}
		chatJID := b.normalizeConversationJID(group.JID)
		if chatJID.Server != watypes.GroupServer {
			continue
		}
		convID := waConversationID(chatJID)
		normalized[convID] = group
		chatJIDByConv[convID] = chatJID
	}

	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	now := time.Now()
	expiresAt := now.Add(groupEnrichCooldown)
	if gen < b.joinedGroupsCacheGen || gen < b.groupEnrichGen || (token != nil && token.ctx != nil && token.ctx.Err() != nil) {
		return nil
	}
	if fullSync || b.joinedGroupsCache == nil || b.joinedGroupsCacheGen != gen {
		preserved := make(map[string]joinedGroupCacheEntry)
		if fullSync && revsAtStart != nil {
			for k, entry := range b.joinedGroupsCache {
				if !now.After(entry.expiresAt) && b.groupRevision[k] != revsAtStart[k] {
					preserved[k] = entry
				}
			}
		}
		b.joinedGroupsCache = preserved
		b.joinedGroupsCacheGen = gen
	} else {
		for k, entry := range b.joinedGroupsCache {
			if now.After(entry.expiresAt) {
				delete(b.joinedGroupsCache, k)
			}
		}
	}
	accepted := make([]cachedWhatsmeowGroupEntry, 0, len(normalized))
	for convID, group := range normalized {
		curRev := b.groupRevision[convID]
		if revsAtStart != nil && curRev != revsAtStart[convID] {
			continue
		}
		b.joinedGroupsCache[convID] = joinedGroupCacheEntry{
			info:      group,
			rev:       curRev,
			expiresAt: expiresAt,
		}
		accepted = append(accepted, cachedWhatsmeowGroupEntry{
			convID:      convID,
			chatJID:     chatJIDByConv[convID],
			info:        group,
			expectedRev: curRev,
		})
	}
	if fullSync {
		b.lastJoinedGroupsSyncAt = now
		b.lastJoinedGroupsSyncGen = gen
	}
	return accepted
}

// persistGroupWhatsmeowIdentityMetadata stores verified participant LID mappings
// and redacted-phone display entries from non-stale group responses without
// overwriting whatsmeow's internal group participant cache (which whatsmeow keeps
// updated incrementally on live join/leave notifications).
func (b *Bridge) persistGroupWhatsmeowIdentityMetadata(token groupSyncToken, entries []cachedWhatsmeowGroupEntry) {
	if b == nil || len(entries) == 0 || !b.isActiveGroupSyncToken(token) {
		return
	}
	cli := token.cli
	if cli == nil || cli.Store == nil {
		return
	}
	filtered := make([]cachedWhatsmeowGroupEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.info != nil && !b.shouldSuppressLeftGroup(entry.convID) {
			filtered = append(filtered, entry)
		}
	}
	if len(filtered) == 0 {
		return
	}
	var allLIDPairs []wastore.LIDMapping
	var allRedactedPhones []wastore.RedactedPhoneEntry
	b.groupEnrichMu.Lock()
	if token.gen >= b.groupEnrichGen && (token.ctx == nil || token.ctx.Err() == nil) {
		for _, entry := range filtered {
			if b.groupRevision[entry.convID] != entry.expectedRev {
				continue
			}
			for _, part := range entry.info.Participants {
				if !part.PhoneNumber.IsEmpty() && !part.LID.IsEmpty() {
					allLIDPairs = append(allLIDPairs, wastore.LIDMapping{
						LID: part.LID,
						PN:  part.PhoneNumber,
					})
				}
				if part.DisplayName != "" && !part.LID.IsEmpty() {
					allRedactedPhones = append(allRedactedPhones, wastore.RedactedPhoneEntry{
						JID:           part.LID,
						RedactedPhone: part.DisplayName,
					})
				}
			}
		}
	}
	b.groupEnrichMu.Unlock()

	if len(allLIDPairs) > 0 && cli.Store.LIDs != nil {
		if err := cli.Store.LIDs.PutManyLIDMappings(token.ctx, allLIDPairs); err != nil {
			b.logger.Debug().Err(err).Msg("Failed to store WhatsApp group LID mappings")
		}
	}
	if len(allRedactedPhones) > 0 && cli.Store.Contacts != nil {
		if err := cli.Store.Contacts.PutManyRedactedPhones(token.ctx, allRedactedPhones); err != nil {
			b.logger.Debug().Err(err).Msg("Failed to store WhatsApp group redacted phones")
		}
	}
}

func (b *Bridge) reusableJoinedGroupsSnapshot(gen uint64) (map[string]joinedGroupCacheEntry, bool) {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	now := time.Now()
	if gen < b.groupEnrichGen || b.joinedGroupsCacheGen != gen || b.lastJoinedGroupsSyncGen != gen {
		return nil, false
	}
	if b.lastJoinedGroupsSyncAt.IsZero() || now.Sub(b.lastJoinedGroupsSyncAt) >= joinedGroupsReconcileCooldown {
		return nil, false
	}
	snapshot := make(map[string]joinedGroupCacheEntry, len(b.joinedGroupsCache))
	for k, entry := range b.joinedGroupsCache {
		if !now.After(entry.expiresAt) && entry.info != nil {
			snapshot[k] = entry
		}
	}
	return snapshot, true
}

func (b *Bridge) cachedJoinedGroup(conversationID string) *watypes.GroupInfo {
	b.mu.RLock()
	gen := b.clientGeneration
	b.mu.RUnlock()
	return b.cachedJoinedGroupForGen(conversationID, gen)
}

func (b *Bridge) cachedJoinedGroupForGen(conversationID string, gen uint64) *watypes.GroupInfo {
	entry := b.cachedJoinedGroupEntryForGen(conversationID, gen)
	if entry == nil {
		return nil
	}
	return entry.info
}

func (b *Bridge) cachedJoinedGroupEntryForGen(conversationID string, gen uint64) *joinedGroupCacheEntry {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if gen < b.groupEnrichGen || b.joinedGroupsCacheGen != gen {
		return nil
	}
	entry, ok := b.joinedGroupsCache[conversationID]
	if !ok || time.Now().After(entry.expiresAt) {
		delete(b.joinedGroupsCache, conversationID)
		return nil
	}
	copied := entry
	return &copied
}

type subjectUpdateMode uint8

const (
	subjectModeOmitted subjectUpdateMode = iota
	subjectModeExplicit
	subjectModeCleared
	subjectModeHistory
)

type groupUpsertOptions struct {
	subjectMode     subjectUpdateMode
	participants    []watypes.GroupParticipant
	createIfMissing bool
	token           *groupSyncToken
	expectedRev     uint64
	checkRev        bool
	forceEmitV2     bool
}

func (b *Bridge) upsertGroupConversation(chatJID watypes.JID, groupName string, participants []watypes.GroupParticipant) error {
	_, err := b.upsertGroupConversationOptions(chatJID, groupName, groupUpsertOptions{
		subjectMode:     subjectModeForInput(watypes.EmptyJID, groupName, false),
		participants:    participants,
		createIfMissing: true,
	})
	return err
}

func (b *Bridge) upsertGroupConversationState(chatJID watypes.JID, groupName string, hasSubject bool, participants []watypes.GroupParticipant, createIfMissing bool) (bool, error) {
	return b.upsertGroupConversationOptions(chatJID, groupName, groupUpsertOptions{
		subjectMode:     subjectModeForInput(chatJID, groupName, hasSubject),
		participants:    participants,
		createIfMissing: createIfMissing,
	})
}

func subjectModeForInput(chatJID watypes.JID, groupName string, hasSubject bool) subjectUpdateMode {
	subject := strings.TrimSpace(groupName)
	if subject != "" && !isRawGroupJIDTitle(chatJID, subject) {
		return subjectModeExplicit
	}
	if hasSubject && subject == "" {
		return subjectModeCleared
	}
	return subjectModeOmitted
}

type groupConversationIngressFrame struct {
	conversationID string
	chatJID        watypes.JID
	gen            uint64
	seq            uint64
	observerID     uint64
	frame          *IngressFrame
}

func (b *Bridge) upsertGroupConversationOptions(chatJID watypes.JID, groupName string, opts groupUpsertOptions) (bool, error) {
	b.mu.RLock()
	gen := b.clientGeneration
	b.mu.RUnlock()
	if opts.token != nil {
		gen = opts.token.gen
	}
	changed, frame, err := b.upsertGroupConversationWithIngress(chatJID, groupName, opts, gen)
	b.deliverGroupConversationIngress(chatJID, frame)
	return changed, err
}

func (b *Bridge) upsertGroupConversationWithIngress(chatJID watypes.JID, groupName string, opts groupUpsertOptions, gen uint64) (bool, *groupConversationIngressFrame, error) {
	if b == nil || b.store == nil || chatJID.IsEmpty() || chatJID.Server != watypes.GroupServer {
		return false, nil, nil
	}
	conversationID := waConversationID(chatJID)

	b.convWriteMu.Lock()
	defer b.convWriteMu.Unlock()

	if opts.token != nil && !b.isActiveGroupSyncToken(*opts.token) {
		return false, nil, nil
	}
	if opts.checkRev {
		b.groupEnrichMu.Lock()
		staleRev := b.groupRevision[conversationID] != opts.expectedRev
		b.groupEnrichMu.Unlock()
		if staleRev {
			return false, nil, nil
		}
	}
	if b.shouldSuppressLeftGroup(conversationID) {
		return false, nil, nil
	}

	existing, err := b.store.GetConversation(conversationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, nil, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		existing = nil
	}
	if existing == nil && !opts.createIfMissing {
		return false, nil, nil
	}
	existingSubjectState := ""
	if existing != nil {
		existingSubjectState, _ = b.store.GetConversationSubjectState(conversationID)
	}

	convo := &db.Conversation{
		ConversationID: conversationID,
		Name:           fallbackChatName(chatJID),
		IsGroup:        true,
		Participants:   "[]",
		SourcePlatform: "whatsapp",
	}
	if existing != nil {
		*convo = *existing
		convo.IsGroup = true
		convo.SourcePlatform = "whatsapp"
	}
	wasDerived := existing != nil && (existingSubjectState == "derived" ||
		existingSubjectState == "cleared" ||
		(existingSubjectState == "" && b.isDerivedGroupTitle(existing.Name, existing.Participants)))
	if len(opts.participants) > 0 {
		if serialized, err := b.groupParticipantsJSONWithExisting(opts.participants, convo.Participants); err == nil && serialized != "" {
			convo.Participants = serialized
		}
	}

	nextSubjectState := existingSubjectState
	subject := strings.TrimSpace(groupName)
	switch opts.subjectMode {
	case subjectModeExplicit:
		if subject != "" && !isRawGroupJIDTitle(chatJID, subject) {
			convo.Name = subject
			nextSubjectState = "explicit"
		}
	case subjectModeCleared:
		if derived := b.deriveGroupNameFromParticipantsJSON(convo.Participants); derived != "" {
			convo.Name = derived
		} else {
			convo.Name = fallbackChatName(chatJID)
		}
		nextSubjectState = "cleared"
	case subjectModeHistory:
		historyCanFill := existingSubjectState == "" || existingSubjectState == "derived"
		canPromote := historyCanFill && (existing == nil ||
			existingSubjectState == "derived" ||
			isRawGroupJIDTitle(chatJID, existing.Name) ||
			(existingSubjectState == "" && b.isDerivedGroupTitle(existing.Name, existing.Participants)) ||
			(looksLikeRawIdentifier(existing.Name) && !looksLikeRawIdentifier(subject)))
		if subject != "" && !isRawGroupJIDTitle(chatJID, subject) && canPromote {
			convo.Name = subject
			nextSubjectState = "history"
		}
	default: // subjectModeOmitted
		if subject != "" && !isRawGroupJIDTitle(chatJID, subject) {
			convo.Name = subject
			nextSubjectState = "explicit"
		} else if existingSubjectState != "explicit" &&
			!(existingSubjectState == "history" && !isRawGroupJIDTitle(chatJID, convo.Name) && !b.isDerivedGroupTitle(convo.Name, convo.Participants)) {
			if derived := b.deriveGroupNameFromParticipantsJSON(convo.Participants); shouldReplaceUnnamedGroupTitle(chatJID, convo.Name, derived, wasDerived) {
				convo.Name = derived
				if existingSubjectState != "cleared" {
					nextSubjectState = "derived"
				}
			}
		}
	}

	changed := existing == nil ||
		existing.Name != convo.Name ||
		existing.Participants != convo.Participants ||
		!existing.IsGroup ||
		existing.SourcePlatform != "whatsapp"
	stateChanged := nextSubjectState != existingSubjectState

	if existing == nil {
		if err := b.store.UpsertConversation(convo); err != nil {
			return false, nil, err
		}
		if nextSubjectState != "" {
			if err := b.store.SetConversationSubjectState(conversationID, nextSubjectState); err != nil {
				return false, nil, err
			}
		}
	} else if changed || stateChanged {
		if err := b.store.UpdateConversationMetadataWithSubjectState(conversationID, convo.Name, true, convo.Participants, "whatsapp", nextSubjectState); err != nil {
			return false, nil, err
		}
	}

	var frame *groupConversationIngressFrame
	wantsIngress, observerID := b.wantsGroupIngress()
	if wantsIngress && (changed || stateChanged || b.needsV2GroupSyncLocked(conversationID, gen, opts.forceEmitV2)) {
		provenance := nextSubjectState
		if provenance == "" {
			if !isRawGroupJIDTitle(chatJID, convo.Name) && !b.isDerivedGroupTitle(convo.Name, convo.Participants) {
				provenance = "explicit"
			} else {
				provenance = "derived"
			}
		}
		if built, seq, ok := b.buildConversationIngressFrame(chatJID, convo, provenance, len(opts.participants) > 0); ok {
			frame = &groupConversationIngressFrame{
				conversationID: conversationID,
				chatJID:        chatJID,
				gen:            gen,
				seq:            seq,
				observerID:     observerID,
				frame:          built,
			}
		}
	}
	return changed, frame, nil
}

func (b *Bridge) hasPendingV2GroupEmit(conversationID string, gen uint64) bool {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if gen < b.groupEnrichGen {
		return false
	}
	return b.v2GroupNeedsEmit[conversationID]
}

func (b *Bridge) needsV2GroupSyncLocked(conversationID string, gen uint64, forceEmitV2 bool) bool {
	b.groupEnrichMu.Lock()
	defer b.groupEnrichMu.Unlock()
	if gen < b.groupEnrichGen {
		return false
	}
	if b.v2GroupNeedsEmit[conversationID] {
		return true
	}
	if !forceEmitV2 {
		return false
	}
	prev, ok := b.v2GroupSyncedGen[conversationID]
	return !ok || prev < gen
}

func (b *Bridge) deliverGroupConversationIngressFrames(frames []*groupConversationIngressFrame) bool {
	for _, item := range frames {
		if item == nil {
			continue
		}
		if b.deliverGroupConversationIngress(item.chatJID, item) == groupIngressEmitRetired {
			return false
		}
	}
	return true
}

func (b *Bridge) deliverGroupConversationIngress(chatJID watypes.JID, item *groupConversationIngressFrame) groupIngressEmitStatus {
	if b == nil || item == nil || item.frame == nil {
		return groupIngressEmitOK
	}
	status, err := b.emitGroupIngressChecked(*item.frame, item.gen, item.observerID)
	if status == groupIngressEmitRetired {
		return status
	}
	needsRetry := status == groupIngressEmitObserverChanged || err != nil
	b.groupEnrichMu.Lock()
	if item.gen >= b.groupEnrichGen {
		if !needsRetry {
			if b.v2GroupSyncedGen == nil {
				b.v2GroupSyncedGen = make(map[string]uint64)
			}
			if b.v2GroupLastSuccessSeq == nil {
				b.v2GroupLastSuccessSeq = make(map[string]uint64)
			}
			if item.seq >= b.v2GroupLastSuccessSeq[item.conversationID] {
				b.v2GroupLastSuccessSeq[item.conversationID] = item.seq
				b.v2GroupSyncedGen[item.conversationID] = item.gen
				if item.seq >= b.v2GroupEmitSeq[item.conversationID] {
					delete(b.v2GroupNeedsEmit, item.conversationID)
				}
			}
		} else if item.seq > b.v2GroupLastSuccessSeq[item.conversationID] {
			if b.v2GroupNeedsEmit == nil {
				b.v2GroupNeedsEmit = make(map[string]bool)
			}
			b.v2GroupNeedsEmit[item.conversationID] = true
			delete(b.v2GroupSyncedGen, item.conversationID)
		}
	}
	b.groupEnrichMu.Unlock()
	if err != nil {
		b.logIngressCaptureError("conversation", err)
	}
	return status
}

func (b *Bridge) buildConversationIngressFrame(chatJID watypes.JID, convo *db.Conversation, provenance string, participantsSupplied bool) (*IngressFrame, uint64, bool) {
	if convo == nil {
		return nil, 0, false
	}
	conversationID := waConversationID(chatJID)
	epoch := b.nextSessionEpoch()
	b.groupEnrichMu.Lock()
	if b.v2GroupEmitSeq == nil {
		b.v2GroupEmitSeq = make(map[string]uint64)
	}
	b.v2GroupEmitSeq[conversationID]++
	seq := b.v2GroupEmitSeq[conversationID]
	b.groupEnrichMu.Unlock()

	var parsed []participantJSON
	if strings.TrimSpace(convo.Participants) != "" && convo.Participants != "[]" {
		_ = json.Unmarshal([]byte(convo.Participants), &parsed)
	}
	v2Participants := make([]whatsappConversationParticipant, 0, len(parsed))
	for _, p := range parsed {
		raw := strings.TrimSpace(p.Number)
		if raw == "" {
			continue
		}
		name := strings.TrimSpace(p.Name)
		if looksLikeRawIdentifier(name) {
			name = ""
		}
		v2Participants = append(v2Participants, whatsappConversationParticipant{
			Raw:    raw,
			Name:   name,
			IsSelf: p.IsMe,
		})
	}
	revision := fmt.Sprintf("wa:%020d:%010d", epoch, seq)
	payload, err := json.Marshal(whatsappConversationIngressEnvelope{
		Kind:                    "conversation",
		ChatJID:                 chatJID.ToNonAD().String(),
		Title:                   strings.TrimSpace(convo.Name),
		Participants:            v2Participants,
		KeepParticipantsIfEmpty: !participantsSupplied && len(v2Participants) == 0,
		TitleProvenance:         provenance,
		RemoteRevision:          revision,
	})
	if err != nil {
		b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to marshal WhatsApp conversation ingress frame")
		return nil, 0, false
	}
	return &IngressFrame{
		DedupeKey:  fmt.Sprintf("conv:%s:%s", conversationID, revision),
		ReceivedAt: time.Now(),
		Payload:    payload,
	}, seq, true
}

// GroupParticipantTitleInput describes a group member for deriving or detecting
// participant-based group titles without depending on bridge internal types.
type GroupParticipantTitleInput struct {
	Name   string
	Raw    string
	IsSelf bool
}

func (b *Bridge) groupParticipantTitleInputs(rawJSON string) []GroupParticipantTitleInput {
	var participants []participantJSON
	if err := json.Unmarshal([]byte(rawJSON), &participants); err != nil || len(participants) == 0 {
		return nil
	}
	ownIDs := b.ownIdentityJIDs()
	inputs := make([]GroupParticipantTitleInput, 0, len(participants))
	for _, p := range participants {
		isSelf := p.IsMe
		if !isSelf {
			if jid, ok := storedSenderJID(p.Number); ok && b.matchesAnyJID(ownIDs, jid) {
				isSelf = true
			}
		}
		inputs = append(inputs, GroupParticipantTitleInput{
			Name:   strings.TrimSpace(p.Name),
			Raw:    strings.TrimSpace(p.Number),
			IsSelf: isSelf,
		})
	}
	return inputs
}

func (b *Bridge) isDerivedGroupTitle(existingName, rawParticipantsJSON string) bool {
	return IsDerivedWhatsAppGroupTitle(existingName, b.groupParticipantTitleInputs(rawParticipantsJSON))
}

// IsDerivedWhatsAppGroupTitle reports whether existingName matches either the
// current non-self participant fallback title or the legacy native-importer
// comma-separated participant title for participants.
func IsDerivedWhatsAppGroupTitle(existingName string, participants []GroupParticipantTitleInput) bool {
	existingName = strings.TrimSpace(existingName)
	if existingName == "" || len(participants) == 0 {
		return false
	}
	if existingName == DeriveGroupTitleFromParticipants(participants) {
		return true
	}
	return existingName == DeriveLegacyNativeGroupTitle(participants)
}

// DeriveLegacyNativeGroupTitle returns the sorted comma-separated title produced
// by legacy native imports for up to 5 participant names.
func DeriveLegacyNativeGroupTitle(participants []GroupParticipantTitleInput) string {
	if len(participants) == 0 {
		return ""
	}
	const maxNames = 5
	seenNamed := make(map[string]bool)
	seenAny := make(map[string]bool)
	var displayNames []string
	var fallbackNames []string
	for _, p := range participants {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		if !seenAny[name] {
			seenAny[name] = true
			fallbackNames = append(fallbackNames, name)
		}
		if !looksLikeRawIdentifier(name) && !seenNamed[name] {
			seenNamed[name] = true
			displayNames = append(displayNames, name)
		}
	}
	names := displayNames
	if len(names) == 0 {
		names = fallbackNames
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	if len(names) <= maxNames {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:maxNames], ", ") + fmt.Sprintf(", +%d more", len(names)-maxNames)
}

// DeriveGroupTitleFromParticipants formats a fallback title from non-self participants.
func DeriveGroupTitleFromParticipants(participants []GroupParticipantTitleInput) string {
	if len(participants) == 0 {
		return ""
	}
	seenNamed := make(map[string]bool)
	seenRaw := make(map[string]bool)
	var displayNames []string
	var rawNames []string
	for _, p := range participants {
		if p.IsSelf {
			continue
		}
		name := firstNonEmpty(strings.TrimSpace(p.Name), strings.TrimSpace(p.Raw))
		if name == "" {
			continue
		}
		if !looksLikeRawIdentifier(name) {
			if !seenNamed[name] {
				seenNamed[name] = true
				displayNames = append(displayNames, name)
			}
		} else if !seenRaw[name] {
			seenRaw[name] = true
			rawNames = append(rawNames, name)
		}
	}
	sort.Strings(displayNames)
	sort.Strings(rawNames)
	names := append(displayNames, rawNames...)
	if len(names) == 0 {
		return ""
	}
	return formatParticipantGroupNames(names)
}

func (b *Bridge) deriveGroupNameFromParticipantsJSON(rawJSON string) string {
	return DeriveGroupTitleFromParticipants(b.groupParticipantTitleInputs(rawJSON))
}

func formatParticipantGroupNames(names []string) string {
	const maxShown = 3
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " & " + names[1]
	default:
		if len(names) <= maxShown {
			return strings.Join(names, ", ")
		}
		return strings.Join(names[:maxShown], ", ") + fmt.Sprintf(", +%d more", len(names)-maxShown)
	}
}

func shouldReplaceUnnamedGroupTitle(chatJID watypes.JID, existing, candidate string, wasDerived bool) bool {
	existing = strings.TrimSpace(existing)
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	if isRawGroupJIDTitle(chatJID, existing) {
		return true
	}
	if wasDerived {
		return candidate != existing
	}
	return looksLikeRawIdentifier(existing) && !looksLikeRawIdentifier(candidate)
}

func (b *Bridge) needsGroupEnrichment(chatJID watypes.JID, convo *db.Conversation) bool {
	if convo == nil {
		return true
	}
	if b.hasPendingGroupRefresh(convo.ConversationID) {
		return true
	}
	if isRawGroupJIDTitle(chatJID, convo.Name) {
		return true
	}
	if convo.Participants == "" || convo.Participants == "[]" {
		return !b.hasEmptyParticipantsSynced(convo.ConversationID)
	}
	return false
}

// IsRawGroupJIDTitle reports whether value is blank or looks like a bare group JID/ID.
func IsRawGroupJIDTitle(chatJID watypes.JID, value string) bool {
	return isRawGroupJIDTitle(chatJID, value)
}

// IsRawGroupIDTitle reports whether value is blank or looks like a raw WhatsApp
// group JID/ID for remoteID (e.g., "whatsapp:<id>@g.us" or "<id>@g.us").
func IsRawGroupIDTitle(remoteID, value string) bool {
	rawRemote := strings.TrimPrefix(strings.TrimSpace(remoteID), "whatsapp:")
	parsed, err := watypes.ParseJID(rawRemote)
	if err != nil {
		parsed = watypes.EmptyJID
	}
	if isRawGroupJIDTitle(parsed, value) {
		return true
	}
	trimmed := strings.TrimSpace(value)
	return rawRemote != "" && (trimmed == rawRemote || (parsed.User != "" && trimmed == parsed.User))
}

func isRawGroupJIDTitle(chatJID watypes.JID, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if !chatJID.IsEmpty() && (value == chatJID.User || value == chatJID.ToNonAD().String()) {
		return true
	}
	if !strings.ContainsAny(value, " \t\r\n") && strings.Count(value, "@") == 1 {
		if jid, err := watypes.ParseJID(value); err == nil && jid.User != "" && jid.Server == watypes.GroupServer {
			return true
		}
	}
	return false
}

func (b *Bridge) resolveSender(evt *waevents.Message, convo *db.Conversation) (string, string) {
	if evt.Info.IsFromMe {
		b.mu.RLock()
		defer b.mu.RUnlock()
		if b.client != nil && strings.TrimSpace(b.client.Store.PushName) != "" {
			return strings.TrimSpace(b.client.Store.PushName), ""
		}
		return "Me", ""
	}

	if !evt.Info.IsGroup {
		chatJID := b.canonicalJID(evt.Info.Chat)
		name := b.contactDisplayName(chatJID, evt.Info.PushName)
		return firstNonEmpty(name, convoName(convo), fallbackChatName(chatJID)), b.addressForJID(chatJID)
	}

	senderJID := b.canonicalJID(evt.Info.Sender)
	name := b.contactDisplayName(senderJID, evt.Info.PushName)
	return firstNonEmpty(name, fallbackChatName(senderJID)), b.addressForJID(senderJID)
}

func (b *Bridge) formatMentionedBody(body string, msg *waE2E.Message, convo *db.Conversation) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	ctx := messageContextInfo(msg)
	if ctx == nil {
		return body
	}
	mentioned := ctx.GetMentionedJID()
	if len(mentioned) == 0 {
		return body
	}

	type mentionReplacement struct {
		token string
		value string
	}

	replacements := make([]mentionReplacement, 0, len(mentioned)*2)
	seen := make(map[string]struct{}, len(mentioned)*2)
	for _, rawJID := range mentioned {
		mentionedJID, err := watypes.ParseJID(strings.TrimSpace(rawJID))
		if err != nil {
			continue
		}
		label := b.whatsAppMentionLabel(mentionedJID, convo)
		if label == "" {
			continue
		}
		value := "@~" + label
		for _, token := range b.whatsAppMentionTokens(mentionedJID) {
			if token == "" || token == value {
				continue
			}
			if _, ok := seen[token]; ok {
				continue
			}
			seen[token] = struct{}{}
			replacements = append(replacements, mentionReplacement{token: token, value: value})
		}
	}
	sort.Slice(replacements, func(i, j int) bool {
		if len(replacements[i].token) != len(replacements[j].token) {
			return len(replacements[i].token) > len(replacements[j].token)
		}
		return replacements[i].token < replacements[j].token
	})
	for _, replacement := range replacements {
		body = strings.ReplaceAll(body, replacement.token, replacement.value)
	}
	return body
}

func (b *Bridge) whatsAppMentionLabel(jid watypes.JID, convo *db.Conversation) string {
	jid = b.canonicalJID(jid)
	if name := b.groupParticipantName(convo, jid); !looksLikeMentionIdentifier(name) {
		return shortMentionName(name)
	}
	if name := b.contactDisplayName(jid, ""); !looksLikeMentionIdentifier(name) {
		return shortMentionName(name)
	}
	return ""
}

func (b *Bridge) whatsAppMentionTokens(jid watypes.JID) []string {
	seen := map[string]struct{}{}
	var tokens []string
	add := func(raw string) {
		raw = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
		if raw == "" {
			return
		}
		token := "@" + raw
		if _, ok := seen[token]; ok {
			return
		}
		seen[token] = struct{}{}
		tokens = append(tokens, token)
	}

	jid = jid.ToNonAD()
	add(jid.User)
	canonical := b.canonicalJID(jid)
	add(canonical.User)
	add(normalizeMentionLookupKey(b.phoneForJID(jid)))
	add(normalizeMentionLookupKey(b.phoneForJID(canonical)))
	return tokens
}

func (b *Bridge) groupParticipantName(convo *db.Conversation, jid watypes.JID) string {
	if convo == nil {
		return ""
	}
	raw := strings.TrimSpace(convo.Participants)
	if raw == "" || raw == "[]" {
		return ""
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(raw), &participants); err != nil {
		return ""
	}
	targetPhone := normalizeMentionLookupKey(b.phoneForJID(jid))
	targetUser := normalizeMentionLookupKey(jid.User)
	for _, participant := range participants {
		if !participantMatchesMention(participant, targetPhone, targetUser) {
			continue
		}
		return strings.TrimSpace(participant.Name)
	}
	return ""
}

func participantMatchesMention(participant participantJSON, targetPhone, targetUser string) bool {
	candidate := normalizeMentionLookupKey(participant.Number)
	if candidate == "" {
		return false
	}
	return (targetPhone != "" && candidate == targetPhone) || (targetUser != "" && candidate == targetUser)
}

func normalizeMentionLookupKey(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if digits := digitsOnly(value); digits != "" {
		return digits
	}
	value = strings.TrimPrefix(value, "@")
	value = strings.TrimPrefix(value, "+")
	return strings.TrimSpace(value)
}

func looksLikeMentionIdentifier(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if looksLikeRawIdentifier(value) {
		return true
	}
	digits := digitsOnly(value)
	return digits != "" && digits == value
}

func digitsOnly(value string) string {
	var digits strings.Builder
	for _, r := range value {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	return digits.String()
}

func shortMentionName(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "@~")
	value = strings.TrimPrefix(value, "@")
	if looksLikeMentionIdentifier(value) {
		return ""
	}
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func (b *Bridge) contactDisplayName(jid watypes.JID, pushName string) string {
	jid = b.canonicalJID(jid)
	b.mu.RLock()
	cli := b.client
	b.mu.RUnlock()
	if cli != nil && cli.Store != nil && cli.Store.Contacts != nil {
		if contact, err := cli.Store.Contacts.GetContact(context.Background(), jid); err == nil && contact.Found {
			return firstNonEmpty(strings.TrimSpace(contact.FullName), strings.TrimSpace(contact.FirstName), strings.TrimSpace(contact.PushName), strings.TrimSpace(contact.BusinessName), strings.TrimSpace(contact.RedactedPhone))
		}
	}
	return firstNonEmpty(strings.TrimSpace(pushName), b.phoneForJID(jid))
}

// phoneForJID returns the phone number jid stands for, or "" when it names
// none or its LID's number is not known. A contact's RedactedPhone is not one:
// it is the masked number a LID group shows a non-contact by, and its digits
// would be stored as a phone number. contactDisplayName may still show it.
func (b *Bridge) phoneForJID(jid watypes.JID) string {
	return jidToPhone(b.canonicalJID(jid))
}

// addressForJID returns the form the store records a sender or chat peer by:
// StoredAddress of the JID canonicalJID gives, so a LID whose number is known
// is stored as that number.
func (b *Bridge) addressForJID(jid watypes.JID) string {
	return StoredAddress(b.canonicalJID(jid))
}

// StoredAddress returns the form the legacy store records a person's JID by:
// the phone number of a phone-number JID, and otherwise the JID itself, such
// as "<digits>@lid" for a LID. That is the value v2 live ingest keeps for the
// same JID (ingest.whatsAppIdentity), so a migrated row names the identity a
// live frame does. Storing a LID's digits as a phone number ("+<digits>")
// would make it look like one, match phone searches, and name
// "<digits>@s.whatsapp.net" in reactions and receipts. A newsletter's posts
// are its own, so a newsletter JID is kept too, as v2 names their sender. A
// JID that names a chat rather than a sender (a group or broadcast list)
// gives "": neither is anyone's address, and an all-digit one is no phone
// number either.
func StoredAddress(jid watypes.JID) string {
	jid = jid.ToNonAD()
	if phone := jidToPhone(jid); phone != "" {
		return phone
	}
	if strings.TrimSpace(jid.User) == "" {
		return ""
	}
	switch jid.Server {
	case watypes.HiddenUserServer, watypes.HostedServer, watypes.HostedLIDServer, watypes.BotServer, watypes.NewsletterServer:
		return jid.String()
	default:
		return ""
	}
}

func (b *Bridge) didOwnAccountLeaveGroup(evt *waevents.GroupInfo) bool {
	if evt == nil {
		return false
	}
	return b.groupInfoIncludesOwnAccount(evt.Leave)
}

func (b *Bridge) didOwnAccountJoinGroup(evt *waevents.GroupInfo) bool {
	if evt == nil {
		return false
	}
	return b.groupInfoIncludesOwnAccount(evt.Join)
}

func (b *Bridge) groupInfoIncludesOwnAccount(members []watypes.JID) bool {
	if len(members) == 0 {
		return false
	}
	return b.matchesAnyJID(b.ownIdentityJIDs(), members...)
}

func (b *Bridge) ownIdentityJIDs() []watypes.JID {
	b.mu.RLock()
	cli := b.client
	b.mu.RUnlock()
	if cli == nil || cli.Store == nil {
		return nil
	}
	var ids []watypes.JID
	if cli.Store.ID != nil && !cli.Store.ID.IsEmpty() {
		own := cli.Store.ID.ToNonAD()
		ids = append(ids, own)
		if canonical := b.canonicalJID(own); !canonical.IsEmpty() && canonical != own {
			ids = append(ids, canonical)
		}
		if cli.Store.LIDs != nil {
			if lid, err := cli.Store.LIDs.GetLIDForPN(context.Background(), own); err == nil && !lid.IsEmpty() {
				ids = append(ids, lid.ToNonAD())
			}
		}
	}
	if !cli.Store.LID.IsEmpty() {
		lid := cli.Store.LID.ToNonAD()
		ids = append(ids, lid)
		if canonical := b.canonicalJID(lid); !canonical.IsEmpty() && canonical != lid {
			ids = append(ids, canonical)
		}
	}
	return ids
}

func (b *Bridge) matchesAnyJID(candidates []watypes.JID, targets ...watypes.JID) bool {
	if len(candidates) == 0 {
		return false
	}
	for _, target := range targets {
		if target.IsEmpty() {
			continue
		}
		targetNonAD := target.ToNonAD()
		targetCanonical := b.canonicalJID(targetNonAD)
		for _, candidate := range candidates {
			candidateNonAD := candidate.ToNonAD()
			if sameNormalizedWhatsAppJID(targetNonAD, candidateNonAD) ||
				sameNormalizedWhatsAppJID(targetCanonical, candidateNonAD) {
				return true
			}
		}
	}
	return false
}

func (b *Bridge) markLeftGroup(conversationID string) {
	if strings.TrimSpace(conversationID) == "" {
		return
	}
	b.mu.Lock()
	if b.recentlyLeftGroups == nil {
		b.recentlyLeftGroups = make(map[string]time.Time)
	}
	b.recentlyLeftGroups[conversationID] = time.Now().Add(recentlyLeftGroupTTL)
	b.mu.Unlock()
}

func (b *Bridge) clearLeftGroup(conversationID string) {
	if strings.TrimSpace(conversationID) == "" {
		return
	}
	b.mu.Lock()
	delete(b.recentlyLeftGroups, conversationID)
	b.mu.Unlock()
}

func (b *Bridge) shouldSuppressLeftGroup(conversationID string) bool {
	if strings.TrimSpace(conversationID) == "" {
		return false
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	expiresAt, ok := b.recentlyLeftGroups[conversationID]
	if !ok {
		return false
	}
	if !expiresAt.After(now) {
		delete(b.recentlyLeftGroups, conversationID)
		return false
	}
	return true
}

func (b *Bridge) canonicalJID(jid watypes.JID) watypes.JID {
	jid = jid.ToNonAD()
	if jid.Server != watypes.HiddenUserServer {
		return jid
	}
	b.mu.RLock()
	cli := b.client
	b.mu.RUnlock()
	if cli == nil || cli.Store == nil {
		return jid
	}
	alt, err := cli.Store.GetAltJID(context.Background(), jid)
	if err == nil && !alt.IsEmpty() {
		return alt.ToNonAD()
	}
	if fallback, fallbackErr := b.lookupPNFromSessionStore(jid.User); fallbackErr == nil && !fallback.IsEmpty() {
		return fallback.ToNonAD()
	}
	return jid
}

func (b *Bridge) normalizeConversationJID(jid watypes.JID) watypes.JID {
	rawJID := jid.ToNonAD()
	canonical := b.canonicalJID(rawJID)
	if rawJID != canonical && b.store != nil {
		rawID := waConversationID(rawJID)
		canonicalID := waConversationID(canonical)
		if err := b.store.MergeConversationIDs(rawID, canonicalID); err != nil {
			b.logger.Warn().Err(err).Str("source", rawID).Str("target", canonicalID).Msg("Failed to merge WhatsApp conversation aliases")
		}
	}
	return canonical
}

func (b *Bridge) reconcileStoredDirectChats() {
	conversations, err := b.store.ListConversationsByPlatform("whatsapp", 1000000)
	if err != nil {
		b.logger.Debug().Err(err).Msg("Failed to list WhatsApp conversations for reconciliation")
		return
	}

	changed := false
	for _, convo := range conversations {
		if convo == nil || convo.IsGroup || !strings.HasPrefix(convo.ConversationID, "whatsapp:") || !strings.HasSuffix(convo.ConversationID, "@lid") {
			continue
		}
		jid, err := parseConversationJID(convo.ConversationID)
		if err != nil {
			continue
		}
		if b.normalizeConversationJID(jid) != jid {
			changed = true
		}
	}

	if changed {
		if b.callbacks.OnConversationsChange != nil {
			b.callbacks.OnConversationsChange()
		}
		if b.callbacks.OnMessagesChange != nil {
			b.callbacks.OnMessagesChange("")
		}
	}
}

func openSessionStoreReadOnly(sessionPath string) (*sql.DB, error) {
	trimmedPath := strings.TrimSpace(sessionPath)
	if trimmedPath == "" {
		return nil, os.ErrNotExist
	}
	if _, err := os.Stat(trimmedPath); err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(trimmedPath)
	if err != nil {
		return nil, err
	}
	dbh, err := sql.Open("sqlite", sessionStoreReadOnlyDSN(absPath))
	if err != nil {
		return nil, err
	}
	dbh.SetMaxOpenConns(1)
	return dbh, nil
}

// LookupPNFromSessionStore looks up the phone-number JID associated with lidUser
// in the read-only whatsmeow_lid_map table of sessionPath.
func LookupPNFromSessionStore(sessionPath, lidUser string) (watypes.JID, error) {
	lidUser = strings.TrimSpace(lidUser)
	if lidUser == "" {
		return watypes.EmptyJID, nil
	}
	dbh, err := openSessionStoreReadOnly(sessionPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return watypes.EmptyJID, nil
		}
		return watypes.EmptyJID, err
	}
	defer func() { _ = dbh.Close() }()

	var pn string
	err = dbh.QueryRow(`SELECT pn FROM whatsmeow_lid_map WHERE lid = ?`, lidUser).Scan(&pn)
	if errors.Is(err, sql.ErrNoRows) {
		return watypes.EmptyJID, nil
	}
	if err != nil {
		return watypes.EmptyJID, err
	}
	pn = strings.TrimSpace(pn)
	if pn == "" {
		return watypes.EmptyJID, nil
	}
	return watypes.NewJID(pn, watypes.DefaultUserServer), nil
}

// LookupLIDsFromSessionStore looks up all LID JIDs associated with pnUser in
// the read-only whatsmeow_lid_map table of sessionPath.
func LookupLIDsFromSessionStore(sessionPath, pnUser string) ([]watypes.JID, error) {
	pnUser = strings.TrimSpace(pnUser)
	if pnUser == "" {
		return nil, nil
	}
	dbh, err := openSessionStoreReadOnly(sessionPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = dbh.Close() }()

	rows, err := dbh.Query(`SELECT lid FROM whatsmeow_lid_map WHERE pn = ?`, pnUser)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var lids []watypes.JID
	for rows.Next() {
		var lid string
		if err := rows.Scan(&lid); err != nil {
			return nil, err
		}
		if lid = strings.TrimSpace(lid); lid != "" {
			lids = append(lids, watypes.NewJID(lid, watypes.HiddenUserServer))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return lids, nil
}

// LoadLIDMapFromSessionStore loads all LID <-> phone-number JID mappings from
// the read-only whatsmeow_lid_map table of sessionPath. Missing session files
// return empty maps with a nil error.
func LoadLIDMapFromSessionStore(sessionPath string) (lidToPN map[string]watypes.JID, pnToLIDs map[string][]watypes.JID, err error) {
	dbh, err := openSessionStoreReadOnly(sessionPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	defer func() { _ = dbh.Close() }()

	rows, err := dbh.Query(`SELECT lid, pn FROM whatsmeow_lid_map`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	lidToPN = make(map[string]watypes.JID)
	pnToLIDs = make(map[string][]watypes.JID)
	for rows.Next() {
		var lid, pn string
		if err := rows.Scan(&lid, &pn); err != nil {
			return nil, nil, err
		}
		lid = strings.TrimSpace(lid)
		pn = strings.TrimSpace(pn)
		if lid == "" || pn == "" {
			continue
		}
		lidToPN[lid] = watypes.NewJID(pn, watypes.DefaultUserServer)
		pnToLIDs[pn] = append(pnToLIDs[pn], watypes.NewJID(lid, watypes.HiddenUserServer))
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return lidToPN, pnToLIDs, nil
}

func (b *Bridge) lookupPNFromSessionStore(lidUser string) (watypes.JID, error) {
	return LookupPNFromSessionStore(b.sessionPath, lidUser)
}

func (b *Bridge) lookupLIDFromSessionStore(pnUser string) watypes.JID {
	lids, err := LookupLIDsFromSessionStore(b.sessionPath, pnUser)
	if err != nil || len(lids) == 0 {
		return watypes.EmptyJID
	}
	return lids[0]
}

func (b *Bridge) avatarCacheEntry(key string) (avatarCacheEntry, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.avatars == nil {
		return avatarCacheEntry{}, false
	}
	entry, ok := b.avatars[key]
	if !ok {
		return avatarCacheEntry{}, false
	}
	return avatarCacheEntry{
		ProfileID: entry.ProfileID,
		MIME:      entry.MIME,
		Data:      cloneBytes(entry.Data),
		FetchedAt: entry.FetchedAt,
		Missing:   entry.Missing,
	}, true
}

func (b *Bridge) storeAvatarCache(key string, entry avatarCacheEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.avatars == nil {
		b.avatars = map[string]avatarCacheEntry{}
	}
	entry.Data = cloneBytes(entry.Data)
	b.avatars[key] = entry
}

func (b *Bridge) groupParticipantsJSON(participants []watypes.GroupParticipant) (string, error) {
	return b.groupParticipantsJSONWithExisting(participants, "")
}

func (b *Bridge) groupParticipantsJSONWithExisting(participants []watypes.GroupParticipant, existingJSON string) (string, error) {
	if len(participants) == 0 {
		return "[]", nil
	}
	ownIDs := b.ownIdentityJIDs()
	existingNames := parseExistingParticipantNames(existingJSON)
	items := make([]participantJSON, 0, len(participants))
	seenByAddr := make(map[string]int, len(participants))
	for _, participant := range participants {
		jid := participant.JID
		if participant.PhoneNumber.User != "" {
			jid = participant.PhoneNumber
		} else if jid.IsEmpty() && !participant.LID.IsEmpty() {
			jid = participant.LID
		}
		if jid.IsEmpty() {
			continue
		}
		addr := b.addressForJID(jid)
		name := b.resolveGroupParticipantName(participant, jid, addr, existingNames)
		isMe := b.matchesAnyJID(ownIDs, participant.JID, participant.PhoneNumber, participant.LID)
		if addr != "" {
			if idx, ok := seenByAddr[addr]; ok {
				items[idx].IsMe = items[idx].IsMe || isMe
				if looksLikeRawIdentifier(items[idx].Name) && !looksLikeRawIdentifier(name) {
					items[idx].Name = name
				}
				continue
			}
			seenByAddr[addr] = len(items)
		}
		items = append(items, participantJSON{
			Name:   name,
			Number: addr,
			IsMe:   isMe,
		})
	}
	if len(items) == 0 {
		return "[]", nil
	}
	return marshalParticipants(items)
}

func (b *Bridge) resolveGroupParticipantName(participant watypes.GroupParticipant, primaryJID watypes.JID, primaryAddr string, existingNames map[string]string) string {
	displayName := strings.TrimSpace(participant.DisplayName)
	if displayName != "" && !looksLikeRawIdentifier(displayName) {
		return displayName
	}
	contactNamed, contactRedacted := b.groupParticipantContactName(participant)
	if contactNamed != "" {
		return contactNamed
	}
	if len(existingNames) > 0 {
		for _, candidate := range []string{
			primaryAddr,
			b.addressForJID(participant.PhoneNumber),
			b.addressForJID(participant.JID),
			b.addressForJID(participant.LID),
			StoredAddress(participant.PhoneNumber),
			StoredAddress(participant.JID),
			StoredAddress(participant.LID),
		} {
			if candidate == "" {
				continue
			}
			if preserved := existingNames[candidate]; preserved != "" {
				return preserved
			}
		}
	}
	return firstNonEmpty(displayName, contactRedacted, primaryAddr, fallbackChatName(primaryJID))
}

func (b *Bridge) groupParticipantContactName(participant watypes.GroupParticipant) (named string, redacted string) {
	b.mu.RLock()
	cli := b.client
	b.mu.RUnlock()
	if cli == nil || cli.Store == nil || cli.Store.Contacts == nil {
		return "", ""
	}
	seen := make(map[string]struct{}, 6)
	candidates := make([]watypes.JID, 0, 6)
	addCandidate := func(jid watypes.JID) {
		jid = jid.ToNonAD()
		if jid.IsEmpty() {
			return
		}
		key := jid.String()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, jid)
	}
	for _, base := range []watypes.JID{participant.PhoneNumber, participant.JID, participant.LID} {
		addCandidate(base)
		if !base.IsEmpty() {
			addCandidate(b.canonicalJID(base))
		}
	}
	for _, candidate := range candidates {
		contact, err := cli.Store.Contacts.GetContact(context.Background(), candidate)
		if err != nil || !contact.Found {
			continue
		}
		primary := firstNonEmpty(
			strings.TrimSpace(contact.FullName),
			strings.TrimSpace(contact.FirstName),
			strings.TrimSpace(contact.PushName),
			strings.TrimSpace(contact.BusinessName),
		)
		if primary != "" && !looksLikeRawIdentifier(primary) {
			return primary, ""
		}
		if redacted == "" {
			redacted = firstNonEmpty(primary, strings.TrimSpace(contact.RedactedPhone))
		}
	}
	return "", redacted
}

func parseExistingParticipantNames(rawJSON string) map[string]string {
	if strings.TrimSpace(rawJSON) == "" || rawJSON == "[]" {
		return nil
	}
	var participants []participantJSON
	if err := json.Unmarshal([]byte(rawJSON), &participants); err != nil || len(participants) == 0 {
		return nil
	}
	names := make(map[string]string, len(participants))
	for _, p := range participants {
		name := strings.TrimSpace(p.Name)
		number := strings.TrimSpace(p.Number)
		if number == "" || name == "" || looksLikeRawIdentifier(name) {
			continue
		}
		names[number] = name
	}
	return names
}

func (b *Bridge) RepairUnavailableMediaPlaceholders(limit int) error {
	if limit <= 0 {
		limit = maxUnavailablePlaceholderRepairs
	}

	b.mu.RLock()
	cli := b.client
	connected := b.connected
	b.mu.RUnlock()
	if cli == nil || !connected {
		return errors.New("whatsapp live sync is not connected")
	}

	placeholders, err := b.store.ListLegacyWhatsAppMediaPlaceholders(limit)
	if err != nil {
		return fmt.Errorf("list unavailable WhatsApp placeholders: %w", err)
	}

	for _, msg := range placeholders {
		if !shouldRequestUnavailablePlaceholder(msg) {
			continue
		}
		targets := b.unavailablePlaceholderTargets(msg)
		if len(targets) == 0 {
			continue
		}
		sourceID := strings.TrimSpace(msg.SourceID)
		for _, target := range targets {
			requestKey := unavailableRepairRequestKey(sourceID, target.chatJID)
			if !b.markUnavailableRepairRequest(requestKey) {
				continue
			}

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_, err := sendTextMessage(cli, ctx, target.chatJID, cli.BuildUnavailableMessageRequest(target.chatJID, target.senderJID, sourceID), whatsmeow.SendRequestExtra{
				Peer: true,
			})
			cancel()
			if err != nil {
				b.clearUnavailableRepairRequest(requestKey)
				b.logger.Debug().
					Err(err).
					Str("conversation_id", msg.ConversationID).
					Str("chat_jid", target.chatJID.String()).
					Str("source_id", sourceID).
					Msg("Failed to request WhatsApp placeholder resend")
				continue
			}

			b.logger.Debug().
				Str("conversation_id", msg.ConversationID).
				Str("chat_jid", target.chatJID.String()).
				Str("source_id", sourceID).
				Msg("Requested WhatsApp placeholder resend for legacy media repair")

			b.requestHistorySyncAroundPlaceholder(cli, msg, target)
		}
	}

	return nil
}

func (b *Bridge) repairUnavailableMediaPlaceholdersAsync() {
	if err := b.RepairUnavailableMediaPlaceholders(maxUnavailablePlaceholderRepairs); err != nil && !strings.Contains(err.Error(), "not connected") {
		b.logger.Debug().Err(err).Msg("Failed to request WhatsApp placeholder resends")
	}
}

func shouldRequestUnavailablePlaceholder(msg *db.Message) bool {
	if msg == nil {
		return false
	}
	if strings.TrimSpace(msg.SourcePlatform) != "whatsapp" {
		return false
	}
	if strings.TrimSpace(msg.MediaID) != "" {
		return false
	}
	if strings.TrimSpace(msg.SourceID) == "" {
		return false
	}
	switch strings.TrimSpace(msg.Body) {
	case "[Photo]", "[Video]", "[Audio]", "[Voice note]", "[Sticker]":
		return true
	default:
		return false
	}
}

func (b *Bridge) unavailablePlaceholderTargets(msg *db.Message) []unavailableRepairTarget {
	chatJID, err := parseConversationJID(msg.ConversationID)
	if err != nil {
		return nil
	}
	chatJID = b.canonicalJID(chatJID)
	if chatJID.Server != watypes.DefaultUserServer && chatJID.Server != watypes.HiddenUserServer {
		return nil
	}

	targets := []unavailableRepairTarget{{
		chatJID: chatJID,
	}}
	if !msg.IsFromMe {
		targets[0].senderJID = chatJID
	}
	if lid := b.lookupLIDFromSessionStore(chatJID.User); !lid.IsEmpty() && lid.ToNonAD() != chatJID.ToNonAD() {
		alt := unavailableRepairTarget{chatJID: lid.ToNonAD()}
		if !msg.IsFromMe {
			alt.senderJID = alt.chatJID
		}
		targets = append(targets, alt)
	}
	return targets
}

func unavailableRepairRequestKey(sourceID string, chatJID watypes.JID) string {
	sourceID = strings.TrimSpace(sourceID)
	chat := strings.TrimSpace(chatJID.String())
	if sourceID == "" || chat == "" {
		return ""
	}
	return chat + "|" + sourceID
}

func (b *Bridge) requestHistorySyncAroundPlaceholder(cli *whatsmeow.Client, placeholder *db.Message, target unavailableRepairTarget) {
	anchorMessages, err := b.store.GetMessagesByConversationAfter(placeholder.ConversationID, placeholder.TimestampMS, placeholder.MessageID, 1)
	if err != nil || len(anchorMessages) == 0 {
		return
	}
	anchor := anchorMessages[0]
	if anchor == nil || strings.TrimSpace(anchor.SourceID) == "" {
		return
	}

	requestKey := "history|" + unavailableRepairRequestKey(strings.TrimSpace(placeholder.SourceID), target.chatJID)
	if !b.markUnavailableRepairRequest(requestKey) {
		return
	}

	anchorInfo := &watypes.MessageInfo{
		MessageSource: watypes.MessageSource{
			Chat:     target.chatJID,
			Sender:   watypes.EmptyJID,
			IsFromMe: anchor.IsFromMe,
			IsGroup:  false,
		},
		ID:        watypes.MessageID(strings.TrimSpace(anchor.SourceID)),
		Timestamp: time.UnixMilli(anchor.TimestampMS),
	}
	if !anchor.IsFromMe {
		anchorInfo.Sender = target.chatJID
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := sendTextMessage(cli, ctx, target.chatJID, cli.BuildHistorySyncRequest(anchorInfo, 10), whatsmeow.SendRequestExtra{
		Peer: true,
	}); err != nil {
		b.clearUnavailableRepairRequest(requestKey)
		b.logger.Debug().
			Err(err).
			Str("conversation_id", placeholder.ConversationID).
			Str("chat_jid", target.chatJID.String()).
			Str("source_id", strings.TrimSpace(placeholder.SourceID)).
			Msg("Failed to request WhatsApp history sync for legacy media repair")
		return
	}

	b.logger.Debug().
		Str("conversation_id", placeholder.ConversationID).
		Str("chat_jid", target.chatJID.String()).
		Str("source_id", strings.TrimSpace(placeholder.SourceID)).
		Msg("Requested WhatsApp history sync for legacy media repair")
}

func (b *Bridge) markUnavailableRepairRequest(requestKey string) bool {
	requestKey = strings.TrimSpace(requestKey)
	if requestKey == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unavailableRepairRequests == nil {
		b.unavailableRepairRequests = map[string]time.Time{}
	}
	if requestedAt, ok := b.unavailableRepairRequests[requestKey]; ok && time.Since(requestedAt) < unavailablePlaceholderRepairCooldown {
		return false
	}
	b.unavailableRepairRequests[requestKey] = time.Now()
	return true
}

func (b *Bridge) clearUnavailableRepairRequest(requestKey string) {
	requestKey = strings.TrimSpace(requestKey)
	if requestKey == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unavailableRepairRequests == nil {
		return
	}
	delete(b.unavailableRepairRequests, requestKey)
}

func (b *Bridge) clearUnavailableRepairRequestsForSource(sourceID string) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unavailableRepairRequests == nil {
		return
	}
	suffix := "|" + sourceID
	for requestKey := range b.unavailableRepairRequests {
		if strings.HasSuffix(requestKey, suffix) {
			delete(b.unavailableRepairRequests, requestKey)
		}
	}
}

func (b *Bridge) emitStatusChange() {
	if b.callbacks.OnStatusChange != nil {
		b.callbacks.OnStatusChange()
	}
}

func marshalParticipants(items []participantJSON) (string, error) {
	data, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func encodeStoredMediaRef(ref storedMediaRef) string {
	data, err := json.Marshal(ref)
	if err != nil {
		return ""
	}
	return "wa:" + base64.RawURLEncoding.EncodeToString(data)
}

func decodeStoredMediaRef(value string) (storedMediaRef, error) {
	var ref storedMediaRef
	if !strings.HasPrefix(value, "wa:") {
		return ref, errors.New("invalid WhatsApp media reference")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, "wa:"))
	if err != nil {
		return ref, fmt.Errorf("decode WhatsApp media reference: %w", err)
	}
	if err := json.Unmarshal(raw, &ref); err != nil {
		return ref, fmt.Errorf("unmarshal WhatsApp media reference: %w", err)
	}
	return ref, nil
}

func parseConversationJID(conversationID string) (watypes.JID, error) {
	if !strings.HasPrefix(conversationID, "whatsapp:") {
		return watypes.JID{}, fmt.Errorf("invalid WhatsApp conversation id: %s", conversationID)
	}
	jid, err := watypes.ParseJID(strings.TrimPrefix(conversationID, "whatsapp:"))
	if err != nil {
		return watypes.JID{}, fmt.Errorf("parse WhatsApp conversation id: %w", err)
	}
	return jid, nil
}

func mediaTypeForMIME(mime string) (whatsmeow.MediaType, error) {
	mime = strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.HasPrefix(mime, "image/"):
		return whatsmeow.MediaImage, nil
	case strings.HasPrefix(mime, "audio/"):
		return whatsmeow.MediaAudio, nil
	case strings.HasPrefix(mime, "video/"):
		return whatsmeow.MediaVideo, nil
	default:
		return whatsmeow.MediaDocument, nil
	}
}

func outgoingMediaMessage(upload whatsmeow.UploadResponse, mime, filename string, mediaType whatsmeow.MediaType, caption, replyToID string) *waE2E.Message {
	contextInfo := outgoingReplyContext(replyToID)
	switch mediaType {
	case whatsmeow.MediaImage:
		return &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{
				Mimetype:      proto.String(mime),
				Caption:       optionalProtoString(caption),
				URL:           proto.String(upload.URL),
				DirectPath:    proto.String(upload.DirectPath),
				MediaKey:      upload.MediaKey,
				FileEncSHA256: upload.FileEncSHA256,
				FileSHA256:    upload.FileSHA256,
				FileLength:    proto.Uint64(upload.FileLength),
				ContextInfo:   contextInfo,
			},
		}
	case whatsmeow.MediaVideo:
		return &waE2E.Message{
			VideoMessage: &waE2E.VideoMessage{
				Mimetype:      proto.String(mime),
				Caption:       optionalProtoString(caption),
				URL:           proto.String(upload.URL),
				DirectPath:    proto.String(upload.DirectPath),
				MediaKey:      upload.MediaKey,
				FileEncSHA256: upload.FileEncSHA256,
				FileSHA256:    upload.FileSHA256,
				FileLength:    proto.Uint64(upload.FileLength),
				ContextInfo:   contextInfo,
			},
		}
	case whatsmeow.MediaAudio:
		return &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				Mimetype:      proto.String(mime),
				URL:           proto.String(upload.URL),
				DirectPath:    proto.String(upload.DirectPath),
				MediaKey:      upload.MediaKey,
				FileEncSHA256: upload.FileEncSHA256,
				FileSHA256:    upload.FileSHA256,
				FileLength:    proto.Uint64(upload.FileLength),
				ContextInfo:   contextInfo,
			},
		}
	default:
		displayName := filepath.Base(strings.TrimSpace(filename))
		if displayName == "." || displayName == "" {
			displayName = "Attachment"
		}
		return &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{
				Mimetype:      proto.String(mime),
				Caption:       optionalProtoString(caption),
				FileName:      proto.String(displayName),
				Title:         proto.String(displayName),
				URL:           proto.String(upload.URL),
				DirectPath:    proto.String(upload.DirectPath),
				MediaKey:      upload.MediaKey,
				FileEncSHA256: upload.FileEncSHA256,
				FileSHA256:    upload.FileSHA256,
				FileLength:    proto.Uint64(upload.FileLength),
				ContextInfo:   contextInfo,
			},
		}
	}
}

func storedMediaRefFromUpload(upload whatsmeow.UploadResponse) storedMediaRef {
	return storedMediaRef{
		URL:           strings.TrimSpace(upload.URL),
		DirectPath:    strings.TrimSpace(upload.DirectPath),
		FileSHA256:    encodeBytes(upload.FileSHA256),
		FileEncSHA256: encodeBytes(upload.FileEncSHA256),
		FileLength:    upload.FileLength,
	}
}

func cloneBytes(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	return append([]byte(nil), data...)
}

func extractStoredMediaRef(msg *waE2E.Message) (storedMediaRef, []byte, string, bool) {
	msg = unwrapWhatsAppMessage(msg)
	switch {
	case msg == nil:
		return storedMediaRef{}, nil, "", false
	case msg.GetImageMessage() != nil:
		part := msg.GetImageMessage()
		return storedMediaRef{
			URL:           strings.TrimSpace(part.GetURL()),
			DirectPath:    strings.TrimSpace(part.GetDirectPath()),
			FileSHA256:    encodeBytes(part.GetFileSHA256()),
			FileEncSHA256: encodeBytes(part.GetFileEncSHA256()),
			FileLength:    part.GetFileLength(),
		}, part.GetMediaKey(), part.GetMimetype(), true
	case msg.GetVideoMessage() != nil:
		part := msg.GetVideoMessage()
		mimeType := part.GetMimetype()
		if part.GetGifPlayback() {
			mimeType = storedWhatsAppGIFMIME(mimeType)
		}
		return storedMediaRef{
			URL:           strings.TrimSpace(part.GetURL()),
			DirectPath:    strings.TrimSpace(part.GetDirectPath()),
			FileSHA256:    encodeBytes(part.GetFileSHA256()),
			FileEncSHA256: encodeBytes(part.GetFileEncSHA256()),
			FileLength:    part.GetFileLength(),
		}, part.GetMediaKey(), mimeType, true
	case msg.GetAudioMessage() != nil:
		part := msg.GetAudioMessage()
		return storedMediaRef{
			URL:           strings.TrimSpace(part.GetURL()),
			DirectPath:    strings.TrimSpace(part.GetDirectPath()),
			FileSHA256:    encodeBytes(part.GetFileSHA256()),
			FileEncSHA256: encodeBytes(part.GetFileEncSHA256()),
			FileLength:    part.GetFileLength(),
		}, part.GetMediaKey(), part.GetMimetype(), true
	case msg.GetDocumentMessage() != nil:
		part := msg.GetDocumentMessage()
		return storedMediaRef{
			URL:           strings.TrimSpace(part.GetURL()),
			DirectPath:    strings.TrimSpace(part.GetDirectPath()),
			FileSHA256:    encodeBytes(part.GetFileSHA256()),
			FileEncSHA256: encodeBytes(part.GetFileEncSHA256()),
			FileLength:    part.GetFileLength(),
		}, part.GetMediaKey(), part.GetMimetype(), true
	case msg.GetStickerMessage() != nil:
		part := msg.GetStickerMessage()
		return storedMediaRef{
			URL:           strings.TrimSpace(part.GetURL()),
			DirectPath:    strings.TrimSpace(part.GetDirectPath()),
			FileSHA256:    encodeBytes(part.GetFileSHA256()),
			FileEncSHA256: encodeBytes(part.GetFileEncSHA256()),
			FileLength:    part.GetFileLength(),
		}, part.GetMediaKey(), firstNonEmpty(strings.TrimSpace(part.GetMimetype()), "image/webp"), true
	default:
		return storedMediaRef{}, nil, "", false
	}
}

// ExtractStoredMediaRef exposes the retained pure media-reference extractor
// to transport decoders without duplicating WhatsApp proto handling.
func ExtractStoredMediaRef(msg *waE2E.Message) (StoredMediaRef, []byte, string, bool) {
	return extractStoredMediaRef(msg)
}

func encodeBytes(value []byte) string {
	if len(value) == 0 {
		return ""
	}
	return fmt.Sprintf("%x", value)
}

func decodeHexBytes(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	return hex.DecodeString(value)
}

func normalizeReplyToID(replyToID string) string {
	replyToID = strings.TrimSpace(replyToID)
	if replyToID == "" {
		return ""
	}
	return "whatsapp:" + strings.TrimPrefix(replyToID, "whatsapp:")
}

func optionalProtoString(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return proto.String(value)
}

// resolveWhatsAppEditReplyStanzaID returns the authoritative WhatsApp wire
// quote stanza ID atomically loaded with target by EditPlatformMessage.
// Historical fallback to target.ReplyToID is used only when no separate stanza
// record existed in whatsapp_reply_quote_stanzas (pre-upgrade rows).
func resolveWhatsAppEditReplyStanzaID(target *db.Message) string {
	if target == nil {
		return ""
	}
	if stanzaID := strings.TrimPrefix(strings.TrimSpace(target.ReplyQuoteStanzaID), "whatsapp:"); stanzaID != "" {
		return stanzaID
	}
	replyToID := strings.TrimSpace(target.ReplyToID)
	if replyToID == "" {
		return ""
	}
	return strings.TrimPrefix(replyToID, "whatsapp:")
}

// checkReplyConversation refuses a reply to a message of another conversation.
// The v2 outbox checks its own replies before it stores them, so
// SendTextRequest and SendMediaRequest don't call this.
func (b *Bridge) checkReplyConversation(conversationID, replyToID string) error {
	replyToID = normalizeReplyToID(replyToID)
	if replyToID == "" || b.store == nil {
		return nil
	}
	return markSendNotDispatched(b.store.CheckReplyTarget(conversationID, replyToID), true)
}

func outgoingReplyContext(replyToID string) *waE2E.ContextInfo {
	replyToID = normalizeReplyToID(replyToID)
	if replyToID == "" {
		return nil
	}
	return &waE2E.ContextInfo{
		StanzaID: proto.String(strings.TrimPrefix(replyToID, "whatsapp:")),
	}
}

func outgoingTextMessage(body, replyToID string) *waE2E.Message {
	contextInfo := outgoingReplyContext(replyToID)
	if contextInfo == nil {
		return &waE2E.Message{Conversation: proto.String(body)}
	}
	return &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String(body),
			ContextInfo: contextInfo,
		},
	}
}

func extractMessageBody(msg *waE2E.Message) string {
	msg = unwrapWhatsAppMessage(msg)
	switch {
	case msg == nil:
		return ""
	case strings.TrimSpace(msg.GetConversation()) != "":
		return strings.TrimSpace(msg.GetConversation())
	case strings.TrimSpace(msg.GetExtendedTextMessage().GetText()) != "":
		return strings.TrimSpace(msg.GetExtendedTextMessage().GetText())
	case msg.GetImageMessage() != nil:
		return firstNonEmpty(strings.TrimSpace(msg.GetImageMessage().GetCaption()), "[Photo]")
	case msg.GetVideoMessage() != nil:
		if msg.GetVideoMessage().GetGifPlayback() {
			return firstNonEmpty(strings.TrimSpace(msg.GetVideoMessage().GetCaption()), "[GIF]")
		}
		return firstNonEmpty(strings.TrimSpace(msg.GetVideoMessage().GetCaption()), "[Video]")
	case msg.GetPtvMessage() != nil:
		// PTV = "push-to-video", the short round video clips WhatsApp added
		// in 2023. Proto field is *VideoMessage; caption is usually empty.
		return firstNonEmpty(strings.TrimSpace(msg.GetPtvMessage().GetCaption()), "[Video]")
	case msg.GetAudioMessage() != nil:
		if msg.GetAudioMessage().GetPTT() {
			return "[Voice note]"
		}
		return "[Audio]"
	case msg.GetDocumentMessage() != nil:
		return firstNonEmpty(strings.TrimSpace(msg.GetDocumentMessage().GetCaption()), "[Document]")
	case msg.GetStickerMessage() != nil:
		return "[Sticker]"
	case msg.GetStickerPackMessage() != nil:
		if name := strings.TrimSpace(msg.GetStickerPackMessage().GetName()); name != "" {
			return "[Sticker pack: " + name + "]"
		}
		return "[Sticker pack]"
	case msg.GetAlbumMessage() != nil:
		// Album is a container marker — the images/videos follow as separate
		// messages. Surface as a single-line placeholder so the thread
		// doesn't get silently polluted with empty/ghost rows.
		return "[Album]"
	case msg.GetContactMessage() != nil || msg.GetContactsArrayMessage() != nil:
		return "[Contact]"
	case locationMessagePlaceholder(msg) != "":
		return locationMessagePlaceholder(msg)
	case msg.GetLiveLocationMessage() != nil:
		return "[Live location]"
	case pollMessagePlaceholder(msg) != "":
		return pollMessagePlaceholder(msg)
	case msg.GetPollUpdateMessage() != nil:
		return "[Poll vote]"
	case msg.GetEventMessage() != nil:
		if name := strings.TrimSpace(msg.GetEventMessage().GetName()); name != "" {
			if msg.GetEventMessage().GetIsCanceled() {
				return "[Event canceled: " + name + "]"
			}
			return "[Event: " + name + "]"
		}
		return "[Event]"
	case msg.GetEventInviteMessage() != nil:
		return "[Event invite]"
	case msg.GetGroupInviteMessage() != nil:
		if name := strings.TrimSpace(msg.GetGroupInviteMessage().GetGroupName()); name != "" {
			return "[Group invite: " + name + "]"
		}
		return "[Group invite]"
	case msg.GetPinInChatMessage() != nil:
		// Type 1 = pin, 2 = unpin (per whatsmeow's enum; other values treated as pin)
		if msg.GetPinInChatMessage().GetType() == 2 {
			return "[Unpinned message]"
		}
		return "[Pinned message]"
	case msg.GetCallLogMesssage() != nil:
		call := msg.GetCallLogMesssage()
		if call.GetIsVideo() {
			return "[Video call]"
		}
		return "[Voice call]"
	case msg.GetCommentMessage() != nil:
		// A comment wraps another message (could be text, image with caption,
		// video, etc.). Recurse into the inner message so we don't lose the
		// caption on image/video comments.
		if inner := extractMessageBody(msg.GetCommentMessage().GetMessage()); inner != "" && inner != "[Unsupported message]" {
			return inner
		}
		return "[Comment]"
	case msg.GetInteractiveMessage() != nil:
		inter := msg.GetInteractiveMessage()
		if body := strings.TrimSpace(inter.GetBody().GetText()); body != "" {
			return body
		}
		if header := strings.TrimSpace(inter.GetHeader().GetTitle()); header != "" {
			return header
		}
		return "[Interactive message]"
	case msg.GetInteractiveResponseMessage() != nil:
		if body := strings.TrimSpace(msg.GetInteractiveResponseMessage().GetBody().GetText()); body != "" {
			return body
		}
		return "[Interactive response]"
	case msg.GetButtonsMessage() != nil:
		btn := msg.GetButtonsMessage()
		if text := strings.TrimSpace(btn.GetContentText()); text != "" {
			return text
		}
		if text := strings.TrimSpace(btn.GetText()); text != "" {
			return text
		}
		return "[Buttons message]"
	case msg.GetButtonsResponseMessage() != nil:
		if txt := strings.TrimSpace(msg.GetButtonsResponseMessage().GetSelectedDisplayText()); txt != "" {
			return txt
		}
		return "[Buttons response]"
	case msg.GetListMessage() != nil:
		lst := msg.GetListMessage()
		if desc := strings.TrimSpace(lst.GetDescription()); desc != "" {
			return desc
		}
		if title := strings.TrimSpace(lst.GetTitle()); title != "" {
			return title
		}
		return "[List message]"
	case msg.GetListResponseMessage() != nil:
		if title := strings.TrimSpace(msg.GetListResponseMessage().GetTitle()); title != "" {
			return title
		}
		return "[List response]"
	case msg.GetTemplateMessage() != nil:
		return "[Template message]"
	case msg.GetTemplateButtonReplyMessage() != nil:
		if txt := strings.TrimSpace(msg.GetTemplateButtonReplyMessage().GetSelectedDisplayText()); txt != "" {
			return txt
		}
		return "[Template reply]"
	case msg.GetHighlyStructuredMessage() != nil:
		return "[Structured message]"
	case msg.GetKeepInChatMessage() != nil:
		return "[Kept message]"
	case msg.GetProductMessage() != nil:
		return "[Product]"
	case msg.GetOrderMessage() != nil:
		return "[Order]"
	case msg.GetInvoiceMessage() != nil:
		return "[Invoice]"
	case msg.GetRequestPhoneNumberMessage() != nil:
		return "[Phone number request]"
	case msg.GetNewsletterAdminInviteMessage() != nil:
		if name := strings.TrimSpace(msg.GetNewsletterAdminInviteMessage().GetNewsletterName()); name != "" {
			return "[Newsletter admin invite: " + name + "]"
		}
		return "[Newsletter admin invite]"
	case msg.GetScheduledCallCreationMessage() != nil:
		if title := strings.TrimSpace(msg.GetScheduledCallCreationMessage().GetTitle()); title != "" {
			return "[Scheduled call: " + title + "]"
		}
		return "[Scheduled call]"
	case msg.GetScheduledCallEditMessage() != nil:
		return "[Scheduled call update]"
	case msg.GetProtocolMessage() != nil,
		msg.GetSenderKeyDistributionMessage() != nil,
		msg.GetFastRatchetKeySenderKeyDistributionMessage() != nil,
		msg.GetPlaceholderMessage() != nil,
		msg.GetSecretEncryptedMessage() != nil,
		msg.GetMessageContextInfo() != nil && proto.Size(msg) <= proto.Size(msg.GetMessageContextInfo())+4:
		// Control/sync traffic that should never surface as a new thread row:
		// group-key rotations, admin protocol events (ephemeral settings,
		// history sync, etc.), disappearing-message key shares, and lone
		// MessageContextInfo envelopes. Revoke (delete) and MESSAGE_EDIT are
		// intercepted earlier by handleProtocolMessage, which mutates the
		// existing row; everything else here returns empty so the insert is
		// skipped rather than rendered.
		return ""
	case hasUnsupportedWhatsAppContent(msg):
		return "[Unsupported message]"
	default:
		return ""
	}
}

// ExtractMessageBody exposes the retained pure message-body extractor to
// transport decoders.
func ExtractMessageBody(msg *waE2E.Message) string {
	return extractMessageBody(msg)
}

// locationMessagePlaceholder returns a human-readable body for a LocationMessage,
// or "" if the message isn't a location. Prefers the name, then the address,
// then a generic [Location] placeholder. Coordinates are omitted since they're
// not useful as a thread body.
func locationMessagePlaceholder(msg *waE2E.Message) string {
	loc := msg.GetLocationMessage()
	if loc == nil {
		return ""
	}
	if name := strings.TrimSpace(loc.GetName()); name != "" {
		return "[Location: " + name + "]"
	}
	if addr := strings.TrimSpace(loc.GetAddress()); addr != "" {
		return "[Location: " + addr + "]"
	}
	return "[Location]"
}

// pollMessagePlaceholder returns a human-readable body for any of the poll
// variants (V1-V6), or "" if the message isn't a poll. The poll "name" is the
// question text.
func pollMessagePlaceholder(msg *waE2E.Message) string {
	candidates := []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(),
		msg.GetPollCreationMessageV2(),
		msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV5(),
		msg.GetPollCreationMessageV6(),
	}
	for _, poll := range candidates {
		if poll == nil {
			continue
		}
		if q := strings.TrimSpace(poll.GetName()); q != "" {
			return "[Poll: " + q + "]"
		}
		return "[Poll]"
	}
	return ""
}

// describeWhatsAppMessageContent returns a comma-separated list of non-nil
// top-level fields on the message, so we can tell in the log what kind of
// message fell through to [Unsupported message]. No protobuf bodies are
// logged, only type names — safe to log at info level.
func describeWhatsAppMessageContent(msg *waE2E.Message) string {
	msg = unwrapWhatsAppMessage(msg)
	if msg == nil {
		return ""
	}
	var present []string
	check := func(name string, nonNil bool) {
		if nonNil {
			present = append(present, name)
		}
	}
	// Media-ish types we already handle are intentionally excluded — those
	// never reach the unsupported fallback.
	check("Buttons", msg.GetButtonsMessage() != nil)
	check("ButtonsResponse", msg.GetButtonsResponseMessage() != nil)
	check("List", msg.GetListMessage() != nil)
	check("ListResponse", msg.GetListResponseMessage() != nil)
	check("Template", msg.GetTemplateMessage() != nil)
	check("TemplateButtonReply", msg.GetTemplateButtonReplyMessage() != nil)
	check("Order", msg.GetOrderMessage() != nil)
	check("Product", msg.GetProductMessage() != nil)
	check("Invoice", msg.GetInvoiceMessage() != nil)
	check("Interactive", msg.GetInteractiveMessage() != nil)
	check("InteractiveResponse", msg.GetInteractiveResponseMessage() != nil)
	check("Protocol", msg.GetProtocolMessage() != nil)
	check("SendPayment", msg.GetSendPaymentMessage() != nil)
	check("RequestPayment", msg.GetRequestPaymentMessage() != nil)
	check("NewsletterAdminInvite", msg.GetNewsletterAdminInviteMessage() != nil)
	check("EncEventResponse", msg.GetEncEventResponseMessage() != nil)
	check("PollResultSnapshot", msg.GetPollResultSnapshotMessage() != nil)
	check("PollAddOption", msg.GetPollAddOptionMessage() != nil)
	check("ReactionMessage", msg.GetReactionMessage() != nil)
	check("StickerPack", msg.GetStickerPackMessage() != nil)
	if len(present) == 0 {
		return "unknown"
	}
	return strings.Join(present, ",")
}

func hasUnsupportedWhatsAppContent(msg *waE2E.Message) bool {
	if msg == nil {
		return false
	}
	return proto.Size(msg) > 0
}

func extractReactionMessage(msg *waE2E.Message) *waE2E.ReactionMessage {
	msg = unwrapWhatsAppMessage(msg)
	if msg == nil {
		return nil
	}
	return msg.GetReactionMessage()
}

// ExtractReactionMessage exposes the retained pure reaction extractor to
// transport decoders.
func ExtractReactionMessage(msg *waE2E.Message) *waE2E.ReactionMessage {
	return extractReactionMessage(msg)
}

func extractReplyToID(msg *waE2E.Message) string {
	ctx := messageContextInfo(msg)
	if ctx == nil || strings.TrimSpace(ctx.GetStanzaID()) == "" {
		return ""
	}
	return "whatsapp:" + strings.TrimSpace(ctx.GetStanzaID())
}

// ExtractReplyToID exposes the retained pure reply extractor to transport
// decoders.
func ExtractReplyToID(msg *waE2E.Message) string {
	return extractReplyToID(msg)
}

// ExtractMentionedJIDs returns the WhatsApp JIDs declared by the message's
// retained ContextInfo extractor.
func ExtractMentionedJIDs(msg *waE2E.Message) []string {
	ctx := messageContextInfo(msg)
	if ctx == nil {
		return nil
	}
	return append([]string(nil), ctx.GetMentionedJID()...)
}

func extractProtocolMessage(msg *waE2E.Message) *waE2E.ProtocolMessage {
	msg = unwrapWhatsAppMessage(msg)
	if msg == nil {
		return nil
	}
	return msg.GetProtocolMessage()
}

// ExtractProtocolMessage exposes pure protocol-message unwrapping to
// transport decoders.
func ExtractProtocolMessage(msg *waE2E.Message) *waE2E.ProtocolMessage {
	return extractProtocolMessage(msg)
}

func hasEncryptedReactionMessage(msg *waE2E.Message) bool {
	msg = unwrapWhatsAppMessage(msg)
	return msg != nil && msg.GetEncReactionMessage() != nil
}

// HasEncryptedReactionMessage reports whether msg contains the encrypted
// reaction form that the retained bridge cannot decode yet.
func HasEncryptedReactionMessage(msg *waE2E.Message) bool {
	return hasEncryptedReactionMessage(msg)
}

func (b *Bridge) messageMentionsOwnAccount(msg *waE2E.Message) bool {
	ctx := messageContextInfo(msg)
	if ctx == nil {
		return false
	}
	mentioned := ctx.GetMentionedJID()
	if len(mentioned) == 0 {
		return false
	}

	ownIDs := b.ownIdentityJIDs()
	if len(ownIDs) == 0 {
		return false
	}
	for _, rawJID := range mentioned {
		mentionedJID, err := watypes.ParseJID(strings.TrimSpace(rawJID))
		if err != nil {
			continue
		}
		if b.matchesAnyJID(ownIDs, mentionedJID) {
			return true
		}
	}
	return false
}

func sameNormalizedWhatsAppJID(a, b watypes.JID) bool {
	a = a.ToNonAD()
	b = b.ToNonAD()
	if a.IsEmpty() || b.IsEmpty() {
		return false
	}
	return a.User != "" && a.User == b.User && a.Server == b.Server && a.Integrator == b.Integrator
}

func messageContextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	msg = unwrapWhatsAppMessage(msg)
	switch {
	case msg == nil:
		return nil
	case msg.GetExtendedTextMessage() != nil:
		return msg.GetExtendedTextMessage().GetContextInfo()
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetContextInfo()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetContextInfo()
	case msg.GetPtvMessage() != nil:
		return msg.GetPtvMessage().GetContextInfo()
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage().GetContextInfo()
	case msg.GetAudioMessage() != nil:
		return msg.GetAudioMessage().GetContextInfo()
	case msg.GetStickerMessage() != nil:
		return msg.GetStickerMessage().GetContextInfo()
	// The types below were added to extractMessageBody; without also
	// returning their ContextInfo here, replies to polls / locations /
	// events / group-invites would save with empty ReplyToID and render
	// as standalone messages instead of threaded replies.
	case msg.GetLocationMessage() != nil:
		return msg.GetLocationMessage().GetContextInfo()
	case msg.GetLiveLocationMessage() != nil:
		return msg.GetLiveLocationMessage().GetContextInfo()
	case msg.GetEventMessage() != nil:
		return msg.GetEventMessage().GetContextInfo()
	case msg.GetEventInviteMessage() != nil:
		return msg.GetEventInviteMessage().GetContextInfo()
	case msg.GetGroupInviteMessage() != nil:
		return msg.GetGroupInviteMessage().GetContextInfo()
	case msg.GetContactMessage() != nil:
		return msg.GetContactMessage().GetContextInfo()
	case msg.GetContactsArrayMessage() != nil:
		return msg.GetContactsArrayMessage().GetContextInfo()
	case msg.GetAlbumMessage() != nil:
		return msg.GetAlbumMessage().GetContextInfo()
	case msg.GetPollCreationMessage() != nil:
		return msg.GetPollCreationMessage().GetContextInfo()
	case msg.GetPollCreationMessageV2() != nil:
		return msg.GetPollCreationMessageV2().GetContextInfo()
	case msg.GetPollCreationMessageV3() != nil:
		return msg.GetPollCreationMessageV3().GetContextInfo()
	case msg.GetPollCreationMessageV5() != nil:
		return msg.GetPollCreationMessageV5().GetContextInfo()
	case msg.GetPollCreationMessageV6() != nil:
		return msg.GetPollCreationMessageV6().GetContextInfo()
	default:
		return nil
	}
}

func unwrapWhatsAppMessage(msg *waE2E.Message) *waE2E.Message {
	for msg != nil {
		switch {
		case msg.GetDeviceSentMessage() != nil && msg.GetDeviceSentMessage().GetMessage() != nil:
			msg = msg.GetDeviceSentMessage().GetMessage()
		case msg.GetEphemeralMessage() != nil && msg.GetEphemeralMessage().GetMessage() != nil:
			msg = msg.GetEphemeralMessage().GetMessage()
		case msg.GetViewOnceMessage() != nil && msg.GetViewOnceMessage().GetMessage() != nil:
			msg = msg.GetViewOnceMessage().GetMessage()
		case msg.GetViewOnceMessageV2() != nil && msg.GetViewOnceMessageV2().GetMessage() != nil:
			msg = msg.GetViewOnceMessageV2().GetMessage()
		case msg.GetViewOnceMessageV2Extension() != nil && msg.GetViewOnceMessageV2Extension().GetMessage() != nil:
			msg = msg.GetViewOnceMessageV2Extension().GetMessage()
		case msg.GetDocumentWithCaptionMessage() != nil && msg.GetDocumentWithCaptionMessage().GetMessage() != nil:
			msg = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetEditedMessage() != nil && msg.GetEditedMessage().GetMessage() != nil:
			msg = msg.GetEditedMessage().GetMessage()
		default:
			return msg
		}
	}
	return nil
}

func waConversationID(jid watypes.JID) string {
	return "whatsapp:" + jid.String()
}

// jidToPhone returns the phone number a phone-number JID names, or "". Only a
// JID on the phone-number server names one: a LID ("<digits>@lid"), a group
// or a newsletter also has an all-digit user, which is no phone number.
func jidToPhone(jid watypes.JID) string {
	if jid.Server != watypes.DefaultUserServer {
		return ""
	}
	user := strings.TrimSpace(jid.User)
	if user == "" {
		return ""
	}
	for _, r := range user {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return "+" + user
}

// fallbackChatName names a chat or person that has no name yet: the phone
// number, or else the JID itself. A raw JID contains "@", so
// looksLikeRawIdentifier lets a real name replace it when one arrives; a bare
// user part ("<digits>" for a LID or a group) would pass for a name and stick.
func fallbackChatName(jid watypes.JID) string {
	if phone := jidToPhone(jid); phone != "" {
		return phone
	}
	if strings.TrimSpace(jid.User) != "" && jid.Server != "" {
		return jid.ToNonAD().String()
	}
	return firstNonEmpty(strings.TrimSpace(jid.User), jid.String())
}

func shouldReplaceConversationName(existing, candidate string) bool {
	existing = strings.TrimSpace(existing)
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	if existing == "" {
		return true
	}
	return looksLikeRawIdentifier(existing) && !looksLikeRawIdentifier(candidate)
}

func looksLikeRawIdentifier(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if isRawPhoneIdentifier(value) {
		return true
	}
	return isRawWhatsAppJID(value)
}

func isRawPhoneIdentifier(value string) bool {
	if value == "" {
		return false
	}
	hasPlus := strings.HasPrefix(value, "+")
	rest := value
	if hasPlus {
		rest = value[1:]
	}
	if !hasPlus {
		// Match bare E.164 digit strings (7-15 digits, matching WhatsAppNative's isPhoneNumber).
		if len(rest) < 7 || len(rest) > 15 {
			return false
		}
		for _, r := range rest {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	digitCount := 0
	hasMask := false
	for _, r := range rest {
		if unicode.IsLetter(r) {
			return false
		}
		switch {
		case r >= '0' && r <= '9':
			digitCount++
		case r == '•':
			hasMask = true
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return false
		}
	}
	if hasMask {
		return digitCount >= 1
	}
	return digitCount >= 7 && digitCount <= 15
}

func isRawWhatsAppJID(value string) bool {
	if strings.ContainsAny(value, " \t\r\n") || strings.Count(value, "@") != 1 {
		return false
	}
	jid, err := watypes.ParseJID(value)
	if err != nil || strings.TrimSpace(jid.User) == "" {
		return false
	}
	switch jid.Server {
	case watypes.DefaultUserServer,
		watypes.HiddenUserServer,
		watypes.GroupServer,
		watypes.BroadcastServer,
		watypes.NewsletterServer,
		watypes.HostedServer,
		watypes.HostedLIDServer,
		watypes.BotServer:
		return true
	default:
		return false
	}
}

func convoName(convo *db.Conversation) string {
	if convo == nil {
		return ""
	}
	return strings.TrimSpace(convo.Name)
}

func isRecentMessage(ts time.Time) bool {
	if ts.IsZero() {
		return false
	}
	return time.Since(ts) <= recentIncomingWindow
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func maxInt64(a, c int64) int64 {
	if a > c {
		return a
	}
	return c
}

func (b *Bridge) reactionActorID(evt *waevents.Message) string {
	if evt == nil {
		return ""
	}
	if evt.Info.IsFromMe {
		return b.reactionActorIDForClient(nil)
	}
	if evt.Info.IsGroup && !evt.Info.Sender.IsEmpty() {
		return b.canonicalJID(evt.Info.Sender).String()
	}
	if !evt.Info.Chat.IsEmpty() {
		return b.canonicalJID(evt.Info.Chat).String()
	}
	if !evt.Info.Sender.IsEmpty() {
		return b.canonicalJID(evt.Info.Sender).String()
	}
	return ""
}

func (b *Bridge) reactionActorIDForClient(cli *whatsmeow.Client) string {
	if cli == nil {
		b.mu.RLock()
		cli = b.client
		b.mu.RUnlock()
	}
	if cli != nil && cli.Store != nil && cli.Store.ID != nil {
		return b.canonicalJID(*cli.Store.ID).String()
	}
	return "me"
}

// reactionRequestTargetSender names who sent the message a v2 reaction
// targets, as stored. whatsmeow's BuildMessageKey reads an empty sender as
// this account, so the empty JID is returned only for this account's own
// message. An incoming message with no stored sender is the other party's in a
// 1:1 chat, as the legacy reactionTargetSenderJID has it; in a group nothing
// names it, and named is false. A stored sender that is neither a JID nor a
// phone number names no one either (storedSenderJID).
//
// The sender is not mapped between phone number and LID here. In a 1:1 chat
// with a phone number or a LID it only tells BuildMessageKey the message is
// not this account's, which either form does; in a group
// groupSenderParticipant picks the form.
func (b *Bridge) reactionRequestTargetSender(chatJID watypes.JID, authorID string, outgoing bool) (sender watypes.JID, named bool) {
	if outgoing {
		return watypes.EmptyJID, true
	}
	if senderJID, ok := storedSenderJID(authorID); ok {
		return senderJID, true
	}
	if chatJID.Server == watypes.DefaultUserServer || chatJID.Server == watypes.HiddenUserServer {
		return chatJID, true
	}
	return watypes.EmptyJID, false
}

// storedSenderJID parses a v2 sender identity's canonical value, the stored
// sender a reaction or read receipt names a message by: a sender's JID such as
// "<digits>@lid", the form live ingest stores for a sender whose LID had no
// known phone number, or an E.164 number ("+<digits>"), the form it stores for
// a phone-number JID. A bot's JID is kept as stored, the form its message
// arrived with. Anything else names no one, including a chat's JID: the
// history decoder stores the group itself as the sender of a group message
// that names no participant.
func storedSenderJID(authorID string) (watypes.JID, bool) {
	authorID = strings.TrimSpace(authorID)
	if strings.Contains(authorID, "@") {
		jid, err := watypes.ParseJID(authorID)
		if err != nil || strings.Count(authorID, "@") != 1 || jid.User == "" {
			return watypes.EmptyJID, false
		}
		switch jid.Server {
		case watypes.DefaultUserServer, watypes.HiddenUserServer, watypes.HostedServer, watypes.HostedLIDServer, watypes.BotServer:
			return jid.ToNonAD(), true
		default:
			return watypes.EmptyJID, false
		}
	}
	number := strings.TrimPrefix(authorID, "+")
	if number == "" {
		return watypes.EmptyJID, false
	}
	for _, r := range number {
		if r < '0' || r > '9' {
			return watypes.EmptyJID, false
		}
	}
	return watypes.NewJID(number, watypes.DefaultUserServer), true
}

// groupSenderParticipant returns the sender a reaction's key or a read
// receipt's participant names a group message by: the form of the sender the
// message arrived with, which is the form whatsmeow puts in the keys it builds
// for a received message (getKeyFromInfo for a poll vote, the phone resend
// request), its MessageInfo.Sender, and in the delivery receipt it sends for
// one (buildBaseReceipt copies the message's participant attribute). That is
// the member's LID when the message was addressed by LID (parseMessageSource
// reads the participant attribute, and the phone number only into SenderAlt),
// and its phone number otherwise. whatsmeow's message-secret lookup accepts a
// key's sender in either form (getMsgSecret, decryptMsgSecret), so the other
// form may match too; this one is the form the message carries.
//
// Live ingest stores the phone number whenever whatsmeow knows the LID's
// number at capture (canonicalJID; whatsmeow records it from SenderAlt before
// it dispatches the message), and history sync whenever the sync's own number
// mappings name it (canonicalHistoryJID). So in a group that addresses members
// by LID a stored phone number is mapped back to the LID. The store does not
// record a message's own addressing, so the group's current addressing stands
// in for it, read from the cache SendMessage reads to choose the identity it
// sends with; a message from before the group moved to LID addressing is named
// by its LID too. A stored LID is kept: live ingest stores one only for a
// message addressed by LID, and history sync stores the form the phone's
// history names the sender by, so mapping it to a phone number (as
// canonicalJID would) names a form neither gave. When the addressing or the
// number's LID is unknown, the stored sender is used. The addressing is read
// before the LID is looked up: fetching a group whatsmeow has not cached also
// stores its members' LID mappings (getGroupInfo), so the fetch can supply the
// LID. A failed lookup is not an error here: a reaction's SendMessage reads
// the same cache and reports it, and a read receipt goes out naming the stored
// sender.
func (b *Bridge) groupSenderParticipant(cli *whatsmeow.Client, ctx context.Context, chatJID, sender watypes.JID) watypes.JID {
	if chatJID.Server != watypes.GroupServer || sender.Server != watypes.DefaultUserServer {
		return sender
	}
	mode, err := groupAddressingMode(cli, ctx, chatJID)
	if err != nil {
		b.logger.Debug().Err(err).Str("chat", chatJID.String()).Msg("Failed to read WhatsApp group addressing to name a message's sender")
		return sender
	}
	if mode != watypes.AddressingModeLID {
		return sender
	}
	if lid := b.lidForPhoneJID(cli, ctx, sender); !lid.IsEmpty() {
		return lid
	}
	return sender
}

// lidForPhoneJID returns the LID whatsmeow maps a phone-number JID to, or the
// empty JID. Like canonicalJID's reverse lookup, it falls back to the session
// store's LID map.
func (b *Bridge) lidForPhoneJID(cli *whatsmeow.Client, ctx context.Context, pn watypes.JID) watypes.JID {
	pn = pn.ToNonAD()
	if cli != nil && cli.Store != nil && cli.Store.LIDs != nil {
		if lid, err := cli.Store.LIDs.GetLIDForPN(ctx, pn); err == nil && !lid.IsEmpty() {
			return lid.ToNonAD()
		}
	}
	if lid := b.lookupLIDFromSessionStore(pn.User); lid.User != "" {
		return lid.ToNonAD()
	}
	return watypes.EmptyJID
}

// reactionTargetSenderJID names who sent the legacy message a reaction
// targets. The stored sender is a phone number or, for a LID whose number was
// not known, its JID (addressForJID); both parse as storedSenderJID reads a
// v2 sender, where a phone-number-only parse would turn "<digits>@lid" into
// "<digits>@lid@s.whatsapp.net".
func (b *Bridge) reactionTargetSenderJID(msg *db.Message, chatJID watypes.JID) watypes.JID {
	if msg == nil || msg.IsFromMe {
		return watypes.EmptyJID
	}
	if senderJID, ok := storedSenderJID(msg.SenderNumber); ok {
		return b.canonicalJID(senderJID)
	}
	if chatJID.Server == watypes.DefaultUserServer || chatJID.Server == watypes.HiddenUserServer {
		return b.canonicalJID(chatJID)
	}
	return watypes.EmptyJID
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
	for i, actor := range actors {
		if actor == actorID {
			return i
		}
	}
	return -1
}
