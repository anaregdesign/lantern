package dataruntime

import (
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
)

// searchProjectionCapture keeps the public first page intact. Additional
// projections are useful only while the entire retained window can fit in
// a session. The last ranked candidate is only a truncation witness.
type searchProjectionCapture struct {
	result         *query.CaptureResult
	limit          int
	firstPage      int
	remainingBytes int64
}

func newSearchProjectionCapture(spec query.Spec, ranked int, result *query.CaptureResult) searchProjectionCapture {
	limit := ranked
	if spec.FirstPageLimit > 0 && ranked >= spec.Limit && spec.Limit > spec.FirstPageLimit {
		limit = spec.Limit - 1
		result.More = true
	}
	result.Hits = make([]*pb.SearchHit, 0, limit)
	return searchProjectionCapture{result: result, limit: limit, firstPage: spec.FirstPageLimit, remainingBytes: spec.ContinuationByteLimit}
}

// add accounts for bytes before the caller detaches a borrowed payload. If
// the retained window is too large, keep only the already complete first
// page and release the unused projections. The caller then stops projecting.
func (p *searchProjectionCapture) add(hit *pb.SearchHit) bool {
	if p.firstPage > 0 {
		cost := query.SearchSessionHitBytes(hit)
		if cost > p.remainingBytes && len(p.result.Hits) >= p.firstPage {
			clear(p.result.Hits[p.firstPage:])
			p.result.Hits = p.result.Hits[:p.firstPage]
			p.result.More = true
			return false
		}
		p.remainingBytes = max(0, p.remainingBytes-cost)
	}
	p.result.Hits = append(p.result.Hits, hit)
	return true
}
