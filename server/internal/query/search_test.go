package query

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type searchReaderStub struct {
	capture      func(context.Context, Spec) (CaptureResult[*pb.SearchHit], error)
	readPage     func(func() error) error
	captureCalls int
	pageCalls    int
	lastSpec     Spec
}

func (r *searchReaderStub) Capture(ctx context.Context, spec Spec) (CaptureResult[*pb.SearchHit], error) {
	r.captureCalls++
	r.lastSpec = spec
	if r.capture != nil {
		return r.capture(ctx, spec)
	}
	return CaptureResult[*pb.SearchHit]{Hits: []*pb.SearchHit{}}, nil
}

func (r *searchReaderStub) ReadPage(capture func() error) error {
	r.pageCalls++
	if r.readPage != nil {
		return r.readPage(capture)
	}
	return capture()
}

func searchTestFailureKind(err error) FailureKind {
	var failure *Failure
	if errors.As(err, &failure) {
		return failure.Kind
	}
	return 0
}

func runSearchTest(ctx context.Context, engine *testSearchEngine, request Request, reader Reader[*pb.SearchHit], observe func(Observation)) (Page[*pb.SearchHit], error) {
	return engine.SearchVertices(ctx, bindSearchTestRequest(request), reader, nil, observe)
}

func TestSearchVerticesTerminalObservation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limits      Limits
		request     Request
		preCanceled bool
		result      CaptureResult[*pb.SearchHit]
		cutError    error
		wantKind    FailureKind
		wantOutcome string
		wantReason  string
		wantCapture bool
	}{
		{name: "success", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, result: CaptureResult[*pb.SearchHit]{Hits: []*pb.SearchHit{{Key: "a", Score: 2}}}, wantOutcome: "ok", wantReason: "none", wantCapture: true},
		{name: "zero hits", limits: Limits{Enabled: true}, request: Request{Query: "absent"}, result: CaptureResult[*pb.SearchHit]{Hits: []*pb.SearchHit{}}, wantOutcome: "ok", wantReason: "no_hits", wantCapture: true},
		{name: "invalid options", limits: Limits{Enabled: true}, request: Request{Options: &Options{Fuzziness: 99}}, wantKind: InvalidRequest, wantOutcome: "invalid_argument", wantReason: "invalid_options"},
		{name: "invalid projection", limits: Limits{Enabled: true}, request: Request{Projection: Projection(99)}, wantKind: InvalidRequest, wantOutcome: "invalid_argument", wantReason: "invalid_projection"},
		{name: "query bytes", limits: Limits{Enabled: true, MaxQueryBytes: 1}, request: Request{Query: "alpha"}, wantKind: WorkBudgetExhausted, wantOutcome: "resource_exhausted", wantReason: "query_bytes"},
		{name: "disabled", request: Request{Query: "alpha"}, wantKind: Disabled, wantOutcome: "failed_precondition", wantReason: "disabled"},
		{name: "positions disabled", limits: Limits{Enabled: true}, request: Request{Options: &Options{Phrase: true}}, wantKind: PositionsDisabled, wantOutcome: "failed_precondition", wantReason: "positions_disabled"},
		{name: "pre canceled", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, preCanceled: true, wantKind: ContextFailure, wantOutcome: "canceled", wantReason: "canceled"},
		{name: "index incomplete", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, result: CaptureResult[*pb.SearchHit]{BackendError: search.ErrIndexIncomplete}, wantKind: IndexIncomplete, wantOutcome: "failed_precondition", wantReason: "index_incomplete", wantCapture: true},
		{name: "budget", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, result: CaptureResult[*pb.SearchHit]{Stats: search.Stats{PostingVisits: 3}, BackendError: &search.BudgetExceededError{Kind: search.WorkPostingVisits, Limit: 2}}, wantKind: WorkBudgetExhausted, wantOutcome: "resource_exhausted", wantReason: string(search.WorkPostingVisits), wantCapture: true},
		{name: "backend canceled", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, result: CaptureResult[*pb.SearchHit]{BackendError: fmt.Errorf("backend: %w", context.Canceled)}, wantKind: ContextFailure, wantOutcome: "canceled", wantReason: "canceled", wantCapture: true},
		{name: "backend deadline", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, result: CaptureResult[*pb.SearchHit]{BackendError: context.DeadlineExceeded}, wantKind: ContextFailure, wantOutcome: "deadline_exceeded", wantReason: "deadline", wantCapture: true},
		{name: "backend internal", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, result: CaptureResult[*pb.SearchHit]{BackendError: errors.New("backend failed")}, wantKind: InternalFailure, wantOutcome: "internal", wantReason: "internal", wantCapture: true},
		{name: "read cut overrides backend", limits: Limits{Enabled: true}, request: Request{Query: "alpha"}, result: CaptureResult[*pb.SearchHit]{BackendError: search.ErrIndexIncomplete}, cutError: errors.New("publication changed"), wantOutcome: "failed_precondition", wantReason: "publication_gap", wantCapture: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &searchReaderStub{capture: func(context.Context, Spec) (CaptureResult[*pb.SearchHit], error) { return tc.result, tc.cutError }}
			ctx := t.Context()
			if tc.preCanceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			var observations []Observation
			response, err := runSearchTest(ctx, newTestSearchEngine(tc.limits), tc.request, reader, func(o Observation) { observations = append(observations, o) })
			if tc.wantOutcome == "ok" {
				if err != nil || response.Hits == nil {
					t.Fatalf("response = (%+v, %v), want owned nonnil hit slice", response, err)
				}
			} else if response.Hits != nil || err == nil || searchTestFailureKind(err) != tc.wantKind ||
				(tc.cutError != nil && err != tc.cutError) {
				t.Fatalf("response = (%+v, %v), want failure kind %v", response, err, tc.wantKind)
			}
			if len(observations) != 1 {
				t.Fatalf("terminal observations = %d, want 1", len(observations))
			}
			got := observations[0]
			if got.Outcome != tc.wantOutcome || got.Reason != tc.wantReason || got.TotalDuration <= 0 {
				t.Fatalf("observation = %+v, want %s/%s", got, tc.wantOutcome, tc.wantReason)
			}
			if (reader.captureCalls == 1) != tc.wantCapture || reader.pageCalls != 0 {
				t.Fatalf("reader calls = capture:%d page:%d, want capture:%t", reader.captureCalls, reader.pageCalls, tc.wantCapture)
			}
			if tc.wantReason == "query_bytes" && got.Stats.QueryBytes != int64(len(tc.request.Query)) {
				t.Fatalf("query bytes = %d, want %d", got.Stats.QueryBytes, len(tc.request.Query))
			}
			if tc.wantReason == string(search.WorkPostingVisits) && got.Stats.PostingVisits != 3 {
				t.Fatalf("posting work = %d, want 3", got.Stats.PostingVisits)
			}
		})
	}
}

func TestSearchVerticesOptionsAndLimits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options *Options
		want    search.MatchOptions
		phrase  bool
	}{
		{"omitted uses defaults", nil, search.MatchOptions{Mode: search.MatchMinShould, MinShouldMatch: 5}, false},
		{"explicit zeros preserve mode defaults", &Options{}, search.MatchOptions{Mode: search.MatchMinShould, MinShouldMatch: 5}, false},
		{"explicit any", &Options{MatchMode: MatchAny, Fuzziness: 2, PrefixTerms: true}, search.MatchOptions{Mode: search.MatchAny, Fuzziness: 2, PrefixTerms: true}, false},
		{"explicit minimum", &Options{MatchMode: MatchMinShould, MinShouldMatch: 2}, search.MatchOptions{Mode: search.MatchMinShould, MinShouldMatch: 2}, false},
		{"phrase", &Options{Phrase: true}, search.MatchOptions{Mode: search.MatchMinShould, MinShouldMatch: 5}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := search.Budget{MaxPostingVisits: 17}
			engine := newTestSearchEngine(Limits{Enabled: true, PositionsEnabled: true, DefaultMode: search.MatchMinShould, DefaultMinShould: 5, WorkBudget: budget, MaxSessionHits: 23})
			reader := &searchReaderStub{}
			_, err := runSearchTest(t.Context(), engine, Request{Query: "alpha", Prefix: "visible:", Options: tc.options, Projection: ProjectionFullVertex}, reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			spec := reader.lastSpec
			if spec.Query != "alpha" || spec.Prefix != "visible:" || spec.Options != tc.want || spec.Phrase != tc.phrase || spec.Budget != budget || !spec.FullVertex {
				t.Fatalf("spec = %+v, want options %+v phrase %t", spec, tc.want, tc.phrase)
			}
		})
	}
	for _, tc := range []struct {
		name                string
		requested, def, max uint32
		want                uint32
	}{
		{"default", 0, 2, 10, 2},
		{"explicit", 4, 2, 10, 4},
		{"explicit capped", 20, 2, 10, 10},
		{"default capped", 0, 20, 10, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &searchReaderStub{}
			response, err := runSearchTest(t.Context(), newTestSearchEngine(Limits{Enabled: true, DefaultLimit: tc.def, MaxLimit: tc.max, MaxSessionHits: 3}), Request{Limit: tc.requested}, reader, nil)
			if err != nil || response.EffectiveLimit != tc.want || reader.lastSpec.Limit != max(3, int(tc.want))+1 {
				t.Fatalf("limit = (%+v, %v), retained capture limit %d, want page %d", response, err, reader.lastSpec.Limit, tc.want)
			}
		})
	}
}

func BenchmarkSearchVerticesSessionAdmission(b *testing.B) {
	const hitCount = 256
	hits := make([]*pb.SearchHit, hitCount)
	for i := range hits {
		key := fmt.Sprintf("hit-%03d", i)
		hits[i] = &pb.SearchHit{
			Key: key, Score: float64(hitCount - i),
			Vertex:           &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: make([]byte, 16<<10)}},
			ProjectionStatus: pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_SNAPSHOT,
		}
	}
	for _, tc := range []struct {
		name       string
		maxBytes   int64
		wantCursor bool
	}{
		{"accepted", 8 << 20, true},
		{"rejected", 1 << 20, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			engine := newTestSearchEngine(Limits{Enabled: true, MaxSessions: 1, MaxSessionHits: hitCount, MaxSessionBytes: tc.maxBytes})
			reader := &searchReaderStub{capture: func(context.Context, Spec) (CaptureResult[*pb.SearchHit], error) {
				return CaptureResult[*pb.SearchHit]{Hits: hits}, nil
			}}
			request := Request{Query: "payload", Limit: 16, Projection: ProjectionFullVertex}
			b.ReportAllocs()
			for b.Loop() {
				first, err := runSearchTest(b.Context(), engine, request, reader, nil)
				if err != nil || len(first.Hits) != 16 || !first.Truncated || (len(first.NextCursor) > 0) != tc.wantCursor || first.ContinuationLimited == tc.wantCursor {
					b.Fatalf("first page: hits=%d truncated=%t cursor=%t limited=%t err=%v",
						len(first.Hits), first.Truncated, len(first.NextCursor) > 0, first.ContinuationLimited, err)
				}
			}
		})
	}
}

func TestSearchVerticesRetainedPaging(t *testing.T) {
	limits := Limits{Enabled: true, DefaultLimit: 2, MaxLimit: 2, CursorTTL: time.Minute, MaxSessionHits: 4}
	engine := newTestSearchEngine(limits)
	var captured []*pb.SearchHit
	reader := &searchReaderStub{capture: func(context.Context, Spec) (CaptureResult[*pb.SearchHit], error) {
		keys := []string{"a", "b", "c", "d", "e"}
		captured = make([]*pb.SearchHit, 0, len(keys))
		for _, key := range keys {
			captured = append(captured, &pb.SearchHit{
				Key: key, Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "original-" + key}},
				ProjectionStatus: pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_SNAPSHOT,
			})
		}
		return CaptureResult[*pb.SearchHit]{Hits: captured}, nil
	}}
	request := Request{Query: "alpha", Limit: 2, Projection: ProjectionFullVertex}
	first, err := runSearchTest(t.Context(), engine, request, reader, nil)
	if err != nil || len(first.Hits) != 2 || len(first.NextCursor) == 0 || !first.Truncated || !first.ContinuationLimited {
		t.Fatalf("first page = (%+v, %v)", first, err)
	}
	if &first.Hits[0] == &captured[0] || first.Hits[0] != captured[0] {
		t.Fatal("first page did not transfer the already-owned hit into a separate slice")
	}
	first.Hits[0].Vertex.Value = &pb.Vertex_String_{String_: "caller mutated first page"}
	request.Cursor = first.NextCursor
	second, err := runSearchTest(t.Context(), engine, request, reader, nil)
	if err != nil || len(second.Hits) != 2 || second.Hits[0].Key != "c" || second.Hits[1].Key != "d" || second.Hits[0].Vertex.GetString_() != "original-c" || len(second.NextCursor) != 0 || !second.Truncated || !second.ContinuationLimited {
		t.Fatalf("second page = (%+v, %v)", second, err)
	}
	second.Hits[0].Vertex.Value = &pb.Vertex_String_{String_: "caller mutation"}
	replayed, err := runSearchTest(t.Context(), engine, request, reader, nil)
	if err != nil || replayed.Hits[0].Vertex.GetString_() != "original-c" || reader.captureCalls != 1 || reader.pageCalls != 2 {
		t.Fatalf("replay = (%+v, %v), capture:%d page:%d", replayed, err, reader.captureCalls, reader.pageCalls)
	}
	_, err = runSearchTest(t.Context(), newTestSearchEngine(limits), request, reader, nil)
	if searchTestFailureKind(err) != InvalidCursor || reader.captureCalls != 1 {
		t.Fatalf("other endpoint accepted cursor or requeried: %v", err)
	}

	request.Cursor = nil
	limits.MaxSessionBytes = 1
	limits.MaxSessionHits = len(captured)
	first, err = runSearchTest(t.Context(), newTestSearchEngine(limits), request, reader, nil)
	if err != nil || len(first.Hits) != 2 || first.Hits[0].Key != "a" || first.Hits[1].Key != "b" ||
		len(first.NextCursor) != 0 || !first.Truncated || !first.ContinuationLimited {
		t.Fatalf("first page over session byte limit = (%+v, %v)", first, err)
	}

	limits.MaxSessionBytes = 1 << 20
	busy := newTestSearchEngine(limits)
	if !busy.sessions.reserveSessionPublication(limits.MaxSessionBytes) {
		t.Fatal("could not reserve the store's publication budget")
	}
	first, err = runSearchTest(t.Context(), busy, request, reader, nil)
	busy.sessions.releaseSessionPublication(limits.MaxSessionBytes)
	if err != nil || !slices.EqualFunc(first.Hits, captured[:2], func(a, b *pb.SearchHit) bool {
		return a.GetKey() == b.GetKey()
	}) || len(first.NextCursor) != 0 || !first.Truncated || !first.ContinuationLimited {
		t.Fatalf("first page while session publication admission is exhausted = (%+v, %v)", first, err)
	}
}

func TestSearchVerticesCursorGuardPrecedence(t *testing.T) {
	for _, validCursor := range []bool{false, true} {
		t.Run(fmt.Sprintf("valid cursor %t", validCursor), func(t *testing.T) {
			engine := newTestSearchEngine(Limits{Enabled: true, DefaultLimit: 1, MaxLimit: 1})
			reader := &searchReaderStub{capture: func(context.Context, Spec) (CaptureResult[*pb.SearchHit], error) {
				return CaptureResult[*pb.SearchHit]{Hits: []*pb.SearchHit{{Key: "a"}, {Key: "b"}}}, nil
			}}
			first, err := runSearchTest(t.Context(), engine, Request{Query: "alpha"}, reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			cursor := []byte("invalid")
			if validCursor {
				cursor = first.NextCursor
			}
			guardError := errors.New("publication changed")
			callbacks := 0
			reader.readPage = func(capture func() error) error {
				callbacks++
				if err := capture(); err != nil {
					t.Fatalf("page callback returned its internal error: %v", err)
				}
				return guardError
			}
			var observations []Observation
			response, err := runSearchTest(t.Context(), engine, Request{Query: "alpha", Cursor: cursor}, reader, func(o Observation) { observations = append(observations, o) })
			if response.Hits != nil || err != guardError || callbacks != 1 || reader.pageCalls != 1 || reader.captureCalls != 1 {
				t.Fatalf("guard response = (%+v, %v), callbacks:%d page:%d capture:%d", response, err, callbacks, reader.pageCalls, reader.captureCalls)
			}
			if len(observations) != 1 || observations[0].Reason != "publication_gap" {
				t.Fatalf("observations = %+v", observations)
			}
		})
	}
}

func TestSearchVerticesKeyScoreContinuationAdmitsBeforeClone(t *testing.T) {
	for _, projection := range []Projection{ProjectionDefault, ProjectionKeyScore} {
		t.Run(fmt.Sprint(projection), func(t *testing.T) {
			wide := &pb.SearchHit{Key: strings.Repeat("x", 96<<10), Score: 2}
			ownership := testSearchHits
			clones := 0
			ownership.Clone = func(hit *pb.SearchHit) *pb.SearchHit {
				clones++
				return testSearchHits.Clone(hit)
			}
			engine := New(Limits{Enabled: true, DefaultLimit: 1, MaxLimit: 1}, ownership)
			reader := &searchReaderStub{capture: func(_ context.Context, spec Spec) (CaptureResult[*pb.SearchHit], error) {
				if spec.ReserveOutput != nil {
					t.Fatal("fresh key/score received the continuation reservation")
				}
				return CaptureResult[*pb.SearchHit]{Hits: []*pb.SearchHit{{Key: "a", Score: 3}, wide, {Key: "z", Score: 1}}}, nil
			}}
			status := errors.New("shared response credit is saturated")
			reserves := 0
			limit := uint64(32 << 10)
			reserve := func(bytes uint64) error {
				reserves++
				if bytes < uint64(len(wide.Key)) || clones != 0 {
					t.Fatalf("quoted %d bytes after %d clones for a %d-byte key", bytes, clones, len(wide.Key))
				}
				if bytes > limit {
					return &OutputRefusal{Outcome: OutputExhausted, Cause: status, Status: status}
				}
				return nil
			}
			ctx := t.Context()
			req := bindSearchTestRequest(Request{Query: "alpha", Projection: projection})
			first, err := engine.SearchVertices(ctx, req, reader, reserve, nil)
			if err != nil || len(first.NextCursor) == 0 || reserves != 0 || clones != 0 {
				t.Fatalf("first page changed: cursor=%d reservations=%d clones=%d err=%v", len(first.NextCursor), reserves, clones, err)
			}
			req.Cursor = first.NextCursor
			var observation Observation
			refused, err := engine.SearchVertices(ctx, req, reader, reserve, func(o Observation) { observation = o })
			if err != status || refused.Hits != nil || refused.NextCursor != nil || reserves != 1 || clones != 0 ||
				observation.Outcome != "resource_exhausted" || observation.Reason != "admission" {
				t.Errorf("refusal changed the result or cloned the page: reservations=%d clones=%d outcome=%s/%s err=%v",
					reserves, clones, observation.Outcome, observation.Reason, err)
			}
			limit = 1 << 20
			next, err := engine.SearchVertices(ctx, req, reader, reserve, nil)
			if err != nil || len(next.Hits) != 1 || next.Hits[0] == wide || next.Hits[0].Key != wide.Key ||
				next.Hits[0].Score != wide.Score || len(next.NextCursor) == 0 || clones != 1 || reader.captureCalls != 1 || reader.pageCalls != 2 {
				t.Fatalf("same cursor did not clone the expected rank once: hits=%d clones=%d fresh=%d pages=%d err=%v",
					len(next.Hits), clones, reader.captureCalls, reader.pageCalls, err)
			}
		})
	}
}

func TestSearchVerticesExpiredCursorHasTypedStaleError(t *testing.T) {
	engine := newTestSearchEngine(Limits{Enabled: true, DefaultLimit: 1, MaxLimit: 1, CursorTTL: time.Minute})
	now := time.Unix(10000, 0)
	engine.sessions.now = func() time.Time { return now }
	reader := &searchReaderStub{capture: func(context.Context, Spec) (CaptureResult[*pb.SearchHit], error) {
		return CaptureResult[*pb.SearchHit]{Hits: []*pb.SearchHit{{Key: "a"}, {Key: "b"}}}, nil
	}}
	first, err := runSearchTest(t.Context(), engine, Request{Query: "alpha"}, reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	_, err = runSearchTest(t.Context(), engine, Request{Query: "alpha", Cursor: first.NextCursor}, reader, nil)
	if searchTestFailureKind(err) != StaleCursor || reader.captureCalls != 1 {
		t.Fatalf("expired cursor = %v, capture calls:%d", err, reader.captureCalls)
	}
}

func TestSearchCaptureSettlementAfterSessionOutcome(t *testing.T) {
	refused := errors.New("settlement refused")
	for _, test := range []struct {
		name            string
		sessionPressure bool
		failHash        bool
		failSettlement  bool
		backendErr      error
		viewErr         error
		wantCalls       []bool
		wantSessions    int
	}{
		{name: "PublishesTail", wantCalls: []bool{true}, wantSessions: 1},
		{name: "DeclinesCursorAndKeepsPage", sessionPressure: true, wantCalls: []bool{true}},
		{name: "BackendFailure", backendErr: search.ErrIndexIncomplete, wantCalls: []bool{false}},
		{name: "ReadCutFailure", viewErr: errors.New("cut moved"), wantCalls: []bool{false}},
		{name: "CursorHashFailure", failHash: true, wantCalls: []bool{false}},
		{name: "SettlementFailureRemovesNewCursor", failSettlement: true, wantCalls: []bool{true, false}},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := newTestSearchEngine(Limits{Enabled: true, MaxSessionHits: 4, MaxSessionBytes: 1 << 20})
			if test.sessionPressure {
				if !engine.sessions.reserveSessionPublication(engine.sessions.maxBytes) {
					t.Fatal("could not hold the independent session publication budget")
				}
				defer engine.sessions.releaseSessionPublication(engine.sessions.maxBytes)
			}
			hits := []*pb.SearchHit{{Key: "a"}, {Key: "b"}, {Key: "c"}}
			var calls []bool
			reader := &searchReaderStub{capture: func(context.Context, Spec) (CaptureResult[*pb.SearchHit], error) {
				return CaptureResult[*pb.SearchHit]{Hits: hits, BackendError: test.backendErr, Settle: func(keepPage bool) error {
					calls = append(calls, keepPage)
					if keepPage {
						if hits[0] == nil || hits[1] != nil || hits[2] != nil {
							t.Fatal("settling before dropping the transferred or discarded tail")
						}
						if test.failSettlement {
							if engine.sessions.sessions.Stats().Entries != 1 {
								t.Fatal("fixture never published a cursor to roll back")
							}
							return refused
						}
					} else if hits[0] != nil || hits[1] != nil || hits[2] != nil {
						t.Fatal("discard returned credit before dropping the attempted capture")
					}
					return nil
				}}, test.viewErr
			}}
			req := bindSearchTestRequest(Request{Query: "alpha", Limit: 1})
			if test.failHash {
				req.CursorHash = func(uint32, Projection) ([32]byte, error) { return [32]byte{}, refused }
			}
			out, err := engine.SearchVertices(t.Context(), req, reader, nil, nil)
			if !slices.Equal(calls, test.wantCalls) || engine.sessions.sessions.Stats().Entries != test.wantSessions {
				t.Fatalf("settlement calls = %v, session entries = %d, err = %v", calls, engine.sessions.sessions.Stats().Entries, err)
			}
			if test.backendErr != nil || test.viewErr != nil || test.failHash || test.failSettlement {
				if err == nil || len(out.Hits) != 0 || len(out.NextCursor) != 0 {
					t.Fatalf("failed attempt exposed a partial response: %+v, %v", out, err)
				}
				return
			}
			if err != nil || len(out.Hits) != 1 || out.Hits[0].GetKey() != "a" || !out.Truncated {
				t.Fatalf("settlement lost the first page: %+v, %v", out, err)
			}
			if test.sessionPressure {
				if len(out.NextCursor) != 0 || !out.ContinuationLimited {
					t.Fatalf("session pressure changed first-page semantics: %+v", out)
				}
				return
			}
			req.Cursor = out.NextCursor
			next, err := engine.SearchVertices(t.Context(), req, reader, nil, nil)
			if err != nil || len(next.Hits) != 1 || next.Hits[0].GetKey() != "b" || len(calls) != 1 {
				t.Fatalf("settlement dropped held continuation or admitted cursor workspace: %+v, %v", next, err)
			}
		})
	}
}
