package requestbudget

import "context"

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
