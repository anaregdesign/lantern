package rpcwire

import (
	"context"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
)

// ResponseMaterializationOption lends the current request owner's reservation
// to a selected Connect handler after its transport admission.
func ResponseMaterializationOption(lend func(context.Context) (func(uint64) error, error)) connect.HandlerOption {
	return ResponseWorkspaceOption(func(ctx context.Context) (func(uint64) error, requestbudget.ResponseWorkspace, error) {
		reserve, err := lend(ctx)
		return reserve, requestbudget.ResponseWorkspace{}, err
	})
}

// ResponseWorkspaceOption lends the admitted request's response and working
// byte reservations through the existing public response interceptor.
func ResponseWorkspaceOption(lend func(context.Context) (func(uint64) error, requestbudget.ResponseWorkspace, error)) connect.HandlerOption {
	return connect.WithInterceptors(responseMaterializationInterceptor{lend: lend})
}

type responseMaterializationInterceptor struct {
	lend func(context.Context) (func(uint64) error, requestbudget.ResponseWorkspace, error)
}

func (i responseMaterializationInterceptor) withReservation(ctx context.Context) (context.Context, error) {
	reserve, workspace, err := i.lend(ctx)
	if err != nil {
		return nil, ContextError(err)
	}
	if hold := workspace.Reserve; hold != nil {
		workspace.Reserve = func(bytes uint64) error { return ContextError(hold(bytes)) }
	}
	return requestbudget.WithResponseWorkspace(ctx, func(bytes uint64) error {
		return ContextError(reserve(bytes))
	}, workspace), nil
}

func (i responseMaterializationInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ctx, err := i.withReservation(ctx)
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (i responseMaterializationInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i responseMaterializationInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := i.withReservation(ctx)
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
