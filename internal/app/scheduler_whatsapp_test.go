package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"

	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

// A scheduled WhatsApp message is sent again only if the bridge says the last
// try never went out. Otherwise it fails at once: each try has a new message
// ID, so another one could deliver the message twice.
func TestScheduledWhatsAppSendIsRetriedOnlyIfNothingWentOut(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		sends  int
		status string
	}{
		{"no answer", fmt.Errorf("send WhatsApp message: %w", whatsmeow.ErrMessageTimedOut), 1, db.ScheduleStatusFailed},
		{"cut off", fmt.Errorf("send WhatsApp message: %w", context.DeadlineExceeded), 1, db.ScheduleStatusFailed},
		{"connection lost after sending", fmt.Errorf("send WhatsApp message: %w", whatsmeow.ErrNotConnected), 1, db.ScheduleStatusFailed},
		{"upload timed out", fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, context.DeadlineExceeded), scheduleMaxAttempts, db.ScheduleStatusFailed},
		{"not connected", fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, whatsmeow.ErrNotConnected), scheduleMaxAttempts, db.ScheduleStatusFailed},
		{"sent", nil, 1, db.ScheduleStatusSent},
	} {
		for _, kind := range []string{"text", "media"} {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				a := newSchedulerTestApp(t)
				var changed []string
				a.OnMessagesChange = func(conversationID string) { changed = append(changed, conversationID) }
				sends := map[string]int{}
				send := func(kind string) (*db.Message, error) {
					sends[kind]++
					if c.err != nil {
						return nil, c.err
					}
					return &db.Message{MessageID: "wa1", ConversationID: "whatsapp:15551234567@s.whatsapp.net", IsFromMe: true}, nil
				}
				connected, text, media := whatsAppConnected, sendWhatsAppText, sendWhatsAppMedia
				t.Cleanup(func() { whatsAppConnected, sendWhatsAppText, sendWhatsAppMedia = connected, text, media })
				whatsAppConnected = func(*App) bool { return true }
				sendWhatsAppText = func(*App, string, string, string) (*db.Message, error) {
					return send("text")
				}
				sendWhatsAppMedia = func(*App, string, []byte, string, string, string, string) (*db.Message, error) {
					return send("media")
				}

				now := time.Now().UnixMilli()
				sm := &db.ScheduledMessage{
					ID: "s1", ConversationID: "whatsapp:15551234567@s.whatsapp.net", Body: "scheduled hi",
					SendAt: now - 1000, Status: db.ScheduleStatusPending, CreatedAt: now,
				}
				if kind == "media" {
					sm.MediaData, sm.MediaFilename, sm.MediaMime = []byte("png"), "pic.png", "image/png"
				}
				if err := a.Store.CreateScheduledMessage(sm); err != nil {
					t.Fatalf("seed: %v", err)
				}
				for i := 0; i < scheduleMaxAttempts+1; i++ {
					a.processDueScheduledMessages()
				}

				if sends[kind] != c.sends || len(sends) != 1 {
					t.Fatalf("sends = %v, want %d of %s", sends, c.sends, kind)
				}
				got, err := a.Store.GetScheduledMessage("s1")
				if err != nil {
					t.Fatalf("get: %v", err)
				}
				unclear := c.status == db.ScheduleStatusFailed && c.sends == 1
				if got.Status != c.status || strings.Contains(got.LastError, "may have gone out") != unclear {
					t.Fatalf("at the end = %+v, want %s, saying it may have gone out: %t", got, c.status, unclear)
				}
				if len(changed) != 1 || changed[0] != sm.ConversationID {
					t.Fatalf("threads told to refresh = %v, want this one once, at the end", changed)
				}
			})
		}
	}
}
