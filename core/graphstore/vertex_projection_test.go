package graphstore

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestVertexHeaderBindsAttachmentOnOneCut(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const key = "a\x00"
	old := Vertex[string]{Value: "before", HLC: hlc.Timestamp{WallNs: 17, NodeID: db.NodeID()}, Expiration: time.Unix(500, 0).UTC()}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error { return rows.PutVertex(writer, gen, key, old) }); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	want := VertexHeader{Metadata: VertexMetadata{Expiration: old.Expiration, HLC: old.HLC}, PayloadBytes: uint64(len(old.Value)), PayloadDigest: sha256.Sum256([]byte(old.Value))}
	if header, found, err := rows.GetVertexHeader(ctx, pin.Snapshot, pin.Generation, key); err != nil || !found || header != want {
		t.Fatalf("original header = %+v/%t/%v", header, found, err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		attachment, err := rows.vertexKey(gen, rowcodec.VertexFamily, key)
		if err != nil {
			return err
		}
		forged := old
		forged.Value = "forged"
		data, err := rows.encodeVertex(key, forged)
		if err != nil {
			return err
		}
		writer.Put(attachment, data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		// Presence checks are cheap. A same-sized forged payload still
		// requires full attachment verification to detect the mismatch.
		if header, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key); err != nil || !found || header != want {
			t.Fatalf("checked header = %+v/%t/%v", header, found, err)
		}
		if _, _, err := rows.GetVertex(view.Snapshot, view.Generation, key); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("full read accepted mismatched attachment: %v", err)
		}
		if _, err := StateDigest(ctx, view.Generation, view.Snapshot); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("backup digest accepted mismatched attachment: %v", err)
		}
		for _, err := range rows.LiveVertexRange(ctx, view.Rows(), "a", "b", nil, true, false, time.Unix(1, 0)) {
			if !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("full scan accepted mismatched attachment: %v", err)
			}
			return nil
		}
		t.Fatal("full scan missed the mismatched attachment")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if vertex, found, err := rows.GetVertex(pin.Snapshot, pin.Generation, key); err != nil || !found || vertex != old {
		t.Fatalf("old pin Vertex = %+v/%t/%v", vertex, found, err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		attachment, err := rows.vertexKey(gen, rowcodec.VertexFamily, key)
		if err != nil {
			return err
		}
		writer.Delete(attachment)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if _, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key); found || !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("accepted a header without its attachment: found=%t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestChargedVertexHeaderChecksIndexedWidthBeforeReading(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	const malformed, absent = "oversized", "absent"
	var malformedKeyBytes, absentKeyBytes int
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, out Writer) error {
		badKey, err := rows.vertexKey(gen, rowcodec.VertexMetadataFamily, malformed)
		if err != nil {
			return err
		}
		missingKey, err := rows.vertexKey(gen, rowcodec.VertexMetadataFamily, absent)
		if err != nil {
			return err
		}
		malformedKeyBytes, absentKeyBytes = len(badKey), len(missingKey)
		out.Put(badKey, make([]byte, 1<<20))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		refusal := errors.Join(tarp.ErrNotFound, errors.New("header workspace unavailable"))
		for _, trial := range []struct {
			name    string
			request int
			refused error
			want    error
		}{
			{malformed, malformedKeyBytes + 1<<20, refusal, refusal},
			{malformed, malformedKeyBytes + 1<<20, nil, ErrInvalidRow},
			{absent, absentKeyBytes, nil, nil},
		} {
			var calls int
			header, found, err := rows.readVertexHeader(ctx, view.Snapshot, view.Generation, trial.name, func(bytes int) error {
				calls++
				if bytes != trial.request {
					t.Fatalf("raw header admission = %d, want %d", bytes, trial.request)
				}
				return trial.refused
			})
			if header != (VertexHeader{}) || found || calls != 1 || !errors.Is(err, trial.want) {
				t.Fatalf("charged header %q = %+v/%t/%v after %d calls", trial.name, header, found, err, calls)
			}
			if trial.refused != nil && err != refusal {
				t.Fatalf("indexed-width probe replaced the caller's refusal: %v", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexProjectionTracksExpiryAndValidatesReopen(t *testing.T) {
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(0, 0).UTC()
	ts := hlc.Timestamp{WallNs: 10}
	want := []VertexEntry[string, string]{
		{"a", Vertex[string]{Value: "body", HLC: ts, Expiration: now.Add(time.Hour)}},
		{"a\x00", Vertex[string]{Value: "permanent"}},
		{"b", Vertex[string]{Expiration: now}},
	}
	var b tarp.WriteBatch
	for _, entry := range slices.Backward(want) {
		if err := rows.PutVertex(&b, 1, entry.Key, entry.Vertex); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.PutVertex(&b, 2, "a", Vertex[string]{Value: "other generation"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(&b); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	checkKeys := func(s *tarp.Snapshot, want []string) {
		t.Helper()
		var n int
		for entry, err := range rows.LiveVertexRange(t.Context(), GenerationRows{&generationCut{snapshot: s, generation: 1}}, "", "", nil, false, true, now) {
			if err != nil || n >= len(want) || entry.Key != want[n] || entry.Vertex.Value != "" {
				t.Fatalf("projected row %d = %+v, err=%v", n, entry, err)
			}
			n++
		}
		if n != len(want) {
			t.Fatalf("got %d keys, want %d", n, len(want))
		}
	}
	checkKeys(pinned, []string{"a", "a\x00"})
	b.Reset()
	if err := errors.Join(rows.PutVertex(&b, 1, "a", Vertex[string]{Expiration: now}), rows.DeleteVertex(&b, 1, "a\x00"), rows.PutVertex(&b, 1, "b", Vertex[string]{Value: "revived"})); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(&b); err != nil {
		t.Fatal(err)
	}
	next, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	checkKeys(pinned, []string{"a", "a\x00"})
	checkKeys(next, []string{"b"})
	var verified []VertexEntry[string, string]
	for entry, err := range rows.VerifiedVertices(t.Context(), pinned, 1) {
		if err != nil {
			t.Fatal(err)
		}
		verified = append(verified, entry)
	}
	if !slices.Equal(verified, want) {
		t.Fatalf("verified rows at pinned cut = %+v, want %+v", verified, want)
	}
	var count int
	for _, err := range rows.VerifiedVertices(t.Context(), next, 1) {
		if err != nil {
			t.Fatal(err)
		}
		count++
	}
	if count != 2 {
		t.Fatalf("verified %d physical rows", count)
	}
	projected, err := rows.vertexKey(1, rowcodec.VertexMetadataFamily, "b")
	if err != nil {
		t.Fatal(err)
	}
	b.Reset()
	b.Put(projected, rowcodec.AppendMetadata(nil, now, ts))
	if err := db.Apply(&b); err != nil {
		t.Fatal(err)
	}
	bad, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	var got error
	for _, err := range rows.VerifiedVertices(t.Context(), bad, 1) {
		if err != nil {
			got = err
		}
	}
	if !errors.Is(got, ErrInvalidRow) {
		t.Fatalf("mismatched projection error = %v", got)
	}
}

func TestVerifiedVertexBytesRejectsUnknownGraphFamilies(t *testing.T) {
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	for i, family := range []byte{0, rowcodec.VertexTombstoneDeadlineFamily + 1} {
		gen := uint64(i + 1)
		key, err := rowcodec.FamilyPrefix(gen, family)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Put(key, []byte("unrecognized")); err != nil {
			t.Fatal(err)
		}
		s, err := db.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		var got error
		for _, err := range rows.VerifiedVertexBytes(t.Context(), s, gen) {
			got = err
		}
		if err := s.Close(); err != nil || !errors.Is(got, ErrInvalidRow) {
			t.Fatalf("family %d: verification %v, close %v", family, got, err)
		}
	}
}

func TestVerifiedVertexBytesChecksExpiryWatermark(t *testing.T) {
	db, err := tarp.Open(t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var batch tarp.WriteBatch
	deadline := time.Unix(100, 0)
	err = StageVertexExpiryWatermark(t.Context(), snap, &batch, 1, deadline)
	if err := errors.Join(err, snap.Close()); err != nil {
		t.Fatal(err)
	}
	if err := rows.PutVertex(&batch, 1, "survivor", Vertex[string]{Value: "kept"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Apply(&batch); err != nil {
		t.Fatal(err)
	}
	verify := func() (int, error) {
		t.Helper()
		snap, err := db.Snapshot()
		if err != nil {
			return 0, err
		}
		defer snap.Close()
		count := 0
		for v, err := range rows.VerifiedVertices(t.Context(), snap, 1) {
			if err != nil {
				return count, err
			}
			if v.Key != "survivor" || v.Vertex.Value != "kept" {
				t.Fatalf("verified unexpected Vertex %+v", v)
			}
			count++
		}
		return count, nil
	}
	if count, err := verify(); err != nil || count != 1 {
		t.Fatalf("valid watermark yielded %d Vertices, err=%v", count, err)
	}
	key, err := rowcodec.FamilyPrefix(1, rowcodec.VertexExpiryFamily)
	if err != nil {
		t.Fatal(err)
	}
	retirement, err := sourceRetirementPrefix(1)
	if err != nil {
		t.Fatal(err)
	}
	for _, malformed := range [][]byte{append(append([]byte(nil), key...), 1), key, append(retirement, 1)} {
		if err := db.Put(malformed, []byte("invalid")); err != nil {
			t.Fatal(err)
		}
		if count, err := verify(); !errors.Is(err, ErrInvalidRow) || count != 0 {
			t.Fatalf("invalid standalone row yielded %d Vertices, err=%v", count, err)
		}
		if err := db.Delete(malformed); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVerifiedVertexBytesMatchingAdmitsSelectedPairsBeforeDATA(t *testing.T) {
	for _, tc := range []struct {
		name, widthError string
		family           byte
	}{
		{"header", "invalid Vertex header size", rowcodec.VertexMetadataFamily},
		{"attachment", "indexed Vertex attachment size", rowcodec.VertexFamily},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			db, err := tarp.Open(dir, tarp.Options{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil && !errors.Is(err, tarp.ErrCorrupt) {
					t.Error(err)
				}
			})
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			const gen, key, overlay = 1, "a\x00selected", "z\x00overlay"
			original := Vertex[string]{Value: strings.Repeat("legal\x00", 128<<10)}
			physical, err := rows.vertexKey(gen, tc.family, key)
			if err != nil {
				t.Fatal(err)
			}
			discarded, err := rows.vertexKey(gen, tc.family, overlay)
			if err != nil {
				t.Fatal(err)
			}
			discardedValue := []byte("unpaired old row owned by the applied overlay")
			putSelected := func() {
				t.Helper()
				var batch tarp.WriteBatch
				if err := rows.PutVertex(&batch, gen, key, original); err != nil {
					t.Fatal(err)
				}
				if err := db.Apply(&batch); err != nil {
					t.Fatal(err)
				}
			}
			putSelected()
			prior, err := db.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = prior.Close() })
			malformed := []byte(strings.Repeat("disallowed indexed width\x00", 16<<10))
			var batch tarp.WriteBatch
			batch.Put(physical, malformed)
			batch.Put(discarded, discardedValue)
			if err := db.Apply(&batch); err != nil {
				t.Fatal(err)
			}
			verify := func() (count int, err error) {
				t.Helper()
				snap, err := db.Snapshot()
				if err != nil {
					return 0, err
				}
				defer func() { err = errors.Join(err, snap.Close()) }()
				for row, err := range rows.VerifiedVertexBytesMatching(ctx, snap, gen, func(k string) bool { return k == key }) {
					if err != nil {
						return count, err
					}
					if row.Key != key || string(row.Vertex.Value) != original.Value {
						t.Fatalf("unexpected selective result: %q (%d bytes)", row.Key, len(row.Vertex.Value))
					}
					count++
				}
				return count, nil
			}
			restore := corruptDATAValue(t, dir, malformed)
			count, refused := verify()
			restore()
			if count != 0 || !errors.Is(refused, ErrInvalidRow) || !strings.Contains(refused.Error(), tc.widthError) {
				t.Fatalf("malformed selected row reached DATA: count=%d err=%v", count, refused)
			}

			putSelected()
			if count, err := verify(); count != 1 || err != nil {
				t.Fatalf("corrected selected pair with unpaired overlay = %d/%v", count, err)
			}
			if got, found, err := rows.GetVertex(prior, gen, key); err != nil || !found || got != original {
				t.Fatalf("selected retry changed the prior pin: found=%t err=%v", found, err)
			}
			restore = corruptDATAValue(t, dir, discardedValue)
			count, err = verify()
			restore()
			if count != 1 || !errors.Is(err, tarp.ErrCorrupt) {
				t.Fatalf("selective traversal skipped discarded DATA verification: %d/%v", count, err)
			}
		})
	}
}

func TestVerifiedVertexBytesAdmitsGraphControlWidths(t *testing.T) {
	const gen = 1
	watermark, err := rowcodec.FamilyPrefix(gen, rowcodec.VertexExpiryFamily)
	if err != nil {
		t.Fatal(err)
	}
	index := tombstoneDeadlineIndexes[vertexDeadlineIndex]
	marker, revision := deadlineRowPrefix(gen, index.family), index.revisionKey(gen)
	markerValue, revisionValue := []byte(index.marker), binary.BigEndian.AppendUint64(nil, 1)
	watermarkValue := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint64(nil, 100), 123)
	for _, tc := range []struct {
		name                       string
		key, valid, invalidContent []byte
		prerequisite               tarp.Entry
		readsBefore                uint64
		cause                      error
	}{
		{
			name: "manifest", key: []byte(manifestKey), valid: manifest{node: hlc.NodeID{1}, active: gen, allocated: gen}.encode(),
			invalidContent: make([]byte, manifestSize), cause: ErrInvalidManifest,
		},
		{
			name: "deadline marker", key: marker, valid: markerValue, invalidContent: make([]byte, len(markerValue)),
			prerequisite: tarp.Entry{Key: revision, Value: revisionValue}, cause: ErrInvalidRow,
		},
		{
			name: "deadline revision", key: revision, valid: revisionValue, invalidContent: make([]byte, len(revisionValue)),
			prerequisite: tarp.Entry{Key: marker, Value: markerValue}, readsBefore: 1, cause: ErrInvalidRow,
		},
		{
			name: "Vertex expiry watermark", key: watermark, valid: watermarkValue,
			invalidContent: binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint64(nil, 100), 1e9), cause: ErrInvalidRow,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := tarp.Open(t.TempDir(), tarp.Options{ValueCacheBudgetBytes: 128 << 10})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			var batch tarp.WriteBatch
			batch.Put(tc.key, tc.valid)
			if tc.prerequisite.Key != nil {
				batch.Put(tc.prerequisite.Key, tc.prerequisite.Value)
			}
			if err := rows.PutVertex(&batch, gen, "retained", Vertex[string]{Value: "before"}); err != nil {
				t.Fatal(err)
			}
			if err := db.Apply(&batch); err != nil {
				t.Fatal(err)
			}
			old, err := db.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			verify := func(snap *tarp.Snapshot) (string, int, error) {
				t.Helper()
				charged, value := 0, ""
				charge := func(string, VertexHeader, int) error { charged++; return nil }
				for row, err := range rows.VerifiedVertexBytesWithReadCharge(ctx, snap, gen, nil, charge) {
					if err != nil {
						return value, charged, err
					}
					value = string(row.Vertex.Value)
				}
				return value, charged, nil
			}
			for _, bad := range []struct {
				value []byte
				reads uint64
			}{
				{make([]byte, 64<<10), tc.readsBefore},
				{tc.invalidContent, tc.readsBefore + 1},
			} {
				if err := db.Put(tc.key, bad.value); err != nil {
					t.Fatal(err)
				}
				cut, err := db.Snapshot()
				if err != nil {
					t.Fatal(err)
				}
				before := db.Stats().ValueCache
				value, charged, err := verify(cut)
				after := db.Stats().ValueCache
				if closeErr := cut.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if read := after.Hits + after.Misses - before.Hits - before.Misses; !errors.Is(err, tc.cause) ||
					read != bad.reads || charged != 0 || value != "" {
					t.Errorf("invalid control (%d bytes) yielded %q after %d DATA reads and %d Graph row charges: %v; want %d DATA reads and %v",
						len(bad.value), value, read, charged, err, bad.reads, tc.cause)
				}
				if v, charged, err := verify(old); err != nil || v != "before" || charged != 1 {
					t.Fatalf("old pin lost its verified input: %q/%d/%v", v, charged, err)
				}
			}
			if err := db.Put(tc.key, tc.valid); err != nil {
				t.Fatal(err)
			}
			retry, err := db.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = retry.Close() }()
			if v, charged, err := verify(retry); err != nil || v != "before" || charged != 1 {
				t.Fatalf("corrected cut did not yield the same input: %q/%d/%v", v, charged, err)
			}
		})
	}
}
