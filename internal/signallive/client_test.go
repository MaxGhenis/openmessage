package signallive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
	"github.com/maxghenis/openmessage/internal/v2keys"
)

func TestQRCodeRendersDataURL(t *testing.T) {
	bridge := &Bridge{
		qr: QRSnapshot{
			URI: "sgnl://linkdevice?uuid=test",
		},
	}
	snap, err := bridge.QRCode()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(snap.PNGDataURL, "data:image/png;base64,") {
		t.Fatalf("unexpected QR data url: %q", snap.PNGDataURL)
	}
}

func TestParseSignalAccountsIgnoresSignalCLIErrorOutput(t *testing.T) {
	raw := []byte("WARN  MultiAccountManager - Ignoring +15551230000: User is not registered. (NotRegisteredException)\nUser +15551230000 is not registered.\n")
	if got := parseSignalAccounts(raw); len(got) != 0 {
		t.Fatalf("parseSignalAccounts() = %#v, want no accounts from error output", got)
	}
}

func TestParseSignalAccountsAcceptsJSONPhoneNumbers(t *testing.T) {
	got := parseSignalAccounts([]byte(`[{"number":"+15551230000"}]`))
	if len(got) != 1 || got[0] != "+15551230000" {
		t.Fatalf("parseSignalAccounts() = %#v, want +15551230000", got)
	}
}

// The probe reads CombinedOutput, so anything signal-cli writes to stderr
// lands in the same buffer as its --output=json payload. This particular WARN
// is emitted once receiving has stalled for a few days, which made the failure
// self-latching in production: the stall produced the warning, the warning
// broke the whole-buffer decode, the empty result parked the bridge on
// needs_reauth, and a parked bridge never receives anything again. signal-cli
// itself was healthy throughout -- the same command by hand returned the
// account with exit status 0.
func TestParseSignalAccountsSurvivesStderrNoiseBeforeJSON(t *testing.T) {
	raw := []byte("WARN  AccountHelper - Messages have been last received 8 days ago. " +
		"The Signal protocol expects that incoming messages are regularly received.\n" +
		`[{"number":"+15551230000"}]` + "\n")
	got := parseSignalAccounts(raw)
	if len(got) != 1 || got[0] != "+15551230000" {
		t.Fatalf("parseSignalAccounts() = %#v, want +15551230000 despite the WARN line", got)
	}
}

func TestParseSignalAccountsSurvivesStderrNoiseAroundWrappedJSON(t *testing.T) {
	raw := []byte("INFO  Manager - Starting up\n" +
		`{"accounts":[{"number":"+16506303657"}],"version":2}` + "\n" +
		"WARN  AccountHelper - Messages have been last received 8 days ago.\n")
	got := parseSignalAccounts(raw)
	if len(got) != 1 || got[0] != "+16506303657" {
		t.Fatalf("parseSignalAccounts() = %#v, want +16506303657 despite surrounding noise", got)
	}
}

func TestBridgeSendTextRunsDaemonRPC(t *testing.T) {
	t.Setenv("OPENMESSAGES_MY_NAME", "")
	success, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read success fixture: %v", err)
	}
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     nil,
		logger:    zerolog.Nop(),
		callbacks: Callbacks{},
	}

	originalNow := now
	defer func() { now = originalNow }()

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage(success), nil
	})
	// Deliberately offset wall clock so the test proves SendText uses Signal's returned timestamp.
	now = func() time.Time { return time.UnixMilli(1700000005999) }

	msg, err := bridge.SendText("signal:+15551234567", "hello from signal", "signal:quoted")
	if err != nil {
		t.Fatalf("SendText(): %v", err)
	}
	wantParams := map[string]any{
		"account":    "+15551230000",
		"message":    "hello from signal",
		"recipients": []string{"+15551234567"},
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}
	if msg.MessageID != "signal:1700000000123" ||
		msg.SourceID != "1700000000123" ||
		msg.ConversationID != "signal:+15551234567" ||
		msg.SenderName != "Me" ||
		msg.SenderNumber != "+15551230000" ||
		msg.Body != "hello from signal" ||
		msg.TimestampMS != 1700000000123 ||
		msg.Status != "sent" ||
		!msg.IsFromMe ||
		msg.ReplyToID != "signal:quoted" ||
		msg.SourcePlatform != "signal" {
		t.Fatalf("SendText() message = %+v, want canonical Signal timestamp identity", msg)
	}
}

func TestBridgeSendTextRejectsMissingTimestampOutput(t *testing.T) {
	zeroTS, err := os.ReadFile(filepath.Join("testdata", "send-media-zero-timestamp.json"))
	if err != nil {
		t.Fatalf("read zero-timestamp fixture: %v", err)
	}
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}
	for _, tc := range []struct {
		name string
		out  []byte
	}{
		{name: "zero timestamp json", out: zeroTS},
		{name: "non-json stdout", out: []byte("ok")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
				return json.RawMessage(tc.out), nil
			})
			if _, err := bridge.SendText("signal:+15551234567", "hello", ""); err == nil {
				t.Fatalf("SendText(%s) succeeded, want timestamp parse error", tc.name)
			}
		})
	}
}

func TestBridgeSendTextRequestRunsJSONSendAndReturnsSignalTimestamp(t *testing.T) {
	success, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read success fixture: %v", err)
	}
	tests := []struct {
		name           string
		conversationID string
		wantTarget     map[string]any
	}{
		{
			name:           "recipient",
			conversationID: "signal:+15551234567",
			wantTarget: map[string]any{
				"account":    "+15551230000",
				"message":    "hello from durable Signal",
				"recipients": []string{"+15551234567"},
			},
		},
		{
			name:           "group",
			conversationID: "signal-group:test-group",
			wantTarget: map[string]any{
				"account": "+15551230000",
				"message": "hello from durable Signal",
				"groupId": "test-group",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &Bridge{
				account:   "+15551230000",
				connected: true,
				configDir: t.TempDir(),
				logger:    zerolog.Nop(),
			}
			var capturedMethod string
			var capturedParams map[string]any
			installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
				capturedMethod = method
				capturedParams = maps.Clone(params)
				return success, nil
			})

			timestamp, err := bridge.SendTextRequest(tc.conversationID, "  hello from durable Signal  ", ReplyTarget{})
			if err != nil {
				t.Fatalf("SendTextRequest(): %v", err)
			}
			if timestamp != 1700000000123 {
				t.Fatalf("SendTextRequest() timestamp = %d, want 1700000000123", timestamp)
			}
			if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, tc.wantTarget) {
				t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, tc.wantTarget)
			}
		})
	}
}

func TestBridgeSendTextRequestIncludesSignalQuoteArguments(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal:+15551234567"
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:reply-1",
		ConversationID: conversationID,
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "quoted body",
		TimestampMS:    1700000000123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed reply target: %v", err)
	}
	success, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read success fixture: %v", err)
	}
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return success, nil
	})

	if _, err := bridge.SendTextRequest(conversationID, "replying", ReplyTarget{RemoteID: "signal:reply-1"}); err != nil {
		t.Fatalf("SendTextRequest(): %v", err)
	}
	wantParams := map[string]any{
		"account":        "+15551230000",
		"message":        "replying",
		"quoteTimestamp": int64(1700000000123),
		"quoteAuthor":    "+15551234567",
		"quoteMessage":   "quoted body",
		"recipients":     []string{"+15551234567"},
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}
}

func TestBridgeSendTextRequestClassifiesStructuredAndOpaqueFailures(t *testing.T) {
	allFailedWithNetwork, err := os.ReadFile(filepath.Join("testdata", "send-media-all-recipients-failed.json"))
	if err != nil {
		t.Fatalf("read all-failed fixture: %v", err)
	}
	confirmedFailed, err := os.ReadFile(filepath.Join("testdata", "send-media-invalid-pre-key.json"))
	if err != nil {
		t.Fatalf("read invalid-pre-key fixture: %v", err)
	}
	malformed, err := os.ReadFile(filepath.Join("testdata", "send-media-unparseable.txt"))
	if err != nil {
		t.Fatalf("read malformed fixture: %v", err)
	}
	tests := []struct {
		name              string
		output            json.RawMessage
		commandErr        error
		wantNotDispatched bool
		wantDiagnostics   []string
	}{
		{
			name:              "all recipients failed with NETWORK_FAILURE stays uncertain",
			commandErr:        newDaemonRPCError("exit status 1", allFailedWithNetwork),
			wantNotDispatched: false,
			wantDiagnostics:   []string{"exit status 1", "NETWORK_FAILURE"},
		},
		{
			name:              "all recipients confirmed unsent without NETWORK_FAILURE",
			commandErr:        newDaemonRPCError("exit status 1", confirmedFailed),
			wantNotDispatched: true,
			wantDiagnostics:   []string{"exit status 1", "INVALID_PRE_KEY_FAILURE"},
		},
		{
			name:            "malformed successful output",
			output:          malformed,
			wantDiagnostics: []string{"decode Signal media send JSON"},
		},
		{
			name:            "opaque nonzero failure",
			commandErr:      errors.New("exit status 2: signal-cli transport failed"),
			wantDiagnostics: []string{"exit status 2", "signal-cli transport failed"},
		},
		{
			name:            "timeout despite confirmed all-failed output",
			commandErr:      errors.Join(context.DeadlineExceeded, newDaemonRPCError(context.DeadlineExceeded.Error(), confirmedFailed)),
			wantDiagnostics: []string{"context deadline exceeded", "INVALID_PRE_KEY_FAILURE"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &Bridge{
				account:   "+15551230000",
				connected: true,
				configDir: t.TempDir(),
				logger:    zerolog.Nop(),
			}
			installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
				return tc.output, tc.commandErr
			})

			_, err := bridge.SendTextRequest("signal:+15551234567", "hello", ReplyTarget{})
			if err == nil || !IsCommandError(err) {
				t.Fatalf("SendTextRequest() error = %v (%T), want CommandError", err, err)
			}
			if got := IsSendNotDispatchedError(err); got != tc.wantNotDispatched {
				t.Fatalf("IsSendNotDispatchedError() = %v, want %v for %v", got, tc.wantNotDispatched, err)
			}
			for _, diagnostic := range tc.wantDiagnostics {
				if !strings.Contains(err.Error(), diagnostic) {
					t.Fatalf("SendTextRequest() error = %q, want diagnostic %q", err, diagnostic)
				}
			}
		})
	}
}

func TestBridgeSendTextRequestSucceedsOnMixedRecipientResults(t *testing.T) {
	mixed, err := os.ReadFile(filepath.Join("testdata", "send-media-mixed-results.json"))
	if err != nil {
		t.Fatalf("read mixed-results fixture: %v", err)
	}
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}

	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return mixed, nil
	})

	timestamp, err := bridge.SendTextRequest("signal-group:test-group", "hello group", ReplyTarget{})
	if err != nil {
		t.Fatalf("SendTextRequest() on mixed results = %v, want success", err)
	}
	if timestamp != 1700000000678 {
		t.Fatalf("SendTextRequest() timestamp = %d, want 1700000000678", timestamp)
	}
}

func TestParseSignalSendResultPreservesMediaFixtures(t *testing.T) {
	tests := []struct {
		name          string
		fixture       string
		want          int64
		wantErr       string
		wantAllFailed bool
	}{
		{
			name:    "success",
			fixture: "send-media-success.json",
			want:    1700000000123,
		},
		{
			// NETWORK_FAILURE means dispatch over the wire is uncertain even when
			// zero recipients reported SUCCESS, so safe non-retry handling applies.
			name:          "network failure keeps dispatch uncertain",
			fixture:       "send-media-all-recipients-failed.json",
			want:          1700000000456,
			wantErr:       "Signal media send failed for recipient 0: UNREGISTERED_FAILURE, recipient 1: NETWORK_FAILURE",
			wantAllFailed: false,
		},
		{
			name:          "all recipients failed with invalid pre-key",
			fixture:       "send-media-invalid-pre-key.json",
			want:          1700000000555,
			wantErr:       "Signal media send failed for recipient 0: INVALID_PRE_KEY_FAILURE",
			wantAllFailed: true,
		},
		{
			// Mixed results return the timestamp ALONGSIDE the recipient error so
			// callers can honor signal-cli's exit-0 semantics (>=1 success means
			// the message went out).
			name:    "mixed success and failure",
			fixture: "send-media-mixed-results.json",
			want:    1700000000678,
			wantErr: "Signal media send failed for recipient 1: UNREGISTERED_FAILURE",
		},
		{
			// signal-cli WARN/JVM stderr noise rides CombinedOutput around the JSON
			// on fully successful sends; the decoder must fall back to a per-line
			// scan instead of failing the whole send.
			name:    "stderr noise around success JSON",
			fixture: "send-media-stderr-noise.txt",
			want:    1700000000123,
		},
		{
			name:    "zero timestamp",
			fixture: "send-media-zero-timestamp.json",
			wantErr: "Signal media send result has no valid timestamp",
		},
		{
			name:    "missing timestamp",
			fixture: "send-media-missing-timestamp.json",
			wantErr: "Signal media send result has no valid timestamp",
		},
		{
			name:    "empty recipient results",
			fixture: "send-media-empty-results.json",
			wantErr: "Signal media send result has no recipient results",
		},
		{
			name:    "unparseable output",
			fixture: "send-media-unparseable.txt",
			wantErr: "decode Signal media send JSON: invalid character 's' looking for beginning of value",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			output, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			got, err := parseSignalSendResult(output)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("parseSignalSendResult() error = %v, want %q", err, tc.wantErr)
				}
				if got := signalSendConfirmedNotDispatched(err); got != tc.wantAllFailed {
					t.Fatalf("signalSendConfirmedNotDispatched() = %v, want %v for %v", got, tc.wantAllFailed, err)
				}
				if got != tc.want {
					t.Fatalf("parseSignalSendResult() timestamp = %d, want %d alongside error", got, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSignalSendResult() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("parseSignalSendResult() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestBridgeSendMediaRequestStreamsAttachmentAndRemovesTempFileOnSuccess(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}
	content := []byte("streamed-png-bytes")
	output, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read send result fixture: %v", err)
	}

	var capturedMethod string
	var capturedParams map[string]any
	var attachmentPath string
	var attachmentContent []byte
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		if atts, _ := params["attachments"].([]string); len(atts) > 0 {
			attachmentPath = atts[0]
			var readErr error
			attachmentContent, readErr = os.ReadFile(attachmentPath)
			if readErr != nil {
				return nil, readErr
			}
		}
		return output, nil
	})

	timestamp, err := bridge.SendMediaRequest(
		"signal:a1a98e48-7fa6-402e-9f62-b687098fed68",
		bytes.NewBuffer(content),
		int64(len(content)),
		"photo.png",
		"image/png",
		"signal photo",
		ReplyTarget{},
	)
	if err != nil {
		t.Fatalf("SendMediaRequest(): %v", err)
	}
	if timestamp != 1700000000123 {
		t.Fatalf("SendMediaRequest() timestamp = %d, want 1700000000123", timestamp)
	}
	if !bytes.Equal(attachmentContent, content) {
		t.Fatalf("streamed attachment = %q, want %q", attachmentContent, content)
	}
	if attachmentPath == "" {
		t.Fatal("daemon received no attachment path")
	}
	// signal-cli names the attachment after the path's base name, so the
	// recipient sees the sender's filename only if the staged file keeps it.
	assertStagedSignalAttachment(t, bridge.configDir, attachmentPath, "photo.png")
	assertStagedSignalAttachmentRemoved(t, bridge.configDir, attachmentPath)
	wantParams := map[string]any{
		"account":     "+15551230000",
		"message":     "signal photo",
		"attachments": []string{attachmentPath},
		"recipients":  []string{"a1a98e48-7fa6-402e-9f62-b687098fed68"},
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}
}

func TestBridgeSendMediaRequestClassifiesStructuredAndOpaqueFailures(t *testing.T) {
	allFailedWithNetwork, err := os.ReadFile(filepath.Join("testdata", "send-media-all-recipients-failed.json"))
	if err != nil {
		t.Fatalf("read all-failed fixture: %v", err)
	}
	confirmedFailed, err := os.ReadFile(filepath.Join("testdata", "send-media-invalid-pre-key.json"))
	if err != nil {
		t.Fatalf("read invalid-pre-key fixture: %v", err)
	}
	malformed, err := os.ReadFile(filepath.Join("testdata", "send-media-unparseable.txt"))
	if err != nil {
		t.Fatalf("read malformed fixture: %v", err)
	}
	tests := []struct {
		name              string
		output            json.RawMessage
		commandErr        error
		wantNotDispatched bool
		wantDiagnostics   []string
	}{
		{
			name:              "all recipients failed with NETWORK_FAILURE stays uncertain",
			commandErr:        newDaemonRPCError("exit status 1", allFailedWithNetwork),
			wantNotDispatched: false,
			wantDiagnostics:   []string{"exit status 1", "NETWORK_FAILURE"},
		},
		{
			name:              "all recipients confirmed unsent without NETWORK_FAILURE",
			commandErr:        newDaemonRPCError("exit status 1", confirmedFailed),
			wantNotDispatched: true,
			wantDiagnostics:   []string{"exit status 1", "INVALID_PRE_KEY_FAILURE"},
		},
		{
			name:            "malformed successful output",
			output:          malformed,
			wantDiagnostics: []string{"decode Signal media send JSON"},
		},
		{
			name:            "opaque nonzero exit",
			commandErr:      errors.New("exit status 2: signal-cli transport failed"),
			wantDiagnostics: []string{"exit status 2", "signal-cli transport failed"},
		},
		{
			name:            "timeout despite confirmed all-failed output",
			commandErr:      errors.Join(context.DeadlineExceeded, newDaemonRPCError(context.DeadlineExceeded.Error(), confirmedFailed)),
			wantDiagnostics: []string{"context deadline exceeded", "INVALID_PRE_KEY_FAILURE"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &Bridge{
				account:   "+15551230000",
				connected: true,
				configDir: t.TempDir(),
				logger:    zerolog.Nop(),
			}
			var attachmentPath string
			installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
				if atts, _ := params["attachments"].([]string); len(atts) > 0 {
					attachmentPath = atts[0]
				}
				return tc.output, tc.commandErr
			})

			_, err := bridge.SendMediaRequest(
				"signal:+15551234567",
				strings.NewReader("png-bytes"),
				int64(len("png-bytes")),
				"photo.png",
				"image/png",
				"",
				ReplyTarget{},
			)
			if err == nil || !IsCommandError(err) {
				t.Fatalf("SendMediaRequest() error = %v (%T), want CommandError", err, err)
			}
			if got := IsSendNotDispatchedError(err); got != tc.wantNotDispatched {
				t.Fatalf("IsSendNotDispatchedError() = %v, want %v for %v", got, tc.wantNotDispatched, err)
			}
			for _, diagnostic := range tc.wantDiagnostics {
				if !strings.Contains(err.Error(), diagnostic) {
					t.Fatalf("SendMediaRequest() error = %q, want diagnostic %q", err, diagnostic)
				}
			}
			if attachmentPath == "" {
				t.Fatal("daemon received no attachment path")
			}
			assertStagedSignalAttachment(t, bridge.configDir, attachmentPath, "photo.png")
			assertStagedSignalAttachmentRemoved(t, bridge.configDir, attachmentPath)
		})
	}
}

// signal-cli exits 0 on mixed per-recipient results (it only throws when no
// recipient succeeded), and the pre-M2b legacy path treated exit 0 as a
// successful send. A group send that reached most members must not surface as
// a failure — per-recipient delivery gaps are M5 reconciliation's job.
func TestBridgeSendMediaRequestSucceedsOnMixedRecipientResults(t *testing.T) {
	mixed, err := os.ReadFile(filepath.Join("testdata", "send-media-mixed-results.json"))
	if err != nil {
		t.Fatalf("read mixed-results fixture: %v", err)
	}
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}

	var attachmentPath string
	installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
		if atts, _ := params["attachments"].([]string); len(atts) > 0 {
			attachmentPath = atts[0]
		}
		return mixed, nil
	})

	timestamp, err := bridge.SendMediaRequest(
		"signal:group-id",
		strings.NewReader("png-bytes"),
		int64(len("png-bytes")),
		"photo.png",
		"image/png",
		"group photo",
		ReplyTarget{},
	)
	if err != nil {
		t.Fatalf("SendMediaRequest() on mixed results = %v, want success", err)
	}
	if timestamp != 1700000000678 {
		t.Fatalf("SendMediaRequest() timestamp = %d, want 1700000000678", timestamp)
	}
	if attachmentPath == "" {
		t.Fatal("daemon received no attachment path")
	}
	assertStagedSignalAttachment(t, bridge.configDir, attachmentPath, "photo.png")
	assertStagedSignalAttachmentRemoved(t, bridge.configDir, attachmentPath)
}

// assertStagedSignalAttachment checks that the path handed to signal-cli is
// <configDir>/outgoing-attachments/signal-*/<wantName>: one per-send
// directory directly under the cache, holding a file with the sanitized name.
func assertStagedSignalAttachment(t *testing.T, configDir, attachmentPath, wantName string) {
	t.Helper()
	if got := filepath.Base(attachmentPath); got != wantName {
		t.Fatalf("signal-cli attachment base name = %q, want %q (path %q)", got, wantName, attachmentPath)
	}
	sendDir := filepath.Dir(attachmentPath)
	cacheDir := filepath.Join(configDir, signalOutgoingAttachmentDir)
	if filepath.Dir(sendDir) != cacheDir {
		t.Fatalf("staged attachment %q is not in a per-send directory directly under %q", attachmentPath, cacheDir)
	}
	if !strings.HasPrefix(filepath.Base(sendDir), signalSendDirPrefix) {
		t.Fatalf("per-send directory %q lacks the %q prefix", sendDir, signalSendDirPrefix)
	}
}

// assertStagedSignalAttachmentRemoved checks that a finished send left neither
// its file nor its per-send directory behind.
func assertStagedSignalAttachmentRemoved(t *testing.T, configDir, attachmentPath string) {
	t.Helper()
	if _, err := os.Stat(attachmentPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged attachment still exists after the send: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(attachmentPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("per-send directory still exists after the send: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(configDir, signalOutgoingAttachmentDir))
	if err != nil {
		t.Fatalf("read outgoing attachment directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("outgoing attachment directory holds %d entries after the send, want none", len(entries))
	}
}

// A hostile or awkward filename must still reach signal-cli as a plain base
// name inside the send's own directory: no traversal out of the cache, no
// control characters, no name the file system rejects.
func TestBridgeSendMediaRequestSanitizesAttachmentFilename(t *testing.T) {
	output, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read send result fixture: %v", err)
	}
	longStem := strings.Repeat("a", 300)
	longMultibyte := strings.Repeat("é", 200) // 400 bytes
	tests := []struct {
		name     string
		filename string
		want     string
	}{
		{name: "original name kept", filename: "Quarterly Briefing (Final) 2026.pdf", want: "Quarterly Briefing (Final) 2026.pdf"},
		{name: "unicode kept", filename: "résumé 日本.pdf", want: "résumé 日本.pdf"},
		{name: "parent traversal", filename: "../../x.pdf", want: "x.pdf"},
		{name: "absolute path", filename: "/etc/passwd", want: "passwd"},
		{name: "windows traversal", filename: `..\..\x.pdf`, want: "x.pdf"},
		{name: "mixed separators", filename: `a/b\c.pdf`, want: "c.pdf"},
		{name: "empty", filename: "", want: "attachment"},
		{name: "whitespace", filename: "   ", want: "attachment"},
		{name: "dot", filename: ".", want: "attachment"},
		{name: "dot dot", filename: "..", want: "attachment"},
		{name: "trailing separator", filename: "dir/", want: "attachment"},
		{name: "trailing dot dot", filename: "a/..", want: "attachment"},
		{name: "control characters", filename: "re\x00port\n\t.pdf", want: "report.pdf"},
		{name: "surrounding space", filename: "  notes.txt  ", want: "notes.txt"},
		{name: "long name keeps extension", filename: longStem + ".pdf", want: longStem[:maxSignalAttachmentNameBytes-len(".pdf")] + ".pdf"},
		{name: "long multibyte name stays valid UTF-8", filename: longMultibyte + ".pdf", want: strings.Repeat("é", 125) + ".pdf"},
		{name: "cut after a space drops it", filename: strings.Repeat("a", 254) + " " + strings.Repeat("b", 10), want: strings.Repeat("a", 254)},
		{name: "cut after a no-break space drops it", filename: strings.Repeat("a", 253) + "\u00a0" + strings.Repeat("b", 10), want: strings.Repeat("a", 253)},
		{name: "dropped long extension and cut after a space", filename: strings.Repeat("a", 254) + " ." + strings.Repeat("b", 70), want: strings.Repeat("a", 254)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &Bridge{
				account:   "+15551230000",
				connected: true,
				configDir: t.TempDir(),
				logger:    zerolog.Nop(),
			}
			var attachmentPath string
			var attachmentContent []byte
			installDaemonMediaSendForTest(bridge, output, &attachmentPath, &attachmentContent)

			if _, err := bridge.SendMediaRequest(
				"signal:+15551234567",
				strings.NewReader("pdf-bytes"),
				int64(len("pdf-bytes")),
				tc.filename,
				"application/pdf",
				"",
				ReplyTarget{},
			); err != nil {
				t.Fatalf("SendMediaRequest(%q): %v", tc.filename, err)
			}
			if !utf8.ValidString(filepath.Base(attachmentPath)) {
				t.Fatalf("staged name %q is not valid UTF-8", filepath.Base(attachmentPath))
			}
			if n := len(filepath.Base(attachmentPath)); n > maxSignalAttachmentNameBytes {
				t.Fatalf("staged name is %d bytes, over the %d-byte limit", n, maxSignalAttachmentNameBytes)
			}
			assertStagedSignalAttachment(t, bridge.configDir, attachmentPath, tc.want)
			if string(attachmentContent) != "pdf-bytes" {
				t.Fatalf("signal-cli read %q, want pdf-bytes", attachmentContent)
			}
			assertStagedSignalAttachmentRemoved(t, bridge.configDir, attachmentPath)
		})
	}
}

// Two sends of the same filename must not share or overwrite a staged file.
func TestBridgeSendMediaStagesSameFilenameInSeparateDirectories(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}
	output, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read send result fixture: %v", err)
	}
	installDaemonMediaSendForTest(bridge, output, nil, nil)

	// The legacy path retains each successful file for local download.
	first, err := bridge.SendMedia("signal:+15551234567", []byte("first"), "same.pdf", "application/pdf", "", "")
	if err != nil {
		t.Fatalf("first SendMedia(): %v", err)
	}
	second, err := bridge.SendMedia("signal:+15551234567", []byte("second"), "same.pdf", "application/pdf", "", "")
	if err != nil {
		t.Fatalf("second SendMedia(): %v", err)
	}
	firstPath, err := decodeSignalLocalAttachmentRef(first.MediaID)
	if err != nil {
		t.Fatalf("decode first local attachment: %v", err)
	}
	secondPath, err := decodeSignalLocalAttachmentRef(second.MediaID)
	if err != nil {
		t.Fatalf("decode second local attachment: %v", err)
	}
	if firstPath == secondPath {
		t.Fatalf("both sends staged the same path %q", firstPath)
	}
	for path, want := range map[string]string{firstPath: "first", secondPath: "second"} {
		assertStagedSignalAttachment(t, bridge.configDir, path, "same.pdf")
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read retained attachment %q: %v", path, readErr)
		}
		if string(data) != want {
			t.Fatalf("retained attachment %q = %q, want %q", path, data, want)
		}
	}
}

// The sync echo of a legacy web send swaps the local reference for Signal's
// attachment id and removes the retained copy. It removes only files this
// bridge staged: a per-send file (and its directory, once empty) or a flat
// file from before per-send directories. Anything else a stored MediaID can
// name, such as Signal Desktop's own attachment files, must survive.
func TestCleanupLocalSignalAttachmentRemovesOnlyStagedFiles(t *testing.T) {
	configDir := t.TempDir()
	bridge := &Bridge{configDir: configDir, logger: zerolog.Nop()}
	cacheDir := filepath.Join(configDir, signalOutgoingAttachmentDir)
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		t.Fatalf("create cache dir: %v", err)
	}
	write := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatalf("create dir for %q: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("pdf"), 0600); err != nil {
			t.Fatalf("write %q: %v", path, err)
		}
		return path
	}
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	// A per-send file goes, and so does its emptied directory.
	sendDir := filepath.Join(cacheDir, signalSendDirPrefix+"1")
	nested := write(filepath.Join(sendDir, "report.pdf"))
	bridge.cleanupLocalSignalAttachment(encodeSignalLocalAttachmentRef(nested))
	if exists(nested) || exists(sendDir) {
		t.Fatalf("per-send file or directory survived cleanup (file %v, dir %v)", exists(nested), exists(sendDir))
	}

	// A flat file from before per-send directories goes; the cache stays.
	flat := write(filepath.Join(cacheDir, "signal-123456.pdf"))
	bridge.cleanupLocalSignalAttachment(encodeSignalLocalAttachmentRef(flat))
	if exists(flat) {
		t.Fatal("pre-existing flat attachment survived cleanup")
	}
	if !exists(cacheDir) {
		t.Fatal("cleanup of a flat attachment removed the shared cache directory")
	}

	// A per-send directory that still holds something else is not removed
	// recursively.
	busyDir := filepath.Join(cacheDir, signalSendDirPrefix+"2")
	target := write(filepath.Join(busyDir, "a.pdf"))
	sibling := write(filepath.Join(busyDir, "b.pdf"))
	bridge.cleanupLocalSignalAttachment(encodeSignalLocalAttachmentRef(target))
	if exists(target) || !exists(sibling) || !exists(busyDir) {
		t.Fatalf("cleanup of one file in a non-empty per-send directory: target %v, sibling %v, dir %v; want false, true, true",
			exists(target), exists(sibling), exists(busyDir))
	}

	// Paths this bridge never staged are left alone, files included.
	desktop := write(filepath.Join(t.TempDir(), "Signal", "attachments.noindex", "ab", "abcdef"))
	lookalike := write(filepath.Join(t.TempDir(), signalOutgoingAttachmentDir, signalSendDirPrefix+"3", "x.pdf"))
	victim := write(filepath.Join(configDir, "victim.pdf"))
	tooDeep := write(filepath.Join(cacheDir, signalSendDirPrefix+"4", "sub", "x.pdf"))
	notPerSend := write(filepath.Join(cacheDir, "other", "x.pdf"))
	for _, ref := range []string{
		desktop,
		lookalike,
		filepath.Join(cacheDir, signalSendDirPrefix+"5", "..", "..", "victim.pdf"), // traversal out of the cache
		tooDeep,
		notPerSend,
		cacheDir,
	} {
		bridge.cleanupLocalSignalAttachment(encodeSignalLocalAttachmentRef(ref))
	}
	for name, path := range map[string]string{
		"Signal Desktop attachment":             desktop,
		"look-alike cache outside configDir":    lookalike,
		"traversal target":                      victim,
		"nested below a per-send directory":     tooDeep,
		"directory without the per-send prefix": notPerSend,
		"the cache directory itself":            cacheDir,
	} {
		if !exists(path) {
			t.Errorf("cleanup removed %s at %q", name, path)
		}
	}
}

// The Signal Desktop importer stores signallocal: references to Signal
// Desktop's own attachment files, and an imported row can carry the
// timestamp a sync echo matches. The echo must not delete that file.
func TestSentMessageSyncKeepsAttachmentFilesItDidNotStage(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	desktopFile := filepath.Join(t.TempDir(), "Signal", "attachments.noindex", "ab", "abcdef")
	if err := os.MkdirAll(filepath.Dir(desktopFile), 0700); err != nil {
		t.Fatalf("create desktop attachment dir: %v", err)
	}
	if err := os.WriteFile(desktopFile, []byte("png-bytes"), 0600); err != nil {
		t.Fatalf("write desktop attachment: %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000000123",
		ConversationID: "signal:+15551234567",
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "[Photo]",
		TimestampMS:    1700000000123,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000000123",
		MimeType:       "image/png",
		MediaID:        encodeSignalLocalAttachmentRef(desktopFile),
	}); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551230000","sourceNumber":"+15551230000","timestamp":1700000000123,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","timestamp":1700000000123,"message":"","attachments":[{"contentType":"image/png","id":"remote-attachment-1"}]}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}
	if _, err := os.Stat(desktopFile); err != nil {
		t.Fatalf("sync echo deleted an attachment file the bridge never staged: %v", err)
	}
}

// A long name whose cut lands after a space must not end in whitespace: the
// legacy MediaID trims the path, so a trailing space would leave the stored
// reference naming a file that does not exist, breaking the local download
// and leaking the retained copy.
func installDaemonMediaSendForTest(
	bridge *Bridge,
	response json.RawMessage,
	attachmentPath *string,
	attachmentContent *[]byte,
) {
	installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
		if atts, _ := params["attachments"].([]string); len(atts) > 0 {
			if attachmentPath != nil {
				*attachmentPath = atts[0]
			}
			if attachmentContent != nil {
				data, err := os.ReadFile(atts[0])
				if err != nil {
					return nil, err
				}
				*attachmentContent = data
			}
		}
		return response, nil
	})
}

func TestLegacySendMediaLongFilenameStaysDownloadableAndCleanable(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}
	output, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read send result fixture: %v", err)
	}
	var attachmentPath string
	installDaemonMediaSendForTest(bridge, output, &attachmentPath, nil)

	filename := strings.Repeat("a", 254) + " " + strings.Repeat("b", 10)
	msg, err := bridge.SendMedia("signal:+15551234567", []byte("pdf-bytes"), filename, "application/pdf", "", "")
	if err != nil {
		t.Fatalf("SendMedia(): %v", err)
	}
	assertStagedSignalAttachment(t, bridge.configDir, attachmentPath, strings.Repeat("a", 254))
	stored, err := decodeSignalLocalAttachmentRef(msg.MediaID)
	if err != nil {
		t.Fatalf("decode retained local attachment: %v", err)
	}
	if stored != attachmentPath {
		t.Fatalf("stored MediaID path = %q, want the path signal-cli read %q", stored, attachmentPath)
	}
	data, _, err := bridge.DownloadMedia(msg)
	if err != nil || string(data) != "pdf-bytes" {
		t.Fatalf("DownloadMedia() = %q, %v; want pdf-bytes", data, err)
	}
	bridge.cleanupLocalSignalAttachment(msg.MediaID)
	assertStagedSignalAttachmentRemoved(t, bridge.configDir, attachmentPath)
}

// Web-sent media rows persist the transport timestamp as their MessageID
// ("signal:<ts>"). When history sync later replays the same send as a
// SyncMessage.SentMessage transcript, the exact-identity match must dedupe it —
// otherwise every web-sent media message appears twice after a re-pair.
func TestSentMessageSyncDoesNotDuplicateWebSentMedia(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	success, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read success fixture: %v", err)
	}
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return success, nil
	})

	// Legacy web send with no caption: the persisted body is the attachment
	// placeholder — the case the old body+drift heuristic couldn't be trusted on.
	msg, err := bridge.SendMedia("signal:+15551234567", []byte("png-bytes"), "photo.png", "image/png", "", "")
	if err != nil {
		t.Fatalf("SendMedia(): %v", err)
	}
	if msg.MessageID != "signal:1700000000123" {
		t.Fatalf("web-sent media MessageID = %q, want signal:1700000000123", msg.MessageID)
	}
	// The app layer persists the returned message; mirror it.
	if err := store.UpsertMessage(msg); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}
	retainedPath, err := decodeSignalLocalAttachmentRef(msg.MediaID)
	if err != nil {
		t.Fatalf("decode retained local attachment: %v", err)
	}
	assertStagedSignalAttachment(t, bridge.configDir, retainedPath, "photo.png")

	// Signal writes downloaded sync attachments under <configDir>/attachments/<id>
	// before handleSentMessage swaps away from the retained local staging copy.
	storedAttDir := filepath.Join(bridge.configDir, "attachments")
	if err := os.MkdirAll(storedAttDir, 0o700); err != nil {
		t.Fatalf("mkdir storedAttDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(storedAttDir, "remote-attachment-1"), []byte("remote-png-bytes"), 0o600); err != nil {
		t.Fatalf("write stored signal-cli attachment: %v", err)
	}

	// History sync replays the same send as a SentMessage transcript with the
	// same sender timestamp.
	payload := `{"account":"+15551230000","envelope":{"source":"+15551230000","sourceNumber":"+15551230000","timestamp":1700000000123,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","timestamp":1700000000123,"message":"","attachments":[{"contentType":"image/png","id":"remote-attachment-1"}]}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	fromMe := 0
	for _, m := range msgs {
		if m != nil && m.IsFromMe {
			fromMe++
			if m.MessageID != msg.MessageID {
				t.Fatalf("deduped MessageID = %q, want original %q", m.MessageID, msg.MessageID)
			}
		}
	}
	if fromMe != 1 {
		t.Fatalf("outgoing rows after history-sync replay = %d, want exactly 1 (duplicate on re-pair)", fromMe)
	}
	// The echo now serves the attachment from Signal, so the retained copy
	// and its per-send directory are gone.
	assertStagedSignalAttachmentRemoved(t, bridge.configDir, retainedPath)
}

func TestBridgeSendMediaRequestRejectsOversizeReaderBeforeCommand(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}

	called := false
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		called = true
		return nil, nil
	})

	_, err := bridge.SendMediaRequest(
		"signal:+15551234567",
		strings.NewReader("one byte too long"),
		int64(len("one byte too lon")),
		"attachment.bin",
		"application/octet-stream",
		"",
		ReplyTarget{},
	)
	if err == nil || !strings.Contains(err.Error(), "exceeds declared size") {
		t.Fatalf("SendMediaRequest() error = %v, want declared-size error", err)
	}
	if called {
		t.Fatal("daemon was called for an oversize reader")
	}
	entries, readErr := os.ReadDir(filepath.Join(bridge.configDir, "outgoing-attachments"))
	if readErr != nil {
		t.Fatalf("read outgoing attachment directory: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("oversize reader left temporary attachments: %v", entries)
	}
}

func TestSignalCLIExecutableFallsBackToHomebrewPath(t *testing.T) {
	originalOverride := os.Getenv("OPENMESSAGES_SIGNAL_CLI")
	originalLookPath := signalCLILookPath
	originalStat := signalCLIStat
	defer func() {
		if originalOverride == "" {
			_ = os.Unsetenv("OPENMESSAGES_SIGNAL_CLI")
		} else {
			_ = os.Setenv("OPENMESSAGES_SIGNAL_CLI", originalOverride)
		}
		signalCLILookPath = originalLookPath
		signalCLIStat = originalStat
	}()

	_ = os.Unsetenv("OPENMESSAGES_SIGNAL_CLI")
	signalCLILookPath = func(file string) (string, error) {
		return "", os.ErrNotExist
	}
	signalCLIStat = func(name string) (os.FileInfo, error) {
		if name == "/opt/homebrew/bin/signal-cli" {
			return fakeFileInfo{name: "signal-cli"}, nil
		}
		return nil, os.ErrNotExist
	}

	if got := signalCLIExecutable(); got != "/opt/homebrew/bin/signal-cli" {
		t.Fatalf("signalCLIExecutable() = %q, want /opt/homebrew/bin/signal-cli", got)
	}
}

func TestFirstSignalAccountParsesWrappedAccountsJSON(t *testing.T) {
	raw := []byte(`{"accounts":[{"number":"+16506303657","uuid":"abc"}],"version":2}`)
	if got := firstSignalAccount(raw); got != "+16506303657" {
		t.Fatalf("firstSignalAccount() = %q, want +16506303657", got)
	}
}

func TestParseSignalAccountsParsesWrappedAccountsJSON(t *testing.T) {
	raw := []byte(`{"accounts":[{"number":"+16506303657"},{"number":"+15551230000"}],"version":2}`)
	got := parseSignalAccounts(raw)
	want := []string{"+15551230000", "+16506303657"}
	if len(got) != len(want) {
		t.Fatalf("parseSignalAccounts() len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parseSignalAccounts()[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestParseSignalGroupsParsesCLIOutput(t *testing.T) {
	raw := []byte("INFO  AccountHelper - The Signal protocol expects that incoming messages are regularly received.\nId: L3uFclL9x2vlGMKnNURIUnN06p31Y+rY3s9QocxIJnE= Name: Neighborhood Planning Group  Active: true Blocked: false\nId: tcbmDdkjub73sxbN39A0FW4CSnTFlz06Xh1Wk+kWrFQ= Name: Signal Sandbox  Active: true Blocked: false\n")
	got := parseSignalGroups(raw)
	if got["L3uFclL9x2vlGMKnNURIUnN06p31Y+rY3s9QocxIJnE="] != "Neighborhood Planning Group" {
		t.Fatalf("first parsed group = %q", got["L3uFclL9x2vlGMKnNURIUnN06p31Y+rY3s9QocxIJnE="])
	}
	if got["tcbmDdkjub73sxbN39A0FW4CSnTFlz06Xh1Wk+kWrFQ="] != "Signal Sandbox" {
		t.Fatalf("second parsed group = %q", got["tcbmDdkjub73sxbN39A0FW4CSnTFlz06Xh1Wk+kWrFQ="])
	}
}

func TestSignalHistorySyncStatusTracksProgressAndCompletion(t *testing.T) {
	bridge := &Bridge{
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	originalNow := now
	defer func() { now = originalNow }()

	current := time.UnixMilli(1700000000000)
	now = func() time.Time { return current }

	bridge.beginHistorySync()
	snap := bridge.Status()
	if snap.HistorySync == nil || !snap.HistorySync.Running {
		t.Fatalf("expected running history sync snapshot, got %+v", snap.HistorySync)
	}
	if snap.HistorySync.ImportedConversations != 0 || snap.HistorySync.ImportedMessages != 0 {
		t.Fatalf("unexpected initial history sync counts: %+v", snap.HistorySync)
	}

	bridge.recordHistorySyncProgress(true, true)
	snap = bridge.Status()
	if snap.HistorySync == nil {
		t.Fatal("expected history sync snapshot after progress")
	}
	if snap.HistorySync.ImportedConversations != 1 || snap.HistorySync.ImportedMessages != 1 {
		t.Fatalf("unexpected imported counts: %+v", snap.HistorySync)
	}

	current = current.Add(historySyncQuietAfter + time.Second)
	snap = bridge.Status()
	if snap.HistorySync == nil || snap.HistorySync.Running {
		t.Fatalf("expected completed history sync snapshot, got %+v", snap.HistorySync)
	}
	if snap.HistorySync.CompletedAt == 0 {
		t.Fatalf("expected completed_at on %+v", snap.HistorySync)
	}
}

func TestReceiveWALIsClearedAfterSuccessfulBatch(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	configDir := t.TempDir()
	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: configDir}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"hi from wal"}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	// WAL must be gone after a successful batch.
	if _, err := os.Stat(bridge.receiveWALPath()); !os.IsNotExist(err) {
		t.Fatalf("expected WAL to be removed, got err=%v", err)
	}

	msgs, _ := store.GetMessagesByConversation("signal:+15551234567", 10)
	if len(msgs) != 1 || msgs[0].Body != "hi from wal" {
		t.Fatalf("batch not ingested: %+v", msgs)
	}
}

func TestDrainReceiveWALRecoversPendingBatch(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	configDir := t.TempDir()
	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: configDir}

	// Simulate a crash: WAL contains an unprocessed payload (two lines),
	// no DB row exists yet, and drainReceiveWAL runs on the next startup.
	payload1 := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000000111,"dataMessage":{"timestamp":1700000000111,"message":"first"}}}`
	payload2 := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000000222,"dataMessage":{"timestamp":1700000000222,"message":"second"}}}`
	if err := appendReceiveWAL(bridge.receiveWALPath(), "+15551230000", []byte(payload1+"\n"+payload2+"\n")); err != nil {
		t.Fatalf("appendReceiveWAL(): %v", err)
	}

	bridge.drainReceiveWAL("+15551230000")

	// WAL is removed after drain.
	if _, err := os.Stat(bridge.receiveWALPath()); !os.IsNotExist(err) {
		t.Fatalf("expected WAL to be removed after drain, got err=%v", err)
	}

	msgs, _ := store.GetMessagesByConversation("signal:+15551234567", 10)
	if len(msgs) != 2 {
		t.Fatalf("want 2 replayed messages, got %d: %+v", len(msgs), msgs)
	}
}

func TestDrainReceiveWALReteesIngressReplay(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
	payload := []byte(`{"account":"+15551230000","envelope":{"source":"+15551234567","timestamp":1700000000111,"dataMessage":{"timestamp":1700000000111,"message":"replayed"}}}`)
	var observedAccounts []string
	var observedLines [][]byte
	unregister := bridge.ObserveIngress(func(account string, line []byte, _ string, _ string) {
		observedAccounts = append(observedAccounts, account)
		observedLines = append(observedLines, bytes.Clone(line))
	})
	defer unregister()

	if processed, err := bridge.processReceiveLine("+15551230000", payload, false); err != nil || !processed {
		t.Fatalf("processReceiveLine(live) = (%v, %v), want (true, nil)", processed, err)
	}
	if err := appendReceiveWAL(bridge.receiveWALPath(), "+15551230000", append(bytes.Clone(payload), '\n')); err != nil {
		t.Fatalf("appendReceiveWAL(): %v", err)
	}
	bridge.drainReceiveWAL("+15551230000")

	if len(observedLines) != 2 {
		t.Fatalf("ingress observer calls = %d, want live + WAL replay", len(observedLines))
	}
	for index := range observedLines {
		if observedAccounts[index] != "+15551230000" || !bytes.Equal(observedLines[index], payload) {
			t.Fatalf("observer[%d] = (%q, %s), want resolved account and byte-identical line", index, observedAccounts[index], observedLines[index])
		}
	}
	messages, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("legacy messages after replay = %d, want one", len(messages))
	}
}

func TestProcessReceiveLineCapturesResolvedContactAddresses(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const (
		account        = "+15551230000"
		sourceACI      = "9f4b50e3-ebf2-413c-a856-161756a6161a"
		resolvedSource = "+15551234567"
		destinationACI = "7a81fd95-20f1-4437-86e2-d5c93ba18851"
		resolvedTarget = "+15557654321"
	)
	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
		contactByACI: map[string]string{
			sourceACI:      resolvedSource,
			destinationACI: resolvedTarget,
		},
	}
	type observation struct {
		account             string
		line                []byte
		resolvedSource      string
		resolvedDestination string
	}
	var observations []observation
	unregister := bridge.ObserveIngress(func(account string, line []byte, resolvedSource string, resolvedDestination string) {
		observations = append(observations, observation{
			account:             account,
			line:                bytes.Clone(line),
			resolvedSource:      resolvedSource,
			resolvedDestination: resolvedDestination,
		})
	})
	defer unregister()

	incoming := []byte(`{"account":"+15551230000","envelope":{"sourceName":"Taylor","sourceServiceId":"9f4b50e3-ebf2-413c-a856-161756a6161a","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"incoming"}}}`)
	outgoing := []byte(`{"account":"+15551230000","envelope":{"timestamp":1700000000222,"syncMessage":{"sentMessage":{"timestamp":1700000000222,"message":"outgoing","destinationServiceId":"7a81fd95-20f1-4437-86e2-d5c93ba18851"}}}}`)
	for _, line := range [][]byte{incoming, outgoing} {
		processed, err := bridge.processReceiveLine(account, line, false)
		if err != nil || !processed {
			t.Fatalf("processReceiveLine() = (%v, %v), want (true, nil)", processed, err)
		}
	}

	if len(observations) != 2 {
		t.Fatalf("observations = %d, want 2", len(observations))
	}
	wants := []observation{
		{account: account, line: incoming, resolvedSource: resolvedSource},
		{account: account, line: outgoing, resolvedDestination: resolvedTarget},
	}
	for index, want := range wants {
		got := observations[index]
		if got.account != want.account || !bytes.Equal(got.line, want.line) ||
			got.resolvedSource != want.resolvedSource || got.resolvedDestination != want.resolvedDestination {
			t.Fatalf("observation[%d] = %+v, want %+v", index, got, want)
		}
	}
}

func TestResolveContactAddressAtCaptureIsReadOnly(t *testing.T) {
	const aci = "9f4b50e3-ebf2-413c-a856-161756a6161a"
	contacts := map[string]string{aci: "+15551234567"}
	bridge := &Bridge{contactByACI: contacts}
	commandCalls := 0
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		commandCalls++
		return json.RawMessage(`[{"number":"+15557654321","uuid":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}]`), nil
	})

	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "absent", want: ""},
		{name: "e164", value: "+15550000000", want: "+15550000000"},
		{name: "cached ACI", value: aci, want: "+15551234567"},
		{name: "unresolved ACI", value: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := bridge.resolveContactAddressAtCapture(tc.value); got != tc.want {
				t.Fatalf("resolveContactAddressAtCapture(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
	if len(contacts) != 1 || contacts[aci] != "+15551234567" {
		t.Fatalf("contact cache mutated during capture resolution: %+v", contacts)
	}
	if commandCalls != 0 {
		t.Fatalf("capture resolution ran signal-cli %d times, want no commands", commandCalls)
	}
}

func TestProcessReceiveLineCapturesBeforeRecoveryGuard(t *testing.T) {
	bridge := &Bridge{logger: zerolog.Nop(), configDir: t.TempDir()}
	payload := []byte(`{"account":"+15551230000","envelope":{"sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"missing source"}}}`)
	v2Store, err := sqlite.Open(filepath.Join(t.TempDir(), "v2.sqlite3"))
	if err != nil {
		t.Fatalf("sqlite.Open(): %v", err)
	}
	defer v2Store.Close()
	if err := v2Store.UpsertAccount(sqlite.Account{
		AccountID:   "signal-primary",
		BridgeKey:   "signal_cli",
		Mode:        sqlite.AccountModeLive,
		Enabled:     true,
		ConfigJSON:  `{}`,
		CreatedAtMS: 1_700_000_000_000,
		UpdatedAtMS: 1_700_000_000_000,
	}); err != nil {
		t.Fatalf("UpsertAccount(): %v", err)
	}
	messages, err := sqlite.NewMessageRepository(v2Store, func() time.Time {
		return time.UnixMilli(1_700_000_000_000)
	})
	if err != nil {
		t.Fatalf("NewMessageRepository(): %v", err)
	}
	var observedAccount string
	var observedLine []byte
	var appendErr error
	unregister := bridge.ObserveIngress(func(account string, line []byte, _ string, _ string) {
		observedAccount = account
		observedLine = bytes.Clone(line)
		_, appendErr = messages.AppendInbox(context.Background(), sqlite.InboxRecord{
			InboxID:      "missing-source-inbox",
			AccountID:    "signal-primary",
			Generation:   1,
			DedupeKey:    "missing-source-envelope",
			Codec:        "signal.jsonrpc",
			CodecVersion: 1,
			Payload:      bytes.Clone(line),
		})
	})
	defer unregister()

	processed, err := bridge.processReceiveLine("+15550000000", payload, false)
	if err != nil {
		t.Fatalf("processReceiveLine(): %v", err)
	}
	if processed {
		t.Fatal("processReceiveLine() processed missing-source envelope, want legacy quarantine")
	}
	if observedAccount != "+15551230000" || !bytes.Equal(observedLine, payload) {
		t.Fatalf("observer = (%q, %s), want resolved account and captured recovery line", observedAccount, observedLine)
	}
	if appendErr != nil {
		t.Fatalf("AppendInbox() from pre-recovery observer: %v", appendErr)
	}
	unprocessed, err := messages.Unprocessed(context.Background())
	if err != nil {
		t.Fatalf("Unprocessed(): %v", err)
	}
	if len(unprocessed) != 1 || unprocessed[0].InboxID != "missing-source-inbox" ||
		!bytes.Equal(unprocessed[0].Payload, payload) {
		t.Fatalf("durable recovery frame = %+v, want one byte-identical inbox row", unprocessed)
	}
}

func TestProcessReceiveLineRecoversIngressObserverPanicAndPreservesLegacy(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
	payload := []byte(`{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"legacy survives"}}}`)
	unregister := bridge.ObserveIngress(func(_ string, line []byte, _ string, _ string) {
		line[0] = 'X'
		panic("sink panic")
	})
	defer unregister()

	processed, err := bridge.processReceiveLine("+15551230000", payload, false)
	if err != nil || !processed {
		t.Fatalf("processReceiveLine() = (%v, %v), want (true, nil)", processed, err)
	}
	if payload[0] != '{' {
		t.Fatalf("observer mutated receive line: %q", payload)
	}
	messages, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(messages) != 1 || messages[0].Body != "legacy survives" {
		t.Fatalf("legacy messages after observer panic = %+v, want stored message", messages)
	}
}

func TestHandleReceiveOutputStoresIncomingSignalMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"hi from signal","mentions":[{"number":"+15551230000"}]}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	convo, err := store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo.Name != "Taylor" || convo.SourcePlatform != "signal" {
		t.Fatalf("unexpected conversation %+v", convo)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "hi from signal" {
		t.Fatalf("body = %q", msgs[0].Body)
	}
	if !msgs[0].MentionsMe {
		t.Fatalf("expected mentions_me on %+v", msgs[0])
	}
}

func TestHandleReceiveOutputStoresIncomingSignalMessageFromSourceServiceID(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{"9f4b50e3-ebf2-413c-a856-161756a6161a": "+15551234567"},
	}

	payload := `{"account":"+15551230000","envelope":{"sourceName":"Taylor","sourceServiceId":"9f4b50e3-ebf2-413c-a856-161756a6161a","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"hi from service id"}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	convo, err := store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo == nil {
		t.Fatal("expected direct conversation")
	}
	if convo.Name != "Taylor" || convo.SourcePlatform != "signal" {
		t.Fatalf("unexpected conversation %+v", convo)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].SenderNumber != "+15551234567" {
		t.Fatalf("sender number = %q, want +15551234567", msgs[0].SenderNumber)
	}
	if msgs[0].Body != "hi from service id" {
		t.Fatalf("body = %q", msgs[0].Body)
	}
}

func TestHandleReceiveOutputQuarantinesMalformedSignalPayloadAndRequestsRecoverySync(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	originalNow := now
	defer func() {
		now = originalNow
	}()

	var syncCalls atomic.Int32
	installDaemonCallForTest(bridge, func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
		if method == "sendSyncRequest" {
			syncCalls.Add(1)
		}
		return json.RawMessage("{}"), nil
	})
	now = func() time.Time { return time.UnixMilli(1700000000123) }

	if err := bridge.handleReceiveOutput("+15551230000", []byte("{not json}\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	waitForCondition(t, 2*time.Second, func() bool {
		return syncCalls.Load() == 1
	})

	recoveryLog, err := os.ReadFile(filepath.Join(bridge.configDir, "signal-receive-recovery.ndjson"))
	if err != nil {
		t.Fatalf("ReadFile(recovery): %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(recoveryLog)), "\n")
	if len(lines) != 1 {
		t.Fatalf("got %d recovery records, want 1", len(lines))
	}
	var record signalReceiveRecoveryRecord
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("json.Unmarshal(recovery): %v", err)
	}
	if record.Reason != "unmarshal_failed" {
		t.Fatalf("reason = %q, want unmarshal_failed", record.Reason)
	}
	if record.Account != "+15551230000" {
		t.Fatalf("account = %q, want +15551230000", record.Account)
	}
	if strings.TrimSpace(record.Raw) != "{not json}" {
		t.Fatalf("raw = %q, want original line", record.Raw)
	}
	if record.Error == "" {
		t.Fatal("expected recovery record to include unmarshal error")
	}
	if snap := bridge.Status(); snap.HistorySync == nil || !snap.HistorySync.Running {
		t.Fatalf("expected running history sync after recovery request, got %+v", snap.HistorySync)
	}
}

func TestHandleReceiveOutputIgnoresNonJSONSignalCLIOutput(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	if err := bridge.handleReceiveOutput("+15551230000", []byte("WARN  HikariPool - clock leap detected\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}
	if _, err := os.Stat(filepath.Join(bridge.configDir, "signal-receive-recovery.ndjson")); !os.IsNotExist(err) {
		t.Fatalf("expected no recovery queue file, got err=%v", err)
	}
}

func TestHandleReceiveOutputQuarantinesMissingSignalSourceAndRateLimitsRecoverySync(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	originalNow := now
	defer func() {
		now = originalNow
	}()

	var syncCalls atomic.Int32
	installDaemonCallForTest(bridge, func(_ context.Context, method string, _ map[string]any) (json.RawMessage, error) {
		if method == "sendSyncRequest" {
			syncCalls.Add(1)
		}
		return json.RawMessage("{}"), nil
	})
	now = func() time.Time { return time.UnixMilli(1700000000123) }

	payload := strings.Join([]string{
		`{"account":"+15551230000","envelope":{"sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"first"}}}`,
		`{"account":"+15551230000","envelope":{"timestamp":1700000001123,"dataMessage":{"timestamp":1700000001123,"message":"second"}}}`,
	}, "\n") + "\n"
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload)); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	waitForCondition(t, 2*time.Second, func() bool {
		return syncCalls.Load() == 1
	})

	convos, err := store.ListConversationsByPlatform("signal", 10)
	if err != nil {
		t.Fatalf("ListConversationsByPlatform(): %v", err)
	}
	if len(convos) != 0 {
		t.Fatalf("unexpected stored conversations: %+v", convos)
	}
	recoveryLog, err := os.ReadFile(filepath.Join(bridge.configDir, "signal-receive-recovery.ndjson"))
	if err != nil {
		t.Fatalf("ReadFile(recovery): %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(recoveryLog)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d recovery records, want 2", len(lines))
	}
	for i, line := range lines {
		var record signalReceiveRecoveryRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("json.Unmarshal(recovery[%d]): %v", i, err)
		}
		if record.Reason != "missing_data_message_source" {
			t.Fatalf("reason[%d] = %q, want missing_data_message_source", i, record.Reason)
		}
	}
}

func TestReplayReceiveRecoveryQueueStoresRecoveredSignalMessageAndClearsQueue(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{"9f4b50e3-ebf2-413c-a856-161756a6161a": "+15551234567"},
	}

	record := signalReceiveRecoveryRecord{
		TimestampMS: 1700000000123,
		Account:     "+15551230000",
		Reason:      "missing_data_message_source",
		Raw:         `{"account":"+15551230000","envelope":{"sourceName":"Taylor","sourceServiceId":"9f4b50e3-ebf2-413c-a856-161756a6161a","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"replayed from queue"}}}`,
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("json.Marshal(record): %v", err)
	}
	if err := os.WriteFile(bridge.receiveRecoveryPath(), append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("WriteFile(recovery): %v", err)
	}

	bridge.replayReceiveRecoveryQueue("+15551230000")

	convo, err := store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo.Name != "Taylor" || convo.SourcePlatform != "signal" {
		t.Fatalf("unexpected conversation %+v", convo)
	}
	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "replayed from queue" {
		t.Fatalf("body = %q", msgs[0].Body)
	}
	if _, err := os.Stat(bridge.receiveRecoveryPath()); !os.IsNotExist(err) {
		t.Fatalf("expected recovery queue to be removed, got err=%v", err)
	}
}

func TestReplayReceiveRecoveryQueueKeepsUnresolvedSignalPayloads(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	record := signalReceiveRecoveryRecord{
		TimestampMS: 1700000000123,
		Account:     "+15551230000",
		Reason:      "missing_data_message_source",
		Raw:         `{"account":"+15551230000","envelope":{"timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"still unresolved"}}}`,
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("json.Marshal(record): %v", err)
	}
	if err := os.WriteFile(bridge.receiveRecoveryPath(), append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("WriteFile(recovery): %v", err)
	}

	bridge.replayReceiveRecoveryQueue("+15551230000")

	raw, err := os.ReadFile(bridge.receiveRecoveryPath())
	if err != nil {
		t.Fatalf("ReadFile(recovery): %v", err)
	}
	if strings.TrimSpace(string(raw)) != string(encoded) {
		t.Fatalf("unexpected retained recovery queue: %q", string(raw))
	}
	convos, err := store.ListConversationsByPlatform("signal", 10)
	if err != nil {
		t.Fatalf("ListConversationsByPlatform(): %v", err)
	}
	if len(convos) != 0 {
		t.Fatalf("unexpected stored conversations: %+v", convos)
	}
}

func TestReplayReceiveRecoveryQueueMaterializesMissingIncomingSignalEdit(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	record := signalReceiveRecoveryRecord{
		TimestampMS: 1700000001123,
		Account:     "+15551230000",
		Reason:      "handle_edit_message_failed",
		Raw:         `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000001123,"editMessage":{"targetSentTimestamp":1700000000123,"dataMessage":{"timestamp":1700000001123,"message":"after missing edit"}}}}`,
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("json.Marshal(record): %v", err)
	}
	if err := os.WriteFile(bridge.receiveRecoveryPath(), append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("WriteFile(recovery): %v", err)
	}

	bridge.replayReceiveRecoveryQueue("+15551230000")

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "after missing edit" {
		t.Fatalf("body = %q, want after missing edit", msgs[0].Body)
	}
	if msgs[0].TimestampMS != 1700000000123 {
		t.Fatalf("timestamp = %d, want 1700000000123", msgs[0].TimestampMS)
	}
	if msgs[0].IsFromMe {
		t.Fatal("expected synthesized incoming edit to be incoming")
	}
	if !strings.HasPrefix(msgs[0].SourceID, "missing-edit:") {
		t.Fatalf("source_id = %q, want missing-edit prefix", msgs[0].SourceID)
	}
	if _, err := os.Stat(bridge.receiveRecoveryPath()); !os.IsNotExist(err) {
		t.Fatalf("expected recovery queue to be removed, got err=%v", err)
	}
}

func TestReplayReceiveRecoveryQueueMaterializesMissingSentSignalEdit(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	record := signalReceiveRecoveryRecord{
		TimestampMS: 1700000002123,
		Account:     "+15551230000",
		Reason:      "handle_sent_message_failed",
		Raw:         `{"account":"+15551230000","envelope":{"source":"+15551230000","sourceName":"Me","timestamp":1700000002123,"syncMessage":{"sentMessage":{"destination":"+15551234567","editMessage":{"targetSentTimestamp":1700000000123,"dataMessage":{"timestamp":1700000002123,"message":"edited missing local send"}}}}}}`,
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("json.Marshal(record): %v", err)
	}
	if err := os.WriteFile(bridge.receiveRecoveryPath(), append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("WriteFile(recovery): %v", err)
	}

	bridge.replayReceiveRecoveryQueue("+15551230000")

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "edited missing local send" {
		t.Fatalf("body = %q, want edited missing local send", msgs[0].Body)
	}
	if msgs[0].TimestampMS != 1700000000123 {
		t.Fatalf("timestamp = %d, want 1700000000123", msgs[0].TimestampMS)
	}
	if !msgs[0].IsFromMe || msgs[0].Status != "sent" {
		t.Fatalf("unexpected synthesized sent edit %+v", msgs[0])
	}
	if msgs[0].SenderNumber != "+15551230000" {
		t.Fatalf("sender_number = %q, want account", msgs[0].SenderNumber)
	}
	if !strings.HasPrefix(msgs[0].SourceID, "missing-edit:") {
		t.Fatalf("source_id = %q, want missing-edit prefix", msgs[0].SourceID)
	}
	if _, err := os.Stat(bridge.receiveRecoveryPath()); !os.IsNotExist(err) {
		t.Fatalf("expected recovery queue to be removed, got err=%v", err)
	}
}

func TestHandleReceiveOutputMergesMissingIncomingSignalEditAliasIntoRealMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Taylor",
		LastMessageTS:  1700000001123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:" + signalMissingEditSourceID(conversationID, "+15551234567", 1700000000123),
		ConversationID: conversationID,
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "after edit",
		TimestampMS:    1700000000123,
		Status:         "received",
		IsFromMe:       false,
		SourcePlatform: "signal",
		SourceID:       signalMissingEditSourceID(conversationID, "+15551234567", 1700000000123),
	}); err != nil {
		t.Fatalf("seed missing-edit alias: %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000001123,"dataMessage":{"timestamp":1700000000123,"message":"before edit"}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msgs, err := store.GetMessagesByConversation(conversationID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "after edit" {
		t.Fatalf("body = %q, want after edit", msgs[0].Body)
	}
	if strings.HasPrefix(msgs[0].SourceID, signalMissingEditSourcePrefix) {
		t.Fatalf("source_id = %q, want canonical source id", msgs[0].SourceID)
	}
}

func TestHandleReceiveOutputMergesMissingSentSignalEditAliasIntoRealMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const (
		account        = "+15551230000"
		conversationID = "signal:+15551234567"
		timestampMS    = int64(1700000000123)
	)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "+15551234567",
		LastMessageTS:  timestampMS,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:" + signalMissingEditSourceID(conversationID, account, timestampMS),
		ConversationID: conversationID,
		SenderName:     "Me",
		SenderNumber:   account,
		Body:           "edited outgoing",
		TimestampMS:    timestampMS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       signalMissingEditSourceID(conversationID, account, timestampMS),
	}); err != nil {
		t.Fatalf("seed missing-edit alias: %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551230000","sourceName":"Me","timestamp":1700000001123,"syncMessage":{"sentMessage":{"destination":"+15551234567","timestamp":1700000000123,"message":"before edit"}}}}`
	if err := bridge.handleReceiveOutput(account, []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msgs, err := store.GetMessagesByConversation(conversationID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "edited outgoing" {
		t.Fatalf("body = %q, want edited outgoing", msgs[0].Body)
	}
	if strings.HasPrefix(msgs[0].SourceID, signalMissingEditSourcePrefix) {
		t.Fatalf("source_id = %q, want canonical source id", msgs[0].SourceID)
	}
	if !msgs[0].IsFromMe {
		t.Fatal("expected merged outgoing message to stay outgoing")
	}
}

func TestStatusIncludesReceiveRecoverySnapshot(t *testing.T) {
	bridge := &Bridge{
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	first, err := json.Marshal(signalReceiveRecoveryRecord{
		TimestampMS: 1700000000123,
		Account:     "+15551230000",
		Reason:      "missing_data_message_source",
		Raw:         `{"bad":"first"}`,
	})
	if err != nil {
		t.Fatalf("json.Marshal(first): %v", err)
	}
	second, err := json.Marshal(signalReceiveRecoveryRecord{
		TimestampMS: 1700000001123,
		Account:     "+15551230000",
		Reason:      "handle_data_message_failed",
		Raw:         `{"bad":"second"}`,
	})
	if err != nil {
		t.Fatalf("json.Marshal(second): %v", err)
	}
	if err := os.WriteFile(bridge.receiveRecoveryPath(), append(append(first, '\n'), append(second, '\n')...), 0o600); err != nil {
		t.Fatalf("WriteFile(recovery): %v", err)
	}

	status := bridge.Status()
	if status.ReceiveRecovery == nil {
		t.Fatal("expected receive recovery snapshot")
	}
	if status.ReceiveRecovery.PendingCount != 2 {
		t.Fatalf("pending_count = %d, want 2", status.ReceiveRecovery.PendingCount)
	}
	if status.ReceiveRecovery.LastIssueAt != 1700000001123 {
		t.Fatalf("last_issue_at = %d, want 1700000001123", status.ReceiveRecovery.LastIssueAt)
	}
	if status.ReceiveRecovery.LastIssueReason != "handle_data_message_failed" {
		t.Fatalf("last_issue_reason = %q, want handle_data_message_failed", status.ReceiveRecovery.LastIssueReason)
	}
}

func TestHandleReceiveOutputAdvancesSignalHistorySyncCounts(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}
	bridge.beginHistorySync()

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"hi from signal"}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	snap := bridge.Status()
	if snap.HistorySync == nil {
		t.Fatal("expected history sync snapshot")
	}
	if snap.HistorySync.ImportedConversations != 1 || snap.HistorySync.ImportedMessages != 1 {
		t.Fatalf("unexpected history sync counts: %+v", snap.HistorySync)
	}
}

func TestHandleReceiveOutputStoresIncomingSignalAttachmentID(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"attachments":[{"contentType":"image/png","id":"att-123"}]}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].MediaID != "signalatt:att-123" {
		t.Fatalf("media_id = %q, want signalatt:att-123", msgs[0].MediaID)
	}
	if msgs[0].MimeType != "image/png" {
		t.Fatalf("mime_type = %q, want image/png", msgs[0].MimeType)
	}
}

func TestHandleReceiveOutputStoresPlaceholderForUnsupportedIncomingSignalMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Felix","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"sticker":{"packId":"pack-1"}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "[Sticker]" {
		t.Fatalf("body = %q, want [Sticker]", msgs[0].Body)
	}
}

func TestHandleReceiveOutputUsesCachedSignalGroupNameWhenTitleMissing(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:      store,
		logger:     zerolog.Nop(),
		configDir:  t.TempDir(),
		groupNames: map[string]string{"L3uFclL9x2vlGMKnNURIUnN06p31Y+rY3s9QocxIJnE=": "Neighborhood Planning Group"},
	}

	payload := `{"account":"+15551230000","envelope":{"sourceName":"Michael Thorning","sourceUuid":"d91b5024-f3db-4c82-98f8-2691974d6a9b","timestamp":1700000000123,"dataMessage":{"timestamp":1700000000123,"message":"hello group","groupInfo":{"groupId":"L3uFclL9x2vlGMKnNURIUnN06p31Y+rY3s9QocxIJnE="}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	convo, err := store.GetConversation("signal-group:L3uFclL9x2vlGMKnNURIUnN06p31Y+rY3s9QocxIJnE=")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if !convo.IsGroup {
		t.Fatalf("expected group conversation, got %+v", convo)
	}
	if convo.Name != "Neighborhood Planning Group" {
		t.Fatalf("group name = %q", convo.Name)
	}
}

func TestHandleReceiveOutputAppliesIncomingSignalReactionToTargetMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Taylor",
		LastMessageTS:  1700000000123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:target-msg",
		ConversationID: conversationID,
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "hello",
		TimestampMS:    1700000000123,
		SourcePlatform: "signal",
		SourceID:       "target-msg",
	}); err != nil {
		t.Fatalf("seed target message: %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000001123,"dataMessage":{"timestamp":1700000001123,"reaction":{"emoji":"😂","targetAuthor":"+15551234567","targetSentTimestamp":1700000000123,"isRemove":false}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msg, err := store.GetMessageByID("signal:target-msg")
	if err != nil {
		t.Fatalf("GetMessageByID(target): %v", err)
	}
	if msg == nil {
		t.Fatal("expected target message to exist")
	}
	var reactions []storedReaction
	if err := json.Unmarshal([]byte(msg.Reactions), &reactions); err != nil {
		t.Fatalf("json.Unmarshal(reactions): %v", err)
	}
	if len(reactions) != 1 || reactions[0].Emoji != "😂" || reactions[0].Count != 1 {
		t.Fatalf("unexpected reactions after add: %+v", reactions)
	}

	msgs, err := store.GetMessagesByConversation(conversationID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
}

func TestHandleReceiveOutputAppliesIncomingSignalEditToTargetMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Taylor",
		LastMessageTS:  1700000001123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:target-msg",
		ConversationID: conversationID,
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "before edit",
		TimestampMS:    1700000000123,
		SourcePlatform: "signal",
		SourceID:       "target-msg",
	}); err != nil {
		t.Fatalf("seed target message: %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000001123,"editMessage":{"targetSentTimestamp":1700000000123,"dataMessage":{"timestamp":1700000001123,"message":"after edit"}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msg, err := store.GetMessageByID("signal:target-msg")
	if err != nil {
		t.Fatalf("GetMessageByID(target): %v", err)
	}
	if msg == nil {
		t.Fatal("expected target message to exist")
	}
	if msg.Body != "after edit" {
		t.Fatalf("body = %q, want after edit", msg.Body)
	}
}

func TestHandleReceiveOutputAppliesIncomingSignalReactionToNearbyLocalOutgoingMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const (
		conversationID   = "signal:+15551234567"
		account          = "+15551230000"
		localTimestampMS = int64(1700000003000)
		targetTimestamp  = int64(1700000000123)
	)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Taylor",
		LastMessageTS:  localTimestampMS,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:local:recent-outgoing",
		ConversationID: conversationID,
		SenderName:     "Me",
		SenderNumber:   account,
		Body:           "recent outgoing",
		TimestampMS:    localTimestampMS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "local:recent-outgoing",
	}); err != nil {
		t.Fatalf("seed local outgoing: %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"source":"+15551234567","sourceName":"Taylor","timestamp":1700000004123,"dataMessage":{"timestamp":1700000004123,"reaction":{"emoji":"👍","targetAuthor":"+15551230000","targetSentTimestamp":1700000000123,"isRemove":false}}}}`
	if err := bridge.handleReceiveOutput(account, []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msg, err := store.GetMessageByID("signal:local:recent-outgoing")
	if err != nil {
		t.Fatalf("GetMessageByID(target): %v", err)
	}
	if msg == nil {
		t.Fatal("expected outgoing message to exist")
	}
	var reactions []storedReaction
	if err := json.Unmarshal([]byte(msg.Reactions), &reactions); err != nil {
		t.Fatalf("json.Unmarshal(reactions): %v", err)
	}
	if len(reactions) != 1 || reactions[0].Emoji != "👍" || reactions[0].Count != 1 {
		t.Fatalf("unexpected reactions after add: %+v", reactions)
	}
}

func TestHandleReceiveOutputAppliesSentSyncSignalGroupEditWithoutDestination(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal-group:kt4NmWvKe4VugsBqoZ3qPY0CRx8PiUVcNvi34jML/HQ="
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "social welfare optimizers",
		IsGroup:        true,
		LastMessageTS:  1776005928088,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:local:edit-target",
		ConversationID: conversationID,
		SenderName:     "Me",
		SenderNumber:   "+16506303657",
		Body:           "before group edit",
		TimestampMS:    1776005910475,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "local:edit-target",
	}); err != nil {
		t.Fatalf("seed target message: %v", err)
	}

	bridge := &Bridge{
		store:      store,
		logger:     zerolog.Nop(),
		configDir:  t.TempDir(),
		groupNames: map[string]string{"kt4NmWvKe4VugsBqoZ3qPY0CRx8PiUVcNvi34jML/HQ=": "social welfare optimizers"},
	}

	payload := `{"account":"+16506303657","envelope":{"source":"+16506303657","sourceNumber":"+16506303657","sourceUuid":"7a81fd95-20f1-4437-86e2-d5c93ba18851","sourceName":"Max Ghenis","sourceDevice":1,"timestamp":1776005928088,"syncMessage":{"sentMessage":{"destination":null,"destinationNumber":null,"destinationUuid":null,"editMessage":{"targetSentTimestamp":1776005910475,"dataMessage":{"timestamp":1776005928088,"message":"The UK has a ubi for people with mobility needs (PIP)","expiresInSeconds":0,"isExpirationUpdate":false,"viewOnce":false,"groupInfo":{"groupId":"kt4NmWvKe4VugsBqoZ3qPY0CRx8PiUVcNvi34jML/HQ=","groupName":"social welfare optimizers","revision":8,"type":"DELIVER"}}}}}}}`
	if err := bridge.handleReceiveOutput("+16506303657", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msg, err := store.GetMessageByID("signal:local:edit-target")
	if err != nil {
		t.Fatalf("GetMessageByID(target): %v", err)
	}
	if msg == nil {
		t.Fatal("expected edited message to exist")
	}
	if msg.Body != "The UK has a ubi for people with mobility needs (PIP)" {
		t.Fatalf("body = %q", msg.Body)
	}
}

func TestBridgeSendReactionRequestMapsActionsWithoutStoredState(t *testing.T) {
	tests := []struct {
		name   string
		action string
		wantR  bool
	}{
		{name: "add", action: "add"},
		{name: "remove", action: "remove", wantR: true},
		{name: "switch", action: "switch"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &Bridge{
				account:   "+15551230000",
				connected: true,
				configDir: t.TempDir(),
				logger:    zerolog.Nop(),
			}
			var capturedMethod string
			var capturedParams map[string]any
			installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
				capturedMethod = method
				capturedParams = maps.Clone(params)
				return json.RawMessage("{}"), nil
			})

			// An incoming target: its v2 remote ID is a SHA-1, so targetTimestamp is
			// the described sent time.
			err := bridge.SendReactionRequest(
				"signal:+15551234567",
				ReactionTarget{
					RemoteID: v2keys.SignalIncomingSourceID("signal:+15551234567", "+15551234567", 1700000000123),
					AuthorID: "+15551234567",
					SentAt:   time.UnixMilli(1700000000123),
				},
				"😂",
				tc.action,
			)
			if err != nil {
				t.Fatalf("SendReactionRequest(): %v", err)
			}
			want := map[string]any{
				"account":         "+15551230000",
				"emoji":           "😂",
				"targetAuthor":    "+15551234567",
				"targetTimestamp": int64(1700000000123),
				"recipients":      []string{"+15551234567"},
			}
			if tc.wantR {
				want["remove"] = true
			}
			if capturedMethod != "sendReaction" || !reflect.DeepEqual(capturedParams, want) {
				t.Fatalf("daemon RPC = (%q, %#v), want (sendReaction, %#v)", capturedMethod, capturedParams, want)
			}
		})
	}
}

func TestBridgeSendReactionRequestMapsEmptyAuthorToSelfForGroup(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage("{}"), nil
	})

	// This account's confirmed send: its remote ID is the timestamp signal-cli
	// reported, while its occurred time is the earlier submit time.
	if err := bridge.SendReactionRequest(
		"signal-group:test-group",
		ReactionTarget{RemoteID: "1700000000123", Outgoing: true, SentAt: time.UnixMilli(1700000000000)},
		"👍",
		"switch",
	); err != nil {
		t.Fatalf("SendReactionRequest(): %v", err)
	}
	want := map[string]any{
		"account":         "+15551230000",
		"emoji":           "👍",
		"targetAuthor":    "+15551230000",
		"targetTimestamp": int64(1700000000123),
		"groupId":         "test-group",
	}
	if capturedMethod != "sendReaction" || !reflect.DeepEqual(capturedParams, want) {
		t.Fatalf("daemon RPC = (%q, %#v), want (sendReaction, %#v)", capturedMethod, capturedParams, want)
	}
}

func TestBridgeSendReactionRequestSeparatesPreCallAndCommandFailures(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}

	calls := 0
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		calls++
		return nil, errors.New("exit status 1")
	})

	ownSend := ReactionTarget{RemoteID: "1700000000123", Outgoing: true}
	err := bridge.SendReactionRequest("invalid-conversation", ownSend, "👍", "add")
	if err == nil || IsCommandError(err) || IsSendNotDispatchedError(err) {
		t.Fatalf("pre-call error = %v (%T), want unmarked validation error", err, err)
	}
	if calls != 0 {
		t.Fatalf("daemon calls after pre-call failure = %d, want 0", calls)
	}

	err = bridge.SendReactionRequest("signal:+15551234567", ownSend, "👍", "add")
	if err == nil || !IsCommandError(err) || IsSendNotDispatchedError(err) {
		t.Fatalf("send-boundary error = %v (%T), want uncertain CommandError", err, err)
	}
	if calls != 1 {
		t.Fatalf("daemon calls after send-boundary failure = %d, want 1", calls)
	}
}

func TestLegacySendReactionCharacterizationPreservesTransportAndLocalState(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Taylor",
		LastMessageTS:  1700000000123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:target-msg",
		ConversationID: conversationID,
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "hello",
		TimestampMS:    1700000000123,
		SourcePlatform: "signal",
		SourceID:       "target-msg",
	}); err != nil {
		t.Fatalf("seed target message: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
		callbacks: Callbacks{},
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage("{}"), nil
	})

	if err := bridge.SendReaction(conversationID, "signal:target-msg", "😂", "add"); err != nil {
		t.Fatalf("SendReaction(): %v", err)
	}
	wantParams := map[string]any{
		"account":         "+15551230000",
		"emoji":           "😂",
		"targetAuthor":    "+15551234567",
		"targetTimestamp": int64(1700000000123),
		"recipients":      []string{"+15551234567"},
	}
	if capturedMethod != "sendReaction" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (sendReaction, %#v)", capturedMethod, capturedParams, wantParams)
	}

	msg, err := store.GetMessageByID("signal:target-msg")
	if err != nil {
		t.Fatalf("GetMessageByID(target): %v", err)
	}
	var reactions []storedReaction
	if err := json.Unmarshal([]byte(msg.Reactions), &reactions); err != nil {
		t.Fatalf("json.Unmarshal(reactions): %v", err)
	}
	if len(reactions) != 1 || reactions[0].Emoji != "😂" || reactions[0].Count != 1 {
		t.Fatalf("unexpected reactions after send: %+v", reactions)
	}
}

func TestBridgeSendReactionResolvesGroupTargetAuthorACIToNumber(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal-group:test-group"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Group",
		IsGroup:        true,
		LastMessageTS:  1700000000123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:target-msg",
		ConversationID: conversationID,
		SenderName:     "Michael Thorning",
		SenderNumber:   "d91b5024-f3db-4c82-98f8-2691974d6a9b",
		Body:           "hello",
		TimestampMS:    1700000000123,
		SourcePlatform: "signal",
		SourceID:       "target-msg",
	}); err != nil {
		t.Fatalf("seed target message: %v", err)
	}

	bridge := &Bridge{
		account:      "+15551230000",
		connected:    true,
		configDir:    t.TempDir(),
		store:        store,
		logger:       zerolog.Nop(),
		callbacks:    Callbacks{},
		contactByACI: map[string]string{},
	}

	type rpcCall struct {
		method string
		params map[string]any
	}
	var calls []rpcCall
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		calls = append(calls, rpcCall{method: method, params: maps.Clone(params)})
		if method == "listContacts" {
			return json.RawMessage(`[{"number":"+15551234567","uuid":"d91b5024-f3db-4c82-98f8-2691974d6a9b"}]`), nil
		}
		return json.RawMessage("{}"), nil
	})

	if err := bridge.SendReaction(conversationID, "signal:target-msg", "😂", "add"); err != nil {
		t.Fatalf("SendReaction(): %v", err)
	}
	if len(calls) < 2 {
		t.Fatalf("expected listContacts and sendReaction calls, got %d", len(calls))
	}
	last := calls[len(calls)-1]
	wantParams := map[string]any{
		"account":         "+15551230000",
		"emoji":           "😂",
		"targetAuthor":    "+15551234567",
		"targetTimestamp": int64(1700000000123),
		"groupId":         "test-group",
	}
	if last.method != "sendReaction" || !reflect.DeepEqual(last.params, wantParams) {
		t.Fatalf("unexpected daemon RPC: %#v, want (sendReaction, %#v)", last, wantParams)
	}
}

func TestBridgeSendTextIncludesSignalQuoteArguments(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const conversationID = "signal:+15551234567"
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:reply-1",
		ConversationID: conversationID,
		SenderName:     "Taylor",
		SenderNumber:   "+15551234567",
		Body:           "quoted body",
		TimestampMS:    1700000000123,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("seed reply target: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage(`{"timestamp":1700000000999,"results":[{"recipientAddress":{"number":"+15551234567"},"type":"SUCCESS"}]}`), nil
	})

	if _, err := bridge.SendText(conversationID, "replying", "signal:reply-1"); err != nil {
		t.Fatalf("SendText(): %v", err)
	}
	wantParams := map[string]any{
		"account":        "+15551230000",
		"message":        "replying",
		"quoteTimestamp": int64(1700000000123),
		"quoteAuthor":    "+15551234567",
		"quoteMessage":   "quoted body",
		"recipients":     []string{"+15551234567"},
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}
}

func TestLegacySendMediaCharacterizationPreservesTransportAndLocalAttachment(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		callbacks: Callbacks{},
	}

	output, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read send result fixture: %v", err)
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return output, nil
	})

	msg, err := bridge.SendMedia("signal:+15551234567", []byte("png-bytes"), "photo.png", "image/png", "signal photo", "")
	if err != nil {
		t.Fatalf("SendMedia(): %v", err)
	}
	if msg.MessageID != "signal:1700000000123" ||
		msg.SourceID != "1700000000123" ||
		msg.TimestampMS != 1700000000123 {
		t.Fatalf("canonical legacy message identity = %+v, want signal-cli timestamp", msg)
	}
	if msg.SourcePlatform != "signal" {
		t.Fatalf("source platform = %q, want signal", msg.SourcePlatform)
	}
	if msg.MimeType != "image/png" {
		t.Fatalf("mime = %q, want image/png", msg.MimeType)
	}
	if !strings.HasPrefix(msg.MediaID, signalLocalAttachmentPrefix) {
		t.Fatalf("media id = %q, want local signal attachment ref", msg.MediaID)
	}
	attachmentPath, err := decodeSignalLocalAttachmentRef(msg.MediaID)
	if err != nil {
		t.Fatalf("decode retained local attachment: %v", err)
	}
	assertStagedSignalAttachment(t, bridge.configDir, attachmentPath, "photo.png")
	wantParams := map[string]any{
		"account":     "+15551230000",
		"message":     "signal photo",
		"attachments": []string{attachmentPath},
		"recipients":  []string{"+15551234567"},
	}
	if capturedMethod != "send" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (send, %#v)", capturedMethod, capturedParams, wantParams)
	}
	if msg.SourceID != strings.TrimPrefix(msg.MessageID, "signal:") {
		t.Fatalf("source_id = %q, want trimmed message id", msg.SourceID)
	}
	data, mimeType, err := bridge.DownloadMedia(msg)
	if err != nil {
		t.Fatalf("DownloadMedia(local): %v", err)
	}
	if string(data) != "png-bytes" {
		t.Fatalf("data = %q, want png-bytes", string(data))
	}
	if mimeType != "image/png" {
		t.Fatalf("mimeType = %q, want image/png", mimeType)
	}
}

func TestBridgeSendMediaToACIRecipientKeepsRecipientParam(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
		callbacks: Callbacks{},
	}

	output, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read send result fixture: %v", err)
	}

	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, _ string, params map[string]any) (json.RawMessage, error) {
		capturedParams = maps.Clone(params)
		return output, nil
	})

	const aci = "a1a98e48-7fa6-402e-9f62-b687098fed68"
	if _, err := bridge.SendMedia("signal:"+aci, []byte("png-bytes"), "photo.png", "image/png", "hello", ""); err != nil {
		t.Fatalf("SendMedia(): %v", err)
	}

	recipients, _ := capturedParams["recipients"].([]string)
	if !slices.Equal(recipients, []string{aci}) {
		t.Fatalf("recipient ACI params = %#v, want [%s]", capturedParams["recipients"], aci)
	}
}

func TestBridgeDownloadMediaDecodesDaemonAttachment(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     nil,
		logger:    zerolog.Nop(),
		callbacks: Callbacks{},
	}

	var capturedMethod string
	var capturedParams map[string]any
	installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
		capturedMethod = method
		capturedParams = maps.Clone(params)
		return json.RawMessage(`{"data":"aGVsbG8="}`), nil
	})

	data, mimeType, err := bridge.DownloadMedia(&db.Message{
		MessageID:      "signal:m1",
		ConversationID: "signal:+15551234567",
		SenderNumber:   "+15551234567",
		MimeType:       "image/png",
		MediaID:        "signalatt:att-123",
		SourcePlatform: "signal",
	})
	if err != nil {
		t.Fatalf("DownloadMedia(): %v", err)
	}
	wantParams := map[string]any{
		"account":   "+15551230000",
		"id":        "att-123",
		"recipient": "+15551234567",
	}
	if capturedMethod != "getAttachment" || !reflect.DeepEqual(capturedParams, wantParams) {
		t.Fatalf("daemon RPC = (%q, %#v), want (getAttachment, %#v)", capturedMethod, capturedParams, wantParams)
	}
	if string(data) != "hello" {
		t.Fatalf("data = %q, want hello", string(data))
	}
	if mimeType != "image/png" {
		t.Fatalf("mimeType = %q, want image/png", mimeType)
	}
}

type fakeFileInfo struct {
	name string
}

func (f fakeFileInfo) Name() string     { return f.name }
func (fakeFileInfo) Size() int64        { return 0 }
func (fakeFileInfo) Mode() os.FileMode  { return 0 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }

func TestHandleReceiveOutputStoresSentSyncMessageFromAnotherClient(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"timestamp":1700000000222,"syncMessage":{"sentMessage":{"timestamp":1700000000222,"message":"sent from phone","destinationNumber":"+15551234567"}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	convo, err := store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo.SourcePlatform != "signal" {
		t.Fatalf("unexpected conversation %+v", convo)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if !msgs[0].IsFromMe || msgs[0].Status != "sent" {
		t.Fatalf("unexpected outgoing sync message %+v", msgs[0])
	}
	if msgs[0].Body != "sent from phone" {
		t.Fatalf("body = %q", msgs[0].Body)
	}
}

func TestHandleReceiveOutputStoresSentSyncMessageFromDestinationServiceID(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:        store,
		logger:       zerolog.Nop(),
		configDir:    t.TempDir(),
		contactByACI: map[string]string{"9f4b50e3-ebf2-413c-a856-161756a6161a": "+15551234567"},
	}

	payload := `{"account":"+15551230000","envelope":{"timestamp":1700000000222,"syncMessage":{"sentMessage":{"timestamp":1700000000222,"message":"sent from phone","destinationServiceId":"9f4b50e3-ebf2-413c-a856-161756a6161a"}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	convo, err := store.GetConversation("signal:+15551234567")
	if err != nil {
		t.Fatalf("GetConversation(): %v", err)
	}
	if convo == nil || convo.SourcePlatform != "signal" {
		t.Fatalf("unexpected conversation %+v", convo)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if !msgs[0].IsFromMe || msgs[0].Status != "sent" {
		t.Fatalf("unexpected outgoing sync message %+v", msgs[0])
	}
	if msgs[0].Body != "sent from phone" {
		t.Fatalf("body = %q", msgs[0].Body)
	}
}

func TestHandleReceiveOutputStoresPlaceholderForUnsupportedSentSyncSignalMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"timestamp":1700000000222,"syncMessage":{"sentMessage":{"timestamp":1700000000222,"destinationNumber":"+15551234567","remoteDelete":{"targetSentTimestamp":1700000000000}}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msgs, err := store.GetMessagesByConversation("signal:+15551234567", 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Body != "[Deleted message]" {
		t.Fatalf("body = %q, want [Deleted message]", msgs[0].Body)
	}
	if !msgs[0].IsFromMe || msgs[0].Status != "sent" {
		t.Fatalf("unexpected outgoing sync message %+v", msgs[0])
	}
}

func TestHandleReceiveOutputDedupesMatchingLocalOutgoingSignalMessage(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.New(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	conversationID := "signal:+15551234567"
	timestamp := int64(1700000000222)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: conversationID,
		Name:           "Taylor",
		LastMessageTS:  timestamp - 1000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	local := &db.Message{
		MessageID:      localOutgoingMessageID(conversationID, timestamp-500, "sent from openmessage"),
		ConversationID: conversationID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "sent from openmessage",
		TimestampMS:    timestamp - 500,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
	}
	if err := store.UpsertMessage(local); err != nil {
		t.Fatalf("UpsertMessage(): %v", err)
	}

	bridge := &Bridge{
		store:     store,
		logger:    zerolog.Nop(),
		configDir: t.TempDir(),
	}

	payload := `{"account":"+15551230000","envelope":{"timestamp":1700000000222,"syncMessage":{"sentMessage":{"timestamp":1700000000222,"message":"sent from openmessage","destinationNumber":"+15551234567"}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	msgs, err := store.GetMessagesByConversation(conversationID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].MessageID != local.MessageID {
		t.Fatalf("message id = %q, want %q", msgs[0].MessageID, local.MessageID)
	}
}

func TestMatchLocalOutgoingMessageWarnsOnDedupMiss(t *testing.T) {
	cases := []struct {
		name        string
		localBody   string
		localOffset time.Duration // offset from incoming timestamp
		wantHit     bool
		wantWarn    bool
	}{
		{"exact match within window", "hello signal", 500 * time.Millisecond, true, false},
		{"body mismatch", "hello signal extra", 500 * time.Millisecond, false, true},
		{"timestamp drift beyond 15s", "hello signal", 20 * time.Second, false, true},
		{"no local candidate at all", "", 0, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			store, err := db.New(filepath.Join(dataDir, "messages.db"))
			if err != nil {
				t.Fatalf("db.New(): %v", err)
			}
			defer store.Close()

			conversationID := "signal:+15551234567"
			incomingTS := int64(1700000000000)
			if err := store.UpsertConversation(&db.Conversation{
				ConversationID: conversationID,
				Name:           "Taylor",
				LastMessageTS:  incomingTS - 1000,
				SourcePlatform: "signal",
			}); err != nil {
				t.Fatalf("UpsertConversation(): %v", err)
			}

			if tc.localBody != "" {
				localTS := incomingTS - tc.localOffset.Milliseconds()
				local := &db.Message{
					MessageID:      localOutgoingMessageID(conversationID, localTS, tc.localBody),
					ConversationID: conversationID,
					SenderName:     "Me",
					SenderNumber:   "+15551230000",
					Body:           tc.localBody,
					TimestampMS:    localTS,
					Status:         "sent",
					IsFromMe:       true,
					SourcePlatform: "signal",
				}
				if err := store.UpsertMessage(local); err != nil {
					t.Fatalf("UpsertMessage(): %v", err)
				}
			}

			var buf bytes.Buffer
			bridge := &Bridge{store: store, logger: zerolog.New(&buf)}
			hit := bridge.matchLocalOutgoingMessage(conversationID, "hello signal", incomingTS)
			if tc.wantHit && hit == nil {
				t.Fatalf("expected match, got nil")
			}
			if !tc.wantHit && hit != nil {
				t.Fatalf("expected no match, got %+v", hit)
			}

			logged := buf.String()
			gotWarn := strings.Contains(logged, "Signal outgoing dedup missed")
			if gotWarn != tc.wantWarn {
				t.Fatalf("warn logged=%v want=%v (log=%q)", gotWarn, tc.wantWarn, logged)
			}
		})
	}
}

func TestMatchLocalOutgoingMessageExactIDAndRapidIdenticalSends(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const baseTS = int64(1700000000000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID,
		Name:           "Taylor",
		LastMessageTS:  baseTS + 100_000,
		SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	// Seed a canonical SendText/SendMedia message and an older exact local message
	// buried behind >25 newer messages so the 25-row limit would previously miss them.
	canonicalTS := baseTS
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000000000",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "ok",
		TimestampMS:    canonicalTS,
		Status:         "delivered",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000000000",
	}); err != nil {
		t.Fatalf("seed canonical: %v", err)
	}
	localT1 := baseTS + 100_000
	localT2 := baseTS + 105_000
	for _, ts := range []int64{localT1, localT2} {
		id := localOutgoingMessageID(convoID, ts, "ok")
		if err := store.UpsertMessage(&db.Message{
			MessageID:      id,
			ConversationID: convoID,
			SenderName:     "Me",
			SenderNumber:   "+15551230000",
			Body:           "ok",
			TimestampMS:    ts,
			Status:         "sent",
			IsFromMe:       true,
			SourcePlatform: "signal",
			SourceID:       strings.TrimPrefix(id, "signal:"),
		}); err != nil {
			t.Fatalf("seed local %d: %v", ts, err)
		}
	}
	for i := 0; i < 30; i++ {
		ts := baseTS + 200_000 + int64(i)*1_000
		if err := store.UpsertMessage(&db.Message{
			MessageID:      fmt.Sprintf("signal:newer-%d", i),
			ConversationID: convoID,
			SenderName:     "Taylor",
			SenderNumber:   "+15551234567",
			Body:           fmt.Sprintf("newer %d", i),
			TimestampMS:    ts,
			Status:         "received",
			SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed newer %d: %v", i, err)
		}
	}

	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}

	if hit := bridge.matchLocalOutgoingMessage(convoID, "ok", canonicalTS); hit == nil || hit.MessageID != "signal:1700000000000" {
		t.Fatalf("canonical hit beyond 25 rows = %+v, want signal:1700000000000", hit)
	}
	if hit := bridge.matchLocalOutgoingMessage(convoID, "ok", localT1); hit == nil || hit.MessageID != localOutgoingMessageID(convoID, localT1, "ok") {
		t.Fatalf("local T1 hit = %+v, want exact T1 row (not T2)", hit)
	}
	// A cross-device send of "ok" 5s after canonical SendText must NOT match canonical signal:<ts>,
	// even when that canonical row sits inside the newest 25-row fallback window.
	recentTS := baseTS + 250_000
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000250000",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "ok",
		TimestampMS:    recentTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       "1700000250000",
	}); err != nil {
		t.Fatalf("seed recent canonical: %v", err)
	}
	if miss := bridge.matchLocalOutgoingMessage(convoID, "ok", recentTS+5_000); miss != nil {
		t.Fatalf("cross-device send inside 25-row window matched canonical SendText = %+v, want nil", miss)
	}
}

func TestBridgeSendTextClassifiesStructuredFailuresAndMixedResults(t *testing.T) {
	invalidPreKey, err := os.ReadFile(filepath.Join("testdata", "send-media-invalid-pre-key.json"))
	if err != nil {
		t.Fatalf("read invalid pre-key fixture: %v", err)
	}
	allFailed, err := os.ReadFile(filepath.Join("testdata", "send-media-all-recipients-failed.json"))
	if err != nil {
		t.Fatalf("read all-failed fixture: %v", err)
	}
	mixed, err := os.ReadFile(filepath.Join("testdata", "send-media-mixed-results.json"))
	if err != nil {
		t.Fatalf("read mixed fixture: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return nil, newDaemonRPCError("exit status 1", invalidPreKey)
	})
	_, sendErr := bridge.SendText("signal:+15551234567", "hello", "")
	if sendErr == nil || !IsSendNotDispatchedError(sendErr) {
		t.Fatalf("SendText(invalid pre-key) error = %v, want IsSendNotDispatchedError", sendErr)
	}

	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return nil, newDaemonRPCError("exit status 1", allFailed)
	})
	_, networkErr := bridge.SendText("signal:+15551234567", "hello", "")
	if networkErr == nil || !IsCommandError(networkErr) || IsSendNotDispatchedError(networkErr) {
		t.Fatalf("SendText(network failure) error = %v, want uncertain CommandError", networkErr)
	}

	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(mixed), nil
	})
	msg, err := bridge.SendText("signal-group:group-1", "hello group", "")
	if err != nil {
		t.Fatalf("SendText(mixed) error = %v, want success", err)
	}
	if msg.MessageID != "signal:1700000000678" || msg.TimestampMS != 1700000000678 {
		t.Fatalf("SendText(mixed) msg = %+v, want signal:1700000000678", msg)
	}
}

func TestBridgeSendTextRecordOutgoingAndSyncEchoEndToEnd(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Taylor", LastMessageTS: 1700000000000, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	success, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read success fixture: %v", err)
	}
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(success), nil
	})

	// 1. Bridge.SendText returns canonical signal:1700000000123 and caller records it.
	sent, err := bridge.SendText(convoID, "hello from signal", "")
	if err != nil {
		t.Fatalf("SendText(): %v", err)
	}
	if sent.MessageID != "signal:1700000000123" || sent.SourceID != "1700000000123" {
		t.Fatalf("SendText() = %+v, want canonical signal:1700000000123", sent)
	}
	if err := store.RecordOutgoingMessage(sent, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(): %v", err)
	}

	// 2. Live receive processes SentMessage sync echo -> dedupes onto signal:1700000000123.
	echoPayload := `{"account":"+15551230000","envelope":{"timestamp":1700000000123,"syncMessage":{"sentMessage":{"timestamp":1700000000123,"message":"hello from signal","destinationNumber":"+15551234567"}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(echoPayload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	rows, err := store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 1 || rows[0].MessageID != "signal:1700000000123" {
		t.Fatalf("rows = %+v, %v; want single canonical signal:1700000000123", rows, err)
	}
}

func TestHandleSentMessageDoesNotDeleteSignalDesktopAttachmentAndCleansBridgeCache(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Taylor", LastMessageTS: 1700000000000, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}

	desktopDir := filepath.Join(t.TempDir(), "Signal", "attachments.noindex", "ab")
	if err := os.MkdirAll(desktopDir, 0o700); err != nil {
		t.Fatalf("mkdir desktop attachments: %v", err)
	}
	desktopFile := filepath.Join(desktopDir, "photo.png")
	if err := os.WriteFile(desktopFile, []byte("desktop-bytes"), 0o600); err != nil {
		t.Fatalf("write desktop file: %v", err)
	}

	desktopTS := int64(1700000000100)
	desktopID := localOutgoingMessageID(convoID, desktopTS, "[Photo]")
	if err := store.UpsertMessage(&db.Message{
		MessageID:      desktopID,
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "[Photo]",
		TimestampMS:    desktopTS,
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        encodeSignalLocalAttachmentRef(desktopFile),
		MimeType:       "image/png",
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(desktopID, "signal:"),
	}); err != nil {
		t.Fatalf("seed desktop message: %v", err)
	}

	// Push desktop message past the newest 25 rows to prove unlimited-depth exact
	// match does not unlink Signal Desktop's own attachment file on replay.
	for i := 0; i < 30; i++ {
		if err := store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:pad-%d", i), ConversationID: convoID, SenderName: "Taylor",
			SenderNumber: "+15551234567", Body: fmt.Sprintf("pad %d", i), TimestampMS: desktopTS + int64(i+1)*1000,
			Status: "received", SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed pad: %v", err)
		}
	}

	configDir := t.TempDir()
	cacheDir := filepath.Join(configDir, "outgoing-attachments")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatalf("mkdir cacheDir: %v", err)
	}
	bridgeFile := filepath.Join(cacheDir, "signal-cached.png")
	if err := os.WriteFile(bridgeFile, []byte("bridge-bytes"), 0o600); err != nil {
		t.Fatalf("write bridge file: %v", err)
	}
	bridgeTS := int64(1700000500000)
	if err := store.UpsertMessage(&db.Message{
		MessageID:      "signal:1700000500000",
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "[Photo]",
		TimestampMS:    bridgeTS,
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        encodeSignalLocalAttachmentRef(bridgeFile),
		MimeType:       "image/png",
		SourcePlatform: "signal",
		SourceID:       "1700000500000",
	}); err != nil {
		t.Fatalf("seed bridge media message: %v", err)
	}

	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: configDir}
	desktopReplay := `{"account":"+15551230000","envelope":{"timestamp":1700000000100,"syncMessage":{"sentMessage":{"timestamp":1700000000100,"destinationNumber":"+15551234567","attachments":[{"contentType":"image/png","id":"remote-desktop-1"}]}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(desktopReplay+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(desktop replay): %v", err)
	}
	if _, err := os.Stat(desktopFile); err != nil {
		t.Fatalf("Signal Desktop attachment was deleted during replay: %v", err)
	}

	// Failed/unstored replay must preserve the readable bridge attachment instead of
	// replacing it with an unavailable signalatt: reference and deleting bridgeFile.
	failedReplay := strings.Join([]string{
		"WARN  AttachmentHelper - Failed to download attachment (remote-failed), ignoring",
		`{"account":"+15551230000","envelope":{"timestamp":1700000500000,"syncMessage":{"sentMessage":{"timestamp":1700000500000,"destinationNumber":"+15551234567","attachments":[{"contentType":"image/png","id":"remote-failed.png"}]}}}}`,
	}, "\n") + "\n"
	if err := bridge.handleReceiveOutput("+15551230000", []byte(failedReplay)); err != nil {
		t.Fatalf("handleReceiveOutput(failed replay): %v", err)
	}
	if _, err := os.Stat(bridgeFile); err != nil {
		t.Fatalf("bridge cache attachment deleted despite failed remote download: %v", err)
	}
	keptMsg, err := store.GetMessageByID("signal:1700000500000")
	if err != nil || keptMsg == nil || keptMsg.MediaID != encodeSignalLocalAttachmentRef(bridgeFile) {
		t.Fatalf("bridge media after failed replay = %+v, want preserved signallocal ref", keptMsg)
	}

	// Once signal-cli has stored the attachment file in <configDir>/attachments,
	// replay upgrades to signalatt: and cleans up the bridge outgoing-attachments cache.
	storedAttDir := filepath.Join(configDir, "attachments")
	if err := os.MkdirAll(storedAttDir, 0o700); err != nil {
		t.Fatalf("mkdir storedAttDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(storedAttDir, "remote-bridge-1"), []byte("remote-bytes"), 0o600); err != nil {
		t.Fatalf("write stored signal-cli attachment: %v", err)
	}
	bridgeReplay := `{"account":"+15551230000","envelope":{"timestamp":1700000500000,"syncMessage":{"sentMessage":{"timestamp":1700000500000,"destinationNumber":"+15551234567","attachments":[{"contentType":"image/png","id":"remote-bridge-1"}]}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(bridgeReplay+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(bridge replay): %v", err)
	}
	if _, err := os.Stat(bridgeFile); !os.IsNotExist(err) {
		t.Fatalf("bridge cache attachment still present after upgrade: err=%v", err)
	}
}

func TestHandleSentMessageRapidIdenticalLinkedDeviceAndImportedSendsDoNotCollapse(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}

	for _, ts := range []int64{1700000001000, 1700000006000} {
		payload := fmt.Sprintf(`{"account":"+15551230000","envelope":{"timestamp":%d,"syncMessage":{"sentMessage":{"timestamp":%d,"message":"ok","destinationNumber":"+15551234567"}}}}`, ts, ts)
		if err := bridge.handleReceiveOutput("+15551230000", []byte(payload+"\n")); err != nil {
			t.Fatalf("handleReceiveOutput(%d): %v", ts, err)
		}
	}

	// Also seed a Signal Desktop imported "ok" (has SourceID: "local:...") followed
	// 5s later by a live linked-device "ok" envelope; neither may collapse onto it.
	importedTS := int64(1700000100000)
	importedID := localOutgoingMessageID(convoID, importedTS, "ok")
	if err := store.UpsertMessage(&db.Message{
		MessageID: importedID, ConversationID: convoID, SenderName: "Me", SenderNumber: "+15551230000",
		Body: "ok", TimestampMS: importedTS, Status: "sent", IsFromMe: true,
		SourcePlatform: "signal", SourceID: strings.TrimPrefix(importedID, "signal:"),
	}); err != nil {
		t.Fatalf("seed imported: %v", err)
	}
	liveFollowup := `{"account":"+15551230000","envelope":{"timestamp":1700000105000,"syncMessage":{"sentMessage":{"timestamp":1700000105000,"message":"ok","destinationNumber":"+15551234567"}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(liveFollowup+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(liveFollowup): %v", err)
	}

	msgs, err := store.GetMessagesByConversation(convoID, 10)
	if err != nil {
		t.Fatalf("GetMessagesByConversation(): %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("got %d messages, want 4 separate \"ok\" rows: %+v", len(msgs), msgs)
	}
}

func TestBridgeSendSelfOnlyGroupEmptyResultsOnExitZero(t *testing.T) {
	emptyResults, err := os.ReadFile(filepath.Join("testdata", "send-media-empty-results.json"))
	if err != nil {
		t.Fatalf("read empty-results fixture: %v", err)
	}
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(emptyResults), nil
	})

	msg, err := bridge.SendText("signal-group:self-group", "note to self", "")
	if err != nil || msg == nil || msg.MessageID != "signal:1700000000789" {
		t.Fatalf("SendText(empty results, exit 0) = (%+v, %v), want signal:1700000000789", msg, err)
	}
	ts, err := bridge.SendTextRequest("signal-group:self-group", "note to self", ReplyTarget{})
	if err != nil || ts != 1700000000789 {
		t.Fatalf("SendTextRequest(empty results, exit 0) = (%d, %v), want 1700000000789", ts, err)
	}
	ts, err = bridge.SendMediaRequest("signal-group:self-group", strings.NewReader("bytes"), 5, "a.txt", "text/plain", "", ReplyTarget{})
	if err != nil || ts != 1700000000789 {
		t.Fatalf("SendMediaRequest(empty results, exit 0) = (%d, %v), want 1700000000789", ts, err)
	}
}

func TestConnectEmitsSignalQRCodeAndStoresPairedAccount(t *testing.T) {
	configDir := t.TempDir()
	bridge, err := New(configDir, nil, zerolog.Nop(), Callbacks{})
	if err != nil {
		t.Fatalf("New(): %v", err)
	}

	daemon := newFakeSignalDaemon("+15551230000")
	originalStartLink := startSignalLink
	originalRun := runSignalCLI
	originalVersionProbe := probeSignalCLIVersion
	originalStarter := startSignalDaemon
	originalHeartbeat := daemonHeartbeatInterval
	defer func() {
		_ = bridge.Close()
		runSignalCLI = originalRun
		probeSignalCLIVersion = originalVersionProbe
		startSignalLink = originalStartLink
		startSignalDaemon = originalStarter
		daemonHeartbeatInterval = originalHeartbeat
	}()
	probeSignalCLIVersion = func(context.Context) ([]byte, error) {
		return []byte("signal-cli 0.14.10"), nil
	}
	daemonHeartbeatInterval = 30 * time.Millisecond
	startSignalDaemon = func(context.Context, string, zerolog.Logger) (SignalDaemon, error) {
		return daemon, nil
	}

	releaseWait := make(chan struct{})
	startSignalLink = func(ctx context.Context, cfg string) (io.ReadCloser, func() error, error) {
		reader := io.NopCloser(strings.NewReader("sgnl://linkdevice?uuid=test\n"))
		wait := func() error {
			if err := os.MkdirAll(filepath.Join(cfg, "data"), 0700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(cfg, "data", "accounts.json"), []byte(`[{"number":"+15551230000"}]`), 0600); err != nil {
				return err
			}
			<-releaseWait
			return nil
		}
		return reader, wait, nil
	}
	runSignalCLI = func(ctx context.Context, cfg string, args ...string) ([]byte, error) {
		if len(args) >= 3 && args[0] == "--output" && args[2] == "listAccounts" {
			return []byte(`[{"number":"+15551230000"}]`), nil
		}
		return []byte{}, nil
	}

	if err := bridge.Connect(); err != nil {
		t.Fatalf("Connect(): %v", err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return bridge.Status().QRAvailable
	})
	close(releaseWait)
	waitForCondition(t, 2*time.Second, func() bool {
		status := bridge.Status()
		return status.Paired && status.Account == "+15551230000"
	})
	waitForCondition(t, 2*time.Second, func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return slices.Contains(daemon.calls, "sendSyncRequest")
	})

}

func TestCloseDuringSignalPairingSkipsPostCancelAccountProbe(t *testing.T) {
	configDir := t.TempDir()
	bridge, err := New(configDir, nil, zerolog.Nop(), Callbacks{})
	if err != nil {
		t.Fatalf("New(): %v", err)
	}

	originalStartLink := startSignalLink
	originalRun := runSignalCLI
	defer func() {
		_ = bridge.Close()
		runSignalCLI = originalRun
		startSignalLink = originalStartLink
	}()

	var probeCalls atomic.Int32
	startSignalLink = func(ctx context.Context, cfg string) (io.ReadCloser, func() error, error) {
		reader := io.NopCloser(strings.NewReader("sgnl://linkdevice?uuid=test\n"))
		wait := func() error {
			<-ctx.Done()
			return ctx.Err()
		}
		return reader, wait, nil
	}
	runSignalCLI = func(ctx context.Context, cfg string, args ...string) ([]byte, error) {
		if len(args) >= 3 && args[0] == "--output" && args[2] == "listAccounts" {
			probeCalls.Add(1)
		}
		return []byte{}, nil
	}

	if err := bridge.Connect(); err != nil {
		t.Fatalf("Connect(): %v", err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return bridge.Status().QRAvailable
	})

	done := make(chan error, 1)
	go func() {
		done <- bridge.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close(): %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after pairing cancellation")
	}
	if got := probeCalls.Load(); got != 0 {
		t.Fatalf("post-cancel account probe calls = %d, want 0", got)
	}
}

func TestHandleSentMessageMultiRecipientDoesNotOverwriteFirstConversation(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
	const sharedTS = int64(1700000777123)
	first := fmt.Sprintf(`{"account":"+15551230000","envelope":{"timestamp":%d,"syncMessage":{"sentMessage":{"timestamp":%d,"message":"broadcast note","destinationNumber":"+15551111111"}}}}`, sharedTS, sharedTS)
	second := fmt.Sprintf(`{"account":"+15551230000","envelope":{"timestamp":%d,"syncMessage":{"sentMessage":{"timestamp":%d,"message":"broadcast note","destinationNumber":"+15552222222"}}}}`, sharedTS, sharedTS)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(first+"\n"+second+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	firstMsgs, err := store.GetMessagesByConversation("signal:+15551111111", 10)
	if err != nil || len(firstMsgs) != 1 || firstMsgs[0].Body != "broadcast note" {
		t.Fatalf("first conversation messages = %+v, %v; want 1 preserved message", firstMsgs, err)
	}
	secondMsgs, err := store.GetMessagesByConversation("signal:+15552222222", 10)
	if err != nil || len(secondMsgs) != 1 || secondMsgs[0].Body != "broadcast note" {
		t.Fatalf("second conversation messages = %+v, %v; want 1 preserved message", secondMsgs, err)
	}
	if firstMsgs[0].MessageID == secondMsgs[0].MessageID {
		t.Fatalf("expected distinct scoped IDs across conversations, both got %q", firstMsgs[0].MessageID)
	}
}

func TestHandleSentMessageReplayDoesNotClobberLiveEditOutside25Rows(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New(): %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const targetTS = int64(1700000001000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Taylor", LastMessageTS: targetTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation(): %v", err)
	}
	if err := store.UpsertMessage(&db.Message{
		MessageID: fmt.Sprintf("signal:%d", targetTS), ConversationID: convoID,
		SenderName: "Me", SenderNumber: "+15551230000", Body: "original",
		TimestampMS: targetTS, Status: "sent", IsFromMe: true, SourcePlatform: "signal",
		SourceID: fmt.Sprintf("%d", targetTS),
	}); err != nil {
		t.Fatalf("seed original: %v", err)
	}

	// Push 30 newer messages past the 25-row window, then apply an edit live.
	for i := 1; i <= 30; i++ {
		if err := store.UpsertMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:pad-%d", i), ConversationID: convoID,
			SenderName: "Taylor", SenderNumber: "+15551234567", Body: fmt.Sprintf("pad %d", i),
			TimestampMS: targetTS + int64(i)*1000, Status: "received", SourcePlatform: "signal",
		}); err != nil {
			t.Fatalf("seed pad %d: %v", i, err)
		}
	}

	bridge := &Bridge{store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
	editEnv := fmt.Sprintf(`{"account":"+15551230000","envelope":{"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"edited body"}}}}}}`, targetTS+50000, targetTS, targetTS+50000)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(editEnv+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(edit): %v", err)
	}

	// Now replay the original unedited SentMessage transcript.
	replay := fmt.Sprintf(`{"account":"+15551230000","envelope":{"timestamp":%d,"syncMessage":{"sentMessage":{"timestamp":%d,"message":"original","destinationNumber":"+15551234567"}}}}`, targetTS, targetTS)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(replay+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(replay): %v", err)
	}

	got, err := store.GetMessageByID(fmt.Sprintf("signal:%d", targetTS))
	if err != nil || got == nil {
		t.Fatalf("GetMessageByID(): %+v, %v", got, err)
	}
	if got.Body != "edited body" {
		t.Fatalf("Body after replay = %q, want live edit %q preserved", got.Body, "edited body")
	}
}

func TestBridgeSendTextLaunchErrorIsNotDispatched(t *testing.T) {
	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		logger:    zerolog.Nop(),
	}
	originalRun := runSignalCLI
	defer func() { runSignalCLI = originalRun }()
	runSignalCLI = func(ctx context.Context, configDir string, args ...string) ([]byte, error) {
		return nil, &exec.Error{Name: "signal-cli", Err: exec.ErrNotFound}
	}

	_, err := bridge.SendText("signal:+15551234567", "hello", "")
	if err == nil || !IsCommandError(err) || !IsSendNotDispatchedError(err) {
		t.Fatalf("SendText(exec.Error) = %v, want CommandError + IsSendNotDispatchedError", err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestHandleReceiveEditRaceWithFoldDoesNotRecreateLocalRow(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const raceTS = int64(1700000301000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Taylor", LastMessageTS: raceTS, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	sum := sha1.Sum([]byte(strings.Join([]string{convoID, "me", strconv.FormatInt(raceTS, 10)}, "\x1f")))
	scopedSrc := "local:" + hex.EncodeToString(sum[:])
	scopedLocalID := "signal:" + scopedSrc
	if _, _, err := store.ReconcileSignalDesktopMessage(&db.Message{
		MessageID:      scopedLocalID,
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "before fold",
		TimestampMS:    raceTS,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       scopedSrc,
	}, true, &db.SignalSyncState{SentAtVerified: true, BodySynthesizedKnown: true},
		func(existing, canonical *db.Message, existingState, canonicalState, state *db.SignalSyncState, hasMessage func(string) bool) (bool, string, *db.SignalSyncState) {
			return true, "", state
		},
	); err != nil {
		t.Fatalf("seed scoped local: %v", err)
	}

	bridge := &Bridge{account: "+15551230000", store: store, logger: zerolog.Nop(), configDir: t.TempDir()}
	editEnv := fmt.Sprintf(
		`{"account":"+15551230000","envelope":{"timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"edited after fold"}}}}}}`,
		raceTS+5000, raceTS, raceTS+5000,
	)

	var wg sync.WaitGroup
	wg.Add(2)
	start := make(chan struct{})
	var foldErr, recvErr error
	go func() {
		defer wg.Done()
		<-start
		foldErr = store.RecordOutgoingMessage(&db.Message{
			MessageID: fmt.Sprintf("signal:%d", raceTS), ConversationID: convoID,
			SenderName: "Me", SenderNumber: "+15551230000", Body: "before fold",
			TimestampMS: raceTS, Status: "sent", IsFromMe: true, SourcePlatform: "signal",
			SourceID: fmt.Sprintf("%d", raceTS),
		}, "")
	}()
	go func() {
		defer wg.Done()
		<-start
		recvErr = bridge.handleReceiveOutput("+15551230000", []byte(editEnv+"\n"))
	}()
	close(start)
	wg.Wait()

	if foldErr != nil || recvErr != nil {
		t.Fatalf("concurrent fold/edit errors: fold=%v recv=%v", foldErr, recvErr)
	}
	if oldLocal, _ := store.GetMessageByID(scopedLocalID); oldLocal != nil {
		t.Fatalf("stale local row resurrected: %+v", oldLocal)
	}
	canonicalID := fmt.Sprintf("signal:%d", raceTS)
	got, err := store.GetMessageByID(canonicalID)
	if err != nil || got == nil || got.Body != "edited after fold" {
		t.Fatalf("canonical after race = %+v, %v; want edited after fold", got, err)
	}
	rows, err := store.GetMessagesByConversation(convoID, 10)
	if err != nil || len(rows) != 1 || rows[0].MessageID != canonicalID {
		t.Fatalf("conversation rows after fold/edit race = %+v, %v; want single canonical row", rows, err)
	}
}

func TestSendMediaLiteralPhotoCaptionProtectedAgainstSentSyncReplay(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Taylor", LastMessageTS: 1700000000123, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}
	success, err := os.ReadFile(filepath.Join("testdata", "send-media-success.json"))
	if err != nil {
		t.Fatalf("read success fixture: %v", err)
	}
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(success), nil
	})

	// SendMedia with explicit user caption "[Photo]".
	msg, err := bridge.SendMedia(convoID, []byte("png-bytes"), "photo.png", "image/png", "[Photo]", "")
	if err != nil {
		t.Fatalf("SendMedia(): %v", err)
	}
	if err := store.RecordOutgoingMessage(msg, ""); err != nil {
		t.Fatalf("RecordOutgoingMessage(): %v", err)
	}

	// Sent-sync replay arriving with a different body and unedited provenance must
	// NOT treat the explicit "[Photo]" caption as a synthesized placeholder.
	replay := `{"account":"+15551230000","envelope":{"source":"+15551230000","sourceNumber":"+15551230000","timestamp":1700000000123,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","timestamp":1700000000123,"message":"fallback text","attachments":[{"contentType":"image/png","id":"remote-attachment-1"}]}}}}`
	if err := bridge.handleReceiveOutput("+15551230000", []byte(replay+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(): %v", err)
	}

	got, err := store.GetMessageByID(msg.MessageID)
	if err != nil || got == nil {
		t.Fatalf("GetMessageByID(): %+v, %v", got, err)
	}
	if got.Body != "[Photo]" {
		t.Fatalf("Body after sync replay = %q, want literal caption [Photo] preserved", got.Body)
	}
}

func TestLiveEditAndReactionPreferVerifiedSentRowOverUnverifiedLocalRow(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const ts = int64(1700000999000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", LastMessageTS: ts, SourcePlatform: "signal",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	sum := sha1.Sum([]byte(strings.Join([]string{convoID, "me", strconv.FormatInt(ts, 10)}, "\x1f")))
	unverifiedLocalID := "signal:local:" + hex.EncodeToString(sum[:])
	if err := store.UpsertMessage(&db.Message{
		MessageID:      unverifiedLocalID,
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "text A",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(unverifiedLocalID, "signal:"),
	}); err != nil {
		t.Fatalf("seed unverified local text A: %v", err)
	}

	sentSum := sha1.Sum([]byte(strings.Join([]string{"sent", convoID, "me", strconv.FormatInt(ts, 10)}, "\x1f")))
	verifiedSentID := "signal:sent:" + hex.EncodeToString(sentSum[:])
	// Simulate Desktop importer promoting distinct photo B onto signal:sent: at ts.
	if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&db.Message{
		MessageID:      unverifiedLocalID,
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "photo B caption",
		TimestampMS:    ts,
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        "signallocal:photo-b",
		MimeType:       "image/jpeg",
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(unverifiedLocalID, "signal:"),
	}, db.SignalDesktopReconcileOptions{
		MatchMediaID:       "signallocal:photo-b",
		HasSentAt:          true,
		HasDesktopMedia:    true,
		DesktopContentType: "image/jpeg",
		InitialState:       &db.SignalSyncState{SentAtVerified: true, BodySynthesizedKnown: true},
	}, nil); err != nil {
		t.Fatalf("ReconcileSignalDesktopMessageWithOptions: %v", err)
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	// Live edit for B at ts must target verifiedSentID, leaving unverifiedLocalID untouched.
	editPayload := fmt.Sprintf(`{"account":"+15551230000","envelope":{"source":"+15551230000","sourceNumber":"+15551230000","timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"photo B edited"}}}}}}`, ts+500, ts+500, ts, ts+500)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(editPayload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(edit): %v", err)
	}

	// Live reaction for B at ts must target verifiedSentID, leaving unverifiedLocalID untouched.
	reactPayload := fmt.Sprintf(`{"account":"+15551230000","envelope":{"source":"+15551234567","sourceNumber":"+15551234567","timestamp":%d,"dataMessage":{"timestamp":%d,"reaction":{"emoji":"❤️","targetAuthor":"+15551230000","targetSentTimestamp":%d,"isRemove":false}}}}`, ts+800, ts+800, ts)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(reactPayload+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(reaction): %v", err)
	}

	gotA, _ := store.GetMessageByID(unverifiedLocalID)
	if gotA == nil || gotA.Body != "text A" || gotA.Edited || gotA.Reactions != "" {
		t.Fatalf("unverified text A altered by edit/reaction = %+v, want untouched", gotA)
	}
	gotB, _ := store.GetMessageByID(verifiedSentID)
	if gotB == nil || gotB.Body != "photo B edited" || !gotB.Edited || !strings.Contains(gotB.Reactions, "❤️") {
		t.Fatalf("verified photo B = %+v, want edited body and ❤️ reaction", gotB)
	}
}

func TestSignalSelectorsAcceptSenderlessVerifiedOutgoingAndPreferUncertainWindowOverDifferentVerified(t *testing.T) {
	store, err := db.New(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("db.New: %v", err)
	}
	defer store.Close()

	const convoID = "signal:+15551234567"
	const tsExact = int64(1700002000000)
	const tsWin = int64(1700002010000)
	if err := store.UpsertConversation(&db.Conversation{
		ConversationID: convoID, Name: "Peer", SourcePlatform: "signal", LastMessageTS: tsWin + 1000, Participants: "[]",
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// P2 #3: CLI import without --account left verified outgoing photo B with SenderNumber="",
	// while same-time unverified text A has SenderNumber="+15551230000".
	unverifiedSum := sha1.Sum([]byte(strings.Join([]string{convoID, "me", strconv.FormatInt(tsExact, 10)}, "\x1f")))
	unverifiedTextID := "signal:local:" + hex.EncodeToString(unverifiedSum[:])
	sentSum := sha1.Sum([]byte(strings.Join([]string{"sent", convoID, "me", strconv.FormatInt(tsExact, 10)}, "\x1f")))
	senderlessPhotoID := "signal:sent:" + hex.EncodeToString(sentSum[:])
	if err := store.UpsertMessage(&db.Message{
		MessageID:      unverifiedTextID,
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "+15551230000",
		Body:           "text A",
		TimestampMS:    tsExact,
		Status:         "sent",
		IsFromMe:       true,
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(unverifiedTextID, "signal:"),
	}); err != nil {
		t.Fatalf("seed unverifiedTextID: %v", err)
	}
	if _, _, err := store.ReconcileSignalDesktopMessageWithOptions(&db.Message{
		MessageID:      unverifiedTextID,
		ConversationID: convoID,
		SenderName:     "Me",
		SenderNumber:   "",
		Body:           "[Photo]",
		TimestampMS:    tsExact,
		Status:         "sent",
		IsFromMe:       true,
		MediaID:        "signallocal:photo-cli-no-account",
		MimeType:       "image/jpeg",
		SourcePlatform: "signal",
		SourceID:       strings.TrimPrefix(unverifiedTextID, "signal:"),
	}, db.SignalDesktopReconcileOptions{
		MatchMediaID:       "signallocal:photo-cli-no-account",
		HasSentAt:          true,
		HasDesktopMedia:    true,
		DesktopContentType: "image/jpeg",
		InitialState:       &db.SignalSyncState{SentAtVerified: true, BodySynthesized: true, BodySynthesizedKnown: true},
	}, nil); err != nil {
		t.Fatalf("seed senderless verified photo B: %v", err)
	}

	// P2 #6: Peer's message A stored under received time tsWin-500 vs peer's verified message B at tsWin+500.
	uncertainAID := "signal:received:peer-a"
	verifiedBID := fmt.Sprintf("signal:%d", tsWin+500)
	for _, m := range []*db.Message{
		{
			MessageID: uncertainAID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
			Body: "uncertain A", TimestampMS: tsWin - 500, Status: "received",
			SourcePlatform: "signal", SourceID: "received:peer-a",
		},
		{
			MessageID: verifiedBID, ConversationID: convoID, SenderName: "Peer", SenderNumber: "+15551234567",
			Body: "verified B", TimestampMS: tsWin + 500, Status: "received",
			SourcePlatform: "signal", SourceID: fmt.Sprintf("%d", tsWin+500),
		},
	} {
		if err := store.UpsertMessage(m); err != nil {
			t.Fatalf("seed %s: %v", m.MessageID, err)
		}
	}

	bridge := &Bridge{
		account:   "+15551230000",
		connected: true,
		configDir: t.TempDir(),
		store:     store,
		logger:    zerolog.Nop(),
	}

	// Own-account sent-sync edit and reaction must both select senderlessPhotoID over unverifiedTextID.
	ownEdit := fmt.Sprintf(`{"account":"+15551230000","envelope":{"source":"+15551230000","sourceNumber":"+15551230000","timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"photo B caption"}}}}}}`, tsExact+500, tsExact+500, tsExact, tsExact+500)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(ownEdit+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(ownEdit): %v", err)
	}
	ownReact := fmt.Sprintf(`{"account":"+15551230000","envelope":{"source":"+15551234567","sourceNumber":"+15551234567","timestamp":%d,"dataMessage":{"timestamp":%d,"reaction":{"emoji":"❤️","targetAuthor":"+15551230000","targetSentTimestamp":%d,"isRemove":false}}}}`, tsExact+800, tsExact+800, tsExact)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(ownReact+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(ownReact): %v", err)
	}
	if gotA, _ := store.GetMessageByID(unverifiedTextID); gotA == nil || gotA.Body != "text A" || gotA.Edited || gotA.Reactions != "" {
		t.Fatalf("unverified text A altered = %+v, want untouched", gotA)
	}
	if gotB, _ := store.GetMessageByID(senderlessPhotoID); gotB == nil || gotB.Body != "photo B caption" || !gotB.Edited || !strings.Contains(gotB.Reactions, "❤️") {
		t.Fatalf("senderless verified photo B = %+v, want edited body and ❤️ reaction", gotB)
	}

	// Incoming edit and reaction targeting tsWin must both select uncertainAID over verifiedBID.
	peerEdit := fmt.Sprintf(`{"account":"+15551230000","envelope":{"source":"+15551234567","sourceNumber":"+15551234567","timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"uncertain A edited"}}}}`, tsWin+1500, tsWin, tsWin+1500)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(peerEdit+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(peerEdit): %v", err)
	}
	peerReact := fmt.Sprintf(`{"account":"+15551230000","envelope":{"source":"+15551230000","sourceNumber":"+15551230000","timestamp":%d,"syncMessage":{"sentMessage":{"destinationNumber":"+15551234567","timestamp":%d,"reaction":{"emoji":"👍","targetAuthor":"+15551234567","targetSentTimestamp":%d,"isRemove":false}}}}}`, tsWin+1800, tsWin+1800, tsWin)
	if err := bridge.handleReceiveOutput("+15551230000", []byte(peerReact+"\n")); err != nil {
		t.Fatalf("handleReceiveOutput(peerReact): %v", err)
	}
	if gotWinA, _ := store.GetMessageByID(uncertainAID); gotWinA == nil || gotWinA.Body != "uncertain A edited" || !gotWinA.Edited || !strings.Contains(gotWinA.Reactions, "👍") {
		t.Fatalf("uncertain A = %+v, want edited body and 👍 reaction", gotWinA)
	}
	if gotWinB, _ := store.GetMessageByID(verifiedBID); gotWinB == nil || gotWinB.Body != "verified B" || gotWinB.Edited || gotWinB.Reactions != "" {
		t.Fatalf("different verified B altered = %+v, want untouched", gotWinB)
	}
}
