package v2wire

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSubmitTextMirrorsReplyAndForwardsSchedulingAndIdempotency(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-chat", "sms", false)
	if err := legacy.UpsertMessage(&dbMessageForSubmitTest); err != nil {
		t.Fatalf("UpsertMessage(reply): %v", err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	notBefore := time.Now().Add(2 * time.Hour).Truncate(time.Millisecond)

	submission, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: "google-chat",
		Body:           "reply body",
		ReplyToID:      dbMessageForSubmitTest.MessageID,
		IdempotencyKey: "submit-text-key",
		NotBefore:      notBefore,
	})
	if err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if submission.State != messaging.OutboxQueued || submission.ScheduledFor.UnixMilli() != notBefore.UnixMilli() {
		t.Fatalf("submission = %+v, want queued at %v", submission, notBefore)
	}

	repository, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	message, err := repository.GetMessage(context.Background(), submission.LocalMessageID)
	if err != nil {
		t.Fatalf("GetMessage(): %v", err)
	}
	if message.AccountID != googleAccountID || message.ConversationID != "google-chat" ||
		message.ReplyToRemoteID == nil || *message.ReplyToRemoteID != dbMessageForSubmitTest.MessageID {
		t.Fatalf("optimistic message = %+v", message)
	}
}

func TestSubmitMediaMirrorsAndStreamsIntoOutboxBlob(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "whatsapp:chat", "whatsapp", false)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		whatsappAccountID: {MediaSend: true},
	}}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	service := newSubmitTestService(t, v2, registry, blobs)
	content := []byte("media bytes")

	submission, err := SubmitMedia(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, MediaInput{
		ConversationID: "whatsapp:chat",
		Content:        bytes.NewReader(content),
		Filename:       "photo.jpg",
		MIME:           "image/jpeg",
		Caption:        "caption",
		IdempotencyKey: "submit-media-key",
	})
	if err != nil {
		t.Fatalf("SubmitMedia(): %v", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	attachment, err := outbox.GetOutboxAttachment(context.Background(), submission.OutboxID)
	if err != nil {
		t.Fatalf("GetOutboxAttachment(): %v", err)
	}
	if attachment.Filename != "photo.jpg" || attachment.MIME != "image/jpeg" || attachment.SizeBytes != int64(len(content)) {
		t.Fatalf("attachment = %+v", attachment)
	}
	reader, err := blobs.Open(blob.BlobRef{Hash: attachment.BlobHash})
	if err != nil {
		t.Fatalf("blobs.Open(): %v", err)
	}
	defer reader.Close()
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll(blob): %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("blob = %q, want %q", got, content)
	}
}

func TestSubmitFacadeRejectsArchivesAndMissingCapabilitiesBeforeEnqueue(t *testing.T) {
	tests := []struct {
		name           string
		conversationID string
		platform       string
		caps           bridge.CapabilitySet
	}{
		{name: "archive platform", conversationID: "archive", platform: "imessage", caps: bridge.CapabilitySet{TextSend: true}},
		{name: "live platform without text capability", conversationID: "google-chat", platform: "sms"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			legacy := openLegacyTestStore(t)
			v2 := openV2TestStore(t)
			seedLegacyConversation(t, legacy, test.conversationID, test.platform, false)
			registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
				googleAccountID: test.caps,
			}}
			service := newSubmitTestService(t, v2, registry, nil)
			_, err := SubmitText(context.Background(), Deps{
				Legacy: legacy, V2: v2, Service: service, Registry: registry,
			}, TextInput{
				ConversationID: test.conversationID,
				Body:           "must not enqueue",
				IdempotencyKey: "unsupported-key",
			})
			if !errors.Is(err, ErrPlatformNotSendable) {
				t.Fatalf("SubmitText() error = %v, want ErrPlatformNotSendable", err)
			}
			pending, listErr := service.ListPending(context.Background(), messaging.ListPendingQuery{Limit: 10})
			if listErr != nil {
				t.Fatalf("ListPending(): %v", listErr)
			}
			if len(pending) != 0 {
				t.Fatalf("pending = %+v, want empty", pending)
			}
		})
	}
}

func TestSubmitTextRejectsCrossConversationReplyAsUnavailable(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-chat-a", "sms", false)
	seedLegacyConversation(t, legacy, "google-chat-b", "sms", false)
	if err := legacy.UpsertMessage(&db.Message{
		MessageID:      "parent-in-b",
		ConversationID: "google-chat-b",
		Body:           "parent",
		TimestampMS:    1_900_000_000_000,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertMessage(reply): %v", err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)

	_, err := SubmitText(context.Background(), Deps{
		Legacy: legacy, V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: "google-chat-a",
		Body:           "reply",
		ReplyToID:      "parent-in-b",
		IdempotencyKey: "cross-conversation-reply",
	})
	if !errors.Is(err, ErrReplyTargetUnavailable) {
		t.Fatalf("SubmitText() error = %v, want ErrReplyTargetUnavailable", err)
	}
}

var dbMessageForSubmitTest = db.Message{
	MessageID:      "google-parent",
	ConversationID: "google-chat",
	Body:           "parent body",
	TimestampMS:    1_900_000_000_000,
	SourcePlatform: "sms",
}

type submitTestRegistry struct {
	caps map[string]bridge.CapabilitySet
}

func (r submitTestRegistry) Snapshot(string) (bridge.Snapshot, bool) { return bridge.Snapshot{}, false }

func (r submitTestRegistry) Acquire(context.Context, string, bridge.Capability) (*bridge.DispatchLease, error) {
	return nil, bridge.ErrCapabilityUnavailable
}

func (r submitTestRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	return r.caps[accountID]
}

func newSubmitTestService(
	t *testing.T,
	store *sqlite.Store,
	registry bridge.Registry,
	blobs *blob.BlobStore,
) *messaging.MessageService {
	t.Helper()
	service, err := messaging.NewMessageService(
		store,
		registry,
		blobs,
		messaging.SystemClock{},
		messaging.CryptoIDSource{},
	)
	if err != nil {
		t.Fatalf("NewMessageService(): %v", err)
	}
	return service
}

func TestSubmitTextSignalReplyIdempotentAfterLaterBareIngest(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	if err := v2.UpsertAccount(sqlite.Account{
		AccountID: signalAccountID, BridgeKey: "signal_cli", DisplayName: "Signal",
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatalf("v2.UpsertAccount(signal): %v", err)
	}
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: "signal-self-submit", AccountID: signalAccountID,
		Kind: "e164", CanonicalValue: "+15550009999", RawValue: "+15550009999",
		DisplayName: "Me", IsSelf: true, MetadataJSON: "{}",
		CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatalf("v2.UpsertIdentity(self): %v", err)
	}
	const convID = "signal:+15551230000"
	const bareTS = "1700000009999"
	seedLegacyConversation(t, legacy, convID, "signal", false)
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "signal:" + bareTS, ConversationID: convID,
		Body: "quoted peer text", TimestampMS: 1_700_000_009_999,
		SourcePlatform: "signal", SourceID: bareTS,
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		signalAccountID: {TextSend: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	// First submission runs before ingest has written a bare-ID v2 copy.
	first, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: convID, Body: "reply text", ReplyToID: "signal:" + bareTS,
		IdempotencyKey: "sig-retry-key-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(first): %v", err)
	}

	// Ingest subsequently writes a qualifying bare-ID copy with a sender identity.
	const senderID = "identity-signal-later"
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: senderID, AccountID: signalAccountID, Kind: sqlite.IdentityKind("phone"),
		CanonicalValue: "+15551230000", RawValue: "+15551230000", DisplayName: "Peer",
		MetadataJSON: "{}", CreatedAtMS: 1_700_000_009_999, UpdatedAtMS: 1_700_000_009_999,
	}); err != nil {
		t.Fatalf("UpsertIdentity(): %v", err)
	}
	s := senderID
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "v2-ingested-bare-later", ConversationID: convID, AccountID: signalAccountID,
		RemoteMessageID: bareTS, SenderIdentityID: &s, Direction: sqlite.MessageDirectionIncoming,
		Body: "quoted peer text", State: sqlite.MessageStateActive, OccurredAtMS: 1_700_000_009_999,
	})

	// Retrying the identical request with the same key must deduplicate instead of 409.
	retry, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: convID, Body: "reply text", ReplyToID: "signal:" + bareTS,
		IdempotencyKey: "sig-retry-key-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(retry after bare ingest): %v", err)
	}
	if !retry.Deduplicated || retry.OutboxID != first.OutboxID {
		t.Fatalf("retry = %+v, want deduplicated %q", retry, first.OutboxID)
	}
}

func TestSubmitTextRefusesAdoptedGoogleThreadWithoutPeerRoster(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	const emptyConvID = "google-empty-roster-migrated"
	seedLegacyConversation(t, legacy, emptyConvID, "sms", false)
	bridgeKey, displayName := accountBootstrap(googleAccountID)
	if _, err := v2.EnsureAccount(sqlite.Account{
		AccountID: googleAccountID, BridgeKey: bridgeKey, DisplayName: displayName,
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
	}); err != nil {
		t.Fatalf("EnsureAccount(): %v", err)
	}
	v2ID := v2keys.DeriveID("conversation", googleAccountID, emptyConvID)
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: emptyConvID,
		Kind: sqlite.ConversationKindDirect, Title: "Degraded Empty Roster",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true, MediaSend: true},
	}}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, blobs), Registry: registry}

	if _, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: emptyConvID, Body: "cannot verify recipient", IdempotencyKey: "empty-roster-text",
	}); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SubmitText(empty roster) error = %v, want ErrConversationIdentityConflict", err)
	}
	if _, err := SubmitMedia(context.Background(), deps, MediaInput{
		ConversationID: emptyConvID, Content: bytes.NewReader([]byte("img")),
		Filename: "a.jpg", MIME: "image/jpeg", IdempotencyKey: "empty-roster-media",
	}); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SubmitMedia(empty roster) error = %v, want ErrConversationIdentityConflict", err)
	}
}

func TestSendTextAndMediaExpectedBindingPreservesReplayWhileBlockingNewSend(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	accountID, v2ConvID, err := MirrorConversation(legacy, v2, legacyID)
	if err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true, MediaSend: true},
	}}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	service := newSubmitTestService(t, v2, registry, blobs)

	// Commit one text send and one media send while the binding matches legacyID.
	textCmd := messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    accountID,
			ConversationID:               v2ConvID,
			ExpectedRemoteConversationID: legacyID,
			IdempotencyKey:               "committed-text-replay",
		},
		Body: "committed text",
	}
	firstText, err := service.SendText(context.Background(), textCmd)
	if err != nil {
		t.Fatalf("SendText(first): %v", err)
	}
	mediaBytes := []byte("committed media bytes")
	firstMedia, err := service.SendMedia(context.Background(), messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    accountID,
			ConversationID:               v2ConvID,
			ExpectedRemoteConversationID: legacyID,
			IdempotencyKey:               "committed-media-replay",
		},
		Content:  bytes.NewReader(mediaBytes),
		Filename: "photo.jpg",
		MIME:     "image/jpeg",
		Caption:  "committed media",
	})
	if err != nil {
		t.Fatalf("SendMedia(first): %v", err)
	}

	// Simulate concurrent displacement/rebind after the original sends committed.
	if _, err := v2.DisplaceConversationRemoteID(accountID, legacyID, 1_900_000_010_000); err != nil {
		t.Fatalf("DisplaceConversationRemoteID(): %v", err)
	}

	// Identical committed replays must still deduplicate cleanly through service.
	replayText, err := service.SendText(context.Background(), textCmd)
	if err != nil || !replayText.Deduplicated || replayText.OutboxID != firstText.OutboxID {
		t.Fatalf("SendText(replay after displace) = (%+v, %v), want deduplicated %q", replayText, err, firstText.OutboxID)
	}
	replayMedia, err := service.SendMedia(context.Background(), messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    accountID,
			ConversationID:               v2ConvID,
			ExpectedRemoteConversationID: legacyID,
			IdempotencyKey:               "committed-media-replay",
		},
		Content:  bytes.NewReader(mediaBytes),
		Filename: "photo.jpg",
		MIME:     "image/jpeg",
		Caption:  "committed media",
	})
	if err != nil || !replayMedia.Deduplicated || replayMedia.OutboxID != firstMedia.OutboxID {
		t.Fatalf("SendMedia(replay after displace) = (%+v, %v), want deduplicated %q", replayMedia, err, firstMedia.OutboxID)
	}

	// Brand-new intents with the stale expected binding must fail atomically with 409.
	if _, err := service.SendText(context.Background(), messaging.SendTextCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    accountID,
			ConversationID:               v2ConvID,
			ExpectedRemoteConversationID: legacyID,
			IdempotencyKey:               "new-text-after-displace",
		},
		Body: "should not send to displaced thread",
	}); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SendText(new after displace) error = %v, want ErrConversationIdentityConflict", err)
	}
	if _, err := service.SendMedia(context.Background(), messaging.SendMediaCommand{
		CommonCommand: messaging.CommonCommand{
			AccountID:                    accountID,
			ConversationID:               v2ConvID,
			ExpectedRemoteConversationID: legacyID,
			IdempotencyKey:               "new-media-after-displace",
		},
		Content:  bytes.NewReader([]byte("blocked media")),
		Filename: "blocked.jpg",
		MIME:     "image/jpeg",
	}); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SendMedia(new after displace) error = %v, want ErrConversationIdentityConflict", err)
	}

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	pending, err := outbox.ListPending(context.Background(), sqlite.ListPendingParams{Limit: 10})
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending outbox items = %d, %v; want only the 2 originally committed items", len(pending), err)
	}
}

type scriptedDispatchRegistry struct {
	adapter *scripted.Adapter
	caps    bridge.CapabilitySet
}

func (r scriptedDispatchRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	if accountID == r.adapter.AccountID() {
		return r.caps
	}
	return bridge.CapabilitySet{}
}

func (r scriptedDispatchRegistry) Snapshot(accountID string) (bridge.Snapshot, bool) {
	if accountID != r.adapter.AccountID() {
		return bridge.Snapshot{}, false
	}
	return bridge.Snapshot{
		AccountID:  accountID,
		Platform:   r.adapter.Platform(),
		State:      bridge.StateOnline,
		Generation: 1,
	}, true
}

func (r scriptedDispatchRegistry) Acquire(
	ctx context.Context,
	accountID string,
	cap bridge.Capability,
) (*bridge.DispatchLease, error) {
	if accountID != r.adapter.AccountID() {
		return nil, bridge.ErrCapabilityUnavailable
	}
	return &bridge.DispatchLease{
		AccountID:  accountID,
		Platform:   r.adapter.Platform(),
		Generation: 1,
		Ctx:        ctx,
		Text:       r.adapter,
		Media:      r.adapter,
	}, nil
}

func TestAdoptedGoogleQueuedTextAndMediaRefuseDispatchWhenRosterClearedOrReplaced(t *testing.T) {
	for _, tc := range []struct {
		name          string
		repopulateBob bool
	}{
		{name: "cleared to empty before dispatch", repopulateBob: false},
		{name: "cleared to empty then repopulated with Bob before dispatch", repopulateBob: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			const legacyID = "google-migrated"
			v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
			adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
			registry := scriptedDispatchRegistry{
				adapter: adapter,
				caps:    bridge.CapabilitySet{TextSend: true, MediaSend: true},
			}
			blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
			if err != nil {
				t.Fatalf("blob.New(): %v", err)
			}
			service := newSubmitTestService(t, v2, registry, blobs)
			deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

			// Both text and media submissions succeed while Alice's migrated peer roster is present.
			textSub, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: legacyID,
				Body:           "queued text to Alice",
				IdempotencyKey: "queued-google-text-roster-clear",
			})
			if err != nil {
				t.Fatalf("SubmitText(): %v", err)
			}
			mediaSub, err := SubmitMedia(context.Background(), deps, MediaInput{
				ConversationID: legacyID,
				Content:        bytes.NewReader([]byte("queued image")),
				Filename:       "alice.jpg",
				MIME:           "image/jpeg",
				Caption:        "queued photo to Alice",
				IdempotencyKey: "queued-google-media-roster-clear",
			})
			if err != nil {
				t.Fatalf("SubmitMedia(): %v", err)
			}

			// Step 2: an empty live snapshot clears the peer roster.
			if err := v2.ReplaceConversationParticipants(v2ConvID, nil); err != nil {
				t.Fatalf("ReplaceConversationParticipants(clear): %v", err)
			}

			// Step 3 (Alice -> empty -> Bob): a second snapshot repopulates the same conversation with Bob.
			if tc.repopulateBob {
				const bobIdentityID = "identity-google-bob-replacement"
				if err := v2.UpsertIdentity(sqlite.Identity{
					IdentityID: bobIdentityID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
					CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
					MetadataJSON: "{}", CreatedAtMS: 1_900_000_030_000, UpdatedAtMS: 1_900_000_030_000,
				}); err != nil {
					t.Fatalf("UpsertIdentity(bob): %v", err)
				}
				if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
					AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobIdentityID,
					Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
				}}); err != nil {
					t.Fatalf("ReplaceConversationParticipants(bob): %v", err)
				}
			}

			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(): %v", err)
			}
			if got := adapter.TextRequests(); len(got) != 0 {
				t.Fatalf("scripted Google text sends = %+v, want 0", got)
			}
			if got := adapter.MediaRequests(); len(got) != 0 {
				t.Fatalf("scripted Google media sends = %+v, want 0", got)
			}
			for _, outboxID := range []string{textSub.OutboxID, mediaSub.OutboxID} {
				delivery, err := service.Get(context.Background(), outboxID)
				if err != nil {
					t.Fatalf("service.Get(%q): %v", outboxID, err)
				}
				if delivery.State != messaging.OutboxRejected || delivery.ErrorCode != "google_roster_changed" {
					t.Fatalf("delivery %q = %+v, want rejected/google_roster_changed", outboxID, delivery)
				}
			}
		})
	}
}

type hookReader struct {
	data   *bytes.Reader
	onRead func()
	fired  bool
}

func (r *hookReader) Read(p []byte) (int, error) {
	if !r.fired && r.onRead != nil {
		r.fired = true
		r.onRead()
	}
	return r.data.Read(p)
}

func TestSubmitMediaRejectsRosterSwapDuringBlobUpload(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {MediaSend: true},
	}}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	service := newSubmitTestService(t, v2, registry, blobs)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	reader := &hookReader{
		data: bytes.NewReader([]byte("media payload bytes")),
		onRead: func() {
			// Simulate Alice -> empty -> Bob while blobs.Put is streaming.
			if err := v2.ReplaceConversationParticipants(v2ConvID, nil); err != nil {
				t.Errorf("clear participants during upload: %v", err)
				return
			}
			const bobID = "identity-bob-mid-upload"
			if err := v2.UpsertIdentity(sqlite.Identity{
				IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
				MetadataJSON: "{}", CreatedAtMS: 1_900_000_040_000, UpdatedAtMS: 1_900_000_040_000,
			}); err != nil {
				t.Errorf("upsert bob during upload: %v", err)
				return
			}
			if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
				AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
				Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
			}}); err != nil {
				t.Errorf("replace with bob during upload: %v", err)
			}
		},
	}

	_, err = SubmitMedia(context.Background(), deps, MediaInput{
		ConversationID: legacyID,
		Content:        reader,
		Filename:       "mid-swap.jpg",
		MIME:           "image/jpeg",
		IdempotencyKey: "media-mid-upload-swap",
	})
	if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SubmitMedia(roster swap during upload) error = %v, want ErrConversationIdentityConflict", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	pending, err := outbox.ListPending(context.Background(), sqlite.ListPendingParams{Limit: 10})
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending outbox items after mid-upload roster swap = %+v, %v; want 0", pending, err)
	}
}

func TestSubmitMediaAllowsLateUnflaggedOwnerDuringBlobUpload(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-group-late-owner-media"
	const ts = int64(1_900_000_050_000)
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	aliceID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550001111")
	carolID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550003333")
	lateOwnerID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550009393")

	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: legacyID,
		Name:           "Alice and Carol",
		IsGroup:        true,
		Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Carol","phone":"+15550003333"},{"name":"Me","phone":"+15550009393","isMe":true}]`,
		LastMessageTS:  ts,
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy.UpsertConversation(): %v", err)
	}
	for _, id := range []sqlite.Identity{
		{IdentityID: aliceID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice", MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
		{IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol", MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
	} {
		if err := v2.UpsertIdentity(id); err != nil {
			t.Fatalf("v2.UpsertIdentity(%s): %v", id.DisplayName, err)
		}
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: v2ConvID, AccountID: googleAccountID, RemoteConversationID: legacyID,
		Kind: sqlite.ConversationKindGroup, Title: "Alice and Carol",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: ts, UpdatedAtMS: ts,
	}); err != nil {
		t.Fatalf("v2.UpsertConversation(): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{
		{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
	}); err != nil {
		t.Fatalf("v2.ReplaceConversationParticipants(initial): %v", err)
	}

	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {MediaSend: true},
	}}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	service := newSubmitTestService(t, v2, registry, blobs)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	reader := &hookReader{
		data: bytes.NewReader([]byte("media payload bytes")),
		onRead: func() {
			// Live ingest adds the unflagged owner (recorded in SelfKeys from legacy)
			// to v2 while blobs.Put is streaming the attachment.
			if err := v2.UpsertIdentity(sqlite.Identity{
				IdentityID: lateOwnerID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550009393", RawValue: "+15550009393", DisplayName: "Me", IsSelf: false,
				MetadataJSON: "{}", CreatedAtMS: ts + 500, UpdatedAtMS: ts + 500,
			}); err != nil {
				t.Errorf("upsert late owner during upload: %v", err)
				return
			}
			if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{
				{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
				{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: lateOwnerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
			}); err != nil {
				t.Errorf("add late owner during upload: %v", err)
			}
		},
	}

	sub, err := SubmitMedia(context.Background(), deps, MediaInput{
		ConversationID: legacyID,
		Content:        reader,
		Filename:       "late-owner.jpg",
		MIME:           "image/jpeg",
		IdempotencyKey: "media-late-unflagged-owner",
	})
	if err != nil {
		t.Fatalf("SubmitMedia(late unflagged owner during upload) error = %v, want nil", err)
	}
	if sub.OutboxID == "" {
		t.Fatal("expected non-empty outbox_id")
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	row, err := outbox.FindByIdempotencyKey(context.Background(), googleAccountID, "media-late-unflagged-owner")
	if err != nil || row.State != sqlite.OutboxQueued {
		t.Fatalf("FindByIdempotencyKey(late owner media) = (%+v, %v), want queued", row, err)
	}
	target, err := row.ExpectedTarget()
	if err != nil || target == nil || len(target.SelfKeys) == 0 {
		t.Fatalf("ExpectedTarget() = (%+v, %v), want preserved SelfKeys", target, err)
	}
}

type hookTextSender struct {
	calls int
	send  func(ctx context.Context, req bridge.TextRequest) (bridge.SendResult, error)
}

func (s *hookTextSender) SendText(ctx context.Context, req bridge.TextRequest) (bridge.SendResult, error) {
	s.calls++
	return s.send(ctx, req)
}

type hookDispatchRegistry struct {
	accountID string
	platform  bridge.Platform
	text      bridge.TextSender
	caps      bridge.CapabilitySet
	onAcquire func() error
}

func (r hookDispatchRegistry) Capabilities(accountID string) bridge.CapabilitySet {
	if accountID == r.accountID {
		return r.caps
	}
	return bridge.CapabilitySet{}
}

func (r hookDispatchRegistry) Snapshot(accountID string) (bridge.Snapshot, bool) {
	if accountID != r.accountID {
		return bridge.Snapshot{}, false
	}
	return bridge.Snapshot{
		AccountID:  accountID,
		Platform:   r.platform,
		State:      bridge.StateOnline,
		Generation: 1,
	}, true
}

func (r hookDispatchRegistry) Acquire(
	ctx context.Context,
	accountID string,
	cap bridge.Capability,
) (*bridge.DispatchLease, error) {
	if accountID != r.accountID {
		return nil, bridge.ErrCapabilityUnavailable
	}
	if r.onAcquire != nil {
		if err := r.onAcquire(); err != nil {
			return nil, err
		}
	}
	return &bridge.DispatchLease{
		AccountID:  accountID,
		Platform:   r.platform,
		Generation: 1,
		Ctx:        ctx,
		Text:       r.text,
	}, nil
}

func TestRetryableNotDispatchedRejectsWhenRosterSwapsDuringInFlightLookup(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)

	sender := &hookTextSender{
		send: func(ctx context.Context, req bridge.TextRequest) (bridge.SendResult, error) {
			// While the lookup is in flight (transport_called_at_ms already set),
			// ingest clears the roster and installs Bob, then the lookup fails
			// transiently with DispatchNotCalled.
			if err := v2.ReplaceConversationParticipants(v2ConvID, nil); err != nil {
				t.Errorf("clear participants in flight: %v", err)
			}
			const bobID = "identity-bob-inflight"
			if err := v2.UpsertIdentity(sqlite.Identity{
				IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
				MetadataJSON: "{}", CreatedAtMS: 1_900_000_050_000, UpdatedAtMS: 1_900_000_050_000,
			}); err != nil {
				t.Errorf("upsert bob in flight: %v", err)
			}
			if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
				AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
				Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
			}}); err != nil {
				t.Errorf("install bob in flight: %v", err)
			}
			return bridge.SendResult{}, bridge.OpError{
				Class:     bridge.FailureTransient,
				Operation: "send_text",
				Dispatch:  bridge.DispatchNotCalled,
				RetryAt:   time.Now().Add(-time.Second),
				Cause:     errors.New("temporary lookup timeout"),
			}
		},
	}
	registry := hookDispatchRegistry{
		accountID: googleAccountID,
		platform:  bridge.PlatformGoogle,
		text:      sender,
		caps:      bridge.CapabilitySet{TextSend: true},
	}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID,
		Body:           "must not retry to Bob",
		IdempotencyKey: "inflight-lookup-swap-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(1): %v", err)
	}
	delivery, err := service.Get(context.Background(), sub.OutboxID)
	if err != nil {
		t.Fatalf("service.Get(): %v", err)
	}
	if delivery.State != messaging.OutboxRejected || delivery.ErrorCode != "google_roster_changed" {
		t.Fatalf("delivery after in-flight swap = %+v, want rejected/google_roster_changed", delivery)
	}
	// A second dispatch pass must not retry against Bob.
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(2): %v", err)
	}
	if sender.calls != 1 {
		t.Fatalf("transport calls = %d, want 1 (no retry to Bob)", sender.calls)
	}
}

func TestSubmitTextRejectsRosterSwapAfterVerification(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	swapped := false
	afterGoogleRosterVerified = func(lID, v2ID string) {
		if lID != legacyID || swapped {
			return
		}
		swapped = true
		if err := v2.ReplaceConversationParticipants(v2ConvID, nil); err != nil {
			t.Errorf("clear participants after verify: %v", err)
			return
		}
		const bobID = "identity-bob-after-verify"
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
			MetadataJSON: "{}", CreatedAtMS: 1_900_000_060_000, UpdatedAtMS: 1_900_000_060_000,
		}); err != nil {
			t.Errorf("upsert bob after verify: %v", err)
			return
		}
		if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
			AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
			Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
		}}); err != nil {
			t.Errorf("install bob after verify: %v", err)
		}
	}
	t.Cleanup(func() { afterGoogleRosterVerified = nil })

	_, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID,
		Body:           "must not enqueue for Bob",
		IdempotencyKey: "after-verify-swap-1",
	})
	if !swapped {
		t.Fatal("afterGoogleRosterVerified hook did not fire")
	}
	if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SubmitText(swap after verify) error = %v, want ErrConversationIdentityConflict", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	pending, err := outbox.ListPending(context.Background(), sqlite.ListPendingParams{Limit: 10})
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending outbox items after swap = %+v, %v; want 0", pending, err)
	}
}

func TestAdoptedGoogleDirectToGroupRefusesQueuedAndInFlightSend(t *testing.T) {
	upgradeDirectToGroup := func(t *testing.T, v2 *sqlite.Store, v2ConvID, legacyID string) {
		t.Helper()
		alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
		if err != nil {
			t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
		}
		const bobID = "identity-bob-group-upgrade"
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
			MetadataJSON: "{}", CreatedAtMS: 1_900_000_070_000, UpdatedAtMS: 1_900_000_070_000,
		}); err != nil {
			t.Fatalf("UpsertIdentity(Bob): %v", err)
		}
		conv, err := v2.GetConversation(v2ConvID)
		if err != nil {
			t.Fatalf("GetConversation(): %v", err)
		}
		conv.Kind = sqlite.ConversationKindGroup
		conv.UpdatedAtMS = 1_900_000_070_000
		if err := v2.UpsertConversation(conv); err != nil {
			t.Fatalf("UpsertConversation(group): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(Alice+Bob): %v", err)
		}
	}

	t.Run("queued direct send rejects when upgraded to group sharing Alice", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-migrated"
		v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
		registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
		service := newSubmitTestService(t, v2, registry, nil)
		deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: legacyID, Body: "private note for Alice only", IdempotencyKey: "direct-to-group-queued",
		})
		if err != nil {
			t.Fatalf("SubmitText(): %v", err)
		}
		upgradeDirectToGroup(t, v2, v2ConvID, legacyID)

		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(): %v", err)
		}
		if got := adapter.TextRequests(); len(got) != 0 {
			t.Fatalf("group received private direct send: %+v", got)
		}
		delivery, err := service.Get(context.Background(), sub.OutboxID)
		if err != nil || delivery.State != messaging.OutboxRejected || delivery.ErrorCode != "google_roster_changed" {
			t.Fatalf("delivery = (%+v, %v), want rejected/google_roster_changed", delivery, err)
		}
	})

	t.Run("in-flight retryable lookup rejects when upgraded to group sharing Alice", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-migrated"
		v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		sender := &hookTextSender{
			send: func(ctx context.Context, req bridge.TextRequest) (bridge.SendResult, error) {
				upgradeDirectToGroup(t, v2, v2ConvID, legacyID)
				return bridge.SendResult{}, bridge.OpError{
					Class:     bridge.FailureTransient,
					Operation: "send_text",
					Dispatch:  bridge.DispatchNotCalled,
					RetryAt:   time.Now().Add(-time.Second),
					Cause:     errors.New("temporary lookup timeout"),
				}
			},
		}
		registry := hookDispatchRegistry{
			accountID: googleAccountID, platform: bridge.PlatformGoogle,
			text: sender, caps: bridge.CapabilitySet{TextSend: true},
		}
		service := newSubmitTestService(t, v2, registry, nil)
		deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: legacyID, Body: "private note in flight", IdempotencyKey: "direct-to-group-inflight",
		})
		if err != nil {
			t.Fatalf("SubmitText(): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(1): %v", err)
		}
		delivery, err := service.Get(context.Background(), sub.OutboxID)
		if err != nil || delivery.State != messaging.OutboxRejected || delivery.ErrorCode != "google_roster_changed" {
			t.Fatalf("delivery = (%+v, %v), want rejected/google_roster_changed", delivery, err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(2): %v", err)
		}
		if sender.calls != 1 {
			t.Fatalf("transport calls = %d, want 1 (no retry into group)", sender.calls)
		}
	})
}

func TestSendAgainRefusesAfterGoogleRosterChangedToReplacement(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: legacyID, Body: "private note to Alice", IdempotencyKey: "send-again-orig-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(): %v", err)
	}
	// Trigger Alice -> empty -> Bob replacement, rejecting sub with google_roster_changed.
	if err := v2.ReplaceConversationParticipants(v2ConvID, nil); err != nil {
		t.Fatalf("clear participants: %v", err)
	}
	const bobID = "identity-bob-send-again"
	if err := v2.UpsertIdentity(sqlite.Identity{
		IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
		CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
		MetadataJSON: "{}", CreatedAtMS: 1_900_000_080_000, UpdatedAtMS: 1_900_000_080_000,
	}); err != nil {
		t.Fatalf("UpsertIdentity(Bob): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
		AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
		Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
	}}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(Bob): %v", err)
	}

	if _, err := service.SendAgain(context.Background(), sub.OutboxID, "send-again-to-bob"); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SendAgain(after replacement) error = %v, want ErrConversationIdentityConflict", err)
	}
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	pending, err := outbox.ListPending(context.Background(), sqlite.ListPendingParams{Limit: 10})
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending outbox rows after refused SendAgain = %+v, %v; want 0", pending, err)
	}
	orig, err := outbox.FindByID(context.Background(), sub.OutboxID)
	if err != nil || orig.State != sqlite.OutboxRejected || orig.ErrorCode == nil || *orig.ErrorCode != "google_roster_changed" {
		t.Fatalf("original outbox item = (%+v, %v), want rejected/google_roster_changed", orig, err)
	}
}

func TestMarkTransportCalledRejectsOverlappingGroupSwapBeforeTransport(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const grpLegacyID = "google-group-mtc-swap"
	grpV2ID := v2keys.DeriveID("conversation", googleAccountID, grpLegacyID)
	alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
	if err != nil {
		t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
	}
	const carolID = "id-carol-mtc"
	const bobID = "id-bob-mtc"
	for _, peer := range []struct{ id, phone, name string }{
		{carolID, "+15550003333", "Carol"},
		{bobID, "+15550002222", "Bob"},
	} {
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: peer.id, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: peer.phone, RawValue: peer.phone, DisplayName: peer.name,
			MetadataJSON: "{}", CreatedAtMS: 1_900_000_000_000, UpdatedAtMS: 1_900_000_000_000,
		}); err != nil {
			t.Fatalf("UpsertIdentity(%s): %v", peer.name, err)
		}
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: grpV2ID, AccountID: googleAccountID, RemoteConversationID: grpLegacyID,
		Kind: sqlite.ConversationKindGroup, Title: "Alice + Carol",
		NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
		CreatedAtMS: 1_900_000_000_000, UpdatedAtMS: 1_900_000_000_000,
	}); err != nil {
		t.Fatalf("UpsertConversation(group): %v", err)
	}
	if err := v2.ReplaceConversationParticipants(grpV2ID, []sqlite.ConversationParticipant{
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(Alice+Carol): %v", err)
	}
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: grpLegacyID, Name: "Alice + Carol", IsGroup: true,
		Participants:  `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"}]`,
		LastMessageTS: 1_900_000_000_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("legacy UpsertConversation(group): %v", err)
	}

	adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
	registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
	service := newSubmitTestService(t, v2, registry, nil)
	deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

	sub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: grpLegacyID, Body: "for Alice+Carol only", IdempotencyKey: "grp-mtc-overlap-1",
	})
	if err != nil {
		t.Fatalf("SubmitText(group): %v", err)
	}

	// Claim the lease (simulating dispatch past expectedTargetMismatch), then
	// swap {Alice, Carol} -> {Bob, Carol} before MarkTransportCalled runs.
	// Carol overlaps so ReplaceConversationParticipants does not reject the lease,
	// yet MarkTransportCalled MUST reject against expected_target_json!
	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	leases, err := outbox.LeaseDue(context.Background(), sqlite.LeaseRequest{
		Owner: "worker-test", Now: time.Now(), Duration: time.Minute, Limit: 10,
	})
	if err != nil || len(leases) != 1 || leases[0].OutboxID != sub.OutboxID {
		t.Fatalf("LeaseDue() = (%+v, %v), want 1 lease for %q", leases, err, sub.OutboxID)
	}
	if err := v2.ReplaceConversationParticipants(grpV2ID, []sqlite.ConversationParticipant{
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
	}); err != nil {
		t.Fatalf("ReplaceConversationParticipants(Bob+Carol): %v", err)
	}
	err = outbox.MarkTransportCalled(context.Background(), sqlite.Attempt{
		OutboxID:                     sub.OutboxID,
		LeaseToken:                   *leases[0].LeaseToken,
		AttemptToken:                 sub.OutboxID + ":" + *leases[0].LeaseToken,
		ConnectionGeneration:         1,
		StartedAt:                    time.Now(),
		ExpectedRemoteConversationID: grpLegacyID,
	})
	if !errors.Is(err, sqlite.ErrExpectedTargetChanged) {
		t.Fatalf("MarkTransportCalled(overlapping group swap) error = %v, want ErrExpectedTargetChanged", err)
	}
	// Also verify a matching adopted group send carries ExactPeers=true to transport.
	if err := v2.ReplaceConversationParticipants(grpV2ID, []sqlite.ConversationParticipant{
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		{AccountID: googleAccountID, ConversationID: grpV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
	}); err != nil {
		t.Fatalf("restore Alice+Carol: %v", err)
	}
	adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-grp-exact-ok", AcceptedAt: time.Now(), EchoExpected: true})
	if _, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: grpLegacyID, Body: "exact peers flag check", IdempotencyKey: "grp-exact-flag-1",
	}); err != nil {
		t.Fatalf("SubmitText(exact flag): %v", err)
	}
	if _, err := service.DispatchDue(context.Background(), 10); err != nil {
		t.Fatalf("DispatchDue(exact flag): %v", err)
	}
	reqs := adapter.TextRequests()
	if len(reqs) != 1 || !reqs[0].Conversation.ExactPeers {
		t.Fatalf("dispatched adopted group text requests = %+v, want 1 with ExactPeers=true", reqs)
	}
}

func TestConcurrentRosterRejectionDoesNotAbortUnrelatedDispatchBatch(t *testing.T) {
	for _, tc := range []struct {
		name               string
		failNextAcquireErr error
	}{
		{name: "reject_pre_call", failNextAcquireErr: nil},
		{name: "release_unavailable", failNextAcquireErr: bridge.ErrCapabilityUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			const aliceLegacyID = "google-migrated"
			aliceV2ID := v2keys.DeriveID("conversation", googleAccountID, aliceLegacyID)
			const healthyLegacyID = "google-after-cutover"

			swapped := false
			failNextAcquire := false
			sender := &hookTextSender{
				send: func(ctx context.Context, req bridge.TextRequest) (bridge.SendResult, error) {
					if req.Conversation.RemoteID == healthyLegacyID && !swapped {
						swapped = true
						// Reject Alice's leased row concurrently while batch is mid-flight.
						if err := v2.ReplaceConversationParticipants(aliceV2ID, nil); err != nil {
							t.Errorf("clear Alice roster mid-batch: %v", err)
						}
						if tc.failNextAcquireErr != nil {
							failNextAcquire = true
						}
					}
					return bridge.SendResult{RemoteMessageID: "gm-batch-ok-" + tc.name + "-" + req.Conversation.RemoteID, AcceptedAt: time.Now(), EchoExpected: true}, nil
				},
			}
			registry := hookDispatchRegistry{
				accountID: googleAccountID, platform: bridge.PlatformGoogle,
				text: sender, caps: bridge.CapabilitySet{TextSend: true},
				onAcquire: func() error {
					if failNextAcquire {
						failNextAcquire = false
						return tc.failNextAcquireErr
					}
					return nil
				},
			}
			service := newSubmitTestService(t, v2, registry, nil)
			deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}

			// Queue healthy send 1 first (clears Alice's roster while Alice's lease is already held
			// in the same batch), then Alice's send, then healthy send 3 AFTER Alice's so we prove
			// Alice's concurrent rejection does not abort lease 3 even when Acquire returns unavailable.
			firstHealthy, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: healthyLegacyID, Body: "healthy-1", IdempotencyKey: "batch-healthy-1-" + tc.name,
				NotBefore: time.Now().Add(-3 * time.Second),
			})
			if err != nil {
				t.Fatalf("SubmitText(healthy-1): %v", err)
			}
			aliceSub, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: aliceLegacyID, Body: "alice-cleared-mid-batch", IdempotencyKey: "batch-alice-2-" + tc.name,
				NotBefore: time.Now().Add(-2 * time.Second),
			})
			if err != nil {
				t.Fatalf("SubmitText(alice): %v", err)
			}
			thirdHealthy, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: healthyLegacyID, Body: "healthy-3", IdempotencyKey: "batch-healthy-3-" + tc.name,
				NotBefore: time.Now().Add(-1 * time.Second),
			})
			if err != nil {
				t.Fatalf("SubmitText(healthy-3): %v", err)
			}

			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(batch/%s) returned error %v, want nil (concurrent rejection must not abort unrelated leases)", tc.name, err)
			}
			if !swapped {
				t.Fatal("mid-batch roster clear did not fire")
			}
			if failNextAcquire {
				t.Fatal("unavailable Acquire error was not exercised on Alice's lease")
			}
			for _, id := range []string{firstHealthy.OutboxID, thirdHealthy.OutboxID} {
				d, err := service.Get(context.Background(), id)
				if err != nil || d.State != messaging.OutboxConfirmed {
					t.Fatalf("healthy send %q = (%+v, %v), want confirmed in same batch", id, d, err)
				}
			}
			aliceDelivery, err := service.Get(context.Background(), aliceSub.OutboxID)
			if err != nil || aliceDelivery.State != messaging.OutboxRejected || aliceDelivery.ErrorCode != "google_roster_changed" {
				t.Fatalf("Alice send = (%+v, %v), want rejected/google_roster_changed", aliceDelivery, err)
			}
		})
	}
}

func TestSendAgainAfterVerifiedSameRecipientRebindAndDisplacement(t *testing.T) {
	for _, mode := range []string{"adopted", "native"} {
		t.Run(mode, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			const legacyID = "google-migrated"
			v2ConvID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
			adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
			registry := scriptedDispatchRegistry{
				adapter: adapter,
				caps:    bridge.CapabilitySet{TextSend: true},
			}
			service := newSubmitTestService(t, v2, registry, nil)

			var sub messaging.Submission
			var err error
			if mode == "adopted" {
				sub, err = SubmitText(context.Background(), Deps{
					Legacy: legacy, V2: v2, Service: service, Registry: registry,
				}, TextInput{
					ConversationID: legacyID, Body: "resend after same-recipient rebind",
					IdempotencyKey: "send-again-rebind-orig-" + mode,
				})
			} else {
				sub, err = SubmitTextV2(context.Background(), NativeDeps{
					V2: v2, Service: service, Registry: registry,
				}, TextInput{
					ConversationID: v2ConvID, Body: "resend after same-recipient rebind",
					IdempotencyKey: "send-again-rebind-orig-" + mode,
				})
			}
			if err != nil {
				t.Fatalf("initial submit (%s): %v", mode, err)
			}

			// Displace the conversation so the queued intent rejects cleanly.
			nowMS := time.Now().UnixMilli()
			if _, err := v2.DisplaceConversationRemoteID(googleAccountID, legacyID, nowMS+1000); err != nil {
				t.Fatalf("DisplaceConversationRemoteID(): %v", err)
			}
			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(displaced): %v", err)
			}
			rejected, err := service.Get(context.Background(), sub.OutboxID)
			if err != nil || rejected.State != messaging.OutboxRejected {
				t.Fatalf("rejected delivery = (%+v, %v), want rejected", rejected, err)
			}

			// 1. While still displaced, SendAgain must fail with ErrInvalidState.
			if _, err := service.SendAgain(context.Background(), sub.OutboxID, "send-again-displaced-"+mode); !errors.Is(err, messaging.ErrInvalidState) {
				t.Fatalf("SendAgain(while displaced) error = %v, want ErrInvalidState", err)
			}

			// 2. Rebind to a new live remote ID with the SAME verified Alice roster: SendAgain succeeds!
			const newRemoteID = "2655"
			if err := v2.ReassignConversationRemoteID(googleAccountID, newRemoteID, v2ConvID, nowMS+2000); err != nil {
				t.Fatalf("ReassignConversationRemoteID(): %v", err)
			}
			adapter.EnqueueTextResult(bridge.SendResult{
				RemoteMessageID: "gm-resent-rebound-" + mode,
				AcceptedAt:      time.Now(),
				EchoExpected:    true,
			})
			resent, err := service.SendAgain(context.Background(), sub.OutboxID, "send-again-rebound-"+mode)
			if err != nil {
				t.Fatalf("SendAgain(after same-recipient rebind/%s): %v", mode, err)
			}
			if _, err := service.DispatchDue(context.Background(), 10); err != nil {
				t.Fatalf("DispatchDue(resent): %v", err)
			}
			confirmed, err := service.Get(context.Background(), resent.OutboxID)
			if err != nil || confirmed.State != messaging.OutboxConfirmed {
				t.Fatalf("resent delivery = (%+v, %v), want confirmed", confirmed, err)
			}
			reqs := adapter.TextRequests()
			if len(reqs) != 1 || reqs[0].Conversation.RemoteID != newRemoteID {
				t.Fatalf("dispatched requests = %+v, want 1 to rebound RemoteID %q", reqs, newRemoteID)
			}

			// 3. Displacing the conversation after the successor committed must STILL
			// allow an identical idempotent replay of SendAgain(sub, key), while a
			// brand-new key fails with ErrInvalidState.
			if _, err := v2.DisplaceConversationRemoteID(googleAccountID, newRemoteID, nowMS+2500); err != nil {
				t.Fatalf("DisplaceConversationRemoteID(after commit): %v", err)
			}
			replayDisplaced, err := service.SendAgain(context.Background(), sub.OutboxID, "send-again-rebound-"+mode)
			if err != nil {
				t.Fatalf("SendAgain(replay after displacement/%s): %v", mode, err)
			}
			if !replayDisplaced.Deduplicated || replayDisplaced.OutboxID != resent.OutboxID {
				t.Fatalf("replayDisplaced = %+v, want deduplicated %q", replayDisplaced, resent.OutboxID)
			}
			if _, err := service.SendAgain(context.Background(), sub.OutboxID, "send-again-new-while-displaced-"+mode); !errors.Is(err, messaging.ErrInvalidState) {
				t.Fatalf("SendAgain(new key while displaced/%s) error = %v, want ErrInvalidState", mode, err)
			}

			// 4. Rebind back and swap the roster to Bob: identical replay still returns
			// the committed successor, while a brand-new key refuses with ErrConversationIdentityConflict.
			if err := v2.ReassignConversationRemoteID(googleAccountID, "2656", v2ConvID, nowMS+2800); err != nil {
				t.Fatalf("ReassignConversationRemoteID(2656): %v", err)
			}
			bobID := "identity-bob-rebind-reject-" + mode
			if err := v2.UpsertIdentity(sqlite.Identity{
				IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15559998888", RawValue: "+15559998888", DisplayName: "Bob",
				MetadataJSON: "{}", CreatedAtMS: nowMS + 3000, UpdatedAtMS: nowMS + 3000,
			}); err != nil {
				t.Fatalf("UpsertIdentity(Bob): %v", err)
			}
			if err := v2.ReplaceConversationParticipants(v2ConvID, []sqlite.ConversationParticipant{{
				AccountID: googleAccountID, ConversationID: v2ConvID, IdentityID: bobID,
				Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true,
			}}); err != nil {
				t.Fatalf("ReplaceConversationParticipants(Bob): %v", err)
			}
			replayReplaced, err := service.SendAgain(context.Background(), sub.OutboxID, "send-again-rebound-"+mode)
			if err != nil {
				t.Fatalf("SendAgain(replay after replacement/%s): %v", mode, err)
			}
			if !replayReplaced.Deduplicated || replayReplaced.OutboxID != resent.OutboxID {
				t.Fatalf("replayReplaced = %+v, want deduplicated %q", replayReplaced, resent.OutboxID)
			}
			if _, err := service.SendAgain(context.Background(), sub.OutboxID, "send-again-replacement-"+mode); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
				t.Fatalf("SendAgain(after replacement/%s) error = %v, want ErrConversationIdentityConflict", mode, err)
			}
		})
	}
}
