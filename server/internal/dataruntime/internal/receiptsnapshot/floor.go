package receiptsnapshot

import (
	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type receiptContributionTombstones struct {
	ordered   receiptOrderedSnapshotFloor
	unordered map[graphcache.EdgeContributionKey[string]]struct{}
}

func (c *receiptContributionTombstones) overlaps(key graphcache.EdgeContributionKey[string]) bool {
	if c == nil {
		return false
	}
	if c.unordered != nil {
		_, found := c.unordered[key]
		return found
	}
	// Both the validated tombstones and canonical Edge Adds advance by the
	// same (tail, head, raw ID) tuple.
	return c.ordered.find(receiptGraphFrameIdentity{
		rank: receiptContributionTombstoneRank, first: key.Tail, second: key.Head, contribution: key.ContribID,
	}) != nil
}

// A sealed floor range has its own verifier. Keep one lookahead frame and
// drain the range before admission, even when no body identity matched it.
type receiptOrderedSnapshotFloor struct {
	frames  []*pb.SnapshotResponse
	next    func() (*pb.SnapshotResponse, error, bool)
	current *pb.SnapshotResponse
	err     error
}

func (f *receiptOrderedSnapshotFloor) advance() {
	frame, err, ok := f.next()
	f.current, f.err = frame, err
	if !ok || err != nil {
		f.next = nil
	}
}

func (f *receiptOrderedSnapshotFloor) find(id receiptGraphFrameIdentity) *pb.SnapshotResponse {
	if f.next == nil {
		return advanceReceiptSnapshotFloor(&f.frames, id)
	}
	for f.next != nil {
		if f.current != nil {
			cmp := graphFrameIdentity(f.current).compare(id)
			if cmp == 0 {
				return f.current
			}
			if cmp > 0 {
				break
			}
		}
		f.advance()
	}
	return nil
}

func (f *receiptOrderedSnapshotFloor) finish() error {
	for f.next != nil {
		f.advance()
	}
	return f.err
}

// Each cursor borrows one already validated family. Dependent native
// families visit the same key order, so the total scan is linear.
func advanceReceiptSnapshotFloor(frames *[]*pb.SnapshotResponse, id receiptGraphFrameIdentity) *pb.SnapshotResponse {
	for len(*frames) > 0 {
		frame := (*frames)[0]
		cmp := graphFrameIdentity(frame).compare(id)
		if cmp >= 0 {
			if cmp == 0 {
				return frame
			}
			return nil
		}
		*frames = (*frames)[1:]
	}
	return nil
}
