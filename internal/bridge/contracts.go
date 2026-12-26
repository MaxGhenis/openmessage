package bridge

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"
)

// StartRequest identifies one adapter connection generation.
type StartRequest struct {
	AccountID       string
	DeviceID        string
	RemoteAccountID string
	Generation      Generation
}

// Decoder projects a durable raw ingress record into normalized bridge events.
type Decoder interface {
	Decode(ctx context.Context, record RawIngressRecord) ([]Event, error)
}

type ConnectionSink interface {
	// AppendIngress rejects a stale generation, commits the raw record to the
	// inbox, and only then schedules Decoder projection.
	AppendIngress(ctx context.Context, record RawIngressRecord) error
	EmitEphemeral(ctx context.Context, event EphemeralEvent) error
	Beat(generation Generation, aliveAt time.Time, detail string)
}

// HistoryIngressSink is an optional ConnectionSink extension for frames a
// transport fetched on request (catch-up history) instead of receiving them on
// its live channel. AppendHistoryIngress keeps AppendIngress's generation
// fence and durable commit, but a history frame is not evidence that the live
// connection delivered anything: implementations must not record it as
// connection activity, and should count it apart from live ingress.
type HistoryIngressSink interface {
	AppendHistoryIngress(ctx context.Context, record RawIngressRecord) error
}

// IngressDurability is an optional ConnectionSink extension. DurableIngress
// reports whether AppendIngress commits frames to a durable inbox. It is false
// in legacy-only mode, where the supervisor has no downstream sink and live
// ingress is dropped, so a transport must not hold back a delivery
// acknowledgement waiting for a commit that will never happen.
type IngressDurability interface {
	DurableIngress() bool
}

// Lifecycle owns transport connection generations.
type Lifecycle interface {
	// Start creates one owned connection generation. Run.Done must resolve when
	// every goroutine/process belonging to that generation has stopped.
	Start(ctx context.Context, req StartRequest, sink ConnectionSink) (Run, error)
}

type Run interface {
	Ready() <-chan struct{} // closes only when usable for sends
	Done() <-chan error     // one terminal result, then close
	Probe(ctx context.Context) (Liveness, error)
	Stop(ctx context.Context) error // cancel and join generation work
}

type Liveness struct {
	AliveAt time.Time
	Detail  string
}

// ConversationRef names the remote conversation an operation goes to. Kind,
// Peers and Self describe the stored conversation the dispatcher bound to
// RemoteID, so an adapter that looks the remote conversation up before sending
// can check it still names the same people. A phone swap or restore reuses
// Google's thread numbers for other people's threads, and the running app
// rebinds a number only when live traffic proves the move, so a stale binding
// would otherwise send to whoever the number names now.
type ConversationRef struct {
	RemoteID string
	// Kind is the stored conversation's kind ("direct", "group", "broadcast",
	// "system"). Empty means the dispatcher did not say.
	Kind string
	// Peers are the stored conversation's active participants other than
	// this account, and Self are this account's own identities, each as Kind
	// and Canonical (v2keys.IdentityKey). A ref without Kind asserts nothing
	// about the remote conversation's roster. One with Kind and no Peers has
	// nobody on record, so the remote conversation must not name someone.
	Peers []IdentityRef
	Self  []IdentityRef
	// ExactPeers requires the remote conversation's peer set to equal Peers
	// exactly (including for groups) rather than allowing partial overlap.
	ExactPeers bool
}

// MessageRef names a stored message an operation refers to: a reaction or
// read-receipt target, or the message a reply quotes. RemoteID is the
// transport's identity for it. The dispatcher fills the other fields from the
// stored message. AuthorID is the author's canonical identity. It is empty
// when the stored message names no sender. That is always the case for a
// message this account sent, but an incoming message can lack a sender too
// (the legacy Signal receiver stored group messages with no source, and the
// legacy-primary mirror records none), so an empty AuthorID does not by itself
// mean this account. Outgoing reports that this account sent the message.
// SentAt is the message's occurred time. Reaction and read refs always
// describe the message they name. A reply ref with a zero SentAt is
// undescribed (the dispatcher holds no message under RemoteID, or the quoted
// message is an outgoing one still on its outbox request ID), so only its
// RemoteID is meaningful.
type MessageRef struct {
	RemoteID string
	AuthorID string
	Outgoing bool
	// ProvisionalRemoteID is set for this account's own message while RemoteID
	// is still the request ID its send was given and the platform may yet
	// give it its own: the send has not gone out, or went out (confirmed and
	// waiting for the echo that brings the platform's ID, uncertain, or
	// store_failed) less than a minute ago. A minute is the longest lag after
	// a send at which echo pairing considers an echo at all. A send that was
	// canceled or rejected never gets one, so it is not set. The dispatcher
	// holds a reaction to a message whose send has not gone out, and rejects
	// one to a message whose send never will, before the transport call, so a
	// reaction ref with this set always names a message that went out.
	ProvisionalRemoteID bool
	// UnderRequestID is set for this account's own message while RemoteID is
	// the request ID its send was given and the store has no ID from the
	// platform. Unlike ProvisionalRemoteID it has no time limit: a send whose
	// outcome is unknown can stay this way for good. An adapter whose platform
	// knows the message by another ID translates it or refuses the target. A
	// reply leaves it unset.
	UnderRequestID bool
	SentAt         time.Time
	// Text, HasAttachment and AttachmentMIME are filled for reply targets
	// only. Text is the stored body. HasAttachment reports whether the message
	// carries an attachment, and AttachmentMIME is the first attachment's MIME
	// type, so an adapter can describe a body-less message in its quote.
	Text           string
	HasAttachment  bool
	AttachmentMIME string
}

type SendResult struct {
	RemoteMessageID string
	AcceptedAt      time.Time
	EchoExpected    bool
}

type RecipientRef struct {
	Kind  string // e164, jid, signal_aci, username, etc.
	Value string
	Name  string
}

type StartConversationRequest struct {
	AccountID   string
	Recipients  []RecipientRef
	Title       string
	InitialText string
	RequestID   string
}

type StartConversationResult struct {
	RemoteConversationID string
	RemoteRevision       string
	InitialSend          *SendResult
}

type ConversationStarter interface {
	StartConversation(
		ctx context.Context,
		req StartConversationRequest,
	) (StartConversationResult, error)
}

type TextRequest struct {
	AccountID    string
	Conversation ConversationRef
	Body         string
	ReplyTo      *MessageRef
	RequestID    string // stable outbox transport_request_id
}

type TextSender interface {
	SendText(ctx context.Context, req TextRequest) (SendResult, error)
}

type MediaRequest struct {
	AccountID    string
	Conversation ConversationRef
	Reader       io.Reader // fresh BlobStore reader for this attempt
	Size         int64
	Filename     string
	MIME         string
	Caption      string
	ReplyTo      *MessageRef
	RequestID    string
	// MediaSent, when set, is called once the media part is accepted, before
	// any caption a sender sends as a message of its own after it (the
	// Google adapter does), so the caller knows when the media went out. It
	// may be called from the transport's goroutine, even after the caller
	// stopped waiting for SendMedia. A sender that sends the caption inside
	// the media message need not call it.
	MediaSent func()
	// StartPreCaptionCheck, when set, is called after the media part is
	// accepted and before any pre-caption recipient verification runs. It
	// returns a gate function that the sender must call immediately before
	// transmitting the separate caption message; if the dispatcher already
	// abandoned the call while pre-caption verification was running, the gate
	// returns false and the sender must withhold the caption.
	StartPreCaptionCheck func() func() bool
}

type MediaSender interface {
	SendMedia(ctx context.Context, req MediaRequest) (SendResult, error)
}

// CaptionRequestIDSuffix marks the request ID of a caption that a media
// sender sends as a message of its own (the Google adapter does): the media
// request's RequestID plus this suffix, so the caption's echo names the media
// send it belongs to (see CaptionParentRequestID).
const CaptionRequestIDSuffix = ":caption"

// CaptionParentRequestID returns the media request ID a caption's request ID
// was made from (see CaptionRequestIDSuffix), and whether id is one.
func CaptionParentRequestID(id string) (string, bool) {
	parent, ok := strings.CutSuffix(id, CaptionRequestIDSuffix)
	return parent, ok && strings.TrimSpace(parent) != ""
}

type ReactionRequest struct {
	AccountID    string
	Conversation ConversationRef
	Target       MessageRef
	Emoji        string
	Action       ReactionAction
	RequestID    string
}

type ReactionSender interface {
	SendReaction(ctx context.Context, req ReactionRequest) (SendResult, error)
}

type EditRequest struct {
	AccountID    string
	Conversation ConversationRef
	Target       MessageRef
	ReplyTo      *MessageRef
	Body         string
	RequestID    string
}

type EditSender interface {
	EditMessage(ctx context.Context, req EditRequest) (SendResult, error)
}

type ReadReceiptRequest struct {
	AccountID    string
	Conversation ConversationRef
	Messages     []MessageRef
	ReadAt       time.Time
}

type ReadReceiptSender interface {
	MarkRead(ctx context.Context, req ReadReceiptRequest) error
}

type PairMethod string

const (
	PairQR        PairMethod = "qr"
	PairPhoneCode PairMethod = "phone_code"
)

type PairRequest struct {
	AccountID string
	Method    PairMethod
	Phone     string
}

type PairEvent struct {
	Kind      string // qr, code, instruction, blocked
	Payload   string // raw URI/code; presentation is outside the transport
	ExpiresAt time.Time
	Message   string
}

type PairSink interface {
	EmitPairEvent(ctx context.Context, event PairEvent) error
}

type PairResult struct {
	RemoteAccountID string
	RemoteDeviceID  string
}

type Pairer interface {
	Pair(ctx context.Context, req PairRequest, sink PairSink) (PairResult, error)
	Unpair(ctx context.Context, accountID string) error
}

type MediaRef struct {
	RemoteID string
	Opaque   []byte
	Filename string
	MIME     string
}

type MediaStream struct {
	io.ReadCloser
	Size     int64
	Filename string
	MIME     string
}

// ErrMediaGone marks a DownloadMedia failure the transport cannot recover
// from by retrying: it no longer holds the attachment's bytes and has nothing
// it could fetch them with. Adapters wrap it (errors.Is must match) instead
// of reporting an OpError class, so retry and lifecycle policy never see it.
var ErrMediaGone = errors.New("bridge: the transport no longer has this attachment")

// ErrMediaNotReady marks a DownloadMedia call made before the transport has
// told this app where the attachment's bytes are: the message arrived, but
// the reference it carried names no media yet. A later update of the same
// message refreshes the pending attachment's reference, so asking again can
// succeed. Adapters wrap it (errors.Is must match) instead of reporting an
// OpError class: nothing failed, and no lifecycle policy should react.
var ErrMediaNotReady = errors.New("bridge: the transport has not said where this attachment's bytes are yet")

type MediaDownloader interface {
	DownloadMedia(ctx context.Context, accountID string, ref MediaRef) (MediaStream, error)
}

type Adapter interface {
	AccountID() string
	Platform() Platform
	Lifecycle
}
