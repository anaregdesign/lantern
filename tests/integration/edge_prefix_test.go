package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
)

// seedPrefixEdges creates both endpoints as live vertices and then puts edges
// with a future expiration so the prefix suites exercise expiring rows too.
func seedPrefixEdges(t *testing.T, ctx context.Context, l *client.Lantern, pairs [][2]string) {
	t.Helper()
	keySet := map[string]struct{}{}
	for _, p := range pairs {
		keySet[p[0]] = struct{}{}
		keySet[p[1]] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	seedPrefixVertices(t, ctx, l, keys)

	exp := time.Now().Add(time.Hour)
	edges := make([]client.EdgeInput, len(pairs))
	for i, p := range pairs {
		edges[i] = client.EdgeInput{Tail: p[0], Head: p[1], Weight: 1, Expiration: exp}
	}
	if _, err := l.PutEdges(ctx, edges); err != nil {
		t.Fatalf("PutEdges: %v", err)
	}
}

func collectEdges(t *testing.T, ctx context.Context, l *client.Lantern, opts ...client.EdgeScanOption) []string {
	t.Helper()
	out := []string{}
	for batch, err := range l.ScanEdgesAll(ctx, 100, opts...) {
		if err != nil {
			t.Fatalf("ScanEdgesAll: %v", err)
		}
		for _, e := range batch {
			out = append(out, e.GetTail()+"->"+e.GetHead())
		}
	}
	sort.Strings(out)
	return out
}

func TestSDK_ScanEdges_TailHeadFilters(t *testing.T) {
	l, cleanup := newPrefixSDKClient(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	seedPrefixEdges(t, ctx, l, [][2]string{
		{"user:1", "post:1"},
		{"user:1", "post:2"},
		{"user:2", "post:3"},
		{"user:2", "session:1"},
		{"admin:1", "post:9"},
		{"admin:1", "session:7"},
	})

	cases := []struct {
		name string
		opts []client.EdgeScanOption
		want []string
	}{
		{
			name: "all",
			want: []string{
				"admin:1->post:9", "admin:1->session:7",
				"user:1->post:1", "user:1->post:2",
				"user:2->post:3", "user:2->session:1",
			},
		},
		{
			name: "tail user:",
			opts: []client.EdgeScanOption{client.WithEdgeScanTailPrefix("user:")},
			want: []string{
				"user:1->post:1", "user:1->post:2",
				"user:2->post:3", "user:2->session:1",
			},
		},
		{
			name: "head post:",
			opts: []client.EdgeScanOption{client.WithEdgeScanHeadPrefix("post:")},
			want: []string{
				"admin:1->post:9",
				"user:1->post:1", "user:1->post:2",
				"user:2->post:3",
			},
		},
		{
			name: "tail user: + head post:",
			opts: []client.EdgeScanOption{
				client.WithEdgeScanTailPrefix("user:"),
				client.WithEdgeScanHeadPrefix("post:"),
			},
			want: []string{
				"user:1->post:1", "user:1->post:2", "user:2->post:3",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collectEdges(t, ctx, l, tc.opts...)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestSDK_ScanEdges_Pagination(t *testing.T) {
	l, cleanup := newPrefixSDKClient(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pairs := [][2]string{
		{"t:1", "h:1"}, {"t:1", "h:2"}, {"t:1", "h:3"},
		{"t:2", "h:1"}, {"t:2", "h:2"},
	}
	seedPrefixEdges(t, ctx, l, pairs)

	// Page through with limit=2.
	seen := []string{}
	var cursor []byte
	for {
		page, next, err := l.ScanEdges(ctx,
			client.WithEdgeScanTailPrefix("t:"),
			client.WithEdgeScanLimit(2),
			client.WithEdgeScanCursor(cursor),
		)
		if err != nil {
			t.Fatalf("ScanEdges: %v", err)
		}
		for _, e := range page {
			seen = append(seen, e.GetTail()+"->"+e.GetHead())
		}
		if len(next) == 0 {
			break
		}
		cursor = next
	}
	want := []string{
		"t:1->h:1", "t:1->h:2", "t:1->h:3",
		"t:2->h:1", "t:2->h:2",
	}
	if len(seen) != len(want) {
		t.Fatalf("paged result %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("paged result %v, want %v", seen, want)
		}
	}
}

// TestSDK_DeleteEdgesByPrefix exercises the full DeleteEdgesByPrefix
// round-trip (#899): the tail∩head intersection is deleted, dry-run
// reports the matched count without mutating, limit caps a single call,
// and an all-empty request is rejected with InvalidArgument so a bulk
// edge wipe is always explicitly scoped.
func TestSDK_DeleteEdgesByPrefix(t *testing.T) {
	l, cleanup := newPrefixSDKClient(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	seed := func() {
		seedPrefixEdges(t, ctx, l, [][2]string{
			{"user:1", "post:1"},
			{"user:1", "post:2"},
			{"user:2", "post:3"},
			{"user:2", "session:1"},
			{"admin:1", "post:9"},
		})
	}

	t.Run("all-empty request is rejected", func(t *testing.T) {
		seed()
		if _, err := l.DeleteEdgesByPrefix(ctx); err == nil {
			t.Fatal("DeleteEdgesByPrefix with no prefix: want InvalidArgument, got nil")
		}
		// Nothing was deleted.
		if got := collectEdges(t, ctx, l); len(got) != 5 {
			t.Fatalf("after rejected delete, edges = %v (want 5)", got)
		}
	})

	t.Run("dry-run reports the count without mutating", func(t *testing.T) {
		seed()
		n, err := l.DeleteEdgesByPrefix(ctx,
			client.WithEdgeDeleteTailPrefix("user:"),
			client.WithEdgeDeleteHeadPrefix("post:"),
			client.WithEdgeDeleteDryRun(),
		)
		if err != nil {
			t.Fatalf("DeleteEdgesByPrefix dry-run: %v", err)
		}
		if n != 3 {
			t.Fatalf("dry-run count = %d, want 3", n)
		}
		if got := collectEdges(t, ctx, l); len(got) != 5 {
			t.Fatalf("after dry-run, edges = %v (want 5 — dry-run must not mutate)", got)
		}
	})

	t.Run("deletes only the tail and head intersection", func(t *testing.T) {
		seed()
		n, err := l.DeleteEdgesByPrefix(ctx,
			client.WithEdgeDeleteTailPrefix("user:"),
			client.WithEdgeDeleteHeadPrefix("post:"),
		)
		if err != nil {
			t.Fatalf("DeleteEdgesByPrefix: %v", err)
		}
		if n != 3 {
			t.Fatalf("deleted = %d, want 3", n)
		}
		got := collectEdges(t, ctx, l)
		want := []string{
			"admin:1->post:9",
			"user:2->session:1",
		}
		if len(got) != len(want) {
			t.Fatalf("surviving edges = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("surviving edges = %v, want %v", got, want)
			}
		}
	})

	t.Run("limit caps a single call and repeated calls drain", func(t *testing.T) {
		seed()
		total := uint64(0)
		for {
			n, err := l.DeleteEdgesByPrefix(ctx,
				client.WithEdgeDeleteTailPrefix("user:"),
				client.WithEdgeDeleteLimit(1),
			)
			if err != nil {
				t.Fatalf("DeleteEdgesByPrefix limited: %v", err)
			}
			if n > 1 {
				t.Fatalf("limited delete removed %d, want ≤1", n)
			}
			total += n
			if n == 0 {
				break
			}
		}
		// user:1 has 2 post edges, user:2 has post:3 + session:1 → 4 user: edges.
		if total != 4 {
			t.Fatalf("drained total = %d, want 4", total)
		}
		got := collectEdges(t, ctx, l)
		if len(got) != 1 || got[0] != "admin:1->post:9" {
			t.Fatalf("surviving edges = %v, want [admin:1->post:9]", got)
		}
	})
}

func TestTarpEdgePrefixDeleteAfterReopen(t *testing.T) {
	dir := t.TempDir()
	open := func(t *testing.T) *client.Lantern {
		t.Helper()
		graph := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
		rt, err := service.OpenGraphDatabase(t.Context(), dir, hlc.NodeID{1}, graph, mutationlog.Options{Capacity: 16}, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		srv := newConnectTestServer(t, rt.Executor().WithTombstoneTTL(time.Hour), nil)
		return newConnectClientFor(t, srv.url)
	}
	t.Run("seed", func(t *testing.T) {
		seedPrefixEdges(t, t.Context(), open(t), [][2]string{
			{"tail", "p:b"}, {"tail", "p:a\x00"}, {"tail", "p:a"}, {"other", "p:a"},
		})
	})
	t.Run("delete", func(t *testing.T) {
		sdk := open(t)
		n, err := sdk.DeleteEdgesByPrefix(t.Context(), client.WithEdgeDeleteTailPrefix("tail"), client.WithEdgeDeleteHeadPrefix("p:"), client.WithEdgeDeleteLimit(2))
		if err != nil || n != 2 {
			t.Fatalf("bounded prefix Delete = %d, %v", n, err)
		}
	})
	t.Run("verify", func(t *testing.T) {
		if got := collectEdges(t, t.Context(), open(t)); !slices.Equal(got, []string{"other->p:a", "tail->p:b"}) {
			t.Fatalf("reopened edges = %q", got)
		}
	})
}

func TestGraphOnlyEdgePrefixDeleteFrameAdmissionOverRealConnect(t *testing.T) {
	t.Setenv("LANTERN_AUTH_MODE", "off")
	t.Setenv("LANTERN_RECEIPT_MODE", "graph-only")
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	t.Setenv("LANTERN_MAX_SEND_MSG_BYTES", "512")
	cfg, err := provider.NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Search.Enabled = false
	rt, closeRT, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRT)
	executor := rt.Executor().WithTombstoneTTL(time.Hour)
	if _, err := provider.NewRuntimeCertified(rt, executor, rt.Replication(), cfg.Net); err != nil {
		t.Fatal(err)
	}
	if !rt.GraphCache().UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("provider did not select native GraphOnly staging")
	}
	server := newConnectTestServerWithOptions(t, executor, nil, connect.WithSendMaxBytes(cfg.Net.MaxSendMsgBytes))
	rpc := graphv1connect.NewLanternServiceClient(h2cClient(), server.url)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	heads := []string{"p:a", "p:b", "p:c"}
	for i := range heads {
		heads[i] += strings.Repeat("x", 220)
		if result, err := rpc.PutEdge(ctx, connect.NewRequest(&pb.PutEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: heads[i], Weight: 1},
		})); err != nil || result.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("PutEdge to %q = %v/%v", heads[i], result, err)
		}
	}
	before := executor.LocalSeq(rt.NodeID())
	req := &pb.DeleteEdgesByPrefixRequest{TailPrefix: "tail", HeadPrefix: "p:", Limit: uint32(len(heads))}
	if reply, err := rpc.DeleteEdgesByPrefix(ctx, connect.NewRequest(req)); reply != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
		executor.LocalSeq(rt.NodeID()) != before {
		t.Fatalf("oversized prefix changed the committed Origin: %v/%v", reply, err)
	}
	for _, head := range heads {
		if _, err := rpc.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: "tail", Head: head})); err != nil {
			t.Fatalf("oversized prefix changed Edge to %q: %v", head, err)
		}
	}
	req.Limit = 1
	if reply, err := rpc.DeleteEdgesByPrefix(ctx, connect.NewRequest(req)); err != nil || reply.Msg.GetDeleted() != 1 ||
		executor.LocalSeq(rt.NodeID()) != before+1 {
		t.Fatalf("bounded retry did not commit one exact Delete: %v/%v", reply, err)
	}
	for i, head := range heads {
		_, err := rpc.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: "tail", Head: head}))
		if i == 0 && connect.CodeOf(err) != connect.CodeNotFound || i != 0 && err != nil {
			t.Fatalf("selected Edge to %q: %v", head, err)
		}
	}
}
