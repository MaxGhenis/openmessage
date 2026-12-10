package signallive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
)

// CapturedIngressForTest is the capture-boundary value exposed to external
// integration tests without widening Bridge's production API.
type CapturedIngressForTest struct {
	Account             string
	Line                []byte
	ResolvedSource      string
	ResolvedDestination string
	ResolvedQuoteAuthor string
}

// CaptureAndProcessReceiveLineForTest uses the same private contact cache and
// receive path as the retained legacy handler, returning what its durable tee
// observed for an external decoder integration test.
func CaptureAndProcessReceiveLineForTest(
	store *db.Store,
	configDir string,
	contactByACI map[string]string,
	account string,
	line []byte,
) (CapturedIngressForTest, bool, error) {
	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    configDir,
		contactByACI: contactByACI,
	}
	var captured CapturedIngressForTest
	unregister := bridge.ObserveIngressLine(func(observed IngressLine) {
		captured = CapturedIngressForTest{
			Account:             observed.Account,
			Line:                bytes.Clone(observed.Line),
			ResolvedSource:      observed.ResolvedSource,
			ResolvedDestination: observed.ResolvedDestination,
			ResolvedQuoteAuthor: observed.ResolvedQuoteAuthor,
		}
	})
	defer unregister()
	processed, err := bridge.processReceiveLine(account, line, false)
	return captured, processed, err
}

var (
	externalDaemonCallMu sync.RWMutex
	externalDaemonCallFn func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)
)

type rpcFuncDaemon struct {
	fn        func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)
	notifCh   chan daemonReceiveNotification
	closeOnce sync.Once
}

func newRPCFuncDaemon(fn func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)) *rpcFuncDaemon {
	return &rpcFuncDaemon{
		fn:      fn,
		notifCh: make(chan daemonReceiveNotification),
	}
}

func (d *rpcFuncDaemon) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	p, _ := params.(map[string]any)
	if d.fn != nil {
		return d.fn(ctx, method, p)
	}
	externalDaemonCallMu.RLock()
	fn := externalDaemonCallFn
	externalDaemonCallMu.RUnlock()
	if fn == nil {
		return nil, errors.New("no test daemon RPC handler installed")
	}
	return fn(ctx, method, p)
}

func (d *rpcFuncDaemon) ReceiveNotifications() <-chan daemonReceiveNotification { return d.notifCh }
func (d *rpcFuncDaemon) FlushNotifications(context.Context) error               { return nil }
func (d *rpcFuncDaemon) StderrText() string                                     { return "" }
func (d *rpcFuncDaemon) ConsumePoisonCount() int                                { return 0 }
func (d *rpcFuncDaemon) WaitError() error                                       { return nil }
func (d *rpcFuncDaemon) Close(context.Context) error {
	d.closeOnce.Do(func() { close(d.notifCh) })
	return nil
}

// installDaemonCallForTest attaches an in-memory JSON-RPC handler directly to
// bridge for unit tests inside signallive.
func installDaemonCallForTest(bridge *Bridge, fn func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)) {
	bridge.daemonMu.Lock()
	bridge.daemon = newRPCFuncDaemon(fn)
	bridge.daemonMu.Unlock()
}

// newDaemonRPCError builds a structured signal-cli JSON-RPC error carrying
// responseJSON in error.data.response for tests of send failure classification.
func newDaemonRPCError(message string, responseJSON []byte) error {
	wrapper, _ := json.Marshal(map[string]json.RawMessage{"response": responseJSON})
	return &jsonRPCError{Code: -1, Message: message, Data: wrapper}
}

// SetSignalRPCForTest installs the daemon JSON-RPC handler used by
// NewConnectedBridgeForTest and LegacySendReactionForTest for external tests.
func SetSignalRPCForTest(
	fn func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error),
) func() {
	externalDaemonCallMu.Lock()
	previous := externalDaemonCallFn
	externalDaemonCallFn = fn
	externalDaemonCallMu.Unlock()
	return func() {
		externalDaemonCallMu.Lock()
		externalDaemonCallFn = previous
		externalDaemonCallMu.Unlock()
	}
}

// LegacyQuoteArgsForTest is the legacy-store quote lookup: what a reply quoting
// replyToID got before the v2 dispatcher described its target.
func LegacyQuoteArgsForTest(
	store *db.Store,
	contactByACI map[string]string,
	account string,
	replyToID string,
) ([]string, error) {
	bridge := &Bridge{store: store, logger: zerolog.Nop(), contactByACI: contactByACI}
	return bridge.signalQuoteArgs(replyToID, account)
}

// NewConnectedBridgeForTest is a Bridge that reports account as paired and
// connected with a connected daemon stub routing RPC calls through
// SetSignalRPCForTest.
func NewConnectedBridgeForTest(
	store *db.Store,
	configDir string,
	account string,
	contactByACI map[string]string,
) *Bridge {
	if contactByACI == nil {
		contactByACI = map[string]string{}
	}
	return &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    configDir,
		account:      account,
		connected:    true,
		daemon:       newRPCFuncDaemon(nil),
		contactByACI: contactByACI,
	}
}

// LegacySendReactionForTest runs the legacy reaction path (SendReaction, which
// looks its target up in the legacy store by message ID) from a connected
// bridge over store, with whatever daemon RPC handler is installed.
func LegacySendReactionForTest(
	store *db.Store,
	configDir string,
	account string,
	contactByACI map[string]string,
	conversationID, messageID, emoji, action string,
) error {
	return NewConnectedBridgeForTest(store, configDir, account, contactByACI).
		SendReaction(conversationID, messageID, emoji, action)
}

// ReplyQuoteArgsForTest is the quote SendTextRequest and SendMediaRequest
// build for reply.
func ReplyQuoteArgsForTest(
	store *db.Store,
	contactByACI map[string]string,
	account string,
	reply ReplyTarget,
) ([]string, error) {
	bridge := &Bridge{store: store, logger: zerolog.Nop(), contactByACI: contactByACI}
	return bridge.replyQuoteArgs(reply, account)
}

func (b *Bridge) signalQuoteArgs(replyToID, account string) ([]string, error) {
	spec, err := b.signalQuoteSpec("", replyToID, account)
	if err != nil {
		return nil, err
	}
	return spec.args(), nil
}

func (b *Bridge) replyQuoteArgs(reply ReplyTarget, account string) ([]string, error) {
	spec, err := b.replyQuoteSpec("", reply, account)
	if err != nil {
		return nil, err
	}
	return spec.args(), nil
}

func appendReceiveWAL(path, account string, output []byte) error {
	output = bytes.TrimSpace(output)
	if len(output) == 0 {
		return nil
	}
	batch := rawOutputToDaemonNotifications(output)
	_, err := appendReceiveWALNotifications(path, account, batch)
	return err
}

func rawOutputToDaemonNotifications(output []byte) []daemonReceiveNotification {
	lines, err := readNDJSONLines(output)
	if err != nil {
		return nil
	}
	failures := parseAttachmentDownloadFailures(output)
	batch := make([]daemonReceiveNotification, 0, len(lines))
	for _, line := range lines {
		var attErrs map[string]string
		if len(failures) > 0 && line[0] == '{' {
			if _, env, err := ParseReceiveEnvelope("", line); err == nil {
				attErrs = failures.forEnvelope(&env)
			}
		}
		batch = append(batch, daemonReceiveNotification{
			Line:             bytes.Clone(line),
			AttachmentErrors: attErrs,
		})
	}
	return batch
}

func (b *Bridge) handleReceiveOutput(account string, output []byte) error {
	return b.handleDaemonReceiveBatch(account, rawOutputToDaemonNotifications(output))
}

// HandleReceiveOutputForTest processes combined receive lines and attachment
// stderr blocks into bridge's WAL/ingress pipeline for decoder integration tests.
func HandleReceiveOutputForTest(bridge *Bridge, account string, output []byte) error {
	return bridge.handleReceiveOutput(account, output)
}
