package dataruntime

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

var errHistoricalD4Reconciliation = errors.New("replication history intersects retired delete evidence and requires verified reconciliation")

// verifyLocalHistoryCoverage uses the admitted publication pin before any
// Graph or Receipt stage. The bounded synopsis covers local physical expiry.
// A hit cannot authorize Snapshot fallback or mutate the selected Origin.
func (s *Executor) verifyLocalHistoryCoverage(ctx context.Context, origin hlc.NodeID, seq uint64, pending *pendingMutation) error {
	if pending.applied || !s.requiresNativeGraphStage() {
		return nil
	}
	admitted := s.replicationCutMu.admittedOrigin
	if !admitted.owns(origin[:], seq) || admitted.prior.view == nil {
		return publicationGapError()
	}
	if relay := s.authorRelay(); relay != nil {
		if err := pending.original.check(ctx, relay.author.Coverage); err != nil {
			return err
		}
	}
	wall := s.remoteValidationWall()
	if err := checkLocalHistoryCoverage(ctx, admitted.prior.view, pending, wall); err != nil {
		return err
	}
	admitted.historyD4 = pending
	admitted.historyWall = wall
	return nil
}

// Reuse the exact Origin pin after reversible Graph and Receipt preparation.
// If a timed floor crossed its deadline while the effect was being prepared,
// the publication remains definitely unapplied.
func checkLocalHistoryCoverage(ctx context.Context, view *graphstore.ReadView, pending *pendingMutation, now time.Time) error {
	rows, err := diskRows()
	if err != nil {
		return graphReadError(err)
	}
	stamp := pending.receiptStamp
	if pending.receipt == nil {
		stamp = hlcFromProto(pending.mutation.GetHlc())
	}
	check := func(key graphstore.FloorKey[string], explicitAdd bool) error {
		retired, found, err := rows.RetiredD4(ctx, view.Rows(), key)
		if err != nil {
			return graphReadError(err)
		}
		if !found || !explicitAdd && retired.Less(stamp) {
			// The timed primary can be elapsed while the bounded expiry
			// worker is still retaining it. Check that predecessor too.
			floor, present, err := rows.RetainedD4(ctx, view.Rows(), key)
			if err != nil {
				return graphReadError(err)
			}
			if !present || floor.Expiration.After(now) ||
				!explicitAdd && floor.HLC.Less(stamp) {
				return nil
			}
		}
		return connect.NewError(connect.CodeUnavailable, errHistoricalD4Reconciliation)
	}
	return visitHistoryTargets(pending, check)
}

func visitHistoryTargets(pending *pendingMutation, check func(graphstore.FloorKey[string], bool) error) error {
	vertex := func(key string) error {
		return check(graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}, false)
	}
	edge := func(tail, head string, implicit bool) error {
		if err := check(graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: tail, Head: head}, false); err != nil {
			return err
		}
		if implicit {
			if err := vertex(tail); err != nil {
				return err
			}
			if tail != head {
				return vertex(head)
			}
		}
		return nil
	}
	source := func(tail, head string, id graphcache.ContribID, add bool) error {
		return check(graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: tail, Head: head, ContribID: id}, add)
	}
	if pending.receipt != nil {
		return visitReceiptHistoryTargets(pending.receipt, vertex, edge, source)
	}
	mutation := pending.mutation
	if mutation == nil {
		return publicationGapError()
	}
	keys, err := tarpMutationKeys(mutation)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	for _, key := range keys.Vertices {
		if err := vertex(key); err != nil {
			return err
		}
	}
	for _, key := range keys.Edges {
		if err := edge(key.Tail, key.Head, !keys.SkipImplicitVertices); err != nil {
			return err
		}
	}
	for _, key := range keys.Contributions {
		if err := source(key.Tail, key.Head, key.ContribID, false); err != nil {
			return err
		}
	}
	_, edges, ids := graphOnlyAddWireSlots(mutation.GetOp())
	for i, candidate := range edges {
		if candidate != nil {
			if err := source(candidate.GetTail(), candidate.GetHead(), graphOnlyAddSlotID(mutation, ids, i), true); err != nil {
				return err
			}
		}
	}
	return nil
}

// Borrow typed immutable originals. In particular, an admitted mixed call
// has origin evidence but no receiver projection to serialize yet.
func visitReceiptHistoryTargets(envelope receiptMutationEnvelope, vertex func(string) error,
	edge func(string, string, bool) error, source func(string, string, graphcache.ContribID, bool) error,
) error {
	switch e := envelope.(type) {
	case *vertexPutReceiptEnvelope:
		var checkErr error
		err := originVertexPutEffects(e, func(effect admittedVertexPut) {
			if checkErr == nil {
				checkErr = vertex(effect.Item.Key)
			}
		})
		if err != nil {
			return err
		}
		return checkErr
	case *vertexDeleteReceiptEnvelope:
		for _, key := range e.OriginalKeys {
			if err := vertex(key); err != nil {
				return err
			}
		}
	case *edgeDeleteReceiptEnvelope:
		for _, key := range e.OriginalKeys {
			if err := edge(key.Tail, key.Head, false); err != nil {
				return err
			}
		}
	case *edgeContributionDeleteReceiptEnvelope:
		for _, key := range e.OriginalKeys {
			if err := edge(key.Tail, key.Head, false); err != nil {
				return err
			}
			if err := source(key.Tail, key.Head, key.ContribID, false); err != nil {
				return err
			}
		}
	case *graphAddEffectEnvelope:
		for i, original := range e.Original {
			if err := edge(original.GetTail(), original.GetHead(), !e.NoEndpointCreation); err != nil {
				return err
			}
			if err := source(original.GetTail(), original.GetHead(), e.ContribIDs[i], true); err != nil {
				return err
			}
		}
	case *graphMutationEnvelope:
		for i, item := range e.Original {
			if put := item.GetPutVertex(); put != nil {
				if pb.PutOutcome(e.Receipts[i].Result[0]) != pb.PutOutcome_PUT_OUTCOME_SUPERSEDED {
					if err := vertex(put.GetKey()); err != nil {
						return err
					}
				}
			} else if e.OriginEdgeAccepted[i] {
				add := item.GetAddEdge()
				key := add.GetEdge()
				if err := edge(key.GetTail(), key.GetHead(), false); err != nil {
					return err
				}
				if err := source(key.GetTail(), key.GetHead(), graphcache.ContribIDFromBytes(add.GetContribId()), true); err != nil {
					return err
				}
			}
		}
	default:
		return publicationGapError()
	}
	return nil
}
