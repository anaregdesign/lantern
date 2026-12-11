//go:build linux || darwin

package replication

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/proto"
)

func TestPeerLiveSnapshotProofBindsCompleteResponseAndTail(t *testing.T) {
	fixture := newAuthorSnapshotTransportFixture(t, []byte("authored test fixture"))
	sampledAt := time.Unix(0, fixture.approved.Transition().Starts).UTC()
	clock := fixture.approved.Cut().HLC
	empty := sha256.Sum256(nil)
	frames := []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			NamespaceFormat: keyspace.Version, Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			CutoffHlc: prototime.EncodeHLC(clock), CutoffLocalSeq: 12,
			GraphOriginSection: &pb.SnapshotOriginSection{Sha256: empty[:]},
		}}},
		{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{}}},
	}
	accumulator := historycoverage.NewLiveSnapshotAccumulator(1 << 20)
	for _, frame := range frames {
		if err := accumulator.Add(frame); err != nil {
			t.Fatal(err)
		}
	}
	cut := historycoverage.LiveSnapshotCut{Generation: 7, Revision: 13, Digest: accumulator.Digest(),
		Tail: [32]byte{9}, Clock: clock, SampledAt: sampledAt}
	proof, err := fixture.approved.SignLiveSnapshot(fixture.donorKey, cut, fixture.approved.ActiveCohort(), sampledAt, sampledAt)
	if err != nil {
		t.Fatal(err)
	}
	rawProof, err := base64.RawURLEncoding.DecodeString(proof)
	if err != nil {
		t.Fatal(err)
	}
	cut.Proof = sha256.Sum256(rawProof)
	token := hex.EncodeToString(cut.Tail[:])
	tampered := proto.CloneOf(frames[1])
	tampered.GetFooter().VertexCount = 1
	transportFault := connect.NewError(connect.CodeUnavailable, errors.New("terminal stream refusal"))
	for _, test := range []struct {
		name    string
		frames  []*pb.SnapshotResponse
		proof   []string
		token   string
		failure error
		valid   bool
	}{
		{"complete", frames, []string{proof}, token, nil, true},
		{"different tail", frames, []string{proof}, strings.Repeat("ff", 32), nil, false},
		{"different footer", []*pb.SnapshotResponse{frames[0], tampered}, []string{proof}, token, nil, false},
		{"missing footer", frames[:1], []string{proof}, token, nil, false},
		{"missing proof", frames, nil, token, nil, false},
		{"duplicate proof", frames, []string{proof, proof}, token, nil, false},
		{"terminal failure", frames, []string{proof}, token, transportFault, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := &liveSnapshotTestPeer{frames: test.frames, trailer: test.proof, tail: test.token, failure: test.failure}
			_, handler := graphv1connect.NewLanternReplicationServiceHandler(peer)
			fixture.handler.Store(&authorSnapshotTestHandler{handler})
			capture := &liveSnapshotTestInstaller{scriptedSnapshotInstaller: scriptedSnapshotInstaller{
				required:  pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
				transport: SnapshotTransportLimits{MaxFrameBytes: 1 << 20, MaxStreamBytes: 2 << 20, GraphOriginSection: true},
			}}
			installer := NewPeerSnapshotReceiverWithLiveCoverage(capture, fixture.approved)
			var admitted context.Context
			err := receivePeerSnapshot(t.Context(), fixture.approved.Donor().Origin, nil, fixture.transport, keyspace.Version,
				installer, rpcwire.SnapshotTailReserveLive, func(ctx context.Context, installed installedPeerSnapshot) error {
					admitted = ctx
					coverage, actual, err := LiveSnapshotVerification(ctx)
					if err != nil || coverage != fixture.approved || cut != actual || installed.tail != token || installed.Header.GetCutoffLocalSeq() != 12 {
						t.Fatalf("complete proof = %+v with tail %q: %v", actual, installed.tail, err)
					}
					if _, _, err := LiveSnapshotVerification(context.WithValue(ctx, snapshotAdmissionContextKey{}, &snapshotResponseAdmission{native: true})); err == nil {
						t.Fatal("proof survived a replacement response admission")
					}
					return nil
				})
			if test.valid {
				if err != nil || admitted == nil {
					t.Fatalf("verified stream did not reach publication: %v", err)
				}
				if _, _, err := LiveSnapshotVerification(admitted); err == nil {
					t.Fatal("certificate proof remained available after publication returned")
				}
				if _, err := snapshotTailClaimContext(admitted); err != nil {
					t.Fatalf("closing the capture invalidated its original tail admission: %v", err)
				}
			} else if err == nil || admitted != nil || capture.installCount() != 0 {
				t.Fatalf("invalid stream reached publication: error=%v, captures=%d", err, capture.installCount())
			}
		})
	}
}

func TestEnrolledPumpKeepsLocalOriginAuthorityWhenPeerClaimsAhead(t *testing.T) {
	fixture := newAuthorSnapshotTransportFixture(t, []byte("authored test fixture"))
	local, ok := fixture.approved.Author(fixture.receiver.ID)
	if !ok {
		t.Fatal("fixture is missing the locally enrolled author")
	}
	peer := &installerTestPeer{
		namespaceFormat: keyspace.Version, requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:   fixture.approved.Cut().HLC.NodeID,
		extraOrigins: []*pb.OriginState{{Origin: local.Binding.Origin[:], LastSeq: 3}},
	}
	_, handler := graphv1connect.NewLanternReplicationServiceHandler(peer)
	fixture.handler.Store(&authorSnapshotTestHandler{handler})
	state := &cursorTestState{
		fixedLocalState: fixedLocalState{seq: 1},
		cursor:          map[string]uint64{hex.EncodeToString(local.Binding.Origin[:]): 2},
	}
	installer := NewPeerSnapshotReceiverWithLiveCoverage(&scriptedSnapshotInstaller{required: peer.requiredFormat}, fixture.approved)
	pump := NewPump(Config{NodeID: local.Binding.Origin, NamespaceFormat: keyspace.Version, PeerTransport: fixture.transport}, state, installer)
	err := pump.session(t.Context(), fixture.approved.Donor().Origin)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "local-origin history beyond") {
		t.Fatalf("local authority disagreement = %v", err)
	}
	if subs, snaps := peer.requests(); len(subs) != 0 || len(snaps) != 0 {
		t.Fatalf("disagreeing peer started Subscribe or Snapshot: %d/%d", len(subs), len(snaps))
	}
	badOriginal := connect.NewError(connect.CodeFailedPrecondition, errors.New("local Original proof was refused"))
	if repair, err := pump.snapshotNeeded(badOriginal); repair || err != nil {
		t.Fatalf("local mutation refusal authorized repair: %t %v", repair, err)
	}
}

type liveSnapshotTestPeer struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	frames  []*pb.SnapshotResponse
	tail    string
	trailer []string
	failure error
}

func (p *liveSnapshotTestPeer) Snapshot(_ context.Context, req *connect.Request[pb.SnapshotRequest], stream *connect.ServerStream[pb.SnapshotResponse]) error {
	if !req.Msg.GetGraphOriginSection() || req.Header().Get(snapshotTailHeader) != rpcwire.SnapshotTailReserveLive {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("missing counted reserved Snapshot request"))
	}
	stream.ResponseHeader().Set(snapshotTailHeader, p.tail)
	for _, frame := range p.frames {
		if err := stream.Send(frame); err != nil {
			return err
		}
	}
	for _, proof := range p.trailer {
		stream.ResponseTrailer().Add(rpcwire.SnapshotAuthorProofTrailer, proof)
	}
	return p.failure
}

type liveSnapshotTestInstaller struct{ scriptedSnapshotInstaller }

func (i *liveSnapshotTestInstaller) Install(ctx context.Context, source SnapshotStream) (SnapshotInstallResult, error) {
	return i.scriptedSnapshotInstaller.Install(ctx, &liveSnapshotInstallProbe{ctx: ctx, SnapshotStream: source})
}

type liveSnapshotInstallProbe struct {
	SnapshotStream
	ctx context.Context
	err error
}

func (p *liveSnapshotInstallProbe) Receive() bool {
	if !p.SnapshotStream.Receive() {
		return false
	}
	if _, _, err := LiveSnapshotVerification(p.ctx); err == nil {
		p.err = errors.New("Snapshot was authenticated before terminal EOF")
		return false
	}
	return true
}

func (p *liveSnapshotInstallProbe) Err() error { return errors.Join(p.SnapshotStream.Err(), p.err) }
