package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/replication"
	"google.golang.org/protobuf/proto"
)

const (
	enrolledOriginChild    = "enrolled-origin-lifecycle"
	enrolledOriginSeedPath = "/test-seed-native-original/"
	enrolledOriginKey      = "one-vertex"
	enrolledOriginRelayCap = 8
	enrolledOriginSpool    = 8 << 20
	enrolledOriginVolume   = 128 << 20
	enrolledOriginFrame    = 1 << 20
)

var enrolledOriginStorage = tarpstorage.Budgets{BTreeMemoryBytes: 4 << 20, ValueCacheBytes: 40 << 20}

type enrolledOriginPeerEvidence struct {
	Identity    authorcustody.Identity
	Member      peerauth.Member
	Domain      peerauth.Domain
	Operator    ed25519.PublicKey
	Windows     []peerauth.CertificateWindow
	Certificate [][]byte
	Key         ed25519.PrivateKey
}

type enrolledOriginEvidence struct {
	SeedPID            int
	Peers              [2]enrolledOriginPeerEvidence
	CA                 []byte
	Rows, DonorRelay   uint64
	Frontier, Root     [32]byte
	DonorCut, PriorCut authorcustody.Cut
	LastSignedFrame    []byte
}

// One fixed 128-author certificate supplies both legal same-epoch cells.
// Only two workloads serve. The seed uses real signed Originals and admitted
// TLS response bodies. Restart and Snapshot read only native durable rows.
func TestEnrolledFixedBudgetOriginLifecycle(t *testing.T) {
	if n := len(os.Args); n >= 5 && os.Args[n-4] == enrolledOriginChild {
		phase, directory, countText := os.Args[n-3], os.Args[n-2], os.Args[n-1]
		count, err := strconv.Atoi(countText)
		if err != nil || !filepath.IsAbs(directory) || count != 16 && count != historycoverage.MaxAuthors {
			t.Fatal("invalid enrolled Origin lifecycle child")
		}
		switch phase {
		case "seed":
			seedEnrolledOriginLifecycle(t, directory, count)
		case "measure":
			measureEnrolledOriginLifecycle(t, directory, count)
		default:
			t.Fatal("invalid enrolled Origin lifecycle phase")
		}
		return
	}
	if os.Getenv("LANTERN_TEST_LIFECYCLE_SCALE") != "1" {
		t.Skip("set LANTERN_TEST_LIFECYCLE_SCALE=1 for separate-process measurements")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{16, historycoverage.MaxAuthors} {
		t.Run(fmt.Sprintf("origin-%d", count), func(t *testing.T) {
			directory, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, phase := range []string{"seed", "measure"} {
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestEnrolledFixedBudgetOriginLifecycle$", "-test.v", "-test.timeout=3m", "--",
					enrolledOriginChild, phase, directory, strconv.Itoa(count))
				cmd.Env = append(os.Environ(), "GOMAXPROCS=2", "GOMEMLIMIT=160MiB", "GOGC=100")
				output, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v\n%s", phase, err, output)
				}
				t.Logf("%s PID %d:\n%s", phase, cmd.ProcessState.Pid(), output)
			}
		})
	}
}

func putEnrolledOriginVertex(t *testing.T, ctx context.Context, p *enrolledGraphPeer) {
	t.Helper()
	_, err := p.runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: enrolledOriginKey, Value: &pb.Vertex_Int64{Int64: 7},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func seedEnrolledOriginLifecycle(t *testing.T, directory string, count int) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var frames atomic.Pointer[[][]byte]
	seedRoute := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, enrolledOriginSeedPath))
		data := frames.Load()
		if r.Method != http.MethodGet || err != nil || data == nil || index < 0 || index >= len(*data) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write((*data)[index])
	})
	const extra = historycoverage.MaxAuthors - 2
	prior, donor, coverage := startEnrolledGraphCohortConfigured(t, ctx, nil, enrolledGraphFixtureOptions{
		Directory: directory, AdditionalAuthors: extra, GraphBudgets: enrolledOriginStorage, VolumeBytes: enrolledOriginVolume, Seed: seedRoute,
	})
	putEnrolledOriginVertex(t, ctx, prior)
	applyEnrolledOriginSeed(t, ctx, donor, prior, readEnrolledGraphOriginal(t, ctx, donor, prior, 1, false))
	putEnrolledOriginVertex(t, ctx, donor)
	base := readEnrolledGraphOriginal(t, ctx, prior, donor, 2, false)
	_, cohort, low, high, err := prior.store.CheckLocalTimeBounds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payloads := make([][]byte, extra)
	for i := range payloads {
		slot, seq := i, uint64(1)
		if i >= count-2 {
			slot, seq = 0, uint64(i-(count-2)+2)
		}
		author := prior.fixtureRosterKeys[slot]
		m := proto.CloneOf(base)
		m.D4OriginalProof = nil
		m.Origin, m.Seq = author.origin[:], seq
		m.Hlc.NodeId = author.origin[:]
		m.Hlc.WallNs += int64(i + 1)
		if err := dataruntime.SignEnrolledLifecycleOriginal(m, author.key, coverage, cohort, low, high); err != nil {
			t.Fatalf("sign Origin %d/%d: %v", slot, seq, err)
		}
		payloads[i], err = proto.Marshal(m)
		if err != nil || len(payloads[i]) > enrolledOriginFrame {
			t.Fatalf("encode Origin %d: %v", slot, err)
		}
	}
	frames.Store(&payloads)
	for i := range payloads {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, prior.member.Origin+enrolledOriginSeedPath+strconv.Itoa(i), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := donor.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		admission, admitted := peerauth.ResponseAdmission(response)
		raw, err := io.ReadAll(io.LimitReader(response.Body, enrolledOriginFrame+1))
		closeErr := response.Body.Close()
		body := new(pb.Mutation)
		if !admitted || admission.Member() != prior.member || response.StatusCode != http.StatusOK || err != nil || closeErr != nil ||
			!bytes.Equal(raw, payloads[i]) || proto.Unmarshal(raw, body) != nil {
			t.Fatalf("fixture did not carry one exact signed Original over TLS: index=%d, read=%v, close=%v", i, err, closeErr)
		}
		if err := donor.runtime.Executor().ApplyMutation(peerauth.WithResponseAdmission(ctx, admission), body); err != nil {
			t.Fatalf("native receiver rejected signed Origin %d: %v", i, err)
		}
	}
	for range enrolledOriginRelayCap {
		putEnrolledOriginVertex(t, ctx, donor)
	}
	donorCut := enrolledOriginCut(t, ctx, donor)
	priorCut := enrolledOriginCut(t, ctx, prior)
	rows, frontier := readEnrolledOriginFrontier(t, ctx, donor, count, prior.identity.Origin, donor.identity.Origin)
	last := readEnrolledGraphOriginal(t, ctx, prior, donor, donorCut.LocalSeq, false)
	lastBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(last)
	if err != nil || donorCut.LocalSeq != extra+2+enrolledOriginRelayCap || donorCut.Origin.LastSeq != 1+enrolledOriginRelayCap ||
		priorCut.Origin.LastSeq != 1 || priorCut.Original == ([32]byte{}) || len(coverage.Anchor().Authors) != historycoverage.MaxAuthors {
		t.Fatalf("seed did not isolate legal Origin cardinality: %+v/%+v: %v", donorCut, priorCut, err)
	}
	var evidence enrolledOriginEvidence
	evidence.SeedPID, evidence.CA = os.Getpid(), prior.fixtureCA
	evidence.Rows, evidence.Frontier, evidence.DonorRelay = rows, frontier, donorCut.LocalSeq
	evidence.DonorCut, evidence.PriorCut, evidence.LastSignedFrame = donorCut, priorCut, lastBytes
	if err := donor.db.WithReadView(func(view *graphstore.ReadView) error {
		witness, err := donor.runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		evidence.Root = witness.OriginRoot
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for i, peer := range []*enrolledGraphPeer{prior, donor} {
		evidence.Peers[i] = enrolledOriginPeerEvidence{Identity: peer.identity, Member: peer.member, Domain: peer.storeOptions.Domain,
			Operator: peer.storeOptions.Key, Windows: peer.storeOptions.SelfCertificates, Certificate: peer.workload.Certificate, Key: peer.key}
		peer.listener.Close()
		if err := peer.runtime.Close(); err != nil {
			t.Fatal(err)
		}
		if err := peer.store.Close(); err != nil {
			t.Fatal(err)
		}
		peer.runtime, peer.store, peer.db, peer.custody = nil, nil, nil, nil
	}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "origin-oracle.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func applyEnrolledOriginSeed(t *testing.T, ctx context.Context, receiver, author *enrolledGraphPeer, expected *pb.Mutation) {
	t.Helper()
	applied := make(chan error, 1)
	stop := startEnrolledGraphPump(t, ctx, author, receiver, &enrolledGraphApply{
		Executor: receiver.runtime.Executor(), apply: func(ctx context.Context, wire *pb.Mutation) error {
			if !proto.Equal(wire, expected) {
				return fmt.Errorf("fixture local Original differs from the native stream")
			}
			err := receiver.runtime.Executor().ApplyMutation(ctx, wire)
			applied <- err
			return err
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1)
	defer stop()
	select {
	case err := <-applied:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("fixture local Original was not applied")
	}
}

func enrolledOriginCut(t *testing.T, ctx context.Context, peer *enrolledGraphPeer) (cut authorcustody.Cut) {
	t.Helper()
	if err := peer.db.WithReadView(func(view *graphstore.ReadView) error {
		var err error
		cut, err = dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return cut
}

func readEnrolledOriginFrontier(t *testing.T, ctx context.Context, peer *enrolledGraphPeer, count int, prior, donor hlc.NodeID) (uint64, [32]byte) {
	t.Helper()
	frontier, err := peer.runtime.Executor().CaptureSubscribeResumeFrontier(ctx, enrolledOriginSpool)
	if err != nil {
		t.Fatal(err)
	}
	defer frontier.Close()
	rows, fingerprint := frontier.Witness()
	if rows != uint64(count) || fingerprint == ([32]byte{}) {
		t.Fatalf("wrong exact Origin cardinality: %d, want %d", rows, count)
	}
	for step := range historycoverage.MaxAuthors - 2 {
		origin := hlc.NodeID{0xfe, byte(step + 3)}
		want := uint64(1)
		if step == 0 {
			want += uint64(historycoverage.MaxAuthors - count)
		}
		point, found, err := frontier.Point(ctx, origin)
		if err != nil || found != (step < count-2) || found && point.LastSeq != want {
			t.Fatalf("unexpected present/absent Origin %x: %+v, %v, %v", origin, point, found, err)
		}
	}
	for id, seq := range map[hlc.NodeID]uint64{prior: 1, donor: 1 + enrolledOriginRelayCap} {
		point, found, err := frontier.Point(ctx, id)
		if err != nil || !found || point.LastSeq != seq {
			t.Fatalf("fixed Origin frontier %x: %+v, %v, %v", id, point, found, err)
		}
	}
	return rows, fingerprint
}

func openEnrolledOriginPeer(t *testing.T, ctx context.Context, directory string, index int, proof enrolledOriginPeerEvidence, roots *x509.CertPool) *enrolledGraphPeer {
	t.Helper()
	return openEnrolledLifecyclePeer(t, ctx, directory, index, proof, roots, nil, time.Now())
}

func openEnrolledLifecyclePeer(t *testing.T, ctx context.Context, directory string, index int, proof enrolledOriginPeerEvidence, roots *x509.CertPool, receipt *mutationreceipt.Config, receiptStartupTime time.Time) *enrolledGraphPeer {
	t.Helper()
	address, err := url.Parse(proof.Member.Origin)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			_ = listener.Close()
		}
	}()
	p := &enrolledGraphPeer{identity: proof.Identity, member: proof.Member, key: proof.Key,
		listener: &httptest.Server{Listener: listener, Config: &http.Server{}}}
	p.graphPath = filepath.Join(directory, fmt.Sprintf("graph-%d", index))
	p.custodyPath = filepath.Join(directory, fmt.Sprintf("author-%d", index))
	p.storeOptions = peerauth.StoreOptions{Path: filepath.Join(directory, fmt.Sprintf("lease-%d", index)), Domain: proof.Domain,
		Key: proof.Operator, Self: proof.Member, SelfCertificates: proof.Windows, Now: time.Now}
	p.db, err = graphstore.OpenExistingWithBudgets(ctx, p.graphPath, p.identity.Origin, enrolledOriginStorage)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.db.SetVolumeBudget(scratch.NewVolumeBudget(enrolledOriginVolume)); err != nil {
		t.Fatal(err)
	}
	p.custody, err = authorcustody.Open(p.custodyPath, p.identity)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := dataruntime.ReadAuthorCoverageSelection(ctx, p.db)
	if err != nil {
		t.Fatal(err)
	}
	state, err := p.custody.State()
	if err != nil || state.Phase != authorcustody.Active {
		t.Fatalf("cold Origin peer could not verify fixed active custody: %v", err)
	}
	verified, err := historycoverage.RestoreSelected(selected.Certificate, proof.Domain, proof.Operator, selected.Roster,
		historycoverage.Selection{Epoch: state.Epoch.Number, Certificate: state.Epoch.Certificate, ActiveRoster: state.Epoch.Roster})
	if err != nil || len(verified.Anchor().Authors) != historycoverage.MaxAuthors {
		t.Fatalf("wrong signed roster on reopen: %v", err)
	}
	p.store, err = peerauth.ResumeStore(p.storeOptions)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(proof.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	p.workload = tls.Certificate{Certificate: proof.Certificate, PrivateKey: proof.Key, Leaf: leaf}
	p.startAt(t, ctx, verified, roots, receipt, receiptStartupTime)
	return p
}

func closeEnrolledOriginPeer(t *testing.T, p *enrolledGraphPeer) {
	t.Helper()
	p.runtime.Replication().CloseSnapshotTails()
	p.listener.Close()
	if err := p.runtime.Close(); err != nil {
		t.Error(err)
	}
	if err := p.store.Close(); err != nil {
		t.Error(err)
	}
}

func measureEnrolledOriginLifecycle(t *testing.T, directory string, count int) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var seed enrolledOriginEvidence
	if raw := readPhysicalReceiptCustodyFile(t, filepath.Join(directory, "origin-oracle.json"), 32<<10); json.Unmarshal(raw, &seed) != nil || seed.SeedPID == os.Getpid() || seed.Rows != uint64(count) {
		t.Fatal("invalid independent Origin lifecycle seed")
	}
	root, err := x509.ParseCertificate(seed.CA)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	var donor *enrolledGraphPeer
	emit := func(name string, work func()) {
		t.Helper()
		record, err := json.Marshal(dataruntime.MeasureEnrolledLifecyclePhase(name, work))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("enrolled_origin_lifecycle origins=%d pid=%d %s", count, os.Getpid(), record)
	}
	emit("donor-cold-startup", func() { donor = openEnrolledOriginPeer(t, ctx, directory, 1, seed.Peers[1], roots) })
	defer closeEnrolledOriginPeer(t, donor)
	if cut := enrolledOriginCut(t, ctx, donor); cut != seed.DonorCut {
		t.Fatalf("cold donor changed signed durable cut: %+v", cut)
	}
	if rows, capacity, _ := donor.runtime.MutationLogStats(); rows != enrolledOriginRelayCap || capacity != enrolledOriginRelayCap {
		t.Fatalf("cold donor Relay suffix has %d/%d rows, want fixed %d", rows, capacity, enrolledOriginRelayCap)
	}
	if graph := donor.runtime.GraphCache(); graph.VertexCount() != 1 || graph.EdgeCount() != 0 || donor.runtime.ReceiptsEnabled() {
		t.Fatal("donor did not retain the fixed GraphOnly image of one Vertex and zero Edges")
	}
	prior := openEnrolledOriginPeer(t, ctx, directory, 0, seed.Peers[0], roots)
	defer func() { closeEnrolledOriginPeer(t, prior) }()
	if last := readEnrolledGraphOriginal(t, ctx, prior, donor, seed.DonorRelay, false); last == nil || len(last.GetD4OriginalProof()) != historycoverage.OriginalProofBytes {
		t.Fatal("cold native donor did not deliver a verified signed Relay frame")
	} else if raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(last); err != nil || !bytes.Equal(raw, seed.LastSignedFrame) {
		t.Fatalf("cold signed Relay delivery changed exact bytes: %v", err)
	}
	emit("donor-counted-frontier", func() {
		if _, got := readEnrolledOriginFrontier(t, ctx, donor, count, prior.identity.Origin, donor.identity.Origin); got != seed.Frontier {
			t.Fatal("cold donor changed its counted Resume fingerprint")
		}
	})

	spool := filepath.Join(directory, "snapshot-spool")
	if err := os.Mkdir(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := prior.db.ReadForQuery()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	before, err := graphstore.StateDigest(ctx, old.Generation, old.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	emit("signed-snapshot-pinned-predecessor", func() {
		recoverEnrolledOriginSnapshot(t, ctx, donor, prior, seed, spool)
		if use := prior.db.StorageObservation(); use.GraphRetiredPinnedGenerations != 1 || use.GraphSnapshotGenerationReservations != 1 {
			t.Fatalf("selected Snapshot did not charge its pinned predecessor: %+v", use)
		}
		if pinned, err := graphstore.StateDigest(ctx, old.Generation, old.Snapshot); err != nil || pinned != before {
			t.Fatal("signed recovery changed the exact old query pin")
		}
	})
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	emit("predecessor-retirement", func() {
		if err := prior.db.PrepareSnapshotGeneration(ctx); err != nil || prior.db.StorageObservation().GraphSnapshotGenerationReservations != 0 {
			t.Fatalf("signed recovery did not retire its fixed predecessor: %v", err)
		}
	})
	selected := enrolledOriginCut(t, ctx, prior)
	closeEnrolledOriginPeer(t, prior)
	emit("receiver-cold-startup", func() { prior = openEnrolledOriginPeer(t, ctx, directory, 0, seed.Peers[0], roots) })
	if cut := enrolledOriginCut(t, ctx, prior); cut != selected || cut.Original != seed.PriorCut.Original || cut.Origin != seed.PriorCut.Origin ||
		cut.Receipt != (authorcustody.ReceiptCut{}) || prior.runtime.GraphCache().VertexCount() != 1 || prior.runtime.GraphCache().EdgeCount() != 0 {
		t.Fatalf("reopened receiver changed the selected image or acknowledged local Original: %+v", cut)
	}
	if err := prior.db.WithReadView(func(view *graphstore.ReadView) error {
		got, err := prior.runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || got.OriginRoot != seed.Root || got.OriginCount != seed.Rows {
			return fmt.Errorf("reopened receiver changed the signed Origin proof: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	emit("receiver-counted-frontier", func() {
		if _, got := readEnrolledOriginFrontier(t, ctx, prior, count, prior.identity.Origin, donor.identity.Origin); got != seed.Frontier {
			t.Fatal("cold receiver changed the exact counted Resume fingerprint")
		}
	})
	emit("receiver-steady-point", func() {
		for range 1024 {
			value, err := prior.runtime.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: enrolledOriginKey})
			if err != nil || value.GetVertex().GetInt64() != 7 {
				t.Fatalf("cold receiver does not serve the fixed Graph: %v, %v", value, err)
			}
		}
	})
	t.Logf("ENROLLED_ORIGIN_LIFECYCLE_PASS origins=%d roster=%d sourceRows=0 activeReceipts=0 relaySuffix=%d pinReleased=true",
		count, historycoverage.MaxAuthors, enrolledOriginRelayCap)
}

func recoverEnrolledOriginSnapshot(t *testing.T, ctx context.Context, donor, prior *enrolledGraphPeer, evidence enrolledOriginEvidence, spool string) {
	t.Helper()
	transport, err := replication.NewVerifiedPeerTransportWithMutationLimit(prior.client, func(origin string) bool {
		return origin == donor.member.Origin
	}, enrolledOriginFrame)
	if err != nil {
		t.Fatal(err)
	}
	installer := replication.NewCertifiedGraphOnlySnapshotInstaller(prior.runtime.Executor(), replication.GraphSnapshotSpoolConfig{
		Directory: spool, MaxDiskBytes: enrolledOriginSpool, MaxFrameBytes: enrolledOriginFrame,
	}, prior.db.VolumeBudget())
	bounded, ok := installer.(boundedEnrolledSnapshotInstaller)
	if !ok {
		t.Fatal("native counted Snapshot lacks bounded transport")
	}
	observed := &physicalSpoolInstaller{boundedEnrolledSnapshotInstaller: bounded, attempts: make(chan physicalSpoolAttempt, 1)}
	ready := &enrolledGraphBootstrap{ready: make(chan struct{})}
	pump := replication.NewPump(replication.Config{NodeID: prior.identity.Origin, NamespaceFormat: keyspace.Version,
		Peers: []string{donor.member.Origin}, PeerTransport: transport, Lifecycle: ready, BackoffMin: time.Minute, BackoffMax: time.Minute,
	}, prior.runtime.Executor(), replication.NewPeerSnapshotReceiverWithLiveCoverage(observed, prior.runtime.LiveSnapshotCoverage()))
	run, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- pump.Run(run) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("enrolled Origin Pump did not stop")
		}
	}()
	select {
	case got := <-observed.attempts:
		if got.err != nil || got.coverage != prior.runtime.LiveSnapshotCoverage() || got.cut.Proof == ([32]byte{}) ||
			got.cut.Generation != evidence.DonorCut.Generation || got.cut.Revision != evidence.DonorCut.Revision ||
			got.result.Header.GetCutoffLocalSeq() != evidence.DonorRelay || got.result.Header.GetGraphOriginSection().GetCount() != evidence.Rows {
			t.Fatalf("native wire did not install the exact signed counted Origin cut: %+v, %v", got.cut, got.err)
		}
	case <-ctx.Done():
		t.Fatal("enrolled Origin recovery did not reach the native Snapshot installer")
	}
	select {
	case <-ready.ready:
	case <-ctx.Done():
		t.Fatal("selected Origin Snapshot did not continue its signed reserved tail")
	}
}
