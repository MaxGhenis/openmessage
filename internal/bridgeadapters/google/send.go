package google

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

type textSendClient interface {
	GetConversation(ctx context.Context, conversationID string) (*gmproto.Conversation, error)
	SendMessage(ctx context.Context, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error)
}

var textSendClientFor = func(cli *client.Client) textSendClient {
	return cli.GM
}

type reactionSendClient interface {
	GetConversation(ctx context.Context, conversationID string) (*gmproto.Conversation, error)
	SendReaction(ctx context.Context, payload *gmproto.SendReactionRequest) (*gmproto.SendReactionResponse, error)
}

var reactionSendClientFor = func(cli *client.Client) reactionSendClient {
	return cli.GM
}

type readSendClient interface {
	FetchMessages(ctx context.Context, conversationID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error)
	MarkRead(ctx context.Context, conversationID, messageID string) error
}

var readSendClientFor = func(cli *client.Client) readSendClient {
	return cli.GM
}

type downloadClient interface {
	DownloadMedia(ctx context.Context, mediaID string, key []byte) ([]byte, string, error)
}

type downloadClientFunc func(ctx context.Context, mediaID string, key []byte) ([]byte, string, error)

func (f downloadClientFunc) DownloadMedia(ctx context.Context, mediaID string, key []byte) ([]byte, string, error) {
	return f(ctx, mediaID, key)
}

var downloadClientFor = func(cli *client.Client) downloadClient {
	if cli == nil || cli.GM == nil {
		return nil
	}
	// libgm's DownloadMedia returns a decrypted io.ReadCloser with no MIME
	// result. Forward the operation context so cancellation aborts stalled
	// response body reads and closes the reader; the shim falls back to
	// MediaRef.MIME.
	return downloadClientFunc(func(ctx context.Context, mediaID string, key []byte) ([]byte, string, error) {
		rc, err := cli.GM.DownloadMedia(ctx, mediaID, key)
		if err != nil {
			return nil, "", err
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		return data, "", err
	})
}

// googleDownloadOpaqueV1 is Google's versioned Wave-4-to-M4b wire contract.
// The Google ingest decoder (googleAttachments) packs these transport inputs
// into message_attachments.remote_ref.
type googleDownloadOpaqueV1 struct {
	V             int    `json:"v"`
	MediaID       string `json:"media_id"`
	DecryptionKey string `json:"decryption_key"`
}

type googleDownloadRef struct {
	mediaID string
	key     []byte
}

// ValidateDownloadOpaque reports whether raw is a well-formed v1 download Opaque this
// adapter can decode. It is the exported round-trip check the Wave-4
// migration uses to prove the refs it packs will unpack here.
func ValidateDownloadOpaque(raw []byte) error {
	_, err := decodeGoogleDownloadOpaque(raw)
	return err
}

func decodeGoogleDownloadOpaque(opaque []byte) (googleDownloadRef, error) {
	if !utf8.Valid(opaque) {
		return googleDownloadRef{}, unsupportedGoogleOpaqueError(
			"google_opaque_malformed",
			errors.New("Google media opaque payload is not valid UTF-8"),
		)
	}
	var payload googleDownloadOpaqueV1
	if err := json.Unmarshal(opaque, &payload); err != nil {
		return googleDownloadRef{}, unsupportedGoogleOpaqueError(
			"google_opaque_malformed",
			fmt.Errorf("decode Google media opaque payload: %w", err),
		)
	}
	if payload.V != 1 {
		return googleDownloadRef{}, unsupportedGoogleOpaqueError(
			"opaque_version_unsupported",
			fmt.Errorf("Google media opaque version %d is unsupported", payload.V),
		)
	}
	if strings.TrimSpace(payload.MediaID) == "" {
		// Google often sends an attachment's message before the phone has
		// uploaded the bytes, with no media ID at all, and names the media in
		// an update of the same message about a second later (363 times in the
		// live install's stored frames by 2026-10-24). The projection writes
		// that update's reference over this pending row and keeps it against
		// later updates that name nothing, so this is "ask again", not a bad
		// reference.
		return googleDownloadRef{}, fmt.Errorf(
			"%w: Google has sent no media ID for this attachment yet",
			bridge.ErrMediaNotReady,
		)
	}
	if payload.DecryptionKey == "" {
		return googleDownloadRef{}, unsupportedGoogleOpaqueError(
			"google_opaque_decryption_key_missing",
			errors.New("Google media opaque payload has no decryption_key"),
		)
	}
	key, err := hex.DecodeString(payload.DecryptionKey)
	if err != nil {
		return googleDownloadRef{}, unsupportedGoogleOpaqueError(
			"google_opaque_decryption_key_invalid",
			fmt.Errorf("decode Google media decryption key: %w", err),
		)
	}
	return googleDownloadRef{mediaID: payload.MediaID, key: key}, nil
}

// Structural opaque failures are terminal unsupported errors: retrying the
// same malformed payload can never make the download succeed. A payload that
// only lacks its media ID is not one of them (bridge.ErrMediaNotReady): the
// projection replaces a pending row's remote_ref when the message updates.
func unsupportedGoogleOpaqueError(fingerprint string, cause error) bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureUnsupported,
		Operation:   "download_media",
		Fingerprint: fingerprint,
		Cause:       cause,
	}
}

type mediaSendClient interface {
	UploadMedia(ctx context.Context, data []byte, filename, mime string) (*gmproto.MediaContent, error)
	GetConversation(ctx context.Context, conversationID string) (*gmproto.Conversation, error)
	SendMessage(ctx context.Context, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error)
}

var mediaSendClientFor = func(cli *client.Client) mediaSendClient {
	return cli.GM
}

// getConversationBounded runs GetConversation under the caller's bounded
// whole-call context (default client.WholeCallTimeout = 45 s, inside the
// outbox dispatcher's 60 s transport call bound). Normal silent-phone calls
// hit libgm's 35 s ResponseHardTimeout first and return ErrPhoneNotResponding
// directly. If the outer deadline expires while waiting for the phone AFTER
// Google's relay accepted the HTTP POST (*libgm.PhoneWaitCanceledError), it is
// wrapped as ErrPhoneNotResponding so lookups stay DispatchNotCalled and close
// phoneSilence; HTTP 401, 5xx retry timeouts, stalled bodies, *url.Error, and
// *libgm.ResponsePayloadError are never misclassified as ErrPhoneNotResponding.
func (a *Adapter) getConversationBounded(
	callCtx context.Context,
	parentCtx context.Context,
	getConv func(context.Context, string) (*gmproto.Conversation, error),
	conversationID string,
) (*gmproto.Conversation, error) {
	conversation, err := getConv(callCtx, conversationID)
	if isPhoneWaitDeadline(callCtx, parentCtx, err) && !errors.Is(err, libgm.ErrPhoneNotResponding) {
		return nil, fmt.Errorf("%w: %w", libgm.ErrPhoneNotResponding, err)
	}
	return conversation, err
}

// refuseMovedThread refuses an operation whose Google thread now names other
// people than the stored conversation it belongs to. Google's thread
// numbers are local to the phone: after a phone swap or restore, a number v2
// still binds to one person's thread can name someone else's, and the running
// app rebinds it only when live traffic proves the move. Sending to the bound
// number would reach whoever it names now. This builds the refusal directly
// rather than through the classifiers, which report to the receive lifecycle:
// the phone answered the lookup, so the connection is fine. Nothing went out,
// and a retry against the same binding would fail the same way, so the refusal
// is terminal. It names counts and kinds, never the people.
func (a *Adapter) refuseMovedThread(
	operation string,
	accountID string,
	ref bridge.ConversationRef,
	conversation *gmproto.Conversation,
) *bridge.OpError {
	check := ingest.CheckGoogleSendTarget(accountID, ref, conversation)
	if !check.Contradicts {
		return nil
	}
	if a.host != nil {
		a.host.Logger.Warn().
			Str("operation", operation).
			Str("stored_kind", check.StoredKind).
			Str("phone_kind", check.RemoteKind).
			Int("stored_peers", check.StoredPeers).
			Int("phone_peers", check.RemotePeers).
			Int("shared_peers", check.Shared).
			Msg("Refused a Google send: the phone's thread for this conversation now names other people")
	}
	return &bridge.OpError{
		Class:       bridge.FailureRecipientMismatch,
		Operation:   operation,
		Fingerprint: "google_conversation_roster_mismatch",
		Dispatch:    bridge.DispatchNotCalled,
		Cause: fmt.Errorf(
			"the phone's Google thread for this conversation now names other people "+
				"(this conversation: %s, %d %s; the phone's thread: %s, %d %s; %d in common), "+
				"so the app sent nothing",
			check.StoredKind, check.StoredPeers, peopleNoun(check.StoredPeers),
			check.RemoteKind, check.RemotePeers, peopleNoun(check.RemotePeers),
			check.Shared,
		),
	}
}

// refuseMovedThreadForCaption is the post-image counterpart to
// refuseMovedThread: the media payload has already succeeded, so it surfaces
// DispatchUncertain with a diagnostic stating the image went out and only the
// caption was withheld.
func (a *Adapter) refuseMovedThreadForCaption(
	accountID string,
	ref bridge.ConversationRef,
	conversation *gmproto.Conversation,
) *bridge.OpError {
	check := ingest.CheckGoogleSendTarget(accountID, ref, conversation)
	if !check.Contradicts {
		return nil
	}
	if a.host != nil {
		a.host.Logger.Warn().
			Str("operation", "send_media").
			Str("stored_kind", check.StoredKind).
			Str("phone_kind", check.RemoteKind).
			Int("stored_peers", check.StoredPeers).
			Int("phone_peers", check.RemotePeers).
			Int("shared_peers", check.Shared).
			Msg("Refused a Google media caption after image send: the phone's thread for this conversation now names other people")
	}
	return &bridge.OpError{
		Class:       bridge.FailureRecipientMismatch,
		Operation:   "send_media_caption_not_sent",
		Fingerprint: "google_caption_conversation_roster_mismatch",
		Dispatch:    bridge.DispatchUncertain,
		Cause: fmt.Errorf(
			"the image was sent, but the phone's Google thread for this conversation now names other people "+
				"(this conversation: %s, %d %s; the phone's thread: %s, %d %s; %d in common), "+
				"so the app withheld the caption",
			check.StoredKind, check.StoredPeers, peopleNoun(check.StoredPeers),
			check.RemoteKind, check.RemotePeers, peopleNoun(check.RemotePeers),
			check.Shared,
		),
	}
}

func rejectDisplacedRemoteID(operation, remoteID string) error {
	trimmed := strings.TrimSpace(remoteID)
	if !strings.HasPrefix(trimmed, sqlite.DisplacedRemoteIDPrefix) {
		return nil
	}
	return &bridge.OpError{
		Class:       bridge.FailureRecipientMismatch,
		Operation:   operation,
		Fingerprint: "google_displaced_remote_conversation",
		Dispatch:    bridge.DispatchNotCalled,
		Cause: fmt.Errorf(
			"Google conversation %q has a displaced remote binding and cannot be addressed until rebound",
			trimmed,
		),
	}
}

func peopleNoun(n int) string {
	if n == 1 {
		return "person"
	}
	return "people"
}

// SendText adapts the durable text outbox request to the connected libgm
// client retained by the lifecycle-owned App generation.
func (a *Adapter) SendText(
	ctx context.Context,
	req bridge.TextRequest,
) (bridge.SendResult, error) {
	if a == nil || a.host == nil || !a.host.Connected.Load() {
		return bridge.SendResult{}, notConnectedTextError()
	}
	cli := a.host.GetClient()
	if cli == nil || cli.GM == nil {
		return bridge.SendResult{}, notConnectedTextError()
	}
	transport := textSendClientFor(cli)
	if transport == nil {
		return bridge.SendResult{}, notConnectedTextError()
	}
	if ctx == nil {
		return bridge.SendResult{}, preDispatchTextError(
			"google_text_context_invalid",
			errors.New("Google text send context is nil"),
		)
	}
	if err := ctx.Err(); err != nil {
		return bridge.SendResult{}, preDispatchTextError("google_text_context_done", err)
	}
	if err := rejectDisplacedRemoteID("send_text", req.Conversation.RemoteID); err != nil {
		return bridge.SendResult{}, err
	}
	if held := a.holdIfPhoneSilent("send_text"); held != nil {
		return bridge.SendResult{}, *held
	}

	callCtx, cancelCall := context.WithTimeout(ctx, a.lookupTimeout())
	defer cancelCall()

	conversation, err := a.getConversationBounded(callCtx, ctx, transport.GetConversation, req.Conversation.RemoteID)
	if err != nil {
		failure := a.classifyTextTransportError(
			fmt.Errorf("get Google conversation: %w", err),
			"google_conversation_get_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, a.classifyLookup(failure, err, req.RequestID)
	}
	a.phoneAnswered(req.RequestID)
	if err := callCtx.Err(); err != nil {
		// The dispatcher or whole-call bound expired while the lookup ran:
		// nothing has been sent, so don't send now.
		return bridge.SendResult{}, preDispatchTextError("google_text_context_done", err)
	}
	if conversation == nil {
		failure := a.classifyTextTransportError(
			errors.New("get Google conversation: transport returned no conversation"),
			"google_conversation_get_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, failure
	}
	if refused := a.refuseMovedThread("send_text", req.AccountID, req.Conversation, conversation); refused != nil {
		return bridge.SendResult{}, *refused
	}
	participantID, sim := app.ExtractSIMAndParticipant(conversation)
	replyToID := ""
	if req.ReplyTo != nil {
		replyToID = req.ReplyTo.RemoteID
	}
	payload := app.BuildSendPayloadWithTmpID(
		req.Conversation.RemoteID,
		req.Body,
		replyToID,
		participantID,
		sim,
		req.RequestID,
	)
	response, err := transport.SendMessage(callCtx, payload)
	if err != nil {
		failure := a.classifyTextTransportError(
			fmt.Errorf("send Google text: %w", err),
			"google_text_send_failed",
			// Google may have taken an earlier try of this call, so even a
			// sign-in error can't prove that nothing went out.
			bridge.DispatchUncertain,
		)
		return bridge.SendResult{}, a.classifyUnansweredSend(failure, err)
	}
	if response == nil {
		failure := a.classifyTextTransportError(
			errors.New("send Google text: transport returned no response"),
			"google_text_send_failed",
			"",
		)
		return bridge.SendResult{}, failure
	}
	a.phoneAnswered("")
	if response.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		// A rejected status proves the connection is healthy enough to respond;
		// this must not touch the receive lifecycle.
		return bridge.SendResult{}, bridge.OpError{
			Class:       bridge.FailureTransient,
			Operation:   "send_text",
			Fingerprint: "google_text_send_rejected",
			Dispatch:    bridge.DispatchNotCalled,
			Cause: fmt.Errorf(
				"Google text send returned %s",
				response.GetStatus().String(),
			),
		}
	}

	return bridge.SendResult{
		RemoteMessageID: payload.GetTmpID(),
		EchoExpected:    true,
	}, nil
}

// SendReaction adapts a durable reaction request to the connected libgm
// client retained by the lifecycle-owned App generation.
func (a *Adapter) SendReaction(
	ctx context.Context,
	req bridge.ReactionRequest,
) (bridge.SendResult, error) {
	if a == nil || a.host == nil || !a.host.Connected.Load() {
		return bridge.SendResult{}, notConnectedReactionError()
	}
	cli := a.host.GetClient()
	if cli == nil || cli.GM == nil {
		return bridge.SendResult{}, notConnectedReactionError()
	}
	transport := reactionSendClientFor(cli)
	if transport == nil {
		return bridge.SendResult{}, notConnectedReactionError()
	}
	if ctx == nil {
		return bridge.SendResult{}, preDispatchReactionError(
			"google_reaction_context_invalid",
			errors.New("Google reaction send context is nil"),
		)
	}
	if err := ctx.Err(); err != nil {
		return bridge.SendResult{}, preDispatchReactionError("google_reaction_context_done", err)
	}
	if err := rejectDisplacedRemoteID("send_reaction", req.Conversation.RemoteID); err != nil {
		return bridge.SendResult{}, err
	}
	if held := a.holdIfPhoneSilent("send_reaction"); held != nil {
		return bridge.SendResult{}, *held
	}

	callCtx, cancelCall := context.WithTimeout(ctx, a.lookupTimeout())
	defer cancelCall()

	conversation, err := a.getConversationBounded(callCtx, ctx, transport.GetConversation, req.Conversation.RemoteID)
	if err != nil {
		failure := a.classifyReactionTransportError(
			fmt.Errorf("get Google conversation: %w", err),
			"google_conversation_get_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, a.classifyLookup(failure, err, req.RequestID)
	}
	a.phoneAnswered(req.RequestID)
	if err := callCtx.Err(); err != nil {
		// The dispatcher or whole-call bound expired while the lookup ran:
		// nothing has been sent, so don't send now.
		return bridge.SendResult{}, preDispatchReactionError("google_reaction_context_done", err)
	}
	if conversation == nil {
		failure := a.classifyReactionTransportError(
			errors.New("get Google conversation: transport returned no conversation"),
			"google_conversation_get_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, failure
	}
	if refused := a.refuseMovedThread("send_reaction", req.AccountID, req.Conversation, conversation); refused != nil {
		return bridge.SendResult{}, *refused
	}
	_, sim := app.ExtractSIMAndParticipant(conversation)
	payload := app.BuildReactionPayload(
		req.Target.RemoteID,
		req.Emoji,
		string(req.Action),
		sim,
	)
	response, err := transport.SendReaction(callCtx, payload)
	if err != nil {
		failure := a.classifyReactionTransportError(
			fmt.Errorf("send Google reaction: %w", err),
			"google_reaction_send_failed",
			"",
		)
		return bridge.SendResult{}, a.classifyUnansweredSend(failure, err)
	}
	// Neither failure below proves the connection unhealthy, so neither
	// touches the receive lifecycle.
	if response == nil {
		// No answer is not a refusal; the reaction is safe to retry.
		return bridge.SendResult{}, bridge.OpError{
			Class:       bridge.FailureTransient,
			Operation:   "send_reaction",
			Fingerprint: "google_reaction_no_response",
			Dispatch:    bridge.DispatchNotCalled,
			Cause:       errors.New("send Google reaction: transport returned no response"),
		}
	}
	a.phoneAnswered("")
	if !response.GetSuccess() && req.Target.ProvisionalRemoteID {
		// The target is this account's message, sent less than a minute ago
		// and still named by its send's request ID. The phone may know it
		// only by its own ID, which the echo brings and the next attempt then
		// uses, so this can succeed. Past that minute the dispatcher stops
		// setting the flag and the refusal below is final.
		return bridge.SendResult{}, bridge.OpError{
			Class:       bridge.FailureTransient,
			Operation:   "send_reaction",
			Fingerprint: "google_reaction_target_provisional",
			Dispatch:    bridge.DispatchNotCalled,
			Cause:       errors.New("Google Messages refused a reaction to a message still named by its send's request ID"),
		}
	}
	if !response.GetSuccess() {
		// The phone answered and refused a reaction to a message named by
		// an ID that will not change. A retry would send the same request,
		// so the refusal is final.
		return bridge.SendResult{}, bridge.OpError{
			Class:       bridge.FailureUnsupported,
			Operation:   "send_reaction",
			Fingerprint: "google_reaction_rejected",
			Dispatch:    bridge.DispatchNotCalled,
			Cause:       errors.New("Google Messages refused the reaction"),
		}
	}

	// Reaction dispatch confirms an empty result via ConfirmReaction; there
	// is no reaction-message ID or echo-reconciliation consumer.
	return bridge.SendResult{}, nil
}

var ErrGoogleReadReceiptClientChanged = errors.New("Google read receipt transport client changed")

func (a *Adapter) connectedReadClient(expected any, pinned bool) (*client.Client, error) {
	if a == nil || a.host == nil || !a.host.Connected.Load() {
		return nil, notConnectedReadError()
	}
	cli := a.host.GetClient()
	if cli == nil || cli.GM == nil {
		return nil, notConnectedReadError()
	}
	if pinned && cli.GM != expected {
		return nil, bridge.OpError{
			Class: bridge.FailureUnsupported, Dispatch: bridge.DispatchNotCalled,
			Operation: "mark_read", Fingerprint: "google_read_receipt_client_changed",
			Cause: ErrGoogleReadReceiptClientChanged,
		}
	}
	return cli, nil
}

func (a *Adapter) ListReadMessagesWithClient(ctx context.Context, expected any, conversationID string) ([]bridge.GoogleReadMessage, error) {
	cli, err := a.connectedReadClient(expected, true)
	if err != nil {
		return nil, err
	}
	if err := rejectDisplacedRemoteID("list_messages", conversationID); err != nil {
		return nil, err
	}
	if held := a.holdIfPhoneSilent("list_messages"); held != nil {
		return nil, *held
	}
	ctx, cancel := context.WithTimeout(ctx, a.lookupTimeout())
	defer cancel()
	// A speculative lookup must never hold outgoing texts or retire a connection.
	resp, err := readSendClientFor(cli).FetchMessages(ctx, conversationID, 50, nil)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("Google returned no message list")
	}
	messages := make([]bridge.GoogleReadMessage, len(resp.GetMessages()))
	for i, m := range resp.GetMessages() {
		messages[i] = bridge.GoogleReadMessage{
			ID: m.GetMessageID(), TimestampUS: m.GetTimestamp(),
			FromMe: client.MessageIsFromMe(m), System: strings.HasPrefix(client.MessageStatusString(m), "TOMBSTONE"),
		}
	}
	return messages, nil
}

func (a *Adapter) MarkReadWithClient(ctx context.Context, client any, conversationID, messageID string) error {
	return a.markRead(ctx, client, true, bridge.ReadReceiptRequest{
		Conversation: bridge.ConversationRef{RemoteID: conversationID},
		Messages:     []bridge.MessageRef{{RemoteID: messageID}},
	})
}

// MarkRead advances the remote Google Messages read cursor through the
// connected libgm client retained by the lifecycle-owned App generation.
func (a *Adapter) MarkRead(ctx context.Context, req bridge.ReadReceiptRequest) error {
	return a.markRead(ctx, nil, false, req)
}

func (a *Adapter) markRead(ctx context.Context, expected any, pinned bool, req bridge.ReadReceiptRequest) error {
	cli, err := a.connectedReadClient(expected, pinned)
	if err != nil {
		return err
	}
	transport := readSendClientFor(cli)
	if transport == nil {
		return notConnectedReadError()
	}
	if ctx == nil {
		return preDispatchReadError(
			"google_mark_read_context_invalid",
			errors.New("Google mark-read context is nil"),
		)
	}
	if err := ctx.Err(); err != nil {
		return preDispatchReadError("google_mark_read_context_done", err)
	}
	if err := rejectDisplacedRemoteID("mark_read", req.Conversation.RemoteID); err != nil {
		return err
	}
	if len(req.Messages) == 0 {
		return preDispatchReadError(
			"google_mark_read_no_messages",
			errors.New("Google mark-read request has no messages"),
		)
	}

	if held := a.holdIfPhoneSilent("mark_read"); held != nil {
		return *held
	}

	messageID := req.Messages[len(req.Messages)-1].RemoteID
	readCtx, cancelRead := context.WithTimeout(ctx, a.lookupTimeout())
	defer cancelRead()
	if err := transport.MarkRead(readCtx, req.Conversation.RemoteID, messageID); err != nil {
		if isPhoneWaitDeadline(readCtx, ctx, err) && !errors.Is(err, libgm.ErrPhoneNotResponding) {
			err = fmt.Errorf("%w: %w", libgm.ErrPhoneNotResponding, err)
		}
		failure := a.classifyReadTransportError(cli,
			fmt.Errorf("mark Google conversation read: %w", err),
			"google_mark_read_failed",
		)
		if errors.Is(err, libgm.ErrPhoneNotResponding) || isPhoneWaitCanceled(err) {
			// The receipt may have reached the phone, and retrying it would
			// hold the dispatch loop for another full timeout, so it is not
			// retried (the same call the dispatcher's own bound makes).
			// Automatic web receipts (pinned) never hold outgoing texts.
			if !pinned {
				a.phoneUnanswered("mark_read", "")
			}
			failure.Dispatch = bridge.DispatchUncertain
		}
		return failure
	}
	if !pinned {
		a.phoneAnswered("")
	}
	return nil
}

// DownloadMedia adapts Google's versioned remote media reference to the
// connected libgm client retained by the lifecycle-owned App generation.
func (a *Adapter) DownloadMedia(
	ctx context.Context,
	accountID string,
	ref bridge.MediaRef,
) (bridge.MediaStream, error) {
	if a == nil || a.host == nil || !a.host.Connected.Load() {
		return bridge.MediaStream{}, notConnectedDownloadError()
	}
	cli := a.host.GetClient()
	if cli == nil || cli.GM == nil {
		return bridge.MediaStream{}, notConnectedDownloadError()
	}
	transport := downloadClientFor(cli)
	if transport == nil {
		return bridge.MediaStream{}, notConnectedDownloadError()
	}
	if ctx == nil {
		return bridge.MediaStream{}, preDownloadError(
			"google_download_context_invalid",
			errors.New("Google media download context is nil"),
		)
	}
	if err := ctx.Err(); err != nil {
		return bridge.MediaStream{}, preDownloadError("google_download_context_done", err)
	}

	decoded, err := decodeGoogleDownloadOpaque(ref.Opaque)
	if err != nil {
		return bridge.MediaStream{}, err
	}
	data, transportMIME, err := transport.DownloadMedia(ctx, decoded.mediaID, decoded.key)
	if err != nil {
		return bridge.MediaStream{}, a.classifyDownloadTransportError(
			fmt.Errorf("download Google media: %w", err),
			"google_media_download_failed",
		)
	}

	// libgm's retained downloader is fully buffered. This NopCloser adaptation
	// intentionally forfeits true streaming until the transport exposes a
	// reader, while still guaranteeing every nil-error result has a ReadCloser.
	return bridge.MediaStream{
		ReadCloser: io.NopCloser(bytes.NewReader(data)),
		Size:       int64(len(data)),
		Filename:   ref.Filename,
		MIME:       firstNonEmpty(transportMIME, ref.MIME),
	}, nil
}

// SendMedia adapts the durable media outbox request to the connected libgm
// client retained by the lifecycle-owned App generation.
func (a *Adapter) SendMedia(
	ctx context.Context,
	req bridge.MediaRequest,
) (bridge.SendResult, error) {
	if a == nil || a.host == nil || !a.host.Connected.Load() {
		return bridge.SendResult{}, notConnectedMediaError()
	}
	cli := a.host.GetClient()
	if cli == nil || cli.GM == nil {
		return bridge.SendResult{}, notConnectedMediaError()
	}
	transport := mediaSendClientFor(cli)
	if transport == nil {
		return bridge.SendResult{}, notConnectedMediaError()
	}
	if ctx == nil {
		return bridge.SendResult{}, preDispatchMediaError(
			"google_media_context_invalid",
			errors.New("Google media send context is nil"),
		)
	}
	if err := ctx.Err(); err != nil {
		return bridge.SendResult{}, preDispatchMediaError("google_media_context_done", err)
	}
	if err := rejectDisplacedRemoteID("send_media", req.Conversation.RemoteID); err != nil {
		return bridge.SendResult{}, err
	}
	if held := a.holdIfPhoneSilent("send_media"); held != nil {
		return bridge.SendResult{}, *held
	}
	if req.Reader == nil {
		return bridge.SendResult{}, preDispatchMediaError(
			"google_media_read_failed",
			errors.New("Google media reader is nil"),
		)
	}
	if req.Size < 0 || req.Size == math.MaxInt64 {
		return bridge.SendResult{}, preDispatchMediaError(
			"google_media_size_mismatch",
			fmt.Errorf("invalid Google media size %d", req.Size),
		)
	}

	data, err := io.ReadAll(io.LimitReader(req.Reader, req.Size+1))
	if err != nil {
		return bridge.SendResult{}, preDispatchMediaError(
			"google_media_read_failed",
			fmt.Errorf("read Google media: %w", err),
		)
	}
	if int64(len(data)) != req.Size {
		return bridge.SendResult{}, preDispatchMediaError(
			"google_media_size_mismatch",
			fmt.Errorf("Google media size is %d bytes, want %d", len(data), req.Size),
		)
	}

	// Look the conversation up before uploading: a phone that doesn't answer
	// the lookup then costs no upload, however often the intent probes it.
	// Unlike SendText/SendReaction, SendMedia has a 5-minute upload budget in
	// the dispatcher, so we bound each phone RPC (GetConversation, SendMessage,
	// optional caption) individually to WholeCallTimeout (45 s) while letting
	// UploadMedia use the full upload budget (reserving WholeCallTimeout for
	// each call up to SendMessage at the tail of ctx's deadline, when enough
	// headroom exists).
	lookupCtx, cancelLookup := context.WithTimeout(ctx, a.lookupTimeout())
	conversation, err := a.getConversationBounded(lookupCtx, ctx, transport.GetConversation, req.Conversation.RemoteID)
	cancelLookup()
	if err != nil {
		failure := a.classifyMediaTransportError(
			fmt.Errorf("get Google conversation: %w", err),
			"google_conversation_get_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, a.classifyLookup(failure, err, req.RequestID)
	}
	// An upload can run for up to five minutes, long enough for the chat to
	// change. A ref without a kind has nothing to check again.
	recheckAfterUpload := req.Conversation.Kind != ""
	if recheckAfterUpload {
		// Another required lookup runs after UploadMedia; reopen the silence gate
		// without clearing this intent's failure count until both lookups succeed.
		a.phoneAnswered("")
	} else {
		a.phoneAnswered(req.RequestID)
	}
	if conversation == nil {
		failure := a.classifyMediaTransportError(
			errors.New("get Google conversation: transport returned no conversation"),
			"google_conversation_get_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, failure
	}
	if refused := a.refuseMovedThread("send_media", req.AccountID, req.Conversation, conversation); refused != nil {
		return bridge.SendResult{}, *refused
	}
	if err := ctx.Err(); err != nil {
		return bridge.SendResult{}, preDispatchMediaError("google_media_context_done", err)
	}
	uploadCtx := ctx
	var cancelUpload context.CancelFunc
	if deadline, ok := bridge.TransportDeadline(ctx); ok {
		// Leave time for each phone call that follows the upload.
		tail := a.lookupTimeout()
		if recheckAfterUpload {
			tail *= 2
		}
		reserve := deadline.Add(-tail)
		if time.Until(reserve) <= 0 {
			return bridge.SendResult{}, preDispatchMediaError(
				"google_media_upload_budget_exhausted",
				context.DeadlineExceeded,
			)
		}
		uploadCtx, cancelUpload = context.WithDeadline(ctx, reserve)
	}
	media, err := transport.UploadMedia(uploadCtx, data, req.Filename, req.MIME)
	if cancelUpload != nil {
		cancelUpload()
	}
	if err != nil {
		failure := a.classifyMediaTransportError(
			fmt.Errorf("upload Google media: %w", err),
			"google_media_upload_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, failure
	}
	if media == nil {
		failure := a.classifyMediaTransportError(
			errors.New("upload Google media: transport returned no media"),
			"google_media_upload_failed",
			bridge.DispatchNotCalled,
		)
		return bridge.SendResult{}, failure
	}
	if err := ctx.Err(); err != nil {
		// The dispatcher gave up on this call during the lookup or upload:
		// nothing has been sent, so don't send now.
		return bridge.SendResult{}, preDispatchMediaError("google_media_context_done", err)
	}
	if recheckAfterUpload {
		// Check the recipients against the phone again right before sending.
		recheckCtx, cancelRecheck := context.WithTimeout(ctx, a.lookupTimeout())
		refreshed, err := a.getConversationBounded(recheckCtx, ctx, transport.GetConversation, req.Conversation.RemoteID)
		cancelRecheck()
		if err != nil {
			failure := a.classifyMediaTransportError(
				fmt.Errorf("recheck Google conversation after media upload: %w", err),
				"google_conversation_get_failed",
				bridge.DispatchNotCalled,
			)
			return bridge.SendResult{}, a.classifyLookup(failure, err, req.RequestID)
		}
		a.phoneAnswered(req.RequestID)
		if refreshed == nil {
			failure := a.classifyMediaTransportError(
				errors.New("recheck Google conversation after media upload: transport returned no conversation"),
				"google_conversation_get_failed",
				bridge.DispatchNotCalled,
			)
			return bridge.SendResult{}, failure
		}
		if refused := a.refuseMovedThread("send_media", req.AccountID, req.Conversation, refreshed); refused != nil {
			return bridge.SendResult{}, *refused
		}
		if err := ctx.Err(); err != nil {
			return bridge.SendResult{}, preDispatchMediaError("google_media_context_done", err)
		}
		conversation = refreshed
	}
	participantID, sim := app.ExtractSIMAndParticipant(conversation)
	payload := app.BuildSendMediaPayloadWithTmpID(
		req.Conversation.RemoteID,
		media,
		participantID,
		sim,
		req.RequestID,
	)
	sendCtx, cancelSend := context.WithTimeout(ctx, a.lookupTimeout())
	response, err := transport.SendMessage(sendCtx, payload)
	cancelSend()
	if err != nil {
		failure := a.classifyMediaTransportError(
			fmt.Errorf("send Google media: %w", err),
			"google_media_send_failed",
			bridge.DispatchUncertain, // as for a text
		)
		return bridge.SendResult{}, a.classifyUnansweredSend(failure, err)
	}
	if response == nil {
		failure := a.classifyMediaTransportError(
			errors.New("send Google media: transport returned no response"),
			"google_media_send_failed",
			"",
		)
		return bridge.SendResult{}, failure
	}
	a.phoneAnswered("")
	if response.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		// A rejected status proves the connection is healthy enough to respond;
		// this must not touch the receive lifecycle.
		return bridge.SendResult{}, bridge.OpError{
			Class:       bridge.FailureTransient,
			Operation:   "send_media",
			Fingerprint: "google_media_send_rejected",
			Dispatch:    bridge.DispatchNotCalled,
			Cause: fmt.Errorf(
				"Google media send returned %s",
				response.GetStatus().String(),
			),
		}
	}
	// The image is out. Register the pre-caption gate before reporting
	// MediaSent so a concurrent dispatcher timeout cannot miss the boundary.
	caption := strings.TrimSpace(req.Caption)
	var allowCaption func() bool
	if caption != "" && req.Conversation.ExactPeers && req.StartPreCaptionCheck != nil {
		allowCaption = req.StartPreCaptionCheck()
	}
	// Its echo can come while the caption's own call below still runs, so the
	// caller is told now rather than when SendMedia returns.
	if req.MediaSent != nil {
		req.MediaSent()
	}

	if caption != "" {
		if req.Conversation.ExactPeers {
			// The image SendMessage can take up to WholeCallTimeout; revalidate
			// exact-peer recipients before sending the separate caption payload.
			// Because the image was already delivered, always surface DispatchUncertain
			// on failure so the dispatcher never treats the operation as undispatched
			// or automatically re-sends the image.
			captionRecheckCtx, cancelCaptionRecheck := context.WithTimeout(ctx, a.lookupTimeout())
			refreshed, err := a.getConversationBounded(captionRecheckCtx, ctx, transport.GetConversation, req.Conversation.RemoteID)
			cancelCaptionRecheck()
			if err != nil {
				failure := a.classifyMediaTransportError(
					fmt.Errorf("recheck Google conversation before media caption: %w", err),
					"google_caption_conversation_get_failed",
					bridge.DispatchUncertain,
				)
				failure.Operation = "send_media_caption_not_sent"
				failure.Dispatch = bridge.DispatchUncertain
				return bridge.SendResult{}, a.classifyUnansweredSend(failure, err)
			}
			a.phoneAnswered("")
			if refreshed == nil {
				failure := a.classifyMediaTransportError(
					errors.New("recheck Google conversation before media caption: transport returned no conversation"),
					"google_caption_conversation_get_failed",
					bridge.DispatchUncertain,
				)
				failure.Operation = "send_media_caption_not_sent"
				failure.Dispatch = bridge.DispatchUncertain
				return bridge.SendResult{}, failure
			}
			if refused := a.refuseMovedThreadForCaption(req.AccountID, req.Conversation, refreshed); refused != nil {
				return bridge.SendResult{}, *refused
			}
			if err := ctx.Err(); err != nil {
				return bridge.SendResult{}, bridge.OpError{
					Class:       bridge.FailureTransient,
					Operation:   "send_media_caption_not_sent",
					Fingerprint: "google_caption_context_done",
					Dispatch:    bridge.DispatchUncertain,
					Cause:       err,
				}
			}
			participantID, sim = app.ExtractSIMAndParticipant(refreshed)
		}
		if allowCaption != nil && !allowCaption() {
			return bridge.SendResult{}, bridge.OpError{
				Class:       bridge.FailureTransient,
				Operation:   "send_media_caption_not_sent",
				Fingerprint: "google_caption_context_done",
				Dispatch:    bridge.DispatchUncertain,
				Cause:       context.DeadlineExceeded,
			}
		}
		replyToID := ""
		if req.ReplyTo != nil {
			replyToID = req.ReplyTo.RemoteID
		}
		captionPayload := app.BuildSendPayloadWithTmpID(
			req.Conversation.RemoteID,
			caption,
			replyToID,
			participantID,
			sim,
			req.RequestID+bridge.CaptionRequestIDSuffix,
		)
		captionCtx, cancelCaption := context.WithTimeout(ctx, a.lookupTimeout())
		captionResponse, err := transport.SendMessage(captionCtx, captionPayload)
		cancelCaption()
		if err != nil {
			failure := a.classifyMediaTransportError(
				fmt.Errorf("send Google media caption: %w", err),
				"google_caption_send_failed",
				"",
			)
			// The media send has already succeeded, so the overall request cannot
			// truthfully be classified as refused or not dispatched, whatever the
			// caption's error says.
			failure.Dispatch = bridge.DispatchUncertain
			return bridge.SendResult{}, a.classifyUnansweredSend(failure, err)
		}
		if captionResponse == nil {
			failure := a.classifyMediaTransportError(
				errors.New("send Google media caption: transport returned no response"),
				"google_caption_send_failed",
				"",
			)
			return bridge.SendResult{}, failure
		}
		if captionResponse.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
			// The connection just delivered the media; a rejected caption is not a
			// lifecycle event.
			return bridge.SendResult{}, bridge.OpError{
				Class:       bridge.FailureTransient,
				Operation:   "send_media",
				Fingerprint: "google_caption_send_rejected",
				Cause: fmt.Errorf(
					"Google media caption send returned %s",
					captionResponse.GetStatus().String(),
				),
			}
		}
	}

	return bridge.SendResult{
		RemoteMessageID: payload.GetTmpID(),
		EchoExpected:    true,
	}, nil
}

func notConnectedTextError() bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_text",
		Fingerprint: "google_not_connected",
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       errors.New("Google Messages is not connected"),
	}
}

func preDispatchTextError(fingerprint string, cause error) bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_text",
		Fingerprint: fingerprint,
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       cause,
	}
}

func (a *Adapter) classifyTextTransportError(
	err error,
	fingerprint string,
	dispatch bridge.DispatchCertainty,
) bridge.OpError {
	failure := a.classifyTransportError(err, "send_text", fingerprint)
	failure.Dispatch = dispatch
	a.reportIfAuthIndicting(failure)
	return failure
}

func notConnectedReactionError() bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_reaction",
		Fingerprint: "google_not_connected",
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       errors.New("Google Messages is not connected"),
	}
}

func preDispatchReactionError(fingerprint string, cause error) bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_reaction",
		Fingerprint: fingerprint,
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       cause,
	}
}

func (a *Adapter) classifyReactionTransportError(
	err error,
	fingerprint string,
	dispatch bridge.DispatchCertainty,
) bridge.OpError {
	failure := a.classifyTransportError(err, "send_reaction", fingerprint)
	failure.Dispatch = dispatch
	a.reportIfAuthIndicting(failure)
	return failure
}

func notConnectedReadError() bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "mark_read",
		Fingerprint: "google_not_connected",
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       errors.New("Google Messages is not connected"),
	}
}

func preDispatchReadError(fingerprint string, cause error) bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "mark_read",
		Fingerprint: fingerprint,
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       cause,
	}
}

func (a *Adapter) classifyReadTransportError(cli *client.Client, err error, fingerprint string) bridge.OpError {
	failure := a.classifyTransportError(err, "mark_read", fingerprint)
	// Deliberate idempotent-read divergence: even after libgm's transport call,
	// repeating a read receipt is harmless, so failures stay retryable as
	// DispatchNotCalled instead of becoming uncertain like text/media sends.
	failure.Dispatch = bridge.DispatchNotCalled
	a.reportAuthErrorForClient(cli, failure)
	return failure
}

func notConnectedDownloadError() bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "download_media",
		Fingerprint: "google_not_connected",
		Cause:       errors.New("Google Messages is not connected"),
	}
}

func preDownloadError(fingerprint string, cause error) bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "download_media",
		Fingerprint: fingerprint,
		Cause:       cause,
	}
}

func (a *Adapter) classifyDownloadTransportError(err error, fingerprint string) bridge.OpError {
	failure := a.classifyTransportError(err, "download_media", fingerprint)
	// Downloads are idempotent reads. The media service simply retries on a
	// later request, so the send-path Dispatch certainty does not apply here.
	failure.Dispatch = ""
	a.reportIfAuthIndicting(failure)
	return failure
}

func notConnectedMediaError() bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_media",
		Fingerprint: "google_not_connected",
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       errors.New("Google Messages is not connected"),
	}
}

func preDispatchMediaError(fingerprint string, cause error) bridge.OpError {
	return bridge.OpError{
		Class:       bridge.FailureTransient,
		Operation:   "send_media",
		Fingerprint: fingerprint,
		Dispatch:    bridge.DispatchNotCalled,
		Cause:       cause,
	}
}

func (a *Adapter) classifyMediaTransportError(
	err error,
	fingerprint string,
	dispatch bridge.DispatchCertainty,
) bridge.OpError {
	failure := a.classifyTransportError(err, "send_media", fingerprint)
	failure.Dispatch = dispatch
	a.reportIfAuthIndicting(failure)
	return failure
}

// reportIfAuthIndicting forwards only failures that indict the session itself
// (credential expiry / reauth / upgrade-required) to the lifecycle owner, where
// the supervisor routes them to repair or park — the C4 notify-on-auth-expiry
// contract. Plain transient send failures must never retire a healthy receive
// generation (the C4/C5/C6 lesson): a malformed conversation or media-server
// hiccup retrying every ~5s would otherwise bounce the Google connection
// indefinitely — the over-reconnect throttle vector the runbook warns about.
func (a *Adapter) reportIfAuthIndicting(failure bridge.OpError) {
	a.reportAuthErrorForClient(nil, failure)
}

func (a *Adapter) reportAuthErrorForClient(cli *client.Client, failure bridge.OpError) {
	switch failure.Class {
	case bridge.FailureCredentialsExpired,
		bridge.FailureReauthRequired,
		bridge.FailureUpgradeRequired:
		a.reportErrorForClient(cli, failure)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

var _ bridge.TextSender = (*Adapter)(nil)
var _ bridge.ReactionSender = (*Adapter)(nil)
var _ bridge.ReadReceiptSender = (*Adapter)(nil)
var _ bridge.MediaSender = (*Adapter)(nil)
var _ bridge.MediaDownloader = (*Adapter)(nil)
