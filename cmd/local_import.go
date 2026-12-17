package cmd

import (
	"runtime/debug"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/importer"
)

const iMessageFullRescanInterval = 30 * time.Minute

type imessageSyncScheduler struct {
	mu           sync.Mutex
	fullInterval time.Duration
	lastFullAt   time.Time
	now          func() time.Time
}

func (s *imessageSyncScheduler) shouldUseIncremental() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastFullAt.IsZero() {
		return false
	}
	interval := s.fullInterval
	if interval <= 0 {
		interval = iMessageFullRescanInterval
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	return nowFn().Sub(s.lastFullAt) < interval
}

func (s *imessageSyncScheduler) recordFullSync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	s.lastFullAt = nowFn()
}

type localImportRunner struct {
	policy                  app.LocalImportPolicy
	sandboxed               bool
	isDemo                  bool
	logger                  zerolog.Logger
	lastImportErr           map[string]string
	usesWhatsAppLive        func() bool
	signalAccount           func() (account string, paired bool)
	iMessageSupported       func() bool
	importWhatsApp          func() (*importer.ImportResult, error)
	importSignalIncremental func(account string) (*importer.ImportResult, error)
	importSignalFull        func(account string) (*importer.ImportResult, error)
	importIMessage          func() (*importer.ImportResult, error)
	publish                 func()
}

func (r *localImportRunner) shouldStartIncremental() bool {
	return !r.sandboxed && !r.isDemo && r.policy.AnyEnabled()
}

func (r *localImportRunner) shouldStartSignalFull() bool {
	return !r.isDemo && r.signalDesktopEnabled()
}

// signalDesktopEnabled reports whether serve reads Signal Desktop by itself.
// On Linux that could open a keyring dialog every 30 seconds, so there only
// "openmessage import signal" and import_messages do.
func (r *localImportRunner) signalDesktopEnabled() bool {
	return runtimeGOOS() != "linux" && r.policy.Enabled("signal")
}

func (r *localImportRunner) syncIncremental() {
	if r.sandboxed || r.isDemo {
		return
	}
	if r.lastImportErr == nil {
		r.lastImportErr = map[string]string{}
	}
	changed := false
	syncPlatform := func(platform, successMsg string, run func() (*importer.ImportResult, error)) {
		if !r.policy.Enabled(platform) || run == nil {
			return
		}
		result, err := run()
		if err != nil {
			logSyncError(r.logger, r.lastImportErr, platform, err)
			return
		}
		if result == nil || (result.MessagesImported == 0 && result.MessagesUpdated == 0 && result.ConversationsCreated == 0 && result.ConversationsUpdated == 0) {
			return
		}

		r.lastImportErr[platform] = ""
		changed = true
		r.logger.Info().
			Int("messages", result.MessagesImported).
			Int("messages_updated", result.MessagesUpdated).
			Int("conversations", result.ConversationsCreated).
			Int("conversations_updated", result.ConversationsUpdated).
			Msg(successMsg)
	}

	if r.usesWhatsAppLive == nil || !r.usesWhatsAppLive() {
		syncPlatform("whatsapp", "WhatsApp sync complete", r.importWhatsApp)
	}
	if r.signalAccount != nil && r.signalDesktopEnabled() {
		if account, paired := r.signalAccount(); paired {
			syncPlatform("signal", "Signal desktop sync complete", func() (*importer.ImportResult, error) {
				if r.importSignalIncremental == nil {
					return nil, nil
				}
				return r.importSignalIncremental(account)
			})
		}
	}
	if r.iMessageSupported != nil && r.iMessageSupported() {
		syncPlatform("imessage", "iMessage sync complete", r.importIMessage)
	}
	if changed && r.publish != nil {
		r.publish()
	}
}

func (r *localImportRunner) safeSyncIncremental() {
	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error().
				Interface("panic", rec).
				Bytes("stack", debug.Stack()).
				Msg("local platform sync panicked; skipping this tick")
		}
	}()
	r.syncIncremental()
}

func (r *localImportRunner) syncSignalFull() {
	if r.isDemo || !r.signalDesktopEnabled() {
		return
	}
	if r.signalAccount == nil || r.importSignalFull == nil {
		return
	}
	account, paired := r.signalAccount()
	if !paired {
		return
	}
	result, err := r.importSignalFull(account)
	if err != nil {
		r.logger.Debug().Err(err).Msg("Periodic Signal full rescan failed")
		return
	}
	if result != nil && (result.MessagesImported > 0 || result.MessagesUpdated > 0) {
		r.logger.Info().
			Int("recovered", result.MessagesImported).
			Int("updated", result.MessagesUpdated).
			Msg("Periodic Signal full rescan recovered drifted messages")
		if r.publish != nil {
			r.publish()
		}
	}
}

func (r *localImportRunner) safeSyncSignalFull() {
	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error().
				Interface("panic", rec).
				Bytes("stack", debug.Stack()).
				Msg("periodic Signal full rescan panicked; will retry next interval")
		}
	}()
	r.syncSignalFull()
}
