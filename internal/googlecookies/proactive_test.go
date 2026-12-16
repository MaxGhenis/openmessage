package googlecookies

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestProfileCookieWatcherAppliesOnlyBrowserChanges(t *testing.T) {
	var watcher profileCookieWatcher
	ctx := context.Background()
	now := time.Now()
	stamp := cookieDBStamp{db: fileStamp{exists: true, size: 1}}
	current := map[string]string{"SID": "browser-1", "SAPISID": "unchanged"}
	var previous, applied map[string]string
	loads, calls := 0, 0
	load := func(context.Context) (map[string]string, error) {
		loads++
		return maps.Clone(current), nil
	}
	apply := func(before, changed map[string]string) {
		previous, applied = before, changed
		calls++
	}
	check := func(at time.Time, stamp cookieDBStamp) {
		t.Helper()
		if err := watcher.check(ctx, at, stamp, load, apply); err != nil {
			t.Fatal(err)
		}
	}
	check(now, stamp)
	check(now, stamp)
	if loads != 1 || len(applied) != 0 {
		t.Fatal("initial or unchanged profile rewrote the live cookie jar")
	}

	stamp.db.modTime++
	check(now, stamp)
	if len(applied) != 0 {
		t.Fatal("unrelated database write rewrote the live cookie jar")
	}
	current["SID"] = "browser-2"
	stamp.wal = fileStamp{exists: true, modTime: 1}
	check(now, stamp)
	if !maps.Equal(applied, map[string]string{"SID": "browser-2"}) {
		t.Fatal("only the changed browser cookie should be applied")
	}
	if !maps.Equal(previous, map[string]string{"SID": "browser-1"}) {
		t.Fatalf("previous values = %v, want the last browser value for SID", previous)
	}
	stamp.db.modTime++
	check(now, stamp)
	if calls != 1 {
		t.Fatalf("applied %d times, want one application for one rotation", calls)
	}
}

func TestProfileCookieWatcherRetainsCookiesAcrossPartialLoads(t *testing.T) {
	var watcher profileCookieWatcher
	ctx := context.Background()
	now := time.Now()
	stamp := cookieDBStamp{db: fileStamp{exists: true, size: 1}}
	complete := map[string]string{"SID": "browser-sid", "SAPISID": "browser-sapisid"}
	partial := map[string]string{"SID": "browser-sid"}

	for _, cookies := range []map[string]string{complete, partial, complete} {
		stamp.db.modTime++
		load := func(context.Context) (map[string]string, error) { return cookies, nil }
		apply := func(_, changed map[string]string) {
			t.Errorf("unchanged browser cookies were applied after a partial load: %v", changed)
		}
		if err := watcher.check(ctx, now, stamp, load, apply); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProfileCookieWatcherRetriesUnreadableUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	stamp := cookieDBStamp{db: fileStamp{exists: true, size: 1}}
	watcher := profileCookieWatcher{previous: map[string]string{"SID": "old"}}
	loadErr := errors.New("profile temporarily unreadable")
	loads := 0
	load := func(context.Context) (map[string]string, error) {
		loads++
		if loads == 1 {
			return nil, loadErr
		}
		return map[string]string{"SID": "new"}, nil
	}
	applied := 0
	apply := func(map[string]string, map[string]string) { applied++ }
	if err := watcher.check(ctx, now, stamp, load, apply); !errors.Is(err, loadErr) {
		t.Fatalf("check error = %v, want read failure", err)
	}
	if err := watcher.check(ctx, now.Add(time.Second), stamp, load, apply); err != nil {
		t.Fatal(err)
	}
	if loads != 1 || applied != 0 {
		t.Fatal("read failure should back off and leave live cookies unchanged")
	}
	if err := watcher.check(ctx, now.Add(profileCookieRetryDelay), stamp, load, apply); err != nil {
		t.Fatal(err)
	}
	if loads != 2 || applied != 1 {
		t.Fatal("the same browser update should be retried after backoff")
	}
}

func TestProfileCookieStampFollowsWriteSidecars(t *testing.T) {
	profile := t.TempDir()
	db := filepath.Join(profile, "Cookies")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		before := profileCookieStamp(profile)
		if err := os.WriteFile(db+suffix, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		if after := profileCookieStamp(profile); after == before || !after.db.exists {
			t.Fatalf("cookie stamp did not detect creation of %s", db+suffix)
		}
	}
}

func TestProfileCookieWatcherCanceledLoadDoesNotApply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watcher := profileCookieWatcher{previous: map[string]string{"SID": "old"}}
	stamp := cookieDBStamp{db: fileStamp{exists: true, size: 1}}
	err := watcher.check(ctx, time.Now(), stamp, func(context.Context) (map[string]string, error) {
		cancel()
		return map[string]string{"SID": "new"}, nil
	}, func(map[string]string, map[string]string) {
		t.Error("canceled generation applied browser cookies")
	})
	if !errors.Is(err, context.Canceled) || watcher.previous["SID"] != "old" {
		t.Fatalf("canceled load changed watcher state: err=%v", err)
	}
}

func TestWatchProfileChangesStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	profile := t.TempDir()
	go func() {
		defer close(done)
		WatchProfileChanges(ctx, profile, zerolog.Nop(), func(map[string]string, map[string]string) {
			t.Error("empty profile applied cookies")
		})
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watcher did not stop when its connection context was canceled")
	}
}

func TestProfileCookieWatcherReportsMissingBaselineValue(t *testing.T) {
	var watcher profileCookieWatcher
	ctx := context.Background()
	now := time.Now()
	stamp := cookieDBStamp{db: fileStamp{exists: true, size: 1}}
	cookies := map[string]string{"SID": "unchanged"}
	load := func(context.Context) (map[string]string, error) { return cookies, nil }
	calls := 0
	apply := func(previous, changed map[string]string) {
		calls++
		if !maps.Equal(previous, map[string]string{"OSID": ""}) || !maps.Equal(changed, map[string]string{"OSID": "browser"}) {
			t.Errorf("changes from a partial baseline = %v -> %v", previous, changed)
		}
	}
	if err := watcher.check(ctx, now, stamp, load, apply); err != nil {
		t.Fatal(err)
	}
	cookies["OSID"] = "browser"
	stamp.db.modTime++
	if err := watcher.check(ctx, now, stamp, load, apply); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("applied %d times, want once when the cookie first appears", calls)
	}
}
