package dataruntime

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// ScanVertices walks the vertex keyspace in the requested key order (ascending
// by default, descending when Order is SCAN_ORDER_DESC — #898), returning a
// single page of vertices whose keys start with the request prefix. Empty
// prefix scans the whole keyspace.
//
// Pagination: the request limit is clamped to (0, ScanMaxLimit]; a zero or
// negative value falls back to ScanDefaultLimit. The opaque cursor is
// encoded once at the boundary so clients only ever round-trip bytes; see
// cursor.go. NextCursor is empty on the final page. The cursor is order-bound:
// replaying an ascending cursor under a descending scan (or vice versa) is
// rejected with InvalidArgument.
//
// The vertices slice preserves the requested order — clients that need a
// different order must sort downstream.
func (s *Executor) ScanVertices(ctx context.Context, in *pb.ScanVerticesRequest) (*pb.ScanVerticesResponse, error) {
	ctx = s.captureRequestPolicy(ctx)
	scan := s.requestPolicy(ctx).Scan
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	start := time.Now()
	limit := clampLimit(in.GetLimit(), scan.ScanDefaultLimit, scan.ScanMaxLimit)

	cursor, err := decodeCursor(in.GetCursor())
	if err != nil {
		if s.onValidationReject != nil {
			s.onValidationReject("bad_cursor")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// The cursor is order-bound (#898): its LastKey means "resume above" for
	// an ascending scan and "resume below" for a descending one, so replaying
	// it under the other order would silently skip or repeat rows. Reject the
	// mismatch instead.
	order, err := normalizeScanOrder(in.GetOrder())
	if err != nil {
		return nil, err
	}
	if len(in.GetCursor()) > 0 && cursor.Order != order {
		if s.onValidationReject != nil {
			s.onValidationReject("order_mismatch")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("scan vertices: cursor order does not match request order"))
	}
	vertices, after, err := s.readVertexPage(ctx, graphread.KeyPage{
		Prefix: in.GetPrefix(), After: cursor.LastKey, Limit: int(limit), Reverse: order == scanOrderDesc,
	})
	if err != nil {
		return nil, err
	}

	resp := &pb.ScanVerticesResponse{Vertices: vertices}
	if after != "" {
		resp.NextCursor = encodeCursor(scanCursor{LastKey: after, Order: order})
	}
	s.metrics.OnScan("ScanVertices", len(vertices), time.Since(start))
	return resp, nil
}

// ScanVertexKeys streams just the KEYS of vertices whose key starts with the
// request prefix, in the requested key order (ascending by default, descending
// when Order is SCAN_ORDER_DESC — #898) — the wire-efficient backing for the
// `keys` CLI verb (#674). It differs from ScanVertices in two ways:
//
//   - a non-empty prefix is REQUIRED (empty prefix → InvalidArgument), so
//     there is no whole-keyspace dump;
//   - it carries its OWN opaque cursor kind (decodeKeysCursor rejects cursors
//     minted by ScanVertices / ScanEdges with InvalidArgument).
//
// Limit clamping reuses the ScanVertices knobs (ScanDefaultLimit /
// ScanMaxLimit). Only the key string is collected, so vertex values are never
// materialised onto the wire.
func (s *Executor) ScanVertexKeys(ctx context.Context, in *pb.ScanVertexKeysRequest) (*pb.ScanVertexKeysResponse, error) {
	ctx = s.captureRequestPolicy(ctx)
	scan := s.requestPolicy(ctx).Scan
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if in.GetPrefix() == "" {
		if s.onValidationReject != nil {
			s.onValidationReject("empty_prefix")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("prefix is required"))
	}
	start := time.Now()
	limit := clampLimit(in.GetLimit(), scan.ScanDefaultLimit, scan.ScanMaxLimit)

	cursor, err := decodeKeysCursor(in.GetCursor())
	if err != nil {
		if s.onValidationReject != nil {
			s.onValidationReject("bad_cursor")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	order, err := normalizeScanOrder(in.GetOrder())
	if err != nil {
		return nil, err
	}
	if len(in.GetCursor()) > 0 && cursor.Order != order {
		if s.onValidationReject != nil {
			s.onValidationReject("order_mismatch")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("scan vertex keys: cursor order does not match request order"))
	}
	capture, materialization := s.projectedPageRead(ctx)
	defer func() { _ = materialization.settle(false) }()
	keys, after, err := graphread.ScanVertexKeys(ctx, borrowVertexRead(capture), graphread.KeyPage{
		Prefix: in.GetPrefix(), After: cursor.LastKey, Limit: int(limit), Reverse: order == scanOrderDesc,
	})
	if err != nil {
		return nil, err
	}

	resp := &pb.ScanVertexKeysResponse{Keys: keys}
	if after != "" {
		if err := materialization.reserveCursor(len(after)); err != nil {
			return nil, err
		}
		resp.NextCursor = encodeKeysCursor(scanKeysCursor{LastKey: after, Order: order})
	}
	if err := materialization.settle(true); err != nil {
		return nil, err
	}
	s.metrics.OnScan("ScanVertexKeys", len(keys), time.Since(start))
	return resp, nil
}

// CountVerticesByPrefix counts admitted keys live at the read's time sample.
func (s *Executor) CountVerticesByPrefix(ctx context.Context, in *pb.CountVerticesByPrefixRequest) (*pb.CountVerticesByPrefixResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	start := time.Now()
	n, err := graphread.CountVertices(ctx, borrowVertexRead(s.withProjectedCountRows), in.GetPrefix(), 0)
	if err != nil {
		return nil, err
	}
	s.metrics.OnScan("CountVerticesByPrefix", int(n), time.Since(start))
	return &pb.CountVerticesByPrefixResponse{Count: n}, nil
}

// DeleteVerticesByPrefix removes vertices matching the request prefix, up
// to limit (clamped to DeleteByPrefixMaxLimit; zero falls back to
// DeleteByPrefixDefaultLimit).
//
// When DryRun is set, no deletion happens — the response reports how many
// live, admitted vertices would be deleted, capped at the effective limit.
func (s *Executor) DeleteVerticesByPrefix(ctx context.Context, in *pb.DeleteVerticesByPrefixRequest) (*pb.DeleteVerticesByPrefixResponse, error) {
	ctx = s.captureRequestPolicy(ctx)
	scan := s.requestPolicy(ctx).Scan
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	start := time.Now()
	limit := clampLimit(in.GetLimit(), scan.DeleteByPrefixDefaultLimit, scan.DeleteByPrefixMaxLimit)

	if in.GetDryRun() {
		n, err := graphread.CountVertices(ctx, borrowVertexRead(s.withProjectedCountRows), in.GetPrefix(), uint64(limit))
		if err != nil {
			return nil, err
		}
		s.metrics.OnScan("DeleteVerticesByPrefix", int(n), time.Since(start))
		return &pb.DeleteVerticesByPrefixResponse{Deleted: n}, nil
	}
	deleted := 0
	if s.clock != nil {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			return nil, err
		}
		ts, tombExp, err := s.sampleDeleteStamp()
		if err != nil {
			return nil, err
		}
		var mutationOp *pb.MutationOp
		preflight := func(keys []string) error {
			mutationOp = vertexPrefixDeleteOp(keys)
			return s.preflightLocalGraphDeleteLocked(mutationOp, ts, tombExp)
		}
		var keys []string
		var owner *graphcache.StoredVertexAbsence[string, *pb.Vertex]
		var handled bool
		graph := s.cleanStoredGraphLocked()
		sparseReceipt := s.sparseReceiptVertexGraph()
		if limit != 0 && sparseReceipt != nil && graph == nil {
			return nil, publicationGapError()
		}
		cleanGraphOnly := graph != nil && !s.runtime.ReceiptsEnabled() &&
			s.namespaceFormat == keyspace.Version && graph.UsesSettledUnprojectedEdgeHeaders()
		if limit != 0 && (sparseReceipt != nil || cleanGraphOnly) {
			deleted, err := s.commitStoredVertexPrefixDelete(ctx, graph, in.GetPrefix(), limit, ts, tombExp, false, true)
			if err != nil {
				return nil, err
			}
			s.metrics.OnScan("DeleteVerticesByPrefix", deleted, time.Since(start))
			return &pb.DeleteVerticesByPrefixResponse{Deleted: uint64(deleted)}, nil
		}
		if graph == nil {
			graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
		}
		if graph != nil && limit != 0 {
			pending := s.publicationFaultCount != 0
			exactVertices, exactIncidence := true, true
			if pending {
				exactVertices, exactIncidence = s.prefixDeletePendingScope(ctx, in.GetPrefix())
			}
			if pending && exactVertices && !s.runtime.ReceiptsEnabled() && graph.UsesStorageKeyPrefixIndex() && graph.StorageBoundTo(s.runtime.GraphStore()) {
				deleted, err := s.commitStoredVertexPrefixDelete(ctx, graph, in.GetPrefix(), limit, ts, tombExp, true, exactIncidence)
				if err != nil {
					return nil, err
				}
				s.metrics.OnScan("DeleteVerticesByPrefix", deleted, time.Since(start))
				return &pb.DeleteVerticesByPrefixResponse{Deleted: uint64(deleted)}, nil
			}
			if !s.requiresNativeGraphStage() && !s.runtime.ReceiptsEnabled() && graph.StorageBoundTo(s.runtime.GraphStore()) &&
				exactVertices {
				deletePrefix := graph.TryOwnedPrefixDelete
				if exactIncidence {
					deletePrefix = graph.TryGraphOnlyPrefixDelete
				}
				keys, owner, handled, err = deletePrefix(ctx, in.GetPrefix(), limit, ts, tombExp, preflight)
			}
			if !s.requiresNativeGraphStage() && !handled && err == nil {
				if graph.OmitsPermanentIsolatedVertices() {
					return nil, prefixDeleteError(graphcache.ErrStoredVertexAbsencePending)
				}
				if !pending {
					keys, err = graph.DeleteByPrefixFromCommittedCut(ctx, in.GetPrefix(), limit, ts, tombExp, preflight)
					handled = true
				}
			}
		}
		if limit != 0 && s.requiresNativeGraphStage() {
			return nil, prefixDeleteError(graphcache.ErrStoredVertexAbsencePending)
		}
		if !handled && err == nil {
			if s.tombstoneTTL > 0 {
				keys, err = s.mutations.DeleteByPrefixHLCCheckedKeysWithPreflight(ctx, in.GetPrefix(), limit, ts, tombExp, preflight)
			} else {
				keys, err = s.mutations.DeleteByPrefixKeysWithPreflight(ctx, in.GetPrefix(), int(limit), preflight)
			}
		}
		if err != nil {
			return nil, prefixDeleteError(err)
		}
		deleted = len(keys)
		if deleted > 0 {
			effect, err := s.newLocalGraphDeleteEffectLocked(mutationOp, ts, tombExp, allAcceptedIndexes(deleted))
			if err != nil {
				return nil, err
			}
			if owner != nil {
				if tombExp.IsZero() {
					effect.vertexAbsence = owner
				} else {
					effect.ownedVertices = storedVertexTombstoneEffects(keys, graphstore.Floor{HLC: ts, Expiration: tombExp}, owner)
				}
			}
			if err := s.publishLocalGraphEffectLocked(effect); err != nil {
				return nil, err
			}
		}
	} else {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
			return nil, err
		}
		deleted = s.mutations.DeleteByPrefix(ctx, in.GetPrefix(), int(limit))
	}
	s.metrics.OnScan("DeleteVerticesByPrefix", deleted, time.Since(start))
	return &pb.DeleteVerticesByPrefixResponse{Deleted: uint64(deleted)}, nil
}

func (s *Executor) commitStoredVertexPrefixDelete(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time, overPending, exactIncidence bool) (int, error) {
	publication := stagedPublication{
		service: s,
		rollbackFreshVertex: !s.runtime.ReceiptsEnabled() &&
			(!overPending || s.hasCertifiedGraphOnlyVertexOwner(graph)),
	}
	defer publication.leave()
	visit := s.newGraphReadWork().charge(nil)
	admit := s.storedVertexPrefixDeleteAdmission(ts, expiration)
	var op *pb.MutationOp
	preflight := func(keys []string) error {
		op = vertexPrefixDeleteOp(keys)
		return s.preflightLocalGraphDeleteLocked(op, ts, expiration)
	}
	var keys []string
	var stage *graphcache.VertexDeleteTransaction[string, *pb.Vertex]
	var err error
	switch {
	case s.runtime.ReceiptsEnabled():
		if err := publication.enterOrigin(ctx); err != nil {
			return 0, err
		}
		keys, stage, err = graph.BeginStoredVertexPrefixDelete(ctx, prefix, limit, ts, expiration, visit, admit, preflight)
	case overPending:
		keys, stage, err = graph.BeginGraphOnlyVertexPrefixDeleteOverPending(ctx, prefix, limit, ts, expiration, visit, admit, preflight, exactIncidence)
	default:
		keys, stage, err = graph.BeginGraphOnlyVertexPrefixDelete(ctx, prefix, limit, ts, expiration, visit, admit, preflight)
	}
	if err != nil {
		return 0, prefixDeleteError(err)
	}
	if stage == nil {
		return 0, nil
	}
	publication.graph = stage
	effect, err := s.newLocalGraphDeleteEffectLocked(op, ts, expiration, stage.Result().AcceptedIndexes())
	if err != nil {
		return 0, err
	}
	if publication.originHeld {
		err = publication.publishLocalGraph(ctx, effect, ts, stage)
	} else {
		if !publication.rollbackFreshVertex {
			publication.requireExactVertexRepair = true
			effect.vertexAbsence = stage.StoredAbsence()
		}
		err = s.publishStagedLocalVertexWALLocked(ctx, effect, overPending, &publication)
	}
	if err != nil {
		return 0, err
	}
	return len(keys), nil
}

func (s *Executor) storedVertexPrefixDeleteAdmission(ts hlc.Timestamp, expiration time.Time) func(string) error {
	charge := s.storedPrefixDeleteAdmission(ts, expiration, 4) // MutationOp.delete_vertices
	return func(key string) error {
		return charge(protowire.SizeTag(1) + protowire.SizeBytes(len(key))) // DeleteVerticesRequest.keys
	}
}

func (s *Executor) storedEdgePrefixDeleteAdmission(ts hlc.Timestamp, expiration time.Time) func(graphcache.EdgeKey[string]) error {
	charge := s.storedPrefixDeleteAdmission(ts, expiration, 11) // MutationOp.delete_edges
	return func(key graphcache.EdgeKey[string]) error {
		width := proto.Size(&pb.EdgeKey{Tail: key.Tail, Head: key.Head})
		return charge(protowire.SizeTag(1) + protowire.SizeBytes(width)) // DeleteEdgesRequest.edges
	}
}

// Charge each selected key and its accepted index before retaining it,
// including the growing length prefixes. Final preflight still validates the
// complete mutation.
func (s *Executor) storedPrefixDeleteAdmission(ts hlc.Timestamp, expiration time.Time, arm protowire.Number) func(int) error {
	mutationHeader := proto.Size(s.newLocalDeleteMutationLocked(nil, ts, expiration))
	limit := 0
	if s.frames != nil {
		limit = s.frames.maxBytes
	}
	var retainedBytes, count int
	return func(itemBytes int) error {
		requestBytes := retainedBytes + itemBytes
		opBytes := protowire.SizeTag(arm) + protowire.SizeBytes(requestBytes)
		mutationBytes := mutationHeader + protowire.SizeTag(4) + protowire.SizeBytes(opBytes)
		proofReservation := 0
		if s.authorRelay() != nil {
			proofReservation = nativeRelayProofFrameBytes
		}
		if _, err := graphEffectBodySize("Delete", walwire.GraphHeaderSize+mutationBytes+proofReservation, graphDeleteEffectWALHeaderSize, graphEffectIndexBytes, count+1); err != nil {
			return publicationShapeError("Delete", err)
		}
		frameBytes := protowire.SizeTag(1) + protowire.SizeBytes(mutationBytes) + proofReservation
		if err := checkReplicationFrameSize(frameBytes, limit); err != nil {
			return publicationShapeError("Delete", s.replicationFrameCapacityError(err))
		}
		retainedBytes, count = requestBytes, count+1
		return nil
	}
}

func vertexPrefixDeleteOp(keys []string) *pb.MutationOp {
	return &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{
		DeleteVertices: &pb.DeleteVerticesRequest{Keys: keys},
	}}
}

// The pinned row walk can mask exact owned absences. A pending positive or
// an uncertified effect on an admitted key would change the victim census.
// Connected slot misses also require undisturbed incidence for those keys.
func (s *Executor) prefixDeletePendingScope(ctx context.Context, prefix string) (exactVertices, exactIncidence bool) {
	view := graphcache.AdmittedQueryView(ctx)
	admitted := func(key string) bool { return strings.HasPrefix(key, prefix) && view.Vertex(key) }
	covered := 0
	incidentEffect := false
	blocked := s.anyPendingGraphEffect(func(effect mutationlog.MutationOp) bool {
		covered++
		if owner := ownedVertexEffect(effect); owner != nil {
			return slices.ContainsFunc(owner.items, func(item storedVertexEffect) bool {
				return admitted(item.key) && (item.vertex != nil || owner.absence == nil)
			})
		}
		if desc, ok := effect.(*graphDeleteEffectEnvelope); ok && desc != nil && desc.vertexAbsence != nil {
			return false
		}
		m, ok := graphMutationFromLog(effect)
		if !ok {
			return true
		}
		keys, err := tarpMutationKeys(m)
		if err != nil {
			return true
		}
		switch op := effect.(type) {
		case *graphPutEffectEnvelope:
			if op.writesImplicitVertex(admitted) {
				return true
			}
			keys, err = graphOnlyPutStorageKeys(keys, op)
			if err != nil {
				return true
			}
		case *graphDeleteEffectEnvelope:
			keys = graphOnlyDeleteStorageKeys(keys, op)
		case *graphAddEffectEnvelope:
			keys = graphOnlyAddStorageKeys(keys, op)
		}
		incident := slices.ContainsFunc(keys.Edges, func(edge graphcache.EdgeKey[string]) bool {
			return admitted(edge.Tail) || admitted(edge.Head)
		})
		incidentEffect = incidentEffect || incident
		return slices.ContainsFunc(keys.Vertices, admitted) || !keys.SkipImplicitVertices && incident
	})
	exactVertices = !blocked && covered == s.publicationFaultCount
	return exactVertices, exactVertices && !incidentEffect
}

// DeleteEdgesByPrefix removes live edges whose tail key starts with
// TailPrefix AND whose head key starts with HeadPrefix, up to limit
// (clamped to DeleteByPrefixMaxLimit; zero falls back to
// DeleteByPrefixDefaultLimit). At least one prefix must be non-empty — an
// all-empty request is rejected with InvalidArgument so a bulk edge wipe is
// always explicitly scoped. Callers loop on the returned count until it
// reaches zero to drain a large matching set.
//
// When DryRun is set, no deletion happens — the response reports how many
// edges *would* be deleted, bounded by the same effective limit and the same
// live-visibility rules as the real delete.
func (s *Executor) DeleteEdgesByPrefix(ctx context.Context, in *pb.DeleteEdgesByPrefixRequest) (*pb.DeleteEdgesByPrefixResponse, error) {
	ctx = s.captureRequestPolicy(ctx)
	scan := s.requestPolicy(ctx).Scan
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	start := time.Now()
	if in.GetTailPrefix() == "" && in.GetHeadPrefix() == "" {
		if s.onValidationReject != nil {
			s.onValidationReject("empty_edge_prefix")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("delete edges by prefix: at least one of tail_prefix / head_prefix must be non-empty"))
	}
	limit := clampLimit(in.GetLimit(), scan.DeleteByPrefixDefaultLimit, scan.DeleteByPrefixMaxLimit)

	if in.GetDryRun() {
		n, err := graphread.CountEdges(ctx, borrowEdgeRead(s.withProjectedCountRows), in.GetTailPrefix(), in.GetHeadPrefix(), int(limit))
		if err != nil {
			return nil, err
		}
		s.metrics.OnScan("DeleteEdgesByPrefix", n, time.Since(start))
		return &pb.DeleteEdgesByPrefixResponse{Deleted: uint64(n)}, nil
	}

	var deleted int
	if s.clock != nil {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			return nil, err
		}
		// Share one commit HLC between the edge tombstones and the logged
		// mutation so a peer replaying this delete stamps the same watermark
		// the origin did (see DeleteEdges for the divergence this closes).
		ts, tombExp, err := s.sampleDeleteStamp()
		if err != nil {
			return nil, err
		}
		if limit != 0 {
			if graph, pending := s.storedEdgePrefixDeleteGraphLocked(ctx, in); graph != nil {
				deleted, err := s.commitStoredEdgePrefixDelete(ctx, graph, in, limit, ts, tombExp, pending)
				if err != nil {
					return nil, err
				}
				s.metrics.OnScan("DeleteEdgesByPrefix", deleted, time.Since(start))
				return &pb.DeleteEdgesByPrefixResponse{Deleted: uint64(deleted)}, nil
			}
		}
		// A native applied fault can reorder the next victim. Only the
		// qualified stored path above can proceed on that cut.
		if (limit != 0 && s.requiresNativeGraphStage()) || (s.runtime != nil && s.runtime.tarp != nil && s.publicationFaultCount != 0) {
			return nil, prefixDeleteError(graphcache.ErrStoredEdgePrefixOrder)
		}
		var mutationOp *pb.MutationOp
		preflight := func(keys []graphcache.EdgeKey[string]) error {
			mutationOp = edgePrefixDeleteOp(keys)
			return s.preflightLocalGraphDeleteLocked(mutationOp, ts, tombExp)
		}
		var keys []graphcache.EdgeKey[string]
		var removals graphcache.AppliedEdgeRemovals[string]
		if graph := s.graphFirstEdgeStorage(); limit != 0 && graph != nil && graph.UsesStorageKeyPrefixIndex() && graph.AppliedTombstoneWitnesses().Edge.Certified() {
			keys, removals, err = graph.DeleteEdgesByPrefixCapturingRemovals(ctx, in.GetTailPrefix(), in.GetHeadPrefix(), int(limit), ts, tombExp, preflight)
		} else if s.tombstoneTTL > 0 {
			keys, err = s.mutations.DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx, in.GetTailPrefix(), in.GetHeadPrefix(), int(limit), ts, tombExp, preflight)
		} else {
			keys, err = s.mutations.DeleteEdgesByPrefixKeysWithPreflight(ctx, in.GetTailPrefix(), in.GetHeadPrefix(), int(limit), preflight)
		}
		if err != nil {
			return nil, prefixDeleteError(err)
		}
		deleted = len(keys)
		if err := s.publishAppliedEdgePrefixDeleteLocked(mutationOp, ts, tombExp, deleted, removals); err != nil {
			return nil, err
		}
	} else {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
			return nil, err
		}
		deleted = s.mutations.DeleteEdgesByPrefix(ctx, in.GetTailPrefix(), in.GetHeadPrefix(), int(limit))
	}
	s.metrics.OnScan("DeleteEdgesByPrefix", deleted, time.Since(start))
	return &pb.DeleteEdgesByPrefixResponse{Deleted: uint64(deleted)}, nil
}

type edgePrefixPendingOrder struct {
	maskAbsences bool
	firstAdd     graphcache.EdgeKey[string]
	hasAdd       bool
}

func (s *Executor) storedEdgePrefixDeleteGraphLocked(ctx context.Context, in *pb.DeleteEdgesByPrefixRequest) (*graphcache.GraphCache[string, *pb.Vertex], edgePrefixPendingOrder) {
	graph := s.storedEdgeGraphLocked()
	var pending edgePrefixPendingOrder
	if graph == nil {
		graph = s.dirtyGraphOnlyStoredEdgeGraphLocked()
		if graph == nil {
			return nil, pending
		}
		var covered bool
		pending, covered = s.storedEdgePrefixPendingScope(ctx, in)
		if !covered {
			return nil, edgePrefixPendingOrder{}
		}
	}
	if !graph.UsesStorageKeyPrefixIndex() {
		return nil, edgePrefixPendingOrder{}
	}
	floorFree := s.tombstoneTTL <= 0
	if (floorFree && s.runtime.ReceiptsEnabled() && !graph.UsesSettledUnprojectedEdgeHeaders()) ||
		((floorFree || pending.maskAbsences || pending.hasAdd) && !graph.AppliedTombstoneWitnesses().Edge.Certified()) {
		return nil, edgePrefixPendingOrder{}
	}
	return graph, pending
}

// Exact Vertex absences only hide candidates. A protected Add can change its
// own candidate, so keep the earliest affected key in the admitted prefix.
// The evidence must account for every applied fault in the publication cut.
func (s *Executor) storedEdgePrefixPendingScope(ctx context.Context, in *pb.DeleteEdgesByPrefixRequest) (edgePrefixPendingOrder, bool) {
	scope := graphcache.AdmittedQueryView(ctx)
	var pending edgePrefixPendingOrder
	covered := 0
	blocked := s.anyPendingGraphEffect(func(effect mutationlog.MutationOp) bool {
		if edgePrefixOwnsVertexAbsences(effect) {
			covered++
			pending.maskAbsences = true
			return false
		}
		add, ok := effect.(*graphAddEffectEnvelope)
		if !ok || add == nil || add.ownedRows == nil || add.receiptBearing() {
			return true
		}
		covered++
		if add.ownedRows.WALOnly() {
			return false
		}
		if !add.GraphMutation().GetOp().GetNoEndpointCreation() {
			return true
		}
		acceptedAddEdgeMatches(add, func(key graphcache.EdgeKey[string]) bool {
			if strings.HasPrefix(key.Tail, in.GetTailPrefix()) && strings.HasPrefix(key.Head, in.GetHeadPrefix()) && scope.Edge(key.Tail, key.Head) &&
				(!pending.hasAdd || edgePrefixKeyBefore(key, pending.firstAdd)) {
				pending.firstAdd, pending.hasAdd = key, true
			}
			return false
		})
		return false
	})
	return pending, !blocked && covered == s.publicationFaultCount
}

func edgePrefixKeyBefore(a, b graphcache.EdgeKey[string]) bool {
	return a.Tail < b.Tail || a.Tail == b.Tail && a.Head < b.Head
}

func edgePrefixOwnsVertexAbsences(effect mutationlog.MutationOp) bool {
	if deleted, ok := effect.(*graphDeleteEffectEnvelope); ok && deleted != nil && deleted.vertexAbsence != nil {
		return true
	}
	owner := ownedVertexEffect(effect)
	return owner != nil && owner.absence != nil && len(owner.items) != 0 && !slices.ContainsFunc(owner.items, func(item storedVertexEffect) bool {
		return item.vertex != nil
	})
}

// The caller owns the publication write gate. Mutations, generation switches
// and storage GC cannot advance the selected cut between discovery and staging.
func (s *Executor) commitStoredEdgePrefixDelete(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], in *pb.DeleteEdgesByPrefixRequest, limit uint32, ts hlc.Timestamp, expiration time.Time, pending edgePrefixPendingOrder) (int, error) {
	if s.namespaceFormat == keyspace.Version && s.publicationFaultCount == 0 && pending == (edgePrefixPendingOrder{}) &&
		graph.UsesSettledUnprojectedEdgeHeaders() {
		return s.commitAdmittedStoredEdgePrefixDelete(ctx, graph, in, limit, ts, expiration)
	}
	var candidates []graphcache.EdgeKey[string]
	work := s.newGraphReadWork()
	err := s.captureGraphRows(ctx, func(read graphRead) error {
		read.graphReadWork = work
		var mask func(string) (bool, error)
		if pending.maskAbsences {
			mask = func(key string) (bool, error) {
				return graph.StoredEdgePrefixEndpointAbsent(ctx, read.cut, key)
			}
		}
		for edge, err := range read.scopedEdgesWithEndpointMask(ctx, in.GetTailPrefix(), in.GetHeadPrefix(), "", "", mask) {
			if err != nil {
				if errors.Is(err, graphcache.ErrStoredVertexAbsencePending) {
					return prefixDeleteError(err)
				}
				return projectedReadError(err)
			}
			candidates = append(candidates, graphcache.EdgeKey[string](edge.Key))
			if uint32(len(candidates)) == limit {
				break
			}
		}
		return rpcwire.ContextError(ctx.Err())
	})
	if err != nil {
		return 0, err
	}
	if pending.hasAdd &&
		(len(candidates) == 0 || uint32(len(candidates)) != limit || !edgePrefixKeyBefore(candidates[len(candidates)-1], pending.firstAdd)) {
		return 0, prefixDeleteError(graphcache.ErrStoredEdgePrefixOrder)
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	applied := pending.hasAdd || pending.maskAbsences && !expiration.IsZero()
	if applied && !graph.UsesUnprojectedEdgePrefixCandidates(candidates) {
		return s.commitStoredEdgePrefixReset(ctx, graph, candidates, ts, expiration)
	}

	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	publication := stagedPublication{service: s}
	defer publication.failClosedOnPanic()
	stage, err := graph.PrepareStoredEdgePrefixDelete(ctx, candidates, ts, expiration, applied && !expiration.IsZero())
	if err != nil {
		return 0, prefixDeleteError(err)
	}
	defer stage.Abort()

	// The limit counts live candidates before causal filtering. The replicated
	// operation contains only the accepted identities in their original order.
	accepted := candidates[:0]
	for i, outcome := range stage.Result() {
		if outcome.Accepted {
			accepted = append(accepted, candidates[i])
		}
	}
	return publication.commitStoredEdgePrefixDelete(ctx, stage, accepted, ts, expiration)
}

func (s *Executor) commitAdmittedStoredEdgePrefixDelete(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], in *pb.DeleteEdgesByPrefixRequest, limit uint32, ts hlc.Timestamp, expiration time.Time) (int, error) {
	rows, err := diskRows()
	if err != nil {
		return 0, graphReadError(err)
	}
	scope := graphcache.AdmittedQueryView(ctx)
	work := s.newGraphReadWork()
	scan := func(view *graphstore.ReadView, now time.Time) iter.Seq2[graphstore.FoldedEdge[string], error] {
		read := graphRead{cut: view, rows: rows, now: now, scope: scope, graphReadWork: work}
		return func(yield func(graphstore.FoldedEdge[string], error) bool) {
			for edge, err := range read.scopedEdges(ctx, in.GetTailPrefix(), in.GetHeadPrefix(), "", "") {
				if !yield(edge, projectedReadError(err)) {
					return
				}
			}
		}
	}
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	publication := stagedPublication{service: s}
	defer publication.failClosedOnPanic()
	accepted, stage, err := graph.PrepareAdmittedStoredEdgePrefixDelete(ctx, limit, ts, expiration, scan, s.storedEdgePrefixDeleteAdmission(ts, expiration))
	if err != nil {
		return 0, prefixDeleteError(err)
	}
	if stage == nil {
		return 0, rpcwire.ContextError(ctx.Err())
	}
	defer stage.Abort()
	return publication.commitStoredEdgePrefixDelete(ctx, stage, accepted, ts, expiration)
}

func (p *stagedPublication) commitStoredEdgePrefixDelete(ctx context.Context, stage *graphcache.EdgeDeleteTransaction[string, *pb.Vertex], accepted []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time) (int, error) {
	if len(accepted) == 0 {
		return 0, rpcwire.ContextError(ctx.Err())
	}
	op := edgePrefixDeleteOp(accepted)
	if err := p.service.preflightLocalGraphDeleteLocked(op, ts, expiration); err != nil {
		return 0, err
	}
	if err := p.commitLocalStoredDelete(ctx, stage, op, ts, expiration, allAcceptedIndexes(len(accepted))); err != nil {
		return 0, err
	}
	return len(accepted), nil
}

func (s *Executor) commitStoredEdgePrefixReset(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], candidates []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time) (int, error) {
	retainAfterRefusal := !s.requiresNativeGraphStage()
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	publication := stagedPublication{service: s}
	defer publication.failClosedOnPanic()
	stage, outcomes, err := graph.PrepareStoredEdgePrefixReset(ctx, candidates, ts, expiration)
	if err != nil {
		return 0, prefixDeleteError(err)
	}
	if stage == nil {
		return 0, rpcwire.ContextError(ctx.Err())
	}
	defer stage.Abort()
	accepted := candidates[:0]
	for i, outcome := range outcomes {
		if outcome.Accepted {
			accepted = append(accepted, candidates[i])
		}
	}
	op := edgePrefixDeleteOp(accepted)
	if err := s.preflightLocalGraphDeleteLocked(op, ts, expiration); err != nil {
		return 0, err
	}
	effect, err := s.newLocalGraphDeleteEffectLocked(op, ts, expiration, allAcceptedIndexes(len(accepted)))
	if err != nil {
		return 0, err
	}
	retained, err := publication.commitEdgeReset(ctx, stage, effect, ts, retainAfterRefusal)
	if err != nil {
		if len(retained) != 0 {
			effect.ownedReset = retained
			return 0, s.retainLocalGraphPublicationLocked(effect.GraphMutation(), effect, nil, err)
		}
		return 0, err
	}
	if s.onAppend != nil {
		s.onAppend()
	}
	return len(accepted), nil
}

func (s *Executor) publishAppliedEdgePrefixDeleteLocked(op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, count int, removals graphcache.AppliedEdgeRemovals[string]) error {
	if count == 0 {
		return nil
	}
	effect, err := s.newLocalGraphDeleteEffectLocked(op, ts, expiration, allAcceptedIndexes(count))
	if err != nil {
		return err
	}
	effect.edgeRemovals = removals
	return s.publishLocalGraphEffectLocked(effect)
}

func edgePrefixDeleteOp(keys []graphcache.EdgeKey[string]) *pb.MutationOp {
	edges := make([]*pb.EdgeKey, len(keys))
	for i, key := range keys {
		edges[i] = &pb.EdgeKey{Tail: key.Tail, Head: key.Head}
	}
	return &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: &pb.DeleteEdgesRequest{Edges: edges}}}
}

func prefixDeleteError(err error) error {
	if errors.Is(err, graphcache.ErrStoredVertexAbsencePending) ||
		errors.Is(err, graphcache.ErrStoredVertexPutPreimage) ||
		errors.Is(err, graphcache.ErrStoredEdgePrefixPreimage) ||
		errors.Is(err, graphcache.ErrStoredEdgePrefixOrder) {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return rpcwire.ContextError(err)
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return err
	}
	return writeError(err)
}

// clampLimit applies the standard "0 means default, otherwise cap at max"
// rule used by the prefix RPCs. Centralising it keeps the three handlers
// readable and the rule trivially unit-testable.
func clampLimit(requested, def, max uint32) uint32 {
	if requested == 0 {
		requested = def
	}
	if requested > max {
		requested = max
	}
	return requested
}

// scanOrder* are the compact order codes stored in a scan cursor (#898).
// They are deliberately non-zero so an omitted cursor field (zero) is
// distinguishable and can be normalised to ascending for legacy cursors.
const (
	scanOrderAsc  uint8 = 1
	scanOrderDesc uint8 = 2
)

// normalizeScanOrder applies the ascending default to an omitted direction.
func normalizeScanOrder(order pb.ScanOrder) (uint8, error) {
	switch order {
	case pb.ScanOrder_SCAN_ORDER_UNSPECIFIED, pb.ScanOrder_SCAN_ORDER_ASC:
		return scanOrderAsc, nil
	case pb.ScanOrder_SCAN_ORDER_DESC:
		return scanOrderDesc, nil
	default:
		return 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid scan order"))
	}
}

// ScanEdges walks the edge keyspace in ascending (tail, head) order,
// returning a single page of edges whose tail key starts with TailPrefix
// AND whose head key starts with HeadPrefix. Either prefix may be empty.
//
// Pagination shares the ScanVertices limits (clamped to (0,
// ScanMaxLimit]; zero falls back to ScanDefaultLimit). The opaque cursor
// encodes (LastTail, LastHead) — wire-incompatible with the vertex
// cursor on purpose so the two pagination streams cannot be swapped.
//
// Durable serving seeks tail and head ranges on the selected Edge rows
// and verifies endpoint liveness and the ordered Source fold there.
func (s *Executor) ScanEdges(ctx context.Context, in *pb.ScanEdgesRequest) (*pb.ScanEdgesResponse, error) {
	ctx = s.captureRequestPolicy(ctx)
	scan := s.requestPolicy(ctx).Scan
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	start := time.Now()
	limit := clampLimit(in.GetLimit(), scan.ScanDefaultLimit, scan.ScanMaxLimit)

	cursor, err := decodeEdgesCursor(in.GetCursor())
	if err != nil {
		if s.onValidationReject != nil {
			s.onValidationReject("bad_cursor")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	capture, materialization := s.projectedPageRead(ctx)
	defer func() { _ = materialization.settle(false) }()
	edges, after, err := graphread.ScanEdges(ctx, borrowEdgeRead(capture), graphread.EdgePage{
		TailPrefix: in.GetTailPrefix(),
		HeadPrefix: in.GetHeadPrefix(),
		After:      graphcache.EdgeKey[string]{Tail: cursor.LastTail, Head: cursor.LastHead},
		Limit:      int(limit),
	}, edgeReadResult)
	if err != nil {
		return nil, err
	}
	resp := &pb.ScanEdgesResponse{Edges: edges}
	if after.Tail != "" || after.Head != "" {
		if err := materialization.reserveCursor(len(after.Tail) + len(after.Head)); err != nil {
			return nil, err
		}
		resp.NextCursor = encodeEdgesCursor(scanEdgesCursor{LastTail: after.Tail, LastHead: after.Head})
	}
	if err := materialization.settle(true); err != nil {
		return nil, err
	}
	s.metrics.OnScan("ScanEdges", len(edges), time.Since(start))
	return resp, nil
}
