package cache

import (
	"context"
	"maps"
	"sync"
	"time"
)

type volatile[T any] struct {
	value      T
	expiration time.Time
	cold       bool
}

// IsLiveAt reports whether an expiration deadline is still in the future
// relative to now. Only Go zero time means "no expiration"; the server maps
// an omitted protobuf expiration to that sentinel before storing it. Every
// other instant, including the Unix epoch and its first fractional second,
// is an actual deadline.
func IsLiveAt(expiration, now time.Time) bool {
	if expiration.IsZero() {
		return true
	}
	return expiration.After(now)
}

// IsLive is the IsLiveAt shorthand that samples time.Now() once per call.
func IsLive(expiration time.Time) bool {
	return IsLiveAt(expiration, time.Now())
}

// IsExpired reports whether this entry has passed its expiration deadline.
// See IsLiveAt for the "no expiration" sentinel semantics.
func (v *volatile[T]) IsExpired() bool {
	return !IsLive(v.expiration)
}

type Cache[S comparable, T any] struct {
	defaultTTL time.Duration
	cache      map[S]volatile[T]
	load       func(S, time.Time) (T, error)
	mu         sync.RWMutex

	// onEvict, if set, is invoked once per key removed by Delete, Clear, or
	// Flush (TTL expiry). Set via SetOnEvict; protected by hookMu so it can
	// be installed concurrently with cache operations. Callbacks fire AFTER
	// the lock on c.mu has been released, so the callback may safely call
	// back into the same Cache without deadlocking — but it must not block
	// indefinitely (it runs inline on the caller's goroutine).
	//
	// onEvictMany is the batch counterpart installed via SetOnEvictMany. When
	// non-nil it TAKES PRECEDENCE over onEvict: a single removal fires it with
	// a one-element slice and a batch removal (DeleteMany, Clear, Flush) fires
	// it once with the whole evicted set, so a layered cache can amortize its
	// per-key index cleanup over one pass and one set of inner-lock
	// acquisitions (#738). Install exactly one of the two hooks.
	hookMu      sync.RWMutex
	onEvict     func(S)
	onEvictMany func([]S)
}

func NewCache[S comparable, T any](defaultTTL time.Duration) *Cache[S, T] {
	return &Cache[S, T]{
		defaultTTL: defaultTTL,
		cache:      make(map[S]volatile[T]),
	}
}

// SetOnEvict installs (or clears, when nil) a callback invoked once per key
// removed by Delete, Clear, or Flush. The callback fires after c.mu has been
// released, so it may re-enter the same Cache without deadlocking. It is
// invoked inline on the caller's goroutine, so it must not block.
//
// Eviction notifications enable layered caches (e.g. GraphCache wiring a
// shared vertex-id dictionary) to release per-entry resources without
// scanning the cache each tick.
func (c *Cache[S, T]) SetOnEvict(fn func(S)) {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()
	c.onEvict = fn
}

// SetOnEvictMany installs (or clears, when nil) a batch eviction callback
// invoked once with the full slice of keys removed by a Delete, DeleteMany,
// Clear, or Flush call. When installed it takes precedence over the per-key
// SetOnEvict hook (the per-key hook is not also called), so install exactly
// one of the two. Like the per-key hook it fires after c.mu has been released,
// so it may re-enter the same Cache without deadlocking, and it must not
// block. The slice is owned by the callback for the duration of the call only.
func (c *Cache[S, T]) SetOnEvictMany(fn func([]S)) {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()
	c.onEvictMany = fn
}

// snapshotHooks returns both eviction hooks under a single hookMu read so a
// caller observes a consistent (one, many) pair.
func (c *Cache[S, T]) snapshotHooks() (one func(S), many func([]S)) {
	c.hookMu.RLock()
	defer c.hookMu.RUnlock()
	return c.onEvict, c.onEvictMany
}

// fireEvicted invokes the eviction hooks for evicted after c.mu has been
// released. The batch hook takes precedence over the per-key hook; when only
// the per-key hook is installed it is called once per key. A nil/empty evicted
// slice is a no-op.
func (c *Cache[S, T]) fireEvicted(one func(S), many func([]S), evicted []S) {
	if len(evicted) == 0 {
		return
	}
	if many != nil {
		many(evicted)
		return
	}
	if one != nil {
		for _, k := range evicted {
			one(k)
		}
	}
}

func (c *Cache[S, T]) Get(key S) (T, bool) {
	return c.GetAt(key, time.Now())
}

// GetAt returns the live value at the caller's already-sampled instant. It is
// the value-returning sibling of HasAt for compound reads that must apply one
// liveness boundary across selection and hydration.
func (c *Cache[S, T]) GetAt(key S, now time.Time) (T, bool) {
	value, found, _ := c.GetAtChecked(key, now)
	return value, found
}

// GetAtChecked returns a live value at now. Missing and expired entries return
// found=false without loading a payload. An unreadable live payload returns an error.
func (c *Cache[S, T]) GetAtChecked(key S, now time.Time) (T, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var noop T
	v, ok := c.cache[key]
	if !ok || !IsLiveAt(v.expiration, now) {
		// Expired entries are cleaned up by the periodic Flush in Watch;
		// avoid spawning a goroutine per lookup.
		return noop, false, nil
	}
	value, err := c.valueLocked(key, v)
	return value, err == nil, err
}

// PeekWithExpiration returns the physically stored value and absolute
// expiration for key without applying liveness filtering. In particular, an
// expired-but-not-yet-flushed slot is present. It takes only the cache read
// lock and never evicts an entry or invokes an eviction callback. An absent key
// returns the zero values of T and time.Time with physicallyPresent=false.
func (c *Cache[S, T]) PeekWithExpiration(key S) (value T, expiration time.Time, physicallyPresent bool) {
	value, expiration, present, err := c.PeekWithExpirationChecked(key)
	return value, expiration, present && err == nil
}

func (c *Cache[S, T]) PutWithExpiration(key S, value T, expiration time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.cache[key] = volatile[T]{
		value:      value,
		expiration: expiration,
	}
}

// UpsertWithExpiration stores value for key like PutWithExpiration and reports
// whether an entry for key was PHYSICALLY present beforehand, regardless of
// whether that entry had already expired. It exists so layered callers can
// detect a true first insert in a single lock cycle (vs. a Has()+Put pair, two
// cycles) AND so an expired-but-not-yet-flushed slot is correctly treated as
// "already present" — Has() reports such a slot as absent, which would make a
// caller re-run first-insert side effects (e.g. interning the key again) on a
// slot that was never released, inflating bookkeeping (#739).
func (c *Cache[S, T]) UpsertWithExpiration(key S, value T, expiration time.Time) (physicallyExisted bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, physicallyExisted = c.cache[key]
	c.cache[key] = volatile[T]{
		value:      value,
		expiration: expiration,
	}
	return physicallyExisted
}

func (c *Cache[S, T]) PutWithTTL(key S, value T, ttl time.Duration) {
	c.PutWithExpiration(key, value, time.Now().Add(ttl))
}

func (c *Cache[S, T]) Put(key S, value T) {
	c.PutWithTTL(key, value, c.defaultTTL)
}

// Delete removes the entry for key. It returns true if the key was
// present (and therefore removed by this call), false otherwise. When the
// key was present and an eviction callback is installed, it fires once
// after c.mu is released (the batch hook with a one-element slice, else the
// per-key hook).
func (c *Cache[S, T]) Delete(key S) bool {
	c.mu.Lock()
	if !c.removeLocked(key) {
		c.mu.Unlock()
		return false
	}
	one, many := c.snapshotHooks()
	c.mu.Unlock()

	switch {
	case many != nil:
		many([]S{key})
	case one != nil:
		one(key)
	}
	return true
}

// Detach removes a physical slot and transfers responsibility for its side
// effects to the caller. Prepared transactions use this while applying or
// rolling back their own projections under the enclosing publication lock.
func (c *Cache[S, T]) Detach(key S) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.removeLocked(key)
}

func (c *Cache[S, T]) removeLocked(key S) bool {
	if _, ok := c.cache[key]; !ok {
		return false
	}
	delete(c.cache, key)
	return true
}

// DeleteMany removes every supplied key that is present, under a single c.mu
// critical section, and returns the keys actually removed (those present at
// call time) in input order. Absent keys are skipped and not reported;
// duplicate keys are reported at most once. The eviction callback fires once
// after c.mu is released — the batch hook with the whole evicted slice when
// installed, else the per-key hook once per removed key — so a layered cache
// amortizes its index cleanup over one pass (#738).
func (c *Cache[S, T]) DeleteMany(keys []S) []S {
	if len(keys) == 0 {
		return nil
	}
	c.mu.Lock()
	evicted := make([]S, 0, len(keys))
	for _, key := range keys {
		if c.removeLocked(key) {
			evicted = append(evicted, key)
		}
	}
	one, many := c.snapshotHooks()
	c.mu.Unlock()

	c.fireEvicted(one, many, evicted)
	return evicted
}

func (c *Cache[S, T]) Has(key S) bool {
	return c.HasAt(key, time.Now())
}

// HasAt reports logical membership at the caller's already-sampled time. It
// lets compound reads apply one liveness instant across several entries
// instead of sampling the wall clock once per probe.
func (c *Cache[S, T]) HasAt(key S, now time.Time) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.cache[key]
	return ok && IsLiveAt(v.expiration, now)
}

// Clear removes every entry. When an eviction callback is installed it is
// invoked once after c.mu has been released — the batch hook with all removed
// keys, else the per-key hook once per key. Keys are reported in unspecified
// order.
func (c *Cache[S, T]) Clear() {
	c.mu.Lock()
	one, many := c.snapshotHooks()
	hook := one != nil || many != nil
	var evicted []S
	if hook {
		evicted = make([]S, 0, len(c.cache))
		for k := range c.cache {
			evicted = append(evicted, k)
		}
	}
	c.cache = make(map[S]volatile[T])
	c.mu.Unlock()

	c.fireEvicted(one, many, evicted)
}

func (c *Cache[S, T]) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return len(c.cache)
}

// Range invokes fn for every live (non-expired) entry. fn returns false to
// stop iteration early; the boolean return mirrors the iter.Seq2 contract
// callers may already be wired against. Range takes c.mu.RLock for the
// duration of the walk, so fn MUST NOT call back into the same Cache
// (which would acquire c.mu.Lock and deadlock with the reader-priority
// blockage described in #202). The intended consumer is the replication
// snapshot path (#184), which iterates under the GraphCache write lock
// where this constraint is trivially satisfied.
func (c *Cache[S, T]) Range(fn func(key S, value T, expiration time.Time) bool) {
	c.RangeAt(time.Now(), fn)
}

// RangeAt is Range with one caller-supplied liveness instant. Compound
// snapshots use it to classify every record at the same point in time and to
// keep primary data aligned with separately-retained causal metadata.
func (c *Cache[S, T]) RangeAt(now time.Time, fn func(key S, value T, expiration time.Time) bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for k, v := range c.cache {
		if !IsLiveAt(v.expiration, now) {
			continue
		}
		value, err := c.valueLocked(k, v)
		if err != nil || !fn(k, value, v.expiration) {
			return
		}
	}
}

// Flush evicts every entry whose TTL has passed. It returns the number of
// entries removed so callers (e.g. server-side TTL metrics) can record
// expiration counts without scanning the cache again. When an eviction
// callback is installed it is invoked once after c.mu has been released —
// the batch hook with the whole expired set, else the per-key hook once per
// key — so a layered cache cleans its side indexes in one pass (#738).
func (c *Cache[S, T]) Flush() int {
	return c.FlushAt(time.Now())
}

// FlushAt evicts entries at one logical instant across an entire GC pass.
func (c *Cache[S, T]) FlushAt(now time.Time) int {
	c.mu.Lock()
	one, many := c.snapshotHooks()
	if one != nil || many != nil {
		evicted := c.detachExpiredLocked(now, nil)
		c.mu.Unlock()
		c.fireEvicted(one, many, evicted)
		return len(evicted)
	}
	before := len(c.cache)
	maps.DeleteFunc(c.cache, func(_ S, v volatile[T]) bool {
		return !IsLiveAt(v.expiration, now)
	})
	removed := before - len(c.cache)
	c.mu.Unlock()
	return removed
}

// DetachExpiredAt removes the slots that have expired and returns their keys
// to the owner responsible for publishing the removal.
func (c *Cache[S, T]) DetachExpiredAt(now time.Time) []S {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.detachExpiredLocked(now, nil)
}

// DetachExpiredMatchingAt removes expired slots accepted by match. The
// predicate sees the original deadline and residency and must not reenter
// the cache.
func (c *Cache[S, T]) DetachExpiredMatchingAt(now time.Time, match func(S, time.Time, bool) bool) []S {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.detachExpiredLocked(now, match)
}

func (c *Cache[S, T]) detachExpiredLocked(now time.Time, match func(S, time.Time, bool) bool) []S {
	var removed []S
	for key, slot := range c.cache {
		if !IsLiveAt(slot.expiration, now) && (match == nil || match(key, slot.expiration, slot.cold)) {
			delete(c.cache, key)
			removed = append(removed, key)
		}
	}
	return removed
}

func (c *Cache[S, T]) Watch(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.Flush()
		case <-ctx.Done():
			return
		}
	}
}
