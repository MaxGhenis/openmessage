package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"

	"github.com/maxghenis/openmessage/internal/bridge"
	"github.com/maxghenis/openmessage/internal/client"
	"github.com/maxghenis/openmessage/internal/ingest"
	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

const googleTypingMetaTTL = 30 * time.Second

// TypingSkipError reports that an outbound typing dispatch was intentionally
// skipped without hitting a transport error (e.g., unsupported, disabled,
// not_connected, or busy).
type TypingSkipError struct {
	Reason string
	Err    error
}

func (e *TypingSkipError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("typing skipped (%s): %v", e.Reason, e.Err)
	}
	return fmt.Sprintf("typing skipped (%s)", e.Reason)
}

func (e *TypingSkipError) Unwrap() error {
	return e.Err
}

// TypingSkipReason identifies why typing dispatch was skipped.
func (e *TypingSkipError) TypingSkipReason() string {
	return e.Reason
}

// TypingTargetRequest describes a target- and binding-aware outbound typing
// notification.
type TypingTargetRequest struct {
	AccountID           string
	ConversationID      string
	Platform            string
	RemoteID            string
	Conversation        bridge.ConversationRef
	Typing              bool
	HasMaxClearStartGen bool
	MaxClearStartGen    uint64
}

type googleTypingMeta struct {
	clientVersion  uint64
	isRCS          bool
	sim            *gmproto.SIMPayload
	rosterVerified bool
	updatedAt      time.Time
}

type googleTypingCache struct {
	mu      sync.RWMutex
	entries map[string]googleTypingMeta
}

var (
	getGoogleConversationForTyping = func(ctx context.Context, a *App, cli *client.Client, conversationID string) (*gmproto.Conversation, error) {
		if a == nil || !a.Connected.Load() || cli == nil || cli.GM == nil {
			return nil, &TypingSkipError{Reason: "not_connected"}
		}
		return cli.GM.GetConversation(ctx, conversationID)
	}

	sendGoogleTyping = func(ctx context.Context, a *App, cli *client.Client, conversationID string, sim *gmproto.SIMPayload) error {
		if a == nil || !a.Connected.Load() || cli == nil || cli.GM == nil {
			return &TypingSkipError{Reason: "not_connected"}
		}
		return cli.GM.SetTyping(ctx, conversationID, sim)
	}

	sendWhatsAppTyping = func(ctx context.Context, a *App, conversationID string, typing bool) error {
		if a == nil {
			return &TypingSkipError{Reason: "not_connected"}
		}
		waBridge := a.GetWhatsApp()
		if waBridge == nil {
			return &TypingSkipError{Reason: "not_connected"}
		}
		return waBridge.SendTyping(ctx, conversationID, typing)
	}

	sendSignalTyping = func(ctx context.Context, a *App, conversationID string, typing bool) error {
		if a == nil {
			return &TypingSkipError{Reason: "not_connected"}
		}
		sigBridge := a.GetSignal()
		if sigBridge == nil {
			return &TypingSkipError{Reason: "not_connected"}
		}
		return sigBridge.SendTyping(ctx, conversationID, typing)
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

func (a *App) bumpGoogleTypingGenerationLocked() uint64 {
	if a == nil {
		return 0
	}
	next := a.googleClientVersion.Add(1)
	a.invalidateGoogleTypingMeta()
	return next
}

func (a *App) googleTypingClientSnapshot() (*client.Client, uint64) {
	if a == nil {
		return nil, 0
	}
	a.clientMu.RLock()
	cli := a.Client
	ver := a.googleClientVersion.Load()
	a.clientMu.RUnlock()
	return cli, ver
}

func (a *App) invalidateGoogleTypingMeta() {
	if a == nil {
		return
	}
	a.googleTyping.mu.Lock()
	a.googleTyping.entries = nil
	a.googleTyping.mu.Unlock()
}

func googleTypingCacheKey(accountID, conversationID string) string {
	acct := strings.TrimSpace(accountID)
	conv := strings.TrimSpace(conversationID)
	if acct == "" {
		return conv
	}
	return acct + "\x00" + conv
}

// SetGoogleConversationMeta records whether a Google conversation uses RCS
// and caches its active outgoing SIM payload for outbound typing notifications.
func (a *App) SetGoogleConversationMeta(conversationID string, isRCS bool, sim *gmproto.SIMPayload) {
	if a == nil {
		return
	}
	_, clientVer := a.googleTypingClientSnapshot()
	a.setGoogleConversationMeta(conversationID, "", clientVer, isRCS, sim, false)
}

func (a *App) setGoogleConversationMeta(
	conversationID string,
	accountID string,
	clientVersion uint64,
	isRCS bool,
	sim *gmproto.SIMPayload,
	rosterVerified bool,
) {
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
	key := googleTypingCacheKey(accountID, id)
	a.googleTyping.mu.Lock()
	if a.googleClientVersion.Load() == clientVersion {
		if a.googleTyping.entries == nil {
			a.googleTyping.entries = make(map[string]googleTypingMeta)
		}
		a.googleTyping.entries[key] = googleTypingMeta{
			clientVersion:  clientVersion,
			isRCS:          isRCS,
			sim:            cloned,
			rosterVerified: rosterVerified,
			updatedAt:      time.Now(),
		}
	}
	a.googleTyping.mu.Unlock()
}

func (a *App) cachedGoogleTypingMeta(
	conversationID string,
	accountID string,
	clientVersion uint64,
	requireRosterVerified bool,
) (isRCS bool, sim *gmproto.SIMPayload, ok bool) {
	if a == nil {
		return false, nil, false
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return false, nil, false
	}
	keys := []string{googleTypingCacheKey(accountID, id)}
	if strings.TrimSpace(accountID) != "" && !requireRosterVerified {
		keys = append(keys, id)
	}
	a.googleTyping.mu.RLock()
	var entry googleTypingMeta
	var exists bool
	for _, key := range keys {
		if candidate, okLookup := a.googleTyping.entries[key]; okLookup {
			entry = candidate
			exists = true
			break
		}
	}
	a.googleTyping.mu.RUnlock()
	if !exists || entry.clientVersion != clientVersion || time.Since(entry.updatedAt) >= googleTypingMetaTTL {
		return false, nil, false
	}
	if requireRosterVerified && !entry.rosterVerified {
		return false, nil, false
	}
	var cloned *gmproto.SIMPayload
	if entry.sim != nil {
		cloned = proto.Clone(entry.sim).(*gmproto.SIMPayload)
	}
	return entry.isRCS, cloned, true
}

func (a *App) typingIndicatorsAllowed() bool {
	if a == nil || a.Store == nil {
		return true
	}
	enabled, err := a.Store.SendTypingIndicatorsEnabled()
	return err == nil && enabled
}

// SendTypingPlatform transmits an outbound typing notification for an explicit
// platform and remote conversation ID.
func (a *App) SendTypingPlatform(ctx context.Context, platform, conversationID string, typing bool) error {
	return a.SendTypingTarget(ctx, TypingTargetRequest{
		Platform: platform,
		RemoteID: conversationID,
		Typing:   typing,
	})
}

// SendTypingTarget transmits an outbound typing notification while verifying
// opt-out state, current Google client generation, and bound remote roster.
func (a *App) SendTypingTarget(ctx context.Context, req TypingTargetRequest) error {
	return a.sendTypingTarget(ctx, req, false)
}

// ClearTypingTarget transmits an explicit typing=false clearing stop even
// right after the opt-out setting has been disabled so in-progress indicators
// do not remain lit on peers.
func (a *App) ClearTypingTarget(ctx context.Context, req TypingTargetRequest) error {
	req.Typing = false
	return a.sendTypingTarget(ctx, req, true)
}

// PendingTypingTargets returns outbound typing targets that a bridge still has
// in flight or recently completed late without a stop, so opt-out clearing
// does not forget long-stalled starts after coordinator retention expires.
func (a *App) PendingTypingTargets() []TypingTargetRequest {
	if a == nil {
		return nil
	}
	sigBridge := a.GetSignal()
	if sigBridge == nil {
		return nil
	}
	ids := sigBridge.PendingTypingConversationIDs()
	if len(ids) == 0 {
		return nil
	}
	reqs := make([]TypingTargetRequest, 0, len(ids))
	for _, id := range ids {
		reqs = append(reqs, TypingTargetRequest{
			ConversationID: id,
			Platform:       "signal",
			RemoteID:       id,
			Typing:         false,
		})
	}
	return reqs
}

// DeferPendingTypingClears queues deferred clearing stops on any transport
// lanes whose typing starts are still awaiting replies when opt-out times out.
func (a *App) DeferPendingTypingClears() {
	if a == nil {
		return
	}
	if sigBridge := a.GetSignal(); sigBridge != nil {
		sigBridge.QueuePendingTypingClears()
	}
}

// SignalTypingStartGeneration returns the Signal bridge's current outbound
// typing start generation counter so opt-out clears cannot adopt starts
// initiated after re-enable.
func (a *App) SignalTypingStartGeneration() uint64 {
	if a == nil {
		return 0
	}
	sigBridge := a.GetSignal()
	if sigBridge == nil {
		return 0
	}
	return sigBridge.TypingStartGeneration()
}

func (a *App) sendTypingTarget(ctx context.Context, req TypingTargetRequest, allowStopWhenDisabled bool) error {
	if a == nil {
		return fmt.Errorf("app is nil")
	}
	id := strings.TrimSpace(req.RemoteID)
	if id == "" {
		return fmt.Errorf("conversation_id is required")
	}
	if strings.TrimSpace(req.Platform) == "" {
		return fmt.Errorf("typing platform is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if (!allowStopWhenDisabled || req.Typing) && !a.typingIndicatorsAllowed() {
		return &TypingSkipError{Reason: "disabled"}
	}

	switch normalizeConversationPlatform(req.Platform) {
	case "whatsapp":
		return sendWhatsAppTyping(ctx, a, id, req.Typing)
	case "signal":
		if !req.Typing && allowStopWhenDisabled {
			if sigBridge := a.GetSignal(); sigBridge != nil {
				if req.HasMaxClearStartGen {
					return sigBridge.ClearTypingBefore(ctx, id, req.MaxClearStartGen)
				}
				return sigBridge.ClearTyping(ctx, id)
			}
		}
		return sendSignalTyping(ctx, a, id, req.Typing)
	case "sms":
		if strings.HasPrefix(id, sqlite.DisplacedRemoteIDPrefix) {
			return &TypingSkipError{Reason: "displaced"}
		}
		if !req.Typing {
			// Google Messages libgm only exposes typing=true notifications and
			// relies on server-side expiry or message delivery to clear state.
			return &TypingSkipError{Reason: "unsupported"}
		}
		cli, clientVer := a.googleTypingClientSnapshot()
		requireRosterCheck := strings.TrimSpace(req.Conversation.Kind) != "" && len(req.Conversation.Peers) > 0
		var isRCS bool
		var sim *gmproto.SIMPayload
		var ok bool
		if !requireRosterCheck {
			isRCS, sim, ok = a.cachedGoogleTypingMeta(id, req.AccountID, clientVer, false)
		}
		if !ok {
			gmConv, err := getGoogleConversationForTyping(ctx, a, cli, id)
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !a.typingIndicatorsAllowed() {
				return &TypingSkipError{Reason: "disabled"}
			}
			latestCli, currentVer := a.googleTypingClientSnapshot()
			if currentVer != clientVer || latestCli != cli {
				return &TypingSkipError{Reason: "not_connected"}
			}
			if requireRosterCheck {
				check := ingest.CheckGoogleSendTarget(req.AccountID, req.Conversation, gmConv)
				if check.Contradicts {
					return fmt.Errorf(
						"refused Google typing: thread %q (%s) now names other people",
						id,
						check.RemoteKind,
					)
				}
			}
			isRCS = client.IsRCSConversation(gmConv)
			_, sim = client.ExtractSIMAndParticipant(gmConv)
			if !requireRosterCheck {
				a.setGoogleConversationMeta(id, req.AccountID, clientVer, isRCS, sim, false)
			}
		}
		if !isRCS {
			return &TypingSkipError{Reason: "unsupported"}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !a.typingIndicatorsAllowed() {
			return &TypingSkipError{Reason: "disabled"}
		}
		sendCli, currentVer := a.googleTypingClientSnapshot()
		if currentVer != clientVer || sendCli != cli {
			return &TypingSkipError{Reason: "not_connected"}
		}
		return sendGoogleTyping(ctx, a, sendCli, id, sim)
	default:
		return fmt.Errorf("unsupported typing platform %q", req.Platform)
	}
}
