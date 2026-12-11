package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/snapshotgraph"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// Keep the per-family Snapshot limit within the shared export workspace. A
// reserved Snapshot tail has its own admission lifetime.
const maxActiveNativeSnapshots = 2

type snapshotRequestCreditKey struct{}

type snapshotRequestCredit struct {
	replication *Replication
	state       atomic.Uint32
}

const (
	snapshotCreditAvailable uint32 = iota
	snapshotCreditClaimed
	snapshotCreditReleased
)

// ReserveSnapshotRequest lends the native export credit to the private
// transport before it reads the request. Release remains the transport's
// responsibility even if decoding or validation never reaches Snapshot.
// Standalone replication does not have this native resource.
func (s *Replication) ReserveSnapshotRequest(ctx context.Context) (context.Context, func(), error) {
	if s.runtime.GraphStore() == nil {
		return ctx, nil, nil
	}
	work, err := s.runtime.acquireExportWork(ctx, nativeSnapshotWork)
	if err != nil {
		return ctx, nil, err
	}
	credit := &snapshotRequestCredit{replication: s}
	return context.WithValue(ctx, snapshotRequestCreditKey{}, credit), func() {
		if credit.state.Swap(snapshotCreditReleased) != snapshotCreditReleased {
			work.release()
		}
	}, nil
}

func (s *Replication) streamTarpSnapshot(ctx context.Context, format pb.SnapshotFormat, requestedFrameBytes uint32,
	withOriginSection bool, reserve func(uint64, <-chan struct{}) error, stream Sender[pb.SnapshotResponse],
) error {
	owner, ok := s.origins.(*Executor)
	if !ok || owner.runtime != s.runtime {
		return errors.New("serving publication owner required for Tarp Snapshot")
	}
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	credit, _ := ctx.Value(snapshotRequestCreditKey{}).(*snapshotRequestCredit)
	if credit == nil || credit.replication != s || !credit.state.CompareAndSwap(snapshotCreditAvailable, snapshotCreditClaimed) {
		work, err := s.runtime.acquireExportWork(ctx, nativeSnapshotWork)
		if err != nil {
			return err
		}
		// Direct callers own the credit and release it after the read pin.
		defer work.release()
	}
	rows, err := diskRows()
	if err != nil {
		return err
	}
	maxFrame := snapshotFrameLimit(s.frames, format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	if requestedFrameBytes > 0 {
		maxFrame = int(min(uint64(maxFrame), uint64(requestedFrameBytes)))
	}
	authored, err := newLiveSnapshotExport(ctx, s.runtime.tarp.author, withOriginSection, reserve != nil, maxFrame, stream)
	if err != nil {
		return err
	}
	frameLimitError := func() error {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("Snapshot frame exceeds %d bytes", maxFrame))
	}
	var view *graphstore.ReadView
	var originSection *tarpSnapshotOriginSection
	var sampledAt time.Time
	defer func() {
		if view != nil {
			_ = view.Close()
		}
	}()
	var header pb.SnapshotHeader
	header.Format = format
	header.NamespaceFormat = s.namespaceFormat
	if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		header.ReceiptMetadata = &pb.SnapshotReceiptMetadata{}
	}
	err = owner.withExclusiveCommittedView(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var highWater int64
		if receipt := s.runtime.receipt; receipt != nil {
			if err := receipt.store.WithClock(func(ms int64) error {
				highWater = ms
				return nil
			}); err != nil {
				if errors.Is(err, mutationreceipt.ErrHighWaterRetryable) {
					return receiptLookupError(err)
				}
				return err
			}
		}
		pinned, err := s.runtime.tarp.db.Read()
		if err != nil {
			return err
		}
		view = pinned
		if err := s.runtime.graph.VerifyStoredEdgeFloorCapture(ctx, view); err != nil {
			return err
		}
		if authored == nil {
			sampledAt = time.Now()
		} else {
			sampledAt, err = authored.capture(ctx, view, s.namespaceFormat)
			if err != nil {
				return err
			}
		}
		cut := owner.publishedOriginsOn(view)
		local := cut.relayTip
		durable, err := cut.manifest(ctx)
		if err != nil {
			return err
		}
		header.CutoffLocalSeq = local
		if withOriginSection {
			originSection = &tarpSnapshotOriginSection{
				cut: cut, manifest: durable, graphOnly: header.ReceiptMetadata == nil,
			}
		} else {
			header.CutoffSeqPerOrigin = make(map[string]uint64)
			// Every encoded key occupies space in the header.
			maxOrigins := snapshotOriginLimit(maxFrame)
			if err := cut.visitRows(ctx, durable, func(origin OriginState) error {
				if len(header.CutoffSeqPerOrigin) == maxOrigins {
					return frameLimitError()
				}
				header.CutoffSeqPerOrigin[hex.EncodeToString(origin.Origin[:])] = origin.LastSeq
				if metadata := header.GetReceiptMetadata(); metadata != nil {
					metadata.OriginCutoffs = append(metadata.OriginCutoffs, &pb.OriginState{
						Origin:  append([]byte(nil), origin.Origin[:]...),
						LastSeq: origin.LastSeq,
						LastHlc: prototime.EncodeHLC(origin.LastHLC),
					})
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if durable.receipts {
			ledger, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			if !ledger.matchesPublished(s.runtime.receipt) || ledger.highWater != highWater {
				return errors.New("tarp Snapshot receipt ledger does not match the published identity")
			}
			if err = s.clock.RestoreFloor(hlc.Timestamp{WallNs: ledger.highWater * int64(time.Millisecond), NodeID: s.clock.NodeID()}); err != nil {
				return err
			}
		}
		ts := s.clock.Now()
		header.CutoffHlc = prototime.EncodeHLC(ts)
		if reserve != nil {
			return reserve(local, owner.publicationFaultCh)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if authored == nil {
		return emitTarpSnapshot(ctx, rows, view, originSection, sampledAt, &header, s.receiptSnapshotPolicy, nil, maxFrame, stream.Send)
	}
	if err := emitTarpSnapshot(ctx, rows, view, originSection, sampledAt, &header, s.receiptSnapshotPolicy, nil, maxFrame, authored.send); err != nil {
		return err
	}
	return authored.finish(ctx, view, hlcFromProto(header.GetCutoffHlc()), sampledAt)
}

// emitTarpSnapshot emits the certified rows of the caller's existing pin. A
// stopped author artifact and a live request each own pin admission separately.
func emitTarpSnapshot(ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex], view *graphstore.ReadView,
	originSection *tarpSnapshotOriginSection, sampledAt time.Time, header *pb.SnapshotHeader,
	receiptPolicy mutationreceipt.Config, handoff *ReceiptWholeStateCapture, maxFrame int, emit func(*pb.SnapshotResponse) error,
) error {
	format := header.GetFormat()
	footer := &pb.SnapshotFooter{}
	hdr := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: header}}
	end := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Footer{Footer: footer}}
	var ledger *tarpReceiptTable
	var activeReceiptWitness tarpActiveReceiptWitness
	var bounds receiptsnapshot.CausalBounds
	var err error
	if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		cutoff := hlcFromProto(header.CutoffHlc)
		if originSection != nil {
			header.ReceiptMetadata.OriginSection, err = originSection.certify(ctx, cutoff)
			bounds = originSection.bounds(ctx, cutoff)
		} else {
			bounds, _, err = validateReceiptSnapshotWireOrigins(header, cutoff, false)
		}
		if err != nil {
			return err
		}
		if handoff == nil {
			ledger, err = openTarpReceiptTable(ctx, view.Generation, view.Snapshot, receiptPolicy, header.GetNamespaceFormat() != "")
			if err != nil {
				return err
			}
		}
	} else if originSection != nil {
		header.GraphOriginSection, err = originSection.certify(ctx, hlcFromProto(header.CutoffHlc))
		if err != nil {
			return err
		}
		footer.OriginCount = header.GraphOriginSection.GetCount()
	}
	var retiredD4 *snapshotRetiredD4
	if originSection != nil {
		retiredD4, err = collectSnapshotRetiredD4(ctx, rows, view, sampledAt)
		if err != nil {
			return err
		}
		header.RetiredD4Section, err = retiredD4.describe(ctx, hlcFromProto(header.CutoffHlc))
		if err != nil {
			return err
		}
	}
	reader := snapshotgraph.NewNative(rows, view, sampledAt, format, header.GetNamespaceFormat(), maxFrame, bounds)
	var receiptFrameErr error
	var receiptHeaderBytes int
	if handoff != nil {
		if err := prepareHandoffReceiptFrames(ctx, *handoff, hdr, footer, maxFrame, reader.CheckFrameSize); err != nil {
			return err
		}
	}
	if ledger != nil {
		// Remember a size refusal without short-circuiting validation of
		// the pinned ledger, its witness, or the graph.
		activeReceiptWitness, receiptHeaderBytes, err = ledger.prepareFrames(ctx, header, footer, maxFrame, func(frame *pb.SnapshotResponse) {
			if receiptFrameErr == nil && maxFrame < receiptsnapshot.MaxFrameBytes {
				receiptFrameErr = reader.CheckFrameSize(frame)
			}
		})
		if err != nil {
			return err
		}
	}
	if ledger != nil || handoff != nil {
		// Fail before the header on invalid stored Graph rows.
		if err = reader.Walk(ctx, func(*pb.SnapshotResponse) error { return nil }); err != nil {
			if originSection != nil && originSection.lookupErr != nil {
				return originSection.lookupErr
			}
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if receiptFrameErr != nil {
		return receiptFrameErr
	}
	if receiptHeaderBytes > maxFrame {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("Snapshot frame exceeds %d bytes", maxFrame))
	}
	send := func(frame *pb.SnapshotResponse) error {
		if err := reader.CheckFrameSize(frame); err != nil {
			return err
		}
		return emit(frame)
	}
	if err := send(hdr); err != nil {
		return err
	}
	if originSection != nil {
		if err := originSection.send(ctx, maxFrame, send); err != nil {
			return err
		}
	}
	if header.GetRetiredD4Section().GetCount() != 0 {
		if err := retiredD4.send(ctx, maxFrame, send); err != nil {
			return err
		}
	}
	if ledger != nil {
		emitted, err := ledger.scanAt(ctx, activeReceiptWitness.highWater, nil, func(_ tarpReceiptPolicy, rec mutationreceipt.Receipt) error {
			f, err := ledger.frame(rec)
			if err != nil {
				return err
			}
			return send(f)
		})
		if err != nil {
			return err
		}
		if emitted != activeReceiptWitness {
			return errors.New("tarp Snapshot active receipts differ from preflight")
		}
	}
	if handoff != nil {
		if err := walkHandoffReceiptFrames(ctx, handoff.RetiredSpool, nil, send); err != nil {
			return err
		}
	}
	err = reader.WalkCounted(ctx, footer, emit)
	if err != nil {
		if originSection != nil && originSection.lookupErr != nil {
			return originSection.lookupErr
		}
		return err
	}
	return send(end)
}

func prepareHandoffReceiptFrames(ctx context.Context, capture ReceiptWholeStateCapture, frame *pb.SnapshotResponse,
	footer *pb.SnapshotFooter, maxFrame int, checkFrame func(*pb.SnapshotResponse) error,
) error {
	metadata := frame.GetHeader().GetReceiptMetadata()
	if metadata == nil || capture.RetiredSpool == nil || capture.ActiveSource != nil || len(capture.Receipts.Receipts) != 0 {
		return ErrAuthorSnapshotArtifact
	}
	clock, epochs, receipts := capture.RetiredSpool.Metadata()
	if clock != capture.Receipts.ClockHighWaterMillis || clock <= 0 || epochs > uint64(snapshotRetiredPolicyLimit) {
		return ErrAuthorSnapshotArtifact
	}
	metadata.ActivePolicy = receiptSnapshotPolicy(capture.Policy, capture.Receipts.PolicyFingerprint)
	metadata.ClockHighWaterUnixMs = uint64(clock)
	receiptPolicyBytes := 0
	baseSize := proto.Size(frame)
	if err := walkHandoffReceiptFrames(ctx, capture.RetiredSpool, func(epoch RetiredBaselineEpoch) error {
		policy := mutationreceipt.Config{Epoch: epoch.Policy.Epoch, Retention: epoch.Policy.Retention,
			MaxEntries: epoch.Policy.MaxEntries, MaxBytes: epoch.Policy.MaxBytes}
		receiptPolicyBytes += retiredSnapshotPolicyFieldBytes(policy)
		if baseSize+receiptPolicyBytes > maxFrame {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("Snapshot frame exceeds %d bytes", maxFrame))
		}
		metadata.RetiredPolicies = append(metadata.RetiredPolicies, receiptSnapshotPolicy(policy, epoch.Fingerprint))
		return nil
	}, checkFrame); err != nil {
		return err
	}
	footer.OriginCount = metadata.OriginSection.GetCount()
	footer.RetiredEpochCount, footer.RetiredReceiptCount = epochs, receipts
	return ValidateReceiptSnapshotFrame(frame)
}

func walkHandoffReceiptFrames(ctx context.Context, spool *RetiredBaselineSpool, policy func(RetiredBaselineEpoch) error,
	visit func(*pb.SnapshotResponse) error,
) error {
	for epoch, err := range spool.Epochs(ctx) {
		if err != nil {
			return err
		}
		if policy != nil {
			if err := policy(epoch); err != nil {
				return err
			}
		}
		for rec, err := range epoch.Rows {
			if err != nil {
				return err
			}
			row, err := borrowedReceiptSnapshotRow(rec)
			if err != nil {
				return err
			}
			if err := visit(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Receipt{Receipt: row}}); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}
