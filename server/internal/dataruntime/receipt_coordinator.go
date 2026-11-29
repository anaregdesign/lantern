package dataruntime

import (
	"errors"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// receiptCoordinator owns the shared bindings for all five receipt operations.
type receiptCoordinator struct {
	service *Executor
	cache   *graphcache.GraphCache[string, *pb.Vertex]
	*receiptLedger
	snapshot ReceiptWholeStateSource
}

// BindReceiptStore assembles the private receipt operations on a standalone
// executor. The durable serving path binds its own recovered ledger during
// certification. Binding never grants public receipt admission.
func (s *Executor) BindReceiptStore(store *mutationreceipt.Store) error {
	if s != nil && s.runtime != nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("serving runtime owns receipt assembly"))
	}
	_, err := s.bindReceiptStore(store)
	return err
}

func (s *Executor) bindReceiptStore(store *mutationreceipt.Store) (*receiptCoordinator, error) {
	if s == nil || store == nil || s.log == nil || s.clock == nil || s.origins == nil || s.tombstoneTTL <= 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("receipt operations require a log, clock, ledger and tombstone retention"))
	}
	cache, ok := s.cache.(*graphcache.GraphCache[string, *pb.Vertex])
	if !ok || cache == nil || !cache.SupportsMutationStaging() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("receipt operations require a staged GraphCache"))
	}
	s.replicationCutMu.Lock()
	defer s.replicationCutMu.Unlock()
	if s.runtime != nil && (s.runtime.closed.Load() || s.runtime.receipt == nil || s.runtime.receipt.store != store) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("receipt ledger does not belong to the live serving runtime"))
	}
	if s.ledger != nil && s.ledger.store != store {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("receipt ledger differs from the live executor's ledger"))
	}
	if s.receipts == nil {
		if s.ledger == nil {
			s.ledger = &receiptLedger{store: store, retired: &retiredReceiptCatalogSlot{}}
		}
		c := &receiptCoordinator{service: s, cache: cache, receiptLedger: s.ledger}
		c.snapshot.owner = c
		c.snapshot.capture = c.snapshot.captureReceiptWholeState
		s.receipts = c
	}
	return s.receipts, nil
}
