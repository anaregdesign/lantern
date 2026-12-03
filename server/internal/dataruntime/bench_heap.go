//go:build lantern_bench_heap && (linux || darwin)

package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/benchheap"
)

type benchHeapCounter struct {
	mu    sync.Mutex
	value benchheap.Counter
}

func (c *benchHeapCounter) enter() func() {
	c.mu.Lock()
	c.value.Begun++
	c.value.Active++
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.value.Completed++
		c.value.Active--
		c.mu.Unlock()
	}
}
func (c *benchHeapCounter) snapshot() benchheap.Counter {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value
}

// One tagged App owns observation in this process. No registry or observation
// history is installed in a normal executable. Binding never grants authority.
type BenchHeapObserver struct {
	service                                 *Executor
	public, peerUnary, peerSubscribe, apply benchHeapCounter
}

var benchHeapBinding atomic.Pointer[BenchHeapObserver]

func NewBenchHeapObserver(s *Executor) (*BenchHeapObserver, error) {
	if s == nil {
		return nil, errors.New("missing heap observation service")
	}
	o := &BenchHeapObserver{service: s}
	if !benchHeapBinding.CompareAndSwap(nil, o) {
		return nil, errors.New("heap observation already bound")
	}
	return o, nil
}
func (o *BenchHeapObserver) Close() error {
	if !benchheap.CounterIdle(o.public.snapshot()) || !benchheap.CounterIdle(o.peerUnary.snapshot()) || !benchheap.CounterIdle(o.peerSubscribe.snapshot()) || !benchheap.CounterIdle(o.apply.snapshot()) {
		return errors.New("heap observation work remains active")
	}
	if !benchHeapBinding.CompareAndSwap(o, nil) {
		return errors.New("heap observation binding changed")
	}
	return nil
}
func benchHeapApply(s *Executor) func() {
	if observer := benchHeapBinding.Load(); observer != nil && observer.service == s {
		return observer.apply.enter()
	}
	return func() {}
}
func (o *BenchHeapObserver) WrapPublic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leave := o.public.enter()
		defer leave()
		next.ServeHTTP(w, r)
	})
}
func (o *BenchHeapObserver) WrapPeer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counter := &o.peerUnary
		if r.URL.Path == "/graph.v1.LanternReplicationService/Subscribe" {
			counter = &o.peerSubscribe
		}
		leave := counter.enter()
		defer leave()
		next.ServeHTTP(w, r)
	})
}

type benchHeapDurableCut struct {
	cut             tarpPublishedOriginCut
	revision        uint64
	receipt         *benchHeapReceiptCut
	recoveryOrigins bool
}

type benchHeapReceiptCut struct {
	identity tarpReceiptCut
	policy   mutationreceipt.Config
	stats    mutationreceipt.Stats
}

// Snapshot captures the service counters with the existing read latches.
// Durable Origin and Receipt rows are read after releasing both latches.
func (o *BenchHeapObserver) Snapshot(ctx context.Context) (benchheap.Native, error) {
	n, durable, err := o.snapshotCut(ctx)
	if err != nil || durable.cut.relay == nil {
		return n, err
	}
	err = durable.read(ctx, &n)
	return n, err
}

// The capture latches protect only direct observations and the identity of
// the published durable cut. No public wrapper, GC or file I/O runs here.
func (o *BenchHeapObserver) snapshotCut(ctx context.Context) (benchheap.Native, benchHeapDurableCut, error) {
	s := o.service
	if ctx.Err() != nil {
		return benchheap.Native{}, benchHeapDurableCut{}, ctx.Err()
	}
	if !s.snapshotReadCutMu.TryRLock() {
		return benchheap.Native{}, benchHeapDurableCut{}, benchheap.ErrBusy
	}
	defer s.snapshotReadCutMu.RUnlock()
	if !s.replicationCutMu.TryRLock() {
		return benchheap.Native{}, benchHeapDurableCut{}, benchheap.ErrBusy
	}
	defer s.replicationCutMu.RUnlock()
	n := benchheap.Native{Generation: s.replicationCutMu.generation, Faulted: s.publicGraphFaultLocked(), PendingCount: s.pendingCount, PendingBytes: s.pendingBytes,
		PendingLocal: s.pendingLocalMutation != nil, SnapshotActive: s.activeSnapshotInstall.Load() != nil,
		Public: o.public.snapshot(), PeerUnary: o.peerUnary.snapshot(), PeerSubscribe: o.peerSubscribe.snapshot(), Apply: o.apply.snapshot()}
	if s.cache != nil {
		n.Vertices = s.cache.VertexCount()
		n.Edges = s.cache.EdgeCount()
	}
	if s.log != nil {
		n.LogSequence, _ = s.log.LastSeq()
		n.LogLength = s.log.Len()
		n.LogCapacity = s.log.Cap()
		n.LogEvicted = s.log.Evicted()
	}
	var durable benchHeapDurableCut
	if s.runtime != nil && s.runtime.tarp != nil {
		relay := s.runtime.tarp
		if !n.Faulted || s.runtime.receipt != nil || relay.requiresOriginRecovery() {
			durable = benchHeapDurableCut{
				revision:        relay.db.CommittedRevision(),
				cut:             tarpPublishedOriginCut{relay: relay, relayTip: n.LogSequence, acknowledged: relay.acknowledgedOrigins.Load()},
				recoveryOrigins: n.Faulted && relay.requiresOriginRecovery(),
			}
		}
	}
	if durable.cut.relay == nil || n.Faulted && !durable.recoveryOrigins {
		rows := s.OriginStates()
		if len(rows) > benchheap.MaxOrigins {
			return n, durable, errors.New("heap observation origin bound")
		}
		for _, row := range rows {
			n.Origins = append(n.Origins, benchHeapOrigin(row))
		}
	}
	if s.ledger != nil {
		stats := s.ledger.store.Stats()
		setBenchHeapReceiptStats(&n, stats)
		if durable.cut.relay != nil && s.runtime.receipt != nil {
			receipt := s.runtime.receipt
			durable.receipt = &benchHeapReceiptCut{
				identity: tarpReceiptCut{
					epoch: receipt.epoch, endpoint: receipt.generation, policy: receipt.store.PolicyFingerprint(),
					baselineDigest: receipt.committedBaseline, highWater: stats.HighWaterMillis,
				},
				policy: receipt.policy,
				stats:  stats,
			}
		}
	}
	return n, durable, nil
}

func (o benchHeapDurableCut) read(ctx context.Context, n *benchheap.Native) error {
	if !n.Faulted || o.recoveryOrigins {
		if o.cut.acknowledged == nil {
			return errInvalidTarpOriginProof
		}
		if o.cut.acknowledged.count > benchheap.MaxOrigins {
			return errors.New("heap observation origin bound")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.recoveryOrigins {
		var rows []benchheap.Origin
		owned, err := o.cut.relay.recoveryOrigins.visit(ctx, o.cut.acknowledged, func(row OriginState) error {
			rows = append(rows, benchHeapOrigin(row))
			return nil
		})
		if err != nil {
			return err
		}
		if !owned {
			return benchheap.ErrBusy
		}
		n.Origins = rows
		if o.receipt == nil {
			return nil
		}
	}
	view, err := o.cut.relay.db.Read()
	if err != nil {
		if n.Faulted {
			return ctx.Err() // retain the captured in-process fault diagnostics
		}
		return graphReadError(err)
	}
	o.cut.view = view
	defer o.cut.close()
	if view.Revision != o.revision {
		return benchheap.ErrBusy
	}
	if !n.Faulted {
		var rows []benchheap.Origin
		if err := o.cut.visit(ctx, func(row OriginState) error {
			rows = append(rows, benchHeapOrigin(row))
			return nil
		}); err != nil {
			return err
		}
		n.Origins = rows
	}
	if o.receipt != nil {
		o.receipt.read(ctx, view, n)
	}
	return ctx.Err()
}

func (r benchHeapReceiptCut) read(ctx context.Context, view *graphstore.ReadView, n *benchheap.Native) {
	cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
	expected := r.identity
	if err != nil || cut.epoch != expected.epoch || cut.endpoint != expected.endpoint || cut.policy != expected.policy ||
		cut.baselineDigest != expected.baselineDigest || cut.highWater != expected.highWater {
		return
	}
	if err := receiptUsageOnView(ctx, view, cut, r.policy, &r.stats); err == nil {
		setBenchHeapReceiptStats(n, r.stats)
	}
}

func setBenchHeapReceiptStats(n *benchheap.Native, stats mutationreceipt.Stats) {
	n.ReceiptEntries = stats.Entries
	n.ReceiptBytes = stats.Bytes
	n.ReceiptHighWaterMS = stats.HighWaterMillis
	n.ReceiptOldestDeadlineMS = stats.OldestDeadlineMillis
}

func benchHeapOrigin(row OriginState) benchheap.Origin {
	return benchheap.Origin{ID: hex.EncodeToString(row.Origin[:]), Sequence: row.LastSeq, WallNS: row.LastHLC.WallNs, Logical: row.LastHLC.Logical}
}
