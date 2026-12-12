package provider

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

func TestDataAuthorGenesisStartupRequiresExplicitNativePair(t *testing.T) {
	certificate := envconfig.DataAuthorGenesisCertificateFile.Key() + "=/proof/certificate"
	roster := envconfig.DataAuthorGenesisRosterFile.Key() + "=/proof/roster"
	oidc, _, _ := generatedPeerIdentityFixture(t, 1)
	oidc.StateMode = "resume"
	for _, tc := range []struct {
		name, mode, custody string
		env                 []string
		peer, allow         bool
		identity            *PeerIdentityConfig
	}{
		{name: "ordinary", allow: true},
		{name: "explicit OFF", mode: "off", custody: "/custody/author", env: []string{certificate, roster}, peer: true, allow: true},
		{name: "pair incomplete", mode: "off", custody: "/custody/author", env: []string{certificate}, peer: true},
		{name: "empty pair", mode: "off", custody: "/custody/author", env: []string{envconfig.DataAuthorGenesisCertificateFile.Key() + "=", envconfig.DataAuthorGenesisRosterFile.Key() + "="}, peer: true},
		{name: "invalid path", mode: "off", custody: "/custody/author", env: []string{certificate, envconfig.DataAuthorGenesisRosterFile.Key() + "=/proof/../roster"}, peer: true},
		{name: "standalone OFF", mode: "off", custody: "/custody/author", env: []string{certificate, roster}},
		{name: "unprovisioned OIDC", mode: "oidc", custody: "/custody/author", env: []string{certificate, roster}, peer: true},
		{name: "provisioned OIDC", identity: &oidc, custody: "/custody/author", env: []string{certificate, roster}, peer: true, allow: true},
		{name: "missing custody", mode: "off", env: []string{certificate, roster}, peer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var peer PeerPlaneConfig
			if tc.peer {
				peer = PeerPlaneConfig{ListenAddress: "127.0.0.1:6381", Identity: PeerIdentityConfig{AuthMode: tc.mode}}
			}
			if tc.identity != nil {
				peer.Identity = *tc.identity
			}
			got, err := readDataAuthorGenesisStartup(envconfig.NewReader(tc.env), peer, tc.custody)
			if (err == nil) != tc.allow || err == nil && (got.certificateFile != "") != (len(tc.env) != 0) {
				t.Fatalf("unexpected startup selection: %+v, %v", got, err)
			}
		})
	}
}

func TestPrepareDataAuthorStartupTransfersOneQualifiedPeer(t *testing.T) {
	for _, tc := range []struct {
		name string
		oidc bool
	}{
		{name: "OFF GraphOnly"},
		{name: "provisioned OIDC Receipt", oidc: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testPrepareDataAuthorStartup(t, tc.oidc) })
	}
}

func testPrepareDataAuthorStartup(t *testing.T, oidc bool) {
	t.Helper()
	ctx := t.Context()
	cfg, roster, operator := generatedPeerIdentityFixture(t, 1)
	if !oidc {
		cfg.AuthMode, cfg.CurrentProfile = "off", ""
		cfg.ExpectedDomain, cfg.ExpectedOperatorKey, cfg.FixedMembers = peerauth.Domain{}, [32]byte{}, nil
		cfg.SecurityGeneration = [16]byte{}
		roster.Domain.AuthMode, roster.Domain.CurrentProfile, roster.Domain.SecurityGeneration = "off", "", [16]byte{}
	}
	signedRoster, err := peerauth.SignManifest(roster, operator)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ManifestFile, signedRoster, 0600); err != nil {
		t.Fatal(err)
	}
	now := cfg.Now()
	peer := PeerPlaneConfig{ListenAddress: "127.0.0.1:6381", Identity: cfg}
	var receipt *mutationreceipt.Config
	receiptConfig := ReceiptConfig{Mode: ReceiptModeGraphOnly}
	if oidc {
		_, cleanup, err := NewConfiguredPeerIdentity(peer)
		if err != nil {
			t.Fatal(err)
		}
		cleanup()
		peer.Identity.StateMode = "resume"
		receiptConfig = ReceiptConfig{Mode: ReceiptModeRestart, Epoch: mutationreceipt.Epoch{1}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
		config := receiptConfig.receiptConfig(now)
		receipt = &config
	}
	workload, err := ReadDataAuthorSigningKey(cfg.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(workload)
	root := t.TempDir()
	graph, journal := filepath.Join(root, "graph"), filepath.Join(root, "custody")
	identity := authorcustody.Identity{Domain: roster.Domain.Digest(), Member: roster.Members[0].ID, Key: [32]byte(workload.Public().(ed25519.PublicKey))}
	identity.Origin, err = backup.InitializeAuthorGraphStore(ctx, graph, tarpstorage.Budgets{}, journal, identity, receipt)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := historycoverage.BindAuthor(roster.Cohort(), roster.Members[0], identity.Origin, identity.Key[:])
	if err != nil {
		t.Fatal(err)
	}
	genesis := dataAuthorGenesisStartup{certificateFile: filepath.Join(root, "genesis.bin"), rosterFile: cfg.ManifestFile}
	if err := genesis.setProfile(receiptConfig); err != nil {
		t.Fatal(err)
	}
	cut, err := historycoverage.EmptyGenesisCut(genesis.format, identity.Origin, genesis.policy)
	if err != nil {
		t.Fatal(err)
	}
	certificate := historycoverage.Certificate{Domain: identity.Domain, Epoch: 1, ActiveRoster: historycoverage.RosterDigest(signedRoster),
		Donor: identity.Member, Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Second).UnixNano(),
		Cut: cut, Authors: []historycoverage.Author{{Binding: binding, FirstSeq: 1}}}
	sign := func(c historycoverage.Certificate) []byte {
		t.Helper()
		message, err := c.DonorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(c.DonorSignature[:], ed25519.Sign(workload, message))
		message, err = c.OperatorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(c.OperatorSignature[:], ed25519.Sign(operator, message))
		raw, err := c.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	write := func(raw []byte) {
		t.Helper()
		if err := os.WriteFile(genesis.certificateFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cache := CacheConfig{authorCustodyFile: journal, authorGenesis: genesis}
	cache.DataDir = graph
	var live *PeerIdentityRuntime
	var opens, closes int
	qualifiedNow := now.Add(2 * time.Second)
	open := func(_ context.Context, cfg PeerPlaneConfig) (*PeerIdentityRuntime, func(), error) {
		opens++
		cfg.Identity.Now = func() time.Time { return qualifiedNow }
		cfg.Identity.Time = func() (peerauth.TimeObservation, error) { return startupTestTime{qualifiedNow}, nil }
		var closePeer func()
		var err error
		live, closePeer, err = NewConfiguredPeerIdentity(cfg)
		if err != nil {
			return nil, nil, err
		}
		return live, func() { closes++; closePeer() }, nil
	}
	start := func() (*PeerIdentityRuntime, func(), error) {
		if oidc {
			return PrepareDataAuthorStartup(ctx, cache, peer, backup.Config{}, open)
		}
		return prepareDataAuthorStartup(ctx, cache, peer, backup.Config{}, open)
	}
	if selected, cleanup, err := PrepareDataAuthorStartup(ctx, CacheConfig{}, peer, backup.Config{}, open); selected != nil || cleanup != nil || err != nil || opens != 0 {
		t.Fatalf("ordinary startup attempted an early handoff: %v", err)
	}
	valid := sign(certificate)
	corrupt := bytes.Clone(valid)
	corrupt[len(corrupt)-1] ^= 1
	write(corrupt)
	if selected, cleanup, err := start(); selected != nil || cleanup != nil || err == nil || opens != 0 {
		t.Fatalf("invalid signed artifact reached workload ownership: %v", err)
	}
	write(valid)
	if oidc {
		if _, _, err := PrepareDataAuthorStartup(ctx, cache, peer, backup.Config{}, nil); !errors.Is(err, errDataAuthorUnbound) {
			t.Fatalf("OIDC handoff accepted no authority owner: %v", err)
		}
		cache.authorGenesis.policy.Epoch[0]++
		if selected, cleanup, err := start(); !errors.Is(err, historycoverage.ErrInvalid) || selected != nil || cleanup != nil || opens != 0 {
			t.Fatalf("another configured Receipt epoch reached workload ownership: %v", err)
		}
		cache.authorGenesis = genesis
	}
	if selected, cleanup, err := start(); selected != nil || cleanup != nil || err == nil || opens != 1 || closes != 1 {
		t.Fatalf("expired live authorization selected genesis: %v", err)
	}
	owner, err := authorcustody.Open(journal, identity)
	if err != nil {
		t.Fatal(err)
	}
	state, err := owner.State()
	if err != nil || state.Phase != authorcustody.Unenrolled {
		t.Fatalf("expired selection changed custody phase: %+v, %v", state, err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	// Membership already exists after the interrupted first-start attempt.
	peer.Identity.StateMode = "resume"
	qualifiedNow = now
	selected, cleanup, err := start()
	if err != nil || selected == nil || selected != live || cleanup == nil || opens != 2 {
		t.Fatalf("first start did not transfer its selected workload owner: %v", err)
	}
	t.Cleanup(cleanup)
	owner, err = authorcustody.Open(journal, identity)
	if err != nil {
		t.Fatal(err)
	}
	state, err = owner.State()
	if err != nil || state.Phase != authorcustody.Active || state.Epoch.Certificate != sha256.Sum256(valid) {
		t.Fatalf("expected certificate was not durably activated: %+v, %v", state, err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if selected, cleanup, err := start(); selected != nil || cleanup != nil || err != nil || opens != 2 {
		t.Fatalf("active retry acquired a second early workload owner: %v", err)
	}
	after, err := os.ReadFile(journal)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("active retry changed the independent journal: %v", err)
	}
	certificate.Ends++
	write(sign(certificate))
	if selected, cleanup, err := start(); selected != nil || cleanup != nil || !errors.Is(err, authorcustody.ErrConflict) || opens != 2 {
		t.Fatalf("active retry accepted another valid artifact: %v", err)
	}
	db, err := graphstore.OpenExisting(ctx, graph, identity.Origin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stored, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil || db.CommittedRevision() != 2 || !bytes.Equal(stored.Certificate, valid) || !bytes.Equal(stored.Roster, signedRoster) {
		t.Fatalf("native selected artifacts changed: %v", err)
	}
}

type startupTestTime struct{ now time.Time }

func (t startupTestTime) Bounds() (time.Time, time.Time) { return t.now, t.now }
func (t startupTestTime) ElapsedSince(prior peerauth.TimeObservation) (time.Duration, error) {
	return t.now.Sub(prior.(startupTestTime).now), nil
}
