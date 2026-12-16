package importer

import (
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
)

func openDesktopReactionMergeStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func importDesktopExportWithServerTS(t *testing.T, store *db.Store, maxServerTS int64, reactionsJSON string) {
	t.Helper()
	exported := signalDesktopExport{
		MaxServerTimestamp: maxServerTS,
		Conversations: []signalDesktopConversationRow{{
			ID: "priv-peer", Type: "private", ProfileFullName: "Peer", E164: desktopReactionPeer, ActiveAt: desktopReactionSentAt,
		}},
		Messages: []signalDesktopMessageRow{{
			ID: "msg-1", ConversationID: "priv-peer", Type: "incoming", Body: "hello",
			SentAt: desktopReactionSentAt, ReceivedAt: desktopReactionSentAt + 100, ServerTimestamp: desktopReactionSentAt + 50,
			Source: desktopReactionPeer, ReactionsJSON: reactionsJSON,
		}},
	}
	supportDir := stubSignalDesktopExport(t, exported)
	res, err := (&SignalDesktop{
		SupportDir: supportDir, MyName: "Me", MyAddress: desktopReactionAccount, SinceMS: -1,
	}).ImportFromDB(store)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("ImportFromDB = %+v, %v", res, err)
	}
}

func TestSignalDesktopImportReactionServerTimestamp(t *testing.T) {
	store := openDesktopReactionMergeStore(t)

	// Initial Desktop import seeds the message with no reactions.
	importDesktopExportWithServerTS(t, store, desktopReactionSentAt+50, "[]")

	msgs, err := store.GetMessagesByConversation(desktopReactionConversation, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("GetMessagesByConversation() = (%d, %v), want 1", len(msgs), err)
	}
	msgID := msgs[0].MessageID

	// A live reaction arrives with serverReceivedTimestamp = 2_000_000_000_000.
	const liveServerTS = int64(2_000_000_000_000)
	const liveReactions = `[{"emoji":"👍","count":1,"actors":["+15551234567"]}]`
	changed, err := store.UpdateMessageReactionsWithServerTS(msgID, liveServerTS, func(string) (string, bool, error) {
		return liveReactions, true, nil
	})
	if err != nil || !changed {
		t.Fatalf("UpdateMessageReactionsWithServerTS() = (%v, %v)", changed, err)
	}

	// 1. Desktop is behind (maxServerTS < liveServerTS): preserve live reaction.
	importDesktopExportWithServerTS(t, store, liveServerTS-1, `[{"emoji":"😂","fromId":"+15551234567"}]`)
	got, _ := store.GetMessageByID(msgID)
	if got.Reactions != liveReactions {
		t.Fatalf("behind Desktop import overwrote live reactions: got %q, want %q", got.Reactions, liveReactions)
	}

	// 2. Desktop is tied (maxServerTS == liveServerTS): preserve live reaction.
	importDesktopExportWithServerTS(t, store, liveServerTS, `[{"emoji":"😂","fromId":"+15551234567"}]`)
	got, _ = store.GetMessageByID(msgID)
	if got.Reactions != liveReactions {
		t.Fatalf("tied Desktop import overwrote live reactions: got %q, want %q", got.Reactions, liveReactions)
	}

	// 3. Desktop caught up strictly past (maxServerTS > liveServerTS) with an
	// empty or missing list: keep the live reaction. The exporter reports
	// unreadable message JSON as missing too, and Desktop reports the same for a
	// message whose reactions it never saw.
	for _, desktop := range []string{"[]", ""} {
		importDesktopExportWithServerTS(t, store, liveServerTS+1, desktop)
		got, _ = store.GetMessageByID(msgID)
		if got.Reactions != liveReactions {
			t.Fatalf("caught-up Desktop import with reactions %q changed live reactions: got %q, want %q", desktop, got.Reactions, liveReactions)
		}
	}

	// 4. Desktop caught up strictly past with a new reaction: replace with Desktop's list.
	importDesktopExportWithServerTS(t, store, liveServerTS+2, `[{"emoji":"❤️","fromId":"+15551234567"}]`)
	got, _ = store.GetMessageByID(msgID)
	want := `[{"emoji":"❤️","count":1,"actors":["+15551234567"]}]`
	if got.Reactions != want {
		t.Fatalf("caught-up non-empty Desktop import: got %q, want %q", got.Reactions, want)
	}
}
