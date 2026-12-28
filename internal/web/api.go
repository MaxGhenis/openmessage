package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/freshness"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/readsource"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/story"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2wire"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

var getOrCreateGoogleConversationWeb = func(ctx context.Context, cli *client.Client, phone string) (*gmproto.GetOrCreateConversationResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return cli.GM.GetOrCreateConversation(ctx, &gmproto.GetOrCreateConversationRequest{
		Numbers: app.NewContactNumbers([]string{phone}),
	})
}

//go:embed static/*
var staticFS embed.FS

// maxUploadBytes bounds /api/send-media and /api/schedule-media request bodies.
// 128MB sits above every platform's attachment cap (Signal ~100MB, WhatsApp
// ~64MB, MMS ~1MB) while keeping a runaway POST from exhausting memory. It is a
// var (not a const) only so tests can shrink it; it is never mutated in
// production.
var maxUploadBytes int64 = messaging.DefaultMaxMediaBytes

// maxEditRequestBytes bounds an /api/edit JSON body cleanly below any
// reasonable text message limit while preventing unbounded memory allocation.
const maxEditRequestBytes = 1 << 20

// maxTranscriptRequestBytes bounds an /api/transcript body. JSON escaping can
// spend 6 bytes on one byte of text (Go's encoder writes "<" as \u003c), so
// the bound leaves room for that on a transcript and model at their limits,
// plus the message ID and the JSON around them. The handler checks the limits
// themselves against the decoded text.
const maxTranscriptRequestBytes = 6*(db.MaxTranscriptBytes+db.MaxTranscriptModelBytes) + 4096

// transcriptsUnavailableInV2Primary is /api/transcript's refusal on a
// v2-primary daemon. The v2 store keeps no transcripts (the legacy->v2
// migration counts and drops them). This route writes the legacy store, but
// the message reads that show transcripts (the conversation view and the MCP
// read tools) serve v2, so none would show it, and they hand out v2 message
// IDs.
const transcriptsUnavailableInV2Primary = "transcripts are not available while v2 is the serving store: " +
	"message reads come from the v2 store, which keeps no transcripts"

const sseWriteTimeout = 5 * time.Second

func normalizeSendIdempotencyKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", nil
	}
	if len(key) > 128 {
		return "", fmt.Errorf("idempotency_key is too long")
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '-', '.', ':':
			continue
		default:
			return "", fmt.Errorf("idempotency_key contains unsupported characters")
		}
	}
	return key, nil
}

// APIHandler creates the HTTP handler with JSON API routes and static file serving.
// The client may be nil (disconnected state).
// mcpHandler is an optional http.Handler for the MCP SSE endpoint (mounted at /mcp/).
// StartDeepBackfill can optionally launch a guarded background backfill triggered by POST /api/backfill.
// StatusChecker returns whether the backend is connected.
type StatusChecker func() bool

// UnpairFunc deletes the session and disconnects.
type UnpairFunc func() error

// APIOptions holds optional callbacks for the API handler.
type APIOptions struct {
	Auth                                *ControlAuth
	V2                                  *V2Options
	V2IngestCounters                    func() map[string]ingest.CounterSnapshot
	Reads                               readsource.ReadSource
	V2Primary                           bool
	Client                              func() *client.Client
	Events                              *EventBroker
	EventHeartbeat                      time.Duration
	IdentityName                        string
	IsConnected                         StatusChecker
	GoogleStatus                        func() any
	GooglePhoneProtocol                 func(*db.Conversation) string
	RecordGoogleSend                    func(success bool) // tracks Google send outcomes for stuck-session detection
	RecordGoogleSendError               func(error)        // tracks auth/dead-session send errors for needs_repair
	GooglePhoneResponding               func() bool
	MarkGoogleAuthExpired               func(error) bool
	ReconnectGoogle                     func() error
	Unpair                              UnpairFunc
	WhatsAppStatus                      func() any
	ConnectWhatsApp                     func() error
	PairWhatsAppPhone                   func(phone string) (string, error)
	UnpairWhatsApp                      func() error
	SignalStatus                        func() any
	ConnectSignal                       func() error
	ReplaySignalRecovery                func() error
	UnpairSignal                        func() error
	LeaveWhatsAppGroup                  func(conversationID string) error
	WhatsAppQRCode                      func() (any, error)
	SignalQRCode                        func() (any, error)
	WhatsAppAvatar                      func(conversationID string) ([]byte, string, error)
	FetchLinkPreview                    LinkPreviewFetcher
	FetchLinkPreviewImage               LinkPreviewImageFetcher
	SendWhatsAppText                    func(conversationID, body, replyToID string) (*db.Message, error)
	SendWhatsAppTextWithID              func(conversationID, body, replyToID, requestID string) (*db.Message, error)
	EditWhatsAppMessage                 func(conversationID, messageID, body string) (*db.Message, error)
	SendWhatsAppReaction                func(conversationID, messageID, emoji, action string) error
	SendSignalText                      func(conversationID, body, replyToID string) (*db.Message, error)
	EditSignalMessage                   func(conversationID, messageID, body string) (*db.Message, error)
	SendSignalMedia                     func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error)
	SendSignalReaction                  func(conversationID, messageID, emoji, action string) error
	SendWhatsAppMedia                   func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error)
	SendWhatsAppMediaContext            func(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error)
	SendWhatsAppMediaContextWithID      func(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID, requestID string) (*db.Message, error)
	WhatsAppGIFTranscoderReady          func() bool
	WhatsAppAnimatedWebPTranscoderReady func() bool
	DownloadWhatsAppMedia               func(msg *db.Message) ([]byte, string, error)
	DownloadSignalMedia                 func(msg *db.Message) ([]byte, string, error)
	StartDeepBackfill                   func() bool
	// StartWindowBackfill re-fetches every Google message from the given time
	// onward (POST /api/backfill with {"since": ...}); false means busy.
	StartWindowBackfill func(since time.Time) bool
	BackfillStatus      func() any         // returns a JSON-serializable backfill progress snapshot
	BackfillPhone       func(string) error // targeted backfill for a single phone number
	SyncGoogleContacts  func() (int, error)

	// Activity reports when each platform's transport last delivered anything.
	// /api/status uses it to flag a platform whose silence outlasts its own
	// baseline (freshness.<platform>.silence). Nil skips the silence check.
	Activity freshness.ActivitySource

	// GoogleSMSPath judges whether carrier SMS has stopped reaching the phone
	// while RCS still flows (freshness.google.sms_path). Nil skips the check.
	GoogleSMSPath *freshness.SMSPathMonitor

	DataDir                 string
	ReadReceiptSettings     *ReadReceiptSettingsStore
	ReadReceiptTracker      *ReadReceiptTracker
	GoogleReadReceipts      *GoogleReadReceipts
	GooglePhone             GoogleReadPhone
	SendWhatsAppReadReceipt func(ctx context.Context, client any, conversationID string, messageIDs []string, senderID string, readAt time.Time) error
	SendSignalReadReceipt   func(ctx context.Context, client any, conversationID string, targets []signallive.ReadReceiptTarget) error
	SignalContacts          func() map[string]string
}

func (o APIOptions) whatsAppMediaReady() (gifReady, animatedWebPReady func() bool) {
	gifReady = o.WhatsAppGIFTranscoderReady
	if gifReady == nil {
		gifReady = whatsapplive.HasGIFTranscoder
	}
	animatedWebPReady = o.WhatsAppAnimatedWebPTranscoderReady
	if animatedWebPReady == nil {
		if o.WhatsAppGIFTranscoderReady != nil {
			animatedWebPReady = o.WhatsAppGIFTranscoderReady
		} else {
			animatedWebPReady = whatsapplive.HasAnimatedWebPTranscoder
		}
	}
	return gifReady, animatedWebPReady
}

func (o APIOptions) whatsAppMediaTranscoderReady(data []byte) bool {
	gifReady, animatedWebPReady := o.whatsAppMediaReady()
	if whatsapplive.IsAnimatedWebP(data) {
		if o.WhatsAppAnimatedWebPTranscoderReady == nil && o.WhatsAppGIFTranscoderReady == nil {
			return true
		}
		return animatedWebPReady()
	}
	if o.WhatsAppGIFTranscoderReady == nil {
		return true
	}
	return gifReady()
}

type SearchResult struct {
	ConversationID   string `json:"ConversationID"`
	Name             string `json:"Name"`
	IsGroup          bool   `json:"IsGroup"`
	Participants     string `json:"Participants,omitempty"`
	LastMessageTS    int64  `json:"LastMessageTS"`
	UnreadCount      int    `json:"UnreadCount"`
	SourcePlatform   string `json:"source_platform,omitempty"`
	DisplayProtocol  string `json:"display_protocol,omitempty"`
	IsFavorite       bool   `json:"is_favorite,omitempty"`
	NotificationMode string `json:"notification_mode,omitempty"`
	Tab              string `json:"tab,omitempty"`
	UnifiedID        string `json:"unified_id,omitempty"`
	UnifiedName      string `json:"unified_name,omitempty"`
	Preview          string `json:"preview,omitempty"`
	Recipients       string `json:"recipients,omitempty"`
}

// APIHandler creates a handler with minimal options (used by tests).
func APIHandler(store *db.Store, cli *client.Client, logger zerolog.Logger, mcpHandler http.Handler, onDeepBackfill ...func()) http.Handler {
	var cb func() bool
	if len(onDeepBackfill) > 0 {
		cb = func() bool {
			onDeepBackfill[0]()
			return true
		}
	}
	return APIHandlerWithOptions(store, cli, logger, mcpHandler, APIOptions{
		StartDeepBackfill: cb,
	})
}

// replyTargetIDs lists the IDs a reply's target can be stored under, in the
// order in which the platform's bridge looks them up.
func replyTargetIDs(conversationID, id string) []string {
	id = strings.TrimSpace(id)
	switch {
	case id == "":
		return nil
	case strings.HasPrefix(conversationID, "whatsapp:"):
		return []string{"whatsapp:" + strings.TrimPrefix(id, "whatsapp:"), id}
	case strings.HasPrefix(conversationID, "signal:"), strings.HasPrefix(conversationID, "signal-group:"):
		return []string{id, "signal:" + id}
	}
	return []string{id}
}

func APIHandlerWithOptions(store *db.Store, cli *client.Client, logger zerolog.Logger, mcpHandler http.Handler, opts APIOptions) http.Handler {
	mux := http.NewServeMux()
	reads := opts.Reads
	if reads == nil {
		reads = store
	}
	var state conversationState = store
	if opts.V2Primary {
		state = v2ConversationState{v2: opts.V2, reads: reads, tabs: store}
	}
	v1 := registerV1Routes(mux, store, logger, opts.V2, opts.V2Primary)
	peerLookup := newReadReceiptPeerLookup(opts.V2, opts.V2Primary, opts.DataDir, opts.SignalContacts, logger)
	receiptDispatcher := newReadReceiptDispatcher(store, opts, peerLookup, logger)
	diagnosticsStartedAt := time.Now()
	getClient := func() *client.Client {
		if opts.Client != nil {
			return opts.Client()
		}
		return cli
	}
	// Reject local-only targets before claiming a send key, scheduling or uploading.
	validTarget := func(w http.ResponseWriter, id string) bool {
		if err := db.ValidateGoogleMessageTarget(id); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return false
		}
		return true
	}
	// Reject a reply to a message of another conversation at the same point.
	validReply := func(w http.ResponseWriter, conversationID, id string) bool {
		if !validTarget(w, id) {
			return false
		}
		switch err := store.CheckReplyTarget(conversationID, replyTargetIDs(conversationID, id)...); {
		case errors.Is(err, db.ErrReplyTargetElsewhere):
			httpError(w, err.Error(), http.StatusBadRequest)
			return false
		case err != nil:
			httpError(w, err.Error(), http.StatusInternalServerError)
			return false
		}
		return true
	}
	currentConnected := func() bool {
		connected := getClient() != nil
		if opts.IsConnected != nil {
			connected = opts.IsConnected()
		}
		return connected
	}
	publishConversations := func() {
		if opts.Events != nil {
			opts.Events.PublishConversations()
		}
	}
	publishDrafts := func(conversationID string) {
		if opts.Events != nil {
			opts.Events.PublishDrafts(conversationID)
		}
	}
	publishMessages := func(conversationID string) {
		if opts.Events != nil {
			opts.Events.PublishMessages(conversationID)
		}
	}
	publishStatus := func(connected bool) {
		if opts.Events != nil {
			opts.Events.PublishStatus(connected)
		}
	}
	var settingsMu sync.Mutex
	projectReadReceiptSnapshot := func() (ReadReceiptSettingsSnapshot, error) {
		if opts.ReadReceiptSettings == nil {
			return ReadReceiptSettingsSnapshot{}, nil
		}
		snap := opts.ReadReceiptSettings.Snapshot()
		raw := opts.ReadReceiptSettings.Overrides()
		if len(raw) == 0 {
			return snap, nil
		}
		projected := make(map[string]string, len(raw))
		resolver := peerLookup.newResolver()
		if opts.V2Primary && opts.V2 != nil && opts.V2.V2Store != nil {
			accounts, err := opts.V2.V2Store.ListAccounts()
			if err != nil {
				return ReadReceiptSettingsSnapshot{}, err
			}
			for key, mode := range raw {
				for _, acct := range accounts {
					if platformForV2BridgeKey(acct.BridgeKey) != key.Platform {
						continue
					}
					remoteIDs, expandErr := resolver.expand(key.Platform, acct.AccountID, key.RemoteConversationID)
					if expandErr != nil {
						remoteIDs = []string{key.RemoteConversationID}
					}
					for _, remoteID := range remoteIDs {
						conv, err := opts.V2.V2Store.GetConversationByRemote(acct.AccountID, remoteID)
						if err != nil {
							if errors.Is(err, sqlite.ErrNotFound) {
								continue
							}
							return ReadReceiptSettingsSnapshot{}, err
						}
						if conv.ConversationID != "" {
							projected[conv.ConversationID] = mergeReadReceiptMode(projected[conv.ConversationID], mode)
						}
					}
				}
			}
		} else {
			for key, mode := range raw {
				remoteIDs, expandErr := resolver.expand(key.Platform, "", key.RemoteConversationID)
				if expandErr != nil {
					remoteIDs = []string{key.RemoteConversationID}
				}
				for _, remoteID := range remoteIDs {
					projected[remoteID] = mergeReadReceiptMode(projected[remoteID], mode)
				}
			}
		}
		if len(projected) > 0 {
			snap.Overrides = projected
		}
		return snap, nil
	}
	publishSettings := func(snap ReadReceiptSettingsSnapshot) {
		if opts.Events != nil {
			opts.Events.PublishSettings(snap)
		}
	}
	recordGoogleSend := func(success bool) {
		if opts.RecordGoogleSend != nil {
			opts.RecordGoogleSend(success)
		}
	}
	recordGoogleSendError := func(err error) {
		if opts.RecordGoogleSendError != nil {
			opts.RecordGoogleSendError(err)
		}
	}
	googlePhoneResponding := func() bool {
		if opts.GooglePhoneResponding == nil {
			return true
		}
		return opts.GooglePhoneResponding()
	}
	markGoogleAuthExpired := func(err error) bool {
		if opts.MarkGoogleAuthExpired == nil {
			return false
		}
		marked := opts.MarkGoogleAuthExpired(err)
		if marked {
			publishStatus(currentConnected())
		}
		return marked
	}
	// Per-platform data-freshness, used to catch "zombie" bridges that report
	// connected=true while no longer actually syncing (the connection flag
	// lies; the data doesn't). /api/status is polled every few seconds, so
	// cache it — staleness is a multi-day signal, so a 30s cache is plenty
	// fresh. On v2 the read is a few index seeks (platformLatest); the legacy
	// store's PlatformStats still aggregates its whole messages table.
	var (
		freshnessMu       sync.Mutex
		freshnessComputed time.Time
		freshnessValue    map[string]any
		silenceBaselines  = silenceBaselineCache{}
	)
	// googleReachable reports whether the daemon can reach the phone right
	// now: connected to Google, and the phone answering.
	googleReachable := func() bool {
		if !googlePhoneResponding() {
			return false
		}
		if opts.GoogleStatus != nil {
			if status, ok := opts.GoogleStatus().(app.GoogleStatusSnapshot); ok {
				return status.Connected
			}
		}
		return true
	}
	computeFreshness := func() map[string]any {
		freshnessMu.Lock()
		defer freshnessMu.Unlock()
		if freshnessValue != nil && time.Since(freshnessComputed) < 30*time.Second {
			return freshnessValue
		}
		stats, err := platformLatest(reads)
		if err != nil {
			// Keep the last good value on error, except the SMS path: it
			// reads the inbox, not these stats, and a cached stall must not
			// outlive the phone becoming unreachable or its history going
			// stale.
			return withFreshGoogleSMSPath(freshnessValue, opts.GoogleSMSPath, time.Now(), googleReachable)
		}
		var newest int64
		for _, st := range stats {
			if st.LatestMS > newest {
				newest = st.LatestMS
			}
		}
		// Map storage platform → status-block key (Google Messages stores SMS/RCS).
		keyFor := map[string]string{"sms": "google", "rcs": "google", "whatsapp": "whatsapp", "signal": "signal"}
		out := map[string]any{"newest_ms": newest}
		for _, st := range stats {
			key := keyFor[st.Platform]
			if key == "" {
				continue
			}
			behind := daysBehind(st.LatestMS, newest)
			stale := st.LatestMS > 0 && behind >= staleDaysThreshold
			entry := map[string]any{
				"latest_ms":          st.LatestMS,
				"latest_received_ms": st.LatestRecvMS,
				"behind_days":        behind,
				"stale":              stale,
				"stale_reason":       staleReason(stale, false),
			}
			// sms + rcs both map to "google"; keep the freshest.
			if existing, ok := out[key].(map[string]any); ok {
				if st.LatestMS > existing["latest_ms"].(int64) {
					out[key] = entry
				}
			} else {
				out[key] = entry
			}
		}
		// Freshness above reads only the ACTIVE read source. Running v2-primary
		// with the legacy store still open, that hides a stalled projection: the
		// legacy path can keep ingesting for days while v2 (what readers see)
		// receives nothing, and every per-platform row still looks fresh. Publish
		// the per-platform gap so the divergence is observable (#155).
		addProjectionLag(out, keyFor, store, reads, opts.V2Primary)
		// The relative rule above cannot see a stall on the platform that
		// carries the most traffic: it is the newest platform, so it is never
		// "behind". Judge each platform's silence against its own baseline too
		// (2026-10-06: Google ingest silent 38h with stale=false throughout).
		addSilence(out, opts.Activity, silenceBaselines, freshnessValue, time.Now(), time.Local)
		// A phone can lose carrier SMS while RCS keeps arriving over data
		// (2026-10-03 to 10-07: 95 hours). Google stays the newest platform the
		// whole time, so judge its SMS path on its own.
		addGoogleSMSPath(out, opts.GoogleSMSPath, time.Now(), googleReachable)
		freshnessValue = out
		freshnessComputed = time.Now()
		return out
	}

	statusPayload := func(connected bool) map[string]any {
		v2IngestPerAccount := map[string]ingest.CounterSnapshot{}
		if opts.V2IngestCounters != nil {
			if snapshots := opts.V2IngestCounters(); snapshots != nil {
				v2IngestPerAccount = snapshots
			}
		}
		payload := map[string]any{
			"connected":  connected,
			"v2_send":    opts.V2 != nil,
			"v2_primary": opts.V2Primary,
			"v2_ingest": map[string]any{
				"enabled":     opts.V2IngestCounters != nil,
				"per_account": v2IngestPerAccount,
			},
		}
		if opts.V2 != nil && opts.V2.Service != nil {
			// The dispatch loop's in-flight and abandoned transport calls: a
			// send that never returns froze all sending for hours on
			// 2026-10-20 while every other field here looked healthy.
			payload["v2_dispatch"] = opts.V2.Service.DispatchHealth()
		}
		if strings.TrimSpace(opts.IdentityName) != "" {
			payload["identity_name"] = strings.TrimSpace(opts.IdentityName)
		}
		if opts.GoogleStatus != nil {
			payload["google"] = opts.GoogleStatus()
		}
		if opts.WhatsAppStatus != nil {
			payload["whatsapp"] = opts.WhatsAppStatus()
		}
		if opts.SignalStatus != nil {
			payload["signal"] = opts.SignalStatus()
		}
		if opts.BackfillStatus != nil {
			payload["backfill"] = opts.BackfillStatus()
		}
		if f := computeFreshness(); f != nil {
			payload["freshness"] = f
		}
		if snap, err := projectReadReceiptSnapshot(); err == nil {
			payload["read_receipts"] = snap
		}
		whatsAppGIFReady, whatsAppAnimatedWebPReady := opts.whatsAppMediaReady()
		hasWhatsAppMediaSender := opts.SendWhatsAppMedia != nil || opts.SendWhatsAppMediaContext != nil || opts.SendWhatsAppMediaContextWithID != nil
		canSendWhatsAppMedia := hasWhatsAppMediaSender || (opts.V2 != nil && opts.V2Primary)
		v2SupportsEdit := func(platform bridge.Platform) bool {
			if opts.V2 == nil || !opts.V2Primary || opts.V2.V2Store == nil || opts.V2.Registry == nil {
				return false
			}
			accounts, err := opts.V2.V2Store.ListAccounts()
			if err != nil {
				return false
			}
			for _, acct := range accounts {
				if !acct.Enabled || acct.Mode != sqlite.AccountModeLive {
					continue
				}
				snap, ok := opts.V2.Registry.Snapshot(acct.AccountID)
				if ok && snap.Platform == platform && opts.V2.Registry.Capabilities(acct.AccountID).EditMessage {
					return true
				}
			}
			return false
		}
		payload["capabilities"] = map[string]any{
			"google": map[string]bool{
				"status":       opts.GoogleStatus != nil,
				"reconnect":    opts.ReconnectGoogle != nil,
				"unpair":       opts.Unpair != nil,
				"edit_message": false,
			},
			"whatsapp": map[string]bool{
				"status":         opts.WhatsAppStatus != nil,
				"connect":        opts.ConnectWhatsApp != nil,
				"unpair":         opts.UnpairWhatsApp != nil,
				"qr":             opts.WhatsAppQRCode != nil,
				"avatar":         opts.WhatsAppAvatar != nil,
				"send_text":      opts.SendWhatsAppText != nil || opts.SendWhatsAppTextWithID != nil,
				"edit_message":   (!opts.V2Primary && opts.EditWhatsAppMessage != nil) || v2SupportsEdit(bridge.PlatformWhatsApp),
				"send_media":     hasWhatsAppMediaSender,
				"send_gif":       canSendWhatsAppMedia && whatsAppGIFReady(),
				"animated_webp":  canSendWhatsAppMedia && whatsAppAnimatedWebPReady(),
				"send_reaction":  opts.SendWhatsAppReaction != nil,
				"download_media": opts.DownloadWhatsAppMedia != nil,
				"leave_group":    opts.LeaveWhatsAppGroup != nil,
			},
			"signal": map[string]bool{
				"status":         opts.SignalStatus != nil,
				"connect":        opts.ConnectSignal != nil,
				"unpair":         opts.UnpairSignal != nil,
				"qr":             opts.SignalQRCode != nil,
				"send_text":      opts.SendSignalText != nil,
				"edit_message":   (!opts.V2Primary && opts.EditSignalMessage != nil) || v2SupportsEdit(bridge.PlatformSignal),
				"send_media":     opts.SendSignalMedia != nil,
				"send_reaction":  opts.SendSignalReaction != nil,
				"download_media": opts.DownloadSignalMedia != nil,
			},
			"backfill": map[string]bool{
				"status":   opts.BackfillStatus != nil,
				"deep":     opts.StartDeepBackfill != nil,
				"targeted": opts.BackfillPhone != nil,
			},
			"link_preview": map[string]bool{
				"fetch": opts.FetchLinkPreview != nil,
			},
			"events": map[string]bool{
				"sse":       opts.Events != nil,
				"heartbeat": opts.EventHeartbeat > 0,
			},
		}
		return payload
	}
	diagnosticsPayload := func() (map[string]any, error) {
		now := time.Now()
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)

		payload := statusPayload(currentConnected())
		if snap, ok := payload["read_receipts"].(ReadReceiptSettingsSnapshot); ok {
			// Diagnostics may be copied into public bug reports, so omit per-chat
			// override keys (which can contain chat IDs or phone numbers).
			payload["read_receipts"] = ReadReceiptSettingsSnapshot{
				GlobalDefault: snap.GlobalDefault,
			}
		}
		payload["schema_version"] = 1
		payload["generated_at"] = now.UnixMilli()
		payload["generated_at_iso"] = now.UTC().Format(time.RFC3339Nano)
		payload["backend"] = map[string]any{
			"go_version": runtime.Version(),
			"goos":       runtime.GOOS,
			"goarch":     runtime.GOARCH,
			"goroutines": runtime.NumGoroutine(),
			"uptime_ms":  time.Since(diagnosticsStartedAt).Milliseconds(),
		}
		payload["memory"] = map[string]any{
			"alloc_bytes":         mem.Alloc,
			"total_alloc_bytes":   mem.TotalAlloc,
			"sys_bytes":           mem.Sys,
			"heap_alloc_bytes":    mem.HeapAlloc,
			"heap_inuse_bytes":    mem.HeapInuse,
			"heap_idle_bytes":     mem.HeapIdle,
			"heap_released_bytes": mem.HeapReleased,
			"next_gc_bytes":       mem.NextGC,
			"last_gc_unix_ms":     int64(mem.LastGC / uint64(time.Millisecond)),
			"gc_count":            mem.NumGC,
		}

		platforms := []string{"sms", "whatsapp", "imessage", "gchat", "signal", "telegram"}
		convCounts := map[string]int{}
		msgCounts := map[string]int{}
		latestByPlatform := map[string]int64{}

		totalConversations, err := reads.ConversationCount("")
		if err == nil {
			payload["conversation_count"] = totalConversations
		}
		totalMessages, err := reads.MessageCount("")
		if err == nil {
			payload["message_count"] = totalMessages
		}
		for _, platform := range platforms {
			if count, err := reads.ConversationCount(platform); err == nil && count > 0 {
				convCounts[platform] = count
			}
			if count, err := reads.MessageCount(platform); err == nil && count > 0 {
				msgCounts[platform] = count
			}
			if latest, err := reads.LatestTimestamp(platform); err == nil && latest > 0 {
				latestByPlatform[platform] = latest
			}
		}
		payload["conversation_counts"] = convCounts
		payload["message_counts"] = msgCounts
		payload["latest_message_ts"] = latestByPlatform
		return redactDiagnostics(payload)
	}
	recordOutgoingMessageResolved := func(message *db.Message, wireTmpID, deleteDraftID string) (string, error) {
		resolvedID, err := store.RecordOutgoingMessageForWireTmpID(message, wireTmpID, deleteDraftID)
		if err != nil {
			logger.Error().
				Err(err).
				Str("conv_id", message.ConversationID).
				Str("msg_id", message.MessageID).
				Msg("Failed to persist outgoing message locally")
			return "", err
		}
		return resolvedID, nil
	}
	recordOutgoingMessage := func(message *db.Message, deleteDraftID string) error {
		_, err := recordOutgoingMessageResolved(message, "", deleteDraftID)
		return err
	}
	// The send keys this process has claimed. Only this handler claims them, and
	// serve holds the instance lock. So a send in progress that isn't here belongs
	// to a process that died, and its message may or may not have gone out. Each
	// has the interrupted_at of the send its last claim took over, or 0 for none.
	var claimedSendsMu sync.Mutex
	claimedSends := map[string]int64{}
	writeIdempotentSendResponse := func(w http.ResponseWriter, item *db.OutgoingSendKey, interrupted bool) {
		w.Header().Set("Content-Type", "application/json")
		payload := map[string]any{
			"deduplicated": true,
			"success":      true,
			"status":       "SUCCESS",
		}
		if item != nil {
			if item.MessageID != "" {
				payload["message_id"] = item.MessageID
			}
			switch {
			case item.DeliveryStatus == db.OutgoingSendDeliveryDelivered && item.Status != db.OutgoingSendStatusLocalStoreFailed:
				// Transport already confirmed delivery (even if the original HTTP
				// request timed out or was interrupted before completion).
			case item.DeliveryStatus == db.OutgoingSendDeliveryRetrying && item.Status != db.OutgoingSendStatusLocalStoreFailed:
				// Transport/phone is actively retrying or awaiting fallback; do not
				// surface as FAILED or allow reclaim even if the initial HTTP call
				// timed out.
				payload["success"] = false
				payload["status"] = "SENDING"
				payload["error"] = "message send already in progress for this idempotency key"
				w.WriteHeader(http.StatusConflict)
			case item.Status == db.OutgoingSendStatusSending:
				payload["success"] = false
				payload["status"] = "SENDING"
				payload["error"] = "message send already in progress for this idempotency key"
				if interrupted {
					if item.DeliveryStatus == db.OutgoingSendDeliveryFailed {
						payload["status"] = "FAILED"
						payload["interrupted_at"] = item.UpdatedAtMS
						payload["error"] = "The last try failed, but the message may already have been sent. Check the conversation before you send it again."
					} else {
						payload["status"] = "INTERRUPTED"
						payload["interrupted_at"] = item.UpdatedAtMS
						payload["error"] = "OpenMessage stopped while this was sending, so it may already have been sent. Check the conversation before you send it again."
					}
				}
				w.WriteHeader(http.StatusConflict)
			case item.Status == db.OutgoingSendStatusFailed || item.DeliveryStatus == db.OutgoingSendDeliveryFailed:
				payload["success"] = false
				payload["status"] = "FAILED"
				payload["interrupted_at"] = item.UpdatedAtMS
				payload["error"] = "The last try failed, but the message may already have been sent. Check the conversation before you send it again."
				w.WriteHeader(http.StatusConflict)
			case item.Status == db.OutgoingSendStatusLocalStoreFailed:
				payload["status"] = "SENT_LOCAL_STORE_FAILED"
				w.WriteHeader(http.StatusAccepted)
			}
		}
		writeJSON(w, payload)
	}
	// sendAgain is the interrupted_at of a send the person chose to repeat, or 0.
	claimIdempotentSend := func(w http.ResponseWriter, key, conversationID string, sendAgain int64) (bool, bool) {
		if key == "" {
			return true, true
		}
		claimedSendsMu.Lock()
		claimed, existing, err := store.ClaimOutgoingSendKey(key, conversationID)
		_, claimedHere := claimedSends[key]
		takenOverAt := int64(0)
		// A send this process is still working on can't be repeated, and a send
		// with confirmed transport delivery or active transport retry evidence
		// can never be reclaimed.
		canReclaim := existing != nil &&
			existing.DeliveryStatus != db.OutgoingSendDeliveryDelivered &&
			existing.DeliveryStatus != db.OutgoingSendDeliveryRetrying &&
			(existing.Status == db.OutgoingSendStatusFailed ||
				(existing.Status != db.OutgoingSendStatusSending && existing.DeliveryStatus == db.OutgoingSendDeliveryFailed) ||
				!claimedHere)
		if err == nil && !claimed && sendAgain > 0 && canReclaim {
			claimed, err = store.ReclaimOutgoingSendKey(key, sendAgain)
			takenOverAt = sendAgain
			if err == nil && !claimed {
				existing, err = store.GetOutgoingSendKey(key)
			}
		}
		if err == nil && claimed {
			claimedSends[key] = takenOverAt
		}
		claimedSendsMu.Unlock()
		if err != nil {
			httpError(w, "claim idempotency key: "+err.Error(), 500)
			return false, false
		}
		if !claimed {
			writeIdempotentSendResponse(w, existing, !claimedHere)
			return false, true
		}
		return true, true
	}
	completeIdempotentSendForWire := func(key, wireID, messageID, status string) {
		if key == "" {
			return
		}
		if err := store.CompleteOutgoingSendKeyForWire(key, wireID, messageID, status); err != nil {
			logger.Warn().Err(err).Str("idempotency_key", key).Msg("Failed to complete idempotent send")
		}
	}
	completeIdempotentSend := func(key, messageID, status string) {
		completeIdempotentSendForWire(key, "", messageID, status)
	}
	// takenOverAt returns the interrupted_at of the send that this claim took
	// over, or 0 for a new claim. Nobody else can claim key until it's released.
	takenOverAt := func(key string) int64 {
		claimedSendsMu.Lock()
		defer claimedSendsMu.Unlock()
		return claimedSends[key]
	}
	releaseIdempotentSend := func(key string) {
		if key == "" {
			return
		}
		if err := store.ReleaseOutgoingSendKey(key, takenOverAt(key)); err != nil {
			logger.Warn().Err(err).Str("idempotency_key", key).Msg("Failed to release idempotent send")
		}
	}
	releaseUnboundIdempotentSend := func(key string) {
		if key == "" {
			return
		}
		if err := store.ReleaseUnboundOutgoingSendKey(key, takenOverAt(key)); err != nil {
			logger.Warn().Err(err).Str("idempotency_key", key).Msg("Failed to release unbound idempotent send")
		}
	}
	// failIdempotentSendForWire records a WhatsApp or Signal send that failed.
	// If nothing went out, it gives the key back, so a retry sends the message. A
	// repeat gives it back to the send it took over, which may have gone out.
	// If it may have gone out, the key stays taken until the person asks to send
	// it again, and keeps any dispatched transport message ID on the claim.
	failIdempotentSendForWire := func(key, wireID string, nothingSent bool, messageID string) {
		if nothingSent {
			releaseIdempotentSend(key)
			return
		}
		completeIdempotentSendForWire(key, wireID, messageID, db.OutgoingSendStatusFailed)
	}
	failIdempotentSend := func(key string, nothingSent bool, messageID string) {
		failIdempotentSendForWire(key, "", nothingSent, messageID)
	}
	attachIdempotencyKeys := func(msgs []*db.Message) {
		if opts.V2Primary || store == nil || len(msgs) == 0 {
			return
		}
		if err := store.AttachMessageIdempotencyKeys(msgs); err != nil {
			logger.Warn().Err(err).Msg("Failed to attach message idempotency keys")
		}
	}
	var errWhatsAppPreDispatchBind = errors.New("whatsapp pre-dispatch wire_id bind failed")
	writeLocalStoreFailedSend := func(w http.ResponseWriter, messageID string, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]any{
			"message_id": messageID,
			"status":     "SENT_LOCAL_STORE_FAILED",
			"success":    true,
			"warning":    "message sent remotely but failed to update local store: " + err.Error(),
		})
	}
	isWhatsAppConversation := func(conversationID string) bool {
		if strings.HasPrefix(conversationID, "whatsapp:") {
			return true
		}
		conv, err := store.GetConversation(conversationID)
		return err == nil && conv != nil && conv.SourcePlatform == "whatsapp"
	}
	isSignalConversation := func(conversationID string) bool {
		if strings.HasPrefix(conversationID, "signal:") || strings.HasPrefix(conversationID, "signal-group:") {
			return true
		}
		conv, err := store.GetConversation(conversationID)
		return err == nil && conv != nil && conv.SourcePlatform == "signal"
	}
	var (
		errWhatsAppTextUnavailable  = errors.New("WhatsApp sending is not available")
		errWhatsAppMediaUnavailable = errors.New("WhatsApp media sending is not available")
		errWhatsAppLocalStore       = errors.New("whatsapp local store update failed")
		errSignalTextUnavailable    = errors.New("Signal sending is not available")
		errSignalMediaUnavailable   = errors.New("Signal media sending is not available")
		errSignalLocalStore         = errors.New("signal local store update failed")
	)
	sendWhatsAppText := func(conversationID, body, replyToID, deleteDraftID, idempotencyKey string) (*db.Message, string, error) {
		var (
			msg    *db.Message
			wireID string
			err    error
		)
		switch {
		case opts.SendWhatsAppTextWithID != nil:
			var reqID string
			if idempotencyKey != "" {
				reqID, err = whatsapplive.NewWebMessageID()
				if err != nil {
					return nil, "", fmt.Errorf("%w: %v", errWhatsAppPreDispatchBind, err)
				}
				wireID = "whatsapp:" + reqID
				if err := store.BindOutgoingSendKeyWireID(idempotencyKey, wireID); err != nil {
					return nil, "", fmt.Errorf("%w: %v", errWhatsAppPreDispatchBind, err)
				}
			}
			msg, err = opts.SendWhatsAppTextWithID(conversationID, body, replyToID, reqID)
		case opts.SendWhatsAppText != nil:
			msg, err = opts.SendWhatsAppText(conversationID, body, replyToID)
		default:
			return nil, "", errWhatsAppTextUnavailable
		}
		if err != nil {
			return nil, wireID, err
		}
		if err := recordOutgoingMessage(msg, deleteDraftID); err != nil {
			return msg, wireID, fmt.Errorf("%w: %v", errWhatsAppLocalStore, err)
		}
		return msg, wireID, nil
	}
	sendWhatsAppMedia := func(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID, idempotencyKey string) (*db.Message, string, error) {
		var (
			msg    *db.Message
			wireID string
			err    error
		)
		switch {
		case opts.SendWhatsAppMediaContextWithID != nil:
			var reqID string
			if idempotencyKey != "" {
				reqID, err = whatsapplive.NewWebMessageID()
				if err != nil {
					return nil, "", fmt.Errorf("%w: %v", errWhatsAppPreDispatchBind, err)
				}
				wireID = "whatsapp:" + reqID
				if err := store.BindOutgoingSendKeyWireID(idempotencyKey, wireID); err != nil {
					return nil, "", fmt.Errorf("%w: %v", errWhatsAppPreDispatchBind, err)
				}
			}
			msg, err = opts.SendWhatsAppMediaContextWithID(ctx, conversationID, data, filename, mime, caption, replyToID, reqID)
		case opts.SendWhatsAppMediaContext != nil:
			msg, err = opts.SendWhatsAppMediaContext(ctx, conversationID, data, filename, mime, caption, replyToID)
		case opts.SendWhatsAppMedia != nil:
			msg, err = opts.SendWhatsAppMedia(conversationID, data, filename, mime, caption, replyToID)
		default:
			return nil, "", errWhatsAppMediaUnavailable
		}
		if err != nil {
			return nil, wireID, err
		}
		if err := recordOutgoingMessage(msg, ""); err != nil {
			return msg, wireID, fmt.Errorf("%w: %v", errWhatsAppLocalStore, err)
		}
		return msg, wireID, nil
	}
	sendSignalText := func(conversationID, body, replyToID, deleteDraftID string) (*db.Message, error) {
		if opts.SendSignalText == nil {
			return nil, errSignalTextUnavailable
		}
		msg, err := opts.SendSignalText(conversationID, body, replyToID)
		if err != nil {
			return nil, err
		}
		if err := recordOutgoingMessage(msg, deleteDraftID); err != nil {
			return msg, fmt.Errorf("%w: %v", errSignalLocalStore, err)
		}
		return msg, nil
	}
	sendSignalMedia := func(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
		if opts.SendSignalMedia == nil {
			return nil, errSignalMediaUnavailable
		}
		msg, err := opts.SendSignalMedia(conversationID, data, filename, mime, caption, replyToID)
		if err != nil {
			return nil, err
		}
		if err := recordOutgoingMessage(msg, ""); err != nil {
			return msg, fmt.Errorf("%w: %v", errSignalLocalStore, err)
		}
		return msg, nil
	}
	linkPreviewService := NewLinkPreviewService(logger)
	fetchLinkPreview := opts.FetchLinkPreview
	if fetchLinkPreview == nil {
		fetchLinkPreview = linkPreviewService.Fetch
	}
	fetchLinkPreviewImage := opts.FetchLinkPreviewImage
	if fetchLinkPreviewImage == nil {
		fetchLinkPreviewImage = linkPreviewService.FetchImage
	}
	sendMediaBytes := func(ctx context.Context, w http.ResponseWriter, convID string, data []byte, filename, mimeType, caption, replyToID, idempotencyKey string, sendAgain int64) {
		if !validReply(w, convID, replyToID) {
			return
		}
		proceed, handled := claimIdempotentSend(w, idempotencyKey, convID, sendAgain)
		if !handled || !proceed {
			return
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			releaseIdempotentSend(idempotencyKey)
			httpError(w, "request canceled", http.StatusRequestTimeout)
			return
		}
		if isSignalConversation(convID) {
			msg, err := sendSignalMedia(convID, data, filename, mimeType, caption, replyToID)
			switch {
			case errors.Is(err, errSignalMediaUnavailable):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), 501)
				return
			case errors.Is(err, errSignalLocalStore):
				messageID := ""
				if msg != nil {
					messageID = msg.MessageID
				}
				completeIdempotentSend(idempotencyKey, messageID, db.OutgoingSendStatusLocalStoreFailed)
				writeLocalStoreFailedSend(w, messageID, err)
				return
			case err != nil:
				failIdempotentSend(idempotencyKey, signalSendNeverLeft(err), "")
				httpError(w, err.Error(), 502)
				return
			}
			completeIdempotentSend(idempotencyKey, msg.MessageID, db.OutgoingSendStatusSent)
			publishMessages(convID)
			publishConversations()
			writeJSON(w, map[string]any{
				"message_id": msg.MessageID,
				"status":     "SUCCESS",
				"success":    true,
			})
			return
		}
		if isWhatsAppConversation(convID) {
			msg, wireID, err := sendWhatsAppMedia(ctx, convID, data, filename, mimeType, caption, replyToID, idempotencyKey)
			switch {
			case errors.Is(err, errWhatsAppPreDispatchBind):
				releaseUnboundIdempotentSend(idempotencyKey)
				httpError(w, "failed to prepare WhatsApp send: "+err.Error(), 500)
				return
			case errors.Is(err, errWhatsAppMediaUnavailable):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), 501)
				return
			case errors.Is(err, whatsapplive.ErrMediaTranscoderUnavailable):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), 501)
				return
			case errors.Is(err, whatsapplive.ErrMediaTranscodeTransient):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), http.StatusServiceUnavailable)
				return
			case errors.Is(err, whatsapplive.ErrMediaCanceledPreDispatch):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), http.StatusRequestTimeout)
				return
			case errors.Is(err, whatsapplive.ErrMediaUnsupported):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), http.StatusUnprocessableEntity)
				return
			case errors.Is(err, errWhatsAppLocalStore):
				messageID := wireID
				if msg != nil && msg.MessageID != "" {
					messageID = msg.MessageID
				}
				completeIdempotentSendForWire(idempotencyKey, wireID, messageID, db.OutgoingSendStatusLocalStoreFailed)
				writeLocalStoreFailedSend(w, messageID, err)
				return
			case err != nil:
				dispatchedID := whatsapplive.DispatchedMessageID(err)
				if dispatchedID == "" {
					dispatchedID = wireID
				}
				failIdempotentSendForWire(idempotencyKey, wireID, nothingWentOut(err), dispatchedID)
				httpError(w, err.Error(), 502)
				return
			}
			completeIdempotentSendForWire(idempotencyKey, wireID, msg.MessageID, db.OutgoingSendStatusSent)
			publishMessages(convID)
			publishConversations()
			writeJSON(w, map[string]any{
				"message_id": msg.MessageID,
				"status":     "SUCCESS",
				"success":    true,
			})
			return
		}
		cli := getClient()
		if cli == nil {
			releaseIdempotentSend(idempotencyKey)
			httpError(w, app.ErrNotConnected, 503)
			return
		}

		media, err := cli.GM.UploadMedia(ctx, data, filename, mimeType)
		if err != nil {
			if !markGoogleAuthExpired(err) {
				recordGoogleSendError(err)
			}
			releaseIdempotentSend(idempotencyKey)
			httpError(w, googleAPIErrorMessage("upload media", err), 502)
			return
		}

		conv, err := cli.GM.GetConversation(ctx, convID)
		if err != nil {
			if !markGoogleAuthExpired(err) {
				recordGoogleSendError(err)
			}
			releaseIdempotentSend(idempotencyKey)
			httpError(w, googleAPIErrorMessage("get conversation", err), 502)
			return
		}

		myParticipantID, simPayload := app.ExtractSIMAndParticipant(conv)

		logger.Info().
			Str("conv_id", convID).
			Str("mime", mimeType).
			Str("filename", filename).
			Int("size", len(data)).
			Msg("Sending media message")

		if err := ctx.Err(); err != nil {
			releaseIdempotentSend(idempotencyKey)
			httpError(w, "request canceled before send", 499)
			return
		}
		// Finish a committed send under a bounded detached context so a client
		// disconnect after Google's relay accepts the POST does not abort
		// recording the outgoing message or finalizing the idempotency claim.
		dispatch, resp, err := app.DispatchGoogleForSendKey(store, logger, convID, idempotencyKey, idempotencyKey, func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
			payload := app.BuildSendMediaPayloadWithTmpID(convID, media, myParticipantID, simPayload, wireTmpID)
			sendCtx, cancelSend := context.WithTimeout(context.WithoutCancel(ctx), client.WholeCallTimeout)
			defer cancelSend()
			return cli.GM.SendMessage(sendCtx, payload)
		})
		if err != nil {
			if app.IsGooglePreDispatchError(err) {
				releaseUnboundIdempotentSend(idempotencyKey)
				httpError(w, "failed to prepare message send: "+err.Error(), 500)
				return
			}
			authExpired := markGoogleAuthExpired(err)
			if !authExpired {
				recordGoogleSendError(err)
			}
			// The send POST was already attempted. Only an auth rejection proves the
			// message was NOT dispatched, so release the claim to let a retry (after
			// re-pair) send it. Any other error (network/timeout) is ambiguous: the
			// message may have reached Google, so keep the claim and let a retry hit
			// the dedup (409) instead of delivering a duplicate text.
			if authExpired {
				releaseIdempotentSend(idempotencyKey)
			} else {
				completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, dispatch.LocalMessageID, db.OutgoingSendStatusFailed)
			}
			httpError(w, googleAPIErrorMessage("send message", err), 502)
			return
		}
		success := resp.GetStatus() == gmproto.SendMessageResponse_SUCCESS
		if !success {
			now := time.Now().UnixMilli()
			_ = recordOutgoingMessage(&db.Message{
				MessageID:      dispatch.LocalMessageID,
				ConversationID: convID,
				Body:           "",
				IsFromMe:       true,
				TimestampMS:    now,
				Status:         "OUTGOING_FAILED:" + resp.GetStatus().String(),
				MediaID:        media.MediaID,
				MimeType:       media.MimeType,
				DecryptionKey:  hex.EncodeToString(media.DecryptionKey),
			}, "")
			publishMessages(convID)
			publishConversations()
			if googlePhoneResponding() {
				recordGoogleSend(false)
			}
			completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, dispatch.LocalMessageID, db.OutgoingSendStatusFailed)
			httpError(w, googleSendRejectedMessage(resp.GetStatus().String(), googlePhoneResponding()), 502)
			return
		}
		recordGoogleSend(true)
		now := time.Now().UnixMilli()
		resolvedMsgID, err := recordOutgoingMessageResolved(&db.Message{
			MessageID:      dispatch.LocalMessageID,
			ConversationID: convID,
			Body:           "",
			IsFromMe:       true,
			TimestampMS:    now,
			Status:         "OUTGOING_SENDING",
			MediaID:        media.MediaID,
			MimeType:       media.MimeType,
			DecryptionKey:  hex.EncodeToString(media.DecryptionKey),
		}, dispatch.WireTmpID, "")
		if err != nil {
			completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, dispatch.LocalMessageID, db.OutgoingSendStatusLocalStoreFailed)
			writeLocalStoreFailedSend(w, dispatch.LocalMessageID, err)
			return
		}
		completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, resolvedMsgID, db.OutgoingSendStatusSent)
		publishMessages(convID)
		publishConversations()
		writeJSON(w, map[string]any{
			// Can be our temporary ID, which the phone's own replaces: an echo
			// that doesn't name our send is only probably its copy.
			"message_id": resolvedMsgID,
			"status":     resp.GetStatus().String(),
			"success":    success,
		})
	}

	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		if opts.Events == nil {
			httpError(w, "event stream not available", 404)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			httpError(w, "streaming not supported", 500)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		subID, ch, ok := opts.Events.TrySubscribe()
		if !ok {
			httpError(w, "too many event stream subscribers", http.StatusServiceUnavailable)
			return
		}
		defer opts.Events.Unsubscribe(subID)

		connected := currentConnected()
		if err := writeSSEEvent(w, StreamEvent{
			Type:      EventTypeStatus,
			Connected: &connected,
		}); err != nil {
			return
		}
		flusher.Flush()

		heartbeat := opts.EventHeartbeat
		if heartbeat <= 0 {
			heartbeat = 25 * time.Second
		}
		keepalive := time.NewTicker(heartbeat)
		defer keepalive.Stop()

		for {
			select {
			case evt := <-ch:
				if err := writeSSEEvent(w, evt); err != nil {
					return
				}
				flusher.Flush()
			case <-keepalive.C:
				if err := writeSSEEvent(w, StreamEvent{
					Type:      EventTypeHeartbeat,
					Timestamp: time.Now().UnixMilli(),
				}); err != nil {
					return
				}
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})

	mux.HandleFunc("/api/conversations", func(w http.ResponseWriter, r *http.Request) {
		limit := queryIntClamped(r, "limit", 50, 500)
		convos, err := reads.ListConversations(limit)
		if err != nil {
			httpError(w, "list conversations: "+err.Error(), 500)
			return
		}
		if convos == nil {
			convos = []*db.Conversation{}
		}
		if !opts.V2Primary {
			enrichUnifiedConversationIdentities(store, convos)
		}
		if err := enrichConversationPreviews(reads, convos); err != nil {
			httpError(w, "conversation previews: "+err.Error(), 500)
			return
		}
		for _, conv := range convos {
			opts.setPhoneProtocol(conv)
		}
		writeJSON(w, convos)
	})

	mux.HandleFunc("/api/conversations/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/conversations/")
		parts := strings.Split(path, "/")
		if len(parts) < 2 {
			// The chat itself, for a page whose list doesn't reach back to it.
			conv, err := reads.GetConversation(path)
			if errors.Is(err, sql.ErrNoRows) {
				httpError(w, "not found", 404)
				return
			}
			if err != nil {
				httpError(w, "get conversation: "+err.Error(), 500)
				return
			}
			opts.setPhoneProtocol(conv)
			writeJSON(w, conv)
			return
		}
		action := parts[len(parts)-1]
		convID := strings.Join(parts[:len(parts)-1], "/")
		if action == "notification-mode" {
			if r.Method != http.MethodPost && r.Method != http.MethodPatch {
				httpError(w, "method not allowed", 405)
				return
			}
			var req struct {
				NotificationMode string `json:"notification_mode"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			if err := state.SetConversationNotificationMode(convID, req.NotificationMode); err != nil {
				conversationStateError(w, "set notification mode", err, 400)
				return
			}
			convo, err := reads.GetConversation(convID)
			if err != nil {
				httpError(w, "get conversation: "+err.Error(), 500)
				return
			}
			publishConversations()
			writeJSON(w, convo)
			return
		}
		if action == "favorite" {
			if r.Method != http.MethodPost && r.Method != http.MethodPatch {
				httpError(w, "method not allowed", 405)
				return
			}
			var req struct {
				Favorite *bool `json:"favorite"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			if req.Favorite == nil {
				httpError(w, "favorite is required", 400)
				return
			}
			if err := state.SetConversationFavorite(convID, *req.Favorite); err != nil {
				conversationStateError(w, "set favorite", err, 500)
				return
			}
			convo, err := reads.GetConversation(convID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					httpError(w, "conversation not found", 404)
					return
				}
				httpError(w, "get conversation: "+err.Error(), 500)
				return
			}
			publishConversations()
			writeJSON(w, convo)
			return
		}
		if action == "tab" {
			if r.Method != http.MethodPost && r.Method != http.MethodPatch {
				httpError(w, "method not allowed", 405)
				return
			}
			var req struct {
				Tab string `json:"tab"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			if err := state.SetConversationTab(convID, req.Tab); err != nil {
				conversationStateError(w, "set tab", err, 400)
				return
			}
			convo, err := reads.GetConversation(convID)
			if err != nil {
				httpError(w, "get conversation: "+err.Error(), 500)
				return
			}
			publishConversations()
			writeJSON(w, convo)
			return
		}
		if action == "search" {
			if r.Method != http.MethodGet {
				httpError(w, "method not allowed", 405)
				return
			}
			q := strings.TrimSpace(r.URL.Query().Get("q"))
			if q == "" {
				httpError(w, "query parameter 'q' is required", 400)
				return
			}
			limit := queryIntClamped(r, "limit", 50, 100)
			msgs, err := reads.SearchMessagesFiltered(q, db.SearchFilter{
				ConversationID: convID,
				Limit:          limit,
			})
			if err != nil {
				httpError(w, "search: "+err.Error(), 500)
				return
			}
			if msgs == nil {
				msgs = []*db.Message{}
			}
			attachIdempotencyKeys(msgs)
			writeJSON(w, msgs)
			return
		}
		if action == "messages-around" {
			if r.Method != http.MethodGet {
				httpError(w, "method not allowed", 405)
				return
			}
			messageID := strings.TrimSpace(r.URL.Query().Get("message_id"))
			if messageID == "" {
				httpError(w, "message_id is required", 400)
				return
			}
			msgs, err := reads.GetMessagesAroundMessage(convID, messageID, queryIntClamped(r, "before", 40, 200), queryIntClamped(r, "after", 40, 200))
			if err != nil {
				if errors.Is(err, db.ErrMessageNotFound) {
					httpError(w, "message not found", 404)
					return
				}
				httpError(w, "get messages around: "+err.Error(), 500)
				return
			}
			if msgs == nil {
				msgs = []*db.Message{}
			}
			attachIdempotencyKeys(msgs)
			writeJSON(w, msgs)
			return
		}
		if action != "messages" {
			httpError(w, "not found", 404)
			return
		}
		limit := queryIntClamped(r, "limit", 100, 1000)
		beforeMS := queryInt64(r, "before", 0)
		afterMS := queryInt64(r, "after", 0)
		beforeID := r.URL.Query().Get("before_id")
		afterID := r.URL.Query().Get("after_id")
		switch {
		case beforeMS > 0 && afterMS > 0:
			httpError(w, "before and after cannot be used together", 400)
			return
		case beforeMS == 0 && beforeID != "":
			httpError(w, "before_id requires before", 400)
			return
		case afterMS == 0 && afterID != "":
			httpError(w, "after_id requires after", 400)
			return
		}
		var msgs []*db.Message
		var err error
		if legacyReads, ok := reads.(*db.Store); ok && legacyReads != nil && !opts.V2Primary {
			msgs, err = legacyReads.GetConversationMessagesWithIdempotencyKeys(r.Context(), convID, afterMS, afterID, beforeMS, beforeID, limit, true)
			if err != nil {
				httpError(w, "get messages: "+err.Error(), 500)
				return
			}
			if msgs == nil {
				msgs = []*db.Message{}
			}
			writeJSON(w, msgs)
			return
		}
		switch {
		case afterMS > 0:
			msgs, err = reads.GetMessagesByConversationAfter(convID, afterMS, afterID, limit)
		case beforeMS > 0:
			msgs, err = reads.GetMessagesByConversationBefore(convID, beforeMS, beforeID, limit)
		default:
			msgs, err = reads.GetMessagesByConversation(convID, limit)
		}
		if err != nil {
			httpError(w, "get messages: "+err.Error(), 500)
			return
		}
		if msgs == nil {
			msgs = []*db.Message{}
		}
		attachIdempotencyKeys(msgs)
		writeJSON(w, msgs)
	})

	// Bulk-move multiple conversations into a tab ("" = Recent, "archive", or a custom tab id).
	mux.HandleFunc("/api/conversations/move", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		var req struct {
			IDs []string `json:"ids"`
			Tab string   `json:"tab"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		if len(req.IDs) == 0 {
			httpError(w, "ids is required", 400)
			return
		}
		if err := state.SetConversationsTab(req.IDs, req.Tab); err != nil {
			conversationStateError(w, "move conversations", err, 400)
			return
		}
		publishConversations()
		writeJSON(w, map[string]any{"moved": len(req.IDs), "tab": strings.TrimSpace(req.Tab)})
	})

	// List (GET) or create (POST) custom tabs.
	mux.HandleFunc("/api/tabs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			tabs, err := store.ListTabs()
			if err != nil {
				httpError(w, "list tabs: "+err.Error(), 500)
				return
			}
			if tabs == nil {
				tabs = []*db.Tab{}
			}
			writeJSON(w, tabs)
		case http.MethodPost:
			var req struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			tab, err := store.CreateTab(req.Name)
			if err != nil {
				httpError(w, "create tab: "+err.Error(), 400)
				return
			}
			publishConversations()
			writeJSON(w, tab)
		default:
			httpError(w, "method not allowed", 405)
		}
	})

	// Rename (POST) or delete (DELETE) a custom tab by id.
	mux.HandleFunc("/api/tabs/", func(w http.ResponseWriter, r *http.Request) {
		tabID := strings.TrimPrefix(r.URL.Path, "/api/tabs/")
		if tabID == "" {
			httpError(w, "tab id required", 400)
			return
		}
		switch r.Method {
		case http.MethodPost, http.MethodPatch:
			var req struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			if err := store.RenameTab(tabID, req.Name); err != nil {
				httpError(w, "rename tab: "+err.Error(), 400)
				return
			}
			publishConversations()
			writeJSON(w, map[string]any{"tab_id": tabID, "name": strings.TrimSpace(req.Name)})
		case http.MethodDelete:
			err := state.DeleteTab(tabID)
			// Even one that fails can have moved the tab's chats to Recent.
			publishConversations()
			if err != nil {
				httpError(w, "delete tab: "+err.Error(), 400)
				return
			}
			writeJSON(w, map[string]any{"deleted": tabID})
		default:
			httpError(w, "method not allowed", 405)
		}
	})

	mux.HandleFunc("/api/contacts", func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		limit := queryInt(r, "limit", 20)
		if limit <= 0 || limit > 100 {
			limit = 20
		}
		// First try the explicit contacts table.
		contacts, err := store.ListContacts(q, limit)
		if err != nil {
			httpError(w, "contacts: "+err.Error(), 500)
			return
		}
		// Always merge in participants we've messaged before — these are the
		// people the user actually wants to autocomplete by name. The contacts
		// table is mostly empty for most users since the macOS Contacts.app
		// integration is avatar-only.
		seen := map[string]bool{}
		for _, c := range contacts {
			seen[normalizeContactKey(c.Name, c.Number)] = true
		}
		fromConvos, err := store.ListContactsFromConversations(q, limit*4)
		if err == nil {
			for _, c := range fromConvos {
				key := normalizeContactKey(c.Name, c.Number)
				if seen[key] {
					continue
				}
				seen[key] = true
				contacts = append(contacts, c)
				if len(contacts) >= limit {
					break
				}
			}
		}
		// Always return [] not null so the JS side can iterate without checks.
		if contacts == nil {
			contacts = []*db.Contact{}
		}
		writeJSON(w, contacts)
	})

	mux.HandleFunc("/api/contacts/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.SyncGoogleContacts == nil {
			httpError(w, "google contact sync unavailable", 501)
			return
		}
		count, err := opts.SyncGoogleContacts()
		if err != nil {
			httpError(w, "sync contacts: "+err.Error(), 500)
			return
		}
		writeJSON(w, map[string]any{"synced": count})
	})

	mux.HandleFunc("/api/people", func(w http.ResponseWriter, r *http.Request) {
		people, err := store.ListMessagedPeople()
		if err != nil {
			httpError(w, "list people: "+err.Error(), 500)
			return
		}
		metaMap, _ := store.GetContactMetaMap()
		now := time.Now().UnixMilli()
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
		out := make([]*personPayload, 0, len(people))
		for _, p := range people {
			if q != "" && !strings.Contains(strings.ToLower(p.Name), q) {
				match := false
				for _, num := range p.Numbers {
					if strings.Contains(num, q) {
						match = true
						break
					}
				}
				if !match {
					continue
				}
			}
			out = append(out, buildPersonPayload(p, metaMap[p.Key], now))
		}
		writeJSON(w, out)
	})

	// /api/people/{key} and /api/people/{key}/{action}
	mux.HandleFunc("/api/people/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/people/")
		if rest == "" {
			httpError(w, "person key required", 400)
			return
		}
		parts := strings.SplitN(rest, "/", 2)
		key, err := url.PathUnescape(parts[0])
		if err != nil {
			key = parts[0]
		}
		action := ""
		if len(parts) > 1 {
			action = parts[1]
		}

		person, err := store.PersonByKey(key)
		if err != nil {
			httpError(w, "lookup person: "+err.Error(), 500)
			return
		}
		if person == nil {
			httpError(w, "person not found", 404)
			return
		}
		displayName := person.Name

		// Mutating sub-actions must be POST; only the detail view
		// (action == "") may be GET, matching the sibling routes that 405.
		if action != "" && r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}

		switch action {
		case "tags":
			var req struct {
				Tags []string `json:"tags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			if err := store.SetContactTags(key, displayName, req.Tags); err != nil {
				httpError(w, "set tags: "+err.Error(), 500)
				return
			}
		case "reach-out":
			var req struct {
				Days int `json:"days"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			if err := store.SetContactReachOut(key, displayName, req.Days); err != nil {
				httpError(w, "set reach-out: "+err.Error(), 500)
				return
			}
		case "summary":
			// Regenerate the relationship summary from message history.
			msgs, err := store.PersonMessages(person.ConversationIDs)
			if err != nil {
				httpError(w, "load messages: "+err.Error(), 500)
				return
			}
			summary := story.RelationshipSummary(msgs, displayName, time.Local)
			if err := store.SetContactSummary(key, displayName, summary, time.Now().UnixMilli()); err != nil {
				httpError(w, "save summary: "+err.Error(), 500)
				return
			}
		case "":
			// GET detail — fall through below.
		default:
			httpError(w, "not found", 404)
			return
		}

		// Build the (possibly updated) detail payload.
		meta, _ := store.GetContactMeta(key)
		msgs, _ := store.PersonMessages(person.ConversationIDs)
		// Generate a summary on first view if none cached yet.
		if meta != nil && meta.Summary == "" && len(msgs) > 0 {
			meta.Summary = story.RelationshipSummary(msgs, displayName, time.Local)
			meta.SummaryAt = time.Now().UnixMilli()
			_ = store.SetContactSummary(key, displayName, meta.Summary, meta.SummaryAt)
		}
		payload := buildPersonPayload(person, meta, time.Now().UnixMilli())
		payload.MessageCount = len(story.FilterRealMessages(msgs))
		if meta != nil {
			payload.Summary = meta.Summary
			payload.SummaryAt = meta.SummaryAt
		}
		writeJSON(w, payload)
	})

	mux.HandleFunc("/api/schedule", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			// Post-migration the legacy scheduled_messages table is meaningless
			// (v2 scheduling lives in the outbox), so return empty rather than
			// erroring — the pre-PR-D scheduled panel shows nothing.
			if opts.V2Primary {
				writeJSON(w, []*db.ScheduledMessage{})
				return
			}
			convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
			if convID == "" {
				httpError(w, "conversation_id is required", 400)
				return
			}
			list, err := store.ListScheduledMessages(convID)
			if err != nil {
				httpError(w, "list scheduled: "+err.Error(), 500)
				return
			}
			if list == nil {
				list = []*db.ScheduledMessage{}
			}
			writeJSON(w, list)
		case http.MethodPost:
			// The legacy scheduler does not run in v2-primary, so a legacy
			// scheduled row would never be drained. Fail loud instead of
			// silently losing the send; v2 scheduling goes through the outbox.
			if opts.V2Primary {
				httpError(w, "v2 primary: use /api/v1/outbox", http.StatusConflict)
				return
			}
			var req struct {
				ConversationID string `json:"conversation_id"`
				Body           string `json:"body"`
				ReplyToID      string `json:"reply_to_id"`
				SendAt         int64  `json:"send_at"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), 400)
				return
			}
			if strings.TrimSpace(req.ConversationID) == "" || strings.TrimSpace(req.Body) == "" {
				httpError(w, "conversation_id and body are required", 400)
				return
			}
			if !validReply(w, req.ConversationID, req.ReplyToID) {
				return
			}
			if err := db.ValidateScheduleTime(req.SendAt, time.Now().UnixMilli()); err != nil {
				httpError(w, err.Error(), 400)
				return
			}
			if conv, _ := store.GetConversation(req.ConversationID); conv == nil {
				httpError(w, "conversation not found", 400)
				return
			}
			sm := &db.ScheduledMessage{
				ID:             scheduledID(),
				ConversationID: req.ConversationID,
				Body:           strings.TrimSpace(req.Body),
				ReplyToID:      strings.TrimSpace(req.ReplyToID),
				SendAt:         req.SendAt,
				Status:         db.ScheduleStatusPending,
				CreatedAt:      time.Now().UnixMilli(),
			}
			if err := store.CreateScheduledMessage(sm); err != nil {
				httpError(w, "schedule message: "+err.Error(), 500)
				return
			}
			publishMessages(req.ConversationID)
			publishConversations()
			writeJSON(w, sm)
		default:
			httpError(w, "method not allowed", 405)
		}
	})

	// DELETE /api/schedule/{id} — cancel a still-pending scheduled message, or
	// dismiss one that failed.
	mux.HandleFunc("/api/schedule/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.V2Primary {
			httpError(w, "v2 primary: use /api/v1/outbox", http.StatusConflict)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/schedule/")
		if id == "" {
			httpError(w, "scheduled message id required", 400)
			return
		}
		sm, _ := store.GetScheduledMessage(id)
		if sm == nil {
			httpError(w, "scheduled message not found", 404)
			return
		}
		ok, err := store.CancelScheduledMessage(id)
		if err != nil {
			httpError(w, "cancel: "+err.Error(), 500)
			return
		}
		if !ok {
			httpError(w, "message is already sending, sent, or canceled", 409)
			return
		}
		publishMessages(sm.ConversationID)
		publishConversations()
		writeJSON(w, map[string]any{"canceled": id})
	})

	// POST /api/schedule-media — schedule a media attachment (with optional
	// caption) to send at a future time. Multipart, mirrors /api/send-media.
	mux.HandleFunc("/api/schedule-media", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.V2Primary {
			httpError(w, "v2 primary: use /api/v1/outbox", http.StatusConflict)
			return
		}
		if !parseBoundedMultipartForm(w, r) {
			return
		}
		convID := strings.TrimSpace(r.FormValue("conversation_id"))
		caption := strings.TrimSpace(r.FormValue("caption"))
		replyToID := strings.TrimSpace(r.FormValue("reply_to_id"))
		if convID == "" {
			httpError(w, "conversation_id is required", 400)
			return
		}
		if !validReply(w, convID, replyToID) {
			return
		}
		sendAt, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("send_at")), 10, 64)
		if err != nil {
			httpError(w, "send_at must be an epoch-ms integer", 400)
			return
		}
		if err := db.ValidateScheduleTime(sendAt, time.Now().UnixMilli()); err != nil {
			httpError(w, err.Error(), 400)
			return
		}
		if conv, _ := store.GetConversation(convID); conv == nil {
			httpError(w, "conversation not found", 400)
			return
		}
		data, filename, mime, ok := readFormFile(w, r, "file")
		if !ok {
			return
		}
		if len(data) == 0 {
			httpError(w, "file is empty", 400)
			return
		}
		sm := &db.ScheduledMessage{
			ID:             scheduledID(),
			ConversationID: convID,
			Body:           caption,
			ReplyToID:      replyToID,
			SendAt:         sendAt,
			Status:         db.ScheduleStatusPending,
			CreatedAt:      time.Now().UnixMilli(),
			MediaData:      data,
			MediaFilename:  filename,
			MediaMime:      mime,
		}
		if err := store.CreateScheduledMessage(sm); err != nil {
			httpError(w, "schedule media: "+err.Error(), 500)
			return
		}
		publishMessages(convID)
		publishConversations()
		writeJSON(w, sm)
	})

	mux.HandleFunc("/api/search", func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			httpError(w, "query parameter 'q' is required", 400)
			return
		}
		limit := queryIntClamped(r, "limit", 50, 500)
		msgs, err := reads.SearchMessagesFiltered(q, db.SearchFilter{Limit: limit})
		if err != nil {
			httpError(w, "search: "+err.Error(), 500)
			return
		}
		var identityStore *db.Store
		if !opts.V2Primary {
			identityStore = store
		}
		// Name/participant matches so searching a person finds their threads
		// even when the name never appears in message text. Message hits
		// still render if this fails — one unmappable conversation must not
		// blank the search box.
		convos, err := reads.SearchConversationsByMetadata(q, limit)
		if err != nil {
			logger.Warn().Err(err).Msg("conversation metadata search failed; serving message hits only")
			convos = nil
		}
		results := mergeSearchResults(reads, identityStore, opts.setPhoneProtocol, msgs, convos, limit)
		writeJSON(w, results)
	})

	// Message-level search: returns raw message rows (MessageID / Body /
	// TimestampMS…, the same DTO as /api/conversations/<id>/messages) rather
	// than the conversation summaries /api/search produces. This is the HTTP
	// twin of the search_messages MCP tool, for agents and scripts.
	mux.HandleFunc("/api/search/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", 405)
			return
		}
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			httpError(w, "query parameter 'q' is required", 400)
			return
		}
		sinceMS, err := db.ParseDayBound(r.URL.Query().Get("since"), false)
		if err != nil {
			httpError(w, "since: "+err.Error(), 400)
			return
		}
		untilMS, err := db.ParseDayBound(r.URL.Query().Get("until"), true)
		if err != nil {
			httpError(w, "until: "+err.Error(), 400)
			return
		}
		// The legacy store swaps a reversed window and v2 passes it through;
		// reject it so both stores answer identically.
		if sinceMS > 0 && untilMS > 0 && sinceMS > untilMS {
			httpError(w, "since must not be after until", 400)
			return
		}
		filter := db.SearchFilter{
			Phone:          strings.TrimSpace(r.URL.Query().Get("phone")),
			ConversationID: strings.TrimSpace(r.URL.Query().Get("conversation_id")),
			SinceMS:        sinceMS,
			UntilMS:        untilMS,
			Limit:          queryIntClamped(r, "limit", 50, 500),
		}
		msgs, err := reads.SearchMessagesFiltered(q, filter)
		if err != nil {
			httpError(w, "search: "+err.Error(), 500)
			return
		}
		if msgs == nil {
			msgs = []*db.Message{}
		}
		attachIdempotencyKeys(msgs)
		writeJSON(w, msgs)
	})

	mux.HandleFunc("/api/avatar", func(w http.ResponseWriter, r *http.Request) {
		source := strings.TrimSpace(r.URL.Query().Get("source"))
		if source == "" {
			source = "sms"
		}
		avatar, err := store.GetContactAvatar(
			source,
			r.URL.Query().Get("participant_id"),
			r.URL.Query().Get("contact_id"),
			r.URL.Query().Get("phone"),
		)
		if err != nil {
			httpError(w, "get avatar: "+err.Error(), 500)
			return
		}
		if avatar == nil || len(avatar.ImageData) == 0 || avatar.ImageHash == "" {
			httpError(w, "avatar not found", 404)
			return
		}
		etag := `"` + avatar.ImageHash + `"`
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		mimeType := strings.TrimSpace(avatar.MimeType)
		if mimeType == "" {
			mimeType = http.DetectContentType(avatar.ImageData)
		}
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("Cache-Control", "private, max-age=86400")
		w.Header().Set("ETag", etag)
		w.Write(avatar.ImageData)
	})

	mux.HandleFunc("/api/link-preview", func(w http.ResponseWriter, r *http.Request) {
		rawURL := r.URL.Query().Get("url")
		if rawURL == "" {
			httpError(w, "query parameter 'url' is required", 400)
			return
		}
		preview, err := fetchLinkPreview(r.Context(), rawURL)
		if err != nil {
			switch {
			case errors.Is(err, ErrNoLinkPreview):
				writeJSON(w, map[string]any{})
				return
			case errors.Is(err, ErrInvalidLinkPreviewURL), errors.Is(err, ErrBlockedLinkPreviewURL):
				httpError(w, err.Error(), 400)
				return
			default:
				httpError(w, "link preview: "+err.Error(), 502)
				return
			}
		}
		if preview == nil {
			writeJSON(w, map[string]any{})
			return
		}
		if strings.TrimSpace(preview.ImageURL) != "" {
			preview = cloneLinkPreview(preview)
			preview.ImageURL = "/api/link-preview-image?url=" + url.QueryEscape(preview.ImageURL)
		}
		writeJSON(w, preview)
	})

	mux.HandleFunc("/api/link-preview-image", func(w http.ResponseWriter, r *http.Request) {
		rawURL := r.URL.Query().Get("url")
		if rawURL == "" {
			httpError(w, "query parameter 'url' is required", 400)
			return
		}
		data, contentType, err := fetchLinkPreviewImage(r.Context(), rawURL)
		if err != nil {
			switch {
			case errors.Is(err, ErrNoLinkPreview):
				httpError(w, "link preview image unavailable", 404)
				return
			case errors.Is(err, ErrInvalidLinkPreviewURL), errors.Is(err, ErrBlockedLinkPreviewURL):
				httpError(w, err.Error(), 400)
				return
			default:
				httpError(w, "link preview image: "+err.Error(), 502)
				return
			}
		}
		if strings.TrimSpace(contentType) == "" {
			contentType = http.DetectContentType(data)
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "private, max-age=86400")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.V2Primary {
			httpError(w, "v2 primary: use /api/v1/outbox", http.StatusConflict)
			return
		}
		var req struct {
			ConversationID string `json:"conversation_id"`
			Message        string `json:"message"`
			ReplyToID      string `json:"reply_to_id,omitempty"`
			IdempotencyKey string `json:"idempotency_key,omitempty"`
			SendAgain      int64  `json:"send_again,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		if req.ConversationID == "" || req.Message == "" {
			httpError(w, "conversation_id and message are required", 400)
			return
		}
		if !validReply(w, req.ConversationID, req.ReplyToID) {
			return
		}
		idempotencyKey, err := normalizeSendIdempotencyKey(req.IdempotencyKey)
		if err != nil {
			httpError(w, err.Error(), 400)
			return
		}
		proceed, handled := claimIdempotentSend(w, idempotencyKey, req.ConversationID, req.SendAgain)
		if !handled || !proceed {
			return
		}
		if isWhatsAppConversation(req.ConversationID) {
			msg, wireID, err := sendWhatsAppText(req.ConversationID, req.Message, req.ReplyToID, "", idempotencyKey)
			switch {
			case errors.Is(err, errWhatsAppPreDispatchBind):
				releaseUnboundIdempotentSend(idempotencyKey)
				httpError(w, "failed to prepare WhatsApp send: "+err.Error(), 500)
				return
			case errors.Is(err, errWhatsAppTextUnavailable):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), 501)
				return
			case errors.Is(err, errWhatsAppLocalStore):
				messageID := wireID
				if msg != nil && msg.MessageID != "" {
					messageID = msg.MessageID
				}
				completeIdempotentSendForWire(idempotencyKey, wireID, messageID, db.OutgoingSendStatusLocalStoreFailed)
				writeLocalStoreFailedSend(w, messageID, err)
				return
			case err != nil:
				dispatchedID := whatsapplive.DispatchedMessageID(err)
				if dispatchedID == "" {
					dispatchedID = wireID
				}
				failIdempotentSendForWire(idempotencyKey, wireID, nothingWentOut(err), dispatchedID)
				httpError(w, err.Error(), 502)
				return
			}
			completeIdempotentSendForWire(idempotencyKey, wireID, msg.MessageID, db.OutgoingSendStatusSent)
			publishMessages(req.ConversationID)
			publishConversations()
			writeJSON(w, map[string]any{
				"message_id": msg.MessageID,
				"status":     "SUCCESS",
				"success":    true,
			})
			return
		}
		if isSignalConversation(req.ConversationID) {
			msg, err := sendSignalText(req.ConversationID, req.Message, req.ReplyToID, "")
			switch {
			case errors.Is(err, errSignalTextUnavailable):
				releaseIdempotentSend(idempotencyKey)
				httpError(w, err.Error(), 501)
				return
			case errors.Is(err, errSignalLocalStore):
				messageID := ""
				if msg != nil {
					messageID = msg.MessageID
				}
				completeIdempotentSend(idempotencyKey, messageID, db.OutgoingSendStatusLocalStoreFailed)
				writeLocalStoreFailedSend(w, messageID, err)
				return
			case err != nil:
				failIdempotentSend(idempotencyKey, signalSendNeverLeft(err), "")
				httpError(w, err.Error(), 502)
				return
			}
			completeIdempotentSend(idempotencyKey, msg.MessageID, db.OutgoingSendStatusSent)
			publishMessages(req.ConversationID)
			publishConversations()
			writeJSON(w, map[string]any{
				"message_id": msg.MessageID,
				"status":     "SUCCESS",
				"success":    true,
			})
			return
		}
		cli := getClient()
		if cli == nil {
			releaseIdempotentSend(idempotencyKey)
			httpError(w, app.ErrNotConnected, 503)
			return
		}
		// Fetch conversation to get SIM and participant info
		conv, err := cli.GM.GetConversation(r.Context(), req.ConversationID)
		if err != nil {
			if !markGoogleAuthExpired(err) {
				recordGoogleSendError(err)
			}
			releaseIdempotentSend(idempotencyKey)
			httpError(w, googleAPIErrorMessage("get conversation", err), 502)
			return
		}

		myParticipantID, simPayload := app.ExtractSIMAndParticipant(conv)

		logger.Info().
			Str("conv_id", req.ConversationID).
			Str("participant_id", myParticipantID).
			Bool("has_sim", simPayload != nil).
			Msg("Sending message")

		if err := r.Context().Err(); err != nil {
			releaseIdempotentSend(idempotencyKey)
			httpError(w, "request canceled before send", 499)
			return
		}
		dispatch, resp, err := app.DispatchGoogleForSendKey(store, logger, req.ConversationID, idempotencyKey, idempotencyKey, func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
			payload := app.BuildSendPayloadWithTmpID(req.ConversationID, req.Message, req.ReplyToID, myParticipantID, simPayload, wireTmpID)
			sendCtx, cancelSend := context.WithTimeout(context.WithoutCancel(r.Context()), client.WholeCallTimeout)
			defer cancelSend()
			return cli.GM.SendMessage(sendCtx, payload)
		})
		if err != nil {
			if app.IsGooglePreDispatchError(err) {
				releaseUnboundIdempotentSend(idempotencyKey)
				httpError(w, "failed to prepare message send: "+err.Error(), 500)
				return
			}
			authExpired := markGoogleAuthExpired(err)
			if !authExpired {
				recordGoogleSendError(err)
			}
			// The send POST was already attempted. Only an auth rejection proves the
			// message was NOT dispatched, so release the claim to let a retry (after
			// re-pair) send it. Any other error (network/timeout) is ambiguous: the
			// message may have reached Google, so keep the claim and let a retry hit
			// the dedup (409) instead of delivering a duplicate text.
			if authExpired {
				releaseIdempotentSend(idempotencyKey)
			} else {
				completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, dispatch.LocalMessageID, db.OutgoingSendStatusFailed)
			}
			httpError(w, googleAPIErrorMessage("send message", err), 502)
			return
		}
		success := resp.GetStatus() == gmproto.SendMessageResponse_SUCCESS
		if !success {
			// Google Messages returned a non-SUCCESS status (UNKNOWN,
			// FAILURE_2/3/4 — typically "not default SMS app" or RCS/SMS
			// delivery failure). Persist a FAILED placeholder row so the
			// user can see the attempt, and surface a clear HTTP error
			// to the UI instead of silently swallowing the failure.
			now := time.Now().UnixMilli()
			_ = recordOutgoingMessage(&db.Message{
				MessageID:      dispatch.LocalMessageID,
				ConversationID: req.ConversationID,
				Body:           req.Message,
				IsFromMe:       true,
				TimestampMS:    now,
				Status:         "OUTGOING_FAILED:" + resp.GetStatus().String(),
				ReplyToID:      req.ReplyToID,
			}, "")
			publishMessages(req.ConversationID)
			publishConversations()
			if googlePhoneResponding() {
				recordGoogleSend(false)
			}
			completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, dispatch.LocalMessageID, db.OutgoingSendStatusFailed)
			httpError(w, googleSendRejectedMessage(resp.GetStatus().String(), googlePhoneResponding()), 502)
			return
		}
		recordGoogleSend(true)
		// Store sent message in DB immediately so UI shows it
		now := time.Now().UnixMilli()
		resolvedMsgID, err := recordOutgoingMessageResolved(&db.Message{
			MessageID:      dispatch.LocalMessageID,
			ConversationID: req.ConversationID,
			Body:           req.Message,
			IsFromMe:       true,
			TimestampMS:    now,
			Status:         "OUTGOING_SENDING",
			ReplyToID:      req.ReplyToID,
		}, dispatch.WireTmpID, "")
		if err != nil {
			completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, dispatch.LocalMessageID, db.OutgoingSendStatusLocalStoreFailed)
			writeLocalStoreFailedSend(w, dispatch.LocalMessageID, err)
			return
		}
		completeIdempotentSendForWire(idempotencyKey, dispatch.WireTmpID, resolvedMsgID, db.OutgoingSendStatusSent)
		publishMessages(req.ConversationID)
		publishConversations()
		writeJSON(w, map[string]any{
			"message_id": resolvedMsgID,
			"status":     resp.GetStatus().String(),
			"success":    success,
		})
	})

	mux.HandleFunc("/api/gifs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", 405)
			return
		}
		limit := queryIntClamped(r, "limit", defaultGIFSearchLimit, maxGIFSearchResults)
		page := queryIntClamped(r, "page", 1, 1000)
		results, hasMore, err := searchKlipyGIFs(r.Context(), r.URL.Query().Get("q"), limit, page)
		if err != nil {
			if errors.Is(err, errGIFProviderNotConfigured) {
				httpError(w, err.Error(), 501)
				return
			}
			httpError(w, err.Error(), 502)
			return
		}
		for i := range results {
			results[i].PreviewURL = proxyGIFPreviewURL(results[i].PreviewURL)
		}
		writeJSON(w, map[string]any{
			"results":  results,
			"page":     page,
			"has_more": hasMore,
		})
	})

	mux.HandleFunc("/api/gifs/trending", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", 405)
			return
		}
		limit := queryIntClamped(r, "limit", defaultGIFSearchLimit, maxGIFSearchResults)
		page := queryIntClamped(r, "page", 1, 1000)
		results, hasMore, err := searchKlipyGIFs(r.Context(), defaultGIFSearchQuery, limit, page)
		if err != nil {
			if errors.Is(err, errGIFProviderNotConfigured) {
				httpError(w, err.Error(), 501)
				return
			}
			httpError(w, err.Error(), 502)
			return
		}
		for i := range results {
			results[i].PreviewURL = proxyGIFPreviewURL(results[i].PreviewURL)
		}
		writeJSON(w, map[string]any{
			"results":  results,
			"page":     page,
			"has_more": hasMore,
		})
	})

	mux.HandleFunc("/api/gifs/preview", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", 405)
			return
		}
		data, _, mimeType, err := downloadGIFMedia(r.Context(), r.URL.Query().Get("url"), maxGIFPreviewBytes)
		if err != nil {
			httpError(w, err.Error(), gifDownloadHTTPStatus(err))
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/send-gif", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.V2Primary {
			httpError(w, "v2 primary: use /api/v1/outbox", http.StatusConflict)
			return
		}
		var req struct {
			ConversationID string `json:"conversation_id"`
			URL            string `json:"url"`
			FallbackGIFURL string `json:"fallback_gif_url"`
			GIFURL         string `json:"gif_url"`
			Caption        string `json:"caption"`
			ReplyToID      string `json:"reply_to_id"`
			IdempotencyKey string `json:"idempotency_key"`
			SendAgain      int64  `json:"send_again"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		convID := strings.TrimSpace(req.ConversationID)
		if convID == "" {
			httpError(w, "conversation_id is required", 400)
			return
		}
		idempotencyKey, err := normalizeSendIdempotencyKey(req.IdempotencyKey)
		if err != nil {
			httpError(w, err.Error(), 400)
			return
		}
		isWhatsApp := isWhatsAppConversation(convID)
		if isWhatsApp && opts.WhatsAppGIFTranscoderReady != nil && !opts.WhatsAppGIFTranscoderReady() {
			httpError(w, "ffmpeg is required on the host to send animated GIFs on WhatsApp", http.StatusNotImplemented)
			return
		}

		fallbackGIFURL := strings.TrimSpace(req.FallbackGIFURL)
		if fallbackGIFURL == "" {
			fallbackGIFURL = strings.TrimSpace(req.GIFURL)
		}
		targetURL := req.URL
		usedFallbackFirst := false
		if isWhatsApp && fallbackGIFURL != "" {
			if parsed, parseErr := validateKlipyMediaURL(targetURL); parseErr == nil && isKlipyWebPURL(parsed.String()) {
				targetURL = fallbackGIFURL
				usedFallbackFirst = true
			}
		}

		data, filename, mimeType, err := downloadGIFMedia(r.Context(), targetURL, maxGIFSendBytes)
		if isWhatsApp && usedFallbackFirst {
			if err != nil {
				if r.Context().Err() != nil || isTransientGIFDownloadError(err) {
					httpError(w, err.Error(), gifDownloadHTTPStatus(err))
					return
				}
				data, filename, mimeType, err = downloadGIFMedia(r.Context(), req.URL, maxGIFSendBytes)
			} else if !strings.EqualFold(mimeType, "image/gif") {
				httpError(w, "fallback GIF URL did not return image/gif media", http.StatusUnprocessableEntity)
				return
			}
		} else if err == nil && isWhatsApp && strings.EqualFold(mimeType, "image/webp") && fallbackGIFURL != "" && targetURL != fallbackGIFURL {
			fbData, fbFilename, fbMIME, fbErr := downloadGIFMedia(r.Context(), fallbackGIFURL, maxGIFSendBytes)
			switch {
			case fbErr == nil:
				if !strings.EqualFold(fbMIME, "image/gif") {
					httpError(w, "fallback GIF URL did not return image/gif media", http.StatusUnprocessableEntity)
					return
				}
				data, filename, mimeType = fbData, fbFilename, fbMIME
			case r.Context().Err() != nil || isTransientGIFDownloadError(fbErr):
				httpError(w, fbErr.Error(), gifDownloadHTTPStatus(fbErr))
				return
			}
		}
		if err != nil {
			httpError(w, err.Error(), gifDownloadHTTPStatus(err))
			return
		}
		if isWhatsApp && whatsapplive.IsAnimatedWebP(data) {
			_, whatsAppAnimatedWebPReady := opts.whatsAppMediaReady()
			if (opts.WhatsAppAnimatedWebPTranscoderReady != nil || opts.WhatsAppGIFTranscoderReady != nil) && !whatsAppAnimatedWebPReady() {
				httpError(w, "ffmpeg with WebP decoding is required on the host to send animated WebPs on WhatsApp", http.StatusNotImplemented)
				return
			}
		}
		if r.Context().Err() != nil {
			httpError(w, "request canceled", http.StatusRequestTimeout)
			return
		}
		sendMediaBytes(r.Context(), w, convID, data, filename, mimeType, strings.TrimSpace(req.Caption), strings.TrimSpace(req.ReplyToID), idempotencyKey, req.SendAgain)
	})

	mux.HandleFunc("/api/send-media", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.V2Primary {
			httpError(w, "v2 primary: use /api/v1/outbox", http.StatusConflict)
			return
		}
		if !parseBoundedMultipartForm(w, r) {
			return
		}

		convID := r.FormValue("conversation_id")
		caption := strings.TrimSpace(r.FormValue("caption"))
		replyToID := strings.TrimSpace(r.FormValue("reply_to_id"))
		idempotencyKey, err := normalizeSendIdempotencyKey(r.FormValue("idempotency_key"))
		if err != nil {
			httpError(w, err.Error(), 400)
			return
		}
		if convID == "" {
			httpError(w, "conversation_id is required", 400)
			return
		}

		data, filename, mime, ok := readFormFile(w, r, "file")
		if !ok {
			return
		}
		if isWhatsAppConversation(convID) && whatsapplive.RequiresGIFTranscoder(mime, data) && !opts.whatsAppMediaTranscoderReady(data) {
			httpError(w, "ffmpeg is required on the host to send animated GIFs on WhatsApp", http.StatusNotImplemented)
			return
		}
		sendAgain, _ := strconv.ParseInt(r.FormValue("send_again"), 10, 64)
		sendMediaBytes(r.Context(), w, convID, data, filename, mime, caption, replyToID, idempotencyKey, sendAgain)
	})

	mux.HandleFunc("/api/media/", func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(logger.WithContext(r.Context()))
		msgID := strings.TrimPrefix(r.URL.Path, "/api/media/")
		if msgID == "" {
			httpError(w, "message_id required", 400)
			return
		}
		if opts.V2Primary {
			if opts.V2 == nil || opts.V2.V2Store == nil || opts.V2.Media == nil {
				httpError(w, "v2 media not available", http.StatusServiceUnavailable)
				return
			}
			messageID, ordinal := parseV2MediaID(msgID)
			if err := writeV2MessageMediaResponse(r, w, opts.V2, messageID, ordinal); err != nil {
				writeMediaError(w, err)
			}
			return
		}
		msg, err := store.GetMessageByID(msgID)
		if err != nil {
			httpError(w, "get message: "+err.Error(), 500)
			return
		}
		if msg == nil || msg.MediaID == "" {
			httpError(w, "no media for this message", 404)
			return
		}
		if strings.HasPrefix(msg.MediaID, "v2blob:") {
			if opts.V2 == nil || opts.V2.Blobs == nil {
				httpError(w, "v2 media not available", 404)
				return
			}
			if err := writeV2BlobMediaResponse(w, r, opts.V2.Blobs, msg); err != nil {
				httpError(w, "v2 media not available", 404)
			}
			return
		}
		if msg.SourcePlatform == "whatsapp" || strings.HasPrefix(msg.MessageID, "whatsapp:") || strings.HasPrefix(msg.MediaID, "wa:") {
			if opts.DownloadWhatsAppMedia == nil {
				httpError(w, "whatsapp media not available", 404)
				return
			}
			data, mimeType, err := opts.DownloadWhatsAppMedia(msg)
			if err != nil {
				httpError(w, err.Error(), 502)
				return
			}
			if mimeType == "" {
				mimeType = msg.MimeType
			}
			writeMediaResponse(w, r, data, "", mimeType)
			return
		}
		if msg.SourcePlatform == "signal" || strings.HasPrefix(msg.MessageID, "signal:") || strings.HasPrefix(msg.MediaID, "signalatt:") {
			if opts.DownloadSignalMedia == nil {
				httpError(w, "signal media not available", 404)
				return
			}
			data, mimeType, err := opts.DownloadSignalMedia(msg)
			if err != nil {
				httpError(w, err.Error(), 502)
				return
			}
			if mimeType == "" {
				mimeType = msg.MimeType
			}
			writeMediaResponse(w, r, data, "", mimeType)
			return
		}
		cli := getClient()
		if cli == nil {
			httpError(w, app.ErrNotConnected, 503)
			return
		}
		// Decode hex decryption key
		key, err := hex.DecodeString(msg.DecryptionKey)
		if err != nil {
			httpError(w, "invalid decryption key", 500)
			return
		}
		rc, err := cli.GM.DownloadMedia(r.Context(), msg.MediaID, key)
		var data []byte
		if err == nil {
			data, err = io.ReadAll(rc)
			rc.Close()
		}
		if err != nil {
			markGoogleAuthExpired(err)
			httpError(w, googleAPIErrorMessage("download media", err), 502)
			return
		}
		writeMediaResponse(w, r, data, "", msg.MimeType)
	})

	mux.HandleFunc("/api/react", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		var req reactionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		if req.MessageID == "" || req.Emoji == "" {
			httpError(w, "message_id and emoji are required", 400)
			return
		}
		if opts.V2Primary {
			// The read API hands out v2 IDs here, which the legacy routing
			// below cannot place: it tells platforms apart by ID prefix or a
			// legacy-store lookup and falls back to Google Messages.
			v1.react(w, r, req)
			return
		}
		if !validTarget(w, req.MessageID) {
			return
		}
		if isWhatsAppConversation(req.ConversationID) {
			if opts.SendWhatsAppReaction == nil {
				httpError(w, "whatsapp reactions are not available", 501)
				return
			}
			if err := opts.SendWhatsAppReaction(req.ConversationID, req.MessageID, req.Emoji, req.Action); err != nil {
				httpError(w, "send reaction: "+err.Error(), 502)
				return
			}
			publishMessages(req.ConversationID)
			writeJSON(w, map[string]any{"success": true})
			return
		}
		if isSignalConversation(req.ConversationID) {
			if opts.SendSignalReaction == nil {
				httpError(w, "signal reactions are not available", 501)
				return
			}
			if err := opts.SendSignalReaction(req.ConversationID, req.MessageID, req.Emoji, req.Action); err != nil {
				httpError(w, "send reaction: "+err.Error(), 502)
				return
			}
			publishMessages(req.ConversationID)
			writeJSON(w, map[string]any{"success": true})
			return
		}

		cli := getClient()
		if cli == nil {
			httpError(w, app.ErrNotConnected, 503)
			return
		}

		// Get SIM payload from conversation
		var sim *gmproto.SIMPayload
		if req.ConversationID != "" {
			if conv, err := cli.GM.GetConversation(r.Context(), req.ConversationID); err == nil {
				_, sim = app.ExtractSIMAndParticipant(conv)
			} else if markGoogleAuthExpired(err) {
				httpError(w, googleAPIErrorMessage("get conversation", err), 502)
				return
			}
		}

		if err := r.Context().Err(); err != nil {
			httpError(w, "request canceled before reaction", 499)
			return
		}
		payload := app.BuildReactionPayload(req.MessageID, req.Emoji, req.Action, sim)
		sendCtx, cancelSend := context.WithTimeout(context.WithoutCancel(r.Context()), client.WholeCallTimeout)
		defer cancelSend()
		resp, err := cli.GM.SendReaction(sendCtx, payload)
		if err != nil {
			markGoogleAuthExpired(err)
			httpError(w, googleAPIErrorMessage("send reaction", err), 502)
			return
		}
		writeJSON(w, map[string]any{
			"success": resp.GetSuccess(),
		})
	})

	mux.HandleFunc("/api/edit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxEditRequestBytes)
		var req editRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				httpError(w, fmt.Sprintf("edit request too large (limit %d bytes)", maxEditRequestBytes), http.StatusRequestEntityTooLarge)
				return
			}
			httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.ConversationID = strings.TrimSpace(req.ConversationID)
		req.MessageID = strings.TrimSpace(req.MessageID)
		req.Body = strings.TrimSpace(req.Body)
		if req.MessageID == "" || req.Body == "" {
			httpError(w, "message_id and body are required", http.StatusBadRequest)
			return
		}
		if opts.V2Primary {
			if convID, ok := v1.edit(w, r, req); ok && convID != "" {
				publishMessages(convID)
				publishConversations()
			}
			return
		}
		isWA := isWhatsAppConversation(req.ConversationID) || strings.HasPrefix(req.MessageID, "whatsapp:")
		isSig := isSignalConversation(req.ConversationID) || strings.HasPrefix(req.MessageID, "signal:")
		if !isWA && !isSig && store != nil {
			if target, err := store.GetMessageByID(req.MessageID); err == nil && target != nil {
				switch target.SourcePlatform {
				case "whatsapp":
					isWA = true
				case "signal":
					isSig = true
				}
				if req.ConversationID == "" {
					req.ConversationID = target.ConversationID
				}
			}
		}
		writeLegacyEditError := func(err error) {
			switch {
			case errors.Is(err, whatsapplive.ErrEditTargetNotFound), errors.Is(err, signallive.ErrEditTargetNotFound):
				httpError(w, err.Error(), http.StatusNotFound)
			case errors.Is(err, whatsapplive.ErrEditNotEditable), errors.Is(err, signallive.ErrEditNotEditable),
				errors.Is(err, whatsapplive.ErrEditWindowExpired), errors.Is(err, signallive.ErrEditWindowExpired),
				errors.Is(err, signallive.ErrReplyTargetNotFound), errors.Is(err, db.ErrReplyTargetElsewhere):
				httpError(w, err.Error(), http.StatusBadRequest)
			default:
				httpError(w, "edit message: "+err.Error(), http.StatusBadGateway)
			}
		}
		dispatchLegacyEdit := func(unavailableMsg string, fn func(string, string, string) (*db.Message, error)) {
			if fn == nil {
				httpError(w, unavailableMsg, http.StatusNotImplemented)
				return
			}
			updated, err := fn(req.ConversationID, req.MessageID, req.Body)
			if err != nil {
				writeLegacyEditError(err)
				return
			}
			convID := req.ConversationID
			if updated != nil && updated.ConversationID != "" {
				convID = updated.ConversationID
			}
			if convID != "" {
				publishMessages(convID)
			}
			publishConversations()
			writeJSON(w, map[string]any{
				"success": true,
				"message": updated,
			})
		}
		if isWA {
			dispatchLegacyEdit("whatsapp message editing is not available", opts.EditWhatsAppMessage)
			return
		}
		if isSig {
			dispatchLegacyEdit("signal message editing is not available", opts.EditSignalMessage)
			return
		}
		httpError(w, "editing messages is not supported on this platform", http.StatusNotImplemented)
	})

	mux.HandleFunc("/api/transcript", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.V2Primary {
			httpError(w, transcriptsUnavailableInV2Primary, http.StatusConflict)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxTranscriptRequestBytes)
		var req struct {
			MessageID  string  `json:"message_id"`
			Transcript *string `json:"transcript"`
			Model      *string `json:"model,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				httpError(w, fmt.Sprintf("transcript request too large (limit %d bytes)", maxTranscriptRequestBytes), http.StatusRequestEntityTooLarge)
				return
			}
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		if req.MessageID == "" {
			httpError(w, "message_id required", 400)
			return
		}
		if req.Transcript == nil {
			httpError(w, "transcript required", 400)
			return
		}
		if err := db.ValidateMessageTranscript(*req.Transcript, req.Model); err != nil {
			httpError(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		if err := store.SetMessageTranscript(req.MessageID, *req.Transcript, req.Model); err != nil {
			if errors.Is(err, db.ErrMessageNotFound) {
				httpError(w, "message not found", 404)
				return
			}
			httpError(w, err.Error(), 500)
			return
		}
		msg, err := store.GetMessageByID(req.MessageID)
		if err != nil {
			httpError(w, "load message: "+err.Error(), 500)
			return
		}
		response := map[string]any{
			"success":           true,
			"message_id":        req.MessageID,
			"transcript_length": utf8.RuneCountInString(*req.Transcript),
		}
		if msg != nil {
			response["transcript_model"] = msg.TranscriptModel
			publishMessages(msg.ConversationID)
		}
		writeJSON(w, response)
	})

	mux.HandleFunc("/api/new-conversation", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		var req struct {
			PhoneNumber string `json:"phone_number"`
			Recipient   string `json:"recipient"`
			Platform    string `json:"platform"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		rawRecipient := strings.TrimSpace(req.Recipient)
		if rawRecipient == "" {
			rawRecipient = strings.TrimSpace(req.PhoneNumber)
		}
		if rawRecipient == "" {
			httpError(w, "phone_number is required", 400)
			return
		}
		platform := strings.ToLower(strings.TrimSpace(req.Platform))
		if platform == "" {
			platform = "sms"
		}

		// WhatsApp and Signal route by explicit identifier (JID / LID / group /
		// E.164 / Signal ACI), so the thread can be created locally without the
		// platform being connected; the first send resolves the recipient. SMS
		// goes through Google Messages, which owns conversation creation.
		if platform == "whatsapp" || platform == "signal" {
			target, err := resolveLocalNewConversationTarget(platform, rawRecipient)
			if err != nil {
				httpError(w, err.Error(), 400)
				return
			}
			name := ""
			if target.lookupNumber != "" {
				name = contactNameForNumber(store, target.lookupNumber)
			}
			if name == "" {
				name = target.defaultName
			}
			if opts.V2Primary {
				if opts.V2 == nil || opts.V2.V2Store == nil {
					httpError(w, "v2 store is unavailable", http.StatusServiceUnavailable)
					return
				}
				var participants []v2wire.ParticipantSeed
				if !target.isGroup && target.peerRaw != "" {
					participants = append(participants, v2wire.ParticipantSeed{
						Raw:  target.peerRaw,
						Name: name,
					})
				}
				ensured, err := v2wire.EnsureConversationContext(r.Context(), opts.V2.V2Store, v2wire.ConversationSeed{
					Platform:             platform,
					RemoteConversationID: target.convoID,
					Title:                name,
					IsGroup:              target.isGroup,
					Participants:         participants,
				})
				if err != nil {
					httpError(w, "create conversation: "+err.Error(), 500)
					return
				}
				publishConversations()
				displayName := ensured.Title
				if displayName == "" {
					displayName = name
				}
				writeJSON(w, map[string]any{
					"conversation_id": ensured.ConversationID,
					"name":            displayName,
					"source_platform": platform,
				})
				return
			}
			if existing, err := store.GetConversation(target.convoID); err == nil && existing != nil {
				existingPlatform := existing.SourcePlatform
				if existingPlatform == "" {
					existingPlatform = platform
				}
				writeJSON(w, map[string]any{
					"conversation_id": existing.ConversationID,
					"name":            existing.Name,
					"source_platform": existingPlatform,
				})
				return
			}
			participantsJSON := "[]"
			if !target.isGroup && target.peerRaw != "" {
				encoded, err := json.Marshal([]map[string]any{{"name": name, "number": target.peerRaw}})
				if err != nil {
					httpError(w, "encode participants: "+err.Error(), 500)
					return
				}
				participantsJSON = string(encoded)
			}
			inserted, err := store.InsertConversationIfAbsent(&db.Conversation{
				ConversationID: target.convoID,
				Name:           name,
				IsGroup:        target.isGroup,
				Participants:   participantsJSON,
				LastMessageTS:  time.Now().UnixMilli(),
				SourcePlatform: platform,
			})
			if err != nil {
				httpError(w, "create conversation: "+err.Error(), 500)
				return
			}
			displayName := name
			if !inserted {
				if existing, err := store.GetConversation(target.convoID); err == nil && existing != nil && existing.Name != "" {
					displayName = existing.Name
				}
			} else {
				publishConversations()
			}
			writeJSON(w, map[string]any{
				"conversation_id": target.convoID,
				"name":            displayName,
				"source_platform": platform,
			})
			return
		}
		if platform != "sms" {
			httpError(w, "unsupported platform: "+platform, 400)
			return
		}

		cli := getClient()
		if cli == nil {
			httpError(w, app.ErrNotConnected, 503)
			return
		}

		lookupCtx, cancelLookup := context.WithTimeout(r.Context(), client.WholeCallTimeout)
		defer cancelLookup()
		convResp, err := getOrCreateGoogleConversationWeb(lookupCtx, cli, rawRecipient)
		if err != nil {
			if !markGoogleAuthExpired(err) {
				recordGoogleSendError(err)
			}
			httpError(w, googleAPIErrorMessage("failed to get/create conversation", err), 502)
			return
		}
		conv := convResp.GetConversation()
		if conv == nil {
			httpError(w, "no conversation returned", 502)
			return
		}

		convoID := strings.TrimSpace(conv.GetConversationID())
		if convoID == "" {
			httpError(w, fmt.Sprintf("Google Messages returned no conversation ID (status: %s)", convResp.GetStatus().String()), 502)
			return
		}
		name := rawRecipient
		seedParticipants := make([]v2wire.ParticipantSeed, 0, len(conv.GetParticipants()))
		hasProviderPeer := false
		ambiguousPeer := false
		peerWithoutAddress := false
		// Match live Google ingest's exact wire-field precedence (raw ID.Number
		// != "" before FormattedNumber) and fail closed on any ambiguous
		// local-format non-self participant or whitespace ID so seeded keys
		// always match live ingest without dropping the country code.
		for _, p := range conv.GetParticipants() {
			if p == nil {
				continue
			}
			rawIDNumber := ""
			if id := p.GetID(); id != nil {
				rawIDNumber = id.GetNumber()
			}
			rawFormatted := p.GetFormattedNumber()
			formatted := strings.TrimSpace(rawFormatted)
			if !p.GetIsMe() {
				if formatted != "" {
					name = formatted
				}
				if cn := strings.TrimSpace(p.GetFullName()); cn != "" {
					name = cn
				}
			}
			wireRaw := rawIDNumber
			if wireRaw == "" {
				wireRaw = rawFormatted
			}
			if wireRaw == "" {
				if !p.GetIsMe() {
					peerWithoutAddress = true
					ambiguousPeer = ambiguousPeer || conv.GetIsGroupChat()
				}
				continue
			}
			_, formattedIsE164 := canonicalGoogleE164(formatted)
			canonical, ok := canonicalGoogleSeedNumber(wireRaw, !p.GetIsMe() && !formattedIsE164)
			if !ok {
				if !p.GetIsMe() {
					ambiguousPeer = true
				}
				continue
			}
			if !p.GetIsMe() {
				hasProviderPeer = true
			}
			seedParticipants = append(seedParticipants, v2wire.ParticipantSeed{
				Raw:    canonical,
				Name:   p.GetFullName(),
				IsSelf: p.GetIsMe(),
			})
		}
		// When Google returns no usable peer participants (and no ambiguous
		// local-format peer), fall back to the caller's recipient only if it
		// normalizes to canonical E.164. Caller fallback marks the seed
		// incomplete so it can never reactivate a displaced binding or become
		// the person of a chat stored with nobody.
		hasPeerParticipant := hasProviderPeer
		if !hasPeerParticipant && !ambiguousPeer {
			if canonicalFallback, ok := canonicalGoogleE164(rawRecipient); ok {
				seedParticipants = append(seedParticipants, v2wire.ParticipantSeed{
					Raw:  canonicalFallback,
					Name: name,
				})
				hasPeerParticipant = true
			}
		}

		if opts.V2Primary {
			if opts.V2 == nil || opts.V2.V2Store == nil {
				httpError(w, "v2 store is unavailable", http.StatusServiceUnavailable)
				return
			}
			if ambiguousPeer || !hasPeerParticipant {
				httpError(w, "Google Messages returned no verified participant identity", http.StatusBadGateway)
				return
			}
			ensured, err := v2wire.EnsureConversationContext(r.Context(), opts.V2.V2Store, v2wire.ConversationSeed{
				Platform:             "sms",
				RemoteConversationID: convoID,
				Title:                name,
				IsGroup:              conv.GetIsGroupChat(),
				RosterIncomplete:     !hasProviderPeer,
				PeerWithoutAddress:   peerWithoutAddress,
				Participants:         seedParticipants,
			})
			if err != nil {
				if errors.Is(err, sqlite.ErrConversationBindingConflict) {
					httpError(w, "create conversation: "+err.Error(), http.StatusConflict)
					return
				}
				httpError(w, "create conversation: "+err.Error(), 500)
				return
			}
			publishConversations()
			displayName := ensured.Title
			if displayName == "" {
				displayName = name
			}
			writeJSON(w, map[string]any{
				"conversation_id": ensured.ConversationID,
				"name":            displayName,
				"source_platform": "sms",
			})
			return
		}

		// Insert into local DB only when absent so an existing thread outside
		// a bounded lookup retains its participants, unread count, and recency.
		inserted, err := store.InsertConversationIfAbsent(&db.Conversation{
			ConversationID: convoID,
			Name:           name,
			IsGroup:        conv.GetIsGroupChat(),
			Participants:   "[]",
			LastMessageTS:  time.Now().UnixMilli(),
			SourcePlatform: "sms",
		})
		if err != nil {
			httpError(w, "create conversation: "+err.Error(), 500)
			return
		}
		displayName := name
		if !inserted {
			if existing, err := store.GetConversation(convoID); err == nil && existing != nil && existing.Name != "" {
				displayName = existing.Name
			}
		} else {
			publishConversations()
		}

		var expectedPeers []string
		seenExpected := make(map[string]struct{}, len(seedParticipants))
		for _, p := range seedParticipants {
			if p.IsSelf {
				continue
			}
			raw := strings.TrimSpace(p.Raw)
			if raw == "" {
				continue
			}
			if _, ok := seenExpected[raw]; !ok {
				seenExpected[raw] = struct{}{}
				expectedPeers = append(expectedPeers, raw)
			}
		}

		respPayload := map[string]any{
			"conversation_id": convoID,
			"name":            displayName,
			"source_platform": "sms",
			"is_group":        conv.GetIsGroupChat(),
		}
		if len(expectedPeers) > 0 {
			respPayload["expected_peers"] = expectedPeers
		}
		writeJSON(w, respPayload)
	})

	mux.HandleFunc("/api/mark-read", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		var req struct {
			ConversationID string `json:"conversation_id"`
			// UpToMS leaves later messages unread. Only v2 can clear part of a count.
			UpToMS *int64 `json:"up_to_ms"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		if req.ConversationID == "" {
			httpError(w, "conversation_id is required", 400)
			return
		}
		var err error
		if req.UpToMS == nil {
			err = state.MarkConversationRead(req.ConversationID)
		} else if v2, ok := state.(v2ConversationState); ok {
			err = v2.MarkConversationReadUpTo(req.ConversationID, *req.UpToMS)
		} else {
			httpError(w, "up_to_ms needs the newer message store", http.StatusConflict)
			return
		}
		if err != nil {
			conversationStateError(w, "mark read", err, 500)
			return
		}
		// The legacy mirror is the legacy-primary dual-write seam, like the
		// /api/v1 send split on V2Primary. On v2-primary the line above wrote v2.
		if opts.V2 != nil && !opts.V2Primary {
			nowMS := time.Now().UnixMilli()
			if err := mirrorV2ReadCursor(r.Context(), store, opts.V2.V2Store, req.ConversationID, nowMS); err != nil {
				logger.Warn().
					Err(err).
					Str("conv_id", req.ConversationID).
					Msg("Failed to mirror legacy read cursor into v2 store")
			}
		}
		publishConversations()
		writeJSON(w, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("/api/read-receipts", receiptDispatcher.handleReadReceipts)

	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			snap, err := projectReadReceiptSnapshot()
			if err != nil {
				httpError(w, "load read receipt settings: "+err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, map[string]any{
				"read_receipts": snap,
			})
		case http.MethodPost:
			if opts.ReadReceiptSettings == nil {
				httpError(w, "read receipt settings unavailable", http.StatusServiceUnavailable)
				return
			}
			var req struct {
				ReadReceipts *struct {
					GlobalDefault  *bool  `json:"global_default"`
					ConversationID string `json:"conversation_id"`
					Mode           string `json:"mode"`
				} `json:"read_receipts"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
				return
			}
			if req.ReadReceipts == nil {
				httpError(w, "read_receipts is required", http.StatusBadRequest)
				return
			}
			convID := strings.TrimSpace(req.ReadReceipts.ConversationID)
			if req.ReadReceipts.GlobalDefault == nil && convID == "" {
				httpError(w, "read_receipts.global_default or read_receipts.conversation_id is required", http.StatusBadRequest)
				return
			}

			var convPlatform, convAccountID, convRemoteID string
			convMode := strings.TrimSpace(req.ReadReceipts.Mode)
			if convID != "" {
				if convMode != ReadReceiptModeDefault && convMode != ReadReceiptModeOn && convMode != ReadReceiptModeOff {
					httpError(w, "read_receipts.mode must be 'default', 'on', or 'off'", http.StatusBadRequest)
					return
				}
				var err error
				convPlatform, convAccountID, convRemoteID, err = receiptDispatcher.loadConversationMeta(r.Context(), convID)
				if err != nil {
					if errors.Is(err, sqlite.ErrNotFound) || errors.Is(err, db.ErrMessageNotFound) {
						httpError(w, "conversation not found", http.StatusNotFound)
						return
					}
					httpError(w, "load conversation: "+err.Error(), http.StatusInternalServerError)
					return
				}
				if convPlatform != "whatsapp" && convPlatform != "signal" {
					httpError(w, "per-chat read receipt overrides are not supported for this platform", http.StatusBadRequest)
					return
				}
			}

			settingsMu.Lock()
			var err, peerLookupErr error
			var globalUpdated, pausedGlobalTemporarily, pausedConvTemporarily, peerLookupUnchanged bool
			if req.ReadReceipts.GlobalDefault != nil {
				before := opts.ReadReceiptSettings.Snapshot()
				var globalSnap ReadReceiptSettingsSnapshot
				globalSnap, err = opts.ReadReceiptSettings.SetGlobalDefault(*req.ReadReceipts.GlobalDefault)
				globalUpdated = err == nil
				pausedGlobalTemporarily = err != nil && !*req.ReadReceipts.GlobalDefault && globalSnap.GlobalDefault != before.GlobalDefault
			}
			if err == nil && convID != "" {
				remoteIDs, expandErr := peerLookup.expand(convPlatform, convAccountID, convRemoteID)
				if expandErr != nil {
					if convMode == ReadReceiptModeOff {
						peerLookupErr = expandErr
						err = opts.ReadReceiptSettings.SetConversationOverrideForPeers(convPlatform, []string{convRemoteID}, convMode)
						pausedConvTemporarily = err != nil
					} else {
						err = fmt.Errorf("check linked chats: %w", expandErr)
						peerLookupUnchanged = !globalUpdated && !pausedGlobalTemporarily
					}
				} else {
					err = opts.ReadReceiptSettings.SetConversationOverrideForPeers(convPlatform, remoteIDs, convMode)
					pausedConvTemporarily = err != nil && convMode == ReadReceiptModeOff
				}
			}
			snap, projErr := projectReadReceiptSnapshot()
			if projErr == nil && (err == nil || globalUpdated || pausedGlobalTemporarily || pausedConvTemporarily) {
				publishSettings(snap)
			}
			settingsMu.Unlock()

			if err != nil {
				if pausedGlobalTemporarily {
					httpError(w, "Read receipts paused for now, but saving failed so they may turn back on after restart: "+err.Error(), http.StatusInternalServerError)
					return
				}
				if pausedConvTemporarily {
					httpError(w, "Read receipts paused for this chat for now, but saving failed so it may reset after restart: "+err.Error(), http.StatusInternalServerError)
					return
				}
				status := http.StatusInternalServerError
				if peerLookupUnchanged {
					status = http.StatusServiceUnavailable
				}
				httpError(w, "save read receipt settings: "+err.Error(), status)
				return
			}
			if projErr != nil {
				httpError(w, "load read receipt settings: "+projErr.Error(), http.StatusInternalServerError)
				return
			}
			resp := map[string]any{
				"read_receipts": snap,
			}
			if peerLookupErr != nil {
				resp["warning"] = "Read receipts set to Always off for this chat, but the linked chat couldn't be checked."
			}
			writeJSON(w, resp)
		default:
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/api/drafts", func(w http.ResponseWriter, r *http.Request) {
		conversationID := r.URL.Query().Get("conversation_id")
		if conversationID == "" {
			httpError(w, "conversation_id is required", 400)
			return
		}
		drafts, err := store.ListDrafts(conversationID)
		if err != nil {
			httpError(w, "list drafts: "+err.Error(), 500)
			return
		}
		if drafts == nil {
			drafts = []*db.Draft{}
		}
		writeJSON(w, drafts)
	})

	mux.HandleFunc("/api/drafts/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		var req struct {
			DraftID    string `json:"draft_id"`
			Body       string `json:"body"`
			Recipients string `json:"expected_recipients"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		if req.DraftID == "" || req.Body == "" {
			httpError(w, "draft_id and body are required", 400)
			return
		}
		if opts.V2Primary {
			if convID, ok := v1.sendDraft(w, r, req.DraftID, req.Body, req.Recipients); ok {
				publishMessages(convID)
				publishDrafts(convID)
				publishConversations()
			}
			return
		}

		// Look up the draft to get conversation_id
		draft, err := store.GetDraft(req.DraftID)
		if err != nil {
			httpError(w, "get draft: "+err.Error(), 500)
			return
		}
		if draft == nil {
			httpError(w, "draft not found", 404)
			return
		}
		if isWhatsAppConversation(draft.ConversationID) {
			msg, _, err := sendWhatsAppText(draft.ConversationID, req.Body, "", req.DraftID, "")
			switch {
			case errors.Is(err, errWhatsAppTextUnavailable):
				httpError(w, err.Error(), 501)
				return
			case errors.Is(err, errWhatsAppLocalStore):
				httpError(w, "message sent remotely but failed to update local store: "+err.Error(), 500)
				return
			case err != nil:
				httpError(w, err.Error(), 502)
				return
			}
			publishMessages(draft.ConversationID)
			publishDrafts(draft.ConversationID)
			publishConversations()
			writeJSON(w, map[string]any{
				"message_id": msg.MessageID,
				"status":     "SUCCESS",
				"success":    true,
			})
			return
		}
		if isSignalConversation(draft.ConversationID) {
			msg, err := sendSignalText(draft.ConversationID, req.Body, "", req.DraftID)
			switch {
			case errors.Is(err, errSignalTextUnavailable):
				httpError(w, err.Error(), 501)
				return
			case errors.Is(err, errSignalLocalStore):
				httpError(w, "message sent remotely but failed to update local store: "+err.Error(), 500)
				return
			case err != nil:
				httpError(w, err.Error(), 502)
				return
			}
			publishMessages(draft.ConversationID)
			publishDrafts(draft.ConversationID)
			publishConversations()
			writeJSON(w, map[string]any{
				"message_id": msg.MessageID,
				"status":     "SUCCESS",
				"success":    true,
			})
			return
		}
		cli := getClient()
		if cli == nil {
			httpError(w, app.ErrNotConnected, 503)
			return
		}

		// Perform read-only SIM lookup before taking the durable draft claim so
		// a daemon exit during lookup cannot leave a stranded "sending" claim
		// returning 409 indefinitely.
		conv, err := cli.GM.GetConversation(r.Context(), draft.ConversationID)
		if err != nil {
			if !markGoogleAuthExpired(err) {
				recordGoogleSendError(err)
			}
			httpError(w, googleAPIErrorMessage("get conversation", err), 502)
			return
		}

		myParticipantID, simPayload := app.ExtractSIMAndParticipant(conv)

		// Use a stable tmp_-prefixed message ID independent of the internal
		// claim namespace ("internal/draft/...", which caller-supplied
		// /api/send idempotency keys cannot enter because '/' is rejected by
		// normalizeSendIdempotencyKey) so incremental polling prunes the
		// placeholder once Google's canonical echo arrives.
		logger.Info().
			Str("conv_id", draft.ConversationID).
			Str("draft_id", req.DraftID).
			Msg("Sending draft message")

		if err := r.Context().Err(); err != nil {
			httpError(w, "request canceled before send", 499)
			return
		}

		// Claim the draft immediately before dispatch so a retry while a
		// detached send is in flight (or after an ambiguous timeout) gets
		// 409 Conflict instead of sending twice.
		draftSendKey := "internal/draft/" + req.DraftID
		proceed, handled := claimIdempotentSend(w, draftSendKey, draft.ConversationID, 0)
		if !handled || !proceed {
			return
		}
		// Finish a committed draft send under a bounded detached context so a
		// browser disconnect after relay acceptance still deletes the draft and
		// records the outgoing message instead of leaving the draft retryable.
		dispatch, resp, err := app.DispatchGoogleWithTmpAlias(store, logger, draft.ConversationID, "", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
			payload := app.BuildSendPayloadWithTmpID(draft.ConversationID, req.Body, "", myParticipantID, simPayload, wireTmpID)
			sendCtx, cancelSend := context.WithTimeout(context.WithoutCancel(r.Context()), client.WholeCallTimeout)
			defer cancelSend()
			return cli.GM.SendMessage(sendCtx, payload)
		})
		if err != nil {
			if app.IsGooglePreDispatchError(err) {
				releaseIdempotentSend(draftSendKey)
				httpError(w, "failed to prepare message send: "+err.Error(), 500)
				return
			}
			authExpired := markGoogleAuthExpired(err)
			if !authExpired {
				recordGoogleSendError(err)
			}
			if authExpired {
				releaseIdempotentSend(draftSendKey)
			} else {
				completeIdempotentSend(draftSendKey, dispatch.LocalMessageID, db.OutgoingSendStatusFailed)
			}
			httpError(w, googleAPIErrorMessage("send message", err), 502)
			return
		}
		success := resp.GetStatus() == gmproto.SendMessageResponse_SUCCESS
		if !success {
			now := time.Now().UnixMilli()
			_ = recordOutgoingMessage(&db.Message{
				MessageID:      dispatch.LocalMessageID,
				ConversationID: draft.ConversationID,
				Body:           req.Body,
				IsFromMe:       true,
				TimestampMS:    now,
				Status:         "OUTGOING_FAILED:" + resp.GetStatus().String(),
			}, "")
			publishMessages(draft.ConversationID)
			publishConversations()
			if googlePhoneResponding() {
				recordGoogleSend(false)
			}
			// Confirmed phone rejection means non-delivery is certain: release
			// the claim so the user can retry after resolving the rejection.
			releaseIdempotentSend(draftSendKey)
			httpError(w, googleSendRejectedMessage(resp.GetStatus().String(), googlePhoneResponding()), 502)
			return
		}
		recordGoogleSend(true)
		now := time.Now().UnixMilli()
		resolvedMsgID, err := recordOutgoingMessageResolved(&db.Message{
			MessageID:      dispatch.LocalMessageID,
			ConversationID: draft.ConversationID,
			Body:           req.Body,
			IsFromMe:       true,
			TimestampMS:    now,
			Status:         "OUTGOING_SENDING",
		}, dispatch.WireTmpID, req.DraftID)
		if err != nil {
			completeIdempotentSend(draftSendKey, dispatch.LocalMessageID, db.OutgoingSendStatusLocalStoreFailed)
			httpError(w, "message sent remotely but failed to update local store: "+err.Error(), 500)
			return
		}
		completeIdempotentSend(draftSendKey, resolvedMsgID, db.OutgoingSendStatusSent)
		publishMessages(draft.ConversationID)
		publishDrafts(draft.ConversationID)
		publishConversations()
		writeJSON(w, map[string]any{
			"message_id": resolvedMsgID,
			"status":     resp.GetStatus().String(),
			"success":    success,
		})
	})

	mux.HandleFunc("/api/drafts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			httpError(w, "method not allowed", 405)
			return
		}
		draftID := strings.TrimPrefix(r.URL.Path, "/api/drafts/")
		if draftID == "" {
			httpError(w, "draft_id required", 400)
			return
		}
		draft, err := store.GetDraft(draftID)
		if err != nil {
			httpError(w, "get draft: "+err.Error(), 500)
			return
		}
		if err := store.DeleteDraft(draftID); err != nil {
			httpError(w, "delete draft: "+err.Error(), 500)
			return
		}
		if draft != nil {
			publishDrafts(draft.ConversationID)
			publishMessages(draft.ConversationID)
		}
		writeJSON(w, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("/api/stats/", func(w http.ResponseWriter, r *http.Request) {
		if opts.V2Primary {
			httpError(w, "stats are unavailable in v2-primary mode", 409)
			return
		}
		convID := strings.TrimPrefix(r.URL.Path, "/api/stats/")
		if convID == "" {
			httpError(w, "conversation_id required", 400)
			return
		}
		msgs, err := store.GetMessagesByConversation(convID, 100000)
		if err != nil {
			httpError(w, "get messages: "+err.Error(), 500)
			return
		}
		if len(msgs) == 0 {
			httpError(w, "no messages found", 404)
			return
		}
		stats := story.ComputeStats(msgs, nil)
		writeJSON(w, stats)
	})

	mux.HandleFunc("/api/story/", func(w http.ResponseWriter, r *http.Request) {
		if opts.V2Primary {
			httpError(w, "story generation is unavailable in v2-primary mode", 409)
			return
		}
		convID := strings.TrimPrefix(r.URL.Path, "/api/story/")
		if convID == "" {
			httpError(w, "conversation_id required", 400)
			return
		}
		msgs, err := store.GetMessagesByConversation(convID, 100000)
		if err != nil {
			httpError(w, "get messages: "+err.Error(), 500)
			return
		}
		if len(msgs) == 0 {
			httpError(w, "no messages found", 404)
			return
		}
		// Prefer the API key from a header — secrets in query strings leak into
		// logs, history, and proxies. The query param is kept only as a
		// deprecated fallback for existing callers.
		apiKey := strings.TrimSpace(r.Header.Get("X-Anthropic-Api-Key"))
		if apiKey == "" {
			apiKey = r.URL.Query().Get("api_key")
		}
		style := r.URL.Query().Get("style")
		s, err := story.Generate(msgs, story.GenerateConfig{
			Style:             style,
			APIKey:            apiKey,
			MaxSampleMessages: 200,
		})
		if err != nil {
			httpError(w, "generate story: "+err.Error(), 500)
			return
		}
		writeJSON(w, s)
	})

	mux.HandleFunc("/api/backfill", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		since, windowed, err := parseBackfillSince(r, time.Now())
		if err != nil {
			httpError(w, err.Error(), 400)
			return
		}
		if windowed {
			if opts.StartWindowBackfill == nil {
				httpError(w, "window backfill not available", 501)
				return
			}
			if !opts.StartWindowBackfill(since) {
				httpError(w, "a sync is already running — try again in a moment", 409)
				return
			}
			writeJSON(w, map[string]string{"status": "started", "since": since.Format(time.RFC3339)})
			return
		}
		if opts.StartDeepBackfill != nil {
			if !opts.StartDeepBackfill() {
				// Could be a deep backfill OR the shallow startup catch-up
				// holding the shared guard — keep the message generic and
				// consistent with /api/backfill/status (which now reports
				// running=true in both cases).
				httpError(w, "a sync is already running — try again in a moment", 409)
				return
			}
			writeJSON(w, map[string]string{"status": "started"})
		} else {
			httpError(w, "deep backfill not available", 501)
		}
	})

	mux.HandleFunc("/api/backfill/status", func(w http.ResponseWriter, r *http.Request) {
		if opts.BackfillStatus != nil {
			writeJSON(w, opts.BackfillStatus())
		} else {
			writeJSON(w, map[string]any{
				"running": false,
				"phase":   "idle",
			})
		}
	})

	mux.HandleFunc("/api/backfill/phone", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		var req struct {
			PhoneNumber string `json:"phone_number"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		if req.PhoneNumber == "" {
			httpError(w, "phone_number is required", 400)
			return
		}
		if opts.BackfillPhone == nil {
			httpError(w, "phone backfill not available", 501)
			return
		}
		if err := opts.BackfillPhone(req.PhoneNumber); err != nil {
			markGoogleAuthExpired(err)
			httpError(w, googleAPIErrorMessage("backfill phone", err), 502)
			return
		}
		publishConversations()
		publishMessages("")
		writeJSON(w, map[string]string{"status": "ok"})
	})

	// /healthz is liveness only: it answers without the control token and
	// says nothing beyond "a daemon is listening", which a 401 already says.
	// Supervisors (the Docker healthcheck) probe it; anything that needs
	// state reads /api/status with the token.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "ok\n")
	})

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		payload := statusPayload(currentConnected())
		if opts.Auth != nil {
			payload["auth"] = opts.Auth.Status()
		}
		writeJSON(w, payload)
	})

	mux.HandleFunc("/api/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		payload, err := diagnosticsPayload()
		if err != nil {
			httpError(w, "could not prepare diagnostics", http.StatusInternalServerError)
			return
		}
		writeJSON(w, payload)
	})

	mux.HandleFunc("/api/google/reconnect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.ReconnectGoogle == nil {
			httpError(w, "google reconnect unavailable", 501)
			return
		}
		if err := opts.ReconnectGoogle(); err != nil {
			markGoogleAuthExpired(err)
			httpError(w, googleAPIErrorMessage("reconnect google messages", err), 502)
			return
		}
		publishStatus(currentConnected())
		writeJSON(w, statusPayload(currentConnected()))
	})

	mux.HandleFunc("/api/whatsapp/status", func(w http.ResponseWriter, r *http.Request) {
		if opts.WhatsAppStatus == nil {
			httpError(w, "whatsapp live bridge not available", 404)
			return
		}
		writeJSON(w, opts.WhatsAppStatus())
	})

	mux.HandleFunc("/api/signal/status", func(w http.ResponseWriter, r *http.Request) {
		if opts.SignalStatus == nil {
			httpError(w, "signal live bridge not available", 404)
			return
		}
		writeJSON(w, opts.SignalStatus())
	})

	mux.HandleFunc("/api/signal/connect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.ConnectSignal == nil || opts.SignalStatus == nil {
			httpError(w, "signal live bridge not available", 404)
			return
		}
		if err := opts.ConnectSignal(); err != nil {
			httpError(w, "connect signal: "+err.Error(), 502)
			return
		}
		publishStatus(currentConnected())
		writeJSON(w, opts.SignalStatus())
	})

	mux.HandleFunc("/api/signal/recovery/replay", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.ReplaySignalRecovery == nil || opts.SignalStatus == nil {
			httpError(w, "signal recovery replay not available", 404)
			return
		}
		if err := opts.ReplaySignalRecovery(); err != nil {
			httpError(w, "replay signal recovery: "+err.Error(), 502)
			return
		}
		writeJSON(w, opts.SignalStatus())
	})

	mux.HandleFunc("/api/signal/qr", func(w http.ResponseWriter, r *http.Request) {
		if opts.SignalQRCode == nil {
			httpError(w, "signal qr not available", 404)
			return
		}
		qrPayload, err := opts.SignalQRCode()
		if err != nil {
			httpError(w, err.Error(), 404)
			return
		}
		writeJSON(w, qrPayload)
	})

	mux.HandleFunc("/api/signal/unpair", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.UnpairSignal == nil || opts.SignalStatus == nil {
			httpError(w, "signal live bridge not available", 404)
			return
		}
		if err := opts.UnpairSignal(); err != nil {
			httpError(w, "unpair signal: "+err.Error(), 500)
			return
		}
		publishStatus(currentConnected())
		writeJSON(w, opts.SignalStatus())
	})

	mux.HandleFunc("/api/whatsapp/connect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.ConnectWhatsApp == nil || opts.WhatsAppStatus == nil {
			httpError(w, "whatsapp live bridge not available", 404)
			return
		}
		if err := opts.ConnectWhatsApp(); err != nil {
			httpError(w, "connect whatsapp: "+err.Error(), 502)
			return
		}
		publishStatus(currentConnected())
		writeJSON(w, opts.WhatsAppStatus())
	})

	mux.HandleFunc("/api/whatsapp/pair-code", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.PairWhatsAppPhone == nil || opts.WhatsAppStatus == nil {
			httpError(w, "whatsapp live bridge not available", 404)
			return
		}
		var body struct {
			Phone string `json:"phone"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, "invalid request body", 400)
			return
		}
		phone := strings.TrimSpace(body.Phone)
		if phone == "" {
			httpError(w, "phone number is required (international format, e.g. +15551234567)", 400)
			return
		}
		code, err := opts.PairWhatsAppPhone(phone)
		if err != nil {
			httpError(w, "whatsapp pairing code: "+err.Error(), 502)
			return
		}
		publishStatus(currentConnected())
		writeJSON(w, map[string]any{"code": code, "status": opts.WhatsAppStatus()})
	})

	mux.HandleFunc("/api/whatsapp/qr", func(w http.ResponseWriter, r *http.Request) {
		if opts.WhatsAppQRCode == nil {
			httpError(w, "whatsapp qr not available", 404)
			return
		}
		qrPayload, err := opts.WhatsAppQRCode()
		if err != nil {
			httpError(w, err.Error(), 404)
			return
		}
		writeJSON(w, qrPayload)
	})

	mux.HandleFunc("/api/whatsapp/avatar", func(w http.ResponseWriter, r *http.Request) {
		if opts.WhatsAppAvatar == nil {
			httpError(w, "whatsapp avatar unavailable", 404)
			return
		}
		conversationID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
		if conversationID == "" {
			httpError(w, "query parameter 'conversation_id' is required", 400)
			return
		}
		data, mime, err := opts.WhatsAppAvatar(conversationID)
		if err != nil {
			switch {
			case errors.Is(err, whatsapplive.ErrProfilePhotoNotFound):
				httpError(w, "whatsapp avatar not found", 404)
			case strings.Contains(strings.ToLower(err.Error()), "not connected"):
				httpError(w, err.Error(), 503)
			default:
				httpError(w, "whatsapp avatar: "+err.Error(), 500)
			}
			return
		}
		if len(data) == 0 {
			httpError(w, "whatsapp avatar not found", 404)
			return
		}
		if strings.TrimSpace(mime) == "" {
			mime = "image/jpeg"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "private, max-age=1800")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/whatsapp/unpair", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.UnpairWhatsApp == nil || opts.WhatsAppStatus == nil {
			httpError(w, "whatsapp live bridge not available", 404)
			return
		}
		if err := opts.UnpairWhatsApp(); err != nil {
			httpError(w, "unpair whatsapp: "+err.Error(), 500)
			return
		}
		publishStatus(currentConnected())
		writeJSON(w, opts.WhatsAppStatus())
	})

	mux.HandleFunc("/api/whatsapp/leave-group", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.LeaveWhatsAppGroup == nil {
			httpError(w, "whatsapp group leave is not available", 404)
			return
		}
		var req struct {
			ConversationID string `json:"conversation_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid JSON: "+err.Error(), 400)
			return
		}
		req.ConversationID = strings.TrimSpace(req.ConversationID)
		if req.ConversationID == "" {
			httpError(w, "conversation_id is required", 400)
			return
		}
		convo, err := reads.GetConversation(req.ConversationID)
		if opts.V2Primary && errors.Is(err, sql.ErrNoRows) {
			httpError(w, "conversation not found", 404)
			return
		}
		if err != nil {
			httpError(w, "get conversation: "+err.Error(), 500)
			return
		}
		if convo == nil {
			httpError(w, "conversation not found", 404)
			return
		}
		if convo.SourcePlatform != "whatsapp" {
			httpError(w, "conversation is not a WhatsApp thread", 400)
			return
		}
		if !convo.IsGroup {
			httpError(w, "conversation is not a WhatsApp group", 400)
			return
		}
		groupID := convo.ConversationID
		if opts.V2Primary {
			row, err := opts.V2.V2Store.GetConversation(convo.ConversationID)
			if err != nil {
				httpError(w, "get conversation: "+err.Error(), 500)
				return
			}
			groupID = row.RemoteConversationID
			if !strings.HasPrefix(groupID, "whatsapp:") || !strings.HasSuffix(groupID, "@g.us") {
				httpError(w, "OpenMessage doesn't have this group's WhatsApp ID, so it can't leave it. Leave the group in WhatsApp instead.", http.StatusConflict)
				return
			}
		}
		if err := opts.LeaveWhatsAppGroup(groupID); err != nil {
			httpError(w, err.Error(), 502)
			return
		}
		answer := map[string]any{
			"success":         true,
			"conversation_id": convo.ConversationID,
		}
		if opts.V2Primary {
			// v2 keeps the chat, in Archive. The person has left by now, so a
			// failure still answers success: they would try to leave again.
			err := state.SetConversationTab(convo.ConversationID, db.TabArchive)
			answer["archived"] = err == nil
			if err != nil {
				logger.Warn().Err(err).Str("conv_id", convo.ConversationID).Msg("Left WhatsApp group, but failed to archive its chat")
			}
		}
		publishMessages(convo.ConversationID)
		publishDrafts(convo.ConversationID)
		publishConversations()
		writeJSON(w, answer)
	})

	mux.HandleFunc("/api/unpair", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", 405)
			return
		}
		if opts.Unpair != nil {
			if err := opts.Unpair(); err != nil {
				httpError(w, "unpair: "+err.Error(), 500)
				return
			}
		}
		publishStatus(false)
		writeJSON(w, map[string]string{"status": "ok"})
	})

	// Serve embedded static files at root
	staticContent, err := fs.Sub(staticFS, "static")
	if err != nil {
		logger.Fatal().Err(err).Msg("Failed to create static sub-filesystem")
	}
	staticHandler := http.FileServer(http.FS(staticContent))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/share-target":
			target := "/"
			if r.Method == http.MethodPost {
				target = "/?share_error=1"
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		case "/manifest.webmanifest":
			w.Header().Set("Content-Type", "application/manifest+json")
			w.Header().Set("Cache-Control", "no-cache")
		case "/sw.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
		default:
			if strings.HasSuffix(r.URL.Path, ".png") {
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Cache-Control", "public, max-age=31536000")
			}
		}
		staticHandler.ServeHTTP(w, r)
	}))

	// Wrap the mux to intercept MCP requests before the mux's catch-all.
	var handler http.Handler = mux
	if mcpHandler != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/") {
				mcpHandler.ServeHTTP(w, r)
				return
			}
			mux.ServeHTTP(w, r)
		})
	}

	// Guard local control surfaces against cross-origin / DNS-rebinding abuse. The server
	// binds to 127.0.0.1, but that does NOT stop a malicious web page the user
	// visits from talking to http://127.0.0.1:<port>/api/... or /mcp/... .
	// Requiring a loopback Host and, when present, a same-origin loopback
	// Origin/Referer closes that vector without affecting native app requests.
	if opts.Auth != nil {
		handler = opts.Auth.Handler(handler)
	}
	return ProtectLocalControl(handler)
}

// ProtectLocalControl rejects cross-origin browser access to local control
// surfaces such as /api/* and /mcp/*.
func ProtectLocalControl(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isProtectedLocalPath(r.URL.Path) && !isLocalControlRequest(r) {
			httpError(w, "forbidden: API requests must originate from the local OpenMessage app", http.StatusForbidden)
			return
		}
		setSecurityHeaders(w)
		if isProtectedLocalPath(r.URL.Path) {
			w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		}
		handler.ServeHTTP(w, r)
	})
}

func isProtectedLocalPath(path string) bool {
	return strings.HasPrefix(path, "/api/") || path == "/mcp" || strings.HasPrefix(path, "/mcp/")
}

// setSecurityHeaders adds defense-in-depth headers. script-src allows only
// same-origin files and the UI's inline scripts, by hash (see csp.go): the
// UI attaches every event handler from script, so injected markup cannot run
// code even if an escaping bug lets it in. The rest of the policy contains a
// missed sink's blast radius: fetches, images and media can't reach
// non-loopback origins, so message history can't be exfiltrated to an
// attacker host. Fonts are the one external dependency. style-src keeps
// 'unsafe-inline' for the UI's style attributes; styles cannot run script.
func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; "+
			scriptSrcDirective+"; "+
			"script-src-attr 'none'; "+
			"worker-src 'self'; "+
			"manifest-src 'self'; "+
			"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; "+
			"font-src 'self' https://fonts.gstatic.com; "+
			"img-src 'self' data: blob:; "+
			"media-src 'self' data: blob:; "+
			"connect-src 'self'; "+
			"frame-src 'self' blob:; "+
			"object-src 'none'; "+
			"base-uri 'self'; "+
			"form-action 'self'; "+
			"frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// isLoopbackHost reports whether a bare hostname refers to this machine's
// loopback interface.
func isLoopbackHost(hostname string) bool {
	switch strings.ToLower(strings.Trim(hostname, "[]")) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// isLocalControlRequest validates that a protected local request originates
// from OpenMessage itself rather than a cross-origin browser page: Host must
// be loopback, and Origin/Referer must be the same local scheme and port.
func isLocalControlRequest(r *http.Request) bool {
	reqOrigin, ok := localRequestOrigin(r)
	if !ok {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = r.Header.Get("Referer")
	}
	if origin == "" {
		return true
	}
	headerOrigin, ok := parseLocalOrigin(origin)
	return ok && headerOrigin == reqOrigin
}

type localOrigin struct {
	Scheme string
	Port   string
}

func localRequestOrigin(r *http.Request) (localOrigin, bool) {
	host, port, ok := splitHostPortDefault(r.Host, requestDefaultPort(r))
	// An absent Host header is treated as non-local: browsers always send
	// one, so an empty value only ever comes from a hand-rolled client —
	// which must not slip past the loopback check by omission.
	if !ok || host == "" || !isLoopbackHost(host) {
		return localOrigin{}, false
	}
	return localOrigin{Scheme: requestScheme(r), Port: port}, true
}

func parseLocalOrigin(raw string) (localOrigin, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return localOrigin{}, false
	}
	host, port, ok := splitHostPortDefault(u.Host, defaultPortForScheme(u.Scheme))
	if !ok || !isLoopbackHost(host) {
		return localOrigin{}, false
	}
	return localOrigin{Scheme: strings.ToLower(u.Scheme), Port: port}, true
}

func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func requestDefaultPort(r *http.Request) string {
	return defaultPortForScheme(requestScheme(r))
}

func defaultPortForScheme(scheme string) string {
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}

func splitHostPortDefault(hostport, defaultPort string) (string, string, bool) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", "", false
	}
	if host, port, err := net.SplitHostPort(hostport); err == nil {
		if port == "" {
			port = defaultPort
		}
		return host, port, true
	}
	u, err := url.Parse("//" + hostport)
	if err != nil || u.Hostname() == "" {
		return "", "", false
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	return u.Hostname(), port, true
}

// setPhoneProtocol labels a conversation that has no label with what the phone
// reports. A label from the chat's newest protocol notice stays: Google adds a
// notice each time a chat switches between RCS and Text, so the notice can be
// newer than the last report this process saw.
func (opts APIOptions) setPhoneProtocol(conv *db.Conversation) {
	if opts.GooglePhoneProtocol == nil || conv.DisplayProtocol != "" {
		return
	}
	if label := opts.GooglePhoneProtocol(conv); label != "" {
		conv.DisplayProtocol = label
	}
}

func mergeSearchResults(reads readsource.ReadSource, identityStore *db.Store, setPhoneProtocol func(*db.Conversation), msgs []*db.Message, convos []*db.Conversation, limit int) []SearchResult {
	results := make([]SearchResult, 0, limit)
	seen := make(map[string]struct{}, limit)
	var identityIndex map[string]unifiedConversationIdentity
	if identityStore != nil {
		identityIndex = loadUnifiedIdentityIndex(identityStore)
	}

	appendResult := func(result SearchResult) {
		if _, ok := seen[result.ConversationID]; ok {
			return
		}
		seen[result.ConversationID] = struct{}{}
		results = append(results, result)
	}

	for _, msg := range msgs {
		conv, err := reads.GetConversation(msg.ConversationID)
		if err != nil || conv == nil {
			continue
		}
		setPhoneProtocol(conv)
		appendResult(searchResultForConversation(conv, msg.TimestampMS, searchPreviewForMessage(msg), identityIndex))
	}

	for _, conv := range convos {
		if _, ok := seen[conv.ConversationID]; ok {
			continue
		}
		preview := ""
		msgs, err := reads.GetMessagesByConversation(conv.ConversationID, 1)
		if err == nil && len(msgs) > 0 {
			preview = searchPreviewForMessage(msgs[0])
		}
		setPhoneProtocol(conv)
		appendResult(searchResultForConversation(conv, conv.LastMessageTS, preview, identityIndex))
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].LastMessageTS != results[j].LastMessageTS {
			return results[i].LastMessageTS > results[j].LastMessageTS
		}
		return results[i].ConversationID < results[j].ConversationID
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results
}

type unifiedConversationIdentity struct {
	ID   string
	Name string
}

type unifiedIdentifier struct {
	Platform string `json:"platform"`
	Value    string `json:"value"`
}

type conversationParticipant struct {
	Name      string `json:"name"`
	Number    string `json:"number"`
	Phone     string `json:"phone"`
	Email     string `json:"email"`
	ID        string `json:"id"`
	IsMe      bool   `json:"is_me"`
	IsMeCamel bool   `json:"isMe"`
}

func enrichConversationPreviews(reads readsource.ReadSource, convos []*db.Conversation) error {
	ids := make([]string, 0, len(convos))
	for _, conv := range convos {
		if conv == nil {
			continue
		}
		ids = append(ids, conv.ConversationID)
	}
	previews, err := reads.LatestConversationPreviews(ids)
	if err != nil {
		return err
	}
	for _, conv := range convos {
		if conv == nil {
			continue
		}
		conv.LastMessagePreview = previews[conv.ConversationID]
	}
	return nil
}

func enrichUnifiedConversationIdentities(store *db.Store, convos []*db.Conversation) {
	identityIndex := loadUnifiedIdentityIndex(store)
	if len(identityIndex) == 0 {
		return
	}
	for _, conv := range convos {
		if identity, ok := unifiedIdentityForConversation(conv, identityIndex); ok {
			conv.UnifiedID = identity.ID
			conv.UnifiedName = identity.Name
		}
	}
}

func loadUnifiedIdentityIndex(store *db.Store) map[string]unifiedConversationIdentity {
	contacts, err := store.ListUnifiedContacts("", 10000)
	if err != nil || len(contacts) == 0 {
		return nil
	}
	index := make(map[string]unifiedConversationIdentity)
	for _, contact := range contacts {
		if contact == nil || strings.TrimSpace(contact.UnifiedID) == "" {
			continue
		}
		var identifiers []unifiedIdentifier
		if err := json.Unmarshal([]byte(contact.Identifiers), &identifiers); err != nil {
			continue
		}
		identity := unifiedConversationIdentity{
			ID:   strings.TrimSpace(contact.UnifiedID),
			Name: strings.TrimSpace(contact.DisplayName),
		}
		for _, identifier := range identifiers {
			key := unifiedIdentifierKey(identifier.Platform, identifier.Value)
			if key == "" {
				continue
			}
			index[key] = identity
		}
	}
	return index
}

func searchResultForConversation(conv *db.Conversation, timestamp int64, preview string, identityIndex map[string]unifiedConversationIdentity) SearchResult {
	result := SearchResult{
		ConversationID:   conv.ConversationID,
		Name:             conv.Name,
		IsGroup:          conv.IsGroup,
		Participants:     conv.Participants,
		LastMessageTS:    timestamp,
		UnreadCount:      conv.UnreadCount,
		SourcePlatform:   conv.SourcePlatform,
		DisplayProtocol:  conv.DisplayProtocol,
		IsFavorite:       conv.IsFavorite,
		NotificationMode: conv.NotificationMode,
		Tab:              conv.Tab,
		Preview:          preview,
		Recipients:       conv.Recipients,
	}
	if identity, ok := unifiedIdentityForConversation(conv, identityIndex); ok {
		result.UnifiedID = identity.ID
		result.UnifiedName = identity.Name
	}
	return result
}

func unifiedIdentityForConversation(conv *db.Conversation, identityIndex map[string]unifiedConversationIdentity) (unifiedConversationIdentity, bool) {
	if conv == nil || conv.IsGroup || len(identityIndex) == 0 {
		return unifiedConversationIdentity{}, false
	}
	participantID := primaryConversationParticipantID(conv)
	if participantID == "" {
		return unifiedConversationIdentity{}, false
	}
	identity, ok := identityIndex[unifiedIdentifierKey(conv.SourcePlatform, participantID)]
	return identity, ok
}

func primaryConversationParticipantID(conv *db.Conversation) string {
	if conv == nil || strings.TrimSpace(conv.Participants) == "" {
		return ""
	}
	var participants []conversationParticipant
	if err := json.Unmarshal([]byte(conv.Participants), &participants); err != nil {
		return ""
	}
	for _, participant := range participants {
		if participant.IsMe || participant.IsMeCamel {
			continue
		}
		if id := participantIdentifier(participant); id != "" {
			return id
		}
	}
	if len(participants) == 0 {
		return ""
	}
	return participantIdentifier(participants[0])
}

func participantIdentifier(participant conversationParticipant) string {
	for _, value := range []string{participant.Number, participant.Phone, participant.Email, participant.ID} {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func unifiedIdentifierKey(platform, value string) string {
	platform = strings.ToLower(strings.TrimSpace(platform))
	value = normalizeUnifiedIdentifier(value)
	if platform == "" || value == "" {
		return ""
	}
	return platform + "\x00" + value
}

func normalizeUnifiedIdentifier(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	digits := make([]byte, 0, len(value))
	phoneLike := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= '0' && c <= '9':
			digits = append(digits, c)
		case c == '+' || c == '(' || c == ')' || c == '-' || c == '.' || c == ' ':
		default:
			phoneLike = false
		}
	}
	if phoneLike && len(digits) >= 7 {
		return string(digits)
	}
	return value
}

func searchPreviewForMessage(msg *db.Message) string {
	if msg == nil {
		return ""
	}
	if msg.Body != "" {
		return msg.Body
	}
	if msg.MediaID != "" || msg.MimeType != "" {
		return "[Media]"
	}
	return ""
}

type personPayload struct {
	Key             string   `json:"key"`
	Name            string   `json:"name"`
	Numbers         []string `json:"numbers"`
	Platforms       []string `json:"platforms"`
	LastContactedTS int64    `json:"last_contacted_ts"`
	Tags            []string `json:"tags"`
	ReachOutDays    int      `json:"reach_out_days"`
	NextDueTS       int64    `json:"next_due_ts"`
	Overdue         bool     `json:"overdue"`
	MessageCount    int      `json:"message_count"`
	Summary         string   `json:"summary"`
	SummaryAt       int64    `json:"summary_at"`
	ConversationIDs []string `json:"conversation_ids"`
}

func buildPersonPayload(p *db.Person, meta *db.ContactMeta, now int64) *personPayload {
	pp := &personPayload{
		Key:             p.Key,
		Name:            p.Name,
		Numbers:         p.Numbers,
		Platforms:       p.Platforms,
		LastContactedTS: p.LastContactedTS,
		MessageCount:    p.MessageCount,
		Tags:            []string{},
		ConversationIDs: p.ConversationIDs,
	}
	if pp.ConversationIDs == nil {
		pp.ConversationIDs = []string{}
	}
	if pp.Numbers == nil {
		pp.Numbers = []string{}
	}
	if pp.Platforms == nil {
		pp.Platforms = []string{}
	}
	if meta != nil {
		if meta.Tags != nil {
			pp.Tags = meta.Tags
		}
		pp.ReachOutDays = meta.ReachOutDays
		if meta.ReachOutDays > 0 && p.LastContactedTS > 0 {
			pp.NextDueTS = p.LastContactedTS + int64(meta.ReachOutDays)*86400000
			pp.Overdue = now > pp.NextDueTS
		}
	}
	return pp
}

func scheduledID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "sched:" + hex.EncodeToString(b)
}

// parseV2MediaID accepts either a v2 message ID (its first attachment) or
// the media_id the read API reports for an attachment, v2msg:<message>:<n>.
func parseV2MediaID(raw string) (string, int64) {
	raw = strings.TrimSpace(raw)
	rest, ok := strings.CutPrefix(raw, "v2msg:")
	if !ok {
		return raw, 0
	}
	cut := strings.LastIndexByte(rest, ':')
	if cut <= 0 {
		return rest, 0
	}
	ordinal, err := strconv.ParseInt(rest[cut+1:], 10, 64)
	if err != nil || ordinal < 0 {
		return raw, 0
	}
	return rest[:cut], ordinal
}

func writeV2MessageMediaResponse(
	r *http.Request,
	w http.ResponseWriter,
	v2 *V2Options,
	messageID string,
	ordinal int64,
) error {
	ctx := r.Context()
	messages, err := sqlite.NewMessageRepository(v2.V2Store, time.Now)
	if err != nil {
		return err
	}
	message, err := messages.GetMessage(ctx, messageID)
	if err != nil {
		return err
	}
	descriptor, err := v2.Media.Resolve(ctx, media.DownloadCommand{
		AccountID: message.AccountID,
		MessageID: message.MessageID,
		Ordinal:   ordinal,
	})
	if err != nil {
		return err
	}
	reader, err := v2.Media.Open(descriptor.Ref)
	if err != nil {
		return err
	}
	defer reader.Close()
	writeDescriptorMediaResponse(w, r, reader, descriptor)
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeSSEEvent(w http.ResponseWriter, evt StreamEvent) error {
	// Bound writes so a half-open client cannot retain an event subscriber
	// until the operating system's TCP retransmit timeout expires.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	data, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, "event: "+evt.Type+"\n"); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "data: "); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	_, err = io.WriteString(w, "\n\n")
	return err
}

func httpError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func setMediaSecurityHeaders(
	w http.ResponseWriter,
	cacheControl string,
	contentType string,
	disposition media.Disposition,
	filename string,
) {
	safeType := media.NormalizeMIME(contentType)
	if safeType == "" || !media.IsPassiveInlineMIME(safeType) {
		safeType = "application/octet-stream"
		disposition = media.DispositionForcedDownload
	} else if disposition != media.DispositionInline {
		disposition = media.DispositionForcedDownload
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Content-Type", safeType)
	w.Header().Set(
		"Content-Disposition",
		string(disposition)+`; filename="`+media.SanitizeFilename(filename)+`"`,
	)
}

var videoSlot sync.Mutex
var maxConvertedVideoBytes int64 = 400 << 20
var videoTimeout = func(size int64) time.Duration {
	return min(15*time.Minute, max(2*time.Minute, time.Duration(size>>20)*5*time.Second))
}

// WaitForVideoConversion joins the request after serve cancels its base context.
func WaitForVideoConversion() {
	videoSlot.Lock()
	videoSlot.Unlock()
}

func convertVideo(w http.ResponseWriter, r *http.Request, src io.ReadSeeker) error {
	etag := w.Header().Get("ETag")
	w.Header().Del("ETag")
	w.Header().Del(importSHA256Header)
	w.Header().Del("Content-Disposition")
	w.Header().Set("Cache-Control", "no-store")
	whole := http.Header{"X-Media-Converted": {"h264"}}
	if etag != "" {
		// The browser may keep the whole result, but must ask before reusing it.
		// Change the ETag's suffix when the conversion changes.
		etag = strings.TrimSuffix(etag, `"`) + `-h264"`
		whole.Set("ETag", etag)
		whole.Set("Cache-Control", "private, no-cache")
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			maps.Copy(w.Header(), whole)
			w.Header().Del("Content-Type")
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
	}
	if !videoSlot.TryLock() {
		httpError(w, "another video is converting", 503)
		return nil
	}
	defer videoSlot.Unlock()
	size, endErr := src.Seek(0, io.SeekEnd)
	_, rewindErr := src.Seek(0, io.SeekStart)
	if err := errors.Join(r.Context().Err(), endErr, rewindErr); err != nil {
		return err
	}
	if size > 200<<20 {
		httpError(w, "video exceeds 200 MiB", 413)
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), videoTimeout(size))
	defer cancel()
	dir, err := os.MkdirTemp("", "openmessage-video-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	input, err := os.CreateTemp(dir, "input-*")
	if err != nil {
		return err
	}
	if err := copyContextN(ctx, input, src, size); err != nil {
		_ = input.Close()
		return err
	}
	if err := input.Close(); err != nil {
		return err
	}
	output, err := os.CreateTemp(dir, "output-*")
	if err != nil {
		return err
	}
	defer output.Close()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-y", "-v", "error", "-protocol_whitelist", "file",
		"-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,avi,asf,mpeg,mpegts,flv,ogg,hevc,h264,aac,mp3,wav",
		"-i", input.Name(), "-map", "0:V:0", "-map", "0:a:0?",
		"-vf", "scale=w='min(1920,iw)':h='min(1920,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-movflags", "+faststart", "-fs", strconv.FormatInt(maxConvertedVideoBytes, 10), "-f", "mp4", output.Name())
	runErr := cmd.Run()
	info, statErr := output.Stat()
	if statErr == nil && info.Size() >= maxConvertedVideoBytes {
		httpError(w, "converted video too large", 413)
		return nil
	}
	if err := errors.Join(runErr, statErr); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	setMediaSecurityHeaders(w, "no-store", "video/mp4", media.DispositionInline, "video.mp4")
	http.ServeContent(
		&status200HeaderWriter{ResponseWriter: w, header: whole},
		prepareMediaRangeRequest(r, output, info.Size()),
		"", time.Time{}, output,
	)
	return nil
}

type status200HeaderWriter struct {
	http.ResponseWriter
	header http.Header
	wrote  bool
}

func (w *status200HeaderWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		if code == http.StatusOK {
			maps.Copy(w.Header(), w.header)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *status200HeaderWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *status200HeaderWriter) ReadFrom(r io.Reader) (int64, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}

func (w *status200HeaderWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func copyContextN(ctx context.Context, dst io.Writer, src io.Reader, n int64) error {
	buf := make([]byte, 32*1024)
	var written int64
	emptyReads := 0
	for written < n {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := len(buf)
		if rem := n - written; rem < int64(chunk) {
			chunk = int(rem)
		}
		nr, readErr := src.Read(buf[:chunk])
		if nr > 0 {
			emptyReads = 0
			nw, writeErr := dst.Write(buf[:nr])
			written += int64(nw)
			if writeErr != nil {
				return writeErr
			}
			if nw != nr {
				return io.ErrShortWrite
			}
		} else if readErr == nil {
			emptyReads++
			if emptyReads >= 100 {
				return io.ErrNoProgress
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && written == n {
				return nil
			}
			return readErr
		}
	}
	return nil
}

func serveMediaReadSeeker(w http.ResponseWriter, r *http.Request, rs io.ReadSeeker, size int64) {
	if r == nil {
		w.Header().Set("Accept-Ranges", "bytes")
		if size >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		}
		_, _ = io.Copy(w, rs)
		return
	}
	if r.Method == http.MethodGet && r.Pattern == "/api/media/" && r.URL.Query().Get("compat") == "h264" &&
		strings.HasPrefix(w.Header().Get("Content-Type"), "video/") && !requestForcesDownload(r) {
		if err := convertVideo(w, r, rs); errors.Is(err, exec.ErrNotFound) {
			httpError(w, "ffmpeg unavailable", 501)
		} else if err != nil {
			zerolog.Ctx(r.Context()).Error().Err(err).Msg("Video conversion failed")
			httpError(w, "video conversion failed", 500)
		}
		return
	}
	req := prepareMediaRangeRequest(r, rs, size)
	http.ServeContent(w, req, "", time.Time{}, rs)
}

func prepareMediaRangeRequest(r *http.Request, rs io.ReadSeeker, size int64) *http.Request {
	if r.Method == http.MethodHead {
		if r.Header.Get("Range") == "" && len(r.Header.Values("Range")) == 0 {
			return r
		}
		req := *r
		req.Header = r.Header.Clone()
		req.Header.Del("Range")
		return &req
	}
	rangeHeader := r.Header.Get("Range")
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return r
	}
	parts := strings.Split(rangeHeader[len("bytes="):], ",")
	hasZeroSuffix := false
	for _, part := range parts {
		if isZeroSuffixRange(part) {
			hasZeroSuffix = true
			break
		}
	}
	if !hasZeroSuffix {
		return r
	}
	if size < 0 {
		if end, err := rs.Seek(0, io.SeekEnd); err == nil {
			size = end
			_, _ = rs.Seek(0, io.SeekStart)
		}
	}
	if size < 0 {
		return r
	}
	unsatisfiable := strconv.FormatInt(size, 10) + "-"
	for i, part := range parts {
		if isZeroSuffixRange(part) {
			parts[i] = unsatisfiable
		}
	}
	req := *r
	req.Header = r.Header.Clone()
	req.Header.Set("Range", "bytes="+strings.Join(parts, ","))
	return &req
}

func isZeroSuffixRange(part string) bool {
	trimmed := strings.Trim(part, " \t")
	if len(trimmed) < 2 || trimmed[0] != '-' {
		return false
	}
	for i := 1; i < len(trimmed); i++ {
		if trimmed[i] != '0' {
			return false
		}
	}
	return true
}

func requestForcesDownload(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	v := strings.TrimSpace(r.URL.Query().Get("download"))
	return v == "1" || strings.EqualFold(v, "true")
}

func extensionForMediaMIME(mimeType string) string {
	switch media.NormalizeMIME(mimeType) {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/heic":
		return ".heic"
	case "image/heif":
		return ".heif"
	case "image/avif":
		return ".avif"
	case "image/bmp":
		return ".bmp"
	case "image/tiff":
		return ".tiff"
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "video/webm":
		return ".webm"
	case "video/3gpp":
		return ".3gp"
	case "video/x-matroska":
		return ".mkv"
	case "audio/ogg":
		return ".ogg"
	case "audio/aac":
		return ".aac"
	case "audio/mp4", "audio/m4a":
		return ".m4a"
	case "audio/mpeg":
		return ".mp3"
	case "audio/amr":
		return ".amr"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	}
	m := media.NormalizeMIME(mimeType)
	switch {
	case strings.HasPrefix(m, "image/"):
		return ".img"
	case strings.HasPrefix(m, "video/"):
		return ".video"
	case strings.HasPrefix(m, "audio/"):
		return ".audio"
	case m == "application/pdf":
		return ".pdf"
	case m == "text/plain":
		return ".txt"
	default:
		return ""
	}
}

func defaultDownloadFilename(contentType string) string {
	m := media.NormalizeMIME(contentType)
	if m == "" || !media.IsPassiveInlineMIME(m) {
		return ""
	}
	switch {
	case strings.HasPrefix(m, "image/"):
		return "image" + extensionForMediaMIME(m)
	case strings.HasPrefix(m, "video/"):
		return "video" + extensionForMediaMIME(m)
	case strings.HasPrefix(m, "audio/"):
		return "audio" + extensionForMediaMIME(m)
	case m == "application/pdf":
		return "document.pdf"
	case m == "text/plain":
		return "attachment.txt"
	default:
		return ""
	}
}

func resolveDownloadDisposition(
	r *http.Request,
	contentType string,
	disposition media.Disposition,
	filename string,
) (media.Disposition, string) {
	if !requestForcesDownload(r) {
		return disposition, filename
	}
	resolvedName := strings.TrimSpace(filename)
	if resolvedName == "" || resolvedName == "attachment" {
		if fallback := defaultDownloadFilename(contentType); fallback != "" {
			resolvedName = fallback
		}
	}
	return media.DispositionForcedDownload, resolvedName
}

// writeMediaResponse serves attachment bytes so a sender-controlled file cannot
// execute script on the API origin. Only a passive allowlist (image/audio/video/
// pdf/plain text, never SVG) is served inline with its real type; everything
// else — HTML, SVG, XML, unknown — is forced to an inert octet-stream download.
// nosniff, a sandbox CSP, and same-origin CORP apply to every media response as
// defense in depth. This is the single choke point for /api/media/ serving.
func writeMediaResponse(w http.ResponseWriter, r *http.Request, data []byte, filename, declaredMIME string) {
	filename = media.AttachmentFilename(filename, declaredMIME)
	contentType, disposition := media.ResolveServing(declaredMIME, data)
	disposition, filename = resolveDownloadDisposition(r, contentType, disposition, filename)
	setMediaSecurityHeaders(w, "private, max-age=86400", contentType, disposition, filename)
	serveMediaReadSeeker(w, r, bytes.NewReader(data), int64(len(data)))
}

// parseBoundedMultipartForm caps the request body before parsing a multipart
// upload, so an oversized POST cannot exhaust memory/disk/WAL before the
// attachment size is known (ParseMultipartForm's own argument only bounds the
// in-memory portion). It writes a 413/400 response and returns false on failure.
func parseBoundedMultipartForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpError(w, fmt.Sprintf("attachment too large (limit %d MB)", maxUploadBytes>>20), http.StatusRequestEntityTooLarge)
			return false
		}
		httpError(w, "invalid multipart form: "+err.Error(), 400)
		return false
	}
	return true
}

// readFormFile reads a named multipart file fully into memory, enforcing the
// body cap installed by parseBoundedMultipartForm (which callers must invoke
// first). It writes an error response and returns ok=false on failure.
func readFormFile(w http.ResponseWriter, r *http.Request, field string) (data []byte, filename, mime string, ok bool) {
	file, header, err := r.FormFile(field)
	if err != nil {
		httpError(w, "file is required: "+err.Error(), 400)
		return nil, "", "", false
	}
	defer file.Close()
	data, err = io.ReadAll(file)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpError(w, fmt.Sprintf("attachment too large (limit %d MB)", maxUploadBytes>>20), http.StatusRequestEntityTooLarge)
			return nil, "", "", false
		}
		httpError(w, "read file: "+err.Error(), 500)
		return nil, "", "", false
	}
	mime = header.Header.Get("Content-Type")
	if mime == "" {
		mime = "application/octet-stream"
	}
	return data, header.Filename, mime, true
}

// normalizeInternationalNumber validates a user-entered number for platforms
// that route by explicit E.164 identifier (WhatsApp JIDs, Signal accounts).
// Google Messages resolves local formats server-side; WhatsApp and Signal
// have no such resolution, so the country code must be explicit.
func normalizeInternationalNumber(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "+") {
		return "", errors.New("include the country code, e.g. +14155550105")
	}
	var digits strings.Builder
	for _, r := range trimmed[1:] {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return "", errors.New("that doesn't look like a phone number")
		}
	}
	number := digits.String()
	if len(number) < 8 || len(number) > 15 {
		return "", errors.New("include the country code, e.g. +14155550105")
	}
	return "+" + number, nil
}

// canonicalGoogleE164 validates an international E.164 number (7-15 digits
// after "+", covering ITU numbering plans such as Niue/Tokelau 7-digit numbers).
func canonicalGoogleE164(raw string) (string, bool) {
	return client.InternationalNumber(raw)
}

// canonicalGoogleSeedNumber accepts unambiguous canonical Google wire
// addresses (E.164 phone numbers, emails, or short codes <= 6 digits when no
// conflicting international FormattedNumber is present). Local-format phone
// strings lacking a country code (e.g. "555-0104" or a 4-digit national number
// alongside an E.164 FormattedNumber) return false so v2-primary fails closed.
func canonicalGoogleSeedNumber(raw string, allowShortCode bool) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if canonical, ok := canonicalGoogleE164(trimmed); ok {
		return canonical, true
	}
	if strings.Contains(trimmed, "@") {
		return strings.ToLower(trimmed), true
	}
	if allowShortCode {
		var digits strings.Builder
		allDigits := true
		for _, r := range trimmed {
			if r >= '0' && r <= '9' {
				digits.WriteRune(r)
			} else {
				allDigits = false
				break
			}
		}
		if allDigits && digits.Len() > 0 && digits.Len() <= 6 {
			return digits.String(), true
		}
	}
	return "", false
}

type localNewConversationTarget struct {
	convoID      string
	peerRaw      string
	lookupNumber string
	defaultName  string
	isGroup      bool
}

func resolveLocalNewConversationTarget(platform, rawRecipient string) (localNewConversationTarget, error) {
	raw := strings.TrimSpace(rawRecipient)
	if raw == "" {
		return localNewConversationTarget{}, errors.New("phone_number is required")
	}
	switch platform {
	case "whatsapp":
		stripped := strings.TrimSpace(strings.TrimPrefix(raw, "whatsapp:"))
		if stripped == "" {
			return localNewConversationTarget{}, errors.New("whatsapp recipient is required")
		}
		if strings.Contains(stripped, "@") {
			normalized := v2wire.NormalizeWhatsAppSeedPeer(stripped)
			if strings.HasPrefix(normalized, "+") {
				number, err := normalizeInternationalNumber(normalized)
				if err != nil {
					return localNewConversationTarget{}, err
				}
				jid := strings.TrimPrefix(number, "+") + "@s.whatsapp.net"
				return localNewConversationTarget{
					convoID:      "whatsapp:" + jid,
					peerRaw:      number,
					lookupNumber: number,
					defaultName:  number,
				}, nil
			}
			lower := strings.ToLower(normalized)
			if strings.HasSuffix(lower, "@g.us") {
				return localNewConversationTarget{
					convoID:     "whatsapp:" + lower,
					defaultName: lower,
					isGroup:     true,
				}, nil
			}
			if strings.HasSuffix(lower, "@lid") {
				return localNewConversationTarget{
					convoID:     "whatsapp:" + lower,
					peerRaw:     lower,
					defaultName: lower,
				}, nil
			}
			return localNewConversationTarget{}, fmt.Errorf("unsupported WhatsApp recipient %q", raw)
		}
		number, err := normalizeInternationalNumber(stripped)
		if err != nil {
			return localNewConversationTarget{}, err
		}
		jid := strings.TrimPrefix(number, "+") + "@s.whatsapp.net"
		return localNewConversationTarget{
			convoID:      "whatsapp:" + jid,
			peerRaw:      number,
			lookupNumber: number,
			defaultName:  number,
		}, nil
	case "signal":
		switch {
		case strings.HasPrefix(raw, "signal-group:"):
			groupID := strings.TrimSpace(strings.TrimPrefix(raw, "signal-group:"))
			if groupID == "" {
				return localNewConversationTarget{}, errors.New("signal group id is required")
			}
			return localNewConversationTarget{
				convoID:     "signal-group:" + groupID,
				defaultName: groupID,
				isGroup:     true,
			}, nil
		case strings.HasPrefix(raw, "group:"):
			groupID := strings.TrimSpace(strings.TrimPrefix(raw, "group:"))
			if groupID == "" {
				return localNewConversationTarget{}, errors.New("signal group id is required")
			}
			return localNewConversationTarget{
				convoID:     "signal-group:" + groupID,
				defaultName: groupID,
				isGroup:     true,
			}, nil
		}
		address := strings.TrimSpace(strings.TrimPrefix(raw, "signal:"))
		if address == "" {
			return localNewConversationTarget{}, errors.New("signal recipient is required")
		}
		if key, err := v2keys.IdentityKey("", "signal", address); err == nil && key.Kind == "signal_aci" {
			return localNewConversationTarget{
				convoID:     "signal:" + key.Canonical,
				peerRaw:     key.Canonical,
				defaultName: key.Canonical,
			}, nil
		}
		number, err := normalizeInternationalNumber(address)
		if err != nil {
			return localNewConversationTarget{}, err
		}
		return localNewConversationTarget{
			convoID:      "signal:" + number,
			peerRaw:      number,
			lookupNumber: number,
			defaultName:  number,
		}, nil
	default:
		return localNewConversationTarget{}, fmt.Errorf("unsupported platform: %s", platform)
	}
}

// contactNameForNumber resolves a display name for a number from the contacts
// table, falling back to names seen in conversation participants.
func contactNameForNumber(store *db.Store, number string) string {
	digits := strings.TrimPrefix(number, "+")
	pick := func(contacts []*db.Contact, err error) string {
		if err != nil {
			return ""
		}
		for _, c := range contacts {
			if c == nil {
				continue
			}
			name := strings.TrimSpace(c.Name)
			if name == "" || name == number || name == digits {
				continue
			}
			if _, numErr := normalizeInternationalNumber(name); numErr == nil {
				continue // a bare number posing as a name is not a name
			}
			return name
		}
		return ""
	}
	if name := pick(store.ListContacts(digits, 5)); name != "" {
		return name
	}
	return pick(store.ListContactsFromConversations(digits, 5))
}

func googleAPIErrorMessage(action string, err error) string {
	if app.IsGoogleAuthExpiredError(err) {
		return "Google Messages session expired; refreshing and reconnecting. Try again in a few seconds."
	}
	if isGoogleNetworkError(err) {
		return "Google Messages is offline. Check your internet connection, then try again."
	}
	if app.IsGoogleAccountSwitchError(err) {
		return "Google Messages on your phone switched to Google-account pairing and no longer answers this OpenMessage link. Re-pair OpenMessage, or switch the phone back to QR-code pairing."
	}
	return action + ": " + err.Error()
}

// googleSendRejectedMessage builds the user-facing error for a non-SUCCESS
// Google send. UNKNOWN is what a silently-unlinked linked device returns on
// every send, so the message points at re-pairing rather than leaving the
// user with a bare status code.
func googleSendRejectedMessage(status string, phoneResponding bool) string {
	return app.GoogleSendRejectedMessage(status, phoneResponding)
}

func isGoogleNetworkError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	needles := []string{
		"instantmessaging-pa.clients6.google.com",
		"google.internal.communications.instantmessaging",
		"no such host",
		"temporary failure in name resolution",
		"server misbehaving",
		"dial tcp",
		"lookup ",
		"network is unreachable",
		"no route to host",
		"i/o timeout",
		"context deadline exceeded",
		"client.timeout exceeded",
		"tls handshake timeout",
		"connection refused",
		"connection reset by peer",
		"google messages is offline",
		"not connected to google messages",
	}
	for _, needle := range needles {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

// normalizeContactKey returns a stable dedup key for a contact entry. We
// fold names case-insensitively and reduce phone numbers to digits-only so
// that "+1 (650) 555-0116", "16505550116", and "650-555-0116" all collide.
func normalizeContactKey(name, number string) string {
	digits := make([]byte, 0, len(number))
	for i := 0; i < len(number); i++ {
		c := number[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, c)
		}
	}
	return strings.ToLower(strings.TrimSpace(name)) + "|" + string(digits)
}

func queryInt(r *http.Request, key string, defaultVal int) int {
	s := r.URL.Query().Get(key)
	if s == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return defaultVal
	}
	return n
}

func queryInt64(r *http.Request, key string, defaultVal int64) int64 {
	s := r.URL.Query().Get(key)
	if s == "" {
		return defaultVal
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return defaultVal
	}
	return n
}

// queryIntClamped reads an int "limit"-style param and clamps it to [1, max],
// falling back to def for missing/non-positive values. SQLite treats LIMIT -1
// as "no limit", so an unclamped negative/zero limit would return the entire
// table — an unbounded-response/DoS vector.
func queryIntClamped(r *http.Request, key string, def, max int) int {
	n := queryInt(r, key, def)
	if n <= 0 {
		n = def
	}
	if n > max {
		n = max
	}
	return n
}

// staleDaysThreshold is how many whole days a platform's latest message may
// trail the newest message overall before it's flagged as not syncing.
const staleDaysThreshold = 3

// daysBehind returns how many whole days `older` trails `newer` (0 if not behind).
func daysBehind(older, newer int64) int {
	if older <= 0 || newer <= older {
		return 0
	}
	return int(time.UnixMilli(newer).Sub(time.UnixMilli(older)).Hours() / 24)
}

// projectionLagFloorMS is how far the active read source may trail the legacy
// store before the gap is worth reporting. Live ingest is a two-writer race
// (legacy path and v2 projection commit independently), so seconds of
// disagreement are normal; a real projection stall shows up as minutes.
const projectionLagFloorMS = int64(5 * 60 * 1000)

// platformLatestSource is implemented by read sources that report each
// platform's newest message times without counting every message (v2read).
type platformLatestSource interface {
	PlatformLatest() ([]db.PlatformLatest, error)
}

// platformLatest returns each stored platform's newest sent/received times.
// Freshness never reads the counts, so a v2 store answers with index seeks; the
// legacy store has no such method and still runs its GROUP BY.
func platformLatest(reads readsource.ReadSource) ([]db.PlatformLatest, error) {
	if source, ok := reads.(platformLatestSource); ok {
		return source.PlatformLatest()
	}
	stats, err := reads.PlatformStats()
	if err != nil {
		return nil, err
	}
	latest := make([]db.PlatformLatest, 0, len(stats))
	for _, st := range stats {
		latest = append(latest, db.PlatformLatest{
			Platform:     st.Platform,
			LatestMS:     st.LatestMS,
			LatestRecvMS: st.LatestRecvMS,
		})
	}
	return latest, nil
}

// addProjectionLag annotates each per-platform freshness entry with how far the
// active read source trails the legacy store, and stamps a top-level
// `projection_stalled` flag when any platform is behind. Only meaningful in
// v2-primary: there the API serves the v2 store while the legacy store keeps
// its own copy of the same live traffic, so comparing them detects a stalled
// ingest projection that per-platform freshness alone cannot see (#155).
//
// A nil legacy store, a non-v2-primary daemon, or reads that ARE the legacy
// store leave the payload untouched.
func addProjectionLag(
	out map[string]any,
	keyFor map[string]string,
	legacy *db.Store,
	reads readsource.ReadSource,
	v2Primary bool,
) {
	if !v2Primary || legacy == nil || out == nil {
		return
	}
	if sameSource, ok := reads.(*db.Store); ok && sameSource == legacy {
		return
	}
	legacyStats, err := legacy.PlatformStats()
	if err != nil {
		return
	}
	legacyLatest := map[string]int64{}
	legacyLatestRecv := map[string]int64{}
	for _, st := range legacyStats {
		key := keyFor[st.Platform]
		if key == "" {
			continue
		}
		if st.LatestMS > legacyLatest[key] {
			legacyLatest[key] = st.LatestMS
		}
		if st.LatestRecvMS > legacyLatestRecv[key] {
			legacyLatestRecv[key] = st.LatestRecvMS
		}
	}
	nowMS := time.Now().UnixMilli()
	stalled := false
	for key, latest := range legacyLatest {
		latestRecv := legacyLatestRecv[key]
		entry, ok := out[key].(map[string]any)
		if !ok {
			// The read source has no rows at all for a platform the legacy store
			// does have — the most severe form of the stall, so surface it rather
			// than dropping it.
			lag := latest
			if latestRecv > lag {
				lag = latestRecv
			}
			if lag > 0 {
				out[key] = map[string]any{
					"latest_ms":                 int64(0),
					"latest_received_ms":        int64(0),
					"behind_days":               0,
					"stale":                     false,
					"legacy_latest_ms":          latest,
					"legacy_latest_received_ms": latestRecv,
					"projection_lag_ms":         lag,
					"projection_stalled":        true,
				}
				stalled = true
			}
			continue
		}
		readsLatest, _ := entry["latest_ms"].(int64)
		readsLatestRecv, _ := entry["latest_received_ms"].(int64)
		lag := latest - readsLatest
		if lag < 0 {
			lag = 0
		}
		// Compare inbound recency independently so an outgoing or failed local
		// outbox message in v2 cannot mask a stalled inbound projection. When
		// v2 has outgoing rows but no inbound rows yet (readsLatestRecv == 0),
		// measure how long the legacy inbound message has gone unprojected
		// rather than subtracting the zero sentinel and reporting decades of lag.
		if latestRecv > 0 {
			var recvLag int64
			if readsLatestRecv > 0 {
				recvLag = latestRecv - readsLatestRecv
			} else {
				recvLag = nowMS - latestRecv
			}
			if recvLag < 0 {
				recvLag = 0
			}
			if recvLag > lag {
				lag = recvLag
			}
		}
		entry["legacy_latest_ms"] = latest
		entry["legacy_latest_received_ms"] = latestRecv
		entry["projection_lag_ms"] = lag
		entry["projection_stalled"] = lag > projectionLagFloorMS
		if lag > projectionLagFloorMS {
			stalled = true
		}
		out[key] = entry
	}
	out["projection_stalled"] = stalled
}

// staleReason names why a freshness entry is stale. "behind" (the platform
// trails the newest platform by staleDaysThreshold days) outranks "silent"
// (the platform's own silence outlasts its baseline): a platform that is days
// behind is usually logged out or unpaired, while a silent platform that is
// still the newest one usually means the phone stopped relaying.
func staleReason(behind, silent bool) string {
	switch {
	case behind:
		return "behind"
	case silent:
		return "silent"
	default:
		return ""
	}
}

// silenceBaselineCache keeps each platform's baseline event times keyed by
// the baseline window they cover. The window depends only on the local date
// of the last event, so a platform is re-judged every refresh, and two weeks of
// history are read at most once a day per platform. Rows that land inside an
// already-cached window later (a legacy backfill writes old timestamps) join
// the baseline when the window next moves.
type silenceBaselineCache map[string]silenceBaseline

type silenceBaseline struct {
	from   time.Time
	to     time.Time
	events []time.Time
}

// silenceQueryTimeout bounds the activity queries behind one status refresh.
const silenceQueryTimeout = 5 * time.Second

// addSilence annotates each per-platform freshness entry with a "silence"
// block judging how long the platform has delivered nothing against its own
// hour-of-day baseline (freshness.EvaluateSilence), folds a stall into
// "stale"/"stale_reason", and stamps a top-level "silence_stalled" that is
// true when some platform's stale_reason is "silent". A nil
// source leaves the payload untouched. When a query fails, the platform keeps
// the silence block from prev (the previous payload), marked
// "carried_over", so a failing query cannot clear a stall that is still
// going on.
func addSilence(
	out map[string]any,
	source freshness.ActivitySource,
	cache silenceBaselineCache,
	prev map[string]any,
	now time.Time,
	loc *time.Location,
) {
	if source == nil || out == nil {
		return
	}
	anyStalled := false
	apply := func(platform string, block map[string]any, stalled bool) {
		entry, ok := out[platform].(map[string]any)
		if !ok {
			entry = map[string]any{
				"latest_ms":          int64(0),
				"latest_received_ms": int64(0),
				"behind_days":        0,
				"stale":              false,
			}
		}
		// Only the relative rule's verdict carries over; "stale" alone can't
		// tell an entry made stale by the relative rule from one this function
		// already marked.
		behind := false
		if reason, ok := entry["stale_reason"].(string); ok {
			behind = reason == "behind"
		} else {
			behind, _ = entry["stale"].(bool)
		}
		entry["silence"] = block
		entry["stale"] = behind || stalled
		entry["stale_reason"] = staleReason(behind, stalled)
		out[platform] = entry
		// Only platforms whose stale reason ends up "silent" count: a
		// platform already "behind" (often unpaired or logged out for weeks)
		// would otherwise hold silence_stalled true forever.
		if entry["stale_reason"] == "silent" {
			anyStalled = true
		}
	}
	cfg := freshness.DefaultSilenceConfig
	// carry reuses the previous verdict for platform while its queries fail.
	// With a known last event it only does so within the same silence
	// episode: once a newer event has arrived, the old verdict (perhaps a
	// stall) no longer describes it. A verdict judged without a baseline is
	// never carried; it is cheap to judge again. The carried block's silence
	// length is brought up to now and the length rules are applied to it
	// again, so a failing query cannot hold a growing silence fresh.
	carry := func(platform string, last time.Time) bool {
		prevEntry, _ := prev[platform].(map[string]any)
		block, _ := prevEntry["silence"].(map[string]any)
		if block == nil || block["baseline_unavailable"] == true {
			return false
		}
		prevLast, ok := block["last_event_ms"].(int64)
		if !ok || (!last.IsZero() && prevLast != last.UnixMilli()) {
			return false
		}
		carried := make(map[string]any, len(block)+1)
		for key, value := range block {
			carried[key] = value
		}
		carried["carried_over"] = true
		silence := now.Sub(time.UnixMilli(prevLast))
		if silence < 0 {
			silence = 0
		}
		carried["silent_ms"] = silence.Milliseconds()
		stalled, _ := block["stalled"].(bool)
		if !stalled {
			// Re-apply the length rules to the longer silence, from the
			// baseline facts the block already holds.
			activeDays, _ := block["baseline_active_days"].(int)
			median, _ := block["baseline_median_daily_events"].(float64)
			busy := activeDays > 0 && activeDays >= cfg.MinBusyDays && median >= cfg.MinEventsPerActiveDay
			switch {
			case busy && cfg.MaxSilence > 0 && silence >= cfg.MaxSilence:
				stalled = true
				carried["rule"] = freshness.RuleMaxSilence
			case cfg.LongSilence > 0 && silence >= cfg.LongSilence:
				stalled = true
				carried["rule"] = freshness.RuleLongSilence
			}
			carried["stalled"] = stalled
		}
		apply(platform, carried, stalled)
		return true
	}

	judge := func(platform string, last time.Time, events []time.Time, baselineUnavailable bool) {
		verdict := freshness.EvaluateSilence(last, events, now, loc, cfg)
		// Judged without a baseline (baselineUnavailable), only the
		// LongSilence floor can fire. `openmessage status` renders its local
		// verdicts with the same SilenceBlock.
		block := freshness.SilenceBlock(source.Name(), verdict, cfg, baselineUnavailable)
		apply(platform, block, verdict.Stalled)
	}

	ctx, cancel := context.WithTimeout(context.Background(), silenceQueryTimeout)
	defer cancel()
	latest, err := source.Latest(ctx)
	if err != nil {
		for platform := range prev {
			if carry(platform, time.Time{}) {
				continue
			}
			// A verdict judged without a baseline is judged again from its
			// last event, so the LongSilence floor keeps working.
			prevEntry, _ := prev[platform].(map[string]any)
			block, _ := prevEntry["silence"].(map[string]any)
			if prevLast, ok := block["last_event_ms"].(int64); ok {
				judge(platform, time.UnixMilli(prevLast), nil, true)
			}
		}
		out["silence_stalled"] = anyStalled
		return
	}
	for platform, last := range latest {
		from, to := freshness.BaselineRange(last, loc, cfg)
		baseline, ok := cache[platform]
		if !ok || !baseline.from.Equal(from) || !baseline.to.Equal(to) {
			events, err := source.Between(ctx, platform, from, to)
			switch {
			case err == nil:
				baseline = silenceBaseline{from: from, to: to, events: events}
				if cache != nil {
					cache[platform] = baseline
				}
			case carry(platform, last):
				continue
			default:
				judge(platform, last, nil, true)
				continue
			}
		}
		judge(platform, last, baseline.events, false)
	}
	out["silence_stalled"] = anyStalled
}
