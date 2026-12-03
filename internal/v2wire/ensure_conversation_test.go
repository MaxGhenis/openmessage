package v2wire

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func openTestV2Store(t *testing.T) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestEnsureConversationCreatesAndPreservesExistingMetadata(t *testing.T) {
	store := openTestV2Store(t)

	created, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "3105",
		Title:                "David Charron",
		Participants: []ParticipantSeed{{
			Raw:  "+15105049554",
			Name: "David Charron",
		}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(create): %v", err)
	}
	wantID := v2keys.DeriveID("conversation", googleAccountID, "3105")
	if created.ConversationID != wantID {
		t.Fatalf("conversation_id = %q, want %q", created.ConversationID, wantID)
	}
	if created.AccountID != googleAccountID || created.RemoteConversationID != "3105" {
		t.Fatalf("unexpected created conversation: %+v", created)
	}
	if created.Title != "David Charron" || created.Kind != sqlite.ConversationKindDirect {
		t.Fatalf("unexpected title/kind: %+v", created)
	}

	peers, err := store.ListConversationPeerIdentities(googleAccountID, created.ConversationID)
	if err != nil {
		t.Fatalf("ListConversationPeerIdentities(): %v", err)
	}
	if len(peers) != 1 || peers[0].CanonicalValue != "+15105049554" {
		t.Fatalf("peers = %+v, want [+15105049554]", peers)
	}

	// Mutate existing conversation metadata, then ensure again: existing row
	// must be returned untouched rather than reset.
	created.Title = "Custom Name"
	created.IsFavorite = true
	created.LastMessageAtMS = 999999
	if err := store.UpsertConversation(created); err != nil {
		t.Fatalf("UpsertConversation(update): %v", err)
	}

	reused, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "3105",
		Title:                "+15105049554",
		Participants: []ParticipantSeed{{
			Raw:  "+15105049554",
			Name: "+15105049554",
		}},
	})
	if err != nil {
		t.Fatalf("EnsureConversation(reuse): %v", err)
	}
	if reused.ConversationID != created.ConversationID {
		t.Fatalf("reused conversation_id = %q, want %q", reused.ConversationID, created.ConversationID)
	}
	if reused.Title != "Custom Name" || !reused.IsFavorite || reused.LastMessageAtMS != 999999 {
		t.Fatalf("existing conversation metadata was overwritten: %+v", reused)
	}
}

func TestEnsureConversationStepsPastPrimaryKeyCollision(t *testing.T) {
	store := openTestV2Store(t)

	// Simulate a displaced conversation that still holds the default derived
	// primary key for remote ID "42" while currently bound to another remote ID.
	collidingID := v2keys.DeriveID("conversation", googleAccountID, "42")
	if err := ensureAccountAndDevice(store, googleAccountID, "google_messages", 1000); err != nil {
		t.Fatalf("ensureAccountAndDevice(): %v", err)
	}
	if err := store.UpsertConversation(sqlite.Conversation{
		ConversationID:       collidingID,
		AccountID:            googleAccountID,
		RemoteConversationID: "displaced:42",
		Kind:                 sqlite.ConversationKindDirect,
		Title:                "Former Holder",
		NotificationMode:     sqlite.NotificationModeAll,
		MetadataJSON:         "{}",
		CreatedAtMS:          1000,
		UpdatedAtMS:          1000,
	}); err != nil {
		t.Fatalf("seed displaced conversation: %v", err)
	}

	ensured, err := EnsureConversation(store, ConversationSeed{
		Platform:             "sms",
		RemoteConversationID: "42",
		Title:                "New Holder",
	})
	if err != nil {
		t.Fatalf("EnsureConversation(): %v", err)
	}
	if ensured.ConversationID == collidingID {
		t.Fatalf("expected collision step-past ID, got colliding %q", collidingID)
	}
	if ensured.RemoteConversationID != "42" {
		t.Fatalf("remote_conversation_id = %q, want 42", ensured.RemoteConversationID)
	}
}

func TestEnsureConversationValidation(t *testing.T) {
	store := openTestV2Store(t)

	if _, err := EnsureConversation(nil, ConversationSeed{Platform: "sms", RemoteConversationID: "1"}); err == nil {
		t.Fatal("expected error for nil store")
	}
	if _, err := EnsureConversation(store, ConversationSeed{Platform: "sms", RemoteConversationID: "   "}); err == nil {
		t.Fatal("expected error for empty remote conversation ID")
	}
	if _, err := EnsureConversation(store, ConversationSeed{Platform: "telegram", RemoteConversationID: "1"}); !errors.Is(err, ErrPlatformNotSendable) {
		t.Fatalf("err = %v, want ErrPlatformNotSendable", err)
	}
}
