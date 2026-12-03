package client

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

func TestPublicChangeFrame(t *testing.T) {
	cursor, err := NewScopedChangeCursor([]byte{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	copy := cursor.Bytes()
	copy[0] = 9
	if !bytes.Equal(cursor.Bytes(), []byte{1, 2, 3}) {
		t.Fatal("cursor storage alias")
	}
	raw := &pb.WatchChangesResponse{Cursor: cursor.Bytes(), Invalidations: []*pb.ChangeInvalidation{{Identity: &pb.ChangeInvalidation_VertexKey{VertexKey: "orders:1"}}}}
	frame, err := decodeChangeFrame(raw, ChangeIdentity)
	if err != nil || frame.Invalidations[0].Key != "orders:1" {
		t.Fatal(frame, err)
	}
	raw.Cursor[0] = 9
	if frame.Cursor.Bytes()[0] != 1 {
		t.Fatal("wire cursor alias")
	}
	item := raw.Invalidations[0]
	item.CurrentImage = &pb.ChangeInvalidation_Vertex{Vertex: &pb.Vertex{Key: "orders:1"}}
	if _, err := decodeChangeFrame(raw, ChangeIdentity); !errors.Is(err, ErrChangeGap) {
		t.Fatal("identity disclosed image", err)
	}
	if _, err := decodeChangeFrame(raw, ChangeValue); err != nil {
		t.Fatal(err)
	}
	item.GetVertex().Key = "orders:2"
	if _, err := decodeChangeFrame(raw, ChangeValue); !errors.Is(err, ErrChangeGap) {
		t.Fatal("mismatched image", err)
	}
	item.GetVertex().Key = "orders:1"
	item.GetVertex().ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	if _, err := decodeChangeFrame(raw, ChangeValue); !errors.Is(err, ErrChangeGap) {
		t.Fatal("future image silently accepted", err)
	}
	for _, invalid := range []*pb.WatchChangesResponse{nil, {}, {Bootstrap: true}, {Bootstrap: true, Cursor: []byte{1}, Invalidations: []*pb.ChangeInvalidation{{}}}, {Cursor: []byte{1}, Invalidations: []*pb.ChangeInvalidation{nil}}} {
		if _, err := decodeChangeFrame(invalid, ChangeIdentity); !errors.Is(err, ErrChangeGap) {
			t.Fatal(invalid, err)
		}
	}
}

func TestWatchChangesPreservesTerminalOutcomeWithoutRetry(t *testing.T) {
	for _, test := range []struct {
		name   string
		server error
		want   error
	}{
		{name: "clean EOF is a gap", want: ErrChangeGap},
		{name: "unavailable stays unavailable", server: connect.NewError(connect.CodeUnavailable, errors.New("stream interrupted")), want: ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attempts atomic.Int32
			handler := connect.NewServerStreamHandler(
				graphv1connect.LanternChangeServiceWatchChangesProcedure,
				func(_ context.Context, req *connect.Request[pb.WatchChangesRequest], stream *connect.ServerStream[pb.WatchChangesResponse]) error {
					attempts.Add(1)
					if req.Header().Get("Authorization") != "Bearer test-token" || !req.Msg.GetBootstrap() {
						return connect.NewError(connect.CodeUnauthenticated, errors.New("invalid bootstrap request"))
					}
					if err := stream.Send(&pb.WatchChangesResponse{Bootstrap: true, Cursor: []byte{1}}); err != nil {
						return err
					}
					return test.server
				},
			)
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			sdk, err := NewLantern(server.URL, WithHTTPClient(server.Client()), WithAuthToken("test-token"), WithRetry(RetryPolicy{MaxAttempts: 3}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sdk.Close() })
			var frames int
			var terminal error
			for frame, err := range sdk.WatchChanges(t.Context(), WatchChangesOptions{Bootstrap: true}) {
				if err != nil {
					terminal = err
					continue
				}
				frames++
				if !frame.Bootstrap || !bytes.Equal(frame.Cursor.Bytes(), []byte{1}) {
					t.Errorf("unexpected bootstrap frame: %+v", frame)
				}
			}
			if frames != 1 || attempts.Load() != 1 || !errors.Is(terminal, test.want) {
				t.Fatalf("got %d frames, %d attempts and error %v (want %v)", frames, attempts.Load(), terminal, test.want)
			}
		})
	}
}
