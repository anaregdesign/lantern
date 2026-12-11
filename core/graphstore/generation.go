package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// Writer queues mixed mutations. A *tarp.WriteBatch implements Writer.
type Writer interface {
	Put(key, value []byte)
	Delete(key []byte)
}

var (
	// ErrGenerationChanged indicates a foreground commit since staging began.
	ErrGenerationChanged = errors.New("graphstore: active state changed during generation install")
	// ErrGenerationBusy means another install owns this DB's staging slot.
	ErrGenerationBusy = errors.New("graphstore: generation install in progress")
	// ErrSnapshotReclaimPending means a previous Snapshot's inactive range still owns the managed slot.
	ErrSnapshotReclaimPending = errors.New("graphstore: Snapshot generation reclamation in progress")
	// ErrGenerationClosed means the staging handle was published or aborted.
	ErrGenerationClosed = errors.New("graphstore: generation install is closed")
	// ErrGenerationGraphSealed means verification has frozen the hidden Graph.
	ErrGenerationGraphSealed = errors.New("graphstore: staged Graph is sealed")
	// ErrGenerationGraphUnverified means a frozen Graph did not pass verification.
	ErrGenerationGraphUnverified = errors.New("graphstore: sealed Graph is not verified")
)

// Generation owns an unpublished replacement image. Writes to the active graph
// can continue while it is assembled. A stale image cannot replace newer state.
type Generation struct {
	db                                      *DB
	id, baseRevision                        uint64
	graphSeal                               generationGraphSeal  // guarded by db.mu
	graphNormalizedAt                       *time.Time           // guarded by db.mu; immutable once set
	sourceCensusReady, sourceCensusBuilding bool                 // guarded by db.mu
	frozenService                           serviceFamilySet     // guarded by db.mu
	verifiedService                         serviceFamilySet     // guarded by db.mu
	retiredD4Inherited                      bool                 // guarded by db.mu
	retiredD4Import                         retiredD4ImportState // guarded by db.mu
}

// ID returns the physical generation assigned to this image.
func (g *Generation) ID() uint64 { return g.id }

// Database identifies the owner that a successful publication will serve.
func (g *Generation) Database() *DB { return g.db }

// ServicePrefix returns the ordered prefix for the caller's private service
// records. Append a family byte and its key components before storing.
// Family 249 and families 251 through 255 are reserved for GraphStore.
func ServicePrefix(generation uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{'S'}, generation)
}

func generationMarker(id uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{'M'}, id)
}

const snapshotGenerationMarker = "S"

func readSnapshotGeneration(ctx context.Context, snap *tarp.Snapshot, head manifest) (uint64, error) {
	var managed uint64
	keys := snap.KeysPrefix(ctx, []byte{'M'})
	for row, err := range rowcodec.ScanSized(ctx, snap, keys, func(width int64) error {
		if width != 0 && width != int64(len(snapshotGenerationMarker)) {
			return ErrInvalidManifest
		}
		return nil
	}) {
		if err != nil {
			return 0, err
		}
		if len(row.Value) == 0 {
			continue
		}
		if string(row.Value) != snapshotGenerationMarker || managed != 0 || len(row.Key) != 9 {
			return 0, ErrInvalidManifest
		}
		managed = binary.BigEndian.Uint64(row.Key[1:])
		if managed == 0 || managed == head.active || managed > head.allocated {
			return 0, ErrInvalidManifest
		}
	}
	return managed, ctx.Err()
}

// BeginGeneration durably reserves a fresh key range. A crash leaves an
// unreferenced range for Reclaim; its identifier will never be reused.
func (db *DB) BeginGeneration() (*Generation, error) {
	return db.BeginGenerationContext(context.Background())
}

// BeginGenerationContext reserves a fresh range for a live install. If
// cancellation arrives during the durable marker write, reclamation owns the
// unused range and the caller never acquires the staging slot.
func (db *DB) BeginGenerationContext(ctx context.Context) (*Generation, error) {
	return db.beginGeneration(ctx, false)
}

// BeginSnapshotGenerationContext reserves one managed Snapshot slot. An
// abandoned candidate or its predecessor after selection holds the slot until
// pin-safe logical reclamation finishes, including across process restart.
func (db *DB) BeginSnapshotGenerationContext(ctx context.Context) (*Generation, error) {
	return db.beginGeneration(ctx, true)
}

// PrepareSnapshotGeneration checks admission before a replay that can change
// its live projection. It retries one reclaim chunk and reserves no range.
func (db *DB) PrepareSnapshotGeneration(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.checkGenerationAdmissionLocked(ctx, true)
}

func (db *DB) checkGenerationAdmissionLocked(ctx context.Context, managedSnapshot bool) error {
	if err := db.available(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if db.staging != nil {
		return ErrGenerationBusy
	}
	if db.sourceCandidate != nil {
		return ErrSourceRetirementPending
	}
	if db.head.allocated == math.MaxUint64 {
		return errors.New("graphstore: exhausted generation IDs")
	}
	if reserved := db.snapshotGeneration.Load(); managedSnapshot && reserved != 0 {
		db.requestReclamation()
		if _, err := db.reclaimChunk(ctx, reserved); err != nil {
			return err
		}
		if db.snapshotGeneration.Load() != 0 {
			return ErrSnapshotReclaimPending
		}
	}
	return ctx.Err()
}

func (db *DB) beginGeneration(ctx context.Context, managedSnapshot bool) (*Generation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.checkGenerationAdmissionLocked(ctx, managedSnapshot); err != nil {
		return nil, err
	}
	db.interruptKeyOrder()
	next := db.head
	next.allocated++
	var batch tarp.WriteBatch
	var marker []byte
	if managedSnapshot {
		marker = []byte(snapshotGenerationMarker)
	}
	batch.Put(generationMarker(next.allocated), marker)
	if err := db.commit(next, &batch); err != nil {
		return nil, err
	}
	if managedSnapshot {
		db.snapshotGeneration.Store(next.allocated)
	}
	if err := ctx.Err(); err != nil {
		db.requestReclamation()
		return nil, err
	}
	g := &Generation{db: db, id: next.allocated, baseRevision: next.revision}
	db.staging = g
	return g, nil
}

type generationWriter struct {
	id           uint64
	batch        tarp.WriteBatch
	bytes        uint64
	err          error
	graph        bool
	sources      bool
	sourceCensus bool
	service      serviceFamilySet
	retiredD4    map[uint32]RetiredD4Cell
}

// Keep a generation chunk bounded independently of Tarp's physical segment target.
const maxGenerationChunkBytes = 128<<20 - 64

func (w *generationWriter) accepts(key, value []byte) bool {
	if w.err != nil {
		return false
	}
	if len(key) < 10 || (key[0] != rowcodec.GraphDomain && key[0] != 'S') || binary.BigEndian.Uint64(key[1:9]) != w.id {
		w.err = errors.New("graphstore: staged key outside its generation")
		return false
	}
	if key[0] == rowcodec.GraphDomain && key[9] == rowcodec.SourceRetirementFamily {
		w.err = fmt.Errorf("%w: hidden generation cannot stage Source retirement debt", ErrInvalidManifest)
		return false
	}
	if w.batch.Len() >= tarp.MaxWriteBatchEntries {
		w.err = fmt.Errorf("graphstore: too many operations in generation chunk: %w", tarp.ErrTooLarge)
		return false
	}
	cost := uint64(len(key)) + uint64(len(value)) + 48
	if cost > uint64(maxRecordBytes) || cost > maxGenerationChunkBytes-w.bytes {
		w.err = fmt.Errorf("graphstore: oversized generation chunk: %w", tarp.ErrTooLarge)
		return false
	}
	w.bytes += cost
	if key[0] == rowcodec.GraphDomain {
		w.graph = true
		w.sources = w.sources || key[9] == rowcodec.EdgeFamily || key[9] == rowcodec.SourceFamily
	} else {
		family := key[9]
		w.service.add(family)
		w.graph = w.graph || family == vertexTombstoneRevisionFamily ||
			family == contributionTombstoneRevisionFamily || family == edgeTombstoneRevisionFamily ||
			family == edgeFloorCensusFamily
	}
	return true
}
func (w *generationWriter) Put(key, value []byte) {
	if w.err == nil {
		w.err = rejectDirectRetiredD4Edit(key)
	}
	if w.accepts(key, value) {
		w.batch.Put(key, value)
	}
}
func (w *generationWriter) Delete(key []byte) {
	if w.err == nil {
		w.err = rejectDirectRetiredD4Edit(key)
	}
	if w.accepts(key, nil) {
		w.batch.Delete(key)
	}
}

// Apply durably writes one bounded chunk into the hidden generation. The
// caller owns framing/validation and may start a new chunk on a definite
// size error. No iteration order is implied across concurrent callers.
func (g *Generation) Apply(prepare func(uint64, Writer) error) error {
	return g.ApplyContext(context.Background(), prepare)
}

// ApplyContext checks the reserved base and cancellation before calling prepare.
// Cancellation before the write discards the staged chunk. Once the write
// starts, its actual storage result determines the outcome.
func (g *Generation) ApplyContext(ctx context.Context, prepare func(uint64, Writer) error) error {
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return err
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	writer := generationWriter{id: g.id}
	if err := prepare(g.id, &writer); err != nil {
		return err
	}
	if writer.err != nil {
		return writer.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.applyWriterLocked(ctx, &writer)
}

// The caller holds db.mu and owns this generation.
func (g *Generation) applyWriterLocked(ctx context.Context, writer *generationWriter) error {
	if g.graphSeal != generationGraphOpen && writer.graph {
		return ErrGenerationGraphSealed
	}
	if g.frozenService.overlaps(writer.service) {
		return ErrGenerationServiceSealed
	}
	if writer.sources && g.sourceCensusBuilding != writer.sourceCensus {
		return ErrGenerationGraphUnverified
	}
	if err := g.mergeRetiredD4Locked(ctx, writer); err != nil {
		return err
	}
	if writer.batch.Len() == 0 {
		return nil
	}
	if err := g.db.apply(&writer.batch); err != nil {
		return err
	}
	if writer.sources && !writer.sourceCensus {
		g.sourceCensusReady = false
	}
	return nil
}

// Publish verifies the immutable active and staged state under the writer
// gate, then atomically switches the head. Supply validation for application
// evidence such as the origin vector, footer, cut, and local admission.
func (g *Generation) Publish(ctx context.Context, validate func(active, staged uint64, snap *tarp.Snapshot) error) error {
	if err := g.InheritRetiredD4(ctx); err != nil {
		return err
	}
	if err := g.buildSourceCensus(ctx); err != nil {
		return err
	}
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	return g.publishLocked(ctx, validate, nil)
}

// PublishWithVertexTombstoneWitness verifies the applied D4 witness against
// the active cut and returns the selected image's witness on success. It is
// read before the marker changes on the same exact cut as validate.
func (g *Generation) PublishWithVertexTombstoneWitness(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected VertexTombstoneWitness,
) (VertexTombstoneWitness, error) {
	published, err := g.PublishWithTombstoneWitnesses(ctx, validate, TombstoneWitnesses{Vertex: expected})
	return published.Vertex, err
}

// PublishWithTombstoneWitnesses returns the certified projections of the
// selected Graph and verifies the applied owner before committing selection.
func (g *Generation) PublishWithTombstoneWitnesses(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected TombstoneWitnesses,
) (TombstoneWitnesses, error) {
	return g.PublishWithSelectionWitness(ctx, validate, expected, nil)
}

// PublishWithSelectionWitness runs beforeSelect with both exact local cuts
// under the writer gate, after selection validation and before commit. The
// callback must not acquire the GraphStore writer. Its error leaves the
// hidden generation available to the caller.
func (g *Generation) PublishWithSelectionWitness(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected TombstoneWitnesses,
	beforeSelect func(GenerationSelectionWitness) error,
) (TombstoneWitnesses, error) {
	if err := g.InheritRetiredD4(ctx); err != nil {
		return TombstoneWitnesses{}, err
	}
	if err := g.buildSourceCensus(ctx); err != nil {
		return TombstoneWitnesses{}, err
	}
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	var selected TombstoneWitnesses
	if err := g.publishLocked(ctx, g.tombstoneSelection(ctx, validate, expected, &selected), beforeSelect); err != nil {
		return TombstoneWitnesses{}, err
	}
	return selected, nil
}

func (g *Generation) tombstoneSelection(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected TombstoneWitnesses, selected *TombstoneWitnesses,
) func(active, staged uint64, snap *tarp.Snapshot) error {
	db := g.db
	return func(active, staged uint64, snap *tarp.Snapshot) error {
		if expected.Vertex.Certified() {
			revision, err := readVertexTombstoneRevision(ctx, snap, active)
			if err != nil {
				return err
			}
			if found := db.vertexTombstoneWitness(db.lineage, revision); expected.Vertex != found {
				return fmt.Errorf("%w: Vertex tombstone selector cut differs from applied witness", ErrInvalidRow)
			}
		}
		revision, err := readVertexTombstoneRevision(ctx, snap, staged)
		if err != nil {
			return err
		}
		selected.Vertex = db.vertexTombstoneWitness(staged, revision)
		if expected.Vertex.Certified() && !selected.Vertex.Certified() {
			return fmt.Errorf("%w: selected Graph has no Vertex tombstone revision", ErrInvalidRow)
		}
		if expected.Contribution.Certified() {
			index := tombstoneDeadlineIndexes[contributionDeadlineIndex]
			revision, err := index.revision(ctx, snap, active)
			if err != nil {
				return err
			}
			if db.contributionTombstoneWitness(db.lineage, revision) != expected.Contribution {
				return fmt.Errorf("%w: Contribution tombstone selector cut differs from applied witness", ErrInvalidRow)
			}
			revision, err = index.revision(ctx, snap, staged)
			if err != nil {
				return err
			}
			selected.Contribution = db.contributionTombstoneWitness(staged, revision)
			if !selected.Contribution.Certified() {
				return fmt.Errorf("%w: selected Graph has no Contribution tombstone revision", ErrInvalidRow)
			}
		}
		if expected.Edge.Certified() {
			before, err := db.readEdgeFloorWitness(ctx, snap, active, db.lineage)
			if err != nil {
				return err
			}
			if before != expected.Edge {
				return fmt.Errorf("%w: Edge floor selector cut differs from applied witness", ErrInvalidRow)
			}
			selected.Edge, err = db.readEdgeFloorWitness(ctx, snap, staged, staged)
			if err != nil {
				return err
			}
			if !selected.Edge.Certified() {
				return fmt.Errorf("%w: selected Graph has no Edge tombstone revision", ErrInvalidRow)
			}
		}
		if validate != nil {
			return validate(active, staged, snap)
		}
		return nil
	}
}

func (g *Generation) publishLocked(ctx context.Context, validate func(active, staged uint64, snap *tarp.Snapshot) error,
	beforeSelect func(GenerationSelectionWitness) error,
) error {
	db := g.db
	if db.sourceCandidate != nil {
		return ErrSourceRetirementPending
	}
	if err := db.available(); err != nil {
		return err
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	if g.graphSeal == generationGraphFrozen || !g.sourceCensusReady {
		return ErrGenerationGraphUnverified
	}
	if !g.retiredD4Inherited || g.retiredD4Import != retiredD4ImportIdle || g.frozenService != g.verifiedService {
		return ErrGenerationServiceUnverified
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	if g.graphSeal != generationGraphVerified {
		if err := verifyTombstoneDeadlines(ctx, snap, g.id, true); err != nil {
			return err
		}
	}
	if err := verifySelectedEdgeDeadlines(ctx, snap, db.head.active, g.id); err != nil {
		return err
	}
	if validate != nil {
		if err := validate(db.head.active, g.id, snap); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next, err := nextGenerationManifest(db.head, g.id)
	if err != nil {
		return err
	}
	if beforeSelect != nil {
		witness, err := db.generationSelectionWitnessLocked(ctx, snap, next)
		if err != nil {
			return err
		}
		if err := beforeSelect(witness); err != nil {
			return err
		}
	}
	return db.selectGenerationLocked(next)
}

func nextGenerationManifest(before manifest, staged uint64) (manifest, error) {
	next := before
	if err := next.advance(); err != nil {
		return manifest{}, err
	}
	next.active = staged
	return next, nil
}

func (db *DB) selectGenerationLocked(next manifest) error {
	// A read can pin either manifest during the commit. Keep both lineage
	// choices until the commit returns and any in-flight read has classified
	// its cut. The writer gate prevents a concurrent publication.
	db.pinMu.Lock()
	db.publishing = next.active
	db.pinMu.Unlock()
	var batch tarp.WriteBatch
	managedSnapshot := db.snapshotGeneration.Load() == next.active
	predecessor := db.head.active
	if managedSnapshot {
		// Transfer the slot in the same transaction as the selector. A pin
		// can retain the predecessor even after the selected cut moves.
		batch.Put(generationMarker(next.active), nil)
		batch.Put(generationMarker(predecessor), []byte(snapshotGenerationMarker))
	}
	err := db.commit(next, &batch)
	db.pinMu.Lock()
	if err == nil {
		db.lineage = next.active
	}
	db.publishing = 0
	db.pinMu.Unlock()
	if err != nil {
		return err
	}
	if managedSnapshot {
		db.snapshotGeneration.Store(predecessor)
	}
	db.staging = nil
	db.requestReclamation()
	return nil
}

// Abort relinquishes this handle. Its hidden rows can be reclaimed.
func (g *Generation) Abort() {
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.staging == g {
		db.staging = nil
		db.requestReclamation()
	}
}

// Reclaim deletes old and abandoned G/S rows in bounded batches. The current
// generation, an active install, and generations retained by ReadView remain
// intact. Cleanup is retryable following cancellation, disk pressure or crash.
func (db *DB) Reclaim(ctx context.Context) error {
	upper, err := db.reclaimMarkerEnd(ctx)
	if err != nil {
		return err
	}
	return db.reclaimMarkedGenerations(ctx, upper)
}

func (db *DB) reclaimMarkerEnd(ctx context.Context) ([]byte, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return nil, err
	}
	// Fix the end of this pass while allocation is locked. Markers created
	// later belong to the next pass scheduled by publication or abort.
	upper := append(generationMarker(db.head.allocated), 0)
	_, markerEnd := tarp.PrefixRange([]byte{'M'})
	for _, err := range db.raw.KeysRange(ctx, upper, markerEnd) {
		if err != nil {
			return nil, err
		}
		return nil, ErrInvalidManifest
	}
	return upper, ctx.Err()
}

func (db *DB) reclaimMarkedGenerations(ctx context.Context, upper []byte) error {
	pass := reclaimPass{db: db, upper: upper}
	for {
		done, err := pass.step(ctx)
		if done || err != nil {
			return err
		}
	}
}

// Caller holds the writer gate. The two range scans stop after one chunk;
// repeated calls seek directly to the first remaining row.
func (db *DB) reclaimChunk(ctx context.Context, id uint64) (bool, error) {
	if err := db.available(); err != nil {
		return false, err
	}
	if id == 0 || id > db.head.allocated {
		return false, ErrInvalidManifest
	}
	// The inactive locator still owns its retired Source pairs. Normal
	// generation cleanup can start after the dedicated owner clears it.
	if id == db.head.active || id == db.head.sourceRetirement || id == db.vertexFloorReplay || id == db.edgeFloorReplay ||
		(db.staging != nil && db.staging.id == id) {
		return true, nil
	}
	db.pinMu.Lock()
	_, pinned := db.pins[id]
	if pinned {
		db.retiredPins[id] = true
	}
	db.pinMu.Unlock()
	if pinned {
		return true, nil
	}
	snapshot, err := db.raw.Snapshot()
	if err != nil {
		return false, err
	}
	var batch tarp.WriteBatch
	complete, err := collectGenerationReclaimChunk(ctx, id, &batch, func(ctx context.Context, lower, upper []byte, check func(int) error) iter.Seq2[[]byte, error] {
		return tarpstorage.GraphRecords.Keys(ctx, snapshot, lower, upper, check)
	})
	// Release the index and DATA pin before applying deletes. The writer
	// gate still owns the chunk.
	if err := errors.Join(err, snapshot.Close()); err != nil {
		return false, err
	}
	if complete {
		batch.Delete(generationMarker(id))
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err = db.apply(&batch)
	if err == nil && complete && db.snapshotGeneration.Load() == id {
		db.snapshotGeneration.Store(0)
	}
	return complete, err
}

var errGenerationReclaimPageFull = errors.New("graphstore: generation reclaim page full")

func collectGenerationReclaimChunk(ctx context.Context, id uint64, batch *tarp.WriteBatch,
	keysRange func(context.Context, []byte, []byte, func(int) error) iter.Seq2[[]byte, error],
) (bool, error) {
	var total uint64
	admit := func(width int) error {
		if width < 10 {
			return ErrInvalidManifest
		}
		cost := uint64(width) + 48
		// Always admit the first legal row, even if it exceeds the byte target.
		if batch.Len() > 0 && (batch.Len() >= 256 || total+cost > 1<<20) {
			return errGenerationReclaimPageFull
		}
		total += cost
		return nil
	}
	for _, domain := range []byte{rowcodec.GraphDomain, 'S'} {
		prefix := binary.BigEndian.AppendUint64([]byte{domain}, id)
		lower, upper := tarp.PrefixRange(prefix)
		for key, err := range keysRange(ctx, lower, upper, admit) {
			if err == errGenerationReclaimPageFull {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if !bytes.HasPrefix(key, prefix) {
				return false, ErrInvalidManifest
			}
			batch.Delete(key)
		}
	}
	return true, nil
}

// StartMaintenance starts generation cleanup and idle key-ordered compaction
// for a serving DB. Inspection and staged restore can open a store without
// scheduling this work.
// Close stops the worker and joins it before releasing directory ownership.
func (db *DB) StartMaintenance() {
	db.StartMaintenanceWithApplicationTurn(nil)
}

// StartMaintenanceWithApplicationTurn also runs application maintenance on
// periodic ticks between reclaim chunks. The turn runs outside the GraphStore
// writer lock and shares its lifecycle. The caller must bound the work and
// honor cancellation.
func (db *DB) StartMaintenanceWithApplicationTurn(turn func(context.Context)) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed || db.cancelReclaim != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	db.cancelReclaim = cancel
	db.reclaimDone = make(chan struct{})
	sample := db.layoutSample()
	go db.reclaimLoop(ctx, sample, turn)
	if db.head.allocated > 1 || db.head.sourceRetirement != 0 {
		db.requestReclamation()
	}
}

func (db *DB) requestReclamation() {
	select {
	case db.reclaimSignal <- struct{}{}:
	default:
	}
}

func (db *DB) reclaimLoop(ctx context.Context, initial layoutSample, turn func(context.Context)) {
	defer close(db.reclaimDone)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	const minLayoutInputBytes = 128 << 20
	layout := newLayoutSchedule(initial, time.Now(), 2*time.Minute, minLayoutInputBytes)
	runReclaimWorker(ctx, db.reclaimSignal, ticker.C, db.startReclaimPass, func() {
		if ctx.Err() != nil {
			return
		}
		if turn != nil {
			turn(ctx)
		}
		// Date the actual observation after the application turn.
		db.maintainKeyOrder(ctx, time.Now(), &layout)
	})
}
