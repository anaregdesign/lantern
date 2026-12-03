package provider

import (
	"net/http"
	"sync"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

const (
	publicDataMessageBytes = 64 << 20
	publicDataDecodeBytes  = uint64(2 << 30)
	publicDataRequests     = 8
)

// publicDataAdmission owns OFF data request decoding through handler return.
// Browser and API requests share the same budget. Response objects, socket
// buffers and private replication have their own lifetimes.
type publicDataAdmission struct {
	mu        sync.Mutex
	active    uint64
	maxActive uint64
	options   []connect.HandlerOption
}

func newPublicDataAdmission(configuredRead int) *publicDataAdmission {
	read := publicDataMessageBytes
	if configuredRead > 0 {
		read = min(read, configuredRead)
	}
	// Connect separately holds compressed and uncompressed buffers, including
	// the read buffer's old backing array during growth.
	charge := 4*uint64(read) + rpcwire.RequestDecodeCharge(read)
	rpcwire.PrepareRequestDecoder()
	return &publicDataAdmission{
		maxActive: min(publicDataRequests, publicDataDecodeBytes/charge),
		options:   rpcwire.BoundedRequestOptions(read),
	}
}

func (a *publicDataAdmission) handler(svc graphv1connect.LanternServiceHandler, options ...connect.HandlerOption) http.Handler {
	options = append(options, a.options...)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		a.mu.Lock()
		if a.active == a.maxActive {
			a.mu.Unlock()
			publicRPCError(w, req, connect.CodeResourceExhausted)
			return
		}
		a.active++
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.active--
			a.mu.Unlock()
		}()
		// Connect's buffer pool belongs to the selected handler. A request
		// gets a fresh pool so the listener cannot keep its large buffers.
		newDataRPCHandler(req.URL.Path, svc, options...).ServeHTTP(w, req)
	})
}
