package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

// PrefixScanResult describes a successful prefix scan.
type PrefixScanResult uint8

const (
	// PrefixScanComplete means every matching row was visited.
	PrefixScanComplete PrefixScanResult = iota + 1
	// PrefixScanMore means the page was visited and a further live row exists.
	PrefixScanMore
	// PrefixScanStopped means the visitor requested an early exit.
	PrefixScanStopped
)

// ErrPrefixIndexDisabled means a prefix scan was requested without an index.
var ErrPrefixIndexDisabled = errors.New("graphcache: prefix index disabled")

// ScanByPrefix iterates every live vertex whose projected key starts with
// prefix, in lexicographic order, invoking fn for each one. fn may return
// false to stop the walk early; iteration also stops when ctx is
// cancelled. A completed walk returns PrefixScanComplete. A deliberate
// visitor stop returns PrefixScanStopped, and cancellation returns ctx.Err().
//
// Consistency: ScanByPrefix takes a point-in-time snapshot of the
// matching (projected, key, value) triples under c.mu.RLock and then
// releases the lock BEFORE invoking fn. As a result fn is free to call
// back into any GraphCache method (including writers) without deadlock,
// at the cost of possibly observing keys whose live state has since
// changed \u2014 the snapshot itself is consistent, but the cache may have
// moved on by the time fn runs. Callers that need to react to the live
// state should re-fetch via GetVertex inside fn.
//
// Releasing the lock before fn runs also avoids the
// sync.RWMutex-reentrancy hazard: a concurrent writer queued on c.mu
// would otherwise block any nested RLock from the visitor's goroutine
// (Go's RWMutex forbids recursive read-locking when a writer is
// waiting), which previously deadlocked callers whose fn touched the
// cache. See #202.
//
// If the prefix index has not been enabled (see EnablePrefixIndex),
// ScanByPrefix returns ErrPrefixIndexDisabled and invokes fn zero times.
//
// Vertices whose TTL has already expired but which have not yet been
// flushed are skipped at snapshot time \u2014 ScanByPrefix returns the same
// set of vertices a matching sequence of GetVertex calls under the
// snapshot lock would have returned.
//
// fn receives the string form of the key, the original typed key and its value.
func (c *GraphCache[S, T]) ScanByPrefix(ctx context.Context, prefix string, fn func(projected string, key S, value T) bool) (PrefixScanResult, error) {
	return c.ScanByPrefixPage(ctx, prefix, "", 0, false, fn)
}

// ScanByPrefixPage is the paged form of ScanByPrefix (#836): it visits only
// live vertices whose projected key starts with prefix AND sorts strictly
// after `after` (ascending) or strictly before it (descending, #898), and
// collects at most limit of them (limit <= 0 means unbounded, i.e. exactly
// ScanByPrefix). The radix walk SEEKS past `after` instead of re-walking and
// discarding everything before the cursor, and collection stops one row past
// the page boundary, so a resumed page costs O(depth + page) instead of
// O(everything matching prefix) in both time and buffered memory.
//
// desc selects the key order: false walks ascending (the historical default),
// true walks descending so a caller can read the newest N of a
// timestamp-ordered keyspace as one bounded page. In descending mode `after`
// is the previous page's last (smallest) key and the walk resumes strictly
// below it; an empty `after` starts from the high end of the prefix range.
//
// PrefixScanMore requires a matching row beyond the fully visited page.
// PrefixScanStopped takes precedence over continuation when fn returns false.
// Rows are collected under the read lock and fn runs after it is released.
func (c *GraphCache[S, T]) ScanByPrefixPage(ctx context.Context, prefix, after string, limit int, desc bool, fn func(projected string, key S, value T) bool) (PrefixScanResult, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	type entry struct {
		projected string
		key       S
		value     T
	}
	var snapshot []entry
	err := func() error {
		c.mu.RLock()
		defer c.mu.RUnlock()
		if c.prefixKeys == nil {
			return ErrPrefixIndexDisabled
		}
		// Collect (projected, key, value) under the read lock. We
		// cannot mutate the cache here \u2014 the visitor runs AFTER the
		// lock is released to avoid sync.RWMutex reentrancy deadlocks
		// (see method doc and #202).
		now := time.Now()
		collect := func(projected string) bool {
			if err := ctx.Err(); err != nil {
				return false
			}
			key := c.prefixKeys.decode(projected)
			value, ok := c.vertices.GetAt(key, now)
			if !ok {
				// TTL expired between radix insert and snapshot but
				// the async Flush has not run yet; consistent with
				// point-read semantics, treat as absent.
				return true
			}
			snapshot = append(snapshot, entry{projected: projected, key: key, value: value})
			// Collect one row PAST the page so `more` is answered by this
			// same walk; the sentinel row is never replayed to fn.
			return limit <= 0 || len(snapshot) <= limit
		}
		c.walkVertexPrefix(ctx, prefix, after, false, desc, false, collect)
		return c.StorageError()
	}()
	if err != nil {
		return 0, err
	}
	result := PrefixScanComplete
	if limit > 0 && len(snapshot) > limit {
		result = PrefixScanMore
		snapshot = snapshot[:limit]
	}
	for _, e := range snapshot {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !fn(e.projected, e.key, e.value) {
			result = PrefixScanStopped
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return result, nil
}

// CountByPrefix returns the number of LIVE vertices whose projected key starts
// with prefix. It walks the prefix index and counts only keys the vertex cache
// still resolves as live, so an entry that has expired but not yet been flushed
// is excluded — the count therefore equals len(ScanByPrefix(prefix)) and the
// number of live primary vertices matching prefix, independent of GC timing
// (#752). Returns 0 when the index has not been enabled.
func (c *GraphCache[S, T]) CountByPrefix(prefix string) int {
	return c.CountByPrefixContext(context.Background(), prefix)
}

// CountByPrefixContext counts only live keys in the request's QueryView.
func (c *GraphCache[S, T]) CountByPrefixContext(ctx context.Context, prefix string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.prefixKeys == nil {
		return 0
	}
	now := time.Now()
	count := 0
	c.walkVertexPrefix(ctx, prefix, "", true, false, false, func(projected string) bool {
		if ctx.Err() != nil {
			return false
		}
		if key := c.prefixKeys.decode(projected); c.vertices.HasAt(key, now) {
			count++
		}
		return true
	})
	return count
}

// DeleteByPrefix removes every vertex whose projected key starts with
// prefix and returns the number of vertices deleted. limit caps the
// number of deletions in a single call; pass 0 (or a negative value) to
// delete the entire matching set. When the index has not been enabled,
// DeleteByPrefix returns 0 without touching the cache.
//
// Deletion routes the whole matched set through a single vertices.DeleteMany,
// so the OnEvict / refcount / radix-removal chain runs once for the batch
// rather than once per key (#738). Edges incident to a deleted vertex are NOT
// removed eagerly here — they will be reclaimed by the next dangling-edge
// flush, matching the existing DeleteVertex contract.
func (c *GraphCache[S, T]) DeleteByPrefix(ctx context.Context, prefix string, limit int) int {
	return len(c.DeleteByPrefixKeys(ctx, prefix, limit))
}

// DeleteByPrefixKeys is the identity-returning sibling of DeleteByPrefix.
// It returns the exact bounded set committed under the cache lock so a
// replication origin can log identities rather than replaying a predicate
// that may match a wider set on a peer.
func (c *GraphCache[S, T]) DeleteByPrefixKeys(ctx context.Context, prefix string, limit int) []S {
	keys, _ := c.deleteByPrefixKeys(ctx, prefix, uint64(max(0, limit)), nil, false)
	return keys
}

// DeleteByPrefixKeysWithPreflight selects and admits the exact bounded victim
// set under one cache write lock. preflight may reject without changing graph
// or causal state, but must not call back into GraphCache while the lock is held.
func (c *GraphCache[S, T]) DeleteByPrefixKeysWithPreflight(ctx context.Context, prefix string, limit int, preflight func([]S) error) ([]S, error) {
	if preflight == nil {
		return nil, errors.New("prefix delete requires a preflight callback")
	}
	return c.deleteByPrefixKeys(ctx, prefix, uint64(max(0, limit)), preflight, false)
}

func (c *GraphCache[S, T]) deleteByPrefixKeys(ctx context.Context, prefix string, limit uint64, preflight func([]S) error, stored bool) ([]S, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prefixKeys == nil {
		if preflight != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	var victims []S
	var before map[S]storedVertexBefore
	var storedPlan storedPrefixDeletePlan[S]
	useStorage := c.storedPrefixDeleteEnabledLocked(stored)
	if useStorage {
		var err error
		storedPlan, err = c.storedPrefixDeleteVictimsLocked(ctx, prefix, limit, nil)
		if err != nil {
			return nil, err
		}
		victims = storedPlan.keys
	} else {
		victims = c.cachedPrefixDeleteVictimsLocked(ctx, prefix, limit)
		if err := c.StorageError(); err != nil {
			return nil, err
		}
		var err error
		before, err = c.appliedVertexPreimagesLocked(ctx, victims)
		if err != nil {
			return nil, err
		}
	}
	if err := checkVertexPrefixDelete(ctx, victims, preflight); err != nil {
		return nil, err
	}
	if c.searchIndex != nil && len(victims) > 0 {
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
	}
	var plan *storedPrefixDeletePlan[S]
	if useStorage {
		plan = &storedPlan
	}
	c.applyFloorFreePrefixDeleteLocked(victims, before, plan)
	return victims, nil
}

func checkVertexPrefixDelete[S comparable](ctx context.Context, victims []S, preflight func([]S) error) error {
	if preflight == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(victims) != 0 {
		if err := preflight(victims); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) applyFloorFreePrefixDeleteLocked(victims []S, before map[S]storedVertexBefore, storedPlan *storedPrefixDeletePlan[S]) {
	c.deleteVerticesLocked(victims, false)
	// Prefix enumeration only discovers live identities; clear causal state
	// for those exact victims in no-tombstone mode. Barrier-only identities
	// are intentionally undiscoverable here and require exact Delete.
	for i, key := range victims {
		coldClock := before[key].coldClocked
		barrier := before[key].barrier.HLC
		if storedPlan != nil {
			coldClock = storedPlan.coldClocked[i]
			barrier = storedPlan.barriers[key]
		}
		c.applyVertexBarrierPreimageLocked(key, barrier)
		c.recordVertexHLCWithKnownClockLocked(key, hlc.Timestamp{}, coldClock)
		c.clearVertexCausalBarrierLocked(key)
		c.releaseVertexBarrierPreimageLocked()
	}
	c.rebuildIncompleteSearchLocked()
}

// Collect first because deleting the selected vertices takes the radix write lock.
func (c *GraphCache[S, T]) cachedPrefixDeleteVictimsLocked(ctx context.Context, prefix string, limit uint64) []S {
	now := time.Now()
	var victims []S
	c.walkVertexPrefix(ctx, prefix, "", true, false, false, func(projected string) bool {
		if ctx.Err() != nil || limit > 0 && uint64(len(victims)) >= limit {
			return false
		}
		if key := c.prefixKeys.decode(projected); c.vertices.HasAt(key, now) {
			victims = append(victims, key)
		}
		return true
	})
	return victims
}
