package metrics

import (
	"sync/atomic"

	"github.com/anaregdesign/lantern/core/cache/lru"
	"github.com/prometheus/client_golang/prometheus"
)

type vertexDecodeCacheSampler func() (uint64, lru.Stats)

type vertexDecodeCacheCollector struct {
	sample  atomic.Pointer[vertexDecodeCacheSampler]
	limit   *prometheus.Desc
	used    *prometheus.Desc
	entries *prometheus.Desc
	events  *prometheus.Desc
}

func newVertexDecodeCacheCollector() *vertexDecodeCacheCollector {
	return &vertexDecodeCacheCollector{
		limit: prometheus.NewDesc("lantern_vertex_decode_cache_limit_bytes",
			"Logical byte limit for the optional Lantern decoded Vertex cache.", nil, nil),
		used: prometheus.NewDesc("lantern_vertex_decode_cache_used_bytes",
			"Logical bytes charged to retained decoded Vertex entries.", nil, nil),
		entries: prometheus.NewDesc("lantern_vertex_decode_cache_entries",
			"Retained decoded Vertex entries.", nil, nil),
		events: prometheus.NewDesc("lantern_vertex_decode_cache_events_total",
			"Decoded Vertex cache lookups, evictions and rejected insertions since runtime start.", []string{"event"}, nil),
	}
}

func (c *vertexDecodeCacheCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.limit
	ch <- c.used
	ch <- c.entries
	ch <- c.events
}

func (c *vertexDecodeCacheCollector) Collect(ch chan<- prometheus.Metric) {
	var limit uint64
	var stats lru.Stats
	if sample := c.sample.Load(); sample != nil {
		limit, stats = (*sample)()
	}
	ch <- prometheus.MustNewConstMetric(c.limit, prometheus.GaugeValue, float64(limit))
	ch <- prometheus.MustNewConstMetric(c.used, prometheus.GaugeValue, float64(stats.Bytes))
	ch <- prometheus.MustNewConstMetric(c.entries, prometheus.GaugeValue, float64(stats.Entries))
	ch <- prometheus.MustNewConstMetric(c.events, prometheus.CounterValue, float64(stats.Hits), "hit")
	ch <- prometheus.MustNewConstMetric(c.events, prometheus.CounterValue, float64(stats.Misses), "miss")
	ch <- prometheus.MustNewConstMetric(c.events, prometheus.CounterValue, float64(stats.Evictions), "eviction")
	ch <- prometheus.MustNewConstMetric(c.events, prometheus.CounterValue, float64(stats.Rejected), "rejected")
}

// BindVertexDecodeCacheSampler samples the optional point-read cache once per scrape.
func (m *DomainMetrics) BindVertexDecodeCacheSampler(sample func() (uint64, lru.Stats)) {
	if sample != nil {
		source := vertexDecodeCacheSampler(sample)
		m.vertexDecodeCache.sample.Store(&source)
	}
}
