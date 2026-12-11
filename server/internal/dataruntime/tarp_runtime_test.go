package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func openTarpTestRuntime(t *testing.T, dir string, capacity int) (*ServingRuntime, *Executor) {
	t.Helper()
	return openTarpTestGraph(t, dir, capacity, hlc.NodeID{1}, graphcache.NewGraphCache[string, *pb.Vertex](0))
}

func TestNativeRelayStartupVerifiesOriginalIndex(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		corrupt func(uint64, graphstore.Writer, hlc.NodeID)
	}{
		{"missing forward", func(gen uint64, batch graphstore.Writer, origin hlc.NodeID) {
			id := relayOriginalIdentity(origin, 1)
			batch.Delete(tarpOriginalKey(gen, id[:]))
		}},
		{"unowned reverse", func(gen uint64, batch graphstore.Writer, origin hlc.NodeID) {
			id := relayOriginalIdentity(origin, 2)
			batch.Put(tarpOriginalPositionKey(gen, 2), id[:])
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			rt, s := openByteBoundRelayGraph(t, t.TempDir(), mutationlog.Options{Capacity: 2})
			if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "value"}}); err != nil {
				t.Fatal(err)
			}
			if err := rt.GraphStore().UpdateServiceRows(ctx, func(gen uint64, _ *tarp.Snapshot, batch graphstore.Writer) error {
				scenario.corrupt(gen, batch, rt.NodeID())
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			restored, err := rt.tarp.resume(ctx, func(mutationlog.Entry) error { return nil }, 0)
			if restored.recovery != nil {
				restored.recovery.close()
			}
			if !errors.Is(err, errInvalidRelayOriginal) {
				t.Fatalf("startup accepted an invalid Original index: %v", err)
			}
		})
	}
}

func openTarpTestGraph(t *testing.T, dir string, capacity int, node hlc.NodeID, graph *graphcache.GraphCache[string, *pb.Vertex]) (*ServingRuntime, *Executor) {
	t.Helper()
	db, err := graphstore.Open(t.Context(), dir, node)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err = graph.RestoreStorage(t.Context(), rows, view); err != nil {
		t.Fatal(err)
	}
	_ = view.Close()
	stage := func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if writer == nil {
			writer = graph
		}
		return writer.StoreRows(ctx, rows, snap, batch, gen, keys)
	}
	rt, err := NewTarpGraphServingRuntime(t.Context(), graph, db, mutationlog.Options{Capacity: capacity}, stage, "")
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, rt.Executor()
}

func TestTarpRuntimeStartupCancellationLeavesFreshStoreUninitialized(t *testing.T) {
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	graph := graphcache.NewGraphCache[string, *pb.Vertex](0)
	stage, err := RestoreGraphStorage(t.Context(), graph, db)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rt, err := NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, "")
	if rt != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled startup = %v, %v", rt, err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	if view.Revision != 0 {
		t.Fatalf("cancelled startup initialized revision %d", view.Revision)
	}
	if _, certified, err := view.Rows().OldestVertexTombstoneDeadline(t.Context()); err != nil || certified {
		t.Fatalf("cancelled startup certified a revision-zero projection: %t/%v", certified, err)
	}
}

func TestTarpRuntimeRestoresLocalGraphAndRetainedRelay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	rt, s := openTarpTestRuntime(t, dir, 3)
	requireCertifiedVertexDeadlines(t, rt)
	for _, key := range []string{"a", "b", "c"} {
		if _, err := s.PutVertices(t.Context(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: key}}}}); err != nil {
			t.Fatal(err)
		}
	}
	in := &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "a", Head: "b", Weight: 3}}}
	if _, err := s.AddEdges(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	r, s := openTarpTestRuntime(t, dir, 2)
	if got := s.LocalSeq(hlc.NodeID{1}); got != 4 {
		t.Fatalf("origin frontier %d", got)
	}
	retained := r.log.RetainedEntries()
	if len(retained) != 2 || retained[0].Seq != 3 || retained[1].Seq != 4 || r.log.Evicted() != 2 {
		t.Fatalf("restored ring %v, evicted %d", retained, r.log.Evicted())
	}
	replay, err := r.tarp.Pin()
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range retained {
		if entry, readErr := replay.Read(ref); readErr != nil || entry.Seq != ref.Seq {
			_ = replay.Close()
			t.Fatalf("resolve restored relay %d: %v/%v", ref.Seq, entry, readErr)
		}
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	vertex, err := s.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "a"})
	if err != nil || vertex.GetVertex().GetString_() != "a" {
		t.Fatalf("vertex %v, %v", vertex, err)
	}
	edge, err := s.GetEdge(t.Context(), &pb.GetEdgeRequest{Tail: "a", Head: "b"})
	if err != nil || edge.GetEdge().GetWeight() != 3 {
		t.Fatalf("edge %v, %v", edge, err)
	}
	if _, err = s.AddEdges(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got := s.LocalSeq(hlc.NodeID{1}); got != 5 {
		t.Fatalf("new origin seq %d", got)
	}
	if got := r.log.RetainedEntries(); len(got) != 2 || got[0].Seq != 4 || got[1].Seq != 5 || r.log.Evicted() != 3 {
		t.Fatalf("ring after first post-recovery append %v, evicted %d", got, r.log.Evicted())
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	r, s = openTarpTestRuntime(t, dir, 3)
	edge, err = s.GetEdge(t.Context(), &pb.GetEdgeRequest{Tail: "a", Head: "b"})
	if err != nil || edge.GetEdge().GetWeight() != 6 {
		t.Fatalf("next restored edge %v, %v", edge, err)
	}
}

func TestTarpRuntimeRejectsMalformedRelayOnFullReopen(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
	}{
		{"key_width", "invalid or noncontiguous Tarp relay entry"},
		{"position_gap", "invalid or noncontiguous Tarp relay entry"},
		{"value_too_wide", "invalid Tarp relay value width"},
		{"short_value", "invalid Tarp relay value width"},
		{"body", walwire.ErrInvalidRecord.Error()},
		{"chain", "relay history chain differs"},
		{"cursor_width", "invalid Tarp relay retirement cursor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, executor := openNamespacedStoredPrefixRuntime(t, dir)
			for i := range 2 {
				vertex := &pb.Vertex{Key: "payload", Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{byte(i + 1)}, 256<<10)}}
				if got, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex}); err != nil ||
					got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
					t.Fatalf("seed legal relay position %d: %v/%v", i+1, got, err)
				}
			}
			node := rt.NodeID()
			if err := rt.GraphStore().UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				first := tarpEntryKey(gen, 1)
				switch tc.name {
				case "key_width":
					raw, err := snap.Get(first)
					if err != nil {
						return err
					}
					w.Delete(first)
					w.Put(append(first, 0), raw)
				case "position_gap":
					w.Delete(first)
				case "value_too_wide":
					w.Put(first, make([]byte, sha256.Size+walwire.MaxRecordBytes+1))
				case "short_value":
					w.Put(first, make([]byte, sha256.Size+walwire.RecordHeaderSize-1))
				case "body":
					raw, err := snap.Get(first)
					if err != nil {
						return err
					}
					raw[sha256.Size] ^= 1
					w.Put(first, raw)
				case "chain":
					second := tarpEntryKey(gen, 2)
					raw, err := snap.Get(second)
					if err != nil {
						return err
					}
					raw[0] ^= 1
					w.Put(second, raw)
				case "cursor_width":
					w.Put(tarpServiceKey(gen, tarpRelayRetiring), make([]byte, 64<<10))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}

			// Tarp Full accepts the physical records; the selected application
			// cut must still reject them before any runtime can be certified.
			db, err := graphstore.OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal("physical Full reopen:", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
			graph.RetainDanglingEdgeHistory()
			graphcache.EnableStorageKeyPrefixIndex(graph)
			stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
			if err != nil {
				t.Fatal("private Graph restore:", err)
			}
			revision := db.CommittedRevision()
			reopened, err := NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, keyspace.Version)
			if reopened != nil {
				_ = reopened.Close()
			}
			if reopened != nil || err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("application Full reopen = %v/%v, want %q", reopened, err, tc.reason)
			}
			if db.CommittedRevision() != revision || db.StorageObservation().GraphReadViews != 0 {
				t.Fatal("rejected startup changed the selected revision or retained its read view")
			}
		})
	}
}

func TestTarpNamespacedGraphOnlyStartupRejectsWrongTopologyWithMatchingTotals(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	open := func(db *graphstore.DB) (*ServingRuntime, error) {
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			return nil, err
		}
		return NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, keyspace.Version)
	}
	fresh, err := graphstore.Open(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	seed, err := open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	origin := hlc.NodeID{2}
	edge := graphstore.EdgeKey[string]{Tail: "data:tail", Head: "data:head"}
	id := graphcache.ContribID{1}
	if err := seed.Executor().ApplyMutation(ctx, &pb.Mutation{
		NamespaceFormat: keyspace.Version,
		Origin:          origin[:],
		Seq:             1,
		Hlc:             newHLC(time.Now().UnixNano(), origin),
		Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: edge.Tail, Head: edge.Head, Weight: 5}, ContribId: id[:],
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.OpenExisting(ctx, dir, hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	want := graphstore.TopologyStats{NonemptyTails: 1, Edges: 1}
	if got, err := old.Rows().VerifyTopology(ctx); err != nil || got != want {
		t.Fatalf("original durable topology = %+v/%v, want %+v", got, err, want)
	}
	for _, key := range []string{edge.Tail, edge.Head} {
		if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || found {
			t.Fatalf("protected replay unexpectedly created endpoint %q: %t/%v", key, found, err)
		}
	}
	// Bypass the derived-row writer to corrupt the dangling endpoint degrees.
	// Both replacement values are valid encodings. The Edge totals stay exact.
	encodedOutgoing := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, 0), 1)
	encodedIncoming := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, 1), 0)
	var outgoingKey, incomingKey []byte
	for row, err := range old.Rows().Records(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		if row.Key[0] != 'G' {
			continue
		}
		switch {
		case bytes.Equal(row.Value, encodedOutgoing):
			if outgoingKey != nil {
				t.Fatal("ambiguous outgoing degree fixture")
			}
			outgoingKey = bytes.Clone(row.Key)
		case bytes.Equal(row.Value, encodedIncoming):
			if incomingKey != nil {
				t.Fatal("ambiguous incoming degree fixture")
			}
			incomingKey = bytes.Clone(row.Key)
		}
	}
	if outgoingKey == nil || incomingKey == nil {
		t.Fatal("fixture did not persist both endpoint degrees")
	}
	if err := db.Update(func(_ uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
		w.Put(outgoingKey, encodedIncoming)
		w.Put(incomingKey, encodedOutgoing)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	revision := db.CommittedRevision()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		stats, certified, err := rows.GetTopologyStats(view.Snapshot, view.Generation)
		if err != nil || !certified || stats != want {
			t.Fatalf("corruption changed totals: %+v/%t/%v", stats, certified, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runtime, err := open(db)
	if runtime != nil {
		t.Cleanup(func() { _ = runtime.Close() })
	}
	if runtime != nil || !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "topology degree") {
		t.Fatalf("startup accepted wrong endpoint degrees: %v/%v", runtime, err)
	}
	if got, err := old.Rows().VerifyTopology(ctx); err != nil || got != want || db.CommittedRevision() != revision {
		t.Fatalf("failed startup changed the old pin or revision: %+v/%v, revision=%d/%d", got, err, db.CommittedRevision(), revision)
	}
}

func TestTarpResumeJoinsRetainedRelayToCertifiedOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, mismatch string
		seq            uint64
		substitute     bool
		relayFault     string
		wrongRoot      bool
		interleaved    bool
	}{
		{name: "missing terminal Origin", mismatch: "more origins than its manifest"},
		{name: "different terminal Origin with the same count", substitute: true, mismatch: "terminal origin is missing"},
		{name: "Origin before retained suffix", seq: 1, mismatch: "terminal sequence differs"},
		{name: "Origin after retained suffix", seq: 3, mismatch: "terminal sequence differs"},
		{name: "different HLC at the same sequence", seq: 2, mismatch: "terminal HLC differs"},
		{name: "wrong root with a matching terminal", wrongRoot: true, mismatch: "invalid Tarp Origin proof"},
		{name: "duplicate sequence before recovered ring", relayFault: "duplicate", mismatch: "invalid retained Original reference"},
		{name: "different Origin before recovered ring", relayFault: "other", mismatch: "more origins than its manifest"},
		{name: "extra interleaved Origin before recovered ring", interleaved: true, relayFault: "other", mismatch: "more origins than its manifest"},
		{name: "interleaved sequence gap before recovered ring", interleaved: true, relayFault: "gap", mismatch: "noncontiguous origin sequence"},
		{name: "interleaved terminal HLC before recovered ring", interleaved: true, relayFault: "stamp", mismatch: "terminal HLC differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, s := openNamespacedStoredPrefixRuntime(t, dir)
			for i, key := range []string{"trimmed", "retained"} {
				if _, err := s.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
					t.Fatal(err)
				}
				if tc.interleaved {
					peer := testStartupPeerOrigin(1, rt.clock.Now().WallNs, "peer")
					peer.Seq = uint64(i + 1)
					if err := s.ApplyMutation(ctx, peer); err != nil {
						t.Fatal(err)
					}
				}
			}
			node, relay := rt.NodeID(), rt.tarp
			if err := relay.db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
				cut, err := relay.readCut(snap, gen)
				if err != nil {
					return err
				}
				key := tarpOriginKey(gen, node)
				switch {
				case tc.relayFault != "":
					pos, id, seq, logical := uint64(1), node, uint64(2), "trimmed"
					switch tc.relayFault {
					case "other":
						id, seq = hlc.NodeID{2}, 1
					case "gap":
						pos, seq, logical = 3, 3, "retained"
					case "stamp":
						pos, logical = 3, "retained"
					}
					replacement, err := encodeRelayRecord(&pb.Mutation{
						NamespaceFormat: relay.namespace, Origin: id[:], Seq: seq, Hlc: newHLC(1, id),
						Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
							Vertex: &pb.Vertex{Key: keyspace.DataPrefix + logical},
						}}},
					}, 0)
					if err != nil {
						return err
					}
					// Keep the WAL shape, chain and primary proof intact while
					// substituting one row that the smaller ring will not load.
					var predecessor [32]byte
					for i := pos; i <= cut.last; i++ {
						entryKey := tarpEntryKey(gen, i)
						raw, err := snap.Get(entryKey)
						if err != nil {
							return err
						}
						wal := raw[sha256.Size:]
						if i == pos {
							predecessor, wal = [32]byte(raw[:sha256.Size]), replacement
							// A duplicate cannot have two unique forward index rows.
							// The other substitutions preserve the exact index pair
							// so startup reaches the intended Origin validation.
							if tc.relayFault != "duplicate" {
								oldIdentity, err := snap.Get(tarpOriginalPositionKey(gen, i))
								if err != nil {
									return err
								}
								newIdentity := relayOriginalIdentity(id, seq)
								if !bytes.Equal(oldIdentity, newIdentity[:]) {
									batch.Delete(tarpOriginalKey(gen, oldIdentity))
									stageRelayOriginal(gen, batch, id, seq, i)
								}
							}
						}
						batch.Put(entryKey, append(predecessor[:], wal...))
						predecessor = tarpEntryDigest(predecessor, i, wal)
					}
					cut.digest = predecessor
				case tc.wrongRoot:
					cut.originProof.digest[0] ^= 1
				case tc.substitute:
					other := hlc.NodeID{2}
					raw := encodeTarpOrigin(2, hlc.Timestamp{WallNs: 1, NodeID: other})
					batch.Delete(key)
					batch.Put(tarpOriginKey(gen, other), raw)
					cut.originProof = tarpOriginLeaf(other, raw)
				case tc.seq == 0:
					batch.Delete(key)
					cut.origins = 0
					cut.originProof = tarpOriginProofRef{}
				default:
					stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
					raw := encodeTarpOrigin(tc.seq, stamp)
					batch.Put(key, raw)
					cut.originProof = tarpOriginLeaf(node, raw)
				}
				batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(relay.namespace))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
			reopened, err := OpenGraphDatabase(ctx, dir, node, graph, mutationlog.Options{Capacity: 1}, relay.namespace)
			if reopened != nil {
				_ = reopened.Close()
				t.Fatal("reopened a certified Origin image that disagrees with its retained WAL")
			}
			if err == nil || !strings.Contains(err.Error(), tc.mismatch) {
				t.Fatalf("reopen error = %v, want retained-WAL mismatch %q", err, tc.mismatch)
			}
		})
	}
}

func TestTarpResumeCombinesTrimmedAndSnapshotOrigins(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	runtime, executor := openTarpTestRuntime(t, dir, 8)
	snapshotOnly := hlc.NodeID{2}
	finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	marks := map[string]uint64{hex.EncodeToString(snapshotOnly[:]): 7}
	if err := executor.ApplySnapshotWatermarks(marks, hlc.Timestamp{WallNs: 10, NodeID: snapshotOnly}); err != nil {
		t.Fatal(err)
	}
	if err := finish(true); err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{3}
	for seq := uint64(1); seq <= 2; seq++ {
		m := &pb.Mutation{
			Origin: peer[:], Seq: seq, Hlc: &pb.HLCTimestamp{WallNs: int64(seq) + 20, NodeId: peer[:]},
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "peer"}}}},
		}
		if err := executor.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatal(err)
	}
	want := executor.OriginStates()
	if len(want) != 3 || runtime.log.Len() != 3 {
		t.Fatalf("fixture Origins = %v, relay = %d", want, runtime.log.Len())
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, executor := openTarpTestRuntime(t, dir, 1)
	if got := executor.OriginStates(); !slices.Equal(got, want) {
		t.Fatalf("reopened recovery Origins = %+v, want %+v", got, want)
	}
	if reopened.log.Len() != 1 {
		t.Fatalf("reopen did not shrink the relay to one retained entry: %d", reopened.log.Len())
	}
	for _, row := range want {
		if got, err := executor.CommittedOriginSequence(ctx, row.Origin); err != nil || got != row.LastSeq {
			t.Fatalf("certified reopened Origin %x = %d/%v, want %d", row.Origin, got, err, row.LastSeq)
		}
	}
}

func TestTarpGraphSnapshotPreservesCutAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	rt, service := openTarpTestRuntime(t, dir, 3)
	_, err := service.PutVertices(t.Context(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "kept"}}})
	if err != nil {
		t.Fatal(err)
	}
	// This bucket remains cold while the peer Snapshot merges unrelated
	// data. Its local contribution history must cross the generation switch.
	if _, err := service.AddEdges(t.Context(), &pb.AddEdgesRequest{Edges: []*pb.Edge{
		{Tail: "kept", Head: "other", Weight: 2},
		{Tail: "kept", Head: "other", Weight: 4},
	}}); err != nil {
		t.Fatal(err)
	}
	finish, err := service.BeginSnapshotInstallChecked(t.Context(), func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	remote := hlc.NodeID{2}
	stamp := hlc.Timestamp{NodeID: remote, WallNs: 1000}
	rt.graph.PutVertexWithExpirationHLC("from-peer", &pb.Vertex{Key: "from-peer"}, time.Time{}, stamp)
	if err = service.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(remote[:]): 9}, stamp); err != nil {
		t.Fatal(err)
	}
	if got := service.LocalSeq(remote); got != 0 {
		t.Fatalf("staged but uncommitted origin visible at %d", got)
	}
	if err = finish(true); err != nil {
		t.Fatal(err)
	}
	requireCertifiedVertexDeadlines(t, rt)
	if rt.log.Len() != 0 {
		t.Fatal("prior ring survived snapshot")
	}
	if err = rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, service = openTarpTestRuntime(t, dir, 3)
	for _, k := range []string{"from-peer", "kept"} {
		got, err := service.GetVertex(t.Context(), &pb.GetVertexRequest{Key: k})
		if err != nil || got.GetVertex().GetKey() != k {
			t.Fatalf("reopened %q: %v, %v", k, got, err)
		}
	}
	edge, err := service.GetEdge(t.Context(), &pb.GetEdgeRequest{Tail: "kept", Head: "other"})
	if err != nil || edge.GetEdge().GetWeight() != 6 {
		t.Fatalf("reopened cold Edge = %v, %v", edge, err)
	}
	if service.LocalSeq(remote) != 9 || service.LocalSeq(hlc.NodeID{1}) != 2 {
		t.Fatalf("incorrect restored origins %v", service.OriginStates())
	}
	if tip, ok := rt.log.LastSeq(); !ok || tip != 3 {
		t.Fatalf("incorrect restored snapshot boundary %v/%d", ok, tip)
	}
	_, err = service.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "successor"}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTarpRuntimeAcknowledgesOnlyOwnedD4Publications(t *testing.T) {
	ctx := t.Context()
	rt := openSparseTarpGraphOnlyTestRuntime(t, t.TempDir(), 1, "")
	s := rt.Executor()
	s.WithTombstoneTTL(time.Hour)
	initial := requireCertifiedVertexDeadlines(t, rt)
	put := func(key string) error {
		_, err := s.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: key}}})
		return err
	}
	if err := put("live"); err != nil {
		t.Fatal(err)
	}
	if after := requireCertifiedVertexDeadlines(t, rt); initial != after {
		t.Fatal("unrelated Vertex changed the applied D4 witness")
	}
	if _, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{"live"}}); err != nil {
		t.Fatal(err)
	}
	owned := requireCertifiedVertexDeadlines(t, rt)
	if owned == initial {
		t.Fatal("retained Delete did not advance the applied D4 witness")
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	err = rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		key := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "unowned"}
		return rows.PutFloor(w, gen, key, graphstore.Floor{
			HLC: hlc.Timestamp{WallNs: 1}, Expiration: time.Now().Add(time.Hour),
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	before := s.LocalSeq(hlc.NodeID{1})
	if err := put("other"); err == nil {
		t.Fatal("published a new operation across an unowned D4 change")
	}
	if after := s.LocalSeq(hlc.NodeID{1}); after != before || rt.graph.AppliedVertexTombstoneWitness() != owned {
		t.Fatal("failed publication advanced the applied Graph cut")
	}
}

func TestTarpFailedGraphSnapshotReopensOldCut(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	rt, service := openTarpTestRuntime(t, dir, 3)
	_, err := service.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "before"}})
	if err != nil {
		t.Fatal(err)
	}
	finish, err := service.BeginSnapshotInstallChecked(t.Context(), func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	rt.graph.PutVertexWithExpirationHLC("partial", &pb.Vertex{Key: "partial"}, time.Time{}, hlc.Timestamp{WallNs: 1000, NodeID: hlc.NodeID{2}})
	if err = finish(false); err != nil {
		t.Fatal(err)
	}
	if err = rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, service = openTarpTestRuntime(t, dir, 3)
	if _, ok := service.cache.GetVertex("partial"); ok {
		t.Fatal("failed merge published")
	}
	if _, ok := service.cache.GetVertex("before"); !ok {
		t.Fatal("previous generation lost")
	}
}

func TestTarpGraphSnapshotDiscardsPreparedGenerationOnAuthorityLoss(t *testing.T) {
	ctx := t.Context()
	rt, service := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "graph"), 3)
	if _, err := service.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "before"}}); err != nil {
		t.Fatal(err)
	}
	before, err := rt.tarp.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()

	var finishing bool
	finishChecks := 0
	revoked := errors.New("test: Snapshot authority revoked")
	finish, err := service.BeginSnapshotInstallChecked(ctx, func() error {
		if finishing {
			finishChecks++
			if finishChecks == 3 {
				return revoked
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	remote := hlc.NodeID{2}
	stamp := hlc.Timestamp{WallNs: 1000, NodeID: remote}
	rt.graph.PutVertexWithExpirationHLC("hidden", &pb.Vertex{Key: "hidden"}, time.Time{}, stamp)
	local := rt.NodeID()
	if err := service.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(remote[:]): 9, hex.EncodeToString(local[:]): 2}, stamp); err != nil {
		t.Fatal(err)
	}
	finishing = true
	if err := finish(true); !errors.Is(err, revoked) {
		t.Fatalf("finish = %v, want authority loss", err)
	}
	if !service.SnapshotRepairRequired() {
		t.Fatal("authority loss cleared the Snapshot publication fault")
	}
	if got := service.LocalSeq(remote); got != 0 {
		t.Fatalf("authority loss exposed uncommitted origin at %d", got)
	}
	if got := service.LocalSeq(local); got != 1 {
		t.Fatalf("authority loss changed the existing origin to %d", got)
	}
	current, err := rt.tarp.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	if current.Generation != before.Generation || current.Revision != before.Revision {
		t.Fatalf("authority loss changed cut to %d/%d", current.Generation, current.Revision)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := rows.GetVertex(current.Snapshot, current.Generation, "hidden"); err != nil || found {
		t.Fatalf("unpublished Vertex became visible: found=%t err=%v", found, err)
	}
	next, err := rt.tarp.db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Abort()
	if next.ID() != before.Generation+3 {
		t.Fatalf("next generation = %d, want an Edge replay scratch and aborted staged generation", next.ID())
	}
}

func TestTarpSnapshotRetryProvesCleanCut(t *testing.T) {
	for _, mutation := range []string{"none", "overwrite", "delete", "watermark"} {
		t.Run(mutation, func(t *testing.T) {
			rt, s := openTarpTestRuntime(t, filepath.Join(t.TempDir(), "graph"), 3)
			ctx := t.Context()
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "before"}}); err != nil {
				t.Fatal(err)
			}
			end, err := s.BeginSnapshotInstallChecked(ctx, func() error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			now := hlc.Timestamp{NodeID: hlc.NodeID{3}, WallNs: time.Now().Add(time.Second).UnixNano()}
			switch mutation {
			case "overwrite":
				rt.graph.PutVertexWithExpirationHLC("before", &pb.Vertex{Key: "before", Value: &pb.Vertex_String_{String_: "partial"}}, time.Time{}, now)
			case "delete":
				rt.graph.DeleteVertexHLC("before", now, time.Now().Add(time.Minute))
			case "watermark":
				if err := s.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(now.NodeID[:]): 3}, now); err != nil {
					t.Fatal(err)
				}
			}
			if err := end(false); err != nil {
				t.Fatal(err)
			}
			retry, err := s.BeginSnapshotInstallChecked(ctx, func() error { return nil })
			if mutation == "overwrite" || mutation == "delete" {
				if err == nil {
					t.Fatal("retry accepted partial live state")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: "before"}); err == nil {
				t.Fatal("clean retry reopened reads before verified publication")
			}
			if err := retry(true); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetVertex(ctx, &pb.GetVertexRequest{Key: "before"}); err != nil {
				t.Fatal(err)
			}
			if got := s.LocalSeq(now.NodeID); got != 0 {
				t.Fatalf("retry published a previous attempt's cutoff at %d", got)
			}
		})
	}
}

// Kill the process with an older relay view held. The first crash occurs in
// the generation's final validator, after every staged row has reached disk;
// the second occurs after publication but before clean DB or pin shutdown.
func TestTarpSnapshotProcessCrashWithPinnedReplay(t *testing.T) {
	const phaseVar = "LANTERN_TEST_TARP_CRASH_PHASE"
	const dirVar = "LANTERN_TEST_TARP_CRASH_DIR"
	remote := hlc.NodeID{2}
	if phase := os.Getenv(phaseVar); phase != "" {
		dir := os.Getenv(dirVar)
		rt, svc := openTarpTestRuntime(t, dir, 2)
		if _, err := svc.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "before"}}); err != nil {
			t.Fatal(err)
		}
		ref := rt.log.RetainedEntries()[0]
		pin, err := rt.tarp.Pin()
		if err != nil {
			t.Fatal(err)
		}
		crash := func() error {
			if _, err := pin.Read(ref); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir+".ready", []byte(phase), 0600); err != nil {
				t.Fatal(err)
			}
			process, err := os.FindProcess(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			if err = process.Kill(); err != nil {
				t.Fatal(err)
			}
			select {}
		}
		finish, err := svc.BeginSnapshotInstallChecked(t.Context(), func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		stamp := hlc.Timestamp{WallNs: 1000, NodeID: remote}
		rt.graph.PutVertexWithExpirationHLC("peer", &pb.Vertex{Key: "peer"}, time.Time{}, stamp)
		if err := svc.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(remote[:]): 9}, stamp); err != nil {
			t.Fatal(err)
		}
		if phase == "staged" {
			// Invoke the same durable commit used by finish, with an explicit
			// crash at the last instruction before manifest publication.
			prepared, err := svc.prepareTarpGraphSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.projection.target.Abort()
			_, err = svc.publishTarpGraphSnapshot(t.Context(), prepared, crash)
			t.Fatal("did not crash before publication", err)
		}
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
		t.Fatal("did not crash after publication", crash())
	}
	for _, phase := range []string{"staged", "published"} {
		t.Run(phase, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "db")
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTarpSnapshotProcessCrashWithPinnedReplay$")
			cmd.Env = append(os.Environ(), phaseVar+"="+phase, dirVar+"="+dir)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			ready, readErr := os.ReadFile(dir + ".ready")
			if !errors.As(err, &exit) || ctx.Err() != nil || readErr != nil || string(ready) != phase {
				t.Fatalf("subprocess missed %s boundary: %v, %v, %s", phase, err, readErr, output)
			}
			rt, svc := openTarpTestRuntime(t, dir, 2)
			_, before := svc.cache.GetVertex("before")
			_, peer := svc.cache.GetVertex("peer")
			tip, ok := rt.log.LastSeq()
			hasPeer := phase == "published"
			wantTip, wantOrigin, retained := uint64(1), uint64(0), 1
			if hasPeer {
				wantTip, wantOrigin, retained = 2, 9, 0
			}
			if !before || peer != hasPeer || svc.LocalSeq(remote) != wantOrigin || !ok || tip != wantTip || rt.log.Len() != retained {
				t.Fatalf("after crash at %s: before=%v peer=%v peer seq=%d local tip=%d retained=%d", phase, before, peer, svc.LocalSeq(remote), tip, rt.log.Len())
			}
			if _, err := svc.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "successor"}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTarpRemoteGapAndDuplicateAcrossRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	rt, s := openTarpTestRuntime(t, dir, 4)
	origin := hlc.NodeID{9}
	mutation := func(seq uint64) *pb.Mutation {
		return &pb.Mutation{Origin: origin[:], Seq: seq, Hlc: newHLC(int64(seq), origin), Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: fmt.Sprintf("remote-%d", seq)}}}}}
	}
	if err := s.ApplyMutation(t.Context(), mutation(2)); err != nil {
		t.Fatal(err)
	}
	if s.LocalSeq(origin) != 0 || rt.log.Len() != 0 {
		t.Fatal("future delivery advanced durable cursor")
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = openTarpTestRuntime(t, dir, 4)
	for _, n := range []uint64{2, 1, 2} {
		if err := s.ApplyMutation(t.Context(), mutation(n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, s = openTarpTestRuntime(t, dir, 4)
	if err := s.ApplyMutation(t.Context(), mutation(1)); err != nil {
		t.Fatal(err)
	}
	if got := s.LocalSeq(origin); got != 2 || rt.log.Len() != 2 {
		t.Fatalf("duplicate changed cut %d/%d", got, rt.log.Len())
	}
	for _, k := range []string{"remote-1", "remote-2"} {
		if _, err := s.GetVertex(t.Context(), &pb.GetVertexRequest{Key: k}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNamespacedTarpReopensCertifiedOriginsWithoutResidentProjection(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	opts := mutationlog.Options{Capacity: 3}
	runtime, executor := openByteBoundRelayGraph(t, dir, opts)
	first, other := hlc.NodeID{0x32}, hlc.NodeID{0x33}
	put := func(id hlc.NodeID, seq uint64) {
		t.Helper()
		stamp := runtime.clock.Now().WallNs
		m := &pb.Mutation{NamespaceFormat: keyspace.Version, Origin: id[:], Seq: seq, Hlc: newHLC(stamp, id), Op: &pb.MutationOp{
			Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: keyspace.DataPrefix + hex.EncodeToString(id[:])}}},
		}}
		if err := executor.ApplyMutation(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	put(first, 1)
	put(other, 1)
	put(first, 2)
	want := requireTarpPeerOriginFrontier(t, runtime)
	if len(want) != 2 || executor.origins.m != nil {
		t.Fatalf("namespaced Origin custody = %v, resident=%v", want, executor.origins.m)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	opts.Capacity = 1
	runtime, _ = openByteBoundRelayGraph(t, dir, opts)
	trimmed := readTestRelayRetention(t, runtime)
	if trimmed.cut.first != 3 || trimmed.cut.last != 3 || trimmed.physicalFirst != 1 {
		t.Fatalf("reopened cut did not retire the peer's only Relay row: %+v", trimmed)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, executor = openByteBoundRelayGraph(t, dir, opts)
	got := requireTarpPeerOriginFrontier(t, runtime)
	if readTestRelayRetention(t, runtime) != trimmed ||
		!slices.EqualFunc(got, want, func(a, b *pb.OriginState) bool { return proto.Equal(a, b) }) || executor.origins.m != nil {
		t.Fatalf("reopened namespaced frontier = %v, resident=%v", got, executor.origins.m)
	}
	seq, err := executor.CommittedOriginSequence(ctx, first)
	if err != nil || seq != 2 {
		t.Fatalf("checked point after reopen = %d/%v", seq, err)
	}
	foldTestOriginRecovery(t, runtime)
	image := &runtime.tarp.recoveryOrigins
	image.mu.Lock()
	truncateErr := image.base.file.Truncate(0)
	image.mu.Unlock()
	if truncateErr != nil {
		t.Fatal(truncateErr)
	}
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "must-stay-absent"}}); err == nil {
		t.Fatal("source write succeeded without ready Origin recovery evidence")
	}
	if _, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "must-stay-absent"}); err == nil || executor.LocalSeq(runtime.NodeID()) != 0 {
		t.Fatalf("refused recovery admission exposed a graph or origin effect: %v", err)
	}
}

func TestNamespacedTarpRestoresSingleOriginWithoutRetainedRelay(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	opts := mutationlog.Options{Capacity: 2}
	rt, executor := openByteBoundRelayGraph(t, dir, opts)
	donor := openSparseTarpGraphOnlyTestRuntime(t, t.TempDir(), 0x32, keyspace.Version)
	if _, err := donor.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "from-donor"}}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, sink); err != nil {
		t.Fatal(err)
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	installer := replication.NewCertifiedGraphOnlySnapshotInstaller(&initialSnapshotTargetProbe{Executor: executor},
		replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}, nil)
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil {
		t.Fatal(err)
	}
	want := readTestRelayRetention(t, rt)
	if want.cut.origins != 1 || want.cut.last == 0 || want.cut.first-1 != want.cut.last || rt.log.Len() != 0 {
		t.Fatalf("seeded Snapshot lacks an empty retained interval: %+v", want)
	}
	frontier := requireTarpPeerOriginFrontier(t, rt)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	rt, executor = openByteBoundRelayGraph(t, dir, opts)
	got := requireTarpPeerOriginFrontier(t, rt)
	if readTestRelayRetention(t, rt) != want || rt.log.Len() != 0 ||
		!slices.EqualFunc(got, frontier, func(a, b *pb.OriginState) bool { return proto.Equal(a, b) }) ||
		requireCommittedOriginSequence(t, executor, donor.NodeID()) != 1 {
		t.Fatalf("Full reopen lost the Snapshot-only certified Origin: %v", got)
	}
	if err := rt.GraphStore().Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.GraphStore().Read(); err == nil {
		t.Fatal("test still has a readable GraphStore")
	}
	owner, ack := &rt.tarp.recoveryOrigins, rt.tarp.acknowledgedOrigins.Load()
	if owned, seq, err := owner.point(ctx, ack, donor.NodeID()); !owned || seq != 1 || err != nil {
		t.Fatalf("independent resident point = %t/%d/%v", owned, seq, err)
	}
	var rows []OriginState
	if owned, err := owner.visit(ctx, ack, func(row OriginState) error {
		rows = append(rows, row)
		return nil
	}); !owned || err != nil || len(rows) != 1 ||
		rows[0] != (OriginState{Origin: donor.NodeID(), LastSeq: 1, LastHLC: hlcFromProto(frontier[0].GetLastHlc())}) {
		t.Fatalf("independent resident stream = %t/%v/%v", owned, rows, err)
	}
}

func TestNamespacedTarpOriginRecoveryFullReopen(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	opts := mutationlog.Options{Capacity: 16}
	t.Log("case=fresh-empty")
	rt, executor := openByteBoundRelayGraph(t, dir, opts)
	const key = "retained"
	assertOwner := func(ack tarpAcknowledgedOrigins) {
		t.Helper()
		owner := &rt.tarp.recoveryOrigins
		if !owner.matches(&ack) || cap(owner.delta) != tarpOriginChunkRows || executor.origins.m != nil {
			t.Fatal("missing exact acknowledged owner or unexpected recovery backing")
		}
		if ack.count <= tarpOriginChunkRows {
			if owner.base.file != nil || owner.base.witness != (tarpOriginWitness{}) ||
				uint64(len(owner.delta)) != ack.count || rt.OriginRecoveryScratchBytes() != 0 {
				t.Fatal("bounded startup frontier did not fit in the original fileless delta")
			}
		} else {
			wantBytes := ack.count * originRecoveryRecordBytes
			if owner.base.file == nil || owner.base.witness != ack.tarpOriginWitness ||
				len(owner.delta) != 0 || rt.OriginRecoveryScratchBytes() != wantBytes {
				t.Fatal("larger startup frontier did not use the separately charged image")
			}
			if info, err := owner.base.file.Stat(); err != nil || info.Size() != int64(wantBytes) {
				t.Fatalf("larger startup image has wrong size: %v/%v", info, err)
			}
		}
		t.Logf("verified rows=%d tip=%d delta=%d/%d file=%t logical=%d", ack.count, ack.tip,
			len(owner.delta), cap(owner.delta), owner.base.file != nil, rt.OriginRecoveryScratchBytes())
	}
	graphAndOriginal := func(tip uint64) (*pb.Vertex, []byte) {
		t.Helper()
		if tip == 0 {
			return nil, nil
		}
		got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := encodeRelayRecord(mustMutationLogEntry(t, rt.log, tip).Op, 0)
		if err != nil {
			t.Fatal(err)
		}
		return got.GetVertex(), raw
	}
	reopen := func(label string) {
		t.Helper()
		cut := readTestRelayRetention(t, rt)
		ack := *rt.tarp.acknowledgedOrigins.Load()
		revision := rt.GraphStore().CommittedRevision()
		refs := rt.log.RetainedEntries()
		vertex, original := graphAndOriginal(ack.tip)
		pin, err := executor.pinPublishedOrigins(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var want []OriginState
		err = pin.visit(ctx, func(row OriginState) error {
			want = append(want, row)
			return nil
		})
		pin.close()
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil || rt.OriginRecoveryScratchBytes() != 0 {
			t.Fatalf("close retained Origin scratch: %d/%v", rt.OriginRecoveryScratchBytes(), err)
		}
		t.Logf("case=%s", label)
		rt, executor = openByteBoundRelayGraph(t, dir, opts)
		assertOwner(ack)
		actual, replay := graphAndOriginal(ack.tip)
		if got := rt.tarp.acknowledgedOrigins.Load(); *got != ack ||
			readTestRelayRetention(t, rt) != cut || !slices.Equal(refs, rt.log.RetainedEntries()) ||
			rt.GraphStore().CommittedRevision() != revision || !proto.Equal(actual, vertex) || !bytes.Equal(replay, original) {
			t.Fatalf("reopened cut changed: %+v", got)
		}
		owner := &rt.tarp.recoveryOrigins
		index := 0
		owned, err := owner.visit(ctx, &ack, func(row OriginState) error {
			if index >= len(want) || row != want[index] {
				t.Fatalf("independent row %d = %+v", index, row)
			}
			index++
			return nil
		})
		if !owned || err != nil || index != len(want) {
			t.Fatalf("independent frontier = %t/%d/%v; want %d", owned, index, err, len(want))
		}
		if owned, seq, err := owner.point(ctx, &ack, rt.NodeID()); !owned || err != nil || seq != ack.localSeq {
			t.Fatalf("independent local point = %t/%d/%v", owned, seq, err)
		}
	}
	assertOwner(tarpAcknowledgedOrigins{})
	reopen("full-empty")
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
		t.Fatal(err)
	}
	reopen("full-one")
	wall := rt.clock.Now().WallNs
	for i := 1; i < tarpOriginChunkRows; i++ {
		if err := executor.ApplyMutation(ctx, testStartupPeerOrigin(i, wall, key)); err != nil {
			t.Fatalf("prepare Origin %d: %v", i, err)
		}
	}
	reopen("full-limit")

	next := testStartupPeerOrigin(tarpOriginChunkRows, wall, key)
	id := hlc.NodeID(next.GetOrigin())
	owner, db := &rt.tarp.recoveryOrigins, rt.GraphStore()
	prior, revision := rt.tarp.acknowledgedOrigins.Load(), db.CommittedRevision()
	base := owner.base
	budget, fill := configureOriginRotationVolume(t, db)
	full := fill()
	if err := executor.ApplyMutation(ctx, next); connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("first rotation under full volume = %v", err)
	}
	pending := executor.pendingMutations[id][1]
	if pending == nil || pending.applied || pending.faulted || !proto.Equal(pending.mutation, next) ||
		rt.tarp.acknowledgedOrigins.Load() != prior || db.CommittedRevision() != revision || owner.base != base ||
		owner.rotationCleanup != nil || rt.OriginRecoveryScratchBytes() != 0 ||
		budget.Observe() != (scratch.VolumeObservation{AccountedBytes: originRotationTestVolumeBytes, Refusals: 1}) {
		t.Fatal("first rotation refusal changed the cut or retained an image")
	}
	full.Release()
	for range 2 {
		if err := executor.ApplyMutation(ctx, next); err != nil {
			t.Fatal(err)
		}
	}
	charge := budget.Observe()
	if tip, _ := rt.log.LastSeq(); tip != prior.tip+1 || db.CommittedRevision() != revision+1 ||
		owner.base.witness != prior.tarpOriginWitness || len(owner.delta) != 1 || owner.delta[0].Origin != id ||
		rt.OriginRecoveryScratchBytes() != prior.count*originRecoveryRecordBytes ||
		charge.AccountedBytes == 0 || charge.Refusals != 1 || owner.base.volume == nil {
		t.Fatal("next Origin did not rotate the exact base and select the original once")
	}
	reopen("full-above")
	if got := budget.Observe(); got != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("old owner retained its rotation charge across Close: %+v", got)
	}

	// Keep the real primaries and proof but claim that one fewer row exists.
	// Startup must not accept extra rows or grow the resident backing.
	if err := rt.GraphStore().UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := rt.tarp.readCut(snap, gen)
		if err != nil {
			return err
		}
		cut.origins--
		batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(keyspace.Version))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	node := rt.NodeID()
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	t.Log("case=miscount")
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	rejected, err := OpenGraphDatabase(ctx, dir, node, graph, opts, keyspace.Version)
	if rejected != nil {
		_ = rejected.Close()
	}
	if rejected != nil || !errors.Is(err, errInvalidTarpOriginProof) {
		t.Fatalf("startup with 257 real rows and a claimed 256 = %v", err)
	}
}
