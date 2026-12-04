package authz

import (
	"sync"

	"github.com/anaregdesign/lantern/core/cache/lru"
)

const scopeCacheBytes = 8 << 20
const scopeCacheEntries = 256

// Separate fields avoid allocating concatenated UID-bearing keys on every
// query, and distinguish oriented Edge candidates from a data-action scope.
type scopeCacheKey struct {
	action Action
	setKey string
	edge   bool
}

// scopeCache belongs to one immutable compiled Role policy, not to identities
// or tokens. Both retained bytes and entries are bounded under membership
// churn. Active queries may safely retain an evicted immutable scope.
type scopeCache struct {
	mu     sync.Mutex
	values *lru.Cache[scopeCacheKey, *Scope]
}

func newScopeCache() *scopeCache {
	return &scopeCache{values: lru.New[scopeCacheKey, *Scope](scopeCacheEntries, scopeCacheBytes)}
}

func (c *scopeCache) get(key scopeCacheKey, build func() *Scope) *Scope {
	c.mu.Lock()
	defer c.mu.Unlock()
	if scope, ok := c.values.Get(key); ok {
		return scope
	}
	// Coalesce bounded compilation while holding only this derived-cache lock.
	// No Store/graph lock, network call, or I/O occurs inside build.
	scope := build()
	// A cached union owns the whole Range allocation, including spare capacity.
	bytes := uint64(160) + uint64(len(key.setKey)) + uint64(len(key.action)) + 32*uint64(cap(scope.ranges))
	for _, r := range scope.ranges {
		bytes += uint64(len(r.Lower)) + uint64(len(r.Upper))
	}
	c.values.Put(key, scope, bytes)
	return scope
}
