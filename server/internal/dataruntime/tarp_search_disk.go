package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
)

// tarpDiskSearchInput is tied to a pinned graph read. Building or opening a
// derived view cannot resolve any Vertex from a newer graph revision.
type tarpDiskSearchInput struct {
	snapshot   *tarp.Snapshot
	generation uint64
	rows       *graphstore.Rows[string, *pb.Vertex]
	source     search.DiskSource
	changeCut  tarpSearchCut
	projection func(string, *pb.Vertex) search.Document
}

func captureTarpDiskSearchInput(ctx context.Context, view *graphstore.ReadView, corpus, fingerprint string, watermark time.Time, projection func(string, *pb.Vertex) search.Document) (tarpDiskSearchInput, error) {
	if view == nil || view.Database() == nil || projection == nil || watermark.IsZero() {
		return tarpDiskSearchInput{}, errTarpSearchCut
	}
	if err := checkTarpSearchTime(ctx, view.Snapshot, view.Generation, watermark); err != nil {
		return tarpDiskSearchInput{}, err
	}
	cut, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
	if err != nil {
		if ctx.Err() != nil {
			return tarpDiskSearchInput{}, ctx.Err()
		}
		return tarpDiskSearchInput{}, errors.Join(search.ErrIndexIncomplete, err)
	}
	rows, err := diskRows()
	if err != nil {
		return tarpDiskSearchInput{}, err
	}
	node := view.Database().NodeID()
	source := search.DiskSource{
		Store: hex.EncodeToString(node[:]), Corpus: corpus, Fingerprint: fingerprint,
		Epoch: cut.epoch, Sequence: cut.last, Watermark: watermark,
		// The graph commit chain binds the source after restoring an old
		// backup and applying a different suffix at the same sequence.
		Digest: cut.digest,
	}
	return tarpDiskSearchInput{snapshot: view.Snapshot, generation: view.Generation, rows: rows, source: source, changeCut: cut, projection: projection}, nil
}

func (in tarpDiskSearchInput) documents(ctx context.Context) iter.Seq2[search.DiskDocument, error] {
	return func(yield func(search.DiskDocument, error) bool) {
		for row, err := range in.rows.VerifiedVertices(ctx, in.snapshot, in.generation) {
			if err != nil {
				yield(search.DiskDocument{}, err)
				return
			}
			if !yield(in.document(row.Key, row.Vertex), nil) {
				return
			}
		}
	}
}

func (in tarpDiskSearchInput) build(ctx context.Context, db *tarp.DB, base uint64, analyzer search.Analyzer, opts ...search.IndexOption) error {
	return search.BuildDiskBase(ctx, db, base, in.source, in.documents(ctx), analyzer, opts...)
}

func (in tarpDiskSearchInput) document(key string, vertex graphstore.Vertex[*pb.Vertex]) search.DiskDocument {
	version := encodeTarpClock(nil, vertex.HLC)
	version = append(version, vertex.HLC.NodeID[:]...)
	return search.DiskDocument{Key: key, Version: version, Expiration: vertex.Expiration, Document: in.projection(key, vertex.Value)}
}

// changes resolves final postimages from the pinned Graph state only after
// the retained accepted suffix is verified. Repeated changes use one key.
func (in tarpDiskSearchInput) changes(ctx context.Context, base search.DiskSource, maxBytes, maxKeys int) iter.Seq2[search.DiskDocument, error] {
	return func(yield func(search.DiskDocument, error) bool) {
		if base.Store != in.source.Store || base.Corpus != in.source.Corpus || base.Fingerprint != in.source.Fingerprint || base.Epoch != in.source.Epoch {
			yield(search.DiskDocument{}, search.ErrIndexIncomplete)
			return
		}
		seen := make(map[string]struct{})
		err := visitTarpSearchChanges(ctx, in.snapshot, in.generation, in.changeCut, base.Sequence, base.Digest, maxBytes, maxKeys, func(_ uint64, key string) error {
			seen[key] = struct{}{}
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				yield(search.DiskDocument{}, ctx.Err())
			} else {
				yield(search.DiskDocument{}, errors.Join(search.ErrIndexIncomplete, err))
			}
			return
		}
		keys := make([]string, 0, len(seen))
		for key := range seen {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				yield(search.DiskDocument{}, err)
				return
			}
			vertex, ok, err := in.rows.GetVertex(in.snapshot, in.generation, key)
			if err != nil {
				yield(search.DiskDocument{}, errors.Join(search.ErrIndexIncomplete, err))
				return
			}
			doc := search.DiskDocument{Key: key}
			if ok {
				doc = in.document(key, vertex)
			}
			if !yield(doc, nil) {
				return
			}
		}
	}
}

type tarpDiskSearchReader struct {
	mu              sync.RWMutex
	publicationMu   sync.Mutex
	publishing      bool
	publicationDone chan struct{}
	admissionOnce   sync.Once
	admissionSlot   chan struct{}
	base            atomic.Pointer[search.DiskIndex]
	badBase         atomic.Pointer[search.DiskIndex]
	project         func(string, *pb.Vertex) search.Document
	maxChangeBytes  int
	maxChangeKeys   int
}

var errDiskSearchPublishing = errors.New("disk Search publication in progress")

// waitForPublication joins the current derived publisher outside Graph cuts.
// Mutation admission can be occupied after the derived view becomes readable.
func (reader *tarpDiskSearchReader) waitForPublication(ctx context.Context) error {
	reader.publicationMu.Lock()
	if !reader.publishing {
		reader.publicationMu.Unlock()
		return ctx.Err()
	}
	if reader.publicationDone == nil {
		reader.publicationDone = make(chan struct{})
	}
	done := reader.publicationDone
	reader.publicationMu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return ctx.Err()
}

// pinnedTarpDiskSearch owns the Graph cut and keeps the selected derived
// base readable while ranking and projection use it.
type pinnedTarpDiskSearch struct {
	reader *tarpDiskSearchReader
	view   *graphstore.ReadView
	index  *search.DiskIndex
	input  tarpDiskSearchInput
}

func (reader *tarpDiskSearchReader) tryCapture(ctx context.Context, db *graphstore.DB, spec query.Spec) (query.CaptureResult, error) {
	pinned, err := reader.tryPin(ctx, db)
	if err == errDiskSearchPublishing {
		return query.CaptureResult{}, err
	}
	if err != nil {
		return query.CaptureResult{BackendError: err}, nil
	}
	return pinned.finish(ctx, spec), nil
}

// Search leaves the Graph cut before waiting for a derived publisher.
func (reader *tarpDiskSearchReader) tryPin(ctx context.Context, db *graphstore.DB) (pinned pinnedTarpDiskSearch, err error) {
	if !reader.mu.TryRLock() {
		return pinned, errDiskSearchPublishing
	}
	var view *graphstore.ReadView
	defer func() {
		if pinned.view == nil {
			defer reader.mu.RUnlock()
			if view != nil {
				_ = view.Close()
			}
		}
	}()
	view, err = db.Read()
	if err != nil {
		return pinned, err
	}
	index, input, err := reader.readInput(ctx, view, time.Now())
	if err != nil {
		return pinned, err
	}
	return pinnedTarpDiskSearch{reader: reader, view: view, index: index, input: input}, nil
}

func (pinned *pinnedTarpDiskSearch) close() {
	if pinned.view == nil {
		return
	}
	view := pinned.view
	pinned.view = nil
	defer pinned.reader.mu.RUnlock()
	_ = view.Close()
}

// finish uses the admitted scope and captured time for ranking and detaching
// full Vertices. It consumes the pin.
func (pinned *pinnedTarpDiskSearch) finish(ctx context.Context, spec query.Spec) query.CaptureResult {
	defer pinned.close()
	var result query.CaptureResult
	reader, index, input := pinned.reader, pinned.index, pinned.input
	now := input.source.Watermark
	scope := graphcache.AdmittedQueryView(ctx)
	budget := spec.Budget
	budget.MaxQueryBytes = int64(spec.MaxQueryBytes)
	ranked, stats, err := index.SearchPrefixAtWithChanges(ctx, spec.Query, spec.Prefix, spec.Limit, scope.Vertex,
		spec.Options, spec.Phrase, budget, now, input.changes(ctx, index.Source(), reader.maxChangeBytes, reader.maxChangeKeys))
	var analysisLimit *search.AnalysisLimitError
	if reader.noteDerivedFault(index, err) || errors.As(err, &analysisLimit) {
		err = errors.Join(search.ErrIndexIncomplete, err)
	}
	result.Stats, result.BackendError = stats, err
	if err != nil {
		return result
	}
	projection := newSearchProjectionCapture(spec, len(ranked), &result)
	for _, rank := range ranked[:projection.limit] {
		hit := &pb.SearchHit{Key: rank.ID, Score: rank.Score, ProjectionStatus: pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_KEY_SCORE}
		if spec.Projection == pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX {
			vertex, found, err := input.rows.VertexAt(pinned.view.Rows(), rank.ID, now)
			if err != nil {
				result.BackendError = err
				return result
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
	}
	return result
}

func isDerivedSearchFault(err error) bool {
	return !errors.Is(err, search.ErrIndexIncomplete) &&
		(errors.Is(err, search.ErrDiskIndex) || errors.Is(err, tarp.ErrDataUnavailable) || errors.Is(err, tarp.ErrCorrupt))
}

// Graph-stream read failures carry ErrIndexIncomplete. Only a fault from the
// selected derived base should schedule replacement of that exact handle.
func (reader *tarpDiskSearchReader) noteDerivedFault(index *search.DiskIndex, err error) bool {
	if !isDerivedSearchFault(err) {
		return false
	}
	if reader.base.Load() == index {
		reader.badBase.Store(index)
	}
	return true
}

func (reader *tarpDiskSearchReader) readInput(ctx context.Context, view *graphstore.ReadView, now time.Time) (*search.DiskIndex, tarpDiskSearchInput, error) {
	index := reader.base.Load()
	if index == nil || reader.badBase.Load() == index {
		return nil, tarpDiskSearchInput{}, search.ErrIndexIncomplete
	}
	base := index.Source()
	ref, err := readTarpSearchBaseRef(ctx, view)
	if err != nil || index.BaseID() != ref.ID || !sameTarpDiskSource(base, ref.Source) {
		if ctx.Err() != nil {
			return nil, tarpDiskSearchInput{}, ctx.Err()
		}
		return nil, tarpDiskSearchInput{}, errors.Join(search.ErrIndexIncomplete, err)
	}
	input, err := captureTarpDiskSearchInput(ctx, view, base.Corpus, base.Fingerprint, now, reader.project)
	return index, input, err
}

// SearchIndexStats samples the selected index and its committed Graph overlay.
func (r *ServingRuntime) SearchIndexStats(ctx context.Context) search.IndexMemoryStats {
	if r.tarp == nil || r.tarp.diskSearch == nil {
		return r.graph.SearchIndexMemoryStats()
	}
	reader := r.tarp.diskSearch
	for {
		stats, err := reader.tryIndexStats(ctx, r.tarp.db)
		if err == nil {
			return stats
		}
		if r.closed.Load() || reader.waitForPublication(ctx) != nil {
			return search.IndexMemoryStats{Health: search.IndexIncomplete}
		}
	}
}

func (reader *tarpDiskSearchReader) tryIndexStats(ctx context.Context, graph *graphstore.DB) (search.IndexMemoryStats, error) {
	incomplete := search.IndexMemoryStats{Health: search.IndexIncomplete}
	if ctx.Err() != nil {
		return incomplete, nil
	}
	if !reader.mu.TryRLock() {
		return incomplete, errDiskSearchPublishing
	}
	defer reader.mu.RUnlock()
	view, err := graph.Read()
	if err != nil {
		return incomplete, nil
	}
	defer func() { _ = view.Close() }()
	now := time.Now()
	index, input, err := reader.readInput(ctx, view, now)
	if err != nil {
		return incomplete, nil
	}
	stats, err := index.InspectAtWithChanges(ctx, now, input.changes(ctx, index.Source(), reader.maxChangeBytes, reader.maxChangeKeys))
	if err != nil {
		reader.noteDerivedFault(index, err)
		return incomplete, nil
	}
	return stats, nil
}

// publishBase excludes new Search captures and holds local write admission
// until the derived footer, durable Graph selector and reader handle agree.
func (reader *tarpDiskSearchReader) publishBase(ctx context.Context, publish func() error) error {
	release, err := reader.holdAdmission(ctx)
	if err != nil {
		return err
	}
	defer release()
	reader.publicationMu.Lock()
	reader.publishing = true
	reader.publicationMu.Unlock()
	defer func() {
		reader.publicationMu.Lock()
		defer reader.publicationMu.Unlock()
		reader.publishing = false
		if reader.publicationDone != nil {
			close(reader.publicationDone)
			reader.publicationDone = nil
		}
	}()
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return publish()
}

// advance returns the published reference, or a zero reference if the base
// is already current. If only the derived commit succeeds, the worker keeps
// the exact retry selection. It reclaims the journal after Graph publication.
func (reader *tarpDiskSearchReader) advance(ctx context.Context, graph *graphstore.DB, derived *tarp.DB, id uint64, analyzer search.Analyzer, scorer search.Scorer, budget search.Budget, opts ...search.IndexOption) (tarpSearchBaseRef, *tarpSearchAdvanceSelection, error) {
	var published tarpSearchBaseRef
	var retry *tarpSearchAdvanceSelection
	err := reader.publishBase(ctx, func() error {
		view, err := graph.Read()
		if err != nil {
			return err
		}
		defer func() { _ = view.Close() }()
		index := reader.base.Load()
		if index == nil {
			return search.ErrIndexIncomplete
		}
		previous := index.Source()
		now := time.Now()
		input, err := captureTarpDiskSearchInput(ctx, view, previous.Corpus, previous.Fingerprint, now, reader.project)
		if err != nil {
			return err
		}
		deadline := index.NextDeadline()
		if input.source.Sequence == previous.Sequence && input.source.Digest == previous.Digest && (deadline.IsZero() || now.Before(deadline)) {
			return nil
		}
		before, err := readTarpSearchBaseRef(ctx, view)
		if err != nil {
			return err
		}
		if before.ID != id || index.BaseID() != before.ID || !sameTarpDiskSource(before.Source, previous) {
			return errTarpSearchCut
		}
		ref := tarpSearchBaseRef{ID: id, Source: input.source}
		current, err := index.AdvanceDiskBase(ctx, input.source, input.changes(ctx, previous, reader.maxChangeBytes, reader.maxChangeKeys), budget)
		if err != nil {
			return err
		}
		selectionCtx := ctx
		if current != index {
			retry = &tarpSearchAdvanceSelection{before: before, after: ref, lineage: view.Lineage(), index: current}
			if deadline, ok := ctx.Deadline(); ok {
				// The committed footer has superseded the selected one. The
				// owned refresh can finish within its original deadline
				// during shutdown. Close joins it before closing either DB.
				var cancel context.CancelFunc
				selectionCtx, cancel = context.WithDeadline(context.WithoutCancel(ctx), deadline)
				defer cancel()
			}
		}
		if err := selectTarpSearchBase(selectionCtx, graph, derived, ref, analyzer, scorer, reader.maxChangeBytes, reader.maxChangeKeys, opts...); err != nil {
			return err
		}
		reader.base.Store(current)
		published = ref
		retry = nil
		return nil
	})
	return published, retry, err
}

func checkTarpSearchTime(ctx context.Context, snapshot *tarp.Snapshot, generation uint64, at time.Time) error {
	reclaimed, err := graphstore.VertexExpiryWatermark(ctx, snapshot, generation)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.Join(search.ErrIndexIncomplete, err)
	}
	if at.Before(reclaimed) {
		return search.ErrIndexIncomplete
	}
	return nil
}
