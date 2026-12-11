package dataruntime

import (
	"context"

	"github.com/anaregdesign/lantern/core/graphstore"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
)

// A Tail pivot may have an unreadable Head. A fixed allowance covers the
// encoded key, tuple validation, and Tail prefix construction before the
// iterator probes any physical key. Hidden Head widths cannot change it.
const edgeTailPivotWork = uint64(6*tarpstorage.GraphMaxRecordBytes + vertexPositionBytes)

// projectedPageMaterialization covers borrowed ordered keys, fold workspace
// and the detached response kept through namespace mapping and HTTP encoding.
type projectedPageMaterialization struct {
	reserve     requestbudget.ResponseMaterialization
	finish      func(uint64) error
	retained    uint64
	rawEdgeWork uint64
	headWork    uint64
}

func (s *Executor) projectedPageRead(ctx context.Context) (func(context.Context, func(graphRead) error) error, *projectedPageMaterialization) {
	reserve := requestbudget.ResponseMaterializationFrom(ctx)
	if reserve == nil || s.runtime.GraphStore() == nil {
		return s.withBoundedRangeRead, nil
	}
	page := &projectedPageMaterialization{reserve: reserve}
	if workspace := requestbudget.ResponseWorkspaceFrom(ctx); workspace.Reserve != nil && workspace.Finish != nil {
		page.reserve, page.finish = workspace.Reserve, workspace.Finish
	}
	return func(ctx context.Context, visit func(graphRead) error) error {
		return s.withBoundedRangeRead(ctx, func(read graphRead) error {
			if read.cut == nil {
				return graphReadError(graphstore.ErrGenerationChanged)
			}
			// A retry discards the previous page. The HTTP owner retains
			// the largest reservation until the request finishes.
			page.retained = vertexPositionBytes
			page.headWork = 0
			if page.finish != nil {
				if err := page.reserve(page.retained); err != nil {
					return err
				}
			}
			read.projectedPage = page
			return visit(read)
		})
	}, page
}

func (s *Executor) withProjectedCountRows(ctx context.Context, visit func(graphRead) error) error {
	capture, work := s.projectedPageRead(ctx)
	err := capture(ctx, visit)
	// No key backing survives a count. The HTTP owner quotes the scalar
	// response separately; return the read credit after closing the cut.
	finishErr := work.settle(false)
	if err != nil {
		return err
	}
	return finishErr
}

func (p *projectedPageMaterialization) settle(keep bool) error {
	if p == nil || p.finish == nil {
		return nil
	}
	finish := p.finish
	p.finish = nil
	if keep {
		return finish(p.retained)
	}
	return finish(0)
}

func (p *projectedPageMaterialization) retain(keyBytes int, scratch uint64) error {
	if p == nil {
		return nil
	}
	next := p.retained + vertexPositionBytes + 2*uint64(keyBytes)
	if err := p.reserve(next + scratch); err != nil {
		return err
	}
	p.retained = next
	return nil
}

func (p *projectedPageMaterialization) reserveVertexKeyWork(encodedBytes int) error {
	// The borrowed Tarp key, decoded tuple, logical key and fixed header
	// can overlap until this row has been handled. Reuse the allowance for
	// the next row while the response portion remains charged.
	return p.reserve(p.retained + vertexPositionBytes + 4*uint64(encodedBytes))
}

func (p *projectedPageMaterialization) reserveScopedEdgeKeys() error {
	// Range admission can leave pair filters and Vertex grants to the
	// decoded pair check. Cover those Tail and Head keys before any probe.
	p.rawEdgeWork = 2 * edgeTailPivotWork
	return p.reserve(p.retained + p.rawEdgeWork)
}

func (p *projectedPageMaterialization) reserveEdgeTailWork(encodedBytes int) error {
	p.rawEdgeWork = vertexPositionBytes + 6*uint64(encodedBytes)
	p.headWork = 0
	return p.reserve(p.retained + p.rawEdgeWork)
}

func (p *projectedPageMaterialization) reserveEdgeHeadWork(encodedBytes int) error {
	p.headWork = vertexPositionBytes + 4*uint64(encodedBytes)
	return p.reserve(p.retained + p.rawEdgeWork + p.headWork)
}

func (p *projectedPageMaterialization) reserveEdgeFoldWork(encodedBytes int) error {
	// Canonical Source and endpoint reads reuse one row's workspace. Their
	// encoded key and value can coexist with the seek keys and decoded pair.
	return p.reserve(p.retained + p.rawEdgeWork + p.headWork + vertexPositionBytes + vertexFetchFactor*uint64(encodedBytes))
}

func (p *projectedPageMaterialization) retainEdge(keyBytes int) error {
	if p == nil {
		return nil
	}
	return p.retain(keyBytes, p.rawEdgeWork+p.headWork)
}

func (p *projectedPageMaterialization) reserveCursor(keyBytes int) error {
	if p == nil || keyBytes == 0 {
		return nil
	}
	// Budget escaped JSON, base64 and the mapped namespace envelope.
	next := p.retained + 64*(uint64(keyBytes)+32)
	if err := p.reserve(next); err != nil {
		return err
	}
	p.retained = next
	return nil
}
