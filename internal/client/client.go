package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
)

// RequestTimeout bounds how long libgm waits for the phone to answer after
// Google's relay accepts a request (configured via gm.SetResponseHardTimeout).
// It stays well inside the outbox dispatcher's 60 s transport call bound
// (internal/messaging) and the Google supervisor's 75 s probe timeout so an
// unanswered GetConversation, MarkRead, SendMessage, SendReaction, or probe
// returns libgm.ErrPhoneNotResponding before the outer bound expires.
const RequestTimeout = 35 * time.Second

// WholeCallTimeout bounds a single adapter-managed libgm RPC (HTTP relay POST
// plus phone wait) via context.WithTimeout so even a slow relay POST followed
// by a silent phone still finishes strictly inside the outbox dispatcher's
// 60 s transport call bound with margin. Because WholeCallTimeout exceeds
// RequestTimeout, normal silent-phone calls hit libgm.ErrPhoneNotResponding
// naturally at RequestTimeout first.
const WholeCallTimeout = RequestTimeout + 10*time.Second

type Client struct {
	GM           *libgm.Client
	Logger       zerolog.Logger
	authObserver *authObserver
}

// ClientOptions configures optional callbacks and transport overrides for a session Client.
type ClientOptions struct {
	OnAuthExpired     func(error)
	TransportOverride func(exhttp.ClientSettings) http.RoundTripper
}

// httpSettings mirrors the fork's HTTP client timeouts: 2-minute whole-request
// timeout (GlobalTimeout, covering stalled response bodies), 10 s TCP dialer
// installed via WithDialTimeout, 10 s TLS handshake, 20 s response-header
// timeout, and 90 s idle connection timeout. libgm's NewClient derives its
// long-poll client with WithGlobalTimeout(30 * time.Minute).
var httpSettings = exhttp.ClientSettings{
	GlobalTimeout:         2 * time.Minute,
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 20 * time.Second,
	IdleConnTimeout:       90 * time.Second,
}.WithDialTimeout(10 * time.Second)

type authObserver struct {
	mu            sync.Mutex
	onAuthExpired func(error)
	triggered     bool
	inFlight      int
	idleCh        chan struct{}
	onDrainWait   func()
}

func (o *authObserver) setOnAuthExpired(fn func(error)) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.onAuthExpired = fn
	var waitCh chan struct{}
	var onDrainWait func()
	if fn == nil && o.inFlight > 0 {
		if o.idleCh == nil {
			o.idleCh = make(chan struct{})
		}
		waitCh = o.idleCh
		onDrainWait = o.onDrainWait
	}
	o.mu.Unlock()
	if waitCh != nil {
		if onDrainWait != nil {
			onDrainWait()
		}
		<-waitCh
	}
}

func (o *authObserver) notify(err error) {
	if o == nil || err == nil {
		return
	}
	o.mu.Lock()
	fn := o.onAuthExpired
	if fn == nil || o.triggered {
		o.mu.Unlock()
		return
	}
	o.triggered = true
	o.inFlight++
	o.mu.Unlock()
	go func() {
		defer func() {
			o.mu.Lock()
			o.inFlight--
			if o.inFlight == 0 && o.idleCh != nil {
				close(o.idleCh)
				o.idleCh = nil
			}
			o.mu.Unlock()
		}()
		fn(err)
	}()
}

type authObservingRoundTripper struct {
	base     http.RoundTripper
	observer *authObserver
}

func (t *authObservingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err == nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && isGoogleMessagesAuthRequest(req) {
		t.observer.notify(fmt.Errorf("google messages %s: HTTP 401 Unauthorized", req.URL.Path))
	}
	return resp, err
}

func (t *authObservingRoundTripper) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func isGoogleMessagesAuthRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if strings.Contains(req.URL.Path, "/$rpc/google.internal.communications.instantmessaging.v1.") {
		return true
	}
	return strings.HasPrefix(req.Header.Get("Authorization"), "SAPISIDHASH ")
}

func newGMClient(authData *libgm.AuthData, pushKeys *libgm.PushKeys, logger zerolog.Logger) *libgm.Client {
	return newGMClientWithSettings(authData, pushKeys, logger, httpSettings, nil)
}

func newGMClientWithSettings(
	authData *libgm.AuthData,
	pushKeys *libgm.PushKeys,
	logger zerolog.Logger,
	settings exhttp.ClientSettings,
	observer *authObserver,
) *libgm.Client {
	if observer != nil {
		baseOverride := settings.TransportOverride
		settings.TransportOverride = func(cs exhttp.ClientSettings) http.RoundTripper {
			var base http.RoundTripper
			if baseOverride != nil {
				base = baseOverride(cs)
			}
			if base == nil {
				base = cs.Configure(&http.Transport{})
			}
			return &authObservingRoundTripper{base: base, observer: observer}
		}
	}
	cli := libgm.NewClient(authData, pushKeys, logger, settings)
	cli.SetResponseHardTimeout(RequestTimeout)
	return cli
}

// SetOnAuthExpired registers (or clears, when nil) a callback invoked once
// when any authenticated Google Messages HTTP RPC returns HTTP 401. Passing nil
// waits for any in-flight callback invocation to return, so callers must not
// invoke SetOnAuthExpired(nil) from inside the callback itself.
func (c *Client) SetOnAuthExpired(fn func(error)) {
	if c == nil || c.authObserver == nil {
		return
	}
	c.authObserver.setOnAuthExpired(fn)
}

// SetOnAuthExpiredDrainHook installs an optional hook invoked right before
// SetOnAuthExpired(nil) blocks waiting for an in-flight callback to return.
func (c *Client) SetOnAuthExpiredDrainHook(fn func()) {
	if c == nil || c.authObserver == nil {
		return
	}
	c.authObserver.mu.Lock()
	c.authObserver.onDrainWait = fn
	c.authObserver.mu.Unlock()
}

func NewFromSession(sessionData *SessionData, logger zerolog.Logger) (*Client, error) {
	return NewFromSessionWithOptions(sessionData, logger, ClientOptions{})
}

// NewFromSessionWithOptions restores a Client from sessionData with optional
// lifecycle callbacks attached.
func NewFromSessionWithOptions(sessionData *SessionData, logger zerolog.Logger, opts ClientOptions) (*Client, error) {
	authData := libgm.NewAuthData()
	if err := json.Unmarshal(sessionData.AuthDataJSON, authData); err != nil {
		return nil, fmt.Errorf("unmarshal auth data: %w", err)
	}

	var pushKeys *libgm.PushKeys
	if len(sessionData.PushKeysJSON) > 0 {
		pushKeys = &libgm.PushKeys{}
		if err := json.Unmarshal(sessionData.PushKeysJSON, pushKeys); err != nil {
			return nil, fmt.Errorf("unmarshal push keys: %w", err)
		}
	}

	observer := &authObserver{onAuthExpired: opts.OnAuthExpired}
	settings := httpSettings
	if opts.TransportOverride != nil {
		settings.TransportOverride = opts.TransportOverride
	}
	cli := newGMClientWithSettings(authData, pushKeys, logger, settings, observer)
	return &Client{GM: cli, Logger: logger, authObserver: observer}, nil
}

func NewForPairing(logger zerolog.Logger) *Client {
	authData := libgm.NewAuthData()
	cli := newGMClient(authData, nil, logger)
	return &Client{GM: cli, Logger: logger}
}

func (c *Client) SessionData() (*SessionData, error) {
	authJSON, err := json.Marshal(c.GM.AuthData)
	if err != nil {
		return nil, fmt.Errorf("marshal auth data: %w", err)
	}
	var pushJSON json.RawMessage
	if c.GM.PushKeys != nil {
		pushJSON, err = json.Marshal(c.GM.PushKeys)
		if err != nil {
			return nil, fmt.Errorf("marshal push keys: %w", err)
		}
	}
	return &SessionData{
		AuthDataJSON: authJSON,
		PushKeysJSON: pushJSON,
	}, nil
}

// ExtractMessageBody extracts text content from a protobuf Message.
func ExtractMessageBody(msg *gmproto.Message) string {
	for _, info := range msg.GetMessageInfo() {
		if mc := info.GetMessageContent(); mc != nil {
			return mc.GetContent()
		}
	}
	return ""
}

// MediaInfo holds extracted media metadata from a protobuf Message.
type MediaInfo struct {
	MediaID                string
	MimeType               string
	MediaName              string
	DecryptionKey          []byte
	Size                   int64
	ThumbnailMediaID       string
	ThumbnailDecryptionKey []byte
	InlineData             []byte // Inline thumbnail bytes from mediaData field
}

// ExtractMediaInfo extracts media content from a protobuf Message.
// Returns nil if the message has no media attachment.
// Falls back to thumbnail or inline data when full-size MediaID is unavailable.
func ExtractMediaInfo(msg *gmproto.Message) *MediaInfo {
	for _, info := range msg.GetMessageInfo() {
		if mc := info.GetMediaContent(); mc != nil {
			mime := mc.GetMimeType()
			if mime == "" {
				switch {
				case mc.GetFormat() >= 1 && mc.GetFormat() <= 7:
					mime = "image/jpeg"
				default:
					mime = "application/octet-stream"
				}
			}

			mi := &MediaInfo{
				MediaID:                mc.GetMediaID(),
				MimeType:               mime,
				MediaName:              mc.GetMediaName(),
				DecryptionKey:          mc.GetDecryptionKey(),
				Size:                   mc.GetSize(),
				ThumbnailMediaID:       mc.GetThumbnailMediaID(),
				ThumbnailDecryptionKey: mc.GetThumbnailDecryptionKey(),
				InlineData:             mc.GetMediaData(),
			}

			// If no full-size MediaID, fall back to thumbnail
			if mi.MediaID == "" && mi.ThumbnailMediaID != "" {
				mi.MediaID = mi.ThumbnailMediaID
				mi.DecryptionKey = mi.ThumbnailDecryptionKey
			}

			return mi
		}
	}
	return nil
}

// Reaction holds an emoji, how many people reacted with it, and the participant
// IDs of those reactors. Actors are Google Messages participant IDs that resolve
// to names via the conversation's participant list (see SmallInfo.ParticipantID).
type Reaction struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

// ExtractReactions extracts reaction data from a protobuf Message.
// Returns nil if there are no reactions.
func ExtractReactions(msg *gmproto.Message) []Reaction {
	entries := msg.GetReactions()
	if len(entries) == 0 {
		return nil
	}
	var reactions []Reaction
	for _, entry := range entries {
		if data := entry.GetData(); data != nil {
			emoji := data.GetUnicode()
			if emoji == "" {
				continue
			}
			participantIDs := entry.GetParticipantIDs()
			reactions = append(reactions, Reaction{
				Emoji:  emoji,
				Count:  len(participantIDs),
				Actors: participantIDs,
			})
		}
	}
	if len(reactions) == 0 {
		return nil
	}
	return reactions
}

// ExtractReplyToID extracts the replied-to message ID, if any.
func ExtractReplyToID(msg *gmproto.Message) string {
	if rm := msg.GetReplyMessage(); rm != nil {
		return rm.GetMessageID()
	}
	return ""
}

// ExtractSenderInfo gets the sender name and number from a Message.
func ExtractSenderInfo(msg *gmproto.Message) (name, number string) {
	if p := msg.GetSenderParticipant(); p != nil {
		name = p.GetFullName()
		if name == "" {
			name = p.GetFirstName()
		}
		if id := p.GetID(); id != nil {
			number = id.GetNumber()
		}
		if number == "" {
			number = p.GetFormattedNumber()
		}
	}
	return
}

// UnknownMessageStatus is the status recorded for a Google message whose frame
// carries no MessageStatus.
const UnknownMessageStatus = "unknown"

// MessageStatusString returns the status string recorded for a Google message:
// the MessageStatus enum name, or UnknownMessageStatus when the frame has none.
// The empty-stub policy (db.IsEmptyStubMessage) reads this string, so the
// legacy live and backfill paths and the v2 decoder all derive it here; a
// separate default on any one path makes them disagree on which contentless
// messages to drop.
func MessageStatusString(msg *gmproto.Message) string {
	if ms := msg.GetMessageStatus(); ms != nil {
		return ms.GetStatus().String()
	}
	return UnknownMessageStatus
}

// MessageIsFromMe infers whether a Google Messages/RCS message was sent by the
// local account. Historical backfill messages sometimes omit sender participant
// metadata even when the message status is clearly outgoing.
func MessageIsFromMe(msg *gmproto.Message) bool {
	if msg == nil {
		return false
	}
	if p := msg.GetSenderParticipant(); p != nil && p.GetIsMe() {
		return true
	}
	if ms := msg.GetMessageStatus(); ms != nil {
		return strings.HasPrefix(ms.GetStatus().String(), "OUTGOING")
	}
	return false
}
