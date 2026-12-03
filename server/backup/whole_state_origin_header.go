package backup

import (
	"context"
	"encoding/hex"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// orderedOriginArchiveHeader recreates the deterministic protobuf bytes of
// the legacy normalized Graph header. Lowercase hex preserves the spool's
// NodeID order, so map entries can be emitted ahead of the other fields in
// the same order as deterministic protobuf encoding.
func orderedOriginArchiveHeader(
	ctx context.Context, frame *pb.SnapshotResponse, source *dataruntime.SealedReceiptOriginSource,
) (*archiveStreamRecord, error) {
	header := frame.GetHeader()
	if header == nil || header.GetReceiptMetadata() != nil || len(header.GetCutoffSeqPerOrigin()) != 0 {
		return nil, wholeStateArchiveError("invalid normalized counted Origin header")
	}
	bare, err := (proto.MarshalOptions{Deterministic: true}).Marshal(header)
	if err != nil {
		return nil, wholeStateArchiveError("marshal counted Graph header: %v", err)
	}
	const responseHeaderField = 1
	base := protowire.AppendTag(nil, responseHeaderField, protowire.BytesType)
	base = protowire.AppendBytes(base, bare)
	if err := validateArchiveGraphFrameWire(base); err != nil {
		return nil, err
	}
	size := len(bare)
	var entry [snapshotorigin.RowBytes]byte
	for row, err := range source.Rows(ctx) {
		if err != nil {
			return nil, err
		}
		size += len(appendArchiveOriginMapEntry(entry[:0], row))
		if size > wholeStateArchiveMaxFrame {
			return nil, wholeStateArchiveError("counted Graph header exceeds archive frame limit")
		}
	}
	prefix := protowire.AppendTag(nil, responseHeaderField, protowire.BytesType)
	prefix = protowire.AppendVarint(prefix, uint64(size))
	return &archiveStreamRecord{
		size: len(prefix) + size,
		parts: func(write func([]byte) error) error {
			if err := write(prefix); err != nil {
				return err
			}
			var entry [snapshotorigin.RowBytes]byte
			for row, err := range source.Rows(ctx) {
				if err != nil {
					return err
				}
				if err := write(appendArchiveOriginMapEntry(entry[:0], row)); err != nil {
					return err
				}
			}
			return write(bare)
		},
	}, nil
}

func appendArchiveOriginMapEntry(dst []byte, row dataruntime.OriginState) []byte {
	var key [2 * len(hlc.NodeID{})]byte
	hex.Encode(key[:], row.Origin[:])
	const originMapField, mapKeyField, mapValueField = 1, 1, 2
	entrySize := protowire.SizeTag(mapKeyField) + protowire.SizeBytes(len(key)) +
		protowire.SizeTag(mapValueField) + protowire.SizeVarint(row.LastSeq)
	dst = protowire.AppendTag(dst, originMapField, protowire.BytesType)
	dst = protowire.AppendVarint(dst, uint64(entrySize))
	dst = protowire.AppendTag(dst, mapKeyField, protowire.BytesType)
	dst = protowire.AppendBytes(dst, key[:])
	dst = protowire.AppendTag(dst, mapValueField, protowire.VarintType)
	return protowire.AppendVarint(dst, row.LastSeq)
}
