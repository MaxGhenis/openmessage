package v2read

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
		UnreadCount:      0,
		SourcePlatform:   platformForBridgeKey(account.BridgeKey),
		IsFavorite:       conversation.IsFavorite,
		NotificationMode: string(conversation.NotificationMode),
	}
	if mapped.SourcePlatform == "sms" {
		// IdentityKey can strip the domain from a plus-prefixed email.
		for _, info := range infos {
			if _, ok := client.InternationalNumber(info.raw); !info.isSelf && !ok {
				mapped.HasNonPhonePeer = true
				break
			}
		}
	}
	return mapped, nil
}

type participantInfo struct {
	dto    participantDTO
	raw    string
	isSelf bool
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
			raw:    identity.RawValue,
			isSelf: identity.IsSelf,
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
// address so the thread is at least addressable by number.
func directPeerName(infos []participantInfo) string {
	for _, info := range infos {
		if info.isSelf {
			continue
		}
		if name := strings.TrimSpace(info.dto.Name); name != "" {
			return name
		}
		if number := strings.TrimSpace(info.dto.Number); number != "" {
			return number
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
	localIDByRemote := make(map[string]string, len(messages))
	pendingParentByKey := make(map[string]pendingParentCacheEntry)
	signalAliasByAccount := make(map[string]*sqlite.SignalAliasIndex)
	for _, message := range messages {
		messageIDs = append(messageIDs, message.MessageID)
		if key := replyRemoteLookupKey(message.AccountID, message.ConversationID, message.RemoteMessageID); key != "" {
			localIDByRemote[key] = message.MessageID
		}
	}
	reactions, err := s.reactions.ReactionsForMessages(context.Background(), messageIDs)
	if err != nil {
		return nil, fmt.Errorf("map messages: load reactions: %w", err)
	}
	mapped := make([]*db.Message, 0, len(messages))
	for _, message := range messages {
		dto, err := s.mapMessage(message, accounts, reactions[message.MessageID], localIDByRemote, pendingParentByKey, signalAliasByAccount)
		if err != nil {
			return nil, err
		}
		mapped = append(mapped, dto)
	}
	return mapped, nil
}

type pendingParentCacheEntry struct {
	found     bool
	messageID string
	remoteID  string
}

func replyRemoteLookupKey(accountID, conversationID, remoteMessageID string) string {
	accountID = strings.TrimSpace(accountID)
	conversationID = strings.TrimSpace(conversationID)
	remoteMessageID = strings.TrimSpace(remoteMessageID)
	if accountID == "" || conversationID == "" || remoteMessageID == "" {
		return ""
	}
	return accountID + "\x1f" + conversationID + "\x1f" + remoteMessageID
}

func (s *Source) mapMessage(
	message sqlite.Message,
	accounts map[string]sqlite.Account,
	reactionRows []sqlite.ReactionRow,
	localIDByRemote map[string]string,
	pendingParentByKey map[string]pendingParentCacheEntry,
	signalAliasByAccount map[string]*sqlite.SignalAliasIndex,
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
		replyRemote := *message.ReplyToRemoteID
		trimmedRemote := strings.TrimSpace(replyRemote)
		isSignal := dto.SourcePlatform == "signal"
		if pendingACI, pendingTS, isPendingACI := sqlite.ParseSignalPendingACIReply(trimmedRemote); isSignal && isPendingACI {
			dto.ReplyToID = ""
			if baseKey := replyRemoteLookupKey(message.AccountID, message.ConversationID, trimmedRemote); baseKey != "" {
				// Include excludeRemoteID in the cache key so exclusion-specific
				// positive or negative results for one message never contaminate
				// another message referencing the same pending token.
				key := baseKey + "\x1f" + strings.TrimSpace(message.RemoteMessageID)
				if entry, ok := pendingParentByKey[key]; ok {
					if entry.found && entry.messageID != message.MessageID && entry.remoteID != message.RemoteMessageID {
						dto.ReplyToID = entry.messageID
					}
				} else if s.messages != nil {
					parent, found, pErr := s.messages.ResolveSignalPendingACIParentCached(
						context.Background(),
						message.AccountID,
						message.ConversationID,
						pendingACI,
						pendingTS,
						message.RemoteMessageID,
						signalAliasByAccount,
					)
					if pErr != nil {
						return nil, fmt.Errorf("map message %q pending signal ACI reply %q: %w", message.MessageID, replyRemote, pErr)
					}
					if found && parent.MessageID != message.MessageID && parent.RemoteMessageID != message.RemoteMessageID {
						dto.ReplyToID = parent.MessageID
						if pendingParentByKey != nil {
							pendingParentByKey[key] = pendingParentCacheEntry{
								found:     true,
								messageID: parent.MessageID,
								remoteID:  parent.RemoteMessageID,
							}
						}
					} else if pendingParentByKey != nil {
						pendingParentByKey[key] = pendingParentCacheEntry{found: false}
					}
				}
			}
		} else {
			dto.ReplyToID = replyRemote
			if key := replyRemoteLookupKey(message.AccountID, message.ConversationID, replyRemote); key != "" {
				if localID, ok := localIDByRemote[key]; ok {
					dto.ReplyToID = localID
				} else if s.messages != nil {
					parent, err := s.messages.GetMessageByRemote(
						context.Background(),
						message.AccountID,
						message.ConversationID,
						trimmedRemote,
					)
					if err == nil {
						dto.ReplyToID = parent.MessageID
						if localIDByRemote != nil {
							localIDByRemote[key] = parent.MessageID
						}
					} else if errors.Is(err, sqlite.ErrNotFound) {
						if s.outbox != nil {
							row, oErr := s.outbox.FindByTransportRequestID(context.Background(), message.AccountID, trimmedRemote)
							if oErr == nil && row.LocalMessageID != nil && row.ConversationID == message.ConversationID {
								outParent, mErr := s.messages.GetMessage(context.Background(), *row.LocalMessageID)
								if mErr == nil && outParent.AccountID == message.AccountID && outParent.ConversationID == message.ConversationID {
									dto.ReplyToID = outParent.MessageID
									if localIDByRemote != nil {
										localIDByRemote[key] = outParent.MessageID
									}
								} else if mErr != nil && !errors.Is(mErr, sqlite.ErrNotFound) {
									return nil, fmt.Errorf("map message %q reply outbox parent %q: %w", message.MessageID, *row.LocalMessageID, mErr)
								}
							} else if oErr != nil && !errors.Is(oErr, sqlite.ErrNotFound) {
								return nil, fmt.Errorf("map message %q reply outbox alias %q: %w", message.MessageID, replyRemote, oErr)
							}
						}
					} else {
						return nil, fmt.Errorf("map message %q reply parent %q: %w", message.MessageID, replyRemote, err)
					}
				}
			}
		}
		if dto.ReplyToID == message.MessageID || (strings.TrimSpace(message.RemoteMessageID) != "" && dto.ReplyToID == message.RemoteMessageID) {
			dto.ReplyToID = ""
		}
	}
	if dto.IsFromMe {
		status, sentAtMS, repairedRemoteID, err := s.sendInfoForMessage(message)
		if err != nil {
			return nil, err
		}
		dto.Status = status
		dto.SentAtMS = sentAtMS
		if repairedRemoteID != "" {
			dto.SourceID = repairedRemoteID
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

// sendStatusForMessage maps an outgoing message's most recent outbox delivery
// state onto the legacy status vocabulary the web UI already renders
// (sending/sent/failed). It is deliberately honest per the durable-send
// contract: queued/dispatching/not_dispatched/uncertain all read as "sending"
// — never "failed" — because none of them is a settled failure and an
// ambiguous send must not be shown as failed. store_failed reads "sent"
// (the transport delivered; only the local record needs repair). Terminal
// rejected/canceled read "failed". Migrated outgoing rows without an outbox
// row preserve their carried legacy send status; incoming or non-migrated rows
// with no outbox row carry no status.
func (s *Source) sendInfoForMessage(message sqlite.Message) (string, int64, string, error) {
	if strings.TrimSpace(message.MessageID) == "" {
		return "", 0, "", nil
	}
	delivery, ok, err := s.outbox.LatestDeliveryForLocalMessage(
		context.Background(),
		message.AccountID,
		message.MessageID,
	)
	if err != nil {
		return "", 0, "", fmt.Errorf("map message %q send status: %w", message.MessageID, err)
	}
	if !ok {
		if message.LegacySendStatus != nil {
			raw := strings.TrimSpace(*message.LegacySendStatus)
			if raw != "" {
				switch {
				case bridge.IsFailedSendStatus(raw):
					return db.OutgoingSendStatusFailed, 0, "", nil
				case bridge.IsSendingSendStatus(raw):
					return db.OutgoingSendStatusSending, 0, "", nil
				default:
					return raw, 0, "", nil
				}
			}
		}
		return "", 0, "", nil
	}
	switch delivery.State {
	case sqlite.OutboxQueued, sqlite.OutboxDispatching, sqlite.OutboxNotDispatched, sqlite.OutboxUncertain:
		return db.OutgoingSendStatusSending, 0, "", nil
	case sqlite.OutboxConfirmed, sqlite.OutboxStoreFailed:
		sentAtMS := int64(0)
		if delivery.ConfirmedAtMS > message.OccurredAtMS {
			sentAtMS = delivery.ConfirmedAtMS
		}
		repairedRemoteID := ""
		if delivery.State == sqlite.OutboxStoreFailed {
			repairedRemoteID = strings.TrimSpace(delivery.ResultRemoteID)
		}
		return db.OutgoingSendStatusSent, sentAtMS, repairedRemoteID, nil
	case sqlite.OutboxRejected, sqlite.OutboxCanceled:
		return db.OutgoingSendStatusFailed, 0, "", nil
	default:
		return "", 0, "", nil
	}
}
