package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

var getOrCreateGoogleGroupConversationV2 = func(a *app.App, phones []string) (*gmproto.Conversation, error) {
	cli := a.GetClient()
	if cli == nil {
		return nil, fmt.Errorf(app.ErrNotConnected)
	}
	response, err := cli.GM.GetOrCreateConversation(context.Background(), &gmproto.GetOrCreateConversationRequest{
		Numbers: app.NewContactNumbers(phones),
	})
	if err != nil {
		return nil, err
	}
	return response.GetConversation(), nil
}

var getOrCreateGoogleGroupConversationLegacy = func(ctx context.Context, cli *client.Client, phones []string) (*gmproto.GetOrCreateConversationResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return cli.GM.GetOrCreateConversation(ctx, &gmproto.GetOrCreateConversationRequest{
		Numbers: app.NewContactNumbers(phones),
	})
}

var sendGoogleGroupMessageLegacy = func(ctx context.Context, cli *client.Client, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return cli.GM.SendMessage(ctx, payload)
}

func sendGroupMessageTool(v2Enabled ...bool) mcp.Tool {
	description := "Send a text message to a group conversation (MMS group). Creates the group if it doesn't exist."
	options := []mcp.ToolOption{
		mcp.WithDescription(description),
		mcp.WithString("phone_numbers", mcp.Required(), mcp.Description(`JSON array of phone numbers with country code, e.g. ["+15551234567", "+15559876543"]`)),
		mcp.WithString("message", mcp.Required(), mcp.Description("Message text to send")),
	}
	if v2Requested(v2Enabled) {
		options[0] = mcp.WithDescription(description + v2DeliveryDescription)
		options = append(options, mcp.WithString("idempotency_key", mcp.Description(v2IdempotencyDescription)))
	}
	options = append(options,
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
	)
	return mcp.NewTool("send_group_message", options...)
}

func sendGroupMessageHandler(a *app.App, v2Options ...*V2Dependencies) server.ToolHandlerFunc {
	v2 := activeV2(v2Options)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		phonesRaw := strArg(args, "phone_numbers")
		message := strArg(args, "message")

		if phonesRaw == "" {
			return errorResult("phone_numbers is required"), nil
		}
		if message == "" {
			return errorResult("message is required"), nil
		}

		var phones []string
		if err := json.Unmarshal([]byte(phonesRaw), &phones); err != nil {
			return errorResult(fmt.Sprintf("phone_numbers must be a JSON array of strings: %v", err)), nil
		}
		if len(phones) < 2 {
			return errorResult("phone_numbers must contain at least 2 numbers for a group message"), nil
		}
		distinctPhones := make([]string, 0, len(phones))
		seenIndex := make(map[string]int, len(phones))
		for _, p := range phones {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" {
				continue
			}
			key := trimmed
			if digits := digitsOnly(trimmed); digits != "" {
				key = digits
			}
			if idx, dup := seenIndex[key]; dup {
				// Preserve a verified E.164 spelling regardless of input order
				// when the caller lists both plain and "+" forms of the same number.
				if _, prevOK := canonicalE164Phone(distinctPhones[idx]); !prevOK {
					if _, curOK := canonicalE164Phone(trimmed); curOK {
						distinctPhones[idx] = trimmed
					}
				}
				continue
			}
			seenIndex[key] = len(distinctPhones)
			distinctPhones = append(distinctPhones, trimmed)
		}
		if len(distinctPhones) < 2 {
			return errorResult("phone_numbers must contain at least 2 distinct numbers for a group message"), nil
		}
		phones = distinctPhones
		if v2 != nil {
			startVer, startChanges := a.GoogleConversationCache().WriteToken()
			conv, err := getOrCreateGoogleGroupConversationV2(a, phones)
			if err != nil {
				if !a.HandleGoogleAuthExpiredError(err) {
					a.RecordGoogleSendError(err)
				}
				return errorResult(fmt.Sprintf("failed to get/create group conversation: %v", err)), nil
			}
			if conv == nil || strings.TrimSpace(conv.GetConversationID()) == "" {
				return errorResult("no conversation ID returned by Google Messages"), nil
			}
			a.SeedGoogleConversationIfUnchanged(conv, startVer, startChanges)
			if !conv.GetIsGroupChat() {
				return errorResult("Google Messages returned a direct conversation instead of a group"), nil
			}
			targetID := conv.GetConversationID()
			if v2.V2Primary {
				ensured, err := ensureV2GoogleConversation(ctx, v2, conv, phones...)
				if err != nil {
					return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
				}
				targetID = ensured
			} else if err := upsertGoogleConversation(a, conv); err != nil {
				return errorResult(fmt.Sprintf("failed to persist conversation: %v", err)), nil
			}
			return submitV2Text(ctx, a, v2, args, targetID, message), nil
		}

		cli := a.GetClient()
		if cli == nil {
			return errorResult(app.ErrNotConnected), nil
		}

		startVer, startChanges := a.GoogleConversationCache().WriteToken()
		convResp, err := getOrCreateGoogleGroupConversationLegacy(ctx, cli, phones)
		if err != nil {
			if !a.HandleGoogleAuthExpiredError(err) {
				a.RecordGoogleSendError(err)
			}
			return errorResult(fmt.Sprintf("failed to get/create group conversation: %v", err)), nil
		}

		conv := convResp.GetConversation()
		if conv == nil || strings.TrimSpace(conv.GetConversationID()) == "" {
			return errorResult("no conversation ID returned by Google Messages"), nil
		}
		a.SeedGoogleConversationIfUnchanged(conv, startVer, startChanges)
		if !conv.GetIsGroupChat() {
			return errorResult("Google Messages returned a direct conversation instead of a group"), nil
		}

		dispatch, resp, err := app.DispatchGoogleWithTmpAlias(a.Store, a.Logger, conv.GetConversationID(), "", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
			payload := app.BuildSendPayloadWithTmpID(conv.GetConversationID(), message, "", "", nil, wireTmpID)
			return sendGoogleGroupMessageLegacy(ctx, cli, payload)
		})
		if err != nil {
			a.GoogleConversationCache().Invalidate(conv.GetConversationID())
			if !a.HandleGoogleAuthExpiredError(err) {
				a.RecordGoogleSendError(err)
			}
			return errorResult(fmt.Sprintf("failed to send group message: %v", err)), nil
		}
		// Surface a carrier/Google rejection instead of reporting success on a
		// non-SUCCESS status (matches the 1:1 send path).
		if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
			a.GoogleConversationCache().Invalidate(conv.GetConversationID())
			a.RecordGoogleSendOutcomeWithPhone(false, a.GooglePhoneResponding())
			return errorResult(app.GoogleSendRejectedMessage(resp.GetStatus().String(), a.GooglePhoneResponding())), nil
		}
		a.RecordGoogleSendOutcome(true)

		// Persist so the group send appears in local history (like 1:1 sends).
		if _, err := a.Store.RecordOutgoingMessageForWireTmpID(&db.Message{
			MessageID:      dispatch.LocalMessageID,
			ConversationID: conv.GetConversationID(),
			Body:           message,
			IsFromMe:       true,
			TimestampMS:    time.Now().UnixMilli(),
			Status:         "OUTGOING_SENDING",
			SourcePlatform: "sms",
		}, dispatch.WireTmpID, ""); err != nil {
			return errorResult(fmt.Sprintf("group message sent but failed to persist: %v", err)), nil
		}

		return textResult(fmt.Sprintf("Group message sent to %s: %s", strings.Join(phones, ", "), message)), nil
	}
}
