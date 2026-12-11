package provider

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/replication"
)

// PeerPlaneServer owns only the dedicated workload listener. Public API and
// public credentials are absent from its mux in both authentication modes.
type PeerPlaneServer struct {
	server             *http.Server
	listener           net.Listener
	closeSnapshotTails func()
	authorArtifact     *replication.AuthorSnapshotArtifactPublication
}

func NewPeerPlaneServer(config PeerPlaneConfig, peer *PeerIdentityRuntime, service *dataruntime.Replication, limits NetConfig, logger *slog.Logger, certified runtimeCertified, launch *listenerlaunch.Owner) (*PeerPlaneServer, func(), error) {
	if !certified.valid || certified.replication != service || certified.replicationSendMaxBytes != limits.MaxSendMsgBytes {
		return nil, nil, errors.New("private listener requires the exact certified replication service and frame limit")
	}
	closeTails := func() {
		if service != nil {
			service.CloseSnapshotTails()
		}
	}
	if config.ListenAddress == "" {
		if err := launch.NoPeer(); err != nil {
			return nil, nil, err
		}
		if peer != nil {
			return nil, nil, errors.New("private runtime without a configured listener")
		}
		return &PeerPlaneServer{closeSnapshotTails: closeTails}, closeTails, nil
	}
	if peer == nil || service == nil || peer.CheckWorkload(context.Background()) != nil {
		return nil, nil, errors.New("private listener requires certified workload and replication runtime")
	}
	namespace, dir, receipts, ok := service.CountedResumeProfile()
	if !ok || limits.MaxSendMsgBytes <= 0 {
		return nil, nil, errors.New("private replication requires a finite positive LANTERN_MAX_SEND_MSG_BYTES and a certified native Resume source")
	}
	resume := newPeerResumeUploadHandler(limits, namespace, dir, receipts, peer.store.FixedMemberCount(),
		certified.runtime.GraphStore().VolumeBudget(), service.SubscribeCounted)
	if resume.native == nil {
		return nil, nil, errors.New("private replication LANTERN_MAX_RECV_MSG_BYTES must fit a native Resume header and Origin row")
	}
	options := []connect.HandlerOption{connect.WithReadMaxBytes(limits.MaxRecvMsgBytes), connect.WithSendMaxBytes(limits.MaxSendMsgBytes), rpcwire.StrictJSONHandlerOption()}
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure, resume)
	options = append(options, connect.WithInterceptors(resume.advertise()))
	mux.Handle(peerReplicationHandler(service, limits.MaxRecvMsgBytes, peer.store.FixedMemberCount(), options...))
	authorArtifact, err := config.authorArtifact.prepare(context.Background(), peer, certified)
	if err != nil {
		return nil, nil, errors.Join(err, authorArtifact.Close())
	}
	if authorArtifact != nil {
		mux.Handle(replication.AuthorSnapshotArtifactProcedure, authorArtifact)
	}
	var listener net.Listener
	if launch != nil {
		listener, err = launch.Peer(config.ListenAddress)
	} else {
		listener, err = net.Listen("tcp", config.ListenAddress)
	}
	if err != nil {
		return nil, nil, errors.Join(err, authorArtifact.Close())
	}
	server := &http.Server{Handler: peer.ProtectPeerHTTPHandler(mux, options...), TLSConfig: peer.TLSConfig(), ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10}
	logger.Info("private workload listener configured", slog.String("addr", listener.Addr().String()))
	return &PeerPlaneServer{server: server, listener: listener, closeSnapshotTails: closeTails, authorArtifact: authorArtifact}, func() {
		closeTails()
		_ = listener.Close()
		_ = authorArtifact.Close()
	}, nil
}
func (p *PeerPlaneServer) Run(ctx context.Context) error {
	if p == nil || p.server == nil {
		<-ctx.Done()
		if p != nil && p.closeSnapshotTails != nil {
			p.closeSnapshotTails()
		}
		return nil
	}
	owned, cancelOwned := context.WithCancel(ctx)
	defer cancelOwned()
	// App cancels this owner after its readiness drain. Wake long-lived
	// subscriptions, then let Shutdown join their handlers before returning.
	p.server.BaseContext = func(net.Listener) context.Context { return owned }
	stopped := make(chan error, 1)
	go func() {
		<-owned.Done()
		if p.closeSnapshotTails != nil {
			p.closeSnapshotTails()
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := p.server.Shutdown(stopCtx)
		if err != nil {
			err = errors.Join(err, p.server.Close())
		}
		stopped <- err
	}()
	err := p.server.ServeTLS(p.listener, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		if ctx.Err() == nil {
			err = errors.New("private listener stopped without shutdown request")
		} else {
			err = nil
		}
	}
	cancelOwned()
	return errors.Join(err, <-stopped, p.authorArtifact.Close())
}
