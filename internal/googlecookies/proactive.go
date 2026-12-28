package googlecookies

import (
	"context"
	"maps"
	"os"
	"time"

	"github.com/rs/zerolog"
)

const (
	profileCookiePollInterval = 3 * time.Second
	profileCookieLoadTimeout  = 8 * time.Second
	profileCookieRetryDelay   = 15 * time.Second
)

type cookieDBStamp struct {
	path             string
	db, wal, journal fileStamp
}

func profileCookieStamp(profile string) cookieDBStamp {
	root, err := os.OpenRoot(profile)
	if err != nil {
		return cookieDBStamp{}
	}
	defer root.Close()

	rel := cookieDBRelPathInRoot(root)
	if rel == "" {
		return cookieDBStamp{}
	}
	return stampCookieDB(root, rel)
}

func stampCookieDB(root *os.Root, rel string) cookieDBStamp {
	return cookieDBStamp{
		path:    rel,
		db:      rootFileFingerprint(root, rel),
		wal:     rootFileFingerprint(root, rel+"-wal"),
		journal: rootFileFingerprint(root, rel+"-journal"),
	}
}

type profileCookieWatcher struct {
	previous map[string]string
	stamp    cookieDBStamp
	retryAt  time.Time
}

// check uses the first successful load as a baseline. For subsequent changes
// it passes the preceding browser value along with the new value.
func (w *profileCookieWatcher) check(ctx context.Context, now time.Time, stamp cookieDBStamp, load func(context.Context) (map[string]string, error), apply func(previous, changed map[string]string)) error {
	if !stamp.db.exists || stamp == w.stamp || now.Before(w.retryAt) {
		return nil
	}
	cookies, err := load(ctx)
	if err != nil {
		w.retryAt = now.Add(profileCookieRetryDelay)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.previous == nil {
		w.previous = make(map[string]string, len(cookies))
	} else {
		previousValues := make(map[string]string)
		changed := make(map[string]string)
		for name, value := range cookies {
			if previous, ok := w.previous[name]; !ok || value != previous {
				previousValues[name] = previous
				changed[name] = value
			}
		}
		if len(changed) > 0 {
			apply(previousValues, changed)
		}
	}
	// A successful load can omit cookies that could not be decrypted. Keep
	// their last values so the next complete load does not apply them again.
	maps.Copy(w.previous, cookies)
	w.stamp = stamp
	w.retryAt = time.Time{}
	return nil
}

// WatchProfileChanges observes a local profile until ctx is canceled. It reads
// cookie values only when the database or a write sidecar has changed and
// delivers only browser changes since its initial successful read, together
// with the preceding values for those cookies. An empty preceding value means
// the cookie was empty or absent.
func WatchProfileChanges(ctx context.Context, profile string, logger zerolog.Logger, apply func(previous, changed map[string]string)) {
	var watcher profileCookieWatcher
	load := func(ctx context.Context) (map[string]string, error) {
		ctx, cancel := context.WithTimeout(ctx, profileCookieLoadTimeout)
		defer cancel()
		return Load(ctx, profile)
	}
	ticker := time.NewTicker(profileCookiePollInterval)
	defer ticker.Stop()

	for ctx.Err() == nil {
		if err := watcher.check(ctx, time.Now(), profileCookieStamp(profile), load, apply); err != nil && ctx.Err() == nil {
			logger.Debug().Err(err).Msg("Could not check Chromium for renewed Google session cookies")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
