package walwire

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
)

// GraphHeaderSize bounds the inner graph header's three uint32 fields.
const GraphHeaderSize = 12 // protobuf length, repeated-slot count, nil count

// Every reachable Mutation field is reviewed before advancing this pin.
const graphSchemaFingerprint = "5cc314dd51445c81adf4be941e2d26b0bb80b747ac15c2d6fc1b0d95c214dbb2"

var graphMutationDescriptor = (&pb.Mutation{}).ProtoReflect().Descriptor()

var graphSchemaError = sync.OnceValue(func() error {
	digest := protoschema.Fingerprint(graphMutationDescriptor)
	if digest != graphSchemaFingerprint {
		return Invalidf("WAL union v10 graph schema changed: %s", digest)
	}
	return nil
})

// CheckGraphSchema verifies that the generated mutation schema matches the
// schema this relay format admits.
func CheckGraphSchema() error {
	return graphSchemaError()
}

type graphEncoding struct {
	arm       repeatedArm
	protoSize int
	nilCount  int
}

func (e graphEncoding) headerSize() int { return GraphHeaderSize + e.nilCount*4 }

func prepareGraphEncoding(m *pb.Mutation, validate func(*pb.Mutation) error) (graphEncoding, error) {
	if err := validate(m); err != nil {
		return graphEncoding{}, err
	}
	arm, err := graphArm(m)
	if err != nil {
		return graphEncoding{}, err
	}
	layout := graphEncoding{arm: arm, protoSize: proto.Size(m)}
	for i := 0; i < arm.count; i++ {
		if nilProtoMessage(arm.at(i)) {
			layout.nilCount++
		}
	}
	maxBody := MaxRecordBytes - RecordHeaderSize
	if layout.nilCount > (maxBody-GraphHeaderSize)/4 || layout.protoSize < 0 ||
		layout.protoSize > maxBody-layout.headerSize() {
		return graphEncoding{}, Invalidf("graph mutation exceeds relay frame limit")
	}
	return layout, nil
}

// GraphEncodedSize checks the graph body and returns the exact deterministic
// encoded size including its nil-slot sidecar, without serializing the graph.
func GraphEncodedSize(m *pb.Mutation, validate func(*pb.Mutation) error) (int, error) {
	layout, err := prepareGraphEncoding(m, validate)
	if err != nil {
		return 0, err
	}
	if invalid := invalidGraphString(m.ProtoReflect()); invalid != "" {
		return 0, Invalidf("marshal graph mutation: field %s contains invalid UTF-8", invalid)
	}
	return layout.headerSize() + layout.protoSize, nil
}

// EncodeGraph writes a checked Protobuf graph body with its nil-slot sidecar.
// validate is the owning mutation validation, invoked before serialization.
func EncodeGraph(m *pb.Mutation, validate func(*pb.Mutation) error) ([]byte, error) {
	layout, err := prepareGraphEncoding(m, validate)
	if err != nil {
		return nil, err
	}
	header := layout.headerSize()
	size := header + layout.protoSize
	body, err := (proto.MarshalOptions{Deterministic: true}).MarshalAppend(make([]byte, header, size), m)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal graph mutation: %w", ErrInvalidRecord, err)
	}
	if len(body) != size {
		return nil, Invalidf("encoded graph mutation differs from checked size")
	}
	binary.BigEndian.PutUint32(body[:4], uint32(layout.protoSize))
	binary.BigEndian.PutUint32(body[4:8], uint32(layout.arm.count))
	binary.BigEndian.PutUint32(body[8:12], uint32(layout.nilCount))
	offset := GraphHeaderSize
	for i := 0; i < layout.arm.count; i++ {
		if nilProtoMessage(layout.arm.at(i)) {
			binary.BigEndian.PutUint32(body[offset:offset+4], uint32(i))
			offset += 4
		}
	}
	return body, nil
}

// The pinned graph messages use proto3 strings. Deterministic Marshal
// validates UTF-8, whereas proto.Size only counts encoded field lengths.
func invalidGraphString(m protoreflect.Message) protoreflect.FullName {
	if !m.IsValid() {
		return ""
	}
	var invalid protoreflect.FullName
	m.Range(func(fd protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		switch {
		case fd.IsList():
			list := value.List()
			for i := 0; i < list.Len() && invalid == ""; i++ {
				invalid = invalidGraphStringValue(fd, list.Get(i))
			}
		case fd.IsMap():
			value.Map().Range(func(key protoreflect.MapKey, item protoreflect.Value) bool {
				invalid = invalidGraphStringValue(fd.MapKey(), key.Value())
				if invalid == "" {
					invalid = invalidGraphStringValue(fd.MapValue(), item)
				}
				return invalid == ""
			})
		default:
			invalid = invalidGraphStringValue(fd, value)
		}
		return invalid == ""
	})
	return invalid
}

func invalidGraphStringValue(fd protoreflect.FieldDescriptor, value protoreflect.Value) protoreflect.FullName {
	switch fd.Kind() {
	case protoreflect.StringKind:
		if !utf8.ValidString(value.String()) {
			return fd.FullName()
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return invalidGraphString(value.Message())
	}
	return ""
}

// DecodeGraph checks raw wire fields, runs the owning mutation validation
// and then restores the sidecar's original nil request slots.
func DecodeGraph(body []byte, allowEffectArms bool, validate func(*pb.Mutation) error) (*pb.Mutation, error) {
	return DecodeGraphWithPreflight(body, allowEffectArms, nil, validate)
}

// GraphDecodeShape describes one ordinary Graph body, including the Graph
// header and its nil-index sidecar. Each protobuf occurrence is counted,
// including empty repeated messages and duplicate singular fields. The
// counts describe the wire shape before protobuf unmarshal. DeclaredSlots
// comes from the header and decode checks it against the actual operation arm.
type GraphDecodeShape struct {
	BodyBytes, ProtobufBytes, DeclaredSlots, NilIndexes   uint64
	Messages, Fields, OneofFields, RepeatedElements       uint64
	StringFields, StringBytes, ByteFields, ByteFieldBytes uint64
}

// DecodeGraphWithPreflight makes the checked wire shape available immediately
// before Unmarshal. A refusal is returned unchanged. The caller owns any
// reservation and keeps it through its use of the decoded mutation.
func DecodeGraphWithPreflight(body []byte, allowEffectArms bool, beforeDecode func(GraphDecodeShape) error, validate func(*pb.Mutation) error) (*pb.Mutation, error) {
	if len(body) < GraphHeaderSize || len(body) > MaxRecordBytes-RecordHeaderSize {
		return nil, Invalidf("invalid graph body size %d", len(body))
	}
	protoLen := binary.BigEndian.Uint32(body[:4])
	repeatedCount := binary.BigEndian.Uint32(body[4:8])
	nilCount := binary.BigEndian.Uint32(body[8:12])
	if nilCount > uint32((len(body)-GraphHeaderSize)/4) {
		return nil, Invalidf("nil-slot index table is truncated")
	}
	indexBytes := int(nilCount) * 4
	if uint64(protoLen) != uint64(len(body)-GraphHeaderSize-indexBytes) {
		return nil, Invalidf("graph protobuf length mismatch")
	}
	indexes := body[GraphHeaderSize : GraphHeaderSize+indexBytes]
	encoded := body[GraphHeaderSize+indexBytes:]
	if nilCount > repeatedCount {
		return nil, Invalidf("nil-slot count exceeds graph slot count")
	}
	var previous uint32
	for i := uint32(0); i < nilCount; i++ {
		index := binary.BigEndian.Uint32(indexes[i*4:])
		if index >= repeatedCount || (i > 0 && index <= previous) {
			return nil, Invalidf("nil-slot index is out of range or unordered")
		}
		previous = index
	}
	if err := CheckGraphSchema(); err != nil {
		return nil, err
	}
	shape := GraphDecodeShape{
		BodyBytes: uint64(len(body)), ProtobufBytes: uint64(protoLen), DeclaredSlots: uint64(repeatedCount), NilIndexes: uint64(nilCount),
	}
	if err := scanGraphWire(encoded, graphMutationDescriptor, 0, allowEffectArms, &shape); err != nil {
		return nil, err
	}
	if shape.DeclaredSlots > shape.RepeatedElements {
		return nil, Invalidf("declared graph slots exceed repeated wire values")
	}
	if beforeDecode != nil {
		if err := beforeDecode(shape); err != nil {
			return nil, err
		}
	}
	var m pb.Mutation
	if err := (proto.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(encoded, &m); err != nil {
		return nil, fmt.Errorf("%w: unmarshal graph mutation: %w", ErrInvalidRecord, err)
	}
	if err := validate(&m); err != nil {
		return nil, err
	}
	arm, err := graphArm(&m)
	if err != nil {
		return nil, err
	}
	if uint64(repeatedCount) != uint64(arm.count) {
		return nil, Invalidf("repeated-slot count differs from graph arm")
	}
	// Deterministic marshaling is useful for this binary's writes, but the
	// protobuf library does not promise identical bytes across versions.
	// Replay accepts all valid known-field encodings (including duplicate
	// scalar fields with protobuf's last-value-wins semantics).
	for i := uint32(0); i < nilCount; i++ {
		index := binary.BigEndian.Uint32(indexes[i*4:])
		if item := arm.at(int(index)); nilProtoMessage(item) || proto.Size(item) != 0 {
			return nil, Invalidf("nil-slot index points to nonempty message")
		}
		arm.clear(int(index))
	}
	return &m, nil
}

// ValidateGraphShape checks the pinned graph schema and top-level wire fields.
func ValidateGraphShape(m *pb.Mutation) error {
	if err := CheckGraphSchema(); err != nil {
		return err
	}
	if m == nil || m.GetSeq() == 0 || m.GetHlc() == nil || m.GetHlc().GetWallNs() <= 0 ||
		len(m.GetOrigin()) != len(hlc.NodeID{}) || len(m.GetHlc().GetNodeId()) != len(hlc.NodeID{}) ||
		(hlc.NodeID(m.GetOrigin()) == (hlc.NodeID{})) || !bytes.Equal(m.GetOrigin(), m.GetHlc().GetNodeId()) {
		return Invalidf("invalid graph origin, sequence, or HLC")
	}
	if proof := m.GetD4OriginalProof(); len(proof) != 0 && len(proof) != historycoverage.OriginalProofBytes {
		return Invalidf("invalid Original D4 proof size")
	}
	if _, err := graphArm(m); err != nil {
		return err
	}
	if err := rejectGraphReceiptContext(m); err != nil {
		return err
	}
	return nil
}

func rejectGraphReceiptContext(m *pb.Mutation) error {
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_AddEdge:
		if op != nil && op.AddEdge != nil && op.AddEdge.GetReceiptContext() != nil {
			return Invalidf("graph AddEdge cannot carry receipt context")
		}
	case *pb.MutationOp_AddEdges:
		if op != nil && op.AddEdges != nil && op.AddEdges.GetReceiptContext() != nil {
			return Invalidf("graph AddEdges cannot carry receipt context")
		}
	case *pb.MutationOp_PutVertex:
		if op.PutVertex.GetReceiptContext() != nil {
			return Invalidf("graph PutVertex cannot carry a receipt context")
		}
	case *pb.MutationOp_PutVertices:
		if op.PutVertices.GetReceiptContext() != nil {
			return Invalidf("graph PutVertices cannot carry a receipt context")
		}
	case *pb.MutationOp_DeleteVertex:
		if op.DeleteVertex.GetReceiptContext() != nil {
			return Invalidf("graph DeleteVertex cannot carry a receipt context")
		}
	case *pb.MutationOp_DeleteVertices:
		if op.DeleteVertices.GetReceiptContext() != nil {
			return Invalidf("graph DeleteVertices cannot carry a receipt context")
		}
	case *pb.MutationOp_DeleteEdge:
		if op.DeleteEdge.GetReceiptContext() != nil {
			return Invalidf("graph DeleteEdge cannot carry a receipt context")
		}
	case *pb.MutationOp_DeleteEdges:
		if op.DeleteEdges.GetReceiptContext() != nil {
			return Invalidf("graph DeleteEdges cannot carry a receipt context")
		}
	case *pb.MutationOp_DeleteEdgeContribution:
		if op.DeleteEdgeContribution.GetReceiptContext() != nil {
			return Invalidf("graph DeleteEdgeContribution cannot carry a receipt context")
		}
	case *pb.MutationOp_DeleteEdgeContributions:
		if op.DeleteEdgeContributions.GetReceiptContext() != nil {
			return Invalidf("graph DeleteEdgeContributions cannot carry a receipt context")
		}
	}
	return nil
}

type repeatedArm struct {
	count int
	at    func(int) proto.Message
	clear func(int)
}

// Every current MutationOp arm is explicit here. Ordinary Put/Add batches can
// contain nil slots, which protobuf normalizes to empty messages on unmarshal.
// The sidecar restores those exact slots for graph replay. Replicated Put
// batches are stricter: serving apply rejects missing entries and outcomes.
func graphArm(m *pb.Mutation) (repeatedArm, error) {
	if m == nil || m.Op == nil {
		return repeatedArm{}, Invalidf("missing graph mutation operation")
	}
	switch value := m.Op.GetOp().(type) {
	case *pb.MutationOp_PutVertex:
		if value != nil && value.PutVertex != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_PutVertices:
		if value == nil || value.PutVertices == nil {
			break
		}
		items := value.PutVertices.Vertices
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_DeleteVertex:
		if value != nil && value.DeleteVertex != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_DeleteVertices:
		if value != nil && value.DeleteVertices != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_DeleteVerticesByPrefix:
		if value != nil && value.DeleteVerticesByPrefix != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_AddEdge:
		if value != nil && value.AddEdge != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_AddEdges:
		if value == nil || value.AddEdges == nil {
			break
		}
		items := value.AddEdges.Edges
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_PutEdge:
		if value != nil && value.PutEdge != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_PutEdges:
		if value == nil || value.PutEdges == nil {
			break
		}
		items := value.PutEdges.Edges
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_DeleteEdge:
		if value != nil && value.DeleteEdge != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_DeleteEdges:
		if value == nil || value.DeleteEdges == nil {
			break
		}
		items := value.DeleteEdges.Edges
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_DeleteEdgeContribution:
		if value != nil && value.DeleteEdgeContribution != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_DeleteEdgeContributions:
		if value == nil || value.DeleteEdgeContributions == nil {
			break
		}
		items := value.DeleteEdgeContributions.Contributions
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_DeleteEdgesByPrefix:
		if value != nil && value.DeleteEdgesByPrefix != nil {
			return repeatedArm{}, nil
		}
	case *pb.MutationOp_ReplicatedPutVertices:
		if value == nil || value.ReplicatedPutVertices == nil {
			break
		}
		items := value.ReplicatedPutVertices.Entries
		for i, item := range items {
			if item == nil || item.GetOutcome() == nil {
				return repeatedArm{}, Invalidf("replicated Vertex Put entry %d has no outcome", i)
			}
		}
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_ReplicatedPutEdges:
		if value == nil || value.ReplicatedPutEdges == nil {
			break
		}
		items := value.ReplicatedPutEdges.Entries
		for i, item := range items {
			if item == nil || item.GetOutcome() == nil {
				return repeatedArm{}, Invalidf("replicated Edge Put entry %d has no outcome", i)
			}
		}
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_EdgeCreateEffect:
		if value == nil || value.EdgeCreateEffect == nil {
			break
		}
		items := value.EdgeCreateEffect.Items
		for i, item := range items {
			if item == nil || item.GetOriginal() == nil {
				return repeatedArm{}, Invalidf("Create effect item %d is incomplete", i)
			}
		}
		return repeatedArm{len(items), func(i int) proto.Message { return items[i] }, func(i int) { items[i] = nil }}, nil
	case *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		if value == nil || value.ReplicatedReceiptEdgeAdd == nil {
			break
		}
		items := value.ReplicatedReceiptEdgeAdd.Items
		for i, item := range items {
			if item == nil || item.GetOriginal() == nil || item.GetReceipt() == nil {
				return repeatedArm{}, Invalidf(
					"replicated receipt Edge Add item %d is incomplete",
					i,
				)
			}
		}
		return repeatedArm{
			len(items),
			func(i int) proto.Message { return items[i] },
			func(i int) { items[i] = nil },
		}, nil
	default:
		return repeatedArm{}, Invalidf("unknown graph mutation operation %T", m.Op.GetOp())
	}
	return repeatedArm{}, Invalidf("nil graph mutation operation %T", m.Op.GetOp())
}

func nilProtoMessage(m proto.Message) bool {
	return m == nil || protoschema.IsNilPointer(m)
}

// RejectUnknownFields reports invalid Protobuf shape with the relay record error.
func RejectUnknownFields(m protoreflect.Message) error {
	if err := protoschema.RejectUnknownFields(m); err != nil {
		return Invalidf("graph mutation %v", err)
	}
	return nil
}
