package dataruntime

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type searchEngine = query.Engine[*pb.SearchHit]

func newSearchEngine(limits query.Limits) *searchEngine {
	return query.New(limits, query.HitOwnership[*pb.SearchHit]{
		Bytes: searchHitBytes,
		Clone: proto.CloneOf[*pb.SearchHit],
	})
}

func searchHitBytes(hit *pb.SearchHit) int64 {
	return int64(proto.Size(hit)) + 24
}

func searchRequestFromProto(in *pb.SearchVerticesRequest) query.Request {
	request := query.Request{
		Query: in.GetQuery(), Prefix: in.GetPrefix(), Limit: in.GetLimit(),
		Projection: query.Projection(in.GetProjection()), Cursor: in.GetCursor(),
	}
	if options := in.GetOptions(); options != nil {
		request.Options = &query.Options{
			MatchMode: query.MatchMode(options.GetMatchMode()), MinShouldMatch: options.GetMinShouldMatch(),
			Fuzziness: options.GetFuzziness(), Phrase: options.GetPhrase(), PrefixTerms: options.GetPrefixTerms(),
		}
	}
	request.CursorHash = func(limit uint32, projection query.Projection) ([sha256.Size]byte, error) {
		return searchCursorRequestHash(in, limit, pb.SearchProjection(projection))
	}
	return request
}

// The original message binds optional field presence and unknown fields as
// well as known options. Logical execution never has to reconstruct it.
func searchCursorRequestHash(in *pb.SearchVerticesRequest, limit uint32, projection pb.SearchProjection) ([sha256.Size]byte, error) {
	canonical := proto.CloneOf(in)
	canonical.Cursor = nil
	canonical.Limit = limit
	canonical.Projection = projection
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(canonical)
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("marshal search cursor request: %w", err)
	}
	return sha256.Sum256(raw), nil
}

func searchOutputRefusal(err error) error {
	if _, classified := err.(*query.OutputRefusal); classified {
		return err
	}
	var status *connect.Error
	if !errors.As(err, &status) {
		return err
	}
	var outcome query.OutputOutcome
	switch status.Code() {
	case connect.CodeResourceExhausted:
		outcome = query.OutputExhausted
	case connect.CodeUnavailable:
		outcome = query.OutputUnavailable
	case connect.CodeCanceled, connect.CodeDeadlineExceeded:
		outcome = query.OutputInterrupted
	default:
		return err
	}
	return &query.OutputRefusal{Outcome: outcome, Cause: err, Status: status}
}

func searchRPCError(err error) error {
	failure, ok := err.(*query.Failure)
	if !ok {
		return err
	}
	switch failure.Kind {
	case query.InvalidRequest:
		return connect.NewError(connect.CodeInvalidArgument, failure.Cause)
	case query.Disabled:
		return searchStatusError(connect.CodeFailedPrecondition, pb.SearchErrorReason_SEARCH_DISABLED, "", failure.Cause)
	case query.PositionsDisabled:
		return searchStatusError(connect.CodeFailedPrecondition, pb.SearchErrorReason_SEARCH_POSITIONS_DISABLED, "", failure.Cause)
	case query.IndexIncomplete:
		return searchStatusError(connect.CodeFailedPrecondition, pb.SearchErrorReason_SEARCH_INDEX_INCOMPLETE, "", failure.Cause)
	case query.WorkBudgetExhausted:
		return searchStatusError(connect.CodeResourceExhausted, pb.SearchErrorReason_SEARCH_WORK_BUDGET_EXHAUSTED, failure.WorkKind, failure.Cause)
	case query.AdmissionSaturated:
		return searchStatusError(connect.CodeResourceExhausted, pb.SearchErrorReason_SEARCH_ADMISSION_SATURATED, "", failure.Cause)
	case query.InvalidCursor:
		return searchStatusError(connect.CodeInvalidArgument, pb.SearchErrorReason_SEARCH_CURSOR_INVALID, "", failure.Cause)
	case query.StaleCursor:
		return searchStatusError(connect.CodeAborted, pb.SearchErrorReason_SEARCH_CURSOR_STALE, "", failure.Cause)
	case query.ContextFailure:
		return rpcwire.ContextError(failure.Cause)
	default:
		return connect.NewError(connect.CodeInternal, failure.Cause)
	}
}

func searchStatusError(code connect.Code, reason pb.SearchErrorReason, workKind string, cause error) error {
	err := connect.NewError(code, cause)
	detail, detailErr := rpcwire.BoundedErrorDetail(&pb.SearchErrorDetail{Reason: reason, WorkKind: workKind})
	if detailErr != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("marshal SearchErrorDetail: %w", detailErr))
	}
	err.AddDetail(detail)
	return err
}

// searchCapabilities projects the search configuration and one committed index sample.
func searchCapabilities(l query.Limits, indexStats search.IndexMemoryStats) *pb.SearchCapabilities {
	limits := l.AnalysisLimits
	health := pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_UNSPECIFIED
	if !l.Enabled {
		health = pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_DISABLED
	} else if indexStats.Health == search.IndexHealthy {
		health = pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_HEALTHY
	} else if indexStats.Health == search.IndexIncomplete {
		health = pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_INCOMPLETE
	}
	capabilities := &pb.SearchCapabilities{
		Enabled:               l.Enabled,
		PositionsEnabled:      l.Enabled && l.PositionsEnabled,
		DefaultLimit:          l.DefaultLimit,
		MaxLimit:              l.MaxLimit,
		DefaultMatchMode:      pb.MatchMode(query.ConfiguredMatchMode(l.DefaultMode)),
		DefaultMinShouldMatch: l.DefaultMinShould,
		MaxFuzziness:          query.MaxFuzziness,
		AnalyzerVersion:       query.AnalyzerVersion,
		ProjectionVersion:     query.ProjectionVersion,
		TimeoutMs:             uint32(l.Timeout.Milliseconds()),
		MaxQueryBytes:         uint32(l.MaxQueryBytes),
		MaxQueryTerms:         uint32(l.WorkBudget.MaxQueryTerms),
		MaxDictionaryVisits:   uint64(l.WorkBudget.MaxDictionaryVisits),
		MaxPostingVisits:      uint64(l.WorkBudget.MaxPostingVisits),
		MaxPositionVisits:     uint64(l.WorkBudget.MaxPositionVisits),
		MaxExpirationVisits:   uint64(l.WorkBudget.MaxExpirationVisits),
		MaxInFlight:           uint32(l.MaxInFlight),
		CursorTtlSeconds:      uint32(l.CursorTTL / time.Second),
		MaxSessions:           uint32(l.MaxSessions),
		MaxSessionHits:        uint32(l.MaxSessionHits),
		MaxSessionBytes:       uint64(l.MaxSessionBytes),
		MaxDocumentBytes:      uint32(limits.MaxDocumentBytes),
		MaxDocumentTokens:     uint32(limits.MaxDocumentTokens),
		MaxDocumentTerms:      uint32(limits.MaxDocumentTerms),
		MaxLiveTerms:          uint64(limits.MaxLiveTerms),
		MaxLivePostings:       uint64(limits.MaxLivePostings),
		MaxPositionEntries:    uint64(limits.MaxPositionEntries),
		CompactionRatio:       limits.CompactionRatio,
		CompactionMinRetired:  uint64(limits.CompactionMinRetired),
		IndexStats: &pb.SearchIndexStats{
			Health:                 health,
			Documents:              uint64(indexStats.Documents),
			PhysicalDocuments:      uint64(indexStats.PhysicalDocuments),
			ExpiredDocuments:       uint64(indexStats.ExpiredDocuments),
			ExpirationQueueEntries: uint64(indexStats.ExpirationQueueEntries),
			ExpirationPurged:       indexStats.ExpirationPurged,
			LiveTerms:              uint64(indexStats.LiveTerms),
			RetainedTermSlots:      uint64(indexStats.RetainedTermSlots),
			RetainedOrdinals:       uint64(indexStats.RetainedOrdinals),
			Postings:               uint64(indexStats.Postings),
			PositionEntries:        uint64(indexStats.PositionEntries),
			EstimatedLiveBytes:     uint64(indexStats.EstimatedLiveBytes),
			EstimatedRetainedBytes: uint64(indexStats.EstimatedRetainedBytes),
			RebuildCount:           indexStats.RebuildCount,
			Generation:             indexStats.Generation,
		},
		ConfigFingerprint: query.ConfigFingerprint(l),
	}
	if indexStats.RebuildCount > 0 {
		capabilities.IndexStats.LastRebuildDuration = durationpb.New(indexStats.LastRebuildDuration)
	}
	if indexStats.ExpirationPurged > 0 {
		capabilities.IndexStats.LastExpirationPurgeDuration = durationpb.New(indexStats.LastExpirationPurge)
	}
	return capabilities
}
