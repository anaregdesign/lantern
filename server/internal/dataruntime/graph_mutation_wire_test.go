package dataruntime

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"testing"

	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGraphMutationWireRoundTrip(t *testing.T) {
	e := graphMutationEnvelopeFixture(t)
	if _, err := encodeGraphMutationWAL((*graphMutationEnvelope)(nil)); err == nil {
		t.Fatal("nil envelope accepted")
	}
	typedNil := proto.Clone(e.GraphMutation()).(*pb.Mutation)
	typedNil.Op.Op = (*pb.MutationOp_GraphMutation)(nil)
	if _, err := decodeGraphMutation(typedNil); err == nil {
		t.Fatal("typed nil arm accepted")
	}
	raw, err := encodeReceiptWALUnion(e)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeReceiptWALUnion(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !sameGraphMutationIntent(e, decoded.(*graphMutationEnvelope)) || !proto.Equal(e.GraphMutation(), decoded.(*graphMutationEnvelope).GraphMutation()) {
		t.Fatal("round trip drift")
	}
	if err := validateReceiptWALUnionEntry(mutationlog.Entry{Seq: 1, HLC: hlcFromProto(e.GraphMutation().GetHlc()), Op: decoded}); err != nil {
		t.Fatal(err)
	}
	size, err := e.replicationFrameSize()
	frame, frameErr := subscribeMutationFrame(e)
	if err != nil || frameErr != nil || size != proto.Size(frame) {
		t.Fatal(size, err, frameErr)
	}
	legacy := append([]byte(nil), raw...)
	legacy[4] = 9
	if _, err := decodeReceiptWALUnion(legacy); err == nil {
		t.Fatal("V9 accepted mixed kind")
	}
	body, err := encodeGraphMutationWAL(e)
	if err != nil {
		t.Fatal(err)
	}
	var persisted pb.Mutation
	if err := proto.Unmarshal(body, &persisted); err != nil {
		t.Fatal(err)
	}
	// Canonical mixed-item digests for Put a="first", Put b="second" and
	// Add a→b with weight 2 and contribution ID {1}.
	wantDigests := []string{
		"0f0781220002fa6c2a418c74dbff0ba094fe5ffcdf88791a4e93f47c3e446bc4",
		"1c61b3557ab2d041c040ce8e96c030f55bf6048bf52d7b2479b922b8776b3570",
		"fdd49fe9650007e64b08bd14ea2a4f7fe687d82f8ab8e6959a24b309c316c781",
	}
	persistedItems := persisted.GetOp().GetGraphMutation().GetItems()
	if len(persistedItems) != len(wantDigests) {
		t.Fatalf("persisted %d items, want %d", len(persistedItems), len(wantDigests))
	}
	for i, want := range wantDigests {
		got := persistedItems[i].GetReceipt().GetIntentSha256()
		if hex.EncodeToString(got) != want {
			t.Fatalf("persisted item %d digest = %x, want %s", i, got, want)
		}
	}
	// A new arm disguised as the frozen legacy graph kind must also fail.
	graphBody := make([]byte, walwire.GraphHeaderSize+len(body))
	binary.BigEndian.PutUint32(graphBody, uint32(len(body)))
	copy(graphBody[walwire.GraphHeaderSize:], body)
	if _, err := decodeReceiptWALGraph(graphBody); err == nil {
		t.Fatal("legacy graph tag accepted mixed arm")
	}
	for name, malformed := range map[string][]byte{
		"unknown":          protowire.AppendVarint(protowire.AppendTag(append([]byte(nil), body...), 99, protowire.VarintType), 1),
		"duplicate scalar": protowire.AppendVarint(protowire.AppendTag(append([]byte(nil), body...), 2, protowire.VarintType), e.GraphMutation().GetSeq()),
		"duplicate op":     protowire.AppendBytes(protowire.AppendTag(append([]byte(nil), body...), 4, protowire.BytesType), mustMarshalGraphTest(t, e.GraphMutation().GetOp())),
		"truncated":        body[:len(body)-1],
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeGraphMutationWAL(malformed); err == nil {
				t.Fatal("malformed raw wire accepted")
			}
		})
	}
}

func mustMarshalGraphTest(t *testing.T, m proto.Message) []byte {
	t.Helper()
	raw, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestGraphMutationWireRejectsOriginProjectionDrift(t *testing.T) {
	e := graphMutationEnvelopeFixture(t)
	for _, tc := range []struct {
		name string
		edit func(*pb.ReplicatedGraphMutation)
	}{
		{"digest", func(c *pb.ReplicatedGraphMutation) { c.Items[0].Receipt.IntentSha256[0] ^= 1 }},
		{"global count", func(c *pb.ReplicatedGraphMutation) { c.Items[2].Receipt.ItemCount = 1 }},
		{"missing manifest", func(c *pb.ReplicatedGraphMutation) { c.Items[0] = nil }},
		{"duplicate projection", func(c *pb.ReplicatedGraphMutation) { c.Projection = append(c.Projection, c.Projection[0]) }},
		{"unaccepted edge", func(c *pb.ReplicatedGraphMutation) { c.Items[2].EdgeAccepted = false }},
		{"permanent barrier", func(c *pb.ReplicatedGraphMutation) {
			c.Projection[0].GetPutVertex().Outcome = &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: "a"}}
		}},
		{"typed nil", func(c *pb.ReplicatedGraphMutation) {
			c.Projection[0].GetPutVertex().Outcome = (*pb.ReplicatedPutVertex_Live)(nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := proto.Clone(e.GraphMutation()).(*pb.Mutation)
			tc.edit(m.GetOp().GetGraphMutation())
			if _, err := decodeGraphMutation(m); err == nil {
				t.Fatal("drift accepted")
			}
		})
	}
}

func TestGraphMutationInputOwnership(t *testing.T) {
	for _, test := range []struct {
		name string
		read func(*pb.Mutation) (*graphMutationEnvelope, error)
		take bool
	}{
		{name: "borrowed", read: decodeGraphMutation},
		{name: "owned", read: takeGraphMutation, take: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := graphMutationEnvelopeFixture(t).GraphMutation()
			call := m.GetOp().GetGraphMutation()
			originals, projection := call.GetItems(), call.GetProjection()
			originals[1].GetOriginal().GetPutVertex().Expiration = &timestamppb.Timestamp{Seconds: 5}
			projection[1].GetPutVertex().Outcome = &pb.ReplicatedPutVertex_CausalBarrier{
				CausalBarrier: &pb.VertexCausalBarrier{Key: "b"},
			}
			digest, _, err := graphMutationDigest(originals[1].GetOriginal(), m.GetNamespaceFormat())
			if err != nil {
				t.Fatal(err)
			}
			originals[1].GetReceipt().IntentSha256 = digest[:]
			want, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			e, err := test.read(m)
			if err != nil {
				t.Fatal(err)
			}
			if (e.Original[0] == originals[0].GetOriginal()) != test.take ||
				(e.Projection[0].GetPutVertex().GetLive() == projection[0].GetPutVertex().GetLive()) != test.take ||
				(e.Projection[1].GetPutVertex().GetCausalBarrier() == projection[1].GetPutVertex().GetCausalBarrier()) != test.take {
				t.Fatal("original and projection ownership did not match the input contract")
			}
			if !test.take {
				originals[0].GetOriginal().GetPutVertex().Key = "caller changed original"
				projection[0].GetPutVertex().GetLive().Key = "caller changed live projection"
				projection[1].GetPutVertex().GetCausalBarrier().Key = "caller changed barrier"
			}
			got, err := encodeGraphMutationWAL(e)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("ownership transfer changed WAL bytes: %v", err)
			}
		})
	}
}

func TestGraphMutationWALPreservesDistinctProjectionBytes(t *testing.T) {
	m := graphMutationEnvelopeFixture(t).GraphMutation()
	call := m.GetOp().GetGraphMutation()
	original := call.Items[0].GetOriginal()
	original.GetPutVertex().Value = &pb.Vertex_Float64{Float64: math.Float64frombits(0x7ff8000000000001)}
	live := call.Projection[0].GetPutVertex().GetLive()
	live.Value = &pb.Vertex_Float64{Float64: math.Float64frombits(0x7ff8000000000002)}
	digest, _, err := graphMutationDigest(original, m.GetNamespaceFormat())
	if err != nil {
		t.Fatal(err)
	}
	call.Items[0].Receipt.IntentSha256 = digest[:]
	if !proto.Equal(original.GetPutVertex(), live) || bytes.Equal(mustMarshalGraphTest(t, original.GetPutVertex()), mustMarshalGraphTest(t, live)) {
		t.Fatal("fixture does not distinguish protobuf equality from serialized equality")
	}
	borrowed, err := validateGraphMutationOrigin(m)
	if err != nil {
		t.Fatal(err)
	}
	if borrowed.Original[0] != original || len(borrowed.Projection) != 0 {
		t.Fatal("peer validation copied the input or retained its projection")
	}
	if _, err := encodeGraphMutationWAL(borrowed); !errors.Is(err, errGraphMutation) {
		t.Fatalf("origin-only candidate encoded a durable decision: %v", err)
	}
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeGraphMutationWAL(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Clone(raw)
	clear(raw)
	reencoded, err := encodeGraphMutationWAL(decoded)
	if err != nil || !bytes.Equal(want, reencoded) {
		t.Fatalf("full WAL decode changed serialized projection bits: %v", err)
	}
}

func TestGraphMutationWireRechecksOriginalsAndOrderOnReplay(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func([]*pb.ReplicatedGraphMutationItem)
	}{
		{"changed original", func(items []*pb.ReplicatedGraphMutationItem) {
			items[0].Original.GetPutVertex().Value = &pb.Vertex_String_{String_: "changed"}
		}},
		{"Vertex follows Edge", func(items []*pb.ReplicatedGraphMutationItem) {
			items[1], items[2] = items[2], items[1]
			items[1].Receipt.ItemIndex, items[2].Receipt.ItemIndex = 1, 2
		}},
		{"duplicate Vertex key", func(items []*pb.ReplicatedGraphMutationItem) {
			items[1].Original = items[0].Original
			items[1].Receipt.IntentSha256 = items[0].Receipt.IntentSha256
		}},
		{"duplicate contribution ID", func(items []*pb.ReplicatedGraphMutationItem) {
			items[1].Original = items[2].Original
			items[1].Receipt.IntentSha256 = items[2].Receipt.IntentSha256
			items[1].Receipt.OriginalResult = items[2].Receipt.OriginalResult
			items[1].EdgeAccepted = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := graphMutationEnvelopeFixture(t).GraphMutation()
			call := m.GetOp().GetGraphMutation()
			call.Projection = nil
			if _, err := decodeGraphMutation(m); err != nil {
				t.Fatal(err)
			}
			tc.edit(call.Items)
			if _, err := decodeGraphMutation(m); !errors.Is(err, errGraphMutation) {
				t.Fatalf("wire decode = %v", err)
			}
			raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeGraphMutationWAL(raw); !errors.Is(err, errGraphMutation) {
				t.Fatalf("WAL decode = %v", err)
			}
		})
	}
}

func BenchmarkDecodeGraphMutationLargeVertex(b *testing.B) {
	m := graphMutationEnvelopeFixture(b).GraphMutation()
	call := m.GetOp().GetGraphMutation()
	item := call.Items[0]
	const payloadSize = 256 << 10
	item.Original.GetPutVertex().Value = &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0xa5}, payloadSize)}
	call.Projection[0].GetPutVertex().GetLive().Value = item.Original.GetPutVertex().Value
	digest, _, err := graphMutationDigest(item.Original, m.GetNamespaceFormat())
	if err != nil {
		b.Fatal(err)
	}
	item.Receipt.IntentSha256 = digest[:]
	b.SetBytes(payloadSize)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeGraphMutation(m); err != nil {
			b.Fatal(err)
		}
	}
}
