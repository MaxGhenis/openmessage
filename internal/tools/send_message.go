package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

var (
	sendWhatsAppText = func(a *app.App, conversationID, body, replyToID string) (*db.Message, error) {
		return a.SendWhatsAppText(conversationID, body, replyToID)
	}
	sendSignalText = func(a *app.App, conversationID, body, replyToID string) (*db.Message, error) {
		return a.SendSignalText(conversationID, body, replyToID)
	}
	getOrCreateGoogleConversation = func(a *app.App, phone string) (*gmproto.Conversation, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(app.ErrNotConnected)
		}
		convResp, err := cli.GM.GetOrCreateConversation(context.Background(), &gmproto.GetOrCreateConversationRequest{
			Numbers: app.NewContactNumbers([]string{phone}),
		})
		if err != nil {
			return nil, err
		}
		return convResp.GetConversation(), nil
	}
	sendGoogleTextPayload = func(a *app.App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(app.ErrNotConnected)
		}
		return cli.GM.SendMessage(context.Background(), payload)
	}
)

func sendMessageTool(v2Enabled ...bool) mcp.Tool {
	description := "Send a direct text message across supported platforms. Defaults to SMS/RCS when no platform is specified."
	options := []mcp.ToolOption{
		mcp.WithDescription(description),
		mcp.WithString("phone_number", mcp.Description("Legacy alias for recipient. For SMS/RCS use a phone number with country code (e.g., +15551234567).")),
		mcp.WithString("recipient", mcp.Description("Recipient identifier. Use a phone number for SMS/RCS or Signal, and a phone number or WhatsApp JID for WhatsApp.")),
		mcp.WithString("platform", mcp.Description("Target platform: sms, rcs, whatsapp, or signal. Defaults to sms.")),
		mcp.WithString("message", mcp.Required(), mcp.Description("Message text to send")),
	}
	if v2Requested(v2Enabled) {
		options[0] = mcp.WithDescription(description + v2DeliveryDescription)
		options = append(options,
			mcp.WithString("reply_to_id", mcp.Description(sendMessageReplyToIDDescription)),
			mcp.WithString("idempotency_key", mcp.Description(v2IdempotencyDescription)),
		)
	}
	options = append(options,
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
	)
	return mcp.NewTool("send_message", options...)
}

// sendMessageReplyToIDDescription documents reply_to_id on the v2
// send_message descriptor. send_message finds its conversation from the
// recipient, so the reply target must belong to that thread.
const sendMessageReplyToIDDescription = "Optional message_id of the message to quote-reply to, as get_conversation and search_messages return it. It must name a message of the thread this send goes to (this recipient on this platform); the app refuses any other ID as reply_target_unavailable and sends nothing. Prefer send_to_conversation for a reply in a thread you already have. SMS/RCS replies are refused here because resolving a thread from a phone number could create or pick the wrong thread before checking the reply target, and the legacy send route refuses every reply_to_id; neither drops it."

// directSMSReplyRefusal is why send_message refuses reply_to_id over SMS/RCS.
// Resolving a thread from a phone number could ask the phone to get or create
// a thread or match an unintended thread before the outbox checks the reply
// target against it. send_to_conversation names the thread up front.
const directSMSReplyRefusal = "Message NOT sent: send_message can't quote-reply over SMS/RCS. Resolving a thread from a phone number would happen before checking the reply target against that thread. Use send_to_conversation with reply_to_id and the conversation_id that get_conversation or search_messages gave for the message."

func sendMessageHandler(a *app.App, v2Options ...*V2Dependencies) server.ToolHandlerFunc {
	v2 := activeV2(v2Options)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		recipient := firstNonEmpty(strings.TrimSpace(strArg(args, "recipient")), strings.TrimSpace(strArg(args, "phone_number")))
		platform := normalizeDirectSendPlatform(strArg(args, "platform"))
		message := strArg(args, "message")

		if recipient == "" {
			return errorResult("recipient or phone_number is required"), nil
		}
		if message == "" {
			return errorResult("message is required"), nil
		}
		replyToID, err := replyToIDArg(args)
		if err != nil {
			return errorResult(err.Error()), nil
		}

		switch platform {
		case "whatsapp":
			conversationID, name, number, isGroup, err := canonicalWhatsAppDirectConversation(recipient)
			if err != nil {
				return errorResult(err.Error()), nil
			}
			if v2 != nil {
				targetID := conversationID
				if replyToID != "" {
					if v2.V2Primary {
						existing, err := v2read.New(v2.V2Store).GetConversation(conversationID)
						if err != nil {
							if errors.Is(err, sql.ErrNoRows) || errors.Is(err, sqlite.ErrNotFound) {
								return replyTargetUnavailableResult(conversationID, replyToID, ""), nil
							}
							return errorResult(fmt.Sprintf("resolve whatsapp conversation: %v", err)), nil
						}
						if existing == nil {
							return replyTargetUnavailableResult(conversationID, replyToID, ""), nil
						}
						targetID = existing.ConversationID
					} else {
						existing, err := a.Store.GetConversation(conversationID)
						if err != nil {
							return errorResult(fmt.Sprintf("resolve whatsapp conversation: %v", err)), nil
						}
						if existing == nil {
							return replyTargetUnavailableResult(conversationID, replyToID, ""), nil
						}
					}
					return submitV2Text(ctx, a, v2, args, targetID, message, replyToID), nil
				}
				if v2.V2Primary {
					var participants []v2wire.ParticipantSeed
					if !isGroup {
						peerRaw := v2wire.NormalizeWhatsAppSeedPeer(conversationID)
						if peerRaw != "" {
							participants = append(participants, v2wire.ParticipantSeed{Raw: peerRaw, Name: name})
						}
					}
					ensured, err := v2wire.EnsureConversationContext(ctx, v2.V2Store, v2wire.ConversationSeed{
						Platform:             "whatsapp",
						RemoteConversationID: conversationID,
						Title:                name,
						IsGroup:              isGroup,
						Participants:         participants,
					})
					if err != nil {
						return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
					}
					targetID = ensured.ConversationID
				} else if err := ensureDirectConversationExists(a, conversationID, "whatsapp", name, number, isGroup, time.Now().UnixMilli()); err != nil {
					return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
				}
				return submitV2Text(ctx, a, v2, args, targetID, message, replyToID), nil
			}
			if replyToID != "" {
				return errorResult(legacyReplyRefusal), nil
			}
			msg, err := sendWhatsAppText(a, conversationID, message, "")
			if err != nil {
				return errorResult(fmt.Sprintf("failed to send: %v", err)), nil
			}
			if err := ensureDirectConversationExists(a, conversationID, "whatsapp", name, number, isGroup, msg.TimestampMS); err != nil {
				return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
			}
			if err := a.Store.RecordOutgoingMessage(msg, ""); err != nil {
				return errorResult(fmt.Sprintf("failed to persist sent message: %v", err)), nil
			}
			return structuredResult(map[string]any{
				"ok": true,
				"conversation": conversationSummary{
					ConversationID: conversationID,
					Name:           name,
					SourcePlatform: "whatsapp",
					IsGroup:        isGroup,
				},
				"message": summarizeSentMessage(msg),
			}, fmt.Sprintf("Message sent to %s", name)), nil
		case "signal":
			conversationID, name, number, isGroup, err := canonicalSignalDirectConversation(recipient)
			if err != nil {
				return errorResult(err.Error()), nil
			}
			if v2 != nil {
				targetID := conversationID
				if replyToID != "" {
					if v2.V2Primary {
						existing, err := v2read.New(v2.V2Store).GetConversation(conversationID)
						if err != nil {
							if errors.Is(err, sql.ErrNoRows) || errors.Is(err, sqlite.ErrNotFound) {
								return replyTargetUnavailableResult(conversationID, replyToID, ""), nil
							}
							return errorResult(fmt.Sprintf("resolve signal conversation: %v", err)), nil
						}
						if existing == nil {
							return replyTargetUnavailableResult(conversationID, replyToID, ""), nil
						}
						targetID = existing.ConversationID
					} else {
						existing, err := a.Store.GetConversation(conversationID)
						if err != nil {
							return errorResult(fmt.Sprintf("resolve signal conversation: %v", err)), nil
						}
						if existing == nil {
							return replyTargetUnavailableResult(conversationID, replyToID, ""), nil
						}
					}
					return submitV2Text(ctx, a, v2, args, targetID, message, replyToID), nil
				}
				if v2.V2Primary {
					var participants []v2wire.ParticipantSeed
					if !isGroup && number != "" {
						participants = append(participants, v2wire.ParticipantSeed{Raw: number, Name: name})
					}
					ensured, err := v2wire.EnsureConversationContext(ctx, v2.V2Store, v2wire.ConversationSeed{
						Platform:             "signal",
						RemoteConversationID: conversationID,
						Title:                name,
						IsGroup:              isGroup,
						Participants:         participants,
					})
					if err != nil {
						return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
					}
					targetID = ensured.ConversationID
				} else if err := ensureDirectConversationExists(a, conversationID, "signal", name, number, isGroup, time.Now().UnixMilli()); err != nil {
					return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
				}
				return submitV2Text(ctx, a, v2, args, targetID, message, replyToID), nil
			}
			if replyToID != "" {
				return errorResult(legacyReplyRefusal), nil
			}
			msg, err := sendSignalText(a, conversationID, message, "")
			if err != nil {
				return errorResult(fmt.Sprintf("failed to send: %v", err)), nil
			}
			if err := ensureDirectConversationExists(a, conversationID, "signal", name, number, isGroup, msg.TimestampMS); err != nil {
				return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
			}
			if err := a.Store.RecordOutgoingMessage(msg, ""); err != nil {
				return errorResult(fmt.Sprintf("failed to persist sent message: %v", err)), nil
			}
			return structuredResult(map[string]any{
				"ok": true,
				"conversation": conversationSummary{
					ConversationID: conversationID,
					Name:           name,
					SourcePlatform: "signal",
					IsGroup:        isGroup,
				},
				"message": summarizeSentMessage(msg),
			}, fmt.Sprintf("Message sent to %s", name)), nil
		case "sms":
			// Validate the recipient is a phone number before resolving it.
			// Google's GetOrCreateConversation will otherwise normalize an
			// arbitrary/name-like string against the address book and can
			// silently resolve to an unintended conversation — then send.
			if !looksLikePhoneNumber(recipient) {
				return errorResult(fmt.Sprintf("SMS recipient must be a phone number with country code (e.g. +15551234567), got %q", recipient)), nil
			}
			if replyToID != "" {
				if v2 == nil {
					return errorResult(legacyReplyRefusal), nil
				}
				return errorResult(directSMSReplyRefusal), nil
			}
			conv, err := getOrCreateGoogleConversation(a, recipient)
			if err != nil {
				if !a.HandleGoogleAuthExpiredError(err) {
					a.RecordGoogleSendError(err)
				}
				return errorResult(fmt.Sprintf("failed to get/create conversation: %v", err)), nil
			}
			if conv == nil || strings.TrimSpace(conv.GetConversationID()) == "" {
				return errorResult("no conversation ID returned by Google Messages"), nil
			}
			if v2 != nil {
				targetID := conv.GetConversationID()
				if v2.V2Primary {
					ensured, err := ensureV2GoogleConversation(ctx, v2, conv, recipient)
					if err != nil {
						return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
					}
					targetID = ensured
				} else if err := upsertGoogleConversation(a, conv); err != nil {
					return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
				}
				// No reply here: the route refused reply_to_id above.
				return submitV2Text(ctx, a, v2, args, targetID, message, ""), nil
			}
			if err := upsertGoogleConversation(a, conv); err != nil {
				return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
			}
			myParticipantID, simPayload := app.ExtractSIMAndParticipant(conv)
			payload := app.BuildSendPayload(conv.GetConversationID(), message, "", myParticipantID, simPayload)
			resp, err := sendGoogleTextPayload(a, payload)
			if err != nil {
				if !a.HandleGoogleAuthExpiredError(err) {
					a.RecordGoogleSendError(err)
				}
				return errorResult(fmt.Sprintf("failed to send: %v", err)), nil
			}
			if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
				a.RecordGoogleSendOutcomeWithPhone(false, a.GooglePhoneResponding())
				return errorResult(app.GoogleSendRejectedMessage(resp.GetStatus().String(), a.GooglePhoneResponding())), nil
			}
			a.RecordGoogleSendOutcome(true)
			now := time.Now().UnixMilli()
			if err := a.Store.RecordOutgoingMessage(&db.Message{
				MessageID:      payload.TmpID,
				ConversationID: conv.GetConversationID(),
				Body:           message,
				IsFromMe:       true,
				TimestampMS:    now,
				Status:         "OUTGOING_SENDING",
				SourcePlatform: "sms",
			}, ""); err != nil {
				return errorResult(fmt.Sprintf("failed to persist sent message: %v", err)), nil
			}
			storedMsg, err := a.Store.GetMessageByID(payload.TmpID)
			if err != nil {
				return errorResult(fmt.Sprintf("failed to load sent message: %v", err)), nil
			}
			persistedConv, err := a.Store.GetConversation(conv.GetConversationID())
			if err != nil {
				return errorResult(fmt.Sprintf("failed to load conversation: %v", err)), nil
			}
			return structuredResult(map[string]any{
				"ok":           true,
				"conversation": summarizeConversation(persistedConv),
				"message":      summarizeSentMessage(storedMsg),
			}, fmt.Sprintf("Message sent to %s", firstNonEmpty(conv.GetName(), recipient))), nil
		default:
			return errorResult(fmt.Sprintf("unsupported platform %q (supported: sms, whatsapp, signal)", platform)), nil
		}
	}
}

func normalizeDirectSendPlatform(platform string) string {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "", "sms", "rcs", "google", "google_messages", "gmessages":
		return "sms"
	case "whatsapp", "signal":
		return strings.ToLower(strings.TrimSpace(platform))
	default:
		return strings.ToLower(strings.TrimSpace(platform))
	}
}

func canonicalWhatsAppDirectConversation(recipient string) (conversationID, name, number string, isGroup bool, err error) {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(recipient), "whatsapp:"))
	if raw == "" {
		return "", "", "", false, fmt.Errorf("whatsapp recipient is required")
	}
	if strings.Contains(raw, "@") {
		normalized := v2wire.NormalizeWhatsAppSeedPeer(raw)
		isGroup = strings.HasSuffix(strings.ToLower(normalized), "@g.us")
		if !isGroup && strings.HasPrefix(normalized, "+") {
			number = normalized
			name = number
			return "whatsapp:" + strings.TrimPrefix(normalized, "+") + "@s.whatsapp.net", name, number, false, nil
		}
		name = normalized
		return "whatsapp:" + strings.ToLower(normalized), name, number, isGroup, nil
	}
	digits := digitsOnly(raw)
	if digits == "" {
		return "", "", "", false, fmt.Errorf("invalid WhatsApp recipient: %s", recipient)
	}
	number = "+" + digits
	return "whatsapp:" + digits + "@s.whatsapp.net", number, number, false, nil
}

func canonicalSignalDirectConversation(recipient string) (conversationID, name, number string, isGroup bool, err error) {
	raw := strings.TrimSpace(recipient)
	if raw == "" {
		return "", "", "", false, fmt.Errorf("signal recipient is required")
	}
	switch {
	case strings.HasPrefix(raw, "signal-group:"):
		groupID := strings.TrimSpace(strings.TrimPrefix(raw, "signal-group:"))
		if groupID == "" {
			return "", "", "", false, fmt.Errorf("signal group id is required")
		}
		return "signal-group:" + groupID, groupID, "", true, nil
	case strings.HasPrefix(raw, "group:"):
		groupID := strings.TrimSpace(strings.TrimPrefix(raw, "group:"))
		if groupID == "" {
			return "", "", "", false, fmt.Errorf("signal group id is required")
		}
		return "signal-group:" + groupID, groupID, "", true, nil
	case strings.HasPrefix(raw, "signal:"):
		address := normalizeSignalDirectAddress(strings.TrimPrefix(raw, "signal:"))
		if address == "" {
			return "", "", "", false, fmt.Errorf("signal recipient is required")
		}
		return "signal:" + address, address, address, false, nil
	default:
		address := normalizeSignalDirectAddress(raw)
		if address == "" {
			return "", "", "", false, fmt.Errorf("signal recipient is required")
		}
		return "signal:" + address, address, address, false, nil
	}
}

func normalizeSignalDirectAddress(raw string) string {
	address := strings.TrimSpace(raw)
	if address == "" {
		return ""
	}
	if key, err := v2keys.IdentityKey("", "signal", address); err == nil && (key.Kind == "e164" || key.Kind == "signal_aci") {
		return key.Canonical
	}
	return address
}

func ensureDirectConversationExists(a *app.App, conversationID, platform, name, number string, isGroup bool, ts int64) error {
	if existing, err := a.Store.GetConversation(conversationID); err == nil && existing != nil {
		return nil
	}
	participantsJSON := "[]"
	if !isGroup && strings.TrimSpace(number) != "" {
		if b, err := json.Marshal([]map[string]string{{
			"name":   firstNonEmpty(strings.TrimSpace(name), strings.TrimSpace(number)),
			"number": strings.TrimSpace(number),
		}}); err == nil {
			participantsJSON = string(b)
		}
	}
	return a.Store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           firstNonEmpty(strings.TrimSpace(name), conversationID),
		IsGroup:        isGroup,
		Participants:   participantsJSON,
		LastMessageTS:  ts,
		SourcePlatform: platform,
	})
}

func upsertGoogleConversation(a *app.App, conv *gmproto.Conversation) error {
	if conv == nil {
		return fmt.Errorf("conversation is nil")
	}
	type participantInfo struct {
		Name   string `json:"name"`
		Number string `json:"number"`
		IsMe   bool   `json:"is_me,omitempty"`
	}
	participantsJSON := "[]"
	if ps := conv.GetParticipants(); len(ps) > 0 {
		infos := make([]participantInfo, 0, len(ps))
		for _, p := range ps {
			info := participantInfo{
				Name: p.GetFullName(),
				IsMe: p.GetIsMe(),
			}
			if id := p.GetID(); id != nil {
				info.Number = id.GetNumber()
			}
			if info.Number == "" {
				info.Number = p.GetFormattedNumber()
			}
			infos = append(infos, info)
		}
		if b, err := json.Marshal(infos); err == nil {
			participantsJSON = string(b)
		}
	}
	lastTS := conv.GetLastMessageTimestamp() / 1000
	if lastTS == 0 {
		lastTS = time.Now().UnixMilli()
	}
	return a.Store.UpsertConversation(&db.Conversation{
		ConversationID: conv.GetConversationID(),
		Name:           firstNonEmpty(conv.GetName(), conv.GetConversationID()),
		IsGroup:        conv.GetIsGroupChat(),
		Participants:   participantsJSON,
		LastMessageTS:  lastTS,
		SourcePlatform: "sms",
	})
}

func ensureV2GoogleConversation(ctx context.Context, v2 *V2Dependencies, conv *gmproto.Conversation, fallbackPhones ...string) (string, error) {
	if v2 == nil || v2.V2Store == nil {
		return "", fmt.Errorf("v2 store is unavailable")
	}
	title := strings.TrimSpace(conv.GetName())
	participants := make([]v2wire.ParticipantSeed, 0, len(conv.GetParticipants())+len(fallbackPhones))
	providerPeerSet := make(map[string]struct{}, len(conv.GetParticipants()))
	hasProviderPeer := false
	// Match live Google ingest's exact wire-field precedence (raw ID.Number != ""
	// before FormattedNumber) and fail closed on any ambiguous local-format phone
	// number, whitespace ID, or incomplete group roster so seeded keys always
	// match live ingest and partial group rows can never enter SQLite.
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
		if !p.GetIsMe() && title == "" {
			title = firstNonEmpty(p.GetFullName(), formatted, strings.TrimSpace(rawIDNumber))
		}
		wireRaw := rawIDNumber
		if wireRaw == "" {
			wireRaw = rawFormatted
		}
		if wireRaw == "" {
			if !p.GetIsMe() && conv.GetIsGroupChat() {
				return "", fmt.Errorf("Google Messages returned an incomplete group participant roster")
			}
			continue
		}
		_, formattedIsE164 := canonicalE164Phone(formatted)
		canonical, ok := canonicalGoogleSeedParticipant(wireRaw, !p.GetIsMe() && !formattedIsE164)
		if !ok {
			if p.GetIsMe() {
				continue
			}
			return "", fmt.Errorf("Google Messages returned an ambiguous non-E.164 participant address %q", wireRaw)
		}
		if !p.GetIsMe() {
			hasProviderPeer = true
			providerPeerSet[canonical] = struct{}{}
		}
		participants = append(participants, v2wire.ParticipantSeed{
			Raw:    canonical,
			Name:   p.GetFullName(),
			IsSelf: p.GetIsMe(),
		})
	}
	if conv.GetIsGroupChat() && hasProviderPeer && len(fallbackPhones) > 0 {
		for _, phone := range fallbackPhones {
			canonical, ok := canonicalE164Phone(phone)
			if !ok {
				return "", fmt.Errorf("group recipient %q must be canonical E.164", phone)
			}
			if _, present := providerPeerSet[canonical]; !present {
				return "", fmt.Errorf("Google Messages group response omitted requested recipient %s", canonical)
			}
		}
	}
	hasPeer := hasProviderPeer
	if !hasPeer {
		for _, phone := range fallbackPhones {
			canonical, ok := canonicalE164Phone(phone)
			if !ok {
				if conv.GetIsGroupChat() {
					return "", fmt.Errorf("group recipient %q must be canonical E.164", phone)
				}
				continue
			}
			if title == "" {
				title = canonical
			}
			participants = append(participants, v2wire.ParticipantSeed{
				Raw:  canonical,
				Name: title,
			})
			hasPeer = true
		}
	}
	if !hasPeer {
		return "", fmt.Errorf("Google Messages returned no verified participant identity")
	}
	ensured, err := v2wire.EnsureConversationContext(ctx, v2.V2Store, v2wire.ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: conv.GetConversationID(),
		Title:                title,
		IsGroup:              conv.GetIsGroupChat(),
		// Never let an unverified caller fallback reactivate a displaced thread.
		RosterIncomplete: !hasProviderPeer,
		Participants:     participants,
	})
	if err != nil {
		return "", err
	}
	return ensured.ConversationID, nil
}

// canonicalGoogleSeedParticipant accepts unambiguous canonical Google wire
// addresses (E.164 phone numbers, emails, or short codes <= 6 digits when no
// conflicting international FormattedNumber is present). Local-format phone
// strings lacking a country code (e.g. "555-0104" or a 4-digit national number
// alongside an E.164 FormattedNumber) return false so seeding fails closed.
func canonicalGoogleSeedParticipant(raw string, allowShortCode bool) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if canonical, ok := canonicalE164Phone(trimmed); ok {
		return canonical, true
	}
	if strings.Contains(trimmed, "@") {
		return strings.ToLower(trimmed), true
	}
	if allowShortCode {
		digits := digitsOnly(trimmed)
		if digits != "" && digits == trimmed && len(digits) <= 6 {
			return digits, true
		}
	}
	return "", false
}

func canonicalE164Phone(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "+") {
		return "", false
	}
	var digits strings.Builder
	for _, r := range trimmed[1:] {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return "", false
		}
	}
	if digits.Len() < 7 || digits.Len() > 15 {
		return "", false
	}
	return "+" + digits.String(), true
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func digitsOnly(value string) string {
	var b strings.Builder
	for _, r := range value {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// looksLikePhoneNumber reports whether s is plausibly an E.164-style phone
// number: 7–15 digits (after stripping +, spaces, dashes, parens) and no
// letters. Rejects names like "Mom" or "John Smith" that would otherwise be
// resolved against the address book and could send to the wrong contact.
func looksLikePhoneNumber(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return false
		}
	}
	digits := digitsOnly(s)
	return len(digits) >= 7 && len(digits) <= 15
}
