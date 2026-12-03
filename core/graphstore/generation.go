package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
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
	db               *DB
	id, baseRevision uint64
	graphSeal        generationGraphSeal // guarded by db.mu
	frozenService    serviceFamilySet    // guarded by db.mu
	verifiedService  serviceFamilySet    // guarded by db.mu
}

// ID returns the physical generation assigned to this image.
func (g *Generation) ID() uint64 { return g.id }

// Database identifies the owner that a successful publication will serve.
func (g *Generation) Database() *DB { return g.db }

// ServicePrefix returns the ordered prefix for the caller's private service
// records. Append a family byte and its key components before storing.
// Family 255 is reserved for GraphStore.
func ServicePrefix(generation uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{'S'}, generation)
}

func generationMarker(id uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{'M'}, id)
}

// BeginGeneration durably reserves a fresh key range. A crash leaves an
// unreferenced range for Reclaim; its identifier will never be reused.
func (db *DB) BeginGeneration() (*Generation, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return nil, err
	}
	if db.staging != nil {
		return nil, ErrGenerationBusy
	}
	if db.head.allocated == math.MaxUint64 {
		return nil, errors.New("graphstore: exhausted generation IDs")
	}
	db.interruptKeyOrder()
	next := db.head
	next.allocated++
	var batch tarp.WriteBatch
	batch.Put(generationMarker(next.allocated), nil)
	if err := db.commit(next, &batch); err != nil {
		return nil, err
	}
	g := &Generation{db: db, id: next.allocated, baseRevision: next.revision}
	db.staging = g
	return g, nil
}

type generationWriter struct {
	id      uint64
	batch   tarp.WriteBatch
	bytes   uint64
	err     error
	graph   bool
	service serviceFamilySet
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
	if w.accepts(key, value) {
		w.batch.Put(key, value)
	}
}
func (w *generationWriter) Delete(key []byte) {
	if w.accepts(key, nil) {
		w.batch.Delete(key)
	}
}

// Apply durably writes one bounded chunk into the hidden generation. The
// caller owns framing/validation and may start a new chunk on a definite
// size error. No iteration order is implied across concurrent callers.
func (g *Generation) Apply(prepare func(uint64, Writer) error) error {
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return err
	}
	if db.staging != g {
		return ErrGenerationClosed
	}
	writer := generationWriter{id: g.id}
	if err := prepare(g.id, &writer); err != nil {
		return err
	}
	if writer.err != nil {
		return writer.err
	}
	return g.applyWriterLocked(&writer)
}

// The caller holds db.mu and owns this generation.
func (g *Generation) applyWriterLocked(writer *generationWriter) error {
	if g.graphSeal != generationGraphOpen && writer.graph {
		return ErrGenerationGraphSealed
	}
	if g.frozenService.overlaps(writer.service) {
		return ErrGenerationServiceSealed
	}
	return g.db.apply(&writer.batch)
}

// Publish verifies the immutable active and staged state under the writer
// gate, then atomically switches the head. Supply validation for application
// evidence such as the origin vector, footer, cut, and local admission.
func (g *Generation) Publish(ctx context.Context, validate func(active, staged uint64, snap *tarp.Snapshot) error) error {
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	return g.publishLocked(ctx, validate)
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
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	var selected TombstoneWitnesses
	if err := g.publishLocked(ctx, g.tombstoneSelection(ctx, validate, expected, &selected)); err != nil {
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

func (g *Generation) publishLocked(ctx context.Context, validate func(active, staged uint64, snap *tarp.Snapshot) error) error {
	db := g.db
	if err := db.available(); err != nil {
		return err
	}
	if db.staging != g {
		return ErrGenerationClosed
	}
	if db.head.revision != g.baseRevision {
		return ErrGenerationChanged
	}
	if g.graphSeal == generationGraphFrozen {
		return ErrGenerationGraphUnverified
	}
	if g.frozenService != g.verifiedService {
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
	next := db.head
	if err := next.advance(); err != nil {
		return err
	}
	next.active = g.id
	// A read can pin either manifest during the commit. Keep both lineage
	// choices until the commit returns and any in-flight read has classified
	// its cut. The writer gate prevents a concurrent publication.
	db.pinMu.Lock()
	db.publishing = g.id
	db.pinMu.Unlock()
	err = db.commit(next, &tarp.WriteBatch{})
	db.pinMu.Lock()
	if err == nil {
		db.lineage = g.id
	}
	db.publishing = 0
	db.pinMu.Unlock()
	if err != nil {
		return err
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

const reclaimMarkerPageSize = 64

func (db *DB) reclaimMarkedGenerations(ctx context.Context, upper []byte) error {
	lower := []byte{'M'}
	var page [reclaimMarkerPageSize]uint64
	for {
		ids := page[:0]
		// A keys-only iterator borrows Tarp's index without pinning DATA.
		// End the iterator before any write so its index view is no longer held.
		for key, err := range db.raw.KeysRange(ctx, lower, upper) {
			if err != nil {
				return err
			}
			if len(key) != 9 {
				return ErrInvalidManifest
			}
			ids = append(ids, binary.BigEndian.Uint64(key[1:]))
			if len(ids) == len(page) {
				break
			}
		}
		for _, id := range ids {
			if err := db.reclaimGeneration(ctx, id); err != nil {
				return err
			}
		}
		if len(ids) < len(page) {
			return ctx.Err()
		}
		// Resume after exactly this key, including any invalid extension.
		lower = append(generationMarker(ids[len(ids)-1]), 0)
	}
}

func (db *DB) reclaimGeneration(ctx context.Context, id uint64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		db.mu.Lock()
		done, err := db.reclaimChunk(ctx, id)
		db.mu.Unlock()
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
	if id == db.head.active || id == db.vertexFloorReplay || id == db.edgeFloorReplay ||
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
	var batch tarp.WriteBatch
	var total uint64
	complete := true
scan:
	for _, family := range []byte{'G', 'S'} {
		prefix := binary.BigEndian.AppendUint64([]byte{family}, id)
		for key, err := range db.raw.KeysPrefix(ctx, prefix) {
			if err != nil {
				return false, err
			}
			if len(key) < 10 || !bytes.HasPrefix(key, prefix) {
				return false, ErrInvalidManifest
			}
			cost := uint64(len(key)) + 48
			if batch.Len() > 0 && (batch.Len() >= 256 || total+cost > 1<<20) {
				complete = false
				break scan
			}
			total += cost
			batch.Delete(key)
		}
	}
	// Release the index iterator before applying deletes. The writer gate
	// still owns the chunk. Remove the marker only after the final row.
	if complete {
		batch.Delete(generationMarker(id))
	}
	return complete, db.apply(&batch)
}

// StartMaintenance starts generation cleanup and idle key-ordered compaction
// for a serving DB. Inspection and staged restore can open a store without
// scheduling this work.
// Close stops the worker and joins it before releasing directory ownership.
func (db *DB) StartMaintenance() {
	db.StartMaintenanceWithApplicationTurn(nil)
}

// StartMaintenanceWithApplicationTurn also runs one application maintenance
// turn on each idle tick. The caller must bound the work and honor cancellation.
// The turn runs outside the GraphStore writer lock and shares its lifecycle.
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
	if db.head.allocated > 1 {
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
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if turn != nil && ctx.Err() == nil {
				turn(ctx)
			}
			// Reclamation can delay delivery. Date the actual observation.
			db.maintainKeyOrder(ctx, time.Now(), &layout)
			continue
		case <-db.reclaimSignal:
		}
		if err := db.Reclaim(ctx); err != nil && ctx.Err() == nil {
			// Disk space may be restored independently of new foreground work.
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
				db.requestReclamation()
			}
		}
	}
}
