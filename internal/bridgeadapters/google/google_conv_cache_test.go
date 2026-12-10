package google

import (
	"context"
	"sync/atomic"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
)

func TestAdapterSharesGoogleConvCacheAcrossSendPathsAndFallbacksOnStaleSIM(t *testing.T) {
	var currentSIM atomic.Int32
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

	textFake := &fakeTextSendClient{
		conversationResult: makeConv("remote-conv-cache"),
		sendResult:         &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
	}
	a := newTextSendTestAdapter(t, textFake)

	// Install reaction fake on the same host client.
	reactFake := &fakeReactionSendClient{
		conversationResult: makeConv("remote-conv-cache"),
		sendResult:         &gmproto.SendReactionResponse{Success: true},
	}
	installReactionSendClient(t, a.host.GetClient(), reactFake)

	// 1. Cold SendText populates cache (1 GetConversation).
	if _, err := a.SendText(context.Background(), bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-cache"},
		Body:         "first",
		RequestID:    "req-1",
	}); err != nil {
		t.Fatalf("cold SendText: %v", err)
	}
	if textFake.conversationCalls != 1 || textFake.sendCalls != 1 {
		t.Fatalf("cold SendText: lookups=%d sends=%d, want 1 and 1", textFake.conversationCalls, textFake.sendCalls)
	}

	// 2. Warm SendText and SendReaction skip GetConversation.
	if _, err := a.SendText(context.Background(), bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-cache"},
		Body:         "second",
		RequestID:    "req-2",
	}); err != nil {
		t.Fatalf("warm SendText: %v", err)
	}
	if _, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-cache"},
		Target:       bridge.MessageRef{RemoteID: "msg-1"},
		Emoji:        "👍",
		Action:       bridge.ReactionAdd,
		RequestID:    "req-3",
	}); err != nil {
		t.Fatalf("warm SendReaction: %v", err)
	}
	if textFake.conversationCalls != 1 || textFake.sendCalls != 2 || reactFake.conversationCalls != 0 || reactFake.sendCalls != 1 {
		t.Fatalf("warm reuse counts: textLookups=%d textSends=%d reactLookups=%d reactSends=%d",
			textFake.conversationCalls, textFake.sendCalls, reactFake.conversationCalls, reactFake.sendCalls)
	}

	// 3. Stale SIM triggers single fallback refresh + retry.
	currentSIM.Store(2)
	dynamicText := &dynamicSIMTextClient{
		currentSIM: &currentSIM,
		makeConv:   makeConv,
	}
	installTextSendClient(t, a.host.GetClient(), dynamicText)

	if _, err := a.SendText(context.Background(), bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-cache"},
		Body:         "after sim change",
		RequestID:    "req-4",
	}); err != nil {
		t.Fatalf("stale-SIM SendText: %v", err)
	}
	if dynamicText.lookups != 1 || dynamicText.sends != 2 {
		t.Fatalf("stale-SIM fallback: lookups=%d sends=%d, want 1 and 2", dynamicText.lookups, dynamicText.sends)
	}
}

type dynamicSIMTextClient struct {
	currentSIM *atomic.Int32
	makeConv   func(string) *gmproto.Conversation
	lookups    int
	sends      int
}

func (d *dynamicSIMTextClient) GetConversation(_ context.Context, id string) (*gmproto.Conversation, error) {
	d.lookups++
	return d.makeConv(id), nil
}

func (d *dynamicSIMTextClient) SendMessage(_ context.Context, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	d.sends++
	if payload.GetSIMPayload().GetSIMNumber() != d.currentSIM.Load() {
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}, nil
	}
	return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
}
