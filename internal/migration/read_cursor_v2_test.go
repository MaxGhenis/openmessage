package migration_test

import (
	"context"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	legacydb "github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/migration"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/v2wire"
)

type migReadReceiptCapture struct {
	mu       sync.Mutex
	requests []bridge.ReadReceiptRequest
}

func (c *migReadReceiptCapture) MarkRead(_ context.Context, req bridge.ReadReceiptRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	return nil
}

type migTestRegistry struct {
	sender bridge.ReadReceiptSender
}

func (r *migTestRegistry) Snapshot(string) (bridge.Snapshot, bool) { return bridge.Snapshot{}, false }
func (r *migTestRegistry) Acquire(context.Context, string, bridge.Capability) (*bridge.DispatchLease, error) {
	return &bridge.DispatchLease{ReadReceipt: r.sender}, nil
}
func (r *migTestRegistry) Capabilities(string) bridge.CapabilitySet {
	return bridge.CapabilitySet{ReadReceipts: true}
}

func TestTransformReadCursorV2MarkReadThreeUnreadAndDelayedReply(t *testing.T) {
	t.Parallel()

	const baseMS int64 = 1_700_000_000_000

	dispatchTargets := func(t *testing.T, v2 *sqlite.Store, convID string, at time.Time) []string {
		t.Helper()
		capture := &migReadReceiptCapture{}
		reg := &migTestRegistry{sender: capture}
		svc, err := messaging.NewMessageService(v2, reg, nil, messaging.SystemClock{}, messaging.CryptoIDSource{})
		if err != nil {
			t.Fatal(err)
		}
		deps := v2wire.NativeDeps{V2: v2, Service: svc, Registry: reg}
		if _, err := v2wire.SubmitMarkReadV2(context.Background(), deps, convID, true, at); err != nil {
			t.Fatalf("SubmitMarkReadV2(%q): %v", convID, err)
		}
		if _, err := svc.DispatchDue(context.Background(), 10); err != nil {
			t.Fatalf("DispatchDue: %v", err)
		}
		var ids []string
		for _, req := range capture.requests {
			for _, m := range req.Messages {
				ids = append(ids, m.RemoteID)
			}
		}
		return ids
	}

	for _, withLaterHistory := range []bool{false, true} {
		name := "three_unread_without_later_history"
		if withLaterHistory {
			name = "three_unread_with_later_history"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			sourcePath := filepath.Join(root, "messages.db")
			store, err := legacydb.New(sourcePath)
			if err != nil {
				t.Fatal(err)
			}

			const convID = "signal:+16505550777"
			if err := store.UpsertConversation(&legacydb.Conversation{
				ConversationID: convID, Name: "Three Unread", SourcePlatform: "signal", UnreadCount: 3,
				Participants: `[{"name":"Three Unread","number":"+16505550777"}]`, LastMessageTS: baseMS + 3*60_000,
			}); err != nil {
				t.Fatal(err)
			}
			for i, msgID := range []string{"signal:1700000060000", "signal:1700000120000", "signal:1700000180000"} {
				if err := store.UpsertMessage(&legacydb.Message{
					MessageID: msgID, ConversationID: convID,
					SenderNumber: "+16505550777", Body: "unread",
					TimestampMS: baseMS + int64(i+1)*60_000, SourcePlatform: "signal",
				}); err != nil {
					t.Fatal(err)
				}
			}
			if withLaterHistory {
				if err := store.UpsertMessage(&legacydb.Message{
					MessageID: "signal:1700000240000", ConversationID: convID,
					SenderNumber: "+16505550777", Body: "later history",
					TimestampMS: baseMS + 4*60_000, SourcePlatform: "signal", FromHistorySync: true,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			staged := filepath.Join(root, "store.sqlite3.tmp")
			_, err = migration.Transform(context.Background(), migration.Options{
				SourcePath:      sourcePath,
				TempStorePath:   staged,
				TempBlobPath:    filepath.Join(root, "blobs.tmp"),
				TargetPath:      filepath.Join(root, "canonical"),
				TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
				Check:           true,
			})
			if err != nil {
				t.Fatal(err)
			}

			v2, err := sqlite.Open(staged)
			if err != nil {
				t.Fatal(err)
			}
			defer v2.Close()

			v2ConvID := v2keys.DeriveID("conversation", "signal-primary", convID)
			v2DeviceID := v2keys.DeriveID("device", "signal-primary", "signal-primary\x1flocal")
			cursor, err := v2.GetReadCursor(v2DeviceID, v2ConvID)
			if err != nil {
				t.Fatal(err)
			}
			if cursor.LastReadMessageID != nil || cursor.LastReadRowID <= 0 {
				t.Fatalf("cursor = %+v, want nil LastReadMessageID and LastReadRowID > 0", cursor)
			}

			got := dispatchTargets(t, v2, v2ConvID, time.UnixMilli(baseMS+5*60_000))
			want := []string{"1700000060000", "1700000120000", "1700000180000"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("acknowledged targets = %v, want %v", got, want)
			}
		})
	}

	t.Run("reply_stamped_after_delayed_unread_rows", func(t *testing.T) {
		root := t.TempDir()
		sourcePath := filepath.Join(root, "messages.db")
		store, err := legacydb.New(sourcePath)
		if err != nil {
			t.Fatal(err)
		}

		const convID = "signal:+16505550888"
		// Reply at 12:00 arrives after already-read incoming P (10:08), and
		// before delayed unread U1 (10:05) and U2 (10:10) (>15m skew gap).
		replyAt := baseMS + 2*60*60_000
		pAt := baseMS + 8*60_000
		u1At := baseMS + 5*60_000
		u2At := baseMS + 10*60_000

		if err := store.UpsertConversation(&legacydb.Conversation{
			ConversationID: convID, Name: "Skewed Reply", SourcePlatform: "signal", UnreadCount: 2,
			Participants: `[{"name":"Skewed Reply","number":"+16505550888"}]`, LastMessageTS: replyAt,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&legacydb.Message{
			MessageID: "signal:1700000480000", ConversationID: convID,
			SenderNumber: "+16505550888", Body: "already read P",
			TimestampMS: pAt, SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&legacydb.Message{
			MessageID: "signal:reply-1200", ConversationID: convID,
			Body: "reply at 12:00", TimestampMS: replyAt, Status: "sent", IsFromMe: true, SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&legacydb.Message{
			MessageID: "signal:1700000300000", ConversationID: convID,
			SenderNumber: "+16505550888", Body: "delayed U1",
			TimestampMS: u1At, SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertMessage(&legacydb.Message{
			MessageID: "signal:1700000600000", ConversationID: convID,
			SenderNumber: "+16505550888", Body: "delayed U2",
			TimestampMS: u2At, SourcePlatform: "signal",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		staged := filepath.Join(root, "store.sqlite3.tmp")
		_, err = migration.Transform(context.Background(), migration.Options{
			SourcePath:      sourcePath,
			TempStorePath:   staged,
			TempBlobPath:    filepath.Join(root, "blobs.tmp"),
			TargetPath:      filepath.Join(root, "canonical"),
			TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
			Check:           true,
		})
		if err != nil {
			t.Fatal(err)
		}

		v2, err := sqlite.Open(staged)
		if err != nil {
			t.Fatal(err)
		}
		defer v2.Close()

		v2ConvID := v2keys.DeriveID("conversation", "signal-primary", convID)
		v2DeviceID := v2keys.DeriveID("device", "signal-primary", "signal-primary\x1flocal")
		replyV2ID := v2keys.DeriveID("message", "signal-primary", convID+"\x1freply-1200")
		cursor, err := v2.GetReadCursor(v2DeviceID, v2ConvID)
		if err != nil {
			t.Fatal(err)
		}
		if cursor.LastReadMessageID == nil || *cursor.LastReadMessageID != replyV2ID {
			t.Fatalf("LastReadMessageID = %v, want %s", cursor.LastReadMessageID, replyV2ID)
		}
		if cursor.LastReadAtMS != u1At {
			t.Fatalf("LastReadAtMS = %d, want %d (oldest following unread)", cursor.LastReadAtMS, u1At)
		}

		got := dispatchTargets(t, v2, v2ConvID, time.UnixMilli(replyAt+60_000))
		want := []string{"1700000300000", "1700000600000"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("acknowledged targets = %v, want %v", got, want)
		}
	})
}
