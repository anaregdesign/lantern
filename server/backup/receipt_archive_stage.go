package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/prototime"
)

// receiptWholeStateStage is detached from every serving component. In
// particular, its Store is not the service-bound Store and its graph is not
// the cache used by any RPC, replication pump, GC watcher, or metric sampler.
// A later installer must prove a WAL/clock frontier or rotate the epoch and
// publish all components under one new serving generation.
type receiptWholeStateStage struct {
	graph          *graphcache.GraphCache[string, *pb.Vertex]
	prepareGraph   func(context.Context, *graphstore.Generation) (*graphcache.GraphCache[string, *pb.Vertex], time.Time, error)
	receipts       *mutationreceipt.Store
	policy         mutationreceipt.Config
	origins        []dataruntime.OriginState
	cutoffLocalSeq uint64
	cutoffHLC      hlc.Timestamp
}

// A nil HLC represents a local-only live row with no recorded causal floor.
// Every explicit floor must be a complete nonzero timestamp and node identity.
func archiveHLC(stamp *pb.HLCTimestamp) (hlc.Timestamp, bool) {
	if stamp == nil || stamp.GetWallNs() <= 0 || len(stamp.GetNodeId()) != 16 {
		return hlc.Timestamp{}, false
	}
	var id hlc.NodeID
	copy(id[:], stamp.GetNodeId())
	if id == (hlc.NodeID{}) {
		return hlc.Timestamp{}, false
	}
	return hlc.Timestamp{WallNs: stamp.GetWallNs(), Logical: stamp.GetLogical(), NodeID: id}, true
}

// stageReceiptWholeStateArchive validates the complete private archive before
// creating an isolated graph. configureGraph may enable the same optional
// indexes and limits as the future serving cache, but must leave this newly
// constructed cache empty. The identity prefix/head index is always enabled.
// No caller in the production restore path invokes this prerequisite.
func stageReceiptWholeStateArchive(
	ctx context.Context,
	r io.Reader,
	expected mutationreceipt.Config,
	defaultTTL time.Duration,
	configureGraph func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*receiptWholeStateStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, wholeStateArchiveError("archive reader is nil")
	}
	archive, err := decodeWholeStateArchive(r)
	if err != nil {
		return nil, err
	}
	return stageDecodedReceiptWholeStateArchive(ctx, archive, expected, defaultTTL, configureGraph)
}

func stageDecodedReceiptWholeStateArchive(
	ctx context.Context,
	archive wholeStateArchive,
	expected mutationreceipt.Config,
	defaultTTL time.Duration,
	configureGraph func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*receiptWholeStateStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := mutationreceipt.New(expected); err != nil {
		return nil, fmt.Errorf("backup: invalid expected receipt policy: %w", err)
	}
	if archive.Policy.Epoch != expected.Epoch || archive.Policy.Retention != expected.Retention ||
		archive.Policy.MaxEntries != expected.MaxEntries || archive.Policy.MaxBytes != expected.MaxBytes ||
		(!expected.ClockHighWater.IsZero() && expected.ClockHighWater.UnixMilli() > archive.Receipts.ClockHighWaterMillis) {
		return nil, wholeStateArchiveError("archive policy differs from expected policy")
	}
	source, sealed := archive.graphSource.(*sealedReceiptGraph)
	var store *mutationreceipt.Store
	if !sealed {
		var err error
		store, err = mutationreceipt.NewFromSnapshot(archive.Policy, archive.Receipts)
		if err != nil {
			return nil, fmt.Errorf("backup: stage receipt Store: %w", err)
		}
	}
	cutoff, ok := archiveHLC(archive.Graph[0].GetHeader().GetCutoffHlc())
	if !ok {
		return nil, wholeStateArchiveError("invalid staged HLC cutoff")
	}
	stage := &receiptWholeStateStage{
		receipts: store, policy: archive.Policy, origins: append([]dataruntime.OriginState(nil), archive.Origins...),
		cutoffLocalSeq: archive.Graph[0].GetHeader().GetCutoffLocalSeq(), cutoffHLC: cutoff,
	}
	if sealed {
		// The sealed capture has already certified the canonical
		// receipt rows for this clock in its replay source.
		allowImplicitEndpoints := archive.Graph[0].GetHeader().GetNamespaceFormat() == ""
		stage.prepareGraph = func(ctx context.Context, target *graphstore.Generation) (*graphcache.GraphCache[string, *pb.Vertex], time.Time, error) {
			graph, err := newReceiptArchiveGraph(archive, defaultTTL, configureGraph)
			if err != nil {
				return nil, time.Time{}, err
			}
			at, err := prepareNativeReceiptGraph(ctx, source, target, allowImplicitEndpoints)
			return graph, at, err
		}
		return stage, nil
	}
	graph, err := newReceiptArchiveGraph(archive, defaultTTL, configureGraph)
	if err != nil {
		return nil, err
	}
	// The cache is detached, so no reader can see an intermediate index.
	// Keep the index healthy for checked local Put replay (implicit endpoint
	// vertices can coexist with retained causal floors), then require a full
	// bounded rebuild before returning the candidate.
	if err := replayReceiptArchiveGraph(ctx, graph, archive, time.Now()); err != nil {
		return nil, err
	}
	if err := graph.CompleteSearchIndexRecovery(); err != nil {
		return nil, fmt.Errorf("backup: rebuild staged search index: %w", err)
	}
	if err := validateStagedTombstones(ctx, graph, archive); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stage.graph = graph
	return stage, nil
}

func newReceiptArchiveGraph(
	archive wholeStateArchive,
	defaultTTL time.Duration,
	configureGraph func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*graphcache.GraphCache[string, *pb.Vertex], error) {
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](defaultTTL)
	if archive.graphSource != nil {
		if archive.graphSource.RetainsDanglingEdgeHistory() {
			graph.RetainDanglingEdgeHistory()
		}
	} else {
		for _, frame := range archive.Graph {
			if frame.GetEdge().GetNoEndpointCreation() {
				graph.RetainDanglingEdgeHistory()
				break
			}
		}
	}
	graphcache.EnablePrefixIndex(graph)
	if configureGraph != nil {
		if err := configureGraph(graph); err != nil {
			return nil, fmt.Errorf("backup: configure staged graph: %w", err)
		}
	}
	if !emptyReceiptStageGraph(graph) {
		return nil, wholeStateArchiveError("graph configurator populated the staged graph")
	}
	return graph, nil
}

func emptyReceiptStageGraph(graph *graphcache.GraphCache[string, *pb.Vertex]) bool {
	// SnapshotReplication intentionally hides dangling edges and expired
	// storage. Counts and index/causal usage close that gap for a caller-
	// supplied configurator before the private replay starts.
	terms, documents := graph.SearchIndexStats()
	causal := graph.CausalMetadataStats()
	if graph.VertexCount() != 0 || graph.EdgeCount() != 0 || graph.VertexHLCCount() != 0 ||
		terms != 0 || documents != 0 || causal.VertexEntries != 0 || causal.EdgeEntries != 0 {
		return false
	}
	snapshot, err := graph.SnapshotReplicationContext(context.Background())
	if err != nil {
		return false
	}
	return len(snapshot.Barriers.Vertices) == 0 && len(snapshot.Barriers.Edges) == 0 &&
		len(snapshot.Tombstones.Vertices) == 0 && len(snapshot.Tombstones.Edges) == 0 &&
		len(snapshot.Tombstones.EdgeContributions) == 0 &&
		len(snapshot.Graph.Vertices) == 0 && len(snapshot.Graph.Edges) == 0
}

// replayReceiptArchiveGraph runs only against a fresh, unpublished cache.
// decodeWholeStateArchive already validated frame shape, order, and cross-frame
// relationships. Apply failures still fail closed: no partial cache escapes.
func replayReceiptArchiveGraph(
	ctx context.Context,
	graph *graphcache.GraphCache[string, *pb.Vertex],
	archive wholeStateArchive,
	restoreNow time.Time,
) error {
	var vertexBarriers, vertexTombstones archiveVertexFloorCursor
	body := archive.Graph[1 : len(archive.Graph)-1]
	var streamedBarriers, streamedTombstones archiveVertexFloorStream
	if archive.graphSource != nil {
		stopBarriers := streamedBarriers.start(archive.graphSource.Floors(ctx, graphstore.VertexBarrier))
		stopTombstones := streamedTombstones.start(archive.graphSource.Floors(ctx, graphstore.VertexTombstone))
		defer stopBarriers()
		defer stopTombstones()
	}
	i := -1
	for frame, err := range archive.body(ctx) {
		i++
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch entry := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_VertexCausalBarrier:
			if archive.graphSource == nil {
				vertexBarriers.observe(body[i:])
			}
			item := entry.VertexCausalBarrier
			ts, _ := archiveHLC(item.GetHlc())
			if !graph.ApplyVertexCausalBarrierHLC(item.GetKey(), ts) {
				return wholeStateArchiveError("staged vertex barrier was rejected")
			}
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			item := entry.EdgeCausalBarrier
			ts, _ := archiveHLC(item.GetHlc())
			if !graph.ApplyEdgeCausalBarrierHLC(item.GetTail(), item.GetHead(), ts) {
				return wholeStateArchiveError("staged edge barrier was rejected")
			}
		case *pb.SnapshotResponse_VertexTombstone:
			if archive.graphSource == nil {
				vertexTombstones.observe(body[i:])
			}
			item := entry.VertexTombstone
			ts, _ := archiveHLC(item.GetHlc())
			expiration := item.GetExpiration().AsTime()
			if restoreNow.Before(expiration) {
				graph.ApplySnapshotVertexTombstoneHLC(item.GetKey(), ts, expiration)
			}
		case *pb.SnapshotResponse_EdgeTombstone:
			item := entry.EdgeTombstone
			expiration := item.GetExpiration().AsTime()
			if restoreNow.Before(expiration) {
				ts, _ := archiveHLC(item.GetHlc())
				graph.ApplySnapshotEdgeTombstoneHLC(item.GetTail(), item.GetHead(), ts, expiration)
			}
		case *pb.SnapshotResponse_EdgeContributionTombstone:
			item := entry.EdgeContributionTombstone
			expiration := item.GetExpiration().AsTime()
			if restoreNow.Before(expiration) {
				ts, _ := archiveHLC(item.GetHlc())
				var id graphcache.ContribID
				copy(id[:], item.GetContribId())
				key := graphcache.EdgeContributionKey[string]{
					Tail: item.GetTail(), Head: item.GetHead(), ContribID: id,
				}
				if err := graph.ApplySnapshotEdgeContributionTombstoneHLC(key, ts, expiration); err != nil {
					return fmt.Errorf("backup: stage edge contribution tombstone: %w", err)
				}
			}
		case *pb.SnapshotResponse_Vertex:
			item := entry.Vertex
			vertex := item.GetVertex()
			key := vertex.GetKey()
			// An implicit endpoint can coexist with an older retained Put
			// barrier or Vertex Delete tombstone. Its snapshot HLC is the
			// inherited floor, not a new Vertex Put that may clear that floor.
			barrier := vertexBarriers.get(key)
			tombstone := vertexTombstones.get(key)
			if archive.graphSource != nil {
				var err error
				barrier, err = streamedBarriers.get(key)
				if err != nil {
					return err
				}
				tombstone, err = streamedTombstones.get(key)
				if err != nil {
					return err
				}
			}
			ts, inherited, err := receiptArchiveVertexStamp(item, barrier, tombstone)
			if err != nil {
				return err
			}
			if inherited {
				if err := graph.PutVertexWithExpiration(key, vertex, prototime.Expiration(vertex.GetExpiration())); err != nil {
					return fmt.Errorf("backup: stage implicit vertex: %w", err)
				}
				continue
			}
			if !graph.PutVertexWithExpirationHLC(key, vertex, prototime.Expiration(vertex.GetExpiration()), ts) {
				return wholeStateArchiveError("staged vertex was causally rejected")
			}
		case *pb.SnapshotResponse_Edge:
			item := entry.Edge
			putHLC := hlc.Timestamp{}
			if item.GetHlc() != nil {
				putHLC, _ = archiveHLC(item.GetHlc())
			}
			for _, contribution := range item.GetContributions() {
				expiration := prototime.Expiration(contribution.GetExpiration())
				if len(contribution.GetContribId()) == 0 {
					outcomes := graph.PutEdgesWithExpirationHLCOutcomes([]graphcache.EdgeItem[string]{{
						Tail: item.GetTail(), Head: item.GetHead(), Weight: contribution.GetWeight(), Expiration: expiration,
						NoEndpointCreation: item.GetNoEndpointCreation(),
					}}, putHLC)
					if len(outcomes) != 1 || outcomes[0] != graphcache.PutOutcomeAppliedAndLive {
						return wholeStateArchiveError("staged edge Put was causally rejected")
					}
					continue
				}
				var id graphcache.ContribID
				copy(id[:], contribution.GetContribId())
				ts, _ := archiveHLC(contribution.GetHlc())
				accepted := graph.AddEdgesWithExpirationContribHLC([]graphcache.EdgeItem[string]{{
					Tail: item.GetTail(), Head: item.GetHead(), Weight: contribution.GetWeight(), Expiration: expiration,
					ContribID: id, NoEndpointCreation: item.GetNoEndpointCreation(),
				}}, ts)
				if len(accepted) != 1 || !accepted[0].Accepted {
					return wholeStateArchiveError("staged edge Add was causally rejected")
				}
			}
		default:
			return wholeStateArchiveError("unexpected staged graph frame")
		}
	}
	return errors.Join(streamedBarriers.finish(), streamedTombstones.finish(), ctx.Err())
}

// A Vertex revived by an Edge retains its causal floor in a separate row.
// Its live payload does not establish a new Vertex Put stamp.
func receiptArchiveVertexStamp(item *pb.SnapshotVertex, barrier, tombstone *pb.SnapshotResponse) (hlc.Timestamp, bool, error) {
	stamp, _ := archiveHLC(item.GetHlc())
	switch {
	case barrier != nil:
		floor, _ := archiveHLC(barrier.GetVertexCausalBarrier().GetHlc())
		if stamp != floor {
			return hlc.Timestamp{}, false, wholeStateArchiveError("implicit vertex HLC differs from its barrier")
		}
		return hlc.Timestamp{}, true, nil
	case tombstone != nil:
		if item.GetHlc() != nil {
			return hlc.Timestamp{}, false, wholeStateArchiveError("implicit vertex retained HLC after Delete")
		}
		return hlc.Timestamp{}, true, nil
	default:
		return stamp, false, nil
	}
}

func (a wholeStateArchive) body(ctx context.Context) iter.Seq2[*pb.SnapshotResponse, error] {
	if a.graphSource != nil {
		return a.graphSource.Body(ctx)
	}
	return func(yield func(*pb.SnapshotResponse, error) bool) {
		for _, frame := range a.Graph[1 : len(a.Graph)-1] {
			if !yield(frame, nil) {
				return
			}
		}
	}
}

type archiveVertexFloorStream struct {
	next  func() (error, bool)
	frame *pb.SnapshotResponse
}

func (s *archiveVertexFloorStream) start(source iter.Seq2[*pb.SnapshotResponse, error]) func() {
	// Pull only a signal so the suspended iterator cannot keep a consumed key.
	next, stop := iter.Pull(func(yield func(error) bool) {
		for frame, err := range source {
			s.frame = frame
			if !yield(err) || err != nil {
				return
			}
		}
	})
	s.next = next
	return stop
}

func (s *archiveVertexFloorStream) advance() error {
	s.frame = nil
	err, ok := s.next()
	if !ok {
		s.next = nil
	}
	return err
}

func (s *archiveVertexFloorStream) get(key string) (*pb.SnapshotResponse, error) {
	for s.next != nil {
		if s.frame != nil {
			cmp := strings.Compare(archiveVertexFloorKey(s.frame), key)
			if cmp == 0 {
				frame := s.frame
				s.frame = nil
				return frame, nil
			}
			if cmp > 0 {
				break
			}
		}
		if err := s.advance(); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// Drain even when no Vertex matched the floor. The last read verifies the
// complete section digest before any staged graph can escape.
func (s *archiveVertexFloorStream) finish() error {
	for s.next != nil {
		if err := s.advance(); err != nil {
			return err
		}
	}
	return nil
}

// The validated archive groups each floor family contiguously. Borrow its
// ordered frame prefix in place. Native replay then uses two forward cursors
// with constant scratch. Unordered archive inputs index just the remaining
// floors after the first inversion.
type archiveVertexFloorCursor struct {
	floors []*pb.SnapshotResponse
	next   int
	byKey  map[string]*pb.SnapshotResponse
}

func archiveVertexFloorKey(frame *pb.SnapshotResponse) string {
	if b := frame.GetVertexCausalBarrier(); b != nil {
		return b.GetKey()
	}
	return frame.GetVertexTombstone().GetKey()
}

func (c *archiveVertexFloorCursor) observe(remaining []*pb.SnapshotResponse) {
	frame := remaining[0]
	if len(c.floors) == 0 {
		c.floors = remaining[:1]
		return
	}
	key := archiveVertexFloorKey(frame)
	if c.byKey == nil {
		if archiveVertexFloorKey(c.floors[len(c.floors)-1]) < key {
			c.floors = c.floors[:len(c.floors)+1]
			return
		}
		c.byKey = make(map[string]*pb.SnapshotResponse)
	}
	c.byKey[key] = frame
}

func (c *archiveVertexFloorCursor) get(key string) *pb.SnapshotResponse {
	if floor := c.byKey[key]; floor != nil {
		return floor
	}
	// Native Vertices advance monotonically. For an out-of-order archive
	// Vertex, search only the already-consumed floor prefix.
	if c.next > 0 && key <= archiveVertexFloorKey(c.floors[c.next-1]) {
		i, found := slices.BinarySearchFunc(c.floors[:c.next], key, func(frame *pb.SnapshotResponse, key string) int {
			return strings.Compare(archiveVertexFloorKey(frame), key)
		})
		if found {
			return c.floors[i]
		}
		return nil
	}
	for c.next < len(c.floors) {
		floor := c.floors[c.next]
		cmp := strings.Compare(archiveVertexFloorKey(floor), key)
		if cmp > 0 {
			return nil
		}
		c.next++
		if cmp == 0 {
			return floor
		}
	}
	return nil
}

// The replay API treats expired Delete markers as no-ops and returns no
// outcome. Verify the complete set of retained D4 floors after replay using
// the identities already checked for uniqueness during archive validation.
func validateStagedTombstones(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], archive wholeStateArchive) error {
	matches, err := graph.MatchesUniqueReplicationTombstones(ctx, receiptArchiveTombstones(ctx, archive))
	if err != nil {
		return err
	}
	if !matches {
		return wholeStateArchiveError("staged tombstones differ from archive")
	}
	return nil
}

func receiptArchiveTombstones(ctx context.Context, archive wholeStateArchive) iter.Seq2[graphstore.FloorEntry[string], error] {
	return func(yield func(graphstore.FloorEntry[string], error) bool) {
		for frame, err := range archive.body(ctx) {
			var row graphstore.FloorEntry[string]
			if err != nil {
				yield(row, err)
				return
			}
			if err := ctx.Err(); err != nil {
				yield(row, err)
				return
			}
			switch entry := frame.GetEntry().(type) {
			case *pb.SnapshotResponse_VertexTombstone:
				item := entry.VertexTombstone
				row.Key = graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: item.GetKey()}
				row.Floor.HLC, _ = archiveHLC(item.GetHlc())
				row.Floor.Expiration = item.GetExpiration().AsTime()
			case *pb.SnapshotResponse_EdgeTombstone:
				item := entry.EdgeTombstone
				row.Key = graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: item.GetTail(), Head: item.GetHead()}
				row.Floor.HLC, _ = archiveHLC(item.GetHlc())
				row.Floor.Expiration = item.GetExpiration().AsTime()
			case *pb.SnapshotResponse_EdgeContributionTombstone:
				item := entry.EdgeContributionTombstone
				row.Key = graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: item.GetTail(), Head: item.GetHead()}
				copy(row.Key.ContribID[:], item.GetContribId())
				row.Floor.HLC, _ = archiveHLC(item.GetHlc())
				row.Floor.Expiration = item.GetExpiration().AsTime()
			default:
				continue
			}
			if !yield(row, nil) {
				return
			}
		}
	}
}
