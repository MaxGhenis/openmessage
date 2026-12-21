package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

// TestR5RollbackLegacyPrimarySendsIntoMigratedThreads runs the rollback shape
// end to end: the real `openmessage migrate` builds the v2 store, then the
// daemon runs legacy-primary with v2 send on (OPENMESSAGES_V2_PRIMARY unset,
// OPENMESSAGES_V2_SEND=1), so the legacy mirror carries each send into the
// migrated store. For a reply to a migrated message on each platform it
// checks that the send reaches the scripted transport addressed by the legacy
// thread and quoting the migrated remote ID, that the v2 thread gains only the
// sent message, and that the legacy visibility projector shows the send in
// the legacy thread rather than under the v2 hash.
func TestR5RollbackLegacyPrimarySendsIntoMigratedThreads(t *testing.T) {
	fixture := buildR5LegacyFixture(t)

	// Add a replyable incoming WhatsApp message directly inside r5WhatsAppConversation
	// before migration so the WhatsApp rollback reply quotes a migrated row in-thread.
	seedLegacy, err := db.New(fixture.StorePath)
	if err != nil {
		t.Fatalf("open legacy fixture for WhatsApp reply seed: %v", err)
	}
	if err := seedLegacy.UpsertMessage(&db.Message{
		MessageID:      "whatsapp:wa-r5-reply-target",
		ConversationID: r5WhatsAppConversation,
		SenderName:     "R5 WhatsApp Friend",
		SenderNumber:   "14155550100@s.whatsapp.net",
		Body:           "whatsapp reply target in thread",
		TimestampMS:    time.Date(2026, 7, 17, 12, 0, 5, 500_000_000, time.UTC).UnixMilli(),
		Status:         "delivered",
		SourcePlatform: "whatsapp",
		SourceID:       "wa-r5-reply-src",
	}); err != nil {
		_ = seedLegacy.Close()
		t.Fatalf("seed WhatsApp reply target: %v", err)
	}
	if err := seedLegacy.Close(); err != nil {
		t.Fatalf("close legacy fixture after WhatsApp reply seed: %v", err)
	}

	now := time.Date(2026, 7, 17, 18, 0, 0, 0, time.UTC)
	targetDir := filepath.Join(fixture.DataDir, "v2")
	runR5Migrate(t, fixture.DataDir, targetDir, false, now)

	t.Setenv("OPENMESSAGES_DATA_DIR", fixture.DataDir)
	t.Setenv("OPENMESSAGES_DEMO", "0")
	t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")
	t.Setenv("OPENMESSAGES_V2_PRIMARY", "")
	t.Setenv("OPENMESSAGES_V2_SEND", "1")
	t.Setenv("OPENMESSAGES_V2_INGEST", "")

	stack, err := newV2Stack(v2StackDeps{DataDir: fixture.DataDir, Logger: zerolog.Nop()})
	if err != nil {
		t.Fatalf("open migrated v2 stack: %v", err)
	}
	t.Cleanup(func() { _ = stack.Store.Close() })
	adapters := map[string]*scripted.Adapter{
		r5GoogleAccountID:   scripted.New(r5GoogleAccountID, bridge.PlatformGoogle),
		r5WhatsAppAccountID: scripted.New(r5WhatsAppAccountID, bridge.PlatformWhatsApp),
		r5SignalAccountID:   scripted.New(r5SignalAccountID, bridge.PlatformSignal),
	}
	for _, adapter := range adapters {
		if err := stack.RegisterAdapter(adapter); err != nil {
			t.Fatalf("register scripted %s adapter: %v", adapter.Platform(), err)
		}
	}
	legacy, err := db.New(fixture.StorePath)
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	stopStack := stack.Start(ctx, legacy, nil, false)
	t.Cleanup(func() {
		stopStack()
		cancel()
	})
	deps := v2wire.Deps{Legacy: legacy, V2: stack.Store, Service: stack.Service, Registry: stack.Registry}
	if err := stack.Store.UpsertIdentity(sqlite.Identity{
		IdentityID:     "r5-signal-self-rollback",
		AccountID:      r5SignalAccountID,
		Kind:           "e164",
		CanonicalValue: r5SignalAccountAddress,
		RawValue:       r5SignalAccountAddress,
		DisplayName:    "Me",
		IsSelf:         true,
		MetadataJSON:   "{}",
		CreatedAtMS:    time.Now().UnixMilli(),
		UpdatedAtMS:    time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed Signal self identity: %v", err)
	}
	messages, err := sqlite.NewMessageRepository(stack.Store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	conversationByLegacyID := map[string]r5FixtureConversation{}
	for _, conversation := range fixture.Conversations {
		conversationByLegacyID[conversation.LegacyID] = conversation
	}

	for _, test := range []struct {
		name            string
		accountID       string
		legacyThread    string
		replyTo         string
		wantQuotedID    string
		wantQuotedAuth  string
		result          string
		wantLegacyID    string
		wantLegacyReply string
	}{
		{
			name: "google", accountID: r5GoogleAccountID, legacyThread: r5GoogleConversation,
			replyTo: "google-r5-outgoing", wantQuotedID: "google-r5-outgoing",
			result: "gm-rollback-permanent", wantLegacyReply: "google-r5-outgoing",
		},
		{
			name: "whatsapp", accountID: r5WhatsAppAccountID, legacyThread: r5WhatsAppConversation,
			replyTo: "whatsapp:wa-r5-reply-target", wantQuotedID: "wa-r5-reply-src",
			result: "wa-rollback-sent", wantLegacyID: "whatsapp:wa-rollback-sent",
			wantLegacyReply: "whatsapp:wa-r5-reply-target",
		},
		{
			name: "signal", accountID: r5SignalAccountID, legacyThread: r5SignalConversation,
			replyTo: "signal:1700000001000", wantQuotedID: "1700000001000",
			wantQuotedAuth: r5SignalACI,
			result:         "1752800000000", wantLegacyID: "signal:1752800000000",
			wantLegacyReply: "signal:1700000001000",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			v2ID := conversationByLegacyID[test.legacyThread].V2ID()
			messagesBefore := r5ConversationMessageCount(t, messages, v2ID)
			body := "rollback reply on " + test.name
			adapter := adapters[test.accountID]
			result := bridge.SendResult{RemoteMessageID: test.result, AcceptedAt: time.Now()}
			if test.accountID == r5GoogleAccountID {
				result.EchoExpected = true
			}
			adapter.EnqueueTextResult(result)

			submission, err := v2wire.SubmitText(context.Background(), deps, v2wire.TextInput{
				ConversationID: test.legacyThread,
				Body:           body,
				ReplyToID:      test.replyTo,
				IdempotencyKey: "rollback-" + test.name,
			})
			if err != nil {
				t.Fatalf("SubmitText(%q): %v", test.legacyThread, err)
			}
			waitR5(t, test.name+" send confirmation", func() bool {
				delivery, err := stack.Service.Get(context.Background(), submission.OutboxID)
				return err == nil && delivery.State == messaging.OutboxConfirmed
			})
			requests := adapter.TextRequests()
			if len(requests) != 1 || requests[0].Conversation.RemoteID != test.legacyThread ||
				requests[0].ReplyTo == nil || requests[0].ReplyTo.RemoteID != test.wantQuotedID ||
				requests[0].Body != body {
				t.Fatalf("scripted %s text requests = %+v, want one to %q quoting %q", test.name, requests, test.legacyThread, test.wantQuotedID)
			}
			if test.wantQuotedAuth != "" && requests[0].ReplyTo.AuthorID != test.wantQuotedAuth {
				t.Fatalf("scripted %s reply AuthorID = %q, want %q", test.name, requests[0].ReplyTo.AuthorID, test.wantQuotedAuth)
			}
			queued, err := messages.GetMessage(context.Background(), submission.LocalMessageID)
			if err != nil || queued.ConversationID != v2ID {
				t.Fatalf("queued v2 message = %+v, %v; want it in the migrated thread %q", queued, err, v2ID)
			}
			if got := r5ConversationMessageCount(t, messages, v2ID); got != messagesBefore+1 {
				t.Fatalf("v2 messages in the migrated thread = %d, want %d plus the sent message", got, messagesBefore)
			}

			var projectedRow *db.Message
			waitR5(t, test.name+" legacy projection", func() bool {
				rows, err := legacy.GetMessagesByConversation(test.legacyThread, 50)
				if err != nil {
					return false
				}
				for _, row := range rows {
					if row.Body == body {
						if (test.wantLegacyID == "" || row.MessageID == test.wantLegacyID) &&
							row.ReplyToID == test.wantLegacyReply && row.IsFromMe {
							projectedRow = row
							return true
						}
					}
				}
				return false
			})
			if target, err := legacy.GetMessageByID(projectedRow.ReplyToID); err != nil || target == nil || target.ConversationID != test.legacyThread {
				t.Fatalf("projected %s ReplyToID %q resolved to (%+v, %v), want existing message in %q",
					test.name, projectedRow.ReplyToID, target, err, test.legacyThread)
			}
			if test.accountID == r5WhatsAppAccountID {
				// Subsequent live WhatsApp echo carries "whatsapp:" + stanzaID; it must
				// resolve by source_id and preserve the verified legacy reply link.
				if err := legacy.StoreWhatsAppEchoAndDeliveryEvidence(&db.Message{
					MessageID:      projectedRow.MessageID,
					ConversationID: test.legacyThread,
					Body:           body,
					TimestampMS:    projectedRow.TimestampMS + 100,
					Status:         "delivered",
					IsFromMe:       true,
					ReplyToID:      "whatsapp:" + test.wantQuotedID,
					SourcePlatform: "whatsapp",
					SourceID:       test.result,
				}); err != nil {
					t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidence(): %v", err)
				}
				afterEcho, err := legacy.GetMessageByID(projectedRow.MessageID)
				if err != nil || afterEcho == nil || afterEcho.ReplyToID != test.wantLegacyReply {
					t.Fatalf("after WhatsApp echo ReplyToID = (%+v, %v), want preserved %q", afterEcho, err, test.wantLegacyReply)
				}
			}
			if stray, err := legacy.GetMessagesByConversation(v2ID, 10); err != nil || len(stray) != 0 {
				t.Fatalf("legacy messages under the v2 hash %q = %+v, %v; want none", v2ID, stray, err)
			}
		})
	}

	t.Run("mark read", func(t *testing.T) {
		v2ID := conversationByLegacyID[r5SignalConversation].V2ID()
		device, err := stack.Store.GetLocalInstallationDevice(context.Background(), r5SignalAccountID)
		if err != nil {
			t.Fatalf("GetLocalInstallationDevice(): %v", err)
		}
		migrated, err := stack.Store.GetReadCursor(device.DeviceID, v2ID)
		if err != nil {
			t.Fatalf("migrated cursor: %v", err)
		}
		readAtMS := migrated.LastReadAtMS + 60_000
		for _, atMS := range []int64{migrated.LastReadAtMS - 1, readAtMS} {
			if err := v2wire.MirrorReadCursor(context.Background(), legacy, stack.Store, r5SignalConversation, atMS); err != nil {
				t.Fatalf("MirrorReadCursor(%d): %v", atMS, err)
			}
			cursor, err := stack.Store.GetReadCursor(device.DeviceID, v2ID)
			if want := max(atMS, migrated.LastReadAtMS); err != nil || cursor.LastReadAtMS != want {
				t.Fatalf("cursor on the migrated device and thread after a read at %d = %+v, %v; want read at %d", atMS, cursor, err, want)
			}
		}
		devices, err := stack.Store.ListDevices(r5SignalAccountID)
		if err != nil || len(devices) != 1 {
			t.Fatalf("Signal devices = %+v, %v; want only the migrated one", devices, err)
		}
	})

	t.Run("google unquotable explicit source rejected without duplicate", func(t *testing.T) {
		v2ID := conversationByLegacyID[r5GoogleConversation].V2ID()
		before := r5ConversationMessageCount(t, messages, v2ID)
		_, err := v2wire.SubmitText(context.Background(), deps, v2wire.TextInput{
			ConversationID: r5GoogleConversation,
			Body:           "reply to explicit-source migrated row",
			ReplyToID:      "google-r5-explicit-source",
			IdempotencyKey: "rollback-google-unquotable",
		})
		if !errors.Is(err, v2wire.ErrReplyTargetUnavailable) {
			t.Fatalf("SubmitText(unquotable explicit source) error = %v, want ErrReplyTargetUnavailable", err)
		}
		if after := r5ConversationMessageCount(t, messages, v2ID); after != before {
			t.Fatalf("v2 messages after rejected reply = %d, want unchanged %d", after, before)
		}
	})
}

func r5ConversationMessageCount(t *testing.T, messages *sqlite.MessageRepository, conversationID string) int {
	t.Helper()
	rows, err := messages.ListMessagesByConversation(context.Background(), conversationID, 0, "", 1_000)
	if err != nil {
		t.Fatalf("ListMessagesByConversation(%q): %v", conversationID, err)
	}
	return len(rows)
}
