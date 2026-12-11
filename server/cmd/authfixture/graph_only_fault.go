package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"
)

const (
	graphFaultFirstDonor = iota
	graphFaultAlternate
	graphFaultReceiver
	graphFaultMembers
)

type graphOnlyDataRoute uint32

const (
	graphOnlyDataConnected graphOnlyDataRoute = iota
	graphOnlyDataPartitioned
	graphOnlyDataRejoined
	graphOnlyDataLagged
	graphOnlyDataLagRecovery
)

const graphFaultLagLimit = 1

// graphOnlyFault owns the advertised private data endpoints and temporarily
// reserves the receiver's metrics endpoint until the App binds it.
type graphOnlyFault struct {
	listeners []net.Listener
	metrics   net.Listener
	relays    *receiptHADataRelays
	route     atomic.Uint32
}

type fixtureGraphOnlyFaultProof struct {
	DepartedOrigin        string                   `json:"departed_graph_origin"`
	AlternateOrigin       string                   `json:"alternate_graph_origin"`
	RejoinedOrigin        string                   `json:"rejoined_graph_origin"`
	IsolatedReceiverReady bool                     `json:"isolated_receiver_public_ready"`
	IndependentWrite      bool                     `json:"isolated_receiver_write_accepted"`
	AlternateRead         bool                     `json:"alternate_served_departed_original"`
	IntactRejoin          bool                     `json:"intact_receiver_rejoin"`
	DepartedOriginalSeq   uint64                   `json:"departed_original_sequence"`
	ReceiverOriginalSeq   uint64                   `json:"receiver_original_sequence"`
	LagRouting            fixtureGraphOnlyLagProof `json:"lag_routing"`
}

type fixtureGraphOnlyLagProof struct {
	ReceiverOrigin    string                     `json:"receiver_graph_origin"`
	ResponderOrigin   string                     `json:"recovery_responder_graph_origin"`
	MaxLag            uint64                     `json:"max_replication_lag"`
	LagAtLimit        uint64                     `json:"lag_while_routable"`
	LagWithdrawn      uint64                     `json:"lag_when_routing_withdrawn"`
	LagRecovered      uint64                     `json:"lag_after_recovery"`
	RecoveredSeq      uint64                     `json:"recovered_original_sequence"`
	DirectRead        bool                       `json:"authorized_direct_read_while_not_routable"`
	Writes            []fixtureGraphOnlyLagWrite `json:"acknowledged_writes"`
	FaultToLimitMS    int64                      `json:"fault_to_limit_observation_ms"`
	FaultToRefusalMS  int64                      `json:"fault_to_routing_withdrawal_ms"`
	RecoveryToReadyMS int64                      `json:"recovery_open_to_ready_ms"`
}

type fixtureGraphOnlyLagWrite struct {
	Key            string `json:"key"`
	Outcome        string `json:"put_outcome"`
	OriginSequence uint64 `json:"origin_sequence"`
}

func reserveGraphOnlyFault(ctx context.Context) (_ *graphOnlyFault, ports []int, err error) {
	fault := &graphOnlyFault{}
	defer func() {
		if err != nil {
			fault.close()
		}
	}()
	for range graphFaultMembers {
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		fault.listeners = append(fault.listeners, listener)
		ports = append(ports, listener.Addr().(*net.TCPAddr).Port)
	}
	fault.metrics, err = (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	return fault, ports, nil
}

func (f *graphOnlyFault) bindNodes(result *fixture) error {
	if len(result.Nodes) != graphFaultMembers || len(result.launches) != graphFaultMembers || len(f.listeners) != graphFaultMembers || f.metrics == nil {
		return errors.New("GraphOnly fault needs three retained native and data relay listeners")
	}
	for i := range result.Nodes {
		node := &result.Nodes[i]
		node.Environment["LANTERN_PEER_LISTEN_ADDR"] = net.JoinHostPort("127.0.0.1", strconv.Itoa(result.launches[i].peer))
		node.Environment["LANTERN_PUMP_BACKOFF_MIN_MS"] = "50"
		node.Environment["LANTERN_PUMP_BACKOFF_MAX_MS"] = "200"
		node.Environment["LANTERN_ANTI_ENTROPY_INTERVAL_MS"] = "250"
	}
	receiver := result.Nodes[graphFaultReceiver]
	receiver.Environment["LANTERN_METRICS_ADDR"] = f.metrics.Addr().String()
	receiver.Environment["LANTERN_MAX_REPLICATION_LAG"] = strconv.Itoa(graphFaultLagLimit)
	return nil
}

func (f *graphOnlyFault) start(result fixture) error {
	var err error
	f.relays, err = newFixtureDataRelays(result, &receiptHAControl{}, f.listeners, f.allowed)
	if err != nil {
		return err
	}
	if err := f.relays.resume(result); err != nil {
		return err
	}
	// The metrics listener follows ordinary App binding. Release the reserved
	// loopback port at the last point before the fixture configures the Apps.
	err = f.metrics.Close()
	f.metrics = nil
	return err
}

func (f *graphOnlyFault) close() {
	if f != nil {
		f.relays.close()
		for _, listener := range f.listeners {
			_ = listener.Close()
		}
		if f.metrics != nil {
			_ = f.metrics.Close()
		}
	}
}

func (f *graphOnlyFault) allowed(caller, responder int, path string) bool {
	if !fixtureDataProcedure(path) {
		return false
	}
	switch graphOnlyDataRoute(f.route.Load()) {
	case graphOnlyDataConnected:
		return true
	case graphOnlyDataPartitioned:
		return caller != graphFaultReceiver && responder != graphFaultReceiver
	case graphOnlyDataRejoined:
		return caller != graphFaultFirstDonor && responder != graphFaultFirstDonor
	case graphOnlyDataLagged:
		return caller != graphFaultReceiver && responder != graphFaultReceiver || path == graphv1connect.LanternReplicationServicePeerStatusProcedure
	case graphOnlyDataLagRecovery:
		return caller != graphFaultReceiver && responder != graphFaultReceiver || path == graphv1connect.LanternReplicationServicePeerStatusProcedure ||
			caller == graphFaultReceiver && responder == graphFaultFirstDonor
	default:
		return false
	}
}

func (f *graphOnlyFault) routeData(result fixture, route graphOnlyDataRoute) error {
	// Changing a routing predicate alone leaves already-admitted HTTP/2
	// streams alive. Drain them before enabling the next data topology.
	f.relays.pause()
	f.route.Store(uint32(route))
	return f.relays.resume(result)
}

func proveOIDCGraphOnlyFault(ctx context.Context, f fixture, children []*fixtureProcess) (*fixtureGraphOnlyFaultProof, error) {
	const first, alternate, receiver = graphFaultFirstDonor, graphFaultAlternate, graphFaultReceiver
	if f.GraphOnlyProof == nil || f.graphOnlyFault == nil || len(children) != graphFaultMembers {
		return nil, errors.New("GraphOnly fault requires the certified three-member warm state")
	}
	client, token, closePublic, err := fixtureGraphOnlyPublicClients(f)
	if err != nil {
		return nil, err
	}
	defer closePublic()
	ready := func(indices ...int) error {
		subset := f
		subset.Nodes = make([]fixtureNode, 0, len(indices))
		processes := make([]*fixtureProcess, 0, len(indices))
		for _, index := range indices {
			subset.Nodes = append(subset.Nodes, f.Nodes[index])
			processes = append(processes, children[index])
		}
		return waitFixtureReady(ctx, subset, processes)
	}
	put := func(index int, vertex *pb.Vertex) error {
		got, err := client[index].PutVertex(ctx, fixtureGraphRequest(token, &pb.PutVertexRequest{Vertex: vertex}))
		if err == nil && got.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			err = errors.New("public Graph put did not apply")
		}
		return err
	}
	checkMissing := func(index int, vertex *pb.Vertex) error {
		_, err := client[index].GetVertex(ctx, fixtureGraphRequest(token, &pb.GetVertexRequest{Key: vertex.Key}))
		if connect.CodeOf(err) != connect.CodeNotFound {
			return fmt.Errorf("isolated data became visible or public reads stopped serving: %v", err)
		}
		return nil
	}
	waitValue := func(index int, vertex *pb.Vertex) error {
		return waitFixtureGraphValue(ctx, client[index], token, vertex)
	}
	checkFrontier := func(caller, responder, author int) (*pb.OriginState, error) {
		return fixtureGraphOnlyFaultFrontier(ctx, f, caller, responder, author)
	}

	lagRouting, err := proveOIDCGraphOnlyLagRouting(ctx, f, client, token)
	if err != nil {
		return nil, fmt.Errorf("observe GraphOnly lag routing: %w", err)
	}
	if err := f.graphOnlyFault.routeData(f, graphOnlyDataPartitioned); err != nil {
		return nil, err
	}
	for _, direction := range [][2]int{{receiver, first}, {first, receiver}, {receiver, alternate}, {alternate, receiver}} {
		if _, err := fixtureGraphOnlyPeerStatus(ctx, f, direction[0], direction[1], first); connect.CodeOf(err) != connect.CodeUnavailable {
			return nil, fmt.Errorf("private data partition did not block %v: %v", direction, err)
		}
	}
	if err := ready(first, alternate, receiver); err != nil {
		return nil, fmt.Errorf("public authority did not remain ready during its data partition: %w", err)
	}
	vertex := func(suffix, value string) *pb.Vertex {
		return &pb.Vertex{Key: "oidc-graph-fault:" + f.GraphOnlyProof.Origins[receiver] + "/" + suffix, Value: &pb.Vertex_String_{String_: value}}
	}
	departedWrite := vertex("departed", "Original from first donor")
	isolatedWrite := vertex("isolated", "Original from isolated receiver")
	alternateWrite := vertex("alternate", "Original after first donor stopped")
	if err := put(first, departedWrite); err != nil {
		return nil, err
	}
	if err := put(receiver, isolatedWrite); err != nil {
		return nil, err
	}
	if err := waitValue(alternate, departedWrite); err != nil {
		return nil, err
	}
	if err := waitValue(receiver, isolatedWrite); err != nil {
		return nil, err
	}
	if err := errors.Join(checkMissing(receiver, departedWrite), checkMissing(alternate, isolatedWrite)); err != nil {
		return nil, err
	}
	firstCut, err := checkFrontier(alternate, first, first)
	if err != nil {
		return nil, err
	}
	alternateCut, err := checkFrontier(first, alternate, first)
	if err != nil || !proto.Equal(alternateCut, firstCut) {
		return nil, errors.Join(errors.New("alternate did not retain the first donor's exact Origin point"), err)
	}

	stop, cancel := context.WithTimeout(ctx, 12*time.Second)
	err = f.launches[first].orderlyStop(stop)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("first donor did not depart cleanly: %w", err)
	}
	if err := ready(alternate, receiver); err != nil {
		return nil, fmt.Errorf("surviving OIDC quorum did not serve after donor departure: %w", err)
	}
	if err := put(alternate, alternateWrite); err != nil {
		return nil, err
	}
	if err := checkMissing(receiver, alternateWrite); err != nil {
		return nil, err
	}
	if err := f.graphOnlyFault.routeData(f, graphOnlyDataRejoined); err != nil {
		return nil, err
	}
	warm := &pb.Vertex{Key: "oidc-graph-only:" + f.GraphOnlyProof.Origins[first], Value: &pb.Vertex_String_{String_: "qualified"}}
	for _, value := range []*pb.Vertex{warm, departedWrite, isolatedWrite, alternateWrite} {
		if err := waitValue(receiver, value); err != nil {
			return nil, err
		}
	}
	if err := waitValue(alternate, isolatedWrite); err != nil {
		return nil, err
	}
	recovered, err := checkFrontier(alternate, receiver, first)
	if err != nil || !proto.Equal(recovered, firstCut) {
		return nil, errors.Join(errors.New("intact receiver did not recover the departed donor's exact Origin point"), err)
	}
	isolatedCut, err := checkFrontier(alternate, receiver, receiver)
	if err != nil {
		return nil, err
	}
	relayedCut, err := checkFrontier(receiver, alternate, receiver)
	if err != nil || !proto.Equal(relayedCut, isolatedCut) {
		return nil, errors.Join(errors.New("alternate did not receive the isolated receiver's exact Original after rejoin"), err)
	}
	if err := ready(alternate, receiver); err != nil {
		return nil, err
	}
	return &fixtureGraphOnlyFaultProof{
		DepartedOrigin: f.GraphOnlyProof.Origins[first], AlternateOrigin: f.GraphOnlyProof.Origins[alternate], RejoinedOrigin: f.GraphOnlyProof.Origins[receiver],
		IsolatedReceiverReady: true, IndependentWrite: true, AlternateRead: true, IntactRejoin: true,
		DepartedOriginalSeq: firstCut.GetLastSeq(), ReceiverOriginalSeq: isolatedCut.GetLastSeq(),
		LagRouting: lagRouting,
	}, nil
}

func fixtureGraphOnlyFaultFrontier(ctx context.Context, f fixture, caller, responder, author int) (*pb.OriginState, error) {
	status, err := fixtureGraphOnlyPeerStatus(ctx, f, caller, responder, author)
	if err != nil {
		return nil, err
	}
	if got := status.GetOrigins(); len(got) == 1 && got[0].GetLastSeq() != 0 && got[0].GetLastHlc() != nil &&
		hex.EncodeToString(got[0].GetOrigin()) == f.GraphOnlyProof.Origins[author] &&
		hex.EncodeToString(status.GetSelfOrigin()) == f.GraphOnlyProof.Origins[responder] &&
		status.GetRequiredSnapshotFormat() == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 && status.GetNamespaceFormat() == keyspace.Version {
		return got[0], nil
	}
	return nil, errors.New("signed workload did not answer the exact GraphOnly Origin scope")
}

func proveOIDCGraphOnlyLagRouting(ctx context.Context, f fixture, clients [graphFaultMembers]graphv1connect.LanternServiceClient, token string) (fixtureGraphOnlyLagProof, error) {
	const writer, observer, receiver = graphFaultFirstDonor, graphFaultAlternate, graphFaultReceiver
	var proof fixtureGraphOnlyLagProof
	initial, err := fixtureGraphOnlyFaultFrontier(ctx, f, observer, receiver, writer)
	if err != nil {
		return proof, err
	}
	probes, err := newFixtureReadinessPoll(f, nil)
	if err != nil {
		return proof, err
	}
	defer probes.close()
	metrics := "http://" + f.Nodes[receiver].Environment["LANTERN_METRICS_ADDR"]
	health := grpchealth.NewClient(probes.client, f.Nodes[receiver].PublicOrigin)
	writerPeer, writerOrigin := f.Nodes[writer].PeerOrigin, f.GraphOnlyProof.Origins[writer]
	checkRoute := func(gap uint64) error {
		wantHealth, wantHTTP := grpchealth.StatusServing, http.StatusOK
		if gap > graphFaultLagLimit {
			wantHealth, wantHTTP = grpchealth.StatusNotServing, http.StatusServiceUnavailable
		}
		return waitFixtureGraphOnlyObservation(ctx, func() error {
			observed, err := fixtureGraphOnlyLag(ctx, probes.client, metrics, writerPeer, writerOrigin)
			if err != nil || observed != float64(gap) {
				return fmt.Errorf("received lag %v, want %d: %v", observed, gap, err)
			}
			status, err := health.Check(ctx, &grpchealth.CheckRequest{})
			if err != nil || status.Status != wantHealth {
				return fmt.Errorf("Health for lag %d: %v, %v", gap, status, err)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, metrics+"/readyz", nil)
			if err != nil {
				return err
			}
			reply, err := probes.client.Do(req)
			if err != nil {
				return err
			}
			defer reply.Body.Close()
			if reply.StatusCode != wantHTTP {
				return fmt.Errorf("readyz for lag %d: HTTP %d, want %d", gap, reply.StatusCode, wantHTTP)
			}
			return nil
		})
	}
	if err := checkRoute(0); err != nil {
		return proof, err
	}
	faultStarted := time.Now()
	if err := f.graphOnlyFault.routeData(f, graphOnlyDataLagged); err != nil {
		return proof, err
	}
	var latest *pb.OriginState
	var withheld []*pb.Vertex
	for seq, phase := range []string{"at-limit", "above-limit"} {
		vertex := &pb.Vertex{Key: "oidc-graph-fault:" + f.GraphOnlyProof.Origins[receiver] + "/lag-" + phase,
			Value: &pb.Vertex_String_{String_: "withheld at " + phase}}
		put, err := clients[writer].PutVertex(ctx, fixtureGraphRequest(token, &pb.PutVertexRequest{Vertex: vertex}))
		if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			return proof, fmt.Errorf("writer did not acknowledge lag phase %s: %v", phase, err)
		}
		withheld = append(withheld, vertex)
		gap := uint64(seq + 1)
		latest, err = fixtureGraphOnlyFaultFrontier(ctx, f, receiver, writer, writer)
		if err != nil || latest.GetLastSeq() != initial.GetLastSeq()+gap {
			return proof, errors.Join(errors.New("lagging receiver could not observe the exact signed writer frontier"), err)
		}
		proof.Writes = append(proof.Writes, fixtureGraphOnlyLagWrite{Key: vertex.GetKey(), Outcome: put.Msg.GetOutcome().String(), OriginSequence: latest.GetLastSeq()})
		if err := checkRoute(gap); err != nil {
			return proof, err
		}
		if gap == graphFaultLagLimit {
			proof.FaultToLimitMS = time.Since(faultStarted).Milliseconds()
		} else {
			proof.FaultToRefusalMS = time.Since(faultStarted).Milliseconds()
		}
		if _, err := clients[receiver].GetVertex(ctx, fixtureGraphRequest(token, &pb.GetVertexRequest{Key: vertex.GetKey()})); connect.CodeOf(err) != connect.CodeNotFound {
			return proof, fmt.Errorf("receiver did not independently serve the missing lag write at gap %d: %v", gap, err)
		}
	}
	warm := &pb.Vertex{Key: "oidc-graph-only:" + writerOrigin, Value: &pb.Vertex_String_{String_: "qualified"}}
	if err := waitFixtureGraphValue(ctx, clients[receiver], token, warm); err != nil {
		return proof, fmt.Errorf("routing withdrawal blocked authorized direct read: %w", err)
	}
	for _, value := range withheld {
		if err := waitFixtureGraphValue(ctx, clients[writer], token, value); err != nil {
			return proof, fmt.Errorf("selected recovery responder lost its acknowledged value: %w", err)
		}
	}
	if err := waitFixtureGraphValue(ctx, clients[observer], token, withheld[len(withheld)-1]); err != nil {
		return proof, fmt.Errorf("healthy peer did not receive the writer's live value: %w", err)
	}
	local, err := fixtureGraphOnlyFaultFrontier(ctx, f, observer, receiver, writer)
	if err != nil || !proto.Equal(local, initial) {
		return proof, errors.Join(errors.New("lagged receiver changed its original certified writer frontier"), err)
	}
	recoveryStarted := time.Now()
	if err := f.graphOnlyFault.routeData(f, graphOnlyDataLagRecovery); err != nil {
		return proof, err
	}
	for _, value := range withheld {
		if err := waitFixtureGraphValue(ctx, clients[receiver], token, value); err != nil {
			return proof, fmt.Errorf("receiver did not recover exact withheld value: %w", err)
		}
	}
	local, err = fixtureGraphOnlyFaultFrontier(ctx, f, observer, receiver, writer)
	if err != nil || !proto.Equal(local, latest) {
		return proof, errors.Join(errors.New("recovered receiver did not retain the signed writer's exact Origin point"), err)
	}
	if err := checkRoute(0); err != nil {
		return proof, err
	}
	proof.RecoveryToReadyMS = time.Since(recoveryStarted).Milliseconds()
	proof.ReceiverOrigin, proof.ResponderOrigin = f.GraphOnlyProof.Origins[receiver], writerOrigin
	proof.MaxLag, proof.LagAtLimit, proof.LagWithdrawn = graphFaultLagLimit, graphFaultLagLimit, graphFaultLagLimit+1
	proof.RecoveredSeq, proof.DirectRead = latest.GetLastSeq(), true
	return proof, nil
}

func waitFixtureGraphOnlyObservation(ctx context.Context, observe func() error) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := observe()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-ticker.C:
		}
	}
}

func fixtureGraphOnlyLag(ctx context.Context, client *http.Client, metrics, peer, origin string) (float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metrics+"/metrics", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "text/plain; version=0.0.4")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("receiver metrics HTTP %d", resp.StatusCode)
	}
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return 0, errors.New("receiver metrics exceed the fixture scrape bound or were interrupted")
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(raw))
	if err != nil {
		return 0, fmt.Errorf("decode receiver metrics: %w", err)
	}
	var gauge *float64
	for _, metric := range families["lantern_replication_lag_seq"].GetMetric() {
		var peerLabel, originLabel string
		for _, label := range metric.GetLabel() {
			switch label.GetName() {
			case "peer":
				peerLabel = label.GetValue()
			case "origin":
				originLabel = label.GetValue()
			}
		}
		if peerLabel == peer && originLabel == origin {
			value := metric.GetGauge()
			if gauge != nil || value == nil || value.Value == nil {
				return 0, errors.New("receiver exposed ambiguous signed-peer lag")
			}
			gauge = value.Value
		}
	}
	if gauge == nil {
		return 0, errors.New("receiver has no lag sample for the exact signed peer and Origin")
	}
	return *gauge, nil
}
