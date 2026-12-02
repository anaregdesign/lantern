package backup

import (
	"iter"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestStageNativeReceiptEdgeKeepsZeroResetOnlyForLiveLaterPart(t *testing.T) {
	for _, test := range []struct {
		name string
		live bool
	}{
		{"live Add retains the reset", true},
		{"elapsed Add leaves the causal floor", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			node := hlc.NodeID{1}
			db, err := graphstore.Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			rows, err := graphstorage.Rows()
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(500, 0)
			putStamp := hlc.Timestamp{WallNs: now.Add(-time.Minute).UnixNano(), NodeID: node}
			putWire := &pb.HLCTimestamp{WallNs: putStamp.WallNs, NodeId: node[:]}
			addStamp := &pb.HLCTimestamp{WallNs: putStamp.WallNs + 1, NodeId: node[:]}
			addID := graphstore.SourceID{ContribID: [24]byte{1}}
			key := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
			floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
			batch := target.NewBatch(ctx, 4, 512)
			if err := rows.PutFloor(batch, target.ID(), floorKey, graphstore.Floor{HLC: putStamp}); err != nil {
				t.Fatal(err)
			}
			expiration := now
			if test.live {
				expiration = now.Add(time.Minute)
			}
			first := &pb.SnapshotEdge{Tail: key.Tail, Head: key.Head, Hlc: putWire, NoEndpointCreation: true,
				SourcePart: 1, Contributions: []*pb.SnapshotEdgeContribution{{Hlc: putWire}},
			}
			last := &pb.SnapshotEdge{Tail: key.Tail, Head: key.Head, Hlc: putWire, NoEndpointCreation: true,
				SourcePart: 2, LastSourcePart: true, Contributions: []*pb.SnapshotEdgeContribution{
					{Weight: 3, ContribId: addID.ContribID[:], Hlc: addStamp, Expiration: timestamppb.New(expiration)},
				},
			}
			next, stop := iter.Pull2(func(yield func(*pb.SnapshotResponse, error) bool) {
				yield(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: last}}, nil)
			})
			defer stop()
			if err := stageNativeReceiptEdge(rows, batch, first, next, now, nil); err != nil {
				t.Fatal(err)
			}
			if _, err, more := next(); err != nil || more {
				t.Fatalf("unconsumed continuation: %t/%v", more, err)
			}
			if err := batch.Flush(); err != nil {
				t.Fatal(err)
			}
			if err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
				recovery := rows.Recovery(staged)
				edge, found, err := recovery.GetEdge(key)
				if err != nil || found != test.live || test.live && edge.HLC != putStamp {
					t.Fatalf("staged Edge = %+v/%t/%v", edge, found, err)
				}
				floor, found, err := recovery.GetFloor(floorKey)
				if err != nil || found == test.live || found && floor.HLC != putStamp {
					t.Fatalf("staged Edge floor = %+v/%t/%v", floor, found, err)
				}
				for id, weight := range map[graphstore.SourceID]float32{{}: 0, addID: 3} {
					source, found, err := recovery.GetSource(key, id)
					if err != nil || found != test.live || found && source.Weight != weight {
						t.Fatalf("staged Source %v = %+v/%t/%v", id, source, found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
