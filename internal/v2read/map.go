package v2read

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// participantDTO mirrors the legacy participants JSON, including the
// is_me flag readers use to tell the account owner from the peer.
type participantDTO struct {
	Name   string `json:"name"`
	Number string `json:"number"`
	IsMe   bool   `json:"is_me,omitempty"`
}

type reactionDTO struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

func platformForBridgeKey(bridgeKey string) string {
	bridgeKey = strings.TrimSpace(bridgeKey)
	switch bridgeKey {
	case "google_messages":
		return "sms"
	case "whatsmeow":
		return "whatsapp"
	case "signal_cli":
		return "signal"
	case "gchat", "imessage":
		return bridgeKey
	default:
		return bridgeKey
	}
}

func (s *Source) accountIndex() (map[string]sqlite.Account, error) {
	accounts, err := s.store.ListAccounts()
	if err != nil {
		return nil, err
	}
	index := make(map[string]sqlite.Account, len(accounts))
	for _, account := range accounts {
		index[account.AccountID] = account
	}
	return index, nil
}

func (s *Source) mapConversation(
	conversation sqlite.Conversation,
	accounts map[string]sqlite.Account,
) (*db.Conversation, error) {
	account, ok := accounts[conversation.AccountID]
	if !ok {
		return nil, fmt.Errorf(
			"map conversation %q: account %q is missing",
			conversation.ConversationID,
			conversation.AccountID,
		)
	}
	infos, err := s.participantInfos(conversation.ConversationID)
	if err != nil {
		return nil, err
	}
	participants, err := participantsJSON(conversation.ConversationID, infos)
	if err != nil {
		return nil, err
	}
	name := conversation.Title
	if name == "" && conversation.Kind != sqlite.ConversationKindGroup {
		// Direct conversations have no title of their own; the legacy DTO
		// names them after the remote peer, so v2 reads must too or 1:1
		// threads render blank and unfindable in every conversation list.
		name = directPeerName(infos)
	}
	mapped := &db.Conversation{
		ConversationID:   conversation.ConversationID,
		Name:             name,
		IsGroup:          conversation.Kind == sqlite.ConversationKindGroup,
		Participants:     participants,
		LastMessageTS:    conversation.LastMessageAtMS,
		SourcePlatform:   platformForBridgeKey(account.BridgeKey),
		IsFavorite:       conversation.IsFavorite,
		NotificationMode: string(conversation.NotificationMode),
		Tab:              conversation.TabID,
	}
	archived, err := s.archived(conversation)
	if err != nil {
		return nil, fmt.Errorf("map conversation %q: %w", conversation.ConversationID, err)
	}
	if archived {
		mapped.Tab = db.TabArchive
	}
	if mapped.SourcePlatform == "sms" {
		mapped.Recipients = googleRecipients(conversation.Kind, infos)
		// Older versions stored an email that starts with "+" as its digits alone.
		for _, info := range infos {
			if _, ok := client.InternationalNumber(info.raw); !info.isSelf && !ok {
				mapped.HasNonPhonePeer = true
				break
			}
		}
	}
	return mapped, nil
}

// archived reports whether a conversation is in Archive. An incoming message
// later than its archive time brings it back, unless its mode is muted or
// mentions-only: there the archive time decides, even for a mention.
func (s *Source) archived(conversation sqlite.Conversation) (bool, error) {
	at := conversation.ArchivedAtMS
	if at == nil || conversation.LastMessageAtMS <= *at || conversation.NotificationMode != sqlite.NotificationModeAll {
		return at != nil, nil
	}
	newer, err := s.messages.HasIncomingAfter(context.Background(), conversation.ConversationID, *at)
	return !newer, err
}

// googleRecipients says who a message to a Google chat reaches, as a short
// value a client sends back with a message. A changed value refuses the
// message, so private text can't follow a chat that became a group (#380).
// People join and leave groups, so a group is only "group". A direct chat
// with nobody to name, such as one with yourself, is only "direct". The people
// are hashed: the value shows no number.
func googleRecipients(kind sqlite.ConversationKind, infos []participantInfo) string {
	if kind == sqlite.ConversationKindGroup {
		return "group"
	}
	var addresses []string
	for _, info := range infos {
		address := strings.TrimSpace(info.dto.Number)
		// Older versions stored an email that starts with "+" as its digits alone.
		if raw := strings.TrimSpace(info.raw); strings.Contains(raw, "@") {
			address = strings.ToLower(raw)
		}
		if info.isActive && !info.isSelf && address != "" && !strings.HasPrefix(address, legacyParticipantPrefix) {
			addresses = append(addresses, address)
		}
	}
	if len(addresses) == 0 {
		return "direct"
	}
	sort.Strings(addresses)
	sum := sha256.Sum256([]byte(strings.Join(slices.Compact(addresses), "\x1f")))
	return "direct:" + hex.EncodeToString(sum[:16])
}

// GoogleRecipients is the db.Conversation.Recipients value of a Google chat
// with these peers, its active participants other than the account itself.
func GoogleRecipients(kind sqlite.ConversationKind, peers []sqlite.Identity) string {
	infos := make([]participantInfo, 0, len(peers))
	for _, peer := range peers {
		infos = append(infos, participantInfo{
			dto: participantDTO{Number: peer.CanonicalValue}, raw: peer.RawValue, isActive: true,
		})
	}
	return googleRecipients(kind, infos)
}

type participantInfo struct {
	dto      participantDTO
	raw      string
	isSelf   bool
	isActive bool
}

func (s *Source) participantInfos(conversationID string) ([]participantInfo, error) {
	participants, err := s.store.ListParticipants(conversationID)
	if err != nil {
		return nil, fmt.Errorf("map conversation %q participants: %w", conversationID, err)
	}
	infos := make([]participantInfo, 0, len(participants))
	for _, participant := range participants {
		identity, err := s.store.GetIdentity(participant.IdentityID)
		if err != nil {
			return nil, fmt.Errorf(
				"map conversation %q participant %q: %w",
				conversationID,
				participant.IdentityID,
				err,
			)
		}
		name := strings.TrimSpace(participant.DisplayName)
		if name == "" {
			name = identity.DisplayName
		}
		infos = append(infos, participantInfo{
			dto: participantDTO{
				Name:   name,
				Number: identity.CanonicalValue,
				IsMe:   identity.IsSelf,
			},
			raw:      identity.RawValue,
			isSelf:   identity.IsSelf,
			isActive: participant.IsActive,
		})
	}
	return infos, nil
}

func participantsJSON(conversationID string, infos []participantInfo) (string, error) {
	dtos := make([]participantDTO, 0, len(infos))
	for _, info := range infos {
		dtos = append(dtos, info.dto)
	}
	encoded, err := json.Marshal(dtos)
	if err != nil {
		return "", fmt.Errorf("map conversation %q participants: %w", conversationID, err)
	}
	return string(encoded), nil
}

// directPeerName picks the display name for a direct conversation from its
// remote peer, preferring the peer's name and falling back to the canonical
// address so the thread is at least addressable by number. A peer who left
// names it only if nobody else can: googleRecipients counts the active ones.
func directPeerName(infos []participantInfo) string {
	for _, active := range []bool{true, false} {
		for _, info := range infos {
			if info.isSelf || info.isActive != active {
				continue
			}
			if name := strings.TrimSpace(info.dto.Name); name != "" {
				return name
			}
			if number := strings.TrimSpace(info.dto.Number); number != "" {
				return number
			}
		}
	}
	return ""
}

func (s *Source) mapMessages(
	messages []sqlite.Message,
) ([]*db.Message, error) {
	accounts, err := s.accountIndex()
	if err != nil {
		return nil, fmt.Errorf("map messages: %w", err)
	}
	messageIDs := make([]string, 0, len(messages))
	for _, message := range messages {
		messageIDs = append(messageIDs, message.MessageID)
	}
	reactions, err := s.reactions.ReactionsForMessages(context.Background(), messageIDs)
	if err != nil {
		return nil, fmt.Errorf("map messages: load reactions: %w", err)
	}
	mapped := make([]*db.Message, 0, len(messages))
	for _, message := range messages {
		dto, err := s.mapMessage(message, accounts, reactions[message.MessageID])
		if err != nil {
			return nil, err
		}
		mapped = append(mapped, dto)
	}
	return mapped, nil
}

func (s *Source) mapMessage(
	message sqlite.Message,
	accounts map[string]sqlite.Account,
	reactionRows []sqlite.ReactionRow,
) (*db.Message, error) {
	account, ok := accounts[message.AccountID]
	if !ok {
		return nil, fmt.Errorf(
			"map message %q: account %q is missing",
			message.MessageID,
			message.AccountID,
		)
	}
	dto := &db.Message{
		MessageID:      message.MessageID,
		ConversationID: message.ConversationID,
		Body:           message.Body,
		TimestampMS:    message.OccurredAtMS,
		IsFromMe:       message.Direction == sqlite.MessageDirectionOutgoing,
		MentionsMe:     message.MentionsMe,
		SourcePlatform: platformForBridgeKey(account.BridgeKey),
		SourceID:       message.RemoteMessageID,
		Edited:         message.State == sqlite.MessageStateEdited,
	}
	reactionJSON, err := mapReactions(reactionRows)
	if err != nil {
		return nil, fmt.Errorf("map message %q reactions: %w", message.MessageID, err)
	}
	dto.Reactions = reactionJSON
	if message.SenderIdentityID != nil {
		identity, err := s.store.GetIdentity(*message.SenderIdentityID)
		if err != nil {
			return nil, fmt.Errorf(
				"map message %q sender %q: %w",
				message.MessageID,
				*message.SenderIdentityID,
				err,
			)
		}
		dto.SenderNumber = identity.CanonicalValue
		dto.SenderName = identity.DisplayName
	}
	if message.ReplyToRemoteID != nil {
		dto.ReplyToID = *message.ReplyToRemoteID
	}
	if dto.IsFromMe {
		send, err := s.sendInfoForMessage(message, account.BridgeKey)
		if err != nil {
			return nil, err
		}
		dto.Status = send.status
		dto.SentAtMS = send.sentAtMS
		dto.SendError = send.failure
		dto.RetryOutboxID = send.retryOutboxID
		// On WhatsApp and Signal, the send response carries the permanent remote ID directly.
		// On Google (sms), only expose idempotency_key when reconciliation matched by exact ID
		// (send response or TmpID echo), not content/time fallback or legacy unknown rows.
		if dto.SourcePlatform == "whatsapp" || dto.SourcePlatform == "signal" ||
			(dto.SourcePlatform == "sms" && send.exactReconciled) {
			dto.IdempotencyKey = send.idempotencyKey
		}
		if send.repairedRemoteID != "" {
			dto.SourceID = send.repairedRemoteID
		}
	}
	attachment, ok, err := s.messageAttachment(context.Background(), message.MessageID)
	if err != nil {
		return nil, err
	}
	if ok {
		dto.MediaID = fmt.Sprintf("v2msg:%s:%d", message.MessageID, attachment.Ordinal)
		dto.MimeType = attachment.MIME
		dto.MediaVersion = attachmentMediaVersion(attachment)
		if reason, unavailable := attachment.UnavailableReasonAt(s.now()); unavailable {
			if reason == "" {
				reason = "this app has no copy of this attachment"
			}
			dto.MediaUnavailable = reason
		}
	}
	return dto, nil
}

func mapReactions(rows []sqlite.ReactionRow) (string, error) {
	if len(rows) == 0 {
		return "", nil
	}
	type group struct {
		dto   reactionDTO
		first int64
		seen  map[string]struct{}
	}
	groups := map[string]*group{}
	for _, row := range rows {
		item := groups[row.Emoji]
		if item == nil {
			item = &group{dto: reactionDTO{Emoji: row.Emoji}, first: row.OccurredAtMS, seen: map[string]struct{}{}}
			groups[row.Emoji] = item
		}
		actor := row.ReactorLabel
		if row.ReactorIsSelf {
			actor = "me"
		} else if row.ReactorCanonical != "" {
			actor = row.ReactorCanonical
		}
		if actor != "" {
			if _, ok := item.seen[actor]; !ok {
				item.seen[actor] = struct{}{}
				item.dto.Actors = append(item.dto.Actors, actor)
			}
		}
		item.dto.Count++
	}
	ordered := make([]*group, 0, len(groups))
	for _, item := range groups {
		ordered = append(ordered, item)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].first != ordered[j].first {
			return ordered[i].first < ordered[j].first
		}
		return ordered[i].dto.Emoji < ordered[j].dto.Emoji
	})
	dtos := make([]reactionDTO, 0, len(ordered))
	for _, item := range ordered {
		dtos = append(dtos, item.dto)
	}
	encoded, err := json.Marshal(dtos)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (s *Source) messageAttachment(
	ctx context.Context,
	messageID string,
) (sqlite.MessageAttachment, bool, error) {
	// R2 historical migration and every current decoder number attachments from
	// zero, so ordinal zero is the canonical legacy MediaID representative.
	attachment, err := s.attachments.GetForDownload(ctx, messageID, 0)
	if errors.Is(err, sql.ErrNoRows) {
		return sqlite.MessageAttachment{}, false, nil
	}
	if err != nil {
		return sqlite.MessageAttachment{}, false, fmt.Errorf(
			"map message %q attachment: %w",
			messageID,
			err,
		)
	}
	return attachment, true, nil
}

// attachmentMediaVersion names the transport media an attachment's bytes come
// from: a short digest of its remote ID, empty while it has none. It changes
// when the reference does (Google names a message's media in a later update
// of it) and stays the same across the download itself, so a client reloads
// an attachment only when there is something new to load.
func attachmentMediaVersion(attachment sqlite.MessageAttachment) string {
	remoteID := strings.TrimSpace(attachment.RemoteID)
	if remoteID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(remoteID))
	return hex.EncodeToString(sum[:6])
}

// sendInfo is what an outgoing message's latest send says about it.
type sendInfo struct {
	status           string
	sentAtMS         int64
	repairedRemoteID string
	idempotencyKey   string
	exactReconciled  bool
	failure          string // why it was not sent, in words
	retryOutboxID    string // the send to retry, when that is safe and could work
}

// sendInfoForMessage maps an outgoing message's most recent outbox delivery
// state onto the legacy status vocabulary the web UI already renders
// (sending/sent/failed). It is deliberately honest per the durable-send
// contract: queued/dispatching/not_dispatched/uncertain all read as "sending"
// — never "failed" — because none of them is a settled failure and an
// ambiguous send must not be shown as failed. store_failed reads "sent"
// (the transport delivered; only the local record needs repair). Terminal
// rejected/canceled read "failed". Migrated outgoing rows without an outbox
// row preserve their carried legacy send status; incoming or non-migrated rows
// with no outbox row carry no status.
//
// The idempotency key is the client's, given only when the send
// went out and the message is certainly its own: confirmed with the remote ID
// the message has, or store_failed (accepted, but not yet recorded on the
// message). The outbox row is read after the message. That can't give a wrong
// key: from these states a row only goes from store_failed to confirmed, or
// gets the ID the phone gave the message, and stays the same send with the same
// key. A message read before its confirmation gets the key next time.
func (s *Source) sendInfoForMessage(message sqlite.Message, bridgeKey string) (sendInfo, error) {
	if strings.TrimSpace(message.MessageID) == "" {
		return sendInfo{}, nil
	}
	delivery, ok, err := s.outbox.LatestDeliveryForLocalMessage(
		context.Background(),
		message.AccountID,
		message.MessageID,
	)
	if err != nil {
		return sendInfo{}, fmt.Errorf("map message %q send status: %w", message.MessageID, err)
	}
	if !ok {
		if message.LegacySendStatus != nil {
			raw := strings.TrimSpace(*message.LegacySendStatus)
			if raw != "" {
				switch {
				case bridge.IsFailedSendStatus(raw):
					return sendInfo{status: db.OutgoingSendStatusFailed}, nil
				case bridge.IsSendingSendStatus(raw):
					return sendInfo{status: db.OutgoingSendStatusSending}, nil
				default:
					return sendInfo{status: raw}, nil
				}
			}
		}
		return sendInfo{}, nil
	}
	switch delivery.State {
	case sqlite.OutboxQueued, sqlite.OutboxDispatching, sqlite.OutboxNotDispatched, sqlite.OutboxUncertain:
		return sendInfo{status: db.OutgoingSendStatusSending}, nil
	case sqlite.OutboxConfirmed, sqlite.OutboxStoreFailed:
		sentAtMS := int64(0)
		if delivery.ConfirmedAtMS > message.OccurredAtMS {
			sentAtMS = delivery.ConfirmedAtMS
		}
		idempotencyKey := delivery.IdempotencyKey
		if strings.HasPrefix(idempotencyKey, "internal/") ||
			strings.HasPrefix(idempotencyKey, "sched:") || // a migrated scheduled send's own ID
			(delivery.State == sqlite.OutboxConfirmed && delivery.ResultRemoteID != message.RemoteMessageID) {
			idempotencyKey = ""
		}
		repairedRemoteID := ""
		if delivery.State == sqlite.OutboxStoreFailed {
			repairedRemoteID = strings.TrimSpace(delivery.ResultRemoteID)
		}
		return sendInfo{
			status:           db.OutgoingSendStatusSent,
			sentAtMS:         sentAtMS,
			repairedRemoteID: repairedRemoteID,
			idempotencyKey:   idempotencyKey,
			exactReconciled:  delivery.ReconciliationSource == string(sqlite.ReconciliationSourceExact),
		}, nil
	case sqlite.OutboxCanceled:
		return sendInfo{status: db.OutgoingSendStatusFailed, failure: "Canceled before it was sent."}, nil
	case sqlite.OutboxRejected:
		info := sendInfo{status: db.OutgoingSendStatusFailed}
		words, retry := bridge.DescribeSendFailure(bridgeKey, delivery.ErrorClass, delivery.ErrorCode, delivery.ErrorDetail)
		info.failure = words
		if !retry {
			return info, nil
		}
		block, err := s.outbox.RetryBlocked(context.Background(), delivery.OutboxID)
		if err != nil {
			return sendInfo{}, fmt.Errorf("map message %q send status: %w", message.MessageID, err)
		}
		switch block {
		case "":
			info.retryOutboxID = delivery.OutboxID
		case sqlite.RetryBlockedRecipients:
			// The words ask for a retry that can't be given any more.
			info.failure = bridge.SendRecipientsUnclear
		default:
			info.failure = "Not sent."
		}
		return info, nil
	default:
		return sendInfo{}, nil
	}
}
