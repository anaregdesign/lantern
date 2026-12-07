package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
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

func publicUnaryInputFraming(req *http.Request) (int, bool) {
	mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil {
		return 0, false
	}
	switch mediaType {
	case "application/proto", "application/json":
		return 0, true
	case "application/grpc", "application/grpc+proto", "application/grpc+json":
		return 5, true // One flags byte and a four-byte message length.
	default:
		return 0, false
	}
}

// Capture starts before Connect interprets the wire timeout. Its parent
// context carries the same deadline through decode and RPC application.
func publicDataCaptureContext(req *http.Request, framing int) (context.Context, context.CancelFunc, error) {
	timeout := req.Header.Get("Connect-Timeout-Ms")
	unit, maximum := time.Millisecond, int64(9_999_999_999)
	if framing != 0 {
		timeout = req.Header.Get("Grpc-Timeout")
		if timeout != "" {
			unit = publicDataGRPCTimeoutUnit(timeout[len(timeout)-1])
			timeout = timeout[:len(timeout)-1]
			maximum = 99_999_999
			if timeout == "" || unit == 0 {
				return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid gRPC timeout"))
			}
		}
	}
	if timeout == "" {
		return req.Context(), nil, nil
	}
	value, err := strconv.ParseInt(timeout, 10, 64)
	if err != nil || value < 0 || value > maximum || (framing == 0 && len(timeout) > 10) {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid RPC timeout"))
	}
	if value > math.MaxInt64/int64(unit) {
		// Connect interprets an out-of-range gRPC hour count as unbounded.
		return req.Context(), nil, nil
	}
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(value)*unit)
	return ctx, cancel, nil
}

func publicDataGRPCTimeoutUnit(unit byte) time.Duration {
	switch unit {
	case 'H':
		return time.Hour
	case 'M':
		return time.Minute
	case 'S':
		return time.Second
	case 'm':
		return time.Millisecond
	case 'u':
		return time.Microsecond
	case 'n':
		return time.Nanosecond
	default:
		return 0
	}
}

func (a *publicDataAdmission) inputCharge(read int) uint64 {
	if read == a.readBytes {
		return a.decodeCharge
	}
	return 4*uint64(read) + protoschema.RequestDecodeChargeForInput(a.readBytes, read)
}

// A unary POST with no usable HTTP length borrows fixed scratch before
// reading and grows its reservation before retaining each uncompressed
// chunk. Connect keeps ownership of framing and structural validation.
func (r *publicDataRequest) captureInput(w http.ResponseWriter) (int, error) {
	ctx := r.request.Context()
	if err := ctx.Err(); err != nil {
		return 0, rpcwire.ContextError(err)
	}
	controller := http.NewResponseController(w)
	deadline, bounded := ctx.Deadline()
	if bounded && controller.SetReadDeadline(deadline) != nil {
		return 0, connect.NewError(connect.CodeUnavailable, errors.New("public Data request read deadline is unavailable"))
	}
	capture := publicDataInput{request: r}
	var scratch [4 << 10]byte
	body := r.request.Body
	if _, err := io.CopyBuffer(&capture, io.LimitReader(body, int64(r.admission.readBytes+r.inputFraming)+1), scratch[:]); err != nil {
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
	if err := ctx.Err(); err != nil {
		return 0, rpcwire.ContextError(err)
	}
	if bounded {
		_ = controller.SetReadDeadline(time.Time{})
	}
	size := capture.body.Len()
	r.request.Body = io.NopCloser(bytes.NewReader(capture.body.Bytes()))
	r.request.ContentLength = int64(size)
	r.request.TransferEncoding = nil
	return max(size-r.inputFraming, 1), nil
}

type publicDataInput struct {
	request *publicDataRequest
	body    bytes.Buffer
}

func (b *publicDataInput) Write(raw []byte) (int, error) {
	size := b.body.Len() + len(raw)
	r := b.request
	a := r.admission
	payload := size - r.inputFraming
	if payload > a.readBytes {
		return 0, connect.NewError(connect.CodeResourceExhausted, errors.New("public Data request exceeds its message limit"))
	}
	if err := r.request.Context().Err(); err != nil {
		return 0, rpcwire.ContextError(err)
	}
	// Keep the additional capture buffer charged through HTTP completion,
	// including its previous allocation while bytes.Buffer grows.
	charge := a.inputCharge(max(payload, 1)) + 4*uint64(size)
	a.mu.Lock()
	growth := max(charge, r.input) - r.input
	if growth > a.maxBytes-a.bytes {
		r.noteCapacityRefusalLocked(r.request.Context())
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
