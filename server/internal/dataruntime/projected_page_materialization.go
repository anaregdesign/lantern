package dataruntime

import (
	"context"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
)

// projectedPageMaterialization covers the detached response keys and the
// objects that retain them through namespace mapping and HTTP encoding.
// GraphStore still owns each borrowed row and the ordered fold workspace.
type projectedPageMaterialization struct {
	reserve  requestbudget.ResponseMaterialization
	retained uint64
}

func (s *Executor) projectedPageRead(ctx context.Context) (func(context.Context, func(graphRead) error) error, *projectedPageMaterialization) {
	reserve := requestbudget.ResponseMaterializationFrom(ctx)
	if reserve == nil || s.runtime.GraphStore() == nil {
		return s.withGraphRows, nil
	}
	page := &projectedPageMaterialization{reserve: reserve}
	return func(ctx context.Context, visit func(graphRead) error) error {
		return s.withGraphRows(ctx, func(read graphRead) error {
			if read.cut == nil {
				return graphReadError(graphstore.ErrGenerationChanged)
			}
			// A retry discards the previous page. The HTTP owner retains
			// the largest reservation until the request finishes.
			page.retained = vertexPositionBytes
			read.projectedPage = page
			return visit(read)
		})
	}, page
}

func (p *projectedPageMaterialization) retain(keyBytes int) error {
	if p == nil {
		return nil
	}
	next := p.retained + vertexPositionBytes + 2*uint64(keyBytes)
	if err := p.reserve(next); err != nil {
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

func (p *projectedPageMaterialization) reserveCursor(keyBytes int) error {
	if p == nil || keyBytes == 0 {
		return nil
	}
	// Budget escaped JSON, base64 and the mapped namespace envelope.
	return p.reserve(p.retained + 64*(uint64(keyBytes)+32))
}
