package graphcache

import (
	"context"
	"errors"
	"iter"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// ErrStoredEdgePrefixOrder indicates that an applied prefix Delete needs a
// certified candidate order before it can own any of the selected Edges.
var ErrStoredEdgePrefixOrder = errors.New("graphcache: Edge prefix Delete requires a certified candidate order")

// ScanEdgesByPrefix iterates every live edge whose tail projected key
// starts with tailPrefix AND whose head projected key starts with
// headPrefix, in ascending (tail, head) order, invoking fn for each one.
// Either prefix may be empty to disable the corresponding filter (both
// empty scans every edge).
//
// fn may return false to stop the walk early; iteration also stops when
// ctx is cancelled. The boolean return is fn's last verdict — true means
// the caller exhausted the matching set without asking to stop.
//
// Implementation: the walk reuses the vertex-side prefix index for the
// tail dimension. Every edge endpoint is auto-created as a vertex on
// insert (see AddEdgeWithExpiration / PutEdgeWithExpiration), so the
// radix already covers all live tails. For each matching tail the head
// dimension is served by a per-tail head radix (Issue #167) when
// available — see scanTailHeadsFast — or falls back to the v1
// materialise-and-sort path (scanTailHeadsFallback) when the head index
// is disabled. The two paths emit identical (tailProj, headProj) sets
// for any given graph state.
//
// Locking contract mirrors ScanByPrefix (#742): the matching edge rows are
// collected into a point-in-time snapshot under c.mu.RLock, the lock is
// released, and only THEN is fn invoked per row. Because fn runs after the
// lock is dropped, a slow visitor no longer starves writers for the whole
// scan, and fn MAY call back into GraphCache (including write methods)
// without risking sync.RWMutex reentrancy. The tradeoff is that fn observes
// a consistent snapshot taken at collection time, not necessarily the latest
// state after the lock was released, and an unbounded scan buffers one row
// per matching edge — callers that need to bound memory should scope the
// scan with prefixes or page at the service layer.
//
// Returns false when the prefix index is not enabled, when ctx is cancelled,
// or when fn requested an early stop; true on a clean exhaustion of the
// matching set.
func (c *GraphCache[S, T]) ScanEdgesByPrefix(
	ctx context.Context,
	tailPrefix, headPrefix string,
	fn func(tailProjected string, tail S, headProjected string, head S, weight float32, expiration time.Time) bool,
) bool {
	_, ok := c.ScanEdgesByPrefixPage(ctx, tailPrefix, headPrefix, "", "", 0, fn)
	return ok
}

// ScanEdgesByPrefixPage is the paged form of ScanEdgesByPrefix (#836): it
// resumes strictly after the (afterTail, afterHead) pair — seeking the tail
// radix to afterTail (inclusive, because that tail's remaining heads may
// still qualify) and, WITHIN the resume tail only, seeking heads strictly
// past afterHead — and buffers at most limit rows plus one sentinel
// (limit <= 0 means unbounded, i.e. exactly ScanEdgesByPrefix). A resumed
// page therefore costs O(depth + page) instead of O(every matching edge),
// and per-call buffering is bounded by the page size instead of the whole
// matching set.
//
// more reports whether at least one further matching edge exists past the
// returned page; ok mirrors ScanEdgesByPrefix (false on disabled index, ctx
// cancellation, or fn early-stop). Locking/consistency semantics are
// unchanged: rows are collected under one c.mu.RLock, fn runs off-lock.
func (c *GraphCache[S, T]) ScanEdgesByPrefixPage(
	ctx context.Context,
	tailPrefix, headPrefix, afterTail, afterHead string,
	limit int,
	fn func(tailProjected string, tail S, headProjected string, head S, weight float32, expiration time.Time) bool,
) (more, ok bool) {
	snapshot, enabled, collected := c.collectEdgeScanRows(ctx, tailPrefix, headPrefix, afterTail, afterHead, limit)
	if !enabled {
		return false, false
	}
	// Collection was interrupted by ctx cancellation; report the walk as
	// incomplete even if some rows were buffered.
	if !collected {
		return false, false
	}
	if limit > 0 && len(snapshot) > limit {
		more = true
		snapshot = snapshot[:limit]
	}
	for i := range snapshot {
		if err := ctx.Err(); err != nil {
			return more, false
		}
		r := &snapshot[i]
		if !fn(r.tailProj, r.tail, r.headProj, r.head, r.weight, r.expiration) {
			return more, false
		}
	}
	return more, true
}

// edgeScanRow is one matched (tail, head) edge captured during the locked
// collection phase of ScanEdgesByPrefix so the visitor can run after the read
// lock is released (#742).
type edgeScanRow[S comparable] struct {
	tailProj   string
	tail       S
	headProj   string
	head       S
	weight     float32
	expiration time.Time
}

// collectEdgeScanRows gathers matching edges into a snapshot under a single
// c.mu.RLock, reusing the same fast/fallback head walk as the live scan.
// enabled is false when the prefix index is disabled (the caller maps this
// to a false return); collected is false when ctx was cancelled mid-walk.
// The visitor is NOT called here — collection appends rows (stopping one
// row past limit when limit > 0, so the caller can answer `more`), and
// fn early-stop is honoured later during replay, matching ScanByPrefix.
//
// The (afterTail, afterHead) resume point (#836) seeks the tail walk to
// afterTail INCLUSIVE — the cursor tail's remaining heads may still qualify
// — and applies afterHead as a strictly-greater head bound on that one
// resume tail only; every later tail walks its full matching head set.
func (c *GraphCache[S, T]) collectEdgeScanRows(
	ctx context.Context,
	tailPrefix, headPrefix, afterTail, afterHead string,
	limit int,
) (snapshot []edgeScanRow[S], enabled, collected bool) {
	c.lockGraphRead()
	defer c.unlockGraphRead()
	return c.collectEdgeScanRowsLocked(ctx, tailPrefix, headPrefix, afterTail, afterHead, limit)
}

// collectEdgeScanRowsLocked is the lock-agnostic body of collectEdgeScanRows:
// it assumes the caller already holds c.mu (RLock for the scan path,
// full Lock for DeleteEdgesByPrefix, which collects victims and deletes them
// under one exclusive lock). It never takes c.mu itself.
func (c *GraphCache[S, T]) collectEdgeScanRowsLocked(
	ctx context.Context,
	tailPrefix, headPrefix, afterTail, afterHead string,
	limit int,
) (snapshot []edgeScanRow[S], enabled, collected bool) {
	if c.prefixKeys == nil {
		return nil, false, false
	}
	now := time.Now()
	collected = true
	full := func() bool { return limit > 0 && len(snapshot) > limit }
	collect := func(tailProj string, tail S, headProj string, head S, weight float32, expiration time.Time) bool {
		snapshot = append(snapshot, edgeScanRow[S]{
			tailProj:   tailProj,
			tail:       tail,
			headProj:   headProj,
			head:       head,
			weight:     weight,
			expiration: expiration,
		})
		return !full()
	}
	tailWalk := func(visit func(string) bool) {
		c.walkVertexPrefix(ctx, tailPrefix, afterTail, true, false, true, visit)
	}
	tailWalk(func(tailProj string) bool {
		if err := ctx.Err(); err != nil {
			collected = false
			return false
		}
		if full() {
			return false
		}
		tail := c.prefixKeys.decode(tailProj)
		if !c.vertices.HasAt(tail, now) {
			return true
		}
		headAfter := ""
		if tailProj == afterTail {
			headAfter = afterHead
		}
		if c.storagePrefixOrder && c.storage != nil {
			return c.walkStoredTailHeads(ctx, tail, tailProj, headPrefix, headAfter, now, collect)
		}
		heads, ok := c.edges.headsOf(tail)
		if !ok || heads.count() == 0 {
			return true
		}
		if c.headByTail != nil {
			c.scanTailHeadsFastView(ctx, tail, tailProj, headPrefix, headAfter, heads, now, collect)
		} else {
			c.scanTailHeadsFallbackView(ctx, tail, tailProj, headPrefix, headAfter, heads, now, collect)
		}
		return !full()
	})
	return snapshot, true, collected
}

// scanTailHeadsFastView emits matching (tail, head) pairs for one tail using
// the per-tail head radix. It walks only the head_prefix subtree of the
// radix instead of materialising every head bucket — the asymptotic win
// for "1 tail with millions of heads, head_prefix matches a small slice"
// workloads (Issue #167). Returns false to abort the outer walk.
func (c *GraphCache[S, T]) scanTailHeadsFastView(
	ctx context.Context,
	tail S,
	tailProj string,
	headPrefix, headAfter string,
	heads edgeHeadSet,
	now time.Time,
	fn func(tailProjected string, tail S, headProjected string, head S, weight float32, expiration time.Time) bool,
) bool {
	tailID, ok := c.edges.dict.lookup(tail)
	if !ok {
		return c.scanTailHeadsFallbackView(ctx, tail, tailProj, headPrefix, headAfter, heads, now, fn)
	}
	hi, ok := c.headByTail[tailID]
	if !ok || hi == nil {
		// No per-tail index yet (or out of sync). Fall back to the safe
		// path so we never silently under-report.
		return c.scanTailHeadsFallbackView(ctx, tail, tailProj, headPrefix, headAfter, heads, now, fn)
	}
	keepGoing := true
	hi.walkPrefixView(ctx, headPrefix, headAfter, func(headProj string, headID vertexID) bool {
		if view := queryViewFromContext(ctx); view != nil && !view.Edge(tailProj, headProj) {
			return true
		}
		w := heads.get(headID)
		if w == nil {
			// Index/edge drift: skip rather than crash. This window is
			// bounded by c.mu (we hold RLock) so in practice it should
			// not happen, but defensive coding is cheap here.
			return true
		}
		head, ok := c.edges.resolveID(headID)
		if !ok {
			return true
		}
		sum, latest, nonZero := w.snapshotAt(now, c.edges.edgeReader(tail, head).load)
		if !nonZero {
			return true
		}
		// Referential closure (#750): hide an edge whose tail or head vertex
		// is no longer live, even if the dangling-edge GC sweep has not yet
		// reclaimed it.
		if !c.vertices.HasAt(head, now) {
			return true
		}
		if !fn(tailProj, tail, headProj, head, sum, latest) {
			keepGoing = false
			return false
		}
		return true
	})
	return keepGoing
}

// scanTailHeadsFallbackView orders matching heads when a radix index is unavailable.
func (c *GraphCache[S, T]) scanTailHeadsFallbackView(
	ctx context.Context,
	tail S,
	tailProj string,
	headPrefix, headAfter string,
	heads edgeHeadSet,
	now time.Time,
	fn func(tailProjected string, tail S, headProjected string, head S, weight float32, expiration time.Time) bool,
) bool {
	type headEntry struct {
		proj string
		head S
		w    *weight
	}
	entries := make([]headEntry, 0, heads.count())
	for headID, w := range heads.all {
		head, ok := c.edges.resolveID(headID)
		if !ok {
			continue
		}
		proj := c.prefixKeys.encode(head)
		if view := queryViewFromContext(ctx); view != nil && !view.Edge(tailProj, proj) {
			continue
		}
		if headPrefix != "" && !strings.HasPrefix(proj, headPrefix) {
			continue
		}
		// Resume-tail head bound (#836): only heads strictly past the
		// cursor's last emitted head qualify.
		if headAfter != "" && proj <= headAfter {
			continue
		}
		entries = append(entries, headEntry{proj: proj, head: head, w: w})
	}
	if len(entries) == 0 {
		return true
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].proj < entries[j].proj })
	for _, e := range entries {
		sum, latest, nonZero := e.w.snapshotAt(now, c.edges.edgeReader(tail, e.head).load)
		if !nonZero {
			continue
		}
		// Referential closure (#750): hide an edge whose tail or head vertex
		// is no longer live, even if the dangling-edge GC sweep has not yet
		// reclaimed it.
		if !c.vertices.HasAt(e.head, now) {
			continue
		}
		if !fn(tailProj, tail, e.proj, e.head, sum, latest) {
			return false
		}
	}
	return true
}

// DeleteEdgesByPrefix removes every live edge whose tail projected key starts
// with tailPrefix AND whose head projected key starts with headPrefix, up to
// limit edges (limit <= 0 means unbounded), and returns the number of edges
// actually deleted.
//
// The matching (tail, head) pairs are collected into a snapshot and deleted
// under a single c.mu.Lock, so concurrent readers observe either the pre- or
// post-batch state. Victims are gathered BEFORE any deletion so the walk never
// mutates the structures it is iterating — the same collect-then-delete
// discipline DeleteByPrefix uses on the vertex side.
//
// The core method imposes no "at least one prefix non-empty" rule: both empty
// deletes every edge up to limit, which direct core callers may legitimately
// want. The service layer rejects the whole-graph wipe before calling in.
func (c *GraphCache[S, T]) DeleteEdgesByPrefix(ctx context.Context, tailPrefix, headPrefix string, limit int) int {
	return len(c.DeleteEdgesByPrefixKeys(ctx, tailPrefix, headPrefix, limit))
}

// DeleteEdgesByPrefixKeys is the identity-returning sibling of
// DeleteEdgesByPrefix. The returned set is collected and committed under one
// cache lock so replication can preserve the origin's exact bounded scope.
func (c *GraphCache[S, T]) DeleteEdgesByPrefixKeys(ctx context.Context, tailPrefix, headPrefix string, limit int) []EdgeKey[S] {
	keys, _ := c.deleteEdgesByPrefixKeys(ctx, tailPrefix, headPrefix, limit, nil, nil)
	return keys
}

// DeleteEdgesByPrefixKeysWithPreflight admits the exact bounded edge set
// before mutation under one cache lock. preflight must not call back into
// GraphCache and may reject without changing graph or causal state.
func (c *GraphCache[S, T]) DeleteEdgesByPrefixKeysWithPreflight(ctx context.Context, tailPrefix, headPrefix string, limit int, preflight func([]EdgeKey[S]) error) ([]EdgeKey[S], error) {
	if preflight == nil {
		return nil, errors.New("edge prefix delete requires a preflight callback")
	}
	return c.deleteEdgesByPrefixKeys(ctx, tailPrefix, headPrefix, limit, preflight, nil)
}

// ErrStoredEdgePrefixPreimage reports an applied prefix whose ordered candidates
// or Edge row owners cannot be proved before the pending publication settles.
var ErrStoredEdgePrefixPreimage = errors.New("graphcache: Edge prefix Delete needs a verified applied cut")

// DeleteEdgesByPrefixCapturingRemovals gives the GraphOnly applied prefix
// Delete an exact row owner. A zero deadline selects floor-free deletion.
// The serving caller retains the owner and accepted keys through WAL repair.
func (c *GraphCache[S, T]) DeleteEdgesByPrefixCapturingRemovals(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time, preflight func([]EdgeKey[S]) error) ([]EdgeKey[S], AppliedEdgeRemovals[S], error) {
	if preflight == nil || limit <= 0 {
		return nil, AppliedEdgeRemovals[S]{}, errors.New("owned edge prefix Delete requires preflight and a positive limit")
	}
	removals := EdgeWritesWithoutRemovals[S]()
	removals.floorOwner = &edgeFloorPublication{}
	if !expiration.IsZero() {
		keys, err := c.deleteEdgesByPrefixHLC(ctx, tailPrefix, headPrefix, limit, ts, expiration, true, preflight, &removals)
		return keys, removals, err
	}
	keys, err := c.deleteEdgesByPrefixKeys(ctx, tailPrefix, headPrefix, limit, preflight, &removals)
	return keys, removals, err
}

func (c *GraphCache[S, T]) deleteEdgesByPrefixKeys(ctx context.Context, tailPrefix, headPrefix string, limit int, preflight func([]EdgeKey[S]) error, removals *AppliedEdgeRemovals[S]) ([]EdgeKey[S], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage != nil && c.storage.unprojectedEdgeCount != 0 {
		return nil, ErrStoredEdgePrefixPreimage
	}
	if removals == nil && c.edgeBarrierProjectionOmittedLocked() {
		return nil, ErrStoredEdgePrefixOrder
	}
	if removals != nil && !c.readsCertifiedServingEdgeFloorsLocked() {
		return nil, graphstore.ErrGenerationChanged
	}
	victims, enabled, collected := c.collectEdgeScanRowsLocked(ctx, tailPrefix, headPrefix, "", "", limit)
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if !enabled || !collected {
		if preflight != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if limit > 0 && len(victims) > limit {
		victims = victims[:limit]
	}
	keys := make([]EdgeKey[S], 0, len(victims))
	for i := range victims {
		keys = append(keys, EdgeKey[S]{Tail: victims[i].tail, Head: victims[i].head})
	}
	if preflight != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(keys) > 0 {
			if err := preflight(keys); err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if removals != nil {
		if _, _, err := c.deleteEdgesLocked(ctx, keys, false, removals); err != nil {
			if errors.Is(err, errStoredEdgeAddNeedsOwner) {
				return nil, ErrStoredEdgePrefixPreimage
			}
			return nil, err
		}
		return keys, nil
	}
	for _, key := range keys {
		c.deleteEdgeLocked(key.Tail, key.Head)
		c.clearEdgeCausalBarrierLocked(key.Tail, key.Head)
	}
	return keys, nil
}

// DeleteEdgesByPrefixHLC is the tombstone-aware sibling of DeleteEdgesByPrefix
// used by the LOCAL write path when replication is enabled: every matching
// edge receives a tombstone stamped at ts/expiration so a late-replayed Add
// from a peer is resolved by last-writer-wins rather than silently
// resurrecting the edge (mirrors DeleteEdgesHLC / DeleteByPrefixHLC). Returns
// the number of edges actually deleted, matching DeleteEdgesByPrefix, and any
// ctx error observed mid-collection.
func (c *GraphCache[S, T]) DeleteEdgesByPrefixHLC(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time) (int, error) {
	keys, err := c.deleteEdgesByPrefixHLC(ctx, tailPrefix, headPrefix, limit, ts, expiration, false, nil, nil)
	return len(keys), err
}

// DeleteEdgesByPrefixHLCChecked is the locally-originated sibling of
// DeleteEdgesByPrefixHLC. It rejects a causal budget overflow before removing
// any matched edge.
func (c *GraphCache[S, T]) DeleteEdgesByPrefixHLCChecked(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time) (int, error) {
	keys, err := c.DeleteEdgesByPrefixHLCCheckedKeys(ctx, tailPrefix, headPrefix, limit, ts, expiration)
	return len(keys), err
}

// DeleteEdgesByPrefixHLCCheckedKeys returns the exact edge identities committed
// by the local prefix mutation. Replication origins log this bounded set as an
// exact DeleteEdges operation so peers cannot widen the delete beyond the
// origin's limit or causal-metadata admission decision.
func (c *GraphCache[S, T]) DeleteEdgesByPrefixHLCCheckedKeys(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time) ([]EdgeKey[S], error) {
	return c.deleteEdgesByPrefixHLC(ctx, tailPrefix, headPrefix, limit, ts, expiration, true, nil, nil)
}

// DeleteEdgesByPrefixHLCCheckedKeysWithPreflight checks causal capacity, then
// preflights the exact causally accepted edges before applying them under the
// same cache lock. preflight must not call back into GraphCache.
func (c *GraphCache[S, T]) DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time, preflight func([]EdgeKey[S]) error) ([]EdgeKey[S], error) {
	if preflight == nil {
		return nil, errors.New("HLC edge prefix delete requires a preflight callback")
	}
	return c.deleteEdgesByPrefixHLC(ctx, tailPrefix, headPrefix, limit, ts, expiration, true, preflight, nil)
}

// UsesUnprojectedEdgePrefixCandidates reports whether the caller's already
// selected live candidates need a stored Delete instead of an applied bucket
// edit. The publication owner must keep that candidate cut stable.
func (c *GraphCache[S, T]) UsesUnprojectedEdgePrefixCandidates(candidates []EdgeKey[S]) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hasUnprojectedEdgePrefixCandidateLocked(candidates)
}

func (c *GraphCache[S, T]) hasUnprojectedEdgePrefixCandidateLocked(candidates []EdgeKey[S]) bool {
	return c.storage != nil && c.storage.unprojectedEdgeCount != 0 &&
		slices.ContainsFunc(candidates, func(key EdgeKey[S]) bool {
			return c.edges.bucket(key.Tail, key.Head) == nil
		})
}

// PrepareStoredEdgePrefixDelete stages the proven bounded prefix candidates
// against their selected headers. wholeBucket preserves the applied causal
// prefix transition, which removes even newer Sources from accepted Edges.
func (c *GraphCache[S, T]) PrepareStoredEdgePrefixDelete(
	ctx context.Context, candidates []EdgeKey[S], ts hlc.Timestamp, expiration time.Time, wholeBucket bool,
) (*EdgeDeleteTransaction[S, T], error) {
	mode := storedEdgeDelete
	if wholeBucket {
		mode = storedCausalPrefixDelete
	}
	tx, err := c.prepareEdgeDelete(ctx, candidates, ts, expiration, true, mode, nil)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) {
		return nil, ErrStoredEdgePrefixPreimage
	}
	return tx, err
}

type storedEdgePrefixSelection[S comparable] struct {
	limit uint32
	scan  func(*graphstore.ReadView, time.Time) iter.Seq2[graphstore.FoldedEdge[S], error]
	admit func(EdgeKey[S]) error
	keys  []EdgeKey[S]
}

// PrepareAdmittedStoredEdgePrefixDelete selects and stages a clean prefix
// Delete on one pinned cut at one application time. scan supplies distinct,
// ordered live candidates within the admitted scope. admit runs before keeping
// an accepted key. Neither callback may call back into GraphCache. An empty
// selection returns no transaction.
func (c *GraphCache[S, T]) PrepareAdmittedStoredEdgePrefixDelete(
	ctx context.Context, limit uint32, ts hlc.Timestamp, expiration time.Time,
	scan func(*graphstore.ReadView, time.Time) iter.Seq2[graphstore.FoldedEdge[S], error],
	admit func(EdgeKey[S]) error,
) ([]EdgeKey[S], *EdgeDeleteTransaction[S, T], error) {
	if limit == 0 || scan == nil || admit == nil {
		return nil, nil, errors.New("graphcache: admitted Edge prefix Delete requires a limit, scan and admission")
	}
	prefix := storedEdgePrefixSelection[S]{limit: limit, scan: scan, admit: admit}
	tx, err := c.prepareEdgeDelete(ctx, nil, ts, expiration, true, storedEdgeDelete, &prefix)
	if errors.Is(err, errStoredEdgeAddNeedsOwner) {
		err = ErrStoredEdgePrefixPreimage
	}
	if err != nil {
		return nil, nil, err
	}
	return prefix.keys, tx, nil
}

func (s *stagedEdgeDelete[S, T]) selectStoredEdgePrefixKeys(
	ctx context.Context, view *graphstore.ReadView, now time.Time, prefix *storedEdgePrefixSelection[S],
) ([]EdgeKey[S], error) {
	var selected []EdgeKey[S]
	var candidates uint32
	for edge, err := range prefix.scan(view, now) {
		if err != nil {
			return nil, err
		}
		candidates++
		key := EdgeKey[S](edge.Key)
		_, accepted, err := s.storedDeletePreimage(ctx, view, key, now)
		if err != nil {
			return nil, s.storedDeletePlanError(ctx, err)
		}
		if accepted {
			if err := prefix.admit(key); err != nil {
				return nil, err
			}
			selected = append(selected, key)
		}
		if candidates == prefix.limit {
			break
		}
	}
	return selected, ctx.Err()
}

func (c *GraphCache[S, T]) deleteEdgesByPrefixHLC(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time, strict bool, preflight func([]EdgeKey[S]) error, removals *AppliedEdgeRemovals[S]) ([]EdgeKey[S], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage != nil && c.storage.unprojectedEdgeCount != 0 {
		return nil, ErrStoredEdgePrefixPreimage
	}
	if removals == nil && c.edgeBarrierProjectionOmittedLocked() {
		return nil, ErrStoredEdgePrefixOrder
	}
	if removals != nil && c.storage != nil && c.storage.omitsPermanentConnectedVertices &&
		c.vertexCountLocked() > c.vertices.Count() {
		// The resident scan can skip an earlier omitted endpoint. Without
		// an exact candidate cut the caller cannot use the later victims.
		return nil, ErrStoredEdgePrefixPreimage
	}
	victims, enabled, collected := c.collectEdgeScanRowsLocked(ctx, tailPrefix, headPrefix, "", "", limit)
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if !enabled {
		if preflight != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if !collected {
		return nil, ctx.Err()
	}
	if limit > 0 && len(victims) > limit {
		victims = victims[:limit]
	}
	candidates := make([]EdgeKey[S], len(victims))
	for i, victim := range victims {
		candidates[i] = EdgeKey[S]{Tail: victim.tail, Head: victim.head}
	}
	return c.applyCausalEdgePrefixDeleteLocked(ctx, candidates, ts, expiration, strict, preflight, removals)
}

func (c *GraphCache[S, T]) applyCausalEdgePrefixDeleteLocked(ctx context.Context, candidates []EdgeKey[S], ts hlc.Timestamp, expiration time.Time, strict bool, preflight func([]EdgeKey[S]) error, removals *AppliedEdgeRemovals[S]) ([]EdgeKey[S], error) {
	if removals != nil {
		if !c.readsCertifiedServingEdgeFloorsLocked() {
			return nil, graphstore.ErrGenerationChanged
		}
		if err := c.prepareAppliedEdgeCausalEditsLocked(ctx, candidates, removals); err != nil {
			if errors.Is(err, errStoredEdgeAddNeedsOwner) {
				return nil, ErrStoredEdgePrefixPreimage
			}
			return nil, err
		}
		if len(removals.causal) != len(candidates) {
			return nil, errors.New("owned Edge prefix candidates must be unique")
		}
	}
	keys := candidates[:0]
	now := c.applicationTime()
	for _, key := range candidates {
		state := c.edgeAdmissionStateLocked(key, removals)
		if removals != nil && !state.hasWatermark {
			return nil, ErrStoredEdgePrefixPreimage
		}
		if state.transition(deleteWrite, ts, now) == installDelete {
			keys = append(keys, key)
		}
	}
	if strict && ts != (hlc.Timestamp{}) {
		if err := c.checkEdgeCausalCapacityOnCutLocked(keys, removals); err != nil {
			return nil, err
		}
	}
	if preflight != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(keys) > 0 {
			if err := preflight(keys); err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	for _, key := range keys {
		if removals != nil {
			before, _ := removals.settledPreimage(key)
			if c.removeEdgeBucketLocked(key.Tail, key.Head) != nil {
				removals.record(key)
			}
			// Applied prefix Delete historically erases the entire accepted
			// bucket, including newer Sources. Point Delete can retain them.
			after := before.afterDelete(nil, ts, expiration)
			c.applyEdgeCausalOverlayLocked(key, edgeCausalOverlay{before: before, after: after})
			c.recordAppliedEdgeCausalEditLocked(key, removals, after)
			continue
		}
		c.setEdgeTombstoneLocked(key.Tail, key.Head, ts, expiration)
		c.deleteEdgeLocked(key.Tail, key.Head)
		if barrier, ok := c.edgeCausalBarriers[key]; ok && !ts.Less(barrier) {
			c.clearEdgeCausalBarrierLocked(key.Tail, key.Head)
		}
	}
	if removals != nil {
		return keys, c.StorageError()
	}
	return keys, nil
}
