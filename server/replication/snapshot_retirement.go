package replication

import (
	"context"
	"io"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
	"google.golang.org/protobuf/proto"
)

type graphSnapshotRetirement struct {
	file     *snapshotScratchFile
	section  *pb.SnapshotRetiredD4Section
	cutoff   hlc.Timestamp
	verifier *snapshotretirement.Verifier
	complete bool
}

func (s *graphSnapshotStage) admitRetiredD4(frame *pb.SnapshotResponse) (bool, error) {
	if header := frame.GetHeader(); header != nil && s.frameCount == 0 {
		section := header.GetRetiredD4Section()
		counted := header.GetGraphOriginSection() != nil
		if counted != (section != nil) {
			return false, snapshotProtocolError("GraphOnly Snapshot D4 retirement must accompany counted Origins")
		}
		if section == nil {
			return false, nil
		}
		cutoff, err := snapshotFloorHLC(header.GetCutoffHlc())
		if err != nil {
			return false, err
		}
		verifier, err := snapshotretirement.NewVerifier(section, cutoff)
		if err != nil {
			return false, snapshotProtocolError("%v", err)
		}
		retirement := &graphSnapshotRetirement{section: proto.CloneOf(section), cutoff: cutoff, verifier: verifier}
		if count := section.GetCount(); count != 0 {
			retirement.file, err = s.scratch.createForSize(count * graphstore.RetiredD4CellSize)
			if err != nil {
				return false, err
			}
		}
		s.retirement = retirement
		return false, nil
	}
	r := s.retirement
	if part, ok := frame.GetEntry().(*pb.SnapshotResponse_RetiredD4Chunk); ok {
		if r == nil || r.complete || r.file == nil || part == nil || part.RetiredD4Chunk == nil || s.frameCount != 1 {
			return false, snapshotProtocolError("unexpected GraphOnly Snapshot D4 retirement chunk")
		}
		if err := protoschema.RejectUnknownFields(frame.ProtoReflect()); err != nil {
			return false, snapshotProtocolError("invalid GraphOnly Snapshot D4 retirement chunk: %v", err)
		}
		chunk := part.RetiredD4Chunk
		if err := r.verifier.Append(chunk, nil); err != nil {
			return false, snapshotProtocolError("%v", err)
		}
		n, err := r.file.Write(chunk.GetRows())
		if err == nil && n != len(chunk.GetRows()) {
			err = io.ErrShortWrite
		}
		return true, err
	}
	if r != nil && !r.complete {
		if err := r.verifier.Finish(); err != nil {
			return false, snapshotProtocolError("%v", err)
		}
		r.complete = true
	}
	return false, nil
}

// RetiredD4 yields the authenticated, sealed retirement rows. The target
// must consume them before Graph replay releases the captured scratch owner.
func (s *InitialGraphSnapshotSource) RetiredD4(ctx context.Context) iter.Seq2[graphstore.RetiredD4Cell, error] {
	return func(yield func(graphstore.RetiredD4Cell, error) bool) {
		fail := func(err error) { yield(graphstore.RetiredD4Cell{}, err) }
		if err := s.Check(); err != nil {
			fail(err)
			return
		}
		r := s.stage.retirement
		if r == nil || r.section.GetCount() == 0 {
			return
		}
		if !r.complete || s.started {
			fail(snapshotProtocolError("GraphOnly D4 retirement replay outside its sealed cut"))
			return
		}
		verifier, err := snapshotretirement.NewVerifier(r.section, r.cutoff)
		if err != nil {
			fail(err)
			return
		}
		const perRead = 128
		var raw [perRead * graphstore.RetiredD4CellSize]byte
		for start := uint64(0); start < r.section.GetCount(); {
			if err := ctx.Err(); err != nil {
				fail(err)
				return
			}
			count := min(perRead, r.section.GetCount()-start)
			data := raw[:count*graphstore.RetiredD4CellSize]
			if _, err := r.file.ReadAt(data, int64(start*graphstore.RetiredD4CellSize)); err != nil {
				fail(err)
				return
			}
			stopped := false
			if err := verifier.Append(&pb.SnapshotRetiredD4Chunk{Start: start, Rows: data}, func(cell graphstore.RetiredD4Cell) error {
				if !yield(cell, nil) {
					stopped = true
					return io.EOF
				}
				return nil
			}); err != nil {
				if !stopped {
					fail(err)
				}
				return
			}
			start += count
		}
		if err := verifier.Finish(); err != nil {
			fail(err)
		}
	}
}
