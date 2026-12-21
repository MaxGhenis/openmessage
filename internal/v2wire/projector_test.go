package v2wire

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestProjectorGoldensAndEchoReconciliation(t *testing.T) {
	tests := []struct {
		name           string
		conversationID string
		platform       string
		accountID      string
		requestID      string
		remoteID       string
		messageID      string
		status         string
		sourcePlatform string
		sourceID       string
		replyRemoteID  string
		replyLegacyID  string
		preinsertEcho  bool
	}{
		{
			name: "google tmp delete swap", conversationID: "google-chat", platform: "sms",
			accountID: googleAccountID, requestID: "google-request", remoteID: "google-request",
			messageID: db.GoogleV2PlaceholderID("google-request"), status: "OUTGOING_SENDING", sourcePlatform: "sms",
			replyRemoteID: "google-reply", replyLegacyID: "google-reply",
			preinsertEcho: true,
		},
		{
			name: "whatsapp same id upsert", conversationID: "whatsapp:chat", platform: "whatsapp",
			accountID: whatsappAccountID, requestID: "wa-request", remoteID: "wa-remote",
			messageID: "whatsapp:wa-remote", status: "sent", sourcePlatform: "whatsapp", sourceID: "wa-remote",
			replyRemoteID: "wa-reply", replyLegacyID: "whatsapp:wa-reply",
			preinsertEcho: true,
		},
		{
			name: "signal exact timestamp id", conversationID: "signal:+15551230000", platform: "signal",
			accountID: signalAccountID, requestID: "signal-request", remoteID: "1700000000123",
			messageID: "signal:1700000000123", status: "sent", sourcePlatform: "signal", sourceID: "1700000000123",
			replyRemoteID: "signal:1600000000123", replyLegacyID: "signal:1600000000123",
			preinsertEcho: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			legacy := openLegacyTestStore(t)
			v2 := openV2TestStore(t)
			seedLegacyConversation(t, legacy, test.conversationID, test.platform, false)
			if _, _, err := MirrorConversation(legacy, v2, test.conversationID); err != nil {
				t.Fatalf("MirrorConversation(): %v", err)
			}
			clock := &projectorTestClock{now: time.UnixMilli(1_900_000_000_000)}
			outbox := newProjectorTestOutbox(t, v2, clock)
			confirmedAtMS := enqueueConfirmedProjectorMessage(
				t, v2, outbox, clock, projectorMessageSeed{
					OutboxID: "outbox-" + test.name, AccountID: test.accountID,
					ConversationID: test.conversationID, Kind: sqlite.OutboxKindText,
					LocalMessageID: "local-" + test.name, RequestID: test.requestID,
					RemoteID: test.remoteID, Body: "projected body", ReplyToRemoteID: test.replyRemoteID,
				},
			)

			want := &db.Message{
				MessageID: test.messageID, ConversationID: test.conversationID,
				Body: "projected body", TimestampMS: confirmedAtMS,
				Status: test.status, IsFromMe: true, ReplyToID: test.replyLegacyID,
				SourcePlatform: test.sourcePlatform, SourceID: test.sourceID,
			}
			if test.preinsertEcho {
				echo := *want
				if test.accountID == googleAccountID {
					echo.MessageID = "google-permanent"
				}
				echo.Status = "echo-arrived-first"
				echo.TimestampMS--
				if test.accountID != googleAccountID {
					// The echo has the row's ID, so its time and status stay. An
					// imported copy doesn't say what the message replied to.
					want.Status, want.TimestampMS = echo.Status, echo.TimestampMS
					echo.ReplyToID = ""
				}
				if err := legacy.UpsertMessage(&echo); err != nil {
					t.Fatalf("UpsertMessage(preinsert echo): %v", err)
				}
			}

			events := &projectorTestEvents{}
			projector := Projector{
				V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
				Logger: zerolog.Nop(), Now: clock.Now,
			}
			cursor := newProjectorCursor(confirmedAtMS - 1)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
				t.Fatalf("projectConfirmedSince(): %v", err)
			}
			got, err := legacy.GetMessageByID(want.MessageID)
			if err != nil {
				t.Fatalf("GetMessageByID(): %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("projected legacy row =\n%+v\nwant =\n%+v", got, want)
			}
			if events.messages != 1 || events.conversations != 1 ||
				len(events.conversationIDs) != 1 || events.conversationIDs[0] != test.conversationID {
				t.Fatalf("published events = %+v, want one messages + one conversations", events)
			}

			if test.accountID == googleAccountID {
				permanent := *want
				permanent.MessageID = "google-permanent"
				permanent.Status = "OUTGOING_COMPLETE"
				permanent.TimestampMS++
				if err := legacy.UpsertMessage(&permanent); err != nil {
					t.Fatalf("UpsertMessage(permanent echo): %v", err)
				}
				if err := legacy.DeleteMessageByID(test.messageID); err != nil {
					t.Fatalf("DeleteMessageByID(tmp): %v", err)
				}
				if tmp, err := legacy.GetMessageByID(test.messageID); err != nil || tmp != nil {
					t.Fatalf("tmp after echo swap = %+v, error %v", tmp, err)
				}
			}
			messages, err := legacy.GetMessagesByConversation(test.conversationID, 10)
			if err != nil {
				t.Fatalf("GetMessagesByConversation(): %v", err)
			}
			if len(messages) != 1 {
				t.Fatalf("messages after echo simulation = %+v, want exactly one", messages)
			}
		})
	}
}

func TestProjectorMediaUsesV2BlobAcrossPlatforms(t *testing.T) {
	tests := []struct {
		name           string
		conversationID string
		platform       string
		accountID      string
		requestID      string
		remoteID       string
		messageID      string
		status         string
		sourcePlatform string
		sourceID       string
		replyRemoteID  string
		replyLegacyID  string
	}{
		{name: "google", conversationID: "google-media", platform: "sms", accountID: googleAccountID, requestID: "google-media-request", remoteID: "google-media-request", messageID: db.GoogleV2PlaceholderID("google-media-request"), status: "OUTGOING_SENDING", sourcePlatform: "sms", replyRemoteID: "google-media-reply", replyLegacyID: "google-media-reply"},
		{name: "whatsapp", conversationID: "whatsapp:media", platform: "whatsapp", accountID: whatsappAccountID, requestID: "wa-media-request", remoteID: "wa-media-remote", messageID: "whatsapp:wa-media-remote", status: "sent", sourcePlatform: "whatsapp", sourceID: "wa-media-remote", replyRemoteID: "wa-media-reply", replyLegacyID: "whatsapp:wa-media-reply"},
		{name: "signal", conversationID: "signal:media", platform: "signal", accountID: signalAccountID, requestID: "signal-media-request", remoteID: "1700000000456", messageID: "signal:1700000000456", status: "sent", sourcePlatform: "signal", sourceID: "1700000000456", replyRemoteID: "signal:1600000000456", replyLegacyID: "signal:1600000000456"},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			legacy := openLegacyTestStore(t)
			v2 := openV2TestStore(t)
			seedLegacyConversation(t, legacy, test.conversationID, test.platform, false)
			if _, _, err := MirrorConversation(legacy, v2, test.conversationID); err != nil {
				t.Fatalf("MirrorConversation(): %v", err)
			}
			clock := &projectorTestClock{now: time.UnixMilli(1_900_000_100_000 + int64(index*100))}
			outbox := newProjectorTestOutbox(t, v2, clock)
			blobHash := strings.Repeat(fmt.Sprintf("%x", index+10), 64)
			blobHash = blobHash[:64]
			confirmedAtMS := enqueueConfirmedProjectorMessage(
				t, v2, outbox, clock, projectorMessageSeed{
					OutboxID: "outbox-media-" + test.name, AccountID: test.accountID,
					ConversationID: test.conversationID, Kind: sqlite.OutboxKindMedia,
					LocalMessageID: "local-media-" + test.name, RequestID: test.requestID,
					RemoteID: test.remoteID, Body: "media caption", ReplyToRemoteID: test.replyRemoteID,
					BlobHash: blobHash, MIME: "image/jpeg", Filename: "photo.jpg",
				},
			)
			events := &projectorTestEvents{}
			projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop()}
			cursor := newProjectorCursor(confirmedAtMS - 1)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
				t.Fatalf("projectConfirmedSince(): %v", err)
			}
			got, err := legacy.GetMessageByID(test.messageID)
			if err != nil {
				t.Fatalf("GetMessageByID(): %v", err)
			}
			want := &db.Message{
				MessageID: test.messageID, ConversationID: test.conversationID,
				Body: "media caption", TimestampMS: confirmedAtMS,
				Status: test.status, IsFromMe: true,
				MediaID: "v2blob:" + blobHash, MimeType: "image/jpeg", ReplyToID: test.replyLegacyID,
				SourcePlatform: test.sourcePlatform, SourceID: test.sourceID,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("projected media row =\n%+v\nwant =\n%+v", got, want)
			}
			if events.messages != 1 || events.conversations != 1 {
				t.Fatalf("published events = %+v, want one each", events)
			}
			if test.accountID == googleAccountID {
				return
			}

			// The photo was read, then OpenMessage restarted.
			want.Status = "read"
			if err := legacy.UpsertMessage(want); err != nil {
				t.Fatal(err)
			}
			cursor = newProjectorCursor(confirmedAtMS - 1)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
				t.Fatal(err)
			}
			if got, err := legacy.GetMessageByID(test.messageID); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("after the restart =\n%+v, %v\nwant =\n%+v", got, err, want)
			}
		})
	}
}

func TestProjectorFiltersQueuedAndConfirmedNonMessageKinds(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-chat", "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, "google-chat"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_200_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "reaction-target", ConversationID: "google-chat", AccountID: googleAccountID,
		RemoteMessageID: "reaction-target-remote", Direction: sqlite.MessageDirectionIncoming,
		Body: "target", State: sqlite.MessageStateActive, OccurredAtMS: clock.Now().UnixMilli(),
	})
	if _, _, err := outbox.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID: "queued-text", AccountID: googleAccountID, ConversationID: "google-chat",
		Kind: sqlite.OutboxKindText, IdempotencyKey: "queued-text", PayloadHash: "queued-text",
		Operation: "send_text", LocalMessageID: "queued-local", TransportRequestID: "queued-request",
		ScheduledFor: clock.Now().Add(time.Hour),
	}, sqlite.Message{
		MessageID: "queued-local", ConversationID: "google-chat", AccountID: googleAccountID,
		RemoteMessageID: "queued-request", Direction: sqlite.MessageDirectionOutgoing,
		Body: "still queued", State: sqlite.MessageStateActive, OccurredAtMS: clock.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("EnqueueOutgoingMessage(queued): %v", err)
	}
	confirmedAtMS := enqueueConfirmedReaction(t, outbox, clock, 0)

	events := &projectorTestEvents{}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop()}
	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(): %v", err)
	}
	messages, err := legacy.GetMessagesByConversation("google-chat", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(messages) != 0 || events.messages != 0 || events.conversations != 0 {
		t.Fatalf("filtered projection wrote messages %+v or events %+v", messages, events)
	}
}

func TestProjectorMalformedRowDoesNotBlockLaterConfirmations(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-chat", "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, "google-chat"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_250_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)

	// Generic Enqueue permits a message-kind row without its optimistic message.
	// This models local corruption that must remain retryable without hiding every
	// healthy confirmation ordered after it.
	if _, _, err := outbox.Enqueue(context.Background(), sqlite.NewOutboxItem{
		OutboxID: "malformed-text", AccountID: googleAccountID,
		ConversationID: "google-chat", Kind: sqlite.OutboxKindText,
		IdempotencyKey: "malformed-text", PayloadHash: "malformed-text",
		Operation: "send_text", TransportRequestID: "malformed-request",
		ScheduledFor: clock.Now(),
	}); err != nil {
		t.Fatalf("Enqueue(malformed): %v", err)
	}
	confirmProjectorOutbox(t, outbox, clock, "malformed-text", "malformed-request", true)
	malformedAtMS := clock.Now().UnixMilli()

	clock.now = clock.now.Add(time.Millisecond)
	confirmedAtMS := enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID: "healthy-text", AccountID: googleAccountID,
			ConversationID: "google-chat", Kind: sqlite.OutboxKindText,
			LocalMessageID: "healthy-local", RequestID: "healthy-request",
			RemoteID: "healthy-request", Body: "must remain visible",
		},
	)
	if confirmedAtMS <= malformedAtMS {
		t.Fatalf("healthy confirmation at %d must follow malformed row at %d", confirmedAtMS, malformedAtMS)
	}

	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(),
	}
	cursor := newProjectorCursor(malformedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err == nil {
		t.Fatal("projectConfirmedSince() succeeded despite malformed row")
	}
	got, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID("healthy-request"))
	if err != nil || got == nil || got.Body != "must remain visible" {
		t.Fatalf("healthy later projection = %+v, %v", got, err)
	}
	if events.messages != 1 || events.conversations != 1 {
		t.Fatalf("events after first scan = %+v, want one healthy projection", events)
	}

	// The malformed row remains retryable, while the already-projected later row
	// is remembered and must not republish on every five-second fallback scan.
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err == nil {
		t.Fatal("second projectConfirmedSince() succeeded despite malformed row")
	}
	if events.messages != 1 || events.conversations != 1 {
		t.Fatalf("events after retry = %+v, healthy row was republished", events)
	}
}

func TestProjectorWatermarkRetainsSameMillisecondTiesAcrossFullBatches(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-chat", "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, "google-chat"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_300_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "reaction-target", ConversationID: "google-chat", AccountID: googleAccountID,
		RemoteMessageID: "reaction-target-remote", Direction: sqlite.MessageDirectionIncoming,
		Body: "target", State: sqlite.MessageStateActive, OccurredAtMS: clock.Now().UnixMilli(),
	})
	const total = projectorInitialBatchLimit + 1
	var confirmedAtMS int64
	for index := 0; index < total; index++ {
		confirmedAtMS = enqueueConfirmedReaction(t, outbox, clock, index)
	}

	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop()}
	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(): %v", err)
	}
	if cursor.updatedAtMS != confirmedAtMS || cursor.processedCountAt(confirmedAtMS) != total {
		t.Fatalf("cursor = %+v, want %d IDs at %d", cursor, total, confirmedAtMS)
	}

	// A row confirmed later in wall-clock order can still share the same stored
	// millisecond. Requerying the inclusive tie and remembering IDs must pick it
	// up instead of losing it behind a strict `updated_at_ms > watermark` read.
	enqueueConfirmedReaction(t, outbox, clock, total)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(second tie): %v", err)
	}
	if got := cursor.processedCountAt(confirmedAtMS); got != total+1 {
		t.Fatalf("cursor retained %d same-ms IDs, want %d", got, total+1)
	}
}

func TestProjectorRunValidatesDependenciesAndAllowsNilEvents(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	outbox := newProjectorTestOutbox(t, v2, &projectorTestClock{now: time.UnixMilli(1_900_000_400_000)})
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{}}
	service := newSubmitTestService(t, v2, registry, nil)

	for _, test := range []struct {
		name      string
		projector Projector
	}{
		{name: "nil v2 store", projector: Projector{Outbox: outbox, Legacy: legacy, Service: service}},
		{name: "nil outbox", projector: Projector{V2Store: v2, Legacy: legacy, Service: service}},
		{name: "nil legacy store", projector: Projector{V2Store: v2, Outbox: outbox, Service: service}},
		{name: "nil service", projector: Projector{V2Store: v2, Outbox: outbox, Legacy: legacy}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.projector.Run(context.Background()); err == nil {
				t.Fatal("Run() succeeded with missing dependency")
			}
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Service: service,
		Events: nil, Logger: zerolog.Nop(),
	}
	if err := projector.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(canceled, nil events) error = %v, want context.Canceled", err)
	}
}

type projectorMessageSeed struct {
	OutboxID        string
	AccountID       string
	ConversationID  string
	Kind            sqlite.OutboxKind
	LocalMessageID  string
	RequestID       string
	RemoteID        string
	Body            string
	ReplyToRemoteID string
	BlobHash        string
	MIME            string
	Filename        string
	ExpectedTarget  *sqlite.ExpectedTarget
}

func mustExpectedTargetForConversation(t *testing.T, v2 *sqlite.Store, convID string) *sqlite.ExpectedTarget {
	t.Helper()
	conv, err := v2.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation(%q): %v", convID, err)
	}
	expected, _, err := v2GoogleExpectedTarget(v2, conv)
	if err != nil || expected == nil {
		t.Fatalf("v2GoogleExpectedTarget(%q) = (%+v, %v), want non-nil expected target", convID, expected, err)
	}
	return expected
}

func enqueueConfirmedProjectorMessage(
	t *testing.T,
	store *sqlite.Store,
	outbox *sqlite.OutboxRepository,
	clock *projectorTestClock,
	seed projectorMessageSeed,
) int64 {
	t.Helper()
	var reply *string
	if seed.ReplyToRemoteID != "" {
		value := seed.ReplyToRemoteID
		reply = &value
	}
	item := sqlite.NewOutboxItem{
		OutboxID: seed.OutboxID, AccountID: seed.AccountID, ConversationID: seed.ConversationID,
		Kind: seed.Kind, IdempotencyKey: seed.OutboxID, PayloadHash: "hash-" + seed.OutboxID,
		Operation: "send_text", LocalMessageID: seed.LocalMessageID,
		TransportRequestID: seed.RequestID, ScheduledFor: clock.Now(),
		ExpectedTarget: seed.ExpectedTarget,
	}
	message := sqlite.Message{
		MessageID: seed.LocalMessageID, ConversationID: seed.ConversationID, AccountID: seed.AccountID,
		RemoteMessageID: seed.RequestID, Direction: sqlite.MessageDirectionOutgoing,
		Body: seed.Body, ReplyToRemoteID: reply, State: sqlite.MessageStateActive,
		OccurredAtMS: clock.Now().UnixMilli(),
	}
	var err error
	if seed.Kind == sqlite.OutboxKindMedia {
		item.Operation = "send_media"
		_, _, err = outbox.EnqueueOutgoingMediaMessage(context.Background(), item, message, sqlite.OutboxAttachment{
			BlobHash: seed.BlobHash, MIME: seed.MIME, Filename: seed.Filename, SizeBytes: 123,
		})
	} else {
		_, _, err = outbox.EnqueueOutgoingMessage(context.Background(), item, message)
	}
	if err != nil {
		t.Fatalf("enqueue confirmed projector message: %v", err)
	}
	confirmProjectorOutbox(t, outbox, clock, seed.OutboxID, seed.RemoteID, true)
	return clock.Now().UnixMilli()
}

func enqueueConfirmedReaction(
	t *testing.T,
	outbox *sqlite.OutboxRepository,
	clock *projectorTestClock,
	index int,
) int64 {
	t.Helper()
	id := fmt.Sprintf("reaction-%04d", index)
	if _, _, err := outbox.EnqueueReaction(context.Background(), sqlite.NewOutboxItem{
		OutboxID: id, AccountID: googleAccountID, ConversationID: "google-chat",
		Kind: sqlite.OutboxKindReaction, IdempotencyKey: id, PayloadHash: "hash-" + id,
		Operation: "reaction", TransportRequestID: "request-" + id, ScheduledFor: clock.Now(),
	}, sqlite.OutboxReaction{TargetMessageID: "reaction-target", Emoji: "👍", Action: "add"}); err != nil {
		t.Fatalf("EnqueueReaction(%d): %v", index, err)
	}
	confirmProjectorOutbox(t, outbox, clock, id, "", false)
	return clock.Now().UnixMilli()
}

func confirmProjectorOutbox(
	t *testing.T,
	outbox *sqlite.OutboxRepository,
	clock *projectorTestClock,
	outboxID string,
	remoteID string,
	withResult bool,
) {
	t.Helper()
	leases, err := outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "projector-test", Now: clock.Now(), Duration: time.Minute, Limit: 1,
	})
	if err != nil || len(leases) != 1 || leases[0].OutboxID != outboxID || leases[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(%q) = %+v, %v", outboxID, leases, err)
	}
	leaseToken := *leases[0].LeaseToken
	if err := outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID: outboxID, LeaseToken: leaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(%q): %v", outboxID, err)
	}
	if withResult {
		if err := outbox.Confirm(context.Background(), sqlite.Confirmation{
			OutboxID: outboxID, LeaseToken: leaseToken, ResultRemoteID: remoteID,
		}); err != nil {
			t.Fatalf("Confirm(%q): %v", outboxID, err)
		}
	} else if err := outbox.ConfirmWithoutResult(context.Background(), outboxID, leaseToken); err != nil {
		t.Fatalf("ConfirmWithoutResult(%q): %v", outboxID, err)
	}
}

func newProjectorTestOutbox(
	t *testing.T,
	store *sqlite.Store,
	clock *projectorTestClock,
) *sqlite.OutboxRepository {
	t.Helper()
	repository, err := sqlite.NewOutboxRepository(store, clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	return repository
}

type projectorTestClock struct{ now time.Time }

func (c *projectorTestClock) Now() time.Time { return c.now }

func (c *projectorTestClock) NewTimer(delay time.Duration) messaging.Timer {
	return messaging.SystemClock{}.NewTimer(delay)
}

type projectorTestEvents struct {
	messages        int
	conversations   int
	conversationIDs []string
}

func (e *projectorTestEvents) PublishMessages(conversationID string) {
	e.messages++
	e.conversationIDs = append(e.conversationIDs, conversationID)
}

func (e *projectorTestEvents) PublishConversations() { e.conversations++ }

var _ messaging.Clock = messaging.SystemClock{}

func TestProjectorStartupReplayPreservesEchoedGoogleAlias(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-replay", "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, "google-replay"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_200_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	confirmedAtMS := enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID: "outbox-replay", AccountID: googleAccountID,
			ConversationID: "google-replay", Kind: sqlite.OutboxKindText,
			LocalMessageID: "local-replay", RequestID: "google-req-replay",
			RemoteID: "google-req-replay", Body: "replay text",
		},
	)

	events := &projectorTestEvents{}
	p1 := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop(), Now: clock.Now}
	cursor1 := newProjectorCursor(confirmedAtMS - 1)
	if err := p1.projectConfirmedSince(context.Background(), &cursor1); err != nil {
		t.Fatalf("initial projectConfirmedSince(): %v", err)
	}

	// Simulate canonical Google echo reconciling the projected placeholder.
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "canon-replay-1", ConversationID: "google-replay", Body: "replay text",
		TimestampMS: confirmedAtMS + 200, Status: "OUTGOING_COMPLETE", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if deleted, matched, err := legacy.ResolveAndDeleteTmpPlaceholder("google-req-replay", "canon-replay-1"); err != nil || !matched || deleted != 1 {
		t.Fatalf("ResolveAndDeleteTmpPlaceholder = (%d, %v, %v), want (1, true, nil)", deleted, matched, err)
	}

	// Startup 24h replay on restart must NOT wipe echoed_message_id or re-insert google-req-replay.
	p2 := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: &projectorTestEvents{}, Logger: zerolog.Nop(), Now: clock.Now}
	cursor2 := newProjectorCursor(confirmedAtMS - int64((24 * time.Hour).Milliseconds()))
	if err := p2.projectConfirmedSince(context.Background(), &cursor2); err != nil {
		t.Fatalf("replay projectConfirmedSince(): %v", err)
	}
	msgs, err := legacy.GetMessagesByConversation("google-replay", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].MessageID != "canon-replay-1" {
		t.Fatalf("messages after 24h replay = %+v, want only canon-replay-1", msgs)
	}
}

// The projector stores the last day's sends again after every restart. That
// must not undo a receipt, an import, an edit or a newer message in the chat.
func TestProjectorStartupReplayKeepsWhatHappenedSince(t *testing.T) {
	const confirmedAtMS = int64(1_900_000_300_000)
	for _, test := range []struct {
		name, conversationID, platform, accountID, remoteID, messageID string
		since                                                          func(*db.Message)
	}{
		{"a WhatsApp message was read", "whatsapp:chat", "whatsapp", whatsappAccountID, "wa-remote", "whatsapp:wa-remote",
			func(m *db.Message) { m.Status = "read" }},
		{"Signal Desktop gave its send time and sender", "signal:+15551230000", "signal", signalAccountID, "1899999990000", "signal:1899999990000",
			func(m *db.Message) { m.TimestampMS, m.SenderNumber = 1_899_999_990_000, "+15550001111" }},
		{"it was edited", "signal:+15551230000", "signal", signalAccountID, "1899999990000", "signal:1899999990000",
			func(m *db.Message) { m.Body, m.Edited = "edited text", true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			legacy := openLegacyTestStore(t)
			v2 := openV2TestStore(t)
			seedLegacyConversation(t, legacy, test.conversationID, test.platform, false)
			if _, _, err := MirrorConversation(legacy, v2, test.conversationID); err != nil {
				t.Fatal(err)
			}
			clock := &projectorTestClock{now: time.UnixMilli(confirmedAtMS)}
			outbox := newProjectorTestOutbox(t, v2, clock)
			enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
				OutboxID: "outbox-send", AccountID: test.accountID, ConversationID: test.conversationID,
				Kind: sqlite.OutboxKindText, LocalMessageID: "local-send", RequestID: "request-send",
				RemoteID: test.remoteID, Body: "sent text",
			})
			project := func() (*db.Message, int64) {
				t.Helper()
				projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop(), Now: clock.Now}
				cursor := newProjectorCursor(clock.Now().Add(-projectorReplayWindow).UnixMilli())
				if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
					t.Fatal(err)
				}
				message, err := legacy.GetMessageByID(test.messageID)
				if err != nil || message == nil {
					t.Fatalf("GetMessageByID(%q) = %+v, %v", test.messageID, message, err)
				}
				conversation, err := legacy.GetConversation(test.conversationID)
				if err != nil {
					t.Fatal(err)
				}
				return message, conversation.LastMessageTS
			}

			sent, recency := project()
			if sent.Status != "sent" || sent.TimestampMS != confirmedAtMS || recency != confirmedAtMS {
				t.Fatalf("first projection = %+v, chat at %d, want sent at %d", sent, recency, confirmedAtMS)
			}
			test.since(sent)
			if err := legacy.UpsertMessage(sent); err != nil {
				t.Fatal(err)
			}
			if err := legacy.UpsertMessage(&db.Message{
				MessageID: "reply", ConversationID: test.conversationID, Body: "their reply",
				TimestampMS: confirmedAtMS + 60_000, SourcePlatform: test.platform,
			}); err != nil {
				t.Fatal(err)
			}
			if err := legacy.BumpConversationTimestamp(test.conversationID, confirmedAtMS+60_000); err != nil {
				t.Fatal(err)
			}

			clock.now = clock.now.Add(time.Hour)
			after, recency := project()
			if !reflect.DeepEqual(after, sent) {
				t.Errorf("after the restart =\n%+v\nwant\n%+v", after, sent)
			}
			if recency != confirmedAtMS+60_000 {
				t.Errorf("chat at %d after the restart, want their reply's %d", recency, confirmedAtMS+60_000)
			}
		})
	}
}

// If OpenMessage stops before it stores a confirmed send, the send is stored at
// the next start, when the chat may have newer messages.
func TestProjectorLateFirstProjectionKeepsTheChatsPlace(t *testing.T) {
	const confirmedAtMS, replyAtMS = int64(1_900_000_300_000), int64(1_900_000_360_000)
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "whatsapp:chat", "whatsapp", false)
	if _, _, err := MirrorConversation(legacy, v2, "whatsapp:chat"); err != nil {
		t.Fatal(err)
	}
	clock := &projectorTestClock{now: time.UnixMilli(confirmedAtMS)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-send", AccountID: whatsappAccountID, ConversationID: "whatsapp:chat",
		Kind: sqlite.OutboxKindText, LocalMessageID: "local-send", RequestID: "request-send",
		RemoteID: "wa-remote", Body: "sent text",
	})
	if err := legacy.BumpConversationTimestamp("whatsapp:chat", replyAtMS); err != nil {
		t.Fatal(err)
	}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop(), Now: clock.Now}
	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatal(err)
	}
	if sent, err := legacy.GetMessageByID("whatsapp:wa-remote"); err != nil || sent == nil || sent.Status != "sent" || sent.TimestampMS != confirmedAtMS {
		t.Fatalf("projected = %+v, %v", sent, err)
	}
	if conversation, err := legacy.GetConversation("whatsapp:chat"); err != nil || conversation.LastMessageTS != replyAtMS {
		t.Errorf("chat = %+v, %v, want it at %d", conversation, err, replyAtMS)
	}
}

func TestProjectorGooglePreUpgradeBareRowCleanupAndProvisionalReassign(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-upgrade", "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, "google-upgrade"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_500_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)

	const bareReqID = "req-pre-upgrade-1"
	const remoteID = "canon-v2-1"

	// Simulate pre-upgrade bare placeholder plus another send whose tmp_other was provisionally displaced by remoteID.
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: bareReqID, ConversationID: "google-upgrade", Body: "upgrade text",
		TimestampMS: clock.Now().UnixMilli(), Status: "OUTGOING_SENDING", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.RegisterOutgoingTmpAlias("other-wire", "tmp_other_pending"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "tmp_other_pending", ConversationID: "google-upgrade", Body: "upgrade text",
		TimestampMS: clock.Now().UnixMilli() + 10, Status: "OUTGOING_SENDING", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	// Untagged echo remoteID provisionally consumes tmp_other_pending.
	if _, err := legacy.StoreGoogleMessageAndReconcile(&db.Message{
		MessageID: remoteID, ConversationID: "google-upgrade", Body: "upgrade text",
		TimestampMS: clock.Now().UnixMilli() + 50, Status: "OUTGOING_COMPLETE", IsFromMe: true, SourcePlatform: "sms",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	if m, _ := legacy.GetMessageByID("tmp_other_pending"); m != nil {
		t.Fatalf("tmp_other_pending should have been provisionally consumed, got %+v", m)
	}

	// Confirmed V2 outbox item arrives with authoritative ResultRemoteID = remoteID.
	confirmedAtMS := enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID: "outbox-upgrade", AccountID: googleAccountID,
			ConversationID: "google-upgrade", Kind: sqlite.OutboxKindText,
			LocalMessageID: "local-upgrade", RequestID: bareReqID,
			RemoteID: remoteID, Body: "upgrade text",
		},
	)
	events := &projectorTestEvents{}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop(), Now: clock.Now}
	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(): %v", err)
	}

	if staleBare, _ := legacy.GetMessageByID(bareReqID); staleBare != nil {
		t.Fatalf("pre-upgrade bare placeholder %s was not removed: %+v", bareReqID, staleBare)
	}
	if stalePrefixed, _ := legacy.GetMessageByID(db.GoogleV2PlaceholderID(bareReqID)); stalePrefixed != nil {
		t.Fatalf("prefixed placeholder %s should not remain: %+v", db.GoogleV2PlaceholderID(bareReqID), stalePrefixed)
	}
	if restoredOther, err := legacy.GetMessageByID("tmp_other_pending"); err != nil || restoredOther == nil {
		t.Fatalf("provisional placeholder tmp_other_pending was not restored on ResultRemoteID claim (m=%+v err=%v)", restoredOther, err)
	}
	if events.messages != 1 || events.conversations != 1 {
		t.Fatalf("published events = %+v, want one messages + one conversations notification", events)
	}
}

func TestProjectorRound2BareUpgradeAndEarlyExpectedRemote(t *testing.T) {
	now := time.UnixMilli(1_950_000_000_000)
	clock := &projectorTestClock{now: now}
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	outbox := newProjectorTestOutbox(t, v2, clock)

	const (
		convPrimary = "conv-r2-v2"
		convForeign = "conv-r2-foreign"
	)
	seedLegacyConversation(t, legacy, convPrimary, "sms", false)
	seedLegacyConversation(t, legacy, convForeign, "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, convPrimary); err != nil {
		t.Fatal(err)
	}

	// 1. Old confirmed V2 bare projection (>24h old) whose ResultRemoteID is already in legacy DB:
	// RepairLegacyBareProjections must delete bareReqOld and claim ResultRemoteID exact.
	oldTime := now.Add(-72 * time.Hour)
	oldClock := &projectorTestClock{now: oldTime}
	oldOutbox := newProjectorTestOutbox(t, v2, oldClock)
	const bareReqOld = "req-v2-old-bare-1"
	enqueueConfirmedProjectorMessage(t, v2, oldOutbox, oldClock, projectorMessageSeed{
		OutboxID: "outbox-old-1", AccountID: googleAccountID, ConversationID: convPrimary,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-old-1", RequestID: bareReqOld,
		RemoteID: "canon-old-v2-1", Body: "old v2",
	})

	// Legacy store has pre-upgrade bare placeholder AND the canonical echo,
	// plus another message at a newer timestamp whose recency must not rewind.
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: bareReqOld, ConversationID: convPrimary, Body: "old v2", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: oldTime.UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "canon-old-v2-1", ConversationID: convPrimary, Body: "old v2", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: oldTime.UnixMilli() + 500, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "canon-newer-msg", ConversationID: convPrimary, Body: "newer", IsFromMe: false, Status: "delivered", TimestampMS: now.UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.BumpConversationTimestamp(convPrimary, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// 2. Old confirmed V2 bare projection (>24h old) whose ResultRemoteID has NOT arrived yet:
	// RepairLegacyBareProjections must upgrade bare -> tmp_v2_..., persist expected_remote_id,
	// and reconcile deterministically when ResultRemoteID arrives later UNTAGGED (TmpID == "").
	const bareReqDelayed = "req-v2-old-bare-delayed"
	oldClock.now = oldTime.Add(10 * time.Second)
	enqueueConfirmedProjectorMessage(t, v2, oldOutbox, oldClock, projectorMessageSeed{
		OutboxID: "outbox-delayed", AccountID: googleAccountID, ConversationID: convPrimary,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-delayed", RequestID: bareReqDelayed,
		RemoteID: "canon-delayed-remote", Body: "delayed untagged",
	})
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: bareReqDelayed, ConversationID: convPrimary, Body: "delayed untagged", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: oldTime.UnixMilli() + 10_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Ownership guard: a pre-existing row in a FOREIGN conversation with bareReqForeign's ID
	// must NOT be deleted when ProjectGoogleV2OutgoingMessage runs in convPrimary.
	const bareReqForeign = "req-v2-foreign-collision"
	enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-foreign-col", AccountID: googleAccountID, ConversationID: convPrimary,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-foreign-col", RequestID: bareReqForeign,
		RemoteID: "canon-foreign-remote", Body: "primary body",
	})
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: bareReqForeign, ConversationID: convForeign, Body: "foreign msg", IsFromMe: false, Status: "delivered", TimestampMS: now.UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "canon-foreign-remote", ConversationID: convPrimary, Body: "primary body", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now.UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	projector := &Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Now: clock.Now}
	if err := projector.RepairLegacyBareProjections(context.Background()); err != nil {
		t.Fatalf("RepairLegacyBareProjections: %v", err)
	}
	cursor := newProjectorCursor(now.Add(-projectorReplayWindow).UnixMilli())
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince: %v", err)
	}

	if gone, _ := legacy.GetMessageByID(bareReqOld); gone != nil {
		t.Fatalf("over-24h bare projection %s should have been deleted, got %+v", bareReqOld, gone)
	}
	if gone, _ := legacy.GetMessageByID(bareReqDelayed); gone != nil {
		t.Fatalf("over-24h bare projection %s should be upgraded to tmp_v2_, got %+v", bareReqDelayed, gone)
	}
	if kept, _ := legacy.GetMessageByID(db.GoogleV2PlaceholderID(bareReqDelayed)); kept == nil {
		t.Fatalf("expected upgraded tmp_v2_ placeholder for %s", bareReqDelayed)
	}
	if foreign, _ := legacy.GetMessageByID(bareReqForeign); foreign == nil {
		t.Fatal("foreign conversation message was improperly deleted during V2 projection")
	}

	// Untagged canonical echo arrives later for canon-delayed-remote: expected_remote_id reconciles tmp_v2_!
	reconcileRes, err := legacy.StoreGoogleMessageAndReconcile(&db.Message{
		MessageID: "canon-delayed-remote", ConversationID: convPrimary, Body: "delayed untagged", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: now.UnixMilli() + 500, SourcePlatform: "sms",
	}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if gone, _ := legacy.GetMessageByID(db.GoogleV2PlaceholderID(bareReqDelayed)); gone != nil {
		t.Fatalf("tmp_v2_ placeholder should be deleted via expected_remote_id on untagged arrival: %+v (res=%+v)", gone, reconcileRes)
	}
	convAfter, err := legacy.GetConversation(convPrimary)
	if err != nil || convAfter.LastMessageTS < now.UnixMilli() {
		t.Fatalf("conversation LastMessageTS rewound unexpectedly: %+v, err=%v", convAfter, err)
	}
}

func TestProjectorResolvesAdoptedMigratedThreadsAndPreservesStoredConversation(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	clock := &projectorTestClock{now: time.UnixMilli(1_920_000_000_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: clock.Now,
	}

	// 1. Confirmed send into an adopted WhatsApp migrated thread lands in the
	// legacy thread and publishes the legacy conversation ID (not the v2 hash).
	const waLegacyID = "whatsapp:15550002222@s.whatsapp.net"
	_, waV2ID, err := MirrorConversation(legacy, v2, waLegacyID)
	if err != nil || waV2ID == waLegacyID {
		t.Fatalf("MirrorConversation(wa migrated) = (%q, %v), want derived v2 ID", waV2ID, err)
	}
	confirmedAtMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-wa-adopted", AccountID: whatsappAccountID, ConversationID: waV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-wa-adopted",
		RequestID: "req-wa-adopted", RemoteID: "wa-adopted-remote", Body: "hello adopted thread",
	})
	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(adopted): %v", err)
	}
	got, err := legacy.GetMessageByID("whatsapp:wa-adopted-remote")
	if err != nil || got == nil || got.ConversationID != waLegacyID {
		t.Fatalf("projected message = %+v, %v; want conversation %q", got, err, waLegacyID)
	}
	if len(events.conversationIDs) != 1 || events.conversationIDs[0] != waLegacyID {
		t.Fatalf("published conversationIDs = %v, want [%q]", events.conversationIDs, waLegacyID)
	}

	// 2. An already-stored legacy message in another conversation must NOT be moved.
	const otherLegacyConv = "whatsapp:other-thread@s.whatsapp.net"
	seedLegacyConversation(t, legacy, otherLegacyConv, "whatsapp", false)
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "whatsapp:wa-already-stored", ConversationID: otherLegacyConv,
		Body: "existing row", TimestampMS: confirmedAtMS - 500, Status: "sent",
		IsFromMe: true, SourcePlatform: "whatsapp", SourceID: "wa-already-stored",
	}); err != nil {
		t.Fatalf("seed existing legacy message: %v", err)
	}
	clock.now = clock.now.Add(time.Second)
	enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-wa-existing", AccountID: whatsappAccountID, ConversationID: waV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-wa-existing",
		RequestID: "req-wa-existing", RemoteID: "wa-already-stored", Body: "existing row",
	})
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(existing): %v", err)
	}
	kept, err := legacy.GetMessageByID("whatsapp:wa-already-stored")
	if err != nil || kept == nil || kept.ConversationID != otherLegacyConv {
		t.Fatalf("already-stored message = %+v, %v; want kept in %q", kept, err, otherLegacyConv)
	}
	if len(events.conversationIDs) != 2 || events.conversationIDs[1] != otherLegacyConv {
		t.Fatalf("published conversationIDs after preserved row = %v, want second=%q", events.conversationIDs, otherLegacyConv)
	}

	// 3. Startup repair (RepairLegacyBareProjections) resolves an adopted Google thread.
	const gmLegacyID = "google-migrated"
	_, gmV2ID, err := MirrorConversation(legacy, v2, gmLegacyID)
	if err != nil || gmV2ID == gmLegacyID {
		t.Fatalf("MirrorConversation(google migrated) = (%q, %v), want derived v2 ID", gmV2ID, err)
	}
	const bareReqID = "req-gm-adopted-repair"
	oldClock := &projectorTestClock{now: clock.now.Add(-48 * time.Hour)}
	oldOutbox := newProjectorTestOutbox(t, v2, oldClock)
	enqueueConfirmedProjectorMessage(t, v2, oldOutbox, oldClock, projectorMessageSeed{
		OutboxID: "outbox-gm-adopted-repair", AccountID: googleAccountID, ConversationID: gmV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-gm-adopted-repair",
		RequestID: bareReqID, RemoteID: "gm-adopted-canon", Body: "repaired adopted send",
		ExpectedTarget: mustExpectedTargetForConversation(t, v2, gmV2ID),
	})
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: bareReqID, ConversationID: gmLegacyID, Body: "repaired adopted send",
		IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: oldClock.now.UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed bare placeholder: %v", err)
	}
	if err := projector.RepairLegacyBareProjections(context.Background()); err != nil {
		t.Fatalf("RepairLegacyBareProjections(adopted): %v", err)
	}
	if gone, _ := legacy.GetMessageByID(bareReqID); gone != nil {
		t.Fatalf("bare placeholder %q survived adopted startup repair: %+v", bareReqID, gone)
	}
	upgraded, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(bareReqID))
	if err != nil || upgraded == nil || upgraded.ConversationID != gmLegacyID {
		t.Fatalf("upgraded placeholder = %+v, %v; want in %q", upgraded, err, gmLegacyID)
	}
}

func TestProjectorSkipsReboundGoogleConversationTargetingAnotherLegacyThread(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const aliceLegacyID = "google-migrated"
	const bobLegacyID = "google-bob-thread"
	seedLegacyConversation(t, legacy, bobLegacyID, "sms", false)

	_, aliceV2ID, err := MirrorConversation(legacy, v2, aliceLegacyID)
	if err != nil || aliceV2ID == aliceLegacyID {
		t.Fatalf("MirrorConversation(alice) = (%q, %v), want derived v2 ID", aliceV2ID, err)
	}

	clock := &projectorTestClock{now: time.UnixMilli(1_920_000_100_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: clock.Now,
	}

	// Send confirms in Alice's migrated thread.
	const reqID = "req-alice-before-rebind"
	confirmedAtMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-alice-rebind", AccountID: googleAccountID, ConversationID: aliceV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-alice-rebind",
		RequestID: reqID, RemoteID: "gm-alice-rebind-canon", Body: "private note to Alice",
	})

	// Before projection runs, ingest rebinds Alice's v2 conversation onto Bob's legacy thread ID.
	if err := v2.ReassignConversationRemoteID(googleAccountID, bobLegacyID, aliceV2ID, confirmedAtMS+100); err != nil {
		t.Fatalf("ReassignConversationRemoteID(): %v", err)
	}

	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(rebound google): %v", err)
	}

	if bobRows, err := legacy.GetMessagesByConversation(bobLegacyID, 10); err != nil || len(bobRows) != 0 {
		t.Fatalf("Bob's legacy thread got Alice's send: %+v, err=%v", bobRows, err)
	}
	if hashRows, err := legacy.GetMessagesByConversation(aliceV2ID, 10); err != nil || len(hashRows) != 0 {
		t.Fatalf("stray rows under v2 hash %q: %+v, err=%v", aliceV2ID, hashRows, err)
	}
	if len(events.conversationIDs) != 0 {
		t.Fatalf("published conversationIDs = %v, want none after rebound skip", events.conversationIDs)
	}
}

func TestProjectorSkipsAdoptedGoogleSendWhenLegacyParticipantsChanged(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	_, aliceV2ID, err := MirrorConversation(legacy, v2, legacyID)
	if err != nil || aliceV2ID == legacyID {
		t.Fatalf("MirrorConversation(alice) = (%q, %v), want derived v2 ID", aliceV2ID, err)
	}
	beforeRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(before): %v", err)
	}

	clock := &projectorTestClock{now: time.UnixMilli(1_920_000_200_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: clock.Now,
	}

	// Send confirms in Alice's adopted thread.
	confirmedAtMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-alice-legacy-swap", AccountID: googleAccountID, ConversationID: aliceV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-alice-legacy-swap",
		RequestID: "req-alice-legacy-swap", RemoteID: "gm-alice-legacy-swap-canon",
		Body:           "private note to Alice before legacy swap",
		ExpectedTarget: mustExpectedTargetForConversation(t, v2, aliceV2ID),
	})

	// Before projection runs, a replacement phone's legacy snapshot updates the
	// numeric thread ID to Bob while v2's binding stays untouched.
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Bob Replacement",
		Participants:   `[{"name":"Bob","number":"+15559998888"}]`,
		LastMessageTS:  confirmedAtMS + 50,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(bob): %v", err)
	}

	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(legacy participant swap): %v", err)
	}

	afterRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil || len(afterRows) != len(beforeRows) {
		t.Fatalf("Bob's reused legacy thread rows = %d, %v; want unchanged %d", len(afterRows), err, len(beforeRows))
	}
	if hashRows, err := legacy.GetMessagesByConversation(aliceV2ID, 10); err != nil || len(hashRows) != 0 {
		t.Fatalf("stray rows under v2 hash %q: %+v, err=%v", aliceV2ID, hashRows, err)
	}
	if len(events.conversationIDs) != 0 {
		t.Fatalf("published conversationIDs = %v, want none after legacy recipient mismatch", events.conversationIDs)
	}
}

func TestProjectorSkipsOverlappingGoogleGroupAndRetriesTemporarilyMissingRoster(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	clock := &projectorTestClock{now: time.UnixMilli(1_920_000_300_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: clock.Now,
	}

	// 1. Partially overlapping Google group ({Alice, Carol} vs {Bob, Carol}) is skipped permanently.
	const grpLegacyID = "google-group-proj-overlap"
	grpV2ID := v2keys.DeriveID("conversation", googleAccountID, grpLegacyID)
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: grpV2ID, AccountID: googleAccountID, RemoteConversationID: grpLegacyID,
		Kind: sqlite.ConversationKindGroup, Title: "Alice + Carol",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: clock.now.UnixMilli(), UpdatedAtMS: clock.now.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertConversation(group): %v", err)
	}
	aliceIdentity, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
	}
	const carolID = "proj-grp-carol"
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol",
		MetadataJSON: "{}", CreatedAtMS: clock.now.UnixMilli(), UpdatedAtMS: clock.now.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertIdentity(Carol): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(grpV2ID, []sqlite.ConversationParticipant{
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: aliceIdentity.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(group): %v", err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: grpLegacyID, Name: "Bob + Carol", IsGroup: true,
		Participants:  `[{"name":"Bob","number":"+15550002222"},{"name":"Carol","number":"+15550003333"}]`,
		LastMessageTS: clock.now.UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(group): %v", err)
	}
	grpConfirmedMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-grp-overlap", AccountID: googleAccountID, ConversationID: grpV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-grp-overlap",
		RequestID: "req-grp-overlap", RemoteID: "gm-grp-overlap-canon", Body: "Alice+Carol private msg",
		ExpectedTarget: mustExpectedTargetForConversation(t, v2, grpV2ID),
	})
	cursor := newProjectorCursor(grpConfirmedMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(overlapping group): %v", err)
	}
	if rows, err := legacy.GetMessagesByConversation(grpLegacyID, 10); err != nil || len(rows) != 0 {
		t.Fatalf("Bob+Carol group received Alice+Carol send: %+v, err=%v", rows, err)
	}

	// 2. Temporarily missing roster does NOT mark confirmed send processed; restoring roster lets the next pass project it.
	const gmLegacyID = "google-migrated"
	gmV2ID := v2keys.DeriveID("conversation", googleAccountID, gmLegacyID)
	gmExpected := mustExpectedTargetForConversation(t, v2, gmV2ID)
	clock.now = clock.now.Add(2 * time.Second)
	confirmedMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-temp-empty-roster", AccountID: googleAccountID, ConversationID: gmV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-temp-empty-roster",
		RequestID: "req-temp-empty-roster", RemoteID: "gm-temp-empty-canon", Body: "retries once roster returns",
		ExpectedTarget: gmExpected,
	})
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: gmLegacyID, Name: "Migrated sms",
		Participants: `[]`, LastMessageTS: confirmedMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(empty roster): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("projectConfirmedSince(empty roster) error = %v, want errProjectionTargetUnverifiable", err)
	}
	if row, _ := legacy.GetMessageByID(db.GoogleV2PlaceholderID("req-temp-empty-roster")); row != nil {
		t.Fatalf("projected prematurely while roster was empty: %+v", row)
	}
	// Restore Alice's legacy roster: next projector pass must retry and land the send!
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: gmLegacyID, Name: "Migrated sms",
		Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS: confirmedMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(restored Alice): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(after roster restored): %v", err)
	}
	landed, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID("req-temp-empty-roster"))
	if err != nil || landed == nil || landed.ConversationID != gmLegacyID {
		t.Fatalf("after roster restored, projected placeholder = %+v, %v; want in %q", landed, err, gmLegacyID)
	}

	// 3. Missing legacy conversation on a derived Google thread also defers cleanly
	// instead of writing an orphaned placeholder under the v2 hash.
	const missingLegacyID = "google-legacy-restored-later"
	missingV2ID := v2keys.DeriveID("conversation", googleAccountID, missingLegacyID)
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: missingV2ID, AccountID: googleAccountID, RemoteConversationID: missingLegacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice Restored",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: clock.now.UnixMilli(), UpdatedAtMS: clock.now.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertConversation(missingLegacy): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(missingV2ID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: missingV2ID, IdentityID: aliceIdentity.IdentityID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(missingLegacy): %v", err)
	}
	clock.now = clock.now.Add(2 * time.Second)
	missingConfirmedMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-missing-legacy-conv", AccountID: googleAccountID, ConversationID: missingV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-missing-legacy-conv",
		RequestID: "req-missing-legacy-conv", RemoteID: "gm-missing-legacy-canon", Body: "waits for legacy conv",
		ExpectedTarget: mustExpectedTargetForConversation(t, v2, missingV2ID),
	})
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("projectConfirmedSince(missing legacy conv) error = %v, want errProjectionTargetUnverifiable", err)
	}
	if row, _ := legacy.GetMessageByID(db.GoogleV2PlaceholderID("req-missing-legacy-conv")); row != nil {
		t.Fatalf("orphaned placeholder written under v2 hash while legacy conv missing: %+v", row)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: missingLegacyID, Name: "Alice Restored",
		Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS: missingConfirmedMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(restored conv): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(after legacy conv restored): %v", err)
	}
	restored, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID("req-missing-legacy-conv"))
	if err != nil || restored == nil || restored.ConversationID != missingLegacyID {
		t.Fatalf("after legacy conv restored, placeholder = %+v, %v; want in %q", restored, err, missingLegacyID)
	}

	// 4. Startup repair (>24h old bare placeholder) that fails on empty roster is
	// retried by Projector.Run once the roster returns.
	const oldReqID = "req-48h-startup-retry"
	oldClock := &projectorTestClock{now: clock.now.Add(-48 * time.Hour)}
	oldOutbox := newProjectorTestOutbox(t, v2, oldClock)
	enqueueConfirmedProjectorMessage(t, v2, oldOutbox, oldClock, projectorMessageSeed{
		OutboxID: "outbox-48h-startup-retry", AccountID: googleAccountID, ConversationID: gmV2ID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-48h-startup-retry",
		RequestID: oldReqID, RemoteID: "gm-48h-startup-canon", Body: "48h bare row",
		ExpectedTarget: gmExpected,
	})
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: oldReqID, ConversationID: gmLegacyID, Body: "48h bare row",
		IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: oldClock.now.UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("seed 48h bare placeholder: %v", err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: gmLegacyID, Name: "Migrated sms", Participants: `[]`,
		LastMessageTS: confirmedMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("clear legacy roster before Run: %v", err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{googleAccountID: {TextSend: true}}}
	service := newSubmitTestService(t, v2, registry, nil)
	runProj := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Service: service,
		Logger: zerolog.Nop(), Now: clock.Now,
	}
	startupAttempted := make(chan error, 1)
	onStartupRepairAttempt = func(err error) {
		select {
		case startupAttempted <- err:
		default:
		}
	}
	t.Cleanup(func() { onStartupRepairAttempt = nil })

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- runProj.Run(runCtx) }()

	// Deterministically synchronize on the failed initial startup repair before
	// restoring Alice's roster so a one-shot startup implementation cannot pass.
	select {
	case err := <-startupAttempted:
		if !errors.Is(err, errProjectionTargetUnverifiable) {
			cancelRun()
			<-runDone
			t.Fatalf("initial startup repair error = %v, want errProjectionTargetUnverifiable", err)
		}
	case <-time.After(3 * time.Second):
		cancelRun()
		<-runDone
		t.Fatal("timed out waiting for initial startup repair attempt")
	}
	if stillBare, _ := legacy.GetMessageByID(oldReqID); stillBare == nil {
		cancelRun()
		<-runDone
		t.Fatal("48h bare row repaired prematurely while roster was empty")
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: gmLegacyID, Name: "Migrated sms",
		Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS: confirmedMS, SourcePlatform: "sms",
	}); err != nil {
		cancelRun()
		<-runDone
		t.Fatalf("restore legacy roster for Run retry: %v", err)
	}
	// Trigger service.Changes() so Projector.Run wakes immediately instead of waiting 5s.
	if _, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: gmLegacyID, Body: "wake projector", IdempotencyKey: "wake-startup-repair-retry",
	}); err != nil {
		cancelRun()
		<-runDone
		t.Fatalf("SubmitText(wake): %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	repaired := false
	for time.Now().Before(deadline) {
		if upgraded, _ := legacy.GetMessageByID(db.GoogleV2PlaceholderID(oldReqID)); upgraded != nil && upgraded.ConversationID == gmLegacyID {
			repaired = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancelRun()
	<-runDone
	if !repaired {
		t.Fatal("48h bare placeholder was not repaired by Projector.Run after roster returned")
	}
}

func TestProjectorSkipsConfirmedAdoptedSendWhenBothV2AndLegacyMoveToBob(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	beforeRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(before): %v", err)
	}

	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: "gm-alice-both-moved-canon",
		AcceptedAt:      time.Now(),
		EchoExpected:    true,
	})
	registry := scriptedDispatchRegistry{
		adapter: adapter,
		caps:    bridge.CapabilitySet{TextSend: true},
	}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	// Submit and confirm Alice's send (persisting expected_target_json for Alice).
	sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID,
		Body:           "private note to Alice before both stores moved",
		IdempotencyKey: "both-stores-moved-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	delivery, err := service.Get(context.Background(), sub.OutboxID)
	if err != nil || delivery.State != messaging.OutboxConfirmed {
		t.Fatalf("delivery = (%+v, %v), want confirmed", delivery, err)
	}

	// Before projection runs, BOTH v2 (Alice -> empty -> Bob) AND legacy move to Bob.
	if err := v2.ReplaceConversationParticipants(v2ConvID, nil); err != nil {
		t.Fatalf("v2 clear participants: %v", err)
	}
	const bobID = "identity-bob-both-moved"
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
		MetadataJSON: "{}", CreatedAtMS: time.Now().UnixMilli(), UpdatedAtMS: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("v2 UpsertIdentity(Bob): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2 ReplaceConversationParticipants(Bob): %v", err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Bob Replacement",
		Participants:   `[{"name":"Bob","number":"+15559998888"}]`,
		LastMessageTS:  time.Now().UnixMilli(),
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(Bob): %v", err)
	}

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: time.Now,
	}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(both moved to Bob): %v", err)
	}

	afterRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil || len(afterRows) != len(beforeRows) {
		t.Fatalf("Bob's legacy thread received Alice's send: before=%d after=%d err=%v", len(beforeRows), len(afterRows), err)
	}
	if hashRows, err := legacy.GetMessagesByConversation(v2ConvID, 10); err != nil || len(hashRows) != 0 {
		t.Fatalf("stray rows under v2 hash %q: %+v, err=%v", v2ConvID, hashRows, err)
	}
	if len(events.conversationIDs) != 0 {
		t.Fatalf("published conversationIDs = %v, want none when both stores moved to Bob", events.conversationIDs)
	}
}

func TestProjectorGuardBlocksConcurrentLegacySwapBeforePlaceholderWrite(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	beforeRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(before): %v", err)
	}

	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: "gm-concurrent-legacy-swap-canon",
		AcceptedAt:      time.Now(),
		EchoExpected:    true,
	})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID,
		Body:           "must not land in Bob during concurrent legacy refresh",
		IdempotencyKey: "proj-concurrent-legacy-swap-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}

	swapped := false
	beforeProjectLegacyWrite = func(outboxID, targetLegacyID string) {
		if outboxID != sub.OutboxID || swapped {
			return
		}
		swapped = true
		// Replace Alice with Bob AFTER legacyConversationGuardForRow passed
		// and right BEFORE ProjectGoogleV2OutgoingMessageWithGuard begins tx.
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Bob Concurrent Swap",
			Participants:   `[{"name":"Bob","number":"+15559998888"}]`,
			LastMessageTS:  time.Now().UnixMilli(),
			SourcePlatform: "sms",
		}); err != nil {
			t.Errorf("legacy UpsertConversation(bob mid-project): %v", err)
		}
	}
	t.Cleanup(func() { beforeProjectLegacyWrite = nil })

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: time.Now,
	}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(concurrent legacy swap): %v", err)
	}
	if !swapped {
		t.Fatal("beforeProjectLegacyWrite hook did not fire")
	}
	afterRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil || len(afterRows) != len(beforeRows) {
		t.Fatalf("Bob received Alice's placeholder during concurrent refresh: before=%d after=%d err=%v", len(beforeRows), len(afterRows), err)
	}
	if hashRows, err := legacy.GetMessagesByConversation(v2ConvID, 10); err != nil || len(hashRows) != 0 {
		t.Fatalf("stray rows under v2 hash %q: %+v, err=%v", v2ConvID, hashRows, err)
	}
	if len(events.conversationIDs) != 0 {
		t.Fatalf("published conversationIDs = %v, want none after in-tx guard refusal", events.conversationIDs)
	}
}

func TestProjectorRefusesAdoptedGoogleWriteWhenLegacyPlatformChangesConcurrently(t *testing.T) {
	root := t.TempDir()
	legacyPath := filepath.Join(root, "messages.db")
	legacy, err := db.New(legacyPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	v2, err := sqlite.Open(filepath.Join(root, "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = v2.Close() })

	const legacyID = "google-platform-flip-thread"
	const initialTS int64 = 1_700_000_000_000
	const flippedTS int64 = 1_700_000_005_000
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)

	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice",
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS:  initialTS,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: googleAccountID, BridgeKey: "google_messages", DisplayName: "Google Messages",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: initialTS, UpdatedAtMS: initialTS,
	}); err != nil {
		t.Fatalf("v2.UpsertAccount(): %v", err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ConvID, AccountID: googleAccountID, RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: initialTS, UpdatedAtMS: initialTS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	const aliceID = "identity-platform-flip-alice"
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: aliceID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
		MetadataJSON: "{}", CreatedAtMS: initialTS, UpdatedAtMS: initialTS,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: aliceID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(): %v", err)
	}

	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: "gm-concurrent-platform-flip-canon",
		AcceptedAt:      time.Now(),
		EchoExpected:    true,
	})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID,
		Body:           "must not project into signal-reclassified thread",
		IdempotencyKey: "proj-concurrent-platform-flip-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	delivery, err := service.Get(context.Background(), sub.OutboxID)
	if err != nil || delivery.State != messaging.OutboxConfirmed {
		t.Fatalf("delivery after DispatchDue = (%+v, %v), want confirmed before projection", delivery, err)
	}

	flipped := false
	beforeProjectLegacyWrite = func(outboxID, targetLegacyID string) {
		if outboxID != sub.OutboxID || flipped {
			return
		}
		flipped = true
		// Change ONLY source_platform from "sms" to "signal", preserving identical
		// conversation_id, is_group, and Alice's participant roster.
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice",
			Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
			LastMessageTS:  flippedTS,
			SourcePlatform: "signal",
		}); err != nil {
			t.Errorf("legacy.UpsertConversation(platform flip): %v", err)
		}
	}
	t.Cleanup(func() { beforeProjectLegacyWrite = nil })

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: time.Now,
	}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(platform flip): %v", err)
	}
	if !flipped {
		t.Fatal("beforeProjectLegacyWrite hook did not fire")
	}

	if msgs, err := legacy.GetMessagesByConversation(legacyID, 50); err != nil || len(msgs) != 0 {
		t.Fatalf("legacy messages after platform flip = (%d, %v), want 0", len(msgs), err)
	}
	convAfter, err := legacy.GetConversation(legacyID)
	if err != nil {
		t.Fatalf("legacy.GetConversation(): %v", err)
	}
	if convAfter.LastMessageTS != flippedTS {
		t.Fatalf("LastMessageTS = %d, want unchanged %d (recency must not advance)", convAfter.LastMessageTS, flippedTS)
	}
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("sql.Open(): %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	var aliasCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM outgoing_tmp_aliases`).Scan(&aliasCount); err != nil {
		t.Fatalf("count outgoing_tmp_aliases: %v", err)
	}
	if aliasCount != 0 {
		t.Fatalf("outgoing_tmp_aliases count = %d, want 0 after platform-flip refusal", aliasCount)
	}
	if len(events.conversationIDs) != 0 {
		t.Fatalf("published conversationIDs = %v, want none after platform-flip refusal", events.conversationIDs)
	}
}

func TestProjectorDoesNotProjectReverseSpacedSignalIntoNormalizedLegacyThread(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	nowMS := time.Now().UnixMilli()

	const spacedLegacyID = "signal:  +16505550100"
	const canonicalLegacyID = "signal:+16505550100"
	spacedV2ID := v2keys.DeriveID("conversation", signalAccountID, spacedLegacyID)

	for _, id := range []string{spacedLegacyID, canonicalLegacyID} {
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: id,
			Name:           "Signal Friend",
			Participants:   `[{"name":"Signal Friend","number":"+16505550100"}]`,
			LastMessageTS:  nowMS,
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(%q): %v", id, err)
		}
	}
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: signalAccountID, BridgeKey: "signal", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertAccount(): %v", err)
	}
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: "signal-self-spaced", AccountID: signalAccountID,
		Kind: "e164", CanonicalValue: "+15550009999", RawValue: "+15550009999",
		DisplayName: "Me", IsSelf: true, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(self): %v", err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: spacedV2ID, AccountID: signalAccountID, RemoteConversationID: canonicalLegacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Signal Friend",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}

	adapter := scripted.New(signalAccountID, bridge.PlatformSignal)
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: "signal:1700000099999",
		AcceptedAt:      time.Now(),
	})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service := newSubmitTestService(t, v2, registry, nil)

	sub, err := service.SendText(context.Background(), messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:      signalAccountID,
			ConversationID: spacedV2ID,
			IdempotencyKey: "reverse-spaced-signal-rollback-proj",
		},
		Body: "must not land in canonical normalized signal thread",
	})
	if err != nil {
		t.Fatalf("SendText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	delivery, err := service.Get(context.Background(), sub.OutboxID)
	if err != nil || delivery.State != messaging.OutboxConfirmed {
		t.Fatalf("delivery after DispatchDue = (%+v, %v), want confirmed", delivery, err)
	}

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: time.Now,
	}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(): %v", err)
	}

	if msgs, err := legacy.GetMessagesByConversation(canonicalLegacyID, 50); err != nil || len(msgs) != 0 {
		t.Fatalf("canonical legacy thread %q messages = (%d, %v), want 0", canonicalLegacyID, len(msgs), err)
	}
	for _, convID := range events.conversationIDs {
		if convID == canonicalLegacyID {
			t.Fatalf("published conversationIDs = %v, must not publish for %q", events.conversationIDs, canonicalLegacyID)
		}
	}
}

func TestProjectorRetriesAdoptedWhatsAppWriteWhenLegacyConversationConsolidatedAfterResolution(t *testing.T) {
	t.Run("unprojected confirmation consolidates into verified canonical target on retry", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const waLegacyID = "whatsapp:15550002222@s.whatsapp.net"
		const waCanonicalID = "whatsapp:15550002222-canonical@s.whatsapp.net"
		waV2ID := v2keys.DeriveID("conversation", whatsappAccountID, waLegacyID)

		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: waCanonicalID,
			Name:           "Canonical WhatsApp",
			Participants:   `[{"name":"Peer","number":"+15550002222"}]`,
			LastMessageTS:  1_700_000_000_000,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("UpsertConversation(canonical): %v", err)
		}

		adapter := scripted.New(whatsappAccountID, bridge.PlatformWhatsApp)
		adapter.EnqueueTextResult(bridge.SendResult{
			RemoteMessageID: "wa-concurrent-consolidate-1",
			AcceptedAt:      time.Now(),
		})
		registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
		service := newSubmitTestService(t, v2, registry, nil)
		deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: waLegacyID,
			Body:           "must land in canonical whatsapp after consolidation",
			IdempotencyKey: "wa-concurrent-consolidate-proj-key",
		})
		if err != nil {
			t.Fatalf("SubmitText(): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(): %v", err)
		}
		delivery, err := service.Get(context.Background(), sub.OutboxID)
		if err != nil || delivery.State != messaging.OutboxConfirmed {
			t.Fatalf("delivery after DispatchDue = (%+v, %v), want confirmed", delivery, err)
		}

		consolidated := false
		afterResolveLegacyConversationID = func(v2ConvID, legacyConvID string) {
			if v2ConvID != waV2ID || legacyConvID != waLegacyID || consolidated {
				return
			}
			consolidated = true
			if err := legacy.MergeConversationIDs(waLegacyID, waCanonicalID); err != nil {
				t.Errorf("legacy.MergeConversationIDs(%q, %q): %v", waLegacyID, waCanonicalID, err)
			}
		}
		t.Cleanup(func() { afterResolveLegacyConversationID = nil })

		outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		events := &projectorTestEvents{}
		projector := Projector{
			V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
			Logger: zerolog.Nop(), Now: time.Now,
		}
		outboxRow, err := outbox.FindByID(context.Background(), sub.OutboxID)
		if err != nil {
			t.Fatalf("outbox.FindByID(): %v", err)
		}
		cursor := newProjectorCursor(0)

		// Scan 1: MergeConversationIDs deleted waLegacyID mid-resolution; the guard
		// defers the row without writing under waLegacyID or waV2ID.
		err = projector.projectConfirmedSince(context.Background(), &cursor)
		if !errors.Is(err, errProjectionTargetUnverifiable) {
			t.Fatalf("projectConfirmedSince(consolidated whatsapp, scan 1) error = %v, want errProjectionTargetUnverifiable", err)
		}
		if !consolidated {
			t.Fatal("afterResolveLegacyConversationID hook did not fire")
		}
		if _, ok := cursor.deferred[outboxRow.OutboxID]; !ok {
			t.Fatalf("expected %q in cursor.deferred after scan 1", outboxRow.OutboxID)
		}

		// Scan 2: Deferred retry follows the recorded MergeConversationIDs alias
		// and projects the unprojected confirmation directly into waCanonicalID.
		if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
			t.Fatalf("projectConfirmedSince(consolidated whatsapp, scan 2) error = %v, want nil", err)
		}
		if len(cursor.deferred) != 0 {
			t.Fatalf("cursor.deferred = %v, want empty after canonical projection", cursor.deferred)
		}
		gotMsg, err := legacy.GetMessageByID("whatsapp:wa-concurrent-consolidate-1")
		if err != nil || gotMsg == nil || gotMsg.ConversationID != waCanonicalID || gotMsg.Body != "must land in canonical whatsapp after consolidation" {
			t.Fatalf("projected message after consolidation = (%+v, %v), want in %q", gotMsg, err, waCanonicalID)
		}
		for _, convID := range []string{waLegacyID, waV2ID} {
			if msgs, err := legacy.GetMessagesByConversation(convID, 50); err != nil || len(msgs) != 0 {
				t.Fatalf("messages under %q = (%d, %v), want 0", convID, len(msgs), err)
			}
		}
	})

	t.Run("already projected message moved by MergeConversationIDs stays unique on replay and watermark advances", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const waLegacyID = "whatsapp:15550002222@s.whatsapp.net"
		const waCanonicalID = "whatsapp:15550002222-canonical@s.whatsapp.net"
		waV2ID := v2keys.DeriveID("conversation", whatsappAccountID, waLegacyID)

		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: waCanonicalID,
			Name:           "Canonical WhatsApp",
			Participants:   `[{"name":"Peer","number":"+15550002222"}]`,
			LastMessageTS:  1_700_000_000_000,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatalf("UpsertConversation(canonical): %v", err)
		}

		adapter := scripted.New(whatsappAccountID, bridge.PlatformWhatsApp)
		adapter.EnqueueTextResult(bridge.SendResult{
			RemoteMessageID: "wa-moved-before-replay-1",
			AcceptedAt:      time.Now(),
		})
		adapter.EnqueueTextResult(bridge.SendResult{
			RemoteMessageID: "wa-later-confirmation-2",
			AcceptedAt:      time.Now(),
		})
		registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
		service := newSubmitTestService(t, v2, registry, nil)
		deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

		sub1, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: waLegacyID,
			Body:           "projected before consolidation",
			IdempotencyKey: "wa-moved-before-replay-key-1",
		})
		if err != nil {
			t.Fatalf("SubmitText(1): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(1): %v", err)
		}

		outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		events := &projectorTestEvents{}
		projector := Projector{
			V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
			Logger: zerolog.Nop(), Now: time.Now,
		}
		// Project first message into waLegacyID, verify it landed under waLegacyID,
		// then consolidate waLegacyID -> waCanonicalID and verify the move.
		initialCursor := newProjectorCursor(0)
		if err := projector.projectConfirmedSince(context.Background(), &initialCursor); err != nil {
			t.Fatalf("projectConfirmedSince(initial): %v", err)
		}
		if got, err := legacy.GetMessageByID("whatsapp:wa-moved-before-replay-1"); err != nil || got == nil || got.ConversationID != waLegacyID || got.Body != "projected before consolidation" {
			t.Fatalf("initial projected message = (%+v, %v), want in %q", got, err, waLegacyID)
		}
		if err := legacy.MergeConversationIDs(waLegacyID, waCanonicalID); err != nil {
			t.Fatalf("MergeConversationIDs(): %v", err)
		}
		moved, err := legacy.GetMessageByID("whatsapp:wa-moved-before-replay-1")
		if err != nil || moved == nil || moved.ConversationID != waCanonicalID || moved.Body != "projected before consolidation" {
			t.Fatalf("message immediately after MergeConversationIDs = (%+v, %v), want in %q", moved, err, waCanonicalID)
		}
		if msgs, err := legacy.GetMessagesByConversation(waLegacyID, 50); err != nil || len(msgs) != 0 {
			t.Fatalf("waLegacyID messages after merge = (%d, %v), want 0", len(msgs), err)
		}
		// Advance receipt status to "read" before replay; replay must preserve it.
		moved.Status = "read"
		if err := legacy.UpsertMessage(moved); err != nil {
			t.Fatalf("UpsertMessage(read status): %v", err)
		}

		// Submit a later confirmation on another WhatsApp thread to verify watermark advancement.
		time.Sleep(5 * time.Millisecond)
		const laterConvID = "whatsapp:15559990000@s.whatsapp.net"
		sub2, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: laterConvID,
			Body:           "later send advances watermark",
			IdempotencyKey: "wa-later-key-2",
		})
		if err != nil {
			t.Fatalf("SubmitText(2): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(2): %v", err)
		}
		row2, err := outbox.FindByID(context.Background(), sub2.OutboxID)
		if err != nil {
			t.Fatalf("FindByID(2): %v", err)
		}

		// Fresh replay from cursor(0) preserves the moved message uniquely in
		// waCanonicalID (including its "read" receipt status), writes nothing under
		// waV2ID/waLegacyID, and advances cursor to row2.
		replayCursor := newProjectorCursor(0)
		if err := projector.projectConfirmedSince(context.Background(), &replayCursor); err != nil {
			t.Fatalf("projectConfirmedSince(replay): %v", err)
		}
		if replayCursor.updatedAtMS != row2.UpdatedAtMS {
			t.Fatalf("replayCursor.updatedAtMS = %d, want %d (row2)", replayCursor.updatedAtMS, row2.UpdatedAtMS)
		}
		if got, err := legacy.GetMessageByID("whatsapp:wa-moved-before-replay-1"); err != nil || got == nil || got.ConversationID != waCanonicalID || got.Body != "projected before consolidation" || got.Status != "read" {
			t.Fatalf("canonical moved message after replay = (%+v, %v), want intact read in %q", got, err, waCanonicalID)
		}
		if msgs, err := legacy.GetMessagesByConversation(waCanonicalID, 50); err != nil || len(msgs) != 2 {
			// Migrated fixture had 1 message in waLegacyID (moved) + our 1 projected message = 2 total.
			t.Fatalf("waCanonicalID messages = (%d, %v), want 2 (no duplicate)", len(msgs), err)
		}
		for _, convID := range []string{waLegacyID, waV2ID} {
			if msgs, err := legacy.GetMessagesByConversation(convID, 50); err != nil || len(msgs) != 0 {
				t.Fatalf("messages under %q = (%d, %v), want 0", convID, len(msgs), err)
			}
		}
		_ = sub1
	})
}

func TestProjectorDeferredUnavailableGoogleRosterDoesNotPinWatermarkOrGrowProcessedRows(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const blockedLegacyID = "google-migrated"
	const healthyLegacyID = "google-after-cutover"

	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-deferred-1", AcceptedAt: time.Now(), EchoExpected: true})
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-healthy-2", AcceptedAt: time.Now(), EchoExpected: true})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	subBlocked, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: blockedLegacyID,
		Body:           "deferred while roster empty",
		IdempotencyKey: "google-deferred-watermark-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(blocked): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(1): %v", err)
	}
	// Simulate Google legacy snapshot overwriting participants with [].
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: blockedLegacyID,
		Name:           "Migrated sms",
		Participants:   `[]`,
		LastMessageTS:  1_900_000_000_000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation(empty roster): %v", err)
	}

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	rowBlocked, err := outbox.FindByID(context.Background(), subBlocked.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(blocked): %v", err)
	}
	events := &projectorTestEvents{}
	// Leave Now nil (matching production cmd/v2stack.go daemon config) to verify
	// default clock wiring across both projection and deferred expiration.
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(),
	}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 1 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if _, ok := cursor.deferred[rowBlocked.OutboxID]; !ok {
		t.Fatalf("expected %q in cursor.deferred", rowBlocked.OutboxID)
	}

	// Confirm a later healthy send while blockedLegacyID's roster stays empty.
	time.Sleep(5 * time.Millisecond)
	subHealthy, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: healthyLegacyID,
		Body:           "healthy send after deferred row",
		IdempotencyKey: "google-healthy-watermark-2",
	})
	if err != nil {
		t.Fatalf("SubmitText(healthy): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(2): %v", err)
	}
	rowHealthy, err := outbox.FindByID(context.Background(), subHealthy.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(healthy): %v", err)
	}

	// Scan 2: healthy row projects into healthyLegacyID (visible + published) and
	// advances the main watermark past rowBlocked, pruning processedRows while
	// keeping rowBlocked in cursor.deferred.
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 2 error = %v, want errProjectionTargetUnverifiable (from deferred retry)", err)
	}
	if cursor.updatedAtMS != rowHealthy.UpdatedAtMS {
		t.Fatalf("cursor.updatedAtMS = %d, want advanced to %d (not pinned at %d)", cursor.updatedAtMS, rowHealthy.UpdatedAtMS, rowBlocked.UpdatedAtMS)
	}
	if len(cursor.processedRows) != 1 {
		t.Fatalf("len(cursor.processedRows) = %d, want 1 (bounded after watermark advanced)", len(cursor.processedRows))
	}
	healthyPlaceholderID := db.GoogleV2PlaceholderID(rowHealthy.TransportRequestID)
	healthyMsg, err := legacy.GetMessageByID(healthyPlaceholderID)
	if err != nil || healthyMsg == nil || healthyMsg.ConversationID != healthyLegacyID || healthyMsg.Body != "healthy send after deferred row" {
		t.Fatalf("healthy projected message after scan 2 = (%+v, %v), want in %q", healthyMsg, err, healthyLegacyID)
	}
	publishedHealthy := false
	for _, cid := range events.conversationIDs {
		if cid == healthyLegacyID {
			publishedHealthy = true
		}
	}
	if !publishedHealthy {
		t.Fatalf("events.conversationIDs = %v, want %q published after scan 2", events.conversationIDs, healthyLegacyID)
	}
	if msg, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(rowBlocked.TransportRequestID)); err != nil || msg != nil {
		t.Fatalf("blocked message projected prematurely = (%+v, %v), want nil", msg, err)
	}

	// Scan 3: Restore Alice's roster; deferred row projects cleanly, clears
	// cursor.deferred, and leaves the healthy message unique in healthyLegacyID.
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: blockedLegacyID,
		Name:           "Migrated sms",
		Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS:  1_900_000_001_000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation(restored Alice): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("scan 3 after roster recovery error = %v, want nil", err)
	}
	if len(cursor.deferred) != 0 {
		t.Fatalf("cursor.deferred = %v, want empty after recovery", cursor.deferred)
	}
	if msg, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(rowBlocked.TransportRequestID)); err != nil || msg == nil || msg.ConversationID != blockedLegacyID {
		t.Fatalf("recovered placeholder = (%+v, %v), want in %q", msg, err, blockedLegacyID)
	}
	if healthyMsgs, err := legacy.GetMessagesByConversation(healthyLegacyID, 50); err != nil || len(healthyMsgs) != 1 || healthyMsgs[0].MessageID != healthyPlaceholderID {
		t.Fatalf("healthyLegacyID messages after scan 3 = (%+v, %v), want 1 unique message %q", healthyMsgs, err, healthyPlaceholderID)
	}

	// Verify deferred eviction under production Now: nil clock when a REAL
	// persisted confirmed outbox row (>24h old) is deferred while its roster is
	// present: if expiration were disabled, FindPendingRowByTransportRequestID
	// would find the row and project it into legacy.
	expiredClock := &projectorTestClock{now: time.Now().Add(-projectorReplayWindow - time.Minute)}
	expiredAdapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	expiredAdapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: "gm-expired-deferred-1",
		AcceptedAt:      expiredClock.Now(),
		EchoExpected:    true,
	})
	expiredRegistry := scriptedDispatchRegistry{adapter: expiredAdapter, caps: bridge.CapabilitySet{TextSend: true}}
	expiredService, err := messaging.NewMessageService(v2, expiredRegistry, nil, expiredClock, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatalf("NewMessageService(expired): %v", err)
	}
	expiredSub, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: expiredService, Registry: expiredRegistry,
	}, TextInput{
		ConversationID: blockedLegacyID,
		Body:           "expired deferred send must evict without projecting",
		IdempotencyKey: "expired-deferred-send-key",
	})
	if err != nil {
		t.Fatalf("SubmitText(expired): %v", err)
	}
	if _, err := expiredService.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(expired): %v", err)
	}
	expiredItem, err := outbox.FindByID(context.Background(), expiredSub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(expired): %v", err)
	}
	expiredRow, err := outbox.FindPendingRowByTransportRequestID(context.Background(), googleAccountID, expiredItem.TransportRequestID)
	if err != nil {
		t.Fatalf("FindPendingRowByTransportRequestID(expired): %v", err)
	}
	cursor.deferRow(expiredRow)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("scan 4 (expired deferred eviction) error = %v, want nil", err)
	}
	if len(cursor.deferred) != 0 {
		t.Fatalf("cursor.deferred after >24h expiration = %v, want empty under nil Now clock", cursor.deferred)
	}
	if got, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(expiredItem.TransportRequestID)); err != nil || got != nil {
		t.Fatalf("expired deferred row was projected instead of evicted: (%+v, %v)", got, err)
	}
}

func TestProjectorRecoversAfterTemporaryMalformedRosterJSON(t *testing.T) {
	for _, tc := range []struct {
		name            string
		temporaryRoster string
	}{
		{name: "malformed json", temporaryRoster: `not-valid-json`},
		{name: "participant id without phone number", temporaryRoster: `[{"name":"Alice","number":"","id":"42"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			const legacyID = "google-malformed-recovery"
			v2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
			nowMS := time.Now().UnixMilli()

			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID, Name: "Alice",
				Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
				LastMessageTS: nowMS, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(): %v", err)
			}
			if err := v2.UpsertConversation(sqlite.Conversation{
				ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: legacyID,
				Kind: sqlite.ConversationKindDirect, Title: "Alice",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("v2.UpsertConversation(): %v", err)
			}
			alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
			if err != nil {
				t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
			}
			if err := v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{{
				AccountID: googleAccountID, ConversationID: v2ID, IdentityID: alice.IdentityID,
				Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
			}}); err != nil {
				t.Fatalf("v2.ReplaceConversationParticipants(): %v", err)
			}

			adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
			adapter.EnqueueTextResult(bridge.SendResult{
				RemoteMessageID: "gm-malformed-1", AcceptedAt: time.Now(), EchoExpected: true,
			})
			registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
			service := newSubmitTestService(t, v2, registry, nil)
			sub, err := SubmitText(context.Background(), Deps{
				Legacy: legacy, V2: v2, Service: service, Registry: registry,
			}, TextInput{
				ConversationID: legacyID, Body: "must recover after " + tc.name, IdempotencyKey: "malformed-recovery-key-" + tc.name,
			})
			if err != nil {
				t.Fatalf("SubmitText(): %v", err)
			}
			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			item, err := outbox.FindByID(context.Background(), sub.OutboxID)
			if err != nil {
				t.Fatalf("FindByID(): %v", err)
			}

			// Corrupt/strip Participants temporarily before the first projection scan.
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID, Name: "Alice",
				Participants:  tc.temporaryRoster,
				LastMessageTS: nowMS + 1000, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("UpsertConversation(temporary): %v", err)
			}

			projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop()}
			cursor := newProjectorCursor(0)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
				t.Fatalf("scan 1 under %s error = %v, want errProjectionTargetUnverifiable", tc.name, err)
			}
			if len(cursor.deferred) != 1 {
				t.Fatalf("len(cursor.deferred) under %s = %d, want 1 (must defer, not skip)", tc.name, len(cursor.deferred))
			}

			// Restore valid Alice JSON; next scan must recover and project cleanly.
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID, Name: "Alice",
				Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
				LastMessageTS: nowMS + 2000, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("UpsertConversation(restored): %v", err)
			}
			if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
				t.Fatalf("scan 2 after restoring valid JSON error = %v, want nil", err)
			}
			if len(cursor.deferred) != 0 {
				t.Fatalf("len(cursor.deferred) after recovery = %d, want 0", len(cursor.deferred))
			}
			if got, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(item.TransportRequestID)); err != nil || got == nil || got.ConversationID != legacyID {
				t.Fatalf("recovered message after %s = (%+v, %v), want projected in %q", tc.name, got, err, legacyID)
			}
		})
	}
}

func TestProjectorWhatsAppReplyPrefersSourceIDOverCollidingMessageID(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const waLegacyID = "whatsapp:15550004444@s.whatsapp.net"
	waV2ID := v2keys.DeriveID("conversation", whatsappAccountID, waLegacyID)
	nowMS := time.Now().UnixMilli()

	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: waLegacyID, Name: "Peer",
		Participants:  `[{"name":"Peer","number":"+15550004444"}]`,
		LastMessageTS: nowMS, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: whatsappAccountID, BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertAccount(): %v", err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: waV2ID, AccountID: whatsappAccountID, RemoteConversationID: waLegacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Peer",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	// Seed two legitimate migrated messages where the second row's message_id
	// collides with "whatsapp:" + first row's source_id.
	for _, m := range []*db.Message{
		{
			MessageID: "whatsapp:original", ConversationID: waLegacyID,
			Body: "first message", TimestampMS: nowMS - 2000,
			Status: "delivered", SourcePlatform: "whatsapp", SourceID: "remote-1",
		},
		{
			MessageID: "whatsapp:remote-1", ConversationID: waLegacyID,
			Body: "second message", TimestampMS: nowMS - 1000,
			Status: "delivered", SourcePlatform: "whatsapp", SourceID: "remote-2",
		},
	} {
		if err := legacy.UpsertMessage(m); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", m.MessageID, err)
		}
	}
	msgRepo, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "v2-wa-orig", AccountID: whatsappAccountID, ConversationID: waV2ID,
			RemoteMessageID: "remote-1", Direction: sqlite.MessageDirectionIncoming,
			State: sqlite.MessageStateActive, Body: "first message",
			OccurredAtMS: nowMS - 2000, CreatedAtMS: nowMS - 2000, UpdatedAtMS: nowMS - 2000,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(orig): %v", err)
	}
	if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "v2-wa-colliding-b", AccountID: whatsappAccountID, ConversationID: waV2ID,
			RemoteMessageID: "remote-2", Direction: sqlite.MessageDirectionIncoming,
			State: sqlite.MessageStateActive, Body: "second message",
			OccurredAtMS: nowMS - 1000, CreatedAtMS: nowMS - 1000, UpdatedAtMS: nowMS - 1000,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(colliding-b): %v", err)
	}

	adapter := scripted.New(whatsappAccountID, bridge.PlatformWhatsApp)
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "wa-reply-sent-1", AcceptedAt: time.Now()})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service := newSubmitTestService(t, v2, registry, nil)
	if _, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: waLegacyID, Body: "replying to original",
		ReplyToID: "whatsapp:original", IdempotencyKey: "wa-collision-reply-1",
	}); err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop()}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(): %v", err)
	}
	projected, err := legacy.GetMessageByID("whatsapp:wa-reply-sent-1")
	if err != nil || projected == nil {
		t.Fatalf("projected reply = (%+v, %v), want present", projected, err)
	}
	if projected.ReplyToID != "whatsapp:original" {
		t.Fatalf("projected ReplyToID = %q, want %q (not colliding whatsapp:remote-1)", projected.ReplyToID, "whatsapp:original")
	}
	// Assert authoritative wire quote stanza persisted by projection BEFORE any live echo arrives.
	if stanzaA, foundA, err := legacy.GetWhatsAppReplyQuoteStanzaID("whatsapp:wa-reply-sent-1"); err != nil || !foundA || stanzaA != "remote-1" {
		t.Fatalf("projected reply A GetWhatsAppReplyQuoteStanzaID = (%q, %v, %v), want (%q, true, nil)", stanzaA, foundA, err, "remote-1")
	}

	// Project a reply to colliding Parent B ("whatsapp:remote-1", SourceID "remote-2")
	// WITHOUT injecting any echo: projection must persist local ReplyToID "whatsapp:remote-1"
	// AND authoritative wire quote stanza "remote-2".
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "wa-reply-to-b", AcceptedAt: time.Now()})
	if _, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: waLegacyID, Body: "replying to colliding parent B",
		ReplyToID: "whatsapp:remote-1", IdempotencyKey: "wa-collision-reply-to-b",
	}); err != nil {
		t.Fatalf("SubmitText(colliding parent B): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(colliding parent B): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(colliding parent B): %v", err)
	}
	projectedB, err := legacy.GetMessageByID("whatsapp:wa-reply-to-b")
	if err != nil || projectedB == nil || projectedB.ReplyToID != "whatsapp:remote-1" {
		t.Fatalf("projected reply B = (%+v, %v), want ReplyToID=%q", projectedB, err, "whatsapp:remote-1")
	}
	if stanzaB, foundB, err := legacy.GetWhatsAppReplyQuoteStanzaID("whatsapp:wa-reply-to-b"); err != nil || !foundB || stanzaB != "remote-2" {
		t.Fatalf("projected reply B GetWhatsAppReplyQuoteStanzaID = (%q, %v, %v), want (%q, true, nil)", stanzaB, foundB, err, "remote-2")
	}

	// Verify a subsequent live WhatsApp echo carrying "whatsapp:remote-1" preserves "whatsapp:original".
	if err := legacy.StoreWhatsAppEchoAndDeliveryEvidence(&db.Message{
		MessageID: "whatsapp:wa-reply-sent-1", ConversationID: waLegacyID,
		Body: "replying to original", TimestampMS: nowMS + 100,
		Status: "delivered", IsFromMe: true, ReplyToID: "whatsapp:remote-1",
		SourcePlatform: "whatsapp", SourceID: "wa-reply-sent-1",
	}); err != nil {
		t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidence(): %v", err)
	}
	afterEcho, err := legacy.GetMessageByID("whatsapp:wa-reply-sent-1")
	if err != nil || afterEcho == nil || afterEcho.ReplyToID != "whatsapp:original" {
		t.Fatalf("afterEcho ReplyToID = (%+v, %v), want %q", afterEcho, err, "whatsapp:original")
	}

	// Prefixed WhatsApp source_id case (matching cmd/r5_backend_it_test.go):
	// legacy message_id "whatsapp:wa-r5-lid" with SourceID "whatsapp:wa-r5-explicit-source"
	// must resolve to "whatsapp:wa-r5-lid" across both projection and live echo delivery.
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "whatsapp:wa-r5-lid", ConversationID: waLegacyID,
		Body: "prefixed source message", TimestampMS: nowMS - 500,
		Status: "delivered", SourcePlatform: "whatsapp", SourceID: "whatsapp:wa-r5-explicit-source",
	}); err != nil {
		t.Fatalf("UpsertMessage(wa-r5-lid): %v", err)
	}
	if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "v2-wa-prefixed-src", AccountID: whatsappAccountID, ConversationID: waV2ID,
			RemoteMessageID: "whatsapp:wa-r5-explicit-source", Direction: sqlite.MessageDirectionIncoming,
			State: sqlite.MessageStateActive, Body: "prefixed source message",
			OccurredAtMS: nowMS - 500, CreatedAtMS: nowMS - 500, UpdatedAtMS: nowMS - 500,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(wa-prefixed-src): %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "wa-reply-prefixed-1", AcceptedAt: time.Now()})
	if _, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: waLegacyID, Body: "replying to prefixed source",
		ReplyToID: "whatsapp:wa-r5-lid", IdempotencyKey: "wa-prefixed-src-reply-1",
	}); err != nil {
		t.Fatalf("SubmitText(prefixed source): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(prefixed source): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(prefixed source): %v", err)
	}
	projPrefixed, err := legacy.GetMessageByID("whatsapp:wa-reply-prefixed-1")
	if err != nil || projPrefixed == nil || projPrefixed.ReplyToID != "whatsapp:wa-r5-lid" {
		t.Fatalf("projected prefixed-source reply = (%+v, %v), want ReplyToID=%q", projPrefixed, err, "whatsapp:wa-r5-lid")
	}
	if stanzaP, foundP, err := legacy.GetWhatsAppReplyQuoteStanzaID("whatsapp:wa-reply-prefixed-1"); err != nil || !foundP || stanzaP != "wa-r5-explicit-source" {
		t.Fatalf("projected prefixed-source reply GetWhatsAppReplyQuoteStanzaID = (%q, %v, %v), want (%q, true, nil)", stanzaP, foundP, err, "wa-r5-explicit-source")
	}
	if err := legacy.StoreWhatsAppEchoAndDeliveryEvidence(&db.Message{
		MessageID: "whatsapp:wa-reply-prefixed-1", ConversationID: waLegacyID,
		Body: "replying to prefixed source", TimestampMS: nowMS + 200,
		Status: "delivered", IsFromMe: true, ReplyToID: "whatsapp:wa-r5-explicit-source",
		SourcePlatform: "whatsapp", SourceID: "wa-reply-prefixed-1",
	}); err != nil {
		t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidence(prefixed source): %v", err)
	}
	afterPrefixedEcho, err := legacy.GetMessageByID("whatsapp:wa-reply-prefixed-1")
	if err != nil || afterPrefixedEcho == nil || afterPrefixedEcho.ReplyToID != "whatsapp:wa-r5-lid" {
		t.Fatalf("afterPrefixedEcho ReplyToID = (%+v, %v), want %q", afterPrefixedEcho, err, "whatsapp:wa-r5-lid")
	}

	// Echo-first case with a brand-new message ID (no previously projected row):
	// proves resolveWhatsAppReplyToIDTx itself resolves prefixed source_id without
	// relying on existingVerifiedReplyToIDTx preserving an earlier projection.
	if err := legacy.StoreWhatsAppEchoAndDeliveryEvidence(&db.Message{
		MessageID: "whatsapp:wa-echo-first-prefixed-1", ConversationID: waLegacyID,
		Body: "echo-first prefixed reply", TimestampMS: nowMS + 300,
		Status: "delivered", IsFromMe: true, ReplyToID: "whatsapp:wa-r5-explicit-source",
		SourcePlatform: "whatsapp", SourceID: "wa-echo-first-prefixed-1",
	}); err != nil {
		t.Fatalf("StoreWhatsAppEchoAndDeliveryEvidence(echo-first): %v", err)
	}
	echoFirst, err := legacy.GetMessageByID("whatsapp:wa-echo-first-prefixed-1")
	if err != nil || echoFirst == nil || echoFirst.ReplyToID != "whatsapp:wa-r5-lid" {
		t.Fatalf("echo-first ReplyToID = (%+v, %v), want %q", echoFirst, err, "whatsapp:wa-r5-lid")
	}

	// Ingested bare WhatsApp quote followed by projector replay:
	// Simulate v2 ingest overwriting ReplyToRemoteID with bare stanza ID
	// "wa-r5-explicit-source" (as whatsappdecoder does) and replaying the
	// projector from cursor(0); projection must STILL resolve to "whatsapp:wa-r5-lid"
	// instead of overwriting with nonexistent "whatsapp:wa-r5-explicit-source".
	bareQuote := "wa-r5-explicit-source"
	if err := msgRepo.ImportMessage(context.Background(), sqlite.MessageProjection{
		Message: sqlite.Message{
			MessageID: "v2-wa-bare-quote-reply", AccountID: whatsappAccountID, ConversationID: waV2ID,
			RemoteMessageID: "wa-reply-prefixed-1", Direction: sqlite.MessageDirectionOutgoing,
			State: sqlite.MessageStateActive, Body: "replying to prefixed source",
			ReplyToRemoteID: &bareQuote, OccurredAtMS: nowMS + 250, CreatedAtMS: nowMS + 250, UpdatedAtMS: nowMS + 250,
		},
	}); err != nil {
		t.Fatalf("ImportMessage(bare quote overwrite): %v", err)
	}
	// Replay the actual confirmed outbox row through projectConfirmedSince with a
	// fresh cursor (simulating daemon restart after v2 ingest updated the row's
	// ReplyToRemoteID to the bare stanza ID "wa-r5-explicit-source").
	replayCursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &replayCursor); err != nil {
		t.Fatalf("projectConfirmedSince(bare quote replay): %v", err)
	}
	afterBareReplay, err := legacy.GetMessageByID("whatsapp:wa-reply-prefixed-1")
	if err != nil || afterBareReplay == nil || afterBareReplay.ReplyToID != "whatsapp:wa-r5-lid" {
		t.Fatalf("after bare-quote projector replay ReplyToID = (%+v, %v), want %q", afterBareReplay, err, "whatsapp:wa-r5-lid")
	}
}

func TestProjectorGoogleReplyQueuedBeforeParentReconcileResolvesToCanonicalTarget(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-reply-before-reconcile"
	v2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	nowMS := time.Now().UnixMilli()

	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID, Name: "Alice",
		Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS: nowMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: v2ID, IdentityID: alice.IdentityID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(): %v", err)
	}

	clock := &projectorTestClock{now: time.UnixMilli(nowMS)}
	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service, err := messaging.NewMessageService(v2, registry, nil, clock, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	// 1. Submit & confirm parent with temporary request ID and project tmp_v2_<reqID>.
	parentSub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "parent msg", IdempotencyKey: "parent-before-reconcile",
	})
	if err != nil {
		t.Fatalf("SubmitText(parent): %v", err)
	}
	parentQueued, err := outbox.FindByID(context.Background(), parentSub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(parent): %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: parentQueued.TransportRequestID, AcceptedAt: clock.Now(), EchoExpected: true,
	})
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(parent): %v", err)
	}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop(), Now: clock.Now}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(parent): %v", err)
	}
	tmpParentID := db.GoogleV2PlaceholderID(parentQueued.TransportRequestID)

	// 2. Queue reply targeting tmp_v2_<reqID> BEFORE parent reconciles to permanent ID.
	replySub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "reply queued before parent reconcile",
		ReplyToID: tmpParentID, IdempotencyKey: "reply-before-reconcile",
	})
	if err != nil {
		t.Fatalf("SubmitText(reply): %v", err)
	}
	replyQueued, err := outbox.FindByID(context.Background(), replySub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(reply): %v", err)
	}

	// 2b. Dispatching BEFORE parent reconciles must defer the adopted Google reply
	// (never sending the provisional transport request ID into Google's quote payload).
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(while provisional): %v", err)
	}
	if reqs := adapter.TextRequests(); len(reqs) != 1 {
		t.Fatalf("transport received %d requests while parent provisional (%+v), want 1 (parent only; reply must defer)", len(reqs), reqs)
	}
	deferredReply, err := outbox.FindByID(context.Background(), replySub.OutboxID)
	if err != nil || deferredReply.State != sqlite.OutboxNotDispatched {
		t.Fatalf("reply outbox while parent provisional = (%+v, %v), want not_dispatched", deferredReply, err)
	}

	// 3. Reconcile parent to permanent Google ID in both legacy and v2 outbox BEFORE retrying reply.
	const parentCanonID = "gm-parent-reconciled-perm"
	if err := legacy.DeleteMessageByID(tmpParentID); err != nil {
		t.Fatalf("DeleteMessageByID(tmpParentID): %v", err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: parentCanonID, ConversationID: legacyID, Body: "parent msg",
		TimestampMS: nowMS + 500, Status: "OUTGOING_DELIVERED", IsFromMe: true, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertMessage(parentCanonID): %v", err)
	}
	if _, err := outbox.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
		AccountID: googleAccountID, TransportRequestID: parentQueued.TransportRequestID, ResultRemoteID: parentCanonID,
	}); err != nil {
		t.Fatalf("ReconcileConfirm(parent): %v", err)
	}

	// 4. Advance clock past retry delay, dispatch & project the queued reply;
	// verify BOTH the outgoing transport quote ID AND legacy ReplyToID resolve to parentCanonID.
	clock.now = clock.now.Add(15 * time.Second)
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: replyQueued.TransportRequestID, AcceptedAt: clock.Now(), EchoExpected: true,
	})
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(reply): %v", err)
	}
	reqs := adapter.TextRequests()
	if len(reqs) != 2 || reqs[1].ReplyTo == nil || reqs[1].ReplyTo.RemoteID != parentCanonID {
		t.Fatalf("dispatched reply request = %+v, want ReplyTo.RemoteID=%q (not provisional %q)",
			reqs, parentCanonID, parentQueued.TransportRequestID)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(reply): %v", err)
	}
	projectedReply, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(replyQueued.TransportRequestID))
	if err != nil || projectedReply == nil {
		t.Fatalf("projected reply = (%+v, %v), want present", projectedReply, err)
	}
	if projectedReply.ReplyToID != parentCanonID {
		t.Fatalf("projected reply ReplyToID = %q, want reconciled %q (not bare request ID %q)",
			projectedReply.ReplyToID, parentCanonID, parentQueued.TransportRequestID)
	}
	if target, err := legacy.GetMessageByID(projectedReply.ReplyToID); err != nil || target == nil || target.ConversationID != legacyID {
		t.Fatalf("projected reply target %q = (%+v, %v), want existing message in %q", projectedReply.ReplyToID, target, err, legacyID)
	}

	// 5. Concurrent race subcase: parent2 reconciles in v2 outbox (allowing reply2
	// to dispatch cleanly with permanent parent2CanonID) while legacy STILL holds
	// tmpParent2ID (so resolveLegacyReplyID picks tmpParent2ID). Then legacy
	// reconciliation runs inside beforeProjectLegacyWrite right before
	// ProjectGoogleV2OutgoingMessageWithGuard opens its write tx; the in-tx
	// alias recheck must rewrite ReplyToID from deleted tmpParent2ID to parent2CanonID.
	parent2Sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "parent 2 msg", IdempotencyKey: "parent2-race-reconcile",
	})
	if err != nil {
		t.Fatalf("SubmitText(parent2): %v", err)
	}
	parent2Queued, err := outbox.FindByID(context.Background(), parent2Sub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(parent2): %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: parent2Queued.TransportRequestID, AcceptedAt: clock.Now(), EchoExpected: true,
	})
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(parent2): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(parent2): %v", err)
	}
	tmpParent2ID := db.GoogleV2PlaceholderID(parent2Queued.TransportRequestID)

	reply2Sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "reply 2 concurrent parent reconcile",
		ReplyToID: tmpParent2ID, IdempotencyKey: "reply2-race-reconcile",
	})
	if err != nil {
		t.Fatalf("SubmitText(reply2): %v", err)
	}
	reply2Queued, err := outbox.FindByID(context.Background(), reply2Sub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(reply2): %v", err)
	}
	const parent2CanonID = "gm-parent2-race-reconciled"
	// Reconcile parent2 in v2 outbox FIRST while legacy still holds tmpParent2ID.
	if _, err := outbox.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
		AccountID: googleAccountID, TransportRequestID: parent2Queued.TransportRequestID, ResultRemoteID: parent2CanonID,
	}); err != nil {
		t.Fatalf("ReconcileConfirm(parent2): %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: reply2Queued.TransportRequestID, AcceptedAt: clock.Now(), EchoExpected: true,
	})
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(reply2): %v", err)
	}
	reqs = adapter.TextRequests()
	if len(reqs) != 4 || reqs[3].ReplyTo == nil || reqs[3].ReplyTo.RemoteID != parent2CanonID {
		t.Fatalf("dispatched reply2 request = %+v, want ReplyTo.RemoteID=%q", reqs, parent2CanonID)
	}

	var raceErr error
	beforeProjectLegacyWrite = func(outboxID, _ string) {
		if outboxID != reply2Sub.OutboxID {
			return
		}
		if err := legacy.UpsertMessage(&db.Message{
			MessageID: parent2CanonID, ConversationID: legacyID, Body: "parent 2 msg",
			TimestampMS: nowMS + 900, Status: "OUTGOING_DELIVERED", IsFromMe: true, SourcePlatform: "sms",
		}); err != nil {
			raceErr = err
			return
		}
		if err := legacy.EnsureOutgoingTmpAliasEchoed(tmpParent2ID, parent2CanonID); err != nil {
			raceErr = err
			return
		}
		if err := legacy.DeleteMessageByID(tmpParent2ID); err != nil {
			raceErr = err
		}
	}
	t.Cleanup(func() { beforeProjectLegacyWrite = nil })

	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(reply2 race): %v", err)
	}
	beforeProjectLegacyWrite = nil
	if raceErr != nil {
		t.Fatalf("beforeProjectLegacyWrite race setup failed: %v", raceErr)
	}
	projectedReply2, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(reply2Queued.TransportRequestID))
	if err != nil || projectedReply2 == nil {
		t.Fatalf("projected reply2 = (%+v, %v), want present", projectedReply2, err)
	}
	if projectedReply2.ReplyToID != parent2CanonID {
		t.Fatalf("projected reply2 ReplyToID = %q, want in-tx reconciled %q (not deleted %q)",
			projectedReply2.ReplyToID, parent2CanonID, tmpParent2ID)
	}
	if target, err := legacy.GetMessageByID(projectedReply2.ReplyToID); err != nil || target == nil || target.ConversationID != legacyID {
		t.Fatalf("projected reply2 target %q = (%+v, %v), want existing message in %q", projectedReply2.ReplyToID, target, err, legacyID)
	}

	// 6. Reversed ordering: v2 reconciles parent3 to permanent parent3CanonID
	// BEFORE reply3 is submitted, while legacy STILL holds tmpParent3ID (canonical
	// legacy row has not arrived yet). Submission stores parent3CanonID and quotes
	// it on transport; projection must resolve parent3CanonID back to existing
	// tmpParent3ID so the reply links to a present legacy message.
	parent3Sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "parent 3 msg", IdempotencyKey: "parent3-v2-before-submit",
	})
	if err != nil {
		t.Fatalf("SubmitText(parent3): %v", err)
	}
	parent3Queued, err := outbox.FindByID(context.Background(), parent3Sub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(parent3): %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: parent3Queued.TransportRequestID, AcceptedAt: clock.Now(), EchoExpected: true,
	})
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(parent3): %v", err)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(parent3): %v", err)
	}
	tmpParent3ID := db.GoogleV2PlaceholderID(parent3Queued.TransportRequestID)

	// Reconcile parent3 in v2 ONLY (legacy still holds tmpParent3ID, NOT parent3CanonID).
	const parent3CanonID = "gm-parent3-reconciled-in-v2-only"
	if _, err := outbox.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
		AccountID: googleAccountID, TransportRequestID: parent3Queued.TransportRequestID, ResultRemoteID: parent3CanonID,
	}); err != nil {
		t.Fatalf("ReconcileConfirm(parent3): %v", err)
	}

	reply3Sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "reply 3 after v2 reconcile before legacy echo",
		ReplyToID: tmpParent3ID, IdempotencyKey: "reply3-v2-before-submit",
	})
	if err != nil {
		t.Fatalf("SubmitText(reply3): %v", err)
	}
	reply3Queued, err := outbox.FindByID(context.Background(), reply3Sub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(reply3): %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: reply3Queued.TransportRequestID, AcceptedAt: clock.Now(), EchoExpected: true,
	})
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(reply3): %v", err)
	}
	reqs = adapter.TextRequests()
	if len(reqs) != 6 || reqs[5].ReplyTo == nil || reqs[5].ReplyTo.RemoteID != parent3CanonID {
		t.Fatalf("dispatched reply3 request = %+v, want ReplyTo.RemoteID=%q", reqs, parent3CanonID)
	}
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(reply3): %v", err)
	}
	projectedReply3, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(reply3Queued.TransportRequestID))
	if err != nil || projectedReply3 == nil {
		t.Fatalf("projected reply3 = (%+v, %v), want present", projectedReply3, err)
	}
	if projectedReply3.ReplyToID != tmpParent3ID {
		t.Fatalf("projected reply3 ReplyToID = %q, want existing legacy placeholder %q (canonical %q not in legacy yet)",
			projectedReply3.ReplyToID, tmpParent3ID, parent3CanonID)
	}
	if target, err := legacy.GetMessageByID(projectedReply3.ReplyToID); err != nil || target == nil || target.ConversationID != legacyID {
		t.Fatalf("projected reply3 target %q = (%+v, %v), want existing message in %q", projectedReply3.ReplyToID, target, err, legacyID)
	}
}

func TestGoogleProvisionalReplyExpiresAndRejectsTextAndCaptionedMedia(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-provisional-expiry"
	v2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	nowMS := time.Now().UnixMilli()
	clock := &projectorTestClock{now: time.UnixMilli(nowMS)}

	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID, Name: "Alice",
		Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
		LastMessageTS: nowMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Alice",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: v2ID, IdentityID: alice.IdentityID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
	}}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(): %v", err)
	}

	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true, MediaSend: true}}
	service, err := messaging.NewMessageService(v2, registry, blobs, clock, messaging.CryptoIDSource{})
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, clock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	// 1. Confirm parent provisionally (never reconciled) and project its tmp_v2_ placeholder.
	parentSub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "parent never reconciles", IdempotencyKey: "parent-never-reconciles",
	})
	if err != nil {
		t.Fatalf("SubmitText(parent): %v", err)
	}
	parentQueued, err := outbox.FindByID(context.Background(), parentSub.OutboxID)
	if err != nil {
		t.Fatalf("FindByID(parent): %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: parentQueued.TransportRequestID, AcceptedAt: clock.Now(), EchoExpected: true,
	})
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(parent): %v", err)
	}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop(), Now: clock.Now}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(parent): %v", err)
	}
	tmpParentID := db.GoogleV2PlaceholderID(parentQueued.TransportRequestID)

	// 2. Queue both a text reply and a captioned media reply against tmp_v2_.
	textReplySub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "text reply to unreconciled parent",
		ReplyToID: tmpParentID, IdempotencyKey: "text-reply-expiry",
	})
	if err != nil {
		t.Fatalf("SubmitText(reply): %v", err)
	}
	mediaReplySub, err := SubmitMedia(context.Background(), deps, MediaInput{
		ConversationID: legacyID, Caption: "captioned media reply to unreconciled parent",
		ReplyToID: tmpParentID, IdempotencyKey: "media-reply-expiry",
		Filename: "photo.jpg", MIME: "image/jpeg", Content: bytes.NewReader([]byte("jpeg-bytes")),
	})
	if err != nil {
		t.Fatalf("SubmitMedia(reply): %v", err)
	}

	// 3. Before EchoMaxLag expires, both replies defer cleanly without calling transport.
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(within window): %v", err)
	}
	for name, outboxID := range map[string]string{"text": textReplySub.OutboxID, "media": mediaReplySub.OutboxID} {
		row, err := outbox.FindByID(context.Background(), outboxID)
		if err != nil || row.State != sqlite.OutboxNotDispatched {
			t.Fatalf("%s reply within window = (%+v, %v), want not_dispatched", name, row, err)
		}
	}

	// 4. Advance clock past sqlite.EchoMaxLag: both text and captioned media replies
	// must be rejected cleanly with reply_target_unreconciled and zero transport calls.
	clock.now = clock.now.Add(sqlite.EchoMaxLag + 5*time.Second)
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(past window): %v", err)
	}
	for name, outboxID := range map[string]string{"text": textReplySub.OutboxID, "media": mediaReplySub.OutboxID} {
		row, err := outbox.FindByID(context.Background(), outboxID)
		if err != nil || row.State != sqlite.OutboxRejected || row.ErrorCode == nil || *row.ErrorCode != "reply_target_unreconciled" {
			t.Fatalf("%s reply past window = (%+v, %v), want rejected (reply_target_unreconciled)", name, row, err)
		}
	}
	if reqs := adapter.TextRequests(); len(reqs) != 1 {
		t.Fatalf("text transport requests = %d, want 1 (parent only)", len(reqs))
	}
	if reqs := adapter.MediaRequests(); len(reqs) != 0 {
		t.Fatalf("media transport requests = %d, want 0", len(reqs))
	}
}

func TestProjectorSignalPrefixedReplyPreservesValidLegacyTarget(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const sigLegacyID = "signal:+15550007777"
	sigV2ID := v2keys.DeriveID("conversation", signalAccountID, sigLegacyID)
	nowMS := time.Now().UnixMilli()

	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: sigLegacyID, Name: "Signal Peer",
		Participants:  `[{"name":"Signal Peer","number":"+15550007777"}]`,
		LastMessageTS: nowMS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: signalAccountID, BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertAccount(): %v", err)
	}
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: "signal-self-prefixed", AccountID: signalAccountID,
		Kind: "e164", CanonicalValue: "+15550009999", RawValue: "+15550009999",
		DisplayName: "Me", IsSelf: true, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(self): %v", err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: sigV2ID, AccountID: signalAccountID, RemoteConversationID: sigLegacyID,
		Kind: sqlite.ConversationKindDirect, Title: "Signal Peer",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	// Legacy message has prefixed message_id "signal:1700000009999" and bare source_id "1700000009999",
	// while mirrorReplyTarget stores the prefixed remote ID "signal:1700000009999".
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "signal:1700000009999", ConversationID: sigLegacyID,
		SenderName: "Signal Peer", SenderNumber: "+15550007777",
		Body: "quoted signal msg", TimestampMS: 1700000009999,
		Status: "delivered", SourcePlatform: "signal", SourceID: "1700000009999",
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}

	adapter := scripted.New(signalAccountID, bridge.PlatformSignal)
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "1700000010000", AcceptedAt: time.Now()})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service := newSubmitTestService(t, v2, registry, nil)
	if _, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: sigLegacyID, Body: "signal prefixed reply",
		ReplyToID: "signal:1700000009999", IdempotencyKey: "sig-prefixed-reply-1",
	}); err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop()}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(): %v", err)
	}
	projected, err := legacy.GetMessageByID("signal:1700000010000")
	if err != nil || projected == nil {
		t.Fatalf("projected signal reply = (%+v, %v), want present", projected, err)
	}
	if projected.ReplyToID != "signal:1700000009999" {
		t.Fatalf("projected signal ReplyToID = %q, want %q", projected.ReplyToID, "signal:1700000009999")
	}
}

func TestProjectorDeferredRoundRobinRecoversAcrossMultiScanDelayTiesAndHealthyRows(t *testing.T) {
	prevBudget := projectorMaxDeferredPerScan
	projectorMaxDeferredPerScan = 2
	t.Cleanup(func() { projectorMaxDeferredPerScan = prevBudget })

	legacy, v2 := openMigratedTestStores(t)
	nowMS := time.Now().UnixMilli()
	// Seed 5 adopted Google threads: 4 deferred (A, B, C, D) sharing tied
	// timestamps at a fixed clock alongside 1 healthy thread, using a
	// deterministic IDSource so queue order is 100% deterministic. This verifies:
	// (1) exact per-scan budget=2 round-robin rotation across tied timestamps,
	// (2) a nil-error scan when all budgeted retries succeed while blocked rows
	//     remain queued,
	// (3) multi-scan delayed recovery never forgets deferred items, and
	// (4) every healthy/recovered confirmation publishes exactly once.
	threads := []struct {
		legacyID string
		name     string
		phone    string
		remoteID string
		healthy  bool
	}{
		{legacyID: "google-rr-a", name: "RRA", phone: "+15550010001", remoteID: "gm-rr-a", healthy: false},
		{legacyID: "google-rr-healthy", name: "RRHealthy", phone: "+15550010002", remoteID: "gm-rr-h", healthy: true},
		{legacyID: "google-rr-b", name: "RRB", phone: "+15550010003", remoteID: "gm-rr-b", healthy: false},
		{legacyID: "google-rr-c", name: "RRC", phone: "+15550010004", remoteID: "gm-rr-c", healthy: false},
		{legacyID: "google-rr-d", name: "RRD", phone: "+15550010005", remoteID: "gm-rr-d", healthy: false},
	}
	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	fixedClock := &projectorTestClock{now: time.UnixMilli(nowMS)}
	for _, th := range threads {
		v2ID := v2keys.DeriveID("conversation", googleAccountID, th.legacyID)
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name,
			Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, th.name, th.phone),
			LastMessageTS: nowMS, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(%s): %v", th.legacyID, err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: th.legacyID,
			Kind: sqlite.ConversationKindDirect, Title: th.name,
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(%s): %v", th.legacyID, err)
		}
		idKey := "id-" + th.legacyID
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: idKey, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: th.phone, RawValue: th.phone, DisplayName: th.name,
			MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("v2.UpsertIdentity(%s): %v", th.legacyID, err)
		}
		if err := v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{{
			AccountID: googleAccountID, ConversationID: v2ID, IdentityID: idKey,
			Role: sqlite.ParticipantRoleMember, DisplayName: th.name, IsActive: true,
		}}); err != nil {
			t.Fatalf("v2.ReplaceConversationParticipants(%s): %v", th.legacyID, err)
		}
		adapter.EnqueueTextResult(bridge.SendResult{
			RemoteMessageID: th.remoteID, AcceptedAt: fixedClock.Now(), EchoExpected: true,
		})
	}
	seq := 0
	detIDs := messaging.IDSourceFunc(func() (string, error) {
		seq++
		return fmt.Sprintf("rr-id-%04d", seq), nil
	})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service, err := messaging.NewMessageService(v2, registry, nil, fixedClock, detIDs)
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	subs := make([]messaging.Submission, 0, len(threads))
	for _, th := range threads {
		// Do not advance fixedClock so all 5 confirmations share identical UpdatedAtMS.
		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: th.legacyID,
			Body:           "rr body " + th.legacyID,
			IdempotencyKey: "rr-key-" + th.legacyID,
		})
		if err != nil {
			t.Fatalf("SubmitText(%s): %v", th.legacyID, err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(%s): %v", th.legacyID, err)
		}
		subs = append(subs, sub)
	}
	for _, th := range threads {
		if th.healthy {
			continue
		}
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name, Participants: `[]`,
			LastMessageTS: nowMS + 1000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("clear roster(%s): %v", th.legacyID, err)
		}
	}

	outbox, err := sqlite.NewOutboxRepository(v2, fixedClock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	rows := make([]sqlite.OutboxItem, len(subs))
	for i, s := range subs {
		r, err := outbox.FindByID(context.Background(), s.OutboxID)
		if err != nil {
			t.Fatalf("FindByID(%d): %v", i, err)
		}
		rows[i] = r
	}
	idA, idB, idC, idD := rows[0].OutboxID, rows[2].OutboxID, rows[3].OutboxID, rows[4].OutboxID
	if !(idA < idB && idB < idC && idC < idD) {
		t.Fatalf("expected strictly ascending deterministic outbox IDs, got %q, %q, %q, %q", idA, idB, idC, idD)
	}
	if rows[0].UpdatedAtMS != rows[2].UpdatedAtMS || rows[2].UpdatedAtMS != rows[3].UpdatedAtMS || rows[3].UpdatedAtMS != rows[4].UpdatedAtMS {
		t.Fatalf("expected tied timestamps across deferred rows, got %d, %d, %d, %d",
			rows[0].UpdatedAtMS, rows[2].UpdatedAtMS, rows[3].UpdatedAtMS, rows[4].UpdatedAtMS)
	}

	events := &projectorTestEvents{}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop(), Now: fixedClock.Now}
	cursor := newProjectorCursor(0)

	// Scan 1: healthy row projects once; A, B, C, D defer in deterministic order.
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 1 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{idA, idB, idC, idD}) {
		t.Fatalf("scan 1 deferredOrder = %v, want [%s %s %s %s]", cursor.deferredOrder, idA, idB, idC, idD)
	}

	// Scan 2 (budget=2): retries A and B, rotating queue to [C, D, A, B].
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 2 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{idC, idD, idA, idB}) {
		t.Fatalf("scan 2 deferredOrder = %v, want [%s %s %s %s]", cursor.deferredOrder, idC, idD, idA, idB)
	}

	// Scan 3 (budget=2): retries C and D, rotating queue back to [A, B, C, D].
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 3 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{idA, idB, idC, idD}) {
		t.Fatalf("scan 3 deferredOrder = %v, want [%s %s %s %s]", cursor.deferredOrder, idA, idB, idC, idD)
	}

	// Restore A (0), B (2), and D (4) while leaving C (3) blocked.
	for _, idx := range []int{0, 2, 4} {
		th := threads[idx]
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name,
			Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, th.name, th.phone),
			LastMessageTS: nowMS + 2000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("restore roster(%s): %v", th.legacyID, err)
		}
	}

	// Scan 4 (budget=2, queue [A, B, C, D]): retries ONLY A and B; both succeed,
	// so the scan returns nil while C and D remain queued (proving budget=2 is enforced).
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("scan 4 error = %v, want nil (budgeted retries A & B both succeeded)", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{idC, idD}) {
		t.Fatalf("scan 4 deferredOrder = %v, want [%s %s]", cursor.deferredOrder, idC, idD)
	}
	if msgD, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(rows[4].TransportRequestID)); err != nil || msgD != nil {
		t.Fatalf("scan 4 projected D prematurely (bypassed budget=2): (%+v, %v)", msgD, err)
	}

	// Scan 5 (budget=2, queue [C, D]): retries C (fails) and D (succeeds);
	// returns errProjectionTargetUnverifiable with only C remaining queued.
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 5 error = %v, want errProjectionTargetUnverifiable (C still blocked)", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{idC}) || len(cursor.deferred) != 1 {
		t.Fatalf("scan 5 deferredOrder = %v (len=%d), want [%s]", cursor.deferredOrder, len(cursor.deferred), idC)
	}
	for _, idx := range []int{0, 1, 2, 4} {
		msg, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(rows[idx].TransportRequestID))
		if err != nil || msg == nil || msg.ConversationID != threads[idx].legacyID {
			t.Fatalf("row %d (%s) = (%+v, %v), want projected", idx, threads[idx].legacyID, msg, err)
		}
	}

	// Verify exact publication counts: healthy, A, B, and D each published EXACTLY once,
	// never republished across subsequent round-robin scans.
	pubCounts := map[string]int{}
	for _, cid := range events.conversationIDs {
		pubCounts[cid]++
	}
	for _, idx := range []int{0, 1, 2, 4} {
		if pubCounts[threads[idx].legacyID] != 1 {
			t.Fatalf("publish count for %q = %d, want exactly 1 (events=%v)", threads[idx].legacyID, pubCounts[threads[idx].legacyID], events.conversationIDs)
		}
	}
	if pubCounts[threads[3].legacyID] != 0 {
		t.Fatalf("blocked thread %q publish count = %d, want 0", threads[3].legacyID, pubCounts[threads[3].legacyID])
	}
}

func TestProjectorEchoEnrichmentDuringDeferralProjectsFreshRowOnce(t *testing.T) {
	prevBudget := projectorMaxDeferredPerScan
	projectorMaxDeferredPerScan = 2
	t.Cleanup(func() { projectorMaxDeferredPerScan = prevBudget })

	legacy, v2 := openMigratedTestStores(t)
	startMS := time.Now().UnixMilli()
	fixedClock := &projectorTestClock{now: time.UnixMilli(startMS)}

	threads := []struct {
		legacyID   string
		name       string
		phone      string
		enrichedID string
	}{
		{legacyID: "google-enrich-a", name: "EnrichA", phone: "+15550020001", enrichedID: "gm-enriched-a"},
		{legacyID: "google-enrich-b", name: "EnrichB", phone: "+15550020002", enrichedID: ""},
		{legacyID: "google-enrich-c", name: "EnrichC", phone: "+15550020003", enrichedID: "gm-enriched-c"},
	}
	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	for _, th := range threads {
		v2ID := v2keys.DeriveID("conversation", googleAccountID, th.legacyID)
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name,
			Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, th.name, th.phone),
			LastMessageTS: startMS, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(%s): %v", th.legacyID, err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: th.legacyID,
			Kind: sqlite.ConversationKindDirect, Title: th.name,
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: startMS, UpdatedAtMS: startMS,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(%s): %v", th.legacyID, err)
		}
		idKey := "id-" + th.legacyID
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: idKey, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: th.phone, RawValue: th.phone, DisplayName: th.name,
			MetadataJSON: "{}", CreatedAtMS: startMS, UpdatedAtMS: startMS,
		}); err != nil {
			t.Fatalf("v2.UpsertIdentity(%s): %v", th.legacyID, err)
		}
		if err := v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{{
			AccountID: googleAccountID, ConversationID: v2ID, IdentityID: idKey,
			Role: sqlite.ParticipantRoleMember, DisplayName: th.name, IsActive: true,
		}}); err != nil {
			t.Fatalf("v2.ReplaceConversationParticipants(%s): %v", th.legacyID, err)
		}
	}

	seq := 0
	detIDs := messaging.IDSourceFunc(func() (string, error) {
		seq++
		return fmt.Sprintf("enrich-id-%04d", seq), nil
	})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service, err := messaging.NewMessageService(v2, registry, nil, fixedClock, detIDs)
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, fixedClock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	rows := make([]sqlite.OutboxItem, len(threads))
	for i, th := range threads {
		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: th.legacyID,
			Body:           "enrich body " + th.legacyID,
			IdempotencyKey: "enrich-key-" + th.legacyID,
		})
		if err != nil {
			t.Fatalf("SubmitText(%s): %v", th.legacyID, err)
		}
		queued, err := outbox.FindByID(context.Background(), sub.OutboxID)
		if err != nil {
			t.Fatalf("FindByID(%s): %v", th.legacyID, err)
		}
		// Google text acceptance initially confirms with result_remote_id == transport_request_id.
		adapter.EnqueueTextResult(bridge.SendResult{
			RemoteMessageID: queued.TransportRequestID, AcceptedAt: fixedClock.Now(), EchoExpected: true,
		})
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(%s): %v", th.legacyID, err)
		}
		confirmed, err := outbox.FindByID(context.Background(), sub.OutboxID)
		if err != nil {
			t.Fatalf("FindByID confirmed(%s): %v", th.legacyID, err)
		}
		rows[i] = confirmed
	}
	// Clear rosters on all 3 threads so [A, B, C] defer on scan 1.
	for _, th := range threads {
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name, Participants: `[]`,
			LastMessageTS: startMS + 100, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("clear roster(%s): %v", th.legacyID, err)
		}
	}

	events := &projectorTestEvents{}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop(), Now: fixedClock.Now}
	cursor := newProjectorCursor(0)

	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 1 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{rows[0].OutboxID, rows[1].OutboxID, rows[2].OutboxID}) {
		t.Fatalf("scan 1 deferredOrder = %v, want [A B C]", cursor.deferredOrder)
	}

	// Advance clock by 5s and enrich BOTH A (in-budget on scan 2) and C (out-of-budget on scan 2).
	enrichedTS := startMS + 5_000
	fixedClock.now = time.UnixMilli(enrichedTS)
	for _, idx := range []int{0, 2} {
		outcome, err := outbox.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
			AccountID:          googleAccountID,
			TransportRequestID: rows[idx].TransportRequestID,
			ResultRemoteID:     threads[idx].enrichedID,
		})
		if err != nil || outcome != sqlite.ReconcileOutcomeEnriched {
			t.Fatalf("ReconcileConfirm(%s) = (%q, %v), want %q", threads[idx].legacyID, outcome, err, sqlite.ReconcileOutcomeEnriched)
		}
		// Restore rosters for A and C while keeping B blocked.
		th := threads[idx]
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name,
			Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, th.name, th.phone),
			LastMessageTS: enrichedTS, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("restore roster(%s): %v", th.legacyID, err)
		}
	}

	// Scan 2 (budget=2, queue [A, B, C]):
	// - A is in-budget and enriched: must project ONCE with enrichedTS (never twice in the same scan).
	// - B is in-budget and still blocked.
	// - C is out-of-budget and enriched: must refresh in cursor.deferred without bypassing budget.
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 2 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{rows[2].OutboxID, rows[1].OutboxID}) {
		t.Fatalf("scan 2 deferredOrder = %v, want [C B]", cursor.deferredOrder)
	}
	if msgC, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(rows[2].TransportRequestID)); err != nil || msgC != nil {
		t.Fatalf("scan 2 projected out-of-budget C prematurely: (%+v, %v)", msgC, err)
	}

	// Scan 3 (budget=2, queue [C, B]): C projects with enrichedTS; B remains blocked.
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 3 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if !reflect.DeepEqual(cursor.deferredOrder, []string{rows[1].OutboxID}) {
		t.Fatalf("scan 3 deferredOrder = %v, want [B]", cursor.deferredOrder)
	}

	// Scan 4: verify neither A nor C replays, reverts timestamp, or republishes.
	if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("scan 4 error = %v, want errProjectionTargetUnverifiable", err)
	}

	pubCounts := map[string]int{}
	for _, cid := range events.conversationIDs {
		pubCounts[cid]++
	}
	for _, idx := range []int{0, 2} {
		phID := db.GoogleV2PlaceholderID(rows[idx].TransportRequestID)
		msg, err := legacy.GetMessageByID(phID)
		if err != nil || msg == nil {
			t.Fatalf("placeholder %q = (%+v, %v), want present", phID, msg, err)
		}
		if msg.TimestampMS != enrichedTS {
			t.Fatalf("%s placeholder TimestampMS = %d, want enriched %d (stale copy reverted it)", threads[idx].legacyID, msg.TimestampMS, enrichedTS)
		}
		if pubCounts[threads[idx].legacyID] != 1 {
			t.Fatalf("publish count for %q = %d, want exactly 1 (events=%v)", threads[idx].legacyID, pubCounts[threads[idx].legacyID], events.conversationIDs)
		}
	}
}

func TestProjectorStartupRepairRetainsOnlyUnresolvedCandidatesAndBoundsRetries(t *testing.T) {
	prevBudget := projectorMaxDeferredPerScan
	projectorMaxDeferredPerScan = 2
	t.Cleanup(func() { projectorMaxDeferredPerScan = prevBudget })

	legacy, v2 := openMigratedTestStores(t)
	now := time.Now()
	oldTime := now.Add(-48 * time.Hour)
	oldMS := oldTime.UnixMilli()
	oldClock := &projectorTestClock{now: oldTime}

	// Seed 2 unrelated historical OUTGOING_SENT rows that have no V2 outbox entries.
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: "google-hist-conv", Name: "Historical",
		Participants:  `[{"name":"Hist","number":"+15550039999"}]`,
		LastMessageTS: oldMS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation(hist): %v", err)
	}
	for _, histID := range []string{"hist-outgoing-1", "hist-outgoing-2"} {
		if err := legacy.UpsertMessage(&db.Message{
			MessageID: histID, ConversationID: "google-hist-conv",
			Body: "historical sms", TimestampMS: oldMS - 10_000,
			IsFromMe: true, Status: "OUTGOING_SENT", SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("UpsertMessage(%s): %v", histID, err)
		}
	}

	// Seed 3 48h-old V2 bare placeholders (beyond the 24h projectorReplayWindow).
	threads := []struct {
		legacyID string
		name     string
		phone    string
		remoteID string
	}{
		{legacyID: "google-sr-1", name: "SR1", phone: "+15550030001", remoteID: "gm-sr-1"},
		{legacyID: "google-sr-2", name: "SR2", phone: "+15550030002", remoteID: "gm-sr-2"},
		{legacyID: "google-sr-3", name: "SR3", phone: "+15550030003", remoteID: "gm-sr-3"},
	}
	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	for _, th := range threads {
		v2ID := v2keys.DeriveID("conversation", googleAccountID, th.legacyID)
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name,
			Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, th.name, th.phone),
			LastMessageTS: oldMS, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(%s): %v", th.legacyID, err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: th.legacyID,
			Kind: sqlite.ConversationKindDirect, Title: th.name,
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: oldMS, UpdatedAtMS: oldMS,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(%s): %v", th.legacyID, err)
		}
		idKey := "id-" + th.legacyID
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: idKey, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: th.phone, RawValue: th.phone, DisplayName: th.name,
			MetadataJSON: "{}", CreatedAtMS: oldMS, UpdatedAtMS: oldMS,
		}); err != nil {
			t.Fatalf("v2.UpsertIdentity(%s): %v", th.legacyID, err)
		}
		if err := v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{{
			AccountID: googleAccountID, ConversationID: v2ID, IdentityID: idKey,
			Role: sqlite.ParticipantRoleMember, DisplayName: th.name, IsActive: true,
		}}); err != nil {
			t.Fatalf("v2.ReplaceConversationParticipants(%s): %v", th.legacyID, err)
		}
		adapter.EnqueueTextResult(bridge.SendResult{
			RemoteMessageID: th.remoteID, AcceptedAt: oldTime, EchoExpected: true,
		})
	}
	seq := 0
	detIDs := messaging.IDSourceFunc(func() (string, error) {
		seq++
		return fmt.Sprintf("sr-id-%04d", seq), nil
	})
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service, err := messaging.NewMessageService(v2, registry, nil, oldClock, detIDs)
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, oldClock.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	reqIDs := make([]string, len(threads))
	for i, th := range threads {
		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: th.legacyID,
			Body:           "startup repair " + th.legacyID,
			IdempotencyKey: "sr-key-" + th.legacyID,
		})
		if err != nil {
			t.Fatalf("SubmitText(%s): %v", th.legacyID, err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(%s): %v", th.legacyID, err)
		}
		item, err := outbox.FindByID(context.Background(), sub.OutboxID)
		if err != nil {
			t.Fatalf("FindByID(%s): %v", th.legacyID, err)
		}
		reqIDs[i] = item.TransportRequestID
		// Seed pre-upgrade bare placeholder at 48h ago and clear roster to force deferral.
		if err := legacy.UpsertMessage(&db.Message{
			MessageID: item.TransportRequestID, ConversationID: th.legacyID,
			Body: "startup repair " + th.legacyID, TimestampMS: oldMS + int64(i),
			IsFromMe: true, Status: "OUTGOING_SENDING", SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("seed bare(%s): %v", th.legacyID, err)
		}
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name, Participants: `[]`,
			LastMessageTS: oldMS + 100, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("clear roster(%s): %v", th.legacyID, err)
		}
	}

	listScans := 0
	onStartupRepairListScan = func() { listScans++ }
	t.Cleanup(func() { onStartupRepairListScan = nil })

	nowClock := &projectorTestClock{now: now}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Logger: zerolog.Nop(), Now: nowClock.Now}
	state := newStartupRepairState()
	cursor := newProjectorCursor(now.Add(-projectorReplayWindow).UnixMilli())

	// Initial startup scan: scans legacy history ONCE, discards unrelated historical rows,
	// and retains ONLY the 3 unresolved V2 bare placeholders.
	if err := projector.stepStartupRepair(context.Background(), &state, &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("initial stepStartupRepair error = %v, want errProjectionTargetUnverifiable", err)
	}
	if listScans != 1 {
		t.Fatalf("listScans after initial scan = %d, want 1", listScans)
	}
	if !reflect.DeepEqual(state.order, reqIDs) || len(state.pending) != 3 {
		t.Fatalf("retained startup candidates = %v (len=%d), want %v (must drop unrelated historical rows)", state.order, len(state.pending), reqIDs)
	}

	// Retry scan 2 (budget=2): rotates [1, 2, 3] -> [3, 1, 2] WITHOUT rescanning legacy history.
	if err := projector.stepStartupRepair(context.Background(), &state, &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
		t.Fatalf("retry scan 2 error = %v, want errProjectionTargetUnverifiable", err)
	}
	if listScans != 1 {
		t.Fatalf("listScans after retry scan 2 = %d, want 1 (must not rescan legacy history)", listScans)
	}
	if !reflect.DeepEqual(state.order, []string{reqIDs[2], reqIDs[0], reqIDs[1]}) {
		t.Fatalf("retry scan 2 order = %v, want [%s %s %s]", state.order, reqIDs[2], reqIDs[0], reqIDs[1])
	}

	// Restore rosters for SR1 (0) and SR3 (2) while keeping SR2 (1) blocked; both are >48h old.
	for _, idx := range []int{0, 2} {
		th := threads[idx]
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: th.legacyID, Name: th.name,
			Participants:  fmt.Sprintf(`[{"name":%q,"number":%q}]`, th.name, th.phone),
			LastMessageTS: now.UnixMilli(), SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("restore roster(%s): %v", th.legacyID, err)
		}
	}

	// Retry scan 3 (budget=2, order [3, 1, 2]): repairs SR3 and SR1 cleanly (returns nil while SR2 remains queued).
	if err := projector.stepStartupRepair(context.Background(), &state, &cursor); err != nil {
		t.Fatalf("retry scan 3 error = %v, want nil (budgeted SR3 & SR1 both repaired)", err)
	}
	if listScans != 1 {
		t.Fatalf("listScans after retry scan 3 = %d, want 1", listScans)
	}
	if !reflect.DeepEqual(state.order, []string{reqIDs[1]}) || len(state.pending) != 1 {
		t.Fatalf("retry scan 3 remaining = %v (len=%d), want [%s]", state.order, len(state.pending), reqIDs[1])
	}
	for _, idx := range []int{0, 2} {
		if bare, err := legacy.GetMessageByID(reqIDs[idx]); err != nil || bare != nil {
			t.Fatalf("48h bare row %s still present after startup repair: (%+v, %v)", reqIDs[idx], bare, err)
		}
		if upgraded, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID(reqIDs[idx])); err != nil || upgraded == nil {
			t.Fatalf("48h upgraded placeholder %s missing after startup repair: (%+v, %v)", reqIDs[idx], upgraded, err)
		}
	}

	// Verify removed startup candidates also charge against projectorMaxDeferredPerScan
	// (budget=2): 3 already-deleted candidates must take 2 scans (2 pruned, then 1).
	removedState := startupRepairState{needsInitialScan: false}
	for _, mid := range []string{"removed-bare-1", "removed-bare-2", "removed-bare-3"} {
		removedState.enqueue(db.Message{MessageID: mid, ConversationID: threads[0].legacyID})
	}
	if err := projector.stepStartupRepair(context.Background(), &removedState, &cursor); err != nil {
		t.Fatalf("removed-candidates scan 1 error = %v, want nil", err)
	}
	if !reflect.DeepEqual(removedState.order, []string{"removed-bare-3"}) || len(removedState.pending) != 1 {
		t.Fatalf("removed-candidates after scan 1 (budget=2) = %v (len=%d), want [removed-bare-3]", removedState.order, len(removedState.pending))
	}
	if err := projector.stepStartupRepair(context.Background(), &removedState, &cursor); err != nil {
		t.Fatalf("removed-candidates scan 2 error = %v, want nil", err)
	}
	if len(removedState.order) != 0 || len(removedState.pending) != 0 {
		t.Fatalf("removed-candidates after scan 2 = %v (len=%d), want empty", removedState.order, len(removedState.pending))
	}
}

func TestProjectorDoesNotResurrectRevokedWhatsAppMessageOnReplay(t *testing.T) {
	for _, consolidate := range []bool{false, true} {
		name := "ordinary adopted pre-upgrade revoke without tombstone"
		if consolidate {
			name = "consolidated alias pre-upgrade revoke without tombstone"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			legacyPath := filepath.Join(root, "messages.db")
			legacy, err := db.New(legacyPath)
			if err != nil {
				t.Fatalf("db.New(): %v", err)
			}
			t.Cleanup(func() { _ = legacy.Close() })
			v2, err := sqlite.Open(filepath.Join(root, "v2.sqlite3"))
			if err != nil {
				t.Fatalf("sqlite.Open(): %v", err)
			}
			t.Cleanup(func() { _ = v2.Close() })

			const waLegacyID = "whatsapp:15550002222@s.whatsapp.net"
			const waCanonicalID = "whatsapp:15550002222-canonical@s.whatsapp.net"
			const nowMS int64 = 1_700_000_000_000
			waV2ID := v2keys.DeriveID("conversation", whatsappAccountID, waLegacyID)

			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: waLegacyID, Name: "Peer",
				Participants:  `[{"name":"Peer","number":"+15550002222"}]`,
				LastMessageTS: nowMS, SourcePlatform: "whatsapp",
			}); err != nil {
				t.Fatalf("UpsertConversation(waLegacyID): %v", err)
			}
			if consolidate {
				if err := legacy.UpsertConversation(&db.Conversation{
					ConversationID: waCanonicalID, Name: "Canonical WhatsApp",
					Participants:  `[{"name":"Peer","number":"+15550002222"}]`,
					LastMessageTS: nowMS, SourcePlatform: "whatsapp",
				}); err != nil {
					t.Fatalf("UpsertConversation(canonical): %v", err)
				}
			}
			if err := v2.UpsertAccount(sqlite.Account{
				AccountID: whatsappAccountID, BridgeKey: "whatsmeow", DisplayName: "WhatsApp",
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("UpsertAccount(): %v", err)
			}
			if err := v2.UpsertConversation(sqlite.Conversation{
				ConversationID: waV2ID, AccountID: whatsappAccountID, RemoteConversationID: waLegacyID,
				Kind: sqlite.ConversationKindDirect, Title: "Peer",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
			}); err != nil {
				t.Fatalf("UpsertConversation(v2): %v", err)
			}

			adapter := scripted.New(whatsappAccountID, bridge.PlatformWhatsApp)
			adapter.EnqueueTextResult(bridge.SendResult{
				RemoteMessageID: "wa-revoked-1",
				AcceptedAt:      time.Now(),
			})
			registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
			service := newSubmitTestService(t, v2, registry, nil)
			deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

			sub, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: waLegacyID,
				Body:           "revoked secret text",
				IdempotencyKey: "wa-revoked-replay-" + name,
			})
			if err != nil {
				t.Fatalf("SubmitText(): %v", err)
			}
			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			events := &projectorTestEvents{}
			projector := Projector{
				V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
				Logger: zerolog.Nop(),
			}
			initialCursor := newProjectorCursor(0)
			if err := projector.projectConfirmedSince(context.Background(), &initialCursor); err != nil {
				t.Fatalf("projectConfirmedSince(initial): %v", err)
			}
			if got, err := legacy.GetMessageByID("whatsapp:wa-revoked-1"); err != nil || got == nil {
				t.Fatalf("initial projected message = (%+v, %v), want present", got, err)
			}

			// Simulate a pre-upgrade revoke: delete the legacy message row directly
			// WITHOUT inserting any deleted_message_tombstones row, while v2 records
			// state = 'deleted'. This guarantees the projector's MessageStateDeleted
			// guard itself is exercised (not masked by tombstones).
			rawDB, err := sql.Open("sqlite", legacyPath)
			if err != nil {
				t.Fatalf("sql.Open(): %v", err)
			}
			t.Cleanup(func() { _ = rawDB.Close() })
			if _, err := rawDB.Exec(`DELETE FROM messages WHERE message_id = ?`, "whatsapp:wa-revoked-1"); err != nil {
				t.Fatalf("DELETE FROM messages: %v", err)
			}
			var tombstoneCount int
			if err := rawDB.QueryRow(`SELECT COUNT(*) FROM deleted_message_tombstones`).Scan(&tombstoneCount); err != nil {
				t.Fatalf("count tombstones: %v", err)
			}
			if tombstoneCount != 0 {
				t.Fatalf("deleted_message_tombstones count = %d, want 0 (pre-upgrade revoke has no tombstone)", tombstoneCount)
			}

			msgRepo, err := sqlite.NewMessageRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewMessageRepository(): %v", err)
			}
			if _, err := msgRepo.AppendInbox(context.Background(), sqlite.InboxRecord{
				InboxID: "inbox-wa-revoke-1", AccountID: whatsappAccountID, Generation: 1,
				DedupeKey: "wa-revoke-1", Codec: "test", CodecVersion: 1, Payload: []byte("{}"),
			}); err != nil {
				t.Fatalf("AppendInbox(revoke): %v", err)
			}
			updated, err := msgRepo.ApplyMessageMutation(
				context.Background(),
				whatsappAccountID,
				waV2ID,
				"wa-revoked-1",
				"delete",
				"",
				"inbox-wa-revoke-1",
			)
			if err != nil || !updated {
				t.Fatalf("ApplyMessageMutation(delete) = (%v, %v), want (true, nil)", updated, err)
			}
			if consolidate {
				if err := legacy.MergeConversationIDs(waLegacyID, waCanonicalID); err != nil {
					t.Fatalf("MergeConversationIDs(): %v", err)
				}
			}

			// Daemon restart replays from cursor(0): revoked message must NOT be
			// resurrected and no event may be published.
			replayEvents := &projectorTestEvents{}
			replayProjector := Projector{
				V2Store: v2, Outbox: outbox, Legacy: legacy, Events: replayEvents,
				Logger: zerolog.Nop(),
			}
			replayCursor := newProjectorCursor(0)
			if err := replayProjector.projectConfirmedSince(context.Background(), &replayCursor); err != nil {
				t.Fatalf("projectConfirmedSince(replay after revoke): %v", err)
			}
			if got, err := legacy.GetMessageByID("whatsapp:wa-revoked-1"); err != nil || got != nil {
				t.Fatalf("revoked message was resurrected on replay without tombstone: (%+v, %v)", got, err)
			}
			if len(replayEvents.conversationIDs) != 0 {
				t.Fatalf("replay published events = %v, want none for revoked message", replayEvents.conversationIDs)
			}
			_ = sub
		})
	}
}

func TestProjectorConcurrentWhatsAppRevokeDuringWriteDoesNotResurrect(t *testing.T) {
	for _, consolidate := range []bool{false, true} {
		name := "ordinary adopted concurrent revoke"
		if consolidate {
			name = "consolidated alias concurrent revoke"
		}
		t.Run(name, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			const waLegacyID = "whatsapp:15550002222@s.whatsapp.net"
			const waCanonicalID = "whatsapp:15550002222-canonical@s.whatsapp.net"
			waV2ID := v2keys.DeriveID("conversation", whatsappAccountID, waLegacyID)

			if consolidate {
				if err := legacy.UpsertConversation(&db.Conversation{
					ConversationID: waCanonicalID,
					Name:           "Canonical WhatsApp",
					Participants:   `[{"name":"Peer","number":"+15550002222"}]`,
					LastMessageTS:  1_700_000_000_000,
					SourcePlatform: "whatsapp",
				}); err != nil {
					t.Fatalf("UpsertConversation(canonical): %v", err)
				}
			}

			adapter := scripted.New(whatsappAccountID, bridge.PlatformWhatsApp)
			adapter.EnqueueTextResult(bridge.SendResult{
				RemoteMessageID: "wa-concurrent-revoke-1",
				AcceptedAt:      time.Now(),
			})
			registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
			service := newSubmitTestService(t, v2, registry, nil)
			deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

			sub, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: waLegacyID,
				Body:           "revoked mid-projection",
				IdempotencyKey: "wa-concurrent-revoke-" + name,
			})
			if err != nil {
				t.Fatalf("SubmitText(): %v", err)
			}
			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			if consolidate {
				if err := legacy.MergeConversationIDs(waLegacyID, waCanonicalID); err != nil {
					t.Fatalf("MergeConversationIDs(): %v", err)
				}
			}

			revoked := false
			beforeProjectLegacyWrite = func(outboxID, _ string) {
				if outboxID != sub.OutboxID || revoked {
					return
				}
				revoked = true
				// Simulate concurrent WhatsApp revoke arriving AFTER projector
				// loaded the active v2 message and right BEFORE legacy write tx.
				if err := legacy.DeleteMessageByID("whatsapp:wa-concurrent-revoke-1"); err != nil {
					t.Errorf("DeleteMessageByID(concurrent revoke): %v", err)
				}
				msgRepo, merr := sqlite.NewMessageRepository(v2, time.Now)
				if merr != nil {
					t.Errorf("NewMessageRepository(): %v", merr)
					return
				}
				if _, ierr := msgRepo.AppendInbox(context.Background(), sqlite.InboxRecord{
					InboxID: "inbox-wa-concurrent-revoke", AccountID: whatsappAccountID, Generation: 1,
					DedupeKey: "wa-concurrent-revoke", Codec: "test", CodecVersion: 1, Payload: []byte("{}"),
				}); ierr != nil {
					t.Errorf("AppendInbox(): %v", ierr)
					return
				}
				if _, derr := msgRepo.ApplyMessageMutation(
					context.Background(), whatsappAccountID, waV2ID, "wa-concurrent-revoke-1", "delete", "", "inbox-wa-concurrent-revoke",
				); derr != nil {
					t.Errorf("ApplyMessageMutation(delete): %v", derr)
				}
			}
			t.Cleanup(func() { beforeProjectLegacyWrite = nil })

			outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			events := &projectorTestEvents{}
			projector := Projector{
				V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
				Logger: zerolog.Nop(),
			}
			cursor := newProjectorCursor(0)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
				t.Fatalf("projectConfirmedSince(): %v", err)
			}
			if !revoked {
				t.Fatal("beforeProjectLegacyWrite hook did not fire")
			}
			if got, err := legacy.GetMessageByID("whatsapp:wa-concurrent-revoke-1"); err != nil || got != nil {
				t.Fatalf("concurrently revoked message resurrected in legacy: (%+v, %v)", got, err)
			}
			if len(events.conversationIDs) != 0 {
				t.Fatalf("published events = %v, want none after concurrent revoke tombstone", events.conversationIDs)
			}
		})
	}
}

func TestProjectorRefusesLateShadowingHashConversationForAdoptedWhatsAppAndSignal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		accountID string
		platform  bridge.Platform
		legacyID  string
		source    string
		remoteMsg string
	}{
		{
			name:      "whatsapp",
			accountID: whatsappAccountID,
			platform:  bridge.PlatformWhatsApp,
			legacyID:  "whatsapp:15550002222@s.whatsapp.net",
			source:    "whatsapp",
			remoteMsg: "whatsapp:wa-late-shadow-1",
		},
		{
			name:      "signal",
			accountID: signalAccountID,
			platform:  bridge.PlatformSignal,
			legacyID:  "signal:+15550003333",
			source:    "signal",
			remoteMsg: "signal:1700000088888",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			if tc.accountID == signalAccountID {
				nowSelfMS := time.Now().UnixMilli()
				if err := v2.UpsertIdentity(sqlite.Identity{
					IdentityID: "signal-self-late-shadow", AccountID: signalAccountID,
					Kind: "e164", CanonicalValue: "+15550009999", RawValue: "+15550009999",
					DisplayName: "Me", IsSelf: true, MetadataJSON: "{}",
					CreatedAtMS: nowSelfMS, UpdatedAtMS: nowSelfMS,
				}); err != nil {
					t.Fatalf("v2.UpsertIdentity(self): %v", err)
				}
			}
			v2HashID := v2keys.DeriveID("conversation", tc.accountID, tc.legacyID)

			adapter := scripted.New(tc.accountID, tc.platform)
			adapter.EnqueueTextResult(bridge.SendResult{
				RemoteMessageID: tc.remoteMsg,
				AcceptedAt:      time.Now(),
			})
			registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
			service := newSubmitTestService(t, v2, registry, nil)
			deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

			sub, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: tc.legacyID,
				Body:           "must not land in late shadowing hash conversation",
				IdempotencyKey: "late-shadow-" + tc.name,
			})
			if err != nil {
				t.Fatalf("SubmitText(): %v", err)
			}
			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			delivery, err := service.Get(context.Background(), sub.OutboxID)
			if err != nil || delivery.State != messaging.OutboxConfirmed {
				t.Fatalf("delivery after DispatchDue = (%+v, %v), want confirmed", delivery, err)
			}

			// Introduce an unrelated shadowing legacy conversation literally keyed
			// by v2HashID with the same source platform AFTER confirmation.
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: v2HashID,
				Name:           "Late Shadow Thread",
				Participants:   `[{"name":"Shadow","number":"+15559997777"}]`,
				LastMessageTS:  1_900_000_000_000,
				SourcePlatform: tc.source,
			}); err != nil {
				t.Fatalf("UpsertConversation(late shadow): %v", err)
			}

			outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			events := &projectorTestEvents{}
			projector := Projector{
				V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
				Logger: zerolog.Nop(), Now: time.Now,
			}
			cursor := newProjectorCursor(0)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
				t.Fatalf("projectConfirmedSince(): %v", err)
			}

			if msgs, err := legacy.GetMessagesByConversation(v2HashID, 50); err != nil || len(msgs) != 0 {
				t.Fatalf("shadowing hash thread %q messages = (%d, %v), want 0", v2HashID, len(msgs), err)
			}
			for _, convID := range events.conversationIDs {
				if convID == v2HashID {
					t.Fatalf("published conversationIDs = %v, must not publish for shadowing hash %q", events.conversationIDs, v2HashID)
				}
			}
		})
	}
}

func TestProjectorSkipsHistoricalSnapshotFreeDerivedGoogleConfirmation(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	beforeRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(before): %v", err)
	}

	clock := &projectorTestClock{now: time.UnixMilli(1_920_000_500_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)

	// Simulate a historical pre-0014 confirmation (ExpectedTarget == nil) for Alice.
	confirmedAtMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-pre0014-alice", AccountID: googleAccountID, ConversationID: v2ConvID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-msg-pre0014-alice",
		RequestID: "req-pre0014-alice", RemoteID: "gm-pre0014-alice-canon",
		Body: "historical Alice note without expected_target_json",
	})

	// Before projection runs, BOTH v2 and legacy move to Bob so the two current rosters agree.
	const bobID = "identity-bob-pre0014"
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
		MetadataJSON: "{}", CreatedAtMS: clock.now.UnixMilli(), UpdatedAtMS: clock.now.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertIdentity(Bob): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
	}}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(Bob): %v", err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID, Name: "Bob Replacement",
		Participants:  `[{"name":"Bob","number":"+15559998888"}]`,
		LastMessageTS: confirmedAtMS + 10, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(Bob): %v", err)
	}

	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: clock.Now,
	}
	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(pre-0014 both moved): %v", err)
	}

	afterRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil || len(afterRows) != len(beforeRows) {
		t.Fatalf("Bob received historical snapshot-free send: before=%d after=%d err=%v", len(beforeRows), len(afterRows), err)
	}
	if hashRows, err := legacy.GetMessagesByConversation(v2ConvID, 10); err != nil || len(hashRows) != 0 {
		t.Fatalf("stray rows under v2 hash %q: %+v, err=%v", v2ConvID, hashRows, err)
	}
	if len(events.conversationIDs) != 0 {
		t.Fatalf("published conversationIDs = %v, want none", events.conversationIDs)
	}
}

func TestSubmitTextV2GooglePersistsExpectedTargetAndBlocksRollbackProjectionWhenBothStoresMoveToBob(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	beforeRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(before): %v", err)
	}

	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	adapter.EnqueueTextResult(bridge.SendResult{
		RemoteMessageID: "gm-native-alice-both-moved",
		AcceptedAt:      time.Now(),
		EchoExpected:    true,
	})
	registry := scriptedDispatchRegistry{
		adapter: adapter,
		caps:    bridge.CapabilitySet{TextSend: true},
	}
	service := newSubmitTestService(t, v2, registry, nil)

	// Submit via v2-native SubmitTextV2 (which must persist ExpectedTarget for Alice).
	sub, err := SubmitTextV2(context.Background(), NativeDeps{
		V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: v2ConvID,
		Body:           "native v2 note to Alice before both stores moved",
		IdempotencyKey: "native-v2-both-moved-1",
	})
	if err != nil {
		t.Fatalf("SubmitTextV2(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(): %v", err)
	}
	delivery, err := service.Get(context.Background(), sub.OutboxID)
	if err != nil || delivery.State != messaging.OutboxConfirmed {
		t.Fatalf("delivery = (%+v, %v), want confirmed", delivery, err)
	}

	// Move BOTH v2 and legacy from Alice to Bob before rollback projection runs.
	const bobID = "identity-bob-native-moved"
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
		MetadataJSON: "{}", CreatedAtMS: time.Now().UnixMilli(), UpdatedAtMS: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertIdentity(Bob): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
	}}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(Bob): %v", err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID, Name: "Bob Replacement",
		Participants:  `[{"name":"Bob","number":"+15559998888"}]`,
		LastMessageTS: time.Now().UnixMilli(), SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(Bob): %v", err)
	}

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	events := &projectorTestEvents{}
	projector := Projector{
		V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
		Logger: zerolog.Nop(), Now: time.Now,
	}
	cursor := newProjectorCursor(0)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("projectConfirmedSince(native both moved): %v", err)
	}

	afterRows, err := legacy.GetMessagesByConversation(legacyID, 50)
	if err != nil || len(afterRows) != len(beforeRows) {
		t.Fatalf("Bob received native v2 Alice send: before=%d after=%d err=%v", len(beforeRows), len(afterRows), err)
	}
	if hashRows, err := legacy.GetMessagesByConversation(v2ConvID, 10); err != nil || len(hashRows) != 0 {
		t.Fatalf("stray rows under v2 hash %q: %+v, err=%v", v2ConvID, hashRows, err)
	}
	if len(events.conversationIDs) != 0 {
		t.Fatalf("published conversationIDs = %v, want none", events.conversationIDs)
	}
}

func TestProjectorDefersWhenLegacyRosterHasMixedValidAndUnverifiableParticipants(t *testing.T) {
	cases := []struct {
		name         string
		participants string
	}{
		{
			name:         "mixed valid and blank non-self participant",
			participants: `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"},{"name":"Unknown"}]`,
		},
		{
			name:         "mixed valid and unkeyable non-self participant",
			participants: `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"},{"name":"Broken","number":"+"}]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			const legacyID = "google-group-proj-mixed"
			v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
			alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
			if err != nil {
				t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
			}
			const carolID = "proj-mixed-carol"
			if err := v2.UpsertIdentity(sqlite.Identity{
				IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol",
				MetadataJSON: "{}", CreatedAtMS: time.Now().UnixMilli(), UpdatedAtMS: time.Now().UnixMilli(),
			}); err != nil {
				t.Fatalf("UpsertIdentity(Carol): %v", err)
			}
			if err := v2.UpsertConversation(sqlite.Conversation{
				ConversationID: v2ConvID, AccountID: googleAccountID, RemoteConversationID: legacyID,
				Kind: sqlite.ConversationKindGroup, Title: "Alice + Carol",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: time.Now().UnixMilli(), UpdatedAtMS: time.Now().UnixMilli(),
			}); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}
			if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{
				{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
			}); err != nil {
				t.Fatalf("ReplaceConversationParticipants(): %v", err)
			}
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID, Name: "Alice + Carol", IsGroup: true,
				Participants:  `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"}]`,
				LastMessageTS: time.Now().UnixMilli(), SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(clean): %v", err)
			}

			adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
			adapter.EnqueueTextResult(bridge.SendResult{
				RemoteMessageID: "gm-mixed-proj-canon",
				AcceptedAt:      time.Now(),
				EchoExpected:    true,
			})
			registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
			service := newSubmitTestService(t, v2, registry, nil)
			deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

			sub, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: legacyID, Body: "must not project into unverifiable mixed roster",
				IdempotencyKey: "proj-mixed-" + tc.name,
			})
			if err != nil {
				t.Fatalf("SubmitText(): %v", err)
			}
			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}

			outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewOutboxRepository(): %v", err)
			}
			events := &projectorTestEvents{}
			projector := Projector{
				V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events,
				Logger: zerolog.Nop(), Now: time.Now,
			}

			// 1. Concurrent swap right before the transactional write must be blocked by the in-tx guard.
			swapped := false
			beforeProjectLegacyWrite = func(outboxID, targetLegacyID string) {
				if outboxID != sub.OutboxID || swapped {
					return
				}
				swapped = true
				if err := legacy.UpsertConversation(&db.Conversation{
					ConversationID: legacyID, Name: "Alice + Carol + Extra", IsGroup: true,
					Participants: tc.participants, LastMessageTS: time.Now().UnixMilli(), SourcePlatform: "sms",
				}); err != nil {
					t.Errorf("legacy.UpsertConversation(concurrent mixed): %v", err)
				}
			}
			t.Cleanup(func() { beforeProjectLegacyWrite = nil })

			cursor := newProjectorCursor(0)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
				t.Fatalf("projectConfirmedSince(concurrent mixed) error = %v, want errProjectionTargetUnverifiable", err)
			}
			if !swapped {
				t.Fatal("beforeProjectLegacyWrite did not fire")
			}
			if rows, err := legacy.GetMessagesByConversation(legacyID, 10); err != nil || len(rows) != 0 {
				t.Fatalf("legacy rows after concurrent mixed swap = (%+v, %v), want 0", rows, err)
			}

			// 2. Preliminary check on the already-mixed legacy roster also defers without writing.
			beforeProjectLegacyWrite = nil
			if err := projector.projectConfirmedSince(context.Background(), &cursor); !errors.Is(err, errProjectionTargetUnverifiable) {
				t.Fatalf("projectConfirmedSince(preliminary mixed) error = %v, want errProjectionTargetUnverifiable", err)
			}
			if rows, err := legacy.GetMessagesByConversation(legacyID, 10); err != nil || len(rows) != 0 {
				t.Fatalf("legacy rows after preliminary mixed check = (%+v, %v), want 0", rows, err)
			}
		})
	}
}
