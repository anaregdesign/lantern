package replication

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"iter"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

type graphSnapshotOriginRequestKey struct{}

// GraphSnapshotOriginSource borrows an authenticated cutoff section for one
// GraphOnly install. Its rows carry a sequence and the exact Origin HLC
// when available. The install owner consumes all rows and
// releases this source after graph replay and before making a selection.
type GraphSnapshotOriginSource struct {
	ctx        context.Context
	spool      *snapshotorigin.Spool
	remaining  uint64
	count      uint64
	sealed     bool
	replayed   bool
	released   bool
	release    func() error
	releaseErr error
}

func (s *GraphSnapshotOriginSource) Count() uint64 { return s.count }

// Rows borrows the source in strict Origin order. The terminal error must be
// consumed before relying on a complete cutoff image.
func (s *GraphSnapshotOriginSource) Rows(ctx context.Context) iter.Seq2[snapshotorigin.Row, error] {
	return func(yield func(snapshotorigin.Row, error) bool) {
		if err := s.check(ctx); err != nil {
			yield(snapshotorigin.Row{}, err)
			return
		}
		var read uint64
		for row, err := range s.spool.Rows(ctx) {
			read++
			if err == nil && read%256 == 0 {
				err = s.check(ctx)
			}
			if !yield(row, err) || err != nil {
				return
			}
		}
		if err := s.check(ctx); err != nil {
			yield(snapshotorigin.Row{}, err)
		}
	}
}

// Point proves a cutoff or its absence from the same ordered section.
func (s *GraphSnapshotOriginSource) Point(ctx context.Context, origin hlc.NodeID) (snapshotorigin.Row, bool, error) {
	if err := s.check(ctx); err != nil {
		return snapshotorigin.Row{}, false, err
	}
	row, found, err := s.spool.Point(ctx, origin)
	if err != nil {
		return snapshotorigin.Row{}, false, err
	}
	if err := s.check(ctx); err != nil {
		return snapshotorigin.Row{}, false, err
	}
	return row, found, nil
}

func (s *GraphSnapshotOriginSource) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || !s.sealed || s.released {
		return snapshotProtocolError("GraphOnly Snapshot Origin section is not available")
	}
	return checkSnapshotContext(s.ctx)
}

// ReleaseAfterReplay checks that graph replay reached EOF and closes the
// install scratch. Publication must stop if this cleanup fails. Repeated
// calls return the same result and the installer still owns cleanup on abort.
func (s *GraphSnapshotOriginSource) ReleaseAfterReplay() error {
	if s == nil || !s.replayed {
		return snapshotProtocolError("GraphOnly Snapshot Origin scratch released before complete replay")
	}
	if !s.released {
		s.released = true
		s.releaseErr = s.release()
	}
	return s.releaseErr
}

func (s *GraphSnapshotOriginSource) append(ctx context.Context, chunk *pb.SnapshotOriginChunk) error {
	if s.sealed {
		return snapshotProtocolError("Origin chunk follows the complete GraphOnly Snapshot Origin section")
	}
	if err := s.spool.Append(ctx, chunk.GetStart(), chunk.GetRows()); err != nil {
		return graphSnapshotOriginError(err)
	}
	s.remaining -= uint64(len(chunk.GetRows()) / snapshotorigin.RowBytes)
	if s.remaining == 0 {
		return s.seal(ctx)
	}
	return nil
}

func (s *GraphSnapshotOriginSource) seal(ctx context.Context) error {
	if err := s.spool.Seal(ctx); err != nil {
		return graphSnapshotOriginError(err)
	}
	s.sealed = true
	return nil
}

func (s *graphSnapshotStage) admitGraphOrigins(frame *pb.SnapshotResponse) (chunk bool, err error) {
	if header := frame.GetHeader(); header != nil {
		section := header.GetGraphOriginSection()
		if section == nil {
			if s.allowOrigins && s.frameCount == 0 {
				return false, snapshotProtocolError("missing counted GraphOnly Snapshot Origin section")
			}
		} else {
			if !s.allowOrigins || s.frameCount != 0 || header.GetNamespaceFormat() == "" ||
				header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 ||
				header.GetReceiptMetadata() != nil || len(header.GetCutoffSeqPerOrigin()) != 0 {
				return false, snapshotProtocolError("unexpected or mixed GraphOnly Snapshot Origin section")
			}
			if err := protoschema.RejectUnknownFields(frame.ProtoReflect()); err != nil {
				return false, snapshotProtocolError("invalid counted GraphOnly Snapshot header: %v", err)
			}
			cutoff, err := snapshotFloorHLC(header.GetCutoffHlc())
			if err != nil {
				return false, snapshotProtocolError("invalid counted GraphOnly Snapshot cutoff HLC: %v", err)
			}
			return false, s.openGraphOrigins(section, cutoff)
		}
	}
	if part, ok := frame.GetEntry().(*pb.SnapshotResponse_OriginChunk); ok {
		if s.origins == nil || part == nil || part.OriginChunk == nil {
			return false, snapshotProtocolError("unexpected or empty GraphOnly Snapshot Origin chunk")
		}
		if err := protoschema.RejectUnknownFields(frame.ProtoReflect()); err != nil {
			return false, snapshotProtocolError("invalid GraphOnly Snapshot Origin chunk: %v", err)
		}
		return true, s.origins.append(s.ctx, part.OriginChunk)
	}
	if s.origins != nil && !s.origins.sealed {
		return false, snapshotProtocolError("GraphOnly Snapshot body or footer before complete Origin section")
	}
	return false, nil
}

func (s *graphSnapshotStage) openGraphOrigins(section *pb.SnapshotOriginSection, cutoff hlc.Timestamp) error {
	count := section.GetCount()
	size, ok := snapshotorigin.StorageBytes(count)
	if !ok {
		return graphSnapshotLimitError("Origin scratch bytes")
	}
	file, err := s.scratch.createForSize(size)
	if err != nil {
		return err
	}
	spool, err := snapshotorigin.NewGraphSpoolOn(file, count, section.GetSha256(), cutoff)
	if err != nil {
		return graphSnapshotOriginError(err)
	}
	origins := &GraphSnapshotOriginSource{ctx: s.ctx, spool: spool, remaining: count, count: count, release: s.complete}
	s.origins = origins
	if count == 0 {
		return origins.seal(s.ctx)
	}
	return nil
}

func graphSnapshotOriginError(err error) error {
	if errors.Is(err, snapshotorigin.ErrInvalid) {
		return snapshotProtocolError("invalid GraphOnly Snapshot Origin section: %v", err)
	}
	return err
}

func graphSnapshotOriginKnown(ctx context.Context, header *pb.SnapshotHeader, source *GraphSnapshotOriginSource, origin hlc.NodeID) (bool, error) {
	if source != nil {
		_, found, err := source.Point(ctx, origin)
		return found, err
	}
	return header.GetCutoffSeqPerOrigin()[hex.EncodeToString(origin[:])] != 0, nil
}

// The counted mode gives each response one top-level frame. Reject an
// overwritten oneof and require canonical bytes for its header and chunks
// while the decompressed wire payload is still available to the codec.
func validateGraphSnapshotOriginWire(raw []byte, frame *pb.SnapshotResponse) error {
	_, _, n := protowire.ConsumeField(raw)
	if n < 0 || n != len(raw) {
		return snapshotProtocolError("ambiguous counted GraphOnly Snapshot frame")
	}
	if frame.GetHeader().GetGraphOriginSection() == nil && frame.GetOriginChunk() == nil {
		return nil
	}
	canonical, err := (proto.MarshalOptions{Deterministic: true}).Marshal(frame)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, canonical) {
		return snapshotProtocolError("noncanonical GraphOnly Snapshot Origin frame")
	}
	return nil
}
