package historycoverage

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

func TestLiveSnapshotSigningRequiresQualifiedCapture(t *testing.T) {
	fixture := makeCoverageFixture(t)
	coverage, err := Verify(fixture.sign(t, fixture.certificate), fixture.trust, fixture.now, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	author := fixture.certificate.Authors[0]
	cut := LiveSnapshotCut{Generation: 1, Revision: 2, Digest: [32]byte{3}, Tail: [32]byte{4},
		Clock: hlc.Timestamp{WallNs: fixture.now.UnixNano(), NodeID: author.Binding.Origin}, SampledAt: fixture.now}
	sign := func(cut LiveSnapshotCut, high time.Time) error {
		_, err := coverage.SignLiveSnapshot(fixture.keys[author.Binding.Member], cut, coverage.ActiveCohort(), fixture.now, high)
		return err
	}
	if err := sign(cut, fixture.now); err != nil {
		t.Fatal(err)
	}
	future := cut
	future.SampledAt = fixture.now.Add(time.Nanosecond)
	if err := sign(future, future.SampledAt); !errors.Is(err, ErrInvalid) {
		t.Fatalf("signing accepted normalization after the certified lower bound: %v", err)
	}
	if err := sign(cut, coverage.Deadline()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("signing accepted an interval outside the selected epoch: %v", err)
	}
}

func TestLiveSnapshotAccumulatorBoundsFrameWithoutChangingDigest(t *testing.T) {
	accumulator := NewLiveSnapshotAccumulator(32)
	frame := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{VertexCount: 1}}}
	if err := accumulator.Add(frame); err != nil {
		t.Fatal(err)
	}
	before := accumulator.Digest()
	oversized := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
		CutoffSeqPerOrigin: map[string]uint64{"01000000000000000000000000000000": 7},
	}}}
	if err := accumulator.Add(oversized); !errors.Is(err, ErrInvalid) || accumulator.Digest() != before {
		t.Fatalf("oversized frame changed the partial digest: %v", err)
	}
	frame.GetFooter().VertexCount++
	if err := accumulator.Add(frame); err != nil || accumulator.Digest() == before {
		t.Fatalf("the next accepted frame did not change the digest: %v", err)
	}
}
