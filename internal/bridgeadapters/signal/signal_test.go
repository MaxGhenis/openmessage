package signal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/signallive"
)

const signalAdapterTestTimeout = 2 * time.Second

var signalAdapterTestEpoch = time.Date(2026, time.July, 13, 12, 0, 0, 0, time.UTC)

func TestAdapterImplementsTextSender(t *testing.T) {
	var _ bridge.TextSender = (*Adapter)(nil)
}

func TestAdapterImplementsReactionSender(t *testing.T) {
	var _ bridge.ReactionSender = (*Adapter)(nil)
}

func TestAdapterDoesNotImplementReadReceiptSender(t *testing.T) {
	var adapter bridge.Adapter = (*Adapter)(nil)
	if _, ok := adapter.(bridge.ReadReceiptSender); ok {
		t.Fatal("Signal adapter unexpectedly implements bridge.ReadReceiptSender")
	}
}

func TestRegistryKeepsSignalReadReceiptsUndeclared(t *testing.T) {
	const accountID = "signal-primary"

	registry := bridge.NewRegistry()
	if err := registry.Register(New(accountID, nil)); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	if _, ok := registry.Snapshot(accountID); !ok {
		t.Fatal("registered Signal account was not discovered")
	}
	if got := registry.Capabilities(accountID).ReadReceipts; got {
		t.Fatal("Signal ReadReceipts capability = true, want false")
	}
}

func TestSendTextRequiresReadyRetainedBridge(t *testing.T) {
	tests := []struct {
		name   string
		poller poller
	}{
		{name: "nil retained bridge"},
		{name: "not connected", poller: newFakePoller()},
		{
			name: "connected without account",
			poller: &fakePoller{
				started: make(chan *fakePollerRun, 1),
				status:  signallive.StatusSnapshot{Connected: true},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &Adapter{accountID: "signal-primary", poller: tc.poller}
			result, err := adapter.SendText(context.Background(), bridge.TextRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
				Body:         "hello",
			})
			if result != (bridge.SendResult{}) {
				t.Fatalf("SendText() result = %+v, want zero", result)
			}
			var operationError bridge.OpError
			if !errors.As(err, &operationError) {
				t.Fatalf("SendText() error = %v (%T), want bridge.OpError", err, err)
			}
			if operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != bridge.DispatchNotCalled ||
				operationError.Operation != "send_text" ||
				operationError.Fingerprint != "signal_not_connected" {
				t.Fatalf("SendText() OpError = %+v, want classified not-connected pre-call failure", operationError)
			}
			if fake, ok := tc.poller.(*fakePoller); ok && fake.textCallCount() != 0 {
				t.Fatalf("SendTextRequest calls = %d, want 0 while not ready", fake.textCallCount())
			}
		})
	}
}

func TestSendTextRejectsInvalidContextBeforeTransport(t *testing.T) {
	tests := []struct {
		name            string
		context         func() context.Context
		wantFingerprint string
	}{
		{
			name:            "nil context",
			context:         func() context.Context { return nil },
			wantFingerprint: "signal_send_text_context_missing",
		},
		{
			name: "done context",
			context: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantFingerprint: "signal_send_text_context_done",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{Connected: true, Account: "+15551230000"}
			adapter := &Adapter{accountID: "signal-primary", poller: poller}

			_, err := adapter.SendText(tc.context(), bridge.TextRequest{Body: "hello"})
			var operationError bridge.OpError
			if !errors.As(err, &operationError) ||
				operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != bridge.DispatchNotCalled ||
				operationError.Operation != "send_text" ||
				operationError.Fingerprint != tc.wantFingerprint {
				t.Fatalf("SendText() error = %v, want pre-call context failure %q", err, tc.wantFingerprint)
			}
			if got := poller.textCallCount(); got != 0 {
				t.Fatalf("SendTextRequest calls = %d, want 0 after context failure", got)
			}
		})
	}
}

func TestSendTextMapsRetainedTimestampAndRequest(t *testing.T) {
	poller := newFakePoller()
	poller.status = signallive.StatusSnapshot{
		Connected: true,
		Paired:    true,
		Account:   "+15551230000",
	}
	poller.textTimestamp = 1700000000123
	adapter := &Adapter{accountID: "signal-primary", poller: poller}

	result, err := adapter.SendText(context.Background(), bridge.TextRequest{
		AccountID:    "signal-primary",
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Body:         "hello from durable Signal",
		ReplyTo:      &bridge.MessageRef{RemoteID: "signal:1700000000000"},
		RequestID:    "local-dedupe-only",
	})
	if err != nil {
		t.Fatalf("SendText() error = %v", err)
	}
	if result.RemoteMessageID != strconv.FormatInt(poller.textTimestamp, 10) ||
		result.EchoExpected || !result.AcceptedAt.IsZero() {
		t.Fatalf("SendText() result = %+v, want canonical timestamp ID without echo", result)
	}
	request := poller.lastTextRequest()
	if request.conversationID != "signal:+15551234567" ||
		request.body != "hello from durable Signal" ||
		request.reply != (signallive.ReplyTarget{RemoteID: "signal:1700000000000"}) {
		t.Fatalf("retained SendTextRequest = %+v, want mapped TextRequest", request)
	}
}

func TestSendTextClassifiesPreCallAndCommandFailures(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantDispatch bridge.DispatchCertainty
	}{
		{
			name:         "local validation",
			err:          errors.New("Signal message body is required"),
			wantDispatch: bridge.DispatchNotCalled,
		},
		{
			name: "signal-cli command",
			err:  signallive.NewCommandError("send Signal message: recipient is not registered"),
		},
		{
			name: "structured all-recipient failure",
			err: &fakeSignalSendNotDispatchedError{err: signallive.NewCommandError(
				"send Signal message: every recipient failed",
			)},
			wantDispatch: bridge.DispatchNotCalled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{
				Connected: true,
				Paired:    true,
				Account:   "+15551230000",
			}
			poller.textErr = tc.err
			adapter := &Adapter{accountID: "signal-primary", poller: poller}

			_, err := adapter.SendText(context.Background(), bridge.TextRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
				Body:         "hello",
			})
			var operationError bridge.OpError
			if !errors.As(err, &operationError) {
				t.Fatalf("SendText() error = %v (%T), want bridge.OpError", err, err)
			}
			if operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != tc.wantDispatch ||
				operationError.Operation != "send_text" ||
				operationError.Fingerprint != "signal_send_text_failed" ||
				!errors.Is(operationError.Cause, tc.err) {
				t.Fatalf("SendText() OpError = %+v, want transient classified failure with dispatch %q", operationError, tc.wantDispatch)
			}
			if got := poller.appliedCount(); got != 0 {
				t.Fatalf("recipient/local send failure applied %d lifecycle transitions, want 0", got)
			}
		})
	}
}

// A text send can fail on a recipient, an identity change, or the network;
// none indict the local account or widen ReportError's C6 matcher.
func TestSendTextDoesNotWidenGuardedLifecycleReporting(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "unregistered recipient",
			err:  signallive.NewCommandError("send Signal message: user +15551234567 is not registered"),
		},
		{
			name: "untrusted identity",
			err:  signallive.NewCommandError("send Signal message: Untrusted identity key for +15551234567"),
		},
		{
			name: "network blip",
			err:  signallive.NewCommandError("send Signal message: Connection reset by peer"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{
				Connected: true,
				Paired:    true,
				Account:   "+15551230000",
			}
			poller.textErr = tc.err
			adapter := &Adapter{accountID: "signal-primary", poller: poller}
			run, err := adapter.Start(context.Background(), bridge.StartRequest{
				AccountID:  "signal-primary",
				Generation: 1,
			}, nil)
			if err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			receiveValue(t, poller.started, "retained poller start")
			t.Cleanup(func() { stopAdapterRun(t, run) })

			if _, err := adapter.SendText(context.Background(), bridge.TextRequest{
				Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
				Body:         "hello",
			}); err == nil {
				t.Fatal("SendText() error = nil, want scripted command failure")
			}
			current := adapter.currentRun()
			if current == nil || !current.admitCallback() {
				t.Fatal("non-account text failure closed callback admission on the receive generation")
			}
			current.callbacks.Done()
			select {
			case terminal := <-run.Done():
				t.Fatalf("non-account text failure terminated receive generation: %v", terminal)
			default:
			}
			if got := poller.appliedCount(); got != 0 {
				t.Fatalf("non-account text failure applied %d lifecycle transitions, want 0", got)
			}
		})
	}
}

func TestSendTextRoutesLocalAccountFailureThroughGuardedLifecycleReporting(t *testing.T) {
	poller := newFakePoller()
	poller.status = signallive.StatusSnapshot{
		Connected: true,
		Paired:    true,
		Account:   "+15551230000",
	}
	poller.textErr = signallive.NewCommandError("send Signal message: authorization failed")
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	receiveValue(t, poller.started, "retained poller start")

	if _, err := adapter.SendText(context.Background(), bridge.TextRequest{
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Body:         "hello",
	}); err == nil {
		t.Fatal("SendText() error = nil, want local-account command failure")
	}
	terminal := receiveValue(t, run.Done(), "guarded text-send terminal")
	assertOpError(t, terminal, bridge.FailureTransient, "signal_send_account_check")
	if got := poller.appliedCount(); got != 1 {
		t.Fatalf("local-account text failure status projections = %d, want one transient projection", got)
	}
}

func TestSendReactionRequiresReadyRetainedBridge(t *testing.T) {
	tests := []struct {
		name   string
		poller poller
	}{
		{name: "nil retained bridge"},
		{name: "not connected", poller: newFakePoller()},
		{
			name: "connected without account",
			poller: &fakePoller{
				started: make(chan *fakePollerRun, 1),
				status:  signallive.StatusSnapshot{Connected: true},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &Adapter{accountID: "signal-primary", poller: tc.poller}
			result, err := adapter.SendReaction(context.Background(), bridge.ReactionRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
				Target:       bridge.MessageRef{RemoteID: "1700000000123"},
				Emoji:        "👍",
				Action:       bridge.ReactionAdd,
			})
			if result != (bridge.SendResult{}) {
				t.Fatalf("SendReaction() result = %+v, want zero", result)
			}
			var operationError bridge.OpError
			if !errors.As(err, &operationError) {
				t.Fatalf("SendReaction() error = %v (%T), want bridge.OpError", err, err)
			}
			if operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != bridge.DispatchNotCalled ||
				operationError.Operation != "send_reaction" ||
				operationError.Fingerprint != "signal_not_connected" {
				t.Fatalf("SendReaction() OpError = %+v, want classified not-connected pre-call failure", operationError)
			}
			if fake, ok := tc.poller.(*fakePoller); ok && fake.reactionCallCount() != 0 {
				t.Fatalf("SendReactionRequest calls = %d, want 0 while not ready", fake.reactionCallCount())
			}
		})
	}
}

func TestSendReactionRejectsInvalidContextBeforeTransport(t *testing.T) {
	tests := []struct {
		name            string
		context         func() context.Context
		wantFingerprint string
	}{
		{
			name:            "nil context",
			context:         func() context.Context { return nil },
			wantFingerprint: "signal_send_reaction_context_missing",
		},
		{
			name: "done context",
			context: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantFingerprint: "signal_send_reaction_context_done",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{Connected: true, Account: "+15551230000"}
			adapter := &Adapter{accountID: "signal-primary", poller: poller}

			_, err := adapter.SendReaction(tc.context(), bridge.ReactionRequest{})
			var operationError bridge.OpError
			if !errors.As(err, &operationError) ||
				operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != bridge.DispatchNotCalled ||
				operationError.Operation != "send_reaction" ||
				operationError.Fingerprint != tc.wantFingerprint {
				t.Fatalf("SendReaction() error = %v, want pre-call context failure %q", err, tc.wantFingerprint)
			}
			if got := poller.reactionCallCount(); got != 0 {
				t.Fatalf("SendReactionRequest calls = %d, want 0 after context failure", got)
			}
		})
	}
}

func TestSendReactionMapsAllActionsAndReturnsEmptyResult(t *testing.T) {
	for _, action := range []bridge.ReactionAction{
		bridge.ReactionAdd,
		bridge.ReactionRemove,
		bridge.ReactionSwitch,
	} {
		t.Run(string(action), func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{
				Connected: true,
				Paired:    true,
				Account:   "+15551230000",
			}
			adapter := &Adapter{accountID: "signal-primary", poller: poller}

			result, err := adapter.SendReaction(context.Background(), bridge.ReactionRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: "signal-group:test-group"},
				Target: bridge.MessageRef{
					RemoteID: "f48818f15483f503bb133d92360ca8e2fbd8287e",
					AuthorID: "+15551234567",
					SentAt:   time.UnixMilli(1_700_000_000_123),
				},
				Emoji:     "👍",
				Action:    action,
				RequestID: "local-dedupe-only",
			})
			if err != nil {
				t.Fatalf("SendReaction() error = %v", err)
			}
			if result != (bridge.SendResult{}) {
				t.Fatalf("SendReaction() result = %+v, want empty ConfirmWithoutResult mapping", result)
			}
			request := poller.lastReactionRequest()
			wantTarget := signallive.ReactionTarget{
				RemoteID: "f48818f15483f503bb133d92360ca8e2fbd8287e",
				AuthorID: "+15551234567",
				SentAt:   time.UnixMilli(1_700_000_000_123),
			}
			if request.conversationID != "signal-group:test-group" ||
				request.target != wantTarget ||
				request.emoji != "👍" ||
				request.action != string(action) {
				t.Fatalf("retained SendReactionRequest = %+v, want mapped ReactionRequest", request)
			}
		})
	}
}

func TestSendReactionClassifiesPreCallAndCommandFailures(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantDispatch bridge.DispatchCertainty
	}{
		{
			name:         "local validation",
			err:          errors.New("signal target message is required"),
			wantDispatch: bridge.DispatchNotCalled,
		},
		{
			name: "signal-cli command",
			err:  signallive.NewCommandError("send Signal reaction: transport failed"),
		},
		{
			name: "proven not dispatched",
			err: &fakeSignalSendNotDispatchedError{err: signallive.NewCommandError(
				"send Signal reaction: not dispatched",
			)},
			wantDispatch: bridge.DispatchNotCalled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{
				Connected: true,
				Paired:    true,
				Account:   "+15551230000",
			}
			poller.reactionErr = tc.err
			adapter := &Adapter{accountID: "signal-primary", poller: poller}

			_, err := adapter.SendReaction(context.Background(), bridge.ReactionRequest{})
			var operationError bridge.OpError
			if !errors.As(err, &operationError) {
				t.Fatalf("SendReaction() error = %v (%T), want bridge.OpError", err, err)
			}
			if operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != tc.wantDispatch ||
				operationError.Operation != "send_reaction" ||
				operationError.Fingerprint != "signal_reaction_failed" ||
				!errors.Is(operationError.Cause, tc.err) {
				t.Fatalf("SendReaction() OpError = %+v, want transient classified failure with dispatch %q", operationError, tc.wantDispatch)
			}
			if got := poller.appliedCount(); got != 0 {
				t.Fatalf("recipient/local reaction failure applied %d lifecycle transitions, want 0", got)
			}
		})
	}
}

func TestSendReactionDoesNotWidenGuardedLifecycleReporting(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "unregistered recipient",
			err:  signallive.NewCommandError("send Signal reaction: user +15551234567 is not registered"),
		},
		{
			name: "untrusted identity",
			err:  signallive.NewCommandError("send Signal reaction: Untrusted identity key for +15551234567"),
		},
		{
			name: "network blip",
			err:  signallive.NewCommandError("send Signal reaction: Connection reset by peer"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{
				Connected: true,
				Paired:    true,
				Account:   "+15551230000",
			}
			poller.reactionErr = tc.err
			adapter := &Adapter{accountID: "signal-primary", poller: poller}
			run, err := adapter.Start(context.Background(), bridge.StartRequest{
				AccountID:  "signal-primary",
				Generation: 1,
			}, nil)
			if err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			receiveValue(t, poller.started, "retained poller start")
			t.Cleanup(func() { stopAdapterRun(t, run) })

			if _, err := adapter.SendReaction(context.Background(), bridge.ReactionRequest{}); err == nil {
				t.Fatal("SendReaction() error = nil, want scripted command failure")
			}
			current := adapter.currentRun()
			if current == nil || !current.admitCallback() {
				t.Fatal("non-account reaction failure closed callback admission on the receive generation")
			}
			current.callbacks.Done()
			select {
			case terminal := <-run.Done():
				t.Fatalf("non-account reaction failure terminated receive generation: %v", terminal)
			default:
			}
			if got := poller.appliedCount(); got != 0 {
				t.Fatalf("non-account reaction failure applied %d lifecycle transitions, want 0", got)
			}
		})
	}
}

func TestSendReactionRoutesLocalAccountFailureThroughGuardedLifecycleReporting(t *testing.T) {
	poller := newFakePoller()
	poller.status = signallive.StatusSnapshot{
		Connected: true,
		Paired:    true,
		Account:   "+15551230000",
	}
	poller.reactionErr = signallive.NewCommandError("send Signal reaction: authorization failed")
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	receiveValue(t, poller.started, "retained poller start")

	if _, err := adapter.SendReaction(context.Background(), bridge.ReactionRequest{}); err == nil {
		t.Fatal("SendReaction() error = nil, want local-account command failure")
	}
	terminal := receiveValue(t, run.Done(), "guarded reaction-send terminal")
	assertOpError(t, terminal, bridge.FailureTransient, "signal_send_account_check")
	if got := poller.appliedCount(); got != 1 {
		t.Fatalf("local-account reaction failure status projections = %d, want one transient projection", got)
	}
}

func TestSendMediaRequiresReadyRetainedBridge(t *testing.T) {
	tests := []struct {
		name   string
		poller poller
	}{
		{name: "nil retained bridge"},
		{name: "not connected", poller: newFakePoller()},
		{
			name: "connected without account",
			poller: &fakePoller{
				started: make(chan *fakePollerRun, 1),
				status:  signallive.StatusSnapshot{Connected: true},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &Adapter{accountID: "signal-primary", poller: tc.poller}
			result, err := adapter.SendMedia(context.Background(), bridge.MediaRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
				Reader:       strings.NewReader("media"),
				Size:         int64(len("media")),
			})
			if result != (bridge.SendResult{}) {
				t.Fatalf("SendMedia() result = %+v, want zero", result)
			}
			var operationError bridge.OpError
			if !errors.As(err, &operationError) {
				t.Fatalf("SendMedia() error = %v (%T), want bridge.OpError", err, err)
			}
			if operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != bridge.DispatchNotCalled ||
				operationError.Operation != "send_media" ||
				operationError.Fingerprint != "signal_not_connected" {
				t.Fatalf("SendMedia() OpError = %+v, want classified not-connected pre-call failure", operationError)
			}
			if fake, ok := tc.poller.(*fakePoller); ok && fake.mediaCallCount() != 0 {
				t.Fatalf("SendMediaRequest calls = %d, want 0 while not ready", fake.mediaCallCount())
			}
		})
	}
}

func TestSendMediaMapsRetainedTimestampAndRequest(t *testing.T) {
	poller := newFakePoller()
	poller.status = signallive.StatusSnapshot{
		Connected: true,
		Paired:    true,
		Account:   "+15551230000",
	}
	poller.mediaTimestamp = 1700000000123
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	content := []byte("signal-media-content")

	result, err := adapter.SendMedia(context.Background(), bridge.MediaRequest{
		AccountID:    "signal-primary",
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Reader:       bytes.NewReader(content),
		Size:         int64(len(content)),
		Filename:     "photo.png",
		MIME:         "image/png",
		Caption:      "signal photo",
		ReplyTo:      &bridge.MessageRef{RemoteID: "signal:1700000000000"},
		RequestID:    "local-dedupe-only",
	})
	if err != nil {
		t.Fatalf("SendMedia() error = %v", err)
	}
	if result.RemoteMessageID != strconv.FormatInt(poller.mediaTimestamp, 10) ||
		result.EchoExpected || !result.AcceptedAt.IsZero() {
		t.Fatalf("SendMedia() result = %+v, want canonical timestamp ID without echo", result)
	}
	request := poller.lastMediaRequest()
	if request.conversationID != "signal:+15551234567" ||
		request.size != int64(len(content)) ||
		request.filename != "photo.png" ||
		request.mime != "image/png" ||
		request.caption != "signal photo" ||
		request.reply != (signallive.ReplyTarget{RemoteID: "signal:1700000000000"}) ||
		!bytes.Equal(request.content, content) {
		t.Fatalf("retained SendMediaRequest = %+v, want mapped MediaRequest", request)
	}
}

func TestSendMediaClassifiesPreCallAndCommandFailures(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantDispatch bridge.DispatchCertainty
	}{
		{
			name:         "local attachment preparation",
			err:          errors.New("write Signal attachment temp file: disk full"),
			wantDispatch: bridge.DispatchNotCalled,
		},
		{
			name: "signal-cli command",
			err:  signallive.NewCommandError("send Signal media: recipient is not registered"),
		},
		{
			name: "structured all-recipient failure",
			err: &fakeSignalSendNotDispatchedError{err: signallive.NewCommandError(
				"send Signal media: every recipient failed",
			)},
			wantDispatch: bridge.DispatchNotCalled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			poller.status = signallive.StatusSnapshot{
				Connected: true,
				Paired:    true,
				Account:   "+15551230000",
			}
			poller.mediaErr = tc.err
			adapter := &Adapter{accountID: "signal-primary", poller: poller}

			_, err := adapter.SendMedia(context.Background(), bridge.MediaRequest{
				AccountID:    "signal-primary",
				Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
				Reader:       strings.NewReader("media"),
				Size:         int64(len("media")),
			})
			var operationError bridge.OpError
			if !errors.As(err, &operationError) {
				t.Fatalf("SendMedia() error = %v (%T), want bridge.OpError", err, err)
			}
			if operationError.Class != bridge.FailureTransient ||
				operationError.Dispatch != tc.wantDispatch ||
				operationError.Operation != "send_media" ||
				operationError.Fingerprint != "signal_send_media_failed" ||
				!errors.Is(operationError.Cause, tc.err) {
				t.Fatalf("SendMedia() OpError = %+v, want transient classified failure with dispatch %q", operationError, tc.wantDispatch)
			}
			if got := poller.appliedCount(); got != 0 {
				t.Fatalf("recipient/local send failure applied %d lifecycle transitions, want 0", got)
			}
		})
	}
}

func TestSendMediaRoutesCommandFailuresThroughGuardedLifecycleReporting(t *testing.T) {
	t.Run("recipient failure leaves receive generation running", func(t *testing.T) {
		poller := newFakePoller()
		poller.status = signallive.StatusSnapshot{
			Connected: true,
			Paired:    true,
			Account:   "+15551230000",
		}
		poller.mediaErr = &fakeSignalSendNotDispatchedError{err: signallive.NewCommandError(
			"send Signal media: user +15551234567 is not registered",
		)}
		adapter := &Adapter{accountID: "signal-primary", poller: poller}
		run, err := adapter.Start(context.Background(), bridge.StartRequest{
			AccountID:  "signal-primary",
			Generation: 1,
		}, nil)
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		receiveValue(t, poller.started, "retained poller start")
		t.Cleanup(func() { stopAdapterRun(t, run) })

		if _, err := adapter.SendMedia(context.Background(), bridge.MediaRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Reader:       strings.NewReader("media"),
			Size:         int64(len("media")),
		}); err == nil {
			t.Fatal("SendMedia() error = nil, want recipient command failure")
		}
		select {
		case terminal := <-run.Done():
			t.Fatalf("recipient media failure terminated receive generation: %v", terminal)
		default:
		}
		if got := poller.appliedCount(); got != 0 {
			t.Fatalf("recipient media failure applied %d lifecycle transitions, want 0", got)
		}
	})

	t.Run("local account failure retires only transiently", func(t *testing.T) {
		poller := newFakePoller()
		poller.status = signallive.StatusSnapshot{
			Connected: true,
			Paired:    true,
			Account:   "+15551230000",
		}
		poller.mediaErr = signallive.NewCommandError("send Signal media: authorization failed")
		adapter := &Adapter{accountID: "signal-primary", poller: poller}
		run, err := adapter.Start(context.Background(), bridge.StartRequest{
			AccountID:  "signal-primary",
			Generation: 1,
		}, nil)
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		receiveValue(t, poller.started, "retained poller start")

		if _, err := adapter.SendMedia(context.Background(), bridge.MediaRequest{
			Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
			Reader:       strings.NewReader("media"),
			Size:         int64(len("media")),
		}); err == nil {
			t.Fatal("SendMedia() error = nil, want local-account command failure")
		}
		terminal := receiveValue(t, run.Done(), "guarded media-send terminal")
		assertOpError(t, terminal, bridge.FailureTransient, "signal_send_account_check")
		if got := poller.appliedCount(); got != 1 {
			t.Fatalf("local-account media failure status projections = %d, want one transient projection", got)
		}
	})
}

func TestRunTranslatesRetainedPollerSignals(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	sink := &recordingSink{beats: make(chan recordedBeat, 1)}

	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 7,
	}, sink)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { stopAdapterRun(t, run) })
	retained := receiveValue(t, poller.started, "retained poller start")

	assertChannelOpen(t, run.Ready(), "before retained poller readiness")
	retained.markReady()
	select {
	case <-run.Ready():
	case <-time.After(signalAdapterTestTimeout):
		t.Fatal("adapter Ready did not follow retained poller Ready")
	}

	activity := signallive.PollerActivity{
		At:     time.Now().Add(time.Hour),
		Detail: "receive_batch",
	}
	retained.emitActivity(activity)
	beat := receiveValue(t, sink.beats, "retained poller activity beat")
	if beat.generation != 7 || !beat.at.Equal(activity.At) || beat.detail != activity.Detail {
		t.Fatalf("Beat = %+v, want generation 7 and activity %+v", beat, activity)
	}

	probeContext, probeCancel := context.WithTimeout(context.Background(), signalAdapterTestTimeout)
	defer probeCancel()
	liveness, err := run.Probe(probeContext)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if !liveness.AliveAt.Equal(activity.At) || liveness.Detail != activity.Detail {
		t.Fatalf("Probe() = %+v, want activity %+v", liveness, activity)
	}

	retained.complete(signallive.PollerExit{
		Kind:        signallive.PollerFailureTransient,
		Operation:   "receive",
		Fingerprint: signallive.SignalReceiveFailureFingerprint,
		Err:         errors.New("receive failed repeatedly"),
	})
	terminal := receiveValue(t, run.Done(), "adapter terminal result")
	assertOpError(t, terminal, bridge.FailureTransient, signallive.SignalReceiveFailureFingerprint)
	if _, ok := <-run.Done(); ok {
		t.Fatal("adapter Done remained open after its one terminal result")
	}
	if got := retained.stopCount(); got != 1 {
		t.Fatalf("retained poller join calls after natural exit = %d, want 1", got)
	}
}

func TestAdapterRegistersIngressBeforeStartPollerAndUnregistersAtTerminal(t *testing.T) {
	poller := newFakePoller()
	poller.startAccount = "+15551230000"
	poller.startLine = []byte(`{"account":"+15551230000","envelope":{"sourceServiceId":"9f4b50e3-ebf2-413c-a856-161756a6161a","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"startup WAL"}}}`)
	poller.startResolvedSource = "+15551234567"
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	sink := &recordingSink{ingress: make(chan bridge.RawIngressRecord, 1)}

	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 17,
	}, sink)
	if err != nil {
		t.Fatalf("Start(): %v", err)
	}
	record := receiveValue(t, sink.ingress, "startup Signal ingress")
	if record.AccountID != "signal-primary" || record.Generation != 17 ||
		record.Codec != "signal.jsonrpc" || record.CodecVersion != 1 {
		t.Fatalf("startup ingress = %+v, want stamped generation and Signal codec", record)
	}
	var frame struct {
		Line                json.RawMessage `json:"line"`
		ResolvedSource      string          `json:"resolved_source"`
		ResolvedDestination string          `json:"resolved_destination"`
	}
	if err := json.Unmarshal(record.Payload, &frame); err != nil {
		t.Fatalf("json.Unmarshal(Signal frame): %v", err)
	}
	if !bytes.Equal(frame.Line, poller.startLine) || frame.ResolvedSource != "+15551234567" ||
		frame.ResolvedDestination != "" {
		t.Fatalf("captured frame = %+v, want raw line plus canonical source", frame)
	}
	if record.DedupeKey != "env:9f4b50e3-ebf2-413c-a856-161756a6161a:1700000000123" {
		t.Fatalf("dedupe key = %q, want raw ACI identity", record.DedupeKey)
	}

	poller.mu.Lock()
	order := append([]string(nil), poller.startOrder...)
	poller.mu.Unlock()
	if len(order) < 2 || order[0] != "observe" || order[1] != "start" {
		t.Fatalf("poller order = %v, want observer registered before StartPoller", order)
	}

	stopAdapterRun(t, run)
	poller.mu.Lock()
	observer := poller.ingress
	unregistered := poller.unregistered
	poller.mu.Unlock()
	if observer != nil || unregistered != 1 {
		t.Fatalf("terminal observer = %v unregister calls = %d, want cleared exactly once", observer != nil, unregistered)
	}
}

func TestAdapterRoutesTypingOnlyIngressToEphemeralSink(t *testing.T) {
	poller := newFakePoller()
	poller.startAccount = "+15551230000"
	poller.startLine = []byte(`{"account":"+15551230000","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"typingMessage":{"action":"started"}}}`)
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	sink := &recordingSink{
		ingress:   make(chan bridge.RawIngressRecord, 1),
		ephemeral: make(chan bridge.EphemeralEvent, 1),
	}

	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 23,
	}, sink)
	if err != nil {
		t.Fatalf("Start(): %v", err)
	}
	t.Cleanup(func() { stopAdapterRun(t, run) })
	event := receiveValue(t, sink.ephemeral, "Signal typing event")
	if event.AccountID != "signal-primary" || event.Generation != 23 ||
		event.Typing == nil || event.Typing.RemoteConversationID != "signal:+15551234567" {
		t.Fatalf("typing event = %+v, want stamped ephemeral Signal event", event)
	}
	select {
	case record := <-sink.ingress:
		t.Fatalf("typing-only envelope appended durable ingress: %+v", record)
	default:
	}
}

func TestAdapterIngressFailureDoesNotTerminateGeneration(t *testing.T) {
	poller := newFakePoller()
	poller.startAccount = "+15551230000"
	poller.startLine = []byte(`{"account":"+15551230000","envelope":{"source":"+15551234567","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"legacy continues"}}}`)
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	wantErr := errors.New("durable sink unavailable")
	sink := &recordingSink{
		ingress:   make(chan bridge.RawIngressRecord, 1),
		appendErr: wantErr,
	}

	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 31,
	}, sink)
	if err != nil {
		t.Fatalf("Start(): %v", err)
	}
	t.Cleanup(func() { stopAdapterRun(t, run) })
	receiveValue(t, sink.ingress, "failed durable append")
	if got := adapter.ingressFailures.Load(); got != 1 {
		t.Fatalf("ingress failure count = %d, want 1", got)
	}
	poller.mu.Lock()
	reported := append([]error(nil), poller.ingressErrors...)
	poller.mu.Unlock()
	if len(reported) != 1 || !errors.Is(reported[0], wantErr) {
		t.Fatalf("reported ingress errors = %v, want %v", reported, wantErr)
	}
	select {
	case terminal := <-run.Done():
		t.Fatalf("ingress failure terminated generation: %v", terminal)
	default:
	}
}

func TestAdapterStartFailureUnregistersIngress(t *testing.T) {
	poller := newFakePoller()
	poller.startErr = errors.New("poller start failed")
	adapter := &Adapter{accountID: "signal-primary", poller: poller}

	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 1,
	}, &recordingSink{})
	if run != nil {
		t.Fatalf("Start() run = %T, want nil", run)
	}
	assertOpError(t, err, bridge.FailureTransient, "signal_start_failed")
	poller.mu.Lock()
	observer := poller.ingress
	unregistered := poller.unregistered
	poller.mu.Unlock()
	if observer != nil || unregistered != 1 {
		t.Fatalf("failed-start observer = %v unregister calls = %d, want cleared once", observer != nil, unregistered)
	}
}

func TestStaleSignalIngressCallbackIsBenignAtGenerationFence(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	clock := newManualClock(signalAdapterTestEpoch)
	downstream := &recordingSink{ingress: make(chan bridge.RawIngressRecord, 2)}
	supervisor, err := bridge.NewSupervisor(
		"signal-primary",
		bridge.PlatformSignal,
		adapter,
		signalSupervisorTestPolicy(),
		clock,
		midpointRandom{},
		bridge.WithConnectionSink(downstream),
	)
	if err != nil {
		t.Fatalf("NewSupervisor(): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), signalAdapterTestTimeout)
		defer cancel()
		if err := supervisor.Stop(ctx); err != nil {
			t.Errorf("Supervisor.Stop(): %v", err)
		}
	})

	startSupervisor(t, supervisor)
	firstRun := readyNextGeneration(t, supervisor, poller, 1)
	poller.mu.Lock()
	oldObserver := poller.ingressHistory[0]
	poller.mu.Unlock()
	firstRun.complete(signallive.PollerExit{
		Kind:        signallive.PollerFailureTransient,
		Operation:   "receive",
		Fingerprint: signallive.SignalReceiveFailureFingerprint,
		Err:         errors.New("retry generation"),
	})
	backoff := awaitSnapshot(t, supervisor, "generation one backoff", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateBackoff && snapshot.Generation == 1
	})
	clock.Advance(backoff.RetryAt.Sub(clock.Now()))
	readyNextGeneration(t, supervisor, poller, 2)

	oldObserver(
		"+15551230000",
		[]byte(`{"account":"+15551230000","envelope":{"source":"+15551234567","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"late generation one"}}}`),
		"",
		"",
	)
	select {
	case record := <-downstream.ingress:
		t.Fatalf("stale generation reached downstream sink: %+v", record)
	case <-time.After(25 * time.Millisecond):
	}
	if got := adapter.ingressFailures.Load(); got != 0 {
		t.Fatalf("benign stale callback counted as ingress failure: %d", got)
	}
	if snapshot := supervisor.Snapshot(); snapshot.State != bridge.StateOnline || snapshot.Generation != 2 {
		t.Fatalf("snapshot after stale callback = %+v, want online generation 2", snapshot)
	}
}

func TestAdapterStartIsSingleFlight(t *testing.T) {
	poller := newFakePoller()
	poller.startEntered = make(chan struct{}, 1)
	poller.startRelease = make(chan struct{})
	adapter := &Adapter{accountID: "signal-primary", poller: poller}

	type startResult struct {
		run bridge.Run
		err error
	}
	firstResult := make(chan startResult, 1)
	go func() {
		run, err := adapter.Start(context.Background(), bridge.StartRequest{
			AccountID:  "signal-primary",
			Generation: 1,
		}, nil)
		firstResult <- startResult{run: run, err: err}
	}()
	receiveValue(t, poller.startEntered, "first StartPoller admission")

	second, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 2,
	}, nil)
	if second != nil {
		t.Fatalf("overlapping Start() run = %T, want nil", second)
	}
	assertOpError(t, err, bridge.FailureMisconfigured, "overlapping_signal_generation")
	if got := poller.startCount(); got != 1 {
		t.Fatalf("StartPoller calls while first start is admitted = %d, want 1", got)
	}

	close(poller.startRelease)
	first := receiveValue(t, firstResult, "first adapter Start result")
	if first.err != nil {
		t.Fatalf("first Start() error = %v", first.err)
	}
	if first.run == nil {
		t.Fatal("first Start() run = nil")
	}
	stopAdapterRun(t, first.run)
}

func TestAdapterStartDoesNotWaitForReady(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}

	returned := make(chan bridge.Run, 1)
	errorsReturned := make(chan error, 1)
	go func() {
		run, err := adapter.Start(context.Background(), bridge.StartRequest{
			AccountID:  "signal-primary",
			Generation: 1,
		}, nil)
		if err != nil {
			errorsReturned <- err
			return
		}
		returned <- run
	}()

	var run bridge.Run
	select {
	case err := <-errorsReturned:
		t.Fatalf("Start() error = %v", err)
	case run = <-returned:
	case <-time.After(signalAdapterTestTimeout):
		t.Fatal("Start blocked waiting for retained poller Ready")
	}
	assertChannelOpen(t, run.Ready(), "after non-blocking Start return")
	stopAdapterRun(t, run)
}

func TestPollerTerminalOutranksRacingTransientSendFailure(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	retained := receiveValue(t, poller.started, "retained poller start")
	retained.setStopExit(signallive.PollerExit{
		Kind:        signallive.PollerFailureUpgrade,
		Operation:   "receive",
		Fingerprint: "incoming_message_get_sender_content_null",
		Err:         errors.New("signal-cli poison envelope"),
	})

	if reported := adapter.ReportError(signallive.NewCommandError("send failed: authorization failed")); !reported {
		t.Fatal("ReportError() rejected an admitted local-account send failure")
	}
	terminal := receiveValue(t, run.Done(), "arbitrated terminal result")
	assertOpError(
		t,
		terminal,
		bridge.FailureUpgradeRequired,
		"incoming_message_get_sender_content_null",
	)
	if got := poller.appliedCount(); got != 0 {
		t.Fatalf("send failure status projections after poller terminal won = %d, want 0", got)
	}
}

func TestStrongestAlreadyAdmittedSendFailureWins(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	started, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	receiveValue(t, poller.started, "retained poller start")
	r := started.(*run)
	if !r.admitCallback() || !r.admitCallback() {
		t.Fatal("failed to admit send callbacks before terminal selection")
	}
	transientExit := signallive.PollerExit{
		Kind:        signallive.PollerFailureTransient,
		Operation:   "send",
		Fingerprint: "signal_send_failed",
		Err:         errors.New("temporary send failure"),
	}
	reauthExit := signallive.PollerExit{
		Kind:        signallive.PollerFailureReauth,
		Operation:   "send",
		Fingerprint: signallive.SignalAccountInvalidFingerprint,
		Err:         errors.New("account is not registered"),
	}
	r.requestFinish(terminalCandidate{
		err:      classifyPollerExit(transientExit),
		sendExit: &transientExit,
	})
	r.requestFinish(terminalCandidate{
		err:      classifyPollerExit(reauthExit),
		sendExit: &reauthExit,
	})
	r.callbacks.Done()
	r.callbacks.Done()

	terminal := receiveValue(t, started.Done(), "strongest send terminal result")
	assertOpError(
		t,
		terminal,
		bridge.FailureReauthRequired,
		signallive.SignalAccountInvalidFingerprint,
	)
	if got := poller.appliedCount(); got != 1 {
		t.Fatalf("winning send status projections = %d, want 1", got)
	}
}

// A send can fail for many reasons that do NOT indict the local Signal account:
// an unregistered *recipient* (whose "not registered" text is identical to an
// unregistered local account), an untrusted-identity change, a group-permission
// denial, a rate/proof challenge, or a plain network blip. None of these may
// retire the healthy receive generation — the account-scoped receive probe owns
// account validity. Regression for the C6 D1/D2 send-classification defect.
func TestReportErrorIgnoresRecipientAndNonAccountSendFailures(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"unregistered recipient", "send failed: Untrusted or not registered: user +15551230000 is not registered"},
		{"untrusted identity", "send failed: Untrusted identity key for +15551230000"},
		{"group permission", "send failed: User is not authorized to send to this group"},
		{"rate limited", "send failed: Rate limit challenge required (proof of work)"},
		{"network blip", "send failed: Connection reset by peer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			poller := newFakePoller()
			adapter := &Adapter{accountID: "signal-primary", poller: poller}
			run, err := adapter.Start(context.Background(), bridge.StartRequest{
				AccountID:  "signal-primary",
				Generation: 1,
			}, nil)
			if err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			receiveValue(t, poller.started, "retained poller start")
			t.Cleanup(func() { stopAdapterRun(t, run) })

			if reported := adapter.ReportError(signallive.NewCommandError(tc.text)); reported {
				t.Fatalf("ReportError(%q) acted on a non-account send failure", tc.text)
			}
			select {
			case terminal := <-run.Done():
				t.Fatalf("ignored send failure produced terminal %v", terminal)
			default:
			}
			if got := poller.appliedCount(); got != 0 {
				t.Fatalf("status projections after ignored send failure = %d, want 0", got)
			}
		})
	}
}

// An unambiguous local-account send failure ("authorization failed" / "invalid
// account") is worth a nudge, but only as a *transient* bounce — never reauth.
// The next generation's account-scoped probe, not this send's text, is what
// parks reauth, so a send can never by itself drive the bridge to Blocked.
func TestReportErrorTransientlyReportsLocalAccountSendFailure(t *testing.T) {
	for _, text := range []string{
		"send failed: authorization failed",
		"send failed: invalid account",
	} {
		t.Run(text, func(t *testing.T) {
			poller := newFakePoller()
			adapter := &Adapter{accountID: "signal-primary", poller: poller}
			run, err := adapter.Start(context.Background(), bridge.StartRequest{
				AccountID:  "signal-primary",
				Generation: 1,
			}, nil)
			if err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			receiveValue(t, poller.started, "retained poller start")
			t.Cleanup(func() { stopAdapterRun(t, run) })

			if reported := adapter.ReportError(signallive.NewCommandError(text)); !reported {
				t.Fatalf("ReportError(%q) ignored a local-account send failure", text)
			}
			// FailureTransient + signal_send_account_check IS the proof it is not
			// reauth/signal_account_invalid — the probe, not the send, owns reauth.
			terminal := receiveValue(t, run.Done(), "local-account send terminal")
			assertOpError(t, terminal, bridge.FailureTransient, "signal_send_account_check")
		})
	}
}

// End to end: texting a number that is not on Signal must not disturb the live
// receive loop. The supervised generation stays Online — no reconnect, no
// projection, and never Blocked or needs-reauth.
func TestSupervisorKeepsReceivingThroughUnregisteredRecipientSend(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	clock := newManualClock(signalAdapterTestEpoch)
	supervisor := newSignalTestSupervisor(t, adapter, signalSupervisorTestPolicy(), clock)

	startSupervisor(t, supervisor)
	readyNextGeneration(t, supervisor, poller, 1)

	if reported := adapter.ReportError(signallive.NewCommandError(
		"send failed: user +15551230000 is not registered",
	)); reported {
		t.Fatal("ReportError() acted on an unregistered-recipient send failure")
	}

	syncSupervisor(t, supervisor)
	if got := poller.startCount(); got != 1 {
		t.Fatalf("StartPoller calls after recipient send failure = %d, want 1", got)
	}
	if got := poller.appliedCount(); got != 0 {
		t.Fatalf("status projections after recipient send failure = %d, want 0", got)
	}
	snapshot := supervisor.Snapshot()
	if snapshot.State != bridge.StateOnline || snapshot.Generation != 1 {
		t.Fatalf("snapshot after recipient send failure = %+v, want online generation 1", snapshot)
	}
	if snapshot.ErrorClass == bridge.FailureReauthRequired ||
		snapshot.ErrorFingerprint == signallive.SignalAccountInvalidFingerprint {
		t.Fatalf("recipient send failure produced reauth: %+v", snapshot)
	}
}

func TestSupervisorReceiveFailureRetriesBeyondFingerprintThreshold(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	clock := newManualClock(signalAdapterTestEpoch)
	policy := signalSupervisorTestPolicy()
	policy.MaxSameFingerprint = 2
	supervisor := newSignalTestSupervisor(t, adapter, policy, clock)

	startSupervisor(t, supervisor)
	retained := readyNextGeneration(t, supervisor, poller, 1)
	for generation := bridge.Generation(1); generation <= 3; generation++ {
		retained.complete(signallive.PollerExit{
			Kind:        signallive.PollerFailureTransient,
			Operation:   "receive",
			Fingerprint: signallive.SignalReceiveFailureFingerprint,
			Err:         errors.New("signal-cli receive failed repeatedly"),
		})
		backoff := awaitSnapshot(t, supervisor, "transient receive backoff", func(snapshot bridge.Snapshot) bool {
			return snapshot.Generation == generation && snapshot.State == bridge.StateBackoff
		})
		if backoff.ErrorClass != bridge.FailureTransient ||
			backoff.ErrorFingerprint != signallive.SignalReceiveFailureFingerprint {
			t.Fatalf("generation %d backoff = %+v", generation, backoff)
		}
		clock.Advance(backoff.RetryAt.Sub(clock.Now()))
		retained = readyNextGeneration(t, supervisor, poller, generation+1)
	}

	if got := poller.startCount(); got != 4 {
		t.Fatalf("StartPoller calls after three identical transient failures = %d, want 4", got)
	}
	if snapshot := supervisor.Snapshot(); snapshot.State != bridge.StateOnline || snapshot.Generation != 4 {
		t.Fatalf("snapshot after transient retries = %+v, want online generation 4", snapshot)
	}
}

func TestSupervisorParksTerminalSignalFailuresWithoutReconnectChurn(t *testing.T) {
	tests := []struct {
		name        string
		exit        signallive.PollerExit
		wantClass   bridge.FailureClass
		fingerprint string
	}{
		{
			name: "account invalid requires re-pair",
			exit: signallive.PollerExit{
				Kind:        signallive.PollerFailureReauth,
				Operation:   "probe_account",
				Fingerprint: signallive.SignalAccountInvalidFingerprint,
				Err:         errors.New("account is not registered"),
			},
			wantClass:   bridge.FailureReauthRequired,
			fingerprint: signallive.SignalAccountInvalidFingerprint,
		},
		{
			name: "old signal-cli version",
			exit: signallive.PollerExit{
				Kind:        signallive.PollerFailureUpgrade,
				Operation:   "version_gate",
				Fingerprint: signallive.SignalCLIVersionFingerprint,
				Err:         errors.New("signal-cli is below the minimum version"),
			},
			wantClass:   bridge.FailureUpgradeRequired,
			fingerprint: signallive.SignalCLIVersionFingerprint,
		},
		{
			name: "getSender poison circuit",
			exit: signallive.PollerExit{
				Kind:        signallive.PollerFailureUpgrade,
				Operation:   "receive",
				Fingerprint: "incoming_message_get_sender_content_null",
				Err:         errors.New("IncomingMessageHandler.getSender content is null"),
			},
			wantClass:   bridge.FailureUpgradeRequired,
			fingerprint: "incoming_message_get_sender_content_null",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			poller := newFakePoller()
			adapter := &Adapter{accountID: "signal-primary", poller: poller}
			clock := newManualClock(signalAdapterTestEpoch)
			supervisor := newSignalTestSupervisor(t, adapter, signalSupervisorTestPolicy(), clock)

			startSupervisor(t, supervisor)
			retained := readyNextGeneration(t, supervisor, poller, 1)
			retained.complete(test.exit)
			blocked := awaitSnapshot(t, supervisor, "blocked terminal failure", func(snapshot bridge.Snapshot) bool {
				return snapshot.State == bridge.StateBlocked
			})
			if blocked.ErrorClass != test.wantClass || blocked.ErrorFingerprint != test.fingerprint {
				t.Fatalf("blocked snapshot = %+v, want class %q fingerprint %q", blocked, test.wantClass, test.fingerprint)
			}

			clock.Advance(7 * 24 * time.Hour)
			syncSupervisor(t, supervisor)
			if got := poller.startCount(); got != 1 {
				t.Fatalf("StartPoller calls after a week parked = %d, want 1", got)
			}
			if snapshot := supervisor.Snapshot(); snapshot.State != bridge.StateBlocked || snapshot.Generation != 1 {
				t.Fatalf("snapshot after parked clock advance = %+v", snapshot)
			}
		})
	}
}

func TestSupervisorLeavesExpiredPairingUnpairedWithoutReconnectChurn(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{accountID: "signal-primary", poller: poller}
	clock := newManualClock(signalAdapterTestEpoch)
	supervisor := newSignalTestSupervisor(t, adapter, signalSupervisorTestPolicy(), clock)

	startSupervisor(t, supervisor)
	retained := receiveValue(t, poller.started, "pairing poller start")
	retained.complete(signallive.PollerExit{
		Kind:        signallive.PollerFailureUnpaired,
		Operation:   "pair",
		Fingerprint: signallive.SignalPairingIncompleteFingerprint,
		Err:         errors.New("Signal link QR expired"),
	})
	unpaired := awaitSnapshot(t, supervisor, "unpaired pairing expiry", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateUnpaired
	})
	if unpaired.ErrorClass != bridge.FailureUnpaired ||
		unpaired.ErrorFingerprint != signallive.SignalPairingIncompleteFingerprint ||
		!unpaired.RetryAt.IsZero() {
		t.Fatalf("unpaired snapshot = %+v", unpaired)
	}

	clock.Advance(7 * 24 * time.Hour)
	syncSupervisor(t, supervisor)
	if got := poller.startCount(); got != 1 {
		t.Fatalf("StartPoller calls after a week unpaired = %d, want 1", got)
	}
	if snapshot := supervisor.Snapshot(); snapshot.State != bridge.StateUnpaired {
		t.Fatalf("snapshot after unpaired clock advance = %+v", snapshot)
	}
}

type fakePoller struct {
	mu                       sync.Mutex
	ingressID                uint64
	ingress                  func(account string, line []byte, resolvedSource string, resolvedDestination string)
	ingressHistory           []func(account string, line []byte, resolvedSource string, resolvedDestination string)
	ingressLine              func(signallive.IngressLine)
	unregistered             int
	startAccount             string
	startLine                []byte
	startResolvedSource      string
	startResolvedDestination string
	startOrder               []string
	startErr                 error
	ingressErrors            []error
	starts                   int
	runs                     []*fakePollerRun
	started                  chan *fakePollerRun
	startEntered             chan struct{}
	startRelease             chan struct{}
	applied                  []signallive.PollerExit
	fingerprint              string
	status                   signallive.StatusSnapshot
	textCalls                []fakeTextRequest
	textTimestamp            int64
	textErr                  error
	reactionCalls            []fakeReactionRequest
	reactionErr              error
	mediaCalls               []fakeMediaRequest
	mediaTimestamp           int64
	mediaErr                 error
	downloadCalls            []fakeDownloadRequest
	downloadData             []byte
	downloadMIME             string
	downloadErr              error
}

type fakeTextRequest struct {
	conversationID string
	body           string
	reply          signallive.ReplyTarget
}

type fakeReactionRequest struct {
	conversationID string
	target         signallive.ReactionTarget
	emoji          string
	action         string
}

type fakeMediaRequest struct {
	conversationID string
	content        []byte
	size           int64
	filename       string
	mime           string
	caption        string
	reply          signallive.ReplyTarget
}

type fakeDownloadRequest struct {
	account      string
	kind         string
	attachmentID string
	path         string
	target       string
	isGroup      bool
}

type fakeSignalSendNotDispatchedError struct {
	err error
}

func (e *fakeSignalSendNotDispatchedError) Error() string { return e.err.Error() }

func (e *fakeSignalSendNotDispatchedError) Unwrap() error { return e.err }

func (*fakeSignalSendNotDispatchedError) SignalSendNotDispatched() {}

func newFakePoller() *fakePoller {
	return &fakePoller{started: make(chan *fakePollerRun, 16)}
}

// ObserveIngressLine registers through ObserveIngress, as the real bridge
// does, so tests that drive the four-argument observer keep working; tests
// that need attachment errors call ingressLine.
func (p *fakePoller) ObserveIngressLine(observer func(signallive.IngressLine)) func() {
	var legacy func(account string, line []byte, resolvedSource string, resolvedDestination string)
	if observer != nil {
		legacy = func(account string, line []byte, resolvedSource string, resolvedDestination string) {
			observer(signallive.IngressLine{
				Account:             account,
				Line:                line,
				ResolvedSource:      resolvedSource,
				ResolvedDestination: resolvedDestination,
			})
		}
	}
	unregister := p.ObserveIngress(legacy)
	p.mu.Lock()
	p.ingressLine = observer
	p.mu.Unlock()
	return func() {
		unregister()
		p.mu.Lock()
		if p.ingress == nil {
			p.ingressLine = nil
		}
		p.mu.Unlock()
	}
}

func (p *fakePoller) ObserveIngress(observer func(
	account string,
	line []byte,
	resolvedSource string,
	resolvedDestination string,
)) func() {
	p.mu.Lock()
	p.ingressID++
	registrationID := p.ingressID
	p.ingress = observer
	p.ingressHistory = append(p.ingressHistory, observer)
	p.startOrder = append(p.startOrder, "observe")
	p.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.unregistered++
			if p.ingressID == registrationID {
				p.ingress = nil
			}
			p.mu.Unlock()
		})
	}
}

func (p *fakePoller) StartPoller(ctx context.Context) (signallive.PollerRun, error) {
	p.mu.Lock()
	p.starts++
	entered := p.startEntered
	release := p.startRelease
	observer := p.ingress
	startAccount := p.startAccount
	startLine := bytes.Clone(p.startLine)
	startResolvedSource := p.startResolvedSource
	startResolvedDestination := p.startResolvedDestination
	startErr := p.startErr
	p.startOrder = append(p.startOrder, "start")
	p.mu.Unlock()
	if observer != nil && len(startLine) > 0 {
		observer(startAccount, startLine, startResolvedSource, startResolvedDestination)
	}
	if startErr != nil {
		return nil, startErr
	}
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	run := newFakePollerRun()
	p.mu.Lock()
	p.runs = append(p.runs, run)
	p.mu.Unlock()
	select {
	case p.started <- run:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return run, nil
}

func (p *fakePoller) ReportIngressError(err error) {
	p.mu.Lock()
	p.ingressErrors = append(p.ingressErrors, err)
	p.mu.Unlock()
}

func (p *fakePoller) Status() signallive.StatusSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

func (p *fakePoller) SendTextRequest(conversationID, body string, reply signallive.ReplyTarget) (int64, error) {
	p.mu.Lock()
	p.textCalls = append(p.textCalls, fakeTextRequest{
		conversationID: conversationID,
		body:           body,
		reply:          reply,
	})
	timestamp, err := p.textTimestamp, p.textErr
	p.mu.Unlock()
	return timestamp, err
}

func (p *fakePoller) SendEditRequest(conversationID, targetRemoteID, body string, reply signallive.ReplyTarget) (int64, error) {
	p.mu.Lock()
	p.textCalls = append(p.textCalls, fakeTextRequest{
		conversationID: conversationID,
		body:           body,
		reply:          reply,
	})
	timestamp, err := p.textTimestamp, p.textErr
	p.mu.Unlock()
	return timestamp, err
}

func (p *fakePoller) textCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.textCalls)
}

func (p *fakePoller) lastTextRequest() fakeTextRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.textCalls) == 0 {
		return fakeTextRequest{}
	}
	return p.textCalls[len(p.textCalls)-1]
}

func (p *fakePoller) SendReactionRequest(
	conversationID string,
	target signallive.ReactionTarget,
	emoji, action string,
) error {
	p.mu.Lock()
	p.reactionCalls = append(p.reactionCalls, fakeReactionRequest{
		conversationID: conversationID,
		target:         target,
		emoji:          emoji,
		action:         action,
	})
	err := p.reactionErr
	p.mu.Unlock()
	return err
}

func (p *fakePoller) reactionCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reactionCalls)
}

func (p *fakePoller) lastReactionRequest() fakeReactionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.reactionCalls) == 0 {
		return fakeReactionRequest{}
	}
	return p.reactionCalls[len(p.reactionCalls)-1]
}

func (p *fakePoller) SendMediaRequest(
	conversationID string,
	content io.Reader,
	size int64,
	filename, mime, caption string,
	reply signallive.ReplyTarget,
) (int64, error) {
	data, readErr := io.ReadAll(content)
	p.mu.Lock()
	p.mediaCalls = append(p.mediaCalls, fakeMediaRequest{
		conversationID: conversationID,
		content:        data,
		size:           size,
		filename:       filename,
		mime:           mime,
		caption:        caption,
		reply:          reply,
	})
	timestamp, sendErr := p.mediaTimestamp, p.mediaErr
	p.mu.Unlock()
	if readErr != nil {
		return 0, readErr
	}
	return timestamp, sendErr
}

func (p *fakePoller) mediaCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.mediaCalls)
}

func (p *fakePoller) lastMediaRequest() fakeMediaRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.mediaCalls) == 0 {
		return fakeMediaRequest{}
	}
	return p.mediaCalls[len(p.mediaCalls)-1]
}

func (p *fakePoller) DownloadMediaRef(
	account, kind, attachmentID, path, target string,
	isGroup bool,
) ([]byte, string, error) {
	p.mu.Lock()
	p.downloadCalls = append(p.downloadCalls, fakeDownloadRequest{
		account:      account,
		kind:         kind,
		attachmentID: attachmentID,
		path:         path,
		target:       target,
		isGroup:      isGroup,
	})
	data := append([]byte(nil), p.downloadData...)
	mimeType, err := p.downloadMIME, p.downloadErr
	p.mu.Unlock()
	return data, mimeType, err
}

func (p *fakePoller) downloadCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.downloadCalls)
}

func (p *fakePoller) lastDownloadRequest() fakeDownloadRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.downloadCalls) == 0 {
		return fakeDownloadRequest{}
	}
	return p.downloadCalls[len(p.downloadCalls)-1]
}

func (p *fakePoller) ApplyPollerFailure(exit signallive.PollerExit) {
	p.mu.Lock()
	p.applied = append(p.applied, exit)
	p.mu.Unlock()
}

func (p *fakePoller) appliedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.applied)
}

func (p *fakePoller) InputFingerprint() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fingerprint
}

func (*fakePoller) UnpairContext(context.Context) error { return nil }

func (p *fakePoller) startCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts
}

type fakePollerRun struct {
	ready      chan struct{}
	activity   chan signallive.PollerActivity
	done       chan signallive.PollerExit
	stopped    chan struct{}
	readyOnce  sync.Once
	finishOnce sync.Once
	mu         sync.Mutex
	stops      int
	stopExit   signallive.PollerExit
}

func newFakePollerRun() *fakePollerRun {
	return &fakePollerRun{
		ready:    make(chan struct{}),
		activity: make(chan signallive.PollerActivity, 4),
		done:     make(chan signallive.PollerExit, 1),
		stopped:  make(chan struct{}),
	}
}

func (r *fakePollerRun) Ready() <-chan struct{} { return r.ready }

func (r *fakePollerRun) Activity() <-chan signallive.PollerActivity { return r.activity }

func (r *fakePollerRun) Done() <-chan signallive.PollerExit { return r.done }

func (r *fakePollerRun) Stop(ctx context.Context) error {
	r.mu.Lock()
	r.stops++
	exit := r.stopExit
	r.mu.Unlock()
	r.complete(exit)
	select {
	case <-r.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *fakePollerRun) setStopExit(exit signallive.PollerExit) {
	r.mu.Lock()
	r.stopExit = exit
	r.mu.Unlock()
}

func (r *fakePollerRun) markReady() {
	r.readyOnce.Do(func() { close(r.ready) })
}

func (r *fakePollerRun) emitActivity(activity signallive.PollerActivity) {
	r.activity <- activity
}

func (r *fakePollerRun) complete(exit signallive.PollerExit) {
	r.finishOnce.Do(func() {
		r.done <- exit
		close(r.done)
		close(r.activity)
		close(r.stopped)
	})
}

func (r *fakePollerRun) stopCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stops
}

type recordedBeat struct {
	generation bridge.Generation
	at         time.Time
	detail     string
}

type recordingSink struct {
	beats        chan recordedBeat
	ingress      chan bridge.RawIngressRecord
	ephemeral    chan bridge.EphemeralEvent
	appendErr    error
	ephemeralErr error
}

func (s *recordingSink) AppendIngress(_ context.Context, record bridge.RawIngressRecord) error {
	if s.ingress != nil {
		s.ingress <- record
	}
	return s.appendErr
}

func (s *recordingSink) EmitEphemeral(_ context.Context, event bridge.EphemeralEvent) error {
	if s.ephemeral != nil {
		s.ephemeral <- event
	}
	return s.ephemeralErr
}

func (s *recordingSink) Beat(generation bridge.Generation, at time.Time, detail string) {
	s.beats <- recordedBeat{generation: generation, at: at, detail: detail}
}

type manualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*manualTimer]struct{}
}

func newManualClock(now time.Time) *manualClock {
	return &manualClock{now: now, timers: make(map[*manualTimer]struct{})}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) NewTimer(delay time.Duration) bridge.Timer {
	if delay < 0 {
		delay = 0
	}
	c.mu.Lock()
	timer := &manualTimer{
		clock:    c,
		deadline: c.now.Add(delay),
		channel:  make(chan time.Time, 1),
		active:   delay != 0,
	}
	if timer.active {
		c.timers[timer] = struct{}{}
	}
	now := c.now
	c.mu.Unlock()
	if delay == 0 {
		timer.channel <- now
	}
	return timer
}

func (c *manualClock) Advance(delta time.Duration) {
	if delta < 0 {
		panic("manual clock cannot move backward")
	}
	c.mu.Lock()
	c.now = c.now.Add(delta)
	now := c.now
	var due []*manualTimer
	for timer := range c.timers {
		if !now.Before(timer.deadline) {
			timer.active = false
			delete(c.timers, timer)
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.channel <- now
	}
}

type manualTimer struct {
	clock    *manualClock
	deadline time.Time
	channel  chan time.Time
	active   bool
}

func (t *manualTimer) C() <-chan time.Time { return t.channel }

func (t *manualTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if !t.active {
		return false
	}
	t.active = false
	delete(t.clock.timers, t)
	return true
}

type midpointRandom struct{}

func (midpointRandom) Int63n(bound int64) int64 { return bound / 2 }

func signalSupervisorTestPolicy() bridge.Policy {
	return bridge.Policy{
		ConnectTimeout:     time.Hour,
		ProbeEvery:         time.Hour,
		ProbeTimeout:       time.Hour,
		LivenessTimeout:    time.Hour,
		MinBackoff:         10 * time.Second,
		MaxBackoff:         time.Minute,
		MaxSameFingerprint: 3,
	}
}

func newSignalTestSupervisor(
	t *testing.T,
	adapter *Adapter,
	policy bridge.Policy,
	clock *manualClock,
) *bridge.Supervisor {
	t.Helper()
	supervisor, err := bridge.NewSupervisor(
		"signal-primary",
		bridge.PlatformSignal,
		adapter,
		policy,
		clock,
		midpointRandom{},
	)
	if err != nil {
		t.Fatalf("NewSupervisor() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), signalAdapterTestTimeout)
		defer cancel()
		if err := supervisor.Stop(ctx); err != nil {
			t.Errorf("Supervisor.Stop() cleanup error = %v", err)
		}
	})
	return supervisor
}

func startSupervisor(t *testing.T, supervisor *bridge.Supervisor) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), signalAdapterTestTimeout)
	defer cancel()
	if err := supervisor.Start(ctx, bridge.StartRequest{}); err != nil {
		t.Fatalf("Supervisor.Start() error = %v", err)
	}
}

func syncSupervisor(t *testing.T, supervisor *bridge.Supervisor) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), signalAdapterTestTimeout)
	defer cancel()
	if err := supervisor.Sync(ctx); err != nil {
		t.Fatalf("Supervisor.Sync() error = %v", err)
	}
}

func readyNextGeneration(
	t *testing.T,
	supervisor *bridge.Supervisor,
	poller *fakePoller,
	generation bridge.Generation,
) *fakePollerRun {
	t.Helper()
	retained := receiveValue(t, poller.started, "retained poller generation start")
	retained.markReady()
	awaitSnapshot(t, supervisor, "online generation", func(snapshot bridge.Snapshot) bool {
		return snapshot.State == bridge.StateOnline && snapshot.Generation == generation
	})
	return retained
}

func awaitSnapshot(
	t *testing.T,
	supervisor *bridge.Supervisor,
	description string,
	predicate func(bridge.Snapshot) bool,
) bridge.Snapshot {
	t.Helper()
	deadline := time.NewTimer(signalAdapterTestTimeout)
	defer deadline.Stop()
	for {
		snapshot := supervisor.Snapshot()
		if predicate(snapshot) {
			return snapshot
		}
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s; last snapshot: %+v", description, snapshot)
		default:
			runtime.Gosched()
		}
	}
}

func assertChannelOpen(t *testing.T, channel <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-channel:
		t.Fatalf("channel closed %s", description)
	default:
	}
}

func assertOpError(
	t *testing.T,
	err error,
	wantClass bridge.FailureClass,
	wantFingerprint string,
) {
	t.Helper()
	var operationError bridge.OpError
	if !errors.As(err, &operationError) {
		t.Fatalf("error = %v (%T), want bridge.OpError", err, err)
	}
	if operationError.Class != wantClass || operationError.Fingerprint != wantFingerprint {
		t.Fatalf("OpError = %+v, want class %q fingerprint %q", operationError, wantClass, wantFingerprint)
	}
}

func stopAdapterRun(t *testing.T, run bridge.Run) {
	t.Helper()
	if run == nil {
		return
	}
	select {
	case <-run.Done():
		return
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), signalAdapterTestTimeout)
	defer cancel()
	if err := run.Stop(ctx); err != nil {
		t.Fatalf("Run.Stop() error = %v", err)
	}
}

func receiveValue[T any](t *testing.T, channel <-chan T, description string) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(signalAdapterTestTimeout):
		var zero T
		t.Fatalf("timed out waiting for %s", description)
		return zero
	}
}

func TestSignalAdapterEditMessageValidatesAndForwards(t *testing.T) {
	poller := &fakePoller{
		status: signallive.StatusSnapshot{
			Connected: true,
			Account:   "+15551230000",
		},
		textTimestamp: 1700000005000,
	}
	adapter := &Adapter{
		accountID: "signal-primary",
		poller:    poller,
		now:       func() time.Time { return signalAdapterTestEpoch },
	}
	if !adapter.DeclaredCapabilities().EditMessage {
		t.Fatal("DeclaredCapabilities().EditMessage = false, want true")
	}

	replySentAt := signalAdapterTestEpoch.Add(-30 * time.Minute)
	res, err := adapter.EditMessage(context.Background(), bridge.EditRequest{
		AccountID:    "signal-primary",
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Target: bridge.MessageRef{
			RemoteID: "1700000001000",
			Outgoing: true,
			SentAt:   signalAdapterTestEpoch.Add(-10 * time.Minute),
		},
		ReplyTo: &bridge.MessageRef{
			RemoteID: "1700000000500",
			AuthorID: "+15551234567",
			SentAt:   replySentAt,
			Text:     "quoted text",
		},
		Body: "updated signal text",
	})
	if err != nil {
		t.Fatalf("EditMessage(): %v", err)
	}
	if res.RemoteMessageID != "1700000001000" {
		t.Fatalf("RemoteMessageID = %q, want 1700000001000", res.RemoteMessageID)
	}
	req := poller.lastTextRequest()
	if req.body != "updated signal text" {
		t.Fatalf("forwarded body = %q", req.body)
	}
	if req.reply.RemoteID != "1700000000500" || req.reply.AuthorID != "+15551234567" || !req.reply.SentAt.Equal(replySentAt) || req.reply.Text != "quoted text" {
		t.Fatalf("forwarded reply = %+v, want full v2 quote metadata", req.reply)
	}

	_, err = adapter.EditMessage(context.Background(), bridge.EditRequest{
		AccountID:    "signal-primary",
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Target: bridge.MessageRef{
			RemoteID: "1700000001000",
			Outgoing: true,
			SentAt:   signalAdapterTestEpoch.Add(-25 * time.Hour),
		},
		Body: "expired",
	})
	assertOpError(t, err, bridge.FailureUnsupported, "signal_edit_window_expired")

	_, err = adapter.EditMessage(context.Background(), bridge.EditRequest{
		AccountID:    "signal-primary",
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Target: bridge.MessageRef{
			RemoteID: "1700000001000",
			AuthorID: "+15559990000",
			Outgoing: true,
			SentAt:   signalAdapterTestEpoch.Add(-10 * time.Minute),
		},
		Body: "wrong account",
	})
	assertOpError(t, err, bridge.FailureUnsupported, "signal_edit_target_not_owned")

	poller.textErr = signallive.ErrReplyTargetNotFound
	_, err = adapter.EditMessage(context.Background(), bridge.EditRequest{
		AccountID:    "signal-primary",
		Conversation: bridge.ConversationRef{RemoteID: "signal:+15551234567"},
		Target: bridge.MessageRef{
			RemoteID: "1700000001000",
			Outgoing: true,
			SentAt:   signalAdapterTestEpoch.Add(-10 * time.Minute),
		},
		ReplyTo: &bridge.MessageRef{RemoteID: "1700000000500"},
		Body:    "missing quote",
	})
	assertOpError(t, err, bridge.FailureUnsupported, "signal_edit_reply_target_missing")
}

func TestSignalAdapterNotifiesActiveAccountBeforeReady(t *testing.T) {
	poller := newFakePoller()
	adapter := &Adapter{
		accountID: "signal-primary",
		poller:    poller,
		now:       func() time.Time { return signalAdapterTestEpoch },
	}
	var gotAccountID, gotConnected string
	if err := adapter.SetActiveAccountObserver(func(accountID, connectedAccount string) error {
		gotAccountID = accountID
		gotConnected = connectedAccount
		return nil
	}); err != nil {
		t.Fatalf("SetActiveAccountObserver(): %v", err)
	}

	run, err := adapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 1,
	}, &recordingSink{})
	if err != nil {
		t.Fatalf("Start(): %v", err)
	}
	defer stopAdapterRun(t, run)

	pollerRun := receiveValue(t, poller.started, "poller start")
	poller.mu.Lock()
	poller.status = signallive.StatusSnapshot{
		Connected: true,
		Account:   "+15552220000",
	}
	poller.mu.Unlock()
	pollerRun.readyOnce.Do(func() { close(pollerRun.ready) })

	select {
	case <-run.Ready():
	case <-time.After(signalAdapterTestTimeout):
		t.Fatal("timed out waiting for adapter Ready()")
	}
	if gotAccountID != "signal-primary" || gotConnected != "+15552220000" {
		t.Fatalf("active account observer before Ready() = (%q, %q), want (%q, %q)", gotAccountID, gotConnected, "signal-primary", "+15552220000")
	}

	// If active-account reconciliation fails on connect, Ready() must NOT close
	// and the generation must exit with a transient failure.
	failPoller := newFakePoller()
	failAdapter := &Adapter{
		accountID: "signal-primary",
		poller:    failPoller,
		now:       func() time.Time { return signalAdapterTestEpoch },
	}
	_ = failAdapter.SetActiveAccountObserver(func(string, string) error {
		return errors.New("reconcile boom")
	})
	failRun, err := failAdapter.Start(context.Background(), bridge.StartRequest{
		AccountID:  "signal-primary",
		Generation: 2,
	}, &recordingSink{})
	if err != nil {
		t.Fatalf("Start(fail): %v", err)
	}
	failPollerRun := receiveValue(t, failPoller.started, "fail poller start")
	failPoller.mu.Lock()
	failPoller.status = signallive.StatusSnapshot{
		Connected: true,
		Account:   "+15552220000",
	}
	failPoller.mu.Unlock()
	failPollerRun.readyOnce.Do(func() { close(failPollerRun.ready) })
	doneErr := receiveValue(t, failRun.Done(), "fail run done")
	assertOpError(t, doneErr, bridge.FailureTransient, "signal_self_reconcile_failed")
	select {
	case <-failRun.Ready():
		t.Fatal("failRun.Ready() closed despite reconciliation error")
	default:
	}
}

var (
	_ poller                = (*fakePoller)(nil)
	_ signallive.PollerRun  = (*fakePollerRun)(nil)
	_ bridge.ConnectionSink = (*recordingSink)(nil)
	_ bridge.Clock          = (*manualClock)(nil)
	_ bridge.Timer          = (*manualTimer)(nil)
	_ bridge.Random         = midpointRandom{}
)
