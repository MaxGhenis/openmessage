package web

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	videoCompatCacheTTL        = 5 * time.Minute
	videoCompatCacheHeader     = "private, max-age=300"
	videoCompatCacheMaxEntries = 8
	videoCompatCacheMaxBytes   = int64(512 << 20)
)

var (
	videoCacheNow = time.Now
	videoCache    = newVideoCompatCache()
)

// CleanupVideoCompatCache removes all cached transcoded video files and waits
// for any open cache readers to finish.
func CleanupVideoCompatCache() {
	videoCache.cleanup()
}

type videoCacheEntry struct {
	key       string
	path      string
	size      int64
	expiresAt time.Time
	readers   int
	retired   bool
}

type videoCompatCache struct {
	mu         sync.Mutex
	wg         sync.WaitGroup
	dir        string
	entries    map[string]*videoCacheEntry
	order      []string
	totalBytes int64
}

func newVideoCompatCache() *videoCompatCache {
	return &videoCompatCache{
		entries: make(map[string]*videoCacheEntry),
	}
}

type cachedVideoFile struct {
	file  *os.File
	cache *videoCompatCache
	entry *videoCacheEntry
	once  sync.Once
	err   error
}

func (f *cachedVideoFile) Read(p []byte) (int, error) {
	return f.file.Read(p)
}

func (f *cachedVideoFile) Seek(offset int64, whence int) (int64, error) {
	return f.file.Seek(offset, whence)
}

func (f *cachedVideoFile) Close() error {
	f.once.Do(func() {
		f.err = f.file.Close()
		f.cache.releaseReader(f.entry)
		f.cache.wg.Done()
	})
	return f.err
}

func (c *videoCompatCache) releaseReader(entry *videoCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.readers > 0 {
		entry.readers--
	}
	if entry.retired && entry.readers == 0 {
		_ = os.Remove(entry.path)
	}
}

func (c *videoCompatCache) retireLocked(key string) {
	entry, ok := c.entries[key]
	if !ok {
		return
	}
	delete(c.entries, key)
	c.totalBytes -= entry.size
	c.order = slices.DeleteFunc(c.order, func(k string) bool { return k == key })
	entry.retired = true
	if entry.readers == 0 {
		_ = os.Remove(entry.path)
	}
}

func (c *videoCompatCache) pruneExpiredLocked(now time.Time) {
	for _, key := range slices.Clone(c.order) {
		entry := c.entries[key]
		if entry == nil || !now.Before(entry.expiresAt) {
			c.retireLocked(key)
		}
	}
}

func (c *videoCompatCache) touchLocked(key string) {
	c.order = slices.DeleteFunc(c.order, func(k string) bool { return k == key })
	c.order = append(c.order, key)
}

func (c *videoCompatCache) get(key string) (*cachedVideoFile, int64, bool) {
	now := videoCacheNow()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredLocked(now)
	entry, ok := c.entries[key]
	if !ok || entry.retired {
		return nil, 0, false
	}
	f, err := os.Open(entry.path)
	if err != nil {
		c.retireLocked(key)
		return nil, 0, false
	}
	c.touchLocked(key)
	entry.readers++
	c.wg.Add(1)
	return &cachedVideoFile{file: f, cache: c, entry: entry}, entry.size, true
}

func (c *videoCompatCache) put(key, srcPath string, size int64) (*cachedVideoFile, bool) {
	if size <= 0 || size > videoCompatCacheMaxBytes {
		return nil, false
	}
	now := videoCacheNow()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneExpiredLocked(now)
	if existing, ok := c.entries[key]; ok && !existing.retired {
		if f, err := os.Open(existing.path); err == nil {
			c.touchLocked(key)
			existing.readers++
			c.wg.Add(1)
			return &cachedVideoFile{file: f, cache: c, entry: existing}, true
		}
		c.retireLocked(key)
	}
	for len(c.order) > 0 && (len(c.entries) >= videoCompatCacheMaxEntries || c.totalBytes+size > videoCompatCacheMaxBytes) {
		c.retireLocked(c.order[0])
	}
	if c.dir == "" {
		dir, err := os.MkdirTemp("", "openmessage-video-cache-*")
		if err != nil {
			return nil, false
		}
		c.dir = dir
	}
	dstPath := filepath.Join(c.dir, key+".mp4")
	if err := os.Rename(srcPath, dstPath); err != nil {
		return nil, false
	}
	f, err := os.Open(dstPath)
	if err != nil {
		_ = os.Remove(dstPath)
		return nil, false
	}
	entry := &videoCacheEntry{
		key:       key,
		path:      dstPath,
		size:      size,
		expiresAt: now.Add(videoCompatCacheTTL),
		readers:   1,
	}
	c.entries[key] = entry
	c.order = append(c.order, key)
	c.totalBytes += size
	c.wg.Add(1)
	return &cachedVideoFile{file: f, cache: c, entry: entry}, true
}

func (c *videoCompatCache) cleanup() {
	c.mu.Lock()
	for _, key := range slices.Clone(c.order) {
		c.retireLocked(key)
	}
	dir := c.dir
	c.dir = ""
	c.mu.Unlock()

	c.wg.Wait()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}
