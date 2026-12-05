package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// sourceRetirementDebt describes exactly one inactive Source namespace.
// The manifest names its generation, so reopen and cleanup only need one
// descriptor even if the selected graph has already moved to another image.
type sourceRetirementDebt struct {
	edge         rowcodec.EdgeTuple
	incarnation  uint64
	lastOrdinal  uint64
	pairs        uint64
	encodedBytes uint64
}

const sourceRetirementFieldsBytes = 4 * 8

func (d sourceRetirementDebt) encode() ([]byte, error) {
	if d.edge.Header.Domain != rowcodec.GraphDomain || d.edge.Header.Family != rowcodec.EdgeFamily ||
		d.edge.Header.Generation == 0 || d.incarnation == 0 || d.pairs == 0 || d.encodedBytes == 0 {
		return nil, ErrInvalidManifest
	}
	key, err := rowcodec.EncodeEdgeKey(d.edge)
	if err != nil {
		return nil, err
	}
	row := make([]byte, 0, sourceRetirementFieldsBytes+len(key))
	row = binary.BigEndian.AppendUint64(row, d.incarnation)
	row = binary.BigEndian.AppendUint64(row, d.lastOrdinal)
	row = binary.BigEndian.AppendUint64(row, d.pairs)
	row = binary.BigEndian.AppendUint64(row, d.encodedBytes)
	return append(row, key...), nil
}

func decodeSourceRetirementDebt(raw []byte, generation uint64) (sourceRetirementDebt, error) {
	if len(raw) <= sourceRetirementFieldsBytes {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	edge, err := rowcodec.EdgeTupleCodec.Decode(raw[sourceRetirementFieldsBytes:])
	if err != nil || edge.Header != (rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: generation, Family: rowcodec.EdgeFamily}) {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	debt := sourceRetirementDebt{
		edge: edge, incarnation: binary.BigEndian.Uint64(raw[:8]), lastOrdinal: binary.BigEndian.Uint64(raw[8:16]),
		pairs: binary.BigEndian.Uint64(raw[16:24]), encodedBytes: binary.BigEndian.Uint64(raw[24:32]),
	}
	if debt.incarnation == 0 || debt.pairs == 0 || debt.encodedBytes == 0 {
		return sourceRetirementDebt{}, ErrInvalidManifest
	}
	return debt, nil
}

func sourceRetirementKey(generation uint64) ([]byte, error) {
	return rowcodec.FamilyPrefix(generation, rowcodec.SourceRetirementFamily)
}

func readSourceRetirementDebt(ctx context.Context, snap *tarp.Snapshot, head manifest) (sourceRetirementDebt, error) {
	if head.sourceRetirement != head.active {
		activeKey, err := sourceRetirementKey(head.active)
		if err != nil {
			return sourceRetirementDebt{}, err
		}
		found, err := rowExists(ctx, snap, string(activeKey))
		if err != nil {
			return sourceRetirementDebt{}, err
		}
		if found {
			return sourceRetirementDebt{}, fmt.Errorf("%w: active Source retirement lacks its manifest locator", ErrInvalidManifest)
		}
	}
	if head.sourceRetirement == 0 {
		return sourceRetirementDebt{}, nil
	}
	_, err := snap.GetContextWithAdmission(ctx, generationMarker(head.sourceRetirement), func(width int64) error {
		if width != 0 {
			return ErrInvalidManifest
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return sourceRetirementDebt{}, fmt.Errorf("%w: missing retired Source generation", ErrInvalidManifest)
	}
	if err != nil {
		return sourceRetirementDebt{}, err
	}
	key, err := sourceRetirementKey(head.sourceRetirement)
	if err != nil {
		return sourceRetirementDebt{}, err
	}
	raw, err := snap.GetContext(ctx, key)
	if errors.Is(err, tarp.ErrNotFound) {
		return sourceRetirementDebt{}, fmt.Errorf("%w: missing Source retirement descriptor", ErrInvalidManifest)
	}
	if err != nil {
		return sourceRetirementDebt{}, err
	}
	return decodeSourceRetirementDebt(raw, head.sourceRetirement)
}
