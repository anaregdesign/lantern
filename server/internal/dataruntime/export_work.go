package dataruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type exportWorkKind uint8

const (
	logicalBackupWork exportWorkKind = iota
	nativeSnapshotWork
)

// Three admitted exports preserve both families' independent two-export limit
// and allow either family a slot when the other fills its limit. The workspace
// accounts for active graph/Receipt projections. Transport, Tarp caches and
// retained Snapshot tails already have their own owners.
const maxConcurrentExports = 3

type exportWorkAdmission struct {
	mu               sync.Mutex
	active           [2]int
	bytes            uint64
	capacityRefusals uint64
}

type exportWorkCredit struct {
	owner *exportWorkAdmission
	kind  exportWorkKind
	bytes uint64
}

func (r *ServingRuntime) acquireExportWork(ctx context.Context, kind exportWorkKind) (*exportWorkCredit, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	limits := [2]int{maxActiveLogicalBackups, maxActiveNativeSnapshots}
	backup, snapshot := r.exportWorkBytes()
	charges := [2]uint64{backup, snapshot}
	maxBytes := 2*max(backup, snapshot) + min(backup, snapshot)
	work := &r.exportWork
	work.mu.Lock()
	defer work.mu.Unlock()
	if work.active[kind] >= limits[kind] {
		work.capacityRefusals++
		if kind == logicalBackupWork {
			return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("too many active logical backups"))
		}
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("too many active private Snapshots"))
	}
	charge := charges[kind]
	if work.active[logicalBackupWork]+work.active[nativeSnapshotWork] >= maxConcurrentExports ||
		work.bytes > maxBytes || charge > maxBytes-work.bytes {
		work.capacityRefusals++
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("shared export work capacity exhausted"))
	}
	work.active[kind]++
	work.bytes += charge
	return &exportWorkCredit{owner: work, kind: kind, bytes: charge}, nil
}

// ExportWorkSample reads both export families, their shared logical reservation,
// and capacity refusals from one admission cut.
func (r *ServingRuntime) ExportWorkSample() (logicalBackups, nativeSnapshots int, reservedBytes, capacityRefusals uint64) {
	work := &r.exportWork
	work.mu.Lock()
	defer work.mu.Unlock()
	return work.active[logicalBackupWork], work.active[nativeSnapshotWork], work.bytes, work.capacityRefusals
}

func (w *exportWorkCredit) release() {
	w.owner.mu.Lock()
	w.owner.active[w.kind]--
	w.owner.bytes -= w.bytes
	w.owner.mu.Unlock()
}

// Reserve complete legal record copies even where filtering leaves no output.
// Backup owns bounded namespaced/ordered range keys, its endpoint map and the
// current raw/decoded/response or endpoint lookup workspace. Snapshot merges
// live and retired Receipt primaries, clones original results and retains one
// bounded wire projection. Origin and policy objects remain live through the
// scan and every send, so they have a separate charge.
func (r *ServingRuntime) exportWorkBytes() (backup, snapshot uint64) {
	const rowBytes = tarpstorage.GraphMaxRecordBytes
	const originBytes = 512 // wire entries, keys, HLC objects and the causal lookup
	const policyBytes = 256 // wire policy object, epoch, hash and pointer slots
	backup = 8*rowBytes + 2*backupEndpointBudget
	snapshot = 8*rowBytes + snapshotRetiredD4Workspace +
		originBytes*uint64(snapshotOriginLimit(snapshotFrameLimit(r.frames, r.receipt != nil)))
	if r.receipt != nil {
		snapshot += policyBytes * uint64(min(r.receipt.policy.MaxEntries, snapshotRetiredPolicyLimit))
	}
	return backup, snapshot
}

func snapshotFrameLimit(frames *certifiedReplicationFrames, receipt bool) int {
	maxFrame := uint64(16 << 20)
	if frames != nil && frames.maxBytes > 0 {
		// A streaming frame's length is encoded in four bytes.
		maxFrame = min(uint64(frames.maxBytes), math.MaxUint32)
	}
	if receipt {
		maxFrame = min(maxFrame, receiptsnapshot.MaxFrameBytes)
	}
	return int(maxFrame)
}

func snapshotOriginLimit(frameBytes int) int {
	return frameBytes / hex.EncodedLen(len(hlc.NodeID{}))
}

// Every valid wire policy includes the full Epoch and fingerprint. If these
// bytes alone exceed the frame limit the header cannot be emitted.
const snapshotRetiredPolicyLimit = receiptsnapshot.MaxFrameBytes / (len(mutationreceipt.Epoch{}) + sha256.Size)

type storedBackupRequestKey struct{}

type storedBackupRequest struct {
	runtime *ServingRuntime
	credit  atomic.Pointer[exportWorkCredit]
}

var finishedBackupRequest exportWorkCredit

// OwnStoredBackupRequest retains any work admitted by this runtime through
// outer HTTP handler cleanup. Binding the request itself does not admit it.
func (r *ServingRuntime) OwnStoredBackupRequest(ctx context.Context) (context.Context, func()) {
	request := &storedBackupRequest{runtime: r}
	return context.WithValue(ctx, storedBackupRequestKey{}, request), func() {
		if work := request.credit.Swap(&finishedBackupRequest); work != nil && work != &finishedBackupRequest {
			work.release()
		}
	}
}

func (r *ServingRuntime) transferBackupWork(ctx context.Context, credit *exportWorkCredit) bool {
	request, _ := ctx.Value(storedBackupRequestKey{}).(*storedBackupRequest)
	return request != nil && request.runtime == r && request.credit.CompareAndSwap(nil, credit)
}
