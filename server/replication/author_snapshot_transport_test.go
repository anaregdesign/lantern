//go:build linux || darwin

package replication

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

func TestAuthorSnapshotArtifactFetchBindsOriginalWorkloadAndExactBytes(t *testing.T) {
	ctx := t.Context()
	body := bytes.Repeat([]byte("authored Snapshot artifact"), 6000)
	fixture := newAuthorSnapshotTransportFixture(t, body)
	spool := testGraphSnapshotSpoolConfig(t)
	spool.MaxDiskBytes, spool.MaxFrameBytes = 1<<20, 1<<20
	if publication, err := PrepareAuthorSnapshotArtifactPublication(ctx, fixture.approved, fixture.receiver,
		bytes.NewReader(body), int64(len(body)), spool, nil); publication != nil || !errors.Is(err, ErrAuthorSnapshotArtifactTransport) {
		t.Fatalf("another workload published the donor's artifact: %v", err)
	}
	for _, wrong := range [][]byte{bytes.Repeat([]byte{255}, len(body)), append(bytes.Clone(body), 0)} {
		if publication, err := PrepareAuthorSnapshotArtifactPublication(ctx, fixture.approved, fixture.approved.Donor(),
			bytes.NewReader(wrong), int64(len(body)), spool, nil); publication != nil || !errors.Is(err, ErrAuthorSnapshotArtifactTransport) {
			t.Fatalf("wrong digest or trailing source published: %v", err)
		}
	}
	extent := ((uint64(len(body)) + snapshotScratchBlockBytes - 1) / snapshotScratchBlockBytes) * snapshotScratchBlockBytes
	wantCharge := extent + 2*snapshotScratchMetadataBytes
	volume := scratch.NewVolumeBudget(wantCharge)
	exact := spool
	exact.MaxDiskBytes = uint64(len(body))
	boundary, err := PrepareAuthorSnapshotArtifactPublication(ctx, fixture.approved, fixture.approved.Donor(),
		bytes.NewReader(body), int64(len(body)), exact, volume)
	if err != nil {
		t.Fatalf("exact-capacity artifact was refused: %v", err)
	}
	if err := boundary.Close(); err != nil || volume.Observe().AccountedBytes != 0 {
		t.Fatalf("stopped publication retained volume charge: %v, %d bytes", err, volume.Observe().AccountedBytes)
	}
	publication, err := PrepareAuthorSnapshotArtifactPublication(ctx, fixture.approved, fixture.approved.Donor(),
		bytes.NewReader(body), int64(len(body)), spool, volume)
	if err != nil {
		t.Fatal(err)
	}
	defer publication.Close()
	if got := volume.Observe().AccountedBytes; got != wantCharge {
		t.Fatalf("sealed publication charge = %d, want %d", got, wantCharge)
	}
	fixture.handler.Store(&authorSnapshotTestHandler{publication})
	fetcher, err := NewAuthorSnapshotArtifactFetcher(fixture.transport, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	var borrowed context.Context
	if err := fetcher.Fetch(ctx, fixture.approved, func(admitted context.Context, reader io.Reader) error {
		borrowed = admitted
		if err := CheckAuthorSnapshotArtifactAdmission(admitted); !errors.Is(err, ErrAuthorSnapshotArtifactTransport) {
			t.Fatalf("unread artifact authorized selection: %v", err)
		}
		if err := fetcher.Fetch(ctx, fixture.approved, func(context.Context, io.Reader) error { return nil }); !errors.Is(err, ErrAuthorSnapshotArtifactBusy) {
			t.Fatalf("parallel acquisition entered the existing slot: %v", err)
		}
		got, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("received different artifact: %d bytes, %v", len(got), err)
		}
		if err := CheckAuthorSnapshotArtifactAdmission(peerauth.WithResponseAdmission(admitted, nil)); !errors.Is(err, ErrAuthorSnapshotArtifactTransport) {
			t.Fatalf("artifact without its original response admission authorized selection: %v", err)
		}
		return CheckAuthorSnapshotArtifactAdmission(admitted)
	}); err != nil {
		t.Fatal(err)
	}
	if err := CheckAuthorSnapshotArtifactAdmission(borrowed); !errors.Is(err, ErrAuthorSnapshotArtifactTransport) {
		t.Fatalf("callback retained authority after its response closed: %v", err)
	}
	if err := fetcher.Fetch(ctx, fixture.approved, func(context.Context, io.Reader) error { return nil }); !errors.Is(err, ErrAuthorSnapshotArtifactTransport) {
		t.Fatalf("short consumer authorized selection: %v", err)
	}
	badRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, fixture.approved.Donor().Origin+AuthorSnapshotArtifactProcedure, bytes.NewReader(make([]byte, sha256.Size)))
	if err != nil {
		t.Fatal(err)
	}
	badRequest.Header.Set("Content-Type", authorSnapshotArtifactMediaType)
	response, err := fixture.transport.client.Do(badRequest)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil || response.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown certificate selected an artifact: %d, %v", response.StatusCode, err)
	}

	for _, tc := range []struct {
		name   string
		length int
		body   []byte
		want   error
		called bool
	}{
		{"over limit", len(body) + 1, nil, ErrAuthorSnapshotArtifactTransport, false},
		{"different bytes", len(body), bytes.Repeat([]byte{1}, len(body)), ErrAuthorSnapshotArtifactTransport, true},
		{"truncated", len(body), body[:123], io.ErrUnexpectedEOF, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture.handler.Store(&authorSnapshotTestHandler{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", authorSnapshotArtifactMediaType)
				w.Header().Set("Content-Length", strconv.Itoa(tc.length))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(tc.body)
			})})
			called := false
			err := fetcher.Fetch(t.Context(), fixture.approved, func(ctx context.Context, reader io.Reader) error {
				called = true
				_, err := io.Copy(io.Discard, reader)
				if err == nil || CheckAuthorSnapshotArtifactAdmission(ctx) == nil {
					t.Error("invalid wire response authorized selection")
				}
				return err
			})
			if !errors.Is(err, tc.want) || called != tc.called {
				t.Fatalf("rejection = %v, consumed %t", err, called)
			}
		})
	}
	fixture.handler.Store(&authorSnapshotTestHandler{publication})
	if err := fetcher.Fetch(ctx, fixture.approved, func(admitted context.Context, body io.Reader) error {
		if _, err := io.Copy(io.Discard, body); err != nil {
			return err
		}
		fixture.elapsed.Store(int64(peerauth.MaxRPCLifetime))
		return CheckAuthorSnapshotArtifactAdmission(admitted)
	}); !errors.Is(err, peerauth.ErrMembership) {
		t.Fatalf("expired original response authorized selection: %v", err)
	}
}

func TestAuthorSnapshotArtifactRefusesResponseWithoutNativeAdmission(t *testing.T) {
	artifact := []byte("authored Snapshot artifact")
	fixture := newAuthorSnapshotTransportFixture(t, artifact)
	closed := &snapshotAdmissionTestBody{Reader: bytes.NewReader(artifact)}
	transport, err := NewVerifiedPeerTransport(&http.Client{Transport: snapshotRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != AuthorSnapshotArtifactProcedure {
			t.Errorf("unexpected request path %q", request.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(artifact)), Body: closed,
			Header: http.Header{"Content-Type": []string{authorSnapshotArtifactMediaType}}}, nil
	})}, func(origin string) bool { return origin == fixture.approved.Donor().Origin })
	if err != nil {
		t.Fatal(err)
	}
	fetcher, err := NewAuthorSnapshotArtifactFetcher(transport, int64(len(artifact)))
	if err != nil {
		t.Fatal(err)
	}
	called := false
	err = fetcher.Fetch(t.Context(), fixture.approved, func(context.Context, io.Reader) error {
		called = true
		return nil
	})
	if called || !closed.closed || !errors.Is(err, peerauth.ErrMembership) {
		t.Fatalf("unbound response survived: consumed %t, closed %t, error %v", called, closed.closed, err)
	}
}

type authorSnapshotTestHandler struct{ http.Handler }

type authorSnapshotTransportFixture struct {
	approved  *historycoverage.Verified
	donorKey  ed25519.PrivateKey
	receiver  peerauth.Member
	transport *PeerTransport
	handler   *atomic.Pointer[authorSnapshotTestHandler]
	elapsed   *atomic.Int64
}

func newAuthorSnapshotTransportFixture(t *testing.T, artifact []byte) authorSnapshotTransportFixture {
	t.Helper()
	now := time.Now().UTC()
	operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	authority := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	root := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, root, root, authority.Public(), authority)
	if err != nil {
		t.Fatal(err)
	}
	root, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	leaf := func(n byte, uriText string) (tls.Certificate, ed25519.PrivateKey, [32]byte) {
		t.Helper()
		uri, err := url.Parse(uriText)
		if err != nil {
			t.Fatal(err)
		}
		key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{n}, ed25519.SeedSize))
		template := &x509.Certificate{SerialNumber: big.NewInt(int64(n)), URIs: []*url.URL{uri},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
			NotBefore:   now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
		raw, err := x509.CreateCertificate(rand.Reader, template, root, key.Public(), authority)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key, Leaf: cert}, key, sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	}
	donor := peerauth.Member{ID: [16]byte{1}, Identity: "spiffe://artifact.test/donor"}
	receiver := peerauth.Member{ID: [16]byte{2}, Identity: "spiffe://artifact.test/receiver", Origin: "https://127.0.0.1:17300"}
	donorCertificate, donorKey, donorSPKI := leaf(3, donor.Identity)
	receiverCertificate, receiverKey, receiverSPKI := leaf(4, receiver.Identity)
	handler := &atomic.Pointer[authorSnapshotTestHandler]{}
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	donor.Origin, donor.SPKI, receiver.SPKI = "https://"+server.Listener.Addr().String(), donorSPKI, receiverSPKI
	domain := peerauth.Domain{Deployment: [16]byte{5}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: sha256.Sum256(root.Raw)}
	manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain, IssuedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(4 * time.Minute), Members: []peerauth.Member{donor, receiver}}
	roster, err := peerauth.SignManifest(manifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	op := operator.Public().(ed25519.PublicKey)
	elapsed := &atomic.Int64{}
	timeOwner := new(byte)
	makeStore := func(member peerauth.Member, name string) *peerauth.Store {
		t.Helper()
		store, err := peerauth.CreateStore(peerauth.StoreOptions{Path: filepath.Join(t.TempDir(), name), Key: op, Domain: domain,
			Self: member, Time: func() (peerauth.TimeObservation, error) {
				return snapshotAdmissionObservation{owner: timeOwner, now: now, elapsed: time.Duration(elapsed.Load())}, nil
			}}, roster)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	donorStore, receiverStore := makeStore(donor, "donor"), makeStore(receiver, "receiver")
	server.Config.Handler = donorStore.ProtectHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if current := handler.Load(); current != nil {
			current.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots,
		Certificates: []tls.Certificate{donorCertificate}}
	server.StartTLS()
	transport, err := NewVerifiedPeerTransport(peerauth.NewHTTPClient(receiverStore, receiverCertificate, roots),
		func(origin string) bool { return origin == donor.Origin })
	if err != nil {
		t.Fatal(err)
	}
	donorOrigin := hlc.NodeID{7}
	prior := historycoverage.Anchor{Domain: domain.Digest(), Certificate: [32]byte{8}, Roster: historycoverage.RosterDigest(roster),
		Cohort: manifest.Cohort(), Epoch: 1, Starts: now.Add(-time.Second).UnixNano()}
	digest := historycoverage.NewSnapshotArtifactDigest()
	_, _ = digest.Write(artifact)
	var snapshot [32]byte
	digest.Sum(snapshot[:0])
	empty := sha256.Sum256(nil)
	cert := historycoverage.Certificate{Domain: domain.Digest(), PreviousEpoch: 1, Epoch: 2, PreviousCertificate: prior.Certificate,
		PredecessorRoster: prior.Roster, ActiveRoster: prior.Roster, Starts: now.UnixNano(), Ends: now.Add(time.Minute).UnixNano(), Donor: donor.ID,
		Cut: historycoverage.Cut{Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, Generation: 1, Revision: 2,
			HLC: hlc.Timestamp{WallNs: now.UnixNano(), NodeID: donorOrigin}, OriginDigest: empty, RetirementDigest: empty, SnapshotDigest: snapshot}}
	for _, member := range []struct {
		member peerauth.Member
		key    ed25519.PrivateKey
		origin hlc.NodeID
	}{{donor, donorKey, donorOrigin}, {receiver, receiverKey, hlc.NodeID{9}}} {
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), member.member, member.origin, member.key.Public().(ed25519.PublicKey))
		if err != nil {
			t.Fatal(err)
		}
		author := historycoverage.Author{Binding: binding, FirstSeq: 1}
		fence := historycoverage.Fence{Binding: binding}
		copy(fence.Signature[:], ed25519.Sign(member.key, cert.FenceSigningMessage(fence)))
		cert.Authors = append(cert.Authors, author)
		cert.Fences = append(cert.Fences, fence)
		prior.Authors = append(prior.Authors, author)
	}
	donorMessage, err := cert.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(cert.DonorSignature[:], ed25519.Sign(donorKey, donorMessage))
	operatorMessage, err := cert.OperatorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	copy(cert.OperatorSignature[:], ed25519.Sign(operator, operatorMessage))
	raw, err := cert.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	verified, err := historycoverage.Verify(raw, historycoverage.Trust{Domain: domain, OperatorKey: op,
		ActiveRoster: roster, PredecessorRoster: roster, Prior: prior}, now, now)
	if err != nil {
		t.Fatal(err)
	}
	return authorSnapshotTransportFixture{approved: verified, donorKey: donorKey, receiver: receiver, transport: transport, handler: handler, elapsed: elapsed}
}
