package backup

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

type receiptBackupStaticReadDir struct {
	entries  []os.DirEntry
	index    int
	readErr  error
	closeErr error
}

func (d *receiptBackupStaticReadDir) ReadDir(n int) ([]os.DirEntry, error) {
	if d.index == len(d.entries) {
		if d.readErr != nil {
			err := d.readErr
			d.readErr = nil
			return nil, err
		}
		return nil, io.EOF
	}
	end := min(d.index+n, len(d.entries))
	entries := d.entries[d.index:end]
	d.index = end
	return entries, nil
}

func (d *receiptBackupStaticReadDir) Close() error {
	return d.closeErr
}

func (b *Backupper) graphPoints(ctx context.Context) ([]graphPoint, error) {
	var points []graphPoint
	err := b.scanGraphPoints(ctx, func(point graphPoint) error {
		points = append(points, point)
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(points, func(i, j int) bool { return points[i].id > points[j].id })
	return points, nil
}

type archiveTestWriter func([]byte) (int, error)

func (w archiveTestWriter) Write(p []byte) (int, error) { return w(p) }

func producerCapture(a wholeStateArchive) dataruntime.ReceiptWholeStateCapture {
	retired, err := mutationreceipt.NewRetiredCatalog(mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch:    a.Policy.Epoch,
		MaxEntries:     a.Policy.MaxEntries,
		MaxBytes:       a.Policy.MaxBytes,
		ClockHighWater: a.Receipts.ClockHighWater(),
	})
	if err != nil {
		panic(err)
	}
	retiredSnapshot, err := retired.Snapshot(a.Receipts.ClockHighWater())
	if err != nil {
		panic(err)
	}
	return dataruntime.ReceiptWholeStateCapture{
		Graph: a.Graph, Receipts: a.Receipts, Retired: retiredSnapshot,
		Policy: a.Policy, Origins: a.Origins,
	}
}

func stageBorrowedReceiptArchive(
	ctx context.Context,
	archive wholeStateArchive,
	expected mutationreceipt.Config,
	configure func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*dataruntime.ReceiptBaselineCandidate, error) {
	candidate, _, err := (ReceiptBaselineCodec{}).StageReceiptBaselineCapture(
		ctx, producerCapture(archive), dataruntime.BorrowedGraphFrames, expected, time.Hour, configure,
	)
	return candidate, err
}

func addContributionTombstoneToArchive(a *wholeStateArchive, id graphcache.ContribID, deadline time.Time) {
	cutoff := a.Graph[0].GetHeader().GetCutoffHlc()
	frame := &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
			EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
				Tail: "tail", Head: "head", ContribId: append([]byte(nil), id[:]...),
				Hlc:        proto.Clone(cutoff).(*pb.HLCTimestamp),
				Expiration: timestamppb.New(deadline),
			},
		},
	}
	a.Graph = append(a.Graph[:1], append([]*pb.SnapshotResponse{frame}, a.Graph[1:]...)...)
	a.Graph[len(a.Graph)-1].GetFooter().EdgeContributionTombstoneCount++
}

func producerRetiredSnapshot(
	t testing.TB,
	active mutationreceipt.Config,
	highWaterMillis int64,
	seed byte,
) mutationreceipt.RetiredCatalogSnapshot {
	t.Helper()
	retiredEpoch := mutationreceipt.Epoch{seed}
	if retiredEpoch == active.Epoch {
		retiredEpoch[1] = 1
	}
	policy := mutationreceipt.Config{
		Epoch: retiredEpoch, Retention: 7 * 24 * time.Hour,
		MaxEntries: active.MaxEntries, MaxBytes: active.MaxBytes,
		ClockHighWater: time.UnixMilli(highWaterMillis),
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	issued := time.UnixMilli(highWaterMillis)
	id, err := mutationreceipt.NewID(retiredEpoch, issued, [24]byte{seed, 1})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.Begin(issued)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	intent := mutationreceipt.Intent{
		ID: id, Group: mutationreceipt.GroupID{seed, 2}, Count: 1,
		Kind: mutationreceipt.PutVertex, Digest: mutationreceipt.IntentDigest([]byte{seed, 3}),
	}
	classification, _, err := tx.Classify([]mutationreceipt.Intent{intent})
	if err != nil || classification != mutationreceipt.Fresh {
		t.Fatalf("classify retired receipt = %v, %v", classification, err)
	}
	if err := tx.Reserve([][]byte{{seed, 4}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return mutationreceipt.RetiredCatalogSnapshot{
		Version:              1,
		ClockHighWaterMillis: highWaterMillis,
		Epochs: []mutationreceipt.RetiredEpochSnapshot{{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch: retiredEpoch, Retention: policy.Retention,
				MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes,
			},
			State: state,
		}},
	}
}

func producerEmptyRetiredSnapshot(
	t testing.TB,
	active mutationreceipt.Config,
	highWaterMillis int64,
) mutationreceipt.RetiredCatalogSnapshot {
	t.Helper()
	catalog, err := mutationreceipt.NewRetiredCatalog(mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch:    active.Epoch,
		MaxEntries:     active.MaxEntries,
		MaxBytes:       active.MaxBytes,
		ClockHighWater: time.UnixMilli(highWaterMillis),
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := catalog.Snapshot(time.UnixMilli(highWaterMillis))
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func testBackupper(t *testing.T, cfg Config) *Backupper {
	t.Helper()
	graph := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	rt, err := dataruntime.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{7}, graph, mutationlog.Options{Capacity: 8}, cfg.NamespaceFormat)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return NewGraphStore(rt, cfg, nil, nil)
}

func testConfig(dir string) Config {
	return Config{Enabled: true, Dir: dir, Interval: time.Hour, Retain: 3, InstanceID: "node-a", RestoreOnStart: true}
}
