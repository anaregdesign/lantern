package rpcwire

import "context"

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
