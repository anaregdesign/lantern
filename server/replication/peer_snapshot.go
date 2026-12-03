package replication

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// PeerSnapshotReceiver owns the outbound Snapshot slot shared by a runtime's
// Pump and anti-entropy workers. Format validation and publication belong to
// the selected installer, including its separate direct-install admission.
type PeerSnapshotReceiver struct {
	installer SnapshotInstaller
	active    atomic.Bool
}

// NewPeerSnapshotReceiver binds the selected installer to one receive slot.
func NewPeerSnapshotReceiver(installer SnapshotInstaller) *PeerSnapshotReceiver {
	return &PeerSnapshotReceiver{installer: installer}
}

func (s *PeerSnapshotReceiver) RequiredFormat() pb.SnapshotFormat {
	return s.installer.RequiredFormat()
}

func (s *PeerSnapshotReceiver) CompatibleFormat(format pb.SnapshotFormat) bool {
	return s.installer.CompatibleFormat(format)
}

func (s *PeerSnapshotReceiver) Install(ctx context.Context, stream SnapshotStream) (SnapshotInstallResult, error) {
	return s.installer.Install(ctx, stream)
}

type installedPeerSnapshot struct {
	SnapshotInstallResult
	baseURL string
	tail    string
	started time.Time
}

// receivePeerSnapshot keeps the response open through the caller's completion
// step. AntiEntropy carries the Snapshot context into its same-tick tail claim.
func receivePeerSnapshot(
	ctx context.Context, addr string, client *http.Client, transport *PeerTransport,
	namespace string, installer SnapshotInstaller, tailReservation string,
	afterInstall func(context.Context, installedPeerSnapshot) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if owner, ok := installer.(*PeerSnapshotReceiver); ok {
		if !owner.active.CompareAndSwap(false, true) {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("peer Snapshot receive already in progress"))
		}
		// Release only after the response closes, including when completion
		// consumes the native tail or returns an error.
		defer owner.active.Store(false)
		installer = owner.installer
	}
	baseURL, err := peerURL(addr, transport)
	if err != nil {
		return err
	}
	native := transport != nil && transport.approvedOrigin != nil
	ctx, admittedClient := snapshotRequestContext(ctx, client, native)
	format := requiredSnapshotFormat(installer)
	graphOriginsAllowed := native && namespace != "" && format == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 &&
		(tailReservation == rpcwire.SnapshotTailReserveLive || tailReservation == rpcwire.SnapshotTailReserveFinite)
	cli, limits, err := newSnapshotClient(admittedClient, baseURL, installer, graphOriginsAllowed)
	if err != nil {
		return err
	}
	receiptOrigins := transport != nil && namespace != "" && tailReservation != "" &&
		format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT && limits.ReceiptOriginSection
	graphOrigins := graphOriginsAllowed && limits.GraphOriginSection
	if graphOrigins {
		ctx = context.WithValue(ctx, graphSnapshotOriginRequestKey{}, true)
	}
	request := connect.NewRequest(&pb.SnapshotRequest{
		RequiredFormat:       format,
		NamespaceFormat:      namespace,
		MaxFrameBytes:        uint32(min(uint64(limits.MaxFrameBytes), uint64(math.MaxUint32))),
		ReceiptOriginSection: receiptOrigins,
		GraphOriginSection:   graphOrigins,
	})
	if tailReservation != "" {
		request.Header().Set(snapshotTailHeader, tailReservation)
	}
	stream, err := cli.Snapshot(ctx, request)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()

	started := time.Now()
	tail := &snapshotTailStream{stream: stream, require: tailReservation != ""}
	result, err := installSnapshot(ctx, installer, &namespaceSnapshotStream{
		stream: tail, format: namespace, receiptOriginSection: receiptOrigins, graphOriginSection: graphOrigins,
	})
	if err != nil {
		return err
	}
	return afterInstall(ctx, installedPeerSnapshot{SnapshotInstallResult: result, baseURL: baseURL, tail: tail.token, started: started})
}
