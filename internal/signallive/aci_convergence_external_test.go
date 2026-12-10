package signallive_test

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/messaging"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSignalACICaptureDecoderConvergesWithLegacy(t *testing.T) {
	const (
		account        = "+15551230000"
		aci            = "9f4b50e3-ebf2-413c-a856-161756a6161a"
		resolvedSource = "+15551234567"
		timestamp      = int64(1_700_000_000_123)
	)
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.sqlite3"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Store.Close(): %v", err)
		}
	})

	line := []byte(`{"account":"+15551230000","envelope":{"sourceName":"Taylor","sourceServiceId":"9f4b50e3-ebf2-413c-a856-161756a6161a","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"hi from service id"}}}`)
	captured, processed, err := signallive.CaptureAndProcessReceiveLineForTest(
		store,
		t.TempDir(),
		map[string]string{aci: resolvedSource},
		account,
		line,
	)
	if err != nil || !processed {
		t.Fatalf("capture + legacy receive = (%+v, %v, %v), want processed", captured, processed, err)
	}
	if captured.ResolvedSource != resolvedSource || captured.ResolvedDestination != "" ||
		!bytes.Equal(captured.Line, line) {
		t.Fatalf("captured ingress = %+v, want byte-identical line resolved to %q", captured, resolvedSource)
	}

	record, ephemeral, err := ingest.BuildSignalIngress(
		"signal-primary",
		1,
		captured.Account,
		captured.Line,
		captured.ResolvedSource,
		captured.ResolvedDestination,
		time.UnixMilli(timestamp),
	)
	if err != nil || record == nil || ephemeral != nil {
		t.Fatalf("BuildSignalIngress() = (%+v, %+v, %v), want durable", record, ephemeral, err)
	}
	events, err := ingest.NewSignalDecoder().Decode(context.Background(), *record)
	if err != nil {
		t.Fatalf("Decode(): %v", err)
	}
	if len(events) != 1 || events[0].Message == nil {
		t.Fatalf("Decode() = %+v, want one message", events)
	}

	legacyMessages, err := store.GetMessagesByConversation("signal:"+resolvedSource, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(legacyMessages) != 1 {
		t.Fatalf("legacy messages = %+v, want one", legacyMessages)
	}
	legacy := legacyMessages[0]
	decoded := events[0].Message
	if !bytes.Equal([]byte(decoded.RemoteConversationID), []byte(legacy.ConversationID)) {
		t.Fatalf("decoder conversation %q != legacy conversation %q", decoded.RemoteConversationID, legacy.ConversationID)
	}
	if !bytes.Equal([]byte(decoded.RemoteMessageID), []byte(legacy.SourceID)) {
		t.Fatalf("decoder message id %q != legacy SourceID %q", decoded.RemoteMessageID, legacy.SourceID)
	}
	wantSourceID := v2keys.SignalIncomingSourceID("signal:"+resolvedSource, resolvedSource, timestamp)
	if legacy.ConversationID != "signal:+15551234567" || legacy.SourceID != wantSourceID {
		t.Fatalf("legacy keys = (%q, %q), want resolved conversation and sha1 %q", legacy.ConversationID, legacy.SourceID, wantSourceID)
	}
}

func TestSignalCaptureReplayDedupeSurvivesContactResolutionDrift(t *testing.T) {
	const (
		accountID = "signal-primary"
		account   = "+15551230000"
		aci       = "9f4b50e3-ebf2-413c-a856-161756a6161a"
	)
	legacy, err := db.New(filepath.Join(t.TempDir(), "legacy.sqlite3"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() {
		if err := legacy.Close(); err != nil {
			t.Errorf("legacy.Close(): %v", err)
		}
	})
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := v2Store.Close(); err != nil {
			t.Errorf("v2 Store.Close(): %v", err)
		}
	})
	now := time.UnixMilli(1_700_000_000_123)
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID:   accountID,
		BridgeKey:   "signal_cli",
		DisplayName: "Signal",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: now.UnixMilli(),
		UpdatedAtMS: now.UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	messages, err := sqlite.NewMessageRepository(v2Store, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	reactions, err := sqlite.NewReactionRepository(v2Store, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewReactionRepository(): %v", err)
	}
	counters := &ingest.Counters{}
	worker, err := ingest.NewWorker(ingest.WorkerConfig{
		Store:     v2Store,
		Messages:  messages,
		Reactions: reactions,
		Counters:  counters,
	})
	if err != nil {
		t.Fatalf("NewWorker(): %v", err)
	}
	nextID := 0
	sink, err := ingest.NewSink(ingest.SinkConfig{
		Messages: messages,
		Worker:   worker,
		Counters: counters,
		IDs: messaging.IDSourceFunc(func() (string, error) {
			nextID++
			return fmt.Sprintf("signal-drift-%d", nextID), nil
		}),
	})
	if err != nil {
		t.Fatalf("NewSink(): %v", err)
	}

	line := []byte(`{"account":"+15551230000","envelope":{"sourceServiceId":"9f4b50e3-ebf2-413c-a856-161756a6161a","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"same raw replay"}}}`)
	contacts := map[string]string{aci: "+15551234567"}
	for index, resolved := range []string{"+15551234567", "+15557654321"} {
		contacts[aci] = resolved
		captured, processed, err := signallive.CaptureAndProcessReceiveLineForTest(
			legacy,
			t.TempDir(),
			contacts,
			account,
			line,
		)
		if err != nil || !processed {
			t.Fatalf("capture[%d] = (%+v, %v, %v), want processed", index, captured, processed, err)
		}
		if captured.ResolvedSource != resolved || !bytes.Equal(captured.Line, line) {
			t.Fatalf("capture[%d] = %+v, want same raw line resolved to %q", index, captured, resolved)
		}
		record, ephemeral, err := ingest.BuildSignalIngress(
			accountID,
			1,
			captured.Account,
			captured.Line,
			captured.ResolvedSource,
			captured.ResolvedDestination,
			now,
		)
		if err != nil || record == nil || ephemeral != nil {
			t.Fatalf("BuildSignalIngress[%d] = (%+v, %+v, %v), want durable", index, record, ephemeral, err)
		}
		if err := sink.AppendIngress(context.Background(), *record); err != nil {
			t.Fatalf("AppendIngress[%d]: %v", index, err)
		}
	}

	inbox, err := messages.Unprocessed(context.Background())
	if err != nil {
		t.Fatalf("Unprocessed(): %v", err)
	}
	if len(inbox) != 1 {
		t.Fatalf("inbox rows = %d, want one raw-keyed replay row", len(inbox))
	}
	if snapshot := counters.Snapshot(accountID); snapshot.Appended != 1 || snapshot.Deduped != 1 {
		t.Fatalf("capture drift counters = %+v, want one append and one dedupe", snapshot)
	}
}

func TestSignalSyncedSentMessageDoesNotCollideAcrossConversationsAtSameMS(t *testing.T) {
	const (
		account = "+15551230000"
		conv1   = "signal:+15550000001"
		conv2   = "signal:+15550000002"
		sameMS  = int64(1_700_000_005_000)
		sameID  = "signal:1700000005000"
	)
	store, err := db.New(filepath.Join(t.TempDir(), "legacy.sqlite3"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Store.Close(): %v", err)
		}
	})

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conv1,
		Name:           "Peer One",
		LastMessageTS:  sameMS,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(conv1): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      sameID,
		ConversationID: conv1,
		SenderName:     "Me",
		SenderNumber:   account,
		Body:           "first thread message",
		TimestampMS:    sameMS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000005000",
	}); err != nil {
		t.Fatalf("seed conv1 message: %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conv2,
		Name:           "Peer Two",
		LastMessageTS:  1000,
		Tab:            db.TabArchive,
		ArchivedTS:     1000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(conv2): %v", err)
	}

	line := []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551230000","timestamp":1700000005000,"syncMessage":{"sentMessage":{"timestamp":1700000005000,"destinationNumber":"+15550000002","message":"second thread send"}}}}`)
	_, processed, err := signallive.CaptureAndProcessReceiveLineForTest(store, t.TempDir(), nil, account, line)
	if err != nil || !processed {
		t.Fatalf("CaptureAndProcessReceiveLineForTest = (%v, %v), want processed without error", processed, err)
	}

	conv1Msg, err := store.GetMessageByID(sameID)
	if err != nil || conv1Msg == nil {
		t.Fatalf("GetMessageByID(conv1): %+v, %v", conv1Msg, err)
	}
	if conv1Msg.ConversationID != conv1 || conv1Msg.Body != "first thread message" {
		t.Fatalf("conv1 message mutated to %+v", conv1Msg)
	}
	conv2Msgs, err := store.GetMessagesByConversation(conv2, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(conv2): %v", err)
	}
	if len(conv2Msgs) != 1 || conv2Msgs[0].Body != "second thread send" {
		t.Fatalf("conv2 messages = %+v, want 1 newly synced message", conv2Msgs)
	}
	conv2Row, err := store.GetConversation(conv2)
	if err != nil || conv2Row == nil || conv2Row.Tab != db.TabInbox {
		t.Fatalf("conv2 = %+v, %v; want unarchived to TabInbox", conv2Row, err)
	}
}
