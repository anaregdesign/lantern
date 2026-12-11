package peerauth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkloadTransportRefusesUnapprovedDestinationsAndPublicCredentials(t *testing.T) {
	m, key, options, _ := membershipFixture(t)
	s, err := CreateStore(options, signFixture(t, m, key))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	client := NewHTTPClient(s, tls.Certificate{}, x509.NewCertPool())
	for _, url := range []string{"http://localhost:6381/test", "https://localhost:6382/test", "https://user@localhost:6381/test", "https://localhost:6381/test?q=x", "https://localhost:6381/test#x"} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(request); err == nil {
			t.Fatal("unapproved URL accepted", url)
		}
	}
	for _, header := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, m.Members[0].Origin+"/test", nil)
		request.Header.Set(header, "public credential")
		if _, err := client.Do(request); err == nil {
			t.Fatal("public credential forwarded", header)
		}
	}
}

// Only the client's controlled observations advance. This peer deliberately
// has no admission/expiry watcher, so server-side cancellation cannot hide a
// missing outbound guard. All traffic is local TLS; no time source is queried.
func TestWorkloadTransportWatchesRestrictedAdmissionDuringBlockedIO(t *testing.T) {
	for _, phase := range []string{"handshake native headers", "handshake absolute headers", "response native body"} {
		t.Run(phase, func(t *testing.T) {
			entered, headers, joined := make(chan struct{}), make(chan struct{}), make(chan struct{})
			expiry := 12 * time.Second
			if phase == "response native body" {
				expiry = 25 * time.Second
			}
			store, clock, client, origin := transportDeadlineFixture(t, expiry, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(joined)
				close(entered)
				if phase == "response native body" {
					select {
					case <-headers:
					case <-r.Context().Done():
						return
					}
					if _, err := w.Write([]byte("ready")); err != nil {
						return
					}
					if err := http.NewResponseController(w).Flush(); err != nil {
						return
					}
				}
				<-r.Context().Done()
			}))
			entry, err := store.admitOrigin(origin, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			type result struct {
				response *http.Response
				err      error
			}
			returned := make(chan result, 1)
			go func() {
				request, e := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/blocked", nil)
				if e != nil {
					returned <- result{err: e}
					return
				}
				response, e := client.Do(request)
				returned <- result{response, e}
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("TLS request never reached peer")
			}
			if phase != "response native body" {
				if phase == "handshake native headers" {
					// Absolute certificate expiry is still future. Only the
					// handshake's frozen 11s native budget has expired.
					clock.set(12*time.Second, 11*time.Second, 11500*time.Millisecond)
				} else {
					// The native handshake budget is still live; only its
					// absolute certificate window has reached equality.
					clock.set(10500*time.Millisecond, 11*time.Second, 12*time.Second)
				}
				if err = entry.Check(t.Context()); err != nil {
					t.Fatal("entry's original 30s bound expired", err)
				}
				select {
				case got := <-returned:
					if got.response != nil {
						_ = got.response.Body.Close()
					}
					if got.err == nil {
						t.Fatal("blocked headers returned success after peer admission expiry")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("short handshake expiry did not cancel/join blocked headers before old local timer")
				}
			} else {
				clock.set(20*time.Second, 20500*time.Millisecond, 22*time.Second)
				close(headers)
				var response *http.Response
				select {
				case got := <-returned:
					if got.err != nil {
						t.Fatal(got.err)
					}
					response = got.response
				case <-time.After(3 * time.Second):
					t.Fatal("response headers were not received")
				}
				t.Cleanup(func() { _ = response.Body.Close() })
				prefix := make([]byte, 5)
				if _, err = io.ReadFull(response.Body, prefix); err != nil || string(prefix) != "ready" {
					t.Fatal("response prefix", string(prefix), err)
				}
				admission, ok := ResponseAdmission(response)
				if !ok || admission.budget.count != 3 {
					t.Fatal("response did not retain all three limits")
				}
				body, ok := response.Body.(*workloadBody)
				if !ok {
					t.Fatal("missing workload body")
				}
				reading := make(chan struct{})
				body.ReadCloser = transportReadProbe{body.ReadCloser, reading}
				readDone := make(chan error, 1)
				go func() { _, e := response.Body.Read(make([]byte, 1)); readDone <- e }()
				select {
				case <-reading:
				case <-time.After(time.Second):
					t.Fatal("body did not enter underlying blocked read")
				}
				clock.set(23500*time.Millisecond, 23500*time.Millisecond, 24500*time.Millisecond)
				if err = entry.Check(t.Context()); err != nil {
					t.Fatal("entry budget expired", err)
				}
				current := clock.observe()
				for _, prior := range admission.budget.limits[1:admission.budget.count] {
					elapsed, e := current.ElapsedSince(prior.original)
					if e != nil || elapsed >= prior.lifetime {
						t.Fatal("a prior handshake/entry limit also expired", elapsed, prior.lifetime, e)
					}
				}
				if !current.high.Before(admission.expiresAt) {
					t.Fatal("absolute expiry also elapsed")
				}
				select {
				case e := <-readDone:
					if e == nil {
						t.Fatal("expired response body returned success")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("response-only native limit did not cancel/join blocked body before old local timer")
				}
			}
			select {
			case <-joined:
			case <-time.After(2 * time.Second):
				t.Fatal("peer handler did not observe client cancellation")
			}
		})
	}
}

type transportReadProbe struct {
	io.ReadCloser
	entered chan struct{}
}

func (r transportReadProbe) Read(p []byte) (int, error) {
	close(r.entered)
	return r.ReadCloser.Read(p)
}

type transportDeadlineClock struct {
	mu     sync.Mutex
	sample peerTestObservation
	base   time.Time
}

func (c *transportDeadlineClock) observe() peerTestObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sample
}
func (c *transportDeadlineClock) set(elapsed, low, high time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sample.elapsed = elapsed
	c.sample.low = c.base.Add(low)
	c.sample.high = c.base.Add(high)
}

func transportDeadlineFixture(t *testing.T, expiry time.Duration, enableHTTP2 bool, handler http.Handler) (*Store, *transportDeadlineClock, *http.Client, string) {
	t.Helper()
	base := time.Now().UTC().Truncate(time.Second)
	clock := &transportDeadlineClock{base: base, sample: peerTestObservation{new(byte), base.Add(-time.Second), base.Add(time.Second), 0}}
	caPublic, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: base.Add(-time.Hour), NotAfter: base.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPublic, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse("spiffe://lantern.test/node-a")
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: base.Add(-time.Hour), NotAfter: base.Add(expiry + ClockMargin), URIs: []*url.URL{uri}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, public, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err = x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = enableHTTP2
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	m, operator, options, _ := membershipFixture(t)
	m.IssuedAt, m.ExpiresAt = base.Add(-time.Minute), base.Add(5*time.Minute)
	m.Domain.TrustDigest = sha256.Sum256(caDER)
	m.Members[0].SPKI = sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	m.Members[0].Origin = server.URL
	self := Member{ID: [16]byte{5}, Identity: "spiffe://lantern.test/client", SPKI: [32]byte{7}, Origin: "https://localhost:1"}
	m.Members = append([]Member{self}, m.Members...)
	options.Domain, options.Self = m.Domain, self
	options.Time = func() (TimeObservation, error) { return clock.observe(), nil }
	options.Now = func() time.Time { return clock.observe().high }
	store, err := CreateStore(options, signFixture(t, m, operator))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if e := store.Close(); e != nil {
			t.Error(e)
		}
	})
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return store, clock, NewHTTPClient(store, tls.Certificate{}, roots), server.URL
}

func TestWorkloadTransportInjectedDialPreservesTLSAndAdmission(t *testing.T) {
	store, _, ordinary, origin := transportDeadlineFixture(t, time.Minute, false, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "admitted")
	}))
	baseline := ordinary.Transport.(*workloadTransport)
	var dials atomic.Int32
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		if network != "tcp" || address != origin[len("https://"):] {
			return nil, errors.New("unexpected raw dial destination")
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	injected := NewHTTPClientWithDialContext(store, baseline.certificate, baseline.roots, dial)
	// Reassigning the caller's variable cannot change this client's dependency.
	replacementError := errors.New("replacement dial must not be used by the original client")
	dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, replacementError
	}
	replacement := NewHTTPClientWithDialContext(store, baseline.certificate, baseline.roots, dial)
	replacementRequest, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/replacement", nil)
	if _, err := replacement.Do(replacementRequest); !errors.Is(err, replacementError) {
		t.Fatal("new client did not retain its own replacement dependency", err)
	}
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/ordinary", nil)
	response, err := ordinary.Do(request)
	if err != nil {
		t.Fatal("ordinary default client", err)
	}
	_ = response.Body.Close()
	if dials.Load() != 0 {
		t.Fatal("injected dependency leaked into ordinary client")
	}
	for _, publicCredential := range []bool{false, true} {
		url := "https://127.0.0.1:1/refused"
		if publicCredential {
			url = origin + "/refused"
		}
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if publicCredential {
			request.Header.Set("Authorization", "public credential")
		}
		if _, err := injected.Do(request); err == nil || dials.Load() != 0 {
			t.Fatal("unapproved request reached injected dial", publicCredential, dials.Load(), err)
		}
	}
	request, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/injected", nil)
	response, err = injected.Do(request)
	if err != nil {
		t.Fatal("approved injected raw dial", err)
	}
	defer func(body io.ReadCloser) { _ = body.Close() }(response.Body)
	admission, ok := ResponseAdmission(response)
	if !ok || admission.Check(t.Context()) != nil || response.TLS == nil || !response.TLS.HandshakeComplete || response.TLS.Version != tls.VersionTLS13 || len(response.TLS.VerifiedChains) == 0 {
		t.Fatal("raw dial bypassed genuine TLS or response admission")
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "admitted" || dials.Load() != 1 {
		t.Fatal("injected request body or single dial", string(body), dials.Load(), err)
	}
	followUp, _ := http.NewRequestWithContext(WithExpectedResponsePeer(t.Context(), admission), http.MethodGet, origin+"/follow-up", nil)
	response, err = injected.Do(followUp)
	if err != nil {
		t.Fatal("verified responder refused its follow-up", err)
	}
	_ = response.Body.Close()
	foreign, _, _, foreignOrigin := transportDeadlineFixture(t, time.Minute, false, http.NotFoundHandler())
	foreignAdmission, err := foreign.admitOrigin(foreignOrigin, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	followUp, _ = http.NewRequestWithContext(WithExpectedResponsePeer(t.Context(), foreignAdmission), http.MethodGet, origin+"/foreign", nil)
	if resp, err := injected.Do(followUp); !errors.Is(err, ErrMembership) || resp != nil || dials.Load() != 2 {
		t.Fatalf("foreign follow-up reached dispatch: response=%v dials=%d err=%v", resp, dials.Load(), err)
	}
	var untrustedHTTP atomic.Int32
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { untrustedHTTP.Add(1) }))
	defer untrusted.Close()
	wrongTLS := NewHTTPClientWithDialContext(store, baseline.certificate, baseline.roots, func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, untrusted.Listener.Addr().String())
	})
	request, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/wrong-tls", nil)
	response, err = wrongTLS.Do(request)
	if response != nil {
		_ = response.Body.Close()
	}
	var unknownAuthority x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuthority) || untrustedHTTP.Load() != 0 {
		t.Fatal("injected raw connection bypassed certificate trust", untrustedHTTP.Load(), err)
	}
}

func TestWorkloadHTTP2ClientForProcedure(t *testing.T) {
	const procedure = "/lantern.test.Native/Resume"
	for _, http2 := range []bool{true, false} {
		name := "bidirectional"
		if !http2 {
			name = "refuse HTTP1 before upload"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			store, _, ordinary, origin := transportDeadlineFixture(t, time.Minute, http2, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if req.ProtoMajor != 2 || req.TLS.NegotiatedProtocol != "h2" || req.Header.Get(DomainHeader) == "" || req.URL.Path != procedure {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var first [1]byte
				if _, err := io.ReadFull(req.Body, first[:]); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write(first[:])
				if err := http.NewResponseController(w).Flush(); err == nil {
					_, _ = io.Copy(w, req.Body)
				}
			}))
			baseline := ordinary.Transport.(*workloadTransport)
			client, err := NewHTTP2ClientForProcedure(store, baseline.certificate, baseline.roots, procedure)
			if err != nil {
				t.Fatal(err)
			}
			wrong, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/lantern.test.Native/Other", nil)
			if _, err := client.Do(wrong); !errors.Is(err, ErrMembership) || calls.Load() != 0 {
				t.Fatal("other path reached peer", err)
			}
			wrong, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, origin+procedure, nil)
			if _, err := client.Do(wrong); !errors.Is(err, ErrMembership) || calls.Load() != 0 {
				t.Fatal("other method reached peer", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			reader, writer := io.Pipe()
			defer func() {
				_ = reader.Close()
				_ = writer.Close()
			}()
			firstWrite := make(chan error, 1)
			go func() {
				_, err := io.WriteString(writer, "a")
				firstWrite <- err
			}()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, origin+procedure, reader)
			response, err := client.Do(req)
			if !http2 {
				if response != nil {
					_ = response.Body.Close()
				}
				if err == nil || calls.Load() != 0 {
					t.Fatal("HTTP/1 accepted a duplex request", err)
				}
				return
			}
			if err != nil {
				t.Fatal("HTTP/2 response before upload EOF", err)
			}
			defer func() { _ = response.Body.Close() }()
			admission, ok := ResponseAdmission(response)
			if !ok || admission.Check(ctx) != nil || response.ProtoMajor != 2 || calls.Load() != 1 {
				t.Fatal("missing authenticated HTTP/2 response")
			}
			if err := <-firstWrite; err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(writer, "b"); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			if err != nil || string(body) != "ab" {
				t.Fatal("incomplete duplex response", string(body), err)
			}
		})
	}
}
