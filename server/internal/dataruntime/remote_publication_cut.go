package dataruntime

import (
	"bytes"
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type remotePublicationCut struct {
	origin    hlc.NodeID
	committed uint64
}

// Caller holds the publication read or write cut. This is the same ordered
// validation owner for a duplicate proof and the refreshed exclusive path.
// Public-read faults are intentionally broader: a legacy graph-first WAL
// fault must still allow private pending retry and older committed duplicates.
func (s *Executor) checkRemotePublicationAtCut(ctx context.Context, m *pb.Mutation, receipt receiptMutationEnvelope) (remotePublicationCut, error) {
	var cut remotePublicationCut
	if s.receiptCommitFaulted {
		return cut, publicationGapError()
	}
	if s.snapshotInstallFaulted {
		return cut, publicationGapError()
	}
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_DeleteVerticesByPrefix, *pb.MutationOp_DeleteEdgesByPrefix:
		return cut, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: predicate-shaped delete replay is unsupported; publish exact victims"))
	}
	if len(m.GetOrigin()) != len(cut.origin) || m.GetSeq() == 0 || m.GetHlc() == nil || len(m.GetHlc().GetNodeId()) != len(cut.origin) {
		return cut, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: mutation requires a 16-byte origin/HLC NodeID and nonzero seq"))
	}
	copy(cut.origin[:], m.GetOrigin())
	if cut.origin == (hlc.NodeID{}) || zeroNodeID(m.GetHlc().GetNodeId()) {
		return cut, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: zero NodeID is forbidden"))
	}
	if !bytes.Equal(m.GetHlc().GetNodeId(), m.GetOrigin()) {
		return cut, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication: HLC NodeID differs from origin"))
	}
	if s.origins == nil {
		return cut, connect.NewError(connect.CodeInternal, fmt.Errorf("replication: origin state is unavailable"))
	}
	if receipt != nil {
		if err := s.validateReplicatedReceiptEnvelope(receipt); err != nil {
			return cut, err
		}
	} else if err := s.validateDurableRemoteHLC(hlcFromProto(m.GetHlc())); err != nil {
		return cut, err
	}
	var err error
	cut.committed, err = s.remoteOriginAtPublicationCut(ctx, cut.origin)
	return cut, err
}

// The durable row witnesses healthy admission. The existing mirror proves
// publication visibility and distinguishes a new origin from a missing row.
// A graph-first append fault keeps its original in-process repair position.
func (s *Executor) remoteOriginAtPublicationCut(ctx context.Context, origin hlc.NodeID) (uint64, error) {
	expected, count := s.origins.rowAndCount(origin)
	if s.runtime == nil || s.runtime.tarp == nil {
		return expected.seq, nil
	}
	if err := s.storageFault(); err != nil {
		return 0, graphReadError(err)
	}
	if s.snapshotInstallFaulted {
		var seq uint64
		handled, err := s.readSnapshotOrigins(ctx, func(cut tarpPublishedOriginCut) (err error) {
			seq, err = cut.origin(ctx, origin, expected, count)
			return err
		})
		if handled {
			return seq, err
		}
	}
	if s.publicationFaultCount != 0 {
		return expected.seq, nil
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return 0, err
	}
	defer cut.close()
	return cut.origin(ctx, origin, expected, count)
}

// One opportunistic read proof; a miss adds no queued reader and inspects no
// protected state. A nonduplicate must be revalidated by the writer afterward.
func (s *Executor) probeCommittedRemoteMutation(ctx context.Context, m *pb.Mutation, receipt receiptMutationEnvelope) (duplicate bool, pending int, err error) {
	if !s.replicationCutMu.TryRLock() {
		return false, 0, nil
	}
	defer s.replicationCutMu.RUnlock()
	cut, err := s.checkRemotePublicationAtCut(ctx, m, receipt)
	if err != nil {
		return false, 0, err
	}
	if m.GetSeq() <= cut.committed {
		return true, s.pendingCount, nil
	}
	return false, 0, nil
}
