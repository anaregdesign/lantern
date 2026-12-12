package dataruntime

import (
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

const graphEffectIndexBytes = 4

// ordinaryGraphEffectRecordSize checks the same graph and accepted-effect
// layout as the WAL writer without materializing the discarded record.
func ordinaryGraphEffectRecordSize(op mutationlog.MutationOp) (int, error) {
	var mutation *pb.Mutation
	var name string
	var fixedSize, itemSize, count int
	switch e := op.(type) {
	case *graphPutEffectEnvelope:
		if err := validateGraphPutEffectEnvelope(e); err != nil {
			return 0, err
		}
		mutation = e.Mutation
		name, fixedSize, itemSize, count = "Put", graphPutEffectWALHeaderSize, graphPutEffectWALItemSize, len(e.Accepted)
	case *graphAddEffectEnvelope:
		if e != nil && e.receiptBearing() {
			return 0, walwire.Invalidf("ordinary graph Add cannot carry receipt evidence")
		}
		if err := validateGraphAddEffectEnvelope(e); err != nil {
			return 0, err
		}
		mutation = e.graphOnly
		name, fixedSize, itemSize, count = "Add", graphAddEffectWALHeaderSize, graphEffectIndexBytes, len(e.AcceptedIndexes)
	case *graphDeleteEffectEnvelope:
		if err := validateGraphDeleteEffectEnvelope(e); err != nil {
			return 0, err
		}
		mutation = e.Mutation
		name, fixedSize, itemSize, count = "Delete", graphDeleteEffectWALHeaderSize, graphEffectIndexBytes, len(e.AcceptedIndexes)
	default:
		return 0, walwire.Invalidf("unexpected ordinary graph effect type %T", op)
	}
	graphSize, err := walwire.GraphEncodedSize(mutation, validateReceiptWALGraph)
	if err != nil {
		return 0, err
	}
	size, err := graphEffectBodySize(name, graphSize, fixedSize, itemSize, count)
	if err != nil {
		return 0, err
	}
	return walwire.RecordHeaderSize + size, nil
}

func graphEffectBodySize(name string, graphSize, fixedSize, itemSize, count int) (int, error) {
	if uint64(graphSize) > math.MaxUint32 || uint64(count) > math.MaxUint32 {
		return 0, walwire.Invalidf("graph %s effect exceeds relay record limit", name)
	}
	size := uint64(graphSize) + uint64(fixedSize) + uint64(itemSize)*uint64(count)
	if size > walwire.MaxRecordBytes-walwire.RecordHeaderSize {
		return 0, walwire.Invalidf("graph %s effect exceeds relay record limit", name)
	}
	return int(size), nil
}

// encodeReceiptWALUnion encodes a standalone relay envelope and rejects
// operations with missing accepted-effect evidence.
func encodeReceiptWALUnion(op mutationlog.MutationOp) ([]byte, error) {
	return encodeRelayRecord(op, 0)
}

// prefix reserves space for the owning storage record before the envelope.
func encodeRelayRecord(op mutationlog.MutationOp, prefix int) ([]byte, error) {
	return encodeRelayRecordWithTail(op, prefix, false)
}

func encodeRelayRecordWithProofSpace(op mutationlog.MutationOp, prefix int) ([]byte, error) {
	return encodeRelayRecordWithTail(op, prefix, true)
}

func appendTarpRelayProof(record []byte, prefix int, proof []byte) ([]byte, error) {
	return walwire.AppendOriginalProof(record, prefix, proof)
}

func encodeRelayRecordWithTail(op mutationlog.MutationOp, prefix int, reserveProof bool) ([]byte, error) {
	op, original := unwrapNativeRelayOriginal(op)
	var proof []byte
	if original != nil {
		proof = original.proof[:]
	}
	var kind byte
	var body []byte
	var err error
	switch value := op.(type) {
	case *pb.Mutation:
		if isAnyGraphDelete(value) {
			return nil, walwire.Invalidf("graph Delete requires accepted-effect envelope")
		}
		if value.GetOp().GetReplicatedReceiptEdgeAdd() != nil ||
			value.GetOp().GetReplicatedReceiptEdgeContributionDelete() != nil || value.GetOp().GetEdgeCreateEffect() != nil {
			return nil, walwire.Invalidf("receipt mutation requires accepted-effect envelope")
		}
		kind = walwire.KindGraph
		body, err = encodeReceiptWALGraph(value)
	case *graphMutationEnvelope:
		kind = walwire.KindMixedMutation
		body, err = encodeGraphMutationWAL(value)
	case *edgeCreateEnvelope:
		kind = walwire.KindEdgeCreate
		body, err = encodeEdgeCreateWAL(value)
	case *edgeDeleteReceiptEnvelope:
		kind = walwire.KindEdgeDelete
		body, err = encodeReceiptEdgeDeleteWAL(value)
	case *edgeContributionDeleteReceiptEnvelope:
		kind = walwire.KindEdgeContributionDelete
		body, err = encodeReceiptEdgeContributionDeleteWAL(value)
	case *vertexPutReceiptEnvelope:
		kind = walwire.KindVertexPut
		body, err = encodeReceiptVertexPutWAL(value)
	case *vertexDeleteReceiptEnvelope:
		kind = walwire.KindVertexDelete
		body, err = encodeReceiptVertexDeleteWAL(value)
	case *graphDeleteEffectEnvelope:
		kind = walwire.KindGraphDeleteEffect
		body, err = encodeGraphDeleteEffectWAL(value)
	case *graphPutEffectEnvelope:
		kind = walwire.KindGraphPutEffect
		body, err = encodeGraphPutEffectWAL(value)
	case *graphAddEffectEnvelope:
		kind = walwire.KindGraphAddEffect
		body, err = encodeGraphAddEffectWAL(value)
	default:
		return nil, walwire.Invalidf("unexpected operation type %T", op)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
	}
	if reserveProof || proof != nil {
		record, err := walwire.EncodeRecordWithProofSpace(kind, body, prefix)
		if err != nil || proof == nil {
			return record, err
		}
		return appendTarpRelayProof(record, prefix, proof)
	}
	return walwire.EncodeRecord(kind, body, prefix)
}

// decodeReceiptWALUnion requires an exact version, kind, reserved header,
// length and inner representation. The relay reader checks the storage digest
// and validates the decoded operation against its sequence and HLC.
func decodeReceiptWALUnion(raw []byte) (mutationlog.MutationOp, error) {
	return decodeReceiptWALUnionForDelivery(raw, nil)
}

func decodeReceiptWALUnionForDelivery(raw []byte, delivery *relayDelivery) (mutationlog.MutationOp, error) {
	kind, body, proof, err := walwire.DecodeRecordWithProof(raw)
	if err != nil {
		return nil, err
	}
	if proof != nil && delivery != nil {
		if err := delivery.reserveOriginalProof(); err != nil {
			return nil, err
		}
	}
	op, err := decodeReceiptWALBody(kind, body, delivery)
	if err != nil {
		return nil, err
	}
	if proof == nil {
		return op, nil
	}
	return &nativeRelayOriginal{op: op, proof: [historycoverage.OriginalProofBytes]byte(proof)}, nil
}

func decodeReceiptWALBody(kind byte, body []byte, delivery *relayDelivery) (mutationlog.MutationOp, error) {
	if delivery != nil {
		switch kind {
		case walwire.KindGraph, walwire.KindGraphPutEffect, walwire.KindGraphDeleteEffect:
			// The inner Graph preflight reserves the decoder and sidecar.
		default:
			if err := delivery.reserveFallback(); err != nil {
				return nil, err
			}
		}
	}
	switch kind {
	case walwire.KindMixedMutation:
		return decodeGraphMutationWAL(body)
	case walwire.KindGraph:
		var preflight func(walwire.GraphDecodeShape) error
		if delivery != nil {
			preflight = func(shape walwire.GraphDecodeShape) error {
				return delivery.reserveGraph(shape, 0)
			}
		}
		value, err := walwire.DecodeGraphWithPreflight(body, false, preflight, validateReceiptWALGraph)
		if err != nil {
			return nil, err
		}
		if isAnyGraphDelete(value) {
			return nil, walwire.Invalidf("graph Delete lacks accepted-effect envelope")
		}
		return value, nil
	case walwire.KindEdgeDelete:
		value, err := decodeReceiptEdgeDeleteWAL(body)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return value, nil
	case walwire.KindEdgeContributionDelete:
		value, err := decodeReceiptEdgeContributionDeleteWAL(body)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return value, nil
	case walwire.KindGraphDeleteEffect:
		value, err := decodeGraphDeleteEffectWAL(body, delivery)
		if err != nil {
			return nil, err
		}
		return value, nil
	case walwire.KindGraphPutEffect:
		return decodeGraphPutEffectWAL(body, delivery)
	case walwire.KindEdgeCreate:
		return decodeEdgeCreateWAL(body)
	case walwire.KindGraphAddEffect:
		return decodeGraphAddEffectWAL(body)
	case walwire.KindVertexPut:
		value, err := decodeReceiptVertexPutWAL(body)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return value, nil
	case walwire.KindVertexDelete:
		value, err := decodeReceiptVertexDeleteWAL(body)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return value, nil
	default:
		return nil, walwire.Invalidf("unknown operation kind %d", kind)
	}
}

// Validate the decoded operation against its relay entry before applying it.
// The enclosing sequence belongs to this replica. Each origin has its own sequence.
func validateReceiptWALUnionEntry(entry mutationlog.Entry) error {
	if entry.Seq == 0 {
		return walwire.Invalidf("zero relay sequence")
	}
	entry.Op, _ = unwrapNativeRelayOriginal(entry.Op)
	switch value := entry.Op.(type) {
	case *graphMutationEnvelope:
		if _, err := encodeGraphMutationWAL(value); err != nil {
			return err
		}
		if !entry.HLC.Equal(value.HLC) {
			return walwire.Invalidf("mixed graph mutation frame HLC differs")
		}
		return nil
	case *pb.Mutation:
		if isAnyGraphDelete(value) {
			return walwire.Invalidf("graph Delete lacks accepted-effect envelope")
		}
		if value.GetOp().GetReplicatedReceiptEdgeAdd() != nil ||
			value.GetOp().GetReplicatedReceiptEdgeContributionDelete() != nil || value.GetOp().GetEdgeCreateEffect() != nil {
			return walwire.Invalidf("receipt mutation lacks accepted-effect envelope")
		}
		if err := validateReceiptWALGraph(value); err != nil {
			return err
		}
		var node hlc.NodeID
		copy(node[:], value.GetHlc().GetNodeId())
		payloadHLC := hlc.Timestamp{WallNs: value.GetHlc().GetWallNs(), Logical: value.GetHlc().GetLogical(), NodeID: node}
		if !entry.HLC.Equal(payloadHLC) {
			return walwire.Invalidf("relay HLC differs from graph mutation HLC")
		}
		return nil
	case *graphDeleteEffectEnvelope:
		if err := validateGraphDeleteEffectEnvelope(value); err != nil {
			return err
		}
		m := value.Mutation
		var node hlc.NodeID
		copy(node[:], m.GetHlc().GetNodeId())
		payloadHLC := hlc.Timestamp{WallNs: m.GetHlc().GetWallNs(), Logical: m.GetHlc().GetLogical(), NodeID: node}
		if !entry.HLC.Equal(payloadHLC) {
			return walwire.Invalidf("relay HLC differs from graph Delete effect HLC")
		}
		return nil
	case *graphPutEffectEnvelope:
		if err := validateGraphPutEffectEnvelope(value); err != nil {
			return err
		}
		m := value.Mutation
		var node hlc.NodeID
		copy(node[:], m.GetHlc().GetNodeId())
		payloadHLC := hlc.Timestamp{WallNs: m.GetHlc().GetWallNs(), Logical: m.GetHlc().GetLogical(), NodeID: node}
		if !entry.HLC.Equal(payloadHLC) {
			return walwire.Invalidf("relay HLC differs from graph Put effect HLC")
		}
		return nil
	case *graphAddEffectEnvelope:
		if err := validateGraphAddEffectEnvelope(value); err != nil {
			return err
		}
		payloadHLC := value.HLC
		if !value.receiptBearing() {
			payloadHLC = hlcFromProto(value.graphOnly.GetHlc())
		}
		if !entry.HLC.Equal(payloadHLC) {
			return walwire.Invalidf("relay HLC differs from graph Add effect HLC")
		}
		return nil
	case *edgeCreateEnvelope:
		if _, err := value.wire(); err != nil {
			return err
		}
		if !entry.HLC.Equal(value.HLC) {
			return walwire.Invalidf("Create WAL HLC differs")
		}
		return nil
	case *edgeDeleteReceiptEnvelope:
		if err := validateReceiptEdgeDeleteWALEntry(entry); err != nil {
			return fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return nil
	case *edgeContributionDeleteReceiptEnvelope:
		if err := validateReceiptEdgeContributionDeleteWALEntry(entry); err != nil {
			return fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return nil
	case *vertexPutReceiptEnvelope:
		if err := validateReceiptVertexPutWALEntry(entry); err != nil {
			return fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return nil
	case *vertexDeleteReceiptEnvelope:
		if err := validateReceiptVertexDeleteWALEntry(entry); err != nil {
			return fmt.Errorf("%w: %w", walwire.ErrInvalidRecord, err)
		}
		return nil
	default:
		return walwire.Invalidf("unexpected operation type %T", entry.Op)
	}
}

func encodeReceiptWALGraph(m *pb.Mutation) ([]byte, error) {
	return walwire.EncodeGraph(m, validateReceiptWALGraph)
}

func decodeReceiptWALGraph(body []byte) (*pb.Mutation, error) {
	return walwire.DecodeGraph(body, false, validateReceiptWALGraph)
}

func decodeEffectWALGraph(body []byte) (*pb.Mutation, error) {
	return walwire.DecodeGraph(body, true, validateReceiptWALGraph)
}

func validateReceiptWALGraph(m *pb.Mutation) error {
	if err := walwire.ValidateGraphShape(m); err != nil {
		return err
	}
	if err := validateMutationEdgeSourceWeights(m.GetOp()); err != nil {
		return walwire.Invalidf("graph edge source: %v", err)
	}
	if err := validateGraphMutationFields(m); err != nil {
		return walwire.Invalidf("graph value or deadline: %v", err)
	}
	if err := validateSyntheticAddMutationBounds(m); err != nil {
		return walwire.Invalidf("graph Add identity: %v", err)
	}
	if _, err := mutationTombstoneExpiration(m, m.GetTombstoneExpiration() != nil); err != nil {
		return walwire.Invalidf("graph Delete deadline: %v", err)
	}
	return walwire.RejectUnknownFields(m.ProtoReflect())
}
