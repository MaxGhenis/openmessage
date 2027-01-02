package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSendReadReceiptRequestContextBatchesBySenderForDirectAndGroup(t *testing.T) {
	const (
		account   = "+15551230000"
		groupConv = "signal-group:4E8CCQ1ArzxJpbH53gUdo7SyJ/3d7wXnjOW/nTUdqDw="
		senderA   = "+15551110001"
		senderB   = "+15551110002"
	)

	var calls []map[string]any
	bridge := &Bridge{
		account:      account,
		connected:    true,
		logger:       zerolog.Nop(),
		contactByACI: map[string]string{},
	}
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method != "sendReceipt" {
			t.Fatalf("RPC method = %q, want sendReceipt", method)
		}
		calls = append(calls, params)
		return json.RawMessage(`{}`), nil
	})

	idA1 := v2keys.SignalIncomingSourceID(groupConv, senderA, 1700000001000)
	idA2 := v2keys.SignalIncomingSourceID(groupConv, senderA, 1700000002000)
	idB1 := v2keys.SignalIncomingSourceID(groupConv, senderB, 1700000003000)

	err := bridge.SendReadReceiptRequestContext(context.Background(), groupConv, []ReadReceiptTarget{
		{RemoteID: idA1, AuthorID: senderA, SentAt: time.UnixMilli(1700000001000)},
		{RemoteID: idA2, AuthorID: senderA, SentAt: time.UnixMilli(1700000002000)},
		{RemoteID: idB1, AuthorID: senderB, SentAt: time.UnixMilli(1700000003000)},
		{RemoteID: "outgoing-1", Outgoing: true, SentAt: time.UnixMilli(1700000004000)},
	})
	if err != nil {
		t.Fatalf("SendReadReceiptRequestContext() error = %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("sendReceipt calls = %d, want 2", len(calls))
	}
	if calls[0]["recipient"] != senderA || !reflect.DeepEqual(calls[0]["targetTimestamp"], []int64{1700000001000, 1700000002000}) {
		t.Fatalf("first batch = %+v", calls[0])
	}
	if calls[1]["recipient"] != senderB || !reflect.DeepEqual(calls[1]["targetTimestamp"], []int64{1700000003000}) {
		t.Fatalf("second batch = %+v", calls[1])
	}
	if calls[0]["type"] != "read" || calls[0]["account"] != account {
		t.Fatalf("unexpected receipt params = %+v", calls[0])
	}
}

func TestSendReadReceiptRequestContextRejectsDesktopImportsWithoutSentTimestamp(t *testing.T) {
	const directConv = "signal:+15551110001"
	called := false
	bridge := &Bridge{
		account:      "+15551230000",
		connected:    true,
		logger:       zerolog.Nop(),
		contactByACI: map[string]string{},
	}
	installDaemonCallForTest(bridge, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
		called = true
		return json.RawMessage(`{}`), nil
	})

	receivedID := v2keys.SignalReceivedSourceID(directConv, "+15551110001", 1700000001000)
	err := bridge.SendReadReceiptRequestContext(context.Background(), directConv, []ReadReceiptTarget{
		{RemoteID: receivedID, AuthorID: "+15551110001", SentAt: time.UnixMilli(1700000001000)},
	})
	if !errors.Is(err, ErrReadReceiptTargetUnsupported) {
		t.Fatalf("err = %v, want ErrReadReceiptTargetUnsupported", err)
	}
	if called {
		t.Fatal("daemon sendReceipt was called for unsupported received: desktop import")
	}
}

func TestSendReadReceiptRequestContextEdgeCases(t *testing.T) {
	const directConv = "signal:+15551110001"
	const sender = "+15551110001"

	t.Run("direct empty author falls back to conversation target", func(t *testing.T) {
		var got map[string]any
		b := &Bridge{account: "+15551230000", connected: true, logger: zerolog.Nop(), contactByACI: map[string]string{}}
		installDaemonCallForTest(b, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
			got = params
			return json.RawMessage(`{}`), nil
		})
		validID := v2keys.SignalIncomingSourceID(directConv, sender, 1700000001000)
		receivedID := v2keys.SignalReceivedSourceID(directConv, sender, 1700000002000)
		// Mixed valid + unsupported desktop import still sends the valid receipt and returns nil.
		err := b.SendReadReceiptRequestContext(context.Background(), directConv, []ReadReceiptTarget{
			{RemoteID: validID, AuthorID: "", SentAt: time.UnixMilli(1700000001000)},
			{RemoteID: receivedID, AuthorID: "", SentAt: time.UnixMilli(1700000002000)},
		})
		if err != nil {
			t.Fatalf("SendReadReceiptRequestContext() error = %v", err)
		}
		if got["recipient"] != sender || !reflect.DeepEqual(got["targetTimestamp"], []int64{1700000001000}) {
			t.Fatalf("params = %+v, want recipient=%q targetTimestamp=[1700000001000]", got, sender)
		}
	})

	t.Run("cancelled context aborts before daemon call", func(t *testing.T) {
		called := false
		b := &Bridge{account: "+15551230000", connected: true, logger: zerolog.Nop(), contactByACI: map[string]string{}}
		installDaemonCallForTest(b, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
			called = true
			return json.RawMessage(`{}`), nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := b.SendReadReceiptRequestContext(ctx, directConv, []ReadReceiptTarget{
			{RemoteID: v2keys.SignalIncomingSourceID(directConv, sender, 1700000001000), AuthorID: sender, SentAt: time.UnixMilli(1700000001000)},
		})
		if !IsSendNotDispatchedError(err) || !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Fatalf("err = %v, want IsSendNotDispatchedError with context canceled", err)
		}
		if called {
			t.Fatal("daemon sendReceipt called on cancelled context")
		}
	})

	t.Run("daemon error propagates", func(t *testing.T) {
		wantErr := errors.New("rpc timeout")
		b := &Bridge{account: "+15551230000", connected: true, logger: zerolog.Nop(), contactByACI: map[string]string{}}
		installDaemonCallForTest(b, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
			return nil, wantErr
		})
		err := b.SendReadReceiptRequestContext(context.Background(), directConv, []ReadReceiptTarget{
			{RemoteID: v2keys.SignalIncomingSourceID(directConv, sender, 1700000001000), AuthorID: sender, SentAt: time.UnixMilli(1700000001000)},
		})
		if !IsCommandError(err) || !strings.Contains(err.Error(), "rpc timeout") {
			t.Fatalf("err = %v, want IsCommandError with rpc timeout", err)
		}
	})
}

func TestSendReadReceiptWithDaemonRequiresCurrentDaemon(t *testing.T) {
	const (
		account    = "+15551230000"
		directConv = "signal:+15551110001"
		sender     = "+15551110001"
	)
	var firstCalls, secondCalls int
	firstDaemon := newRPCFuncDaemon(func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
		firstCalls++
		return json.RawMessage(`{}`), nil
	})
	secondDaemon := newRPCFuncDaemon(func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
		secondCalls++
		return json.RawMessage(`{}`), nil
	})

	b := &Bridge{
		account:      account,
		connected:    true,
		daemon:       firstDaemon,
		logger:       zerolog.Nop(),
		contactByACI: map[string]string{},
	}
	target := []ReadReceiptTarget{{
		RemoteID: v2keys.SignalIncomingSourceID(directConv, sender, 1700000001000),
		AuthorID: sender,
		SentAt:   time.UnixMilli(1700000001000),
	}}

	if err := b.SendReadReceiptWithDaemon(context.Background(), firstDaemon, directConv, target); err != nil {
		t.Fatalf("SendReadReceiptWithDaemon(current) error = %v", err)
	}
	if firstCalls != 1 {
		t.Fatalf("firstCalls = %d, want 1", firstCalls)
	}

	// Disconnected on the same daemon returns IsSendNotDispatchedError without calling daemon.
	b.connected = false
	err := b.SendReadReceiptWithDaemon(context.Background(), firstDaemon, directConv, target)
	if !IsSendNotDispatchedError(err) {
		t.Fatalf("SendReadReceiptWithDaemon(disconnected) error = %v, want IsSendNotDispatchedError", err)
	}

	// Swapping to a new daemon must reject the old daemon with ErrReadReceiptClientChanged.
	b.connected = true
	b.daemon = secondDaemon
	err = b.SendReadReceiptWithDaemon(context.Background(), firstDaemon, directConv, target)
	if !errors.Is(err, ErrReadReceiptClientChanged) {
		t.Fatalf("SendReadReceiptWithDaemon(stale) error = %v, want ErrReadReceiptClientChanged", err)
	}
	if firstCalls != 1 || secondCalls != 0 {
		t.Fatalf("calls = (%d, %d), want (1, 0)", firstCalls, secondCalls)
	}
}

func TestHandleDaemonReceiveBatchRecordsReadReceiptCandidateOnlyForLiveText(t *testing.T) {
	store, err := db.New(t.TempDir() + "/signal.db")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	daemon := newRPCFuncDaemon(func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	var candidates []bridge.ReadReceiptCandidate
	b := &Bridge{
		store:        store,
		configDir:    t.TempDir(),
		account:      "+15551230000",
		connected:    true,
		daemon:       daemon,
		logger:       zerolog.Nop(),
		contactByACI: map[string]string{},
		groupNames:   map[string]string{},
		callbacks: Callbacks{
			OnReadReceiptCandidate: func(c bridge.ReadReceiptCandidate) {
				candidates = append(candidates, c)
			},
		},
	}

	textLine := []byte(`{"account":"+15551230000","envelope":{"source":"+15551110001","sourceNumber":"+15551110001","timestamp":1700000001000,"dataMessage":{"timestamp":1700000001000,"message":"hello signal"}}}`)
	captionLine := []byte(`{"account":"+15551230000","envelope":{"source":"+15551110001","sourceNumber":"+15551110001","timestamp":1700000002000,"dataMessage":{"timestamp":1700000002000,"message":"captioned","attachments":[{"id":"att1","contentType":"image/png"}]}}}`)
	photoOnlyLine := []byte(`{"account":"+15551230000","envelope":{"source":"+15551110001","sourceNumber":"+15551110001","timestamp":1700000003000,"dataMessage":{"timestamp":1700000003000,"attachments":[{"id":"att2","contentType":"image/png"}]}}}`)

	if err := b.handleDaemonReceiveBatch("+15551230000", []daemonReceiveNotification{
		{Line: textLine},
		{Line: captionLine},
		{Line: photoOnlyLine},
	}); err != nil {
		t.Fatalf("handleDaemonReceiveBatch(): %v", err)
	}
	// Replay/WAL path (processReceiveLineWithFailures) must add nothing.
	walLine := []byte(`{"account":"+15551230000","envelope":{"source":"+15551110001","sourceNumber":"+15551110001","timestamp":1700000004000,"dataMessage":{"timestamp":1700000004000,"message":"from wal"}}}`)
	if _, err := b.processReceiveLineWithFailures("+15551230000", walLine, true, nil); err != nil {
		t.Fatalf("processReceiveLineWithFailures(): %v", err)
	}

	if len(candidates) != 2 {
		t.Fatalf("candidates = %+v, want 2 (live text + captioned)", candidates)
	}
	for i, c := range candidates {
		if c.Platform != "signal" || c.Client != daemon {
			t.Fatalf("candidate[%d] = %+v, want signal pinned to daemon", i, c)
		}
	}
}

func TestSendReadReceiptWithDaemonUsesCachedContactsWithoutRefreshing(t *testing.T) {
	const (
		account    = "+15551230000"
		cachedACI  = "11111111-1111-1111-1111-111111111111"
		cachedE164 = "+15551110001"
		unknownACI = "22222222-2222-2222-2222-222222222222"
	)

	var recipients []string
	var listContactsCalls int
	daemon := newRPCFuncDaemon(func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		switch method {
		case "listContacts":
			listContactsCalls++
			return json.RawMessage(`[{"number":"+15559998888","uuid":"` + unknownACI + `"}]`), nil
		case "sendReceipt":
			if recipient, _ := params["recipient"].(string); recipient != "" {
				recipients = append(recipients, recipient)
			}
			return json.RawMessage(`{}`), nil
		default:
			t.Fatalf("unexpected RPC method %q", method)
			return nil, nil
		}
	})

	b := &Bridge{
		account:   account,
		connected: true,
		daemon:    daemon,
		logger:    zerolog.Nop(),
		contactByACI: map[string]string{
			cachedACI: cachedE164,
		},
	}

	if err := b.SendReadReceiptWithDaemon(context.Background(), daemon, "signal:"+cachedACI, []ReadReceiptTarget{{
		RemoteID: v2keys.SignalIncomingSourceID("signal:"+cachedACI, cachedACI, 1700000001000),
		AuthorID: cachedACI,
		SentAt:   time.UnixMilli(1700000001000),
	}}); err != nil {
		t.Fatalf("SendReadReceiptWithDaemon(cachedACI) error = %v", err)
	}
	if err := b.SendReadReceiptWithDaemon(context.Background(), daemon, "signal:"+unknownACI, []ReadReceiptTarget{{
		RemoteID: v2keys.SignalIncomingSourceID("signal:"+unknownACI, unknownACI, 1700000002000),
		AuthorID: unknownACI,
		SentAt:   time.UnixMilli(1700000002000),
	}}); err != nil {
		t.Fatalf("SendReadReceiptWithDaemon(unknownACI) error = %v", err)
	}

	if listContactsCalls != 0 {
		t.Fatalf("listContactsCalls = %d, want 0 (read receipts must not refresh contacts after permission check)", listContactsCalls)
	}
	if !reflect.DeepEqual(recipients, []string{cachedE164, unknownACI}) {
		t.Fatalf("recipients = %v, want [%s %s]", recipients, cachedE164, unknownACI)
	}
}
