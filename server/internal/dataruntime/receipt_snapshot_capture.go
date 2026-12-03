package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/snapshotgraph"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// ReceiptWholeStateCapture describes a healthy in-process publication
// cut. Its graph frames and active receipt state feed both the private archive
// codec and the opt-in RECEIPT Snapshot producer; Retired is transported
// only by RECEIPT. It is not proof that a WAL has the current frontier and
// does not enable receipt writes or installation.
type ReceiptWholeStateCapture struct {
	Graph []*pb.SnapshotResponse
	// Native installation carries only the normalized Graph header and
	// footer in Graph and keeps the verified body in GraphSource.
	GraphSource ReceiptBaselineGraphSource
	Receipts    mutationreceipt.Snapshot
	// ActiveSource borrows the verified active rows for native installation.
	ActiveSource *SealedActiveReceiptSource
	Retired      mutationreceipt.RetiredCatalogSnapshot
	// RetiredSource borrows the verified retired rows for native installation.
	RetiredSource *SealedRetiredReceiptSource
	// RetiredSpool replaces the detached retired section for an install
	// attempt's digest and hidden generation write.
	RetiredSpool *RetiredBaselineSpool
	Policy       mutationreceipt.Config
	Origins      []OriginState
	// OriginSource borrows the verified native Frontier instead of Origins.
	OriginSource *SealedReceiptOriginSource
}

func (c ReceiptWholeStateCapture) OriginCount() uint64 {
	if c.OriginSource != nil {
		return c.OriginSource.Count()
	}
	return uint64(len(c.Origins))
}

// ReceiptWholeStateSource binds a logical replication image to a single
// executor, graph and receipt policy.
type ReceiptWholeStateSource struct {
	owner   *receiptCoordinator
	capture func(context.Context, mutationreceipt.Config) (ReceiptWholeStateCapture, error)
}

// Capture returns one detached publication cut for a dense graph.
// A sparse runtime streams the same state through the native Tarp Snapshot.
func (c *ReceiptWholeStateSource) Capture(
	ctx context.Context,
	policy mutationreceipt.Config,
) (ReceiptWholeStateCapture, error) {
	if c == nil || c.capture == nil {
		return ReceiptWholeStateCapture{}, errors.New("receipt whole-state source is nil")
	}
	return c.capture(ctx, policy)
}

func (c *ReceiptWholeStateSource) belongsTo(replication *Replication) bool {
	if c == nil || c.owner == nil || c.capture == nil || replication == nil {
		return false
	}
	s := c.owner.service
	return s != nil && s.receipts == c.owner && s.cache == c.owner.cache &&
		replication.backend == c.owner.cache && replication.origins == s &&
		replication.log == s.log && replication.clock == s.clock && replication.runtime == s.runtime
}

// ReceiptWholeStateSource exposes a detached capture of an already bound ledger.
// Access leaves both mutation admission and public receipt activation untouched.
func (s *Executor) ReceiptWholeStateSource() (*ReceiptWholeStateSource, error) {
	if s == nil {
		return nil, errors.New("receipt snapshot requires an executor")
	}
	s.replicationCutMu.RLock()
	defer s.replicationCutMu.RUnlock()
	if s.receipts == nil || s.runtime != nil && s.runtime.closed.Load() {
		return nil, errors.New("receipt snapshot requires a live bound ledger")
	}
	return &s.receipts.snapshot, nil
}

// captureReceiptWholeState copies the graph, receipts, origin vector, local
// log position, and HLC frontier while receipt commits and server-owned
// high-water-changing lookups are excluded by the same publication gate.
// It returns no partial image on a fault, old-epoch Store export, or policy
// mismatch. The caller owns the resulting protobuf values and receipt bytes.
//
// Clock.Now advances an in-memory HLC; this capture does not make that floor
// durable. Store.Begin and Store.Lookup also advance high-water without a WAL
// envelope. Restore must persist those advances or rotate the active epoch
// before serving receipt-capable traffic; this private seam enables neither.
func (c *ReceiptWholeStateSource) captureReceiptWholeState(
	ctx context.Context,
	policy mutationreceipt.Config,
) (ReceiptWholeStateCapture, error) {
	return c.captureWithTail(ctx, policy, nil)
}

// captureWithTail lets the private replication owner reserve the exact tail
// before releasing the whole-state publication cut. The callback must not call
// back into the service or retain mutable state from this cut. The caller owns
// its reservation and must close it on every subsequent capture/send failure.
func (c *ReceiptWholeStateSource) captureWithTail(
	ctx context.Context,
	policy mutationreceipt.Config,
	atCut func(uint64, <-chan struct{}) error,
) (ReceiptWholeStateCapture, error) {
	if err := ctx.Err(); err != nil {
		return ReceiptWholeStateCapture{}, rpcwire.ContextError(err)
	}
	if c == nil || c.owner == nil || c.owner.service == nil || c.owner.cache == nil || c.owner.store == nil {
		return ReceiptWholeStateCapture{}, errors.New("receipt whole-state capture requires a staged service and Store")
	}
	s := c.owner.service
	if s.runtime != nil && s.runtime.closed.Load() {
		return ReceiptWholeStateCapture{}, errors.New("receipt snapshot requires a live executor")
	}
	durable := s.runtime != nil && s.runtime.tarp != nil
	if durable && (s.runtime.receipt == nil || s.runtime.receipt.receiptLedger != c.owner.receiptLedger) {
		return ReceiptWholeStateCapture{}, errors.New("receipt snapshot requires its certified Tarp ledger")
	}
	cache, ok := s.cache.(*graphcache.GraphCache[string, *pb.Vertex])
	if s.log == nil || s.clock == nil || s.origins == nil || !ok || cache != c.owner.cache {
		return ReceiptWholeStateCapture{}, errors.New("receipt whole-state capture requires one wired graph, log, clock, and origin tracker")
	}
	configured, err := mutationreceipt.New(policy)
	if err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt whole-state capture: invalid policy: %w", err)
	}
	if configured.Epoch() != c.owner.store.Epoch() || configured.PolicyFingerprint() != c.owner.store.PolicyFingerprint() {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt whole-state capture: Store policy mismatch: %w", mutationreceipt.ErrInvalidSnapshot)
	}

	image := snapshotgraph.DetachedCut{NamespaceFormat: s.namespaceFormat}
	var receipts mutationreceipt.Snapshot
	var retired mutationreceipt.RetiredCatalogSnapshot
	var origins []OriginState
	collector := &receiptSnapshotFrameCollector{}
	err = s.withExclusiveCommittedView(func() (err error) {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if cache.OmitsPermanentIsolatedVertices() {
			return errors.New("sparse graph requires the native Tarp Snapshot")
		}
		var captureErr error
		var view *graphstore.ReadView
		var sampledAt time.Time
		visitOrigin := func(origin OriginState) error {
			origins = append(origins, origin)
			return nil
		}
		if durable {
			receipts, retired, view, captureErr = s.runtime.tarp.captureReceiptState(ctx, s.runtime.receipt)
			if captureErr != nil {
				return captureErr
			}
			// Keep one detached capture at a time and close its pin before
			// the existing exclusive capture gate admits the next caller.
			defer func() {
				err = errors.Join(err, view.Close())
			}()
			sampledAt = time.Now()
			if err := cache.VerifyStoredEdgeFloorCapture(ctx, view); err != nil {
				return err
			}
			if err := s.publishedOriginsOn(view).visit(ctx, visitOrigin); err != nil {
				return err
			}
		} else {
			receipts, captureErr = c.owner.store.Snapshot()
			if captureErr != nil {
				return captureErr
			}
			if captureErr = c.owner.retired.initializeIfNeeded(policy, receipts.ClockHighWaterMillis); captureErr != nil {
				return captureErr
			}
			retired, captureErr = c.owner.retired.snapshot(policy, receipts.ClockHighWaterMillis)
			if captureErr != nil {
				return captureErr
			}
			graph, err := cache.SnapshotReplicationContext(ctx)
			if err != nil {
				return rpcwire.ContextError(err)
			}
			// Clone RAM Vertex messages before releasing the publication cut.
			for i := range graph.Graph.Vertices {
				if value := graph.Graph.Vertices[i].Value; value != nil {
					graph.Graph.Vertices[i].Value = proto.Clone(value).(*pb.Vertex)
				}
			}
			image.Barriers, image.Tombstones, image.Graph = graph.Barriers, graph.Tombstones, graph.Graph
			if err := visitOriginsAtCut(ctx, s, visitOrigin); err != nil {
				return err
			}
		}
		image.CutoffPerOrigin = make(map[string]uint64, len(origins))
		var previous hlc.NodeID
		for i, origin := range origins {
			if origin.Origin == (hlc.NodeID{}) || origin.LastSeq == 0 ||
				origin.LastHLC.WallNs <= 0 || origin.LastHLC.NodeID != origin.Origin ||
				(i != 0 && bytes.Compare(previous[:], origin.Origin[:]) >= 0) {
				return errors.New("receipt whole-state capture has an invalid origin cutoff")
			}
			previous = origin.Origin
			image.CutoffPerOrigin[hex.EncodeToString(origin.Origin[:])] = origin.LastSeq
		}
		image.CutoffLocalSeq, _ = s.log.LastSeq()
		if receipts.ClockHighWaterMillis < 0 ||
			receipts.ClockHighWaterMillis > math.MaxInt64/int64(time.Millisecond) {
			return errors.New("receipt whole-state capture clock high-water exceeds the HLC wall range")
		}
		if err := s.clock.RestoreFloor(hlc.Timestamp{
			WallNs: receipts.ClockHighWaterMillis * int64(time.Millisecond),
			NodeID: s.clock.NodeID(),
		}); err != nil {
			return fmt.Errorf("restore receipt clock high-water into HLC: %w", err)
		}
		image.CutoffHLC = s.clock.Now()
		if image.CutoffHLC.WallNs <= 0 || image.CutoffHLC.NodeID == (hlc.NodeID{}) {
			return errors.New("receipt whole-state capture has an invalid HLC frontier")
		}

		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if atCut != nil {
			if err := atCut(image.CutoffLocalSeq, s.publicationFaultCh); err != nil {
				return err
			}
		}
		if view == nil {
			return nil
		}
		rows, err := diskRows()
		if err != nil {
			return err
		}
		lastByOrigin, err := validateReceiptSnapshotOrigins(&pb.SnapshotHeader{CutoffSeqPerOrigin: image.CutoffPerOrigin}, origins, image.CutoffHLC)
		if err != nil {
			return err
		}
		bounds := receiptsnapshot.NewCausalBounds(image.CutoffHLC, lastByOrigin)
		return snapshotgraph.SendStoredDetachedReceipt(ctx, image, rows, view, sampledAt, cache.RetainsDanglingEdgeHistory(), bounds, collector.Send)
	})
	if err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt whole-state capture: %w", err)
	}
	if !policy.ClockHighWater.IsZero() && policy.ClockHighWater.UnixMilli() > receipts.ClockHighWaterMillis {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt whole-state capture: policy high-water exceeds Store: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	if receipts.ClockHighWaterMillis > image.CutoffHLC.WallNs/int64(time.Millisecond) {
		return ReceiptWholeStateCapture{}, fmt.Errorf(
			"receipt whole-state capture: Store clock high-water exceeds graph cutoff: %w",
			mutationreceipt.ErrInvalidSnapshot,
		)
	}
	policy.ClockHighWater = receipts.ClockHighWater()
	if _, err := mutationreceipt.NewFromSnapshot(policy, receipts); err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt whole-state capture: invalid Store policy or snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return ReceiptWholeStateCapture{}, rpcwire.ContextError(err)
	}

	if !durable {
		if err := snapshotgraph.SendDetached(ctx, image, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, collector.Send); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
	}
	wholeState := ReceiptWholeStateCapture{
		Graph: collector.frames, Receipts: receipts, Retired: retired, Policy: policy, Origins: origins,
	}
	return wholeState, nil
}

type receiptSnapshotFrameCollector struct{ frames []*pb.SnapshotResponse }

func (c *receiptSnapshotFrameCollector) Send(frame *pb.SnapshotResponse) error {
	c.frames = append(c.frames, frame)
	return nil
}
