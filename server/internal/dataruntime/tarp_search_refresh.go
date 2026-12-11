package dataruntime

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
)

// tarpSearchRefresh owns the derived database for one selected Graph
// runtime. Only this worker advances, builds, or retires bases.
type tarpSearchRefresh struct {
	relay          *tarpRelay
	derived        atomic.Pointer[tarpstorage.SearchDB] // worker-owned, shared with storage observations
	config         tarpSearchStartup
	directory      string
	storageOptions tarp.Options

	active          uint64
	pending         uint64                      // one unconfirmed build or obsolete base awaiting proof
	advanceRetry    *tarpSearchAdvanceSelection // one confirmed same-ID footer waiting for Graph
	cleanupAfter    uint64
	cleanupDone     bool
	startupSelected uint64 // protected by the sweep until a replacement is confirmed

	cancel context.CancelFunc
	done   chan struct{}
}

// StartDiskSearch opens the owned derived index before request admission.
func (r *ServingRuntime) StartDiskSearch(ctx context.Context, directory string, positions bool, limits search.SearchAnalysisLimits, project func(string, *pb.Vertex) search.Document) error {
	return r.StartDiskSearchWithBudgets(ctx, directory, positions, limits, project, tarpstorage.Budgets{})
}

// StartDiskSearchWithBudgets applies the same options on startup and deferred open.
func (r *ServingRuntime) StartDiskSearchWithBudgets(ctx context.Context, directory string, positions bool, limits search.SearchAnalysisLimits, project func(string, *pb.Vertex) search.Document, budgets tarpstorage.Budgets) error {
	if r == nil || r.tarp == nil || r.tarp.searchRefresh != nil || r.closed.Load() {
		return errTarpSearchCut
	}
	storageOptions, err := budgets.SearchOptions()
	if err != nil {
		return err
	}
	if err := r.tarp.ensureTarpSearchSource(ctx); err != nil {
		return err
	}
	options := []search.IndexOption{search.WithAnalysisLimits(limits)}
	if positions {
		options = append(options, search.WithPositions())
	}
	config := tarpSearchStartup{
		corpus:         "vertices",
		fingerprint:    query.IndexFormatFingerprint(r.tarp.namespace, positions, limits),
		project:        project,
		analyzer:       search.NewScriptAwareAnalyzer(),
		scorer:         search.DefaultLexicalScorer(),
		options:        options,
		maxChangeBytes: searchJournalMaxBytes,
		maxChangeKeys:  searchJournalMaxKeys,
		lazyBoot:       true,
	}
	const startupAttempt = 2 * time.Second
	startupCtx, cancel := context.WithTimeout(ctx, startupAttempt)
	derived, err := tarpstorage.OpenSearch(startupCtx, directory, storageOptions)
	var id uint64
	if err == nil {
		id, err = r.tarp.openDiskSearch(startupCtx, derived, config)
	}
	cancel()
	if ctx.Err() != nil {
		if derived != nil {
			return errors.Join(ctx.Err(), derived.Close())
		}
		return ctx.Err()
	}
	if err != nil {
		if !errors.Is(err, search.ErrIndexIncomplete) && !errors.Is(err, context.DeadlineExceeded) {
			slog.Warn("Tarp Search startup deferred", "error", err)
		}
		r.tarp.diskSearch = &tarpDiskSearchReader{
			project: project, maxChangeBytes: config.maxChangeBytes, maxChangeKeys: config.maxChangeKeys,
		}
		r.tarp.trackSearch = true
	}
	r.tarp.diskAdmission = true
	r.startSearchWorker(derived, config, id, directory, storageOptions, 50*time.Millisecond, startupAttempt)
	return nil
}

// startOwnedDiskSearch takes ownership of derived only on success. Call before
// admitting requests. The startup context bounds startup, not the worker's
// lifetime. Close cancels and joins it before closing Graph.
func (r *ServingRuntime) startOwnedDiskSearch(ctx context.Context, derived *tarpstorage.SearchDB, config tarpSearchStartup, interval, attempt time.Duration) error {
	if r == nil || r.tarp == nil || r.tarp.searchRefresh != nil || r.closed.Load() || interval <= 0 || attempt <= 0 {
		return errTarpSearchCut
	}
	config.options = slices.Clone(config.options)
	id, err := r.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		return err
	}
	r.startSearchWorker(derived, config, id, "", tarp.Options{}, interval, attempt)
	return nil
}

func (r *ServingRuntime) startSearchWorker(derived *tarpstorage.SearchDB, config tarpSearchStartup, id uint64, directory string, storageOptions tarp.Options, interval, attempt time.Duration) {
	workerCtx, cancel := context.WithCancel(context.Background())
	worker := &tarpSearchRefresh{
		relay: r.tarp, config: config, active: id,
		directory: directory, storageOptions: storageOptions, cancel: cancel, done: make(chan struct{}),
	}
	worker.derived.Store(derived)
	r.tarp.diskSearch.commitGraph = r.Executor().commitTarpSearchGraphRows
	r.tarp.searchRefresh = worker
	go worker.run(workerCtx, interval, attempt)
}

func (w *tarpSearchRefresh) run(ctx context.Context, interval, attempt time.Duration) {
	defer close(w.done)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	delay, ceiling := interval, max(interval, attempt)
	var lastFailure string
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			refreshCtx, cancel := context.WithTimeout(ctx, attempt)
			err := w.refreshWithin(refreshCtx, ctx)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				lastFailure = ""
				delay = interval
			} else {
				if failure := err.Error(); failure != lastFailure && !errors.Is(err, errTarpSearchGraphCommitDeferred) {
					slog.Warn("Tarp Search refresh deferred", "error", err)
					lastFailure = failure
				}
				if delay < ceiling/2 {
					delay *= 2
				} else {
					delay = ceiling
				}
			}
			timer.Reset(delay)
		}
	}
}

func (w *tarpSearchRefresh) stop() {
	w.cancel()
	<-w.done
}

func (w *tarpSearchRefresh) closeDerived() error {
	reader := w.relay.diskSearch
	reader.mu.Lock()
	defer reader.mu.Unlock()
	reader.base.Store(nil)
	if db := w.derived.Swap(nil); db != nil {
		return db.Close()
	}
	return nil
}

func (w *tarpSearchRefresh) readGraph(ctx context.Context) (*graphstore.ReadView, error) {
	view, err := w.relay.db.Read()
	if err != nil {
		return nil, err
	}
	_, err = readTarpSearchCut(ctx, view.Snapshot, view.Generation)
	if err == nil {
		return view, nil
	}
	_ = view.Close()
	if !errors.Is(err, tarp.ErrNotFound) {
		return nil, err
	}
	// Initialize a missing Search source from the committed Graph relay.
	// Borrow the base selector's admission because this advances Graph revision.
	release, err := w.relay.diskSearch.holdAdmission(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := w.relay.diskSearch.commitGraph.run(ctx, func() error { return w.relay.ensureTarpSearchSource(ctx) }); err != nil {
		return nil, err
	}
	return w.relay.db.Read()
}

func (w *tarpSearchRefresh) refreshWithin(ctx, rebuildCtx context.Context) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	derived := w.derived.Load()
	if derived == nil {
		var err error
		derived, err = tarpstorage.OpenSearch(rebuildCtx, w.directory, w.storageOptions)
		if err != nil {
			return err
		}
		w.derived.Store(derived)
	}
	defer func() {
		if w.directory != "" && (errors.Is(err, tarp.ErrNoSpace) || errors.Is(err, tarp.ErrUnhealthy)) {
			err = errors.Join(err, w.releaseUnhealthyDerived(ctx, derived))
		}
	}()
	if retry := w.advanceRetry; retry != nil {
		err := w.resumeAdvance(ctx, retry)
		if err == nil {
			w.advanceRetry = nil
			slog.Info("Tarp Search resumed committed advance", "base_id", retry.after.ID,
				"previous_sequence", retry.before.Source.Sequence, "selected_sequence", retry.after.Source.Sequence)
			if err := w.relay.diskSearch.reclaimChanges(ctx, w.relay.db, retry.after); err != nil {
				return err
			}
			return w.reclaimAbandonedBase(ctx)
		}
		if ctx.Err() != nil || errors.Is(err, tarp.ErrUnhealthy) ||
			(!errors.Is(err, errTarpSearchCut) && !errors.Is(err, search.ErrBudgetExceeded)) {
			return err
		}
		// The cut or derived proof no longer permits this same-ID footer.
		// Continue through ordinary certification and replacement.
		w.advanceRetry = nil
	}
	return w.refreshSelectedGraph(ctx, rebuildCtx)
}

func (w *tarpSearchRefresh) releaseUnhealthyDerived(ctx context.Context, derived *tarpstorage.SearchDB) error {
	// Both databases use Tarp. Only withdraw the derived handle if that
	// handle requires reopen, and let healthy space refusals retry in place.
	pin, err := derived.Snapshot()
	if err == nil {
		return pin.Close()
	}
	if !errors.Is(err, tarp.ErrUnhealthy) {
		return nil
	}
	reader := w.relay.diskSearch
	return reader.publishBase(ctx, func() error {
		reader.base.Store(nil)
		reader.badBase.Store(nil)
		w.derived.Store(nil)
		// The next attempt certifies the durable Graph reference and checks
		// the sidecar inventory again. In-memory proofs held the old handle.
		w.active, w.pending, w.startupSelected = 0, 0, 0
		w.advanceRetry = nil
		w.cleanupAfter, w.cleanupDone = 0, false
		return derived.Close()
	})
}

func (w *tarpSearchRefresh) refreshSelectedGraph(ctx, rebuildCtx context.Context) error {
	view, err := w.readGraph(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = view.Close() }()
	input, err := captureTarpDiskSearchInput(ctx, view, w.config.corpus, w.config.fingerprint, time.Now(), w.config.project)
	if err != nil {
		return err
	}
	retire, err := w.resolvePending(ctx, view)
	if err != nil {
		return err
	}
	if retire {
		// Graph replacement can drop a selector, but only this worker can
		// select a Search base. Retire without holding the Graph cut, then
		// recapture before using its source or selector.
		if err := view.Close(); err != nil {
			return err
		}
		if err := search.RetireDiskBase(ctx, w.derived.Load(), w.pending); err != nil {
			return err
		}
		w.pending = 0
		return w.refreshSelectedGraph(ctx, rebuildCtx)
	}
	ref, err := readTarpSearchBaseRef(ctx, view)
	if err != nil && !errors.Is(err, tarp.ErrNotFound) && !errors.Is(err, errTarpSearchCut) {
		return err
	}
	derived := w.derived.Load()
	reader := w.relay.diskSearch
	selected := reader.base.Load()
	if selected == nil && w.active == 0 && ref.ID != 0 {
		id, index, err := reusableTarpSearchBase(ctx, view, input, derived, w.config)
		if err != nil && !errors.Is(err, search.ErrIndexIncomplete) {
			return err
		}
		if index != nil {
			w.active = id
			reader.base.Store(index)
			selected = index
		}
	}
	certified := selected != nil && selected.BaseID() == ref.ID && sameTarpDiskSource(selected.Source(), ref.Source) &&
		ref.Source.Epoch == input.source.Epoch
	if !certified || reader.badBase.Load() == selected {
		reader.base.Store(nil)
		if certified {
			reader.badBase.CompareAndSwap(selected, nil)
		}
		if !w.cleanupDone {
			// Release the Graph pin while retiring an abandoned base. Once
			// cleanup completes, recapture the cut before building from it.
			_ = view.Close()
			if err := w.reclaimAbandonedBase(ctx); err != nil || !w.cleanupDone {
				return err
			}
			return w.refreshSelectedGraph(ctx, rebuildCtx)
		}
		return w.rebuild(rebuildCtx, input, ref.ID)
	}
	// The incremental publisher will admit its own cut. Do not retain
	// this view while waiting for mutation admission or the Graph writer.
	_ = view.Close()
	if input.changeCut.first <= ref.Source.Sequence {
		// Reclamation may have stopped at the previous attempt deadline.
		// Retry it even if no new graph change or deadline will advance B.
		if err := reader.reclaimChanges(ctx, w.relay.db, ref); err != nil {
			return err
		}
	}
	published, retry, err := reader.advance(ctx, w.relay.db, derived, selected.BaseID(), w.config.analyzer, w.config.scorer, search.Budget{}, w.config.options...)
	if retry != nil {
		w.advanceRetry = retry
		return err
	}
	if err == nil {
		if published.ID != 0 {
			if err := reader.reclaimChanges(ctx, w.relay.db, published); err != nil {
				return err
			}
		}
		return w.reclaimAbandonedBase(ctx)
	}
	if ctx.Err() != nil || errors.Is(err, errTarpSearchGraphCommitDeferred) {
		return err
	}
	// The same immutable base cannot advance through a suffix exceeding
	// these work limits. Rebuild from the bounded Graph stream instead.
	if errors.Is(err, search.ErrBudgetExceeded) || errors.Is(err, errTarpSearchCut) {
		return w.rebuildSelected(rebuildCtx, ref)
	}
	if _, openErr := search.OpenDiskIndex(ctx, derived, ref.ID, ref.Source, w.config.analyzer, w.config.scorer, w.config.options...); isDerivedSearchFault(openErr) {
		reader.base.CompareAndSwap(selected, nil)
		return w.rebuildSelected(rebuildCtx, ref)
	}
	return err
}

// An advance can fail after a new Graph revision is selected. Rebuild from
// a fresh immutable cut only if it still names the base whose advance failed.
func (w *tarpSearchRefresh) rebuildSelected(ctx context.Context, expected tarpSearchBaseRef) error {
	if err := w.reclaimAbandonedBase(ctx); err != nil || !w.cleanupDone {
		return err
	}
	view, err := w.relay.db.Read()
	if err != nil {
		return err
	}
	defer func() { _ = view.Close() }()
	ref, err := readTarpSearchBaseRef(ctx, view)
	if errors.Is(err, tarp.ErrNotFound) {
		return errTarpSearchCut
	}
	if err != nil {
		return err
	}
	if ref.ID != expected.ID || !sameTarpDiskSource(ref.Source, expected.Source) {
		return errTarpSearchCut
	}
	input, err := captureTarpDiskSearchInput(ctx, view, w.config.corpus, w.config.fingerprint, time.Now(), w.config.project)
	if err != nil {
		return err
	}
	if input.source.Epoch != ref.Source.Epoch {
		return errTarpSearchCut
	}
	return w.rebuild(ctx, input, ref.ID)
}

func (w *tarpSearchRefresh) resumeAdvance(ctx context.Context, retry *tarpSearchAdvanceSelection) error {
	reader := w.relay.diskSearch
	return reader.publishBase(ctx, func() error {
		// Verify the exact footer seal, then use the ordinary selector proof
		// against the retained Graph journal. The original index handle
		// shares the reader limit with already pinned views of this base.
		pin, err := retry.index.PinAdmission(ctx)
		if err != nil {
			if errors.Is(err, search.ErrIndexIncomplete) && !errors.Is(err, tarp.ErrUnhealthy) {
				return errors.Join(errTarpSearchCut, err)
			}
			return err
		}
		defer func() { _ = pin.Close() }()
		if err := selectTarpSearchBaseWithRetry(ctx, w.relay.db, w.derived.Load(), retry.after, retry, reader.commitGraph,
			w.config.analyzer, w.config.scorer, w.config.maxChangeBytes, w.config.maxChangeKeys, w.config.options...); err != nil {
			return err
		}
		previous := reader.base.Swap(retry.index)
		if previous != nil {
			reader.badBase.CompareAndSwap(previous, nil)
		}
		return nil
	})
}

// Retire one abandoned startup base with rows per turn, or a bounded batch of
// marker-only bases, before allocating another.
// Only this worker can select a base. Graph replacement can discard a
// selector while retirement runs but cannot select an abandoned base.
func (w *tarpSearchRefresh) reclaimAbandonedBase(ctx context.Context) error {
	if w.cleanupDone {
		return nil
	}
	derived := w.derived.Load()
	for {
		id, err := search.NextDiskBase(ctx, derived, w.cleanupAfter)
		if err != nil {
			return err
		}
		if id == 0 {
			w.cleanupDone = true
			return nil
		}
		if id == w.active || id == w.pending {
			w.cleanupAfter = id
			continue
		}
		view, err := w.relay.db.Read()
		if err != nil {
			return err
		}
		ref, err := readTarpSearchBaseRef(ctx, view)
		if errors.Is(err, tarp.ErrNotFound) {
			err = nil
		}
		if err := errors.Join(err, view.Close()); err != nil {
			return err
		}
		if id == ref.ID {
			w.startupSelected = id
			w.cleanupAfter = id
			continue
		}
		after, err := search.SweepDiskBase(ctx, derived, id, w.active, w.pending, ref.ID)
		if err != nil {
			return err
		}
		w.cleanupAfter = after
		return nil
	}
}

// resolvePending adopts a proven selection or reports that the pending base
// can be retired. A selector read failure leaves it untouched.
func (w *tarpSearchRefresh) resolvePending(ctx context.Context, graph *graphstore.ReadView) (retire bool, err error) {
	if w.pending == 0 {
		return false, nil
	}
	ref, err := readTarpSearchBaseRef(ctx, graph)
	if err != nil && !errors.Is(err, tarp.ErrNotFound) {
		return false, err
	}
	if err != nil || ref.ID != w.pending {
		return true, nil
	}
	// An earlier Graph selector commit may have returned an uncertain
	// outcome. Reopen exactly what Graph names before any retirement.
	selected, err := openSelectedTarpSearchBase(ctx, graph, w.derived.Load(), w.config.analyzer, w.config.scorer, w.config.options...)
	if err != nil {
		return false, err
	}
	old := w.active
	w.active, w.pending = ref.ID, 0
	if old != ref.ID {
		w.pending = old
	}
	w.relay.diskSearch.base.Store(selected)
	return false, nil
}

func (w *tarpSearchRefresh) rebuild(ctx context.Context, input tarpDiskSearchInput, selectedID uint64) error {
	if w.pending != 0 {
		// Preserve a finite amount of staging after ambiguous selection or
		// retirement. Do not allocate another generation until it is resolved.
		return search.ErrIndexIncomplete
	}
	derived := w.derived.Load()
	id, err := reserveTarpSearchBase(ctx, derived, selectedID)
	if err != nil {
		return err
	}
	if w.active == 0 {
		// A Graph replacement can drop the startup selector before this build
		// captures its source. The sweep protected that old base either way.
		w.active = w.startupSelected
	}
	w.pending = id
	if err := input.build(ctx, derived, id, w.config.analyzer, w.config.options...); err != nil {
		return err
	}
	reader := w.relay.diskSearch
	ref := tarpSearchBaseRef{ID: id, Source: input.source}
	if err := reader.publishBase(ctx, func() error {
		if err := selectTarpSearchBaseWithRetry(ctx, w.relay.db, derived, ref, nil, reader.commitGraph, w.config.analyzer, w.config.scorer,
			w.config.maxChangeBytes, w.config.maxChangeKeys, w.config.options...); err != nil {
			return err
		}
		selected, err := search.OpenDiskIndex(ctx, derived, id, ref.Source, w.config.analyzer, w.config.scorer, w.config.options...)
		if err != nil {
			return err
		}
		w.active, w.pending = id, w.active
		reader.base.Store(selected)
		return nil
	}); err != nil {
		return err
	}
	return reader.reclaimChanges(ctx, w.relay.db, ref)
}
