package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

// Each graph transaction owns the write lock until Commit or Abort. Capture
// from its applied state without relocking or making it visible prematurely.
func (tx *VertexPutTransaction[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	if tx.peer != nil {
		if len(keys.Edges) != 0 || len(keys.Contributions) != 0 || len(tx.peer.accepted) != 0 && !tx.stage.applied {
			return ErrStoredVertexWriterPreimage
		}
		if absence := tx.peer.absence; absence != nil {
			if !absence.matchesScope(keys) {
				return ErrStoredVertexWriterPreimage
			}
			return absence.storage.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
				if err := tx.stage.cache.checkStoredPeerBarrierIsolation(ctx, view, keys.Vertices[0]); err != nil {
					return errors.Join(ErrStoredVertexWriterPreimage, err)
				}
				return absence.storeExactAbsenceRowsLocked(ctx, view, rows, batch)
			})
		}
		// The Original includes every request slot. The row writer owns only
		// the keys accepted by this exact prepared decision.
		keys.Vertices = tx.stage.keys
	}
	if err := tx.stage.checkStoredVertexPreimages(ctx, snapshot, generation); err != nil {
		return err
	}
	return tx.stage.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, storageRemovals[S]{ownsVertexRemoval: tx.stage.ownsVertexRemoval})
}

func (tx *VertexDeleteTransaction[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	if err := tx.stage.checkStoredVertexPreimages(ctx, snapshot, generation); err != nil {
		return err
	}
	if tx.stage.absence != nil {
		return tx.stage.absence.storeRowsLocked(ctx, rows, snapshot, batch, generation, keys)
	}
	return tx.stage.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, storageRemovals[S]{ownsVertexRemoval: tx.stage.ownsVertexRemoval})
}

// ErrStoredVertexWriterPreimage means the fresh stage has not written
// anything because its checked predecessor could not be verified.
var ErrStoredVertexWriterPreimage = errors.New("graphcache: stored Vertex writer preimage refused")

type storedVertexWriterPreimage struct {
	row           storedVertexPhysicalRow
	degree        graphstore.TopologyDegree
	checkDegree   bool
	receiptHeader *graphstore.VertexHeader
}

// Fresh stages check the same physical predecessor before writing rows.
// An original GraphOnly WAL repair uses its own scoped owner.
func (s *stagedVertexMutation[S, T]) bindCheckedVertexPreimages(keys []S, before map[S]storedVertexBefore, lineage uint64) {
	for _, key := range keys {
		row := before[key]
		if row.connected == nil && row.receiptHeader == nil {
			continue
		}
		if s.checkedVertexBefore == nil {
			s.checkedVertexBefore = make(map[S]storedVertexWriterPreimage)
			s.checkedVertexLineage = lineage
		}
		checked := storedVertexWriterPreimage{row: storedVertexPhysicalRow{preimage: row.physicalOnly()}, receiptHeader: row.receiptHeader}
		if row.connected != nil {
			checked.degree, checked.row.payload = row.connected.degree, row.connected.payload
			checked.checkDegree = checked.degree != (graphstore.TopologyDegree{})
		}
		if row.physicalDegree != nil {
			checked.degree, checked.checkDegree = *row.physicalDegree, true
		}
		s.checkedVertexBefore[key] = checked
	}
}

func (s *stagedVertexMutation[S, T]) checkStoredVertexPreimages(ctx context.Context, snapshot *tarp.Snapshot, generation uint64) error {
	if len(s.checkedVertexBefore) == 0 {
		return nil
	}
	store := s.cache.storage
	err := store.withBorrowedRows(snapshot, generation, func(view *graphstore.ReadView) error {
		if view.Lineage() != s.checkedVertexLineage {
			return graphstore.ErrGenerationChanged
		}
		for key, expected := range s.checkedVertexBefore {
			if err := ctx.Err(); err != nil {
				return err
			}
			if expected.receiptHeader != nil {
				prior := expected.row.preimage
				if _, err := readVertexHeaderMatching(ctx, store.rows, view.Snapshot, view.Generation, key,
					storedEdgeEndpointBefore{meta: prior.meta, present: prior.present, receiptHeader: expected.receiptHeader}); err != nil {
					return err
				}
				before, err := store.readVertexFloors(view.Snapshot, view.Generation, key, prior)
				if err != nil {
					return err
				}
				if before != prior {
					return graphstore.ErrInvalidRow
				}
			} else {
				physical, _, err := store.physicalVertexRow(view, key)
				if err != nil {
					return err
				}
				if physical != expected.row {
					return graphstore.ErrInvalidRow
				}
			}
			if expected.checkDegree {
				if err := checkStoredEndpointDegree(store.rows, view.Snapshot, view.Generation, key, expected.degree); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return errors.Join(ErrStoredVertexWriterPreimage, err)
	}
	return nil
}

func (tx *EdgeAddTransaction[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	if tx.stage.storedAppend != nil {
		if err := tx.stage.vertex.checkStoredVertexPreimages(ctx, snapshot, generation); err != nil {
			return err
		}
		if !tx.stage.overlapsStoredOwner && generation == tx.stage.storedAppend.generation {
			if err := tx.stage.checkStoredAppendEndpointPreimages(ctx, rows, snapshot, generation); err != nil {
				return err
			}
		}
		if err := tx.stage.stageSourceAppend(ctx, rows, snapshot, batch, generation); err != nil {
			return err
		}
		if tx.stage.overlapsStoredOwner {
			return nil
		}
		if tx.stage.storedAppend.writeDormantEndpoints {
			// The Source plan can filter out existing unprojected Edges.
			// Write the endpoint postimages from the same staged owner.
			for _, key := range tx.stage.vertex.keys {
				slot := tx.stage.cache.appliedVertexSlotLocked(key)
				if slot.kind != appliedVertexWarm {
					return ErrStoredVertexWriterPreimage
				}
				row := graphstore.Vertex[T]{Value: slot.value, Expiration: slot.expiration, HLC: tx.stage.cache.vertexHLC[key]}
				if err := rows.PutVertex(batch, generation, key, row); err != nil {
					return err
				}
			}
			keys.SkipImplicitVertices = true
		}
	}
	keys, floorReads := tx.stage.storageFloorReads(keys)
	return tx.stage.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, storageRemovals[S]{edge: floorReads})
}

func (tx *EdgeDeleteTransaction[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if tx == nil || tx.closed || !tx.stage.applied {
		return errStorageStageClosed
	}
	if tx.stage.stored != nil {
		return tx.stage.storeDeleteRows(ctx, rows, snapshot, batch, generation)
	}
	if tx.stage.cache.storage != nil {
		keys.Edges = tx.stage.plannedKeys()
	}
	return tx.stage.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, tx.stage.storageRemovals())
}

func (tx *EdgeContributionDeleteTransaction[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if tx == nil || tx.closed || !tx.stage.base.applied {
		return errStorageStageClosed
	}
	if tx.stage.point != nil {
		return tx.stage.point.storeRows(ctx, rows, snapshot, batch, generation, true)
	}
	if tx.stage.stored != nil {
		return tx.stage.storeContributionRows(ctx, rows, snapshot, batch, generation)
	}
	if tx.stage.base.cache.storage != nil {
		keys.Edges = tx.stage.base.plannedKeys()
		keys.Contributions = make([]EdgeContributionKey[S], 0, len(tx.stage.accepted))
		for _, entry := range tx.stage.accepted {
			keys.Contributions = append(keys.Contributions, entry.Key)
		}
	}
	return tx.stage.base.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, tx.stage.base.storageRemovals())
}

func (tx *GraphMutationTransaction[S, T]) StoreRows(ctx context.Context, rows *graphstore.Rows[S, T], snapshot *tarp.Snapshot, batch graphstore.Writer, generation uint64, keys StorageKeys[S]) error {
	if tx == nil || tx.closed || tx.vertex.closed {
		return errStorageStageClosed
	}
	vertex := tx.vertex.stage
	if err := vertex.checkStoredVertexPreimages(ctx, snapshot, generation); err != nil {
		return err
	}
	if tx.edge.storedAppend != nil {
		if err := tx.edge.stageSourceAppend(ctx, rows, snapshot, batch, generation); err != nil {
			return err
		}
	}
	keys, floorReads := tx.edge.storageFloorReads(keys)
	return vertex.cache.storeRowsWithRemovalsLocked(ctx, rows, snapshot, batch, generation, keys, storageRemovals[S]{
		ownsVertexRemoval: vertex.ownsVertexRemoval, edge: floorReads,
	})
}

func (s *stagedEdgeAdd[S, T]) storageFloorReads(keys StorageKeys[S]) (StorageKeys[S], AppliedEdgeRemovals[S]) {
	if s.floorReads.causal == nil {
		if s.storedAppend != nil && len(s.storedAppend.unprojected) != 0 {
			// The typed append already owns these existing headers and their
			// Sources. The generic writer cannot infer removal from slot absence.
			edges := make([]EdgeKey[S], 0, len(keys.Edges))
			for _, key := range keys.Edges {
				if _, unprojected := s.storedAppend.unprojected[key]; !unprojected {
					edges = append(edges, key)
				}
			}
			keys.Edges = edges
		}
		return keys, EdgeAppendsPreservingCausalFloors[S]()
	}
	edges := make([]EdgeKey[S], 0, len(keys.Edges))
	for _, key := range keys.Edges {
		if s.floorReads.causal[key].applied {
			edges = append(edges, key)
		}
	}
	keys.Edges = edges
	return keys, s.floorReads
}

// StorageVerticesPublished acknowledges only Vertex writes owned by this
// open stage and included in the durable commit. The WAL owner calls it
// after the rows commit and before Commit releases the stage locks.
func (tx *VertexPutTransaction[S, T]) StorageVerticesPublished(keys StorageKeys[S]) {
	if tx != nil && !tx.closed {
		if tx.peer != nil && tx.peer.absence != nil && tx.peer.absence.matchesScope(keys) {
			tx.peer.absence.acknowledgeSelectedAbsenceLocked()
			return
		}
		tx.stage.storageVerticesPublished(keys)
	}
}

// StorageVerticesSettled may retire a committed Put's connected descriptors
// after all of its floor witnesses have been acknowledged. The
// stage still owns the Graph lock. A dirty incidence keeps the cold slot.
func (tx *VertexPutTransaction[S, T]) StorageVerticesSettled(ctx context.Context, keys []S) error {
	if tx == nil || tx.closed {
		return errStorageStageClosed
	}
	return tx.stage.storageVerticesSettled(ctx, keys, true)
}

// StorageVerticesSettled settles the accepted Put part of an acknowledged
// mixed mutation before the composite stage releases its graph locks.
func (tx *GraphMutationTransaction[S, T]) StorageVerticesSettled(ctx context.Context, keys []S) error {
	if tx == nil || tx.closed || tx.vertex.closed {
		return errStorageStageClosed
	}
	if !tx.vertex.stage.cache.usesSettledUnprojectedEdgeHeadersLocked() {
		return nil
	}
	return tx.vertex.stage.storageVerticesSettled(ctx, keys, tx.mixed.stored)
}

// StorageVerticesSettled retires connected descriptors for graph-first Put
// keys whose exact postimages and floor changes the serving publisher has
// acknowledged. The caller retains its publication cut through settlement.
func (c *GraphCache[S, T]) StorageVerticesSettled(ctx context.Context, keys []S) error {
	if len(keys) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.StorageError(); err != nil {
		return err
	}
	return c.storageVerticesSettledLocked(ctx, keys, nil)
}

func (s *stagedVertexMutation[S, T]) storageVerticesSettled(ctx context.Context, keys []S, allowReceiptFinite bool) error {
	if !s.applied {
		return nil
	}
	return s.cache.storageVerticesSettledOnCutLocked(ctx, keys, func(key S) bool {
		_, owned := s.slots[key]
		return owned
	}, nil, allowReceiptFinite)
}

// StorageImplicitAddEndpointsSettled releases eligible endpoint descriptors
// from an acknowledged graph-first Add with an exact accepted Edge scope.
func (c *GraphCache[S, T]) StorageImplicitAddEndpointsSettled(ctx context.Context, keys StorageKeys[S]) error {
	return c.storageImplicitEdgeEndpointsSettled(ctx, keys, false)
}

// StorageImplicitPutEndpointsSettled releases eligible endpoints from the
// original ordered Put in the certified finite connected projection.
func (c *GraphCache[S, T]) StorageImplicitPutEndpointsSettled(ctx context.Context, keys StorageKeys[S]) error {
	return c.storageImplicitEdgeEndpointsSettled(ctx, keys, true)
}

func (c *GraphCache[S, T]) storageImplicitEdgeEndpointsSettled(ctx context.Context, keys StorageKeys[S], requireFinitePolicy bool) error {
	if len(keys.Edges) == 0 || !keys.EdgeRemovals.HasWriteScope() || (keys.SkipImplicitVertices && !requireFinitePolicy) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.usesSettledUnprojectedEdgeHeadersLocked() ||
		(keys.SkipImplicitVertices && c.storage.receiptVertexHeaders) ||
		(requireFinitePolicy && !c.releasesFiniteConnectedVerticesLocked()) {
		return nil
	}
	endpoints := make([]S, 0, 2*len(keys.Edges))
	for _, edge := range keys.Edges {
		for _, endpoint := range [...]S{edge.Tail, edge.Head} {
			// Protected ordered Put may temporarily promote an unchanged
			// isolated endpoint even though it never writes a Vertex row.
			if !keys.SkipImplicitVertices || keys.EdgeRemovals.protectedEndpoints[endpoint].promote {
				endpoints = append(endpoints, endpoint)
			}
		}
	}
	return c.storageVerticesSettledLocked(ctx, endpoints, nil)
}

func (c *GraphCache[S, T]) releasesFiniteConnectedVerticesLocked() bool {
	store := c.storage
	return store != nil && store.requestsFiniteConnectedOmission &&
		c.usesSettledUnprojectedEdgeHeadersLocked()
}

func (c *GraphCache[S, T]) storageVerticesSettledLocked(ctx context.Context, keys []S, owns func(S) bool) error {
	return c.storageVerticesSettledOnCutLocked(ctx, keys, owns, nil, true)
}

func (c *GraphCache[S, T]) storageVerticesSettledOnCutLocked(
	ctx context.Context, keys []S, owns func(S) bool, view *graphstore.ReadView, allowReceiptFinite bool,
) (err error) {
	store := c.storage
	if store == nil || !store.omitsPermanentConnectedVertices || !store.readsOmittedVertexSlots() {
		return nil
	}
	allowPermanent := c.canProveCleanConnectedVertexLocked()
	allowFinite := c.releasesFiniteConnectedVerticesLocked()
	if store.receiptVertexHeaders {
		allowFinite = allowFinite && allowReceiptFinite && allowPermanent
	}
	if !allowPermanent && !allowFinite {
		return nil
	}
	borrowed := view != nil
	defer func() {
		if !borrowed && view != nil {
			if closeErr := view.Close(); closeErr != nil {
				err = errors.Join(err, store.fence(closeErr))
			}
		}
	}()
	var checked bool
	useSelectedIncidence := store.settledEdgeHeaderLineage != 0
	for _, key := range keys {
		if owns != nil && !owns(key) || (!useSelectedIncidence && c.isolatedVertexLocked(key)) || c.pendingVertexAbsenceLocked(key) != nil {
			continue
		}
		_, expiry, present, cold := c.vertices.PeekResident(key)
		permanent := expiry.IsZero()
		if !present || !cold || (permanent && !allowPermanent) || (!permanent && !allowFinite) {
			continue
		}
		if view == nil {
			view, err = store.read()
			if err != nil {
				return store.fence(err)
			}
		}
		if !checked {
			if err := store.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
				return c.onlineStorageError(ctx, err)
			}
			checked = true
		}
		var proofErr error
		if useSelectedIncidence {
			var degree graphstore.TopologyDegree
			if permanent || store.receiptVertexHeaders {
				degree, proofErr = c.selectedVertexReleaseDegreeLocked(ctx, view, key)
			} else {
				incidence := &store.pendingProtectedIncidence
				incidence.mu.RLock()
				degree, proofErr = c.settledFiniteVertexPointDegreeLocked(ctx, view, key, len(incidence.byEndpoint[key]) != 0, false)
				incidence.mu.RUnlock()
			}
			if proofErr == nil && degree == (graphstore.TopologyDegree{}) {
				continue
			}
			if proofErr == nil {
				proofErr = c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key)
			}
		} else {
			proofErr = c.checkConnectedVertexCutLocked(ctx, view, key)
		}
		if err := proofErr; err != nil {
			if errors.Is(err, ErrStoredVertexPutPreimage) || errors.Is(err, errStoredEndpointIncidenceMismatch) {
				continue
			}
			return c.onlineStorageError(ctx, err)
		}
		var meta graphstore.VertexMetadata
		var found bool
		if expiry.IsZero() {
			meta, found, err = store.rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
		} else {
			// The committed header owns the deadline and payload identity.
			// Check the attachment key without reading the payload again.
			var header graphstore.VertexHeader
			header, found, err = store.rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
			meta = header.Metadata
		}
		if err != nil {
			return c.onlineStorageError(ctx, err)
		}
		if !found || !meta.Expiration.Equal(expiry) {
			return store.fence(graphstore.ErrInvalidRow)
		}
		c.vertices.Detach(key)
	}
	return nil
}

func (tx *VertexDeleteTransaction[S, T]) StorageVerticesPublished(keys StorageKeys[S]) {
	if tx != nil && !tx.closed {
		if tx.stage.absence != nil {
			tx.stage.absence.acknowledgeLocked(keys)
			return
		}
		tx.stage.storageVerticesPublished(keys)
	}
}

func (tx *EdgeAddTransaction[S, T]) StorageVerticesPublished(keys StorageKeys[S]) {
	if tx != nil && !tx.closed {
		tx.stage.vertex.storageVerticesPublished(keys)
	}
}

func (tx *GraphMutationTransaction[S, T]) StorageVerticesPublished(keys StorageKeys[S]) {
	if tx != nil && !tx.closed {
		tx.vertex.stage.storageVerticesPublished(keys)
	}
}

func (s *stagedVertexMutation[S, T]) storageVerticesPublished(keys StorageKeys[S]) {
	if s.cache.storage == nil || len(s.slots) == 0 {
		return
	}
	toRelease := make([]S, 0, len(s.slots))
	touched := func(key S) bool {
		_, found := s.slots[key]
		return found
	}
	release := func(key S) {
		if touched(key) {
			toRelease = append(toRelease, key)
		}
	}
	for _, key := range keys.Vertices {
		release(key)
	}
	if !keys.SkipImplicitVertices {
		for _, key := range keys.Edges {
			release(key.Tail)
			release(key.Head)
		}
		for _, key := range keys.Contributions {
			release(key.Tail)
			release(key.Head)
		}
	}
	s.cache.releasePublishedVerticesLocked(toRelease)
	s.cache.acknowledgeVertexFloorEditsLocked(keys.Vertices, touched)
}

// StorageApplicationTime returns the sample used to materialize this staged
// publication's accepted Vertex effects.
func (tx *VertexPutTransaction[S, T]) StorageApplicationTime() time.Time {
	return tx.stage.applicationTime
}

func (tx *VertexDeleteTransaction[S, T]) StorageApplicationTime() time.Time {
	return tx.stage.applicationTime
}

func (tx *EdgeAddTransaction[S, T]) StorageApplicationTime() time.Time {
	return tx.stage.vertex.applicationTime
}

func (tx *GraphMutationTransaction[S, T]) StorageApplicationTime() time.Time {
	return tx.vertex.stage.applicationTime
}
