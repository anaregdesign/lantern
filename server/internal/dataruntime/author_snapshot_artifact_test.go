package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/encoding/protowire"
)

var artifactTestLimits = AuthorSnapshotArtifactLimits{MaxFrameBytes: 1 << 20, MaxBytes: 2 << 20, MaxFrames: 30}

func TestAuthorSnapshotArtifactBindsExactFrozenNonemptyDonor(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path, journal := filepath.Join(dir, "graph"), filepath.Join(dir, "custody")
	origin := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, path, origin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	identity, owner, coverage, signer := selectTestAuthorEpoch(t, ctx, db, journal, now)
	var output bytes.Buffer
	if _, err := WriteAuthorSnapshotArtifact(ctx, db, owner, keyspace.Version, nil, now, artifactTestLimits, &output); !errors.Is(err, authorcustody.ErrConflict) || output.Len() != 0 {
		t.Fatalf("active node produced a frozen artifact: %v, %d bytes", err, output.Len())
	}
	author := &AuthorCustodyRuntime{
		Owner: owner, Coverage: coverage, Authorize: func(context.Context, authorcustody.Epoch) error { return nil },
		SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
			return coverage.SignOriginal(signer, original, epoch.Cohort, now, now)
		},
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.RetainDanglingEdgeHistory()
	stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, mutationlog.Options{Capacity: 4}, stage, keyspace.Version, author)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	runtime.RequireManagedGraphProjection()
	executor := runtime.Executor().WithTombstoneTTL(time.Hour)
	if err := runtime.CertifyStartupInstallation(executor, runtime.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	survivor := &pb.Vertex{Key: "data:survives", Value: &pb.Vertex_String_{String_: "stable"}}
	opaque := testAuthorOpaqueVertexFields()
	put := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "data:retired"}, survivor}}
	if _, err := executor.PutVertices(ctx, put); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: []string{"data:retired"}}); err != nil {
		t.Fatal(err)
	}
	setTestAuthorOpaqueVertexFields(t, db, survivor.GetKey(), opaque)
	before, err := VerifyStoppedAuthorCut(ctx, db, keyspace.Version, coverage, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	transition := historycoverage.Transition{Domain: identity.Domain, PreviousEpoch: state.Epoch.Number,
		PreviousCertificate: state.Epoch.Certificate, PredecessorRoster: state.Epoch.Roster, ActiveRoster: state.Epoch.Roster,
		Epoch: state.Epoch.Number + 1, Donor: identity.Member, Starts: now.UnixNano(), Ends: now.Add(time.Minute).UnixNano()}
	if _, err := owner.Freeze(state.Epoch, before, transition, signer); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	stopped, err := graphstore.OpenExisting(ctx, path, origin)
	if err != nil {
		t.Fatal(err)
	}
	defer stopped.Close()
	frozenOwner, err := authorcustody.OpenBound(journal, identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	defer frozenOwner.Close()
	sampledAt := now.Add(2 * time.Hour)
	written, err := WriteAuthorSnapshotArtifact(ctx, stopped, frozenOwner, keyspace.Version, nil, sampledAt, artifactTestLimits, &output)
	if err != nil || written.Generation != before.Generation || written.Revision != before.Revision || written.LocalSeq != before.LocalSeq ||
		written.HLC != before.Clock || written.OriginCount != 1 || written.RetirementCount != 1 {
		t.Fatalf("artifact witness did not identify frozen cut: %+v / %+v / %v", written, before, err)
	}
	var second bytes.Buffer
	if cut, err := WriteAuthorSnapshotArtifact(ctx, stopped, frozenOwner, keyspace.Version, nil, sampledAt, artifactTestLimits, &second); err != nil || cut != written || !bytes.Equal(second.Bytes(), output.Bytes()) {
		t.Fatalf("normalized export from one frozen pin drifted: %+v %v", cut, err)
	}

	reader, err := NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(output.Bytes()), artifactTestLimits)
	if err != nil {
		t.Fatal(err)
	}
	absent := hlc.NodeID{2}
	if err := reader.TrackOrigins([]hlc.NodeID{origin, absent}); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Cut(); !errors.Is(err, ErrAuthorSnapshotArtifact) {
		t.Fatalf("incomplete artifact certified: %v", err)
	}
	var surviving int
	for reader.Receive() {
		if row := reader.Msg().GetVertex(); row != nil && row.GetVertex().GetKey() == "data:survives" && row.GetVertex().GetString_() == "stable" {
			if !bytes.Equal(row.GetVertex().ProtoReflect().GetUnknown(), opaque) {
				t.Fatal("artifact changed opaque Vertex bytes")
			}
			surviving++
		}
	}
	read, err := reader.Cut()
	if err != nil || read != written || surviving != 1 {
		t.Fatalf("decoded artifact %v / %d surviving rows / %v", read, surviving, err)
	}
	if found, err := reader.OriginPoint(origin); err != nil || found != before.Origin {
		t.Fatalf("tracked Origin differs: %+v %v", found, err)
	}
	if found, err := reader.OriginPoint(absent); err != nil || found != (historycoverage.OriginPoint{}) {
		t.Fatalf("tracked absence differs: %+v %v", found, err)
	}
	if _, err := reader.OriginPoint(hlc.NodeID{3}); !errors.Is(err, ErrAuthorSnapshotArtifact) {
		t.Fatalf("untracked Origin was accepted as absent: %v", err)
	}

	for _, bad := range [][]byte{output.Bytes()[:output.Len()-1], append(bytes.Clone(output.Bytes()), 0)} {
		refused, err := NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(bad), artifactTestLimits)
		if err != nil {
			t.Fatal(err)
		}
		for refused.Receive() {
		}
		if _, err := refused.Cut(); !errors.Is(err, ErrAuthorSnapshotArtifact) {
			t.Fatalf("incomplete or trailing bytes certified: %v", err)
		}
	}
}

func TestAuthorSnapshotArtifactRefusesFrameBeforeReadingPayload(t *testing.T) {
	prefix := binary.BigEndian.AppendUint64([]byte(authorSnapshotMagic), 1)
	prefix = binary.BigEndian.AppendUint64(prefix, 2)
	prefix = binary.BigEndian.AppendUint64(prefix, uint64(artifactTestLimits.MaxFrameBytes)+1)
	unread := errors.New("allocation boundary missed")
	reader, err := NewAuthorSnapshotArtifactReader(t.Context(), io.MultiReader(bytes.NewReader(prefix), authorArtifactReadFunc(func([]byte) (int, error) {
		return 0, unread
	})), artifactTestLimits)
	if err != nil {
		t.Fatal(err)
	}
	if reader.Receive() || !errors.Is(reader.Err(), ErrAuthorSnapshotArtifact) || errors.Is(reader.Err(), unread) {
		t.Fatalf("oversize frame reached the payload reader: %v", reader.Err())
	}
}

func TestAuthorSnapshotArtifactRejectsWrongWireTypeBeforeDecode(t *testing.T) {
	frame := &pb.SnapshotResponse{}
	footer := frame.ProtoReflect().Descriptor().Fields().ByName("footer")
	originCount := footer.Message().Fields().ByName("origin_count")
	body := protowire.AppendTag(nil, originCount.Number(), protowire.BytesType)
	body = protowire.AppendString(body, "unexpected")
	raw := protowire.AppendTag(nil, footer.Number(), protowire.BytesType)
	raw = protowire.AppendBytes(raw, body)
	if err := checkAuthorArtifactWire(raw, true); !errors.Is(err, ErrAuthorSnapshotArtifact) {
		t.Fatalf("wrong wire type survived structural preflight: %v", err)
	}
}

func TestAuthorSnapshotArtifactClockCoversExactDonorOrder(t *testing.T) {
	donor, remote := hlc.NodeID{1}, hlc.NodeID{2}
	for _, tc := range []struct {
		observed hlc.Timestamp
		want     hlc.Timestamp
	}{
		{hlc.Timestamp{WallNs: 30, NodeID: donor}, hlc.Timestamp{WallNs: 30, NodeID: donor}},
		{hlc.Timestamp{WallNs: 31, NodeID: remote}, hlc.Timestamp{WallNs: 31, Logical: 1, NodeID: donor}},
		{hlc.Timestamp{WallNs: 31, Logical: math.MaxUint32, NodeID: remote}, hlc.Timestamp{WallNs: 32, NodeID: donor}},
	} {
		got, err := authorSnapshotDonorClock(donor, tc.observed)
		if err != nil || got != tc.want {
			t.Fatalf("portable HLC for %v = %v, %v, want %v", tc.observed, got, err, tc.want)
		}
	}
	latest := hlc.Timestamp{WallNs: math.MaxInt64, Logical: math.MaxUint32, NodeID: remote}
	if _, err := authorSnapshotDonorClock(donor, latest); !errors.Is(err, ErrAuthorSnapshotArtifact) {
		t.Fatalf("exhausted portable clock did not fail closed: %v", err)
	}
}

func testAuthorOpaqueVertexFields() []byte {
	raw := protowire.AppendTag(nil, 701, protowire.BytesType)
	raw = protowire.AppendString(raw, "opaque application value")
	raw = protowire.AppendTag(raw, 702, protowire.StartGroupType)
	raw = protowire.AppendTag(raw, 703, protowire.VarintType)
	raw = protowire.AppendVarint(raw, 45)
	return protowire.AppendTag(raw, 702, protowire.EndGroupType)
}

// The native Vertex codec can retain opaque bytes in an existing cut.
// Current Graph WAL ingress applies a stricter shape to newly authored Puts.
func setTestAuthorOpaqueVertexFields(t *testing.T, db *graphstore.DB, key string, opaque []byte) {
	t.Helper()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(t.Context(), func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		row, found, err := rows.GetVertex(snap, gen, key)
		if err != nil {
			return err
		}
		if !found || row.Value == nil {
			return graphstore.ErrInvalidRow
		}
		row.Value.ProtoReflect().SetUnknown(opaque)
		return rows.PutVertex(writer, gen, key, row)
	}); err != nil {
		t.Fatal(err)
	}
}

type authorArtifactReadFunc func([]byte) (int, error)

func (f authorArtifactReadFunc) Read(dst []byte) (int, error) { return f(dst) }
