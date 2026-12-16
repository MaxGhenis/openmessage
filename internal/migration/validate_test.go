package migration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/storage/blob"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestValidateScheduledBlobsUsesPersistedOutboxReferences(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	database, err := sql.Open("sqlite", filepath.Join(root, "references.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close reference database: %v", err)
		}
	})
	if _, err := database.Exec(`
		CREATE TABLE outbox (
			outbox_id TEXT NOT NULL,
			local_message_id TEXT
		);
		CREATE TABLE outbox_attachments (
			outbox_id TEXT NOT NULL,
			ordinal INTEGER NOT NULL,
			blob_hash TEXT NOT NULL,
			size_bytes INTEGER NOT NULL,
			mime TEXT NOT NULL,
			filename TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE message_attachments (
			message_id TEXT NOT NULL,
			ordinal INTEGER NOT NULL,
			state TEXT NOT NULL,
			blob_hash TEXT,
			size_bytes INTEGER,
			mime TEXT NOT NULL,
			filename TEXT NOT NULL DEFAULT ''
		)
	`); err != nil {
		t.Fatal(err)
	}

	blobRoot := filepath.Join(root, "blobs")
	blobs, err := blob.New(blobRoot)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := blobs.Put(ctx, bytes.NewReader([]byte("persisted scheduled media")), "application/octet-stream", 1024)
	if err != nil {
		t.Fatal(err)
	}
	const outboxID = "fixture-outbox"
	const messageID = "fixture-message"
	if _, err := database.Exec(`
		INSERT INTO outbox (outbox_id, local_message_id) VALUES (?, ?)
	`, outboxID, messageID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`
		INSERT INTO outbox_attachments (outbox_id, ordinal, blob_hash, size_bytes, mime, filename)
		VALUES (?, 0, ?, ?, ?, 'scheduled.bin')
	`, outboxID, ref.Hash, ref.Size, ref.MIME); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`
		INSERT INTO message_attachments (message_id, ordinal, state, blob_hash, size_bytes, mime, filename)
		VALUES (?, 0, 'downloaded', ?, ?, ?, 'scheduled.bin')
	`, messageID, ref.Hash, ref.Size, ref.MIME); err != nil {
		t.Fatal(err)
	}
	expected := []scheduledBlob{{OutboxID: outboxID, Ref: ref}}
	if ok, verified := validateScheduledBlobs(ctx, database, blobRoot, expected); !ok || verified != 1 {
		t.Fatalf("valid persisted reference = ok %v, verified %d; want true, 1", ok, verified)
	}

	if _, err := database.Exec(`
		UPDATE outbox_attachments SET size_bytes = size_bytes + 1 WHERE outbox_id = ?
	`, outboxID); err != nil {
		t.Fatal(err)
	}
	if ok, verified := validateScheduledBlobs(ctx, database, blobRoot, expected); ok || verified != 0 {
		t.Fatalf("corrupt persisted reference = ok %v, verified %d; want false, 0", ok, verified)
	}
}

// A scheduled media send's queued message shows the image it will send from
// the moment it is queued, through its own downloaded attachment row, and the
// outgoing-media backfill skips any message that already has a row. So the
// staged store must carry exactly that row: a correct outbox blob next to a
// pending, wrong, missing or misplaced message row fails the blob check.
func TestValidateScheduledBlobsChecksTheQueuedMessageAttachment(t *testing.T) {
	t.Parallel()

	mediaRequestID := v2keys.DeriveID("transport_request", "whatsapp-primary", "scheduled-pending-media")
	mediaMessageID := v2keys.DeriveID(
		"message", "whatsapp-primary", "whatsapp:fixture-group@g.us\x1f"+mediaRequestID,
	)
	textRequestID := v2keys.DeriveID("transport_request", "google-primary", "scheduled-pending-text")
	textMessageID := v2keys.DeriveID(
		"message", "google-primary", "sms-conversation\x1f"+textRequestID,
	)
	otherHash := sha256.Sum256([]byte("other"))
	const insertPendingAttachment = `
		INSERT INTO message_attachments (message_id, ordinal, mime, state, created_at_ms, updated_at_ms)
		VALUES (?, ?, 'image/png', 'pending', 1, 1)
	`
	cases := []struct {
		name     string
		mutation string
		args     []any
		want     bool
	}{
		{name: "intact", want: true},
		{
			name:     "pending without a blob",
			mutation: `UPDATE message_attachments SET state = 'pending', blob_hash = NULL WHERE message_id = ?`,
			args:     []any{mediaMessageID},
		},
		{
			name:     "another blob",
			mutation: `UPDATE message_attachments SET blob_hash = ? WHERE message_id = ?`,
			args:     []any{hex.EncodeToString(otherHash[:]), mediaMessageID},
		},
		{
			name:     "missing",
			mutation: `DELETE FROM message_attachments WHERE message_id = ?`,
			args:     []any{mediaMessageID},
		},
		{
			name:     "second ordinal",
			mutation: insertPendingAttachment,
			args:     []any{mediaMessageID, 1},
		},
		{
			name:     "attachment on the text send",
			mutation: insertPendingAttachment,
			args:     []any{textMessageID, 0},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			root := t.TempDir()
			fixture := buildMigrationFixture(t, root)
			stagedStore := filepath.Join(root, "store.sqlite3.tmp")
			stagedBlobs := filepath.Join(root, "blobs.tmp")
			targetStore := filepath.Join(root, "canonical", "store.sqlite3")
			_, err := Transform(ctx, Options{
				SourcePath:      fixture.sourcePath,
				TempStorePath:   stagedStore,
				TempBlobPath:    stagedBlobs,
				TargetPath:      filepath.Dir(targetStore),
				TargetStorePath: targetStore,
				Check:           true,
			})
			mustNoError(t, err)

			if tc.mutation != "" {
				staged, err := sql.Open("sqlite", stagedStore)
				mustNoError(t, err)
				var affected int64
				result, err := staged.ExecContext(ctx, tc.mutation, tc.args...)
				if err == nil {
					affected, err = result.RowsAffected()
				}
				closeErr := staged.Close()
				mustNoError(t, err)
				mustNoError(t, closeErr)
				if affected != 1 {
					t.Fatalf("mutation changed %d rows, want 1", affected)
				}
				mustNoError(t, checkpointAndSyncSQLite(ctx, stagedStore))
			}

			database := openReadOnlyTestDB(t, stagedStore)
			sum := sha256.Sum256(fixture.scheduledBytes)
			expected := []scheduledBlob{{
				OutboxID: v2keys.DeriveID("outbox", "whatsapp-primary", "scheduled-pending-media"),
				Ref: blob.BlobRef{
					Hash: hex.EncodeToString(sum[:]), Size: int64(len(fixture.scheduledBytes)),
					MIME: "application/octet-stream",
				},
			}}
			ok, verified := validateScheduledBlobs(ctx, database, stagedBlobs, expected)
			if ok != tc.want || verified != 1 {
				t.Fatalf("validateScheduledBlobs = ok %v, verified %d; want %v, 1", ok, verified, tc.want)
			}
		})
	}
}
