// Package transport runs individual Connect calls using an already-selected client.
package transport

import (
	"context"

	"connectrpc.com/connect"
)

// Unary performs one Connect call and preserves the original transport error.
func Unary[Req, Resp any](
	ctx context.Context,
	request *Req,
	call func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error),
) (*Resp, error) {
	response, err := call(ctx, connect.NewRequest(request))
	if err != nil {
		return nil, err
	}
	return response.Msg, nil
}

// Stream opens one server stream and closes it before returning. A visitor
// returning false stops immediately. ended reports whether receive reached the
// server's terminal result. An open error or an early stop leaves ended false.
func Stream[Req, Resp any](
	ctx context.Context,
	request *Req,
	open func(context.Context, *connect.Request[Req]) (*connect.ServerStreamForClient[Resp], error),
	visit func(*Resp) bool,
) (ended bool, err error) {
	stream, err := open(ctx, connect.NewRequest(request))
	if err != nil {
		return false, err
	}
	defer func() { _ = stream.Close() }()
	for stream.Receive() {
		if !visit(stream.Msg()) {
			return false, nil
		}
	}
	return true, stream.Err()
}
