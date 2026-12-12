package dataruntime

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"google.golang.org/protobuf/proto"
)

var errInvalidTarpLocalOriginal = errors.New("invalid latest local Original witness")

// The selected relay cut holds one witness of the exact last local Original,
// independent of retained relay rows. Zero is an unknown witness.
type tarpLocalOriginal struct {
	seq    uint64
	digest [sha256.Size]byte
}

func (original tarpLocalOriginal) carry(localSeq uint64) tarpLocalOriginal {
	if original.seq != localSeq {
		return tarpLocalOriginal{}
	}
	return original
}

// Use the canonical Graph body already present in the validated WAL. Receipt
// projections are detached by their typed WAL owners and can be reduced in
// place after the caller has derived its graph keys.
func tarpLocalOriginalForRecord(op mutationlog.MutationOp, raw []byte, m *pb.Mutation) (tarpLocalOriginal, error) {
	kind, body, _, err := walwire.DecodeRecordWithProof(raw)
	if err != nil {
		return tarpLocalOriginal{}, err
	}
	op, _ = unwrapNativeRelayOriginal(op)
	_, receipt := receiptWALEnvelopeInfo(op)
	receipt = receipt && kind != walwire.KindEdgeCreate
	if receipt {
		if len(m.GetD4OriginalProof()) != 0 {
			m = withoutAuthorProof(m)
		}
		if !stripTarpReceiptProjection(m.GetOp()) {
			return tarpLocalOriginal{}, errInvalidTarpLocalOriginal
		}
		body, err = (proto.MarshalOptions{Deterministic: true}).Marshal(m)
		if err != nil {
			return tarpLocalOriginal{}, err
		}
	} else {
		switch kind {
		case walwire.KindGraph, walwire.KindEdgeCreate:
		case walwire.KindGraphDeleteEffect:
			body, err = tarpOriginalGraphBody(body, 0, 4)
		case walwire.KindGraphPutEffect:
			body, err = tarpOriginalGraphBody(body, 8, graphPutEffectWALHeaderSize)
		case walwire.KindGraphAddEffect:
			body, err = tarpOriginalGraphBody(body, 8, graphAddEffectWALHeaderSize)
		default:
			err = errInvalidTarpLocalOriginal
		}
		if err != nil {
			return tarpLocalOriginal{}, err
		}
	}
	return digestTarpOriginal(m.GetSeq(), receipt, body)
}

func tarpOriginalGraphBody(body []byte, lengthOffset, headerSize int) ([]byte, error) {
	if len(body) < headerSize {
		return nil, errInvalidTarpLocalOriginal
	}
	size := binary.BigEndian.Uint32(body[lengthOffset:])
	if size == 0 || uint64(size) > uint64(len(body)-headerSize) {
		return nil, errInvalidTarpLocalOriginal
	}
	return body[headerSize : headerSize+int(size)], nil
}

func stripTarpReceiptProjection(op *pb.MutationOp) bool {
	switch value := op.GetOp().(type) {
	case *pb.MutationOp_ReplicatedReceiptVertexPut:
		for _, item := range value.ReplicatedReceiptVertexPut.Items {
			item.Accepted = nil
		}
	case *pb.MutationOp_ReplicatedReceiptVertexDelete:
		for _, item := range value.ReplicatedReceiptVertexDelete.Items {
			item.CausallyAccepted = false
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		for _, item := range value.ReplicatedReceiptEdgeAdd.Items {
			item.CausallyAccepted = false
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeDelete:
		for _, item := range value.ReplicatedReceiptEdgeDelete.Items {
			item.CausallyAccepted = false
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeContributionDelete:
		for _, item := range value.ReplicatedReceiptEdgeContributionDelete.Items {
			item.CausallyAccepted = false
		}
	case *pb.MutationOp_GraphMutation:
		value.GraphMutation.Projection = nil
	default:
		return false
	}
	return true
}
