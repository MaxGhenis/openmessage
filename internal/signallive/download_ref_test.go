package signallive

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/media"
	"github.com/rs/zerolog"
)

func TestBridgeDownloadMediaRefRoutesRemoteRecipientAndGroup(t *testing.T) {
	tests := []struct {
		name       string
		target     string
		isGroup    bool
		wantTarget map[string]any
	}{
		{
			name:   "recipient",
			target: "+15551234567",
			wantTarget: map[string]any{
				"account":   "+15551230000",
				"id":        "attachment-123",
				"recipient": "+15551234567",
			},
		},
		{
			name:    "group",
			target:  "group-token",
			isGroup: true,
			wantTarget: map[string]any{
				"account": "+15551230000",
				"id":      "attachment-123",
				"groupId": "group-token",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridge := &Bridge{configDir: t.TempDir(), logger: zerolog.Nop()}
			var capturedMethod string
			var capturedParams map[string]any
			installDaemonCallForTest(bridge, func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
				capturedMethod = method
				capturedParams = maps.Clone(params)
				return json.RawMessage(`{"data":"cmVtb3RlLWJ5dGVz"}`), nil
			})

			data, mimeType, err := bridge.DownloadMediaRef(
				"+15551230000",
				"remote",
				"attachment-123",
				"",
				tc.target,
				tc.isGroup,
			)
			if err != nil {
				t.Fatalf("DownloadMediaRef(remote): %v", err)
			}
			if string(data) != "remote-bytes" || mimeType != "" {
				t.Fatalf("DownloadMediaRef(remote) = (%q, %q), want remote-bytes and empty transport MIME", data, mimeType)
			}
			if capturedMethod != "getAttachment" || !maps.Equal(capturedParams, tc.wantTarget) {
				t.Fatalf("daemon call = (%q, %#v), want (getAttachment, %#v)", capturedMethod, capturedParams, tc.wantTarget)
			}
		})
	}
}

func TestBridgeDownloadMediaRefRoutesLocalPathWithoutDaemon(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local attachment.bin")
	if err := os.WriteFile(path, []byte("local-bytes"), 0o600); err != nil {
		t.Fatalf("write local attachment: %v", err)
	}
	bridge := &Bridge{configDir: t.TempDir(), logger: zerolog.Nop()}
	called := false
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		called = true
		return nil, errors.New("daemon must not run for local attachment")
	})

	data, mimeType, err := bridge.DownloadMediaRef(
		"+15551230000",
		"local",
		"",
		path,
		"",
		false,
	)
	if err != nil {
		t.Fatalf("DownloadMediaRef(local): %v", err)
	}
	if string(data) != "local-bytes" || mimeType != "" {
		t.Fatalf("DownloadMediaRef(local) = (%q, %q), want local-bytes and empty transport MIME", data, mimeType)
	}
	if called {
		t.Fatal("DownloadMediaRef(local) invoked daemon")
	}
}

func TestBridgeDownloadMediaRefClassifiesRemoteCommandFailure(t *testing.T) {
	bridge := &Bridge{configDir: t.TempDir(), logger: zerolog.Nop()}
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		return nil, errors.New("authorization failed")
	})

	_, _, err := bridge.DownloadMediaRef(
		"+15551230000", "remote", "attachment-123", "", "+15551234567", false,
	)
	if err == nil || !IsCommandError(err) {
		t.Fatalf("DownloadMediaRef(remote) error = %v, want CommandError", err)
	}
}

func TestBridgeDownloadMediaRefRejectsUnknownKindBeforeIO(t *testing.T) {
	bridge := &Bridge{configDir: t.TempDir(), logger: zerolog.Nop()}
	called := false
	installDaemonCallForTest(bridge, func(context.Context, string, map[string]any) (json.RawMessage, error) {
		called = true
		return nil, nil
	})

	_, _, err := bridge.DownloadMediaRef(
		"+15551230000", "archive", "attachment-123", "/tmp/a", "+15551234567", false,
	)
	if err == nil {
		t.Fatal("DownloadMediaRef(unknown kind) error = nil")
	}
	if called {
		t.Fatal("DownloadMediaRef(unknown kind) invoked daemon")
	}
}

func TestBridgeDownloadMediaLegacyGroupBehaviorSurvivesCoreExtraction(t *testing.T) {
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
		// Raw, unpadded base64 preserves the legacy decoder fallback as well as
		// the recipient/group RPC shape through the extracted core.
		return json.RawMessage(`{"data":"bGVnYWN5LWdyb3VwIQ"}`), nil
	})

	data, mimeType, err := bridge.DownloadMedia(&db.Message{
		ConversationID: "signal-group:group-token",
		MediaID:        "signalatt:attachment-legacy",
		MimeType:       "image/gif",
	})
	if err != nil {
		t.Fatalf("DownloadMedia(legacy group): %v", err)
	}
	if string(data) != "legacy-group!" || mimeType != "image/gif" {
		t.Fatalf("DownloadMedia(legacy group) = (%q, %q), want legacy-group!/image-gif", data, mimeType)
	}
	wantParams := map[string]any{
		"account": "+15551230000",
		"id":      "attachment-legacy",
		"groupId": "group-token",
	}
	if capturedMethod != "getAttachment" || !maps.Equal(capturedParams, wantParams) {
		t.Fatalf("legacy daemon call = (%q, %#v), want (getAttachment, %#v)", capturedMethod, capturedParams, wantParams)
	}
}

func TestDownloadMediaContextEnforcesCapAndCancel(t *testing.T) {
	bridge := &Bridge{
		configDir: t.TempDir(),
		account:   "+15551230000",
		connected: true,
		logger:    zerolog.Nop(),
	}
	installDaemonCallForTest(bridge, func(ctx context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Encodes 13 raw bytes ("legacy-group!").
		return json.RawMessage(`{"data":"bGVnYWN5LWdyb3VwIQ"}`), nil
	})

	msg := &db.Message{
		ConversationID: "signal-group:group-token",
		MediaID:        "signalatt:attachment-legacy",
		MimeType:       "video/mp4",
	}
	if _, _, err := bridge.DownloadMediaContext(context.Background(), msg, 8); !errors.Is(err, media.ErrTooLarge) {
		t.Fatalf("remote signal cap err = %v, want media.ErrTooLarge", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := bridge.DownloadMediaContext(canceledCtx, msg, 64); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled signal ctx err = %v, want context.Canceled", err)
	}
}
