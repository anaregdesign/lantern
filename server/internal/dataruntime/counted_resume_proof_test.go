package dataruntime

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
)

func TestCountedNativeResumeProofTreatsLateEvictionAsTransient(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, _ := fixture.context(t, 0, 10*time.Second)
	rt, owner := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	target := hlc.NodeID{9}
	commitResumeTarget(t, owner, target, 1)
	anchor, err := captureCountedResumeCut(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	defer anchor.follower.Close()
	defer anchor.origins.close()
	for seq := uint64(2); seq <= rt.tarp.capacity+1; seq++ {
		commitResumeTarget(t, owner, target, seq)
	}
	upload := countedResumeTestUpload(t, ctx, nil, false, func() {})
	defer func() { _ = upload.Close() }()
	_, err = proveCountedResume(ctx, upload, anchor.origins, anchor.follower, anchor.first, anchor.tip)
	transient, classificationErr := replicationstatus.IsTransientGap(err)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !transient || classificationErr != nil {
		t.Fatalf("proof whose original refs were evicted = %v (transient %t/%v)", err, transient, classificationErr)
	}
}
