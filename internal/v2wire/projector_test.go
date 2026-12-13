package v2wire

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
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

func TestProjectorStartupReplayDoesNotReUnarchive(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-arch", "sms", false)
	if err := legacy.SetConversationTab("google-arch", db.TabArchive); err != nil {
		t.Fatalf("SetConversationTab: %v", err)
	}
	if _, _, err := MirrorConversation(legacy, v2, "google-arch"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}

	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_000_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	confirmedAtMS := enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID: "outbox-replay", AccountID: googleAccountID,
			ConversationID: "google-arch", Kind: sqlite.OutboxKindText,
			LocalMessageID: "local-replay", RequestID: "tmp_req_replay",
			RemoteID: "tmp_req_replay", Body: "hello from v2",
		},
	)

	events := &projectorTestEvents{}
	projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop()}
	cursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
		t.Fatalf("initial projectConfirmedSince(): %v", err)
	}
	if got, _ := legacy.GetConversation("google-arch"); got.Tab != db.TabInbox {
		t.Fatalf("after initial projection tab = %q, want %q", got.Tab, db.TabInbox)
	}

	// Echo cleans up tmp_ placeholder and user archives the thread before daemon restart.
	if err := legacy.DeleteMessageByID("tmp_req_replay"); err != nil {
		t.Fatalf("DeleteMessageByID: %v", err)
	}
	if err := legacy.SetConversationTab("google-arch", db.TabArchive); err != nil {
		t.Fatalf("re-archive: %v", err)
	}

	// Simulated daemon restart replays the 24h outbox window with a fresh cursor.
	restartCursor := newProjectorCursor(confirmedAtMS - 1)
	if err := projector.projectConfirmedSince(context.Background(), &restartCursor); err != nil {
		t.Fatalf("restart projectConfirmedSince(): %v", err)
	}
	if got, _ := legacy.GetConversation("google-arch"); got.Tab != db.TabArchive {
		t.Fatalf("after 24h replay tab = %q, want %q", got.Tab, db.TabArchive)
	}
}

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

func TestProjectorRunSuppressesStartupLookbackUnarchiveAndUnarchivesLive(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-upgrade", "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, "google-upgrade"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}

	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_000_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)

	// Pre-existing confirmed outbox row created before v2wire unarchive tracking
	// (empty v2_projected_outbox, tmp_ already deleted, archived_ts at 100).
	preExistingAt := enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID:       "outbox-pre-upgrade",
			AccountID:      googleAccountID,
			ConversationID: "google-upgrade",
			Kind:           sqlite.OutboxKindText,
			LocalMessageID: "local-pre-upgrade",
			RequestID:      "req-pre-upgrade",
			RemoteID:       "remote-pre-upgrade",
			Body:           "pre-upgrade outgoing",
		},
	)
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: "google-upgrade",
		Name:           "Archived",
		LastMessageTS:  preExistingAt,
		Tab:            db.TabArchive,
	}); err != nil {
		t.Fatalf("seed archive ts: %v", err)
	}
	if err := legacy.SetConversationTab("google-upgrade", db.TabArchive); err != nil {
		t.Fatalf("SetConversationTab: %v", err)
	}

	service := newSubmitTestService(t, v2, submitTestRegistry{}, nil)
	projector := Projector{
		V2Store: v2,
		Outbox:  outbox,
		Legacy:  legacy,
		Events:  &projectorTestEvents{},
		Service: service,
		Logger:  zerolog.Nop(),
		Now:     clock.Now,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- projector.Run(ctx)
	}()

	// Wait until pass 1 projects pre-existing row without unarchiving.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID("req-pre-upgrade"))
		if err == nil && msg != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if msg, err := legacy.GetMessageByID(db.GoogleV2PlaceholderID("req-pre-upgrade")); err != nil || msg == nil {
		t.Fatalf("expected startup lookback message projected, got %+v (err=%v)", msg, err)
	}
	if got, _ := legacy.GetConversation("google-upgrade"); got.Tab != db.TabArchive {
		t.Fatalf("startup lookback unarchived upgraded thread: tab = %q, want %q", got.Tab, db.TabArchive)
	}

	// Confirm a new live outbox row AFTER startup -> must unarchive on next wake (5s fallback ticker).
	clock.now = clock.now.Add(2 * time.Second)
	enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID:       "outbox-live-after-start",
			AccountID:      googleAccountID,
			ConversationID: "google-upgrade",
			Kind:           sqlite.OutboxKindText,
			LocalMessageID: "local-live-after-start",
			RequestID:      "req-live-after-start",
			RemoteID:       "remote-live-after-start",
			Body:           "fresh reply",
		},
	)

	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		got, err := legacy.GetConversation("google-upgrade")
		if err == nil && got != nil && got.Tab == db.TabInbox {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got, _ := legacy.GetConversation("google-upgrade"); got.Tab != db.TabInbox {
		t.Fatalf("live post-startup confirmation tab = %q, want %q", got.Tab, db.TabInbox)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("projector.Run() = %v, want nil or context.Canceled", err)
	}

	// Verify startupLookbackIDs protects a pre-existing row that transiently fails pass 1 and retries on pass 2.
	retryConv := "google-retry-lookback"
	retryLegacyPath := t.TempDir() + "/retry-legacy.db"
	retryLegacy, err := db.New(retryLegacyPath)
	if err != nil {
		t.Fatalf("db.New(retryLegacy): %v", err)
	}
	seedLegacyConversation(t, retryLegacy, retryConv, "sms", false)
	if err := retryLegacy.SetConversationTab(retryConv, db.TabArchive); err != nil {
		t.Fatalf("SetConversationTab(retry): %v", err)
	}
	if _, _, err := MirrorConversation(retryLegacy, v2, retryConv); err != nil {
		t.Fatalf("MirrorConversation(retry): %v", err)
	}
	badAt := clock.now.Add(5 * time.Second)
	clock.now = badAt
	enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID:       "outbox-bad-startup",
			AccountID:      googleAccountID,
			ConversationID: retryConv,
			Kind:           sqlite.OutboxKindText,
			LocalMessageID: "local-bad-startup",
			RequestID:      "req-bad-startup",
			RemoteID:       "remote-bad-startup",
			Body:           "startup retry",
		},
	)
	retryLegacy.Close()
	projector.Legacy = retryLegacy
	retryCursor := newProjectorCursor(badAt.Add(-time.Minute).UnixMilli())
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &retryCursor, true); err == nil {
		t.Fatal("expected pass 1 failure against closed legacy store")
	}
	if _, ok := retryCursor.startupLookbackIDs["outbox-bad-startup"]; !ok {
		t.Fatal("expected outbox-bad-startup tracked in startupLookbackIDs after failed pass 1")
	}
	retryLegacy, err = db.New(retryLegacyPath)
	if err != nil {
		t.Fatalf("reopen retryLegacy: %v", err)
	}
	defer retryLegacy.Close()
	projector.Legacy = retryLegacy
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &retryCursor, false); err != nil {
		t.Fatalf("pass 2 retry failed: %v", err)
	}
	if got, _ := retryLegacy.GetConversation(retryConv); got.Tab != db.TabArchive {
		t.Fatalf("retried startup row unarchived thread: tab = %q, want %q", got.Tab, db.TabArchive)
	}
}

func TestProjectorStartupScanErrorAndEnrichmentCutoffAndAsyncArchiveGuard(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_000_000)}
	legacy.SetNow(clock.Now)
	outbox := newProjectorTestOutbox(t, v2, clock)

	// Thread archived before restart has a pre-startup Google send whose UpdatedAtMS
	// later shifts after startup during echo enrichment (ReconcileOutcomeEnriched).
	convEnrich := "google-enrich-startup"
	seedLegacyConversation(t, legacy, convEnrich, "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, convEnrich); err != nil {
		t.Fatalf("MirrorConversation(enrich): %v", err)
	}
	confirmedPre := enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID:       "outbox-enrich-pre",
			AccountID:      googleAccountID,
			ConversationID: convEnrich,
			Kind:           sqlite.OutboxKindText,
			LocalMessageID: "local-enrich-pre",
			RequestID:      "req-enrich-pre",
			RemoteID:       "req-enrich-pre",
			Body:           "pre-startup enriched",
		},
	)
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: convEnrich,
		Name:           convEnrich,
		LastMessageTS:  confirmedPre,
		Tab:            db.TabArchive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.SetConversationTab(convEnrich, db.TabArchive); err != nil {
		t.Fatal(err)
	}

	// Simulate an initial outbox query error (broken outbox repo) while startup begins at confirmedPre+1000.
	clock.now = clock.now.Add(1 * time.Second)
	startupCutoff := clock.now
	brokenV2 := openV2TestStore(t)
	brokenOutbox := newProjectorTestOutbox(t, brokenV2, clock)
	brokenV2.Close()

	projector := Projector{
		V2Store: v2, Outbox: brokenOutbox, Legacy: legacy,
		Events: &projectorTestEvents{}, Logger: zerolog.Nop(), Now: clock.Now,
	}
	cursor := newStartupProjectorCursor(startupCutoff.Add(-time.Minute).UnixMilli(), startupCutoff.UnixMilli())
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &cursor, cursor.startupScanPending); err == nil {
		t.Fatal("expected initial scan error with closed v2 store")
	}
	if !cursor.startupScanPending {
		t.Fatal("expected startupScanPending to remain true after ListConfirmedSince failure")
	}

	// Echo enrichment happens AFTER startup and shifts outbox.updated_at_ms past startupCutoff.
	clock.now = clock.now.Add(2 * time.Second)
	outcome, err := outbox.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
		AccountID:          googleAccountID,
		TransportRequestID: "req-enrich-pre",
		ResultRemoteID:     "perm-enrich-pre",
	})
	if err != nil || outcome != sqlite.ReconcileOutcomeEnriched {
		t.Fatalf("ReconcileConfirm(enrich) = (%q, %v), want enriched", outcome, err)
	}

	// Repair outbox handle and retry: immutable confirmed_at_ms <= startupCutoff still suppresses unarchive.
	projector.Outbox = outbox
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &cursor, cursor.startupScanPending); err != nil {
		t.Fatalf("retry projectConfirmedSinceWithMode(): %v", err)
	}
	if cursor.startupScanPending {
		t.Fatal("expected startupScanPending cleared after successful scan")
	}
	if got, _ := legacy.GetConversation(convEnrich); got.Tab != db.TabArchive {
		t.Fatalf("enriched pre-startup send unarchived archived thread: tab=%q, want %q", got.Tab, db.TabArchive)
	}

	// Async v2 send confirmed live AFTER startup, user archives BEFORE projector runs -> must stay archived.
	convAsync := "google-async-archive"
	seedLegacyConversation(t, legacy, convAsync, "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, convAsync); err != nil {
		t.Fatalf("MirrorConversation(async): %v", err)
	}
	clock.now = clock.now.Add(2 * time.Second)
	enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID:       "outbox-async-live",
			AccountID:      googleAccountID,
			ConversationID: convAsync,
			Kind:           sqlite.OutboxKindText,
			LocalMessageID: "local-async-live",
			RequestID:      "req-async-live",
			RemoteID:       "req-async-live",
			Body:           "confirmed before user archived",
		},
	)
	clock.now = clock.now.Add(5 * time.Millisecond)
	if err := legacy.SetConversationTab(convAsync, db.TabArchive); err != nil {
		t.Fatalf("archive before projection: %v", err)
	}
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &cursor, cursor.startupScanPending); err != nil {
		t.Fatalf("project async confirmed row: %v", err)
	}
	if got, _ := legacy.GetConversation(convAsync); got.Tab != db.TabArchive {
		t.Fatalf("async projector reopened thread archived after confirmation: tab=%q, want %q", got.Tab, db.TabArchive)
	}

	// Pre-#343 row with NULL confirmed_at_ms must be treated as a startup row even when
	// echo enrichment advances updated_at_ms past startupCutoff.
	convNullConf := "google-null-confirmed"
	seedLegacyConversation(t, legacy, convNullConf, "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, convNullConf); err != nil {
		t.Fatalf("MirrorConversation(null-conf): %v", err)
	}
	if err := legacy.SetConversationTab(convNullConf, db.TabArchive); err != nil {
		t.Fatalf("archive null-conf: %v", err)
	}
	clock.now = clock.now.Add(1 * time.Second)
	enqueueConfirmedProjectorMessage(
		t, v2, outbox, clock, projectorMessageSeed{
			OutboxID:       "outbox-null-conf",
			AccountID:      googleAccountID,
			ConversationID: convNullConf,
			Kind:           sqlite.OutboxKindText,
			LocalMessageID: "local-null-conf",
			RequestID:      "req-null-conf",
			RemoteID:       "perm-null-conf",
			Body:           "pre-343 null confirmed_at_ms",
		},
	)
	rawV2, err := sql.Open("sqlite", v2.Path())
	if err != nil {
		t.Fatalf("sql.Open(v2): %v", err)
	}
	defer rawV2.Close()
	if _, err := rawV2.Exec(`UPDATE outbox SET confirmed_at_ms = NULL WHERE outbox_id = ?`, "outbox-null-conf"); err != nil {
		t.Fatalf("clear confirmed_at_ms: %v", err)
	}
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &cursor, false); err != nil {
		t.Fatalf("project null confirmed_at_ms row: %v", err)
	}
	if got, _ := legacy.GetConversation(convNullConf); got.Tab != db.TabArchive {
		t.Fatalf("NULL confirmed_at_ms row reopened archived thread: tab=%q, want %q", got.Tab, db.TabArchive)
	}

	// Uncertain Google send reconciled via phone echo with clock ahead must still
	// compare ArchivedWallTS against the host-clock send time (CreatedAtMS).
	convAhead := "google-phone-clock-ahead"
	seedLegacyConversation(t, legacy, convAhead, "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, convAhead); err != nil {
		t.Fatalf("MirrorConversation(ahead): %v", err)
	}
	clock.now = clock.now.Add(2 * time.Second)
	createdAt := clock.now
	if _, _, err := outbox.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID:           "outbox-ahead",
		AccountID:          googleAccountID,
		ConversationID:     convAhead,
		Kind:               sqlite.OutboxKindText,
		IdempotencyKey:     "outbox-ahead",
		PayloadHash:        "hash-outbox-ahead",
		Operation:          "send_text",
		LocalMessageID:     "local-ahead",
		TransportRequestID: "req-ahead",
		ScheduledFor:       createdAt,
	}, sqlite.Message{
		MessageID:       "local-ahead",
		ConversationID:  convAhead,
		AccountID:       googleAccountID,
		RemoteMessageID: "req-ahead",
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "sent before archive",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    createdAt.UnixMilli(),
	}); err != nil {
		t.Fatalf("enqueue outbox-ahead: %v", err)
	}
	leases, err := outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "projector-test", Now: createdAt, Duration: time.Minute, Limit: 1,
	})
	if err != nil || len(leases) != 1 || leases[0].OutboxID != "outbox-ahead" || leases[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(outbox-ahead) = %+v, %v", leases, err)
	}
	if err := outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID: "outbox-ahead", LeaseToken: *leases[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled(outbox-ahead): %v", err)
	}
	if err := outbox.MarkUncertain(context.Background(), "outbox-ahead", *leases[0].LeaseToken, "transient", "timeout", "echo pending"); err != nil {
		t.Fatalf("MarkUncertain(outbox-ahead): %v", err)
	}
	clock.now = createdAt.Add(5 * time.Millisecond)
	if err := legacy.SetConversationTab(convAhead, db.TabArchive); err != nil {
		t.Fatalf("archive convAhead after send: %v", err)
	}
	clock.now = createdAt.Add(10 * time.Millisecond)
	if _, err := outbox.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
		AccountID:          googleAccountID,
		TransportRequestID: "req-ahead",
		ResultRemoteID:     "perm-ahead",
		ConfirmedAtMS:      createdAt.Add(5 * time.Second).UnixMilli(),
	}); err != nil {
		t.Fatalf("ReconcileConfirm(outbox-ahead): %v", err)
	}
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &cursor, false); err != nil {
		t.Fatalf("project phone-ahead row: %v", err)
	}
	if got, _ := legacy.GetConversation(convAhead); got.Tab != db.TabArchive {
		t.Fatalf("phone-ahead echo reopened thread archived after send: tab=%q, want %q", got.Tab, db.TabArchive)
	}

	// Send via v2, archive locally, then untagged echo with phone clock ahead
	// arrives BEFORE v2 projection runs: live unarchive is skipped (archived within 1m)
	// and subsequent projection also keeps it in Archive.
	convEchoBeforeProj := "google-v2-echo-before-proj"
	seedLegacyConversation(t, legacy, convEchoBeforeProj, "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, convEchoBeforeProj); err != nil {
		t.Fatalf("MirrorConversation(echo-before-proj): %v", err)
	}
	clock.now = clock.now.Add(2 * time.Second)
	sendCreated := clock.now
	if _, _, err := outbox.EnqueueOutgoingMessage(context.Background(), sqlite.NewOutboxItem{
		OutboxID:           "outbox-echo-before-proj",
		AccountID:          googleAccountID,
		ConversationID:     convEchoBeforeProj,
		Kind:               sqlite.OutboxKindText,
		IdempotencyKey:     "outbox-echo-before-proj",
		PayloadHash:        "hash-echo-before-proj",
		Operation:          "send_text",
		LocalMessageID:     "local-echo-before-proj",
		TransportRequestID: "req-echo-before-proj",
		ScheduledFor:       sendCreated,
	}, sqlite.Message{
		MessageID:       "local-echo-before-proj",
		ConversationID:  convEchoBeforeProj,
		AccountID:       googleAccountID,
		RemoteMessageID: "req-echo-before-proj",
		Direction:       sqlite.MessageDirectionOutgoing,
		Body:            "v2 send before archive",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    sendCreated.UnixMilli(),
	}); err != nil {
		t.Fatalf("enqueue outbox-echo-before-proj: %v", err)
	}
	leases, err = outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "projector-test", Now: sendCreated, Duration: time.Minute, Limit: 1,
	})
	if err != nil || len(leases) != 1 || leases[0].OutboxID != "outbox-echo-before-proj" || leases[0].LeaseToken == nil {
		t.Fatalf("LeaseDue(outbox-echo-before-proj) = %+v, %v", leases, err)
	}
	if err := outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID: "outbox-echo-before-proj", LeaseToken: *leases[0].LeaseToken,
	}); err != nil {
		t.Fatalf("MarkTransportCalled: %v", err)
	}
	if err := outbox.MarkUncertain(context.Background(), "outbox-echo-before-proj", *leases[0].LeaseToken, "transient", "timeout", "echo pending"); err != nil {
		t.Fatalf("MarkUncertain: %v", err)
	}
	clock.now = sendCreated.Add(5 * time.Millisecond)
	if err := legacy.SetConversationTab(convEchoBeforeProj, db.TabArchive); err != nil {
		t.Fatalf("archive convEchoBeforeProj: %v", err)
	}
	clock.now = sendCreated.Add(10 * time.Millisecond)
	phoneAheadTS := sendCreated.Add(5 * time.Second).UnixMilli()
	echoRes, err := legacy.StoreGoogleMessageAndReconcileWithOptions(&db.Message{
		MessageID:      "perm-echo-before-proj",
		ConversationID: convEchoBeforeProj,
		Body:           "v2 send before archive",
		IsFromMe:       true,
		Status:         "OUTGOING_DELIVERED",
		TimestampMS:    phoneAheadTS,
		TimestampUS:    phoneAheadTS * 1000,
		SourcePlatform: "sms",
	}, "", db.MessageStoreOptions{AllowUnarchive: true, AdvanceRecency: true})
	if err != nil {
		t.Fatalf("StoreGoogleMessageAndReconcileWithOptions: %v", err)
	}
	if echoRes.Unarchived {
		t.Fatalf("untagged echo within 1m of archive unexpectedly unarchived")
	}
	if got, _ := legacy.GetConversation(convEchoBeforeProj); got.Tab != db.TabArchive {
		t.Fatalf("after untagged echo before v2 confirm tab = %q, want %q", got.Tab, db.TabArchive)
	}
	if _, err := outbox.ReconcileConfirm(context.Background(), sqlite.ReconcileRequest{
		AccountID:          googleAccountID,
		TransportRequestID: "req-echo-before-proj",
		ResultRemoteID:     "perm-echo-before-proj",
		ConfirmedAtMS:      phoneAheadTS,
	}); err != nil {
		t.Fatalf("ReconcileConfirm: %v", err)
	}
	if err := projector.projectConfirmedSinceWithMode(context.Background(), &cursor, false); err != nil {
		t.Fatalf("project echo-before-proj: %v", err)
	}
	if got, _ := legacy.GetConversation(convEchoBeforeProj); got.Tab != db.TabArchive {
		t.Fatalf("after v2 projection tab = %q, want %q", got.Tab, db.TabArchive)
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
