package transport

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestUnaryPreservesOneAttemptAndItsTransportError(t *testing.T) {
	ctx := t.Context()
	request := wrapperspb.String("request")
	original := connect.NewError(connect.CodeUnavailable, errors.New("reply lost"))
	var calls int
	response, err := Unary(ctx, request, func(callCtx context.Context, wire *connect.Request[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error) {
		calls++
		if callCtx != ctx || wire.Msg != request {
			t.Error("attempt changed the request or context")
		}
		return nil, original
	})
	if calls != 1 || response != nil || err != original {
		t.Fatalf("got %v, %v and %d attempts", response, err, calls)
	}
}

func TestStreamDistinguishesServerTerminationFromEarlyStop(t *testing.T) {
	const procedure = "/test.Transport/Stream"
	stopped := make(chan struct{})
	handler := connect.NewServerStreamHandler(procedure, func(ctx context.Context, request *connect.Request[wrapperspb.StringValue], stream *connect.ServerStream[wrapperspb.StringValue]) error {
		if request.Header().Get("Authorization") != "Bearer test-token" {
			return connect.NewError(connect.CodeUnauthenticated, errors.New("missing credentials"))
		}
		if err := stream.Send(wrapperspb.String("first")); err != nil {
			return err
		}
		if request.Msg.Value == "early-stop" {
			defer close(stopped)
			<-ctx.Done()
			return ctx.Err()
		}
		return connect.NewError(connect.CodeUnavailable, errors.New("server stopped"))
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+procedure, WithBearerToken("test-token"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for _, test := range []struct {
		name       string
		keepGoing  bool
		expectCode connect.Code
	}{
		{name: "early-stop"},
		{name: "terminal-error", keepGoing: true, expectCode: connect.CodeUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var frames int
			ended, err := Stream(ctx, wrapperspb.String(test.name), client.CallServerStream, func(frame *wrapperspb.StringValue) bool {
				frames++
				if frame.Value != "first" {
					t.Errorf("frame = %q", frame.Value)
				}
				return test.keepGoing
			})
			if frames != 1 || ended != test.keepGoing || (test.expectCode == 0 && err != nil) ||
				(test.expectCode != 0 && connect.CodeOf(err) != test.expectCode) {
				t.Fatalf("stream returned ended=%t, err=%v after %d frames", ended, err, frames)
			}
			if !test.keepGoing {
				select {
				case <-stopped:
				case <-ctx.Done():
					t.Fatal("early iterator stop did not release the stream")
				}
			}
		})
	}
}
