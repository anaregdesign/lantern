package integration_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	cliservice "github.com/anaregdesign/lantern/cli/service"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"

	domainmetrics "github.com/anaregdesign/lantern/server/metrics"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/net/http2"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testToken = "integration-s3cret"

// The reserved system image is private even before the full public-key mapper
// is installed. A same-named client vertex is a distinct data record.
func TestAuth_ReservedSystemImageRemainsPrivateOverConnect(t *testing.T) {
	cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Minute}}, provider.SearchConfig{Enabled: true, Positions: true})
	metadata, err := cache.EnableSystemMetadata("sys:security:revision", 1024)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := metadata.Prepare([32]byte{}, 1, []byte("hidden systemword"))
	if err != nil {
		t.Fatal(err)
	}
	stage.Commit()
	svc := service.NewLanternService(cache).WithDataNamespace().WithSearchLimits(service.SearchLimits{Enabled: true, PositionsEnabled: true}).
		WithCapacityLimits(service.CapacityLimits{MaxVertices: 1})
	srv := newConnectTestServer(t, svc, nil)
	l := newConnectClientFor(t, srv.url)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := l.GetVertex(ctx, metadata.Key()); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("system key lookup: %v", err)
	}
	if count, err := l.CountVerticesByPrefix(ctx, ""); err != nil || count != 0 {
		t.Fatalf("system image counted as data: %d %v", count, err)
	}
	if _, err := l.PutVertex(ctx, metadata.Key(), "public clientword", time.Minute); err != nil {
		t.Fatal("system reserve consumed the data capacity", err)
	}
	value, err := l.GetVertex(ctx, metadata.Key())
	if err != nil || value.GetString_() != "public clientword" {
		t.Fatalf("same-named client record: %v %v", value, err)
	}
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	before, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "clientword"}))
	if err != nil || len(before.Msg.GetHits()) != 1 {
		t.Fatal("client search failed", err)
	}
	stage, err = metadata.Prepare(metadata.Snapshot().Digest, 2, []byte("changed systemword systemword"))
	if err != nil {
		t.Fatal(err)
	}
	stage.Commit()
	after, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "clientword"}))
	if err != nil || len(after.Msg.GetHits()) != 1 || after.Msg.GetHits()[0].GetScore() != before.Msg.GetHits()[0].GetScore() {
		t.Fatal("system-only change affected public ranking", err)
	}
	hidden, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "systemword", Options: &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ALL},
	}))
	if err != nil || len(hidden.Msg.GetHits()) != 0 {
		t.Fatal("system content entered business search", err)
	}
	var dump bytes.Buffer
	stats, err := l.Backup(ctx, &dump, client.WithBackupFormat(client.FormatNDJSON))
	if err != nil || stats.Vertices != 1 || bytes.Contains(dump.Bytes(), []byte("systemword")) {
		t.Fatalf("public export leaked reserved image: %+v %v", stats, err)
	}
	if deleted, err := l.DeleteVerticesByPrefix(ctx, "sys:"); err != nil || deleted != 1 {
		t.Fatalf("data prefix delete: %d %v", deleted, err)
	}
	if len(metadata.Snapshot().Value) == 0 || metadata.Snapshot().Revision != 2 {
		t.Fatal("ordinary data deletion removed system image")
	}
}

func TestAuth_DataNamespacePublicConnectBoundary(t *testing.T) {
	cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
	svc := service.NewLanternService(cache).WithDataNamespace()
	srv := newConnectTestServer(t, svc, nil)
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	keys := []string{"users:user1", "sys:users:user1", "data:users:user1", "日本語:ユーザ"}
	vertices := make([]*pb.Vertex, len(keys))
	for i, key := range keys {
		vertices[i] = &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "sys:literal-value"}}
	}
	if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if value, live := cache.GetVertex("data:" + key); !live || value.GetKey() != "data:"+key || value.GetString_() != "sys:literal-value" {
			t.Fatalf("physical data identity/value: %q", key)
		}
	}
	physicalKeys := make(map[string]bool, len(keys))
	for _, key := range keys {
		physicalKeys["data:"+key] = true
	}
	for _, vertex := range cache.SnapshotVertices() {
		if !physicalKeys[vertex.Key] {
			t.Fatalf("unexpected physical identity: %q", vertex.Key)
		}
	}
	got, err := raw.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: append(append([]string(nil), keys...), "sys:missing")}))
	if err != nil || len(got.Msg.GetVertices()) != len(keys) || !reflect.DeepEqual(got.Msg.GetMissing(), []string{"sys:missing"}) {
		t.Fatalf("logical plural read: %v %v", got, err)
	}
	for _, value := range got.Msg.GetVertices() {
		if !strings.HasPrefix(value.GetString_(), "sys:") {
			t.Fatal("ordinary string value was namespace-converted")
		}
	}
	if _, err := raw.PutEdge(ctx, connect.NewRequest(&pb.PutEdgeRequest{Edge: &pb.Edge{Tail: keys[0], Head: keys[1], Weight: 2}})); err != nil {
		t.Fatal(err)
	}
	edge, err := raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: keys[0], Head: keys[1]}))
	if err != nil || edge.Msg.GetEdge().GetTail() != keys[0] || edge.Msg.GetEdge().GetHead() != keys[1] {
		t.Fatalf("edge endpoint decoding: %v", err)
	}
	first, err := raw.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Limit: 1}))
	if err != nil || len(first.Msg.GetKeys()) != 1 || len(first.Msg.GetNextCursor()) == 0 {
		t.Fatalf("empty prefix first page: %v", err)
	}
	second, err := raw.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Limit: 10, Cursor: first.Msg.GetNextCursor()}))
	if err != nil || len(second.Msg.GetKeys()) != len(keys)-1 {
		t.Fatalf("logical cursor continuation: %v", err)
	}
	if _, err := raw.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "sys:", Cursor: first.Msg.GetNextCursor()})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("cursor scope substitution accepted: %v", err)
	}
	if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "safe"}, {Key: ""}}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid mixed batch: %v", err)
	}
	if _, live := cache.GetVertex("data:safe"); live {
		t.Fatal("invalid mixed batch partially committed")
	}
	if _, err := raw.DeleteVerticesByPrefix(ctx, connect.NewRequest(&pb.DeleteVerticesByPrefixRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty destructive prefix guard: %v", err)
	}
	count, err := raw.CountVerticesByPrefix(ctx, connect.NewRequest(&pb.CountVerticesByPrefixRequest{Prefix: "sys:"}))
	if err != nil || count.Msg.GetCount() != 1 {
		t.Fatalf("literal sys prefix count: %v", err)
	}
}

func TestAuth_DataNamespaceCursorErrorsAndEquivalentOrderRealConnect(t *testing.T) {
	cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{Enabled: true, Positions: true})
	svc := service.NewLanternService(cache).WithDataNamespace().WithSearchLimits(service.SearchLimits{Enabled: true, PositionsEnabled: true})
	srv := newConnectTestServer(t, svc, nil)
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	if _, err := raw.PutVertices(t.Context(), connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "orders:a"}, {Key: "orders:b"}}})); err != nil {
		t.Fatal(err)
	}
	for _, keys := range []bool{false, true} {
		var cursor []byte
		if keys {
			first, err := raw.ScanVertexKeys(t.Context(), connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "orders:", Limit: 1}))
			if err != nil {
				t.Fatal(err)
			}
			cursor = first.Msg.NextCursor
			second, err := raw.ScanVertexKeys(t.Context(), connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "orders:", Limit: 1, Order: pb.ScanOrder_SCAN_ORDER_ASC, Cursor: cursor}))
			if err != nil || !reflect.DeepEqual(second.Msg.Keys, []string{"orders:b"}) {
				t.Fatal(second, err)
			}
		} else {
			first, err := raw.ScanVertices(t.Context(), connect.NewRequest(&pb.ScanVerticesRequest{Prefix: "orders:", Limit: 1}))
			if err != nil {
				t.Fatal(err)
			}
			cursor = first.Msg.NextCursor
			second, err := raw.ScanVertices(t.Context(), connect.NewRequest(&pb.ScanVerticesRequest{Prefix: "orders:", Limit: 1, Order: pb.ScanOrder_SCAN_ORDER_ASC, Cursor: cursor}))
			if err != nil || len(second.Msg.Vertices) != 1 || second.Msg.Vertices[0].Key != "orders:b" {
				t.Fatal(second, err)
			}
		}
		if _, err := raw.ScanVertices(t.Context(), connect.NewRequest(&pb.ScanVerticesRequest{Prefix: "orders:", Order: pb.ScanOrder_SCAN_ORDER_DESC, Cursor: cursor})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatal("wrong scope accepted", err)
		}
	}
	_, err := raw.SearchVertices(t.Context(), connect.NewRequest(&pb.SearchVerticesRequest{Prefix: "orders:", Query: "term", Cursor: []byte{1}}))
	var ce *connect.Error
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !errors.As(err, &ce) || len(ce.Details()) != 1 {
		t.Fatal("missing typed Search error", err)
	}
	detail, err := ce.Details()[0].Value()
	if err != nil || detail.(*pb.SearchErrorDetail).Reason != pb.SearchErrorReason_SEARCH_CURSOR_INVALID {
		t.Fatal(detail, err)
	}
}

func TestAuth_DataNamespaceReceiptReplayOverConnect(t *testing.T) {
	config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "receipts.wal"), hlc.NodeID{0x49})
	config.NamespaceFormat = "namespaced-v1"
	runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary := runtime.Executor().WithDataNamespace().WithTombstoneTTL(2 * time.Hour)
	rep := runtime.Replication()
	if err := runtime.CertifyInstallation(primary, rep); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CertifyReceiptBackup(primary, rep); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ActivatePublicReceipts(primary, rep); err != nil {
		t.Fatal(err)
	}
	// This fixture tests receipt replay mechanics, independently of public authentication.
	server := newConnectTestServer(t, primary, rep)
	sdk := newConnectClientFor(t, server.url)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	capability, err := sdk.GetReceiptCapability(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, err := client.NewReceiptOperationID(capability.Continuity.Epoch, time.Now(), [24]byte{0x51})
	if err != nil {
		t.Fatal(err)
	}
	receiptContext := client.ReceiptContext{Mutation: client.ReceiptMutationPutVertex, Continuity: capability.Continuity,
		GroupID: client.ReceiptGroupID{0x52}, OperationIDs: []client.ReceiptOperationID{id}}
	for range 2 {
		result, err := sdk.PutVertexWithReceipt(ctx, "sys:client", "logical intent", time.Hour, receiptContext)
		if err != nil || result.Outcome != client.PutOutcomeAppliedAndLive {
			t.Fatalf("namespaced receipt Put/replay: %v", err)
		}
	}
	if got, live := runtime.GraphCache().GetVertex("data:sys:client"); !live || got.GetString_() != "logical intent" || primary.LocalSeq(config.NodeID) != 1 {
		t.Fatal("receipt replay duplicated or misclassified the graph effect")
	}
	status, err := sdk.GetReceiptStatus(ctx, id)
	if err != nil || status.State != client.ReceiptConfirmed || status.Receipt == nil {
		t.Fatalf("namespaced receipt status: %v", err)
	}
	if _, err := sdk.PutVertexWithReceipt(ctx, "data:sys:client", "logical intent", time.Hour, receiptContext); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("distinct logical identity reused receipt intent: %v", err)
	}
	if _, live := runtime.GraphCache().GetVertex("data:data:sys:client"); live {
		t.Fatal("conflicting receipt created a second data identity")
	}
}

func TestAuth_ModePreflightAndAnonymousConnect(t *testing.T) {
	for _, setting := range os.Environ() {
		name, _, _ := strings.Cut(setting, "=")
		if strings.HasPrefix(name, "LANTERN_AUTH_") || strings.HasPrefix(name, "LANTERN_OIDC_") || strings.HasPrefix(name, "LANTERN_SECURITY_") {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "unset", true: "explicit off"}[explicit], func(t *testing.T) {
			if explicit {
				t.Setenv("LANTERN_AUTH_MODE", "off")
			}
			cfg, err := provider.NewConfig(os.Environ())
			if err != nil || cfg.Security.Mode != "off" {
				t.Fatalf("anonymous config: %v", err)
			}
			cache := provider.NewGraphCache(cfg.Cache, cfg.Search)
			srv := newConnectTestServer(t, service.NewLanternService(cache), nil)
			l := newConnectClientFor(t, srv.url)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := l.PutVertex(ctx, "anonymous:1", "value", time.Minute); err != nil {
				t.Fatal(err)
			}
			if _, err := l.GetVertex(ctx, "anonymous:1"); err != nil {
				t.Fatal(err)
			}
			if _, err := l.GetVertex(ctx, "missing"); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("missing contract: %v", err)
			}
		})
	}
	t.Run("OIDC settings never fall through to OFF", func(t *testing.T) {
		t.Setenv("LANTERN_OIDC_ADMIN_ISSUER", "https://idp.example")
		if cfg, err := provider.NewConfig(os.Environ()); err == nil || cfg != nil {
			t.Fatal("partial OIDC configuration produced an anonymous serving config")
		}
		t.Setenv("LANTERN_AUTH_MODE", "oidc")
		if cfg, err := provider.NewConfig(os.Environ()); err == nil || cfg != nil {
			t.Fatalf("incomplete OIDC configuration: %v", err)
		}
	})
}

func TestAuth_RawSingularPutEdgeRejectsNonFiniteSourceOverH2C(t *testing.T) {
	nodeID := hlc.NodeID{0x7a}
	config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "graph"), nodeID)
	runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := runtime.Close(); err != nil {
			t.Errorf("close durable runtime: %v", err)
		}
	})
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	replicationService := runtime.Replication()
	if err := runtime.CertifyInstallation(primary, replicationService); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CertifyReceiptBackup(primary, replicationService); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ActivatePublicReceipts(primary, replicationService); err != nil {
		t.Fatal(err)
	}
	srv := newConnectTestServer(
		t, primary, replicationService,
		provider.NewValidationInterceptor(defaultIntegrationValidationLimits()).ConnectInterceptor(),
	)
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	ctx := t.Context()
	putEdgeRequest := func(edge *pb.Edge) *connect.Request[pb.PutEdgeRequest] {
		req := connect.NewRequest(&pb.PutEdgeRequest{Edge: edge})
		return req
	}
	putEdgesRequest := func(edges []*pb.Edge) *connect.Request[pb.PutEdgesRequest] {
		req := connect.NewRequest(&pb.PutEdgesRequest{Edges: edges})
		return req
	}

	beforeReceipts := runtime.ReceiptStats()
	beforeOrigins := requireOriginResumeCursor(t, primary)
	beforeLog, beforeCapacity, beforeEvicted := runtime.MutationLogStats()
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		length, capacity, evicted := runtime.MutationLogStats()
		if runtime.ReceiptStats() != beforeReceipts ||
			!reflect.DeepEqual(requireOriginResumeCursor(t, primary), beforeOrigins) ||
			primary.LocalSeq(nodeID) != 0 ||
			length != beforeLog || capacity != beforeCapacity || evicted != beforeEvicted ||
			runtime.GraphCache().VertexCount() != 0 || runtime.GraphCache().EdgeCount() != 0 {
			t.Fatalf("rejected source changed receipts/origin/log/graph: receipt=%+v origin=%+v log=%d/%d/%d vertices=%d edges=%d",
				runtime.ReceiptStats(), requireOriginResumeCursor(t, primary), length, capacity, evicted,
				runtime.GraphCache().VertexCount(), runtime.GraphCache().EdgeCount())
		}
	}
	for _, weight := range []struct {
		name  string
		value float32
	}{
		{"NaN", float32(math.NaN())},
		{"positive infinity", float32(math.Inf(1))},
		{"negative infinity", float32(math.Inf(-1))},
	} {
		t.Run("singular/"+weight.name, func(t *testing.T) {
			// SDK PutEdge conveniences call PutEdges; the generated client
			// exercises the singular RPC and its own interceptor path.
			_, err := raw.PutEdge(ctx, putEdgeRequest(&pb.Edge{
				Tail: "singular", Head: "edge", Weight: weight.value,
			}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("raw PutEdge = %v, want InvalidArgument", err)
			}
			assertUnchanged(t)
		})
		t.Run("plural/"+weight.name, func(t *testing.T) {
			_, err := raw.PutEdges(ctx, putEdgesRequest([]*pb.Edge{
				{Tail: "prefix", Head: "edge", Weight: 1},
				{Tail: "plural", Head: "edge", Weight: weight.value},
			}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("raw PutEdges = %v, want InvalidArgument", err)
			}
			assertUnchanged(t)
		})
	}
	put, err := raw.PutEdge(ctx, putEdgeRequest(&pb.Edge{
		Tail: "singular", Head: "edge", Weight: 2.5,
	}))
	if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("finite raw PutEdge = %+v, %v", put, err)
	}
	plural, err := raw.PutEdges(ctx, putEdgesRequest([]*pb.Edge{
		{Tail: "plural", Head: "edge", Weight: math.MaxFloat32},
	}))
	if err != nil || len(plural.Msg.GetOutcomes()) != 1 ||
		plural.Msg.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("finite raw PutEdges = %+v, %v", plural, err)
	}
	if got, live := runtime.GraphCache().GetWeight("singular", "edge"); !live || got != 2.5 {
		t.Fatalf("finite singular edge = %v, live=%t", got, live)
	}
	if got, live := runtime.GraphCache().GetWeight("plural", "edge"); !live || got != math.MaxFloat32 {
		t.Fatalf("finite plural edge = %v, live=%t", got, live)
	}
	length, _, _ := runtime.MutationLogStats()
	if primary.LocalSeq(nodeID) != 2 || length != beforeLog+2 || runtime.ReceiptStats() != beforeReceipts {
		t.Fatalf("finite writes did not publish exactly twice: origin=%d log=%d receipts=%+v",
			primary.LocalSeq(nodeID), length, runtime.ReceiptStats())
	}
}

// The two reflection versions have the same message wire shape. An explicit
// method path prevents the client from falling back and hiding a broken mount.
func currentReflectionServices(ctx context.Context, client *http.Client, baseURL, version, token string) ([]string, error) {
	call := connect.NewClient[reflectionv1.ServerReflectionRequest, reflectionv1.ServerReflectionResponse](
		client, baseURL+"/grpc.reflection."+version+".ServerReflection/ServerReflectionInfo", connect.WithGRPC(),
	).CallBidiStream(ctx)
	if token != "" {
		call.RequestHeader().Set("Authorization", "Bearer "+token)
	}
	sendErr := call.Send(&reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{ListServices: ""}})
	requestCloseErr := call.CloseRequest()
	response, err := call.Receive()
	responseCloseErr := call.CloseResponse()
	if err != nil {
		return nil, err
	}
	if response.GetListServicesResponse() == nil {
		return nil, errors.New("reflection returned no service list")
	}
	var names []string
	for _, service := range response.GetListServicesResponse().GetService() {
		names = append(names, service.GetName())
	}
	slices.Sort(names)
	return names, errors.Join(sendErr, requestCloseErr, responseCloseErr)
}

// Status names the immutable original outcome, independently of later policy.
func TestAuth_OIDCSecurityChangeCommitProofRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	admin := f.token(t, "admin", nil)
	var first *pb.CurrentSecurityReview
	var original *pb.CurrentSecurityOriginalOutcome
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			principal, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			changes := make([]*pb.SecurityChange, count)
			for i := range changes {
				changes[i] = &pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: fmt.Sprintf("proof_%d_%d", count, i), Name: "Original policy"}}}
			}
			prepared, err := prepareAuthorityWireReview(t.Context(), f.client, admin, principal.Msg.Version, changes)
			if err != nil || prepared.CurrentReview == nil {
				t.Fatal("authoritative review", err)
			}
			review := prepared.CurrentReview
			var result *pb.CurrentSecurityChangeResult
			if count == 1 {
				response, err := f.client.ApplySecurityChange(t.Context(), securityWireRequest(admin, &pb.ApplySecurityChangeRequest{CurrentReview: review}))
				if err != nil || response.Msg.Version != nil || response.Msg.Applied {
					t.Fatal("singular current Apply aliased scalar success", err)
				}
				result = response.Msg.CurrentResult
			} else {
				response, err := f.client.ApplySecurityChanges(t.Context(), securityWireRequest(admin, &pb.ApplySecurityChangesRequest{CurrentReview: review}))
				if err != nil || response.Msg.Version != nil || len(response.Msg.Applied) != 0 {
					t.Fatal("plural current Apply aliased scalar outcomes", err)
				}
				result = response.Msg.CurrentResult
			}
			if err := f.waitForAppliedAuthority(t, t.Context(), result); err != nil {
				t.Fatal(err)
			}
			if len(result.Original.Items) != count || !proto.Equal(result.ChangeId, review.ChangeId) || !bytes.Equal(result.IntentDigest, review.IntentDigest) || result.Original.ResultingCut.Sequence != review.ExpectedCut.Sequence+1 {
				t.Fatal("original item/ID/full-cut binding changed")
			}
			for index, item := range result.Original.Items {
				if item.Index != uint32(index) || item.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED {
					t.Fatal("unaligned original item")
				}
			}
			request := &pb.GetSecurityChangeStatusRequest{CurrentProfile: review.Profile, CurrentChangeId: review.ChangeId, CurrentIntentDigest: review.IntentDigest}
			status, err := f.client.GetSecurityChangeStatus(t.Context(), securityWireRequest(admin, request))
			if err != nil || !proto.Equal(status.Msg.CurrentResult.Original, result.Original) || status.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("immutable retained proof", err)
			}
			retry, err := f.client.ApplySecurityChanges(t.Context(), securityWireRequest(admin, &pb.ApplySecurityChangesRequest{CurrentReview: review}))
			if err != nil || !proto.Equal(retry.Msg.CurrentResult.Original, result.Original) {
				t.Fatal("retry replaced original outcome", err)
			}
			if count == 1 {
				first, original = proto.Clone(review).(*pb.CurrentSecurityReview), proto.Clone(result.Original).(*pb.CurrentSecurityOriginalOutcome)
			}
		})
	}
	if _, err := f.applyChange(t, t.Context(), admin, &pb.SecurityChange{Operation: &pb.SecurityChange_DeleteRole{DeleteRole: "proof_1_0"}}); err != nil {
		t.Fatal(err)
	}
	request := &pb.GetSecurityChangeStatusRequest{CurrentProfile: first.Profile, CurrentChangeId: first.ChangeId, CurrentIntentDigest: first.IntentDigest}
	status, err := f.client.GetSecurityChangeStatus(t.Context(), securityWireRequest(admin, request))
	if err != nil || !proto.Equal(status.Msg.CurrentResult.Original, original) {
		t.Fatal("later policy replaced original proof", err)
	}
	if _, err := f.client.GetSecurityChangeStatus(t.Context(), connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("anonymous original proof", err)
	}
	unknown := proto.Clone(request).(*pb.GetSecurityChangeStatusRequest)
	unknown.CurrentChangeId.Nonce = bytes.Repeat([]byte{99}, 16)
	unresolved, err := f.client.GetSecurityChangeStatus(t.Context(), securityWireRequest(admin, unknown))
	if unresolved != nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("fabricated original ID disclosed absence or safe nonexecution", err)
	}
}

func TestAuth_OIDCManagementRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	ctx := t.Context()
	capabilities, err := f.client.GetAuthCapabilities(ctx, connect.NewRequest(&pb.GetAuthCapabilitiesRequest{}))
	if err != nil || capabilities.Msg.Mode != pb.AuthMode_AUTH_MODE_OIDC || len(capabilities.Msg.LoginIssuers) != 1 {
		t.Fatal("capability boundary", err)
	}
	if _, err := f.client.ListRoles(ctx, connect.NewRequest(&pb.ListRolesRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("anonymous management", err)
	}
	admin := f.token(t, "admin", nil)
	principal, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil || principal.Msg.Identity.Subject != "admin" || len(principal.Msg.Roles) != 1 || !principal.Msg.RecentAuthentication || principal.Msg.CsrfToken != "" {
		t.Fatal("verified principal", err)
	}
	registration, err := f.client.GetRegistrationPolicy(ctx, securityWireRequest(admin, &pb.GetRegistrationPolicyRequest{}))
	if err != nil || registration.Msg.Policy != nil || registration.Msg.Version == nil || registration.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("absent registration policy read", err)
	}
	initial := proto.Clone(principal.Msg.Version).(*pb.SecurityVersion)
	readerIdentity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "reader"}
	readerToken := f.token(t, "reader", func(c map[string]any) { c["roles"] = []string{"security_admin"} })
	if _, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(readerToken, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("unregistered token enrolled itself", err)
	}
	role := &pb.SecurityRole{Id: "reader", Name: "Tenant reader", Rules: []*pb.SecurityRule{
		{Id: "read", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "tenant:public:"}},
	}}
	prepared, err := prepareAuthorityWireReview(ctx, f.client, admin, initial, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: role}},
		{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: readerIdentity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: readerIdentity, RoleId: "reader"}}},
	})
	if err != nil || prepared.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
		t.Fatal("ordinary data review", err)
	}
	command := &pb.ApplySecurityChangesRequest{CurrentReview: prepared.CurrentReview}
	commit, err := f.client.ApplySecurityChanges(ctx, securityWireRequest(admin, command))
	if err != nil {
		t.Fatal("atomic role command", err)
	}
	if err := f.waitForAppliedAuthority(t, ctx, commit.Msg.CurrentResult); err != nil || len(commit.Msg.CurrentResult.Original.Items) != 3 {
		t.Fatal("atomic aligned current outcome", err)
	}
	retry, err := f.client.ApplySecurityChanges(ctx, securityWireRequest(admin, command))
	if err != nil || !proto.Equal(retry.Msg.CurrentResult.Original, commit.Msg.CurrentResult.Original) {
		t.Fatal("retained original retry", err)
	}
	reader, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(readerToken, &pb.GetCurrentPrincipalRequest{}))
	if err != nil || len(reader.Msg.Roles) != 1 || reader.Msg.Roles[0].Id != "reader" {
		t.Fatal("Role-only membership", err)
	}
	if _, err := f.client.ListUsers(ctx, securityWireRequest(readerToken, &pb.ListUsersRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("reader token Role claim granted management", err)
	}
	if _, err := f.client.GetRegistrationPolicy(ctx, securityWireRequest(readerToken, &pb.GetRegistrationPolicyRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("reader disclosed registration policy", err)
	}
	// Grant schema.read explicitly in the isolated fixture: security.manage
	// does not imply it. The registered data reader retains no schema grant.
	schemaRole := &pb.SecurityRole{Id: "reflection_schema_reader", Rules: []*pb.SecurityRule{{
		Id:         "schema",
		Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_SCHEMA,
	}}}
	if _, err := f.applyChanges(t, ctx, admin, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: schemaRole}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: principal.Msg.Identity, RoleId: schemaRole.Id}}},
	}); err != nil {
		t.Fatal("fixture schema Role through current authority", err)
	}
	// Exercise the certified production mounts with current schema authority.
	schema, err := f.client.ExplainAccess(ctx, securityWireRequest(admin, &pb.ExplainAccessRequest{
		Identity: principal.Msg.Identity, Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_SCHEMA,
	}))
	if err != nil || !schema.Msg.Allowed {
		t.Fatal("fixture lacks current schema authority", err)
	}
	wantServices := []string{graphv1connect.LanternServiceName, graphv1connect.LanternSecurityServiceName,
		graphv1connect.LanternNativeAuthServiceName, graphv1connect.LanternChangeServiceName, "grpc.health.v1.Health"}
	slices.Sort(wantServices)
	reflectionHTTP := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}
	for _, version := range []string{"v1", "v1alpha"} {
		for _, actor := range []struct {
			name, token string
			wantCode    connect.Code
		}{
			{"anonymous", "", connect.CodeUnauthenticated},
			{"invalid Bearer", "invalid-credential", connect.CodeUnauthenticated},
			{"data reader lacks schema.read", readerToken, connect.CodePermissionDenied},
			{"current schema.read", admin, 0},
		} {
			t.Run("reflection/"+version+"/"+actor.name, func(t *testing.T) {
				names, err := currentReflectionServices(t.Context(), reflectionHTTP, f.server.URL, version, actor.token)
				if actor.wantCode != 0 {
					if connect.CodeOf(err) != actor.wantCode || len(names) != 0 {
						t.Fatalf("reflection disclosed names or changed refusal: %v, %v", names, err)
					}
					return
				}
				if err != nil || !reflect.DeepEqual(names, wantServices) {
					t.Fatalf("current public reflection services = %v, %v; want %v", names, err, wantServices)
				}
			})
		}
	}
	for key, want := range map[string]bool{"tenant:public:1": true, "tenant:private:1": false, "other:1": false} {
		result, err := f.client.ExplainAccess(ctx, securityWireRequest(admin, &pb.ExplainAccessRequest{Identity: readerIdentity, Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, LogicalKey: &key}))
		if err != nil || result.Msg.Allowed != want {
			t.Fatal("prefix policy", key, err)
		}
		for _, match := range result.Msg.Matches {
			if match.Permission != pb.SecurityPermission_SECURITY_PERMISSION_READ || match.ResourceKind != pb.SecurityResource_SECURITY_RESOURCE_DATA || match.Endpoint != "" {
				t.Fatal("key explanation lost its constituent action", match)
			}
		}
	}
	edgeExplanation, err := f.client.ExplainAccess(ctx, securityWireRequest(admin, &pb.ExplainAccessRequest{Identity: readerIdentity, Action: pb.SecurityAction_SECURITY_ACTION_EDGE_READ, Edge: &pb.SecurityEdgeIdentity{Tail: "tenant:public:1", Head: "tenant:private:1"}}))
	if err != nil || edgeExplanation.Msg.Allowed || len(edgeExplanation.Msg.Matches) != 1 {
		t.Fatal("derived Edge explanation drift", edgeExplanation, err)
	}
	for _, match := range edgeExplanation.Msg.Matches {
		if match.Permission != pb.SecurityPermission_SECURITY_PERMISSION_READ || match.ResourceKind != pb.SecurityResource_SECURITY_RESOURCE_DATA || match.Endpoint != "tail" && match.Endpoint != "head" {
			t.Fatal("Edge explanation omitted its endpoint/action", match)
		}
	}
	remove := []*pb.SecurityChange{{Operation: &pb.SecurityChange_DeleteRole{DeleteRole: "reader"}}}
	if _, err := prepareAuthorityWireReview(ctx, f.client, admin, initial, remove); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal("stale full-cut review", err)
	}
	fresh, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepareAuthorityWireReview(ctx, f.client, admin, fresh.Msg.Version, remove); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal("in-use Role deleted", err)
	}
	page, err := f.client.ListUsers(ctx, securityWireRequest(admin, &pb.ListUsersRequest{Limit: 1}))
	if err != nil || page.Msg.NextCursor == "" {
		t.Fatal("bounded listing", err)
	}
	if _, err := f.client.ListUsers(ctx, securityWireRequest(f.token(t, "other", nil), &pb.ListUsersRequest{Limit: 1, Cursor: page.Msg.NextCursor})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal("cursor changed Principal", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, f.server.URL+graphv1connect.LanternSecurityServiceApplySecurityChangesProcedure, strings.NewReader(`{"currentReview":{},"permissions":["manage"]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Connect-Protocol-Version", "1")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Host", request.URL.Host)
	request.Header.Set("Authorization", "Bearer "+admin)
	response, requestErr := h2cClient().Do(request)
	if requestErr == nil {
		_ = response.Body.Close()
		if response.StatusCode != http.StatusBadRequest {
			t.Fatal("unknown direct-grant field accepted", response.StatusCode)
		}
	}
	// The bounded current decoder may abort before acquiring an output grant.
	// Prove the owner remains usable and no malformed input changed its cut.
	unchanged, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil || !proto.Equal(unchanged.Msg.Version, page.Msg.Version) {
		t.Fatal("malformed JSON changed authority or stopped the owner", err)
	}

	if _, err := f.applyChange(t, ctx, admin, &pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: readerIdentity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_SUSPENDED}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(readerToken, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("current suspension bypassed", err)
	}
	if _, err := f.client.ListUsers(ctx, securityWireRequest(admin, &pb.ListUsersRequest{Limit: 1, Cursor: page.Msg.NextCursor})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal("cursor survived policy change", err)
	}
}

// One real current-authority fixture exercises the public two-verb contract.
// Separate Roles union their grants; selector-free management grants remain
// independent from Data and write-only effects never become read authority.
func TestAuth_OIDCReadWriteTypedResourcesRealConnect(t *testing.T) {
	f := newOIDCControlWireFixtureOptions(t, nil, true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	admin := f.token(t, "admin", nil)
	if _, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{})); err != nil {
		t.Fatal(err)
	}
	roles := []*pb.SecurityRole{
		{Id: "read", Rules: wireDataRules([]string{"shared:"}, pb.SecurityPermission_SECURITY_PERMISSION_READ)},
		{Id: "write", Rules: wireDataRules([]string{"shared:"}, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)},
		{Id: "empty"},
		{Id: "typed", Rules: []*pb.SecurityRule{
			{Id: "security", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_SECURITY},
			{Id: "settings", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_SETTINGS},
			{Id: "operations", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_OPERATIONS},
			{Id: "schema", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_SCHEMA},
		}},
	}
	var changes []*pb.SecurityChange
	for _, role := range roles {
		changes = append(changes, &pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: role}})
	}
	for subject, roleIDs := range map[string][]string{"reader": {"read"}, "writer": {"write"}, "union": {"read", "write"}, "ungranted": {"empty"}, "typed": {"typed"}} {
		identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: subject}
		changes = append(changes, &pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}})
		for _, roleID := range roleIDs {
			changes = append(changes, &pb.SecurityChange{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: roleID}}})
		}
	}
	if _, err := f.applyChanges(t, ctx, admin, changes); err != nil {
		t.Fatal(err)
	}
	reader, writer, union := f.token(t, "reader", nil), f.token(t, "writer", nil), f.token(t, "union", nil)
	if policy, err := f.client.GetEdgePolicy(ctx, securityWireRequest(admin, &pb.GetEdgePolicyRequest{})); err != nil || policy.Msg.Policy.Mode != pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_READ_READ {
		t.Fatal("default global Edge RR", err)
	}
	for _, key := range []string{"shared:tail", "shared:head"} {
		if result, err := f.data.PutVertex(ctx, securityWireRequest(union, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}})); err != nil || result.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || result.Msg.GetAcceptance() != nil {
			t.Fatal("union did not disclose authorized Put", err)
		}
	}
	if _, err := f.data.GetVertex(ctx, securityWireRequest(reader, &pb.GetVertexRequest{Key: "shared:tail"})); err != nil {
		t.Fatal("read exact", err)
	}
	if count, err := f.data.CountVerticesByPrefix(ctx, securityWireRequest(reader, &pb.CountVerticesByPrefixRequest{Prefix: "shared:"})); err != nil || count.Msg.Count != 2 {
		t.Fatal("read query", err)
	}
	for _, projection := range []pb.ChangeProjection{pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, pb.ChangeProjection_CHANGE_PROJECTION_VALUE} {
		stream, err := f.changes.WatchChanges(ctx, securityWireRequest(reader, &pb.WatchChangesRequest{Prefix: "shared:", Bootstrap: true, Projection: projection}))
		if err != nil {
			t.Fatal("read CDC", err)
		}
		if !stream.Receive() || !stream.Msg().Bootstrap {
			t.Fatal("read CDC bootstrap", stream.Err())
		}
		_ = stream.Close()
	}
	if _, err := f.data.PutVertex(ctx, securityWireRequest(reader, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "shared:refused"}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("read implied write", err)
	}
	if _, err := f.data.GetVertex(ctx, securityWireRequest(writer, &pb.GetVertexRequest{Key: "shared:tail"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("write implied read", err)
	}
	if _, err := f.data.ScanVertices(ctx, securityWireRequest(writer, &pb.ScanVerticesRequest{Prefix: "shared:"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("write implied query", err)
	}
	for _, subject := range []string{"ungranted", "typed"} {
		token := f.token(t, subject, nil)
		if _, err := f.data.GetVertex(ctx, securityWireRequest(token, &pb.GetVertexRequest{Key: "shared:tail"})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("non-Data grants implied read", subject, err)
		}
		if _, err := f.data.PutVertex(ctx, securityWireRequest(token, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "shared:refused"}})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("non-Data grants implied write", subject, err)
		}
	}
	if _, err := f.client.ListRoles(ctx, securityWireRequest(union, &pb.ListRolesRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("Data implied Security", err)
	}
	if _, err := f.client.GetLogSettings(ctx, securityWireRequest(union, &pb.GetLogSettingsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("Data implied Settings", err)
	}
	if _, err := f.data.GetServerStatus(ctx, securityWireRequest(union, &pb.GetServerStatusRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("Data implied Operations", err)
	}
	typed := f.token(t, "typed", nil)
	if _, err := f.client.ListRoles(ctx, securityWireRequest(typed, &pb.ListRolesRequest{})); err != nil {
		t.Fatal("typed Security read", err)
	}
	if _, err := f.client.GetLogSettings(ctx, securityWireRequest(typed, &pb.GetLogSettingsRequest{})); err != nil {
		t.Fatal("typed Settings read", err)
	}
	if _, err := f.data.GetServerStatus(ctx, securityWireRequest(typed, &pb.GetServerStatusRequest{})); err != nil {
		t.Fatal("typed Operations read", err)
	}
	httpClient := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}
	if names, err := currentReflectionServices(ctx, httpClient, f.server.URL, "v1", union); connect.CodeOf(err) != connect.CodePermissionDenied || len(names) != 0 {
		t.Fatal("Data implied Schema", err)
	}
	if names, err := currentReflectionServices(ctx, httpClient, f.server.URL, "v1", typed); err != nil || len(names) == 0 {
		t.Fatal("typed Schema read", err)
	}
	// Fresh RR permits a reader to mutate existing-endpoint Edges, while a
	// writer lacking endpoint reads is refused. Edge reads still require reads.
	if _, err := f.data.AddEdge(ctx, securityWireRequest(reader, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "shared:tail", Head: "shared:head", Weight: 2}})); err != nil {
		t.Fatal("RR reader Edge mutation", err)
	}
	if _, err := f.data.AddEdge(ctx, securityWireRequest(writer, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "shared:tail", Head: "shared:head", Weight: 2}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("RR writer bypassed endpoint reads", err)
	}
	// Change the cluster policy through the same reviewed native transaction;
	// status/replay recover the original change and stale cuts cannot replace it.
	beforeMode, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	modeChange := []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutEdgePolicy{PutEdgePolicy: &pb.SecurityEdgePolicy{Version: 1, Mode: pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_WRITE_WRITE}}}}
	prepared, err := prepareAuthorityWireReview(ctx, f.client, admin, beforeMode.Msg.Version, modeChange)
	if err != nil {
		t.Fatal("global mode Prepare", err)
	}
	modeCommand := &pb.ApplySecurityChangesRequest{CurrentReview: prepared.CurrentReview}
	applied, err := f.client.ApplySecurityChanges(ctx, securityWireRequest(admin, modeCommand))
	if err != nil {
		t.Fatal("global mode Apply", err)
	}
	if err := f.waitForAppliedAuthority(t, ctx, applied.Msg.CurrentResult); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareAuthorityWireReview(ctx, f.client, admin, beforeMode.Msg.Version, modeChange); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal("stale mode review accepted", err)
	}
	status, err := f.client.GetSecurityChangeStatus(ctx, securityWireRequest(admin, &pb.GetSecurityChangeStatusRequest{CurrentProfile: prepared.CurrentReview.Profile, CurrentChangeId: prepared.CurrentReview.ChangeId, CurrentIntentDigest: prepared.CurrentReview.IntentDigest}))
	if err != nil || !proto.Equal(status.Msg.CurrentResult.Original, applied.Msg.CurrentResult.Original) {
		t.Fatal("global mode status lost original", err)
	}
	replay, err := f.client.ApplySecurityChanges(ctx, securityWireRequest(admin, modeCommand))
	if err != nil || !proto.Equal(replay.Msg.CurrentResult.Original, applied.Msg.CurrentResult.Original) {
		t.Fatal("global mode replay changed original", err)
	}
	if policy, err := f.client.GetEdgePolicy(ctx, securityWireRequest(admin, &pb.GetEdgePolicyRequest{})); err != nil || policy.Msg.Policy.Mode != pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_WRITE_WRITE {
		t.Fatal("global mode did not become current", err)
	}
	if _, err := f.data.AddEdge(ctx, securityWireRequest(reader, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "shared:tail", Head: "shared:head", Weight: 2}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("old RR mode remained cached", err)
	}

	acceptance := &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}
	if result, err := f.data.AddEdge(ctx, securityWireRequest(writer, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "shared:tail", Head: "shared:head", Weight: 2}})); err != nil || !proto.Equal(result.Msg, &pb.AddEdgeResponse{Acceptance: acceptance}) {
		t.Fatal("global WW blind Edge result", err)
	}

	if result, err := f.data.PutVertex(ctx, securityWireRequest(writer, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "shared:blind", Expiration: timestamppb.New(time.Now().Add(time.Minute))}})); err != nil || !proto.Equal(result.Msg, &pb.PutVertexResponse{Acceptance: acceptance}) {
		t.Fatal("blind singular Put disclosed effect", err)
	}
	lifecycleKey := "shared:lifecycle"
	if _, err := f.data.PutVertex(ctx, securityWireRequest(union, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: lifecycleKey, Value: &pb.Vertex_String_{String_: "original"}, Expiration: timestamppb.New(time.Now().Add(time.Hour))}})); err != nil {
		t.Fatal(err)
	}
	shortened := timestamppb.New(time.Now().Add(time.Minute))
	if result, err := f.data.PutVertex(ctx, securityWireRequest(writer, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: lifecycleKey, Value: &pb.Vertex_String_{String_: "shortened"}, Expiration: shortened}})); err != nil || !proto.Equal(result.Msg, &pb.PutVertexResponse{Acceptance: acceptance}) {
		t.Fatal("write-only TTL shortening disclosed/refused", err)
	}
	if value, err := f.data.GetVertex(ctx, securityWireRequest(reader, &pb.GetVertexRequest{Key: lifecycleKey})); err != nil || value.Msg.Vertex.GetString_() != "shortened" || !proto.Equal(value.Msg.Vertex.Expiration, shortened) {
		t.Fatal("write-only TTL shortening did not apply", err)
	}
	expired := timestamppb.New(time.Now().Add(-time.Minute))
	if result, err := f.data.PutVertex(ctx, securityWireRequest(writer, &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{Key: lifecycleKey, Expiration: expired}})); err != nil || !proto.Equal(result.Msg, &pb.PutVertexResponse{Acceptance: acceptance}) {
		t.Fatal("write-only condition miss disclosed/refused", err)
	}
	if value, err := f.data.GetVertex(ctx, securityWireRequest(reader, &pb.GetVertexRequest{Key: lifecycleKey})); err != nil || value.Msg.Vertex.GetString_() != "shortened" {
		t.Fatal("blind if_absent miss changed live value", err)
	}
	if result, err := f.data.PutVertex(ctx, securityWireRequest(writer, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: lifecycleKey, Expiration: expired}})); err != nil || !proto.Equal(result.Msg, &pb.PutVertexResponse{Acceptance: acceptance}) {
		t.Fatal("write-only born-expired Put disclosed/refused", err)
	}
	if _, err := f.data.GetVertex(ctx, securityWireRequest(reader, &pb.GetVertexRequest{Key: lifecycleKey})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("write-only born-expired Put did not remove value", err)
	}

	if result, err := f.data.PutVertices(ctx, securityWireRequest(writer, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "shared:blind"}, {Key: "shared:blind2"}}})); err != nil || !proto.Equal(result.Msg, &pb.PutVerticesResponse{Acceptance: acceptance}) {
		t.Fatal("blind plural Put disclosed effect", err)
	}
	if result, err := f.data.DeleteVertex(ctx, securityWireRequest(writer, &pb.DeleteVertexRequest{Key: "shared:blind"})); err != nil || !proto.Equal(result.Msg, &pb.DeleteVertexResponse{Acceptance: acceptance}) {
		t.Fatal("blind singular Delete disclosed effect", err)
	}
	if result, err := f.data.DeleteVertices(ctx, securityWireRequest(writer, &pb.DeleteVerticesRequest{Keys: []string{"shared:blind2", "shared:missing"}})); err != nil || !proto.Equal(result.Msg, &pb.DeleteVerticesResponse{Acceptance: acceptance}) {
		t.Fatal("blind plural Delete disclosed effect", err)
	}
	if result, err := f.data.DeleteVerticesByPrefix(ctx, securityWireRequest(writer, &pb.DeleteVerticesByPrefixRequest{Prefix: "shared:blind", DryRun: true})); err != nil || !proto.Equal(result.Msg, &pb.DeleteVerticesByPrefixResponse{Acceptance: acceptance}) {
		t.Fatal("blind prefix Delete disclosed count", err)
	}
	if _, err := f.data.PutVertices(ctx, securityWireRequest(writer, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "shared:atomic"}, {Key: "outside:refused"}}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("outside mixed batch admitted", err)
	}
	if _, err := f.data.GetVertex(ctx, securityWireRequest(reader, &pb.GetVertexRequest{Key: "shared:atomic"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("refused batch partially wrote", err)
	}
}

func TestAuth_MachineRoleBearerRealConnect(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	token := "lnt_m1_" + base64.RawURLEncoding.EncodeToString(secret)
	readerSecret := make([]byte, 32)
	if _, err := rand.Read(readerSecret); err != nil {
		t.Fatal(err)
	}
	readerToken := "lnt_m1_" + base64.RawURLEncoding.EncodeToString(readerSecret)
	f := newOIDCControlWireFixtureConfigured(t, func(config *oidcFixtureBootstrap) {
		if err := json.Unmarshal([]byte(`[{"id":"machine_reader","rules":[{"id":"read","permission":"read","resource":"data","prefix":"orders:public:"}]},{"id":"machine_archive_reader","rules":[{"id":"read","permission":"read","resource":"data","prefix":"archive:public:"}]}]`), &config.Roles); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		raw, err := json.Marshal([]map[string]any{{"name": "worker", "role_ids": []string{"machine_reader", "machine_archive_reader"}, "credentials": []map[string]any{{"token": token, "created_at": now, "expires_at": now.Add(time.Hour)}}}, {"name": "readonly", "role_ids": []string{"machine_reader"}, "credentials": []map[string]any{{"token": readerToken, "created_at": now, "expires_at": now.Add(time.Hour)}}}})
		if err != nil {
			t.Fatal(err)
		}
		config.Machines = json.RawMessage(raw)
	})
	for key, value := range map[string]string{"orders:public:1": "visible", "orders:private:1": "visible private", "archive:public:1": "archived"} {
		f.seedVertex(t, key, value)
	}
	before := f.fetches.Load()
	request := securityWireRequest(token, &pb.GetCurrentPrincipalRequest{})
	request.Header().Set("X-Lantern-Roles", "security_admin")
	principal, err := f.client.GetCurrentPrincipal(t.Context(), request)
	if err != nil || principal.Msg.Identity.Kind != pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_MACHINE || principal.Msg.Identity.MachineName != "worker" || principal.Msg.RecentAuthentication || principal.Msg.CsrfToken != "" || len(principal.Msg.Roles) != 2 {
		t.Fatal("machine credential confused with browser or token-supplied Roles", err)
	}
	visible, err := f.data.GetVertex(t.Context(), securityWireRequest(token, &pb.GetVertexRequest{Key: "orders:public:1"}))
	if err != nil || visible.Msg.Vertex.Key != "orders:public:1" || visible.Msg.Vertex.GetString_() != "visible" {
		t.Fatal("scoped machine read", err)
	}
	if archived, err := f.data.GetVertex(t.Context(), securityWireRequest(token, &pb.GetVertexRequest{Key: "archive:public:1"})); err != nil || archived.Msg.Vertex.GetString_() != "archived" {
		t.Fatal("machine read did not combine its assigned Roles", archived, err)
	}
	if _, err := f.data.GetVertex(t.Context(), securityWireRequest(readerToken, &pb.GetVertexRequest{Key: "archive:public:1"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("machine inherited another principal's Role", err)
	}
	keys, err := f.data.ScanVertexKeys(t.Context(), securityWireRequest(token, &pb.ScanVertexKeysRequest{Prefix: "orders:", Limit: 10}))
	if err != nil || len(keys.Msg.Keys) != 1 || keys.Msg.Keys[0] != "orders:public:1" {
		t.Fatal("machine scan escaped its read scope", keys, err)
	}
	count, err := f.data.CountVerticesByPrefix(t.Context(), securityWireRequest(token, &pb.CountVerticesByPrefixRequest{Prefix: "orders:"}))
	if err != nil || count.Msg.Count != 1 {
		t.Fatal("machine count escaped its read scope", count, err)
	}
	if found, err := f.data.SearchVertices(t.Context(), securityWireRequest(token, &pb.SearchVerticesRequest{Query: "visible", Prefix: "orders:"})); err != nil || len(found.Msg.Hits) != 1 || found.Msg.Hits[0].Key != "orders:public:1" {
		t.Fatal("machine read did not include scoped Query", found, err)
	}
	for _, key := range []string{"orders:private:1", "orders:private:missing", "other:1"} {
		if response, err := f.data.GetVertex(t.Context(), securityWireRequest(token, &pb.GetVertexRequest{Key: key})); response != nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("ungranted/existence boundary", key, err)
		}
	}

	for _, credential := range []string{token, readerToken} {
		exported, err := f.data.BackupSnapshot(t.Context(), securityWireRequest(credential, &pb.BackupSnapshotRequest{VertexPrefix: "orders:"}))
		if err != nil {
			t.Fatal("machine read did not include export", err)
		}
		var exportedKeys []string
		for exported.Receive() {
			if vertex := exported.Msg().GetVertex(); vertex != nil {
				exportedKeys = append(exportedKeys, vertex.Key)
			}
		}
		if err := exported.Err(); err != nil || !reflect.DeepEqual(exportedKeys, []string{"orders:public:1"}) {
			t.Fatal("machine export escaped scope or demanded recent auth", exportedKeys, err)
		}
	}
	denied, err := f.data.BackupSnapshot(t.Context(), securityWireRequest(readerToken, &pb.BackupSnapshotRequest{VertexPrefix: "archive:public:"}))
	if err == nil {
		for denied.Receive() {
		}
		err = denied.Err()
	}
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("machine export inherited another principal's read scope", err)
	}
	if _, err := f.data.PutVertex(t.Context(), securityWireRequest(token, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:public:1"}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("reader wrote data", err)
	}
	if _, err := f.client.ListUsers(t.Context(), securityWireRequest(token, &pb.ListUsersRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("machine claimed management", err)
	}
	for _, invalid := range []string{token + "=", token[:len(token)-1], "lnt_m1_" + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))} {
		if _, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(invalid, &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatal("invalid machine credential admitted", err)
		}
	}
	if f.fetches.Load() != before {
		t.Fatal("machine admission contacted an IdP")
	}
	// Keep production compression assembly covered with the same current
	// authority fixture. Protocol-only receipt fixtures below do not establish
	// authentication, even when their client sends an Authorization header.
	largeValue := "current-compression:" + strings.Repeat("payload-", 1024)
	f.seedVertex(t, "orders:public:compressed", largeValue)
	for _, test := range []struct {
		name, key, credential, value string
		status                       int
		compressed                   bool
	}{
		{"small current response", "orders:public:1", token, "visible", http.StatusOK, false},
		{"large current response", "orders:public:compressed", token, largeValue, http.StatusOK, true},
		{"invalid current Bearer", "orders:public:compressed", token + "=", "", http.StatusUnauthorized, false},
	} {
		t.Run("compression/"+test.name, func(t *testing.T) {
			body, err := protojson.Marshal(&pb.GetVertexRequest{Key: test.key})
			if err != nil {
				t.Fatal(err)
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				f.server.URL+graphv1connect.LanternServiceGetVertexProcedure, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Connect-Protocol-Version", "1")
			request.Header.Set("Accept-Encoding", "gzip")
			request.Header.Set("Authorization", "Bearer "+test.credential)
			client := &http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := response.Body.Close(); err != nil {
					t.Error(err)
				}
			}()
			if response.StatusCode != test.status || (response.Header.Get("Content-Encoding") == "gzip") != test.compressed {
				t.Fatalf("current response status/encoding = %d/%q", response.StatusCode, response.Header.Get("Content-Encoding"))
			}
			var reader io.Reader = response.Body
			if test.compressed {
				compressed, err := gzip.NewReader(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := compressed.Close(); err != nil {
						t.Error(err)
					}
				}()
				reader = compressed
			}
			payload, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			if test.status != http.StatusOK {
				if bytes.Contains(payload, []byte(largeValue)) {
					t.Fatal("invalid credential disclosed compressed data")
				}
				return
			}
			var result pb.GetVertexResponse
			if err := protojson.Unmarshal(payload, &result); err != nil || result.GetVertex().GetKey() != test.key || result.GetVertex().GetString_() != test.value {
				t.Fatal("current compressed data contract", err)
			}
		})
	}
	admin := f.token(t, "admin", nil)
	identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_MACHINE, MachineName: "worker"}
	if _, err := f.applyChange(t, t.Context(), admin, &pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_SUSPENDED}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.GetVertex(t.Context(), securityWireRequest(token, &pb.GetVertexRequest{Key: "orders:public:1"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("suspended machine still read data", err)
	}
}

func TestAuth_OIDCScopedReceiptRealConnect(t *testing.T) {
	f := newOIDCControlWireFixtureOptions(t, nil, true)
	for _, actor := range []struct{ name, token string }{{"anonymous", ""}, {"invalid Bearer", "invalid-credential"}} {
		t.Run("receipt authentication/"+actor.name, func(t *testing.T) {
			capability := connect.NewRequest(&pb.GetReceiptCapabilityRequest{})
			status := connect.NewRequest(&pb.GetReceiptStatusRequest{})
			if actor.token != "" {
				capability.Header().Set("Authorization", "Bearer "+actor.token)
				status.Header().Set("Authorization", "Bearer "+actor.token)
			}
			if response, err := f.data.GetReceiptCapability(t.Context(), capability); response != nil || connect.CodeOf(err) != connect.CodeUnauthenticated {
				t.Fatal("receipt capability disclosed continuity before authentication", response, err)
			}
			if response, err := f.data.GetReceiptStatus(t.Context(), status); response != nil || connect.CodeOf(err) != connect.CodeUnauthenticated {
				t.Fatal("receipt status validation preceded authentication", response, err)
			}
		})
	}
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	rules := wireDataRules([]string{"orders:1", "orders:a", "orders:b"}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)
	identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "receipt_writer"}
	other := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "other"}
	_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "receipt_writer", Rules: rules}}},
		{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "receipt_other", Rules: wireDataRules([]string{"orders:"}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)}}},
		{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "receipt_writer"}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: other, RoleId: "receipt_other"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	token := f.token(t, "receipt_writer", nil)
	capability, err := f.data.GetReceiptCapability(t.Context(), securityWireRequest(token, &pb.GetReceiptCapabilityRequest{}))
	if err != nil || !capability.Msg.Enabled {
		t.Fatal("scoped receipt capability", err)
	}
	newContext := func(seed byte) *pb.MutationReceiptContext {
		var epoch mutationreceipt.Epoch
		copy(epoch[:], capability.Msg.Policy.DeploymentEpoch)
		id, err := mutationreceipt.NewID(epoch, time.UnixMilli(int64(capability.Msg.ServerNowUnixMs)), [24]byte{seed})
		if err != nil {
			t.Fatal(err)
		}
		return &pb.MutationReceiptContext{Endpoint: capability.Msg.Endpoint, LogicalCallId: bytes.Repeat([]byte{seed}, 16), OperationIds: [][]byte{id.Bytes()}}
	}
	long := &pb.PutVertexRequest{ReceiptContext: newContext(1), Vertex: &pb.Vertex{Key: "orders:1", Value: &pb.Vertex_String_{String_: "long"}, Expiration: timestamppb.New(time.Now().Add(45 * time.Minute))}}
	if result, err := f.data.PutVertex(t.Context(), securityWireRequest(token, long)); err != nil || result.Msg.Outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatal("scoped receipt Put", err)
	}
	short := &pb.PutVertexRequest{ReceiptContext: newContext(2), Vertex: &pb.Vertex{Key: "orders:1", Value: &pb.Vertex_String_{String_: "short"}, Expiration: timestamppb.New(time.Now().Add(30 * time.Minute))}}
	if _, err := f.data.PutVertex(t.Context(), securityWireRequest(token, short)); err != nil {
		t.Fatal("authorized lifecycle reduction", err)
	}
	if _, err := f.data.PutVertex(t.Context(), securityWireRequest(token, short)); err != nil {
		t.Fatal("authorized original replay", err)
	}
	hidden := &pb.PutVertexRequest{ReceiptContext: newContext(3), Vertex: &pb.Vertex{Key: "orders:private:1"}}
	if _, err := f.data.PutVertex(t.Context(), securityWireRequest(f.token(t, "other", nil), hidden)); err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][][]byte{
		hidden.ReceiptContext.OperationIds,
		newContext(4).OperationIds,
		{long.ReceiptContext.OperationIds[0], hidden.ReceiptContext.OperationIds[0]},
		{long.ReceiptContext.OperationIds[0], newContext(5).OperationIds[0]},
	} {
		response, err := f.data.GetReceiptStatuses(t.Context(), securityWireRequest(token, &pb.GetReceiptStatusesRequest{OperationIds: ids}))
		if response != nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("hidden/unknown mixed status leaked", err)
		}
	}
	if _, err := f.data.PutVertices(t.Context(), securityWireRequest(token, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "orders:a"}, {Key: "orders:b"}}})); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.PutEdge(t.Context(), securityWireRequest(token, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "orders:a", Head: "orders:b", Weight: math.MaxFloat32}})); err != nil {
		t.Fatal(err)
	}
	add := &pb.AddEdgeRequest{ReceiptContext: newContext(6), ContribId: bytes.Repeat([]byte{6}, 24), Edge: &pb.Edge{Tail: "orders:a", Head: "orders:b", Weight: math.MaxFloat32}}
	added, err := f.data.AddEdge(t.Context(), securityWireRequest(token, add))
	if err != nil || !math.IsInf(float64(added.Msg.EffectiveWeight), 1) {
		t.Fatal("authoritative Add overflow result", err)
	}
	status, err := f.data.GetReceiptStatus(t.Context(), securityWireRequest(token, &pb.GetReceiptStatusRequest{OperationId: add.ReceiptContext.OperationIds[0]}))
	if err != nil || status.Msg.Status.State != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED || !math.IsInf(float64(status.Msg.Status.Receipt.OriginalResult.GetAddEdgeEffectiveWeight()), 1) {
		t.Fatal("status changed original non-finite Add bytes", err)
	}
	before, _, _ := f.dataRuntime.MutationLogStats()
	if replay, err := f.data.AddEdge(t.Context(), securityWireRequest(token, add)); err != nil || !math.IsInf(float64(replay.Msg.EffectiveWeight), 1) {
		t.Fatal("Add replay changed original result", err)
	}
	after, _, _ := f.dataRuntime.MutationLogStats()
	if before != after {
		t.Fatal("receipt replay appended mutation")
	}
	var withoutWrite []*pb.SecurityRule
	for _, rule := range rules {
		if rule.Permission != pb.SecurityPermission_SECURITY_PERMISSION_WRITE {
			withoutWrite = append(withoutWrite, rule)
		}
	}
	_, err = f.applyChange(t, t.Context(), admin, &pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "receipt_writer", Rules: withoutWrite}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.GetReceiptStatus(t.Context(), securityWireRequest(token, &pb.GetReceiptStatusRequest{OperationId: long.ReceiptContext.OperationIds[0]})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("original write receipt disclosed after write loss", err)
	}
	if _, err := f.data.GetReceiptStatus(t.Context(), securityWireRequest(token, &pb.GetReceiptStatusRequest{OperationId: short.ReceiptContext.OperationIds[0]})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("original TTL reduction disclosed after write loss", err)
	}
	if _, err := f.data.PutVertex(t.Context(), securityWireRequest(token, short)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("replay recomputed effect against shortened graph", err)
	}
	_, err = f.applyChange(t, t.Context(), admin, &pb.SecurityChange{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "receipt_writer"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.GetReceiptStatus(t.Context(), securityWireRequest(token, &pb.GetReceiptStatusRequest{OperationId: add.ReceiptContext.OperationIds[0]})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("Role removal disclosed original receipt", err)
	}
}

func TestAuth_OIDCScopedChangesRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	readerRules := wireDataRules([]string{"orders:1", "orders:2"}, pb.SecurityPermission_SECURITY_PERMISSION_READ)
	identityRules := wireDataRules([]string{"orders:1", "orders:2"}, pb.SecurityPermission_SECURITY_PERMISSION_READ)
	valueOnlyRules := wireDataRules([]string{"orders:1", "orders:2"}, pb.SecurityPermission_SECURITY_PERMISSION_READ)
	valueRules := wireDataRules([]string{"orders:1", "orders:2"}, pb.SecurityPermission_SECURITY_PERMISSION_READ)
	writerRules := wireDataRules([]string{""}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)
	roles := map[string][]*pb.SecurityRule{"reader": readerRules, "identity": identityRules, "values": valueRules, "value_only": valueOnlyRules, "writer": writerRules, "identity2": identityRules}
	var changes []*pb.SecurityChange
	for subject, rules := range roles {
		identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: subject}
		changes = append(changes,
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: subject, Rules: rules}}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: subject}}})
	}
	_, err = f.applyChanges(t, t.Context(), admin, changes)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	open := func(subject string, projection pb.ChangeProjection, cursor []byte) *connect.ServerStreamForClient[pb.WatchChangesResponse] {
		t.Helper()
		stream, err := f.changes.WatchChanges(ctx, securityWireRequest(f.token(t, subject, nil), &pb.WatchChangesRequest{Prefix: "orders:", Projection: projection, Bootstrap: len(cursor) == 0, Cursor: cursor}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.Close() })
		return stream
	}
	denied := open("reader", pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, nil)
	if !denied.Receive() || !denied.Msg().Bootstrap {
		t.Fatal("data read must include scoped CDC", denied.Err())
	}
	identityStream := open("identity", pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, nil)
	if !identityStream.Receive() || !identityStream.Msg().Bootstrap || len(identityStream.Msg().Cursor) == 0 || len(identityStream.Msg().Invalidations) != 0 {
		t.Fatal("opaque bootstrap missing", identityStream.Err())
	}
	bootstrapCursor := append([]byte(nil), identityStream.Msg().Cursor...)
	valueStream := open("values", pb.ChangeProjection_CHANGE_PROJECTION_VALUE, nil)
	if !valueStream.Receive() || !valueStream.Msg().Bootstrap {
		t.Fatal("value bootstrap", valueStream.Err())
	}
	stolen := open("identity2", pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, bootstrapCursor)
	if stolen.Receive() || connect.CodeOf(stolen.Err()) != connect.CodeFailedPrecondition {
		t.Fatal("same-policy Principal stole cursor", stolen.Err())
	}
	wrongProjection := open("value_only", pb.ChangeProjection_CHANGE_PROJECTION_VALUE, nil)
	if !wrongProjection.Receive() || !wrongProjection.Msg().Bootstrap {
		t.Fatal("read must include both supported CDC projections", wrongProjection.Err())
	}
	writer := f.token(t, "writer", nil)
	if _, err := f.data.PutVertices(ctx, securityWireRequest(writer, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "orders:1", Value: &pb.Vertex_String_{String_: "visible"}}, {Key: "orders:private:1", Value: &pb.Vertex_String_{String_: "hidden"}}, {Key: "other:1", Value: &pb.Vertex_String_{String_: "outside"}}}})); err != nil {
		t.Fatal(err)
	}
	nextVisible := func(stream *connect.ServerStreamForClient[pb.WatchChangesResponse]) *pb.WatchChangesResponse {
		t.Helper()
		for stream.Receive() {
			if len(stream.Msg().Invalidations) != 0 {
				return stream.Msg()
			}
		}
		t.Fatal("visible change missing", stream.Err())
		return nil
	}
	identityFrame, valueFrame := nextVisible(identityStream), nextVisible(valueStream)
	if len(identityFrame.Invalidations) != 1 || identityFrame.Invalidations[0].GetVertexKey() != "orders:1" || identityFrame.Invalidations[0].CurrentImage != nil || len(identityFrame.Cursor) != len(bootstrapCursor) {
		t.Fatal("identity disclosure", identityFrame)
	}
	if len(valueFrame.Invalidations) != 1 || valueFrame.Invalidations[0].GetVertex().GetString_() != "visible" || valueFrame.Invalidations[0].GetVertex().GetKey() != "orders:1" {
		t.Fatal("authorized local value projection", valueFrame)
	}
	valueResumed := open("values", pb.ChangeProjection_CHANGE_PROJECTION_VALUE, bytes.Clone(valueFrame.Cursor))
	resumeCursor := append([]byte(nil), identityFrame.Cursor...)
	_ = identityStream.Close()
	resumed := open("identity", pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, resumeCursor)
	if _, err := f.data.PutVertex(ctx, securityWireRequest(writer, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:private:2"}})); err != nil {
		t.Fatal(err)
	}
	// A hidden-only commit advances progress on a periodic empty frame, without
	// projecting a hidden identity, original batch count or raw origin watermark.
	if !resumed.Receive() || len(resumed.Msg().Invalidations) != 0 || len(resumed.Msg().Cursor) != len(resumeCursor) {
		t.Fatal("hidden-only progress", resumed.Err())
	}
	// Protected Edge Put requires explicit live endpoints; verify its separate CDC event.
	if _, err := f.data.PutVertex(ctx, securityWireRequest(writer, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:2"}})); err != nil {
		t.Fatal(err)
	}
	for _, stream := range []*connect.ServerStreamForClient[pb.WatchChangesResponse]{resumed, valueStream} {
		frame := nextVisible(stream)
		if len(frame.Invalidations) != 1 || frame.Invalidations[0].GetVertexKey() != "orders:2" {
			t.Fatal("explicit endpoint CDC", frame)
		}
	}
	frame := nextVisible(valueResumed)
	if len(frame.Invalidations) != 1 || frame.Invalidations[0].GetVertex().GetKey() != "orders:2" || len(frame.GetCursor()) == 0 {
		t.Fatal("same-responder VALUE resume lost the exact current image or progress", frame)
	}
	_ = valueResumed.Close()
	if _, err := f.data.PutEdges(ctx, securityWireRequest(writer, &pb.PutEdgesRequest{Edges: []*pb.Edge{{Tail: "orders:1", Head: "orders:2", Weight: 3}, {Tail: "orders:1", Head: "orders:private:1", Weight: 99}}})); err != nil {
		t.Fatal(err)
	}
	edgeFrame := nextVisible(resumed)
	if len(edgeFrame.Invalidations) != 1 || edgeFrame.Invalidations[0].GetEdgeKey().GetHead() != "orders:2" || edgeFrame.Invalidations[0].GetEdge() != nil {
		t.Fatal("Edge endpoint identity disclosure", edgeFrame)
	}
	valueEdge := nextVisible(valueStream)
	if len(valueEdge.Invalidations) != 1 || valueEdge.Invalidations[0].GetEdge().GetWeight() != 3 {
		t.Fatal("Edge value projection", valueEdge)
	}
	if _, err := f.data.DeleteVerticesByPrefix(ctx, securityWireRequest(writer, &pb.DeleteVerticesByPrefixRequest{Prefix: "orders:"})); err != nil {
		t.Fatal(err)
	}
	deleted := nextVisible(resumed)
	for _, item := range deleted.Invalidations {
		if strings.HasPrefix(item.GetVertexKey(), "orders:private:") {
			t.Fatal("prefix Delete broadened victims", deleted)
		}
	}
	readerToken := f.token(t, "reader", nil)
	if count, err := f.data.CountVerticesByPrefix(ctx, securityWireRequest(readerToken, &pb.CountVerticesByPrefixRequest{Prefix: "orders:"})); err != nil || count.Msg.Count != 0 {
		t.Fatal("read-backed rebootstrap failed", count, err)
	}
	// Any policy cut change terminates an established stream while idle and
	// invalidates its encrypted cursor, including an unrelated grant expansion.
	if _, err := f.applyChange(t, ctx, admin, &pb.SecurityChange{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "identity"}, RoleId: "identity"}}}); err != nil {
		t.Fatal(err)
	}
	for resumed.Receive() {
	}
	var revoked http2.StreamError
	if !errors.As(resumed.Err(), &revoked) || revoked.Code != http2.ErrCodeInternal {
		t.Fatal("established stream did not refuse the revoked final Write", resumed.Err())
	}
	if _, err := f.data.SearchVertices(ctx, securityWireRequest(readerToken, &pb.SearchVerticesRequest{Query: "visible", Prefix: "orders:"})); err != nil {
		t.Fatal("read grant did not include Query", err)
	}
}

func TestAuth_ControlOffRealConnect(t *testing.T) {
	runtime, closeRuntime, err := provider.NewSecurityRuntime(t.Context(), provider.SecurityConfig{Mode: "off"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime()
	_, handler := runtime.PublicControlHTTPHandler()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := graphv1connect.NewLanternSecurityServiceClient(srv.Client(), srv.URL)
	capabilities, err := client.GetAuthCapabilities(t.Context(), connect.NewRequest(&pb.GetAuthCapabilitiesRequest{}))
	if err != nil || capabilities.Msg.Mode != pb.AuthMode_AUTH_MODE_OFF || len(capabilities.Msg.LoginIssuers) != 0 {
		t.Fatal("OFF requires OIDC", err)
	}
	if _, err := client.ListRoles(t.Context(), connect.NewRequest(&pb.ListRolesRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal("OFF control accepts security edits", err)
	}
}

func (f *oidcControlWireFixture) browserRequest(t *testing.T, method, path string, cookies []*http.Cookie, csrf string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "admin.example"
	req.Header.Set("X-Forwarded-Host", "admin.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	if method == http.MethodPost {
		req.Header.Set("Origin", "https://admin.example")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	if csrf != "" {
		req.Header.Set("X-Lantern-CSRF", csrf)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	return req
}
func wireBrowserDo(t *testing.T, req *http.Request, transports ...http.RoundTripper) *http.Response {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if len(transports) > 0 {
		client.Transport = transports[0]
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}
func (f *oidcControlWireFixture) browserLoginStart(t *testing.T, cookies []*http.Cookie, transports ...http.RoundTripper) *http.Response {
	t.Helper()
	query := url.Values{"issuer": {f.provider.URL}, "return": {"/security/roles"}}
	response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, "/auth/login?"+query.Encode(), cookies, ""), transports...)
	if response.StatusCode != http.StatusFound || len(response.Cookies()) != 1 {
		t.Fatal("login start", response.StatusCode)
	}
	cookie := response.Cookies()[0]
	if cookie.Name != "__Host-lantern-login" || !cookie.Secure || !cookie.HttpOnly || cookie.Domain != "" || cookie.Path != "/" || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatal("transaction cookie boundary")
	}
	return response
}
func (f *oidcControlWireFixture) browserCallbackPath(t *testing.T, start *http.Response, subject string, wrongNonce bool) string {
	t.Helper()
	authorize, err := url.Parse(start.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	query := authorize.Query()
	if query.Get("code_challenge_method") != "S256" || query.Get("response_type") != "code" || query.Get("scope") != "openid email" || query.Get("nonce") == "" || query.Get("state") == "" {
		t.Fatal("code/nonce/PKCE missing")
	}
	if query.Get("max_age") == "0" {
		if query.Get("prompt") != "login" || query.Get("claims") != `{"id_token":{"auth_time":{"essential":true}}}` {
			t.Fatal("step-up omitted signed authentication evidence")
		}
	} else if query.Get("max_age") != "" || query.Get("prompt") != "" || query.Get("claims") != "" {
		t.Fatal("ordinary login imposed reauthentication")
	}
	var rawCode [16]byte
	if _, err := rand.Read(rawCode[:]); err != nil {
		t.Fatal(err)
	}
	code := base64.RawURLEncoding.EncodeToString(rawCode[:])
	f.mu.Lock()
	f.codes[code] = oidcWireCode{nonce: query.Get("nonce"), challenge: query.Get("code_challenge"), subject: subject, wrongNonce: wrongNonce}
	f.mu.Unlock()
	callback, err := url.Parse(query.Get("redirect_uri"))
	if err != nil || callback.Host != "admin.example" || callback.Scheme != "https" {
		t.Fatal("exact registered callback", err)
	}
	callback.RawQuery = url.Values{"code": {code}, "state": {query.Get("state")}, "iss": {f.provider.URL}}.Encode()
	// Model the redirected provider round trip before Consume: its qualified
	// lower endpoint must pass the original start's upper endpoint. This is the
	// same finite navigation pacing as the existing current native wire gate.
	select {
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	case <-time.After(500 * time.Millisecond):
	}
	return callback.RequestURI()
}
func browserCookieValue(cookies []*http.Cookie, name string) string {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}

// Simulate exactly the configured HTTPS gateway hop on public bearer RPCs.
type authIngressRoundTripper struct{ next http.RoundTripper }

func (r authIngressRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	req := request.Clone(request.Context())
	req.Header.Set("X-Forwarded-Proto", "https")
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	req.Header.Set("X-Forwarded-Host", host)
	return r.next.RoundTrip(req)
}

type authWireRoundTripper struct {
	next    http.RoundTripper
	cookies []*http.Cookie
	csrf    string
}

func (r authWireRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	req := request.Clone(request.Context())
	req.Host = "admin.example"
	req.Header.Set("X-Forwarded-Host", "admin.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Origin", "https://admin.example")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Lantern-CSRF", r.csrf)
	for _, cookie := range r.cookies {
		req.AddCookie(cookie)
	}
	return r.next.RoundTrip(req)
}

func TestAuth_OIDCVerifiedEmailBrowserRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	var cookies []*http.Cookie
	for _, tc := range []struct {
		name     string
		email    any
		verified any
		want     string
	}{
		{"verified", "first@example.test", true, "first@example.test"},
		{"changed", "changed@example.test", true, "changed@example.test"},
		{"unverified", "unverified@example.test", false, ""},
		{"malformed", "<script>@example.test", true, ""},
		{"wrong verified type", "user@example.test", "true", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := f.browserLoginStart(t, cookies)
			path := f.browserCallbackPath(t, start, "admin", false)
			callback, _ := url.Parse(path)
			f.mu.Lock()
			code := f.codes[callback.Query().Get("code")]
			code.email, code.emailVerified = tc.email, tc.verified
			f.codes[callback.Query().Get("code")] = code
			f.mu.Unlock()
			response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, path, append(start.Cookies(), cookies...), ""))
			if response.StatusCode != http.StatusSeeOther {
				t.Fatal("optional display claims blocked valid identity", response.StatusCode)
			}
			cookies = nil
			for _, cookie := range response.Cookies() {
				if cookie.Name == "__Host-lantern-session" || cookie.Name == "__Host-lantern-csrf" {
					cookies = append(cookies, cookie)
				}
			}
			bootstrap := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, ""))
			raw, err := io.ReadAll(bootstrap.Body)
			var session pb.BrowserSession
			if err != nil || bootstrap.StatusCode != http.StatusOK || protojson.Unmarshal(raw, &session) != nil || session.Principal == nil || session.Principal.GetVerifiedEmail() != tc.want || session.Principal.Identity.Subject != "admin" {
				t.Fatal("current self metadata missing or identity changed", err)
			}
			current, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(f.token(t, "admin", nil), &pb.GetCurrentPrincipalRequest{}))
			if err != nil || current.Msg.GetVerifiedEmail() != tc.want {
				t.Fatal("verified email did not survive independent current request", err)
			}
			users, err := f.client.ListUsers(t.Context(), securityWireRequest(f.token(t, "admin", nil), &pb.ListUsersRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, user := range users.Msg.Users {
				if user.Identity.Subject == "admin" {
					found = user.GetVerifiedEmail() == tc.want
				}
			}
			if !found {
				t.Fatal("authorized User view lost refreshed display metadata")
			}
		})
	}
	// A matching verified email cannot enroll or link an unknown identity.
	start := f.browserLoginStart(t, nil)
	path := f.browserCallbackPath(t, start, "unknown-same-email", false)
	callback, _ := url.Parse(path)
	f.mu.Lock()
	code := f.codes[callback.Query().Get("code")]
	code.email, code.emailVerified = "changed@example.test", true
	f.codes[callback.Query().Get("code")] = code
	f.mu.Unlock()
	if response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, path, start.Cookies(), "")); response.StatusCode != http.StatusUnauthorized {
		t.Fatal("email linked an unknown identity", response.StatusCode)
	}
	if _, err := f.client.ListUsers(t.Context(), securityWireRequest(f.token(t, "unknown-same-email", nil), &pb.ListUsersRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("unregistered identity enumerated protected email metadata", err)
	}
}

func TestAuth_OIDCBrowserEnrollmentRealConnect(t *testing.T) {
	f := newAuthorityWireFixtureSeeded(t, func(config *oidcFixtureBootstrap, issuer string) {
		config.Roles = json.RawMessage(`[{"id":"personal_user","name":"Personal user","rules":[{"id":"read","permission":"read","resource":"data","principal_uid_prefix":{"literal_before":"users:","literal_after":":"}},{"id":"write","permission":"write","resource":"data","principal_uid_prefix":{"literal_before":"users:","literal_after":":"}}]}]`)
		policy, err := json.Marshal(map[string]any{"version": 2, "enabled": true, "role_id": "personal_user", "profiles": []map[string]string{{"issuer": issuer, "kind": "browser", "client_profile_id": "browser"}}})
		if err != nil {
			t.Fatal(err)
		}
		config.RegistrationPolicy = policy
	}, false, false)
	login := func(subject string) (*pb.BrowserSession, string) {
		t.Helper()
		start := f.browserLoginStart(t, nil)
		callback := f.browserCallbackPath(t, start, subject, false)
		response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, callback, start.Cookies(), ""))
		if response.StatusCode != http.StatusSeeOther {
			t.Fatal("browser first login did not create a session after durable enrollment", response.StatusCode)
		}
		bootstrap := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", response.Cookies(), ""))
		raw, err := io.ReadAll(bootstrap.Body)
		var session pb.BrowserSession
		if err != nil || bootstrap.StatusCode != http.StatusOK || protojson.Unmarshal(raw, &session) != nil || session.Principal == nil || session.Principal.Identity.Subject != subject || len(session.Principal.GetUserId()) != 32 {
			t.Fatal("browser enrollment omitted stable self UID", err)
		}
		return &session, callback
	}
	alice, callback := login("browser-alice")
	aliceToken := f.token(t, "browser-alice", nil)
	uid := alice.Principal.GetUserId()
	prefix := "users:" + uid + ":"
	if _, err := f.data.PutVertices(t.Context(), securityWireRequest(aliceToken, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: prefix + "profile", Value: &pb.Vertex_String_{String_: "Alice"}}}})); err != nil {
		t.Fatal("personal_user did not grant personal writes", err)
	}
	if _, err := f.data.GetVertex(t.Context(), securityWireRequest(aliceToken, &pb.GetVertexRequest{Key: "users:other:profile"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("new registration accessed another personal area", err)
	}
	if _, err := f.client.ListUsers(t.Context(), securityWireRequest(aliceToken, &pb.ListUsersRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("new registration gained management permission", err)
	}
	if replay := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, callback, nil, "")); replay.StatusCode != http.StatusUnauthorized {
		t.Fatal("consumed Code transaction replay accepted", replay.StatusCode)
	}
	repeated, _ := login("browser-alice")
	if repeated.Principal.GetUserId() != uid {
		t.Fatal("repeat browser login changed stable UID")
	}
	admin := f.token(t, "admin", nil)
	// Drop the complete callback output, including cookies. A fresh Code
	// transaction must observe the one durable Principal rather than register
	// another UID or recover a raw credential from the lost output.
	lostStart := f.browserLoginStart(t, nil)
	lostCallback := f.browserCallbackPath(t, lostStart, "browser-lost-output", false)
	lost := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, lostCallback, lostStart.Cookies(), ""))
	if lost.StatusCode != http.StatusSeeOther {
		t.Fatal("lost-output fixture callback did not finish", lost.StatusCode)
	}
	_, _ = io.Copy(io.Discard, lost.Body)
	_ = lost.Body.Close()
	users, err := f.client.ListUsers(t.Context(), securityWireRequest(admin, &pb.ListUsersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var lostUID string
	for _, user := range users.Msg.Users {
		if user.Identity.Subject == "browser-lost-output" {
			lostUID = user.GetUserId()
		}
	}
	recovered, _ := login("browser-lost-output")
	if lostUID == "" || recovered.Principal.GetUserId() != lostUID {
		t.Fatal("fresh login after callback-output loss changed installed UID")
	}
	identity := alice.Principal.Identity
	_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "personal_user"}}},
		{Operation: &pb.SecurityChange_PutRegistrationPolicy{PutRegistrationPolicy: &pb.SecurityRegistrationPolicy{Version: 2, RoleId: "personal_user"}}},
	})
	if err != nil {
		t.Fatal("close registration and withdraw first assignment", err)
	}
	known, _ := login("browser-alice")
	if known.Principal.GetUserId() != uid {
		t.Fatal("registration OFF prevented existing identity login")
	}
	if _, err := f.data.GetVertex(t.Context(), securityWireRequest(aliceToken, &pb.GetVertexRequest{Key: prefix + "profile"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("repeat login repaired withdrawn assignment", err)
	}
	start := f.browserLoginStart(t, nil)
	unknown := f.browserCallbackPath(t, start, "browser-off-unknown", false)
	if response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, unknown, start.Cookies(), "")); response.StatusCode != http.StatusUnauthorized {
		t.Fatal("registration OFF enrolled unknown browser identity", response.StatusCode)
	}
	if _, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(f.token(t, "browser-off-unknown", nil), &pb.GetCurrentPrincipalRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("refused browser enrollment left an active partial identity", err)
	}
}

func TestAuth_OIDCBrowserSessionRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	start := f.browserLoginStart(t, nil)
	callback := f.browserCallbackPath(t, start, "admin", false)
	response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, callback, start.Cookies(), ""))
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/security/roles" {
		t.Fatal("validated login callback", response.StatusCode)
	}
	cookies := make([]*http.Cookie, 0, 2)
	for _, cookie := range response.Cookies() {
		if cookie.Name == "__Host-lantern-session" || cookie.Name == "__Host-lantern-csrf" {
			if !cookie.Secure || !cookie.HttpOnly || cookie.Domain != "" || cookie.Path != "/" || cookie.SameSite != http.SameSiteStrictMode {
				t.Fatal("opaque session flags")
			}
			cookies = append(cookies, cookie)
		}
	}
	if len(cookies) != 2 {
		t.Fatal("session material missing")
	}
	csrf := browserCookieValue(cookies, "__Host-lantern-csrf")
	bootstrap := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, ""))
	raw, err := io.ReadAll(bootstrap.Body)
	if err != nil {
		t.Fatal(err)
	}
	var session pb.BrowserSession
	if bootstrap.StatusCode != http.StatusOK || protojson.Unmarshal(raw, &session) != nil || session.Mode != pb.AuthMode_AUTH_MODE_OIDC || session.Principal.Identity.Subject != "admin" || session.Principal.CsrfToken != csrf || bytes.Contains(raw, []byte("provider-private-access-token")) || bytes.Contains(raw, []byte(browserCookieValue(cookies, "__Host-lantern-session"))) {
		t.Fatal("session bootstrap leaked credentials or lost proof")
	}
	client := graphv1connect.NewLanternSecurityServiceClient(&http.Client{Transport: authWireRoundTripper{next: http.DefaultTransport, cookies: cookies, csrf: csrf}}, f.server.URL+"/browser")
	roles, err := client.ListRoles(t.Context(), connect.NewRequest(&pb.ListRolesRequest{}))
	if err != nil || len(roles.Msg.Roles) != 1 || roles.Msg.Roles[0].Id != "security_admin" || !roles.Msg.Roles[0].EnvOwned {
		t.Fatal("session-authenticated Connect", err)
	}
	_, err = client.PrepareSecurityChanges(t.Context(), connect.NewRequest(&pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: roles.Msg.Version.CurrentProfile, ExpectedCut: roles.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: roles.Msg.Roles[0]}}}}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal("read-only environment Role metadata accepted as a write", err)
	}
	logoutRequest := func(cookies []*http.Cookie, csrf string, message *pb.CurrentLogoutRequest) *http.Request {
		t.Helper()
		raw, err := protojson.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		req := f.browserRequest(t, http.MethodPost, "/auth/logout", cookies, csrf)
		req.Header.Set("Content-Type", "application/json")
		req.Body = io.NopCloser(bytes.NewReader(raw))
		req.ContentLength = int64(len(raw))
		return req
	}

	publicRequest := connect.NewRequest(&pb.GetCurrentPrincipalRequest{})
	for _, cookie := range cookies {
		publicRequest.Header().Add("Cookie", cookie.Name+"="+cookie.Value)
	}
	if _, err := f.client.GetCurrentPrincipal(t.Context(), publicRequest); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("public bearer accepted browser cookies", err)
	}
	for name, mutate := range map[string]func(*http.Request){
		"missing csrf":      func(r *http.Request) { r.Header.Del("X-Lantern-CSRF") },
		"foreign origin":    func(r *http.Request) { r.Header.Set("Origin", "https://attacker.example") },
		"wrong host":        func(r *http.Request) { r.Host = "attacker.example" },
		"unqualified proxy": func(r *http.Request) { r.Header.Del("X-Forwarded-Proto") },
	} {
		t.Run(name, func(t *testing.T) {
			req := logoutRequest(cookies, csrf, &pb.CurrentLogoutRequest{Profile: session.CurrentProfile, PrepareOnly: true})
			mutate(req)
			if response := wireBrowserDo(t, req); response.StatusCode == http.StatusOK {
				t.Fatal("untrusted logout accepted")
			}
		})
	}
	if replay := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, callback, start.Cookies(), "")); replay.StatusCode != http.StatusUnauthorized {
		t.Fatal("login state replay", replay.StatusCode)
	}
	replacement := f.browserLoginStart(t, cookies)
	rotated := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, f.browserCallbackPath(t, replacement, "admin", false), append(replacement.Cookies(), cookies...), ""))
	if rotated.StatusCode != http.StatusSeeOther {
		t.Fatal("replacement login callback", rotated.StatusCode)
	}
	newCookies := make([]*http.Cookie, 0, 2)
	for _, cookie := range rotated.Cookies() {
		if cookie.Name == "__Host-lantern-session" || cookie.Name == "__Host-lantern-csrf" {
			newCookies = append(newCookies, cookie)
		}
	}
	if browserCookieValue(newCookies, "__Host-lantern-session") == browserCookieValue(cookies, "__Host-lantern-session") {
		t.Fatal("replacement login reused cookie")
	}
	if old := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", cookies, "")); old.StatusCode != http.StatusUnauthorized {
		t.Fatal("replaced cookie remains live")
	}
	preparedLogout := wireBrowserDo(t, logoutRequest(newCookies, browserCookieValue(newCookies, "__Host-lantern-csrf"), &pb.CurrentLogoutRequest{Profile: session.CurrentProfile, PrepareOnly: true}))
	var retained pb.SessionRevocation
	preparedBody, err := io.ReadAll(preparedLogout.Body)
	if err != nil || preparedLogout.StatusCode != http.StatusOK || protojson.Unmarshal(preparedBody, &retained) != nil || retained.CurrentReview == nil || retained.LocalCookieCleared {
		t.Fatal("logout prepare", preparedLogout.StatusCode, err)
	}
	logout := wireBrowserDo(t, logoutRequest(newCookies, browserCookieValue(newCookies, "__Host-lantern-csrf"), &pb.CurrentLogoutRequest{Profile: session.CurrentProfile, Review: retained.CurrentReview}))
	var revoked pb.SessionRevocation
	logoutBody, err := io.ReadAll(logout.Body)
	if err != nil || logout.StatusCode != http.StatusOK || protojson.Unmarshal(logoutBody, &revoked) != nil || !revoked.LocalCookieCleared {
		t.Fatal("logout local cookie clear", logout.StatusCode, err)
	}

	// Clearing a local cookie is not an original cluster result. Reconcile the
	// retained full ID through independently valid authentication for this actor.
	status, err := f.client.GetSecurityChangeStatus(t.Context(), securityWireRequest(f.token(t, "admin", nil), &pb.GetSecurityChangeStatusRequest{CurrentProfile: retained.CurrentReview.Profile, CurrentChangeId: retained.CurrentReview.ChangeId, CurrentIntentDigest: retained.CurrentReview.IntentDigest}))
	if err != nil || status.Msg.CurrentResult == nil || status.Msg.CurrentResult.Original == nil || status.Msg.CurrentResult.Original.Disposition != pb.CurrentSecurityDisposition_CURRENT_SECURITY_DISPOSITION_APPLIED || !proto.Equal(status.Msg.CurrentResult.ChangeId, retained.CurrentReview.ChangeId) || !bytes.Equal(status.Msg.CurrentResult.IntentDigest, retained.CurrentReview.IntentDigest) {
		t.Fatal("original logout reconciliation", err)
	}

	if after := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, "/auth/session", newCookies, "")); after.StatusCode != http.StatusUnauthorized {
		t.Fatal("revoked session admitted")
	}
	// Logout does not turn independently issued API tokens into browser tokens
	// or revoke identity implicitly; current account policy still governs them.
	if _, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(f.token(t, "admin", nil), &pb.GetCurrentPrincipalRequest{})); err != nil {
		t.Fatal("independent API token lost identity", err)
	}
}

func TestAuth_OIDCBrowserLoginFailuresRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	for name, subject := range map[string]string{"wrong nonce": "admin", "unknown subject": "unknown"} {
		t.Run(name, func(t *testing.T) {
			start := f.browserLoginStart(t, nil)
			path := f.browserCallbackPath(t, start, subject, name == "wrong nonce")
			response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, path, start.Cookies(), ""))
			if response.StatusCode != http.StatusUnauthorized || browserCookieValue(response.Cookies(), "__Host-lantern-session") != "" {
				t.Fatal("invalid login created a session", response.StatusCode)
			}
		})
	}
	for _, evidence := range []string{"future", "contradictory", "null"} {
		t.Run(evidence+" signed auth_time", func(t *testing.T) {
			start := f.browserLoginStart(t, nil)
			path := f.browserCallbackPath(t, start, "admin", false)
			callback, err := url.Parse(path)
			if err != nil {
				t.Fatal(err)
			}
			codeID := callback.Query().Get("code")
			f.mu.Lock()
			code := f.codes[codeID]
			code.authTime = evidence
			f.codes[codeID] = code
			f.mu.Unlock()
			response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, path, start.Cookies(), ""))
			if response.StatusCode != http.StatusUnauthorized || browserCookieValue(response.Cookies(), "__Host-lantern-session") != "" {
				t.Fatal("unproven recent authentication created a session", response.StatusCode)
			}
		})
	}
	query := url.Values{"issuer": {f.provider.URL}, "return": {"//attacker.example"}}
	if response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, "/auth/login?"+query.Encode(), nil, "")); response.StatusCode != http.StatusBadRequest {
		t.Fatal("open return redirect", response.StatusCode)
	}
	start := f.browserLoginStart(t, nil)
	path := f.browserCallbackPath(t, start, "admin", false)
	if response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, path, nil, "")); response.StatusCode != http.StatusUnauthorized {
		t.Fatal("unbound callback admitted")
	}

}

func TestAuth_OIDCExactDataAndLifecycleRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	rules := wireDataRules([]string{"users:1", "users:permanent", "users:rollback", "users:expired", "users:mixed", "users:a", "users:b"}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)
	identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "writer"}
	_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "writer", Rules: rules}}},
		{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "writer"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	writer := f.token(t, "writer", nil)
	put := func(key, value string, expiration time.Time) (*connect.Response[pb.PutVertexResponse], error) {
		vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
		if !expiration.IsZero() {
			vertex.Expiration = timestamppb.New(expiration)
		}
		return f.data.PutVertex(t.Context(), securityWireRequest(writer, &pb.PutVertexRequest{Vertex: vertex}))
	}
	if result, err := put("users:1", "original", time.Now().Add(time.Hour)); err != nil || result.Msg.Outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatal("write without Delete", err)
	}
	if _, err := put("users:1", "extension", time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal("write did not permit TTL extension", err)
	}
	if _, err := put("users:1", "shortening", time.Now().Add(time.Minute)); err != nil {
		t.Fatal("write must include TTL shortening", err)
	}
	got, err := f.data.GetVertex(t.Context(), securityWireRequest(writer, &pb.GetVertexRequest{Key: "users:1"}))
	if err != nil || got.Msg.Vertex.GetString_() != "shortening" {
		t.Fatal("authorized TTL shortening not applied", err)
	}
	if _, err := put("users:permanent", "keep", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := put("users:permanent", "finite", time.Now().Add(time.Hour)); err != nil {
		t.Fatal("write must permit reducing permanent lifetime", err)
	}
	if _, err := f.data.PutVertex(t.Context(), securityWireRequest(writer, &pb.PutVertexRequest{IfAbsent: true, Vertex: &pb.Vertex{Key: "users:permanent", Expiration: timestamppb.New(time.Now().Add(-time.Hour))}})); err != nil {
		t.Fatal("condition miss invented a delete effect", err)
	}
	before, _, _ := f.dataRuntime.MutationLogStats()
	_, err = f.data.PutVertices(t.Context(), securityWireRequest(writer, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "users:rollback", Value: &pb.Vertex_String_{String_: "safe"}, Expiration: timestamppb.New(time.Now().Add(time.Hour))},
		{Key: "users:expired", Expiration: timestamppb.New(time.Now().Add(-time.Hour))},
	}}))
	if err != nil {
		t.Fatal("write must permit mixed live/expired batch", err)
	}
	if _, live := f.graph.GetVertex("data:users:rollback"); !live {
		t.Fatal("authorized live batch member missing")
	}
	after, _, _ := f.dataRuntime.MutationLogStats()
	if after <= before {
		t.Fatal("authorized lifecycle batch omitted replication data")
	}
	for name, message := range map[string]*pb.GetVerticesRequest{
		"hidden existing": {Keys: []string{"users:1", "users:private:existing"}},
		"hidden missing":  {Keys: []string{"users:1", "users:private:missing"}},
		"outside":         {Keys: []string{"users:1", "other:1"}},
	} {
		t.Run(name, func(t *testing.T) {
			if response, err := f.data.GetVertices(t.Context(), securityWireRequest(writer, message)); connect.CodeOf(err) != connect.CodePermissionDenied || response != nil {
				t.Fatal("denied exact batch disclosed results", err)
			}
		})
	}
	_, err = f.data.PutVertices(t.Context(), securityWireRequest(writer, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "users:mixed"}, {Key: "other:denied"}}}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("mixed namespace batch admitted", err)
	}
	if _, live := f.graph.GetVertex("data:users:mixed"); live {
		t.Fatal("permission failure partially wrote")
	}
	if _, err := f.data.AddEdge(t.Context(), securityWireRequest(writer, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "users:a", Head: "users:b", Weight: 1}})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal("missing live endpoints admitted", err)
	}
	if _, err := f.data.PutVertices(t.Context(), securityWireRequest(writer, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "users:a"}, {Key: "users:b"}}})); err != nil {
		t.Fatal(err)
	}
	_, err = f.data.AddEdges(t.Context(), securityWireRequest(writer, &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "users:a", Head: "users:b", Weight: 2, Expiration: timestamppb.New(time.Now().Add(time.Hour))}}}))
	if err != nil {
		t.Fatal("authorized edge creation", err)
	}
	for _, key := range []string{"data:users:a", "data:users:b"} {
		if _, live := f.graph.GetVertex(key); !live {
			t.Fatal("explicitly created endpoint was lost")
		}
	}
	_, err = f.data.AddEdge(t.Context(), securityWireRequest(writer, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "users:a", Head: "other:b", Weight: 1}}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("cross-prefix Add admitted", err)
	}
	if _, live := f.graph.GetVertex("data:other:b"); live {
		t.Fatal("denied Add created endpoint")
	}
	_, err = f.data.PutEdge(t.Context(), securityWireRequest(writer, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "users:a", Head: "users:b", Weight: 9, Expiration: timestamppb.New(time.Now().Add(time.Minute))}}))
	if err != nil {
		t.Fatal("Head Write did not permit Edge TTL change", err)
	}
	edge, err := f.data.GetEdge(t.Context(), securityWireRequest(writer, &pb.GetEdgeRequest{Tail: "users:a", Head: "users:b"}))
	if err != nil || edge.Msg.Edge.Weight != 9 {
		t.Fatal("authorized Edge Put did not update the Edge", err)
	}
	if _, err := f.data.DeleteVertex(t.Context(), securityWireRequest(writer, &pb.DeleteVertexRequest{Key: "users:1"})); err != nil {
		t.Fatal("write must include Delete", err)
	}
	if _, err := f.data.GetServerStatus(t.Context(), securityWireRequest(writer, &pb.GetServerStatusRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("namespace writer received deployment totals", err)
	}
	if _, err := f.data.GetVertex(t.Context(), securityWireRequest(admin, &pb.GetVertexRequest{Key: "users:1"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("security admin inherited data", err)
	}
	if _, err := f.data.GetVertex(t.Context(), connect.NewRequest(&pb.GetVertexRequest{Key: "users:1"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal("anonymous data", err)
	}
}

func TestAuth_OIDCScopedCollectionsRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t)
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "scoped"}
	rules := wireDataRules([]string{"users:1", "users:2", "users:z"}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)
	_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "scoped", Rules: rules}}},
		{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "scoped"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	token := f.token(t, "scoped", nil)
	for _, key := range []string{"users:1", "users:2", "users:private:1", "users:private:2", "users:z", "other:1"} {
		f.seedVertex(t, key, key)
	}
	f.seedEdges(t, []*pb.Edge{{Tail: "users:1", Head: "users:private:1", Weight: 100}, {Tail: "users:1", Head: "users:2", Weight: 2}, {Tail: "other:1", Head: "users:2", Weight: 3}, {Tail: "users:2", Head: "users:z", Weight: 4}})
	for _, order := range []pb.ScanOrder{pb.ScanOrder_SCAN_ORDER_ASC, pb.ScanOrder_SCAN_ORDER_DESC} {
		var cursor []byte
		var keys []string
		for {
			page, err := f.data.ScanVertices(t.Context(), securityWireRequest(token, &pb.ScanVerticesRequest{Prefix: "users:", Limit: 1, Order: order, Cursor: cursor}))
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range page.Msg.Vertices {
				keys = append(keys, v.Key)
			}
			cursor = page.Msg.NextCursor
			if len(cursor) == 0 {
				break
			}
		}
		want := []string{"users:1", "users:2", "users:z"}
		if order == pb.ScanOrder_SCAN_ORDER_DESC {
			want = []string{"users:z", "users:2", "users:1"}
		}
		if !reflect.DeepEqual(keys, want) {
			t.Fatalf("order %v: keys=%v want=%v", order, keys, want)
		}
	}
	keys, err := f.data.ScanVertexKeys(t.Context(), securityWireRequest(token, &pb.ScanVertexKeysRequest{Prefix: "users:", Limit: 10}))
	if err != nil || !reflect.DeepEqual(keys.Msg.Keys, []string{"users:1", "users:2", "users:z"}) {
		t.Fatal("keys exposed denied scope", err)
	}
	count, err := f.data.CountVerticesByPrefix(t.Context(), securityWireRequest(token, &pb.CountVerticesByPrefixRequest{Prefix: "users:"}))
	if err != nil || count.Msg.Count != 3 {
		t.Fatal("count included denied vertices", err)
	}
	for _, prefix := range []string{"other:", "users:private:"} {
		_, err := f.data.CountVerticesByPrefix(t.Context(), securityWireRequest(token, &pb.CountVerticesByPrefixRequest{Prefix: prefix}))
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("unauthorized scope was inspected", prefix, err)
		}
	}
	edgePage, err := f.data.ScanEdges(t.Context(), securityWireRequest(token, &pb.ScanEdgesRequest{TailPrefix: "users:", HeadPrefix: "users:", Limit: 1}))
	if err != nil || len(edgePage.Msg.Edges) != 1 || edgePage.Msg.Edges[0].Head != "users:2" || len(edgePage.Msg.NextCursor) == 0 {
		t.Fatal("hidden edge consumed page", err)
	}
	edgeDry, err := f.data.DeleteEdgesByPrefix(t.Context(), securityWireRequest(token, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "users:", HeadPrefix: "users:", Limit: 10, DryRun: true}))
	if err != nil || edgeDry.Msg.Deleted != 2 {
		t.Fatal("edge dry run included hidden endpoints", err)
	}
	edgeDelete, err := f.data.DeleteEdgesByPrefix(t.Context(), securityWireRequest(token, &pb.DeleteEdgesByPrefixRequest{TailPrefix: "users:", HeadPrefix: "users:", Limit: 10}))
	if err != nil || edgeDelete.Msg.Deleted != edgeDry.Msg.Deleted {
		t.Fatal("edge delete widened scope", err)
	}
	if _, _, found := f.graph.GetEdgeDetail("data:users:1", "data:users:private:1"); !found {
		t.Fatal("hidden edge was deleted")
	}
	dry, err := f.data.DeleteVerticesByPrefix(t.Context(), securityWireRequest(token, &pb.DeleteVerticesByPrefixRequest{Prefix: "users:", Limit: 2, DryRun: true}))
	if err != nil || dry.Msg.Deleted != 2 {
		t.Fatal("visible dry run", err)
	}
	deleted, err := f.data.DeleteVerticesByPrefix(t.Context(), securityWireRequest(token, &pb.DeleteVerticesByPrefixRequest{Prefix: "users:", Limit: 2}))
	if err != nil || deleted.Msg.Deleted != dry.Msg.Deleted {
		t.Fatal("prefix delete disagreed with dry run", err)
	}
	for _, key := range []string{"data:users:private:1", "data:users:private:2", "data:other:1", "data:users:z"} {
		if _, found := f.graph.GetVertex(key); !found {
			t.Fatal("delete widened authorized victim set", key)
		}
	}
	page, err := f.data.ScanVertices(t.Context(), securityWireRequest(token, &pb.ScanVerticesRequest{Prefix: "users:", Limit: 1}))
	if err != nil || len(page.Msg.Vertices) != 1 || len(page.Msg.NextCursor) != 0 {
		t.Fatal("hidden keys made a phantom next page", err)
	}
}

func TestAuth_OIDCSharedRankingConstrainedQueriesRealConnect(t *testing.T) {
	f := newOIDCControlWireFixture(t, service.TraversalLimits{WorkBudget: graphcache.PPRWorkBudget{MaxPushes: 10000, MaxTouchedEdges: 1000}})
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	rules := wireDataRules([]string{"users:search:", "users:seed", "users:a", "users:unreachable"}, pb.SecurityPermission_SECURITY_PERMISSION_READ)
	changes := []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "query", Rules: rules}}}}
	for _, subject := range []string{"query1", "query2"} {
		identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: subject}
		changes = append(changes, &pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}}, &pb.SecurityChange{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "query"}}})
	}
	_, err = f.applyChanges(t, t.Context(), admin, changes)
	if err != nil {
		t.Fatal(err)
	}
	token := f.token(t, "query1", nil)
	put := func(key, text string) {
		t.Helper()
		f.seedVertex(t, key, text)
	}
	put("users:search:a", "needle launch")
	put("users:search:b", "needle longer ordinary document")
	put("users:private:best", "needle needle needle needle launch")
	searchRequest := &pb.SearchVerticesRequest{Query: "needle", Limit: 1, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX}
	page, err := f.data.SearchVertices(t.Context(), securityWireRequest(token, searchRequest))
	if err != nil || len(page.Msg.Hits) != 1 || len(page.Msg.NextCursor) == 0 {
		t.Fatal("restricted search did not fill top-k", page, err)
	}
	expected, _, err := f.graph.SearchVerticesMatchContext(context.Background(), "needle", 10, "", search.MatchOptions{}, false, search.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	var wantKeys []string
	var wantScores []float64
	for _, hit := range expected {
		if !strings.Contains(hit.ID, "users:private:") {
			wantKeys = append(wantKeys, strings.TrimPrefix(hit.ID, "data:"))
			wantScores = append(wantScores, hit.Score)
		}
	}
	first := page.Msg.Hits[0]
	if first.Key != wantKeys[0] || first.Score != wantScores[0] || first.Vertex == nil || first.Vertex.Key != first.Key {
		t.Fatal("search did not use shared corpus statistics or hydrate admitted snapshot", first, wantKeys, wantScores)
	}
	stolen := protoCopySearchRequest(searchRequest, page.Msg.NextCursor)
	if _, err := f.data.SearchVertices(t.Context(), securityWireRequest(f.token(t, "query2", nil), stolen)); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal("same-Role user stole retained search cursor", err)
	}
	// A retained page remains its original snapshot under ordinary data churn.
	put("users:private:ordinary", "unrelated private ordinary corpus document")
	second, err := f.data.SearchVertices(t.Context(), securityWireRequest(token, stolen))
	if err != nil || len(second.Msg.Hits) != 1 || len(second.Msg.NextCursor) != 0 || second.Msg.Hits[0].Key != wantKeys[1] || second.Msg.Hits[0].Score != wantScores[1] {
		t.Fatal("scoped snapshot paging drifted or disclosed hidden hit", second, err)
	}
	fresh, err := f.data.SearchVertices(t.Context(), securityWireRequest(token, searchRequest))
	if err != nil || fresh.Msg.Hits[0].Score == first.Score {
		t.Fatal("private application data excluded from shared statistics", fresh, err)
	}
	count, err := f.data.CountVerticesByPrefix(t.Context(), securityWireRequest(token, &pb.CountVerticesByPrefixRequest{Prefix: "users:"}))
	if err != nil || count.Msg.Count != 2 {
		t.Fatal("shared N leaked into actual count", count, err)
	}
	if _, err := f.data.SearchVertices(t.Context(), securityWireRequest(token, &pb.SearchVerticesRequest{Query: "needle", Prefix: "users:private:"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("denied search prefix admitted", err)
	}
	f.seedEdges(t, []*pb.Edge{{Tail: "users:seed", Head: "users:a", Weight: 3}, {Tail: "users:a", Head: "users:seed", Weight: 1}, {Tail: "users:seed", Head: "users:private:bridge", Weight: 1000}, {Tail: "users:private:bridge", Head: "users:unreachable", Weight: 1000}, {Tail: "users:seed", Head: "users:blocked:a", Weight: 1000}, {Tail: "other:incoming", Head: "users:a", Weight: 100}})
	for _, weighting := range []pb.Weighting{pb.Weighting_WEIGHTING_RAW, pb.Weighting_WEIGHTING_TFIDF, pb.Weighting_WEIGHTING_BM25} {
		request := &pb.IlluminateRequest{Seed: "users:seed", Weighting: weighting, Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 3, FanOut: 1}}}
		result, err := f.data.Illuminate(t.Context(), securityWireRequest(token, request))
		if err != nil {
			t.Fatal(err)
		}
		for _, vertex := range result.Msg.Graph.Vertices {
			if vertex.Key != "users:seed" && vertex.Key != "users:a" {
				t.Fatal("hidden node/bridge traversed", vertex.Key)
			}
		}
		coreWeight := graphcache.WeightingRaw
		if weighting == pb.Weighting_WEIGHTING_TFIDF {
			coreWeight = graphcache.WeightingTFIDF
		}
		if weighting == pb.Weighting_WEIGHTING_BM25 {
			coreWeight = graphcache.WeightingBM25
		}
		base, _, err := f.graph.NeighborWithExpirationsContext(context.Background(), "data:users:seed", 1, 1, coreWeight, false, func(head string) bool { return head == "data:users:a" })
		if err != nil {
			t.Fatal(err)
		}
		for _, edge := range result.Msg.Graph.Edges {
			if edge.Tail == "users:seed" && (edge.Head != "users:a" || edge.Weight != base.Edges["data:users:seed"]["data:users:a"]) {
				t.Fatal("hidden edge disclosed or base weighting was permission-specific", edge)
			}
		}
		request.Params = &pb.IlluminateRequest_Ppr{Ppr: &pb.PprParams{TopN: 10, RestartProb: .2, Epsilon: 1e-4}}
		ppr, err := f.data.Illuminate(t.Context(), securityWireRequest(token, request))
		if err != nil {
			t.Fatal(err)
		}
		for _, vertex := range ppr.Msg.Graph.Vertices {
			if vertex.Key != "users:seed" && vertex.Key != "users:a" {
				t.Fatal("PPR crossed hidden path", vertex.Key)
			}
		}
		request.Params = &pb.IlluminateRequest_Community{Community: &pb.LocalCommunityParams{MaxSize: 10, RestartProb: .2, Epsilon: 1e-4}}
		community, err := f.data.Illuminate(t.Context(), securityWireRequest(token, request))
		if err != nil {
			t.Fatal(err)
		}
		for _, vertex := range community.Msg.Graph.Vertices {
			if vertex.Key != "users:seed" && vertex.Key != "users:a" {
				t.Fatal("community crossed hidden path", vertex.Key)
			}
		}
	}
	degree, err := f.data.TopVerticesByDegree(t.Context(), securityWireRequest(token, &pb.TopVerticesByDegreeRequest{Prefix: "users:seed", K: 1, Weighted: true}))
	if err != nil || len(degree.Msg.Entries) != 1 || degree.Msg.Entries[0].Degree != 1 || degree.Msg.Entries[0].WeightedDegree != 3 {
		t.Fatal("shared ranking statistics leaked into degree aggregate", degree, err)
	}
	if _, err := f.data.Illuminate(t.Context(), securityWireRequest(token, &pb.IlluminateRequest{Seed: "users:private:bridge", Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 1, FanOut: 1}}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("hidden seed bypassed authorization", err)
	}
	// Resource limits count actual scan work, but public errors do not expose
	// physical counters from denied adjacency rows.
	wide := make([]*pb.Edge, 1100)
	expiration := timestamppb.New(time.Now().Add(f.seedTTL))
	for i := range wide {
		wide[i] = &pb.Edge{Tail: "users:seed", Head: fmt.Sprintf("users:private:wide:%d", i), Weight: 1, Expiration: expiration}
	}
	f.seedEdges(t, wide)
	for _, community := range []bool{false, true} {
		request := &pb.IlluminateRequest{Seed: "users:seed", Weighting: pb.Weighting_WEIGHTING_BM25, Params: &pb.IlluminateRequest_Ppr{Ppr: &pb.PprParams{TopN: 10}}}
		if community {
			request.Params = &pb.IlluminateRequest_Community{Community: &pb.LocalCommunityParams{MaxSize: 10}}
		}
		_, err := f.data.Illuminate(t.Context(), securityWireRequest(token, request))
		var failure *connect.Error
		if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.As(err, &failure) || failure.Message() != graphcache.ErrPPRWorkBudgetExceeded.Error() {
			t.Fatal("denied adjacency escaped the budget or disclosed physical counters", community, err)
		}
	}
	// Policy edits invalidate protected result continuations even though
	// corpus ranking statistics are shared and have no policy cache.
	_, err = f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	rules = wireDataRules([]string{"users:seed", "users:a", "users:unreachable"}, pb.SecurityPermission_SECURITY_PERMISSION_READ)
	_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "query", Rules: rules}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.SearchVertices(t.Context(), securityWireRequest(token, protoCopySearchRequest(searchRequest, fresh.Msg.NextCursor))); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal("policy change retained search continuation", err)
	}
}

func protoCopySearchRequest(request *pb.SearchVerticesRequest, cursor []byte) *pb.SearchVerticesRequest {
	return &pb.SearchVerticesRequest{Query: request.Query, Prefix: request.Prefix, Limit: request.Limit, Options: request.Options, Projection: request.Projection, Cursor: cursor}
}

func TestAuth_OFFScopedCursorQualifiedClockOverConnect(t *testing.T) {
	var mu sync.Mutex
	now := time.Now().Truncate(time.Second)
	issued := now
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	setTime := func(value time.Time) { mu.Lock(); now = value; mu.Unlock() }
	cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
	data, err := service.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{9}, cache, mutationlog.Options{Capacity: 16}, "namespaced-v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	changes, err := service.NewChangeConnectHandler(data.Executor(), service.ChangeServiceOptions{Now: clock, CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1, Heartbeat: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	path, handler := graphv1connect.NewLanternChangeServiceHandler(changes)

	mux := http.NewServeMux()
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := graphv1connect.NewLanternChangeServiceClient(srv.Client(), srv.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bootstrap, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
	if err != nil || !bootstrap.Receive() {
		t.Fatal("bootstrap", err, bootstrap.Err())
	}
	cursor := bytes.Clone(bootstrap.Msg().Cursor)
	_ = bootstrap.Close()
	for _, skew := range []time.Duration{-time.Second, -2 * time.Second, -3 * time.Second, 10 * time.Minute} {
		setTime(issued.Add(skew))
		stream, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{Cursor: cursor, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
		if err != nil {
			t.Fatal(err)
		}
		if skew >= -2*time.Second && skew < 0 {
			if !stream.Receive() || len(stream.Msg().Invalidations) != 0 {
				t.Fatal("qualified resume", skew, stream.Err())
			}
		} else if stream.Receive() || connect.CodeOf(stream.Err()) != connect.CodeFailedPrecondition {
			t.Fatal("unqualified/expired cursor resumed", skew, stream.Err())
		}
		_ = stream.Close()
	}
}

func TestAuth_NodeSecurityFacadeRealConnect(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("Bun is required for the Node control-plane wire gate")
	}
	runtime, cleanup, err := provider.NewSecurityRuntime(t.Context(), provider.SecurityConfig{Mode: "off"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	mux := http.NewServeMux()
	mux.Handle(runtime.PublicControlHTTPHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	sdkEntry, err := filepath.Abs(filepath.Join(cwd, "../../sdks/node/src/web.ts"))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := json.Marshal(sdkEntry)
	if err != nil {
		t.Fatal(err)
	}
	script := `import {connectSecurityWeb, AuthMode, FailedPreconditionError} from ` + string(entry) + `;
const client = connectSecurityWeb(process.env.LANTERN_SECURITY_WIRE_URL);
const caps = await client.getAuthCapabilities();
if (caps.mode !== AuthMode.OFF || caps.protocolVersion !== 1 || !caps.ready) throw new Error("invalid OFF capabilities");
try { await client.listRoles(); throw new Error("OFF management admitted"); }
catch (error) { if (!(error instanceof FailedPreconditionError)) throw error; }
`
	file := filepath.Join(t.TempDir(), "control-wire.ts")
	if err := os.WriteFile(file, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bun, "run", file)
	cmd.Env = append(os.Environ(), "LANTERN_SECURITY_WIRE_URL="+srv.URL)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Node control wire: %v\n%s", err, output)
	}
}

// SDK facades exercise the production public authorization boundary, rather
// than the private per-origin replication protocol.
func newScopedSDKFixture(t *testing.T, extraRules ...*pb.SecurityRule) *oidcControlWireFixture {
	t.Helper()
	return newScopedSDKFixtureTransport(t, false, extraRules...)
}

func newScopedSDKFixtureTransport(t *testing.T, publicTLS bool, extraRules ...*pb.SecurityRule) *oidcControlWireFixture {
	t.Helper()
	f := newAuthorityWireFixture(t, nil, true, publicTLS)
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	rules := wireDataRules([]string{"orders:1", "orders:a", "orders:b", "orders:create:", "orders:probe-", "orders:tail", "orders:head"}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)
	rules = append(rules, &pb.SecurityRule{Id: "all-order-writes", Permission: pb.SecurityPermission_SECURITY_PERMISSION_WRITE, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "orders:"}})
	rules = append(rules, extraRules...)
	identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "sdk"}
	_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "sdk", Rules: rules}}},
		{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "sdk"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAuth_ChangesBoundedTerminationAndCursorResumeHTTP2(t *testing.T) {
	verify := func(t *testing.T, changes graphv1connect.LanternChangeServiceClient, token, refreshed string, maxDuration time.Duration, current bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), maxDuration+5*time.Second)
		defer cancel()
		started := time.Now()
		stream, err := changes.WatchChanges(ctx, securityWireRequest(token, &pb.WatchChangesRequest{Prefix: "orders:", Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		var cursor []byte
		for stream.Receive() {
			frame := stream.Msg()
			if len(frame.Cursor) > 0 {
				cursor = bytes.Clone(frame.Cursor)
			}
		}
		if len(cursor) == 0 || time.Since(started) > maxDuration+time.Second {
			t.Fatal("bounded HTTP/2 stream lost proven progress or exceeded its bound", stream.Err())
		}
		if current {
			// A protected terminal status cannot borrow expired credentials.
			// Require the exact final-Write HTTP/2 refusal, not arbitrary errors.
			var reset http2.StreamError
			if !errors.As(stream.Err(), &reset) || reset.Code != http2.ErrCodeInternal {
				t.Fatal("expired current output was not refused", stream.Err())
			}
		} else if connect.CodeOf(stream.Err()) != connect.CodeDeadlineExceeded {
			t.Fatal("OFF stream lost its terminal deadline status", stream.Err())
		}
		resume, err := changes.WatchChanges(ctx, securityWireRequest(refreshed, &pb.WatchChangesRequest{Prefix: "orders:", Cursor: cursor, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resume.Close() }()
		if current {
			if resume.Receive() || connect.CodeOf(resume.Err()) != connect.CodeFailedPrecondition {
				t.Fatal("replacement credential reused the original evidence-bound cursor", resume.Err())
			}
			fresh, err := changes.WatchChanges(ctx, securityWireRequest(refreshed, &pb.WatchChangesRequest{Prefix: "orders:", Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = fresh.Close() }()
			if !fresh.Receive() || !fresh.Msg().Bootstrap || len(fresh.Msg().Cursor) == 0 {
				t.Fatal("replacement credential could not rebootstrap", fresh.Err())
			}
			return
		}
		if !resume.Receive() || resume.Msg().Bootstrap || len(resume.Msg().Cursor) == 0 {
			t.Fatal("same-endpoint opaque cursor could not resume", resume.Err())
		}
	}
	t.Run("short OIDC admission", func(t *testing.T) {
		f := newScopedSDKFixture(t)
		changes := graphv1connect.NewLanternChangeServiceClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}, f.server.URL, connect.WithGRPC())
		short := f.token(t, "sdk", func(claims map[string]any) { claims["exp"] = f.clock().Add(2 * time.Second).Unix() })
		verify(t, changes, short, f.token(t, "sdk", nil), 2*time.Second, true)
	})
	t.Run("OFF existing admission bound", func(t *testing.T) {
		cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
		data, err := service.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{9}, cache, mutationlog.Options{Capacity: 16}, "namespaced-v1")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = data.Close() })
		runtime, cleanup, err := provider.NewSecurityRuntime(t.Context(), provider.SecurityConfig{Mode: "off"}, data)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		path, handler, err := runtime.PublicChangeHTTPHandler(data.Executor(), service.ChangeServiceOptions{CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1, Heartbeat: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.Handle(path, handler)
		srv := httptest.NewUnstartedServer(mux)
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		protocols.SetUnencryptedHTTP2(true)
		srv.Config.Protocols = protocols
		srv.Start()
		t.Cleanup(srv.Close)
		verify(t, graphv1connect.NewLanternChangeServiceClient(h2cClient(), srv.URL, connect.WithGRPC()), "", "", 28*time.Second, false)
	})
}

func TestAuth_OIDCGoScopedChangesFacadeRealConnect(t *testing.T) {
	f := newScopedSDKFixture(t)
	sdk, err := client.NewLantern(f.server.URL, client.WithHTTPClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}), client.WithAuthToken(f.token(t, "sdk", nil)), client.WithDefaultTimeout(time.Nanosecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdk.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bootstrap := false
	for frame, err := range sdk.WatchChanges(ctx, client.WatchChangesOptions{Prefix: "orders:", Bootstrap: true}) {
		if err != nil {
			t.Fatal(err)
		}
		if frame.Bootstrap {
			bootstrap = true
			if len(frame.Cursor.Bytes()) == 0 || len(frame.Invalidations) != 0 {
				t.Fatal("bootstrap contract", frame)
			}
			if _, err := f.data.PutVertices(ctx, securityWireRequest(f.token(t, "sdk", nil), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "orders:private:1"}, {Key: "orders:1"}}})); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if len(frame.Invalidations) == 0 {
			continue
		}
		if !bootstrap || len(frame.Invalidations) != 1 || frame.Invalidations[0].Key != "orders:1" || frame.Invalidations[0].Vertex != nil {
			t.Fatal("scope disclosure", frame)
		}
		break
	}
	for frame, err := range sdk.WatchChanges(ctx, client.WatchChangesOptions{Prefix: "orders:", Bootstrap: true, Projection: client.ChangeValue}) {
		if err != nil || !frame.Bootstrap {
			t.Fatal("read did not include value projection", err)
		}
		break
	}
}

func TestAuth_PublicChangeRejectionPreservesRPCProtocol(t *testing.T) {
	f := newScopedSDKFixture(t)
	for _, protocol := range []struct {
		name    string
		options []connect.ClientOption
	}{{"connect", nil}, {"grpc", []connect.ClientOption{connect.WithGRPC()}}, {"grpc-web", []connect.ClientOption{connect.WithGRPCWeb()}}} {
		t.Run(protocol.name, func(t *testing.T) {
			raw := graphv1connect.NewLanternChangeServiceClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}, f.server.URL, protocol.options...)
			for _, test := range []struct {
				token string
				code  connect.Code
			}{
				{"wrong", connect.CodeUnauthenticated},
				{f.token(t, "admin", nil), connect.CodePermissionDenied},
			} {
				stream, err := raw.WatchChanges(t.Context(), securityWireRequest(test.token, &pb.WatchChangesRequest{Prefix: "orders:", Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
				if err == nil {
					if stream.Receive() {
						t.Fatal("rejected principal received a frame")
					}
					err = stream.Err()
					_ = stream.Close()
				}
				if connect.CodeOf(err) != test.code {
					t.Fatal("RPC rejection status lost", test.code, err)
				}
			}
			accepted, err := raw.WatchChanges(t.Context(), securityWireRequest(f.token(t, "sdk", nil), &pb.WatchChangesRequest{Prefix: "orders:", Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = accepted.Close() }()
			if !accepted.Receive() || !accepted.Msg().Bootstrap || len(accepted.Msg().Cursor) == 0 {
				t.Fatal("authorized stream rejected", accepted.Err())
			}
		})
	}
}

func TestAuth_OIDCNodeScopedChangesFacadeRealConnect(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("Bun is required for the Node public CDC wire gate")
	}
	f := newScopedSDKFixture(t)
	entry, err := filepath.Abs("../../sdks/node/src/web.ts")
	if err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(entry)
	script := `import { connectWeb, LanternError, BatchError, mintReceiptOperationContext, mutationReply } from ` + string(quoted) + `;
const gatewayFetch = (input, init) => {
 const headers=new Headers(init?.headers); headers.set("X-Forwarded-Proto","https"); headers.set("X-Forwarded-Host",new URL(typeof input==="string" ? input : input.url).host);
 return fetch(input,{...init,headers});
};
const sdk=connectWeb(process.env.LANTERN_SDK_URL,{token:process.env.LANTERN_SDK_CREDENTIAL,transportOptions:{fetch:gatewayFetch}});
const cancellation=new AbortController();
let bootstrapped=false, visible=false;
try {
 for await (const frame of sdk.watchChanges({prefix:"orders:",bootstrap:true},cancellation.signal)) {
  if(frame.bootstrap) {
   if(!frame.cursor || frame.invalidations.length) throw new Error("invalid bootstrap"); bootstrapped=true;
   const seeded=await mutationReply(()=>sdk.putVertices([{key:"orders:private:1",value:"hidden"},{key:"orders:1",value:"visible"}]));
   if(seeded.kind!=="acceptedUndisclosed") throw new Error("mixed write disclosed hidden effect"); continue;
  }
  if(!frame.invalidations.length) continue;
  if(!bootstrapped || frame.invalidations.length!==1 || frame.invalidations[0].key!=="orders:1" || frame.invalidations[0].current!==undefined) throw new Error("private data disclosed");
  visible=true; break;
 }
 if(!visible) throw new Error("visible event missing");
 await sdk.putVertices([{key:"orders:create:source:a",value:"source"},{key:"orders:create:target:b",value:"target"}]);
 const input={tail:"orders:create:source:a",head:"orders:create:target:b",weight:2};
 const created=await sdk.createEdges([input,{...input,weight:9},{...input,head:"orders:create:target:missing"},{...input,expiration:new Date(1)}]);
 if(JSON.stringify(created)!==JSON.stringify(["createdAndLive","edgeExists","endpointNotLive","expired"])) throw new Error("invalid Create outcomes");
 const capability=await sdk.getReceiptCapability(); if(!capability.enabled) throw new Error("Create receipts disabled");
 const context=mintReceiptOperationContext(capability,1);
 if(await sdk.createEdgeWithReceipt(input,context)!=="edgeExists") throw new Error("receipt collision changed existing Edge");
 const status=await sdk.getReceiptStatus(context.operationIds[0]);
 if(status.state!=="confirmed" || status.receipt.originalResult.kind!=="createEdge" || status.receipt.originalResult.outcome!=="edgeExists") throw new Error("original Create result missing");
 if(await sdk.createEdge({tail:input.head,head:input.tail,weight:1})!=="createdAndLive") throw new Error("whole-prefix Vertex grants did not derive reverse authority");
 try {await sdk.createEdge({tail:input.tail,head:"outside:denied",weight:1}); throw new Error("outside Head authorized");}
 catch(error) {const cause=error instanceof BatchError?error.cause:error; if(!(cause instanceof LanternError) || cause.cause?.code!==7) throw error;}

 for await(const frame of sdk.watchChanges({prefix:"orders:",projection:"value",bootstrap:true})) {
  if(!frame.bootstrap) throw new Error("read did not include value projection"); break;
 }
} finally { cancellation.abort(); sdk.close(); }
`
	file := filepath.Join(t.TempDir(), "scoped-wire.ts")
	if err := os.WriteFile(file, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bun, "run", file)
	cmd.Env = append(os.Environ(), "LANTERN_SDK_URL="+f.server.URL, "LANTERN_SDK_CREDENTIAL="+f.token(t, "sdk", nil))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Node public CDC wire: %v\n%s", err, output)
	}
}

// #1671: exercise the production OIDC/Connect path, Node SDK wrapping, and
// Admin adapters/handlers. Bootstrap management authority never implies data read.
func TestAuth_OIDCAdminVertexCountRealConnect(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("Bun is required for the Admin vertex-count wire gate")
	}
	f := newOIDCControlWireFixture(t)
	admin := f.token(t, "admin", nil)
	principal, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil || len(principal.Msg.Roles) != 1 || principal.Msg.Roles[0].Id != "security_admin" || len(principal.Msg.Roles[0].Rules) != 4 || principal.Msg.Roles[0].Rules[0].ResourceKind != pb.SecurityResource_SECURITY_RESOURCE_SECURITY {
		t.Fatal("bootstrap must have management authority without data grants", err)
	}
	f.seedVertex(t, "tenant:a", "visible")
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	module := func(path string) string {
		quoted, err := json.Marshal(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(quoted)
	}
	script := `import { connectWeb, LanternError } from ` + module("admin/node_modules/lantern-sdk/dist/web.js") + `;
import { LanternApiError } from ` + module("admin/app/lib/client/infrastructure/api/error.ts") + `;
import { countVerticesByPrefix } from ` + module("admin/app/lib/client/infrastructure/api/count-vertices-by-prefix.ts") + `;
import { fetchCount, fetchPage } from ` + module("admin/app/lib/client/usecase/browse-vertices/handlers.ts") + `;
import { browseVerticesReducer } from ` + module("admin/app/lib/client/usecase/browse-vertices/reducer.ts") + `;
import { INITIAL_BROWSE_VERTICES_STATE } from ` + module("admin/app/lib/client/usecase/browse-vertices/state.ts") + `;
const gatewayFetch = (input, init) => {
 const headers = new Headers(init?.headers);
 headers.set("X-Forwarded-Proto", "https");
 headers.set("X-Forwarded-Host", new URL(typeof input === "string" ? input : input.url).host);
 return fetch(input, {...init, headers});
};
const client = connectWeb(process.env.LANTERN_SDK_URL, {token: process.env.LANTERN_SDK_CREDENTIAL, transportOptions: {fetch: gatewayFetch}});
const require = (condition, message) => { if (!condition) throw new Error(message); };
let state = INITIAL_BROWSE_VERTICES_STATE;
const dispatch = action => { state = browseVerticesReducer(state, action); };
const input = {client, prefix: "tenant:", epoch: 0, requestId: 1};
try {
 if (process.env.LANTERN_ADMIN_WIRE_PHASE === "denied") {
  let denied = false;
  try { await client.countVerticesByPrefix("tenant:"); }
  catch (error) {
   require(error instanceof LanternError && error.cause?.code === 7, "SDK did not preserve real PermissionDenied cause");
   const adapted = LanternApiError.fromUnknown("CountVerticesByPrefix", error);
   require(adapted instanceof LanternApiError && adapted.code === "permission_denied", "Admin lost structured denial");
   denied = true;
  }
  require(denied, "bootstrap unexpectedly received data count");
 }
 await fetchPage({...input, cursor: "", pageSize: 50}, dispatch);
 await fetchCount(input, dispatch);
 if (process.env.LANTERN_ADMIN_WIRE_PHASE === "denied") {
  require(state.status === "error" && state.error?.kind === "denied" && state.count.status === "denied", "Admin did not retain independent scan/count denial");
  require(state.pages.length === 0 && !("count" in state.count), "denial fabricated data or zero");
 } else {
  require(state.status === "ready" && state.error === null && state.pages[0]?.vertices[0]?.key === "tenant:a", "explicit read Role did not authorize scan");
  require(state.count.status === "success" && state.count.count === 1, "explicit read Role did not authorize count");
  require(await countVerticesByPrefix(client, "tenant:empty:") === 0, "successful empty count lost zero");
  let denied = false;
  try { await countVerticesByPrefix(client, "outside:"); }
  catch (error) { denied = error instanceof LanternApiError && error.code === "permission_denied"; }
  require(denied, "scoped Role accidentally authorized an outside prefix");
 }
 console.log("Admin vertex count " + process.env.LANTERN_ADMIN_WIRE_PHASE + ": PASS");
} finally { client.close(); }
`
	file := filepath.Join(t.TempDir(), "admin-vertex-count-wire.ts")
	if err := os.WriteFile(file, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(phase string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bun, "run", file)
		cmd.Dir = filepath.Join(root, "admin")
		cmd.Env = append(os.Environ(), "LANTERN_SDK_URL="+f.server.URL, "LANTERN_SDK_CREDENTIAL="+f.token(t, "admin", nil), "LANTERN_ADMIN_WIRE_PHASE="+phase)
		if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "Admin vertex count "+phase+": PASS") {
			t.Fatalf("Admin OIDC vertex-count wire (%s): %v\n%s", phase, err, output)
		} else {
			t.Log(strings.TrimSpace(string(output)))
		}
	}
	run("denied")
	role := &pb.SecurityRole{Id: "data_reader", Rules: []*pb.SecurityRule{{Id: "read", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "tenant:"}}}}
	_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{
		{Operation: &pb.SecurityChange_PutRole{PutRole: role}},
		{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: principal.Msg.Identity, RoleId: role.Id}}},
	})
	if err != nil {
		t.Fatal("explicit data Role assignment", err)
	}
	run("authorized")
}

// #1606: the Admin retains a possibly sent Add across reload and reconciles
// only its original receipt. Dropped responses follow successful production
// Connect handling; current Edge values and later refusals cannot prove it.
func TestAuth_OIDCAdminScopeAndAddRecoveryRealConnect(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("Bun is required for the Admin Add recovery wire gate")
	}
	for _, phase := range []string{"receipt", "opt-out"} {
		t.Run(phase, func(t *testing.T) {
			f := newOIDCControlWireFixtureOptions(t, nil, true)
			admin := f.token(t, "admin", nil)
			current, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			role := &pb.SecurityRole{Id: "admin_data", Rules: wireDataRules([]string{"audit:", "orders:tail", "orders:head"}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)}

			_, err = f.applyChanges(t, t.Context(), admin, []*pb.SecurityChange{
				{Operation: &pb.SecurityChange_PutRole{PutRole: role}},
				{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: current.Msg.Identity, RoleId: role.Id}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			capability, capErr := f.data.GetReceiptCapability(t.Context(), securityWireRequest(admin, &pb.GetReceiptCapabilityRequest{}))
			if capErr != nil || !capability.Msg.Enabled {
				t.Fatal("data read receipt capability", capErr)
			}

			for _, key := range []string{"orders:tail", "orders:head", "orders:private:hidden", "audit:read"} {
				f.seedVertex(t, key, "visible")
			}
			root, err := filepath.Abs("../..")
			if err != nil {
				t.Fatal(err)
			}
			module := func(path string) string { quoted, _ := json.Marshal(filepath.Join(root, path)); return string(quoted) }
			script := `import { connectWeb, connectSecurityWeb } from ` + module("admin/node_modules/lantern-sdk/dist/web.js") + `;
import { createAddRecoveryGateway } from ` + module("admin/app/lib/client/infrastructure/api/add-recovery.ts") + `;
import { AddRecoveryStore } from ` + module("admin/app/lib/client/usecase/add-recovery/add-recovery.ts") + `;
import { scopeOptions, receiptSuggestedForEdge } from ` + module("admin/app/lib/client/usecase/data-scope/scope-options.ts") + `;
const check = (value, message) => { if (!value) throw new Error(message); };
let adds=0, statuses=0, capabilities=0, dropStatus=true;
const ids=[];
const gatewayFetch=async(input,init)=>{
 const request=new Request(input,init);
 request.headers.set("X-Forwarded-Proto","https"); request.headers.set("X-Forwarded-Host",new URL(request.url).host);
 const method=new URL(request.url).pathname.split("/").at(-1);
 if(method==="AddEdges") adds++;
 if(method==="GetReceiptCapability") capabilities++;
 if(method==="GetReceiptStatuses") { statuses++; ids.push((await request.clone().json()).operationIds[0]); }
 const response=await fetch(request);
 if((method==="AddEdges" && adds===1) || (method==="GetReceiptStatuses" && dropStatus)) {
  check(response.ok,"production response must succeed before loss"); await response.arrayBuffer(); throw new TypeError("response lost after application");
 }
 return response;
};
const client=connectWeb(process.env.LANTERN_SDK_URL,{token:process.env.LANTERN_SDK_CREDENTIAL,transportOptions:{fetch:gatewayFetch}});
let raw=null;
const storage={read:()=>raw,write:value=>{raw=value;},newID:()=>"original-add"};
try {
 const principal=await connectSecurityWeb(process.env.LANTERN_SDK_URL,{token:process.env.LANTERN_SDK_CREDENTIAL,transportOptions:{fetch:gatewayFetch}}).getCurrentPrincipal();
 const browse=scopeOptions(principal.roles,principal.identity?.userId);
 const query=scopeOptions(principal.roles,principal.identity?.userId);
 check(JSON.stringify(browse.map(o=>o.prefix))===JSON.stringify(["audit:","orders:head","orders:tail"]),"Server Role browse scopes lost");
 check(JSON.stringify(query)===JSON.stringify(browse),"read-backed query scope suggestions differ");
 const visible=await client.scanVertices("orders:"); check(!visible.vertices.some(v=>v.key.startsWith("orders:private:")),"outside scope leaked");
 const gateway=createAddRecoveryGateway(client,input=>process.env.LANTERN_ADMIN_ADD_WIRE_PHASE==="receipt" && receiptSuggestedForEdge(principal.roles,input.tail,input.head,principal.identity?.userId));
 const input={tail:"orders:tail",head:"orders:head",weight:7};
 let store=new AddRecoveryStore(storage);
 await store.add("actor",input,gateway).then(()=>{throw new Error("lost Add accepted as known");},()=>{});
 check(adds===1 && store.getSnapshot()[0].phase==="uncertain","original Add lost or replayed");
 if(process.env.LANTERN_ADMIN_ADD_WIRE_PHASE!=="receipt") {
  check(!store.getSnapshot()[0].receipt && capabilities===0,"ordinary Add unexpectedly required receipt authority");
  store=new AddRecoveryStore(storage); await store.check("original-add","actor",gateway);
  check(statuses===0 && store.getSnapshot()[0].phase==="uncertain" && adds===1,"legacy uncertainty became confirmation or resend");
  check((await client.getEdge(input.tail,input.head)).weight===7,"ordinary Add was not applied exactly once");
 } else {
 const original=store.getSnapshot()[0].receipt.operationIds[0];
 store=new AddRecoveryStore(storage);
 await store.check("original-add","actor",gateway);
 check(statuses===1 && store.getSnapshot()[0].phase==="uncertain","unavailable status cleared uncertainty");
 await store.add("actor",input,{...gateway,send:()=>{throw new Error("later refusal must not dispatch");}}).then(()=>{throw new Error("new Add admitted");},()=>{});
 check(adds===1 && store.getSnapshot()[0].receipt.operationIds[0]===original,"later attempt changed original");
 dropStatus=false;
 await store.check("original-add","actor",gateway);
 check(store.getSnapshot()[0].phase==="confirmed" && adds===1 && statuses===2 && ids.every(id=>id===ids[0]),"original receipt did not reconcile without resend");
 check((await client.getEdge(input.tail,input.head)).weight===7,"Add effect changed or replayed");
 const denied={...input,head:"outside:head"};
 await store.add("actor",denied,gateway).then(()=>{throw new Error("outside Add authorized");},()=>{});
 check(adds===2 && !store.pending("actor",denied.tail,denied.head),"first-dispatch refusal became retained ambiguity");
 }
 console.log("Admin scope/Add "+process.env.LANTERN_ADMIN_ADD_WIRE_PHASE+": PASS");
} finally { client.close(); }
`
			file := filepath.Join(t.TempDir(), "admin-scope-add-wire.ts")
			if err := os.WriteFile(file, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bun, "run", file)
			cmd.Dir = filepath.Join(root, "admin")
			cmd.Env = append(os.Environ(), "LANTERN_SDK_URL="+f.server.URL, "LANTERN_SDK_CREDENTIAL="+admin, "LANTERN_ADMIN_ADD_WIRE_PHASE="+phase)
			if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "Admin scope/Add "+phase+": PASS") {
				t.Fatalf("Admin scope/Add recovery wire: %v\n%s", err, output)
			} else {
				t.Log(strings.TrimSpace(string(output)))
			}
		})
	}
}

func runScopedLanguageWire(t *testing.T, language string) {
	t.Helper()
	binary, err := exec.LookPath(language)
	if err != nil {
		t.Skip(language + " is required for the public CDC wire gate")
	}
	f := newScopedSDKFixtureTransport(t, true)
	tlsServer, caFile := scopedSDKTLSServer(t, f)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	switch language {
	case "dart":
		cmd = exec.CommandContext(ctx, binary, "test", "integration_test/scoped_changes_test.dart")
		cmd.Dir = filepath.Join(root, "sdks/dart")
	case "cargo":
		cmd = exec.CommandContext(ctx, binary, "test", "--locked", "--lib", "scoped_changes::tests::real_public_scoped_wire", "--", "--ignored", "--exact")
		cmd.Dir = filepath.Join(root, "sdks/rust")
	default:
		t.Fatal("unknown SDK")
	}
	cmd.Env = append(os.Environ(), "LANTERN_SCOPED_WIRE_URL="+tlsServer.URL, "LANTERN_SCOPED_WIRE_CA="+caFile, "LANTERN_SCOPED_WIRE_CREDENTIAL="+f.token(t, "sdk", nil))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s public CDC wire: %v\n%s", language, err, output)
	}
	if language == "cargo" && !strings.Contains(string(output), "test scoped_changes::tests::real_public_scoped_wire ... ok") {
		t.Fatalf("Rust public CDC wire did not execute the selected test:\n%s", output)
	}
}
func TestAuth_OIDCDartScopedChangesFacadeRealConnect(t *testing.T) { runScopedLanguageWire(t, "dart") }
func TestAuth_OIDCRustScopedChangesFacadeRealConnect(t *testing.T) { runScopedLanguageWire(t, "cargo") }

func TestAuth_OFFPublicChangeLifecycleRealConnect(t *testing.T) {
	cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
	data, err := service.OpenGraphDatabase(t.Context(), filepath.Join(t.TempDir(), "data"), hlc.NodeID{9}, cache, mutationlog.Options{Capacity: 16}, "namespaced-v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	runtime, cleanup, err := provider.NewSecurityRuntime(t.Context(), provider.SecurityConfig{Mode: "off"}, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	registry := prometheus.NewRegistry()
	metrics := domainmetrics.New(registry, domainmetrics.Options{})
	configured := provider.NewChangeConfig(&provider.Config{Changes: provider.ChangeConfig{Enabled: true, Options: service.ChangeServiceOptions{CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1}}}, metrics)
	path, handler, err := runtime.PublicChangeHTTPHandler(data.Executor(), configured.Options)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := graphv1connect.NewLanternChangeServiceClient(server.Client(), server.URL)
	active := func() float64 {
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() == "lantern_changes_active_streams" {
				return family.Metric[0].GetGauge().GetValue()
			}
		}
		t.Fatal("public CDC gauge missing")
		return -1
	}
	rejected, err := client.WatchChanges(t.Context(), connect.NewRequest(&pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Cursor: []byte{1}}))
	if err == nil {
		for rejected.Receive() {
		}
		err = rejected.Err()
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || active() != 0 {
		t.Fatal("rejected cursor counted as active", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}))
	if err != nil || !stream.Receive() || !stream.Msg().Bootstrap || active() != 1 {
		t.Fatal("accepted stream not observed", err)
	}
	cancel()
	_ = stream.Close()
	deadline := time.Now().Add(time.Second)
	for active() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if active() != 0 {
		t.Fatal("canceled stream retained subscriber")
	}
}

type changeSendFailureInterceptor struct {
	connect.UnaryInterceptorFunc
}

func (changeSendFailureInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		switch conn.RequestHeader().Get("X-Test-Fail-Change-Frame") {
		case "first":
			conn = &changeSendFailureConn{StreamingHandlerConn: conn, failFrame: 1}
		case "final":
			conn = &changeSendFailureConn{StreamingHandlerConn: conn, failFrame: 2}
		}
		return next(ctx, conn)
	}
}

type changeSendFailureConn struct {
	connect.StreamingHandlerConn
	failFrame int
	seen      int
}

func (c *changeSendFailureConn) Send(msg any) error {
	frame, ok := msg.(*pb.WatchChangesResponse)
	if ok && len(frame.GetInvalidations()) != 0 {
		c.seen++
		if c.seen == c.failFrame {
			return connect.NewError(connect.CodeUnavailable, errors.New("test change sender unavailable"))
		}
	}
	return c.StreamingHandlerConn.Send(msg)
}

func TestAuth_ChangeMultiFrameSendFailureResumesFromReceivedCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
	data, err := service.OpenGraphDatabase(ctx, filepath.Join(t.TempDir(), "data"), hlc.NodeID{9}, cache, mutationlog.Options{Capacity: 16}, "namespaced-v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	runtime, cleanup, err := provider.NewSecurityRuntime(ctx, provider.SecurityConfig{Mode: "off"}, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	interceptor := changeSendFailureInterceptor{UnaryInterceptorFunc: func(next connect.UnaryFunc) connect.UnaryFunc { return next }}
	options := service.ChangeServiceOptions{
		CursorKeys: []service.ChangeCursorKey{{Version: 1, Key: [32]byte{7}}}, CurrentKeyVersion: 1,
	}
	path, handler, err := runtime.PublicChangeHTTPHandler(data.Executor(), options, connect.WithInterceptors(interceptor))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewUnstartedServer(mux)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	client := graphv1connect.NewLanternChangeServiceClient(h2cClient(), server.URL)

	projection := pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY
	bootstrap, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{Projection: projection, Bootstrap: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bootstrap.Close() }()
	if !bootstrap.Receive() || !bootstrap.Msg().GetBootstrap() || len(bootstrap.Msg().GetCursor()) == 0 {
		t.Fatal("missing bootstrap checkpoint", bootstrap.Err())
	}
	checkpoint := bytes.Clone(bootstrap.Msg().GetCursor())
	_ = bootstrap.Close()

	const firstFrameItems = 1024
	vertices := make([]*pb.Vertex, firstFrameItems+1)
	for i := range vertices {
		vertices[i] = &pb.Vertex{Key: fmt.Sprintf("data:orders:%04d", i)}
	}
	if _, err := data.Executor().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		position      string
		wantDelivered int
	}{
		{position: "first", wantDelivered: 0},
		{position: "final", wantDelivered: firstFrameItems},
	} {
		t.Run(test.position, func(t *testing.T) {
			req := connect.NewRequest(&pb.WatchChangesRequest{Projection: projection, Cursor: checkpoint})
			req.Header().Set("X-Test-Fail-Change-Frame", test.position)
			stream, err := client.WatchChanges(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			delivered := 0
			for stream.Receive() {
				frame := stream.Msg()
				if len(frame.GetInvalidations()) == 0 {
					continue
				}
				if len(frame.GetCursor()) != 0 {
					t.Fatal("partial mutation advanced the cursor")
				}
				delivered += len(frame.GetInvalidations())
			}
			if err := stream.Err(); connect.CodeOf(err) != connect.CodeUnavailable || delivered != test.wantDelivered {
				t.Fatalf("delivered %d of %d invalidations: %v", delivered, test.wantDelivered, err)
			}

			resumed, err := client.WatchChanges(ctx, connect.NewRequest(&pb.WatchChangesRequest{Projection: projection, Cursor: checkpoint}))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resumed.Close() }()
			seen := 0
			for resumed.Receive() {
				frame := resumed.Msg()
				if len(frame.GetInvalidations()) == 0 {
					continue
				}
				for _, item := range frame.GetInvalidations() {
					if key := item.GetVertexKey(); key != fmt.Sprintf("orders:%04d", seen) {
						t.Fatalf("resumed key %d = %q", seen, key)
					}
					seen++
				}
				switch seen {
				case firstFrameItems:
					if len(frame.GetCursor()) != 0 {
						t.Fatal("resumed intermediate frame carried progress")
					}
				case len(vertices):
					if len(frame.GetCursor()) == 0 || bytes.Equal(frame.GetCursor(), checkpoint) {
						t.Fatal("resumed final frame did not advance the cursor")
					}
					return
				default:
					t.Fatalf("unexpected frame boundary after %d invalidations", seen)
				}
			}
			t.Fatalf("resume ended after %d invalidations: %v", seen, resumed.Err())
		})
	}
}

func scopedSDKTLSServer(t *testing.T, f *oidcControlWireFixture) (*httptest.Server, string) {
	t.Helper()
	if f.publicCA == "" || !strings.HasPrefix(f.server.URL, "https://") {
		t.Fatal("SDK TLS must be selected before configuring the owned public output server")
	}
	return f.server, f.publicCA
}

func configureSDKServerTLS(t *testing.T, tlsServer *httptest.Server) string {
	t.Helper()
	caPrivate, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{Subject: pkix.Name{CommonName: "Lantern SDK conformance CA"}, SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caPrivate.PublicKey, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	leafPrivate, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{Subject: pkix.Name{CommonName: "Lantern SDK conformance listener"}, SerialNumber: big.NewInt(2), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafPrivate.PublicKey, caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafPrivate)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	tlsServer.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	caFile := filepath.Join(t.TempDir(), "public-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return caFile
}

func TestAuth_PublicChangesBenchmarkConsumerRealWire(t *testing.T) {
	f := newScopedSDKFixtureTransport(t, true)
	server, caFile := scopedSDKTLSServer(t, f)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "changeprobe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./testbed/bench/changeprobe")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("consumer build: %v %s", err, output)
	}
	for _, tc := range []struct {
		name, subject string
		success       bool
	}{{"authorized scope", "sdk", true}, {"missing CDC Role", "admin", false}} {
		t.Run(tc.name, func(t *testing.T) {
			report := filepath.Join(t.TempDir(), "consumer.json")
			command := exec.CommandContext(t.Context(), binary, "-endpoint", server.URL, "-ca-file", caFile, "-duration", "1s", "-out", report, "-request", `{"prefix":"orders:","projection":"CHANGE_PROJECTION_IDENTITY","bootstrap":true}`)
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "LANTERN_BENCH_AUTH_TOKEN=") {
					command.Env = append(command.Env, entry)
				}
			}
			command.Env = append(command.Env, "LANTERN_BENCH_AUTH_TOKEN="+f.token(t, tc.subject, nil))
			output, err := command.CombinedOutput()
			if (err == nil) != tc.success {
				t.Fatalf("consumer success=%v: %v %s", tc.success, err, output)
			}
			raw, readErr := os.ReadFile(report)
			var progress struct {
				CursorCommits   uint64 `json:"cursor_commits"`
				Frames          uint64 `json:"frames"`
				FailureCategory string `json:"failure_category"`
			}
			if !tc.success {
				if readErr != nil || json.Unmarshal(raw, &progress) != nil || progress.FailureCategory != "rpc_permission_denied" || progress.CursorCommits != 0 || progress.Frames != 0 {
					t.Fatal("rejected consumer did not record a bounded failure without authorized progress")
				}
				return
			}
			if readErr != nil || json.Unmarshal(raw, &progress) != nil || progress.FailureCategory != "" || progress.CursorCommits == 0 || progress.Frames == 0 {
				t.Fatal("consumer never established authorized public progress")
			}
		})
	}
}

func TestAuth_FlutterDataDemoRealConnect(t *testing.T) {
	flutter, err := exec.LookPath("flutter")
	if err != nil {
		t.Skip("Flutter is required for the maintained data demo gate")
	}
	f := newAuthorityWireFixture(t, nil, true, true)
	admin := f.token(t, "admin", nil)
	_, err = f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var changes []*pb.SecurityChange
	for _, subject := range []string{"demo", "query-denied", "data-denied"} {
		var rules []*pb.SecurityRule
		switch subject {
		case "demo":
			rules = wireDataRules([]string{"flutter-demo:"}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)
		case "query-denied":
			rules = wireDataRules([]string{"flutter-demo:"}, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)
		}

		identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: subject}
		changes = append(changes,
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: subject, Rules: rules}}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: subject}}})
	}
	if _, err := f.applyChanges(t, t.Context(), admin, changes); err != nil {
		t.Fatal(err)
	}
	server, ca := scopedSDKTLSServer(t, f)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, flutter, "test", "--no-pub", "test/data_demo_test.dart")
	cmd.Dir = filepath.Join(root, "sdks/dart/example")
	cmd.Env = append(os.Environ(), "LANTERN_DEMO_WIRE_URL="+server.URL, "LANTERN_DEMO_WIRE_CA="+ca)
	for _, subject := range []string{"demo", "query-denied", "data-denied"} {
		cmd.Env = append(cmd.Env, "LANTERN_DEMO_WIRE_"+subject+"="+f.token(t, subject, nil))
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Flutter data demo real Connect: %v\n%s", err, output)
	}
}

func TestAuth_DartOfflineScopedChangesRealConnect(t *testing.T) {
	flutter, err := exec.LookPath("flutter")
	if err != nil {
		t.Skip("Flutter is required for the offline public CDC composition gate")
	}
	f := newScopedSDKFixtureTransport(t, true, &pb.SecurityRule{
		Id: "app-query", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA,

		Resource: &pb.SecurityRule_Prefix{Prefix: "orders:create:app-"},
	}, &pb.SecurityRule{
		// The app replaces a previously unbounded Vertex with a finite TTL.
		// Write includes the lifecycle reduction.
		Id: "app-lifecycle", Permission: pb.SecurityPermission_SECURITY_PERMISSION_WRITE, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA,

		Resource: &pb.SecurityRule_Prefix{Prefix: "orders:create:app-"},
	})
	server, ca := scopedSDKTLSServer(t, f)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, flutter, "test", "--no-pub", "test/scoped_change_source_test.dart")
	cmd.Dir = filepath.Join(root, "sdks/dart/example")
	cmd.Env = append(os.Environ(), "LANTERN_SCOPED_WIRE_URL="+server.URL, "LANTERN_SCOPED_WIRE_CA="+ca, "LANTERN_SCOPED_WIRE_CREDENTIAL="+f.token(t, "sdk", nil), "LANTERN_SCOPED_WIRE_DENIED_CREDENTIAL="+f.token(t, "admin", nil))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("offline public scoped CDC wire: %v\n%s", err, output)
	}
}

func TestAuth_OIDCHeadManagedEdgesRealConnect(t *testing.T) {
	f := newOIDCControlWireFixtureOptions(t, nil, true, service.TraversalLimits{WorkBudget: graphcache.PPRWorkBudget{MaxPushes: 10000, MaxTouchedEdges: 10000}})
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	targetPrefixes := []string{"targets:1", "targets:2", "targets:new", "targets:later", "targets:missing"}
	readerRules := append(wireDataRules([]string{"users:"}, pb.SecurityPermission_SECURITY_PERMISSION_READ), wireDataRules(targetPrefixes, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)...)
	identityRules := append(wireDataRules([]string{"users:"}, pb.SecurityPermission_SECURITY_PERMISSION_READ), wireDataRules(targetPrefixes, pb.SecurityPermission_SECURITY_PERMISSION_READ)...)
	creatorRules := append(wireDataRules([]string{"users:1"}, pb.SecurityPermission_SECURITY_PERMISSION_READ), wireDataRules(targetPrefixes, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)...)
	// Rules from separate scopes need unique identities within each Role.
	for _, rules := range [][]*pb.SecurityRule{readerRules, identityRules, creatorRules} {
		for i, rule := range rules {
			rule.Id = fmt.Sprintf("grant-%d", i)
		}
	}
	writerRules := wireDataRules([]string{""}, pb.SecurityPermission_SECURITY_PERMISSION_READ, pb.SecurityPermission_SECURITY_PERMISSION_WRITE)

	changes := []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutEdgePolicy{PutEdgePolicy: &pb.SecurityEdgePolicy{Version: 1, Mode: pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_READ_WRITE}}}}
	for _, role := range []*pb.SecurityRole{{Id: "head_reader", Rules: readerRules}, {Id: "head_identity", Rules: identityRules}, {Id: "head_writer", Rules: writerRules}, {Id: "head_creator", Rules: creatorRules}} {
		identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: role.Id}
		changes = append(changes,
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: role}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: role.Id}}})
	}
	if _, err = f.applyChanges(t, t.Context(), admin, changes); err != nil {
		t.Fatal(err)
	}
	reader, writer, identity := f.token(t, "head_reader", nil), f.token(t, "head_writer", nil), f.token(t, "head_identity", nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stream, err := f.changes.WatchChanges(ctx, securityWireRequest(identity, &pb.WatchChangesRequest{Bootstrap: true, Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !stream.Receive() || !stream.Msg().Bootstrap || len(stream.Msg().Cursor) == 0 {
		t.Fatal("explicit CDC bootstrap denied", stream.Err())
	}
	if _, err := f.data.GetVertex(ctx, securityWireRequest(identity, &pb.GetVertexRequest{Key: "outside:hidden"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("CDC consumer inherited an outside-prefix read", err)
	}
	edges := []*pb.Edge{{Tail: "users:1", Head: "targets:1", Weight: 3}, {Tail: "users:1", Head: "targets:2", Weight: 2}, {Tail: "targets:1", Head: "users:1", Weight: 99}, {Tail: "users:1", Head: "users:2", Weight: 99}, {Tail: "users:1", Head: "targets:private:1", Weight: 99}, {Tail: "users:1", Head: "targets:secret:1", Weight: 99}, {Tail: "targets:1", Head: "outside:unreachable", Weight: 99}}
	var endpoints []*pb.Vertex
	endpointKeys := make(map[string]bool)
	for _, edge := range edges {
		for _, key := range []string{edge.Tail, edge.Head} {
			if !endpointKeys[key] {
				endpointKeys[key] = true
				endpoints = append(endpoints, &pb.Vertex{Key: key, Value: &pb.Vertex_Nil{Nil: true}})
			}
		}
	}
	if _, err := f.data.PutVertices(ctx, securityWireRequest(writer, &pb.PutVerticesRequest{Vertices: endpoints})); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.PutEdges(ctx, securityWireRequest(writer, &pb.PutEdgesRequest{Edges: edges})); err != nil {
		t.Fatal(err)
	}
	for stream.Receive() {
		frame := stream.Msg()
		if len(frame.Invalidations) == 0 {
			continue
		}
		if frame.Invalidations[0].GetEdgeKey() == nil {
			for _, item := range frame.Invalidations {
				key := item.GetVertexKey()
				if key != "users:1" && key != "users:2" && key != "targets:1" && key != "targets:2" || item.CurrentImage != nil {
					t.Fatal("explicit Vertex seed disclosed a denied identity or value", item)
				}
			}
			continue
		}
		if len(frame.Invalidations) != 4 || len(frame.Cursor) == 0 {
			t.Fatal("scoped CDC disclosed hidden batch items", frame)
		}
		for _, item := range frame.Invalidations {
			key := item.GetEdgeKey()
			if key == nil || key.Tail != "users:1" && key.Tail != "targets:1" || key.Head != "targets:1" && key.Head != "targets:2" && key.Head != "users:1" && key.Head != "users:2" || item.CurrentImage != nil {
				t.Fatal("CDC bypassed both endpoint visibility or disclosed a value", item)
			}
		}
		break
	}
	if stream.Err() != nil {
		t.Fatal(stream.Err())
	}
	var cursor []byte
	var got [][2]string
	for {
		page, err := f.data.ScanEdges(ctx, securityWireRequest(reader, &pb.ScanEdgesRequest{Limit: 1, Cursor: cursor}))
		if err != nil {
			t.Fatal(err)
		}
		for _, edge := range page.Msg.Edges {
			got = append(got, [2]string{edge.Tail, edge.Head})
		}
		cursor = append([]byte(nil), page.Msg.NextCursor...)
		if len(cursor) == 0 {
			break
		}
	}
	if !reflect.DeepEqual(got, [][2]string{{"targets:1", "users:1"}, {"users:1", "targets:1"}, {"users:1", "targets:2"}, {"users:1", "users:2"}}) {
		t.Fatal("Head scan/page did not preserve readable reverse Edges or hide denied endpoints", got)
	}
	for _, weighting := range []pb.Weighting{pb.Weighting_WEIGHTING_RAW, pb.Weighting_WEIGHTING_TFIDF, pb.Weighting_WEIGHTING_BM25} {
		for _, params := range []*pb.IlluminateRequest{
			{Params: &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{Step: 3, FanOut: 10}}},
			{Params: &pb.IlluminateRequest_Ppr{Ppr: &pb.PprParams{TopN: 10, RestartProb: .2, Epsilon: 1e-4}}},
			{Params: &pb.IlluminateRequest_Community{Community: &pb.LocalCommunityParams{MaxSize: 10, RestartProb: .2, Epsilon: 1e-4}}},
		} {
			params.Seed, params.Weighting = "users:1", weighting
			result, err := f.data.Illuminate(ctx, securityWireRequest(reader, params))
			if err != nil {
				t.Fatal(err)
			}
			for _, vertex := range result.Msg.Graph.Vertices {
				if vertex.Key != "users:1" && vertex.Key != "users:2" && vertex.Key != "targets:1" && vertex.Key != "targets:2" {
					t.Fatal("Head traversal crossed a hidden endpoint", vertex.Key)
				}
			}
			for _, edge := range result.Msg.Graph.Edges {
				if edge.Tail != "users:1" && edge.Tail != "targets:1" || edge.Head != "targets:1" && edge.Head != "targets:2" && edge.Head != "users:1" && edge.Head != "users:2" {
					t.Fatal("Head traversal disclosed an unauthorized Edge", edge)
				}
			}
		}
	}
	if _, err := f.data.PutEdge(ctx, securityWireRequest(writer, &pb.PutEdgeRequest{
		Edge: &pb.Edge{Tail: "targets:private:1", Head: "users:1", Weight: 99},
	})); err != nil {
		t.Fatal("seed hidden incoming Edge", err)
	}
	for _, want := range []struct {
		direction pb.TopVerticesByDegreeRequest_Direction
		count     uint64
		weight    float64
	}{
		{pb.TopVerticesByDegreeRequest_DIRECTION_OUT, 3, 104},
		{pb.TopVerticesByDegreeRequest_DIRECTION_IN, 1, 99},
		{pb.TopVerticesByDegreeRequest_DIRECTION_BOTH, 4, 203},
	} {
		degree, err := f.data.TopVerticesByDegree(ctx, securityWireRequest(reader, &pb.TopVerticesByDegreeRequest{
			Prefix: "users:1", K: 1, Direction: want.direction, Weighted: true,
		}))
		if err != nil {
			t.Fatalf("restricted degree %v: %v", want.direction, err)
		}
		entries := degree.Msg.GetEntries()
		if len(entries) != 1 || entries[0].GetKey() != "users:1" ||
			entries[0].GetDegree() != want.count || entries[0].GetWeightedDegree() != want.weight {
			t.Fatalf("restricted degree %v = %v, want count %d and weight %g", want.direction, entries, want.count, want.weight)
		}
	}
	readerIdentity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "head_reader"}
	for _, test := range []struct {
		tail, head string
		allowed    bool
	}{{"users:1", "targets:1", true}, {"targets:1", "users:1", false}, {"users:1", "targets:private:1", false}} {
		result, err := f.client.ExplainAccess(ctx, securityWireRequest(admin, &pb.ExplainAccessRequest{Identity: readerIdentity, Action: pb.SecurityAction_SECURITY_ACTION_EDGE_CREATE, Edge: &pb.SecurityEdgeIdentity{Tail: test.tail, Head: test.head}}))
		if err != nil || result.Msg.Allowed != test.allowed {
			t.Fatal("Head explanation differs from Server predicate", test, result, err)
		}
	}
	logical := "users:1"
	if _, err := f.client.ExplainAccess(ctx, securityWireRequest(admin, &pb.ExplainAccessRequest{Identity: readerIdentity, Action: pb.SecurityAction_SECURITY_ACTION_EDGE_READ, LogicalKey: &logical, Edge: &pb.SecurityEdgeIdentity{Tail: "users:1", Head: "targets:1"}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal("ambiguous explanation selector accepted", err)
	}
	if _, err := f.data.DeleteEdges(ctx, securityWireRequest(reader, &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "users:1", Head: "targets:1"}, {Tail: "targets:1", Head: "users:1"}}})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("unauthorized batch member did not reject all effects", err)
	}
	if _, err := f.data.GetEdge(ctx, securityWireRequest(reader, &pb.GetEdgeRequest{Tail: "users:1", Head: "targets:1"})); err != nil {
		t.Fatal("rejected batch deleted an allowed member", err)
	}
	capability, err := f.data.GetReceiptCapability(ctx, securityWireRequest(reader, &pb.GetReceiptCapabilityRequest{}))
	if err != nil || !capability.Msg.Enabled {
		t.Fatal("Head receipt capability denied", err)
	}
	var epoch mutationreceipt.Epoch
	copy(epoch[:], capability.Msg.Policy.DeploymentEpoch)
	id, err := mutationreceipt.NewID(epoch, time.UnixMilli(int64(capability.Msg.ServerNowUnixMs)), [24]byte{112})
	if err != nil {
		t.Fatal(err)
	}
	receiptContext := &pb.MutationReceiptContext{Endpoint: capability.Msg.Endpoint, LogicalCallId: bytes.Repeat([]byte{112}, 16), OperationIds: [][]byte{id.Bytes()}}
	deleted, err := f.data.DeleteEdge(ctx, securityWireRequest(reader, &pb.DeleteEdgeRequest{Tail: "users:1", Head: "targets:1", ReceiptContext: receiptContext}))
	if err != nil || !deleted.Msg.Existed {
		t.Fatal("Head-authorized receipt Delete failed", deleted, err)
	}
	if _, err := f.data.GetReceiptStatus(ctx, securityWireRequest(reader, &pb.GetReceiptStatusRequest{OperationId: id.Bytes()})); err != nil {
		t.Fatal("Head original receipt result denied", err)
	}
	missing, err := mutationreceipt.NewID(epoch, time.UnixMilli(int64(capability.Msg.ServerNowUnixMs)), [24]byte{113})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.GetReceiptStatus(ctx, securityWireRequest(reader, &pb.GetReceiptStatusRequest{OperationId: missing.Bytes()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("scoped grant disclosed receipt absence", err)
	}
	if added, err := f.data.AddEdge(ctx, securityWireRequest(reader, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "users:1", Head: "targets:1", Weight: 1}})); err != nil || added.Msg.GetEffectiveWeight() != 1 {
		t.Fatal("Head Write did not permit Add through the same base predicate", added, err)
	}

	creator := f.token(t, "head_creator", nil)
	for _, key := range []string{"targets:new", "targets:later"} {
		if _, err := f.data.PutVertex(ctx, securityWireRequest(writer, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Expiration: timestamppb.New(time.Now().Add(time.Hour))}})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.data.GetEdge(ctx, securityWireRequest(creator, &pb.GetEdgeRequest{Tail: "users:1", Head: "targets:2"})); err != nil {
		t.Fatal("both endpoint reads did not derive Edge Read", err)
	}
	createCap, err := f.data.GetReceiptCapability(ctx, securityWireRequest(creator, &pb.GetReceiptCapabilityRequest{}))
	if err != nil || !slices.Contains(createCap.Msg.SupportedMutations, pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_CREATE_EDGE) {
		t.Fatal("standalone creator capability missing", err)
	}
	createItems := []*pb.Edge{{Tail: "users:1", Head: "targets:new", Weight: 2}, {Tail: "users:1", Head: "targets:new", Weight: 9}, {Tail: "users:1", Head: "targets:missing", Weight: 1}, {Tail: "users:1", Head: "targets:new", Weight: 1, Expiration: timestamppb.New(time.Now().Add(-time.Minute))}}
	createIDs := make([][]byte, len(createItems))
	for i := range createIDs {
		operation, err := mutationreceipt.NewID(epoch, time.UnixMilli(int64(createCap.Msg.ServerNowUnixMs)), [24]byte{121, byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		createIDs[i] = operation.Bytes()
	}
	createReq := &pb.CreateEdgesRequest{Edges: createItems, ReceiptContext: &pb.MutationReceiptContext{Endpoint: createCap.Msg.Endpoint, LogicalCallId: bytes.Repeat([]byte{121}, 16), OperationIds: createIDs}}
	created, err := f.data.CreateEdges(ctx, securityWireRequest(creator, createReq))
	wantCreate := []pb.CreateEdgeOutcome{pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_CREATED_AND_LIVE, pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_EDGE_EXISTS, pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_ENDPOINT_NOT_LIVE, pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_EXPIRED}
	if err != nil || !slices.Equal(created.Msg.GetOutcomes(), wantCreate) {
		t.Fatal("least privilege Create failed", created, err)
	}
	if _, err := f.data.GetReceiptStatus(ctx, securityWireRequest(creator, &pb.GetReceiptStatusRequest{OperationId: createIDs[0]})); err != nil {
		t.Fatal("creator original result requires excess privileges", err)
	}
	if _, err := f.data.DeleteEdge(ctx, securityWireRequest(reader, &pb.DeleteEdgeRequest{Tail: "users:1", Head: "targets:new"})); err != nil {
		t.Fatal(err)
	}
	again, err := f.data.CreateEdges(ctx, securityWireRequest(creator, proto.Clone(createReq).(*pb.CreateEdgesRequest)))
	if err != nil || !slices.Equal(again.Msg.GetOutcomes(), wantCreate) {
		t.Fatal("Create retry lost original outcomes", again, err)
	}
	if _, err := f.data.GetEdge(ctx, securityWireRequest(writer, &pb.GetEdgeRequest{Tail: "users:1", Head: "targets:new"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("receipt retry resurrected deleted Edge", err)
	}
	sdk, err := client.NewLantern(f.server.URL, client.WithHTTPClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}), client.WithAuthToken(creator))
	if err != nil {
		t.Fatal(err)
	}
	sdkCap, err := sdk.GetReceiptCapability(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sdkContext, err := sdk.NewReceiptContext(sdkCap, client.ReceiptMutationCreateEdge, 1)
	if err != nil {
		t.Fatal(err)
	}
	sdkInput := client.EdgeInput{Tail: "users:1", Head: "targets:later", Weight: 2}
	outcome, err := sdk.CreateEdgeWithReceipt(ctx, sdkInput, sdkContext)
	if err != nil || outcome != client.CreateEdgeCreatedAndLive {
		t.Fatal("Go SDK least-privilege Create", outcome, err)
	}
	status, err := sdk.GetReceiptStatus(ctx, sdkContext.OperationIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if original, ok := status.Receipt.OriginalResult.(client.ReceiptCreateEdgeResult); !ok || original.Outcome != outcome {
		t.Fatal("Go SDK original Create result", status)
	}
	if _, err := f.data.DeleteEdge(ctx, securityWireRequest(reader, &pb.DeleteEdgeRequest{Tail: sdkInput.Tail, Head: sdkInput.Head})); err != nil {
		t.Fatal(err)
	}
	if outcome, err := sdk.CreateEdgeWithReceipt(ctx, sdkInput, sdkContext); err != nil || outcome != client.CreateEdgeCreatedAndLive {
		t.Fatal("Go SDK immutable replay", outcome, err)
	}
	if _, err := f.data.GetEdge(ctx, securityWireRequest(writer, &pb.GetEdgeRequest{Tail: sdkInput.Tail, Head: sdkInput.Head})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("Go SDK replay resurrected Edge", err)
	}
	for _, denied := range []*pb.CreateEdgesRequest{
		{Edges: []*pb.Edge{{Tail: "users:1", Head: "targets:later", Weight: 1}, {Tail: "targets:later", Head: "users:1", Weight: 1}}},
		{Edges: []*pb.Edge{{Tail: "users:1", Head: "targets:secret:1", Weight: 1}}},
		{Edges: []*pb.Edge{{Tail: "users:2", Head: "targets:later", Weight: 1}}},
	} {
		if _, err := f.data.CreateEdges(ctx, securityWireRequest(creator, denied)); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatal("invalid Create scope admitted", err)
		}
	}
	if _, err := f.data.GetEdge(ctx, securityWireRequest(writer, &pb.GetEdgeRequest{Tail: "users:1", Head: "targets:later"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatal("unauthorized Create batch partially applied", err)
	}
}

func TestAuth_HeadManagedBlindCreateDeleteReceiptAndGoFacadeRealConnect(t *testing.T) {
	f := newOIDCControlWireFixtureOptions(t, nil, true)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	admin := f.token(t, "admin", nil)
	_, err := f.client.GetCurrentPrincipal(ctx, securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	prefix := func(id string, action pb.SecurityAction, value string) *pb.SecurityRule {
		return &pb.SecurityRule{Id: id, Permission: wirePermissionForAction(action), ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: value}}
	}
	blindRules := []*pb.SecurityRule{
		prefix("tail-read", pb.SecurityAction_SECURITY_ACTION_VERTEX_READ, "tails:"),
		prefix("head-write", pb.SecurityAction_SECURITY_ACTION_VERTEX_WRITE, "heads:"),
	}
	roles := []*pb.SecurityRole{
		{Id: "blind", Rules: blindRules},
		{Id: "seed", Rules: []*pb.SecurityRule{prefix("read", pb.SecurityAction_SECURITY_ACTION_VERTEX_READ, ""), prefix("write", pb.SecurityAction_SECURITY_ACTION_VERTEX_WRITE, "")}},
	}
	changes := []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutEdgePolicy{PutEdgePolicy: &pb.SecurityEdgePolicy{Version: 1, Mode: pb.EdgeEndpointMode_EDGE_ENDPOINT_MODE_READ_WRITE}}}}
	for _, role := range roles {
		identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: role.Id}
		changes = append(changes,
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: role}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}},
			&pb.SecurityChange{Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: role.Id}}},
		)
	}
	_, err = f.applyChanges(t, ctx, admin, changes)
	if err != nil {
		t.Fatal(err)
	}
	seed := f.token(t, "seed", nil)
	vertexTTL := timestamppb.New(time.Now().Add(time.Hour))
	vertices := []*pb.Vertex{{Key: "tails:a", Value: &pb.Vertex_String_{String_: "tail value"}, Expiration: vertexTTL}, {Key: "heads:b", Value: &pb.Vertex_String_{String_: "private head value"}, Expiration: vertexTTL}}
	if _, err := f.data.PutVertices(ctx, securityWireRequest(seed, &pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		t.Fatal(err)
	}
	blind := f.token(t, "blind", nil)
	sdk, err := client.NewLantern(f.server.URL, client.WithHTTPClient(&http.Client{Transport: authIngressRoundTripper{h2cClient().Transport}}), client.WithAuthToken(blind))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sdk.Close() }()
	capability, err := sdk.GetReceiptCapability(ctx)
	if err != nil || !capability.Supports(client.ReceiptMutationCreateEdge) {
		t.Fatal("blind Create capability unavailable", err)
	}
	receiptContext, err := sdk.NewReceiptContext(capability, client.ReceiptMutationCreateEdge, 1)
	if err != nil {
		t.Fatal(err)
	}
	input := client.EdgeInput{Tail: "tails:a", Head: "heads:b", Weight: 2}
	reply, err := client.MutationReplyFrom(sdk.CreateEdgeWithReceipt(ctx, input, receiptContext))
	if err != nil || !reply.AcceptedUndisclosed() {
		t.Fatal("blind Create was not handled with typed acceptance", err)
	}
	if _, known := reply.Effect(); known {
		t.Fatal("blind Create disclosed an outcome")
	}
	status, err := sdk.GetReceiptStatus(ctx, receiptContext.OperationIDs[0])
	if err != nil || status.State != client.ReceiptEffectUndisclosed || status.Receipt != nil {
		t.Fatal("blind status disclosed original receipt", status.State, err)
	}
	input.Weight = 7
	reply, err = client.MutationReplyFrom(sdk.CreateEdgeWithReceipt(ctx, input, receiptContext))
	if err != nil || !reply.AcceptedUndisclosed() {
		t.Fatal("private idempotency conflict disclosed", err)
	}
	stored, found := f.graph.GetWeight("data:tails:a", "data:heads:b")
	if !found || stored != 2 {
		t.Fatal("conflicting replay reexecuted Create")
	}
	if _, err := sdk.GetEdge(ctx, "tails:a", "heads:b"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("Head write granted Edge read", err)
	}
	if _, err := sdk.DeleteVertex(ctx, "tails:a"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("Head write granted VertexDelete", err)
	}
	deleteReply, err := client.MutationReplyFrom(sdk.DeleteEdge(ctx, "tails:a", "heads:b"))
	if err != nil || !deleteReply.AcceptedUndisclosed() {
		t.Fatal("blind Delete disclosed existence", err)
	}
	input.Weight = 2
	reply, err = client.MutationReplyFrom(sdk.CreateEdgeWithReceipt(ctx, input, receiptContext))
	if err != nil || !reply.AcceptedUndisclosed() {
		t.Fatal("original replay after Delete failed", err)
	}
	if _, found := f.graph.GetWeight("data:tails:a", "data:heads:b"); found {
		t.Fatal("receipt replay resurrected deleted Edge")
	}
	for _, vertex := range vertices {
		stored, found := f.graph.GetVertex("data:" + vertex.Key)
		if !found || stored.GetString_() != vertex.GetString_() || !stored.Expiration.AsTime().Equal(vertex.Expiration.AsTime()) {
			t.Fatal("Edge mutation changed endpoint value/TTL", vertex.Key)
		}
	}

	// Liveness is a private effect detail for a head writer without HeadRead.
	// A missing endpoint rejects the whole batch internally and still returns
	// only typed acceptance, never auto-creating the endpoint or first Edge.
	hiddenBatch := []*pb.Edge{{Tail: "tails:a", Head: "heads:b", Weight: 7}, {Tail: "tails:a", Head: "heads:missing", Weight: 3}}
	addReply, err := f.data.AddEdges(ctx, securityWireRequest(blind, &pb.AddEdgesRequest{Edges: hiddenBatch}))
	if err != nil || !proto.Equal(addReply.Msg, &pb.AddEdgesResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}) {
		t.Fatal("blind Add disclosed endpoint liveness", err)
	}
	putReply, err := f.data.PutEdges(ctx, securityWireRequest(blind, &pb.PutEdgesRequest{Edges: hiddenBatch}))
	if err != nil || !proto.Equal(putReply.Msg, &pb.PutEdgesResponse{Acceptance: &pb.MutationAcceptance{Kind: pb.MutationAcceptanceKind_MUTATION_ACCEPTANCE_KIND_HANDLED_EFFECT_UNDISCLOSED}}) {
		t.Fatal("blind Put disclosed endpoint liveness", err)
	}
	if _, ok := f.graph.GetVertex("data:heads:missing"); ok {
		t.Fatal("protected Edge created missing endpoint")
	}
	if _, ok := f.graph.GetWeight("data:tails:a", "data:heads:b"); ok {
		t.Fatal("protected mixed batch partially applied")
	}
	// The CLI consumes the same dedicated SDK acknowledgement, emits no
	// fabricated effect and preserves real authorization errors over Connect.
	var cliOutput bytes.Buffer
	cli := cliservice.NewCLIService(sdk, cliservice.WithOutput(&cliOutput))
	for _, args := range [][]string{
		{"add", "edge", "tails:a", "heads:b", "2"},
		{"put", "edge", "tails:a", "heads:b", "3"},
		{"add", "decaying-edge", "tails:a", "heads:b", "16", "0.5", "5", "1"},
		{"delete", "edge", "tails:a", "heads:b"},
		{"delete", "edge", "tails:a", "heads:b", "tails:a", "heads:missing"},
		{"delete", "contribution", "tails:a", "heads:b", strings.Repeat("ab", client.ContribIDSize)},
	} {
		cliOutput.Reset()
		if err := cli.RunArgs(ctx, args); err != nil || cliOutput.String() != "{\"acceptance\":\"acceptedUndisclosed\"}\n" {
			t.Fatal("CLI blind acknowledgement", args, err, cliOutput.String())
		}
	}
	cliOutput.Reset()
	if err := cli.RunArgs(ctx, []string{"put", "edge", "outside:a", "heads:b", "2"}); err == nil || cliOutput.Len() != 0 {
		t.Fatal("CLI concealed authorization failure", err, cliOutput.String())
	}
	// Current disclosure rights expose the original result only after they are
	// granted; the private receipt bytes remain intact across blind handling.
	blindRules = append(blindRules, prefix("head-read", pb.SecurityAction_SECURITY_ACTION_VERTEX_READ, "heads:"))
	_, err = f.applyChanges(t, ctx, admin, []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "blind", Rules: blindRules}}}})
	if err != nil {
		t.Fatal(err)
	}
	status, err = sdk.GetReceiptStatus(ctx, receiptContext.OperationIDs[0])
	if err != nil || status.State != client.ReceiptConfirmed || status.Receipt == nil {
		t.Fatal("original receipt lost after disclosure grant", status.State, err)
	}
	result, ok := status.Receipt.OriginalResult.(client.ReceiptCreateEdgeResult)
	if !ok || result.Outcome != client.CreateEdgeCreatedAndLive {
		t.Fatal("original Create outcome was replaced")
	}
}

func TestAuth_OIDCOrdinaryManagementQualifiedHumanRealConnect(t *testing.T) {
	for _, surface := range []string{"browser", "human bearer"} {
		for _, evidence := range []string{"missing", "stale"} {
			t.Run(surface+"/"+evidence, func(t *testing.T) {
				f := newOIDCControlWireFixture(t)
				client, data := f.client, f.data
				token := f.token(t, "admin", func(claims map[string]any) {
					if evidence == "missing" {
						delete(claims, "auth_time")
					} else {
						claims["auth_time"] = f.clock().Add(-time.Hour).Unix()
					}
				})
				var cookies []*http.Cookie
				if surface == "browser" {
					start := f.browserLoginStart(t, nil)
					callback := f.browserCallbackPath(t, start, "admin", false)
					parsed, _ := url.Parse(callback)
					f.mu.Lock()
					code := f.codes[parsed.Query().Get("code")]
					code.authTime = evidence
					f.codes[parsed.Query().Get("code")] = code
					f.mu.Unlock()
					response := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, callback, start.Cookies(), ""))
					if response.StatusCode != http.StatusSeeOther {
						t.Fatal("ordinary login", response.StatusCode)
					}
					for _, cookie := range response.Cookies() {
						if cookie.Name == "__Host-lantern-session" || cookie.Name == "__Host-lantern-csrf" {
							cookies = append(cookies, cookie)
						}
					}
					transport := authWireRoundTripper{next: http.DefaultTransport, cookies: cookies, csrf: browserCookieValue(cookies, "__Host-lantern-csrf")}
					client = graphv1connect.NewLanternSecurityServiceClient(&http.Client{Transport: transport}, f.server.URL+"/browser")
					data = graphv1connect.NewLanternServiceClient(&http.Client{Transport: transport}, f.server.URL+"/browser")
					token = ""
				}
				principal, err := client.GetCurrentPrincipal(t.Context(), securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
				if err != nil || principal.Msg.RecentAuthentication {
					t.Fatal("ordinary authentication evidence", err)
				}
				issuer, err := client.GetIssuer(t.Context(), securityWireRequest(token, &pb.GetIssuerRequest{Issuer: f.provider.URL}))
				if err != nil {
					t.Fatal(err)
				}
				probe := proto.Clone(issuer.Msg.Issuer).(*pb.SecurityIssuer)
				probe.ConfigRevision, probe.EnvOwned, probe.HasSecretBinding = 0, false, false
				if valid, err := client.ValidateIssuer(t.Context(), securityWireRequest(token, &pb.ValidateIssuerRequest{Issuer: probe})); err != nil || !valid.Msg.Valid {
					t.Fatal("ordinary human issuer probe demanded recent auth", err)
				}
				role := &pb.SecurityRole{Id: "ordinary_data"}
				for i, action := range []pb.SecurityAction{pb.SecurityAction_SECURITY_ACTION_VERTEX_READ, pb.SecurityAction_SECURITY_ACTION_VERTEX_WRITE, pb.SecurityAction_SECURITY_ACTION_VERTEX_DELETE, pb.SecurityAction_SECURITY_ACTION_QUERY} {
					role.Rules = append(role.Rules, &pb.SecurityRule{Id: fmt.Sprintf("action_%d", i), Permission: wirePermissionForAction(action), ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA, Resource: &pb.SecurityRule_Prefix{Prefix: "users:"}})
				}
				review := &pb.CurrentSecurityReview{Profile: principal.Msg.Version.CurrentProfile, ExpectedCut: principal.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: role}}, {Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: principal.Msg.Identity, RoleId: role.Id}}}}}
				prepared, err := client.PrepareSecurityChanges(t.Context(), securityWireRequest(token, &pb.PrepareSecurityChangesRequest{CurrentReview: review}))
				if err != nil || prepared.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_ORDINARY {
					t.Fatal("data expansion required recent auth", err)
				}
				command := &pb.ApplySecurityChangesRequest{CurrentReview: prepared.Msg.CurrentReview}
				applied, err := client.ApplySecurityChanges(t.Context(), securityWireRequest(token, command))
				if err != nil {
					t.Fatal("ordinary change", err)
				}
				if err := f.waitForAppliedAuthority(t, t.Context(), applied.Msg.CurrentResult); err != nil {
					t.Fatal(err)
				}
				for _, value := range []string{"first", "updated"} {
					if _, err := data.PutVertex(t.Context(), securityWireRequest(token, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "users:owned", Value: &pb.Vertex_String_{String_: value}}})); err != nil {
						t.Fatal("permitted scoped write", err)
					}
				}
				if got, err := data.GetVertex(t.Context(), securityWireRequest(token, &pb.GetVertexRequest{Key: "users:owned"})); err != nil || got.Msg.Vertex.GetString_() != "updated" {
					t.Fatal("permitted scoped read", err)
				}
				if _, err := data.PutVertex(t.Context(), securityWireRequest(token, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "outside:blocked", Value: &pb.Vertex_Nil{Nil: true}}})); connect.CodeOf(err) != connect.CodePermissionDenied {
					t.Fatal("outside prefix write", err)
				}
				if _, err := data.GetVertex(t.Context(), securityWireRequest(token, &pb.GetVertexRequest{Key: "outside:blocked"})); connect.CodeOf(err) != connect.CodePermissionDenied {
					t.Fatal("outside prefix read", err)
				}
				if _, err := data.DeleteVertex(t.Context(), securityWireRequest(token, &pb.DeleteVertexRequest{Key: "users:owned"})); err != nil {
					t.Fatal("permitted scoped delete", err)
				}
				replay, err := client.ApplySecurityChanges(t.Context(), securityWireRequest(token, command))
				if err != nil || !proto.Equal(replay.Msg.CurrentResult.Original, applied.Msg.CurrentResult.Original) {
					t.Fatal("ordinary exact retry", err)
				}
			})
		}
	}
}

func TestAuth_OIDCPurposeAuthorizationRealConnect(t *testing.T) {
	for _, evidence := range []string{"fresh", "missing", "stale", "future", "null", "contradictory", "other subject", "wrong nonce"} {
		t.Run(evidence, func(t *testing.T) {
			f := newOIDCControlWireFixture(t)
			login := f.browserLoginStart(t, nil)
			ordinaryCallback := f.browserCallbackPath(t, login, "admin", false)
			parsed, _ := url.Parse(ordinaryCallback)
			f.mu.Lock()
			ordinaryCode := f.codes[parsed.Query().Get("code")]
			ordinaryCode.authTime = "missing"
			f.codes[parsed.Query().Get("code")] = ordinaryCode
			f.mu.Unlock()
			ordinary := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, ordinaryCallback, login.Cookies(), ""))
			if ordinary.StatusCode != http.StatusSeeOther {
				t.Fatal("ordinary login", ordinary.StatusCode)
			}
			var cookies []*http.Cookie
			for _, cookie := range ordinary.Cookies() {
				if cookie.Name == "__Host-lantern-session" || cookie.Name == "__Host-lantern-csrf" {
					cookies = append(cookies, cookie)
				}
			}
			csrf := browserCookieValue(cookies, "__Host-lantern-csrf")
			client := graphv1connect.NewLanternSecurityServiceClient(&http.Client{Transport: authWireRoundTripper{next: http.DefaultTransport, cookies: cookies, csrf: csrf}}, f.server.URL+"/browser")
			before, err := client.GetCurrentPrincipal(t.Context(), connect.NewRequest(&pb.GetCurrentPrincipalRequest{}))
			if err != nil || before.Msg.RecentAuthentication {
				t.Fatal(err)
			}
			identity := &pb.SecurityIdentity{Kind: pb.SecurityPrincipalKind_SECURITY_PRINCIPAL_KIND_OIDC, Issuer: f.provider.URL, Subject: "oauth-client:wire-worker"}
			review := &pb.CurrentSecurityReview{Profile: before.Msg.Version.CurrentProfile, ExpectedCut: before.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_ACTIVE}}}, {Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "security_admin"}}}}}
			prepared, err := client.PrepareSecurityChanges(t.Context(), connect.NewRequest(&pb.PrepareSecurityChangesRequest{CurrentReview: review}))
			if err != nil || prepared.Msg.Requirement != pb.SecurityAuthorizationRequirement_SECURITY_AUTHORIZATION_REQUIREMENT_REAUTHENTICATION {
				t.Fatal("latent client grant did not require proof", err)
			}
			command := &pb.ApplySecurityChangesRequest{CurrentReview: prepared.Msg.CurrentReview}
			if _, err := client.ApplySecurityChanges(t.Context(), connect.NewRequest(command)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatal("unapproved high impact", err)
			}
			begin, err := client.BeginSecurityChangeAuthorization(t.Context(), connect.NewRequest(&pb.BeginSecurityChangeAuthorizationRequest{CurrentReview: prepared.Msg.CurrentReview}))
			if err != nil {
				t.Fatal(err)
			}
			pending, err := client.GetSecurityChangeAuthorization(t.Context(), connect.NewRequest(&pb.GetSecurityChangeAuthorizationRequest{AuthorizationId: begin.Msg.AuthorizationId, CurrentProfile: begin.Msg.CurrentProfile, AttemptAffinity: begin.Msg.AttemptAffinity}))
			if err != nil || pending.Msg.State != pb.SecurityAuthorizationState_SECURITY_AUTHORIZATION_STATE_PENDING || len(pending.Msg.AuthorizationProof) != 0 {
				t.Fatal("pending approval", err)
			}
			// Navigation waits for the qualified lower endpoint after final review.
			startURL, _ := url.Parse(begin.Msg.StartUrl)
			start := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, startURL.RequestURI(), cookies, ""))
			if start.StatusCode != http.StatusFound {
				t.Fatal("purpose start", start.StatusCode)
			}
			if strings.Contains(start.Header.Get("Location"), "max_age=0") == false {
				t.Fatal("purpose did not request fresh signed authentication")
			}
			subject := "admin"
			if evidence == "other subject" {
				subject = "other"
			}
			callback := f.browserCallbackPath(t, start, subject, evidence == "wrong nonce")
			parsed, _ = url.Parse(callback)
			f.mu.Lock()
			code := f.codes[parsed.Query().Get("code")]
			if evidence != "fresh" {
				code.authTime = evidence
			}
			f.codes[parsed.Query().Get("code")] = code
			f.mu.Unlock()
			beforeCallback, err := client.GetCurrentPrincipal(t.Context(), connect.NewRequest(&pb.GetCurrentPrincipalRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			callbackResponse := wireBrowserDo(t, f.browserRequest(t, http.MethodGet, callback, start.Cookies(), ""))
			for _, cookie := range callbackResponse.Cookies() {
				if cookie.Name == "__Host-lantern-session" || cookie.Name == "__Host-lantern-csrf" {
					t.Fatal("purpose callback rotated ordinary cookies")
				}
			}
			afterCallback, err := client.GetCurrentPrincipal(t.Context(), connect.NewRequest(&pb.GetCurrentPrincipalRequest{}))
			if err != nil || !proto.Equal(beforeCallback.Msg, afterCallback.Msg) || afterCallback.Msg.CsrfToken != csrf {
				t.Fatal("purpose changed session/auth evidence/expiry/full cut", err)
			}
			status, err := client.GetSecurityChangeAuthorization(t.Context(), connect.NewRequest(&pb.GetSecurityChangeAuthorizationRequest{AuthorizationId: begin.Msg.AuthorizationId, CurrentProfile: begin.Msg.CurrentProfile, AttemptAffinity: begin.Msg.AttemptAffinity}))
			if err != nil {
				t.Fatal(err)
			}
			// The current owner may retain a pending genuine event until its
			// qualified lower endpoint passes the original Code consumption time.
			// Observe the same bounded status transition as the native gate.
			if evidence == "fresh" {
				deadline := time.Now().Add(5 * time.Second)
				for status.Msg.State == pb.SecurityAuthorizationState_SECURITY_AUTHORIZATION_STATE_PENDING && time.Now().Before(deadline) {
					select {
					case <-t.Context().Done():
						t.Fatal(t.Context().Err())
					case <-time.After(25 * time.Millisecond):
					}
					status, err = client.GetSecurityChangeAuthorization(t.Context(), connect.NewRequest(&pb.GetSecurityChangeAuthorizationRequest{AuthorizationId: begin.Msg.AuthorizationId, CurrentProfile: begin.Msg.CurrentProfile, AttemptAffinity: begin.Msg.AttemptAffinity}))
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			if evidence != "fresh" {
				if callbackResponse.StatusCode != http.StatusUnauthorized || status.Msg.State != pb.SecurityAuthorizationState_SECURITY_AUTHORIZATION_STATE_DENIED || len(status.Msg.AuthorizationProof) != 0 {
					t.Fatal("unqualified callback approved", callbackResponse.StatusCode, status.Msg)
				}
				return
			}
			if callbackResponse.StatusCode != http.StatusOK || status.Msg.State != pb.SecurityAuthorizationState_SECURITY_AUTHORIZATION_STATE_APPROVED || len(status.Msg.AuthorizationProof) != 32 {
				t.Fatal("fresh operation approval", callbackResponse.StatusCode, status.Msg)
			}
			command.AuthorizationProof = status.Msg.AuthorizationProof
			applied, err := client.ApplySecurityChanges(t.Context(), connect.NewRequest(command))
			if err != nil || applied.Msg.CurrentResult == nil || applied.Msg.CurrentResult.Original == nil || applied.Msg.CurrentResult.Original.ResultingCut.Sequence != review.ExpectedCut.Sequence+1 {
				t.Fatal("approved exact command", err)
			}
			command.AuthorizationProof = nil
			retry, err := client.ApplySecurityChanges(t.Context(), connect.NewRequest(command))
			if err != nil || !proto.Equal(retry.Msg.CurrentResult.Original, applied.Msg.CurrentResult.Original) {
				t.Fatal("known exact retry demanded fresh proof", err)
			}
			// The qualified fixture's client profile has disjoint subjects. A signed
			// auth_time and management assignment still cannot make it an end-user.
			form := url.Values{"grant_type": {"client_credentials"}, "client_id": {"wire-worker"}}
			clientResponse, err := f.provider.Client().PostForm(f.provider.URL+"/token", form)
			if err != nil {
				t.Fatal(err)
			}
			var clientTokens map[string]string
			if err := json.NewDecoder(clientResponse.Body).Decode(&clientTokens); err != nil {
				t.Fatal(err)
			}
			if err := clientResponse.Body.Close(); err != nil {
				t.Fatal("client response cleanup", err)
			}
			clientToken := clientTokens["access_token"]
			if clientToken == "" || clientTokens["id_token"] != "" {
				t.Fatal("qualified client profile issued human evidence")
			}
			form.Set("requested_sub", "admin")
			impersonation, err := f.provider.Client().PostForm(f.provider.URL+"/token", form)
			if err != nil {
				t.Fatal(err)
			}
			if err := impersonation.Body.Close(); err != nil {
				t.Fatal("impersonation response cleanup", err)
			}
			if impersonation.StatusCode == http.StatusOK {
				t.Fatal("client profile impersonated enrolled human")
			}
			clientPrincipal, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(clientToken, &pb.GetCurrentPrincipalRequest{}))
			if err != nil {
				t.Fatal("client reference", err)
			}
			if _, err := f.client.ListRoles(t.Context(), securityWireRequest(clientToken, &pb.ListRolesRequest{})); err != nil {
				t.Fatal("client explicit reference authority", err)
			}
			issuer, err := f.client.GetIssuer(t.Context(), securityWireRequest(clientToken, &pb.GetIssuerRequest{Issuer: f.provider.URL}))
			if err != nil {
				t.Fatal(err)
			}
			probe := proto.Clone(issuer.Msg.Issuer).(*pb.SecurityIssuer)
			probe.ConfigRevision, probe.EnvOwned, probe.HasSecretBinding = 0, false, false
			if _, err := f.client.ValidateIssuer(t.Context(), securityWireRequest(clientToken, &pb.ValidateIssuerRequest{Issuer: probe})); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatal("client reference rights implicitly qualified network probe", err)
			}
			if _, err := f.client.PrepareSecurityChanges(t.Context(), securityWireRequest(clientToken, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: clientPrincipal.Msg.Version.CurrentProfile, ExpectedCut: clientPrincipal.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "client_forbidden"}}}}}})); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatal("OAuth client was classified human", err)
			}
		})
	}
}

func TestAuth_OIDCMixedBearerProfileCannotMutateRealConnect(t *testing.T) {
	f := newOIDCControlWireFixtureConfigured(t, func(config *oidcFixtureBootstrap) { config.HumanSubjectNamespaceQualified = false })
	admin := f.token(t, "admin", nil)
	principal, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal("mixed-profile reference", err)
	}
	_, err = f.client.PrepareSecurityChanges(t.Context(), securityWireRequest(admin, &pb.PrepareSecurityChangesRequest{CurrentReview: &pb.CurrentSecurityReview{Profile: principal.Msg.Version.CurrentProfile, ExpectedCut: principal.Msg.Version.CurrentCut, Changes: []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "unresolved_forbidden"}}}}}}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal("ambiguous bearer inferred human from enrolled sub/auth_time/client_id", err)
	}
	after, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(admin, &pb.GetCurrentPrincipalRequest{}))
	if err != nil || !proto.Equal(principal.Msg.Version, after.Msg.Version) {
		t.Fatal("ambiguous bearer mutated", err)
	}
}

func TestAuth_OIDCSecurityPrecommitRefusalsRealConnect(t *testing.T) {
	f := newOIDCControlWireFixtureConfigured(t, func(config *oidcFixtureBootstrap) { config.AdminSubjects = []string{"admin"} })
	token := f.token(t, "admin", nil)
	principal, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	identity := principal.Msg.Identity
	for name, change := range map[string]*pb.SecurityChange{
		"unknown Role":           {Operation: &pb.SecurityChange_PutAssignment{PutAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "missing"}}},
		"environment membership": {Operation: &pb.SecurityChange_DeleteAssignment{DeleteAssignment: &pb.SecurityRoleAssignment{Identity: identity, RoleId: "security_admin"}}},
		"last administrator":     {Operation: &pb.SecurityChange_PutUser{PutUser: &pb.SecurityUserStateChange{Identity: identity, State: pb.SecurityPrincipalState_SECURITY_PRINCIPAL_STATE_SUSPENDED}}},
		"invalid change":         {},
	} {
		t.Run(name, func(t *testing.T) {
			prepared, err := prepareAuthorityWireReview(t.Context(), f.client, token, principal.Msg.Version, []*pb.SecurityChange{change})
			if err == nil || prepared != nil {
				t.Fatal("invalid review was accepted", err)
			}
			current, err := f.client.GetCurrentPrincipal(t.Context(), securityWireRequest(token, &pb.GetCurrentPrincipalRequest{}))
			if err != nil || !proto.Equal(current.Msg.Version.CurrentCut, principal.Msg.Version.CurrentCut) {
				t.Fatal("review refusal changed the complete cut", err)
			}
		})
	}
	prepared, err := prepareAuthorityWireReview(t.Context(), f.client, token, principal.Msg.Version, []*pb.SecurityChange{{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "corrected_after_refusal"}}}})
	if err != nil {
		t.Fatal(err)
	}
	review := prepared.CurrentReview
	applied, err := f.client.ApplySecurityChange(t.Context(), securityWireRequest(token, &pb.ApplySecurityChangeRequest{CurrentReview: review}))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.waitForAppliedAuthority(t, t.Context(), applied.Msg.CurrentResult); err != nil {
		t.Fatal(err)
	}
	for _, singular := range []bool{false, true} {
		changed := proto.Clone(review).(*pb.CurrentSecurityReview)
		changed.Changes[0] = &pb.SecurityChange{Operation: &pb.SecurityChange_PutRole{PutRole: &pb.SecurityRole{Id: "changed_intent"}}}
		if singular {
			_, err = f.client.ApplySecurityChange(t.Context(), securityWireRequest(token, &pb.ApplySecurityChangeRequest{CurrentReview: changed}))
		} else {
			_, err = f.client.ApplySecurityChanges(t.Context(), securityWireRequest(token, &pb.ApplySecurityChangesRequest{CurrentReview: changed}))
		}
		if err == nil {
			t.Fatal("retained ID was corrected to another intent")
		}
	}
	status, err := f.client.GetSecurityChangeStatus(t.Context(), securityWireRequest(token, &pb.GetSecurityChangeStatusRequest{CurrentProfile: review.Profile, CurrentChangeId: review.ChangeId, CurrentIntentDigest: review.IntentDigest}))
	if err != nil || !proto.Equal(status.Msg.CurrentResult.Original, applied.Msg.CurrentResult.Original) {
		t.Fatal("retained original proof changed", err)
	}
}
