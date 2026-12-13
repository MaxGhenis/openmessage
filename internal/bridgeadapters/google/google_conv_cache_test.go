package google

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
)

func TestAdapterMovedThreadRefusedWithWarmVicCacheAcrossAllV2Sends(t *testing.T) {
	seedWarmVic := func(a *Adapter) {
		a.host.SeedGoogleConversation(&gmproto.Conversation{
			ConversationID: "remote-conversation",
			IsGroupChat:    false,
			Participants: []*gmproto.Participant{
				{
					ID:         &gmproto.SmallInfo{Number: targetSelf},
					IsMe:       true,
					SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
				},
				{ID: &gmproto.SmallInfo{Number: targetVic}},
			},
		})
	}

	t.Run("SendText", func(t *testing.T) {
		fake := &fakeTextSendClient{
			conversationResult: phoneThread(false, targetLee),
			sendResult:         &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
		}
		a := newTextSendTestAdapter(t, fake)
		seedWarmVic(a)

		_, err := a.SendText(context.Background(), bridge.TextRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Body:         "for Vic",
			RequestID:    "req-p0-text",
		})
		requireMovedThreadRefusal(t, requireTextOpError(t, err), "send_text")
		if fake.conversationCalls != 1 || fake.sendCalls != 0 {
			t.Fatalf("lookups=%d sends=%d, want 1 and 0", fake.conversationCalls, fake.sendCalls)
		}
		if _, ok := a.googleConvCache().Lookup("remote-conversation"); ok {
			t.Fatal("moved-thread refusal must invalidate cached Vic metadata")
		}
	})

	t.Run("SendMedia", func(t *testing.T) {
		fake := &countingMediaSendClient{
			fakeMediaSendClient: &fakeMediaSendClient{
				uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
				conversationResult: phoneThread(false, targetLee),
				sendResults:        []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
			},
		}
		a := newMediaSendTestAdapter(t, fake.fakeMediaSendClient)
		installMediaSendClient(t, a.host.GetClient(), fake)
		seedWarmVic(a)

		_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Reader:       bytes.NewBufferString("data"),
			Size:         4,
			Filename:     "photo.png",
			MIME:         "image/png",
			Caption:      "for Vic",
			RequestID:    "req-p0-media",
		})
		requireMovedThreadRefusal(t, requireMediaOpError(t, err), "send_media")
		if fake.conversationCalls != 1 || fake.uploadCalls != 0 || len(fake.sent) != 0 {
			t.Fatalf("lookups=%d uploads=%d sends=%d, want 1, 0, 0", fake.conversationCalls, fake.uploadCalls, len(fake.sent))
		}
		if _, ok := a.googleConvCache().Lookup("remote-conversation"); ok {
			t.Fatal("moved-thread refusal must invalidate cached Vic metadata")
		}
	})

	t.Run("SendReaction", func(t *testing.T) {
		fake := &fakeReactionSendClient{
			conversationResult: phoneThread(false, targetLee),
			sendResult:         &gmproto.SendReactionResponse{Success: true},
		}
		a := newReactionSendTestAdapter(t, fake)
		seedWarmVic(a)

		_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Target:       bridge.MessageRef{RemoteID: "msg-1"},
			Emoji:        "👍",
			Action:       bridge.ReactionAdd,
			RequestID:    "req-p0-react",
		})
		requireMovedThreadRefusal(t, requireReactionOpError(t, err), "send_reaction")
		if fake.conversationCalls != 1 || fake.sendCalls != 0 {
			t.Fatalf("lookups=%d sends=%d, want 1 and 0", fake.conversationCalls, fake.sendCalls)
		}
		if _, ok := a.googleConvCache().Lookup("remote-conversation"); ok {
			t.Fatal("moved-thread refusal must invalidate cached Vic metadata")
		}
	})
}

func TestAdapterSilentPhoneWithWarmCacheStaysNotDispatched(t *testing.T) {
	seedWarm := func(a *Adapter) {
		a.host.SeedGoogleConversation(phoneThread(false, targetVic))
	}

	t.Run("SendText", func(t *testing.T) {
		fake := &fakeTextSendClient{
			conversationErr: libgm.ErrPhoneNotResponding,
			sendResult:      &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
		}
		a := newTextSendTestAdapter(t, fake)
		seedWarm(a)

		_, err := a.SendText(context.Background(), bridge.TextRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Body:         "hello",
			RequestID:    "req-silent-text",
		})
		opErr := requireTextOpError(t, err)
		if opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("Dispatch = %q, want %q", opErr.Dispatch, bridge.DispatchNotCalled)
		}
		if fake.conversationCalls != 1 || fake.sendCalls != 0 {
			t.Fatalf("lookups=%d sends=%d, want 1 and 0", fake.conversationCalls, fake.sendCalls)
		}
		if a.holdIfPhoneSilent("send_text") == nil {
			t.Fatal("expected phoneSilence gate to close after unanswered lookup")
		}
	})

	t.Run("SendMedia", func(t *testing.T) {
		fake := &countingMediaSendClient{
			fakeMediaSendClient: &fakeMediaSendClient{
				uploadResult:    &gmproto.MediaContent{MediaID: "uploaded"},
				conversationErr: libgm.ErrPhoneNotResponding,
				sendResults:     []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
			},
		}
		a := newMediaSendTestAdapter(t, fake.fakeMediaSendClient)
		installMediaSendClient(t, a.host.GetClient(), fake)
		seedWarm(a)

		_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Reader:       bytes.NewBufferString("data"),
			Size:         4,
			Filename:     "photo.png",
			MIME:         "image/png",
			RequestID:    "req-silent-media",
		})
		opErr := requireMediaOpError(t, err)
		if opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("Dispatch = %q, want %q", opErr.Dispatch, bridge.DispatchNotCalled)
		}
		if fake.conversationCalls != 1 || fake.uploadCalls != 0 || len(fake.sent) != 0 {
			t.Fatalf("lookups=%d uploads=%d sends=%d, want 1, 0, 0", fake.conversationCalls, fake.uploadCalls, len(fake.sent))
		}
		if a.holdIfPhoneSilent("send_media") == nil {
			t.Fatal("expected phoneSilence gate to close after unanswered lookup")
		}
	})

	t.Run("SendReaction", func(t *testing.T) {
		fake := &fakeReactionSendClient{
			conversationErr: libgm.ErrPhoneNotResponding,
			sendResult:      &gmproto.SendReactionResponse{Success: true},
		}
		a := newReactionSendTestAdapter(t, fake)
		seedWarm(a)

		_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Target:       bridge.MessageRef{RemoteID: "msg-1"},
			Emoji:        "👍",
			Action:       bridge.ReactionAdd,
			RequestID:    "req-silent-react",
		})
		opErr := requireReactionOpError(t, err)
		if opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("Dispatch = %q, want %q", opErr.Dispatch, bridge.DispatchNotCalled)
		}
		if fake.conversationCalls != 1 || fake.sendCalls != 0 {
			t.Fatalf("lookups=%d sends=%d, want 1 and 0", fake.conversationCalls, fake.sendCalls)
		}
		if a.holdIfPhoneSilent("send_reaction") == nil {
			t.Fatal("expected phoneSilence gate to close after unanswered lookup")
		}
	})
}

func TestAdapterRefusedSendDoesNotIssueFollowupLookupAndInvalidatesCache(t *testing.T) {
	t.Run("SendText", func(t *testing.T) {
		fake := &fakeTextSendClient{
			conversationResult: phoneThread(false, targetVic),
			sendResult:         &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2},
		}
		a := newTextSendTestAdapter(t, fake)
		a.host.SeedGoogleConversation(phoneThread(false, targetVic))

		_, err := a.SendText(context.Background(), bridge.TextRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Body:         "hello",
			RequestID:    "req-refused-text",
		})
		opErr := requireTextOpError(t, err)
		if opErr.Dispatch != bridge.DispatchNotCalled || opErr.Fingerprint != "google_text_send_rejected" {
			t.Fatalf("opErr = %+v, want google_text_send_rejected DispatchNotCalled", opErr)
		}
		if fake.conversationCalls != 1 || fake.sendCalls != 1 {
			t.Fatalf("lookups=%d sends=%d, want 1 and 1 (no follow-up lookup or resend)", fake.conversationCalls, fake.sendCalls)
		}
		if _, ok := a.googleConvCache().Lookup("remote-conversation"); ok {
			t.Fatal("refused SendText must invalidate cached metadata")
		}
	})

	t.Run("SendReactionProvisional", func(t *testing.T) {
		fake := &fakeReactionSendClient{
			conversationResult: phoneThread(false, targetVic),
			sendResult:         &gmproto.SendReactionResponse{Success: false},
		}
		a := newReactionSendTestAdapter(t, fake)
		a.host.SeedGoogleConversation(phoneThread(false, targetVic))

		_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Target:       bridge.MessageRef{RemoteID: "tmp-1", ProvisionalRemoteID: true},
			Emoji:        "👍",
			Action:       bridge.ReactionAdd,
			RequestID:    "req-refused-react",
		})
		opErr := requireReactionOpError(t, err)
		if opErr.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("Dispatch = %q, want %q", opErr.Dispatch, bridge.DispatchNotCalled)
		}
		if fake.conversationCalls != 1 || fake.sendCalls != 1 {
			t.Fatalf("lookups=%d sends=%d, want 1 and 1", fake.conversationCalls, fake.sendCalls)
		}
		if _, ok := a.googleConvCache().Lookup("remote-conversation"); ok {
			t.Fatal("refused SendReaction must invalidate cached metadata")
		}
	})
}

func TestAdapterAccountSwitchClearsWholeCache(t *testing.T) {
	accountSwitchErr := &libgm.ResponsePayloadError{Action: gmproto.ActionType_GET_CONVERSATION, AccountSwitch: true}

	t.Run("SendTextLookup", func(t *testing.T) {
		fake := &fakeTextSendClient{
			conversationErr: accountSwitchErr,
		}
		a := newTextSendTestAdapter(t, fake)
		a.host.SeedGoogleConversation(&gmproto.Conversation{
			ConversationID: "other-warm-thread",
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: targetSelf},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
			}},
		})

		if _, err := a.SendText(context.Background(), bridge.TextRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Body:         "hello",
			RequestID:    "req-acct-switch",
		}); err == nil {
			t.Fatal("expected error on AccountSwitch")
		}
		if _, ok := a.googleConvCache().Lookup("other-warm-thread"); ok {
			t.Fatal("AccountSwitch on v2 SendText lookup must clear whole cache")
		}
	})

	t.Run("SendReactionLookup", func(t *testing.T) {
		fake := &fakeReactionSendClient{
			conversationErr: accountSwitchErr,
		}
		a := newReactionSendTestAdapter(t, fake)
		a.host.SeedGoogleConversation(&gmproto.Conversation{
			ConversationID: "other-warm-thread",
			Participants: []*gmproto.Participant{{
				ID:         &gmproto.SmallInfo{Number: targetSelf},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
			}},
		})

		if _, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Target:       bridge.MessageRef{RemoteID: "msg-1"},
			Emoji:        "👍",
			Action:       bridge.ReactionAdd,
			RequestID:    "req-acct-switch-react",
		}); err == nil {
			t.Fatal("expected error on AccountSwitch")
		}
		if _, ok := a.googleConvCache().Lookup("other-warm-thread"); ok {
			t.Fatal("AccountSwitch on v2 SendReaction lookup must clear whole cache")
		}
	})
}

func TestAdapterFreshLookupFencesCacheVersion(t *testing.T) {
	a := newTextSendTestAdapter(t, &fakeTextSendClient{})
	ref := storedThreadRef("direct", targetVic)
	_, err := a.lookupGoogleConversationForSend(
		context.Background(),
		context.Background(),
		"send_text",
		"google-primary",
		ref,
		"req-fence",
		func(_ context.Context, id string) (*gmproto.Conversation, error) {
			// Simulate session reset while GetConversation is in flight.
			a.host.InvalidateGoogleConversationCache()
			return phoneThread(false, targetVic), nil
		},
		a.classifyTextTransportError,
		"google_text_context_done",
	)
	if err != nil {
		t.Fatalf("lookupGoogleConversationForSend: %v", err)
	}
	if _, ok := a.googleConvCache().Lookup("remote-conversation"); ok {
		t.Fatal("fresh lookup must not write pre-invalidation snapshot into new cache generation")
	}
}

func TestAdapterSendTextPostLookupContextCancelReturnsNotDispatched(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fake := &cancelAfterLookupTextClient{cancel: cancel}
	a := newTextSendTestAdapter(t, &fakeTextSendClient{})
	installTextSendClient(t, a.host.GetClient(), fake)

	_, err := a.SendText(ctx, bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: storedThreadRef("direct", targetVic),
		Body:         "hello",
		RequestID:    "req-cancel",
	})
	opErr := requireTextOpError(t, err)
	if opErr.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf("Dispatch = %q, want %q", opErr.Dispatch, bridge.DispatchNotCalled)
	}
	if fake.sends != 0 {
		t.Fatalf("sends=%d, want 0 after post-lookup cancel", fake.sends)
	}
}

type cancelAfterLookupTextClient struct {
	cancel context.CancelFunc
	sends  int
}

func (c *cancelAfterLookupTextClient) GetConversation(_ context.Context, _ string) (*gmproto.Conversation, error) {
	c.cancel()
	return phoneThread(false, targetVic), nil
}

func (c *cancelAfterLookupTextClient) SendMessage(_ context.Context, _ *gmproto.SendMessageRequest) (*gmproto.SendMessageResponse, error) {
	c.sends++
	return nil, errors.New("unexpected SendMessage after cancel")
}

type countingMediaSendClient struct {
	*fakeMediaSendClient
	conversationCalls int
}

func (c *countingMediaSendClient) GetConversation(ctx context.Context, conversationID string) (*gmproto.Conversation, error) {
	c.conversationCalls++
	return c.fakeMediaSendClient.GetConversation(ctx, conversationID)
}

func TestAdapterFreshLookupPopulatesCache(t *testing.T) {
	fake := &fakeTextSendClient{
		conversationResult: &gmproto.Conversation{
			ConversationID: "remote-conversation",
			Type:           gmproto.ConversationType_RCS,
			Participants: []*gmproto.Participant{
				{
					ID:         &gmproto.SmallInfo{Number: targetSelf},
					IsMe:       true,
					SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
				},
				{ID: &gmproto.SmallInfo{Number: targetVic}},
			},
		},
		sendResult: &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
	}
	a := newTextSendTestAdapter(t, fake)
	if _, ok := a.googleConvCache().Lookup("remote-conversation"); ok {
		t.Fatal("expected cold cache before SendText")
	}

	if _, err := a.SendText(context.Background(), bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: storedThreadRef("direct", targetVic),
		Body:         "hello",
		RequestID:    "req-populate-1",
	}); err != nil {
		t.Fatalf("first SendText: %v", err)
	}
	meta, ok := a.googleConvCache().Lookup("remote-conversation")
	if !ok || meta.ParticipantID != targetSelf || meta.SIMPayload.GetSIMNumber() != 1 || !meta.IsRCS {
		t.Fatalf("cache after v2 lookup = (ok=%v, meta=%+v), want SIM=1 IsRCS=true", ok, meta)
	}

	fake.conversationResult = &gmproto.Conversation{
		ConversationID: "remote-conversation",
		Type:           gmproto.ConversationType_SMS,
		Participants: []*gmproto.Participant{
			{
				ID:         &gmproto.SmallInfo{Number: targetSelf},
				IsMe:       true,
				SimPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 2},
			},
			{ID: &gmproto.SmallInfo{Number: targetVic}},
		},
	}
	if _, err := a.SendText(context.Background(), bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: storedThreadRef("direct", targetVic),
		Body:         "hello 2",
		RequestID:    "req-populate-2",
	}); err != nil {
		t.Fatalf("second SendText: %v", err)
	}
	meta2, ok := a.googleConvCache().Lookup("remote-conversation")
	if !ok || meta2.SIMPayload.GetSIMNumber() != 2 || meta2.IsRCS {
		t.Fatalf("cache after refreshed v2 lookup = (ok=%v, meta=%+v), want SIM=2 IsRCS=false", ok, meta2)
	}
}
