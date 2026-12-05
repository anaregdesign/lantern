package dataruntime

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
)

func TestSearchProjectionCaptureOmitsOversizeContinuation(t *testing.T) {
	first := &pb.SearchHit{Key: "first"}
	over := &pb.SearchHit{Key: "over", Vertex: &pb.Vertex{Value: &pb.Vertex_String_{String_: strings.Repeat("data", 32)}}}
	charge := searchHitBytes(first)
	for _, tc := range []struct {
		name   string
		budget int64
	}{
		{name: "first page exceeds session budget", budget: 1},
		{name: "earlier continuation fits", budget: charge * 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured query.CaptureResult[*pb.SearchHit]
			p := newSearchProjectionCapture(query.Spec{Limit: 5, FirstPageLimit: 1, ContinuationByteLimit: tc.budget}, 4, &captured)
			if !p.add(first) {
				t.Fatal("first page was refused")
			}
			if tc.budget >= charge*2 && !p.add(first) {
				t.Fatal("a below-budget continuation was refused")
			}
			if p.add(over) || !captured.More || len(captured.Hits) != 1 || captured.Hits[0] != first {
				t.Fatalf("capture after oversized continuation = %+v", captured)
			}
			for _, retained := range captured.Hits[:cap(captured.Hits)][1:] {
				if retained != nil {
					t.Fatal("unused continuation remains reachable from the captured page")
				}
			}
		})
	}
}

func TestSearchProjectionCaptureLeavesRankSentinelUnprojected(t *testing.T) {
	var captured query.CaptureResult[*pb.SearchHit]
	p := newSearchProjectionCapture(query.Spec{Limit: 5, FirstPageLimit: 2}, 5, &captured)
	if p.limit != 4 || !captured.More {
		t.Fatalf("projection limit=%d, more=%t", p.limit, captured.More)
	}
}

func TestStoredSearchProjectionChargesSoftLimitWitnessOnPinnedCut(t *testing.T) {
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
	old := &pb.Vertex{Key: "first", Value: &pb.Vertex_Bytes{Bytes: []byte("old")}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		if err := rows.PutVertex(writer, gen, "first", graphstore.Vertex[*pb.Vertex]{Value: old}); err != nil {
			return err
		}
		large := &pb.Vertex{Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{7}, 64<<10)}}
		return rows.PutVertex(writer, gen, "large", graphstore.Vertex[*pb.Vertex]{Value: large})
	}); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		name        string
		closeOnRead bool
	}{
		{name: "ReturnsPinnedFirstPage"},
		{name: "ValidatesDiscardedAttachment", closeOnRead: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			view, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = view.Close() })
			pinned := &pinnedTarpDiskSearch{view: view, input: tarpDiskSearchInput{rows: rows, source: search.DiskSource{Watermark: time.Now()}}}
			ranked := []search.Result[string]{{ID: "first", Score: 2}, {ID: "large", Score: 1}}
			spec := query.Spec{Limit: 4, FullVertex: true, FirstPageLimit: 1, ContinuationByteLimit: 1024}
			calls := 0
			spec.ReserveOutput = func(amount uint64) error {
				calls++
				if calls == 3 && !fixture.closeOnRead {
					// The header is selected. A concurrent newer publication
					// cannot change this pinned attachment or its logical size.
					return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
						value := &pb.Vertex{Key: "first", Value: &pb.Vertex_Bytes{Bytes: []byte("new")}}
						return rows.PutVertex(writer, gen, "first", graphstore.Vertex[*pb.Vertex]{Value: value})
					})
				}
				if calls == 5 {
					if amount <= 64<<10 {
						t.Fatal("discarded candidate did not reserve attachment bytes")
					}
					if fixture.closeOnRead {
						return view.Close()
					}
				}
				return nil
			}
			var result query.CaptureResult[*pb.SearchHit]
			_, err = pinned.projectRanks(ctx, spec, ranked, nil, &result)
			if fixture.closeOnRead {
				if !errors.Is(err, tarp.ErrClosed) {
					t.Fatalf("soft limit hid an unreadable attachment: %v", err)
				}
				return
			}
			if err != nil || calls != 5 || !result.More || len(result.Hits) != 1 || !bytes.Equal(result.Hits[0].GetVertex().GetBytes(), old.GetBytes()) {
				t.Fatalf("pinned first page/soft-bound continuation changed: %d hits, %d reservations, more=%t, err=%v", len(result.Hits), calls, result.More, err)
			}
		})
	}
}

func TestStoredSearchKeyScoreFitsWithoutVertexAttachmentReservation(t *testing.T) {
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
	vertex := &pb.Vertex{Key: "large", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{7}, 64<<10)}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutVertex(writer, gen, vertex.GetKey(), graphstore.Vertex[*pb.Vertex]{Value: vertex})
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	pinned := &pinnedTarpDiskSearch{view: view, input: tarpDiskSearchInput{rows: rows, source: search.DiskSource{Watermark: time.Now()}}}
	ranked := []search.Result[string]{{ID: vertex.GetKey(), Score: 2}}
	refusal := errors.New("no budget for the ranked Vertex attachment")
	spec := query.Spec{Limit: 1, ReserveOutput: func(bytes uint64) error {
		if bytes > 16<<10 {
			return refusal
		}
		return nil
	}}
	var result query.CaptureResult[*pb.SearchHit]
	if _, err := pinned.projectRanks(ctx, spec, ranked, nil, &result); err != nil || len(result.Hits) != 1 ||
		result.Hits[0].GetKey() != vertex.GetKey() || result.Hits[0].GetVertex() != nil {
		t.Fatalf("key-and-score projection = %v, %v", result.Hits, err)
	}
	spec.FullVertex = true
	result = query.CaptureResult[*pb.SearchHit]{}
	if _, err := pinned.projectRanks(ctx, spec, ranked, nil, &result); err != refusal || len(result.Hits) != 0 {
		t.Fatalf("full projection used unreserved attachment: %v, %v", result.Hits, err)
	}
}
