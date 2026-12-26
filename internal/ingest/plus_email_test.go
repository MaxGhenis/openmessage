package ingest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// A phone number, and two emails that start with it.
const (
	plusNumber   = "+15550000001"
	plusEmailOne = "+15550000001@one.example"
	plusEmailTwo = "+15550000001@two.example"
)

func TestEmailsThatStartWithTheSameNumberKeepTheirOwnChats(t *testing.T) {
	people := map[string]string{"7": plusNumber, "9": plusEmailOne, "11": plusEmailTwo}
	for _, order := range [][]string{
		{"7", "9", "11"}, {"7", "11", "9"}, {"9", "7", "11"},
		{"9", "11", "7"}, {"11", "7", "9"}, {"11", "9", "7"},
	} {
		for _, kinds := range [][]string{{"message", "snapshot"}, {"snapshot", "message"}} {
			t.Run(fmt.Sprintf("%s, %s first", strings.Join(order, " "), kinds[0]), func(t *testing.T) {
				script := &idsScript{}
				harness := i01NewHarness(t, script, nil)
				for _, kind := range kinds {
					for _, chat := range order {
						event := idsConversationEvent(chat, "direct", "Chat "+chat, people[chat])
						if kind == "message" {
							event = idsIncoming(chat, "message-"+chat, people[chat], "from "+chat, idsAnimalsTimeMS)
						}
						script.add(kind+chat, event)
						idsRun(t, harness, kind+chat)
					}
				}

				seen := map[string]string{}
				for chat, person := range people {
					conversation, err := harness.store.GetConversationByRemote(i01AccountID, chat)
					if err != nil {
						t.Fatalf("chat %s lost its thread: %v", chat, err)
					}
					if other, taken := seen[conversation.ConversationID]; taken {
						t.Fatalf("chats %s and %s are one", chat, other)
					}
					seen[conversation.ConversationID] = chat
					if peers := idsPeerNumbers(t, harness, conversation.ConversationID); !slices.Equal(peers, []string{person}) {
						t.Errorf("chat %s is with %v, want %s", chat, peers, person)
					}
					if got := idsMessageCount(t, harness, conversation.ConversationID); got != 1 {
						t.Errorf("chat %s has %d messages, want its own one", chat, got)
					}
					message, err := harness.messages.GetMessageByRemote(context.Background(), i01AccountID, conversation.ConversationID, "message-"+chat)
					if err != nil || message.SenderIdentityID == nil {
						t.Fatalf("message of chat %s = %+v, %v; want it with its sender", chat, message, err)
					}
					sender, err := harness.store.GetIdentity(*message.SenderIdentityID)
					if err != nil || sender.CanonicalValue != person {
						t.Errorf("message of chat %s is from %q, %v; want %s", chat, sender.CanonicalValue, err, person)
					}
				}
			})
		}
	}
}

func TestAGroupWithTwoEmailsThatStartWithTheSameNumberHasBoth(t *testing.T) {
	script := &idsScript{}
	harness := i01NewHarness(t, script, nil)
	script.add("group", idsConversationEvent("12", "group", "Two emails", plusEmailOne, plusEmailTwo))
	idsRun(t, harness, "group")
	group, err := harness.store.GetConversationByRemote(i01AccountID, "12")
	if err != nil {
		t.Fatal(err)
	}
	members := idsPeerNumbers(t, harness, group.ConversationID)
	slices.Sort(members)
	if !slices.Equal(members, []string{plusEmailOne, plusEmailTwo}) {
		t.Fatalf("group members = %v, want both emails", members)
	}
}

// The number is also what an older version stored for either email, so a chat
// stored that way refuses its next message instead of guessing.
func TestCheckSendTargetTellsEmailsThatStartWithTheSameNumberApart(t *testing.T) {
	people := []string{plusNumber, plusEmailOne, plusEmailTwo}
	for _, exact := range []bool{false, true} {
		for _, stored := range people {
			key, err := v2keys.IdentityKey(stAccount, "google", stored)
			if err != nil {
				t.Fatal(err)
			}
			ref := stRef("direct")
			ref.ExactPeers = exact
			ref.Peers = []bridge.IdentityRef{{Kind: key.Kind, Canonical: key.Canonical}}
			for _, phone := range people {
				check := CheckSendTarget(stAccount, bridge.PlatformGoogle, ref, stSnapshot("direct", stMe(stSelf), stPeer(strings.ToUpper(phone))))
				if check.Contradicts != (stored != phone) {
					t.Errorf("exact %t: a message for %s to a thread with %s: %+v", exact, stored, phone, check)
				}
			}
		}
	}
}

// Older versions stored such an email as the number alone. The next message or
// snapshot starts a new chat, and what waited in the old one is refused.
func TestAnEmailStoredAsANumberStartsANewChat(t *testing.T) {
	const remoteID = googleEchoRemoteConversationID
	for name, next := range map[string]bridge.Event{
		"message":  idsIncoming(remoteID, "message-next", plusEmailOne, "hello again", googleEchoNow.UnixMilli()),
		"snapshot": idsConversationEvent(remoteID, "direct", "One", plusEmailOne),
	} {
		t.Run(name, func(t *testing.T) {
			script := &idsScript{}
			script.add("next", next)
			harness := newGoogleEchoHarness(t, script)
			nowMS := googleEchoNow.UnixMilli()
			if err := harness.store.UpsertIdentity(sqlite.Identity{
				IdentityID: "identity-old", AccountID: googleEchoAccountID, Kind: "e164",
				CanonicalValue: plusNumber, RawValue: plusEmailOne, MetadataJSON: `{}`,
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatal(err)
			}
			if err := harness.store.ReplaceConversationParticipants(googleEchoConversationID, []sqlite.ConversationParticipant{
				{IdentityID: "identity-old", Role: sqlite.ParticipantRoleMember, IsActive: true},
			}); err != nil {
				t.Fatal(err)
			}
			waiting, _ := harness.enqueue(t, "waiting", "for the email")

			harness.appendRecord(t, bridge.RawIngressRecord{
				AccountID: googleEchoAccountID, Generation: 1, DedupeKey: "next",
				Codec: GoogleCodec, CodecVersion: GoogleCodecVersion,
				ReceivedAt: googleEchoNow, Payload: []byte("next"),
			})
			i01AssertNoPending(t, harness.messages)
			if snapshot := harness.counters.Snapshot(googleEchoAccountID); snapshot.Quarantined != 0 {
				t.Fatalf("quarantined = %d, want 0", snapshot.Quarantined)
			}

			current, err := harness.store.GetConversationByRemote(googleEchoAccountID, remoteID)
			if err != nil || current.ConversationID == googleEchoConversationID {
				t.Fatalf("the thread is in chat %q, %v; want a new chat", current.ConversationID, err)
			}
			for chat, want := range map[string]string{current.ConversationID: plusEmailOne, googleEchoConversationID: plusNumber} {
				peers, err := harness.store.ListConversationPeerIdentities(googleEchoAccountID, chat)
				if err != nil || len(peers) != 1 || peers[0].CanonicalValue != want {
					t.Errorf("chat %q is with %+v, %v; want %s", chat, peers, err, want)
				}
			}

			if processed, err := harness.service.DispatchDue(context.Background(), 1); err != nil || processed != 1 {
				t.Fatalf("DispatchDue() = %d, %v; want 1, nil", processed, err)
			}
			delivery, err := harness.service.Get(context.Background(), waiting.OutboxID)
			if err != nil || delivery.State != messaging.OutboxRejected || delivery.ErrorCode != "displaced_remote_conversation" {
				t.Errorf("the waiting message = %+v, %v; want it refused", delivery, err)
			}
		})
	}
}
