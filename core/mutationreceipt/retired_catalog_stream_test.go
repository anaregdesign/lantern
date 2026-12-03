package mutationreceipt

import (
	"errors"
	"testing"
)

func TestRetiredSnapshotValidatorMatchesDetachedValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*RetiredCatalogConfig, *RetiredCatalogSnapshot)
		want   error
	}{
		{name: "canonical"},
		{
			name: "logical positions",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				rows := state.Epochs[0].State.Receipts
				rows[1].Group = rows[0].Group
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "logical counts",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				rows := state.Epochs[0].State.Receipts
				rows[1].Group, rows[1].Count, rows[1].Index = rows[0].Group, 2, 1
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "contribution owners",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				rows := state.Epochs[0].State.Receipts
				rows[1].Kind, rows[1].HasContrib, rows[1].ContribID = AddEdge, true, rows[0].ContribID
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "same group and contribution in different epochs",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				first := state.Epochs[0].State.Receipts[0]
				last := &state.Epochs[1].State.Receipts[0]
				last.Group = first.Group
				last.Kind, last.HasContrib, last.ContribID = AddEdge, true, first.ContribID
			},
		},
		{
			name: "operation ID order",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				rows := state.Epochs[0].State.Receipts
				rows[1], rows[0] = rows[0], rows[1]
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "epoch order",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				state.Epochs[0], state.Epochs[1] = state.Epochs[1], state.Epochs[0]
			},
			want: ErrInvalidRetiredCatalogSnapshot,
		},
		{
			name: "active epoch",
			change: func(config *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				config.ActiveEpoch = state.Epochs[0].Policy.Epoch
			},
			want: ErrActiveEpochReceipt,
		},
		{
			name: "capacity entries",
			change: func(config *RetiredCatalogConfig, _ *RetiredCatalogSnapshot) {
				config.MaxEntries--
			},
			want: ErrRetiredCatalogCapacity,
		},
		{
			name: "capacity bytes",
			change: func(config *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				config.MaxBytes = state.Epochs[0].State.Receipts[0].cost()
			},
			want: ErrRetiredCatalogCapacity,
		},
		{
			name: "original retention",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				state.Epochs[0].State.Receipts[0].DeadlineMillis++
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "result encoding",
			change: func(_ *RetiredCatalogConfig, state *RetiredCatalogSnapshot) {
				state.Epochs[0].State.Receipts[0].Result = []byte{}
			},
			want: ErrInvalidRetiredCatalogSnapshot,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, state, _ := retiredCatalogFixture(t)
			if tc.change != nil {
				tc.change(&config, &state)
			}
			if err := ValidateCanonicalRetiredCatalogSnapshot(config, state); !errors.Is(err, tc.want) {
				t.Fatalf("detached validation = %v, want %v", err, tc.want)
			}
			validator, err := NewRetiredSnapshotValidator(config)
			if err != nil {
				t.Fatal(err)
			}
		rows:
			for _, member := range state.Epochs {
				for _, row := range member.State.Receipts {
					if err = validator.Add(member.Policy, row); err != nil {
						break rows
					}
				}
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("stream validation = %v, want %v", err, tc.want)
			}
		})
	}
}
