package metrics

import (
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestTarpStorageCollectorUsesOneSampleAndFixedLabels(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	collector := newTarpStorageCollector()
	reg.MustRegister(collector)
	m := &DomainMetrics{tarpStorage: collector}
	count := 0
	m.BindTarpStorageSampler(func() (tarpstorage.Observation, tarpstorage.Observation) {
		count++
		return tarpstorage.Observation{
			Open: true, BTreeMemoryBudgetBytes: 123, PinnedRetiredDataBytes: 456, GraphReadViews: 3, GraphPinnedGenerations: 2,
			GraphQueryReadViews: 2, GraphRetiredQueryReadViews: 1,
			Engine:                         tarp.Stats{ValueCache: tarp.ValueCacheStats{UsedBytes: 789, Hits: 5}},
			GraphOldestPinnedGenerationAge: 1500 * time.Millisecond,
			GraphRetiredReadViews:          2, GraphRetiredPinnedGenerations: 1, GraphOldestRetiredPinAge: 1250 * time.Millisecond,
			GraphSnapshotGenerationReservations: 1,
			GraphRowRunOpenFiles:                2, GraphRowRunEncodedBytes: 120, GraphRowRunPeakOpenFiles: 4, GraphRowRunPeakEncodedBytes: 321,
			GraphScratchVolumeAccountedBytes: 420, GraphScratchVolumeRefusals: 3,

			GraphSourceRetirementPendingPairs: 17, GraphSourceRetirementPendingEncodedBytes: 2200,
		}, tarpstorage.Observation{}
	})
	families, err := reg.Gather()
	if err != nil || count != 1 || len(families) != len(collector.stats)+len(collector.graphStats)+3 {
		t.Fatalf("families=%d, samples=%d, err=%v", len(families), count, err)
	}
	seen := make(map[string]float64)
	for _, family := range families {
		for _, metric := range family.Metric {
			if len(metric.Label) != 1 || metric.Label[0].GetName() != "store" {
				t.Fatalf("unexpected labels for %s: %v", family.GetName(), metric.Label)
			}
			store := metric.Label[0].GetValue()
			if store != "graph" && (store != "search" || family.GetName() != "lantern_tarp_store_open") {
				t.Fatalf("unexpected metric %s for %s", family.GetName(), store)
			}
			switch family.GetType() {
			case dto.MetricType_COUNTER:
				seen[family.GetName()+"/"+store] = metric.GetCounter().GetValue()
			case dto.MetricType_GAUGE:
				seen[family.GetName()+"/"+store] = metric.GetGauge().GetValue()
			default:
				t.Fatalf("unexpected type for %s: %s", family.GetName(), family.GetType())
			}
		}
	}
	for key, want := range map[string]float64{
		"lantern_tarp_store_open/graph": 1, "lantern_tarp_store_open/search": 0,
		"lantern_tarp_btree_memory_budget_bytes/graph":                  123,
		"lantern_tarp_pinned_retired_data_bytes/graph":                  456,
		"lantern_tarp_value_cache_used_bytes/graph":                     789,
		"lantern_tarp_value_cache_hits_total/graph":                     5,
		"lantern_tarp_graph_read_views/graph":                           3,
		"lantern_tarp_graph_query_read_views/graph":                     2,
		"lantern_tarp_graph_pinned_generations/graph":                   2,
		"lantern_tarp_graph_oldest_pinned_generation_age_seconds/graph": 1.5,
		"lantern_tarp_graph_retired_read_views/graph":                   2,
		"lantern_tarp_graph_retired_query_read_views/graph":             1,
		"lantern_tarp_graph_retired_pinned_generations/graph":           1,
		"lantern_tarp_graph_oldest_retired_pin_age_seconds/graph":       1.25,
		"lantern_tarp_graph_snapshot_generation_reservations/graph":     1,
		"lantern_tarp_graph_row_run_open_files/graph":                   2,
		"lantern_tarp_graph_row_run_encoded_bytes/graph":                120,
		"lantern_tarp_graph_row_run_peak_open_files/graph":              4,
		"lantern_tarp_graph_row_run_peak_encoded_bytes/graph":           321,
		"lantern_tarp_graph_scratch_volume_accounted_bytes/graph":       420,
		"lantern_tarp_graph_scratch_volume_refusals_total/graph":        3,

		"lantern_tarp_graph_source_retirement_pending_pairs/graph":         17,
		"lantern_tarp_graph_source_retirement_pending_encoded_bytes/graph": 2200,
	} {
		if got, ok := seen[key]; !ok || got != want {
			t.Errorf("%s = %g (present=%t), want %g", key, got, ok, want)
		}
	}
}

func TestTarpStorageCollectorUsesEachStoreDataAndCleanerSample(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	collector := newTarpStorageCollector()
	reg.MustRegister(collector)
	m := &DomainMetrics{tarpStorage: collector}
	samples := 0
	m.BindTarpStorageSampler(func() (tarpstorage.Observation, tarpstorage.Observation) {
		samples++
		return tarpstorage.Observation{
			Open: true, Engine: tarp.Stats{ObsoletePutBytes: 41, TombstoneBytes: 42},
			PendingReclaimDataBytes: 43, PinnedReclaimDataBytes: 44, PinnedRetiredDataBytes: 45,
		}, tarpstorage.Observation{
			Open: true, Engine: tarp.Stats{ObsoletePutBytes: 51, TombstoneBytes: 52},
			PendingReclaimDataBytes: 53, PinnedReclaimDataBytes: 54, PinnedRetiredDataBytes: 55,
		}
	})
	families, err := reg.Gather()
	if err != nil || samples != 1 {
		t.Fatalf("samples=%d, err=%v", samples, err)
	}
	want := map[string]map[string]float64{
		"lantern_tarp_obsolete_put_bytes":                     {"graph": 41, "search": 51},
		"lantern_tarp_tombstone_bytes":                        {"graph": 42, "search": 52},
		"lantern_tarp_pending_reclaim_data_bytes":             {"graph": 43, "search": 53},
		"lantern_tarp_pinned_reclaim_data_bytes":              {"graph": 44, "search": 54},
		"lantern_tarp_pinned_retired_data_bytes":              {"graph": 45, "search": 55},
		"lantern_tarp_graph_snapshot_generation_reservations": {"graph": 0},

		"lantern_tarp_graph_source_retirement_pending_pairs":         {"graph": 0},
		"lantern_tarp_graph_source_retirement_pending_encoded_bytes": {"graph": 0},
	}
	for _, family := range families {
		expected, ok := want[family.GetName()]
		if !ok {
			continue
		}
		if family.GetType() != dto.MetricType_GAUGE || len(family.Metric) != len(expected) {
			t.Fatalf("%s: unexpected series %v", family.GetName(), family)
		}
		for _, metric := range family.Metric {
			if len(metric.Label) != 1 || metric.Label[0].GetName() != "store" {
				t.Fatalf("%s: unexpected labels %v", family.GetName(), metric.Label)
			}
			store := metric.Label[0].GetValue()
			if value, ok := expected[store]; !ok || metric.GetGauge().GetValue() != value {
				t.Fatalf("%s for %s = %g, want %g", family.GetName(), store, metric.GetGauge().GetValue(), value)
			}
			delete(expected, store)
		}
		delete(want, family.GetName())
	}
	if len(want) != 0 {
		t.Fatalf("missing DATA lifecycle gauges: %v", want)
	}
}
