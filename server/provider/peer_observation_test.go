package provider

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

func TestSignedPeerObservationsRetireAndIgnoreOldEvents(t *testing.T) {
	cfg, manifest, key := generatedPeerIdentityFixture(t, 2)
	// Reuse the certificate fixture in the signed OFF topology where the
	// operator can actually change members without restarting the process.
	cfg.AuthMode, cfg.CurrentProfile = "off", ""
	cfg.ExpectedDomain = peerauth.Domain{}
	cfg.ExpectedOperatorKey = [32]byte{}
	cfg.FixedMembers = nil
	cfg.SecurityGeneration = [16]byte{}
	manifest.Domain.AuthMode, manifest.Domain.CurrentProfile = "off", ""
	manifest.Domain.SecurityGeneration = [16]byte{}
	manifest.Domain.WriterPublicKey = [32]byte{}
	now := cfg.Now()
	cfg.Now = func() time.Time { return now }
	cfg.TimeBounds = func() (time.Time, time.Time, error) { return now, now, nil }
	writeManifest := func() {
		t.Helper()
		raw, err := peerauth.SignManifest(manifest, key)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.ManifestFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest()
	identity, cleanup, err := NewPeerIdentityRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	resolver := NewWorkloadPeerResolver(identity)
	source := resolver.Source.(workloadPeerSource)
	gate := NewReadinessGate(ReadinessConfig{MaxLag: 5}, PeerConfig{}, resolver, NewHealthChecker())
	registry := prometheus.NewRegistry()
	m := metrics.New(registry, metrics.Options{})
	var retired []string
	if err := bindPeerObservations(resolver, gate, m, m, func(peer string) {
		retired = append(retired, peer)
	}); err != nil {
		t.Fatal(err)
	}
	peers, err := source.Resolve(t.Context())
	if err != nil || len(peers) != 1 {
		t.Fatalf("resolved %v: %v", peers, err)
	}
	addr := peers[0]
	allMembers := manifest.Members
	old := source.ObservePeer(addr)
	old("", 0, func() {
		gate.MarkBootstrapped()
		gate.SetSearchConfig(addr, false)
		m.OnSearchConfig(addr, false)
		m.OnPumpConnect(addr)
		m.OnPumpDisconnect(addr, "clean")
		m.OnPumpSnapshotReplayed(addr, 2, 3, time.Second)
	})
	const origin = "01000000000000000000000000000000"
	old(origin, 10, func() { m.OnAntiEntropyBehind(addr, origin, 10) })
	if gate.Ready() {
		t.Fatal("initial mismatch and lag did not block readiness")
	}
	checkSeries := func(want map[string]bool) {
		t.Helper()
		got := make(map[string]bool)
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "peer" && label.GetValue() == addr {
						got[family.GetName()] = true
					}
				}
			}
		}
		for name := range got {
			if !want[name] {
				t.Errorf("unexpected retained series %s for %s", name, addr)
			}
		}
		for name := range want {
			if !got[name] {
				t.Errorf("missing current series %s for %s", name, addr)
			}
		}
	}
	allSeries := map[string]bool{
		"lantern_replication_lag_seq": true, "lantern_anti_entropy_gaps_found_total": true,
		"lantern_replication_dropped_total": true, "lantern_search_config_match": true,
		"lantern_search_config_mismatch_total": true, "lantern_peer_connected": true,
		"lantern_snapshot_replayed_total": true, "lantern_snapshot_vertices": true,
		"lantern_snapshot_edges": true, "lantern_snapshot_duration_seconds": true,
	}
	checkSeries(allSeries)

	manifest.Version++
	writeManifest()
	if err := identity.ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	if gate.Ready() {
		t.Fatal("unchanged renewal lost the current blocking observation")
	}
	if len(retired) != 0 {
		t.Fatalf("unchanged renewal discarded checkpoints: %v", retired)
	}
	checkSeries(allSeries)
	old("", 0, func() { gate.SetSearchConfig(addr, true) })
	const nextOrigin = "02000000000000000000000000000000"
	old(nextOrigin, 0, func() { m.SetReplicationLag(addr, nextOrigin, 0) })
	if !gate.Ready() {
		t.Fatal("original interaction lost its observation scope on unchanged renewal or old lag stuck")
	}
	delete(allSeries, "lantern_anti_entropy_gaps_found_total")
	checkSeries(allSeries)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "origin" && label.GetValue() == origin {
					t.Fatalf("retired Origin survived in %s", family.GetName())
				}
			}
		}
	}

	if err := os.Remove(cfg.ManifestFile); err != nil {
		t.Fatal(err)
	}
	if err := identity.ReloadMembership(); err == nil {
		t.Fatal("missing source was accepted")
	}
	checkSeries(allSeries)
	if err := os.WriteFile(cfg.ManifestFile, []byte("invalid signature"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := identity.ReloadMembership(); !errors.Is(err, peerauth.ErrMembership) {
		t.Fatalf("invalid reload = %v", err)
	}
	if peers, err := source.Resolve(t.Context()); err != nil || len(peers) != 1 {
		t.Fatalf("invalid file replaced previously certified roster: %v, %v", peers, err)
	}
	checkSeries(allSeries)
	old("", 0, func() { gate.SetSearchConfig(addr, false) })
	old(nextOrigin, 10, func() { m.OnAntiEntropyBehind(addr, nextOrigin, 10) })
	if gate.Ready() {
		t.Fatal("current peer problems did not block readiness before signed removal")
	}

	manifest.Version++
	manifest.CohortRevision++
	manifest.Members = nil
	for _, member := range allMembers {
		if member.Identity == cfg.SelfIdentity {
			manifest.Members = []peerauth.Member{member}
		}
	}
	writeManifest()
	if err := identity.ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	if peers, err := source.Resolve(t.Context()); err != nil || len(peers) != 0 {
		t.Fatalf("certified removal = %v, %v", peers, err)
	}
	if !slices.Equal(retired, []string{addr}) {
		t.Fatalf("signed removal retired checkpoints for %v, want [%s]", retired, addr)
	}
	checkSeries(nil)
	if !gate.Ready() {
		t.Fatal("retired member's prior lag or mismatch still blocks the original bootstrap")
	}

	// Resume the old interaction's callbacks after the *same* Member/URL
	// rejoined. Neither in-flight writes nor error cleanup can recreate rows.
	manifest.Version++
	manifest.CohortRevision++
	manifest.Members = allMembers
	writeManifest()
	if err := identity.ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	old(nextOrigin, 99, func() { t.Error("retired lag still admitted") })
	old("", 0, func() { t.Error("retired peer callback still admitted") })
	if !slices.Equal(retired, []string{addr}) {
		t.Fatalf("rejoin unexpectedly retired more checkpoints: %v", retired)
	}
	checkSeries(nil)
	fresh := source.ObservePeer(addr)
	fresh("", 0, func() { m.OnPumpConnect(addr) })
	fresh(nextOrigin, 6, func() { m.OnAntiEntropyBehind(addr, nextOrigin, 6) })
	if gate.Ready() {
		t.Fatal("new admission's lag was ignored")
	}
	checkSeries(map[string]bool{
		"lantern_peer_connected": true, "lantern_replication_lag_seq": true, "lantern_anti_entropy_gaps_found_total": true,
	})
	fresh(nextOrigin, 0, func() { m.SetReplicationLag(addr, nextOrigin, 0) })
	if !gate.Ready() {
		t.Fatal("new admission did not recover")
	}
	workers := NewSecurityWorkers(&SecurityRuntime{mode: "off", peer: identity}, identity, gate, nil)

	// Remove both the local member and the blocking remote member in one
	// accepted update. Dropping the lag must never promote Health.
	fresh(nextOrigin, 6, func() { m.OnAntiEntropyBehind(addr, nextOrigin, 6) })
	if gate.Ready() {
		t.Fatal("local-removal fixture did not begin with a blocking peer")
	}
	var other peerauth.Member
	for _, member := range allMembers {
		if member.Origin == addr {
			other = member
		}
	}
	other.Origin = "https://127.0.0.1:29999"
	other.ID[0] ^= 0x80
	manifest.Version++
	manifest.CohortRevision++
	manifest.Members = []peerauth.Member{other}
	writeManifest()
	if err := identity.ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Resolve(t.Context()); !errors.Is(err, peerauth.ErrMembership) || gate.Ready() {
		t.Fatalf("local removal promoted Health before the readiness worker: %v", err)
	}
	checkSeries(nil)

	manifest.Version++
	manifest.CohortRevision++
	manifest.Members = allMembers
	writeManifest()
	if err := identity.ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	if gate.Ready() {
		t.Fatal("observer reauthorized serving after signed rejoin")
	}
	workers.updateReadiness(t.Context())
	if !gate.Ready() {
		t.Fatal("normal authority worker did not reauthorize signed rejoin")
	}
	now = manifest.ExpiresAt
	workers.updateReadiness(t.Context())
	if _, err := source.Resolve(t.Context()); !errors.Is(err, peerauth.ErrMembership) || gate.Ready() {
		t.Fatalf("expired membership proof preserved readiness or resolved successfully: %v", err)
	}
}
