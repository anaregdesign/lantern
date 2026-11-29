package provider

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func TestProtectedMetricsRequiresLocalOperatorBoundary(t *testing.T) {
	data := securityDataFixture(t)
	runtime := &SecurityRuntime{mode: "oidc", data: data}
	cert := runtimeCertified{valid: true, runtime: data}
	public := publicSecurityCertified{runtime: runtime}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, config := range []ObservabilityConfig{
		{MetricsAddr: ":9090"}, {MetricsAddr: "0.0.0.0:9090"}, {MetricsAddr: "localhost:9090"}, {EnablePprof: true},
	} {
		if _, err := NewServingMetricsServer(config, prometheus.NewRegistry(), nil, logger, cert, public); err == nil {
			t.Fatal("unprotected diagnostic listener accepted", config)
		}
	}
	if _, err := NewServingMetricsServer(ObservabilityConfig{MetricsAddr: "127.0.0.1:9090"}, prometheus.NewRegistry(), nil, logger, cert, public); err != nil {
		t.Fatal(err)
	}
	if _, err := NewServingMetricsServer(ObservabilityConfig{}, prometheus.NewRegistry(), nil, logger, runtimeCertified{}, public); err == nil {
		t.Fatal("uncertified metrics accepted")
	}
}

func TestProtectedMetricsExposition(t *testing.T) {
	data := securityDataFixture(t)
	runtime := &SecurityRuntime{mode: "oidc", data: data}
	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "lantern_test_calls_total", Help: "test requests"}, []string{"result"})
	registry.MustRegister(counter)
	const label = "成功\"\\\n"
	counter.WithLabelValues(label).Add(2)
	server, err := NewServingMetricsServer(ObservabilityConfig{MetricsAddr: "127.0.0.1:0"}, registry, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)), runtimeCertified{valid: true, runtime: data}, publicSecurityCertified{runtime: runtime})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(server.(*httpMetricsServer).srv.Handler)
	defer endpoint.Close()
	resp, err := endpoint.Client().Get(endpoint.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Error("close metrics response", err)
		}
	}(resp.Body.Close)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %s", resp.Status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	refused := families["lantern_public_output_request_capacity_refusals_total"]
	if refused == nil || len(refused.Metric) != 1 || refused.Metric[0].GetCounter() == nil || len(refused.Metric[0].Label) != 0 {
		t.Fatal("missing unlabelled public output capacity counter")
	}
	family := families["lantern_test_calls_total"]
	if family == nil || len(family.Metric) != 1 || family.Metric[0].GetCounter().GetValue() != 2 || len(family.Metric[0].Label) != 1 || family.Metric[0].Label[0].GetValue() != label {
		t.Fatalf("metrics exposition did not round-trip: %v", family)
	}
}
