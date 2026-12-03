package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

func TestEdgesFromExpirationEncoding(t *testing.T) {
	inputs := []EdgeInput{
		{Tail: "a", Head: "b"},
		{Tail: "a", Head: "c", Expiration: time.Unix(-1, 0).UTC()},
		{Tail: "a", Head: "d", Expiration: time.Unix(0, 0).UTC()},
		{Tail: "a", Head: "e", Expiration: time.Unix(0, 500_000_000).UTC()},
	}
	edges := edgesFrom(inputs)
	if len(edges) != len(inputs) || edges[0].Expiration != nil {
		t.Fatalf("omitted edge expiration encoded as %+v", edges)
	}
	for i := 1; i < len(inputs); i++ {
		if edges[i].Expiration == nil || !edges[i].Expiration.AsTime().Equal(inputs[i].Expiration) {
			t.Errorf("edge[%d] expiration = %v, want %v", i, edges[i].Expiration, inputs[i].Expiration)
		}
	}
}

func TestEdgeMutationBlindChunksHideAllEffectsAndPreserveContributionIDs(t *testing.T) {
	inputs := []EdgeInput{{Tail: "a", Head: "b", Weight: 1}, {Tail: "a", Head: "c", Weight: 1}, {Tail: "a", Head: "d", Weight: 1}}
	ids := [][]byte{bytes.Repeat([]byte{1}, 24), bytes.Repeat([]byte{2}, 24), bytes.Repeat([]byte{3}, 24)}
	refs := []EdgeRef{{Tail: "a", Head: "b"}, {Tail: "a", Head: "c"}, {Tail: "a", Head: "d"}}
	for _, failLast := range []bool{false, true} {
		for _, kind := range []string{"add", "put", "delete"} {
			fake := &blindMutationClient{failLast: failLast}
			l := &Lantern{client: fake, opts: options{batchChunkSize: 1, retry: testRetryPolicy(3)}}
			if failLast && kind == "put" {
				// Exercise the later-chunk failure without changing Put's
				// existing opt-in idempotent transport retry contract.
				l.opts.retry = nil
			}
			var err error
			switch kind {
			case "add":
				var effects []float32
				effects, err = l.addEdgesWithIDs(context.Background(), inputs, ids)
				if effects != nil {
					t.Fatal("blind Add exposed weights")
				}
				for i, req := range fake.addRequests {
					if len(req.ContribIds) != 1 || !bytes.Equal(req.ContribIds[0], ids[i]) {
						t.Fatal("accepted chunk reused another contribution ID", i)
					}
				}
			case "put":
				var effects []EdgePutResult
				effects, err = l.PutEdges(context.Background(), inputs)
				if effects != nil {
					t.Fatal("blind Put exposed outcomes")
				}
			case "delete":
				var count int
				count, err = l.DeleteEdges(context.Background(), refs)
				if count != 0 {
					t.Fatal("blind Delete exposed actual count", count)
				}
			}
			if fake.calls != 3 {
				t.Fatal("a new chunk was skipped or resent", kind, fake.calls)
			}
			if failLast {
				var batch *BatchError
				if !errors.As(err, &batch) || batch.Written != 2 || !errors.Is(err, ErrUnavailable) {
					t.Fatal("later failure became complete acceptance", kind, err)
				}
			} else if _, accepted := err.(*MutationAcceptance); !accepted {
				t.Fatal("missing complete-call acknowledgement", kind, err)
			}
		}
	}
}

func TestEdgeSingularBlindFacadesReturnTypedAcknowledgement(t *testing.T) {
	fake := &blindMutationClient{calls: 1}
	l := &Lantern{client: fake}
	if value, err := l.AddEdge(context.Background(), "a", "b", 1, 0); value != 0 {
		t.Fatal("weight fabricated")
	} else if _, accepted := err.(*MutationAcceptance); !accepted {
		t.Fatal(err)
	}
	fake.calls = 1
	if value, err := l.PutEdge(context.Background(), "a", "b", 1, 0); value != 0 {
		t.Fatal("outcome fabricated")
	} else if _, accepted := err.(*MutationAcceptance); !accepted {
		t.Fatal(err)
	}
	if value, err := l.DeleteEdge(context.Background(), "a", "b"); value {
		t.Fatal("existence fabricated")
	} else if _, accepted := err.(*MutationAcceptance); !accepted {
		t.Fatal(err)
	}
}

// decodeContribID splits a 24-byte ContribID into its packed (seq, idx)
// suffix, mirroring nextContribIDs' big-endian (seq<<16)|idx layout.
func decodeContribID(t *testing.T, id []byte) (seq uint64, idx uint16) {
	t.Helper()
	if len(id) != 24 {
		t.Fatalf("contrib_id must be 24 bytes, got %d", len(id))
	}
	packed := binary.BigEndian.Uint64(id[16:])
	return packed >> 16, uint16(packed & 0xffff)
}

// TestNextContribIDs pins the per-call idempotency-key generator (#588): it
// is nil unless WithIdempotentAdds opted in, packs the client nonce in the
// high 16 bytes and an index-aligned (seq<<16)|idx in the low 8, shares one
// seq across all keys of a single call, and advances the seq on the next
// call while keeping the nonce stable.
func TestNextContribIDs(t *testing.T) {
	t.Run("nil when idempotency disabled", func(t *testing.T) {
		l := mustLantern(t)
		if ids := l.nextContribIDs(3); ids != nil {
			t.Fatalf("disabled client must return nil, got %d ids", len(ids))
		}
	})
	t.Run("nil for non-positive n even when enabled", func(t *testing.T) {
		l := mustLantern(t, WithIdempotentAdds())
		if ids := l.nextContribIDs(0); ids != nil {
			t.Fatalf("n=0 must return nil, got %d", len(ids))
		}
		if ids := l.nextContribIDs(-1); ids != nil {
			t.Fatalf("n<0 must return nil, got %d", len(ids))
		}
	})
	t.Run("layout: nonce prefix + index-aligned shared seq", func(t *testing.T) {
		l := mustLantern(t, WithIdempotentAdds())
		ids := l.nextContribIDs(3)
		if len(ids) != 3 {
			t.Fatalf("want 3 ids, got %d", len(ids))
		}
		var seq0 uint64
		for i, id := range ids {
			if !bytes.Equal(id[:16], ids[0][:16]) {
				t.Fatalf("id %d prefix must match the first ID in the call", i)
			}
			seq, idx := decodeContribID(t, id)
			if int(idx) != i {
				t.Fatalf("id %d index want %d got %d", i, i, idx)
			}
			if i == 0 {
				seq0 = seq
			} else if seq != seq0 {
				t.Fatalf("all ids in one call share a seq; id %d seq %d != %d", i, seq, seq0)
			}
		}
	})
	t.Run("callSeq advances per call; nonce stable", func(t *testing.T) {
		l := mustLantern(t, WithIdempotentAdds())
		first := l.nextContribIDs(1)[0]
		second := l.nextContribIDs(1)[0]
		seqA, _ := decodeContribID(t, first)
		seqB, _ := decodeContribID(t, second)
		if seqB <= seqA {
			t.Fatalf("callSeq must increase per call: %d then %d", seqA, seqB)
		}
		if !bytes.Equal(first[:16], second[:16]) {
			t.Fatalf("nonce prefix must be stable across calls")
		}
	})
}

type captureAddEdges struct {
	graphv1connect.LanternServiceClient
	reqs []*pb.AddEdgesRequest
}

func (c *captureAddEdges) AddEdges(_ context.Context, req *connect.Request[pb.AddEdgesRequest]) (*connect.Response[pb.AddEdgesResponse], error) {
	c.reqs = append(c.reqs, req.Msg)
	return connect.NewResponse(&pb.AddEdgesResponse{}), nil
}

// TestAddContribIDWiring verifies the SDK attaches contrib_ids only when
// WithIdempotentAdds is set, that AddEdge stamps exactly one key, and that
// AddEdges mints keys once for the whole batch (#916) — one contiguous id
// space (shared seq, index-aligned idx) sliced across chunks, not a fresh
// seq per chunk.
func TestAddContribIDWiring(t *testing.T) {
	newClient := func(t *testing.T, opts ...Option) (*Lantern, *captureAddEdges) {
		t.Helper()
		l := mustLantern(t, opts...)
		capt := &captureAddEdges{}
		l.client = capt
		return l, capt
	}

	t.Run("default sends no contrib_ids (AddEdge)", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.AddEdge(context.Background(), "a", "b", 1, 0); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
		if len(capt.reqs) != 1 {
			t.Fatalf("want 1 request, got %d", len(capt.reqs))
		}
		if got := capt.reqs[0].GetContribIds(); got != nil {
			t.Fatalf("default must send no contrib_ids, got %d", len(got))
		}
		if got := capt.reqs[0].GetEdges()[0].GetExpiration(); got != nil {
			t.Fatalf("zero-TTL AddEdge expiration = %v, want omitted", got)
		}
	})

	t.Run("WithIdempotentAdds stamps one key (AddEdge)", func(t *testing.T) {
		l, capt := newClient(t, WithIdempotentAdds())
		if _, err := l.AddEdge(context.Background(), "a", "b", 1, 0); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
		ids := capt.reqs[0].GetContribIds()
		if len(ids) != 1 {
			t.Fatalf("want 1 contrib_id, got %d", len(ids))
		}
		if next := l.nextContribIDs(1)[0]; !bytes.Equal(ids[0][:16], next[:16]) {
			t.Fatal("the sent ID must share the client generator's nonce")
		}
	})

	t.Run("WithIdempotentAdds mints one contiguous id space across chunks (AddEdges)", func(t *testing.T) {
		l, capt := newClient(t, WithIdempotentAdds(), WithBatchChunkSize(2))
		inputs := []EdgeInput{
			{Tail: "a", Head: "b", Weight: 1},
			{Tail: "c", Head: "d", Weight: 1},
			{Tail: "e", Head: "f", Weight: 1},
		}
		if _, err := l.AddEdges(context.Background(), inputs); err != nil {
			t.Fatalf("AddEdges: %v", err)
		}
		if len(capt.reqs) != 2 {
			t.Fatalf("chunk size 2 over 3 inputs want 2 requests, got %d", len(capt.reqs))
		}
		c0, c1 := capt.reqs[0].GetContribIds(), capt.reqs[1].GetContribIds()
		if len(c0) != 2 || len(c1) != 1 {
			t.Fatalf("chunk key counts want 2,1 got %d,%d", len(c0), len(c1))
		}
		// Ids are minted once for the whole batch: idx is contiguous across
		// chunk boundaries (0,1 | 2) and every chunk shares one seq.
		seq0, idx00 := decodeContribID(t, c0[0])
		_, idx01 := decodeContribID(t, c0[1])
		if idx00 != 0 || idx01 != 1 {
			t.Fatalf("chunk 0 indices want 0,1 got %d,%d", idx00, idx01)
		}
		seq1, idx10 := decodeContribID(t, c1[0])
		if idx10 != 2 {
			t.Fatalf("chunk 1 index want 2 (contiguous), got %d", idx10)
		}
		if seq1 != seq0 {
			t.Fatalf("one batch shares a single seq; got %d then %d", seq0, seq1)
		}
	})

	t.Run("default sends no contrib_ids (AddEdges)", func(t *testing.T) {
		l, capt := newClient(t)
		if _, err := l.AddEdges(context.Background(), []EdgeInput{{Tail: "a", Head: "b", Weight: 1}}); err != nil {
			t.Fatalf("AddEdges: %v", err)
		}
		if got := capt.reqs[0].GetContribIds(); got != nil {
			t.Fatalf("default AddEdges must send no contrib_ids, got %d", len(got))
		}
	})
}
