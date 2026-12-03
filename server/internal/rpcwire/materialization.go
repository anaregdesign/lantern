package rpcwire

import (
	"context"

	"connectrpc.com/connect"
)

// ResponseMaterialization reserves the attempt's cumulative working bytes
// before building a response. The transport keeps its high-water reservation
// through handler return, including across discarded read attempts.
type ResponseMaterialization func(bytes uint64) error

type responseMaterializationKey struct{}

func WithResponseMaterialization(ctx context.Context, reserve ResponseMaterialization) context.Context {
	return context.WithValue(ctx, responseMaterializationKey{}, reserve)
}

func ResponseMaterializationFrom(ctx context.Context) ResponseMaterialization {
	reserve, _ := ctx.Value(responseMaterializationKey{}).(ResponseMaterialization)
	return reserve
}

// ResponseMaterializationOption lends the current request owner's reservation
// to a selected Connect handler after its transport admission.
func ResponseMaterializationOption(lend func(context.Context) (func(uint64) error, error)) connect.HandlerOption {
	return connect.WithInterceptors(responseMaterializationInterceptor{lend: lend})
}

type responseMaterializationInterceptor struct {
	lend func(context.Context) (func(uint64) error, error)
}

func (i responseMaterializationInterceptor) withReservation(ctx context.Context) (context.Context, error) {
	reserve, err := i.lend(ctx)
	if err != nil {
		return nil, ContextError(err)
	}
	return WithResponseMaterialization(ctx, func(bytes uint64) error {
		return ContextError(reserve(bytes))
	}), nil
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
