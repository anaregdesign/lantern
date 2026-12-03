package receiptdeadline

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"iter"
	"math"
	"slices"
	"testing"
)

type rows map[Prefix][]byte

func (table rows) load(key Prefix) ([]byte, bool, error) {
	raw, present := table[key]
	return raw, present, nil
}

func (table rows) emit(key Prefix, raw []byte) error {
	if len(raw) == 0 {
		delete(table, key)
	} else {
		table[key] = bytes.Clone(raw)
	}
	return nil
}

func sequence(entries []Entry) iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		for _, entry := range entries {
			if !yield(entry, nil) {
				return
			}
		}
	}
}

func effects(entries []Effect) iter.Seq2[Effect, error] {
	return func(yield func(Effect, error) bool) {
		for _, effect := range entries {
			if !yield(effect, nil) {
				return
			}
		}
	}
}

func TestOrderedAndOutOfOrderEffectsAgree(t *testing.T) {
	entries := []Entry{
		{1, 10, sha256.Sum256([]byte("a"))},
		{1, 19, sha256.Sum256([]byte("b"))},
		{0, 2, sha256.Sum256([]byte("c"))},
		{0x0f, 21, sha256.Sum256([]byte("d"))},
		{0x10, 30, sha256.Sum256([]byte("e"))},
		{0x1000, 51, sha256.Sum256([]byte("f"))},
		{1 << 63, 71, sha256.Sum256([]byte("g"))},
		{math.MaxUint64, 88, sha256.Sum256([]byte("h"))},
	}
	ordered := slices.Clone(entries)
	slices.SortStableFunc(ordered, func(a, b Entry) int {
		if a.Deadline < b.Deadline {
			return -1
		}
		if a.Deadline > b.Deadline {
			return 1
		}
		return 0
	})
	table := make(rows)
	var root Witness
	for _, entry := range entries {
		var err error
		changed := 0
		root, err = ChangeOrdered(root, effects([]Effect{{Entry: entry}}), table.load, func(key Prefix, raw []byte) error {
			changed++
			return table.emit(key, raw)
		})
		if err != nil || changed > leafDepth {
			t.Fatalf("write deadline %d used %d nodes: %v", entry.Deadline, changed, err)
		}
	}
	assertEquivalent(t, table, root, ordered)
	for _, highWater := range []uint64{0, 1, 2, 0x0e, 0x0f, 0x10, 0x11, 0xfff, 0x1000, 1 << 63, math.MaxUint64 - 1, math.MaxUint64} {
		assertLive(t, table, root, highWater, ordered)
	}
	greater := rows{}
	for key, raw := range table {
		greater[key] = bytes.Clone(raw)
	}
	prior := root
	for _, expired := range ordered[:3] {
		var err error
		root, err = ChangeOrdered(root, effects([]Effect{{Entry: expired, Remove: true}}), table.load, table.emit)
		if err != nil {
			t.Fatal(err)
		}
	}
	assertEquivalent(t, table, root, ordered[3:])
	assertLive(t, table, root, ordered[2].Deadline, ordered)
	assertLive(t, greater, prior, 0, ordered)
	for _, removed := range ordered[3:] {
		var err error
		root, err = ChangeOrdered(root, effects([]Effect{{Entry: removed, Remove: true}}), table.load, table.emit)
		if err != nil {
			t.Fatal(err)
		}
	}
	assertEquivalent(t, table, root, nil)
}

func TestOrderedBatchTouchesEachNodeOnce(t *testing.T) {
	entries := []Entry{
		{0x100, 10, sha256.Sum256([]byte("expire"))},
		{0x120, 13, sha256.Sum256([]byte("keep"))},
	}
	table := make(rows)
	root, err := Build(sequence(entries), table.emit)
	if err != nil {
		t.Fatal(err)
	}
	const maxReceiptItems = 10_000
	items := make([]Effect, 0, maxReceiptItems+1)
	items = append(items, Effect{Entry: entries[0], Remove: true})
	want := make([]Entry, 0, maxReceiptItems+1)
	for i := range maxReceiptItems {
		record := Entry{Deadline: 0x110, Bytes: uint64(i) + 1, Digest: sha256.Sum256([]byte{byte(i), byte(i >> 8)})}
		items = append(items, Effect{Entry: record})
		want = append(want, record)
	}
	want = append(want, entries[1])
	var duplicated Prefix
	looked := make(map[Prefix]bool)
	emitted := make(map[Prefix]bool)
	root, err = ChangeOrdered(root, effects(items), func(prefix Prefix) ([]byte, bool, error) {
		if looked[prefix] {
			duplicated = prefix
			return nil, false, ErrProof
		}
		looked[prefix] = true
		return table.load(prefix)
	}, func(prefix Prefix, raw []byte) error {
		if emitted[prefix] {
			duplicated = prefix
			return ErrProof
		}
		emitted[prefix] = true
		return table.emit(prefix, raw)
	})
	if err != nil || len(emitted) != leafDepth+1 || len(looked) != len(emitted) {
		t.Fatalf("equal deadlines edited %d nodes, loaded %d, repeated %+v: %v", len(emitted), len(looked), duplicated, err)
	}
	assertEquivalent(t, table, root, want)
	assertLive(t, table, root, 0x110, want)
}

func TestDeadlineProofRejectsCorruption(t *testing.T) {
	entries := []Entry{
		{0x102, 10, sha256.Sum256([]byte("one"))},
		{0x103, 20, sha256.Sum256([]byte("two"))},
		{0x107, 30, sha256.Sum256([]byte("three"))},
	}
	table := make(rows)
	root, err := Build(sequence(entries), table.emit)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("missing internal member", func(t *testing.T) {
		key := atDepth(entries[0].Deadline, 15)
		before := table[key]
		delete(table, key)
		defer func() { table[key] = before }()
		if live, err := After(root, entries[0].Deadline, table.load); !errors.Is(err, ErrProof) || live != (Live{}) {
			t.Fatalf("missing node: %+v, %v", live, err)
		}
	})
	t.Run("same-size substitution", func(t *testing.T) {
		key := atDepth(entries[1].Deadline, 15)
		before := table[key]
		defer func() { table[key] = before }()
		table[key] = bytes.Clone(before)
		table[key][len(before)-sha256.Size-1] ^= 1
		if live, err := After(root, entries[0].Deadline, table.load); !errors.Is(err, ErrProof) || live != (Live{}) {
			t.Fatalf("substituted node: %+v, %v", live, err)
		}
	})
	t.Run("manifest count or bytes drift", func(t *testing.T) {
		for _, adjust := range []func(*Witness){func(w *Witness) { w.Count++ }, func(w *Witness) { w.Bytes++ }, func(w *Witness) { w.Digest[0] ^= 1 }} {
			altered := root
			adjust(&altered)
			if live, err := After(altered, 0, table.load); !errors.Is(err, ErrProof) || live != (Live{}) {
				t.Fatalf("manifest drift: %+v, %v", live, err)
			}
		}
	})
	t.Run("orphan node needs full certification", func(t *testing.T) {
		orphan := Prefix{depth: 1, bits: 1 << 60}
		table[orphan] = bytes.Clone(table[Prefix{depth: 1}])
		defer delete(table, orphan)
		if err := verify(table, root, entries); !errors.Is(err, ErrProof) {
			t.Fatal(err)
		}
	})
	t.Run("present empty row at empty root", func(t *testing.T) {
		empty := rows{Prefix{}: {}}
		if _, err := After(Witness{}, 0, empty.load); !errors.Is(err, ErrProof) {
			t.Fatal(err)
		}
	})
	t.Run("disordered primary stream", func(t *testing.T) {
		disordered := []Entry{entries[1], entries[0]}
		if _, err := Build(sequence(disordered), func(Prefix, []byte) error { return nil }); !errors.Is(err, ErrProof) {
			t.Fatal(err)
		}
	})
}

func assertLive(t *testing.T, table rows, root Witness, highWater uint64, ordered []Entry) {
	t.Helper()
	count := 0
	got, err := After(root, highWater, func(key Prefix) ([]byte, bool, error) {
		count++
		return table.load(key)
	})
	if err != nil || count > 2*leafDepth {
		t.Fatalf("read after %d used %d nodes: %v", highWater, count, err)
	}
	var want Live
	for _, entry := range ordered {
		if entry.Deadline <= highWater {
			continue
		}
		if want.Count == 0 {
			want.Oldest = entry.Deadline
		}
		want.Count++
		want.Bytes += entry.Bytes
		for i, value := range entry.Digest {
			want.Digest[i] ^= value
		}
	}
	if got != want {
		t.Fatalf("usage after %d = %+v, want %+v", highWater, got, want)
	}
}

func assertEquivalent(t *testing.T, table rows, expected Witness, ordered []Entry) {
	t.Helper()
	if err := verify(table, expected, ordered); err != nil {
		t.Fatal(err)
	}
}

func verify(table rows, expected Witness, ordered []Entry) error {
	remaining := len(table)
	root, err := Build(sequence(ordered), func(key Prefix, raw []byte) error {
		if remaining == 0 || !bytes.Equal(table[key], raw) {
			return ErrProof
		}
		remaining--
		return nil
	})
	if err != nil {
		return err
	}
	if root != expected || remaining != 0 {
		return ErrProof
	}
	return nil
}
