package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// DeleteByPrefixFromCommittedCut selects the exact bounded victims on the
// committed Tarp cut. The caller must hold the serving publication gate with
// no graph effects awaiting WAL repair. Only the declared storage key
// projection is eligible. Preflight and application share the graph lock.
func (c *GraphCache[S, T]) DeleteByPrefixFromCommittedCut(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time, preflight func([]S) error) ([]S, error) {
	if preflight == nil || limit == 0 {
		return nil, errors.New("graphcache: stored prefix delete requires preflight and a positive limit")
	}
	if expiration.IsZero() {
		return c.deleteByPrefixKeys(ctx, prefix, uint64(limit), preflight, true)
	}
	return c.deleteByPrefixHLC(ctx, prefix, limit, ts, expiration, true, preflight, true)
}

// BeginStoredVertexPrefixDelete stages exact bounded victims from a clean
// serving cut. The caller commits the stage only with its durable relay
// publication. visit runs before reading an encoded key, admit before
// retaining a victim, and preflight on the complete selection.
func (c *GraphCache[S, T]) BeginStoredVertexPrefixDelete(
	ctx context.Context, prefix string, limit uint32, stamp hlc.Timestamp, expiration time.Time, visit func(int) error, admit func(S) error, preflight func([]S) error,
) ([]S, *VertexDeleteTransaction[S, T], error) {
	return c.beginStoredVertexPrefixDelete(ctx, prefix, limit, stamp, expiration, visit, admit, preflight, vertexPrefixStageOptions{})
}

// BeginGraphOnlyVertexPrefixDelete stages the exact authorized victims of a
// clean GraphOnly publication, including omitted connected Vertices. The caller
// keeps the publication gate and may retain the original stage on a definite
// WAL refusal.
func (c *GraphCache[S, T]) BeginGraphOnlyVertexPrefixDelete(
	ctx context.Context, prefix string, limit uint32, stamp hlc.Timestamp, expiration time.Time, visit func(int) error, admit func(S) error, preflight func([]S) error,
) ([]S, *VertexDeleteTransaction[S, T], error) {
	return c.beginStoredVertexPrefixDelete(ctx, prefix, limit, stamp, expiration, visit, admit, preflight, vertexPrefixStageOptions{graphOnly: true, exactIncidence: true})
}

// BeginGraphOnlyVertexPrefixDeleteOverPending selects ordered victims after the
// publisher proves pending effects cannot add or reorder admitted Vertices.
// Exact pending absences are masked. Connected victims require exactIncidence.
func (c *GraphCache[S, T]) BeginGraphOnlyVertexPrefixDeleteOverPending(
	ctx context.Context, prefix string, limit uint32, stamp hlc.Timestamp, expiration time.Time, visit func(int) error, admit func(S) error, preflight func([]S) error, exactIncidence bool,
) ([]S, *VertexDeleteTransaction[S, T], error) {
	return c.beginStoredVertexPrefixDelete(ctx, prefix, limit, stamp, expiration, visit, admit, preflight,
		vertexPrefixStageOptions{graphOnly: true, overPending: true, exactIncidence: exactIncidence})
}

type vertexPrefixStageOptions struct {
	graphOnly      bool
	overPending    bool
	exactIncidence bool
}

func (c *GraphCache[S, T]) beginStoredVertexPrefixDelete(
	ctx context.Context, prefix string, limit uint32, stamp hlc.Timestamp, expiration time.Time,
	visit func(int) error, admit func(S) error, preflight func([]S) error, options vertexPrefixStageOptions,
) ([]S, *VertexDeleteTransaction[S, T], error) {
	if c.publicationGate == nil || preflight == nil || limit == 0 {
		return nil, nil, errors.New("graphcache: staged prefix Delete requires publication, preflight and a positive limit")
	}
	c.mu.Lock()
	c.publicationGate.Lock()
	c.searchCommitMu.Lock()
	release := true
	defer func() {
		if release {
			c.unlockStagedVertexBegin()
		}
	}()
	if !c.storedPrefixDeleteEnabledLocked(true) || c.prefixKeys == nil ||
		!c.supportsStagedVertexTerminalLocked() || !options.overPending && c.hasPendingVertexAbsencesLocked() {
		return nil, nil, ErrStoredVertexAbsencePending
	}
	if err := c.StorageError(); err != nil {
		return nil, nil, err
	}
	var causal *hlc.Timestamp
	if !expiration.IsZero() {
		if stamp == (hlc.Timestamp{}) {
			return nil, nil, errors.New("graphcache: staged causal prefix Delete requires an HLC")
		}
		causal = &stamp
	}
	now := c.applicationTime()
	omission := vertexOmissionIsolated
	if options.graphOnly && options.exactIncidence {
		omission = vertexOmissionPermanentConnected
	} else if c.storage.receiptVertexHeaders && c.usesSettledUnprojectedEdgeHeadersLocked() {
		omission = vertexOmissionReceiptTopology
	}
	plan, owner, err := c.prepareOwnedPrefixDeleteLocked(ctx, prefix, limit, now, causal, visit, admit, preflight, omission, options.graphOnly)
	if err != nil || len(plan.keys) == 0 {
		return nil, nil, err
	}
	if owner == nil {
		return nil, nil, ErrStoredVertexAbsencePending
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	before := make(map[S]storedVertexBefore, len(plan.keys))
	for _, key := range plan.keys {
		if checked, ok := plan.checkedOmissions[key]; ok {
			before[key] = checked
			continue
		}
		row := owner.before[key].preimage
		_, _, resident, _ := c.vertices.PeekResident(key)
		row.omitted = !resident
		before[key] = row
	}
	stage, err := c.prepareStagedVertexMutationLocked(plan.keys, nil, nil, now, before)
	if err != nil {
		return nil, nil, err
	}
	if options.graphOnly {
		// The writer rechecks the ordered scan's selected primary identities
		// and any incidence used to admit an omitted connected victim.
		stage.checkedVertexLineage = owner.lineage
		stage.checkedVertexBefore = make(map[S]storedVertexWriterPreimage, len(owner.before))
		for key, row := range owner.before {
			degree, checked := plan.checkedDegrees[key]
			stage.checkedVertexBefore[key] = storedVertexWriterPreimage{row: row, degree: degree, checkDegree: checked}
		}
	} else {
		stage.bindCheckedVertexPreimages(stage.keys, before, owner.lineage)
	}
	outcomes, indexes := c.planExactVertexDeleteLocked(plan.keys, stamp, before, causal == nil, now)
	if len(indexes) != len(plan.keys) {
		return nil, nil, graphstore.ErrInvalidRow
	}
	var terminal *storedVertexTerminalPreimage
	if causal == nil {
		if err := stage.applyStoredAbsenceLocked(owner); err != nil {
			return nil, nil, err
		}
	} else {
		if options.graphOnly {
			terminal = stage.storedTerminalPreimage(plan.cut, before, graphstore.Floor{HLC: stamp, Expiration: expiration})
			if terminal == nil {
				return nil, nil, ErrStoredVertexPutPreimage
			}
		}
		stage.applyDeleteLocked(plan.keys, indexes, stamp, expiration, before)
	}
	release = false
	return plan.keys, &VertexDeleteTransaction[S, T]{stage: stage, result: outcomes, terminal: terminal}, nil
}

// TryOwnedPrefixDelete applies the selected prefix victims and
// transfers their exact row removals to one WAL owner. The serving caller
// holds the GraphOnly publication gate and certifies that pending writers
// either cannot edit the admitted prefix or own exact Vertex absences.
// The caller retains the owner on rejection.
// A declined call has no effects and can use the ordinary prefix route.
func (c *GraphCache[S, T]) TryOwnedPrefixDelete(
	ctx context.Context, prefix string, limit uint32, stamp hlc.Timestamp, expiration time.Time, preflight func([]S) error,
) ([]S, *StoredVertexAbsence[S, T], bool, error) {
	return c.tryOwnedPrefixDelete(ctx, prefix, limit, stamp, expiration, preflight, vertexOmissionIsolated)
}

// TryGraphOnlyPrefixDelete can acquire connected preimages under the serving
// publication gate. The publisher excludes pending writes that change the
// selection or incidence. The original exact owner handles retry.
func (c *GraphCache[S, T]) TryGraphOnlyPrefixDelete(
	ctx context.Context, prefix string, limit uint32, stamp hlc.Timestamp, expiration time.Time, preflight func([]S) error,
) ([]S, *StoredVertexAbsence[S, T], bool, error) {
	return c.tryOwnedPrefixDelete(ctx, prefix, limit, stamp, expiration, preflight, vertexOmissionPermanentConnected)
}

func (c *GraphCache[S, T]) tryOwnedPrefixDelete(
	ctx context.Context, prefix string, limit uint32, stamp hlc.Timestamp, expiration time.Time, preflight func([]S) error, omission vertexOmissionScope,
) ([]S, *StoredVertexAbsence[S, T], bool, error) {
	if preflight == nil || limit == 0 {
		return nil, nil, false, errors.New("graphcache: stored prefix delete requires preflight and a positive limit")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.storedPrefixDeleteEnabledLocked(true) || c.prefixKeys == nil || c.searchIndex != nil ||
		c.storage.expectedGeneration != 0 || c.storage.recoveryExpired || !c.storage.readsSettledVertexBarriers() {
		return nil, nil, false, nil
	}
	var causal *hlc.Timestamp
	if !expiration.IsZero() {
		if stamp == (hlc.Timestamp{}) || !c.readsSettledVertexTombstones() {
			return nil, nil, false, nil
		}
		causal = &stamp
	}
	if err := c.StorageError(); err != nil {
		return nil, nil, true, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, true, err
	}
	plan, owner, err := c.prepareOwnedPrefixDeleteLocked(ctx, prefix, limit, time.Now(), causal, nil, nil, preflight, omission, false)
	if err != nil {
		return nil, nil, true, err
	}
	if owner == nil {
		// An empty selection succeeds without opening a WAL owner.
		return nil, nil, len(plan.keys) == 0, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, true, err
	}
	if causal != nil {
		owner.terminal = tombstoneEntry{ts: stamp, expiration: expiration}
	}
	if err := owner.registerLocked(); err != nil {
		return nil, nil, true, err
	}
	// The resident Delete updates its own count. The original bounded
	// owner also holds the omitted physical victims.
	c.storage.vertexCount -= plan.omittedCount
	if causal != nil {
		c.applyCausalPrefixDeleteLocked(plan.keys, stamp, expiration, nil, &plan)
	} else {
		c.applyFloorFreePrefixDeleteLocked(plan.keys, nil, &plan)
	}
	return plan.keys, owner, true, nil
}

func (c *GraphCache[S, T]) prepareOwnedPrefixDeleteLocked(
	ctx context.Context, prefix string, limit uint32, now time.Time, causal *hlc.Timestamp,
	visit func(int) error, admit func(S) error, preflight func([]S) error, omission vertexOmissionScope, stageGraphOnly bool,
) (_ storedPrefixDeletePlan[S], _ *StoredVertexAbsence[S, T], err error) {
	settledGraphOnly := !c.storage.receiptVertexHeaders && c.usesSettledUnprojectedEdgeHeadersLocked()
	if omission == vertexOmissionReceiptTopology || settledGraphOnly {
		incidence := &c.storage.pendingProtectedIncidence
		incidence.mu.RLock()
		defer incidence.mu.RUnlock()
	}
	view, err := c.storage.read()
	if err != nil {
		return storedPrefixDeletePlan[S]{}, nil, c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, c.storage.fence(closeErr))
		}
	}()
	appliedMask := func(key S) (bool, error) {
		return c.ownedPrefixDeleteMaskLocked(ctx, view, key)
	}
	// Keep admission refusals distinct from failures reading the selected cut.
	var admissionErr error
	var checkVisit func(int) error
	if visit != nil {
		checkVisit = func(width int) error {
			admissionErr = visit(width)
			return admissionErr
		}
	}
	var checkAdmission func(S) error
	if admit != nil {
		checkAdmission = func(key S) error {
			admissionErr = admit(key)
			return admissionErr
		}
	}
	plan, err := c.storedPrefixDeleteVictimsOnCutLocked(ctx, view, prefix, uint64(limit), causal, now, appliedMask, checkVisit, checkAdmission)
	if err != nil {
		if admissionErr != nil || errors.Is(err, ErrStoredVertexAbsencePending) {
			return plan, nil, err
		}
		return plan, nil, c.onlineStorageError(ctx, err)
	}
	var omitted map[S]int
	for i, key := range plan.keys {
		_, _, present, cold := c.vertices.PeekResident(key)
		if cold {
			continue
		}
		if present || !c.storage.omitsPermanentIsolatedVertices {
			// A warm or independently changed projection cannot transfer
			// custody through this checked owner.
			return plan, nil, nil
		}
		if omitted == nil {
			omitted = make(map[S]int)
		}
		omitted[key] = i
	}
	if len(omitted) != 0 && (len(plan.keys) > c.storage.vertexCount || len(omitted) > c.storage.vertexCount-c.vertices.Count()) {
		return plan, nil, c.storage.fence(graphstore.ErrInvalidRow)
	}
	if causal != nil {
		if err := c.checkVertexCausalIdentityGrowthLocked(plan.newIdentities); err != nil {
			return plan, nil, err
		}
	}
	if err := checkVertexPrefixDelete(ctx, plan.keys, preflight); err != nil || len(plan.keys) == 0 {
		return plan, nil, err
	}
	if stageGraphOnly {
		plan.cut = vertexCutOf(view)
		if len(omitted) != 0 {
			plan.checkedDegrees = make(map[S]graphstore.TopologyDegree, len(omitted))
		}
	}
	if omission == vertexOmissionReceiptTopology && len(omitted) != 0 {
		plan.checkedOmissions = make(map[S]storedVertexBefore, len(omitted))
	}
	matches := func(key S, before storedVertexBefore) error {
		if !before.present || !cache.IsLiveAt(before.meta.Expiration, now) || before.barrier.HLC != plan.barriers[key] ||
			causal != nil && !equalStoredVertexFloor(before.tombstone, plan.tombstones[key]) ||
			c.readsSettledVertexTombstones() && !c.matchesSettledVertexTombstoneLocked(key, before.tombstone) {
			return graphstore.ErrInvalidRow
		}
		if i, absent := omitted[key]; absent {
			switch {
			case omission == vertexOmissionReceiptTopology:
				// Durable-only Edges can have no dictionary entry. Prove the
				// actual incidence and keep the header/degree for the writer.
				checked, err := c.readReceiptTopologyVertexPreimageLocked(ctx, view, key, before, true)
				if err != nil {
					return err
				}
				plan.checkedOmissions[key] = checked
			case settledGraphOnly && !before.meta.Expiration.IsZero():
				// The active topology has no dictionary witness for isolation.
				// The absence owner checked the primary on this pin. Only
				// the certified GraphOnly prefix may borrow the per-victim
				// proof that a detached Reset touches a different endpoint.
				allowDisjointDetached := omission == vertexOmissionPermanentConnected
				degree, err := c.settledFiniteVertexWriterDegreeLocked(ctx, view, key, allowDisjointDetached)
				if err != nil {
					return err
				}
				if degree != (graphstore.TopologyDegree{}) {
					if omission != vertexOmissionPermanentConnected {
						return ErrStoredVertexPutPreimage
					}
					if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); err != nil {
						return err
					}
				}
				if stageGraphOnly {
					plan.checkedDegrees[key] = degree
				}
			case !c.canOmitVertexDescriptorLocked(key, before.meta.Expiration, c.storage.omitsFiniteIsolatedVertices):
				if !c.isGraphOnlyPermanentConnectedVertexLocked(key, before.meta.Expiration) {
					return graphstore.ErrInvalidRow
				}
				if omission != vertexOmissionPermanentConnected || !c.canProveCleanConnectedVertexLocked() {
					return ErrStoredVertexPutPreimage
				}
				// The exact absence owner already checked the full primary
				// against this metadata on the same pin.
				if err := c.checkConnectedVertexReadLocked(ctx, view, key); err != nil {
					return err
				}
				if stageGraphOnly {
					degree, err := c.committedEndpointIncidenceLocked(ctx, view, key)
					if err != nil {
						return err
					}
					plan.checkedDegrees[key] = degree
				}
			}
			plan.coldClocked[i] = before.meta.HLC != (hlc.Timestamp{})
		}
		return nil
	}
	var isOmitted func(S) bool
	if len(omitted) != 0 {
		isOmitted = func(key S) bool {
			_, found := omitted[key]
			return found
		}
	}
	owner, err := c.prepareStoredVertexAbsenceOnCutLocked(ctx, view, plan.keys, matches, isOmitted)
	if err != nil {
		if errors.Is(err, ErrStoredVertexPutPreimage) {
			return plan, nil, err
		}
		return plan, nil, c.onlineStorageError(ctx, err)
	}
	plan.omittedCount = len(omitted)
	return plan, owner, nil
}

// StoredEdgePrefixEndpointAbsent reports exact applied Vertex absences on
// the caller's selected Graph cut. The serving publisher certifies that
// its pending writers cannot introduce or reorder an admitted Edge.
func (c *GraphCache[S, T]) StoredEdgePrefixEndpointAbsent(ctx context.Context, view *graphstore.ReadView, key S) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.storage == nil {
		return false, graphstore.ErrGenerationChanged
	}
	if err := c.storage.checkReadView(view); err != nil {
		return false, err
	}
	masked, err := c.ownedPrefixDeleteMaskLocked(ctx, view, key)
	if err != nil && !errors.Is(err, ErrStoredVertexAbsencePending) {
		return false, c.onlineStorageError(ctx, err)
	}
	return masked, err
}

func (c *GraphCache[S, T]) ownedPrefixDeleteMaskLocked(ctx context.Context, view *graphstore.ReadView, key S) (bool, error) {
	if owner := c.pendingVertexAbsenceLocked(key); owner != nil {
		before, found := owner.before[key]
		if !found || !owner.matchesCut(view) {
			return false, graphstore.ErrGenerationChanged
		}
		return true, owner.checkPinnedRow(ctx, view, key, before)
	}
	_, barrierChanged := c.vertexBarrierEdits[key]
	_, tombstoneChanged := c.vertexTombstoneEdits[key]
	if barrierChanged || tombstoneChanged {
		return false, ErrStoredVertexAbsencePending
	}
	return false, nil
}

func (c *GraphCache[S, T]) storedPrefixDeleteEnabledLocked(requested bool) bool {
	return requested && c.storage != nil && c.storagePrefixOrder
}

type storedPrefixDeletePlan[S comparable] struct {
	keys             []S
	coldClocked      []bool // Aligned with keys, in the disjoint range scan order.
	barriers         map[S]hlc.Timestamp
	tombstones       map[S]graphstore.Floor
	checkedOmissions map[S]storedVertexBefore
	checkedDegrees   map[S]graphstore.TopologyDegree
	cut              storedVertexCut
	newIdentities    int
	omittedCount     int
	hadCandidates    bool
}

// Scan only admitted metadata ranges, with one wall sample for TTL and
// tombstones. Count live candidates before HLC filtering, preserving the
// original prefix victim cap even when some are causally superseded.
func (c *GraphCache[S, T]) storedPrefixDeleteVictimsLocked(ctx context.Context, prefix string, limit uint64, ts *hlc.Timestamp) (storedPrefixDeletePlan[S], error) {
	if err := c.StorageError(); err != nil {
		return storedPrefixDeletePlan[S]{}, err
	}
	now := time.Now()
	var plan storedPrefixDeletePlan[S]
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) (err error) {
		plan, err = c.storedPrefixDeleteVictimsOnCutLocked(ctx, view, prefix, limit, ts, now, nil, nil, nil)
		return err
	})
	if err != nil && err != ctx.Err() {
		return storedPrefixDeletePlan[S]{}, c.storage.fence(err)
	}
	return plan, ctx.Err()
}

func (c *GraphCache[S, T]) storedPrefixDeleteVictimsOnCutLocked(
	ctx context.Context, view *graphstore.ReadView, prefix string, limit uint64, ts *hlc.Timestamp, now time.Time,
	appliedMask func(S) (bool, error), visit func(int) error, admit func(S) error,
) (storedPrefixDeletePlan[S], error) {
	scope := queryViewFromContext(ctx)
	var plan storedPrefixDeletePlan[S]
	var candidates uint64
	for interval := range scope.Ranges(prefix, false, false) {
		if visit != nil {
			if err := visit(0); err != nil {
				return storedPrefixDeletePlan[S]{}, err
			}
		}
		for row, err := range c.storage.rows.LiveVertexKeyRangeWithReadAdmission(ctx, view.Rows(), interval.Lower, interval.Upper, nil, false, now, visit) {
			if err != nil {
				return storedPrefixDeletePlan[S]{}, err
			}
			if appliedMask != nil {
				masked, err := appliedMask(row.Key)
				if err != nil {
					return storedPrefixDeletePlan[S]{}, err
				}
				if masked {
					// An applied absence does not consume a victim slot.
					continue
				}
			}
			candidates++
			before := storedVertexBefore{
				meta:    graphstore.VertexMetadata{Expiration: row.Vertex.Expiration, HLC: row.Vertex.HLC},
				present: true,
			}
			accepted := true
			if ts != nil {
				before, err = c.storage.readVertexFloors(view.Snapshot, view.Generation, row.Key, before)
				if err != nil {
					return storedPrefixDeletePlan[S]{}, err
				}
				if c.readsSettledVertexTombstones() && !c.matchesSettledVertexTombstoneLocked(row.Key, before.tombstone) {
					return storedPrefixDeletePlan[S]{}, graphstore.ErrInvalidRow
				}
				accepted = before.causalState().transition(deleteWrite, *ts, now) == installDelete
			} else if c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0 {
				before.barrier, err = c.appliedVertexBarrierFromCutLocked(view, row.Key)
				if err != nil {
					return storedPrefixDeletePlan[S]{}, err
				}
			}
			if accepted {
				if admit != nil {
					if err := admit(row.Key); err != nil {
						return storedPrefixDeletePlan[S]{}, err
					}
				}
				coldClock := c.hasStoredVertexClockLocked(row.Key, before)
				plan.keys = append(plan.keys, row.Key)
				plan.coldClocked = append(plan.coldClocked, coldClock)
				if before.barrier.HLC != (hlc.Timestamp{}) && c.storage.readsSettledVertexBarriers() {
					if plan.barriers == nil {
						plan.barriers = make(map[S]hlc.Timestamp)
					}
					plan.barriers[row.Key] = before.barrier.HLC
				}
				if ts != nil {
					if c.readsSettledVertexTombstones() && before.tombstone.HLC != (hlc.Timestamp{}) {
						if plan.tombstones == nil {
							plan.tombstones = make(map[S]graphstore.Floor)
						}
						plan.tombstones[row.Key] = before.tombstone
					}
					hasIdentity := before.hasRetainedCausalState()
					if c.storage.recoveryExpired {
						// Physically elapsed D4 may have been normalized out
						// of the applied count during startup.
						hasIdentity = coldClock || before.barrier.HLC != (hlc.Timestamp{}) || c.vertexHasCausalStateLocked(row.Key)
					}
					if !hasIdentity {
						plan.newIdentities++
					}
				}
			}
			if candidates == limit {
				plan.hadCandidates = true
				return plan, nil
			}
		}
	}
	plan.hadCandidates = candidates != 0
	return plan, ctx.Err()
}

// EnableStorageKeyPrefixIndex enables prefix operations when the graphstore
// Rows encode the exact string key bytes in lexicographic order. A detached
// staging graph uses a radix until its generation is published.
func EnableStorageKeyPrefixIndex[S ~string, T any](c *GraphCache[S, T]) {
	EnablePrefixIndex(c)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storagePrefixOrder = true
}

// UsesStorageKeyPrefixIndex reports whether prefix operations use the ordered
// keys of a bound graphstore. RAM-only prefix indexes use their radix instead.
func (c *GraphCache[S, T]) UsesStorageKeyPrefixIndex() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.storage != nil && c.storagePrefixOrder
}

// Caller owns the fresh cache or its exclusive publication cut.
func (c *GraphCache[S, T]) releaseStorageIndexes() {
	// Public edge scans use the stored (tail, head) order. Internal scans
	// that operate on a staged bucket support sorting its current heads.
	c.headByTail = nil
	if c.storagePrefixOrder {
		c.prefixIndex = nil
	}
}

// walkVertexPrefix walks the configured projection, respecting each admitted
// interval before accessing a current row. Inclusive bounds are needed when
// resuming the tail of an edge cursor.
func (c *GraphCache[S, T]) walkVertexPrefix(ctx context.Context, prefix, after string, inclusive, reverse, edges bool, visit func(string) bool) {
	if c.prefixIndex != nil {
		walkVisiblePrefix(ctx, c.prefixIndex, prefix, after, inclusive, reverse, edges, visit)
		return
	}
	c.walkStoredVertexKeys(ctx, prefix, after, inclusive, reverse, edges, func(key S) bool {
		return visit(c.prefixKeys.encode(key))
	})
}

func (c *GraphCache[S, T]) walkStoredVertexKeys(ctx context.Context, prefix, after string, inclusive, reverse, edges bool, visit func(S) bool) {
	scope := queryViewFromContext(ctx)
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		for interval := range scope.RangesFrom(prefix, RangeCursor{Key: after, Inclusive: inclusive}, edges, reverse) {
			for key, err := range c.storage.rows.VertexKeysRange(ctx, view.Rows(), interval.Lower, interval.Upper, nil, reverse) {
				if err != nil {
					return err
				}
				projected := c.prefixKeys.encode(key)
				if edges && !scope.Vertex(projected) {
					continue
				}
				if !visit(key) {
					return nil
				}
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		c.storage.fence(err)
	}
}

func (c *GraphCache[S, T]) walkStoredTailHeads(ctx context.Context, tail S, tailProj, prefix, after string, now time.Time, visit func(string, S, string, S, float32, time.Time) bool) bool {
	scope := queryViewFromContext(ctx)
	remaining := true
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		for bounds := range scope.RangesFrom(prefix, RangeCursor{Key: after}, true, false) {
			for head, err := range c.storage.rows.EdgeHeadsRange(ctx, view.Rows(), tail, bounds.Lower, bounds.Upper, nil) {
				if err != nil {
					return err
				}
				projected := c.prefixKeys.encode(head)
				// During WAL repair a Vertex Delete is already applied, even
				// while the committed cut still contains its metadata.
				if !scope.Edge(tailProj, projected) || !c.vertices.HasAt(head, now) {
					continue
				}
				d, err := c.storage.rows.EdgeAt(ctx, view.Rows(), graphstore.EdgeKey[S]{Tail: tail, Head: head}, now)
				if err != nil {
					return err
				}
				if d.Found && !visit(tailProj, tail, projected, head, d.Weight, d.Expiration) {
					remaining = false
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			c.storage.fence(err)
		}
		return false
	}
	return remaining
}
