package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/tarp"
)

func TestTarpGenerationDigestWithGraphComparison(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stage := func(gen uint64, w graphstore.Writer, first, service string) error {
		w.Put(append(graphstore.ServicePrefix(gen), 1), []byte(service))
		return errors.Join(rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{Value: first}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{Value: "after the mismatch"}))
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return stage(gen, w, "same Graph", "active service")
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	previous := [32]byte{0x23}
	check := func(first, service string, expectEqual bool) [32]byte {
		t.Helper()
		if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
			return stage(gen, w, first, service)
		}); err != nil {
			t.Fatal(err)
		}
		var result [32]byte
		if err := target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
			want, plainEqual, err := tarpGenerationDigest(ctx, staged, previous, nil, nil)
			if err != nil || plainEqual {
				t.Fatalf("plain digest = %x/%t/%v", want, plainEqual, err)
			}
			got, equal, err := tarpGenerationDigest(ctx, staged, previous, &active, nil)
			if err != nil || equal != expectEqual || got != want {
				t.Fatalf("digest with Graph comparison = %x/%t/%v, want %x/%t", got, equal, err, want, expectEqual)
			}
			result = got
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := check("same Graph", "staged service", true)
	if next := check("same Graph", "changed staged service", true); next == before {
		t.Fatal("changing a service record did not change the digest")
	}
	check("first Graph row differs", "changed staged service", false)
}

func TestTarpReceiptBaselineRejectsIncompleteHiddenGraphBeforeMarker(t *testing.T) {
	ctx := t.Context()
	config := baselineRuntimeTestConfig("")
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, executor := openTarpReceiptTestRuntime(t, t.TempDir(), config, true)
	target, err := runtime.GraphStore().BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	before, hadEntries := runtime.log.LastSeq()
	generation := runtime.receipt.generation
	projection := snapshotProjectionSelection{method: snapshotProjectionDetached}
	projection.bind(target, 0)
	err = executor.publishTarpReceiptBaseline(ctx, &tarpReceiptInstall{projection: projection}, receiptBaselineMarker{}, nil, nil)
	var rejected *mutationlog.DefiniteWALAbort
	if !errors.As(err, &rejected) || !errors.Is(err, graphstore.ErrInvalidRow) || receiptBaselineCommitRequiresReopen(err) {
		t.Fatalf("incomplete hidden graph = %v", err)
	}
	if after, present := runtime.log.LastSeq(); after != before || present != hadEntries || runtime.receipt.generation != generation {
		t.Fatal("rejected graph advanced the log or receipt generation")
	}
	target.Abort()
	if err := executor.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatalf("valid receipt baseline after rejection = %v", err)
	}
}

func TestReceiptGraphReuseProbeError(t *testing.T) {
	ctx := t.Context()
	unavailable := fmt.Errorf("sealed row: %w", errors.Join(tarp.ErrDataUnavailable, tarp.ErrCorrupt))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	expired, cancelDeadline := context.WithDeadline(ctx, time.Unix(1, 0))
	defer cancelDeadline()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		err     error
		latched error
		want    error
	}{
		{name: "localized unavailable DATA declines reuse", ctx: ctx, err: unavailable},
		{name: "corrupt unrelated to localized DATA", ctx: ctx, err: tarp.ErrCorrupt, want: tarp.ErrCorrupt},
		{name: "unhealthy database", ctx: ctx, err: errors.Join(tarp.ErrUnhealthy, unavailable), want: tarp.ErrUnhealthy},
		{name: "latched serving storage fault", ctx: ctx, err: unavailable, latched: unavailable, want: unavailable},
		{name: "wrapped cancellation", ctx: ctx, err: errors.Join(context.Canceled, unavailable), want: context.Canceled},
		{name: "wrapped deadline", ctx: ctx, err: errors.Join(context.DeadlineExceeded, unavailable), want: context.DeadlineExceeded},
		{name: "caller canceled", ctx: canceled, err: unavailable, want: context.Canceled},
		{name: "caller deadline elapsed", ctx: expired, err: unavailable, want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := &tarpRelay{}
			if tc.latched != nil {
				relay.replayReadFault.Store(&tc.latched)
			}
			executor := &Executor{runtime: &ServingRuntime{tarp: relay}}
			if err := executor.snapshotGraphReuseProbeError(tc.ctx, tc.err); !errors.Is(err, tc.want) {
				t.Fatalf("reuse-probe error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestReusableReceiptGraphRequiresStagedMetadata(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	write := func(gen uint64, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, "same", graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: "same"}})
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return write(gen, w)
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(write); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
		equal, err := staged.EqualGraph(ctx, active)
		if err != nil || !equal {
			t.Fatalf("incomplete physical Graph rows = %t/%v, want equality", equal, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Missing mandatory staged projections must stop the attempt before the
	// optional serving-descriptor certification runs.
	executor := &Executor{}
	if proof, err := executor.reusableReceiptGraph(ctx, rows, target, time.Now(), false); proof != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("reuse of incomplete matching Graph rows = %v/%v", proof, err)
	}
}
