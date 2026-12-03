package graphcache

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestPendingProtectedEdgeIncidenceKeepsSharedAndDisjointOwners(t *testing.T) {
	deadline := time.Now().UTC().Add(time.Hour)
	c, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return rows.PutVertex(w, gen, "finite", graphstore.Vertex[string]{Value: "finite value", Expiration: deadline})
	})
	ctx := t.Context()
	if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.vertices.Detach("a") || !c.vertices.Detach("b") {
		t.Fatal("fixture must omit permanent endpoints before the protected Add")
	}

	old := EdgeKey[string]{Tail: "a", Head: "b"}
	shared := EdgeKey[string]{Tail: "b", Head: "a"}
	loop := EdgeKey[string]{Tail: "a", Head: "a"}
	finite := EdgeKey[string]{Tail: "finite", Head: "b"}
	write := func(writer StorageRowWriter[string, string], edge EdgeKey[string], injected error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, batch, gen, StorageKeys[string]{Edges: []EdgeKey[string]{edge}, SkipImplicitVertices: true}); err != nil {
				return err
			}
			return injected
		})
	}
	start := func(edge EdgeKey[string], id byte, weight, effective float32, overPending bool) *EdgeAddTransaction[string, string] {
		t.Helper()
		items := []EdgeItem[string]{{Tail: edge.Tail, Head: edge.Head, ContribID: ContribID{id}, Weight: weight, NoEndpointCreation: true}}
		stamp := hlc.Timestamp{WallNs: int64(id) + 1}
		var stage *EdgeAddTransaction[string, string]
		var err error
		if overPending {
			stage, err = c.TryStoredEdgeBatchAppendOverPending(ctx, items, stamp)
		} else {
			stage, err = c.TryStoredEdgeAppend(ctx, items, stamp, &WriteAdmission{RequireLiveEndpoints: true})
		}
		if err != nil || stage == nil {
			t.Fatalf("Edge %v stage = %v/%v", edge, stage, err)
		}
		t.Cleanup(stage.Abort)
		if got := stage.Result(); !slices.Equal(got, EdgeAddOutcomes{{Accepted: true, Effective: effective}}) {
			t.Fatalf("Edge %v result = %+v, want effective %g", edge, got, effective)
		}
		return stage
	}
	retain := func(edge EdgeKey[string], id byte, weight, effective float32, overPending bool) *StoredEdgeAddOwner[string, string] {
		t.Helper()
		stage := start(edge, id, weight, effective, overPending)
		failure := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject protected Add WAL")}
		if err := write(stage, edge, failure); !errors.Is(err, failure) {
			t.Fatalf("Edge %v definite refusal = %v", edge, err)
		}
		if err := stage.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owner := stage.StoredEdgeAddOwner()
		if owner == nil || !owner.PreservesEndpoints() || !owner.RequiresIsolatedStorage() {
			t.Fatalf("Edge %v has no scoped protected repair owner", edge)
		}
		stage.Commit()
		return owner
	}
	assert := func(edge EdgeKey[string], weight float32) {
		t.Helper()
		assertStoredEdgeReadDetails(t, c, edge, EdgeDetail{Weight: weight, Found: true})
		if c.vertices.Count() != 0 {
			t.Fatal("protected Add installed a Vertex descriptor")
		}
	}

	// The fail-closed route never transfers unproven WAL effects into custody.
	stage := start(shared, 1, 3, 3, false)
	uncertain := &tarp.OpError{Operation: "apply", Outcome: tarp.Unknown, Err: tarp.ErrBusy}
	if err := write(stage, shared, uncertain); !errors.Is(err, uncertain) {
		t.Fatalf("uncertain write = %v", err)
	}
	stage.Abort()
	assertStoredEdgeReadDetails(t, c, shared, EdgeDetail{})
	if len(c.storage.pendingProtectedIncidence.byEndpoint) != 0 {
		t.Fatal("unacknowledged abort retained an incidence owner")
	}

	original := retain(shared, 1, 3, 3, false)
	peer := retain(shared, 2, 2, 5, true)
	disjoint := retain(loop, 3, -7, -7, true)
	// An accepted peer on the dirty route can connect a finite isolated
	// Vertex that startup already omitted, without writing its descriptor.
	finiteOwner := retain(finite, 4, 9, 9, true)
	assert(old, 1<<24)
	assert(shared, 5)
	assert(loop, -7)
	assert(finite, 9)
	if value, found, err := c.ReadVertex(finite.Tail); err != nil || !found || value != "finite value" {
		t.Fatalf("finite omitted Vertex during pending topology = %q/%t/%v", value, found, err)
	}
	if value, found, err := c.ReadVertex("a"); err != nil || !found || value != "" {
		t.Fatalf("Vertex a during pending topology = %q/%t/%v", value, found, err)
	}
	type vertexRead struct {
		key, value string
		found      bool
	}
	var vertices []vertexRead
	if err := c.VisitVertices(ctx, []string{"a", "missing", "b", "a"}, func(key, value string, found bool) {
		if len(vertices) == 0 {
			// A later primary update must not change a subsequent callback
			// whose incidence was already certified on the borrowed pin.
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{Value: "later"})
			}); err != nil {
				t.Error(err)
			}
		}
		vertices = append(vertices, vertexRead{key, value, found})
	}); err != nil || !slices.Equal(vertices, []vertexRead{{"a", "", true}, {"missing", "", false}, {"b", "", true}, {"a", "", true}}) {
		t.Fatalf("pending Vertex visit crossed its pin or lost request order: %+v/%v", vertices, err)
	}
	if value, found, err := c.ReadVertex("b"); err != nil || !found || value != "later" {
		t.Fatalf("Vertex b on the later cut = %q/%t/%v", value, found, err)
	}
	if c.vertices.Count() != 0 {
		t.Fatal("Vertex reads installed connected descriptors")
	}
	// A different retained owner at the same endpoint cannot prove this
	// header. The missing grant must leave that endpoint unqualified.
	incidence := &c.storage.pendingProtectedIncidence
	incidence.mu.Lock()
	owners := incidence.byEndpoint[shared.Head][shared]
	incidence.byEndpoint[shared.Head][shared] = map[*storedEdgeAddOwnership]struct{}{disjoint.token: {}}
	incidence.mu.Unlock()
	assertStoredEdgeReadDetails(t, c, shared, EdgeDetail{})
	incidence.mu.Lock()
	incidence.byEndpoint[shared.Head][shared] = owners
	incidence.mu.Unlock()
	assert(shared, 5)
	// Each tracked token must still have its own exact journal row. A valid
	// sibling's Source cannot qualify an extra, unrelated token.
	c.mu.RLock()
	incidence.mu.RLock()
	sharedBucket := c.edges.bucket(shared.Tail, shared.Head)
	_, complete := c.captureProtectedPendingHeaderLocked(shared, sharedBucket, owners, true)
	_, extra := c.captureProtectedPendingHeaderLocked(shared, sharedBucket, map[*storedEdgeAddOwnership]struct{}{original.token: {}, disjoint.token: {}}, true)
	incidence.mu.RUnlock()
	c.mu.RUnlock()
	if !complete || extra {
		t.Fatalf("all pending header Sources proved = %t, unrelated owner admitted = %t", complete, extra)
	}

	c.mu.RLock()
	bucket := c.edges.bucket(shared.Tail, shared.Head)
	read := c.pinOmittedEdgeEndpointsLocked([]edgeReadBucket[string]{{key: shared, weight: bucket}})
	if read.view == nil || !read.endpoints[shared.Tail].present || !read.endpoints[shared.Head].present {
		t.Error("the shared pending header did not certify both endpoints")
	}
	written, acknowledged := make(chan error, 1), make(chan struct{})
	go func() {
		err := write(peer, shared, nil)
		written <- err
		if err == nil {
			peer.StoragePublished()
		}
		close(acknowledged)
	}()
	if err := <-written; err != nil {
		t.Error(err)
	}
	if read.view != nil && read.endpoints[shared.Tail].present && read.endpoints[shared.Head].present {
		bucket.mu.Lock()
		got := c.edgeDetailOnOmittedCutLocked(read.view, shared, bucket, time.Now())
		bucket.mu.Unlock()
		if got != (EdgeDetail{Weight: 5, Found: true}) {
			t.Errorf("borrowed older cut lost an acknowledged Source: %+v", got)
		}
	}
	if err := read.close(); err != nil {
		t.Error(err)
	}
	c.mu.RUnlock()
	<-acknowledged
	// After one original repair, the sibling token still qualifies its
	// Source, and the header contributes only its committed degree.
	c.mu.RLock()
	incidence.mu.RLock()
	proof, proved := c.captureProtectedPendingHeaderLocked(shared, sharedBucket, incidence.byEndpoint[shared.Tail][shared], true)
	incidence.mu.RUnlock()
	if !proved || !proof.alreadySelected {
		t.Error("remaining owner lost its selected protected header")
	}
	view, err := db.Read()
	if err == nil {
		physical, degreeErr := rows.GetTopologyDegree(view.Snapshot, view.Generation, shared.Tail)
		degree, foldErr := c.protectedEdgeIncidenceOnCut(ctx, view, shared.Tail, physical, []protectedPendingHeader[string]{proof})
		if degreeErr != nil || foldErr != nil || degree != physical {
			t.Errorf("selected protected header changed physical degree = %+v/%+v/%v/%v", physical, degree, degreeErr, foldErr)
		}
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	}
	c.mu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	assert(shared, 5)
	assert(loop, -7)
	for _, item := range []struct {
		owner *StoredEdgeAddOwner[string, string]
		edge  EdgeKey[string]
	}{{disjoint, loop}, {original, shared}, {finiteOwner, finite}} {
		if err := write(item.owner, item.edge, nil); err != nil {
			t.Fatal(err)
		}
		item.owner.StoragePublished()
		assert(old, 1<<24)
		assert(shared, 5)
		assert(loop, -7)
		assert(finite, 9)
	}
	if len(c.storage.pendingProtectedIncidence.byEndpoint) != 0 {
		t.Fatal("all repairs selected but incidence custody remained")
	}
	if value, found, err := c.ReadVertex(finite.Tail); err != nil || !found || value != "finite value" {
		t.Fatalf("finite omitted Vertex after topology selection = %q/%t/%v", value, found, err)
	}
}
