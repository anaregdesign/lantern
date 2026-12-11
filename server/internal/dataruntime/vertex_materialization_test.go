package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestVertexMaterializationRetryRetainsOnlyWinningCopySizes(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	const key, missing = "data:vertex", "data:missing"
	expiry := time.Now().Add(time.Hour).UTC()
	install := func(size int, fill byte) (*graphstore.ReadView, uint64) {
		t.Helper()
		vertex := &pb.Vertex{Key: key, Expiration: timestamppb.New(expiry), Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{fill}, size)}}
		vertex.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 1})
		vertex.Expiration.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 2})
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, key, graphstore.Vertex[*pb.Vertex]{Value: vertex, Expiration: expiry})
		}); err != nil {
			t.Fatal(err)
		}
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		header, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
		if err != nil || !found {
			t.Fatalf("Vertex header = %+v/%t/%v", header, found, err)
		}
		return view, header.PayloadBytes
	}
	old, oldSize := install(4<<10, 1)
	winning, winningSize := install(8<<10, 2)
	input := []string{key, missing, key}
	base := uint64(len(input) * vertexPositionBytes)
	limit := base + vertexRetainedFactor*winningSize + vertexFetchFactor*(winningSize+uint64(len(key)))
	refused := errors.New("allowance exhausted")
	var reservations []uint64
	budget := vertexMaterialization{base: base, reserve: func(bytes uint64) error {
		reservations = append(reservations, bytes)
		if bytes > limit {
			return refused
		}
		return nil
	}}
	borrow := budget.borrow(func(_ context.Context, visit func(graphRead) error) error {
		for _, cut := range []*graphstore.ReadView{old, winning} {
			if err := visit(graphRead{cut: cut, rows: rows, now: time.Now()}); err != nil {
				return err
			}
		}
		return nil
	})
	found, misses, err := graphread.GetVertices(ctx, borrow, input, vertexReadResult, budget.copyValue)
	if err != nil || !slices.Equal(misses, []string{missing}) || len(found) != 2 ||
		!bytes.Equal(found[0].GetBytes(), bytes.Repeat([]byte{2}, 8<<10)) ||
		!proto.Equal(found[0], found[1]) {
		t.Fatalf("replayed batch = %d values, %v missing, err %v", len(found), misses, err)
	}
	// Each attempt checks two distinct keys and fetches exactly one
	// attachment. The duplicate's mutable bytes are copied only once.
	wantRetained := base + vertexRetainedFactor*winningSize + vertexRetainedFactor*((8<<10)+6)
	want := []uint64{
		base + vertexFetchFactor*uint64(len(key)),
		base + vertexRetainedFactor*oldSize + vertexFetchFactor*(oldSize+uint64(len(key))),
		base + vertexRetainedFactor*oldSize + vertexFetchFactor*uint64(len(missing)),
		base + vertexFetchFactor*uint64(len(key)),
		limit,
		base + vertexRetainedFactor*winningSize + vertexFetchFactor*uint64(len(missing)),
		wantRetained,
	}
	if !slices.Equal(reservations, want) {
		t.Fatalf("one physical fetch per attempt and one duplicate copy = %v, want %v", reservations, want)
	}
	found[0].GetBytes()[0] ^= 1
	found[0].ProtoReflect().GetUnknown()[2] ^= 1
	found[0].GetExpiration().ProtoReflect().GetUnknown()[2] ^= 1
	if found[1].GetBytes()[0] != 2 || found[1].ProtoReflect().GetUnknown()[2] != 1 ||
		found[1].GetExpiration().ProtoReflect().GetUnknown()[2] != 2 {
		t.Fatal("admitted duplicate shared mutable payload bytes")
	}
}

func TestVertexMaterializationReservesBeforeAttachmentAndKeepsReadFailure(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	const key = "data:vertex"
	value := &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{7}, 8192)}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, key, graphstore.Vertex[*pb.Vertex]{Value: value})
	}); err != nil {
		t.Fatal(err)
	}
	refused := connect.NewError(connect.CodeResourceExhausted, errors.New("no Vertex working bytes"))
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		read := graphRead{cut: view, rows: rows, now: time.Now()}
		calls := 0
		budget := vertexMaterialization{reserve: func(uint64) error {
			calls++
			if calls == 2 {
				return refused
			}
			return nil
		}}
		if result, found, err := budget.fetch(ctx, read, key); result != nil || found || err != refused {
			t.Fatalf("refused attachment became a partial value or different status: %t/%v", found, err)
		}
		calls = 0
		budget.reserve = func(uint64) error {
			calls++
			if calls == 2 {
				// Header evidence is already in hand. The application
				// still must read the attachment from this exact pin.
				return view.Close()
			}
			return nil
		}
		if result, found, err := budget.fetch(ctx, read, key); result != nil || found || connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("admitted attachment bypassed its original pin: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVertexMaterializationDecodedCacheKeepsVerifiedPointRead(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	const key = "data:vertex"
	now := time.Unix(1_800_000_000, 0).UTC()
	expiry := now.Add(time.Hour)
	install := func(key string, fill byte, corrupt bool) *pb.Vertex {
		t.Helper()
		payload := bytes.Repeat([]byte{fill}, 512)
		value := &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: payload}, Expiration: timestamppb.New(expiry)}
		value.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 1})
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			attachment := &corruptVertexAttachmentWriter{Writer: writer, payload: payload}
			if corrupt {
				writer = attachment
			}
			err := rows.PutVertex(writer, gen, key, graphstore.Vertex[*pb.Vertex]{Value: value, Expiration: expiry})
			if corrupt && !attachment.corrupted {
				t.Fatal("fixture did not alter the attachment")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return value
	}
	read := func(key string, now time.Time, material vertexMaterialization) (*pb.Vertex, bool, error) {
		t.Helper()
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		defer view.Close()
		return material.fetch(ctx, graphRead{cut: view, rows: rows, now: now}, key)
	}
	var runtime ServingRuntime
	if limit, stats := runtime.VertexDecodeCacheStats(); limit != 0 || stats.Entries != 0 {
		t.Fatal("the default runtime retained decoded Vertices")
	}
	const limit = 4 << 10
	runtime.ConfigureVertexDecodeCache(limit)
	t.Cleanup(func() { _ = runtime.Close() })
	material := vertexMaterialization{decodeCache: runtime.vertexDecodeCache, reserve: func(uint64) error { return nil }}
	original := install(key, 1, false)
	first, found, err := read(key, now, material)
	if err != nil || !found || !proto.Equal(first, original) {
		t.Fatal("initial read did not retain exact Vertex", err)
	}
	first.GetBytes()[0] ^= 1
	first.ProtoReflect().GetUnknown()[2] ^= 1
	install("data:unrelated", 2, false)
	second, found, err := read(key, now, material)
	if err != nil || !found || !proto.Equal(second, original) {
		t.Fatal("unchanged row did not retain its exact value across another key's update", err)
	}
	second.GetBytes()[0] ^= 1
	second.ProtoReflect().GetUnknown()[2] ^= 1
	if _, stats := runtime.VertexDecodeCacheStats(); stats.Hits != 1 || stats.Misses != 1 || stats.Entries != 1 || stats.Bytes > limit {
		t.Fatalf("one retained row across unchanged revisions: %+v", stats)
	}

	newer := install(key, 3, false)
	if got, found, err := read(key, now, material); err != nil || !found || !proto.Equal(got, newer) {
		t.Fatal("same-key replacement reused the old payload", err)
	}
	if _, stats := runtime.VertexDecodeCacheStats(); stats.Evictions != 1 || stats.Entries != 1 || stats.Bytes > limit {
		t.Fatalf("replacement cache bytes and eviction: %+v", stats)
	}
	if value, found, err := read(key, expiry, material); value != nil || found || err != nil {
		t.Fatalf("warm value survived its exact expiry: %t/%v", found, err)
	}
	refused := errors.New("no Vertex fetch allowance")
	refusal := material
	refusal.reserve = func(bytes uint64) error {
		if bytes > vertexFetchFactor*uint64(len(key)) {
			return refused
		}
		return nil
	}
	if value, found, err := read(key, now, refusal); value != nil || found || err != refused {
		t.Fatalf("warm value bypassed attachment admission: %t/%v", found, err)
	}
	var small ServingRuntime
	small.ConfigureVertexDecodeCache(1)
	t.Cleanup(func() { _ = small.Close() })
	limited := material
	limited.decodeCache = small.vertexDecodeCache
	if value, found, err := read(key, now, limited); err != nil || !found || !proto.Equal(value, newer) {
		t.Fatal("cache admission refused an otherwise valid point read", err)
	}
	if _, stats := small.VertexDecodeCacheStats(); stats.Rejected != 1 || stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("cache retained a row beyond its limit: %+v", stats)
	}

	// The rewritten attachment has the warm row's exact authoritative header.
	install(key, 3, true)
	for _, observation := range []time.Time{now, expiry} {
		if value, found, err := read(key, observation, material); value != nil || found || connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("warm cache hid corrupt attachment at %v: %t/%v", observation, found, err)
		}
	}
	if _, stats := runtime.VertexDecodeCacheStats(); stats.Hits != 1 || stats.Misses != 2 {
		t.Fatalf("refused, expired, and corrupt reads reached the cache: %+v", stats)
	}
}

func TestVertexMaterializationRejectsCorruptElapsedAttachment(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	const key = "data:elapsed"
	now := time.Now()
	expiry := now.Add(-time.Second).UTC()
	payload := bytes.Repeat([]byte{7}, 8192)
	value := &pb.Vertex{Key: key, Expiration: timestamppb.New(expiry), Value: &pb.Vertex_Bytes{Bytes: payload}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		writer := &corruptVertexAttachmentWriter{Writer: w, payload: payload}
		if err := rows.PutVertex(writer, gen, key, graphstore.Vertex[*pb.Vertex]{Value: value, Expiration: expiry}); err != nil {
			return err
		}
		if !writer.corrupted {
			t.Fatal("the fixture never wrote a corrupt Vertex attachment")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		budget := vertexMaterialization{reserve: func(uint64) error { return nil }}
		read := graphRead{cut: view, rows: rows, now: now}
		if result, found, err := budget.fetch(ctx, read, key); result != nil || found || connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("admitted expired Vertex bypassed attachment validation: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type corruptVertexAttachmentWriter struct {
	graphstore.Writer
	payload   []byte
	corrupted bool
}

func (w *corruptVertexAttachmentWriter) Put(key, value []byte) {
	if i := bytes.Index(value, w.payload); i >= 0 {
		// Keep the exact key and byte length without updating its header.
		value = bytes.Clone(value)
		value[i] ^= 1
		w.corrupted = true
	}
	w.Writer.Put(key, value)
}

func TestVertexPageMaterializationCountsOnlyRetainedRows(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"data:a", "data:b", "data:c", "data:d"}
	expired := time.Unix(1, 0).UTC()
	sizes := make([]uint64, len(keys))
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i, key := range keys {
			value := &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{byte(i)}, 64<<10)}}
			vertex := graphstore.Vertex[*pb.Vertex]{Value: value}
			if i == 1 {
				vertex.Expiration = expired
				value.Expiration = timestamppb.New(expired)
			}
			sizes[i] = uint64(1 + proto.Size(value))
			if err := rows.PutVertex(w, gen, key, vertex); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const base = uint64(vertexPositionBytes)
	var want = []uint64{base}
	retained := base
	for i, key := range keys {
		// The graph tuple has a 10-byte header and a 2-byte terminator.
		keyWork := vertexRangeKeyWork(12 + len(key))
		want = append(want, retained+keyWork, retained+keyWork)
		shell := base + uint64(len(key))
		scratch := keyWork + vertexFetchFactor*(uint64(len(key))+sizes[i])
		if i == 0 || i == 2 {
			retained += shell + vertexRetainedFactor*sizes[i]
		} else {
			scratch += shell
		}
		want = append(want, retained+scratch)
	}
	want = append(want, retained+64*uint64(len(keys[2])+32)) // final cursor
	var requests []uint64
	var finished []uint64
	ctx = requestbudget.WithResponseWorkspace(ctx, func(uint64) error {
		t.Fatal("Vertex page used the request-lifetime workspace")
		return nil
	}, requestbudget.ResponseWorkspace{
		Reserve: func(request uint64) error {
			requests = append(requests, request)
			return nil
		},
		Finish: func(retained uint64) error {
			if pins := db.StorageObservation().GraphReadViews; pins != 0 {
				t.Fatalf("page returned the loan with %d open graph views", pins)
			}
			finished = append(finished, retained)
			return nil
		},
	})
	executor := NewExecutor(nil)
	executor.runtime = &ServingRuntime{tarp: &tarpRelay{db: db}}
	response, err := executor.ScanVertices(ctx, &pb.ScanVerticesRequest{Prefix: "data:", Limit: 2})
	actual := response.GetVertices()
	if err != nil || len(actual) != 2 || actual[0].GetKey() != keys[0] || actual[1].GetKey() != keys[2] {
		t.Fatalf("Scan = %v, %v", response, err)
	}
	cursor, err := decodeCursor(response.GetNextCursor())
	if err != nil || cursor.LastKey != keys[2] {
		t.Fatalf("cursor = %v, %v", cursor, err)
	}
	if !slices.Equal(requests, want) {
		t.Fatalf("retained and scratch charges = %v, want %v", requests, want)
	}
	if !slices.Equal(finished, want[len(want)-1:]) || finished[0] >= slices.Max(requests) {
		t.Fatalf("workspace retained more than the completed page and cursor: finished %v, requested %v", finished, requests)
	}
}

func TestVertexPageMaterializationValidatesDiscardedAttachments(t *testing.T) {
	for _, fixture := range []struct {
		name      string
		expires   time.Time
		malformed bool
	}{
		{name: "ElapsedBeforeCompletion", expires: time.Unix(1, 0).UTC()},
		{name: "LiveLookAhead"},
		{name: "LiveLookAheadMalformedValue", malformed: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := diskRows()
			if err != nil {
				t.Fatal(err)
			}
			const first, bad = "data:a", "data:b"
			payload := bytes.Repeat([]byte{7}, 8192)
			value := &pb.Vertex{Key: bad, Value: &pb.Vertex_Bytes{Bytes: payload}}
			if !fixture.expires.IsZero() {
				value.Expiration = timestamppb.New(fixture.expires)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if err := rows.PutVertex(w, gen, first, graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: first}}); err != nil {
					return err
				}
				if fixture.malformed {
					raw, err := graphstore.NewRows[string, []byte](tarp.StringCodec{}, tarp.BytesCodec{})
					if err != nil {
						return err
					}
					// Valid LGS4 pair with a malformed Lantern protobuf.
					return raw.PutVertex(w, gen, bad, graphstore.Vertex[[]byte]{Value: []byte{1, 0xff}})
				}
				corrupt := &corruptVertexAttachmentWriter{Writer: w, payload: payload}
				if err := rows.PutVertex(corrupt, gen, bad, graphstore.Vertex[*pb.Vertex]{Value: value, Expiration: fixture.expires}); err != nil {
					return err
				}
				if !corrupt.corrupted {
					t.Fatal("the fixture never wrote a corrupt Vertex attachment")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			executor := NewExecutor(nil)
			executor.runtime = &ServingRuntime{tarp: &tarpRelay{db: db}}
			ctx = requestbudget.WithResponseMaterialization(ctx, func(uint64) error { return nil })
			request := &pb.ScanVerticesRequest{Prefix: "data:", Limit: 1}
			if response, err := executor.ScanVertices(ctx, request); response != nil || connect.CodeOf(err) != connect.CodeDataLoss {
				t.Fatalf("corrupt attachment produced a partial page or wrong status: %t/%v", response != nil, err)
			}
			calls := 0
			refused := connect.NewError(connect.CodeResourceExhausted, errors.New("no room for the second attachment"))
			closed := false
			limited := requestbudget.WithResponseWorkspace(ctx, func(uint64) error {
				t.Fatal("read bypassed the scoped reservation")
				return nil
			}, requestbudget.ResponseWorkspace{
				Reserve: func(uint64) error {
					calls++
					if calls == 7 { // response shell, then two keys and one attachment per row
						return refused
					}
					return nil
				},
				Finish: func(retained uint64) error {
					if closed || retained != 0 || db.StorageObservation().GraphReadViews != 0 {
						t.Fatal("refused page did not return its entire workspace after closing its cut")
					}
					closed = true
					return nil
				},
			})
			if response, err := executor.ScanVertices(limited, request); response != nil || err != refused || !closed {
				t.Fatalf("refusal competed with attachment validation: %t/%v", response != nil, err)
			}
			if response, err := executor.ScanVertexKeys(ctx, &pb.ScanVertexKeysRequest{Prefix: "data:", Limit: 1}); err != nil || !slices.Equal(response.GetKeys(), []string{first}) {
				t.Fatalf("keys-only scan read the attachment: %v/%v", response, err)
			}
		})
	}
}

func TestVertexPointWorkspaceKeepsDuplicateOutputAfterCut(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openStoredPrefixRuntime(t, t.TempDir())
	const key = "vertex"
	value := bytes.Repeat([]byte{7}, 32<<10)
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: value}}}); err != nil {
		t.Fatal(err)
	}
	db := runtime.GraphStore()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	var encoded uint64
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		header, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
		if err != nil || !found {
			t.Fatalf("missing stored header: %v", err)
		}
		encoded = header.PayloadBytes
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := 2*vertexPositionBytes + vertexRetainedFactor*(encoded+uint64(len(value)))
	var peak, kept uint64
	var returned int
	borrowed := requestbudget.WithResponseWorkspace(ctx, func(uint64) error {
		t.Fatal("point read bypassed the scoped reservation")
		return nil
	}, requestbudget.ResponseWorkspace{
		Reserve: func(required uint64) error {
			peak = max(peak, required)
			return nil
		},
		Finish: func(retained uint64) error {
			if pins := db.StorageObservation().GraphReadViews; pins != 0 {
				t.Fatalf("point read returned the workspace with %d graph views", pins)
			}
			returned++
			kept = retained
			return nil
		},
	})
	response, err := executor.GetVertices(borrowed, &pb.GetVerticesRequest{Keys: []string{key, key}})
	if err != nil || len(response.GetVertices()) != 2 || returned != 1 || kept != want || peak <= kept {
		t.Fatalf("point result: %d vertices, %d releases, retained=%d (want %d) peak=%d, err=%v",
			len(response.GetVertices()), returned, kept, want, peak, err)
	}
	response.GetVertices()[0].GetBytes()[0] = 0
	if !bytes.Equal(response.GetVertices()[1].GetBytes(), value) {
		t.Fatal("releasing working credit changed duplicate response ownership")
	}
}
