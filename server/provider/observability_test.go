package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/readiness"
	"github.com/prometheus/client_golang/prometheus"
)

func TestMetricsListenerReportsOwnedAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	server := NewMetricsServer(ObservabilityConfig{MetricsAddr: "127.0.0.1:0"}, prometheus.NewRegistry(), nil,
		slog.New(slog.NewJSONHandler(writer, nil)), runtimeCertified{})
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx)
		_ = writer.Close()
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("metrics server did not stop after cancellation")
		}
	})
	var event struct {
		Message string `json:"msg"`
		Address string `json:"addr"`
	}
	if err := json.NewDecoder(reader).Decode(&event); err != nil {
		t.Fatal(err)
	}
	if event.Message != "metrics server starting" || event.Address == "127.0.0.1:0" {
		t.Fatalf("startup announced an unbound metrics listener: %+v", event)
	}
	client := http.Client{Timeout: 2 * time.Second}
	response, err := client.Get("http://" + event.Address + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("reported listener returned %s", response.Status)
	}
}

func TestMetricsListenerDoesNotAnnounceBindFailure(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	var output bytes.Buffer
	server := NewMetricsServer(ObservabilityConfig{MetricsAddr: listener.Addr().String()}, prometheus.NewRegistry(), nil,
		slog.New(slog.NewJSONHandler(&output, nil)), runtimeCertified{})
	if err := server.Run(t.Context()); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("occupied listener returned %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("bind failure announced readiness: %s", &output)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := server.Run(canceled); err != nil || output.Len() != 0 {
		t.Fatalf("canceled listener run = %v, log = %s", err, &output)
	}
}

func TestPrometheusRegistryHeapMetrics(t *testing.T) {
	families, err := NewPrometheusRegistry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"go_gc_heap_live_bytes": "GAUGE", "go_memstats_alloc_bytes_total": "COUNTER"}
	for _, family := range families {
		if typ, ok := want[family.GetName()]; ok {
			if family.GetType().String() != typ || len(family.Metric) != 1 || len(family.Metric[0].Label) != 0 {
				t.Fatalf("unexpected %s metric: %v", family.GetName(), family)
			}
			delete(want, family.GetName())
		}
	}
	if len(want) > 0 {
		t.Fatalf("missing heap metrics: %v", want)
	}
}

// TestMetricsMux exercises metrics and readiness through the HTTP mux.
func TestMetricsMux(t *testing.T) {
	t.Run("ReadinessSingleInstance", func(t *testing.T) {
		// Single-instance mode (peerMode=false) returns 200 on
		// /readyz + /healthz/ready immediately at startup.
		gate := readiness.NewGate(10000, false, NewHealthChecker())
		ts := httptest.NewServer(newMetricsMux(prometheus.NewRegistry(), gate, false))
		defer ts.Close()

		for _, path := range []string{"/readyz", "/healthz/ready"} {
			resp, err := http.Get(ts.URL + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s: want 200, got %d body=%q", path, resp.StatusCode, body)
			}
		}
	})

	t.Run("ReadinessMultiPeerFlips", func(t *testing.T) {
		// Multi-peer mode drives the gate through bootstrap and
		// per-peer lag transitions; both probe endpoints must
		// reflect each transition.
		gate := readiness.NewGate(100, true, NewHealthChecker())
		ts := httptest.NewServer(newMetricsMux(prometheus.NewRegistry(), gate, false))
		defer ts.Close()

		probe := func(path string) int {
			resp, err := http.Get(ts.URL + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}

		for _, path := range []string{"/readyz", "/healthz/ready"} {
			if got := probe(path); got != http.StatusServiceUnavailable {
				t.Fatalf("multi-peer pre-bootstrap GET %s: want 503, got %d", path, got)
			}
		}

		gate.MarkBootstrapped()
		for _, path := range []string{"/readyz", "/healthz/ready"} {
			if got := probe(path); got != http.StatusOK {
				t.Fatalf("post-bootstrap GET %s: want 200, got %d", path, got)
			}
		}

		gate.SetLag("peer-a", "origin-a", 250)
		for _, path := range []string{"/readyz", "/healthz/ready"} {
			if got := probe(path); got != http.StatusServiceUnavailable {
				t.Fatalf("lag-exceeded GET %s: want 503, got %d", path, got)
			}
		}

		gate.SetLag("peer-a", "origin-a", 0)
		for _, path := range []string{"/readyz", "/healthz/ready"} {
			if got := probe(path); got != http.StatusOK {
				t.Fatalf("caught-up GET %s: want 200, got %d", path, got)
			}
		}
	})
}
