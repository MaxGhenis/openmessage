package signallive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

func TestHandleTypingMessageSupportsDirectGroupIDAndResolvesContactName(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal:+15551234567",
		Name:           "Taylor Swift",
		IsGroup:        false,
		SourcePlatform: "signal",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("UpsertConversation(dm): %v", err)
	}
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "signal-group:abc+123=",
		Name:           "Hiking",
		IsGroup:        true,
		SourcePlatform: "signal",
		LastMessageTS:  1000,
	}); err != nil {
		t.Fatalf("UpsertConversation(group): %v", err)
	}

	type typingEvt struct {
		conversationID string
		senderName     string
		senderNumber   string
		typing         bool
	}
	var got []typingEvt

	bridge := &Bridge{
		store:  store,
		logger: zerolog.Nop(),
		callbacks: Callbacks{
			OnTypingChange: func(conversationID, senderName, senderNumber string, typing bool) {
				got = append(got, typingEvt{conversationID, senderName, senderNumber, typing})
			},
		},
	}

	// signal-cli emits groupId directly on typingMessage (without groupInfo wrapper).
	groupLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15551234567","timestamp":1700000000123,"typingMessage":{"action":"STARTED","timestamp":1700000000123,"groupId":"abc+123="}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", groupLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(group typing) = (%v, %v), want (true, nil)", processed, err)
	}

	// Unknown peer with no envSourceName, participant entry, or DM conversation leaves senderName empty.
	unknownLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15559876543","timestamp":1700000000125,"typingMessage":{"action":"STARTED","groupId":"abc+123="}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", unknownLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(unknown typing) = (%v, %v), want (true, nil)", processed, err)
	}

	// Own-number typing echo must be ignored.
	selfLine := []byte(`{"account":"+15550001111","envelope":{"sourceNumber":"+15550001111","timestamp":1700000000124,"typingMessage":{"action":"STARTED"}}}`)
	if processed, err := bridge.processReceiveLine("+15550001111", selfLine, true); err != nil || !processed {
		t.Fatalf("processReceiveLine(self typing) = (%v, %v), want (true, nil)", processed, err)
	}

	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].conversationID != "signal-group:abc+123=" {
		t.Fatalf("conversationID = %q, want signal-group:abc+123=", got[0].conversationID)
	}
	if got[0].senderName != "Taylor Swift" {
		t.Fatalf("senderName = %q, want Taylor Swift", got[0].senderName)
	}
	if !got[0].typing {
		t.Fatal("typing = false, want true")
	}
	if got[1].senderName != "" || got[1].senderNumber != "+15559876543" {
		t.Fatalf("got[1] = %+v, want empty senderName with preserved senderNumber", got[1])
	}
}

func TestSendTypingCallsSignalDaemonRPC(t *testing.T) {
	type rpcCall struct {
		method string
		params map[string]any
	}
	var (
		mu    sync.Mutex
		calls []rpcCall
	)

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		mu.Lock()
		calls = append(calls, rpcCall{method: method, params: params})
		mu.Unlock()
		return json.RawMessage(`{}`), nil
	})

	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", true); err != nil {
		t.Fatalf("SendTyping(dm, true): %v", err)
	}
	if err := bridge.SendTyping(context.Background(), "signal:+15551234567", false); err != nil {
		t.Fatalf("SendTyping(dm, false): %v", err)
	}
	if err := bridge.SendTyping(context.Background(), "signal-group:grp123", true); err != nil {
		t.Fatalf("SendTyping(group, true): %v", err)
	}
	if err := bridge.ClearTyping(context.Background(), "signal-group:grp123"); err != nil {
		t.Fatalf("ClearTyping(group): %v", err)
	}

	want := []rpcCall{
		{
			method: "sendTyping",
			params: map[string]any{
				"account":    "+15550001111",
				"recipients": []string{"+15551234567"},
			},
		},
		{
			method: "sendTyping",
			params: map[string]any{
				"account":    "+15550001111",
				"recipients": []string{"+15551234567"},
				"stop":       true,
			},
		},
		{
			method: "sendTyping",
			params: map[string]any{
				"account": "+15550001111",
				"groupId": "grp123",
			},
		},
		{
			method: "sendTyping",
			params: map[string]any{
				"account": "+15550001111",
				"groupId": "grp123",
				"stop":    true,
			},
		},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("daemon RPC calls = %#v, want %#v", calls, want)
	}
}

func TestSendTypingSkipsWhenDisconnectedOrDaemonStopped(t *testing.T) {
	var skipper interface{ TypingSkipReason() string }

	// 1. Disconnected bridge reports skipped not_connected without invoking daemon.
	disconnected := &Bridge{configDir: t.TempDir(), logger: zerolog.Nop(), account: "+15550001111"}
	err := disconnected.SendTyping(context.Background(), "signal:+15551234567", true)
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "not_connected" {
		t.Fatalf("disconnected SendTyping error = %v, want TypingSkipReason=not_connected", err)
	}

	// 2. Connected bridge without an active daemon reports not_connected.
	noDaemon := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}
	err = noDaemon.SendTyping(context.Background(), "signal:+15551234567", true)
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "not_connected" {
		t.Fatalf("no-daemon SendTyping error = %v, want TypingSkipReason=not_connected", err)
	}
	err = noDaemon.ClearTyping(context.Background(), "signal:+15551234567")
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "not_connected" {
		t.Fatalf("no-daemon ClearTyping error = %v, want TypingSkipReason=not_connected", err)
	}

	// 3. Pre-write closed daemon transport reports not_connected skip instead of hard error.
	closedDaemon := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}
	installDaemonCallForTest(closedDaemon, func(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
		return nil, wrapDaemonPreWriteError(net.ErrClosed)
	})
	err = closedDaemon.SendTyping(context.Background(), "signal:+15551234567", true)
	if !errors.As(err, &skipper) || skipper.TypingSkipReason() != "not_connected" {
		t.Fatalf("pre-write closed SendTyping error = %v, want TypingSkipReason=not_connected", err)
	}
}

func TestClearTypingRunsConcurrentlyAndHonorsCallerDeadline(t *testing.T) {
	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
	}
	var (
		active        atomic.Int32
		calls         atomic.Int32
		bothStarted   = make(chan struct{})
		releaseClears = make(chan struct{})
		bothOnce      sync.Once
	)
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method != "sendTyping" || params["stop"] != true {
			return nil, errors.New("unexpected RPC")
		}
		if active.Add(1) == 2 {
			bothOnce.Do(func() { close(bothStarted) })
		}
		defer active.Add(-1)
		select {
		case <-releaseClears:
			calls.Add(1)
			return json.RawMessage(`{}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	overallCtx, cancelOverall := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelOverall()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, target := range []string{"signal:+15551234567", "signal:+15559876543"} {
		i, target := i, target
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = bridge.ClearTyping(overallCtx, target)
		}()
	}
	select {
	case <-bothStarted:
	case <-time.After(time.Second):
		close(releaseClears)
		wg.Wait()
		t.Fatal("ClearTyping calls did not execute concurrently")
	}
	close(releaseClears)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("parallel ClearTyping errs = %v, want both nil", errs)
	}
	if calls.Load() != 2 {
		t.Fatalf("parallel calls = %d, want 2", calls.Load())
	}

	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method != "sendTyping" || params["stop"] != true {
			return nil, errors.New("unexpected RPC")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancelShort()
	if err := bridge.ClearTyping(shortCtx, "signal:+15551234567"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short-deadline ClearTyping err = %v, want context.DeadlineExceeded", err)
	}
}

func TestSendTypingPostWriteTimeoutMarksPossiblyDeliveredAndPreWriteDoesNot(t *testing.T) {
	origTimeout := signalTypingCommandTimeout
	signalTypingCommandTimeout = 40 * time.Millisecond
	t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })

	rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })

	receivedReq := make(chan string, 4)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		scanner := bufio.NewScanner(serverConn)
		for scanner.Scan() {
			receivedReq <- scanner.Text()
		}
	}()

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
		daemon:    &processDaemon{jsonRPCConn: rpc},
	}

	var (
		uncertain interface{ TypingPossiblyDelivered() bool }
		skipper   interface{ TypingSkipReason() string }
	)

	// 1. Post-write timeout after request is written to daemon stdin marks possibly delivered.
	err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
		t.Fatalf("post-write timeout err = %v, want TypingPossiblyDelivered=true", err)
	}
	if errors.As(err, &skipper) {
		t.Fatalf("post-write timeout err %v unexpectedly reported TypingSkipReason=%q", err, skipper.TypingSkipReason())
	}
	var firstReq struct {
		ID string `json:"id"`
	}
	select {
	case reqLine := <-receivedReq:
		if !bytes.Contains([]byte(reqLine), []byte(`"method":"sendTyping"`)) {
			t.Fatalf("unexpected written RPC line = %q", reqLine)
		}
		if err := json.Unmarshal([]byte(reqLine), &firstReq); err != nil {
			t.Fatalf("unmarshal written RPC line %q: %v", reqLine, err)
		}
	case <-time.After(time.Second):
		t.Fatal("daemon never received sendTyping request before timeout")
	}
	if rpc.writeClosed.Load() {
		t.Fatal("post-write timeout unexpectedly closed daemon write stream")
	}
	// Simulate signal-cli answering the slow start so subsequent subcases exercise writeSem/cancel directly.
	lateResp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": firstReq.ID, "result": map[string]any{}})
	if _, err := serverConn.Write(append(lateResp, '\n')); err != nil {
		t.Fatalf("write late response: %v", err)
	}
	waitDeadline := time.Now().Add(time.Second)
	for time.Now().Before(waitDeadline) {
		bridge.typingMu.Lock()
		busy := len(bridge.typingLanes) > 0
		bridge.typingMu.Unlock()
		if !busy {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// 2. Pre-write timeout while writeSem is held skips as busy without possibly delivered.
	rpc.writeSem <- struct{}{}
	preWriteErr := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	<-rpc.writeSem
	if errors.As(preWriteErr, &uncertain) && uncertain.TypingPossiblyDelivered() {
		t.Fatalf("pre-write timeout err %v unexpectedly marked TypingPossiblyDelivered", preWriteErr)
	}
	if !errors.As(preWriteErr, &skipper) || skipper.TypingSkipReason() != "busy" {
		t.Fatalf("pre-write timeout err = %v, want TypingSkipReason=busy", preWriteErr)
	}

	// 3. Post-write caller cancellation marks possibly delivered while preserving context.Canceled.
	signalTypingCommandTimeout = 2 * time.Second
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelErrCh := make(chan error, 1)
	go func() {
		cancelErrCh <- bridge.SendTyping(cancelCtx, "signal:+15551234567", true)
	}()
	select {
	case <-receivedReq:
	case <-time.After(time.Second):
		t.Fatal("daemon never received sendTyping request for cancel case")
	}
	cancel()
	cancelErr := <-cancelErrCh
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("post-write cancel err = %v, want context.Canceled", cancelErr)
	}
	if !errors.As(cancelErr, &uncertain) || !uncertain.TypingPossiblyDelivered() {
		t.Fatalf("post-write cancel err = %v, want TypingPossiblyDelivered=true", cancelErr)
	}

	// 4. Pre-dispatch JSON-RPC error (-32602) does not mark possibly delivered even after ctx expires.
	preDispatchCtx, cancelPreDispatch := context.WithCancel(context.Background())
	installDaemonCallForTest(bridge, func(ctx context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
		cancelPreDispatch()
		<-ctx.Done()
		return nil, &jsonRPCError{Code: -32602, Message: "Invalid params"}
	})
	rpcErr := bridge.SendTyping(preDispatchCtx, "signal:+15551234567", true)
	if !errors.Is(rpcErr, context.Canceled) {
		t.Fatalf("pre-dispatch RPC error = %v, want context.Canceled", rpcErr)
	}
	if errors.As(rpcErr, &uncertain) && uncertain.TypingPossiblyDelivered() {
		t.Fatalf("pre-dispatch RPC error %v unexpectedly marked TypingPossiblyDelivered", rpcErr)
	}
}

func fillPipeUntilFullForTest(t *testing.T, w *os.File) int {
	t.Helper()
	chunk := bytes.Repeat([]byte{'\n'}, 4096)
	total := 0
	for {
		if err := w.SetWriteDeadline(time.Now().Add(2 * time.Millisecond)); err != nil {
			if errors.Is(err, os.ErrNoDeadline) {
				t.Skipf("stdin pipe lacks write deadlines in this environment: %v", err)
			}
			t.Fatalf("SetWriteDeadline: %v", err)
		}
		n, err := w.Write(chunk)
		total += n
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("unexpected pipe fill error: %v", err)
			}
			break
		}
	}
	if err := w.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("clear SetWriteDeadline: %v", err)
	}
	return total
}

func TestSendTypingWriteCancelAndTimeoutDoNotCloseDaemonStdin(t *testing.T) {
	origTimeout := signalTypingCommandTimeout
	signalTypingCommandTimeout = 2 * time.Second
	t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

	stdinR, stdinW, err := createDaemonStdinPipe()
	if err != nil {
		t.Fatalf("createDaemonStdinPipe(stdin): %v", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("os.Pipe(stdout): %v", err)
	}
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
	})

	rpc := newJSONRPCConn(newStdioTransport(stdoutR, stdinW), t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
		daemon:    &processDaemon{jsonRPCConn: rpc},
	}

	assertOrdinarySendWorks := func(drainBytes int, wantText string) {
		t.Helper()
		if drainBytes > 0 {
			buf := make([]byte, drainBytes)
			if _, err := io.ReadFull(stdinR, buf); err != nil {
				t.Fatalf("drain pipe filler (%d bytes): %v", drainBytes, err)
			}
		}

		// Read one NDJSON request line from stdinR and reply on stdoutW.
		readDone := make(chan error, 1)
		go func() {
			r := bufio.NewReader(stdinR)
			var line []byte
			for {
				raw, err := r.ReadBytes('\n')
				if err != nil {
					readDone <- err
					return
				}
				if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
					line = trimmed
					break
				}
			}
			var req struct {
				ID     string         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(line, &req); err != nil {
				readDone <- err
				return
			}
			if req.Method != "send" || req.Params["message"] != wantText {
				readDone <- errors.New("unexpected RPC line: " + string(line))
				return
			}
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"timestamp": 1700000000123},
			})
			_, err := stdoutW.Write(append(resp, '\n'))
			readDone <- err
		}()

		sendCtx, cancelSend := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelSend()
		res, err := rpc.Call(sendCtx, "send", map[string]any{"message": wantText})
		if err != nil {
			t.Fatalf("ordinary send after failed typing write failed: %v", err)
		}
		if !bytes.Contains(res, []byte("1700000000123")) {
			t.Fatalf("ordinary send result = %s", res)
		}
		if err := <-readDone; err != nil {
			t.Fatalf("server reader failed: %v", err)
		}
	}

	var (
		uncertain interface{ TypingPossiblyDelivered() bool }
		skipper   interface{ TypingSkipReason() string }
	)

	// 1. Stop/caller cancel while typing start write is blocked on a full stdin pipe keeps stdin open.
	filled := fillPipeUntilFullForTest(t, stdinW)
	cancelCtx, cancelTyping := context.WithCancel(context.Background())
	typingErrCh := make(chan error, 1)
	go func() {
		typingErrCh <- bridge.SendTyping(cancelCtx, "signal:+15551234567", true)
	}()
	deadline := time.Now().Add(time.Second)
	for len(rpc.writeSem) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(rpc.writeSem) == 0 {
		cancelTyping()
		t.Fatal("typing write never acquired writeSem")
	}
	time.Sleep(15 * time.Millisecond)
	cancelTyping()

	cancelErr := <-typingErrCh
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("canceled blocked typing write err = %v, want context.Canceled", cancelErr)
	}
	if errors.As(cancelErr, &uncertain) && uncertain.TypingPossiblyDelivered() {
		t.Fatalf("canceled pre-write typing err %v unexpectedly marked TypingPossiblyDelivered", cancelErr)
	}
	if rpc.writeClosed.Load() {
		t.Fatal("canceled blocked typing write closed daemon stdin")
	}
	assertOrdinarySendWorks(filled, "after-cancel")

	// 2. Typing 2s timeout while stdin pipe is full keeps stdin open and returns busy skip.
	signalTypingCommandTimeout = 35 * time.Millisecond
	filled = fillPipeUntilFullForTest(t, stdinW)
	timeoutErr := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	if !errors.As(timeoutErr, &skipper) || skipper.TypingSkipReason() != "busy" {
		t.Fatalf("timed-out blocked typing write err = %v, want TypingSkipReason=busy", timeoutErr)
	}
	if errors.As(timeoutErr, &uncertain) && uncertain.TypingPossiblyDelivered() {
		t.Fatalf("timed-out pre-write typing err %v unexpectedly marked TypingPossiblyDelivered", timeoutErr)
	}
	if rpc.writeClosed.Load() {
		t.Fatal("timed-out blocked typing write closed daemon stdin")
	}
	assertOrdinarySendWorks(filled, "after-timeout")
}

func TestSendTypingClearWaitsBehindSlowStartAndQueuesDeferredClearOnOptOutDeadline(t *testing.T) {
	origTimeout := signalTypingCommandTimeout
	signalTypingCommandTimeout = 35 * time.Millisecond
	t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

	type rpcReq struct {
		ID     string         `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}

	newHarness := func(t *testing.T) (*Bridge, *jsonRPCConn, chan rpcReq, func(string)) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
		rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc.Close() })
		bridge := &Bridge{
			configDir: t.TempDir(),
			logger:    zerolog.Nop(),
			connected: true,
			account:   "+15550001111",
			daemon:    &processDaemon{jsonRPCConn: rpc},
		}
		t.Cleanup(func() { _ = bridge.Close() })

		reqs := make(chan rpcReq, 8)
		go func() {
			scanner := bufio.NewScanner(serverConn)
			for scanner.Scan() {
				var r rpcReq
				if err := json.Unmarshal(scanner.Bytes(), &r); err == nil {
					reqs <- r
				}
			}
		}()
		reply := func(id string) {
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
			_, _ = serverConn.Write(append(resp, '\n'))
		}
		return bridge, rpc, reqs, reply
	}

	t.Run("clear waits for slow start reply before writing stop", func(t *testing.T) {
		bridge, _, reqs, reply := newHarness(t)
		var uncertain interface{ TypingPossiblyDelivered() bool }

		recvReq := func(t *testing.T, what string) rpcReq {
			t.Helper()
			select {
			case req := <-reqs:
				return req
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for %s", what)
				return rpcReq{}
			}
		}

		err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
			t.Fatalf("slow start err = %v, want TypingPossiblyDelivered", err)
		}
		startReq := recvReq(t, "slow start request")
		if startReq.Params["stop"] != nil {
			t.Fatalf("first request unexpectedly had stop=%v", startReq.Params["stop"])
		}

		signalTypingCommandTimeout = 500 * time.Millisecond
		clearErrCh := make(chan error, 1)
		go func() {
			optOutCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			clearErrCh <- bridge.ClearTyping(optOutCtx, "signal:+15551234567")
		}()

		select {
		case unexpected := <-reqs:
			t.Fatalf("ClearTyping wrote %+v before slow start was answered", unexpected)
		case <-time.After(35 * time.Millisecond):
		}

		// Answer the slow start; ClearTyping should now emit stop=true strictly after it.
		reply(startReq.ID)
		var clearReq rpcReq
		select {
		case clearReq = <-reqs:
		case <-time.After(time.Second):
			t.Fatal("ClearTyping did not send stop after start reply")
		}
		if clearReq.Params["stop"] != true {
			t.Fatalf("second request stop = %v, want true", clearReq.Params["stop"])
		}
		reply(clearReq.ID)
		if clearErr := <-clearErrCh; clearErr != nil {
			t.Fatalf("ClearTyping after start reply = %v, want nil", clearErr)
		}
	})

	t.Run("opt-out deadline queues deferred clear until late start reply", func(t *testing.T) {
		bridge, _, reqs, reply := newHarness(t)
		var uncertain interface{ TypingPossiblyDelivered() bool }

		err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
			t.Fatalf("slow start err = %v, want TypingPossiblyDelivered", err)
		}
		var startReq rpcReq
		select {
		case startReq = <-reqs:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for slow start request")
		}

		// Opt-out expires before signal-cli answers start.
		optOutCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		clearErr := bridge.ClearTyping(optOutCtx, "signal:+15551234567")
		if !errors.Is(clearErr, context.DeadlineExceeded) {
			t.Fatalf("timed-out ClearTyping err = %v, want context.DeadlineExceeded", clearErr)
		}
		select {
		case unexpected := <-reqs:
			t.Fatalf("deferred clear sent %+v before start reply", unexpected)
		case <-time.After(20 * time.Millisecond):
		}

		signalTypingCommandTimeout = 500 * time.Millisecond
		reply(startReq.ID)

		var deferredReq rpcReq
		select {
		case deferredReq = <-reqs:
		case <-time.After(time.Second):
			t.Fatal("deferred clear did not fire after late start reply")
		}
		if deferredReq.Params["stop"] != true {
			t.Fatalf("deferred request stop = %v, want true", deferredReq.Params["stop"])
		}
		reply(deferredReq.ID)
	})
}

func TestSendTypingFreshStartWaitsForLateOptOutClearAfterReenable(t *testing.T) {
	origTimeout := signalTypingCommandTimeout
	signalTypingCommandTimeout = 500 * time.Millisecond
	t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

	type rpcReq struct {
		ID     string         `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })
	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
		daemon:    &processDaemon{jsonRPCConn: rpc},
	}
	t.Cleanup(func() { _ = bridge.Close() })

	reqs := make(chan rpcReq, 8)
	go func() {
		scanner := bufio.NewScanner(serverConn)
		for scanner.Scan() {
			var r rpcReq
			if err := json.Unmarshal(scanner.Bytes(), &r); err == nil {
				reqs <- r
			}
		}
	}()
	reply := func(id string) {
		resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		_, _ = serverConn.Write(append(resp, '\n'))
	}

	// 1. ClearTyping stalls beyond opt-out deadline, leaving clear in flight.
	optOutCtx, cancelOptOut := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelOptOut()
	clearErr := bridge.ClearTyping(optOutCtx, "signal:+15551234567")
	if !errors.Is(clearErr, context.DeadlineExceeded) {
		t.Fatalf("stalled ClearTyping err = %v, want context.DeadlineExceeded", clearErr)
	}
	var clearReq1 rpcReq
	select {
	case clearReq1 = <-reqs:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for clear #1 request")
	}
	if clearReq1.Params["stop"] != true {
		t.Fatalf("first request stop = %v, want true", clearReq1.Params["stop"])
	}

	// 2. Re-enable + start while clear #1 is still stalled > SendTyping timeout -> skips busy without writing start.
	signalTypingCommandTimeout = 30 * time.Millisecond
	var skipper interface{ TypingSkipReason() string }
	busyErr := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	if !errors.As(busyErr, &skipper) || skipper.TypingSkipReason() != "busy" {
		t.Fatalf("start behind stalled clear err = %v, want TypingSkipReason=busy", busyErr)
	}
	select {
	case unexpected := <-reqs:
		t.Fatalf("start wrote %+v concurrently while clear #1 was still unanswered", unexpected)
	case <-time.After(20 * time.Millisecond):
	}

	// 3. Another start waits behind clear #1 and fires strictly after signal-cli answers clear #1.
	signalTypingCommandTimeout = 500 * time.Millisecond
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	}()
	select {
	case unexpected := <-reqs:
		t.Fatalf("start wrote %+v before clear #1 reply", unexpected)
	case <-time.After(25 * time.Millisecond):
	}
	reply(clearReq1.ID)

	var startReq rpcReq
	select {
	case startReq = <-reqs:
	case <-time.After(time.Second):
		t.Fatal("start never dispatched after clear #1 reply")
	}
	if startReq.Params["stop"] != nil {
		t.Fatalf("start request unexpectedly had stop=%v", startReq.Params["stop"])
	}
	reply(startReq.ID)
	if err := <-startErrCh; err != nil {
		t.Fatalf("SendTyping after clear reply = %v, want nil", err)
	}
}

func TestSendTypingErrNoDeadlineFallbackKeepsDaemonStdinOpen(t *testing.T) {
	origTimeout := signalTypingCommandTimeout
	signalTypingCommandTimeout = 35 * time.Millisecond
	t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
	})

	tr := &splitErrNoDeadlineTransport{r: stdoutR, w: stdinW}
	rpc := newJSONRPCConn(tr, t.TempDir(), nil)
	t.Cleanup(func() { _ = rpc.Close() })

	bridge := &Bridge{
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		connected: true,
		account:   "+15550001111",
		daemon:    &processDaemon{jsonRPCConn: rpc},
	}
	t.Cleanup(func() { _ = bridge.Close() })

	// Because stdinR has no reader yet, Write blocks synchronously on io.Pipe while SetWriteDeadline returns ErrNoDeadline.
	var uncertain interface{ TypingPossiblyDelivered() bool }
	err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
	if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
		t.Fatalf("ErrNoDeadline blocked typing err = %v, want TypingPossiblyDelivered", err)
	}
	if rpc.writeClosed.Load() {
		t.Fatal("ErrNoDeadline typing timeout closed daemon stdin")
	}

	// Once stdin starts draining and signal-cli replies, the typing write finishes cleanly and ordinary sends work.
	sendReplyDone := make(chan error, 1)
	go func() {
		r := bufio.NewReader(stdinR)
		for i := 0; i < 2; i++ {
			line, readErr := r.ReadBytes('\n')
			if readErr != nil {
				sendReplyDone <- readErr
				return
			}
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			if unmarshalErr := json.Unmarshal(bytes.TrimSpace(line), &req); unmarshalErr != nil {
				sendReplyDone <- unmarshalErr
				return
			}
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"ok": true}})
			if _, writeErr := stdoutW.Write(append(resp, '\n')); writeErr != nil {
				sendReplyDone <- writeErr
				return
			}
		}
		sendReplyDone <- nil
	}()

	sendCtx, cancelSend := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelSend()
	if _, err := rpc.Call(sendCtx, "send", map[string]any{"message": "after-err-no-deadline"}); err != nil {
		t.Fatalf("ordinary send after ErrNoDeadline typing timeout failed: %v", err)
	}
	if err := <-sendReplyDone; err != nil {
		t.Fatalf("pipe responder failed: %v", err)
	}
}

func TestSendTypingRound7ReviewRegressionFixes(t *testing.T) {
	type rpcReq struct {
		ID     string         `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}

	newHarness := func(t *testing.T) (*Bridge, *jsonRPCConn, chan rpcReq, func(string)) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
		rpc := newJSONRPCConn(clientConn, t.TempDir(), nil)
		t.Cleanup(func() { _ = rpc.Close() })
		bridge := &Bridge{
			configDir: t.TempDir(),
			logger:    zerolog.Nop(),
			connected: true,
			account:   "+15550001111",
			daemon:    &processDaemon{jsonRPCConn: rpc},
		}
		t.Cleanup(func() { _ = bridge.Close() })

		reqs := make(chan rpcReq, 64)
		go func() {
			scanner := bufio.NewScanner(serverConn)
			for scanner.Scan() {
				var r rpcReq
				if err := json.Unmarshal(scanner.Bytes(), &r); err == nil {
					reqs <- r
				}
			}
		}()
		reply := func(id string) {
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
			_, _ = serverConn.Write(append(resp, '\n'))
		}
		return bridge, rpc, reqs, reply
	}

	recvReq := func(t *testing.T, reqs <-chan rpcReq, what string) rpcReq {
		t.Helper()
		select {
		case req := <-reqs:
			return req
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for %s", what)
			return rpcReq{}
		}
	}

	t.Run("P2 busy start after re-enable preserves existing deferred clear", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 35 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, _, reqs, reply := newHarness(t)
		var (
			uncertain interface{ TypingPossiblyDelivered() bool }
			skipper   interface{ TypingSkipReason() string }
		)

		err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
			t.Fatalf("slow start err = %v, want TypingPossiblyDelivered", err)
		}
		startReq := recvReq(t, reqs, "slow start")

		optOutCtx, cancelOptOut := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancelOptOut()
		if clearErr := bridge.ClearTyping(optOutCtx, "signal:+15551234567"); !errors.Is(clearErr, context.DeadlineExceeded) {
			t.Fatalf("ClearTyping err = %v, want context.DeadlineExceeded", clearErr)
		}

		// A fresh start after re-enable skips busy while start #1 is still in flight;
		// it must NOT erase the queued deferred clear.
		busyErr := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		if !errors.As(busyErr, &skipper) || skipper.TypingSkipReason() != "busy" {
			t.Fatalf("busy start err = %v, want TypingSkipReason=busy", busyErr)
		}

		signalTypingCommandTimeout = 500 * time.Millisecond
		reply(startReq.ID)
		deferredReq := recvReq(t, reqs, "deferred clear after busy skip")
		if deferredReq.Params["stop"] != true {
			t.Fatalf("deferredReq stop = %v, want true", deferredReq.Params["stop"])
		}
		reply(deferredReq.ID)
	})

	t.Run("P2 pre-write deadline on ClearTyping defers stop with fresh timeout", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 35 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, rpc, reqs, reply := newHarness(t)
		var uncertain interface{ TypingPossiblyDelivered() bool }

		err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
			t.Fatalf("slow start err = %v, want TypingPossiblyDelivered", err)
		}
		startReq := recvReq(t, reqs, "slow start")

		// Hold writeSem so ClearTyping wakes when start #1 finishes right before optOutCtx expires,
		// then hits pre-write DeadlineExceeded in writeRequest without writing stop.
		rpc.writeSem <- struct{}{}
		signalTypingCommandTimeout = 500 * time.Millisecond
		optOutCtx, cancelOptOut := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancelOptOut()
		clearErrCh := make(chan error, 1)
		go func() {
			clearErrCh <- bridge.ClearTyping(optOutCtx, "signal:+15551234567")
		}()

		time.Sleep(10 * time.Millisecond)
		reply(startReq.ID)

		clearErr := <-clearErrCh
		if !errors.Is(clearErr, context.DeadlineExceeded) {
			<-rpc.writeSem
			t.Fatalf("pre-write timed-out ClearTyping err = %v, want context.DeadlineExceeded", clearErr)
		}
		<-rpc.writeSem

		deferredReq := recvReq(t, reqs, "deferred clear after pre-write ClearTyping failure")
		if deferredReq.Params["stop"] != true {
			t.Fatalf("deferredReq stop = %v, want true", deferredReq.Params["stop"])
		}
		reply(deferredReq.ID)
	})

	t.Run("P2 stale deferred clear is dropped once newer start writes", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 500 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, _, reqs, reply := newHarness(t)

		// Start #1 completes (gen 1).
		startErrCh := make(chan error, 1)
		go func() {
			startErrCh <- bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		}()
		r1 := recvReq(t, reqs, "start #1")
		reply(r1.ID)
		if err := <-startErrCh; err != nil {
			t.Fatalf("start #1 err = %v", err)
		}

		// Start #2 after re-enable completes (gen 2), deleting the lane.
		go func() {
			startErrCh <- bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		}()
		r2 := recvReq(t, reqs, "start #2")
		reply(r2.ID)
		if err := <-startErrCh; err != nil {
			t.Fatalf("start #2 err = %v", err)
		}

		// A stalled opt-out worker from gen 1 arrives late to queueDeferredSignalTypingClear;
		// it must drop the stale clear instead of hiding start #2.
		staleWaitDone := make(chan struct{})
		close(staleWaitDone)
		laneKey := signalTypingLaneKey("+15551234567", false)
		bridge.queueDeferredSignalTypingClear(bridge.activeDaemon(), laneKey, staleWaitDone, 1, "+15550001111", "+15551234567", false)

		select {
		case unexpected := <-reqs:
			t.Fatalf("stale deferred clear unexpectedly sent %+v after newer start", unexpected)
		case <-time.After(60 * time.Millisecond):
		}
	})

	t.Run("P2 pending start remains listed across bridge wait and clears on QueuePendingTypingClears", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 35 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, _, reqs, reply := newHarness(t)
		var uncertain interface{ TypingPossiblyDelivered() bool }

		err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
			t.Fatalf("slow start err = %v, want TypingPossiblyDelivered", err)
		}
		startReq := recvReq(t, reqs, "slow start")

		pending := bridge.PendingTypingConversationIDs()
		if len(pending) != 1 || pending[0] != "signal:+15551234567" {
			t.Fatalf("PendingTypingConversationIDs while waiting = %v, want [signal:+15551234567]", pending)
		}

		signalTypingCommandTimeout = 500 * time.Millisecond
		bridge.QueuePendingTypingClears()
		reply(startReq.ID)

		deferredReq := recvReq(t, reqs, "deferred clear from QueuePendingTypingClears")
		if deferredReq.Params["stop"] != true {
			t.Fatalf("deferredReq stop = %v, want true", deferredReq.Params["stop"])
		}
		reply(deferredReq.ID)

		deadline := time.Now().Add(time.Second)
		for len(bridge.PendingTypingConversationIDs()) > 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if got := bridge.PendingTypingConversationIDs(); len(got) != 0 {
			t.Fatalf("PendingTypingConversationIDs after clear = %v, want empty", got)
		}
	})

	t.Run("P2 deferred clears enforce 16-slot concurrency cap", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 35 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, _, reqs, reply := newHarness(t)
		const totalTargets = signalMaxConcurrentDeferredTypingClears + 1

		startReqs := make([]rpcReq, 0, totalTargets)
		for i := 0; i < totalTargets; i++ {
			target := "signal:+1555000" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "00"
			err := bridge.SendTyping(context.Background(), target, true)
			var uncertain interface{ TypingPossiblyDelivered() bool }
			if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
				t.Fatalf("target %d slow start err = %v, want TypingPossiblyDelivered", i, err)
			}
			startReqs = append(startReqs, recvReq(t, reqs, "slow start"))
		}

		bridge.QueuePendingTypingClears()
		signalTypingCommandTimeout = 2 * time.Second
		for _, r := range startReqs {
			reply(r.ID)
		}

		// Collect the first 16 deferred clears without replying yet.
		firstBatch := make([]rpcReq, 0, signalMaxConcurrentDeferredTypingClears)
		for i := 0; i < signalMaxConcurrentDeferredTypingClears; i++ {
			req := recvReq(t, reqs, "capped deferred clear")
			if req.Params["stop"] != true {
				t.Fatalf("deferred clear %d stop = %v, want true", i, req.Params["stop"])
			}
			firstBatch = append(firstBatch, req)
		}
		// The 17th deferred clear must stay blocked behind the 16-slot semaphore.
		select {
		case extra := <-reqs:
			t.Fatalf("17th deferred clear %+v dispatched concurrently above 16-slot cap", extra)
		case <-time.After(50 * time.Millisecond):
		}

		// Reply to one of the 16 -> the 17th dispatches immediately.
		reply(firstBatch[0].ID)
		lastReq := recvReq(t, reqs, "17th deferred clear")
		if lastReq.Params["stop"] != true {
			t.Fatalf("17th deferred clear stop = %v, want true", lastReq.Params["stop"])
		}
		reply(lastReq.ID)
		for _, req := range firstBatch[1:] {
			reply(req.ID)
		}
	})

	t.Run("P2 clear does not adopt newer start generation when lane changes mid-wait", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 35 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, _, reqs, reply := newHarness(t)

		// Start #1 (gen 1) stays in flight while ClearTyping begins waiting on it.
		err := bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		var uncertain interface{ TypingPossiblyDelivered() bool }
		if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
			t.Fatalf("start #1 err = %v, want TypingPossiblyDelivered", err)
		}
		start1Req := recvReq(t, reqs, "start #1")

		clearWoke := make(chan struct{})
		waitEntered := make(chan struct{})
		releaseClearLoop := make(chan struct{})
		var waitOnce sync.Once
		var wokeOnce sync.Once
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseClearLoop) }) })
		bridge.testBeforeTypingWait = func() {
			waitOnce.Do(func() { close(waitEntered) })
		}
		bridge.testAfterTypingWait = func() {
			wokeOnce.Do(func() { close(clearWoke) })
			<-releaseClearLoop
		}

		signalTypingCommandTimeout = 500 * time.Millisecond
		optOutCtx, cancelOptOut := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancelOptOut()
		clearErrCh := make(chan error, 1)
		go func() {
			clearErrCh <- bridge.ClearTyping(optOutCtx, "signal:+15551234567")
		}()

		select {
		case <-waitEntered:
		case <-time.After(time.Second):
			t.Fatal("ClearTyping never entered wait on start #1")
		}
		reply(start1Req.ID)

		select {
		case <-clearWoke:
		case <-time.After(time.Second):
			t.Fatal("ClearTyping never woke from start #1 waitDone")
		}

		// While ClearTyping is paused after passing its context check, start #2 (gen 2)
		// acquires the lane and holds it awaiting signal-cli's reply.
		start2ErrCh := make(chan error, 1)
		go func() {
			start2ErrCh <- bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		}()
		start2Req := recvReq(t, reqs, "start #2")
		if start2Req.Params["stop"] != nil {
			t.Fatalf("expected start #2 (no stop=true), got %+v", start2Req.Params)
		}

		// Resume ClearTyping: it must see start #2 holding the lane and drop as superseded
		// rather than adopting start #2's generation or waiting for start #2.
		releaseOnce.Do(func() { close(releaseClearLoop) })

		select {
		case clearErr := <-clearErrCh:
			var skipper interface{ TypingSkipReason() string }
			if !errors.As(clearErr, &skipper) || skipper.TypingSkipReason() != "superseded" {
				t.Fatalf("ClearTyping err = %v, want TypingSkipReason=superseded", clearErr)
			}
		case <-time.After(time.Second):
			t.Fatal("ClearTyping stalled behind start #2 instead of dropping as superseded")
		}

		reply(start2Req.ID)
		select {
		case err2 := <-start2ErrCh:
			if err2 != nil {
				t.Fatalf("start #2 err = %v", err2)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for start #2")
		}

		select {
		case unexpected := <-reqs:
			t.Fatalf("superseded clear unexpectedly sent %+v after start #2", unexpected)
		case <-time.After(60 * time.Millisecond):
		}
	})

	t.Run("P2 queued deferred clear does not block fresh start to 17th target", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 35 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, _, reqs, reply := newHarness(t)
		const totalTargets = signalMaxConcurrentDeferredTypingClears + 1

		startReqs := make([]rpcReq, 0, totalTargets)
		for i := 0; i < totalTargets; i++ {
			target := "signal:+1555000" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "00"
			err := bridge.SendTyping(context.Background(), target, true)
			var uncertain interface{ TypingPossiblyDelivered() bool }
			if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
				t.Fatalf("target %d slow start err = %v, want TypingPossiblyDelivered", i, err)
			}
			startReqs = append(startReqs, recvReq(t, reqs, "slow start"))
		}

		bridge.QueuePendingTypingClears()
		signalTypingCommandTimeout = 500 * time.Millisecond
		for _, r := range startReqs {
			reply(r.ID)
		}

		// Collect all 16 held deferred clears so the 17th target's deferred clear is queued on sem.
		firstBatch := make([]rpcReq, 0, signalMaxConcurrentDeferredTypingClears)
		clearedTargets := make(map[string]bool, signalMaxConcurrentDeferredTypingClears)
		for i := 0; i < signalMaxConcurrentDeferredTypingClears; i++ {
			req := recvReq(t, reqs, "held deferred clear")
			firstBatch = append(firstBatch, req)
			if recip, _ := req.Params["recipients"].([]any); len(recip) > 0 {
				if s, _ := recip[0].(string); s != "" {
					clearedTargets[s] = true
				}
			}
		}

		// Find which target is still queued waiting for a sem slot.
		var queuedTarget string
		for i := 0; i < totalTargets; i++ {
			recip := "+1555000" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "00"
			if !clearedTargets[recip] {
				queuedTarget = "signal:" + recip
				break
			}
		}
		if queuedTarget == "" {
			t.Fatal("failed to identify queued 17th target")
		}

		// A fresh start to that 17th target must replace the queued clear instead of returning busy,
		// and the replaced deferred clear worker must exit immediately without waiting for a slot.
		abandonedCh := make(chan struct{})
		var abandonedOnce sync.Once
		bridge.testDeferredClearAbandoned = func() {
			abandonedOnce.Do(func() { close(abandonedCh) })
		}
		freshErrCh := make(chan error, 1)
		go func() {
			freshErrCh <- bridge.SendTyping(context.Background(), queuedTarget, true)
		}()
		freshReq := recvReq(t, reqs, "fresh start on 17th target")
		if freshReq.Params["stop"] != nil {
			t.Fatalf("expected fresh start (no stop=true), got %+v", freshReq.Params)
		}
		select {
		case <-abandonedCh:
		case <-time.After(time.Second):
			t.Fatal("replaced deferred clear remained parked waiting for semaphore slot")
		}
		reply(freshReq.ID)
		if err := <-freshErrCh; err != nil {
			t.Fatalf("fresh start on 17th target err = %v, want nil", err)
		}

		// Unblock the 16 held slots; the replaced 17th clear must be dropped.
		for _, req := range firstBatch {
			reply(req.ID)
		}
		select {
		case unexpected := <-reqs:
			t.Fatalf("replaced queued clear unexpectedly dispatched %+v", unexpected)
		case <-time.After(60 * time.Millisecond):
		}
	})

	t.Run("P2 late-start records are scoped to current account and cleared on unpair", func(t *testing.T) {
		bridge, _, _, _ := newHarness(t)
		bridge.typingMu.Lock()
		bridge.typingRecentLateStarts = map[string]signalLateStartRecord{
			signalTypingLaneKey("+15551234567", false): {
				conversationID: "signal:+15551234567",
				account:        "+15550001111",
				recipient:      "+15551234567",
				completedAt:    time.Now(),
				gen:            1,
			},
		}
		bridge.typingMu.Unlock()

		// Switching to account B must not list or clear account A's late-start record.
		bridge.mu.Lock()
		bridge.account = "+15550002222"
		bridge.mu.Unlock()
		if got := bridge.PendingTypingConversationIDs(); len(got) != 0 {
			t.Fatalf("PendingTypingConversationIDs on account B = %v, want empty", got)
		}
		bridge.QueuePendingTypingClears()
		bridge.typingMu.Lock()
		laneCount := len(bridge.typingLanes)
		bridge.typingMu.Unlock()
		if laneCount != 0 {
			t.Fatalf("QueuePendingTypingClears on account B armed %d lane(s), want 0", laneCount)
		}

		// UnpairContext clears late-start records completely even if account A later re-pairs.
		bridge.mu.Lock()
		bridge.account = "+15550001111"
		bridge.mu.Unlock()
		if err := bridge.UnpairContext(context.Background()); err != nil {
			t.Fatalf("UnpairContext err = %v", err)
		}
		bridge.mu.Lock()
		bridge.account = "+15550001111"
		bridge.connected = true
		bridge.mu.Unlock()
		if got := bridge.PendingTypingConversationIDs(); len(got) != 0 {
			t.Fatalf("PendingTypingConversationIDs after UnpairContext = %v, want empty", got)
		}
	})

	t.Run("P2 ClearTypingBefore does not adopt newer start generation when stalled before lock", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 500 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, _, reqs, reply := newHarness(t)

		// Start #1 (gen 1) completes.
		start1ErrCh := make(chan error, 1)
		go func() {
			start1ErrCh <- bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		}()
		start1Req := recvReq(t, reqs, "start #1")
		reply(start1Req.ID)
		if err := <-start1ErrCh; err != nil {
			t.Fatalf("start #1 err = %v", err)
		}
		maxClearGen := bridge.TypingStartGeneration()

		// Simulate an opt-out clear worker passing ctx.Err() and stalling before typingMu.Lock().
		lockReached := make(chan struct{})
		releaseLock := make(chan struct{})
		var reachedOnce, releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseLock) }) })
		bridge.testBeforeTypingLock = func() {
			reachedOnce.Do(func() { close(lockReached) })
			<-releaseLock
		}

		optOutCtx, cancelOptOut := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancelOptOut()
		clearErrCh := make(chan error, 1)
		go func() {
			clearErrCh <- bridge.ClearTypingBefore(optOutCtx, "signal:+15551234567", maxClearGen)
		}()

		select {
		case <-lockReached:
		case <-time.After(time.Second):
			t.Fatal("ClearTypingBefore never reached pre-lock hook")
		}

		// Opt-out expires, user re-enables, and start #2 (gen 2) acquires the lane.
		cancelOptOut()
		start2ErrCh := make(chan error, 1)
		go func() {
			start2ErrCh <- bridge.SendTyping(context.Background(), "signal:+15551234567", true)
		}()
		start2Req := recvReq(t, reqs, "start #2")
		if start2Req.Params["stop"] != nil {
			t.Fatalf("expected start #2 (no stop=true), got %+v", start2Req.Params)
		}

		// Resume the expired clear: it must drop as superseded rather than adopting start #2.
		releaseOnce.Do(func() { close(releaseLock) })
		select {
		case clearErr := <-clearErrCh:
			var skipper interface{ TypingSkipReason() string }
			if !errors.As(clearErr, &skipper) || skipper.TypingSkipReason() != "superseded" {
				t.Fatalf("ClearTypingBefore err = %v, want TypingSkipReason=superseded", clearErr)
			}
		case <-time.After(time.Second):
			t.Fatal("ClearTypingBefore stalled behind start #2")
		}

		reply(start2Req.ID)
		if err := <-start2ErrCh; err != nil {
			t.Fatalf("start #2 err = %v", err)
		}
		select {
		case unexpected := <-reqs:
			t.Fatalf("expired ClearTypingBefore unexpectedly sent %+v after start #2", unexpected)
		case <-time.After(60 * time.Millisecond):
		}
	})

	t.Run("P3 replacing start failing pre-write re-arms replaced deferred clear", func(t *testing.T) {
		origTimeout := signalTypingCommandTimeout
		signalTypingCommandTimeout = 35 * time.Millisecond
		t.Cleanup(func() { signalTypingCommandTimeout = origTimeout })

		bridge, rpc, reqs, reply := newHarness(t)
		const totalTargets = signalMaxConcurrentDeferredTypingClears + 1

		startReqs := make([]rpcReq, 0, totalTargets)
		for i := 0; i < totalTargets; i++ {
			target := "signal:+1555100" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "00"
			err := bridge.SendTyping(context.Background(), target, true)
			var uncertain interface{ TypingPossiblyDelivered() bool }
			if !errors.As(err, &uncertain) || !uncertain.TypingPossiblyDelivered() {
				t.Fatalf("target %d slow start err = %v, want TypingPossiblyDelivered", i, err)
			}
			startReqs = append(startReqs, recvReq(t, reqs, "slow start"))
		}

		bridge.QueuePendingTypingClears()
		signalTypingCommandTimeout = 500 * time.Millisecond
		for _, r := range startReqs {
			reply(r.ID)
		}

		firstBatch := make([]rpcReq, 0, signalMaxConcurrentDeferredTypingClears)
		clearedTargets := make(map[string]bool, signalMaxConcurrentDeferredTypingClears)
		for i := 0; i < signalMaxConcurrentDeferredTypingClears; i++ {
			req := recvReq(t, reqs, "held deferred clear")
			firstBatch = append(firstBatch, req)
			if recip, _ := req.Params["recipients"].([]any); len(recip) > 0 {
				if s, _ := recip[0].(string); s != "" {
					clearedTargets[s] = true
				}
			}
		}

		var queuedRecip, queuedTarget string
		for i := 0; i < totalTargets; i++ {
			recip := "+1555100" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "00"
			if !clearedTargets[recip] {
				queuedRecip = recip
				queuedTarget = "signal:" + recip
				break
			}
		}
		if queuedTarget == "" {
			t.Fatal("failed to identify queued 17th target")
		}

		// Hold writeSem so the replacing start fails pre-write without writing to the daemon.
		genBefore := bridge.TypingStartGeneration()
		abandonedCh := make(chan struct{})
		var abandonedOnce sync.Once
		bridge.testDeferredClearAbandoned = func() {
			abandonedOnce.Do(func() { close(abandonedCh) })
		}
		rpc.writeSem <- struct{}{}
		startCtx, cancelStart := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancelStart()
		freshErr := bridge.SendTyping(startCtx, queuedTarget, true)
		<-rpc.writeSem
		if !errors.Is(freshErr, context.DeadlineExceeded) {
			t.Fatalf("replacing pre-write failed start err = %v, want context.DeadlineExceeded", freshErr)
		}
		if gotGen := bridge.TypingStartGeneration(); gotGen <= genBefore {
			t.Fatalf("TypingStartGeneration() = %d, want > %d", gotGen, genBefore)
		}
		select {
		case <-abandonedCh:
		case <-time.After(time.Second):
			t.Fatal("replaced 17th deferred clear was not abandoned before freeing slots")
		}

		// Unblock the 16 held slots: the re-armed deferred stop for queuedTarget must still fire.
		for _, req := range firstBatch {
			reply(req.ID)
		}
		rearmedReq := recvReq(t, reqs, "re-armed deferred clear")
		if rearmedReq.Params["stop"] != true {
			t.Fatalf("re-armed clear stop = %v, want true", rearmedReq.Params["stop"])
		}
		recips, _ := rearmedReq.Params["recipients"].([]any)
		if len(recips) != 1 || recips[0] != queuedRecip {
			t.Fatalf("re-armed clear recipients = %v, want [%s]", recips, queuedRecip)
		}
		reply(rearmedReq.ID)
	})
}
