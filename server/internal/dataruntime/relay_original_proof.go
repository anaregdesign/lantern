package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"unsafe"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/proto"
)

type nativeRelayOriginal struct {
	op    mutationlog.MutationOp
	proof [historycoverage.OriginalProofBytes]byte
	// Borrowed through submission. Durable and live relay evidence carries
	// the author signature independently from this hop's authority.
	remote *admittedRelayOriginal
}

type admittedRelayOriginal struct {
	statement historycoverage.Original
	proof     [historycoverage.OriginalProofBytes]byte
	admission *peerauth.Admission
}

const (
	// A bytes tag, a two-byte proof length and at most one extra byte for
	// the enclosing mutation length prefix.
	nativeRelayProofFrameBytes = historycoverage.OriginalProofBytes + 4
	pendingRelayProofBytes     = int(unsafe.Sizeof(admittedRelayOriginal{}))
)

func (o *nativeRelayOriginal) ReplicationMutation() (*pb.Mutation, error) {
	if o == nil || o.proof == ([historycoverage.OriginalProofBytes]byte{}) {
		return nil, errAuthorHistoryProof
	}
	m, ok := graphMutationFromLog(o.op)
	if !ok {
		return nil, errAuthorHistoryProof
	}
	wire := withoutAuthorProof(m)
	wire.D4OriginalProof = bytes.Clone(o.proof[:])
	return wire, nil
}

// Copy only the outer wrapper so the immutable effect keeps significant
// nil slots in Graph batches.
func withoutAuthorProof(m *pb.Mutation) *pb.Mutation {
	out := &pb.Mutation{Seq: m.GetSeq(), Hlc: m.GetHlc(), Origin: m.GetOrigin(), Op: m.GetOp(),
		TombstoneExpiration: m.GetTombstoneExpiration(), NamespaceFormat: m.GetNamespaceFormat()}
	out.ProtoReflect().SetUnknown(m.ProtoReflect().GetUnknown())
	return out
}

func unwrapNativeRelayOriginal(op mutationlog.MutationOp) (mutationlog.MutationOp, *nativeRelayOriginal) {
	if original, ok := op.(*nativeRelayOriginal); ok && original != nil {
		return original.op, original
	}
	return op, nil
}

func digestTarpOriginal(seq uint64, receipt bool, body []byte) (tarpLocalOriginal, error) {
	if seq == 0 {
		return tarpLocalOriginal{}, errInvalidTarpLocalOriginal
	}
	h := sha256.New()
	h.Write([]byte("lantern/data/local-original/v1\x00"))
	if receipt {
		h.Write([]byte{2})
	} else {
		h.Write([]byte{1})
	}
	h.Write(body)
	original := tarpLocalOriginal{seq: seq}
	h.Sum(original.digest[:0])
	if original.digest == ([32]byte{}) {
		return tarpLocalOriginal{}, errInvalidTarpLocalOriginal
	}
	return original, nil
}

func incomingOriginalStatement(m *pb.Mutation, receipt bool) (historycoverage.Original, error) {
	var body []byte
	var err error
	if receipt {
		detached := proto.CloneOf(m)
		if !stripTarpReceiptProjection(detached.GetOp()) {
			return historycoverage.Original{}, errInvalidTarpLocalOriginal
		}
		body, err = (proto.MarshalOptions{Deterministic: true}).Marshal(detached)
	} else {
		body, err = walwire.EncodeGraph(m, validateReceiptWALGraph)
	}
	if err != nil {
		return historycoverage.Original{}, err
	}
	digest, err := digestTarpOriginal(m.GetSeq(), receipt, body)
	if err != nil {
		return historycoverage.Original{}, err
	}
	return historycoverage.OriginalForMutation(m, digest.digest)
}

func (s *Executor) authorRelay() *tarpRelay {
	if s.runtime != nil && s.runtime.tarp != nil && s.runtime.tarp.author != nil {
		return s.runtime.tarp
	}
	return nil
}

func (s *Executor) admitIncomingOriginal(ctx context.Context, m *pb.Mutation, receipt bool, proof []byte) (*admittedRelayOriginal, error) {
	r := s.authorRelay()
	if r == nil && len(proof) == 0 {
		return nil, nil
	}
	admission := peerauth.OriginalResponseAdmission(ctx)
	if r == nil || r.author.stopped != nil || admission == nil || len(proof) != historycoverage.OriginalProofBytes {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errAuthorHistoryProof)
	}
	// Charge canonical encoding to the same bounded native delivery pool as
	// the retained Original comparator.
	budget := r.relayDeliveryBudget.raw
	if !budget.TryAcquire(relayOriginalCompareBytes) {
		return nil, connect.NewError(connect.CodeResourceExhausted, errRelayDeliveryBudget)
	}
	defer budget.Release(relayOriginalCompareBytes)
	if receipt {
		// Canonicalization keeps both the detached generated tree and its
		// serialization until the digest is known. Charge the tree separately
		// from the byte copies within this Original's workspace.
		encoded := int64(proto.Size(m))
		if _, err := protoschema.RetainedMessageStructureBytes(m, relayOriginalCompareBytes-2*encoded); err != nil {
			return nil, connect.NewError(connect.CodeResourceExhausted, errRelayDeliveryBudget)
		}
	}
	statement, err := incomingOriginalStatement(m, receipt)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err = r.author.Coverage.VerifyOriginal(ctx, admission, statement, proof); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.Join(errAuthorHistoryProof, err))
	}
	return &admittedRelayOriginal{statement: statement, proof: [historycoverage.OriginalProofBytes]byte(proof), admission: admission}, nil
}

func (s *Executor) carryNativeRelayOriginal(op mutationlog.MutationOp, ts hlc.Timestamp) (mutationlog.MutationOp, error) {
	r := s.authorRelay()
	if r == nil {
		return op, nil
	}
	original := &nativeRelayOriginal{op: op}
	if ts.NodeID == r.db.NodeID() {
		return original, nil
	}
	admitted := s.replicationCutMu.admittedOrigin
	if admitted == nil || admitted.historyD4 == nil || admitted.historyD4.original == nil {
		return nil, errAuthorHistoryProof
	}
	original.remote = admitted.historyD4.original
	original.proof = original.remote.proof
	return original, nil
}

func (original *admittedRelayOriginal) check(ctx context.Context, coverage *historycoverage.Verified) error {
	if original == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errAuthorHistoryProof)
	}
	if _, err := coverage.CheckAdmission(ctx, original.admission); err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.Join(errAuthorHistoryProof, err))
	}
	return nil
}

// Reopen and disk delivery verify the immutable signature against the
// selected certificate, independently from a fresh hop's lease.
func (r *tarpRelay) verifyRetainedAuthorOriginal(op mutationlog.MutationOp, raw []byte) error {
	op, signed := unwrapNativeRelayOriginal(op)
	if (r.author == nil) != (signed == nil) {
		return errAuthorHistoryProof
	}
	if signed == nil {
		return nil
	}
	m, ok := graphMutationFromLog(op)
	if !ok {
		return errAuthorHistoryProof
	}
	digest, err := tarpLocalOriginalForRecord(op, raw, m)
	if err != nil {
		return err
	}
	statement, err := historycoverage.OriginalForMutation(m, digest.digest)
	if err != nil {
		return err
	}
	return r.author.Coverage.VerifyRetainedOriginal(statement, signed.proof[:])
}

func sameAdmittedRelayProof(left, right *admittedRelayOriginal) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.proof == right.proof
}

func (r *tarpRelay) sealRelayProof(id hlc.NodeID, m *pb.Mutation, digest [32]byte, carrier *nativeRelayOriginal) error {
	statement, err := historycoverage.OriginalForMutation(m, digest)
	if err != nil {
		return err
	}
	if id != r.db.NodeID() {
		remote := carrier.remote
		if remote == nil || statement != remote.statement || carrier.proof != remote.proof {
			return errAuthorHistoryProof
		}
		return nil
	}
	if carrier.remote != nil {
		return errAuthorHistoryProof
	}
	ctx := context.Background()
	epoch, err := r.author.epoch(ctx)
	if err != nil {
		return err
	}
	proof, err := r.author.SignOriginal(ctx, epoch, statement)
	if err != nil {
		return err
	}
	if err := r.author.Coverage.VerifyRetainedOriginal(statement, proof); err != nil {
		return err
	}
	carrier.proof = [historycoverage.OriginalProofBytes]byte(proof)
	return nil
}
