package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/tarp"
)

// NewTarpGraphServingRuntime composes a graph restored from db with its
// matching origin and retained relay cut. On success the runtime owns db.
// On failure the caller retains ownership and must discard the candidate.
func NewTarpGraphServingRuntime(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB, opts mutationlog.Options, stage TarpGraphStager, namespace string) (*ServingRuntime, error) {
	return NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, opts, stage, namespace, nil)
}

func NewTarpGraphServingRuntimeWithAuthor(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB, opts mutationlog.Options, stage TarpGraphStager, namespace string, author *AuthorCustodyRuntime) (*ServingRuntime, error) {
	r, err := newTarpServingRuntime(ctx, graph, db, opts, stage, namespace, nil, [32]byte{}, 0, author)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = r.tarp.recoveryOrigins.close()
		}
	}()
	if err = graph.CompleteStorageRecovery(ctx); err != nil {
		return nil, errors.Join(err, r.log.Close())
	}
	if err = db.EnsureTombstoneDeadlines(ctx); err != nil {
		return nil, errors.Join(err, r.log.Close())
	}
	if err = graph.CertifyStorageVertexTombstones(ctx); err != nil {
		return nil, errors.Join(err, r.log.Close())
	}
	if err = graph.CertifyStorageContributionTombstones(ctx); err != nil {
		return nil, errors.Join(err, r.log.Close())
	}
	if err = graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		return nil, errors.Join(err, r.log.Close())
	}
	// Selecting tighter relay retention advances the application revision
	// without changing the certified Graph. Finish the Graph handoff first.
	if err = r.tarp.selectStartupRelayRetention(ctx, r.log); err != nil {
		return nil, errors.Join(err, r.log.Close())
	}
	ready = true
	return r, nil
}

func newTarpServingRuntime(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB, opts mutationlog.Options, stage TarpGraphStager, namespace string, policy *mutationreceipt.Config, fingerprint [32]byte, freshReceiptClockMillis int64, author *AuthorCustodyRuntime) (_ *ServingRuntime, result error) {
	if db == nil || graph == nil || !graph.StorageBoundTo(db) || stage == nil || opts.WAL != nil || opts.Retained != nil {
		return nil, errors.New("Tarp graph runtime requires an owned graph, database and graph stager")
	}
	if err := validateDataFormat(namespace); err != nil {
		return nil, err
	}
	if author != nil && (namespace == "" || !graph.SupportsMutationStaging()) {
		return nil, errors.New("enrolled GraphStore requires managed staged publication")
	}
	if err := verifyAuthorCustodyStartup(ctx, db, namespace, author, nil); err != nil {
		return nil, err
	}
	capacity := opts.EffectiveCapacity()
	if opts.RetainedStorageByteLimit != 0 && opts.RetainedStorageByteLimit < tarpstorage.GraphMaxRecordBytes {
		return nil, fmt.Errorf("relay retained storage byte limit must accommodate a %d-byte Graph record", tarpstorage.GraphMaxRecordBytes)
	}
	if uint64(capacity) > math.MaxUint64/tarpstorage.GraphMaxRecordBytes {
		return nil, errors.New("relay capacity overflows retained storage bytes")
	}
	replay, err := newNativeReplayBudget(capacity)
	if err != nil {
		return nil, err
	}
	publicQueues, peerQueues, err := newNativeLiveQueueBudgets(opts.EffectiveSubscriberBuffer())
	if err != nil {
		return nil, err
	}
	clock := hlc.New(db.NodeID(), hlc.Options{})
	relay := &tarpRelay{graph: graph, db: db, stage: stage, clock: clock, namespace: namespace,
		author:   author,
		capacity: uint64(capacity), retainedByteLimit: opts.RetainedStorageByteLimit,
		receiptPolicy: policy, fingerprint: fingerprint, ordinaryReplay: replay,
		publicLiveQueues: publicQueues, peerLiveQueues: peerQueues, relayDeliveryBudget: newRelayDeliveryBudget()}
	opts.WAL = relay
	opts.Retained = relay
	// Only the next full original waits for fan-out. The dispatcher still
	// owns the current original for filtering and signed tail projection.
	opts.DispatcherBuffer = 1
	var resumed tarpRelayStartup
	defer func() {
		if resumed.recovery != nil {
			result = errors.Join(result, resumed.recovery.close())
		}
		if result != nil {
			result = errors.Join(result, relay.recoveryOrigins.scratch.files.close())
		}
	}()
	log, err := mutationlog.ResumeRetainedFrom(opts, func(visit func(mutationlog.Entry) error) (uint64, error) {
		var err error
		resumed, err = relay.resume(ctx, visit, freshReceiptClockMillis)
		if err != nil {
			return 0, err
		}
		if err := clock.RestoreFloor(resumed.cut.floor); err != nil {
			return 0, err
		}
		if author != nil {
			// Settle an interrupted independent intent only after validating
			// the native ledger and restoring its clock from the selected cut.
			if err := verifyAuthorCustodyStartup(ctx, db, namespace, author, &resumed); err != nil {
				return 0, err
			}
		}
		return resumed.cut.last, nil
	})
	if err != nil {
		return nil, err
	}
	acknowledged := tarpAcknowledgedOrigins{tarpOriginWitness: resumed.cut.originWitness(), localSeq: resumed.localSeq, localOriginal: resumed.cut.localOriginal}
	relay.acknowledgedOrigins.Store(&acknowledged)
	relay.startupFirst = resumed.cut.first
	if resumed.retiring {
		relay.reclaimPending.Store(new(byte))
	}
	rt, err := newGraphRuntime(graph, log, clock, namespace)
	if err != nil {
		return nil, errors.Join(err, log.Close())
	}
	rt.origins = resumed.origins
	relay.recoveryOrigins.adoptInitial(resumed.recovery, resumed.recoveryDelta, acknowledged.tarpOriginWitness)
	resumed.recovery = nil
	rt.tarp = relay
	if author != nil {
		rt.RequireManagedGraphProjection()
	}
	rt.owner = &tarpGraphOwner{log: log, db: db, origins: &relay.recoveryOrigins}
	return rt, nil
}

type tarpGraphOwner struct {
	log     *mutationlog.Log
	db      *graphstore.DB
	origins *tarpOriginRecovery
}

func (o *tarpGraphOwner) Close() error {
	// Retire recovery descriptors and any owned empty fallback before
	// releasing the GraphStore directory lease.
	return errors.Join(o.log.Close(), o.origins.close(), o.db.Close())
}

func (r *ServingRuntime) GraphStore() *graphstore.DB {
	if r == nil || r.tarp == nil {
		return nil
	}
	return r.tarp.db
}

// TarpStorageObservations reads the handles owned by the composed runtime.
// Bind the sampler after startup has installed the Search worker. An open
// Search handle can be observed while its derived index is still warming.
func (r *ServingRuntime) TarpStorageObservations() (graph, search tarpstorage.Observation) {
	if r == nil || r.tarp == nil || r.closed.Load() {
		return graph, search
	}
	graph = r.tarp.db.StorageObservation()
	if worker := r.tarp.searchRefresh; worker != nil {
		search = worker.derived.Load().Observe(worker.storageOptions.BTreeMemoryBudgetBytes)
	}
	return graph, search
}

// OriginRecoveryScratchBytes reports the reserved logical bytes of Origin recovery
// images through preparation, retirement and cleanup.
func (r *ServingRuntime) OriginRecoveryScratchBytes() uint64 {
	if r == nil || r.tarp == nil {
		return 0
	}
	return r.tarp.recoveryOrigins.scratch.reserved.Load()
}

// TarpBackupWitness binds an independently captured application history to a
// verified physical backup at one generation and local frontier.
type TarpBackupWitness struct {
	NodeID                 hlc.NodeID
	NodeBinding            [32]byte
	Generation, LocalSeq   uint64
	Digest                 [32]byte
	OriginCount            uint64
	OriginRoot             [32]byte
	Author                 OriginState
	LocalOriginalDigest    [32]byte
	Clock                  hlc.Timestamp
	ReceiptEpoch           mutationreceipt.Epoch
	ReceiptGeneration      [16]byte
	ReceiptHighWaterMillis int64
	ReceiptCount           uint64
	ReceiptDigest          [32]byte
	ReceiptRetiredDigest   [32]byte
	ReceiptBaselineDigest  [32]byte
	ReceiptRetiredCount    uint64
}

func (r *ServingRuntime) TarpBackupWitness(snapshot *tarp.Snapshot, gen uint64) (TarpBackupWitness, error) {
	if r.GraphStore() == nil || snapshot == nil {
		return TarpBackupWitness{}, errors.New("missing Tarp backup view")
	}
	return ReadTarpBackupWitness(context.Background(), r.tarp.db.NodeID(), gen, snapshot, r.namespaceFormat)
}

// ReadTarpBackupWitness checks the detached or restored application cut. It
// proves the author point through the selected Origin root, independently of
// the replica-local Relay position or its retained suffix.
func ReadTarpBackupWitness(ctx context.Context, node hlc.NodeID, gen uint64, snapshot *tarp.Snapshot, namespace string) (TarpBackupWitness, error) {
	if node == (hlc.NodeID{}) || gen == 0 || snapshot == nil {
		return TarpBackupWitness{}, errors.New("invalid Tarp backup identity or view")
	}
	cut, err := readTarpRelayCutContext(ctx, snapshot, gen, namespace, node)
	if err != nil {
		return TarpBackupWitness{}, err
	}
	binding, err := graphstore.ReadNodeBinding(ctx, snapshot)
	if err != nil {
		return TarpBackupWitness{}, err
	}
	author, err := readTarpOriginProof(ctx, snapshot, gen, cut.originProof, node, nil)
	if err != nil {
		return TarpBackupWitness{}, err
	}
	if author.LastSeq != 0 && author.LastHLC.NodeID != node {
		if cut.receipts {
			return TarpBackupWitness{}, errInvalidTarpOriginProof
		}
		// A sequence-only GraphOnly recovery point cannot supply an author HLC.
		author.LastHLC = hlc.Timestamp{}
	}
	if cut.localOriginal.seq != 0 && (cut.localOriginal.seq != author.LastSeq || author.LastHLC.NodeID != node) {
		return TarpBackupWitness{}, errInvalidTarpOriginProof
	}
	w := TarpBackupWitness{NodeID: node, NodeBinding: binding, Generation: gen, LocalSeq: cut.last, Digest: cut.digest,
		OriginCount: cut.origins, OriginRoot: cut.originProof.digest, Author: author,
		LocalOriginalDigest: cut.localOriginal.digest, Clock: cut.floor}
	ledger, e := readTarpReceiptCut(snapshot, gen)
	if cut.receipts {
		if e != nil {
			return TarpBackupWitness{}, e
		}
		w.setReceipt(ledger)
	} else if !errors.Is(e, tarp.ErrNotFound) {
		if e != nil {
			return TarpBackupWitness{}, e
		}
		return TarpBackupWitness{}, errors.New("unexpected receipt metadata in graph-only backup")
	}
	return w, nil
}

func (w *TarpBackupWitness) setReceipt(ledger tarpReceiptCut) {
	w.ReceiptEpoch, w.ReceiptGeneration = ledger.epoch, ledger.endpoint
	w.ReceiptHighWaterMillis = ledger.highWater
	w.ReceiptCount, w.ReceiptDigest = ledger.count, ledger.digest
	w.ReceiptRetiredCount, w.ReceiptRetiredDigest = ledger.retiredCount, ledger.retiredDigest
	w.ReceiptBaselineDigest = ledger.baselineDigest
}

type tarpRelayStartup struct {
	cut                   tarpRelayCut
	origins               *originStateTracker
	recovery              *originRecoveryImage
	recoveryDelta         []OriginState
	localSeq              uint64
	localOriginalVerified bool
	retiring              bool
}

var errInvalidTarpRelayEntry = errors.New("invalid or noncontiguous Tarp relay entry")

func initializeTarpRelayCut(ctx context.Context, db *graphstore.DB, namespace string, policy *mutationreceipt.Config, fingerprint [32]byte, freshClockMillis int64) error {
	return db.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		if db.CommittedRevision() != 0 {
			return graphstore.ErrInvalidManifest
		}
		for _, family := range []byte{'G', 'S'} {
			prefix := binary.BigEndian.AppendUint64([]byte{family}, gen)
			for _, err := range snap.KeysPrefix(ctx, prefix) {
				if err != nil {
					return err
				}
				return errors.New("uninitialized Tarp store contains application records")
			}
		}
		if policy != nil {
			endpoint, err := newReceiptRuntimeGeneration()
			if err != nil {
				return err
			}
			ledger := tarpReceiptCut{epoch: policy.Epoch, policy: fingerprint, endpoint: endpoint, highWater: freshClockMillis}
			batch.Put(tarpServiceKey(gen, tarpReceiptManifest), ledger.encode())
		}
		batch.Put(tarpServiceKey(gen, tarpRelayManifest), (tarpRelayCut{first: 1, receipts: policy != nil}).encode(namespace))
		return ctx.Err()
	})
}

// resume always validates before enabling writes. A changed replay capacity
// can discard the oldest retained entries, but can never rewind the local tip.
func (r *tarpRelay) resume(ctx context.Context, visit func(mutationlog.Entry) error, freshReceiptClockMillis int64) (tarpRelayStartup, error) {
	if err := ctx.Err(); err != nil {
		return tarpRelayStartup{}, err
	}
	view, err := r.db.Read()
	if err != nil {
		return tarpRelayStartup{}, err
	}
	defer func() {
		if view != nil {
			_ = view.Close()
		}
	}()
	if view.Revision == 0 {
		if err = initializeTarpRelayCut(ctx, r.db, r.namespace, r.receiptPolicy, r.fingerprint, freshReceiptClockMillis); err != nil {
			return tarpRelayStartup{}, err
		}
		_ = view.Close()
		view, err = r.db.Read()
		if err != nil {
			return tarpRelayStartup{}, err
		}
	}
	cut, err := r.readCut(view.Snapshot, view.Generation)
	if err != nil {
		return tarpRelayStartup{}, fmt.Errorf("read Tarp relay manifest: %w", err)
	}
	if cut.receipts != (r.receiptPolicy != nil) {
		return tarpRelayStartup{}, errors.New("receipt profile differs from persisted relay")
	}
	ledger, e := readTarpReceiptCut(view.Snapshot, view.Generation)
	if r.receiptPolicy != nil {
		if e != nil {
			return tarpRelayStartup{}, e
		}
		if ledger.epoch != r.receiptPolicy.Epoch || ledger.policy != r.fingerprint {
			return tarpRelayStartup{}, errors.New("incompatible stored receipt profile")
		}
	} else if !errors.Is(e, tarp.ErrNotFound) {
		if e != nil {
			return tarpRelayStartup{}, e
		}
		return tarpRelayStartup{}, errors.New("graph-only startup cannot open a receipt store")
	}
	restored := tarpRelayStartup{cut: cut, origins: &originStateTracker{}}
	nativeOrigins := r.requiresOriginRecovery()
	if !nativeOrigins {
		restored.origins = newOriginStateTracker()
	}
	origins := restored.origins.m
	// The manifest count bounds the temporary terminals, but the primary
	// scan still authenticates the count, root and each exact terminal.
	boundedOrigins := nativeOrigins && cut.origins <= tarpOriginChunkRows
	relayTerminals := origins
	if boundedOrigins {
		relayTerminals = make(map[hlc.NodeID]originRow, cut.origins)
	}
	var unmatchedRelayOrigins, retainedLocalSeq uint64
	var invalidLocalOriginal bool
	var exactLocalHLC bool
	physicalFirst, err := readRelayPhysicalFirst(ctx, view.Snapshot, view.Generation, cut.first)
	if err != nil {
		return tarpRelayStartup{}, err
	}
	restored.retiring = physicalFirst < cut.first
	scanRelay := func(add func([]byte) error) error {
		lo, hi := tarp.PrefixRange(tarpServiceKey(view.Generation, tarpRelayEntry))
		pos := physicalFirst - 1
		keys := tarpstorage.GraphRecords.Keys(ctx, view.Snapshot, lo, hi, func(width int) error {
			if width != len(lo)+8 {
				return errInvalidTarpRelayEntry
			}
			return nil
		})
		var digest [32]byte
		for key, scanErr := range keys {
			if scanErr != nil {
				return scanErr
			}
			if pos == math.MaxUint64 || pos+1 > cut.last || binary.BigEndian.Uint64(key[len(lo):]) != pos+1 {
				return errInvalidTarpRelayEntry
			}
			raw, err := tarpstorage.GraphRecords.Verify(ctx, view.Snapshot, key, admitTarpRelayValueWidth)
			if err != nil {
				return err
			}
			pos++
			if pos != physicalFirst && !bytes.Equal(digest[:], raw[:sha256.Size]) {
				return errors.New("relay history chain differs")
			}
			digest = tarpEntryDigest([sha256.Size]byte(raw[:sha256.Size]), pos, raw[sha256.Size:])
			var retainedIdentity []byte
			if nativeOrigins {
				retainedIdentity, err = checkRelayOriginalPair(ctx, view.Snapshot, view.Generation, pos)
				if err != nil {
					return err
				}
			}
			if pos < cut.first {
				continue
			}
			wireOp, err := decodeReceiptWALUnion(raw[sha256.Size:])
			if err != nil {
				return err
			}
			if err := r.verifyRetainedAuthorOriginal(wireOp, raw[sha256.Size:]); err != nil {
				return err
			}
			op, _ := unwrapNativeRelayOriginal(wireOp)
			m, ok := graphMutationFromLog(op)
			if !ok || len(m.GetOrigin()) != len(hlc.NodeID{}) || m.GetNamespaceFormat() != r.namespace {
				return errors.New("invalid restored relay mutation")
			}
			if nativeOrigins {
				if err := validatePhysicalDataIdentities(m.ProtoReflect()); err != nil {
					return err
				}
			}
			entry := mutationlog.Entry{Seq: pos, HLC: hlcFromProto(m.GetHlc()), Op: op}
			if err := validateReceiptWALUnionEntry(entry); err != nil {
				return err
			}
			id, seq := hlc.NodeID(m.GetOrigin()), m.GetSeq()
			if seq == 0 {
				return errors.New("relay has a noncontiguous origin sequence")
			}
			if id == r.db.NodeID() {
				retainedLocalSeq = seq
				if seq == cut.localOriginal.seq {
					original, err := tarpLocalOriginalForRecord(op, raw[sha256.Size:], m)
					invalidLocalOriginal = err != nil || original != cut.localOriginal
					restored.localOriginalVerified = !invalidLocalOriginal
				}
			}
			if nativeOrigins {
				identity := relayOriginalIdentity(id, seq)
				if !bytes.Equal(retainedIdentity, identity[:]) {
					return errInvalidRelayOriginal
				}
			}
			switch {
			case add != nil:
				var key [relayOriginScratchWidth]byte
				copy(key[:], id[:])
				binary.BigEndian.PutUint64(key[len(id):], pos)
				copy(key[len(id)+8:], encodeTarpOrigin(seq, entry.HLC))
				if err := add(key[:]); err != nil {
					return err
				}
			default:
				if boundedOrigins {
					// Run the same canonical Origin and HLC checks as the sorted proof.
					var value [tarpOriginValueBytes]byte
					if _, err := readTarpOrigin(appendTarpOrigin(value[:0], seq, entry.HLC), id); err != nil {
						return err
					}
				}
				previous, seen := relayTerminals[id]
				if seen && seq != previous.seq+1 {
					return errors.New("relay has a noncontiguous origin sequence")
				}
				if !seen {
					if boundedOrigins && uint64(len(relayTerminals)) >= cut.origins {
						return errors.New("retained relay has more origins than its manifest")
					}
					unmatchedRelayOrigins++
				}
				relayTerminals[id] = originRow{seq: seq, hlc: entry.HLC}
			}
			if cut.last-pos < r.capacity {
				entry.Op = relayOrigin{Origin: id, Seq: seq, Digest: digest, bytes: r.retainedRelayBytes(key, raw)}
				if err := visit(entry); err != nil {
					return err
				}
			}
		}
		if pos != cut.last || (physicalFirst <= cut.last && digest != cut.digest) {
			return errors.New("relay tip differs from manifest")
		}
		return nil
	}
	if nativeOrigins && !boundedOrigins {
		err = validateRetainedRelayOrigins(ctx, view, cut, scanRelay)
	} else {
		err = scanRelay(nil)
	}
	if err != nil {
		return tarpRelayStartup{}, err
	}
	if nativeOrigins {
		if err := verifyRelayOriginalIndexCounts(ctx, view, cut.last-(physicalFirst-1)); err != nil {
			return tarpRelayStartup{}, err
		}
	}
	// In standalone mode the primary scan also completes the legacy
	// projection, including Origins no longer present in the retained relay.
	local := r.db.NodeID()
	var builder *originRecoveryImageBuilder
	var scratchErr error
	if boundedOrigins {
		restored.recoveryDelta = make([]OriginState, 0, tarpOriginChunkRows)
	} else {
		volume := r.db.VolumeBudget()
		if !nativeOrigins {
			volume = nil
		}
		builder, scratchErr = r.recoveryOrigins.scratch.newBuilder(ctx, r.db.Directory(), cut.originWitness(), volume, false)
		if builder != nil {
			defer builder.close()
		}
	}
	var frontierErr error
	if err := verifyTarpOriginCut(ctx, view.Snapshot, view.Generation, cut, func(row OriginState) {
		if frontierErr != nil {
			return
		}
		if frontier, exists := relayTerminals[row.Origin]; exists {
			frontierErr = checkTarpRelayTerminal(row, frontier.seq, frontier.hlc)
			unmatchedRelayOrigins--
		} else if origins != nil {
			origins[row.Origin] = originRow{seq: row.LastSeq, hlc: row.LastHLC}
		}
		if row.Origin == local {
			restored.localSeq = row.LastSeq
			exactLocalHLC = row.LastHLC.NodeID == local
		}
		if scratchErr == nil {
			switch {
			case restored.recoveryDelta != nil:
				if uint64(len(restored.recoveryDelta)) == cut.origins {
					scratchErr = errInvalidTarpOriginProof
				} else {
					restored.recoveryDelta = append(restored.recoveryDelta, row)
				}
			case builder != nil:
				scratchErr = builder.add(ctx, row)
			}
		}
	}); err != nil {
		return tarpRelayStartup{}, err
	}
	if frontierErr != nil {
		return tarpRelayStartup{}, frontierErr
	}
	if unmatchedRelayOrigins != 0 {
		return tarpRelayStartup{}, errors.New("relay terminal origin is missing from frontier")
	}
	if cut.localOriginal.seq != 0 {
		if invalidLocalOriginal || cut.localOriginal.seq != restored.localSeq || !exactLocalHLC {
			return tarpRelayStartup{}, errInvalidTarpLocalOriginal
		}
	} else if retainedLocalSeq != 0 && retainedLocalSeq == restored.localSeq {
		return tarpRelayStartup{}, errInvalidTarpLocalOriginal
	}
	if scratchErr == nil {
		if restored.recoveryDelta != nil {
			restored.recovery = new(originRecoveryImage)
		} else {
			restored.recovery, scratchErr = builder.finish(ctx)
		}
	}
	if scratchErr != nil && nativeOrigins {
		return tarpRelayStartup{}, fmt.Errorf("build acknowledged Origin recovery image: %w", scratchErr)
	}
	return restored, nil
}

func admitTarpRelayValueWidth(width int64) error {
	if width < sha256.Size+walwire.RecordHeaderSize || width > sha256.Size+walwire.MaxRecordBytes {
		return fmt.Errorf("invalid Tarp relay value width %d", width)
	}
	return nil
}

const relayOriginScratchWidth = len(hlc.NodeID{}) + 8 + tarpOriginValueBytes

func checkTarpRelayTerminal(row OriginState, seq uint64, stamp hlc.Timestamp) error {
	if row.LastSeq != seq {
		return errors.New("relay terminal sequence differs from origin frontier")
	}
	if !row.LastHLC.Equal(stamp) {
		return errors.New("relay terminal HLC differs from origin frontier")
	}
	return nil
}

// Sort only fixed Origin evidence from the retained relay. Ordering by
// relay position inside each Origin proves contiguity without one map entry
// per retained Origin, including when reopening with a smaller capacity.
func validateRetainedRelayOrigins(ctx context.Context, view *graphstore.ReadView, cut tarpRelayCut, scan func(func([]byte) error) error) error {
	var terminal OriginState
	check := func() error {
		if terminal.LastSeq == 0 {
			return nil
		}
		raw, err := tarpstorage.GraphRecords.Read(ctx, view.Snapshot, tarpOriginKey(view.Generation, terminal.Origin), admitTarpOriginPrimaryWidth)
		if errors.Is(err, tarp.ErrNotFound) {
			return errors.New("relay terminal origin is missing from frontier")
		}
		if err != nil {
			return err
		}
		row, err := readTarpOrigin(raw, terminal.Origin)
		if err != nil {
			return err
		}
		return checkTarpRelayTerminal(row, terminal.LastSeq, terminal.LastHLC)
	}
	err := view.Database().VerifyAcceptedOrderedScratchKeys(ctx, relayOriginScratchWidth, cut.last-(cut.first-1), scan, func(key string) error {
		var id hlc.NodeID
		copy(id[:], key[:len(id)])
		row, err := readTarpOrigin([]byte(key[len(id)+8:]), id)
		if err != nil {
			return err
		}
		if terminal.Origin == id {
			if row.LastSeq != terminal.LastSeq+1 {
				return errors.New("relay has a noncontiguous origin sequence")
			}
		} else if err := check(); err != nil {
			return err
		}
		terminal = row
		return nil
	})
	if err != nil {
		return err
	}
	return check()
}

// The historical Append path may retry an uncertain WAL append. A Tarp write
// is immediately durable or indeterminate and may never reuse its sequence
// until the persisted cut has been reopened and reconciled.
func (s *Executor) appendGraphLog(op mutationlog.MutationOp, ts hlc.Timestamp) (*tarpOriginWALAttempt, error) {
	if s.runtime == nil || s.runtime.tarp == nil {
		_, err := s.log.Append(op, ts)
		return nil, err
	}
	relay := s.runtime.tarp
	carried, err := s.carryNativeRelayOriginal(op, ts)
	if err != nil {
		return nil, &mutationlog.DefiniteWALAbort{Cause: err}
	}
	attempt, err := s.beginNativeOriginWALAttempt(context.Background(), op)
	if err != nil {
		return nil, err
	}
	delivered := false
	defer func() {
		if !delivered {
			attempt.finish(err)
		}
		if recovered := recover(); recovered != nil {
			s.markReceiptCommitFaultLocked()
			panic(recovered)
		}
	}()
	_, err = s.log.CommitPrepared(carried, ts, func(wal mutationlog.WAL, entry mutationlog.Entry, plan mutationlog.RetentionPlanner) (mutationlog.MutationOp, error) {
		if wal != relay {
			return nil, &mutationlog.DefiniteWALAbort{Cause: errors.New("graph publication requires the serving Tarp owner")}
		}
		return relay.writeWithApplyWindow(entry, nil, nil, &attempt.prepared, 0, plan)
	}, nil)
	if stagedPublicationRequiresRecovery(err) {
		s.markReceiptCommitFaultLocked()
	}
	if err != nil {
		return nil, err
	}
	delivered = true
	return attempt, nil
}
