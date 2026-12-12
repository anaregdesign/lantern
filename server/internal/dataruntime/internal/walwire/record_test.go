package walwire

import (
	"bytes"
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

func TestRelayRecordOriginalProofTail(t *testing.T) {
	const prefix = 32
	body := []byte("canonical unsigned record")
	proof := bytes.Repeat([]byte{0x5b}, historycoverage.OriginalProofBytes)
	unsigned, err := EncodeRecordWithProofSpace(KindGraph, body, prefix)
	if err != nil {
		t.Fatal(err)
	}
	unsigned[0] = 0xb9
	if kind, decoded, err := DecodeRecord(unsigned[prefix:]); err != nil || kind != KindGraph || !bytes.Equal(decoded, body) {
		t.Fatalf("prepared unsigned record: %d %x %v", kind, decoded, err)
	}
	if _, err := AppendOriginalProof(unsigned, prefix, proof[:len(proof)-1]); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("short proof attached: %v", err)
	}
	if _, err := AppendOriginalProof(bytes.Clone(unsigned)[:len(unsigned):len(unsigned)], prefix, proof); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("proof attached without bounded reserved capacity: %v", err)
	}
	signed, err := AppendOriginalProof(unsigned, prefix, proof)
	if err != nil || len(signed) != len(unsigned)+len(proof) || signed[0] != 0xb9 || &signed[0] != &unsigned[0] {
		t.Fatalf("fixed proof was not sealed in its original allocation: %v", err)
	}
	signed = signed[prefix:]
	if kind, decoded, tail, err := DecodeRecordWithProof(signed); err != nil || kind != KindGraph ||
		!bytes.Equal(decoded, body) || cap(decoded) != len(decoded) || !bytes.Equal(tail, proof) {
		t.Fatalf("signed framing did not separate body and proof: %d %x %x %v", kind, decoded, tail, err)
	}
	if _, _, err := DecodeRecord(signed); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("signed record accepted by unsigned reader: %v", err)
	}
	for _, tc := range []struct {
		name string
		edit func([]byte) []byte
	}{
		{"unset proof flag", func(raw []byte) []byte { raw[9] = 0; return raw }},
		{"unknown proof flag", func(raw []byte) []byte { raw[9] = 2; return raw }},
		{"reserved byte", func(raw []byte) []byte { raw[10] = 1; return raw }},
		{"wrong body length", func(raw []byte) []byte { raw[15]++; return raw }},
		{"short proof", func(raw []byte) []byte { return raw[:len(raw)-1] }},
		{"duplicate proof", func(raw []byte) []byte { return append(raw, proof...) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := DecodeRecordWithProof(tc.edit(bytes.Clone(signed))); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("malformed signed record accepted: %v", err)
			}
		})
	}
}

func TestRelayRecordProofSharesPhysicalLimit(t *testing.T) {
	maxBody := make([]byte, MaxRecordBytes-RecordHeaderSize-historycoverage.OriginalProofBytes+1)
	if _, err := EncodeRecordWithProofSpace(KindGraph, maxBody, 32); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("proof reserved beyond physical limit: %v", err)
	}
	encoded, err := EncodeRecordWithProofSpace(KindGraph, maxBody[:len(maxBody)-1], 32)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = AppendOriginalProof(encoded, 32, make([]byte, historycoverage.OriginalProofBytes))
	if err != nil || len(encoded)-32 != MaxRecordBytes {
		t.Fatalf("exact physical ceiling rejected: size=%d err=%v", len(encoded)-32, err)
	}
}
