package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

type exportWorkSampler func() (logicalBackups, nativeSnapshots int, reservedBytes, capacityRefusals uint64)

type exportWorkCollector struct {
	sample   atomic.Pointer[exportWorkSampler]
	active   *prometheus.Desc
	reserved *prometheus.Desc
	refusals *prometheus.Desc
}

func newExportWorkCollector() *exportWorkCollector {
	return &exportWorkCollector{
		active: prometheus.NewDesc("lantern_export_work_active_owners",
			"Admitted Server export work owners by family, including transport cleanup after a Graph read pin closes.", []string{"kind"}, nil),
		reserved: prometheus.NewDesc("lantern_export_work_reserved_logical_bytes",
			"Logical bytes reserved by the shared Server export workspace, not Tarp storage or transport buffers.", nil, nil),
		refusals: prometheus.NewDesc("lantern_export_work_capacity_refusals_total",
			"Server export admissions refused by a family or shared workspace capacity limit since runtime start.", nil, nil),
	}
}

func (c *exportWorkCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.active
	ch <- c.reserved
	ch <- c.refusals
}

func (c *exportWorkCollector) Collect(ch chan<- prometheus.Metric) {
	var logicalBackups, nativeSnapshots int
	var reservedBytes, capacityRefusals uint64
	if sample := c.sample.Load(); sample != nil {
		logicalBackups, nativeSnapshots, reservedBytes, capacityRefusals = (*sample)()
	}
	ch <- prometheus.MustNewConstMetric(c.active, prometheus.GaugeValue, float64(logicalBackups), "logical_backup")
	ch <- prometheus.MustNewConstMetric(c.active, prometheus.GaugeValue, float64(nativeSnapshots), "native_snapshot")
	ch <- prometheus.MustNewConstMetric(c.reserved, prometheus.GaugeValue, float64(reservedBytes))
	ch <- prometheus.MustNewConstMetric(c.refusals, prometheus.CounterValue, float64(capacityRefusals))
}

// BindExportWorkSampler sets the selected runtime's source for this collector.
// Each scrape calls it once. A nil sampler leaves the current source in place.
func (m *DomainMetrics) BindExportWorkSampler(sample func() (logicalBackups, nativeSnapshots int, reservedBytes, capacityRefusals uint64)) {
	if sample != nil {
		source := exportWorkSampler(sample)
		m.exportWork.sample.Store(&source)
	}
}
