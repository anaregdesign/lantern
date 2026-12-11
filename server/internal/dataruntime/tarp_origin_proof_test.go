package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func TestTarpOriginProofCommitsWALAndKeepsPinnedMembership(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt, s := openTarpTestRuntime(t, dir, 16)
	ids := []hlc.NodeID{
		{0x80}, {0: 0x10, 15: 0x03}, {0: 0x10, 15: 0x01}, {0: 0x10, 15: 0x02}, {0x40},
	}
	missing := hlc.NodeID{0: 0x10, 15: 0x04}
	put := func(id hlc.NodeID, seq uint64) error {
		mutation := observationMutation(id, seq)
		mutation.GetOp().GetPutVertex().GetVertex().Key = hex.EncodeToString(id[:])
		return s.ApplyMutation(ctx, mutation)
	}
	empty, err := rt.tarp.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if row, _, err := traceTarpOriginProof(ctx, empty.Snapshot, empty.Generation, tarpOriginProofRef{}, missing); err != nil || row != (OriginState{}) {
		t.Fatalf("empty proof = %+v, %v", row, err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := put(id, 1); err != nil {
			t.Fatal(err)
		}
	}
	last := ids[2]
	check := func(view *graphstore.ReadView, seq uint64) tarpOriginProofRef {
		t.Helper()
		cut, err := rt.tarp.readCut(view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		if cut.origins != uint64(len(ids)) {
			t.Fatalf("proof Origin count = %d", cut.origins)
		}
		for _, id := range ids {
			row, _, err := traceTarpOriginProof(ctx, view.Snapshot, view.Generation, cut.originProof, id)
			want := uint64(1)
			if id == last {
				want = seq
			}
			if err != nil || row.Origin != id || row.LastSeq != want || row.LastHLC != hlcFromProto(observationMutation(id, want).GetHlc()) {
				t.Fatalf("proof for %x = %+v, %v; want seq %d", id, row, err, want)
			}
		}
		if row, _, err := traceTarpOriginProof(ctx, view.Snapshot, view.Generation, cut.originProof, missing); err != nil || row != (OriginState{}) {
			t.Fatalf("proof for absent Origin = %+v, %v", row, err)
		}
		forks := 0
		for _, err := range view.Snapshot.KeysPrefix(ctx, tarpServiceKey(view.Generation, tarpOriginProofFork)) {
			if err != nil {
				t.Fatal(err)
			}
			forks++
		}
		if forks != len(ids)-1 {
			t.Fatalf("compressed proof retained %d forks for %d leaves", forks, len(ids))
		}
		return cut.originProof
	}
	pinned, err := rt.tarp.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pinned.Close() }()
	oldRoot := check(pinned, 1)
	aborted := errors.New("abort after staging the Origin proof")
	if err := rt.tarp.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := rt.tarp.readCut(snap, gen)
		if err != nil {
			return err
		}
		_, path, err := traceTarpOriginProof(ctx, snap, gen, cut.originProof, missing)
		if err != nil {
			return err
		}
		cut.originProof = path.stage(batch, gen, missing, encodeTarpOrigin(1, hlc.Timestamp{WallNs: 1, NodeID: missing}))
		cut.origins++
		batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(rt.namespaceFormat))
		return aborted
	}); !errors.Is(err, aborted) {
		t.Fatalf("prepared Origin write = %v, want abort", err)
	}
	if err := rt.tarp.db.WithReadView(func(view *graphstore.ReadView) error {
		if check(view, 1) != oldRoot {
			t.Fatal("aborted Origin write changed the selected root")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := put(last, 2); err != nil {
		t.Fatal(err)
	}
	if check(pinned, 1) != oldRoot {
		t.Fatal("ordinary WAL changed the old pinned Origin proof")
	}
	var freshRoot tarpOriginProofRef
	if err := rt.tarp.db.WithReadView(func(view *graphstore.ReadView) error {
		freshRoot = check(view, 2)
		return nil
	}); err != nil || freshRoot == oldRoot {
		t.Fatalf("Origin root did not change atomically with the WAL: %v", err)
	}
	if err := pinned.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, _ = openTarpTestRuntime(t, dir, 16)
	if err := rt.tarp.db.WithReadView(func(view *graphstore.ReadView) error {
		if check(view, 2) != freshRoot {
			t.Fatal("reopen changed the certified Origin proof")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTarpOriginProofRejectsSubstitutedPrimaryAndInvalidFork(t *testing.T) {
	for _, fault := range []string{"same-seq HLC", "same-count substitution", "fork"} {
		t.Run(fault, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, s := openTarpTestRuntime(t, dir, 16)
			local, peer, substitute := rt.NodeID(), hlc.NodeID{0x80}, hlc.NodeID{0x40}
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
				t.Fatal(err)
			}
			if err := s.ApplyMutation(ctx, observationMutation(peer, 1)); err != nil {
				t.Fatal(err)
			}
			previous, _ := s.origins.rowAndCount(local)
			if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
				cut, err := rt.tarp.readCut(snap, gen)
				if err != nil {
					return err
				}
				switch fault {
				case "same-seq HLC":
					changed := previous.hlc
					changed.Logical++
					batch.Put(tarpOriginKey(gen, local), encodeTarpOrigin(previous.seq, changed))
				case "same-count substitution":
					batch.Delete(tarpOriginKey(gen, local))
					batch.Put(tarpOriginKey(gen, substitute), encodeTarpOrigin(1, hlc.Timestamp{WallNs: 1, NodeID: substitute}))
				case "fork":
					batch.Delete(tarpOriginForkKey(gen, cut.originProof))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := rt.tarp.db.WithReadView(func(view *graphstore.ReadView) error {
				cut, err := rt.tarp.readCut(view.Snapshot, view.Generation)
				if err != nil {
					return err
				}
				for _, id := range []hlc.NodeID{local, substitute} {
					if id == substitute && fault != "same-count substitution" {
						continue
					}
					if _, _, err := traceTarpOriginProof(ctx, view.Snapshot, view.Generation, cut.originProof, id); !errors.Is(err, errInvalidTarpOriginProof) {
						t.Fatalf("corrupt proof for %x = %v", id, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if fault != "fork" {
				if cursor, err := s.SubscribeResumeCursorContext(t.Context()); cursor != nil || connect.CodeOf(err) != connect.CodeDataLoss {
					t.Fatalf("unproved healthy Origin cursor = %v, %v", cursor, err)
				}
			}
			before := rt.tarp.db.CommittedRevision()
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "must remain uncommitted"}}); !errors.Is(err, errInvalidTarpOriginProof) ||
				rt.tarp.db.CommittedRevision() != before {
				t.Fatalf("corrupt Origin admitted a WAL commit: %v", err)
			}
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
			reopened, err := OpenGraphDatabase(ctx, dir, local, graph, mutationlog.Options{Capacity: 16}, "")
			if reopened != nil || !errors.Is(err, errInvalidTarpOriginProof) {
				t.Fatalf("reopen accepted corrupt Origin proof: %v, %v", reopened != nil, err)
			}
		})
	}
}

func TestTarpOriginProofRejectsMalformedPointReads(t *testing.T) {
	for _, mode := range []string{"wide fork", "wide primary", "unproved primary"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
			local, other, absent := rt.NodeID(), hlc.NodeID{0x80}, hlc.NodeID{0x40}
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
				t.Fatal(err)
			}
			if err := s.ApplyMutation(ctx, observationMutation(other, 1)); err != nil {
				t.Fatal(err)
			}
			pinned, err := s.pinPublishedOrigins(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pinned.close)
			cut, err := pinned.manifest(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var key, original, malformed []byte
			requested, admittedReads := local, uint64(1)
			switch mode {
			case "wide fork":
				key, malformed = tarpOriginForkKey(pinned.view.Generation, cut.originProof), make([]byte, 1<<20)
			case "wide primary":
				key, malformed = tarpOriginKey(pinned.view.Generation, local), make([]byte, 1<<20)
				admittedReads = 2
			case "unproved primary":
				requested = absent
				key, malformed = tarpOriginKey(pinned.view.Generation, absent), encodeTarpOrigin(1, hlc.Timestamp{WallNs: 5, NodeID: absent})
			}
			if err := rt.GraphStore().UpdateRows(ctx, func(_ uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				var err error
				if mode != "unproved primary" {
					original, err = snap.Get(key)
				}
				w.Put(key, malformed)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			restore := func() {}
			if mode == "unproved primary" {
				restore = damageOriginTestDATA(t, rt.GraphStore().Directory(), malformed)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				before := rt.GraphStore().StorageObservation().Engine.ValueCache
				_, err := readTarpOriginProof(ctx, view.Snapshot, view.Generation, cut.originProof, requested, nil)
				after := rt.GraphStore().StorageObservation().Engine.ValueCache
				if got := after.Hits + after.Misses - before.Hits - before.Misses; got != admittedReads ||
					!errors.Is(err, errInvalidTarpOriginProof) {
					t.Fatalf("malformed %s performed %d value reads, want %d: %v", mode, got, admittedReads, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			restore()
			if err := rt.GraphStore().UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if original == nil {
					w.Delete(key)
				} else {
					w.Put(key, original)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got, err := s.CommittedOriginSequence(ctx, local); err != nil || got != 1 {
				t.Fatalf("corrected Origin = %d/%v", got, err)
			}
			if got, err := pinned.origin(ctx, local); err != nil || got.seq != 1 {
				t.Fatalf("prior pinned Origin = %+v/%v", got, err)
			}
			if got, err := s.CommittedOriginSequence(ctx, absent); err != nil || got != 0 {
				t.Fatalf("corrected nonmembership = %d/%v", got, err)
			}
		})
	}
}

func TestTarpOriginScansRejectInvalidPrimaryAndCorruptDATA(t *testing.T) {
	for _, tc := range []struct {
		name, shapeError string
		bytes            int
		extraKey         bool
	}{
		{name: "malformed key", shapeError: "invalid Tarp origin key", bytes: 36, extraKey: true},
		{name: "wide value", shapeError: "invalid persisted origin position", bytes: 1 << 20},
		{name: "admitted CRC failure", bytes: 36},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt, s := openTarpTestRuntime(t, dir, 16)
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
				t.Fatal(err)
			}
			pin, err := s.pinPublishedOrigins(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer pin.close()
			cut, err := pin.manifest(ctx)
			if err != nil {
				t.Fatal(err)
			}
			id := rt.NodeID()
			prior, err := pin.origin(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			key := tarpOriginKey(pin.view.Generation, id)
			if tc.extraKey {
				key = append(key, 0)
			}
			malformed := bytes.Repeat([]byte{0xda}, tc.bytes)
			if err := rt.GraphStore().UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				w.Put(key, malformed)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			target, err := rt.GraphStore().BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			revision := rt.GraphStore().CommittedRevision()
			restore := func() {}
			if tc.extraKey || tc.shapeError == "" {
				restore = damageOriginTestDATA(t, dir, malformed)
			}
			if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				verify := verifyTarpOriginCut(ctx, view.Snapshot, view.Generation, cut, nil)
				if tc.shapeError == "" {
					if !errors.Is(verify, tarp.ErrCorrupt) {
						t.Fatalf("admitted value skipped DATA verification: %v", verify)
					}
					return nil
				}
				if verify == nil || !strings.Contains(verify.Error(), tc.shapeError) || errors.Is(verify, tarp.ErrCorrupt) {
					t.Errorf("verifying Origin cut reached malformed DATA: %v", verify)
				}
				visit := s.publishedOriginsOn(view).visitRows(ctx, cut, func(OriginState) error { return nil })
				if connect.CodeOf(visit) != connect.CodeDataLoss || errors.Is(visit, tarp.ErrCorrupt) ||
					!strings.Contains(visit.Error(), "invalid stored origin frontier") {
					t.Errorf("visiting published Origin cut reached malformed DATA: %v", visit)
				}
				_, prep := rt.tarp.stageGraphOriginUnion(ctx, target, nil, nil, false)
				if prep == nil || !strings.Contains(prep.Error(), tc.shapeError) || errors.Is(prep, tarp.ErrCorrupt) {
					t.Errorf("staging Origin union reached malformed DATA: %v", prep)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			restore()
			target.Abort()
			if rt.GraphStore().CommittedRevision() != revision || rt.tarp.acknowledgedOrigins.Load() != pin.acknowledged {
				t.Fatal("Origin refusal changed the selected cut or acknowledged witness")
			}
			if tc.shapeError == "" {
				return
			}
			if err := rt.GraphStore().UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if tc.extraKey {
					w.Delete(key)
				} else {
					w.Put(key, encodeTarpOrigin(prior.seq, prior.hlc))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			retry, err := rt.GraphStore().BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer retry.Abort()
			union, err := rt.tarp.stageGraphOriginUnion(ctx, retry, nil, nil, false)
			defer union.seal.closeRecovery()
			if err != nil || union.count != cut.origins || union.proof != cut.originProof {
				t.Fatalf("corrected Origin union = %d/%+v/%v", union.count, union.proof, err)
			}
			if got, err := pin.origin(ctx, id); err != nil || got != prior {
				t.Fatalf("prior Origin pin = %+v/%v", got, err)
			}
		})
	}
}

func damageOriginTestDATA(t *testing.T, dir string, value []byte) func() {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "DATA-*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		pos := bytes.Index(raw, value)
		if pos < 0 {
			continue
		}
		file, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		offset := int64(pos + len(value) - 1)
		last := value[len(value)-1]
		if _, err := file.WriteAt([]byte{last ^ 1}, offset); err != nil {
			t.Fatal(err)
		}
		restored := false
		restore := func() {
			if !restored {
				restored = true
				if _, err := file.WriteAt([]byte{last}, offset); err != nil {
					t.Error(err)
				}
			}
		}
		t.Cleanup(restore)
		return restore
	}
	t.Fatal("fixture value was not written to DATA")
	return nil
}

func TestTarpSealedResidentOriginsRejectInvalidProof(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rows, count int
		wrongRoot   bool
	}{
		{name: "extra primary beyond the resident limit", rows: tarpOriginChunkRows + 1, count: tarpOriginChunkRows},
		{name: "missing primary", rows: 1, count: 2},
		{name: "wrong root", rows: 1, count: 1, wrongRoot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
			db, owner := rt.GraphStore(), &rt.tarp.recoveryOrigins
			revision, before := db.CommittedRevision(), rt.tarp.acknowledgedOrigins.Load()
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			stamp := rt.clock.Now()
			root, err := stageTarpOrigins(ctx, target, func(yield func(OriginState, error) bool) {
				for i := range tc.rows {
					id := hlc.NodeID{1 + byte(i/256), byte(i % 256)}
					if !yield(OriginState{Origin: id, LastSeq: 5, LastHLC: stamp}, nil) {
						return
					}
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wrongRoot {
				root = tarpOriginProofRef{}
			}
			seal, err := rt.tarp.sealStagedOrigins(ctx, target, tarpRelayCut{origins: uint64(tc.count), originProof: root}, false)
			defer seal.closeRecovery()
			if !errors.Is(err, errInvalidTarpOriginProof) || seal.recovery != nil || seal.delta != nil {
				t.Fatalf("invalid pinned frontier = %v; want no certified candidate", err)
			}
			if db.CommittedRevision() != revision || rt.tarp.acknowledgedOrigins.Load() != before ||
				owner.snapshotActive || owner.snapshotCleanup.image != nil || rt.OriginRecoveryScratchBytes() != 0 {
				t.Fatal("proof failure advanced selection or retained candidate custody")
			}
		})
	}
}

func TestTarpOriginProofRequiresTheAcknowledgedRoot(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	local := rt.NodeID()
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "local"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyMutation(ctx, observationMutation(hlc.NodeID{0x80}, 1)); err != nil {
		t.Fatal(err)
	}
	var acknowledged tarpOriginProofRef
	var forgedHLC hlc.Timestamp
	if err := rt.tarp.db.WithReadView(func(view *graphstore.ReadView) error {
		cut, err := rt.tarp.readCut(view.Snapshot, view.Generation)
		acknowledged = cut.originProof
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.tarp.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := rt.tarp.readCut(snap, gen)
		if err != nil {
			return err
		}
		row, path, err := traceTarpOriginProof(ctx, snap, gen, acknowledged, local)
		if err != nil {
			return err
		}
		row.LastHLC.Logical++
		forgedHLC = row.LastHLC
		cut.originProof = path.stage(batch, gen, local, encodeTarpOrigin(row.LastSeq, row.LastHLC))
		batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(rt.namespaceFormat))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.tarp.db.WithReadView(func(view *graphstore.ReadView) error {
		forged, err := rt.tarp.readCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		if err := verifyTarpOriginCut(ctx, view.Snapshot, view.Generation, forged, nil); err != nil {
			t.Fatalf("fixture did not produce a self-consistent unacknowledged proof: %v", err)
		}
		if _, _, err := traceTarpOriginProof(ctx, view.Snapshot, view.Generation, acknowledged, local); !errors.Is(err, errInvalidTarpOriginProof) {
			t.Fatalf("acknowledged root accepted a rewritten primary, forks and manifest: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Even a matching in-process mirror cannot attest a byte-identical
	// relay position whose durable Origin root was never published.
	s.origins.mu.Lock()
	s.origins.m[local] = originRow{seq: 1, hlc: forgedHLC}
	s.origins.mu.Unlock()
	if seq, err := s.CommittedOriginSequence(ctx, local); seq != 0 || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("healthy point admission accepted the unacknowledged proof: %d, %v", seq, err)
	}
	before := rt.tarp.db.CommittedRevision()
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "must not append"}}); !errors.Is(err, errInvalidTarpOriginProof) ||
		rt.tarp.db.CommittedRevision() != before {
		t.Fatalf("native writer extended an unacknowledged root: %v", err)
	}
	if _, exists := rt.graph.GetVertex("must not append"); exists {
		t.Fatal("unacknowledged Origin allowed graph-first work")
	}
}

func TestTarpOriginProofAuthorsWithoutResidentFrontier(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	rt, s := openTarpTestRuntime(t, dir, 16)
	local, peer := rt.NodeID(), hlc.NodeID{0x80}
	staleProjection := func(id hlc.NodeID) {
		t.Helper()
		s.origins.mu.Lock()
		defer s.origins.mu.Unlock()
		s.origins.m[id] = originRow{seq: ^uint64(0), hlc: hlc.Timestamp{WallNs: 1, NodeID: id}}
	}
	put := func(key string) {
		t.Helper()
		if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id hlc.NodeID, want uint64) {
		t.Helper()
		if seq, err := s.CommittedOriginSequence(ctx, id); err != nil || seq != want {
			t.Fatalf("durable Origin %x = %d, %v, want %d", id, seq, err, want)
		}
		if seq := s.LocalSeq(id); seq != want {
			t.Fatalf("visible Origin %x = %d, want %d", id, seq, want)
		}
	}
	staleProjection(local)
	if s.CanSkipSelfEcho(local) {
		t.Fatal("self echo relied on a tentative local frontier")
	}
	put("tail")
	check(local, 1)
	staleProjection(local)
	if _, err := s.AddEdges(ctx, &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "tail", Head: "head", Weight: 1}}}); err != nil {
		t.Fatal(err)
	}
	check(local, 2)
	for _, seq := range []uint64{1, 2} {
		staleProjection(peer)
		if err := s.ApplyMutation(ctx, observationMutation(peer, seq)); err != nil {
			t.Fatal(err)
		}
		check(peer, seq)
	}
	check(local, 2)

	finish, err := s.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{NodeID: peer, WallNs: 1000}
	if err := s.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(local[:]): 5}, stamp); err != nil {
		t.Fatal(err)
	}
	if got := s.LocalSeq(local); got != 2 {
		t.Fatalf("staged GraphOnly local sequence = %d, want 2", got)
	}
	if err := finish(true); err != nil {
		t.Fatal(err)
	}
	check(local, 5)
	put("selected")
	check(local, 6)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, s = openTarpTestRuntime(t, dir, 16)
	check(local, 6)
	staleProjection(local)
	put("reopened")
	check(local, 7)
}

func TestTarpOriginProofNativeReadsDoNotUseTheMirror(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "committed"}}); err != nil {
		t.Fatal(err)
	}
	s.origins.mu.Lock()
	defer s.origins.mu.Unlock()
	type result struct {
		known, absent uint64
		cursor        map[string]uint64
		count         int
		err           error
	}
	done := make(chan result, 1)
	go func() {
		known, a := s.CommittedOriginSequence(ctx, rt.NodeID())
		absent, b := s.CommittedOriginSequence(ctx, hlc.NodeID{0x80})
		cursor, c := s.SubscribeResumeCursorContext(t.Context())
		finish, d := s.BeginSnapshotInstallChecked(ctx, func() error { return nil })
		if d == nil {
			d = finish(false)
		}
		done <- result{known: known, absent: absent, cursor: cursor, count: s.OriginStatesCount(), err: errors.Join(a, b, c, d)}
	}()
	select {
	case got := <-done:
		id := rt.NodeID()
		if got.err != nil || got.known != 1 || got.absent != 0 || got.count != 1 ||
			len(got.cursor) != 1 || got.cursor[hex.EncodeToString(id[:])] != 2 {
			t.Fatalf("independent Origin point, cursor, count and Snapshot admission = %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("healthy Origin proof waited on the resident mirror")
	}
}

func TestTarpOriginAcknowledgementWaitsForPostRingRelease(t *testing.T) {
	for _, name := range []string{"completed", "interrupted", "refused"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
			if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
				t.Fatal(err)
			}
			relay := rt.tarp
			prior := relay.acknowledgedOrigins.Load()
			peer := hlc.NodeID{0x80}
			m := observationMutation(peer, 1)
			stamp := hlcFromProto(m.GetHlc())
			s.replicationCutMu.Lock()
			locked := true
			defer func() {
				if locked {
					s.replicationCutMu.Unlock()
				}
			}()
			result, err := s.applyOwnedMutationGraph(ctx, m)
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := relay.beginOriginWALAttempt(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var recovered any
			const interruptedRelease = "test interrupted Origin release"
			refusal := errors.New("test definitive Origin refusal")
			func() {
				defer func() {
					recovered = recover()
					attempt.finish(err)
				}()
				_, err = s.log.CommitPrepared(result.walOp, stamp, func(wal mutationlog.WAL, entry mutationlog.Entry, plan mutationlog.RetentionPlanner) (mutationlog.MutationOp, error) {
					if wal != relay {
						t.Fatal("test did not use the real Tarp WAL")
					}
					if name == "refused" {
						return nil, &mutationlog.DefiniteWALAbort{Cause: refusal}
					}
					reference, err := relay.writeWithApplyWindow(entry, nil, nil, &attempt.prepared, 0, plan)
					if err != nil {
						return nil, err
					}
					if relay.acknowledgedOrigins.Load() != prior || attempt.prepared.tip != entry.Seq || attempt.prepared == *prior {
						t.Fatal("durable WAL adopted the prepared root before ring publication")
					}
					if err := relay.db.WithReadView(func(view *graphstore.ReadView) error {
						cut, err := relay.readCut(view.Snapshot, view.Generation)
						if err == nil && cut.originWitness() != attempt.prepared.tarpOriginWitness {
							t.Fatal("prepared witness is not the exact durable cut")
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return reference, nil
				}, attempt.release(func(mutationlog.Entry) {
					if relay.acknowledgedOrigins.Load() != prior {
						t.Fatal("Origin acknowledgement changed before its release")
					}
					if name == "interrupted" {
						panic(interruptedRelease)
					}
					if !s.origins.Record(peer, 1, stamp) {
						t.Fatal("could not complete the staged Origin")
					}
				}))
			}()
			acknowledged := relay.acknowledgedOrigins.Load()
			switch name {
			case "refused":
				if recovered != nil || !errors.Is(err, refusal) || acknowledged != prior ||
					attempt.prior.view != nil || relay.uncertainOrigins.prior.view != nil {
					t.Fatalf("refused release = %v, %v, root changed=%t", recovered, err, acknowledged != prior)
				}
			case "interrupted":
				if recovered != interruptedRelease || acknowledged != prior {
					t.Fatalf("interrupted release = %v, root changed=%t", recovered, acknowledged != prior)
				}
				if _, err := s.log.CommitWithPostRingPublication(result.walOp, stamp, nil); !errors.Is(err, mutationlog.ErrPublicationInterrupted) {
					t.Fatalf("interrupted relay is reusable: %v", err)
				}
				if relay.uncertainOrigins.prior.view == nil || !s.origins.Record(peer, 1, stamp) {
					t.Fatal("could not isolate the previous proven cursor from a tentative mirror")
				}
				s.markReceiptCommitFaultLocked()
				s.replicationCutMu.Unlock()
				locked = false
				id := rt.NodeID()
				if cursor, err := s.SubscribeResumeCursorContext(t.Context()); err != nil || len(cursor) != 1 || cursor[hex.EncodeToString(id[:])] != 2 {
					t.Fatalf("interrupted ordinary WAL resume cursor = %v, %v", cursor, err)
				}
				if seq, err := s.CommittedOriginSequence(ctx, peer); err != nil || seq != 0 {
					t.Fatalf("interrupted ordinary WAL Origin sequence = %d, %v", seq, err)
				}
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
				if relay.uncertainOrigins.prior.view != nil {
					t.Fatal("shutdown retained the uncertain ordinary WAL pin")
				}
			case "completed":
				if recovered != nil || err != nil || *acknowledged != attempt.prepared ||
					attempt.prior.view != nil || relay.uncertainOrigins.prior.view != nil {
					t.Fatalf("finished release = %v, %v, root=%+v", recovered, err, acknowledged)
				}
			}
		})
	}
}
