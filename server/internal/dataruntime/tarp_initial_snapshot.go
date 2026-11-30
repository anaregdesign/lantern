package dataruntime

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/replication"
)

var errGraphSnapshotNeedsMerge = errors.New("GraphOnly Snapshot requires a causal merge")

type initialTarpGraphSnapshot struct {
	at       time.Time
	deadline time.Time
	rows     *graphstore.Rows[string, *pb.Vertex]
	target   *graphstore.Generation
	stage    *graphcache.InitialGraphSnapshot[string, *pb.Vertex]
	graph    *graphcache.GraphCache[string, *pb.Vertex]
}

// begin runs under the application publication gate, so an active write
// cannot race the emptiness proof and the reservation of a hidden generation.
func (i *initialTarpGraphSnapshot) begin(ctx context.Context, db *graphstore.DB) error {
	i.at = time.Now()
	if !i.deadline.IsZero() && !i.at.Before(i.deadline) {
		return errGraphSnapshotNeedsMerge
	}
	view, err := db.Read()
	if err != nil {
		return err
	}
	empty, err := view.Rows().EmptyGraph(ctx)
	if err = errors.Join(err, view.Close()); err != nil {
		return err
	}
	if !empty {
		return errGraphSnapshotNeedsMerge
	}
	target, err := db.BeginGeneration()
	if err != nil {
		return err
	}
	stage, eligible, err := graphcache.BeginInitialGraphSnapshot(ctx, i.rows, target, i.at)
	if err != nil || !eligible {
		target.Abort()
		if err != nil {
			return err
		}
		return errGraphSnapshotNeedsMerge
	}
	i.target, i.stage = target, stage
	return nil
}

// InstallInitialGraphSnapshot stages an eligible sealed image directly when
// the receiver has no physical graph state. Other verified images use causal
// merge replay. The application clock sample governs the entire hidden cut.
func (s *Executor) InstallInitialGraphSnapshot(ctx context.Context, source *replication.InitialGraphSnapshotSource) (installed bool, searchIndexErr, err error) {
	if s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() || !s.runtime.graph.SupportsMutationStaging() {
		return false, nil, nil
	}
	if err := source.Check(); err != nil {
		return false, nil, err
	}
	header := source.Header()
	if header.GetNamespaceFormat() != s.namespaceFormat {
		return false, nil, nil
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		return false, nil, err
	}
	initial := &initialTarpGraphSnapshot{deadline: source.EarliestDeadline(), rows: rows}
	finish, err := s.beginSnapshotInstallChecked(ctx, source.Check, initial)
	if errors.Is(err, errGraphSnapshotNeedsMerge) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer initial.target.Abort()
	defer func() {
		if finish != nil {
			_ = finish(false)
		}
	}()
	if err := source.Replay(initial.stage.VertexCausalBarrier, initial.stage.EdgeCausalBarrier, initial.stage.Vertex, initial.stage.Edge); err != nil {
		return false, nil, err
	}
	if err := initial.stage.Finish(); err != nil {
		return false, nil, err
	}
	initial.graph = s.runtime.graph.NewStorageSnapshotCandidate()
	searchIndexErr, err = initial.graph.RestoreStagedGraphOnlyStorage(ctx, rows, initial.target, initial.at)
	if err != nil {
		return false, nil, err
	}
	if err := source.Check(); err != nil {
		return false, nil, err
	}
	if err := s.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), hlcFromProto(header.GetCutoffHlc())); err != nil {
		return false, nil, err
	}
	complete := finish
	finish = nil
	if err := complete(true); err != nil {
		return false, nil, err
	}
	return true, searchIndexErr, nil
}
