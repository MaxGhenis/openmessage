package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestSendEditRequestRunsSignalCLIWithEditTimestamp(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000000100",
		ConversationID: "signal:+15551234567",
		SenderNumber:   "+15551234567",
		Body:           "quoted text",
		TimestampMS:    1700000000100,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed reply target: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage(`{"timestamp":1700000009999,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})

	ts, err := bridge.SendEditRequest(
		"signal:+15551234567",
		"1700000000222",
		"  edited signal body  ",
		ReplyTarget{RemoteID: "signal:1700000000100"},
	)
	if err != nil {
		t.Fatalf("SendEditRequest() error = %v", err)
	}
	if ts != 1700000009999 {
		t.Fatalf("timestamp = %d, want 1700000009999", ts)
	}
	wantParams := map[string]any{
		"account":        "+15551230000",
		"message":        "edited signal body",
		"editTimestamp":  int64(1700000000222),
		"quoteTimestamp": int64(1700000000100),
		"quoteAuthor":    "+15551234567",
		"quoteMessage":   "quoted text",
		"recipients":     []string{"+15551234567"},
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}

	// Non-timestamp IDs must be rejected before invoking signal-cli.
	called := false
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		called = true
		return nil, nil
	})
	for _, badID := range []string{"", "local:abc", "signal:local:abc", "missing-edit:abc", "received:abc"} {
		if _, err := bridge.SendEditRequest("signal:+15551234567", badID, "new", ReplyTarget{}); !errors.Is(err, ErrEditNotEditable) {
			t.Fatalf("SendEditRequest(%q) err = %v, want ErrEditNotEditable", badID, err)
		}
	}
	if called {
		t.Fatal("signal-cli was called for non-timestamp edit target")
	}

	// Missing quote target must fail instead of silently dropping quote flags.
	if _, err := bridge.SendEditRequest("signal:+15551234567", "1700000000222", "new", ReplyTarget{RemoteID: "signal:999999"}); err == nil {
		t.Fatal("SendEditRequest(missing quote target) succeeded, want error")
	}
	if called {
		t.Fatal("signal-cli was called when quote resolution failed")
	}
}

func TestLegacySignalEditMessageEnforcesEligibilityAndWindow(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	convoID := "signal-group:group-123"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID,
		Name:           "Crew",
		IsGroup:        true,
		SourcePlatform: "signal",
		LastMessageTS:  1700000000000,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}

	fixedNow := time.UnixMilli(1700100000000)
	originalNow := now
	defer func() {
		now = originalNow
	}()
	now = func() time.Time { return fixedNow }

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage(`{"timestamp":1700100000111,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})

	recentTS := fixedNow.Add(-2 * time.Hour).UnixMilli()
	expiredTS := fixedNow.Add(-25 * time.Hour).UnixMilli()
	for _, m := range []*db.Message{
		{
			MessageID: "signal:1700092800000", ConversationID: convoID, Body: "before",
			TimestampMS: recentTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700092800000",
		},
		{
			MessageID: "signal:1700010000000", ConversationID: convoID, Body: "old",
			TimestampMS: expiredTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "1700010000000",
		},
		{
			MessageID: "signal:local:deadbeef", ConversationID: convoID, Body: "local only",
			TimestampMS: recentTS, Status: "sent", IsFromMe: true,
			SourcePlatform: "signal", SourceID: "local:deadbeef",
		},
		{
			MessageID: "signal:1700092800001", ConversationID: convoID, Body: "incoming",
			TimestampMS: recentTS, Status: "delivered", IsFromMe: false,
			SourcePlatform: "signal", SourceID: "1700092800001",
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed %s: %v", m.MessageID, err)
		}
	}

	updated, err := bridge.EditMessage(convoID, "signal:1700092800000", "after")
	if err != nil {
		t.Fatalf("EditMessage(recent) error = %v", err)
	}
	if updated.Body != "after" || !updated.Edited {
		t.Fatalf("updated message = %+v", updated)
	}
	wantParams := map[string]any{
		"account":       "+15551230000",
		"message":       "after",
		"editTimestamp": int64(1700092800000),
		"groupId":       "group-123",
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("group edit daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}

	if _, err := bridge.EditMessage(convoID, "signal:1700010000000", "nope"); !errors.Is(err, ErrEditWindowExpired) {
		t.Fatalf("expired err = %v, want ErrEditWindowExpired", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:local:deadbeef", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("local err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:1700092800001", "nope"); !errors.Is(err, ErrEditNotEditable) {
		t.Fatalf("incoming err = %v, want ErrEditNotEditable", err)
	}
	if _, err := bridge.EditMessage(convoID, "signal:999", "nope"); !errors.Is(err, ErrEditTargetNotFound) {
		t.Fatalf("missing err = %v, want ErrEditTargetNotFound", err)
	}
}

func TestSignalEditPreservationAcrossOutOfOrderAndLateEcho(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	b := &Bridge{
		account:   "+15551230000",
		connected: true,
		store:     store,
		logger:    zerolog.Nop(),
	}

	// 1. Out-of-order incoming edit arrives before original DataMessage.
	if err := b.handleEditMessage("+15551230000", &signalEnvelope{
		Source:    "+15551234567",
		Timestamp: 1700090001000,
		EditMessage: &signalEditMessage{
			TargetSentTimestamp: 1700090000000,
			DataMessage: &signalDataMessage{
				Timestamp: 1700090001000,
				Message:   "edited early",
			},
		},
	}, true); err != nil {
		t.Fatalf("handleEditMessage(early): %v", err)
	}
	if err := b.handleDataMessage("+15551230000", &signalEnvelope{
		Source:    "+15551234567",
		Timestamp: 1700090000000,
		DataMessage: &signalDataMessage{
			Timestamp: 1700090000000,
			Message:   "original early",
		},
	}); err != nil {
		t.Fatalf("handleDataMessage(): %v", err)
	}
	incomingMsgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(incoming): %v", err)
	}
	if len(incomingMsgs) != 1 || incomingMsgs[0].Body != "edited early" || !incomingMsgs[0].Edited {
		t.Fatalf("merged incoming msgs = %+v, want 1 message with edited body and Edited=true", incomingMsgs)
	}

	// 2. Late SentMessage echo after message is already edited must not revert Body.
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700091000000",
		ConversationID: "signal:+15551234567",
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "edited sync",
		TimestampMS:    1700091000000,
		Status:         "sent",
		IsFromMe:       true,
		Edited:         true,
		SourcePlatform: "signal",
		SourceID:       "1700091000000",
	}); err != nil {
		t.Fatalf("seed edited outgoing msg: %v", err)
	}
	if err := b.handleSentMessage("+15551230000", &signalEnvelope{
		Source:    "+15551230000",
		Timestamp: 1700091000000,
		SyncMessage: &signalSyncMessage{
			SentMessage: &signalSentMessage{
				Timestamp:   1700091000000,
				Destination: "+15551234567",
				Message:     "original unedited",
			},
		},
	}, true); err != nil {
		t.Fatalf("handleSentMessage(late echo): %v", err)
	}
	lateEchoGot, err := store.GetMessageByID("signal:1700091000000")
	if err != nil || lateEchoGot == nil || lateEchoGot.Body != "edited sync" || !lateEchoGot.Edited {
		t.Fatalf("after late SentMessage echo = %+v, err=%v; want edited sync / Edited=true", lateEchoGot, err)
	}

	// 3. Out-of-order SentMessage edit arrives before original SentMessage.
	if err := b.handleSentEditMessage("+15551230000", &signalEnvelope{
		Source:    "+15551230000",
		Timestamp: 1700092001000,
		SyncMessage: &signalSyncMessage{
			SentMessage: &signalSentMessage{
				Timestamp:   1700092001000,
				Destination: "+15551234567",
				EditMessage: &signalEditMessage{
					TargetSentTimestamp: 1700092000000,
					DataMessage: &signalDataMessage{
						Timestamp: 1700092001000,
						Message:   "self edited early",
					},
				},
			},
		},
	}, true); err != nil {
		t.Fatalf("handleSentEditMessage(early): %v", err)
	}
	if err := b.handleSentMessage("+15551230000", &signalEnvelope{
		Source:    "+15551230000",
		Timestamp: 1700092000000,
		SyncMessage: &signalSyncMessage{
			SentMessage: &signalSentMessage{
				Timestamp:   1700092000000,
				Destination: "+15551234567",
				Message:     "self original",
			},
		},
	}, true); err != nil {
		t.Fatalf("handleSentMessage(late base): %v", err)
	}
	selfMerged, err := store.GetMessageByID("signal:1700092000000")
	if err != nil || selfMerged == nil || selfMerged.Body != "self edited early" || !selfMerged.Edited {
		t.Fatalf("self merged msg = %+v, err=%v; want self edited early / Edited=true", selfMerged, err)
	}
}

func TestSignalEditTimestampAndFoldedReactionReplyResolution(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const msgTS = int64(1700100000000)
	const signalEditTS = int64(1700100001000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: msgTS,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Set local wall clock AHEAD of Signal's edit timestamp to prove EditMessage uses Signal's timestamp.
	originalNow := now
	defer func() { now = originalNow }()
	now = func() time.Time { return time.UnixMilli(signalEditTS + 60_000) }

	b := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	// 1. Bridge.EditMessage stores Signal's returned timestamp, not local now().
	canonTextID := "signal:1700100000000"
	if err := store.RecordOutgoingMessage(&db.Message{
		MessageID: canonTextID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15551230000",
		Body: "before", TimestampMS: msgTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: "1700100000000",
	}, ""); err != nil {
		t.Fatalf("seed canonTextID: %v", err)
	}

	const photoTS = int64(1700100002000)
	localPhotoID := "signal:local:legacyphoto123"
	canonPhotoID := "signal:1700100002000"
	if _, _, err := store.ReconcileSignalDesktopMessage(&db.Message{
		MessageID: localPhotoID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15551230000",
		Body: "[Photo]", TimestampMS: photoTS, Status: "sent", IsFromMe: true,
		MediaID: "signallocal:legacy", SourcePlatform: "signal", SourceID: "local:legacyphoto123",
	}, true, &db.SignalSyncState{SentAtVerified: true}, nil); err != nil {
		t.Fatalf("seed localPhotoID: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: canonPhotoID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15551230000",
		Body: "[Photo]", TimestampMS: photoTS, Status: "sent", IsFromMe: true,
		MediaID: "v2blob:canon", SourcePlatform: "signal", SourceID: "1700100002000",
	}); err != nil {
		t.Fatalf("seed canonPhotoID: %v", err)
	}

	foldPhoto := func() {
		desktopMsg := &db.Message{
			MessageID: localPhotoID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15551230000",
			Body: "[Photo]", TimestampMS: photoTS, Status: "sent", IsFromMe: true,
			MediaID: "signallocal:legacy", SourcePlatform: "signal", SourceID: "local:legacyphoto123",
		}
		_, _, err := store.ReconcileSignalDesktopMessage(desktopMsg, true, &db.SignalSyncState{SentAtVerified: true}, func(existing, canonical *db.Message, _, _, state *db.SignalSyncState, _ func(string) bool) (bool, string, *db.SignalSyncState) {
			desktopMsg.MessageID = canonical.MessageID
			desktopMsg.SourceID = canonical.SourceID
			desktopMsg.MediaID = canonical.MediaID
			return true, existing.MessageID, state
		})
		if err != nil {
			t.Fatalf("ReconcileSignalDesktopMessage(fold): %v", err)
		}
	}

	foldTriggered := false
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		switch method {
		case "send":
			return json.RawMessage(`{"timestamp":1700100001000,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
		case "sendReaction":
			if !foldTriggered {
				foldTriggered = true
				// Simulate a rescan folding localPhotoID -> canonPhotoID while sendReaction RPC is in flight.
				foldPhoto()
			}
			return json.RawMessage(`{}`), nil
		default:
			return json.RawMessage(`{}`), nil
		}
	})

	if _, err := b.EditMessage(convoID, canonTextID, "after"); err != nil {
		t.Fatalf("EditMessage(): %v", err)
	}
	// Verify stored LiveEditedAtMS == signalEditTS (not now() +60s) via stale/replay ApplySignalEdit check:
	// an edit at signalEditTS + 1 must advance, whereas local now() + 60s would have rejected it.
	if _, err := store.ApplySignalEdit(db.SignalEditParams{
		ConversationID: convoID, TargetTimestamp: msgTS, TargetAuthor: "+15551230000",
		Body: "after-desktop", EditedAtMS: signalEditTS + 1, WindowMS: 1000,
		AddressesMatch: func(a, b string) bool { return a == b },
	}); err != nil {
		t.Fatalf("ApplySignalEdit(signalEditTS+1): %v", err)
	}
	gotAfterEdit, _ := store.GetMessageByID(canonTextID)
	if gotAfterEdit == nil || gotAfterEdit.Body != "after-desktop" {
		t.Fatalf("body after signalEditTS+1 = %+v, want after-desktop (proving LiveEditedAtMS was Signal's timestamp, not local clock)", gotAfterEdit)
	}

	// 2. SendReaction while rescan folds localPhotoID -> canonPhotoID writes reaction to canonPhotoID.
	if err := b.SendReaction(convoID, localPhotoID, "👍", "add"); err != nil {
		t.Fatalf("SendReaction(during fold): %v", err)
	}
	// 3. Subsequent SendReaction referencing the now-deleted localPhotoID also resolves to canonPhotoID.
	if err := b.SendReaction(convoID, localPhotoID, "❤️", "add"); err != nil {
		t.Fatalf("SendReaction(after fold): %v", err)
	}
	canonPhoto, _ := store.GetMessageByID(canonPhotoID)
	if canonPhoto == nil || canonPhoto.Reactions == "" {
		t.Fatalf("canonical photo missing reactions after folded SendReaction: %+v", canonPhoto)
	}

	// 4. Reply opened on folded localPhotoID resolves quote spec to canonPhotoID instead of failing.
	spec, err := b.signalQuoteSpec(localPhotoID, "+15551230000")
	if err != nil {
		t.Fatalf("signalQuoteSpec(folded): %v", err)
	}
	if spec.timestampMS != photoTS || spec.author != "+15551230000" {
		t.Fatalf("signalQuoteSpec(folded) = %+v, want timestampMS=%d author=+15551230000", spec, photoTS)
	}
	held, err := b.holdsLegacyReplyTarget(localPhotoID)
	if err != nil || !held {
		t.Fatalf("holdsLegacyReplyTarget(folded) = (%v, %v), want (true, nil)", held, err)
	}

	// 5. SendReaction during a concurrent DB reaction update preserves the concurrent reaction.
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "sendReaction" {
			if err := store.UpdateSignalMessageReactions(
				canonTextID,
				`[{"emoji":"🎉","count":1,"actors":["+15559990000"]}]`,
				"+15559990000",
				"🎉",
				signalEditTS+50,
			); err != nil {
				t.Fatalf("concurrent UpdateSignalMessageReactions: %v", err)
			}
		}
		return json.RawMessage(`{}`), nil
	})
	if err := b.SendReaction(convoID, canonTextID, "🔥", "add"); err != nil {
		t.Fatalf("SendReaction(concurrent): %v", err)
	}
	canonText, _ := store.GetMessageByID(canonTextID)
	if canonText == nil || !strings.Contains(canonText.Reactions, "🎉") || !strings.Contains(canonText.Reactions, "🔥") {
		t.Fatalf("concurrent reaction lost after SendReaction: %+v", canonText)
	}

	// 6. SendReaction remove stamps Signal's returned timestamp (not local now()) and
	// does not erase a newer reaction added by another device on the same account.
	const reactMsgTS = int64(1700100005000)
	canonReactionID := fmt.Sprintf("signal:%d", reactMsgTS)
	if err := store.RecordOutgoingMessage(&db.Message{
		MessageID: canonReactionID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15551230000",
		Body: "react target", TimestampMS: reactMsgTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", reactMsgTS),
	}, ""); err != nil {
		t.Fatalf("seed canonReactionID: %v", err)
	}
	const olderAddTS = reactMsgTS + 50
	const removeSendTS = reactMsgTS + 200
	const newerAddTS = reactMsgTS + 300
	if err := store.UpdateSignalMessageReactions(canonReactionID, "", "+15551230000", "👍", olderAddTS); err != nil {
		t.Fatalf("seed own 👍 reaction: %v", err)
	}
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "sendReaction" {
			// Another device on the same account adds ❤️ at newerAddTS (> removeSendTS) while remove RPC is in flight.
			if err := store.UpdateSignalMessageReactions(canonReactionID, "", "+15551230000", "❤️", newerAddTS); err != nil {
				t.Fatalf("concurrent newer device reaction: %v", err)
			}
			return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[]}`, removeSendTS)), nil
		}
		return json.RawMessage(`{}`), nil
	})
	if err := b.SendReaction(convoID, canonReactionID, "👍", "remove"); err != nil {
		t.Fatalf("SendReaction(stale remove): %v", err)
	}
	afterStaleRemove, _ := store.GetMessageByID(canonReactionID)
	if afterStaleRemove == nil || !strings.Contains(afterStaleRemove.Reactions, "❤️") {
		t.Fatalf("newer same-account reaction erased by stale remove: %+v", afterStaleRemove)
	}

	// When SendReaction remove completes first, it stores removeSendTS (not local now())
	// so a newer reaction at newer2AddTS (< now()) is not rejected later.
	const remove2SendTS = reactMsgTS + 400
	const newer2AddTS = reactMsgTS + 500
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "sendReaction" {
			return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[]}`, remove2SendTS)), nil
		}
		return json.RawMessage(`{}`), nil
	})
	if err := b.SendReaction(convoID, canonReactionID, "❤️", "remove"); err != nil {
		t.Fatalf("SendReaction(remove2): %v", err)
	}
	stAfterRemove, err := store.GetSignalSyncState(canonReactionID)
	if err != nil {
		t.Fatalf("GetSignalSyncState: %v", err)
	}
	if gotR := stAfterRemove.Reactions["+15551230000"]; gotR.Emoji != "" || gotR.UpdatedAtMS != remove2SendTS {
		t.Fatalf("reaction state after remove = %+v, want empty @ %d", gotR, remove2SendTS)
	}
	if err := store.UpdateSignalMessageReactions(canonReactionID, "", "+15551230000", "😂", newer2AddTS); err != nil {
		t.Fatalf("apply newer reaction after remove2: %v", err)
	}
	afterNewer2, _ := store.GetMessageByID(canonReactionID)
	if afterNewer2 == nil || !strings.Contains(afterNewer2.Reactions, "😂") {
		t.Fatalf("newer reaction after remove2 not stored: %+v", afterNewer2)
	}

	// 6. Delayed web EditMessage does not clobber newer linked-device edit C that landed mid-RPC.
	const raceTS = int64(1700100020000)
	const raceEditTSB = raceTS + 500
	const raceEditTSC = raceTS + 1000
	raceCanonID := fmt.Sprintf("signal:%d", raceTS)
	if err := store.RecordOutgoingMessage(&db.Message{
		MessageID: raceCanonID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15551230000",
		Body: "A", TimestampMS: raceTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", raceTS),
	}, ""); err != nil {
		t.Fatalf("seed raceCanonID: %v", err)
	}
	installDaemonCallForTest(b, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method == "send" {
			if _, err := store.ApplySignalEdit(db.SignalEditParams{
				ConversationID: convoID, TargetTimestamp: raceTS, TargetAuthor: "+15551230000",
				Body: "C", EditedAtMS: raceEditTSC, WindowMS: 1000,
				AddressesMatch: func(a, b string) bool { return a == b },
			}); err != nil {
				t.Fatalf("concurrent linked edit C: %v", err)
			}
			return json.RawMessage(fmt.Sprintf(`{"timestamp":%d,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`, raceEditTSB)), nil
		}
		return json.RawMessage(`{}`), nil
	})
	editedResp, err := b.EditMessage(convoID, raceCanonID, "B")
	if err != nil {
		t.Fatalf("EditMessage(delayed B): %v", err)
	}
	if editedResp == nil || editedResp.Body != "C" {
		t.Fatalf("EditMessage(delayed B) returned %+v, want newer body C", editedResp)
	}
	gotRace, _ := store.GetMessageByID(raceCanonID)
	if gotRace == nil || gotRace.Body != "C" {
		t.Fatalf("stored row after delayed B = %+v, want C", gotRace)
	}

	// 7. Equal-ts live edit sets MentionsMe and replaces dead signallocal: ref with signalatt:.
	const eqGroupID = "signal-group:eq-repair-group"
	const eqTS = int64(1700100030000)
	const eqEditTS = eqTS + 500
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: eqGroupID, Name: "Group", IsGroup: true, LastMessageTS: eqTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(group): %v", err)
	}
	eqMsgID := fmt.Sprintf("signal:%d", eqTS)
	if _, _, err := store.ReconcileSignalDesktopMessage(&db.Message{
		MessageID: eqMsgID, ConversationID: eqGroupID, SenderName: "Peer", SenderNumber: "+15551234567",
		Body: "hello @me", TimestampMS: eqTS, Status: "received", Edited: true,
		MediaID: encodeSignalLocalAttachmentRef(filepath.Join(t.TempDir(), "deleted.jpg")), MimeType: "image/jpeg",
		SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", eqTS),
	}, true, &db.SignalSyncState{
		EditCount: 1, LiveEditedAtMS: eqEditTS, SentAtVerified: true, BodySynthesizedKnown: true,
	}, nil); err != nil {
		t.Fatalf("seed eqMsgID: %v", err)
	}
	if err := b.applySignalEdit(eqGroupID, eqTS, "+15551234567", &signalDataMessage{
		Timestamp: eqEditTS,
		Message:   "hello @me",
		Mentions:  []signalMention{{Number: "+15551230000"}},
		Attachments: []signalAttachment{{
			ID:          "att-eq-live",
			ContentType: "image/png",
		}},
	}, "+15551230000", eqEditTS); err != nil {
		t.Fatalf("applySignalEdit(equal ts repair): %v", err)
	}
	gotEq, _ := store.GetMessageByID(eqMsgID)
	if gotEq == nil || !gotEq.MentionsMe || gotEq.MediaID != "signalatt:att-eq-live" || gotEq.MimeType != "image/png" {
		t.Fatalf("after equal-ts applySignalEdit = %+v, want MentionsMe=true MediaID=signalatt:att-eq-live", gotEq)
	}
}
