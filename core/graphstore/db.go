// Package graphstore stores generation-scoped graph rows and private service
// records in a single node-owned Tarp database.
package graphstore

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

var (
	ErrInvalidManifest = errors.New("graphstore: invalid storage manifest")
	ErrNodeMismatch    = errors.New("graphstore: database belongs to a different node")
)

const manifestKey = "H"
const manifestFormat = "LGS8"
const manifestSize = 4 + len(hlc.NodeID{}) + 4*8 + 32

const maxRecordBytes = tarpstorage.GraphMaxRecordBytes

type manifest struct {
	node             hlc.NodeID
	active           uint64
	allocated        uint64
	revision         uint64 // active application commits; staging/cleanup do not advance it
	sourceRetirement uint64 // generation that owns the outstanding Source retirement batch, or zero
	nodeBinding      [32]byte
}

func (m manifest) encode() []byte {
	b := append([]byte(manifestFormat), m.node[:]...)
	b = binary.BigEndian.AppendUint64(b, m.active)
	b = binary.BigEndian.AppendUint64(b, m.allocated)
	b = binary.BigEndian.AppendUint64(b, m.revision)
	b = binary.BigEndian.AppendUint64(b, m.sourceRetirement)
	return append(b, m.nodeBinding[:]...)
}

func readManifest(ctx context.Context, snap *tarp.Snapshot) (manifest, error) {
	b, err := tarpstorage.GraphRecords.Read(ctx, snap, []byte(manifestKey), func(width int64) error {
		if width != int64(manifestSize) {
			return ErrInvalidManifest
		}
		return nil
	})
	if err != nil {
		return manifest{}, err
	}
	if string(b[:4]) != manifestFormat {
		return manifest{}, ErrInvalidManifest
	}
	m := manifest{
		node: hlc.NodeID(b[4:20]), active: binary.BigEndian.Uint64(b[20:28]),
		allocated: binary.BigEndian.Uint64(b[28:36]), revision: binary.BigEndian.Uint64(b[36:44]),
		sourceRetirement: binary.BigEndian.Uint64(b[44:52]), nodeBinding: [32]byte(b[52:]),
	}
	if m.node == (hlc.NodeID{}) || m.active == 0 || m.active > m.allocated ||
		m.sourceRetirement > m.active || (m.revision == 0 && (m.active != 1 || m.sourceRetirement != 0)) {
		return manifest{}, ErrInvalidManifest
	}
	return m, nil
}

func (m *manifest) advance() error {
	if m.revision == math.MaxUint64 {
		return errors.New("graphstore: exhausted application revision")
	}
	m.revision++
	return nil
}

// DB owns one private Tarp directory. All changes, including generation
// install, share its writer gate. Close the DB once the serving runtime stops.
type DB struct {
	sourceCandidate    *sourceCandidate // guarded by mu
	sourceReclaimHolds int              // guarded by mu

	mu            sync.Mutex
	raw           *tarp.DB
	btreeBudget   int64
	planDir       string // absolute, resolved database directory
	planIdentity  os.FileInfo
	segmentTarget uint64
	node          hlc.NodeID
	head          manifest
	revision      atomic.Uint64 // selected GraphStore revision after a successful commit
	graphInput    uint64        // estimated bytes of committed graph-row mutations since Open
	rowRunFiles   rowrun.Workspace
	volumeBudget  atomic.Pointer[scratch.VolumeBudget]
	recovered     bool // Tarp reopened and GraphStore verified an existing manifest
	staging       *Generation
	pinMu         sync.Mutex
	pins          map[uint64]generationReadPins
	retiredPins   map[uint64]bool
	reclaimSignal chan struct{}
	cancelReclaim context.CancelFunc
	ordering      *layoutTask // guarded by mu; maintenance holds no graph lock during Compact
	reclaimDone   chan struct{}
	lineage       uint64 // first physical generation of the selected graph image, guarded by pinMu
	publishing    uint64 // explicit generation switch in progress, guarded by pinMu
	closeOnce     sync.Once
	fault         atomic.Pointer[admissionFailure]
	closed        bool
	closeErr      error

	// A retirement proof cannot span a raw Update, which has no typed Source edits.
	lastRawRevision atomic.Uint64

	// The acknowledged physical selector moves only after a successful Tarp
	// commit. It can advance within the same logical graph lineage.
	acknowledgedGeneration uint64 // guarded by pinMu

	// The private replay range owns no selector slot and never becomes active.
	vertexFloorReplay    uint64
	vertexFloorReplayPin *ReadView
	edgeFloorReplay      uint64
	edgeFloorReplayPin   *ReadView

	// Live or abandoned managed Snapshot reservation. Writes hold mu after
	// open. Storage observations load it without entering the writer gate.
	snapshotGeneration atomic.Uint64

	sourceRetirementSample atomic.Pointer[sourceRetirementSample]
}

type generationReadPins struct {
	count      int
	queryCount int
	since      time.Time
}

// Open creates or reopens a node database. An explicit expected node ID is
// checked on every open. With a zero expected ID a fresh DB gets a random
// stable ID, and an existing DB retains its stored one.
func Open(ctx context.Context, dir string, expected hlc.NodeID) (*DB, error) {
	return OpenWithBudgets(ctx, dir, expected, tarpstorage.Budgets{})
}

// OpenWithBudgets opens the Graph database using explicit Tarp budgets.
func OpenWithBudgets(ctx context.Context, dir string, expected hlc.NodeID, budgets tarpstorage.Budgets) (*DB, error) {
	options, err := budgets.GraphOptions()
	if err != nil {
		return nil, err
	}
	raw, err := tarp.OpenContext(ctx, dir, options)
	if err != nil {
		return nil, err
	}
	db, err := openDB(ctx, raw, dir, expected, options, true)
	if err != nil {
		return nil, errors.Join(err, raw.Close())
	}
	return db, nil
}

// OpenExisting requires an initialized Lantern graph store. It never creates
// a directory, publishes a manifest, or chooses a new node ID.
func OpenExisting(ctx context.Context, dir string, expected hlc.NodeID) (*DB, error) {
	return OpenExistingWithBudgets(ctx, dir, expected, tarpstorage.Budgets{})
}

// OpenExistingWithBudgets validates an initialized Graph database with explicit Tarp budgets.
func OpenExistingWithBudgets(ctx context.Context, dir string, expected hlc.NodeID, budgets tarpstorage.Budgets) (*DB, error) {
	options, err := budgets.GraphOptions()
	if err != nil {
		return nil, err
	}
	raw, err := tarp.OpenExisting(ctx, dir, options)
	if err != nil {
		return nil, err
	}
	db, err := openDB(ctx, raw, dir, expected, options, false)
	if err != nil {
		return nil, errors.Join(err, raw.Close())
	}
	return db, nil
}

func openDB(ctx context.Context, raw *tarp.DB, directory string, expected hlc.NodeID, options tarp.Options, initialize bool) (*DB, error) {
	path, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	identity, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	snap, err := raw.Snapshot()
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	head, err := readManifest(ctx, snap)
	recovered := err == nil
	if errors.Is(err, tarp.ErrNotFound) {
		// A missing manifest in a database with any committed records is
		// corruption, even if every other key has since been deleted.
		if !initialize || snap.Sequence() != 0 {
			return nil, ErrInvalidManifest
		}
		node := expected
		if node == (hlc.NodeID{}) {
			for node == (hlc.NodeID{}) {
				rand.Read(node[:])
			}
		}
		head = manifest{node: node, active: 1, allocated: 1}
		var batch tarp.WriteBatch
		batch.Put([]byte(manifestKey), head.encode())
		batch.Put(generationMarker(1), nil)
		if err := raw.Apply(&batch); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		_, err := tarpstorage.GraphRecords.Read(ctx, snap, generationMarker(head.active), func(width int64) error {
			if width != 0 {
				return ErrInvalidManifest
			}
			return nil
		})
		if errors.Is(err, tarp.ErrNotFound) {
			return nil, ErrInvalidManifest
		}
		if err != nil {
			return nil, err
		}
	}
	if expected != (hlc.NodeID{}) && head.node != expected {
		return nil, ErrNodeMismatch
	}
	var debt sourceRetirementLedger
	if recovered {
		debt, err = readSourceRetirementLedger(ctx, snap, head)
		if err != nil {
			return nil, err
		}
		if head.sourceRetirement != 0 {
			if err := debt.visitRows(ctx, snap, nil); err != nil {
				return nil, err
			}
		}
	}
	snapshotGeneration, err := readSnapshotGeneration(ctx, snap, head)
	if err != nil {
		return nil, err
	}
	// Keep the binary stack deep enough for one flush per staged input.
	// Above that size the top level folds additional carries. The writer
	// gate allows one growing sorter at a time. Its prior sealed run, the
	// other sorter's sealed run, a fresh flush and the merge output can
	// coexist with the level inputs.
	rowRunLevels := bits.Len(uint(tarp.MaxStagedApplyEntries))
	target := options.TargetSegmentBytes
	if target == 0 {
		target = tarpstorage.GraphTargetSegmentBytes
	}
	db := &DB{
		raw: raw, btreeBudget: options.BTreeMemoryBudgetBytes,
		planDir: path, planIdentity: identity, segmentTarget: uint64(target),
		node: head.node, head: head, recovered: recovered,
		rowRunFiles:            rowrun.NewWorkspace(rowRunLevels, uint64(rowRunLevels)+4),
		acknowledgedGeneration: head.active, lineage: head.active, pins: make(map[uint64]generationReadPins),
		retiredPins: make(map[uint64]bool), reclaimSignal: make(chan struct{}, 1),
	}
	db.revision.Store(head.revision)
	db.snapshotGeneration.Store(snapshotGeneration)
	if err := verifyTombstoneDeadlines(ctx, snap, head.active, false); err != nil {
		return nil, err
	}
	db.setSourceRetirementSample(debt.sourceRetirementSample)
	return db, nil
}

// NodeID returns the persistent identity bound to this directory.
func (db *DB) NodeID() hlc.NodeID { return db.node }

// Directory returns the resolved storage directory owned by this open database.
func (db *DB) Directory() string { return db.planDir }

// StorageObservation returns the Tarp accounting for this Graph handle.
func (db *DB) StorageObservation() tarpstorage.Observation {
	observation := tarpstorage.Observe(db.raw, db.btreeBudget)
	if db.snapshotGeneration.Load() != 0 {
		observation.GraphSnapshotGenerationReservations = 1
	}
	if debt := db.sourceRetirementSample.Load(); debt != nil {
		observation.GraphSourceRetirementPendingPairs = debt.pairs
		observation.GraphSourceRetirementPendingEncodedBytes = debt.encodedBytes
	}
	rowRuns := db.rowRunFiles.Observe()
	observation.GraphRowRunOpenFiles = rowRuns.OpenFiles
	observation.GraphRowRunEncodedBytes = rowRuns.EncodedBytes
	observation.GraphRowRunPeakOpenFiles = rowRuns.PeakOpenFiles
	observation.GraphRowRunPeakEncodedBytes = rowRuns.PeakEncodedBytes
	volume := db.volumeBudget.Load().Observe()
	observation.GraphScratchVolumeAccountedBytes = volume.AccountedBytes
	observation.GraphScratchVolumeRefusals = volume.Refusals
	db.pinMu.Lock()
	observation.GraphPinnedGenerations = uint64(len(db.pins))
	var oldest, oldestRetired time.Time
	for generation, pin := range db.pins {
		observation.GraphReadViews += uint64(pin.count)
		observation.GraphQueryReadViews += uint64(pin.queryCount)
		if oldest.IsZero() || pin.since.Before(oldest) {
			oldest = pin.since
		}
		// An in-flight reader can already see the candidate before GraphStore
		// acknowledges it. Only generations older than that acknowledgment
		// are retired.
		if generation < db.acknowledgedGeneration {
			observation.GraphRetiredReadViews += uint64(pin.count)
			observation.GraphRetiredQueryReadViews += uint64(pin.queryCount)
			observation.GraphRetiredPinnedGenerations++
			if oldestRetired.IsZero() || pin.since.Before(oldestRetired) {
				oldestRetired = pin.since
			}
		}
	}
	now := time.Now()
	if !oldest.IsZero() {
		observation.GraphOldestPinnedGenerationAge = now.Sub(oldest)
	}
	if !oldestRetired.IsZero() {
		observation.GraphOldestRetiredPinAge = now.Sub(oldestRetired)
	}
	db.pinMu.Unlock()
	return observation
}

// CommittedRevision returns the last successful active application revision.
// An immutable reader must still read and compare a pinned manifest. This
// sample grants no read access during a commit or after a storage fault.
func (db *DB) CommittedRevision() uint64 { return db.revision.Load() }

// The caller holds the writer gate and has successfully committed next.
func (db *DB) setCommittedHead(next manifest) {
	previous := db.head
	db.head = next
	if previous.active != next.active {
		db.pinMu.Lock()
		db.acknowledgedGeneration = next.active
		db.pinMu.Unlock()
	}
	if previous.revision != next.revision {
		db.revision.Store(next.revision)
	}
}

type admissionFailure struct{ err error }

func (db *DB) available() error {
	if failure := db.fault.Load(); failure != nil {
		return failure.err
	}
	return nil
}

func (db *DB) apply(batch *tarp.WriteBatch) error {
	if err := db.available(); err != nil {
		return err
	}
	return db.observeWrite(db.raw.Apply(batch))
}

func (db *DB) observeWrite(err error) error {
	if err != nil {
		var op *tarp.OpError
		if errors.Is(err, tarp.ErrUnhealthy) || (errors.As(err, &op) && op.Outcome != tarp.NotApplied) {
			// Only the failing request owns this outcome. Later calls
			// observe the fence without inheriting its commit result.
			db.fault.CompareAndSwap(nil, &admissionFailure{fmt.Errorf("%w: prior operation requires recovery: %v", tarp.ErrUnhealthy, err)})
		}
	}
	return err
}

func (db *DB) commit(next manifest, batch *tarp.WriteBatch) error {
	batch.Put([]byte(manifestKey), next.encode())
	if err := db.apply(batch); err != nil {
		return err
	}
	db.setCommittedHead(next)
	return nil
}

// InitializeNodeBinding records an independently managed identity on an
// uninitialized node. Ordinary commits and generation selectors inherit it.
// Call only before exposing the new directory to any serving process.
func (db *DB) InitializeNodeBinding(ctx context.Context, binding [32]byte) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := db.available(); err != nil {
		return err
	}
	if binding == ([32]byte{}) || db.head.nodeBinding != ([32]byte{}) || db.head.revision != 0 ||
		db.head.active != 1 || db.head.allocated != 1 || db.staging != nil {
		return ErrInvalidManifest
	}
	next := db.head
	next.nodeBinding = binding
	return db.commit(next, &tarp.WriteBatch{})
}

// ReadNodeBinding reads the immutable identity from this pinned native image.
func ReadNodeBinding(ctx context.Context, snapshot *tarp.Snapshot) ([32]byte, error) {
	head, err := readManifest(ctx, snapshot)
	return head.nodeBinding, err
}

// Update allows an embedded caller to prepare a raw batch under the writer
// gate. A raw commit invalidates the current Source proof. Serving code uses
// UpdateServiceRows or UpdateRows to preserve GraphStore's row ownership.
func (db *DB) Update(prepare func(generation uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error) error {
	return db.updateBatch(context.Background(), prepare, true)
}

func (db *DB) updateBatch(ctx context.Context, prepare func(uint64, *tarp.Snapshot, *tarp.WriteBatch) error, raw bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Close()
	var batch tarp.WriteBatch
	if err := prepare(db.head.active, snap, &batch); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if batch.Len() == 0 {
		return nil
	}
	next := db.head
	if err := next.advance(); err != nil {
		return err
	}
	if err := db.commit(next, &batch); err != nil {
		return err
	}
	if raw {
		// A raw batch may change Sources without advancing their revision.
		db.lastRawRevision.Store(next.revision)
	}
	return nil
}

// UpdateWithLineage lends the Graph image identity to a raw writer.
func (db *DB) UpdateWithLineage(prepare func(generation, lineage uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error) error {
	return db.Update(func(generation uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error {
		if err := db.checkWriterManifest(generation, snapshot); err != nil {
			return err
		}
		return prepare(generation, db.lineage, snapshot, batch)
	})
}

func (db *DB) checkWriterManifest(generation uint64, snapshot *tarp.Snapshot) error {
	cut, err := readManifest(context.Background(), snapshot)
	if err != nil {
		return err
	}
	if cut.node != db.node {
		db.fault.CompareAndSwap(nil, &admissionFailure{ErrInvalidManifest})
		return ErrInvalidManifest
	}
	if cut.active != generation {
		return ErrGenerationChanged
	}
	return nil
}

// ReadView pins the manifest and rows from a single database snapshot.
// Revision counts active application commits, starting at zero for an empty
// database. Always call ReadView.Close after the final read or scan.
type ReadView struct {
	Generation uint64
	Revision   uint64
	Snapshot   *tarp.Snapshot
	db         *DB
	rows       generationCut
	lineage    uint64
	query      bool
	closeOnce  sync.Once
	closeErr   error

	graphNormalizedAt *time.Time // set only on a selector pin
}

// Database returns the node database that owns this view.
func (v *ReadView) Database() *DB { return v.db }

// Lineage identifies the selected graph image within this database handle.
// Row commits can change the preimage and physical generation without changing
// lineage. Generation.Publish starts a different image.
func (v *ReadView) Lineage() uint64 { return v.lineage }

// Read obtains an active read cut while generation switches and writers run.
func (db *DB) Read() (*ReadView, error) {
	return db.read(false)
}

// ReadForQuery opens the same selected cut and identifies it as an ordinary
// point, scan, or count borrow in the GraphStore pin observations.
func (db *DB) ReadForQuery() (*ReadView, error) {
	return db.read(true)
}

func (db *DB) read(query bool) (*ReadView, error) {
	db.pinMu.Lock()
	defer db.pinMu.Unlock()
	if err := db.available(); err != nil {
		return nil, err
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return nil, err
	}
	cut, err := readManifest(context.Background(), snap)
	if err != nil {
		snap.Close()
		return nil, err
	}
	if cut.node != db.node {
		snap.Close()
		db.fault.CompareAndSwap(nil, &admissionFailure{ErrInvalidManifest})
		return nil, ErrInvalidManifest
	}
	pin := db.pins[cut.active]
	if pin.count == 0 {
		pin.since = time.Now()
	}
	pin.count++
	if query {
		pin.queryCount++
	}
	db.pins[cut.active] = pin
	lineage := db.lineage
	if cut.active == db.publishing {
		lineage = cut.active
	}
	return &ReadView{Generation: cut.active, Revision: cut.revision, Snapshot: snap, db: db, rows: generationCut{snapshot: snap, generation: cut.active}, lineage: lineage, query: query}, nil
}

// WithCommittedSnapshot borrows the atomically selected generation and rows.
// It never takes the writer gate and can run while a writer prepares changes.
func (db *DB) WithCommittedSnapshot(read func(uint64, *tarp.Snapshot) error) error {
	return db.WithReadView(func(view *ReadView) error { return read(view.Generation, view.Snapshot) })
}

// WithReadView borrows one read cut for the duration of read.
func (db *DB) WithReadView(read func(*ReadView) error) error {
	view, err := db.Read()
	if err != nil {
		return err
	}
	defer func() { _ = view.Close() }()
	return read(view)
}

// Close releases the Tarp read view and its generation reclamation pin.
func (v *ReadView) Close() error {
	v.closeOnce.Do(func() {
		v.closeErr = v.rows.snapshot.Close()
		v.db.pinMu.Lock()
		defer v.db.pinMu.Unlock()
		generation := v.rows.generation
		pin := v.db.pins[generation]
		if pin.count > 1 {
			pin.count--
			if v.query {
				pin.queryCount--
			}
			v.db.pins[generation] = pin
			return
		}
		delete(v.db.pins, generation)
		if v.db.retiredPins[generation] {
			delete(v.db.retiredPins, generation)
			v.db.requestReclamation()
		}
	})
	return v.closeErr
}

// Close stops admission and releases the Tarp directory.
func (db *DB) Close() error {
	db.closeOnce.Do(func() {
		db.mu.Lock()
		db.closed = true
		db.fault.Store(&admissionFailure{tarp.ErrClosed})
		done := db.reclaimDone
		if db.cancelReclaim != nil {
			db.cancelReclaim()
		}
		task := db.ordering
		db.interruptKeyOrder()
		replayPin := db.vertexFloorReplayPin
		db.vertexFloorReplayPin = nil
		edgeReplayPin := db.edgeFloorReplayPin
		db.edgeFloorReplayPin = nil
		db.mu.Unlock()
		if replayPin != nil {
			_ = replayPin.Close()
		}
		if edgeReplayPin != nil {
			_ = edgeReplayPin.Close()
		}
		if done != nil {
			<-done
		}
		if task != nil {
			<-task.done
		}
		db.closeErr = db.raw.Close()
	})
	return db.closeErr
}
