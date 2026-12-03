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
	"github.com/anaregdesign/lantern/server/service"
)

type peerSnapshotRequestKey struct{}

type peerSnapshotRequest struct {
	transport   *http.ResponseController
	release     func()
	boundedRead bool
	closeHTTP1  func()
}

func (r *peerSnapshotRequest) refuseBody() {
	if r.closeHTTP1 != nil {
		r.closeHTTP1()
	}
	_ = r.transport.SetReadDeadline(time.Now())
}

func peerReplicationHandler(replication *dataruntime.Replication, options ...connect.HandlerOption) (string, http.Handler) {
	options = append(slices.Clone(options), connect.WithInterceptors(peerSnapshotAdmission{replication: replication}))
	path, handler := graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(replication), options...)
	return path, http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != graphv1connect.LanternReplicationServiceSnapshotProcedure {
			handler.ServeHTTP(w, request)
			return
		}
		owner := &peerSnapshotRequest{transport: http.NewResponseController(w)}
		if request.ProtoMajor == 1 {
			owner.closeHTTP1 = func() {
				w.Header().Set("Connection", "close")
				owner.boundedRead = false
			}
		}
		defer func() {
			// Connect can close or drain the request body after its
			// interceptor returns. Keep the deadline through that step.
			if owner.boundedRead {
				_ = owner.transport.SetReadDeadline(time.Time{})
			}
			if owner.release != nil {
				owner.release()
			}
		}()
		ctx := context.WithValue(request.Context(), peerSnapshotRequestKey{}, owner)
		handler.ServeHTTP(w, request.WithContext(ctx))
	})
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
		owner.release = release
		owner.boundedRead = true

		// Connect invokes the streaming interceptor before receiving the
		// unary request. Its context includes the original peer authority
		// and any earlier client deadline.
		interrupted := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(interrupted)
			if ctx.Err() != context.DeadlineExceeded {
				_ = owner.transport.SetReadDeadline(time.Now())
			}
		})
		defer func() {
			if !stop() {
				<-interrupted
			}
		}()
		err = next(ctx, conn)
		if err != nil && owner.closeHTTP1 != nil && (ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded)) {
			owner.closeHTTP1()
		}
		return err
	}
}
