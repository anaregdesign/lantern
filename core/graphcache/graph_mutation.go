package graphcache

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

const (
	GraphMutationMaxItems        = 64
	GraphMutationMaxBucketRows   = 4096
	GraphMutationMaxScratchBytes = 8 << 20
	graphMutationLifetime        = time.Second
	graphMutationLockBudget      = 25 * time.Millisecond
)

var (
	ErrGraphMutationShape  = errors.New("graphcache: invalid mixed graph mutation")
	ErrGraphMutationBudget = errors.New("graphcache: mixed graph mutation budget exhausted")
)

// GraphMutationResult separates the two typed results. Edge indexes are local
// to Edges; the public protocol adds the Vertex item count to those indexes.
type GraphMutationResult struct {
	Vertices VertexPutStageResult
	Edges    []EdgeAddOutcome
}

// GraphMutationTransaction owns one graph visibility cut. Commit only releases
// locks; Abort restores Edge effects before the union Vertex/dictionary journal.
// The caller must not reenter the cache until this transaction is closed.
type GraphMutationTransaction[S comparable, T any] struct {
	mixed  *stagedGraphMutation[S, T]
	vertex *VertexPutTransaction[S, T]
	edge   *stagedEdgeAdd[S, T]
	stagedMutationLifecycle
}

type stagedGraphMutation[S comparable, T any] struct {
	ctx          context.Context
	deadline     time.Time
	lockedAt     time.Time
	attempts     int
	stored       bool
	edges        []EdgeItem[S]
	edgeStage    *stagedEdgeAdd[S, T]
	scratchBytes uint64
}

// BeginGraphMutation stages unconditional Puts followed by explicit-ID Adds.
// Every Add requires live endpoints in the final planned Vertex view, and can
// never create or extend endpoints. Both families must be nonempty.
// ownedPayloadBytes reserves the caller's immutable input, result/envelope and
// encoding scratch in the same fixed budget before graph preparation begins.
func (c *GraphCache[S, T]) BeginGraphMutation(ctx context.Context, vertices []VertexItem[S, T], edges []EdgeItem[S], ts hlc.Timestamp, ownedPayloadBytes uint64, admission *WriteAdmission) (*GraphMutationTransaction[S, T], error) {
	return c.beginGraphMutation(ctx, vertices, edges, ts, true, false, ownedPayloadBytes, admission)
}

// BeginReplicatedGraphMutation stages trusted origin effects using receiver
// conflict rules. Empty projections are valid. Origin endpoint admission is not
// repeated, and delayed contributions never revive an endpoint.
// ownedPayloadBytes has the same meaning as on BeginGraphMutation.
func (c *GraphCache[S, T]) BeginReplicatedGraphMutation(ctx context.Context, vertices []VertexItem[S, T], edges []EdgeItem[S], ts hlc.Timestamp, ownedPayloadBytes uint64) (*GraphMutationTransaction[S, T], error) {
	return c.beginGraphMutation(ctx, vertices, edges, ts, false, false, ownedPayloadBytes, nil)
}

// BeginStoredGraphMutation stages a mixed local mutation from the committed
// storage cut. The caller owns that cut until the transaction publishes.
func (c *GraphCache[S, T]) BeginStoredGraphMutation(ctx context.Context, vertices []VertexItem[S, T], edges []EdgeItem[S], ts hlc.Timestamp, ownedPayloadBytes uint64, admission *WriteAdmission) (*GraphMutationTransaction[S, T], error) {
	return c.beginGraphMutation(ctx, vertices, edges, ts, true, true, ownedPayloadBytes, admission)
}

// BeginStoredReplicatedGraphMutation stages trusted origin effects from the
// same committed cut without repeating the origin's endpoint admission.
func (c *GraphCache[S, T]) BeginStoredReplicatedGraphMutation(ctx context.Context, vertices []VertexItem[S, T], edges []EdgeItem[S], ts hlc.Timestamp, ownedPayloadBytes uint64) (*GraphMutationTransaction[S, T], error) {
	return c.beginGraphMutation(ctx, vertices, edges, ts, false, true, ownedPayloadBytes, nil)
}

func (c *GraphCache[S, T]) beginGraphMutation(ctx context.Context, vertices []VertexItem[S, T], edges []EdgeItem[S], ts hlc.Timestamp, local, stored bool, ownedPayloadBytes uint64, admission *WriteAdmission) (*GraphMutationTransaction[S, T], error) {
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ownedPayloadBytes > GraphMutationMaxScratchBytes {
		return nil, ErrGraphMutationBudget
	}
	if len(vertices)+len(edges) > GraphMutationMaxItems || (local && (len(vertices) == 0 || len(edges) == 0)) {
		return nil, ErrGraphMutationShape
	}
	seen := make(map[S]bool, len(vertices))
	for _, vertex := range vertices {
		if seen[vertex.Key] {
			return nil, ErrGraphMutationShape
		}
		seen[vertex.Key] = true
	}
	ids := make(map[ContribID]bool, len(edges))
	for _, edge := range edges {
		if edge.ContribID.IsZero() || ids[edge.ContribID] || math.IsNaN(float64(edge.Weight)) || math.IsInf(float64(edge.Weight), 0) {
			return nil, ErrGraphMutationShape
		}
		ids[edge.ContribID] = true
	}
	mixed := &stagedGraphMutation[S, T]{ctx: ctx, deadline: started.Add(graphMutationLifetime), stored: stored, scratchBytes: ownedPayloadBytes}
	if err := mixed.reserveScratch(uint64(len(edges)) * 256); err != nil {
		return nil, err
	}
	mixed.edges = append([]EdgeItem[S](nil), edges...)
	for i := range mixed.edges {
		mixed.edges[i].NoEndpointCreation = true
	}
	vertex, err := c.beginVertexPut(ctx, vertices, ts, false, local, vertexPreimageCommitted, mixed, admission)
	if err != nil {
		return nil, err
	}
	return &GraphMutationTransaction[S, T]{vertex: vertex, edge: mixed.edgeStage, mixed: mixed}, nil
}

func (m *stagedGraphMutation[S, T]) unionKeys(vertices []VertexItem[S, T]) []S {
	keys := make([]S, 0, len(vertices)+2*len(m.edges))
	for _, item := range vertices {
		keys = append(keys, item.Key)
	}
	for _, item := range m.edges {
		keys = append(keys, item.Tail, item.Head)
	}
	return uniqueVertexKeys(keys)
}

// The Vertex preimages and first Edge bucket plan must witness one graph
// generation at one committed revision. The caller releases this pin.
func (m *stagedGraphMutation[S, T]) readStoredPreimagesLocked(c *GraphCache[S, T], vertices []VertexItem[S, T]) (*graphstore.ReadView, map[S]storedVertexBefore, error) {
	if !c.supportsStagedVertexTerminalLocked() || c.storage.hasDetachedReset.Load() || !c.storage.sourceOrderVerified.Load() {
		return nil, nil, ErrStoredVertexPutPreimage
	}
	if c.hasPendingVertexAbsencesLocked() {
		return nil, nil, ErrStoredVertexAbsencePending
	}
	if err := c.StorageError(); err != nil {
		return nil, nil, err
	}
	keys := m.unionKeys(vertices)
	// The request's item cap also bounds the header proofs and the writer
	// recheck to these unique keys. Receipt preparation never copies their
	// retained payloads into the detached mutation workspace.
	if err := m.reserveScratch(uint64(len(keys)) * 128); err != nil {
		return nil, nil, err
	}
	if c.usesSettledUnprojectedEdgeHeadersLocked() {
		// Keep protected header ownership stable while acquiring the pin
		// and capturing the exact pending incidence for affected endpoints.
		incidence := &c.storage.pendingProtectedIncidence
		incidence.mu.RLock()
		defer incidence.mu.RUnlock()
	}
	cut, err := c.storage.read()
	if err != nil {
		return nil, nil, c.storage.fence(err)
	}
	before, err := c.exactVertexPreimagesWithOmissionLocked(m.ctx, cut, keys, vertexOmissionReceiptMixed, m.reserveScratch)
	if err == nil && before == nil {
		err = ErrStoredVertexPutPreimage
	}
	if err != nil && !errors.Is(err, ErrStoredVertexPutPreimage) && !errors.Is(err, ErrStoredVertexAbsencePending) && !errors.Is(err, ErrGraphMutationBudget) {
		err = c.onlineStorageError(m.ctx, err)
	}
	return cut, before, err
}

func (m *stagedGraphMutation[S, T]) checkPreparation() error {
	m.lockedAt = time.Time{}
	m.attempts++
	// The first acquisition may request initial analysis. Two further
	// acquisitions tolerate replacement/configuration changes, without spinning.
	if m.attempts > 4 {
		return ErrGraphMutationBudget
	}
	return m.checkBudget()
}

func (m *stagedGraphMutation[S, T]) checkBudget() error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	if now.After(m.deadline) || (!m.lockedAt.IsZero() && now.Sub(m.lockedAt) > graphMutationLockBudget) {
		return ErrGraphMutationBudget
	}
	return nil
}

func (m *stagedGraphMutation[S, T]) prepareLocked(c *GraphCache[S, T], vertices []VertexItem[S, T], applied []int, outcomes []PutOutcome, vertex *stagedVertexMutation[S, T], ts hlc.Timestamp, local bool, cut *graphstore.ReadView, before map[S]storedVertexBefore) (err error) {
	if err := m.checkBudget(); err != nil {
		return err
	}
	if local {
		borrowed := cut != nil
		cut, err = m.validateEndpointsLocked(c, vertices, applied, outcomes, vertex.applicationTime, cut, before)
		if cut != nil && !borrowed {
			defer func() {
				if closeErr := cut.Close(); closeErr != nil {
					err = errors.Join(err, c.storage.fence(closeErr))
				}
			}()
		}
		if err != nil {
			return err
		}
	}
	rows, err := m.countRetainedSourcesLocked(c, cut)
	if err != nil {
		return err
	}
	// Accepted and rejected contributions can each clone the same bucket;
	// accepted append growth may retain an additional backing array. Include
	// those copies and input rows before entering the shared Edge planner.
	if err := m.reserveScratch(uint64(rows+len(m.edges)) * 512); err != nil {
		return err
	}
	edges := &stagedEdgeAdd[S, T]{cache: c, vertex: vertex}
	if c.storage != nil && len(m.edges) != 0 {
		var checkedVertices map[S]storedVertexBefore
		if m.stored {
			checkedVertices = before // readStoredPreimagesLocked verified these on cut.
		}
		if err := edges.planStoredEdgeAppend(m.ctx, m.edges, ts, vertex.applicationTime, nil, cut, checkedVertices, false); err != nil {
			return err
		}
		if m.stored {
			if edges.storedAppend == nil {
				return ErrStoredVertexPutPreimage
			}
			// An applied Vertex owns its final slot. A peer's terminal Put
			// can leave a retained dangling Source, so the first bucket may
			// promote only untouched committed endpoints.
			for _, i := range applied {
				delete(edges.storedAppend.endpointPromotions, vertices[i].Key)
			}
		}
	}
	if edges.storedAppend == nil {
		edges.floorReads = EdgeAppendsPreservingCausalFloors[S]()
		err := c.prepareAddCausalReadsLocked(m.ctx, m.edges, &edges.floorReads)
		if err == nil {
			edges.plans, edges.results, err = c.planStagedEdgeAddLocked(m.edges, ts, vertex.applicationTime, &edges.floorReads)
		}
		if err != nil {
			return err
		}
	}
	// Edge buckets can allocate dictionary references for untouched endpoints.
	// Capture the full union before either family mutates that shared storage.
	keys := m.unionKeys(vertices)
	if m.stored {
		// Slot membership and incidence belonged to the same pin before
		// either family applied. Hold its bounded proof until the writer.
		vertex.bindCheckedVertexPreimages(keys, before, cut.Lineage())
	}
	vertex.dict.capture(c.dict, keys, len(keys))
	m.edgeStage = edges
	return m.checkBudget()
}

// Count retained Sources before the planner can fold or clone a bucket.
// Stored calls own the exact physical cut even when a bucket has no descriptor.
func (m *stagedGraphMutation[S, T]) countRetainedSourcesLocked(c *GraphCache[S, T], cut *graphstore.ReadView) (int, error) {
	if len(m.edges) == 0 {
		return 0, nil
	}
	ctx := m.ctx
	if m.stored {
		var cancel context.CancelFunc
		deadline := m.deadline
		if locked := m.lockedAt.Add(graphMutationLockBudget); !m.lockedAt.IsZero() && locked.Before(deadline) {
			deadline = locked
		}
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	seen := make(map[EdgeKey[S]]struct{}, len(m.edges))
	rows := 0
	for _, edge := range m.edges {
		key := EdgeKey[S]{Tail: edge.Tail, Head: edge.Head}
		if _, counted := seen[key]; counted {
			continue
		}
		seen[key] = struct{}{}
		if m.stored {
			limit := GraphMutationMaxBucketRows - rows + 1
			count, err := c.storage.rows.CountEdgeSourcesUpTo(ctx, cut.Rows(), graphstore.EdgeKey[S](key), limit)
			if budgetErr := m.checkBudget(); budgetErr != nil {
				return 0, budgetErr
			}
			if err != nil {
				return 0, c.onlineStorageError(ctx, err)
			}
			rows += count
		} else if bucket := c.edges.bucket(key.Tail, key.Head); bucket != nil {
			bucket.mu.Lock()
			if bucket.cold {
				rows += bucket.fold.Count
			} else {
				rows += len(bucket.values)
			}
			bucket.mu.Unlock()
		}
		if rows > GraphMutationMaxBucketRows {
			return 0, ErrGraphMutationBudget
		}
	}
	return rows, nil
}

// Mixed Add admits endpoints from the final applied Vertex view. Borrow one
// cut for all untouched cold endpoints and the subsequent stored Edge plan.
// The caller closes any returned cut, including on error.
func (m *stagedGraphMutation[S, T]) validateEndpointsLocked(c *GraphCache[S, T], vertices []VertexItem[S, T], applied []int, outcomes []PutOutcome, now time.Time, cut *graphstore.ReadView, before map[S]storedVertexBefore) (*graphstore.ReadView, error) {
	liveByKey := make(map[S]bool, len(applied))
	for _, i := range applied {
		liveByKey[vertices[i].Key] = outcomes[i] == PutOutcomeAppliedAndLive
	}
	for _, edge := range m.edges {
		if err := m.checkBudget(); err != nil {
			return cut, err
		}
		for _, key := range [...]S{edge.Tail, edge.Head} {
			live, known := liveByKey[key]
			if !known && m.stored {
				row := before[key]
				live = row.present && cache.IsLiveAt(row.meta.Expiration, now)
				liveByKey[key], known = live, true
			}
			if !known {
				slot := c.appliedVertexSlotLocked(key)
				switch slot.kind {
				case appliedVertexWarm:
					live = cache.IsLiveAt(slot.expiration, now)
				case appliedVertexCold:
					if cut == nil {
						if err := c.StorageError(); err != nil {
							return nil, err
						}
						var err error
						cut, err = c.storage.read()
						if err != nil {
							return nil, c.storage.fence(err)
						}
					}
					meta, err := c.storage.readColdVertexMetadata(cut, key, slot.expiration)
					if err != nil {
						return cut, err
					}
					live = cache.IsLiveAt(meta.Expiration, now)
				}
				liveByKey[key] = live
			}
			if !live {
				return cut, ErrEdgeEndpointNotLive
			}
		}
	}
	return cut, nil
}

func (tx *GraphMutationTransaction[S, T]) Result() GraphMutationResult {
	return GraphMutationResult{Vertices: tx.vertex.Result(), Edges: tx.edge.outcomes()}
}

func (tx *GraphMutationTransaction[S, T]) Commit() {
	if tx == nil || tx.closed {
		panic("graphcache: graph mutation committed after close")
	}
	tx.edge.floorReads = AppliedEdgeRemovals[S]{}
	tx.commit(tx.vertex.Commit)
}

func (tx *GraphMutationTransaction[S, T]) Abort() {
	if tx == nil || tx.closed {
		return
	}
	tx.closed = true
	tx.edge.floorReads = AppliedEdgeRemovals[S]{}
	tx.edge.rollbackEdgesLocked()
	tx.vertex.Abort()
}

// CheckBeforeWAL enforces the mixed deadline immediately before durable publication.
func (tx *GraphMutationTransaction[S, T]) CheckBeforeWAL() error { return tx.mixed.checkBudget() }
