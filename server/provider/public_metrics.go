package provider

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"

	"github.com/anaregdesign/lantern/server/readiness"
	"github.com/prometheus/client_golang/prometheus"
)

// Protected diagnostics bind only an operator-local socket. The same-origin
// gateway must authorize /metrics with /auth/operations before proxying it.
// Runtime profiling is disabled in OIDC mode because it can expose secrets.
func NewServingMetricsServer(config ObservabilityConfig, registry *prometheus.Registry, gate *readiness.Gate, logger *slog.Logger, certified runtimeCertified, listener *LanternListener) (MetricsServer, error) {
	if !certified.valid || listener == nil || listener.publicRuntime == nil || listener.publicRuntime.data != certified.runtime {
		return nil, errors.New("metrics requires the exact certified public listener")
	}
	runtime := listener.publicRuntime
	if runtime.mode == "off" && listener.publicData == nil {
		return nil, errors.New("OFF metrics requires the listener's shared public work pool")
	}
	if runtime.mode == "oidc" {
		if config.EnablePprof {
			return nil, errors.New("runtime profiling is disabled in protected mode")
		}
		if config.MetricsAddr != "" {
			host, _, err := net.SplitHostPort(config.MetricsAddr)
			addr, parseErr := netip.ParseAddr(host)
			if err != nil || parseErr != nil || !addr.IsLoopback() || addr.Zone() != "" {
				return nil, errors.New("protected metrics requires an exact loopback address")
			}
		}
	}
	server := NewMetricsServer(config, registry, gate, logger, certified)
	if bound, ok := server.(*httpMetricsServer); ok {
		if err := registry.Register(prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "lantern_public_output_request_capacity_refusals_total",
			Help: "Public requests refused before RPC handling by the protected output request, stream or byte budget.",
		}, func() float64 {
			if runtime.output == nil {
				return 0
			}
			return float64(runtime.output.RequestCapacityRefusals())
		})); err != nil {
			return nil, err
		}
		if runtime.mode == "off" {
			if err := registry.Register(newPublicDataWorkCollector(listener.publicData)); err != nil {
				return nil, err
			}
		}
		handler := bound.srv.Handler
		bound.srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if (req.URL.Path == "/readyz" || req.URL.Path == "/healthz/ready") && !runtime.Ready(req.Context()) {
				http.Error(w, "not ready", http.StatusServiceUnavailable)
				return
			}
			handler.ServeHTTP(w, req)
		})
	}
	return server, nil
}

type publicDataWorkCollector struct {
	admission *publicDataAdmission
	active    *prometheus.Desc
	reserved  *prometheus.Desc
	refusals  *prometheus.Desc
}

func newPublicDataWorkCollector(admission *publicDataAdmission) *publicDataWorkCollector {
	return &publicDataWorkCollector{
		admission: admission,
		active: prometheus.NewDesc("lantern_off_public_work_active_http_owners",
			"Admitted OFF public Data and WatchChanges HTTP owners across API and browser mounts.", nil, nil),
		reserved: prometheus.NewDesc("lantern_off_public_work_reserved_logical_bytes",
			"Logical bytes reserved by OFF public Data and WatchChanges HTTP owners and their independently released Watch queues.", nil, nil),
		refusals: prometheus.NewDesc("lantern_off_public_work_capacity_refusals_total",
			"Reservations refused by the shared OFF public Data and WatchChanges byte pool since listener start.", nil, nil),
	}
}

func (c *publicDataWorkCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.active
	ch <- c.reserved
	ch <- c.refusals
}

func (c *publicDataWorkCollector) Collect(ch chan<- prometheus.Metric) {
	active, reserved, refusals := c.admission.sample()
	ch <- prometheus.MustNewConstMetric(c.active, prometheus.GaugeValue, float64(active))
	ch <- prometheus.MustNewConstMetric(c.reserved, prometheus.GaugeValue, float64(reserved))
	ch <- prometheus.MustNewConstMetric(c.refusals, prometheus.CounterValue, float64(refusals))
}
