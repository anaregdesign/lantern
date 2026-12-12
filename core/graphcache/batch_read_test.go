package graphcache

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVisitVerticesSharesTTLAcrossTheBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewGraphCache[string, string](time.Hour)
		expiry := time.Now().Add(time.Minute)
		if err := c.PutVertexWithExpiration("a", "live", expiry); err != nil {
			t.Fatal(err)
		}
		count := 0
		err := c.VisitVertices(t.Context(), []string{"a", "missing", "a"}, func(key, value string, found bool) {
			if found != (key == "a") || (found && value != "live") {
				t.Fatalf("visit(%q) = %q, %t", key, value, found)
			}
			if count == 0 {
				time.Sleep(2 * time.Minute)
			}
			count++
		})
		if err != nil || count != 3 {
			t.Fatalf("visits = %d, err = %v", count, err)
		}
		if _, found := c.GetVertex("a"); found {
			t.Fatal("later read returned expired Vertex")
		}
	})
}

func TestVisitVerticesColdReadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewGraphCacheWithStaging[string, string](time.Hour)
		loadErr := errors.New("unreadable Vertex")
		var loaded []string
		c.vertices.SetValueLoader(func(key string, _ time.Time) (string, error) {
			loaded = append(loaded, key)
			if key == "failed" {
				return "", loadErr
			}
			return key + " value", nil
		})
		for _, key := range []string{"expired", "live", "failed", "later"} {
			var expiry time.Time
			if key == "expired" {
				expiry = time.Now().Add(time.Minute)
			}
			if err := c.PutVertexWithExpiration(key, key+" value", expiry); err != nil {
				t.Fatal(err)
			}
			c.vertices.ReleaseValue(key)
		}
		time.Sleep(time.Minute)

		var visited []string
		visit := func(key, value string, found bool) {
			visited = append(visited, key)
			if found != (key == "live") || (found && value != "live value") {
				t.Errorf("visit(%q) = %q, %t", key, value, found)
			}
		}
		err := c.VisitVertices(t.Context(), []string{"missing", "expired", "live", "failed", "later"}, visit)
		if !errors.Is(err, loadErr) || !slices.Equal(loaded, []string{"live", "failed"}) ||
			!slices.Equal(visited, []string{"missing", "expired", "live"}) {
			t.Fatalf("batch: loaded=%v, visited=%v, err=%v", loaded, visited, err)
		}

		loaded, visited = nil, nil
		err = c.VisitVertices(t.Context(), []string{"failed"}, visit)
		if !errors.Is(err, loadErr) || !slices.Equal(loaded, []string{"failed"}) || len(visited) != 0 {
			t.Fatalf("single: loaded=%v, visited=%v, err=%v", loaded, visited, err)
		}
	})
}

func newStoredVertexVisitTest(t *testing.T, values map[string]string) (*GraphCache[string, string], *graphstore.DB, *graphstore.Rows[string, string]) {
	t.Helper()
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, value := range values {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: value}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	return c, db, rows
}

func TestVisitStoredVerticesKeepsPinnedAppliedView(t *testing.T) {
	c, db, rows := newStoredVertexVisitTest(t, map[string]string{
		"warm": "superseded", "cold": "prior cut", "owned": "owned Delete", "legacy": "legacy Delete",
	})
	ctx := t.Context()
	if !c.PutVertexWithExpirationHLC("warm", "applied warm", time.Time{}, hlc.Timestamp{WallNs: 1}) {
		t.Fatal("could not apply warm postimage")
	}
	deleteStage, err := c.BeginStoredVertexDeleteWithoutTombstones(ctx, []string{"owned"})
	if err != nil {
		t.Fatal(err)
	}
	deleteStage.Commit()
	if !c.DeleteVertex("legacy") {
		t.Fatal("could not apply legacy removal")
	}
	keys := []string{"warm", "cold", "owned", "legacy", "cold"}
	want := []string{"applied warm", "prior cut", "", "", "prior cut"}
	i := 0
	if err := c.VisitVertices(ctx, keys, func(key, value string, found bool) {
		if key != keys[i] || value != want[i] || found != (want[i] != "") {
			t.Fatalf("slot %d = %q/%q/%t, want %q/%q/%t", i, key, value, found, keys[i], want[i], want[i] != "")
		}
		if i == 0 {
			// This write only advances the physical storage. The callback
			// does not reenter the graph or cache.
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutVertex(w, gen, "cold", graphstore.Vertex[string]{Value: "later cut"})
			}); err != nil {
				t.Fatal(err)
			}
		}
		i++
	}); err != nil || i != len(keys) {
		t.Fatalf("visit count %d, error %v", i, err)
	}
	if value, found, err := c.ReadVertex("cold"); value != "later cut" || !found || err != nil {
		t.Fatalf("next visit should follow the newer cut: %q/%t/%v", value, found, err)
	}
}

func TestVisitStoredVerticesStopsAtCanceledOrInvalidRow(t *testing.T) {
	c, db, rows := newStoredVertexVisitTest(t, map[string]string{"first": "ok", "unreadable": "retained"})
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		broken := &corruptVertexRowWriter{Writer: w, corruptAt: 1}
		return rows.PutVertex(broken, gen, "unreadable", graphstore.Vertex[string]{Value: "retained"})
	}); err != nil {
		t.Fatal(err)
	}
	keys := []string{"first", "unreadable", "first"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var visited []string
	err := c.VisitVertices(ctx, keys, func(key, _ string, _ bool) {
		visited = append(visited, key)
		cancel()
	})
	if !errors.Is(err, context.Canceled) || !slices.Equal(visited, keys[:1]) || c.StorageError() != nil {
		t.Fatalf("canceled visit: keys %v, error %v, fault %v", visited, err, c.StorageError())
	}
	visited = nil
	err = c.VisitVertices(t.Context(), keys, func(key, _ string, _ bool) {
		visited = append(visited, key)
	})
	if !errors.Is(err, graphstore.ErrInvalidRow) || !slices.Equal(visited, keys[:1]) || !errors.Is(c.StorageError(), graphstore.ErrInvalidRow) {
		t.Fatalf("malformed visit: keys %v, error %v, fault %v", visited, err, c.StorageError())
	}
}

func TestGetEdgeDetailsRequestAlignmentAndVisibility(t *testing.T) {
	c := NewGraphCache[string, string](time.Hour)
	deadline := time.Now().Add(time.Hour)
	c.AddEdgeWithExpiration("live-tail", "live-head", 2.5, deadline)
	c.AddEdgeWithExpiration("dangling-tail", "dangling-head", 3, deadline)
	c.DeleteVertex("dangling-head")
	c.AddEdgeWithExpiration("expired-tail", "expired-head", 4, time.Now().Add(-time.Second))

	keys := []EdgeKey[string]{
		{Tail: "live-tail", Head: "live-head"},
		{Tail: "missing-tail", Head: "missing-head"},
		{Tail: "live-tail", Head: "live-head"},
		{Tail: "dangling-tail", Head: "dangling-head"},
		{Tail: "expired-tail", Head: "expired-head"},
		{Tail: "missing-tail", Head: "missing-head"},
	}
	got := c.GetEdgeDetails(keys)
	if len(got) != len(keys) {
		t.Fatalf("results = %d, want %d", len(got), len(keys))
	}
	if !got[0].Found || got[0].Weight != 2.5 || !got[0].Expiration.Equal(deadline) || got[2] != got[0] {
		t.Fatalf("duplicate live results = %+v / %+v", got[0], got[2])
	}
	for _, i := range []int{1, 3, 4, 5} {
		if got[i].Found {
			t.Fatalf("results[%d] = %+v, want missing", i, got[i])
		}
	}
	if got[1] != got[5] {
		t.Fatalf("duplicate missing results differ: %+v / %+v", got[1], got[5])
	}
	if empty := c.GetEdgeDetails(nil); len(empty) != 0 {
		t.Fatalf("empty batch = %+v", empty)
	}
}

func TestGetEdgeDetailsSingleKeyHonorsGraphCut(t *testing.T) {
	c := NewGraphCache[string, string](time.Hour)
	c.AddEdgeWithExpiration("tail", "head", 3, time.Time{})
	c.mu.Lock()

	started := make(chan struct{})
	read := make(chan EdgeDetail, 1)
	go func() {
		close(started)
		read <- c.GetEdgeDetails([]EdgeKey[string]{{Tail: "tail", Head: "head"}})[0]
	}()
	<-started
	select {
	case detail := <-read:
		c.mu.Unlock()
		t.Fatalf("single-key read bypassed the aggregate graph lock: %+v", detail)
	case <-time.After(50 * time.Millisecond):
	}
	c.mu.Unlock()
	select {
	case detail := <-read:
		if !detail.Found || detail.Weight != 3 {
			t.Fatalf("single-key detail = %+v, want live weight 3", detail)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("single-key read did not finish after the graph lock was released")
	}
}

func TestGetEdgeDetailsConcurrentBatchAndFastAdd(t *testing.T) {
	c := NewGraphCache[string, string](time.Hour)
	c.AddEdgeWithExpiration("tail", "a", 1, time.Time{})
	c.AddEdgeWithExpiration("tail", "b", 1, time.Time{})
	keys := []EdgeKey[string]{
		{Tail: "tail", Head: "a"},
		{Tail: "tail", Head: "b"},
		{Tail: "tail", Head: "a"},
		{Tail: "tail", Head: "b"},
	}
	stop := make(chan struct{})
	started := make(chan struct{}, 2)
	var wg sync.WaitGroup
	var writes atomic.Int64
	wg.Add(2)
	go func() {
		defer wg.Done()
		first := true
		for {
			select {
			case <-stop:
				return
			default:
			}
			c.PutEdgesWithExpiration([]EdgeItem[string]{
				{Tail: "tail", Head: "a", Weight: 2, Expiration: time.Time{}},
				{Tail: "tail", Head: "b", Weight: 2, Expiration: time.Time{}},
			})
			c.PutEdgesWithExpiration([]EdgeItem[string]{
				{Tail: "tail", Head: "a", Weight: 1, Expiration: time.Time{}},
				{Tail: "tail", Head: "b", Weight: 1, Expiration: time.Time{}},
			})
			writes.Add(1)
			if first {
				started <- struct{}{}
				first = false
			}
			runtime.Gosched()
		}
	}()
	go func() {
		defer wg.Done()
		first := true
		// The fast path has no aggregate graph lock. Its one-edge Add can
		// legitimately change a relative to b, but the duplicate a entries
		// within a single read still must agree.
		for {
			select {
			case <-stop:
				return
			default:
			}
			c.AddEdgeWithExpiration("tail", "a", 1, time.Time{})
			writes.Add(1)
			if first {
				started <- struct{}{}
				first = false
			}
			runtime.Gosched()
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()
	// Fast reads can finish before either goroutine is scheduled. Require a
	// completed mutation from BOTH writers before testing their live loops.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-deadline.C:
			t.Fatal("concurrent writer did not start")
		}
	}
	for i := 0; i < 200; i++ {
		got := c.GetEdgeDetails(keys)
		if !got[0].Found || !got[1].Found || got[0] != got[2] || got[1] != got[3] {
			t.Fatalf("mixed read at iteration %d: %+v", i, got)
		}
	}
	if writes.Load() == 0 {
		t.Fatal("concurrent writers made no progress")
	}
}

func TestGetEdgeDetailsLockOrderWithMaintenance(t *testing.T) {
	c := NewGraphCache[string, string](time.Hour)
	keys := []EdgeKey[string]{
		{Tail: "tail", Head: "a"},
		{Tail: "tail", Head: "b"},
		{Tail: "tail", Head: "c"},
	}
	for _, key := range keys {
		c.AddEdgeWithExpiration(key.Tail, key.Head, 1, time.Time{})
	}
	reverse := []EdgeKey[string]{keys[2], keys[1], keys[0]}
	var wg sync.WaitGroup
	for _, readKeys := range [][]EdgeKey[string]{keys, reverse} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_ = c.GetEdgeDetails(readKeys)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			c.AddEdgeWithExpiration("tail", "a", 1, time.Time{})
			c.PutEdgesWithExpiration([]EdgeItem[string]{
				{Tail: "tail", Head: "b", Weight: 1},
				{Tail: "tail", Head: "c", Weight: 1},
			})
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_ = c.SnapshotGraph()
			c.flushVertices()
			c.flush()
		}
	}()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("batch reads, Add, Snapshot, or GC deadlocked")
	}
}

func BenchmarkGetEdgeDetails(b *testing.B) {
	for _, size := range []int{1, 16, 128} {
		b.Run("batch-"+strconv.Itoa(size), func(b *testing.B) {
			c := NewGraphCache[string, string](time.Hour)
			keys := make([]EdgeKey[string], size)
			for i := range keys {
				keys[i] = EdgeKey[string]{Tail: "tail", Head: strconv.Itoa(i)}
				c.AddEdgeWithExpiration(keys[i].Tail, keys[i].Head, 1, time.Time{})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = c.GetEdgeDetails(keys)
			}
		})
	}
}

// Compare the standalone point read with the one-key batch used by the
// singular RPC while an unrelated edge writer holds GraphCache.mu.
func BenchmarkGetEdgeDetailVsSingleBatchContended(b *testing.B) {
	for _, tc := range []struct {
		name  string
		batch bool
	}{
		{name: "point"},
		{name: "single-batch", batch: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			c := NewGraphCache[string, string](time.Hour)
			c.AddEdgeWithExpiration("read", "edge", 1, time.Time{})
			c.AddEdgeWithExpiration("write", "edge", 1, time.Time{})
			keys := []EdgeKey[string]{{Tail: "read", Head: "edge"}}
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					select {
					case <-stop:
						return
					default:
					}
					c.PutEdgeWithExpiration("write", "edge", 1, time.Time{})
				}
			}()
			b.ReportAllocs()
			b.ResetTimer()
			if tc.batch {
				for i := 0; i < b.N; i++ {
					_ = c.GetEdgeDetails(keys)
				}
			} else {
				for i := 0; i < b.N; i++ {
					_, _, _ = c.GetEdgeDetail("read", "edge")
				}
			}
			b.StopTimer()
			close(stop)
			<-done
		})
	}
}

func TestVisitStoredConnectedVerticesWithoutColdSlots(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 1}
	vertex := graphstore.Vertex[string]{Value: "old", HLC: stamp}
	before := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "a", vertex),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{Value: "neighbor", HLC: stamp}),
			putTestResetEdge(rows, w, gen, before, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 1, HLC: stamp}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.vertices.Detach("a") || !c.vertices.Detach("b") {
		t.Fatal("fixture did not detach both connected descriptors")
	}
	if _, found, err := c.ReadVertex("a"); found || !errors.Is(err, ErrStoredVertexPutPreimage) || c.StorageError() != nil {
		t.Fatalf("uncertified connected read: found=%t, err=%v, storage=%v", found, err, c.StorageError())
	}
	if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if value, found, err := c.ReadVertex("a"); err != nil || !found || value != "old" {
		t.Fatalf("point read: value=%q, found=%t, err=%v", value, found, err)
	}
	var results []string
	if err := c.VisitVertices(ctx, []string{"a", "missing", "b", "a"}, func(key, value string, found bool) {
		if found != (key != "missing") {
			t.Errorf("Visit(%q): unexpected presence %t", key, found)
		}
		if len(results) == 0 {
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{Value: "new", HLC: stamp})
			}); err != nil {
				t.Error(err)
			}
		}
		results = append(results, value)
	}); err != nil || !slices.Equal(results, []string{"old", "", "neighbor", "old"}) {
		t.Fatalf("Visit crossed its pin: results=%q, err=%v", results, err)
	}
	if value, found, err := c.ReadVertex("a"); err != nil || !found || value != "new" || c.vertices.Count() != 0 {
		t.Fatalf("latest point read: value=%q, found=%t, err=%v, slots=%d", value, found, err, c.vertices.Count())
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		stale := graphstore.EdgeKey[string]{Tail: "b", Head: "a"}
		return putTestResetEdge(rows, w, gen, stale, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 1, HLC: stamp})
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := c.ReadVertex("a"); found || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("connected read exposed a changed incidence: found=%t, err=%v", found, err)
	}
}
