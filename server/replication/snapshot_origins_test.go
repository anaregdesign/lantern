package replication

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func graphSnapshotOriginTestFrames() []*pb.SnapshotResponse {
	frames := graphInstallerLifecycleFrames()
	header := frames[0].GetHeader()
	header.NamespaceFormat = keyspace.Version
	header.CutoffSeqPerOrigin = nil
	frames[1].GetVertex().GetVertex().Key = "data:installed"
	first := snapshotorigin.AppendRow(nil, snapshotorigin.Row{Origin: hlc.NodeID{1}, LastSeq: 7})
	second := snapshotorigin.AppendRow(nil, snapshotorigin.Row{Origin: hlc.NodeID{2}, LastSeq: 9, LastHLC: hlc.Timestamp{WallNs: 9, NodeID: hlc.NodeID{2}}})
	var raw []byte
	raw = append(raw, first...)
	raw = append(raw, second...)
	digest := sha256.Sum256(raw)
	header.GraphOriginSection = &pb.SnapshotOriginSection{Count: 2, Sha256: digest[:]}
	emptyRetirement := sha256.Sum256(nil)
	header.RetiredD4Section = &pb.SnapshotRetiredD4Section{Sha256: emptyRetirement[:]}
	frames[len(frames)-1].GetFooter().OriginCount = 2
	chunk := func(start uint64, rows []byte) *pb.SnapshotResponse {
		return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_OriginChunk{
			OriginChunk: &pb.SnapshotOriginChunk{Start: start, Rows: rows},
		}}
	}
	return slices.Insert(frames, 1, chunk(0, first), chunk(1, second))
}

type graphSnapshotOriginTestApplier struct {
	*snapshotLifecycleMutationApplier
	origins *GraphSnapshotOriginSource
	clock   hlc.Timestamp
}

func (a *graphSnapshotOriginTestApplier) ApplySnapshotOriginWatermarks(_ context.Context, source *GraphSnapshotOriginSource, clock hlc.Timestamp) error {
	*a.events = append(*a.events, "origins")
	a.origins, a.clock = source, clock
	return nil
}

func (a *graphSnapshotOriginTestApplier) BeginSnapshotInstallChecked(ctx context.Context, check func() error) (func(bool) error, error) {
	finish, err := a.snapshotLifecycleMutationApplier.BeginSnapshotInstallChecked(ctx, check)
	if err != nil {
		return nil, err
	}
	return func(verified bool) error {
		if verified {
			if _, found, err := a.origins.Point(ctx, hlc.NodeID{2}); err != nil || !found {
				return errors.Join(fmt.Errorf("missing owned Origin at finish: %v", found), err, finish(false))
			}
			if err := a.origins.ReleaseAfterReplay(); err != nil {
				return errors.Join(err, finish(false))
			}
		}
		return finish(verified)
	}, nil
}

func checkGraphSnapshotOriginTestSource(t *testing.T, ctx context.Context, source *GraphSnapshotOriginSource) {
	t.Helper()
	var rows []snapshotorigin.Row
	for row, err := range source.Rows(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	want := []snapshotorigin.Row{{Origin: hlc.NodeID{1}, LastSeq: 7}, {Origin: hlc.NodeID{2}, LastSeq: 9, LastHLC: hlc.Timestamp{WallNs: 9, NodeID: hlc.NodeID{2}}}}
	if source.Count() != uint64(len(want)) || !slices.Equal(rows, want) {
		t.Fatalf("sealed cutoff rows = %+v, want %+v", rows, want)
	}
	if point, found, err := source.Point(ctx, hlc.NodeID{3}); err != nil || found || point != (snapshotorigin.Row{}) {
		t.Fatalf("missing cutoff = %v/%t/%v", point, found, err)
	}
	if point, found, err := source.Point(ctx, want[1].Origin); err != nil || !found || point != want[1] {
		t.Fatalf("exact author cutoff = %v/%t/%v", point, found, err)
	}
}

func TestGraphSnapshotCountedOriginCustody(t *testing.T) {
	for _, mode := range []string{"direct hidden", "declined then live", "scratch release failure"} {
		t.Run(mode, func(t *testing.T) {
			config := testGraphSnapshotSpoolConfig(t)
			frames := graphSnapshotOriginTestFrames()
			ctx := context.WithValue(t.Context(), graphSnapshotOriginRequestKey{}, true)
			var events []string
			apply := &graphSnapshotOriginTestApplier{
				snapshotLifecycleMutationApplier: &snapshotLifecycleMutationApplier{events: &events},
			}
			graph := &snapshotLifecycleGraph{events: &events}
			var source *GraphSnapshotOriginSource
			var vertices int
			target := initialGraphSnapshotTestTarget(func(ctx context.Context, initial *InitialGraphSnapshotSource) (bool, error, error) {
				source = initial.Origins()
				checkGraphSnapshotOriginTestSource(t, ctx, source)
				if err := source.ReleaseAfterReplay(); err == nil {
					t.Fatal("Origin scratch closed before the graph replay")
				}
				if mode != "direct hidden" {
					return false, nil, nil
				}
				if err := initial.Replay(
					func(graphcache.SnapshotVertexCausalBarrier[string]) error { return nil },
					func(graphcache.SnapshotEdgeCausalBarrier[string]) error { return nil },
					func(graphcache.SnapshotVertexTombstone[string]) error { return nil },
					func(graphcache.SnapshotEdgeTombstone[string]) error { return nil },
					func(graphcache.SnapshotEdgeContributionTombstone[string]) error { return nil },
					func(row graphcache.SnapshotVertex[string, *pb.Vertex]) error {
						vertices++
						return nil
					},
					func(graphcache.EdgeKey[string], bool, func(func(graphcache.SnapshotContribution) error) error) error {
						return errors.New("unexpected Edge")
					},
				); err != nil {
					return false, nil, err
				}
				checkGraphSnapshotOriginTestSource(t, ctx, source)
				if err := source.ReleaseAfterReplay(); err != nil {
					return false, nil, err
				}
				return true, nil, nil
			})
			installer := NewStoredGraphOnlySnapshotInstaller(apply, graph, target, config).(*graphOnlySnapshotInstaller)
			var owner *snapshotScratch
			closeErr := errors.New("controlled Origin scratch owner release")
			installer.newScratch = func(ctx context.Context, config GraphSnapshotSpoolConfig) (*snapshotScratch, error) {
				var err error
				owner, err = newSnapshotScratch(ctx, config)
				if err == nil && mode == "scratch release failure" {
					owner.afterOwnerClose = func() error { return closeErr }
				}
				return owner, err
			}
			result, err := installSnapshot(ctx, installer, &snapshotSliceStream{frames: frames})
			if mode == "scratch release failure" {
				if !errors.Is(err, closeErr) || slices.Contains(apply.finishes, true) {
					t.Fatalf("cleanup failure reached verified finish: events=%v error=%v", events, err)
				}
			} else if err != nil || result.Graph.Vertices != 1 || result.Header.GetGraphOriginSection().GetCount() != 2 ||
				len(result.Header.GetCutoffSeqPerOrigin()) != 0 {
				t.Fatalf("counted result = %+v, err=%v", result, err)
			}
			if mode == "direct hidden" {
				if vertices != 1 || len(events) != 0 {
					t.Fatalf("hidden replay leaked into fallback: vertices=%d events=%v", vertices, events)
				}
			} else if apply.origins != source || apply.cutoffs != nil || apply.clock != (hlc.Timestamp{WallNs: 30, NodeID: hlc.NodeID{1}}) {
				t.Fatalf("fallback lost its original counted cut: %+v/%+v", apply.origins, apply.clock)
			}
			if _, _, err := source.Point(ctx, hlc.NodeID{1}); err == nil {
				t.Fatal("released Origin scratch was still readable")
			}
			assertSnapshotStageScratchReleased(t, owner, config)
		})
	}
}

func TestGraphSnapshotCountedOriginRefusesBeforeLiveAdmission(t *testing.T) {
	for _, name := range []string{
		"unnegotiated descriptor", "missing descriptor", "inline cutoffs", "bad header clock",
		"moved chunk", "late chunk", "offset gap", "duplicate row", "empty chunk",
		"partial row", "short section", "digest drift", "footer count drift", "declared size",
		"unknown C2 Origin", "missing retirement section", "invalid retirement digest", "final transport error",
	} {
		t.Run(name, func(t *testing.T) {
			frames := graphSnapshotOriginTestFrames()
			header := frames[0].GetHeader()
			config := testGraphSnapshotSpoolConfig(t)
			negotiated := true
			var receiveErr error
			switch name {
			case "unnegotiated descriptor":
				negotiated = false
			case "missing descriptor":
				header.GraphOriginSection = nil
			case "missing retirement section":
				header.RetiredD4Section = nil
			case "invalid retirement digest":
				header.RetiredD4Section.Sha256[0] ^= 1
			case "inline cutoffs":
				header.CutoffSeqPerOrigin = map[string]uint64{"01000000000000000000000000000000": 7}
			case "bad header clock":
				header.CutoffHlc.WallNs = 0
			case "moved chunk":
				frames[2], frames[3] = frames[3], frames[2]
			case "late chunk":
				frames = append(frames, proto.CloneOf(frames[2]))
			case "offset gap":
				frames[2].GetOriginChunk().Start = 3
			case "duplicate row":
				frames[2].GetOriginChunk().Rows = bytes.Clone(frames[1].GetOriginChunk().GetRows())
			case "empty chunk":
				frames[1].GetOriginChunk().Rows = nil
			case "partial row":
				frames[2].GetOriginChunk().Rows = []byte{1}
			case "short section":
				frames = slices.Delete(frames, 2, 3)
			case "digest drift":
				header.GetGraphOriginSection().Sha256[0] ^= 1
			case "footer count drift":
				frames[len(frames)-1].GetFooter().OriginCount++
			case "declared size":
				header.GetGraphOriginSection().Count = config.MaxDiskBytes
			case "unknown C2 Origin":
				origin := hlc.NodeID{3}
				id := graphcache.ContribID{1}
				marker := &pb.SnapshotEdgeContributionTombstone{
					Tail: "data:t", Head: "data:h", Hlc: &pb.HLCTimestamp{NodeId: origin[:], WallNs: 29},
					ContribId: id[:], Expiration: timestamppb.New(time.Now().Add(time.Hour)),
				}
				frames = slices.Insert(frames, 3, &pb.SnapshotResponse{
					Entry: &pb.SnapshotResponse_EdgeContributionTombstone{EdgeContributionTombstone: marker},
				})
				frames[len(frames)-1].GetFooter().EdgeContributionTombstoneCount++
			case "final transport error":
				receiveErr = io.ErrUnexpectedEOF
			}
			ctx := context.WithValue(t.Context(), graphSnapshotOriginRequestKey{}, negotiated)
			var events []string
			apply := &graphSnapshotOriginTestApplier{
				snapshotLifecycleMutationApplier: &snapshotLifecycleMutationApplier{events: &events},
			}
			graph := &snapshotLifecycleGraph{events: &events}
			target := initialGraphSnapshotTestTarget(func(context.Context, *InitialGraphSnapshotSource) (bool, error, error) {
				t.Fatal("invalid Origin section reached hidden custody")
				return false, nil, nil
			})
			installer := NewStoredGraphOnlySnapshotInstaller(apply, graph, target, config).(*graphOnlySnapshotInstaller)
			var owner *snapshotScratch
			installer.newScratch = func(ctx context.Context, config GraphSnapshotSpoolConfig) (*snapshotScratch, error) {
				var err error
				owner, err = newSnapshotScratch(ctx, config)
				return owner, err
			}
			if got, err := installSnapshot(ctx, installer, &snapshotSliceStream{frames: frames, err: receiveErr}); err == nil ||
				got.Header != nil || len(events) != 0 {
				t.Fatalf("malformed Snapshot reached live state: %+v/%v events=%v", got, err, events)
			}
			assertSnapshotStageScratchReleased(t, owner, config)
		})
	}
}

func TestGraphSnapshotCountedOriginWireRejectsAmbiguousProtobuf(t *testing.T) {
	frames := graphSnapshotOriginTestFrames()
	chunk, err := proto.Marshal(frames[1])
	if err != nil {
		t.Fatal(err)
	}
	footer, err := proto.Marshal(frames[len(frames)-1])
	if err != nil {
		t.Fatal(err)
	}
	encodedRows := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), frames[1].GetOriginChunk().GetRows())
	explicitZero := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 0)
	explicitZero = protowire.AppendBytes(protowire.AppendTag(nil, 11, protowire.BytesType), append(explicitZero, encodedRows...))
	for _, raw := range [][]byte{append(bytes.Clone(chunk), footer...), explicitZero} {
		codec := &boundedSnapshotProtoCodec{remaining: 1 << 16, graphOrigin: true}
		if err := codec.Unmarshal(raw, &pb.SnapshotResponse{}); err == nil {
			t.Fatal("noncanonical Origin frame survived the native codec")
		}
		if err := codec.Unmarshal(chunk, &pb.SnapshotResponse{}); err != nil {
			t.Fatalf("canonical Origin frame: %v", err)
		}
	}
}
