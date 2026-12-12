package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/security"
	"google.golang.org/protobuf/proto"
)

type fixtureGraphOnlyGenesis struct {
	certificateSHA256, rosterSHA256 [sha256.Size]byte
	origins                         [3]string
}

type fixtureGraphOnlyProof struct {
	CertificateSHA256     string    `json:"author_genesis_certificate_sha256"`
	RosterSHA256          string    `json:"author_genesis_roster_sha256"`
	Origins               [3]string `json:"graph_origins"`
	SnapshotFormat        string    `json:"private_snapshot_format"`
	PublicReceiptDisabled bool      `json:"public_receipt_capability_disabled"`
	GraphReplicated       bool      `json:"public_graph_replicated"`
}

func validateOIDCGraphOnlyFixture(f fixture, overrides []map[string]string) error {
	if !f.hasGraphOnlyLaunchPlan() || len(f.dataMembership.Members) != 3 || f.dataMembership.Domain.AuthMode != "oidc" || f.authorityProfile == nil {
		return errors.New("OIDC GraphOnly qualification requires three original authority and data members")
	}
	for i, node := range f.Nodes {
		mode := node.Environment[envconfig.ReceiptMode.Key()]
		override := fixtureNodeOverrides(overrides, i)[envconfig.ReceiptMode.Key()]
		if node.StartupFile == "" || node.initialized || node.PeerOrigin == "" || node.Environment[envconfig.AuthMode.Key()] != "oidc" ||
			mode != "" && mode != "graph-only" || override != "" && override != "graph-only" {
			return errors.New("OIDC GraphOnly qualification requires homogeneous uninitialized GraphOnly members")
		}
	}
	return nil
}

func proveOIDCGraphOnlyFixture(ctx context.Context, f fixture) (*fixtureGraphOnlyProof, error) {
	genesis := f.graphOnlyGenesis
	if genesis == nil || len(f.Nodes) != len(genesis.origins) {
		return nil, errors.New("OIDC GraphOnly proof requires the exact signed genesis")
	}
	clients, token, closePublic, err := fixtureGraphOnlyPublicClients(f)
	if err != nil {
		return nil, err
	}
	defer closePublic()
	for i := range clients {
		capability, err := clients[i].GetReceiptCapability(ctx, fixtureGraphRequest(token, &pb.GetReceiptCapabilityRequest{}))
		if err != nil {
			return nil, fmt.Errorf("observe OIDC GraphOnly member %d Receipt capability: %w", i+1, err)
		}
		if capability.Msg.GetEnabled() || capability.Msg.GetPolicy() != nil || capability.Msg.GetEndpoint() != nil ||
			capability.Msg.GetServerNowUnixMs() != 0 || len(capability.Msg.GetSupportedMutations()) != 0 {
			return nil, fmt.Errorf("OIDC GraphOnly member %d disclosed Receipt state", i+1)
		}
		status, err := clients[i].GetReplicationStatus(ctx, fixtureGraphRequest(token, &pb.GetReplicationStatusRequest{}))
		if err != nil {
			return nil, fmt.Errorf("observe OIDC GraphOnly member %d replication identity: %w", i+1, err)
		}
		if !status.Msg.GetEnabled() || status.Msg.GetNodeId() != genesis.origins[i] || len(status.Msg.GetPeers()) != 2 {
			return nil, fmt.Errorf("OIDC GraphOnly member %d did not serve its enrolled Graph Origin and two peers", i+1)
		}
	}
	vertex := &pb.Vertex{Key: "oidc-graph-only:" + genesis.origins[0], Value: &pb.Vertex_String_{String_: "qualified"}}
	put, err := clients[0].PutVertex(ctx, fixtureGraphRequest(token, &pb.PutVertexRequest{Vertex: vertex}))
	if err != nil {
		return nil, fmt.Errorf("write OIDC GraphOnly proof Vertex: %w", err)
	}
	if put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		return nil, errors.New("OIDC GraphOnly proof Vertex was not applied")
	}
	for i, client := range clients {
		if err := waitFixtureGraphValue(ctx, client, token, vertex); err != nil {
			return nil, fmt.Errorf("GraphOnly member %d did not observe the proof Vertex: %w", i+1, err)
		}
	}

	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	var writer *pb.OriginState
	for i := range f.Nodes {
		status, err := fixtureGraphOnlyPeerStatus(ctx, f, (i+1)%len(f.Nodes), i, 0)
		if err != nil {
			return nil, fmt.Errorf("observe OIDC GraphOnly member %d private profile: %w", i+1, err)
		}
		origins := status.GetOrigins()
		if status.GetRequiredSnapshotFormat() != format || status.GetNamespaceFormat() != keyspace.Version ||
			hex.EncodeToString(status.GetSelfOrigin()) != genesis.origins[i] || len(origins) != 1 ||
			hex.EncodeToString(origins[0].GetOrigin()) != genesis.origins[0] || origins[0].GetLastSeq() == 0 || origins[0].GetLastHlc() == nil {
			return nil, fmt.Errorf("OIDC GraphOnly member %d returned an uncertified GraphOnly peer observation", i+1)
		}
		if writer != nil && !proto.Equal(writer, origins[0]) {
			return nil, fmt.Errorf("OIDC GraphOnly member %d did not converge on the original write frontier", i+1)
		}
		writer = origins[0]
	}
	return &fixtureGraphOnlyProof{
		CertificateSHA256: hex.EncodeToString(genesis.certificateSHA256[:]),
		RosterSHA256:      hex.EncodeToString(genesis.rosterSHA256[:]),
		Origins:           genesis.origins, SnapshotFormat: format.String(),
		PublicReceiptDisabled: true, GraphReplicated: true,
	}, nil
}

func fixtureGraphOnlyPublicClients(f fixture) ([graphFaultMembers]graphv1connect.LanternServiceClient, string, func(), error) {
	var clients [graphFaultMembers]graphv1connect.LanternServiceClient
	if len(f.Nodes) != len(clients) {
		return clients, "", nil, errors.New("OIDC GraphOnly public clients require the three original members")
	}
	raw, err := os.ReadFile(f.TokenFile)
	var tokens []string
	if err != nil || json.Unmarshal(raw, &tokens) != nil || len(tokens) == 0 {
		return clients, "", nil, errors.New("OIDC GraphOnly proof requires its scoped fixture credential")
	}
	defer clear(raw)
	if _, ok := security.MachineTokenDigest(tokens[0]); !ok {
		return clients, "", nil, errors.New("invalid OIDC GraphOnly fixture credential")
	}
	probes, err := newFixtureReadinessPoll(f, nil)
	if err != nil {
		return clients, "", nil, err
	}
	for i, node := range f.Nodes {
		clients[i] = graphv1connect.NewLanternServiceClient(probes.client, node.PublicOrigin)
	}
	return clients, tokens[0], probes.close, nil
}

func waitFixtureGraphValue(ctx context.Context, client graphv1connect.LanternServiceClient, token string, vertex *pb.Vertex) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		get, err := client.GetVertex(ctx, fixtureGraphRequest(token, &pb.GetVertexRequest{Key: vertex.Key}))
		if err == nil {
			if !proto.Equal(get.Msg.GetVertex(), vertex) {
				return errors.New("public Graph read returned a different Vertex")
			}
			return nil
		}
		if connect.CodeOf(err) != connect.CodeNotFound {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func fixtureGraphRequest[T any](token string, message *T) *connect.Request[T] {
	request := connect.NewRequest(message)
	request.Header().Set("Authorization", "Bearer "+token)
	return request
}

func fixtureGraphOnlyPeerStatus(ctx context.Context, f fixture, caller, responder, writer int) (*pb.PeerStatusResponse, error) {
	material, err := fixturePeerMaterial(f.Nodes[caller])
	if err != nil {
		return nil, err
	}
	certificate, err := tls.LoadX509KeyPair(material.CertFile, material.KeyFile)
	if err != nil {
		return nil, errors.New("cannot open fixture workload identity")
	}
	ca, err := os.ReadFile(material.CAFile)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("cannot open fixture workload trust root")
	}
	origin, err := hex.DecodeString(f.graphOnlyGenesis.origins[writer])
	if err != nil || len(origin) != 16 || bytes.Equal(origin, make([]byte, 16)) {
		return nil, errors.New("invalid fixture writer Origin")
	}
	peer := f.dataMembership.Members[responder]
	if peer.Origin != f.Nodes[responder].PeerOrigin {
		return nil, errors.New("fixture endpoint differs from the signed private peer")
	}
	transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{certificate},
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 0 {
				leaf := state.PeerCertificates[0]
				if len(leaf.URIs) == 1 && leaf.URIs[0].String() == peer.Identity && sha256.Sum256(leaf.RawSubjectPublicKeyInfo) == peer.SPKI {
					return nil
				}
			}
			return errors.New("unexpected fixture workload identity")
		},
	}}
	defer transport.CloseIdleConnections()
	client := graphv1connect.NewLanternReplicationServiceClient(&http.Client{Transport: transport, Timeout: time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return peerauth.ErrMembership }}, peer.Origin)
	request := connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: keyspace.Version, OriginScope: &pb.PeerStatusRequest_Origin{Origin: origin}})
	domain := f.dataMembership.Domain.Digest()
	request.Header().Set(peerauth.DomainHeader, hex.EncodeToString(domain[:]))
	response, err := client.PeerStatus(ctx, request)
	if err != nil {
		return nil, err
	}
	return response.Msg, nil
}
