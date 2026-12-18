package signallive

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

const (
	reactionRaceAccount      = "+15551230000"
	reactionRaceConversation = "signal-group:test-group"
	reactionRaceTarget       = "signal:target-msg"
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
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "hello",
		TimestampMS:    1700000000123,
		Reactions:      stored,
		SourcePlatform: "signal",
		SourceID:       "target-msg",
	}); err != nil {
		t.Fatalf("seed target message: %v", err)
	}
	return &Bridge{
		account:   reactionRaceAccount,
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}
}

// receiveReaction delivers from's reaction to the target message.
func receiveReaction(t *testing.T, bridge *Bridge, from, emoji string, remove bool) {
	t.Helper()
	err := bridge.applyReactionToConversation(reactionRaceConversation, &signalReaction{
		Emoji:               emoji,
		TargetAuthor:        "+15551234567",
		TargetSentTimestamp: 1700000000123,
		IsRemove:            remove,
	}, from, reactionRaceAccount, 0)
	if err != nil {
		t.Errorf("reaction from %s: %v", from, err)
	}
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

// Someone else's reaction can arrive while signal-cli is sending yours.
func TestSendReactionKeepsWhatArrivesWhileItSends(t *testing.T) {
	const bob = "+15557654321"
	tests := []struct {
		name         string
		stored       string
		myAction     string
		bobRemoves   bool
		wantReactors map[string]string
	}{
		{
			name:         "both react",
			myAction:     "add",
			wantReactors: map[string]string{reactionRaceAccount: "😂", bob: "❤️"},
		},
		{
			name:         "I take mine back while Bob reacts",
			stored:       `[{"emoji":"😂","count":1,"actors":["` + reactionRaceAccount + `"]}]`,
			myAction:     "remove",
			wantReactors: map[string]string{bob: "❤️"},
		},
		{
			name:         "I react while Bob takes his back",
			stored:       `[{"emoji":"❤️","count":1,"actors":["` + bob + `"]}]`,
			myAction:     "add",
			bobRemoves:   true,
			wantReactors: map[string]string{reactionRaceAccount: "😂"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bridge := newReactionRaceBridge(t, tt.stored)
			installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
				receiveReaction(t, bridge, bob, "❤️", tt.bobRemoves)
				return json.RawMessage("{}"), nil
			})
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
		from, emoji := fmt.Sprintf("+1555000%04d", i), []string{"😂", "❤️", "👍"}[i%3]
		want[from] = emoji
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			receiveReaction(t, bridge, from, emoji, false)
		}()
	}
	close(start)
	wg.Wait()
	if got := storedReactors(t, bridge); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored %d of %d reactions: %v", len(got), len(want), got)
	}
}
