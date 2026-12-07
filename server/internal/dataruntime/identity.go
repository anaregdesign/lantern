package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

const (
	maxIdentityChunkItems = 1024
	maxIdentityFrameBytes = 1 << 20
)

func parseOriginCursor(raw map[string]uint64) (map[string]uint64, error) {
	cursor := make(map[string]uint64, len(raw))
	for origin, next := range raw {
		decoded, err := hex.DecodeString(origin)
		if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != origin || zeroNodeID(decoded) || next == 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid Subscribe cursor origin/seq %q:%d", origin, next))
		}
		cursor[origin] = next
	}
	return cursor, nil
}

// retainedResumeStart proves that every requested mutation through the
// published frontier is resident and finds the first local sequence to replay.
// A verified Snapshot may jump an origin cutoff without inserting the missing
// entries. Track only origins with retained entries, then check the frontier
// one row at a time. Callers hold the publication cut and supply the live tail.
func retainedResumeStart(ctx context.Context, cursor map[string]uint64, retained iter.Seq[mutationlog.Entry], liveStart uint64, visitFrontier func(func(OriginState) error) error) (uint64, error) {
	start, check, err := prepareRetainedResume(ctx, cursor, retained, liveStart)
	if err != nil {
		return 0, err
	}
	if err := visitFrontier(check); err != nil {
		return 0, err
	}
	return start, nil
}

// prepareRetainedResume builds the retained prefixes independently of the
// Origin scan so a caller can finish certifying the frontier before acting
// on any replay rejection.
func prepareRetainedResume(ctx context.Context, cursor map[string]uint64, retained iter.Seq[mutationlog.Entry], liveStart uint64) (uint64, func(OriginState) error, error) {
	prefixes := make(map[hlc.NodeID]retainedPrefix)
	start, err := scanRetainedResume(ctx, cursor, retained, liveStart, func(id hlc.NodeID, want, seq uint64) {
		prefix, ok := prefixes[id]
		if !ok {
			prefix.next = want
		}
		prefix.add(seq)
		prefixes[id] = prefix
	})
	if err != nil {
		return 0, nil, err
	}
	check := func(state OriginState) error {
		want := retainedCursorNext(cursor, state.Origin)
		prefix, ok := prefixes[state.Origin]
		if !ok {
			prefix.next = want
		}
		return prefix.check(state.Origin, state.LastSeq, want)
	}
	return start, check, nil
}

func scanRetainedResume(ctx context.Context, cursor map[string]uint64, retained iter.Seq[mutationlog.Entry], liveStart uint64, visit func(id hlc.NodeID, want, seq uint64)) (uint64, error) {
	start := liveStart
	for entry := range retained {
		if err := ctx.Err(); err != nil {
			return 0, rpcwire.ContextError(err)
		}
		id, seq, ok := retainedOrigin(entry)
		if !ok || seq == 0 {
			return 0, connect.NewError(connect.CodeInternal, fmt.Errorf("subscription found malformed log entry %d", entry.Seq))
		}
		want := retainedCursorNext(cursor, id)
		if seq < want {
			continue
		}
		if start == liveStart {
			start = entry.Seq
		}
		visit(id, want, seq)
	}
	return start, nil
}

type retainedPrefix struct {
	next uint64
	gap  uint64
}

func (p *retainedPrefix) add(seq uint64) {
	if p.gap != 0 {
		return
	}
	if seq == p.next {
		p.next++
	} else {
		p.gap = seq
	}
}

func (p retainedPrefix) check(origin hlc.NodeID, last, want uint64) error {
	if last == math.MaxUint64 {
		return retainedResumeExhausted(origin)
	}
	if want > last {
		return nil
	}
	if p.gap != 0 {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("gapped: origin %x needs seq %d, retained seq %d", origin[:], p.next, p.gap))
	}
	if p.next != last+1 {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("gapped: origin %x needs seq %d through %d", origin[:], p.next, last))
	}
	return nil
}

func retainedResumeExhausted(origin hlc.NodeID) error {
	return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("resume cursor exhausted for origin %x", origin[:]))
}

type nativeRetainedResumeProof struct {
	available, needed uint64
	exhausted         hlc.NodeID
}

// resume joins the ordered, certified frontier to the native relay ring
// under the caller's publication cut.
// Each retained (Origin, seq) is unique and at or below its selected terminal:
// WAL publication advances that Origin by one, restart verifies the retained
// sequences and terminals, and Snapshot publication clears the previous ring.
// Thus the qualifying references are a subset of the requested positions;
// equality of their counts proves coverage without storing any Origin prefix.
func (p *nativeRetainedResumeProof) resume(ctx context.Context, cursor map[string]uint64, retained iter.Seq[mutationlog.Entry], liveStart uint64, visitFrontier func(func(OriginState) error) error) (uint64, error) {
	start, err := scanRetainedResume(ctx, cursor, retained, liveStart, func(hlc.NodeID, uint64, uint64) { p.available++ })
	if err != nil {
		return 0, err
	}
	// At most the ring's int-sized length can qualify. One more than the
	// available count is enough to prove a gap without overflowing the sum.
	limit := p.available + 1
	if err := visitFrontier(func(state OriginState) error {
		if p.needed == limit || p.exhausted != (hlc.NodeID{}) {
			return nil // Still certify the rest of the selected frontier.
		}
		if state.LastSeq == math.MaxUint64 {
			p.exhausted = state.Origin
		} else if want := retainedCursorNext(cursor, state.Origin); want <= state.LastSeq {
			p.needed += min(state.LastSeq-want+1, limit-p.needed)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if p.exhausted != (hlc.NodeID{}) && p.needed != 0 {
		// A gap in an earlier Origin still takes precedence over exhaustion.
		// Only this exceptional case needs another pass over the bounded ring.
		p.available = 0
		if _, err := scanRetainedResume(ctx, cursor, retained, liveStart, func(id hlc.NodeID, _, _ uint64) {
			if bytes.Compare(id[:], p.exhausted[:]) < 0 {
				p.available++
			}
		}); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, rpcwire.ContextError(err)
	}
	switch {
	case p.needed > p.available:
		return 0, connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped: origin history is not fully retained"))
	case p.exhausted != (hlc.NodeID{}):
		return 0, retainedResumeExhausted(p.exhausted)
	case p.needed < p.available:
		return 0, connect.NewError(connect.CodeDataLoss, errors.New("retained references exceed the certified Origin frontier"))
	default:
		return start, nil
	}
}

func (s *Replication) retainedResumeStartAtCut(ctx context.Context, cursor map[string]uint64, liveStart uint64) (uint64, error) {
	visitFrontier := func(visit func(OriginState) error) error {
		return visitOriginsAtCut(ctx, s.origins, visit)
	}
	if relay := s.signedSubscriptionRelay(ctx); relay != nil && relay.requiresOriginRecovery() {
		var proof nativeRetainedResumeProof
		return proof.resume(ctx, cursor, s.log.RetainedReferences(), liveStart, visitFrontier)
	}
	return retainedResumeStart(ctx, cursor, retainedResumeEntries(s.log, s.runtime), liveStart, visitFrontier)
}

func retainedResumeEntries(log *mutationlog.Log, runtime *ServingRuntime) iter.Seq[mutationlog.Entry] {
	if runtime != nil && runtime.tarp != nil {
		// The Tarp relay publishes compact references whose origin needs no
		// application callback or storage read while the Log lock is held.
		return log.RetainedReferences()
	}
	return slices.Values(log.RetainedEntries())
}

func retainedCursorNext(cursor map[string]uint64, origin hlc.NodeID) uint64 {
	var encoded [2 * len(origin)]byte
	hex.Encode(encoded[:], origin[:])
	return cursorNext(cursor, string(encoded[:]))
}

func cursorNext(cursor map[string]uint64, origin string) uint64 {
	if next := cursor[origin]; next != 0 {
		return next
	}
	return 1
}

// subscribeIdentity registers the tail and captures the checkpoint or proves
// retained vector history under one executor publication cut. This remains a
// single deployment-wide stream, protected by the replication service auth.
func (s *Replication) subscribeIdentity(ctx context.Context, req *pb.SubscribeRequest, stream Sender[pb.SubscribeResponse]) error {
	if req.GetFromLocalSeq() != 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("identity projection uses only the per-origin cursor"))
	}
	if req.GetBootstrap() && len(req.GetFromSeqPerOrigin()) != 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("identity bootstrap requires an empty cursor"))
	}
	cursor, err := parseOriginCursor(req.GetFromSeqPerOrigin())
	if err != nil {
		return err
	}
	cut, ok := s.origins.(subscribeCutProvider)
	if !ok {
		return connect.NewError(connect.CodeUnavailable, errors.New("identity subscription requires a publication-cut provider"))
	}
	var (
		faultCh      <-chan struct{}
		subscription *mutationlog.Subscription
		openErr      error
		checkpoint   map[string]uint64
	)
	cutErr := cut.withReplicationSubscribeCut(func(generation <-chan struct{}) {
		faultCh = generation
		lastLocal, _ := s.log.LastSeq()
		if lastLocal == math.MaxUint64 {
			openErr = connect.NewError(connect.CodeResourceExhausted, errors.New("replica-local log sequence exhausted"))
			return
		}
		fromLocal := lastLocal + 1
		if req.GetBootstrap() {
			checkpoint = make(map[string]uint64)
			openErr = visitOriginsAtCut(ctx, s.origins, func(state OriginState) error {
				// Every origin key is 32 bytes on the wire. Stop before an
				// oversized checkpoint can allocate the whole vector.
				if len(checkpoint) == maxIdentityFrameBytes/32 {
					return identityCheckpointTooLarge()
				}
				checkpoint[hex.EncodeToString(state.Origin[:])] = state.LastSeq
				return nil
			})
		} else {
			fromLocal, openErr = s.retainedResumeStartAtCut(ctx, cursor, fromLocal)
		}
		if openErr != nil {
			return
		}
		subscription, openErr = s.subscribeOrdinary(ctx, fromLocal, cursor)
	})
	if cutErr != nil {
		s.metrics.OnSubscribeDropped("gapped")
		return cutErr
	}
	if openErr != nil {
		if connect.CodeOf(openErr) == connect.CodeFailedPrecondition || errors.Is(openErr, mutationlog.ErrGapped) {
			s.metrics.OnSubscribeDropped("gapped")
		}
		if errors.Is(openErr, mutationlog.ErrGapped) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("gapped: retained log changed while opening identity subscription: %w", openErr))
		}
		return openErr
	}
	defer func() { _ = subscription.Close() }()
	s.metrics.OnSubscribeStarted()
	defer s.metrics.OnSubscribeEnded()
	send := stream.Send
	if s.signedSubscriptionRelay(ctx) != nil {
		delivery := newReplicationDelivery(ctx, stream, subscription, faultCh)
		defer delivery.Close()
		send = delivery.Send
	}
	if req.GetBootstrap() {
		frame := &pb.SubscribeResponse{Event: &pb.SubscribeResponse_Checkpoint{Checkpoint: &pb.IdentityCheckpoint{LastSeqPerOrigin: checkpoint}}}
		if proto.Size(frame) > maxIdentityFrameBytes {
			return identityCheckpointTooLarge()
		}
		if err := send(frame); err != nil {
			s.metrics.OnSubscribeDropped("send_failed")
			return err
		}
	}
	sendEntry := func(entry mutationlog.Entry) error {
		m, ok := graphMutationFromLog(entry.Op)
		if !ok {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("identity subscription found non-Mutation log entry %d", entry.Seq))
		}
		origin := hex.EncodeToString(m.GetOrigin())
		if !req.GetBootstrap() && m.GetSeq() < cursorNext(cursor, origin) {
			return nil
		}
		err := projectMutationIdentities(m, func(frame *pb.SubscribeResponse) error {
			select {
			case <-faultCh:
				return publicationGapError()
			default:
			}
			return send(frame)
		})
		if err != nil {
			if connect.CodeOf(err) == connect.CodeFailedPrecondition {
				s.metrics.OnSubscribeDropped("gapped")
			} else {
				s.metrics.OnSubscribeDropped("send_failed")
			}
			return err
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return rpcwire.ContextError(ctx.Err())
		case <-faultCh:
			s.metrics.OnSubscribeDropped("gapped")
			return publicationGapError()
		case entry, open := <-subscription.Entries():
			select {
			case <-faultCh:
				s.metrics.OnSubscribeDropped("gapped")
				return publicationGapError()
			default:
			}
			if !open {
				if pressure := replayBudgetRPCError(subscription.Err()); pressure != nil {
					return pressure
				}
				s.metrics.OnSubscribeDropped("gapped")
				return replicationstatus.TransientGap(replicationstatus.ReasonSubscriberStreamClosed,
					errors.New("gapped: identity subscriber stream closed; reconnect from committed cursor"))
			}
			if err := s.runtime.withRelayTicket(ctx, subscription, entry, replicationDeliveryReadError, sendEntry); err != nil {
				return err
			}
		}
	}
}

// identityProjector streams one mutation as bounded, value-free identity
// chunks. The final marker is mandatory even when the mutation has no items.
// Sizes include the SubscribeResponse envelope, so the wire frame never
// exceeds maxIdentityFrameBytes. The source mutation already resides in the
// bounded mutation log; projection retains only one chunk at a time.
type identityProjector struct {
	mutation  *pb.Mutation
	category  pb.IdentityOperation
	send      func(*pb.SubscribeResponse) error
	chunk     *pb.IdentityChunk
	count     uint64
	index     uint64
	chunkSize int
}

func newIdentityProjector(m *pb.Mutation, category pb.IdentityOperation, send func(*pb.SubscribeResponse) error) *identityProjector {
	p := &identityProjector{mutation: m, category: category, send: send}
	p.startChunk()
	return p
}

func (p *identityProjector) startChunk() {
	p.chunk = &pb.IdentityChunk{
		Origin:         append([]byte(nil), p.mutation.GetOrigin()...),
		Seq:            p.mutation.GetSeq(),
		Hlc:            p.mutation.GetHlc(),
		Operation:      p.category,
		ChunkIndex:     uint32(p.index),
		IsLast:         true, // reserve the larger final-frame encoding
		FirstItemIndex: uint32(p.count),
	}
	p.chunkSize = proto.Size(p.chunk)
}

func identityFrame(chunk *pb.IdentityChunk) *pb.SubscribeResponse {
	return &pb.SubscribeResponse{Event: &pb.SubscribeResponse_IdentityChunk{IdentityChunk: chunk}}
}

func (p *identityProjector) addVertex(key string) error {
	return p.add(protowire.SizeTag(7)+protowire.SizeBytes(len(key)), func() {
		p.chunk.VertexKeys = append(p.chunk.VertexKeys, key)
	})
}

func (p *identityProjector) addEdge(tail, head string) error {
	edge := &pb.EdgeKey{Tail: tail, Head: head}
	return p.add(protowire.SizeTag(8)+protowire.SizeBytes(proto.Size(edge)), func() {
		p.chunk.EdgeKeys = append(p.chunk.EdgeKeys, edge)
	})
}

func (p *identityProjector) add(itemBytes int, appendItem func()) error {
	if p.count >= math.MaxUint32 {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("identity projection item index exhausted"))
	}
	frameSize := protowire.SizeTag(3) + protowire.SizeBytes(p.chunkSize+itemBytes)
	if len(p.chunk.GetVertexKeys())+len(p.chunk.GetEdgeKeys()) == maxIdentityChunkItems || frameSize > maxIdentityFrameBytes {
		if len(p.chunk.GetVertexKeys())+len(p.chunk.GetEdgeKeys()) == 0 {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("identity projection item exceeds 1 MiB frame cap"))
		}
		if err := p.flush(false); err != nil {
			return err
		}
		p.index++
		if p.index > math.MaxUint32 {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("identity projection chunk index exhausted"))
		}
		p.startChunk()
		frameSize = protowire.SizeTag(3) + protowire.SizeBytes(p.chunkSize+itemBytes)
	}
	if frameSize > maxIdentityFrameBytes {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("identity projection item exceeds 1 MiB frame cap"))
	}
	appendItem()
	p.chunkSize += itemBytes
	p.count++
	return nil
}

func (p *identityProjector) flush(last bool) error {
	p.chunk.IsLast = last
	frame := identityFrame(p.chunk)
	if proto.Size(frame) > maxIdentityFrameBytes {
		return connect.NewError(connect.CodeInternal, errors.New("identity projection exceeded frame cap"))
	}
	return p.send(frame)
}

// projectMutationIdentities never copies a graph value or contribution ID
// into its output. A legacy predicate delete cannot prove its exact victim
// set and must fail closed instead of silently advancing the CDC cursor.
func projectMutationIdentities(m *pb.Mutation, send func(*pb.SubscribeResponse) error) error {
	if m == nil || m.GetSeq() == 0 || len(m.GetOrigin()) != 16 || m.GetHlc() == nil || m.GetOp() == nil {
		return connect.NewError(connect.CodeInternal, errors.New("identity projection received malformed mutation"))
	}
	if m.GetOp().GetGraphMutation() != nil {
		return projectGraphMutationIdentities(m, send)
	}
	var category pb.IdentityOperation
	var receiptEdgeKeys []*pb.EdgeKey
	var receiptAddEdges []*pb.Edge
	var receiptVertexKeys []string
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex, *pb.MutationOp_PutVertices, *pb.MutationOp_ReplicatedPutVertices:
		category = pb.IdentityOperation_IDENTITY_OPERATION_PUT_VERTEX
	case *pb.MutationOp_DeleteVertex, *pb.MutationOp_DeleteVertices:
		category = pb.IdentityOperation_IDENTITY_OPERATION_DELETE_VERTEX
	case *pb.MutationOp_AddEdge, *pb.MutationOp_AddEdges:
		category = pb.IdentityOperation_IDENTITY_OPERATION_ADD_EDGE
	case *pb.MutationOp_EdgeCreateEffect:
		effect, err := decodeEdgeCreateMutation(m)
		if err != nil {
			return connect.NewError(connect.CodeInternal, err)
		}
		category = pb.IdentityOperation_IDENTITY_OPERATION_PUT_EDGE
		for i, edge := range effect.Original {
			if effect.outcome(i) == pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_CREATED_AND_LIVE {
				receiptAddEdges = append(receiptAddEdges, edge)
			}
		}
		if len(receiptAddEdges) == 0 {
			category = pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		var err error
		receiptAddEdges, err = acceptedReceiptEdgeAddEdges(m)
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("identity projection invalid receipt envelope: %w", err))
		}
		category = pb.IdentityOperation_IDENTITY_OPERATION_ADD_EDGE
		if len(receiptAddEdges) == 0 {
			category = pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY
		}
	case *pb.MutationOp_PutEdge, *pb.MutationOp_PutEdges, *pb.MutationOp_ReplicatedPutEdges:
		category = pb.IdentityOperation_IDENTITY_OPERATION_PUT_EDGE
	case *pb.MutationOp_DeleteEdge, *pb.MutationOp_DeleteEdges:
		category = pb.IdentityOperation_IDENTITY_OPERATION_DELETE_EDGE
	case *pb.MutationOp_DeleteEdgeContribution, *pb.MutationOp_DeleteEdgeContributions:
		category = pb.IdentityOperation_IDENTITY_OPERATION_DELETE_EDGE_CONTRIBUTION
	case *pb.MutationOp_ReplicatedReceiptEdgeDelete:
		var err error
		receiptEdgeKeys, err = acceptedReceiptEdgeDeleteKeys(m)
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("identity projection invalid receipt envelope: %w", err))
		}
		category = pb.IdentityOperation_IDENTITY_OPERATION_DELETE_EDGE
		if len(receiptEdgeKeys) == 0 {
			category = pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeContributionDelete:
		var err error
		receiptEdgeKeys, err = acceptedReceiptEdgeContributionDeleteKeys(m)
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("identity projection invalid contribution receipt envelope: %w", err))
		}
		category = pb.IdentityOperation_IDENTITY_OPERATION_DELETE_EDGE_CONTRIBUTION
		if len(receiptEdgeKeys) == 0 {
			category = pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY
		}
	case *pb.MutationOp_ReplicatedReceiptVertexPut:
		var err error
		receiptVertexKeys, err = acceptedReceiptVertexPutKeys(m)
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("identity projection invalid receipt envelope: %w", err))
		}
		category = pb.IdentityOperation_IDENTITY_OPERATION_PUT_VERTEX
		if len(receiptVertexKeys) == 0 {
			category = pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY
		}
	case *pb.MutationOp_ReplicatedReceiptVertexDelete:
		var err error
		receiptVertexKeys, err = acceptedReceiptVertexDeleteKeys(m)
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("identity projection invalid receipt envelope: %w", err))
		}
		category = pb.IdentityOperation_IDENTITY_OPERATION_DELETE_VERTEX
		if len(receiptVertexKeys) == 0 {
			category = pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY
		}
	case *pb.MutationOp_DeleteVerticesByPrefix, *pb.MutationOp_DeleteEdgesByPrefix:
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped: predicate-shaped delete has no exact committed victims"))
	default:
		return connect.NewError(connect.CodeInternal, fmt.Errorf("identity projection cannot classify mutation op %T", m.GetOp().GetOp()))
	}
	p := newIdentityProjector(m, category, send)
	var err error
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex:
		if op.PutVertex.GetVertex() == nil {
			return connect.NewError(connect.CodeInternal, errors.New("identity projection PutVertex has no vertex"))
		}
		err = p.addVertex(op.PutVertex.GetVertex().GetKey())
	case *pb.MutationOp_PutVertices:
		for _, v := range op.PutVertices.GetVertices() {
			if err = p.addVertex(v.GetKey()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_ReplicatedPutVertices:
		for _, item := range op.ReplicatedPutVertices.GetEntries() {
			switch outcome := item.GetOutcome().(type) {
			case *pb.ReplicatedPutVertex_Live:
				if outcome.Live == nil {
					return connect.NewError(connect.CodeInternal, errors.New("identity projection has nil live vertex"))
				}
				err = p.addVertex(outcome.Live.GetKey())
			case *pb.ReplicatedPutVertex_CausalBarrier:
				if outcome.CausalBarrier == nil {
					return connect.NewError(connect.CodeInternal, errors.New("identity projection has nil vertex barrier"))
				}
				err = p.addVertex(outcome.CausalBarrier.GetKey())
			default:
				return connect.NewError(connect.CodeInternal, errors.New("identity projection has invalid vertex outcome"))
			}
			if err != nil {
				return err
			}
		}
	case *pb.MutationOp_DeleteVertex:
		err = p.addVertex(op.DeleteVertex.GetKey())
	case *pb.MutationOp_DeleteVertices:
		for _, key := range op.DeleteVertices.GetKeys() {
			if err = p.addVertex(key); err != nil {
				return err
			}
		}
	case *pb.MutationOp_AddEdge:
		if op.AddEdge.GetEdge() == nil {
			return connect.NewError(connect.CodeInternal, errors.New("identity projection AddEdge has no edge"))
		}
		err = p.addEdge(op.AddEdge.GetEdge().GetTail(), op.AddEdge.GetEdge().GetHead())
	case *pb.MutationOp_AddEdges:
		for _, edge := range op.AddEdges.GetEdges() {
			if err = p.addEdge(edge.GetTail(), edge.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_PutEdge:
		if op.PutEdge.GetEdge() == nil {
			return connect.NewError(connect.CodeInternal, errors.New("identity projection PutEdge has no edge"))
		}
		err = p.addEdge(op.PutEdge.GetEdge().GetTail(), op.PutEdge.GetEdge().GetHead())
	case *pb.MutationOp_PutEdges:
		for _, edge := range op.PutEdges.GetEdges() {
			if err = p.addEdge(edge.GetTail(), edge.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_ReplicatedPutEdges:
		for _, item := range op.ReplicatedPutEdges.GetEntries() {
			switch outcome := item.GetOutcome().(type) {
			case *pb.ReplicatedPutEdge_Live:
				if outcome.Live == nil {
					return connect.NewError(connect.CodeInternal, errors.New("identity projection has nil live edge"))
				}
				err = p.addEdge(outcome.Live.GetTail(), outcome.Live.GetHead())
			case *pb.ReplicatedPutEdge_CausalBarrier:
				if outcome.CausalBarrier == nil {
					return connect.NewError(connect.CodeInternal, errors.New("identity projection has nil edge barrier"))
				}
				err = p.addEdge(outcome.CausalBarrier.GetTail(), outcome.CausalBarrier.GetHead())
			default:
				return connect.NewError(connect.CodeInternal, errors.New("identity projection has invalid edge outcome"))
			}
			if err != nil {
				return err
			}
		}
	case *pb.MutationOp_DeleteEdge:
		err = p.addEdge(op.DeleteEdge.GetTail(), op.DeleteEdge.GetHead())
	case *pb.MutationOp_DeleteEdges:
		for _, edge := range op.DeleteEdges.GetEdges() {
			if err = p.addEdge(edge.GetTail(), edge.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_DeleteEdgeContribution:
		err = p.addEdge(op.DeleteEdgeContribution.GetTail(), op.DeleteEdgeContribution.GetHead())
	case *pb.MutationOp_DeleteEdgeContributions:
		for _, key := range op.DeleteEdgeContributions.GetContributions() {
			if err = p.addEdge(key.GetTail(), key.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeDelete:
		for _, edge := range receiptEdgeKeys {
			if err = p.addEdge(edge.GetTail(), edge.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeContributionDelete:
		for _, edge := range receiptEdgeKeys {
			if err = p.addEdge(edge.GetTail(), edge.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_EdgeCreateEffect:
		for _, edge := range receiptAddEdges {
			if err = p.addEdge(edge.GetTail(), edge.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		for _, edge := range receiptAddEdges {
			if err = p.addEdge(edge.GetTail(), edge.GetHead()); err != nil {
				return err
			}
		}
	case *pb.MutationOp_ReplicatedReceiptVertexPut,
		*pb.MutationOp_ReplicatedReceiptVertexDelete:
		for _, key := range receiptVertexKeys {
			if err = p.addVertex(key); err != nil {
				return err
			}
		}
	}
	if err != nil {
		return err
	}
	return p.flush(true)
}

func identityCheckpointTooLarge() error {
	return connect.NewError(connect.CodeResourceExhausted, errors.New("identity checkpoint exceeds 1 MiB frame cap"))
}
