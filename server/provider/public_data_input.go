package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

func uncompressedPublicDataInput(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	for _, header := range []string{"Content-Encoding", "Connect-Content-Encoding", "Grpc-Encoding"} {
		values := req.Header.Values(header)
		if len(values) != 0 && (len(values) != 1 || !strings.EqualFold(values[0], "identity")) {
			return false
		}
	}
	return true
}

func unaryConnectBody(req *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	return err == nil && (mediaType == "application/proto" || mediaType == "application/json")
}

// The regular Connect handler parses this relative timeout when it starts.
// Chunked capture starts earlier, so its parent context owns that same interval.
func publicDataCaptureContext(req *http.Request) (context.Context, context.CancelFunc, error) {
	timeout := req.Header.Get("Connect-Timeout-Ms")
	if timeout == "" {
		return req.Context(), nil, nil
	}
	millis, err := strconv.ParseInt(timeout, 10, 64)
	if len(timeout) > 10 || err != nil || millis < 0 {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid Connect timeout"))
	}
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(millis)*time.Millisecond)
	return ctx, cancel, nil
}

func (a *publicDataAdmission) inputCharge(read int) uint64 {
	if read == a.readBytes {
		return a.decodeCharge
	}
	return 4*uint64(read) + rpcwire.RequestDecodeChargeForInput(a.readBytes, read)
}

// The chunked unary POST has no usable HTTP length. Borrow the request's
// fixed scratch before reading and grow its reservation before retaining each
// uncompressed chunk. Connect receives the bounded full body and owns its
// normal framing and structural validation.
func (r *publicDataRequest) captureInput(w http.ResponseWriter) (int, error) {
	ctx := r.request.Context()
	controller := http.NewResponseController(w)
	deadline, bounded := ctx.Deadline()
	if bounded && controller.SetReadDeadline(deadline) != nil {
		return 0, connect.NewError(connect.CodeUnavailable, errors.New("public Data request read deadline is unavailable"))
	}
	capture := publicDataInput{request: r}
	var scratch [4 << 10]byte
	body := r.request.Body
	if _, err := io.CopyBuffer(&capture, io.LimitReader(body, int64(r.admission.readBytes)+1), scratch[:]); err != nil {
		if bounded && errors.Is(err, os.ErrDeadlineExceeded) {
			return 0, rpcwire.ContextError(context.DeadlineExceeded)
		}
		if reqErr := ctx.Err(); reqErr != nil {
			return 0, rpcwire.ContextError(reqErr)
		}
		var connectErr *connect.Error
		if errors.As(err, &connectErr) {
			return 0, err
		}
		return 0, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := body.Close(); err != nil {
		return 0, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if bounded {
		_ = controller.SetReadDeadline(time.Time{})
	}
	size := capture.body.Len()
	r.request.Body = io.NopCloser(bytes.NewReader(capture.body.Bytes()))
	r.request.ContentLength = int64(size)
	r.request.TransferEncoding = nil
	return max(size, 1), nil
}

type publicDataInput struct {
	request *publicDataRequest
	body    bytes.Buffer
}

func (b *publicDataInput) Write(raw []byte) (int, error) {
	size := b.body.Len() + len(raw)
	r := b.request
	a := r.admission
	if size > a.readBytes {
		return 0, connect.NewError(connect.CodeResourceExhausted, errors.New("public Data request exceeds its message limit"))
	}
	if err := r.request.Context().Err(); err != nil {
		return 0, rpcwire.ContextError(err)
	}
	// Keep the additional capture buffer charged through HTTP completion,
	// including its previous allocation while bytes.Buffer grows.
	charge := a.inputCharge(max(size, 1)) + 4*uint64(size)
	a.mu.Lock()
	growth := max(charge, r.input) - r.input
	if growth > a.maxBytes-a.bytes {
		a.mu.Unlock()
		return 0, connect.NewError(connect.CodeResourceExhausted, errors.New("public Data request capacity is saturated"))
	}
	r.input += growth
	a.bytes += growth
	a.mu.Unlock()
	return b.body.Write(raw)
}

func refusePublicDataBody(w http.ResponseWriter, req *http.Request) {
	if req.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
}
