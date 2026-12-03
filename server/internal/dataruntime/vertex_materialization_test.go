package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestVertexMaterializationRetryRetainsOnlyWinningCopySizes(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	const key, missing = "data:vertex", "data:missing"
	expiry := time.Now().Add(time.Hour).UTC()
	install := func(size int, fill byte) (*graphstore.ReadView, uint64) {
		t.Helper()
		vertex := &pb.Vertex{Key: key, Expiration: timestamppb.New(expiry), Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{fill}, size)}}
		vertex.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 1})
		vertex.Expiration.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 2})
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, key, graphstore.Vertex[*pb.Vertex]{Value: vertex, Expiration: expiry})
		}); err != nil {
			t.Fatal(err)
		}
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		header, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
		if err != nil || !found {
			t.Fatalf("Vertex header = %+v/%t/%v", header, found, err)
		}
		return view, header.PayloadBytes
	}
	old, oldSize := install(4<<10, 1)
	winning, winningSize := install(8<<10, 2)
	input := []string{key, missing, key}
	base := uint64(len(input) * vertexPositionBytes)
	limit := base + vertexRetainedFactor*winningSize + vertexFetchFactor*(winningSize+uint64(len(key)))
	refused := errors.New("allowance exhausted")
	var reservations []uint64
	budget := vertexMaterialization{base: base, reserve: func(bytes uint64) error {
		reservations = append(reservations, bytes)
		if bytes > limit {
			return refused
		}
		return nil
	}}
	borrow := budget.borrow(func(_ context.Context, visit func(graphRead) error) error {
		for _, cut := range []*graphstore.ReadView{old, winning} {
			if err := visit(graphRead{cut: cut, rows: rows, now: time.Now()}); err != nil {
				return err
			}
		}
		return nil
	})
	found, misses, err := graphread.GetVertices(ctx, borrow, input, vertexReadResult, budget.copyValue)
	if err != nil || !slices.Equal(misses, []string{missing}) || len(found) != 2 ||
		!bytes.Equal(found[0].GetBytes(), bytes.Repeat([]byte{2}, 8<<10)) ||
		!proto.Equal(found[0], found[1]) {
		t.Fatalf("replayed batch = %d values, %v missing, err %v", len(found), misses, err)
	}
	// Each attempt checks two distinct keys and fetches exactly one
	// attachment. The duplicate's mutable bytes are copied only once.
	wantRetained := base + vertexRetainedFactor*winningSize + vertexRetainedFactor*((8<<10)+6)
	want := []uint64{
		base + vertexFetchFactor*uint64(len(key)),
		base + vertexRetainedFactor*oldSize + vertexFetchFactor*(oldSize+uint64(len(key))),
		base + vertexRetainedFactor*oldSize + vertexFetchFactor*uint64(len(missing)),
		base + vertexFetchFactor*uint64(len(key)),
		limit,
		base + vertexRetainedFactor*winningSize + vertexFetchFactor*uint64(len(missing)),
		wantRetained,
	}
	if !slices.Equal(reservations, want) {
		t.Fatalf("one physical fetch per attempt and one duplicate copy = %v, want %v", reservations, want)
	}
	found[0].GetBytes()[0] ^= 1
	found[0].ProtoReflect().GetUnknown()[2] ^= 1
	found[0].GetExpiration().ProtoReflect().GetUnknown()[2] ^= 1
	if found[1].GetBytes()[0] != 2 || found[1].ProtoReflect().GetUnknown()[2] != 1 ||
		found[1].GetExpiration().ProtoReflect().GetUnknown()[2] != 2 {
		t.Fatal("admitted duplicate shared mutable payload bytes")
	}
}

func TestVertexMaterializationReservesBeforeAttachmentAndKeepsReadFailure(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	const key = "data:vertex"
	value := &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{7}, 8192)}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, key, graphstore.Vertex[*pb.Vertex]{Value: value})
	}); err != nil {
		t.Fatal(err)
	}
	refused := connect.NewError(connect.CodeResourceExhausted, errors.New("no Vertex working bytes"))
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		read := graphRead{cut: view, rows: rows, now: time.Now()}
		calls := 0
		budget := vertexMaterialization{reserve: func(uint64) error {
			calls++
			if calls == 2 {
				return refused
			}
			return nil
		}}
		if result, found, err := budget.fetch(ctx, read, key); result != nil || found || err != refused {
			t.Fatalf("refused attachment became a partial value or different status: %t/%v", found, err)
		}
		calls = 0
		budget.reserve = func(uint64) error {
			calls++
			if calls == 2 {
				// Header evidence is already in hand. The application
				// still must read the attachment from this exact pin.
				return view.Close()
			}
			return nil
		}
		if result, found, err := budget.fetch(ctx, read, key); result != nil || found || connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("admitted attachment bypassed its original pin: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexMaterializationRejectsCorruptElapsedAttachment(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	const key = "data:elapsed"
	now := time.Now()
	expiry := now.Add(-time.Second).UTC()
	payload := bytes.Repeat([]byte{7}, 8192)
	value := &pb.Vertex{Key: key, Expiration: timestamppb.New(expiry), Value: &pb.Vertex_Bytes{Bytes: payload}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		writer := &corruptVertexAttachmentWriter{Writer: w, payload: payload}
		if err := rows.PutVertex(writer, gen, key, graphstore.Vertex[*pb.Vertex]{Value: value, Expiration: expiry}); err != nil {
			return err
		}
		if !writer.corrupted {
			t.Fatal("the fixture never wrote a corrupt Vertex attachment")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		budget := vertexMaterialization{reserve: func(uint64) error { return nil }}
		read := graphRead{cut: view, rows: rows, now: now}
		if result, found, err := budget.fetch(ctx, read, key); result != nil || found || connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("admitted expired Vertex bypassed attachment validation: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type corruptVertexAttachmentWriter struct {
	graphstore.Writer
	payload   []byte
	corrupted bool
}

func (w *corruptVertexAttachmentWriter) Put(key, value []byte) {
	if i := bytes.Index(value, w.payload); i >= 0 {
		// Keep the exact key and byte length without updating its header.
		value = bytes.Clone(value)
		value[i] ^= 1
		w.corrupted = true
	}
	w.Writer.Put(key, value)
}
