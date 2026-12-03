package client

import (
	"context"
	"errors"
	"time"
)

// NewReceiptContext mints one caller-owned receipt context at the failover
// layer so its identities remain stable across same-endpoint attempts.
func (f *Failover) NewReceiptContext(
	capability ReceiptCapability,
	mutation ReceiptMutationKind,
	itemCount int,
) (ReceiptContext, error) {
	source := defaultReceiptIdentitySource()
	if f != nil {
		source = f.receiptIDs.normalized()
	}
	return mintReceiptContext(capability, mutation, itemCount, source)
}

// NewContribID mints one caller-owned Edge Add contribution ID. The failover
// client does not retain or automatically apply it.
func (f *Failover) NewContribID() (ContribID, error) {
	source := defaultReceiptIdentitySource()
	if f != nil {
		source = f.receiptIDs.normalized()
	}
	return mintContribID(source)
}

// GetReceiptCapability returns a capability from the first reachable
// endpoint and sticks the failover cursor to that endpoint.
func (f *Failover) GetReceiptCapability(ctx context.Context) (ReceiptCapability, error) {
	var capability ReceiptCapability
	err := f.call(ctx, "GetReceiptCapability", func(l failoverNode) error {
		var err error
		capability, err = l.GetReceiptCapability(ctx)
		return err
	})
	return capability, err
}

// GetReceiptStatuses performs a read-only lookup and may fail over. A
// NOT_YET_OBSERVED result from a replica is not proof of non-execution.
func (f *Failover) GetReceiptStatuses(ctx context.Context, ids []ReceiptOperationID) ([]ReceiptStatus, error) {
	var statuses []ReceiptStatus
	err := f.call(ctx, "GetReceiptStatuses", func(l failoverNode) error {
		var err error
		statuses, err = l.GetReceiptStatuses(ctx, ids)
		return err
	})
	return statuses, err
}

// GetReceiptStatus is the one-item facade over GetReceiptStatuses.
func (f *Failover) GetReceiptStatus(ctx context.Context, id ReceiptOperationID) (ReceiptStatus, error) {
	statuses, err := f.GetReceiptStatuses(ctx, []ReceiptOperationID{id})
	if err != nil {
		return ReceiptStatus{}, err
	}
	if len(statuses) != 1 {
		return ReceiptStatus{}, receiptProtocolError("singular status returned %d items", len(statuses))
	}
	return statuses[0], nil
}

// PutVerticesWithReceipt locates the endpoint matching the persisted
// continuity marker with read-only capability probes, then pins every
// mutation attempt to that endpoint.
func (f *Failover) PutVerticesWithReceipt(
	ctx context.Context,
	inputs []VertexInput,
	receiptContext ReceiptContext,
) ([]VertexPutReceiptResult, error) {
	return f.putVerticesWithReceipt(ctx, inputs, receiptContext, false)
}

// PutVerticesIfAbsentWithReceipt is PutVerticesWithReceipt with an atomic
// per-key live-value existence condition.
func (f *Failover) PutVerticesIfAbsentWithReceipt(
	ctx context.Context,
	inputs []VertexInput,
	receiptContext ReceiptContext,
) ([]VertexPutReceiptResult, error) {
	return f.putVerticesWithReceipt(ctx, inputs, receiptContext, true)
}

func (f *Failover) putVerticesWithReceipt(
	ctx context.Context,
	inputs []VertexInput,
	receiptContext ReceiptContext,
	ifAbsent bool,
) ([]VertexPutReceiptResult, error) {
	_, stableInputs, stableContext, err := receiptPutVerticesRequest(
		inputs,
		receiptContext,
		ifAbsent,
	)
	if err != nil {
		return nil, err
	}
	idx, err := f.findReceiptNode(ctx, stableContext.Continuity, ReceiptMutationPutVertex)
	if err != nil {
		return nil, err
	}
	f.cur.Store(uint64(idx))

	method := "PutVerticesWithReceipt"
	if ifAbsent {
		method = "PutVerticesIfAbsentWithReceipt"
	}
	var results []VertexPutReceiptResult
	err = f.callNode(ctx, idx, method, func(node failoverNode) error {
		var callErr error
		if ifAbsent {
			results, callErr = node.PutVerticesIfAbsentWithReceipt(ctx, stableInputs, stableContext)
		} else {
			results, callErr = node.PutVerticesWithReceipt(ctx, stableInputs, stableContext)
		}
		return callErr
	})
	return results, err
}

// PutVertexWithReceipt is the one-item, relative-TTL facade over
// PutVerticesWithReceipt. Positive ttl is anchored to the persisted operation
// ID's issuance time so retries and later replays keep one absolute expiration.
func (f *Failover) PutVertexWithReceipt(
	ctx context.Context,
	key string,
	value any,
	ttl time.Duration,
	receiptContext ReceiptContext,
) (VertexPutReceiptResult, error) {
	expiration, err := receiptContext.expirationFromTTL(ReceiptMutationPutVertex, ttl)
	if err != nil {
		return VertexPutReceiptResult{}, err
	}
	return f.PutVertexAtWithReceipt(ctx, key, value, expiration, receiptContext)
}

// PutVertexAtWithReceipt is the one-item, absolute-expiration facade over
// PutVerticesWithReceipt.
func (f *Failover) PutVertexAtWithReceipt(
	ctx context.Context,
	key string,
	value any,
	expiration time.Time,
	receiptContext ReceiptContext,
) (VertexPutReceiptResult, error) {
	results, err := f.PutVerticesWithReceipt(
		ctx,
		[]VertexInput{{Key: key, Value: value, Expiration: expiration}},
		receiptContext,
	)
	if err != nil {
		return VertexPutReceiptResult{}, err
	}
	if len(results) != 1 {
		return VertexPutReceiptResult{}, receiptProtocolError(
			"singular Vertex Put returned %d items",
			len(results),
		)
	}
	return results[0], nil
}

// PutVertexIfAbsentWithReceipt is the one-item, relative-TTL facade over
// PutVerticesIfAbsentWithReceipt. Positive ttl is anchored to the persisted
// operation ID's issuance time.
func (f *Failover) PutVertexIfAbsentWithReceipt(
	ctx context.Context,
	key string,
	value any,
	ttl time.Duration,
	receiptContext ReceiptContext,
) (VertexPutReceiptResult, error) {
	expiration, err := receiptContext.expirationFromTTL(ReceiptMutationPutVertex, ttl)
	if err != nil {
		return VertexPutReceiptResult{}, err
	}
	return f.PutVertexIfAbsentAtWithReceipt(ctx, key, value, expiration, receiptContext)
}

// PutVertexIfAbsentAtWithReceipt is the one-item, absolute-expiration facade
// over PutVerticesIfAbsentWithReceipt.
func (f *Failover) PutVertexIfAbsentAtWithReceipt(
	ctx context.Context,
	key string,
	value any,
	expiration time.Time,
	receiptContext ReceiptContext,
) (VertexPutReceiptResult, error) {
	results, err := f.PutVerticesIfAbsentWithReceipt(
		ctx,
		[]VertexInput{{Key: key, Value: value, Expiration: expiration}},
		receiptContext,
	)
	if err != nil {
		return VertexPutReceiptResult{}, err
	}
	if len(results) != 1 {
		return VertexPutReceiptResult{}, receiptProtocolError(
			"singular conditional Vertex Put returned %d items",
			len(results),
		)
	}
	return results[0], nil
}

// DeleteVerticesWithReceipt locates and pins the endpoint matching the
// persisted continuity marker before sending the exact Vertex Delete batch.
func (f *Failover) DeleteVerticesWithReceipt(
	ctx context.Context,
	keys []string,
	receiptContext ReceiptContext,
) ([]VertexDeleteReceiptResult, error) {
	_, stableKeys, stableContext, err := receiptDeleteVerticesRequest(keys, receiptContext)
	if err != nil {
		return nil, err
	}
	idx, err := f.findReceiptNode(ctx, stableContext.Continuity, ReceiptMutationDeleteVertex)
	if err != nil {
		return nil, err
	}
	f.cur.Store(uint64(idx))

	var results []VertexDeleteReceiptResult
	err = f.callNode(ctx, idx, "DeleteVerticesWithReceipt", func(node failoverNode) error {
		var callErr error
		results, callErr = node.DeleteVerticesWithReceipt(ctx, stableKeys, stableContext)
		return callErr
	})
	return results, err
}

// DeleteVertexWithReceipt is the one-item facade over
// DeleteVerticesWithReceipt.
func (f *Failover) DeleteVertexWithReceipt(
	ctx context.Context,
	key string,
	receiptContext ReceiptContext,
) (VertexDeleteReceiptResult, error) {
	results, err := f.DeleteVerticesWithReceipt(ctx, []string{key}, receiptContext)
	if err != nil {
		return VertexDeleteReceiptResult{}, err
	}
	if len(results) != 1 {
		return VertexDeleteReceiptResult{}, receiptProtocolError(
			"singular Vertex Delete returned %d items",
			len(results),
		)
	}
	return results[0], nil
}

// DeleteEdgesWithReceipt locates the endpoint matching the persisted
// continuity marker with read-only capability probes, then pins every
// mutation attempt to that endpoint. Only the receipt-bearing path can
// replay an uncertain destructive mutation while recovering its original
// result.
func (f *Failover) DeleteEdgesWithReceipt(
	ctx context.Context,
	refs []EdgeRef,
	receiptContext ReceiptContext,
) ([]EdgeDeleteReceiptResult, error) {
	stableRefs := append([]EdgeRef(nil), refs...)
	_, stableContext, err := receiptDeleteRequest(stableRefs, receiptContext)
	if err != nil {
		return nil, err
	}
	idx, err := f.findReceiptNode(ctx, stableContext.Continuity, ReceiptMutationDeleteEdge)
	if err != nil {
		return nil, err
	}
	f.cur.Store(uint64(idx))

	var results []EdgeDeleteReceiptResult
	err = f.callNode(ctx, idx, "DeleteEdgesWithReceipt", func(l failoverNode) error {
		var err error
		results, err = l.DeleteEdgesWithReceipt(ctx, stableRefs, stableContext)
		return err
	})
	return results, err
}

// DeleteEdgeContributionsWithReceipt finds the endpoint matching the
// persisted continuity marker and pins all attempts to that endpoint.
func (f *Failover) DeleteEdgeContributionsWithReceipt(
	ctx context.Context,
	refs []EdgeContributionRef,
	receiptContext ReceiptContext,
) ([]EdgeContributionDeleteReceiptResult, error) {
	_, stableRefs, stableContext, err := receiptContributionDeleteRequest(refs, receiptContext)
	if err != nil {
		return nil, err
	}
	idx, err := f.findReceiptNode(ctx, stableContext.Continuity, ReceiptMutationDeleteEdgeContribution)
	if err != nil {
		return nil, err
	}
	f.cur.Store(uint64(idx))

	var results []EdgeContributionDeleteReceiptResult
	err = f.callNode(ctx, idx, "DeleteEdgeContributionsWithReceipt", func(node failoverNode) error {
		var callErr error
		results, callErr = node.DeleteEdgeContributionsWithReceipt(ctx, stableRefs, stableContext)
		return callErr
	})
	return results, err
}

// DeleteEdgeContributionWithReceipt is the one-item plural facade.
func (f *Failover) DeleteEdgeContributionWithReceipt(
	ctx context.Context, tail, head string, id ContribID, receiptContext ReceiptContext,
) (EdgeContributionDeleteReceiptResult, error) {
	results, err := f.DeleteEdgeContributionsWithReceipt(
		ctx, []EdgeContributionRef{{Tail: tail, Head: head, ContribID: id}}, receiptContext,
	)
	if err != nil {
		return EdgeContributionDeleteReceiptResult{}, err
	}
	if len(results) != 1 {
		return EdgeContributionDeleteReceiptResult{}, receiptProtocolError("singular contribution Delete returned %d items", len(results))
	}
	return results[0], nil
}

func (f *Failover) findReceiptNode(
	ctx context.Context,
	expected ReceiptContinuity,
	mutation ReceiptMutationKind,
) (int, error) {
	var selected int
	find := func() error {
		start := int(f.cur.Load() % uint64(len(f.nodes)))
		var unavailable error
		for i := range f.nodes {
			idx := (start + i) % len(f.nodes)
			capability, err := f.nodes[idx].GetReceiptCapability(ctx)
			if errors.Is(err, ErrUnavailable) {
				unavailable = err
				continue
			}
			if err != nil {
				return err
			}
			if capability.Enabled && capability.Continuity == expected {
				if !capability.Supports(mutation) {
					observed := capability.Continuity
					return &ReceiptReconciliationError{
						Expected: expected,
						Observed: &observed,
						Cause: errors.Join(
							ErrFailedPrecondition,
							ErrReceiptMutationUnsupported,
						),
					}
				}
				selected = idx
				return nil
			}
		}
		if unavailable != nil {
			return unavailable
		}
		return &ReceiptReconciliationError{
			Expected: expected,
			Cause:    ErrFailedPrecondition,
		}
	}
	if f.retry != nil {
		if err := f.retry.Run(ctx, find); err != nil {
			return 0, err
		}
	} else if err := find(); err != nil {
		return 0, err
	}
	return selected, nil
}

// DeleteEdgeWithReceipt is the one-item facade over DeleteEdgesWithReceipt.
func (f *Failover) DeleteEdgeWithReceipt(
	ctx context.Context,
	tail, head string,
	receiptContext ReceiptContext,
) (EdgeDeleteReceiptResult, error) {
	results, err := f.DeleteEdgesWithReceipt(ctx, []EdgeRef{{Tail: tail, Head: head}}, receiptContext)
	if err != nil {
		return EdgeDeleteReceiptResult{}, err
	}
	if len(results) != 1 {
		return EdgeDeleteReceiptResult{}, receiptProtocolError("singular Edge Delete returned %d items", len(results))
	}
	return results[0], nil
}

// AddEdgesWithReceipt locates the endpoint matching the persisted continuity
// marker with read-only capability probes, then pins every attempt to that
// endpoint. It never rotates an uncertain additive mutation to a sibling.
func (f *Failover) AddEdgesWithReceipt(
	ctx context.Context,
	inputs []EdgeAddReceiptInput,
	receiptContext ReceiptContext,
) ([]EdgeAddReceiptResult, error) {
	_, stableInputs, stableContext, err := receiptAddEdgesRequest(inputs, receiptContext)
	if err != nil {
		return nil, err
	}
	idx, err := f.findReceiptNode(ctx, stableContext.Continuity, ReceiptMutationAddEdge)
	if err != nil {
		return nil, err
	}
	f.cur.Store(uint64(idx))

	var results []EdgeAddReceiptResult
	err = f.callNode(ctx, idx, "AddEdgesWithReceipt", func(node failoverNode) error {
		var callErr error
		results, callErr = node.AddEdgesWithReceipt(ctx, stableInputs, stableContext)
		return callErr
	})
	return results, err
}

// AddEdgeWithReceipt is the one-item, relative-TTL facade over
// AddEdgesWithReceipt.
func (f *Failover) AddEdgeWithReceipt(
	ctx context.Context,
	tail, head string,
	weight float32,
	ttl time.Duration,
	contribID ContribID,
	receiptContext ReceiptContext,
) (EdgeAddReceiptResult, error) {
	expiration, err := receiptAddExpirationFromTTL(receiptContext, ttl)
	if err != nil {
		return EdgeAddReceiptResult{}, err
	}
	return f.AddEdgeAtWithReceipt(
		ctx,
		tail,
		head,
		weight,
		expiration,
		contribID,
		receiptContext,
	)
}

// AddEdgeAtWithReceipt is the one-item, absolute-expiration facade over
// AddEdgesWithReceipt.
func (f *Failover) AddEdgeAtWithReceipt(
	ctx context.Context,
	tail, head string,
	weight float32,
	expiration time.Time,
	contribID ContribID,
	receiptContext ReceiptContext,
) (EdgeAddReceiptResult, error) {
	results, err := f.AddEdgesWithReceipt(
		ctx,
		[]EdgeAddReceiptInput{{
			Edge: EdgeInput{
				Tail:       tail,
				Head:       head,
				Weight:     weight,
				Expiration: expiration,
			},
			ContribID: contribID,
		}},
		receiptContext,
	)
	if err != nil {
		return EdgeAddReceiptResult{}, err
	}
	if len(results) != 1 {
		return EdgeAddReceiptResult{}, receiptProtocolError(
			"singular Edge Add returned %d items",
			len(results),
		)
	}
	return results[0], nil
}
