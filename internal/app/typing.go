package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/client"
)

const googleTypingMetaTTL = 5 * time.Minute

type googleTypingMeta struct {
	isRCS     bool
	sim       *gmproto.SIMPayload
	updatedAt time.Time
}

type googleTypingCache struct {
	mu      sync.RWMutex
	entries map[string]googleTypingMeta
}

var (
	getGoogleConversationForTyping = func(ctx context.Context, a *App, conversationID string) (*gmproto.Conversation, error) {
		if a == nil {
			return nil, fmt.Errorf(ErrNotConnected)
		}
		cli := a.GetClient()
		if cli == nil || cli.GM == nil {
			return nil, fmt.Errorf(ErrNotConnected)
		}
		return cli.GM.GetConversation(ctx, conversationID)
	}

	sendGoogleTyping = func(ctx context.Context, a *App, conversationID string, sim *gmproto.SIMPayload) error {
		if a == nil {
			return fmt.Errorf(ErrNotConnected)
		}
		cli := a.GetClient()
		if cli == nil || cli.GM == nil {
			return fmt.Errorf(ErrNotConnected)
		}
		return cli.GM.SetTyping(ctx, conversationID, sim)
	}

	sendWhatsAppTyping = func(ctx context.Context, a *App, conversationID string, typing bool) error {
		if a == nil {
			return fmt.Errorf("WhatsApp bridge not initialized")
		}
		bridge := a.GetWhatsApp()
		if bridge == nil {
			return fmt.Errorf("WhatsApp bridge not initialized")
		}
		return bridge.SendTyping(ctx, conversationID, typing)
	}

	sendSignalTyping = func(ctx context.Context, a *App, conversationID string, typing bool) error {
		if a == nil {
			return fmt.Errorf("Signal bridge not initialized")
		}
		bridge := a.GetSignal()
		if bridge == nil {
			return fmt.Errorf("Signal bridge not initialized")
		}
		return bridge.SendTyping(ctx, conversationID, typing)
	}
)

func (a *App) emitTypingState(conversationID, senderName, senderNumber string, typing bool, media string) {
	if a == nil {
		return
	}
	if a.OnTypingState != nil {
		a.OnTypingState(conversationID, senderName, senderNumber, typing, media)
		return
	}
	if a.OnTypingChange != nil {
		a.OnTypingChange(conversationID, senderName, senderNumber, typing)
	}
}

func (a *App) emitLegacyTypingChange(conversationID, senderName, senderNumber string, typing bool) {
	a.emitTypingState(conversationID, senderName, senderNumber, typing, "")
}

// SetGoogleConversationMeta records whether a Google conversation uses RCS
// and caches its active outgoing SIM payload for outbound typing notifications.
func (a *App) SetGoogleConversationMeta(conversationID string, isRCS bool, sim *gmproto.SIMPayload) {
	if a == nil {
		return
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return
	}
	var cloned *gmproto.SIMPayload
	if sim != nil {
		cloned = proto.Clone(sim).(*gmproto.SIMPayload)
	}
	a.googleTyping.mu.Lock()
	if a.googleTyping.entries == nil {
		a.googleTyping.entries = make(map[string]googleTypingMeta)
	}
	a.googleTyping.entries[id] = googleTypingMeta{
		isRCS:     isRCS,
		sim:       cloned,
		updatedAt: time.Now(),
	}
	a.googleTyping.mu.Unlock()
}

func (a *App) cachedGoogleTypingMeta(conversationID string) (isRCS bool, sim *gmproto.SIMPayload, ok bool) {
	if a == nil {
		return false, nil, false
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return false, nil, false
	}
	a.googleTyping.mu.RLock()
	entry, exists := a.googleTyping.entries[id]
	a.googleTyping.mu.RUnlock()
	if !exists || time.Since(entry.updatedAt) >= googleTypingMetaTTL {
		return false, nil, false
	}
	var cloned *gmproto.SIMPayload
	if entry.sim != nil {
		cloned = proto.Clone(entry.sim).(*gmproto.SIMPayload)
	}
	return entry.isRCS, cloned, true
}

// SendTypingPlatform transmits an outbound typing notification for an explicit
// platform and remote conversation ID.
func (a *App) SendTypingPlatform(ctx context.Context, platform, conversationID string, typing bool) error {
	if a == nil {
		return fmt.Errorf("app is nil")
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return fmt.Errorf("conversation_id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if strings.TrimSpace(platform) == "" {
		return fmt.Errorf("typing platform is required")
	}
	switch normalizeConversationPlatform(platform) {
	case "whatsapp":
		return sendWhatsAppTyping(ctx, a, id, typing)
	case "signal":
		return sendSignalTyping(ctx, a, id, typing)
	case "sms":
		if !typing {
			// Google Messages libgm only exposes typing=true notifications and
			// relies on server-side expiry or message delivery to clear state.
			return nil
		}
		isRCS, sim, ok := a.cachedGoogleTypingMeta(id)
		if !ok {
			gmConv, err := getGoogleConversationForTyping(ctx, a, id)
			if err != nil {
				return err
			}
			isRCS = client.IsRCSConversation(gmConv)
			_, sim = client.ExtractSIMAndParticipant(gmConv)
			a.SetGoogleConversationMeta(id, isRCS, sim)
		}
		if !isRCS {
			return nil
		}
		return sendGoogleTyping(ctx, a, id, sim)
	default:
		return fmt.Errorf("unsupported typing platform %q", platform)
	}
}
