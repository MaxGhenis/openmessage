package v2wire

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

func TestAccountForConversationUsesLegacyRoutingPredicates(t *testing.T) {
	legacy := openLegacyTestStore(t)
	for _, conversation := range []*db.Conversation{
		{ConversationID: "whatsapp:prefixed", SourcePlatform: "sms"},
		{ConversationID: "signal:+15551230000", SourcePlatform: "sms"},
		{ConversationID: "signal-group:group-id", SourcePlatform: "sms", IsGroup: true},
		{ConversationID: "stored-whatsapp", SourcePlatform: "whatsapp"},
		{ConversationID: "stored-signal", SourcePlatform: "signal"},
		{ConversationID: "stored-google", SourcePlatform: "sms"},
		{ConversationID: "stored-imessage", SourcePlatform: "imessage"},
		{ConversationID: "stored-gchat", SourcePlatform: "gchat"},
	} {
		if err := legacy.UpsertConversation(conversation); err != nil {
			t.Fatalf("UpsertConversation(%q): %v", conversation.ConversationID, err)
		}
	}

	tests := []struct {
		conversationID string
		wantAccountID  string
		wantErr        error
	}{
		{conversationID: "whatsapp:prefixed", wantAccountID: whatsappAccountID},
		{conversationID: "signal:+15551230000", wantAccountID: signalAccountID},
		{conversationID: "signal-group:group-id", wantAccountID: signalAccountID},
		{conversationID: "stored-whatsapp", wantAccountID: whatsappAccountID},
		{conversationID: "stored-signal", wantAccountID: signalAccountID},
		{conversationID: "stored-google", wantAccountID: googleAccountID},
		{conversationID: "stored-imessage", wantErr: ErrPlatformNotSendable},
		{conversationID: "stored-gchat", wantErr: ErrPlatformNotSendable},
	}
	for _, test := range tests {
		t.Run(test.conversationID, func(t *testing.T) {
			got, err := AccountForConversation(legacy, test.conversationID)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("AccountForConversation() error = %v, want %v", err, test.wantErr)
			}
			if got != test.wantAccountID {
				t.Fatalf("AccountForConversation() = %q, want %q", got, test.wantAccountID)
			}
		})
	}
}

func TestMirrorConversationCreatesPerAccountDevicesAndCursors(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "whatsapp:chat", "whatsapp", false)
	seedLegacyConversation(t, legacy, "signal-group:chat", "signal", true)

	for _, test := range []struct {
		conversationID string
		accountID      string
		bridgeKey      string
		kind           sqlite.ConversationKind
	}{
		{conversationID: "whatsapp:chat", accountID: whatsappAccountID, bridgeKey: "whatsmeow", kind: sqlite.ConversationKindDirect},
		{conversationID: "signal-group:chat", accountID: signalAccountID, bridgeKey: "signal_cli", kind: sqlite.ConversationKindGroup},
	} {
		accountID, conversationID, err := MirrorConversation(legacy, v2, test.conversationID)
		if err != nil {
			t.Fatalf("MirrorConversation(%q): %v", test.conversationID, err)
		}
		if accountID != test.accountID || conversationID != test.conversationID {
			t.Fatalf("MirrorConversation(%q) = (%q,%q), want (%q,%q)", test.conversationID, accountID, conversationID, test.accountID, test.conversationID)
		}
		account, err := v2.GetAccount(test.accountID)
		if err != nil {
			t.Fatalf("GetAccount(%q): %v", test.accountID, err)
		}
		if account.BridgeKey != test.bridgeKey || account.Mode != sqlite.AccountModeLive || !account.Enabled {
			t.Fatalf("mirrored account = %+v", account)
		}
		conversation, err := v2.GetConversation(test.conversationID)
		if err != nil {
			t.Fatalf("GetConversation(%q): %v", test.conversationID, err)
		}
		if conversation.AccountID != test.accountID ||
			conversation.RemoteConversationID != test.conversationID ||
			conversation.Kind != test.kind {
			t.Fatalf("mirrored conversation = %+v", conversation)
		}
		device, err := v2.GetDevice(localDeviceID(test.accountID))
		if err != nil {
			t.Fatalf("GetDevice(%q): %v", localDeviceID(test.accountID), err)
		}
		if device.AccountID != test.accountID || device.Kind != sqlite.DeviceKindLocalInstallation {
			t.Fatalf("mirrored device = %+v", device)
		}

		const readAtMS int64 = 1_910_000_000_000
		if err := MirrorReadCursor(context.Background(), legacy, v2, test.conversationID, readAtMS); err != nil {
			t.Fatalf("MirrorReadCursor(%q): %v", test.conversationID, err)
		}
		cursor, err := v2.GetReadCursor(localDeviceID(test.accountID), test.conversationID)
		if err != nil {
			t.Fatalf("GetReadCursor(%q): %v", test.conversationID, err)
		}
		if cursor.AccountID != test.accountID || cursor.LastReadAtMS != readAtMS || cursor.LastReadMessageID != nil {
			t.Fatalf("mirrored cursor = %+v", cursor)
		}
	}

	first, err := v2.GetDevice(localDeviceID(whatsappAccountID))
	if err != nil {
		t.Fatalf("GetDevice(WhatsApp) after Signal mirror: %v", err)
	}
	if first.AccountID != whatsappAccountID {
		t.Fatalf("WhatsApp device account = %q, want %q", first.AccountID, whatsappAccountID)
	}
}

func TestMirrorReplyTargetDerivesRemoteIDsAndTypedErrors(t *testing.T) {
	tests := []struct {
		name           string
		conversationID string
		platform       string
		message        *db.Message
		wantRemoteID   string
		wantErr        error
	}{
		{
			name:           "google message id",
			conversationID: "google-chat",
			platform:       "sms",
			message:        &db.Message{MessageID: "google-remote", Body: "google body", TimestampMS: 1_900_000_000_001},
			wantRemoteID:   "google-remote",
		},
		{
			name:           "whatsapp source id",
			conversationID: "whatsapp:chat",
			platform:       "whatsapp",
			message:        &db.Message{MessageID: "whatsapp:wa-remote", SourceID: "wa-remote", Body: "wa body", TimestampMS: 1_900_000_000_002},
			wantRemoteID:   "wa-remote",
		},
		{
			name:           "signal full legacy id",
			conversationID: "signal:+15551230000",
			platform:       "signal",
			message:        &db.Message{MessageID: "signal:1700000000123", SourceID: "1700000000123", Body: "signal body", TimestampMS: 1_700_000_000_123},
			wantRemoteID:   "signal:1700000000123",
		},
		{
			name:           "signal local unavailable",
			conversationID: "signal:+15551230000",
			platform:       "signal",
			message:        &db.Message{MessageID: "signal:local:abc", SourceID: "local:abc", Body: "signal body", TimestampMS: 1_900_000_000_003},
			wantErr:        ErrReplyTargetUnavailable,
		},
		{
			name:           "whatsapp missing source",
			conversationID: "whatsapp:chat",
			platform:       "whatsapp",
			message:        &db.Message{MessageID: "whatsapp:missing", Body: "wa body", TimestampMS: 1_900_000_000_004},
			wantErr:        ErrReplyTargetUnavailable,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			legacy := openLegacyTestStore(t)
			v2 := openV2TestStore(t)
			seedLegacyConversation(t, legacy, test.conversationID, test.platform, false)
			test.message.ConversationID = test.conversationID
			test.message.SourcePlatform = test.platform
			if err := legacy.UpsertMessage(test.message); err != nil {
				t.Fatalf("UpsertMessage(): %v", err)
			}

			messageID, err := MirrorReplyTarget(legacy, v2, test.message.MessageID)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("MirrorReplyTarget() error = %v, want %v", err, test.wantErr)
			}
			if test.wantErr != nil {
				return
			}
			repository, err := sqlite.NewMessageRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewMessageRepository(): %v", err)
			}
			got, err := repository.GetMessage(context.Background(), messageID)
			if err != nil {
				t.Fatalf("GetMessage(%q): %v", messageID, err)
			}
			if got.RemoteMessageID != test.wantRemoteID || got.Body != test.message.Body || got.SenderIdentityID != nil {
				t.Fatalf("mirrored reply target = %+v, want remote %q", got, test.wantRemoteID)
			}
		})
	}
}

func TestMirrorReplyTargetReturnsExistingNaturalKeyMessageID(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "whatsapp:chat", "whatsapp", false)
	legacyMessage := &db.Message{
		MessageID: "whatsapp:remote-existing", ConversationID: "whatsapp:chat",
		SourcePlatform: "whatsapp", SourceID: "remote-existing",
		Body: "already present", TimestampMS: 1_900_000_000_010,
	}
	if err := legacy.UpsertMessage(legacyMessage); err != nil {
		t.Fatalf("legacy UpsertMessage(): %v", err)
	}
	if _, _, err := MirrorConversation(legacy, v2, legacyMessage.ConversationID); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	const existingLocalID = "existing-v2-message"
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: existingLocalID, ConversationID: legacyMessage.ConversationID,
		AccountID: whatsappAccountID, RemoteMessageID: legacyMessage.SourceID,
		Direction: sqlite.MessageDirectionOutgoing, Body: legacyMessage.Body,
		State: sqlite.MessageStateActive, OccurredAtMS: legacyMessage.TimestampMS,
	})

	got, err := MirrorReplyTarget(legacy, v2, legacyMessage.MessageID)
	if err != nil {
		t.Fatalf("MirrorReplyTarget(): %v", err)
	}
	if got != existingLocalID {
		t.Fatalf("MirrorReplyTarget() = %q, want existing %q", got, existingLocalID)
	}
}

func TestMirrorReplyTargetSignalBareIDReuse(t *testing.T) {
	const convID = "signal:+15551230000"
	const senderID = "identity-signal-peer"

	cases := []struct {
		name         string
		seedBare     bool
		direction    sqlite.MessageDirection
		withSender   bool
		wantReused   bool
		wantRemoteID string
	}{
		{
			name:     "reuses existing outgoing bare-id target",
			seedBare: true, direction: sqlite.MessageDirectionOutgoing, withSender: false,
			wantReused: true, wantRemoteID: "1700000000501",
		},
		{
			name:     "reuses existing incoming bare-id target with sender",
			seedBare: true, direction: sqlite.MessageDirectionIncoming, withSender: true,
			wantReused: true, wantRemoteID: "1700000000502",
		},
		{
			name:     "keeps signal prefix when incoming bare-id target lacks sender",
			seedBare: true, direction: sqlite.MessageDirectionIncoming, withSender: false,
			wantReused: false, wantRemoteID: "signal:1700000000503",
		},
		{
			name:       "keeps signal prefix when no bare-id target exists",
			seedBare:   false,
			wantReused: false, wantRemoteID: "signal:1700000000504",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			legacy := openLegacyTestStore(t)
			v2 := openV2TestStore(t)
			seedLegacyConversation(t, legacy, convID, "signal", false)
			if _, _, err := MirrorConversation(legacy, v2, convID); err != nil {
				t.Fatalf("MirrorConversation(): %v", err)
			}
			ts := int64(1700000000501 + i)
			bareID := strconv.FormatInt(ts, 10)
			legacyMsg := &db.Message{
				MessageID:      "signal:" + bareID,
				ConversationID: convID,
				SourcePlatform: "signal",
				SourceID:       bareID,
				IsFromMe:       tc.direction == sqlite.MessageDirectionOutgoing,
				Body:           "quoted signal text",
				TimestampMS:    ts,
			}
			if err := legacy.UpsertMessage(legacyMsg); err != nil {
				t.Fatalf("legacy UpsertMessage(): %v", err)
			}
			const existingLocalID = "v2-migrated-signal-target"
			if tc.seedBare {
				var senderPtr *string
				if tc.withSender {
					if err := v2.UpsertIdentity(sqlite.Identity{
						IdentityID:     senderID,
						AccountID:      signalAccountID,
						Kind:           sqlite.IdentityKind("phone"),
						CanonicalValue: "+15551230000",
						RawValue:       "+15551230000",
						DisplayName:    "Peer",
						MetadataJSON:   "{}",
						CreatedAtMS:    ts,
						UpdatedAtMS:    ts,
					}); err != nil {
						t.Fatalf("UpsertIdentity(): %v", err)
					}
					s := senderID
					senderPtr = &s
				}
				projectV2TestMessage(t, v2, sqlite.Message{
					MessageID:        existingLocalID,
					ConversationID:   convID,
					AccountID:        signalAccountID,
					RemoteMessageID:  bareID,
					SenderIdentityID: senderPtr,
					Direction:        tc.direction,
					Body:             legacyMsg.Body,
					State:            sqlite.MessageStateActive,
					OccurredAtMS:     ts,
				})
			}

			gotID, err := MirrorReplyTarget(legacy, v2, legacyMsg.MessageID)
			if err != nil {
				t.Fatalf("MirrorReplyTarget(): %v", err)
			}
			repo, err := sqlite.NewMessageRepository(v2, time.Now)
			if err != nil {
				t.Fatalf("NewMessageRepository(): %v", err)
			}
			gotMsg, err := repo.GetMessage(context.Background(), gotID)
			if err != nil {
				t.Fatalf("GetMessage(%q): %v", gotID, err)
			}
			if tc.wantReused {
				if gotID != existingLocalID {
					t.Fatalf("MirrorReplyTarget() = %q, want reused %q", gotID, existingLocalID)
				}
				all, err := repo.ListMessagesByConversation(context.Background(), convID, 0, "", 10)
				if err != nil || len(all) != 1 {
					t.Fatalf("v2 messages in thread = %d, %v; want 1 (no legacy-reply copy)", len(all), err)
				}
			} else {
				if !strings.HasPrefix(gotID, "legacy-reply-remote:") || gotMsg.RemoteMessageID != tc.wantRemoteID {
					t.Fatalf("MirrorReplyTarget() = %q (remote %q), want legacy-reply copy with remote %q", gotID, gotMsg.RemoteMessageID, tc.wantRemoteID)
				}
			}
		})
	}
}

func openLegacyTestStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func openV2TestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func seedLegacyConversation(t *testing.T, store *db.Store, conversationID, platform string, group bool) {
	t.Helper()
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Conversation " + conversationID,
		IsGroup:        group,
		Participants:   `[]`,
		LastMessageTS:  1_900_000_000_000,
		SourcePlatform: platform,
	}); err != nil {
		t.Fatalf("UpsertConversation(%q): %v", conversationID, err)
	}
}

func projectV2TestMessage(t *testing.T, store *sqlite.Store, message sqlite.Message) {
	t.Helper()
	repository, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	inboxID := "inbox-" + message.MessageID
	if _, err := repository.AppendInbox(context.Background(), sqlite.InboxRecord{
		InboxID: inboxID, AccountID: message.AccountID, Generation: 1,
		DedupeKey: inboxID, Codec: "test", CodecVersion: 1, Payload: []byte("test"),
	}); err != nil {
		t.Fatalf("AppendInbox(): %v", err)
	}
	if err := repository.ProjectMessage(context.Background(), sqlite.MessageProjection{
		InboxID: inboxID,
		Message: message,
	}); err != nil {
		t.Fatalf("ProjectMessage(): %v", err)
	}
}

func TestMirrorReplyTargetResolvesGooglePlaceholders(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	const convID = "google-reply-placeholder-conv"
	seedLegacyConversation(t, legacy, convID, "sms", false)
	if _, _, err := MirrorConversation(legacy, v2, convID); err != nil {
		t.Fatal(err)
	}

	// 1. V2 projection placeholder tmp_v2_<reqID> resolves via V2 outbox to the existing V2 message.
	clock := &projectorTestClock{now: time.UnixMilli(1_900_000_001_000)}
	outbox := newProjectorTestOutbox(t, v2, clock)
	const reqID = "v2-req-reply-1"
	enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
		OutboxID: "outbox-reply-1", AccountID: googleAccountID, ConversationID: convID,
		Kind: sqlite.OutboxKindText, LocalMessageID: "v2-local-msg-1", RequestID: reqID,
		RemoteID: "canon-v2-reply-1", Body: "v2 target",
	})

	if err := legacy.UpsertMessage(&db.Message{
		MessageID: db.GoogleV2PlaceholderID(reqID), ConversationID: convID, Body: "v2 target", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1_900_000_001_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	mirroredV2, err := MirrorReplyTarget(legacy, v2, db.GoogleV2PlaceholderID(reqID))
	if err != nil || mirroredV2 != "v2-local-msg-1" {
		t.Fatalf("MirrorReplyTarget(tmp_v2_) = (%q, %v), want v2-local-msg-1", mirroredV2, err)
	}

	// 2. Legacy tmp_mx_ placeholder with NO exact echo returns ErrReplyTargetUnavailable.
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "tmp_mx_unconfirmed", ConversationID: convID, Body: "pending", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1_900_000_002_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := MirrorReplyTarget(legacy, v2, "tmp_mx_unconfirmed"); !errors.Is(err, ErrReplyTargetUnavailable) {
		t.Fatalf("MirrorReplyTarget(un-echoed tmp_) error = %v, want ErrReplyTargetUnavailable", err)
	}

	// 3. Once exact echo records canonical ID for tmp_mx_..., MirrorReplyTarget resolves canonical ID.
	if err := legacy.RegisterOutgoingTmpAlias("wire-reply-echoed", "tmp_mx_echoed"); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.StoreGoogleMessageAndReconcile(&db.Message{
		MessageID: "canon-reply-echoed", ConversationID: convID, Body: "echoed", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1_900_000_003_000, SourcePlatform: "sms",
	}, "wire-reply-echoed", false); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "tmp_mx_echoed", ConversationID: convID, Body: "echoed", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1_900_000_002_500, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	mirroredEchoed, err := MirrorReplyTarget(legacy, v2, "tmp_mx_echoed")
	if err != nil {
		t.Fatalf("MirrorReplyTarget(echoed tmp_) error = %v", err)
	}
	repo, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	gotMsg, err := repo.GetMessage(context.Background(), mirroredEchoed)
	if err != nil || gotMsg.RemoteMessageID != "canon-reply-echoed" {
		t.Fatalf("mirrored echoed target = (%+v, %v), want RemoteMessageID=canon-reply-echoed", gotMsg, err)
	}

	// 4. P3 #8: Exact echo reconciliation that already deleted the legacy tmp_ row still resolves via alias.
	if err := legacy.RegisterOutgoingTmpAlias("wire-reply-deleted", "tmp_mx_deleted"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "tmp_mx_deleted", ConversationID: convID, Body: "deleted placeholder", IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: 1_900_000_004_000, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.StoreGoogleMessageAndReconcile(&db.Message{
		MessageID: "canon-reply-deleted", ConversationID: convID, Body: "deleted placeholder", IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: 1_900_000_004_500, SourcePlatform: "sms",
	}, "wire-reply-deleted", false); err != nil {
		t.Fatal(err)
	}
	if m, _ := legacy.GetMessageByID("tmp_mx_deleted"); m != nil {
		t.Fatalf("tmp_mx_deleted should already be deleted on exact echo: %+v", m)
	}
	mirroredDeleted, err := MirrorReplyTarget(legacy, v2, "tmp_mx_deleted")
	if err != nil {
		t.Fatalf("MirrorReplyTarget(already-deleted exact tmp_) error = %v", err)
	}
	gotDeletedMsg, err := repo.GetMessage(context.Background(), mirroredDeleted)
	if err != nil || gotDeletedMsg.RemoteMessageID != "canon-reply-deleted" {
		t.Fatalf("mirrored deleted-tmp target = (%+v, %v), want RemoteMessageID=canon-reply-deleted", gotDeletedMsg, err)
	}
}

func TestMirrorReplyTargetGoogleExactEchoUsesCanonicalRowOnAdoptedThread(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const convID = "google-migrated"
	_, v2ConvID, err := MirrorConversation(legacy, v2, convID)
	if err != nil || v2ConvID == convID {
		t.Fatalf("MirrorConversation(%q) = (%q, %v), want adopted derived v2 ID", convID, v2ConvID, err)
	}

	const placeholderTS = int64(1_900_000_010_000)
	const canonicalTS = int64(1_900_000_015_500)
	if err := legacy.RegisterOutgoingTmpAlias("wire-adopted-echo", "tmp_mx_adopted"); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.StoreGoogleMessageAndReconcile(&db.Message{
		MessageID: "canon-adopted-echo", ConversationID: convID, Body: "canonical body",
		IsFromMe: true, Status: "OUTGOING_DELIVERED", TimestampMS: canonicalTS, SourcePlatform: "sms",
	}, "wire-adopted-echo", false); err != nil {
		t.Fatal(err)
	}
	// Re-insert the placeholder with a distinct timestamp/body so reverting
	// canon.ConversationID == target.ConversationID falls back to the placeholder row.
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "tmp_mx_adopted", ConversationID: convID, Body: "placeholder body",
		IsFromMe: true, Status: "OUTGOING_SENDING", TimestampMS: placeholderTS, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}

	mirroredID, err := MirrorReplyTarget(legacy, v2, "tmp_mx_adopted")
	if err != nil {
		t.Fatalf("MirrorReplyTarget(adopted exact echo): %v", err)
	}
	repo, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetMessage(context.Background(), mirroredID)
	if err != nil {
		t.Fatalf("GetMessage(%q): %v", mirroredID, err)
	}
	if got.ConversationID != v2ConvID || got.RemoteMessageID != "canon-adopted-echo" ||
		got.OccurredAtMS != canonicalTS || got.Body != "canonical body" {
		t.Fatalf("mirrored adopted canonical target = %+v, want conv=%q remote=canon-adopted-echo ts=%d body='canonical body'",
			got, v2ConvID, canonicalTS)
	}
}

func TestMirrorReplyTargetGoogleUnquotableWhitespaceSourceID(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	const convID = "google-migrated"
	_, v2ConvID, err := MirrorConversation(legacy, v2, convID)
	if err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	const paddedSourceID = " remote-padded-1 "
	if err := legacy.UpsertMessage(&db.Message{
		MessageID: "google-padded-msg", ConversationID: convID,
		Body: "migrated with padded source id", TimestampMS: 1_900_000_020_000,
		SourcePlatform: "sms", SourceID: paddedSourceID,
	}); err != nil {
		t.Fatalf("legacy UpsertMessage(): %v", err)
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "v2-migrated-padded", ConversationID: v2ConvID, AccountID: googleAccountID,
		RemoteMessageID: paddedSourceID, Direction: sqlite.MessageDirectionIncoming,
		Body: "migrated with padded source id", State: sqlite.MessageStateActive,
		OccurredAtMS: 1_900_000_020_000,
	})

	repo, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	before, err := repo.ListMessagesByConversation(context.Background(), v2ConvID, 0, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MirrorReplyTarget(legacy, v2, "google-padded-msg"); !errors.Is(err, ErrReplyTargetUnavailable) {
		t.Fatalf("MirrorReplyTarget(padded source id) error = %v, want ErrReplyTargetUnavailable", err)
	}
	after, err := repo.ListMessagesByConversation(context.Background(), v2ConvID, 0, "", 50)
	if err != nil || len(after) != len(before) {
		t.Fatalf("v2 messages after rejected padded source = %d, %v; want unchanged %d", len(after), err, len(before))
	}

	// Colliding explicit SourceID case: row 101 has SourceID 202 (migrated under
	// remote id 202), while row 303 has SourceID 101 (migrated under remote id 101).
	// Replying to legacy message 101 must be rejected as ErrReplyTargetUnavailable
	// rather than selecting row 303 via direct remote-id lookup on "101".
	for _, m := range []*db.Message{
		{MessageID: "101", ConversationID: convID, Body: "row 101", TimestampMS: 1_900_000_021_000, SourcePlatform: "sms", SourceID: "202"},
		{MessageID: "303", ConversationID: convID, Body: "row 303", TimestampMS: 1_900_000_022_000, SourcePlatform: "sms", SourceID: "101"},
	} {
		if err := legacy.UpsertMessage(m); err != nil {
			t.Fatalf("legacy UpsertMessage(%s): %v", m.MessageID, err)
		}
	}
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "v2-row-101", ConversationID: v2ConvID, AccountID: googleAccountID,
		RemoteMessageID: "202", Direction: sqlite.MessageDirectionIncoming,
		Body: "row 101", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_021_000,
	})
	projectV2TestMessage(t, v2, sqlite.Message{
		MessageID: "v2-row-303", ConversationID: v2ConvID, AccountID: googleAccountID,
		RemoteMessageID: "101", Direction: sqlite.MessageDirectionIncoming,
		Body: "row 303", State: sqlite.MessageStateActive, OccurredAtMS: 1_900_000_022_000,
	})
	if got, err := MirrorReplyTarget(legacy, v2, "101"); !errors.Is(err, ErrReplyTargetUnavailable) {
		t.Fatalf("MirrorReplyTarget(colliding source id 101) = (%q, %v), want ErrReplyTargetUnavailable (must not select v2-row-303)", got, err)
	}
}

func TestMirrorReplyTargetAcceptsSignalOutgoingCollisionFallback(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	convID := "signal:+15551234567"
	if err := legacy.UpsertConversation(&db.Conversation{
		ConversationID: convID, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: 1_700_000_000_000, Participants: `[{"name":"Taylor","number":"+15551234567"}]`,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	fallbackHash := "0123456789abcdef0123456789abcdef01234567"
	fallbackSource := "1700000000000:" + fallbackHash
	fallbackID := "signal:" + fallbackSource
	if err := legacy.UpsertMessage(&db.Message{
		MessageID:      fallbackID,
		ConversationID: convID,
		SenderNumber:   "+15551230000",
		Body:           "current account fallback",
		TimestampMS:    1_700_000_000_000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       fallbackSource,
	}); err != nil {
		t.Fatalf("UpsertMessage(fallback): %v", err)
	}
	mirroredID, err := MirrorReplyTarget(legacy, v2, fallbackID)
	if err != nil || mirroredID == "" {
		t.Fatalf("MirrorReplyTarget(%q) = (%q, %v), want non-empty mirrored id", fallbackID, mirroredID, err)
	}
	// Mismatched incoming/received row must still be rejected.
	badID := "signal:1700000000001:" + fallbackHash
	if err := legacy.UpsertMessage(&db.Message{
		MessageID:      badID,
		ConversationID: convID,
		Body:           "non-outgoing mismatch",
		TimestampMS:    1_700_000_000_001,
		Status:         "received",
		IsFromMe:       false,
		SourcePlatform: "signal",
		SourceID:       "received:" + fallbackHash,
	}); err != nil {
		t.Fatalf("UpsertMessage(bad): %v", err)
	}
	if _, err := MirrorReplyTarget(legacy, v2, badID); !errors.Is(err, ErrReplyTargetUnavailable) {
		t.Fatalf("MirrorReplyTarget(non-outgoing mismatch) = %v, want ErrReplyTargetUnavailable", err)
	}
}
