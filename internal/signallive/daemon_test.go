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
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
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

func TestSelectDaemonEndpoint(t *testing.T) {
	if ep := selectDaemonEndpoint("linux", "/tmp/openmessage-signal-cli-1000", 42, 7); ep.network != "unix" || ep.address != "/tmp/openmessage-signal-cli-1000/s-42-7.sock" {
		t.Fatalf("linux short endpoint = %+v", ep)
	}
	if ep := selectDaemonEndpoint("darwin", "/var/folders/xx/1234567890abcdef123456/T/openmessage-signal-cli-501", 999999, 3); ep.network != "unix" || len(ep.address) > maxUnixSocketPathLen {
		t.Fatalf("darwin normal endpoint = %+v (len=%d)", ep, len(ep.address))
	}
	if ep := selectDaemonEndpoint("darwin", "/var/folders/xx/"+strings.Repeat("a", 85)+"/T/openmessage-signal-cli-501", 42, 1); ep.network != "tcp" || ep.flagArg != "127.0.0.1:0" {
		t.Fatalf("long TMPDIR fallback = %+v, want tcp 127.0.0.1:0", ep)
	}
	if ep := selectDaemonEndpoint("windows", `C:\Users\u\AppData\Local\Temp\om`, 42, 1); ep.network != "tcp" || ep.flagArg != "127.0.0.1:0" {
		t.Fatalf("windows endpoint = %+v, want tcp 127.0.0.1:0", ep)
	}
}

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
	onCall       func(method string, params map[string]any) (json.RawMessage, error, bool)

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
		notifCh:     make(chan daemonReceiveNotification, 128),
	}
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
		return json.RawMessage("1"), nil
	case "unsubscribeReceive":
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
func (d *fakeSignalDaemon) FlushNotifications(context.Context) error               { return nil }
func (d *fakeSignalDaemon) StderrText() string                                     { d.mu.Lock(); defer d.mu.Unlock(); return d.stderr }
func (d *fakeSignalDaemon) WaitError() error                                       { d.mu.Lock(); defer d.mu.Unlock(); return d.waitErr }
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
		d.closed = true
		d.mu.Unlock()
		close(d.notifCh)
	})
	return nil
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

	daemon.notifCh <- daemonReceiveNotification{
		Line:             []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","sourceName":"Taylor","timestamp":1700000000777,"dataMessage":{"timestamp":1700000000777,"message":"hello via daemon","attachments":[{"id":"missing.html","contentType":"text/html"}]}}}`),
		AttachmentErrors: map[string]string{"missing.html": "java.io.IOException: Connection reset"},
	}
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
			daemon.notifCh <- daemonReceiveNotification{Exception: `IncomingMessageHandler.getSender() because "content" is null`}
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
				daemon.notifCh <- daemonReceiveNotification{
					Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000000888,"dataMessage":{"timestamp":1700000000888,"message":"before crash"}}}`),
				}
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

	t.Run("unix socket", func(t *testing.T) {
		runSmoke(t, t.TempDir())
	})
	t.Run("tcp fallback on long TMPDIR", func(t *testing.T) {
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
		daemon.notifCh <- daemonReceiveNotification{Exception: `IncomingMessageHandler.getSender() because "content" is null`}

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

func TestProcessDaemonSignalsBeforeClosingSocketAndReapsWaitError(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns child helper process")
	}
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM is Unix-specific")
	}
	markerPath := filepath.Join(t.TempDir(), "sigterm-order.txt")
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperSignalDaemonProcess")
	cmd.Env = append(os.Environ(),
		"GO_WANT_HELPER_SIGNAL_DAEMON=1",
		"HELPER_MARKER_PATH="+markerPath,
	)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var addr string
	reader := bufio.NewReader(stdoutPipe)
	for {
		line, readErr := reader.ReadString('\n')
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "HELPER_ADDR="); ok {
			addr = after
			break
		}
		if readErr != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("helper address: %v (last line=%q)", readErr, line)
		}
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("dial helper: %v", err)
	}
	waitDone := make(chan struct{})
	pd := &processDaemon{
		cmd:         cmd,
		waitDone:    waitDone,
		jsonRPCConn: newJSONRPCConn(conn, t.TempDir(), newDaemonStderrTracker()),
	}
	go func() {
		pd.waitErr = cmd.Wait()
		close(waitDone)
	}()

	var raceWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			_ = pd.WaitError()
		}()
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	closeErr := pd.Close(closeCtx)
	raceWG.Wait()

	raw, readErr := os.ReadFile(markerPath)
	if readErr != nil || strings.TrimSpace(string(raw)) != "SIGTERM_WITH_OPEN_SOCKET" {
		t.Fatalf("helper marker = (%q, %v), want SIGTERM_WITH_OPEN_SOCKET", string(raw), readErr)
	}
	if closeErr == nil || pd.WaitError() == nil {
		t.Fatalf("closeErr=%v waitErr=%v, want non-nil helper exit error 7", closeErr, pd.WaitError())
	}
}

func TestHelperSignalDaemonProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_SIGNAL_DAEMON") != "1" {
		return
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(2)
	}
	defer ln.Close()
	fmt.Printf("HELPER_ADDR=%s\n", ln.Addr().String())
	conn, err := ln.Accept()
	if err != nil {
		os.Exit(3)
	}
	defer conn.Close()

	peerClosed := make(chan struct{})
	go func() {
		buf := make([]byte, 1)
		_, _ = conn.Read(buf)
		close(peerClosed)
	}()

	select {
	case <-sigCh:
		_ = os.WriteFile(os.Getenv("HELPER_MARKER_PATH"), []byte("SIGTERM_WITH_OPEN_SOCKET"), 0o600)
		os.Exit(7)
	case <-peerClosed:
		_ = os.WriteFile(os.Getenv("HELPER_MARKER_PATH"), []byte("SOCKET_CLOSED_FIRST"), 0o600)
		os.Exit(8)
	case <-time.After(5 * time.Second):
		os.Exit(9)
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
			daemon1.notifCh <- daemonReceiveNotification{
				Line:             []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000002000,"dataMessage":{"timestamp":1700000002000,"message":"shutdown-v2-safe","attachments":[{"id":"shut.png","contentType":"image/png"}]}}}`),
				AttachmentErrors: map[string]string{"shut.png": "java.io.IOException: 410 Gone"},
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

func TestNormalizeBoundTCPAddrStderrEdgeCasesAndPoisonBatchOrder(t *testing.T) {
	if got := normalizeBoundTCPAddr("localhost/127.0.0.1:4321"); got != "127.0.0.1:4321" {
		t.Fatalf("normalizeBoundTCPAddr(localhost/127.0.0.1:4321) = %q", got)
	}
	if got := normalizeBoundTCPAddr("/0.0.0.0:9000"); got != "127.0.0.1:9000" {
		t.Fatalf("normalizeBoundTCPAddr(/0.0.0.0:9000) = %q", got)
	}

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
	ctx, cancel := context.WithCancel(context.Background())
	run, err := bridge.StartPoller(ctx)
	if err != nil {
		cancel()
		t.Fatalf("StartPoller(): %v", err)
	}
	<-run.Ready()

	for i := 0; i < receiveAccountInvalidLimit; i++ {
		daemon.notifCh <- daemonReceiveNotification{Exception: "Invalid account +15551230000"}
	}
	daemon.notifCh <- daemonReceiveNotification{
		Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000003000,"dataMessage":{"timestamp":1700000003000,"message":"recovered"}}}`),
	}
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

func TestDialWhenReadyTCPReportsEarlyExitStderrAndLargeRecoveryStatus(t *testing.T) {
	waitDone := make(chan struct{})
	tracker := newDaemonStderrTracker()
	tracker.ingestLine("ERROR Daemon - Fatal bind failure\n")
	close(tracker.readyAddrCh)
	pd := &processDaemon{
		endpoint: daemonEndpoint{network: "tcp"},
		tracker:  tracker,
		waitDone: waitDone,
		waitErr:  errors.New("exit status 1"),
	}
	close(waitDone)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := pd.dialWhenReady(ctx); err == nil || !strings.Contains(err.Error(), "Fatal bind failure") {
		t.Fatalf("dialWhenReady(early exit) = %v, want Fatal bind failure", err)
	}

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
		daemon1.notifCh <- daemonReceiveNotification{
			Line: []byte(`{"account":"+15551230000","envelope":{"source":"+15557654321","timestamp":1700000007000,"dataMessage":{"timestamp":1700000007000,"message":"pre-cancel-after-unregister"}}}`),
		}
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
