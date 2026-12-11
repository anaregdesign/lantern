package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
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
)

// graphOnlyFault owns only the advertised private data endpoints. Every App
// retains its original public, authority and backend private listeners.
type graphOnlyFault struct {
	listeners []net.Listener
	relays    *receiptHADataRelays
	route     atomic.Uint32
}

type fixtureGraphOnlyFaultProof struct {
	DepartedOrigin        string `json:"departed_graph_origin"`
	AlternateOrigin       string `json:"alternate_graph_origin"`
	RejoinedOrigin        string `json:"rejoined_graph_origin"`
	IsolatedReceiverReady bool   `json:"isolated_receiver_public_ready"`
	IndependentWrite      bool   `json:"isolated_receiver_write_accepted"`
	AlternateRead         bool   `json:"alternate_served_departed_original"`
	IntactRejoin          bool   `json:"intact_receiver_rejoin"`
	DepartedOriginalSeq   uint64 `json:"departed_original_sequence"`
	ReceiverOriginalSeq   uint64 `json:"receiver_original_sequence"`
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
	return fault, ports, nil
}

func (f *graphOnlyFault) bindNodes(result *fixture) error {
	if len(result.Nodes) != graphFaultMembers || len(result.launches) != graphFaultMembers || len(f.listeners) != graphFaultMembers {
		return errors.New("GraphOnly fault needs three retained native and data relay listeners")
	}
	for i := range result.Nodes {
		node := &result.Nodes[i]
		node.Environment["LANTERN_PEER_LISTEN_ADDR"] = net.JoinHostPort("127.0.0.1", strconv.Itoa(result.launches[i].peer))
		node.Environment["LANTERN_PUMP_BACKOFF_MIN_MS"] = "50"
		node.Environment["LANTERN_PUMP_BACKOFF_MAX_MS"] = "200"
		node.Environment["LANTERN_ANTI_ENTROPY_INTERVAL_MS"] = "250"
	}
	return nil
}

func (f *graphOnlyFault) start(result fixture) error {
	var err error
	f.relays, err = newFixtureDataRelays(result, &receiptHAControl{}, f.listeners, f.allowed)
	if err != nil {
		return err
	}
	return f.relays.resume(result)
}

func (f *graphOnlyFault) close() {
	if f != nil {
		f.relays.close()
		for _, listener := range f.listeners {
			_ = listener.Close()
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
	}, nil
}
