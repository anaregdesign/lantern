package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

// fakeService satisfies the backup Service: BackupSnapshot emits a fixed
// frame list; RestoreVertices / RestoreEdges record what restore replayed.
func TestBackupperUsesExactExecutorIdentity(t *testing.T) {
	primary := dataruntime.NewExecutor(graphcache.NewGraphCache[string, *pb.Vertex](time.Hour))
	owner := NewGraphStore(primary, nil, Config{Interval: time.Hour}, nil, nil)
	var absent *Backupper
	if !owner.UsesExecutor(primary) || owner.UsesExecutor(nil) || absent.UsesExecutor(primary) {
		t.Fatal("backup executor identity was not retained")
	}
	foreign := dataruntime.NewExecutor(graphcache.NewGraphCache[string, *pb.Vertex](time.Hour))
	if owner.UsesExecutor(foreign) || NewGraphStore(nil, nil, Config{}, nil, nil).UsesExecutor(primary) {
		t.Fatal("foreign backup service certified as the mounted executor")
	}
}

type cancelPeriodicBackupAudit struct {
	bytes.Buffer
	cancel       context.CancelFunc
	afterCopy    bool
	starts       int
	publications int
}

func (a *cancelPeriodicBackupAudit) Write(record []byte) (int, error) {
	if bytes.Contains(record, []byte(`"msg":"backup: private graph storage backup started"`)) {
		a.starts++
		if !a.afterCopy {
			a.cancel()
		}
	}
	if bytes.Contains(record, []byte(`"msg":"backup: wrote private graph storage recovery point","source":"periodic"`)) {
		a.publications++
		if a.afterCopy {
			a.cancel()
		}
	}
	return a.Buffer.Write(record)
}

func TestBackupperRunBudgetedPeriodicAndShutdown(t *testing.T) {
	for _, tc := range []struct {
		name         string
		publications int
	}{
		{name: "cancel periodic"},
		{name: "publish periodic", publications: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t.TempDir())
			cfg.Interval = 10 * time.Millisecond
			cfg.NamespaceFormat = keyspace.Version
			b := testBackupper(t, cfg)
			budget := scratch.NewVolumeBudget(1 << 20)
			if err := b.graphStore.SetVolumeBudget(budget); err != nil {
				t.Fatal(err)
			}
			if _, err := b.svc.Public().PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "scheduled"}}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			audit := &cancelPeriodicBackupAudit{cancel: cancel, afterCopy: tc.publications != 0}
			b.logger = slog.New(slog.NewJSONHandler(audit, nil))
			if err := b.Run(ctx); err != nil {
				t.Fatal(err)
			}
			if audit.starts != 1 || audit.publications != tc.publications ||
				!bytes.Contains(audit.Bytes(), []byte(`"msg":"backup: wrote private graph storage recovery point","source":"shutdown"`)) {
				t.Fatalf("scheduled backup did not leave the expected witnesses:\n%s", audit.String())
			}
			points, err := b.graphPoints(t.Context())
			if err != nil || len(points) != tc.publications+1 || budget.Observe() != (scratch.VolumeObservation{}) {
				t.Fatalf("scheduled points = %v, %v, budget %+v", points, err, budget.Observe())
			}
			for _, point := range points {
				path := filepath.Join(cfg.Dir, point.name)
				cut, raw, _, err := loadGraphPoint(t.Context(), path, cfg.InstanceID, point.id, cfg.NamespaceFormat)
				if err != nil || cut.Application.LocalSeq != 1 {
					t.Fatalf("scheduled point missed the accepted cut: %+v, %v", cut, err)
				}
				target := filepath.Join(t.TempDir(), "restored")
				if err := RestoreGraphStore(t.Context(), path, target, cfg.InstanceID, b.graphStore.NodeID(), sha256.Sum256(raw)); err != nil {
					t.Fatalf("restore scheduled point: %v", err)
				}
			}
		})
	}
}

func TestPhysicalBackupAttemptQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := testBackupper(t, testConfig(t.TempDir()))
		if err := b.acquireAttempt(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		active := true
		defer func() {
			if active {
				b.releaseAttempt()
			}
		}()
		waitCtx, cancelWait := context.WithCancel(t.Context())
		defer cancelWait()
		canceled := make(chan error, 1)
		go func() { canceled <- b.RetryRetention(waitCtx) }()
		synctest.Wait()
		if len(b.waiter) != 1 || len(b.attempt) != 1 {
			t.Fatal("retention retry did not wait for the active attempt")
		}
		if stats, err := b.BackupNow(t.Context()); stats != (Stats{}) || !errors.Is(err, ErrProductionBusy) {
			t.Fatalf("overflow BackupNow = %+v, %v", stats, err)
		}
		if preview, err := b.PreviewRetention(t.Context(), 1); preview.Complete || !errors.Is(err, ErrProductionBusy) {
			t.Fatalf("overflow retention preview = %+v, %v", preview, err)
		}
		cancelWait()
		if err := <-canceled; !errors.Is(err, context.Canceled) || len(b.waiter) != 0 || len(b.attempt) != 1 {
			t.Fatalf("canceled retention waiter = %v", err)
		}
		if err := b.RetryRetention(waitCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("previously canceled request = %v", err)
		}

		type backupResult struct {
			stats Stats
			err   error
		}
		manualCtx, cancelManual := context.WithCancel(t.Context())
		defer cancelManual()
		manual := make(chan backupResult, 1)
		go func() {
			stats, err := b.BackupNow(manualCtx)
			manual <- backupResult{stats, err}
		}()
		synctest.Wait()
		shutdownCtx, cancelShutdown := context.WithCancel(t.Context())
		defer cancelShutdown()
		shutdown := make(chan backupResult, 1)
		go func() {
			stats, err := b.backupOnceWithSource(shutdownCtx, "shutdown")
			shutdown <- backupResult{stats, err}
		}()
		synctest.Wait()
		select {
		case got := <-shutdown:
			t.Fatalf("scheduled attempt left the caller queue early: %+v", got)
		default:
		}
		if err := b.RetryRetention(t.Context()); !errors.Is(err, ErrProductionBusy) {
			t.Fatalf("overflow retention retry = %v", err)
		}
		b.releaseAttempt()
		active = false
		manualResult, shutdownResult := <-manual, <-shutdown
		if manualResult.err != nil || shutdownResult.err != nil || manualResult.stats.PointID == 0 ||
			shutdownResult.stats.PointID == 0 || shutdownResult.stats.PointID == manualResult.stats.PointID {
			t.Fatalf("admitted manual and shutdown attempts = %+v, %+v", manualResult, shutdownResult)
		}
		if preview, err := b.PreviewRetention(t.Context(), 1); err != nil || !preview.Complete || preview.ValidBackups != 2 {
			t.Fatalf("retention preview after both releases = %+v, %v", preview, err)
		}
	})
}
