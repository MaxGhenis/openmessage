package bridge

import (
	"fmt"
	"strings"
	"time"
)

type Platform string

type Generation uint64

type RawIngressRecord struct {
	AccountID    string
	Generation   Generation
	DedupeKey    string // stable remote event/envelope ID when available
	Codec        string // e.g. google.protobuf, whatsapp.event, signal.jsonrpc
	CodecVersion uint32
	ReceivedAt   time.Time
	Payload      []byte // untouched serializable transport frame/event
}

type IdentityRef struct {
	Kind      string
	Canonical string
	Raw       string
	Name      string
	IsSelf    bool
}

type Participant struct {
	Identity IdentityRef
	Role     string
	Active   bool
}

type Attachment struct {
	RemoteID  string
	RemoteRef []byte
	Filename  string
	MIME      string
	Size      int64
	// TransportError is the transport's own report, captured with the
	// message, that it failed to fetch this attachment. Empty when it
	// reported none.
	TransportError string
}

type ConversationEvent struct {
	RemoteConversationID string
	Kind                 string
	Title                string
	Participants         []Participant
	RemoteRevision       string

	// Optional merge controls (zero value preserves full-snapshot replacement):
	// UpdateOnlyIfExists skips minting a conversation when absent in v2,
	// KeepParticipantsIfEmpty preserves existing participants when Participants
	// is empty, and TitleProvenance ("history", "explicit", "cleared",
	// "derived") prevents stale snapshots from overwriting newer titles.
	UpdateOnlyIfExists      bool
	KeepParticipantsIfEmpty bool
	TitleProvenance         string
}

type MessageEvent struct {
	RemoteConversationID string
	RemoteMessageID      string
	ClientRequestID      string // self-echo/outbox correlation
	Sender               IdentityRef
	Direction            string
	Body                 string
	Attachments          []Attachment
	ReplyToRemoteID      string
	ReplyToAuthor        string
	ReplyToTimestampMS   int64
	OccurredAt           time.Time
}

type MessageMutationEvent struct {
	RemoteConversationID string
	RemoteMessageID      string
	TargetAuthor         string
	TargetTimestampMS    int64
	Kind                 string // edit or delete
	Body                 string
	ReplyToRemoteID      string
	ReplyToAuthor        string
	ReplyToTimestampMS   int64
	OccurredAt           time.Time
}

type ReactionAction string

const (
	ReactionAdd    ReactionAction = "add"
	ReactionRemove ReactionAction = "remove"
	ReactionSwitch ReactionAction = "switch"
)

type ReactionEvent struct {
	RemoteConversationID  string
	TargetRemoteMessageID string
	TargetAuthor          string
	TargetTimestampMS     int64
	Actor                 IdentityRef
	Emoji                 string
	Action                ReactionAction
	OccurredAt            time.Time
}

type ReceiptEvent struct {
	RemoteConversationID string
	RemoteMessageIDs     []string
	Actor                IdentityRef
	Status               string // delivered or read
	OccurredAt           time.Time
}

type TypingEvent struct {
	RemoteConversationID string
	Actor                IdentityRef
	Typing               bool
	ExpiresAt            time.Time
}

type EventKind string

const (
	EventConversation    EventKind = "conversation"
	EventMessage         EventKind = "message"
	EventMessageMutation EventKind = "message_mutation"
	EventReaction        EventKind = "reaction"
	EventReceipt         EventKind = "receipt"
)

// Event is the closed normalized durable projection contract: exactly one
// payload matching Kind must be non-nil. No transport or db type can cross it.
type Event struct {
	AccountID       string
	SourceInboxID   string
	Kind            EventKind
	Conversation    *ConversationEvent
	Message         *MessageEvent
	MessageMutation *MessageMutationEvent
	Reaction        *ReactionEvent
	Receipt         *ReceiptEvent
}

type EphemeralEvent struct {
	AccountID  string
	Generation Generation
	Typing     *TypingEvent
}

type FailureClass string

const (
	FailureTransient          FailureClass = "transient"
	FailureRateLimited        FailureClass = "rate_limited"
	FailureCredentialsExpired FailureClass = "credentials_expired"
	FailureUnpaired           FailureClass = "unpaired"
	FailureReauthRequired     FailureClass = "reauth_required"
	FailureUpgradeRequired    FailureClass = "upgrade_required"
	FailureMisconfigured      FailureClass = "misconfigured"
	FailureUnsupported        FailureClass = "unsupported"
	// FailureRecipientMismatch refuses a send whose remote conversation now
	// names different people than the stored conversation it belongs to.
	// Nothing went out, and resending to the same binding fails the same way.
	FailureRecipientMismatch FailureClass = "recipient_mismatch"
)

type DispatchCertainty string

const (
	DispatchNotCalled DispatchCertainty = "not_dispatched"
	DispatchUncertain DispatchCertainty = "uncertain"
)

type OpError struct {
	Class       FailureClass
	Operation   string
	RetryAt     time.Time
	Fingerprint string
	Dispatch    DispatchCertainty
	Cause       error
}

func (e OpError) Error() string {
	if e.Cause == nil {
		return fmt.Sprintf("%s: %s", e.Operation, e.Class)
	}

	return fmt.Sprintf("%s: %s: %v", e.Operation, e.Class, e.Cause)
}

func (e OpError) Unwrap() error {
	return e.Cause
}

type Capability string

const (
	CapabilityStartConversation Capability = "start_conversation"
	CapabilityTextSend          Capability = "text_send"
	CapabilityMediaSend         Capability = "media_send"
	CapabilityReactions         Capability = "reactions"
	CapabilityReadReceipts      Capability = "read_receipts"
	CapabilityMediaDownload     Capability = "media_download"
	CapabilityEditMessage       Capability = "edit_message"
)

type CapabilitySet struct {
	StartConversation bool `json:"start_conversation"`
	TextSend          bool `json:"text_send"`
	MediaSend         bool `json:"media_send"`
	Reactions         bool `json:"reactions"`
	ReadReceipts      bool `json:"read_receipts"`
	PairQR            bool `json:"pair_qr"`
	PairPhone         bool `json:"pair_phone"`
	MediaDownload     bool `json:"media_download"`
	EditMessage       bool `json:"edit_message"`
}

const (
	WhatsAppEditWindow = 15 * time.Minute
	SignalEditWindow   = 24 * time.Hour
)

// SendEvidence values classify transport-level delivery observations for an
// outgoing send attempt.
const (
	SendEvidenceNone      = ""
	SendEvidenceSending   = "sending"
	SendEvidenceRetrying  = "retrying"
	SendEvidenceDelivered = "delivered"
	SendEvidenceFailed    = "failed"
)

// IsFailedSendStatus reports whether a message send status represents a
// terminal failure or cancellation.
func IsFailedSendStatus(status string) bool {
	s := strings.ToUpper(strings.TrimSpace(status))
	return strings.Contains(s, "FAIL") || strings.Contains(s, "ERROR") ||
		strings.Contains(s, "CANCEL")
}

// IsRetryingSendStatus reports whether a message send status indicates an
// active transport-level retry or fallback (rather than an initial SENDING
// snapshot) that can supersede an earlier failed state.
func IsRetryingSendStatus(status string) bool {
	if IsFailedSendStatus(status) {
		return false
	}
	s := strings.ToUpper(strings.TrimSpace(status))
	return strings.Contains(s, "RESENDING") || strings.Contains(s, "AWAITING_RETRY") ||
		strings.Contains(s, "NOT_DELIVERED")
}

// IsSendingSendStatus reports whether a message send status indicates an
// in-flight or queued delivery.
func IsSendingSendStatus(status string) bool {
	if IsFailedSendStatus(status) {
		return false
	}
	s := strings.ToUpper(strings.TrimSpace(status))
	return strings.Contains(s, "SENDING") || strings.Contains(s, "PENDING") ||
		strings.Contains(s, "QUEUED") || strings.Contains(s, "YET_TO_SEND") ||
		strings.Contains(s, "RESENDING") || strings.Contains(s, "AWAITING_RETRY") ||
		strings.Contains(s, "VALIDATING") || strings.Contains(s, "SEND_AFTER_PROCESSING") ||
		strings.Contains(s, "NOT_DELIVERED")
}

// IsNonEditableSendStatus reports whether a message send status indicates a
// failed or still-in-flight delivery that must not be edited.
func IsNonEditableSendStatus(status string) bool {
	return IsFailedSendStatus(status) || IsSendingSendStatus(status)
}

// ClassifySendEvidence maps a message or receipt status string to transport
// delivery evidence:
//   - SendEvidenceDelivered ("delivered") means transport-accepted/confirmed
//     (Google OUTGOING_COMPLETE, OUTGOING_DELIVERED, OUTGOING_DISPLAYED;
//     WhatsApp/Signal delivered, read, including WhatsApp Sender receipts),
//     not necessarily recipient-read. Pre-receipt local send statuses
//     (OUTGOING_SENT, "sent") return SendEvidenceNone because a subsequent
//     failure frame or ServerError receipt can still arrive.
//   - SendEvidenceFailed ("failed") matches terminal failure/cancel statuses.
//   - SendEvidenceSending ("sending") matches in-flight/resending statuses
//     (such as Google OUTGOING_RESENDING or OUTGOING_AWAITING_RETRY).
func ClassifySendEvidence(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "OUTGOING_COMPLETE", "OUTGOING_DELIVERED", "OUTGOING_DISPLAYED",
		"DELIVERED", "READ", "OUTGOING_READ":
		return SendEvidenceDelivered
	}
	if IsFailedSendStatus(status) {
		return SendEvidenceFailed
	}
	if IsSendingSendStatus(status) {
		return SendEvidenceSending
	}
	return SendEvidenceNone
}
