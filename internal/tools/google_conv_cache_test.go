package tools

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"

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

type toolsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f toolsRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newMockToolsGoogleClient(
	t *testing.T,
	onAction func(cli *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData),
) *client.Client {
	t.Helper()
	auth := libgm.NewAuthData()
	auth.TachyonAuthToken = []byte("test-token")
	auth.Browser = &gmproto.Device{SourceID: "browser"}
	auth.Mobile = &gmproto.Device{SourceID: "mobile"}

	var (
		mu    sync.Mutex
		gmCli *libgm.Client
	)
	gmCli = libgm.NewClient(auth, nil, zerolog.Nop(), exhttp.ClientSettings{
		TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
			return toolsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				var out gmproto.OutgoingRPCMessage
				if err := pblite.Unmarshal(body, &out); err != nil {
					return nil, err
				}
				var rpcData gmproto.OutgoingRPCData
				if err := proto.Unmarshal(out.GetData().GetMessageData(), &rpcData); err != nil {
					return nil, err
				}
				mu.Lock()
				c := gmCli
				mu.Unlock()
				if onAction != nil {
					onAction(c, out.GetData().GetRequestID(), &rpcData)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{libgm.ContentTypePBLite}},
					Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
					Request:    req,
				}, nil
			})
		},
	})
	t.Cleanup(gmCli.Disconnect)
	return &client.Client{GM: gmCli, Logger: zerolog.Nop()}
}

func encodeToolsTestReply(t *testing.T, cli *libgm.Client, reqID string, action gmproto.ActionType, msg proto.Message) *gmproto.IncomingRPCMessage {
	t.Helper()
	raw, err := proto.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal reply: %v", err)
	}
	encrypted, err := cli.AuthData.RequestCrypto.Encrypt(raw)
	if err != nil {
		t.Fatalf("encrypt reply: %v", err)
	}
	respData, err := proto.Marshal(&gmproto.RPCMessageData{
		SessionID:     reqID,
		Action:        action,
		EncryptedData: encrypted,
	})
	if err != nil {
		t.Fatalf("marshal RPCMessageData: %v", err)
	}
	return &gmproto.IncomingRPCMessage{
		ResponseID:  "resp-" + reqID,
		BugleRoute:  gmproto.BugleRoute_DataEvent,
		MessageType: gmproto.MessageType_BUGLE_MESSAGE,
		MessageData: respData,
	}
}

func TestToolsStopRetryOnPhoneSwitchBeforeLookup(t *testing.T) {
	makeConv := func(id, self string, sim int32) *gmproto.Conversation {
		return &gmproto.Conversation{
			ConversationID: id,
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: self},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: sim},
			}},
		}
	}

	t.Run("SendMedia", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "conv-switch-media",
			Name:           "Vic",
			SourcePlatform: "sms",
			LastMessageTS:  time.Now().UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		tmpFile := filepath.Join(t.TempDir(), "photo.png")
		if err := os.WriteFile(tmpFile, []byte("pngdata"), 0o600); err != nil {
			t.Fatal(err)
		}

		origUpload := uploadGoogleMedia
		uploadGoogleMedia = func(_ *app.App, _ []byte, _, _ string) (*gmproto.MediaContent, error) {
			return &gmproto.MediaContent{MediaID: "m1", MimeType: "image/png"}, nil
		}
		t.Cleanup(func() { uploadGoogleMedia = origUpload })

		a := &app.App{Store: store, Logger: zerolog.Nop()}
		var phoneALookups, phoneASends, phoneBLookups, phoneBSends atomic.Int32
		var cliB *client.Client
		cliA := newMockToolsGoogleClient(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
			switch rpcData.GetAction() {
			case gmproto.ActionType_GET_CONVERSATION:
				phoneALookups.Add(1)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
					Conversation: makeConv("conv-switch-media", "+15550100100", 1),
				}))
			case gmproto.ActionType_SEND_MESSAGE:
				phoneASends.Add(1)
				a.BeginGoogleGeneration(cliB)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_SEND_MESSAGE, &gmproto.SendMessageResponse{
					Status: gmproto.SendMessageResponse_FAILURE_2,
				}))
			}
		})
		cliB = newMockToolsGoogleClient(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
			switch rpcData.GetAction() {
			case gmproto.ActionType_GET_CONVERSATION:
				phoneBLookups.Add(1)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
					Conversation: makeConv("conv-switch-media", "+15550100999", 2),
				}))
			case gmproto.ActionType_SEND_MESSAGE:
				phoneBSends.Add(1)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_SEND_MESSAGE, &gmproto.SendMessageResponse{
					Status: gmproto.SendMessageResponse_SUCCESS,
				}))
			}
		})

		a.BeginGoogleGeneration(cliA)
		a.SeedGoogleConversation(makeConv("conv-switch-media", "+15550100100", 1))

		res, err := sendMediaToConversationHandler(a)(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Arguments: map[string]any{
				"conversation_id": "conv-switch-media",
				"file_path":       tmpFile,
			}},
		})
		if err != nil {
			t.Fatalf("unexpected handler error: %v", err)
		}
		if res == nil || !res.IsError || !strings.Contains(res.Content[0].(mcp.TextContent).Text, "FAILURE_2") {
			t.Fatalf("expected phone A refusal FAILURE_2, got %+v", res)
		}
		if phoneALookups.Load() != 0 || phoneASends.Load() != 1 || phoneBLookups.Load() != 0 || phoneBSends.Load() != 0 {
			t.Fatalf("unexpected RPC counts after phone switch: A(lookups=%d sends=%d) B(lookups=%d sends=%d), want A(0,1) B(0,0)",
				phoneALookups.Load(), phoneASends.Load(), phoneBLookups.Load(), phoneBSends.Load())
		}
	})

	t.Run("SendReaction", func(t *testing.T) {
		store, err := db.New(":memory:")
		if err != nil {
			t.Fatalf("db.New: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if err := store.UpsertConversation(&db.Conversation{
			ConversationID: "conv-switch-react",
			Name:           "Vic",
			SourcePlatform: "sms",
			LastMessageTS:  time.Now().UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}

		a := &app.App{Store: store, Logger: zerolog.Nop()}
		var phoneALookups, phoneAReacts, phoneBLookups, phoneBReacts atomic.Int32
		var cliB *client.Client
		cliA := newMockToolsGoogleClient(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
			switch rpcData.GetAction() {
			case gmproto.ActionType_GET_CONVERSATION:
				phoneALookups.Add(1)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
					Conversation: makeConv("conv-switch-react", "+15550100100", 1),
				}))
			case gmproto.ActionType_SEND_REACTION:
				phoneAReacts.Add(1)
				a.BeginGoogleGeneration(cliB)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_SEND_REACTION, &gmproto.SendReactionResponse{
					Success: false,
				}))
			}
		})
		cliB = newMockToolsGoogleClient(t, func(c *libgm.Client, reqID string, rpcData *gmproto.OutgoingRPCData) {
			switch rpcData.GetAction() {
			case gmproto.ActionType_GET_CONVERSATION:
				phoneBLookups.Add(1)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_GET_CONVERSATION, &gmproto.GetConversationResponse{
					Conversation: makeConv("conv-switch-react", "+15550100999", 2),
				}))
			case gmproto.ActionType_SEND_REACTION:
				phoneBReacts.Add(1)
				go c.HandleRPCMsg(encodeToolsTestReply(t, c, reqID, gmproto.ActionType_SEND_REACTION, &gmproto.SendReactionResponse{
					Success: true,
				}))
			}
		})

		a.BeginGoogleGeneration(cliA)
		a.SeedGoogleConversation(makeConv("conv-switch-react", "+15550100100", 1))

		res, err := reactToMessageHandler(a)(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Arguments: map[string]any{
				"conversation_id": "conv-switch-react",
				"message_id":      "msg-1",
				"emoji":           "👍",
			}},
		})
		if err != nil {
			t.Fatalf("unexpected handler error: %v", err)
		}
		if res == nil || !res.IsError {
			t.Fatalf("expected phone A reaction refusal error, got %+v", res)
		}
		if phoneALookups.Load() != 0 || phoneAReacts.Load() != 1 || phoneBLookups.Load() != 0 || phoneBReacts.Load() != 0 {
			t.Fatalf("unexpected RPC counts after phone switch: A(lookups=%d reacts=%d) B(lookups=%d reacts=%d), want A(0,1) B(0,0)",
				phoneALookups.Load(), phoneAReacts.Load(), phoneBLookups.Load(), phoneBReacts.Load())
		}
	})
}
