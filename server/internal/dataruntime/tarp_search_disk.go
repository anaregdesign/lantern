package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"iter"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/tarp"
)

// tarpDiskSearchInput is tied to a pinned graph read. Building or opening a
// derived view cannot resolve any Vertex from a newer graph revision.
type tarpDiskSearchInput struct {
	view       *graphstore.ReadView // populated by captureTarpDiskSearchInput for build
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
	return tarpDiskSearchInput{view: view, snapshot: view.Snapshot, generation: view.Generation, rows: rows, source: source, changeCut: cut, projection: projection}, nil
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

func (in tarpDiskSearchInput) buildDocuments(ctx context.Context) iter.Seq2[search.DiskDocument, error] {
	return func(yield func(search.DiskDocument, error) bool) {
		// Close after the source iterator unwinds. The remaining build work
		// reads only the derived records and the copied source witness.
		defer func() { _ = in.view.Close() }()
		in.documents(ctx)(yield)
	}
}

// build consumes the captured Graph view. Selection can use the copied source
// witness to check a fresh writer cut.
func (in tarpDiskSearchInput) build(ctx context.Context, db *tarp.DB, base uint64, analyzer search.Analyzer, opts ...search.IndexOption) error {
	if in.view == nil {
		return errTarpSearchCut
	}
	// A build can fail before it starts reading documents.
	defer func() { _ = in.view.Close() }()
	return search.BuildDiskBaseWithWorkspace(ctx, db, base, in.source, in.buildDocuments(ctx), analyzer, nil, opts...)
}

func (in tarpDiskSearchInput) document(key string, vertex graphstore.Vertex[*pb.Vertex]) search.DiskDocument {
	version := encodeTarpClock(nil, vertex.HLC)
	version = append(version, vertex.HLC.NodeID[:]...)
	return search.DiskDocument{Key: key, Version: version, Expiration: vertex.Expiration, Document: in.projection(key, vertex.Value)}
}

// changes resolves final postimages from the pinned Graph state only after
// the retained accepted suffix is verified. Repeated changes use one key.
func (in tarpDiskSearchInput) changes(ctx context.Context, base search.DiskSource, maxBytes, maxKeys int) iter.Seq2[search.DiskDocument, error] {
	return in.changesWithWorkspace(ctx, base, maxBytes, maxKeys, nil)
}

func (in tarpDiskSearchInput) changesWithWorkspace(ctx context.Context, base search.DiskSource, maxBytes, maxKeys int, reserve func(uint64) error) iter.Seq2[search.DiskDocument, error] {
	return func(yield func(search.DiskDocument, error) bool) {
		if base.Store != in.source.Store || base.Corpus != in.source.Corpus || base.Fingerprint != in.source.Fingerprint || base.Epoch != in.source.Epoch {
			yield(search.DiskDocument{}, search.ErrIndexIncomplete)
			return
		}
		var seen map[string]struct{}
		var retained uint64
		var refusal error
		if reserve != nil {
			defer func() { _ = reserve(0) }()
		}
		err := visitTarpSearchChanges(ctx, in.snapshot, in.generation, in.changeCut, base.Sequence, base.Digest, maxBytes, maxKeys, func(_ uint64, key string) error {
			if _, known := seen[key]; known || refusal != nil {
				return nil
			}
			if reserve != nil {
				// The map owns the decoded string, and the sorted vector
				// later borrows its backing with one slot per unique key.
				next := retained + 128 + uint64(len(key))
				if seen == nil {
					next += 512
				}
				refusal = reserve(next)
				if refusal != nil {
					// Continue bounded suffix verification. A refused
					// borrower cannot mask a broken committed proof.
					return nil
				}
				retained = next
			}
			if seen == nil {
				seen = make(map[string]struct{})
			}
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
		if refusal != nil {
			yield(search.DiskDocument{}, refusal)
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
	commitGraph     tarpSearchGraphCommit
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
	case <-searchPolicyInvalidated(ctx):
		return checkSearchPolicyOutput(ctx)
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
func (pinned *pinnedTarpDiskSearch) finish(ctx context.Context, spec query.Spec) (result query.CaptureResult[*pb.SearchHit]) {
	defer pinned.close()
	reader, index, input := pinned.reader, pinned.index, pinned.input
	now := input.source.Watermark
	scope := graphcache.AdmittedQueryView(ctx)
	budget := spec.Budget
	budget.MaxQueryBytes = int64(spec.MaxQueryBytes)
	var reserveWorkspace, reserveCheckpoint func(uint64) error
	workspace := requestbudget.ResponseWorkspaceFrom(ctx)
	var usedWorkspace bool
	var checkpointBytes, searchBytes uint64
	defer func() {
		if usedWorkspace && result.Settle == nil {
			if result.BackendError != nil {
				result.Hits = nil
			}
			if finishErr := workspace.Finish(0); result.BackendError == nil {
				result.BackendError = finishErr
			}
		}
	}()
	if workspace.Reserve != nil && workspace.Finish != nil {
		reserveCheckpoint = func(bytes uint64) error {
			if bytes == 0 {
				checkpointBytes = 0
				return nil
			}
			usedWorkspace = true
			if err := workspace.Reserve(searchBytes + min(bytes, math.MaxUint64-searchBytes)); err != nil {
				return err
			}
			checkpointBytes = bytes
			return nil
		}
		reserveWorkspace = func(bytes uint64) error {
			usedWorkspace = true
			if err := workspace.Reserve(checkpointBytes + min(bytes, math.MaxUint64-checkpointBytes)); err != nil {
				return err
			}
			searchBytes = bytes
			return nil
		}
	}
	changes := input.changesWithWorkspace(ctx, index.Source(), reader.maxChangeBytes, reader.maxChangeKeys, reserveCheckpoint)
	ranked, stats, err := index.SearchPrefixAtWithWorkspace(ctx, spec.Query, spec.Prefix, spec.Limit, scope.Vertex,
		spec.Options, spec.Phrase, budget, now, changes, reserveWorkspace)
	var analysisLimit *search.AnalysisLimitError
	if reader.noteDerivedFault(index, err) || errors.As(err, &analysisLimit) {
		err = errors.Join(search.ErrIndexIncomplete, err)
	}
	result.Stats, result.BackendError = stats, err
	if err != nil {
		return result
	}
	if len(ranked) == 0 && reserveWorkspace != nil {
		result.Hits = []*pb.SearchHit{}
		return result
	}
	pageBytes, err := pinned.projectRanks(ctx, spec, ranked, reserveWorkspace, &result)
	result.BackendError = err
	if err == nil && usedWorkspace {
		result.Settle = func(keepPage bool) error {
			if !keepPage {
				return workspace.Finish(0)
			}
			return workspace.Finish(pageBytes)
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
		lineage := view.Lineage()
		changes := input.changes(ctx, previous, reader.maxChangeBytes, reader.maxChangeKeys)
		current, err := index.AdvanceDiskBaseWithWorkspace(ctx, input.source, func(emit func(search.DiskDocument, error) bool) {
			// Derived preparation and the Graph selector consume the
			// materialized changes and the source witness, not this view.
			defer func() { _ = view.Close() }()
			changes(emit)
		}, budget)
		if err != nil {
			return err
		}
		selectionCtx := ctx
		if current != index {
			retry = &tarpSearchAdvanceSelection{before: before, after: ref, lineage: lineage, index: current}
			if deadline, ok := ctx.Deadline(); ok {
				// The committed footer has superseded the selected one. The
				// owned refresh can finish within its original deadline
				// during shutdown. Close joins it before closing either DB.
				var cancel context.CancelFunc
				selectionCtx, cancel = context.WithDeadline(context.WithoutCancel(ctx), deadline)
				defer cancel()
			}
		}
		if err := selectTarpSearchBaseWithRetry(selectionCtx, graph, derived, ref, nil, reader.commitGraph,
			analyzer, scorer, reader.maxChangeBytes, reader.maxChangeKeys, opts...); err != nil {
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
