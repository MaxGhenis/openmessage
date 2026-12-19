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
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestSubmitTextV2ResolvesAccountFromV2ConversationAndForwardsCommand(t *testing.T) {
	v2 := openV2TestStore(t)
	seedNativeConversation(t, v2, "native-account", "v2-conversation")
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID:       "v2-parent",
		ConversationID:  "v2-conversation",
		AccountID:       "native-account",
		RemoteMessageID: "remote-parent",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "parent",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_900_000_000_000,
	})
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		"native-account": {TextSend: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)
	notBefore := time.Now().Add(2 * time.Hour).Truncate(time.Millisecond)

	submission, err := SubmitTextV2(context.Background(), NativeDeps{
		V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: "v2-conversation",
		Body:           "native reply",
		ReplyToID:      "v2-parent",
		IdempotencyKey: "native-text-key",
		NotBefore:      notBefore,
	})
	if err != nil {
		t.Fatalf("SubmitTextV2(): %v", err)
	}
	if submission.State != messaging.OutboxQueued || submission.ScheduledFor.UnixMilli() != notBefore.UnixMilli() {
		t.Fatalf("submission = %+v, want queued at %v", submission, notBefore)
	}
	deduplicated, err := SubmitTextV2(context.Background(), NativeDeps{
		V2: v2, Service: service, Registry: registry,
	}, TextInput{
		ConversationID: "v2-conversation",
		Body:           "native reply",
		ReplyToID:      "v2-parent",
		IdempotencyKey: "native-text-key",
		NotBefore:      notBefore,
	})
	if err != nil {
		t.Fatalf("SubmitTextV2(deduplicate): %v", err)
	}
	if !deduplicated.Deduplicated ||
		deduplicated.OutboxID != submission.OutboxID ||
		deduplicated.LocalMessageID != submission.LocalMessageID {
		t.Fatalf("deduplicated submission = %+v, want identities from %+v", deduplicated, submission)
	}

	repository, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	message, err := repository.GetMessage(context.Background(), submission.LocalMessageID)
	if err != nil {
		t.Fatalf("GetMessage(): %v", err)
	}
	if message.AccountID != "native-account" ||
		message.ConversationID != "v2-conversation" ||
		message.Body != "native reply" ||
		message.ReplyToRemoteID == nil ||
		*message.ReplyToRemoteID != "remote-parent" {
		t.Fatalf("optimistic message = %+v", message)
	}
}

func TestSubmitMediaV2ResolvesAccountFromV2ConversationAndForwardsCommand(t *testing.T) {
	v2 := openV2TestStore(t)
	seedNativeConversation(t, v2, "native-media-account", "v2-media-conversation")
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID:       "v2-media-parent",
		ConversationID:  "v2-media-conversation",
		AccountID:       "native-media-account",
		RemoteMessageID: "remote-media-parent",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "media parent",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_900_000_000_001,
	})
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		"native-media-account": {MediaSend: true},
	}}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	service := newSubmitTestService(t, v2, registry, blobs)
	content := []byte("native media bytes")
	notBefore := time.Now().Add(3 * time.Hour).Truncate(time.Millisecond)

	submission, err := SubmitMediaV2(context.Background(), NativeDeps{
		V2: v2, Service: service, Registry: registry,
	}, MediaInput{
		ConversationID: "v2-media-conversation",
		Content:        bytes.NewReader(content),
		Filename:       "native.jpg",
		MIME:           "image/jpeg",
		Caption:        "native caption",
		ReplyToID:      "v2-media-parent",
		IdempotencyKey: "native-media-key",
		NotBefore:      notBefore,
	})
	if err != nil {
		t.Fatalf("SubmitMediaV2(): %v", err)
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
	if message.AccountID != "native-media-account" ||
		message.ConversationID != "v2-media-conversation" ||
		message.Body != "native caption" ||
		message.ReplyToRemoteID == nil ||
		*message.ReplyToRemoteID != "remote-media-parent" {
		t.Fatalf("optimistic message = %+v", message)
	}

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	attachment, err := outbox.GetOutboxAttachment(context.Background(), submission.OutboxID)
	if err != nil {
		t.Fatalf("GetOutboxAttachment(): %v", err)
	}
	if attachment.Filename != "native.jpg" ||
		attachment.MIME != "image/jpeg" ||
		attachment.SizeBytes != int64(len(content)) {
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

func TestSubmitV2RejectsMissingCapabilitiesBeforeEnqueue(t *testing.T) {
	tests := []struct {
		name   string
		submit func(context.Context, NativeDeps) error
	}{
		{
			name: "text",
			submit: func(ctx context.Context, deps NativeDeps) error {
				_, err := SubmitTextV2(ctx, deps, TextInput{
					ConversationID: "v2-conversation",
					Body:           "must not enqueue",
					IdempotencyKey: "unsupported-text-key",
				})
				return err
			},
		},
		{
			name: "media",
			submit: func(ctx context.Context, deps NativeDeps) error {
				_, err := SubmitMediaV2(ctx, deps, MediaInput{
					ConversationID: "v2-conversation",
					Content:        bytes.NewReader([]byte("must not enqueue")),
					IdempotencyKey: "unsupported-media-key",
				})
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			v2 := openV2TestStore(t)
			seedNativeConversation(t, v2, "native-account", "v2-conversation")
			registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{}}
			service := newSubmitTestService(t, v2, registry, nil)

			err := test.submit(context.Background(), NativeDeps{
				V2: v2, Service: service, Registry: registry,
			})
			if !errors.Is(err, ErrPlatformNotSendable) {
				t.Fatalf("submit error = %v, want ErrPlatformNotSendable", err)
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

func TestSubmitTextV2ValidatesReplyTargetByV2MessageID(t *testing.T) {
	v2 := openV2TestStore(t)
	seedNativeConversation(t, v2, "native-account", "conversation-a")
	seedNativeConversation(t, v2, "native-account", "conversation-b")
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID:       "parent-in-b",
		ConversationID:  "conversation-b",
		AccountID:       "native-account",
		RemoteMessageID: "remote-parent-in-b",
		Direction:       sqlite.MessageDirectionIncoming,
		Body:            "parent",
		State:           sqlite.MessageStateActive,
		OccurredAtMS:    1_900_000_000_000,
	})
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		"native-account": {TextSend: true},
	}}
	service := newSubmitTestService(t, v2, registry, nil)

	for _, replyToID := range []string{"parent-in-b", "missing-v2-message"} {
		t.Run(replyToID, func(t *testing.T) {
			_, err := SubmitTextV2(context.Background(), NativeDeps{
				V2: v2, Service: service, Registry: registry,
			}, TextInput{
				ConversationID: "conversation-a",
				Body:           "reply",
				ReplyToID:      replyToID,
				IdempotencyKey: "reply-" + replyToID,
			})
			if !errors.Is(err, ErrReplyTargetUnavailable) {
				t.Fatalf("SubmitTextV2() error = %v, want ErrReplyTargetUnavailable", err)
			}
		})
	}
}

func TestSubmitV2ValidatesDependenciesBeforeReadingConversation(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
		deps NativeDeps
	}{
		{name: "nil context", deps: NativeDeps{}},
		{name: "nil store", ctx: context.Background(), deps: NativeDeps{}},
		{name: "nil service", ctx: context.Background(), deps: NativeDeps{V2: openV2TestStore(t)}},
		{
			name: "nil registry",
			ctx:  context.Background(),
			deps: NativeDeps{V2: openV2TestStore(t), Service: &messaging.MessageService{}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := SubmitTextV2(test.ctx, test.deps, TextInput{ConversationID: "does-not-matter"})
			if err == nil {
				t.Fatal("SubmitTextV2() succeeded, want dependency error")
			}
		})
	}
}

func seedNativeConversation(t *testing.T, store *sqlite.Store, accountID, conversationID string) {
	t.Helper()
	nowMS := time.Now().UnixMilli()
	if err := store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   "native-test",
		DisplayName: accountID,
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  "{}",
		CreatedAtMS: nowMS,
		UpdatedAtMS: nowMS,
	}); err != nil {
		t.Fatalf("UpsertAccount(%q): %v", accountID, err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       conversationID,
		AccountID:            accountID,
		RemoteConversationID: "remote-" + conversationID,
		Kind:                 sqlite.ConversationKindDirect,
		Title:                conversationID,
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          nowMS,
		UpdatedAtMS:          nowMS,
	}); err != nil {
		t.Fatalf("UpsertConversation(%q): %v", conversationID, err)
	}
}

func TestSubmitV2GooglePersistsExpectedTargetForDerivedConversations(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const legacyID = "google-migrated"
	_, v2ConvID, err := MirrorConversation(legacy, v2, legacyID)
	if err != nil || v2ConvID == legacyID {
		t.Fatalf("MirrorConversation(%q) = (%q, %v), want derived v2 ID", legacyID, v2ConvID, err)
	}
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true, MediaSend: true},
	}}
	blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("blob.New(): %v", err)
	}
	service := newSubmitTestService(t, v2, registry, blobs)
	deps := NativeDeps{V2: v2, Service: service, Registry: registry}

	textSub, err := SubmitTextV2(context.Background(), deps, TextInput{
		ConversationID: v2ConvID,
		Body:           "native google text",
		IdempotencyKey: "native-google-expected-text",
	})
	if err != nil {
		t.Fatalf("SubmitTextV2(): %v", err)
	}
	mediaSub, err := SubmitMediaV2(context.Background(), deps, MediaInput{
		ConversationID: v2ConvID,
		Content:        bytes.NewReader([]byte("native google media")),
		Filename:       "photo.jpg",
		MIME:           "image/jpeg",
		Caption:        "native google caption",
		IdempotencyKey: "native-google-expected-media",
	})
	if err != nil {
		t.Fatalf("SubmitMediaV2(): %v", err)
	}

	outbox, err := sqlite.NewOutboxRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewOutboxRepository(): %v", err)
	}
	for _, outboxID := range []string{textSub.OutboxID, mediaSub.OutboxID} {
		row, err := outbox.FindByID(context.Background(), outboxID)
		if err != nil {
			t.Fatalf("FindByID(%q): %v", outboxID, err)
		}
		if row.ExpectedTargetJSON == nil {
			t.Fatalf("outbox %q ExpectedTargetJSON = nil, want persisted target snapshot", outboxID)
		}
		target, err := sqlite.ParseExpectedTarget(row.ExpectedTargetJSON)
		if err != nil || target == nil || target.RemoteConversationID != legacyID || len(target.PeerIdentityIDs) != 1 || len(target.PeerKeys) != 1 {
			t.Fatalf("outbox %q parsed expected target = (%+v, %v), want remote=%q with 1 peer", outboxID, target, err, legacyID)
		}
		if target.ExactPeers {
			t.Fatalf("outbox %q ExactPeers = true, want false for native v2 send", outboxID)
		}
	}
}

func TestSubmitMediaV2NativeGroupOverlapDuringUploadSucceedsWhileReplacementFails(t *testing.T) {
	cases := []struct {
		name        string
		mutatePeers func(t *testing.T, v2 *sqlite.Store, convID, aliceID, carolID, bobID, daveID string)
		wantErr     error
	}{
		{
			name: "member joins during upload succeeds under ordinary group overlap",
			mutatePeers: func(t *testing.T, v2 *sqlite.Store, convID, aliceID, carolID, bobID, _ string) {
				if err := v2.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
					{AccountID: googleAccountID, ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
					{AccountID: googleAccountID, ConversationID: convID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
					{AccountID: googleAccountID, ConversationID: convID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
				}); err != nil {
					t.Errorf("ReplaceConversationParticipants(join Bob): %v", err)
				}
			},
			wantErr: nil,
		},
		{
			name: "disjoint replacement during upload fails with ErrConversationIdentityConflict",
			mutatePeers: func(t *testing.T, v2 *sqlite.Store, convID, _, _, bobID, daveID string) {
				if err := v2.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
					{AccountID: googleAccountID, ConversationID: convID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
					{AccountID: googleAccountID, ConversationID: convID, IdentityID: daveID, Role: sqlite.ParticipantRoleMember, DisplayName: "Dave", IsActive: true},
				}); err != nil {
					t.Errorf("ReplaceConversationParticipants(replace Bob+Dave): %v", err)
				}
			},
			wantErr: sqlite.ErrConversationIdentityConflict,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, v2 := openMigratedTestStores(t)
			nowMS := time.Now().UnixMilli()
			convID := "v2-native-group-" + tc.name
			if err := v2.UpsertConversation(sqlite.Conversation{
				ConversationID:       convID,
				AccountID:            googleAccountID,
				RemoteConversationID: "google-native-group-" + tc.name,
				Kind:                 sqlite.ConversationKindGroup,
				Title:                "Alice + Carol",
				NotificationMode:     sqlite.NotificationModeAll,
				MetadataJSON:         "{}",
				CreatedAtMS:          nowMS,
				UpdatedAtMS:          nowMS,
			}); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}
			addPeer := func(id, number, name string) {
				if err := v2.UpsertIdentity(sqlite.Identity{
					IdentityID: id, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
					CanonicalValue: number, RawValue: number, DisplayName: name,
					MetadataJSON: "{}", CreatedAtMS: nowMS, UpdatedAtMS: nowMS,
				}); err != nil {
					t.Fatalf("UpsertIdentity(%s): %v", name, err)
				}
			}
			alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
			if err != nil {
				t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
			}
			aliceID := alice.IdentityID
			carolID, bobID, daveID := "nat-carol", "nat-bob", "nat-dave"
			addPeer(carolID, "+15550003333", "Carol")
			addPeer(bobID, "+15550002222", "Bob")
			addPeer(daveID, "+15550004444", "Dave")
			if err := v2.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
				{AccountID: googleAccountID, ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: googleAccountID, ConversationID: convID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
			}); err != nil {
				t.Fatalf("ReplaceConversationParticipants(initial): %v", err)
			}

			registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
				googleAccountID: {MediaSend: true},
			}}
			blobs, err := blob.New(filepath.Join(t.TempDir(), "blobs"))
			if err != nil {
				t.Fatalf("blob.New(): %v", err)
			}
			service := newSubmitTestService(t, v2, registry, blobs)
			deps := NativeDeps{V2: v2, Service: service, Registry: registry}

			reader := &hookReader{
				data: bytes.NewReader([]byte("native media upload bytes")),
				onRead: func() {
					tc.mutatePeers(t, v2, convID, aliceID, carolID, bobID, daveID)
				},
			}
			sub, err := SubmitMediaV2(context.Background(), deps, MediaInput{
				ConversationID: convID,
				Content:        reader,
				Filename:       "group.jpg",
				MIME:           "image/jpeg",
				IdempotencyKey: "native-group-upload-" + tc.name,
			})
			if !reader.fired {
				t.Fatal("hookReader did not fire during SubmitMediaV2")
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("SubmitMediaV2() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("SubmitMediaV2() error = %v, want nil", err)
			}
			if sub.State != messaging.OutboxQueued {
				t.Fatalf("submission = %+v, want queued", sub)
			}
		})
	}
}
