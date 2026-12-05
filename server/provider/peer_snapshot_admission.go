package provider

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/service"
)

type peerSnapshotRequestKey struct{}

type peerSnapshotRequest struct {
	transport   *http.ResponseController
	authority   context.Context
	finish      func()
	boundedRead bool
	closeHTTP1  func()
}

func (r *peerSnapshotRequest) refuseBody() {
	if r.closeHTTP1 != nil {
		r.closeHTTP1()
	}
	_ = r.transport.SetReadDeadline(time.Now())
}

const (
	// Ordinary Subscribe carries a small inline Origin vector or a local
	// tail position. Counted Resume owns large portable frontiers.
	peerSubscribeMaxRequestBytes = 16 << 10
	// Keep room for the worker and exact Snapshot tail while historical
	// replay owns its independently admitted pair of queues.
	peerSubscribeStreamsPerMember = 4
	// Status carries the namespace and at most one Origin ID.
	peerStatusMaxRequestBytes = 1 << 10
	// gRPC and gRPC-Web prepend one byte of flags and a four-byte length.
	peerStatusEnvelopeBytes = 5
	// The Pump and AntiEntropy may each observe the peer concurrently.
	peerStatusRequestsPerMember = 2
)

func peerReplicationHandler(replication *dataruntime.Replication, maxReadBytes, fixedMembers int, options ...connect.HandlerOption) (string, http.Handler) {
	statusMaxReadBytes := peerStatusMaxRequestBytes
	if maxReadBytes > 0 {
		statusMaxReadBytes = min(maxReadBytes, statusMaxReadBytes)
	}
	if fixedMembers <= 0 {
		fixedMembers = peerauth.MaxMembers
	}
	subscribeSlots := &peerStreamCapacity{
		streamsPerMember: make(map[[16]byte]int), maxStreams: peerSubscribeStreamsPerMember * fixedMembers,
		maxPerMember: peerSubscribeStreamsPerMember,
	}
	statusSlots := &peerStreamCapacity{
		streamsPerMember: make(map[[16]byte]int), maxStreams: peerStatusRequestsPerMember * fixedMembers,
		maxPerMember: peerStatusRequestsPerMember,
	}
	options = append(slices.Clone(options),
		connect.WithInterceptors(peerSnapshotAdmission{replication: replication}),
		connect.WithConditionalHandlerOptions(func(spec connect.Spec) []connect.HandlerOption {
			switch spec.Procedure {
			case graphv1connect.LanternReplicationServiceSubscribeProcedure:
				return []connect.HandlerOption{connect.WithReadMaxBytes(min(maxReadBytes, peerSubscribeMaxRequestBytes))}
			case graphv1connect.LanternReplicationServicePeerStatusProcedure:
				return []connect.HandlerOption{connect.WithReadMaxBytes(statusMaxReadBytes)}
			}
			return nil
		}),
	)
	path, handler := graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(replication), options...)
	errorWriter := connect.NewErrorWriter(options...)
	return path, http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			handler.ServeHTTP(w, request)
			return
		}
		switch request.URL.Path {
		case graphv1connect.LanternReplicationServiceSubscribeProcedure, graphv1connect.LanternReplicationServicePeerStatusProcedure:
			admission, ok := peerauth.AdmissionFromContext(request.Context())
			if !ok {
				refusePeerReplicationBody(w, request, errorWriter, connect.NewError(connect.CodeUnavailable, peerauth.ErrMembership))
				return
			}
			slots, exhausted := subscribeSlots, "private Subscribe stream capacity exhausted"
			status := request.URL.Path == graphv1connect.LanternReplicationServicePeerStatusProcedure
			if status {
				slots, exhausted = statusSlots, "private PeerStatus request capacity exhausted"
			}
			release := slots.reserveStream(admission.Member().ID)
			if release == nil {
				refusePeerReplicationBody(w, request, errorWriter, connect.NewError(connect.CodeResourceExhausted, errors.New(exhausted)))
				return
			}
			defer release()
			if status {
				// Connect bounds decode and decompression. Bound its
				// oversized-message drain as well.
				request.Body = http.MaxBytesReader(w, request.Body, int64(statusMaxReadBytes)+peerStatusEnvelopeBytes)
			}
			handler.ServeHTTP(w, request)
			return
		case graphv1connect.LanternReplicationServiceSnapshotProcedure:
		default:
			handler.ServeHTTP(w, request)
			return
		}
		owner := &peerSnapshotRequest{transport: http.NewResponseController(w), authority: request.Context()}
		if request.ProtoMajor == 1 {
			owner.closeHTTP1 = func() {
				w.Header().Set("Connection", "close")
				owner.boundedRead = false
			}
		}
		defer func() {
			if owner.finish != nil {
				owner.finish()
			}
		}()
		ctx := context.WithValue(request.Context(), peerSnapshotRequestKey{}, owner)
		handler.ServeHTTP(w, request.WithContext(ctx))
	})
}

func refusePeerReplicationBody(w http.ResponseWriter, request *http.Request, writer *connect.ErrorWriter, err error) {
	if request.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	_ = writer.Write(w, request, err)
}

type peerSnapshotAdmission struct {
	replication *dataruntime.Replication
}

func (a peerSnapshotAdmission) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc { return next }

func (a peerSnapshotAdmission) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (a peerSnapshotAdmission) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if conn.Spec().Procedure != graphv1connect.LanternReplicationServiceSnapshotProcedure {
			return next(ctx, conn)
		}
		owner, _ := ctx.Value(peerSnapshotRequestKey{}).(*peerSnapshotRequest)
		if owner == nil {
			return connect.NewError(connect.CodeUnavailable, errors.New("private Snapshot transport is unavailable"))
		}
		ctx, release, err := a.replication.ReserveSnapshotRequest(ctx)
		if err != nil {
			// Unadmitted request bytes cannot hold handler cleanup open.
			owner.refuseBody()
			return err
		}
		if release == nil {
			return next(ctx, conn)
		}
		deadline, ok := ctx.Deadline()
		if !ok || owner.transport.SetReadDeadline(deadline) != nil {
			release()
			owner.refuseBody()
			return connect.NewError(connect.CodeUnavailable, errors.New("private Snapshot read deadline is unavailable"))
		}
		owner.boundedRead = true

		// The Connect context supplies the earlier wire deadline. The
		// original peer authority can end early during terminal body
		// cleanup, which outlives the interceptor and its context.
		interrupted := make(chan struct{})
		stop := context.AfterFunc(owner.authority, func() {
			defer close(interrupted)
			if owner.authority.Err() != context.DeadlineExceeded {
				_ = owner.transport.SetReadDeadline(time.Now())
			}
		})
		owner.finish = func() {
			if !stop() {
				<-interrupted
			}
			if owner.boundedRead {
				_ = owner.transport.SetReadDeadline(time.Time{})
			}
			release()
		}
		err = next(ctx, conn)
		if err != nil && owner.closeHTTP1 != nil && (ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded)) {
			owner.closeHTTP1()
		}
		return err
	}
}
