package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/pblite"
	"google.golang.org/protobuf/proto"
)

func TestNewDemoUsesIsolatedTempDataDir(t *testing.T) {
	realDataDir := filepath.Join(t.TempDir(), "real-data")
	if err := os.MkdirAll(realDataDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(): %v", err)
	}

	t.Setenv("OPENMESSAGES_DATA_DIR", realDataDir)
	t.Setenv("OPENMESSAGES_DEMO", "1")

	a, err := New(zerolog.Nop())
	if err != nil {
		t.Fatalf("New(): %v", err)
	}

	if a.DataDir == realDataDir {
		t.Fatalf("DataDir = %q, want isolated temp dir", a.DataDir)
	}
	if a.tempDataDir == "" {
		t.Fatal("expected tempDataDir to be set in demo mode")
	}
	if filepath.Dir(a.SessionPath) != a.DataDir {
		t.Fatalf("SessionPath dir = %q, want %q", filepath.Dir(a.SessionPath), a.DataDir)
	}
	if filepath.Dir(a.WhatsAppSessionPath) != a.DataDir {
		t.Fatalf("WhatsAppSessionPath dir = %q, want %q", filepath.Dir(a.WhatsAppSessionPath), a.DataDir)
	}
	if _, err := os.Stat(filepath.Join(a.DataDir, "messages.db")); err != nil {
		t.Fatalf("expected demo db to exist: %v", err)
	}
	if count, err := a.Store.ConversationCount(""); err != nil {
		t.Fatalf("ConversationCount(): %v", err)
	} else if count == 0 {
		t.Fatal("expected seeded demo conversations")
	}
	if entries, err := os.ReadDir(realDataDir); err != nil {
		t.Fatalf("ReadDir(realDataDir): %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("real data dir should stay untouched, found %d entries", len(entries))
	}

	demoDir := a.DataDir
	a.Close()

	if _, err := os.Stat(demoDir); !os.IsNotExist(err) {
		t.Fatalf("expected demo dir cleanup, stat err = %v", err)
	}
}

func TestNewEnforcesPrivateDataModes(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(): %v", err)
	}
	if err := os.Chmod(dataDir, 0o755); err != nil {
		t.Fatalf("Chmod(data dir): %v", err)
	}

	for _, name := range []string{"messages.db", "session.json", "whatsapp-session.db"} {
		path := filepath.Join(dataDir, name)
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("Chmod(%s): %v", name, err)
		}
	}

	t.Setenv("OPENMESSAGES_DATA_DIR", dataDir)
	t.Setenv("OPENMESSAGES_DEMO", "0")
	t.Setenv("OPENMESSAGES_APP_SANDBOX", "1")

	a, err := New(zerolog.Nop())
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	defer a.Close()

	if err := client.SaveSession(a.SessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession(): %v", err)
	}

	for _, tc := range []struct {
		path string
		want os.FileMode
	}{
		{path: dataDir, want: 0o700},
		{path: filepath.Join(dataDir, "messages.db"), want: 0o600},
		{path: a.SessionPath, want: 0o600},
		{path: a.WhatsAppSessionPath, want: 0o600},
	} {
		info, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", tc.path, err)
		}
		if got := info.Mode().Perm(); got != tc.want {
			t.Errorf("%s mode = %04o, want %04o", tc.path, got, tc.want)
		}
	}
}

func TestDemoModeEnvParsing(t *testing.T) {
	t.Run("disabled when empty", func(t *testing.T) {
		t.Setenv("OPENMESSAGES_DEMO", "")
		if DemoMode() {
			t.Fatal("expected demo mode off")
		}
	})

	t.Run("enabled for truthy values", func(t *testing.T) {
		for _, value := range []string{"1", "true", "yes", "demo"} {
			t.Run(value, func(t *testing.T) {
				t.Setenv("OPENMESSAGES_DEMO", value)
				if !DemoMode() {
					t.Fatalf("expected demo mode on for %q", value)
				}
			})
		}
	})

	t.Run("disabled for explicit false values", func(t *testing.T) {
		for _, value := range []string{"0", "false", "off", "no"} {
			t.Run(value, func(t *testing.T) {
				t.Setenv("OPENMESSAGES_DEMO", value)
				if DemoMode() {
					t.Fatalf("expected demo mode off for %q", value)
				}
			})
		}
	})
}

func TestGoogleSendOutcomeRepairFlag(t *testing.T) {
	a := &App{}
	// A session file makes GooglePaired() true so NeedsRepair can surface.
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Below threshold: not yet flagged.
	a.RecordGoogleSendOutcome(false)
	a.RecordGoogleSendOutcome(false)
	if a.googleNeedsRepair.Load() {
		t.Fatal("should not flag before threshold")
	}
	// Reaching the threshold flags it.
	a.RecordGoogleSendOutcome(false)
	if !a.googleNeedsRepair.Load() {
		t.Fatalf("should flag after %d consecutive failures", googleRepairThreshold)
	}

	// Surfaces whenever paired — both the zombie (connected) and the
	// dead-credentials (disconnected) cases, since the fix is re-pair either way.
	a.Connected.Store(true)
	if !a.GoogleStatus().NeedsRepair {
		t.Fatal("connected + stuck should report needs_repair")
	}
	a.Connected.Store(false)
	if !a.GoogleStatus().NeedsRepair {
		t.Fatal("needs_repair must still surface while disconnected (auth-dead session)")
	}

	// Not surfaced when there's no session at all (the normal pairing flow).
	prev := a.SessionPath
	a.SessionPath = filepath.Join(t.TempDir(), "missing.json")
	if a.GoogleStatus().NeedsRepair {
		t.Fatal("needs_repair must not surface when unpaired")
	}
	a.SessionPath = prev

	// A single success clears it.
	a.RecordGoogleSendOutcome(true)
	if a.googleNeedsRepair.Load() || a.GoogleStatus().NeedsRepair {
		t.Fatal("a successful send must clear the repair flag")
	}

	// Counter reset by success: it takes a full threshold run to re-flag.
	a.RecordGoogleSendOutcome(false)
	if a.googleNeedsRepair.Load() {
		t.Fatal("one failure after a success must not immediately re-flag")
	}
}

// An expired cookie that the supervisor is still refreshing is
// "reconnecting", never "needs repair": the 2026-10-22 banner told the user
// to re-pair while the account only needed a cookie refresh. needs_repair
// comes back once the supervisor parks.
func TestGoogleStatusSeparatesReconnectingFromNeedsRepair(t *testing.T) {
	a := &App{}
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status := a.GoogleStatus(); status.Supervisor != nil || status.Reconnecting {
		t.Fatalf("status without a supervisor = %+v, want no supervisor block", status)
	}

	supervisor := GoogleSupervisorStatus{
		State: "repairing_credentials",
		Repair: GoogleRepairStatus{
			Attempts:    2,
			LastOutcome: "failed_retrying",
			LastError:   "refresh Google session cookies: keychain locked",
		},
	}
	a.SetGoogleSupervisorStatus(func() (GoogleSupervisorStatus, bool) { return supervisor, true })
	a.googleAuthExpired.Store(true)

	status := a.GoogleStatus()
	if status.NeedsRepair || !status.Reconnecting || !status.AuthExpired {
		t.Fatalf("repairing status = %+v, want reconnecting + auth_expired, not needs_repair", status)
	}
	if status.Supervisor == nil || status.Supervisor.Repair.LastError != supervisor.Repair.LastError {
		t.Fatalf("supervisor block = %+v, want the repair error exposed", status.Supervisor)
	}

	for _, state := range []string{"connecting", "backoff"} {
		supervisor.State = state
		if status := a.GoogleStatus(); !status.Reconnecting || status.NeedsRepair {
			t.Fatalf("%s status = %+v, want reconnecting", state, status)
		}
	}

	// A refresh that keeps failing escalates while the retries go on.
	supervisor.State = "repairing_credentials"
	supervisor.Repair.ConsecutiveFailures = GoogleRepairAttentionAfter - 1
	if status := a.GoogleStatus(); status.RepairFailing || status.NeedsRepair || !status.Reconnecting {
		t.Fatalf("status after %d failures = %+v, want still quietly reconnecting", supervisor.Repair.ConsecutiveFailures, status)
	}
	supervisor.Repair.ConsecutiveFailures = GoogleRepairAttentionAfter
	if status := a.GoogleStatus(); !status.RepairFailing || !status.NeedsRepair || status.Reconnecting {
		t.Fatalf("status after %d failures = %+v, want repair_failing + needs_repair", supervisor.Repair.ConsecutiveFailures, status)
	}
	supervisor.Repair.ConsecutiveFailures = 0

	supervisor.State = "blocked"
	supervisor.BlockReason = "repeated_failure"
	status = a.GoogleStatus()
	if !status.NeedsRepair || status.Reconnecting {
		t.Fatalf("blocked status = %+v, want needs_repair and not reconnecting", status)
	}

	supervisor.State = "online"
	supervisor.BlockReason = ""
	a.Connected.Store(true)
	if status := a.GoogleStatus(); status.NeedsRepair || status.Reconnecting {
		t.Fatalf("online status = %+v, want neither flag", status)
	}

	// The send-failure zombie still asks for a re-pair while connected.
	a.googleNeedsRepair.Store(true)
	if status := a.GoogleStatus(); !status.NeedsRepair {
		t.Fatalf("zombie status = %+v, want needs_repair", status)
	}

	// A control that has stopped reports no supervisor block.
	a.SetGoogleSupervisorStatus(func() (GoogleSupervisorStatus, bool) { return GoogleSupervisorStatus{}, false })
	if status := a.GoogleStatus(); status.Supervisor != nil {
		t.Fatalf("stopped control status = %+v, want no supervisor block", status)
	}
}

func TestGooglePhoneRespondingStatus(t *testing.T) {
	a := &App{}
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !a.GoogleStatus().PhoneResponding {
		t.Fatal("unknown phone responding state should default to true")
	}
	a.RecordGooglePhoneResponding(false)
	if a.GoogleStatus().PhoneResponding {
		t.Fatal("PhoneNotResponding should surface in GoogleStatus")
	}
	a.RecordGooglePhoneResponding(true)
	if !a.GoogleStatus().PhoneResponding {
		t.Fatal("PhoneRespondingAgain should clear the offline state")
	}
}

func TestGoogleRepairsPacedStatus(t *testing.T) {
	a := &App{}
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Client mode and demo installs never build a repairer; they must report 0
	// rather than panic on the missing counter.
	if got := a.GoogleStatus().RepairsPaced; got != 0 {
		t.Fatalf("RepairsPaced without a counter = %d, want 0", got)
	}

	var paced uint64
	a.SetGoogleRepairPaceCounter(func() uint64 { return paced })
	if got := a.GoogleStatus().RepairsPaced; got != 0 {
		t.Fatalf("RepairsPaced with an idle counter = %d, want 0", got)
	}
	paced = 3
	if got := a.GoogleStatus().RepairsPaced; got != 3 {
		t.Fatalf("RepairsPaced = %d, want 3", got)
	}

	a.SetGoogleRepairPaceCounter(nil)
	if got := a.GoogleStatus().RepairsPaced; got != 0 {
		t.Fatalf("RepairsPaced after clearing the counter = %d, want 0", got)
	}
}

func TestPhoneOfflineFailuresDoNotMarkGoogleForRepair(t *testing.T) {
	a := &App{}
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	for range googleRepairThreshold {
		a.RecordGoogleSendOutcomeWithPhone(false, false)
	}
	if a.googleSendFailures.Load() != 0 {
		t.Fatalf("googleSendFailures = %d, want 0", a.googleSendFailures.Load())
	}
	if a.GoogleStatus().NeedsRepair {
		t.Fatal("phone-offline failures should not mark Google as needing repair")
	}
}

func TestSuccessfulGoogleSendMarksPhoneResponding(t *testing.T) {
	a := &App{}
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.RecordGooglePhoneResponding(false)
	if a.GooglePhoneResponding() {
		t.Fatal("expected phone responding false after explicit offline event")
	}
	a.RecordGoogleSendOutcomeWithPhone(true, false)
	if !a.GooglePhoneResponding() {
		t.Fatal("successful send should mark phone responding true")
	}
}

func TestGoogleSendRejectedMessageUsesPhoneReachability(t *testing.T) {
	offline := GoogleSendRejectedMessage("UNKNOWN", false)
	if !strings.Contains(offline, "phone isn't responding") {
		t.Fatalf("offline error should mention phone reachability, got %q", offline)
	}
	stale := GoogleSendRejectedMessage("UNKNOWN", true)
	if !strings.Contains(stale, "Pair again") {
		t.Fatalf("responding-phone error should mention re-pairing, got %q", stale)
	}
}

func TestRecordGoogleSendErrorOnlyMarksAuthInvalidForRepair(t *testing.T) {
	a := &App{}
	a.SessionPath = filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(a.SessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	a.RecordGoogleSendError(errors.New("dial tcp: i/o timeout"))
	if a.GoogleStatus().NeedsRepair {
		t.Fatal("transient network send errors should not mark needs_repair")
	}

	a.RecordGoogleSendError(errors.New("send message: HTTP 401: invalid authentication credentials"))
	if !a.GoogleStatus().NeedsRepair {
		t.Fatal("auth-invalid send errors should mark needs_repair")
	}
}

func TestIsGoogleAuthInvalid(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"the real 401", errors.New("connect: failed to refresh auth token: HTTP 401: 16: Request had invalid authentication credentials."), true},
		{"unauthenticated", errors.New("rpc error: code = Unauthenticated desc = ..."), true},
		{"transient network", errors.New("dial tcp: i/o timeout"), false},
		{"unrelated 500", errors.New("HTTP 500 internal server error"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isGoogleAuthInvalid(c.err); got != c.want {
				t.Fatalf("isGoogleAuthInvalid(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

func TestHandleGoogleAuthExpiredErrorMarksDisconnected(t *testing.T) {
	a := &App{Logger: zerolog.Nop()}
	a.Connected.Store(true)
	a.googleNeedsRepair.Store(true)
	a.googleSendFailures.Store(googleRepairThreshold)
	statusEmitted := false
	a.OnStatusChange = func(connected bool) {
		statusEmitted = true
		if connected {
			t.Fatal("expected disconnected status event")
		}
	}

	err := errors.New("send message: HTTP 401: 16: Request had invalid authentication credentials")
	if !a.HandleGoogleAuthExpiredError(err) {
		t.Fatal("expected auth-expired error to be handled")
	}
	if a.Connected.Load() {
		t.Fatal("expected Google connection to be marked disconnected")
	}
	if !statusEmitted {
		t.Fatal("expected status change event")
	}
	if !a.googleNeedsRepair.Load() {
		t.Fatal("auth expiry must NOT clear an existing repair flag: clearing it defeats the reconnect-watchdog back-off and storms Google's auth endpoint on platforms with no cookie-refresh script (e.g. macOS)")
	}
	if got := a.GoogleStatus().LastError; got != googleAuthExpiredStatusMessage {
		t.Fatalf("last error = %q, want %q", got, googleAuthExpiredStatusMessage)
	}
	if !a.GoogleStatus().AuthExpired {
		t.Fatal("expected auth-expired status flag")
	}

	a.setGoogleLastError("Google Messages connection lost; reconnecting...")
	if !a.GoogleStatus().AuthExpired {
		t.Fatal("auth-expired flag should survive generic reconnect last-error text")
	}

	if a.HandleGoogleAuthExpiredError(errors.New("temporary failure in name resolution")) {
		t.Fatal("network errors should not be treated as auth expiry")
	}
}

func TestIsGoogleAuthExpiredErrorRecognizesFriendlyStatus(t *testing.T) {
	if !IsGoogleAuthExpiredError(errors.New(googleAuthExpiredStatusMessage)) {
		t.Fatal("expected friendly auth-expired status to be recognized")
	}
}

func newGoogleCallbackTestApp(t *testing.T) *App {
	t.Helper()
	sessionPath := filepath.Join(t.TempDir(), "session.json")
	if err := client.SaveSession(sessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession(): %v", err)
	}

	a := &App{SessionPath: sessionPath, Logger: zerolog.Nop()}
	// There is no exported callback-registration seam. An auth-less session makes
	// Connect fail before network I/O while exposing the installed callback through
	// the current public API. This is test setup, not a LoadAndConnect invariant.
	if err := a.LoadAndConnect(); err == nil {
		t.Fatal("auth-less callback fixture unexpectedly connected")
	}
	if a.GetClient() == nil || a.EventHandler == nil {
		t.Fatal("current public API did not expose the installed Google callback")
	}
	return a
}

func TestGoogleEventCredentialClassificationAfterLoad(t *testing.T) {
	// These classifications guard credentials across the Wave 1 supervisor refactor.
	t.Run("ListenFatalError keeps credentials", func(t *testing.T) {
		a := newGoogleCallbackTestApp(t)
		installedClient := a.GetClient()
		a.Connected.Store(true)

		a.EventHandler.Handle(&events.ListenFatalError{Error: errors.New("temporary token refresh failure")})

		if a.Connected.Load() {
			t.Fatal("ListenFatalError must end the live connection")
		}
		if a.GetClient() != installedClient {
			t.Fatal("ListenFatalError must keep the installed client for reconnect")
		}
		if _, err := os.Stat(a.SessionPath); err != nil {
			t.Fatalf("ListenFatalError must keep the session file: %v", err)
		}
		status := a.GoogleStatus()
		if !status.Paired || status.NeedsPairing || status.NeedsRepair {
			t.Fatalf("ListenFatalError status = %+v, want paired transient disconnect", status)
		}
	})

	t.Run("GaiaLoggedOut drops credentials and requires pairing", func(t *testing.T) {
		a := newGoogleCallbackTestApp(t)
		a.Connected.Store(true)

		a.EventHandler.Handle(&events.GaiaLoggedOut{})

		if a.Connected.Load() {
			t.Fatal("GaiaLoggedOut must mark Google disconnected")
		}
		if a.GetClient() != nil {
			t.Fatal("GaiaLoggedOut must drop the invalid client")
		}
		if _, err := os.Stat(a.SessionPath); !os.IsNotExist(err) {
			t.Fatalf("GaiaLoggedOut session stat error = %v, want not exist", err)
		}
		status := a.GoogleStatus()
		if status.Paired || !status.NeedsPairing {
			t.Fatalf("GaiaLoggedOut status = %+v, want pairing required", status)
		}
	})
}

func TestGoogleEventCallbackRecoversPanics(t *testing.T) {
	a := newGoogleCallbackTestApp(t)
	a.Connected.Store(true)

	panickingPathReached := false
	a.EventHandler.OnSessionInvalid = func() {
		panickingPathReached = true
		panic("malformed Google event")
	}

	messageData, err := proto.Marshal(&gmproto.RPCMessageData{
		Action:          gmproto.ActionType_GET_UPDATES,
		UnencryptedData: []byte{0x72, 0x00},
	})
	if err != nil {
		t.Fatalf("marshal GaiaLoggedOut fixture: %v", err)
	}

	// This public libgm receive path reaches the single callback wrapped for Wave 1.
	a.GetClient().GM.HandleRPCMsg(&gmproto.IncomingRPCMessage{
		ResponseID:  "panic-containment-fixture",
		BugleRoute:  gmproto.BugleRoute_DataEvent,
		MessageData: messageData,
	})

	if !panickingPathReached {
		t.Fatal("GaiaLoggedOut fixture did not reach the panicking handler path")
	}
	if a.Connected.Load() {
		t.Fatal("recovered callback panic must mark Google disconnected")
	}
}

type appTestRoundTripper func(*http.Request) (*http.Response, error)

func (f appTestRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTest401Client(t *testing.T) *client.Client {
	t.Helper()
	cli, err := client.NewFromSessionWithOptions(
		&client.SessionData{AuthDataJSON: []byte(`{"browser":{"source_id":"b"},"mobile":{"source_id":"m"},"tachyon_token":"dG9r"}`)},
		zerolog.Nop(),
		client.ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return appTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Status:     "401 Unauthorized",
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				})
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions() error = %v", err)
	}
	return cli
}

func TestAppSetOnAuthExpiredIgnoresStaleClient(t *testing.T) {
	a := &App{Logger: zerolog.Nop()}
	currentCli := newTest401Client(t)
	staleCli := newTest401Client(t)
	a.setClient(currentCli)
	a.Connected.Store(true)

	statusCh := make(chan bool, 2)
	a.OnStatusChange = func(connected bool) {
		statusCh <- connected
	}

	a.bindClientAuthObserver(staleCli)
	a.bindClientAuthObserver(currentCli)

	if err := staleCli.GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected staleCli.GM.SetActiveSession() to fail with HTTP 401")
	}
	// SetOnAuthExpired(nil) waits for any in-flight callback goroutine to finish.
	staleCli.SetOnAuthExpired(nil)
	if !a.Connected.Load() || a.GoogleStatus().AuthExpired {
		t.Fatalf("stale client 401 must not disconnect active client; status = %+v", a.GoogleStatus())
	}

	if err := currentCli.GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected currentCli.GM.SetActiveSession() to fail with HTTP 401")
	}
	select {
	case connected := <-statusCh:
		if connected {
			t.Fatal("expected OnStatusChange(false) on current client 401")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for currentCli auth callback")
	}
	if a.Connected.Load() || !a.GoogleStatus().AuthExpired {
		t.Fatalf("current client 401 must mark Google disconnected + auth_expired; status = %+v", a.GoogleStatus())
	}
}

func TestAppUnpairAndCloseWaitForInFlightAuthExpiredCallback(t *testing.T) {
	dir := t.TempDir()

	// Deterministically block inside OnStatusChange so Unpair() must wait for the running callback.
	t.Run("Unpair waits for running callback", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &App{Logger: zerolog.Nop(), SessionPath: filepath.Join(dir, "unpair-wait.json")}
			cli := newTest401Client(t)
			a.setClient(cli)
			a.Connected.Store(true)

			started := make(chan struct{})
			release := make(chan struct{})
			var statusCalls int
			var statusMu sync.Mutex
			a.OnStatusChange = func(bool) {
				statusMu.Lock()
				statusCalls++
				call := statusCalls
				statusMu.Unlock()
				if call == 1 {
					close(started)
					<-release
				}
			}
			a.bindClientAuthObserver(cli)

			if err := cli.GM.SetActiveSession(context.Background()); err == nil {
				t.Fatal("expected SetActiveSession() to fail with HTTP 401")
			}
			<-started

			drainWaiting := make(chan struct{})
			var drainOnce sync.Once
			cli.SetOnAuthExpiredDrainHook(func() {
				drainOnce.Do(func() { close(drainWaiting) })
			})

			unpaired := make(chan error, 1)
			go func() {
				unpaired <- a.Unpair()
			}()

			<-drainWaiting
			synctest.Wait()
			select {
			case err := <-unpaired:
				t.Fatalf("Unpair() returned (%v) while OnAuthExpired callback was still running", err)
			default:
			}

			close(release)
			synctest.Wait()
			select {
			case err := <-unpaired:
				if err != nil {
					t.Fatalf("Unpair() error = %v", err)
				}
			default:
				t.Fatal("Unpair() did not return after callback finished")
			}
			st := a.GoogleStatus()
			if st.AuthExpired || st.LastError != "" || st.ClientLoaded {
				t.Fatalf("post-Unpair status corrupted: %+v", st)
			}
			statusMu.Lock()
			beforeSecond := statusCalls
			statusMu.Unlock()
			if beforeSecond != 2 {
				t.Fatalf("statusCalls = %d, want 2 (auth callback + Unpair)", beforeSecond)
			}
			if err := cli.GM.SetActiveSession(context.Background()); err == nil {
				t.Fatal("expected post-Unpair SetActiveSession() to fail with HTTP 401")
			}
			cli.SetOnAuthExpired(nil)
			statusMu.Lock()
			afterSecond := statusCalls
			statusMu.Unlock()
			if afterSecond != 2 {
				t.Fatalf("post-Unpair 401 triggered extra status calls: got %d, want 2", afterSecond)
			}
		})
	})

	// Deterministically block inside OnStatusChange so Close() must wait for the running callback.
	t.Run("Close waits for running callback", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &App{Logger: zerolog.Nop()}
			cli := newTest401Client(t)
			a.setClient(cli)
			a.Connected.Store(true)

			started := make(chan struct{})
			release := make(chan struct{})
			var statusCalls int
			var statusMu sync.Mutex
			a.OnStatusChange = func(bool) {
				statusMu.Lock()
				statusCalls++
				call := statusCalls
				statusMu.Unlock()
				if call == 1 {
					close(started)
					<-release
				}
			}
			a.bindClientAuthObserver(cli)

			if err := cli.GM.SetActiveSession(context.Background()); err == nil {
				t.Fatal("expected SetActiveSession() to fail with HTTP 401")
			}
			<-started

			drainWaiting := make(chan struct{})
			var drainOnce sync.Once
			cli.SetOnAuthExpiredDrainHook(func() {
				drainOnce.Do(func() { close(drainWaiting) })
			})

			closed := make(chan struct{})
			go func() {
				a.Close()
				close(closed)
			}()

			<-drainWaiting
			synctest.Wait()
			select {
			case <-closed:
				t.Fatal("Close() returned while OnAuthExpired callback was still running")
			default:
			}

			close(release)
			synctest.Wait()
			select {
			case <-closed:
			default:
				t.Fatal("Close() did not return after callback finished")
			}
			if a.GetClient() != nil {
				t.Fatal("expected Close() to clear App.Client")
			}
			statusMu.Lock()
			beforeSecond := statusCalls
			statusMu.Unlock()
			if beforeSecond != 1 {
				t.Fatalf("statusCalls = %d, want 1", beforeSecond)
			}
			if err := cli.GM.SetActiveSession(context.Background()); err == nil {
				t.Fatal("expected post-Close SetActiveSession() to fail with HTTP 401")
			}
			cli.SetOnAuthExpired(nil)
			statusMu.Lock()
			afterSecond := statusCalls
			statusMu.Unlock()
			if afterSecond != 1 {
				t.Fatalf("post-Close 401 triggered extra status calls: got %d, want 1", afterSecond)
			}
		})
	})

	// Race stress loop for concurrent Unpair() vs SetActiveSession() 401.
	for i := 0; i < 50; i++ {
		a := &App{Logger: zerolog.Nop(), SessionPath: filepath.Join(dir, "session.json")}
		cli := newTest401Client(t)
		a.setClient(cli)
		a.Connected.Store(true)
		a.bindClientAuthObserver(cli)

		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = cli.GM.SetActiveSession(context.Background())
		}()
		if err := a.Unpair(); err != nil {
			t.Fatalf("Unpair() error = %v", err)
		}
		<-done
		st := a.GoogleStatus()
		if st.AuthExpired || st.LastError != "" || st.ClientLoaded {
			t.Fatalf("iter %d: post-Unpair status corrupted by late 401 callback: %+v", i, st)
		}
	}
}

func TestOnSessionInvalidWaitsForAuthObserverBeforeClearingClient(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "session.json")
	if err := client.SaveSession(sessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession(): %v", err)
	}
	synctest.Test(t, func(t *testing.T) {
		cli := newTest401Client(t)
		a := &App{Logger: zerolog.Nop(), SessionPath: sessionPath}
		a.setClient(cli)
		a.Connected.Store(true)

		started := make(chan struct{})
		release := make(chan struct{})
		var statusMu sync.Mutex
		var statusCalls int
		a.OnStatusChange = func(bool) {
			statusMu.Lock()
			statusCalls++
			call := statusCalls
			statusMu.Unlock()
			if call == 1 {
				close(started)
				<-release
			}
		}
		a.EventHandler = &client.EventHandler{
			SessionPath: sessionPath,
			Client:      cli,
			OnSessionInvalid: func() {
				a.handleSessionInvalid(cli)
			},
		}
		a.bindClientAuthObserver(cli)

		if err := cli.GM.SetActiveSession(context.Background()); err == nil {
			t.Fatal("expected SetActiveSession() to fail with HTTP 401")
		}
		<-started

		drainWaiting := make(chan struct{})
		var drainOnce sync.Once
		cli.SetOnAuthExpiredDrainHook(func() {
			drainOnce.Do(func() { close(drainWaiting) })
		})

		invalidDone := make(chan struct{})
		go func() {
			a.EventHandler.OnSessionInvalid()
			close(invalidDone)
		}()

		// While OnSessionInvalid waits on SetOnAuthExpired(nil), a.GetClient() must
		// still be non-nil so a concurrent Unpair() also waits on disconnectClient().
		<-drainWaiting
		synctest.Wait()
		select {
		case <-invalidDone:
			t.Fatal("OnSessionInvalid returned while OnAuthExpired callback was still running")
		default:
		}
		if a.GetClient() != cli {
			t.Fatal("OnSessionInvalid cleared App.Client before draining OnAuthExpired callback")
		}

		unpairWaiting := make(chan struct{})
		var unpairWaitOnce sync.Once
		a.onDisconnectWait = func() {
			unpairWaitOnce.Do(func() { close(unpairWaiting) })
		}

		unpairDone := make(chan error, 1)
		go func() {
			unpairDone <- a.Unpair()
		}()
		<-unpairWaiting
		select {
		case err := <-unpairDone:
			t.Fatalf("Unpair() returned (%v) while OnSessionInvalid was still draining callback", err)
		default:
		}

		close(release)
		synctest.Wait()
		select {
		case <-invalidDone:
		default:
			t.Fatal("OnSessionInvalid did not return after callback finished")
		}
		select {
		case err := <-unpairDone:
			if err != nil {
				t.Fatalf("Unpair() error = %v", err)
			}
		default:
			t.Fatal("Unpair() did not return after OnSessionInvalid finished")
		}
		if st := a.GoogleStatus(); st.AuthExpired || st.ClientLoaded {
			t.Fatalf("post-teardown status = %+v, want auth_expired=false and client_loaded=false", st)
		}
	})
}

func TestGoogleGenerationSessionInvalidOutranksAuthExpired(t *testing.T) {
	dir := t.TempDir()
	authErr := errors.New("HTTP 401 Unauthorized")

	// Sequential: AuthExpired after SessionInvalid must be ignored.
	sessionPath := filepath.Join(dir, "seq.json")
	if err := client.SaveSession(sessionPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession(): %v", err)
	}
	a := &App{Logger: zerolog.Nop(), SessionPath: sessionPath}
	cli := newTest401Client(t)
	gen := a.BeginGoogleGeneration(cli)
	gen.SessionInvalid()
	gen.AuthExpired(authErr)
	if st := a.GoogleStatus(); st.AuthExpired || st.LastError != "Google Messages session invalidated; pair again" {
		t.Fatalf("AuthExpired overwrote SessionInvalid: %+v", st)
	}

	// Deterministic gate: pause AuthExpired right after its active check (while
	// holding g.mu, before writing status fields), verify SessionInvalid waits on
	// g.mu, then release AuthExpired and verify SessionInvalid wins.
	gatedPath := filepath.Join(dir, "gated.json")
	if err := client.SaveSession(gatedPath, &client.SessionData{AuthDataJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("SaveSession(gated): %v", err)
	}
	ga := &App{Logger: zerolog.Nop(), SessionPath: gatedPath}
	gcli := newTest401Client(t)
	ggen := ga.BeginGoogleGeneration(gcli)

	authChecked := make(chan struct{})
	releaseAuth := make(chan struct{})
	var releaseOnce sync.Once
	releaseAuthFn := func() {
		releaseOnce.Do(func() { close(releaseAuth) })
	}
	defer releaseAuthFn()
	ggen.afterAuthExpiredActiveCheck = func() {
		close(authChecked)
		<-releaseAuth
	}

	invalidationWaiting := make(chan struct{})
	var waitOnce sync.Once
	ggen.onMuWait = func() {
		waitOnce.Do(func() { close(invalidationWaiting) })
	}

	authDone := make(chan struct{})
	go func() {
		defer close(authDone)
		ggen.AuthExpired(authErr)
	}()
	select {
	case <-authChecked:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for AuthExpired active check")
	}

	sessionDone := make(chan struct{})
	go func() {
		defer close(sessionDone)
		ggen.SessionInvalid()
	}()
	select {
	case <-invalidationWaiting:
	case <-time.After(time.Second):
		t.Fatal("SessionInvalid did not block on generation mutex after AuthExpired active check")
	}
	select {
	case <-sessionDone:
		t.Fatal("SessionInvalid finished while AuthExpired held generation mutex")
	default:
	}

	releaseAuthFn()
	select {
	case <-authDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for AuthExpired")
	}
	select {
	case <-sessionDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SessionInvalid")
	}

	if st := ga.GoogleStatus(); st.AuthExpired || st.ClientLoaded || st.LastError != "Google Messages session invalidated; pair again" {
		t.Fatalf("post-gate status = %+v, want auth_expired=false client_loaded=false pair-again error", st)
	}
	if _, err := os.Stat(gatedPath); !os.IsNotExist(err) {
		t.Fatalf("gated session file stat error = %v, want not exist", err)
	}
}

func TestLockDisconnectWithHookDoesNotDeadlockWhenUncontended(t *testing.T) {
	a := &App{Logger: zerolog.Nop()}
	hookCalled := false
	a.onDisconnectWait = func() {
		hookCalled = true
	}
	a.lockDisconnect()
	a.disconnectMu.Unlock()
	if hookCalled {
		t.Fatal("onDisconnectWait called when disconnectMu was uncontended")
	}
}

func TestAppCallersHandleGoogleAuthExpiredErrorIgnoresStaleClient(t *testing.T) {
	store, err := db.New(":memory:")
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: "conv-1",
		SourcePlatform: "sms",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	a := &App{Store: store, Logger: zerolog.Nop()}
	staleCli := newTest401Client(t)
	currentCli := newTest401Client(t)
	a.setClient(currentCli)
	a.Connected.Store(true)
	notifier := &recordingGoogleLifecycleNotifier{}
	a.SetGoogleLifecycleNotifier(notifier)

	authErr := errors.New("HTTP 401: invalid authentication credentials")
	if !a.HandleGoogleAuthExpiredErrorForClient(staleCli, authErr) {
		t.Fatal("expected HandleGoogleAuthExpiredErrorForClient to recognize auth error")
	}
	if !a.HandleGoogleAuthExpiredError(WrapGoogleClientError(staleCli, authErr)) {
		t.Fatal("expected HandleGoogleAuthExpiredError(wrapped stale client) to recognize auth error")
	}
	if !a.Connected.Load() || a.GoogleStatus().AuthExpired || len(notifier.reported) != 0 {
		t.Fatalf("stale client auth error mutated active connection: connected=%v status=%+v reported=%v",
			a.Connected.Load(), a.GoogleStatus(), notifier.reported)
	}

	// Simulate an App send call that captures staleCli inside production
	// getGoogleConversationForSend before currentCli takes over, then fails with 401.
	authDataJSON, err := json.Marshal(libgm.NewAuthData())
	if err != nil {
		t.Fatalf("json.Marshal(NewAuthData): %v", err)
	}
	lookupStarted := make(chan struct{})
	lookupRelease := make(chan struct{})
	var lookupOnce sync.Once
	var lookupRequests atomic.Int32
	staleBlockingCli, err := client.NewFromSessionWithOptions(
		&client.SessionData{AuthDataJSON: authDataJSON},
		zerolog.Nop(),
		client.ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return appTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					lookupRequests.Add(1)
					lookupOnce.Do(func() { close(lookupStarted) })
					<-lookupRelease
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Status:     "401 Unauthorized",
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				})
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions(staleBlockingCli) error = %v", err)
	}
	a.setClient(staleBlockingCli)
	a.Connected.Store(true)
	sendErrCh := make(chan error, 1)
	go func() {
		_, _, err := a.SendTextToConversation("conv-1", "hi")
		sendErrCh <- err
	}()
	select {
	case <-lookupStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for production getGoogleConversationForSend HTTP lookup")
	}
	a.setClient(currentCli)
	close(lookupRelease)
	select {
	case err := <-sendErrCh:
		if err == nil {
			t.Fatal("expected SendTextToConversation() error from stale client")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SendTextToConversation() to finish")
	}
	if lookupRequests.Load() == 0 {
		t.Fatal("expected production getGoogleConversationForSend to execute HTTP lookup")
	}
	if !a.Connected.Load() || a.GoogleStatus().AuthExpired || len(notifier.reported) != 0 || a.googleSendFailures.Load() != 0 {
		t.Fatalf("stale-client SendTextToConversation affected active connection: connected=%v status=%+v reported=%v sendFailures=%d",
			a.Connected.Load(), a.GoogleStatus(), notifier.reported, a.googleSendFailures.Load())
	}

	// Simulate BackfillConversationByPhone returning errors from staleCli after currentCli takes over.
	stalePhoneCli, err := client.NewFromSessionWithOptions(
		&client.SessionData{AuthDataJSON: authDataJSON},
		zerolog.Nop(),
		client.ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return appTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Status:     "401 Unauthorized",
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				})
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions(stalePhoneCli) error = %v", err)
	}
	a.setClient(stalePhoneCli)
	backfillErr := a.BackfillConversationByPhone("+15551234567")
	if backfillErr == nil {
		t.Fatal("expected BackfillConversationByPhone() error on 401")
	}
	a.setClient(currentCli)
	a.Connected.Store(true)
	a.googleAuthExpired.Store(false)
	a.setGoogleLastError("")
	notifier.reported = nil
	if !a.HandleGoogleAuthExpiredError(backfillErr) {
		t.Fatal("expected HandleGoogleAuthExpiredError to recognize phone backfill 401")
	}
	if !a.Connected.Load() || a.GoogleStatus().AuthExpired || len(notifier.reported) != 0 {
		t.Fatalf("stale-client BackfillConversationByPhone affected active connection: connected=%v status=%+v reported=%v",
			a.Connected.Load(), a.GoogleStatus(), notifier.reported)
	}

	// Also cover the second error return in BackfillConversationByPhone (line 763):
	// GetOrCreateConversation succeeds, then FetchMessages returns 401 after
	// currentCli takes over.
	auth2 := libgm.NewAuthData()
	auth2.TachyonAuthToken = []byte("test-token")
	auth2.Browser = &gmproto.Device{SourceID: "browser"}
	auth2.Mobile = &gmproto.Device{SourceID: "mobile"}
	auth2JSON, err := json.Marshal(auth2)
	if err != nil {
		t.Fatalf("json.Marshal(auth2): %v", err)
	}
	fetchStarted := make(chan struct{})
	fetchRelease := make(chan struct{})
	var fetchOnce sync.Once
	var staleTwoStepCli *client.Client
	staleTwoStepCli, err = client.NewFromSessionWithOptions(
		&client.SessionData{AuthDataJSON: auth2JSON},
		zerolog.Nop(),
		client.ClientOptions{
			TransportOverride: func(exhttp.ClientSettings) http.RoundTripper {
				return appTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					var out gmproto.OutgoingRPCMessage
					if err := pblite.Unmarshal(body, &out); err != nil {
						return nil, err
					}
					var rpcData gmproto.OutgoingRPCData
					if err := proto.Unmarshal(out.GetData().GetMessageData(), &rpcData); err != nil {
						return nil, err
					}
					if rpcData.GetAction() == gmproto.ActionType_GET_OR_CREATE_CONVERSATION {
						reqID := out.GetData().GetRequestID()
						plain, err := proto.Marshal(&gmproto.GetOrCreateConversationResponse{
							Status: gmproto.GetOrCreateConversationResponse_SUCCESS,
							Conversation: &gmproto.Conversation{
								ConversationID: "conv-phone-step2",
								Participants:   []*gmproto.Participant{{ID: &gmproto.SmallInfo{Number: "+15551234567"}}},
							},
						})
						if err != nil {
							return nil, err
						}
						enc, err := staleTwoStepCli.GM.AuthData.RequestCrypto.Encrypt(plain)
						if err != nil {
							return nil, err
						}
						raw, err := proto.Marshal(&gmproto.RPCMessageData{
							SessionID:     reqID,
							Action:        gmproto.ActionType_GET_OR_CREATE_CONVERSATION,
							EncryptedData: enc,
						})
						if err != nil {
							return nil, err
						}
						go staleTwoStepCli.GM.HandleRPCMsg(&gmproto.IncomingRPCMessage{
							ResponseID:  "resp-" + reqID,
							BugleRoute:  gmproto.BugleRoute_DataEvent,
							MessageType: gmproto.MessageType_BUGLE_MESSAGE,
							MessageData: raw,
						})
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{libgm.ContentTypePBLite}},
							Body:       io.NopCloser(bytes.NewReader([]byte("[]"))),
							Request:    req,
						}, nil
					}
					fetchOnce.Do(func() { close(fetchStarted) })
					<-fetchRelease
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Status:     "401 Unauthorized",
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				})
			},
		},
	)
	if err != nil {
		t.Fatalf("NewFromSessionWithOptions(staleTwoStepCli) error = %v", err)
	}
	a.setClient(staleTwoStepCli)
	a.Connected.Store(true)
	backfillErrCh := make(chan error, 1)
	go func() {
		backfillErrCh <- a.BackfillConversationByPhone("+15551234567")
	}()
	select {
	case <-fetchStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second-stage FetchMessages RPC")
	}
	a.setClient(currentCli)
	close(fetchRelease)
	var step2Err error
	select {
	case step2Err = <-backfillErrCh:
		if step2Err == nil {
			t.Fatal("expected BackfillConversationByPhone() error on second-stage 401")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for BackfillConversationByPhone() to finish")
	}
	if !a.HandleGoogleAuthExpiredError(step2Err) {
		t.Fatal("expected HandleGoogleAuthExpiredError to recognize second-stage phone backfill 401")
	}
	if !a.Connected.Load() || a.GoogleStatus().AuthExpired || len(notifier.reported) != 0 {
		t.Fatalf("stale-client second-stage BackfillConversationByPhone affected active connection: connected=%v status=%+v reported=%v",
			a.Connected.Load(), a.GoogleStatus(), notifier.reported)
	}

	// Simulate a catch-up (reconcile/backfill) whose captured client was replaced before its RPC returned 401.
	a.setClient(staleCli)
	catchUp := a.beginGoogleCatchUp("test_stale")
	if catchUp == nil {
		t.Fatal("beginGoogleCatchUp() = nil")
	}
	a.setClient(currentCli)
	if !catchUp.handleAuthExpiredError(authErr) {
		t.Fatal("expected catchUp.handleAuthExpiredError to recognize auth error")
	}
	if !a.Connected.Load() || a.GoogleStatus().AuthExpired || len(notifier.reported) != 0 {
		t.Fatalf("stale-client catchUp affected active connection: connected=%v status=%+v reported=%v",
			a.Connected.Load(), a.GoogleStatus(), notifier.reported)
	}
}

func TestConcurrentDisconnectClientWaitsForFirstObserverDrain(t *testing.T) {
	a := &App{Logger: zerolog.Nop(), SessionPath: filepath.Join(t.TempDir(), "session.json")}
	cli := newTest401Client(t)
	a.setClient(cli)
	a.Connected.Store(true)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	a.OnStatusChange = func(bool) {
		once.Do(func() {
			close(started)
			<-release
		})
	}
	a.bindClientAuthObserver(cli)

	if err := cli.GM.SetActiveSession(context.Background()); err == nil {
		t.Fatal("expected SetActiveSession() to fail with HTTP 401")
	}
	<-started

	drainWaiting := make(chan struct{})
	var drainOnce sync.Once
	cli.SetOnAuthExpiredDrainHook(func() {
		drainOnce.Do(func() { close(drainWaiting) })
	})

	firstDone := make(chan struct{})
	go func() {
		a.disconnectClient()
		close(firstDone)
	}()

	// Wait until the first disconnectClient() has cleared a.Client and is blocked
	// draining cli.SetOnAuthExpired(nil).
	deadline := time.Now().Add(time.Second)
	for a.GetClient() != nil {
		if time.Now().After(deadline) {
			t.Fatal("first disconnectClient() did not clear App.Client")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-drainWaiting:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first disconnectClient() to reach auth observer drain wait")
	}

	secondWaiting := make(chan struct{})
	var secondWaitOnce sync.Once
	a.onDisconnectWait = func() {
		secondWaitOnce.Do(func() { close(secondWaiting) })
	}

	secondDone := make(chan struct{})
	go func() {
		a.Close()
		close(secondDone)
	}()

	select {
	case <-secondWaiting:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second teardown (Close) to block on disconnectMu")
	}
	select {
	case <-secondDone:
		t.Fatal("second teardown (Close) returned before first disconnectClient() finished draining observer")
	default:
	}

	close(release)
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first disconnectClient()")
	}
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second teardown (Close)")
	}
}
