package v2wire

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/migration"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// migratedFixtureConversation is a legacy conversation present when the
// fixture store was migrated, so the v2 store holds it under a derived ID.
// platform is the legacy stored platform; accountID is the account the v2 row
// lives under (for a migrated thread, the account the migration chose).
type migratedFixtureConversation struct {
	legacyID  string
	platform  string
	accountID string
}

func (c migratedFixtureConversation) remoteID() string {
	return v2keys.NormalizeRemoteConversationID(c.platform, c.legacyID)
}

func (c migratedFixtureConversation) misrouted() bool {
	return strings.HasPrefix(c.legacyID, "signal:") && c.accountID != signalAccountID
}

var migratedFixtureConversations = []migratedFixtureConversation{
	{legacyID: "google-migrated", platform: "sms", accountID: googleAccountID},
	{legacyID: "whatsapp:15550002222@s.whatsapp.net", platform: "whatsapp", accountID: whatsappAccountID},
	{legacyID: "signal:+15550003333", platform: "signal", accountID: signalAccountID},
	// The migration normalizes this to remote ID "signal:+16505550100"; the
	// mirror must meet that row rather than mint one keyed by the spaced form.
	{legacyID: "signal:  +16505550100", platform: "signal", accountID: signalAccountID},
	// Stored as sms, so the migration files it under Google by stored platform,
	// while the mirror routes it to Signal by its prefix.
	{legacyID: "signal:  +16505550123", platform: "sms", accountID: googleAccountID},
	{legacyID: "signal:+16505550124", platform: "sms", accountID: googleAccountID},
}

// postCutoverFixtureConversations exist only in the legacy store; the migrated
// v2 store has never seen them.
var postCutoverFixtureConversations = []migratedFixtureConversation{
	{legacyID: "google-after-cutover", platform: "sms", accountID: googleAccountID},
	{legacyID: "whatsapp:15559990000@s.whatsapp.net", platform: "whatsapp", accountID: whatsappAccountID},
	{legacyID: "signal:+15559990000", platform: "signal", accountID: signalAccountID},
	{legacyID: "signal:  +16505559999", platform: "signal", accountID: signalAccountID},
}

// openMigratedTestStores runs the real migration over a small legacy store, so
// the v2 store has the shape the live install has: per-account accounts with
// the migration's bridge keys, and one current local installation device per
// account under a derived ID (not localDeviceID).
func openMigratedTestStores(t *testing.T) (*db.Store, *sqlite.Store) {
	t.Helper()
	root := t.TempDir()
	legacyPath := filepath.Join(root, "messages.db")
	legacy, err := db.New(legacyPath)
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	const baseMS int64 = 1_700_000_000_000
	for index, conversation := range migratedFixtureConversations {
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: conversation.legacyID,
			Name:           "Migrated " + conversation.platform,
			Participants:   `[]`,
			LastMessageTS:  baseMS + int64(index),
			SourcePlatform: conversation.platform,
		}); err != nil {
			t.Fatalf("legacy UpsertConversation(%q): %v", conversation.legacyID, err)
		}
	}
	for _, message := range []*db.Message{
		{MessageID: "google-message-1", ConversationID: "google-migrated", SenderNumber: "+15550001111", Body: "google", TimestampMS: baseMS, SourcePlatform: "sms"},
		{MessageID: "whatsapp:wa-1", SourceID: "wa-1", ConversationID: "whatsapp:15550002222@s.whatsapp.net", SenderNumber: "15550002222@s.whatsapp.net", Body: "whatsapp", TimestampMS: baseMS + 1, SourcePlatform: "whatsapp"},
		{MessageID: "signal:1700000000002", SourceID: "1700000000002", ConversationID: "signal:+15550003333", SenderNumber: "+15550003333", Body: "signal", TimestampMS: baseMS + 2, SourcePlatform: "signal"},
		{MessageID: "signal:1700000000003", SourceID: "1700000000003", ConversationID: "signal:  +16505550100", SenderNumber: "+16505550100", Body: "spaced signal", TimestampMS: baseMS + 3, SourcePlatform: "signal"},
		{MessageID: "google-message-misrouted", ConversationID: "signal:  +16505550123", SenderNumber: "+16505550123", Body: "stored as sms", TimestampMS: baseMS + 4, SourcePlatform: "sms"},
		{MessageID: "google-message-misrouted-2", ConversationID: "signal:+16505550124", SenderNumber: "+16505550124", Body: "also stored as sms", TimestampMS: baseMS + 5, SourcePlatform: "sms"},
	} {
		if err := legacy.UpsertMessage(message); err != nil {
			t.Fatalf("legacy UpsertMessage(%q): %v", message.MessageID, err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy store: %v", err)
	}

	staged := filepath.Join(root, "staged.sqlite3")
	report, err := migration.Transform(context.Background(), migration.Options{
		SourcePath:      legacyPath,
		TempStorePath:   staged,
		TempBlobPath:    filepath.Join(root, "blobs"),
		TargetPath:      filepath.Join(root, "target"),
		TargetStorePath: filepath.Join(root, "target", "store.sqlite3"),
		Check:           true,
	})
	if err != nil {
		t.Fatalf("migration.Transform(): %v (report=%+v)", err, report)
	}
	v2, err := sqlite.Open(staged)
	if err != nil {
		t.Fatalf("sqlite.Open(migrated): %v", err)
	}
	t.Cleanup(func() { _ = v2.Close() })
	legacy, err = db.New(legacyPath)
	if err != nil {
		t.Fatalf("reopen legacy store: %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	for _, conversation := range postCutoverFixtureConversations {
		seedLegacyConversation(t, legacy, conversation.legacyID, conversation.platform, false)
	}

	// Pin the shape the fix depends on, so a migration change cannot make
	// these tests pass vacuously.
	for _, accountID := range []string{googleAccountID, whatsappAccountID, signalAccountID} {
		device, err := v2.GetLocalInstallationDevice(context.Background(), accountID)
		if err != nil {
			t.Fatalf("migrated GetLocalInstallationDevice(%q): %v", accountID, err)
		}
		if want := v2keys.DeriveID("device", accountID, accountID+"\x1flocal"); device.DeviceID != want || !device.IsCurrent {
			t.Fatalf("migrated local device for %q = %+v, want current device %q", accountID, device, want)
		}
	}
	return legacy, v2
}

func TestMirrorOnMigratedStoreReusesMigratedLocalDevice(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	ctx := context.Background()
	for _, conversation := range postCutoverFixtureConversations {
		t.Run(conversation.legacyID, func(t *testing.T) {
			accountBefore := mustGetAccount(t, v2, conversation.accountID)
			devicesBefore := mustListDevices(t, v2, conversation.accountID)
			migratedDevice, err := v2.GetLocalInstallationDevice(ctx, conversation.accountID)
			if err != nil {
				t.Fatalf("GetLocalInstallationDevice(): %v", err)
			}

			accountID, conversationID, err := MirrorConversation(legacy, v2, conversation.legacyID)
			if err != nil {
				t.Fatalf("MirrorConversation(): %v", err)
			}
			if accountID != conversation.accountID || conversationID != conversation.legacyID {
				t.Fatalf("MirrorConversation() = (%q, %q), want (%q, %q)", accountID, conversationID, conversation.accountID, conversation.legacyID)
			}
			mirrored, err := v2.GetConversation(conversation.legacyID)
			if err != nil {
				t.Fatalf("GetConversation(): %v", err)
			}
			if want := v2keys.NormalizeRemoteConversationID(conversation.platform, conversation.legacyID); mirrored.RemoteConversationID != want {
				t.Fatalf("mirrored remote ID = %q, want the migration's normalized %q", mirrored.RemoteConversationID, want)
			}
			for _, readAtMS := range []int64{1_910_000_000_000, 1_910_000_000_500} {
				if err := MirrorReadCursor(ctx, legacy, v2, conversation.legacyID, readAtMS); err != nil {
					t.Fatalf("MirrorReadCursor(%d): %v", readAtMS, err)
				}
				cursor, err := v2.GetReadCursor(migratedDevice.DeviceID, conversation.legacyID)
				if err != nil {
					t.Fatalf("GetReadCursor(migrated device): %v", err)
				}
				if cursor.AccountID != conversation.accountID || cursor.LastReadAtMS != readAtMS {
					t.Fatalf("cursor = %+v, want account %q read at %d", cursor, conversation.accountID, readAtMS)
				}
			}

			if _, err := v2.GetDevice(localDeviceID(conversation.accountID)); !errors.Is(err, sqlite.ErrNotFound) {
				t.Fatalf("GetDevice(%q) error = %v, want ErrNotFound: the mirror minted a second local device", localDeviceID(conversation.accountID), err)
			}
			if got := mustListDevices(t, v2, conversation.accountID); !reflect.DeepEqual(got, devicesBefore) {
				t.Fatalf("devices = %+v, want unchanged %+v", got, devicesBefore)
			}
			if got := mustGetAccount(t, v2, conversation.accountID); !reflect.DeepEqual(got, accountBefore) {
				t.Fatalf("account = %+v, want unchanged %+v", got, accountBefore)
			}
		})
	}
}

// migratedOwner returns the v2 row the migration keyed a legacy thread under,
// and fails if the fixture no longer exercises a derived key.
func migratedOwner(t *testing.T, v2 *sqlite.Store, conversation migratedFixtureConversation) sqlite.Conversation {
	t.Helper()
	remoteID := conversation.remoteID()
	owner, err := v2.GetConversationByRemote(conversation.accountID, remoteID)
	if err != nil {
		t.Fatalf("GetConversationByRemote(%q): %v", conversation.legacyID, err)
	}
	if owner.ConversationID == conversation.legacyID {
		t.Fatalf("migrated conversation kept legacy ID %q; fixture no longer exercises a derived key", owner.ConversationID)
	}
	if owner.RemoteConversationID != remoteID {
		t.Fatalf("migrated remote id = %q, want normalized remote id %q", owner.RemoteConversationID, remoteID)
	}
	return owner
}

func TestMirrorOnMigratedStoreAdoptsMigratedConversationWithoutRewriting(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	ctx := context.Background()
	for _, conversation := range migratedFixtureConversations {
		t.Run(conversation.legacyID, func(t *testing.T) {
			owner := migratedOwner(t, v2, conversation)
			// Give the v2 row state the legacy mirror would overwrite if it
			// upserted its own view of the thread.
			archivedAt := owner.LastMessageAtMS + 1
			owner.Title = "v2-owned title"
			owner.Kind = sqlite.ConversationKindGroup
			owner.NotificationMode = sqlite.NotificationModeMuted
			owner.IsFavorite = true
			owner.ArchivedAtMS = &archivedAt
			owner.LastMessageAtMS += 10_000
			owner.MetadataJSON = `{"owned_by":"v2"}`
			owner.UpdatedAtMS = owner.LastMessageAtMS
			if err := v2.UpsertConversation(owner); err != nil {
				t.Fatalf("UpsertConversation(owner): %v", err)
			}
			accountBefore := mustGetAccount(t, v2, conversation.accountID)
			devicesBefore := mustListDevices(t, v2, conversation.accountID)
			device, err := v2.GetLocalInstallationDevice(ctx, conversation.accountID)
			if err != nil {
				t.Fatalf("GetLocalInstallationDevice(): %v", err)
			}

			for range 2 {
				accountID, conversationID, err := MirrorConversation(legacy, v2, conversation.legacyID)
				if conversation.misrouted() {
					if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
						t.Fatalf("MirrorConversation() error = %v, want ErrConversationIdentityConflict", err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("MirrorConversation(): %v", err)
				}
				if accountID != conversation.accountID || conversationID != owner.ConversationID {
					t.Fatalf("MirrorConversation() = (%q, %q), want the migrated row (%q, %q)",
						accountID, conversationID, conversation.accountID, owner.ConversationID)
				}
			}
			for _, readAtMS := range []int64{1_910_000_000_000, 1_910_000_000_500} {
				err := MirrorReadCursor(ctx, legacy, v2, conversation.legacyID, readAtMS)
				if conversation.misrouted() {
					if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
						t.Fatalf("MirrorReadCursor(%d) error = %v, want ErrConversationIdentityConflict", readAtMS, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("MirrorReadCursor(%d): %v", readAtMS, err)
				}
				cursor, err := v2.GetReadCursor(device.DeviceID, owner.ConversationID)
				if err != nil {
					t.Fatalf("GetReadCursor(migrated device, migrated conversation): %v", err)
				}
				if cursor.AccountID != conversation.accountID || cursor.LastReadAtMS != readAtMS {
					t.Fatalf("cursor = %+v, want account %q read at %d", cursor, conversation.accountID, readAtMS)
				}
			}

			got, err := v2.GetConversation(owner.ConversationID)
			if err != nil {
				t.Fatalf("GetConversation(owner): %v", err)
			}
			if !reflect.DeepEqual(got, owner) {
				t.Fatalf("v2 conversation = %+v, want untouched %+v", got, owner)
			}
			if _, err := v2.GetConversation(conversation.legacyID); !errors.Is(err, sqlite.ErrNotFound) {
				t.Fatalf("GetConversation(legacy id) error = %v, want ErrNotFound: the mirror added a second row for the thread", err)
			}
			if got := mustGetAccount(t, v2, conversation.accountID); !reflect.DeepEqual(got, accountBefore) {
				t.Fatalf("account = %+v, want unchanged %+v", got, accountBefore)
			}
			if got := mustListDevices(t, v2, conversation.accountID); !reflect.DeepEqual(got, devicesBefore) {
				t.Fatalf("devices = %+v, want unchanged %+v", got, devicesBefore)
			}
		})
	}
}

// TestMirrorConversationAdoptsRowIngestCreatesDuringTheMirror covers v2 ingest
// keying a thread between the mirror's lookup and its upsert: the guarded
// upsert writes nothing, and the mirror returns the ingested row.
func TestMirrorConversationAdoptsRowIngestCreatesDuringTheMirror(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	conversation := postCutoverFixtureConversations[3] // Signal with a normalized remote ID
	ingested := sqlite.Conversation{
		ConversationID:       v2keys.DeriveID("conversation", conversation.accountID, conversation.legacyID),
		AccountID:            conversation.accountID,
		RemoteConversationID: conversation.remoteID(),
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "ingested first",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          1_905_000_000_000,
		UpdatedAtMS:          1_905_000_000_000,
	}
	calls := 0
	beforeOwnedConversationUpsert = func() {
		calls++
		if err := v2.UpsertConversation(ingested); err != nil {
			t.Errorf("ingest UpsertConversation(): %v", err)
		}
	}
	t.Cleanup(func() { beforeOwnedConversationUpsert = func() {} })

	accountID, conversationID, err := MirrorConversation(legacy, v2, conversation.legacyID)
	if err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	if calls != 1 || accountID != conversation.accountID || conversationID != ingested.ConversationID {
		t.Fatalf("MirrorConversation() = (%q, %q) after %d hook calls, want the ingested row %q",
			accountID, conversationID, calls, ingested.ConversationID)
	}
	if got, err := v2.GetConversation(ingested.ConversationID); err != nil || !reflect.DeepEqual(got, ingested) {
		t.Fatalf("ingested row = %+v, %v; want untouched %+v", got, err, ingested)
	}
	if _, err := v2.GetConversation(conversation.legacyID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("GetConversation(legacy id) error = %v, want ErrNotFound", err)
	}
}

func TestSubmitTextOnMigratedStoreSendsToMigratedAndNewThreads(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true},
	}}
	deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
	owner := migratedOwner(t, v2, migratedFixtureConversations[0])

	for _, test := range []struct {
		legacyID           string
		wantConversationID string
	}{
		{legacyID: "google-after-cutover", wantConversationID: "google-after-cutover"},
		{legacyID: "google-migrated", wantConversationID: owner.ConversationID},
	} {
		submission, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: test.legacyID,
			Body:           "sent to " + test.legacyID,
			IdempotencyKey: "send-" + test.legacyID,
		})
		if err != nil {
			t.Fatalf("SubmitText(%q): %v", test.legacyID, err)
		}
		message := mustGetV2Message(t, v2, submission.LocalMessageID)
		if message.ConversationID != test.wantConversationID || message.AccountID != googleAccountID {
			t.Fatalf("queued message for %q = %+v, want conversation %q", test.legacyID, message, test.wantConversationID)
		}
		// The dispatcher addresses the transport through this column.
		conversation, err := v2.GetConversation(message.ConversationID)
		if err != nil || conversation.RemoteConversationID != test.legacyID {
			t.Fatalf("queued conversation = %+v, %v; want remote id %q", conversation, err, test.legacyID)
		}
	}
}

// TestMirrorReplyTargetOnMigratedStoreReusesMigratedMessages is a differential
// check against the real migration: the remote ID the mirror derives for a
// reply target is the one migration.Transform wrote, so the mirror returns the
// migrated message and adds none.
func TestMirrorReplyTargetOnMigratedStoreReusesMigratedMessages(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true}, whatsappAccountID: {TextSend: true}, signalAccountID: {TextSend: true},
	}}
	deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
	for index, conversation := range migratedFixtureConversations {
		t.Run(conversation.legacyID, func(t *testing.T) {
			owner := migratedOwner(t, v2, conversation)
			targets, err := legacy.GetMessagesByConversation(conversation.legacyID, 10)
			if err != nil || len(targets) != 1 {
				t.Fatalf("legacy fixture messages = %+v, %v; want one", targets, err)
			}
			target := targets[0]
			migratedMessages := listV2Messages(t, v2, owner.ConversationID)
			if len(migratedMessages) != 1 {
				t.Fatalf("migrated messages = %+v, want one", migratedMessages)
			}
			migrated := migratedMessages[0]
			ids, err := replyTargetRemoteIDs(conversation.accountID, target)
			if err != nil {
				t.Fatalf("replyTargetRemoteIDs(%q): %v", target.MessageID, err)
			}
			if ids.remote != migrated.RemoteMessageID {
				t.Fatalf("mirror remote id %q, migration wrote %q", ids.remote, migrated.RemoteMessageID)
			}

			for range 2 {
				got, err := MirrorReplyTarget(legacy, v2, target.MessageID)
				if conversation.misrouted() {
					if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
						t.Fatalf("MirrorReplyTarget(%q) error = %v, want ErrConversationIdentityConflict", target.MessageID, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("MirrorReplyTarget(%q): %v", target.MessageID, err)
				}
				if got != migrated.MessageID {
					t.Fatalf("MirrorReplyTarget(%q) = %q, want the migrated message %q", target.MessageID, got, migrated.MessageID)
				}
			}
			submission, err := SubmitText(context.Background(), deps, TextInput{
				ConversationID: conversation.legacyID,
				Body:           "reply",
				ReplyToID:      target.MessageID,
				IdempotencyKey: fmt.Sprintf("reply-%d", index),
			})
			if conversation.misrouted() {
				if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
					t.Fatalf("SubmitText(reply) error = %v, want ErrConversationIdentityConflict", err)
				}
				if count := countV2Messages(t, v2, owner.ConversationID); count != 1 {
					t.Fatalf("v2 messages in the refused thread = %d, want 1", count)
				}
				return
			}
			if err != nil {
				t.Fatalf("SubmitText(reply): %v", err)
			}
			queued := mustGetV2Message(t, v2, submission.LocalMessageID)
			if queued.ReplyToRemoteID == nil || *queued.ReplyToRemoteID != migrated.RemoteMessageID {
				t.Fatalf("queued reply = %+v, want reply to remote %q", queued, migrated.RemoteMessageID)
			}
			// The migrated target plus the queued reply, and nothing else.
			if count := countV2Messages(t, v2, owner.ConversationID); count != 2 {
				t.Fatalf("v2 messages in the migrated thread = %d, want 2", count)
			}
		})
	}
}

// TestProjectorWritesAdoptedConversationSendsIntoTheLegacyThread covers the
// legacy visibility projector on an adopted conversation. The legacy upsert
// rewrites conversation_id on a message-id conflict, so projecting under the
// v2 hash would also pull an already-ingested echo out of its thread.
func TestProjectorWritesAdoptedConversationSendsIntoTheLegacyThread(t *testing.T) {
	for _, test := range []struct {
		name          string
		fixtureIndex  int
		preinsertEcho bool
	}{
		{name: "canonical", fixtureIndex: 2},
		{name: "canonical with echo", fixtureIndex: 2, preinsertEcho: true},
		{name: "normalized", fixtureIndex: 3},
		{name: "normalized with echo", fixtureIndex: 3, preinsertEcho: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			legacy, v2 := openMigratedTestStores(t)
			conversation := migratedFixtureConversations[test.fixtureIndex]
			if conversation.legacyID != conversation.remoteID() {
				seedLegacyConversation(t, legacy, conversation.remoteID(), "signal", false)
			}
			owner := migratedOwner(t, v2, conversation)
			if _, conversationID, err := MirrorConversation(legacy, v2, conversation.legacyID); err != nil || conversationID != owner.ConversationID {
				t.Fatalf("MirrorConversation() = %q, %v; want the migrated row %q", conversationID, err, owner.ConversationID)
			}
			clock := &projectorTestClock{now: time.UnixMilli(1_910_000_000_000)}
			outbox := newProjectorTestOutbox(t, v2, clock)
			confirmedAtMS := enqueueConfirmedProjectorMessage(t, v2, outbox, clock, projectorMessageSeed{
				OutboxID: "adopted-send", AccountID: signalAccountID, ConversationID: owner.ConversationID,
				Kind: sqlite.OutboxKindText, LocalMessageID: "adopted-local", RequestID: "adopted-request",
				RemoteID: "1910000000000", Body: "sent into a migrated thread", ReplyToRemoteID: "1700000000002",
			})
			want := &db.Message{
				MessageID: "signal:1910000000000", ConversationID: conversation.legacyID,
				Body: "sent into a migrated thread", TimestampMS: confirmedAtMS, Status: "sent",
				IsFromMe: true, ReplyToID: "signal:1700000000002", SourcePlatform: "signal", SourceID: "1910000000000",
			}
			if test.preinsertEcho {
				echo := *want
				echo.Status = "echo-arrived-first"
				if err := legacy.UpsertMessage(&echo); err != nil {
					t.Fatalf("UpsertMessage(echo): %v", err)
				}
			}

			events := &projectorTestEvents{}
			projector := Projector{V2Store: v2, Outbox: outbox, Legacy: legacy, Events: events, Logger: zerolog.Nop(), Now: clock.Now}
			cursor := newProjectorCursor(confirmedAtMS - 1)
			if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
				t.Fatalf("projectConfirmedSince(): %v", err)
			}
			got, err := legacy.GetMessageByID(want.MessageID)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("projected legacy row = %+v, %v\nwant %+v", got, err, want)
			}
			if conversation.legacyID != conversation.remoteID() {
				if stray, err := legacy.GetMessagesByConversation(conversation.remoteID(), 10); err != nil || len(stray) != 0 {
					t.Fatalf("legacy messages under normalized ID %q = %+v, %v; want none", conversation.remoteID(), stray, err)
				}
			}
			if stray, err := legacy.GetMessagesByConversation(owner.ConversationID, 10); err != nil || len(stray) != 0 {
				t.Fatalf("legacy messages under the v2 hash = %+v, %v; want none", stray, err)
			}
			if len(events.conversationIDs) != 1 || events.conversationIDs[0] != conversation.legacyID {
				t.Fatalf("published message events = %v, want the legacy thread %q", events.conversationIDs, conversation.legacyID)
			}
		})
	}
}

// TestMirrorOnMigratedStoreProperties runs random mirror call sequences on a
// migrated store. Before the sequence, v2 ingest may already have keyed some
// post-cutover threads by derived hash, as it does when it runs beside a
// legacy-primary daemon, with or without the reply target under its v2 remote
// ID. After every call it checks that:
//   - each thread resolves to the one v2 row holding its natural key, whose
//     remote ID is the normalized legacy ID, and the mirror keys a row by the legacy ID
//     only for a thread v2 had no row for;
//   - every row that existed before is byte-identical, as are accounts and
//     devices;
//   - a reply target resolves to the same v2 message every time, and v2 never
//     holds two copies of one legacy message;
//   - a read cursor lands on the migrated local device and the resolved row.
func TestMirrorOnMigratedStoreProperties(t *testing.T) {
	type thread struct {
		migratedFixtureConversation
		target *db.Message
	}
	postCutoverTargets := map[string]*db.Message{
		"google-after-cutover":                {MessageID: "google-after-1", Body: "google after", TimestampMS: 1_905_000_000_001},
		"whatsapp:15559990000@s.whatsapp.net": {MessageID: "whatsapp:wa-after-1", SourceID: "wa-after-1", Body: "whatsapp after", TimestampMS: 1_905_000_000_002},
		"signal:+15559990000":                 {MessageID: "signal:1905000000003", SourceID: "1905000000003", IsFromMe: true, Body: "signal after", TimestampMS: 1_905_000_000_003},
		"signal:  +16505559999":               {MessageID: "signal:1905000000004", SourceID: "1905000000004", IsFromMe: true, Body: "spaced Signal after", TimestampMS: 1_905_000_000_004},
	}
	// v2RemoteID is how the migration and the v2 decoders key each target,
	// written out independently of the mirror's own derivation.
	v2RemoteID := func(target *db.Message) string {
		if target.SourceID != "" {
			return target.SourceID
		}
		return target.MessageID
	}

	property := func(seed int64) bool {
		random := rand.New(rand.NewSource(seed))
		legacy, v2 := openMigratedTestStores(t)
		ctx := context.Background()
		var threads []thread
		for _, conversation := range migratedFixtureConversations {
			targets, err := legacy.GetMessagesByConversation(conversation.legacyID, 10)
			if err != nil || len(targets) != 1 {
				t.Errorf("legacy fixture messages for %q = %+v, %v", conversation.legacyID, targets, err)
				return false
			}
			threads = append(threads, thread{conversation, targets[0]})
		}
		for _, conversation := range postCutoverFixtureConversations {
			target := *postCutoverTargets[conversation.legacyID]
			target.ConversationID = conversation.legacyID
			target.SourcePlatform = conversation.platform
			if err := legacy.UpsertMessage(&target); err != nil {
				t.Errorf("legacy UpsertMessage(%q): %v", target.MessageID, err)
				return false
			}
			threads = append(threads, thread{conversation, &target})
			if random.Intn(2) == 0 {
				continue
			}
			ingestedID := v2keys.DeriveID("conversation", conversation.accountID, conversation.remoteID())
			if err := v2.UpsertConversation(sqlite.Conversation{
				ConversationID: ingestedID, AccountID: conversation.accountID,
				RemoteConversationID: conversation.remoteID(), Kind: sqlite.ConversationKindDirect,
				Title: "ingested", NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: 1_905_000_000_000, UpdatedAtMS: 1_905_000_000_000,
			}); err != nil {
				t.Errorf("seed ingested conversation %q: %v", conversation.legacyID, err)
				return false
			}
			if random.Intn(2) == 0 {
				direction := sqlite.MessageDirectionIncoming
				if target.IsFromMe {
					direction = sqlite.MessageDirectionOutgoing
				}
				projectV2TestMessage(t, v2, sqlite.Message{
					MessageID: "ingested:" + target.MessageID, ConversationID: ingestedID,
					AccountID: conversation.accountID, RemoteMessageID: v2RemoteID(&target),
					Direction: direction, Body: target.Body, State: sqlite.MessageStateActive,
					OccurredAtMS: target.TimestampMS,
				})
			}
		}

		rowsBefore := map[string]sqlite.Conversation{}
		accountsBefore := map[string]sqlite.Account{}
		devicesBefore := map[string][]sqlite.Device{}
		for _, thread := range threads {
			if row, err := v2.GetConversationByRemote(thread.accountID, thread.remoteID()); err == nil {
				rowsBefore[thread.legacyID] = row
			} else if !errors.Is(err, sqlite.ErrNotFound) {
				t.Errorf("GetConversationByRemote(%q): %v", thread.legacyID, err)
				return false
			}
			accountsBefore[thread.accountID] = mustGetAccount(t, v2, thread.accountID)
			devicesBefore[thread.accountID] = mustListDevices(t, v2, thread.accountID)
		}

		resolvedTargets := map[string]string{}
		readAtMS := int64(1_910_000_000_000)
		for step := range 1 + random.Intn(10) {
			thread := threads[random.Intn(len(threads))]
			switch random.Intn(3) {
			case 0:
				accountID, conversationID, err := MirrorConversation(legacy, v2, thread.legacyID)
				if thread.misrouted() {
					if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
						t.Errorf("seed %d step %d: MirrorConversation(%q) error = %v, want ErrConversationIdentityConflict", seed, step, thread.legacyID, err)
						return false
					}
					break
				}
				if err != nil || accountID != thread.accountID {
					t.Errorf("seed %d step %d: MirrorConversation(%q) = %q, %v", seed, step, thread.legacyID, accountID, err)
					return false
				}
				if owner, err := v2.GetConversationByRemote(thread.accountID, thread.remoteID()); err != nil || owner.ConversationID != conversationID {
					t.Errorf("seed %d step %d: MirrorConversation(%q) = %q, natural key owner %+v, %v", seed, step, thread.legacyID, conversationID, owner, err)
					return false
				}
			case 1:
				readAtMS += int64(1 + random.Intn(1000))
				err := MirrorReadCursor(ctx, legacy, v2, thread.legacyID, readAtMS)
				if thread.misrouted() {
					if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
						t.Errorf("seed %d step %d: MirrorReadCursor(%q) error = %v, want ErrConversationIdentityConflict", seed, step, thread.legacyID, err)
						return false
					}
					break
				}
				if err != nil {
					t.Errorf("seed %d step %d: MirrorReadCursor(%q): %v", seed, step, thread.legacyID, err)
					return false
				}
				device, err := v2.GetLocalInstallationDevice(ctx, thread.accountID)
				if err != nil {
					t.Errorf("seed %d: GetLocalInstallationDevice(%q): %v", seed, thread.accountID, err)
					return false
				}
				owner, err := v2.GetConversationByRemote(thread.accountID, thread.remoteID())
				if err != nil {
					t.Errorf("seed %d: GetConversationByRemote(%q): %v", seed, thread.legacyID, err)
					return false
				}
				if cursor, err := v2.GetReadCursor(device.DeviceID, owner.ConversationID); err != nil || cursor.LastReadAtMS != readAtMS {
					t.Errorf("seed %d step %d: cursor for %q on (%q, %q) = %+v, %v; want read at %d",
						seed, step, thread.legacyID, device.DeviceID, owner.ConversationID, cursor, err, readAtMS)
					return false
				}
			case 2:
				messageID, err := MirrorReplyTarget(legacy, v2, thread.target.MessageID)
				if thread.misrouted() {
					if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
						t.Errorf("seed %d step %d: MirrorReplyTarget(%q) error = %v, want ErrConversationIdentityConflict", seed, step, thread.legacyID, err)
						return false
					}
					break
				}
				if err != nil {
					t.Errorf("seed %d step %d: MirrorReplyTarget(%q): %v", seed, step, thread.target.MessageID, err)
					return false
				}
				if earlier, ok := resolvedTargets[thread.target.MessageID]; ok && earlier != messageID {
					t.Errorf("seed %d step %d: MirrorReplyTarget(%q) = %q, earlier %q", seed, step, thread.target.MessageID, messageID, earlier)
					return false
				}
				resolvedTargets[thread.target.MessageID] = messageID
			}

			for _, checked := range threads {
				owner, err := v2.GetConversationByRemote(checked.accountID, checked.remoteID())
				before, existed := rowsBefore[checked.legacyID]
				switch {
				case existed && (err != nil || !reflect.DeepEqual(owner, before)):
					t.Errorf("seed %d step %d: row for %q = %+v, %v; want untouched %+v", seed, step, checked.legacyID, owner, err, before)
					return false
				case !existed && err == nil && owner.ConversationID != checked.legacyID:
					t.Errorf("seed %d step %d: new row for %q keyed %q, want the legacy id", seed, step, checked.legacyID, owner.ConversationID)
					return false
				case !existed && err != nil && !errors.Is(err, sqlite.ErrNotFound):
					t.Errorf("seed %d step %d: GetConversationByRemote(%q): %v", seed, step, checked.legacyID, err)
					return false
				}
				if err != nil {
					continue
				}
				copies := 0
				for _, message := range listV2Messages(t, v2, owner.ConversationID) {
					if message.OccurredAtMS == checked.target.TimestampMS && message.Body == checked.target.Body {
						copies++
					}
				}
				if copies > 1 {
					t.Errorf("seed %d step %d: v2 holds %d copies of %q", seed, step, copies, checked.target.MessageID)
					return false
				}
				if !reflect.DeepEqual(mustGetAccount(t, v2, checked.accountID), accountsBefore[checked.accountID]) ||
					!reflect.DeepEqual(mustListDevices(t, v2, checked.accountID), devicesBefore[checked.accountID]) {
					t.Errorf("seed %d step %d: account or devices for %q changed", seed, step, checked.accountID)
					return false
				}
			}
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 30, Rand: rand.New(rand.NewSource(20261009))}); err != nil {
		t.Fatal(err)
	}
}

func mustGetV2Message(t *testing.T, store *sqlite.Store, messageID string) sqlite.Message {
	t.Helper()
	repository, err := sqlite.NewMessageRepository(store, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	message, err := repository.GetMessage(context.Background(), messageID)
	if err != nil {
		t.Fatalf("GetMessage(%q): %v", messageID, err)
	}
	return message
}

// TestAccountBootstrapMatchesMigrationAccounts is a differential check: an
// account the mirror creates must read back exactly like the one the
// migration creates, since v2 reads derive platform from the bridge key.
func TestAccountBootstrapMatchesMigrationAccounts(t *testing.T) {
	_, v2 := openMigratedTestStores(t)
	for _, accountID := range []string{googleAccountID, whatsappAccountID, signalAccountID} {
		migrated := mustGetAccount(t, v2, accountID)
		bridgeKey, displayName := accountBootstrap(accountID)
		if bridgeKey != migrated.BridgeKey || displayName != migrated.DisplayName {
			t.Errorf("accountBootstrap(%q) = (%q, %q), migration wrote (%q, %q)",
				accountID, bridgeKey, displayName, migrated.BridgeKey, migrated.DisplayName)
		}
	}
}

// TestMirrorNeverChangesLegacyIDReads is a differential check against v2 reads:
// a legacy ID must resolve to the same history before and after the mirror
// runs on it. A mirror row created under the legacy ID beside a migrated row
// would win v2read's direct-ID lookup and hide the migrated messages.
func TestMirrorNeverChangesLegacyIDReads(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	reader := v2read.New(v2)
	read := func(legacyID string) []string {
		t.Helper()
		messages, err := reader.GetMessagesByConversation(legacyID, 50)
		if err != nil {
			t.Fatalf("v2read GetMessagesByConversation(%q): %v", legacyID, err)
		}
		ids := make([]string, 0, len(messages))
		for _, message := range messages {
			ids = append(ids, message.MessageID)
		}
		return ids
	}
	for _, conversation := range migratedFixtureConversations {
		t.Run(conversation.legacyID, func(t *testing.T) {
			before := read(conversation.legacyID)
			if len(before) == 0 {
				t.Fatalf("legacy ID %q reads no migrated history; the fixture no longer exercises shadowing", conversation.legacyID)
			}
			_, _, mirrorErr := MirrorConversation(legacy, v2, conversation.legacyID)
			cursorErr := MirrorReadCursor(context.Background(), legacy, v2, conversation.legacyID, 1_910_000_000_000)
			var wantErr error
			if conversation.misrouted() {
				wantErr = sqlite.ErrConversationIdentityConflict
			}
			for name, err := range map[string]error{"MirrorConversation": mirrorErr, "MirrorReadCursor": cursorErr} {
				if !errors.Is(err, wantErr) {
					t.Fatalf("%s error = %v, want %v", name, err, wantErr)
				}
			}
			if after := read(conversation.legacyID); !reflect.DeepEqual(after, before) {
				t.Fatalf("legacy-ID read = %v after mirroring, want unchanged %v", after, before)
			}
		})
	}
}

// TestConversationPlacementMatchesMigration is a differential check: the
// placement rule the mirror asks the migration for must name the row the real
// migration wrote, for every fixture thread, including the one whose stored
// platform disagrees with its ID prefix.
func TestConversationPlacementMatchesMigration(t *testing.T) {
	_, v2 := openMigratedTestStores(t)
	for _, conversation := range migratedFixtureConversations {
		accountID, remoteID, ok := migration.ConversationPlacement(conversation.platform, conversation.legacyID)
		if !ok || accountID != conversation.accountID {
			t.Fatalf("ConversationPlacement(%q, %q) = (%q, %q, %v), want account %q",
				conversation.platform, conversation.legacyID, accountID, remoteID, ok, conversation.accountID)
		}
		row, err := v2.GetConversationByRemote(accountID, remoteID)
		if err != nil {
			t.Fatalf("migrated row for %q at (%q, %q): %v", conversation.legacyID, accountID, remoteID, err)
		}
		if want := v2keys.DeriveID("conversation", accountID, conversation.legacyID); row.ConversationID != want {
			t.Fatalf("migrated row for %q has ID %q, want %q", conversation.legacyID, row.ConversationID, want)
		}
	}
	migrationAccounts := map[string]bool{
		googleAccountID: true, whatsappAccountID: true, signalAccountID: true,
		"gchat-archive": true, "imessage-archive": true,
	}
	for _, conversation := range migratedFixtureConversations {
		accountID, remoteID, _ := migration.ConversationPlacement(conversation.platform, conversation.legacyID)
		placements := migration.ConversationPlacements(conversation.legacyID)
		found := false
		for _, placement := range placements {
			if !migrationAccounts[placement.AccountID] {
				t.Fatalf("ConversationPlacements(%q) names account %q, outside the migration's accounts", conversation.legacyID, placement.AccountID)
			}
			found = found || (placement == migration.Placement{AccountID: accountID, RemoteConversationID: remoteID})
		}
		if !found {
			t.Fatalf("ConversationPlacements(%q) = %+v, missing the migrated placement (%q, %q)", conversation.legacyID, placements, accountID, remoteID)
		}
	}
	if _, _, ok := migration.ConversationPlacement("telegram", "telegram:1"); ok {
		t.Fatal("ConversationPlacement(telegram) ok = true, want false for a platform the migration rejects")
	}
}

// TestMirrorRefusesMigratedThreadAfterLegacyPlatformChanges covers a stored
// platform that changes after migration. The legacy Signal receiver can
// correct a "signal:" thread that was stored as sms, but the migration already
// filed it under Google; checking only where the current platform would put it
// would miss that row and let the mirror shadow its history.
func TestMirrorRefusesMigratedThreadAfterLegacyPlatformChanges(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	reader := v2read.New(v2)
	for _, conversation := range migratedFixtureConversations {
		if conversation.platform != "sms" || !strings.HasPrefix(conversation.legacyID, "signal:") {
			continue
		}
		t.Run(conversation.legacyID, func(t *testing.T) {
			stored, err := legacy.GetConversation(conversation.legacyID)
			if err != nil {
				t.Fatalf("legacy GetConversation(): %v", err)
			}
			stored.SourcePlatform = "signal"
			if err := legacy.UpsertConversation(stored); err != nil {
				t.Fatalf("legacy UpsertConversation(platform corrected): %v", err)
			}
			if got, err := legacy.GetConversation(conversation.legacyID); err != nil || got.SourcePlatform != "signal" {
				t.Fatalf("legacy platform = %+v, %v; want corrected to signal", got, err)
			}
			before, err := reader.GetMessagesByConversation(conversation.legacyID, 50)
			if err != nil || len(before) == 0 {
				t.Fatalf("legacy-ID history before = %d messages, %v; want the migrated message", len(before), err)
			}

			_, _, err = MirrorConversation(legacy, v2, conversation.legacyID)
			if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
				t.Fatalf("MirrorConversation() error = %v, want ErrConversationIdentityConflict", err)
			}
			if err := MirrorReadCursor(context.Background(), legacy, v2, conversation.legacyID, 1_910_000_000_000); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
				t.Fatalf("MirrorReadCursor() error = %v, want ErrConversationIdentityConflict", err)
			}
			after, err := reader.GetMessagesByConversation(conversation.legacyID, 50)
			if err != nil || len(after) != len(before) {
				t.Fatalf("legacy-ID history after = %d messages, %v; want unchanged %d", len(after), err, len(before))
			}
			if _, err := v2.GetConversation(conversation.legacyID); !errors.Is(err, sqlite.ErrNotFound) {
				t.Fatalf("GetConversation(legacy id) error = %v, want ErrNotFound: the mirror created a shadowing row", err)
			}
		})
	}
}

// TestMirrorConversationIgnoresUnrelatedThreadInAnotherAccount pins that only
// the routed key and the migration's placement are checked. Google thread IDs
// are opaque, so a second account can hold an unrelated thread under the same
// remote ID; that must not block the first account's sends or mark-read.
func TestMirrorConversationIgnoresUnrelatedThreadInAnotherAccount(t *testing.T) {
	for _, order := range []string{"mirror first", "other account first"} {
		t.Run(order, func(t *testing.T) {
			legacy := openLegacyTestStore(t)
			v2 := openV2TestStore(t)
			const legacyID = "2873"
			seedLegacyConversation(t, legacy, legacyID, "sms", false)
			registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{googleAccountID: {TextSend: true}}}
			deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
			seedOther := func() sqlite.Conversation {
				t.Helper()
				if _, err := v2.EnsureAccount(sqlite.Account{
					AccountID: "google-secondary", BridgeKey: "google_messages", DisplayName: "Second phone",
					Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
					CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
				}); err != nil {
					t.Fatalf("EnsureAccount(google-secondary): %v", err)
				}
				other := sqlite.Conversation{
					ConversationID: "secondary-thread", AccountID: "google-secondary", RemoteConversationID: legacyID,
					Kind: sqlite.ConversationKindDirect, Title: "unrelated", NotificationMode: sqlite.NotificationModeAll,
					MetadataJSON: "{}", CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
				}
				if err := v2.UpsertConversation(other); err != nil {
					t.Fatalf("UpsertConversation(secondary-thread): %v", err)
				}
				return other
			}

			var other sqlite.Conversation
			if order == "other account first" {
				other = seedOther()
			}
			if _, _, err := MirrorConversation(legacy, v2, legacyID); err != nil {
				t.Fatalf("MirrorConversation(first): %v", err)
			}
			if order == "mirror first" {
				other = seedOther()
			}

			if _, _, err := MirrorConversation(legacy, v2, legacyID); err != nil {
				t.Fatalf("MirrorConversation(refresh): %v", err)
			}
			if err := MirrorReadCursor(context.Background(), legacy, v2, legacyID, 1_910_000_000_000); err != nil {
				t.Fatalf("MirrorReadCursor(): %v", err)
			}
			replyTarget := &db.Message{
				MessageID: "google-reply-target", ConversationID: legacyID, Body: "earlier",
				TimestampMS: 1_900_000_000_001, SourcePlatform: "sms",
			}
			if err := legacy.UpsertMessage(replyTarget); err != nil {
				t.Fatalf("legacy UpsertMessage(reply target): %v", err)
			}
			// Twice, so the second send reuses the mirrored reply target.
			for _, key := range []string{"unrelated-thread-send-1", "unrelated-thread-send-2"} {
				if _, err := SubmitText(context.Background(), deps, TextInput{
					ConversationID: legacyID, Body: "hi", ReplyToID: replyTarget.MessageID, IdempotencyKey: key,
				}); err != nil {
					t.Fatalf("SubmitText(%s): %v", key, err)
				}
			}
			mirrored, err := v2.GetConversation(legacyID)
			if err != nil || mirrored.AccountID != googleAccountID || mirrored.RemoteConversationID != legacyID {
				t.Fatalf("mirrored row = %+v, %v; want the google-primary thread", mirrored, err)
			}
			if got, err := v2.GetConversation(other.ConversationID); err != nil || !reflect.DeepEqual(got, other) {
				t.Fatalf("other account's thread = %+v, %v; want unchanged %+v", got, err, other)
			}
		})
	}
}

// TestMirrorConversationRefusesDisplacedBinding covers ingest re-keying a stale
// Google binding: the row under the legacy ID keeps the ID but its remote key
// becomes "displaced:…", and a fresh row may take the key. The mirror must not
// adopt the displaced key (dispatch would send to it) nor touch the fresh row.
func TestMirrorConversationRefusesDisplacedBinding(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	const legacyID = "2873"
	seedLegacyConversation(t, legacy, legacyID, "sms", false)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{googleAccountID: {TextSend: true}}}
	deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
	if _, _, err := MirrorConversation(legacy, v2, legacyID); err != nil {
		t.Fatalf("MirrorConversation(first): %v", err)
	}
	if displaced, err := v2.DisplaceConversationRemoteID(googleAccountID, legacyID, 1_800_000_000_000); err != nil || !displaced {
		t.Fatalf("DisplaceConversationRemoteID() = %v, %v; want displaced", displaced, err)
	}
	displacedRow, err := v2.GetConversation(legacyID)
	if err != nil || displacedRow.RemoteConversationID == legacyID {
		t.Fatalf("displaced row = %+v, %v; want a rewritten remote key", displacedRow, err)
	}
	submit := func(key string) error {
		_, err := SubmitText(context.Background(), deps, TextInput{ConversationID: legacyID, Body: "hi", IdempotencyKey: key})
		return err
	}

	// No row holds the key yet: the legacy-ID row is keyed elsewhere.
	if err := submit("displaced-unowned"); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SubmitText(displaced, unowned key) error = %v, want ErrConversationIdentityConflict", err)
	}

	fresh := sqlite.Conversation{
		ConversationID: v2keys.DeriveID("conversation", googleAccountID, legacyID), AccountID: googleAccountID,
		RemoteConversationID: legacyID, Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_001, UpdatedAtMS: 1_800_000_000_001,
	}
	if err := v2.UpsertConversation(fresh); err != nil {
		t.Fatalf("UpsertConversation(fresh binding): %v", err)
	}
	if err := submit("displaced-owned"); !errors.Is(err, sqlite.ErrConversationIdentityConflict) ||
		!strings.Contains(err.Error(), fresh.ConversationID) {
		t.Fatalf("SubmitText(displaced, re-bound key) error = %v, want ErrConversationIdentityConflict naming %q", err, fresh.ConversationID)
	}
	if got, err := v2.GetConversation(legacyID); err != nil || !reflect.DeepEqual(got, displacedRow) {
		t.Fatalf("displaced row = %+v, %v; want unchanged %+v", got, err, displacedRow)
	}
	if got, err := v2.GetConversation(fresh.ConversationID); err != nil || !reflect.DeepEqual(got, fresh) {
		t.Fatalf("fresh row = %+v, %v; want unchanged %+v", got, err, fresh)
	}
}

// TestMirrorConversationRefusesEarlierRawRowBesideNormalizedOwner covers a store
// where an earlier mirror keyed a spaced Signal thread by its raw ID and
// another row now holds the normalized key. Refreshing the raw row would keep
// it shadowing that row for legacy-ID reads.
func TestMirrorConversationRefusesEarlierRawRowBesideNormalizedOwner(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	const spaced = "signal:  +16505550100"
	seedLegacyConversation(t, legacy, spaced, "signal", false)
	bridgeKey, displayName := accountBootstrap(signalAccountID)
	if _, err := v2.EnsureAccount(sqlite.Account{
		AccountID: signalAccountID, BridgeKey: bridgeKey, DisplayName: displayName,
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatalf("EnsureAccount(): %v", err)
	}
	earlier := sqlite.Conversation{
		ConversationID: spaced, AccountID: signalAccountID, RemoteConversationID: spaced,
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}
	owner := earlier
	owner.ConversationID = v2keys.DeriveID("conversation", signalAccountID, "signal:+16505550100")
	owner.RemoteConversationID = "signal:+16505550100"
	for _, row := range []sqlite.Conversation{earlier, owner} {
		if err := v2.UpsertConversation(row); err != nil {
			t.Fatalf("UpsertConversation(%q): %v", row.ConversationID, err)
		}
	}

	_, _, err := MirrorConversation(legacy, v2, spaced)
	if !errors.Is(err, sqlite.ErrConversationIdentityConflict) || !strings.Contains(err.Error(), owner.ConversationID) {
		t.Fatalf("MirrorConversation() error = %v, want ErrConversationIdentityConflict naming %q", err, owner.ConversationID)
	}
	for _, want := range []sqlite.Conversation{earlier, owner} {
		if got, err := v2.GetConversation(want.ConversationID); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("row %q = %+v, %v; want unchanged %+v", want.ConversationID, got, err, want)
		}
	}
}

// TestMirrorConversationKeepsEarlierRawRemoteID covers a store an earlier
// mirror wrote, which keyed rows by the raw legacy ID. Normalizing that key
// now would collide with the row's own primary key.
func TestMirrorConversationKeepsEarlierRawRemoteID(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	const spaced = "signal:  +16505550100"
	seedLegacyConversation(t, legacy, spaced, "signal", false)
	bridgeKey, displayName := accountBootstrap(signalAccountID)
	if _, err := v2.EnsureAccount(sqlite.Account{
		AccountID: signalAccountID, BridgeKey: bridgeKey, DisplayName: displayName,
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
	}); err != nil {
		t.Fatalf("EnsureAccount(): %v", err)
	}
	if err := v2.UpsertConversation(sqlite.Conversation{
		ConversationID: spaced, AccountID: signalAccountID, RemoteConversationID: spaced,
		Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
		MetadataJSON: "{}", CreatedAtMS: 1_700_000_000_000, UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatalf("UpsertConversation(earlier mirror row): %v", err)
	}

	if err := MirrorReadCursor(context.Background(), legacy, v2, spaced, 1_910_000_000_000); err != nil {
		t.Fatalf("MirrorReadCursor(): %v", err)
	}
	got, err := v2.GetConversation(spaced)
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if got.RemoteConversationID != spaced || got.Title != "Conversation "+spaced {
		t.Fatalf("conversation = %+v, want the earlier row refreshed under its raw remote ID", got)
	}
	if _, err := v2.GetConversationByRemote(signalAccountID, "signal:+16505550100"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("GetConversationByRemote(normalized) error = %v, want ErrNotFound: a second row was minted", err)
	}
}

// TestMirrorConversationRefusalWritesNothing pins that the ownership check runs
// before the account and device bootstraps: an account whose local device is
// missing must not gain one from a call that is then refused.
func TestMirrorConversationRefusalWritesNothing(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-thread", "sms", false)
	bridgeKey, displayName := accountBootstrap(googleAccountID)
	account, err := v2.EnsureAccount(sqlite.Account{
		AccountID: googleAccountID, BridgeKey: bridgeKey, DisplayName: displayName,
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
	})
	if err != nil {
		t.Fatalf("EnsureAccount(): %v", err)
	}
	owner := sqlite.Conversation{
		ConversationID: "google-thread",
		AccountID:      googleAccountID, RemoteConversationID: "displaced:google-thread",
		Kind: sqlite.ConversationKindDirect, Title: "ingested", NotificationMode: sqlite.NotificationModeMuted,
		MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
	}
	if err := v2.UpsertConversation(owner); err != nil {
		t.Fatalf("UpsertConversation(owner): %v", err)
	}

	_, _, err = MirrorConversation(legacy, v2, "google-thread")
	if !errors.Is(err, sqlite.ErrConversationIdentityConflict) || !strings.Contains(err.Error(), owner.ConversationID) {
		t.Fatalf("MirrorConversation() error = %v, want ErrConversationIdentityConflict naming %q", err, owner.ConversationID)
	}
	if devices := mustListDevices(t, v2, googleAccountID); len(devices) != 0 {
		t.Fatalf("devices = %+v, want none: the refused call bootstrapped a device", devices)
	}
	if got := mustGetAccount(t, v2, googleAccountID); !reflect.DeepEqual(got, account) {
		t.Fatalf("account = %+v, want unchanged %+v", got, account)
	}
	if got, err := v2.GetConversation(owner.ConversationID); err != nil || !reflect.DeepEqual(got, owner) {
		t.Fatalf("owner = %+v, %v; want unchanged %+v", got, err, owner)
	}
}

func TestMirrorConversationKeepsExistingAccountMetadata(t *testing.T) {
	legacy := openLegacyTestStore(t)
	v2 := openV2TestStore(t)
	seedLegacyConversation(t, legacy, "google-chat", "sms", false)
	bootstrapped := sqlite.Account{
		AccountID:   googleAccountID,
		BridgeKey:   "google_messages",
		DisplayName: "Google Messages",
		Mode:        sqlite.AccountModeLive,
		Enabled:     false,
		ConfigJSON:  `{"kept":true}`,
		CreatedAtMS: 1_800_000_000_000,
		UpdatedAtMS: 1_800_000_000_000,
	}
	if err := v2.UpsertAccount(bootstrapped); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	if _, _, err := MirrorConversation(legacy, v2, "google-chat"); err != nil {
		t.Fatalf("MirrorConversation(): %v", err)
	}
	if got := mustGetAccount(t, v2, googleAccountID); !reflect.DeepEqual(got, bootstrapped) {
		t.Fatalf("account = %+v, want unchanged %+v", got, bootstrapped)
	}
}

// TestMirrorReadCursorDeviceProperties runs random mirror sequences over random
// pre-existing account and device shapes and checks after every call that:
//   - each account's pre-existing devices are unchanged, and the only device
//     the mirror ever adds is localDeviceID, only for an account with no local
//     installation device;
//   - the cursor lands on the device GetLocalInstallationDevice resolves, the
//     one ingest advances receipts for;
//   - a pre-existing account row is never modified.
func TestMirrorReadCursorDeviceProperties(t *testing.T) {
	accounts := []string{googleAccountID, whatsappAccountID, signalAccountID}
	conversationFor := map[string]migratedFixtureConversation{}
	for _, conversation := range postCutoverFixtureConversations {
		conversationFor[conversation.accountID] = conversation
	}
	const (
		shapeNoAccount = iota
		shapeAccountOnly
		shapeMigratedDevice
		shapeNonCurrentLocal
		shapeCount
	)
	property := func(seed int64) bool {
		random := rand.New(rand.NewSource(seed))
		legacy := openLegacyTestStore(t)
		v2 := openV2TestStore(t)
		ctx := context.Background()
		accountsBefore := map[string]sqlite.Account{}
		devicesBefore := map[string][]sqlite.Device{}
		hadLocal := map[string]bool{}
		for _, accountID := range accounts {
			conversation := conversationFor[accountID]
			seedLegacyConversation(t, legacy, conversation.legacyID, conversation.platform, false)
			shape := random.Intn(shapeCount)
			if shape != shapeNoAccount {
				bridgeKey, displayName := accountBootstrap(accountID)
				account := sqlite.Account{
					AccountID: accountID, BridgeKey: bridgeKey, DisplayName: displayName,
					Mode: sqlite.AccountModeLive, Enabled: random.Intn(2) == 0,
					ConfigJSON: fmt.Sprintf(`{"seed":%d}`, seed), CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
				}
				if err := v2.UpsertAccount(account); err != nil {
					t.Errorf("UpsertAccount(%q): %v", accountID, err)
					return false
				}
				accountsBefore[accountID] = account
			}
			if shape == shapeMigratedDevice || shape == shapeNonCurrentLocal {
				device := sqlite.Device{
					DeviceID: v2keys.DeriveID("device", accountID, accountID+"\x1flocal"), AccountID: accountID,
					Kind: sqlite.DeviceKindLocalInstallation, DisplayName: "OpenMessage", State: sqlite.DeviceStateActive,
					IsCurrent: shape == shapeMigratedDevice, CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
				}
				if err := v2.UpsertDevice(device); err != nil {
					t.Errorf("UpsertDevice(%q): %v", device.DeviceID, err)
					return false
				}
				hadLocal[accountID] = true
			}
			devicesBefore[accountID] = mustListDevices(t, v2, accountID)
		}

		readAtMS := int64(1_910_000_000_000)
		for step := range 1 + random.Intn(6) {
			accountID := accounts[random.Intn(len(accounts))]
			readAtMS += int64(1 + random.Intn(1000))
			if err := MirrorReadCursor(ctx, legacy, v2, conversationFor[accountID].legacyID, readAtMS); err != nil {
				t.Errorf("seed %d step %d: MirrorReadCursor(%q): %v", seed, step, accountID, err)
				return false
			}
			device, err := v2.GetLocalInstallationDevice(ctx, accountID)
			if err != nil {
				t.Errorf("seed %d: GetLocalInstallationDevice(%q): %v", seed, accountID, err)
				return false
			}
			cursor, err := v2.GetReadCursor(device.DeviceID, conversationFor[accountID].legacyID)
			if err != nil || cursor.LastReadAtMS != readAtMS {
				t.Errorf("seed %d: cursor on %q = %+v, %v; want read at %d", seed, device.DeviceID, cursor, err, readAtMS)
				return false
			}
			for _, checked := range accounts {
				got := mustListDevices(t, v2, checked)
				want := devicesBefore[checked]
				if added := len(got) - len(want); added != 0 {
					if hadLocal[checked] || added != 1 || !containsDevice(got, localDeviceID(checked)) {
						t.Errorf("seed %d: devices for %q = %+v, before %+v", seed, checked, got, want)
						return false
					}
					got = withoutDevice(got, localDeviceID(checked))
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("seed %d: pre-existing devices for %q changed: %+v, want %+v", seed, checked, got, want)
					return false
				}
				if before, ok := accountsBefore[checked]; ok {
					if after := mustGetAccount(t, v2, checked); !reflect.DeepEqual(after, before) {
						t.Errorf("seed %d: account %q = %+v, want unchanged %+v", seed, checked, after, before)
						return false
					}
				}
			}
		}
		return true
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 40, Rand: rand.New(rand.NewSource(20261009))}); err != nil {
		t.Fatal(err)
	}
}

func mustGetAccount(t *testing.T, store *sqlite.Store, accountID string) sqlite.Account {
	t.Helper()
	account, err := store.GetAccount(accountID)
	if err != nil {
		t.Fatalf("GetAccount(%q): %v", accountID, err)
	}
	return account
}

func mustListDevices(t *testing.T, store *sqlite.Store, accountID string) []sqlite.Device {
	t.Helper()
	devices, err := store.ListDevices(accountID)
	if err != nil {
		t.Fatalf("ListDevices(%q): %v", accountID, err)
	}
	return devices
}

func containsDevice(devices []sqlite.Device, deviceID string) bool {
	for _, device := range devices {
		if device.DeviceID == deviceID {
			return true
		}
	}
	return false
}

func withoutDevice(devices []sqlite.Device, deviceID string) []sqlite.Device {
	kept := make([]sqlite.Device, 0, len(devices))
	for _, device := range devices {
		if device.DeviceID != deviceID {
			kept = append(kept, device)
		}
	}
	return kept
}
