package migration

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	legacydb "github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2read"
)

// The copy writes into a new store, so migration 0015 has already run and must
// not have started the copied chats as read.
func TestCopyFromLegacyKeepsItsUnreadCounts(t *testing.T) {
	root := t.TempDir()
	legacyPath := filepath.Join(root, "legacy.sqlite3")
	legacy, err := legacydb.New(legacyPath)
	mustNoError(t, err)
	wants := map[string]int{"none-read": 3, "more-than-stored": 3, "some-read": 2, "all-read": 0, "empty": 0}
	for id, unread := range wants {
		if id == "more-than-stored" {
			unread = 5
		}
		mustNoError(t, legacy.UpsertConversation(&legacydb.Conversation{
			ConversationID: id, Name: id, Participants: `[]`, SourcePlatform: "sms",
			LastMessageTS: fixtureBaseMS + 3, UnreadCount: unread,
		}))
		for i := int64(1); i <= 3 && id != "empty"; i++ {
			mustNoError(t, legacy.UpsertMessage(&legacydb.Message{
				MessageID: fmt.Sprintf("%s-%d", id, i), ConversationID: id, SenderName: "Sender", SenderNumber: "+15559999999",
				Body: "hello", TimestampMS: fixtureBaseMS + i, SourcePlatform: "sms",
			}))
		}
	}
	mustNoError(t, legacy.Close())

	staged := filepath.Join(root, "staged.sqlite3")
	target := filepath.Join(root, "target")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath, TempStorePath: staged, TempBlobPath: filepath.Join(root, "blobs"),
		TargetPath: target, TargetStorePath: filepath.Join(target, "store.sqlite3"), Check: true,
	})
	mustNoError(t, err)
	store, err := sqlite.Open(staged)
	mustNoError(t, err)
	defer store.Close()
	check := func(when string) {
		t.Helper()
		for id, want := range wants {
			conversation, err := v2read.New(store).GetConversation(id)
			mustNoError(t, err)
			if conversation.UnreadCount != want {
				t.Errorf("%s: %s: v2 unread = %d, want %d", when, id, conversation.UnreadCount, want)
			}
		}
	}
	check("after the copy")

	// Older history that arrives later doesn't count.
	messages, err := sqlite.NewMessageRepository(store, time.Now)
	mustNoError(t, err)
	for id := range wants {
		mustNoError(t, messages.ImportMessage(context.Background(), sqlite.MessageProjection{Message: sqlite.Message{
			MessageID: id + "-older", RemoteMessageID: id + "-older", AccountID: "google-primary",
			ConversationID: v2keys.DeriveID("conversation", "google-primary", id),
			Direction:      sqlite.MessageDirectionIncoming, Body: "hello", State: sqlite.MessageStateActive, OccurredAtMS: fixtureBaseMS,
		}}))
	}
	check("after older history")
}
