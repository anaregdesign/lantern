package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestExportWorkCollectorUsesOneSampleAndFixedKinds(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	m := New(reg, Options{})
	samples := 0
	m.BindExportWorkSampler(func() (int, int, uint64, uint64) {
		samples++
		return 1, 2, 360, 7
	})
	want := `
# HELP lantern_export_work_active_owners Admitted Server export work owners by family, including transport cleanup after a Graph read pin closes.
# TYPE lantern_export_work_active_owners gauge
lantern_export_work_active_owners{kind="logical_backup"} 1
lantern_export_work_active_owners{kind="native_snapshot"} 2
# HELP lantern_export_work_capacity_refusals_total Server export admissions refused by a family or shared workspace capacity limit since runtime start.
# TYPE lantern_export_work_capacity_refusals_total counter
lantern_export_work_capacity_refusals_total 7
# HELP lantern_export_work_reserved_logical_bytes Logical bytes reserved by the shared Server export workspace, not Tarp storage or transport buffers.
# TYPE lantern_export_work_reserved_logical_bytes gauge
lantern_export_work_reserved_logical_bytes 360
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"lantern_export_work_active_owners",
		"lantern_export_work_capacity_refusals_total",
		"lantern_export_work_reserved_logical_bytes",
	); err != nil {
		t.Fatal(err)
	}
	if samples != 1 {
		t.Fatalf("sampled export work %d times for one scrape", samples)
	}
}
