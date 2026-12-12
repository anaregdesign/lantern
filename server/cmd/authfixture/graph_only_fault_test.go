package main

import (
	"testing"

	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

func TestGraphOnlyFaultRoutesOnlyData(t *testing.T) {
	fault := &graphOnlyFault{}
	for _, stage := range []struct {
		route         graphOnlyDataRoute
		survivingPair [2]int
		isolated      int
		together      bool
	}{
		{graphOnlyDataConnected, [2]int{graphFaultFirstDonor, graphFaultAlternate}, graphFaultReceiver, true},
		{graphOnlyDataLagged, [2]int{graphFaultFirstDonor, graphFaultAlternate}, graphFaultReceiver, false},
		{graphOnlyDataPartitioned, [2]int{graphFaultFirstDonor, graphFaultAlternate}, graphFaultReceiver, false},
		{graphOnlyDataRejoined, [2]int{graphFaultAlternate, graphFaultReceiver}, graphFaultFirstDonor, false},
	} {
		fault.route.Store(uint32(stage.route))
		for _, path := range []string{graphv1connect.LanternReplicationServicePeerStatusProcedure,
			graphv1connect.LanternReplicationServiceSubscribeProcedure, graphv1connect.LanternReplicationServiceSnapshotProcedure,
			graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure} {
			left, right := stage.survivingPair[0], stage.survivingPair[1]
			connected := stage.together || stage.route == graphOnlyDataLagged && path == graphv1connect.LanternReplicationServicePeerStatusProcedure
			if !fault.allowed(left, right, path) || !fault.allowed(right, left, path) ||
				fault.allowed(left, stage.isolated, path) != connected || fault.allowed(stage.isolated, right, path) != connected {
				t.Fatalf("route %d with %s did not preserve the surviving pair and cut both isolated directions", stage.route, path)
			}
		}
		if fault.allowed(stage.survivingPair[0], stage.survivingPair[1], "/grpc.health.v1.Health/Check") ||
			fault.allowed(stage.survivingPair[0], stage.survivingPair[1], graphv1connect.LanternServiceGetVertexProcedure) {
			t.Fatalf("route %d accepted a public procedure on the private data relay", stage.route)
		}
	}
}

func TestGraphOnlyFaultLagRecoveryUsesSelectedResponder(t *testing.T) {
	fault := &graphOnlyFault{}
	fault.route.Store(uint32(graphOnlyDataLagRecovery))
	for caller := range graphFaultMembers {
		for responder := range graphFaultMembers {
			if caller == responder {
				continue
			}
			if !fault.allowed(caller, responder, graphv1connect.LanternReplicationServicePeerStatusProcedure) {
				t.Fatalf("recovery hid signed peer status %d → %d", caller, responder)
			}
			want := caller != graphFaultReceiver && responder != graphFaultReceiver || caller == graphFaultReceiver && responder == graphFaultFirstDonor
			for _, path := range []string{graphv1connect.LanternReplicationServiceSubscribeProcedure,
				graphv1connect.LanternReplicationServiceSnapshotProcedure, graphv1connect.LanternNativeResumeServiceSubscribeWithResumeProcedure} {
				if fault.allowed(caller, responder, path) != want {
					t.Fatalf("recovery route %d → %d for %s, want allowed=%v", caller, responder, path, want)
				}
			}
		}
	}
}
