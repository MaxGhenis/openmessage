package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/signallive"
	"github.com/maxghenis/openmessage/internal/v2keys"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

func TestAppSendWhatsAppReadReceiptWithClientRejectsRetiredClient(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "wa-session.db")
	bridge, err := whatsapplive.New(sessionPath, nil, zerolog.Nop(), whatsapplive.Callbacks{})
	if err != nil {
		t.Fatalf("whatsapplive.New(): %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	a := &App{WhatsApp: bridge, Logger: zerolog.Nop()}
	const convID = "whatsapp:15551110001@s.whatsapp.net"

	// A retired client differs from bridge's active *whatsmeow.Client.
	// MarkReadWithClient must reject it with ErrReadReceiptClientChanged rather
	// than falling through to MarkReadRequestContext (which returns ErrNotConnected).
	retiredClient := &whatsmeow.Client{}
	err = a.SendWhatsAppReadReceiptWithClient(context.Background(), retiredClient, convID, []string{"msg-1"}, "", time.Now())
	if !errors.Is(err, whatsapplive.ErrReadReceiptClientChanged) {
		t.Fatalf("SendWhatsAppReadReceiptWithClient(retired) err = %v, want ErrReadReceiptClientChanged", err)
	}

	if err := a.SendWhatsAppReadReceiptWithClient(context.Background(), "not-a-client", convID, []string{"msg-2"}, "", time.Now()); !errors.Is(err, whatsapplive.ErrReadReceiptClientChanged) {
		t.Fatalf("SendWhatsAppReadReceiptWithClient(wrong type) err = %v, want ErrReadReceiptClientChanged", err)
	}

	if err := (&App{Logger: zerolog.Nop()}).SendWhatsAppReadReceiptWithClient(context.Background(), retiredClient, convID, []string{"msg-3"}, "", time.Now()); !errors.Is(err, whatsapplive.ErrReadReceiptClientChanged) {
		t.Fatalf("SendWhatsAppReadReceiptWithClient(nil bridge) err = %v, want ErrReadReceiptClientChanged", err)
	}
}

type retiredSignalDaemon struct {
	signallive.SignalDaemon
}

func TestAppSendSignalReadReceiptWithClientGuardsInvalidClient(t *testing.T) {
	bridge, err := signallive.New(t.TempDir(), nil, zerolog.Nop(), signallive.Callbacks{})
	if err != nil {
		t.Fatalf("signallive.New(): %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	a := &App{Signal: bridge, Logger: zerolog.Nop()}
	const (
		convID = "signal:+15551110001"
		sender = "+15551110001"
	)
	targets := []signallive.ReadReceiptTarget{{
		RemoteID: v2keys.SignalIncomingSourceID(convID, sender, 1700000001000),
		AuthorID: sender,
		SentAt:   time.UnixMilli(1700000001000),
	}}

	// A non-nil SignalDaemon that differs from bridge's active daemon must be
	// rejected by bridge.SendReadReceiptWithDaemon with ErrReadReceiptClientChanged
	// rather than falling through to SendReadReceiptRequestContext.
	retiredDaemon := &retiredSignalDaemon{}
	if err := a.SendSignalReadReceiptWithClient(context.Background(), retiredDaemon, convID, targets); !errors.Is(err, signallive.ErrReadReceiptClientChanged) {
		t.Fatalf("SendSignalReadReceiptWithClient(retired) err = %v, want ErrReadReceiptClientChanged", err)
	}
	if err := a.SendSignalReadReceiptWithClient(context.Background(), "not-a-daemon", convID, targets); !errors.Is(err, signallive.ErrReadReceiptClientChanged) {
		t.Fatalf("SendSignalReadReceiptWithClient(wrong type) err = %v, want ErrReadReceiptClientChanged", err)
	}
	if err := a.SendSignalReadReceiptWithClient(context.Background(), nil, convID, targets); !errors.Is(err, signallive.ErrReadReceiptClientChanged) {
		t.Fatalf("SendSignalReadReceiptWithClient(nil) err = %v, want ErrReadReceiptClientChanged", err)
	}
	if err := (&App{Logger: zerolog.Nop()}).SendSignalReadReceiptWithClient(context.Background(), retiredDaemon, convID, targets); !errors.Is(err, signallive.ErrReadReceiptClientChanged) {
		t.Fatalf("SendSignalReadReceiptWithClient(nil bridge) err = %v, want ErrReadReceiptClientChanged", err)
	}
}

func TestAppSendWhatsAppReadReceiptWithClientPreDispatchCancel(t *testing.T) {
	a := &App{Logger: zerolog.Nop()}
	const convID = "whatsapp:15551110001@s.whatsapp.net"
	client := &whatsmeow.Client{}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := a.SendWhatsAppReadReceiptWithClient(canceledCtx, client, convID, []string{"msg-1"}, "", time.Now())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SendWhatsAppReadReceiptWithClient(canceled) err = %v, want context.Canceled", err)
	}
	if !errors.Is(err, whatsapplive.ErrSendNotDispatched) {
		t.Fatalf("SendWhatsAppReadReceiptWithClient(canceled) err = %v, want ErrSendNotDispatched", err)
	}

	expiredCtx, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expire()
	err = a.SendWhatsAppReadReceiptWithClient(expiredCtx, client, convID, []string{"msg-2"}, "", time.Now())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SendWhatsAppReadReceiptWithClient(expired) err = %v, want context.DeadlineExceeded", err)
	}
	if !errors.Is(err, whatsapplive.ErrSendNotDispatched) {
		t.Fatalf("SendWhatsAppReadReceiptWithClient(expired) err = %v, want ErrSendNotDispatched", err)
	}
}

func TestAppSendSignalReadReceiptWithClientPreDispatchCancel(t *testing.T) {
	a := &App{Logger: zerolog.Nop()}
	const (
		convID = "signal:+15551110001"
		sender = "+15551110001"
	)
	targets := []signallive.ReadReceiptTarget{{
		RemoteID: v2keys.SignalIncomingSourceID(convID, sender, 1700000001000),
		AuthorID: sender,
		SentAt:   time.UnixMilli(1700000001000),
	}}
	daemon := &retiredSignalDaemon{}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := a.SendSignalReadReceiptWithClient(canceledCtx, daemon, convID, targets)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SendSignalReadReceiptWithClient(canceled) err = %v, want context.Canceled", err)
	}
	var opErr bridge.OpError
	if !errors.As(err, &opErr) || opErr.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf("SendSignalReadReceiptWithClient(canceled) err = %v, want bridge.OpError with DispatchNotCalled", err)
	}

	expiredCtx, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expire()
	err = a.SendSignalReadReceiptWithClient(expiredCtx, daemon, convID, targets)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SendSignalReadReceiptWithClient(expired) err = %v, want context.DeadlineExceeded", err)
	}
	opErr = bridge.OpError{}
	if !errors.As(err, &opErr) || opErr.Dispatch != bridge.DispatchNotCalled {
		t.Fatalf("SendSignalReadReceiptWithClient(expired) err = %v, want bridge.OpError with DispatchNotCalled", err)
	}
}
