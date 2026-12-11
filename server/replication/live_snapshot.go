package replication

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type liveSnapshotVerificationKey struct{}

type liveSnapshotVerification struct {
	coverage *historycoverage.Verified
	sealed   atomic.Pointer[sealedLiveSnapshot]
}

type sealedLiveSnapshot struct {
	cut       historycoverage.LiveSnapshotCut
	admission *peerauth.Admission
}

// LiveSnapshotVerification returns the verified cut for the active history
// epoch. It rechecks the original Snapshot admission at each publication
// boundary. The signed epoch and its certificate belong to the local owner.
func LiveSnapshotVerification(ctx context.Context) (*historycoverage.Verified, historycoverage.LiveSnapshotCut, error) {
	if err := ctx.Err(); err != nil {
		return nil, historycoverage.LiveSnapshotCut{}, err
	}
	verification, _ := ctx.Value(liveSnapshotVerificationKey{}).(*liveSnapshotVerification)
	if verification == nil {
		return nil, historycoverage.LiveSnapshotCut{}, liveSnapshotRefused("live Snapshot proof is required")
	}
	sealed := verification.sealed.Load()
	if sealed == nil || sealed.admission != originalSnapshotAdmission(ctx) {
		return nil, historycoverage.LiveSnapshotCut{}, liveSnapshotRefused("the original live Snapshot response is not verified")
	}
	if _, err := verification.coverage.CheckAdmission(ctx, sealed.admission); err != nil {
		return nil, historycoverage.LiveSnapshotCut{}, err
	}
	return verification.coverage, sealed.cut, nil
}

func originalSnapshotAdmission(ctx context.Context) *peerauth.Admission {
	owner, _ := ctx.Value(snapshotAdmissionContextKey{}).(*snapshotResponseAdmission)
	if owner == nil || !owner.native {
		return nil
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	return owner.admission
}

func liveSnapshotRefused(reason string) error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New(reason))
}

type liveSnapshotStream struct {
	ctx          context.Context
	source       SnapshotStream
	tail         *snapshotTailStream
	trailer      func() http.Header
	verification *liveSnapshotVerification
	accumulator  *historycoverage.LiveSnapshotAccumulator
	clock        hlc.Timestamp
	footer       bool
	done         bool
	failure      error
}

func wrapLiveSnapshotStream(ctx context.Context, coverage *historycoverage.Verified, maxFrameBytes int,
	source SnapshotStream, tail *snapshotTailStream, trailer func() http.Header,
) (context.Context, SnapshotStream) {
	s := &liveSnapshotStream{ctx: ctx, source: source, tail: tail, trailer: trailer}
	if coverage != nil {
		s.verification = &liveSnapshotVerification{coverage: coverage}
		s.ctx = context.WithValue(ctx, liveSnapshotVerificationKey{}, s.verification)
		s.accumulator = historycoverage.NewLiveSnapshotAccumulator(maxFrameBytes)
	}
	return s.ctx, s
}

func (s *liveSnapshotStream) Receive() bool {
	if s.done {
		return false
	}
	if !s.source.Receive() {
		s.done = true
		if s.failure = s.source.Err(); s.failure == nil {
			s.failure = s.finish()
		}
		s.accumulator = nil
		return false
	}
	if s.verification != nil {
		if err := s.add(s.source.Msg()); err != nil {
			s.done, s.failure = true, err
			s.accumulator = nil
			return false
		}
	}
	return true
}

func (s *liveSnapshotStream) Msg() *pb.SnapshotResponse { return s.source.Msg() }
func (s *liveSnapshotStream) Err() error                { return s.failure }

func (s *liveSnapshotStream) add(frame *pb.SnapshotResponse) error {
	if s.footer {
		return liveSnapshotRefused("live Snapshot contains a frame after its footer")
	}
	if s.clock == (hlc.Timestamp{}) {
		stamp := frame.GetHeader().GetCutoffHlc()
		if len(stamp.GetNodeId()) != len(hlc.NodeID{}) || stamp.GetWallNs() <= 0 || hlc.NodeID(stamp.GetNodeId()) == (hlc.NodeID{}) {
			return liveSnapshotRefused("live Snapshot header lacks the donor clock")
		}
		s.clock = hlc.Timestamp{WallNs: stamp.GetWallNs(), Logical: stamp.GetLogical(), NodeID: hlc.NodeID(stamp.GetNodeId())}
	} else if frame.GetHeader() != nil {
		return liveSnapshotRefused("live Snapshot contains a duplicate header")
	}
	s.footer = frame.GetFooter() != nil
	return s.accumulator.Add(frame)
}

func (s *liveSnapshotStream) finish() error {
	encoded := s.trailer().Values(rpcwire.SnapshotAuthorProofTrailer)
	if len(s.tail.stream.ResponseHeader().Values(rpcwire.SnapshotAuthorProofTrailer)) != 0 {
		return liveSnapshotRefused("live Snapshot proof must be sent in the terminal trailer")
	}
	if s.verification == nil {
		if len(encoded) != 0 {
			return liveSnapshotRefused("live Snapshot proof has no independently selected certificate")
		}
		return nil
	}
	if !s.footer || len(encoded) != 1 {
		return liveSnapshotRefused("live Snapshot requires one proof after its complete footer")
	}
	var tail [32]byte
	if n, err := hex.Decode(tail[:], []byte(s.tail.token)); err != nil || n != len(tail) {
		return liveSnapshotRefused("live Snapshot proof lacks its reserved tail")
	}
	admission := originalSnapshotAdmission(s.ctx)
	cut, err := s.verification.coverage.VerifyLiveSnapshot(s.ctx, admission, s.accumulator.Digest(), tail, s.clock, encoded[0])
	if err != nil {
		return err
	}
	s.verification.sealed.Store(&sealedLiveSnapshot{cut: cut, admission: admission})
	return nil
}
