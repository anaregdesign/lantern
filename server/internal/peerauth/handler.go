package peerauth

import (
	"context"
	"encoding/hex"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/streamcancel"
)

const DomainHeader = "Lantern-Peer-Domain"
const membershipCheckInterval = 250 * time.Millisecond

// ProtectHandler wraps only a private peer mux. Every request, including one
// over a reused TLS connection, needs current membership and domain agreement.
// Transport deadlines stop blocked data POST reads and writes after admission
// is withdrawn, including reads before the RPC decoder can check its context.
func (s *Store) ProtectHandler(next http.Handler, options ...connect.HandlerOption) http.Handler {
	errors := connect.NewErrorWriter(options...)
	refuse := func(w http.ResponseWriter, req *http.Request) {
		_ = errors.Write(w, req, connect.NewError(connect.CodeUnavailable, ErrMembership))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if s == nil || len(req.Header.Values("Authorization")) != 0 || len(req.Header.Values("Cookie")) != 0 {
			refuse(w, req)
			return
		}
		header, digest := s.wireProfile()
		foreignHeader := ControlHeader
		if header == ControlHeader {
			foreignHeader = DomainHeader
			if len(req.Header.Values("Proxy-Authorization")) != 0 {
				refuse(w, req)
				return
			}
		}
		if len(req.Header.Values(header)) != 1 || len(req.Header.Values(foreignHeader)) != 0 || req.Header.Get(header) != hex.EncodeToString(digest[:]) {
			refuse(w, req)
			return
		}
		admission, err := s.Admit(req.TLS, "")
		if err != nil {
			refuse(w, req)
			return
		}
		deadline, err := admission.deadline(req.Context())
		if err != nil {
			refuse(w, req)
			return
		}
		dataPost := header == DomainHeader && req.Method == http.MethodPost
		if earlier, ok := req.Context().Deadline(); dataPost && ok && earlier.Before(deadline) {
			deadline = earlier
		}
		controller := http.NewResponseController(w)
		if controller.SetWriteDeadline(deadline) != nil {
			refuse(w, req)
			return
		}
		boundedRead := dataPost && req.Body != nil && req.Body != http.NoBody
		if boundedRead && controller.SetReadDeadline(deadline) != nil {
			if req.ProtoMajor == 1 {
				w.Header().Set("Connection", "close")
			}
			refuse(w, req)
			return
		}
		ctx, cancel := context.WithDeadline(WithAdmission(req.Context(), admission), deadline)
		// The HTTP owner retains the deadline watcher and joins it below.
		// A stream may withdraw this admission to interrupt an already blocked
		// Send; it cannot replace or extend the original request's bounds.
		ctx = streamcancel.WithInterrupt(ctx, cancel)
		interruptIO := func() {
			now := time.Now()
			_ = controller.SetWriteDeadline(now)
			if boundedRead {
				_ = controller.SetReadDeadline(now)
			}
		}
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			ticker := time.NewTicker(membershipCheckInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ctx.Done():
					interruptIO()
					return
				case <-ticker.C:
					if admission.Check(ctx) != nil {
						cancel()
						interruptIO()
						return
					}
				}
			}
		}()
		defer func() {
			close(stop)
			<-stopped
			cancel()
			// Data POSTs can still flush trailers and finish body cleanup after
			// ServeHTTP returns. net/http releases these deadlines before HTTP/1
			// connection reuse or on HTTP/2 stream close. The control listener
			// retains its own configured HTTP timeout ownership.
			if !dataPost {
				_ = controller.SetWriteDeadline(time.Time{})
			}
		}()
		if admission.Check(ctx) != nil {
			refuse(w, req)
			return
		}
		if header == ControlHeader {
			w.Header().Set(header, hex.EncodeToString(digest[:]))
		}
		next.ServeHTTP(w, req.WithContext(ctx))
	})
}
