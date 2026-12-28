package cmd

import (
	"context"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/rs/zerolog"

	"github.com/maxghenis/openmessage/internal/db"
)

const (
	// The first pass waits out startup's own writes; later passes run often
	// enough that a burst of deletes is back on disk within the quarter hour.
	legacyReclaimFirstDelay = 3 * time.Minute
	legacyReclaimInterval   = 15 * time.Minute
)

// legacyFreePageReclaimer returns the legacy store's free pages to the
// filesystem once a store is in incremental auto-vacuum mode, which new
// stores are and openmessage compact makes old ones. Deletes leave pages on
// SQLite's freelist; later writes reuse them, but the file never shrinks on
// its own, so one burst of deletes or a rebuilt search index used to leave
// the file at its largest size.
//
// A pass starts once the freelist holds minFree bytes and returns them in
// steps of step bytes, pausing between steps: each step is one write
// transaction, so the daemon's own writers and other processes wait at most
// one step for the lock.
type legacyFreePageReclaimer struct {
	store   *db.Store
	logger  zerolog.Logger
	minFree int64
	step    int64
	pause   time.Duration
	// warnFree is how much a store without auto-vacuum must hold before the
	// reclaimer says, once, to run openmessage compact.
	warnFree int64
	warned   bool
	// checkpointPending records that a previous pass freed pages whose
	// truncation frames have not yet been copied into the main database file
	// by a complete passive checkpoint (for example because an active reader
	// held an older snapshot). Later passes retry the passive checkpoint even
	// when the freelist is empty.
	checkpointPending bool
}

func newLegacyFreePageReclaimer(store *db.Store, logger zerolog.Logger) *legacyFreePageReclaimer {
	return &legacyFreePageReclaimer{
		store:    store,
		logger:   logger,
		minFree:  16 << 20,
		step:     4 << 20,
		pause:    200 * time.Millisecond,
		warnFree: 64 << 20,
	}
}

// run makes a pass after firstDelay and then every interval until ctx ends.
func (r *legacyFreePageReclaimer) run(ctx context.Context, firstDelay, interval time.Duration) {
	timer := time.NewTimer(firstDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		r.safePass(ctx)
		timer.Reset(interval)
	}
}

func (r *legacyFreePageReclaimer) safePass(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			r.logger.Error().
				Interface("panic", p).
				Bytes("stack", debug.Stack()).
				Msg("legacy store free-page reclaim panicked; will retry next interval")
		}
	}()
	if _, err := r.pass(ctx); err != nil && ctx.Err() == nil {
		r.logger.Warn().Err(err).Msg("legacy store free-page reclaim failed; will retry next interval")
	}
}

// pass returns the free pages and reports how many bytes left the freelist.
func (r *legacyFreePageReclaimer) pass(ctx context.Context) (int64, error) {
	stats, err := r.store.StorageStats(ctx)
	if err != nil {
		return 0, err
	}
	if stats.AutoVacuum != db.AutoVacuumIncremental {
		if !r.warned && stats.FreeBytes() >= r.warnFree {
			r.warned = true
			message := "the legacy store holds free pages that only a rewrite can return"
			if runtime.GOOS != "windows" {
				message += "; quit the app and run `openmessage compact --apply`"
			}
			r.logger.Warn().
				Int64("free_bytes", stats.FreeBytes()).
				Str("auto_vacuum", stats.AutoVacuum.String()).
				Msg(message)
		}
		return 0, nil
	}
	if stats.PageSize <= 0 || stats.FreeBytes() < r.minFree {
		needsShrink, _ := r.physicalExceedsLogical(stats)
		if r.checkpointPending || needsShrink {
			if completed, cpErr := r.tryPassiveCheckpoint(ctx); cpErr != nil {
				return 0, cpErr
			} else if completed {
				r.logger.Info().Msg("completed deferred passive checkpoint for reclaimed legacy store pages")
			}
		}
		return 0, nil
	}
	stepPages := max(r.step/stats.PageSize, 1)
	var freedPages int64
	for {
		freed, err := r.store.ReclaimFreePages(ctx, stepPages)
		freedPages += freed
		if err != nil {
			if freedPages > 0 {
				r.checkpointPending = true
			}
			return freedPages * stats.PageSize, err
		}
		// A short step emptied the freelist.
		if freed < stepPages {
			break
		}
		select {
		case <-ctx.Done():
			if freedPages > 0 {
				r.checkpointPending = true
			}
			return freedPages * stats.PageSize, ctx.Err()
		case <-time.After(r.pause):
		}
	}
	if freedPages > 0 {
		// Tail-only reclaims can empty the freelist in far fewer than the
		// 1,000 WAL frames that trigger SQLite's automatic checkpoint, so run
		// a non-blocking PASSIVE checkpoint now to shrink the main file on
		// disk without stalling live readers or writers.
		completed, cpErr := r.tryPassiveCheckpoint(ctx)
		if cpErr != nil {
			r.logger.Warn().
				Err(cpErr).
				Int64("freed_bytes", freedPages*stats.PageSize).
				Msg("reclaimed legacy store free pages; passive checkpoint failed and will retry next interval")
		} else if !completed {
			r.logger.Info().
				Int64("freed_bytes", freedPages*stats.PageSize).
				Msg("reclaimed legacy store free pages; passive checkpoint deferred and will retry next interval")
		} else {
			r.logger.Info().
				Int64("freed_bytes", freedPages*stats.PageSize).
				Msg("returned the legacy store's free pages to the filesystem")
		}
	}
	return freedPages * stats.PageSize, nil
}

func (r *legacyFreePageReclaimer) physicalExceedsLogical(stats db.StorageStats) (bool, error) {
	path := r.store.FilePath()
	if path == "" || stats.PageSize <= 0 {
		return false, nil
	}
	physSize, err := fileSizeOrZero(path)
	if err != nil {
		return false, err
	}
	return physSize > stats.FileBytes(), nil
}

func (r *legacyFreePageReclaimer) tryPassiveCheckpoint(ctx context.Context) (bool, error) {
	cp, err := r.store.CheckpointPassive(ctx)
	if err != nil {
		r.checkpointPending = true
		return false, err
	}
	completed := !cp.Busy && cp.Checkpointed == cp.LogFrames
	if completed {
		// A concurrent commit can advance the WAL during PASSIVE checkpoint so
		// SQLite reports equal frame counts for its earlier snapshot without
		// truncating the main file. Check physical file size vs logical page
		// count to be sure the file actually shrank on disk.
		afterStats, statsErr := r.store.StorageStats(ctx)
		if statsErr != nil {
			r.checkpointPending = true
			return false, statsErr
		}
		exceeds, sizeErr := r.physicalExceedsLogical(afterStats)
		if sizeErr != nil {
			r.checkpointPending = true
			return false, sizeErr
		}
		if exceeds {
			completed = false
		}
	}
	r.checkpointPending = !completed
	return completed, nil
}
