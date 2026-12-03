package dataruntime

import (
	"strings"
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
)

func TestSearchProjectionCaptureOmitsOversizeContinuation(t *testing.T) {
	first := &pb.SearchHit{Key: "first"}
	over := &pb.SearchHit{Key: "over", Vertex: &pb.Vertex{Value: &pb.Vertex_String_{String_: strings.Repeat("data", 32)}}}
	charge := query.SearchSessionHitBytes(first)
	for _, tc := range []struct {
		name   string
		budget int64
	}{
		{name: "first page exceeds session budget", budget: 1},
		{name: "earlier continuation fits", budget: charge * 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured query.CaptureResult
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
	var captured query.CaptureResult
	p := newSearchProjectionCapture(query.Spec{Limit: 5, FirstPageLimit: 2}, 5, &captured)
	if p.limit != 4 || !captured.More {
		t.Fatalf("projection limit=%d, more=%t", p.limit, captured.More)
	}
}
