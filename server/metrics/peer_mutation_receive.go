package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

type peerMutationReceiveSampler func() (regularBytes int64, regularFrames int, denseBytes int64, refused uint64)

type peerMutationReceiveCollector struct {
	sample  atomic.Pointer[peerMutationReceiveSampler]
	bytes   *prometheus.Desc
	frames  *prometheus.Desc
	refused *prometheus.Desc
}

func newPeerMutationReceiveCollector() *peerMutationReceiveCollector {
	return &peerMutationReceiveCollector{
		bytes: prometheus.NewDesc("lantern_peer_mutation_receive_decoded_logical_bytes",
			"Logical bytes charged by the shared peer mutation receive budget from protobuf decode through Apply. Excludes Connect transport buffers.", []string{"lane"}, nil),
		frames: prometheus.NewDesc("lantern_peer_mutation_receive_active_frames",
			"Frames holding shared peer mutation receive slots, including frames waiting for or running Apply.", []string{"lane"}, nil),
		refused: prometheus.NewDesc("lantern_peer_mutation_receive_refused_total",
			"Frames refused by the shared peer mutation receive budget before protobuf decode.", nil, nil),
	}
}

func (c *peerMutationReceiveCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.bytes
	ch <- c.frames
	ch <- c.refused
}

func (c *peerMutationReceiveCollector) Collect(ch chan<- prometheus.Metric) {
	var regularBytes, denseBytes int64
	var regularFrames, denseFrames int
	var refused uint64
	if sample := c.sample.Load(); sample != nil {
		regularBytes, regularFrames, denseBytes, refused = (*sample)()
	}
	if denseBytes > 0 {
		denseFrames = 1
	}
	ch <- prometheus.MustNewConstMetric(c.bytes, prometheus.GaugeValue, float64(regularBytes), "regular")
	ch <- prometheus.MustNewConstMetric(c.bytes, prometheus.GaugeValue, float64(denseBytes), "dense")
	ch <- prometheus.MustNewConstMetric(c.frames, prometheus.GaugeValue, float64(regularFrames), "regular")
	ch <- prometheus.MustNewConstMetric(c.frames, prometheus.GaugeValue, float64(denseFrames), "dense")
	ch <- prometheus.MustNewConstMetric(c.refused, prometheus.CounterValue, float64(refused))
}

// BindPeerMutationReceiveSampler installs the serving transport's scrape
// source. Each scrape reads both lanes and the refusal count in one sample.
// A nil sampler leaves the current source in place.
func (m *DomainMetrics) BindPeerMutationReceiveSampler(sample func() (regularBytes int64, regularFrames int, denseBytes int64, refused uint64)) {
	if sample == nil {
		return
	}
	source := peerMutationReceiveSampler(sample)
	m.peerMutationReceive.sample.Store(&source)
}
