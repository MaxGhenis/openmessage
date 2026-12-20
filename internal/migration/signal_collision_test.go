package migration

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	legacydb "github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

// When a legacy Signal store holds both a previous account's numeric outgoing
// row and the current account's "<ts>:<hash>" collision fallback at the same
// timestamp, migration must attach a non-self sender_identity_id to the
// displaced previous-account row (blocking v2 edits under the current account)
// while keeping the current account's fallback row editable.
func TestMigratedSignalCrossAccountCollisionPreservesDisplacedSenderOwnership(t *testing.T) {
	const (
		oldMe  = "+15559990000"
		me     = "+15551230000"
		taylor = "+15551234567"
		thread = "signal:" + taylor
		ts     = int64(1700000000000)
	)
	root := t.TempDir()
	legacyPath := filepath.Join(root, "messages.db")
	legacy, err := legacydb.New(legacyPath)
	mustNoError(t, err)
	mustNoError(t, legacy.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread,
		Name:           "Taylor",
		SourcePlatform: "signal",
		LastMessageTS:  ts,
		Participants:   `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	fallbackHash := v2keys.SignalIncomingSourceID(thread, me, ts)
	fallbackSourceID := "1700000000000:" + fallbackHash
	desktopLocalHash := v2keys.SignalIncomingSourceID(thread, oldMe, ts-60_000)
	for _, msg := range []legacydb.Message{
		{
			MessageID:      "signal:local:" + desktopLocalHash,
			ConversationID: thread,
			SenderName:     "Old Me",
			SenderNumber:   oldMe,
			Body:           "unrelated desktop import from previous account",
			TimestampMS:    ts - 60_000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "local:" + desktopLocalHash,
		},
		{
			MessageID:      "signal:1700000000000",
			ConversationID: thread,
			SenderName:     "Old Me",
			SenderNumber:   oldMe,
			Body:           "previous account message",
			TimestampMS:    ts,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000000000",
		},
		{
			MessageID:      "signal:" + fallbackSourceID,
			ConversationID: thread,
			SenderName:     "Me",
			SenderNumber:   me,
			Body:           "current account message",
			TimestampMS:    ts,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       fallbackSourceID,
		},
		// Competing numeric (oldMe) + Desktop local:<hash> (me) at another timestamp
		// without any composite fallback must also mark oldMe's numeric row non-self.
		{
			MessageID:      "signal:1700000005000",
			ConversationID: thread,
			SenderName:     "Old Me",
			SenderNumber:   oldMe,
			Body:           "previous account competing with local",
			TimestampMS:    ts + 5000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000005000",
		},
		{
			MessageID:      "signal:local:" + v2keys.SignalIncomingSourceID(thread, "me", ts+5000),
			ConversationID: thread,
			SenderName:     "Me",
			SenderNumber:   me,
			Body:           "current account desktop local",
			TimestampMS:    ts + 5000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "local:" + v2keys.SignalIncomingSourceID(thread, "me", ts+5000),
		},
	} {
		mustNoError(t, legacy.UpsertMessage(&msg))
	}
	mustNoError(t, legacy.Close())

	staged := filepath.Join(root, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath:      legacyPath,
		TempStorePath:   staged,
		TempBlobPath:    filepath.Join(root, "blobs.tmp"),
		TargetPath:      filepath.Join(root, "canonical"),
		TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
		Check:           true,
	})
	mustNoError(t, err)
	store, err := sqlite.Open(staged)
	mustNoError(t, err)
	defer store.Close()

	target := openReadOnlyTestDB(t, staged)

	// Previous account's displaced numeric row must carry a non-self sender identity.
	var displacedSender sql.NullString
	mustNoError(t, target.QueryRow(
		`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
		"1700000000000",
	).Scan(&displacedSender))
	if !displacedSender.Valid || displacedSender.String == "" {
		t.Fatalf("displaced numeric row sender_identity_id = %+v, want non-empty non-self identity", displacedSender)
	}
	identity, err := store.GetIdentity(displacedSender.String)
	mustNoError(t, err)
	if identity.IsSelf || identity.CanonicalValue != oldMe {
		t.Fatalf("displaced sender identity = %+v, want IsSelf=false CanonicalValue=%q", identity, oldMe)
	}

	// Current account's fallback row must keep its composite remote_message_id and nil sender_identity_id.
	var fallbackSender sql.NullString
	mustNoError(t, target.QueryRow(
		`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
		fallbackSourceID,
	).Scan(&fallbackSender))
	if fallbackSender.Valid {
		t.Fatalf("current account fallback sender_identity_id = %+v, want NULL", fallbackSender)
	}
}

// When a legacy Signal store holds a previous account's numeric outgoing row
// competing with the current account's Desktop local:<hash> row at the same
// timestamp (with no composite fallback), migration must still mark the
// previous account's numeric row with a non-self sender_identity_id.
func TestMigratedSignalNumericAndLocalCollisionPreservesDisplacedSender(t *testing.T) {
	const (
		oldMe  = "+15559990000"
		me     = "+15551230000"
		taylor = "+15551234567"
		thread = "signal:" + taylor
		ts     = int64(1700000005000)
	)
	root := t.TempDir()
	legacyPath := filepath.Join(root, "messages.db")
	legacy, err := legacydb.New(legacyPath)
	mustNoError(t, err)
	mustNoError(t, legacy.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread,
		Name:           "Taylor",
		SourcePlatform: "signal",
		LastMessageTS:  ts,
		Participants:   `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	localHash := v2keys.SignalIncomingSourceID(thread, "me", ts)
	for _, msg := range []legacydb.Message{
		{
			MessageID:      "signal:1700000005000",
			ConversationID: thread,
			SenderName:     "Old Me",
			SenderNumber:   oldMe,
			Body:           "previous account numeric",
			TimestampMS:    ts,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000005000",
		},
		{
			MessageID:      "signal:local:" + localHash,
			ConversationID: thread,
			SenderName:     "Me",
			SenderNumber:   me,
			Body:           "current account desktop local",
			TimestampMS:    ts,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "local:" + localHash,
		},
	} {
		mustNoError(t, legacy.UpsertMessage(&msg))
	}
	mustNoError(t, legacy.Close())

	staged := filepath.Join(root, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath:      legacyPath,
		TempStorePath:   staged,
		TempBlobPath:    filepath.Join(root, "blobs.tmp"),
		TargetPath:      filepath.Join(root, "canonical"),
		TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
		Check:           true,
	})
	mustNoError(t, err)
	store, err := sqlite.Open(staged)
	mustNoError(t, err)
	defer store.Close()

	target := openReadOnlyTestDB(t, staged)
	var displacedSender sql.NullString
	mustNoError(t, target.QueryRow(
		`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
		"1700000005000",
	).Scan(&displacedSender))
	if !displacedSender.Valid || displacedSender.String == "" {
		t.Fatalf("displaced numeric row sender_identity_id = %+v, want non-empty non-self identity", displacedSender)
	}
	identity, err := store.GetIdentity(displacedSender.String)
	mustNoError(t, err)
	if identity.IsSelf || identity.CanonicalValue != oldMe {
		t.Fatalf("displaced sender identity = %+v, want IsSelf=false CanonicalValue=%q", identity, oldMe)
	}
	var localSender sql.NullString
	mustNoError(t, target.QueryRow(
		`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
		"local:"+localHash,
	).Scan(&localSender))
	if localSender.Valid {
		t.Fatalf("current account local row sender_identity_id = %+v, want NULL", localSender)
	}
}
