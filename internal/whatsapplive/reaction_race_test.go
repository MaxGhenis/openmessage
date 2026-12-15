package whatsapplive

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	watypes "go.mau.fi/whatsmeow/types"
	waevents "go.mau.fi/whatsmeow/types/events"

	"github.com/maxghenis/openmessage/internal/db"
)

const (
	reactionRaceMe           = "15551230000@s.whatsapp.net"
	reactionRaceConversation = "whatsapp:120363019999999999@g.us"
	reactionRaceTarget       = "whatsapp:target-msg"
)

func newReactionRaceBridge(t *testing.T, stored string) *Bridge {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.UpsertMessage(&db.Message{
		MessageID:      reactionRaceTarget,
		ConversationID: reactionRaceConversation,
		SenderName:     "Jamie Rivera",
		SenderNumber:   "+15551234567",
		Body:           "hello",
		TimestampMS:    1700000000000,
		Reactions:      stored,
		SourcePlatform: "whatsapp",
		SourceID:       "target-msg",
	}); err != nil {
		t.Fatalf("seed target message: %v", err)
	}
	me := watypes.NewJID("15551230000", watypes.DefaultUserServer)
	return &Bridge{
		store:     store,
		connected: true,
		client:    &whatsmeow.Client{Store: &wastore.Device{ID: &me}},
	}
}

// receiveReaction delivers phone's reaction to the target message. An empty
// emoji takes the reaction back.
func receiveReaction(bridge *Bridge, phone, emoji string) {
	bridge.handleReactionMessage(&waevents.Message{
		Info: watypes.MessageInfo{
			MessageSource: watypes.MessageSource{
				Chat:    watypes.NewJID("120363019999999999", watypes.GroupServer),
				Sender:  watypes.NewJID(phone, watypes.DefaultUserServer),
				IsGroup: true,
			},
			ID:        watypes.MessageID("reaction-" + phone),
			Timestamp: time.UnixMilli(1700000001000),
		},
		Message: &waE2E.Message{
			ReactionMessage: &waE2E.ReactionMessage{
				Key:  &waCommon.MessageKey{ID: strPtr("target-msg")},
				Text: strPtr(emoji),
			},
		},
	})
}

// storedReactors maps each person to their stored emoji.
func storedReactors(t *testing.T, bridge *Bridge) map[string]string {
	t.Helper()
	msg, err := bridge.store.GetMessageByID(reactionRaceTarget)
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID() = %v, %v", msg, err)
	}
	reactions, err := parseStoredReactions(msg.Reactions)
	if err != nil {
		t.Fatalf("parseStoredReactions(%q): %v", msg.Reactions, err)
	}
	reactors := map[string]string{}
	for _, reaction := range reactions {
		if reaction.Count != len(reaction.Actors) {
			t.Errorf("%s counts %d for %v", reaction.Emoji, reaction.Count, reaction.Actors)
		}
		for _, actor := range reaction.Actors {
			reactors[actor] = reaction.Emoji
		}
	}
	return reactors
}

// Someone else's reaction can arrive while WhatsApp is sending yours.
func TestSendReactionKeepsWhatArrivesWhileItSends(t *testing.T) {
	const bobPhone, bob = "15557654321", "15557654321@s.whatsapp.net"
	tests := []struct {
		name         string
		stored       string
		myAction     string
		bobReacts    string
		wantReactors map[string]string
	}{
		{
			name:         "both react",
			myAction:     "add",
			bobReacts:    "❤️",
			wantReactors: map[string]string{reactionRaceMe: "😂", bob: "❤️"},
		},
		{
			name:         "I take mine back while Bob reacts",
			stored:       `[{"emoji":"😂","count":1,"actors":["` + reactionRaceMe + `"]}]`,
			myAction:     "remove",
			bobReacts:    "❤️",
			wantReactors: map[string]string{bob: "❤️"},
		},
		{
			name:         "I react while Bob takes his back",
			stored:       `[{"emoji":"❤️","count":1,"actors":["` + bob + `"]}]`,
			myAction:     "add",
			wantReactors: map[string]string{reactionRaceMe: "😂"},
		},
	}
	originalSend, originalIsConnected := sendTextMessage, clientIsConnected
	t.Cleanup(func() { sendTextMessage, clientIsConnected = originalSend, originalIsConnected })
	clientIsConnected = func(*whatsmeow.Client) bool { return true }
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bridge := newReactionRaceBridge(t, tt.stored)
			sendTextMessage = func(*whatsmeow.Client, context.Context, watypes.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
				receiveReaction(bridge, bobPhone, tt.bobReacts)
				return whatsmeow.SendResponse{}, nil
			}
			if err := bridge.SendReaction(reactionRaceConversation, reactionRaceTarget, "😂", tt.myAction); err != nil {
				t.Fatalf("SendReaction(): %v", err)
			}
			if got := storedReactors(t, bridge); !reflect.DeepEqual(got, tt.wantReactors) {
				t.Fatalf("stored reactions = %v, want %v", got, tt.wantReactors)
			}
		})
	}
}

func TestReceivedReactionsDoNotOverwriteEachOther(t *testing.T) {
	bridge := newReactionRaceBridge(t, "")
	want := map[string]string{}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 40 {
		phone, emoji := fmt.Sprintf("1555000%04d", i), []string{"😂", "❤️", "👍"}[i%3]
		want[phone+"@s.whatsapp.net"] = emoji
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			receiveReaction(bridge, phone, emoji)
		}()
	}
	close(start)
	wg.Wait()
	if got := storedReactors(t, bridge); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored %d of %d reactions: %v", len(got), len(want), got)
	}
}
