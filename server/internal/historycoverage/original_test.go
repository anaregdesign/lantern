package historycoverage

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOriginalProofBindsAuthorEpochAndExactOriginal(t *testing.T) {
	f := makeCoverageFixture(t)
	raw := f.sign(t, f.certificate)
	v, err := Verify(raw, f.trust, f.now, f.now)
	if err != nil {
		t.Fatal(err)
	}
	author := f.certificate.Authors[1]
	key := f.keys[author.Binding.Member]
	o := Original{Origin: author.Binding.Origin, Sequence: author.FirstSeq, HLC: hlc.Timestamp{
		WallNs: f.now.UnixNano(), Logical: 1, NodeID: author.Binding.Origin,
	}, Kind: OriginalDelete, Deadline: v.Deadline(), Digest: [32]byte{1}}
	signed, err := v.SignOriginal(key, o, v.ActiveCohort(), f.now, f.now)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := ParseOriginalProof(signed)
	if err != nil || proof.Domain != f.trust.Domain.Digest() || proof.Epoch != v.Epoch() ||
		proof.Certificate != v.Digest() || proof.Original != o || len(signed) != OriginalProofBytes {
		t.Fatalf("canonical proof = %+v, %v", proof, err)
	}
	reencoded, err := proof.MarshalBinary()
	if err != nil || !bytes.Equal(reencoded, signed) {
		t.Fatalf("canonical proof round trip = equal %t, %v", bytes.Equal(reencoded, signed), err)
	}
	if err := v.VerifyRetainedOriginal(o, signed); err != nil {
		t.Fatal(err)
	}

	for name, alter := range map[string]func(*Original){
		"Graph Origin": func(changed *Original) {
			changed.Origin = f.certificate.Authors[0].Binding.Origin
			changed.HLC.NodeID = changed.Origin
		},
		"sequence":  func(changed *Original) { changed.Sequence++ },
		"exact HLC": func(changed *Original) { changed.HLC.Logical++ },
		"kind": func(changed *Original) {
			changed.Kind, changed.Deadline = OriginalMutation, time.Time{}
		},
		"absolute deadline": func(changed *Original) { changed.Deadline = changed.Deadline.Add(time.Nanosecond) },
		"Original digest":   func(changed *Original) { changed.Digest[0]++ },
	} {
		t.Run(name, func(t *testing.T) {
			changed := o
			alter(&changed)
			if err := v.VerifyRetainedOriginal(changed, signed); !errors.Is(err, ErrInvalid) {
				t.Fatalf("changed statement was admitted: %v", err)
			}
		})
	}
	for _, wire := range [][]byte{nil, signed[:len(signed)-1], append(bytes.Clone(signed), 0)} {
		if _, err := ParseOriginalProof(wire); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid proof width %d: %v", len(wire), err)
		}
	}
	corrupt := bytes.Clone(signed)
	corrupt[len(corrupt)-1] ^= 1
	if err := v.VerifyRetainedOriginal(o, corrupt); !errors.Is(err, ErrInvalid) {
		t.Fatalf("corrupt signature was admitted: %v", err)
	}
	other := *v
	other.certificate.Epoch++
	if err := other.VerifyRetainedOriginal(o, signed); !errors.Is(err, ErrInvalid) {
		t.Fatalf("proof was reused in another epoch: %v", err)
	}
	other = *v
	other.digest[0] ^= 1
	if err := other.VerifyRetainedOriginal(o, signed); !errors.Is(err, ErrInvalid) {
		t.Fatalf("proof was reused with another certificate: %v", err)
	}

	tooEarly := o
	tooEarly.Sequence--
	short := o
	short.Deadline = short.Deadline.Add(-time.Nanosecond)
	stale := v.ActiveCohort()
	stale.Revision--
	for _, bad := range []struct {
		key    ed25519.PrivateKey
		o      Original
		cohort peerauth.Cohort
		upper  time.Time
	}{
		{f.keys[v.Donor().ID], o, v.ActiveCohort(), f.now},
		{key, tooEarly, v.ActiveCohort(), f.now},
		{key, short, v.ActiveCohort(), f.now},
		{key, o, stale, f.now},
		{key, o, v.ActiveCohort(), v.Deadline()},
	} {
		if _, err := v.SignOriginal(bad.key, bad.o, bad.cohort, f.now, bad.upper); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid signing context was accepted: %v", err)
		}
	}
}

func TestVerifyOriginalSeparatesLiveRelayFromAuthor(t *testing.T) {
	f := makeCoverageFixture(t)
	v, err := Verify(f.sign(t, f.certificate), f.trust, f.now, f.now)
	if err != nil {
		t.Fatal(err)
	}
	operator, domain := f.trust.OperatorKey, f.trust.Domain
	roster, err := peerauth.VerifyManifest(f.trust.ActiveRoster, operator, domain)
	if err != nil {
		t.Fatal(err)
	}
	now := f.now
	newStore := func() *peerauth.Store {
		t.Helper()
		store, err := peerauth.CreateStore(peerauth.StoreOptions{
			Path: filepath.Join(t.TempDir(), "lease"), Key: operator, Domain: domain, Now: func() time.Time { return now },
		}, f.trust.ActiveRoster)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	store := newStore()

	relay := v.Donor()
	author := f.certificate.Authors[1]
	if relay.ID == author.Binding.Member {
		t.Fatal("fixture uses the author as the relay")
	}
	uri, err := url.Parse(relay.Identity)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(f.keys[relay.ID].Public())
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{RawSubjectPublicKeyInfo: spki, URIs: []*url.URL{uri},
		NotBefore: f.now.Add(-time.Hour), NotAfter: f.now.Add(time.Hour)}
	connection := &tls.ConnectionState{Version: tls.VersionTLS13,
		PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	admit := func() *peerauth.Admission {
		t.Helper()
		hop, err := store.Admit(connection, relay.Origin)
		if err != nil {
			t.Fatal(err)
		}
		return hop
	}
	o := Original{Origin: author.Binding.Origin, Sequence: author.FirstSeq, HLC: hlc.Timestamp{
		WallNs: now.UnixNano(), NodeID: author.Binding.Origin,
	}, Kind: OriginalMutation, Digest: [32]byte{1}}
	proof, err := v.SignOriginal(f.keys[author.Binding.Member], o, v.ActiveCohort(), now, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.VerifyOriginal(t.Context(), admit(), o, proof); err != nil {
		t.Fatalf("the author's proof did not travel through the independent relay: %v", err)
	}
	if err := v.VerifyOriginal(t.Context(), admit(), o, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the relay authenticated an unsigned Original: %v", err)
	}
	now = v.Deadline()
	if err := v.VerifyOriginal(t.Context(), admit(), o, proof); !errors.Is(err, ErrInvalid) {
		t.Fatalf("live lease admitted expired coverage: %v", err)
	}
	now = f.now
	store = newStore()
	roster.Version++
	roster.CohortRevision += 2
	roster.IssuedAt, roster.ExpiresAt = now, now.Add(4*time.Minute)
	renewed, err := peerauth.SignManifest(roster, f.operator)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Apply(renewed); err != nil {
		t.Fatal(err)
	}
	if err := v.VerifyOriginal(t.Context(), admit(), o, proof); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a later signed cohort admitted an old Original: %v", err)
	}
}

func TestOriginalForMutationUsesTypedDeadline(t *testing.T) {
	origin := hlc.NodeID{1}
	deadline := timestamppb.New(time.Unix(2_000_000_000, 1))
	graphDelete := &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: "data:v"}}}
	receiptDelete := &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptVertexDelete{
		ReplicatedReceiptVertexDelete: &pb.ReplicatedReceiptVertexDelete{TombstoneExpiration: deadline},
	}}
	put := &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:v"}}}}
	for _, tc := range []struct {
		name string
		op   *pb.MutationOp
		top  *timestamppb.Timestamp
		kind OriginalKind
	}{
		{"graph Delete", graphDelete, deadline, OriginalDelete},
		{"Receipt Delete", receiptDelete, nil, OriginalDelete},
		{"ordinary Put", put, nil, OriginalMutation},
		{"missing graph Delete deadline", graphDelete, nil, 0},
		{"ambiguous Receipt Delete deadline", receiptDelete, deadline, 0},
		{"unexpected Put deadline", put, deadline, 0},
		{"unsupported prefix Delete", &pb.MutationOp{Op: &pb.MutationOp_DeleteVerticesByPrefix{}}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &pb.Mutation{Seq: 1, Origin: origin[:], Hlc: &pb.HLCTimestamp{NodeId: origin[:], WallNs: 1},
				Op: tc.op, TombstoneExpiration: tc.top}
			o, err := OriginalForMutation(m, [32]byte{7})
			if tc.kind == 0 {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("unsupported deadline shape passed: %+v, %v", o, err)
				}
				return
			}
			if err != nil || o.Kind != tc.kind ||
				tc.kind == OriginalDelete && !o.Deadline.Equal(deadline.AsTime()) ||
				tc.kind == OriginalMutation && !o.Deadline.IsZero() {
				t.Fatalf("typed deadline = %+v, %v", o, err)
			}
		})
	}
}

func TestAcceptedEdgeCreateHasRetainedOriginalProof(t *testing.T) {
	f := makeCoverageFixture(t)
	verified, err := Verify(f.sign(t, f.certificate), f.trust, f.now, f.now)
	if err != nil {
		t.Fatal(err)
	}
	author := f.certificate.Authors[1]
	origin := author.Binding.Origin
	item := &pb.EdgeCreateEffectItem{Original: &pb.Edge{Tail: "data:tail", Head: "data:head", Weight: 1},
		Outcome: pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_CREATED_AND_LIVE}
	mutation := &pb.Mutation{Seq: author.FirstSeq, Origin: origin[:], Hlc: &pb.HLCTimestamp{NodeId: origin[:], WallNs: f.now.UnixNano()},
		Op: &pb.MutationOp{Op: &pb.MutationOp_EdgeCreateEffect{EdgeCreateEffect: &pb.EdgeCreateEffect{Items: []*pb.EdgeCreateEffectItem{item}}}}}
	statement := func() Original {
		t.Helper()
		body, err := (proto.MarshalOptions{Deterministic: true}).Marshal(mutation)
		if err != nil {
			t.Fatal(err)
		}
		original, err := OriginalForMutation(mutation, sha256.Sum256(body))
		if err != nil || original.Kind != OriginalMutation || !original.Deadline.IsZero() {
			t.Fatalf("accepted Create did not form a non-Delete Original: %+v, %v", original, err)
		}
		return original
	}
	original := statement()
	proof, err := verified.SignOriginal(f.keys[author.Binding.Member], original, verified.ActiveCohort(), f.now, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := verified.VerifyRetainedOriginal(original, proof); err != nil {
		t.Fatal(err)
	}
	item.Outcome = pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_EDGE_EXISTS
	if err := verified.VerifyRetainedOriginal(statement(), proof); !errors.Is(err, ErrInvalid) {
		t.Fatalf("proof accepted a different local Create outcome: %v", err)
	}
	mutation.TombstoneExpiration = timestamppb.New(verified.Deadline())
	if _, err := OriginalForMutation(mutation, original.Digest); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Create accepted a Delete deadline: %v", err)
	}
}
