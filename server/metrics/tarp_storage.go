package metrics

import (
	"sync/atomic"

	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/prometheus/client_golang/prometheus"
)

type tarpStorageSampler func() (graph, search tarpstorage.Observation)

type tarpStorageCollector struct {
	sample             atomic.Pointer[tarpStorageSampler]
	open               *prometheus.Desc
	stats              []tarpStorageMetric
	graphStats         []tarpStorageMetric
	graphPinAge        *prometheus.Desc
	retiredGraphPinAge *prometheus.Desc
}

type tarpStorageMetric struct {
	desc  *prometheus.Desc
	kind  prometheus.ValueType
	value func(tarpstorage.Observation) uint64
}

func newTarpStorageCollector() *tarpStorageCollector {
	desc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("lantern_tarp_"+name, help, []string{"store"}, nil)
	}
	gauge := func(name, help string, value func(tarpstorage.Observation) uint64) tarpStorageMetric {
		return tarpStorageMetric{desc(name, help), prometheus.GaugeValue, value}
	}
	counter := func(name, help string, value func(tarpstorage.Observation) uint64) tarpStorageMetric {
		return tarpStorageMetric{desc(name, help), prometheus.CounterValue, value}
	}
	return &tarpStorageCollector{
		open:               desc("store_open", "Whether the serving runtime owns an open Tarp handle for this store. Search can open before its index serves queries."),
		graphPinAge:        desc("graph_oldest_pinned_generation_age_seconds", "Elapsed time since the oldest continuously pinned GraphStore physical generation acquired its first view. Zero when no GraphStore views are open."),
		retiredGraphPinAge: desc("graph_oldest_retired_pin_age_seconds", "Elapsed time since the oldest continuously pinned retired GraphStore generation acquired its first view. Zero when no retired generation is pinned."),
		graphStats: []tarpStorageMetric{
			gauge("graph_read_views", "Open GraphStore read views across selected and earlier graph generations.",
				func(s tarpstorage.Observation) uint64 { return s.GraphReadViews }),
			gauge("graph_query_read_views", "Open GraphStore read views for ordinary point reads, scans, and counts.",
				func(s tarpstorage.Observation) uint64 { return s.GraphQueryReadViews }),
			gauge("graph_pinned_generations", "Distinct GraphStore physical generations held by open GraphStore read views.",
				func(s tarpstorage.Observation) uint64 { return s.GraphPinnedGenerations }),
			gauge("graph_retired_read_views", "Open GraphStore read views on physical generations older than the acknowledged selection.",
				func(s tarpstorage.Observation) uint64 { return s.GraphRetiredReadViews }),
			gauge("graph_retired_query_read_views", "Ordinary point, scan, and count read views on physical generations older than the acknowledged selection.",
				func(s tarpstorage.Observation) uint64 { return s.GraphRetiredQueryReadViews }),
			gauge("graph_retired_pinned_generations", "Distinct retired GraphStore physical generations held by open GraphStore read views.",
				func(s tarpstorage.Observation) uint64 { return s.GraphRetiredPinnedGenerations }),
			gauge("graph_snapshot_generation_reservations", "Occupied logical GraphStore Snapshot generation slots (0 or 1), including abandoned candidates and replaced generations until logical reclamation completes.",
				func(s tarpstorage.Observation) uint64 { return s.GraphSnapshotGenerationReservations }),
			gauge("graph_source_retirement_pending_pairs", "Source primary and order pairs remaining in the acknowledged GraphStore retirement.",
				func(s tarpstorage.Observation) uint64 { return s.GraphSourceRetirementPendingPairs }),
			gauge("graph_source_retirement_pending_encoded_bytes", "Encoded Source primary key, value and order key bytes remaining in the acknowledged GraphStore retirement.",
				func(s tarpstorage.Observation) uint64 { return s.GraphSourceRetirementPendingEncodedBytes }),
			gauge("graph_row_run_open_files", "Open GraphStore scratch run files for ordinary oversized updates.",
				func(s tarpstorage.Observation) uint64 { return s.GraphRowRunOpenFiles }),
			gauge("graph_row_run_encoded_bytes", "Logical encoded bytes held by open GraphStore scratch runs for ordinary oversized updates.",
				func(s tarpstorage.Observation) uint64 { return s.GraphRowRunEncodedBytes }),
			gauge("graph_row_run_peak_open_files", "High water of open GraphStore scratch run files for ordinary oversized updates since open.",
				func(s tarpstorage.Observation) uint64 { return s.GraphRowRunPeakOpenFiles }),
			gauge("graph_row_run_peak_encoded_bytes", "High water of logical encoded bytes held by open GraphStore scratch runs for ordinary oversized updates since open.",
				func(s tarpstorage.Observation) uint64 { return s.GraphRowRunPeakEncodedBytes }),
			gauge("graph_scratch_volume_accounted_bytes", "Accounted scratch bytes currently leased by the Server across its participating filesystems.",
				func(s tarpstorage.Observation) uint64 { return s.GraphScratchVolumeAccountedBytes }),
			counter("graph_scratch_volume_refusals_total", "Reservations refused by the Server's shared scratch volume cap since the owner was created.",
				func(s tarpstorage.Observation) uint64 { return s.GraphScratchVolumeRefusals }),
		},
		stats: []tarpStorageMetric{
			gauge("btree_memory_budget_bytes", "Tarp B+tree workspace budget including maintenance, in bytes.",
				func(s tarpstorage.Observation) uint64 { return s.BTreeMemoryBudgetBytes }),
			gauge("value_cache_limit_bytes", "Effective Tarp value LRU limit in logical bytes.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.ValueCache.LimitBytes }),
			gauge("value_cache_used_bytes", "Logical bytes charged to Tarp's value LRU for keys, values, and entry metadata.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.ValueCache.UsedBytes }),
			counter("value_cache_hits_total", "Distinct encoded keys found in the Tarp value LRU per counted lookup call, since open.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.ValueCache.Hits }),
			counter("value_cache_misses_total", "Distinct live encoded keys absent from the Tarp value LRU per counted lookup call, since open.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.ValueCache.Misses }),
			counter("missing_key_lookups_total", "Distinct absent encoded keys per counted Tarp lookup call, since open.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.MissingKeyLookups }),
			counter("value_cache_evictions_total", "Tarp value LRU entries evicted to enforce the byte limit, since open.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.ValueCache.Evictions }),
			gauge("live_keys", "Keys in the live Tarp index, including store-internal keys.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.LiveKeys }),
			gauge("live_record_bytes", "Encoded bytes of the latest Put records for live Tarp keys, including record headers.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.LiveRecordBytes }),
			gauge("selected_data_bytes", "Committed lengths of selected Tarp DATA files, including segment headers.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.SelectedDataBytes }),
			gauge("selected_segments", "Tarp DATA files in the selected catalog, including the active log.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.SelectedSegments }),
			gauge("obsolete_put_bytes", "Encoded bytes of superseded or deleted Put records still present in selected Tarp DATA.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.ObsoletePutBytes }),
			gauge("tombstone_bytes", "Encoded bytes of Delete records still present in selected Tarp DATA.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.TombstoneBytes }),
			gauge("pending_reclaim_data_bytes", "Estimated Tarp DATA savings from obsolete-heavy segments in the latest cleaner sample, before metadata, PARITY and pin checks.",
				func(s tarpstorage.Observation) uint64 { return s.PendingReclaimDataBytes }),
			gauge("pinned_reclaim_data_bytes", "Estimated Tarp DATA savings that the cleaner deferred because of retention pins under disk pressure.",
				func(s tarpstorage.Observation) uint64 { return s.PinnedReclaimDataBytes }),
			gauge("pinned_retired_data_bytes", "Retired Tarp DATA bytes held by pins or live index references at the last completed retirement sweep.",
				func(s tarpstorage.Observation) uint64 { return s.PinnedRetiredDataBytes }),
			counter("write_commits_total", "Nonempty foreground writes published by the Tarp handle, since open.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.WriteCommits }),
			counter("written_records_total", "Put and Delete records published by Tarp foreground writes, since open.",
				func(s tarpstorage.Observation) uint64 { return s.Engine.WrittenRecords }),
		},
	}
}

func (c *tarpStorageCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.open
	for _, m := range c.stats {
		ch <- m.desc
	}
	for _, m := range c.graphStats {
		ch <- m.desc
	}
	ch <- c.graphPinAge
	ch <- c.retiredGraphPinAge
}

func (c *tarpStorageCollector) Collect(ch chan<- prometheus.Metric) {
	if sample := c.sample.Load(); sample != nil {
		graph, search := (*sample)()
		c.collectStore(ch, "graph", graph)
		c.collectStore(ch, "search", search)
	}
}

func (c *tarpStorageCollector) collectStore(ch chan<- prometheus.Metric, store string, sample tarpstorage.Observation) {
	if !sample.Open {
		ch <- prometheus.MustNewConstMetric(c.open, prometheus.GaugeValue, 0, store)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.open, prometheus.GaugeValue, 1, store)
	for _, m := range c.stats {
		ch <- prometheus.MustNewConstMetric(m.desc, m.kind, float64(m.value(sample)), store)
	}
	if store == "graph" {
		for _, m := range c.graphStats {
			ch <- prometheus.MustNewConstMetric(m.desc, m.kind, float64(m.value(sample)), store)
		}
		ch <- prometheus.MustNewConstMetric(c.graphPinAge, prometheus.GaugeValue, sample.GraphOldestPinnedGenerationAge.Seconds(), store)
		ch <- prometheus.MustNewConstMetric(c.retiredGraphPinAge, prometheus.GaugeValue, sample.GraphOldestRetiredPinAge.Seconds(), store)
	}
}

// BindTarpStorageSampler installs the selected runtime's scrape source for
// both Tarp handles. Each scrape takes one sample from that runtime.
func (m *DomainMetrics) BindTarpStorageSampler(sample func() (graph, search tarpstorage.Observation)) {
	if m != nil && m.tarpStorage != nil && sample != nil {
		source := tarpStorageSampler(sample)
		m.tarpStorage.sample.Store(&source)
	}
}
