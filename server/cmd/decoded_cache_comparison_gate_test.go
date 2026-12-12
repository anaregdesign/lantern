package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	cacheComparisonVertices = 32768
	cacheComparisonHot      = 12
	cacheComparisonCold     = 4
	cacheComparisonRate     = 150
	cacheComparisonWindow   = 30 * time.Second
)

// Both arms use the shipping public wire on independent databases with the
// same combined Tarp and Lantern cache limit.
func TestStandaloneGraphOnlyDecodedCacheComparison(t *testing.T) {
	if os.Getenv("LANTERN_TEST_NATIVE_DECODE_CACHE_COMPARISON") != "1" {
		t.Skip("set LANTERN_TEST_NATIVE_DECODE_CACHE_COMPARISON=1 for the equal-budget cache comparison")
	}
	binary := envelopeCLI(t)
	for _, arm := range []struct {
		name                string
		tarpMiB, lanternMiB int
	}{
		{name: "tarp", tarpMiB: 40},
		{name: "tarp-plus-lantern", tarpMiB: 36, lanternMiB: 4},
	} {
		t.Run(arm.name, func(t *testing.T) {
			settings, metrics := envelopeStandaloneSettings(t)
			settings["LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES"] = strconv.Itoa(arm.tarpMiB << 20)
			settings["LANTERN_GRAPH_VERTEX_DECODE_CACHE_BUDGET_BYTES"] = strconv.Itoa(arm.lanternMiB << 20)
			t.Logf("Cache comparison vertices=%d valueBytes=%d perRPC=%d-hot+%d-cold hotSet=%d offered=%d/s warmup=3s steady=2x%v workers=%d deadline=%v "+
				"outcomes=exact-bytes transport=h2c+Connect+protobuf graphCacheBudget=44MiB configuration=%v",
				cacheComparisonVertices, envelopeValueSize, cacheComparisonHot, cacheComparisonCold, envelopeHotSet,
				cacheComparisonRate, cacheComparisonWindow, envelopeWorkers, envelopeDeadline, settings)
			origin, pid, stop := launchStandaloneOFFCLI(t, binary, settings, 5*time.Minute)
			defer stop()
			httpClient := envelopeHTTPClient(t, 0)
			waitStandaloneOFFHealth(t, httpClient, origin)
			rpc := graphv1connect.NewLanternServiceClient(httpClient, origin)
			seedEnvelopeRing(t, rpc, cacheComparisonVertices)
			verifyDecodedCacheChanges(t, rpc)
			sample := func() map[string]uint64 { return sampleEnvelopeResources(t.Context(), metrics, pid) }
			before := sample()
			checkDecodeCacheBudgets(t, before, arm.tarpMiB, arm.lanternMiB)
			producers := []envelopeProducer{{
				name: "mixed-point-batch",
				rate: cacheComparisonRate,
				call: decodedCacheBatch(rpc),
			}}
			runEnvelopeWindow(t, "cache-warmup", 3*time.Second, false, producers, sample)
			runEnvelopeWindow(t, "cache-steady-1", cacheComparisonWindow, true, producers, sample)
			runEnvelopeWindow(t, "cache-steady-2", cacheComparisonWindow, true, producers, sample)
			after := sample()
			checkDecodeCacheBudgets(t, after, arm.tarpMiB, arm.lanternMiB)
			const hits = `lantern_vertex_decode_cache_events_total{event="hit"}`
			const misses = `lantern_vertex_decode_cache_events_total{event="miss"}`
			if arm.lanternMiB > 0 && (after[hits] <= before[hits] || after[misses] <= before[misses]) {
				t.Errorf("enabled decoded cache did not serve both hits and misses: %v", after)
			}
			if arm.lanternMiB == 0 && (after[hits] != 0 || after[misses] != 0) {
				t.Errorf("disabled decoded cache observed operations: %v", after)
			}
			t.Logf("DECODED_CACHE_COMPARISON_END %v", after)
		})
	}
}

func checkDecodeCacheBudgets(t *testing.T, sample map[string]uint64, tarpMiB, lanternMiB int) {
	t.Helper()
	const tree = `lantern_tarp_btree_memory_budget_bytes{store="graph"}`
	const values = `lantern_tarp_value_cache_limit_bytes{store="graph"}`
	const decoded = "lantern_vertex_decode_cache_limit_bytes"
	if sample[tree] != 4<<20 || sample[values] != uint64(tarpMiB)<<20 || sample[decoded] != uint64(lanternMiB)<<20 ||
		sample["lantern_vertex_decode_cache_used_bytes"] > sample[decoded] {
		t.Fatalf("measured Graph cache limits differ from the declared assignment: %v", sample)
	}
}

func decodedCacheBatch(rpc graphv1connect.LanternServiceClient) func(context.Context, int) error {
	zeroTail := make([]byte, envelopeValueSize-8)
	return func(ctx context.Context, slot int) error {
		const width = cacheComparisonHot + cacheComparisonCold
		keys := make([]string, 0, width)
		expected := make(map[string]uint64, width)
		for i := range width {
			index := (slot*cacheComparisonHot + i) % envelopeHotSet
			if i >= cacheComparisonHot {
				index = envelopeHotSet + (slot*cacheComparisonCold+i-cacheComparisonHot)%(cacheComparisonVertices-envelopeHotSet)
			}
			key := envelopeVertexKey(index)
			keys = append(keys, key)
			expected[key] = uint64(index)
		}
		reply, err := rpc.GetVertices(ctx, connect.NewRequest(&pb.GetVerticesRequest{Keys: keys}))
		if err != nil {
			return err
		}
		if len(reply.Msg.GetMissing()) != 0 || len(reply.Msg.GetVertices()) != width {
			return errors.New("point batch returned missing or excess Vertices")
		}
		for _, vertex := range reply.Msg.GetVertices() {
			index, found := expected[vertex.GetKey()]
			value := vertex.GetBytes()
			if !found || len(value) != envelopeValueSize || binary.BigEndian.Uint64(value) != index ||
				!bytes.Equal(value[8:], zeroTail) || vertex.GetExpiration() != nil {
				return errors.New("point batch returned a different Vertex")
			}
			delete(expected, vertex.GetKey())
		}
		return nil
	}
}

func verifyDecodedCacheChanges(t *testing.T, rpc graphv1connect.LanternServiceClient) {
	t.Helper()
	const key = "decode-cache-control"
	put := func(value string, expiry *timestamppb.Timestamp) {
		t.Helper()
		outcome, err := rpc.PutVertex(t.Context(), connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: expiry,
		}}))
		if err != nil || outcome.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("write cache control value: %v, %v", outcome, err)
		}
	}
	get := func(ctx context.Context) (*connect.Response[pb.GetVertexResponse], error) {
		return rpc.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: key}))
	}
	read := func(want string) {
		t.Helper()
		got, err := get(t.Context())
		if err != nil || got.Msg.GetVertex().GetString_() != want {
			t.Fatalf("cache control read want=%q: %v, %v", want, got, err)
		}
	}
	put("before update", nil)
	read("before update")
	read("before update")
	put("after update", nil)
	read("after update")
	deleted, err := rpc.DeleteVertex(t.Context(), connect.NewRequest(&pb.DeleteVertexRequest{Key: key}))
	if err != nil || !deleted.Msg.GetExisted() {
		t.Fatalf("cache control delete: %v, %v", deleted, err)
	}
	if _, err := get(t.Context()); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("cache control read after Delete: %v", err)
	}
	expires := time.Now().Add(time.Second)
	put("with deadline", timestamppb.New(expires))
	read("with deadline")
	read("with deadline")
	ctx, cancel := context.WithDeadline(t.Context(), expires.Add(time.Second))
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := get(ctx); connect.CodeOf(err) == connect.CodeNotFound {
			return
		} else if err != nil {
			t.Fatalf("cache control read through expiry: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("cache control Vertex remained visible beyond its deadline")
		case <-ticker.C:
		}
	}
}
