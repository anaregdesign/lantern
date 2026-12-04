package rpcwire

import (
	"context"

	"connectrpc.com/connect"
)

// ResponseMaterialization reserves the attempt's cumulative working bytes
// before building a response. The transport keeps its high-water reservation
// through handler return, including across discarded read attempts.
type ResponseMaterialization func(bytes uint64) error

// ResponseWorkspace holds a request's cumulative materialization high water
// during one read. Finish keeps the already admitted detached response bytes
// and returns the unused workspace to the same transport pool. A failed read
// finishes with zero bytes. Only one reader owns this workspace at a time.
type ResponseWorkspace struct {
	Reserve ResponseMaterialization
	Finish  func(retained uint64) error
}

type responseMaterializationKey struct{}

type responseMaterializationAdmission struct {
	reserve   ResponseMaterialization
	workspace ResponseWorkspace
}

func WithResponseMaterialization(ctx context.Context, reserve ResponseMaterialization) context.Context {
	return WithResponseWorkspace(ctx, reserve, ResponseWorkspace{})
}

func WithResponseWorkspace(ctx context.Context, reserve ResponseMaterialization, workspace ResponseWorkspace) context.Context {
	return context.WithValue(ctx, responseMaterializationKey{}, responseMaterializationAdmission{reserve, workspace})
}

func ResponseMaterializationFrom(ctx context.Context) ResponseMaterialization {
	admission, _ := ctx.Value(responseMaterializationKey{}).(responseMaterializationAdmission)
	return admission.reserve
}

func ResponseWorkspaceFrom(ctx context.Context) ResponseWorkspace {
	admission, _ := ctx.Value(responseMaterializationKey{}).(responseMaterializationAdmission)
	return admission.workspace
}

// ResponseMaterializationOption lends the current request owner's reservation
// to a selected Connect handler after its transport admission.
func ResponseMaterializationOption(lend func(context.Context) (func(uint64) error, error)) connect.HandlerOption {
	return ResponseWorkspaceOption(func(ctx context.Context) (func(uint64) error, ResponseWorkspace, error) {
		reserve, err := lend(ctx)
		return reserve, ResponseWorkspace{}, err
	})
}

// ResponseWorkspaceOption lends the admitted request's response and working
// byte reservations through the existing public response interceptor.
func ResponseWorkspaceOption(lend func(context.Context) (func(uint64) error, ResponseWorkspace, error)) connect.HandlerOption {
	return connect.WithInterceptors(responseMaterializationInterceptor{lend: lend})
}

type responseMaterializationInterceptor struct {
	lend func(context.Context) (func(uint64) error, ResponseWorkspace, error)
}

func (i responseMaterializationInterceptor) withReservation(ctx context.Context) (context.Context, error) {
	reserve, workspace, err := i.lend(ctx)
	if err != nil {
		return nil, ContextError(err)
	}
	if hold := workspace.Reserve; hold != nil {
		workspace.Reserve = func(bytes uint64) error { return ContextError(hold(bytes)) }
	}
	return WithResponseWorkspace(ctx, func(bytes uint64) error {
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
