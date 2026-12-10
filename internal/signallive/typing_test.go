package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"sync"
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
		mu    sync.Mutex
		calls int
	)
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		if method != "sendTyping" || params["stop"] != true {
			return nil, errors.New("unexpected RPC")
		}
		select {
		case <-time.After(60 * time.Millisecond):
			mu.Lock()
			calls++
			mu.Unlock()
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
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("parallel ClearTyping errs = %v, want both nil", errs)
	}
	if calls != 2 {
		t.Fatalf("parallel calls = %d, want 2", calls)
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancelShort()
	if err := bridge.ClearTyping(shortCtx, "signal:+15551234567"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short-deadline ClearTyping err = %v, want context.DeadlineExceeded", err)
	}
}
