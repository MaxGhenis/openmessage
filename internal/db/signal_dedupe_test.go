package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSignalSyncStateUpgradesPartialTableColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	// Simulate a store previously opened by a branch that created
	// signal_sync_state without live_edited_at_ms, edit_count, or desktop_message_id.
	if _, err := raw.Exec(`
		CREATE TABLE signal_sync_state (
			message_id TEXT PRIMARY KEY,
			sent_at_verified INTEGER NOT NULL DEFAULT 0,
			body_synthesized INTEGER NOT NULL DEFAULT 0,
			body_synthesized_known INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO signal_sync_state (message_id, sent_at_verified, body_synthesized, body_synthesized_known)
		VALUES ('signal:1000', 1, 1, 1);
	`); err != nil {
		_ = raw.Close()
		t.Fatalf("seed partial signal_sync_state: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("raw.Close: %v", err)
	}

	store, err := New(path)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	defer store.Close()

	st, err := store.GetSignalSyncState("signal:1000")
	if err != nil {
		t.Fatalf("GetSignalSyncState: %v", err)
	}
	if !st.SentAtVerified || !st.BodySynthesized || !st.BodySynthesizedKnown || st.LiveEditedAtMS != 0 || st.EditCount != 0 || st.DesktopMessageID != "" {
		t.Fatalf("GetSignalSyncState = %+v, want preserved flags and zeroed added columns", st)
	}
}

func TestSignalDedupePreservesMetadataTranscriptReferencesAndFoldedIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	const conv = "signal:+15551234567"
	const ts = int64(1_700_000_010_000)
	localAlias := v2keys.SignalLocalAlias(conv, ts)
	localID := "signal:" + localAlias

	if err := store.UpsertConversation(&Conversation{
		ConversationID: conv,
		Name:           "Peer",
		SourcePlatform: "signal",
		LastMessageTS:  ts,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	// Seed quoted target so ReplyToID validation sees a live message.
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:quoted",
		ConversationID: conv,
		SenderName:     "Peer",
		SenderNumber:   "+15551234567",
		Body:           "earlier question",
		TimestampMS:    ts - 1000,
		Status:         "received",
		SourcePlatform: "signal",
		SourceID:       "quoted",
	}); err != nil {
		t.Fatalf("seed quoted: %v", err)
	}
	// Canonical row has +E.164 spelling, dangling reply, and no transcript/media/reactions.
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:1700000010000",
		ConversationID: conv,
		SenderName:     "Me",
		SenderNumber:   "+15550001111",
		Body:           "voice note",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		ReplyToID:      "signal:dangling-target",
		SourcePlatform: "signal",
		SourceID:       "1700000010000",
	}); err != nil {
		t.Fatalf("seed canonical: %v", err)
	}
	// Duplicate Desktop row uses unprefixed 15550001111 spelling and holds a
	// transcript, media reference, reactions, and valid reply link.
	if err := store.UpsertMessage(&Message{
		MessageID:      localID,
		ConversationID: conv,
		SenderName:     "Me",
		SenderNumber:   "15550001111",
		Body:           "voice note",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        "signallocal:voice",
		MimeType:       "audio/ogg",
		Reactions:      `[{"emoji":"❤️","count":1,"actors":["+15551234567"]}]`,
		ReplyToID:      "signal:quoted",
		MentionsMe:     true,
		SourcePlatform: "signal",
		SourceID:       localAlias,
	}); err != nil {
		t.Fatalf("seed local duplicate: %v", err)
	}
	model := "whisper-1"
	if err := store.SetMessageTranscript(localID, "transcribed audio text", &model); err != nil {
		t.Fatalf("SetMessageTranscript: %v", err)
	}
	// Seed a reply and a scheduled message pointing at the losing localID.
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:reply-child",
		ConversationID: conv,
		SenderName:     "Peer",
		SenderNumber:   "+15551234567",
		Body:           "replying to voice note",
		TimestampMS:    ts + 500,
		Status:         "received",
		ReplyToID:      localID,
		SourcePlatform: "signal",
		SourceID:       "reply-child",
	}); err != nil {
		t.Fatalf("seed reply-child: %v", err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO scheduled_messages (id, conversation_id, body, reply_to_id, sent_message_id, status)
		VALUES ('sched-1', ?, 'later', ?, ?, 'sent')
	`, conv, localID, localID); err != nil {
		t.Fatalf("seed scheduled_messages: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	store, err = New(path)
	if err != nil {
		t.Fatalf("reopen New(): %v", err)
	}
	defer store.Close()

	winner, err := store.GetMessageByID("signal:1700000010000")
	if err != nil || winner == nil {
		t.Fatalf("GetMessageByID(winner) = %+v, err=%v", winner, err)
	}
	if lost, err := store.GetMessageByID(localID); err != nil || lost != nil {
		t.Fatalf("losing duplicate still present = %+v, err=%v", lost, err)
	}
	if winner.SenderNumber != "+15550001111" {
		t.Errorf("winner.SenderNumber = %q, want +15550001111", winner.SenderNumber)
	}
	if winner.Transcript != "transcribed audio text" || winner.TranscriptModel != "whisper-1" || winner.TranscribedAtMS == 0 {
		t.Errorf("winner transcript lost = (%q, %q, %d)", winner.Transcript, winner.TranscriptModel, winner.TranscribedAtMS)
	}
	if winner.MediaID != "signallocal:voice" || winner.MimeType != "audio/ogg" {
		t.Errorf("winner media = (%q, %q), want signallocal:voice audio/ogg", winner.MediaID, winner.MimeType)
	}
	if winner.Reactions == "" {
		t.Errorf("winner reactions empty, want preserved reactions")
	}
	if winner.ReplyToID != "signal:quoted" {
		t.Errorf("winner.ReplyToID = %q, want valid signal:quoted over dangling link", winner.ReplyToID)
	}
	if !winner.MentionsMe {
		t.Errorf("winner.MentionsMe = false, want true")
	}

	child, err := store.GetMessageByID("signal:reply-child")
	if err != nil || child == nil || child.ReplyToID != "signal:1700000010000" {
		t.Fatalf("child.ReplyToID = %+v, err=%v; want signal:1700000010000", child, err)
	}
	var schedReply, schedSent string
	if err := store.db.QueryRow(`SELECT reply_to_id, sent_message_id FROM scheduled_messages WHERE id = 'sched-1'`).Scan(&schedReply, &schedSent); err != nil {
		t.Fatalf("query scheduled_messages: %v", err)
	}
	if schedReply != "signal:1700000010000" || schedSent != "signal:1700000010000" {
		t.Errorf("scheduled_messages refs = (%q, %q), want signal:1700000010000", schedReply, schedSent)
	}

	resolved, err := store.ResolveSignalMessageByID(localID)
	if err != nil || resolved == nil || resolved.MessageID != "signal:1700000010000" {
		t.Fatalf("ResolveSignalMessageByID(%q) = %+v, err=%v; want signal:1700000010000", localID, resolved, err)
	}

	// Concurrent/late reaction and transcript writes against the folded localID
	// must land on the canonical winner rather than being dropped.
	newReactions := `[{"emoji":"👍","count":1,"actors":["+15550001111"]}]`
	updated, err := store.UpdateMessageReactions(localID, func(string) (string, bool, error) {
		return newReactions, true, nil
	})
	if err != nil || !updated {
		t.Fatalf("UpdateMessageReactions(folded localID) = %v, %v", updated, err)
	}
	if err := store.SetMessageTranscript(localID, "updated transcript via folded id", &model); err != nil {
		t.Fatalf("SetMessageTranscript(folded localID): %v", err)
	}
	winnerAfter, err := store.GetMessageByID("signal:1700000010000")
	if err != nil || winnerAfter == nil {
		t.Fatalf("GetMessageByID(winnerAfter): %v", err)
	}
	if winnerAfter.Reactions != newReactions {
		t.Errorf("winnerAfter.Reactions = %q, want %q", winnerAfter.Reactions, newReactions)
	}
	if winnerAfter.Transcript != "updated transcript via folded id" {
		t.Errorf("winnerAfter.Transcript = %q, want updated transcript", winnerAfter.Transcript)
	}
}

func TestSignalDedupeNeverFoldsDifferentNumericIDsDifferentSendersOrDifferingTranscripts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	const conv = "signal:+15551234567"

	// 1. Old v2 row signal:100 stored at confirmation time 200 (no sender) and
	// a later send signal:200 stored at 200 (with sender) must NEVER fold.
	for _, m := range []*Message{
		{
			MessageID:      "signal:100",
			ConversationID: conv,
			Body:           "same text",
			TimestampMS:    200,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "100",
		},
		{
			MessageID:      "signal:200",
			ConversationID: conv,
			SenderNumber:   "+15550001111",
			Body:           "same text",
			TimestampMS:    200,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "200",
		},
		// 2. Two accounts' outgoing rows at the same millisecond 300 must NEVER fold.
		{
			MessageID:      "signal:300",
			ConversationID: conv,
			SenderNumber:   "+15550001111",
			Body:           "[Photo]",
			MediaID:        "signallocal:a",
			TimestampMS:    300,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "300",
		},
		{
			MessageID:      "signal:" + v2keys.SignalLocalAlias(conv, 300),
			ConversationID: conv,
			SenderNumber:   "+15559992222",
			Body:           "[Photo]",
			MediaID:        "signallocal:b",
			TimestampMS:    300,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       v2keys.SignalLocalAlias(conv, 300),
		},
		// 3. Same account duplicates at 400 with differing non-empty transcripts must NEVER delete the loser.
		{
			MessageID:      "signal:400",
			ConversationID: conv,
			SenderNumber:   "+15550001111",
			Body:           "[Audio]",
			TimestampMS:    400,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       "400",
		},
		{
			MessageID:      "signal:" + v2keys.SignalLocalAlias(conv, 400),
			ConversationID: conv,
			SenderNumber:   "+15550001111",
			Body:           "[Audio]",
			TimestampMS:    400,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       v2keys.SignalLocalAlias(conv, 400),
		},
		// 4. Senderless incoming group messages at 500 must NEVER fold.
		{
			MessageID:      "signal:grp-a",
			ConversationID: "signal-group:g1",
			Body:           "hi",
			TimestampMS:    500,
			Status:         "received",
			SourcePlatform: "signal",
			SourceID:       "grp-a",
		},
		{
			MessageID:      "signal:grp-b",
			ConversationID: "signal-group:g1",
			Body:           "hi",
			TimestampMS:    500,
			Status:         "received",
			SourcePlatform: "signal",
			SourceID:       "grp-b",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed %s: %v", m.MessageID, err)
		}
	}
	model := "whisper-1"
	if err := store.SetMessageTranscript("signal:400", "initial transcript", &model); err != nil {
		t.Fatalf("SetMessageTranscript(400): %v", err)
	}
	if err := store.SetMessageTranscript("signal:"+v2keys.SignalLocalAlias(conv, 400), "corrected transcript", &model); err != nil {
		t.Fatalf("SetMessageTranscript(local 400): %v", err)
	}
	// Predictor must also refuse to drop a different account's row at 300.
	if dropped, err := store.SignalDuplicateWouldBeDropped(&Message{
		MessageID:      "signal:other-acct-probe",
		ConversationID: conv,
		SenderNumber:   "+15558883333",
		Body:           "[Photo]",
		TimestampMS:    300,
		IsFromMe:       true,
		SourcePlatform: "signal",
	}); err != nil || dropped {
		t.Fatalf("SignalDuplicateWouldBeDropped(different account) = (%v, %v), want (false, nil)", dropped, err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	store, err = New(path)
	if err != nil {
		t.Fatalf("reopen New(): %v", err)
	}
	defer store.Close()

	for _, id := range []string{
		"signal:100",
		"signal:200",
		"signal:300",
		"signal:" + v2keys.SignalLocalAlias(conv, 300),
		"signal:400",
		"signal:" + v2keys.SignalLocalAlias(conv, 400),
		"signal:grp-a",
		"signal:grp-b",
	} {
		m, err := store.GetMessageByID(id)
		if err != nil || m == nil {
			t.Errorf("expected message %q to survive startup dedupe, got %+v (err=%v)", id, m, err)
		}
	}
}

func TestSignalDedupeCanonicalNumericIDBeatsEditedPlaceholderAndSyncsFTS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	const conv = "signal:+15551234567"
	const ts = int64(1_700_000_020_000)
	if err := store.UpsertConversation(&Conversation{
		ConversationID: conv,
		Name:           "Peer",
		SourcePlatform: "signal",
		LastMessageTS:  ts,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:1700000020000",
		ConversationID: conv,
		SenderNumber:   "+15550001111",
		Body:           "stalealphaphrase",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000020000",
	}); err != nil {
		t.Fatalf("seed canonical: %v", err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:missing-edit:placeholder",
		ConversationID: conv,
		SenderNumber:   "+15550001111",
		Body:           "freshbetaphrase",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		Edited:         true,
		SourcePlatform: "signal",
		SourceID:       "missing-edit:placeholder",
	}); err != nil {
		t.Fatalf("seed edited placeholder: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	store, err = New(path)
	if err != nil {
		t.Fatalf("reopen New(): %v", err)
	}
	defer store.Close()

	canon, err := store.GetMessageByID("signal:1700000020000")
	if err != nil || canon == nil {
		t.Fatalf("canonical row missing after dedupe: %+v, err=%v", canon, err)
	}
	if canon.Body != "freshbetaphrase" || !canon.Edited {
		t.Fatalf("canon = %+v, want body=freshbetaphrase edited=true", canon)
	}
	if ph, err := store.GetMessageByID("signal:missing-edit:placeholder"); err != nil || ph != nil {
		t.Fatalf("placeholder survived: %+v, err=%v", ph, err)
	}

	staleHits, err := store.SearchMessages("stalealphaphrase", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages(stale): %v", err)
	}
	if len(staleHits) != 0 {
		t.Fatalf("FTS returned stale hits after winner body merge: %+v", staleHits)
	}
	freshHits, err := store.SearchMessages("freshbetaphrase", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages(fresh): %v", err)
	}
	if len(freshHits) != 1 || freshHits[0].MessageID != "signal:1700000020000" {
		t.Fatalf("SearchMessages(fresh) = %+v, want [signal:1700000020000]", freshHits)
	}
}

func TestRepairTapbacksSkipsSignalLiteralTexts(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	defer store.Close()

	const conv = "signal:+15551234567"
	if err := store.UpsertMessage(&Message{
		MessageID:      "signal:1000",
		ConversationID: conv,
		Body:           "see you then",
		TimestampMS:    1000,
		Status:         "received",
		SourcePlatform: "signal",
		SourceID:       "1000",
	}); err != nil {
		t.Fatal(err)
	}
	literalTapback := &Message{
		MessageID:      "signal:2000",
		ConversationID: conv,
		Body:           `Loved "see you then"`,
		TimestampMS:    2000,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "2000",
	}
	if applied, err := store.ApplyTapback(literalTapback); err != nil || applied {
		t.Fatalf("ApplyTapback(signal) = (%v, %v), want (false, nil)", applied, err)
	}
	if err := store.UpsertMessage(literalTapback); err != nil {
		t.Fatal(err)
	}
	if n, err := store.RepairTapbacks(); err != nil || n != 0 {
		t.Fatalf("RepairTapbacks() = (%d, %v), want (0, nil)", n, err)
	}
	kept, err := store.GetMessageByID("signal:2000")
	if err != nil || kept == nil || kept.Body != `Loved "see you then"` {
		t.Fatalf("Signal literal text deleted or altered by RepairTapbacks: %+v, err=%v", kept, err)
	}
}
