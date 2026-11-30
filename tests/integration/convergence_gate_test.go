package integration_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/proto"
)

// convergenceNode is a tombstone-enabled sibling of pumpNode
// (peer_pump_test.go). The only difference from newPumpNode is the
// extra WithTombstoneTTL on the service: the partition→heal convergence
// gate below exercises Delete vs Put races, which only converge when
// the replication apply path stamps HLC tombstones (a delete handled
// via the non-HLC backend leaves no fence, so a re-delivered older Put
// can resurrect the key on some replicas but not others). Everything
// else — the Connect/h2c httptest server, the SDK client, the
// startPump / waitForVertex / waitForEdge helpers — is reused verbatim
// from the pump harness, so a convergenceNode IS a *pumpNode.
func newConvergenceNode(t *testing.T, nodeID hlc.NodeID, tombstoneTTL time.Duration) *pumpNode {
	t.Helper()
	log := mutationlog.New(mutationlog.Options{Capacity: 1024, SubscriberBuffer: 1024})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(nodeID, hlc.Options{})
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	svc := service.NewLanternService(cache).
		WithReplication(log, clock, nil).
		WithTombstoneTTL(tombstoneTTL)
	rep := service.NewLanternReplicationService(log, cache, clock).
		WithOriginStates(svc).
		WithSearchConfig(svc)
	srv := newConnectTestServer(t, svc, rep)

	return &pumpNode{
		url:    srv.url,
		cache:  cache,
		clock:  clock,
		log:    log,
		svc:    svc,
		sdk:    newConnectClientFor(t, srv.url),
		nodeID: nodeID,
	}
}

// waitForVertexAbsent polls cache.GetVertex until the key is gone or the
// deadline elapses. It is the tombstone-aware counterpart of
// waitForVertex: a deleted key must converge to *absent* on every
// replica, so the assertion waits for the terminal "not present" state
// rather than a value.
func waitForVertexAbsent(t *testing.T, cache *graphcache.GraphCache[string, *pb.Vertex], key string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, ok := cache.GetVertex(key); !ok {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, ok := cache.GetVertex(key)
	return !ok
}

func waitForEdgeAbsent(t *testing.T, cache *graphcache.GraphCache[string, *pb.Vertex], tail, head string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, ok := cache.GetWeight(tail, head); !ok {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, ok := cache.GetWeight(tail, head)
	return !ok
}

// waitForVertexValue polls cache.GetVertex until the key holds the
// expected string value or the deadline elapses. Returns the last value
// observed (for diagnostics) and whether it matched. Used to assert that
// an LWW conflict converges to the higher-HLC writer's payload on every
// replica.
func waitForVertexValue(t *testing.T, cache *graphcache.GraphCache[string, *pb.Vertex], key, want string, timeout time.Duration) (string, bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		if v, ok := cache.GetVertex(key); ok {
			if s, err := client.StringValue(v); err == nil {
				last = s
				if s == want {
					return s, true
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return last, false
}

// TestConvergence_PartitionHealReconverges is the HA correctness gate
// for issue #715. It stands up a three-replica leaderless cluster, holds
// the peer pumps DOWN to simulate a network partition, applies divergent
// writes to individual replicas, then HEALS the partition by attaching a
// full-mesh of pumps and asserts that every replica reconverges to one
// byte-identical state.
//
// The gate covers exactly the conflict classes the replication RFC
// (docs/replication.md §"Conflict resolution") guarantees converge under
// arbitrary delivery order:
//
//   - LWW-Register (PutVertex / PutEdge): the strictly-higher HLC wins.
//   - Additive merge (AddEdge): contributions from distinct origins carry
//     distinct ContribIDs and SUM; re-delivery dedups.
//   - Tombstone (Delete with a HIGHER HLC than the racing Put): the
//     delete wins and the key converges to absent. Any Put whose HLC is
//     strictly older than the delete is dropped on every replica
//     (README "LANTERN_TOMBSTONE_TTL"), so the outcome is delivery-order
//     independent.
//
// The reverse race — a Put whose HLC is *newer* than a delete
// (resurrection) — is intentionally NOT asserted here: the project only
// guarantees that an older Put is fenced, and ha-runbook.md documents
// resurrection as a known hazard rather than a convergence guarantee. A
// gate that asserted it would encode a property the system does not
// claim to provide.
//
// The winner of each LWW race is made deterministic by sequencing: all
// "loser" writes happen first, then a real-time gap, then the "winner"
// writes. Because every replica reads the same wall clock, the later
// write carries the strictly-higher HLC.
func TestConvergence_PartitionHealReconverges(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping partition→heal convergence gate in short mode")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Tombstone retention comfortably exceeds every write TTL below so the
	// D4 clamp never rejects a write and tombstones never expire mid-test;
	// convergence is decided on the stored HLC, not on local expiration.
	const (
		tombstoneTTL = 24 * time.Hour
		writeTTL     = time.Hour
		converge     = 8 * time.Second
	)

	a := newConvergenceNode(t, hlc.NodeID{0xA1}, tombstoneTTL)
	b := newConvergenceNode(t, hlc.NodeID{0xB2}, tombstoneTTL)
	c := newConvergenceNode(t, hlc.NodeID{0xC3}, tombstoneTTL)
	nodes := []*pumpNode{a, b, c}

	// ----------------------------------------------------------------
	// Phase 1 — PARTITION. No pumps are running, so writes stay local to
	// the replica that received them and the cluster diverges.
	// ----------------------------------------------------------------

	// Round 1: the "loser" / uncontested writes (lower HLC).
	if _, err := a.sdk.PutVertex(ctx, "ow", "ow-from-A", writeTTL); err != nil {
		t.Fatalf("a.PutVertex(ow): %v", err)
	}
	if _, err := a.sdk.PutVertex(ctx, "del", "doomed", writeTTL); err != nil {
		t.Fatalf("a.PutVertex(del): %v", err)
	}
	if _, err := a.sdk.PutVertex(ctx, "only-a", "only-on-A", writeTTL); err != nil {
		t.Fatalf("a.PutVertex(only-a): %v", err)
	}
	if _, err := a.sdk.PutEdge(ctx, "pe-t", "pe-h", 5.0, writeTTL); err != nil {
		t.Fatalf("a.PutEdge: %v", err)
	}
	// Additive merge: A and B each contribute 1.0 to the same edge from
	// distinct origins, so the contributions sum to 2.0 cluster-wide.
	if _, err := a.sdk.AddEdge(ctx, "m-t", "m-h", 1.0, writeTTL); err != nil {
		t.Fatalf("a.AddEdge: %v", err)
	}
	if _, err := b.sdk.AddEdge(ctx, "m-t", "m-h", 1.0, writeTTL); err != nil {
		t.Fatalf("b.AddEdge: %v", err)
	}
	if _, err := c.sdk.PutVertex(ctx, "only-c", "only-on-C", writeTTL); err != nil {
		t.Fatalf("c.PutVertex(only-c): %v", err)
	}

	// Real-time gap so the Round 2 writes carry a strictly-higher HLC
	// (every replica shares the same wall clock).
	time.Sleep(25 * time.Millisecond)

	// Round 2: the "winner" writes on B (higher HLC).
	if _, err := b.sdk.PutVertex(ctx, "ow", "ow-from-B", writeTTL); err != nil {
		t.Fatalf("b.PutVertex(ow): %v", err)
	}
	if _, err := b.sdk.DeleteVertex(ctx, "del"); err != nil {
		t.Fatalf("b.DeleteVertex(del): %v", err)
	}
	if _, err := b.sdk.PutEdge(ctx, "pe-t", "pe-h", 9.0, writeTTL); err != nil {
		t.Fatalf("b.PutEdge: %v", err)
	}

	// ----------------------------------------------------------------
	// Phase 2 — HEAL. Attach a full mesh of pumps. Each pump subscribes
	// to its peers from an empty cursor and replays their entire logs, so
	// every divergent mutation reaches every replica.
	// ----------------------------------------------------------------
	a.startPump(ctx, t, []string{b.url, c.url})
	b.startPump(ctx, t, []string{a.url, c.url})
	c.startPump(ctx, t, []string{a.url, b.url})

	// ----------------------------------------------------------------
	// Phase 3 — CONVERGENCE. Every replica must reach the same terminal
	// state for the full controlled keyspace.
	// ----------------------------------------------------------------
	nodeName := map[*pumpNode]string{a: "A", b: "B", c: "C"}

	for _, n := range nodes {
		name := nodeName[n]

		// LWW vertex: B's higher-HLC write wins on every replica.
		if got, ok := waitForVertexValue(t, n.cache, "ow", "ow-from-B", converge); !ok {
			t.Errorf("node %s: vertex %q did not converge to %q (last=%q)", name, "ow", "ow-from-B", got)
		}

		// Uncontested writes from A and C propagate everywhere.
		if got, ok := waitForVertexValue(t, n.cache, "only-a", "only-on-A", converge); !ok {
			t.Errorf("node %s: vertex %q did not converge to %q (last=%q)", name, "only-a", "only-on-A", got)
		}
		if got, ok := waitForVertexValue(t, n.cache, "only-c", "only-on-C", converge); !ok {
			t.Errorf("node %s: vertex %q did not converge to %q (last=%q)", name, "only-c", "only-on-C", got)
		}

		// Tombstone: B's delete has the higher HLC, so the key converges
		// to absent on every replica (A's older Put is fenced).
		if !waitForVertexAbsent(t, n.cache, "del", converge) {
			t.Errorf("node %s: vertex %q did not converge to absent (tombstone-wins)", name, "del")
		}

		// Additive merge: two distinct-origin contributions sum to 2.0.
		if w, ok := waitForEdge(t, n.cache, "m-t", "m-h", 2.0, converge); !ok || w != 2.0 {
			t.Errorf("node %s: edge m-t->m-h converged to w=%v ok=%v, want 2.0/true", name, w, ok)
		}

		// LWW edge: B's higher-HLC PutEdge (9.0) replaces A's 5.0.
		if w, ok := waitForEdge(t, n.cache, "pe-t", "pe-h", 9.0, converge); !ok || w != 9.0 {
			t.Errorf("node %s: edge pe-t->pe-h converged to w=%v ok=%v, want 9.0/true", name, w, ok)
		}
	}

	// Belt-and-suspenders: assert byte-identical vertex payloads and
	// exact edge weights across all three replicas, not merely that each
	// reached its own expected value. This is the literal "byte-for-byte
	// identical state" the gate promises.
	assertReplicasIdentical(t, nodes,
		[]string{"ow", "del", "only-a", "only-c", "pe-t", "pe-h", "m-t", "m-h"},
		[][2]string{{"m-t", "m-h"}, {"pe-t", "pe-h"}})
}

// TestConvergence_BornExpiredPutRemovesPriorLiveState verifies the HA side of
// the Put outcome contract. EXPIRED is an accepted, delete-like overwrite, so
// its mutation must reach a peer that still holds an older live value/edge.
func TestConvergence_BornExpiredPutRemovesPriorLiveState(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping born-expired HA convergence gate in short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const (
		tombstoneTTL = 24 * time.Hour
		converge     = 5 * time.Second
	)
	a := newConvergenceNode(t, hlc.NodeID{0xD1}, tombstoneTTL)
	b := newConvergenceNode(t, hlc.NodeID{0xD2}, tombstoneTTL)

	// B first holds the older live state while the nodes are partitioned.
	if outcome, err := b.sdk.PutVertex(ctx, "expired-overwrite", "old", time.Hour); err != nil || outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("seed PutVertex outcome=%v err=%v", outcome, err)
	}
	if outcome, err := b.sdk.PutVertex(ctx, "if-absent-expired", "old", time.Hour); err != nil || outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("seed if-absent target outcome=%v err=%v", outcome, err)
	}
	if outcome, err := b.sdk.PutEdge(ctx, "expired-tail", "expired-head", 9, time.Hour); err != nil || outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("seed PutEdge outcome=%v err=%v", outcome, err)
	}
	time.Sleep(25 * time.Millisecond)

	// A accepts newer absolute expirations in the past. The outcome is
	// authoritative and both mutations must be retained for peer convergence.
	past := time.Now().Add(-time.Second)
	if outcome, err := a.sdk.PutVertexAt(ctx, "expired-overwrite", "dead", past); err != nil || outcome != client.PutOutcomeExpired {
		t.Fatalf("expired PutVertex outcome=%v err=%v", outcome, err)
	}
	if outcome, err := a.sdk.PutVertexIfAbsentAt(ctx, "if-absent-expired", "dead", past); err != nil || outcome != client.PutOutcomeExpired {
		t.Fatalf("expired PutVertexIfAbsent outcome=%v err=%v", outcome, err)
	}
	if outcome, err := a.sdk.PutEdgeAt(ctx, "expired-tail", "expired-head", 1, past); err != nil || outcome != client.PutOutcomeExpired {
		t.Fatalf("expired PutEdge outcome=%v err=%v", outcome, err)
	}

	a.startPump(ctx, t, []string{b.url})
	b.startPump(ctx, t, []string{a.url})
	for name, node := range map[string]*pumpNode{"A": a, "B": b} {
		if !waitForVertexAbsent(t, node.cache, "expired-overwrite", converge) {
			t.Errorf("node %s retained the older vertex after EXPIRED Put", name)
		}
		if !waitForVertexAbsent(t, node.cache, "if-absent-expired", converge) {
			t.Errorf("node %s retained the older vertex after EXPIRED if-absent Put", name)
		}
		if !waitForEdgeAbsent(t, node.cache, "expired-tail", "expired-head", converge) {
			t.Errorf("node %s retained the older edge after EXPIRED Put", name)
		}
	}
	assertReplicasIdentical(
		t,
		[]*pumpNode{a, b},
		// PutEdge targets only the edge identity. B's endpoints pre-date the
		// overwrite and remain valid vertex state, while A's accepted-expired
		// Put must not create endpoint vertices merely to report EXPIRED. Their
		// asymmetric pre-partition vertex histories are therefore intentionally
		// outside this edge-convergence assertion.
		[]string{"expired-overwrite", "if-absent-expired"},
		[][2]string{{"expired-tail", "expired-head"}},
	)
}

// TestConvergence_MixedEdgeResetAndAdd proves that a later Add survives an
// earlier reset even when a replica receives the Add first. Both writes are
// committed over Connect/h2c while partitioned; the full-mesh pumps then
// deliver the same mutations in opposite orders on the two origin nodes.
func TestConvergence_MixedEdgeResetAndAdd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping mixed edge HA convergence gate in short mode")
	}
	for _, tc := range []struct {
		name  string
		reset func(context.Context, *pumpNode) error
		want  float32
	}{
		{
			name: "PutThenAdd",
			reset: func(ctx context.Context, n *pumpNode) error {
				_, err := n.sdk.PutEdge(ctx, "mixed-tail", "mixed-head", 10, time.Hour)
				return err
			},
			want: 13,
		},
		{
			name: "DeleteThenAdd",
			reset: func(ctx context.Context, n *pumpNode) error {
				_, err := n.sdk.DeleteEdge(ctx, "mixed-tail", "mixed-head")
				return err
			},
			want: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			a := newConvergenceNode(t, hlc.NodeID{0xE1}, 24*time.Hour)
			b := newConvergenceNode(t, hlc.NodeID{0xE2}, 24*time.Hour)
			if _, err := b.sdk.AddEdge(ctx, "mixed-tail", "mixed-head", 7, time.Hour); err != nil {
				t.Fatalf("AddEdge before reset: %v", err)
			}
			time.Sleep(25 * time.Millisecond)
			if err := tc.reset(ctx, a); err != nil {
				t.Fatalf("reset: %v", err)
			}
			time.Sleep(25 * time.Millisecond)
			if _, err := b.sdk.AddEdge(ctx, "mixed-tail", "mixed-head", 3, time.Hour); err != nil {
				t.Fatalf("AddEdge after reset: %v", err)
			}
			a.startPump(ctx, t, []string{b.url})
			b.startPump(ctx, t, []string{a.url})
			for name, n := range map[string]*pumpNode{"A": a, "B": b} {
				raw := graphv1connect.NewLanternServiceClient(h2cClient(), n.url)
				if got, ok := waitForWireEdge(t, ctx, raw, "mixed-tail", "mixed-head", tc.want, 5*time.Second); !ok || got != tc.want {
					t.Errorf("node %s edge weight=%g ok=%v, want %g", name, got, ok, tc.want)
				}
			}
		})
	}
}

func TestConvergence_DisorderedStoredAddUsesCanonicalWeight(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	source := newCertifiedPumpNode(t, hlc.NodeID{0x71}, 2<<20, 0)
	receiver := newCertifiedPumpNode(t, hlc.NodeID{0x72}, 2<<20, 0)
	const large = 1 << 50
	pairs := [][2]string{{"a", "b"}, {"c", "d"}, {"e", "f"}}
	for _, pair := range pairs {
		if _, err := receiver.sdk.PutEdge(ctx, pair[0], pair[1], large, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := source.sdk.AddEdge(ctx, "a", "b", -large, time.Minute); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	if _, err := source.sdk.AddEdges(ctx, []client.EdgeInput{
		{Tail: "c", Head: "d", Weight: -large, Expiration: deadline},
		{Tail: "e", Head: "f", Weight: -large, Expiration: deadline},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.sdk.PutEdge(ctx, "i", "j", large, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := source.sdk.AddEdgesWithIDs(ctx, []client.EdgeAddInput{
		{Edge: client.EdgeInput{Tail: "i", Head: "j", Weight: 1, Expiration: deadline}, ContribID: client.ContribID{0xf2}},
		{Edge: client.EdgeInput{Tail: "i", Head: "j", Weight: -large, Expiration: deadline}, ContribID: client.ContribID{0xf1}},
	}); err != nil {
		t.Fatal(err)
	}
	if weight, err := receiver.sdk.AddEdge(ctx, "i", "j", 7, time.Minute); err != nil || weight != large {
		t.Fatalf("later receiver Add = %v, %v", weight, err)
	}
	for i, pair := range pairs {
		id := client.ContribID{byte(0x73 + i)}
		if weight, err := receiver.sdk.AddEdgeWithID(ctx, pair[0], pair[1], float32(i+1), time.Minute, id); err != nil || weight != large {
			t.Fatalf("initial receiver Add on %v = %v, %v", pair, weight, err)
		}
	}
	if _, err := source.sdk.PutEdge(ctx, "g", "h", large, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Opposite ID and request order make the first Add round away while the
	// canonical fold of both Adds cancels the reset first.
	weights, err := source.sdk.AddEdgesWithIDs(ctx, []client.EdgeAddInput{
		{Edge: client.EdgeInput{Tail: "g", Head: "h", Weight: 1, Expiration: deadline}, ContribID: client.ContribID{0xf2}},
		{Edge: client.EdgeInput{Tail: "g", Head: "h", Weight: -large, Expiration: deadline}, ContribID: client.ContribID{0xf1}},
	})
	if err != nil || !slices.Equal(weights, []float32{large, 1}) {
		t.Fatalf("inverted tail pair outcomes = %v, %v", weights, err)
	}
	// Both the delayed singular Add and the original two-bucket batch must
	// cancel the large reset before folding the receiver's later Source.
	receiver.startPump(ctx, t, []string{source.url})
	for i, pair := range pairs {
		want := float32(i + 1)
		if got, ok := waitForWireEdge(t, ctx, receiver.raw, pair[0], pair[1], want, 5*time.Second); !ok || got != want {
			t.Fatalf("receiver Edge %v after replication = %v", pair, got)
		}
		id := client.ContribID{byte(0x73 + i)}
		if existed, err := receiver.sdk.DeleteEdgeContribution(ctx, pair[0], pair[1], id); err != nil || !existed {
			t.Fatalf("Delete final Source on %v = %t, %v", pair, existed, err)
		}
		if _, err := receiver.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: pair[0], Head: pair[1]})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("zero-sum Edge %v after Delete = %v", pair, err)
		}
	}
	if got, ok := waitForWireEdge(t, ctx, receiver.raw, "g", "h", 1, 5*time.Second); !ok || got != 1 {
		t.Fatalf("receiver inverted tail pair = %v, found %t", got, ok)
	}
	if got, ok := waitForWireEdge(t, ctx, receiver.raw, "i", "j", 8, 5*time.Second); !ok || got != 8 {
		t.Fatalf("receiver interleaved batch = %v, found %t", got, ok)
	}
}

// assertReplicasIdentical fails the test if any vertex key or edge pair
// differs across the supplied replicas. Vertex presence+payload is
// compared by deterministic proto marshaling; edge presence+weight by
// exact float32 equality. An absent key must be absent on every replica.
func assertReplicasIdentical(t *testing.T, nodes []*pumpNode, vertexKeys []string, edges [][2]string) {
	t.Helper()
	if len(nodes) < 2 {
		return
	}
	ref := nodes[0]
	for _, key := range vertexKeys {
		refV, refOK := ref.cache.GetVertex(key)
		for _, n := range nodes[1:] {
			gotV, gotOK := n.cache.GetVertex(key)
			if refOK != gotOK {
				t.Errorf("vertex %q presence diverged: node0=%v nodeN=%v", key, refOK, gotOK)
				continue
			}
			if refOK && string(mustMarshalVertex(t, refV)) != string(mustMarshalVertex(t, gotV)) {
				t.Errorf("vertex %q payload diverged across replicas", key)
			}
		}
	}
	for _, e := range edges {
		refW, refOK := ref.cache.GetWeight(e[0], e[1])
		for _, n := range nodes[1:] {
			gotW, gotOK := n.cache.GetWeight(e[0], e[1])
			if refOK != gotOK {
				t.Errorf("edge %v presence diverged: node0=%v nodeN=%v", e, refOK, gotOK)
				continue
			}
			if refOK && refW != gotW {
				t.Errorf("edge %v weight diverged: node0=%g nodeN=%g", e, refW, gotW)
			}
		}
	}
}

// mustMarshalVertex deterministically marshals a vertex for byte-equality
// comparison across replicas. Kept local to the integration suite so it
// does not depend on the service package's test-only helper of the same
// shape.
func mustMarshalVertex(t *testing.T, v *pb.Vertex) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(v)
	if err != nil {
		t.Fatalf("marshal vertex: %v", err)
	}
	return b
}
