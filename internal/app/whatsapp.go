package app

import (
	"context"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/db"
	"github.com/maxghenis/openmessage/internal/whatsapplive"
)

// The scheduler's WhatsApp calls, replaced in tests.
var (
	whatsAppConnected = func(a *App) bool { return a.WhatsAppStatus().Connected }
	sendWhatsAppText  = (*App).SendWhatsAppText
	sendWhatsAppMedia = (*App).SendWhatsAppMedia
)

func (a *App) ensureWhatsApp() (*whatsapplive.Bridge, error) {
	a.whatsAppMu.Lock()
	defer a.whatsAppMu.Unlock()

	if a.WhatsApp != nil {
		return a.WhatsApp, nil
	}

	bridge, err := whatsapplive.New(a.WhatsAppSessionPath, a.Store, a.Logger, whatsapplive.Callbacks{
		OnConversationsChange: a.emitConversationsChange,
		OnIncomingMessage:     a.OnIncomingMessage,
		OnReadReceiptCandidate: func(c bridge.ReadReceiptCandidate) {
			if a.OnReadReceiptCandidate != nil {
				a.OnReadReceiptCandidate(c)
			}
		},
		OnMessagesChange:  a.emitMessagesChange,
		OnConnectionError: a.reportWhatsAppLifecycleError,
		OnStatusChange: func() {
			if a.OnWhatsAppStatusChange != nil {
				a.OnWhatsAppStatusChange()
			}
		},
		OnTypingChange: a.OnTypingChange,
	})
	if err != nil {
		return nil, err
	}

	bridge.KeepLeftGroups = a.KeepLeftGroups
	a.WhatsApp = bridge
	return bridge, nil
}

func (a *App) GetWhatsApp() *whatsapplive.Bridge {
	a.whatsAppMu.Lock()
	defer a.whatsAppMu.Unlock()
	return a.WhatsApp
}

// InitializeWhatsApp constructs the legacy operation surface without starting
// a transport. Runtime connection and pairing ownership belongs to the bridge
// supervisor assembled by cmd.
func (a *App) InitializeWhatsApp() (*whatsapplive.Bridge, error) {
	return a.ensureWhatsApp()
}

func (a *App) LoadAndConnectWhatsApp() error {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	if err := bridge.ConnectIfPaired(); err != nil {
		return fmt.Errorf("connect WhatsApp bridge: %w", err)
	}
	return nil
}

func (a *App) StartWhatsAppConnect() error {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	if err := bridge.Connect(); err != nil {
		return fmt.Errorf("connect WhatsApp bridge: %w", err)
	}
	return nil
}

func (a *App) PairWhatsAppPhone(phone string) (string, error) {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return "", fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	return bridge.PairPhone(phone)
}

func (a *App) UnpairWhatsApp() error {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	if err := bridge.Unpair(); err != nil {
		return fmt.Errorf("unpair WhatsApp bridge: %w", err)
	}
	return nil
}

func (a *App) WhatsAppStatus() whatsapplive.StatusSnapshot {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		a.Logger.Warn().Err(err).Msg("Failed to initialize WhatsApp bridge for status")
		return whatsapplive.StatusSnapshot{LastError: err.Error()}
	}
	return bridge.Status()
}

func (a *App) WhatsAppQRCode() (whatsapplive.QRSnapshot, error) {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return whatsapplive.QRSnapshot{}, fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	return bridge.QRCode()
}

func (a *App) UsesWhatsAppLiveBridge() bool {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return false
	}
	return bridge.UsesLiveSession()
}

func (a *App) SendWhatsAppText(conversationID, body, replyToID string) (*db.Message, error) {
	return a.SendWhatsAppTextWithID(conversationID, body, replyToID, "")
}

func (a *App) SendWhatsAppTextWithID(conversationID, body, replyToID, requestID string) (*db.Message, error) {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return nil, fmt.Errorf("%w: init WhatsApp bridge: %w", whatsapplive.ErrSendNotDispatched, err)
	}
	return bridge.SendTextWithID(conversationID, body, replyToID, requestID)
}

func (a *App) SendWhatsAppMedia(conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
	return a.SendWhatsAppMediaContext(context.Background(), conversationID, data, filename, mime, caption, replyToID)
}

func (a *App) SendWhatsAppMediaContext(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID string) (*db.Message, error) {
	return a.SendWhatsAppMediaContextWithID(ctx, conversationID, data, filename, mime, caption, replyToID, "")
}

func (a *App) SendWhatsAppMediaContextWithID(ctx context.Context, conversationID string, data []byte, filename, mime, caption, replyToID, requestID string) (*db.Message, error) {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return nil, fmt.Errorf("%w: init WhatsApp bridge: %w", whatsapplive.ErrSendNotDispatched, err)
	}
	return bridge.SendMediaContextWithID(ctx, conversationID, data, filename, mime, caption, replyToID, requestID)
}

func (a *App) SendWhatsAppReaction(conversationID, messageID, emoji, action string) error {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	return bridge.SendReaction(conversationID, messageID, emoji, action)
}

func (a *App) EditWhatsAppMessage(conversationID, messageID, body string) (*db.Message, error) {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return nil, fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	return bridge.EditMessage(conversationID, messageID, body)
}

func (a *App) LeaveWhatsAppGroup(conversationID string) error {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	if err := bridge.LeaveGroup(conversationID); err != nil {
		return fmt.Errorf("leave WhatsApp group: %w", err)
	}
	return nil
}

func (a *App) DownloadWhatsAppMedia(msg *db.Message) ([]byte, string, error) {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return nil, "", fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	return bridge.DownloadStoredMedia(msg)
}

func (a *App) WhatsAppAvatar(conversationID string) ([]byte, string, error) {
	bridge, err := a.ensureWhatsApp()
	if err != nil {
		return nil, "", fmt.Errorf("init WhatsApp bridge: %w", err)
	}
	return bridge.ProfilePhoto(conversationID)
}

// SendWhatsAppReadReceiptWithClient dispatches a WhatsApp read receipt strictly
// through the client that received the message, only if it is still current.
func (a *App) SendWhatsAppReadReceiptWithClient(ctx context.Context, client any, conversationID string, messageIDs []string, senderID string, readAt time.Time) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", whatsapplive.ErrSendNotDispatched, err)
		}
	}
	bridge := a.GetWhatsApp()
	if bridge == nil {
		return whatsapplive.ErrReadReceiptClientChanged
	}
	waClient, ok := client.(*whatsmeow.Client)
	if !ok || waClient == nil {
		return whatsapplive.ErrReadReceiptClientChanged
	}
	return bridge.MarkReadWithClient(ctx, waClient, conversationID, messageIDs, senderID, readAt)
}
