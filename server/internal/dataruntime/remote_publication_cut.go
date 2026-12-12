package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type remotePublicationCut struct {
	origin    hlc.NodeID
	committed uint64
}

type remotePublicationResult struct {
	delivery string
	released uint64
}

type pendingOriginProof struct {
	previous originRow
	err      error
	admitted bool // captured before applying the ordinary Graph effect
}

// Only a definite WAL refusal can prove its prior row after the attempt.
// The publication writer still owns the Origin and the log did not advance.
// Retain just that row with the effect. Other origins may keep publishing.
func (s *Executor) provePendingOrigin(ctx context.Context, m *pb.Mutation) *pendingOriginProof {
	proof := new(pendingOriginProof)
	if len(m.GetOrigin()) != len(hlc.NodeID{}) {
		proof.err = publicationGapError()
		return proof
	}
	id := hlc.NodeID(m.GetOrigin())
	if id == (hlc.NodeID{}) {
		proof.err = connect.NewError(connect.CodeDataLoss, errors.New("refused WAL Origin differs from the published position"))
		return proof
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		proof.err = err
		return proof
	}
	defer cut.close()
	previous, err := cut.origin(ctx, id)
	if err != nil {
		proof.err = err
		return proof
	}
	if !nextContiguousOriginSeq(m.GetSeq(), previous, previous.seq != 0) {
		proof.err = connect.NewError(connect.CodeDataLoss, errors.New("refused WAL Origin differs from the published position"))
		return proof
	}
	proof.previous = previous
	return proof
}

func (s *Executor) originPendingWithProof(id hlc.NodeID) *pendingMutation {
	if pending := s.pendingLocalMutation; pending != nil && pending.originProof != nil && bytes.Equal(pending.mutation.GetOrigin(), id[:]) {
		return pending
	}
	// Only the first attempted row of an Origin can own a failed append.
	for _, pending := range s.pendingMutations[id] {
		if pending.originProof != nil {
			return pending
		}
	}
	return nil
}

// A definite, applied peer owner can be checked for overlap without the
// serving Origin projection. Index only the exact queued WAL owner.
func (s *Executor) rememberPendingGraphOwner(pending *pendingMutation) {
	m := pending.mutation
	if len(m.GetOrigin()) != len(hlc.NodeID{}) {
		return
	}
	id, seq := hlc.NodeID(m.GetOrigin()), m.GetSeq()
	if s.pendingMutations[id][seq] != pending || !pending.ownsGraphWALOrigin(id, seq) {
		return
	}
	if owner := s.pendingGraphOwners[id]; owner != nil && owner != pending {
		return
	}
	if s.pendingGraphOwners == nil {
		s.pendingGraphOwners = make(map[hlc.NodeID]*pendingMutation)
	}
	s.pendingGraphOwners[id] = pending
}

func (pending *pendingMutation) ownsGraphWALOrigin(id hlc.NodeID, seq uint64) bool {
	proof, m := pending.originProof, pending.mutation
	if !pending.applied || !pending.faulted || pending.released || proof == nil || proof.err != nil ||
		pending.receipt != nil || pending.localReceipt != nil || id == (hlc.NodeID{}) ||
		!bytes.Equal(m.GetOrigin(), id[:]) || m.GetSeq() != seq ||
		!nextContiguousOriginSeq(seq, proof.previous, proof.previous.seq != 0) {
		return false
	}
	if add, ok := pending.walOp.(*graphAddEffectEnvelope); ok && add.receiptBearing() {
		return false
	}
	wal, err := graphEffectMutation(pending.walOp)
	return err == nil && bytes.Equal(wal.GetOrigin(), id[:]) && wal.GetSeq() == seq &&
		hlcFromProto(wal.GetHlc()) == hlcFromProto(m.GetHlc())
}

func (s *Executor) provedPeerGraphOwner(id hlc.NodeID) *pendingMutation {
	owner := s.pendingGraphOwners[id]
	if owner == nil || owner.released || s.pendingMutations[id][owner.mutation.GetSeq()] != owner {
		return nil
	}
	return owner
}

// graphFirstResumeProofs accounts for the entire fault independently of the
// committed Origin table. An unapplied queue entry owns no publication fault.
// The ordinary Graph WAL can share this proof with Receipt-enabled serving
// when it captured its Origin before applying. Receipt-bearing and Snapshot
// faults have different owners and keep their read paths.
func (s *Executor) graphFirstResumeProofs() (map[hlc.NodeID]originRow, bool) {
	if s.runtime == nil || s.runtime.tarp == nil ||
		s.publicationFaultCount == 0 || s.snapshotInstallFaulted || s.receiptCommitFaulted || s.storageFault() != nil {
		return nil, false
	}
	covered := make(map[hlc.NodeID]originRow)
	requiresAdmittedPoint := s.runtime.ReceiptsEnabled()
	record := func(id hlc.NodeID, seq uint64, pending *pendingMutation) bool {
		if pending == nil {
			return true
		}
		if !pending.faulted {
			return !pending.applied
		}
		if !pending.ownsGraphWALOrigin(id, seq) || requiresAdmittedPoint && !pending.originProof.admitted {
			return false
		}
		if _, duplicate := covered[id]; duplicate {
			return false
		}
		covered[id] = pending.originProof.previous
		return true
	}
	if local := s.pendingLocalMutation; local != nil {
		if s.clock == nil || !record(s.clock.NodeID(), local.mutation.GetSeq(), local) {
			return nil, false
		}
	}
	for origin, queue := range s.pendingMutations {
		for seq, pending := range queue {
			if !record(origin, seq, pending) {
				return nil, false
			}
		}
	}
	return covered, len(covered) == s.publicationFaultCount
}

func (s *Executor) verifyPendingOriginBeforeRepair(ctx context.Context, pending *pendingMutation) error {
	if pending.originProof == nil {
		return nil
	}
	m := pending.mutation
	var previous originRow
	if admitted := s.replicationCutMu.admittedOrigin; admitted.owns(m.GetOrigin(), m.GetSeq()) {
		previous = admitted.previous
	} else {
		current := s.provePendingOrigin(ctx, m)
		if current.err != nil {
			return current.err
		}
		previous = current.previous
	}
	if pending.originProof.err == nil && pending.originProof.previous != previous {
		return connect.NewError(connect.CodeDataLoss, errors.New("durable Origin repair preimage differs from its refused WAL cut"))
	}
	return nil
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

// Healthy admission proves the exact durable row or its absence against
// the acknowledged cut. A graph-first fault keeps its original repair row.
func (s *Executor) remoteOriginAtPublicationCut(ctx context.Context, origin hlc.NodeID) (uint64, error) {
	if s.runtime == nil || s.runtime.tarp == nil {
		return s.origins.LocalSeq(origin), nil
	}
	if s.receiptCommitFaulted && !s.snapshotInstallFaulted {
		var seq uint64
		handled, err := s.runtime.tarp.uncertainOrigins.read(func(cut tarpPublishedOriginCut) error {
			row, err := cut.origin(ctx, origin)
			seq = row.seq
			return err
		})
		if handled {
			return seq, err
		}
	}
	if err := s.storageFault(); err != nil {
		return 0, graphReadError(err)
	}
	var fallbackOnUnavailable bool
	if s.publicationFaultCount != 0 && !s.snapshotInstallFaulted && !s.receiptCommitFaulted {
		if pending := s.originPendingWithProof(origin); pending != nil {
			proof := pending.originProof
			if proof.err != nil {
				proof = s.provePendingOrigin(ctx, pending.mutation)
			}
			return proof.previous.seq, proof.err
		}
		if _, covered := s.graphFirstResumeProofs(); !covered {
			return s.recoveryOriginSequence(ctx, origin)
		}
		// Preserve the receipt profile's recovery projection when the
		// newly qualified durable cut cannot be read.
		fallbackOnUnavailable = s.runtime.ReceiptsEnabled()
	}
	if s.snapshotInstallFaulted {
		var seq uint64
		handled, err := s.readSnapshotOrigins(ctx, func(cut tarpPublishedOriginCut) error {
			row, err := cut.origin(ctx, origin)
			seq = row.seq
			return err
		})
		if handled {
			return seq, err
		}
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err == nil {
		defer cut.close()
		var row originRow
		row, err = cut.origin(ctx, origin)
		if err == nil {
			return row.seq, nil
		}
	}
	if fallbackOnUnavailable && connect.CodeOf(err) == connect.CodeUnavailable {
		return s.recoveryOriginSequence(ctx, origin)
	}
	return 0, err
}

// One opportunistic read proof; a miss adds no queued reader and inspects no
// protected state. A nonduplicate must be revalidated by the writer afterward.
func (s *Executor) probeCommittedRemoteMutation(ctx context.Context, m *pb.Mutation, receipt receiptMutationEnvelope, original *admittedRelayOriginal) (duplicate bool, pending int, err error) {
	if !s.replicationCutMu.TryRLock() {
		return false, 0, nil
	}
	defer s.replicationCutMu.RUnlock()
	cut, err := s.checkRemotePublicationAtCut(ctx, m, receipt)
	if err != nil {
		return false, 0, err
	}
	if m.GetSeq() <= cut.committed {
		if err := s.checkCommittedRemoteOriginal(ctx, cut.origin, m, receipt, original); err != nil {
			return false, 0, err
		}
		return true, s.pendingCount, nil
	}
	return false, 0, nil
}
