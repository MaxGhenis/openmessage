package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestNewContactNumbersCharacterization(t *testing.T) {
	tests := []struct {
		name   string
		phones []string
		want   []*gmproto.ContactNumber
	}{
		{
			name:   "nil input",
			phones: nil,
			want:   []*gmproto.ContactNumber{},
		},
		{
			name:   "empty input",
			phones: []string{},
			want:   []*gmproto.ContactNumber{},
		},
		{
			name:   "numbers are copied verbatim",
			phones: []string{"+15551234567", " 555 0100 ", ""},
			want: []*gmproto.ContactNumber{
				{MysteriousInt: ContactNumberMysteriousInt, Number: "+15551234567", Number2: "+15551234567"},
				{MysteriousInt: ContactNumberMysteriousInt, Number: " 555 0100 ", Number2: " 555 0100 "},
				{MysteriousInt: ContactNumberMysteriousInt, Number: "", Number2: ""},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewContactNumbers(tt.phones)
			if got == nil {
				t.Fatal("NewContactNumbers returned nil; current protocol shape uses a non-nil slice")
			}
			if len(got) != len(tt.want) {
				t.Fatalf("len(NewContactNumbers()) = %d, want %d", len(got), len(tt.want))
			}
			for i := range tt.want {
				if !proto.Equal(got[i], tt.want[i]) {
					t.Errorf("NewContactNumbers()[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestExtractSIMAndParticipantCharacterization(t *testing.T) {
	participantSIM := &gmproto.SIMPayload{Two: 1, SIMNumber: 1}
	fallbackSIM := &gmproto.SIMPayload{Two: 2, SIMNumber: 2}
	secondParticipantSIM := &gmproto.SIMPayload{Two: 3, SIMNumber: 3}

	tests := []struct {
		name              string
		conversation      *gmproto.Conversation
		wantParticipantID string
		wantSIM           *gmproto.SIMPayload
	}{
		{
			name: "first self participant and its SIM win",
			conversation: &gmproto.Conversation{
				Participants: []*gmproto.Participant{
					{ID: &gmproto.SmallInfo{Number: "+10000000000"}, SimPayload: fallbackSIM},
					{
						ID:         &gmproto.SmallInfo{Number: "+15551234567", ParticipantID: "participant-id-is-not-selected"},
						IsMe:       true,
						SimPayload: participantSIM,
					},
					{
						ID:         &gmproto.SmallInfo{Number: "+19999999999"},
						IsMe:       true,
						SimPayload: secondParticipantSIM,
					},
				},
				SimCard: &gmproto.SIMCard{SIMData: &gmproto.SIMData{SIMPayload: fallbackSIM}},
			},
			wantParticipantID: "+15551234567",
			wantSIM:           participantSIM,
		},
		{
			name: "the phone's default SIM wins over an earlier self participant",
			conversation: &gmproto.Conversation{
				DefaultOutgoingID: "sim-2",
				Participants: []*gmproto.Participant{
					{ID: &gmproto.SmallInfo{Number: "+10000000000", ParticipantID: "peer"}},
					{
						ID:         &gmproto.SmallInfo{Number: "+15551234567", ParticipantID: "sim-1"},
						IsMe:       true,
						SimPayload: participantSIM,
					},
					{
						ID:         &gmproto.SmallInfo{Number: "+15557654321", ParticipantID: "sim-2"},
						IsMe:       true,
						SimPayload: secondParticipantSIM,
					},
				},
				SimCard: &gmproto.SIMCard{SIMData: &gmproto.SIMData{SIMPayload: fallbackSIM}},
			},
			wantParticipantID: "+15557654321",
			wantSIM:           secondParticipantSIM,
		},
		{
			name: "the phone's default SIM wins even without a known number",
			conversation: &gmproto.Conversation{
				DefaultOutgoingID: "sim-2",
				Participants: []*gmproto.Participant{
					{
						ID:         &gmproto.SmallInfo{Number: "+15551234567", ParticipantID: "sim-1"},
						IsMe:       true,
						SimPayload: participantSIM,
					},
					{
						ID:         &gmproto.SmallInfo{ParticipantID: "sim-2"},
						IsMe:       true,
						SimPayload: secondParticipantSIM,
					},
				},
			},
			wantSIM: secondParticipantSIM,
		},
		{
			name: "a default that names no self participant keeps the first one",
			conversation: &gmproto.Conversation{
				DefaultOutgoingID: "peer",
				Participants: []*gmproto.Participant{
					{ID: &gmproto.SmallInfo{Number: "+10000000000", ParticipantID: "peer"}, SimPayload: fallbackSIM},
					{
						ID:         &gmproto.SmallInfo{Number: "+15551234567", ParticipantID: "sim-1"},
						IsMe:       true,
						SimPayload: participantSIM,
					},
					{
						ID:         &gmproto.SmallInfo{Number: "+15557654321", ParticipantID: "sim-2"},
						IsMe:       true,
						SimPayload: secondParticipantSIM,
					},
				},
			},
			wantParticipantID: "+15551234567",
			wantSIM:           participantSIM,
		},
		{
			name: "self participant without SIM uses conversation fallback",
			conversation: &gmproto.Conversation{
				Participants: []*gmproto.Participant{{
					ID:   &gmproto.SmallInfo{Number: "+15557654321"},
					IsMe: true,
				}},
				SimCard: &gmproto.SIMCard{SIMData: &gmproto.SIMData{SIMPayload: fallbackSIM}},
			},
			wantParticipantID: "+15557654321",
			wantSIM:           fallbackSIM,
		},
		{
			name: "conversation fallback works without self participant",
			conversation: &gmproto.Conversation{
				Participants: []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15550001111"}}},
				SimCard:      &gmproto.SIMCard{SIMData: &gmproto.SIMData{SIMPayload: fallbackSIM}},
			},
			wantSIM: fallbackSIM,
		},
		{
			name:         "nil conversation",
			conversation: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			participantID, sim := ExtractSIMAndParticipant(tt.conversation)
			if participantID != tt.wantParticipantID {
				t.Errorf("participantID = %q, want %q", participantID, tt.wantParticipantID)
			}
			// The selected libgm payload must be forwarded, not copied or rebuilt.
			if sim != tt.wantSIM {
				t.Errorf("SIM payload pointer = %p, want %p", sim, tt.wantSIM)
			}
		})
	}
}

func TestSendPayloadWithTmpIDShapeCharacterization(t *testing.T) {
	textSIM := &gmproto.SIMPayload{Two: 1, SIMNumber: 1}
	mediaSIM := &gmproto.SIMPayload{Two: 2, SIMNumber: 2}
	media := &gmproto.MediaContent{
		Format:                 gmproto.MediaFormats_IMAGE_PNG,
		MediaID:                "media-id",
		MediaName:              "photo.png",
		Size:                   12345,
		Dimensions:             &gmproto.Dimensions{Width: 640, Height: 480},
		MediaData:              []byte{0x01, 0x02},
		ThumbnailMediaID:       "thumbnail-id",
		DecryptionKey:          []byte{0x03, 0x04},
		ThumbnailDecryptionKey: []byte{0x05, 0x06},
		MimeType:               "image/png",
	}

	tests := []struct {
		name string
		got  *gmproto.SendMessageRequest
		want *gmproto.SendMessageRequest
	}{
		{
			name: "text with reply",
			got:  BuildSendPayloadWithTmpID("conversation-id", "hello", "reply-id", "+15551234567", textSIM, "transport-request-id"),
			want: &gmproto.SendMessageRequest{
				ConversationID: "conversation-id",
				MessagePayload: &gmproto.MessagePayload{
					TmpID: "transport-request-id",
					MessageInfo: []*gmproto.MessageInfo{{
						Data: &gmproto.MessageInfo_MessageContent{
							MessageContent: &gmproto.MessageContent{Content: "hello"},
						},
					}},
					ConversationID: "conversation-id",
					ParticipantID:  "+15551234567",
					TmpID2:         "transport-request-id",
				},
				SIMPayload: &gmproto.SIMPayload{Two: 1, SIMNumber: 1},
				TmpID:      "transport-request-id",
				Reply:      &gmproto.ReplyPayload{MessageID: "reply-id"},
			},
		},
		{
			name: "media",
			got:  BuildSendMediaPayloadWithTmpID("conversation-id", media, "+15557654321", mediaSIM, "media-request-id"),
			want: &gmproto.SendMessageRequest{
				ConversationID: "conversation-id",
				MessagePayload: &gmproto.MessagePayload{
					TmpID: "media-request-id",
					MessageInfo: []*gmproto.MessageInfo{{
						Data: &gmproto.MessageInfo_MediaContent{
							MediaContent: &gmproto.MediaContent{
								Format:                 gmproto.MediaFormats_IMAGE_PNG,
								MediaID:                "media-id",
								MediaName:              "photo.png",
								Size:                   12345,
								Dimensions:             &gmproto.Dimensions{Width: 640, Height: 480},
								MediaData:              []byte{0x01, 0x02},
								ThumbnailMediaID:       "thumbnail-id",
								DecryptionKey:          []byte{0x03, 0x04},
								ThumbnailDecryptionKey: []byte{0x05, 0x06},
								MimeType:               "image/png",
							},
						},
					}},
					ConversationID: "conversation-id",
					ParticipantID:  "+15557654321",
					TmpID2:         "media-request-id",
				},
				SIMPayload: &gmproto.SIMPayload{Two: 2, SIMNumber: 2},
				TmpID:      "media-request-id",
			},
		},
	}

	// API tests already lock the three TmpID locations. Full proto equality adds
	// the remaining wire-shape defaults and complete media metadata for Wave 1.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !proto.Equal(tt.got, tt.want) {
				t.Fatalf("payload = %v, want %v", tt.got, tt.want)
			}
		})
	}
}

func TestBuildReactionPayloadEmojiMappingCharacterization(t *testing.T) {
	sim := &gmproto.SIMPayload{SIMNumber: 2}
	tests := []struct {
		emoji string
		want  gmproto.EmojiType
	}{
		{"👍", gmproto.EmojiType_LIKE},
		{"😍", gmproto.EmojiType_LOVE},
		{"😂", gmproto.EmojiType_LAUGH},
		{"😮", gmproto.EmojiType_SURPRISED},
		{"😥", gmproto.EmojiType_SAD},
		{"😠", gmproto.EmojiType_ANGRY},
		{"👎", gmproto.EmojiType_DISLIKE},
		{"🤔", gmproto.EmojiType_QUESTIONING},
		{"😢", gmproto.EmojiType_CRYING_FACE},
		{"😡", gmproto.EmojiType_POUTING_FACE},
		{"❤", gmproto.EmojiType_RED_HEART},
		{"❤️", gmproto.EmojiType_RED_HEART},
		{"🫡", gmproto.EmojiType_CUSTOM},
	}

	for _, tt := range tests {
		t.Run(tt.emoji, func(t *testing.T) {
			// The emoji enum is a wire detail guarded ahead of the Wave 1 supervisor refactor.
			got := BuildReactionPayload("message-id", tt.emoji, "SwItCh", sim)
			want := &gmproto.SendReactionRequest{
				MessageID:    "message-id",
				ReactionData: &gmproto.ReactionData{Unicode: tt.emoji, Type: tt.want},
				Action:       gmproto.SendReactionRequest_SWITCH,
				SIMPayload:   &gmproto.SIMPayload{SIMNumber: 2},
			}
			if !proto.Equal(got, want) {
				t.Fatalf("reaction payload = %v, want %v", got, want)
			}
			if got.GetSIMPayload() != sim {
				t.Error("SIM payload must be forwarded without replacement")
			}
		})
	}
}

func TestResolveGoogleSendTmpIDs(t *testing.T) {
	t.Run("empty input yields tmp_om_ local ID and valid UUID wire ID", func(t *testing.T) {
		localID, wireID := ResolveGoogleSendTmpIDs("")
		if localID != "tmp_om_"+wireID {
			t.Fatalf("localID = %q, want tmp_om_%s", localID, wireID)
		}
		if !IsUUID(wireID) {
			t.Fatalf("wireID = %q, want valid canonical UUID", wireID)
		}
	})

	t.Run("non-UUID web tmp_ key keeps localID and upgrades wireID to UUID", func(t *testing.T) {
		localID, wireID := ResolveGoogleSendTmpIDs("tmp_mxameokq_dku9eunh")
		if localID != "tmp_mxameokq_dku9eunh" {
			t.Fatalf("localID = %q, want tmp_mxameokq_dku9eunh", localID)
		}
		if !IsUUID(wireID) || wireID == localID {
			t.Fatalf("wireID = %q, want distinct valid canonical UUID", wireID)
		}
	})

	t.Run("canonical UUID key gets tmp_om_ namespace and fresh UUID on wire", func(t *testing.T) {
		upper := "5CAB629F-CF66-4AD8-835D-E03B1BADDCF9"
		lower := strings.ToLower(upper)
		localUpper, wireUpper := ResolveGoogleSendTmpIDs(upper)
		localLower, wireLower := ResolveGoogleSendTmpIDs(lower)
		if localUpper != "tmp_om_"+wireUpper || localLower != "tmp_om_"+wireLower || localUpper == localLower {
			t.Fatalf("UUID case variants collided or misformatted: upper=%q lower=%q", localUpper, localLower)
		}
		if !IsUUID(wireUpper) || !IsUUID(wireLower) || wireUpper == wireLower {
			t.Fatalf("wire UUIDs must be distinct valid UUIDs: upper=%q lower=%q", wireUpper, wireLower)
		}
	})

	t.Run("non-UUID caller keys and reserved prefixes stay collision-free", func(t *testing.T) {
		cases := []struct {
			in        string
			wantExact string
		}{
			{"client-req-1", ""},
			{"tmp_client-req-1", "tmp_client-req-1"},
			{"tmp_draft_abc", "tmp_draft_abc"},
			{"tmp_om_existing", ""},
			{"tmp_v2_existing", ""},
		}
		seenLocal := map[string]string{}
		for _, tc := range cases {
			localID, wireID := ResolveGoogleSendTmpIDs(tc.in)
			want := tc.wantExact
			if want == "" {
				want = "tmp_om_" + wireID
			}
			if localID != want {
				t.Fatalf("ResolveGoogleSendTmpIDs(%q) localID = %q, want %q", tc.in, localID, want)
			}
			if !IsUUID(wireID) {
				t.Fatalf("wireID = %q, want valid UUID", wireID)
			}
			if prev, dup := seenLocal[localID]; dup {
				t.Fatalf("collision between %q and %q -> %q", prev, tc.in, localID)
			}
			seenLocal[localID] = tc.in
		}
	})

	for _, bad := range []string{"", "tmp_mx_123", "5cab629fcf664ad8835de03b1baddcf9", "urn:uuid:5cab629f-cf66-4ad8-835d-e03b1baddcf9"} {
		if IsUUID(bad) {
			t.Errorf("IsUUID(%q) = true, want false", bad)
		}
	}
}

func TestDispatchGoogleWithTmpAliasLifecycle(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Successful dispatch retains the alias until echo arrives.
	d, resp, err := DispatchGoogleWithTmpAlias(store, zerolog.Nop(), "c1", "tmp_mx_ok", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
		if !IsUUID(wireTmpID) {
			t.Fatalf("wireTmpID = %q, want valid UUID", wireTmpID)
		}
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	})
	if err != nil || resp == nil || resp.GetStatus() != gmproto.SendMessageResponse_SUCCESS {
		t.Fatalf("DispatchGoogleWithTmpAlias success = (%+v, %v, %v)", d, resp, err)
	}
	if deleted, matched, err := store.ResolveAndDeleteTmpPlaceholder(d.WireTmpID, "canon-1"); err != nil || !matched || deleted != 0 {
		t.Fatalf("expected retained alias after SUCCESS: deleted=%d matched=%v err=%v", deleted, matched, err)
	}

	// 2. Ambiguous transport error retains the alias so a delayed echo still correlates.
	dErr, _, err := DispatchGoogleWithTmpAlias(store, zerolog.Nop(), "c1", "tmp_mx_err", func(string) (*gmproto.SendMessageResponse, error) {
		return nil, errors.New("network failure")
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if _, matched, rerr := store.ResolveAndDeleteTmpPlaceholder(dErr.WireTmpID, "canon-2"); rerr != nil || !matched {
		t.Fatalf("alias should be retained on ambiguous transport error: matched=%v err=%v", matched, rerr)
	}

	// 3. Definite pre-dispatch error deletes an un-echoed alias.
	dNotConn, _, err := DispatchGoogleWithTmpAlias(store, zerolog.Nop(), "c1", "tmp_mx_notconn", func(string) (*gmproto.SendMessageResponse, error) {
		return nil, errors.New(ErrNotConnected)
	})
	if err == nil {
		t.Fatal("expected not-connected error")
	}
	if _, matched, rerr := store.ResolveAndDeleteTmpPlaceholder(dNotConn.WireTmpID, "canon-2b"); rerr != nil || matched {
		t.Fatalf("alias should have been deleted on pre-dispatch error: matched=%v err=%v", matched, rerr)
	}

	// 4. Non-SUCCESS status deletes an un-echoed alias.
	dRej, _, err := DispatchGoogleWithTmpAlias(store, zerolog.Nop(), "c1", "tmp_mx_rej", func(string) (*gmproto.SendMessageResponse, error) {
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_FAILURE_2}, nil
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if _, matched, rerr := store.ResolveAndDeleteTmpPlaceholder(dRej.WireTmpID, "canon-3"); rerr != nil || matched {
		t.Fatalf("alias should have been deleted on rejection: matched=%v err=%v", matched, rerr)
	}

	// 5. Already-claimed alias survives even if Google returned an error after echoing.
	dClaimed, _, err := DispatchGoogleWithTmpAlias(store, zerolog.Nop(), "c1", "tmp_mx_claimed", func(wireTmpID string) (*gmproto.SendMessageResponse, error) {
		if _, _, cerr := store.ResolveAndDeleteTmpPlaceholder(wireTmpID, "canon-4"); cerr != nil {
			t.Fatal(cerr)
		}
		return nil, errors.New(ErrNotConnected)
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if echoed, eerr := store.GetEchoedMessageIDForTmp(dClaimed.LocalMessageID); eerr != nil || echoed != "canon-4" {
		t.Fatalf("claimed alias was deleted on error: echoed=%q err=%v", echoed, eerr)
	}

	// 6. Reservation failure aborts before invoking send and wraps ErrGooglePreDispatch.
	closedStore, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	closedStore.Close()
	called := false
	if _, _, err := DispatchGoogleWithTmpAlias(closedStore, zerolog.Nop(), "c1", "tmp_mx_closed", func(string) (*gmproto.SendMessageResponse, error) {
		called = true
		return &gmproto.SendMessageResponse{Status: gmproto.SendMessageResponse_SUCCESS}, nil
	}); err == nil || called {
		t.Fatalf("expected reservation failure without calling send; called=%v err=%v", called, err)
	} else if !IsGooglePreDispatchError(err) {
		t.Fatalf("expected IsGooglePreDispatchError(err)=true, got %v", err)
	}
}
