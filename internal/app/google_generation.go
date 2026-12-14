package app

import (
	"os"
	"sync"

	"github.com/maxghenis/openmessage/internal/client"
)

// GoogleGeneration binds the legacy App callbacks and client pointer to one
// supervisor-owned Google connection generation. Every mutating method first
// verifies that the generation is still current.
type GoogleGeneration struct {
	app     *App
	Client  *client.Client
	Handler *client.EventHandler
	// history is fixed at birth (BeginGoogleGenerationWithHistory).
	history GoogleHistoryIngress

	mu          sync.Mutex
	invalidated bool

	// Test seams for deterministic generation-status concurrency tests.
	onMuWait                    func()
	afterAuthExpiredActiveCheck func()
}

// BeginGoogleGeneration installs a fresh legacy client for the unchanged
// send/read/media paths and builds a generation-local event handler. Callers
// must capture Handler directly; a libgm callback must never look up
// App.EventHandler after it has been installed.
func (a *App) BeginGoogleGeneration(cli *client.Client) *GoogleGeneration {
	return a.BeginGoogleGenerationWithHistory(cli, nil)
}

// BeginGoogleGenerationWithHistory is BeginGoogleGeneration that also installs
// the generation's history ingress in the same critical section as the client,
// so no catch-up can capture the new client without it. Catch-ups that fetch
// with this client hand what they fetch to history.
func (a *App) BeginGoogleGenerationWithHistory(cli *client.Client, history GoogleHistoryIngress) *GoogleGeneration {
	generation := &GoogleGeneration{app: a, Client: cli, history: history}
	generation.Handler = &client.EventHandler{
		Store:       a.Store,
		Logger:      a.Logger,
		SessionPath: a.SessionPath,
		Client:      cli,
		OnConversationsChange: func() {
			a.emitConversationsChange()
		},
		OnIncomingMessage: a.OnIncomingMessage,
		OnPendingMedia: func(conversationID, messageID string) {
			a.StartPendingMediaRefresh(conversationID, messageID)
		},
		OnMessagesChange: func(conversationID string) {
			a.emitMessagesChange(conversationID)
		},
		OnTypingChange:           a.OnTypingChange,
		OnGoogleAvatarCandidates: a.QueueGoogleAvatarCandidates,
		OnRealtimeGapRecovered: func(reason string) {
			a.StartRecentReconcile(reason)
		},
		OnPhoneRespondingChange: generation.PhoneResponding,
		OnConnectionLost:        generation.ConnectionLost,
		OnSessionInvalid:        generation.SessionInvalid,
	}

	a.clientMu.Lock()
	a.Client = cli
	a.EventHandler = generation.Handler
	a.googleGeneration = generation
	a.Connected.Store(false)
	a.clientMu.Unlock()
	return generation
}

func (g *GoogleGeneration) current() bool {
	if g == nil || g.app == nil {
		return false
	}
	g.app.clientMu.RLock()
	current := g.Client != nil && g.app.googleGeneration == g && g.app.Client == g.Client
	g.app.clientMu.RUnlock()
	return current
}

func (g *GoogleGeneration) lockMu() {
	if g.onMuWait == nil {
		g.mu.Lock()
		return
	}
	if g.mu.TryLock() {
		return
	}
	g.onMuWait()
	g.mu.Lock()
}

func (g *GoogleGeneration) lockIfActive() (*App, bool) {
	if g == nil || g.app == nil {
		return nil, false
	}
	g.lockMu()
	if g.invalidated || !g.current() {
		g.mu.Unlock()
		return nil, false
	}
	return g.app, true
}

// Ready publishes compatibility status only after the adapter has observed a
// real long-poll event. The Connected bit remains a UI/send-path projection;
// it is never used by the supervisor as liveness evidence.
func (g *GoogleGeneration) Ready() bool {
	a, ok := g.lockIfActive()
	if !ok {
		return false
	}
	a.ClearGoogleRepairFlag()
	a.googleAuthExpired.Store(false)
	a.RecordGooglePhoneResponding(true)
	a.Connected.Store(true)
	a.setGoogleLastError("")
	g.mu.Unlock()
	a.emitStatusChange(true)
	a.Logger.Info().Msg("Connected to Google Messages")
	a.StartGoogleContactSync()
	return true
}

func (g *GoogleGeneration) PhoneResponding(responding bool) {
	a, ok := g.lockIfActive()
	if !ok {
		return
	}
	a.RecordGooglePhoneResponding(responding)
	if !responding {
		a.setGoogleLastError("Your phone isn't responding to OpenMessage right now; make sure it's on and online.")
	} else {
		a.clearGoogleLastErrorIf("Your phone isn't responding to OpenMessage right now; make sure it's on and online.")
	}
	connected := a.Connected.Load()
	g.mu.Unlock()
	a.emitStatusChange(connected)
}

func (g *GoogleGeneration) ConnectionLost() {
	a, ok := g.lockIfActive()
	if !ok {
		return
	}
	a.Connected.Store(false)
	a.setGoogleLastError("Google Messages connection lost; reconnecting…")
	g.mu.Unlock()
	a.emitStatusChange(false)
	a.Logger.Warn().Msg("Google Messages connection lost; will attempt to reconnect")
}

func (g *GoogleGeneration) AuthExpired(err error) {
	if !IsGoogleAuthExpiredError(err) {
		return
	}
	a, ok := g.lockIfActive()
	if !ok {
		return
	}
	if g.afterAuthExpiredActiveCheck != nil {
		g.afterAuthExpiredActiveCheck()
	}
	a.Connected.Store(false)
	a.googleAuthExpired.Store(true)
	a.setGoogleLastError(googleAuthExpiredStatusMessage)
	g.mu.Unlock()
	a.emitStatusChange(false)
	a.Logger.Warn().Err(err).Msg("Google auth expired; marking disconnected")
}

func (g *GoogleGeneration) SessionInvalid() {
	g.invalidateSession(false)
}

// InvalidateSessionAfterTeardown deletes the retired generation's session
// when a late GaiaLoggedOut arrives after normal run teardown released App's
// client pointer, provided no successor generation has been installed.
func (g *GoogleGeneration) InvalidateSessionAfterTeardown() {
	g.invalidateSession(true)
}

func (g *GoogleGeneration) invalidateSession(allowReleased bool) {
	if g == nil || g.app == nil {
		return
	}
	g.lockMu()
	if g.invalidated {
		g.mu.Unlock()
		return
	}
	a := g.app
	a.clientMu.Lock()
	sameGen := g.Client != nil && a.googleGeneration == g && a.Client == g.Client
	releasedAndUnreplaced := allowReleased && g.Client != nil && a.googleGeneration == nil && a.Client == nil
	if !sameGen && !releasedAndUnreplaced {
		a.clientMu.Unlock()
		g.mu.Unlock()
		return
	}
	g.invalidated = true
	if sameGen {
		a.Client = nil
		a.EventHandler = nil
	}
	a.Connected.Store(false)
	a.googleAuthExpired.Store(false)
	a.setGoogleLastError("Google Messages session invalidated; pair again")
	a.clientMu.Unlock()
	if err := os.Remove(a.SessionPath); err != nil && !os.IsNotExist(err) {
		a.Logger.Warn().Err(err).Msg("Failed to remove invalidated Google Messages session")
	}
	g.mu.Unlock()
	a.emitStatusChange(false)
	a.Logger.Warn().Msg("Disconnected from Google Messages")
}

func (g *GoogleGeneration) SyncInterrupted() {
	a, ok := g.lockIfActive()
	if !ok {
		return
	}
	a.Connected.Store(false)
	a.setGoogleLastError("Google Messages sync interrupted; reconnecting…")
	g.mu.Unlock()
	a.emitStatusChange(false)
}

// Release clears the legacy client only if this is still the installed
// generation, so a delayed Stop from generation N cannot clear generation N+1.
func (g *GoogleGeneration) Release() {
	if g == nil || g.app == nil {
		return
	}
	a := g.app
	released := false
	a.clientMu.Lock()
	if a.googleGeneration == g {
		if a.Client == g.Client {
			a.Client = nil
		}
		if a.EventHandler == g.Handler {
			a.EventHandler = nil
		}
		a.googleGeneration = nil
		released = true
	}
	a.clientMu.Unlock()
	if released && a.Connected.Swap(false) {
		a.emitStatusChange(false)
	}
}
