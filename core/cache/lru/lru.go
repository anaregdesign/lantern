// Package lru provides count- and byte-bounded eviction of optional values.
package lru

// Stats reports logical charges and events for one cache instance.
type Stats struct {
	Entries       int
	Bytes         uint64
	Hits          uint64
	Misses        uint64
	Evictions     uint64
	Invalidations uint64
	Rejected      uint64
}

// Cache retains entries in least-recently-used order. The caller owns the
// cost, validity and immutability of its entries. Returned values may remain
// reachable after eviction, so account separately for active borrowers.
//
// Cache is not safe for concurrent use. Synchronize access with the same
// lock that protects the consumer's cache bookkeeping. The zero value bypasses
// caching. A Cache must not be copied after first use.
type Cache[K comparable, V any] struct {
	entries    map[K]*entry[K, V]
	newest     *entry[K, V]
	oldest     *entry[K, V]
	maxEntries int
	maxBytes   uint64
	stats      Stats
}

type entry[K comparable, V any] struct {
	key   K
	value V
	cost  uint64
	newer *entry[K, V]
	older *entry[K, V]
}

// New creates an empty cache with the given limits. A nonpositive entry
// limit or a zero byte limit disables storage. Costs should include key and value storage and account
// for entry bookkeeping.
func New[K comparable, V any](maxEntries int, maxBytes uint64) *Cache[K, V] {
	return &Cache[K, V]{maxEntries: maxEntries, maxBytes: maxBytes}
}

// Get marks a retained value as most recently used.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	n := c.entries[key]
	if n == nil {
		c.stats.Misses++
		var zero V
		return zero, false
	}
	c.stats.Hits++
	if n != c.newest {
		c.unlink(n)
		c.push(n)
	}
	return n.value, true
}

// Peek reads an entry without updating its recency or hit counters. It is
// useful for validating an entry before accepting and recording its use.
func (c *Cache[K, V]) Peek(key K) (V, bool) {
	if n := c.entries[key]; n != nil {
		return n.value, true
	}
	var zero V
	return zero, false
}

// Put replaces the value for key and reports whether the replacement fits.
// An inadmissible replacement invalidates the previous value for the same key
// while leaving unrelated entries in place.
func (c *Cache[K, V]) Put(key K, value V, cost uint64) bool {
	if c.maxEntries <= 0 || c.maxBytes == 0 || cost > c.maxBytes {
		c.Delete(key)
		c.stats.Rejected++
		return false
	}
	n := c.entries[key]
	if n != nil {
		c.remove(n)
	} else {
		n = &entry[K, V]{}
	}
	for len(c.entries) >= c.maxEntries || c.stats.Bytes > c.maxBytes-cost {
		c.remove(c.oldest)
		c.stats.Evictions++
	}
	n.key, n.value, n.cost = key, value, cost
	if c.entries == nil {
		c.entries = make(map[K]*entry[K, V])
	}
	c.entries[key] = n
	c.stats.Bytes += cost
	c.push(n)
	return true
}

// Delete invalidates key and reports whether it was retained.
func (c *Cache[K, V]) Delete(key K) bool {
	n := c.entries[key]
	if n == nil {
		return false
	}
	c.remove(n)
	c.stats.Invalidations++
	return true
}

// DeleteIf invalidates each entry that matches the predicate. The predicate
// must leave the cache unchanged.
func (c *Cache[K, V]) DeleteIf(match func(K, V) bool) {
	for n := c.oldest; n != nil; {
		next := n.newer
		if match(n.key, n.value) {
			c.remove(n)
			c.stats.Invalidations++
		}
		n = next
	}
}

// Stats returns the current logical charge and cumulative cache events.
func (c *Cache[K, V]) Stats() Stats {
	stats := c.stats
	stats.Entries = len(c.entries)
	return stats
}

func (c *Cache[K, V]) push(n *entry[K, V]) {
	n.newer, n.older = nil, c.newest
	if c.newest == nil {
		c.oldest = n
	} else {
		c.newest.newer = n
	}
	c.newest = n
}

func (c *Cache[K, V]) unlink(n *entry[K, V]) {
	if n.newer == nil {
		c.newest = n.older
	} else {
		n.newer.older = n.older
	}
	if n.older == nil {
		c.oldest = n.newer
	} else {
		n.older.newer = n.newer
	}
	n.newer, n.older = nil, nil
}

func (c *Cache[K, V]) remove(n *entry[K, V]) {
	c.unlink(n)
	delete(c.entries, n.key)
	c.stats.Bytes -= n.cost
}
