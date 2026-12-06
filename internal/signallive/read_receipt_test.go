package signallive

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/rs/zerolog"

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

	originalRun := runSignalCLI
	t.Cleanup(func() { runSignalCLI = originalRun })

	t.Run("1:1 batches deduplicated timestamps and resolves missing author from conversation", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		var calls [][]string
		runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			calls = append(calls, slices.Clone(args))
			return nil, nil
		}

		err := bridge.SendReadReceiptRequest("signal:"+peerA, []ReadReceiptTarget{
			{RemoteID: "signal:" + directA1, SentAt: time.UnixMilli(1700000000100)},
			{RemoteID: directA1, AuthorID: peerA, SentAt: time.UnixMilli(1700000000100)}, // duplicate ts
			{RemoteID: directA2, AuthorID: peerA, SentAt: time.UnixMilli(1700000000200)},
			{RemoteID: "1700000000250", Outgoing: true, SentAt: time.UnixMilli(1700000000250)}, // outgoing skipped
		})
		if err != nil {
			t.Fatalf("SendReadReceiptRequest() err = %v", err)
		}
		want := [][]string{
			{"-a", account, "sendReceipt", "--type", "read", "-t", "1700000000100", "1700000000200", "--", peerA},
		}
		if !slices.EqualFunc(calls, want, slices.Equal[[]string, string]) {
			t.Fatalf("calls = %q, want %q", calls, want)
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
		var calls [][]string
		runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			calls = append(calls, slices.Clone(args))
			return nil, nil
		}

		err := bridge.SendReadReceiptRequest(groupConv, []ReadReceiptTarget{
			{RemoteID: groupA, AuthorID: peerA, SentAt: time.UnixMilli(1700000000300)},
			{RemoteID: groupB, AuthorID: peerBACI, SentAt: time.UnixMilli(1700000000400)},
		})
		if err != nil {
			t.Fatalf("SendReadReceiptRequest(group) err = %v", err)
		}
		want := [][]string{
			{"-a", account, "sendReceipt", "--type", "read", "-t", "1700000000300", "--", peerA},
			{"-a", account, "sendReceipt", "--type", "read", "-t", "1700000000400", "--", peerBNum},
		}
		if !slices.EqualFunc(calls, want, slices.Equal[[]string, string]) {
			t.Fatalf("calls = %q, want %q", calls, want)
		}
	})

	t.Run("received-time import without sent timestamp is rejected before running signal-cli", func(t *testing.T) {
		bridge := &Bridge{account: account, connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		called := false
		runSignalCLI = func(context.Context, string, ...string) ([]byte, error) {
			called = true
			return nil, nil
		}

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
		runSignalCLI = func(context.Context, string, ...string) ([]byte, error) {
			called = true
			return nil, nil
		}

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
}
