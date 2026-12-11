package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSendReadReceiptRequestDirectAndGroupBatching(t *testing.T) {
	const (
		account   = "+15550000001"
		peerA     = "+15551112222"
		peerBACI  = "b2b98e48-2222-4000-a000-000000000002"
		peerBNum  = "+15553334444"
		groupConv = "signal-group:group-xyz"
	)

	directA1 := v2keys.SignalIncomingSourceID("signal:"+peerA, peerA, 1700000000100)
	directA2 := v2keys.SignalIncomingSourceID("signal:"+peerA, peerA, 1700000000200)
	groupA := v2keys.SignalIncomingSourceID(groupConv, peerA, 1700000000300)
	groupB := v2keys.SignalIncomingSourceID(groupConv, peerBACI, 1700000000400)
	received := v2keys.SignalReceivedSourceID("signal:"+peerA, peerA, 1700000000500)

	t.Run("1:1 batches deduplicated timestamps and resolves missing author from conversation", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		type rpcCall struct {
			method string
			params map[string]any
		}
		var calls []rpcCall
		installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			calls = append(calls, rpcCall{method: method, params: maps.Clone(params)})
			return nil, nil
		})

		err := bridge.SendReadReceiptRequest("signal:"+peerA, []ReadReceiptTarget{
			{RemoteID: "signal:" + directA1, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: directA1, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)}, // duplicate ts
			{RemoteID: directA2, AuthorID: peerA, SentAt: time.UnixMilli(1700000000200)},
			{RemoteID: "1700000000250", Outgoing: true, SentAt: time.UnixMilli(1700000000250)}, // outgoing skipped
		})
		if err != nil {
			t.Fatalf("SendReadReceiptRequest() err = %v", err)
		}
		want := []rpcCall{
			{
				method: "sendReceipt",
				params: map[string]any{
					"account":         account,
					"recipient":       peerA,
					"targetTimestamp": []int64{1700000000100, 1700000000200},
					"type":            "read",
				},
			},
		}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("calls = %#v, want %#v", calls, want)
		}
	})

	t.Run("group sends per-sender receipts in first-seen order and resolves ACIs", func(t *testing.T) {
		bridge := &Bridge{
			account:      account,
			connected:    true,
			configDir:    t.TempDir(),
			logger:       zerolog.Nop(),
			contactByACI: map[string]string{peerBACI: peerBNum},
		}
		type rpcCall struct {
			method string
			params map[string]any
		}
		var calls []rpcCall
		installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			calls = append(calls, rpcCall{method: method, params: maps.Clone(params)})
			return nil, nil
		})

		err := bridge.SendReadReceiptRequest(groupConv, []ReadReceiptTarget{
			{RemoteID: groupA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000300)},
			{RemoteID: groupB, AuthorID: peerBACI, SentAt: time.UnixMilli(1700000000400)},
		})
		if err != nil {
			t.Fatalf("SendReadReceiptRequest(group) err = %v", err)
		}
		want := []rpcCall{
			{
				method: "sendReceipt",
				params: map[string]any{
					"account":         account,
					"recipient":       peerA,
					"targetTimestamp": []int64{1700000000300},
					"type":            "read",
				},
			},
			{
				method: "sendReceipt",
				params: map[string]any{
					"account":         account,
					"recipient":       peerBNum,
					"targetTimestamp": []int64{1700000000400},
					"type":            "read",
				},
			},
		}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("calls = %#v, want %#v", calls, want)
		}
	})

	t.Run("received-time import without sent timestamp is rejected before running signal-cli", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		called := false
		installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
			called = true
			return nil, nil
		})

		err := bridge.SendReadReceiptRequest("signal:"+peerA, []ReadReceiptTarget{
			{RemoteID: received, AuthorID: peerA, SentAt: time.UnixMilli(1700000000500)},
		})
		if !errors.Is(err, ErrReadReceiptTargetUnsupported) {
			t.Fatalf("err = %v, want ErrReadReceiptTargetUnsupported", err)
		}
		if called {
			t.Fatal("signal-cli was called for unsupported target")
		}
	})

	t.Run("outgoing-only request is a clean no-op", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		called := false
		installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
			called = true
			return nil, nil
		})

		err := bridge.SendReadReceiptRequest("signal:"+peerA, []ReadReceiptTarget{
			{RemoteID: "1700000000600", Outgoing: true, SentAt: time.UnixMilli(1700000000600)},
		})
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if called {
			t.Fatal("signal-cli was called for outgoing-only target")
		}
	})

	t.Run("disconnected bridge refuses without invoking signal-cli", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: false, configDir: t.TempDir(), logger: zerolog.Nop()}
		called := false
		installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
			called = true
			return nil, nil
		})

		err := bridge.SendReadReceiptRequest("signal:"+peerA, []ReadReceiptTarget{
			{RemoteID: directA1, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
		})
		if err == nil {
			t.Fatal("expected disconnected error, got nil")
		}
		if called {
			t.Fatal("signal-cli was called while Signal bridge is disconnected")
		}
	})

	t.Run("mixed valid and unsupported dispatches valid and returns PartialReadReceiptUnsupportedError", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		calls := 0
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
			calls++
			return nil, nil
		})

		err := bridge.SendReadReceiptRequest(groupConv, []ReadReceiptTarget{
			{RemoteID: groupA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000300)},
			{RemoteID: received, AuthorID: peerA, SentAt: time.UnixMilli(1700000000500)},
		})
		if !errors.Is(err, ErrReadReceiptTargetUnsupported) || !IsPartialReadReceiptUnsupported(err) {
			t.Fatalf("err = %v, want IsPartialReadReceiptUnsupported wrapping ErrReadReceiptTargetUnsupported", err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1 valid batch dispatched", calls)
		}
	})
}

func TestHandleSyncReadMessagesReconcilesUnreadAndCursor(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const convID = "signal:+15551112222"
	srcID := v2keys.SignalIncomingSourceID(convID, "+15551112222", 1700000000100)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convID,
		SourcePlatform: "signal",
		UnreadCount:    1,
		LastMessageTS:  1700000000100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:" + srcID,
		SourceID:       srcID,
		ConversationID: convID,
		SenderNumber:   "+15551112222",
		TimestampMS:    1700000000100,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatal(err)
	}

	changed := false
	bridge := &Bridge{
		store:  store,
		logger: zerolog.Nop(),
		callbacks: Callbacks{
			OnConversationsChange: func() { changed = true },
		},
	}
	bridge.handleSyncReadMessages("+15550000001", []signalSyncReadMessage{
		{SenderNumber: "+15551112222", Timestamp: 1700000000100},
	})
	if !changed {
		t.Fatal("expected OnConversationsChange on sync readMessages")
	}
	convo, _ := store.GetConversation(convID)
	if convo.UnreadCount != 0 {
		t.Fatalf("UnreadCount after sync readMessages = %d, want 0", convo.UnreadCount)
	}
	cursor, _ := store.GetReadReceiptCursor(convID)
	if cursor == nil || cursor.LastMessageTS != 1700000000100 {
		t.Fatalf("cursor after sync readMessages = %+v, want LastMessageTS=1700000000100", cursor)
	}
}

func TestSendReadReceiptRequestContextCancellationPreservesDispatchCertainty(t *testing.T) {
	const (
		account   = "+15550000001"
		peerA     = "+15551112222"
		peerB     = "+15553334444"
		groupConv = "signal-group:group-ctx"
	)
	idA := v2keys.SignalIncomingSourceID(groupConv, peerA, 1700000000100)
	idB := v2keys.SignalIncomingSourceID(groupConv, peerB, 1700000000200)

	t.Run("canceled before first batch stays not_dispatched", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		called := false
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
			called = true
			return nil, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := bridge.SendReadReceiptRequestContext(ctx, groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
		})
		if err == nil || !IsSendNotDispatchedError(err) || called {
			t.Fatalf("err = %v, called=%v; want IsSendNotDispatchedError with 0 CLI calls", err, called)
		}
	})

	t.Run("canceled after first batch stays uncertain CommandError", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
			calls++
			cancel()
			return nil, nil
		})

		err := bridge.SendReadReceiptRequestContext(ctx, groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: idB, AuthorID: peerB, SentAt: time.UnixMilli(1700000000200)},
		})
		if err == nil || !IsCommandError(err) || IsSendNotDispatchedError(err) || calls != 1 {
			t.Fatalf("err = %v, calls=%d; want uncertain CommandError (!IsSendNotDispatchedError) with 1 call", err, calls)
		}
	})
}

func TestSendReadReceiptGroupContinuesPastPermanentRecipientError(t *testing.T) {
	const (
		account   = "+15550000001"
		peerA     = "+15551112222"
		peerB     = "+15553334444"
		groupConv = "signal-group:group-unreg"
	)
	idA := v2keys.SignalIncomingSourceID(groupConv, peerA, 1700000000100)
	idB := v2keys.SignalIncomingSourceID(groupConv, peerB, 1700000000200)

	t.Run("continues to remaining group recipients and surfaces partial unsupported", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		var attempted []string
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
			recip, _ := params["recipient"].(string)
			attempted = append(attempted, recip)
			if recip == peerA {
				return nil, newDaemonRPCError("User "+peerA+" is not registered.", nil)
			}
			return nil, nil
		})

		err := bridge.SendReadReceiptRequestContext(context.Background(), groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: idB, AuthorID: peerB, SentAt: time.UnixMilli(1700000000200)},
		})
		if !slices.Equal(attempted, []string{peerA, peerB}) {
			t.Fatalf("attempted recipients = %v, want [%s %s]", attempted, peerA, peerB)
		}
		if !IsPartialReadReceiptUnsupported(err) || !errors.Is(err, ErrReadReceiptTargetUnsupported) {
			t.Fatalf("err = %v, want PartialReadReceiptUnsupportedError", err)
		}
		var partial *PartialReadReceiptUnsupportedError
		if !errors.As(err, &partial) || !slices.Equal(partial.UnsupportedReadTargetIDs(), []string{idA}) {
			t.Fatalf("UnsupportedReadTargetIDs = %+v, want [%s]", partial, idA)
		}
	})

	t.Run("all batches permanently failing returns command error without partial unsupported", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
			recip, _ := params["recipient"].(string)
			return nil, newDaemonRPCError("User "+recip+" is not registered.", nil)
		})

		err := bridge.SendReadReceiptRequestContext(context.Background(), groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: idB, AuthorID: peerB, SentAt: time.UnixMilli(1700000000200)},
		})
		if err == nil || IsPartialReadReceiptUnsupported(err) || !IsPermanentRecipientError(err) {
			t.Fatalf("err = %v, want non-partial permanent recipient error", err)
		}
	})

	t.Run("permanent failure on batch 0 plus pre-dispatch cancel preserves UnsupportedIDs with NotDispatched=true", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		ctx, cancel := context.WithCancel(context.Background())
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
			cancel()
			return nil, newDaemonRPCError("User "+peerA+" is not registered.", nil)
		})
		err := bridge.SendReadReceiptRequestContext(ctx, groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: idB, AuthorID: peerB, SentAt: time.UnixMilli(1700000000200)},
		})
		var partial *PartialReadReceiptSendError
		if !errors.As(err, &partial) || !partial.NotDispatched || IsPartialReadReceiptSendError(err) {
			t.Fatalf("err = %#v, want PartialReadReceiptSendError with NotDispatched=true", err)
		}
		if !slices.Equal(partial.UnsupportedReadTargetIDs(), []string{idA}) || !IsSendNotDispatchedError(err) {
			t.Fatalf("UnsupportedReadTargetIDs=%v, IsSendNotDispatchedError=%v; want [%s], true", partial.UnsupportedReadTargetIDs(), IsSendNotDispatchedError(err), idA)
		}
	})

	t.Run("mixed dispatched + permanent + transient preserves UnsupportedIDs with NotDispatched=false", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		const peerC = "+15551110003"
		idC := v2keys.SignalIncomingSourceID(groupConv, peerC, 1700000000300)
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
			recip, _ := params["recipient"].(string)
			switch recip {
			case peerA:
				return nil, nil
			case peerB:
				return nil, newDaemonRPCError("User "+peerB+" is not registered.", nil)
			default:
				return nil, newDaemonRPCError("HTTP 429 Too Many Requests", nil)
			}
		})
		err := bridge.SendReadReceiptRequestContext(context.Background(), groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: idB, AuthorID: peerB, SentAt: time.UnixMilli(1700000000200)},
			{RemoteID: idC, AuthorID: peerC, SentAt: time.UnixMilli(1700000000300)},
		})
		var partial *PartialReadReceiptSendError
		if !errors.As(err, &partial) || partial.NotDispatched || !IsPartialReadReceiptSendError(err) {
			t.Fatalf("err = %#v, want PartialReadReceiptSendError with NotDispatched=false", err)
		}
		if !slices.Equal(partial.UnsupportedReadTargetIDs(), []string{idB}) || !IsRateLimitError(err) {
			t.Fatalf("UnsupportedReadTargetIDs=%v, IsRateLimitError=%v; want [%s], true", partial.UnsupportedReadTargetIDs(), IsRateLimitError(err), idB)
		}
		if !slices.Equal(partial.DispatchedReadTargetIDs(), []string{idA}) {
			t.Fatalf("DispatchedReadTargetIDs=%v, want [%s]", partial.DispatchedReadTargetIDs(), idA)
		}
		if len(partial.UncertainReadTargetIDs()) != 0 {
			t.Fatalf("UncertainReadTargetIDs=%v, want empty on 429 rate limit", partial.UncertainReadTargetIDs())
		}
	})

	t.Run("mixed dispatched + uncertain command error separates dispatched, uncertain, and untried", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		const peerC = "+15551110003"
		idC := v2keys.SignalIncomingSourceID(groupConv, peerC, 1700000000300)
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
			recip, _ := params["recipient"].(string)
			switch recip {
			case peerA:
				return nil, nil
			case peerB:
				return nil, newDaemonRPCError("connection reset by peer", nil)
			default:
				return nil, nil
			}
		})
		err := bridge.SendReadReceiptRequestContext(context.Background(), groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: idB, AuthorID: peerB, SentAt: time.UnixMilli(1700000000200)},
			{RemoteID: idC, AuthorID: peerC, SentAt: time.UnixMilli(1700000000300)},
		})
		var partial *PartialReadReceiptSendError
		if !errors.As(err, &partial) || partial.NotDispatched || !IsPartialReadReceiptSendError(err) {
			t.Fatalf("err = %#v, want PartialReadReceiptSendError with NotDispatched=false", err)
		}
		if !slices.Equal(partial.DispatchedReadTargetIDs(), []string{idA}) {
			t.Fatalf("DispatchedReadTargetIDs=%v, want [%s]", partial.DispatchedReadTargetIDs(), idA)
		}
		if !slices.Equal(partial.UncertainReadTargetIDs(), []string{idB}) {
			t.Fatalf("UncertainReadTargetIDs=%v, want [%s]", partial.UncertainReadTargetIDs(), idB)
		}
	})

	t.Run("ambiguous error on batch 0 with untried batch 1 returns PartialReadReceiptSendError", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		calls := 0
		installDaemonCallForTest(bridge, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
			calls++
			return nil, newDaemonRPCError("connection reset by peer", nil)
		})
		err := bridge.SendReadReceiptRequestContext(context.Background(), groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: idB, AuthorID: peerB, SentAt: time.UnixMilli(1700000000200)},
		})
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}
		var partial *PartialReadReceiptSendError
		if !errors.As(err, &partial) || !partial.NotDispatched || IsPartialReadReceiptSendError(err) {
			t.Fatalf("err = %#v, want PartialReadReceiptSendError with NotDispatched=true", err)
		}
		if len(partial.DispatchedReadTargetIDs()) != 0 {
			t.Fatalf("DispatchedReadTargetIDs=%v, want empty", partial.DispatchedReadTargetIDs())
		}
		if !slices.Equal(partial.UncertainReadTargetIDs(), []string{idA}) {
			t.Fatalf("UncertainReadTargetIDs=%v, want [%s]", partial.UncertainReadTargetIDs(), idA)
		}
		if !IsCommandError(err) || IsSendNotDispatchedError(err) {
			t.Fatalf("err = %v, want uncertain CommandError (!IsSendNotDispatchedError)", err)
		}
	})
}

func TestIsRateLimitErrorAvoidsPhoneNumberFalsePositives(t *testing.T) {
	for _, fp := range []string{
		"User +14295550123 is not registered",
		"Failed with 1700429000123 timestamp",
		"Error sending to +1 (429) 555-0100",
		"User 429-555-0100 not registered",
		"+1-429-555-0100 unavailable",
	} {
		if IsRateLimitError(NewCommandError(fp)) {
			t.Fatalf("IsRateLimitError(%q) = true, want false", fp)
		}
	}
	for _, msg := range []string{
		"signal-cli HTTP 429 Too Many Requests",
		"status=429 rate limited",
		"response code: 429",
		"HTTP status (429)",
	} {
		if !IsRateLimitError(NewCommandError(msg)) {
			t.Fatalf("IsRateLimitError(%q) = false, want true", msg)
		}
	}
}

func TestSendReadReceiptRequestContextPreBatchTrackingAndSealedProgress(t *testing.T) {
	const (
		account   = "+15550000001"
		peerACI   = "b2b98e48-2222-4000-a000-000000000002"
		groupConv = "signal-group:group-prebatch"
	)
	idA := v2keys.SignalIncomingSourceID(groupConv, peerACI, 1700000000100)

	t.Run("contact refresh during pre-batch setup marks progress tracked and stops on cancel", func(t *testing.T) {
		b := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		ctx, cancel := context.WithCancel(context.Background())
		progress := &bridge.ReadReceiptProgress{}
		ctx = bridge.WithReadReceiptProgress(ctx, progress)

		var methods []string
		installDaemonCallForTest(b, func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			methods = append(methods, method)
			if method == "listContacts" {
				// Simulate transport timeout sealing and canceling while resolving ACIs.
				cancel()
				return nil, context.Canceled
			}
			return nil, nil
		})

		err := b.SendReadReceiptRequestContext(ctx, groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerACI, SentAt: time.UnixMilli(1700000000100)},
		})
		if err == nil || !IsSendNotDispatchedError(err) {
			t.Fatalf("err = %v, want IsSendNotDispatchedError", err)
		}
		if !reflect.DeepEqual(methods, []string{"listContacts"}) {
			t.Fatalf("methods = %v, want [listContacts] (must not call sendReceipt)", methods)
		}
		wrapped := progress.SealAndWrapError(errors.New("timeout"))
		var partial *bridge.PartialReadReceiptError
		if !errors.As(wrapped, &partial) || !partial.TrackedReadReceiptProgress() {
			t.Fatalf("wrapped = %#v, want PartialReadReceiptError with TrackedReadReceiptProgress=true", wrapped)
		}
		if len(partial.DispatchedReadTargetIDs()) != 0 || len(partial.UncertainReadTargetIDs()) != 0 || len(partial.UnsupportedReadTargetIDs()) != 0 {
			t.Fatalf("partial IDs = %+v, want all empty", partial)
		}
	})

	t.Run("sealed progress refuses new batch before sendReceipt RPC", func(t *testing.T) {
		b := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		progress := &bridge.ReadReceiptProgress{}
		ctx := bridge.WithReadReceiptProgress(context.Background(), progress)

		sendCalls := 0
		installDaemonCallForTest(b, func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			if method == "listContacts" {
				// Seal right after BeginTracking / before BeginBatch without canceling ctx.
				_ = progress.SealAndWrapError(errors.New("sealed at deadline"))
				return json.RawMessage("[]"), nil
			}
			sendCalls++
			return nil, nil
		})

		err := b.SendReadReceiptRequestContext(ctx, groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerACI, SentAt: time.UnixMilli(1700000000100)},
		})
		if err == nil || !IsSendNotDispatchedError(err) {
			t.Fatalf("err = %v, want IsSendNotDispatchedError", err)
		}
		if sendCalls != 0 {
			t.Fatalf("sendCalls = %d, want 0 after progress was sealed", sendCalls)
		}
	})

	t.Run("begins tracking and fails fast during receive recovery replay", func(t *testing.T) {
		b := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		b.replayingRecovery.Store(1)
		defer b.replayingRecovery.Store(0)

		progress := &bridge.ReadReceiptProgress{}
		ctx := bridge.WithReadReceiptProgress(context.Background(), progress)
		err := b.SendReadReceiptRequestContext(ctx, groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerACI, SentAt: time.UnixMilli(1700000000100)},
		})
		if !progress.Tracked() {
			t.Fatal("BeginTracking was not called before recovery replay check")
		}
		if !errors.Is(err, ErrReceiveRecoveryBusy) || !IsSendNotDispatchedError(err) {
			t.Fatalf("err = %v, want ErrReceiveRecoveryBusy + IsSendNotDispatchedError", err)
		}

		b.replayingRecovery.Store(0)
		status, ready := b.ReadReceiptStatus()
		if !ready || !status.Connected || status.Account != account {
			t.Fatalf("ReadReceiptStatus after replay = (%+v, %v), want ready connected %q", status, ready, account)
		}
	})

	t.Run("succeeds while status poll holds recoveryMu", func(t *testing.T) {
		b := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		sendCalls := 0
		installDaemonCallForTest(b, func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			switch method {
			case "listContacts":
				return json.RawMessage("[]"), nil
			case "sendReceipt":
				sendCalls++
			}
			return json.RawMessage("{}"), nil
		})
		b.recoveryMu.Lock()
		defer b.recoveryMu.Unlock()

		status, ready := b.ReadReceiptStatus()
		if !ready || !status.Connected || status.Account != account {
			t.Fatalf("ReadReceiptStatus with recoveryMu held = (%+v, %v), want ready connected %q", status, ready, account)
		}
		if err := b.SendReadReceiptRequestContext(context.Background(), groupConv, []ReadReceiptTarget{
			{RemoteID: idA, AuthorID: peerACI, SentAt: time.UnixMilli(1700000000100)},
		}); err != nil {
			t.Fatalf("SendReadReceiptRequestContext during status poll err = %v", err)
		}
		if sendCalls != 1 {
			t.Fatalf("sendCalls = %d, want 1", sendCalls)
		}
	})

	t.Run("refreshes contacts at most once across multiple ACI-only senders", func(t *testing.T) {
		b := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		listCalls := 0
		sendCalls := 0
		installDaemonCallForTest(b, func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
			switch method {
			case "listContacts":
				listCalls++
				return json.RawMessage("[]"), nil
			case "sendReceipt":
				sendCalls++
				return json.RawMessage("{}"), nil
			default:
				return nil, nil
			}
		})

		targets := make([]ReadReceiptTarget, 0, 15)
		for i := 0; i < 15; i++ {
			senderACI := fmt.Sprintf("b2b98e48-3333-4000-a000-%012d", i+1)
			ts := int64(1700000000100 + i)
			targets = append(targets, ReadReceiptTarget{
				RemoteID: v2keys.SignalIncomingSourceID(groupConv, senderACI, ts),
				AuthorID: senderACI,
				SentAt:   time.UnixMilli(ts),
			})
		}

		if err := b.SendReadReceiptRequestContext(context.Background(), groupConv, targets); err != nil {
			t.Fatalf("SendReadReceiptRequestContext() = %v", err)
		}
		if listCalls != 1 {
			t.Fatalf("listContacts calls = %d, want 1", listCalls)
		}
		if sendCalls != 15 {
			t.Fatalf("sendReceipt calls = %d, want 15", sendCalls)
		}
	})
}
