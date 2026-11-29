package graphstorage

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestVertexCodec(t *testing.T) {
	codec := vertexCodec{}
	for _, vertex := range []*pb.Vertex{nil, {}, {Key: "data:a\x00b"}, {Key: "data:a\x00b", Value: &pb.Vertex_Nil{Nil: true}}} {
		raw, err := codec.Encode(vertex)
		if err != nil {
			t.Fatal(err)
		}
		got, err := codec.Decode(raw)
		if err != nil || !proto.Equal(got, vertex) || (vertex == nil) != (got == nil) {
			t.Fatalf("round trip of %v returned %v, %v", vertex, got, err)
		}
	}
	for _, invalid := range [][]byte{nil, {0, 1}, {2}, {1, 0xff}} {
		if _, err := codec.Decode(invalid); err == nil {
			t.Errorf("accepted invalid bytes %x", invalid)
		}
	}
}

func TestVertexMetadataMatchesCanonicalRow(t *testing.T) {
	ctx := t.Context()
	rows, err := Rows()
	if err != nil {
		t.Fatal(err)
	}
	dir, node := t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := "data:a\x00" + strings.Repeat("long", 128)
	deadline := time.Unix(1_800_000_000, 1).UTC()
	stamp := hlc.Timestamp{WallNs: deadline.UnixNano(), NodeID: node}
	payload := &pb.Vertex{Key: key, Expiration: timestamppb.New(deadline), Value: &pb.Vertex_Nil{Nil: true}}
	payload.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 299, protowire.VarintType), 5))
	expected := graphstore.Vertex[*pb.Vertex]{Value: payload, Expiration: deadline, HLC: stamp}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutVertex(w, gen, key, expected); err != nil {
			return err
		}
		return rows.PutVertex(w, gen, "data:implicit", graphstore.Vertex[*pb.Vertex]{Expiration: deadline})
	}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []*pb.Vertex{
		{Key: "data:other", Expiration: payload.Expiration},
		{Key: key},
		{Key: key, Expiration: timestamppb.New(deadline.Add(time.Nanosecond))},
	} {
		err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, key, graphstore.Vertex[*pb.Vertex]{Value: bad, Expiration: deadline})
		})
		if !errors.Is(err, graphstore.ErrInvalidRow) {
			t.Fatalf("mismatched envelope staged: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	row, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
	if err != nil || !found || !row.Expiration.Equal(deadline) || row.HLC != stamp || !proto.Equal(row.Value, payload) {
		t.Fatalf("reopened row = %+v, %v, %v", row, found, err)
	}
	for _, key := range []string{key, "data:implicit"} {
		if value, found, err := rows.VertexAt(view.Snapshot, view.Generation, key, deadline.Add(-time.Nanosecond)); err != nil || !found || (value == nil) != (key == "data:implicit") {
			t.Fatalf("live at previous instant: %v, %v, %v", value, found, err)
		}
		if _, found, err := rows.VertexAt(view.Snapshot, view.Generation, key, deadline); err != nil || found {
			t.Fatalf("live at deadline: %v, %v", found, err)
		}
	}
}

func TestVertexMetadataRejectsInconsistentStoredPayload(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// Write a structurally valid row with an inconsistent embedded key using
	// the same current encoding, with the metadata validator hidden from Rows.
	unchecked := struct{ tarp.Codec[*pb.Vertex] }{vertexCodec{}}
	uncheckedRows, err := graphstore.NewRows[string, *pb.Vertex](tarp.StringCodec{}, unchecked)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return uncheckedRows.PutVertex(w, gen, "data:row", graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: "data:different"}})
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	rows, err := Rows()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rows.GetVertex(view.Snapshot, view.Generation, "data:row"); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("point read accepted inconsistent row: %v", err)
	}
	for _, err := range rows.VerifiedVertices(ctx, view.Snapshot, view.Generation) {
		if !errors.Is(err, graphstore.ErrInvalidRow) {
			t.Fatalf("recovery accepted inconsistent row: %v", err)
		}
		return
	}
	t.Fatal("recovery did not observe the inconsistent row")
}
