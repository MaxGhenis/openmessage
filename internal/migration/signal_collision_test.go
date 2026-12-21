package migration

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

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
			SourceID:       "", // empty SourceID: deriveRemoteMessageID must still detect local:<hash>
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

	// Current account's fallback row must keep its composite remote_message_id
	// and preserve its explicit self sender identity so reverse-alias replays
	// cannot overwrite it.
	var fallbackSender sql.NullString
	mustNoError(t, target.QueryRow(
		`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
		fallbackSourceID,
	).Scan(&fallbackSender))
	if !fallbackSender.Valid || fallbackSender.String == "" {
		t.Fatalf("current account fallback sender_identity_id = %+v, want explicit self identity", fallbackSender)
	}
	fallbackIdentity, err := store.GetIdentity(fallbackSender.String)
	mustNoError(t, err)
	if !fallbackIdentity.IsSelf || fallbackIdentity.CanonicalValue != me {
		t.Fatalf("current account fallback identity = %+v, want IsSelf=true CanonicalValue=%q", fallbackIdentity, me)
	}
	// Empty-SourceID Desktop local row competing with oldMe's numeric row at ts+5000
	// must also preserve its explicit self sender identity.
	var emptySourceLocalSender sql.NullString
	mustNoError(t, target.QueryRow(
		`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
		"local:"+v2keys.SignalIncomingSourceID(thread, "me", ts+5000),
	).Scan(&emptySourceLocalSender))
	if !emptySourceLocalSender.Valid || emptySourceLocalSender.String == "" {
		t.Fatalf("empty-SourceID local row sender_identity_id = %+v, want explicit self identity", emptySourceLocalSender)
	}
}

// When a legacy Signal store holds competing numeric and Desktop local:<hash>
// rows from two different accounts at the same timestamp (with no composite
// fallback), migration must preserve both explicit sender identities and infer
// the active self account from outgoing recency independent of ID format.
func TestMigratedSignalNumericAndLocalCollisionPreservesDisplacedSender(t *testing.T) {
	const (
		oldMe  = "+15559990000"
		me     = "+15551230000"
		taylor = "+15551234567"
		thread = "signal:" + taylor
		ts     = int64(1700000005000)
	)
	for _, tc := range []struct {
		name         string
		numericOwner string
		localOwner   string
		newerOwner   string
		wantSelf     string
		wantDisplace string
	}{
		{"old numeric + newer desktop local", oldMe, me, me, me, oldMe},
		{"old desktop local + newer live numeric", me, oldMe, me, me, oldMe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			legacyPath := filepath.Join(root, "messages.db")
			legacy, err := legacydb.New(legacyPath)
			mustNoError(t, err)
			mustNoError(t, legacy.UpsertConversation(&legacydb.Conversation{
				ConversationID: thread,
				Name:           "Taylor",
				SourcePlatform: "signal",
				LastMessageTS:  ts + 10_000,
				Participants:   `[{"name":"Taylor","number":"` + taylor + `"}]`,
			}))
			localHash := v2keys.SignalIncomingSourceID(thread, "me", ts)
			// Give numeric row drifted confirmation TimestampMS when oldMe owns it
			// to verify recency uses authoritative send timestamp rather than drift.
			numericTS := ts
			if tc.numericOwner == oldMe {
				numericTS = ts + 999_999
			}
			for _, msg := range []legacydb.Message{
				{
					MessageID:      "signal:1700000005000",
					ConversationID: thread,
					SenderName:     "Numeric",
					SenderNumber:   tc.numericOwner,
					Body:           "numeric outgoing",
					TimestampMS:    numericTS,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       "1700000005000",
				},
				{
					MessageID:      "signal:local:" + localHash,
					ConversationID: thread,
					SenderName:     "Local",
					SenderNumber:   tc.localOwner,
					Body:           "desktop local outgoing",
					TimestampMS:    ts,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       "local:" + localHash,
				},
				{
					MessageID:      "signal:1700000015000",
					ConversationID: thread,
					SenderName:     "Current",
					SenderNumber:   tc.newerOwner,
					Body:           "newer active account message",
					TimestampMS:    ts + 10_000,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       "1700000015000",
				},
				// Same-account cross-chat fallback from oldMe must NOT establish
				// global ownership for oldMe over newer active account messages.
				{
					MessageID:      "signal:1700000001000:" + v2keys.SignalIncomingSourceID(thread, oldMe, ts-4000),
					ConversationID: thread,
					SenderName:     "Old Me",
					SenderNumber:   oldMe,
					Body:           "oldMe same-account cross-chat fallback",
					TimestampMS:    ts - 4000,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       "1700000001000:" + v2keys.SignalIncomingSourceID(thread, oldMe, ts-4000),
				},
				// Delayed received-only row from oldMe must NOT outrank me's genuine send.
				{
					MessageID:      "signal:received:sent:" + v2keys.SignalIncomingSourceID(thread, oldMe, ts+500_000),
					ConversationID: thread,
					SenderName:     "Old Me",
					SenderNumber:   oldMe,
					Body:           "oldMe delayed received-only row",
					TimestampMS:    ts + 500_000,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
					SourceID:       "received:sent:" + v2keys.SignalIncomingSourceID(thread, oldMe, ts+500_000),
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
			checkRow := func(remoteID, wantOwner string, wantSelf bool) {
				t.Helper()
				var senderID sql.NullString
				mustNoError(t, target.QueryRow(
					`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
					remoteID,
				).Scan(&senderID))
				if !senderID.Valid || senderID.String == "" {
					t.Fatalf("remote %q sender_identity_id = %+v, want explicit identity", remoteID, senderID)
				}
				identity, err := store.GetIdentity(senderID.String)
				mustNoError(t, err)
				if identity.IsSelf != wantSelf || identity.CanonicalValue != wantOwner {
					t.Fatalf("remote %q identity = %+v, want IsSelf=%v CanonicalValue=%q", remoteID, identity, wantSelf, wantOwner)
				}
			}
			checkRow("1700000005000", tc.numericOwner, tc.numericOwner == tc.wantSelf)
			checkRow("local:"+localHash, tc.localOwner, tc.localOwner == tc.wantSelf)

			// Active account's unrelated newer message preserves its explicit
			// self identity so future cross-account collisions cannot overwrite
			// it while remaining editable (IsSelf=true).
			checkRow("1700000015000", tc.newerOwner, true)
		})
	}
}

// Same-account cross-chat collision where the numeric row stores E.164 and the
// composite fallback stores the account's ACI (while hashing the E.164) must
// NOT be mistaken for two competing accounts or displace the E.164 identity.
func TestMigratedSignalSameAccountACIAliasFallbackDoesNotDisplacePhone(t *testing.T) {
	const (
		me     = "+15551230000"
		meACI  = "99999999-8888-7777-6666-555555555555"
		taylor = "+15551234567"
		other  = "+15558887777"
		thread = "signal:" + taylor
		chat2  = "signal:" + other
		ts     = int64(1700000020000)
	)
	root := t.TempDir()
	legacyPath := filepath.Join(root, "messages.db")
	legacy, err := legacydb.New(legacyPath)
	mustNoError(t, err)
	for _, c := range []*legacydb.Conversation{
		{ConversationID: thread, Name: "Taylor", SourcePlatform: "signal", LastMessageTS: ts, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`},
		{ConversationID: chat2, Name: "Other", SourcePlatform: "signal", LastMessageTS: ts, Participants: `[{"name":"Other","number":"` + other + `"}]`},
	} {
		mustNoError(t, legacy.UpsertConversation(c))
	}
	fbHash := v2keys.SignalIncomingSourceID(chat2, me, ts)
	fbSource := "1700000020000:" + fbHash
	for _, msg := range []legacydb.Message{
		{
			MessageID: "signal:1700000020000", ConversationID: thread,
			SenderName: "Me", SenderNumber: me, Body: "sent in chat 1",
			TimestampMS: ts, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000020000",
		},
		{
			MessageID: "signal:" + fbSource, ConversationID: chat2,
			SenderName: "Me", SenderNumber: meACI, Body: "sent in chat 2",
			TimestampMS: ts, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fbSource,
		},
	} {
		mustNoError(t, legacy.UpsertMessage(&msg))
	}
	mustNoError(t, legacy.RecordSignalAccountAlias(me, meACI))
	mustNoError(t, legacy.Close())

	staged := filepath.Join(root, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath, TempStorePath: staged,
		TempBlobPath: filepath.Join(root, "blobs.tmp"),
		TargetPath:   filepath.Join(root, "canonical"), TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	store, err := sqlite.Open(staged)
	mustNoError(t, err)
	defer store.Close()
	target := openReadOnlyTestDB(t, staged)
	for _, remoteID := range []string{"1700000020000", fbSource} {
		var senderID sql.NullString
		mustNoError(t, target.QueryRow(
			`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
			remoteID,
		).Scan(&senderID))
		if !senderID.Valid || senderID.String == "" {
			t.Fatalf("same-account alias row %q got sender_identity_id=%+v, want explicit self identity", remoteID, senderID)
		}
		ident, err := store.GetIdentity(senderID.String)
		mustNoError(t, err)
		if !ident.IsSelf {
			t.Fatalf("same-account alias row %q identity = %+v, want IsSelf=true", remoteID, ident)
		}
	}
}

// An ACI-hashed composite fallback whose SenderNumber was later normalized to
// E.164 must migrate under the canonical E.164-hashed composite remote_message_id
// (with any reply pointing to it updated in lockstep) so v2 replay and inbound
// reactions match it without creating a duplicate row.
func TestMigratedSignalNormalizedACIFallbackCanonicalizesRemoteID(t *testing.T) {
	const (
		oldMe  = "+15559990000"
		me     = "+15551230000"
		meACI  = "99999999-8888-7777-6666-555555555555"
		taylor = "+15551234567"
		thread = "signal:" + taylor
		ts     = int64(1700000030000)
	)
	root := t.TempDir()
	legacyPath := filepath.Join(root, "messages.db")
	legacy, err := legacydb.New(legacyPath)
	mustNoError(t, err)
	mustNoError(t, legacy.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: ts + 1000, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	aciSource := "1700000030000:" + v2keys.SignalIncomingSourceID(thread, meACI, ts)
	aciLegacyID := "signal:" + aciSource
	wantPhoneSource := "1700000030000:" + v2keys.SignalIncomingSourceID(thread, me, ts)
	for _, msg := range []legacydb.Message{
		{
			MessageID: "signal:1700000025000", ConversationID: thread,
			SenderName: "Me", SenderNumber: meACI, Body: "earlier aci send establishing alias provenance",
			TimestampMS: ts - 5000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000025000",
		},
		{
			MessageID: "signal:1700000030000", ConversationID: thread,
			SenderName: "Old Me", SenderNumber: oldMe, Body: "old numeric",
			TimestampMS: ts, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000030000",
		},
		{
			MessageID: aciLegacyID, ConversationID: thread,
			SenderName: "Me", SenderNumber: me, Body: "normalized aci fallback",
			TimestampMS: ts, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: aciSource,
		},
		{
			MessageID: "signal:" + v2keys.SignalIncomingSourceID(thread, taylor, ts+1000), ConversationID: thread,
			SenderName: "Taylor", SenderNumber: taylor, Body: "reply to normalized fallback",
			TimestampMS: ts + 1000, Status: "received", IsFromMe: false, ReplyToID: aciLegacyID,
			SourcePlatform: "signal", SourceID: v2keys.SignalIncomingSourceID(thread, taylor, ts+1000),
		},
	} {
		mustNoError(t, legacy.UpsertMessage(&msg))
	}
	mustNoError(t, legacy.RecordSignalAccountAlias(me, meACI))
	mustNoError(t, legacy.Close())

	staged := filepath.Join(root, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath, TempStorePath: staged,
		TempBlobPath: filepath.Join(root, "blobs.tmp"),
		TargetPath:   filepath.Join(root, "canonical"), TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target := openReadOnlyTestDB(t, staged)

	var body string
	mustNoError(t, target.QueryRow(
		`SELECT body FROM messages WHERE remote_message_id = ?`,
		wantPhoneSource,
	).Scan(&body))
	if body != "normalized aci fallback" {
		t.Fatalf("canonicalized phone fallback body = %q, want %q", body, "normalized aci fallback")
	}
	var replyTo sql.NullString
	mustNoError(t, target.QueryRow(
		`SELECT reply_to_remote_id FROM messages WHERE body = ?`,
		"reply to normalized fallback",
	).Scan(&replyTo))
	if !replyTo.Valid || replyTo.String != wantPhoneSource {
		t.Fatalf("reply_to_remote_id = %+v, want %q", replyTo, wantPhoneSource)
	}

	// Reverse same-account cross-chat collision: numeric row carries meACI while
	// composite fallback in chat2 was hashed under meACI and later normalized to
	// me (E.164). Alias discovery must inspect the original ACI hash so meACI is
	// NOT displaced when canonicalizing the fallback's output remote_message_id.
	const other = "+15558887777"
	const chat2 = "signal:" + other
	const ts2 = int64(1700000040000)
	root2 := t.TempDir()
	legacyPath2 := filepath.Join(root2, "messages.db")
	legacy2, err := legacydb.New(legacyPath2)
	mustNoError(t, err)
	for _, c := range []*legacydb.Conversation{
		{ConversationID: thread, Name: "Taylor", SourcePlatform: "signal", LastMessageTS: ts2, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`},
		{ConversationID: chat2, Name: "Other", SourcePlatform: "signal", LastMessageTS: ts2, Participants: `[{"name":"Other","number":"` + other + `"}]`},
	} {
		mustNoError(t, legacy2.UpsertConversation(c))
	}
	aciFB2 := "1700000040000:" + v2keys.SignalIncomingSourceID(chat2, meACI, ts2)
	wantPhoneFB2 := "1700000040000:" + v2keys.SignalIncomingSourceID(chat2, me, ts2)
	for _, msg := range []legacydb.Message{
		{
			MessageID: "signal:1700000040000", ConversationID: thread,
			SenderName: "Me", SenderNumber: meACI, Body: "same account ACI numeric",
			TimestampMS: ts2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000040000",
		},
		{
			MessageID: "signal:" + aciFB2, ConversationID: chat2,
			SenderName: "Me", SenderNumber: me, Body: "same account normalized fallback",
			TimestampMS: ts2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: aciFB2,
		},
	} {
		mustNoError(t, legacy2.UpsertMessage(&msg))
	}
	mustNoError(t, legacy2.RecordSignalAccountAlias(me, meACI))
	mustNoError(t, legacy2.Close())

	staged2 := filepath.Join(root2, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath2, TempStorePath: staged2,
		TempBlobPath: filepath.Join(root2, "blobs.tmp"),
		TargetPath:   filepath.Join(root2, "canonical"), TargetStorePath: filepath.Join(root2, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	store2, err := sqlite.Open(staged2)
	mustNoError(t, err)
	defer store2.Close()
	target2 := openReadOnlyTestDB(t, staged2)
	for _, remoteID := range []string{"1700000040000", wantPhoneFB2} {
		var senderID sql.NullString
		mustNoError(t, target2.QueryRow(
			`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`,
			remoteID,
		).Scan(&senderID))
		if !senderID.Valid || senderID.String == "" {
			t.Fatalf("same-account reverse alias row %q got sender_identity_id=%+v, want explicit self identity", remoteID, senderID)
		}
		ident, err := store2.GetIdentity(senderID.String)
		mustNoError(t, err)
		if !ident.IsSelf {
			t.Fatalf("same-account reverse alias row %q identity = %+v, want IsSelf=true", remoteID, ident)
		}
	}

	// Contradictory cross-group fallback ownership (A owns numeric & B owns
	// fallback at T1; B owns numeric & A owns fallback at T2 > T1) must
	// reconcile globally rather than marking both accounts displaced.
	const (
		acctA   = "+15551110000"
		acctB   = "+15552220000"
		contra1 = int64(1700000050000)
		contra2 = int64(1700000060000)
	)
	root3 := t.TempDir()
	legacyPath3 := filepath.Join(root3, "messages.db")
	legacy3, err := legacydb.New(legacyPath3)
	mustNoError(t, err)
	mustNoError(t, legacy3.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: contra2 + 10_000, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	fbB1 := "1700000050000:" + v2keys.SignalIncomingSourceID(thread, acctB, contra1)
	fbA2 := "1700000060000:" + v2keys.SignalIncomingSourceID(thread, acctA, contra2)
	for _, msg := range []legacydb.Message{
		{MessageID: "signal:1700000050000", ConversationID: thread, SenderName: "A", SenderNumber: acctA, Body: "A num T1", TimestampMS: contra1, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000050000"},
		{MessageID: "signal:" + fbB1, ConversationID: thread, SenderName: "B", SenderNumber: acctB, Body: "B fb T1", TimestampMS: contra1, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fbB1},
		{MessageID: "signal:1700000060000", ConversationID: thread, SenderName: "B", SenderNumber: acctB, Body: "B num T2", TimestampMS: contra2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000060000"},
		{MessageID: "signal:" + fbA2, ConversationID: thread, SenderName: "A", SenderNumber: acctA, Body: "A fb T2", TimestampMS: contra2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fbA2},
		{MessageID: "signal:1700000070000", ConversationID: thread, SenderName: "A", SenderNumber: acctA, Body: "A newer active", TimestampMS: contra2 + 10_000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000070000"},
	} {
		mustNoError(t, legacy3.UpsertMessage(&msg))
	}
	mustNoError(t, legacy3.Close())

	staged3 := filepath.Join(root3, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath3, TempStorePath: staged3,
		TempBlobPath: filepath.Join(root3, "blobs.tmp"),
		TargetPath:   filepath.Join(root3, "canonical"), TargetStorePath: filepath.Join(root3, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	store3, err := sqlite.Open(staged3)
	mustNoError(t, err)
	defer store3.Close()
	target3 := openReadOnlyTestDB(t, staged3)

	var aSenderID, bSenderID sql.NullString
	mustNoError(t, target3.QueryRow(`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`, fbA2).Scan(&aSenderID))
	mustNoError(t, target3.QueryRow(`SELECT sender_identity_id FROM messages WHERE remote_message_id = ?`, fbB1).Scan(&bSenderID))
	if !aSenderID.Valid || !bSenderID.Valid {
		t.Fatalf("expected explicit identities on colliding rows: A=%+v B=%+v", aSenderID, bSenderID)
	}
	idA, err := store3.GetIdentity(aSenderID.String)
	mustNoError(t, err)
	idB, err := store3.GetIdentity(bSenderID.String)
	mustNoError(t, err)
	if !idA.IsSelf {
		t.Fatalf("active winner A identity = %+v, want IsSelf=true", idA)
	}
	if idB.IsSelf {
		t.Fatalf("displaced B identity = %+v, want IsSelf=false", idB)
	}

	// Reciprocal phone<->ACI alias evidence in one migration (one fallback hashed
	// under ACI with E.164 sender, another hashed under E.164 with ACI sender)
	// must collapse into a single equivalence class without displacing either.
	const (
		recipT1 = int64(1700000080000)
		recipT2 = int64(1700000085000)
	)
	root4 := t.TempDir()
	legacyPath4 := filepath.Join(root4, "messages.db")
	legacy4, err := legacydb.New(legacyPath4)
	mustNoError(t, err)
	for _, c := range []*legacydb.Conversation{
		{ConversationID: thread, Name: "Taylor", SourcePlatform: "signal", LastMessageTS: recipT2, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`},
		{ConversationID: chat2, Name: "Other", SourcePlatform: "signal", LastMessageTS: recipT2, Participants: `[{"name":"Other","number":"` + other + `"}]`},
	} {
		mustNoError(t, legacy4.UpsertConversation(c))
	}
	fbACIHashPhoneSender := "1700000080000:" + v2keys.SignalIncomingSourceID(chat2, meACI, recipT1)
	fbPhoneHashACISender := "1700000085000:" + v2keys.SignalIncomingSourceID(chat2, me, recipT2)
	for _, msg := range []legacydb.Message{
		{MessageID: "signal:1700000080000", ConversationID: thread, SenderName: "Me", SenderNumber: meACI, Body: "T1 ACI num", TimestampMS: recipT1, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000080000"},
		{MessageID: "signal:" + fbACIHashPhoneSender, ConversationID: chat2, SenderName: "Me", SenderNumber: me, Body: "T1 phone sender ACI hash", TimestampMS: recipT1, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fbACIHashPhoneSender},
		{MessageID: "signal:1700000085000", ConversationID: thread, SenderName: "Me", SenderNumber: me, Body: "T2 phone num", TimestampMS: recipT2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000085000"},
		{MessageID: "signal:" + fbPhoneHashACISender, ConversationID: chat2, SenderName: "Me", SenderNumber: meACI, Body: "T2 ACI sender phone hash", TimestampMS: recipT2, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: fbPhoneHashACISender},
	} {
		mustNoError(t, legacy4.UpsertMessage(&msg))
	}
	mustNoError(t, legacy4.RecordSignalAccountAlias(me, meACI))
	mustNoError(t, legacy4.Close())

	staged4 := filepath.Join(root4, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath4, TempStorePath: staged4,
		TempBlobPath: filepath.Join(root4, "blobs.tmp"),
		TargetPath:   filepath.Join(root4, "canonical"), TargetStorePath: filepath.Join(root4, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target4 := openReadOnlyTestDB(t, staged4)
	var nonSelfCount int
	mustNoError(t, target4.QueryRow(`SELECT COUNT(*) FROM identities WHERE is_self = 0 AND canonical_value IN (?, ?)`, me, meACI).Scan(&nonSelfCount))
	if nonSelfCount != 0 {
		t.Fatalf("reciprocal alias migration marked %d self aliases as non-self, want 0", nonSelfCount)
	}

	// Two distinct ACI-hashed composite fallbacks with the same normalized E.164
	// sender and timestamp must retain disjoint remote IDs instead of collapsing
	// and failing migration validation.
	const ambigTS = int64(1700000090000)
	root5 := t.TempDir()
	legacyPath5 := filepath.Join(root5, "messages.db")
	legacy5, err := legacydb.New(legacyPath5)
	mustNoError(t, err)
	mustNoError(t, legacy5.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: ambigTS, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	aci1 := "1700000090000:" + v2keys.SignalIncomingSourceID(thread, "11111111-1111-1111-1111-111111111111", ambigTS)
	aci2 := "1700000090000:" + v2keys.SignalIncomingSourceID(thread, "22222222-2222-2222-2222-222222222222", ambigTS)
	for _, msg := range []legacydb.Message{
		{MessageID: "signal:" + aci1, ConversationID: thread, SenderName: "Me", SenderNumber: me, Body: "first aci fallback", TimestampMS: ambigTS, Status: "sent", IsFromMe: true, Reactions: `[{"emoji":"👍","actors":["` + taylor + `"]}]`, SourcePlatform: "signal", SourceID: aci1},
		{MessageID: "signal:" + aci2, ConversationID: thread, SenderName: "Me", SenderNumber: me, Body: "second aci fallback", TimestampMS: ambigTS, Status: "sent", IsFromMe: true, Reactions: `[{"emoji":"❤️","actors":["` + taylor + `"]}]`, SourcePlatform: "signal", SourceID: aci2},
		{MessageID: "signal:1700000091000", ConversationID: thread, SenderName: "Me", SenderNumber: me, Body: "reply to first", TimestampMS: ambigTS + 1000, Status: "sent", IsFromMe: true, ReplyToID: "signal:" + aci1, SourcePlatform: "signal", SourceID: "1700000091000"},
		{MessageID: "signal:1700000092000", ConversationID: thread, SenderName: "Me", SenderNumber: me, Body: "reply to second", TimestampMS: ambigTS + 2000, Status: "sent", IsFromMe: true, ReplyToID: "signal:" + aci2, SourcePlatform: "signal", SourceID: "1700000092000"},
	} {
		mustNoError(t, legacy5.UpsertMessage(&msg))
	}
	for _, sched := range []*legacydb.ScheduledMessage{
		{ID: "sched-aci1", ConversationID: thread, Body: "scheduled reply 1", ReplyToID: "signal:" + aci1, SendAt: ambigTS + 60_000, Status: "pending", CreatedAt: ambigTS + 3000},
		{ID: "sched-aci2", ConversationID: thread, Body: "scheduled reply 2", ReplyToID: "signal:" + aci2, SendAt: ambigTS + 61_000, Status: "pending", CreatedAt: ambigTS + 4000},
	} {
		mustNoError(t, legacy5.CreateScheduledMessage(sched))
	}
	mustNoError(t, legacy5.Close())
	// Reopen legacy store to run startup dedupeSignalMessages before migration.
	legacy5Reopen, err := legacydb.New(legacyPath5)
	mustNoError(t, err)
	mustNoError(t, legacy5Reopen.Close())

	staged5 := filepath.Join(root5, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath5, TempStorePath: staged5,
		TempBlobPath: filepath.Join(root5, "blobs.tmp"),
		TargetPath:   filepath.Join(root5, "canonical"), TargetStorePath: filepath.Join(root5, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target5 := openReadOnlyTestDB(t, staged5)
	var msgCount5 int
	mustNoError(t, target5.QueryRow(`SELECT COUNT(*) FROM messages WHERE remote_message_id IN (?, ?)`, aci1, aci2).Scan(&msgCount5))
	if msgCount5 != 2 {
		t.Fatalf("ambiguous normalized ACI fallbacks migrated count = %d, want 2 disjoint rows", msgCount5)
	}
	var reactCount5 int
	mustNoError(t, target5.QueryRow(`SELECT COUNT(*) FROM reactions r JOIN messages m ON m.message_id = r.message_id WHERE m.remote_message_id IN (?, ?)`, aci1, aci2).Scan(&reactCount5))
	if reactCount5 != 2 {
		t.Fatalf("migrated reactions on distinct ACI fallbacks = %d, want 2", reactCount5)
	}
	var rep1Target, rep2Target string
	mustNoError(t, target5.QueryRow(`SELECT reply_to_remote_id FROM messages WHERE remote_message_id = '1700000091000'`).Scan(&rep1Target))
	mustNoError(t, target5.QueryRow(`SELECT reply_to_remote_id FROM messages WHERE remote_message_id = '1700000092000'`).Scan(&rep2Target))
	if rep1Target != aci1 || rep2Target != aci2 {
		t.Fatalf("migrated reply targets after reopen = (%q, %q), want (%q, %q)", rep1Target, rep2Target, aci1, aci2)
	}
	var sched1Target, sched2Target string
	mustNoError(t, target5.QueryRow(`SELECT reply_to_remote_id FROM messages WHERE body = 'scheduled reply 1'`).Scan(&sched1Target))
	mustNoError(t, target5.QueryRow(`SELECT reply_to_remote_id FROM messages WHERE body = 'scheduled reply 2'`).Scan(&sched2Target))
	if sched1Target != aci1 || sched2Target != aci2 {
		t.Fatalf("migrated scheduled reply targets = (%q, %q), want (%q, %q)", sched1Target, sched2Target, aci1, aci2)
	}

	// Mismatched-author composite fallbacks (whether hashed under another phone
	// number OR an unrelated observed ACI without independent alias evidence)
	// must NOT be canonicalized or unioned, and Desktop-edited provenance rows
	// must migrate with state='edited'.
	const mmTS = int64(1700000095000)
	const unrelatedACI = "33333333-4444-5555-6666-777777777777"
	root6 := t.TempDir()
	legacyPath6 := filepath.Join(root6, "messages.db")
	legacy6, err := legacydb.New(legacyPath6)
	mustNoError(t, err)
	mustNoError(t, legacy6.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: mmTS + 5000, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	mmSrc := "1700000095000:" + v2keys.SignalIncomingSourceID(thread, me, mmTS)
	mmACISrc := "1700000096000:" + v2keys.SignalIncomingSourceID(thread, unrelatedACI, mmTS+1000)
	for _, msg := range []legacydb.Message{
		{MessageID: "signal:1700000095000", ConversationID: thread, SenderName: "Me", SenderNumber: me, Body: "real me", TimestampMS: mmTS, Status: "sent", IsFromMe: true, Reactions: `[{"emoji":"👍","count":2,"actors":["` + me + `","` + oldMe + `"]}]`, SourcePlatform: "signal", SourceID: "1700000095000"},
		{MessageID: "signal:" + mmSrc, ConversationID: thread, SenderName: "Old", SenderNumber: oldMe, Body: "mismatched author fallback", TimestampMS: mmTS, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: mmSrc},
		{MessageID: "signal:1700000094000", ConversationID: thread, SenderName: "Other", SenderNumber: unrelatedACI, Body: "unrelated aci send", TimestampMS: mmTS - 1000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: "1700000094000"},
		{MessageID: "signal:" + mmACISrc, ConversationID: thread, SenderName: "Old", SenderNumber: oldMe, Body: "mismatched aci fallback", TimestampMS: mmTS + 1000, Status: "sent", IsFromMe: true, SourcePlatform: "signal", SourceID: mmACISrc},
	} {
		mustNoError(t, legacy6.UpsertMessage(&msg))
	}
	_, err = legacy6.UpsertSignalDesktopMessage(&legacydb.Message{
		MessageID: "signal:1700000099000", ConversationID: thread, SenderName: "Me", SenderNumber: me,
		Body: "desktop edited migrated", TimestampMS: mmTS + 4000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000099000",
	}, me, []string{me}, true, "", "", "", "", "", 0, mmTS+4500)
	mustNoError(t, err)
	// An ambiguous unified_contacts row containing multiple Signal phones and
	// multiple Signal ACIs must NOT produce cross-product signal_aliases metadata.
	mustNoError(t, legacy6.UpsertUnifiedContact(&legacydb.UnifiedContact{
		UnifiedID:   "ambiguous-signal-contact",
		DisplayName: "Shared Family",
		Identifiers: `[{"platform":"signal","value":"` + me + `"},{"platform":"signal","value":"` + oldMe + `"},{"platform":"signal","value":"` + unrelatedACI + `"},{"platform":"signal","value":"44444444-5555-6666-7777-888888888888"}]`,
	}))
	mustNoError(t, legacy6.Close())
	staged6 := filepath.Join(root6, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath6, TempStorePath: staged6,
		TempBlobPath: filepath.Join(root6, "blobs.tmp"),
		TargetPath:   filepath.Join(root6, "canonical"), TargetStorePath: filepath.Join(root6, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target6 := openReadOnlyTestDB(t, staged6)
	forgedOldMeRemote := "1700000095000:" + v2keys.SignalIncomingSourceID(thread, oldMe, mmTS)
	forgedOldMeACI := "1700000096000:" + v2keys.SignalIncomingSourceID(thread, oldMe, mmTS+1000)
	var forgedCount int
	mustNoError(t, target6.QueryRow(`SELECT COUNT(*) FROM messages WHERE remote_message_id IN (?, ?)`, forgedOldMeRemote, forgedOldMeACI).Scan(&forgedCount))
	if forgedCount != 0 {
		t.Fatalf("migration manufactured valid oldMe composite from mismatched-author hash: count=%d", forgedCount)
	}
	var meIsSelf, oldMeIsSelf int
	mustNoError(t, target6.QueryRow(`SELECT is_self FROM identities WHERE canonical_value = ?`, me).Scan(&meIsSelf))
	mustNoError(t, target6.QueryRow(`SELECT is_self FROM identities WHERE canonical_value = ?`, oldMe).Scan(&oldMeIsSelf))
	if meIsSelf != 1 || oldMeIsSelf != 0 {
		t.Fatalf("mismatched composite distorted ownership: me is_self=%d, oldMe is_self=%d; want (1, 0)", meIsSelf, oldMeIsSelf)
	}
	// Displaced account oldMe must NOT collapse onto SelfReactorKey alongside me.
	var selfRxCount, nonSelfRxCount int
	mustNoError(t, target6.QueryRow(`SELECT COUNT(*) FROM reactions WHERE reactor_is_self = 1`).Scan(&selfRxCount))
	mustNoError(t, target6.QueryRow(`SELECT COUNT(*) FROM reactions WHERE reactor_is_self = 0`).Scan(&nonSelfRxCount))
	if selfRxCount != 1 || nonSelfRxCount != 1 {
		t.Fatalf("reactions from current me and displaced oldMe = (self=%d, non_self=%d), want (1, 1)", selfRxCount, nonSelfRxCount)
	}
	var ambiguousAliasCount int
	mustNoError(t, target6.QueryRow(`SELECT COUNT(*) FROM identities WHERE metadata_json LIKE '%signal_aliases%'`).Scan(&ambiguousAliasCount))
	if ambiguousAliasCount != 0 {
		t.Fatalf("ambiguous unified_contacts row produced signal_aliases metadata on %d identities, want 0", ambiguousAliasCount)
	}
	var deskState string
	mustNoError(t, target6.QueryRow(`SELECT state FROM messages WHERE remote_message_id = '1700000099000'`).Scan(&deskState))
	if deskState != string(sqlite.MessageStateEdited) {
		t.Fatalf("migrated Desktop-edited message state = %q, want %q", deskState, sqlite.MessageStateEdited)
	}

	// ACI-only outgoing sender linked via a 1:1 unified_contacts pair to an E.164
	// phone must materialize BOTH endpoints with is_self=1 and symmetric
	// signal_aliases metadata so live phone replays resolve the ACI fallback.
	const aciOnlyTS = int64(1700000105000)
	const aciOnlySelf = "aaaa5555-6666-7777-8888-999999999999"
	const aciOnlySelfUpper = "AAAA5555-6666-7777-8888-999999999999"
	const phoneOnlySelf = "+15554443333"
	root7 := t.TempDir()
	legacyPath7 := filepath.Join(root7, "messages.db")
	legacy7, err := legacydb.New(legacyPath7)
	mustNoError(t, err)
	mustNoError(t, legacy7.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: aciOnlyTS, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	aciOnlyCompUpper := "1700000105000:" + v2keys.SignalIncomingSourceID(thread, aciOnlySelfUpper, aciOnlyTS)
	// Colliding numeric row owned by another account + lowercase ACI sender with
	// uppercase-derived composite hash: signalCollisionOwnership must recognize
	// the differently-cased ACI hash so aciOnlySelf keeps is_self=1.
	mustNoError(t, legacy7.UpsertMessage(&legacydb.Message{
		MessageID: "signal:1700000105000", ConversationID: thread, SenderName: "Old", SenderNumber: oldMe,
		Body: "other account numeric at aciOnlyTS", TimestampMS: aciOnlyTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000105000",
	}))
	mustNoError(t, legacy7.UpsertMessage(&legacydb.Message{
		MessageID: "signal:" + aciOnlyCompUpper, ConversationID: thread, SenderName: "Me", SenderNumber: aciOnlySelf,
		Body: "aci-only composite send", TimestampMS: aciOnlyTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: aciOnlyCompUpper,
	}))
	// Supply the SAME ACI in UPPERCASE via signal_account_aliases and lowercase
	// via unified_contacts: mixed-case evidence for one peer must deduplicate
	// rather than being dropped as ambiguous.
	mustNoError(t, legacy7.RecordSignalAccountAlias(phoneOnlySelf, aciOnlySelfUpper))
	mustNoError(t, legacy7.UpsertUnifiedContact(&legacydb.UnifiedContact{
		UnifiedID:   "self-aci-phone-link",
		DisplayName: "Me",
		Identifiers: `[{"platform":"signal","value":"` + aciOnlySelf + `"},{"platform":"signal","value":"` + phoneOnlySelf + `"}]`,
	}))
	mustNoError(t, legacy7.Close())
	staged7 := filepath.Join(root7, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath7, TempStorePath: staged7,
		TempBlobPath: filepath.Join(root7, "blobs.tmp"),
		TargetPath:   filepath.Join(root7, "canonical"), TargetStorePath: filepath.Join(root7, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target7 := openReadOnlyTestDB(t, staged7)
	var phoneSelf int
	var phoneMeta string
	mustNoError(t, target7.QueryRow(`SELECT is_self, metadata_json FROM identities WHERE canonical_value = ?`, phoneOnlySelf).Scan(&phoneSelf, &phoneMeta))
	if phoneSelf != 1 || phoneMeta != `{"signal_aliases":["`+aciOnlySelf+`"]}` {
		t.Fatalf("materialized phone alias endpoint = (is_self=%d, meta=%q), want (1, alias=%s)", phoneSelf, phoneMeta, aciOnlySelf)
	}
	wantCanonACIComp := "1700000105000:" + v2keys.SignalIncomingSourceID(thread, aciOnlySelf, aciOnlyTS)
	var gotACIComp string
	mustNoError(t, target7.QueryRow(`SELECT remote_message_id FROM messages WHERE body = 'aci-only composite send'`).Scan(&gotACIComp))
	if gotACIComp != wantCanonACIComp {
		t.Fatalf("uppercase ACI composite migrated as %q, want canonical lowercase %q", gotACIComp, wantCanonACIComp)
	}

	// Switch-back scenario: A owns numeric at T, B owns composite fallback at T,
	// then the user switches back to A and sends a newer message at T+10s.
	// Active-account inference must keep A as is_self=1 (and A's reactions as
	// self) while classifying B as displaced (is_self=0).
	const sbTS = int64(1700000110000)
	const acctBackA = "+15556660001"
	const acctBackB = "+15556660002"
	root8 := t.TempDir()
	legacyPath8 := filepath.Join(root8, "messages.db")
	legacy8, err := legacydb.New(legacyPath8)
	mustNoError(t, err)
	mustNoError(t, legacy8.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: sbTS + 10_000, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	sbCompB := "1700000110000:" + v2keys.SignalIncomingSourceID(thread, acctBackB, sbTS)
	mustNoError(t, legacy8.UpsertMessage(&legacydb.Message{
		MessageID: "signal:1700000110000", ConversationID: thread, SenderName: "A", SenderNumber: acctBackA,
		Body: "A numeric at T", TimestampMS: sbTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000110000",
	}))
	mustNoError(t, legacy8.UpsertMessage(&legacydb.Message{
		MessageID: "signal:" + sbCompB, ConversationID: thread, SenderName: "B", SenderNumber: acctBackB,
		Body: "B composite at T", TimestampMS: sbTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: sbCompB,
	}))
	mustNoError(t, legacy8.UpsertMessage(&legacydb.Message{
		MessageID: "signal:1700000120000", ConversationID: thread, SenderName: "A", SenderNumber: acctBackA,
		Body: "A newer outgoing after switch-back", TimestampMS: sbTS + 10_000, Status: "sent", IsFromMe: true,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["` + acctBackA + `"]}]`,
		SourcePlatform: "signal", SourceID: "1700000120000",
	}))
	mustNoError(t, legacy8.Close())
	staged8 := filepath.Join(root8, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath8, TempStorePath: staged8,
		TempBlobPath: filepath.Join(root8, "blobs.tmp"),
		TargetPath:   filepath.Join(root8, "canonical"), TargetStorePath: filepath.Join(root8, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target8 := openReadOnlyTestDB(t, staged8)
	var aSelf, bSelf int
	mustNoError(t, target8.QueryRow(`SELECT is_self FROM identities WHERE canonical_value = ?`, acctBackA).Scan(&aSelf))
	mustNoError(t, target8.QueryRow(`SELECT is_self FROM identities WHERE canonical_value = ?`, acctBackB).Scan(&bSelf))
	if aSelf != 1 || bSelf != 0 {
		t.Fatalf("switch-back active account classification = (A is_self=%d, B is_self=%d), want (1, 0)", aSelf, bSelf)
	}

	// Distinct-timestamp multi-account outgoing history (no same-timestamp
	// collision between two distinct E.164 accounts): active-account inference
	// must still classify only the newer account as is_self=1 and demote the
	// older account to is_self=0.
	const distTS = int64(1700000130000)
	const distOld = "+15557770001"
	const distNew = "+15557770002"
	root9 := t.TempDir()
	legacyPath9 := filepath.Join(root9, "messages.db")
	legacy9, err := legacydb.New(legacyPath9)
	mustNoError(t, err)
	mustNoError(t, legacy9.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: distTS + 10_000, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	mustNoError(t, legacy9.UpsertMessage(&legacydb.Message{
		MessageID: "signal:1700000130000", ConversationID: thread, SenderName: "Old", SenderNumber: distOld,
		Body: "Old account outgoing", TimestampMS: distTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000130000",
	}))
	mustNoError(t, legacy9.UpsertMessage(&legacydb.Message{
		MessageID: "signal:1700000140000", ConversationID: thread, SenderName: "New", SenderNumber: distNew,
		Body: "New account outgoing", TimestampMS: distTS + 10_000, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000140000",
	}))
	mustNoError(t, legacy9.Close())
	staged9 := filepath.Join(root9, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath9, TempStorePath: staged9,
		TempBlobPath: filepath.Join(root9, "blobs.tmp"),
		TargetPath:   filepath.Join(root9, "canonical"), TargetStorePath: filepath.Join(root9, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target9 := openReadOnlyTestDB(t, staged9)
	var oldDistSelf, newDistSelf int
	mustNoError(t, target9.QueryRow(`SELECT is_self FROM identities WHERE canonical_value = ?`, distOld).Scan(&oldDistSelf))
	mustNoError(t, target9.QueryRow(`SELECT is_self FROM identities WHERE canonical_value = ?`, distNew).Scan(&newDistSelf))
	if oldDistSelf != 0 || newDistSelf != 1 {
		t.Fatalf("distinct-timestamp multi-account classification = (old is_self=%d, new is_self=%d), want (0, 1)", oldDistSelf, newDistSelf)
	}

	// Lone phone A and unrelated lone ACI B (distinct timestamps, no verified
	// alias) both reacting on the same message must NOT collapse onto 'self'
	// and drop one reaction during migration.
	const unaliasedTS = int64(1700000150000)
	const unaliasedPhone = "+15558880001"
	const unaliasedACI = "99999999-1111-2222-3333-444444444444"
	root10 := t.TempDir()
	legacyPath10 := filepath.Join(root10, "messages.db")
	legacy10, err := legacydb.New(legacyPath10)
	mustNoError(t, err)
	mustNoError(t, legacy10.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread, Name: "Taylor", SourcePlatform: "signal",
		LastMessageTS: unaliasedTS + 20_000, Participants: `[{"name":"Taylor","number":"` + taylor + `"}]`,
	}))
	mustNoError(t, legacy10.UpsertMessage(&legacydb.Message{
		MessageID: "signal:1700000150000", ConversationID: thread, SenderName: "PhoneMe", SenderNumber: unaliasedPhone,
		Body: "Phone outgoing", TimestampMS: unaliasedTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700000150000",
	}))
	mustNoError(t, legacy10.UpsertMessage(&legacydb.Message{
		MessageID: "signal:1700000160000", ConversationID: thread, SenderName: "ACIMe", SenderNumber: unaliasedACI,
		Body: "ACI outgoing", TimestampMS: unaliasedTS + 10_000, Status: "sent", IsFromMe: true,
		Reactions:      `[{"emoji":"👍","count":1,"actors":["` + unaliasedPhone + `"]},{"emoji":"🔥","count":1,"actors":["` + unaliasedACI + `"]}]`,
		SourcePlatform: "signal", SourceID: "1700000160000",
	}))
	mustNoError(t, legacy10.Close())
	staged10 := filepath.Join(root10, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath10, TempStorePath: staged10,
		TempBlobPath: filepath.Join(root10, "blobs.tmp"),
		TargetPath:   filepath.Join(root10, "canonical"), TargetStorePath: filepath.Join(root10, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)
	target10 := openReadOnlyTestDB(t, staged10)
	var preservedRxCount int
	mustNoError(t, target10.QueryRow(`SELECT COUNT(*) FROM reactions WHERE state = 'active'`).Scan(&preservedRxCount))
	if preservedRxCount != 2 {
		t.Fatalf("unverified phone+ACI reactions preserved = %d, want 2 (neither dropped)", preservedRxCount)
	}
	// Connecting a third account after migration must demote the elected ACI
	// 'self' reaction under its own ACI identity instead of overwriting the
	// phone reaction, preserving both distinct active reactions.
	v2Store10, err := sqlite.Open(staged10)
	mustNoError(t, err)
	defer v2Store10.Close()
	mustNoError(t, v2Store10.ReconcileActiveSignalSelf("signal-primary", "+15559990009"))
	var postSwitchRxCount int
	mustNoError(t, target10.QueryRow(`SELECT COUNT(*) FROM reactions WHERE state = 'active'`).Scan(&postSwitchRxCount))
	if postSwitchRxCount != 2 {
		t.Fatalf("unverified phone+ACI reactions after third account connect = %d, want 2", postSwitchRxCount)
	}
}

// TestMigratedSignalDesktopAuthorACIAndEditTimesResolveWithoutInbox verifies
// that migration carries signal_message_author_acis and edit timestamps into v2
// so a Desktop-imported phone-keyed Signal row (with zero v2 inbox frames)
// resolves post-reuse ACI lookups and edit-timestamp lookups in v2.
func TestMigratedSignalDesktopAuthorACIAndEditTimesResolveWithoutInbox(t *testing.T) {
	const (
		me     = "+15551230000"
		phone  = "+15558881234"
		aciA   = "aaaaaaaa-1111-4444-8888-111111111111"
		aciB   = "bbbbbbbb-2222-4444-8888-222222222222"
		thread = "signal:" + phone
		sentTS = int64(1700000200000)
		editTS = int64(1700000205000)
	)
	root := t.TempDir()
	legacyPath := filepath.Join(root, "messages.db")
	legacy, err := legacydb.New(legacyPath)
	mustNoError(t, err)
	mustNoError(t, legacy.UpsertConversation(&legacydb.Conversation{
		ConversationID: thread,
		Name:           "Peer",
		SourcePlatform: "signal",
		LastMessageTS:  editTS,
		Participants:   `[{"name":"Peer","number":"` + phone + `"}]`,
	}))
	srcID := v2keys.SignalIncomingSourceID(thread, phone, sentTS)
	_, err = legacy.UpsertSignalDesktopMessageWithAuthorACI(
		&legacydb.Message{
			MessageID:      "signal:" + srcID,
			ConversationID: thread,
			SenderName:     "Peer",
			SenderNumber:   phone,
			Body:           "desktop phone-keyed edited body",
			TimestampMS:    sentTS,
			Status:         "received",
			IsFromMe:       false,
			SourcePlatform: "signal",
			SourceID:       srcID,
		},
		me, []string{me}, true, "", "", "", "", "", 0, editTS, aciA,
	)
	mustNoError(t, err)
	mustNoError(t, legacy.Close())

	staged := filepath.Join(root, "store.sqlite3.tmp")
	_, err = Transform(context.Background(), Options{
		SourcePath: legacyPath, TempStorePath: staged,
		TempBlobPath: filepath.Join(root, "blobs.tmp"),
		TargetPath:   filepath.Join(root, "canonical"), TargetStorePath: filepath.Join(root, "canonical", "store.sqlite3"),
		Check: true,
	})
	mustNoError(t, err)

	v2Store, err := sqlite.Open(staged)
	mustNoError(t, err)
	defer v2Store.Close()
	msgRepo, err := sqlite.NewMessageRepository(v2Store, time.Now)
	mustNoError(t, err)

	convID := v2keys.DeriveID("conversation", "signal-primary", thread)
	foundA, ok, err := msgRepo.FindSignalIncomingTargetByAuthorACI(context.Background(), "signal-primary", convID, thread, aciA, sentTS)
	if err != nil || !ok || foundA.RemoteMessageID != srcID {
		t.Fatalf("FindSignalIncomingTargetByAuthorACI(migrated Desktop row, A) = (%+v, %v, %v), want remote=%q", foundA, ok, err, srcID)
	}
	if foundB, okB, err := msgRepo.FindSignalIncomingTargetByAuthorACI(context.Background(), "signal-primary", convID, thread, aciB, sentTS); err != nil || okB {
		t.Fatalf("FindSignalIncomingTargetByAuthorACI(migrated Desktop row, B) = (%+v, %v, %v), want not found", foundB, okB, err)
	}
	foundByEdit, okEdit, err := msgRepo.FindSignalTargetByEditTimestamp(context.Background(), "signal-primary", convID, thread, sqlite.MessageDirectionIncoming, aciA, aciA, editTS, false, false, nil)
	if err != nil || !okEdit || foundByEdit.RemoteMessageID != srcID {
		t.Fatalf("FindSignalTargetByEditTimestamp(migrated Desktop edit_ts, A) = (%+v, %v, %v), want remote=%q", foundByEdit, okEdit, err, srcID)
	}
	if foundByEditB, okEditB, err := msgRepo.FindSignalTargetByEditTimestamp(context.Background(), "signal-primary", convID, thread, sqlite.MessageDirectionIncoming, aciB, aciB, editTS, false, false, nil); err != nil || okEditB {
		t.Fatalf("FindSignalTargetByEditTimestamp(migrated Desktop edit_ts, B) = (%+v, %v, %v), want not found", foundByEditB, okEditB, err)
	}
}
