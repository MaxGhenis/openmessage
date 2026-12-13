package tools

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
)

func TestToolsShareGoogleConvCacheAndFallbackOnStaleSIM(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-tools-cache",
		Name:           "Taylor",
		SourcePlatform: "sms",
		LastMessageTS:  time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	tmpFile := filepath.Join(t.TempDir(), "photo.png")
	if err := os.WriteFile(tmpFile, []byte("pngdata"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &app.App{Store: store, Logger: zerolog.Nop()}
	var currentSIM, mediaLookupCalls, reactLookupCalls, mediaSendCalls, reactSendCalls atomic.Int32
	currentSIM.Store(1)

	makeConv := func(id string) *gmproto.Conversation {
		return &gmproto.Conversation{
			ConversationID: id,
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: "+15550100100"},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: currentSIM.Load()},
			}},
		}
	}

	origUpload := uploadGoogleMedia
	origGetMediaConv := getGoogleConversation
	origSendMedia := sendGoogleMediaMessage
	origGetReactConv := getGoogleReactionConversation
	origSendReact := sendGoogleReaction
	t.Cleanup(func() {
		uploadGoogleMedia = origUpload
		getGoogleConversation = origGetMediaConv
		sendGoogleMediaMessage = origSendMedia
		getGoogleReactionConversation = origGetReactConv
		sendGoogleReaction = origSendReact
	})

	uploadGoogleMedia = func(_ *app.App, _ []byte, _, _ string) (*gmproto.MediaContent, error) {
		return &gmproto.MediaContent{MediaID: "m1", MimeType: "image/png"}, nil
	}
	getGoogleConversation = func(_ *app.App, id string) (*gmproto.Conversation, error) {
		mediaLookupCalls.Add(1)
		return makeConv(id), nil
	}
	sendGoogleMediaMessage = func(_ *app.App, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		mediaSendCalls.Add(1)
		if payload.GetSIMPayload().GetSIMNumber() != currentSIM.Load() {
			return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}, nil
		}
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}
	getGoogleReactionConversation = func(_ *app.App, id string) (*gmproto.Conversation, error) {
		reactLookupCalls.Add(1)
		return makeConv(id), nil
	}
	sendGoogleReaction = func(_ *app.App, payload *gmproto.SendReactionRequest) (*gmproto.SendReactionResponse, error) {
		reactSendCalls.Add(1)
		return &gmproto.SendReactionResponse{Success: payload.GetSIMPayload().GetSIMNumber() == currentSIM.Load()}, nil
	}

	mediaHandler := sendMediaToConversationHandler(a)
	reactHandler := reactToMessageHandler(a)

	// 1. Cold media send populates cache.
	res, err := mediaHandler(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Arguments: map[string]any{
			"conversation_id": "conv-tools-cache",
			"file_path":       tmpFile,
		}},
	})
	if err != nil || res.IsError {
		t.Fatalf("cold send_media_to_conversation failed: res=%+v err=%v", res, err)
	}
	if mediaLookupCalls.Load() != 1 || mediaSendCalls.Load() != 1 {
		t.Fatalf("cold media: lookups=%d sends=%d, want 1 and 1", mediaLookupCalls.Load(), mediaSendCalls.Load())
	}

	// 2. Warm reaction skips getGoogleReactionConversation.
	res, err = reactHandler(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Arguments: map[string]any{
			"conversation_id": "conv-tools-cache",
			"message_id":      "msg-1",
			"emoji":           "👍",
		}},
	})
	if err != nil || res.IsError {
		t.Fatalf("warm react_to_message failed: res=%+v err=%v", res, err)
	}
	if reactLookupCalls.Load() != 0 || reactSendCalls.Load() != 1 {
		t.Fatalf("warm react: lookups=%d sends=%d, want 0 and 1", reactLookupCalls.Load(), reactSendCalls.Load())
	}

	// 3. Stale SIM on reaction triggers single fallback refresh + retry.
	currentSIM.Store(2)
	res, err = reactHandler(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Arguments: map[string]any{
			"conversation_id": "conv-tools-cache",
			"message_id":      "msg-1",
			"emoji":           "❤️",
		}},
	})
	if err != nil || res.IsError {
		t.Fatalf("stale-SIM react_to_message failed: res=%+v err=%v", res, err)
	}
	if reactLookupCalls.Load() != 1 || reactSendCalls.Load() != 3 {
		t.Fatalf("stale-SIM react: lookups=%d sends=%d, want 1 and 3", reactLookupCalls.Load(), reactSendCalls.Load())
	}
}

func TestToolsCreateConversationDoesNotOverwriteNewerLiveSnapshot(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	a := &app.App{Store: store, Logger: zerolog.Nop()}
	origCreate := getOrCreateGoogleConversation
	origSend := sendGoogleTextPayload
	origGroupCreate := getOrCreateGoogleGroupConversationLegacy
	origGroupSend := sendGoogleGroupMessageLegacy
	t.Cleanup(func() {
		getOrCreateGoogleConversation = origCreate
		sendGoogleTextPayload = origSend
		getOrCreateGoogleGroupConversationLegacy = origGroupCreate
		sendGoogleGroupMessageLegacy = origGroupSend
	})

	getOrCreateGoogleConversation = func(appInst *app.App, _ string) (*gmproto.Conversation, error) {
		appInst.HandleGoogleConversationSnapshot(&gmproto.Conversation{
			ConversationID: "conv-mcp-create",
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: "+15550100100"},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 2},
			}},
		})
		return &gmproto.Conversation{
			ConversationID: "conv-mcp-create",
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: "+15550100100"},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
			}},
		}, nil
	}
	sendGoogleTextPayload = func(_ *app.App, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}

	res, err := sendMessageHandler(a)(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Arguments: map[string]any{
			"phone_number": "+15550100222",
			"message":      "hi",
		}},
	})
	if err != nil || res.IsError {
		t.Fatalf("send_message failed: res=%+v err=%v", res, err)
	}
	if meta, ok := a.GoogleConversationCache().Lookup("conv-mcp-create"); !ok || meta.SIMPayload.GetSIMNumber() != 2 {
		t.Fatalf("send_message overwrote newer live snapshot: ok=%v meta=%+v", ok, meta)
	}

	a.Client = &client.Client{Logger: zerolog.Nop()}
	getOrCreateGoogleGroupConversationLegacy = func(_ context.Context, _ *client.Client, _ []string) (*gmproto.GetOrCreateConversationResponse, error) {
		a.HandleGoogleConversationSnapshot(&gmproto.Conversation{
			ConversationID: "conv-mcp-group",
			IsGroupChat:    true,
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: "+15550100100"},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 3},
			}},
		})
		return &gmproto.GetOrCreateConversationResponse{
			Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
			Conversation: &gmproto.Conversation{
				ConversationID: "conv-mcp-group",
				IsGroupChat:    true,
				Participants: []*gmproto.Participant{{
					ID:         &gmproto.SmallInfo{Number: "+15550100100"},
					IsMe:       true,
					SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
				}},
			},
		}, nil
	}
	sendGoogleGroupMessageLegacy = func(_ context.Context, _ *client.Client, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}
	resGroup, err := sendGroupMessageHandler(a)(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{Arguments: map[string]any{
			"phone_numbers": `["+15550100222","+15550100333"]`,
			"message":       "hi group",
		}},
	})
	if err != nil || resGroup.IsError {
		t.Fatalf("send_group_message failed: res=%+v err=%v", resGroup, err)
	}
	if meta, ok := a.GoogleConversationCache().Lookup("conv-mcp-group"); !ok || meta.SIMPayload.GetSIMNumber() != 3 {
		t.Fatalf("send_group_message overwrote newer live snapshot: ok=%v meta=%+v", ok, meta)
	}
}
