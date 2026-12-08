package dataruntime

import (
	"github.com/anaregdesign/lantern/core/graph"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
)

const (
	illuminateDecodedVertexShellBytes = 512
	illuminateWireItemShellBytes      = 1 << 10
)

// Illuminate keeps the live decoded Vertex values on the traversal result.
// The reduction and namespace boundary share their scalar payload bytes.
type illuminateMaterialization struct {
	reserve        requestbudget.ResponseMaterialization
	vertexBytes    uint64
	workspaceBytes uint64
	resultBytes    uint64
	reductionBytes uint64
}

func (m *illuminateMaterialization) reserveVertex(encodedBytes uint64) error {
	const factor = vertexRetainedFactor + vertexFetchFactor
	return m.reserve(m.vertexBytes + m.workspaceBytes + illuminateDecodedVertexShellBytes + factor*encodedBytes)
}

func (m *illuminateMaterialization) retainVertex(encodedBytes uint64) {
	m.vertexBytes += illuminateDecodedVertexShellBytes + vertexRetainedFactor*encodedBytes
}

func (m *illuminateMaterialization) reserveWorkspace(peak, retained uint64) error {
	if err := m.reserve(m.vertexBytes + peak); err != nil {
		return err
	}
	m.workspaceBytes = retained
	return nil
}

func (m *illuminateMaterialization) retainWorkspaceResult(bytes uint64) {
	m.workspaceBytes, m.resultBytes = bytes, bytes
}

func (m *illuminateMaterialization) reserveReduction(bytes uint64) error {
	// The solver borrows the already charged detached input. Its graph
	// topology and scratch can coexist with that input and the expiry index.
	return m.reserve(m.vertexBytes + m.resultBytes + bytes)
}

func (m *illuminateMaterialization) reserveGraph(result *graph.Graph[string, *pb.Vertex]) (uint64, error) {
	items := uint64(len(result.Vertices))
	for _, heads := range result.Edges {
		items += uint64(len(heads))
	}
	// Keep the conservative detached input and reduction result quote plus
	// the shape's protobuf and namespace shells. Vertex bodies count once.
	bytes := m.vertexBytes + m.resultBytes + m.reductionBytes + vertexPositionBytes + illuminateWireItemShellBytes*items
	return bytes, m.reserve(bytes)
}
