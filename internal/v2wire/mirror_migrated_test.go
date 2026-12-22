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
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/bridgeadapters/scripted"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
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
		participants := `[]`
		if conversation.legacyID == "google-migrated" {
			participants = `[{"name":"Alice","number":"+15550001111"}]`
		}
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: conversation.legacyID,
			Name:           "Migrated " + conversation.platform,
			Participants:   participants,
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

func TestMirrorOnMigratedStoreAdoptsSafeOwnersAndRefusesUnsafeOnes(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	ctx := context.Background()
	for _, conversation := range migratedFixtureConversations {
		t.Run(conversation.legacyID, func(t *testing.T) {
			remoteID := v2keys.NormalizeRemoteConversationID(conversation.platform, conversation.legacyID)
			owner, err := v2.GetConversationByRemote(conversation.accountID, remoteID)
			if err != nil {
				t.Fatalf("GetConversationByRemote(): %v", err)
			}
			if owner.ConversationID == conversation.legacyID {
				t.Fatalf("migrated conversation kept legacy ID %q; fixture no longer exercises a derived key", owner.ConversationID)
			}
			// Give the v2 row state the legacy mirror would overwrite if it upserted.
			// Keep Kind consistent on Google direct threads so roster verification matches.
			owner.Title = "v2-owned title"
			if conversation.accountID != googleAccountID {
				owner.Kind = sqlite.ConversationKindGroup
			}
			owner.LastMessageAtMS += 10_000
			owner.MetadataJSON = `{"owned_by":"v2"}`
			owner.UpdatedAtMS = owner.LastMessageAtMS
			if err := v2.UpsertConversation(owner); err != nil {
				t.Fatalf("UpsertConversation(owner): %v", err)
			}
			if err := errors.Join(
				v2.SetConversationNotificationMode(owner.ConversationID, sqlite.NotificationModeMuted),
				v2.SetConversationFavorite(owner.ConversationID, true),
				v2.SetConversationArchived(owner.ConversationID, true),
			); err != nil {
				t.Fatalf("set owner state: %v", err)
			}
			if owner, err = v2.GetConversation(owner.ConversationID); err != nil {
				t.Fatalf("GetConversation(owner before): %v", err)
			}
			accountBefore := mustGetAccount(t, v2, conversation.accountID)
			devicesBefore := mustListDevices(t, v2, conversation.accountID)
			device, err := v2.GetLocalInstallationDevice(ctx, conversation.accountID)
			if err != nil {
				t.Fatalf("GetLocalInstallationDevice(): %v", err)
			}
			cursorBefore, cursorErrBefore := v2.GetReadCursor(device.DeviceID, owner.ConversationID)

			routedAccount, err := AccountForConversation(legacy, conversation.legacyID)
			if err != nil {
				t.Fatalf("AccountForConversation(%q): %v", conversation.legacyID, err)
			}
			wantAdopt := owner.AccountID == routedAccount && owner.RemoteConversationID == conversation.legacyID

			const readAtMS = int64(1_910_000_000_000)
			gotAccount, gotConvID, mirrorErr := MirrorConversation(legacy, v2, conversation.legacyID)
			cursorErr := MirrorReadCursor(ctx, legacy, v2, conversation.legacyID, readAtMS)
			if wantAdopt {
				if mirrorErr != nil {
					t.Fatalf("MirrorConversation() error = %v, want adoption of %q", mirrorErr, owner.ConversationID)
				}
				if gotAccount != owner.AccountID || gotConvID != owner.ConversationID {
					t.Fatalf("MirrorConversation() = (%q, %q), want (%q, %q)", gotAccount, gotConvID, owner.AccountID, owner.ConversationID)
				}
				if cursorErr != nil {
					t.Fatalf("MirrorReadCursor() error = %v, want cursor advance on %q", cursorErr, owner.ConversationID)
				}
				cursorAfter, err := v2.GetReadCursor(device.DeviceID, owner.ConversationID)
				if err != nil || cursorAfter.LastReadAtMS != readAtMS {
					t.Fatalf("read cursor = (%+v, %v), want LastReadAtMS=%d", cursorAfter, err, readAtMS)
				}
			} else {
				for name, err := range map[string]error{"MirrorConversation": mirrorErr, "MirrorReadCursor": cursorErr} {
					if !errors.Is(err, sqlite.ErrConversationIdentityConflict) || !strings.Contains(err.Error(), owner.ConversationID) {
						t.Fatalf("%s error = %v, want ErrConversationIdentityConflict naming %q", name, err, owner.ConversationID)
					}
				}
				cursorAfter, cursorErrAfter := v2.GetReadCursor(device.DeviceID, owner.ConversationID)
				if !reflect.DeepEqual(cursorAfter, cursorBefore) || (cursorErrAfter == nil) != (cursorErrBefore == nil) {
					t.Fatalf("read cursor = (%+v, %v), want unchanged (%+v, %v)", cursorAfter, cursorErrAfter, cursorBefore, cursorErrBefore)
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
				t.Fatalf("GetConversation(legacy id) error = %v, want ErrNotFound", err)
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

func TestSubmitTextOnMigratedStoreUsesMirrorWithoutDeviceCollision(t *testing.T) {
	legacy, v2 := openMigratedTestStores(t)
	registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
		googleAccountID: {TextSend: true},
		signalAccountID: {TextSend: true},
	}}
	deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}

	submission, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: "google-after-cutover",
		Body:           "sent after cutover",
		IdempotencyKey: "migrated-store-send",
	})
	if err != nil {
		t.Fatalf("SubmitText(post-cutover conversation): %v", err)
	}
	if submission.LocalMessageID == "" {
		t.Fatalf("submission = %+v, want a queued local message", submission)
	}

	migratedSub, err := SubmitText(context.Background(), deps, TextInput{
		ConversationID: "google-migrated",
		Body:           "sent to a migrated thread",
		IdempotencyKey: "migrated-thread-send",
	})
	if err != nil {
		t.Fatalf("SubmitText(migrated conversation): %v", err)
	}
	wantV2ID := v2keys.DeriveID("conversation", googleAccountID, "google-migrated")
	repo, err := sqlite.NewMessageRepository(v2, time.Now)
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	queued, err := repo.GetMessage(context.Background(), migratedSub.LocalMessageID)
	if err != nil || queued.ConversationID != wantV2ID {
		t.Fatalf("queued message = %+v, %v; want conversation %q", queued, err, wantV2ID)
	}

	// Spaced Signal ID normalizes differently from its legacy ID, so it keeps 409
	// and writes no message under the v2 hash ID.
	spacedOwnerID := v2keys.DeriveID("conversation", signalAccountID, "signal:  +16505550100")
	beforeSpaced, err := repo.ListMessagesByConversation(context.Background(), spacedOwnerID, 0, "", 50)
	if err != nil {
		t.Fatalf("ListMessagesByConversation(spaced): %v", err)
	}
	_, err = SubmitText(context.Background(), deps, TextInput{
		ConversationID: "signal:  +16505550100",
		Body:           "must still refuse spaced signal",
		IdempotencyKey: "migrated-spaced-signal-send",
	})
	if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
		t.Fatalf("SubmitText(spaced signal) error = %v, want ErrConversationIdentityConflict", err)
	}
	afterSpaced, err := repo.ListMessagesByConversation(context.Background(), spacedOwnerID, 0, "", 50)
	if err != nil || len(afterSpaced) != len(beforeSpaced) {
		t.Fatalf("spaced signal v2 messages = %d, %v; want unchanged %d", len(afterSpaced), err, len(beforeSpaced))
	}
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
			routedAccount, err := AccountForConversation(legacy, conversation.legacyID)
			if err != nil {
				t.Fatalf("AccountForConversation(%q): %v", conversation.legacyID, err)
			}
			remoteID := v2keys.NormalizeRemoteConversationID(conversation.platform, conversation.legacyID)
			wantAdopt := conversation.accountID == routedAccount && remoteID == conversation.legacyID

			_, _, mirrorErr := MirrorConversation(legacy, v2, conversation.legacyID)
			cursorErr := MirrorReadCursor(context.Background(), legacy, v2, conversation.legacyID, 1_910_000_000_000)
			for name, err := range map[string]error{"MirrorConversation": mirrorErr, "MirrorReadCursor": cursorErr} {
				if wantAdopt {
					if err != nil {
						t.Fatalf("%s error = %v, want nil (adopted)", name, err)
					}
				} else if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
					t.Fatalf("%s error = %v, want ErrConversationIdentityConflict", name, err)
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
	const spaced = "signal:  +16505550199"
	seedLegacyConversation(t, legacy, spaced, "signal", false)
	bridgeKey, displayName := accountBootstrap(signalAccountID)
	account, err := v2.EnsureAccount(sqlite.Account{
		AccountID: signalAccountID, BridgeKey: bridgeKey, DisplayName: displayName,
		Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
		CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
	})
	if err != nil {
		t.Fatalf("EnsureAccount(): %v", err)
	}
	owner := sqlite.Conversation{
		ConversationID: v2keys.DeriveID("conversation", signalAccountID, spaced),
		AccountID:      signalAccountID, RemoteConversationID: "signal:+16505550199",
		Kind: sqlite.ConversationKindDirect, Title: "ingested", NotificationMode: sqlite.NotificationModeMuted,
		MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
	}
	if err := v2.UpsertConversation(owner); err != nil {
		t.Fatalf("UpsertConversation(owner): %v", err)
	}

	_, _, err = MirrorConversation(legacy, v2, spaced)
	if !errors.Is(err, sqlite.ErrConversationIdentityConflict) || !strings.Contains(err.Error(), owner.ConversationID) {
		t.Fatalf("MirrorConversation() error = %v, want ErrConversationIdentityConflict naming %q", err, owner.ConversationID)
	}
	if devices := mustListDevices(t, v2, signalAccountID); len(devices) != 0 {
		t.Fatalf("devices = %+v, want none: the refused call bootstrapped a device", devices)
	}
	if got := mustGetAccount(t, v2, signalAccountID); !reflect.DeepEqual(got, account) {
		t.Fatalf("account = %+v, want unchanged %+v", got, account)
	}
	if got, err := v2.GetConversation(owner.ConversationID); err != nil || !reflect.DeepEqual(got, owner) {
		t.Fatalf("owner = %+v, %v; want unchanged %+v", got, err, owner)
	}
}

func TestMirrorConversationAdoptionEdgeCases(t *testing.T) {
	t.Run("multiple candidate owners across placements refuse", func(t *testing.T) {
		legacy := openLegacyTestStore(t)
		v2 := openV2TestStore(t)
		const legacyID = "signal:+15550004444"
		seedLegacyConversation(t, legacy, legacyID, "signal", false)
		for _, acct := range []string{signalAccountID, googleAccountID} {
			bridgeKey, displayName := accountBootstrap(acct)
			if _, err := v2.EnsureAccount(sqlite.Account{
				AccountID: acct, BridgeKey: bridgeKey, DisplayName: displayName,
				Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
				CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
			}); err != nil {
				t.Fatalf("EnsureAccount(%q): %v", acct, err)
			}
			if err := v2.UpsertConversation(sqlite.Conversation{
				ConversationID: v2keys.DeriveID("conversation", acct, legacyID),
				AccountID:      acct, RemoteConversationID: legacyID,
				Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
				MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
			}); err != nil {
				t.Fatalf("UpsertConversation(%q): %v", acct, err)
			}
		}
		if _, _, err := MirrorConversation(legacy, v2, legacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(multiple owners) error = %v, want ErrConversationIdentityConflict", err)
		}
	})

	t.Run("resolver collision where legacy owns v2 hash id refuses", func(t *testing.T) {
		legacy := openLegacyTestStore(t)
		v2 := openV2TestStore(t)
		const legacyID = "google-thread-collision"
		v2HashID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID, Name: "Alice Collision",
			Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
			LastMessageTS: 1_900_000_000_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy UpsertConversation(%q): %v", legacyID, err)
		}
		bridgeKey, displayName := accountBootstrap(googleAccountID)
		if _, err := v2.EnsureAccount(sqlite.Account{
			AccountID: googleAccountID, BridgeKey: bridgeKey, DisplayName: displayName,
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
		}); err != nil {
			t.Fatalf("EnsureAccount(): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: v2HashID, AccountID: googleAccountID, RemoteConversationID: legacyID,
			Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
			MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		const aliceID = "identity-collision-alice"
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: aliceID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
			MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
		}); err != nil {
			t.Fatalf("UpsertIdentity(): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(v2HashID, []sqlite.ConversationParticipant{{
			AccountID: googleAccountID, ConversationID: v2HashID, IdentityID: aliceID,
			Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
		}}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(): %v", err)
		}
		// Baseline: with matching nonempty rosters and no shadowing legacy row, adoption succeeds.
		if _, gotID, err := MirrorConversation(legacy, v2, legacyID); err != nil || gotID != v2HashID {
			t.Fatalf("MirrorConversation(baseline before collision) = (%q, %v), want (%q, nil)", gotID, err, v2HashID)
		}
		// Introducing a legacy conversation keyed by the v2 hash makes resolveLegacyConversationID
		// return v2HashID instead of legacyID, so adoption must now refuse.
		seedLegacyConversation(t, legacy, v2HashID, "sms", false)
		if _, _, err := MirrorConversation(legacy, v2, legacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(resolver collision) error = %v, want ErrConversationIdentityConflict", err)
		}
	})

	t.Run("displaced migrated google thread refuses replacement", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-migrated"
		aliceID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		if displaced, err := v2.DisplaceConversationRemoteID(googleAccountID, legacyID, 1_900_000_000_000); err != nil || !displaced {
			t.Fatalf("DisplaceConversationRemoteID() = (%v, %v), want true", displaced, err)
		}
		// Even before a replacement arrives, mirroring must refuse rather than minting a duplicate.
		if _, _, err := MirrorConversation(legacy, v2, legacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(displaced, no replacement) error = %v, want ErrConversationIdentityConflict", err)
		}
		// Now ingest mints Bob's replacement thread holding remote ID "google-migrated".
		bobID := v2keys.DeriveID("conversation", googleAccountID, legacyID+"\x1frebind\x1f1")
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: bobID, AccountID: googleAccountID, RemoteConversationID: legacyID,
			Kind: sqlite.ConversationKindDirect, Title: "Bob Replacement",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: 1_900_000_001_000, UpdatedAtMS: 1_900_000_001_000,
		}); err != nil {
			t.Fatalf("UpsertConversation(bob): %v", err)
		}
		if _, _, err := MirrorConversation(legacy, v2, legacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(displaced migrated + replacement) error = %v, want ErrConversationIdentityConflict", err)
		}
		// Even after Alice's displaced row is rebound to a new wire ID (clearing the
		// displaced: marker), Bob's non-derived owner must still be refused.
		if err := v2.ReassignConversationRemoteID(googleAccountID, "google-alice-new-wire-id", aliceID, 1_900_000_002_000); err != nil {
			t.Fatalf("ReassignConversationRemoteID(alice): %v", err)
		}
		if _, _, err := MirrorConversation(legacy, v2, legacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(rebound alice + bob replacement) error = %v, want ErrConversationIdentityConflict", err)
		}
	})

	t.Run("concurrent ingest race exercises retry branch for adoptable and unadoptable owners", func(t *testing.T) {
		legacy := openLegacyTestStore(t)
		v2 := openV2TestStore(t)
		const adoptID = "google-raced-adopt"
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: adoptID, Name: "Alice Raced",
			Participants:  `[{"name":"Alice","number":"+15550001111"}]`,
			LastMessageTS: 1_900_000_000_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy UpsertConversation(%q): %v", adoptID, err)
		}

		derived := sqlite.Conversation{
			ConversationID: v2keys.DeriveID("conversation", googleAccountID, adoptID),
			AccountID:      googleAccountID, RemoteConversationID: adoptID,
			Kind: sqlite.ConversationKindDirect, Title: "ingested concurrently",
			NotificationMode: sqlite.NotificationModeMuted, MetadataJSON: `{"ingested":true}`,
			CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
		}
		var injected int
		beforeMirrorConversationUpsert = func(acct, legacyID string) {
			if legacyID == adoptID {
				injected++
				if err := v2.UpsertConversation(derived); err != nil {
					t.Errorf("hook UpsertConversation(derived): %v", err)
				}
				const aliceID = "identity-raced-alice"
				if err := v2.UpsertIdentity(sqlite.Identity{
					IdentityID: aliceID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
					CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice",
					MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
				}); err != nil {
					t.Errorf("hook UpsertIdentity(alice): %v", err)
				}
				if err := v2.ReplaceConversationParticipants(derived.ConversationID, []sqlite.ConversationParticipant{{
					AccountID: googleAccountID, ConversationID: derived.ConversationID, IdentityID: aliceID,
					Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true,
				}}); err != nil {
					t.Errorf("hook ReplaceConversationParticipants(alice): %v", err)
				}
			}
		}
		t.Cleanup(func() { beforeMirrorConversationUpsert = nil })

		_, gotID, err := MirrorConversation(legacy, v2, adoptID)
		if err != nil || gotID != derived.ConversationID || injected != 1 {
			t.Fatalf("MirrorConversation(raced adopt) = (%q, %v, injected=%d), want (%q, nil, 1)", gotID, err, injected, derived.ConversationID)
		}
		if got, err := v2.GetConversation(derived.ConversationID); err != nil || !reflect.DeepEqual(got, derived) {
			t.Fatalf("derived row = %+v, %v; want untouched %+v", got, err, derived)
		}

		// Non-qualifying concurrent ingest (spaced Signal legacy ID raced by normalized owner) refuses.
		const spacedID = "signal:  +15550008888"
		const normalizedID = "signal:+15550008888"
		seedLegacyConversation(t, legacy, spacedID, "signal", false)
		beforeMirrorConversationUpsert = func(acct, legacyID string) {
			if legacyID == spacedID {
				if err := v2.UpsertConversation(sqlite.Conversation{
					ConversationID: v2keys.DeriveID("conversation", signalAccountID, normalizedID),
					AccountID:      signalAccountID, RemoteConversationID: normalizedID,
					Kind: sqlite.ConversationKindDirect, NotificationMode: sqlite.NotificationModeAll,
					MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
				}); err != nil {
					t.Errorf("hook UpsertConversation(spaced normalized): %v", err)
				}
			}
		}
		if _, _, err := MirrorConversation(legacy, v2, spacedID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(raced unadoptable) error = %v, want ErrConversationIdentityConflict", err)
		}
	})

	t.Run("concurrent rebind or deletion after bootstrap refuses stale adoption", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-migrated"
		beforeMirrorAdoptionReturn = func(acct, lID, adoptedID string) {
			if lID == legacyID {
				if _, err := v2.DisplaceConversationRemoteID(acct, lID, 1_900_000_005_000); err != nil {
					t.Errorf("hook DisplaceConversationRemoteID(): %v", err)
				}
			}
		}
		t.Cleanup(func() { beforeMirrorAdoptionReturn = nil })

		if _, _, err := MirrorConversation(legacy, v2, legacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(displaced mid-adopt) error = %v, want ErrConversationIdentityConflict", err)
		}
	})

	t.Run("concurrent platform change during adoption refuses submit and writes no outbox row", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-migrated"
		flipped := false
		beforeMirrorAdoptionReturn = func(acct, lID, adoptedID string) {
			if lID != legacyID || flipped {
				return
			}
			flipped = true
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID,
				Name:           "Migrated sms",
				Participants:   `[{"name":"Alice","number":"+15550001111"}]`,
				LastMessageTS:  1_900_000_005_000,
				SourcePlatform: "signal",
			}); err != nil {
				t.Errorf("hook UpsertConversation(platform flip): %v", err)
			}
		}
		t.Cleanup(func() { beforeMirrorAdoptionReturn = nil })

		registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
			googleAccountID: {TextSend: true},
			signalAccountID: {TextSend: true},
		}}
		deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
		_, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: legacyID,
			Body:           "must not enqueue on google after platform flipped to signal",
			IdempotencyKey: "adopt-platform-flip-key",
		})
		if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("SubmitText(platform flip mid-adopt) error = %v, want ErrConversationIdentityConflict", err)
		}
		if !flipped {
			t.Fatal("beforeMirrorAdoptionReturn hook did not fire")
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		for _, acct := range []string{googleAccountID, signalAccountID} {
			if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), acct, "adopt-platform-flip-key"); !errors.Is(err, sqlite.ErrNotFound) {
				t.Fatalf("FindByIdempotencyKey(%q) error = %v, want ErrNotFound", acct, err)
			}
		}
	})

	t.Run("concurrent legacy and v2 roster swap during adoption refuses submit and writes no outbox row", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-group-roster-swap"
		groupV2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		const ts = int64(1_900_000_000_000)

		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice and Carol",
			IsGroup:        true,
			Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"}]`,
			LastMessageTS:  ts,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       groupV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: legacyID,
			Kind:                 sqlite.ConversationKindGroup,
			Title:                "Alice and Carol",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts,
			UpdatedAtMS:          ts,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(): %v", err)
		}
		alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
		if err != nil {
			t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
		}
		bobID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550002222")
		carolID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550003333")
		for _, id := range []sqlite.Identity{
			{
				IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550002222", RawValue: "+15550002222", DisplayName: "Bob",
				MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
			},
			{
				IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol",
				MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
			},
		} {
			if err := v2.UpsertIdentity(id); err != nil {
				t.Fatalf("UpsertIdentity(%s): %v", id.DisplayName, err)
			}
		}
		if err := v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(initial): %v", err)
		}

		swapped := false
		beforeMirrorAdoptionReturn = func(acct, lID, adoptedID string) {
			if lID != legacyID || swapped {
				return
			}
			swapped = true
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID,
				Name:           "Alice and Bob",
				IsGroup:        true,
				Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Bob","number":"+15550002222"}]`,
				LastMessageTS:  ts + 1_000,
				SourcePlatform: "sms",
			}); err != nil {
				t.Errorf("hook legacy.UpsertConversation(swap): %v", err)
			}
			if err := v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
				{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
			}); err != nil {
				t.Errorf("hook v2.ReplaceConversationParticipants(swap): %v", err)
			}
		}
		t.Cleanup(func() { beforeMirrorAdoptionReturn = nil })

		registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
			googleAccountID: {TextSend: true},
		}}
		deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
		_, err = SubmitText(context.Background(), deps, TextInput{
			ConversationID: legacyID,
			Body:           "must not reach Bob after group roster swapped mid-adoption",
			IdempotencyKey: "adopt-group-roster-swap-key",
		})
		if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("SubmitText(group roster swap mid-adopt) error = %v, want ErrConversationIdentityConflict", err)
		}
		if !swapped {
			t.Fatal("beforeMirrorAdoptionReturn hook did not fire")
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "adopt-group-roster-swap-key"); !errors.Is(err, sqlite.ErrNotFound) {
			t.Fatalf("FindByIdempotencyKey error = %v, want ErrNotFound", err)
		}
	})

	t.Run("concurrent legacy and v2 roster swap before first natural-key check refuses submit and writes no outbox row", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-group-early-roster-swap"
		groupV2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		const ts = int64(1_900_000_000_000)

		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice and Carol",
			IsGroup:        true,
			Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"}]`,
			LastMessageTS:  ts,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       groupV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: legacyID,
			Kind:                 sqlite.ConversationKindGroup,
			Title:                "Alice and Carol",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts,
			UpdatedAtMS:          ts,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(): %v", err)
		}
		alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
		if err != nil {
			t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
		}
		bobID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550002222")
		carolID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550003333")
		for _, id := range []sqlite.Identity{
			{
				IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550002222", RawValue: "+15550002222", DisplayName: "Bob",
				MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
			},
			{
				IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol",
				MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
			},
		} {
			if err := v2.UpsertIdentity(id); err != nil {
				t.Fatalf("UpsertIdentity(%s): %v", id.DisplayName, err)
			}
		}
		if err := v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(initial): %v", err)
		}

		swapped := false
		beforeMirrorInitialNaturalKey = func(acct, lID string) {
			if lID != legacyID || swapped {
				return
			}
			swapped = true
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID,
				Name:           "Alice and Bob",
				IsGroup:        true,
				Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Bob","number":"+15550002222"}]`,
				LastMessageTS:  ts + 1_000,
				SourcePlatform: "sms",
			}); err != nil {
				t.Errorf("hook legacy.UpsertConversation(early swap): %v", err)
			}
			if err := v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
				{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
			}); err != nil {
				t.Errorf("hook v2.ReplaceConversationParticipants(early swap): %v", err)
			}
		}
		t.Cleanup(func() { beforeMirrorInitialNaturalKey = nil })

		registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
			googleAccountID: {TextSend: true},
		}}
		deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
		_, err = SubmitText(context.Background(), deps, TextInput{
			ConversationID: legacyID,
			Body:           "must not reach Bob after early group roster swap",
			IdempotencyKey: "adopt-group-early-roster-swap-key",
		})
		if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("SubmitText(early group roster swap) error = %v, want ErrConversationIdentityConflict", err)
		}
		if !swapped {
			t.Fatal("beforeMirrorInitialNaturalKey hook did not fire")
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "adopt-group-early-roster-swap-key"); !errors.Is(err, sqlite.ErrNotFound) {
			t.Fatalf("FindByIdempotencyKey error = %v, want ErrNotFound", err)
		}
	})

	t.Run("concurrent legacy and v2 roster swap between replay check and mirror refuses submit and writes no outbox row", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-group-replay-gap-roster-swap"
		groupV2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		const ts = int64(1_900_000_000_000)

		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice and Carol",
			IsGroup:        true,
			Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Carol","number":"+15550003333"}]`,
			LastMessageTS:  ts,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       groupV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: legacyID,
			Kind:                 sqlite.ConversationKindGroup,
			Title:                "Alice and Carol",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts,
			UpdatedAtMS:          ts,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(): %v", err)
		}
		alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
		if err != nil {
			t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
		}
		bobID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550002222")
		carolID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550003333")
		for _, id := range []sqlite.Identity{
			{
				IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550002222", RawValue: "+15550002222", DisplayName: "Bob",
				MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
			},
			{
				IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol",
				MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
			},
		} {
			if err := v2.UpsertIdentity(id); err != nil {
				t.Fatalf("UpsertIdentity(%s): %v", id.DisplayName, err)
			}
		}
		if err := v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(initial): %v", err)
		}

		swapped := false
		afterSubmitReplayCheck = func(acct, lID string) {
			if lID != legacyID || swapped {
				return
			}
			swapped = true
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID,
				Name:           "Alice and Bob",
				IsGroup:        true,
				Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Bob","number":"+15550002222"}]`,
				LastMessageTS:  ts + 1_000,
				SourcePlatform: "sms",
			}); err != nil {
				t.Errorf("hook legacy.UpsertConversation(replay-gap swap): %v", err)
			}
			if err := v2.ReplaceConversationParticipants(groupV2ID, []sqlite.ConversationParticipant{
				{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: googleAccountID, ConversationID: groupV2ID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
			}); err != nil {
				t.Errorf("hook v2.ReplaceConversationParticipants(replay-gap swap): %v", err)
			}
		}
		t.Cleanup(func() { afterSubmitReplayCheck = nil })

		registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
			googleAccountID: {TextSend: true},
		}}
		deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
		_, err = SubmitText(context.Background(), deps, TextInput{
			ConversationID: legacyID,
			Body:           "must not reach Bob after replay-gap group roster swap",
			IdempotencyKey: "adopt-group-replay-gap-swap-key",
		})
		if !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("SubmitText(replay-gap group roster swap) error = %v, want ErrConversationIdentityConflict", err)
		}
		if !swapped {
			t.Fatal("afterSubmitReplayCheck hook did not fire")
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		if _, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "adopt-group-replay-gap-swap-key"); !errors.Is(err, sqlite.ErrNotFound) {
			t.Fatalf("FindByIdempotencyKey error = %v, want ErrNotFound", err)
		}
	})

	t.Run("unchanged direct google thread accepts caller expected_peers containing unflagged known self number", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const (
			legacyID = "google-direct-with-unflagged-self"
			ts       = int64(1_900_000_000_000)
		)
		directV2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
		if err != nil {
			t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
		}
		selfID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550000000")
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID:     selfID,
			AccountID:      googleAccountID,
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550000000",
			RawValue:       "+15550000000",
			DisplayName:    "Me",
			IsSelf:         true,
			MetadataJSON:   "{}",
			CreatedAtMS:    ts,
			UpdatedAtMS:    ts,
		}); err != nil {
			t.Fatalf("UpsertIdentity(self): %v", err)
		}
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice",
			IsGroup:        false,
			Participants:   `[{"name":"Alice","number":"+15550001111"},{"name":"Me","number":"+15550000000"}]`,
			LastMessageTS:  ts,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       directV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: legacyID,
			Kind:                 sqlite.ConversationKindDirect,
			Title:                "Alice",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts,
			UpdatedAtMS:          ts,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(directV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: directV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: directV2ID, IdentityID: selfID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(): %v", err)
		}

		registry := submitTestRegistry{caps: map[string]bridge.CapabilitySet{
			googleAccountID: {TextSend: true},
		}}
		deps := Deps{Legacy: legacy, V2: v2, Service: newSubmitTestService(t, v2, registry, nil), Registry: registry}
		isGroup := false
		// Simulate /api/new-conversation returning both Alice and an unflagged self number.
		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID:  legacyID,
			Body:            "valid direct send with unflagged self in expected_peers",
			IdempotencyKey:  "direct-unflagged-self-ok-key",
			ExpectedIsGroup: &isGroup,
			ExpectedPeers:   []string{"+15550001111", "+15550000000"},
		})
		if err != nil {
			t.Fatalf("SubmitText(unflagged self in expected_peers) error = %v, want nil", err)
		}
		if sub.OutboxID == "" {
			t.Fatal("expected non-empty outbox_id")
		}
		// A genuinely different non-self peer must still be rejected.
		if _, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID:  legacyID,
			Body:            "must reject mismatched peer",
			IdempotencyKey:  "direct-unflagged-self-mismatch-key",
			ExpectedIsGroup: &isGroup,
			ExpectedPeers:   []string{"+15550002222", "+15550000000"},
		}); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("SubmitText(mismatched peer + self) error = %v, want ErrConversationIdentityConflict", err)
		}
	})

	t.Run("legacy-only self identity allows adopted google send and dispatch", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const (
			legacyID = "google-direct-legacy-only-self"
			ts       = int64(1_900_000_000_000)
		)
		directV2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
		if err != nil {
			t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
		}
		// Owner identity is NOT marked IsSelf in v2; ONLY legacy marks it is_me: true.
		ownerID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550009090")
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID:     ownerID,
			AccountID:      googleAccountID,
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009090",
			RawValue:       "+15550009090",
			DisplayName:    "Me",
			IsSelf:         false,
			MetadataJSON:   "{}",
			CreatedAtMS:    ts,
			UpdatedAtMS:    ts,
		}); err != nil {
			t.Fatalf("UpsertIdentity(owner): %v", err)
		}
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice",
			IsGroup:        false,
			// Exercise camelCase isMe + phone legacy participant format.
			Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Me","phone":"+15550009090","isMe":true}]`,
			LastMessageTS:  ts,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       directV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: legacyID,
			Kind:                 sqlite.ConversationKindDirect,
			Title:                "Alice",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts,
			UpdatedAtMS:          ts,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(directV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: directV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: directV2ID, IdentityID: ownerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(): %v", err)
		}

		adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-legacy-self-ok", AcceptedAt: time.Now()})
		registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
		service := newSubmitTestService(t, v2, registry, nil)
		deps := Deps{Legacy: legacy, V2: v2, Service: service, Registry: registry}
		isGroup := false
		sub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID:  legacyID,
			Body:            "valid send when only legacy marks owner isMe",
			IdempotencyKey:  "legacy-only-self-ok-key",
			ExpectedIsGroup: &isGroup,
			ExpectedPeers:   []string{"+15550001111", "+15550009090"},
		})
		if err != nil {
			t.Fatalf("SubmitText(legacy-only self) error = %v, want nil", err)
		}
		if sub.OutboxID == "" {
			t.Fatal("expected non-empty outbox_id")
		}
		// Simulate live ingest learning ownerID is IsSelf=true while the item is
		// still queued: dispatch and SQLite's ExpectedTarget check must still succeed.
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID:     ownerID,
			AccountID:      googleAccountID,
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009090",
			RawValue:       "+15550009090",
			DisplayName:    "Me",
			IsSelf:         true,
			MetadataJSON:   "{}",
			CreatedAtMS:    ts,
			UpdatedAtMS:    ts + 500,
		}); err != nil {
			t.Fatalf("UpsertIdentity(owner learned self): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(legacy-only self): %v", err)
		}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}
		row, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "legacy-only-self-ok-key")
		if err != nil || row.State != sqlite.OutboxConfirmed {
			t.Fatalf("FindByIdempotencyKey(legacy-only self) = (%+v, %v), want confirmed", row, err)
		}
		// Verify the ConversationRef handed to the transport adapter passes the real
		// Google CheckGoogleSendTarget for both flagged and unflagged remote self,
		// and still rejects a changed recipient (Bob).
		sentReqs := adapter.TextRequests()
		if len(sentReqs) != 1 {
			t.Fatalf("adapter.TextRequests() = %d, want 1", len(sentReqs))
		}
		ref := sentReqs[0].Conversation
		for _, tc := range []struct {
			name           string
			participants   []*gmproto.Participant
			wantContradict bool
		}{
			{
				name: "remote flags owner IsMe",
				participants: []*gmproto.Participant{
					{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15550001111"}},
					{FullName: "Me", IsMe: true, ID: &gmproto.SmallInfo{Number: "+15550009090"}},
				},
				wantContradict: false,
			},
			{
				name: "remote omits owner IsMe",
				participants: []*gmproto.Participant{
					{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15550001111"}},
					{FullName: "Me", IsMe: false, ID: &gmproto.SmallInfo{Number: "+15550009090"}},
				},
				wantContradict: false,
			},
			{
				name: "remote replaced Alice with Bob",
				participants: []*gmproto.Participant{
					{FullName: "Bob", ID: &gmproto.SmallInfo{Number: "+15550002222"}},
					{FullName: "Me", IsMe: true, ID: &gmproto.SmallInfo{Number: "+15550009090"}},
				},
				wantContradict: true,
			},
		} {
			check := ingest.CheckGoogleSendTarget(googleAccountID, ref, &gmproto.Conversation{
				ConversationID: legacyID,
				IsGroupChat:    false,
				Participants:   tc.participants,
			})
			if check.Contradicts != tc.wantContradict {
				t.Fatalf("CheckGoogleSendTarget(%s) Contradicts = %v, want %v (check=%+v, ref=%+v)", tc.name, check.Contradicts, tc.wantContradict, check, ref)
			}
		}
		// Reset owner back to IsSelf=false in v2 AND drop isMe from legacy to prove
		// persisted expected.SelfKeys still allows projection after an unflagged
		// legacy refresh.
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID:     ownerID,
			AccountID:      googleAccountID,
			Kind:           sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009090",
			RawValue:       "+15550009090",
			DisplayName:    "Me",
			IsSelf:         false,
			MetadataJSON:   "{}",
			CreatedAtMS:    ts,
			UpdatedAtMS:    ts + 1_000,
		}); err != nil {
			t.Fatalf("UpsertIdentity(owner unflagged): %v", err)
		}
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice",
			IsGroup:        false,
			Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Me","phone":"+15550009090"}]`,
			LastMessageTS:  ts + 1_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(unflagged refresh): %v", err)
		}
		projector := Projector{V2Store: v2, Outbox: outboxRepo, Legacy: legacy, Logger: zerolog.Nop()}
		cursor := newProjectorCursor(0)
		if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
			t.Fatalf("projectConfirmedSince(legacy-only self): %v", err)
		}
		projectedID := db.GoogleV2PlaceholderID(row.TransportRequestID)
		projected, err := legacy.GetMessageByID(projectedID)
		if err != nil || projected == nil || projected.ConversationID != legacyID {
			t.Fatalf("projected placeholder %q = (%+v, %v), want present in %q", projectedID, projected, err, legacyID)
		}

		// Separate regression: pre-existing unfiltered ExpectedTarget (PeerKeys has
		// both Alice and Owner, SelfKeys empty) while legacy marks Owner isMe: true
		// must pass the transactional guard's mergeLegacySelfKeysFromJSON filter.
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID,
			Name:           "Alice",
			IsGroup:        false,
			Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Me","phone":"+15550009090","isMe":true}]`,
			LastMessageTS:  ts + 2_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(restore isMe): %v", err)
		}
		unfilteredReqID := "req-unfiltered-legacy-self"
		unfilteredItem := sqlite.NewOutboxItem{
			OutboxID:           "outbox-unfiltered-legacy-self",
			AccountID:          googleAccountID,
			ConversationID:     directV2ID,
			Kind:               sqlite.OutboxKindText,
			IdempotencyKey:     "key-unfiltered-legacy-self",
			PayloadHash:        "hash-unfiltered-legacy-self",
			Operation:          "text.send",
			LocalMessageID:     "msg-unfiltered-legacy-self",
			TransportRequestID: unfilteredReqID,
			ExpectedTarget: &sqlite.ExpectedTarget{
				Kind:                 sqlite.ConversationKindDirect,
				RemoteConversationID: legacyID,
				PeerIdentityIDs:      []string{alice.IdentityID, ownerID},
				PeerKeys:             []string{"e164\x1f+15550001111", "e164\x1f+15550009090"},
				ExactPeers:           true,
			},
			ScheduledForMS: ts + 2_000,
		}
		if _, _, err := outboxRepo.EnqueueOutgoingMessage(context.Background(), unfilteredItem, sqlite.Message{
			MessageID:       unfilteredItem.LocalMessageID,
			ConversationID:  directV2ID,
			AccountID:       googleAccountID,
			RemoteMessageID: unfilteredReqID,
			Direction:       sqlite.MessageDirectionOutgoing,
			Body:            "pre-existing unfiltered snapshot",
			State:           sqlite.MessageStateActive,
			OccurredAtMS:    ts + 2_000,
		}); err != nil {
			t.Fatalf("EnqueueOutgoingMessage(unfiltered): %v", err)
		}
		leased, err := outboxRepo.LeaseDue(context.Background(), sqlite.LeaseRequest{
			Owner: "test-unfiltered", Now: time.UnixMilli(ts + 2_500), Duration: time.Minute, Limit: 1,
		})
		if err != nil || len(leased) != 1 || leased[0].LeaseToken == nil {
			t.Fatalf("LeaseDue(unfiltered) = (%+v, %v), want 1 lease", leased, err)
		}
		if err := outboxRepo.MarkTransportCalled(context.Background(), sqlite.Attempt{
			OutboxID:                     leased[0].OutboxID,
			LeaseToken:                   *leased[0].LeaseToken,
			AttemptToken:                 "att-unfiltered",
			StartedAt:                    time.UnixMilli(ts + 2_550),
			ExpectedRemoteConversationID: legacyID,
		}); err != nil {
			t.Fatalf("MarkTransportCalled(unfiltered): %v", err)
		}
		if err := outboxRepo.Confirm(context.Background(), sqlite.Confirmation{
			OutboxID:       leased[0].OutboxID,
			LeaseToken:     *leased[0].LeaseToken,
			ResultRemoteID: unfilteredReqID,
		}); err != nil {
			t.Fatalf("Confirm(unfiltered): %v", err)
		}
		if err := projector.projectConfirmedSince(context.Background(), &cursor); err != nil {
			t.Fatalf("projectConfirmedSince(unfiltered): %v", err)
		}
		unfilteredProjectedID := db.GoogleV2PlaceholderID(unfilteredReqID)
		if got, err := legacy.GetMessageByID(unfilteredProjectedID); err != nil || got == nil || got.ConversationID != legacyID {
			t.Fatalf("projected unfiltered placeholder %q = (%+v, %v), want present in %q", unfilteredProjectedID, got, err, legacyID)
		}

		// Dedicated unchanged-unflagged-owner regression: ownerID stays IsSelf=false
		// in v2 throughout SubmitText, DispatchDue, AND SendAgain (proves both
		// dispatch and SQLite SendAgain/MarkTransportCalled filter SelfIdentityIDs).
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-unchanged-unflagged-ok", AcceptedAt: time.Now()})
		unchangedSub, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID:  legacyID,
			Body:            "dispatch while owner remains unflagged in v2",
			IdempotencyKey:  "unchanged-unflagged-owner-key",
			ExpectedIsGroup: &isGroup,
			ExpectedPeers:   []string{"+15550001111", "+15550009090"},
		})
		if err != nil {
			t.Fatalf("SubmitText(unchanged unflagged owner): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(unchanged unflagged owner): %v", err)
		}
		unchangedRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "unchanged-unflagged-owner-key")
		if err != nil || unchangedRow.State != sqlite.OutboxConfirmed {
			t.Fatalf("unchanged unflagged owner row = (%+v, %v), want confirmed (sub=%+v)", unchangedRow, err, unchangedSub)
		}
		// Mark a second unchanged-unflagged-owner send uncertain, then verify
		// SendAgain succeeds (does NOT return ErrConversationIdentityConflict).
		sendAgainOrig, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID:  legacyID,
			Body:            "send again while owner remains unflagged in v2",
			IdempotencyKey:  "unchanged-unflagged-send-again-orig",
			ExpectedIsGroup: &isGroup,
			ExpectedPeers:   []string{"+15550001111", "+15550009090"},
		})
		if err != nil {
			t.Fatalf("SubmitText(send-again orig): %v", err)
		}
		saLeases, err := outboxRepo.LeaseDue(context.Background(), sqlite.LeaseRequest{
			Owner: "test-send-again", Now: time.Now().Add(time.Minute), Duration: time.Minute, Limit: 1,
		})
		if err != nil || len(saLeases) != 1 || saLeases[0].OutboxID != sendAgainOrig.OutboxID || saLeases[0].LeaseToken == nil {
			t.Fatalf("LeaseDue(send-again orig) = (%+v, %v), want %q", saLeases, err, sendAgainOrig.OutboxID)
		}
		if err := outboxRepo.MarkTransportCalled(context.Background(), sqlite.Attempt{
			OutboxID:                     saLeases[0].OutboxID,
			LeaseToken:                   *saLeases[0].LeaseToken,
			AttemptToken:                 "att-sa-orig",
			StartedAt:                    time.Now(),
			ExpectedRemoteConversationID: legacyID,
		}); err != nil {
			t.Fatalf("MarkTransportCalled(send-again orig): %v", err)
		}
		if err := outboxRepo.MarkUncertain(context.Background(), saLeases[0].OutboxID, *saLeases[0].LeaseToken, "transient", "send_text", "dropped response"); err != nil {
			t.Fatalf("MarkUncertain(send-again orig): %v", err)
		}
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-send-again-ok", AcceptedAt: time.Now()})
		if _, err := service.SendAgain(context.Background(), sendAgainOrig.OutboxID, "unchanged-unflagged-send-again-retry"); err != nil {
			t.Fatalf("SendAgain(unchanged unflagged owner) error = %v, want nil", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(send-again retry): %v", err)
		}
		saRetryRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "unchanged-unflagged-send-again-retry")
		if err != nil || saRetryRow.State != sqlite.OutboxConfirmed {
			t.Fatalf("SendAgain retry row = (%+v, %v), want confirmed", saRetryRow, err)
		}

		// Legacy-only owner completely ABSENT from v2 participants: expected.SelfKeys
		// must still flow into transport ref.Self so an unflagged remote owner passes.
		const absentOwnerLegacyID = "google-direct-owner-absent-from-v2"
		absentV2ID := v2keys.DeriveID("conversation", googleAccountID, absentOwnerLegacyID)
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: absentOwnerLegacyID,
			Name:           "Alice",
			IsGroup:        false,
			Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Me","phone":"+15550009191","isMe":true}]`,
			LastMessageTS:  ts + 3_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(absent owner): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       absentV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: absentOwnerLegacyID,
			Kind:                 sqlite.ConversationKindDirect,
			Title:                "Alice",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts + 3_000,
			UpdatedAtMS:          ts + 3_000,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(absent owner): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(absentV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: absentV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(absent owner): %v", err)
		}
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-absent-owner-ok", AcceptedAt: time.Now()})
		if _, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: absentOwnerLegacyID,
			Body:           "owner absent from v2",
			IdempotencyKey: "absent-owner-from-v2-key",
		}); err != nil {
			t.Fatalf("SubmitText(absent owner): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(absent owner): %v", err)
		}
		allReqs := adapter.TextRequests()
		absentReq := allReqs[len(allReqs)-1]
		absentCheck := ingest.CheckGoogleSendTarget(googleAccountID, absentReq.Conversation, &gmproto.Conversation{
			ConversationID: absentOwnerLegacyID,
			IsGroupChat:    false,
			Participants: []*gmproto.Participant{
				{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15550001111"}},
				{FullName: "Me", IsMe: false, ID: &gmproto.SmallInfo{Number: "+15550009191"}},
			},
		})
		if absentCheck.Contradicts {
			t.Fatalf("CheckGoogleSendTarget(owner absent from v2, unflagged remote) Contradicts = true, want false (check=%+v, ref=%+v)", absentCheck, absentReq.Conversation)
		}

		// Queued group regression: owner is absent from v2 at SubmitText time, then
		// live ingest adds the unflagged owner to the v2 group while the send is queued.
		// Both dispatch and SQLite must resolve SelfKeys and allow dispatch cleanly.
		const absentGroupLegacyID = "google-group-owner-appears-while-queued"
		absentGroupV2ID := v2keys.DeriveID("conversation", googleAccountID, absentGroupLegacyID)
		carolID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550003333")
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol",
			MetadataJSON: "{}", CreatedAtMS: ts + 4_000, UpdatedAtMS: ts + 4_000,
		}); err != nil {
			t.Fatalf("UpsertIdentity(Carol): %v", err)
		}
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: absentGroupLegacyID,
			Name:           "Alice and Carol",
			IsGroup:        true,
			Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Carol","phone":"+15550003333"},{"name":"Me","phone":"+15550009292","isMe":true}]`,
			LastMessageTS:  ts + 4_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(absent group): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       absentGroupV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: absentGroupLegacyID,
			Kind:                 sqlite.ConversationKindGroup,
			Title:                "Alice and Carol",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts + 4_000,
			UpdatedAtMS:          ts + 4_000,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(absent group): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(absentGroupV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: absentGroupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: absentGroupV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(absent group initial): %v", err)
		}
		// First attempt returns a retryable DispatchNotCalled failure after
		// MarkTransportCalled; MarkCalledNotDispatchedForPeers must filter SelfKeys
		// and keep the item retryable rather than rejecting as google_roster_changed.
		adapter.EnqueueTextError(bridge.OpError{
			Class:     bridge.FailureTransient,
			Operation: "send_text",
			Dispatch:  bridge.DispatchNotCalled,
			RetryAt:   time.Now().Add(-time.Second),
			Cause:     errors.New("transient phone lookup"),
		})
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-group-owner-appeared-ok", AcceptedAt: time.Now()})
		if _, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: absentGroupLegacyID,
			Body:           "group send before unflagged owner added to v2",
			IdempotencyKey: "group-owner-appears-while-queued-key",
		}); err != nil {
			t.Fatalf("SubmitText(absent group): %v", err)
		}
		// Now live ingest adds the unflagged owner to the v2 group while queued.
		lateOwnerID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550009292")
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: lateOwnerID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009292", RawValue: "+15550009292", DisplayName: "Me", IsSelf: false,
			MetadataJSON: "{}", CreatedAtMS: ts + 4_500, UpdatedAtMS: ts + 4_500,
		}); err != nil {
			t.Fatalf("UpsertIdentity(lateOwner): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(absentGroupV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: absentGroupV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: absentGroupV2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
			{AccountID: googleAccountID, ConversationID: absentGroupV2ID, IdentityID: lateOwnerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(absent group with late owner): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(group late owner first transient attempt): %v", err)
		}
		groupRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "group-owner-appears-while-queued-key")
		if err != nil || groupRow.State != sqlite.OutboxNotDispatched {
			t.Fatalf("group owner appeared row after transient lookup = (%+v, %v), want not_dispatched", groupRow, err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(group late owner retry): %v", err)
		}
		groupRow, err = outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "group-owner-appears-while-queued-key")
		if err != nil || groupRow.State != sqlite.OutboxConfirmed {
			t.Fatalf("group owner appeared row after retry = (%+v, %v), want confirmed", groupRow, err)
		}
		groupReqs := adapter.TextRequests()
		groupReq := groupReqs[len(groupReqs)-1]
		groupCheck := ingest.CheckGoogleSendTarget(googleAccountID, groupReq.Conversation, &gmproto.Conversation{
			ConversationID: absentGroupLegacyID,
			IsGroupChat:    true,
			Participants: []*gmproto.Participant{
				{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15550001111"}},
				{FullName: "Carol", ID: &gmproto.SmallInfo{Number: "+15550003333"}},
				{FullName: "Me", IsMe: true, ID: &gmproto.SmallInfo{Number: "+15550009292"}},
			},
		})
		if groupCheck.Contradicts {
			t.Fatalf("CheckGoogleSendTarget(group late owner) Contradicts = true, want false (check=%+v, ref=%+v)", groupCheck, groupReq.Conversation)
		}

		// Adoption recheck regression: legacy starts with Alice + flagged owner while v2
		// has Alice alone; during bootstrap legacy refreshes to Alice alone (dropping owner).
		// Compatible recheck must preserve verified SelfKeys so a subsequent remote lookup
		// containing Alice + unflagged owner still passes CheckGoogleSendTarget.
		const recheckLegacyID = "google-direct-recheck-drops-owner"
		recheckV2ID := v2keys.DeriveID("conversation", googleAccountID, recheckLegacyID)
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: recheckLegacyID,
			Name:           "Alice",
			IsGroup:        false,
			Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Me","phone":"+15550009494","isMe":true}]`,
			LastMessageTS:  ts + 5_000,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(recheck): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID:       recheckV2ID,
			AccountID:            googleAccountID,
			RemoteConversationID: recheckLegacyID,
			Kind:                 sqlite.ConversationKindDirect,
			Title:                "Alice",
			NotificationMode:     sqlite.NotificationModeAll,
			MetadataJSON:         "{}",
			CreatedAtMS:          ts + 5_000,
			UpdatedAtMS:          ts + 5_000,
		}); err != nil {
			t.Fatalf("v2.UpsertConversation(recheck): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(recheckV2ID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: recheckV2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(recheck): %v", err)
		}
		recheckHookFired := false
		beforeMirrorAdoptionReturn = func(acct, lID, adoptedID string) {
			if lID != recheckLegacyID || recheckHookFired {
				return
			}
			recheckHookFired = true
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: recheckLegacyID,
				Name:           "Alice",
				IsGroup:        false,
				Participants:   `[{"name":"Alice","phone":"+15550001111"}]`,
				LastMessageTS:  ts + 5_500,
				SourcePlatform: "sms",
			}); err != nil {
				t.Errorf("hook legacy.UpsertConversation(drop owner): %v", err)
			}
		}
		t.Cleanup(func() { beforeMirrorAdoptionReturn = nil })
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-recheck-self-preserved-ok", AcceptedAt: time.Now()})
		if _, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: recheckLegacyID,
			Body:           "preserve self keys across adoption recheck",
			IdempotencyKey: "recheck-preserve-self-keys",
		}); err != nil {
			t.Fatalf("SubmitText(recheck drops owner): %v", err)
		}
		beforeMirrorAdoptionReturn = nil
		if !recheckHookFired {
			t.Fatal("beforeMirrorAdoptionReturn hook did not fire for recheckLegacyID")
		}
		// Run a REAL live ingest worker event delivering Alice + unflagged owner
		// (+15550009494) while the send is queued: ingest must recognize the owner
		// via pending ExpectedTarget.SelfKeys without displacing recheckV2ID, update
		// participants without invalidating the queued row, and allow dispatch cleanly.
		msgRepo, err := sqlite.NewMessageRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewMessageRepository(): %v", err)
		}
		reactRepo, err := sqlite.NewReactionRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewReactionRepository(): %v", err)
		}
		counters := &ingest.Counters{}
		worker, err := ingest.NewWorker(ingest.WorkerConfig{
			Store:     v2,
			Messages:  msgRepo,
			Reactions: reactRepo,
			Counters:  counters,
			Logger:    zerolog.Nop(),
			Decoders: []ingest.DecoderRegistration{{
				Codec:    ingest.GoogleCodec,
				Platform: bridge.PlatformGoogle,
				Decoder:  ingest.NewGoogleDecoder(counters),
			}},
		})
		if err != nil {
			t.Fatalf("ingest.NewWorker(): %v", err)
		}
		sink, err := ingest.NewSink(ingest.SinkConfig{
			Messages: msgRepo,
			Worker:   worker,
			Counters: counters,
		})
		if err != nil {
			t.Fatalf("ingest.NewSink(): %v", err)
		}
		workerCtx, stopWorker := context.WithCancel(context.Background())
		workerDone := make(chan error, 1)
		go func() { workerDone <- worker.Run(workerCtx) }()
		t.Cleanup(func() {
			stopWorker()
			<-workerDone
		})
		for deadline := time.Now().Add(5 * time.Second); !worker.Running() && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		liveConvRec, err := ingest.GoogleConversationRecord(googleAccountID, 1, &gmproto.Conversation{
			ConversationID: recheckLegacyID,
			Name:           "Alice Live",
			IsGroupChat:    false,
			Participants: []*gmproto.Participant{
				{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15550001111"}},
				{FullName: "Me", IsMe: false, ID: &gmproto.SmallInfo{Number: "+15550009494"}},
			},
		}, time.Now())
		if err != nil {
			t.Fatalf("GoogleConversationRecord(late unflagged owner): %v", err)
		}
		if err := sink.AppendIngress(context.Background(), liveConvRec); err != nil {
			t.Fatalf("AppendIngress(late unflagged owner): %v", err)
		}
		if err := worker.Sync(context.Background()); err != nil {
			t.Fatalf("worker.Sync(late unflagged owner): %v", err)
		}
		if snap := counters.Snapshot(googleAccountID); snap.RemoteRebinds != 0 || snap.Quarantined != 0 {
			t.Fatalf("live ingest counters after late unflagged owner = %+v, want RemoteRebinds=0 Quarantined=0", snap)
		}
		boundConv, err := v2.GetConversationByRemote(googleAccountID, recheckLegacyID)
		if err != nil || boundConv.ConversationID != recheckV2ID {
			t.Fatalf("GetConversationByRemote(%q) = (%+v, %v), want preserved %q", recheckLegacyID, boundConv, err, recheckV2ID)
		}
		recheckParts, err := v2.ListParticipants(recheckV2ID)
		if err != nil || len(recheckParts) != 2 {
			t.Fatalf("ListParticipants(%q) = (%+v, %v), want 2 participants (Alice + unflagged owner)", recheckV2ID, recheckParts, err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(recheck drops owner): %v", err)
		}
		recheckRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "recheck-preserve-self-keys")
		if err != nil || recheckRow.State != sqlite.OutboxConfirmed {
			t.Fatalf("recheck preserve self row = (%+v, %v), want confirmed", recheckRow, err)
		}
		recheckReqs := adapter.TextRequests()
		recheckReq := recheckReqs[len(recheckReqs)-1]
		recheckCheck := ingest.CheckGoogleSendTarget(googleAccountID, recheckReq.Conversation, &gmproto.Conversation{
			ConversationID: recheckLegacyID,
			IsGroupChat:    false,
			Participants: []*gmproto.Participant{
				{FullName: "Alice", ID: &gmproto.SmallInfo{Number: "+15550001111"}},
				{FullName: "Me", IsMe: false, ID: &gmproto.SmallInfo{Number: "+15550009494"}},
			},
		})
		if recheckCheck.Contradicts {
			t.Fatalf("CheckGoogleSendTarget(recheck dropped owner, unflagged remote) Contradicts = true, want false (check=%+v, ref=%+v)", recheckCheck, recheckReq.Conversation)
		}
		// Negative control through the same live ingest worker: replacing Alice with
		// Bob while another send is queued must still displace recheckV2ID and refuse dispatch.
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: recheckLegacyID,
			Name:           "Alice",
			IsGroup:        false,
			Participants:   `[{"name":"Alice","phone":"+15550001111"},{"name":"Me","phone":"+15550009494","isMe":true}]`,
			LastMessageTS:  ts + 5_700,
			SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy.UpsertConversation(restore recheck): %v", err)
		}
		if _, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID: recheckLegacyID,
			Body:           "must reject if live ingest replaces Alice with Bob",
			IdempotencyKey: "recheck-bob-displace-key",
		}); err != nil {
			t.Fatalf("SubmitText(recheck bob negative control): %v", err)
		}
		bobConvRec, err := ingest.GoogleConversationRecord(googleAccountID, 1, &gmproto.Conversation{
			ConversationID: recheckLegacyID,
			Name:           "Bob Replacement",
			IsGroupChat:    false,
			Participants: []*gmproto.Participant{
				{FullName: "Bob", ID: &gmproto.SmallInfo{Number: "+15550002222"}},
				{FullName: "Me", IsMe: false, ID: &gmproto.SmallInfo{Number: "+15550009494"}},
			},
		}, time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("GoogleConversationRecord(bob replacement): %v", err)
		}
		if err := sink.AppendIngress(context.Background(), bobConvRec); err != nil {
			t.Fatalf("AppendIngress(bob replacement): %v", err)
		}
		if err := worker.Sync(context.Background()); err != nil {
			t.Fatalf("worker.Sync(bob replacement): %v", err)
		}
		if snap := counters.Snapshot(googleAccountID); snap.RemoteRebinds != 1 {
			t.Fatalf("live ingest counters after Bob replacement = %+v, want RemoteRebinds=1", snap)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(bob replacement): %v", err)
		}
		bobRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "recheck-bob-displace-key")
		if err != nil || bobRow.State != sqlite.OutboxRejected {
			t.Fatalf("bob replacement row = (%+v, %v), want rejected", bobRow, err)
		}

		// Mismatched non-self peer must still be rejected.
		if _, err := SubmitText(context.Background(), deps, TextInput{
			ConversationID:  legacyID,
			Body:            "must reject mismatched peer",
			IdempotencyKey:  "legacy-only-self-mismatch-key",
			ExpectedIsGroup: &isGroup,
			ExpectedPeers:   []string{"+15550002222", "+15550009090"},
		}); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("SubmitText(legacy-only self mismatch) error = %v, want ErrConversationIdentityConflict", err)
		}
	})

	t.Run("native google direct send succeeds after ingest learns owner IsSelf account-wide", func(t *testing.T) {
		_, v2 := openMigratedTestStores(t)
		const ts = int64(1_900_000_060_000)
		const remoteConv = "google-native-learned-self"
		convID := v2keys.DeriveID("conversation", googleAccountID, remoteConv)
		aliceID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550001111")
		ownerID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550009595")
		bobID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550002222")

		for _, id := range []sqlite.Identity{
			{IdentityID: aliceID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550001111", RawValue: "+15550001111", DisplayName: "Alice", IsSelf: false, MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
			{IdentityID: ownerID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550009595", RawValue: "+15550009595", DisplayName: "Me", IsSelf: false, MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
			{IdentityID: bobID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"), CanonicalValue: "+15550002222", RawValue: "+15550002222", DisplayName: "Bob", IsSelf: false, MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts},
		} {
			if err := v2.UpsertIdentity(id); err != nil {
				t.Fatalf("UpsertIdentity(%s): %v", id.DisplayName, err)
			}
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: convID, AccountID: googleAccountID, RemoteConversationID: remoteConv,
			Kind: sqlite.ConversationKindDirect, Title: "Alice",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: ts, UpdatedAtMS: ts,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: convID, IdentityID: aliceID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: convID, IdentityID: ownerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(initial): %v", err)
		}

		adapter := scripted.New(googleAccountID, bridge.PlatformGoogle)
		registry := scriptedDispatchRegistry{adapter: adapter, caps: bridge.CapabilitySet{TextSend: true}}
		service := newSubmitTestService(t, v2, registry, nil)
		nativeDeps := NativeDeps{V2: v2, Service: service, Registry: registry}
		outboxRepo, err := sqlite.NewOutboxRepository(v2, time.Now)
		if err != nil {
			t.Fatalf("NewOutboxRepository(): %v", err)
		}

		// Capture native sends while ownerID is still unflagged (IsSelf=false), so
		// ExpectedTarget.PeerIdentityIDs contains both aliceID and ownerID.
		// Schedule saOrig in the future so DispatchDue deterministically processes
		// only the retry item first.
		future := time.Now().Add(time.Hour)
		if _, err := SubmitTextV2(context.Background(), nativeDeps, TextInput{
			ConversationID: convID,
			Body:           "native send before owner learned self",
			IdempotencyKey: "native-learned-self-retry-key",
		}); err != nil {
			t.Fatalf("SubmitTextV2(retry case): %v", err)
		}
		saOrig, err := SubmitTextV2(context.Background(), nativeDeps, TextInput{
			ConversationID: convID,
			Body:           "native send-again before owner learned self",
			IdempotencyKey: "native-learned-self-sa-orig",
			NotBefore:      future,
		})
		if err != nil {
			t.Fatalf("SubmitTextV2(send-again case): %v", err)
		}

		// Now another conversation's ingest marks ownerID IsSelf=true account-wide.
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: ownerID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009595", RawValue: "+15550009595", DisplayName: "Me", IsSelf: true,
			MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts + 1_000,
		}); err != nil {
			t.Fatalf("UpsertIdentity(owner learned self): %v", err)
		}

		// First attempt fails transiently with DispatchNotCalled, then succeeds on retry.
		adapter.EnqueueTextError(bridge.OpError{
			Class:     bridge.FailureTransient,
			Operation: "send_text",
			Dispatch:  bridge.DispatchNotCalled,
			RetryAt:   time.Now().Add(-time.Second),
			Cause:     errors.New("transient native lookup"),
		})
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-native-learned-self-ok", AcceptedAt: time.Now()})
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(native transient): %v", err)
		}
		row, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "native-learned-self-retry-key")
		if err != nil || row.State != sqlite.OutboxNotDispatched {
			t.Fatalf("native row after transient = (%+v, %v), want not_dispatched", row, err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(native retry confirm): %v", err)
		}
		row, err = outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "native-learned-self-retry-key")
		if err != nil || row.State != sqlite.OutboxConfirmed {
			t.Fatalf("native row after retry = (%+v, %v), want confirmed", row, err)
		}

		// Mark second native send uncertain and verify SendAgain succeeds after owner learned self.
		saLeases, err := outboxRepo.LeaseDue(context.Background(), sqlite.LeaseRequest{
			Owner: "test-native-sa", Now: future.Add(time.Minute), Duration: time.Minute, Limit: 1,
		})
		if err != nil || len(saLeases) != 1 || saLeases[0].OutboxID != saOrig.OutboxID || saLeases[0].LeaseToken == nil {
			t.Fatalf("LeaseDue(native sa) = (%+v, %v), want %q", saLeases, err, saOrig.OutboxID)
		}
		if err := outboxRepo.MarkTransportCalled(context.Background(), sqlite.Attempt{
			OutboxID: saOrig.OutboxID, LeaseToken: *saLeases[0].LeaseToken, AttemptToken: "att-native-sa",
			StartedAt: time.Now(), ExpectedRemoteConversationID: remoteConv,
		}); err != nil {
			t.Fatalf("MarkTransportCalled(native sa): %v", err)
		}
		if err := outboxRepo.MarkUncertain(context.Background(), saOrig.OutboxID, *saLeases[0].LeaseToken, "transient", "send_text", "dropped"); err != nil {
			t.Fatalf("MarkUncertain(native sa): %v", err)
		}
		adapter.EnqueueTextResult(bridge.SendResult{RemoteMessageID: "gm-native-sa-ok", AcceptedAt: time.Now()})
		if _, err := service.SendAgain(context.Background(), saOrig.OutboxID, "native-learned-self-sa-retry"); err != nil {
			t.Fatalf("SendAgain(native learned self) error = %v, want nil", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(native sa retry): %v", err)
		}
		saRetryRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "native-learned-self-sa-retry")
		if err != nil || saRetryRow.State != sqlite.OutboxConfirmed {
			t.Fatalf("native SendAgain retry row = (%+v, %v), want confirmed", saRetryRow, err)
		}

		// Negative control 1: genuine recipient replacement (Alice -> Bob) still rejects.
		if _, err := SubmitTextV2(context.Background(), nativeDeps, TextInput{
			ConversationID: convID,
			Body:           "must reject if Alice replaced by Bob",
			IdempotencyKey: "native-learned-self-bob-reject",
		}); err != nil {
			t.Fatalf("SubmitTextV2(bob control): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(convID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: convID, IdentityID: bobID, Role: sqlite.ParticipantRoleMember, DisplayName: "Bob", IsActive: true},
			{AccountID: googleAccountID, ConversationID: convID, IdentityID: ownerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(bob control): %v", err)
		}
		bobCtrlRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "native-learned-self-bob-reject")
		if err != nil || bobCtrlRow.State != sqlite.OutboxRejected || bobCtrlRow.ErrorCode == nil || *bobCtrlRow.ErrorCode != "google_roster_changed" {
			t.Fatalf("native bob replacement row = (%+v, %v), want rejected/google_roster_changed", bobCtrlRow, err)
		}

		// Negative control 2: if all captured expected peers later become IsSelf=true
		// (leaving zero non-self recipients), dispatch must still reject via
		// expectedTargetMismatch (non-derived conversation ID bypasses missingDerivedGooglePeerRoster).
		const selfOnlyRemote = "google-native-all-became-self"
		const selfOnlyConvID = "conv-native-all-became-self"
		selfOnlyOwnerID := v2keys.DeriveID("identity", googleAccountID, "e164\x1f+15550009696")
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: selfOnlyOwnerID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009696", RawValue: "+15550009696", DisplayName: "Me2", IsSelf: false,
			MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts,
		}); err != nil {
			t.Fatalf("UpsertIdentity(selfOnlyOwner): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: selfOnlyConvID, AccountID: googleAccountID, RemoteConversationID: selfOnlyRemote,
			Kind: sqlite.ConversationKindDirect, Title: "Me2",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: ts, UpdatedAtMS: ts,
		}); err != nil {
			t.Fatalf("UpsertConversation(selfOnly): %v", err)
		}
		if err := v2.ReplaceConversationParticipants(selfOnlyConvID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: selfOnlyConvID, IdentityID: selfOnlyOwnerID, Role: sqlite.ParticipantRoleMember, DisplayName: "Me2", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(selfOnly): %v", err)
		}
		if _, err := SubmitTextV2(context.Background(), nativeDeps, TextInput{
			ConversationID: selfOnlyConvID,
			Body:           "must reject if sole expected peer becomes self",
			IdempotencyKey: "native-all-peers-became-self-reject",
		}); err != nil {
			t.Fatalf("SubmitTextV2(selfOnly): %v", err)
		}
		if err := v2.UpsertIdentity(sqlite.Identity{
			IdentityID: selfOnlyOwnerID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
			CanonicalValue: "+15550009696", RawValue: "+15550009696", DisplayName: "Me2", IsSelf: true,
			MetadataJSON: "{}", CreatedAtMS: ts, UpdatedAtMS: ts + 2_000,
		}); err != nil {
			t.Fatalf("UpsertIdentity(selfOnlyOwner -> self): %v", err)
		}
		if _, err := service.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue(selfOnly): %v", err)
		}
		selfOnlyRow, err := outboxRepo.FindByIdempotencyKey(context.Background(), googleAccountID, "native-all-peers-became-self-reject")
		if err != nil || selfOnlyRow.State != sqlite.OutboxRejected || selfOnlyRow.ErrorCode == nil || *selfOnlyRow.ErrorCode != "google_roster_changed" {
			t.Fatalf("native all-peers-became-self row = (%+v, %v), want rejected/google_roster_changed", selfOnlyRow, err)
		}
	})

	t.Run("mark-read refuses google thread whose legacy participants switched to another person", func(t *testing.T) {
		legacy, v2 := openMigratedTestStores(t)
		const legacyID = "google-migrated"
		aliceV2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
		device, err := v2.GetLocalInstallationDevice(context.Background(), googleAccountID)
		if err != nil {
			t.Fatalf("GetLocalInstallationDevice(): %v", err)
		}
		beforeCursor, beforeErr := v2.GetReadCursor(device.DeviceID, aliceV2ID)

		// Legacy snapshot replaces thread participants with Bob while v2 still holds Alice.
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: legacyID, Name: "Bob Replacement",
			Participants:  `[{"name":"Bob","number":"+15559998888"}]`,
			LastMessageTS: 1_900_000_000_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy UpsertConversation(bob): %v", err)
		}
		if err := MirrorReadCursor(context.Background(), legacy, v2, legacyID, 1_950_000_000_000); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorReadCursor(legacy replaced with Bob) error = %v, want ErrConversationIdentityConflict", err)
		}
		afterCursor, afterErr := v2.GetReadCursor(device.DeviceID, aliceV2ID)
		if !reflect.DeepEqual(afterCursor, beforeCursor) || (afterErr == nil) != (beforeErr == nil) {
			t.Fatalf("Alice's cursor changed from (%+v, %v) to (%+v, %v)", beforeCursor, beforeErr, afterCursor, afterErr)
		}
	})

	t.Run("partially overlapping google group refuses adoption", func(t *testing.T) {
		legacy := openLegacyTestStore(t)
		v2 := openV2TestStore(t)
		const groupLegacyID = "google-group-overlap"
		v2GroupID := v2keys.DeriveID("conversation", googleAccountID, groupLegacyID)
		bridgeKey, displayName := accountBootstrap(googleAccountID)
		if _, err := v2.EnsureAccount(sqlite.Account{
			AccountID: googleAccountID, BridgeKey: bridgeKey, DisplayName: displayName,
			Mode: sqlite.AccountModeLive, Enabled: true, ConfigJSON: "{}",
			CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
		}); err != nil {
			t.Fatalf("EnsureAccount(): %v", err)
		}
		if err := v2.UpsertConversation(sqlite.Conversation{
			ConversationID: v2GroupID, AccountID: googleAccountID, RemoteConversationID: groupLegacyID,
			Kind: sqlite.ConversationKindGroup, Title: "Alice + Carol",
			NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
			CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
		}); err != nil {
			t.Fatalf("UpsertConversation(): %v", err)
		}
		for _, peer := range []struct{ id, phone, name string }{
			{"id-alice-grp", "+15550001111", "Alice"},
			{"id-carol-grp", "+15550003333", "Carol"},
		} {
			if err := v2.UpsertIdentity(sqlite.Identity{
				IdentityID: peer.id, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: peer.phone, RawValue: peer.phone, DisplayName: peer.name,
				MetadataJSON: "{}", CreatedAtMS: 1_800_000_000_000, UpdatedAtMS: 1_800_000_000_000,
			}); err != nil {
				t.Fatalf("UpsertIdentity(%s): %v", peer.name, err)
			}
		}
		if err := v2.ReplaceConversationParticipants(v2GroupID, []sqlite.ConversationParticipant{
			{AccountID: googleAccountID, ConversationID: v2GroupID, IdentityID: "id-alice-grp", Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
			{AccountID: googleAccountID, ConversationID: v2GroupID, IdentityID: "id-carol-grp", Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
		}); err != nil {
			t.Fatalf("ReplaceConversationParticipants(): %v", err)
		}
		// Legacy group shares Carol but swaps Alice -> Bob: must refuse adoption.
		if err := legacy.UpsertConversation(&db.Conversation{
			ConversationID: groupLegacyID, Name: "Bob + Carol", IsGroup: true,
			Participants:  `[{"name":"Bob","number":"+15550002222"},{"name":"Carol","number":"+15550003333"}]`,
			LastMessageTS: 1_900_000_000_000, SourcePlatform: "sms",
		}); err != nil {
			t.Fatalf("legacy UpsertConversation(): %v", err)
		}
		if _, _, err := MirrorConversation(legacy, v2, groupLegacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
			t.Fatalf("MirrorConversation(partially overlapping group) error = %v, want ErrConversationIdentityConflict", err)
		}
	})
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

func TestMirrorRefusesGoogleAdoptionWithMixedValidAndUnverifiableLegacyParticipants(t *testing.T) {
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
			const legacyID = "google-group-mixed-legacy"
			v2ID := v2keys.DeriveID("conversation", googleAccountID, legacyID)
			alice, err := v2.GetIdentityByCanonical(googleAccountID, sqlite.IdentityKind("e164"), "+15550001111")
			if err != nil {
				t.Fatalf("GetIdentityByCanonical(Alice): %v", err)
			}
			const carolID = "identity-carol-mixed-legacy"
			if err := v2.UpsertIdentity(sqlite.Identity{
				IdentityID: carolID, AccountID: googleAccountID, Kind: sqlite.IdentityKind("e164"),
				CanonicalValue: "+15550003333", RawValue: "+15550003333", DisplayName: "Carol",
				MetadataJSON: "{}", CreatedAtMS: 1_900_000_000_000, UpdatedAtMS: 1_900_000_000_000,
			}); err != nil {
				t.Fatalf("UpsertIdentity(Carol): %v", err)
			}
			if err := v2.UpsertConversation(sqlite.Conversation{
				ConversationID: v2ID, AccountID: googleAccountID, RemoteConversationID: legacyID,
				Kind: sqlite.ConversationKindGroup, Title: "Alice + Carol",
				NotificationMode: sqlite.NotificationModeAll, MetadataJSON: "{}",
				CreatedAtMS: 1_900_000_000_000, UpdatedAtMS: 1_900_000_000_000,
			}); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}
			if err := v2.ReplaceConversationParticipants(v2ID, []sqlite.ConversationParticipant{
				{AccountID: googleAccountID, ConversationID: v2ID, IdentityID: alice.IdentityID, Role: sqlite.ParticipantRoleMember, DisplayName: "Alice", IsActive: true},
				{AccountID: googleAccountID, ConversationID: v2ID, IdentityID: carolID, Role: sqlite.ParticipantRoleMember, DisplayName: "Carol", IsActive: true},
			}); err != nil {
				t.Fatalf("ReplaceConversationParticipants(): %v", err)
			}
			if err := legacy.UpsertConversation(&db.Conversation{
				ConversationID: legacyID, Name: "Alice + Carol + Extra", IsGroup: true,
				Participants: tc.participants, LastMessageTS: 1_900_000_000_000, SourcePlatform: "sms",
			}); err != nil {
				t.Fatalf("legacy.UpsertConversation(): %v", err)
			}
			if _, _, err := MirrorConversation(legacy, v2, legacyID); !errors.Is(err, sqlite.ErrConversationIdentityConflict) {
				t.Fatalf("MirrorConversation(%s) error = %v, want ErrConversationIdentityConflict", tc.name, err)
			}
		})
	}
}
