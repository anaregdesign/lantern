package snapshotedge

import (
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

func TestSequence(t *testing.T) {
	part := func(number uint32, end bool) *pb.SnapshotEdge {
		return &pb.SnapshotEdge{
			Tail: "tail", Head: "head", Hlc: &pb.HLCTimestamp{WallNs: 7}, NoEndpointCreation: true,
			SourcePart: number, LastSourcePart: end,
			Contributions: []*pb.SnapshotEdgeContribution{{ContribId: []byte{1}}},
		}
	}
	var sequence Sequence
	for _, step := range []struct {
		frame           *pb.SnapshotEdge
		first, complete bool
	}{
		{part(0, false), true, true},
		{part(1, false), true, false},
		{part(2, false), false, false},
		{part(3, true), false, true},
		{part(0, false), true, true},
	} {
		first, err := sequence.Accept(step.frame)
		if err != nil || first != step.first || (sequence.Finish() == nil) != step.complete {
			t.Fatalf("part %d: first=%t finish=%v err=%v", step.frame.GetSourcePart(), first, sequence.Finish(), err)
		}
	}
	changed := func(edit func(*pb.SnapshotEdge)) *pb.SnapshotEdge {
		frame := proto.CloneOf(part(2, true))
		edit(frame)
		return frame
	}
	for _, test := range []struct {
		name  string
		begin bool
		bad   *pb.SnapshotEdge
	}{
		{"missing first part", false, part(2, true)},
		{"single frame claims split end", false, part(0, true)},
		{"initial part claims end", false, part(1, true)},
		{"missing middle part", true, part(3, true)},
		{"repeated first part", true, part(1, false)},
		{"interleaved whole Edge", true, part(0, false)},
		{"changed endpoint", true, changed(func(edge *pb.SnapshotEdge) { edge.Head = "other" })},
		{"changed causal floor", true, changed(func(edge *pb.SnapshotEdge) { edge.Hlc.WallNs++ })},
		{"changed endpoint policy", true, changed(func(edge *pb.SnapshotEdge) { edge.NoEndpointCreation = false })},
		{"reset outside first part", true, changed(func(edge *pb.SnapshotEdge) { edge.Contributions[0].ContribId = nil })},
		{"aggregate outside first part", true, changed(func(edge *pb.SnapshotEdge) { edge.DerivedAggregate = &pb.SnapshotEdgeDerivedAggregate{} })},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sequence Sequence
			if test.begin {
				if _, err := sequence.Accept(part(1, false)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := sequence.Accept(test.bad); err == nil {
				t.Fatal("accepted malformed Source sequence")
			}
		})
	}
}
