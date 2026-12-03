// Package snapshotedge validates consecutive native Edge Source frames.
package snapshotedge

import (
	"errors"
	"math"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

// Sequence owns only the header of an unfinished logical Edge.
type Sequence struct {
	tail, head string
	floor      *pb.HLCTimestamp
	protected  bool
	next       uint32
}

// Accept checks one Edge frame. It reports when the frame begins a new
// logical Edge. Call Finish before handling a non-Edge frame or EOF.
func (s *Sequence) Accept(edge *pb.SnapshotEdge) (first bool, err error) {
	if edge == nil || edge.GetTail() == "" || edge.GetHead() == "" {
		return false, errors.New("invalid Snapshot Edge header")
	}
	part, final := edge.GetSourcePart(), edge.GetLastSourcePart()
	if part == 0 {
		if s.next != 0 || final {
			return false, errors.New("unfinished or invalid Snapshot Edge Source sequence")
		}
		return true, nil
	}
	if s.next == 0 {
		if part != 1 || final {
			return false, errors.New("invalid first Snapshot Edge Source part")
		}
		s.tail, s.head = edge.GetTail(), edge.GetHead()
		s.floor, s.protected = edge.GetHlc(), edge.GetNoEndpointCreation()
		s.next = 2
		return true, nil
	}
	if part != s.next || edge.GetTail() != s.tail || edge.GetHead() != s.head ||
		edge.GetNoEndpointCreation() != s.protected || !proto.Equal(edge.GetHlc(), s.floor) {
		return false, errors.New("invalid part: Snapshot Edge Source part changed its sequence or header")
	}
	if edge.GetDerivedAggregate() != nil {
		return false, errors.New("derived aggregate after the first Snapshot Edge Source part")
	}
	for _, source := range edge.GetContributions() {
		if len(source.GetContribId()) == 0 {
			return false, errors.New("reset Source after the first Snapshot Edge Source part")
		}
	}
	if final {
		*s = Sequence{}
	} else if part == math.MaxUint32 {
		return false, errors.New("too many Snapshot Edge Source parts")
	} else {
		s.next++
	}
	return false, nil
}

// Finish refuses any framing boundary while an Edge still needs another part.
func (s *Sequence) Finish() error {
	if s.next != 0 {
		return errors.New("unfinished Snapshot Edge Source sequence")
	}
	return nil
}
