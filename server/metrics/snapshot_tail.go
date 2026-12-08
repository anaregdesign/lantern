package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

type snapshotTailSampler func() (occupiedSlots, chargedEntries, reservedEncodedBytes int, capacityRefusals uint64)

type snapshotTailCollector struct {
	sample   atomic.Pointer[snapshotTailSampler]
	slots    *prometheus.Desc
	entries  *prometheus.Desc
	bytes    *prometheus.Desc
	refusals *prometheus.Desc
}

func newSnapshotTailCollector() *snapshotTailCollector {
	return &snapshotTailCollector{
		slots: prometheus.NewDesc("lantern_snapshot_tail_occupied_slots",
			"Reserved Snapshot tail owner slots, including claimed and closing owners until final release.", nil, nil),
		entries: prometheus.NewDesc("lantern_snapshot_tail_charged_entries",
			"Snapshot tail entries charged during projection, queueing or delivery.", nil, nil),
		bytes: prometheus.NewDesc("lantern_snapshot_tail_reserved_encoded_bytes",
			"Encoded payload bytes reserved for Snapshot tail projection, queueing or delivery.", nil, nil),
		refusals: prometheus.NewDesc("lantern_snapshot_tail_capacity_refusals_total",
			"Snapshot tail admissions refused by the manager's slot, entry or byte limits since runtime start.", nil, nil),
	}
}

func (c *snapshotTailCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.slots
	ch <- c.entries
	ch <- c.bytes
	ch <- c.refusals
}

func (c *snapshotTailCollector) Collect(ch chan<- prometheus.Metric) {
	var occupiedSlots, chargedEntries, reservedEncodedBytes int
	var capacityRefusals uint64
	if sample := c.sample.Load(); sample != nil {
		occupiedSlots, chargedEntries, reservedEncodedBytes, capacityRefusals = (*sample)()
	}
	ch <- prometheus.MustNewConstMetric(c.slots, prometheus.GaugeValue, float64(occupiedSlots))
	ch <- prometheus.MustNewConstMetric(c.entries, prometheus.GaugeValue, float64(chargedEntries))
	ch <- prometheus.MustNewConstMetric(c.bytes, prometheus.GaugeValue, float64(reservedEncodedBytes))
	ch <- prometheus.MustNewConstMetric(c.refusals, prometheus.CounterValue, float64(capacityRefusals))
}

// BindSnapshotTailSampler binds one scrape sample from the serving tail manager.
// A nil sampler leaves the current source in place.
func (m *DomainMetrics) BindSnapshotTailSampler(sample func() (occupiedSlots, chargedEntries, reservedEncodedBytes int, capacityRefusals uint64)) {
	if sample != nil {
		source := snapshotTailSampler(sample)
		m.snapshotTail.sample.Store(&source)
	}
}
