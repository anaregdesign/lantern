package requestbudget

// MaterializationBudget splits one request's existing aggregate reservation
// into completed output and one active reader's workspace. Its transport
// owner holds the byte pool lock while adjusting the budget and pool together.
type MaterializationBudget struct {
	retained  uint64
	workspace uint64
}

func (b *MaterializationBudget) Bytes() uint64 {
	return b.retained + b.workspace
}

// Reserve grows the high water before materialization. An active workspace
// includes the requested retained bytes, so any existing retained credit can
// cover part of that requirement. Failure leaves both charges unchanged.
func (b *MaterializationBudget) Reserve(required, available uint64, workspace bool) (uint64, bool) {
	charge := &b.retained
	if workspace {
		required -= min(required, b.retained)
		charge = &b.workspace
	}
	growth := max(required, *charge) - *charge
	if growth > available {
		return 0, false
	}
	*charge += growth
	return growth, true
}

// Finish transfers admitted output to the retained charge and returns the
// workspace remainder. It never needs more free capacity to finish a read.
func (b *MaterializationBudget) Finish(retained uint64) (uint64, bool) {
	transfer := max(retained, b.retained) - b.retained
	if transfer > b.workspace {
		return 0, false
	}
	refund := b.workspace - transfer
	b.retained += transfer
	b.workspace = 0
	return refund, true
}
