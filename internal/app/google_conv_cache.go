package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"google.golang.org/protobuf/proto"
)

const (
	defaultGoogleConvCacheTTL        = 5 * time.Minute
	defaultGoogleConvCacheMaxEntries = 1024
)

// GoogleConversationSendMeta holds per-conversation Google Messages routing
// and protocol metadata needed to send texts, media, reactions, or typing
// updates without a mandatory synchronous GET_CONVERSATION phone RPC.
type GoogleConversationSendMeta struct {
	Conversation  *gmproto.Conversation
	ParticipantID string
	SIMPayload    *gmproto.SIMPayload
	IsRCS         bool
	FromCache     bool
}

type googleConvCacheEntry struct {
	version   uint64
	conv      *gmproto.Conversation
	updatedAt time.Time
}

// GoogleConversationCache is a thread-safe, generation-scoped per-conversation
// cache of Google Messages conversation metadata.
type GoogleConversationCache struct {
	mu         sync.RWMutex
	version    uint64
	entries    map[string]googleConvCacheEntry
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
}

// NewGoogleConversationCache constructs a GoogleConversationCache with default
// TTL and capacity bounds.
func NewGoogleConversationCache() *GoogleConversationCache {
	return &GoogleConversationCache{
		ttl:        defaultGoogleConvCacheTTL,
		maxEntries: defaultGoogleConvCacheMaxEntries,
		now:        time.Now,
	}
}

func (c *GoogleConversationCache) clock() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *GoogleConversationCache) effectiveTTL() time.Duration {
	if c != nil && c.ttl > 0 {
		return c.ttl
	}
	return defaultGoogleConvCacheTTL
}

func (c *GoogleConversationCache) effectiveMaxEntries() int {
	if c != nil && c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultGoogleConvCacheMaxEntries
}

// HasGoogleSendMeta reports whether conv carries usable routing metadata
// (a self participant ID or a SIM payload) for Google Messages sends.
func HasGoogleSendMeta(conv *gmproto.Conversation) bool {
	if conv == nil {
		return false
	}
	pid, sim := ExtractSIMAndParticipant(conv)
	return pid != "" || sim != nil
}

// Version returns the current invalidation generation of the cache.
func (c *GoogleConversationCache) Version() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	v := c.version
	c.mu.RUnlock()
	return v
}

// Lookup returns a cloned snapshot of cached conversation metadata if present,
// unexpired, and belonging to the current session generation.
func (c *GoogleConversationCache) Lookup(conversationID string) (GoogleConversationSendMeta, bool) {
	if c == nil {
		return GoogleConversationSendMeta{}, false
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return GoogleConversationSendMeta{}, false
	}
	now := c.clock()
	ttl := c.effectiveTTL()

	c.mu.RLock()
	entry, ok := c.entries[id]
	ver := c.version
	c.mu.RUnlock()
	if !ok || entry.conv == nil || entry.version != ver || now.Sub(entry.updatedAt) >= ttl {
		return GoogleConversationSendMeta{}, false
	}
	cloned := proto.Clone(entry.conv).(*gmproto.Conversation)
	pid, sim := ExtractSIMAndParticipant(cloned)
	return GoogleConversationSendMeta{
		Conversation:  cloned,
		ParticipantID: pid,
		SIMPayload:    sim,
		IsRCS:         cloned.GetType() == gmproto.ConversationType_RCS,
		FromCache:     true,
	}, true
}

// Seed caches conv if it has a non-empty conversation ID and usable routing
// metadata. Partial snapshots lacking routing metadata are ignored without
// evicting existing entries.
func (c *GoogleConversationCache) Seed(conv *gmproto.Conversation) {
	if c == nil || conv == nil {
		return
	}
	id := strings.TrimSpace(conv.GetConversationID())
	if id == "" || !HasGoogleSendMeta(conv) {
		return
	}
	c.storeKeyed(id, conv, c.Version(), false)
}

// HandleSnapshot updates the cache from an authoritative live conversation
// snapshot (such as ClientReady or inbound DataEvent updates). If the snapshot
// lacks routing metadata, any existing cached entry for that conversation is
// invalidated so stale roster/SIM state is never served.
func (c *GoogleConversationCache) HandleSnapshot(conv *gmproto.Conversation) {
	if c == nil || conv == nil {
		return
	}
	id := strings.TrimSpace(conv.GetConversationID())
	if id == "" {
		return
	}
	if !HasGoogleSendMeta(conv) {
		c.Invalidate(id)
		return
	}
	c.storeKeyed(id, conv, c.Version(), false)
}

// StoreIfVersion stores conv under conversationID only if the cache generation
// still matches expectedVersion and conv carries usable routing metadata.
func (c *GoogleConversationCache) StoreIfVersion(conversationID string, conv *gmproto.Conversation, expectedVersion uint64) {
	if c == nil || conv == nil {
		return
	}
	id := strings.TrimSpace(conv.GetConversationID())
	if id == "" {
		id = strings.TrimSpace(conversationID)
	}
	if id == "" || !HasGoogleSendMeta(conv) {
		return
	}
	c.storeKeyed(id, conv, expectedVersion, true)
}

func (c *GoogleConversationCache) storeKeyed(id string, conv *gmproto.Conversation, expectedVersion uint64, checkVersion bool) {
	cloned := proto.Clone(conv).(*gmproto.Conversation)
	now := c.clock()
	ttl := c.effectiveTTL()
	maxEntries := c.effectiveMaxEntries()

	c.mu.Lock()
	defer c.mu.Unlock()
	if checkVersion && c.version != expectedVersion {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]googleConvCacheEntry)
	}
	if _, exists := c.entries[id]; !exists && len(c.entries) >= maxEntries {
		c.evictLocked(now, ttl, maxEntries)
	}
	c.entries[id] = googleConvCacheEntry{
		version:   c.version,
		conv:      cloned,
		updatedAt: now,
	}
}

func (c *GoogleConversationCache) evictLocked(now time.Time, ttl time.Duration, maxEntries int) {
	for k, e := range c.entries {
		if e.version != c.version || now.Sub(e.updatedAt) >= ttl {
			delete(c.entries, k)
		}
	}
	for len(c.entries) >= maxEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, e := range c.entries {
			if oldestKey == "" || e.updatedAt.Before(oldestAt) {
				oldestKey, oldestAt = k, e.updatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(c.entries, oldestKey)
	}
}

// Invalidate removes a single conversation from the cache.
func (c *GoogleConversationCache) Invalidate(conversationID string) {
	if c == nil {
		return
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return
	}
	c.mu.Lock()
	delete(c.entries, id)
	c.mu.Unlock()
}

// InvalidateAll bumps the cache generation and drops all cached entries.
func (c *GoogleConversationCache) InvalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.version++
	c.entries = nil
	c.mu.Unlock()
}

// ResolveWith returns cached metadata for conversationID when warm, or invokes
// fetch on a cold miss and populates the cache if the response belongs to the
// same session generation and carries routing metadata.
func (c *GoogleConversationCache) ResolveWith(
	ctx context.Context,
	conversationID string,
	fetch func(context.Context, string) (*gmproto.Conversation, error),
) (GoogleConversationSendMeta, error) {
	id := strings.TrimSpace(conversationID)
	if meta, ok := c.Lookup(id); ok {
		return meta, nil
	}
	if fetch == nil {
		return GoogleConversationSendMeta{}, fmt.Errorf(ErrNotConnected)
	}
	startVersion := c.Version()
	conv, err := fetch(ctx, id)
	if err != nil {
		return GoogleConversationSendMeta{}, err
	}
	if conv == nil {
		return GoogleConversationSendMeta{}, nil
	}
	pid, sim := ExtractSIMAndParticipant(conv)
	if pid != "" || sim != nil {
		c.StoreIfVersion(id, conv, startVersion)
	}
	return GoogleConversationSendMeta{
		Conversation:  conv,
		ParticipantID: pid,
		SIMPayload:    sim,
		IsRCS:         conv.GetType() == gmproto.ConversationType_RCS,
		FromCache:     false,
	}, nil
}

// RefreshOnStaleSend invalidates cached metadata for conversationID, fetches a
// fresh snapshot once, and reports whether participant ID or SIM payload
// changed compared to prev.
func (c *GoogleConversationCache) RefreshOnStaleSend(
	ctx context.Context,
	conversationID string,
	prev GoogleConversationSendMeta,
	fetch func(context.Context, string) (*gmproto.Conversation, error),
) (refreshed GoogleConversationSendMeta, changed bool, err error) {
	id := strings.TrimSpace(conversationID)
	c.Invalidate(id)
	if fetch == nil {
		return GoogleConversationSendMeta{}, false, nil
	}
	startVersion := c.Version()
	conv, err := fetch(ctx, id)
	if err != nil {
		return GoogleConversationSendMeta{}, false, err
	}
	if conv == nil {
		return GoogleConversationSendMeta{}, false, nil
	}
	pid, sim := ExtractSIMAndParticipant(conv)
	changed = pid != prev.ParticipantID || !proto.Equal(sim, prev.SIMPayload)
	if changed && (pid != "" || sim != nil) {
		c.StoreIfVersion(id, conv, startVersion)
	}
	return GoogleConversationSendMeta{
		Conversation:  conv,
		ParticipantID: pid,
		SIMPayload:    sim,
		IsRCS:         conv.GetType() == gmproto.ConversationType_RCS,
		FromCache:     false,
	}, changed, nil
}

// RetryOnStaleGoogleMeta performs at most one fallback refresh+retry when a
// send using cached metadata is definitively rejected (e.g. due to a stale
// SIM payload or participant ID). Any rejection always invalidates the cache
// entry for conversationID. If onRefreshError returns true, retry stops and
// returns the refresh error with aborted=true.
func RetryOnStaleGoogleMeta[R any](
	ctx context.Context,
	cache *GoogleConversationCache,
	conversationID string,
	meta GoogleConversationSendMeta,
	result R,
	sendErr error,
	fetch func(context.Context, string) (*gmproto.Conversation, error),
	isRejected func(R) bool,
	beforeRetry func(GoogleConversationSendMeta) error,
	retrySend func(GoogleConversationSendMeta) (R, error),
	onRefreshError func(error) bool,
) (finalResult R, finalErr error, aborted bool) {
	if sendErr != nil || isRejected == nil || !isRejected(result) {
		return result, sendErr, false
	}
	cache.Invalidate(conversationID)
	if !meta.FromCache || fetch == nil || retrySend == nil {
		return result, sendErr, false
	}
	refreshed, changed, refreshErr := cache.RefreshOnStaleSend(ctx, conversationID, meta, fetch)
	if refreshErr != nil {
		if onRefreshError != nil && onRefreshError(refreshErr) {
			var zero R
			return zero, refreshErr, true
		}
		return result, sendErr, false
	}
	if !changed {
		return result, sendErr, false
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			var zero R
			return zero, err, true
		}
	}
	if beforeRetry != nil {
		if err := beforeRetry(refreshed); err != nil {
			cache.Invalidate(conversationID)
			var zero R
			return zero, err, true
		}
	}
	retryResult, retryErr := retrySend(refreshed)
	if retryErr != nil || isRejected(retryResult) {
		cache.Invalidate(conversationID)
	}
	return retryResult, retryErr, false
}

// GoogleSendDispatchResult bundles DispatchGoogleWithTmpAlias's dispatch metadata
// and SendMessageResponse for RetryOnStaleGoogleMeta.
type GoogleSendDispatchResult struct {
	Dispatch GoogleSendDispatch
	Response *gmproto.SendMessageResponse
}

// GoogleConversationCache returns the App's shared Google conversation metadata
// cache.
func (a *App) GoogleConversationCache() *GoogleConversationCache {
	if a == nil {
		return nil
	}
	return &a.googleConvCache
}

// SeedGoogleConversation seeds the shared cache from a fetched or created
// Google conversation when it carries usable routing metadata.
func (a *App) SeedGoogleConversation(conv *gmproto.Conversation) {
	if a == nil {
		return
	}
	a.googleConvCache.Seed(conv)
}

// HandleGoogleConversationSnapshot updates or invalidates the shared cache from
// a live Google conversation snapshot.
func (a *App) HandleGoogleConversationSnapshot(conv *gmproto.Conversation) {
	if a == nil {
		return
	}
	a.googleConvCache.HandleSnapshot(conv)
}

// InvalidateGoogleConversationCache clears all cached Google conversation
// metadata (e.g., on disconnect, reconnect, unpair, or account switch).
func (a *App) InvalidateGoogleConversationCache() {
	if a == nil {
		return
	}
	a.googleConvCache.InvalidateAll()
}

// ResolveGoogleConversationWith resolves conversation metadata via the App's
// shared cache, falling back to fetch on a cold miss.
func (a *App) ResolveGoogleConversationWith(
	ctx context.Context,
	conversationID string,
	fetch func(context.Context, string) (*gmproto.Conversation, error),
) (GoogleConversationSendMeta, error) {
	return a.GoogleConversationCache().ResolveWith(ctx, conversationID, fetch)
}

// ResolveGoogleConversation resolves conversation metadata via the App's shared
// cache using the currently connected Google client on a cold miss.
func (a *App) ResolveGoogleConversation(ctx context.Context, conversationID string) (GoogleConversationSendMeta, error) {
	return a.ResolveGoogleConversationWith(ctx, conversationID, func(fetchCtx context.Context, id string) (*gmproto.Conversation, error) {
		cli := a.GetClient()
		if cli == nil {
			return nil, fmt.Errorf(ErrNotConnected)
		}
		if fetchCtx == nil {
			fetchCtx = context.Background()
		}
		return cli.GM.GetConversation(fetchCtx, id)
	})
}
