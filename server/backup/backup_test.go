package backup

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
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
	cancel context.CancelFunc
	starts int
}

func (a *cancelPeriodicBackupAudit) Write(record []byte) (int, error) {
	if bytes.Contains(record, []byte(`"msg":"backup: private graph storage backup started"`)) {
		a.starts++
		a.cancel()
	}
	return a.Buffer.Write(record)
}

func TestBackupperRunWritesShutdownPointAfterPeriodicCancel(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.Interval = 10 * time.Millisecond
	b := testBackupper(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	audit := &cancelPeriodicBackupAudit{cancel: cancel}
	b.logger = slog.New(slog.NewJSONHandler(audit, nil))
	if err := b.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if audit.starts != 1 || !bytes.Contains(audit.Bytes(), []byte(`"msg":"backup: wrote private graph storage recovery point","source":"shutdown"`)) {
		t.Fatalf("periodic cancellation did not leave a shutdown witness:\n%s", audit.String())
	}
	points, err := b.graphPoints(t.Context())
	if err != nil || len(points) != 1 {
		t.Fatalf("expected one shutdown point: %v, %v", points, err)
	}
	if _, _, _, err := loadGraphPoint(t.Context(), filepath.Join(cfg.Dir, points[0].name), cfg.InstanceID, points[0].id, cfg.NamespaceFormat); err != nil {
		t.Fatalf("shutdown point cannot be verified: %v", err)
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
