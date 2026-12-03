package authz

import (
	"fmt"
	"slices"
	"testing"

	"github.com/anaregdesign/lantern/core/cache/lru"
)

func TestScopeCacheBounds(t *testing.T) {
	cache := newScopeCache()
	cache.values = lru.New[scopeCacheKey, *Scope](3, 2048)
	var retained *Scope
	for i := 0; i < 50; i++ {
		prefix := fmt.Sprintf("visible:%d:", i)
		scope := cache.get(scopeCacheKey{setKey: fmt.Sprint(i)}, func() *Scope { return &Scope{ranges: []Range{{prefix, prefixEnd(prefix)}}} })
		if i == 0 {
			retained = scope
		}
		if stats := cache.values.Stats(); stats.Entries > 3 || stats.Bytes > 2048 {
			t.Fatal("cache exceeded bounded memory")
		}
	}
	if !retained.Contains("visible:0:1") {
		t.Fatal("eviction mutated active query scope")
	}
	builds := 0
	one := cache.get(scopeCacheKey{setKey: "warm"}, func() *Scope { builds++; return &Scope{} })
	two := cache.get(scopeCacheKey{setKey: "warm"}, func() *Scope { builds++; return &Scope{} })
	if one != two || builds != 1 {
		t.Fatal("warm scope was recompiled")
	}
}

func TestEdgeCandidateScopeChargesRetainedBacking(t *testing.T) {
	policy, err := CompileRolesWithEdgeMode([]Role{{ID: "writer", Rules: []PermissionRule{
		dataRule(Read, "source-a:"), dataRule(Read, "source-b:"), dataRule(Write, "target:"),
	}}}, DefaultPolicyLimits(), EdgeReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	access, err := policy.ForRoles([]string{"writer"})
	if err != nil {
		t.Fatal(err)
	}
	candidate := access.EdgeCandidateScope(EdgeDelete)
	if len(candidate.ranges) != 3 {
		t.Fatalf("expected three disjoint candidate ranges, got %v", candidate.ranges)
	}
	want := uint64(160 + len(access.setKey) + len(EdgeWrite) + 32*cap(candidate.ranges))
	for _, r := range candidate.ranges {
		want += uint64(len(r.Lower) + len(r.Upper))
	}
	if stats := policy.scopeCache.values.Stats(); stats.Entries != 1 || stats.Bytes != want {
		t.Fatalf("Edge candidate owned its full backing, but charged %d bytes, want %d", stats.Bytes, want)
	}

	policy.scopeCache.values = lru.New[scopeCacheKey, *Scope](1, want-1)
	uncached := access.EdgeCandidateScope(EdgeDelete)
	if stats := policy.scopeCache.values.Stats(); stats.Entries != 0 || stats.Bytes != 0 || stats.Rejected != 1 {
		t.Fatalf("over-budget Edge candidate retained: %+v", stats)
	}
	if !slices.Equal(candidate.ranges, uncached.ranges) ||
		!access.AllowsEdge(EdgeDelete, "source-a:item", "target:item") ||
		access.AllowsEdge(EdgeDelete, "target:item", "source-a:item") {
		t.Fatal("cache bypass changed candidate ranges or oriented Edge access")
	}
}

func BenchmarkScopeCache(b *testing.B) {
	var rules []PermissionRule
	for i := 0; i < 64; i++ {
		rules = append(rules, dataRule(Read, fmt.Sprintf("tenant:%04d:", i)))
	}
	policy, err := CompileRoles([]Role{{ID: "reader", Rules: rules}}, DefaultPolicyLimits())
	if err != nil {
		b.Fatal(err)
	}
	access, _ := policy.ForRoles([]string{"reader"})
	b.Run("warm", func(b *testing.B) {
		access.Scope(VertexRead)
		b.ReportAllocs()
		for b.Loop() {
			if !access.Scope(VertexRead).Contains("tenant:0010:public:1") {
				b.Fatal("scope lost")
			}
		}
	})
	b.Run("cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			scope := access.compileScope(VertexRead)
			if !scope.Contains("tenant:0010:public:1") {
				b.Fatal("scope lost")
			}
		}
	})
}

func TestScopeCacheUIDChurn(t *testing.T) {
	policy, err := CompileRoles([]Role{{ID: "personal", Rules: []PermissionRule{uidRule(Read, "users:", ":"), uidRule(Write, "users:", ":")}}}, DefaultPolicyLimits())
	if err != nil {
		t.Fatal(err)
	}
	var first *Scope
	for i := 1; i <= 300; i++ {
		uid := fmt.Sprintf("%032x", i)
		access, err := policy.BindRoles([]string{"personal"}, SubjectBindings{uid})
		if err != nil {
			t.Fatal(err)
		}
		scope := access.Scope(VertexRead)
		edge := access.EdgeCandidateScope(EdgeWrite)
		key := "users:" + uid + ":item"
		if !scope.Contains(key) || !edge.Contains(key) || scope.Contains("users:"+fmt.Sprintf("%032x", i+1)+":item") {
			t.Fatal("cache subject leaked", i)
		}
		if i == 1 {
			first = scope
		}
		if stats := policy.scopeCache.values.Stats(); stats.Entries > scopeCacheEntries || stats.Bytes > scopeCacheBytes {
			t.Fatal("cache grew without bound")
		}
	}
	if !first.Contains("users:" + fmt.Sprintf("%032x", 1) + ":item") {
		t.Fatal("cache eviction mutated retained view")
	}
}
