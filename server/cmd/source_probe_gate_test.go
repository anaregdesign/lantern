package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

type offSourceProbeIdentity interface {
	ApprovedOrigins() ([]string, error)
	HTTPClient() *http.Client
}

// Shared by the normal child and the controlled real-App regression.
func offSourcePrivateProbe(ctx context.Context, identity offSourceProbeIdentity, format pb.SnapshotFormat) ([]hlc.NodeID, error) {
	origins, err := identity.ApprovedOrigins()
	if err != nil {
		return nil, fmt.Errorf("approved origins: %w", err)
	}
	// ApprovedOrigins excludes this member. The three-member cohort has two
	// remote origins, both of which must pass the unchanged private RPC checks.
	if len(origins) != 2 {
		return nil, fmt.Errorf("approved remote origins: got %d, want 2", len(origins))
	}
	var peers []hlc.NodeID
	for _, origin := range origins {
		peer, err := offSourcePeerProbe(ctx, identity, origin, format)
		if err != nil {
			return nil, fmt.Errorf("private peer %s: %w", origin, err)
		}
		if slices.Contains(peers, peer) {
			return nil, errors.New("private peers reported the same Graph Origin")
		}
		peers = append(peers, peer)
	}
	return peers, nil
}

func offSourcePeerProbe(ctx context.Context, identity offSourceProbeIdentity, origin string, format pb.SnapshotFormat) (hlc.NodeID, error) {
	client := graphv1connect.NewLanternReplicationServiceClient(identity.HTTPClient(), origin)
	status, err := client.PeerStatus(ctx, connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: keyspace.Version}))
	if err != nil {
		return hlc.NodeID{}, fmt.Errorf("positive PeerStatus: %w", err)
	}
	if status.Msg.GetNamespaceFormat() != keyspace.Version || status.Msg.GetRequiredSnapshotFormat() != format {
		return hlc.NodeID{}, errors.New("PeerStatus selected the wrong namespace or Snapshot format")
	}
	id := status.Msg.GetSelfOrigin()
	if len(id) != len(hlc.NodeID{}) || hlc.NodeID(id) == (hlc.NodeID{}) {
		return hlc.NodeID{}, errors.New("PeerStatus omitted its own Graph Origin")
	}
	request := connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: keyspace.Version})
	request.Header().Set("Authorization", "Bearer off-source-negative-fixture")
	// The workload client rejects public credentials before sending them. This
	// proves its client guard, not a server-ingress negative request.
	_, err = client.PeerStatus(ctx, request)
	if err == nil {
		return hlc.NodeID{}, errors.New("workload client accepted public credentials")
	}
	return hlc.NodeID(id), nil
}

func offSourcePublicReceiptProbe(ctx context.Context, transport *http.Client, origin string) error {
	client := graphv1connect.NewLanternServiceClient(transport, origin)
	capability, err := client.GetReceiptCapability(ctx, connect.NewRequest(&pb.GetReceiptCapabilityRequest{}))
	if err != nil {
		return fmt.Errorf("public GetReceiptCapability: %w", err)
	}
	if capability.Msg.GetEnabled() || capability.Msg.GetPolicy() != nil || capability.Msg.GetEndpoint() != nil ||
		capability.Msg.GetServerNowUnixMs() != 0 || len(capability.Msg.GetSupportedMutations()) != 0 ||
		capability.Msg.GetGraphMutation() != nil {
		return errors.New("OFF public API advertised an active Receipt capability or disclosed private Receipt state")
	}
	return nil
}

type offProbeFixtureIdentity struct {
	origins []string
	err     error
	client  *http.Client
}

func (f offProbeFixtureIdentity) ApprovedOrigins() ([]string, error) { return f.origins, f.err }
func (f offProbeFixtureIdentity) HTTPClient() *http.Client           { return f.client }

type offProbeRoundTrip func(*http.Request) (*http.Response, error)

func (f offProbeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type offProbeStatusHandler struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	t      *testing.T
	format pb.SnapshotFormat
	id     hlc.NodeID
}

func (h offProbeStatusHandler) PeerStatus(_ context.Context, r *connect.Request[pb.PeerStatusRequest]) (*connect.Response[pb.PeerStatusResponse], error) {
	if r.Msg.GetNamespaceFormat() != keyspace.Version {
		h.t.Fatal("probe omitted namespace format")
	}
	return connect.NewResponse(&pb.PeerStatusResponse{
		NamespaceFormat: keyspace.Version, SelfOrigin: h.id[:], RequiredSnapshotFormat: h.format,
	}), nil
}

func TestOFFPrivateProbeRemoteOriginsAndErrors(t *testing.T) {
	originErr := errors.New("synthetic membership refusal")
	for _, tc := range []struct {
		name          string
		origins       []string
		membershipErr error
		positiveErr   bool
		allowBearer   bool
		receipt       bool
		wrongFormat   bool
		duplicateID   bool
		missingID     bool
		wantError     string
		wantPositive  int
	}{
		{name: "two remote peers", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid"}, wantPositive: 2},
		{name: "two Receipt peers", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid"}, receipt: true, wantPositive: 2},
		{name: "GraphOnly cannot qualify Receipt", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid"}, receipt: true, wrongFormat: true, wantError: "wrong namespace or Snapshot format", wantPositive: 1},
		{name: "duplicate remote Origins", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid"}, duplicateID: true, wantError: "same Graph Origin", wantPositive: 2},
		{name: "missing remote Origin", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid"}, missingID: true, wantError: "omitted its own Graph Origin", wantPositive: 1},
		{name: "membership error", membershipErr: originErr, wantError: "approved origins: synthetic membership refusal"},
		{name: "missing peer", origins: []string{"https://peer-1.invalid"}, wantError: "got 1, want 2"},
		{name: "self-inclusive topology", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid", "https://self.invalid"}, wantError: "got 3, want 2"},
		{name: "positive RPC error retained", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid"}, positiveErr: true, wantError: "positive PeerStatus:", wantPositive: 1},
		{name: "public credential refusal required", origins: []string{"https://peer-1.invalid", "https://peer-2.invalid"}, allowBearer: true, wantError: "workload client accepted public credentials", wantPositive: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			if tc.receipt {
				format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
			}
			reported := format
			if tc.wrongFormat {
				reported = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			}
			positives := 0
			// Serve Connect requests in memory. No socket, DNS, TLS dial, App or
			// native time/source owner is constructed by these local tests.
			client := &http.Client{Transport: offProbeRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "" {
					if !tc.allowBearer {
						return nil, errors.New("synthetic client credential guard")
					}
				} else {
					positives++
					if tc.positiveErr {
						return nil, errors.New("synthetic peer failure")
					}
				}
				id := hlc.NodeID{byte(positives)}
				if tc.duplicateID {
					id = hlc.NodeID{1}
				}
				if tc.missingID {
					id = hlc.NodeID{}
				}
				_, handler := graphv1connect.NewLanternReplicationServiceHandler(offProbeStatusHandler{t: t, format: reported, id: id})
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, r)
				return recorder.Result(), nil
			})}
			origins, err := offSourcePrivateProbe(t.Context(), offProbeFixtureIdentity{origins: tc.origins, err: tc.membershipErr, client: client}, format)
			if tc.wantError == "" {
				if err != nil || !slices.Equal(origins, []hlc.NodeID{{1}, {2}}) {
					t.Fatalf("got origins %v: %v", origins, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %v, want error containing %q", err, tc.wantError)
			}
			if tc.membershipErr != nil && !errors.Is(err, tc.membershipErr) {
				t.Fatal("membership cause lost")
			}
			if positives != tc.wantPositive {
				t.Fatalf("positive probes=%d, want %d", positives, tc.wantPositive)
			}
		})
	}
}

type offProbeReceiptCapabilityHandler struct {
	graphv1connect.UnimplementedLanternServiceHandler
	capability *pb.GetReceiptCapabilityResponse
}

func (h offProbeReceiptCapabilityHandler) GetReceiptCapability(context.Context, *connect.Request[pb.GetReceiptCapabilityRequest]) (*connect.Response[pb.GetReceiptCapabilityResponse], error) {
	return connect.NewResponse(h.capability), nil
}

func TestOFFPublicReceiptProbeRejectsPrivateReceiptState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		capability *pb.GetReceiptCapabilityResponse
		wantError  bool
	}{
		{name: "disabled and empty", capability: &pb.GetReceiptCapabilityResponse{}},
		{name: "enabled", capability: &pb.GetReceiptCapabilityResponse{Enabled: true}, wantError: true},
		{name: "policy", capability: &pb.GetReceiptCapabilityResponse{Policy: &pb.ReceiptPolicy{}}, wantError: true},
		{name: "endpoint", capability: &pb.GetReceiptCapabilityResponse{Endpoint: &pb.ReceiptEndpoint{}}, wantError: true},
		{name: "clock", capability: &pb.GetReceiptCapabilityResponse{ServerNowUnixMs: 1}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, handler := graphv1connect.NewLanternServiceHandler(offProbeReceiptCapabilityHandler{capability: tc.capability})
			client := &http.Client{Transport: offProbeRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "" {
					t.Fatal("public probe sent a credential")
				}
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, r)
				return recorder.Result(), nil
			})}
			if err := offSourcePublicReceiptProbe(t.Context(), client, "https://public.invalid"); (err != nil) != tc.wantError {
				t.Fatalf("OFF public Receipt probe = %v, want rejection %t", err, tc.wantError)
			}
		})
	}
}
