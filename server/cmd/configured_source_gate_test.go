//go:build !lantern_test_time

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/decisiontrace"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/provider"
)

// Set by the preparation command, and verified without starting an owner.
var offSourceRevision = "unprepared"

// The exact normal-build child also runs the two stopped preparation commands
// used by its fixture. Final activation belongs exclusively to App startup.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "init-security" {
		if len(os.Args) != 2 || offSourceRevision == "unprepared" || os.Getenv("LANTERN_AUTH_MODE") != "oidc" || !configuredSourceGraphOnly() {
			_, _ = fmt.Fprintln(os.Stderr, "configured-source initialization requires prepared OIDC GraphOnly inputs")
			os.Exit(2)
		}
		if !initializeOIDCGraphOnlyConfiguredSource() {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "data-author" {
		if len(os.Args) < 3 || os.Args[2] != "init" && os.Args[2] != "propose-genesis" {
			_, _ = fmt.Fprintln(os.Stderr, "configured-source binary allows only stopped author preparation")
			os.Exit(2)
		}
		if err := runMain(); err != nil {
			decisiontrace.WriteStartupFailure(os.Stderr, err)
			_, _ = fmt.Fprintln(os.Stderr, "configured-source author preparation failed", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func configuredSourceGraphOnly() bool {
	mode := os.Getenv("LANTERN_RECEIPT_MODE")
	return mode == "" || mode == string(provider.ReceiptModeGraphOnly)
}

func initializeOIDCGraphOnlyConfiguredSource() bool {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, deadline := context.WithTimeout(ctx, time.Minute)
	defer deadline()
	config, err := provider.LoadSecurityConfig(commandenv.Capture())
	var counts decisiontrace.AcquisitionCounts
	if err == nil {
		counts, err = provider.InitializeSecurity(ctx, config)
	}
	if err != nil {
		decisiontrace.WriteStartupFailure(os.Stderr, err)
	}
	proof := map[string]any{"mode": "oidc", "node": config.Node, "revision": offSourceRevision,
		"pid": os.Getpid(), "ok": err == nil, "counters": offSourceCounterFields(counts)}
	raw, encodeErr := json.Marshal(proof)
	if encodeErr != nil {
		return false
	}
	_, writeErr := fmt.Fprintln(os.Stdout, "oidc_graph_only_init "+string(raw))
	return err == nil && writeErr == nil
}

// TestOFFConfiguredSourceChild is a dedicated normal-build App child, never a
// public server entry or a configurable time factory. Its parent owns the pipes,
// three-child allocation, readiness, wire checks, cancellation and final wait.
func TestOFFConfiguredSourceChild(t *testing.T) {
	nonce := os.Getenv("OFF_SOURCE_CHILD_NONCE")
	identityOnly := os.Getenv("OFF_SOURCE_CHILD_IDENTITY") == "1"
	runConfiguredSourceChild(t, "off", "off_source ", nonce, identityOnly, 110*time.Second, 115*time.Second)
}

func TestOIDCGraphOnlyConfiguredSourceChild(t *testing.T) {
	nonce := os.Getenv("OIDC_GRAPH_ONLY_SOURCE_CHILD_NONCE")
	identityOnly := os.Getenv("OIDC_GRAPH_ONLY_SOURCE_CHILD_IDENTITY") == "1"
	runConfiguredSourceChild(t, "oidc", "oidc_graph_only_source ", nonce, identityOnly, 170*time.Second, 176*time.Second)
}

func runConfiguredSourceChild(t *testing.T, mode, prefix, nonce string, identityOnly bool, stopAfter, exitAfter time.Duration) {
	t.Helper()
	if nonce == "" {
		t.Skip("explicit bounded configured source supervisor only")
	}
	if !listenerlaunch.ValidNonce(nonce) {
		t.Fatal("invalid source child nonce")
	}
	started := time.Now()
	emit := func(event string, fields map[string]any) {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["event"], fields["nonce"], fields["pid"] = event, nonce, os.Getpid()
		fields["elapsed_ns"] = time.Since(started).Nanoseconds()
		raw, err := json.Marshal(fields)
		if err != nil || len(raw) > listenerlaunch.MaxFrame {
			t.Fatal("invalid source child record")
		}
		if _, err = fmt.Fprintln(os.Stdout, prefix+string(raw)); err != nil {
			t.Fatal("source child output failed")
		}
	}
	if identityOnly {
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(binary)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw)
		info, ok := debug.ReadBuildInfo()
		if !ok {
			t.Fatal("missing build identity")
		}
		emit("identity", map[string]any{"revision": offSourceRevision, "binary_sha256": hex.EncodeToString(digest[:]), "go_version": info.GoVersion, "goos": runtime.GOOS, "goarch": runtime.GOARCH, "normal_build": true})
		return // No listener, App, native sampler or source owner is constructed.
	}
	ctx, cancel := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	watchdog := time.AfterFunc(stopAfter, cancel)
	defer watchdog.Stop()
	hardStop := time.AfterFunc(exitAfter, func() { os.Exit(3) })
	defer hardStop.Stop()
	interrupt := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer interrupt()
	input := bufio.NewReaderSize(os.Stdin, listenerlaunch.MaxFrame)
	request, err := listenerlaunch.Read(input)
	if err != nil || !request.Control("reserve", nonce) || !request.Private {
		t.Fatal("invalid source reservation")
	}
	launch, err := listenerlaunch.Reserve(ctx, true)
	if err != nil {
		t.Fatal("source listener reservation failed")
	}
	defer launch.Close()
	public, peer := launch.Addresses()
	emit("reserved", map[string]any{"public": public, "peer": peer})
	configuration, err := listenerlaunch.Read(input)
	if err != nil || !configuration.Configuration(nonce) {
		t.Fatal("invalid source configuration")
	}
	if _, err := neutralizeInheritedProfileControls(); err != nil {
		t.Fatal("source inherited profile controls unavailable")
	}
	for _, entry := range configuration.Environment {
		key, value, _ := strings.Cut(entry, "=")
		if err := os.Setenv(key, value); err != nil {
			t.Fatal("source environment installation failed")
		}
	}
	if os.Getenv("LANTERN_AUTH_MODE") != mode || offSourceRevision == "unprepared" || mode == "oidc" && !configuredSourceGraphOnly() {
		t.Fatal("source child requires its exact prepared composition")
	}
	app, cleanup, err := initializeAppWithListeners(ctx, launch)
	if err != nil {
		decisiontrace.WriteStartupFailure(os.Stderr, err)
		emit("failure", map[string]any{"stage": "construction", "counters_available": false})
		t.Fatal("configured source App construction failed") // Wire joins partial ownership.
	}
	defer cleanup()
	security, ok := app.security.(*provider.SecurityRuntime)
	identity, peerOK := app.peerIdentity.(*provider.PeerIdentityRuntime)
	if !ok || !peerOK || security.Mode() != mode || launch.Adopted() != nil {
		t.Fatal("source App ownership/adoption mismatch")
	}
	// Normal serving reloads the independently selected certificate. The parent
	// compares its actual digests with the signed empty genesis it supplied.
	genesis := app.runtime.LiveSnapshotCoverage()
	if genesis == nil || genesis.Epoch() != 1 || len(genesis.Anchor().Authors) != 3 {
		t.Fatal("source App did not adopt the explicitly prepared D4 genesis")
	}
	certificate, roster := genesis.Digest(), genesis.ActiveRosterDigest()
	selected, err := dataruntime.ReadAuthorCoverageSelection(ctx, app.runtime.GraphStore())
	if err != nil || sha256.Sum256(selected.Certificate) != certificate || historycoverage.RosterDigest(selected.Roster) != roster {
		t.Fatal("source App authority differs from its native selected certificate and roster", err)
	}
	format, formatName := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, "graph-only"
	var expectedReceipt historycoverage.ReceiptEpochPolicy
	var publicClient *http.Client
	var publicOrigin string
	switch receipt := app.cfg.Receipts; receipt.Mode {
	case provider.ReceiptModeGraphOnly:
	case provider.ReceiptModeRestart:
		if mode == "oidc" {
			t.Fatal("OIDC source child requires the GraphOnly runtime")
		}
		format, formatName = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, "receipt"
		policy, err := mutationreceipt.New(mutationreceipt.Config{Epoch: receipt.Epoch, Retention: receipt.Retention,
			MaxEntries: receipt.MaxEntries, MaxBytes: uint64(receipt.MaxBytes)})
		if err != nil {
			t.Fatal("source App configured Receipt policy", err)
		}
		expectedReceipt = historycoverage.ReceiptEpochPolicy{Epoch: receipt.Epoch, Fingerprint: policy.PolicyFingerprint()}
		publicClient, publicOrigin, err = offSourcePublicClient(public, app.cfg.PeerPlane.Identity.CAFile)
		if err != nil {
			t.Fatal("source public TLS probe setup", err)
		}
		defer publicClient.CloseIdleConnections()
	default:
		t.Fatal("source child requires the explicitly initialized data profile")
	}
	cut, err := historycoverage.EmptyGenesisCut(format, genesis.Cut().HLC.NodeID, expectedReceipt)
	if err != nil || cut != genesis.Cut() {
		t.Fatal("source signed genesis does not bind the configured data profile", err)
	}
	adopted := map[string]any{"mode": security.Mode(), "revision": offSourceRevision, "goos": runtime.GOOS, "goarch": runtime.GOARCH, "initializers": 1,
		"author_genesis_certificate_sha256": hex.EncodeToString(certificate[:]), "author_genesis_roster_sha256": hex.EncodeToString(roster[:])}
	if mode == "oidc" {
		origin := app.runtime.GraphStore().NodeID()
		author, found := genesis.Origin(origin)
		workload := app.cfg.PeerPlane.Identity
		var enrolled bool
		for _, member := range workload.FixedMembers {
			if member.Identity == workload.SelfIdentity && member.ID == author.Binding.Member {
				enrolled = true
				break
			}
		}
		if !found || !enrolled || genesis.Anchor().Domain != workload.ExpectedDomain.Digest() || app.cfg.Security.Node == "" {
			t.Fatal("source App did not select its signed OIDC GraphOnly Origin")
		}
		adopted["origin"], adopted["node"] = hex.EncodeToString(origin[:]), app.cfg.Security.Node
	}
	var priorClock int64
	var localOrigin hlc.NodeID
	capture := func(ctx context.Context, fields map[string]any) error {
		if mode == "oidc" {
			origin := app.runtime.GraphStore().NodeID()
			selected, err := dataruntime.ReadAuthorCoverageSelection(ctx, app.runtime.GraphStore())
			if err != nil || hex.EncodeToString(origin[:]) != adopted["origin"] || sha256.Sum256(selected.Certificate) != certificate ||
				historycoverage.RosterDigest(selected.Roster) != roster {
				return fmt.Errorf("source App no longer owns the selected GraphOnly cut")
			}
			fields["origin"] = adopted["origin"]
			return nil
		}
		if publicClient == nil {
			return nil
		}
		evidence, err := offSourcePhysicalReceipt(ctx, app.runtime.GraphStore(), genesis, expectedReceipt)
		if err != nil {
			return err
		}
		if evidence.clock < priorClock || localOrigin != (hlc.NodeID{}) && evidence.origin != localOrigin {
			return fmt.Errorf("source Receipt Origin or clock regressed")
		}
		priorClock, localOrigin = evidence.clock, evidence.origin
		fields["origin"] = hex.EncodeToString(evidence.origin[:])
		fields["receipt_epoch"] = hex.EncodeToString(evidence.profile.Epoch[:])
		fields["receipt_policy_sha256"] = hex.EncodeToString(evidence.profile.Fingerprint[:])
		fields["receipt_high_water_millis"] = evidence.clock
		fields["physical_same_pin"] = true
		fields["native_generation"], fields["native_revision"] = evidence.generation, evidence.revision
		fields["author_genesis_certificate_sha256"], fields["author_genesis_roster_sha256"] = adopted["author_genesis_certificate_sha256"], adopted["author_genesis_roster_sha256"]
		return nil
	}
	if err := capture(ctx, adopted); err != nil {
		t.Fatal("source App physical adoption evidence", err)
	}
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	joined := false
	var runErr error
	join := func() {
		if !joined {
			cancel()
			runErr = <-done
			joined = true
		}
	}
	defer join()
	emit("adopted", adopted)
	stopped := false
	for !stopped {
		command, readErr := listenerlaunch.Read(input)
		if readErr != nil {
			join()
			t.Fatal("source parent ended without stop")
		}
		switch {
		case command.Control("probe", nonce):
			probeCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			origins, probeErr := offSourcePrivateProbe(probeCtx, identity, format)
			fields := map[string]any{}
			if probeErr == nil {
				var remote []string
				for _, origin := range origins {
					if _, found := genesis.Origin(origin); !found || origin == app.runtime.GraphStore().NodeID() {
						probeErr = fmt.Errorf("private PeerStatus did not report a distinct signed remote Graph Origin")
						break
					}
					remote = append(remote, hex.EncodeToString(origin[:]))
				}
				fields["peer_origins"], fields["required_snapshot_format"] = remote, formatName
			}
			if probeErr == nil && publicClient != nil {
				probeErr = offSourcePublicReceiptProbe(probeCtx, publicClient, publicOrigin)
				if probeErr == nil {
					fields["public_receipt_capability_disabled"] = true
					probeErr = capture(probeCtx, fields)
				}
			} else if probeErr == nil && mode == "oidc" {
				probeErr = capture(probeCtx, fields)
			}
			stop()
			fields["ok"] = probeErr == nil
			if probeErr != nil {
				fields["error"] = probeErr.Error()
			}
			emit("probe", fields)
		case command.Control("stop", nonce):
			stopped = true
		default:
			join()
			t.Fatal("invalid source child command")
		}
	}
	emit("stop_requested", nil)
	terminal := map[string]any{}
	terminalErr := capture(ctx, terminal)
	join() // App joins workers, then peer/time, security and data.
	emit("app_returned", map[string]any{"ok": runErr == nil})
	cleanup() // Preserve the production idempotent Wire listener cleanup too.
	emit("cleanup_returned", nil)
	first, second := security.TimeAcquisitionCounts(), security.TimeAcquisitionCounts()
	terminal["mode"], terminal["counters"], terminal["repeat"] = security.Mode(), offSourceCounterFields(first), offSourceCounterFields(second)
	terminal["closed_refused"], terminal["app_ok"] = identity.CheckWorkload(context.Background()) != nil, runErr == nil
	emit("final", terminal)
	if runErr != nil {
		t.Fatal("configured source App shutdown failed")
	}
	if terminalErr != nil {
		t.Fatal("source App terminal physical adoption evidence", terminalErr)
	}
}

type offSourceReceiptEvidence struct {
	origin               hlc.NodeID
	profile              historycoverage.ReceiptEpochPolicy
	clock                int64
	generation, revision uint64
}

func offSourcePhysicalReceipt(ctx context.Context, db *graphstore.DB, coverage *historycoverage.Verified,
	expected historycoverage.ReceiptEpochPolicy,
) (offSourceReceiptEvidence, error) {
	var evidence offSourceReceiptEvidence
	if db == nil {
		return evidence, fmt.Errorf("source Receipt App did not own a GraphStore")
	}
	err := db.WithReadView(func(view *graphstore.ReadView) error {
		witness, err := dataruntime.ReadTarpBackupWitness(ctx, db.NodeID(), view.Generation, view.Snapshot, keyspace.Version)
		if err != nil {
			return err
		}
		profile := historycoverage.ReceiptEpochPolicy{Epoch: witness.ReceiptEpoch, Fingerprint: witness.ReceiptPolicy}
		author, found := coverage.Origin(witness.NodeID)
		identity := authorcustody.Identity{Domain: coverage.Anchor().Domain, Member: author.Binding.Member,
			Origin: author.Binding.Origin, Key: author.Binding.Key}
		if !found || witness.NodeBinding != identity.Digest() || witness.NodeID == (hlc.NodeID{}) ||
			witness.Generation != view.Generation || view.Revision == 0 || profile != expected ||
			witness.ReceiptGeneration == ([16]byte{}) || witness.ReceiptHighWaterMillis <= 0 ||
			witness.ReceiptCount != 0 || witness.ReceiptRetiredCount != 0 {
			return fmt.Errorf("physical App cut does not bind the signed Graph Origin and configured Receipt profile")
		}
		evidence = offSourceReceiptEvidence{origin: witness.NodeID, profile: profile, clock: witness.ReceiptHighWaterMillis,
			generation: view.Generation, revision: view.Revision}
		return nil
	})
	return evidence, err
}

func offSourcePublicClient(address, caFile string) (*http.Client, string, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, "", err
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, "", err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, "", fmt.Errorf("invalid source fixture CA")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots}}
	return &http.Client{Transport: transport}, "https://" + net.JoinHostPort("localhost", port), nil
}

func offSourceCounterFields(c decisiontrace.AcquisitionCounts) map[string]any {
	return map[string]any{"attempts": c.Attempts, "writes": c.Writes, "installations": c.Installations, "in_flight": c.InFlight, "failed": c.Failed, "denied": c.Denied}
}
