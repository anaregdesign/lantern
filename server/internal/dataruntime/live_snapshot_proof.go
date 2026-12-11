package dataruntime

import (
	"context"
	"encoding/hex"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type liveSnapshotSender interface {
	Sender[pb.SnapshotResponse]
	ResponseHeader() http.Header
	ResponseTrailer() http.Header
}

// liveSnapshotExport borrows the original request, one pinned cut and the
// export credit that already covers the wire stream.
type liveSnapshotExport struct {
	owner     *AuthorCustodyRuntime
	epoch     authorcustody.Epoch
	request   *peerauth.Admission
	transport liveSnapshotSender
	digest    *historycoverage.LiveSnapshotAccumulator
}

func newLiveSnapshotExport(ctx context.Context, owner *AuthorCustodyRuntime, counted, reserved bool,
	maxFrame int, stream Sender[pb.SnapshotResponse],
) (*liveSnapshotExport, error) {
	if owner == nil {
		return nil, nil
	}
	transport, ok := stream.(liveSnapshotSender)
	request, admitted := peerauth.AdmissionFromContext(ctx)
	if !ok || !admitted || !counted || !reserved || owner.Coverage == nil ||
		owner.SampleSnapshotTime == nil || owner.SignLiveSnapshot == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errAuthorHistoryProof)
	}
	if _, err := owner.Coverage.CheckAdmission(ctx, request); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return &liveSnapshotExport{owner: owner, request: request, transport: transport,
		digest: historycoverage.NewLiveSnapshotAccumulator(maxFrame)}, nil
}

func (e *liveSnapshotExport) capture(ctx context.Context, view *graphstore.ReadView, namespace string) (time.Time, error) {
	epoch, err := e.owner.epoch(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if err := checkSelectedAuthorCoverage(ctx, view.Snapshot, view.Generation, e.owner.Coverage); err != nil {
		return time.Time{}, err
	}
	cut, err := ReadAuthorCustodyCut(ctx, view, namespace, false)
	if err != nil {
		return time.Time{}, err
	}
	if err := e.owner.Owner.CheckActive(epoch, cut); err != nil {
		return time.Time{}, err
	}
	e.epoch = epoch
	return e.owner.SampleSnapshotTime(ctx, epoch)
}

func (e *liveSnapshotExport) send(frame *pb.SnapshotResponse) error {
	if err := e.digest.Add(frame); err != nil {
		return err
	}
	return e.transport.Send(frame)
}

func (e *liveSnapshotExport) finish(ctx context.Context, view *graphstore.ReadView, clock hlc.Timestamp, sampledAt time.Time) error {
	if _, err := e.owner.Coverage.CheckAdmission(ctx, e.request); err != nil {
		return err
	}
	epoch, err := e.owner.epoch(ctx)
	if err != nil {
		return err
	}
	if epoch != e.epoch {
		return errAuthorHistoryProof
	}
	tokens := e.transport.ResponseHeader().Values(SnapshotTailHeader)
	var tail [32]byte
	if len(tokens) != 1 || len(tokens[0]) != hex.EncodedLen(len(tail)) {
		return errAuthorHistoryProof
	}
	if _, err := hex.Decode(tail[:], []byte(tokens[0])); err != nil {
		return err
	}
	proof, err := e.owner.SignLiveSnapshot(ctx, epoch, historycoverage.LiveSnapshotCut{
		Generation: view.Generation, Revision: view.Revision, Digest: e.digest.Digest(), Tail: tail,
		Clock: clock, SampledAt: sampledAt,
	})
	if err != nil {
		return err
	}
	if _, err := e.owner.Coverage.CheckAdmission(ctx, e.request); err != nil {
		return err
	}
	e.transport.ResponseTrailer().Set(rpcwire.SnapshotAuthorProofTrailer, proof)
	return nil
}
