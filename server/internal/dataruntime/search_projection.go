package dataruntime

import (
	"context"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
)

// searchProjectionCapture keeps the public first page intact. Additional
// projections are useful only while the entire retained window can fit in
// a session. The last ranked candidate is only a truncation witness.
type searchProjectionCapture struct {
	result         *query.CaptureResult[*pb.SearchHit]
	limit          int
	firstPage      int
	remainingBytes int64
}

func newSearchProjectionCapture(spec query.Spec, ranked int, result *query.CaptureResult[*pb.SearchHit]) searchProjectionCapture {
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
		cost := searchHitBytes(hit)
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

// projectRanks hydrates the ranked window on the already admitted Graph cut.
// The exact soft session byte check still follows the authoritative read, so
// a discarded candidate cannot conceal a read or attachment validation error.
func (p *pinnedTarpDiskSearch) projectRanks(ctx context.Context, spec query.Spec, ranked []search.Result[string], reserveWorkspace func(uint64) error, result *query.CaptureResult[*pb.SearchHit]) (uint64, error) {
	reserve := spec.ReserveOutput
	var rankBytes, pageBytes uint64
	if reserveWorkspace != nil {
		reserve = reserveWorkspace
		// Every rank key is live until projection ends; Hits borrow those
		// strings. A hydrated Vertex has its separate attachment budget.
		rankBytes = 24 * uint64(cap(ranked))
		for _, rank := range ranked {
			rankBytes += uint64(len(rank.ID))
		}
		pageBytes = vertexPositionBytes
	}
	var budget *vertexMaterialization
	if reserve != nil {
		// Budget for the capture, first-page transfer and retained-session
		// pointer slices. Per-hit shells and attachment bytes follow below.
		base := vertexPositionBytes + 3*8*uint64(len(ranked)) + rankBytes
		if err := reserve(base); err != nil {
			return 0, err
		}
		budget = &vertexMaterialization{reserve: reserve, retained: base}
	}
	projection := newSearchProjectionCapture(spec, len(ranked), result)
	pageLimit := spec.FirstPageLimit
	if pageLimit <= 0 {
		pageLimit = projection.limit
	}
	for _, rank := range ranked[:projection.limit] {
		var candidate vertexMaterialization
		if budget != nil {
			candidate = *budget
			if err := p.reserveRankedHit(ctx, &candidate, rank.ID, spec.FullVertex, reserveWorkspace != nil); err != nil {
				return 0, err
			}
		}
		hit := &pb.SearchHit{Key: rank.ID, Score: rank.Score, ProjectionStatus: pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_KEY_SCORE}
		if spec.FullVertex {
			vertex, found, err := p.input.rows.VertexAt(p.view.Rows(), rank.ID, p.input.source.Watermark)
			if err != nil {
				return 0, err
			}
			if found && vertex != nil {
				hit.Vertex = vertex // VertexAt decoded an owned value from the pinned row.
				hit.ProjectionStatus = pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_SNAPSHOT
			} else {
				hit.ProjectionStatus = pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_MISSING
			}
		}
		if !projection.add(hit) {
			break
		}
		if budget != nil {
			if reserveWorkspace != nil && len(result.Hits) <= pageLimit {
				pageBytes += candidate.retained - budget.retained + uint64(len(rank.ID)) + 8
			}
			budget.retained = candidate.retained
		}
	}
	return pageBytes, nil
}

func (p *pinnedTarpDiskSearch) reserveRankedHit(ctx context.Context, budget *vertexMaterialization, key string, fullVertex, keyAdmitted bool) error {
	retained := budget.retained + vertexPositionBytes
	if !keyAdmitted {
		retained += uint64(len(key))
	}
	work := retained
	if fullVertex {
		work += vertexFetchFactor * uint64(len(key))
	}
	if err := budget.reserve(work); err != nil {
		return err
	}
	budget.retained = retained
	if !fullVertex {
		return nil
	}
	header, found, err := p.input.rows.GetVertexHeader(ctx, p.view.Snapshot, p.view.Generation, key)
	if err != nil || !found {
		return err
	}
	if header.PayloadBytes > tarpstorage.GraphMaxRecordBytes {
		return graphstore.ErrInvalidRow
	}
	return budget.reserveAttachment(key, header, cache.IsLiveAt(header.Metadata.Expiration, p.input.source.Watermark), 0, 0)
}
