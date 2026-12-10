//go:build unix

package signallive

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/rs/zerolog"
)

func TestDownloadMediaContextRejectsFIFOWithoutBlocking(t *testing.T) {
	cfgDir := t.TempDir()
	attachmentsDir := filepath.Join(cfgDir, "attachments")
	if err := os.MkdirAll(attachmentsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	storedFIFO := filepath.Join(attachmentsDir, "fifo-stored")
	if err := syscall.Mkfifo(storedFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	localFIFO := filepath.Join(t.TempDir(), "fifo-local")
	if err := syscall.Mkfifo(localFIFO, 0o600); err != nil {
		t.Fatal(err)
	}

	bridge := &Bridge{
		configDir: cfgDir,
		account:   "+15551230000",
		connected: false,
		logger:    zerolog.Nop(),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Stored attachment FIFO with daemon down must not block on os.Open.
	storedMsg := &db.Message{
		ConversationID: "signal:+15550001111",
		MediaID:        "signalatt:fifo-stored",
		MimeType:       "video/mp4",
	}
	doneStored := make(chan error, 1)
	go func() {
		_, _, err := bridge.DownloadMediaContext(ctx, storedMsg, 1024)
		doneStored <- err
	}()
	select {
	case err := <-doneStored:
		if err == nil {
			t.Fatal("expected error when stored attachment is a FIFO and daemon is down")
		}
	case <-time.After(150 * time.Millisecond):
		t.Fatal("DownloadMediaContext blocked opening stored attachment FIFO")
	}

	// Explicit local attachment FIFO must also fail without blocking on os.Open.
	localMsg := &db.Message{
		ConversationID: "signal:+15550001111",
		MediaID:        encodeSignalLocalAttachmentRef(localFIFO),
		MimeType:       "video/mp4",
	}
	doneLocal := make(chan error, 1)
	go func() {
		_, _, err := bridge.DownloadMediaContext(ctx, localMsg, 1024)
		doneLocal <- err
	}()
	select {
	case err := <-doneLocal:
		if err == nil {
			t.Fatal("expected error when local attachment is a FIFO")
		}
	case <-time.After(150 * time.Millisecond):
		t.Fatal("DownloadMediaContext blocked opening local attachment FIFO")
	}
}
