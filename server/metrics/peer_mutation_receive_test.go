package metrics

import (
	"fmt"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestPeerMutationReceiveCollectorUsesOneSampleAndFixedLanes(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	m := New(reg, Options{})
	check := func(regularBytes, regularFrames, denseBytes, denseFrames, refused int) {
		t.Helper()
		want := fmt.Sprintf(`
# HELP lantern_peer_mutation_receive_active_frames Frames holding shared peer mutation receive slots, including frames waiting for or running Apply.
# TYPE lantern_peer_mutation_receive_active_frames gauge
lantern_peer_mutation_receive_active_frames{lane="dense"} %d
lantern_peer_mutation_receive_active_frames{lane="regular"} %d
# HELP lantern_peer_mutation_receive_decoded_logical_bytes Logical bytes charged by the shared peer mutation receive budget from protobuf decode through Apply. Excludes Connect transport buffers.
# TYPE lantern_peer_mutation_receive_decoded_logical_bytes gauge
lantern_peer_mutation_receive_decoded_logical_bytes{lane="dense"} %d
lantern_peer_mutation_receive_decoded_logical_bytes{lane="regular"} %d
# HELP lantern_peer_mutation_receive_refused_total Frames refused by the shared peer mutation receive budget before protobuf decode.
# TYPE lantern_peer_mutation_receive_refused_total counter
lantern_peer_mutation_receive_refused_total %d
`, denseFrames, regularFrames, denseBytes, regularBytes, refused)
		if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
			"lantern_peer_mutation_receive_active_frames",
			"lantern_peer_mutation_receive_decoded_logical_bytes",
			"lantern_peer_mutation_receive_refused_total",
		); err != nil {
			t.Fatal(err)
		}
	}
	m.BindPeerMutationReceiveSampler(nil)
	check(0, 0, 0, 0, 0)
	samples := 0
	active := true
	m.BindPeerMutationReceiveSampler(func() (int64, int, int64, uint64) {
		samples++
		if active {
			return 120, 2, 360, 7
		}
		return 0, 0, 0, 7
	})
	check(120, 2, 360, 1, 7)
	if samples != 1 {
		t.Fatalf("got %d samples for one scrape", samples)
	}
	active = false
	m.BindPeerMutationReceiveSampler(nil)
	check(0, 0, 0, 0, 7)
	if samples != 2 {
		t.Fatalf("got %d samples for two scrapes", samples)
	}
}

func TestPeerMutationWireCollectorUsesOneSampleAndFixedKinds(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	m := New(reg, Options{})
	calls := 0
	m.BindPeerMutationWireSampler(func() (uint64, uint64, uint64) {
		calls++
		return 120, 512, 4
	})
	want := `
# HELP lantern_peer_mutation_receive_wire_refused_total Private mutation stream envelopes refused before payload buffering by the shared wire capacity.
# TYPE lantern_peer_mutation_receive_wire_refused_total counter
lantern_peer_mutation_receive_wire_refused_total 4
# HELP lantern_peer_mutation_receive_wire_reserved_bytes Reserved Connect payload bytes including decompression allowance for private mutation streams.
# TYPE lantern_peer_mutation_receive_wire_reserved_bytes gauge
lantern_peer_mutation_receive_wire_reserved_bytes{kind="data"} 120
lantern_peer_mutation_receive_wire_reserved_bytes{kind="terminal"} 512
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"lantern_peer_mutation_receive_wire_refused_total",
		"lantern_peer_mutation_receive_wire_reserved_bytes",
	); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("sampled wire metrics %d times", calls)
	}
}
