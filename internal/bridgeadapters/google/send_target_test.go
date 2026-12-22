package google

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gmproto "go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

// Fictional numbers in the 555-01xx range reserved for examples. The stored
// thread is with Vic; after a phone swap the phone uses the same thread number
// for its thread with Lee.
const (
	targetSelf = "+15550100000"
	targetVic  = "+15550100001"
	targetLee  = "+15550100002"
)

func storedThreadRef(kind string, peers ...string) bridge.ConversationRef {
	ref := bridge.ConversationRef{
		RemoteID: "remote-conversation",
		Kind:     kind,
		Self:     []bridge.IdentityRef{{Kind: "e164", Canonical: targetSelf}},
	}
	for _, peer := range peers {
		ref.Peers = append(ref.Peers, bridge.IdentityRef{Kind: "e164", Canonical: peer})
	}
	return ref
}

// phoneThread is the phone's answer to a conversation lookup. It lists its own
// number with IsMe set, as the phone normally does.
func phoneThread(group bool, peers ...string) *gmproto.Conversation {
	conversation := &gmproto.Conversation{
		ConversationID: "remote-conversation",
		IsGroupChat:    group,
		Participants: []*gmproto.Participant{{
			ID:         &gmproto.SmallInfo{Number: targetSelf},
			IsMe:       true,
			SimPayload: &gmproto.SIMPayload{Two: 7, SIMNumber: 2},
		}},
	}
	for _, peer := range peers {
		conversation.Participants = append(conversation.Participants, &gmproto.Participant{
			ID: &gmproto.SmallInfo{Number: peer},
		})
	}
	return conversation
}

func requireMovedThreadRefusal(t *testing.T, failure bridge.OpError, operation string) {
	t.Helper()
	if failure.Class != bridge.FailureRecipientMismatch || failure.Operation != operation ||
		failure.Dispatch != bridge.DispatchNotCalled || failure.Fingerprint != "google_conversation_roster_mismatch" {
		t.Fatalf("failure = %+v, want recipient_mismatch %s, not dispatched", failure, operation)
	}
	// The refusal lands in error_detail and the UI: counts only, no numbers.
	if text := failure.Error(); strings.Contains(text, "555") {
		t.Fatalf("refusal names a number: %q", text)
	}
}

func TestSendTextRefusesAThreadThatNowNamesOtherPeople(t *testing.T) {
	fake := &fakeTextSendClient{
		conversationResult: phoneThread(false, targetLee),
		sendResult:         &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
	}
	a := newTextSendTestAdapter(t, fake)

	_, err := a.SendText(context.Background(), bridge.TextRequest{
		AccountID:    "google-primary",
		Conversation: storedThreadRef("direct", targetVic),
		Body:         "for Vic",
		RequestID:    "request-id",
	})
	requireMovedThreadRefusal(t, requireTextOpError(t, err), "send_text")
	if fake.sendCalls != 0 {
		t.Fatalf("SendMessage called %d times after the refusal", fake.sendCalls)
	}
	if !strings.Contains(err.Error(), "(this conversation: direct, 1 person; the phone's thread: direct, 1 person; 0 in common)") {
		t.Fatalf("refusal = %q, want the shapes of both rosters", err.Error())
	}
}

func TestSendTextSendsWhenThePhoneThreadStillNamesTheSamePeople(t *testing.T) {
	tests := []struct {
		name         string
		ref          bridge.ConversationRef
		conversation *gmproto.Conversation
	}{
		{"same peer", storedThreadRef("direct", targetVic), phoneThread(false, targetVic)},
		{"own number also listed without the self flag", storedThreadRef("direct", targetVic), phoneThread(false, targetSelf, targetVic)},
		{"group that gained a member", storedThreadRef("group", targetVic, targetLee), phoneThread(true, targetLee, "+15550100003")},
		{"no stored roster to compare", bridge.ConversationRef{RemoteID: "remote-conversation"}, phoneThread(false, targetLee)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeTextSendClient{
				conversationResult: test.conversation,
				sendResult:         &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
			}
			a := newTextSendTestAdapter(t, fake)
			if _, err := a.SendText(context.Background(), bridge.TextRequest{
				AccountID:    "google-primary",
				Conversation: test.ref,
				Body:         "hello",
				RequestID:    "request-id",
			}); err != nil {
				t.Fatalf("SendText() error = %v", err)
			}
			if fake.sendCalls != 1 {
				t.Fatalf("SendMessage called %d times, want 1", fake.sendCalls)
			}
		})
	}
}

func TestSendMediaRefusesAMovedThreadBeforeUploading(t *testing.T) {
	fake := &fakeMediaSendClient{
		uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
		conversationResult: phoneThread(false, targetLee),
		sendResults:        []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
	}
	a := newMediaSendTestAdapter(t, fake)

	_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
		AccountID:    "google-primary",
		Conversation: storedThreadRef("direct", targetVic),
		Reader:       bytes.NewBufferString("data"),
		Size:         4,
		Filename:     "photo.png",
		MIME:         "image/png",
		Caption:      "for Vic",
		RequestID:    "request-id",
	})
	requireMovedThreadRefusal(t, requireMediaOpError(t, err), "send_media")
	if fake.uploadCalls != 0 || len(fake.sent) != 0 {
		t.Fatalf("refused media still reached the phone: %d uploads, %d sends", fake.uploadCalls, len(fake.sent))
	}
}

func TestSendMediaRechecksExactPeersAfterUploadAndRefusesMembershipSwap(t *testing.T) {
	const targetCarol = "+15550100003"

	t.Run("membership swapped during upload", func(t *testing.T) {
		fake := &fakeMediaSendClient{
			uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
			conversationResult: phoneThread(true, targetVic, targetCarol),
			sendResults:        []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
		}
		fake.onUpload = func() {
			// Group membership changes on the phone while UploadMedia is in flight.
			fake.conversationResult = phoneThread(true, targetLee, targetCarol)
		}
		a := newMediaSendTestAdapter(t, fake)
		ref := storedThreadRef("group", targetVic, targetCarol)
		ref.ExactPeers = true

		_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
			AccountID:    "google-primary",
			Conversation: ref,
			Reader:       bytes.NewBufferString("data"),
			Size:         4,
			Filename:     "photo.png",
			MIME:         "image/png",
			Caption:      "for Vic and Carol",
			RequestID:    "request-id",
		})
		requireMovedThreadRefusal(t, requireMediaOpError(t, err), "send_media")
		if fake.uploadCalls != 1 {
			t.Fatalf("UploadMedia calls = %d, want 1", fake.uploadCalls)
		}
		if fake.getConversationCalls != 2 {
			t.Fatalf("GetConversation calls = %d, want 2 (pre-upload + post-upload recheck)", fake.getConversationCalls)
		}
		if len(fake.sent) != 0 {
			t.Fatalf("SendMessage called %d times after post-upload membership swap, want 0", len(fake.sent))
		}
	})

	t.Run("membership unchanged during upload", func(t *testing.T) {
		fake := &fakeMediaSendClient{
			uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
			conversationResult: phoneThread(true, targetVic, targetCarol),
			sendResults:        []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
		}
		a := newMediaSendTestAdapter(t, fake)
		ref := storedThreadRef("group", targetVic, targetCarol)
		ref.ExactPeers = true

		if _, err := a.SendMedia(context.Background(), bridge.MediaRequest{
			AccountID:    "google-primary",
			Conversation: ref,
			Reader:       bytes.NewBufferString("data"),
			Size:         4,
			Filename:     "photo.png",
			MIME:         "image/png",
			RequestID:    "request-id",
		}); err != nil {
			t.Fatalf("SendMedia(unchanged exact peers) error = %v", err)
		}
		if fake.uploadCalls != 1 || fake.getConversationCalls != 2 || len(fake.sent) != 1 {
			t.Fatalf("calls = (upload=%d, getConv=%d, send=%d), want (1, 2, 1)", fake.uploadCalls, fake.getConversationCalls, len(fake.sent))
		}
	})
}

// Every file is checked again after its upload, not only one that needs the
// exact same people. The usual rule applies: a private chat must still be with
// the same person, and a group must keep someone it had.
func TestSendMediaChecksAnyChatAgainAfterUpload(t *testing.T) {
	const targetCarol = "+15550100003"
	private, group := storedThreadRef("direct", targetVic), storedThreadRef("group", targetVic, targetCarol)
	unknown := bridge.ConversationRef{RemoteID: "remote-conversation", Kind: "direct"}
	for _, test := range []struct {
		name          string
		ref           bridge.ConversationRef
		before, after *gmproto.Conversation
		wantLookups   int
		wantRefused   bool
	}{
		{"private chat becomes a group", private, phoneThread(false, targetVic), phoneThread(true, targetVic, targetLee), 2, true},
		{"private chat is with someone else", private, phoneThread(false, targetVic), phoneThread(false, targetLee), 2, true},
		{"private chat stays the same", private, phoneThread(false, targetVic), phoneThread(false, targetVic), 2, false},
		{"group gains a member", group, phoneThread(true, targetVic, targetCarol), phoneThread(true, targetVic, targetCarol, targetLee), 2, false},
		{"private chat with nobody stored becomes a group", unknown, phoneThread(false), phoneThread(true, targetVic, targetLee), 2, true},
		{"private chat with nobody stored is with someone", unknown, phoneThread(false), phoneThread(false, targetVic), 2, true},
		{"private chat with nobody stored stays the same", unknown, phoneThread(false), phoneThread(false), 2, false},
		{"no kind stored to compare", bridge.ConversationRef{RemoteID: "remote-conversation"}, phoneThread(false, targetVic), phoneThread(true, targetVic, targetLee), 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeMediaSendClient{
				uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
				conversationResult: test.before,
				sendResults:        []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
			}
			fake.onUpload = func() { fake.conversationResult = test.after }
			_, err := newMediaSendTestAdapter(t, fake).SendMedia(context.Background(), bridge.MediaRequest{
				AccountID:    "google-primary",
				Conversation: test.ref,
				Reader:       bytes.NewBufferString("data"),
				Size:         4,
				Filename:     "photo.png",
				MIME:         "image/png",
				RequestID:    "request-id",
			})
			wantSent := 1
			if test.wantRefused {
				wantSent = 0
				requireMovedThreadRefusal(t, requireMediaOpError(t, err), "send_media")
			} else if err != nil {
				t.Fatalf("SendMedia() error = %v", err)
			}
			if fake.uploadCalls != 1 || fake.getConversationCalls != test.wantLookups || len(fake.sent) != wantSent {
				t.Fatalf("calls = (upload=%d, lookup=%d, send=%d), want (1, %d, %d)",
					fake.uploadCalls, fake.getConversationCalls, len(fake.sent), test.wantLookups, wantSent)
			}
		})
	}
}

// The lookup after the upload must not use up the send's time, or a slow phone
// would leave the file uncertain instead of sent.
func TestSendMediaLeavesTimeForEachCallAfterTheUpload(t *testing.T) {
	for _, test := range []struct {
		name string
		ref  bridge.ConversationRef
		want time.Duration
	}{
		{"lookup and send", storedThreadRef("direct", targetVic), 8 * time.Minute},
		{"send only", bridge.ConversationRef{RemoteID: "remote-conversation"}, 9 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			var left time.Duration
			fake := &slowUploadMediaClient{
				conversation: phoneThread(false, targetVic),
				uploadFn: func(ctx context.Context, _ []byte, _, _ string) (*gmproto.MediaContent, error) {
					if deadline, ok := ctx.Deadline(); ok {
						left = time.Until(deadline)
					}
					return &gmproto.MediaContent{MediaID: "uploaded"}, nil
				},
			}
			a := newMediaSendTestAdapter(t, &fakeMediaSendClient{})
			installMediaSendClient(t, a.host.GetClient(), fake)
			a.lookupTimeoutOverride = time.Minute
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if _, err := a.SendMedia(ctx, bridge.MediaRequest{
				AccountID:    "google-primary",
				Conversation: test.ref,
				Reader:       bytes.NewBufferString("data"),
				Size:         4,
				Filename:     "photo.png",
				MIME:         "image/png",
				RequestID:    "request-id",
			}); err != nil {
				t.Fatalf("SendMedia() error = %v", err)
			}
			if left > test.want || left < test.want-30*time.Second {
				t.Fatalf("the upload had %v, want about %v of the 10 minutes", left, test.want)
			}
		})
	}
}

func TestSendReactionRefusesAThreadThatNowNamesOtherPeople(t *testing.T) {
	fake := &fakeReactionSendClient{
		conversationResult: phoneThread(true, targetLee),
		sendResult:         &gmproto.SendReactionResponse{Success: true},
	}
	a := newReactionSendTestAdapter(t, fake)

	_, err := a.SendReaction(context.Background(), bridge.ReactionRequest{
		AccountID:    "google-primary",
		Conversation: storedThreadRef("group", targetVic, "+15550100003"),
		Target:       bridge.MessageRef{RemoteID: "target-id"},
		Emoji:        "👍",
		Action:       bridge.ReactionAdd,
		RequestID:    "request-id",
	})
	requireMovedThreadRefusal(t, requireReactionOpError(t, err), "send_reaction")
	if fake.sendCalls != 0 {
		t.Fatalf("SendReaction called %d times after the refusal", fake.sendCalls)
	}
}

// The phone answered the lookup, so a refusal says nothing about the
// connection: the receive generation stays up and needs_repair stays off.
func TestMovedThreadRefusalLeavesTheReceiveLifecycleAlone(t *testing.T) {
	host := newTestApp(t)
	transport := &fakeTransport{}
	a := newTestAdapter(t, host, transport)
	run, err := a.Start(context.Background(), bridge.StartRequest{AccountID: "google-primary", Generation: 1}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	transport.emit(&gmproto.Conversation{ConversationID: "ready"})
	<-run.Ready()

	fake := &fakeTextSendClient{conversationResult: phoneThread(false, targetLee)}
	installTextSendClient(t, host.GetClient(), fake)
	for i := 0; i < 5; i++ {
		_, err = a.SendText(context.Background(), bridge.TextRequest{
			AccountID:    "google-primary",
			Conversation: storedThreadRef("direct", targetVic),
			Body:         "hello",
			RequestID:    "request-id",
		})
		requireMovedThreadRefusal(t, requireTextOpError(t, err), "send_text")
	}
	if !host.Connected.Load() {
		t.Fatal("a refused send marked the connected receive generation lost")
	}
	select {
	case terminal := <-run.Done():
		t.Fatalf("a refused send retired the receive generation with %v", terminal)
	default:
	}
	if host.GoogleStatus().NeedsRepair {
		t.Fatal("a refused send parked the Google lifecycle")
	}
}

// The 2026-11 incident shape, end to end through the real dispatcher and v2
// store with only libgm faked. v2 still binds a thread with Vic to a Google
// thread number that, since a phone swap, names the phone's thread with Lee.
// Before this check, a text in Vic's thread went to Lee. Now the dispatcher
// rejects a text and a reaction there as recipient_mismatch before either
// reaches the phone, and once the number names Vic again, sending works.
func TestDispatchRefusesAStaleGoogleBindingEndToEnd(t *testing.T) {
	f := newReactionDispatchFixture(t)
	nowMS := f.clock.Now().UnixMilli()
	identity := func(number string, isSelf bool) string {
		id := v2keys.DeriveID("identity", reactionDispatchAccountID, "e164\x1f"+number)
		if err := f.store.UpsertIdentity(sqlite.Identity{
			IdentityID: id, AccountID: reactionDispatchAccountID, Kind: "e164", CanonicalValue: number,
			RawValue: number, IsSelf: isSelf, MetadataJSON: `{}`, CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertIdentity(): %v", err)
		}
		return id
	}
	self := identity(targetSelf, true)
	vic := identity(targetVic, false)
	if err := f.store.ReplaceConversationParticipants(reactionDispatchConversationID, []sqlite.ConversationParticipant{
		{AccountID: reactionDispatchAccountID, ConversationID: reactionDispatchConversationID, IdentityID: self, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: reactionDispatchAccountID, ConversationID: reactionDispatchConversationID, IdentityID: vic, Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(): %v", err)
	}
	f.text.conversationResult = phoneThread(false, targetLee)
	f.reaction.conversationResult = phoneThread(false, targetLee)
	f.reaction.sendResult = &gmproto.SendReactionResponse{Success: true}

	text, err := f.service.SendText(f.ctx, messaging.SendTextCommand{CommonCommand: f.common(), Body: "for Vic"})
	if err != nil {
		t.Fatal(err)
	}
	reaction := f.react("v2-target")
	f.dispatch(2)
	for _, id := range []string{text.OutboxID, reaction.OutboxID} {
		delivery := f.delivery(id)
		if delivery.State != messaging.OutboxRejected || delivery.ErrorClass != string(bridge.FailureRecipientMismatch) {
			t.Fatalf("delivery %s = %+v, want rejected recipient_mismatch", id, delivery)
		}
	}
	if f.text.sendCalls != 0 || f.reaction.sendCalls != 0 {
		t.Fatalf("refused intents reached the phone: text=%d reaction=%d", f.text.sendCalls, f.reaction.sendCalls)
	}
	// Rejected is final: the dispatcher never tries it again.
	f.clock.Advance(time.Hour)
	f.dispatch(0)

	// The phone's thread names Vic again (live traffic rebound the thread):
	// sending works.
	f.text.conversationResult = phoneThread(false, targetVic)
	again, err := f.service.SendText(f.ctx, messaging.SendTextCommand{CommonCommand: f.common(), Body: "for Vic"})
	if err != nil {
		t.Fatal(err)
	}
	f.dispatch(1)
	if delivery := f.delivery(again.OutboxID); delivery.State != messaging.OutboxConfirmed {
		t.Fatalf("delivery once the thread names Vic again = %+v, want confirmed", delivery)
	}
	if f.text.sendCalls != 1 {
		t.Fatalf("SendMessage called %d times, want 1", f.text.sendCalls)
	}
}

// receive stores a message from the chat.
func (f *reactionDispatchFixture) receive(chatID, messageID string) {
	f.t.Helper()
	messages, err := sqlite.NewMessageRepository(f.store, f.clock.Now)
	if err != nil {
		f.t.Fatalf("NewMessageRepository(): %v", err)
	}
	if _, err := messages.AppendInbox(f.ctx, sqlite.InboxRecord{
		InboxID: messageID, AccountID: reactionDispatchAccountID, Generation: 1,
		DedupeKey: messageID, Codec: "test", CodecVersion: 1, Payload: []byte("test"),
	}); err != nil {
		f.t.Fatalf("AppendInbox(): %v", err)
	}
	if err := messages.ProjectMessage(f.ctx, sqlite.MessageProjection{
		InboxID: messageID,
		Message: sqlite.Message{
			MessageID: messageID, ConversationID: chatID, AccountID: reactionDispatchAccountID, RemoteMessageID: "remote-" + messageID,
			Direction: sqlite.MessageDirectionIncoming, Body: "hello", State: sqlite.MessageStateActive,
			OccurredAtMS: f.clock.Now().UnixMilli() - 60_000,
		},
	}); err != nil {
		f.t.Fatalf("ProjectMessage(): %v", err)
	}
}

// With nobody on record, the phone's answer decides: yourself, or someone the
// phone gives no address for, can be sent to, and nobody else can.
func TestDispatchToAChatWithNobodyOnRecord(t *testing.T) {
	const remoteID = "nobody-on-record"
	for _, test := range []struct {
		name  string
		kind  sqlite.ConversationKind
		phone *gmproto.Conversation
		sends bool
	}{
		{"yourself", sqlite.ConversationKindDirect, phoneThread(false), true},
		{"someone without an address", sqlite.ConversationKindDirect, phoneThread(false, ""), true},
		{"a stranger", sqlite.ConversationKindDirect, phoneThread(false, targetVic), false},
		{"a group", sqlite.ConversationKindGroup, phoneThread(true, targetVic, targetLee), false},
	} {
		// Chats from the older store have other IDs than the ones ingest derives.
		for _, chatID := range []string{v2keys.DeriveID("conversation", reactionDispatchAccountID, remoteID), "older-chat"} {
			for _, kind := range []string{"text", "media", "reaction"} {
				t.Run(test.name+"/"+chatID+"/"+kind, func(t *testing.T) {
					f := newReactionDispatchFixture(t)
					nowMS := f.clock.Now().UnixMilli()
					selfID := v2keys.DeriveID("identity", reactionDispatchAccountID, "e164\x1f"+targetSelf)
					if err := f.store.UpsertIdentity(sqlite.Identity{
						IdentityID: selfID, AccountID: reactionDispatchAccountID, Kind: "e164", CanonicalValue: targetSelf,
						RawValue: targetSelf, IsSelf: true, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
					}); err != nil {
						t.Fatalf("UpsertIdentity(): %v", err)
					}
					if err := f.store.UpsertConversation(sqlite.Conversation{
						ConversationID: chatID, AccountID: reactionDispatchAccountID, RemoteConversationID: remoteID,
						Kind: test.kind, Title: "thread", NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
						CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
					}); err != nil {
						t.Fatalf("UpsertConversation(): %v", err)
					}
					if err := f.store.ReplaceConversationParticipants(chatID, []sqlite.ConversationParticipant{
						{AccountID: reactionDispatchAccountID, ConversationID: chatID, IdentityID: selfID, Role: sqlite.ParticipantRoleMember, IsActive: true},
					}); err != nil {
						t.Fatalf("ReplaceConversationParticipants(): %v", err)
					}
					media := &fakeMediaSendClient{
						uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
						conversationResult: test.phone,
						sendResults:        []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
					}
					installMediaSendClient(t, f.adapter.host.GetClient(), media)
					f.text.conversationResult, f.reaction.conversationResult = test.phone, test.phone
					f.reaction.sendResult = &gmproto.SendReactionResponse{Success: true}
					blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
					if err != nil {
						t.Fatalf("blob.New(): %v", err)
					}
					registry := reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: f.adapter}
					if f.service, err = messaging.NewMessageService(f.store, registry, blobs, f.clock, messaging.CryptoIDSource{}); err != nil {
						t.Fatalf("NewMessageService(): %v", err)
					}

					common := messaging.CommonCommand{AccountID: reactionDispatchAccountID, ConversationID: chatID, IdempotencyKey: "key"}
					var submission messaging.Submission
					switch kind {
					case "text":
						submission, err = f.service.SendText(f.ctx, messaging.SendTextCommand{CommonCommand: common, Body: "hello"})
					case "media":
						submission, err = f.service.SendMedia(f.ctx, messaging.SendMediaCommand{
							CommonCommand: common, Content: strings.NewReader("data"), Filename: "photo.png", MIME: "image/png",
						})
					case "reaction":
						f.receive(chatID, "to-react-to")
						submission, err = f.service.SendReaction(f.ctx, messaging.SendReactionCommand{
							CommonCommand: common, TargetMessageID: "to-react-to", Emoji: "👍",
						})
					}
					if err != nil {
						t.Fatalf("submit: %v", err)
					}
					f.dispatch(1)

					delivery := f.delivery(submission.OutboxID)
					sent := f.text.sendCalls + len(media.sent) + f.reaction.sendCalls
					if test.sends {
						if delivery.State != messaging.OutboxConfirmed || sent != 1 {
							t.Fatalf("delivery = %+v with %d sends, want confirmed with 1", delivery, sent)
						}
						return
					}
					if delivery.State != messaging.OutboxRejected || delivery.ErrorClass != string(bridge.FailureRecipientMismatch) ||
						sent != 0 || media.uploadCalls != 0 {
						t.Fatalf("delivery = %+v with %d sends and %d uploads, want rejected recipient_mismatch with none", delivery, sent, media.uploadCalls)
					}
					// Later the chat may have somebody, and nobody chose to send this to them.
					if _, err := f.service.SendAgain(f.ctx, submission.OutboxID, "again"); !errors.Is(err, messaging.ErrInvalidState) {
						t.Fatalf("SendAgain() = %v, want ErrInvalidState", err)
					}
				})
			}
		}
	}
}

// While the older store still serves the app, v2 learns who a chat is with only
// from that store.
func TestDispatchFromTheOlderStoreChecksItsPeople(t *testing.T) {
	const (
		chatID = "older-store-chat"
		me     = `{"name":"Me","number":"` + targetSelf + `","is_me":true}`
		vic    = `{"name":"Vic","number":"` + targetVic + `"}`
		lee    = `{"name":"Lee","number":"` + targetLee + `"}`
	)
	for _, test := range []struct {
		name   string
		people string
		phone  *gmproto.Conversation
		sends  bool
	}{
		{"the same person", me + "," + vic, phoneThread(false, targetVic), true},
		{"someone else", me + "," + vic, phoneThread(false, targetLee), false},
		{"the same group", me + "," + vic + "," + lee, phoneThread(true, targetVic, targetLee), true},
		{"yourself", me, phoneThread(false), true},
		// The phone can list your own number again without saying it's yours.
		{"yourself, listed twice", me, phoneThread(false, targetSelf), true},
		{"the same person and yourself, listed twice", me + "," + vic, phoneThread(false, targetVic, targetSelf), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newReactionDispatchFixture(t)
			f.text.conversationResult = test.phone
			legacy, err := db.New(":memory:")
			if err != nil {
				t.Fatalf("db.New(): %v", err)
			}
			t.Cleanup(func() { _ = legacy.Close() })
			save := func(people string) {
				t.Helper()
				if err := legacy.UpsertConversation(&db.Conversation{
					ConversationID: chatID, Name: "Chat", IsGroup: test.phone.GetIsGroupChat(), Participants: people, SourcePlatform: "sms",
				}); err != nil {
					t.Fatalf("UpsertConversation(): %v", err)
				}
			}
			// The chat was already copied without its people.
			save(`[]`)
			if _, _, err := v2wire.MirrorConversation(legacy, f.store, chatID); err != nil {
				t.Fatalf("MirrorConversation(): %v", err)
			}
			save(`[` + test.people + `]`)

			submission, err := v2wire.SubmitText(f.ctx, v2wire.Deps{
				Legacy: legacy, V2: f.store, Service: f.service,
				Registry: reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: f.adapter},
			}, v2wire.TextInput{ConversationID: chatID, Body: "hello", IdempotencyKey: "key"})
			if err != nil {
				t.Fatalf("SubmitText(): %v", err)
			}
			f.dispatch(1)

			want, wantSent := messaging.OutboxRejected, 0
			if test.sends {
				want, wantSent = messaging.OutboxConfirmed, 1
			}
			if delivery := f.delivery(submission.OutboxID); delivery.State != want || f.text.sendCalls != wantSent {
				t.Fatalf("delivery = %+v with %d sends, want %s with %d", delivery, f.text.sendCalls, want, wantSent)
			}
		})
	}
}

func TestSendMediaRechecksExactPeersBeforeCaptionAndPreservesDeliveredImage(t *testing.T) {
	const targetCarol = "+15550100003"

	t.Run("adapter surfaces DispatchUncertain and suppresses caption", func(t *testing.T) {
		fake := &fakeMediaSendClient{
			uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
			conversationResult: phoneThread(true, targetVic, targetCarol),
			sendResults: []*gmproto.SendMessageResponse{
				{Status: gmproto.SendMessageResponse_SUCCESS},
				{Status: gmproto.SendMessageResponse_SUCCESS},
			},
		}
		fake.onSendMessage = func(call int) {
			if call == 1 {
				// Membership swaps while image SendMessage is in flight.
				fake.conversationResult = phoneThread(true, targetLee, targetCarol)
			}
		}
		a := newMediaSendTestAdapter(t, fake)
		ref := storedThreadRef("group", targetVic, targetCarol)
		ref.ExactPeers = true
		mediaSentCalled := false

		_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
			AccountID:    "google-primary",
			Conversation: ref,
			Reader:       bytes.NewBufferString("data"),
			Size:         4,
			Filename:     "photo.png",
			MIME:         "image/png",
			Caption:      "caption must not reach swapped group",
			RequestID:    "request-caption-swap",
			MediaSent:    func() { mediaSentCalled = true },
		})
		failure := requireMediaOpError(t, err)
		if failure.Class != bridge.FailureRecipientMismatch ||
			failure.Operation != "send_media_caption_not_sent" ||
			failure.Fingerprint != "google_caption_conversation_roster_mismatch" ||
			failure.Dispatch != bridge.DispatchUncertain {
			t.Fatalf("failure = %+v, want recipient_mismatch send_media_caption_not_sent google_caption_conversation_roster_mismatch with DispatchUncertain", failure)
		}
		msg := failure.Error()
		if !strings.Contains(msg, "image was sent") || !strings.Contains(msg, "withheld the caption") || strings.Contains(msg, "sent nothing") {
			t.Fatalf("caption refusal diagnostic = %q, want image-sent + caption-withheld without 'sent nothing'", msg)
		}
		if !mediaSentCalled {
			t.Fatal("MediaSent callback did not run after image succeeded")
		}
		if fake.getConversationCalls != 3 {
			t.Fatalf("GetConversation calls = %d, want 3 (pre-upload, post-upload, pre-caption)", fake.getConversationCalls)
		}
		if len(fake.sent) != 1 {
			t.Fatalf("SendMessage calls = %d, want 1 (image only, caption suppressed)", len(fake.sent))
		}
	})

	for _, bridgeKey := range []string{"google_messages", "google"} {
		t.Run("dispatcher marks uncertain and never resends delivered image/"+bridgeKey, func(t *testing.T) {
			ctx := context.Background()
			clock := &reactionDispatchClock{now: time.UnixMilli(1_900_000_000_000)}
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
			if err != nil {
				t.Fatalf("sqlite.Open(): %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
			if err != nil {
				t.Fatalf("blob.New(): %v", err)
			}
			nowMS := clock.Now().UnixMilli()
			if err := store.UpsertAccount(sqlite.Account{
				AccountID: reactionDispatchAccountID, BridgeKey: bridgeKey, DisplayName: "Google Messages",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("UpsertAccount(): %v", err)
			}
			convID := v2keys.DeriveID("conversation", reactionDispatchAccountID, "remote-conversation")
			if err := store.UpsertConversation(sqlite.Conversation{
				ConversationID: convID, AccountID: reactionDispatchAccountID,
				RemoteConversationID: "remote-conversation", Kind: sqlite.ConversationKindGroup, Title: "Vic + Carol",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}
			addIdentity := func(number string, isSelf bool) string {
				id := v2keys.DeriveID("identity", reactionDispatchAccountID, "e164\x1f"+number)
				if err := store.UpsertIdentity(sqlite.Identity{
					IdentityID: id, AccountID: reactionDispatchAccountID, Kind: "e164", CanonicalValue: number,
					RawValue: number, IsSelf: isSelf, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
				}); err != nil {
					t.Fatalf("UpsertIdentity(%s): %v", number, err)
				}
				return id
			}
			selfID := addIdentity(targetSelf, true)
			vicID := addIdentity(targetVic, false)
			carolID := addIdentity(targetCarol, false)
			if err := store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
				{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: selfID, Role: sqlite.ParticipantRoleMember, IsActive: true},
				{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: vicID, Role: sqlite.ParticipantRoleMember, IsActive: true},
				{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, IsActive: true},
			}); err != nil {
				t.Fatalf("ReplaceConversationParticipants(): %v", err)
			}

			fake := &fakeMediaSendClient{
				uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
				conversationResult: phoneThread(true, targetVic, targetCarol),
				sendResults: []*gmproto.SendMessageResponse{
					{Status: gmproto.SendMessageResponse_SUCCESS},
					{Status: gmproto.SendMessageResponse_SUCCESS},
				},
			}
			fake.onSendMessage = func(call int) {
				if call == 1 {
					fake.conversationResult = phoneThread(true, targetLee, targetCarol)
				}
			}
			adapter := newMediaSendTestAdapter(t, fake)
			registry := reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: adapter}
			service, err := messaging.NewMessageService(store, registry, blobs, clock, messaging.CryptoIDSource{})
			if err != nil {
				t.Fatalf("NewMessageService(): %v", err)
			}
			sub, err := service.SendMedia(ctx, messaging.SendMediaCommand{
				CommonCommand: messaging.CommonCommand{
					AccountID:                    reactionDispatchAccountID,
					ConversationID:               convID,
					ExpectedRemoteConversationID: "remote-conversation",
					ExpectedTarget: &sqlite.ExpectedTarget{
						Kind:                 sqlite.ConversationKindGroup,
						RemoteConversationID: "remote-conversation",
						PeerIdentityIDs:      []string{vicID, carolID},
						PeerKeys:             []string{"e164\x1f" + targetVic, "e164\x1f" + targetCarol},
						ExactPeers:           true,
					},
					IdempotencyKey: "caption-swap-dispatch-" + bridgeKey,
				},
				Content:  bytes.NewBufferString("imgdata"),
				Filename: "photo.png",
				MIME:     "image/png",
				Caption:  "caption blocked after swap",
			})
			if err != nil {
				t.Fatalf("SendMedia(): %v", err)
			}
			if _, err := service.DispatchDue(ctx, 10); err != nil {
				t.Fatalf("DispatchDue(1): %v", err)
			}
			delivery, err := service.Get(ctx, sub.OutboxID)
			if err != nil || delivery.State != messaging.OutboxUncertain {
				t.Fatalf("delivery = (%+v, %v), want uncertain (delivered image preserved)", delivery, err)
			}
			outboxRepo, err := sqlite.NewOutboxRepository(store, clock.Now)
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			rowBeforeEcho, err := outboxRepo.FindByID(ctx, sub.OutboxID)
			if err != nil {
				t.Fatalf("FindByID(before echo): %v", err)
			}
			if rowBeforeEcho.ErrorDetail == nil ||
				!strings.Contains(*rowBeforeEcho.ErrorDetail, "image was sent") ||
				!strings.Contains(*rowBeforeEcho.ErrorDetail, "withheld the caption") ||
				strings.Contains(*rowBeforeEcho.ErrorDetail, "sent nothing") {
				t.Fatalf("persisted error_detail = %v, want image-sent + caption-withheld diagnostic", rowBeforeEcho.ErrorDetail)
			}
			// A tagged image echo must bind the image's remote ID while keeping the
			// row uncertain because the caption was deliberately withheld.
			if _, err := service.ObserveTransportEcho(ctx, messaging.TransportEcho{
				AccountID:          reactionDispatchAccountID,
				TransportRequestID: rowBeforeEcho.TransportRequestID,
				RemoteMessageID:    "gm-img-tagged-echo",
			}); err != nil {
				t.Fatalf("ObserveTransportEcho(tagged image echo): %v", err)
			}
			deliveryAfterEcho, err := service.Get(ctx, sub.OutboxID)
			if err != nil || deliveryAfterEcho.State != messaging.OutboxUncertain {
				t.Fatalf("delivery after tagged image echo = (%+v, %v), want still uncertain", deliveryAfterEcho, err)
			}
			rowAfterEcho, err := outboxRepo.FindByID(ctx, sub.OutboxID)
			if err != nil {
				t.Fatalf("FindByID(after echo): %v", err)
			}
			if rowAfterEcho.ResultRemoteID == nil || *rowAfterEcho.ResultRemoteID != "gm-img-tagged-echo" {
				t.Fatalf("ResultRemoteID after tagged image echo = %v, want gm-img-tagged-echo", rowAfterEcho.ResultRemoteID)
			}
			if rowAfterEcho.ErrorDetail == nil || !strings.Contains(*rowAfterEcho.ErrorDetail, "withheld the caption") {
				t.Fatalf("ErrorDetail after tagged image echo = %v, want caption-withheld diagnostic preserved", rowAfterEcho.ErrorDetail)
			}

			// An unrelated outgoing text with the same body as the withheld caption
			// must NOT settle or confirm the uncertain media intent.
			clock.Advance(time.Second)
			msgRepo, err := sqlite.NewMessageRepository(store, clock.Now)
			if err != nil {
				t.Fatalf("NewMessageRepository(): %v", err)
			}
			if _, err := msgRepo.AppendInbox(ctx, sqlite.InboxRecord{
				InboxID: "inbox-unrelated-text-" + bridgeKey, AccountID: reactionDispatchAccountID, Generation: 1,
				DedupeKey: "unrelated-text-" + bridgeKey, Codec: "test", CodecVersion: 1, Payload: []byte("{}"),
			}); err != nil {
				t.Fatalf("AppendInbox(unrelated text): %v", err)
			}
			if err := msgRepo.ProjectMessage(ctx, sqlite.MessageProjection{
				InboxID: "inbox-unrelated-text-" + bridgeKey,
				Message: sqlite.Message{
					MessageID: "msg-unrelated-text-" + bridgeKey, ConversationID: convID,
					AccountID: reactionDispatchAccountID, RemoteMessageID: "gm-unrelated-text-echo",
					Direction: sqlite.MessageDirectionOutgoing, Body: "caption blocked after swap",
					State: sqlite.MessageStateActive, OccurredAtMS: clock.Now().UnixMilli(),
				},
			}); err != nil {
				t.Fatalf("ProjectMessage(unrelated text): %v", err)
			}
			if _, err := service.ObserveUncorrelatedEcho(ctx, messaging.UncorrelatedEcho{
				AccountID:            reactionDispatchAccountID,
				RemoteConversationID: "remote-conversation",
				RemoteMessageID:      "gm-unrelated-text-echo",
				Body:                 "caption blocked after swap",
				OccurredAt:           clock.Now(),
				SeenAt:               clock.Now(),
			}); err != nil {
				t.Fatalf("ObserveUncorrelatedEcho(unrelated text): %v", err)
			}
			deliveryAfterText, err := service.Get(ctx, sub.OutboxID)
			if err != nil || deliveryAfterText.State != messaging.OutboxUncertain {
				t.Fatalf("delivery after unrelated text echo = (%+v, %v), want still uncertain", deliveryAfterText, err)
			}
			rowAfterText, err := outboxRepo.FindByID(ctx, sub.OutboxID)
			if err != nil {
				t.Fatalf("FindByID(after unrelated text): %v", err)
			}
			if rowAfterText.ErrorDetail == nil || !strings.Contains(*rowAfterText.ErrorDetail, "withheld the caption") {
				t.Fatalf("ErrorDetail after unrelated text = %v, want caption-withheld diagnostic preserved", rowAfterText.ErrorDetail)
			}
			unrelatedMsg, err := msgRepo.GetMessage(ctx, "msg-unrelated-text-"+bridgeKey)
			if err != nil || unrelatedMsg.Body != "caption blocked after swap" {
				t.Fatalf("unrelated outgoing message = (%+v, %v), want intact", unrelatedMsg, err)
			}

			// Advancing the clock must never resend the delivered image.
			clock.Advance(time.Hour)
			if _, err := service.DispatchDue(ctx, 10); err != nil {
				t.Fatalf("DispatchDue(2): %v", err)
			}
			if len(fake.sent) != 1 {
				t.Fatalf("SendMessage calls after retry window = %d, want 1", len(fake.sent))
			}
		})
	}

	// Verify pre-caption lookup timeout, nil response, and context cancellation
	// all surface send_media_caption_not_sent with DispatchUncertain and never
	// allow an unrelated matching text echo to settle the unattempted caption.
	for _, tc := range []struct {
		name string
		fail func(cancel context.CancelFunc, call int) (*gmproto.Conversation, error)
	}{
		{
			name: "pre-caption lookup timeout",
			fail: func(_ context.CancelFunc, _ int) (*gmproto.Conversation, error) {
				return nil, unanswered(gmproto.ActionType_GET_CONVERSATION)
			},
		},
		{
			name: "pre-caption lookup nil conversation",
			fail: func(_ context.CancelFunc, _ int) (*gmproto.Conversation, error) {
				return nil, nil
			},
		},
		{
			name: "pre-caption context canceled",
			fail: func(cancel context.CancelFunc, _ int) (*gmproto.Conversation, error) {
				cancel()
				return phoneThread(true, targetVic, targetCarol), nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &fakeMediaSendClient{
				uploadResult: &gmproto.MediaContent{MediaID: "uploaded"},
				sendResults:  []*gmproto.SendMessageResponse{{Status: gmproto.SendMessageResponse_SUCCESS}},
			}
			fake.onGetConversation = func(call int) (*gmproto.Conversation, error) {
				if call <= 2 {
					return phoneThread(true, targetVic, targetCarol), nil
				}
				return tc.fail(cancel, call)
			}
			a := newMediaSendTestAdapter(t, fake)
			ref := storedThreadRef("group", targetVic, targetCarol)
			ref.ExactPeers = true
			_, err := a.SendMedia(ctx, bridge.MediaRequest{
				AccountID:    "google-primary",
				Conversation: ref,
				Reader:       bytes.NewBufferString("data"),
				Size:         4,
				Filename:     "photo.png",
				MIME:         "image/png",
				Caption:      "unattempted caption",
				RequestID:    "req-" + tc.name,
			})
			failure := requireMediaOpError(t, err)
			if failure.Operation != "send_media_caption_not_sent" || failure.Dispatch != bridge.DispatchUncertain {
				t.Fatalf("%s failure = %+v, want Operation=send_media_caption_not_sent Dispatch=DispatchUncertain", tc.name, failure)
			}
			if len(fake.sent) != 1 {
				t.Fatalf("%s SendMessage calls = %d, want 1 (image only)", tc.name, len(fake.sent))
			}
		})
	}
}

func TestSendMediaPostUploadLookupTimeoutsReachStuckThreshold(t *testing.T) {
	const targetCarol = "+15550100003"
	fake := &fakeMediaSendClient{
		uploadResult: &gmproto.MediaContent{MediaID: "uploaded"},
	}
	fake.onGetConversation = func(call int) (*gmproto.Conversation, error) {
		// Pre-upload lookup (odd call) succeeds; post-upload lookup (even call) times out.
		if call%2 == 1 {
			return phoneThread(true, targetVic, targetCarol), nil
		}
		return nil, unanswered(gmproto.ActionType_GET_CONVERSATION)
	}
	a := newMediaSendTestAdapter(t, fake)
	clock := newSilenceClock()
	a.silence.now = clock.Now

	ref := storedThreadRef("group", targetVic, targetCarol)
	ref.ExactPeers = true

	for attempt := 1; attempt <= phoneSilenceMaxStuck; attempt++ {
		_, err := a.SendMedia(context.Background(), bridge.MediaRequest{
			AccountID:    "google-primary",
			Conversation: ref,
			Reader:       bytes.NewBufferString("data"),
			Size:         4,
			Filename:     "photo.png",
			MIME:         "image/png",
			RequestID:    "media-stuck-recheck-req",
		})
		failure := requireMediaOpError(t, err)
		if failure.Dispatch != bridge.DispatchNotCalled {
			t.Fatalf("attempt %d: Dispatch = %q, want DispatchNotCalled", attempt, failure.Dispatch)
		}
		if attempt < phoneSilenceMaxStuck {
			if failure.Class != bridge.FailureTransient || failure.Fingerprint != "google_conversation_get_unanswered" {
				t.Fatalf("attempt %d: failure = %+v, want transient google_conversation_get_unanswered", attempt, failure)
			}
			clock.Advance(failure.RetryAt.Sub(clock.Now()) + time.Hour)
			continue
		}
		if failure.Class != bridge.FailureUnsupported || failure.Fingerprint != "google_conversation_get_never_answered" {
			t.Fatalf("attempt %d: failure = %+v, want unsupported google_conversation_get_never_answered", attempt, failure)
		}
	}
	if len(fake.sent) != 0 {
		t.Fatalf("SendMessage calls = %d, want 0", len(fake.sent))
	}
}

func TestNativeSubmitV2GooglePreservesOrdinaryGroupOverlapAndSelfOnlyPolicy(t *testing.T) {
	const targetCarol = "+15550100003"
	ctx := context.Background()
	clock := &reactionDispatchClock{now: time.UnixMilli(1_900_000_000_000)}
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	nowMS := clock.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID: reactionDispatchAccountID, BridgeKey: "google", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	convID := v2keys.DeriveID("conversation", reactionDispatchAccountID, "remote-conversation")
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID: convID, AccountID: reactionDispatchAccountID,
		RemoteConversationID: "remote-conversation", Kind: sqlite.ConversationKindGroup, Title: "Vic + Carol",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	addIdentity := func(number string, isSelf bool) string {
		id := v2keys.DeriveID("identity", reactionDispatchAccountID, "e164\x1f"+number)
		if err := store.UpsertIdentity(sqlite.Identity{
			IdentityID: id, AccountID: reactionDispatchAccountID, Kind: "e164", CanonicalValue: number,
			RawValue: number, IsSelf: isSelf, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", number, err)
		}
		return id
	}
	selfID := addIdentity(targetSelf, true)
	vicID := addIdentity(targetVic, false)
	carolID := addIdentity(targetCarol, false)
	leeID := addIdentity(targetLee, false)
	if err := store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
		{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: selfID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: vicID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(initial): %v", err)
	}

	fakeText := &fakeTextSendClient{
		conversationResult: phoneThread(true, targetCarol, targetLee),
		sendResult:         &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS},
	}
	fakeMedia := &fakeMediaSendClient{
		uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
		conversationResult: phoneThread(true, targetCarol, targetLee),
		sendResults: []*gmproto.SendMessageResponse{
			{Status: gmproto.SendMessageResponse_SUCCESS},
			{Status: gmproto.SendMessageResponse_SUCCESS},
		},
	}
	adapter := newTextSendTestAdapter(t, fakeText)
	installMediaSendClient(t, adapter.host.GetClient(), fakeMedia)
	registry := reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: adapter}
	service, err := messaging.NewMessageService(store, registry, blobs, clock, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	deps := v2wire.NativeDeps{V2: store, Service: service, Registry: registry}

	// 1. Overlapping group: submit native text + media for {Vic, Carol}, then Lee joins
	// in v2 ({Vic, Carol, Lee}) while the phone reports overlapping {Carol, Lee}.
	textOverlap, err := v2wire.SubmitTextV2(ctx, deps, v2wire.TextInput{
		ConversationID: convID, Body: "native overlap text", IdempotencyKey: "native-overlap-text",
	})
	if err != nil {
		t.Fatalf("SubmitTextV2(overlap): %v", err)
	}
	mediaOverlap, err := v2wire.SubmitMediaV2(ctx, deps, v2wire.MediaInput{
		ConversationID: convID, Content: bytes.NewBufferString("img1"),
		Filename: "a.png", MIME: "image/png", IdempotencyKey: "native-overlap-media",
	})
	if err != nil {
		t.Fatalf("SubmitMediaV2(overlap): %v", err)
	}
	if err := store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
		{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: selfID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: vicID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: leeID, Role: sqlite.ParticipantRoleMember, IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(Lee joined): %v", err)
	}
	if _, err := service.DispatchDue(ctx, 10); err != nil {
		t.Fatalf("DispatchDue(overlap): %v", err)
	}
	for _, id := range []string{textOverlap.OutboxID, mediaOverlap.OutboxID} {
		d, err := service.Get(ctx, id)
		if err != nil || d.State != messaging.OutboxConfirmed {
			t.Fatalf("native overlap send %q = (%+v, %v), want confirmed", id, d, err)
		}
	}
	if fakeMedia.getConversationCalls != 2 {
		t.Fatalf("native media GetConversation calls = %d, want 2 (before and after the upload)", fakeMedia.getConversationCalls)
	}

	// 2. Self-only phone response: native text + media still succeed under ordinary policy.
	fakeText.conversationResult = phoneThread(true)
	fakeMedia.conversationResult = phoneThread(true)
	textSelfOnly, err := v2wire.SubmitTextV2(ctx, deps, v2wire.TextInput{
		ConversationID: convID, Body: "native self-only text", IdempotencyKey: "native-selfonly-text",
	})
	if err != nil {
		t.Fatalf("SubmitTextV2(self-only): %v", err)
	}
	mediaSelfOnly, err := v2wire.SubmitMediaV2(ctx, deps, v2wire.MediaInput{
		ConversationID: convID, Content: bytes.NewBufferString("img2"),
		Filename: "b.png", MIME: "image/png", IdempotencyKey: "native-selfonly-media",
	})
	if err != nil {
		t.Fatalf("SubmitMediaV2(self-only): %v", err)
	}
	if _, err := service.DispatchDue(ctx, 10); err != nil {
		t.Fatalf("DispatchDue(self-only): %v", err)
	}
	for _, id := range []string{textSelfOnly.OutboxID, mediaSelfOnly.OutboxID} {
		d, err := service.Get(ctx, id)
		if err != nil || d.State != messaging.OutboxConfirmed {
			t.Fatalf("native self-only send %q = (%+v, %v), want confirmed", id, d, err)
		}
	}
}

type controlledMediaTimer struct {
	ch       chan time.Time
	onStop   func()
	stopOnce *sync.Once
}

func (t *controlledMediaTimer) C() <-chan time.Time { return t.ch }
func (t *controlledMediaTimer) Stop() bool {
	if t.onStop != nil && t.stopOnce != nil {
		t.stopOnce.Do(t.onStop)
	}
	return true
}

type controlledMediaClock struct {
	mu         sync.Mutex
	now        time.Time
	deadlineCh chan time.Time
	armed      chan struct{}
	onStop     func()
	stopOnce   sync.Once
}

func newControlledMediaClock(now time.Time) *controlledMediaClock {
	return &controlledMediaClock{
		now:        now,
		deadlineCh: make(chan time.Time, 1),
		armed:      make(chan struct{}, 1),
	}
}

func (c *controlledMediaClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *controlledMediaClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *controlledMediaClock) NewTimer(time.Duration) messaging.Timer {
	select {
	case c.armed <- struct{}{}:
	default:
	}
	c.mu.Lock()
	onStop := c.onStop
	c.mu.Unlock()
	return &controlledMediaTimer{ch: c.deadlineCh, onStop: onStop, stopOnce: &c.stopOnce}
}

func (c *controlledMediaClock) FireDeadline() {
	c.mu.Lock()
	now := c.now
	c.mu.Unlock()
	c.deadlineCh <- now
}

func TestDispatchAbandonDuringPreCaptionRecheckPreservesCaptionNotSent(t *testing.T) {
	const targetCarol = "+15550100003"

	setup := func(t *testing.T, fake *fakeMediaSendClient) (*sqlite.Store, *messaging.MessageService, *controlledMediaClock, string, messaging.Submission) {
		t.Helper()
		ctx := context.Background()
		store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
		if err != nil {
			t.Fatalf("sqlite.Open(): %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
		if err != nil {
			t.Fatalf("blob.New(): %v", err)
		}
		clock := newControlledMediaClock(time.Date(2026, time.May, 2, 12, 0, 0, 0, time.UTC))
		nowMS := clock.Now().UnixMilli()
		if err := store.UpsertAccount(sqlite.Account{
			AccountID: reactionDispatchAccountID, BridgeKey: "google_messages", DisplayName: "Google Messages",
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertAccount(): %v", err)
		}
		convID := v2keys.DeriveID("conversation", reactionDispatchAccountID, "remote-conversation")
		if err := store.UpsertConversation(sqlite.Conversation{
			ConversationID: convID, AccountID: reactionDispatchAccountID,
			RemoteConversationID: "remote-conversation", Kind: sqlite.ConversationKindGroup, Title: "Vic + Carol",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		addIdentity := func(number string, isSelf bool) string {
			id := v2keys.DeriveID("identity", reactionDispatchAccountID, "e164\x1f"+number)
			if err := store.UpsertIdentity(sqlite.Identity{
				IdentityID: id, AccountID: reactionDispatchAccountID, Kind: "e164", CanonicalValue: number,
				RawValue: number, IsSelf: isSelf, MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("UpsertIdentity(%s): %v", number, err)
			}
			return id
		}
		selfID := addIdentity(targetSelf, true)
		vicID := addIdentity(targetVic, false)
		carolID := addIdentity(targetCarol, false)
		if err := store.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
			{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: selfID, Role: sqlite.ParticipantRoleMember, IsActive: true},
			{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: vicID, Role: sqlite.ParticipantRoleMember, IsActive: true},
			{AccountID: reactionDispatchAccountID, ConversationID: convID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(): %v", err)
		}

		adapter := newTextSendTestAdapter(t, &fakeTextSendClient{})
		installMediaSendClient(t, adapter.host.GetClient(), fake)
		registry := reactionDispatchRegistry{accountID: reactionDispatchAccountID, adapter: adapter}
		service, err := messaging.NewMessageService(store, registry, blobs, clock, messaging.CryptoIDSource{})
		if err != nil {
			t.Fatalf("NewMessageService(): %v", err)
		}
		sub, err := service.SendMedia(ctx, messaging.SendMediaCommand{
			CommonCommand: messaging.CommonCommand{
				AccountID:      reactionDispatchAccountID,
				ConversationID: convID,
				IdempotencyKey: "abandon-precaption-" + t.Name(),
				ExpectedTarget: &sqlite.ExpectedTarget{
					RemoteConversationID: "remote-conversation",
					Kind:                 sqlite.ConversationKindGroup,
					PeerIdentityIDs:      []string{vicID, carolID},
					ExactPeers:           true,
				},
			},
			Content:  bytes.NewBufferString("fake-png-bytes"),
			Filename: "photo.png",
			MIME:     "image/png",
			Caption:  "caption under deadline",
		})
		if err != nil {
			t.Fatalf("SendMedia(): %v", err)
		}
		return store, service, clock, convID, sub
	}

	waitAbandonedSettled := func(t *testing.T, service *messaging.MessageService) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for service.DispatchHealth().AbandonedStillRunning > 0 {
			if time.Now().After(deadline) {
				t.Fatalf("abandoned transport goroutine did not exit: %+v", service.DispatchHealth())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	t.Run("abandoned during 3rd GetConversation records send_media_caption_not_sent and blocks reconciliation", func(t *testing.T) {
		ctx := context.Background()
		enteredThirdLookup := make(chan struct{})
		releaseThirdLookup := make(chan struct{})
		gateEvaluatedBeforeCancel := make(chan bool, 1)
		fake := &fakeMediaSendClient{
			uploadResult: &gmproto.MediaContent{MediaID: "uploaded"},
			sendResults: []*gmproto.SendMessageResponse{
				{Status: gmproto.SendMessageResponse_SUCCESS},
				{Status: gmproto.SendMessageResponse_SUCCESS},
			},
			onGetConversation: func(call int) (*gmproto.Conversation, error) {
				if call == 3 {
					close(enteredThirdLookup)
					<-releaseThirdLookup
				}
				return phoneThread(true, targetVic, targetCarol), nil
			},
		}
		store, service, clock, convID, sub := setup(t, fake)

		// Release the 3rd GetConversation inside defer deadline.Stop(), which runs
		// AFTER s.transport.abandon records abandonment and closes the caption gate,
		// and BEFORE defer cancel() cancels callCtx. The adapter therefore observes
		// ctx.Err() == nil and MUST be stopped by the caption gate itself.
		clock.mu.Lock()
		clock.onStop = func() {
			close(releaseThirdLookup)
			deadline := time.Now().Add(5 * time.Second)
			for service.DispatchHealth().AbandonedStillRunning > 0 {
				if time.Now().After(deadline) {
					gateEvaluatedBeforeCancel <- false
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			gateEvaluatedBeforeCancel <- true
		}
		clock.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			_, err := service.DispatchDue(ctx, 1)
			done <- err
		}()

		select {
		case <-enteredThirdLookup:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for 3rd GetConversation")
		}
		select {
		case <-clock.armed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for media deadline timer")
		}
		clock.Advance(5 * time.Minute)
		clock.FireDeadline()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for DispatchDue to abandon")
		}

		select {
		case ok := <-gateEvaluatedBeforeCancel:
			if !ok {
				t.Fatal("abandoned 3rd GetConversation goroutine did not exit before defer cancel()")
			}
		default:
			t.Fatal("controlled timer Stop() hook did not run during abandonment")
		}
		waitAbandonedSettled(t, service)

		if len(fake.sent) != 1 {
			t.Fatalf("SendMessage calls = %d, want 1 (image only; caption withheld after abandon)", len(fake.sent))
		}
		if health := service.DispatchHealth(); health.AbandonedCalls != 1 {
			t.Fatalf("DispatchHealth().AbandonedCalls = %d, want 1", health.AbandonedCalls)
		}

		delivery, err := service.Get(ctx, sub.OutboxID)
		if err != nil {
			t.Fatalf("service.Get(): %v", err)
		}
		if delivery.State != messaging.OutboxUncertain || delivery.ErrorCode != "send_media_caption_not_sent" {
			t.Fatalf("delivery = %+v, want uncertain with send_media_caption_not_sent", delivery)
		}

		outboxRepo, err := sqlite.NewOutboxRepository(store, clock.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		row, err := outboxRepo.FindByID(ctx, sub.OutboxID)
		if err != nil {
			t.Fatalf("FindByID(): %v", err)
		}

		// 1. Tagged image echo binds ResultRemoteID while keeping uncertainty and error_code.
		if _, err := service.ObserveTransportEcho(ctx, messaging.TransportEcho{
			AccountID:          reactionDispatchAccountID,
			TransportRequestID: row.TransportRequestID,
			RemoteMessageID:    "gm-img-abandoned-echo",
		}); err != nil {
			t.Fatalf("ObserveTransportEcho(): %v", err)
		}
		afterImg, err := service.Get(ctx, sub.OutboxID)
		if err != nil || afterImg.State != messaging.OutboxUncertain ||
			afterImg.RemoteMessageID != "gm-img-abandoned-echo" ||
			afterImg.ErrorCode != "send_media_caption_not_sent" {
			t.Fatalf("delivery after tagged image echo = (%+v, %v), want uncertain bound to gm-img-abandoned-echo with send_media_caption_not_sent", afterImg, err)
		}

		// 2. Unrelated outgoing text matching the withheld caption must NOT settle via live reconciliation.
		clock.Advance(time.Second)
		msgRepo, err := sqlite.NewMessageRepository(store, clock.Now)
		if err != nil {
			t.Fatalf("NewMessageRepository(): %v", err)
		}
		if _, err := msgRepo.AppendInbox(ctx, sqlite.InboxRecord{
			InboxID: "inbox-abandoned-text", AccountID: reactionDispatchAccountID, Generation: 1,
			DedupeKey: "abandoned-text", Codec: "test", CodecVersion: 1, Payload: []byte("{}"),
		}); err != nil {
			t.Fatalf("AppendInbox(): %v", err)
		}
		if err := msgRepo.ProjectMessage(ctx, sqlite.MessageProjection{
			InboxID: "inbox-abandoned-text",
			Message: sqlite.Message{
				MessageID: "msg-abandoned-unrelated-text", ConversationID: convID,
				AccountID: reactionDispatchAccountID, RemoteMessageID: "gm-abandoned-unrelated-text",
				Direction: sqlite.MessageDirectionOutgoing, Body: "caption under deadline",
				State: sqlite.MessageStateActive, OccurredAtMS: clock.Now().UnixMilli(),
			},
		}); err != nil {
			t.Fatalf("ProjectMessage(): %v", err)
		}
		if _, err := service.ObserveUncorrelatedEcho(ctx, messaging.UncorrelatedEcho{
			AccountID:            reactionDispatchAccountID,
			RemoteConversationID: "remote-conversation",
			RemoteMessageID:      "gm-abandoned-unrelated-text",
			Body:                 "caption under deadline",
			OccurredAt:           clock.Now(),
			SeenAt:               clock.Now(),
		}); err != nil {
			t.Fatalf("ObserveUncorrelatedEcho(): %v", err)
		}

		// 3. Direct ReconcileCaptionEcho must also return Noop.
		captionOutcome, err := outboxRepo.ReconcileCaptionEcho(ctx, sqlite.ReconcileRequest{
			AccountID:          reactionDispatchAccountID,
			TransportRequestID: row.TransportRequestID,
			ResultRemoteID:     "gm-abandoned-tagged-caption",
		})
		if err != nil || captionOutcome != sqlite.ReconcileOutcomeNoop {
			t.Fatalf("ReconcileCaptionEcho() = (%q, %v), want (noop, nil)", captionOutcome, err)
		}

		// 4. Startup repair must also leave the unattempted caption untouched.
		if _, err := outboxRepo.RepairUncorrelatedEchoDuplicates(ctx); err != nil {
			t.Fatalf("RepairUncorrelatedEchoDuplicates(): %v", err)
		}
		afterRepair, err := service.Get(ctx, sub.OutboxID)
		if err != nil || afterRepair.State != messaging.OutboxUncertain ||
			afterRepair.RemoteMessageID != "gm-img-abandoned-echo" ||
			afterRepair.ErrorCode != "send_media_caption_not_sent" {
			t.Fatalf("delivery after repair = (%+v, %v), want still uncertain bound to gm-img-abandoned-echo with send_media_caption_not_sent", afterRepair, err)
		}
		sentMsg, err := msgRepo.GetMessage(ctx, sub.LocalMessageID)
		if err != nil || sentMsg.Body != "caption under deadline" {
			t.Fatalf("sent media local message = (%+v, %v), want unsplit caption body preserved", sentMsg, err)
		}
		if msg, err := msgRepo.GetMessage(ctx, "msg-abandoned-unrelated-text"); err != nil || msg.Body != "caption under deadline" {
			t.Fatalf("unrelated phone text = (%+v, %v), want intact", msg, err)
		}
	})

	t.Run("abandoned during caption SendMessage preserves transport_timeout uncertainty", func(t *testing.T) {
		ctx := context.Background()
		enteredCaptionSend := make(chan struct{})
		releaseCaptionSend := make(chan struct{})
		fake := &fakeMediaSendClient{
			uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
			conversationResult: phoneThread(true, targetVic, targetCarol),
			sendResults: []*gmproto.SendMessageResponse{
				{Status: gmproto.SendMessageResponse_SUCCESS},
				{Status: gmproto.SendMessageResponse_SUCCESS},
			},
			onSendMessage: func(call int) {
				if call == 2 {
					close(enteredCaptionSend)
					<-releaseCaptionSend
				}
			},
		}
		store, service, clock, _, sub := setup(t, fake)

		done := make(chan error, 1)
		go func() {
			_, err := service.DispatchDue(ctx, 1)
			done <- err
		}()

		select {
		case <-enteredCaptionSend:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for caption SendMessage")
		}
		select {
		case <-clock.armed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for media deadline timer")
		}
		clock.Advance(5 * time.Minute)
		clock.FireDeadline()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for DispatchDue to abandon")
		}

		close(releaseCaptionSend)
		waitAbandonedSettled(t, service)

		delivery, err := service.Get(ctx, sub.OutboxID)
		if err != nil {
			t.Fatalf("service.Get(): %v", err)
		}
		if delivery.State != messaging.OutboxUncertain || delivery.ErrorCode != "transport_timeout" {
			t.Fatalf("delivery = %+v, want uncertain with transport_timeout (genuine caption-call uncertainty)", delivery)
		}

		// Tagged image echo + tagged caption echo can still settle a genuinely attempted caption.
		outboxRepo, err := sqlite.NewOutboxRepository(store, clock.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		row, err := outboxRepo.FindByID(ctx, sub.OutboxID)
		if err != nil {
			t.Fatalf("FindByID(): %v", err)
		}
		if _, err := service.ObserveTransportEcho(ctx, messaging.TransportEcho{
			AccountID:          reactionDispatchAccountID,
			TransportRequestID: row.TransportRequestID,
			RemoteMessageID:    "gm-img-genuine-echo",
		}); err != nil {
			t.Fatalf("ObserveTransportEcho(image): %v", err)
		}
		if _, err := service.ObserveTransportEcho(ctx, messaging.TransportEcho{
			AccountID:          reactionDispatchAccountID,
			TransportRequestID: row.TransportRequestID + bridge.CaptionRequestIDSuffix,
			RemoteMessageID:    "gm-caption-genuine-echo",
		}); err != nil {
			t.Fatalf("ObserveTransportEcho(caption): %v", err)
		}
		settled, err := service.Get(ctx, sub.OutboxID)
		if err != nil || settled.State != messaging.OutboxConfirmed {
			t.Fatalf("delivery after genuine image+caption echoes = (%+v, %v), want confirmed", settled, err)
		}
	})

	t.Run("abandoned during image SendMessage denies late caption gate before cancel", func(t *testing.T) {
		ctx := context.Background()
		enteredImageSend := make(chan struct{})
		releaseImageSend := make(chan struct{})
		gateEvaluatedBeforeCancel := make(chan bool, 1)
		fake := &fakeMediaSendClient{
			uploadResult:       &gmproto.MediaContent{MediaID: "uploaded"},
			conversationResult: phoneThread(true, targetVic, targetCarol),
			sendResults: []*gmproto.SendMessageResponse{
				{Status: gmproto.SendMessageResponse_SUCCESS},
				{Status: gmproto.SendMessageResponse_SUCCESS},
			},
			onSendMessage: func(call int) {
				if call == 1 {
					close(enteredImageSend)
					<-releaseImageSend
				}
			},
		}
		store, service, clock, convID, sub := setup(t, fake)

		// Release the first SendMessage (image) inside defer deadline.Stop(), which
		// runs AFTER s.transport.abandon records abandonment (transitioning None ->
		// AbandonedEarly under captionGateMu) and BEFORE defer cancel() cancels callCtx.
		// The adapter sees image SUCCESS + live ctx + matching 3rd lookup, and MUST
		// still be blocked from sending the caption by the terminal gate.
		clock.mu.Lock()
		clock.onStop = func() {
			close(releaseImageSend)
			deadline := time.Now().Add(5 * time.Second)
			for service.DispatchHealth().AbandonedStillRunning > 0 {
				if time.Now().After(deadline) {
					gateEvaluatedBeforeCancel <- false
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			gateEvaluatedBeforeCancel <- true
		}
		clock.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			_, err := service.DispatchDue(ctx, 1)
			done <- err
		}()

		select {
		case <-enteredImageSend:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for image SendMessage")
		}
		select {
		case <-clock.armed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for media deadline timer")
		}
		clock.Advance(5 * time.Minute)
		clock.FireDeadline()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for DispatchDue to abandon")
		}

		select {
		case ok := <-gateEvaluatedBeforeCancel:
			if !ok {
				t.Fatal("abandoned image SendMessage goroutine did not exit before defer cancel()")
			}
		default:
			t.Fatal("controlled timer Stop() hook did not run during abandonment")
		}
		waitAbandonedSettled(t, service)

		if len(fake.sent) != 1 {
			t.Fatalf("SendMessage calls = %d, want 1 (late caption gate must withhold caption)", len(fake.sent))
		}
		// Because abandonment fired while the image call itself was unresolved AND
		// terminally withheld the caption, the stored error_code records both.
		delivery, err := service.Get(ctx, sub.OutboxID)
		if err != nil {
			t.Fatalf("service.Get(): %v", err)
		}
		if delivery.State != messaging.OutboxUncertain || delivery.ErrorCode != "transport_timeout_caption_not_sent" {
			t.Fatalf("delivery = %+v, want uncertain with transport_timeout_caption_not_sent", delivery)
		}

		outboxRepo, err := sqlite.NewOutboxRepository(store, clock.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		row, err := outboxRepo.FindByID(ctx, sub.OutboxID)
		if err != nil {
			t.Fatalf("FindByID(): %v", err)
		}

		// 1. Tagged image echo binds the image while keeping uncertainty and caption-withheld code.
		if _, err := service.ObserveTransportEcho(ctx, messaging.TransportEcho{
			AccountID:          reactionDispatchAccountID,
			TransportRequestID: row.TransportRequestID,
			RemoteMessageID:    "gm-img-early-abandon-echo",
		}); err != nil {
			t.Fatalf("ObserveTransportEcho(): %v", err)
		}
		afterImg, err := service.Get(ctx, sub.OutboxID)
		if err != nil || afterImg.State != messaging.OutboxUncertain ||
			afterImg.RemoteMessageID != "gm-img-early-abandon-echo" ||
			afterImg.ErrorCode != "transport_timeout_caption_not_sent" {
			t.Fatalf("delivery after tagged image echo = (%+v, %v), want uncertain bound to gm-img-early-abandon-echo with transport_timeout_caption_not_sent", afterImg, err)
		}

		// 2. Unrelated matching phone text must NOT split the withheld caption or confirm the intent.
		clock.Advance(time.Second)
		msgRepo, err := sqlite.NewMessageRepository(store, clock.Now)
		if err != nil {
			t.Fatalf("NewMessageRepository(): %v", err)
		}
		if _, err := msgRepo.AppendInbox(ctx, sqlite.InboxRecord{
			InboxID: "inbox-early-abandoned-text", AccountID: reactionDispatchAccountID, Generation: 1,
			DedupeKey: "early-abandoned-text", Codec: "test", CodecVersion: 1, Payload: []byte("{}"),
		}); err != nil {
			t.Fatalf("AppendInbox(): %v", err)
		}
		if err := msgRepo.ProjectMessage(ctx, sqlite.MessageProjection{
			InboxID: "inbox-early-abandoned-text",
			Message: sqlite.Message{
				MessageID: "msg-early-abandoned-unrelated-text", ConversationID: convID,
				AccountID: reactionDispatchAccountID, RemoteMessageID: "gm-early-abandoned-unrelated-text",
				Direction: sqlite.MessageDirectionOutgoing, Body: "caption under deadline",
				State: sqlite.MessageStateActive, OccurredAtMS: clock.Now().UnixMilli(),
			},
		}); err != nil {
			t.Fatalf("ProjectMessage(): %v", err)
		}
		if _, err := service.ObserveUncorrelatedEcho(ctx, messaging.UncorrelatedEcho{
			AccountID:            reactionDispatchAccountID,
			RemoteConversationID: "remote-conversation",
			RemoteMessageID:      "gm-early-abandoned-unrelated-text",
			Body:                 "caption under deadline",
			OccurredAt:           clock.Now(),
			SeenAt:               clock.Now(),
		}); err != nil {
			t.Fatalf("ObserveUncorrelatedEcho(): %v", err)
		}

		// 3. Direct ReconcileCaptionEcho and startup repair must also leave it untouched.
		captionOutcome, err := outboxRepo.ReconcileCaptionEcho(ctx, sqlite.ReconcileRequest{
			AccountID:          reactionDispatchAccountID,
			TransportRequestID: row.TransportRequestID,
			ResultRemoteID:     "gm-early-abandoned-tagged-caption",
		})
		if err != nil || captionOutcome != sqlite.ReconcileOutcomeNoop {
			t.Fatalf("ReconcileCaptionEcho() = (%q, %v), want (noop, nil)", captionOutcome, err)
		}
		if _, err := outboxRepo.RepairUncorrelatedEchoDuplicates(ctx); err != nil {
			t.Fatalf("RepairUncorrelatedEchoDuplicates(): %v", err)
		}
		afterRepair, err := service.Get(ctx, sub.OutboxID)
		if err != nil || afterRepair.State != messaging.OutboxUncertain ||
			afterRepair.RemoteMessageID != "gm-img-early-abandon-echo" ||
			afterRepair.ErrorCode != "transport_timeout_caption_not_sent" {
			t.Fatalf("delivery after repair = (%+v, %v), want still uncertain bound to gm-img-early-abandon-echo with transport_timeout_caption_not_sent", afterRepair, err)
		}
		sentMsg, err := msgRepo.GetMessage(ctx, sub.LocalMessageID)
		if err != nil || sentMsg.Body != "caption under deadline" {
			t.Fatalf("sent media local message = (%+v, %v), want unsplit caption body preserved", sentMsg, err)
		}
		if msg, err := msgRepo.GetMessage(ctx, "msg-early-abandoned-unrelated-text"); err != nil || msg.Body != "caption under deadline" {
			t.Fatalf("unrelated phone text = (%+v, %v), want intact", msg, err)
		}
	})
}
