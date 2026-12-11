package graphstorage

import (
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

func TestVertexCodec(t *testing.T) {
	codec := vertexCodec{}
	for _, vertex := range []*pb.Vertex{nil, {}, {Key: "data:a\x00b"}} {
		raw, err := codec.Encode(vertex)
		if err != nil {
			t.Fatal(err)
		}
		if size := codec.EncodedSize(vertex); size != len(raw) {
			t.Fatalf("encoded size of %v = %d, want %d", vertex, size, len(raw))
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

func TestEqualVertexBytes(t *testing.T) {
	vertex := func(bits uint64) *pb.Vertex {
		return &pb.Vertex{Key: "k", Value: &pb.Vertex_Float64{Float64: math.Float64frombits(bits)}}
	}
	for _, bits := range [][2]uint64{{0, 1 << 63}, {0x7ff8000000000001, 0x7ff8000000000002}} {
		left, right := vertex(bits[0]), vertex(bits[1])
		if !EqualVertexBytes(left, vertex(bits[0])) || EqualVertexBytes(left, right) {
			t.Fatalf("encoded comparison did not preserve %x and %x", bits[0], bits[1])
		}
	}
}

func TestVertexRowMetadata(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := Rows()
	if err != nil {
		t.Fatal(err)
	}
	epoch := time.Unix(0, 0).UTC()
	longKey := "data:a\x00" + strings.Repeat("東", 512)
	value := &pb.Vertex{Key: longKey, Expiration: timestamppb.New(epoch), Value: &pb.Vertex_Bytes{Bytes: []byte("payload")}}
	value.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 1})
	value.Expiration.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 2})
	type row = graphstore.Vertex[*pb.Vertex]
	valid := map[string]row{
		"implicit": {Expiration: epoch},
		"":         {Value: &pb.Vertex{}},
		"unset":    {Value: &pb.Vertex{Key: "unset"}},
		"nil":      {Value: &pb.Vertex{Key: "nil", Value: &pb.Vertex_Nil{Nil: true}}},
		longKey:    {Value: value, Expiration: epoch, HLC: hlc.Timestamp{WallNs: 42, NodeID: node}},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, v := range valid {
			if err := rows.PutVertex(w, gen, key, v); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	if _, err := db.Backup(ctx, backup, nil, func(uint64, uint64, *tarp.Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	if err := graphstore.Restore(ctx, backup, dest); err != nil {
		t.Fatal(err)
	}
	restored, err := graphstore.OpenExisting(ctx, dest, node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	cut, err := restored.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	for key, want := range valid {
		got, found, err := rows.GetVertex(cut.Snapshot, cut.Generation, key)
		if err != nil || !found || !proto.Equal(got.Value, want.Value) || (got.Value == nil) != (want.Value == nil) || !got.Expiration.Equal(want.Expiration) || got.HLC != want.HLC {
			t.Fatalf("restored vertex %q = %v, found=%t, err=%v", key, got, found, err)
		}
	}
	for _, instant := range []time.Time{epoch.Add(-time.Nanosecond), epoch} {
		_, live, err := rows.VertexAt(cut.Rows(), longKey, instant)
		if err != nil || live != instant.Before(epoch) {
			t.Fatalf("at %v live=%t, err=%v", instant, live, err)
		}
	}
}

func TestVertexRowRejectsMismatchedMetadata(t *testing.T) {
	ctx := t.Context()
	rows, err := Rows()
	if err != nil {
		t.Fatal(err)
	}
	epoch := time.Unix(0, 0).UTC()
	for _, bad := range []graphstore.Vertex[*pb.Vertex]{
		{Value: &pb.Vertex{Key: "other"}},
		{Value: &pb.Vertex{Key: "key"}, Expiration: epoch},
		{Value: &pb.Vertex{Key: "key", Expiration: timestamppb.New(epoch)}},
		{Value: &pb.Vertex{Key: "key", Expiration: timestamppb.New(time.Time{})}},
	} {
		var batch tarp.WriteBatch
		if err := rows.PutVertex(&batch, 1, "key", bad); !errors.Is(err, graphstore.ErrInvalidRow) {
			t.Fatalf("accepted inconsistent vertex %v: %v", bad, err)
		}
	}

	// Keep the projection consistent with its header while planting a payload
	// that claims a different key. Both point reads and recovery must reject it.
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	raw, err := graphstore.NewRows[string, *pb.Vertex](tarp.StringCodec{}, vertexCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return raw.PutVertex(w, gen, "key", graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: "other"}})
	}); err != nil {
		t.Fatal(err)
	}
	cut, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	if _, _, err := rows.VertexAt(cut.Rows(), "key", epoch); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("read bad payload: %v", err)
	}
	checked := false
	for _, err := range rows.VerifiedVertices(ctx, cut.Snapshot, cut.Generation) {
		if !errors.Is(err, graphstore.ErrInvalidRow) {
			t.Fatalf("restored bad payload: %v", err)
		}
		checked = true
	}
	if !checked {
		t.Fatal("recovery skipped inconsistent row")
	}
}
