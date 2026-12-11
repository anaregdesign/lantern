package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

func wholeStateArchiveFixture(t *testing.T) wholeStateArchive {
	return wholeStateArchiveFixtureAt(t, time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC))
}

func wholeStateArchiveFixtureAt(t *testing.T, issued time.Time) wholeStateArchive {
	t.Helper()
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{9}, Retention: time.Hour, MaxEntries: 4, MaxBytes: 4096}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	id, err := mutationreceipt.NewID(policy.Epoch, issued, [24]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	intent := mutationreceipt.Intent{ID: id, Group: mutationreceipt.GroupID{8}, Count: 1, Kind: mutationreceipt.AddEdge,
		HasContrib: true, ContribID: mutationreceipt.ContribID{7}, Digest: mutationreceipt.IntentDigest([]byte("edge-add"))}
	tx, err := store.Begin(issued)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]mutationreceipt.Intent{intent}); err != nil || class != mutationreceipt.Fresh {
		t.Fatalf("classify = %v, %v", class, err)
	}
	if err := tx.Reserve([][]byte{[]byte("original-result")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	receipts, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	policy.ClockHighWater = receipts.ClockHighWater()
	origin := hlc.NodeID{2}
	ts := hlc.Timestamp{WallNs: issued.UnixNano(), Logical: 3, NodeID: origin}
	frameHLC := &pb.HLCTimestamp{WallNs: ts.WallNs, Logical: ts.Logical, NodeId: origin[:]}
	graph := []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			CutoffSeqPerOrigin: map[string]uint64{hex.EncodeToString(origin[:]): 7},
			CutoffLocalSeq:     11, CutoffHlc: frameHLC,
			Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		}}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{Vertex: &pb.Vertex{
			Key:   "tail",
			Value: &pb.Vertex_Nil{Nil: true},
		}, Hlc: frameHLC}}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{Vertex: &pb.Vertex{
			Key:   "head",
			Value: &pb.Vertex_Nil{Nil: true},
		}, Hlc: frameHLC}}},
		{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{Tail: "tail", Head: "head", Contributions: []*pb.SnapshotEdgeContribution{
			{Weight: 1.5, ContribId: intent.ContribID[:], Hlc: frameHLC},
		}}}},
		{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{VertexCount: 2, EdgeCount: 1}}},
	}
	return wholeStateArchive{Graph: graph, Receipts: receipts, Policy: policy,
		Origins: []dataruntime.OriginState{{Origin: origin, LastSeq: 7, LastHLC: ts}}}
}

type archiveShortWriter struct{}

func (archiveShortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestWholeStateArchiveRejectsShortWrite(t *testing.T) {
	size, err := writeValidatedWholeStateArchive(t.Context(), archiveShortWriter{}, wholeStateArchiveFixture(t))
	if size != 0 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write returned size=%d err=%v, want no identity and io.ErrShortWrite", size, err)
	}
}

func TestWholeStateArchiveReceiptRecord(t *testing.T) {
	a := wholeStateArchiveFixture(t)
	row := &a.Receipts.Receipts[0]
	row.Resource = mutationreceipt.ResourceIdentity{Key: "tail", Head: "head"}

	t.Run("Preflight", func(t *testing.T) {
		var output bytes.Buffer
		var writer archiveReceiptWriter
		const framedWidth = 5 + 152 + len("original-result") + len("tail") + len("head")
		current := wholeStateArchiveMaxBytes - framedWidth
		if _, err := writer.writeRecord(t.Context(), &output, wholeStateReceiptRecord, current+1, *row); !errors.Is(err, errWholeStateArchive) || output.Len() != 0 {
			t.Fatalf("one byte over limit wrote %d bytes: %v", output.Len(), err)
		}
		if end, err := writer.writeRecord(t.Context(), &output, wholeStateReceiptRecord, current, *row); err != nil ||
			end != wholeStateArchiveMaxBytes || output.Len() != framedWidth {
			t.Fatalf("exact fit wrote %d bytes, section ends at %d: %v", output.Len(), end, err)
		}
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"ShortWrite", io.ErrShortWrite},
		{"Canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stopped := false
			sink := archiveTestWriter(func(p []byte) (int, error) {
				if stopped {
					t.Fatal("continued writing after the Receipt key was interrupted")
				}
				if string(p) == row.Resource.Key {
					stopped = true
					if tc.err == io.ErrShortWrite {
						return len(p) - 1, nil
					}
					cancel()
				}
				return len(p), nil
			})
			if size, err := writeValidatedWholeStateArchive(ctx, sink, a); !stopped || size != 0 || !errors.Is(err, tc.err) {
				t.Fatalf("interrupted key: stopped=%t size=%d err=%v, want %v", stopped, size, err, tc.err)
			}
		})
	}
}

func TestWholeStateArchiveCapacityBounds(t *testing.T) {
	values := []int{0, -1, 1, math.MaxInt32}
	if strconv.IntSize == 64 {
		above := int64(math.MaxInt32) + 1
		wrapsToFour := int64(1)<<32 + 4
		values = append(values, int(above), int(wrapsToFour))
	}
	for _, value := range values {
		t.Run(strconv.Itoa(value), func(t *testing.T) {
			a := wholeStateArchiveFixture(t)
			a.Policy.MaxEntries = value
			valid := value > 0 && value <= math.MaxInt32
			if value > 0 {
				store, err := mutationreceipt.New(a.Policy)
				if err != nil {
					t.Fatal(err)
				}
				// Match the changed policy, so refusal cannot be attributed to
				// an unrelated fingerprint mismatch.
				a.Receipts.PolicyFingerprint = store.PolicyFingerprint()
			}
			err := validateWholeStateArchiveEncoding(t.Context(), a)
			if !valid {
				if !errors.Is(err, errWholeStateArchive) {
					t.Fatalf("archive accepted invalid capacity: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			if _, err := writeValidatedWholeStateArchive(t.Context(), &output, a); err != nil {
				t.Fatal(err)
			}
			if got := binary.BigEndian.Uint32(output.Bytes()[80:84]); int(got) != value {
				t.Fatalf("v4 archive encoded capacity %d, want %d", got, value)
			}
		})
	}
}

func TestWholeStateArchiveCanonicalEncoding(t *testing.T) {
	a := wholeStateArchiveFixture(t)
	a.Receipts.Receipts[0].Resource = mutationreceipt.ResourceIdentity{Key: "sys:logical:tail", Head: "data:logical:head"}
	// Golden from the original LANTARCH v4 encoder, including the footer.
	const wantSize = 691
	const wantDigest = "bfb7f383e1159b58d83080d3961e38a21f3c449c2386ab9f9258c4a977c30e5d"
	hash := sha256.New()
	size, err := writeValidatedWholeStateArchive(t.Context(), hash, a)
	if digest := hex.EncodeToString(hash.Sum(nil)); err != nil || size != wantSize || digest != wantDigest {
		t.Fatalf("canonical active section size=%d SHA-256=%s error=%v", size, digest, err)
	}
}

func TestWholeStateArchivePreservesReceiptKindsAndOpaqueResults(t *testing.T) {
	archive := wholeStateArchiveFixture(t)
	policy := archive.Policy
	policy.ClockHighWater = time.Time{}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	issued := time.Unix(
		0, archive.Graph[0].GetHeader().GetCutoffHlc().GetWallNs(),
	).Add(-time.Minute).Truncate(time.Millisecond)
	type receiptCase struct {
		kind   mutationreceipt.Kind
		result []byte
		seed   byte
	}
	cases := []receiptCase{
		{kind: mutationreceipt.PutVertex, result: []byte{1, 0, 0xff, 7}, seed: 0x21},
		{kind: mutationreceipt.DeleteVertex, result: []byte{0, 0xfe, 9}, seed: 0x22},
		{kind: mutationreceipt.DeleteEdgeContribution, result: []byte{0}, seed: 0x23},
	}
	for _, tc := range cases {
		id, err := mutationreceipt.NewID(policy.Epoch, issued, [24]byte{tc.seed})
		if err != nil {
			t.Fatal(err)
		}
		intent := mutationreceipt.Intent{
			ID: id, Group: mutationreceipt.GroupID{tc.seed}, Count: 1,
			Kind: tc.kind, Digest: mutationreceipt.IntentDigest([]byte{tc.seed}),
		}
		tx, err := store.Begin(issued)
		if err != nil {
			t.Fatal(err)
		}
		classification, _, err := tx.Classify([]mutationreceipt.Intent{intent})
		if err != nil || classification != mutationreceipt.Fresh {
			tx.Abort()
			t.Fatalf("classify %v = %v, %v", tc.kind, classification, err)
		}
		if err := tx.Reserve([][]byte{tc.result}); err != nil {
			tx.Abort()
			t.Fatal(err)
		}
		if err := tx.Stage(); err != nil {
			tx.Abort()
			t.Fatal(err)
		}
		tx.Commit()
	}
	archive.Receipts, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	archive.Policy.ClockHighWater = archive.Receipts.ClockHighWater()
	staged, err := stageBorrowedReceiptArchive(t.Context(), archive, archive.Policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range archive.Receipts.Receipts {
		row.Result[0] ^= 0xff
	}
	state, err := staged.Receipts.Snapshot()
	if err != nil || len(state.Receipts) != len(cases) {
		t.Fatalf("staged %d receipt rows, want %d: %v", len(state.Receipts), len(cases), err)
	}
	byKind := make(map[mutationreceipt.Kind][]byte, len(cases))
	for _, receipt := range state.Receipts {
		byKind[receipt.Kind] = receipt.Result
	}
	for _, tc := range cases {
		if got := byKind[tc.kind]; !bytes.Equal(got, tc.result) {
			t.Fatalf("staged %v result = %x, want %x", tc.kind, got, tc.result)
		}
	}
}

func TestWholeStateArchiveRejectsInconsistentCut(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*wholeStateArchive)
	}{
		{"legacy graph format", func(a *wholeStateArchive) {
			a.Graph[0].GetHeader().Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED
		}},
		{"graph-only format", func(a *wholeStateArchive) {
			a.Graph[0].GetHeader().Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
		}},
		{"unknown graph format", func(a *wholeStateArchive) { a.Graph[0].GetHeader().Format = pb.SnapshotFormat(99) }},
		{"RPC receipt metadata", func(a *wholeStateArchive) {
			a.Graph[0].GetHeader().ReceiptMetadata = &pb.SnapshotReceiptMetadata{}
		}},
		{"RPC receipt footer count", func(a *wholeStateArchive) {
			a.Graph[len(a.Graph)-1].GetFooter().ActiveReceiptCount = 1
		}},
		{"receipt policy", func(a *wholeStateArchive) { a.Policy.MaxBytes++ }},
		{"missing origin", func(a *wholeStateArchive) { a.Origins = nil }},
		{"origin cutoff drift", func(a *wholeStateArchive) { a.Origins[0].LastSeq++ }},
		{"graph footer drift", func(a *wholeStateArchive) { a.Graph[len(a.Graph)-1].GetFooter().EdgeCount++ }},
		{"contribution tombstone footer drift", func(a *wholeStateArchive) {
			a.Graph[len(a.Graph)-1].GetFooter().EdgeContributionTombstoneCount++
		}},
		{"graph order", func(a *wholeStateArchive) { a.Graph[1], a.Graph[3] = a.Graph[3], a.Graph[1] }},
		{"typed-nil Vertex entry", func(a *wholeStateArchive) {
			var entry *pb.SnapshotResponse_Vertex
			a.Graph[1].Entry = entry
		}},
		{"unknown nested graph field", func(a *wholeStateArchive) {
			a.Graph[1].GetVertex().ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
		}},
		{"receipt result drift", func(a *wholeStateArchive) { a.Receipts.Receipts[0].DeadlineMillis-- }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := wholeStateArchiveFixture(t)
			tc.edit(&a)
			if err := validateWholeStateArchiveEncoding(t.Context(), a); !errors.Is(err, errWholeStateArchive) {
				t.Fatalf("invalid cut accepted: %v", err)
			}
		})
	}
}

func TestWholeStateArchiveRejectsInvalidGraphPayload(t *testing.T) {
	badTimestamp := func() *timestamppb.Timestamp { return &timestamppb.Timestamp{Seconds: 253402300800} }
	insertBody := func(a *wholeStateArchive, frames ...*pb.SnapshotResponse) {
		a.Graph = append(a.Graph[:1], append(frames, a.Graph[1:]...)...)
	}
	for _, tc := range []struct {
		name string
		want string
		edit func(*wholeStateArchive)
	}{
		{"nil vertex", "invalid live vertex", func(a *wholeStateArchive) { a.Graph[1].GetVertex().Vertex = nil }},
		{"invalid vertex expiration", "invalid live vertex", func(a *wholeStateArchive) { a.Graph[1].GetVertex().Vertex.Expiration = badTimestamp() }},
		{"invalid vertex value timestamp", "invalid live vertex", func(a *wholeStateArchive) {
			a.Graph[1].GetVertex().Vertex.Value = &pb.Vertex_Timestamp{Timestamp: badTimestamp()}
		}},
		{"invalid vertex value duration", "invalid live vertex", func(a *wholeStateArchive) {
			a.Graph[1].GetVertex().Vertex.Value = &pb.Vertex_Duration{Duration: &durationpb.Duration{Seconds: 315576000001}}
		}},
		{"false vertex nil marker", "invalid live vertex", func(a *wholeStateArchive) {
			a.Graph[1].GetVertex().Vertex.Value = &pb.Vertex_Nil{Nil: false}
		}},
		{"invalid live vertex HLC", "invalid live vertex", func(a *wholeStateArchive) {
			a.Graph[1].GetVertex().Hlc = &pb.HLCTimestamp{WallNs: 1, NodeId: make([]byte, 16)}
		}},
		{"duplicate vertex", "duplicate live vertex", func(a *wholeStateArchive) { a.Graph[2].GetVertex().Vertex.Key = "tail" }},
		{"dangling edge", "live edge head is absent", func(a *wholeStateArchive) { a.Graph[3].GetEdge().Head = "missing" }},
		{"empty edge", "invalid live edge", func(a *wholeStateArchive) { a.Graph[3].GetEdge().Contributions = nil }},
		{"invalid edge Put floor", "invalid live edge Put floor", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Hlc = &pb.HLCTimestamp{WallNs: 1, NodeId: make([]byte, 16)}
		}},
		{"missing Add HLC", "invalid live edge Add HLC", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Contributions[0].Hlc = nil
		}},
		{"short Add ContribID", "invalid live edge ContribID length", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Contributions[0].ContribId = []byte{7}
		}},
		{"zero Add ContribID", "zero live edge Add ContribID", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Contributions[0].ContribId = make([]byte, 24)
		}},
		{"duplicate Add ContribID", "duplicate live edge Add ContribID", func(a *wholeStateArchive) {
			edge := a.Graph[3].GetEdge()
			edge.Contributions = append(edge.Contributions, proto.Clone(edge.Contributions[0]).(*pb.SnapshotEdgeContribution))
		}},
		{"Add does not follow Put floor", "invalid live edge Add HLC", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Hlc = proto.Clone(a.Graph[3].GetEdge().Contributions[0].GetHlc()).(*pb.HLCTimestamp)
		}},
		{"duplicate Put contribution", "duplicate live edge Put contribution", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Contributions = []*pb.SnapshotEdgeContribution{{Weight: 1}, {Weight: 2}}
		}},
		{"Put contribution HLC mismatch", "live edge Put contribution HLC mismatch", func(a *wholeStateArchive) {
			edge := a.Graph[3].GetEdge()
			edge.Hlc = proto.Clone(edge.Contributions[0].GetHlc()).(*pb.HLCTimestamp)
			edge.Contributions[0].ContribId = nil
			edge.Contributions[0].Hlc = proto.Clone(edge.Hlc).(*pb.HLCTimestamp)
			edge.Contributions[0].Hlc.WallNs++
		}},
		{"Put contribution lacks floor HLC", "live edge Put contribution lacks its floor HLC", func(a *wholeStateArchive) {
			edge := a.Graph[3].GetEdge()
			edge.Hlc = proto.Clone(edge.Contributions[0].GetHlc()).(*pb.HLCTimestamp)
			edge.Contributions[0].ContribId = nil
			edge.Contributions[0].Hlc = nil
		}},
		{"invalid contribution expiration", "invalid live edge contribution", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Contributions[0].Expiration = badTimestamp()
		}},
		{"NaN Add source", "non-finite live edge contribution weight", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Contributions[0].Weight = float32(math.NaN())
		}},
		{"negative infinity Add source", "non-finite live edge contribution weight", func(a *wholeStateArchive) {
			a.Graph[3].GetEdge().Contributions[0].Weight = float32(math.Inf(-1))
		}},
		{"positive infinity Put source", "non-finite live edge contribution weight", func(a *wholeStateArchive) {
			contribution := a.Graph[3].GetEdge().Contributions[0]
			contribution.ContribId = nil
			contribution.Hlc = nil
			contribution.Weight = float32(math.Inf(1))
		}},
		{"graph-only derived marker", "receipt Snapshot cannot contain a derived edge aggregate", func(a *wholeStateArchive) {
			edge := a.Graph[3].GetEdge()
			edge.Contributions = nil
			edge.DerivedAggregate = &pb.SnapshotEdgeDerivedAggregate{Weight: float32(math.Inf(1))}
		}},
		{"duplicate edge", "duplicate live edge", func(a *wholeStateArchive) {
			a.Graph = append(a.Graph[:4], append([]*pb.SnapshotResponse{proto.Clone(a.Graph[3]).(*pb.SnapshotResponse)}, a.Graph[4:]...)...)
			a.Graph[len(a.Graph)-1].GetFooter().EdgeCount++
		}},
		{"invalid vertex barrier", "invalid vertex causal barrier", func(a *wholeStateArchive) {
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "expired"}}})
			a.Graph[len(a.Graph)-1].GetFooter().VertexCausalBarrierCount++
		}},
		{"duplicate vertex barrier", "duplicate vertex causal barrier", func(a *wholeStateArchive) {
			barrier := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "expired", Hlc: a.Graph[0].GetHeader().GetCutoffHlc()}}}
			insertBody(a, barrier, proto.Clone(barrier).(*pb.SnapshotResponse))
			a.Graph[len(a.Graph)-1].GetFooter().VertexCausalBarrierCount += 2
		}},
		{"vertex older than its barrier", "live vertex is older than its causal barrier", func(a *wholeStateArchive) {
			barrier := proto.Clone(a.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			older := proto.Clone(barrier).(*pb.HLCTimestamp)
			older.WallNs--
			a.Graph[1].GetVertex().Hlc = older
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "tail", Hlc: barrier}}})
			a.Graph[len(a.Graph)-1].GetFooter().VertexCausalBarrierCount++
		}},
		{"invalid edge barrier", "invalid edge causal barrier", func(a *wholeStateArchive) {
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: "tail", Head: "head"}}})
			a.Graph[len(a.Graph)-1].GetFooter().EdgeCausalBarrierCount++
		}},
		{"edge floor differs from barrier", "live edge Put floor differs from its causal barrier", func(a *wholeStateArchive) {
			barrier := proto.Clone(a.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			floor := proto.Clone(barrier).(*pb.HLCTimestamp)
			floor.WallNs--
			a.Graph[3].GetEdge().Hlc = floor
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: "tail", Head: "head", Hlc: barrier}}})
			a.Graph[len(a.Graph)-1].GetFooter().EdgeCausalBarrierCount++
		}},
		{"edge floor lacks barrier", "live edge Put floor lacks a causal barrier", func(a *wholeStateArchive) {
			floor := proto.Clone(a.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			floor.WallNs--
			a.Graph[3].GetEdge().Hlc = floor
		}},
		{"invalid vertex tombstone", "invalid vertex tombstone", func(a *wholeStateArchive) {
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: "dead", Hlc: a.Graph[0].GetHeader().GetCutoffHlc(), Expiration: badTimestamp()}}})
			a.Graph[len(a.Graph)-1].GetFooter().VertexTombstoneCount++
		}},
		{"vertex barrier and tombstone overlap", "vertex causal barrier and tombstone overlap", func(a *wholeStateArchive) {
			stamp := a.Graph[0].GetHeader().GetCutoffHlc()
			insertBody(a,
				&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "dead", Hlc: stamp}}},
				&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: "dead", Hlc: stamp, Expiration: timestamppb.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))}}},
			)
			a.Graph[len(a.Graph)-1].GetFooter().VertexCausalBarrierCount++
			a.Graph[len(a.Graph)-1].GetFooter().VertexTombstoneCount++
		}},
		{"explicit vertex and tombstone overlap", "live vertex and tombstone overlap", func(a *wholeStateArchive) {
			stamp := a.Graph[0].GetHeader().GetCutoffHlc()
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
				VertexTombstone: &pb.SnapshotVertexTombstone{
					Key:        "tail",
					Hlc:        stamp,
					Expiration: timestamppb.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)),
				},
			}})
			a.Graph[len(a.Graph)-1].GetFooter().VertexTombstoneCount++
		}},
		{"invalid edge tombstone", "invalid edge tombstone", func(a *wholeStateArchive) {
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: "tail", Head: "head", Hlc: a.Graph[0].GetHeader().GetCutoffHlc()}}})
			a.Graph[len(a.Graph)-1].GetFooter().EdgeTombstoneCount++
		}},
		{"edge barrier and tombstone overlap", "edge causal barrier and tombstone overlap", func(a *wholeStateArchive) {
			stamp := proto.Clone(a.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
			stamp.WallNs--
			a.Graph[3].GetEdge().Hlc = stamp
			insertBody(a,
				&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: "tail", Head: "head", Hlc: stamp}}},
				&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: "tail", Head: "head", Hlc: stamp, Expiration: timestamppb.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))}}},
			)
			a.Graph[len(a.Graph)-1].GetFooter().EdgeCausalBarrierCount++
			a.Graph[len(a.Graph)-1].GetFooter().EdgeTombstoneCount++
		}},
		{"edge Add not newer than tombstone", "live edge Add does not follow tombstone", func(a *wholeStateArchive) {
			insertBody(a, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{
				Tail: "tail", Head: "head", Hlc: a.Graph[0].GetHeader().GetCutoffHlc(),
				Expiration: timestamppb.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)),
			}}})
			a.Graph[len(a.Graph)-1].GetFooter().EdgeTombstoneCount++
		}},
		{"short contribution tombstone ID", "invalid edge contribution tombstone", func(a *wholeStateArchive) {
			addContributionTombstoneToArchive(a, graphcache.ContribID{8}, time.Now().Add(time.Hour))
			a.Graph[1].GetEdgeContributionTombstone().ContribId = []byte{8}
		}},
		{"duplicate contribution tombstone", "duplicate edge contribution tombstone", func(a *wholeStateArchive) {
			addContributionTombstoneToArchive(a, graphcache.ContribID{8}, time.Now().Add(time.Hour))
			addContributionTombstoneToArchive(a, graphcache.ContribID{8}, time.Now().Add(time.Hour))
		}},
		{"contribution tombstone unknown origin", "invalid edge contribution tombstone", func(a *wholeStateArchive) {
			addContributionTombstoneToArchive(a, graphcache.ContribID{8}, time.Now().Add(time.Hour))
			a.Graph[1].GetEdgeContributionTombstone().Hlc.NodeId[0]++
		}},
		{"contribution tombstone missing D4 deadline", "invalid edge contribution tombstone", func(a *wholeStateArchive) {
			addContributionTombstoneToArchive(a, graphcache.ContribID{8}, time.Now().Add(time.Hour))
			a.Graph[1].GetEdgeContributionTombstone().Expiration = nil
		}},
		{"later Add overlaps contribution tombstone", "live edge Add and contribution tombstone overlap", func(a *wholeStateArchive) {
			addContributionTombstoneToArchive(a, graphcache.ContribID{7}, time.Now().Add(time.Hour))
			a.Graph[1].GetEdgeContributionTombstone().Hlc.WallNs--
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := wholeStateArchiveFixture(t)
			tc.edit(&a)
			if err := validateWholeStateArchiveEncoding(t.Context(), a); !errors.Is(err, errWholeStateArchive) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("malformed graph validation = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWholeStateArchiveRejectsNonFiniteSourceBeforeStaging(t *testing.T) {
	for _, weight := range []struct {
		name  string
		value float32
	}{
		{"NaN", float32(math.NaN())},
		{"positive infinity", float32(math.Inf(1))},
		{"negative infinity", float32(math.Inf(-1))},
	} {
		t.Run(weight.name, func(t *testing.T) {
			archive := wholeStateArchiveFixture(t)
			archive.Graph[3].GetEdge().Contributions[0].Weight = weight.value
			candidate, err := stageBorrowedReceiptArchive(t.Context(), archive, archive.Policy, nil)
			if candidate != nil || !errors.Is(err, errWholeStateArchive) {
				t.Fatalf("invalid source archive yielded candidate=%p, err=%v", candidate, err)
			}
		})
	}
}

func TestWholeStateArchiveAcceptsCausalAndLocalOnlyGraphPayload(t *testing.T) {
	a := wholeStateArchiveFixture(t)
	cutoff := a.Graph[0].GetHeader().GetCutoffHlc()
	putFloor := proto.Clone(cutoff).(*pb.HLCTimestamp)
	putFloor.WallNs--
	deadline := timestamppb.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	body := []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "expired-v", Hlc: cutoff}}},
		{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: "tail", Head: "head", Hlc: putFloor}}},
		{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: "deleted-v", Hlc: cutoff, Expiration: deadline}}},
		{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: "deleted-v", Head: "head", Hlc: cutoff, Expiration: deadline}}},
	}
	a.Graph = append(a.Graph[:1], append(body, a.Graph[1:]...)...)
	a.Graph[len(a.Graph)-1].GetFooter().VertexCausalBarrierCount = 1
	a.Graph[len(a.Graph)-1].GetFooter().EdgeCausalBarrierCount = 1
	a.Graph[len(a.Graph)-1].GetFooter().VertexTombstoneCount = 1
	a.Graph[len(a.Graph)-1].GetFooter().EdgeTombstoneCount = 1
	a.Graph[5].GetVertex().Hlc = nil // local-only live vertex has no HLC
	a.Graph[5].GetVertex().Vertex.Value = &pb.Vertex_Nil{Nil: true}
	edge := a.Graph[7].GetEdge()
	add := edge.Contributions[0]
	edge.Hlc = putFloor
	edge.Contributions = []*pb.SnapshotEdgeContribution{
		{Weight: 2, Hlc: putFloor}, // zero ContribID is the single Put row
		add,                        // Add retains its own later causal position
	}
	if err := validateWholeStateArchiveEncoding(t.Context(), a); err != nil {
		t.Fatalf("causal graph archive: %v", err)
	}
}

func TestWholeStateArchiveAcceptsNewerAddOverRetainedEdgeTombstone(t *testing.T) {
	a := wholeStateArchiveFixture(t)
	older := proto.Clone(a.Graph[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp)
	older.WallNs--
	marker := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{
		Tail: "tail", Head: "head", Hlc: older,
		Expiration: timestamppb.New(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)),
	}}}
	a.Graph = append(a.Graph[:1], append([]*pb.SnapshotResponse{marker}, a.Graph[1:]...)...)
	a.Graph[len(a.Graph)-1].GetFooter().EdgeTombstoneCount++
	if err := validateWholeStateArchiveEncoding(t.Context(), a); err != nil {
		t.Fatalf("newer Add over retained tombstone: %v", err)
	}
}
