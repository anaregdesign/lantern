package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

// TarpGraphStager queues the exact affected graph rows in a publication batch.
// A non-nil writer owns the staged graph or the exact detached row plan.
type TarpGraphStager func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer, graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex]) error

const (
	tarpRelayManifest byte = 1
	tarpRelayEntry    byte = 2
	tarpRelayOrigin   byte = 3

	tarpRelayReceiptOffset  = 105 + tarpOriginProofRefLen
	tarpRelayOriginalOffset = tarpRelayReceiptOffset + 1
	tarpRelayManifestBytes  = tarpRelayOriginalOffset + 8 + sha256.Size
	tarpOriginValueBytes    = 8 + 12 + len(hlc.NodeID{})
)

var errInvalidTarpRelayManifestWidth = errors.New("invalid Tarp relay manifest width")

// The log mutex serializes Write and publication. Keep no additional copy of
// the graph, receipt outcomes, or relay payloads in this owner.
type tarpRelay struct {
	author              *AuthorCustodyRuntime
	replayReadFault     atomic.Pointer[error]
	ordinaryReplay      *mutationlog.ReplayBudget
	reclaimPending      atomic.Pointer[byte]
	relayDeliveryBudget *relayDeliveryBudget
	publicLiveQueues    *mutationlog.LiveQueueBudget
	peerLiveQueues      *mutationlog.LiveQueueBudget
	acknowledgedOrigins atomic.Pointer[tarpAcknowledgedOrigins]
	recoveryOrigins     tarpOriginRecovery
	snapshotOrigins     tarpSnapshotOriginCut
	uncertainOrigins    tarpUncertainOriginCut
	graph               *graphcache.GraphCache[string, *pb.Vertex]
	receiptPolicy       *mutationreceipt.Config
	trackSearch         bool // fixed before the runtime admits requests
	diskAdmission       bool // checks reversible local Vertex writes before publication
	diskSearch          *tarpDiskSearchReader
	searchRefresh       *tarpSearchRefresh
	fingerprint         [32]byte
	db                  *graphstore.DB
	clock               *hlc.Clock
	stage               TarpGraphStager
	namespace           string
	capacity            uint64
	retainedByteLimit   uint64
	startupFirst        uint64
}

type tarpRelayCut struct {
	receipts             bool
	first, last, origins uint64
	floor                hlc.Timestamp
	digest               [sha256.Size]byte
	originProof          tarpOriginProofRef
	localOriginal        tarpLocalOriginal
}

// Only startup certification and post-ring publication own this evidence.
// It is independent of any subsequently opened Tarp snapshot.
type tarpOriginWitness struct {
	tip, count uint64
	root       tarpOriginProofRef
}

// localSeq is derived from the same certified image as the witness and is
// released with it. Local authors need no per-origin state to stamp a frame.
type tarpAcknowledgedOrigins struct {
	tarpOriginWitness
	localSeq      uint64
	localOriginal tarpLocalOriginal
}

func (w *tarpAcknowledgedOrigins) matches(cut tarpRelayCut) bool {
	return w != nil && w.tarpOriginWitness == cut.originWitness() && w.localOriginal == cut.localOriginal
}

func (cut tarpRelayCut) originWitness() tarpOriginWitness {
	return tarpOriginWitness{tip: cut.last, count: cut.origins, root: cut.originProof}
}

// Namespaced native serving uses GraphStore and its acknowledged recovery
// image as the Origin owners. The unqualified in-process profile keeps its
// legacy projection.
func (r *tarpRelay) requiresOriginRecovery() bool { return r.namespace != "" }

func (r *tarpRelay) acknowledgesOrigins(cut tarpRelayCut) bool {
	return r.acknowledgedOrigins.Load().matches(cut)
}

func tarpServiceKey(gen uint64, family byte) []byte {
	return append(graphstore.ServicePrefix(gen), family)
}

func tarpEntryKey(gen, seq uint64) []byte {
	return binary.BigEndian.AppendUint64(tarpServiceKey(gen, tarpRelayEntry), seq)
}

func tarpOriginKey(gen uint64, id hlc.NodeID) []byte {
	return append(tarpServiceKey(gen, tarpRelayOrigin), id[:]...)
}

func encodeTarpClock(raw []byte, stamp hlc.Timestamp) []byte {
	raw = binary.BigEndian.AppendUint64(raw, uint64(stamp.WallNs))
	return binary.BigEndian.AppendUint32(raw, stamp.Logical)
}

func decodeTarpClock(raw []byte, id hlc.NodeID) (hlc.Timestamp, error) {
	if len(raw) != 12 || binary.BigEndian.Uint64(raw) > math.MaxInt64 {
		return hlc.Timestamp{}, errors.New("invalid stored clock")
	}
	stamp := hlc.Timestamp{WallNs: int64(binary.BigEndian.Uint64(raw)), Logical: binary.BigEndian.Uint32(raw[8:]), NodeID: id}
	if stamp.WallNs == math.MaxInt64 && stamp.Logical == math.MaxUint32 {
		return hlc.Timestamp{}, hlc.ErrInvalidRestoreFloor
	}
	return stamp, nil
}

func (cut tarpRelayCut) encode(ns string) []byte {
	binding := sha256.Sum256([]byte(ns))
	raw := make([]byte, 0, tarpRelayManifestBytes)
	raw = append(raw, "LNRR4"...)
	raw = append(raw, binding[:]...)
	raw = binary.BigEndian.AppendUint64(raw, cut.first)
	raw = binary.BigEndian.AppendUint64(raw, cut.last)
	raw = binary.BigEndian.AppendUint64(raw, cut.origins)
	raw = encodeTarpClock(raw, cut.floor)
	raw = append(raw, cut.digest[:]...)
	raw = cut.originProof.appendTo(raw)
	var receiptProfile byte
	if cut.receipts {
		receiptProfile = 1
	}
	raw = append(raw, receiptProfile)
	raw = binary.BigEndian.AppendUint64(raw, cut.localOriginal.seq)
	return append(raw, cut.localOriginal.digest[:]...)
}

func (r *tarpRelay) readCut(snap *tarp.Snapshot, gen uint64) (tarpRelayCut, error) {
	return readTarpRelayCut(snap, gen, r.namespace, r.db.NodeID())
}

func readTarpRelayCut(snap *tarp.Snapshot, gen uint64, namespace string, node hlc.NodeID) (tarpRelayCut, error) {
	return readTarpRelayCutContext(context.Background(), snap, gen, namespace, node)
}

func readTarpRelayCutContext(ctx context.Context, snap *tarp.Snapshot, gen uint64, namespace string, node hlc.NodeID) (tarpRelayCut, error) {
	raw, err := readTarpRelayManifest(ctx, snap, gen)
	if err != nil {
		return tarpRelayCut{}, err
	}
	return decodeTarpRelayCut(raw, namespace, node)
}

func readTarpRelayManifest(ctx context.Context, snap *tarp.Snapshot, gen uint64) ([]byte, error) {
	return tarpstorage.GraphRecords.Read(ctx, snap, tarpServiceKey(gen, tarpRelayManifest), admitTarpRelayManifest)
}

func admitTarpRelayManifest(width int64) error {
	if width != int64(tarpRelayManifestBytes) {
		return errInvalidTarpRelayManifestWidth
	}
	return nil
}

func decodeTarpRelayCut(raw []byte, namespace string, node hlc.NodeID) (tarpRelayCut, error) {
	var cut tarpRelayCut
	var err error
	if err := admitTarpRelayManifest(int64(len(raw))); err != nil {
		return cut, err
	}
	binding := sha256.Sum256([]byte(namespace))
	if raw[tarpRelayReceiptOffset] > 1 || string(raw[:5]) != "LNRR4" || !bytes.Equal(raw[5:37], binding[:]) {
		return cut, errors.New("invalid Tarp relay manifest or namespace binding")
	}
	cut.first = binary.BigEndian.Uint64(raw[37:])
	cut.last = binary.BigEndian.Uint64(raw[45:])
	cut.origins = binary.BigEndian.Uint64(raw[53:])
	cut.floor, err = decodeTarpClock(raw[61:73], node)
	copy(cut.digest[:], raw[73:105])
	cut.receipts = raw[tarpRelayReceiptOffset] != 0
	if err != nil || cut.first == 0 || cut.first-1 > cut.last || (cut.last == 0 && (cut.origins != 0 || cut.floor.WallNs != 0 || cut.digest != ([32]byte{}))) {
		return cut, errors.New("invalid Tarp relay cut")
	}
	cut.originProof, err = decodeTarpOriginProofRef(raw[105:tarpRelayReceiptOffset])
	if err != nil || (cut.origins == 0) != cut.originProof.empty() {
		return tarpRelayCut{}, errInvalidTarpOriginProof
	}
	cut.localOriginal.seq = binary.BigEndian.Uint64(raw[tarpRelayOriginalOffset:])
	copy(cut.localOriginal.digest[:], raw[tarpRelayOriginalOffset+8:])
	if (cut.localOriginal.seq == 0) != (cut.localOriginal.digest == ([sha256.Size]byte{})) {
		return tarpRelayCut{}, errInvalidTarpLocalOriginal
	}
	return cut, nil
}

func readTarpOrigin(raw []byte, id hlc.NodeID) (OriginState, error) {
	if len(raw) != tarpOriginValueBytes || binary.BigEndian.Uint64(raw) == 0 || id == (hlc.NodeID{}) {
		return OriginState{}, errors.New("invalid persisted origin position")
	}
	ts, err := decodeTarpClock(raw[8:20], hlc.NodeID(raw[20:]))
	if err != nil || ts != (hlc.Timestamp{}) && (ts.WallNs == 0 || ts.NodeID == (hlc.NodeID{})) {
		return OriginState{}, errors.New("invalid persisted origin HLC")
	}
	return OriginState{Origin: id, LastSeq: binary.BigEndian.Uint64(raw), LastHLC: ts}, nil
}

func tarpEntryDigest(previous [32]byte, seq uint64, raw []byte) [32]byte {
	h := sha256.New()
	h.Write(previous[:])
	var pos [8]byte
	binary.BigEndian.PutUint64(pos[:], seq)
	h.Write(pos[:])
	h.Write(raw)
	var result [32]byte
	h.Sum(result[:0])
	return result
}

func (r *tarpRelay) Write(entry mutationlog.Entry) error {
	_, err := r.write(entry, nil)
	return err
}

func (r *tarpRelay) WriteReference(wal mutationlog.WAL, entry mutationlog.Entry, plan mutationlog.RetentionPlanner) (mutationlog.MutationOp, error) {
	if wal != r {
		return nil, &mutationlog.DefiniteWALAbort{Cause: errors.New("relay reference requires its Tarp WAL owner")}
	}
	return r.writeWithApplyWindow(entry, nil, nil, nil, 0, plan)
}

func (r *tarpRelay) write(entry mutationlog.Entry, staged graphcache.StorageRowWriter[string, *pb.Vertex]) (mutationlog.MutationOp, error) {
	return r.writeWithApplyWindow(entry, staged, nil, nil, 0, nil)
}

func (r *tarpRelay) writeWithApplyWindow(
	entry mutationlog.Entry, staged graphcache.StorageRowWriter[string, *pb.Vertex], window graphstore.RowApplyWindow, prepared *tarpAcknowledgedOrigins, scratchBytes uint64, plan mutationlog.RetentionPlanner,
) (mutationlog.MutationOp, error) {
	abort := func(e error) error { return &mutationlog.DefiniteWALAbort{Cause: e} }
	var carrier *nativeRelayOriginal
	entry.Op, carrier = unwrapNativeRelayOriginal(entry.Op)
	if (r.author == nil) != (carrier == nil) {
		return nil, abort(errAuthorHistoryProof)
	}
	var contributionDelete *graphcache.AppliedContributionDeletes[string, *pb.Vertex]
	addOwner, _ := staged.(*graphcache.StoredEdgeAddOwner[string, *pb.Vertex])
	var resetOwner graphcache.StoredEdgeResetBatch[string, *pb.Vertex]
	if effect, ok := entry.Op.(*graphDeleteEffectEnvelope); staged == nil && ok && effect != nil {
		switch {
		case effect.contributionRows != nil:
			contributionDelete = effect.contributionRows
			staged = contributionDelete
		case effect.ownedReset != nil:
			resetOwner = effect.ownedReset
			staged = resetOwner
		case effect.vertexAbsence != nil:
			staged = effect.vertexAbsence
		}
	}
	if effect, ok := entry.Op.(*graphAddEffectEnvelope); staged == nil && ok && effect != nil &&
		effect.ownedRows != nil && effect.ownedRows.RequiresIsolatedStorage() {
		addOwner = effect.ownedRows
		staged = addOwner
	}
	if effect, ok := entry.Op.(*graphPutEffectEnvelope); staged == nil && ok && effect != nil && effect.ownedReset != nil {
		resetOwner = effect.ownedReset
		staged = resetOwner
	}
	stagedReset, _ := staged.(*graphcache.EdgeResetTransaction[string, *pb.Vertex])
	contributionStage, _ := staged.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex])
	scopedContribution := contributionStage.UsesPendingContributionAppend()
	// A selected absence can remove Search documents and still contributes to
	// the journal. It cannot introduce a document that requires admission.
	_, appliedVertexAbsence := staged.(*graphcache.StoredVertexAbsence[string, *pb.Vertex])
	// Ordinary Edge Put and repair keep Search journal tracking. Their
	// implicit Vertex effects use the existing journal or rebuild boundary.
	stagedSearchAdmission := staged != nil && contributionDelete == nil && !scopedContribution && !appliedVertexAbsence && addOwner == nil && resetOwner == nil && stagedReset == nil
	if edgeAdd, ok := staged.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); ok {
		stagedSearchAdmission = edgeAdd.RequiresSearchAdmission()
		if edgeAdd.OverlapsStoredEdgeAddOwner() {
			addOwner = edgeAdd.StoredEdgeAddOwner()
		}
	}
	localVertex, _ := staged.(*localVertexWALWriter)
	freshLocalVertex := localVertex != nil && !localVertex.repairing() && localVertex.requiresSearchAdmission()
	var searchAttempt localVertexWALSearchAttempt
	if localVertex != nil {
		if !localVertex.matches(entry.Op) {
			return nil, abort(errors.New("local Vertex WAL writer does not own the mutation effect"))
		}
		if localVertex.repairing() {
			if r.diskAdmission && localVertex.requiresSearchAdmission() && !localVertex.approval.diskApproved {
				return nil, abort(search.ErrIndexIncomplete)
			}
		} else {
			searchAttempt.required = r.diskAdmission && freshLocalVertex
			defer func() { localVertex.search = searchAttempt }()
		}
	}
	if fault := r.replayReadFault.Load(); fault != nil {
		return nil, *fault
	}
	if plan == nil && r.retainedByteLimit != 0 {
		return nil, abort(errors.New("byte-bounded relay requires the published suffix planner"))
	}
	var record []byte
	var err error
	if carrier == nil {
		record, err = encodeRelayRecord(entry.Op, sha256.Size)
	} else {
		record, err = encodeRelayRecordWithProofSpace(entry.Op, sha256.Size)
	}
	if err != nil {
		return nil, abort(err)
	}
	raw := record[sha256.Size:]
	m, ok := graphMutationFromLog(entry.Op)
	if !ok || entry.Seq == 0 || m.GetSeq() == 0 || len(m.GetOrigin()) != len(hlc.NodeID{}) || !bytes.Equal(m.GetOrigin(), m.GetHlc().GetNodeId()) || m.GetNamespaceFormat() != r.namespace || !hlcFromProto(m.GetHlc()).Equal(entry.HLC) {
		return nil, abort(errors.New("invalid operation/relay identity for graph publication"))
	}
	if r.namespace != "" {
		if err := validatePhysicalDataIdentities(m.ProtoReflect()); err != nil {
			return nil, abort(err)
		}
	}
	keys, err := tarpMutationKeys(m)
	if err != nil {
		return nil, abort(err)
	}
	var endpointRevivals graphcache.EdgeEndpointRevivals[string]
	if addOwner.WALOnly() {
		keys = graphcache.StorageKeys[string]{}
	} else if staged == nil {
		switch effect := entry.Op.(type) {
		case *graphAddEffectEnvelope:
			if r.receiptPolicy != nil && !effect.addStorage.Floors.HasWriteScope() {
				break
			}
			keys = graphOnlyAddStorageKeys(keys, effect)
			keys.EdgeRemovals = effect.addStorage.Floors
			if r.graph.PendingContributionDeleteBlocksAppend(keys) {
				return nil, abort(errPendingGraphFirstEdgeRepair)
			}
			if !keys.EdgeRemovals.HasWriteScope() {
				keys.EdgeRemovals = graphcache.EdgeAppendsPreservingCausalFloors[string]()
			}
			endpointRevivals = effect.addStorage.EndpointRevivals
		case *graphPutEffectEnvelope:
			if r.receiptPolicy != nil && !effect.edgeRemovals.HasWriteScope() {
				break
			}
			keys.EdgeRemovals = effect.edgeRemovals
			endpointRevivals = effect.endpointRevivals
			keys, err = graphOnlyPutStorageKeys(keys, effect)
			if err != nil {
				return nil, abort(err)
			}
		case *graphDeleteEffectEnvelope:
			if r.receiptPolicy == nil {
				keys = graphOnlyDeleteStorageKeys(keys, effect)
				keys.EdgeRemovals = effect.edgeRemovals
			}
		}
	}
	var vertexWrite *storedVertexWALWrite
	if vertexOwner := ownedVertexEffect(entry.Op); vertexOwner != nil {
		vertexWrite = &storedVertexWALWrite{owner: vertexOwner, db: r.db}
		switch {
		case staged == nil:
			staged = vertexWrite
		case localVertex != nil && localVertex.repairing():
			if effect, ok := entry.Op.(*graphDeleteEffectEnvelope); ok && r.receiptPolicy == nil && vertexOwner.absence != nil {
				keys = graphOnlyDeleteStorageKeys(keys, effect)
			}
			repair := *localVertex
			repair.StorageRowWriter = vertexWrite
			staged = &repair
		default:
			return nil, abort(errors.New("accepted Vertex owner conflicts with the staged WAL writer"))
		}
	}
	id := hlc.NodeID(m.GetOrigin())
	var recordOriginal tarpLocalOriginal
	if id == r.db.NodeID() || carrier != nil {
		recordOriginal, err = tarpLocalOriginalForRecord(entry.Op, raw, m)
		if err != nil {
			return nil, abort(err)
		}
	}
	if carrier != nil {
		if err := r.sealRelayProof(id, m, recordOriginal.digest, carrier); err != nil {
			return nil, abort(err)
		}
		record, err = appendTarpRelayProof(record, sha256.Size, carrier.proof[:])
		if err != nil {
			return nil, abort(err)
		}
		raw = record[sha256.Size:]
	}
	authorWrite, err := r.localAuthorWrite(id, recordOriginal, m)
	if err != nil {
		return nil, abort(err)
	}
	// Graph-only live relay applies the skew clamp. Receipt-certified
	// publication instead restores the exact accepted HLC floor. Keep the
	// same contract across process restart for each profile.
	localFloor := entry.HLC
	localFloor.NodeID = r.db.NodeID()
	if id != r.db.NodeID() && r.receiptPolicy == nil {
		localFloor = r.clock.Update(entry.HLC)
	}

	var reference relayOrigin
	var nextOrigins tarpAcknowledgedOrigins
	var publication [sha256.Size]byte
	var publicationReady bool
	var retiring bool
	var admissionIndex *search.DiskIndex
	var admissionView *search.DiskAdmission
	defer func() {
		if admissionView != nil {
			_ = admissionView.Close()
		}
	}()
	prepare := func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		// The oversized path can prepare again on the same pin. Only the
		// final prepare can supply the attempt's Search evidence.
		searchAttempt.approved = false
		cut, err := r.readCut(snap, gen)
		if err != nil {
			return err
		}
		if cut.last == math.MaxUint64 || entry.Seq != cut.last+1 {
			return errors.New("noncontiguous local Tarp relay position")
		}
		key := tarpEntryKey(gen, entry.Seq)
		rowBytes := r.retainedRelayBytes(key, record)
		nextFirst := cut.first
		if plan != nil {
			retention, err := plan(rowBytes)
			if err != nil {
				return err
			}
			if retention.PreviousFirst != cut.first || retention.First < cut.first || retention.First > entry.Seq {
				return errors.New("retained suffix differs from the Tarp relay cut")
			}
			nextFirst = retention.First
		} else if entry.Seq-cut.first+1 > r.capacity {
			nextFirst++
		}
		physicalFirst, err := readRelayPhysicalFirst(context.Background(), snap, gen, cut.first)
		if err != nil {
			return err
		}
		acknowledged := r.acknowledgedOrigins.Load()
		if !acknowledged.matches(cut) {
			return errInvalidTarpOriginProof
		}
		previous, originPath, err := traceTarpOriginProof(context.Background(), snap, gen, cut.originProof, id)
		if err != nil {
			return err
		}
		localSeq := acknowledged.localSeq
		if id == r.db.NodeID() {
			if previous.LastSeq != localSeq {
				return errInvalidTarpOriginProof
			}
			localSeq = m.GetSeq()
			cut.localOriginal = recordOriginal
		}
		if previous.LastSeq == 0 {
			if m.GetSeq() != 1 {
				return errors.New("new Tarp origin has a gap")
			}
			cut.origins++
		} else if previous.LastSeq == math.MaxUint64 || m.GetSeq() != previous.LastSeq+1 {
			return errors.New("noncontiguous Tarp origin position")
		}
		var plannedReceipt *tarpReceiptCut
		if meta, ok := receiptWALEnvelopeInfo(entry.Op); ok {
			ledger, err := r.stageReceipts(gen, snap, batch, meta)
			if err != nil {
				return err
			}
			if authorWrite != nil {
				plannedReceipt = &ledger
			}
		}
		// UpdateRows may stage the postimage twice on this same pinned cut.
		if !publicationReady {
			publication = tarpEntryDigest(cut.digest, entry.Seq, raw)
			publicationReady = true
		}
		if r.trackSearch {
			stageGraph := func(batch graphstore.Writer) error {
				return r.stage(context.Background(), gen, snap, batch, keys, staged)
			}
			var check func(tarpSearchCut, searchPostimages) error
			if r.diskAdmission && id == r.db.NodeID() && (localVertex == nil || freshLocalVertex) {
				// Graph-first Edge writes can implicitly create endpoints and
				// historically converge even when indexing reaches a limit.
				// Their accepted postimages advance the journal or its rebuild boundary.
				op := m.GetOp()
				switch {
				case stagedSearchAdmission:
					check = func(searchCut tarpSearchCut, proposal searchPostimages) error {
						if freshLocalVertex && localVertex.dirtyCut {
							return search.ErrIndexIncomplete
						}
						timed, ok := staged.(interface{ StorageApplicationTime() time.Time })
						if !ok || r.diskSearch == nil {
							return search.ErrIndexIncomplete
						}
						if admissionView == nil {
							admissionIndex = r.diskSearch.base.Load()
							if admissionIndex == nil {
								return search.ErrIndexIncomplete
							}
							var err error
							admissionView, err = admissionIndex.PinAdmission(context.Background())
							if err != nil {
								return err
							}
						}
						return r.diskSearch.validateAdmission(context.Background(), admissionIndex, admissionView,
							snap, gen, searchCut, timed.StorageApplicationTime(), proposal)
					}
				case op.GetReplicatedPutVertices() != nil || op.GetPutVertex() != nil || op.GetPutVertices() != nil:
					check = func(tarpSearchCut, searchPostimages) error { return errUnstagedDiskSearchWrite }
				}
			}
			if err := stageTarpGraphSearchChanges(context.Background(), gen, snap, batch, cut.digest, publication, stageGraph, check); err != nil {
				return err
			}
			if freshLocalVertex && check != nil {
				searchAttempt.approved = true
			}
		} else if err = r.stage(context.Background(), gen, snap, batch, keys, staged); err != nil {
			return err
		}
		if cut.floor.Less(localFloor) {
			cut.floor = localFloor
		}
		cut.originProof = originPath.stage(batch, gen, id, encodeTarpOrigin(m.GetSeq(), entry.HLC))
		copy(record[:sha256.Size], cut.digest[:])
		batch.Put(key, record)
		if r.requiresOriginRecovery() {
			stageRelayOriginal(gen, batch, id, m.GetSeq(), entry.Seq)
		}
		cut.digest = publication
		reference = relayOrigin{Origin: id, Seq: m.GetSeq(), Digest: cut.digest, bytes: rowBytes}
		cut.last = entry.Seq
		retiring, err = r.stageRelayReclaim(context.Background(), snap, gen, batch, physicalFirst, cut.first, nextFirst, relayReclaimPerAppend)
		if err != nil {
			return err
		}
		cut.first = nextFirst
		batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(r.namespace))
		nextOrigins = tarpAcknowledgedOrigins{tarpOriginWitness: cut.originWitness(), localSeq: localSeq, localOriginal: cut.localOriginal}
		if authorWrite != nil {
			authorWrite.plannedRelay, authorWrite.plannedReceipt = cut, plannedReceipt
		}
		return nil
	}
	ctx := context.Background()
	expectedD4 := r.graph.AppliedTombstoneWitnesses()
	var publishedD4 graphstore.TombstoneWitnesses
	update := func() error {
		var err error
		switch {
		case authorWrite != nil:
			hooks := graphstore.RowWriteHooks{Check: authorWrite.check, Acknowledge: authorWrite.acknowledge}
			publishedD4, err = r.db.UpdateRowsChecked(ctx, prepare, window, expectedD4, scratchBytes, hooks)
		case carrier != nil:
			check := func(graphstore.RowWriteCut, graphstore.RowWriteCut, *tarp.Snapshot) error {
				return carrier.remote.check(ctx, r.author.Coverage)
			}
			publishedD4, err = r.db.UpdateRowsChecked(ctx, prepare, window, expectedD4, scratchBytes, graphstore.RowWriteHooks{Check: check})
		case scratchBytes != 0:
			publishedD4, err = r.db.UpdateRowsWithScratchBudget(ctx, prepare, window, expectedD4, scratchBytes)
		case expectedD4.Certified():
			publishedD4, err = r.db.UpdateRowsWithTombstoneWitnesses(ctx, prepare, window, expectedD4)
		default:
			err = r.db.UpdateRowsWithApplyWindow(ctx, prepare, window)
		}
		return err
	}
	err = update()
	var limit *tarp.OpError
	if errors.Is(err, graphstore.ErrSourceRetirementStagedLimit) && errors.As(err, &limit) &&
		limit.Outcome == tarp.NotApplied && !errors.Is(err, tarp.ErrUnhealthy) && !errors.Is(err, tarp.ErrCommitUncertain) {
		if source, ok := staged.(interface {
			PromoteSourceRetirement(context.Context) (bool, error)
		}); ok {
			// The first attempt definitively refused the physical input.
			// Keep the staged graph outcome, exact relay entry and Receipt
			// transaction while moving the survivors out of the batch.
			if authorWrite != nil && authorWrite.begun {
				if abortErr := authorWrite.abortDefinite(); abortErr != nil {
					return nil, abort(errors.Join(err, abortErr))
				}
			}
			promoted, promotionErr := source.PromoteSourceRetirement(ctx)
			if promotionErr != nil {
				err = errors.Join(err, promotionErr)
			} else if promoted {
				err = update()
			}
		}
	}
	if authorWrite != nil {
		err = authorWrite.finish(err)
		// The custody handoff can fail after the exact native cut committed.
		// Preserve that distinct result for the log fence and restart.
		if _, interrupted := err.(*mutationlog.CommittedWALInterruption); interrupted {
			return nil, err
		}
	}
	if err == nil {
		if carrier != nil {
			carrier.remote = nil
		}
		interrupt := func(operation string, cause error) error {
			return &mutationlog.CommittedWALInterruption{Cause: fmt.Errorf("%s: %w", operation, cause)}
		}
		if stagedReset != nil && (len(keys.Contributions) != 0 || expectedD4.Contribution != publishedD4.Contribution) {
			// The staged Reset holds the graph lock and owns no Contribution
			// tombstones. Recovery must settle any unexpected witness change.
			return nil, interrupt("acknowledge Edge reset Contribution witness", graphstore.ErrInvalidRow)
		}
		if retiring {
			r.reclaimPending.Store(new(byte))
		}
		var vertexSettlement interface {
			StorageVerticesSettled(context.Context, []string) error
		}
		var vertexKeys []string
		// A scoped writer publishes only its own rows. Leave other pending
		// effects in the affected Edge journals intact.
		switch {
		case addOwner != nil:
			var ackErr error
			if stage, ok := staged.(*graphcache.EdgeAddTransaction[string, *pb.Vertex]); ok {
				ackErr = stage.StorageScopedAppendPublished()
			} else {
				ackErr = addOwner.StorageRepairPublished()
			}
			if ackErr != nil {
				return nil, interrupt("acknowledge Edge Add publication", ackErr)
			}
		case resetOwner != nil || stagedReset != nil:
			// The reset acknowledgement settles its exact Edge and endpoint rows.
		case vertexWrite != nil:
			owner := vertexWrite.owner
			if owner.absence != nil {
				owner.absence.StorageVerticesPublished(graphcache.StorageKeys[string]{Vertices: vertexWrite.terminal})
			}
			vertexSettlement = r.graph
			for _, i := range vertexWrite.wrote {
				item := owner.items[i]
				if owner.putRepair.StorageLiveReplacementPublished(item.key) ||
					r.graph.StorageLiveVertexPutPublished(item.key, owner.stamp, item.expiration, item.matches) {
					vertexKeys = append(vertexKeys, item.key)
				}
			}
			for _, i := range vertexWrite.floorWrote {
				r.graph.StorageVertexFloorPublished(owner.items[i].key, graphstore.Floor{HLC: owner.stamp, Expiration: owner.tombstoneExpiration})
			}
		case contributionDelete == nil && !scopedContribution:
			if edgeDelete, ok := staged.(*graphcache.EdgeDeleteTransaction[string, *pb.Vertex]); ok {
				edgeDelete.StorageEdgesPublished()
			}
			acker := staged
			if localVertex != nil {
				acker = localVertex.StorageRowWriter
			}
			if vertexStage, ok := acker.(interface {
				StorageVerticesPublished(graphcache.StorageKeys[string])
			}); ok {
				vertexStage.StorageVerticesPublished(keys)
				vertexSettlement, _ = acker.(interface {
					StorageVerticesSettled(context.Context, []string) error
				})
				vertexKeys = keys.Vertices
				keys.Vertices = nil
				keys.SkipImplicitVertices = true
			} else if staged == nil || localVertex != nil && localVertex.repairing() {
				r.graph.StorageVertexRowsPublished(keys.Vertices)
				keys.Vertices = nil
			}
			if len(endpointRevivals) != 0 {
				r.graph.StorageEdgeEndpointRevivalsPublished(keys, endpointRevivals)
			} else {
				r.graph.StoragePublished(keys)
			}
		}
		if err := r.graph.StorageVertexTombstonesPublished(expectedD4.Vertex, publishedD4.Vertex); err != nil {
			return nil, interrupt("acknowledge Vertex tombstone publication", err)
		}
		switch {
		case stagedReset != nil:
			err = stagedReset.StorageEdgeResetsPublished(expectedD4.Edge, publishedD4.Edge)
		case resetOwner != nil:
			err = r.graph.StorageRetainedEdgeResetsPublished(expectedD4.Edge, publishedD4.Edge, resetOwner)
		case scopedContribution:
			err = contributionStage.StoragePendingContributionEdgesPublished(expectedD4.Edge, publishedD4.Edge)
		case contributionDelete != nil:
			err = r.graph.StorageContributionEdgeFloorsPublished(expectedD4.Edge, publishedD4.Edge, contributionDelete)
		default:
			err = r.graph.StorageEdgeWritePublished(expectedD4.Edge, publishedD4.Edge, keys)
		}
		if err != nil {
			return nil, interrupt("acknowledge Edge tombstone publication", err)
		}
		contributionKeys := keys.Contributions
		if tx, ok := staged.(*graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]); ok {
			err = tx.StorageContributionTombstonesPublished(expectedD4.Contribution, publishedD4.Contribution, contributionKeys)
		} else {
			err = r.graph.StorageContributionTombstonesPublished(expectedD4.Contribution, publishedD4.Contribution, contributionKeys)
		}
		if err != nil {
			return nil, interrupt("acknowledge Contribution tombstone publication", err)
		}
		if vertexSettlement != nil {
			if err := vertexSettlement.StorageVerticesSettled(context.Background(), vertexKeys); err != nil {
				return nil, interrupt("settle Vertex descriptors", err)
			}
		}
		if add, ok := staged.(interface{ StorageNewEdgesSettled(context.Context) error }); ok {
			if err := add.StorageNewEdgesSettled(context.Background()); err != nil {
				return nil, interrupt("settle Edge descriptors", err)
			}
		}
		if retainedAdd, ok := staged.(*graphcache.StoredEdgeAddOwner[string, *pb.Vertex]); ok {
			if err := retainedAdd.StorageFiniteEndpointsSettled(context.Background()); err != nil {
				return nil, interrupt("settle repaired Add endpoints", err)
			}
		}
		if staged == nil {
			switch effect := entry.Op.(type) {
			case *graphAddEffectEnvelope:
				if effect.addStorage.Floors.HasWriteScope() {
					err = r.graph.StorageImplicitAddEndpointsSettled(context.Background(), keys)
				}
			case *graphPutEffectEnvelope:
				if effect.edgeRemovals.HasWriteScope() {
					err = r.graph.StorageImplicitPutEndpointsSettled(context.Background(), keys)
				}
			}
			if err != nil {
				return nil, interrupt("settle implicit Edge endpoints", err)
			}
		}
		if create, ok := staged.(*graphcache.EdgeCreateTransaction[string, *pb.Vertex]); ok {
			if err := create.StorageCreateEdgesSettled(context.Background()); err != nil {
				return nil, interrupt("settle Create Edge descriptors", err)
			}
		}
		if prepared != nil {
			*prepared = nextOrigins
		}
		return reference, nil
	}
	// An old graph-first caller cannot roll back its in-memory effects. Fence
	// that path even though the Tarp batch itself definitely did not commit.
	if errors.Is(err, errUnstagedDiskSearchWrite) {
		return nil, errUnstagedDiskSearchWrite
	}
	// A callback failure never published, but a storage read fault or an
	// unhealthy/uncertain DB still requires recovery by the serving runtime.
	var opErr *tarp.OpError
	if errors.As(err, &opErr) {
		if opErr.Outcome == tarp.NotApplied && !errors.Is(err, tarp.ErrUnhealthy) {
			return nil, abort(err)
		}
		return nil, err
	}
	// These fresh writers distinguish a disproved preimage from an
	// unreadable one. Repair is ineligible when the prepared scope failed.
	_, peerDelete := staged.(*graphcache.PeerVertexDeleteTransaction[string, *pb.Vertex])
	if (peerDelete && errors.Is(err, graphcache.ErrStoredVertexWriterPreimage) ||
		stagedReset != nil && errors.Is(err, graphcache.ErrStoredEdgeResetPreimage)) && !errors.Is(err, tarp.ErrUnhealthy) &&
		!errors.Is(err, mutationlog.ErrWALIndeterminate) && !errors.Is(err, mutationlog.ErrPublicationInterrupted) {
		return nil, abort(err)
	}
	if errors.Is(err, tarp.ErrTooLarge) || errors.Is(err, graphstore.ErrSourceRetirementPending) {
		return nil, abort(err)
	}
	return nil, err
}

func encodeTarpOrigin(seq uint64, ts hlc.Timestamp) []byte {
	return appendTarpOrigin(nil, seq, ts)
}

func appendTarpOrigin(value []byte, seq uint64, ts hlc.Timestamp) []byte {
	value = binary.BigEndian.AppendUint64(value, seq)
	value = encodeTarpClock(value, ts)
	return append(value, ts.NodeID[:]...)
}
