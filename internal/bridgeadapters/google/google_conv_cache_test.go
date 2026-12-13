package google

import (
	"bytes"
	"context"
	"errors"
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

func TestAdapterProvisionalReactionFailureInvalidatesCache(t *testing.T) {
	makeConv := func(id string, sim int32) *gmproto.Conversation {
		return &gmproto.Conversation{
			ConversationID: id,
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: "+15550100100"},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: sim},
			}},
		}
	}

	textFake := &fakeTextSendClient{
		conversationResult: makeConv("remote-conv-prov", 1),
		sendResult:         &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
	}
	a := newTextSendTestAdapter(t, textFake)
	a.host.SeedGoogleConversation(makeConv("remote-conv-prov", 1))

	reactFake := &fakeReactionSendClient{
		conversationResult: makeConv("remote-conv-prov", 2),
		sendResult:         &gmproto.SendReactionResponse{Success: false},
	}
	installReactionSendClient(t, a.host.GetClient(), reactFake)

	_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-prov"},
		Target:       bridge.MessageRef{RemoteID: "tmp-1", ProvisionalRemoteID: true},
		Emoji:        "👍",
		Action:       bridge.ReactionAdd,
		RequestID:    "req-prov",
	})
	if err == nil {
		t.Fatal("expected provisional reaction refusal error")
	}
	if reactFake.conversationCalls != 0 || reactFake.sendCalls != 1 {
		t.Fatalf("provisional refusal: lookups=%d sends=%d, want 0 and 1", reactFake.conversationCalls, reactFake.sendCalls)
	}
	if _, ok := a.googleConvCache().Lookup("remote-conv-prov"); ok {
		t.Fatal("provisional reaction refusal must invalidate stale cached metadata")
	}
}

func TestAdapterMovedThreadRefreshFencesCacheVersion(t *testing.T) {
	a := newTextSendTestAdapter(t, &fakeTextSendClient{})
	// Seed cache with a group thread while stored ref expects direct peer -> triggers moved-thread refresh.
	a.host.SeedGoogleConversation(&gmproto.Conversation{
		ConversationID: "remote-conv-fence",
		IsGroupChat:    true,
		Participants: []*gmproto.Participant{
			{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true, SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1}},
			{ID: &gmproto.SmallInfo{Number: "+15550100222"}},
			{ID: &gmproto.SmallInfo{Number: "+15550100333"}},
		},
	})

	ref := bridge.ConversationRef{
		RemoteID: "remote-conv-fence",
		Kind:     "direct",
		Self:     []bridge.IdentityRef{{Kind: "e164", Canonical: "+15550100100"}},
		Peers:    []bridge.IdentityRef{{Kind: "e164", Canonical: "+15550100222"}},
	}
	_, err := a.resolveGoogleConversation(
		context.Background(),
		context.Background(),
		"send_text",
		"google-primary",
		ref,
		"req-fence",
		func(_ context.Context, id string) (*gmproto.Conversation, error) {
			// Simulate session reset while GetConversation is in flight.
			a.host.InvalidateGoogleConversationCache()
			return &gmproto.Conversation{
				ConversationID: id,
				Participants: []*gmproto.Participant{
					{ID: &gmproto.SmallInfo{Number: "+15550100100"}, IsMe: true, SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 2}},
					{ID: &gmproto.SmallInfo{Number: "+15550100222"}},
				},
			}, nil
		},
		a.classifyTextTransportError,
		"google_text_context_done",
	)
	if err != nil {
		t.Fatalf("resolveGoogleConversation: %v", err)
	}
	if _, ok := a.googleConvCache().Lookup("remote-conv-fence"); ok {
		t.Fatal("moved-thread refresh must not write pre-invalidation snapshot into new cache generation")
	}
}

type cancelDuringRefreshTextClient struct {
	cancel context.CancelFunc
	sends  int
}

func (c *cancelDuringRefreshTextClient) GetConversation(_ context.Context, id string) (*gmproto.Conversation, error) {
	c.cancel()
	return &gmproto.Conversation{
		ConversationID: id,
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 2},
		}},
	}, nil
}

func (c *cancelDuringRefreshTextClient) SendMessage(_ context.Context, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	c.sends++
	return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}, nil
}

func TestAdapterSendTextPostRefreshContextAbortReturnsOpError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cli := &cancelDuringRefreshTextClient{cancel: cancel}
	a := newTextSendTestAdapter(t, &fakeTextSendClient{})
	installTextSendClient(t, a.host.GetClient(), cli)
	a.host.SeedGoogleConversation(&gmproto.Conversation{
		ConversationID: "remote-conv-abort",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})

	_, err := a.SendText(ctx, bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-abort"},
		Body:         "hello",
		RequestID:    "req-abort",
	})
	if err == nil {
		t.Fatal("expected error when ctx cancels during post-refresh retry")
	}
	if cli.sends != 1 {
		t.Fatalf("sends=%d, want 1 (retry must not dispatch after cancel)", cli.sends)
	}
	var opErr bridge.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("SendText returned non-OpError %T (%v); outbox would treat as OutboxUncertain", err, err)
	}
	if opErr.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf("opErr.Dispatch=%q, want %q", opErr.Dispatch, bridge.DispatchNotCalled)
	}
}

type dynamicSIMMediaClient struct {
	currentSIM   *atomic.Int32
	currentPID   *atomic.Value
	lookups      int
	uploadCalls  int
	sentPayloads []*gmproto.SendMessageRequest
}

func (m *dynamicSIMMediaClient) UploadMedia(_ context.Context, _ []byte, _, _ string) (*gmproto.MediaContent, error) {
	m.uploadCalls++
	return &gmproto.MediaContent{MediaID: "media-1", MimeType: "image/png"}, nil
}

func (m *dynamicSIMMediaClient) GetConversation(_ context.Context, id string) (*gmproto.Conversation, error) {
	m.lookups++
	pid, _ := m.currentPID.Load().(string)
	return &gmproto.Conversation{
		ConversationID: id,
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: pid},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: m.currentSIM.Load()},
		}},
	}, nil
}

func (m *dynamicSIMMediaClient) SendMessage(_ context.Context, payload *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	m.sentPayloads = append(m.sentPayloads, payload)
	if payload.GetSIMPayload().GetSIMNumber() != m.currentSIM.Load() {
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}, nil
	}
	return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
}

func TestAdapterSendMediaUsesWarmCacheAndPropagatesRefreshedMetaToCaption(t *testing.T) {
	var currentSIM atomic.Int32
	currentSIM.Store(1)
	var currentPID atomic.Value
	currentPID.Store("+15550100100")

	mediaCli := &dynamicSIMMediaClient{currentSIM: &currentSIM, currentPID: &currentPID}
	a := newTextSendTestAdapter(t, &fakeTextSendClient{})
	installMediaSendClient(t, a.host.GetClient(), mediaCli)

	// Warm cache via Seed.
	a.host.SeedGoogleConversation(&gmproto.Conversation{
		ConversationID: "remote-conv-media",
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: "+15550100100"},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
		}},
	})

	// 1. Warm SendMedia skips GetConversation.
	if _, err := a.SendMedia(context.Background(), bridge.MediaRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-media"},
		Reader:       bytes.NewReader([]byte("png")),
		Size:         3,
		Filename:     "photo.png",
		MIME:         "image/png",
		RequestID:    "req-media-1",
	}); err != nil {
		t.Fatalf("warm SendMedia: %v", err)
	}
	if mediaCli.lookups != 0 || mediaCli.uploadCalls != 1 || len(mediaCli.sentPayloads) != 1 {
		t.Fatalf("warm SendMedia: lookups=%d uploads=%d sends=%d, want 0, 1, 1", mediaCli.lookups, mediaCli.uploadCalls, len(mediaCli.sentPayloads))
	}

	// 2. Stale SIM on SendMedia with Caption refreshes once, retries media, and sends caption with refreshed SIM & ParticipantID.
	currentSIM.Store(2)
	currentPID.Store("+15550100999")
	if _, err := a.SendMedia(context.Background(), bridge.MediaRequest{
		AccountID:    "google-primary",
		Conversation: bridge.ConversationRef{RemoteID: "remote-conv-media"},
		Reader:       bytes.NewReader([]byte("png")),
		Size:         3,
		Filename:     "photo.png",
		MIME:         "image/png",
		Caption:      "look at this",
		RequestID:    "req-media-2",
	}); err != nil {
		t.Fatalf("stale-SIM SendMedia with caption: %v", err)
	}
	if mediaCli.lookups != 1 || len(mediaCli.sentPayloads) != 4 {
		t.Fatalf("stale-SIM SendMedia: lookups=%d sends=%d, want 1 and 4 (fail + retry + caption)", mediaCli.lookups, len(mediaCli.sentPayloads))
	}
	retriedMedia := mediaCli.sentPayloads[2]
	captionSend := mediaCli.sentPayloads[3]
	if retriedMedia.GetSIMPayload().GetSIMNumber() != 2 || retriedMedia.GetMessagePayload().GetParticipantID() != "+15550100999" {
		t.Fatalf("retried media used stale meta: sim=%d pid=%q", retriedMedia.GetSIMPayload().GetSIMNumber(), retriedMedia.GetMessagePayload().GetParticipantID())
	}
	if captionSend.GetSIMPayload().GetSIMNumber() != 2 || captionSend.GetMessagePayload().GetParticipantID() != "+15550100999" {
		t.Fatalf("caption send used stale meta: sim=%d pid=%q", captionSend.GetSIMPayload().GetSIMNumber(), captionSend.GetMessagePayload().GetParticipantID())
	}
}
