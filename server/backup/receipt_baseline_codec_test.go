package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

func TestReceiptBaselineDigestPreservesCanonicalArchive(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	capture := producerCapture(archive)
	capture.Retired = producerRetiredSnapshot(t, archive.Policy, archive.Receipts.ClockHighWaterMillis, 0x72)

	// These values come from the original LANTCBLN v3 byte encoder.
	const wantSize = 1151
	const wantDigest = "38dc5d91a1e03959e79d267e268e44e9a867c4358f0cb8dc173ef88a37baf8b1"
	digest, size, err := (ReceiptBaselineCodec{}).DigestCombinedReceiptBaseline(t.Context(), capture)
	if err != nil || size != wantSize || hex.EncodeToString(digest[:]) != wantDigest {
		t.Fatalf("canonical baseline digest=%x size=%d err=%v", digest, size, err)
	}
}

func TestReceiptBaselineStreamsWideOriginals(t *testing.T) {
	ctx := t.Context()
	a := wholeStateArchiveFixture(t)
	a.Policy.MaxBytes = 8 << 20
	store, err := mutationreceipt.New(a.Policy)
	if err != nil {
		t.Fatal(err)
	}
	a.Receipts.PolicyFingerprint = store.PolicyFingerprint()
	active := &a.Receipts.Receipts[0]
	active.Result = []byte{0x3f, 0xc0, 0, 0} // The Add Original, 1.5.
	active.Resource = mutationreceipt.ResourceIdentity{
		Key: strings.Repeat("t", (2<<20)-1) + "\u00e9", Head: strings.Repeat("h", (1<<20)+3),
	}
	capture := producerCapture(a)
	capture.Retired = producerRetiredSnapshot(t, a.Policy, a.Receipts.ClockHighWaterMillis, 0x72)
	retired := &capture.Retired.Epochs[0].State.Receipts[0]
	retired.Result = []byte{byte(pb.PutOutcome_PUT_OUTCOME_EXPIRED)}
	retired.LifecycleReduction = true
	retired.Resource.Key = strings.Repeat("r", (4<<20)+1)
	a, catalog, err := validateReceiptBaselineCapture(ctx, capture)
	if err != nil {
		t.Fatal(err)
	}

	// The original writer's section digests include framing, counts and checksum.
	for _, tc := range []struct {
		name, digest string
		size         int
		write        func(io.Writer) (int, error)
	}{
		{"Active", "0f2f86023c0d1a569c6be8a7a286076517abfc07701575f25e9576ac855533f3", 3146379, func(w io.Writer) (int, error) {
			return writeValidatedWholeStateArchive(ctx, w, a)
		}},
		{"Retired", "bf325b0431217655615abc97d93550e461a48c509353eaefbd04d7f99e8cb258", 4194669, func(w io.Writer) (int, error) {
			return writeRetiredCatalogArchiveSource(ctx, w, a.Policy, catalog, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := sha256.New()
			var largest int
			size, err := tc.write(archiveTestWriter(func(p []byte) (int, error) {
				largest = max(largest, len(p))
				return h.Write(p)
			}))
			if digest := hex.EncodeToString(h.Sum(nil)); err != nil || size != tc.size || digest != tc.digest {
				t.Errorf("section size=%d SHA-256=%s error=%v", size, digest, err)
			}
			if largest > 4096 {
				t.Errorf("section emitted a %d-byte fragment, want at most 4096", largest)
			}
		})
	}
}

type receiptBaselineArchiveCheckingCodec struct {
	ReceiptBaselineCodec
	check func(context.Context, dataruntime.ReceiptWholeStateCapture, [32]byte, uint64)
}

func (c receiptBaselineArchiveCheckingCodec) DigestCombinedReceiptBaseline(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) ([32]byte, uint64, error) {
	digest, size, err := c.ReceiptBaselineCodec.DigestCombinedReceiptBaseline(ctx, capture)
	if err == nil {
		c.check(ctx, capture, digest, size)
	}
	return digest, size, err
}

func TestReceiptBaselineCodecRejectsInconsistentRetiredCatalog(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	clock := archive.Receipts.ClockHighWaterMillis
	otherClock := clock + 1
	overCapacity := producerEmptyRetiredSnapshot(t, archive.Policy, clock)
	for i := range archive.Policy.MaxEntries + 1 {
		state := producerRetiredSnapshot(t, archive.Policy, clock, 0x74+byte(i))
		overCapacity.Epochs = append(overCapacity.Epochs, state.Epochs[0])
	}
	codec := ReceiptBaselineCodec{}
	for _, tc := range []struct {
		name  string
		state mutationreceipt.RetiredCatalogSnapshot
		want  error
	}{
		{"empty at a different clock", producerEmptyRetiredSnapshot(t, archive.Policy, otherClock), errReceiptCombinedBaseline},
		{"nonempty at a different clock", producerRetiredSnapshot(t, archive.Policy, otherClock, 0x74), errReceiptCombinedBaseline},
		{"over aggregate capacity", overCapacity, mutationreceipt.ErrRetiredCatalogCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.state.ClockHighWaterMillis != clock {
				if err := validateRetiredCatalogArchive(archive.Policy, otherClock, tc.state); err != nil {
					t.Fatalf("retired fixture is not internally canonical: %v", err)
				}
			}
			capture := producerCapture(archive)
			capture.Retired = tc.state
			if digest, size, err := codec.DigestCombinedReceiptBaseline(t.Context(), capture); digest != [32]byte{} || size != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("invalid retired state produced digest=%x size=%d: %v", digest, size, err)
			}
			if staged, frames, err := codec.StageReceiptBaselineCapture(t.Context(), capture, dataruntime.BorrowedGraphFrames,
				archive.Policy, time.Hour, nil); staged != nil || frames != nil || !errors.Is(err, tc.want) {
				t.Fatalf("invalid retired state staged: candidate=%v frames=%d err=%v", staged, len(frames), err)
			}
		})
	}
}

func TestReceiptBaselineCodecDurableRuntimeInstallRestartAndSuffixReplay(t *testing.T) {
	issued := time.Now().UTC().Truncate(time.Millisecond)
	archive := wholeStateArchiveFixtureAt(t, issued)
	removed := graphcache.ContribID{0x78}
	deadline := issued.Add(2 * time.Hour)
	addContributionTombstoneToArchive(&archive, removed, deadline)
	capture := producerCapture(archive)
	capture.Retired = producerRetiredSnapshot(
		t,
		archive.Policy,
		archive.Receipts.ClockHighWaterMillis,
		0x75,
	)
	secondEpoch := producerRetiredSnapshot(t, archive.Policy, archive.Receipts.ClockHighWaterMillis, 0x76)
	capture.Retired.Epochs = append(capture.Retired.Epochs, secondEpoch.Epochs...)
	checkedSpoolDigest := false
	codec := receiptBaselineArchiveCheckingCodec{
		check: func(ctx context.Context, prepared dataruntime.ReceiptWholeStateCapture, digest [32]byte, size uint64) {
			if prepared.RetiredSpool == nil || len(prepared.Retired.Epochs) != 0 {
				t.Fatal("durable install did not use the retired spool")
			}
			prepared.RetiredSpool = nil
			prepared.Retired = capture.Retired
			wantDigest, wantSize, err := (ReceiptBaselineCodec{}).DigestCombinedReceiptBaseline(ctx, prepared)
			if err != nil || size != wantSize || digest != wantDigest {
				t.Fatalf("spooled retired archive changed the canonical digest: got=%x/%d want=%x/%d err=%v", digest, size, wantDigest, wantSize, err)
			}
			checkedSpoolDigest = true
		},
	}
	path := filepath.Join(t.TempDir(), "graph")
	config := dataruntime.ReceiptDatabaseConfig{
		Path:       path,
		Receipt:    archive.Policy,
		Log:        mutationlog.Options{Capacity: 8, SubscriberBuffer: 2},
		DefaultTTL: time.Hour,
		ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graphcache.EnablePrefixIndex(graph)
			graph.EnableSearchIndex(
				func(key string, _ *pb.Vertex) search.Document { return search.Text(key) },
				strings.Compare,
			)
			return nil
		},
		NodeID:        hlc.NodeID{0x44},
		Now:           archive.Policy.ClockHighWater,
		BaselineCodec: codec,
	}
	runtime, err := dataruntime.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	graphIdentity := runtime.GraphCache()
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	replication := runtime.Replication()
	if err := runtime.CertifyInstallation(primary, replication); err != nil {
		t.Fatal(err)
	}
	if err := primary.InstallReceiptBaseline(context.Background(), capture); err != nil {
		t.Fatal(err)
	}
	if !checkedSpoolDigest {
		t.Fatal("install did not hash its prepared spool")
	}
	if runtime.GraphCache() != graphIdentity {
		t.Fatal("baseline install replaced the GraphCache object")
	}
	if got, _, ok := graphIdentity.GetEdgeDetail("tail", "head"); !ok || got != 1.5 {
		t.Fatalf("installed baseline edge = %v, %t", got, ok)
	}
	if got := graphIdentity.SnapshotReplication().Tombstones.EdgeContributions; len(got) != 1 ||
		got[0].ContribID != removed || !got[0].Expiration.Equal(deadline) {
		t.Fatalf("installed baseline per-ID floor = %+v", got)
	}
	if length, _, evicted := runtime.MutationLogStats(); length != 0 || evicted != 1 {
		t.Fatalf("post-marker log = len %d evicted %d, want 0 and 1", length, evicted)
	}
	if _, err := primary.PutVertex(context.Background(), &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: "suffix-searchable", Expiration: timestamppb.New(time.Now().Add(time.Hour))},
	}); err != nil {
		t.Fatal(err)
	}
	if length, _, evicted := runtime.MutationLogStats(); length != 1 || evicted != 1 {
		t.Fatalf("post-suffix log = len %d evicted %d, want 1 and 1", length, evicted)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}

	config.Now = archive.Policy.ClockHighWater
	restarted, err := dataruntime.OpenReceiptDatabase(t.Context(), config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	restartedPrimary := restarted.Executor().WithTombstoneTTL(time.Hour)
	restartedReplication := restarted.Replication()
	if err := restarted.CertifyInstallation(restartedPrimary, restartedReplication); err != nil {
		t.Fatal(err)
	}
	source, policy, err := restarted.ReceiptWholeStateBackupSource(
		restartedPrimary,
		restartedReplication,
	)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := source.Capture(t.Context(), policy)
	if err != nil {
		t.Fatal(err)
	}
	wantRetired := capture.Retired
	wantRetired.ClockHighWaterMillis = recovered.Receipts.ClockHighWaterMillis
	for i := range wantRetired.Epochs {
		wantRetired.Epochs[i].State.ClockHighWaterMillis = recovered.Receipts.ClockHighWaterMillis
	}
	if recovered.Retired.ClockHighWaterMillis != recovered.Receipts.ClockHighWaterMillis ||
		!reflect.DeepEqual(recovered.Retired, wantRetired) {
		t.Fatalf("restarted retired catalog = %+v, want %+v", recovered.Retired, wantRetired)
	}
	if recovered.Graph[len(recovered.Graph)-1].GetFooter().GetEdgeContributionTombstoneCount() != 1 {
		t.Fatal("post-restart backup capture lost the per-ID floor")
	}
	staged := restarted.GraphCache().SnapshotReplication().Tombstones.EdgeContributions
	if len(staged) != 1 || staged[0].ContribID != removed ||
		!staged[0].Expiration.Equal(deadline) {
		t.Fatalf("restart lost the per-ID D4 deadline: %+v", staged)
	}
	if restarted.GraphCache().AddEdgeWithExpirationContribHLC(
		"tail", "head", 9, time.Now().Add(time.Hour), removed,
		hlc.Timestamp{WallNs: staged[0].HLC.WallNs + 1, NodeID: staged[0].HLC.NodeID},
	) {
		t.Fatal("restart allowed a delayed Add to resurrect the removed ID")
	}
	if got, _, ok := restarted.GraphCache().GetEdgeDetail("tail", "head"); !ok || got != 1.5 {
		t.Fatalf("restarted baseline edge = %v, %t", got, ok)
	}
	if vertex, ok := restarted.GraphCache().GetVertex("suffix-searchable"); !ok || vertex.GetKey() != "suffix-searchable" {
		t.Fatalf("suffix replay vertex = %+v, %t", vertex, ok)
	}
	hits := restarted.GraphCache().SearchVertices("suffix", 10, "")
	if len(hits) == 0 || hits[0].ID != "suffix-searchable" {
		t.Fatalf("rebuilt suffix search index = %+v", hits)
	}
	if length, _, evicted := restarted.MutationLogStats(); length != 1 || evicted != 1 {
		t.Fatalf("restarted suffix log = len %d evicted %d, want 1 and 1", length, evicted)
	}
}

func TestReceiptBaselineCodecRestartReapsNaturallyExpiredTombstone(t *testing.T) {
	// Keep the live interval independent of real baseline persistence speed.
	// The same one-second TTL then expires on the bubble clock (#1821).
	synctest.Test(t, func(t *testing.T) {
		issued := time.Now().Truncate(time.Millisecond)
		expiration := issued.Add(time.Second)
		archive := wholeStateArchiveFixtureAt(t, issued)
		stamp := archive.Graph[0].GetHeader().GetCutoffHlc()
		archive.Graph = append(
			archive.Graph[:1],
			append([]*pb.SnapshotResponse{{
				Entry: &pb.SnapshotResponse_EdgeTombstone{
					EdgeTombstone: &pb.SnapshotEdgeTombstone{
						Tail: "expired", Head: "floor",
						Hlc: stamp, Expiration: timestamppb.New(expiration),
					},
				},
			}}, archive.Graph[1:]...)...,
		)
		archive.Graph[len(archive.Graph)-1].GetFooter().EdgeTombstoneCount = 1

		path := filepath.Join(t.TempDir(), "graph")
		config := dataruntime.ReceiptDatabaseConfig{
			Path: path, Receipt: archive.Policy,
			Log:        mutationlog.Options{Capacity: 8, SubscriberBuffer: 2},
			DefaultTTL: time.Hour,
			ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				graphcache.EnablePrefixIndex(graph)
				return nil
			},
			NodeID: hlc.NodeID{0x44}, Now: issued, BaselineCodec: ReceiptBaselineCodec{},
		}
		runtime, err := dataruntime.OpenReceiptDatabase(t.Context(), config, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func(closeOwned func() error) {
			if err := closeOwned(); err != nil {
				t.Errorf("close owned runtime.Close: %v", err)
			}
		}(runtime.Close)
		primary := runtime.Executor()
		if err := primary.InstallReceiptBaseline(context.Background(), producerCapture(archive)); err != nil {
			t.Fatal(err)
		}
		if got := runtime.GraphCache().SnapshotReplication().Tombstones.Edges; len(got) != 1 {
			t.Fatalf("live installed tombstone = %+v", got)
		}
		if err := runtime.Close(); err != nil {
			t.Fatal(err)
		}
		if wait := time.Until(expiration.Add(20 * time.Millisecond)); wait > 0 {
			time.Sleep(wait)
		}

		config.Now = expiration.Add(time.Second)
		restarted, err := dataruntime.OpenReceiptDatabase(t.Context(), config, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func(closeOwned func() error) {
			if err := closeOwned(); err != nil {
				t.Errorf("close owned restarted.Close: %v", err)
			}
		}(restarted.Close)
		if got := restarted.GraphCache().SnapshotReplication().Tombstones.Edges; len(got) != 0 {
			t.Fatalf("restart resurrected expired tombstone: %+v", got)
		}
		if _, _, ok := restarted.GraphCache().GetEdgeDetail("expired", "floor"); ok {
			t.Fatal("restart resurrected an edge behind the expired tombstone")
		}
	})
}
