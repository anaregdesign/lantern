package backup

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"google.golang.org/protobuf/proto"
)

func TestReceiptBaselineCaptureStagingOwnsInputs(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	archive.Receipts.Receipts[0].Resource = mutationreceipt.ResourceIdentity{Key: "sys:public-tail", Head: "data:public-head"}
	capture := producerCapture(archive)
	capture.Retired = producerRetiredSnapshot(t, archive.Policy, archive.Receipts.ClockHighWaterMillis, 0x72)
	capture.Retired.Epochs[0].State.Receipts[0].Resource.Key = "retired:vertex"
	capture.Graph[1].GetVertex().GetVertex().Value = &pb.Vertex_Bytes{Bytes: []byte("first")}
	capture.Graph[2].GetVertex().GetVertex().Value = &pb.Vertex_Bytes{Bytes: []byte("other")}
	wantGraph := proto.CloneOf(capture.Graph[1].GetVertex().GetVertex())
	wantReceipts := capture.Receipts
	wantReceipts.Receipts = append([]mutationreceipt.Receipt(nil), capture.Receipts.Receipts...)
	wantReceipts.Receipts[0].Result = bytes.Clone(wantReceipts.Receipts[0].Result)
	wantRetired := capture.Retired.Clone()
	codec := ReceiptBaselineCodec{}
	staged, frames, err := codec.StageReceiptBaselineCapture(t.Context(), capture, dataruntime.BorrowedGraphFrames, archive.Policy, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if staged.CutoffLocalSeq != archive.Graph[0].GetHeader().GetCutoffLocalSeq() ||
		staged.CutoffHLC != archive.Origins[0].LastHLC ||
		!reflect.DeepEqual(staged.Origins, archive.Origins) ||
		staged.Policy != archive.Policy ||
		len(frames) != len(capture.Graph) {
		t.Fatal("direct staging changed baseline provenance")
	}
	for i := range frames {
		if !proto.Equal(frames[i], capture.Graph[i]) {
			t.Fatalf("canonical graph frame %d changed", i)
		}
	}
	capture.Graph[1].GetVertex().GetVertex().Key = "mutated"
	capture.Graph[1].GetVertex().GetVertex().GetBytes()[0]++
	capture.Receipts.Receipts[0].Result[0] ^= 1
	capture.Retired.Epochs[0].State.Receipts[0].Result[0] ^= 1
	capture.Origins[0].LastSeq++
	if got, ok := staged.Graph.GetVertex(wantGraph.Key); !ok || !proto.Equal(got, wantGraph) ||
		!proto.Equal(frames[1].GetVertex().GetVertex(), wantGraph) {
		t.Fatal("staged graph or publication frames retained caller ownership")
	}
	receipts, err := staged.Receipts.Snapshot()
	if err != nil || !reflect.DeepEqual(receipts, wantReceipts) {
		t.Fatalf("staged active receipts changed: %v, %v", receipts, err)
	}
	if !reflect.DeepEqual(staged.Retired, wantRetired) ||
		staged.Origins[0].LastSeq == capture.Origins[0].LastSeq {
		t.Fatal("staged retired receipts or origins retained caller ownership")
	}
}

func TestReceiptBaselineCaptureStagingRejectsMalformedCuts(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	codec := ReceiptBaselineCodec{}
	t.Run("missing footer", func(t *testing.T) {
		capture := producerCapture(archive)
		capture.Graph = capture.Graph[:len(capture.Graph)-1]
		if result, frames, err := codec.StageReceiptBaselineCapture(t.Context(), capture, dataruntime.BorrowedGraphFrames, archive.Policy, time.Hour, nil); result != nil || frames != nil || !errors.Is(err, errWholeStateArchive) {
			t.Fatalf("partial graph staged: %v, %v, %v", result, frames, err)
		}
	})
	// Both archive checks must preserve the exact detached evidence contract,
	// including canonical zero values previously checked by rebuilding a Store.
	for _, tc := range []struct {
		name   string
		mutate func(*dataruntime.ReceiptWholeStateCapture)
		want   error
	}{
		{"active invalid deadline", func(c *dataruntime.ReceiptWholeStateCapture) {
			c.Receipts.Receipts[0].DeadlineMillis++
		}, errWholeStateArchive},
		{"retired invalid deadline", func(c *dataruntime.ReceiptWholeStateCapture) {
			c.Retired.Epochs[0].State.Receipts[0].DeadlineMillis++
		}, errReceiptCombinedBaseline},
		{"nil retired catalog", func(c *dataruntime.ReceiptWholeStateCapture) {
			c.Retired.Epochs = nil
		}, errReceiptCombinedBaseline},
		{"empty but present retired result", func(c *dataruntime.ReceiptWholeStateCapture) {
			c.Retired.Epochs[0].State.Receipts[0].Result = []byte{}
		}, errReceiptCombinedBaseline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := producerCapture(wholeStateArchiveFixture(t))
			capture.Retired = producerRetiredSnapshot(t, capture.Policy, capture.Receipts.ClockHighWaterMillis, 0x72)
			tc.mutate(&capture)
			if result, frames, err := codec.StageReceiptBaselineCapture(t.Context(), capture, dataruntime.BorrowedGraphFrames,
				capture.Policy, time.Hour, nil); result != nil || frames != nil || !errors.Is(err, tc.want) {
				t.Fatalf("invalid baseline staged: %v, %v, %v", result, frames, err)
			}
			if digest, size, err := codec.DigestCombinedReceiptBaseline(t.Context(), capture); digest != [32]byte{} || size != 0 ||
				!errors.Is(err, tc.want) {
				t.Fatalf("invalid baseline produced digest: %x, %d, %v", digest, size, err)
			}
		})
	}
	t.Run("canonical empty retired result", func(t *testing.T) {
		capture := producerCapture(wholeStateArchiveFixture(t))
		capture.Retired = producerRetiredSnapshot(t, capture.Policy, capture.Receipts.ClockHighWaterMillis, 0x72)
		member := &capture.Retired.Epochs[0]
		if member.State.Receipts[0].Kind != mutationreceipt.PutVertex {
			t.Fatal("fixture must use an opaque result")
		}
		member.State.Receipts[0].Result = nil
		// Golden from the original container encoder with a nil Original.
		const wantSize = 1149
		const wantDigest = "8f6de0884e326dde879fea38fc9ca75f539a36f00141679b65d389e90735a551"
		digest, size, err := codec.DigestCombinedReceiptBaseline(t.Context(), capture)
		if err != nil || size != wantSize || hex.EncodeToString(digest[:]) != wantDigest {
			t.Fatalf("nil opaque result changed archive digest: %x, %d, %v", digest, size, err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		capture := producerCapture(archive)
		if result, frames, err := codec.StageReceiptBaselineCapture(ctx, capture, dataruntime.BorrowedGraphFrames, archive.Policy, time.Hour, nil); result != nil || frames != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled baseline staged: %v, %v, %v", result, frames, err)
		}
		if digest, size, err := codec.DigestCombinedReceiptBaseline(ctx, capture); digest != [32]byte{} || size != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled baseline published a digest: %x, %d, %v", digest, size, err)
		}
	})
}

func TestReceiptBaselineCaptureStagingTakesOwnedFrames(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	capture := producerCapture(archive)
	codec := ReceiptBaselineCodec{}
	wantDigest, wantSize, err := codec.DigestCombinedReceiptBaseline(t.Context(), capture)
	if err != nil {
		t.Fatal(err)
	}
	staged, frames, err := codec.StageReceiptBaselineCapture(t.Context(), capture, dataruntime.OwnedGraphFrames, archive.Policy, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != len(capture.Graph) {
		t.Fatalf("staged %d frames, want %d", len(frames), len(capture.Graph))
	}
	for i := range frames {
		if frames[i] != capture.Graph[i] {
			t.Fatalf("staging copied owned graph frame %d", i)
		}
	}
	weight, _, ok := staged.Graph.GetEdgeDetail("tail", "head")
	if !ok || weight != 1.5 {
		t.Fatalf("staged Edge weight = %v, present = %v", weight, ok)
	}
	capture.Graph = frames
	digest, size, err := codec.DigestCombinedReceiptBaseline(t.Context(), capture)
	if err != nil || digest != wantDigest || size != wantSize {
		t.Fatalf("staging changed canonical digest or size: %x, %d, %v", digest, size, err)
	}
}

func TestReceiptBaselineCaptureOwnedFramesRequireCanonicalWire(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	capture := producerCapture(archive)
	capture.Graph[1].GetVertex().GetVertex().ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
	result, frames, err := (ReceiptBaselineCodec{}).StageReceiptBaselineCapture(t.Context(), capture, dataruntime.OwnedGraphFrames, archive.Policy, time.Hour, nil)
	if result != nil || frames != nil || !errors.Is(err, errWholeStateArchive) {
		t.Fatalf("staged graph with unknown Vertex field: candidate=%v frames=%d err=%v", result, len(frames), err)
	}
}

func TestSealedReceiptBaselineSourcePreservesCanonicalDigestAndRetryInput(t *testing.T) {
	ctx := t.Context()
	frames, policy := receiptSnapshotCollectorFixtureWithContributionRemoval(t)
	config := receiptSnapshotRetiredConfig(policy)
	candidate, err := newReceiptSnapshotTestCollector(t, t.TempDir(), policy, receiptSnapshotCollectorLimits()).
		collect(ctx, &receiptSnapshotTestStream{frames: frames, current: -1}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := candidate.Close(); err != nil {
			t.Error(err)
		}
	})
	streamed, err := candidate.takeGraphSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	detached, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, config)
	if err != nil {
		t.Fatal(err)
	}
	codec := ReceiptBaselineCodec{}
	if streamed.ActiveSource == nil || len(streamed.Receipts.Receipts) != 0 || len(detached.Receipts.Receipts) == 0 {
		t.Fatal("sealed capture did not leave the active rows in its replay source")
	}
	collected := streamed.Receipts
	for row, err := range streamed.ActiveSource.Rows(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		collected.Receipts = append(collected.Receipts, row)
	}
	if !equalReceiptSnapshotState(collected, detached.Receipts) {
		t.Fatal("sealed capture changed the canonical receipt rows")
	}
	staged, graphFrames, err := codec.StageReceiptBaselineCapture(ctx, streamed, dataruntime.OwnedGraphFrames, policy, time.Hour, nil)
	if err != nil || staged == nil || staged.PrepareGraph == nil || staged.Graph != nil || staged.Receipts != nil || len(graphFrames) != 2 {
		t.Fatalf("owned sealed candidate allocated a materialized Store or Graph: %+v/%d/%v", staged, len(graphFrames), err)
	}
	if _, _, err := codec.StageReceiptBaselineCapture(ctx, streamed, dataruntime.BorrowedGraphFrames, policy, time.Hour, nil); !errors.Is(err, errWholeStateArchive) {
		t.Fatalf("borrowed input took sealed fast path: %v", err)
	}
	invalid := streamed
	invalid.ActiveSource = nil
	invalid.Receipts.Receipts = append([]mutationreceipt.Receipt(nil), collected.Receipts...)
	invalid.Receipts.Receipts[0].Result = []byte{}
	if err := mutationreceipt.ValidateSnapshot(invalid.Policy, invalid.Receipts); err != nil {
		t.Fatalf("test result should be structurally valid before canonical validation: %v", err)
	}
	if _, _, err := codec.StageReceiptBaselineCapture(ctx, invalid, dataruntime.OwnedGraphFrames, policy, time.Hour, nil); !errors.Is(err, errWholeStateArchive) {
		t.Fatalf("sealed staging accepted noncanonical active receipt bytes: %v", err)
	}
	streamed.RetiredSource = nil
	for _, epoch := range []byte{0x71, 0x72} {
		// A retry may use a different observed retired union. The Graph
		// stays byte-identical and its replay input must remain readable.
		retired := producerRetiredSnapshot(t, detached.Policy, detached.Receipts.ClockHighWaterMillis, epoch)
		streamed.Retired, detached.Retired = retired, retired
		wantDigest, wantSize, err := codec.DigestCombinedReceiptBaseline(ctx, detached)
		if err != nil {
			t.Fatal(err)
		}
		gotDigest, gotSize, err := codec.DigestCombinedReceiptBaseline(ctx, streamed)
		if err != nil || gotSize != wantSize || gotDigest != wantDigest {
			t.Fatalf("streamed digest = %x, %d, %v", gotDigest, gotSize, err)
		}
	}
	if len(streamed.Graph) != 2 {
		t.Fatal("verified handoff retained body frames")
	}
	if _, err := candidate.spool.WriteAt([]byte{0xff}, int64(candidate.metadata.SpoolBytes-1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := codec.DigestCombinedReceiptBaseline(ctx, streamed); err == nil {
		t.Fatal("digest accepted modified spool bytes on retry")
	}
}

func BenchmarkReceiptBaselineGraphFrames(b *testing.B) {
	const vertices, valueBytes = 128, 64 << 10
	archive := wholeStateArchive{Graph: make([]*pb.SnapshotResponse, 0, vertices)}
	for i := range vertices {
		vertex := &pb.Vertex{Key: strconv.Itoa(i), Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{byte(i)}, valueBytes)}}
		archive.Graph = append(archive.Graph, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{Vertex: vertex}}})
	}
	for _, tc := range []struct {
		name      string
		ownership dataruntime.ReceiptBaselineGraphOwnership
	}{{"Borrowed", dataruntime.BorrowedGraphFrames}, {"Owned", dataruntime.OwnedGraphFrames}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(vertices * valueBytes)
			for b.Loop() {
				if frames, err := prepareReceiptBaselineGraph(b.Context(), archive, tc.ownership); err != nil || len(frames) != vertices {
					b.Fatalf("stage %d frames: %v", len(frames), err)
				}
			}
		})
	}
}
