package requestbudget

import "testing"

func TestMaterializationBudgetTransfersOnlyCompletedResponse(t *testing.T) {
	var budget MaterializationBudget
	reserve := func(required, available, added uint64, workspace, wantOK bool) {
		t.Helper()
		if got, ok := budget.Reserve(required, available, workspace); got != added || ok != wantOK {
			t.Fatalf("reserve %d: added %d, ok %t; want %d, %t", required, got, ok, added, wantOK)
		}
	}
	reserve(16, 16, 16, false, true)
	reserve(160, 144, 144, true, true)
	reserve(40, 0, 0, true, true)
	reserve(166, 5, 0, true, false)
	if refund, ok := budget.Finish(161); refund != 0 || ok || budget.Bytes() != 160 {
		t.Fatalf("unreserved response changed the active credit: refund=%d ok=%t charged=%d", refund, ok, budget.Bytes())
	}
	if refund, ok := budget.Finish(36); refund != 124 || !ok || budget.Bytes() != 36 {
		t.Fatalf("finished response: refund=%d ok=%t charged=%d", refund, ok, budget.Bytes())
	}
	reserve(120, 84, 84, true, true)
	if refund, ok := budget.Finish(0); refund != 84 || !ok || budget.Bytes() != 36 {
		t.Fatalf("failed attempt affected retained response: refund=%d ok=%t charged=%d", refund, ok, budget.Bytes())
	}
}
