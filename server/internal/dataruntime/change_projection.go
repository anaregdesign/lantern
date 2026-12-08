package dataruntime

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/security"
	"google.golang.org/protobuf/proto"
)

const maxChangeFrameBytes = 1 << 20
const changeCursorWireReserve = changeCursorPlainBytes + 64

// changeProjection owns immutable compiled scopes for one stream. All expensive
// projection and live-image sampling occur outside the log dispatcher lock.
type changeProjection struct {
	svc             *Executor
	prefix          string
	value           bool
	vertices, edges *security.Scope
	access          *security.Access
}

func newChangeProjection(svc *Executor, req *pb.WatchChangesRequest, access *security.Access) *changeProjection {
	p := &changeProjection{svc: svc, prefix: req.GetPrefix(), value: req.GetProjection() == pb.ChangeProjection_CHANGE_PROJECTION_VALUE}
	if access != nil {
		p.access = access
		p.vertices = changeScope(access, req.GetProjection(), false)
		p.edges = changeScope(access, req.GetProjection(), true)
	}
	return p
}

func (p *changeProjection) vertex(ctx context.Context, physical string, charge func(int) error) (*pb.ChangeInvalidation, error) {
	logical, allowed := changeLogicalKey(physical, p.prefix, p.vertices)
	if !allowed {
		return nil, nil
	}
	item := &pb.ChangeInvalidation{Identity: &pb.ChangeInvalidation_VertexKey{VertexKey: logical}}
	if p.value {
		// This is a current local image, never the original hidden batch or
		// receipt result. Natural TTL absence needs no synthetic Delete event.
		if err := p.withCommittedRows(ctx, func(read graphRead) error {
			var vertex *pb.Vertex
			var found bool
			if read.cut == nil {
				vertex, found = p.svc.cache.GetVertex(physical)
			} else {
				var err, refused error
				var beforeRead func(int) error
				if charge != nil {
					beforeRead = func(bytes int) error {
						refused = charge(bytes)
						return refused
					}
				}
				vertex, found, err = read.rows.VertexAtWithReadCharge(read.cut.Rows(), physical, read.now, beforeRead)
				if err != nil {
					if refused != nil && errors.Is(err, refused) {
						return refused
					}
					return graphReadError(err)
				}
			}
			if !found {
				return nil
			}
			if vertex == nil {
				vertex = &pb.Vertex{Key: physical, Value: &pb.Vertex_Nil{Nil: true}}
			}
			if proto.Size(vertex) > maxChangeFrameBytes-changeCursorWireReserve {
				return changeGapError() // The requested VALUE projection cannot represent this image.
			}
			if read.cut == nil {
				vertex = detachedGraphVertex(vertex)
			}
			vertex.Key = logical
			item.CurrentImage = &pb.ChangeInvalidation_Vertex{Vertex: vertex}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return item, ctx.Err()
}

func (p *changeProjection) edge(ctx context.Context, physical *pb.EdgeKey, reserve func(uint64) error) (*pb.ChangeInvalidation, error) {
	tail, tailAllowed := changeLogicalKey(physical.GetTail(), p.prefix, p.edges)
	head, headAllowed := changeLogicalKey(physical.GetHead(), p.prefix, p.edges)
	if !tailAllowed || !headAllowed {
		return nil, nil
	}
	if p.access != nil && (!p.access.AllowsEdge(security.EdgeRead, tail, head) || !p.access.AllowsEdgeAction(security.CDCIdentity, tail, head) ||
		p.value && !p.access.AllowsEdgeAction(security.CDCValue, tail, head)) {
		return nil, nil
	}
	item := &pb.ChangeInvalidation{Identity: &pb.ChangeInvalidation_EdgeKey{EdgeKey: &pb.EdgeKey{Tail: tail, Head: head}}}
	if p.value {
		if err := p.withCommittedRows(ctx, func(read graphRead) error {
			physicalKey := graphcache.EdgeKey[string]{Tail: physical.GetTail(), Head: physical.GetHead()}
			var detail graphcache.EdgeDetail
			if read.cut == nil {
				details := read.backend.GetEdgeDetails([]graphcache.EdgeKey[string]{physicalKey})
				if len(details) != 1 {
					return changeInvalidSource()
				}
				detail = details[0]
			} else {
				var charge func(int) error
				if reserve != nil {
					if err := ctx.Err(); err != nil {
						return rpcwire.ContextError(err)
					}
					// Quote the probe and seek backing before encoding either endpoint.
					// Each admitted row overlaps that workspace, not other Sources.
					foldKeys := edgeFoldKeyCopies * (uint64(len(physicalKey.Tail)) + uint64(len(physicalKey.Head)))
					if err := reserve(foldKeys); err != nil {
						return err
					}
					charge = func(n int) error {
						return reserve(foldKeys + vertexFetchFactor*uint64(n))
					}
				}
				var err error
				detail, err = read.rows.OrderedEdgeAtWithReadCharge(ctx, read.cut.Rows(), graphstore.EdgeKey[string](physicalKey), read.now, charge)
				if err != nil {
					return projectedReadError(err)
				}
			}
			if detail.Found {
				logicalKey := graphcache.EdgeKey[string]{Tail: tail, Head: head}
				item.CurrentImage = &pb.ChangeInvalidation_Edge{Edge: edgeReadResult(logicalKey, detail)}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return item, ctx.Err()
}

// Keep each current image within its existing one-shot publication check.
// A durable runtime resolves it from the selected storage rows in that cut.
func (p *changeProjection) withCommittedRows(ctx context.Context, capture func(graphRead) error) error {
	err := p.svc.withCommittedView(func() error {
		return p.svc.captureGraphRows(ctx, capture)
	})
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		return changeSourceError(err)
	}
	return rpcwire.ContextError(err)
}

func changeFrameError() error {
	return connect.NewError(connect.CodeResourceExhausted, errors.New("change frame capacity exceeded; rebootstrap required"))
}

func (p *changeProjection) project(ctx context.Context, mutation *pb.Mutation, advance func(bool) ([]byte, error), send func(*pb.WatchChangesResponse) error) error {
	workspace := requestbudget.ResponseWorkspaceFrom(ctx)
	if !p.value || p.svc.runtime.GraphStore() == nil || workspace.Reserve == nil || workspace.Finish == nil {
		return p.projectMutation(ctx, mutation, advance, send, requestbudget.ResponseMaterializationFrom(ctx))
	}
	err := p.projectMutation(ctx, mutation, advance, send, workspace.Reserve)
	// Even an intermediate Send can hold both the frame and the next image.
	// Return the credit only after all projection and Send state unwinds.
	finishErr := workspace.Finish(0)
	if err != nil {
		return err
	}
	return finishErr
}

// At most one visible frame plus the existing bounded identity chunk is held.
// Hidden items and original chunk indexes cannot change visible metadata. An
// error after earlier frames has no cursor: replay may duplicate invalidations.
func (p *changeProjection) projectMutation(ctx context.Context, mutation *pb.Mutation, advance func(bool) ([]byte, error), send func(*pb.WatchChangesResponse) error, reserve requestbudget.ResponseMaterialization) error {
	var pending *pb.WatchChangesResponse
	frameSize := 0
	var reserveImage func(uint64) error
	var chargeVertex func(int) error
	if p.value && reserve != nil {
		reserveImage = func(work uint64) error {
			// A current-image read can overlap the pending frame. The
			// renderer drops that frame after sending, so each lookup only
			// borrows space for the frame it can still retain.
			retained := vertexRetainedFactor*uint64(frameSize) + vertexPositionBytes*uint64(len(pending.GetInvalidations()))
			return reserve(retained + vertexPositionBytes + work)
		}
		chargeVertex = func(n int) error {
			return reserveImage(vertexFetchFactor * uint64(n))
		}
	}
	add := func(item *pb.ChangeInvalidation) error {
		if item == nil {
			return nil
		}
		itemSize := proto.Size(&pb.WatchChangesResponse{Invalidations: []*pb.ChangeInvalidation{item}})
		if itemSize+changeCursorWireReserve > maxChangeFrameBytes {
			return changeGapError()
		}
		if pending != nil && (len(pending.Invalidations) == maxIdentityChunkItems || frameSize+itemSize+changeCursorWireReserve > maxChangeFrameBytes) {
			if err := send(pending); err != nil {
				return err
			}
			pending, frameSize = nil, 0
		}
		if pending == nil {
			pending = &pb.WatchChangesResponse{}
		}
		pending.Invalidations = append(pending.Invalidations, item)
		frameSize += itemSize
		return nil
	}
	emit := func(frame *pb.SubscribeResponse) error {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		chunk := frame.GetIdentityChunk()
		for _, key := range chunk.GetVertexKeys() {
			item, err := p.vertex(ctx, key, chargeVertex)
			if err != nil {
				return err
			}
			if err := add(item); err != nil {
				return err
			}
		}
		for _, key := range chunk.GetEdgeKeys() {
			item, err := p.edge(ctx, key, reserveImage)
			if err != nil {
				return err
			}
			if err := add(item); err != nil {
				return err
			}
		}
		return nil
	}
	var outputErr error
	if err := projectMutationIdentities(mutation, func(frame *pb.SubscribeResponse) error {
		outputErr = emit(frame)
		return outputErr
	}); err != nil {
		if outputErr != nil {
			return outputErr
		}
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			// A predicate-shaped legacy mutation cannot prove its victims.
			return changeGapError()
		}
		return changeInvalidSource()
	}
	cursor, err := advance(pending != nil)
	if err != nil {
		return err
	}
	if pending == nil {
		return nil // Hidden-only progress appears only on the fixed heartbeat.
	}
	pending.Cursor = cursor
	if proto.Size(pending) > maxChangeFrameBytes {
		return changeFrameError()
	}
	return send(pending)
}
