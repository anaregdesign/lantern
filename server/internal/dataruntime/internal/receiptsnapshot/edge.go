package receiptsnapshot

import (
	"bytes"
	"fmt"

	coregraph "github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// ValidateCanonicalEdge checks an ordered Edge frame emitted by the native
// Snapshot producer. The producer independently checks contribution tombstones
// while reading the stored sources.
func ValidateCanonicalEdge(edge *pb.SnapshotEdge, tombstone hlc.Timestamp, bounds CausalBounds) error {
	_, err := validateEdge(edge, tombstone, nil, bounds, true)
	return err
}

func validateEdge(
	edge *pb.SnapshotEdge,
	tombstone hlc.Timestamp,
	contributionTombstones *receiptContributionTombstones,
	bounds CausalBounds,
	requireCanonical bool,
) (hlc.Timestamp, error) {
	if edge != nil && edge.GetDerivedAggregate() != nil {
		return hlc.Timestamp{}, fmt.Errorf("receipt Snapshot cannot contain a derived edge aggregate")
	}
	if edge == nil || edge.GetTail() == "" || edge.GetHead() == "" || len(edge.GetContributions()) == 0 {
		return hlc.Timestamp{}, fmt.Errorf("invalid live edge")
	}
	var putFloor hlc.Timestamp
	if edge.GetHlc() != nil {
		var ok bool
		putFloor, ok = bounds.Parse(edge.GetHlc())
		if !ok {
			return hlc.Timestamp{}, fmt.Errorf("invalid live edge Put floor")
		}
	}
	var seenPut bool
	var seenAdds map[[24]byte]struct{}
	if !requireCanonical {
		seenAdds = make(map[[24]byte]struct{})
	}
	var previousID []byte
	for i, contribution := range edge.GetContributions() {
		if contribution == nil || !validOptionalReceiptSnapshotTimestamp(contribution.GetExpiration()) {
			return hlc.Timestamp{}, fmt.Errorf("invalid live edge contribution")
		}
		if !coregraph.IsFiniteEdgeSourceWeight(contribution.GetWeight()) {
			return hlc.Timestamp{}, fmt.Errorf("non-finite live edge contribution weight")
		}
		idBytes := contribution.GetContribId()
		if requireCanonical && i != 0 && bytes.Compare(previousID, idBytes) >= 0 {
			return hlc.Timestamp{}, fmt.Errorf("live edge contributions are not in strict canonical order")
		}
		previousID = idBytes
		switch len(idBytes) {
		case 0:
			if tombstone != (hlc.Timestamp{}) {
				return hlc.Timestamp{}, fmt.Errorf("live edge Put contribution conflicts with tombstone")
			}
			if seenPut {
				return hlc.Timestamp{}, fmt.Errorf("duplicate live edge Put contribution")
			}
			seenPut = true
			if contribution.GetHlc() == nil {
				if putFloor != (hlc.Timestamp{}) {
					return hlc.Timestamp{}, fmt.Errorf("live edge Put contribution lacks its floor HLC")
				}
			} else {
				stamp, ok := bounds.Parse(contribution.GetHlc())
				if !ok || stamp != putFloor {
					return hlc.Timestamp{}, fmt.Errorf("live edge Put contribution HLC mismatch")
				}
			}
		case 24:
			var id [24]byte
			copy(id[:], idBytes)
			if id == ([24]byte{}) {
				return hlc.Timestamp{}, fmt.Errorf("zero live edge Add ContribID")
			}
			if seenAdds != nil {
				if _, exists := seenAdds[id]; exists {
					return hlc.Timestamp{}, fmt.Errorf("duplicate live edge Add ContribID")
				}
				seenAdds[id] = struct{}{}
			}
			if contributionTombstones.overlaps(graphcache.EdgeContributionKey[string]{
				Tail: edge.GetTail(), Head: edge.GetHead(), ContribID: graphcache.ContribID(id),
			}) {
				return hlc.Timestamp{}, fmt.Errorf("live edge Add and contribution tombstone overlap")
			}
			addHLC, ok := bounds.Parse(contribution.GetHlc())
			if !ok || (putFloor != (hlc.Timestamp{}) && !putFloor.Less(addHLC)) {
				return hlc.Timestamp{}, fmt.Errorf("invalid live edge Add HLC")
			}
			if tombstone != (hlc.Timestamp{}) && !tombstone.Less(addHLC) {
				return hlc.Timestamp{}, fmt.Errorf("live edge Add does not follow tombstone")
			}
		default:
			return hlc.Timestamp{}, fmt.Errorf("invalid live edge ContribID length")
		}
	}
	return putFloor, nil
}
