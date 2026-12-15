package importer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func withStubbedSignalDesktopExport(t *testing.T, fn func(supportDir string, setExport func(signalDesktopExport))) {
	t.Helper()
	supportDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(supportDir, "sql"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(supportDir, "sql", "db.sqlite"), []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(supportDir, "config.json"), []byte(`{"key":"deadbeef"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	origRun := runSignalDesktopHelper
	origNode := signalDesktopNodePathFn
	origAddon := signalDesktopAddonPathFn
	origKey := signalDesktopSQLKeyFn
	origWrite := writeSignalDesktopHelperFn
	t.Cleanup(func() {
		runSignalDesktopHelper = origRun
		signalDesktopNodePathFn = origNode
		signalDesktopAddonPathFn = origAddon
		signalDesktopSQLKeyFn = origKey
		writeSignalDesktopHelperFn = origWrite
	})

	var currentRaw []byte
	setExport := func(exp signalDesktopExport) {
		b, err := json.Marshal(exp)
		if err != nil {
			t.Fatalf("marshal export: %v", err)
		}
		currentRaw = b
	}
	signalDesktopNodePathFn = func() (string, error) { return "/usr/bin/node", nil }
	signalDesktopAddonPathFn = func() (string, error) { return "/tmp/addon.node", nil }
	signalDesktopSQLKeyFn = func(string) (string, error) { return "deadbeef", nil }
	writeSignalDesktopHelperFn = func() (string, func(), error) { return "/tmp/helper.cjs", func() {}, nil }
	runSignalDesktopHelper = func(context.Context, string, string, string, ...string) ([]byte, error) {
		return currentRaw, nil
	}

	fn(supportDir, setExport)
}

func TestSignalDesktopCrossAccountOutgoingIsolation(t *testing.T) {
	withStubbedSignalDesktopExport(t, func(supportDir string, setExport func(signalDesktopExport)) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const conv = "signal:+15551234567"
		const ts = int64(1_700_000_005_000)

		// Account A sent a live message stored at signal:<T>.
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:1700000005000",
			ConversationID: conv,
			SenderName:     "Account A",
			SenderNumber:   "+15550001111",
			Body:           "sent by account A",
			TimestampMS:    ts,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1700000005000",
		}); err != nil {
			t.Fatal(err)
		}

		// Account B's Signal Desktop has an outgoing message at the same millisecond (#390).
		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: ts,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-b-1", ConversationID: "c1", Type: "outgoing", Body: "unsent or B text", SentAt: ts,
			}},
		})
		resB, err := (&SignalDesktop{
			SupportDir: supportDir,
			MyName:     "Account B",
			MyAddress:  "+15559992222",
			SinceMS:    -1,
		}).ImportFromDB(store)
		if err != nil {
			t.Fatalf("ImportFromDB(Account B): %v", err)
		}
		if resB.MessagesImported != 1 {
			t.Fatalf("resB.MessagesImported = %d, want 1", resB.MessagesImported)
		}

		canonA, err := store.GetMessageByID("signal:1700000005000")
		if err != nil || canonA == nil {
			t.Fatalf("canonA missing: %v", err)
		}
		if canonA.Body != "sent by account A" || canonA.SenderNumber != "+15550001111" {
			t.Fatalf("Account A canonical row overwritten = %+v", canonA)
		}

		// If Account A's own Desktop archive is also imported at a colliding local timestamp,
		// neither Desktop archive overwrites the other's local row.
		const localCollisionTS = int64(1_700_000_006_000)
		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: localCollisionTS,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-a-2", ConversationID: "c1", Type: "outgoing", Body: "A desktop only", SentAt: localCollisionTS,
			}},
		})
		if _, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+15550001111", SinceMS: -1,
		}).ImportFromDB(store); err != nil {
			t.Fatalf("ImportFromDB(A desktop): %v", err)
		}

		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: localCollisionTS,
			}},
			Messages: []signalDesktopMessageRow{{
				ID: "desktop-b-2", ConversationID: "c1", Type: "outgoing", Body: "B desktop only", SentAt: localCollisionTS,
			}},
		})
		if _, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+15559992222", SinceMS: -1,
		}).ImportFromDB(store); err != nil {
			t.Fatalf("ImportFromDB(B desktop): %v", err)
		}

		msgs, err := store.GetMessagesByConversation(conv, 10)
		if err != nil {
			t.Fatal(err)
		}
		bodies := map[string]string{}
		for _, m := range msgs {
			bodies[m.Body] = m.SenderNumber
		}
		if bodies["A desktop only"] != "+15550001111" || bodies["B desktop only"] != "+15559992222" {
			t.Fatalf("colliding Desktop local rows not isolated: %+v", bodies)
		}
	})
}

func TestSignalDesktopAdoptsEmptySenderV2ProjectionAndAccountlessImport(t *testing.T) {
	withStubbedSignalDesktopExport(t, func(supportDir string, setExport func(signalDesktopExport)) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const conv = "signal:+15551234567"
		// 1. v2 projector stored signal:1000 with empty SenderNumber (P1 #1).
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:1000",
			ConversationID: conv,
			Body:           "v2 projected send",
			TimestampMS:    1000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "1000",
		}); err != nil {
			t.Fatal(err)
		}
		// 2. Live bridge stored signal:2000 with +14155550123.
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:2000",
			ConversationID: conv,
			SenderName:     "Me",
			SenderNumber:   "+14155550123",
			Body:           "live send",
			TimestampMS:    2000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "2000",
		}); err != nil {
			t.Fatal(err)
		}

		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: 2000,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "m-1000", ConversationID: "c1", Type: "outgoing", Body: "v2 projected send", SentAt: 1000,
					ReactionsJSON: `[{"emoji":"❤️","fromId":"+15551234567"}]`,
				},
			},
		})
		res1, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+14155550123", SinceMS: -1,
		}).ImportFromDB(store)
		if err != nil {
			t.Fatal(err)
		}
		if res1.MessagesImported != 0 || res1.MessagesUpdated != 1 {
			t.Fatalf("res1 = %+v, want imported=0 updated=1", res1)
		}
		m1, err := store.GetMessageByID("signal:1000")
		if err != nil || m1 == nil || m1.SenderNumber != "+14155550123" || m1.Reactions == "" {
			t.Fatalf("signal:1000 after Desktop adoption = %+v, err=%v", m1, err)
		}

		// CLI import without --account (MyAddress == "") against live row with sender.
		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: 2000,
			}},
			Messages: []signalDesktopMessageRow{
				{
					ID: "m-2000", ConversationID: "c1", Type: "outgoing", Body: "live send", SentAt: 2000,
					ReactionsJSON: `[{"emoji":"👍","fromId":"+15551234567"}]`,
				},
			},
		})
		res2, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "", SinceMS: -1,
		}).ImportFromDB(store)
		if err != nil {
			t.Fatal(err)
		}
		if res2.MessagesImported != 0 || res2.MessagesUpdated != 1 {
			t.Fatalf("res2 = %+v, want imported=0 updated=1", res2)
		}
		m2, err := store.GetMessageByID("signal:2000")
		if err != nil || m2 == nil || m2.SenderNumber != "+14155550123" || m2.Reactions == "" {
			t.Fatalf("signal:2000 after accountless Desktop adoption = %+v, err=%v", m2, err)
		}

		all, err := store.GetMessagesByConversation(conv, 10)
		if err != nil || len(all) != 2 {
			t.Fatalf("conversation messages = %+v (len=%d), want 2 adopted rows", all, len(all))
		}
	})
}

func TestSignalDesktopRescanAcrossCountryCodeRelinkACIReactionsAndEdits(t *testing.T) {
	withStubbedSignalDesktopExport(t, func(supportDir string, setExport func(signalDesktopExport)) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		const conv = "signal:+15551234567"
		// 1. Initial CLI import with missing country code (--account 4155550123) (P1 #3).
		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: 3000},
				{ID: "self", Type: "private", E164: "+14155550123", ServiceID: "7a81fd95-20f1-4437-86e2-d5c93ba18851", ActiveAt: 3000},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "m-local", ConversationID: "c1", Type: "outgoing", Body: "initial body", SentAt: 1000,
					ReactionsJSON: `[{"emoji":"👍","fromId":"+15551234567"}]`,
				},
			},
		})
		res1, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "4155550123", SinceMS: -1,
		}).ImportFromDB(store)
		if err != nil || res1.MessagesImported != 1 {
			t.Fatalf("initial import = %+v, err=%v; want imported=1", res1, err)
		}

		// 2. Daemon full rescan under +14155550123 with an updated reaction (👍 -> ❤️) and Desktop edit.
		// Must NOT duplicate sent history, must NOT freeze the row, and must replace obsolete 👍 reaction.
		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: 3000},
				{ID: "self", Type: "private", E164: "+14155550123", ServiceID: "7a81fd95-20f1-4437-86e2-d5c93ba18851", ActiveAt: 3000},
			},
			Messages: []signalDesktopMessageRow{
				{
					ID: "m-local", ConversationID: "c1", Type: "outgoing", Body: "edited on desktop", SentAt: 1000,
					ReactionsJSON: `[{"emoji":"❤️","fromId":"+15551234567"}]`,
				},
			},
		})
		res2, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+14155550123", SinceMS: -1,
		}).ImportFromDB(store)
		if err != nil || res2.MessagesImported != 0 || res2.MessagesUpdated != 1 {
			t.Fatalf("daemon rescan = %+v, err=%v; want imported=0 updated=1", res2, err)
		}

		// 3. Full rescan of the same Desktop archive after relinking signal-cli to +15558889999.
		res3, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+15558889999", SinceMS: -1,
		}).ImportFromDB(store)
		if err != nil || res3.MessagesImported != 0 || res3.MessagesUpdated != 1 {
			t.Fatalf("relinked rescan = %+v, err=%v; want imported=0 updated=1", res3, err)
		}

		msgs, err := store.GetMessagesByConversation(conv, 10)
		if err != nil || len(msgs) != 1 {
			t.Fatalf("messages after rescans = %+v (len=%d), want 1", msgs, len(msgs))
		}
		if msgs[0].SenderNumber != "+15558889999" || msgs[0].Body != "edited on desktop" {
			t.Fatalf("rescanned row = %+v, want relabeled sender and updated body", msgs[0])
		}
		if msgs[0].Reactions != `[{"emoji":"❤️","count":1,"actors":["+15551234567"]}]` {
			t.Fatalf("reactions = %q, want replaced ❤️ without obsolete 👍", msgs[0].Reactions)
		}

		// 4. Canonical row stored with ACI + missed Desktop edit adopts and takes Desktop's body.
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:2000",
			ConversationID: conv,
			SenderNumber:   "7a81fd95-20f1-4437-86e2-d5c93ba18851",
			Body:           "before offline edit",
			TimestampMS:    2000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "2000",
		}); err != nil {
			t.Fatal(err)
		}
		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{
				{ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: 3000},
				{ID: "self", Type: "private", E164: "+14155550123", ServiceID: "7a81fd95-20f1-4437-86e2-d5c93ba18851", ActiveAt: 3000},
			},
			Messages: []signalDesktopMessageRow{
				{ID: "m-aci", ConversationID: "c1", Type: "outgoing", Body: "after offline edit", SentAt: 2000},
			},
		})
		res4, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+14155550123", SinceMS: -1,
		}).ImportFromDB(store)
		if err != nil || res4.MessagesImported != 0 || res4.MessagesUpdated != 1 {
			t.Fatalf("ACI adoption = %+v, err=%v; want imported=0 updated=1", res4, err)
		}
		canon2000, err := store.GetMessageByID("signal:2000")
		if err != nil || canon2000 == nil || canon2000.Body != "after offline edit" {
			t.Fatalf("signal:2000 = %+v, want adopted offline edit", canon2000)
		}

		// 5. Live sync landing between two Desktop imports converges to signal:<T> on next rescan.
		setExport(signalDesktopExport{
			Conversations: []signalDesktopConversationRow{{
				ID: "c1", Type: "private", E164: "+15551234567", ActiveAt: 3000,
			}},
			Messages: []signalDesktopMessageRow{
				{ID: "m-race", ConversationID: "c1", Type: "outgoing", Body: "desktop first", SentAt: 3000},
			},
		})
		if _, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+14155550123", SinceMS: -1,
		}).ImportFromDB(store); err != nil {
			t.Fatal(err)
		}
		// Simulate UpsertMessage (e.g. live sync transcript) writing signal:3000 beside signal:local:<H>.
		if err := store.UpsertMessage(&db.Message{
			MessageID:      "signal:3000",
			ConversationID: conv,
			SenderNumber:   "+14155550123",
			Body:           "desktop first",
			TimestampMS:    3000,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "3000",
		}); err != nil {
			t.Fatal(err)
		}
		res5, err := (&SignalDesktop{
			SupportDir: supportDir, MyAddress: "+14155550123", SinceMS: -1,
		}).ImportFromDB(store)
		if err != nil || res5.MessagesImported != 0 || res5.MessagesUpdated != 1 {
			t.Fatalf("post-sync rescan = %+v, err=%v; want imported=0 updated=1", res5, err)
		}
		localAlias3000 := "signal:" + v2keys.SignalLocalAlias(conv, 3000)
		if leftover, err := store.GetMessageByID(localAlias3000); err != nil || leftover != nil {
			t.Fatalf("expected signal:local duplicate folded on second rescan, got %+v (err=%v)", leftover, err)
		}
		if canon3000, err := store.GetMessageByID("signal:3000"); err != nil || canon3000 == nil {
			t.Fatalf("signal:3000 missing after convergence: %v", err)
		}
	})
}
