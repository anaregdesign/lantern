package replication

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type initialGraphSnapshotTestTarget func(context.Context, *InitialGraphSnapshotSource) (bool, error, error)

func (f initialGraphSnapshotTestTarget) InstallInitialGraphSnapshot(ctx context.Context, source *InitialGraphSnapshotSource) (bool, error, error) {
	return f(ctx, source)
}

func TestInitialGraphSnapshotSourceReplaysVerifiedCut(t *testing.T) {
	frames := snapshotStageTestFramesWithEdge()
	deadline := time.Date(2037, time.April, 1, 0, 0, 0, 1, time.UTC)
	vertexFrame := frames[1].GetVertex()
	vertexFrame.Vertex.Value = &pb.Vertex_String_{String_: "original"}
	vertexFrame.Vertex.Expiration = timestamppb.New(deadline.Add(time.Hour))
	edge := frames[2].GetEdge()
	edge.Hlc = frames[0].GetHeader().GetCutoffHlc()
	edge.NoEndpointCreation = true
	edge.SourcePart = 1
	laterID, earlierID := graphcache.ContribID{2}, graphcache.ContribID{1}
	edge.Contributions = []*pb.SnapshotEdgeContribution{
		{Weight: math.Float32frombits(1 << 31), ContribId: laterID[:], Hlc: &pb.HLCTimestamp{WallNs: 32, NodeId: edge.Hlc.NodeId}},
		{Weight: 1, Hlc: edge.Hlc},
	}
	footer := frames[3].GetFooter()
	footer.VertexCausalBarrierCount, footer.EdgeCausalBarrierCount = 1, 1
	footer.EdgeCount = 2
	frames = slices.Insert(frames, 3, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
		Tail: edge.Tail, Head: edge.Head, Hlc: edge.Hlc, NoEndpointCreation: true, SourcePart: 2, LastSourcePart: true,
		Contributions: []*pb.SnapshotEdgeContribution{
			{Weight: 2, ContribId: earlierID[:], Hlc: &pb.HLCTimestamp{WallNs: 31, NodeId: edge.Hlc.NodeId}, Expiration: timestamppb.New(deadline)},
		},
	}}}, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
		Tail: edge.Head, Head: edge.Tail,
		Contributions: []*pb.SnapshotEdgeContribution{
			{Weight: 3, ContribId: laterID[:], Hlc: edge.Contributions[0].GetHlc()},
		},
	}}})
	frames = slices.Insert(frames, 1,
		&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
			VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "prior", Hlc: edge.Hlc},
		}},
		&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{
			EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: edge.Tail, Head: edge.Head, Hlc: edge.Hlc},
		}},
	)
	stream := &snapshotStageObservedStream{
		SnapshotStream: &snapshotSliceStream{frames: frames},
		after: func(open bool) {
			if !open {
				// The transport can release and reuse decoded messages at EOF.
				frames[0].GetHeader().CutoffSeqPerOrigin["origin-a"] = 99
				vertexFrame.Vertex.Key = "reused"
				edge.Contributions[0].Weight = 99
			}
		},
	}
	var events []string
	apply := &snapshotLifecycleMutationApplier{events: &events}
	graph := graphcache.NewGraphCache[string, *pb.Vertex](0)
	config := testGraphSnapshotSpoolConfig(t)
	indexWarning := errors.New("controlled index warning after staging")
	var source *InitialGraphSnapshotSource
	var owner *snapshotScratch
	target := initialGraphSnapshotTestTarget(func(_ context.Context, capture *InitialGraphSnapshotSource) (bool, error, error) {
		source = capture
		if stream.receives != len(frames)+1 || !source.EarliestEdgeSourceDeadline().Equal(deadline) ||
			!source.EarliestVertexDeadline().Equal(deadline.Add(time.Hour)) {
			t.Fatalf("target received incomplete capture or wrong expiry: reads=%d Vertex=%v Edge=%v",
				stream.receives, source.EarliestVertexDeadline(), source.EarliestEdgeSourceDeadline())
		}
		if !source.SupportsSeededMerge() {
			t.Fatal("valid Add before reset did not qualify for seeded replay")
		}
		header := source.Header()
		if header.GetCutoffSeqPerOrigin()["origin-a"] != 7 {
			t.Fatalf("header reused transport data: %v", header)
		}
		header.CutoffSeqPerOrigin["origin-a"] = 42
		var probed []graphcache.ContribID
		found, err := source.ContainsProtectedSources(3, func(key graphcache.EdgeKey[string], row graphcache.SnapshotContribution) bool {
			if key != (graphcache.EdgeKey[string]{Tail: "installed", Head: "other"}) || row.DerivedAggregate {
				t.Fatalf("unexpected protected Source: %v %v", key, row)
			}
			probed = append(probed, row.ContribID)
			switch row.ContribID {
			case laterID:
				if math.Float32bits(row.Weight) != 1<<31 || row.HLC.WallNs != 32 || !row.Expiration.IsZero() {
					t.Fatalf("wrong permanent Source: %+v", row)
				}
			case earlierID:
				if row.Weight != 2 || row.HLC.WallNs != 31 || !row.Expiration.Equal(deadline) {
					t.Fatalf("wrong finite Source: %+v", row)
				}
			default:
				t.Fatalf("probe offered an unidentified Source: %+v", row)
			}
			return true
		})
		if err != nil || found || !slices.Equal(probed, []graphcache.ContribID{laterID, earlierID}) {
			t.Fatalf("missing third Source should fail without consuming replay: found=%t probed=%v err=%v", found, probed, err)
		}
		var seen []string
		err = source.Replay(
			func(barrier graphcache.SnapshotVertexCausalBarrier[string]) error {
				seen = append(seen, fmt.Sprint("vertex-barrier:", barrier.Key, "/", barrier.HLC.WallNs))
				return nil
			},
			func(barrier graphcache.SnapshotEdgeCausalBarrier[string]) error {
				seen = append(seen, fmt.Sprint("barrier:", barrier.Tail, "->", barrier.Head, "/", barrier.HLC.WallNs))
				return nil
			},
			func(graphcache.SnapshotVertexTombstone[string]) error { return errors.New("unexpected Vertex D4") },
			func(graphcache.SnapshotEdgeTombstone[string]) error { return errors.New("unexpected Edge D4") },
			func(graphcache.SnapshotEdgeContributionTombstone[string]) error {
				return errors.New("unexpected Contribution D4")
			},
			func(vertex graphcache.SnapshotVertex[string, *pb.Vertex]) error {
				seen = append(seen, vertex.Key)
				if vertex.Value.GetString_() != "original" || !vertex.Expiration.Equal(deadline.Add(time.Hour)) {
					t.Fatalf("wrong verified Vertex: %v", vertex)
				}
				return nil
			},
			func(key graphcache.EdgeKey[string], protected bool, visit func(func(graphcache.SnapshotContribution) error) error) error {
				seen = append(seen, key.Tail+"->"+key.Head)
				if protected != (key.Tail == "installed") {
					t.Fatal("Edge replay changed its endpoint rule")
				}
				return visit(func(row graphcache.SnapshotContribution) error {
					seen = append(seen, fmt.Sprint(row.ContribID[0], "/", row.Weight, "/", row.HLC.WallNs))
					return nil
				})
			},
		)
		if err != nil {
			return false, nil, err
		}
		if !slices.Equal(seen, []string{"vertex-barrier:prior/30", "barrier:installed->other/30", "installed",
			"installed->other", "2/-0/32", "0/1/30", "1/2/31", "other->installed", "2/3/32"}) {
			t.Fatalf("staged replay changed wire order or Source fields: %v", seen)
		}
		assertSnapshotStageScratchReleased(t, owner, config)
		return true, indexWarning, source.Check()
	})
	installer := NewStoredGraphOnlySnapshotInstaller(apply, graph, target, config).(*graphOnlySnapshotInstaller)
	installer.newScratch = func(ctx context.Context, config GraphSnapshotSpoolConfig) (*snapshotScratch, error) {
		var err error
		owner, err = newSnapshotScratch(ctx, config)
		return owner, err
	}
	result, err := installer.Install(t.Context(), stream)
	wantCounts := SnapshotGraphCounts{Vertices: 1, Edges: 2, VertexCausalBarriers: 1, EdgeCausalBarriers: 1}
	if err != nil || source == nil || len(events) != 0 || result.Graph != wantCounts ||
		result.Header.GetCutoffSeqPerOrigin()["origin-a"] != 7 || !errors.Is(result.searchIndexErr, indexWarning) {
		t.Fatalf("sealed dispatch did not return the validated cut: result=%+v live=%v err=%v", result, events, err)
	}
	if err := source.Check(); err == nil {
		t.Fatal("target retained a live source after returning")
	}
}

func TestInitialGraphSnapshotRejectsInvalidMidFrameReset(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*pb.SnapshotEdge)
		want   string
	}{
		{"Add before reset at cutoff", func(edge *pb.SnapshotEdge) {
			edge.Contributions[0].Hlc = edge.Hlc
		}, "Add is not newer than the Put floor"},
		{"Add after reset at cutoff", func(edge *pb.SnapshotEdge) {
			edge.Contributions[2].Hlc = edge.Hlc
		}, "Add is not newer than the Put floor"},
		{"duplicate ID across reset", func(edge *pb.SnapshotEdge) {
			edge.Contributions[2].ContribId = edge.Contributions[0].ContribId
		}, "duplicate live edge contribution"},
		{"duplicate reset", func(edge *pb.SnapshotEdge) {
			edge.Contributions = append(edge.Contributions, edge.Contributions[1])
		}, "duplicate or zero live edge Put identity"},
	} {
		t.Run(test.name, func(t *testing.T) {
			frames := snapshotStageTestFramesWithEdge()
			stamp := frames[0].GetHeader().GetCutoffHlc()
			edge := frames[2].GetEdge()
			edge.Hlc = stamp
			early, late := graphcache.ContribID{1}, graphcache.ContribID{2}
			edge.Contributions = []*pb.SnapshotEdgeContribution{
				{Weight: 2, ContribId: early[:], Hlc: &pb.HLCTimestamp{WallNs: stamp.GetWallNs() + 1, NodeId: stamp.GetNodeId()}},
				{Weight: 3, Hlc: stamp},
				{Weight: 5, ContribId: late[:], Hlc: &pb.HLCTimestamp{WallNs: stamp.GetWallNs() + 2, NodeId: stamp.GetNodeId()}},
			}
			test.change(edge)
			var events []string
			apply := &snapshotLifecycleMutationApplier{events: &events}
			graph := &snapshotLifecycleGraph{events: &events}
			target := initialGraphSnapshotTestTarget(func(context.Context, *InitialGraphSnapshotSource) (bool, error, error) {
				t.Fatal("invalid Edge reached the sealed stage")
				return false, nil, nil
			})
			installer := NewStoredGraphOnlySnapshotInstaller(apply, graph, target, testGraphSnapshotSpoolConfig(t))
			result, err := installer.Install(t.Context(), &snapshotSliceStream{frames: frames})
			if connect.CodeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), test.want) || result.Header != nil || len(events) != 0 {
				t.Fatalf("invalid Edge crossed publication admission: result=%+v events=%v err=%v", result, events, err)
			}
		})
	}
}

func TestInitialGraphSnapshotDispatchFallsBackBeforeReplay(t *testing.T) {
	for _, mode := range []string{"decline", "missing format", "unordered namespaced Vertex decline", "earlier key", "duplicate key", "empty key", "vertex tombstone with edge", "unordered vertex tombstone", "unordered vertex barrier", "duplicate vertex barrier", "malformed vertex barrier", "unordered edge barrier", "duplicate edge barrier", "derived aggregate", "finite derived aggregate", "stamped derived aggregate", "failed EOF"} {
		t.Run(mode, func(t *testing.T) {
			frames := graphInstallerLifecycleFrames()
			var terminal error
			switch mode {
			case "missing format":
				frames[0].GetHeader().Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED
			case "earlier key", "duplicate key", "empty key", "unordered namespaced Vertex decline":
				key := map[string]string{
					"earlier key": "a", "duplicate key": "installed", "empty key": "",
					"unordered namespaced Vertex decline": "data:a",
				}[mode]
				if mode == "unordered namespaced Vertex decline" {
					frames[0].GetHeader().NamespaceFormat = keyspace.Version
					frames[1].GetVertex().GetVertex().Key = "data:installed"
				}
				frames[2].GetFooter().VertexCount++
				frames = append(frames[:2:2], &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{
					Vertex: &pb.SnapshotVertex{Vertex: &pb.Vertex{Key: key}},
				}}, frames[2])
			case "vertex tombstone with edge", "unordered vertex tombstone":
				makeTombstone := func(key string) *pb.SnapshotResponse {
					return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
						VertexTombstone: &pb.SnapshotVertexTombstone{
							Key: key, Hlc: frames[0].GetHeader().GetCutoffHlc(),
							Expiration: timestamppb.New(time.Date(2037, time.April, 1, 0, 0, 0, 0, time.UTC)),
						},
					}}
				}
				if mode == "vertex tombstone with edge" {
					frames = snapshotStageTestFramesWithEdge()
					frames[len(frames)-1].GetFooter().VertexTombstoneCount = 1
					frames = slices.Insert(frames, 1, makeTombstone("prior"))
				} else {
					frames[2].GetFooter().VertexTombstoneCount = 2
					frames = slices.Insert(frames, 1, makeTombstone("z"), makeTombstone("a"))
				}
			case "unordered vertex barrier", "duplicate vertex barrier", "malformed vertex barrier":
				frames[2].GetFooter().VertexCausalBarrierCount = 2
				stamp := frames[0].GetHeader().GetCutoffHlc()
				entry := func(key string, hlc *pb.HLCTimestamp) *pb.SnapshotResponse {
					return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexCausalBarrier{
						VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: key, Hlc: hlc},
					}}
				}
				second := entry("same", stamp)
				if mode == "unordered vertex barrier" {
					second = entry("earlier", stamp)
				}
				if mode == "malformed vertex barrier" {
					second = entry("later", nil)
				}
				frames = slices.Insert(frames, 1, entry("same", stamp), second)
			case "unordered edge barrier", "duplicate edge barrier":
				frames[2].GetFooter().EdgeCausalBarrierCount = 2
				stamp := frames[0].GetHeader().GetCutoffHlc()
				entry := func(head string) *pb.SnapshotResponse {
					return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{
						EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: "tail", Head: head, Hlc: stamp},
					}}
				}
				head := "same"
				if mode == "unordered edge barrier" {
					head = "earlier"
				}
				frames = slices.Insert(frames, 1, entry("same"), entry(head))
			case "derived aggregate", "finite derived aggregate", "stamped derived aggregate":
				frames = snapshotStageTestFramesWithEdge()
				edge := frames[2].GetEdge()
				edge.Contributions = nil
				edge.DerivedAggregate = &pb.SnapshotEdgeDerivedAggregate{Weight: float32(math.Inf(1))}
				if mode == "finite derived aggregate" {
					edge.DerivedAggregate.Weight = 10
				}
				if mode == "stamped derived aggregate" {
					edge.Hlc = frames[0].GetHeader().GetCutoffHlc()
				}
			case "failed EOF":
				terminal = connect.NewError(connect.CodeUnavailable, errors.New("controlled source final status"))
			}
			var events []string
			apply := &snapshotLifecycleMutationApplier{events: &events}
			graph := &snapshotLifecycleGraph{events: &events}
			targetCalls := 0
			target := initialGraphSnapshotTestTarget(func(_ context.Context, source *InitialGraphSnapshotSource) (bool, error, error) {
				targetCalls++
				if mode == "unordered namespaced Vertex decline" && (!source.RequiresWireOrderMerge() || !source.SupportsSeededMerge()) {
					t.Fatal("sealed namespaced Vertex image lacked a seeded wire-order source")
				}
				if mode == "vertex tombstone with edge" && (!source.SupportsSeededMerge() || source.ProtectedEdges()) {
					t.Fatal("ordinary Edge with an ordered Vertex D4 did not qualify for seeded replay")
				}
				if mode == "derived aggregate" && !source.SupportsSeededMerge() {
					t.Fatal("valid derived aggregate did not qualify for seeded replay")
				}
				return false, nil, nil
			})
			installer := NewStoredGraphOnlySnapshotInstaller(apply, graph, target, testGraphSnapshotSpoolConfig(t))
			result, err := installer.Install(t.Context(), &snapshotSliceStream{frames: frames, err: terminal})
			if mode == "missing format" {
				if connect.CodeOf(err) != connect.CodeFailedPrecondition || targetCalls != 0 || len(events) != 0 {
					t.Fatalf("missing format reached a publication path: target=%d live=%v err=%v", targetCalls, events, err)
				}
				return
			}
			if mode == "malformed vertex barrier" {
				if connect.CodeOf(err) != connect.CodeInternal || targetCalls != 0 || len(events) != 0 {
					t.Fatalf("malformed barrier reached a publication path: target=%d live=%v err=%v", targetCalls, events, err)
				}
				return
			}
			if mode == "finite derived aggregate" || mode == "stamped derived aggregate" {
				if connect.CodeOf(err) != connect.CodeInternal || targetCalls != 0 || len(events) != 0 {
					t.Fatalf("invalid provenance reached a publication path: target=%d live=%v err=%v", targetCalls, events, err)
				}
				return
			}
			if terminal != nil {
				if !errors.Is(err, terminal) || targetCalls != 0 || len(events) != 0 {
					t.Fatalf("failed EOF reached a publication path: target=%d live=%v err=%v", targetCalls, events, err)
				}
				return
			}
			wantCalls := 0
			if mode == "decline" || mode == "unordered namespaced Vertex decline" || mode == "vertex tombstone with edge" || mode == "derived aggregate" {
				wantCalls = 1
			}
			if err != nil || targetCalls != wantCalls || !slices.Equal(apply.finishes, []bool{true}) ||
				result.Graph.Vertices != frames[len(frames)-1].GetFooter().GetVertexCount() {
				t.Fatalf("checked merge did not consume the untouched spool: result=%+v target=%d live=%v err=%v", result, targetCalls, events, err)
			}
		})
	}
}

func TestInitialGraphSnapshotDispatchFailsClosedAfterReplayStarts(t *testing.T) {
	for _, mode := range []string{"cancel", "skip Sources", "claim without replay", "decline after replay"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var events []string
			apply := &snapshotLifecycleMutationApplier{events: &events}
			graph := &snapshotLifecycleGraph{events: &events}
			target := initialGraphSnapshotTestTarget(func(_ context.Context, source *InitialGraphSnapshotSource) (bool, error, error) {
				if mode == "claim without replay" {
					return true, nil, nil
				}
				err := source.Replay(
					func(graphcache.SnapshotVertexCausalBarrier[string]) error { return nil },
					func(graphcache.SnapshotEdgeCausalBarrier[string]) error { return nil },
					func(graphcache.SnapshotVertexTombstone[string]) error { return nil },
					func(graphcache.SnapshotEdgeTombstone[string]) error { return nil },
					func(graphcache.SnapshotEdgeContributionTombstone[string]) error { return nil },
					func(graphcache.SnapshotVertex[string, *pb.Vertex]) error {
						if mode == "cancel" {
							cancel()
						}
						return nil
					},
					func(_ graphcache.EdgeKey[string], _ bool, visit func(func(graphcache.SnapshotContribution) error) error) error {
						if mode == "skip Sources" {
							return nil
						}
						return visit(func(graphcache.SnapshotContribution) error { return nil })
					},
				)
				return false, nil, err
			})
			config := testGraphSnapshotSpoolConfig(t)
			installer := NewStoredGraphOnlySnapshotInstaller(apply, graph, target, config)
			frames := snapshotStageTestFramesWithEdge()
			result, err := installer.Install(ctx, &snapshotSliceStream{frames: frames})
			switch mode {
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("seal lost original request cancellation: %v", err)
				}
			case "skip Sources":
				if err == nil || !strings.Contains(err.Error(), "skipped Edge Sources") {
					t.Fatalf("staged replay silently skipped Sources: %v", err)
				}
			default:
				if connect.CodeOf(err) != connect.CodeInternal {
					t.Fatalf("target protocol violation was not rejected: %v", err)
				}
			}
			if result.Header != nil || len(events) != 0 {
				t.Fatalf("rejected initial install entered live merge: result=%+v events=%v", result, events)
			}
			next, err := newSnapshotScratch(t.Context(), config)
			if err != nil {
				t.Fatalf("rejected initial install retained scratch: %v", err)
			}
			if err := next.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCertifiedGraphSnapshotRefusesDeclinedHiddenSeed(t *testing.T) {
	targetCalled := false
	target := initialGraphSnapshotTestTarget(func(_ context.Context, source *InitialGraphSnapshotSource) (bool, error, error) {
		targetCalled = true
		if err := source.Check(); err != nil {
			t.Fatalf("certified target received an unsealed source: %v", err)
		}
		return false, nil, nil
	})
	installer := NewCertifiedGraphOnlySnapshotInstaller(target, testGraphSnapshotSpoolConfig(t), nil)
	stream := &snapshotSliceStream{frames: snapshotStageTestFramesWithEdge()}
	result, err := installer.Install(t.Context(), stream)
	if !targetCalled || connect.CodeOf(err) != connect.CodeUnavailable || result.Header != nil {
		t.Fatalf("declined hidden seed returned target=%t, result=%+v, err=%v", targetCalled, result, err)
	}
}
