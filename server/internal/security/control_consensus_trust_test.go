package security

import (
	"crypto/ed25519"
	"fmt"
	"testing"
)

func TestS2CFixedMemberCount(t *testing.T) {
	for count := 0; count <= 33; count++ {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			members := make([]s2cMember, count)
			for i := range members {
				seed := [ed25519.SeedSize]byte{0x53, 0x32, 0x43, byte(i + 1)}
				key := ed25519.NewKeyFromSeed(seed[:])
				members[i] = s2cMember{ID: uint32(i + 1), PublicKey: [32]byte(key.Public().(ed25519.PublicKey)), Proposer: true}
			}
			digest, err := s2cMemberSetDigest(members)
			want := count >= 1 && count <= 31
			if (err == nil) != want || want && digest == [32]byte{} {
				t.Fatalf("count %d accepted=%t: %v", count, err == nil, err)
			}
		})
	}
}

func TestS2CTrustCurrentProfileEnrollment(t *testing.T) {
	for name, edit := range map[string]func(*s2cBootstrap){
		"mixed profiles":      func(b *s2cBootstrap) { b.Origins[0].Profile = s2cTestProfile() },
		"voting key":          func(b *s2cBootstrap) { b.Origins[0].PublicKey = b.Members[1].PublicKey },
		"missing namespace":   func(b *s2cBootstrap) { b.Origins[0].Namespace = 0 },
		"duplicate namespace": func(b *s2cBootstrap) { b.Origins[1].Namespace = b.Origins[0].Namespace },
		"arbitrary contract":  func(b *s2cBootstrap) { b.Origins[0].Profile.ConsumeContract[0] ^= 1 },
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := authorityTestFixture(t, 3)
			b := s2cBootstrap{Genesis: f.genesis, Members: f.members, Origins: f.origins, Bounds: f.trust.bounds}
			edit(&b)
			if _, err := newS2CTrust(b); err == nil {
				t.Fatal("invalid v2 enrollment accepted")
			}
		})
	}
}

func TestS2CTrustIndependentImmutableBootstrap(t *testing.T) {
	f := s2cTestCluster(t, 3)
	t0 := f.trust
	clone, err := newS2CTrust(s2cBootstrap{Genesis: f.genesis, Members: f.members, Origins: f.origins, Bounds: s2cTestBounds()})
	if err != nil || clone.scope != t0.scope || clone.memberSet != t0.memberSet || clone.majority() != 2 {
		t.Fatal("deterministic trust", err)
	}
	// Caller-owned bootstrap slices/state never remain shared with trust.
	f.members[0].PublicKey[0] ^= 1
	f.origins[0].Incarnation[0] ^= 1
	f.genesis.state.projection.lineage[testIdentity()]++
	if t0.members[0].PublicKey == f.members[0].PublicKey || t0.origins[0].Incarnation == f.origins[0].Incarnation || t0.genesis.state.projection.lineage[testIdentity()] == f.genesis.state.projection.lineage[testIdentity()] {
		t.Fatal("mutable bootstrap alias")
	}
	if _, ok := t0.member(999); ok {
		t.Fatal("unknown member")
	}
	if _, ok := t0.origin(999); ok {
		t.Fatal("unknown origin")
	}
}

func TestS2CTrustRejectsInvalidBootstrap(t *testing.T) {
	cases := map[string]func(*s2cBootstrap){
		"nil genesis":          func(b *s2cBootstrap) { b.Genesis = nil },
		"nil snapshot":         func(b *s2cBootstrap) { b.Genesis.state.projection.snapshot = nil },
		"changed set":          func(b *s2cBootstrap) { b.Members = b.Members[:1] },
		"changed original set": func(b *s2cBootstrap) { b.Members = b.Members[:2] },
		"duplicate id":         func(b *s2cBootstrap) { b.Members[1].ID = b.Members[0].ID },
		"duplicate key":        func(b *s2cBootstrap) { b.Members[1].PublicKey = b.Members[0].PublicKey },
		"unsorted":             func(b *s2cBootstrap) { b.Members[0], b.Members[1] = b.Members[1], b.Members[0] },
		"no proposer": func(b *s2cBootstrap) {
			for i := range b.Members {
				b.Members[i].Proposer = false
			}
		},
		"unknown owner":        func(b *s2cBootstrap) { b.Origins[0].Member = 999 },
		"duplicate origin":     func(b *s2cBootstrap) { b.Origins[1].ID = b.Origins[0].ID },
		"duplicate origin key": func(b *s2cBootstrap) { b.Origins[1].PublicKey = b.Origins[0].PublicKey },
		"missing incarnation":  func(b *s2cBootstrap) { b.Origins[0].Incarnation = [16]byte{} },
		"invalid profile":      func(b *s2cBootstrap) { b.Origins[0].Profile.Version++ },
		"missing origins":      func(b *s2cBootstrap) { b.Origins = nil },
		"membership mismatch":  func(b *s2cBootstrap) { b.Genesis.state.membership[0] ^= 1 },
		"prefix mismatch":      func(b *s2cBootstrap) { b.Genesis.state.prefix[0] ^= 1 },
		"full H ceiling":       func(b *s2cBootstrap) { b.Bounds.HistoricalBytes = s2cMaxHistoricalBytes + 1 },
		"zero metadata":        func(b *s2cBootstrap) { b.Bounds.HeaderBytes = 0 },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			f := s2cTestCluster(t, 3)
			b := s2cBootstrap{Genesis: f.genesis, Members: f.members, Origins: f.origins, Bounds: s2cTestBounds()}
			edit(&b)
			if _, err := newS2CTrust(b); err == nil {
				t.Fatal("invalid bootstrap accepted")
			}
		})
	}
	for _, n := range []int{1, 2, 3, 4, 5, 30, 31} {
		f := s2cTestCluster(t, n)
		if f.trust.majority() != n/2+1 {
			t.Fatal("majority")
		}
	}
}

func TestS2CTrustNoncyclicScopeBinding(t *testing.T) {
	f := s2cTestCluster(t, 3)
	b := s2cBootstrap{Genesis: f.genesis, Members: f.members, Origins: f.origins, Bounds: s2cTestBounds()}
	b.Bounds.HistoricalBytes--
	other, err := newS2CTrust(b)
	if err != nil || other.scope == f.trust.scope || other.originDigests[1] != f.trust.originDigests[1] {
		t.Fatal("common bounds/origin independence", err)
	}
	b.Bounds = s2cTestBounds()
	b.Origins[0].Incarnation[0]++
	other, err = newS2CTrust(b)
	if err != nil || other.scope == f.trust.scope || other.originDigests[1] == f.trust.originDigests[1] || other.originDigests[2] != f.trust.originDigests[2] {
		t.Fatal("origin incarnation binding", err)
	}
}

func TestS2CTrustCannotSeedManagedLogPolicy(t *testing.T) {
	fixture := s2cTestCluster(t, 1)
	image := fixture.genesis.state.projection.Image()
	image.LogPolicy = &LogPolicy{Version: LogPolicyVersion, Generation: 1, Level: LogLevelInfo}
	previous := fixture.genesis.state.projection.cut
	projection, err := NewS1Projection(image, DefaultPolicyLimits(), previous.Domain, previous.Cohort, previous.Fences, previous.Generation)
	if err != nil {
		t.Fatal("historical policy should compile", err)
	}
	state, err := NewS1ApplyState(projection, fixture.genesis.state.membership, fixture.genesis.state.configuration.Capacity, S1Retention{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = newS2CTrust(s2cBootstrap{Genesis: &s2TrustedGenesis{state: state, roots: fixture.genesis.roots}, Members: fixture.members, Origins: fixture.origins, Bounds: fixture.trust.bounds})
	if err == nil {
		t.Fatal("native fresh genesis bypassed explicit adoption and all-participant floors")
	}
}
