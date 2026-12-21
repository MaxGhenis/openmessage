package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

const (
	SignalJSONRPCCodec        = "signal.jsonrpc"
	SignalJSONRPCCodecVersion = uint32(1)
	signalTypingLifetime      = 10 * time.Second
)

type signalJSONRPCFrame struct {
	Account                string          `json:"account"`
	Line                   json.RawMessage `json:"line"`
	ResolvedSource         string          `json:"resolved_source"`
	ResolvedDestination    string          `json:"resolved_destination"`
	ResolvedReactionTarget string          `json:"resolved_reaction_target,omitempty"`
	ResolvedQuoteAuthor    string          `json:"resolved_quote_author,omitempty"`
	ResolvedConversationID string          `json:"resolved_conversation_id,omitempty"`
	// AttachmentErrors maps an attachment id in Line to the download failure
	// signal-cli logged for it while printing Line. Absent from frames whose
	// attachments all downloaded and from every frame captured before it
	// existed.
	AttachmentErrors map[string]string `json:"attachment_errors,omitempty"`
}

type signalDownloadOpaqueV1 struct {
	Version        int    `json:"v"`
	Kind           string `json:"kind"`
	AttachmentID   string `json:"att_id"`
	ConversationID string `json:"conversation_id"`
}

// SignalDecoder projects the byte-preserving signal.jsonrpc v1 codec into the
// normalized bridge event contract.
type SignalDecoder struct{}

var _ bridge.Decoder = (*SignalDecoder)(nil)

// NewSignalDecoder constructs the Signal durable-ingress decoder.
func NewSignalDecoder() *SignalDecoder {
	return &SignalDecoder{}
}

// BuildSignalIngress classifies a captured Signal line before durable append.
// Typing-only envelopes become ephemeral events; every other parsed envelope
// becomes one byte-preserving signal.jsonrpc record.
func BuildSignalIngress(
	accountID string,
	generation bridge.Generation,
	signalAccount string,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
	receivedAt time.Time,
) (*bridge.RawIngressRecord, *bridge.EphemeralEvent, error) {
	return BuildSignalIngressWithAttachmentErrors(
		accountID,
		generation,
		signalAccount,
		line,
		resolvedSource,
		resolvedDestination,
		nil,
		receivedAt,
	)
}

// BuildSignalIngressWithAttachmentErrors is BuildSignalIngress for a line
// whose receive call also reported attachment downloads that failed (keyed by
// attachment id, see signallive.IngressLine). The frame keeps them next to
// the line, so the decoder can record why those attachments never reached
// signal-cli's store.
func BuildSignalIngressWithAttachmentErrors(
	accountID string,
	generation bridge.Generation,
	signalAccount string,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
	attachmentErrors map[string]string,
	receivedAt time.Time,
) (*bridge.RawIngressRecord, *bridge.EphemeralEvent, error) {
	return BuildSignalIngressWithMetadata(
		accountID,
		generation,
		signalAccount,
		line,
		resolvedSource,
		resolvedDestination,
		"",
		attachmentErrors,
		receivedAt,
	)
}

// BuildSignalIngressWithMetadata extends BuildSignalIngressWithAttachmentErrors
// with optional ambiguity-preserving reaction target resolution captured at
// receive time.
func BuildSignalIngressWithMetadata(
	accountID string,
	generation bridge.Generation,
	signalAccount string,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
	resolvedReactionTarget string,
	attachmentErrors map[string]string,
	receivedAt time.Time,
) (*bridge.RawIngressRecord, *bridge.EphemeralEvent, error) {
	return BuildSignalIngressWithConversation(
		accountID,
		generation,
		signalAccount,
		line,
		resolvedSource,
		resolvedDestination,
		resolvedReactionTarget,
		"",
		attachmentErrors,
		receivedAt,
	)
}

// BuildSignalIngressWithConversation extends BuildSignalIngressWithMetadata
// with an optional capture-selected direct conversation ID (preserving an
// exclusive signal:<phone> thread when phone reuse switches the resolved sender
// to an explicit ACI).
func BuildSignalIngressWithConversation(
	accountID string,
	generation bridge.Generation,
	signalAccount string,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
	resolvedReactionTarget string,
	resolvedConversationID string,
	attachmentErrors map[string]string,
	receivedAt time.Time,
) (*bridge.RawIngressRecord, *bridge.EphemeralEvent, error) {
	return BuildSignalIngressWithQuoteAndConversation(
		accountID,
		generation,
		signalAccount,
		line,
		resolvedSource,
		resolvedDestination,
		resolvedReactionTarget,
		"",
		resolvedConversationID,
		attachmentErrors,
		receivedAt,
	)
}

// BuildSignalIngressWithQuoteAndConversation extends
// BuildSignalIngressWithConversation with optional ambiguity-preserving quote
// author resolution captured at receive time.
func BuildSignalIngressWithQuoteAndConversation(
	accountID string,
	generation bridge.Generation,
	signalAccount string,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
	resolvedReactionTarget string,
	resolvedQuoteAuthor string,
	resolvedConversationID string,
	attachmentErrors map[string]string,
	receivedAt time.Time,
) (*bridge.RawIngressRecord, *bridge.EphemeralEvent, error) {
	resolvedAccount, env, err := signallive.ParseReceiveEnvelope(signalAccount, line)
	if err != nil {
		return nil, nil, fmt.Errorf("classify Signal ingress: %w", err)
	}
	resolvedAccount = strings.TrimSpace(resolvedAccount)
	if resolvedAccount == "" {
		return nil, nil, fmt.Errorf("classify Signal ingress: account is empty")
	}
	if signalTypingOnly(&env) {
		source := resolvedSignalAddress(resolvedSource, signallive.EnvelopeSource(&env))
		groupID := ""
		if env.TypingMessage.GroupInfo != nil {
			groupID = strings.TrimSpace(env.TypingMessage.GroupInfo.GroupID)
		}
		convID := signallive.SignalConversationID(source, groupID)
		if groupID == "" && strings.TrimSpace(resolvedConversationID) != "" {
			convID = strings.TrimSpace(resolvedConversationID)
		}
		return nil, &bridge.EphemeralEvent{
			AccountID:  accountID,
			Generation: generation,
			Typing: &bridge.TypingEvent{
				RemoteConversationID: convID,
				Actor: bridge.IdentityRef{
					Raw:  source,
					Name: strings.TrimSpace(env.SourceName),
				},
				Typing:    strings.EqualFold(strings.TrimSpace(env.TypingMessage.Action), "started"),
				ExpiresAt: receivedAt.Add(signalTypingLifetime),
			},
		}, nil
	}

	payload, err := marshalSignalJSONRPCFrame(
		resolvedAccount,
		line,
		resolvedSource,
		resolvedDestination,
		resolvedReactionTarget,
		resolvedQuoteAuthor,
		resolvedConversationID,
		attachmentErrors,
	)
	if err != nil {
		return nil, nil, err
	}
	return &bridge.RawIngressRecord{
		AccountID:    accountID,
		Generation:   generation,
		DedupeKey:    signalDedupeKey(line),
		Codec:        SignalJSONRPCCodec,
		CodecVersion: SignalJSONRPCCodecVersion,
		ReceivedAt:   receivedAt,
		Payload:      payload,
	}, nil, nil
}

func signalTypingOnly(env *signallive.Envelope) bool {
	return env != nil && env.TypingMessage != nil && env.DataMessage == nil &&
		env.EditMessage == nil &&
		(env.SyncMessage == nil || env.SyncMessage.SentMessage == nil)
}

func marshalSignalJSONRPCFrame(
	account string,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
	resolvedReactionTarget string,
	resolvedQuoteAuthor string,
	resolvedConversationID string,
	attachmentErrors map[string]string,
) ([]byte, error) {
	if !json.Valid(line) {
		return nil, fmt.Errorf("encode Signal ingress: line is not valid JSON")
	}
	encodedAccount, err := json.Marshal(account)
	if err != nil {
		return nil, fmt.Errorf("encode Signal ingress account: %w", err)
	}
	encodedSource, err := json.Marshal(strings.TrimSpace(resolvedSource))
	if err != nil {
		return nil, fmt.Errorf("encode Signal ingress resolved source: %w", err)
	}
	encodedDestination, err := json.Marshal(strings.TrimSpace(resolvedDestination))
	if err != nil {
		return nil, fmt.Errorf("encode Signal ingress resolved destination: %w", err)
	}
	payload := make([]byte, 0, len(encodedAccount)+len(line)+len(encodedSource)+len(encodedDestination)+64)
	payload = append(payload, `{"account":`...)
	payload = append(payload, encodedAccount...)
	payload = append(payload, `,"line":`...)
	payload = append(payload, line...)
	payload = append(payload, `,"resolved_source":`...)
	payload = append(payload, encodedSource...)
	payload = append(payload, `,"resolved_destination":`...)
	payload = append(payload, encodedDestination...)
	if trimmedTarget := strings.TrimSpace(resolvedReactionTarget); trimmedTarget != "" {
		encodedTarget, err := json.Marshal(trimmedTarget)
		if err != nil {
			return nil, fmt.Errorf("encode Signal ingress resolved reaction target: %w", err)
		}
		payload = append(payload, `,"resolved_reaction_target":`...)
		payload = append(payload, encodedTarget...)
	}
	if trimmedQuote := strings.TrimSpace(resolvedQuoteAuthor); trimmedQuote != "" {
		encodedQuote, err := json.Marshal(trimmedQuote)
		if err != nil {
			return nil, fmt.Errorf("encode Signal ingress resolved quote author: %w", err)
		}
		payload = append(payload, `,"resolved_quote_author":`...)
		payload = append(payload, encodedQuote...)
	}
	if trimmedConv := strings.TrimSpace(resolvedConversationID); trimmedConv != "" {
		encodedConv, err := json.Marshal(trimmedConv)
		if err != nil {
			return nil, fmt.Errorf("encode Signal ingress resolved conversation id: %w", err)
		}
		payload = append(payload, `,"resolved_conversation_id":`...)
		payload = append(payload, encodedConv...)
	}
	if len(attachmentErrors) > 0 {
		// Only frames that carry failures change shape; every other frame
		// stays byte-identical to the frames captured before this field.
		encodedErrors, err := json.Marshal(attachmentErrors)
		if err != nil {
			return nil, fmt.Errorf("encode Signal ingress attachment errors: %w", err)
		}
		payload = append(payload, `,"attachment_errors":`...)
		payload = append(payload, encodedErrors...)
	}
	payload = append(payload, '}')
	return payload, nil
}

func signalDedupeKey(line []byte) string {
	var probe struct {
		Envelope signallive.Envelope `json:"envelope"`
		Result   *struct {
			Envelope signallive.Envelope `json:"envelope"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &probe); err == nil {
		envelope := probe.Envelope
		if envelope.Timestamp == 0 && strings.TrimSpace(signallive.EnvelopeSource(&envelope)) == "" && probe.Result != nil {
			envelope = probe.Result.Envelope
		}
		if source := strings.TrimSpace(signallive.EnvelopeSource(&envelope)); source != "" && envelope.Timestamp != 0 {
			// Dedupe deliberately uses only immutable raw envelope fields so
			// mutable contact resolution never splits WAL replays. When an
			// envelope carries both a phone number and an explicit ACI, include
			// both so simultaneous messages from distinct ACIs sharing a phone
			// stay separate without depending on contact cache state.
			aci := strings.TrimSpace(envelope.SourceServiceID)
			if aci == "" {
				aci = strings.TrimSpace(envelope.SourceUUID)
			}
			if aci != "" && !strings.HasPrefix(aci, "+") && strings.HasPrefix(source, "+") && !strings.EqualFold(aci, source) {
				return "env:" + source + ":" + aci + ":" + strconv.FormatInt(envelope.Timestamp, 10)
			}
			return "env:" + source + ":" + strconv.FormatInt(envelope.Timestamp, 10)
		}
	}
	sum := sha256.Sum256(line)
	return "line:" + hex.EncodeToString(sum[:8])
}

func resolvedSignalAddress(resolved string, raw string) string {
	if resolved = strings.TrimSpace(resolved); resolved != "" {
		return resolved
	}
	return strings.TrimSpace(raw)
}

func (d *SignalDecoder) Decode(
	_ context.Context,
	record bridge.RawIngressRecord,
) ([]bridge.Event, error) {
	if record.Codec != SignalJSONRPCCodec {
		return nil, fmt.Errorf("decode Signal ingress: codec %q is not %q", record.Codec, SignalJSONRPCCodec)
	}
	if record.CodecVersion != SignalJSONRPCCodecVersion {
		return nil, fmt.Errorf("decode Signal ingress: unsupported codec version %d", record.CodecVersion)
	}
	var frame signalJSONRPCFrame
	if err := json.Unmarshal(record.Payload, &frame); err != nil {
		return nil, fmt.Errorf("decode Signal ingress frame: %w", err)
	}
	frame.Account = strings.TrimSpace(frame.Account)
	if frame.Account == "" {
		return nil, fmt.Errorf("decode Signal ingress frame: account is empty")
	}
	if len(frame.Line) == 0 {
		return nil, fmt.Errorf("decode Signal ingress frame: line is missing")
	}
	account, env, err := signallive.ParseReceiveEnvelope(frame.Account, frame.Line)
	if err != nil {
		return nil, fmt.Errorf("decode Signal receive line: %w", err)
	}
	account = strings.TrimSpace(account)
	if account == "" {
		account = frame.Account
	}
	source := resolvedSignalAddress(frame.ResolvedSource, signallive.EnvelopeSource(&env))
	destination := ""
	if env.SyncMessage != nil {
		destination = resolvedSignalAddress(
			frame.ResolvedDestination,
			signallive.SentTarget(env.SyncMessage.SentMessage),
		)
	}

	events := make([]bridge.Event, 0, 3)
	if env.EditMessage != nil {
		event, err := decodeSignalEdit(account, &env, source, frame.ResolvedQuoteAuthor, frame.ResolvedConversationID)
		if err != nil {
			return nil, err
		}
		if event != nil {
			events = append(events, *event)
		}
	}
	if env.DataMessage != nil {
		event, err := decodeSignalData(account, &env, source, frame.ResolvedReactionTarget, frame.ResolvedQuoteAuthor, frame.ResolvedConversationID, frame.AttachmentErrors)
		if err != nil {
			return nil, err
		}
		if event != nil {
			events = append(events, *event)
		}
	}
	if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil {
		event, err := decodeSignalSent(account, &env, destination, frame.ResolvedReactionTarget, frame.ResolvedQuoteAuthor, frame.ResolvedConversationID, frame.AttachmentErrors)
		if err != nil {
			return nil, err
		}
		if event != nil {
			events = append(events, *event)
		}
	}
	return events, nil
}

func decodeSignalQuoteReply(
	account string,
	conversationID string,
	quote *signallive.QuotedMessage,
	resolvedQuoteAuthor string,
) (replyToRemoteID string, replyToAuthor string, replyToTimestampMS int64) {
	if quote == nil || quote.SentAtMS <= 0 {
		return "", "", 0
	}
	quoteAuthor := resolvedSignalAddress(resolvedQuoteAuthor, signallive.QuoteAuthor(quote))
	if quoteAuthor == "" {
		return "", "", 0
	}
	replyToTimestampMS = quote.SentAtMS
	if signallive.AddressesMatch(quoteAuthor, account) {
		return strconv.FormatInt(quote.SentAtMS, 10), quoteAuthor, replyToTimestampMS
	}
	remoteID := v2keys.SignalIncomingSourceID(conversationID, quoteAuthor, quote.SentAtMS)
	if key, err := v2keys.IdentityKey("", "signal", quoteAuthor); err == nil && (key.Kind == "signal_aci" || key.Kind == "e164") {
		replyToAuthor = quoteAuthor
	}
	return remoteID, replyToAuthor, replyToTimestampMS
}

func decodeSignalData(
	account string,
	env *signallive.Envelope,
	source string,
	resolvedReactionTarget string,
	resolvedQuoteAuthor string,
	resolvedConversationID string,
	attachmentErrors map[string]string,
) (*bridge.Event, error) {
	message := env.DataMessage
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, nil
	}
	groupID := ""
	if message.GroupInfo != nil {
		groupID = strings.TrimSpace(message.GroupInfo.GroupID)
	}
	conversationID := signallive.SignalConversationID(source, groupID)
	if groupID == "" && strings.TrimSpace(resolvedConversationID) != "" {
		conversationID = strings.TrimSpace(resolvedConversationID)
	}
	if message.Reaction != nil {
		occurredAt := env.Timestamp
		if occurredAt == 0 {
			occurredAt = message.Timestamp
		}
		return decodeSignalReaction(account, conversationID, source, strings.TrimSpace(env.SourceName), message.Reaction, resolvedReactionTarget, occurredAt, false), nil
	}
	if signallive.AddressesMatch(source, account) {
		return nil, nil
	}
	timestamp := message.Timestamp
	if timestamp == 0 {
		timestamp = env.Timestamp
	}
	if timestamp <= 0 {
		return nil, fmt.Errorf("decode Signal data message: timestamp is not positive")
	}
	attachments, err := signalAttachments(conversationID, message.Attachments, attachmentErrors)
	if err != nil {
		return nil, err
	}
	replyToRemoteID, replyToAuthor, replyToTS := decodeSignalQuoteReply(account, conversationID, message.Quote, resolvedQuoteAuthor)
	remoteMessageID := v2keys.SignalIncomingSourceID(conversationID, source, timestamp)
	if replyToRemoteID == remoteMessageID {
		replyToRemoteID, replyToAuthor, replyToTS = "", "", 0
	}
	return &bridge.Event{
		Kind: bridge.EventMessage,
		Message: &bridge.MessageEvent{
			RemoteConversationID: conversationID,
			RemoteMessageID:      remoteMessageID,
			Sender: bridge.IdentityRef{
				Raw:  source,
				Name: strings.TrimSpace(env.SourceName),
			},
			Direction:          "incoming",
			Body:               message.DisplayBody(),
			Attachments:        attachments,
			ReplyToRemoteID:    replyToRemoteID,
			ReplyToAuthor:      replyToAuthor,
			ReplyToTimestampMS: replyToTS,
			OccurredAt:         time.UnixMilli(timestamp),
		},
	}, nil
}

func decodeSignalEdit(
	account string,
	env *signallive.Envelope,
	source string,
	resolvedQuoteAuthor string,
	resolvedConversationID string,
) (*bridge.Event, error) {
	edit := env.EditMessage
	if edit.DataMessage == nil {
		return nil, nil
	}
	source = strings.TrimSpace(source)
	if source == "" || signallive.AddressesMatch(source, account) {
		return nil, nil
	}
	groupID := ""
	if edit.DataMessage.GroupInfo != nil {
		groupID = strings.TrimSpace(edit.DataMessage.GroupInfo.GroupID)
	}
	conversationID := signallive.SignalConversationID(source, groupID)
	if groupID == "" && strings.TrimSpace(resolvedConversationID) != "" {
		conversationID = strings.TrimSpace(resolvedConversationID)
	}
	if edit.TargetSentTimestamp <= 0 {
		return nil, fmt.Errorf("decode Signal edit message: target timestamp is not positive")
	}
	occurredAt := edit.DataMessage.Timestamp
	if occurredAt == 0 {
		occurredAt = env.Timestamp
	}
	var targetAuthor string
	var targetTimestampMS int64
	if !strings.HasPrefix(source, "+") {
		targetAuthor = source
		targetTimestampMS = edit.TargetSentTimestamp
	}
	remoteMessageID := v2keys.SignalIncomingSourceID(
		conversationID,
		source,
		edit.TargetSentTimestamp,
	)
	replyToRemoteID, replyToAuthor, replyToTS := decodeSignalQuoteReply(
		account,
		conversationID,
		edit.DataMessage.Quote,
		resolvedQuoteAuthor,
	)
	if replyToRemoteID == remoteMessageID {
		replyToRemoteID, replyToAuthor, replyToTS = "", "", 0
	}
	return &bridge.Event{
		Kind: bridge.EventMessageMutation,
		MessageMutation: &bridge.MessageMutationEvent{
			RemoteConversationID: conversationID,
			RemoteMessageID:      remoteMessageID,
			TargetAuthor:         targetAuthor,
			TargetTimestampMS:    targetTimestampMS,
			Kind:                 "edit",
			Body:                 edit.DataMessage.DisplayBody(),
			ReplyToRemoteID:      replyToRemoteID,
			ReplyToAuthor:        replyToAuthor,
			ReplyToTimestampMS:   replyToTS,
			OccurredAt:           time.UnixMilli(occurredAt),
		},
	}, nil
}

func decodeSignalSent(
	account string,
	env *signallive.Envelope,
	target string,
	resolvedReactionTarget string,
	resolvedQuoteAuthor string,
	resolvedConversationID string,
	attachmentErrors map[string]string,
) (*bridge.Event, error) {
	sent := env.SyncMessage.SentMessage
	// Synced outgoing edits are persisted in v2 directly by Worker.applyEvents
	// (via ApplySignalEditMutation) so their edit timestamps are recorded
	// monotonically without altering SignalDecoder's generic event stream.
	if sent.EditMessage != nil {
		return nil, nil
	}
	groupID := ""
	if sent.GroupInfo != nil {
		groupID = strings.TrimSpace(sent.GroupInfo.GroupID)
	}
	target = strings.TrimSpace(target)
	if target == "" && groupID == "" {
		return nil, nil
	}
	conversationID := signallive.SignalConversationID(target, groupID)
	if groupID == "" && strings.TrimSpace(resolvedConversationID) != "" {
		conversationID = strings.TrimSpace(resolvedConversationID)
	}
	if sent.Reaction != nil {
		occurredAt := env.Timestamp
		if occurredAt == 0 {
			occurredAt = sent.Timestamp
		}
		return decodeSignalReaction(account, conversationID, account, "", sent.Reaction, resolvedReactionTarget, occurredAt, true), nil
	}
	timestamp := sent.Timestamp
	if timestamp == 0 {
		timestamp = env.Timestamp
	}
	if timestamp <= 0 {
		return nil, fmt.Errorf("decode Signal sent message: timestamp is not positive")
	}
	attachments, err := signalAttachments(conversationID, sent.Attachments, attachmentErrors)
	if err != nil {
		return nil, err
	}
	replyToRemoteID, replyToAuthor, replyToTS := decodeSignalQuoteReply(account, conversationID, sent.Quote, resolvedQuoteAuthor)
	sentRemoteID := strconv.FormatInt(timestamp, 10)
	if replyToRemoteID == sentRemoteID {
		replyToRemoteID, replyToAuthor, replyToTS = "", "", 0
	}
	return &bridge.Event{
		Kind: bridge.EventMessage,
		Message: &bridge.MessageEvent{
			RemoteConversationID: conversationID,
			RemoteMessageID:      sentRemoteID,
			Sender:               bridge.IdentityRef{Raw: account, IsSelf: true},
			Direction:            "outgoing",
			Body:                 sent.DisplayBody(),
			Attachments:          attachments,
			ReplyToRemoteID:      replyToRemoteID,
			ReplyToAuthor:        replyToAuthor,
			ReplyToTimestampMS:   replyToTS,
			OccurredAt:           time.UnixMilli(timestamp),
		},
	}, nil
}

func decodeSignalReaction(
	account string,
	conversationID string,
	actor string,
	actorName string,
	reaction *signallive.Reaction,
	resolvedReactionTarget string,
	timestamp int64,
	actorIsSelf bool,
) *bridge.Event {
	targetTimestamp := signallive.ReactionTargetTimestamp(reaction)
	if targetTimestamp <= 0 {
		return nil
	}
	targetAuthor := resolvedSignalAddress(resolvedReactionTarget, signallive.ReactionTargetAuthor(reaction, account))
	targetRemoteID := v2keys.SignalIncomingSourceID(conversationID, targetAuthor, targetTimestamp)
	reactionTargetAuthor := ""
	var reactionTargetTS int64
	if signallive.AddressesMatch(targetAuthor, account) {
		targetRemoteID = strconv.FormatInt(targetTimestamp, 10)
		reactionTargetAuthor = targetAuthor
	} else if key, err := v2keys.IdentityKey("", "signal", targetAuthor); err == nil && (key.Kind == "signal_aci" || key.Kind == "e164") {
		// Preserve explicit non-self ACI and E.164 target authors + timestamps
		// so the worker can match a verified self alias or displaced-account
		// outgoing numeric message when no incoming row holds the hashed ID.
		reactionTargetAuthor = targetAuthor
		reactionTargetTS = targetTimestamp
	}
	action := bridge.ReactionAdd
	if reaction.IsRemove {
		action = bridge.ReactionRemove
	}
	emoji := strings.TrimSpace(reaction.Emoji)
	if !reaction.IsRemove && emoji == "" {
		// Out-of-contract signal-cli frame: removals are explicit via isRemove.
		// WhatsApp's empty-emoji=remove convention does not apply here.
		return nil
	}
	return &bridge.Event{
		Kind: bridge.EventReaction,
		Reaction: &bridge.ReactionEvent{
			RemoteConversationID:  conversationID,
			TargetRemoteMessageID: targetRemoteID,
			TargetAuthor:          reactionTargetAuthor,
			TargetTimestampMS:     reactionTargetTS,
			Actor: bridge.IdentityRef{
				Raw:    strings.TrimSpace(actor),
				Name:   strings.TrimSpace(actorName),
				IsSelf: actorIsSelf,
			},
			Emoji:      emoji,
			Action:     action,
			OccurredAt: time.UnixMilli(timestamp),
		},
	}
}

func signalAttachments(
	conversationID string,
	attachments []signallive.Attachment,
	attachmentErrors map[string]string,
) ([]bridge.Attachment, error) {
	result := make([]bridge.Attachment, 0, len(attachments))
	for _, attachment := range attachments {
		attachmentID := strings.TrimSpace(attachment.ID)
		if attachmentID == "" {
			continue
		}
		remoteRef, err := json.Marshal(signalDownloadOpaqueV1{
			Version:        1,
			Kind:           "remote",
			AttachmentID:   attachmentID,
			ConversationID: conversationID,
		})
		if err != nil {
			return nil, fmt.Errorf("encode Signal attachment %q: %w", attachmentID, err)
		}
		var size int64
		if attachment.Size != nil && *attachment.Size > 0 {
			size = *attachment.Size
		}
		result = append(result, bridge.Attachment{
			RemoteID:       attachmentID,
			RemoteRef:      remoteRef,
			Filename:       strings.TrimSpace(attachment.Filename),
			MIME:           strings.TrimSpace(attachment.ContentType),
			Size:           size,
			TransportError: strings.TrimSpace(attachmentErrors[attachmentID]),
		})
	}
	return result, nil
}
