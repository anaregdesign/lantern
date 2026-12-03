package replication

import (
	"context"
	"net/http"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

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
	namespace string, installer SnapshotInstaller, reserveTail bool,
	afterInstall func(context.Context, installedPeerSnapshot) error,
) error {
	baseURL, err := peerURL(addr, transport)
	if err != nil {
		return err
	}
	ctx, admittedClient := snapshotRequestContext(ctx, client, transport != nil && transport.approvedOrigin != nil)
	cli, maxFrameBytes, err := newSnapshotClient(admittedClient, baseURL, installer)
	if err != nil {
		return err
	}
	request := connect.NewRequest(&pb.SnapshotRequest{
		RequiredFormat: requiredSnapshotFormat(installer), NamespaceFormat: namespace, MaxFrameBytes: maxFrameBytes,
	})
	if reserveTail {
		request.Header().Set(snapshotTailHeader, "reserve")
	}
	stream, err := cli.Snapshot(ctx, request)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()

	started := time.Now()
	tail := &snapshotTailStream{stream: stream, require: reserveTail}
	result, err := installSnapshot(ctx, installer, &namespaceSnapshotStream{stream: tail, format: namespace})
	if err != nil {
		return err
	}
	return afterInstall(ctx, installedPeerSnapshot{SnapshotInstallResult: result, baseURL: baseURL, tail: tail.token, started: started})
}
