package client

import (
	"context"
	"errors"
	"testing"
)

func TestVertexBlindChunksAndFacadesNeverInventEffects(t *testing.T) {
	for _, failLast := range []bool{false, true} {
		for _, kind := range []string{"put", "conditional", "delete"} {
			fake := &blindMutationClient{failLast: failLast}
			l := &Lantern{client: fake, opts: options{batchChunkSize: 1}}
			inputs := []VertexInput{{Key: "a"}, {Key: "b"}, {Key: "c"}}
			var err error
			if kind == "delete" {
				var count int
				count, err = l.DeleteVertices(context.Background(), []string{"a", "b", "c"})
				if count != 0 {
					t.Fatal("count disclosed", count)
				}
			} else {
				var results []VertexPutResult
				if kind == "put" {
					results, err = l.PutVertices(context.Background(), inputs)
				} else {
					results, err = l.PutVerticesIfAbsent(context.Background(), inputs)
				}
				if results != nil {
					t.Fatal("effects disclosed", results)
				}
			}
			if fake.calls != 3 {
				t.Fatal("new chunk skipped or repeated", fake.calls)
			}
			if failLast {
				var batch *BatchError
				if !errors.As(err, &batch) || batch.Written != 2 || !errors.Is(err, ErrUnavailable) {
					t.Fatal("partial failure lost", err)
				}
			} else if _, accepted := err.(*MutationAcceptance); !accepted {
				t.Fatal("missing complete acknowledgement", err)
			}
		}
	}
	l := &Lantern{client: &blindMutationClient{calls: 1}}
	if value, err := l.PutVertex(context.Background(), "v", nil, 0); value != 0 {
		t.Fatal("outcome invented")
	} else if _, ok := err.(*MutationAcceptance); !ok {
		t.Fatal(err)
	}
	if value, err := l.DeleteVertex(context.Background(), "v"); value {
		t.Fatal("existence invented")
	} else if _, ok := err.(*MutationAcceptance); !ok {
		t.Fatal(err)
	}
	if value, err := l.DeleteVerticesByPrefix(context.Background(), "v"); value != 0 {
		t.Fatal("count invented")
	} else if _, ok := err.(*MutationAcceptance); !ok {
		t.Fatal(err)
	}
}
