// Package messaging owns durable outbound message submission and delivery.
package messaging

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// OutboxState is the platform-independent state of a durable outbound intent.
type OutboxState = sqlite.OutboxState

const (
	OutboxQueued        = sqlite.OutboxQueued
	OutboxDispatching   = sqlite.OutboxDispatching
	OutboxNotDispatched = sqlite.OutboxNotDispatched
	OutboxUncertain     = sqlite.OutboxUncertain
	OutboxConfirmed     = sqlite.OutboxConfirmed
	OutboxStoreFailed   = sqlite.OutboxStoreFailed
	OutboxRejected      = sqlite.OutboxRejected
	OutboxCanceled      = sqlite.OutboxCanceled
)

// EchoOutcome is what observing a transport echo did to durable send state.
type EchoOutcome = sqlite.ReconcileOutcome

const (
	EchoReconciled = sqlite.ReconcileOutcomeReconciled
	EchoEnriched   = sqlite.ReconcileOutcomeEnriched
	EchoNoop       = sqlite.ReconcileOutcomeNoop
	EchoNotFound   = sqlite.ReconcileOutcomeNotFound
)

var (
	// ErrIdempotencyConflict means the account-scoped key already names a
	// different outbound intent.
	ErrIdempotencyConflict = sqlite.ErrIdempotencyConflict

	// ErrInvalidCommand means a submission is incomplete or inconsistent.
	ErrInvalidCommand = errors.New("messaging: invalid command")

	// ErrTooLarge means an attachment exceeded the configured hard byte cap.
	ErrTooLarge = errors.New("messaging: attachment exceeds size limit")

	// ErrInvalidState means the requested delivery transition is unsafe from
	// the intent's current state.
	ErrInvalidState = errors.New("messaging: invalid outbox state")

	// ErrUnsupported means the account bridge does not support the requested
	// messaging operation.
	ErrUnsupported = errors.New("messaging: operation unsupported by account bridge")

	// ErrNotImplemented marks API seams reserved for later rebuild items.
	ErrNotImplemented = errors.New("messaging: not implemented")

	// ErrReadReceiptsPaused means outbound read receipts were paused before a
	// queued read-receipt batch could be committed at the expected generation.
	ErrReadReceiptsPaused = sqlite.ErrReadReceiptsPaused
)

type CommonCommand struct {
	AccountID      string
	ConversationID string
	IdempotencyKey string
	NotBefore      time.Time // zero means now
}

type SendTextCommand struct {
	CommonCommand
	Body             string
	ReplyToMessageID string
}

type SendMediaCommand struct {
	CommonCommand
	Content          io.Reader
	Filename         string
	MIME             string
	Caption          string
	ReplyToMessageID string
}

type SendReactionCommand struct {
	CommonCommand
	TargetMessageID string
	Emoji           string
	Action          bridge.ReactionAction // empty means ReactionAdd
}

type MarkReadCommand struct {
	CommonCommand
	DeviceID          string
	LastReadMessageID string
	LastReadAt        time.Time // zero means clock.Now()
}

type MarkReadBatchCommand struct {
	CommonCommand
	DeviceID                string
	TargetMessageIDs        []string  // ordered oldest-to-newest; non-empty
	ReadAt                  time.Time // wire receipt timestamp; zero means clock.Now()
	CursorAt                time.Time // watermark timestamp; zero means newest target OccurredAtMS
	CursorLastReadRowID     int64     // optional insertion-order rowid watermark >= 0
	ClearPendingTargetIDs   []string  // optional pending promoted targets settled by this batch
	ExpectedPauseGeneration *int64    // optional pause generation guard
}

type Submission struct {
	OutboxID       string
	LocalMessageID string
	State          OutboxState
	ScheduledFor   time.Time
	Deduplicated   bool
}

type Delivery struct {
	OutboxID        string
	State           OutboxState
	LocalMessageID  string
	RemoteMessageID string
	ErrorClass      string
	ErrorCode       string
	Warning         string
}

// TransportEcho is the transport-neutral correlation shape reserved for M5.
type TransportEcho struct {
	AccountID          string
	TransportRequestID string
	RemoteMessageID    string
}

// UncorrelatedEcho is an outgoing message frame that names no transport
// request, such as a Google echo whose TmpID is empty. SeenAt is when this
// machine received the frame.
type UncorrelatedEcho struct {
	AccountID            string
	RemoteConversationID string
	RemoteMessageID      string
	Body                 string
	// Media is whether the frame carries an attachment, and MIME is that
	// attachment's type (empty when it names none): a send is never paired
	// with an echo whose attachment is of another kind.
	Media  bool
	MIME   string
	SeenAt time.Time
	// OccurredAt is the phone's stamp on the message.
	OccurredAt time.Time
}

// Timer is the one-shot timer seam used by Run and Wait.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

// Clock is MessageService's only source of time and timers.
type Clock interface {
	Now() time.Time
	NewTimer(time.Duration) Timer
}

// IDSource supplies opaque durable IDs.
type IDSource interface {
	NewID() (string, error)
}

// IDSourceFunc adapts a function to IDSource.
type IDSourceFunc func() (string, error)

func (f IDSourceFunc) NewID() (string, error) { return f() }

// CryptoIDSource produces 128-bit random hexadecimal IDs.
type CryptoIDSource struct{}

func (CryptoIDSource) NewID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate messaging ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

// SystemClock is the production wall-clock implementation.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

func (SystemClock) NewTimer(delay time.Duration) Timer {
	return systemTimer{Timer: time.NewTimer(delay)}
}

type systemTimer struct{ *time.Timer }

func (t systemTimer) C() <-chan time.Time { return t.Timer.C }

// messageRepository is private so MessageService does not leak persistence
// operations through its application-facing API.
type messageRepository interface {
	GetMessage(context.Context, string) (sqlite.Message, error)
	GetMessageByRemote(
		ctx context.Context,
		accountID, conversationID, remoteMessageID string,
	) (sqlite.Message, error)
	FirstAttachmentMIME(ctx context.Context, messageID string) (string, bool, error)
}

// rosterRepository loads the identities a send's ConversationRef carries.
type rosterRepository interface {
	ListConversationPeerIdentities(accountID, conversationID string) ([]sqlite.Identity, error)
	ListSelfIdentities(accountID string) ([]sqlite.Identity, error)
}
