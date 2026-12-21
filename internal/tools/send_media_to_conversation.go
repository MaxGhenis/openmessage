package tools

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/v2read"
	"github.com/maxghenis/openmessage/internal/v2wire"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

var (
	sendWhatsAppMediaMessage = func(ctx context.Context, a *app.App, conversationID string, data []byte, filename, mimeType, caption, replyToID string) (*db.Message, error) {
		return a.SendWhatsAppMediaContext(ctx, conversationID, data, filename, mimeType, caption, replyToID)
	}
	sendSignalMediaMessage = func(a *app.App, conversationID string, data []byte, filename, mimeType, caption, replyToID string) (*db.Message, error) {
		return a.SendSignalMedia(conversationID, data, filename, mimeType, caption, replyToID)
	}
	uploadGoogleMedia = func(a *app.App, data []byte, filename, mimeType string) (*gmproto.MediaContent, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(app.ErrNotConnected)
		}
		return cli.GM.UploadMedia(context.Background(), data, filename, mimeType)
	}
	getGoogleConversation = func(a *app.App, conversationID string) (*gmproto.Conversation, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(app.ErrNotConnected)
		}
		return cli.GM.GetConversation(context.Background(), conversationID)
	}
	sendGoogleMediaMessage = func(a *app.App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(app.ErrNotConnected)
		}
		return cli.GM.SendMessage(context.Background(), payload)
	}
)

func sendMediaToConversationTool(v2Enabled ...bool) mcp.Tool {
	description := "Send a media attachment to an existing conversation by conversation ID across supported platforms"
	options := []mcp.ToolOption{
		mcp.WithDescription(description),
		mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Existing conversation ID from list_conversations or get_conversation")),
		mcp.WithString("file_path", mcp.Required(), mcp.Description("Absolute or relative path to the local file to send")),
		mcp.WithString("caption", mcp.Description("Optional caption for platforms that support media captions")),
		mcp.WithString("mime_type", mcp.Description("Optional MIME type override, for example image/png")),
		mcp.WithString("reply_to_id", mcp.Description("Optional message ID to reply to when the platform supports media replies")),
	}
	if v2Requested(v2Enabled) {
		options[0] = mcp.WithDescription(description + v2DeliveryDescription)
		options = append(options, mcp.WithString("idempotency_key", mcp.Description(v2IdempotencyDescription)))
	}
	options = append(options,
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
	)
	return mcp.NewTool("send_media_to_conversation", options...)
}

// mediaTargetConversation loads the conversation a media send targets from
// the store whose IDs that send takes. Legacy sends, and v2 sends that mirror
// legacy state, take legacy IDs. A v2-primary send takes v2 IDs, which the
// legacy store doesn't hold; the outbox then checks the ID itself.
func mediaTargetConversation(a *app.App, v2 *V2Dependencies, conversationID string) (*db.Conversation, error) {
	if v2 == nil || !v2.V2Primary {
		return a.Store.GetConversation(conversationID)
	}
	return v2read.New(v2.V2Store).GetConversation(conversationID)
}

// maxMediaUploadBytes bounds a single MCP media send. It mirrors the HTTP
// upload cap so an MCP client cannot read an arbitrarily large local file fully
// into memory and take the backend down.
const maxMediaUploadBytes = 128 << 20

var afterMCPMediaPreflightHook func(conversationID string)

func sendMediaToConversationHandler(a *app.App, v2Options ...*V2Dependencies) server.ToolHandlerFunc {
	v2 := activeV2(v2Options)
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		conversationID := strings.TrimSpace(strArg(args, "conversation_id"))
		filePath := strArg(args, "file_path")
		caption := strArg(args, "caption")
		mimeType := strArg(args, "mime_type")
		replyToID := strArg(args, "reply_to_id")

		if conversationID == "" {
			return errorResult("conversation_id is required"), nil
		}
		if filePath == "" {
			return errorResult("file_path is required"), nil
		}

		if refusal := conversationSendRefusal(v2PrimaryReads(v2), conversationID); refusal != "" {
			return errorResult(refusal), nil
		}
		conv, err := mediaTargetConversation(a, v2, conversationID)
		if err != nil {
			return errorResult(fmt.Sprintf("failed to load conversation: %v", err)), nil
		}
		if conv == nil {
			return errorResult(fmt.Sprintf("conversation %s not found", conversationID)), nil
		}
		if afterMCPMediaPreflightHook != nil {
			afterMCPMediaPreflightHook(conversationID)
		}

		if info, err := os.Stat(filePath); err != nil {
			return errorResult(fmt.Sprintf("stat file: %v", err)), nil
		} else if info.IsDir() {
			return errorResult("file_path must point to a file"), nil
		} else if info.Size() > maxMediaUploadBytes {
			return errorResult(fmt.Sprintf("file too large (%d bytes; limit %d MB)", info.Size(), maxMediaUploadBytes>>20)), nil
		}
		if v2 != nil {
			return submitV2MediaFile(ctx, a, v2, args, conversationID, conv, filePath, mimeType, caption, replyToID), nil
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return errorResult(fmt.Sprintf("read file: %v", err)), nil
		}
		filename := filepath.Base(filePath)
		if filename == "." || filename == string(filepath.Separator) || filename == "" {
			return errorResult("file_path must point to a file"), nil
		}
		mimeType = detectMediaMimeType(filename, data, mimeType)

		switch conv.SourcePlatform {
		case "whatsapp":
			if whatsapplive.RequiresGIFTranscoder(mimeType, data) && !whatsapplive.HasMediaTranscoder(mimeType, data) {
				return errorResult("ffmpeg is required on the host to send animated GIFs on WhatsApp"), nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return errorResult(fmt.Sprintf("failed to send media: %v", ctxErr)), nil
			}
			msg, err := sendWhatsAppMediaMessage(ctx, a, conversationID, data, filename, mimeType, caption, replyToID)
			if err != nil {
				return errorResult(fmt.Sprintf("failed to send media: %v", err)), nil
			}
			if err := a.Store.RecordOutgoingMessage(msg, ""); err != nil {
				return errorResult(fmt.Sprintf("failed to persist sent message: %v", err)), nil
			}
			return textResult(fmt.Sprintf("Media sent to %s (%s): %s", conversationName(conv), conversationID, filename)), nil
		case "signal":
			msg, err := sendSignalMediaMessage(a, conversationID, data, filename, mimeType, caption, replyToID)
			if err != nil {
				return errorResult(fmt.Sprintf("failed to send media: %v", err)), nil
			}
			if err := a.Store.RecordOutgoingMessage(msg, ""); err != nil {
				return errorResult(fmt.Sprintf("failed to persist sent message: %v", err)), nil
			}
			return textResult(fmt.Sprintf("Media sent to %s (%s): %s", conversationName(conv), conversationID, filename)), nil
		case "", "sms":
			if err := db.ValidateGoogleMessageTarget(replyToID); err != nil {
				return errorResult(err.Error()), nil
			}
			media, err := uploadGoogleMedia(a, data, filename, mimeType)
			if err != nil {
				if !a.HandleGoogleAuthExpiredError(err) {
					a.RecordGoogleSendError(err)
				}
				return errorResult(fmt.Sprintf("upload media: %v", err)), nil
			}
			gmConv, err := getGoogleConversation(a, conversationID)
			if err != nil {
				if !a.HandleGoogleAuthExpiredError(err) {
					a.RecordGoogleSendError(err)
				}
				return errorResult(fmt.Sprintf("get conversation: %v", err)), nil
			}
			myParticipantID, simPayload := app.ExtractSIMAndParticipant(gmConv)
			dispatch, resp, err := app.DispatchGoogleWithTmpAlias(a.Store, a.Logger, conversationID, "", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
				payload := app.BuildSendMediaPayloadWithTmpID(conversationID, media, myParticipantID, simPayload, wireTmpID)
				return sendGoogleMediaMessage(a, payload)
			})
			if err != nil {
				if !a.HandleGoogleAuthExpiredError(err) {
					a.RecordGoogleSendError(err)
				}
				return errorResult(fmt.Sprintf("failed to send media: %v", err)), nil
			}
			if resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
				a.RecordGoogleSendOutcomeWithPhone(false, a.GooglePhoneResponding())
				return errorResult(app.GoogleSendRejectedMessage(resp.GetStatus().String(), a.GooglePhoneResponding())), nil
			}
			a.RecordGoogleSendOutcome(true)
			now := time.Now().UnixMilli()
			msg := &db.Message{
				MessageID:      dispatch.LocalMessageID,
				ConversationID: conversationID,
				Body:           "",
				IsFromMe:       true,
				TimestampMS:    now,
				Status:         "OUTGOING_SENDING",
				MediaID:        media.MediaID,
				MimeType:       media.MimeType,
				DecryptionKey:  hex.EncodeToString(media.DecryptionKey),
			}
			if _, err := a.Store.RecordOutgoingMessageForWireTmpID(msg, dispatch.WireTmpID, ""); err != nil {
				return errorResult(fmt.Sprintf("failed to persist sent message: %v", err)), nil
			}
			return textResult(fmt.Sprintf("Media sent to %s (%s): %s", conversationName(conv), conversationID, filename)), nil
		default:
			return errorResult(fmt.Sprintf("media sending is not supported for platform %s via OpenMessage MCP yet", conv.SourcePlatform)), nil
		}
	}
}

func submitV2MediaFile(
	ctx context.Context,
	a *app.App,
	v2 *V2Dependencies,
	args map[string]any,
	conversationID string,
	conv *db.Conversation,
	filePath string,
	mimeType string,
	caption string,
	replyToID string,
) *mcp.CallToolResult {
	sourcePlatform := ""
	if conv != nil {
		sourcePlatform = conv.SourcePlatform
	}
	file, err := os.Open(filePath)
	if err != nil {
		return errorResult(fmt.Sprintf("read file: %v", err))
	}
	defer file.Close()

	filename := filepath.Base(filePath)
	if filename == "." || filename == string(filepath.Separator) || filename == "" {
		return errorResult("file_path must point to a file")
	}
	sniff := make([]byte, 512)
	n, err := file.Read(sniff)
	if err != nil && !errors.Is(err, io.EOF) {
		return errorResult(fmt.Sprintf("read file: %v", err))
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return errorResult(fmt.Sprintf("read file: %v", err))
	}
	mimeType = detectMediaMimeType(filename, sniff[:n], mimeType)
	if sourcePlatform == "whatsapp" && whatsapplive.RequiresGIFTranscoder(mimeType, sniff[:n]) && !whatsapplive.HasMediaTranscoder(mimeType, sniff[:n]) {
		return errorResult("ffmpeg is required on the host to send animated GIFs on WhatsApp")
	}

	key, err := v2IdempotencyKey(args)
	if err != nil {
		return errorResult(err.Error())
	}
	var initialLegacyConv *db.Conversation
	if !v2.V2Primary {
		initialLegacyConv = conv
	}
	submission, err := v2.submitMedia(ctx, a, v2wire.MediaInput{
		ConversationID:            conversationID,
		InitialLegacyConversation: initialLegacyConv,
		Content:                   file,
		Filename:                  filename,
		MIME:                      mimeType,
		Caption:                   caption,
		ReplyToID:                 replyToID,
		IdempotencyKey:            key,
	})
	if err != nil {
		if errors.Is(err, messaging.ErrTooLarge) {
			return errorResult(fmt.Sprintf("file too large (limit %d MB)", maxMediaUploadBytes>>20))
		}
		return errorResult(fmt.Sprintf("failed to submit media: %v", err))
	}
	return waitForV2Delivery(ctx, v2, submission, key)
}

func detectMediaMimeType(filename string, data []byte, explicit string) string {
	if typed := strings.TrimSpace(explicit); typed != "" {
		return typed
	}
	if ext := strings.TrimSpace(filepath.Ext(filename)); ext != "" {
		if typed := mime.TypeByExtension(ext); typed != "" {
			if idx := strings.Index(typed, ";"); idx >= 0 {
				typed = typed[:idx]
			}
			if typed != "" {
				return typed
			}
		}
	}
	sniffLen := len(data)
	if sniffLen > 512 {
		sniffLen = 512
	}
	if sniffLen > 0 {
		return http.DetectContentType(data[:sniffLen])
	}
	return "application/octet-stream"
}

func conversationName(conv *db.Conversation) string {
	if conv == nil || strings.TrimSpace(conv.Name) == "" {
		if conv == nil {
			return ""
		}
		return conv.ConversationID
	}
	return conv.Name
}
