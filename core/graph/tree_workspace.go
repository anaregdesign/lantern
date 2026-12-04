package graph

import (
	"context"
	"unsafe"
)

// TreeWorkspace borrows a caller's accounting for one detached tree reduction.
// Reserve receives the live scratch and result topology allowance together.
// Keys and Vertex payloads already owned by the input graph remain shared.
type TreeWorkspace struct {
	reserve func(uint64) error
	scratch uint64
	result  uint64
}

func NewTreeWorkspace(reserve func(uint64) error) *TreeWorkspace {
	if reserve == nil {
		return nil
	}
	return &TreeWorkspace{reserve: reserve}
}

// ResultBytes is the topology allowance retained after the solver returns.
func (w *TreeWorkspace) ResultBytes() uint64 {
	if w == nil {
		return 0
	}
	return w.result
}

func (w *TreeWorkspace) addScratch(bytes uint64) error {
	if w != nil {
		if err := w.reserve(w.scratch + w.result + bytes); err != nil {
			return err
		}
		w.scratch += bytes
	}
	return nil
}

func (w *TreeWorkspace) addResult(bytes uint64) error {
	if w != nil {
		if err := w.reserve(w.scratch + w.result + bytes); err != nil {
			return err
		}
		w.result += bytes
	}
	return nil
}

func (w *TreeWorkspace) scratchBytes() uint64 {
	if w == nil {
		return 0
	}
	return w.scratch
}

func (w *TreeWorkspace) resetScratch(bytes uint64) {
	if w != nil {
		w.scratch = bytes
	}
}

func (w *TreeWorkspace) releaseScratch(bytes uint64) {
	if w != nil {
		w.scratch -= bytes
	}
}

func treeSliceBytes[T any](n int) uint64 {
	var value T
	return uint64(n) * uint64(unsafe.Sizeof(value))
}

// Include map occupancy and transient table growth in each retained entry's
// allowance. String bytes and referenced values are shared with the input.
func treeMapEntryBytes[K comparable, V any]() uint64 {
	return 64 + 4*(treeSliceBytes[K](1)+treeSliceBytes[V](1))
}

func growTreeSlice[T any](values []T, w *TreeWorkspace) ([]T, error) {
	if w == nil || len(values) < cap(values) {
		return values, nil
	}
	capacity := max(1, 2*cap(values))
	if err := w.addScratch(treeSliceBytes[T](capacity)); err != nil {
		return nil, err
	}
	next := make([]T, len(values), capacity)
	copy(next, values)
	w.releaseScratch(treeSliceBytes[T](cap(values)))
	return next, nil
}

func newTreeResult[S comparable, T any](source *Graph[S, T], seed S, w *TreeWorkspace) (*Graph[S, T], error) {
	const graphBytes = 256
	if err := w.addResult(graphBytes + treeMapEntryBytes[S, T]()); err != nil {
		return nil, err
	}
	result := NewGraph[S, T]()
	result.PutVertex(seed, source.Vertices[seed])
	return result, nil
}

func (g *Graph[S, T]) addTreeVertex(key S, value T, w *TreeWorkspace) error {
	if err := w.addResult(treeMapEntryBytes[S, T]()); err != nil {
		return err
	}
	g.PutVertex(key, value)
	return nil
}

func (g *Graph[S, T]) addTreeEdge(tail, head S, weight float32, w *TreeWorkspace) error {
	bytes := treeMapEntryBytes[S, float32]()
	if g.Edges[tail] == nil {
		bytes += treeMapEntryBytes[S, map[S]float32]()
	}
	if err := w.addResult(bytes); err != nil {
		return err
	}
	g.PutEdge(tail, head, weight)
	return nil
}

// KeepTreeMembers copies membership for the input's disconnected Vertices.
// Vertex values remain shared with the detached source graph.
func (g *Graph[S, T]) KeepTreeMembers(ctx context.Context, source *Graph[S, T], w *TreeWorkspace) error {
	for key, value := range source.Vertices {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, present := g.Vertices[key]; !present {
			if err := g.addTreeVertex(key, value, w); err != nil {
				return err
			}
		}
	}
	return nil
}
