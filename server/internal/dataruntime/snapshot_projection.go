package dataruntime

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type snapshotProjectionMethod uint8

const (
	snapshotProjectionLiveReplay snapshotProjectionMethod = iota
	snapshotProjectionDetached
	snapshotProjectionSelectedRebuild
	snapshotProjectionReceiptSelectedRebuild
	snapshotProjectionEquivalent
	snapshotProjectionVertexReplacement
	snapshotProjectionEdgeInsertion
	snapshotProjectionSourceAppends
	snapshotProjectionEdgeFold
	snapshotProjectionCoveredAdds
	snapshotProjectionReceiptReset
	snapshotProjectionReceiptVertexReset
	snapshotProjectionReceiptEdgeRemoval
)

// snapshotProjectionSelection carries one prepared projection and the exact
// hidden generation it was chosen for. A cold certificate was checked at
// that generation's reserved active cut. Publish rechecks the reserved
// revision under the Tarp writer gate before the selector callback.
type snapshotProjectionSelection struct {
	target                             *graphstore.Generation
	activeGeneration, stagedGeneration uint64
	method                             snapshotProjectionMethod
	candidate                          *graphcache.GraphCache[string, *pb.Vertex]
	sealedDetached                     *graphcache.GraphOnlyDetachedProjection[string, *pb.Vertex]
	rebuildAt                          time.Time
	replayVertices                     *graphcache.GraphOnlyReplayVertexProjection[string, *pb.Vertex]
	coldBase                           *graphcache.ColdVertexSnapshotBase
	vertexReplacement                  *graphstore.GraphVertexReplacement[string]
	edgeInsertion                      *graphstore.SnapshotEdgeInsertions[string]
	sparseEdgeInsertion                *graphcache.SparseSnapshotEdgeInsertion[string, *pb.Vertex]
	edgeReset                          *graphcache.SnapshotEdgeResetReuse[string, *pb.Vertex]
	edgeRemoval                        *graphstore.SnapshotEdgeRemoval[string]
	appends                            *graphcache.SnapshotAddedSourceReuse[string, *pb.Vertex]
	beginEdgeFold                      func() (func(bool), error)
	coveredAdds                        *graphcache.CoveredSnapshotAddReuse
}

func (p *snapshotProjectionSelection) bind(target *graphstore.Generation, active uint64) {
	p.target = target
	p.activeGeneration, p.stagedGeneration = active, target.ID()
}

func (p snapshotProjectionSelection) reusesDescriptors() bool {
	return p.method >= snapshotProjectionEquivalent
}

func (p snapshotProjectionSelection) matchesCuts(active, staged uint64) bool {
	// Detached Receipt staging has no cold preimage. Its relay inspection
	// still checks the active generation independently at publication.
	return staged == p.stagedGeneration && (active == p.activeGeneration ||
		p.method == snapshotProjectionDetached && p.activeGeneration == 0)
}

// snapshotProjectionStage adapts the existing WholeState and standalone
// fold owners. Both keep the selected change private until commit.
type snapshotProjectionStage struct {
	finish  func(bool)
	rebuild *graphcache.SelectedStorageRebuild[string, *pb.Vertex]
}

func (s *snapshotProjectionStage) commit() {
	if s != nil {
		s.finish(true)
	}
}

func (s *snapshotProjectionStage) abort() {
	if s != nil {
		s.finish(false)
	}
}

func (p snapshotProjectionSelection) begin(ctx context.Context, runtime *ServingRuntime) (*snapshotProjectionStage, error) {
	if p.target == nil || p.target.Database() != runtime.GraphStore() || p.target.ID() != p.stagedGeneration ||
		p.reusesDescriptors() && (p.coldBase == nil || p.activeGeneration == 0) {
		return nil, graphstore.ErrGenerationChanged
	}
	if p.method == snapshotProjectionLiveReplay {
		if p.replayVertices == nil {
			return nil, nil
		}
		stage, err := p.replayVertices.Begin(runtime.graph, p.target)
		return prepareSnapshotSelectedRebuild(stage, err)
	}
	switch p.method {
	case snapshotProjectionSelectedRebuild:
		if runtime.ReceiptsEnabled() {
			return nil, graphstore.ErrGenerationChanged
		}
		stage, err := runtime.graph.BeginSelectedGraphOnlyStorageRebuild(p.coldBase, p.target, p.rebuildAt)
		return prepareSnapshotSelectedRebuild(stage, err)
	case snapshotProjectionReceiptSelectedRebuild:
		if !runtime.ReceiptsEnabled() || p.candidate == nil {
			return nil, graphstore.ErrGenerationChanged
		}
		runtime.configureCandidateOperationalPolicy(p.candidate)
		stage, err := runtime.graph.BeginSelectedReceiptStorageRebuild(p.candidate, p.coldBase, p.target, p.rebuildAt)
		return prepareSnapshotSelectedRebuild(stage, err)
	case snapshotProjectionEquivalent:
		if p.candidate == nil {
			return nil, nil
		}
	case snapshotProjectionEdgeFold:
		return beginSnapshotEdgeFold(p.beginEdgeFold)
	case snapshotProjectionCoveredAdds:
		if p.coveredAdds == nil {
			return nil, graphstore.ErrGenerationChanged
		}
		return beginSnapshotEdgeFold(p.coveredAdds.Begin)
	}
	if p.candidate == nil {
		return nil, graphstore.ErrGenerationChanged
	}

	// A managed operational generation can change while staging the
	// detached image. Rebind local policy under the final serving cut.
	runtime.configureCandidateOperationalPolicy(p.candidate)
	var stage *graphcache.WholeStateInstall[string, *pb.Vertex]
	var err error
	switch p.method {
	case snapshotProjectionDetached:
		if p.sealedDetached != nil {
			if runtime.ReceiptsEnabled() {
				return nil, graphstore.ErrGenerationChanged
			}
			projection, err := p.sealedDetached.Begin(runtime.graph, p.target)
			return prepareSnapshotSelectedRebuild(projection, err)
		}
		if !runtime.ReceiptsEnabled() || p.candidate.StorageBoundTo(p.target.Database()) {
			stage, err = runtime.graph.BeginRestoredStorageGenerationInstall(p.candidate, p.target)
		} else {
			stage, err = runtime.graph.BeginWholeStateInstall(p.candidate)
		}
	case snapshotProjectionEquivalent:
		stage, err = runtime.graph.BeginEquivalentStorageGenerationInstall(p.candidate, p.coldBase)
	case snapshotProjectionVertexReplacement:
		stage, err = runtime.graph.BeginVertexReplacementStorageGenerationInstall(p.candidate, p.coldBase, p.vertexReplacement, p.appends)
	case snapshotProjectionEdgeInsertion:
		if p.sparseEdgeInsertion != nil {
			stage, err = p.sparseEdgeInsertion.Begin(ctx, runtime.graph, p.candidate, p.target, p.edgeInsertion)
		} else {
			stage, err = runtime.graph.BeginSnapshotGraphEditsStorageGenerationInstall(p.candidate, p.coldBase, p.vertexReplacement, p.edgeInsertion, p.appends)
		}
	case snapshotProjectionSourceAppends:
		stage, err = runtime.graph.BeginStorageGenerationInstallWithSourceAppends(p.candidate, p.coldBase, p.appends)
	case snapshotProjectionReceiptReset:
		stage, err = runtime.graph.BeginStorageGenerationInstallWithEdgeReset(p.candidate, p.coldBase, p.edgeReset)
	case snapshotProjectionReceiptVertexReset:
		stage, err = runtime.graph.BeginVertexReplacementStorageGenerationInstallWithEdgeReset(p.candidate, p.coldBase, p.vertexReplacement, p.edgeReset)
	case snapshotProjectionReceiptEdgeRemoval:
		stage, err = runtime.graph.BeginSnapshotEdgeRemovalStorageGenerationInstall(ctx, p.candidate, p.coldBase, p.edgeRemoval)
	default:
		return nil, errors.New("service: unknown Snapshot projection method")
	}
	return prepareSnapshotWholeState(stage, err)
}

func prepareSnapshotSelectedRebuild(stage *graphcache.SelectedStorageRebuild[string, *pb.Vertex], err error) (*snapshotProjectionStage, error) {
	if err != nil {
		return nil, err
	}
	return &snapshotProjectionStage{
		finish: func(selected bool) {
			if !selected {
				stage.Abort()
			}
		},
		rebuild: stage,
	}, nil
}

func prepareSnapshotWholeState(stage *graphcache.WholeStateInstall[string, *pb.Vertex], err error) (*snapshotProjectionStage, error) {
	if err != nil {
		return nil, err
	}
	return &snapshotProjectionStage{finish: func(selected bool) {
		if selected {
			stage.CommitStorageGeneration()
		} else {
			stage.Abort()
		}
	}}, nil
}

func beginSnapshotEdgeFold(begin func() (func(bool), error)) (*snapshotProjectionStage, error) {
	if begin == nil {
		return nil, graphstore.ErrGenerationChanged
	}
	finish, err := begin()
	if err != nil {
		return nil, err
	}
	if finish == nil {
		return nil, graphstore.ErrGenerationChanged
	}
	return &snapshotProjectionStage{finish: finish}, nil
}
