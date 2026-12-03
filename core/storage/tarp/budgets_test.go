package tarpstorage

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/anaregdesign/tarp"
)

func TestBudgetsPreserveRecordAdmission(t *testing.T) {
	for _, profile := range []struct {
		name       string
		validation tarp.OpenValidation
		record     int64
		options    func(Budgets) (tarp.Options, error)
	}{
		{"Graph", tarp.Full, 33 << 20, Budgets.GraphOptions},
		{"Search", tarp.Indexed, 4 << 20, Budgets.SearchOptions},
	} {
		t.Run(profile.name, func(t *testing.T) {
			defaults, err := profile.options(Budgets{})
			if err != nil || defaults.BTreeMemoryBudgetBytes != 0 || defaults.ValueCacheBudgetBytes != 0 {
				t.Fatalf("defaults = %+v, %v", defaults, err)
			}
			for _, invalid := range []Budgets{
				{BTreeMemoryBytes: 1<<20 - 1}, {BTreeMemoryBytes: -1},
				{ValueCacheBytes: profile.record + 79}, {ValueCacheBytes: -1},
			} {
				if _, err := profile.options(invalid); !errors.Is(err, tarp.ErrInvalidOptions) {
					t.Fatalf("invalid %+v accepted: %v", invalid, err)
				}
			}
			budget := Budgets{BTreeMemoryBytes: 1 << 20, ValueCacheBytes: profile.record + 80}
			selected, err := profile.options(budget)
			if err != nil || selected.IndexMode != tarp.IndexBTree || selected.OpenValidation != profile.validation ||
				selected.MaxRecordBytes != profile.record || selected.BTreeMemoryBudgetBytes != budget.BTreeMemoryBytes ||
				selected.ValueCacheBudgetBytes != budget.ValueCacheBytes {
				t.Fatalf("selected options = %+v, %v", selected, err)
			}
			db, err := tarp.OpenContext(t.Context(), filepath.Join(t.TempDir(), "db"), selected)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			size := db.WriteBatchSizer()
			if err := size.Add(1, uint64(profile.record-49)); err != nil {
				t.Fatalf("maximum-size record rejected with the floor budget: %v", err)
			}
			if got := db.Stats().ValueCache.LimitBytes; got != uint64(budget.ValueCacheBytes) {
				t.Fatalf("effective cache budget = %d, want %d", got, budget.ValueCacheBytes)
			}
		})
	}
}
