package ingest

import (
	"context"
	"fmt"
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

func TestGoogleHistorySnapshotZeroPeersDefersProtocolAndDoesNotOvercountSkipped(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "hist-zero-peers.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bind remote "200" to Oliver as Text @ 2000.
	liveConvRec, err := GoogleConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 2000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		}},
	}, time.UnixMilli(2000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, liveConvRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// History message with an embedded RCS snapshot that has zero usable peer
	// addresses plus a contradicting incoming sender (Bob) must neither write
	// RCS onto Oliver's bound thread nor overcount history_skipped via deferred
	// protocol events.
	badHistMsgRec, err := GoogleHistoryMessageRecord(accountID, 1, "200", &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "NoUsablePeer",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 9000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName: "Bad",
			ID:       &gmproto.SmallInfo{Number: "+"},
		}},
	}, &gmproto.Message{
		MessageID:      "hist-contradict-msg",
		ConversationID: "200",
		Timestamp:      9000 * 1000,
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		SenderParticipant: &gmproto.Participant{
			FullName:        "Bob",
			ID:              &gmproto.SmallInfo{Number: "+15555550112"},
			FormattedNumber: "+1 555-555-0112",
		},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "bob on reused 200"},
			},
		}},
	}, time.UnixMilli(9000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, badHistMsgRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	oliver, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(oliver.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("Oliver protocol = (%q, %d), want (Text, 2000) after contradicted history frame", proto, ts)
	}
	if got := counters.Snapshot(accountID).HistorySkipped; got != 1 {
		t.Fatalf("HistorySkipped = %d, want 1 (contradicted message only, no deferred protocol overcount)", got)
	}

	// Empty-stub contradicted history frame must also leave HistorySkipped at 1.
	stubHistRec, err := GoogleHistoryMessageRecord(accountID, 1, "200", nil, &gmproto.Message{
		MessageID:      "hist-contradict-stub",
		ConversationID: "200",
		Timestamp:      9100 * 1000,
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_NORM_PARTICIPANT_UPGRADED},
		SenderParticipant: &gmproto.Participant{
			FullName:        "Bob",
			ID:              &gmproto.SmallInfo{Number: "+15555550112"},
			FormattedNumber: "+1 555-555-0112",
		},
	}, time.UnixMilli(9100))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, stubHistRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	if got := counters.Snapshot(accountID).HistorySkipped; got != 1 {
		t.Fatalf("HistorySkipped after empty stub contradiction = %d, want 1", got)
	}
}

func TestGoogleContentlessUnboundFrameDoesNotLeakToSenderDirectThread(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "unbound-group-stub.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create Alice's 1:1 Text thread under remote "300".
	aliceConvRec, err := GoogleConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "300",
		Name:                 "Alice",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 2000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Alice",
			ID:              &gmproto.SmallInfo{Number: "+15555550113"},
			FormattedNumber: "+1 555-555-0113",
		}},
	}, time.UnixMilli(2000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, aliceConvRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Unbound group (no Conversation row for "group-999") sends a contentless RCS
	// tombstone attributed to Alice. Because gmproto.Message does not identify
	// whether an unbound thread is direct vs group, Alice's 1:1 Text thread must
	// not be relabeled to RCS.
	unboundStubRec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "stub-unbound-group",
			ConversationID: "group-999",
			Timestamp:      9500 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_NORM_PARTICIPANT_UPGRADED},
			SenderParticipant: &gmproto.Participant{
				FullName:        "Alice",
				ID:              &gmproto.SmallInfo{Number: "+15555550113"},
				FormattedNumber: "+1 555-555-0113",
			},
		},
	}, time.UnixMilli(9500))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, unboundStubRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	aliceAfterGroupStub, err := store.GetConversationByRemote(accountID, "300")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(aliceAfterGroupStub.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("unbound group contentless stub leaked protocol onto Alice direct thread: (%q, %d), want (Text, 2000)", proto, ts)
	}

	// Explicit direct protocol-only event on an unbound remote ID still updates
	// Alice's sole-peer direct thread.
	aliceSender := bridge.IdentityRef{Raw: "+15555550113", Name: "Alice"}
	updated, contradicted, err := worker.updateBoundProtocolSafely(accountID, bridge.PlatformGoogle, bridge.ConversationEvent{
		RemoteConversationID:    "direct-unbound-999",
		Kind:                    string(sqlite.ConversationKindDirect),
		UpdateOnlyIfExists:      true,
		KeepParticipantsIfEmpty: true,
		KeepTitleIfEmpty:        true,
		DisplayProtocol:         "RCS",
		DisplayProtocolTS:       9600,
		ProtocolSender:          &aliceSender,
	}, true)
	if err != nil || contradicted || !updated {
		t.Fatalf("explicit direct fallback = (%v, %v, %v), want (true, false, nil)", updated, contradicted, err)
	}
	aliceAfterDirect, err := store.GetConversationByRemote(accountID, "300")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(aliceAfterDirect.MetadataJSON); proto != "RCS" || ts != 9600 {
		t.Fatalf("Alice after explicit direct fallback = (%q, %d), want (RCS, 9600)", proto, ts)
	}
}

func TestGoogleHistorySnapshotBeatsMessageOnTimestampTie(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "hist-tie-snapshot.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bind remote "200" to Oliver as RCS @ 2000 first.
	liveConvRec, err := GoogleConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 2000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		}},
	}, time.UnixMilli(2000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, liveConvRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// History frame carries an updated Text snapshot @ 9200 alongside a
	// timestamp-tied RCS message @ 9200 from Oliver. At equal timestamp 9200,
	// the deferred snapshot must be applied before the message's RCS inference.
	histRec, err := GoogleHistoryMessageRecord(accountID, 1, "200", &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 9200 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		}},
	}, &gmproto.Message{
		MessageID:      "hist-msg-tie",
		ConversationID: "200",
		Timestamp:      9200 * 1000,
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		SenderParticipant: &gmproto.Participant{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "oliver msg at tie"},
			},
		}},
	}, time.UnixMilli(9200))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, histRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	oliver, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(oliver.MetadataJSON); proto != "Text" || ts != 9200 {
		t.Fatalf("Oliver after tied snapshot+msg = (%q, %d), want (Text, 9200)", proto, ts)
	}

	// Still-contradicted empty stub alongside zero-peer snapshot must NOT
	// write onto Oliver's thread even though deferred snapshots run before
	// message protocol events.
	badStubWithZeroPeerSnap, err := GoogleHistoryMessageRecord(accountID, 1, "200", &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "NoUsablePeer",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 9500 * 1000,
		Participants: []*gmproto.Participant{{
			FullName: "Bad",
			ID:       &gmproto.SmallInfo{Number: "+"},
		}},
	}, &gmproto.Message{
		MessageID:      "hist-contradict-stub-with-snap",
		ConversationID: "200",
		Timestamp:      9500 * 1000,
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_MESSAGE_STATUS_TOMBSTONE_RCS_NORM_PARTICIPANT_UPGRADED},
		SenderParticipant: &gmproto.Participant{
			FullName:        "Bob",
			ID:              &gmproto.SmallInfo{Number: "+15555550112"},
			FormattedNumber: "+1 555-555-0112",
		},
	}, time.UnixMilli(9500))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, badStubWithZeroPeerSnap); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	oliverAfterBad, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(oliverAfterBad.MetadataJSON); proto != "Text" || ts != 9200 {
		t.Fatalf("Oliver after contradicted empty-stub+zero-peer snap = (%q, %d), want (Text, 9200)", proto, ts)
	}
}

func TestGoogleWorkerReplayFillsMissingProtocol(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "replay-proto.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build a live RCS message frame and process it once to populate the
	// conversation, message row, and processed inbox row.
	liveRec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{
		Message: &gmproto.Message{
			MessageID:      "msg-replay-1",
			ConversationID: "400",
			Timestamp:      7000 * 1000,
			Type:           4,
			MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
			MessageInfo: []*gmproto.MessageInfo{{
				Data: &gmproto.MessageInfo_MessageContent{
					MessageContent: &gmproto.MessageContent{Content: "hello replay"},
				},
			}},
		},
	}, time.UnixMilli(7000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, liveRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	conv, err := store.GetConversationByRemote(accountID, "400")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an upgraded row whose inbox frame is already marked processed
	// while metadata_json has no display_protocol yet.
	conv.MetadataJSON = "{}"
	if err := store.UpsertConversation(conv); err != nil {
		t.Fatal(err)
	}
	unprocessed, err := messages.Unprocessed(ctx)
	if err != nil || len(unprocessed) != 0 {
		t.Fatalf("Unprocessed = (%+v, %v), want empty before replay", unprocessed, err)
	}

	events, err := NewGoogleDecoder(counters).Decode(ctx, liveRec)
	if err != nil {
		t.Fatal(err)
	}
	records, err := messages.Unprocessed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = records
	// Look up the already-processed inbox record directly by AppendInbox dedupe return.
	replayedInboxID, err := messages.AppendInbox(ctx, sqlite.InboxRecord{
		InboxID:      "unused-new-id",
		AccountID:    liveRec.AccountID,
		Generation:   int64(liveRec.Generation),
		DedupeKey:    liveRec.DedupeKey,
		Codec:        liveRec.Codec,
		CodecVersion: int64(liveRec.CodecVersion),
		Payload:      liveRec.Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := worker.applyEvents(ctx, bridge.PlatformGoogle, false, liveRec, replayedInboxID, events, nil, false)
	if err != nil || !changed {
		t.Fatalf("applyEvents replay = (%v, %v), want (true, nil)", changed, err)
	}

	afterReplay, err := store.GetConversation(conv.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(afterReplay.MetadataJSON); proto != "RCS" || ts != 7000 {
		t.Fatalf("after replay protocol = (%q, %d), want (RCS, 7000)", proto, ts)
	}
}

func TestGoogleAuthoritativeListingsGetOwnInboxRowsInReceiptOrder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "auth-rows.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
	var clockMS int64 = 1_800_000_000_000
	messages, err := sqlite.NewMessageRepository(store, func() time.Time {
		clockMS++
		return time.UnixMilli(clockMS)
	})
	if err != nil {
		t.Fatal(err)
	}
	reactions, err := sqlite.NewReactionRepository(store, func() time.Time { return time.UnixMilli(1_800_000_000_000) })
	if err != nil {
		t.Fatal(err)
	}
	counters := &Counters{}
	worker, err := NewWorker(WorkerConfig{
		Store:         store,
		Messages:      messages,
		Reactions:     reactions,
		Counters:      counters,
		Logger:        zerolog.Nop(),
		QueueCapacity: 1,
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
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	smsConv := &gmproto.Conversation{
		ConversationID:       "auth-200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 5000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		}},
	}
	rcsConv := &gmproto.Conversation{
		ConversationID:       "auth-200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 5000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		}},
	}

	authSMS1, err := GoogleAuthoritativeHistoryConversationRecord(accountID, 1, smsConv, time.UnixMilli(5001))
	if err != nil {
		t.Fatal(err)
	}
	if authSMS1.DedupeKey != "" {
		t.Fatalf("authSMS1.DedupeKey = %q, want empty for dedicated inbox row", authSMS1.DedupeKey)
	}
	if err := sink.AppendHistoryIngress(ctx, authSMS1); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Live RCS@5000 advances thread to RCS.
	liveRCS, err := GoogleConversationRecord(accountID, 1, rcsConv, time.UnixMilli(5002))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, liveRCS); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Fill the 1-slot worker channel so a lossy replay would be dropped, then
	// append an identical authoritative Text@5000 listing: it must get its own
	// durable inbox row and still run on drain.
	authSMS2, err := GoogleAuthoritativeHistoryConversationRecord(accountID, 1, smsConv, time.UnixMilli(5003))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendHistoryIngress(ctx, authSMS2); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	conv, err := store.GetConversationByRemote(accountID, "auth-200")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(conv.MetadataJSON); proto != "Text" || ts != 5000 {
		t.Fatalf("after repeated authoritative listing protocol = (%q, %d), want (Text, 5000)", proto, ts)
	}
	if snap := counters.Snapshot(accountID); snap.HistoryAppended != 2 || snap.HistoryDeduped != 0 {
		t.Fatalf("counters = %+v, want HistoryAppended=2 and HistoryDeduped=0", snap)
	}
}

func TestGoogleHistoryZeroPeerListingDoesNotOverwriteBoundDirectProtocolAtTie(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "zero-peer-tie.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bind direct thread "200" to Oliver as Text@0.
	liveConvRec, err := GoogleConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 0,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		}},
	}, time.UnixMilli(2000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, liveConvRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Reused thread ID "200" after a phone swap arrives as an authoritative
	// listing with no usable peers and RCS@0; it must NOT replace Oliver's Text@0.
	zeroPeerAuthRec, err := GoogleAuthoritativeHistoryConversationRecord(accountID, 2, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "NoUsablePeer",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 0,
		Participants: []*gmproto.Participant{{
			FullName: "Bad",
			ID:       &gmproto.SmallInfo{Number: "+"},
		}},
	}, time.UnixMilli(3000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendHistoryIngress(ctx, zeroPeerAuthRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	oliver, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(oliver.MetadataJSON); proto != "Text" || ts != 0 {
		t.Fatalf("zero-peer authoritative tie overwrote Oliver Text@0: (%q, %d)", proto, ts)
	}
}

func TestGoogleHistoryPeerlessSnapshotUsesBoundSolePeerMessageEvidence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "peerless-msg-tie.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bind direct thread "200" to Oliver as RCS@2000.
	liveConvRec, err := GoogleConversationRecord(accountID, 1, &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 2000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		}},
	}, time.UnixMilli(2000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, liveConvRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Fetched frame carries a peerless Text@5000 snapshot alongside an RCS@5000
	// message from Oliver (the bound sole peer). Because the message proves the
	// frame belongs to Oliver's thread, the snapshot's Text@5000 must apply
	// before the message's RCS@5000 so the thread ends on Text@5000.
	histRec, err := GoogleHistoryMessageRecord(accountID, 1, "200", &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Oliver",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 5000 * 1000,
	}, &gmproto.Message{
		MessageID:      "hist-oliver-rcs-5000",
		ConversationID: "200",
		Timestamp:      5000 * 1000,
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		SenderParticipant: &gmproto.Participant{
			FullName:        "Oliver",
			ID:              &gmproto.SmallInfo{Number: "+15555550101"},
			FormattedNumber: "+1 555-555-0101",
		},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "oliver last rcs"},
			},
		}},
	}, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendHistoryIngress(ctx, histRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	oliver, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(oliver.MetadataJSON); proto != "Text" || ts != 5000 {
		t.Fatalf("Oliver after peerless Text@5000 + sole-peer RCS@5000 msg = (%q, %d), want (Text, 5000)", proto, ts)
	}

	// Peerless RCS@6000 snapshot paired with a contradicting sender's message must
	// still be rejected without changing Oliver's Text@5000.
	contradictRec, err := GoogleHistoryMessageRecord(accountID, 1, "200", &gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Bob",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 6000 * 1000,
	}, &gmproto.Message{
		MessageID:      "hist-bob-rcs-6000",
		ConversationID: "200",
		Timestamp:      6000 * 1000,
		Type:           4,
		MessageStatus:  &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		SenderParticipant: &gmproto.Participant{
			FullName:        "Bob",
			ID:              &gmproto.SmallInfo{Number: "+15555550112"},
			FormattedNumber: "+1 555-555-0112",
		},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{
				MessageContent: &gmproto.MessageContent{Content: "bob swap"},
			},
		}},
	}, time.UnixMilli(6000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendHistoryIngress(ctx, contradictRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	oliverAfter, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(oliverAfter.MetadataJSON); proto != "Text" || ts != 5000 {
		t.Fatalf("Oliver after contradicted peerless snap = (%q, %d), want (Text, 5000)", proto, ts)
	}
}

func TestGoogleContentlessStatusAppliesOnlyToMessageThread(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "contentless-status-thread.sqlite3"))
	if err != nil {
		t.Fatal(err)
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
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed Alice's direct thread bound to remote "200" (Text@2000), Bob's direct
	// thread bound to "300" (Text@2000), and a group thread "group-400" (Text@2000)
	// containing Alice and Bob.
	seedThread := func(conv *gmproto.Conversation) {
		rec, err := GoogleConversationRecord(accountID, 1, conv, time.UnixMilli(2000))
		if err != nil {
			t.Fatal(err)
		}
		if err := sink.AppendIngress(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	alicePart := &gmproto.Participant{
		FullName:        "Alice",
		ID:              &gmproto.SmallInfo{Number: "+15555550101"},
		FormattedNumber: "+1 555-555-0101",
	}
	bobPart := &gmproto.Participant{
		FullName:        "Bob",
		ID:              &gmproto.SmallInfo{Number: "+15555550102"},
		FormattedNumber: "+1 555-555-0102",
	}
	seedThread(&gmproto.Conversation{
		ConversationID:       "200",
		Name:                 "Alice",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 2000 * 1000,
		Participants:         []*gmproto.Participant{alicePart},
	})
	seedThread(&gmproto.Conversation{
		ConversationID:       "300",
		Name:                 "Bob",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 2000 * 1000,
		Participants:         []*gmproto.Participant{bobPart},
	})
	seedThread(&gmproto.Conversation{
		ConversationID:       "group-400",
		Name:                 "Family",
		IsGroupChat:          true,
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 2000 * 1000,
		Participants:         []*gmproto.Participant{alicePart, bobPart},
	})
	worker.drain(ctx)

	aliceConv, err := store.GetConversationByRemote(accountID, "200")
	if err != nil {
		t.Fatal(err)
	}
	bobConv, err := store.GetConversationByRemote(accountID, "300")
	if err != nil {
		t.Fatal(err)
	}
	groupConv, err := store.GetConversationByRemote(accountID, "group-400")
	if err != nil {
		t.Fatal(err)
	}

	// Store an outgoing message for Bob under "300" (Text@2500), and a group
	// message under "group-400" (Text@2500).
	storeMsg := func(msg *gmproto.Message, ts int64) {
		rec, err := GoogleMessageRecord(accountID, 1, &libgm.WrappedMessage{Message: msg}, time.UnixMilli(ts))
		if err != nil {
			t.Fatal(err)
		}
		if err := sink.AppendIngress(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	storeMsg(&gmproto.Message{
		MessageID:         "msg-bob-out-1",
		ConversationID:    "300",
		Timestamp:         2500 * 1000,
		Type:              1,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_COMPLETE},
		SenderParticipant: &gmproto.Participant{IsMe: true},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "to bob"}},
		}},
	}, 2500)
	storeMsg(&gmproto.Message{
		MessageID:         "msg-group-in-1",
		ConversationID:    "group-400",
		Timestamp:         2500 * 1000,
		Type:              1,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_COMPLETE},
		SenderParticipant: bobPart,
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "in group"}},
		}},
	}, 2500)
	worker.drain(ctx)

	// 1. Outgoing contentless status for an unseen message on reused ID "200"
	//    must NOT relabel Alice's thread "200".
	storeMsg(&gmproto.Message{
		MessageID:         "msg-unseen-swap",
		ConversationID:    "200",
		Timestamp:         5000 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
		SenderParticipant: &gmproto.Participant{IsMe: true},
	}, 5000)

	// 2. Outgoing contentless status referencing Bob's message ID when wire
	//    ConversationID is swapped ("200", Alice's thread) must NOT relabel
	//    Bob's thread or Alice's thread (phone-swap message ID reuse guard).
	storeMsg(&gmproto.Message{
		MessageID:         "msg-bob-out-1",
		ConversationID:    "200",
		Timestamp:         5100 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
		SenderParticipant: &gmproto.Participant{IsMe: true},
	}, 5100)

	// 3. Incoming contentless status from Bob on a swapped/unbound ID "200"
	//    for an unseen group message must NOT relabel Bob's 1:1 thread or Alice's "200".
	storeMsg(&gmproto.Message{
		MessageID:         "msg-group-unseen",
		ConversationID:    "200",
		Timestamp:         5200 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_FAILED_TO_DECRYPT},
		SenderParticipant: bobPart,
	}, 5200)

	// 4. Incoming contentless status referencing the group message ID under a
	//    mismatched ConversationID ("200") must NOT relabel any thread.
	storeMsg(&gmproto.Message{
		MessageID:         "msg-group-in-1",
		ConversationID:    "200",
		Timestamp:         5300 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_FAILED_TO_DECRYPT},
		SenderParticipant: bobPart,
	}, 5300)
	worker.drain(ctx)

	aliceAfterMismatch, _ := store.GetConversation(aliceConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(aliceAfterMismatch.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("Alice thread relabeled by mismatched status: (%q, %d), want (Text, 2000)", proto, ts)
	}
	bobAfterMismatch, _ := store.GetConversation(bobConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(bobAfterMismatch.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("Bob thread relabeled by mismatched ConversationID status: (%q, %d), want (Text, 2000)", proto, ts)
	}
	groupAfterMismatch, _ := store.GetConversation(groupConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(groupAfterMismatch.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("Group thread relabeled by mismatched ConversationID status: (%q, %d), want (Text, 2000)", proto, ts)
	}

	// 5. Non-empty messages carrying content (not contentless stubs) update
	//    their owning thread, while matching-(C, M) contentless non-tombstone
	//    statuses stay skipped.
	storeMsg(&gmproto.Message{
		MessageID:         "msg-bob-out-1",
		ConversationID:    "300",
		Timestamp:         5100 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
		SenderParticipant: &gmproto.Participant{IsMe: true},
	}, 5100)
	storeMsg(&gmproto.Message{
		MessageID:         "msg-group-in-1",
		ConversationID:    "group-400",
		Timestamp:         5300 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_FAILED_TO_DECRYPT},
		SenderParticipant: bobPart,
	}, 5300)
	worker.drain(ctx)

	aliceAfter, _ := store.GetConversation(aliceConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(aliceAfter.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("Alice thread relabeled by contentless status: (%q, %d), want (Text, 2000)", proto, ts)
	}
	bobAfterStub, _ := store.GetConversation(bobConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(bobAfterStub.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("Bob thread relabeled by contentless non-tombstone stub: (%q, %d), want (Text, 2000)", proto, ts)
	}
	groupAfterStub, _ := store.GetConversation(groupConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(groupAfterStub.MetadataJSON); proto != "Text" || ts != 2000 {
		t.Fatalf("Group thread relabeled by contentless non-tombstone stub: (%q, %d), want (Text, 2000)", proto, ts)
	}

	// Non-empty messages with content on the owning thread do update protocol.
	storeMsg(&gmproto.Message{
		MessageID:         "msg-bob-out-1",
		ConversationID:    "300",
		Timestamp:         5100 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_OUTGOING_DISPLAYED},
		SenderParticipant: &gmproto.Participant{IsMe: true},
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "to bob"}},
		}},
	}, 5100)
	storeMsg(&gmproto.Message{
		MessageID:         "msg-group-in-1",
		ConversationID:    "group-400",
		Timestamp:         5300 * 1000,
		Type:              4,
		MessageStatus:     &gmproto.MessageStatus{Status: gmproto.MessageStatusType_INCOMING_FAILED_TO_DECRYPT},
		SenderParticipant: bobPart,
		MessageInfo: []*gmproto.MessageInfo{{
			Data: &gmproto.MessageInfo_MessageContent{MessageContent: &gmproto.MessageContent{Content: "in group"}},
		}},
	}, 5300)
	worker.drain(ctx)

	bobAfter, _ := store.GetConversation(bobConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(bobAfter.MetadataJSON); proto != "RCS" || ts != 5100 {
		t.Fatalf("Bob thread protocol = (%q, %d), want (RCS, 5100)", proto, ts)
	}
	groupAfter, _ := store.GetConversation(groupConv.ConversationID)
	if proto, ts := sqlite.ParseConversationDisplayProtocol(groupAfter.MetadataJSON); proto != "RCS" || ts != 5300 {
		t.Fatalf("Group thread protocol = (%q, %d), want (RCS, 5300)", proto, ts)
	}
}

func TestGoogleReplayedLiveConversationLosesEqualTimestampTie(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatal(err)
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

	now := func() time.Time { return time.UnixMilli(1_800_000_000_000) }
	counters := &Counters{}
	messages, err := sqlite.NewMessageRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	reactions, err := sqlite.NewReactionRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Decoders: []DecoderRegistration{
			{Codec: GoogleCodec, Platform: bridge.PlatformGoogle, Decoder: NewGoogleDecoder(counters)},
			{Codec: GoogleHistoryCodec, Platform: bridge.PlatformGoogle, History: true, Decoder: NewGoogleDecoder(counters)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	textConv := &gmproto.Conversation{
		ConversationID:       "conv-replay-tie",
		Name:                 "Peer Tie",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 5000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Peer Tie",
			ID:              &gmproto.SmallInfo{Number: "+15555550133"},
			FormattedNumber: "+1 555-555-0133",
		}},
	}
	rcsConv := &gmproto.Conversation{
		ConversationID:       "conv-replay-tie",
		Name:                 "Peer Tie",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 5000 * 1000,
		Participants:         textConv.Participants,
	}

	textRec, err := GoogleConversationRecord(accountID, 1, textConv, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, textRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Queue a replayed Text@5000 push BEFORE reconcile appends an authoritative
	// RCS@5000 listing. Because worker.Run drains unprocessed durable rows
	// (RCS@5000) before consuming the queued replay item, the replay runs after
	// RCS@5000 and must lose tie authority to the newer competing write.
	beforeReplayDecoded := counters.Snapshot(accountID).DecodedEvents
	if err := sink.AppendIngress(ctx, textRec); err != nil {
		t.Fatal(err)
	}
	rcsRec, err := GoogleAuthoritativeHistoryConversationRecord(accountID, 1, rcsConv, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendHistoryIngress(ctx, rcsRec); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runErr := make(chan error, 1)
	go func() {
		runErr <- worker.Run(runCtx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for counters.Snapshot(accountID).DecodedEvents < beforeReplayDecoded+2 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("timed out waiting for worker to consume RCS listing and replay item")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("worker.Run: %v", err)
	}

	got, err := store.GetConversationByRemote(accountID, "conv-replay-tie")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(got.MetadataJSON); proto != "RCS" || ts != 5000 {
		t.Fatalf("protocol after replayed Text@5000 tie = (%q, %d), want (RCS, 5000)", proto, ts)
	}
}

func TestGoogleReplayedLiveConversationKeepsTieAuthorityWhenLatest(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-replay-switch-back.db"))
	if err != nil {
		t.Fatal(err)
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

	now := func() time.Time { return time.UnixMilli(1_800_000_000_000) }
	counters := &Counters{}
	messages, err := sqlite.NewMessageRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	reactions, err := sqlite.NewReactionRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Decoders: []DecoderRegistration{
			{Codec: GoogleCodec, Platform: bridge.PlatformGoogle, Decoder: NewGoogleDecoder(counters)},
			{Codec: GoogleHistoryCodec, Platform: bridge.PlatformGoogle, History: true, Decoder: NewGoogleDecoder(counters)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	textConv := &gmproto.Conversation{
		ConversationID:       "conv-switch-back",
		Name:                 "Peer Switch",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 5000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Peer Switch",
			ID:              &gmproto.SmallInfo{Number: "+15555550134"},
			FormattedNumber: "+1 555-555-0134",
		}},
	}
	rcsConv := &gmproto.Conversation{
		ConversationID:       "conv-switch-back",
		Name:                 "Peer Switch",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 5000 * 1000,
		Participants:         textConv.Participants,
	}

	runCtx, cancel := context.WithCancel(ctx)
	runErr := make(chan error, 1)
	go func() {
		runErr <- worker.Run(runCtx)
	}()
	defer func() {
		cancel()
		if err := <-runErr; err != nil {
			t.Errorf("worker.Run: %v", err)
		}
	}()
	startDeadline := time.Now().Add(2 * time.Second)
	for !worker.Running() {
		if time.Now().After(startDeadline) {
			t.Fatal("timed out waiting for worker.Run to become active")
		}
		time.Sleep(time.Millisecond)
	}

	textRec, err := GoogleConversationRecord(accountID, 1, textConv, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	rcsRec, err := GoogleConversationRecord(accountID, 1, rcsConv, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}

	// Text@5000 -> RCS@5000 -> Text@5000 (live switch back at equal timestamp).
	for _, rec := range []bridge.RawIngressRecord{textRec, rcsRec, textRec} {
		if err := sink.AppendIngress(ctx, rec); err != nil {
			t.Fatal(err)
		}
		syncCtx, syncCancel := context.WithTimeout(ctx, 2*time.Second)
		err := worker.Sync(syncCtx)
		syncCancel()
		if err != nil {
			t.Fatalf("worker.Sync: %v", err)
		}
	}

	got, err := store.GetConversationByRemote(accountID, "conv-switch-back")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(got.MetadataJSON); proto != "Text" || ts != 5000 {
		t.Fatalf("protocol after Text@5000 -> RCS@5000 -> Text@5000 = (%q, %d), want (Text, 5000)", proto, ts)
	}
}

func TestGoogleLiveConversationSwitchBackSurvivesFullWorkerQueue(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-full-queue-switch-back.db"))
	if err != nil {
		t.Fatal(err)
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

	now := func() time.Time { return time.UnixMilli(1_800_000_000_000) }
	counters := &Counters{}
	messages, err := sqlite.NewMessageRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	reactions, err := sqlite.NewReactionRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Decoders: []DecoderRegistration{
			{Codec: GoogleCodec, Platform: bridge.PlatformGoogle, Decoder: NewGoogleDecoder(counters)},
			{Codec: GoogleHistoryCodec, Platform: bridge.PlatformGoogle, History: true, Decoder: NewGoogleDecoder(counters)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	textConv := &gmproto.Conversation{
		ConversationID:       "conv-full-queue",
		Name:                 "Peer Full Queue",
		Type:                 gmproto.ConversationType_SMS,
		LastMessageTimestamp: 5000 * 1000,
		Participants: []*gmproto.Participant{{
			FullName:        "Peer Full Queue",
			ID:              &gmproto.SmallInfo{Number: "+15555550135"},
			FormattedNumber: "+1 555-555-0135",
		}},
	}
	rcsConv := &gmproto.Conversation{
		ConversationID:       "conv-full-queue",
		Name:                 "Peer Full Queue",
		Type:                 gmproto.ConversationType_RCS,
		LastMessageTimestamp: 5000 * 1000,
		Participants:         textConv.Participants,
	}

	// Process initial Text@5000 before the queue fills.
	textRec, err := GoogleConversationRecord(accountID, 1, textConv, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, textRec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Fill the 64-slot worker queue while Run is not active, then append RCS@5000
	// and Text@5000 so the switch-back's enqueue notification is dropped.
	for i := 0; i < defaultWorkerQueueCapacity; i++ {
		filler := &gmproto.Conversation{
			ConversationID: fmt.Sprintf("conv-filler-%02d", i),
			Name:           "Filler",
			Type:           gmproto.ConversationType_SMS,
		}
		rec, err := GoogleAuthoritativeHistoryConversationRecord(accountID, 1, filler, time.UnixMilli(1000))
		if err != nil {
			t.Fatal(err)
		}
		if err := sink.AppendHistoryIngress(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	rcsRec, err := GoogleConversationRecord(accountID, 1, rcsConv, time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, rcsRec); err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, textRec); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runErr := make(chan error, 1)
	go func() {
		runErr <- worker.Run(runCtx)
	}()
	defer func() {
		cancel()
		if err := <-runErr; err != nil {
			t.Errorf("worker.Run: %v", err)
		}
	}()
	startDeadline := time.Now().Add(2 * time.Second)
	for !worker.Running() {
		if time.Now().After(startDeadline) {
			t.Fatal("timed out waiting for worker.Run to become active")
		}
		time.Sleep(time.Millisecond)
	}

	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	err = worker.Sync(syncCtx)
	syncCancel()
	if err != nil {
		t.Fatalf("worker.Sync: %v", err)
	}

	got, err := store.GetConversationByRemote(accountID, "conv-full-queue")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(got.MetadataJSON); proto != "Text" || ts != 5000 {
		t.Fatalf("protocol after full-queue Text@5000 -> RCS@5000 -> Text@5000 = (%q, %d), want (Text, 5000)", proto, ts)
	}
}

func TestGoogleReplayedTieAuthorityIgnoresRejectedOlderAndNonAuthoritativeRows(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2-replay-rejected-no-veto.db"))
	if err != nil {
		t.Fatal(err)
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

	now := func() time.Time { return time.UnixMilli(1_800_000_000_000) }
	counters := &Counters{}
	messages, err := sqlite.NewMessageRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	reactions, err := sqlite.NewReactionRepository(store, now)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerConfig{
		Store:     store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
		Logger:    zerolog.Nop(),
		Decoders: []DecoderRegistration{
			{Codec: GoogleCodec, Platform: bridge.PlatformGoogle, Decoder: NewGoogleDecoder(counters)},
			{Codec: GoogleHistoryCodec, Platform: bridge.PlatformGoogle, History: true, Decoder: NewGoogleDecoder(counters)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := NewSink(SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
	})
	if err != nil {
		t.Fatal(err)
	}

	participants := []*gmproto.Participant{{
		FullName:        "Peer Veto",
		ID:              &gmproto.SmallInfo{Number: "+15555550136"},
		FormattedNumber: "+1 555-555-0136",
	}}
	makeConv := func(typ gmproto.ConversationType, tsMS int64) *gmproto.Conversation {
		return &gmproto.Conversation{
			ConversationID:       "conv-replay-no-veto",
			Name:                 "Peer Veto",
			Type:                 typ,
			LastMessageTimestamp: tsMS * 1000,
			Participants:         participants,
		}
	}

	// Seed Text@5000 (with an explicit dedupe key to exercise replay), then
	// RCS@5000 (advancing v2 to RCS@5000).
	textReplayRec, err := GoogleConversationRecord(accountID, 1, makeConv(gmproto.ConversationType_SMS, 5000), time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	textReplayRec.DedupeKey = "test-replay-text-5000"
	if err := sink.AppendIngress(ctx, textReplayRec); err != nil {
		t.Fatal(err)
	}
	rcs5000Rec, err := GoogleConversationRecord(accountID, 1, makeConv(gmproto.ConversationType_RCS, 5000), time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, rcs5000Rec); err != nil {
		t.Fatal(err)
	}
	worker.drain(ctx)

	// Queue a genuine replay of Text@5000 AFTER RCS@5000, then let a delayed
	// older snapshot RCS@4000 and a non-authoritative RCS@5000 listing land as
	// new rows so worker.Run drains both rejected rows before the replay.
	beforeDecoded := counters.Snapshot(accountID).DecodedEvents
	if err := sink.AppendIngress(ctx, textReplayRec); err != nil {
		t.Fatal(err)
	}
	delayedOlderRec, err := GoogleConversationRecord(accountID, 1, makeConv(gmproto.ConversationType_RCS, 4000), time.UnixMilli(4000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendIngress(ctx, delayedOlderRec); err != nil {
		t.Fatal(err)
	}
	nonAuthRec, err := GoogleHistoryConversationRecord(accountID, 1, makeConv(gmproto.ConversationType_RCS, 5000), time.UnixMilli(5000))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.AppendHistoryIngress(ctx, nonAuthRec); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runErr := make(chan error, 1)
	go func() {
		runErr <- worker.Run(runCtx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for counters.Snapshot(accountID).DecodedEvents < beforeDecoded+3 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("timed out waiting for worker to consume rejected rows and replay")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("worker.Run: %v", err)
	}

	got, err := store.GetConversationByRemote(accountID, "conv-replay-no-veto")
	if err != nil {
		t.Fatal(err)
	}
	if proto, ts := sqlite.ParseConversationDisplayProtocol(got.MetadataJSON); proto != "Text" || ts != 5000 {
		t.Fatalf("protocol after rejected RCS@4000 + non-auth RCS@5000 + replayed Text@5000 = (%q, %d), want (Text, 5000)", proto, ts)
	}
}
