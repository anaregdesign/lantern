package dataruntime

import (
	"bytes"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/prototime"
)

type receiptWALEnvelopeMetadata struct {
	origin    hlc.NodeID
	originSeq uint64
	epoch     mutationreceipt.Epoch
	policy    [32]byte
	receipts  []mutationreceipt.Receipt
}

// admittedGraphHeader describes immutable framing after bounded wire validation.
// wireSize lets Snapshot tail admission reserve the exact frame before allocation.
type admittedGraphHeader struct {
	NamespaceFormat   string
	Origin            hlc.NodeID
	OriginSeq         uint64
	HLC               hlc.Timestamp
	Epoch             mutationreceipt.Epoch
	PolicyFingerprint [32]byte
	wireSize          int
}

func (h admittedGraphHeader) mutation(op *pb.MutationOp) *pb.Mutation {
	return &pb.Mutation{NamespaceFormat: h.NamespaceFormat, Origin: h.Origin[:], Seq: h.OriginSeq, Hlc: prototime.EncodeHLC(h.HLC), Op: op}
}

func receiptWALEnvelopeInfo(op mutationlog.MutationOp) (receiptWALEnvelopeMetadata, bool) {
	switch value := op.(type) {
	case *graphMutationEnvelope:
		return receiptWALEnvelopeMetadata{origin: value.Origin, originSeq: value.OriginSeq, epoch: value.Epoch, policy: value.PolicyFingerprint, receipts: value.Receipts}, true
	case *edgeCreateEnvelope:
		if len(value.Receipts) == 0 {
			return receiptWALEnvelopeMetadata{}, false
		}
		return receiptWALEnvelopeMetadata{origin: value.Origin, originSeq: value.OriginSeq, epoch: value.Epoch, policy: value.PolicyFingerprint, receipts: value.Receipts}, true
	case *graphAddEffectEnvelope:
		if !value.receiptBearing() {
			return receiptWALEnvelopeMetadata{}, false
		}
		return receiptWALEnvelopeMetadata{
			origin: value.Origin, originSeq: value.OriginSeq, epoch: value.Epoch,
			policy: value.PolicyFingerprint, receipts: value.Receipts,
		}, true
	case *edgeDeleteReceiptEnvelope:
		return receiptWALEnvelopeMetadata{
			origin: value.Origin, originSeq: value.OriginSeq, epoch: value.Epoch,
			policy: value.PolicyFingerprint, receipts: value.Receipts,
		}, true
	case *edgeContributionDeleteReceiptEnvelope:
		return receiptWALEnvelopeMetadata{
			origin: value.Origin, originSeq: value.OriginSeq, epoch: value.Epoch,
			policy: value.PolicyFingerprint, receipts: value.Receipts,
		}, true
	case *vertexPutReceiptEnvelope:
		return receiptWALEnvelopeMetadata{
			origin: value.Origin, originSeq: value.OriginSeq, epoch: value.Epoch,
			policy: value.PolicyFingerprint, receipts: value.Receipts,
		}, true
	case *vertexDeleteReceiptEnvelope:
		return receiptWALEnvelopeMetadata{
			origin: value.Origin, originSeq: value.OriginSeq, epoch: value.Epoch,
			policy: value.PolicyFingerprint, receipts: value.Receipts,
		}, true
	default:
		return receiptWALEnvelopeMetadata{}, false
	}
}

func sameReceiptWALDecision(a, b mutationreceipt.Receipt) bool {
	return a.Intent == b.Intent &&
		a.LifecycleReduction == b.LifecycleReduction &&
		a.DeadlineMillis == b.DeadlineMillis &&
		bytes.Equal(a.Result, b.Result)
}

func emptyReceiptGraph(graph *graphcache.GraphCache[string, *pb.Vertex]) bool {
	terms, documents := graph.SearchIndexStats()
	causal := graph.CausalMetadataStats()
	if graph.VertexCount() != 0 || graph.EdgeCount() != 0 || graph.VertexHLCCount() != 0 ||
		terms != 0 || documents != 0 || causal.VertexEntries != 0 || causal.EdgeEntries != 0 {
		return false
	}
	snapshot := graph.SnapshotReplication()
	return len(snapshot.Barriers.Vertices) == 0 && len(snapshot.Barriers.Edges) == 0 &&
		len(snapshot.Tombstones.Vertices) == 0 && len(snapshot.Tombstones.Edges) == 0 &&
		len(snapshot.Tombstones.EdgeContributions) == 0 &&
		len(snapshot.Graph.Vertices) == 0 && len(snapshot.Graph.Edges) == 0
}
