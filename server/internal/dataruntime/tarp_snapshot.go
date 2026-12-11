package dataruntime

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
)

// A failed attempt may have closed the publication gate before changing any
// graph or origin rows. Retry only after proving the still-fenced live state
// equals the active durable cut. Partial merges and uncertain commits stay
// unavailable until the process reopens the durable generation.
func (s *Executor) canRetryTarpSnapshot(ctx context.Context, initial *initialTarpGraphSnapshot) (bool, error) {
	if !s.snapshotInstallFaulted || s.receiptCommitFaulted || s.publicationFaultCount != 1 || s.snapshotGenerationAttempted || s.storageFault() != nil {
		return false, nil
	}
	// Native replay marks the first live write before invoking its applier.
	// Header-only cancellation leaves the fault closed but can retry immediately.
	if s.snapshotReplayStarted != nil {
		return !s.snapshotReplayStarted(), ctx.Err()
	}
	// Trusted in-process users can mutate GraphCache directly. Certify their
	// raw physical state when the native replay marker is unavailable.
	r := s.runtime.tarp
	view, err := r.db.Read()
	if err != nil {
		return false, err
	}
	defer func() { _ = view.Close() }()
	cut, err := r.readCut(view.Snapshot, view.Generation)
	if err != nil {
		return false, err
	}
	last, _ := s.log.LastSeq()
	if cut.last != last || !r.acknowledgesOrigins(cut) {
		return false, nil
	}
	if err := verifyTarpOriginCut(ctx, view.Snapshot, view.Generation, cut, nil); err != nil {
		if errors.Is(err, errInvalidTarpOriginProof) {
			return false, nil
		}
		return false, err
	}
	if s.snapshotDetachedBeforeSelector && initial != nil && initial.recaptureSeed {
		if s.pendingLocalMutation != nil || len(s.pendingGraphOwners) != 0 || !initial.coldBase.CanRebuildSelectedProjection(view) {
			return false, nil
		}
		// The new certificate compares the live Graph with this exact cut.
		// The previous attempt still owns the original pin and never entered
		// selection. Both the relay manifest and acknowledged Origins agree.
		matches, err := r.snapshotOrigins.matchesDetachedRetryBase(ctx, view, cut)
		if err != nil || !matches {
			return false, err
		}
		initial.retryRevision = view.Revision
		return true, nil
	}
	rows, err := diskRows()
	if err != nil {
		return false, err
	}
	if s.snapshotRefusedRevision != 0 && view.Revision == s.snapshotRefusedRevision {
		// A definitely refused detached selector never wrote the live
		// projection. Certify its untouched Edge partition on this exact
		// cut before another detached attempt.
		if matches, err := s.runtime.graph.MatchesCleanStorageGeneration(ctx, rows, view); err != nil || matches {
			return matches, err
		}
	}
	return s.runtime.graph.MatchesStorageGeneration(ctx, rows, view)
}

// rememberDefiniteSnapshotRefusal records only the still-published cut. The
// rejected hidden generation and its proof belong to the failed attempt. The
// caller holds the serving publication gate after all prepared stages unwind.
func (s *Executor) rememberDefiniteSnapshotRefusal(initial *initialTarpGraphSnapshot, selectionErr error) {
	var definite *mutationlog.DefiniteWALAbort
	if !errors.As(selectionErr, &definite) || !s.snapshotDetachedStaging ||
		!s.snapshotInstallFaulted || s.publicationFaultCount != 1 ||
		s.receiptCommitFaulted || s.pendingLocalMutation != nil || s.storageFault() != nil ||
		initial.supersedesAdds || initial.coldBase == nil {
		return
	}
	view, err := s.runtime.tarp.db.Read()
	if err != nil {
		return
	}
	matches := initial.coldBase.CanRebuildSelectedProjection(view)
	revision := view.Revision
	if err := view.Close(); err == nil && matches {
		s.snapshotRefusedRevision = revision
	}
}

type snapshotAddSource = graphcache.StoredEdgeAddSnapshotSource[string, *pb.Vertex]
type snapshotAddOwners = map[graphcache.EdgeContributionKey[string]]snapshotAddSource

func hasElapsedSnapshotAdd(owners snapshotAddOwners, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	for _, owner := range owners {
		_, row, _ := owner.Source()
		if !cache.IsLiveAt(row.Source.Expiration, at) {
			return true
		}
	}
	return false
}

// coveredSnapshotAddRepairs proves every applied fault belongs to an exact
// peer frontier superseded by the proposed cut. Source-owning Adds
// additionally require seed and final row proofs.
// Future unapplied queue entries keep their existing Snapshot watermark and
// catch-up semantics. The caller holds the serving publication gate.
func (s *Executor) coveredSnapshotAddRepairs(ctx context.Context, covers func(context.Context, hlc.NodeID, uint64, hlc.Timestamp, originRow) (bool, error)) (snapshotAddOwners, bool, error) {
	return s.coveredSnapshotAddRepairsOn(ctx, nil, covers)
}

func (s *Executor) coveredSnapshotAddRepairsOn(ctx context.Context, base *tarpGraphOriginBase,
	covers func(context.Context, hlc.NodeID, uint64, hlc.Timestamp, originRow) (bool, error),
) (snapshotAddOwners, bool, error) {
	if s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() ||
		s.publicationFaultCount == 0 || s.receiptCommitFaulted || s.pendingLocalMutation != nil || s.storageFault() != nil {
		return nil, false, nil
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return nil, false, nil
	}
	defer cut.close()
	if base != nil && !base.matches(cut) {
		return nil, false, nil
	}
	owners := 0
	var sourceOwners snapshotAddOwners
	for origin, queue := range s.pendingMutations {
		for seq, pending := range queue {
			if pending.receipt != nil || pending.localReceipt != nil {
				return nil, false, nil
			}
			if !pending.applied && !pending.faulted {
				continue
			}
			add, ok := pending.walOp.(*graphAddEffectEnvelope)
			if !pending.applied || !pending.faulted ||
				!ok || add == nil || add.receiptBearing() || add.GraphMutation() != pending.mutation {
				return nil, false, nil
			}
			previous, err := cut.origin(ctx, origin)
			if err != nil || !nextContiguousOriginSeq(seq, previous, previous.seq != 0) {
				return nil, false, nil
			}
			covered, err := covers(ctx, origin, seq, hlcFromProto(pending.mutation.GetHlc()), previous)
			if err != nil || !covered {
				return nil, false, err
			}
			if proof := pending.originProof; proof != nil && proof.err == nil && proof.previous != previous {
				return nil, false, nil
			}
			if !add.ownedRows.WALOnly() {
				if sourceOwners == nil {
					sourceOwners = make(snapshotAddOwners)
				}
				if !add.collectSnapshotSources(sourceOwners) {
					return nil, false, nil
				}
			}
			owners++
		}
	}
	if owners == 0 {
		return nil, false, nil
	}
	if s.snapshotInstallFaulted {
		owners++ // The detached install owns the other accounted fault.
	}
	return sourceOwners, s.publicationFaultCount == owners, nil
}

// collectSnapshotSources accounts for every original wire slot of a graph
// effect. An accepted born-expired Add or a rejected/omitted slot can lack
// physical rows, so the whole operation is ineligible even if other rows
// have exact Source proofs. The caller discards dst on false.
func (e *graphAddEffectEnvelope) collectSnapshotSources(dst snapshotAddOwners) bool {
	m := e.GraphMutation()
	op := m.GetOp()
	if !op.GetNoEndpointCreation() {
		return false
	}
	var edges []*pb.Edge
	var ids [][]byte
	switch arm := op.GetOp().(type) {
	case *pb.MutationOp_AddEdge:
		edges, ids = []*pb.Edge{arm.AddEdge.GetEdge()}, [][]byte{arm.AddEdge.GetContribId()}
	case *pb.MutationOp_AddEdges:
		edges, ids = arm.AddEdges.GetEdges(), arm.AddEdges.GetContribIds()
	}
	count := len(edges)
	if count == 0 || len(e.AcceptedIndexes) != count || len(ids) > count || count > 1 && len(ids) != count {
		return false
	}
	for i, index := range e.AcceptedIndexes {
		if index != uint32(i) {
			return false
		}
	}
	stamp := hlcFromProto(m.GetHlc())
	matched := 0
	complete := e.ownedRows.WalkSnapshotSources(func(proof snapshotAddSource) bool {
		if matched == count {
			return false
		}
		key, row, index := proof.Source()
		if uint(index) >= uint(count) {
			return false
		}
		edge := edges[index]
		id := graphcache.ContribID{}
		if index < len(ids) {
			raw := ids[index]
			if len(raw) != 0 && len(raw) != len(id) {
				return false
			}
			id = graphcache.ContribIDFromBytes(raw)
		}
		if id.IsZero() {
			if count != 1 {
				return false
			}
			id = contribIDFor(m.GetOrigin(), m.GetSeq(), uint16(index))
		}
		want := graphstore.Source{HLC: stamp, Weight: edge.GetWeight(), Expiration: prototime.Expiration(edge.GetExpiration())}
		if edge == nil || key.Tail != edge.GetTail() || key.Head != edge.GetHead() ||
			row.ID.ContribID != id || !row.Source.Equal(want) {
			return false
		}
		identity := graphcache.EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: id}
		// A repeated wire slot also repeats this exact physical identity.
		if _, duplicate := dst[identity]; duplicate {
			return false
		}
		dst[identity] = proof
		matched++
		return true
	})
	return complete && matched == count
}

type preparedTarpGraphSnapshot struct {
	projection         snapshotProjectionSelection
	relay              tarpRelayCut
	origins            tarpGraphOriginUnion
	pendingAdds        snapshotAddOwners
	pendingAddsAt      time.Time
	coveredAddRepairs  int
	tombstoneAdmission time.Time
}

type graphSnapshotWatermarks struct {
	cutoffs []snapshotOriginCutoff
	source  *replication.GraphSnapshotOriginSource
	stamp   hlc.Timestamp
}

// prepareTarpGraphSnapshot encodes the completed graph-only replay into an
// unpublished generation. Snapshot custody and the publication fault still
// exclude writes while the bounded disk staging runs outside the final latch.
func (s *Executor) prepareTarpGraphSnapshot(ctx context.Context) (prepared *preparedTarpGraphSnapshot, err error) {
	if s.runtime.ReceiptsEnabled() {
		return nil, errors.New("receipt database requires a whole-state Snapshot")
	}
	r := s.runtime.tarp
	target, err := r.db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if prepared == nil {
			target.Abort()
		}
	}()
	rows, err := graphstorage.Rows()
	if err != nil {
		return nil, err
	}
	graph := s.runtime.graph
	at, err := graph.WriteGraphOnlyReplayStorageGeneration(ctx, rows, target)
	if err != nil {
		return nil, err
	}
	next, err := s.prepareStagedTarpGraphSnapshot(ctx, target, nil)
	if err != nil {
		return nil, err
	}
	next.tombstoneAdmission = at
	if graph.SupportsMutationStaging() {
		next.projection.replayVertices, err = graph.PrepareGraphOnlyReplayVertexProjection(ctx, target, at)
		if err != nil {
			next.origins.seal.closeRecovery()
			return nil, err
		}
	}
	return next, nil
}

func (s *Executor) prepareStagedTarpGraphSnapshot(ctx context.Context, target *graphstore.Generation, initial *initialTarpGraphSnapshot) (*preparedTarpGraphSnapshot, error) {
	if err := target.InheritRetiredD4(ctx); err != nil {
		return nil, err
	}
	if err := preserveSnapshotPredecessorD4(ctx, target); err != nil {
		return nil, err
	}
	if err := target.InheritVertexExpiryWatermark(ctx); err != nil {
		return nil, err
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		return nil, err
	}
	var compareGraph, rebuildProjection bool
	var coveredAddReuse *graphcache.CoveredSnapshotAddReuse
	var insertions *graphstore.GraphSourceInsertions
	compareAddedSources := false
	var compareChangedGraph func(*graphstore.ReadView, graphstore.GenerationRows, *tarpSnapshotBase) error
	if initial != nil {
		var err error
		compareGraph, coveredAddReuse, rebuildProjection, err = initial.projectionEvidence(ctx)
		if err != nil {
			return nil, err
		}
		if !compareGraph && !rebuildProjection {
			rebuildProjection, err = initial.recertifySelectedRebuildBase(ctx, s.runtime.graph)
			if err != nil {
				return nil, err
			}
		}
		if coveredAddReuse != nil {
			insertions, err = coveredAddReuse.SourceInsertions(target.ID())
		} else if compareGraph && initial.vertexMerge != nil {
			insertions, err = initial.vertexMerge.AddedSourceInsertions()
			compareAddedSources = insertions != nil
		}
		if err != nil {
			return nil, err
		}
		if compareGraph && initial.vertexMerge != nil && insertions == nil && len(initial.pendingAdds) == 0 {
			compareChangedGraph = func(active *graphstore.ReadView, staged graphstore.GenerationRows, base *tarpSnapshotBase) error {
				broad := initial.coldBase.CanReuseVertexReplacementDescriptors(active)
				if !broad && !initial.coldBase.CanReuseSparseColdProjection(active) {
					return nil
				}
				if broad {
					reset, err := initial.vertexMerge.PrepareProtectedResetReuse(s.runtime.graph, active, staged)
					if err != nil {
						return s.snapshotShapeProbeError(ctx, err)
					}
					if reset != nil {
						base.projection.method = snapshotProjectionEdgeFold
						base.projection.coldBase = initial.coldBase
						base.projection.beginEdgeFold = reset
						return nil
					}
				}
				edits, edgeCountChanged, err := initial.vertexMerge.CompareProtectedGraphInsertions(active.Rows(), staged)
				if err != nil {
					return s.snapshotShapeProbeError(ctx, err)
				}
				if edgeCountChanged {
					if edits == nil || edits.Vertices != nil && edits.Vertices.ChangesVertexMembership() &&
						!initial.coldBase.CanReuseVertexMembershipDescriptors(active) {
						return nil
					}
					if !broad {
						promotion, err := s.runtime.graph.PrepareSparseSnapshotEdgeInsertion(ctx, active, initial.coldBase, target, edits)
						if err != nil || promotion == nil {
							return s.snapshotShapeProbeError(ctx, err)
						}
						base.projection.sparseEdgeInsertion = promotion
					}
					var appends *graphcache.SnapshotAddedSourceReuse[string, *pb.Vertex]
					if len(edits.Appends) != 0 {
						appends, err = s.runtime.graph.PrepareSnapshotAddedSourceReuse(ctx, active.Database(), initial.rows.Recovery(staged), edits.Appends, initial.at)
						if err != nil || appends == nil {
							return s.snapshotShapeProbeError(ctx, err)
						}
					}
					base.projection.method = snapshotProjectionEdgeInsertion
					base.projection.coldBase = initial.coldBase
					base.projection.vertexReplacement = edits.Vertices
					base.projection.edgeInsertion, base.projection.appends = edits.Insertions, appends
					return nil
				}
				replacement, err := initial.rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, initial.at)
				if err != nil {
					return s.snapshotShapeProbeError(ctx, err)
				}
				if !broad && !replacement.OnlyPermanentPayloadReplacements() {
					return nil
				}
				if replacement != nil && replacement.ChangesVertexMembership() && !initial.coldBase.CanReuseVertexMembershipDescriptors(active) {
					return nil
				}
				if replacement != nil {
					base.projection.method = snapshotProjectionVertexReplacement
					base.projection.coldBase = initial.coldBase
					base.projection.vertexReplacement = replacement
				}
				return nil
			}
		}
	}
	s.replicationCutMu.RLock()
	var watermarks *graphSnapshotWatermarks
	if attempt := s.activeSnapshotInstall.Load(); attempt != nil {
		watermarks = attempt.watermarks
	}
	// The Snapshot fault rejects peer admission until publication. Only the
	// already admitted, bounded queue can need cutoff or repair evidence.
	var pending map[hlc.NodeID]snapshotPendingOrigin
	if watermarks != nil && watermarks.source != nil && len(s.pendingMutations) != 0 {
		pending = make(map[hlc.NodeID]snapshotPendingOrigin, len(s.pendingMutations))
		for origin := range s.pendingMutations {
			pending[origin] = snapshotPendingOrigin{}
		}
	}
	s.replicationCutMu.RUnlock()
	// A verified covered Add repair needs to settle its already accepted
	// Originals even while the optional cooperating scratch budget is full.
	repairingAccepted := initial != nil && initial.coveredAddRepairs != 0
	origins, err := s.runtime.tarp.stageGraphOriginUnion(ctx, target, watermarks, pending, repairingAccepted)
	if err != nil {
		return nil, err
	}
	keepRecovery := false
	defer func() {
		if !keepRecovery {
			origins.seal.closeRecovery()
		}
	}()
	base, err := s.runtime.tarp.inspectSnapshotGraph(ctx, target, compareGraph, insertions, compareChangedGraph)
	if err != nil {
		return nil, err
	}
	projection := base.projection
	var tombstoneAdmission time.Time
	if initial != nil {
		tombstoneAdmission = initial.at
		projection, err = s.prepareInitialSnapshotProjection(ctx, initial, base, coveredAddReuse, rebuildProjection, compareAddedSources)
		if err != nil {
			return nil, err
		}
	}
	if watermarks != nil && watermarks.source != nil {
		if err := watermarks.source.ReleaseAfterReplay(); err != nil {
			return nil, err
		}
	}
	next := tarpRelayCut{first: base.relay.last + 2, last: base.relay.last + 1, origins: origins.count, digest: base.graphDigest, originProof: origins.proof,
		localOriginal: base.relay.localOriginal.carry(origins.seal.localSeq)}
	keepRecovery = true
	return &preparedTarpGraphSnapshot{projection: projection, relay: next, origins: origins, tombstoneAdmission: tombstoneAdmission}, nil
}

func (s *Executor) prepareInitialSnapshotProjection(
	ctx context.Context, initial *initialTarpGraphSnapshot, base tarpSnapshotBase,
	covered *graphcache.CoveredSnapshotAddReuse, rebuildProjection, compareAddedSources bool,
) (snapshotProjectionSelection, error) {
	projection := base.projection
	if base.equalGraph {
		switch {
		case covered != nil:
			projection.method = snapshotProjectionCoveredAdds
			projection.coldBase, projection.coveredAdds = initial.coldBase, covered
			return projection, nil
		case compareAddedSources:
			begin, err := initial.vertexMerge.PrepareAddedSourceReuse(s.runtime.graph)
			if err != nil {
				return snapshotProjectionSelection{}, err
			}
			if begin != nil {
				projection.method = snapshotProjectionEdgeFold
				projection.coldBase, projection.beginEdgeFold = initial.coldBase, begin
				return projection, nil
			}
		default:
			projection.method, projection.coldBase = snapshotProjectionEquivalent, initial.coldBase
			return projection, nil
		}
	}
	if projection.method == snapshotProjectionEdgeFold {
		return projection, nil
	}
	if projection.reusesDescriptors() {
		// This empty candidate owns policy only. Caching it as the restored
		// graph would prevent a subsequent preparation from rechecking reuse.
		projection.candidate = s.runtime.graph.NewStorageSnapshotCandidate()
		return projection, nil
	}
	if rebuildProjection {
		seal := initial.rows.SealStagedGraph
		if len(initial.pendingAdds) != 0 || s.runtime.graph.UsesSettledUnprojectedEdgeHeaders() {
			seal = initial.rows.SealNormalizedStagedGraph
		}
		if err := seal(ctx, projection.target, initial.at); err != nil {
			return snapshotProjectionSelection{}, err
		}
		projection.method = snapshotProjectionSelectedRebuild
		projection.coldBase, projection.rebuildAt = initial.coldBase, initial.at
		return projection, nil
	}
	if initial.graph == nil && initial.supersedesAdds && len(initial.pendingAdds) != 0 &&
		(hasElapsedSnapshotAdd(initial.pendingAdds, initial.at) || s.runtime.graph.UsesSettledUnprojectedEdgeHeaders()) {
		sealed, err := s.runtime.graph.PrepareSealedGraphOnlyDetachedProjection(ctx, initial.rows, projection.target, initial.at)
		if err != nil {
			return snapshotProjectionSelection{}, err
		}
		if sealed != nil {
			initial.sealedDetached, initial.graph = sealed, sealed.Candidate()
		}
	}
	if initial.graph == nil {
		var err error
		initial.graph, initial.searchIndexErr, err = s.runtime.graph.PrepareGraphOnlyStorageSnapshotCandidate(ctx, initial.rows, projection.target, initial.at)
		if err != nil {
			return snapshotProjectionSelection{}, err
		}
	}
	projection.method = snapshotProjectionDetached
	projection.candidate, projection.sealedDetached = initial.graph, initial.sealedDetached
	return projection, nil
}

// selectedGraphSnapshotRebuild owns the Graph stage and any exact pin taken
// at the selector before a concurrent Service commit can advance the revision.
type selectedGraphSnapshotRebuild struct {
	stage  *graphcache.SelectedStorageRebuild[string, *pb.Vertex]
	view   *graphstore.ReadView
	pinErr error
	d4     *snapshotTombstonePublication
}

type snapshotTombstonePublication struct {
	graph               *graphcache.GraphCache[string, *pb.Vertex]
	expected, published graphstore.TombstoneWitnesses
}

func (p *snapshotTombstonePublication) acknowledge() error {
	if err := p.graph.StorageVertexTombstoneGenerationPublished(p.expected.Vertex, p.published.Vertex); err != nil {
		return err
	}
	if err := p.graph.StorageEdgeTombstonesPublished(p.expected.Edge, p.published.Edge); err != nil {
		return err
	}
	return p.graph.StorageContributionTombstoneGenerationPublished(p.expected.Contribution, p.published.Contribution)
}

func (s *snapshotProjectionStage) selectedRebuild() *selectedGraphSnapshotRebuild {
	if s == nil || s.rebuild == nil {
		return nil
	}
	return &selectedGraphSnapshotRebuild{stage: s.rebuild}
}

func (r *selectedGraphSnapshotRebuild) publish(
	ctx context.Context, target *graphstore.Generation, d4 *snapshotTombstonePublication,
	validate func(active, staged uint64, snap *tarp.Snapshot) error,
	beforeSelect func(graphstore.GenerationSelectionWitness) error,
) error {
	if r == nil {
		if !d4.expected.Certified() && beforeSelect == nil {
			return target.Publish(ctx, validate)
		}
		var err error
		d4.published, err = target.PublishWithSelectionWitness(ctx, validate, d4.expected, beforeSelect)
		return err
	}
	r.d4 = d4
	var view *graphstore.ReadView
	var selected bool
	var err error
	if d4.expected.Certified() || beforeSelect != nil {
		view, d4.published, selected, err = target.PublishAndPinSealedGraphWithSelectionWitness(ctx, validate, d4.expected, beforeSelect)
	} else {
		view, selected, err = target.PublishAndPinSealedGraph(ctx, validate)
	}
	r.view = view
	if selected {
		// Even a failed pin follows a confirmed marker. Publish the
		// ring, clock and origins once, then report local failure.
		r.pinErr = err
		return nil
	}
	return err
}

func (r *selectedGraphSnapshotRebuild) abort() {
	r.stage.Abort()
	if r.view != nil {
		_ = r.view.Close()
		r.view = nil
	}
}

func (r *selectedGraphSnapshotRebuild) complete(ctx context.Context) error {
	view := r.view
	r.view = nil
	return r.stage.CompletePinnedWithTombstoneWitnesses(ctx, view, r.pinErr, r.d4.expected, r.d4.published)
}

// Stage the receiver's Search journal anchor alongside the selected relay.
// A derived Search base can reopen or rebuild independently of this cut.
func (r *tarpRelay) stageSnapshotRelayCut(gen uint64, b graphstore.Writer, relay tarpRelayCut) {
	b.Put(tarpServiceKey(gen, tarpRelayManifest), relay.encode(r.namespace))
	if r.trackSearch {
		b.Put(tarpServiceKey(gen, tarpSearchSource), r.newTarpSearchSource(gen, relay.digest, tarpSearchCut{}).encode())
	}
}

func (r *tarpRelay) verifySnapshotSearchSource(ctx context.Context, snap *tarp.Snapshot, gen uint64, relay tarpRelayCut) error {
	if !r.trackSearch {
		return nil
	}
	got, err := readTarpSearchCut(ctx, snap, gen)
	if err != nil {
		return err
	}
	if got != r.newTarpSearchSource(gen, relay.digest, tarpSearchCut{}) {
		return errTarpSearchCut
	}
	return nil
}

// publishTarpGraphSnapshot runs under the final publication latch. The
// generation checks its original active revision before selecting the target.
func (s *Executor) publishTarpGraphSnapshot(
	ctx context.Context, prepared *preparedTarpGraphSnapshot, check func() error,
) (rebuild *selectedGraphSnapshotRebuild, _ error) {
	r := s.runtime.tarp
	if r.requiresOriginRecovery() {
		if err := prepared.origins.seal.checkRecovery(ctx, r, prepared.projection.target); err != nil {
			return nil, &mutationlog.DefiniteWALAbort{Cause: originRecoveryReadError(err)}
		}
	}
	next := prepared.relay
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	projection := prepared.projection
	if projection.sealedDetached != nil && !hasElapsedSnapshotAdd(prepared.pendingAdds, prepared.pendingAddsAt) &&
		!r.graph.UsesSettledUnprojectedEdgeHeaders() {
		return nil, publicationGapError()
	}
	if projection.reusesDescriptors() || projection.method == snapshotProjectionSelectedRebuild {
		wantFaults := 1
		if projection.method == snapshotProjectionSelectedRebuild {
			wantFaults += prepared.coveredAddRepairs
		}
		if projection.method == snapshotProjectionCoveredAdds {
			owners := projection.coveredAdds.OwnerCount()
			if owners == 0 || len(prepared.pendingAdds) < owners {
				return nil, publicationGapError()
			}
			wantFaults += owners
		}
		if s.publicationFaultCount != wantFaults || !s.snapshotInstallFaulted || s.receiptCommitFaulted {
			return nil, publicationGapError()
		}
		if err := s.storageFault(); err != nil {
			return nil, err
		}
	}
	graphStage, err := projection.begin(ctx, s.runtime)
	if errors.Is(err, graphstore.ErrGenerationChanged) {
		return nil, publicationGapError()
	}
	if err != nil {
		return nil, err
	}
	selectedRebuild := graphStage.selectedRebuild()
	d4 := &snapshotTombstonePublication{graph: r.graph, expected: r.graph.AppliedTombstoneWitnesses()}
	defer func() {
		if rebuild != nil {
			return
		}
		if selectedRebuild != nil {
			selectedRebuild.abort()
		} else {
			graphStage.abort()
		}
	}()
	var originStage *graphOriginProjectionStage
	if !r.requiresOriginRecovery() {
		originStage = s.origins.stageGraphOriginProjection(prepared.origins, prepared.origins.stamp)
		defer originStage.Abort()
	}
	clockStage := s.clock.BeginSnapshotCut(prepared.origins.stamp)
	defer clockStage.Abort()
	next.floor = clockStage.Floor()
	if err := projection.target.ApplyContext(ctx, func(gen uint64, b graphstore.Writer) error {
		r.stageSnapshotRelayCut(gen, b, next)
		return s.stageSnapshotAuthority(ctx, gen, b)
	}); err != nil {
		return nil, err
	}
	originWitness := tarpAcknowledgedOrigins{tarpOriginWitness: next.originWitness(), localSeq: prepared.origins.seal.localSeq, localOriginal: next.localOriginal}
	var retiredRecoveryImage *originRecoveryImage
	defer func() {
		if retiredRecoveryImage != nil {
			_ = retiredRecoveryImage.close()
		}
	}()
	_, err = s.log.CommitPreparedBoundary(next.digest, next.floor, func(w mutationlog.WAL, entry mutationlog.Entry) error {
		if w != r || next.last != entry.Seq {
			return &mutationlog.DefiniteWALAbort{Cause: errors.New("Tarp snapshot and log frontiers differ")}
		}
		validate, beforeSelect := s.authorSnapshotSelector(ctx, func(active, staged uint64, snap *tarp.Snapshot) error {
			if err := check(); err != nil {
				return &mutationlog.DefiniteWALAbort{Cause: err}
			}
			if !prepared.tombstoneAdmission.IsZero() {
				if err := graphstore.VerifyVertexTombstoneAdmission(ctx, snap, staged, prepared.tombstoneAdmission); err != nil {
					return &mutationlog.DefiniteWALAbort{Cause: err}
				}
			}
			for _, owner := range prepared.pendingAdds {
				if err := verifySnapshotPendingSource(ctx, snap, staged, owner, prepared.pendingAddsAt); err != nil {
					return &mutationlog.DefiniteWALAbort{Cause: err}
				}
			}
			actual, err := r.readCut(snap, staged)
			if err != nil {
				return &mutationlog.DefiniteWALAbort{Cause: err}
			}
			if !projection.matchesCuts(active, staged) || actual != next ||
				!prepared.origins.seal.matches(projection.target, staged, actual) {
				return &mutationlog.DefiniteWALAbort{Cause: errors.New("Tarp snapshot publication cut changed")}
			}
			if err := r.verifySnapshotSearchSource(ctx, snap, staged, actual); err != nil {
				return &mutationlog.DefiniteWALAbort{Cause: err}
			}
			if projection.method == snapshotProjectionEdgeInsertion {
				rows, err := diskRows()
				if err == nil {
					err = rows.VerifySnapshotInsertedSources(ctx, snap, staged, projection.edgeInsertion)
				}
				if err != nil {
					return &mutationlog.DefiniteWALAbort{Cause: err}
				}
			}
			return nil
		})
		err := s.settleAuthorSnapshot(ctx, selectedRebuild.publish(ctx, projection.target, d4, validate, beforeSelect))
		if errors.Is(err, graphstore.ErrGenerationChanged) || errors.Is(err, graphstore.ErrGenerationGraphUnverified) ||
			errors.Is(err, graphstore.ErrGenerationServiceUnverified) {
			return &mutationlog.DefiniteWALAbort{Cause: err}
		}
		return err
	}, func(mutationlog.Entry) {
		graphStage.commit()
		if originStage != nil {
			originStage.Commit()
		}
		for _, cutoff := range prepared.origins.cutoffs {
			s.dropSnapshotPending(cutoff.origin, cutoff.seq)
		}
		for origin, evidence := range prepared.origins.pending {
			s.dropSnapshotPending(origin, evidence.cutoff)
		}
		clockStage.Commit()
		retiredRecoveryImage = prepared.origins.seal.publishRecovery(&r.recoveryOrigins, originWitness)
		r.acknowledgedOrigins.Store(&originWitness)
		r.snapshotOrigins.publish()
	})
	if err == nil && selectedRebuild != nil {
		// Keep the Core publication locks until the caller completes local
		// recovery. The Log lock has already been released.
		return selectedRebuild, nil
	}
	if err == nil && graphStage == nil {
		if projection.reusesDescriptors() {
			s.runtime.graph.EquivalentStorageGenerationPublished()
		} else {
			s.runtime.graph.StorageGenerationPublished()
		}
	}
	if err == nil {
		err = d4.acknowledge()
	}
	return nil, err
}

func (s *Executor) dropSnapshotPending(origin hlc.NodeID, cutoff uint64) {
	for seq := range s.pendingMutations[origin] {
		if seq <= cutoff {
			s.dropPending(origin, seq)
		}
	}
}

func verifySnapshotPendingSource(ctx context.Context, snap *tarp.Snapshot, generation uint64, owner snapshotAddSource, at time.Time) error {
	if at.IsZero() {
		return publicationGapError()
	}
	key, want, _ := owner.Source()
	rows, err := diskRows()
	if err != nil {
		return err
	}
	header, found, err := rows.GetEdge(snap, generation, key)
	if err != nil {
		return err
	}
	if !found {
		return publicationGapError()
	}
	if owner.CreatesBucket() {
		if !owner.MatchesHeader(header) {
			return publicationGapError()
		}
		for _, endpoint := range [...]string{key.Tail, key.Head} {
			meta, found, err := rows.GetVertexMetadata(snap, generation, endpoint)
			if err != nil {
				return err
			}
			if !found || !meta.Expiration.IsZero() {
				return publicationGapError()
			}
		}
	}
	if !cache.IsLiveAt(want.Source.Expiration, at) {
		if !owner.MatchesHeader(header) {
			return publicationGapError()
		}
		absent, err := rows.SourceAbsentAtOrder(ctx, snap, generation, key, want.ID, want.Source.HLC)
		if err != nil {
			return err
		}
		if !absent {
			return publicationGapError()
		}
		return nil
	}
	actual, found, err := rows.GetSource(snap, generation, key, want.ID)
	if err != nil {
		return err
	}
	if !found || !actual.Equal(want.Source) {
		return publicationGapError()
	}
	return nil
}

type tarpSnapshotBase struct {
	generation  uint64
	relay       tarpRelayCut
	graphDigest [32]byte
	equalGraph  bool
	projection  snapshotProjectionSelection
}

// Both native installers validate the staged graph and its active relay base
// on one physical Snapshot. Graph-only installs also hash the staged rows.
// Receipt installs bind their independently verified combined baseline digest.
func (r *tarpRelay) inspectSnapshotGraph(
	ctx context.Context, target *graphstore.Generation, compareGraph bool, inserts *graphstore.GraphSourceInsertions,
	compareChangedGraph func(*graphstore.ReadView, graphstore.GenerationRows, *tarpSnapshotBase) error,
) (tarpSnapshotBase, error) {
	var base tarpSnapshotBase
	inspect := func(active, staged graphstore.GenerationRows) error {
		base.generation = active.ID()
		base.projection.bind(target, active.ID())
		raw, err := active.ReadServiceRecord(ctx, tarpRelayManifest, admitTarpRelayManifest)
		if err != nil {
			return err
		}
		base.relay, err = decodeTarpRelayCut(raw, r.namespace, r.db.NodeID())
		if err != nil {
			return err
		}
		if !r.acknowledgesOrigins(base.relay) {
			return errInvalidTarpOriginProof
		}
		if base.relay.last >= math.MaxUint64-1 {
			return mutationlog.ErrSeqExhausted
		}
		if err := staged.VerifyGraphMetadata(ctx); err != nil {
			return err
		}
		if r.receiptPolicy == nil {
			var compare *graphstore.GenerationRows
			if compareGraph {
				compare = &active
			}
			base.graphDigest, base.equalGraph, err = tarpGenerationDigest(ctx, staged, base.relay.digest, compare, inserts)
		}
		return err
	}
	if compareChangedGraph == nil {
		err := target.Inspect(ctx, inspect)
		return base, err
	}
	err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		if err := inspect(active.Rows(), staged); err != nil || base.equalGraph {
			return err
		}
		return compareChangedGraph(active, staged, &base)
	})
	return base, err
}

func tarpGenerationDigest(ctx context.Context, rows graphstore.GenerationRows, previous [32]byte, compare *graphstore.GenerationRows, inserts *graphstore.GraphSourceInsertions) ([32]byte, bool, error) {
	h := sha256.New()
	h.Write([]byte("Lantern Tarp Snapshot 1"))
	h.Write(previous[:])
	write := func(row tarp.Entry) {
		for _, part := range [][]byte{row.Key, row.Value} {
			var size [8]byte
			binary.BigEndian.PutUint64(size[:], uint64(len(part)))
			h.Write(size[:])
			h.Write(part)
		}
	}
	var equal bool
	if compare != nil {
		var err error
		equal, err = rows.VisitRecordsComparingGraphWithSourceInsertions(ctx, *compare, inserts, write)
		if err != nil {
			return [32]byte{}, false, fmt.Errorf("hash Tarp snapshot: %w", err)
		}
	} else {
		for row, err := range rows.Records(ctx) {
			if err != nil {
				return [32]byte{}, false, fmt.Errorf("hash Tarp snapshot: %w", err)
			}
			write(row)
		}
	}
	var digest [32]byte
	h.Sum(digest[:0])
	return digest, equal, ctx.Err()
}

// stageTarpReceiptBaseline stores only the detached, verified candidate.
// The final cut rechecks receipt dominance, graph policy and origin continuity.
func (s *Executor) stageTarpReceiptBaseline(ctx context.Context, item preparedReceiptBaselineAttempt) (*tarpReceiptInstall, error) {
	active := item.capture.Receipts
	retired := item.capture.Retired
	if active.ClockHighWaterMillis != retired.ClockHighWaterMillis {
		return nil, mutationreceipt.ErrRetiredCatalogClockRollback
	}
	if len(retired.Epochs) != 0 {
		return nil, mutationreceipt.ErrInvalidRetiredCatalogSnapshot
	}
	if spool := item.capture.RetiredSpool; spool != nil && spool.highWater != active.ClockHighWaterMillis {
		return nil, mutationreceipt.ErrRetiredCatalogClockRollback
	}
	activePolicy := s.runtime.receipt.policy
	activePolicy.ClockHighWater = active.ClockHighWater()
	if err := mutationreceipt.ValidateCanonicalSnapshot(activePolicy, active); err != nil {
		return nil, fmt.Errorf("service: stage active receipt evidence: %w", err)
	}
	var cut tarpReceiptCut
	target, err := s.runtime.tarp.db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			target.Abort()
		}
	}()
	if err := target.InheritRetiredD4(ctx); err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		return nil, err
	}
	projection := snapshotProjectionSelection{method: snapshotProjectionDetached}
	projection.bind(target, 0)
	graph := item.candidate.Graph
	var tombstoneAdmission time.Time
	if item.candidate.PrepareGraph != nil {
		var at time.Time
		graph, at, err = item.candidate.PrepareGraph(ctx, target)
		if err != nil {
			return nil, err
		}
		if graph == nil || at.IsZero() {
			return nil, errors.New("service: incomplete prepared receipt graph")
		}
		// Physical expiry is a receiver-local Search floor outside the wire
		// Graph. Carry it into the staged cut before comparing raw rows.
		if err := target.InheritVertexExpiryWatermark(ctx); err != nil {
			return nil, receiptBaselineGraphStageError(ctx, err)
		}
		if err := target.BuildTombstoneDeadlines(ctx); err != nil {
			return nil, receiptBaselineGraphStageError(ctx, err)
		}
		tombstoneAdmission = at
		requiresSelected := s.runtime.receipt.requiresSelectedSnapshotGraph || s.runtime.graph.UsesSettledUnprojectedEdgeHeaders()
		var plannedGraph *snapshotProjectionSelection
		if !requiresSelected {
			plannedGraph, err = s.reusableReceiptGraph(ctx, rows, target, at)
			if err != nil {
				return nil, err
			}
		}
		if plannedGraph == nil {
			plannedGraph, err = s.prepareSelectedReceiptGraph(ctx, rows, target, at, requiresSelected)
			if err != nil {
				return nil, err
			}
		}
		if plannedGraph == nil {
			graph, err = s.runtime.graph.PrepareReceiptStorageSnapshotCandidate(ctx, graph, rows, target, at)
			if err != nil {
				return nil, err
			}
			if !graph.StorageBoundTo(target.Database()) {
				return nil, errors.New("service: prepared receipt graph lacks its target storage binding")
			}
		} else {
			projection = *plannedGraph
		}
	} else {
		graph, err = s.runtime.graph.PrepareReceiptStorageSnapshotCandidate(ctx, graph, rows, target, time.Time{})
		if err != nil {
			return nil, receiptBaselineGraphStageError(ctx, err)
		}
		if err := target.BuildTombstoneDeadlines(ctx); err != nil {
			return nil, receiptBaselineGraphStageError(ctx, err)
		}
	}
	projection.candidate = graph
	if err := preserveSnapshotPredecessorD4(ctx, target); err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	cut = tarpReceiptCut{epoch: active.Epoch, policy: active.PolicyFingerprint, highWater: active.ClockHighWaterMillis}
	if err := stageTarpActiveReceipts(ctx, target, activePolicy, &cut,
		receiptBaselineActiveRows(ctx, active, item.capture.ActiveSource)); err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	if spool := item.capture.RetiredSpool; spool != nil {
		if err := spool.stage(ctx, target, &cut); err != nil {
			return nil, err
		}
	}
	receiptSeal, err := sealTarpReceiptLedger(ctx, target, activePolicy, cut, s.runtime.tarp.namespace != "")
	if err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	originRows := receiptBaselineOriginRows(ctx, item.capture.Origins, item.capture.OriginSource)
	originProof, err := stageTarpOrigins(ctx, target, originRows)
	if err != nil {
		return nil, err
	}
	origins, err := s.runtime.tarp.sealStagedOrigins(ctx, target, tarpRelayCut{
		receipts: true, origins: item.capture.OriginCount(), originProof: originProof,
	}, false)
	if err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	ok = true
	return &tarpReceiptInstall{
		projection: projection, ledger: cut, origins: origins, receiptSeal: receiptSeal, tombstoneAdmission: tombstoneAdmission,
	}, nil
}

// A clean base can release its descriptors after a verified native selector.
// Receivers with a resident topology may also use detached recovery.
func (s *Executor) prepareSelectedReceiptGraph(
	ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex], target *graphstore.Generation, at time.Time, requiresSelected bool,
) (*snapshotProjectionSelection, error) {
	var planned *snapshotProjectionSelection
	err := target.InspectBase(ctx, func(active *graphstore.ReadView, _ graphstore.GenerationRows) error {
		if requiresSelected {
			if !s.runtime.graph.UsesSettledUnprojectedEdgeHeaders() {
				return errReceiptBaselineInstallDrift
			}
		} else {
			empty, err := active.Rows().EmptyGraph(ctx)
			if err != nil || empty {
				return err
			}
		}
		certified, err := s.runtime.graph.CertifyColdVertexSnapshotBase(ctx, rows, active)
		if err != nil {
			return s.snapshotShapeProbeError(ctx, err)
		}
		if certified.CanRebuildSelectedProjection(active) {
			planned = &snapshotProjectionSelection{
				method: snapshotProjectionReceiptSelectedRebuild, coldBase: certified, rebuildAt: at,
			}
			planned.bind(target, active.Generation)
		}
		return nil
	})
	if err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	if planned == nil {
		if requiresSelected {
			// The unchanged base owns a durable Edge partition. The final
			// selector requires its proof, so retry before materializing a
			// detached candidate that it would refuse.
			return nil, errReceiptBaselineInstallDrift
		}
		return nil, nil
	}
	seal := rows.SealStagedGraph
	if requiresSelected {
		// The native writer normalized this cut at the same time. Reject drift before
		// selection rather than relying on a materialized rebuild afterward.
		seal = rows.SealNormalizedStagedGraph
	}
	if err := seal(ctx, target, at); err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	return planned, nil
}

// reusableReceiptGraph compares and certifies the prepared Graph on one
// reserved cut. Drift retries before allocating a detached projection.
func (s *Executor) reusableReceiptGraph(
	ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex], target *graphstore.Generation, at time.Time,
) (*snapshotProjectionSelection, error) {
	var reused *snapshotProjectionSelection
	err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		var counts map[graphstore.EdgeKey[string]]int
		var resets *graphstore.SnapshotEdgeResets[string]
		var matches bool
		var err error
		if s.namespaceFormat != "" {
			// Native namespaced receipt staging accepts only protected
			// Edge frames. The complete raw proof keeps all other Graph
			// rows, including the Edge headers and endpoint metadata.
			counts, resets, matches, err = rows.CompareGraphSourceAppendsAndResets(ctx, staged, active.Rows(), at)
			if err != nil {
				return s.snapshotShapeProbeError(ctx, err)
			}
		} else {
			matches, err = staged.EqualGraph(ctx, active.Rows())
		}
		if err != nil {
			return s.snapshotGraphReuseProbeError(ctx, err)
		}
		var vertexReplacement *graphstore.GraphVertexReplacement[string]
		var edgeInsertion *graphstore.SnapshotEdgeInsertions[string]
		var edgeRemoval *graphstore.SnapshotEdgeRemoval[string]
		if !matches {
			if s.namespaceFormat != "" {
				var edits *graphstore.SnapshotGraphEdits[string]
				edits, err = rows.CompareSnapshotGraphEdits(ctx, active.Rows(), staged, at)
				if edits != nil {
					counts, vertexReplacement, resets, edgeInsertion = edits.Appends, edits.Vertices, edits.Resets, edits.Insertions
					edgeRemoval = edits.Removal
				}
			} else {
				vertexReplacement, err = rows.CompareGraphVertexReplacementShape(ctx, active.Rows(), staged, at)
			}
			if err != nil {
				return s.snapshotShapeProbeError(ctx, err)
			}
			if vertexReplacement == nil && edgeInsertion == nil && edgeRemoval == nil {
				return nil
			}
		}
		// Reuse skips detached recovery, so its staged metadata must
		// pass on the same pinned cut.
		if err := staged.VerifyGraphMetadata(ctx); err != nil {
			return err
		}
		certified, err := s.runtime.graph.CertifyColdVertexSnapshotBase(ctx, rows, active)
		if err != nil {
			return s.snapshotGraphReuseProbeError(ctx, err)
		}
		if !certified.CanReuseDescriptors(active) ||
			(vertexReplacement != nil || edgeInsertion != nil) && !certified.CanReuseVertexReplacementDescriptors(active) ||
			vertexReplacement != nil && vertexReplacement.ChangesVertexMembership() && !certified.CanReuseVertexMembershipDescriptors(active) {
			return nil
		}
		reuse := &snapshotProjectionSelection{
			method: snapshotProjectionEquivalent, coldBase: certified, vertexReplacement: vertexReplacement,
			edgeInsertion: edgeInsertion, edgeRemoval: edgeRemoval,
		}
		switch {
		case resets != nil:
			reuse.edgeReset, err = s.runtime.graph.PrepareSnapshotEdgeResetReuse(ctx, active.Database(), rows.Recovery(staged), resets, counts, at)
			if err != nil || reuse.edgeReset == nil {
				return err
			}
			reuse.method = snapshotProjectionReceiptReset
			if vertexReplacement != nil {
				reuse.method = snapshotProjectionReceiptVertexReset
			}
		case edgeInsertion != nil:
			reuse.method = snapshotProjectionEdgeInsertion
		case edgeRemoval != nil:
			reuse.method = snapshotProjectionReceiptEdgeRemoval
		case vertexReplacement != nil:
			reuse.method = snapshotProjectionVertexReplacement
		case len(counts) != 0:
			reuse.method = snapshotProjectionSourceAppends
		}
		if resets == nil && len(counts) != 0 {
			appends, err := s.runtime.graph.PrepareSnapshotAddedSourceReuse(ctx, active.Database(), rows.Recovery(staged), counts, at)
			if err != nil || appends == nil {
				return err
			}
			reuse.appends = appends
		}
		reuse.bind(target, active.Generation)
		reused = reuse
		return nil
	})
	if err != nil {
		return nil, receiptBaselineGraphStageError(ctx, err)
	}
	return reused, nil
}

func receiptBaselineGraphStageError(ctx context.Context, err error) error {
	if err != graphstore.ErrGenerationChanged {
		return err
	}
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	return errReceiptBaselineInstallDrift
}

func (s *Executor) snapshotShapeProbeError(ctx context.Context, err error) error {
	if errors.Is(err, graphstore.ErrInvalidRow) && !errors.Is(err, tarp.ErrUnhealthy) &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		// The optional comparison can encounter malformed active
		// rows which a valid detached replacement can repair.
		return ctx.Err()
	}
	return s.snapshotGraphReuseProbeError(ctx, err)
}

// A localized sealed DATA read failure can disqualify the optional reuse
// proof without fencing the database. The caller still has to complete
// normal detached recovery of every required staged row before selection.
func (s *Executor) snapshotGraphReuseProbeError(ctx context.Context, err error) error {
	if !errors.Is(err, tarp.ErrDataUnavailable) || errors.Is(err, tarp.ErrUnhealthy) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	return s.storageFault()
}

func stageTarpOrigins(ctx context.Context, target *graphstore.Generation, origins iter.Seq2[OriginState, error]) (tarpOriginProofRef, error) {
	stage := newTarpOriginStage(ctx, target)
	for state, err := range origins {
		if err != nil {
			return tarpOriginProofRef{}, err
		}
		if err := stage.add(state); err != nil {
			return tarpOriginProofRef{}, err
		}
	}
	return stage.finish()
}

type tarpReceiptInstall struct {
	projection         snapshotProjectionSelection
	ledger             tarpReceiptCut
	origins            tarpSealedOrigins
	receiptSeal        graphstore.GenerationServiceSeal
	tombstoneAdmission time.Time
}

func (s *Executor) publishTarpReceiptBaseline(
	ctx context.Context, stage *tarpReceiptInstall, marker receiptBaselineMarker,
	rebuild *selectedGraphSnapshotRebuild, release func(mutationlog.Entry),
) error {
	r := s.runtime.tarp
	if r.requiresOriginRecovery() {
		if err := stage.origins.checkRecovery(ctx, r, stage.projection.target); err != nil {
			if errors.Is(err, graphstore.ErrGenerationChanged) {
				err = errReceiptBaselineInstallDrift
			}
			return &mutationlog.DefiniteWALAbort{Cause: err}
		}
	}
	projection := stage.projection
	base, err := r.inspectSnapshotGraph(ctx, projection.target, false, nil, nil)
	if err != nil {
		if errors.Is(err, graphstore.ErrInvalidRow) || ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			// The hidden image was rejected before attempting the marker.
			return &mutationlog.DefiniteWALAbort{Cause: err}
		}
		return err
	}
	raw, err := marshalReceiptBaselineMarker(marker)
	if err != nil {
		return err
	}
	cut := tarpRelayCut{receipts: true, first: base.relay.last + 2, last: base.relay.last + 1, origins: stage.origins.count, floor: marker.RestoreFloor, digest: tarpEntryDigest(base.relay.digest, base.relay.last+1, raw), originProof: stage.origins.root,
		localOriginal: base.relay.localOriginal.carry(stage.origins.localSeq)}
	stage.ledger.endpoint = marker.RotatedGeneration
	stage.ledger.baselineDigest = marker.Digest
	err = projection.target.ApplyContext(ctx, func(gen uint64, b graphstore.Writer) error {
		r.stageSnapshotRelayCut(gen, b, cut)
		b.Put(tarpServiceKey(gen, tarpReceiptManifest), stage.ledger.encode())
		b.Put(tarpServiceKey(gen, tarpReceiptBaseline), raw)
		return s.stageSnapshotAuthority(ctx, gen, b)
	})
	if err != nil {
		return &mutationlog.DefiniteWALAbort{Cause: err}
	} // no active head changed
	d4 := &snapshotTombstonePublication{graph: r.graph, expected: r.graph.AppliedTombstoneWitnesses()}
	attempt, err := r.beginOriginWALAttempt(ctx)
	if err != nil {
		return err
	}
	defer func() { attempt.finish(err) }()
	attempt.prepared = tarpAcknowledgedOrigins{tarpOriginWitness: cut.originWitness(), localSeq: stage.origins.localSeq, localOriginal: cut.localOriginal}
	var retiredRecoveryImage *originRecoveryImage
	defer func() {
		if retiredRecoveryImage != nil {
			_ = retiredRecoveryImage.close()
		}
	}()
	_, err = s.log.CommitPreparedBoundary(marker, marker.RestoreFloor, func(w mutationlog.WAL, entry mutationlog.Entry) error {
		if w != r || entry.Seq != cut.last {
			return &mutationlog.DefiniteWALAbort{Cause: errors.New("Tarp receipt baseline position mismatch")}
		}
		validate, beforeSelect := s.authorSnapshotSelector(ctx, func(active, staged uint64, snap *tarp.Snapshot) error {
			if active != base.generation || !projection.matchesCuts(active, staged) {
				return graphstore.ErrGenerationChanged
			}
			if !stage.tombstoneAdmission.IsZero() {
				if err := graphstore.VerifyVertexTombstoneAdmission(ctx, snap, staged, stage.tombstoneAdmission); err != nil {
					return &mutationlog.DefiniteWALAbort{Cause: err}
				}
			}
			if !stage.origins.matches(projection.target, staged, cut) ||
				!stage.receiptSeal.Matches(projection.target, staged, tarpReceiptLedgerFamilies[:]...) {
				return &mutationlog.DefiniteWALAbort{Cause: graphstore.ErrGenerationServiceUnverified}
			}
			got, err := r.readCut(snap, staged)
			if err != nil {
				return err
			}
			ledger, err := readTarpReceiptCut(snap, staged)
			if err != nil {
				return err
			}
			if got != cut || ledger != stage.ledger {
				return errors.New("Tarp receipt baseline cut mismatch")
			}
			if err := r.verifySnapshotSearchSource(ctx, snap, staged, got); err != nil {
				return &mutationlog.DefiniteWALAbort{Cause: err}
			}
			if projection.edgeRemoval != nil {
				rows, err := diskRows()
				if err == nil {
					err = rows.VerifySnapshotEdgeRemoval(ctx, snap, staged, projection.edgeRemoval)
				}
				if err != nil {
					return &mutationlog.DefiniteWALAbort{Cause: err}
				}
			}
			if err := replication.CheckSnapshotAdmission(ctx); err != nil {
				return &mutationlog.DefiniteWALAbort{Cause: err}
			}
			return nil
		})
		err := s.settleAuthorSnapshot(ctx, rebuild.publish(ctx, projection.target, d4, validate, beforeSelect))
		if errors.Is(err, graphstore.ErrGenerationChanged) {
			return &mutationlog.DefiniteWALAbort{Cause: errReceiptBaselineInstallDrift}
		}
		if errors.Is(err, graphstore.ErrGenerationGraphUnverified) || errors.Is(err, graphstore.ErrGenerationServiceUnverified) {
			return &mutationlog.DefiniteWALAbort{Cause: err}
		}
		return err
	}, attempt.release(func(entry mutationlog.Entry) {
		release(entry)
		retiredRecoveryImage = stage.origins.publishRecovery(&r.recoveryOrigins, attempt.prepared)
	}))
	if err == nil && rebuild == nil {
		err = d4.acknowledge()
	}
	return err
}
