package ingest

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestGoogleWorkerUpdatesDisplayProtocolOnStubWithoutCreatingEmptyMessage(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const accountID = "google-primary"
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   "google_messages",
		DisplayName: "Google Messages",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: 1000,
		UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	messages, err := sqlite.NewMessageRepository(store, func() time.Time { return time.UnixMilli(1_800_000_000_000) })
	if err != nil {
		t.Fatal(err)
	}
	reactions, err := sqlite.NewReactionRepository(store, func() time.Time { return time.UnixMilli(1_800_000_000_000) })
	if err != nil {
		t.Fatal(err)
	}
	counters := &Counters{}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Decoders: []DecoderRegistration{{
			Codec:    GoogleCodec,
			Platform: bridge.PlatformGoogle,
			Decoder:  NewGoogleDecoder(counters),
		}, {
			Codec:    GoogleHistoryCodec,
			Platform: bridge.PlatformGoogle,
			History:  true,
			Decoder:  NewGoogleDecoder(counters),
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker(): %v", err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatalf("NewSink(): %v", err)
	}

	// 1. Empty RCS tombstone for a nonexistent thread is dropped without creating
	//    a blank conversation or "Empty message".
	absentRec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "stub-absent",
			ConversationID: "999",
			Timestamp:      1000 * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_NORM_PARTICIPANT_UPGRADED},
		},
	}, time.UnixMilli(1000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, absentRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)
	if convs, err := store.ListConversationsByRecency(accountID); err != nil || len(convs) != 0 {
		t.Fatalf("absent stub created conversations = (%+v, %v), want 0", convs, err)
	}

	// 2. Live SMS conversation snapshot sets Text@2000.
	convRec, err := GoogleConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 2000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+12267890525"},
			FormattedNumber: "+1 226-789-0525",
		}},
	}, time.UnixMilli(2000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, convRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	convID := v2keys.DeriveID("conversation", accountID, "200")
	conv, err := store.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(conv.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("initial v2 protocol = (%q, %d), want (Text, 2000)", proto, ts)
	}

	// 3. Live empty MESSAGE_STATUS_TOMBSTONE_* upgrades v2 protocol to RCS@5000
	//    while keeping Title, peers, LastMessageAtMS=0, and 0 messages.
	changedCh := worker.Changes()
	tombstoneRec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "stub-200-rcs",
			ConversationID: "200",
			Timestamp:      5000 * 1000,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_NORM_PARTICIPANT_UPGRADED},
		},
	}, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, tombstoneRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)
	select {
	case <-changedCh:
	default:
		t.Fatal("expected worker.Changes() signal when stub upgraded protocol")
	}

	updatedConv, err := store.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedConv.Title != "Oliver" || updatedConv.LastMessageAtMS != 0 {
		t.Fatalf("stub mutated title or recency: %+v", updatedConv)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(updatedConv.MetadataJSON); proto != "RCS" || ts != 5000 {
		t.Fatalf("upgraded v2 protocol = (%q, %d), want (RCS, 5000)", proto, ts)
	}
	if msgs, err := messages.ListMessagesByConversation(ctx, convID, 0, "", 10); err != nil || len(msgs) != 0 {
		t.Fatalf("tombstone stub wrote v2 messages = (%+v, %v), want 0", msgs, err)
	}
	peers, err := store.ListConversationPeerIdentities(accountID, convID)
	if err != nil || len(peers) != 1 || peers[0].CanonicalValue != "+12267890525" {
		t.Fatalf("tombstone stub damaged peer roster = (%+v, %v)", peers, err)
	}

	// 4. Stale history SMS snapshot (ts=4000 < 5000) does not downgrade RCS@5000,
	//    while newer history SMS snapshot (ts=6000) does update bound row.
	staleHistRec, err := GoogleHistoryConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 4000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+12267890525"},
			FormattedNumber: "+1 226-789-0525",
		}},
	}, time.UnixMilli(4000))
	if err != nil {
		t.Fatal(err)
	}
	staleHistRec.DedupeKey = "hist-stale"
	if err := sink.AppendHistoryIngress(ctx, staleHistRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)
	afterStaleHist, _ := store.GetConversation(convID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(afterStaleHist.MetadataJSON); proto != "RCS" || ts != 5000 {
		t.Fatalf("stale history overwrote protocol: (%q, %d)", proto, ts)
	}

	newerHistRec, err := GoogleHistoryConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 6000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+12267890525"},
			FormattedNumber: "+1 226-789-0525",
		}},
	}, time.UnixMilli(6000))
	if err != nil {
		t.Fatal(err)
	}
	newerHistRec.DedupeKey = "hist-newer"
	if err := sink.AppendHistoryIngress(ctx, newerHistRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)
	afterNewerHist, _ := store.GetConversation(convID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(afterNewerHist.MetadataJSON); proto != "Text" || ts != 6000 {
		t.Fatalf("newer history protocol = (%q, %d), want (Text, 6000)", proto, ts)
	}
	if gotHistConvs := counters.Snapshot(accountID).HistoryConversations; gotHistConvs != 0 {
		t.Fatalf("history_conversations = %d after existing/protocol updates, want 0", gotHistConvs)
	}

	// 5. History RCS tie at equal timestamp (6000) does NOT overwrite Text@6000
	//    because history snapshots are non-authoritative on timestamp ties.
	tieHistRec, err := GoogleHistoryConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 6000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+12267890525"},
			FormattedNumber: "+1 226-789-0525",
		}},
	}, time.UnixMilli(6000))
	if err != nil {
		t.Fatal(err)
	}
	tieHistRec.DedupeKey = "hist-tie"
	if err := sink.AppendHistoryIngress(ctx, tieHistRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)
	afterTieHist, _ := store.GetConversation(convID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(afterTieHist.MetadataJSON); proto != "Text" || ts != 6000 {
		t.Fatalf("non-authoritative history tie overwrote Text@6000: (%q, %d)", proto, ts)
	}

	// 6. Phone swap / contradicted conversation ID "200" in history (Bob's
	//    ConversationB64 + OUTGOING_DISPLAYED protocol event) must NOT relabel
	//    Oliver's thread; it skips both snapshot and protocol event.
	contradictedHistRec, err := GoogleHistoryMessageRecord(accountID, 1, "200", &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Bob",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 7000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Bob",
			ID:              &gmproto.SmallInfo{Number: "+15555550112"},
			FormattedNumber: "+1 555-555-0112",
		}},
	}, &gmproto.Message{
		MessageID:      "hist-bob-1",
		ConversationID: "200",
		Timestamp:      7000 * 1000,
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
		SenderParticipant: &gmproto.Participant{
			IsMe: true,
		},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "bob history msg"},
			},
		}},
	}, time.UnixMilli(7000))
	if err != nil {
		t.Fatal(err)
	}
	contradictedHistRec.DedupeKey = "hist-contradict"
	if err := sink.AppendHistoryIngress(ctx, contradictedHistRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)
	afterContradictHist, _ := store.GetConversation(convID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(afterContradictHist.MetadataJSON); proto != "Text" || ts != 6000 {
		t.Fatalf("contradicted history relabeled old Oliver thread: (%q, %d)", proto, ts)
	}

	// 7. First live message on an unseen thread "300" (Type=4 RCS, no prior
	//    snapshot) mints the thread AND persists DisplayProtocol=RCS.
	unseenRec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "live-unseen-300-1",
			ConversationID: "300",
			Timestamp:      7500 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			SenderParticipant: &gmproto.Participant{
				FullName:        "Alice Unseen",
				ID:              &gmproto.SmallInfo{Number: "+15555550113"},
				FormattedNumber: "+1 555-555-0113",
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "hello first rcs"},
				},
			}},
		},
	}, time.UnixMilli(7500))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, unseenRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)
	unseenConv, err := store.GetConversationByRemote(accountID, "300")
	if err != nil {
		t.Fatalf("GetConversationByRemote(300): %v", err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(unseenConv.MetadataJSON); proto != "RCS" || ts != 7500 {
		t.Fatalf("first live message unseen thread protocol = (%q, %d), want (RCS, 7500)", proto, ts)
	}

	// 8. Live message frame under reused ID "200" from Bob routes to a displaced/
	//    re-minted thread for Bob and updates Bob's thread to RCS@8000 while leaving
	//    Oliver's displaced thread untouched at Text@6000.
	bobLiveRec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "live-bob-200-1",
			ConversationID: "200",
			Timestamp:      8000 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
			SenderParticipant: &gmproto.Participant{
				FullName:        "Bob",
				ID:              &gmproto.SmallInfo{Number: "+15555550112"},
				FormattedNumber: "+1 555-555-0112",
			},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "bob live on reused 200"},
				},
			}},
		},
	}, time.UnixMilli(8000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, bobLiveRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	oliverStillText, err := store.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(oliverStillText.MetadataJSON); proto != "Text" || ts != 6000 {
		t.Fatalf("live phone-swap relabeled old Oliver thread: (%q, %d), want (Text, 6000)", proto, ts)
	}
	bobConv, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatalf("GetConversationByRemote(bob 200): %v", err)
	}
	if bobConv.ConversationID == convID {
		t.Fatal("expected reused ID 200 to route to Bob's separate conversation")
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(bobConv.MetadataJSON); proto != "RCS" || ts != 8000 {
		t.Fatalf("Bob routed thread protocol = (%q, %d), want (RCS, 8000)", proto, ts)
	}

	// 9. Contentless incoming stub under reused ID "200" (now bound to Bob) sent
	//    by Alice ("+15555550113" from thread "300") must NOT relabel Bob's thread;
	//    instead it updates Alice's thread safely via ProtocolSender fallback.
	stubSwapRec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "stub-alice-on-200",
			ConversationID: "200",
			Timestamp:      8500 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_NORM_PARTICIPANT_UPGRADED},
			SenderParticipant: &gmproto.Participant{
				FullName:        "Alice Unseen",
				ID:              &gmproto.SmallInfo{Number: "+15555550113"},
				FormattedNumber: "+1 555-555-0113",
			},
		},
	}, time.UnixMilli(8500))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, stubSwapRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	bobAfterStub, _ := store.GetConversation(bobConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(bobAfterStub.MetadataJSON); proto != "RCS" || ts != 8000 {
		t.Fatalf("contradicting stub mutated Bob thread ts: (%q, %d), want (RCS, 8000)", proto, ts)
	}
	aliceAfterStub, _ := store.GetConversation(unseenConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(aliceAfterStub.MetadataJSON); proto != "RCS" || ts != 8500 {
		t.Fatalf("stub fallback failed to update Alice thread to 8500: (%q, %d)", proto, ts)
	}
}
