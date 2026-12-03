package dataruntime

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// TopVerticesByDegree ranks the most-connected live vertices whose key starts
// with the request prefix by their degree, returning the top k in descending
// order of the ranking metric with ascending key bytes on ties (#900).
// A non-empty prefix is REQUIRED — there is
// no whole-graph ranking, so an empty prefix is rejected with InvalidArgument.
//
// k is clamped with the shared scan knobs: zero falls back to ScanDefaultLimit
// and any value is capped at ScanMaxLimit. Direction selects out / in / both
// degree (DIRECTION_UNSPECIFIED defaults to out-degree); Weighted ranks by the
// summed live edge weight instead of the raw live edge count. Both the count
// and the weighted sum are always returned per entry regardless of which one
// ranked the result.
//
// The aggregate uses one graph cut and TTL instant for live endpoints and
// contributions in all three directions.
//
// Stored graphs stream each candidate's selected adjacency from one pinned
// cut. IN and BOTH use a certified incoming projection.
func (s *Executor) TopVerticesByDegree(ctx context.Context, in *pb.TopVerticesByDegreeRequest) (*pb.TopVerticesByDegreeResponse, error) {
	ctx = s.captureRequestPolicy(ctx)
	policy := s.requestPolicy(ctx)
	scan := policy.Scan
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if in.GetPrefix() == "" {
		if s.onValidationReject != nil {
			s.onValidationReject("empty_prefix")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("prefix is required"))
	}
	start := time.Now()
	k := clampLimit(in.GetK(), scan.ScanDefaultLimit, scan.ScanMaxLimit)

	dir := degreeDirection(in.GetDirection())
	var ranked []graphcache.DegreeEntry[string]
	if err := s.withGraphRows(ctx, func(read graphRead) error {
		if read.cut != nil {
			var err error
			ranked, err = read.traversal(policy.Traversal.WorkBudget).Degree(ctx, in.GetPrefix(), int(k), dir, in.GetWeighted())
			return s.storedTraversalError(err)
		}
		ranked = s.cache.TopVerticesByDegreeContext(ctx, in.GetPrefix(), int(k), dir, in.GetWeighted())
		return rpcwire.ContextError(ctx.Err())
	}); err != nil {
		return nil, err
	}

	entries := make([]*pb.TopVerticesByDegreeResponse_Entry, len(ranked))
	for i, e := range ranked {
		entries[i] = &pb.TopVerticesByDegreeResponse_Entry{
			Key:            e.Key,
			Degree:         e.Degree,
			WeightedDegree: e.WeightedDegree,
		}
	}
	s.metrics.OnScan("TopVerticesByDegree", len(entries), time.Since(start))
	return &pb.TopVerticesByDegreeResponse{Entries: entries}, nil
}

// degreeDirection maps the request Direction enum to the core degree axis,
// treating DIRECTION_UNSPECIFIED as out-degree — the cheapest well-defined
// default and the one the store's DocLen counter is framed around.
func degreeDirection(d pb.TopVerticesByDegreeRequest_Direction) graphcache.DegreeDirection {
	switch d {
	case pb.TopVerticesByDegreeRequest_DIRECTION_IN:
		return graphcache.DegreeIn
	case pb.TopVerticesByDegreeRequest_DIRECTION_BOTH:
		return graphcache.DegreeBoth
	default:
		return graphcache.DegreeOut
	}
}
