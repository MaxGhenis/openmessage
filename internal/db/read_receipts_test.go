package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestSendReadReceiptsSettingDefaultsTrueAndPersists(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	enabled, err := store.SendReadReceiptsEnabled()
	if err != nil {
		t.Fatalf("SendReadReceiptsEnabled() default err = %v", err)
	}
	if !enabled {
		t.Fatal("SendReadReceiptsEnabled() default = false, want true")
	}

	if err := store.SetSendReadReceiptsEnabled(false); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(false) err = %v", err)
	}
	enabled, err = store.SendReadReceiptsEnabled()
	if err != nil {
		t.Fatalf("SendReadReceiptsEnabled() after false err = %v", err)
	}
	if enabled {
		t.Fatal("SendReadReceiptsEnabled() after false = true, want false")
	}

	if err := store.SetSendReadReceiptsEnabled(true); err != nil {
		t.Fatalf("SetSendReadReceiptsEnabled(true) err = %v", err)
	}
	enabled, err = store.SendReadReceiptsEnabled()
	if err != nil {
		t.Fatalf("SendReadReceiptsEnabled() after true err = %v", err)
	}
	if !enabled {
		t.Fatal("SendReadReceiptsEnabled() after true = false, want true")
	}
}

func TestReadReceiptCursorIsMonotonic(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "conv-1",
		LastMessageTS:  2000,
		LastMessageID:  "m2",
	}); err != nil {
		t.Fatal(err)
	}
	// Older timestamp must not regress cursor.
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "conv-1",
		LastMessageTS:  1000,
		LastMessageID:  "m1",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetReadReceiptCursor("conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.LastMessageTS != 2000 || got.LastMessageID != "m2" {
		t.Fatalf("cursor = %+v, want ts=2000 id=m2", got)
	}

	// Newer timestamp advances cursor.
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "conv-1",
		LastMessageTS:  3000,
		LastMessageID:  "m3",
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetReadReceiptCursor("conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.LastMessageTS != 3000 || got.LastMessageID != "m3" {
		t.Fatalf("cursor = %+v, want ts=3000 id=m3", got)
	}
}

func TestSelectUnreadReceiptTargets(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&Conversation{
		ConversationID: "signal:+15551112222",
		SourcePlatform: "signal",
		UnreadCount:    2,
		LastMessageTS:  4000,
	}); err != nil {
		t.Fatal(err)
	}
	seed := []*Message{
		{MessageID: "m1", ConversationID: "signal:+15551112222", SenderNumber: "+15551112222", Body: "old", TimestampMS: 1000, IsFromMe: false, SourcePlatform: "signal"},
		{MessageID: "m2", ConversationID: "signal:+15551112222", Body: "my reply", TimestampMS: 2000, IsFromMe: true, SourcePlatform: "signal"},
		{MessageID: "m3", ConversationID: "signal:+15551112222", SenderNumber: "+15551112222", Body: "new 1", TimestampMS: 3000, IsFromMe: false, SourcePlatform: "signal"},
		{MessageID: "m4", ConversationID: "signal:+15551112222", SenderNumber: "+15551112222", Body: "new 2", TimestampMS: 4000, IsFromMe: false, SourcePlatform: "signal"},
	}
	for _, m := range seed {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	// Without cursor: selects the 2 unread incoming messages after last outgoing, oldest-first.
	convo, msgs, maxTS, latestID, err := store.SelectUnreadReceiptTargets("signal:+15551112222", 50)
	if err != nil {
		t.Fatal(err)
	}
	if convo.UnreadCount != 2 {
		t.Fatalf("UnreadCount = %d, want 2", convo.UnreadCount)
	}
	if len(msgs) != 2 || msgs[0].MessageID != "m3" || msgs[1].MessageID != "m4" {
		t.Fatalf("selected msgs = %+v, want [m3, m4]", msgs)
	}
	if maxTS != 4000 || latestID != "m4" {
		t.Fatalf("maxTS=%d latestID=%q, want 4000, m4", maxTS, latestID)
	}

	// Advance cursor to 4000, clear unread_count; subsequent select returns no msgs.
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: "signal:+15551112222",
		LastMessageTS:  maxTS,
		LastMessageID:  latestID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkConversationRead("signal:+15551112222"); err != nil {
		t.Fatal(err)
	}

	_, msgs, _, _, err = store.SelectUnreadReceiptTargets("signal:+15551112222", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("selected after cursor = %+v, want empty", msgs)
	}

	// A new incoming message after cursor (even if UnreadCount wasn't bumped) is selected.
	if err := store.UpsertMessage(&Message{
		MessageID:      "m5",
		ConversationID: "signal:+15551112222",
		SenderNumber:   "+15551112222",
		Body:           "newest",
		TimestampMS:    5000,
		IsFromMe:       false,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	_, msgs, maxTS, latestID, err = store.SelectUnreadReceiptTargets("signal:+15551112222", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].MessageID != "m5" || maxTS != 5000 || latestID != "m5" {
		t.Fatalf("selected new incoming = %+v maxTS=%d latestID=%q, want [m5], 5000, m5", msgs, maxTS, latestID)
	}
}

func TestSelectUnreadReceiptBatchHandlesSameMillisecondAndReconcilesSelfRead(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "whatsapp:15551112222@s.whatsapp.net"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: convID,
		SourcePlatform: "whatsapp",
		UnreadCount:    2,
		LastMessageTS:  1_900_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	// Outgoing message and newer incoming message sharing exact WhatsApp 1-second timestamp.
	for _, m := range []*Message{
		{MessageID: "whatsapp:zzz-old", ConversationID: convID, SenderNumber: "+15551112222", Body: "old", TimestampMS: 1_900_000_000_000, IsFromMe: false, SourcePlatform: "whatsapp"},
		{MessageID: "whatsapp:bbb-out", ConversationID: convID, Body: "reply", TimestampMS: 1_900_000_000_000, IsFromMe: true, SourcePlatform: "whatsapp"},
		{MessageID: "whatsapp:zzz-m1", ConversationID: convID, SenderNumber: "+15551112222", Body: "in 1", TimestampMS: 1_900_000_000_000, IsFromMe: false, SourcePlatform: "whatsapp"},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}

	batch, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Targets) != 1 || batch.Targets[0].MessageID != "whatsapp:zzz-m1" {
		t.Fatalf("without cursor targets = %+v, want [whatsapp:zzz-m1]", batch.Targets)
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: convID,
		LastMessageTS:  batch.MaxTS,
		LastMessageID:  batch.LatestCanonicalID,
		AckedIDsAtTS:   batch.AckedIDsAtTS,
	}); err != nil {
		t.Fatal(err)
	}

	// Second incoming message arrives in the SAME second with lexicographically smaller ID!
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:aaa-m2",
		ConversationID: convID,
		SenderNumber:   "+15551112222",
		Body:           "in 2 same sec",
		TimestampMS:    1_900_000_000_000,
		IsFromMe:       false,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	batch2, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch2.Targets) != 1 || batch2.Targets[0].MessageID != "whatsapp:aaa-m2" {
		t.Fatalf("same-second follow-up targets = %+v, want [whatsapp:aaa-m2]", batch2.Targets)
	}

	// Phone-side partial self-read trims unread_count cleanly; full self-read clears to 0.
	if err := store.SetConversationUnreadCount(convID, 2); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:m3-newer",
		ConversationID: convID,
		SenderNumber:   "+15551112222",
		Body:           "in 3",
		TimestampMS:    1_900_000_001_000,
		IsFromMe:       false,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	changed, err := store.ReconcileUnreadAfterSelfRead(convID, 1_900_000_000_000, "whatsapp:aaa-m2", []string{"whatsapp:aaa-m2"})
	if err != nil || !changed {
		t.Fatalf("partial self-read changed=%v err=%v, want true, nil", changed, err)
	}
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 1 {
		t.Fatalf("UnreadCount after partial self-read = %d, want 1", convo.UnreadCount)
	}
	changed, err = store.ReconcileUnreadAfterSelfRead(convID, 1_900_000_001_000, "whatsapp:m3-newer", []string{"whatsapp:m3-newer"})
	if err != nil || !changed {
		t.Fatalf("full self-read changed=%v err=%v, want true, nil", changed, err)
	}
	convo, _ = store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after full self-read = %d, want 0", convo.UnreadCount)
	}
}

func TestLegacyUnreadPaginationPendingFloorAndSkewMonotonicity(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "whatsapp:burst@s.whatsapp.net"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: convID,
		SourcePlatform: "whatsapp",
		UnreadCount:    75,
		LastMessageTS:  75000,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 75; i++ {
		if err := store.UpsertMessage(&Message{
			MessageID:      fmt.Sprintf("whatsapp:m%02d", i),
			ConversationID: convID,
			SenderNumber:   "+15551112222",
			Body:           fmt.Sprintf("msg %d", i),
			TimestampMS:    int64(i * 1000),
			IsFromMe:       false,
			SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Atomic first-open selection returns oldest 50 with HasMore=true, sets PendingSinceTS floor, and clears UnreadCount.
	b1, err := store.MarkConversationReadAndSelectReceiptBatch(convID, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	if !b1.HasMore || len(b1.Targets) != 50 || b1.Targets[0].MessageID != "whatsapp:m01" || b1.Targets[49].MessageID != "whatsapp:m50" || b1.MaxTS != 50000 {
		t.Fatalf("b1 = hasMore=%v len=%d first=%s last=%s maxTS=%d, want true, 50, m01, m50, 50000", b1.HasMore, len(b1.Targets), b1.Targets[0].MessageID, b1.Targets[49].MessageID, b1.MaxTS)
	}
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after atomic clear = %d, want 0", convo.UnreadCount)
	}
	cursor, _ := store.GetReadReceiptCursor(convID)
	if cursor == nil || cursor.LastMessageTS != 0 || cursor.PendingSinceTS != 1000 {
		t.Fatalf("pending floor cursor = %+v, want LastMessageTS=0 PendingSinceTS=1000", cursor)
	}

	// Retry before cursor commits still yields the first chunk [m01..m50] even though UnreadCount==0.
	retryB1, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(retryB1.Targets) != 50 || retryB1.Targets[0].MessageID != "whatsapp:m01" || retryB1.Targets[49].MessageID != "whatsapp:m50" {
		t.Fatalf("retry b1 = len=%d, want [m01..m50]", len(retryB1.Targets))
	}

	// Advancing cursor past batch 1 clears PendingSinceTS and yields remaining [m51..m75].
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID:   convID,
		LastMessageTS:    b1.MaxTS,
		LastMessageID:    b1.LatestCanonicalID,
		LastMessageRowID: b1.LastTargetRowID,
		AckedIDsAtTS:     b1.AckedIDsAtTS,
	}); err != nil {
		t.Fatal(err)
	}
	cursorAfterB1, _ := store.GetReadReceiptCursor(convID)
	if cursorAfterB1.PendingSinceTS != 0 || cursorAfterB1.LastMessageTS != 50000 {
		t.Fatalf("cursor after b1 = %+v, want LastMessageTS=50000 PendingSinceTS=0", cursorAfterB1)
	}
	b2, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if b2.HasMore || len(b2.Targets) != 25 || b2.Targets[0].MessageID != "whatsapp:m51" || b2.Targets[24].MessageID != "whatsapp:m75" || b2.MaxTS != 75000 {
		t.Fatalf("b2 = hasMore=%v len=%d first=%s last=%s maxTS=%d", b2.HasMore, len(b2.Targets), b2.Targets[0].MessageID, b2.Targets[24].MessageID, b2.MaxTS)
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID:   convID,
		LastMessageTS:    b2.MaxTS,
		LastMessageID:    b2.LatestCanonicalID,
		LastMessageRowID: b2.LastTargetRowID,
		AckedIDsAtTS:     b2.AckedIDsAtTS,
	}); err != nil {
		t.Fatal(err)
	}

	// A skewed late message whose remote timestamp is 5s older than m75 still has rowid > m75 and is selected.
	if err := store.UpsertMessage(&Message{
		MessageID:      "whatsapp:skew-late",
		ConversationID: convID,
		SenderNumber:   "+15551112222",
		Body:           "clock skew late arrival",
		TimestampMS:    70000,
		IsFromMe:       false,
		SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	skewBatch, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(skewBatch.Targets) != 1 || skewBatch.Targets[0].MessageID != "whatsapp:skew-late" {
		t.Fatalf("skewBatch targets = %+v, want [whatsapp:skew-late]", skewBatch.Targets)
	}
}

func TestReadReceiptFailClosedHistorySyncFallbackIsolationAndAliasResolution(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// P0 #1: invalid/corrupt strings and DB errors fail closed.
	for _, raw := range []string{"", "maybe", "2", "TRUE_ISH"} {
		if err := store.SetSetting(SettingSendReadReceipts, raw); err != nil {
			t.Fatal(err)
		}
		enabled, getErr := store.SendReadReceiptsEnabled()
		if getErr != nil || enabled {
			t.Fatalf("SendReadReceiptsEnabled(%q) = (%v, %v), want (false, nil)", raw, enabled, getErr)
		}
	}
	if err := store.SetSendReadReceiptsEnabled(true); err != nil {
		t.Fatal(err)
	}

	// P1 #16 & P0 #4: Atomic WhatsApp insert sets unread once on live, keeps history-sync excluded.
	const waConvID = "whatsapp:15551234567@s.whatsapp.net"
	waConv := &Conversation{
		ConversationID: waConvID, Name: "Alice", SourcePlatform: "whatsapp", LastMessageTS: 2000, Participants: "[]",
	}
	histMsg := &Message{
		MessageID: "whatsapp:hist-1", SourceID: "hist-1", ConversationID: waConvID, SenderNumber: "+15551234567",
		Body: "hist", TimestampMS: 1000, IsFromMe: false, SourcePlatform: "whatsapp", FromHistorySync: true,
	}
	inserted, err := store.UpsertIncomingMessageAtomic(waConv, histMsg, false)
	if err != nil || !inserted {
		t.Fatalf("UpsertIncomingMessageAtomic(hist) = (%v, %v), want (true, nil)", inserted, err)
	}
	liveMsg := &Message{
		MessageID: "whatsapp:live-1", SourceID: "live-1", ConversationID: waConvID, SenderNumber: "+15551234567",
		Body: "live", TimestampMS: 2000, IsFromMe: false, SourcePlatform: "whatsapp", FromHistorySync: false,
	}
	inserted, err = store.UpsertIncomingMessageAtomic(waConv, liveMsg, true)
	if err != nil || !inserted {
		t.Fatalf("UpsertIncomingMessageAtomic(live 1) = (%v, %v), want (true, nil)", inserted, err)
	}
	// Re-delivery of same live message must not double-increment unread_count.
	inserted, err = store.UpsertIncomingMessageAtomic(waConv, liveMsg, true)
	if err != nil || inserted {
		t.Fatalf("UpsertIncomingMessageAtomic(live dup) = (%v, %v), want (false, nil)", inserted, err)
	}
	gotConvo, err := store.GetConversation(waConvID)
	if err != nil || gotConvo.UnreadCount != 1 {
		t.Fatalf("gotConvo.UnreadCount = %d, err=%v; want 1", gotConvo.UnreadCount, err)
	}
	waBatch, err := store.SelectUnreadReceiptBatch(waConvID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(waBatch.Targets) != 1 || waBatch.Targets[0].MessageID != "whatsapp:live-1" {
		t.Fatalf("waBatch.Targets = %+v, want only whatsapp:live-1 (skip history sync)", waBatch.Targets)
	}

	// P0 #6: Alias resolution and pending retry suppression.
	resolved, err := store.ResolveConversationID("whatsapp:+15551234567")
	if err != nil || resolved != waConvID {
		t.Fatalf("ResolveConversationID(whatsapp:+15551234567) = (%q, %v), want %q", resolved, err, waConvID)
	}
	if _, err := store.MarkConversationReadAndSelectReceiptBatch(waConvID, 50, true); err != nil {
		t.Fatal(err)
	}
	if err := store.SuppressPendingReadReceipts(); err != nil {
		t.Fatal(err)
	}
	curAfterSuppress, err := store.GetReadReceiptCursor(waConvID)
	if err != nil || curAfterSuppress == nil || curAfterSuppress.LastMessageTS != 2000 || curAfterSuppress.PendingSinceTS != 0 {
		t.Fatalf("curAfterSuppress = %+v, err=%v; want LastMessageTS=2000 PendingSinceTS=0", curAfterSuppress, err)
	}

	// P0 #5: Suppressed/acked Google message M1 must not become FallbackGoogleTargetID when UnreadCount=1 precedes M2.
	const gmConv = "gm-fallback-test"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: gmConv, SourcePlatform: "sms", UnreadCount: 1, LastMessageTS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "gm-m1", ConversationID: gmConv, Body: "first", TimestampMS: 1000, IsFromMe: false, SourcePlatform: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: gmConv, LastMessageTS: 1000, LastMessageID: "gm-m1",
	}); err != nil {
		t.Fatal(err)
	}
	gmBatch, err := store.MarkConversationReadAndSelectReceiptBatch(gmConv, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(gmBatch.Targets) != 0 || gmBatch.FallbackGoogleTargetID != "" {
		t.Fatalf("gmBatch = targets:%d fallback:%q, want 0 targets and empty FallbackGoogleTargetID", len(gmBatch.Targets), gmBatch.FallbackGoogleTargetID)
	}

	// Verify closed DB fails closed on SendReadReceiptsEnabled.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	enabled, getErr := store.SendReadReceiptsEnabled()
	if getErr == nil || enabled {
		t.Fatalf("SendReadReceiptsEnabled(closed) = (%v, %v), want (false, err)", enabled, getErr)
	}
}

func TestRound2ReadReceiptHardeningAndBackfill(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// P1 #3: Local-only open suppresses >50 unread messages atomically across full snapshot.
	const localConv = "whatsapp:local-65@s.whatsapp.net"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: localConv, SourcePlatform: "whatsapp", UnreadCount: 65, LastMessageTS: 100_000,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 65; i++ {
		if err := store.UpsertMessage(&Message{
			MessageID: fmt.Sprintf("whatsapp:l-%03d", i), SourceID: fmt.Sprintf("l-%03d", i),
			ConversationID: localConv, SenderNumber: "+15551110000", TimestampMS: int64(1000 * i),
			IsFromMe: false, SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.MarkConversationReadAndSelectReceiptBatch(localConv, 50, false); err != nil {
		t.Fatal(err)
	}
	afterLocal, err := store.SelectUnreadReceiptBatch(localConv, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterLocal.Targets) != 0 {
		t.Fatalf("targets after local-only suppress of 65 msgs = %d, want 0", len(afterLocal.Targets))
	}

	// P1 #3: Established cursor records pending_max_rowid on active mark-read -> SuppressPendingReadReceipts suppresses only up to pending_max_rowid.
	const estConv = "established-pending"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: estConv, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}
	for i, ts := range []int64{1000, 2000} {
		if err := store.UpsertMessage(&Message{
			MessageID: fmt.Sprintf("whatsapp:ep-%d", i+1), SourceID: fmt.Sprintf("ep-%d", i+1),
			ConversationID: estConv, SenderNumber: "+15552220000", TimestampMS: ts, SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: estConv, LastMessageTS: 1000, LastMessageID: "whatsapp:ep-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkConversationReadAndSelectReceiptBatch(estConv, 50, true); err != nil {
		t.Fatal(err)
	}
	// Simulate ep-3 arriving unread AFTER ep-2 was already opened while failed/held.
	if _, err := store.UpsertIncomingMessageAtomic(&Conversation{
		ConversationID: estConv, SourcePlatform: "whatsapp", LastMessageTS: 3000,
	}, &Message{
		MessageID: "whatsapp:ep-3", SourceID: "ep-3", ConversationID: estConv,
		SenderNumber: "+15552220000", TimestampMS: 3000, SourcePlatform: "whatsapp",
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := store.SuppressPendingReadReceipts(); err != nil {
		t.Fatal(err)
	}
	epBatch, err := store.SelectUnreadReceiptBatch(estConv, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(epBatch.Targets) != 1 || epBatch.Targets[0].MessageID != "whatsapp:ep-3" {
		t.Fatalf("after SuppressPendingReadReceipts with newer ep-3 = %+v, want only ep-3", epBatch.Targets)
	}

	// P1 #5 & #6: >50 skewed late arrivals advance across pages without repeating page 1, and bounded follow-up excludes newer arrivals.
	const skewConv = "whatsapp:skew-65@s.whatsapp.net"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: skewConv, SourcePlatform: "whatsapp", UnreadCount: 0, LastMessageTS: 100_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:anchor", SourceID: "anchor", ConversationID: skewConv,
		SenderNumber: "+15553330000", TimestampMS: 100_000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: skewConv, LastMessageTS: 100_000, LastMessageID: "whatsapp:anchor",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 65; i++ {
		if err := store.UpsertMessage(&Message{
			MessageID: fmt.Sprintf("whatsapp:sk-%03d", i), SourceID: fmt.Sprintf("sk-%03d", i),
			ConversationID: skewConv, SenderNumber: "+15553330000", TimestampMS: 90_000, SourcePlatform: "whatsapp",
		}); err != nil {
			t.Fatal(err)
		}
	}
	p1, err := store.MarkConversationReadAndSelectReceiptBatch(skewConv, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	if !p1.HasMore || len(p1.Targets) != 50 {
		t.Fatalf("skewed page 1 = (len=%d, hasMore=%v), want (50, true)", len(p1.Targets), p1.HasMore)
	}
	// Newer message arrives while page 1 is in flight.
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:sk-after-snapshot", SourceID: "sk-after-snapshot", ConversationID: skewConv,
		SenderNumber: "+15553330000", TimestampMS: 110_000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID: skewConv, LastMessageTS: p1.MaxTS, LastMessageID: p1.LatestCanonicalID,
		LastMessageRowID: p1.LastTargetRowID, AckedIDsAtTS: p1.AckedIDsAtTS, PreservePending: true,
	}); err != nil {
		t.Fatal(err)
	}
	p2, err := store.SelectUnreadReceiptBatchBounded(skewConv, 50, p1.SnapshotMaxRowID)
	if err != nil {
		t.Fatal(err)
	}
	if len(p2.Targets) != 15 || p2.HasMore {
		t.Fatalf("skewed bounded page 2 = (len=%d, hasMore=%v), want (15, false) without sk-after-snapshot", len(p2.Targets), p2.HasMore)
	}

	// P1 #9: MergeConversationIDs retains read_receipt_cursors suppression state.
	const lidSrc = "whatsapp:999888777@lid"
	const jidDst = "whatsapp:15554443333@s.whatsapp.net"
	_ = store.UpsertConversation(&Conversation{ConversationID: lidSrc, SourcePlatform: "whatsapp", LastMessageTS: 2000})
	_ = store.UpsertConversation(&Conversation{ConversationID: jidDst, SourcePlatform: "whatsapp", LastMessageTS: 3000})
	_ = store.UpsertMessage(&Message{MessageID: "whatsapp:lid-m1", SourceID: "lid-m1", ConversationID: lidSrc, TimestampMS: 2000, SourcePlatform: "whatsapp"})
	_, _ = store.MarkConversationReadAndSelectReceiptBatch(lidSrc, 50, false)
	if err := store.MergeConversationIDs(lidSrc, jidDst); err != nil {
		t.Fatal(err)
	}
	mergedCur, err := store.GetReadReceiptCursor(jidDst)
	if err != nil || mergedCur == nil || mergedCur.LastMessageTS != 2000 || mergedCur.SuppressedRowID <= 0 {
		t.Fatalf("merged cursor = %+v, err=%v; want preserved LastMessageTS & SuppressedRowID", mergedCur, err)
	}
	if oldCur, _ := store.GetReadReceiptCursor(lidSrc); oldCur != nil {
		t.Fatalf("source cursor still exists after merge: %+v", oldCur)
	}

	// P2 #7: ReconcileUnreadAfterSelfRead trims accurately past 100 rows without 100-row cap.
	const largeConv = "signal:+15558889999"
	_ = store.UpsertConversation(&Conversation{
		ConversationID: largeConv, SourcePlatform: "signal", UnreadCount: 125, LastMessageTS: 125_000,
	})
	for i := 1; i <= 125; i++ {
		_ = store.UpsertMessage(&Message{
			MessageID: fmt.Sprintf("signal:lg-%03d", i), SourceID: fmt.Sprintf("lg-%03d", i),
			ConversationID: largeConv, SenderNumber: "+15558889999", TimestampMS: int64(1000 * i),
			SourcePlatform: "signal",
		})
	}
	changed, err := store.ReconcileUnreadAfterSelfRead(largeConv, 10_000, "signal:lg-010", []string{"signal:lg-010"})
	if err != nil || !changed {
		t.Fatalf("ReconcileUnreadAfterSelfRead(>100) = (%v, %v), want (true, nil)", changed, err)
	}
	gotLarge, err := store.GetConversation(largeConv)
	if err != nil || gotLarge.UnreadCount != 115 {
		t.Fatalf("reconciled UnreadCount = %d, err=%v; want 115 (125 - 10 read, not clamped to 100)", gotLarge.UnreadCount, err)
	}

	// P1 #8: Pre-from_history_sync upgrade seeds suppression across WhatsApp threads (full on unread=0, newest-N on unread>0).
	legacyPath := filepath.Join(t.TempDir(), "pre_upgrade.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE conversations (conversation_id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', is_group INTEGER NOT NULL DEFAULT 0, participants TEXT NOT NULL DEFAULT '[]', last_message_ts INTEGER NOT NULL DEFAULT 0, unread_count INTEGER NOT NULL DEFAULT 0, notification_mode TEXT NOT NULL DEFAULT 'all', is_favorite INTEGER NOT NULL DEFAULT 0, source_platform TEXT NOT NULL DEFAULT 'sms', display_protocol TEXT NOT NULL DEFAULT '', tab TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE messages (message_id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL DEFAULT '', sender_name TEXT NOT NULL DEFAULT '', sender_number TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '', timestamp_ms INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT '', is_from_me INTEGER NOT NULL DEFAULT 0, mentions_me INTEGER NOT NULL DEFAULT 0, media_id TEXT NOT NULL DEFAULT '', mime_type TEXT NOT NULL DEFAULT '', decryption_key TEXT NOT NULL DEFAULT '', reactions TEXT NOT NULL DEFAULT '', reply_to_id TEXT NOT NULL DEFAULT '', source_platform TEXT NOT NULL DEFAULT 'sms', source_id TEXT NOT NULL DEFAULT '', transcript TEXT NOT NULL DEFAULT '', transcribed_at INTEGER NOT NULL DEFAULT 0, transcript_model TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO conversations (conversation_id, source_platform, unread_count, last_message_ts) VALUES ('whatsapp:u0@s.whatsapp.net', 'whatsapp', 0, 2000)`,
		`INSERT INTO conversations (conversation_id, source_platform, unread_count, last_message_ts) VALUES ('whatsapp:u1@s.whatsapp.net', 'whatsapp', 1, 2000)`,
		`INSERT INTO messages (message_id, conversation_id, sender_number, timestamp_ms, is_from_me, source_platform, source_id) VALUES ('whatsapp:u0-1', 'whatsapp:u0@s.whatsapp.net', '+15550001111', 1000, 0, 'whatsapp', 'u0-1')`,
		`INSERT INTO messages (message_id, conversation_id, sender_number, timestamp_ms, is_from_me, source_platform, source_id) VALUES ('whatsapp:u0-2', 'whatsapp:u0@s.whatsapp.net', '+15550001111', 2000, 0, 'whatsapp', 'u0-2')`,
		`INSERT INTO messages (message_id, conversation_id, sender_number, timestamp_ms, is_from_me, source_platform, source_id) VALUES ('whatsapp:u1-old', 'whatsapp:u1@s.whatsapp.net', '+15550002222', 1000, 0, 'whatsapp', 'u1-old')`,
		`INSERT INTO messages (message_id, conversation_id, sender_number, timestamp_ms, is_from_me, source_platform, source_id) VALUES ('whatsapp:u1-new', 'whatsapp:u1@s.whatsapp.net', '+15550002222', 2000, 0, 'whatsapp', 'u1-new')`,
	} {
		if _, execErr := rawDB.Exec(stmt); execErr != nil {
			t.Fatalf("seed pre-upgrade sql %q: %v", stmt, execErr)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := New(legacyPath)
	if err != nil {
		t.Fatalf("New(pre-upgrade db): %v", err)
	}
	defer upgraded.Close()

	// Backdated live arrival on unread=0 must select ONLY the new live arrival, never pre-upgrade rows.
	if _, err := upgraded.UpsertIncomingMessageAtomic(&Conversation{
		ConversationID: "whatsapp:u0@s.whatsapp.net", SourcePlatform: "whatsapp", LastMessageTS: 1500,
	}, &Message{
		MessageID: "whatsapp:u0-live", SourceID: "u0-live", ConversationID: "whatsapp:u0@s.whatsapp.net",
		SenderNumber: "+15550001111", TimestampMS: 1500, SourcePlatform: "whatsapp",
	}, true); err != nil {
		t.Fatal(err)
	}
	u0Batch, err := upgraded.SelectUnreadReceiptBatch("whatsapp:u0@s.whatsapp.net", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(u0Batch.Targets) != 1 || u0Batch.Targets[0].MessageID != "whatsapp:u0-live" {
		t.Fatalf("u0Batch targets after upgrade = %+v, want only whatsapp:u0-live", u0Batch.Targets)
	}
	u1Batch, err := upgraded.SelectUnreadReceiptBatch("whatsapp:u1@s.whatsapp.net", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(u1Batch.Targets) != 1 || u1Batch.Targets[0].MessageID != "whatsapp:u1-new" {
		t.Fatalf("u1Batch targets after upgrade = %+v, want only whatsapp:u1-new", u1Batch.Targets)
	}
}

func TestRound3ReadReceiptIngestSeqAndSkewPagination(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Deleting the highest-rowid message and inserting a new one gets a strictly
	//    higher ingest_seq even when SQLite reuses the deleted rowid.
	const reuseConv = "whatsapp:reuse@s.whatsapp.net"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: reuseConv, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:r-1", SourceID: "r-1", ConversationID: reuseConv,
		SenderNumber: "+15551110000", TimestampMS: 4000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:r-2", SourceID: "r-2", ConversationID: reuseConv,
		SenderNumber: "+15551110000", TimestampMS: 5000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkConversationReadAndSelectReceiptBatch(reuseConv, 50, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM messages WHERE message_id = 'whatsapp:r-2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertIncomingMessageAtomic(&Conversation{
		ConversationID: reuseConv, SourcePlatform: "whatsapp", LastMessageTS: 4500,
	}, &Message{
		MessageID: "whatsapp:r-3", SourceID: "r-3", ConversationID: reuseConv,
		SenderNumber: "+15551110000", TimestampMS: 4500, SourcePlatform: "whatsapp",
	}, true); err != nil {
		t.Fatal(err)
	}
	reuseBatch, err := store.SelectUnreadReceiptBatch(reuseConv, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(reuseBatch.Targets) != 1 || reuseBatch.Targets[0].MessageID != "whatsapp:r-3" {
		t.Fatalf("reuseBatch after rowid reuse = %+v, want [whatsapp:r-3]", reuseBatch.Targets)
	}

	// 2. >200 backdated skew messages paginate cleanly past readReceiptForwardPageCap.
	const bigSkewConv = "whatsapp:bigskew@s.whatsapp.net"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: bigSkewConv, SourcePlatform: "whatsapp", UnreadCount: 0, LastMessageTS: 500_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:bs-anchor", SourceID: "bs-anchor", ConversationID: bigSkewConv,
		SenderNumber: "+15552220000", TimestampMS: 500_000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkConversationReadAndSelectReceiptBatch(bigSkewConv, 50, false); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 205; i++ {
		if _, err := store.UpsertIncomingMessageAtomic(&Conversation{
			ConversationID: bigSkewConv, SourcePlatform: "whatsapp", LastMessageTS: 500_000,
		}, &Message{
			MessageID: fmt.Sprintf("whatsapp:bs-%03d", i), SourceID: fmt.Sprintf("bs-%03d", i),
			ConversationID: bigSkewConv, SenderNumber: "+15552220000",
			TimestampMS: int64(400_000 + i), SourcePlatform: "whatsapp",
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	var seenSkew []string
	seenSkewSet := make(map[string]struct{})
	for page := 0; page < 6; page++ {
		b, selErr := store.SelectUnreadReceiptBatch(bigSkewConv, 50)
		if selErr != nil {
			t.Fatal(selErr)
		}
		for _, m := range b.Targets {
			if _, dup := seenSkewSet[m.MessageID]; dup {
				t.Fatalf("duplicate skew target %s on page %d", m.MessageID, page)
			}
			seenSkewSet[m.MessageID] = struct{}{}
			seenSkew = append(seenSkew, m.MessageID)
		}
		if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
			ConversationID:   bigSkewConv,
			LastMessageTS:    max(b.MaxTS, int64(500_000)),
			LastMessageID:    b.LatestCanonicalID,
			LastMessageRowID: b.LastTargetRowID,
			AckedIDsAtTS:     b.AckedIDsAtTS,
			PreservePending:  b.HasMore,
		}); err != nil {
			t.Fatal(err)
		}
		if !b.HasMore {
			break
		}
	}
	if len(seenSkew) != 205 {
		t.Fatalf("collected %d backdated skew messages across pages, want 205", len(seenSkew))
	}

	// 3. MergeConversationIDs clamps source SuppressedRowID when target has live unread incoming rows.
	const srcLID = "whatsapp:123456@lid"
	const dstJID = "whatsapp:15553334444@s.whatsapp.net"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: dstJID, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 10_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:dst-unread", SourceID: "dst-unread", ConversationID: dstJID,
		SenderNumber: "+15553334444", TimestampMS: 10_000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertConversation(&Conversation{
		ConversationID: srcLID, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 9_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:src-sup", SourceID: "src-sup", ConversationID: srcLID,
		SenderNumber: "+15553334444", TimestampMS: 9_000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	// Mark srcLID locally read so src has a high SuppressedRowID (> dst-unread's ingest_seq).
	if _, err := store.MarkConversationReadAndSelectReceiptBatch(srcLID, 50, false); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeConversationIDs(srcLID, dstJID); err != nil {
		t.Fatal(err)
	}
	dstBatch, err := store.SelectUnreadReceiptBatch(dstJID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(dstBatch.Targets) != 1 || dstBatch.Targets[0].MessageID != "whatsapp:dst-unread" {
		t.Fatalf("dstBatch after MergeConversationIDs = %+v, want [whatsapp:dst-unread]", dstBatch.Targets)
	}
}

func TestRound4ReadReceiptFixes(t *testing.T) {
	// 1. P2 #5: UpsertReadReceiptCursor preserves LastMessageRowID when MaxTS < existing LastMessageTS,
	//    while advancing BackdatedFloorRowID, so tied forward messages merged from an alias remain selectable.
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const dstConv = "whatsapp:r4-dst@s.whatsapp.net"
	const srcConv = "whatsapp:r4-src@s.whatsapp.net"
	for _, cid := range []string{dstConv, srcConv} {
		if err := store.UpsertConversation(&Conversation{
			ConversationID: cid, SourcePlatform: "whatsapp", UnreadCount: 1, LastMessageTS: 2000,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:r4-m2a", SourceID: "r4-m2a", ConversationID: dstConv,
		SenderNumber: "+15551110001", TimestampMS: 2000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	batch1, err := store.MarkConversationReadAndSelectReceiptBatch(dstConv, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID:      dstConv,
		LastMessageTS:       batch1.MaxTS,
		LastMessageID:       batch1.LatestCanonicalID,
		LastMessageRowID:    batch1.LastTargetRowID,
		BackdatedFloorRowID: batch1.BackdatedFloorRowID,
		AckedIDsAtTS:        batch1.AckedIDsAtTS,
	}); err != nil {
		t.Fatal(err)
	}

	// Unread tie message arrives on srcConv (seq > m2a), then backdated message arrives on dstConv (seq > m2b).
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:r4-m2b", SourceID: "r4-m2b", ConversationID: srcConv,
		SenderNumber: "+15551110001", TimestampMS: 2000, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&Message{
		MessageID: "whatsapp:r4-b1", SourceID: "r4-b1", ConversationID: dstConv,
		SenderNumber: "+15551110001", TimestampMS: 1500, SourcePlatform: "whatsapp",
	}); err != nil {
		t.Fatal(err)
	}
	batchBack, err := store.MarkConversationReadAndSelectReceiptBatch(dstConv, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(batchBack.Targets) != 1 || batchBack.Targets[0].MessageID != "whatsapp:r4-b1" {
		t.Fatalf("batchBack = %+v, want [whatsapp:r4-b1]", batchBack.Targets)
	}
	if err := store.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID:      dstConv,
		LastMessageTS:       batchBack.MaxTS,
		LastMessageID:       batchBack.LatestCanonicalID,
		LastMessageRowID:    batchBack.LastTargetRowID,
		BackdatedFloorRowID: batchBack.BackdatedFloorRowID,
		AckedIDsAtTS:        batchBack.AckedIDsAtTS,
	}); err != nil {
		t.Fatal(err)
	}
	cur, err := store.GetReadReceiptCursor(dstConv)
	if err != nil || cur == nil {
		t.Fatalf("GetReadReceiptCursor = (%+v, %v)", cur, err)
	}
	if cur.LastMessageRowID != batch1.LastTargetRowID || cur.BackdatedFloorRowID != batchBack.BackdatedFloorRowID {
		t.Fatalf("cursor = %+v, want LastMessageRowID=%d BackdatedFloorRowID=%d", cur, batch1.LastTargetRowID, batchBack.BackdatedFloorRowID)
	}
	if err := store.MergeConversationIDs(srcConv, dstConv); err != nil {
		t.Fatal(err)
	}
	mergedBatch, err := store.SelectUnreadReceiptBatch(dstConv, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(mergedBatch.Targets) != 1 || mergedBatch.Targets[0].MessageID != "whatsapp:r4-m2b" {
		t.Fatalf("mergedBatch.Targets = %+v, want [whatsapp:r4-m2b]", mergedBatch.Targets)
	}

	// 2. P3 #3 & #277 VACUUM safety: upgrading unscaled next_seq scales by << 10,
	//    and reopening after VACUUM/Compact keeps next_seq >= persisted cursor floors.
	dbPath := filepath.Join(t.TempDir(), "r4-upgrade.db")
	s1, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.UpsertConversation(&Conversation{
		ConversationID: "conv-up", SourcePlatform: "signal", UnreadCount: 1, LastMessageTS: 2000,
	}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*Message{
		{MessageID: "u1", ConversationID: "conv-up", SenderNumber: "+15551110002", TimestampMS: 1000, SourcePlatform: "signal"},
		{MessageID: "u2", ConversationID: "conv-up", SenderNumber: "+15551110002", TimestampMS: 2000, SourcePlatform: "signal"},
	} {
		if err := s1.UpsertMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS messages_record_delete_seq_v2`,
		`DROP TRIGGER IF EXISTS messages_assign_ingest_seq`,
		`DELETE FROM messages`,
		`UPDATE read_receipt_ingest_state SET next_seq = 5 WHERE id = 1`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			raw.Close()
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	s2, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.UpsertMessage(&Message{
		MessageID: "u3", ConversationID: "conv-up", SenderNumber: "+15551110002", TimestampMS: 3000, SourcePlatform: "signal",
	}); err != nil {
		_ = s2.Close()
		t.Fatal(err)
	}
	var seq3 int64
	if err := s2.db.QueryRow(`SELECT ` + messageSeqExpr + ` FROM messages WHERE message_id = 'u3'`).Scan(&seq3); err != nil {
		_ = s2.Close()
		t.Fatal(err)
	}
	if seq3 <= (5 << 10) {
		_ = s2.Close()
		t.Fatalf("u3 ingest_seq after upgrade = %d, want > %d", seq3, 5<<10)
	}
	if err := s2.UpsertReadReceiptCursor(ReadReceiptCursor{
		ConversationID:      "conv-up",
		LastMessageTS:       3000,
		LastMessageID:       "u3",
		LastMessageRowID:    seq3,
		BackdatedFloorRowID: seq3,
	}); err != nil {
		_ = s2.Close()
		t.Fatal(err)
	}
	if _, err := s2.Compact(context.Background()); err != nil {
		_ = s2.Close()
		t.Fatal(err)
	}
	_ = s2.Close()

	// Simulate an offline VACUUM/compaction where MAX(rowid) shrinks to 0 while cursor floors remain high.
	raw2, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DELETE FROM messages`,
		`UPDATE read_receipt_ingest_state SET next_seq = 0 WHERE id = 1`,
		`VACUUM`,
	} {
		if _, err := raw2.Exec(stmt); err != nil {
			raw2.Close()
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	_ = raw2.Close()

	s3, err := New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if err := s3.UpsertMessage(&Message{
		MessageID: "u4", ConversationID: "conv-up", SenderNumber: "+15551110002", TimestampMS: 4000, SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}
	postVacuumBatch, err := s3.SelectUnreadReceiptBatch("conv-up", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(postVacuumBatch.Targets) != 1 || postVacuumBatch.Targets[0].MessageID != "u4" {
		t.Fatalf("postVacuumBatch.Targets = %+v, want [u4]", postVacuumBatch.Targets)
	}
}

func TestRound5DBReadReceiptFixes(t *testing.T) {
	t.Run("forward cursor replaces LastMessageRowID and preserves BackdatedFloorRowID", func(t *testing.T) {
		s, err := New(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		const convID = "conv-r5-cursor"
		if err := s.UpsertConversation(&Conversation{
			ConversationID: convID,
			SourcePlatform: "whatsapp",
			UnreadCount:    3,
			LastMessageTS:  2000,
		}); err != nil {
			t.Fatal(err)
		}
		for _, m := range []*Message{
			{MessageID: "m-t2000-1", SourceID: "t2000-1", ConversationID: convID, SenderNumber: "+15550001", TimestampMS: 2000, SourcePlatform: "whatsapp"},
			{MessageID: "m-t2000-2", SourceID: "t2000-2", ConversationID: convID, SenderNumber: "+15550001", TimestampMS: 2000, SourcePlatform: "whatsapp"},
			{MessageID: "m-t1000-bd", SourceID: "t1000-bd", ConversationID: convID, SenderNumber: "+15550001", TimestampMS: 1000, SourcePlatform: "whatsapp"},
		} {
			if err := s.UpsertMessage(m); err != nil {
				t.Fatal(err)
			}
		}
		seq1 := lookupSeq(t, s, "m-t2000-1")
		seq2 := lookupSeq(t, s, "m-t2000-2")
		seqBD := lookupSeq(t, s, "m-t1000-bd")
		if !(seq1 < seq2 && seq2 < seqBD) {
			t.Fatalf("unexpected seq order: seq1=%d seq2=%d seqBD=%d", seq1, seq2, seqBD)
		}

		// Backdated row at seqBD was acknowledged first when LastMessageTS=1000.
		if err := s.UpsertReadReceiptCursor(ReadReceiptCursor{
			ConversationID:      convID,
			LastMessageTS:       1000,
			LastMessageID:       "m-t1000-bd",
			LastMessageRowID:    seqBD,
			BackdatedFloorRowID: seqBD,
		}); err != nil {
			t.Fatal(err)
		}
		// Advance cursor to TS=2000 page 1 (m-t2000-1 at seq1 < seqBD).
		if err := s.UpsertReadReceiptCursor(ReadReceiptCursor{
			ConversationID:      convID,
			LastMessageTS:       2000,
			LastMessageID:       "m-t2000-1",
			LastMessageRowID:    seq1,
			BackdatedFloorRowID: seq1,
		}); err != nil {
			t.Fatal(err)
		}

		cur, err := s.GetReadReceiptCursor(convID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.LastMessageTS != 2000 || cur.LastMessageID != "m-t2000-1" ||
			cur.LastMessageRowID != seq1 || cur.BackdatedFloorRowID != seqBD {
			t.Fatalf("cursor = %+v, want LastMessageTS=2000 LastMessageID=m-t2000-1 LastMessageRowID=%d BackdatedFloorRowID=%d", cur, seq1, seqBD)
		}

		batch, err := s.SelectUnreadReceiptBatch(convID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch.Targets) != 1 || batch.Targets[0].MessageID != "m-t2000-2" {
			t.Fatalf("SelectUnreadReceiptBatch() = %+v, want only [m-t2000-2]", batch.Targets)
		}
	})

	t.Run("ensureMessageIngestSeq recheck prevents double scaling", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "r5-seq-race.db")
		s1, err := New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer s1.Close()
		if err := s1.UpsertConversation(&Conversation{ConversationID: "conv-seq", SourcePlatform: "signal"}); err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"m1", "m2"} {
			if err := s1.UpsertMessage(&Message{
				MessageID: id, ConversationID: "conv-seq", SenderNumber: "+15550001", TimestampMS: int64(1000 + i), SourcePlatform: "signal",
			}); err != nil {
				t.Fatal(err)
			}
		}

		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		for _, stmt := range []string{
			`DROP TRIGGER IF EXISTS messages_record_delete_seq_v2`,
			`DROP TRIGGER IF EXISTS messages_assign_ingest_seq`,
			`UPDATE messages SET ingest_seq = 0`,
			`UPDATE read_receipt_ingest_state SET next_seq = 0 WHERE id = 1`,
		} {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("exec %q: %v", stmt, err)
			}
		}

		// Hold an exclusive SQLite write lock so ensureMessageIngestSeq passes its
		// initial read check (seeing hasDeleteTrigger == false) and enters its tx recheck.
		if _, err := raw.Exec(`BEGIN IMMEDIATE`); err != nil {
			t.Fatalf("BEGIN IMMEDIATE: %v", err)
		}
		enteredBegin := make(chan struct{})
		s1.onEnsureMessageIngestSeqBeforeBegin = func() {
			close(enteredBegin)
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- s1.ensureMessageIngestSeq(true, true)
		}()
		select {
		case <-enteredBegin:
		case earlyErr := <-errCh:
			t.Fatalf("ensureMessageIngestSeq returned before entering tx begin: %v", earlyErr)
		}
		s1.onEnsureMessageIngestSeqBeforeBegin = nil

		select {
		case earlyErr := <-errCh:
			t.Fatalf("ensureMessageIngestSeq returned before lock release: %v", earlyErr)
		default:
		}

		for _, stmt := range []string{
			`UPDATE messages SET ingest_seq = rowid << 10`,
			`UPDATE read_receipt_ingest_state SET next_seq = COALESCE((SELECT MAX(ingest_seq) FROM messages), 0) WHERE id = 1`,
			`CREATE TRIGGER messages_record_delete_seq_v2 AFTER DELETE ON messages BEGIN UPDATE read_receipt_ingest_state SET next_seq = MAX(next_seq, OLD.ingest_seq) WHERE id = 1; END`,
			`COMMIT`,
		} {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("exec %q: %v", stmt, err)
			}
		}

		if err := <-errCh; err != nil {
			t.Fatalf("ensureMessageIngestSeq after concurrent upgrade failed: %v", err)
		}

		if got := lookupSeq(t, s1, "m1"); got != (1 << 10) {
			t.Fatalf("m1 ingest_seq = %d, want %d (must not double-scale)", got, 1<<10)
		}
		if got := lookupSeq(t, s1, "m2"); got != (2 << 10) {
			t.Fatalf("m2 ingest_seq = %d, want %d (must not double-scale)", got, 2<<10)
		}
	})
}

func lookupSeq(t *testing.T, s *Store, messageID string) int64 {
	t.Helper()
	var seq int64
	if err := s.db.QueryRow(`SELECT `+messageSeqExpr+` FROM messages WHERE message_id = ?`, messageID).Scan(&seq); err != nil {
		t.Fatalf("lookup seq %q: %v", messageID, err)
	}
	return seq
}

func TestUncursoredUnreadSelectsLiveIncomingStoredAfterOutgoingReply(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "conv-google-delayed-after-reply"
	if err := store.UpsertConversation(&Conversation{
		ConversationID: convID,
		SourcePlatform: "sms",
		UnreadCount:    2,
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatal(err)
	}
	// Pre-reply incoming at 800, outgoing reply at 1000, then delayed offline arrival at 900.
	for _, msg := range []*Message{
		{
			MessageID: "in-pre-reply-800", ConversationID: convID, SenderNumber: "+15550001",
			Body: "already seen before reply", TimestampMS: 800, SourcePlatform: "sms", FromHistorySync: false,
		},
		{
			MessageID: "out-reply-1000", ConversationID: convID, IsFromMe: true,
			Body: "my reply", TimestampMS: 1000, SourcePlatform: "sms", FromHistorySync: false,
		},
		{
			MessageID: "in-delayed-900", ConversationID: convID, SenderNumber: "+15550001",
			Body: "delayed offline arrival", TimestampMS: 900, SourcePlatform: "sms", FromHistorySync: false,
		},
	} {
		if err := store.UpsertMessage(msg); err != nil {
			t.Fatal(err)
		}
	}

	batch, err := store.SelectUnreadReceiptBatch(convID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Targets) != 1 || batch.Targets[0].MessageID != "in-delayed-900" {
		t.Fatalf("SelectUnreadReceiptBatch() targets = %+v, want only [in-delayed-900]", batch.Targets)
	}
	if batch.FallbackGoogleTargetID != "in-delayed-900" {
		t.Fatalf("FallbackGoogleTargetID = %q, want %q", batch.FallbackGoogleTargetID, "in-delayed-900")
	}
}

func TestInterruptedUpgradeStillSeedsWhatsAppSuppression(t *testing.T) {
	legacyPath := filepath.Join(t.TempDir(), "interrupted_upgrade.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE conversations (conversation_id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', is_group INTEGER NOT NULL DEFAULT 0, participants TEXT NOT NULL DEFAULT '[]', last_message_ts INTEGER NOT NULL DEFAULT 0, unread_count INTEGER NOT NULL DEFAULT 0, notification_mode TEXT NOT NULL DEFAULT 'all', is_favorite INTEGER NOT NULL DEFAULT 0, source_platform TEXT NOT NULL DEFAULT 'sms', display_protocol TEXT NOT NULL DEFAULT '', tab TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE messages (message_id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL DEFAULT '', sender_name TEXT NOT NULL DEFAULT '', sender_number TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '', timestamp_ms INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT '', is_from_me INTEGER NOT NULL DEFAULT 0, mentions_me INTEGER NOT NULL DEFAULT 0, media_id TEXT NOT NULL DEFAULT '', mime_type TEXT NOT NULL DEFAULT '', decryption_key TEXT NOT NULL DEFAULT '', reactions TEXT NOT NULL DEFAULT '', reply_to_id TEXT NOT NULL DEFAULT '', source_platform TEXT NOT NULL DEFAULT 'sms', source_id TEXT NOT NULL DEFAULT '', transcript TEXT NOT NULL DEFAULT '', transcribed_at INTEGER NOT NULL DEFAULT 0, transcript_model TEXT NOT NULL DEFAULT '', from_history_sync INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO conversations (conversation_id, source_platform, unread_count, last_message_ts) VALUES ('whatsapp:u0@s.whatsapp.net', 'whatsapp', 0, 1000)`,
		`INSERT INTO messages (message_id, conversation_id, sender_number, timestamp_ms, is_from_me, source_platform, source_id) VALUES ('whatsapp:u0-a', 'whatsapp:u0@s.whatsapp.net', '+15550001111', 1000, 0, 'whatsapp', 'u0-a')`,
	} {
		if _, execErr := rawDB.Exec(stmt); execErr != nil {
			t.Fatalf("seed interrupted-upgrade sql %q: %v", stmt, execErr)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := New(legacyPath)
	if err != nil {
		t.Fatalf("New(interrupted-upgrade db): %v", err)
	}
	defer store.Close()

	// Delayed arrival at 900 must be targeted without re-sending already-read A at 1000.
	if _, err := store.UpsertIncomingMessageAtomic(&Conversation{
		ConversationID: "whatsapp:u0@s.whatsapp.net", SourcePlatform: "whatsapp", LastMessageTS: 900,
	}, &Message{
		MessageID: "whatsapp:u0-b", SourceID: "u0-b", ConversationID: "whatsapp:u0@s.whatsapp.net",
		SenderNumber: "+15550001111", TimestampMS: 900, SourcePlatform: "whatsapp",
	}, true); err != nil {
		t.Fatal(err)
	}
	batch, err := store.SelectUnreadReceiptBatch("whatsapp:u0@s.whatsapp.net", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Targets) != 1 || batch.Targets[0].MessageID != "whatsapp:u0-b" {
		t.Fatalf("SelectUnreadReceiptBatch() = %+v, want only [whatsapp:u0-b]", batch.Targets)
	}
}
