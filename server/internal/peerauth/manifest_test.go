package peerauth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestManifestPinsSignatureDomainAndCanonicalShape(t *testing.T) {
	m, key, options, now := membershipFixture(t)
	raw := signFixture(t, m, key)
	decoded, err := decodeManifest(raw, options.Key, options.Domain)
	if err != nil || decoded.Version != 1 || !manifestLive(decoded, *now) {
		t.Fatal("valid membership rejected", err)
	}
	for _, mutate := range []func(*Domain){
		func(d *Domain) { d.Deployment[0]++ },
		func(d *Domain) { d.NamespaceFormat = "" },
		func(d *Domain) { d.AuthMode = "oidc"; d.SecurityGeneration[0] = 1; d.WriterPublicKey[0] = 2 },
		func(d *Domain) { d.TrustDigest[0]++ },
	} {
		d := options.Domain
		mutate(&d)
		if _, err := decodeManifest(raw, options.Key, d); err == nil {
			t.Fatal("incompatible domain accepted")
		}
	}
	wrong, _, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := decodeManifest(raw, wrong, options.Domain); err == nil {
		t.Fatal("wrong operator accepted")
	}
	for _, invalid := range [][]byte{append(bytes.Clone(raw), ' '), bytes.Replace(raw, []byte(`"version":1`), []byte(`"version":2`), 1), bytes.Replace(raw, []byte(`"version":1`), []byte(`"version":1,"version":1`), 1), bytes.Repeat([]byte("x"), MaxManifestBytes+1)} {
		if _, err := decodeManifest(invalid, options.Key, options.Domain); err == nil {
			t.Fatal("tampered or ambiguous manifest accepted")
		}
	}
	if manifestLive(m, m.ExpiresAt.Add(-ClockMargin)) || manifestLive(m, m.IssuedAt.Add(-ClockMargin-time.Second)) {
		t.Fatal("expiry/clock margin ignored")
	}
}

func TestManifestBoundsAndExplicitWorkloadIdentity(t *testing.T) {
	m, key, _, _ := membershipFixture(t)
	for _, mutate := range []func(*Manifest){
		func(m *Manifest) { m.ExpiresAt = m.IssuedAt.Add(MaxMembershipLifetime + time.Second) },
		func(m *Manifest) { m.Members = append(m.Members, m.Members[0]) },
		func(m *Manifest) { m.Members[0].Origin = "http://localhost:6381" },
		func(m *Manifest) { m.Members[0].Origin = "https://localhost:6381/peer" },
		func(m *Manifest) { m.Members[0].Identity = "spiffe://lantern.test/a/../b" },
		func(m *Manifest) { m.Members[0].Identity = "spiffe://lantern.test/node%2Fa" },
		func(m *Manifest) { m.Members[0].Identity = "spiffe://lantern.test/" },
		func(m *Manifest) { m.Members[0].Identity = "spiffe://lantern.test/node/" },
		func(m *Manifest) { m.Members[0].SPKI = [32]byte{} },
		func(m *Manifest) { m.Version = 0 },
		func(m *Manifest) { m.CohortRevision = 0 },
		func(m *Manifest) { m.CohortRevision = ^uint64(0) },
	} {
		candidate := m
		candidate.Members = append([]Member(nil), m.Members...)
		mutate(&candidate)
		if _, err := SignManifest(candidate, key); err == nil {
			t.Fatal("invalid manifest signed")
		}
	}
}

func TestManifestCurrentDomainCannotBorrowLegacyWriter(t *testing.T) {
	_, _, options, _ := membershipFixture(t)
	d := options.Domain
	d.AuthMode = "oidc"
	d.SecurityGeneration = [16]byte{1}
	d.WriterPublicKey = [32]byte{}
	d.CurrentProfile = "current-v2:" + strings.Repeat("ab", 32)
	if !d.valid() {
		t.Fatal("complete current domain refused")
	}
	for _, edit := range []func(*Domain){func(d *Domain) { d.WriterPublicKey[0] = 1 }, func(d *Domain) { d.CurrentProfile = "current-v2:" + strings.Repeat("AB", 32) }, func(d *Domain) { d.CurrentProfile = "current-v2:" + strings.Repeat("00", 32) }, func(d *Domain) { d.AuthMode = "off" }, func(d *Domain) { d.SecurityGeneration = [16]byte{} }} {
		copy := d
		edit(&copy)
		if copy.valid() {
			t.Fatal("mixed or incomplete domain accepted", copy)
		}
	}
}

func TestDataCohortBindsTopologyIndependentlyOfLease(t *testing.T) {
	m, _, _, _ := membershipFixture(t)
	want := m.Cohort()
	m.Version += 10
	m.IssuedAt = m.IssuedAt.Add(10 * time.Second)
	m.ExpiresAt = m.ExpiresAt.Add(time.Minute)
	if got := m.Cohort(); got != want {
		t.Fatalf("lease changes produced a different cohort: %+v != %+v", got, want)
	}
	for _, edit := range []func(*Manifest){
		func(m *Manifest) { m.CohortRevision++ },
		func(m *Manifest) { m.Domain.Deployment[0]++ },
		func(m *Manifest) { m.Members[0].Identity += "-replacement" },
		func(m *Manifest) { m.Members[0].Origin = "https://localhost:6382" },
		func(m *Manifest) { m.Members[0].ID[0]++ },
		func(m *Manifest) { m.Members[0].SPKI[0]++ },
	} {
		changed := m
		changed.Members = append([]Member(nil), m.Members...)
		edit(&changed)
		if changed.Cohort().Digest == want.Digest {
			t.Fatal("changed topology authenticated the previous cohort", changed)
		}
	}
}

func TestResumeRefusesSignedDataCheckpointWithoutCohort(t *testing.T) {
	m, key, options, _ := membershipFixture(t)
	oldPayload, err := json.Marshal(struct {
		Version   uint64    `json:"version"`
		Domain    Domain    `json:"domain"`
		IssuedAt  time.Time `json:"issued_at"`
		ExpiresAt time.Time `json:"expires_at"`
		Members   []Member  `json:"members"`
	}{m.Version, m.Domain, m.IssuedAt, m.ExpiresAt, m.Members})
	if err != nil {
		t.Fatal(err)
	}
	message := append([]byte("lantern.peer.membership.v1\x00"), oldPayload...)
	old, err := json.Marshal(signedManifest{Payload: oldPayload, Signature: ed25519.Sign(key, message)})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCheckpoint(options.Path, old, true); err != nil {
		t.Fatal(err)
	}
	if store, err := ResumeStore(options); store != nil || !errors.Is(err, ErrMembership) {
		if store != nil {
			closeStoreForTest(t, store)
		}
		t.Fatalf("resumed data membership with no durable cohort evidence: %v", err)
	}
	if raw, err := readCheckpoint(options.Path); err != nil || !bytes.Equal(raw, old) {
		t.Fatalf("refused resume changed the original native checkpoint: %v", err)
	}
}
