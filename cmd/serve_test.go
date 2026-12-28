package cmd

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	_ "modernc.org/sqlite"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/googlecookies"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func TestInitializeWhatsAppForServeSkipsSupervisorOnInitializationError(t *testing.T) {
	var logs bytes.Buffer
	logger := zerolog.New(&logs)
	initErr := errors.New("unable to open WhatsApp database")

	whatsappBridge, initialized := initializeWhatsAppForServe(logger, func() (*whatsapplive.Bridge, error) {
		return nil, initErr
	})

	if initialized {
		t.Fatal("expected WhatsApp supervisor wiring to be skipped")
	}
	if whatsappBridge != nil {
		t.Fatal("expected no WhatsApp bridge after initialization failure")
	}
	logOutput := logs.String()
	if !strings.Contains(logOutput, "WhatsApp live bridge unavailable") || !strings.Contains(logOutput, initErr.Error()) {
		t.Fatalf("warning log = %q, want unavailable message and initialization error", logOutput)
	}
}

func TestRunServeRefusesHeldInstanceLockBeforeOpeningStores(t *testing.T) {
	// Keep the HTTP daemon shapes from blocking if the lock check regresses.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		args      []string
		v2Primary bool
		omitStore bool
	}{
		{"web", []string{"--web"}, false, false},
		{"sse", []string{"--mcp-sse"}, false, false},
		{"standalone stdio", []string{"--mcp-stdio", "--transports"}, false, false},
		{"web without transports", []string{"--web", "--no-transports"}, false, false},
		{"v2 primary held lock before runtime check", []string{"--web"}, true, false},
		{"v2 primary held lock with missing store", []string{"--web"}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			setClientModeTestEnv(t, dataDir)
			t.Setenv("OPENMESSAGES_HOST", "127.0.0.1")
			t.Setenv("OPENMESSAGES_PORT", port)
			t.Setenv("OPENMESSAGES_V2_INGEST", "1")
			if tt.v2Primary {
				t.Setenv("OPENMESSAGES_V2_SEND", "1")
				t.Setenv("OPENMESSAGES_V2_PRIMARY", "1")
			}
			v2Dir := filepath.Join(dataDir, "v2")
			storePath := filepath.Join(v2Dir, "store.sqlite3")
			if !tt.omitStore {
				if err := os.MkdirAll(v2Dir, 0o700); err != nil {
					t.Fatal(err)
				}
				store, err := sqlite.Open(storePath)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				// Undo the v13 edit-window/migrated-status, v12 caption-echo, and
				// v11 index migrations so this store can be upgraded from v10.
				database, err := sql.Open("sqlite", storePath)
				if err != nil {
					t.Fatal(err)
				}
				_, err = database.Exec(`
					ALTER TABLE outbox DROP COLUMN confirmed_at_ms;
					ALTER TABLE messages DROP COLUMN legacy_send_status;
					DROP INDEX outbox_caption_remote_idx;
					ALTER TABLE outbox DROP COLUMN caption_remote_id;
					DROP INDEX messages_account_direction_time_idx;
					DROP INDEX messages_time_idx;
					DROP INDEX outbox_local_message_idx;
					DELETE FROM schema_migrations WHERE version > 10;
					PRAGMA user_version = 10;
				`)
				if err := errors.Join(err, database.Close()); err != nil {
					t.Fatal(err)
				}
			}

			lock, err := acquireInstanceLock(filepath.Join(dataDir, instanceLockName), instanceLockRecord{
				PID: os.Getpid(), Process: "test daemon",
			})
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()

			if err := RunServe(zerolog.Nop(), tt.args...); !errors.Is(err, errInstanceLockHeld) {
				t.Errorf("RunServe(%v) = %v, want held instance lock", tt.args, err)
			}
			if _, err := os.Stat(filepath.Join(dataDir, "messages.db")); !os.IsNotExist(err) {
				t.Errorf("refused startup touched the legacy store (stat error: %v)", err)
			}
			if !tt.omitStore {
				if got := ledgerVersionCount(t, storePath); got != 10 {
					t.Errorf("migration ledger has %d rows after refusal, want 10", got)
				}
			} else if _, err := os.Stat(storePath); !os.IsNotExist(err) {
				t.Errorf("refused startup created missing v2 store (stat error: %v)", err)
			}
		})
	}
}

func TestAcquireInstanceLockRejectsSymlinkAndSecuresDataDir(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(target, []byte("precious data"), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dataDir, instanceLockName)
	if err := os.Symlink(target, lockPath); err != nil {
		t.Fatal(err)
	}

	setClientModeTestEnv(t, dataDir)
	t.Setenv("OPENMESSAGES_HOST", "127.0.0.1")
	t.Setenv("OPENMESSAGES_PORT", "0")
	if err := RunServe(zerolog.Nop(), "--web"); err == nil {
		t.Fatal("RunServe() succeeded through symlinked instance.lock, want error")
	}
	gotTarget, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read victim file: %v", err)
	}
	if string(gotTarget) != "precious data" {
		t.Fatalf("symlink target was modified: %q", string(gotTarget))
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		t.Fatalf("stat dataDir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dataDir perm = %#o, want 0700", perm)
	}
}

func TestRunServeV2PrimaryFailsFast(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		send          string
		ingest        string
		errorContains string
	}{
		{
			name:          "demo mode",
			args:          []string{"--demo", "--mcp-stdio"},
			errorContains: "OPENMESSAGES_V2_PRIMARY is not available in demo mode",
		},
		{
			name:          "explicit send conflict",
			args:          []string{"--mcp-stdio"},
			send:          "0",
			errorContains: "OPENMESSAGES_V2_PRIMARY requires v2 send and ingest",
		},
		{
			name:          "explicit ingest conflict",
			args:          []string{"--mcp-stdio"},
			ingest:        "0",
			errorContains: "OPENMESSAGES_V2_PRIMARY requires v2 send and ingest",
		},
		{
			name:          "migrated store absent",
			args:          []string{"--mcp-stdio"},
			errorContains: "run: openmessage migrate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
			t.Setenv("OPENMESSAGES_DEMO", "0")
			t.Setenv("OPENMESSAGES_V2_PRIMARY", "1")
			t.Setenv("OPENMESSAGES_V2_SEND", tt.send)
			t.Setenv("OPENMESSAGES_V2_INGEST", tt.ingest)
			t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")
			t.Setenv("OPENMESSAGES_MACOS_NOTIFICATIONS", "0")
			t.Setenv("OPENMESSAGE_TELEMETRY", "0")
			// Keep the client shape's daemon probe hermetic: never reach a
			// real daemon that may be running on the test machine.
			t.Setenv("OPENMESSAGES_PORT", "0")

			err := RunServe(zerolog.Nop(), tt.args...)
			if err == nil {
				t.Fatal("RunServe() succeeded, want startup error")
			}
			if !strings.Contains(err.Error(), tt.errorContains) {
				t.Fatalf("RunServe() error = %q, want %q", err, tt.errorContains)
			}
			if tt.name == "migrated store absent" {
				wantPath := filepath.Join(dataDir, "v2", "store.sqlite3")
				if !strings.Contains(err.Error(), wantPath) {
					t.Fatalf("RunServe() error = %q, want store path %q", err, wantPath)
				}
				if _, statErr := os.Stat(filepath.Join(dataDir, "v2")); !os.IsNotExist(statErr) {
					t.Fatalf("absent-store refusal created v2 state: %v", statErr)
				}
				if _, statErr := os.Stat(filepath.Join(dataDir, "messages.db")); !os.IsNotExist(statErr) {
					t.Fatalf("absent-store refusal touched the legacy store: %v", statErr)
				}
			}
		})
	}
}

func TestRunServeV2PrimaryRejectsCorruptPresentStoreWithoutFallback(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		errorContains  string
		wantNoLegacyDB bool
	}{
		// Daemon shape (explicit transports): the full v2 stack refuses.
		{name: "daemon shape", args: []string{"--mcp-stdio", "--transports"}, errorContains: "init v2 stack"},
		// MCP client shape: the read-store attach refuses before app init,
		// so the refusal leaves no legacy store behind either.
		{name: "client shape", args: []string{"--mcp-stdio"}, errorContains: "open v2 read store", wantNoLegacyDB: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			v2Dir := filepath.Join(dataDir, "v2")
			if err := os.MkdirAll(v2Dir, 0o700); err != nil {
				t.Fatalf("create v2 dir: %v", err)
			}
			storePath := filepath.Join(v2Dir, "store.sqlite3")
			corrupt := []byte("not a sqlite database")
			if err := os.WriteFile(storePath, corrupt, 0o600); err != nil {
				t.Fatalf("write corrupt store: %v", err)
			}
			t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
			t.Setenv("OPENMESSAGES_DEMO", "0")
			t.Setenv("OPENMESSAGES_V2_PRIMARY", "1")
			t.Setenv("OPENMESSAGES_V2_SEND", "")
			t.Setenv("OPENMESSAGES_V2_INGEST", "")
			t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")
			t.Setenv("OPENMESSAGES_MACOS_NOTIFICATIONS", "0")
			t.Setenv("OPENMESSAGE_TELEMETRY", "0")
			// Keep the client shape's daemon probe hermetic: never reach a
			// real daemon that may be running on the test machine.
			t.Setenv("OPENMESSAGES_PORT", "0")

			err := RunServe(zerolog.Nop(), tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.errorContains) {
				t.Fatalf("RunServe() error = %v, want corrupt v2 store startup failure containing %q", err, tt.errorContains)
			}
			got, readErr := os.ReadFile(storePath)
			if readErr != nil {
				t.Fatalf("read corrupt sentinel: %v", readErr)
			}
			if !bytes.Equal(got, corrupt) {
				t.Fatalf("corrupt v2 store was replaced: got %q, want %q", got, corrupt)
			}
			if _, statErr := os.Stat(filepath.Join(v2Dir, "blobs")); !os.IsNotExist(statErr) {
				t.Fatalf("corrupt-store refusal continued into v2 blob setup: %v", statErr)
			}
			if tt.wantNoLegacyDB {
				if _, statErr := os.Stat(filepath.Join(dataDir, "messages.db")); !os.IsNotExist(statErr) {
					t.Fatalf("corrupt-store refusal touched the legacy store: %v", statErr)
				}
			}
		})
	}
}

func TestHTTPServerSurvivesIndependently(t *testing.T) {
	// Mirrors the RunServe architecture: HTTP server in a goroutine
	// stays alive even when the "main" blocking call returns.

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go http.Serve(ln, mux)

	// Simulate MCP stdio returning immediately (like EOF from /dev/null)
	done := make(chan struct{})
	go func() {
		// This returns instantly, simulating ServeStdio on closed stdin
		close(done)
	}()
	<-done

	// HTTP server should still be alive after "MCP" exits
	time.Sleep(50 * time.Millisecond)

	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatalf("HTTP server not responding after MCP exit: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("got %q, want %q", body, "ok")
	}
}

func TestMCPHTTPHandlerServesCodexAndClaudeTransports(t *testing.T) {
	mcpSrv := mcpserver.NewMCPServer("test-openmessage", "test", mcpserver.WithToolCapabilities(true))
	srv := httptest.NewServer(newMCPHTTPHandler(mcpSrv, "http://example.test"))
	defer srv.Close()

	initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	resp, err := http.Post(srv.URL+"/mcp", "application/json", bytes.NewReader(initBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("streamable HTTP /mcp status = %d, want 200", resp.StatusCode)
	}

	req, _ := http.NewRequest("GET", srv.URL+"/mcp/sse", nil)
	resp2, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("SSE /mcp/sse status = %d, want 200", resp2.StatusCode)
	}
	if ct := resp2.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE content-type = %q, want text/event-stream", ct)
	}
}

func TestMacOSNotificationsEnabled(t *testing.T) {
	originalGOOS := runtimeGOOS
	t.Cleanup(func() {
		runtimeGOOS = originalGOOS
	})

	t.Run("defaults on for interactive darwin", func(t *testing.T) {
		runtimeGOOS = func() string { return "darwin" }
		t.Setenv("OPENMESSAGES_MACOS_NOTIFICATIONS", "")
		if !macOSNotificationsEnabled(true) {
			t.Fatal("expected notifications enabled for interactive macOS serve")
		}
	})

	t.Run("defaults off for stdio launches", func(t *testing.T) {
		runtimeGOOS = func() string { return "darwin" }
		t.Setenv("OPENMESSAGES_MACOS_NOTIFICATIONS", "")
		if macOSNotificationsEnabled(false) {
			t.Fatal("expected notifications disabled for non-interactive launch")
		}
	})

	t.Run("env can force on outside darwin", func(t *testing.T) {
		runtimeGOOS = func() string { return "linux" }
		t.Setenv("OPENMESSAGES_MACOS_NOTIFICATIONS", "true")
		if !macOSNotificationsEnabled(false) {
			t.Fatal("expected env override to force notifications on")
		}
	})

	t.Run("env can force off on darwin", func(t *testing.T) {
		runtimeGOOS = func() string { return "darwin" }
		t.Setenv("OPENMESSAGES_MACOS_NOTIFICATIONS", "0")
		if macOSNotificationsEnabled(true) {
			t.Fatal("expected env override to disable notifications")
		}
	})
}

func newIncomingMessageApp(t *testing.T, path string, logger zerolog.Logger) *app.App {
	t.Helper()
	store, err := db.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &app.App{Store: store, Logger: logger}
}

func recordIncomingDisplays(a *app.App) *atomic.Int32 {
	var displays atomic.Int32
	notifier := configureIncomingMessages(a, true, "", "Max Ghenis", false, nil)
	notifier.SetCommandRunner(func(string, ...string) error {
		displays.Add(1)
		return nil
	})
	return &displays
}

func TestServeIncomingMessageTabs(t *testing.T) {
	a := newIncomingMessageApp(t, ":memory:", zerolog.Nop())
	configureIncomingMessages(a, false, "", "Max Ghenis", false, nil)
	custom, err := a.Store.CreateTab("Work")
	if err != nil {
		t.Fatal(err)
	}
	// A delivery to one thread must leave every other archived thread alone.
	mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: "bystander"})
	if err := a.Store.SetConversationTab("bystander", db.TabArchive); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tab, mode string
		body            string
		mention         bool
		wantTab         string
		wantChanges     int
	}{
		{"archived", db.TabArchive, db.NotificationModeAll, "Hello", false, db.TabInbox, 1},
		{"muted", db.TabArchive, db.NotificationModeMuted, "Hi Max", true, db.TabArchive, 0},
		{"no mention", db.TabArchive, db.NotificationModeMentions, "Hello", false, db.TabArchive, 0},
		{"mentioned", db.TabArchive, db.NotificationModeMentions, "Hello", true, db.TabInbox, 1},
		{"by name", db.TabArchive, db.NotificationModeMentions, "Hi Max", false, db.TabInbox, 1},
		{"custom", custom.TabID, db.NotificationModeAll, "Hello", false, custom.TabID, 0},
		{"recent", db.TabInbox, db.NotificationModeAll, "Hello", false, db.TabInbox, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: tc.name, NotificationMode: tc.mode})
			if err := a.Store.SetConversationTab(tc.name, tc.tab); err != nil {
				t.Fatal(err)
			}
			changes := 0
			a.OnConversationsChange = func() { changes++ }
			a.OnIncomingMessage(&db.Message{
				ConversationID: tc.name, MessageID: "msg-" + tc.name,
				Body: tc.body, MentionsMe: tc.mention, TimestampMS: time.Now().UnixMilli(),
			})
			got, err := a.Store.GetConversation(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if got.Tab != tc.wantTab || changes != tc.wantChanges {
				t.Fatalf("tab = %q, changes = %d, want %q and %d", got.Tab, changes, tc.wantTab, tc.wantChanges)
			}
			other, err := a.Store.GetConversation("bystander")
			if err != nil {
				t.Fatal(err)
			}
			if other.Tab != db.TabArchive {
				t.Fatalf("delivery to %q moved an unrelated archived thread to %q", tc.name, other.Tab)
			}
		})
	}
}

func TestServeIncomingMessageDisplays(t *testing.T) {
	a := newIncomingMessageApp(t, ":memory:", zerolog.Nop())
	displays := recordIncomingDisplays(a)
	mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: "c1"})
	if err := a.Store.SetConversationTab("c1", db.TabArchive); err != nil {
		t.Fatal(err)
	}
	custom, err := a.Store.CreateTab("Work")
	if err != nil {
		t.Fatal(err)
	}
	mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: "c2"})
	if err := a.Store.SetConversationTab("c2", custom.TabID); err != nil {
		t.Fatal(err)
	}
	msg := &db.Message{ConversationID: "c1", MessageID: "incoming", Body: "hello"}
	// c1 is in Recent after the first delivery, and c2 stays in its own tab.
	// Neither moves, and both still display.
	inRecent := &db.Message{ConversationID: "c1", MessageID: "incoming-recent", Body: "again"}
	inCustom := &db.Message{ConversationID: "c2", MessageID: "incoming-custom", Body: "hi"}
	synctest.Test(t, func(t *testing.T) {
		for i, delivery := range []*db.Message{msg, inRecent, inCustom} {
			a.OnIncomingMessage(delivery)
			synctest.Wait()
			if got := displays.Load(); got != int32(i+1) {
				t.Fatalf("after accepted delivery %q, displays = %d, want %d", delivery.MessageID, got, i+1)
			}
		}
		a.OnIncomingMessage(msg)
		a.OnIncomingMessage(inRecent)
		a.OnIncomingMessage(&db.Message{ConversationID: "c1", MessageID: "outgoing", IsFromMe: true})
	})
	if got := displays.Load(); got != 3 {
		t.Fatalf("display count after duplicate and rejected deliveries = %d, want 3", got)
	}
	if got, err := a.Store.GetConversation("c1"); err != nil || got.Tab != db.TabInbox {
		t.Fatalf("expected reopened conversation, got %+v, err = %v", got, err)
	}
}

func TestServeGoogleIncomingMessageRearchive(t *testing.T) {
	a := newIncomingMessageApp(t, ":memory:", zerolog.Nop())
	configureIncomingMessages(a, false, "", "Max Ghenis", false, nil)
	mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: v2StackHistoryThread})
	handler := a.BeginGoogleGeneration(nil).Handler
	now := time.Now().UnixMilli()
	// A prior backfill and an old timestamp alone do not suppress a live Google notification.
	delayed := now - time.Hour.Milliseconds()
	mustUpsertMsg(t, a.Store, &db.Message{
		ConversationID: v2StackHistoryThread, MessageID: "delayed", Body: "hello", TimestampMS: delayed,
	})
	for _, tc := range []struct {
		id          string
		sentMS      int64
		old, fromMe bool
		wantTab     string
	}{
		{"old", now, true, false, db.TabArchive},
		{"outgoing", now, false, true, db.TabArchive},
		{"first", now, false, false, db.TabInbox},
		{"first", now, false, false, db.TabArchive},
		{"second", now, false, false, db.TabInbox},
		{"delayed", delayed, false, false, db.TabInbox},
	} {
		if err := a.Store.SetConversationTab(v2StackHistoryThread, db.TabArchive); err != nil {
			t.Fatal(err)
		}
		msg := v2StackHistoryMessage(tc.id, "hello", tc.sentMS)
		msg.SenderParticipant.IsMe = tc.fromMe
		handler.Handle(&libgm.WrappedMessage{Message: msg, IsOld: tc.old})
		if stored, err := a.Store.GetMessageByID(tc.id); err != nil || stored == nil || stored.IsFromMe != tc.fromMe {
			t.Fatalf("after %q, stored message = %+v, err = %v", tc.id, stored, err)
		}
		if got, err := a.Store.GetConversation(v2StackHistoryThread); err != nil || got.Tab != tc.wantTab {
			t.Fatalf("after %q, conversation = %+v, err = %v, want tab %q", tc.id, got, err, tc.wantTab)
		}
	}
}

func TestServeUnarchiveFailureKeepsIncomingMessage(t *testing.T) {
	var logs bytes.Buffer
	path := filepath.Join(t.TempDir(), "messages.db")
	a := newIncomingMessageApp(t, path, zerolog.New(&logs))
	displays := recordIncomingDisplays(a)
	mustUpsertConv(t, a.Store, &db.Conversation{ConversationID: v2StackHistoryThread})
	if err := a.Store.SetConversationTab(v2StackHistoryThread, db.TabArchive); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER fail_tab BEFORE UPDATE OF tab ON conversations
		BEGIN SELECT RAISE(ABORT, 'injected tab failure'); END`); err != nil {
		t.Fatal(err)
	}

	changes := 0
	a.OnConversationsChange = func() { changes++ }
	msg := v2StackHistoryMessage("m1", "hello", time.Now().UnixMilli())
	synctest.Test(t, func(t *testing.T) {
		a.BeginGoogleGeneration(nil).Handler.Handle(&libgm.WrappedMessage{Message: msg})
	})

	if got := displays.Load(); got != 1 {
		t.Fatalf("accepted delivery with failed tab update displayed %d times, want 1", got)
	}
	if stored, err := a.Store.GetMessageByID("m1"); err != nil || stored == nil || stored.Body != "hello" {
		t.Fatalf("stored message = %+v, err = %v", stored, err)
	}
	if got, err := a.Store.GetConversation(v2StackHistoryThread); err != nil || got.Tab != db.TabArchive {
		t.Fatalf("expected conversation to stay archived, got %+v, err = %v", got, err)
	}
	if changes != 1 || !strings.Contains(logs.String(), "injected tab failure") {
		t.Fatalf("want only the ordinary message event and a logged tab failure, got %d changes, logs %s", changes, logs.String())
	}
}

func TestIMessageSyncSupported(t *testing.T) {
	originalGOOS := runtimeGOOS
	t.Cleanup(func() {
		runtimeGOOS = originalGOOS
	})

	runtimeGOOS = func() string { return "darwin" }
	if !iMessageSyncSupported() {
		t.Fatal("expected iMessage sync to be supported on darwin")
	}

	runtimeGOOS = func() string { return "windows" }
	if iMessageSyncSupported() {
		t.Fatal("expected iMessage sync to be unsupported on windows")
	}
}

func TestRefreshGoogleSessionCookiesSkipsWhenUnconfigured(t *testing.T) {
	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", "")
	// Point the native refresh at an empty profile dir so NativeSupported()
	// is false regardless of whether the CI host has a real Chrome profile;
	// this test asserts the no-script, no-native path is a clean no-op.
	t.Setenv("OPENMESSAGE_CHROME_PROFILE", t.TempDir())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := refreshGoogleSessionCookies(ctx, ""); err != nil {
		t.Fatalf("refreshGoogleSessionCookies(): %v", err)
	}
}

func TestCanRefreshGoogleCookies(t *testing.T) {
	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", "")
	emptyProfile := t.TempDir()
	t.Setenv("OPENMESSAGE_CHROME_PROFILE", emptyProfile)
	if canRefreshGoogleCookies() {
		t.Fatal("canRefreshGoogleCookies() = true with no script and empty Chrome profile, want false")
	}

	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if err := os.WriteFile(filepath.Join(emptyProfile, "Cookies"), []byte{}, 0o600); err != nil {
			t.Fatal(err)
		}
		if !canRefreshGoogleCookies() {
			t.Fatal("canRefreshGoogleCookies() = false when Chrome Cookies DB is present")
		}
	}

	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", "/tmp/some-refresh-script")
	if !canRefreshGoogleCookies() {
		t.Fatal("canRefreshGoogleCookies() = false when OPENMESSAGE_COOKIE_REFRESH_SCRIPT is set")
	}
}

func TestRefreshGoogleSessionCookiesNativePath(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native peanuts fallback without keychain prompt is linux-specific")
	}
	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", "")
	t.Setenv("PATH", t.TempDir())

	profile := filepath.Join(t.TempDir(), "Default")
	if err := os.MkdirAll(filepath.Join(profile, "Network"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(profile, "Network", "Cookies"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`create table cookies (host_key text, name text, encrypted_value blob, value text)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	key := googlecookies.DeriveKey([]byte("peanuts"), 1)
	block, err := aes.NewCipher(key)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	for _, name := range []string{"SID", "HSID", "SSID", "APISID", "SAPISID"} {
		h := sha256.Sum256([]byte(".google.com"))
		plain := append(h[:], []byte("native-"+name)...)
		padLen := aes.BlockSize - len(plain)%aes.BlockSize
		for i := 0; i < padLen; i++ {
			plain = append(plain, byte(padLen))
		}
		ct := make([]byte, len(plain))
		cipher.NewCBCEncrypter(block, []byte("                ")).CryptBlocks(ct, plain)
		if _, err := db.Exec(`insert into cookies (host_key, name, encrypted_value, value) values ('.google.com', ?, ?, '')`, name, append([]byte("v10"), ct...)); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()

	t.Setenv("OPENMESSAGE_CHROME_PROFILE", profile)
	sessionPath := filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(sessionPath, []byte(`{"auth_data":{"cookies":{"SID":"old"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := refreshGoogleSessionCookies(context.Background(), sessionPath); err != nil {
		t.Fatalf("refreshGoogleSessionCookies(native): %v", err)
	}
	raw, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"SID":"native-SID"`) {
		t.Fatalf("native refresh did not update session.json: %s", raw)
	}
}

func TestRefreshGoogleSessionCookiesUsesEnvScript(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "refresh.sh")
	argsPath := filepath.Join(dir, "args")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' \"$*\" > \"$ARGS_PATH\"\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", script)
	t.Setenv("ARGS_PATH", argsPath)

	// Generous deadline: the script is trivial, but a 1s budget flakes under
	// heavy CI load (fork+exec of /bin/sh can slip past it), surfacing as a
	// spurious "timed out" failure.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := refreshGoogleSessionCookies(ctx, ""); err != nil {
		t.Fatalf("refreshGoogleSessionCookies(): %v", err)
	}

	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	if got := strings.TrimSpace(string(args)); got != "--quiet --no-backup" {
		t.Fatalf("args = %q, want %q", got, "--quiet --no-backup")
	}
}

func TestRefreshGoogleSessionCookiesPropagatesSessionPathToScript(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "refresh.sh")
	envOut := filepath.Join(dir, "session-env")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' \"$OPENMESSAGE_SESSION_PATH\" > \"$ENV_OUT\"\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", script)
	t.Setenv("OPENMESSAGE_SESSION_PATH", "")
	t.Setenv("ENV_OUT", envOut)

	wantSession := filepath.Join(dir, "custom", "session.json")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := refreshGoogleSessionCookies(ctx, wantSession); err != nil {
		t.Fatalf("refreshGoogleSessionCookies(): %v", err)
	}
	got, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read envOut: %v", err)
	}
	if string(got) != wantSession {
		t.Fatalf("OPENMESSAGE_SESSION_PATH = %q, want %q", string(got), wantSession)
	}

	// Even when OPENMESSAGE_SESSION_PATH is inherited in the daemon's env,
	// the active daemon's sessionPath must win so the script updates the live file.
	t.Setenv("OPENMESSAGE_SESSION_PATH", filepath.Join(dir, "stale-inherited", "session.json"))
	if err := refreshGoogleSessionCookies(ctx, wantSession); err != nil {
		t.Fatalf("refreshGoogleSessionCookies(inherited env): %v", err)
	}
	got, err = os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read envOut after inherited override: %v", err)
	}
	if string(got) != wantSession {
		t.Fatalf("OPENMESSAGE_SESSION_PATH = %q, want daemon active path %q", string(got), wantSession)
	}
}

func TestRefreshGoogleSessionCookiesDistinguishesCancelFromTimeout(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "sleep.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 10\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", script)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	err := refreshGoogleSessionCookies(ctx, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Fatalf("canceled err misreported as timeout: %v", err)
	}
}

func TestRefreshGoogleSessionCookiesDeadlineAndWaitDelay(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "grandchild-pipe.sh")
	// Spawn a background sleep that inherits stdout/stderr; WaitDelay must close
	// pipes promptly once ctx expires instead of blocking 30s.
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30 &\nwait\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", script)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := refreshGoogleSessionCookies(ctx, "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("deadline err = %v, want timed out message", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("refreshGoogleSessionCookies took %v on pipe-holding grandchild, WaitDelay failed", elapsed)
	}
}

func TestPlainServeAnswersMCPOnAPipe(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	// Node, which runs several MCP clients, gives a child a socket.
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	socket, peer := os.NewFile(uintptr(pair[0]), "socket"), os.NewFile(uintptr(pair[1]), "peer")
	defer socket.Close()
	defer peer.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	for _, tc := range []struct {
		name  string
		args  []string
		stdin *os.File
		stdio bool
	}{
		{"pipe", nil, reader, true},
		{"socket", nil, socket, true},
		{"no input", nil, null, false},
		{"the Mac app", []string{"--web"}, reader, false},
		{"MCP over HTTP only", []string{"--mcp-sse"}, reader, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := parseServeOptions(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			web := opts.web
			opts.answerPipedStdin(tc.stdin)
			if opts.mcpStdio != tc.stdio || opts.web != web {
				t.Fatalf("options = %+v, want mcpStdio %v and web %v", opts, tc.stdio, web)
			}
		})
	}
}

func TestParseServeOptions(t *testing.T) {
	t.Run("defaults to web only", func(t *testing.T) {
		opts, err := parseServeOptions(nil)
		if err != nil {
			t.Fatalf("parseServeOptions(): %v", err)
		}
		if opts.demo {
			t.Fatal("expected demo=false by default")
		}
		if !opts.web || opts.mcpSSE || opts.mcpStdio {
			t.Fatalf("unexpected default serve options: %+v", opts)
		}
	})

	t.Run("MCP SSE flag enables MCP SSE only", func(t *testing.T) {
		opts, err := parseServeOptions([]string{"--mcp-sse"})
		if err != nil {
			t.Fatalf("parseServeOptions(): %v", err)
		}
		if opts.web || !opts.mcpSSE || opts.mcpStdio {
			t.Fatalf("unexpected serve options: %+v", opts)
		}
	})

	t.Run("web and MCP SSE can be enabled together", func(t *testing.T) {
		opts, err := parseServeOptions([]string{"--web", "--mcp-sse"})
		if err != nil {
			t.Fatalf("parseServeOptions(): %v", err)
		}
		if !opts.web || !opts.mcpSSE || opts.mcpStdio {
			t.Fatalf("unexpected serve options: %+v", opts)
		}
	})

	t.Run("accepts explicit transport flags", func(t *testing.T) {
		opts, err := parseServeOptions([]string{"--demo", "--no-web", "--no-mcp-sse", "--mcp-stdio"})
		if err != nil {
			t.Fatalf("parseServeOptions(): %v", err)
		}
		if !opts.demo || opts.web || opts.mcpSSE || !opts.mcpStdio {
			t.Fatalf("unexpected serve options: %+v", opts)
		}
	})

	t.Run("transport flags switch serve into explicit mode", func(t *testing.T) {
		opts, err := parseServeOptions([]string{"--mcp-stdio"})
		if err != nil {
			t.Fatalf("parseServeOptions(): %v", err)
		}
		if opts.web || opts.mcpSSE || !opts.mcpStdio {
			t.Fatalf("unexpected serve options: %+v", opts)
		}
	})

	t.Run("rejects empty transport set", func(t *testing.T) {
		if _, err := parseServeOptions([]string{"--no-web", "--no-mcp-sse"}); err == nil {
			t.Fatal("expected error when every transport is disabled")
		}
	})

	t.Run("rejects unknown flags and removed aliases", func(t *testing.T) {
		if _, err := parseServeOptions([]string{"--mock"}); err == nil {
			t.Fatal("expected error for removed serve alias")
		}
		if _, err := parseServeOptions([]string{"--wat"}); err == nil {
			t.Fatal("expected error for unknown serve option")
		}
	})
}

func TestConfigureServeEnvRestoresPreviousValue(t *testing.T) {
	original, hadOriginal := os.LookupEnv("OPENMESSAGES_DEMO")
	t.Cleanup(func() {
		if hadOriginal {
			_ = os.Setenv("OPENMESSAGES_DEMO", original)
			return
		}
		_ = os.Unsetenv("OPENMESSAGES_DEMO")
	})

	_ = os.Unsetenv("OPENMESSAGES_DEMO")
	restore := configureServeEnv(serveOptions{demo: true})
	if got := os.Getenv("OPENMESSAGES_DEMO"); got != "1" {
		t.Fatalf("OPENMESSAGES_DEMO=%q, want 1", got)
	}
	restore()
	if _, ok := os.LookupEnv("OPENMESSAGES_DEMO"); ok {
		t.Fatal("expected OPENMESSAGES_DEMO to be unset after restore")
	}

	_ = os.Setenv("OPENMESSAGES_DEMO", "existing")
	restore = configureServeEnv(serveOptions{demo: true})
	if got := os.Getenv("OPENMESSAGES_DEMO"); got != "1" {
		t.Fatalf("OPENMESSAGES_DEMO=%q, want 1 during demo", got)
	}
	restore()
	if got := os.Getenv("OPENMESSAGES_DEMO"); got != "existing" {
		t.Fatalf("OPENMESSAGES_DEMO=%q, want existing after restore", got)
	}
}

func TestProactiveGoogleCookieProfile(t *testing.T) {
	originalGOOS := runtimeGOOS
	t.Cleanup(func() { runtimeGOOS = originalGOOS })
	for _, tt := range []struct {
		name, platform, enabled, profile, script string
		native                                   bool
		want                                     string
	}{
		{name: "Linux", platform: "linux", enabled: "1", profile: " /profile ", native: true, want: "/profile"},
		{name: "macOS", platform: "darwin", enabled: "1", profile: "/profile", native: true},
		{name: "Windows", platform: "windows", enabled: "1", profile: "/profile", native: true},
		{name: "off", platform: "linux", profile: "/profile", native: true},
		{name: "no profile", platform: "linux", enabled: "1", native: true},
		{name: "unreadable profile", platform: "linux", enabled: "1", profile: "/profile"},
		{name: "custom script", platform: "linux", enabled: "1", profile: "/profile", script: "/refresh", native: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runtimeGOOS = func() string { return tt.platform }
			t.Setenv("OPENMESSAGE_GOOGLE_PROACTIVE_COOKIE_REFRESH", tt.enabled)
			t.Setenv("OPENMESSAGE_CHROME_PROFILE", tt.profile)
			t.Setenv("OPENMESSAGE_COOKIE_REFRESH_SCRIPT", tt.script)
			if got := proactiveGoogleCookieProfile(zerolog.Nop(), func() bool { return tt.native }); got != tt.want {
				t.Errorf("profile = %q, want %q", got, tt.want)
			}
		})
	}
}
