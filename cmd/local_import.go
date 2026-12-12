package cmd

import (
	"context"
	"errors"
	"runtime/debug"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/app"
	"github.com/maxghenis/openmessage/internal/importer"
)

const (
	iMessageFullRescanInterval   = 30 * time.Minute
	signalFullInitialDelay       = 2 * time.Minute
	signalFullRescanInterval     = 30 * time.Minute
	signalFullLockedRetryDelay   = 2 * time.Minute
)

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
	ctx                     context.Context
	policy                  app.LocalImportPolicy
	sandboxed               bool
	isDemo                  bool
	logger                  zerolog.Logger
	lastImportErr           map[string]string
	usesWhatsAppLive        func() bool
	signalAccount           func() (account string, paired bool)
	iMessageSupported       func() bool
	importWhatsApp          func() (*importer.ImportResult, error)
	importSignalIncremental func(ctx context.Context, account string) (*importer.ImportResult, error)
	importSignalFull        func(ctx context.Context, account string) (*importer.ImportResult, error)
	importIMessage          func() (*importer.ImportResult, error)
	publish                 func()
}

func (r *localImportRunner) runContext() context.Context {
	if r.ctx != nil {
		return r.ctx
	}
	return context.Background()
}

func (r *localImportRunner) shouldStartIncremental() bool {
	return !r.sandboxed && !r.isDemo && r.policy.AnyEnabled()
}

func (r *localImportRunner) shouldStartSignalFull() bool {
	return !r.isDemo && r.policy.Enabled("signal")
}

func (r *localImportRunner) syncIncremental() {
	if r.sandboxed || r.isDemo {
		return
	}
	ctx := r.runContext()
	if ctx.Err() != nil {
		return
	}
	if r.lastImportErr == nil {
		r.lastImportErr = map[string]string{}
	}
	changed := false
	syncPlatform := func(platform, successMsg string, run func() (*importer.ImportResult, error)) {
		if ctx.Err() != nil || !r.policy.Enabled(platform) || run == nil {
			return
		}
		result, err := run()
		if err != nil {
			if ctx.Err() != nil && errors.Is(err, context.Canceled) {
				return
			}
			if errors.Is(err, importer.ErrSignalImportLocked) {
				r.logger.Debug().Str("platform", platform).Msg("Local platform sync skipped while import lock is held")
				return
			}
			logSyncError(r.logger, r.lastImportErr, platform, err)
			return
		}
		if result == nil || (result.MessagesImported == 0 && result.ConversationsCreated == 0 && result.ConversationsUpdated == 0) {
			return
		}

		r.lastImportErr[platform] = ""
		changed = true
		r.logger.Info().
			Int("messages", result.MessagesImported).
			Int("conversations", result.ConversationsCreated).
			Int("conversations_updated", result.ConversationsUpdated).
			Msg(successMsg)
	}

	if r.usesWhatsAppLive == nil || !r.usesWhatsAppLive() {
		syncPlatform("whatsapp", "WhatsApp sync complete", r.importWhatsApp)
	}
	if r.signalAccount != nil {
		if account, paired := r.signalAccount(); paired {
			syncPlatform("signal", "Signal desktop sync complete", func() (*importer.ImportResult, error) {
				if r.importSignalIncremental == nil {
					return nil, nil
				}
				return r.importSignalIncremental(ctx, account)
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

func (r *localImportRunner) syncSignalFull() bool {
	ctx := r.runContext()
	if r.isDemo || !r.policy.Enabled("signal") || ctx.Err() != nil {
		return false
	}
	if r.signalAccount == nil || r.importSignalFull == nil {
		return false
	}
	account, paired := r.signalAccount()
	if !paired {
		return false
	}
	result, err := r.importSignalFull(ctx, account)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return false
		}
		if errors.Is(err, importer.ErrSignalImportLocked) {
			r.logger.Debug().Msg("Periodic Signal full rescan skipped while import lock is held")
			return true
		}
		r.logger.Debug().Err(err).Msg("Periodic Signal full rescan failed")
		return false
	}
	if result != nil && result.MessagesImported > 0 {
		r.logger.Info().
			Int("recovered", result.MessagesImported).
			Msg("Periodic Signal full rescan recovered drifted messages")
		if r.publish != nil {
			r.publish()
		}
	}
	return false
}

func (r *localImportRunner) safeSyncSignalFull() bool {
	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error().
				Interface("panic", rec).
				Bytes("stack", debug.Stack()).
				Msg("periodic Signal full rescan panicked; will retry next interval")
		}
	}()
	return r.syncSignalFull()
}

func (r *localImportRunner) runSignalFullLoop(initialDelay, interval, lockedRetryDelay time.Duration) {
	ctx := r.runContext()
	if initialDelay > 0 {
		timer := time.NewTimer(initialDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	for {
		if ctx.Err() != nil {
			return
		}
		delay := interval
		if r.safeSyncSignalFull() {
			delay = lockedRetryDelay
		}
		if delay <= 0 {
			delay = interval
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
