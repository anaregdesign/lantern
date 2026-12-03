package mutationreceipt

import (
	"errors"
	"testing"
)

func TestActiveSnapshotValidatorMatchesDetachedValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config, []Receipt)
		want   error
	}{
		{name: "canonical"},
		{
			name: "duplicate group position",
			change: func(_ *Config, rows []Receipt) {
				rows[1].Group, rows[1].Index, rows[1].Count = rows[0].Group, rows[0].Index, rows[0].Count
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "contribution owners",
			change: func(_ *Config, rows []Receipt) {
				rows[1].Kind, rows[1].HasContrib, rows[1].ContribID = AddEdge, true, rows[0].ContribID
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "byte budget",
			change: func(config *Config, rows []Receipt) {
				config.MaxBytes = rows[0].cost()
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "entry budget",
			change: func(config *Config, _ []Receipt) {
				config.MaxEntries = 1
			},
			want: ErrInvalidSnapshot,
		},
		{
			name: "order",
			change: func(_ *Config, rows []Receipt) {
				rows[0], rows[1] = rows[1], rows[0]
			},
			want: ErrInvalidSnapshot,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, retired, _ := retiredCatalogFixture(t)
			member := retired.Epochs[0]
			state := member.State
			config := Config{
				Epoch: member.Policy.Epoch, Retention: member.Policy.Retention,
				MaxEntries: member.Policy.MaxEntries, MaxBytes: member.Policy.MaxBytes, ClockHighWater: state.ClockHighWater(),
			}
			if tc.change != nil {
				tc.change(&config, state.Receipts)
			}
			policy, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			state.PolicyFingerprint = policy.PolicyFingerprint()
			if err := ValidateCanonicalSnapshot(config, state); !errors.Is(err, tc.want) {
				t.Fatalf("detached validation = %v, want %v", err, tc.want)
			}
			header := state
			header.Receipts = nil
			validator, err := NewActiveSnapshotValidator(config, header)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range state.Receipts {
				if err = validator.Add(row); err != nil {
					break
				}
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("stream validation = %v, want %v", err, tc.want)
			}
		})
	}
}
