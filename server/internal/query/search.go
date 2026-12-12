package query

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/search"
)

// errSearchDisabled is the FAILED_PRECONDITION payload returned when the
// SearchVertices RPC is invoked but the server-side index was never built
// (LANTERN_SEARCH_ENABLED=false). It is a fixed sentinel so clients and the
// admin UI can present a calm "search is turned off" state rather than
// treating it as a transient failure.
var errSearchDisabled = errors.New("vertex search is disabled on this server; set LANTERN_SEARCH_ENABLED=true to enable it")

var errSearchPositionsDisabled = errors.New("phrase search requires positional postings; set LANTERN_SEARCH_POSITIONS=true or omit phrase=true")

// Observation is the one terminal telemetry record emitted for every
// SearchVertices handler invocation. Request dimensions are bounded enums or
// booleans; query text, prefixes, matched keys, and values never cross this
// observability boundary.
type Observation struct {
	Mode          string
	Phrase        bool
	Fuzziness     uint32
	PrefixTerms   bool
	PrefixPresent bool
	Outcome       string
	Reason        string
	Results       int
	TotalDuration time.Duration
	Stats         search.Stats
}

// SearchVertices returns vertices ranked by full-text relevance over their
// field-separated key and value content in stable (score DESC, raw key ASC) order. It
// is the content counterpart to ScanVertices' lexicographic key walk: callers
// search by remembered topic words instead of an exact key prefix.
//
// Gating: when the server was started without the search index
// (LANTERN_SEARCH_ENABLED=false) the RPC returns FAILED_PRECONDITION. The
// decision lives here, not in the cache, because the core backend returns an
// empty result for a disabled index, an unanalysable query, and a genuine
// no-match alike — only the composition root knows whether
// EnableSearchIndex was called (#624).
//
// Pagination: the request limit is clamped to (0, MaxLimit]; a zero value
// falls back to DefaultLimit. The hit count is bounded exactly by the
// clamped limit because the cache applies it after its liveness and prefix
// filters. An empty or unanalysable query yields zero hits (not an error).
// Prefix, when non-empty, scopes hits to vertices whose key carries it.
func (s *Engine[Hit]) SearchVertices(ctx context.Context, in Request, reader Reader[Hit], reserveOutput func(uint64) error, observe func(Observation)) (Page[Hit], error) {
	start := time.Now()
	observation := searchObservationForRequest(in)
	defer func() {
		observation.TotalDuration = time.Since(start)
		if observe != nil {
			observe(observation)
		}
	}()
	if err := ctx.Err(); err != nil {
		observation.Outcome, observation.Reason = searchContextOutcome(err)
		return Page[Hit]{}, searchFailure(ContextFailure, err)
	}
	projection, opts, phrase, err := s.validateSearch(in, &observation)
	if err != nil {
		return Page[Hit]{}, err
	}
	limit := clampLimit(in.Limit, s.limits.DefaultLimit, s.limits.MaxLimit)
	configFingerprint := s.ConfigFingerprint()
	if len(in.Cursor) > 0 {
		requestHash, hashErr := in.cursorHash(limit, projection)
		if hashErr != nil {
			observation.Outcome, observation.Reason = "internal", "internal"
			return Page[Hit]{}, searchFailure(InternalFailure, hashErr)
		}
		var hits []Hit
		var next []byte
		var truncated, limited bool
		var pageErr error
		if viewErr := reader.ReadPage(func() error {
			hits, next, truncated, limited, pageErr = s.sessions.page(ctx, in.Cursor, requestHash, configFingerprint, int(limit), reserveOutput)
			return nil
		}); viewErr != nil {
			observation.Outcome, observation.Reason = "failed_precondition", "publication_gap"
			return Page[Hit]{}, viewErr
		}
		if pageErr != nil {
			if errors.Is(pageErr, context.Canceled) || errors.Is(pageErr, context.DeadlineExceeded) {
				observation.Outcome, observation.Reason = searchContextOutcome(pageErr)
				return Page[Hit]{}, searchFailure(ContextFailure, pageErr)
			}
			var admissionFailure *Failure
			if errors.As(pageErr, &admissionFailure) && admissionFailure.Kind == AdmissionSaturated {
				observation.Outcome, observation.Reason = "resource_exhausted", "admission"
				return Page[Hit]{}, pageErr
			}
			if failure := searchResponseAdmissionError(pageErr, &observation); failure != nil {
				return Page[Hit]{}, failure
			}
			switch {
			case errors.Is(pageErr, errSearchCursorStale):
				observation.Outcome, observation.Reason = "aborted", "cursor_stale"
				return Page[Hit]{}, searchFailure(StaleCursor, pageErr)
			default:
				observation.Outcome, observation.Reason = "invalid_argument", "cursor_invalid"
				return Page[Hit]{}, searchFailure(InvalidCursor, pageErr)
			}
		}
		observation.Results = len(hits)
		observation.Outcome, observation.Reason = "ok", "none"
		return Page[Hit]{
			Hits:                hits,
			NextCursor:          next,
			EffectiveLimit:      limit,
			Truncated:           truncated,
			ContinuationLimited: limited,
		}, nil
	}
	if s.limits.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.limits.Timeout)
		defer cancel()
	}
	if s.gate != nil && !s.claimFreshSearchWait(ctx) {
		if !s.gate.TryAcquire(1) {
			observation.Outcome, observation.Reason = "resource_exhausted", "admission"
			return Page[Hit]{}, searchAdmissionSaturated()
		}
		defer s.gate.Release(1)
	}
	retainedLimit := s.sessions.maxRetainedHits()
	if retainedLimit < int(limit) {
		retainedLimit = int(limit)
	}
	queryLimit := retainedLimit + 1
	fullVertex := projection == ProjectionFullVertex
	if !fullVertex {
		reserveOutput = nil
	}
	captured, viewErr := reader.Capture(ctx, Spec{
		Query:                 in.Query,
		Prefix:                in.Prefix,
		Limit:                 queryLimit,
		FirstPageLimit:        int(limit),
		ContinuationByteLimit: s.limits.MaxSessionBytes,
		Options:               opts,
		Phrase:                phrase,
		Budget:                s.limits.WorkBudget,
		MaxQueryBytes:         s.limits.MaxQueryBytes,
		FullVertex:            fullVertex,
		ReserveOutput:         reserveOutput,
	})
	settle := captured.Settle
	defer func() {
		if settle != nil {
			clear(captured.Hits)
			_ = settle(false)
		}
	}()
	if viewErr != nil {
		observation.Outcome, observation.Reason = "failed_precondition", "publication_gap"
		return Page[Hit]{}, viewErr
	}
	hits := captured.Hits
	observation.Stats = captured.Stats
	err = captured.BackendError
	if err != nil {
		if errors.Is(err, search.ErrIndexIncomplete) {
			observation.Outcome, observation.Reason = "failed_precondition", "index_incomplete"
			return Page[Hit]{}, searchFailure(IndexIncomplete, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			observation.Outcome, observation.Reason = searchContextOutcome(err)
			return Page[Hit]{}, searchFailure(ContextFailure, err)
		}
		var exhausted *search.BudgetExceededError
		if errors.As(err, &exhausted) {
			observation.Outcome, observation.Reason = "resource_exhausted", string(exhausted.Kind)
			return Page[Hit]{}, &Failure{Kind: WorkBudgetExhausted, WorkKind: string(exhausted.Kind), Cause: err}
		}
		if failure := searchResponseAdmissionError(err, &observation); failure != nil {
			return Page[Hit]{}, failure
		}
		observation.Outcome, observation.Reason = "internal", "internal"
		return Page[Hit]{}, searchFailure(InternalFailure, err)
	}
	limited := captured.More || len(hits) > retainedLimit
	if len(hits) > retainedLimit {
		hits = hits[:retainedLimit]
	}
	pageEnd := min(int(limit), len(hits))
	// Give the response and the session separate parts of the owned capture.
	pageHits := hits[:pageEnd]
	if pageEnd != 0 && pageEnd < cap(hits) {
		// Keep only the returned page alive through transport delivery.
		pageHits = slices.Clone(pageHits)
	}
	truncated := pageEnd < len(hits) || limited
	var next []byte
	continuationLimited := limited
	if pageEnd < len(hits) {
		requestHash, hashErr := in.cursorHash(limit, projection)
		if hashErr != nil {
			observation.Outcome, observation.Reason = "internal", "internal"
			return Page[Hit]{}, searchFailure(InternalFailure, hashErr)
		}
		var admitted bool
		next, admitted, err = s.sessions.create(requestHash, configFingerprint, hits, limited, pageEnd)
		if err != nil {
			observation.Outcome, observation.Reason = "internal", "internal"
			return Page[Hit]{}, searchFailure(InternalFailure, err)
		}
		if !admitted {
			continuationLimited = true
		}
	}
	if settle != nil {
		// The page has its own pointer slice when it shares a larger
		// capture. The session has adopted the tail or declined it.
		clear(captured.Hits[pageEnd:])
		if err := settle(true); err != nil {
			if len(next) != 0 {
				if payload, decodeErr := s.sessions.decode(next); decodeErr == nil {
					s.sessions.remove(payload.SessionID)
				}
			}
			observation.Outcome, observation.Reason = "internal", "internal"
			return Page[Hit]{}, searchFailure(InternalFailure, err)
		}
		settle = nil
	}
	observation.Results = len(pageHits)
	observation.Outcome = "ok"
	if len(pageHits) == 0 {
		observation.Reason = "no_hits"
	} else {
		observation.Reason = "none"
	}
	return Page[Hit]{
		Hits:                pageHits,
		NextCursor:          next,
		EffectiveLimit:      limit,
		Truncated:           truncated,
		ContinuationLimited: continuationLimited,
	}, nil
}

// Preserve the caller's response admission failure and its distinct telemetry.
func searchResponseAdmissionError(err error, observation *Observation) error {
	var status *OutputRefusal
	if !errors.As(err, &status) {
		return nil
	}
	switch status.Outcome {
	case OutputExhausted:
		observation.Outcome, observation.Reason = "resource_exhausted", "admission"
	case OutputUnavailable:
		observation.Outcome, observation.Reason = "unavailable", "admission"
	case OutputInterrupted:
		observation.Outcome, observation.Reason = searchContextOutcome(err)
	default:
		return nil
	}
	return status.Status
}

func normalizeSearchProjection(projection Projection) (Projection, error) {
	switch projection {
	case ProjectionDefault,
		ProjectionKeyScore:
		return ProjectionKeyScore, nil
	case ProjectionFullVertex:
		return projection, nil
	default:
		return 0, fmt.Errorf("search projection %d is not recognized", projection)
	}
}

func searchObservationForRequest(in Request) Observation {
	var o Options
	if in.Options != nil {
		o = *in.Options
	}
	return Observation{
		Mode:          searchModeLabel(o.MatchMode),
		Phrase:        o.Phrase,
		Fuzziness:     o.Fuzziness,
		PrefixTerms:   o.PrefixTerms,
		PrefixPresent: in.Prefix != "",
		Outcome:       "internal",
		Reason:        "internal",
	}
}

func searchModeLabel(mode MatchMode) string {
	switch mode {
	case MatchDefault:
		return "server"
	case MatchAny:
		return "any"
	case MatchAll:
		return "all"
	case MatchMinShould:
		return "min_should"
	default:
		return "unknown"
	}
}

// FuzzinessLabel bounds telemetry even when a request is rejected.
func (o Observation) FuzzinessLabel() string {
	if o.Fuzziness <= MaxFuzziness {
		return fmt.Sprintf("%d", o.Fuzziness)
	}
	return "other"
}

func searchContextOutcome(err error) (outcome, reason string) {
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline_exceeded", "deadline"
	}
	return "canceled", "canceled"
}

// validateSearchOptions is the authoritative request-boundary decision table
// for SearchOptions. It rejects values that the backend would otherwise ignore
// or reinterpret, so every accepted field has one observable meaning (#1055).
func validateSearchOptions(o *Options) error {
	if o == nil {
		return nil
	}
	switch o.MatchMode {
	case MatchDefault,
		MatchAny,
		MatchAll,
		MatchMinShould:
	default:
		return fmt.Errorf("search match_mode %d is not recognized", o.MatchMode)
	}
	if o.MinShouldMatch != 0 && o.MatchMode != MatchMinShould {
		return errors.New("search min_should_match requires match_mode MATCH_MODE_MIN_SHOULD")
	}
	if o.Fuzziness > MaxFuzziness {
		return fmt.Errorf("search fuzziness must be at most %d", MaxFuzziness)
	}
	if !o.Phrase {
		return nil
	}
	if o.MatchMode != MatchDefault {
		return errors.New("search phrase cannot be combined with an explicit match_mode")
	}
	if o.MinShouldMatch != 0 {
		return errors.New("search phrase cannot be combined with min_should_match")
	}
	if o.Fuzziness != 0 {
		return errors.New("search phrase cannot be combined with fuzziness")
	}
	if o.PrefixTerms {
		return errors.New("search phrase cannot be combined with prefix_terms")
	}
	return nil
}

func (s *Engine[Hit]) validateSearch(in Request, observation *Observation) (Projection, search.MatchOptions, bool, error) {
	if err := validateSearchOptions(in.Options); err != nil {
		observation.Outcome, observation.Reason = "invalid_argument", "invalid_options"
		return 0, search.MatchOptions{}, false, searchFailure(InvalidRequest, err)
	}
	projection, err := normalizeSearchProjection(in.Projection)
	if err != nil {
		observation.Outcome, observation.Reason = "invalid_argument", "invalid_projection"
		return 0, search.MatchOptions{}, false, searchFailure(InvalidRequest, err)
	}
	if !s.limits.Enabled {
		observation.Outcome, observation.Reason = "failed_precondition", "disabled"
		return 0, search.MatchOptions{}, false, searchFailure(Disabled, errSearchDisabled)
	}
	if s.limits.MaxQueryBytes > 0 && len(in.Query) > s.limits.MaxQueryBytes {
		observation.Stats.QueryBytes = int64(len(in.Query))
		observation.Outcome, observation.Reason = "resource_exhausted", "query_bytes"
		return 0, search.MatchOptions{}, false, &Failure{
			Kind: WorkBudgetExhausted, WorkKind: "query_bytes",
			Cause: fmt.Errorf("search query exceeds %d bytes", s.limits.MaxQueryBytes),
		}
	}
	opts, phrase := s.resolveSearchOptions(in.Options)
	if phrase && !s.limits.PositionsEnabled {
		observation.Outcome, observation.Reason = "failed_precondition", "positions_disabled"
		return 0, search.MatchOptions{}, false, searchFailure(PositionsDisabled, errSearchPositionsDisabled)
	}
	return projection, opts, phrase, nil
}

// resolveSearchOptions maps the request's SearchOptions to the core query
// options plus a phrase flag (#892). When the request omits options entirely the
// server defaults apply; when it sends them, the request values are taken
// literally — an unspecified match_mode still falls back to the default, but a
// zero fuzziness or false prefix_terms means off, so a client can turn any
// option off. validateSearchOptions has already rejected combinations the core
// backend cannot compose.
func (s *Engine[Hit]) resolveSearchOptions(o *Options) (search.MatchOptions, bool) {
	if o == nil {
		return search.MatchOptions{Mode: s.limits.DefaultMode, MinShouldMatch: int(s.limits.DefaultMinShould)}, false
	}
	opts := search.MatchOptions{
		Mode:           resolveMatchMode(o.MatchMode, s.limits.DefaultMode),
		MinShouldMatch: int(o.MinShouldMatch),
		Fuzziness:      int(o.Fuzziness),
		PrefixTerms:    o.PrefixTerms,
	}
	if opts.Mode == search.MatchMinShould && opts.MinShouldMatch == 0 {
		opts.MinShouldMatch = int(s.limits.DefaultMinShould)
	}
	return opts, o.Phrase
}

func clampLimit(requested, def, maximum uint32) uint32 {
	if requested == 0 {
		requested = def
	}
	return min(requested, maximum)
}
