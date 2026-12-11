package signallive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestSweepSignalTmpRootPreservesActiveDaemonDirAndSocket(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	root := signalTmpRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	origAlive := isProcessAlive
	liveSiblingPID := 424242
	deadSiblingPID := 424243
	isProcessAlive = func(pid int) bool { return pid == liveSiblingPID }
	t.Cleanup(func() { isProcessAlive = origAlive })

	activeDir := filepath.Join(root, "run-active-daemon")
	siblingDir := filepath.Join(root, fmt.Sprintf("run-%d-live", liveSiblingPID))
	staleDir := filepath.Join(root, fmt.Sprintf("run-%d-dead", deadSiblingPID))
	selfLeakedDir := filepath.Join(root, fmt.Sprintf("run-%d-leaked", os.Getpid()))
	for _, dir := range []string{activeDir, siblingDir, staleDir, selfLeakedDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "libsignal.so"), []byte("so"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	activeSock := filepath.Join(root, "s-active.sock")
	siblingSock := filepath.Join(root, fmt.Sprintf("s-%d-1.sock", liveSiblingPID))
	staleSock := filepath.Join(root, fmt.Sprintf("s-%d-1.sock", deadSiblingPID))
	strayFile := filepath.Join(root, "stray-file")
	for _, path := range []string{activeSock, siblingSock, staleSock, strayFile} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * signalRunTmpMaxAge)
	for _, path := range []string{activeDir, siblingDir, staleDir, selfLeakedDir, activeSock, siblingSock, staleSock, strayFile} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	activeDaemonPaths.Store(activeDir, struct{}{})
	activeDaemonPaths.Store(activeSock, struct{}{})
	t.Cleanup(func() {
		activeDaemonPaths.Delete(activeDir)
		activeDaemonPaths.Delete(activeSock)
	})

	sweepSignalTmpRoot(zerolog.Nop(), signalRunTmpMaxAge)

	for _, keep := range []string{activeDir, siblingDir, activeSock, siblingSock, strayFile} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s should survive sweep: %v", keep, err)
		}
	}
	for _, gone := range []string{staleDir, selfLeakedDir, staleSock} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s should be swept, stat err = %v", gone, err)
		}
	}
}

func TestJSONRPCConnHandlesConcurrentCallsLargePayloadsAndNotifications(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

	tracker := newDaemonStderrTracker()
	rpc := newJSONRPCConn(clientConn, t.TempDir(), tracker)
	t.Cleanup(func() { _ = rpc.Close() })

	largePayload := bytes.Repeat([]byte("signal-attachment-chunk-"), 130000) // > 3 MB
	largeBase64 := base64.StdEncoding.EncodeToString(largePayload)

	var serverWriteMu sync.Mutex
	writeServer := func(v any) {
		data, _ := json.Marshal(v)
		serverWriteMu.Lock()
		_, _ = serverConn.Write(append(data, '\n'))
		serverWriteMu.Unlock()
	}

	var mu sync.Mutex
	var lastSendParams, lastReactionParams map[string]any
	go func() {
		reader := bufio.NewReader(serverConn)
		for {
			line, err := reader.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				var req struct {
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
					ID     string         `json:"id"`
				}
				if json.Unmarshal(line, &req) != nil {
					return
				}
				go func() {
					reply := func(res any) { writeServer(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}) }
					switch req.Method {
					case "listAccounts":
						reply([]map[string]any{{"number": "+15551230000"}})
					case "listContacts":
						reply([]map[string]any{{"number": "+15557654321", "uuid": "aci-1"}})
					case "listGroups":
						reply([]map[string]any{{"id": "grp-1", "name": "Family"}})
					case "subscribeReceive":
						reply(42)
					case "unsubscribeReceive", "sendSyncRequest":
						reply(map[string]any{})
					case "send":
						mu.Lock()
						lastSendParams = req.Params
						mu.Unlock()
						if req.Params["message"] == "fail-all" {
							writeServer(map[string]any{
								"jsonrpc": "2.0", "id": req.ID,
								"error": map[string]any{
									"code": -1, "message": "Failed to send message",
									"data": map[string]any{"response": map[string]any{
										"timestamp": 1700000000456,
										"results":   []map[string]any{{"recipientAddress": map[string]any{"number": "+15557654321"}, "type": "UNREGISTERED_FAILURE"}},
									}},
								},
							})
							return
						}
						reply(map[string]any{
							"timestamp": 1700000000123,
							"results":   []map[string]any{{"recipientAddress": map[string]any{"number": "+15557654321"}, "type": "SUCCESS"}},
						})
					case "sendReaction":
						mu.Lock()
						lastReactionParams = req.Params
						mu.Unlock()
						reply(map[string]any{"timestamp": 1700000000999, "results": []any{}})
					case "getAttachment":
						if req.Params["id"] == "missing.html" {
							writeServer(map[string]any{
								"jsonrpc": "2.0", "id": req.ID,
								"error": map[string]any{"code": -1, "message": "Could not find attachment with ID: missing.html"},
							})
							return
						}
						reply(map[string]any{"data": largeBase64})
					}
				}()
			}
			if err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pd := &processDaemon{jsonRPCConn: rpc, tracker: tracker}
	res, err := pd.Call(ctx, "listAccounts", nil)
	if err != nil || !slices.Equal(parseSignalAccounts(res), []string{"+15551230000"}) {
		t.Fatalf("listAccounts = (%s, %v)", res, err)
	}
	if res, err = pd.Call(ctx, "listContacts", nil); err != nil || parseSignalContacts(res)["aci-1"] != "+15557654321" {
		t.Fatalf("listContacts = (%s, %v)", res, err)
	}
	if res, err = pd.Call(ctx, "listGroups", nil); err != nil || parseSignalGroups(res)["grp-1"] != "Family" {
		t.Fatalf("listGroups = (%s, %v)", res, err)
	}

	// Simulate stderr attachment failure logged right before notification.
	tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (att-fail), ignoring\n")
	tracker.ingestLine("java.io.IOException: Connection reset\n")
	tracker.ingestLine("\tat org.asamk.signal.Test(Test.java:1)\n")
	tracker.ingestLine("Caused by: java.net.SocketException: Connection reset\n")

	writeServer(map[string]any{
		"jsonrpc": "2.0",
		"method":  "receive",
		"params": map[string]any{
			"subscription": 42,
			"result": map[string]any{
				"account": "+15551230000",
				"envelope": map[string]any{
					"source":    "+15557654321",
					"timestamp": 1700000000500,
					"dataMessage": map[string]any{
						"timestamp":   1700000000500,
						"message":     "with failed attachment",
						"attachments": []map[string]any{{"id": "att-fail.png", "contentType": "image/png"}},
					},
				},
			},
		},
	})

	select {
	case notif := <-rpc.ReceiveNotifications():
		if got := notif.AttachmentErrors["att-fail.png"]; got != "java.io.IOException: Connection reset <- java.net.SocketException: Connection reset" {
			t.Fatalf("notification attachment errors = %#v", notif.AttachmentErrors)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for receive notification")
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		daemon:    pd,
		logger:    zerolog.Nop(),
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		ts, sendErr := bridge.SendTextRequest("signal-group:grp-1", "hello", ReplyTarget{
			RemoteID: "1700000000100", Outgoing: true, SentAt: time.UnixMilli(1700000000100), Text: "orig",
		})
		if sendErr != nil || ts != 1700000000123 {
			t.Errorf("SendTextRequest = (%d, %v)", ts, sendErr)
		}
	}()
	go func() {
		defer wg.Done()
		reactionTarget := ReactionTarget{
			RemoteID: v2keys.SignalIncomingSourceID("signal:+15557654321", "+15557654321", 1700000000500),
			Outgoing: false,
			AuthorID: "+15557654321",
			SentAt:   time.UnixMilli(1700000000500),
		}
		if rErr := bridge.SendReactionRequest("signal:+15557654321", reactionTarget, "👍", "remove"); rErr != nil {
			t.Errorf("SendReactionRequest = %v", rErr)
		}
	}()
	go func() {
		defer wg.Done()
		data, _, attErr := bridge.DownloadMediaRef("+15551230000", "remote", "big.bin", "", "+15557654321", false)
		if attErr != nil || !bytes.Equal(data, largePayload) {
			t.Errorf("DownloadMediaRef len=%d err=%v, want %d", len(data), attErr, len(largePayload))
		}
	}()
	wg.Wait()

	mu.Lock()
	wantSend := map[string]any{
		"account": "+15551230000", "message": "hello", "groupId": "grp-1",
		"quoteAuthor": "+15551230000", "quoteTimestamp": float64(1700000000100), "quoteMessage": "orig",
	}
	if !reflect.DeepEqual(lastSendParams, wantSend) {
		t.Fatalf("unexpected send params: %#v, want %#v", lastSendParams, wantSend)
	}
	if lastReactionParams["remove"] != true || lastReactionParams["targetAuthor"] != "+15557654321" {
		t.Fatalf("unexpected reaction params: %#v", lastReactionParams)
	}
	mu.Unlock()

	if _, clsErr := bridge.SendTextRequest("signal:+15557654321", "fail-all", ReplyTarget{}); !IsSendNotDispatchedError(clsErr) {
		t.Fatalf("fail-all error = %v, want IsSendNotDispatchedError", clsErr)
	}
	if _, _, missErr := bridge.DownloadMediaRef("+15551230000", "remote", "missing.html", "", "+15557654321", false); !errors.Is(missErr, ErrAttachmentNotStored) {
		t.Fatalf("missing attachment error = %v, want ErrAttachmentNotStored", missErr)
	}
}

type fakeSignalDaemon struct {
	mu           sync.Mutex
	accounts     []string
	contacts     []map[string]any
	groups       []map[string]any
	attachments  map[string][]byte
	stderr       string
	poisonCount  int
	waitErr      error
	closed       bool
	unsubscribed bool
	calls        []string
	callParams   []map[string]any
	subscribeErr error
	nextSubID    int
	activeSubs   map[int]struct{}
	onCall       func(method string, params map[string]any) (json.RawMessage, error, bool)
	flushFn      func(context.Context) error

	notifCh   chan daemonReceiveNotification
	closeOnce sync.Once
}

func newFakeSignalDaemon(account string) *fakeSignalDaemon {
	var accounts []string
	if account != "" {
		accounts = []string{account}
	}
	return &fakeSignalDaemon{
		accounts:    accounts,
		attachments: map[string][]byte{},
		activeSubs:  map[int]struct{}{},
		notifCh:     make(chan daemonReceiveNotification, 128),
	}
}

func parseFakeSubscriptionID(raw any) int {
	switch v := raw.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	default:
		return 0
	}
}

func (d *fakeSignalDaemon) registerSubscriptionLocked() int {
	if d.activeSubs == nil {
		d.activeSubs = map[int]struct{}{}
	}
	d.nextSubID++
	id := d.nextSubID
	d.activeSubs[id] = struct{}{}
	return id
}

func (d *fakeSignalDaemon) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	p, _ := params.(map[string]any)
	d.mu.Lock()
	d.calls = append(d.calls, method)
	d.callParams = append(d.callParams, p)
	onCall := d.onCall
	subscribeErr := d.subscribeErr
	d.mu.Unlock()
	if onCall != nil {
		if res, err, handled := onCall(method, p); handled {
			return res, err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch method {
	case "listAccounts":
		items := make([]map[string]any, 0, len(d.accounts))
		for _, a := range d.accounts {
			items = append(items, map[string]any{"number": a})
		}
		raw, _ := json.Marshal(items)
		return raw, nil
	case "subscribeReceive":
		if subscribeErr != nil {
			return nil, subscribeErr
		}
		id := d.registerSubscriptionLocked()
		return json.RawMessage(strconv.Itoa(id)), nil
	case "unsubscribeReceive":
		id := parseFakeSubscriptionID(p["subscription"])
		if _, ok := d.activeSubs[id]; !ok {
			return nil, &jsonRPCError{Code: -1, Message: "Unknown subscription id"}
		}
		delete(d.activeSubs, id)
		d.unsubscribed = true
		return json.RawMessage("{}"), nil
	case "listContacts":
		raw, _ := json.Marshal(d.contacts)
		return raw, nil
	case "listGroups":
		raw, _ := json.Marshal(d.groups)
		return raw, nil
	case "sendSyncRequest":
		return json.RawMessage("{}"), nil
	case "send":
		raw, _ := json.Marshal(map[string]any{
			"timestamp": 1700000000123,
			"results":   []map[string]any{{"recipientAddress": map[string]any{"number": "+15557654321"}, "type": "SUCCESS"}},
		})
		return raw, nil
	case "sendReaction":
		return json.RawMessage("{}"), nil
	case "getAttachment":
		id, _ := p["id"].(string)
		data, ok := d.attachments[id]
		if !ok {
			return nil, errors.New("Could not find attachment with ID: " + id)
		}
		raw, _ := json.Marshal(map[string]any{"data": base64.StdEncoding.EncodeToString(data)})
		return raw, nil
	default:
		return nil, errors.New("unexpected method " + method)
	}
}

func (d *fakeSignalDaemon) ReceiveNotifications() <-chan daemonReceiveNotification { return d.notifCh }
func (d *fakeSignalDaemon) FlushNotifications(ctx context.Context) error {
	if d.flushFn != nil {
		return d.flushFn(ctx)
	}
	return nil
}
func (d *fakeSignalDaemon) StderrText() string { d.mu.Lock(); defer d.mu.Unlock(); return d.stderr }
func (d *fakeSignalDaemon) WaitError() error   { d.mu.Lock(); defer d.mu.Unlock(); return d.waitErr }
func (d *fakeSignalDaemon) ConsumePoisonCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.poisonCount
	d.poisonCount = 0
	return c
}
func (d *fakeSignalDaemon) Close(context.Context) error {
	d.closeOnce.Do(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.closed = true
		close(d.notifCh)
	})
	return nil
}

// send queues n for the receive loop and reports whether it did. The receive
// loop can close the fake (for example when it parks an invalid account) while
// a test goroutine still sends, so send drops n once Close has run instead of
// panicking on a closed channel. It holds d.mu so Close cannot close notifCh
// mid-send, and it never blocks while holding d.mu, which ConsumePoisonCount
// also takes; a full buffer drops n.
func (d *fakeSignalDaemon) send(n daemonReceiveNotification) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	select {
	case d.notifCh <- n:
		return true
	default:
		return false
	}
}

// mustSend queues n or fails the test. Before send existed, a send on a closed
// fake panicked and failed the test, so a dropped notification still fails it.
// Call it only from the test goroutine; a callback that runs on the poller's
// goroutine checks send's result and calls t.Errorf instead.
func (d *fakeSignalDaemon) mustSend(t testing.TB, n daemonReceiveNotification) {
	t.Helper()
	if !d.send(n) {
		t.Fatalf("fake signal daemon dropped a notification: it was closed or its buffer was full")
	}
}

func TestFakeSignalDaemonSendDropsWhenClosedOrFull(t *testing.T) {
	full := newFakeSignalDaemon("+15551230000")
	for i := 0; i < cap(full.notifCh); i++ {
		if !full.send(daemonReceiveNotification{}) {
			t.Fatalf("send %d dropped before the buffer filled", i)
		}
	}
	if full.send(daemonReceiveNotification{}) {
		t.Fatal("send on a full buffer reported success; want a drop")
	}

	closed := newFakeSignalDaemon("+15551230000")
	if err := closed.Close(context.Background()); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if closed.send(daemonReceiveNotification{}) {
		t.Fatal("send after Close reported success; want a drop")
	}

	// Close while another goroutine sends: without the closed check under d.mu,
	// a send after Close panics, and -race reports a send racing the close.
	racing := newFakeSignalDaemon("+15551230000")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			racing.send(daemonReceiveNotification{})
			if i%64 == 0 {
				for len(racing.notifCh) > 0 {
					if _, ok := <-racing.notifCh; !ok {
						return
					}
				}
			}
		}
	}()
	if err := racing.Close(context.Background()); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	<-done
	if racing.send(daemonReceiveNotification{}) {
		t.Fatal("send after a concurrent Close reported success; want a drop")
	}
}

func installDaemonTestStubs(t *testing.T, bridge *Bridge, starter func(context.Context, string, zerolog.Logger) (SignalDaemon, error)) {
	t.Helper()
	origVersion, origStarter, origHeartbeat := probeSignalCLIVersion, startSignalDaemon, daemonHeartbeatInterval
	probeSignalCLIVersion = func(context.Context) ([]byte, error) { return []byte("signal-cli 0.14.10\n"), nil }
	startSignalDaemon = starter
	daemonHeartbeatInterval = 30 * time.Millisecond
	t.Cleanup(func() {
		_ = bridge.Close()
		probeSignalCLIVersion = origVersion
		startSignalDaemon = origStarter
		daemonHeartbeatInterval = origHeartbeat
	})
}

func TestBridgeDaemonLifecycleAndConcurrentRequests(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	configDir := filepath.Join(t.TempDir(), "signal-cfg")
	bridge := &Bridge{account: "+15551230000", configDir: configDir, store: store, logger: zerolog.Nop(), groupNames: map[string]string{}, contactByACI: map[string]string{}}
	daemon := newFakeSignalDaemon("+15551230000")
	daemon.contacts = []map[string]any{{"number": "+15557654321", "uuid": "aci-alice"}}
	daemon.groups = []map[string]any{{"id": "grp-1", "name": "Test Group"}}
	daemon.attachments["att-1.png"] = []byte("png-bytes")
	installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

	var observed []IngressLine
	var obsMu sync.Mutex
	unregister := bridge.ObserveIngressLine(func(line IngressLine) {
		obsMu.Lock()
		observed = append(observed, line)
		obsMu.Unlock()
	})
	defer unregister()

	ctx, cancel := context.WithCancel(context.Background())
	run, err := bridge.StartPoller(ctx)
	if err != nil {
		cancel()
		t.Fatalf("StartPoller(): %v", err)
	}
	<-run.Ready()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case act := <-run.Activity():
			if act.Detail == "daemon_heartbeat" {
				goto heartbeatOK
			}
		case <-deadline:
			cancel()
			t.Fatal("did not observe daemon_heartbeat activity")
		}
	}
heartbeatOK:

	daemon.mustSend(t, daemonReceiveNotification{
		Line:             []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","sourceName":"Taylor","timestamp":1700000000777,"dataMessage":{"timestamp":1700000000777,"message":"hello via daemon","attachments":[{"id":"missing.html","contentType":"text/html"}]}}}`),
		AttachmentErrors: map[string]string{"missing.html": "java.io.IOException: Connection reset"},
	})
	waitForCondition(t, 2*time.Second, func() bool {
		msgs, err := store.GetMessagesByConversation("signal:+15557654321", 10)
		return err == nil && len(msgs) == 1 && msgs[0].Body == "hello via daemon"
	})
	obsMu.Lock()
	if len(observed) != 1 || observed[0].AttachmentErrors["missing.html"] != "java.io.IOException: Connection reset" {
		t.Fatalf("observed ingress = %+v", observed)
	}
	obsMu.Unlock()
	waitForCondition(t, 2*time.Second, func() bool {
		_, err := os.Stat(bridge.receiveWALPath())
		return os.IsNotExist(err)
	})

	if ts, err := bridge.SendTextRequest("signal:+15557654321", "reply", ReplyTarget{RemoteID: "1700000000777", AuthorID: "aci-alice", SentAt: time.UnixMilli(1700000000777), Text: "hello"}); err != nil || ts != 1700000000123 {
		t.Fatalf("SendTextRequest = (%d, %v)", ts, err)
	}
	if ts, err := bridge.SendMediaRequest("signal:+15557654321", bytes.NewReader([]byte("png")), 3, "a.png", "image/png", "cap", ReplyTarget{}); err != nil || ts != 1700000000123 {
		t.Fatalf("SendMediaRequest = (%d, %v)", ts, err)
	}
	if err := bridge.SendReactionRequest("signal:+15557654321", ReactionTarget{RemoteID: "1700000000123", Outgoing: true}, "🔥", "add"); err != nil {
		t.Fatalf("SendReactionRequest = %v", err)
	}
	if att, _, err := bridge.DownloadMediaRef("+15551230000", "remote", "att-1.png", "", "+15557654321", false); err != nil || string(att) != "png-bytes" {
		t.Fatalf("DownloadMediaRef(found) = (%q, %v)", att, err)
	}
	if _, _, err := bridge.DownloadMediaRef("+15551230000", "remote", "missing.html", "", "+15557654321", false); !errors.Is(err, ErrAttachmentNotStored) {
		t.Fatalf("DownloadMediaRef(missing) = %v, want ErrAttachmentNotStored", err)
	}

	cancel()
	if exit := <-run.Done(); exit.Kind != "" || !errors.Is(exit.Err, context.Canceled) {
		t.Fatalf("daemon poller exit = %+v, want canceled", exit)
	}
	if err := bridge.UnpairContext(context.Background()); err != nil {
		t.Fatalf("UnpairContext() = %v", err)
	}
	daemon.mu.Lock()
	unsubscribed, closed := daemon.unsubscribed, daemon.closed
	calls, callParams := slices.Clone(daemon.calls), slices.Clone(daemon.callParams)
	daemon.mu.Unlock()
	if !unsubscribed || !closed || bridge.activeDaemon() != nil {
		t.Fatalf("unsubscribed=%v closed=%v active=%v", unsubscribed, closed, bridge.activeDaemon())
	}
	for _, wantMethod := range []string{"subscribeReceive", "unsubscribeReceive", "listContacts", "listGroups"} {
		found := false
		for i, method := range calls {
			if method != wantMethod {
				continue
			}
			if gotAcc, _ := callParams[i]["account"].(string); gotAcc != "+15551230000" {
				t.Fatalf("%s params = %#v, want account=+15551230000", method, callParams[i])
			}
			found = true
		}
		if !found {
			t.Fatalf("missing RPC call %q in %v", wantMethod, calls)
		}
	}
	if _, err := os.Stat(configDir); !os.IsNotExist(err) {
		t.Fatalf("configDir %q not removed on UnpairContext", configDir)
	}
}

func TestBridgeDaemonProbeRetryPoisonAndCrashRecovery(t *testing.T) {
	t.Run("retries empty probe", func(t *testing.T) {
		shrinkAccountProbeRetryDelays(t)
		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		var attempts atomic.Int32
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) {
			if attempts.Add(1) == 1 {
				return newFakeSignalDaemon(""), nil
			}
			return newFakeSignalDaemon("+15551230000"), nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		cancel()
		<-run.Done()
	})

	t.Run("parks upgrade_required on repeated poison", func(t *testing.T) {
		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })
		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()
		for i := 0; i < receivePoisonLimit; i++ {
			daemon.mustSend(t, daemonReceiveNotification{Exception: `IncomingMessageHandler.getSender() because "content" is null`})
		}
		if exit := <-run.Done(); exit.Kind != PollerFailureUpgrade || exit.Fingerprint != signalGetSenderPoisonFingerprint {
			t.Fatalf("poison exit = %+v", exit)
		}
	})

	t.Run("unexpected exit or dropped account returns transient and keeps buffered envelopes", func(t *testing.T) {
		for _, dropAccount := range []bool{false, true} {
			store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
			if err != nil {
				t.Fatalf("db.New(): %v", err)
			}
			bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
			daemon := newFakeSignalDaemon("+15551230000")
			daemon.waitErr = errors.New("exit status 1")
			daemon.stderr = "ERROR Daemon - Fatal socket crash"
			installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })
			run, err := bridge.StartPoller(context.Background())
			if err != nil {
				t.Fatalf("StartPoller(): %v", err)
			}
			<-run.Ready()
			if dropAccount {
				daemon.mu.Lock()
				daemon.accounts = nil
				daemon.mu.Unlock()
			} else {
				daemon.mustSend(t, daemonReceiveNotification{
					Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000000888,"dataMessage":{"timestamp":1700000000888,"message":"before crash"}}}`),
				})
				_ = daemon.Close(context.Background())
			}
			if exit := <-run.Done(); exit.Kind != PollerFailureTransient || exit.Fingerprint != SignalReceiveFailureFingerprint {
				t.Fatalf("dropAccount=%v exit = %+v, want transient/%s", dropAccount, exit, SignalReceiveFailureFingerprint)
			}
			if !dropAccount {
				msgs, err := store.GetMessagesByConversation("signal:+15557654321", 10)
				if err != nil || len(msgs) != 1 || msgs[0].Body != "before crash" {
					t.Fatalf("messages after crash = (%+v, %v), want buffered envelope saved", msgs, err)
				}
			}
			_ = store.Close()
		}
	})
}

func TestRealSignalCLIDaemonSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the installed signal-cli daemon")
	}
	installed, err := exec.LookPath("signal-cli")
	if err != nil {
		t.Skipf("signal-cli not installed: %v", err)
	}
	out, verErr := exec.Command(installed, "--version").CombinedOutput()
	ver, ok := parseSignalCLIVersion(out)
	if verErr != nil || !ok || ver.less(minimumSignalCLIVersion) {
		t.Skipf("signal-cli %q (%v) below %s", out, verErr, minimumSignalCLIVersion)
	}

	runSmoke := func(t *testing.T, tmpdir string) {
		t.Helper()
		t.Setenv("TMPDIR", tmpdir)
		t.Setenv("OPENMESSAGES_SIGNAL_CLI", installed)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		daemon, err := defaultStartSignalDaemon(ctx, t.TempDir(), zerolog.Nop())
		if err != nil {
			t.Fatalf("defaultStartSignalDaemon(): %v", err)
		}
		res, err := daemon.Call(ctx, "listAccounts", nil)
		if err != nil || len(parseSignalAccounts(res)) != 0 {
			_ = daemon.Close(context.Background())
			t.Fatalf("listAccounts = (%s, %v), want empty", res, err)
		}
		subRes, err := daemon.Call(ctx, "subscribeReceive", nil)
		var subID int
		if err != nil || json.Unmarshal(subRes, &subID) != nil {
			_ = daemon.Close(context.Background())
			t.Fatalf("subscribeReceive = (%s, %v)", subRes, err)
		}
		if _, err := daemon.Call(ctx, "unsubscribeReceive", map[string]any{"subscription": subID}); err != nil {
			_ = daemon.Close(context.Background())
			t.Fatalf("unsubscribeReceive = %v", err)
		}
		_ = daemon.Close(ctx)
		if entries, readErr := os.ReadDir(signalTmpRoot()); readErr == nil {
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "run-") || strings.HasSuffix(entry.Name(), ".sock") {
					t.Fatalf("leftover daemon temp entry after Close(): %s", entry.Name())
				}
			}
		}
	}

	t.Run("short TMPDIR", func(t *testing.T) {
		runSmoke(t, t.TempDir())
	})
	t.Run("long TMPDIR exceeding unix sun_path", func(t *testing.T) {
		longTmp := filepath.Join(t.TempDir(), strings.Repeat("long-tmpdir-", 8))
		if err := os.MkdirAll(longTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		runSmoke(t, longTmp)
	})
}

func TestJSONRPCConnDoesNotDeadlockOnNotificationBurst(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

	rpc := newJSONRPCConn(clientConn, t.TempDir(), newDaemonStderrTracker())
	t.Cleanup(func() { _ = rpc.Close() })

	const burst = 128
	go func() {
		reader := bufio.NewReader(serverConn)
		for i := 0; i < burst; i++ {
			msg, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "receive",
				"params": map[string]any{
					"subscription": 1,
					"result": map[string]any{
						"account": "+15551230000",
						"envelope": map[string]any{
							"source":      "+15557654321",
							"timestamp":   1700000001000 + int64(i),
							"dataMessage": map[string]any{"timestamp": 1700000001000 + int64(i), "message": fmt.Sprintf("msg-%d", i)},
						},
					},
				},
			})
			_, _ = serverConn.Write(append(msg, '\n'))
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(line, &req) == nil {
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []any{}})
			_, _ = serverConn.Write(append(resp, '\n'))
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Call before reading ANY notification from ReceiveNotifications (capacity 64 < burst 128).
	if _, err := rpc.Call(ctx, "listContacts", map[string]any{"account": "+15551230000"}); err != nil {
		t.Fatalf("Call() blocked behind notification burst: %v", err)
	}
	for i := 0; i < burst; i++ {
		select {
		case <-rpc.ReceiveNotifications():
		case <-ctx.Done():
			t.Fatalf("received only %d/%d notifications before timeout", i, burst)
		}
	}
}

func TestDaemonStderrTrackerWaitsForCompleteFailureBlock(t *testing.T) {
	t.Run("multiline exception and stack trace wait until block completes", func(t *testing.T) {
		tracker := newDaemonStderrTracker()
		tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (slow-1), ignoring\n")

		env := &signalEnvelope{DataMessage: &signalDataMessage{Attachments: []signalAttachment{{ID: "slow-1.png"}}}}
		if _, done := tracker.tryTakeForEnvelope(env, 1, false); done {
			t.Fatal("tryTakeForEnvelope must not finalize on header line 1 alone")
		}

		timer := time.AfterFunc(5*time.Millisecond, func() {
			tracker.ingestLine("java.io.IOException: 410 Gone\n")
			tracker.ingestLine("\tat org.asamk.signal.Test(Test.java:1)\n")
			tracker.ingestLine("Caused by: javax.net.ssl.SSLException: reset\n")
			tracker.ingestLine("INFO  ReceiveMessageHandler - done\n")
		})
		defer timer.Stop()

		got := tracker.waitAndTakeForEnvelope(env, 1, 2*time.Second, nil)
		want := map[string]string{"slow-1.png": "java.io.IOException: 410 Gone <- javax.net.ssl.SSLException: reset"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("waitAndTakeForEnvelope = %#v, want %#v", got, want)
		}
	})

	t.Run("multi-attachment envelope collects all causes", func(t *testing.T) {
		tracker := newDaemonStderrTracker()
		env := &signalEnvelope{
			DataMessage: &signalDataMessage{
				Attachments: []signalAttachment{{ID: "att-a.png"}, {ID: "att-b.png"}},
			},
		}
		tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (att-a), ignoring\n")
		tracker.ingestLine("java.io.IOException: first error\n")
		tracker.ingestLine("INFO  ReceiveMessageHandler - moving on\n")
		if _, done := tracker.tryTakeForEnvelope(env, 2, false); done {
			t.Fatal("should keep waiting while second missing attachment cause hasn't arrived")
		}

		timer := time.AfterFunc(5*time.Millisecond, func() {
			tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (att-b), ignoring\n")
			tracker.ingestLine("java.io.IOException: second error\n")
			tracker.ingestLine("INFO  ReceiveMessageHandler - finished\n")
		})
		defer timer.Stop()

		got := tracker.waitAndTakeForEnvelope(env, 2, 2*time.Second, nil)
		want := map[string]string{
			"att-a.png": "java.io.IOException: first error",
			"att-b.png": "java.io.IOException: second error",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("multi-attachment waitAndTakeForEnvelope = %#v, want %#v", got, want)
		}
	})

	t.Run("adjacent open block for another envelope is not truncated", func(t *testing.T) {
		tracker := newDaemonStderrTracker()
		tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (other-att), ignoring\n")

		env1 := &signalEnvelope{DataMessage: &signalDataMessage{Attachments: []signalAttachment{{ID: "env1-att.png"}}}}
		got1 := tracker.waitAndTakeForEnvelope(env1, 1, 5*time.Millisecond, nil)
		if len(got1) != 0 {
			t.Fatalf("unrelated env1 got = %#v, want empty", got1)
		}

		// Finish logging other-att's cause AFTER env1 timed out; cause must not be lost.
		tracker.ingestLine("java.io.IOException: preserved cause\n")
		tracker.ingestLine("INFO  ReceiveMessageHandler - done\n")
		env2 := &signalEnvelope{DataMessage: &signalDataMessage{Attachments: []signalAttachment{{ID: "other-att.png"}}}}
		got2 := tracker.waitAndTakeForEnvelope(env2, 1, 50*time.Millisecond, nil)
		want2 := map[string]string{"other-att.png": "java.io.IOException: preserved cause"}
		if !reflect.DeepEqual(got2, want2) {
			t.Fatalf("env2 got = %#v, want %#v", got2, want2)
		}
	})
}

func TestDaemonSubscribeFailureShutdownDrainAndWALAttachmentRecovery(t *testing.T) {
	t.Run("subscribeReceive failure does not mark connected or ready", func(t *testing.T) {
		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		daemon.subscribeErr = errors.New("subscribe failed")
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatalf("StartPoller(): %v", err)
		}
		exit := <-run.Done()
		if exit.Kind != PollerFailureTransient {
			t.Fatalf("subscribe failure exit = %+v, want transient", exit)
		}
		select {
		case <-run.Ready():
			t.Fatal("run.Ready() must not close when subscribeReceive fails")
		default:
		}
		if status := bridge.Status(); status.Connected {
			t.Fatalf("bridge status Connected=%v after subscribe failure, want false", status.Connected)
		}
	})

	t.Run("crash WAL with AttachmentErrors replays synchronously before subscribe", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		batch := []daemonReceiveNotification{{
			Line:             []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000000654,"dataMessage":{"timestamp":1700000000654,"message":"wal att","attachments":[{"id":"wal-att.jpg","contentType":"image/jpeg"}]}}}`),
			AttachmentErrors: map[string]string{"wal-att.jpg": "java.io.IOException: 410 Gone"},
		}}
		if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", batch); !wrote || err != nil {
			t.Fatalf("appendReceiveWALNotifications = (%v, %v)", wrote, err)
		}

		var walRemovedBeforeSubscribe atomic.Bool
		daemon := newFakeSignalDaemon("+15551230000")
		daemon.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
			if method == "subscribeReceive" {
				_, statErr := os.Stat(bridge.receiveWALPath())
				walRemovedBeforeSubscribe.Store(os.IsNotExist(statErr))
			}
			return nil, nil, false
		}
		var observed []IngressLine
		var obsMu sync.Mutex
		unregister := bridge.ObserveIngressLine(func(line IngressLine) {
			obsMu.Lock()
			observed = append(observed, line)
			obsMu.Unlock()
		})
		defer unregister()

		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })
		ctx, cancel := context.WithCancel(context.Background())
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			cancel()
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()
		cancel()
		<-run.Done()

		if !walRemovedBeforeSubscribe.Load() {
			t.Fatal("WAL should be drained synchronously before subscribeReceive")
		}
		obsMu.Lock()
		defer obsMu.Unlock()
		if len(observed) != 1 || observed[0].AttachmentErrors["wal-att.jpg"] != "java.io.IOException: 410 Gone" {
			t.Fatalf("replayed WAL ingress = %+v", observed)
		}
	})

	t.Run("shutdown drains notifications before unsubscribe and SIGTERM precedes socket close", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

		var serverWriteMu sync.Mutex
		writeServer := func(v any) {
			data, _ := json.Marshal(v)
			serverWriteMu.Lock()
			_, _ = serverConn.Write(append(data, '\n'))
			serverWriteMu.Unlock()
		}
		go func() {
			reader := bufio.NewReader(serverConn)
			for {
				line, err := reader.ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					Method string `json:"method"`
					ID     string `json:"id"`
				}
				if json.Unmarshal(line, &req) != nil {
					continue
				}
				switch req.Method {
				case "listAccounts":
					writeServer(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []map[string]any{{"number": "+15551230000"}}})
				case "listContacts", "listGroups":
					writeServer(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []any{}})
				case "subscribeReceive":
					writeServer(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": 9})
				case "unsubscribeReceive":
					// Emit an in-flight envelope before replying to unsubscribeReceive.
					writeServer(map[string]any{
						"jsonrpc": "2.0",
						"method":  "receive",
						"params": map[string]any{
							"subscription": 9,
							"result": map[string]any{
								"account":  "+15551230000",
								"envelope": map[string]any{"source": "+15557654321", "timestamp": 1700000000999, "dataMessage": map[string]any{"timestamp": 1700000000999, "message": "during-shutdown"}},
							},
						},
					})
					writeServer(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
				}
			}
		}()

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()
		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		rpc := newJSONRPCConn(clientConn, bridge.configDir, newDaemonStderrTracker())
		pd := &processDaemon{jsonRPCConn: rpc, tracker: rpc.tracker}
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return pd, nil })

		ctx, cancel := context.WithCancel(context.Background())
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			cancel()
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()
		cancel()
		<-run.Done()

		msgs, err := store.GetMessagesByConversation("signal:+15557654321", 10)
		if err != nil || len(msgs) != 1 || msgs[0].Body != "during-shutdown" {
			t.Fatalf("shutdown drained messages = (%+v, %v), want during-shutdown persisted", msgs, err)
		}
	})
}

func TestDaemonPreDispatchAccountErrorsAndPoisonDedupe(t *testing.T) {
	t.Run("-32602 missing account classifies as send-not-dispatched and account-invalid", func(t *testing.T) {
		for _, msg := range []string{"Specified account does not exist", "Method requires valid account parameter"} {
			rpcErr := &jsonRPCError{Code: -32602, Message: msg}
			_, err := classifySignalSendResult("send Signal message", "parse", []byte(rpcErr.Error()), rpcErr, false)
			if !IsCommandError(err) || !IsSendNotDispatchedError(err) || !IsSendAccountInvalidError(err) || !IsAccountInvalidError(err) {
				t.Fatalf("classifySignalSendResult(%q) = %v: Command=%v NotDispatched=%v SendInvalid=%v AccInvalid=%v",
					msg, err, IsCommandError(err), IsSendNotDispatchedError(err), IsSendAccountInvalidError(err), IsAccountInvalidError(err))
			}
		}
	})

	t.Run("single poison logged to stderr and notification is not double-counted", func(t *testing.T) {
		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		ctx, cancel := context.WithCancel(context.Background())
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			cancel()
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()

		// 1 poison occurrence reported via both stderr and notification (receivePoisonLimit == 2).
		daemon.mu.Lock()
		daemon.poisonCount = 1
		daemon.mu.Unlock()
		daemon.mustSend(t, daemonReceiveNotification{Exception: `IncomingMessageHandler.getSender() because "content" is null`})

		deadline := time.After(2 * time.Second)
		seenBatch := false
		for !seenBatch {
			select {
			case act := <-run.Activity():
				if act.Detail == "receive_batch" {
					seenBatch = true
				}
			case exit := <-run.Done():
				t.Fatalf("single poison prematurely exited poller: %+v", exit)
			case <-deadline:
				t.Fatal("timed out waiting for single-poison receive_batch")
			}
		}
		for {
			select {
			case act := <-run.Activity():
				if act.Detail == "daemon_heartbeat" {
					goto stayedAlive
				}
			case exit := <-run.Done():
				t.Fatalf("single poison prematurely exited poller after batch: %+v", exit)
			case <-deadline:
				t.Fatal("timed out waiting for post-poison daemon_heartbeat")
			}
		}
	stayedAlive:
		cancel()
		if exit := <-run.Done(); exit.Kind != "" || !errors.Is(exit.Err, context.Canceled) {
			t.Fatalf("post-poison cancel exit = %+v, want clean cancel", exit)
		}
	})
}

func TestProcessDaemonClosesStdinFirstAndEscalatesToSIGTERM(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns child helper process")
	}
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM is Unix-specific")
	}
	runCase := func(t *testing.T, ignoreStdin bool, wantMarker string) {
		t.Helper()
		markerPath := filepath.Join(t.TempDir(), "sigterm-order.txt")
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperSignalDaemonProcess")
		env := append(os.Environ(),
			"GO_WANT_HELPER_SIGNAL_DAEMON=1",
			"HELPER_MARKER_PATH="+markerPath,
		)
		if ignoreStdin {
			env = append(env, "HELPER_IGNORE_STDIN_EOF=1")
		}
		cmd.Env = env
		configureDaemonCmdSysProcAttr(cmd)

		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stderrR, stderrW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdin = stdinR
		cmd.Stdout = stdoutW
		cmd.Stderr = stderrW
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_ = stdinR.Close()
		_ = stdoutW.Close()
		_ = stderrW.Close()

		waitDone := make(chan struct{})
		stderrDone := make(chan struct{})
		tracker := newDaemonStderrTracker()
		go func() {
			defer close(stderrDone)
			tracker.consume(stderrR)
		}()

		procTree := newDaemonProcessTree()
		procTree.attach(cmd)
		stdio := newStdioTransport(stdoutR, stdinW)
		pd := &processDaemon{
			cmd:         cmd,
			stdio:       stdio,
			procTree:    procTree,
			stderrR:     stderrR,
			stderrDone:  stderrDone,
			tracker:     tracker,
			waitDone:    waitDone,
			jsonRPCConn: newJSONRPCConn(stdio, t.TempDir(), tracker),
		}
		go func() {
			pd.waitErr = cmd.Wait()
			close(waitDone)
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := pd.Call(ctx, "ping", nil); err != nil {
			_ = pd.Close(context.Background())
			t.Fatalf("helper ping failed: %v", err)
		}

		var raceWG sync.WaitGroup
		for i := 0; i < 4; i++ {
			raceWG.Add(1)
			go func() {
				defer raceWG.Done()
				_ = pd.WaitError()
			}()
		}

		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		closeErr := pd.Close(closeCtx)
		raceWG.Wait()

		raw, readErr := os.ReadFile(markerPath)
		if readErr != nil || strings.TrimSpace(string(raw)) != wantMarker {
			t.Fatalf("helper marker = (%q, %v), want %s", string(raw), readErr, wantMarker)
		}
		if closeErr == nil || pd.WaitError() == nil {
			t.Fatalf("closeErr=%v waitErr=%v, want non-nil helper exit error", closeErr, pd.WaitError())
		}
		if _, fdErr := pd.stderrR.Read(make([]byte, 1)); !errors.Is(fdErr, os.ErrClosed) {
			t.Fatalf("stderrR after Close() read err = %v, want os.ErrClosed (P2-2)", fdErr)
		}
	}

	t.Run("closes stdin first cleanly", func(t *testing.T) {
		runCase(t, false, "STDIN_CLOSED_FIRST")
	})

	t.Run("escalates to SIGTERM when child ignores stdin EOF", func(t *testing.T) {
		origStdinGrace := daemonStdinCloseGrace
		daemonStdinCloseGrace = 25 * time.Millisecond
		t.Cleanup(func() { daemonStdinCloseGrace = origStdinGrace })
		runCase(t, true, "SIGTERM_ON_ESCALATION")
	})
}

func TestHelperSignalDaemonProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_SIGNAL_DAEMON") != "1" {
		return
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM)

	stdinClosed := make(chan struct{})
	go func() {
		reader := bufio.NewReader(os.Stdin)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				close(stdinClosed)
				return
			}
			var req struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(line, &req) == nil && req.ID != "" {
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "pong"})
				_, _ = os.Stdout.Write(append(resp, '\n'))
			}
		}
	}()

	ignoreStdin := os.Getenv("HELPER_IGNORE_STDIN_EOF") == "1"
	for {
		select {
		case <-sigCh:
			_ = os.WriteFile(os.Getenv("HELPER_MARKER_PATH"), []byte("SIGTERM_ON_ESCALATION"), 0o600)
			os.Exit(7)
		case <-stdinClosed:
			if ignoreStdin {
				stdinClosed = nil
				continue
			}
			_ = os.WriteFile(os.Getenv("HELPER_MARKER_PATH"), []byte("STDIN_CLOSED_FIRST"), 0o600)
			os.Exit(8)
		case <-time.After(5 * time.Second):
			os.Exit(9)
		}
	}
}

func TestJSONRPCConnCallUnblocksWhenWriteBlocksOnCancelOrTimeout(t *testing.T) {
	t.Run("deadline expires while write blocks", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

		rpc := newJSONRPCConn(clientConn, t.TempDir(), newDaemonStderrTracker())
		t.Cleanup(func() { _ = rpc.Close() })

		// Server never reads from serverConn, so unbuffered net.Pipe Write blocks.
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		_, err := rpc.Call(ctx, "listAccounts", nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked write Call() = %v, want DeadlineExceeded", err)
		}
		if _, secondErr := rpc.Call(context.Background(), "listAccounts", nil); secondErr == nil {
			t.Fatal("second Call() after stalled write unexpectedly succeeded")
		}
	})

	t.Run("cancel preempts blocked write immediately", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

		rpc := newJSONRPCConn(clientConn, t.TempDir(), newDaemonStderrTracker())
		t.Cleanup(func() { _ = rpc.Close() })

		ctx, cancel := context.WithCancel(context.Background())
		timer := time.AfterFunc(15*time.Millisecond, cancel)
		defer timer.Stop()

		_, err := rpc.Call(ctx, "listAccounts", nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled blocked write Call() = %v, want Canceled", err)
		}
	})
}

func TestBuildReceiveNotificationIgnoresResultExceptionAndEmptyParams(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })

	resultExc := rpc.buildReceiveNotification(json.RawMessage(`{"subscription":0,"result":{"account":"+15551230000","envelope":null,"exception":{"message":"IncomingMessageHandler.getSender() because \"content\" is null","type":"NullPointerException"}}}`))
	if len(resultExc.Line) != 0 || !strings.Contains(resultExc.Exception, "getSender()") {
		t.Fatalf("result.exception notification = %+v, want empty Line and extracted Exception", resultExc)
	}

	emptyKeepalive := rpc.buildReceiveNotification(json.RawMessage(`{"subscription":0}`))
	if len(emptyKeepalive.Line) != 0 || emptyKeepalive.Exception != "" {
		t.Fatalf("empty params notification = %+v, want empty Line and Exception", emptyKeepalive)
	}
}

func TestDrainReceiveWALHandlesLinesExceeding2MB(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
	hugeText := strings.Repeat("x", 2*1024*1024+16384)
	payload, _ := json.Marshal(map[string]any{
		"account": "+15551230000",
		"envelope": map[string]any{
			"source":    "+15557654321",
			"timestamp": 1700000001234,
			"dataMessage": map[string]any{
				"timestamp": 1700000001234,
				"message":   hugeText,
			},
		},
	})
	if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", []daemonReceiveNotification{{Line: payload}}); !wrote || err != nil {
		t.Fatalf("appendReceiveWALNotifications = (%v, %v)", wrote, err)
	}

	bridge.drainReceiveWAL("+15551230000")
	msgs, err := store.GetMessagesByConversation("signal:+15557654321", 10)
	if err != nil || len(msgs) != 1 || len(msgs[0].Body) != len(hugeText) {
		t.Fatalf("large WAL replay messages = (len=%d, err=%v)", len(msgs), err)
	}
	if _, statErr := os.Stat(bridge.receiveWALPath()); !os.IsNotExist(statErr) {
		t.Fatalf("WAL still present after >2MB replay: %v", statErr)
	}
}

func TestShutdownDrainsToWALWithoutDeletingWhenDurableObserverInstalled(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	configDir := t.TempDir()
	bridge := &Bridge{account: "+15551230000", configDir: configDir, store: store, logger: zerolog.Nop()}

	daemon1 := newFakeSignalDaemon("+15551230000")
	daemon1.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
		if method == "unsubscribeReceive" {
			if !daemon1.send(daemonReceiveNotification{
				Line:             []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000002000,"dataMessage":{"timestamp":1700000002000,"message":"shutdown-v2-safe","attachments":[{"id":"shut.png","contentType":"image/png"}]}}}`),
				AttachmentErrors: map[string]string{"shut.png": "java.io.IOException: 410 Gone"},
			}) {
				t.Errorf("fake signal daemon dropped a notification: it was closed or its buffer was full")
			}
		}
		return nil, nil, false
	}

	var gen2Observed []IngressLine
	var gen2Mu sync.Mutex
	gen := 0
	daemon2 := newFakeSignalDaemon("+15551230000")
	installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) {
		gen++
		if gen == 1 {
			return daemon1, nil
		}
		return daemon2, nil
	})

	unregister1 := bridge.ObserveIngressLine(func(IngressLine) {})
	ctx1, cancel1 := context.WithCancel(context.Background())
	run1, err := bridge.StartPoller(ctx1)
	if err != nil {
		cancel1()
		t.Fatalf("gen1 StartPoller(): %v", err)
	}
	<-run1.Ready()
	unregister1()
	cancel1()
	<-run1.Done()

	if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
		t.Fatalf("WAL must remain on disk after durable observer shutdown drain: %v", statErr)
	}

	unregister2 := bridge.ObserveIngressLine(func(line IngressLine) {
		gen2Mu.Lock()
		gen2Observed = append(gen2Observed, line)
		gen2Mu.Unlock()
	})
	defer unregister2()

	ctx2, cancel2 := context.WithCancel(context.Background())
	run2, err := bridge.StartPoller(ctx2)
	if err != nil {
		cancel2()
		t.Fatalf("gen2 StartPoller(): %v", err)
	}
	<-run2.Ready()
	cancel2()
	<-run2.Done()

	gen2Mu.Lock()
	defer gen2Mu.Unlock()
	if len(gen2Observed) != 1 || gen2Observed[0].AttachmentErrors["shut.png"] != "java.io.IOException: 410 Gone" {
		t.Fatalf("gen2 replayed ingress = %+v, want shutdown-v2-safe with shut.png error", gen2Observed)
	}
}

func TestDaemonStderrEdgeCasesAndPoisonBatchOrder(t *testing.T) {
	// Stack trace \tat ...getSender(...) must NOT re-arm sawGetSender after poisonCount++.
	tracker := newDaemonStderrTracker()
	tracker.ingestLine(`Cannot invoke "...getSender()" because "content" is null` + "\n")
	tracker.ingestLine("\tat org.asamk.signal.IncomingMessageHandler.getSender(IncomingMessageHandler.java:42)\n")
	tracker.ingestLine("Something else because content is null\n")
	if got := tracker.consumePoisonCount(); got != 1 {
		t.Fatalf("poisonCount with stack frame = %d, want 1", got)
	}

	// Evicting past daemonFailureMaxEntries preserves recent entries instead of wiping all.
	for i := 0; i <= daemonFailureMaxEntries; i++ {
		tracker.ingestLine(fmt.Sprintf("WARN  AttachmentHelper - Failed to download attachment (id-%d), ignoring\n", i))
		tracker.ingestLine(fmt.Sprintf("java.io.IOException: err-%d\n", i))
		tracker.ingestLine("INFO  ReceiveMessageHandler - ok\n")
	}
	newest := fmt.Sprintf("id-%d.bin", daemonFailureMaxEntries)
	envNewest := &signalEnvelope{DataMessage: &signalDataMessage{Attachments: []signalAttachment{{ID: newest}}}}
	if got := tracker.waitAndTakeForEnvelope(envNewest, 1, 5*time.Millisecond, nil); got[newest] == "" {
		t.Fatalf("newest failure %s was lost on overflow: %#v", newest, got)
	}
	oldest := "id-0.bin"
	envOldest := &signalEnvelope{DataMessage: &signalDataMessage{Attachments: []signalAttachment{{ID: oldest}}}}
	if got := tracker.waitAndTakeForEnvelope(envOldest, 1, 5*time.Millisecond, nil); len(got) != 0 {
		t.Fatalf("oldest failure %s should have been evicted: %#v", oldest, got)
	}

	// Batch ending in healthy envelope clears invalid streak even if earlier items matched limit.
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
	daemon := newFakeSignalDaemon("+15551230000")
	installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

	// Queue the whole batch before the poller starts. Sent one by one after
	// Ready, the receive loop could drain the invalid-account exceptions
	// before the healthy envelope arrived and park the account (issue #359).
	for i := 0; i < receiveAccountInvalidLimit; i++ {
		if !daemon.send(daemonReceiveNotification{Exception: "Invalid account +15551230000"}) {
			t.Fatal("fake daemon dropped an invalid-account exception")
		}
	}
	if !daemon.send(daemonReceiveNotification{
		Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000003000,"dataMessage":{"timestamp":1700000003000,"message":"recovered"}}}`),
	}) {
		t.Fatal("fake daemon dropped the healthy envelope")
	}

	ctx, cancel := context.WithCancel(context.Background())
	run, err := bridge.StartPoller(ctx)
	if err != nil {
		cancel()
		t.Fatalf("StartPoller(): %v", err)
	}
	<-run.Ready()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case act := <-run.Activity():
			if act.Detail == "daemon_heartbeat" {
				goto clearedOK
			}
		case exit := <-run.Done():
			t.Fatalf("healthy item at end of batch should prevent invalid-account park: %+v", exit)
		case <-deadline:
			t.Fatal("timed out waiting for heartbeat")
		}
	}
clearedOK:
	cancel()
	<-run.Done()
}

func TestBuildReceiveNotificationUnescapesExceptionAndTriggersPoisonLimit(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })

	resultExc := rpc.buildReceiveNotification(json.RawMessage(`{"subscription":0,"result":{"account":"+15551230000","envelope":null,"exception":{"message":"IncomingMessageHandler.getSender() because \"content\" is null","type":"NullPointerException"}}}`))
	if len(resultExc.Line) != 0 {
		t.Fatalf("Line = %q, want empty", resultExc.Line)
	}
	if got := signalReceivePoisonFingerprint(errors.New(resultExc.Exception), nil); got != signalGetSenderPoisonFingerprint {
		t.Fatalf("poison fingerprint(%q) = %q, want %q", resultExc.Exception, got, signalGetSenderPoisonFingerprint)
	}

	// End-to-end JSON-RPC batch over real socket: [healthy, escaped poison], then [escaped poison].
	pipeClient, pipeServer := net.Pipe()
	t.Cleanup(func() { _ = pipeClient.Close(); _ = pipeServer.Close() })
	rpc2 := newJSONRPCConn(pipeClient, t.TempDir(), newDaemonStderrTracker())
	pd := &processDaemon{jsonRPCConn: rpc2, tracker: rpc2.tracker}

	go func() {
		reader := bufio.NewReader(pipeServer)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var req struct {
				Method string `json:"method"`
				ID     string `json:"id"`
			}
			if json.Unmarshal(line, &req) != nil {
				continue
			}
			switch req.Method {
			case "listAccounts":
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []map[string]any{{"number": "+15551230000"}}})
				_, _ = pipeServer.Write(append(resp, '\n'))
			case "listContacts", "listGroups":
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []any{}})
				_, _ = pipeServer.Write(append(resp, '\n'))
			case "subscribeReceive":
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": 1})
				_, _ = pipeServer.Write(append(resp, '\n'))
				for _, payload := range []string{
					`{"jsonrpc":"2.0","method":"receive","params":{"subscription":1,"result":{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000004000,"dataMessage":{"timestamp":1700000004000,"message":"ok"}}}}}`,
					`{"jsonrpc":"2.0","method":"receive","params":{"subscription":1,"result":{"account":"+15551230000","envelope":null,"exception":{"message":"Cannot invoke \"...getSender()\" because \"content\" is null","type":"NullPointerException"}}}}`,
					`{"jsonrpc":"2.0","method":"receive","params":{"subscription":1,"result":{"account":"+15551230000","envelope":null,"exception":{"message":"Cannot invoke \"...getSender()\" because \"content\" is null","type":"NullPointerException"}}}}`,
				} {
					_, _ = pipeServer.Write([]byte(payload + "\n"))
				}
			}
		}
	}()

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
	installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return pd, nil })
	run, err := bridge.StartPoller(context.Background())
	if err != nil {
		t.Fatalf("StartPoller(): %v", err)
	}
	select {
	case exit := <-run.Done():
		if exit.Kind != PollerFailureUpgrade || exit.Fingerprint != signalGetSenderPoisonFingerprint {
			t.Fatalf("escaped JSON poison exit = %+v, want upgrade/%s", exit, signalGetSenderPoisonFingerprint)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upgrade_required exit on escaped JSON poison")
	}
}

func TestWriteRequestAbortDrainsQueuedNotificationsBeforeClose(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

	rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })

	// Enqueue notifications BEFORE server stops reading, then stall writeRequest.
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "receive",
		"params": map[string]any{
			"subscription": 1,
			"result": map[string]any{
				"account":  "+15551230000",
				"envelope": map[string]any{"source": "+15557654321", "timestamp": 1700000005000, "dataMessage": map[string]any{"timestamp": 1700000005000, "message": "queued-before-write-timeout"}},
			},
		},
	})
	_, _ = serverConn.Write(append(payload, '\n'))

	// Wait until readLoop has enqueued it into rawQueue, before draining ReceiveNotifications().
	waitForCondition(t, time.Second, func() bool {
		rpc.queueMu.Lock()
		n := len(rpc.rawQueue)
		rpc.queueMu.Unlock()
		return n == 1 || len(rpc.ReceiveNotifications()) == 1
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := rpc.Call(ctx, "unsubscribeReceive", map[string]any{"subscription": 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled Call() = %v, want DeadlineExceeded", err)
	}

	// FlushNotifications + draining ReceiveNotifications must still succeed cleanly!
	flushDone := make(chan error, 1)
	go func() {
		flushDone <- rpc.FlushNotifications(context.Background())
	}()

	select {
	case notif, ok := <-rpc.ReceiveNotifications():
		if !ok || !bytes.Contains(notif.Line, []byte("queued-before-write-timeout")) {
			t.Fatalf("drained notif = (%+v, ok=%v), want queued message", notif, ok)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for queued notification after write timeout")
	}
	if err := <-flushDone; err != nil {
		t.Fatalf("FlushNotifications() after write timeout = %v, want nil", err)
	}
}

func TestDaemonStderrTrackerCompactsFailureOrderAndKeepsHeaderOnDeepStack(t *testing.T) {
	tracker := newDaemonStderrTracker()
	tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (orphan-0), ignoring\n")
	tracker.ingestLine("java.io.IOException: orphan error\n")
	tracker.ingestLine("INFO  ReceiveMessageHandler - done\n")

	for i := 0; i < 350; i++ {
		id := fmt.Sprintf("steady-%d", i)
		tracker.ingestLine(fmt.Sprintf("WARN  AttachmentHelper - Failed to download attachment (%s), ignoring\n", id))
		tracker.ingestLine(fmt.Sprintf("java.io.IOException: err-%d\n", i))
		tracker.ingestLine("INFO  ReceiveMessageHandler - ok\n")
		env := &signalEnvelope{DataMessage: &signalDataMessage{Attachments: []signalAttachment{{ID: id + ".bin"}}}}
		got := tracker.waitAndTakeForEnvelope(env, 1, 50*time.Millisecond, nil)
		if got[id+".bin"] == "" {
			t.Fatalf("iteration %d lost failure", i)
		}
	}
	tracker.mu.Lock()
	orderLen := len(tracker.failureOrder)
	mapLen := len(tracker.failures)
	tracker.mu.Unlock()
	if mapLen != 1 || orderLen > daemonFailureMaxEntries {
		t.Fatalf("failureOrder leaked: mapLen=%d orderLen=%d", mapLen, orderLen)
	}

	// Deep stack trace (>2500 frames) preserves header and extracts Caused by.
	tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (deep-1), ignoring\n")
	tracker.ingestLine("java.io.IOException: deep root\n")
	for i := 0; i < 2600; i++ {
		tracker.ingestLine(fmt.Sprintf("\tat org.example.DeepFrame.m%d(DeepFrame.java:%d)\n", i, i))
	}
	tracker.ingestLine("Caused by: java.net.SocketTimeoutException: read timed out\n")
	tracker.ingestLine("INFO  ReceiveMessageHandler - done\n")

	envDeep := &signalEnvelope{DataMessage: &signalDataMessage{Attachments: []signalAttachment{{ID: "deep-1.bin"}}}}
	gotDeep := tracker.waitAndTakeForEnvelope(envDeep, 1, 50*time.Millisecond, nil)
	wantDeep := map[string]string{"deep-1.bin": "java.io.IOException: deep root <- java.net.SocketTimeoutException: read timed out"}
	if !reflect.DeepEqual(gotDeep, wantDeep) {
		t.Fatalf("deep stack failure = %#v, want %#v", gotDeep, wantDeep)
	}
}

func TestLargeRecoveryStatus(t *testing.T) {
	bridge := &Bridge{configDir: t.TempDir(), logger: zerolog.Nop()}
	huge := strings.Repeat("y", 2*1024*1024+4096)
	if err := bridge.appendReceiveRecoveryRecord("+15551230000", []byte(`{"raw":"`+huge+`"}`), "test_large", nil); err != nil {
		t.Fatalf("appendReceiveRecoveryRecord(): %v", err)
	}
	status := bridge.receiveRecoveryStatus()
	if status == nil || status.PendingCount != 1 || status.LastIssueReason != "test_large" {
		t.Fatalf("receiveRecoveryStatus() = %+v, want PendingCount=1 reason=test_large", status)
	}
}

func TestRunLinkPollerCancelDuringReceiveHandoffDoesNotHang(t *testing.T) {
	origLink, origCLI, origVersion, origStarter := startSignalLink, runSignalCLI, probeSignalCLIVersion, startSignalDaemon
	t.Cleanup(func() {
		startSignalLink = origLink
		runSignalCLI = origCLI
		probeSignalCLIVersion = origVersion
		startSignalDaemon = origStarter
	})

	startSignalLink = func(context.Context, string) (io.ReadCloser, func() error, error) {
		return io.NopCloser(strings.NewReader("sgnl://linkdevice?uuid=handoff\n")), func() error { return nil }, nil
	}
	runSignalCLI = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte(`[{"number":"+15551230000"}]`), nil
	}
	probeSignalCLIVersion = func(context.Context) ([]byte, error) { return []byte("signal-cli 0.14.10\n"), nil }
	startSignalDaemon = func(ctx context.Context, _ string, _ zerolog.Logger) (SignalDaemon, error) {
		return newFakeSignalDaemon("+15551230000"), nil
	}

	var bridge *Bridge
	handoffTriggered := make(chan struct{})
	var closeResult sync.Once
	bridge = &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		callbacks: Callbacks{
			OnStatusChange: func() {
				// Trigger cancelBackgroundWork right during the handoff window when
				// runLinkPoller emitted Connecting=true / Pairing=false before runReceiveLoop.
				status := bridge.Status()
				if status.Account == "+15551230000" && !status.Pairing && status.Connecting {
					closeResult.Do(func() {
						bridge.cancelBackgroundWork(false)
						close(handoffTriggered)
					})
				}
			},
		},
	}
	if err := bridge.Connect(); err != nil {
		t.Fatalf("Connect(): %v", err)
	}
	select {
	case <-handoffTriggered:
	case <-time.After(2 * time.Second):
		_ = bridge.Close()
		t.Fatal("timed out waiting for link->receive handoff status callback")
	}
	done := make(chan struct{})
	go func() {
		_ = bridge.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Bridge.Close() hung after cancellation during link->receive handoff")
	}
}

func TestDrainOnShutdownFlushesQueueAfterUnsubscribeTimesOut(t *testing.T) {
	origGrace := daemonStopGrace
	daemonStopGrace = 30 * time.Millisecond
	t.Cleanup(func() { daemonStopGrace = origGrace })

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

	rpc := newJSONRPCConn(clientConn, t.TempDir(), newDaemonStderrTracker())
	pd := &processDaemon{jsonRPCConn: rpc, tracker: rpc.tracker}

	// Gate server reader on unsubscribeReceive: emit a notification AFTER unsubscribe
	// arrives, then intentionally withhold the response so unsubscribeReceive hits daemonStopGrace.
	unsubSeen := make(chan struct{})
	go func() {
		reader := bufio.NewReader(serverConn)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var req struct {
				Method string `json:"method"`
				ID     string `json:"id"`
			}
			if json.Unmarshal(line, &req) != nil {
				continue
			}
			switch req.Method {
			case "listAccounts":
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []map[string]any{{"number": "+15551230000"}}})
				_, _ = serverConn.Write(append(resp, '\n'))
			case "listContacts", "listGroups":
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []any{}})
				_, _ = serverConn.Write(append(resp, '\n'))
			case "subscribeReceive":
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": 1})
				_, _ = serverConn.Write(append(resp, '\n'))
			case "unsubscribeReceive":
				notif, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"method":  "receive",
					"params": map[string]any{
						"subscription": 1,
						"result": map[string]any{
							"account":  "+15551230000",
							"envelope": map[string]any{"source": "+15557654321", "timestamp": 1700000006000, "dataMessage": map[string]any{"timestamp": 1700000006000, "message": "after-unsub-timeout"}},
						},
					},
				})
				_, _ = serverConn.Write(append(notif, '\n'))
				close(unsubSeen)
				// Never reply to unsubscribeReceive so unsubCtx times out at daemonStopGrace.
				return
			}
		}
	}()

	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
	installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return pd, nil })

	ctx, cancel := context.WithCancel(context.Background())
	run, err := bridge.StartPoller(ctx)
	if err != nil {
		cancel()
		t.Fatalf("StartPoller(): %v", err)
	}
	<-run.Ready()
	cancel()
	<-unsubSeen
	<-run.Done()

	msgs, err := store.GetMessagesByConversation("signal:+15557654321", 10)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "after-unsub-timeout" {
		t.Fatalf("messages after unsub timeout = (%+v, %v), want after-unsub-timeout persisted", msgs, err)
	}
}

func TestWriteRequestConcurrentCancelNeverStallsWriteDeadline(t *testing.T) {
	for i := 0; i < 40; i++ {
		clientConn, serverConn := net.Pipe()
		rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
		// Cancel concurrently while Call attempts Write on an unread pipe.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		go func() {
			runtime.Gosched()
			cancel()
		}()
		start := time.Now()
		_, err := rpc.Call(ctx, "listAccounts", nil)
		elapsed := time.Since(start)
		_ = rpc.Close()
		_ = clientConn.Close()
		_ = serverConn.Close()
		if err == nil {
			t.Fatalf("iter %d: Call unexpectedly succeeded on unread pipe", i)
		}
		if elapsed > time.Second {
			t.Fatalf("iter %d: concurrent cancel stalled Call for %v (deadline overwritten)", i, elapsed)
		}
	}
}

type blockingWriteConn struct {
	net.Conn
	entered   chan struct{}
	enterOnce sync.Once
}

func (b *blockingWriteConn) Write(p []byte) (int, error) {
	b.enterOnce.Do(func() { close(b.entered) })
	return b.Conn.Write(p)
}

func TestWriteRequestSemaphorePreemptsConcurrentCallersOnContextDone(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

	bw := &blockingWriteConn{Conn: clientConn, entered: make(chan struct{})}
	rpc := newJSONRPCConn(bw, t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })

	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel1()
	done1 := make(chan error, 1)
	go func() {
		_, err := rpc.Call(ctx1, "send", nil)
		done1 <- err
	}()
	<-bw.entered

	ctx2, cancel2 := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel2()
	start := time.Now()
	_, err2 := rpc.Call(ctx2, "listAccounts", nil)
	elapsed := time.Since(start)
	if !errors.Is(err2, context.DeadlineExceeded) {
		t.Fatalf("Call(shortCtx) while writer blocked = %v, want DeadlineExceeded", err2)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("Call(shortCtx) waited %v on blocked writer lock", elapsed)
	}
	cancel1()
	<-done1
}

func TestPreCancelUnregisterAndStaleGenerationPreserveWALForNextStartup(t *testing.T) {
	t.Run("pre-cancel notification after unregister keeps WAL across generation restart", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		daemon1 := newFakeSignalDaemon("+15551230000")
		daemon2 := newFakeSignalDaemon("+15551230000")
		gen := 0
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) {
			gen++
			if gen == 1 {
				return daemon1, nil
			}
			return daemon2, nil
		})

		unregister1 := bridge.ObserveIngressLine(func(IngressLine) {})
		ctx1, cancel1 := context.WithCancel(context.Background())
		run1, err := bridge.StartPoller(ctx1)
		if err != nil {
			cancel1()
			t.Fatalf("gen1 StartPoller(): %v", err)
		}
		<-run1.Ready()

		// Detach observer BEFORE ctx1 cancel, simulating Adapter/Supervisor retirement window.
		unregister1()
		daemon1.mustSend(t, daemonReceiveNotification{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000007000,"dataMessage":{"timestamp":1700000007000,"message":"pre-cancel-after-unregister"}}}`),
		})
		deadline := time.After(2 * time.Second)
		for {
			select {
			case act := <-run1.Activity():
				if act.Detail == "receive_batch" {
					goto batchHandled
				}
			case <-deadline:
				cancel1()
				t.Fatal("timed out waiting for pre-cancel receive_batch")
			}
		}
	batchHandled:
		cancel1()
		<-run1.Done()

		if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
			t.Fatalf("WAL should be kept after unregistered live batch: %v", statErr)
		}

		var gen2Observed []IngressLine
		unregister2 := bridge.ObserveIngressLine(func(line IngressLine) { gen2Observed = append(gen2Observed, line) })
		defer unregister2()
		ctx2, cancel2 := context.WithCancel(context.Background())
		run2, err := bridge.StartPoller(ctx2)
		if err != nil {
			cancel2()
			t.Fatalf("gen2 StartPoller(): %v", err)
		}
		<-run2.Ready()
		cancel2()
		<-run2.Done()

		if len(gen2Observed) != 1 || !bytes.Contains(gen2Observed[0].Line, []byte("pre-cancel-after-unregister")) {
			t.Fatalf("gen2Observed = %+v, want pre-cancel-after-unregister replayed", gen2Observed)
		}
	})

	t.Run("active observer returning ReportIngressStale preserves WAL in live batch and WAL replay", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		unregister := bridge.ObserveIngressLine(func(IngressLine) {
			bridge.ReportIngressStale()
		})
		defer unregister()

		batch := []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000008000,"dataMessage":{"timestamp":1700000008000,"message":"stale-gate-batch"}}}`),
		}}
		if err := bridge.handleDaemonReceiveBatch("+15551230000", batch); err != nil {
			t.Fatalf("handleDaemonReceiveBatch(): %v", err)
		}
		if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
			t.Fatalf("WAL deleted despite ReportIngressStale in live batch: %v", statErr)
		}

		// Interrupted startup WAL replay hitting ReportIngressStale must keep WAL too.
		bridge.drainReceiveWAL("+15551230000")
		if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
			t.Fatalf("WAL deleted despite ReportIngressStale in drainReceiveWAL: %v", statErr)
		}

		// Once active generation accepts cleanly, drainReceiveWAL deletes WAL.
		unregister()
		var committed []IngressLine
		unregisterOK := bridge.ObserveIngressLine(func(line IngressLine) { committed = append(committed, line) })
		defer unregisterOK()
		bridge.drainReceiveWAL("+15551230000")
		if len(committed) != 1 || !bytes.Contains(committed[0].Line, []byte("stale-gate-batch")) {
			t.Fatalf("committed = %+v, want stale-gate-batch", committed)
		}
		if _, statErr := os.Stat(bridge.receiveWALPath()); !os.IsNotExist(statErr) {
			t.Fatalf("WAL still exists after clean replay: %v", statErr)
		}
	})

	t.Run("subsequent healthy batch does not delete WAL preserved by earlier ReportIngressError", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		var failNext atomic.Bool
		failNext.Store(true)
		var committed []string
		unregister := bridge.ObserveIngressLine(func(line IngressLine) {
			if failNext.Load() {
				bridge.ReportIngressError(errors.New("transient v2 sqlite busy"))
				return
			}
			committed = append(committed, string(line.Line))
		})
		defer unregister()

		batch1 := []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000009001,"dataMessage":{"timestamp":1700000009001,"message":"failed-live-1"}}}`),
		}}
		if err := bridge.handleDaemonReceiveBatch("+15551230000", batch1); err != nil {
			t.Fatalf("batch1: %v", err)
		}
		if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
			t.Fatalf("WAL deleted after failed batch1: %v", statErr)
		}

		// Batch 2 succeeds while generation remains alive: WAL MUST stay intact for batch 1!
		failNext.Store(false)
		batch2 := []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000009002,"dataMessage":{"timestamp":1700000009002,"message":"healthy-live-2"}}}`),
		}}
		if err := bridge.handleDaemonReceiveBatch("+15551230000", batch2); err != nil {
			t.Fatalf("batch2: %v", err)
		}
		if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
			t.Fatalf("healthy batch2 wiped out WAL preserved by batch1: %v", statErr)
		}

		// Clean startup drainReceiveWAL replays both batch1 & batch2 and then removes WAL.
		committed = nil
		bridge.drainReceiveWAL("+15551230000")
		if len(committed) != 2 || !strings.Contains(committed[0], "failed-live-1") || !strings.Contains(committed[1], "healthy-live-2") {
			t.Fatalf("replayed WAL = %v, want failed-live-1 and healthy-live-2", committed)
		}
		if _, statErr := os.Stat(bridge.receiveWALPath()); !os.IsNotExist(statErr) {
			t.Fatalf("WAL still exists after clean full replay: %v", statErr)
		}
	})

	t.Run("healthy live batch does not delete WAL preserved by failed startup drainReceiveWAL", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		crashEntry := []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000010001,"dataMessage":{"timestamp":1700000010001,"message":"startup-wal-entry"}}}`),
		}}
		if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", crashEntry); !wrote || err != nil {
			t.Fatalf("seed WAL = (%v, %v)", wrote, err)
		}

		var failNext atomic.Bool
		failNext.Store(true)
		var committed []string
		unregister := bridge.ObserveIngressLine(func(line IngressLine) {
			if failNext.Load() {
				bridge.ReportIngressError(errors.New("startup v2 busy"))
				return
			}
			committed = append(committed, string(line.Line))
		})
		defer unregister()

		bridge.drainReceiveWAL("+15551230000")
		if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
			t.Fatalf("WAL deleted despite startup drain error: %v", statErr)
		}

		failNext.Store(false)
		liveBatch := []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000010002,"dataMessage":{"timestamp":1700000010002,"message":"live-after-failed-startup"}}}`),
		}}
		if err := bridge.handleDaemonReceiveBatch("+15551230000", liveBatch); err != nil {
			t.Fatalf("liveBatch: %v", err)
		}
		if _, statErr := os.Stat(bridge.receiveWALPath()); statErr != nil {
			t.Fatalf("liveBatch deleted WAL entry preserved by failed startup drain: %v", statErr)
		}

		committed = nil
		bridge.drainReceiveWAL("+15551230000")
		if len(committed) != 2 || !strings.Contains(committed[0], "startup-wal-entry") || !strings.Contains(committed[1], "live-after-failed-startup") {
			t.Fatalf("replayed WAL = %v, want startup-wal-entry and live-after-failed-startup", committed)
		}
		if _, statErr := os.Stat(bridge.receiveWALPath()); !os.IsNotExist(statErr) {
			t.Fatalf("WAL still exists after clean full replay: %v", statErr)
		}
	})
}

func TestPR328ReviewFixesCoverage(t *testing.T) {
	t.Run("P0-2 newSignalRunTmpDir falls back when shared root is a symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink/uid checks apply on Unix")
		}
		baseTmp := t.TempDir()
		t.Setenv("TMPDIR", baseTmp)
		victim := filepath.Join(baseTmp, "victim-dir")
		if err := os.MkdirAll(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, signalTmpRoot()); err != nil {
			t.Fatal(err)
		}
		dir, cleanup, err := newSignalRunTmpDir()
		if err != nil {
			t.Fatalf("newSignalRunTmpDir(): %v", err)
		}
		defer cleanup()
		if strings.HasPrefix(dir, signalTmpRoot()) || strings.HasPrefix(dir, victim) {
			t.Fatalf("run dir %q escaped into squatted symlink target", dir)
		}
	})

	t.Run("P0-4 heartbeat failure drains buffered notifications to WAL", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		var obsMu sync.Mutex
		var observed []IngressLine
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			obsMu.Lock()
			observed = append(observed, line)
			obsMu.Unlock()
		})
		defer unreg()

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()

		daemon.mu.Lock()
		daemon.accounts = nil
		daemon.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
			if method == "listAccounts" {
				// Enqueue a notification right as heartbeat fails.
				if !daemon.send(daemonReceiveNotification{
					Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000020001,"dataMessage":{"timestamp":1700000020001,"message":"drained-on-hb-fail"}}}`),
				}) {
					t.Errorf("fake signal daemon dropped a notification: it was closed or its buffer was full")
				}
			}
			return nil, nil, false
		}
		daemon.mu.Unlock()

		exit := <-run.Done()
		if exit.Kind != PollerFailureTransient {
			t.Fatalf("heartbeat failure exit = %+v, want transient", exit)
		}
		msgs, err := store.GetMessagesByConversation("signal:+15557654321", 10)
		if err != nil || len(msgs) != 1 || msgs[0].Body != "drained-on-hb-fail" {
			t.Fatalf("messages after heartbeat failure = (%+v, %v), want drained-on-hb-fail", msgs, err)
		}
	})

	t.Run("P1-6 contacts and groups refresh before WAL replay and subscribeReceive", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop(), groupNames: map[string]string{}, contactByACI: map[string]string{}}
		walEntry := []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"sourceUuid":"aci-wal-user","timestamp":1700000021001,"dataMessage":{"timestamp":1700000021001,"message":"wal-aci-resolved"}}}`),
		}}
		if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", walEntry); !wrote || err != nil {
			t.Fatalf("seed WAL = (%v, %v)", wrote, err)
		}

		daemon := newFakeSignalDaemon("+15551230000")
		daemon.contacts = []map[string]any{{"number": "+15557654321", "uuid": "aci-wal-user"}}
		daemon.groups = []map[string]any{{"id": "grp-cold", "name": "Cold Group"}}
		var order []string
		var orderMu sync.Mutex
		daemon.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
			orderMu.Lock()
			order = append(order, method)
			orderMu.Unlock()
			return nil, nil, false
		}
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		ctx, cancel := context.WithCancel(context.Background())
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			cancel()
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()
		cancel()
		<-run.Done()

		msgs, err := store.GetMessagesByConversation("signal:+15557654321", 10)
		if err != nil || len(msgs) != 1 || msgs[0].Body != "wal-aci-resolved" {
			t.Fatalf("ACI WAL entry not resolved via pre-WAL contact refresh: %+v, %v", msgs, err)
		}
		orderMu.Lock()
		defer orderMu.Unlock()
		idxContacts := slices.Index(order, "listContacts")
		idxGroups := slices.Index(order, "listGroups")
		idxSub := slices.Index(order, "subscribeReceive")
		if idxContacts == -1 || idxGroups == -1 || idxSub == -1 || idxContacts > idxSub || idxGroups > idxSub {
			t.Fatalf("RPC call order = %v, want listContacts and listGroups before subscribeReceive", order)
		}
	})

	t.Run("P1-7 sweepSignalTmpRoot protects dir with live .daemon.pid and verifies orphan cmdline", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		root := signalTmpRoot()
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		origAlive := isProcessAlive
		liveChildPID := 919191
		isProcessAlive = func(pid int) bool { return pid == liveChildPID }
		t.Cleanup(func() { isProcessAlive = origAlive })

		orphanDir := filepath.Join(root, "run-999999-orphan")
		if err := os.MkdirAll(orphanDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(orphanDir, ".daemon.pid"), []byte(strconv.Itoa(liveChildPID)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * signalRunTmpMaxAge)
		_ = os.Chtimes(orphanDir, old, old)
		sweepSignalTmpRoot(zerolog.Nop(), signalRunTmpMaxAge)
		if _, err := os.Stat(orphanDir); err != nil {
			t.Fatalf("orphan dir with live .daemon.pid was swept: %v", err)
		}

		// Current test process pid does not match signal-cli jsonRpc cmdline, so orphan verifier rejects it.
		if isVerifiedOrphanSignalDaemon(context.Background(), daemonPIDRecord{PID: os.Getpid(), ConfigDir: "/nonexistent"}, "/nonexistent", "signal-cli") {
			t.Fatal("self PID should not be treated as orphan")
		}
		if isVerifiedOrphanSignalDaemon(context.Background(), daemonPIDRecord{PID: liveChildPID, ConfigDir: "/some/cfg"}, "/some/cfg", "signal-cli") {
			t.Fatal("non-matching/synthetic PID cmdline must not pass orphan verification")
		}
	})

	t.Run("P1-8 leaked stderr pipe past child exit does not hang Close", func(t *testing.T) {
		origGrace := daemonPipeDrainGrace
		daemonPipeDrainGrace = 40 * time.Millisecond
		t.Cleanup(func() { daemonPipeDrainGrace = origGrace })

		stderrR, stderrW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stderrR.Close(); _ = stderrW.Close() })

		tracker := newDaemonStderrTracker()
		stderrDone := make(chan struct{})
		go func() {
			defer close(stderrDone)
			tracker.consume(stderrR)
		}()
		waitDone := make(chan struct{})
		close(waitDone) // Simulate child exited while a descendant still holds stderrW open.

		pd := &processDaemon{
			stderrR:    stderrR,
			stderrDone: stderrDone,
			tracker:    tracker,
			waitDone:   waitDone,
		}
		done := make(chan struct{})
		go func() {
			_ = pd.Close(context.Background())
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("processDaemon.Close() hung when descendant held stderr open")
		}
	})

	t.Run("P1-10 matchProbedAccount requires exact match and exception streak fails transient", func(t *testing.T) {
		if got := matchProbedAccount([]string{"+19991112222"}, "+15551230000"); got != "" {
			t.Fatalf("matchProbedAccount(mismatch) = %q, want empty", got)
		}
		if got := matchProbedAccount([]string{"+19991112222"}, ""); got != "+19991112222" {
			t.Fatalf("matchProbedAccount(empty expected) = %q, want first account", got)
		}

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })
		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatalf("StartPoller(): %v", err)
		}
		<-run.Ready()
		for i := 0; i < receiveExceptionLimit; i++ {
			daemon.mustSend(t, daemonReceiveNotification{Exception: "WebSocket receive loop died unexpectedly"})
		}
		exit := <-run.Done()
		if exit.Kind != PollerFailureTransient || !strings.Contains(exit.Err.Error(), "WebSocket receive loop died") {
			t.Fatalf("receive exception streak exit = %+v, want transient receive failure", exit)
		}
	})

	t.Run("P1-11 WAL retry recovers after transient error and removes WAL", func(t *testing.T) {
		origRetry := walRetryInitialDelay
		walRetryInitialDelay = 20 * time.Millisecond
		t.Cleanup(func() { walRetryInitialDelay = origRetry })

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatalf("db.New(): %v", err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		var failFirst atomic.Bool
		failFirst.Store(true)
		var obsMu sync.Mutex
		var observed []string
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			if failFirst.Load() {
				bridge.ReportIngressError(errors.New("transient busy"))
				return
			}
			obsMu.Lock()
			observed = append(observed, string(line.Line))
			obsMu.Unlock()
		})
		defer unreg()

		ctx, cancel := context.WithCancel(context.Background())
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			cancel()
			t.Fatalf("StartPoller(): %v", err)
		}
		defer func() {
			cancel()
			<-run.Done()
		}()
		<-run.Ready()

		daemon.mustSend(t, daemonReceiveNotification{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000022001,"dataMessage":{"timestamp":1700000022001,"message":"retry-me"}}}`),
		})
		waitForCondition(t, time.Second, func() bool {
			return bridge.walRetained.Load()
		})
		failFirst.Store(false)
		waitForCondition(t, 2*time.Second, func() bool {
			obsMu.Lock()
			defer obsMu.Unlock()
			return !bridge.walRetained.Load() && len(observed) == 1 && strings.Contains(observed[0], "retry-me")
		})
		if _, err := os.Stat(bridge.receiveWALPath()); !os.IsNotExist(err) {
			t.Fatalf("WAL still present after backoff recovery: %v", err)
		}
	})

	t.Run("P1-13 Call returns ready response even when readerDoneCh is already closed", func(t *testing.T) {
		for i := 0; i < 10; i++ {
			cConn2, sConn2 := net.Pipe()
			rpc2 := newJSONRPCConn(cConn2, t.TempDir(), nil)
			go func() {
				r := bufio.NewReader(sConn2)
				line, _ := r.ReadBytes('\n')
				var req struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(line, &req)
				resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "ok"})
				_, _ = sConn2.Write(append(resp, '\n'))
				_ = sConn2.Close()
			}()
			res, err := rpc2.Call(context.Background(), "send", nil)
			_ = rpc2.Close()
			if err != nil || string(res) != `"ok"` {
				t.Fatalf("iter %d Call() = (%s, %v), want \"ok\" with nil err", i, res, err)
			}
		}
	})

	t.Run("P1-14 pre-write writeSem timeout is classified as IsSendNotDispatchedError", func(t *testing.T) {
		cConn, sConn := net.Pipe()
		defer cConn.Close()
		defer sConn.Close()
		rpc := newJSONRPCConn(cConn, t.TempDir(), nil)
		defer rpc.Close()

		pd := &processDaemon{jsonRPCConn: rpc}
		bridge := &Bridge{account: "+15551230000", connected: true, daemon: pd, configDir: t.TempDir(), logger: zerolog.Nop()}
		rpc.writeSem <- struct{}{}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, callErr := rpc.Call(ctx, "send", nil)
		<-rpc.writeSem
		if !isDaemonPreWriteError(callErr) {
			t.Fatalf("writeSem timeout err = %v, want pre-write wrapper", callErr)
		}
		_, sendErr := classifySignalSendResult("send Signal message", "parse", []byte(callErr.Error()), callErr, true)
		if !IsSendNotDispatchedError(sendErr) {
			t.Fatalf("classifySignalSendResult(pre-write timeout) = %v, want IsSendNotDispatchedError", sendErr)
		}
		_ = rpc.Close()
		if callErr2 := bridge.callDaemonCommand("send Signal reaction", "sendReaction", map[string]any{"account": "+15551230000"}); !IsSendNotDispatchedError(callErr2) {
			t.Fatalf("callDaemonCommand(closed pre-write) = %v, want IsSendNotDispatchedError", callErr2)
		}
	})

	t.Run("P1-15 zero-byte placeholder file still triggers stderr failure lookup", func(t *testing.T) {
		cfg := t.TempDir()
		attDir := filepath.Join(cfg, "attachments")
		if err := os.MkdirAll(attDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(attDir, "empty-att.png"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		rpc := &jsonRPCConn{configDir: cfg}
		missing := rpc.missingAttachmentIDs([]string{"empty-att.png"})
		if !slices.Equal(missing, []string{"empty-att.png"}) {
			t.Fatalf("missingAttachmentIDs(empty file) = %v, want [empty-att.png]", missing)
		}
	})

	t.Run("P1-16 maybeSweepTmp does not sweep attachment temps while daemon is running", func(t *testing.T) {
		cfg := t.TempDir()
		attDir := filepath.Join(cfg, "attachments")
		if err := os.MkdirAll(attDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staging := filepath.Join(attDir, "att.12345.tmp")
		if err := os.WriteFile(staging, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * signalRunTmpMaxAge)
		_ = os.Chtimes(staging, old, old)

		bridge := &Bridge{configDir: cfg, logger: zerolog.Nop()}
		bridge.maybeSweepTmp()
		bridge.wg.Wait()
		if _, err := os.Stat(staging); err != nil {
			t.Fatalf("maybeSweepTmp removed attachment staging temp during active run: %v", err)
		}
	})
}

type splitErrNoDeadlineTransport struct {
	r         *io.PipeReader
	w         *io.PipeWriter
	failWrite error
}

func (t *splitErrNoDeadlineTransport) Read(p []byte) (int, error) { return t.r.Read(p) }
func (t *splitErrNoDeadlineTransport) Write(p []byte) (int, error) {
	if t.failWrite != nil {
		return 0, t.failWrite
	}
	return t.w.Write(p)
}
func (t *splitErrNoDeadlineTransport) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }
func (t *splitErrNoDeadlineTransport) CloseWrite() error                { return t.w.Close() }
func (t *splitErrNoDeadlineTransport) CloseRead() error                 { return t.r.Close() }
func (t *splitErrNoDeadlineTransport) Close() error {
	return errors.Join(t.CloseWrite(), t.CloseRead())
}

func TestPR328Round2ReviewFixesCoverage(t *testing.T) {
	t.Run("P0-2a shutdownAndDrain preserves rawQueue frames past flush deadline after stdout EOF", func(t *testing.T) {
		origFlush, origGrace := daemonFlushTimeout, daemonStopGrace
		daemonFlushTimeout = 10 * time.Millisecond
		daemonStopGrace = 30 * time.Millisecond
		t.Cleanup(func() {
			daemonFlushTimeout = origFlush
			daemonStopGrace = origGrace
		})

		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = stdinR.Close()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			_ = stdoutW.Close()
		})

		stdio := newStdioTransport(stdoutR, stdinW)
		rpc := newJSONRPCConn(stdio, t.TempDir(), newDaemonStderrTracker())
		pd := &processDaemon{jsonRPCConn: rpc, stdio: stdio, tracker: rpc.tracker}

		const totalFrames = 6
		go func() {
			reader := bufio.NewReader(stdinR)
			for {
				line, err := reader.ReadBytes('\n')
				if err != nil {
					_ = stdoutW.Close()
					return
				}
				var req struct {
					Method string `json:"method"`
					ID     string `json:"id"`
				}
				if json.Unmarshal(line, &req) != nil {
					continue
				}
				switch req.Method {
				case "listAccounts":
					resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []map[string]any{{"number": "+15551230000"}}})
					_, _ = stdoutW.Write(append(resp, '\n'))
				case "listContacts", "listGroups":
					resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []any{}})
					_, _ = stdoutW.Write(append(resp, '\n'))
				case "subscribeReceive":
					resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": 1})
					_, _ = stdoutW.Write(append(resp, '\n'))
				case "unsubscribeReceive":
					for i := 0; i < totalFrames; i++ {
						// Missing attachment forces forwardLoop to wait daemonAttachmentStderrWait (50ms) per item:
						// 6 * 50ms = 300ms >> daemonFlushTimeout (10ms) even after stdout EOF.
						notif, _ := json.Marshal(map[string]any{
							"jsonrpc": "2.0",
							"method":  "receive",
							"params": map[string]any{
								"subscription": 1,
								"result": map[string]any{
									"account": "+15551230000",
									"envelope": map[string]any{
										"source":    "+15557654321",
										"timestamp": 1700000100000 + int64(i),
										"dataMessage": map[string]any{
											"timestamp":   1700000100000 + int64(i),
											"message":     fmt.Sprintf("slow-wal-%d", i),
											"attachments": []map[string]any{{"id": fmt.Sprintf("miss-%d.png", i), "contentType": "image/png"}},
										},
									},
								},
							},
						})
						_, _ = stdoutW.Write(append(notif, '\n'))
					}
					resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
					_, _ = stdoutW.Write(append(resp, '\n'))
					_ = stdoutW.Close()
					return
				}
			}
		}()

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		var obsMu sync.Mutex
		var obsCount int
		unreg := bridge.ObserveIngressLine(func(IngressLine) {
			obsMu.Lock()
			obsCount++
			obsMu.Unlock()
		})
		defer unreg()
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return pd, nil })

		ctx, cancel := context.WithCancel(context.Background())
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		<-run.Ready()
		cancel()
		<-run.Done()

		bridge.drainReceiveWAL("+15551230000")
		obsMu.Lock()
		gotObs := obsCount
		obsMu.Unlock()
		if gotObs != totalFrames {
			t.Fatalf("replayed %d of %d frames after stdout EOF and flush deadline", gotObs, totalFrames)
		}
	})

	t.Run("P0-2b write error closes only write side leaving stdout notifications readable", func(t *testing.T) {
		stdoutR, stdoutW := io.Pipe()
		stdinR, stdinW := io.Pipe()
		t.Cleanup(func() {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			_ = stdinR.Close()
			_ = stdinW.Close()
		})
		tr := &splitErrNoDeadlineTransport{r: stdoutR, w: stdinW, failWrite: errors.New("broken stdin")}
		rpc := newJSONRPCConn(tr, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc.Close() })

		if _, err := rpc.Call(context.Background(), "send", nil); !isDaemonPreWriteError(err) {
			t.Fatalf("failed stdin Write err = %v, want pre-write error", err)
		}
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "receive",
			"params": map[string]any{
				"subscription": 1,
				"result": map[string]any{
					"account":  "+15551230000",
					"envelope": map[string]any{"source": "+15557654321", "timestamp": 1700000101000, "dataMessage": map[string]any{"timestamp": 1700000101000, "message": "still-unread-on-stdout"}},
				},
			},
		})
		_, _ = stdoutW.Write(append(payload, '\n'))
		select {
		case notif := <-rpc.ReceiveNotifications():
			if !bytes.Contains(notif.Line, []byte("still-unread-on-stdout")) {
				t.Fatalf("unexpected notification = %s", notif.Line)
			}
		case <-time.After(time.Second):
			t.Fatal("stdout closed prematurely after stdin write error")
		}
	})

	t.Run("P1-3 WAL retry timer survives two consecutive failure and recovery cycles", func(t *testing.T) {
		origRetry := walRetryInitialDelay
		walRetryInitialDelay = 20 * time.Millisecond
		t.Cleanup(func() { walRetryInitialDelay = origRetry })

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		var failIngress atomic.Bool
		var obsMu sync.Mutex
		var observed []string
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			if failIngress.Load() {
				bridge.ReportIngressError(errors.New("transient cycle failure"))
				return
			}
			obsMu.Lock()
			observed = append(observed, string(line.Line))
			obsMu.Unlock()
		})
		defer unreg()

		ctx, cancel := context.WithCancel(context.Background())
		run, err := bridge.StartPoller(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		defer func() { cancel(); <-run.Done() }()
		<-run.Ready()

		for cycle := 1; cycle <= 2; cycle++ {
			failIngress.Store(true)
			msg := fmt.Sprintf("wal-cycle-%d", cycle)
			daemon.mustSend(t, daemonReceiveNotification{
				Line: []byte(fmt.Sprintf(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":%d,"dataMessage":{"timestamp":%d,"message":%q}}}`, 1700000102000+int64(cycle), 1700000102000+int64(cycle), msg)),
			})
			waitForCondition(t, time.Second, func() bool { return bridge.walRetained.Load() })
			failIngress.Store(false)
			waitForCondition(t, 2*time.Second, func() bool {
				obsMu.Lock()
				defer obsMu.Unlock()
				return !bridge.walRetained.Load() && len(observed) == cycle && strings.Contains(observed[cycle-1], msg)
			})
		}
	})

	t.Run("P1-4 pending RPC buffered in stdout completes before EOF during shutdown", func(t *testing.T) {
		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = stdinR.Close()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			_ = stdoutW.Close()
		})

		stdio := newStdioTransport(stdoutR, stdinW)
		rpc := newJSONRPCConn(stdio, t.TempDir(), newDaemonStderrTracker())
		pd := &processDaemon{jsonRPCConn: rpc, stdio: stdio, tracker: rpc.tracker}

		sendSaw := make(chan struct{})
		closeProceed := make(chan struct{})
		go func() {
			reader := bufio.NewReader(stdinR)
			var sendID string
			for {
				line, err := reader.ReadBytes('\n')
				if err != nil {
					if sendID != "" {
						// Reply to the in-flight send RIGHT before closing stdout on EOF.
						resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": sendID, "result": map[string]any{"timestamp": 1700000103000}})
						_, _ = stdoutW.Write(append(resp, '\n'))
					}
					_ = stdoutW.Close()
					return
				}
				var req struct {
					Method string `json:"method"`
					ID     string `json:"id"`
				}
				if json.Unmarshal(line, &req) == nil && req.Method == "send" {
					sendID = req.ID
					close(sendSaw)
					<-closeProceed
				}
			}
		}()

		sendDone := make(chan error, 1)
		var sendRes json.RawMessage
		go func() {
			var err error
			sendRes, err = pd.Call(context.Background(), "send", map[string]any{"message": "late-response"})
			sendDone <- err
		}()
		<-sendSaw
		close(closeProceed)
		if closeErr := pd.Close(context.Background()); closeErr != nil {
			t.Fatalf("Close(): %v", closeErr)
		}
		if callErr := <-sendDone; callErr != nil || !strings.Contains(string(sendRes), "1700000103000") {
			t.Fatalf("in-flight send across shutdown = (%s, %v), want completed response before EOF", sendRes, callErr)
		}
	})

	t.Run("P1-5 failed WAL append retains frames in memory and replays once writable", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		cfgDir := t.TempDir()
		bridge := &Bridge{account: "+15551230000", configDir: cfgDir, store: store, logger: zerolog.Nop()}
		// Block WAL writes by creating a directory where the WAL file belongs.
		if err := os.MkdirAll(bridge.receiveWALPath(), 0o700); err != nil {
			t.Fatal(err)
		}

		failObserver := true
		var obs []string
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			if failObserver {
				bridge.ReportIngressError(errors.New("v2 busy"))
				return
			}
			obs = append(obs, string(line.Line))
		})
		defer unreg()

		batch := []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000104001,"dataMessage":{"timestamp":1700000104001,"message":"memory-retained"}}}`),
		}}
		if err := bridge.handleDaemonReceiveBatch("+15551230000", batch); err != nil {
			t.Fatalf("handleDaemonReceiveBatch(): %v", err)
		}
		if !bridge.walRetained.Load() || len(bridge.walMemory) != 1 {
			t.Fatalf("expected in-memory WAL retention, walRetained=%v walMemory=%d", bridge.walRetained.Load(), len(bridge.walMemory))
		}

		_ = os.Remove(bridge.receiveWALPath())
		failObserver = false
		bridge.drainReceiveWAL("+15551230000")
		if bridge.walRetained.Load() || len(bridge.walMemory) != 0 || len(obs) != 1 || !strings.Contains(obs[0], "memory-retained") {
			t.Fatalf("memory WAL recovery = (retained=%v mem=%d obs=%v)", bridge.walRetained.Load(), len(bridge.walMemory), obs)
		}
	})

	t.Run("P1-6 recovery queue replay retains record when v2 ingress rejects", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		line := []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000105001,"dataMessage":{"timestamp":1700000105001,"message":"recovery-v2-reject"}}}`)
		if err := bridge.appendReceiveRecoveryRecord("+15551230000", line, "test", nil); err != nil {
			t.Fatal(err)
		}

		failV2 := true
		unreg := bridge.ObserveIngressLine(func(IngressLine) {
			if failV2 {
				bridge.ReportIngressError(errors.New("v2 stale gen"))
			}
		})
		defer unreg()

		bridge.replayReceiveRecoveryQueue("+15551230000")
		if _, statErr := os.Stat(bridge.receiveRecoveryPath()); statErr != nil {
			t.Fatalf("recovery queue dropped despite v2 rejection: %v", statErr)
		}

		failV2 = false
		bridge.replayReceiveRecoveryQueue("+15551230000")
		if _, statErr := os.Stat(bridge.receiveRecoveryPath()); !os.IsNotExist(statErr) {
			t.Fatalf("recovery queue still present after clean replay: %v", statErr)
		}
	})

	t.Run("P1-8 exclusive config lock blocks second starter without sweeping or killing", func(t *testing.T) {
		cfgDir := t.TempDir()
		lock, err := acquireSignalConfigLock(cfgDir)
		if err != nil {
			t.Fatalf("acquireSignalConfigLock(): %v", err)
		}
		defer lock.Close()

		pidPath := filepath.Join(cfgDir, daemonPIDFileName)
		if err := os.WriteFile(pidPath, []byte(`{"pid":999998,"configDir":"`+cfgDir+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		attDir := filepath.Join(cfgDir, "attachments")
		if err := os.MkdirAll(attDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staging := filepath.Join(attDir, "staging.123.tmp")
		if err := os.WriteFile(staging, []byte("part"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * signalRunTmpMaxAge)
		_ = os.Chtimes(staging, old, old)

		bridge := &Bridge{account: "+15551230000", configDir: cfgDir, logger: zerolog.Nop()}
		var starts atomic.Int32
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) {
			starts.Add(1)
			return newFakeSignalDaemon("+15551230000"), nil
		})
		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		exit := <-run.Done()
		if exit.Kind != PollerFailureTransient || !strings.Contains(exit.Err.Error(), "locked") {
			t.Fatalf("locked config start = %+v, want transient lock error", exit)
		}
		if starts.Load() != 0 {
			t.Fatalf("starter called %d times despite active config lock", starts.Load())
		}
		if _, err := os.Stat(pidPath); err != nil {
			t.Fatalf("pid file touched by locked contender: %v", err)
		}
		if _, err := os.Stat(staging); err != nil {
			t.Fatalf("attachment staging swept before acquiring exclusive lock: %v", err)
		}
	})

	t.Run("P1-8b Close cleans leaked descendant processes after wrapper exit", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX process-group check")
		}
		cmd := exec.Command("sh", "-c", "sleep 30 </dev/null >/dev/null 2>&1 & exit 0")
		configureDaemonCmdSysProcAttr(cmd)
		procTree := newDaemonProcessTree()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		procTree.attach(cmd)
		pid := cmd.Process.Pid
		waitDone := make(chan struct{})
		pd := &processDaemon{cmd: cmd, procTree: procTree, waitDone: waitDone}
		go func() {
			pd.waitErr = cmd.Wait()
			close(waitDone)
		}()
		<-waitDone
		_ = pd.Close(context.Background())
		if isProcessGroupAlive(pid) {
			t.Fatalf("descendant process group -%d survived Close()", pid)
		}
	})

	t.Run("P1-9 sweepSignalTmpRoot validates root and ignores unrecognized entries", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink/uid checks apply on Unix")
		}
		baseTmp := t.TempDir()
		t.Setenv("TMPDIR", baseTmp)
		victim := filepath.Join(baseTmp, "victim-sweep")
		victimRun := filepath.Join(victim, "run-123-old")
		if err := os.MkdirAll(victimRun, 0o700); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * signalRunTmpMaxAge)
		_ = os.Chtimes(victimRun, old, old)
		if err := os.Symlink(victim, signalTmpRoot()); err != nil {
			t.Fatal(err)
		}
		sweepSignalTmpRoot(zerolog.Nop(), signalRunTmpMaxAge)
		if _, err := os.Stat(victimRun); err != nil {
			t.Fatalf("sweepSignalTmpRoot followed symlink root: %v", err)
		}

		// Now test real private root with recognized vs unrecognized entries.
		t.Setenv("TMPDIR", t.TempDir())
		root := signalTmpRoot()
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		probeOld := filepath.Join(root, "probe-old")
		unknownDir := filepath.Join(root, "custom-keep-dir")
		unknownFile := filepath.Join(root, "custom-keep.sock")
		for _, d := range []string{probeOld, unknownDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(d, old, old)
		}
		if err := os.WriteFile(unknownFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(unknownFile, old, old)

		sweepSignalTmpRoot(zerolog.Nop(), signalRunTmpMaxAge)
		if _, err := os.Stat(probeOld); !os.IsNotExist(err) {
			t.Fatalf("stale probe dir should be swept: %v", err)
		}
		if _, err := os.Stat(unknownDir); err != nil {
			t.Fatalf("unrecognized dir inside root should not be swept: %v", err)
		}
		if _, err := os.Stat(unknownFile); err != nil {
			t.Fatalf("non-s- prefixed file should not be swept: %v", err)
		}
	})

	t.Run("P1-10a startup metadata failure aborts before WAL replay and subscribe", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop(), contactByACI: map[string]string{}}
		if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", []daemonReceiveNotification{{
			Line: []byte(`{"account":"+15551230000","envelope":{"sourceUuid":"aci-meta","timestamp":1700000106001,"dataMessage":{"timestamp":1700000106001,"message":"wait-for-contacts"}}}`),
		}}); !wrote || err != nil {
			t.Fatal(err)
		}

		daemon := newFakeSignalDaemon("+15551230000")
		var subCalls atomic.Int32
		daemon.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
			switch method {
			case "listContacts":
				return nil, errors.New("listContacts timed out"), true
			case "subscribeReceive":
				subCalls.Add(1)
			}
			return nil, nil, false
		}
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		exit := <-run.Done()
		if exit.Kind != PollerFailureTransient || !strings.Contains(exit.Err.Error(), "refresh Signal metadata") {
			t.Fatalf("metadata failure exit = %+v, want transient refresh error", exit)
		}
		if subCalls.Load() != 0 {
			t.Fatalf("subscribeReceive called %d times despite metadata error", subCalls.Load())
		}
		if _, err := os.Stat(bridge.receiveWALPath()); err != nil {
			t.Fatalf("WAL should stay un-drained when contact cache failed to load: %v", err)
		}
	})

	t.Run("P1-10b heartbeat renews subscription periodically and detects renewal failure", func(t *testing.T) {
		origRenew := daemonSubscriptionRenewEvery
		daemonSubscriptionRenewEvery = 25 * time.Millisecond
		t.Cleanup(func() { daemonSubscriptionRenewEvery = origRenew })

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		var subCount atomic.Int32
		var unsubCount atomic.Int32
		daemon.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
			switch method {
			case "unsubscribeReceive":
				unsubCount.Add(1)
			case "subscribeReceive":
				if n := subCount.Add(1); n >= 3 {
					return nil, errors.New("receive thread dead"), true
				}
			}
			return nil, nil, false
		}
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		exit := <-run.Done()
		if exit.Kind != PollerFailureTransient || !strings.Contains(exit.Err.Error(), "receive thread dead") {
			t.Fatalf("renewal failure exit = %+v, want transient renewal error", exit)
		}
		if subCount.Load() < 3 || unsubCount.Load() < 2 {
			t.Fatalf("expected periodic renewal sub=%d unsub=%d", subCount.Load(), unsubCount.Load())
		}
	})

	t.Run("P1-10c truncated attachment correlates stderr and WAL checkpoint preserves causes", func(t *testing.T) {
		cfg := t.TempDir()
		attDir := filepath.Join(cfg, "attachments")
		if err := os.MkdirAll(attDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(attDir, "trunc-att.png"), []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
		declaredSize := int64(100)
		rpc := &jsonRPCConn{configDir: cfg}
		missing := rpc.missingOrIncompleteAttachments([]signalAttachment{{ID: "trunc-att.png", Size: &declaredSize}})
		if !slices.Equal(missing, []string{"trunc-att.png"}) {
			t.Fatalf("missingOrIncompleteAttachments(truncated) = %v, want [trunc-att.png]", missing)
		}

		// Verify WAL checkpoint preserves AttachmentErrors after diagnostic line clears.
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: cfg, store: store, logger: zerolog.Nop()}
		if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", []daemonReceiveNotification{
			{Line: []byte("WARN  AttachmentHelper - Failed to download attachment (ckpt-att), ignoring")},
			{Line: []byte("java.io.IOException: truncated stream")},
			{Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000107001,"dataMessage":{"timestamp":1700000107001,"message":"has-att","attachments":[{"id":"ckpt-att.png","contentType":"image/png","size":50}]}}}`)},
		}); !wrote || err != nil {
			t.Fatal(err)
		}

		failV2 := true
		var capturedErrs map[string]string
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			if failV2 {
				bridge.ReportIngressError(errors.New("transient"))
				return
			}
			capturedErrs = maps.Clone(line.AttachmentErrors)
		})
		defer unreg()

		bridge.drainReceiveWAL("+15551230000")
		failV2 = false
		bridge.drainReceiveWAL("+15551230000")
		if got := capturedErrs["ckpt-att.png"]; got != "java.io.IOException: truncated stream" {
			t.Fatalf("checkpointed AttachmentErrors = %#v, want cause preserved", capturedErrs)
		}
	})

	t.Run("P1-10d writeRequest with ErrNoDeadline unblocks on cancel without stalling writeSem", func(t *testing.T) {
		stdoutR, stdoutW := io.Pipe()
		stdinR, stdinW := io.Pipe()
		t.Cleanup(func() {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			_ = stdinR.Close()
			_ = stdinW.Close()
		})
		// Unread stdinR causes Write on stdinW to block while SetWriteDeadline returns ErrNoDeadline.
		tr := &splitErrNoDeadlineTransport{r: stdoutR, w: stdinW}
		rpc := newJSONRPCConn(tr, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := rpc.Call(ctx, "send", nil)
		elapsed := time.Since(start)
		if !isDaemonPreWriteError(err) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked ErrNoDeadline write = %v, want pre-write DeadlineExceeded", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("blocked ErrNoDeadline write took %v", elapsed)
		}
	})

	t.Run("P1-10e offline local attachment read succeeds while zero-byte stays unavailable", func(t *testing.T) {
		cfg := t.TempDir()
		attDir := filepath.Join(cfg, "attachments")
		if err := os.MkdirAll(attDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(attDir, "offline-ok.png"), []byte("offline-png-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(attDir, "offline-empty.png"), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		bridge := &Bridge{account: "+15551230000", configDir: cfg, logger: zerolog.Nop()}
		data, mimeType, err := bridge.DownloadMedia(&db.Message{
			ConversationID: "signal:+15557654321",
			MediaID:        "signalatt:offline-ok.png",
			MimeType:       "image/png",
		})
		if err != nil || string(data) != "offline-png-bytes" || mimeType != "image/png" {
			t.Fatalf("offline DownloadMedia = (%q, %q, %v)", data, mimeType, err)
		}
		if _, _, err := bridge.DownloadMediaRef("+15551230000", "remote", "offline-empty.png", "", "+15557654321", false); err == nil {
			t.Fatal("zero-byte offline attachment unexpectedly succeeded")
		}
	})

	t.Run("P2-1 concurrent getAttachment RPCs are bounded", func(t *testing.T) {
		bridge := &Bridge{account: "+15551230000", connected: true, configDir: t.TempDir(), logger: zerolog.Nop()}
		var active atomic.Int32
		var maxSeen atomic.Int32
		installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
			cur := active.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
			return json.RawMessage(`{"data":"aGVsbG8="}`), nil
		})

		var wg sync.WaitGroup
		const callers = 12
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := bridge.DownloadMediaRef("+15551230000", "remote", "att.bin", "", "+15557654321", false)
				if err != nil {
					t.Errorf("DownloadMediaRef(): %v", err)
				}
			}()
		}
		wg.Wait()
		if maxSeen.Load() > maxConcurrentSignalAttachmentDownloads {
			t.Fatalf("max concurrent getAttachment calls = %d, want <= %d", maxSeen.Load(), maxConcurrentSignalAttachmentDownloads)
		}
	})
}

type mockNoDeadlineWriteTransport struct {
	r       *io.PipeReader
	writeFn func([]byte) (int, error)
	closeFn func() error
}

func (t *mockNoDeadlineWriteTransport) Read(p []byte) (int, error)       { return t.r.Read(p) }
func (t *mockNoDeadlineWriteTransport) Write(p []byte) (int, error)      { return t.writeFn(p) }
func (t *mockNoDeadlineWriteTransport) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }
func (t *mockNoDeadlineWriteTransport) CloseWrite() error                { return t.closeFn() }
func (t *mockNoDeadlineWriteTransport) CloseRead() error                 { return t.r.Close() }
func (t *mockNoDeadlineWriteTransport) Close() error {
	return errors.Join(t.CloseWrite(), t.CloseRead())
}

func TestPR328Round3ReviewFixesCoverage(t *testing.T) {
	t.Run("P1-1 renewal unsubscribeReceive timeout keeps subscription and retries later", func(t *testing.T) {
		origRenew := daemonSubscriptionRenewEvery
		daemonSubscriptionRenewEvery = 25 * time.Millisecond
		t.Cleanup(func() { daemonSubscriptionRenewEvery = origRenew })

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")

		var unsubCount atomic.Int32
		var subCount atomic.Int32
		renewedCh := make(chan struct{})
		var renewedOnce sync.Once
		daemon.onCall = func(method string, params map[string]any) (json.RawMessage, error, bool) {
			switch method {
			case "unsubscribeReceive":
				if unsubCount.Add(1) == 1 {
					// Upstream signal-cli removes subID from active subscriptions immediately
					// when receiving unsubscribeReceive, before waiting for the handler.
					id := parseFakeSubscriptionID(params["subscription"])
					daemon.mu.Lock()
					delete(daemon.activeSubs, id)
					daemon.mu.Unlock()
					if !daemon.send(daemonReceiveNotification{
						Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000200001,"dataMessage":{"timestamp":1700000200001,"message":"mid-renewal-msg"}}}`),
					}) {
						t.Errorf("fake signal daemon dropped a notification: it was closed or its buffer was full")
					}
					return nil, context.DeadlineExceeded, true
				}
			case "subscribeReceive":
				if n := subCount.Add(1); n >= 2 {
					renewedOnce.Do(func() { close(renewedCh) })
				}
			}
			return nil, nil, false
		}
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		gotMsgCh := make(chan string, 1)
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			if strings.Contains(string(line.Line), "mid-renewal-msg") {
				select {
				case gotMsgCh <- string(line.Line):
				default:
				}
			}
		})
		defer unreg()

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}

		select {
		case <-gotMsgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for mid-renewal message")
		}
		select {
		case <-renewedCh:
		case exit := <-run.Done():
			daemon.mu.Lock()
			calls := slices.Clone(daemon.calls)
			daemon.mu.Unlock()
			t.Fatalf("poller exited before deferred renewal retry: exit=%+v calls=%v unsub=%d sub=%d", exit, calls, unsubCount.Load(), subCount.Load())
		case <-time.After(3 * time.Second):
			daemon.mu.Lock()
			calls := slices.Clone(daemon.calls)
			daemon.mu.Unlock()
			t.Fatalf("timed out waiting for deferred renewal retry to succeed: calls=%v unsub=%d sub=%d", calls, unsubCount.Load(), subCount.Load())
		}

		if got := unsubCount.Load(); got != 1 {
			t.Fatalf("unsubscribeReceive count before Stop = %d, want 1 (must not re-unsubscribe removed ID)", got)
		}
		daemon.mu.Lock()
		closedMidRun := daemon.closed
		daemon.mu.Unlock()
		if closedMidRun {
			t.Fatal("daemon was torn down on unsubscribeReceive renewal timeout")
		}
		if err := run.Stop(context.Background()); err != nil {
			t.Fatalf("run.Stop(): %v", err)
		}
	})

	t.Run("P1-2 renewal FlushNotifications timeout still re-subscribes without killing daemon", func(t *testing.T) {
		origRenew := daemonSubscriptionRenewEvery
		daemonSubscriptionRenewEvery = 25 * time.Millisecond
		t.Cleanup(func() { daemonSubscriptionRenewEvery = origRenew })

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		daemon.flushFn = func(context.Context) error { return context.DeadlineExceeded }

		var subCount atomic.Int32
		renewedCh := make(chan struct{})
		var renewedOnce sync.Once
		daemon.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
			if method == "subscribeReceive" {
				if n := subCount.Add(1); n >= 2 {
					renewedOnce.Do(func() { close(renewedCh) })
				}
			}
			return nil, nil, false
		}
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-renewedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for subscribeReceive after FlushNotifications timeout")
		}
		daemon.mu.Lock()
		closedMidRun := daemon.closed
		daemon.mu.Unlock()
		if closedMidRun {
			t.Fatal("daemon was torn down on FlushNotifications renewal timeout")
		}
		if err := run.Stop(context.Background()); err != nil {
			t.Fatalf("run.Stop(): %v", err)
		}
	})

	t.Run("P2-1 and P3-1 writeRequest ErrNoDeadline preserves partial bytes and avoids writeSem stall", func(t *testing.T) {
		origAbortWait := daemonPipeAbortWait
		daemonPipeAbortWait = 20 * time.Millisecond
		t.Cleanup(func() { daemonPipeAbortWait = origAbortWait })

		// Case A: partial write before CloseWrite unblocks must not return pre-write error.
		r1, w1 := io.Pipe()
		t.Cleanup(func() { _ = r1.Close(); _ = w1.Close() })
		closedCh1 := make(chan struct{})
		var closeOnce1 sync.Once
		trPartial := &mockNoDeadlineWriteTransport{
			r: r1,
			writeFn: func(p []byte) (int, error) {
				<-closedCh1
				return 4, io.ErrClosedPipe
			},
			closeFn: func() error {
				closeOnce1.Do(func() { close(closedCh1) })
				return nil
			},
		}
		rpc1 := newJSONRPCConn(trPartial, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc1.Close() })

		ctx1, cancel1 := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel1()
		_, err1 := rpc1.Call(ctx1, "send", nil)
		if err1 == nil || isDaemonPreWriteError(err1) {
			t.Fatalf("partial write err = %v, must not be classified as pre-write", err1)
		}

		// Case A2: full write completing just before cancel/abort must not return pre-write error.
		rFull, wFull := io.Pipe()
		t.Cleanup(func() { _ = rFull.Close(); _ = wFull.Close() })
		closedFull := make(chan struct{})
		var closeOnceFull sync.Once
		trFull := &mockNoDeadlineWriteTransport{
			r: rFull,
			writeFn: func(p []byte) (int, error) {
				<-closedFull
				return len(p), nil
			},
			closeFn: func() error {
				closeOnceFull.Do(func() { close(closedFull) })
				return nil
			},
		}
		rpcFull := newJSONRPCConn(trFull, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpcFull.Close() })
		ctxFull, cancelFull := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancelFull()
		_, errFull := rpcFull.Call(ctxFull, "send", nil)
		if errFull == nil || isDaemonPreWriteError(errFull) {
			t.Fatalf("full write racing cancel err = %v, must not be classified as pre-write", errFull)
		}

		// Case B: blocked CloseWrite on full synchronous pipe must not stall writeRequest or writeSem.
		r2, w2 := io.Pipe()
		unblock := make(chan struct{})
		trStalled := &mockNoDeadlineWriteTransport{
			r: r2,
			writeFn: func(p []byte) (int, error) {
				<-unblock
				return 0, io.ErrClosedPipe
			},
			closeFn: func() error {
				<-unblock
				return nil
			},
		}
		rpc2 := newJSONRPCConn(trStalled, t.TempDir(), nil)
		t.Cleanup(func() {
			_ = r2.Close()
			_ = w2.Close()
			_ = rpc2.Close()
		})
		t.Cleanup(func() { close(unblock) })

		ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel2()
		start := time.Now()
		_, err2 := rpc2.Call(ctx2, "send", nil)
		if err2 == nil || isDaemonPreWriteError(err2) {
			t.Fatalf("stalled pipe write err = %v, want non-pre-write error", err2)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("stalled CloseWrite took %v, want bounded exit", elapsed)
		}
		select {
		case rpc2.writeSem <- struct{}{}:
			<-rpc2.writeSem
		default:
			t.Fatal("writeSem remained locked while CloseWrite was blocked")
		}
	})

	t.Run("P2-2 refreshStartupMetadata allows reconnect with warm caches when metadata RPC fails", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{
			account:      "+15551230000",
			configDir:    t.TempDir(),
			store:        store,
			logger:       zerolog.Nop(),
			groupNames:   map[string]string{},
			contactByACI: map[string]string{},
		}

		d1 := newFakeSignalDaemon("+15551230000")
		d1.contacts = []map[string]any{{"uuid": "aci-warm", "number": "+15557654321"}}
		d1.groups = []map[string]any{{"id": "grp-warm", "name": "Warm Group"}}

		d2 := newFakeSignalDaemon("+15551230000")
		var d2SubCalls atomic.Int32
		subReady := make(chan struct{})
		var subOnce sync.Once
		d2.onCall = func(method string, _ map[string]any) (json.RawMessage, error, bool) {
			switch method {
			case "listContacts", "listGroups":
				return nil, errors.New("temporary metadata RPC failure"), true
			case "subscribeReceive":
				d2SubCalls.Add(1)
				subOnce.Do(func() { close(subReady) })
			}
			return nil, nil, false
		}

		var gen atomic.Int32
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) {
			if gen.Add(1) == 1 {
				return d1, nil
			}
			return d2, nil
		})

		// First generation warms contactsLoaded/groupsLoaded and stops cleanly.
		run1, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			bridge.mu.RLock()
			warm := bridge.contactsLoaded && bridge.groupsLoaded
			bridge.mu.RUnlock()
			if warm {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := run1.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}

		// Second generation fails listContacts/listGroups yet proceeds to subscribeReceive with warm caches.
		resolvedCh := make(chan string, 1)
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			select {
			case resolvedCh <- line.ResolvedSource:
			default:
			}
		})
		defer unreg()

		run2, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-subReady:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for subscribeReceive on warm-cache reconnect")
		}
		d2.mustSend(t, daemonReceiveNotification{
			Line: []byte(`{"account":"+15551230000","envelope":{"sourceUuid":"aci-warm","timestamp":1700000201001,"dataMessage":{"timestamp":1700000201001,"message":"warm-cache-msg"}}}`),
		})
		select {
		case got := <-resolvedCh:
			if got != "+15557654321" {
				t.Fatalf("warm-cache ResolvedSource = %q, want +15557654321", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ingress line after warm-cache reconnect")
		}
		if err := run2.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("P2-3 failed WAL rewrite does not duplicate disk WAL records in walMemory", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		diskLine := `{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000202001,"dataMessage":{"timestamp":1700000202001,"message":"disk-record"}}}`
		memLine := `{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000202002,"dataMessage":{"timestamp":1700000202002,"message":"mem-record"}}}`
		if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", []daemonReceiveNotification{
			{Line: []byte(diskLine)},
		}); !wrote || err != nil {
			t.Fatal(err)
		}
		bridge.walMu.Lock()
		bridge.retainMemoryWALNotificationsLocked("+15551230000", []daemonReceiveNotification{{Line: []byte(memLine)}})
		bridge.walMu.Unlock()

		// Placing a directory at walPath+".tmp" makes rewriteReceiveWALRecordsLocked fail.
		tmpBlocker := bridge.receiveWALPath() + ".tmp"
		if err := os.MkdirAll(tmpBlocker, 0o700); err != nil {
			t.Fatal(err)
		}

		reject := true
		var seen []string
		unreg := bridge.ObserveIngressLine(func(line IngressLine) {
			if reject {
				bridge.ReportIngressError(errors.New("busy"))
				return
			}
			seen = append(seen, string(line.Line))
		})
		defer unreg()

		for attempt := 0; attempt < 3; attempt++ {
			bridge.drainReceiveWAL("+15551230000")
			bridge.walMu.Lock()
			memLen := len(bridge.walMemory)
			bridge.walMu.Unlock()
			if memLen != 1 {
				t.Fatalf("attempt %d: len(walMemory) = %d, want 1 (must not duplicate disk WAL entry)", attempt, memLen)
			}
		}

		_ = os.Remove(tmpBlocker)
		reject = false
		bridge.drainReceiveWAL("+15551230000")
		if len(seen) != 2 || !strings.Contains(seen[0], "disk-record") || !strings.Contains(seen[1], "mem-record") {
			t.Fatalf("final replayed lines = %v, want exact 1 disk + 1 mem", seen)
		}
	})

	t.Run("P2-4 Bridge.Close flushes walMemory to disk and logs loss if unflushable", func(t *testing.T) {
		cfgOK := t.TempDir()
		bOK := &Bridge{account: "+15551230000", configDir: cfgOK, logger: zerolog.Nop()}
		recLine := `{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000203001,"dataMessage":{"timestamp":1700000203001,"message":"flush-on-close"}}}`
		bOK.walMu.Lock()
		bOK.retainMemoryWALNotificationsLocked("+15551230000", []daemonReceiveNotification{{Line: []byte(recLine)}})
		bOK.walMu.Unlock()

		if err := bOK.Close(); err != nil {
			t.Fatalf("Close(writable) = %v, want nil", err)
		}
		bOK.walMu.Lock()
		memAfter := len(bOK.walMemory)
		bOK.walMu.Unlock()
		if memAfter != 0 {
			t.Fatalf("walMemory after Close = %d, want 0", memAfter)
		}

		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		bReload := &Bridge{account: "+15551230000", configDir: cfgOK, store: store, logger: zerolog.Nop()}
		var replayed []string
		unreg := bReload.ObserveIngressLine(func(line IngressLine) { replayed = append(replayed, string(line.Line)) })
		defer unreg()
		bReload.drainReceiveWAL("+15551230000")
		if len(replayed) != 1 || !strings.Contains(replayed[0], "flush-on-close") {
			t.Fatalf("replayed after Close = %v, want [flush-on-close]", replayed)
		}

		cfgFail := t.TempDir()
		var logBuf bytes.Buffer
		bFail := &Bridge{account: "+15551230000", configDir: cfgFail, logger: zerolog.New(&logBuf)}
		if err := os.MkdirAll(bFail.receiveWALPath(), 0o700); err != nil {
			t.Fatal(err)
		}
		bFail.walMu.Lock()
		bFail.retainMemoryWALNotificationsLocked("+15551230000", []daemonReceiveNotification{{Line: []byte(recLine)}})
		bFail.walMu.Unlock()
		if err := bFail.Close(); err == nil {
			t.Fatal("Close(unwritable WAL) = nil, want flush error")
		}
		if !strings.Contains(logBuf.String(), "Failed to flush in-memory Signal WAL records") {
			t.Fatalf("Close log = %q, expected loss warning/error", logBuf.String())
		}
	})

	t.Run("P3-3 undeclared-Size non-empty partial file triggers stderr wait", func(t *testing.T) {
		cfg := t.TempDir()
		attDir := filepath.Join(cfg, "attachments")
		if err := os.MkdirAll(attDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(attDir, "partial-nosize.bin"), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		rpc := &jsonRPCConn{configDir: cfg}
		missing := rpc.missingOrIncompleteAttachments([]signalAttachment{{ID: "partial-nosize.bin"}})
		if !slices.Equal(missing, []string{"partial-nosize.bin"}) {
			t.Fatalf("missingOrIncompleteAttachments(nil size) = %v, want [partial-nosize.bin]", missing)
		}
		exactSize := int64(len("partial"))
		complete := rpc.missingOrIncompleteAttachments([]signalAttachment{{ID: "partial-nosize.bin", Size: &exactSize}})
		if len(complete) != 0 {
			t.Fatalf("missingOrIncompleteAttachments(exact size) = %v, want empty", complete)
		}
	})

	t.Run("P3-4 classifySignalSendResult rejects result-only all-NETWORK_FAILURE response", func(t *testing.T) {
		out := []byte(`{"timestamp":1700000204001,"results":[{"recipientAddress":{"number":"+15557654321"},"type":"NETWORK_FAILURE"}]}`)
		ts, err := classifySignalSendResult("send Signal message", "parse Signal send", out, nil, false)
		if err == nil || ts != 0 {
			t.Fatalf("classifySignalSendResult = (%d, %v), want error", ts, err)
		}
		if IsSendNotDispatchedError(err) {
			t.Fatalf("NETWORK_FAILURE must stay ambiguous, got IsSendNotDispatchedError=true: %v", err)
		}
	})

	t.Run("P3-5 daemonStderrTracker excludes JSON lines from StderrText", func(t *testing.T) {
		tracker := newDaemonStderrTracker()
		tracker.ingestLine("WARN  AttachmentHelper - Failed to download attachment (att-json), ignoring")
		tracker.ingestLine("java.io.IOException: failed")
		tracker.ingestLine(`{"envelope":{"source":"+15551112222","dataMessage":{"message":"secret"}}}`)
		tracker.ingestLine("ERROR visible failure")

		text := tracker.stderrText()
		if strings.Contains(text, "secret") || strings.Contains(text, `"envelope"`) {
			t.Fatalf("stderrText leaked JSON line: %q", text)
		}
		if !strings.Contains(text, "ERROR visible failure") {
			t.Fatalf("stderrText missing real error line: %q", text)
		}
		_, env, parseErr := ParseReceiveEnvelope("+15551230000", []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000205001,"dataMessage":{"attachments":[{"id":"att-json.bin"}]}}}`))
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		errs := tracker.takeRecordedForEnvelope(&env)
		if got := errs["att-json.bin"]; got == "" {
			t.Fatalf("expected JSON line to still finalize attachment failure, got %#v", errs)
		}
	})

	t.Run("P3-6 killDaemonProcessGroupPID skips bare PID when process group absent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX process-group semantics only")
		}
		cmd := exec.Command("sleep", "5")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		})
		// Child shares test process group so -cmd.Process.Pid does not exist (ESRCH);
		// killDaemonProcessGroupPID must not fall back to bare pid.
		killDaemonProcessGroupPID(cmd.Process.Pid, true)
		time.Sleep(30 * time.Millisecond)
		if !platformIsProcessAlive(cmd.Process.Pid) {
			t.Fatal("killDaemonProcessGroupPID fell back to bare PID")
		}
	})
}

func TestPR328Round4ReviewFixesCoverage(t *testing.T) {
	t.Run("P1 and P2 renewal subscribeReceive timeout with late registration restarts daemon instead of duplicating subscriptions", func(t *testing.T) {
		origRenew := daemonSubscriptionRenewEvery
		daemonSubscriptionRenewEvery = 25 * time.Millisecond
		t.Cleanup(func() { daemonSubscriptionRenewEvery = origRenew })

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")

		var unsubCalls atomic.Int32
		var subCalls atomic.Int32
		var lateSubID atomic.Int32
		daemon.onCall = func(method string, params map[string]any) (json.RawMessage, error, bool) {
			switch method {
			case "unsubscribeReceive":
				if unsubCalls.Add(1) == 1 {
					id := parseFakeSubscriptionID(params["subscription"])
					daemon.mu.Lock()
					delete(daemon.activeSubs, id)
					daemon.mu.Unlock()
					return nil, context.DeadlineExceeded, true
				}
			case "subscribeReceive":
				if n := subCalls.Add(1); n == 2 {
					// Model signal-cli registering the subscription late after our 10s RPC timeout.
					daemon.mu.Lock()
					lateID := daemon.registerSubscriptionLocked()
					daemon.mu.Unlock()
					lateSubID.Store(int32(lateID))
					return nil, context.DeadlineExceeded, true
				}
			}
			return nil, nil, false
		}
		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return daemon, nil })

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case exit := <-run.Done():
			if exit.Kind != PollerFailureTransient {
				t.Fatalf("subscribeReceive timeout exit = %+v, want PollerFailureTransient to restart cleanly", exit)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for daemon exit after subscribeReceive timeout")
		}

		if got := unsubCalls.Load(); got != 1 {
			t.Fatalf("unsubscribeReceive count = %d, want 1", got)
		}
		if got := subCalls.Load(); got != 2 {
			t.Fatalf("subscribeReceive count = %d, want 2 (must restart rather than register a duplicate third subscription)", got)
		}
		daemon.mu.Lock()
		closedOnExit := daemon.closed
		subCount := len(daemon.activeSubs)
		daemon.mu.Unlock()
		if !closedOnExit {
			t.Fatal("expected daemon to be closed after subscribeReceive timeout")
		}
		if lateSubID.Load() == 0 || subCount != 1 {
			t.Fatalf("expected only late-registered subscription to remain prior to restart: lateID=%d activeSubs=%d", lateSubID.Load(), subCount)
		}
	})

	t.Run("P1 unknown subscription id error on unsubscribeReceive recovers by re-subscribing", func(t *testing.T) {
		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), logger: zerolog.Nop()}
		daemon := newFakeSignalDaemon("+15551230000")
		// Sub ID 99 is missing from daemon.activeSubs, so fakeSignalDaemon returns Unknown subscription id.
		nextID, nextActive, renewed, closed, err := bridge.renewDaemonSubscription(
			context.Background(),
			daemon,
			99,
			true,
			"+15551230000",
			daemon.ReceiveNotifications(),
			func(bool) {},
		)
		if err != nil || closed || !renewed || !nextActive || nextID != 1 {
			t.Fatalf("renewDaemonSubscription(unknown sub) = (id=%d active=%v renewed=%v closed=%v err=%v), want (1, true, true, false, nil)", nextID, nextActive, renewed, closed, err)
		}
	})

	t.Run("P3-1 UnpairContext clears walMemory so Close does not recreate config dir", func(t *testing.T) {
		cfgDir := t.TempDir()
		bridge := &Bridge{
			account:      "+15551230000",
			configDir:    cfgDir,
			logger:       zerolog.Nop(),
			groupNames:   map[string]string{},
			contactByACI: map[string]string{},
		}
		recLine := `{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000300001,"dataMessage":{"timestamp":1700000300001,"message":"pre-unpair"}}}`
		bridge.walMu.Lock()
		bridge.retainMemoryWALNotificationsLocked("+15551230000", []daemonReceiveNotification{{Line: []byte(recLine)}})
		bridge.walRetained.Store(true)
		bridge.walMu.Unlock()

		if err := bridge.UnpairContext(context.Background()); err != nil {
			t.Fatalf("UnpairContext(): %v", err)
		}
		bridge.walMu.Lock()
		memLen := len(bridge.walMemory)
		bridge.walMu.Unlock()
		if memLen != 0 || bridge.walRetained.Load() {
			t.Fatalf("after UnpairContext walMemory=%d walRetained=%v, want 0 / false", memLen, bridge.walRetained.Load())
		}
		if err := bridge.Close(); err != nil {
			t.Fatalf("Close() after UnpairContext: %v", err)
		}
		if _, err := os.Stat(cfgDir); !os.IsNotExist(err) {
			t.Fatalf("Close recreated unpaired configDir %s (stat err=%v)", cfgDir, err)
		}
	})

	t.Run("P3-2 failed partial WAL write truncates file back to prior size", func(t *testing.T) {
		store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		bridge := &Bridge{account: "+15551230000", configDir: t.TempDir(), store: store, logger: zerolog.Nop()}
		line1 := `{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000301001,"dataMessage":{"timestamp":1700000301001,"message":"first-ok"}}}`
		line2 := `{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000301002,"dataMessage":{"timestamp":1700000301002,"message":"short-write-fail"}}}`
		line3 := `{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000301003,"dataMessage":{"timestamp":1700000301003,"message":"close-flush-ok"}}}`

		if wrote, err := appendReceiveWALNotifications(bridge.receiveWALPath(), "+15551230000", []daemonReceiveNotification{{Line: []byte(line1)}}); !wrote || err != nil {
			t.Fatal(err)
		}
		origBytes, err := os.ReadFile(bridge.receiveWALPath())
		if err != nil {
			t.Fatal(err)
		}

		origWrite := walFileWrite
		walFileWrite = func(file *os.File, payload []byte) (int, error) {
			n, _ := file.Write(payload[:min(9, len(payload))])
			return n, errors.New("simulated ENOSPC")
		}
		err = bridge.handleDaemonReceiveBatch("+15551230000", []daemonReceiveNotification{{Line: []byte(line2)}})
		walFileWrite = origWrite
		if err != nil {
			t.Fatal(err)
		}

		afterFailBytes, err := os.ReadFile(bridge.receiveWALPath())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterFailBytes, origBytes) {
			t.Fatalf("partial WAL write left torn bytes:\ngot:  %q\nwant: %q", afterFailBytes, origBytes)
		}

		// Now simulate Close flushing another memory record onto the repaired WAL.
		bridge.walMu.Lock()
		bridge.retainMemoryWALNotificationsLocked("+15551230000", []daemonReceiveNotification{{Line: []byte(line3)}})
		bridge.walMu.Unlock()
		if err := bridge.Close(); err != nil {
			t.Fatalf("Close() after disk space returns: %v", err)
		}

		replayBridge := &Bridge{account: "+15551230000", configDir: bridge.configDir, store: store, logger: zerolog.Nop()}
		var replayed []string
		unreg := replayBridge.ObserveIngressLine(func(line IngressLine) {
			replayed = append(replayed, string(line.Line))
		})
		defer unreg()
		replayBridge.drainReceiveWAL("+15551230000")
		if len(replayed) != 2 || !strings.Contains(replayed[0], "first-ok") || !strings.Contains(replayed[1], "close-flush-ok") {
			t.Fatalf("replayed WAL = %v, want [first-ok close-flush-ok]", replayed)
		}
	})

	t.Run("P3-3 closeTransportAndWaitReader bounds blocked CloseWrite wait", func(t *testing.T) {
		origDrainGrace, origStdinGrace, origStopGrace, origFlush := daemonPipeDrainGrace, daemonStdinCloseGrace, daemonStopGrace, daemonFlushTimeout
		daemonPipeDrainGrace = 20 * time.Millisecond
		daemonStdinCloseGrace = 10 * time.Millisecond
		daemonStopGrace = 30 * time.Millisecond
		daemonFlushTimeout = 25 * time.Millisecond
		t.Cleanup(func() {
			daemonPipeDrainGrace = origDrainGrace
			daemonStdinCloseGrace = origStdinGrace
			daemonStopGrace = origStopGrace
			daemonFlushTimeout = origFlush
		})

		r, w := io.Pipe()
		unblock := make(chan struct{})
		waitDone := make(chan struct{})
		close(waitDone) // child process already exited while descendant kept CloseWrite blocked

		tr := &mockNoDeadlineWriteTransport{
			r:       r,
			writeFn: func([]byte) (int, error) { <-unblock; return 0, io.ErrClosedPipe },
			closeFn: func() error { <-unblock; return nil },
		}
		rpc := newJSONRPCConn(tr, t.TempDir(), nil)
		pd := &processDaemon{jsonRPCConn: rpc, waitDone: waitDone}
		t.Cleanup(func() {
			_ = r.Close()
			_ = w.Close()
			_ = rpc.Close()
		})
		t.Cleanup(func() { close(unblock) })

		start := time.Now()
		_ = pd.closeTransportAndWaitReader(context.Background())
		if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
			t.Fatalf("closeTransportAndWaitReader blocked %v on stalled CloseWrite, want bounded", elapsed)
		}
	})
}

func TestPR328Round5ReviewFixesCoverage(t *testing.T) {
	t.Run("P2 stale subscription exceptions are ignored while subscription zero still counts", func(t *testing.T) {
		cfgDir := t.TempDir()
		bridge := &Bridge{
			account:      "+15551230000",
			configDir:    cfgDir,
			logger:       zerolog.Nop(),
			groupNames:   map[string]string{},
			contactByACI: map[string]string{},
		}

		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			_ = stdinR.Close()
			_ = stdinW.Close()
		})

		stdio := newStdioTransport(stdoutR, stdinW)
		rpc := newJSONRPCConn(stdio, cfgDir, newDaemonStderrTracker())
		pd := &processDaemon{jsonRPCConn: rpc, stdio: stdio, tracker: rpc.tracker}
		t.Cleanup(func() { _ = pd.Close(context.Background()) })

		var outMu sync.Mutex
		outClosed := false
		writeStdout := func(payload []byte) {
			outMu.Lock()
			defer outMu.Unlock()
			if outClosed {
				return
			}
			_, _ = stdoutW.Write(payload)
		}
		emitAuthFail := func(subID int) {
			notif, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "receive",
				"params": map[string]any{
					"subscription": subID,
					"exception":    map[string]any{"message": "Authorization failed"},
				},
			})
			writeStdout(append(notif, '\n'))
		}

		sendSecond := make(chan struct{})
		var closeSecondOnce sync.Once
		closeSendSecond := func() { closeSecondOnce.Do(func() { close(sendSecond) }) }
		t.Cleanup(closeSendSecond)
		batch1Written := make(chan struct{})
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			reader := bufio.NewReader(stdinR)
			for {
				line, readErr := reader.ReadBytes('\n')
				if readErr != nil {
					outMu.Lock()
					outClosed = true
					_ = stdoutW.Close()
					outMu.Unlock()
					return
				}
				var req struct {
					Method string `json:"method"`
					ID     string `json:"id"`
				}
				if json.Unmarshal(line, &req) != nil {
					continue
				}
				switch req.Method {
				case "listAccounts":
					resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": []map[string]any{{"number": "+15551230000"}}})
					writeStdout(append(resp, '\n'))
				case "listContacts", "listGroups", "unsubscribeReceive":
					resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
					writeStdout(append(resp, '\n'))
				case "subscribeReceive":
					// Match signal-cli 0.14.10's 0-based first subscription ID.
					resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": 0})
					writeStdout(append(resp, '\n'))
					// Stale ghost subscription 99 plus one real subscription 0 event must NOT park reauth.
					emitAuthFail(99)
					emitAuthFail(0)
					close(batch1Written)
					go func() {
						select {
						case <-sendSecond:
							emitAuthFail(0)
						case <-readerDone:
						}
					}()
				}
			}
		}()

		installDaemonTestStubs(t, bridge, func(context.Context, string, zerolog.Logger) (SignalDaemon, error) { return pd, nil })

		run, err := bridge.StartPoller(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-batch1Written:
		case exit := <-run.Done():
			t.Fatalf("poller exited before batch1 finished: %+v", exit)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for batch1Written")
		}
		select {
		case exit := <-run.Done():
			t.Fatalf("poller parked early on stale+single auth failure: %+v", exit)
		case <-time.After(60 * time.Millisecond):
		}
		closeSendSecond()
		select {
		case exit := <-run.Done():
			if exit.Kind != PollerFailureReauth {
				t.Fatalf("exit = %+v, want PollerFailureReauth after 2 real subscription=0 exceptions", exit)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for PollerFailureReauth")
		}
	})

	t.Run("P3-1 Stat failure returns before writing and Truncate failure logs warning", func(t *testing.T) {
		walPath := filepath.Join(t.TempDir(), "signal-receive-wal.ndjson")
		if err := os.WriteFile(walPath, []byte(`{"raw":"seed"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		seedBytes, err := os.ReadFile(walPath)
		if err != nil {
			t.Fatal(err)
		}
		rec := []signalReceiveRecoveryRecord{{TimestampMS: 1, Account: "+15551230000", Reason: "wal", Raw: `{"raw":"new"}`}}

		// Case A: Stat error must return before walFileWrite runs.
		origStat := walFileStat
		origWrite := walFileWrite
		origTrunc := walFileTruncate
		t.Cleanup(func() {
			walFileStat = origStat
			walFileWrite = origWrite
			walFileTruncate = origTrunc
		})

		wroteOnStatErr := false
		walFileStat = func(*os.File) (os.FileInfo, error) { return nil, errors.New("stat boom") }
		walFileWrite = func(file *os.File, payload []byte) (int, error) {
			wroteOnStatErr = true
			return file.Write(payload)
		}
		err = appendReceiveWALRecordsLocked(walPath, rec, zerolog.Nop())
		if err == nil || !strings.Contains(err.Error(), "stat boom") {
			t.Fatalf("Stat failure err = %v, want stat boom", err)
		}
		if wroteOnStatErr {
			t.Fatal("walFileWrite ran despite Stat failure")
		}
		gotAfterStat, err := os.ReadFile(walPath)
		if err != nil || !bytes.Equal(gotAfterStat, seedBytes) {
			t.Fatalf("WAL mutated after Stat failure: %q", gotAfterStat)
		}

		// Case B: Truncate error after short write must log a warning.
		walFileStat = origStat
		walFileWrite = func(file *os.File, payload []byte) (int, error) {
			n, _ := file.Write(payload[:min(5, len(payload))])
			return n, errors.New("disk full")
		}
		walFileTruncate = func(*os.File, int64) error { return errors.New("truncate boom") }
		var logBuf bytes.Buffer
		err = appendReceiveWALRecordsLocked(walPath, rec, zerolog.New(&logBuf))
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("write failure err = %v, want disk full", err)
		}
		if !strings.Contains(logBuf.String(), "Failed to truncate partial Signal receive WAL") || !strings.Contains(logBuf.String(), "truncate boom") {
			t.Fatalf("Truncate failure not logged: %q", logBuf.String())
		}
	})

	t.Run("P3-2 jsonRPCConn Close logs warning when conn Close times out", func(t *testing.T) {
		origDrain := daemonPipeDrainGrace
		daemonPipeDrainGrace = 15 * time.Millisecond
		t.Cleanup(func() { daemonPipeDrainGrace = origDrain })

		r, w := io.Pipe()
		unblock := make(chan struct{})
		tr := &mockNoDeadlineWriteTransport{
			r:       r,
			writeFn: func([]byte) (int, error) { return 0, io.ErrClosedPipe },
			closeFn: func() error { <-unblock; return nil },
		}
		var logBuf bytes.Buffer
		rpc := newJSONRPCConnWithLogger(tr, t.TempDir(), nil, zerolog.New(&logBuf))
		t.Cleanup(func() {
			_ = r.Close()
			_ = w.Close()
		})
		t.Cleanup(func() { close(unblock) })

		_ = rpc.Close()
		if !strings.Contains(logBuf.String(), "Timed out waiting for Signal JSON-RPC transport Close") {
			t.Fatalf("expected timeout leak warning on Close, got %q", logBuf.String())
		}
	})

	t.Run("CI fix writeRequest ErrNoDeadline without ctx deadline returns pre-write ErrDeadlineExceeded", func(t *testing.T) {
		origHB := daemonHeartbeatTimeout
		daemonHeartbeatTimeout = 20 * time.Millisecond
		t.Cleanup(func() { daemonHeartbeatTimeout = origHB })

		stdoutR, stdoutW := io.Pipe()
		stdinR, stdinW := io.Pipe()
		t.Cleanup(func() {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			_ = stdinR.Close()
			_ = stdinW.Close()
		})
		tr := &splitErrNoDeadlineTransport{r: stdoutR, w: stdinW}
		rpc := newJSONRPCConn(tr, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc.Close() })

		_, err := rpc.Call(context.Background(), "send", nil)
		if !isDaemonPreWriteError(err) || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("blocked ErrNoDeadline Call(Background) = %v, want pre-write os.ErrDeadlineExceeded", err)
		}
	})
}

func TestPR328Round6ReviewFixesCoverage(t *testing.T) {
	t.Run("P3 buildReceiveNotification decodes string subscription IDs without dropping envelope", func(t *testing.T) {
		rpc := &jsonRPCConn{}

		nStrNum := rpc.buildReceiveNotification(json.RawMessage(`{
			"subscription": "0",
			"result": {
				"account": "+15551230000",
				"envelope": {"source": "+15557654321", "timestamp": 1700000400001, "dataMessage": {"message": "string-id"}}
			}
		}`))
		if !nStrNum.HasSubscription || nStrNum.Subscription != 0 || !strings.Contains(string(nStrNum.Line), "string-id") {
			t.Fatalf("string numeric subscription notification = %+v, want HasSubscription=true Subscription=0 with Line", nStrNum)
		}

		nNonNum := rpc.buildReceiveNotification(json.RawMessage(`{
			"subscription": "sub-opaque",
			"result": {
				"account": "+15551230000",
				"envelope": {"source": "+15557654321", "timestamp": 1700000400002, "dataMessage": {"message": "opaque-id"}}
			}
		}`))
		if nNonNum.HasSubscription || !strings.Contains(string(nNonNum.Line), "opaque-id") {
			t.Fatalf("opaque string subscription notification = %+v, want HasSubscription=false with preserved Line", nNonNum)
		}
	})
}

func TestErrNoDeadlineWriteSemHandoffAndAbortSafety(t *testing.T) {
	t.Run("P2 non-typing timeout keeps writeSem until writeClosed is set so concurrent send fails pre-write", func(t *testing.T) {
		stdoutR, stdoutW := io.Pipe()
		stdinR, stdinW := io.Pipe()
		t.Cleanup(func() {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			_ = stdinR.Close()
			_ = stdinW.Close()
		})

		tr := &splitErrNoDeadlineTransport{r: stdoutR, w: stdinW}
		rpc := newJSONRPCConn(tr, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc.Close() })

		// Send A blocks in Write because stdinR has no reader yet.
		ctxA, cancelA := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancelA()
		errACh := make(chan error, 1)
		go func() {
			_, err := rpc.Call(ctxA, "send", map[string]any{"message": "A"})
			errACh <- err
		}()

		deadline := time.Now().Add(time.Second)
		for len(rpc.writeSem) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if len(rpc.writeSem) == 0 {
			t.Fatal("send A never acquired writeSem")
		}

		// Send B waits on writeSem behind Send A.
		errBCh := make(chan error, 1)
		go func() {
			_, err := rpc.Call(context.Background(), "send", map[string]any{"message": "B"})
			errBCh <- err
		}()
		time.Sleep(10 * time.Millisecond)

		// Drain stdinR right after Send A's deadline approaches so Send A's writer unblocks
		// around the timeout decision; Send B must see writeClosed and fail pre-write.
		time.Sleep(25 * time.Millisecond)
		go func() {
			_, _ = io.Copy(io.Discard, stdinR)
		}()

		select {
		case errA := <-errACh:
			if errA == nil {
				t.Fatal("expected send A to fail on timeout/abort")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for send A")
		}
		select {
		case errB := <-errBCh:
			if !isDaemonPreWriteError(errB) {
				t.Fatalf("concurrent send B err = %v, want pre-write error (not maybe-sent)", errB)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for send B")
		}
		if !rpc.writeClosed.Load() {
			t.Fatal("expected writeClosed=true after non-typing abort")
		}
	})

	t.Run("P2 handed-off typing write failure aborts stdin and releases writeSem", func(t *testing.T) {
		stdoutR, stdoutW := io.Pipe()
		stdinR, stdinW := io.Pipe()
		t.Cleanup(func() {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			_ = stdinR.Close()
			_ = stdinW.Close()
		})

		tr := &splitErrNoDeadlineTransport{r: stdoutR, w: stdinW}
		rpc := newJSONRPCConn(tr, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		_, lateDone, err := rpc.CallTracked(ctx, "sendTyping", map[string]any{"account": "+15550001111"})
		if !errors.Is(err, context.DeadlineExceeded) || lateDone == nil {
			t.Fatalf("handed-off sendTyping = (lateDone=%v, err=%v), want (non-nil, DeadlineExceeded)", lateDone != nil, err)
		}
		if rpc.writeClosed.Load() {
			t.Fatal("typing handoff unexpectedly closed stdin before write failed")
		}

		// Closing the pipe reader fails the handed-off write; stdin must be aborted and writeSem released.
		_ = stdinR.Close()
		select {
		case <-lateDone:
		case <-time.After(time.Second):
			t.Fatal("lateDone never closed after handed-off write failed")
		}
		if !rpc.writeClosed.Load() {
			t.Fatal("handed-off typing write failure did not abort stdin (writeClosed=false)")
		}
		semDeadline := time.Now().Add(time.Second)
		for len(rpc.writeSem) != 0 && time.Now().Before(semDeadline) {
			time.Sleep(time.Millisecond)
		}
		if len(rpc.writeSem) != 0 {
			t.Fatalf("writeSem len = %d after handed-off write failure, want 0", len(rpc.writeSem))
		}
	})
}
