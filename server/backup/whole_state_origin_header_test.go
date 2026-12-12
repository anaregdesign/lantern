package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/proto"
)

func TestWholeStateArchiveCountedOriginHeaderKeepsV4Digest(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	frames, policy := receiptSnapshotCollectorFixture(t)
	header := frames[0].GetHeader()
	header.NamespaceFormat = keyspace.Version
	frames[2].GetVertex().Vertex.Key = keyspace.DataPrefix + "head"
	frames[3].GetVertex().Vertex.Key = keyspace.DataPrefix + "tail"
	edge := frames[4].GetEdge()
	edge.Head, edge.Tail, edge.NoEndpointCreation = keyspace.DataPrefix+"head", keyspace.DataPrefix+"tail", true
	cutoff := hlc.Timestamp{
		WallNs: header.GetCutoffHlc().GetWallNs(), Logical: header.GetCutoffHlc().GetLogical(),
		NodeID: hlc.NodeID(header.GetCutoffHlc().GetNodeId()),
	}
	origins := []snapshotorigin.Row{
		{Origin: hlc.NodeID{1, 0xab}, LastSeq: 127},
		{Origin: cutoff.NodeID, LastSeq: 7, LastHLC: cutoff},
		{Origin: hlc.NodeID{0xfe}, LastSeq: 1 << 63},
	}
	var raw []byte
	header.ReceiptMetadata.OriginCutoffs = nil
	for i, row := range origins {
		if i != 1 {
			row.LastHLC = hlc.Timestamp{NodeID: row.Origin, WallNs: cutoff.WallNs - 1}
			origins[i] = row
		}
		header.CutoffSeqPerOrigin[hex.EncodeToString(row.Origin[:])] = row.LastSeq
		header.ReceiptMetadata.OriginCutoffs = append(header.ReceiptMetadata.OriginCutoffs, &pb.OriginState{
			Origin: row.Origin[:], LastSeq: row.LastSeq, LastHlc: prototime.EncodeHLC(row.LastHLC),
		})
		raw = snapshotorigin.AppendRow(raw, row)
	}
	frames[len(frames)-1].GetFooter().OriginCount = uint64(len(origins))
	retired := receiptSnapshotRetiredConfig(policy)
	detached, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, retired)
	if err != nil {
		t.Fatal(err)
	}
	codec := ReceiptBaselineCodec{}
	wantDigest, wantSize, err := codec.DigestCombinedReceiptBaseline(ctx, detached)
	if err != nil {
		t.Fatal(err)
	}

	collector := newReceiptSnapshotTestCollector(t, dir, policy, receiptSnapshotCollectorLimits())
	legacy, err := collector.collect(ctx, &receiptSnapshotTestStream{frames: frames, current: -1}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	spool := func(raw []byte) (*snapshotorigin.Spool, *pb.SnapshotOriginSection) {
		t.Helper()
		digest := sha256.Sum256(raw)
		count := uint64(len(raw) / snapshotorigin.RowBytes)
		s, err := snapshotorigin.NewEphemeralReceiptSpool(ctx, func() (*os.File, error) {
			return openNativeReceiptSnapshotSpool(dir, receiptSnapshotCountedOrigins)
		}, count, digest[:], cutoff, nil, legacy.spool)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := s.Append(ctx, 0, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.Seal(ctx); err != nil {
			t.Fatal(err)
		}
		return s, &pb.SnapshotOriginSection{Count: count, Sha256: digest[:]}
	}
	originSpool, section := spool(raw)
	envelope := [2]*pb.SnapshotResponse{proto.CloneOf(frames[0]), proto.CloneOf(frames[len(frames)-1])}
	envelope[0].GetHeader().CutoffSeqPerOrigin = nil
	envelope[0].GetHeader().GetReceiptMetadata().OriginCutoffs = nil
	envelope[0].GetHeader().GetReceiptMetadata().OriginSection = section
	decode := func(envelope [2]*pb.SnapshotResponse, spool *snapshotorigin.Spool) (dataruntime.ReceiptWholeStateCapture, error) {
		capture, err := dataruntime.DecodeSealedReceiptSnapshotWithOrigins(
			ctx, envelope, legacy.sealed.receiptRows, legacy.sealed, policy, retired, dir, legacy.sealed.receipts.frames, spool, nil,
		)
		capture.GraphSource = legacy.sealed
		return capture, err
	}
	streamed, err := decode(envelope, originSpool)
	if err != nil {
		t.Fatal(err)
	}
	if streamed.OriginSource == nil || !streamed.OriginSource.UsesCountedHeader() ||
		len(streamed.Origins) != 0 || len(streamed.Graph[0].GetHeader().GetCutoffSeqPerOrigin()) != 0 {
		t.Fatal("counted receiver retained a cutoff map or detached frontier")
	}
	digest, size, err := codec.DigestCombinedReceiptBaseline(ctx, streamed)
	if err != nil || digest != wantDigest || size != wantSize {
		t.Fatalf("counted digest/size differs from canonical LANTARCH: %x/%d/%v, want %x/%d", digest, size, err, wantDigest, wantSize)
	}

	for name, edit := range map[string]func([2]*pb.SnapshotResponse){
		"inline cutoffs map": func(frames [2]*pb.SnapshotResponse) {
			frames[0].GetHeader().CutoffSeqPerOrigin = header.GetCutoffSeqPerOrigin()
		},
		"inline rows": func(frames [2]*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().OriginCutoffs = header.GetReceiptMetadata().GetOriginCutoffs()
		},
		"wrong footer count": func(frames [2]*pb.SnapshotResponse) { frames[1].GetFooter().OriginCount-- },
		"wrong witness count": func(frames [2]*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().GetOriginSection().Count--
		},
		"wrong witness digest": func(frames [2]*pb.SnapshotResponse) {
			frames[0].GetHeader().GetReceiptMetadata().GetOriginSection().Sha256[0] ^= 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			altered := [2]*pb.SnapshotResponse{proto.CloneOf(envelope[0]), proto.CloneOf(envelope[1])}
			edit(altered)
			if _, err := decode(altered, originSpool); err == nil {
				t.Fatal("accepted inconsistent counted Origin witness")
			}
		})
	}
	if _, err := decode(envelope, nil); err == nil {
		t.Fatal("accepted counted header with no sealed spool")
	}

	// A valid, self-consistent alternate witness still cannot authorize a
	// graph row whose Origin is absent from the authenticated point reader.
	missing := append([]byte(nil), raw[:snapshotorigin.RowBytes]...)
	missing = append(missing, raw[2*snapshotorigin.RowBytes:]...)
	missingSpool, missingSection := spool(missing)
	altered := [2]*pb.SnapshotResponse{proto.CloneOf(envelope[0]), proto.CloneOf(envelope[1])}
	altered[0].GetHeader().GetReceiptMetadata().OriginSection = missingSection
	altered[1].GetFooter().OriginCount = missingSection.Count
	if _, err := decode(altered, missingSpool); err == nil || strings.Contains(err.Error(), "count mismatch") {
		t.Fatalf("accepted a Graph floor outside the counted Origin cut: %v", err)
	}
}
