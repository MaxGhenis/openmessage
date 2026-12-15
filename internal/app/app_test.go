package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/maxghenis/openmessage/internal/client"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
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

func TestGoogleStatusDoesNotPromiseRefreshWhenUnavailableOrBlocked(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(sessionPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("no automatic refresh configured", func(t *testing.T) {
		a := &App{SessionPath: sessionPath, Logger: zerolog.Nop()}
		a.Connected.Store(true)
		a.SetGoogleCanRepair(func() bool { return false })

		if !a.HandleGoogleAuthExpiredError(errors.New("HTTP 401: invalid authentication credentials")) {
			t.Fatal("expected auth-expired error to be handled")
		}
		status := a.GoogleStatus()
		if !status.NeedsRepair || status.AuthExpired || status.Reconnecting {
			t.Fatalf("status = %+v, want needs_repair=true, auth_expired=false, reconnecting=false", status)
		}
		if status.LastError != googleAuthExpiredManualMessage {
			t.Fatalf("LastError = %q, want %q", status.LastError, googleAuthExpiredManualMessage)
		}
		if a.googleNeedsRepair.Load() {
			t.Fatal("HandleGoogleAuthExpiredError must not persist googleNeedsRepair across recovery")
		}
	})

	t.Run("supervisor blocked after promising refresh", func(t *testing.T) {
		a := &App{SessionPath: sessionPath, Logger: zerolog.Nop()}
		a.SetGoogleCanRepair(func() bool { return true })
		sup := GoogleSupervisorStatus{State: "repairing_credentials"}
		a.SetGoogleSupervisorStatus(func() (GoogleSupervisorStatus, bool) { return sup, true })

		a.HandleGoogleAuthExpiredError(errors.New("HTTP 401: invalid authentication credentials"))
		if got := a.GoogleStatus().LastError; got != googleAuthExpiredStatusMessage {
			t.Fatalf("repairing LastError = %q, want %q", got, googleAuthExpiredStatusMessage)
		}

		sup = GoogleSupervisorStatus{
			State:            "blocked",
			BlockReason:      "repair_failed",
			ErrorClass:       "credentials_expired",
			ErrorFingerprint: "google_auth_expired",
		}
		status := a.GoogleStatus()
		if !status.NeedsRepair || status.AuthExpired || status.Reconnecting {
			t.Fatalf("blocked status = %+v, want needs_repair=true, auth_expired=false, reconnecting=false", status)
		}
		if status.LastError != googleAuthExpiredManualMessage {
			t.Fatalf("blocked LastError = %q, want %q", status.LastError, googleAuthExpiredManualMessage)
		}

		sup = GoogleSupervisorStatus{
			State:            "blocked",
			BlockReason:      "repeated_failure",
			ErrorClass:       "credentials_expired",
			ErrorFingerprint: "google_auth_expired",
		}
		if got := a.GoogleStatus().LastError; got != googleAuthExpiredRetryMessage {
			t.Fatalf("repeated_failure LastError = %q, want %q", got, googleAuthExpiredRetryMessage)
		}
	})

	t.Run("probe block overrides generic connection-lost text", func(t *testing.T) {
		a := &App{SessionPath: sessionPath, Logger: zerolog.Nop()}
		a.SetGoogleCanRepair(func() bool { return false })
		a.setGoogleLastError("Google Messages connection lost; reconnecting…")
		sup := GoogleSupervisorStatus{
			State:            "blocked",
			BlockReason:      "terminal_failure",
			ErrorClass:       "upgrade_required",
			ErrorFingerprint: "google_auth_expired",
		}
		a.SetGoogleSupervisorStatus(func() (GoogleSupervisorStatus, bool) { return sup, true })

		status := a.GoogleStatus()
		if !status.NeedsRepair || status.AuthExpired || status.Reconnecting {
			t.Fatalf("probe-blocked status = %+v, want needs_repair=true, auth_expired=false, reconnecting=false", status)
		}
		if status.LastError != googleAuthExpiredManualMessage {
			t.Fatalf("probe-blocked LastError = %q, want %q", status.LastError, googleAuthExpiredManualMessage)
		}
	})

	t.Run("refresh unavailable during backoff after successful repair stays reconnecting", func(t *testing.T) {
		a := &App{SessionPath: sessionPath, Logger: zerolog.Nop()}
		var canRepair atomic.Bool
		canRepair.Store(true)
		a.SetGoogleCanRepair(canRepair.Load)
		sup := GoogleSupervisorStatus{State: "repairing_credentials"}
		a.SetGoogleSupervisorStatus(func() (GoogleSupervisorStatus, bool) { return sup, true })

		a.HandleGoogleAuthExpiredError(errors.New("HTTP 401: invalid authentication credentials"))
		// Repair succeeds before the replacement generation connects, and
		// then refresh stops being available during reconnect backoff.
		a.ClearGoogleRepairFlag()
		sup = GoogleSupervisorStatus{State: "backoff"}
		canRepair.Store(false)

		status := a.GoogleStatus()
		if !status.Reconnecting || status.NeedsRepair || status.AuthExpired {
			t.Fatalf("post-repair backoff status = %+v, want reconnecting=true, needs_repair=false, auth_expired=false", status)
		}
		if status.LastError != "" {
			t.Fatalf("post-repair backoff LastError = %q, want empty", status.LastError)
		}
	})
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
