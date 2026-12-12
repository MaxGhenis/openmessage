package cmd

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/importer"
)

func TestLocalImportRunnerRespectsDisablePolicy(t *testing.T) {
	tests := []struct {
		name               string
		envValue           string
		sandboxed          bool
		isDemo             bool
		wantStartInc       bool
		wantStartSigFull   bool
		wantWhatsAppCalls  int
		wantSignalIncCalls int
		wantSignalFullCall int
		wantIMessageCalls  int
	}{
		{
			name:               "default runs all incremental and full signal scan",
			envValue:           "",
			wantStartInc:       true,
			wantStartSigFull:   true,
			wantWhatsAppCalls:  1,
			wantSignalIncCalls: 1,
			wantSignalFullCall: 1,
			wantIMessageCalls:  1,
		},
		{
			name:               "signal disables both incremental and full signal scan",
			envValue:           "signal",
			wantStartInc:       true,
			wantStartSigFull:   false,
			wantWhatsAppCalls:  1,
			wantSignalIncCalls: 0,
			wantSignalFullCall: 0,
			wantIMessageCalls:  1,
		},
		{
			name:               "all disables every local importer including full signal scan",
			envValue:           "all",
			wantStartInc:       false,
			wantStartSigFull:   false,
			wantWhatsAppCalls:  0,
			wantSignalIncCalls: 0,
			wantSignalFullCall: 0,
			wantIMessageCalls:  0,
		},
		{
			name:               "whatsapp and imessage leave signal incremental and full enabled",
			envValue:           "whatsapp, imessage",
			wantStartInc:       true,
			wantStartSigFull:   true,
			wantWhatsAppCalls:  0,
			wantSignalIncCalls: 1,
			wantSignalFullCall: 1,
			wantIMessageCalls:  0,
		},
		{
			name:               "sandboxed skips incremental but preserves full signal rescan",
			envValue:           "",
			sandboxed:          true,
			wantStartInc:       false,
			wantStartSigFull:   true,
			wantWhatsAppCalls:  0,
			wantSignalIncCalls: 0,
			wantSignalFullCall: 1,
			wantIMessageCalls:  0,
		},
		{
			name:               "sandboxed with signal disabled skips full signal rescan too",
			envValue:           "signal",
			sandboxed:          true,
			wantStartInc:       false,
			wantStartSigFull:   false,
			wantWhatsAppCalls:  0,
			wantSignalIncCalls: 0,
			wantSignalFullCall: 0,
			wantIMessageCalls:  0,
		},
		{
			name:               "demo mode disables both incremental and full signal scan",
			envValue:           "",
			isDemo:             true,
			wantStartInc:       false,
			wantStartSigFull:   false,
			wantWhatsAppCalls:  0,
			wantSignalIncCalls: 0,
			wantSignalFullCall: 0,
			wantIMessageCalls:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var waCalls, sigIncCalls, sigFullCalls, imsgCalls, publishes int
			runner := &localImportRunner{
				policy:            app.ParseLocalImportPolicy(tt.envValue),
				sandboxed:         tt.sandboxed,
				isDemo:            tt.isDemo,
				logger:            zerolog.Nop(),
				usesWhatsAppLive:  func() bool { return false },
				signalAccount:     func() (string, bool) { return "+15550100100", true },
				iMessageSupported: func() bool { return true },
				importWhatsApp: func() (*importer.ImportResult, error) {
					waCalls++
					return &importer.ImportResult{MessagesImported: 1}, nil
				},
				importSignalIncremental: func(context.Context, string) (*importer.ImportResult, error) {
					sigIncCalls++
					return &importer.ImportResult{MessagesImported: 1}, nil
				},
				importSignalFull: func(context.Context, string) (*importer.ImportResult, error) {
					sigFullCalls++
					return &importer.ImportResult{MessagesImported: 1}, nil
				},
				importIMessage: func() (*importer.ImportResult, error) {
					imsgCalls++
					return &importer.ImportResult{MessagesImported: 1}, nil
				},
				publish: func() { publishes++ },
			}

			if got := runner.shouldStartIncremental(); got != tt.wantStartInc {
				t.Errorf("shouldStartIncremental() = %v, want %v", got, tt.wantStartInc)
			}
			if got := runner.shouldStartSignalFull(); got != tt.wantStartSigFull {
				t.Errorf("shouldStartSignalFull() = %v, want %v", got, tt.wantStartSigFull)
			}

			// Call both entrypoints directly too so guards hold even if invoked
			// independently of the scheduler gating.
			runner.safeSyncIncremental()
			runner.safeSyncSignalFull()

			if waCalls != tt.wantWhatsAppCalls {
				t.Errorf("whatsapp calls = %d, want %d", waCalls, tt.wantWhatsAppCalls)
			}
			if sigIncCalls != tt.wantSignalIncCalls {
				t.Errorf("signal incremental calls = %d, want %d", sigIncCalls, tt.wantSignalIncCalls)
			}
			if sigFullCalls != tt.wantSignalFullCall {
				t.Errorf("signal full calls = %d, want %d", sigFullCalls, tt.wantSignalFullCall)
			}
			if imsgCalls != tt.wantIMessageCalls {
				t.Errorf("imessage calls = %d, want %d", imsgCalls, tt.wantIMessageCalls)
			}
			wantPublishes := 0
			if tt.wantWhatsAppCalls+tt.wantSignalIncCalls+tt.wantIMessageCalls > 0 {
				wantPublishes++
			}
			if tt.wantSignalFullCall > 0 {
				wantPublishes++
			}
			if publishes != wantPublishes {
				t.Errorf("publish calls = %d, want %d", publishes, wantPublishes)
			}
		})
	}
}

func TestWaitForWaitGroup(t *testing.T) {
	var fast sync.WaitGroup
	fast.Add(1)
	go fast.Done()
	if !waitForWaitGroup(&fast, time.Second) {
		t.Fatal("waitForWaitGroup timed out on fast worker")
	}

	var stuck sync.WaitGroup
	release := make(chan struct{})
	stuck.Add(1)
	go func() {
		defer stuck.Done()
		<-release
	}()
	if waitForWaitGroup(&stuck, 20*time.Millisecond) {
		t.Fatal("waitForWaitGroup returned true while worker was still blocked")
	}
	close(release)
	if !waitForWaitGroup(&stuck, time.Second) {
		t.Fatal("waitForWaitGroup did not observe released worker")
	}
}

func TestLocalImportRunnerPublishesOnConversationUpdates(t *testing.T) {
	publishes := 0
	runner := &localImportRunner{
		policy:            app.ParseLocalImportPolicy(""),
		logger:            zerolog.Nop(),
		usesWhatsAppLive:  func() bool { return true },
		iMessageSupported: func() bool { return true },
		importIMessage: func() (*importer.ImportResult, error) {
			return &importer.ImportResult{ConversationsUpdated: 1}, nil
		},
		publish: func() { publishes++ },
	}
	runner.safeSyncIncremental()
	if publishes != 1 {
		t.Fatalf("publish calls = %d, want 1 when ConversationsUpdated > 0", publishes)
	}
}

func TestIMessageSyncScheduler(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := &imessageSyncScheduler{
		fullInterval: 30 * time.Minute,
		now:          func() time.Time { return now },
	}
	if s.shouldUseIncremental() {
		t.Fatal("initial sync must run full pass, got incremental")
	}
	// If full sync failed and recordFullSync wasn't called, stay full.
	if s.shouldUseIncremental() {
		t.Fatal("sync after unrecorded full pass must stay full")
	}
	s.recordFullSync()
	now = now.Add(10 * time.Minute)
	if !s.shouldUseIncremental() {
		t.Fatal("sync within fullInterval must use incremental")
	}
	now = now.Add(20 * time.Minute)
	if s.shouldUseIncremental() {
		t.Fatal("sync at fullInterval boundary must run periodic full pass")
	}
}

func TestLocalImportRunnerPropagatesShutdownContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var logs bytes.Buffer
	var seenIncCtx, seenFullCtx context.Context
	runner := &localImportRunner{
		ctx:           ctx,
		policy:        app.ParseLocalImportPolicy(""),
		logger:        zerolog.New(&logs),
		signalAccount: func() (string, bool) { return "+15550100100", true },
		importSignalIncremental: func(callCtx context.Context, _ string) (*importer.ImportResult, error) {
			seenIncCtx = callCtx
			cancel()
			return nil, callCtx.Err()
		},
		importSignalFull: func(callCtx context.Context, _ string) (*importer.ImportResult, error) {
			seenFullCtx = callCtx
			return nil, callCtx.Err()
		},
	}

	runner.safeSyncIncremental()
	runner.safeSyncSignalFull()

	if seenIncCtx != ctx {
		t.Fatalf("expected incremental import to receive runner ctx")
	}
	if seenFullCtx != nil {
		t.Fatalf("expected full import not to start after ctx was canceled")
	}
	if logs.Len() != 0 {
		t.Fatalf("expected no shutdown error logs on context cancellation, got %q", logs.String())
	}
}

func TestLocalImportRunnerSkipsLockedSignalWithoutStallingOtherSyncs(t *testing.T) {
	var logs bytes.Buffer
	var imessageCalls, publishes int
	runner := &localImportRunner{
		policy:            app.ParseLocalImportPolicy(""),
		logger:            zerolog.New(&logs).Level(zerolog.InfoLevel),
		usesWhatsAppLive:  func() bool { return true },
		signalAccount:     func() (string, bool) { return "+15550100100", true },
		iMessageSupported: func() bool { return true },
		importSignalIncremental: func(context.Context, string) (*importer.ImportResult, error) {
			return nil, importer.ErrSignalImportLocked
		},
		importSignalFull: func(context.Context, string) (*importer.ImportResult, error) {
			return nil, importer.ErrSignalImportLocked
		},
		importIMessage: func() (*importer.ImportResult, error) {
			imessageCalls++
			return &importer.ImportResult{MessagesImported: 1}, nil
		},
		publish: func() { publishes++ },
	}

	runner.safeSyncIncremental()
	runner.safeSyncSignalFull()

	if imessageCalls != 1 {
		t.Fatalf("imessage calls = %d, want 1 when Signal import lock is held", imessageCalls)
	}
	if publishes != 1 {
		t.Fatalf("publish calls = %d, want 1 when iMessage imported while Signal was locked", publishes)
	}
	if bytes.Contains(logs.Bytes(), []byte(`"platform":"signal"`)) || bytes.Contains(logs.Bytes(), []byte(`unavailable`)) || bytes.Contains(logs.Bytes(), []byte(`failed`)) {
		t.Fatalf("expected no Signal warn/error logs when skipping locked Signal poll, got %q", logs.String())
	}
}

func TestLocalImportRunnerRetriesLockedSignalFullAfterShortDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls int
	callTimes := make(chan time.Time, 8)
	runner := &localImportRunner{
		ctx:           ctx,
		policy:        app.ParseLocalImportPolicy(""),
		logger:        zerolog.Nop(),
		signalAccount: func() (string, bool) { return "+15550100100", true },
		importSignalFull: func(context.Context, string) (*importer.ImportResult, error) {
			calls++
			callTimes <- time.Now()
			switch calls {
			case 1:
				return nil, importer.ErrSignalImportLocked
			case 2:
				return &importer.ImportResult{}, nil
			default:
				cancel()
				return &importer.ImportResult{}, nil
			}
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.runSignalFullLoop(0, 250*time.Millisecond, 10*time.Millisecond)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runSignalFullLoop did not finish after ctx cancel")
	}

	close(callTimes)
	var times []time.Time
	for ts := range callTimes {
		times = append(times, ts)
	}
	if len(times) != 3 {
		t.Fatalf("full rescan calls = %d, want 3", len(times))
	}
	lockedGap := times[1].Sub(times[0])
	unlockedGap := times[2].Sub(times[1])
	if lockedGap >= 150*time.Millisecond {
		t.Fatalf("locked retry gap = %v, want short retry delay (< 150ms) instead of full interval", lockedGap)
	}
	if unlockedGap < 200*time.Millisecond {
		t.Fatalf("post-success interval gap = %v, want full interval (>= 200ms)", unlockedGap)
	}
}
