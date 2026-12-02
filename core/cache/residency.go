package cache

import (
	"iter"
	"time"
)

// ColdExpirationChange replaces the deadline of an existing cold slot.
type ColdExpirationChange[S comparable] struct {
	Key           S
	Before, After time.Time
}

// PrepareColdExpirationChanges verifies the exact resident preimages and
// returns a commit which changes only their deadlines. The owner must exclude
// cache mutations from preparation through commit and supply stable, unique
// changes. Discard the commit to abort.
func (c *Cache[S, T]) PrepareColdExpirationChanges(changes iter.Seq[ColdExpirationChange[S]]) (func(), bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for change := range changes {
		entry, found := c.cache[change.Key]
		if !found || !entry.cold || !entry.expiration.Equal(change.Before) {
			return nil, false
		}
	}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for change := range changes {
			entry := c.cache[change.Key]
			entry.expiration = change.After
			c.cache[change.Key] = entry
		}
	}, true
}

// SetValueLoader installs the store owner for nonresident payloads. Before
// returning an error the loader must fence its owning runtime. Use
// PeekWithExpirationChecked where the caller can propagate an I/O error.
func (c *Cache[S, T]) SetValueLoader(load func(S, time.Time) (T, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load = load
}

func (c *Cache[S, T]) valueLocked(key S, entry volatile[T]) (T, error) {
	if !entry.cold {
		return entry.value, nil
	}
	return c.load(key, entry.expiration)
}

// ReleaseValue releases only the payload. Membership, expiration and all
// eviction hooks remain unchanged. The store owner calls this after commit.
func (c *Cache[S, T]) ReleaseValue(key S) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[key]
	if !ok || e.cold || c.load == nil {
		return
	}
	var zero T
	e.value, e.cold = zero, true
	c.cache[key] = e
}

// ReleaseValues is the whole-generation counterpart used after an atomic
// switch. It never consults disk or invokes callbacks.
func (c *Cache[S, T]) ReleaseValues() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.load == nil {
		return
	}
	var zero T
	for key, e := range c.cache {
		e.value, e.cold = zero, true
		c.cache[key] = e
	}
}

// RangeResident visits physical slots, including elapsed slots, without
// loading cold payloads. The visitor borrows the read lock and must not
// reenter the cache.
func (c *Cache[S, T]) RangeResident(visit func(key S, value T, expiration time.Time, cold bool) bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for key, entry := range c.cache {
		if !visit(key, entry.value, entry.expiration, entry.cold) {
			return
		}
	}
}

// RangeResidentAt visits live slots at now without calling the value loader.
// A cold slot supplies the zero value. Like RangeAt, the visitor owns a
// borrowed read lock and must not reenter the cache.
func (c *Cache[S, T]) RangeResidentAt(now time.Time, visit func(key S, value T, expiration time.Time, cold bool) bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for key, entry := range c.cache {
		if IsLiveAt(entry.expiration, now) && !visit(key, entry.value, entry.expiration, entry.cold) {
			return
		}
	}
}

// PeekResident reports physical presence and payload residency separately.
// A present cold row can be omitted from a batch that didn't change it.
func (c *Cache[S, T]) PeekResident(key S) (value T, expiry time.Time, present, cold bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.cache[key]
	return e.value, e.expiration, ok, e.cold
}

// WithResidentRead lends one stable residency cut without calling the value
// loader. The callback must not reenter the Cache or retain the lookup.
func (c *Cache[S, T]) WithResidentRead(read func(lookup func(key S) (value T, expiration time.Time, present, cold bool)) error) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return read(func(key S) (T, time.Time, bool, bool) {
		e, present := c.cache[key]
		return e.value, e.expiration, present, e.cold
	})
}

// PeekWithExpirationChecked returns storage errors independently of absence.
func (c *Cache[S, T]) PeekWithExpirationChecked(key S) (value T, expiry time.Time, present bool, err error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.cache[key]
	if !ok {
		return value, time.Time{}, false, nil
	}
	value, err = c.valueLocked(key, e)
	return value, e.expiration, true, err
}
