package security

import (
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"os"
	"testing"

	"github.com/anaregdesign/lantern/core/filewal"
	"github.com/anaregdesign/lantern/core/mutationlog"
)

func s2TestExactJournalBudget(t *testing.T, scope s2LocalScope, saltIndex int, genesis, successor []byte, commit CommitRef, deficit uint64) s2LocalScope {
	t.Helper()
	genesisDigest := s2LocalCapsuleDigest(genesis)
	successorDigest := s2LocalCapsuleDigest(successor)
	payloadBytes := func(header any, capsuleLength int) uint64 {
		t.Helper()
		encoded, err := json.Marshal(header)
		if err != nil {
			t.Fatal(err)
		}
		size, err := s2LocalPayloadSize(uint64(len(encoded)), uint64(capsuleLength))
		if err != nil {
			t.Fatal(err)
		}
		return size
	}
	const fileHeaders, recordOverhead = 85, 88
	measure := func() uint64 {
		first := s2LocalGenesisHeader{scope, 1, genesisDigest}
		second := s2LocalApplyHeader{scope.digest(), 2, genesisDigest, successorDigest, commit}
		return fileHeaders + recordOverhead*2 + payloadBytes(first, len(genesis)) + payloadBytes(second, len(successor))
	}
	// Policy is encoded in GENESIS and changes the digest in APPLY. Search
	// the canonical header lengths with the immutable capsule bytes held
	// constant, then certify the selected boundary with the full encoder.
	center := measure()
	for salt := byte(1); salt < 17; salt++ {
		scope.StoreIdentity[saltIndex] = salt
		for budget := center - 256; budget <= center+256; budget++ {
			scope.Storage.JournalBytes = budget
			if measure() != budget+deficit {
				continue
			}
			digest := scope.digest()
			first := &s2LocalRecord{kind: s2LocalGenesis, scope: scope, scopeDigest: digest, localIndex: 1,
				capsuleDigest: genesisDigest, capsule: string(genesis)}
			second := &s2LocalRecord{kind: s2LocalApply, scopeDigest: digest, localIndex: 2, previousCapsuleDigest: genesisDigest,
				capsuleDigest: successorDigest, commit: commit, capsule: string(successor)}
			a, err := s2EncodeLocalRecord(first, scope)
			if err != nil {
				t.Fatal(err)
			}
			b, err := s2EncodeLocalRecord(second, scope)
			if err != nil {
				t.Fatal(err)
			}
			if actual := uint64(fileHeaders + recordOverhead*2 + len(a) + len(b)); actual != budget+deficit {
				t.Fatalf("encoded journal bytes = %d, want %d", actual, budget+deficit)
			}
			return scope
		}
	}
	t.Fatal("no exact journal byte-boundary fixture")
	return scope
}

func s2RestoreTestReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func s2RestoreTestWriteFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func s2RestoreTestReplaceFinalPayload(t *testing.T, path string, payload []byte, mutateHeader ...func([]byte)) {
	t.Helper()
	wal := s2RestoreTestReadFile(t, path)
	offset, last := 8, 8
	for offset < len(wal) {
		last = offset
		offset += 8 + int(binary.BigEndian.Uint32(wal[offset:]))
	}
	body := append(append([]byte(nil), wal[last+8:last+44]...), payload...)
	for _, mutate := range mutateHeader {
		mutate(body[:36])
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	crc := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	_, _ = crc.Write(frame)
	_, _ = crc.Write(body)
	frame = binary.BigEndian.AppendUint32(frame, crc.Sum32())
	frame = append(frame, body...)
	s2RestoreTestWriteFile(t, path, append(wal[:last:last], frame...))
	seq := binary.BigEndian.Uint64(body)
	cut, err := filewal.InspectFileWALCut(path, seq, func(b []byte) (mutationlog.MutationOp, error) { return append([]byte(nil), b...), nil }, func(mutationlog.Entry) error { return nil })
	if err != nil {
		t.Fatal("forged bytes are not a valid physical WAL", err)
	}
	tip := s2RestoreTestReadFile(t, path+".tip")
	record := tip[len(tip)-44:]
	copy(record[8:40], cut.ChainSHA256[:])
	binary.BigEndian.PutUint32(record[40:], crc32.Checksum(record[:40], crc32.MakeTable(crc32.Castagnoli)))
	s2RestoreTestWriteFile(t, path+".tip", tip)
}
