package integration_test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
)

func freshSnapshotReceiptConfig(config service.ReceiptDatabaseConfig) provider.ReceiptConfig {
	return provider.ReceiptConfig{
		Mode: provider.ReceiptModeFresh, Epoch: config.Receipt.Epoch, Retention: config.Receipt.Retention,
		MaxEntries: config.Receipt.MaxEntries, MaxBytes: int(config.Receipt.MaxBytes),
	}
}

func graphSnapshotSpoolConfig(t testing.TB) replication.GraphSnapshotSpoolConfig {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	config := replication.GraphSnapshotSpoolConfig{
		Directory: directory, MaxDiskBytes: 128 << 20, MaxFrameBytes: 32 << 20,
	}
	info, err := os.Stat(config.Directory)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("Snapshot spool directory is not private: %v, %v", info, err)
	}
	t.Cleanup(func() { assertGraphSnapshotSpoolReleased(t, config) })
	return config
}

func assertGraphSnapshotSpoolReleased(t testing.TB, config replication.GraphSnapshotSpoolConfig) {
	t.Helper()
	entries, err := os.ReadDir(config.Directory)
	if err != nil {
		t.Error("read private Snapshot spool directory:", err)
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || entry.Name() != ".lantern-snapshot-owner" || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			t.Errorf("unexpected retained Snapshot spool artifact %q: %v, %v", entry.Name(), info, err)
		}
	}
}

func productionSearchAnalysisLimits() search.SearchAnalysisLimits {
	return search.SearchAnalysisLimits{
		MaxDocumentBytes:     1 << 20,
		MaxDocumentTokens:    250_000,
		MaxDocumentTerms:     100_000,
		MaxLiveTerms:         5_000_000,
		MaxLivePostings:      50_000_000,
		MaxPositionEntries:   50_000_000,
		CompactionRatio:      2,
		CompactionMinRetired: 10_000,
	}
}

func productionSearchLimits(enabled, positions bool) service.SearchLimits {
	return service.SearchLimits{
		Enabled:          enabled,
		PositionsEnabled: enabled && positions,
		DefaultLimit:     100,
		MaxLimit:         1000,
		DefaultMode:      search.MatchAny,
		DefaultMinShould: 1,
		Timeout:          5 * time.Second,
		MaxQueryBytes:    16 * 1024,
		WorkBudget: search.Budget{
			MaxQueryTerms:       1024,
			MaxDictionaryVisits: 1_000_000,
			MaxPostingVisits:    10_000_000,
			MaxPositionVisits:   10_000_000,
			MaxExpirationVisits: 100_000,
		},
		MaxInFlight:    32,
		AnalysisLimits: productionSearchAnalysisLimits(),
	}
}

func newProductionSearchCache(ttl time.Duration, enabled, positions bool, limits search.SearchAnalysisLimits) *graphcache.GraphCache[string, *pb.Vertex] {
	return provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: ttl}}, provider.SearchConfig{
		Enabled: enabled, Positions: positions, AnalysisLimits: limits,
	})
}

type searchHitSignature struct {
	key       string
	scoreBits uint64
}

func wireSearchSignature(ctx context.Context, raw graphv1connect.LanternServiceClient, query string, options *pb.SearchOptions) ([]searchHitSignature, error) {
	resp, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: query, Limit: 1000, Options: options,
	}))
	if err != nil {
		return nil, err
	}
	out := make([]searchHitSignature, len(resp.Msg.GetHits()))
	for i, hit := range resp.Msg.GetHits() {
		out[i] = searchHitSignature{key: hit.GetKey(), scoreBits: math.Float64bits(hit.GetScore())}
	}
	return out, nil
}

func waitForSearchConvergence(t *testing.T, ctx context.Context, query string, options *pb.SearchOptions, raws ...graphv1connect.LanternServiceClient) []searchHitSignature {
	t.Helper()
	if len(raws) < 2 {
		t.Fatal("waitForSearchConvergence requires at least two replicas")
	}
	deadline := time.Now().Add(5 * time.Second)
	var latest [][]searchHitSignature
	for time.Now().Before(deadline) {
		latest = latest[:0]
		converged := true
		for _, raw := range raws {
			signature, err := wireSearchSignature(ctx, raw, query, options)
			if err != nil {
				converged = false
				break
			}
			latest = append(latest, signature)
			if len(latest) > 1 && !reflect.DeepEqual(latest[0], signature) {
				converged = false
			}
		}
		if converged {
			return latest[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("search %q did not converge exactly: %+v", query, latest)
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers — Connect-on-h2c in-process harness
// ──────────────────────────────────────────────────────────────────────────
//
// Every helper returns a *client.Lantern wired through the Connect
// transport so the tests exercise the production wire path.
//
// Why httptest instead of net.Listen: httptest.Server owns the
// listener lifecycle (auto-close on t.Cleanup), picks an ephemeral
// port that never collides with other parallel tests, and exposes
// `.URL` already in the http://host:port form NewLanternConnect
// requires. h2c lets the test work without juggling TLS certs.

// connectTestServer pairs the live LanternService with the
// httptest.Server hosting its Connect handler. Tests that need to
// inspect or mutate the service after construction (e.g. seeding
// vertices via the service's own Backend) hold this aggregate
// directly; tests that only need an SDK client take the *client.Lantern
// returned by the convenience helpers.
type connectTestServer struct {
	svc     *service.LanternService
	rep     *service.LanternReplicationService
	srv     *httptest.Server
	handler http.Handler
	url     string
}

// Installed by the innermost test interceptor after transport/authentication
// setup. Ordinary admission checks use Err; Done observes the actual blocking
// context wait without a production callback or a wall-clock delay.
type wireSnapshotWaitContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *wireSnapshotWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

type peerBackupSender func(*pb.BackupSnapshotResponse) error

func (s peerBackupSender) Send(frame *pb.BackupSnapshotResponse) error { return s(frame) }

// snapshotProjectionPause holds only the first projection of its incoming
// key. The ordinary projection and its caller's authority stay in place.
type snapshotProjectionPause struct {
	ctx     context.Context
	key     string
	ready   chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *snapshotProjectionPause) project(key string, vertex *pb.Vertex) search.Document {
	if key == p.key {
		p.once.Do(func() {
			close(p.ready)
			select {
			case <-p.ctx.Done():
			case <-p.release:
			}
		})
	}
	return search.Text(vertex.GetString_())
}

func pinNativeSnapshotBackup(t *testing.T, ctx context.Context, backup func(context.Context, *pb.BackupSnapshotRequest, service.Sender[pb.BackupSnapshotResponse]) error) func() []*pb.BackupSnapshotResponse {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	var frames []*pb.BackupSnapshotResponse
	go func() {
		finished <- backup(ctx, &pb.BackupSnapshotRequest{}, peerBackupSender(func(frame *pb.BackupSnapshotResponse) error {
			if len(frames) == 0 {
				close(started)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
				}
			}
			frames = append(frames, frame)
			return nil
		}))
	}()
	select {
	case <-started:
	case err := <-finished:
		t.Fatalf("Backup ended before pinning its first frame: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return func() []*pb.BackupSnapshotResponse {
		t.Helper()
		close(release)
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return frames
	}
}

type replicationTestPeer struct {
	url       string
	ca        []byte
	transport *replication.PeerTransport
}

// Mount protocol-only service adapters on a certificate-verified HTTP/2 peer.
// The fixture owns the client and exact eligible origin; public credentials are
// never attached. Native workload admission has separate current wire coverage.
func newVerifiedReplicationPeer(t *testing.T, source *connectTestServer) replicationTestPeer {
	t.Helper()
	if source == nil || source.handler == nil {
		t.Fatal("verified replication peer requires a Connect handler")
	}
	srv := httptest.NewUnstartedServer(source.handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("test replication peer redirect rejected")
	}
	transport, err := replication.NewVerifiedPeerTransport(client, func(origin string) bool { return origin == srv.URL })
	if err != nil {
		t.Fatal(err)
	}
	return replicationTestPeer{url: srv.URL, ca: ca, transport: transport}
}

// defaultIntegrationValidationLimits matches the historical
// ValidationLimits the legacy bufconn helper used. Keeping the limits
// constant across the suite means tests that depend on a particular
// "request too large" behaviour stay deterministic.
func defaultIntegrationValidationLimits() provider.ValidationLimits {
	return provider.ValidationLimits{
		MaxKeyLen:         256,
		MaxBatchSize:      1024,
		IlluminateMaxStep: 32,
		IlluminateMaxK:    256,
	}
}

// newConnectTestServer stands up an h2c httptest.Server mounting the
// supplied service + optional replication handler with the supplied
// chain of Connect interceptors. Returns the aggregate; tests usually
// consume the convenience wrappers (newInProcessClient,
// newInProcessClientWithInterceptors, ...) rather than this directly.
//
// rep MAY be nil — the replication handler is then not mounted,
// so single-node deployments can be exercised end-to-end.
func newConnectTestServer(
	t testing.TB,
	svc *service.LanternService,
	rep *service.LanternReplicationService,
	interceptors ...connect.Interceptor,
) *connectTestServer {
	t.Helper()

	var opts []connect.HandlerOption
	if len(interceptors) > 0 {
		opts = []connect.HandlerOption{connect.WithInterceptors(interceptors...)}
	}
	return newConnectTestServerWithOptions(t, svc, rep, opts...)
}

func newConnectTestServerWithOptions(
	t testing.TB,
	svc *service.LanternService,
	rep *service.LanternReplicationService,
	opts ...connect.HandlerOption,
) *connectTestServer {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternServiceHandler(
		service.NewLanternServiceConnectHandler(svc),
		opts...,
	))
	if rep != nil {
		mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(
			service.NewLanternReplicationServiceConnectHandler(rep),
			opts...,
		))
	}

	srv := httptest.NewUnstartedServer(mux)
	// Enable unencrypted HTTP/2 via the Go 1.24+ Server.Protocols
	// surface (the older h2c.NewHandler wrapper is deprecated by
	// staticcheck SA1019).
	protos := new(http.Protocols)
	protos.SetHTTP1(true)
	protos.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protos
	srv.Start()
	t.Cleanup(srv.Close)
	return &connectTestServer{svc: svc, rep: rep, srv: srv, handler: srv.Config.Handler, url: srv.URL}
}

// newConnectClientFor wires a *client.Lantern via NewLanternConnect at
// the supplied URL. The constructor is forced to use an h2c-capable
// http.Client because httptest spins up plain HTTP/2-over-cleartext.
// Optional SDK-side options (WithBatchChunkSize, ...) flow
// through.
func newConnectClientFor(t *testing.T, baseURL string, opts ...client.Option) *client.Lantern {
	t.Helper()
	all := append([]client.Option{client.WithHTTPClient(h2cClient())}, opts...)
	l, err := client.NewLantern(baseURL, all...)
	if err != nil {
		t.Fatalf("NewLanternConnect: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// h2cClient returns an h2c-flavoured http.Client that matches what
// httptest.Server speaks. Each call returns a fresh client so a test
// that explicitly calls Close on the *client.Lantern does not affect
// any other in-flight client in a parallel test.
func h2cClient() *http.Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{
		Transport: &http.Transport{Protocols: protocols},
	}
}

// newInProcessClient is the default helper most integration tests
// consume: a fresh GraphCache-backed LanternService, the standard
// validation interceptor, and an h2c-backed Connect *client.Lantern.
//
// The returned cleanup is a no-op (kept in the signature so
// historical call sites stay source-compatible). The httptest.Server
// and the *client.Lantern register their own Cleanup hooks through
// the supplied *testing.T, so the test does not have to remember to
// tear anything down explicitly.
func newInProcessClient(t *testing.T) (*client.Lantern, func()) {
	t.Helper()
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	svc := service.NewLanternService(cache)
	val := provider.NewValidationInterceptor(defaultIntegrationValidationLimits())
	srv := newConnectTestServer(t, svc, nil, val.ConnectInterceptor())
	return newConnectClientFor(t, srv.url), func() {}
}

// newInProcessClientStarted mirrors newInProcessClient but calls
// svc.MarkStarted(now) right before the listener is mounted — exactly
// what App.Run does at the ready-to-serve edge (#943). It returns the
// instant passed to MarkStarted so callers can assert the StartedAt the
// server reports on the wire matches, and prove GetServerStatus surfaces
// a positive uptime once the server has been marked started (the
// regression that shipped: the trigger was dead code, so both fields
// were always absent on the wire).
func newInProcessClientStarted(t *testing.T) (*client.Lantern, time.Time, func()) {
	t.Helper()
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	svc := service.NewLanternService(cache)
	startedAt := time.Now()
	svc.MarkStarted(startedAt)
	val := provider.NewValidationInterceptor(defaultIntegrationValidationLimits())
	srv := newConnectTestServer(t, svc, nil, val.ConnectInterceptor())
	return newConnectClientFor(t, srv.url), startedAt, func() {}
}

// newInProcessClientChunked mirrors newInProcessClient but with a
// custom batch chunk size. Used by batch_error_test.go to deliberately
// trip mid-batch failures.
func newInProcessClientChunked(t *testing.T, chunkSize int) (*client.Lantern, func()) {
	t.Helper()
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	svc := service.NewLanternService(cache)
	val := provider.NewValidationInterceptor(defaultIntegrationValidationLimits())
	srv := newConnectTestServer(t, svc, nil, val.ConnectInterceptor())
	l := newConnectClientFor(t, srv.url, client.WithBatchChunkSize(chunkSize))
	return l, func() {}
}

// newInProcessClientWithPrefix mirrors newInProcessClient but enables
// the prefix index on the underlying GraphCache so list_under /
// prefix-scan integration tests pass.
func newInProcessClientWithPrefix(t *testing.T) (*client.Lantern, func()) {
	t.Helper()
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	graphcache.EnablePrefixIndex(cache)
	svc := service.NewLanternService(cache)
	val := provider.NewValidationInterceptor(defaultIntegrationValidationLimits())
	srv := newConnectTestServer(t, svc, nil, val.ConnectInterceptor())
	return newConnectClientFor(t, srv.url), func() {}
}

// newRawConnectClient returns the generated Connect-Go LanternService
// client directly (i.e. the surface that mirrors the SDK client) for
// tests that drive RPCs at the wire level — typically prefix /
// snapshot / subscribe tests that need request types not yet wrapped
// by the SDK. The returned cleanup hook is registered via t.Cleanup
// so callers may discard it.
func newRawConnectClient(t *testing.T, enablePrefixIndex bool) (graphv1connect.LanternServiceClient, func()) {
	t.Helper()
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	if enablePrefixIndex {
		graphcache.EnablePrefixIndex(cache)
	}
	svc := service.NewLanternService(cache)
	srv := newConnectTestServer(t, svc, nil)
	return graphv1connect.NewLanternServiceClient(h2cClient(), srv.url), func() {}
}

// newReplicationRawClient returns the generated Connect-Go
// LanternReplicationService client for tests that drive Subscribe /
// Snapshot streams directly. Pairs with newConnectTestServer when the
// caller supplies a non-nil replication service.
func newReplicationRawClient(t *testing.T, baseURL string) graphv1connect.LanternReplicationServiceClient {
	t.Helper()
	return graphv1connect.NewLanternReplicationServiceClient(h2cClient(), baseURL)
}

func createPrivateTestFile(path string, raw []byte) error {
	file, err := privatefile.Create(path, os.O_WRONLY)
	if err != nil {
		return err
	}
	n, err := file.Write(raw)
	if err == nil && n != len(raw) {
		err = io.ErrShortWrite
	}
	return errors.Join(err, file.Close())
}

// Fixture operation names retain original receipt intent; Role grants use only
// the central two-verb mapping. These helpers never accept negative grants.
func wirePermissionForAction(action pb.SecurityAction) pb.SecurityPermission {
	switch action {
	case pb.SecurityAction_SECURITY_ACTION_VERTEX_WRITE, pb.SecurityAction_SECURITY_ACTION_VERTEX_DELETE:
		return pb.SecurityPermission_SECURITY_PERMISSION_WRITE
	case pb.SecurityAction_SECURITY_ACTION_VERTEX_READ, pb.SecurityAction_SECURITY_ACTION_QUERY,
		pb.SecurityAction_SECURITY_ACTION_CDC_IDENTITY, pb.SecurityAction_SECURITY_ACTION_CDC_VALUE,
		pb.SecurityAction_SECURITY_ACTION_EXPORT, pb.SecurityAction_SECURITY_ACTION_RECEIPT_READ:
		return pb.SecurityPermission_SECURITY_PERMISSION_READ
	default:
		return pb.SecurityPermission_SECURITY_PERMISSION_UNSPECIFIED
	}
}

func wireDataRules(prefixes []string, permissions ...pb.SecurityPermission) []*pb.SecurityRule {
	var rules []*pb.SecurityRule
	for i, prefix := range prefixes {
		for _, permission := range permissions {
			rules = append(rules, &pb.SecurityRule{Id: fmt.Sprintf("scope-%d-%d", i, permission), Permission: permission, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: prefix}})
		}
	}
	return rules
}

// The namespaced runtime exposes typed Origin read failures. A poll may run
// during graph publication; the final assertions still require its exact cut.
func requireOriginSequence(t *testing.T, source *service.LanternService, origin hlc.NodeID) uint64 {
	t.Helper()
	seq, err := source.CommittedOriginSequence(t.Context(), origin)
	if err != nil {
		t.Fatalf("read Origin %x: %v", origin, err)
	}
	return seq
}

func requireOriginResumeCursor(t *testing.T, source *service.LanternService) map[string]uint64 {
	t.Helper()
	cursor, err := source.SubscribeResumeCursorContext(t.Context())
	if err != nil {
		t.Fatalf("read acknowledged Origin resume cursor: %v", err)
	}
	return cursor
}
