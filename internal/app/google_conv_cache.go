package app

import (
	"context"
	"errors"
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
// and protocol metadata needed to send texts, media, or reactions
// without a mandatory synchronous GET_CONVERSATION phone RPC.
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

// GoogleConversationListingToken fences a catch-up listing request against
// subsequent per-thread mutations/drops, generation changes, and TTL aging.
type GoogleConversationListingToken struct {
	version  uint64
	seq      uint64
	listedAt time.Time
}

type storeOptions struct {
	checkVersion    bool
	expectedVersion uint64
	checkSeq        bool
	expectedSeq     uint64
	checkChanges    bool
	expectedChanges uint64
	checkMaxKeySeq  bool
	maxKeySeq       uint64
	checkMaxLiveSeq bool
	maxLiveSeq      uint64
	isLive          bool
	onlyIfAbsent    bool
	updatedAt       time.Time
}

// GoogleConversationCache is a thread-safe, generation-scoped per-conversation
// cache of Google Messages conversation metadata.
type GoogleConversationCache struct {
	mu         sync.RWMutex
	version    uint64
	changes    uint64
	entries    map[string]googleConvCacheEntry
	keySeq     map[string]uint64
	liveSeq    map[string]uint64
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

// NewGoogleConversationSendMeta extracts routing metadata from conv and marks
// whether the snapshot was served from cache.
func NewGoogleConversationSendMeta(conv *gmproto.Conversation, fromCache bool) GoogleConversationSendMeta {
	if conv == nil {
		return GoogleConversationSendMeta{FromCache: fromCache}
	}
	pid, sim := ExtractSIMAndParticipant(conv)
	return GoogleConversationSendMeta{
		Conversation:  conv,
		ParticipantID: pid,
		SIMPayload:    sim,
		IsRCS:         conv.GetType() == gmproto.ConversationType_RCS,
		FromCache:     fromCache,
	}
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

// Token returns the current cache generation and per-conversation mutation
// sequence for conversationID, used to fence in-flight lookups against
// concurrent live snapshots or invalidations.
func (c *GoogleConversationCache) Token(conversationID string) (version, seq uint64) {
	if c == nil {
		return 0, 0
	}
	id := strings.TrimSpace(conversationID)
	c.mu.RLock()
	version = c.version
	if id != "" {
		seq = c.keySeq[id]
	}
	c.mu.RUnlock()
	return version, seq
}

// WriteToken returns the current cache generation and global mutation counter
// before a create-conversation RPC whose conversation ID is not yet known.
func (c *GoogleConversationCache) WriteToken() (version, changes uint64) {
	if c == nil {
		return 0, 0
	}
	c.mu.RLock()
	version = c.version
	changes = c.changes
	c.mu.RUnlock()
	return version, changes
}

// BeginListing captures the cache generation, global mutation sequence, and
// request clock before a catch-up listing request.
func (c *GoogleConversationCache) BeginListing() GoogleConversationListingToken {
	if c == nil {
		return GoogleConversationListingToken{}
	}
	c.mu.RLock()
	tok := GoogleConversationListingToken{
		version:  c.version,
		seq:      c.changes,
		listedAt: c.clock(),
	}
	c.mu.RUnlock()
	return tok
}

// RefreshListing updates tok's sequence and request time right before the
// listing RPC runs, provided the cache generation has not changed since
// tok was created.
func (c *GoogleConversationCache) RefreshListing(tok GoogleConversationListingToken) GoogleConversationListingToken {
	if c == nil {
		return tok
	}
	c.mu.RLock()
	if c.version == tok.version {
		tok.seq = c.changes
		tok.listedAt = c.clock()
	}
	c.mu.RUnlock()
	return tok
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
	return NewGoogleConversationSendMeta(cloned, true), true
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
	c.storeKeyed(id, conv, storeOptions{})
}

// SeedIfUnchanged stores conv only if neither the cache generation version nor
// the global mutation counter changed since (expectedVersion, expectedChanges)
// was captured before a create-conversation RPC.
func (c *GoogleConversationCache) SeedIfUnchanged(conv *gmproto.Conversation, expectedVersion, expectedChanges uint64) {
	if c == nil || conv == nil {
		return
	}
	id := strings.TrimSpace(conv.GetConversationID())
	if id == "" || !HasGoogleSendMeta(conv) {
		return
	}
	c.storeKeyed(id, conv, storeOptions{
		checkVersion:    true,
		expectedVersion: expectedVersion,
		checkChanges:    true,
		expectedChanges: expectedChanges,
	})
}

// SeedListingIfAbsent caches conv from a catch-up listing only if the cache
// generation matches tok, the listing has not expired relative to tok.listedAt,
// the thread was not updated or dropped after tok.seq, and no unexpired entry
// is already present. Entries stored from listings are dated at tok.listedAt.
func (c *GoogleConversationCache) SeedListingIfAbsent(conv *gmproto.Conversation, tok GoogleConversationListingToken) {
	if c == nil || conv == nil {
		return
	}
	id := strings.TrimSpace(conv.GetConversationID())
	if id == "" || !HasGoogleSendMeta(conv) {
		return
	}
	c.storeKeyed(id, conv, storeOptions{
		checkVersion:    true,
		expectedVersion: tok.version,
		checkMaxKeySeq:  true,
		maxKeySeq:       tok.seq,
		onlyIfAbsent:    true,
		updatedAt:       tok.listedAt,
	})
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
		c.invalidateLive(id)
		return
	}
	c.storeKeyed(id, conv, storeOptions{isLive: true})
}

// StoreIfToken stores conv under conversationID only if the cache generation
// and per-conversation mutation sequence still match (expectedVersion, expectedSeq)
// and conv carries usable routing metadata.
func (c *GoogleConversationCache) StoreIfToken(conversationID string, conv *gmproto.Conversation, expectedVersion, expectedSeq uint64) {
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
	c.storeKeyed(id, conv, storeOptions{
		checkVersion:    true,
		expectedVersion: expectedVersion,
		checkSeq:        true,
		expectedSeq:     expectedSeq,
	})
}

func (c *GoogleConversationCache) bumpKeySeqLocked(id string, maxEntries int) {
	if c.keySeq == nil {
		c.keySeq = make(map[string]uint64)
	}
	if _, exists := c.keySeq[id]; !exists && len(c.keySeq) >= maxEntries*4 {
		c.version++
		c.entries = nil
		c.keySeq = make(map[string]uint64)
		c.liveSeq = nil
	}
	c.changes++
	c.keySeq[id] = c.changes
}

func (c *GoogleConversationCache) invalidateLive(conversationID string) {
	if c == nil {
		return
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return
	}
	maxEntries := c.effectiveMaxEntries()
	c.mu.Lock()
	delete(c.entries, id)
	c.bumpKeySeqLocked(id, maxEntries)
	if c.liveSeq == nil {
		c.liveSeq = make(map[string]uint64)
	}
	c.liveSeq[id] = c.changes
	c.mu.Unlock()
}

func (c *GoogleConversationCache) storeKeyed(id string, conv *gmproto.Conversation, opts storeOptions) {
	if c == nil || conv == nil || id == "" {
		return
	}
	cloned := proto.Clone(conv).(*gmproto.Conversation)
	now := c.clock()
	ttl := c.effectiveTTL()
	maxEntries := c.effectiveMaxEntries()

	entryTime := opts.updatedAt
	if entryTime.IsZero() {
		entryTime = now
	}
	if now.Sub(entryTime) >= ttl {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if opts.checkVersion && c.version != opts.expectedVersion {
		return
	}
	if opts.checkChanges && c.changes != opts.expectedChanges {
		return
	}
	if opts.checkSeq && c.keySeq[id] != opts.expectedSeq {
		return
	}
	if opts.checkMaxKeySeq {
		if lastSeq, ok := c.keySeq[id]; ok && lastSeq > opts.maxKeySeq {
			return
		}
	}
	if opts.checkMaxLiveSeq {
		if lastLive, ok := c.liveSeq[id]; ok && lastLive > opts.maxLiveSeq {
			return
		}
	}
	if opts.onlyIfAbsent {
		if existing, ok := c.entries[id]; ok && existing.conv != nil && existing.version == c.version && now.Sub(existing.updatedAt) < ttl {
			return
		}
	}
	c.bumpKeySeqLocked(id, maxEntries)
	if opts.isLive {
		if c.liveSeq == nil {
			c.liveSeq = make(map[string]uint64)
		}
		c.liveSeq[id] = c.changes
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
		updatedAt: entryTime,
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
	maxEntries := c.effectiveMaxEntries()
	c.mu.Lock()
	delete(c.entries, id)
	c.bumpKeySeqLocked(id, maxEntries)
	c.mu.Unlock()
}

// InvalidateIfVersion removes conversationID only if the cache generation
// still matches expectedVersion.
func (c *GoogleConversationCache) InvalidateIfVersion(conversationID string, expectedVersion uint64) {
	if c == nil {
		return
	}
	id := strings.TrimSpace(conversationID)
	if id == "" {
		return
	}
	maxEntries := c.effectiveMaxEntries()
	c.mu.Lock()
	if c.version == expectedVersion {
		delete(c.entries, id)
		c.bumpKeySeqLocked(id, maxEntries)
	}
	c.mu.Unlock()
}

func (c *GoogleConversationCache) invalidateIfVersionAndMaxLiveSeq(id string, expectedVersion, maxLiveSeq uint64) {
	if c == nil || id == "" {
		return
	}
	maxEntries := c.effectiveMaxEntries()
	c.mu.Lock()
	if c.version == expectedVersion && c.liveSeq[id] <= maxLiveSeq {
		delete(c.entries, id)
		c.bumpKeySeqLocked(id, maxEntries)
	}
	c.mu.Unlock()
}

// InvalidateAll bumps the cache generation and drops all cached entries.
func (c *GoogleConversationCache) InvalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.version++
	c.changes++
	c.entries = nil
	c.keySeq = nil
	c.liveSeq = nil
	c.mu.Unlock()
}

// InvalidateAllIfVersion bumps the cache generation and drops all cached entries
// only if the cache generation still matches expectedVersion.
func (c *GoogleConversationCache) InvalidateAllIfVersion(expectedVersion uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.version == expectedVersion {
		c.version++
		c.changes++
		c.entries = nil
		c.keySeq = nil
		c.liveSeq = nil
	}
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
	startVer, startSeq := c.Token(id)
	conv, err := fetch(ctx, id)
	if err != nil {
		if IsGoogleAccountSwitchError(err) {
			c.InvalidateAll()
		}
		return GoogleConversationSendMeta{}, err
	}
	if conv == nil {
		return GoogleConversationSendMeta{}, nil
	}
	meta := NewGoogleConversationSendMeta(conv, false)
	if meta.ParticipantID != "" || meta.SIMPayload != nil {
		c.StoreIfToken(id, conv, startVer, startSeq)
	}
	return meta, nil
}

func (c *GoogleConversationCache) refreshToken(id string) (version, liveSeq uint64) {
	if c == nil {
		return 0, 0
	}
	c.mu.RLock()
	version = c.version
	if id != "" {
		liveSeq = c.liveSeq[id]
	}
	c.mu.RUnlock()
	return version, liveSeq
}

func (c *GoogleConversationCache) lookupNewerLiveInGeneration(id string, expectedVer, startLiveSeq uint64) (GoogleConversationSendMeta, bool) {
	if c == nil || id == "" {
		return GoogleConversationSendMeta{}, false
	}
	now := c.clock()
	ttl := c.effectiveTTL()

	c.mu.RLock()
	if c.version != expectedVer || c.liveSeq[id] <= startLiveSeq {
		c.mu.RUnlock()
		return GoogleConversationSendMeta{}, false
	}
	entry, ok := c.entries[id]
	c.mu.RUnlock()
	if !ok || entry.conv == nil || entry.version != expectedVer || now.Sub(entry.updatedAt) >= ttl {
		return GoogleConversationSendMeta{}, false
	}
	cloned := proto.Clone(entry.conv).(*gmproto.Conversation)
	return NewGoogleConversationSendMeta(cloned, false), true
}

// RefreshOnStaleSend invalidates cached metadata for conversationID, fetches a
// fresh snapshot once, and reports whether participant ID or SIM payload
// changed compared to prev. If a live update in the same cache generation
// populated a newer entry while fetch was in flight, that newer live entry is
// preferred over the fetch result; otherwise the fetch result is used and cached
// when routing changed.
func (c *GoogleConversationCache) RefreshOnStaleSend(
	ctx context.Context,
	conversationID string,
	prev GoogleConversationSendMeta,
	fetch func(context.Context, string) (*gmproto.Conversation, error),
) (refreshed GoogleConversationSendMeta, changed bool, err error) {
	return c.refreshOnStaleSend(ctx, conversationID, prev, false, 0, fetch)
}

func (c *GoogleConversationCache) refreshOnStaleSend(
	ctx context.Context,
	conversationID string,
	prev GoogleConversationSendMeta,
	pinVersion bool,
	expectedVersion uint64,
	fetch func(context.Context, string) (*gmproto.Conversation, error),
) (refreshed GoogleConversationSendMeta, changed bool, err error) {
	id := strings.TrimSpace(conversationID)
	if pinVersion {
		c.InvalidateIfVersion(id, expectedVersion)
	} else {
		c.Invalidate(id)
	}
	if fetch == nil {
		return GoogleConversationSendMeta{}, false, nil
	}
	startVer, startLiveSeq := c.refreshToken(id)
	if pinVersion && startVer != expectedVersion {
		return GoogleConversationSendMeta{}, false, nil
	}
	conv, err := fetch(ctx, id)
	if err != nil {
		if IsGoogleAccountSwitchError(err) {
			if pinVersion {
				c.InvalidateAllIfVersion(expectedVersion)
			} else {
				c.InvalidateAll()
			}
		}
		return GoogleConversationSendMeta{}, false, err
	}
	if live, ok := c.lookupNewerLiveInGeneration(id, startVer, startLiveSeq); ok {
		changed = live.ParticipantID != prev.ParticipantID || !proto.Equal(live.SIMPayload, prev.SIMPayload)
		return live, changed, nil
	}
	if conv == nil {
		return GoogleConversationSendMeta{}, false, nil
	}
	refreshed = NewGoogleConversationSendMeta(conv, false)
	changed = refreshed.ParticipantID != prev.ParticipantID || !proto.Equal(refreshed.SIMPayload, prev.SIMPayload)
	if changed && (refreshed.ParticipantID != "" || refreshed.SIMPayload != nil) {
		c.storeKeyed(id, conv, storeOptions{
			checkVersion:    true,
			expectedVersion: startVer,
			checkMaxLiveSeq: true,
			maxLiveSeq:      startLiveSeq,
		})
	} else if !changed {
		c.invalidateIfVersionAndMaxLiveSeq(id, startVer, startLiveSeq)
	}
	return refreshed, changed, nil
}

// IsGoogleRefreshAbortError reports whether a fallback GetConversation error
// during stale-metadata retry indicates a session/auth failure or caller
// cancellation/timeout that should abort rather than return the prior rejection.
func IsGoogleRefreshAbortError(err error) bool {
	return IsGoogleAuthExpiredError(err) ||
		isGoogleAuthInvalid(err) ||
		IsGoogleAccountSwitchError(err) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// RetryOnStaleGoogleMeta performs at most one fallback refresh+retry when a
// send using cached metadata is definitively rejected (e.g. due to a stale
// SIM payload or participant ID). Any rejection invalidates the cache entry for
// conversationID within expectedVersion. When sessionCurrent reports that the
// client or cache generation changed, retry stops and returns the original
// refusal. If onRefreshError returns true, retry stops and returns the refresh
// error with aborted=true.
func RetryOnStaleGoogleMeta[R any](
	ctx context.Context,
	cache *GoogleConversationCache,
	expectedVersion uint64,
	sessionCurrent func() bool,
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
	isSessionCurrent := func() bool {
		if sessionCurrent != nil && !sessionCurrent() {
			return false
		}
		return cache == nil || cache.Version() == expectedVersion
	}
	if sendErr != nil {
		if IsGoogleAccountSwitchError(sendErr) {
			cache.InvalidateAllIfVersion(expectedVersion)
		} else {
			cache.InvalidateIfVersion(conversationID, expectedVersion)
		}
		return result, sendErr, false
	}
	if isRejected == nil || !isRejected(result) {
		return result, sendErr, false
	}
	if !isSessionCurrent() {
		cache.InvalidateIfVersion(conversationID, expectedVersion)
		return result, sendErr, false
	}
	cache.InvalidateIfVersion(conversationID, expectedVersion)
	if !meta.FromCache || fetch == nil || retrySend == nil {
		return result, sendErr, false
	}
	refreshed, changed, refreshErr := cache.refreshOnStaleSend(ctx, conversationID, meta, true, expectedVersion, fetch)
	if refreshErr != nil {
		if !isSessionCurrent() && (ctx == nil || ctx.Err() == nil) {
			return result, sendErr, false
		}
		if onRefreshError != nil && onRefreshError(refreshErr) {
			var zero R
			return zero, refreshErr, true
		}
		return result, sendErr, false
	}
	if !changed || !isSessionCurrent() {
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
			cache.InvalidateIfVersion(conversationID, expectedVersion)
			var zero R
			return zero, err, true
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			cache.InvalidateIfVersion(conversationID, expectedVersion)
			var zero R
			return zero, err, true
		}
	}
	if !isSessionCurrent() {
		return result, sendErr, false
	}
	retryResult, retryErr := retrySend(refreshed)
	if retryErr != nil {
		if IsGoogleAccountSwitchError(retryErr) {
			cache.InvalidateAllIfVersion(expectedVersion)
		} else {
			cache.InvalidateIfVersion(conversationID, expectedVersion)
		}
	} else if isRejected(retryResult) {
		cache.InvalidateIfVersion(conversationID, expectedVersion)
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

// SeedGoogleConversationIfUnchanged seeds the shared cache only if neither the
// generation version nor the mutation sequence changed since (expectedVersion,
// expectedChanges) was captured before a create-conversation RPC.
func (a *App) SeedGoogleConversationIfUnchanged(conv *gmproto.Conversation, expectedVersion, expectedChanges uint64) {
	if a == nil {
		return
	}
	a.googleConvCache.SeedIfUnchanged(conv, expectedVersion, expectedChanges)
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
