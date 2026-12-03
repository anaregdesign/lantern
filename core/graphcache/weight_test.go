package graphcache

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
)

func TestWeight_EpochRangeExpirationDoesNotRetainContribution(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		exp  time.Time
		want float32
	}{
		{"omitted", time.Time{}, 5},
		{"epoch", time.Unix(0, 0).UTC(), 2},
		{"pre-epoch", time.Unix(-1, 0).UTC(), 2},
		{"positive fractional epoch", time.Unix(0, 500_000_000).UTC(), 2},
		{"future", now.Add(time.Hour), 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWeight()
			if applied, effective := w.addWithExpirationContribAt(2, time.Time{}, ContribID{1}, now); !applied || effective != 2 {
				t.Fatalf("permanent base = (%v, %v), want (true, 2)", applied, effective)
			}
			if applied, effective := w.addWithExpirationContribAt(3, tc.exp, ContribID{2}, now); !applied || effective != tc.want {
				t.Fatalf("Add at %v = (%v, %v), want (true, %v)", tc.exp, applied, effective, tc.want)
			}
			if got := w.value(); got != tc.want {
				t.Fatalf("live weight = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWeight_DerivedAggregateExpiresWithoutLosingLaterAdd(t *testing.T) {
	baseExpiration := time.Now().Add(time.Hour)
	addExpiration := baseExpiration.Add(time.Hour)
	weight := newWeight()
	if !weight.putWithExpirationHLCMode(float32(math.Inf(1)), baseExpiration, hlc.Timestamp{}, true, time.Now(), nil) {
		t.Fatal("derived base was rejected")
	}
	addHLC := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: hlc.NodeID{0x23}}
	id := ContribID{0x23}
	if accepted, _ := weight.addWithExpirationContribHLCAt(4, addExpiration, id, addHLC, time.Now(), nil); !accepted {
		t.Fatal("finite Add after derived base was rejected")
	}
	live, _, _ := weight.snapshotEntry(baseExpiration.Add(-time.Minute), nil)
	if len(live) != 2 || !live[0].DerivedAggregate || live[1].DerivedAggregate {
		t.Fatalf("live aggregate/Add provenance = %+v", live)
	}
	afterExpiry, _, _ := weight.snapshotEntry(baseExpiration.Add(time.Minute), nil)
	if len(afterExpiry) != 1 || afterExpiry[0].DerivedAggregate || afterExpiry[0].Weight != 4 {
		t.Fatalf("expired base left invalid Add-only state: %+v", afterExpiry)
	}
}

func Test_newWeight(t *testing.T) {
	tests := []struct {
		name string
		want *weight
	}{
		{
			name: "newWeight",
			want: &weight{},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			if got := newWeight(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("newWeight() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_weight_add(t *testing.T) {
	type fields struct {
		values []weightValue
	}
	type args struct {
		value float32
		ttl   time.Duration
	}
	tests := []struct {
		name   string
		fields fields
		args   args
	}{
		{
			name: "weight_add",
			fields: fields{
				values: make([]weightValue, 0),
			},
			args: args{
				value: 1,
				ttl:   time.Minute,
			},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			w := &weight{
				values: tt.fields.values,
			}
			w.addWithTTL(tt.args.value, tt.args.ttl)
		})
	}
}

func Test_weight_value(t *testing.T) {
	type fields struct {
		values []weightValue
	}
	tests := []struct {
		name   string
		fields fields
		want   float32
	}{
		{
			name: "weight_Value",
			fields: fields{
				values: []weightValue{
					{
						value:      1,
						expiration: time.Now().Add(time.Minute),
					},
					{
						value:      1,
						expiration: time.Now().Add(-time.Minute),
					},
				},
			},
			want: 1,
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			w := &weight{
				values: tt.fields.values,
			}
			if got := w.value(); got != tt.want {
				t.Errorf("value() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_weight_isZero(t *testing.T) {
	type fields struct {
		values []weightValue
	}
	tests := []struct {
		name   string
		fields fields
		want   bool
	}{
		{
			name: "weight_isZero",
			fields: fields{
				values: []weightValue{
					{
						value:      1,
						expiration: time.Now().Add(time.Minute),
					},
				},
			},
			want: false,
		},
		{
			name: "weight_isZero",
			fields: fields{
				values: []weightValue{
					{
						value:      1,
						expiration: time.Now().Add(-time.Minute),
					},
				},
			},
			want: true,
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			w := &weight{
				values: tt.fields.values,
			}
			if got := w.isZero(); got != tt.want {
				t.Errorf("isZero() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_weight_addWithExpiration(t *testing.T) {
	type fields struct {
		values []weightValue
	}
	type args struct {
		value      float32
		expiration time.Time
	}
	tests := []struct {
		name   string
		fields fields
		args   args
	}{
		{
			name: "weight_addWithExpiration",
			fields: fields{
				values: []weightValue{},
			},
			args: args{
				value:      1,
				expiration: time.Now().Add(time.Second),
			},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			w := &weight{
				values: tt.fields.values,
			}
			w.addWithExpiration(tt.args.value, tt.args.expiration)
		})
	}
}

func Test_weight_addWithTTL(t *testing.T) {
	type fields struct {
		values []weightValue
	}
	type args struct {
		value float32
		ttl   time.Duration
	}
	tests := []struct {
		name   string
		fields fields
		args   args
	}{
		{
			name: "weight_addWithTTL",
			fields: fields{
				values: []weightValue{},
			},
			args: args{
				value: 1,
				ttl:   time.Second,
			},
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			w := &weight{
				values: tt.fields.values,
			}
			w.addWithTTL(tt.args.value, tt.args.ttl)
		})
	}
}

func Test_weight_snapshot(t *testing.T) {
	now := time.Now()
	t.Run("permanent and finite", func(t *testing.T) {
		w := newWeight()
		at := time.Unix(100, 0).UTC()
		exp := at.Add(time.Minute)
		w.addWithExpirationContribAt(1, time.Time{}, ContribID{}, at)
		w.addWithExpirationContribAt(2, exp, ContribID{}, at)
		for _, test := range []struct {
			at   time.Time
			want float32
		}{{at, 3}, {exp, 1}} {
			sum, deadline, found := w.snapshotAt(test.at, nil)
			if !found || sum != test.want || !deadline.IsZero() {
				t.Fatalf("at %v, got weight=%g, deadline=%v, found=%t", test.at, sum, deadline, found)
			}
		}
	})
	t.Run("empty", func(t *testing.T) {
		w := newWeight()
		sum, latest, nonZero := w.snapshot()
		if sum != 0 || !latest.IsZero() || nonZero {
			t.Fatalf("snapshot empty = (%v, %v, %v), want (0, zero, false)", sum, latest, nonZero)
		}
	})
	t.Run("sum, expiration and visibility of finite contributions", func(t *testing.T) {
		w := newWeight()
		w.addWithExpiration(1.5, now.Add(time.Minute))
		w.addWithExpiration(2.5, now.Add(2*time.Minute))
		w.addWithExpiration(7, now.Add(-time.Minute)) // already expired
		sum, latest, nonZero := w.snapshot()
		if got, want := sum, w.value(); got != want {
			t.Errorf("snapshot.sum = %v, want %v", got, want)
		}
		if want := now.Add(2 * time.Minute); !latest.Equal(want) {
			t.Errorf("snapshot.latest = %v, want %v", latest, want)
		}
		if nonZero == w.isZero() {
			t.Errorf("snapshot.nonZero = %v, isZero = %v (should be opposite)", nonZero, w.isZero())
		}
	})
	t.Run("all expired collapses to zero", func(t *testing.T) {
		w := newWeight()
		w.addWithExpiration(3, now.Add(-time.Minute))
		sum, latest, nonZero := w.snapshot()
		if sum != 0 || !latest.IsZero() || nonZero {
			t.Fatalf("snapshot all expired = (%v, %v, %v), want (0, zero, false)", sum, latest, nonZero)
		}
	})
}

// Test_weight_replace verifies replace swaps all contributions for a single
// one, recomputes the cached sum, and resets lastHLC (matching fresh-weight
// semantics).
func Test_weight_replace(t *testing.T) {
	w := newWeight()
	w.addWithExpiration(1, time.Now().Add(time.Hour))
	w.addWithExpiration(2, time.Now().Add(time.Hour))
	w.replace(7, time.Now().Add(time.Hour))
	if got := w.value(); got != 7 {
		t.Fatalf("value after replace = %v, want 7", got)
	}
	if len(w.values) != 1 {
		t.Fatalf("replace left %d contributions, want 1", len(w.values))
	}
	if !w.lastHLC.Equal(hlc.Timestamp{}) {
		t.Fatalf("replace did not reset lastHLC")
	}
}

// Test_weight_amortizedCompaction verifies that addWithExpiration triggers
// flushLocked() in-band when the slice grows past 2*lastFlushLen (with a floor
// of weightCompactMin), so a write-only edge cannot grow without bound.
func Test_weight_amortizedCompaction(t *testing.T) {
	w := newWeight()
	// Add many already-expired entries. Without amortized compaction these
	// would all accumulate; with it the slice must collapse to 0 once the
	// trigger fires.
	const n = 4096
	past := time.Now().Add(-time.Hour)
	for i := 0; i < n; i++ {
		w.addWithExpiration(1, past)
	}
	w.mu.Lock()
	live := len(w.values)
	w.mu.Unlock()
	// After the last in-band trigger, lastFlushLen drops to 0 (all expired),
	// so subsequent adds re-grow up to the floor before the next trigger.
	// The bound must therefore be the floor, not n.
	if live > weightCompactMin {
		t.Fatalf("expected slice bounded by floor, live=%d > %d", live, weightCompactMin)
	}
	// Sanity: peak slice growth between flushes is bounded by ~2x floor +
	// last flush size, never the full n.
	// (We can't observe the peak after the fact, but the post-state above
	// already guarantees the trigger fired at least once.)

	// Now mix live entries; trigger should still fire as the slice grows,
	// but live entries must survive.
	future := time.Now().Add(time.Hour)
	for i := 0; i < n; i++ {
		w.addWithExpiration(1, future)
	}
	w.mu.Lock()
	live = len(w.values)
	w.mu.Unlock()
	// Live entries must survive every compaction; expired ones from the
	// first loop get reclaimed, so the final live count is at least n.
	if live < n {
		t.Fatalf("live entries should survive compaction: got %d, want >= %d", live, n)
	}
	if got := w.value(); got != float32(n) {
		t.Fatalf("sum mismatch after compaction: got %v, want %v", got, n)
	}
}

// Test_weight_snapshotAt pins the caller-supplied-clock contract (#838): the
// SAME bucket answers differently depending only on the instant passed in,
// so a traversal that samples time.Now() once observes consistent liveness
// across every edge it visits.
func Test_weight_snapshotAt(t *testing.T) {
	base := time.Now()
	w := newWeight()
	w.addWithExpiration(2, base.Add(50*time.Millisecond))
	w.addWithExpiration(3, base.Add(200*time.Millisecond))

	if sum, latest, nonZero := w.snapshotAt(base, nil); !nonZero || sum != 5 || !latest.Equal(base.Add(200*time.Millisecond)) {
		t.Fatalf("snapshotAt(base) = (%v, %v, %v), want (5, +200ms, true)", sum, latest, nonZero)
	}
	// Between the two expirations only the later contribution survives.
	if sum, _, nonZero := w.snapshotAt(base.Add(100*time.Millisecond), nil); !nonZero || sum != 3 {
		t.Fatalf("snapshotAt(+100ms) sum = %v, want 3", sum)
	}
	// Past both expirations the bucket is fully decayed.
	if _, _, nonZero := w.snapshotAt(base.Add(300*time.Millisecond), nil); nonZero {
		t.Fatal("snapshotAt(+300ms) still nonZero, want decayed")
	}
}

// Test_weight_effectiveExcludesExpired pins #917: the effective weight returned
// by the contrib add path must equal the LIVE sum (what snapshot()/GetEdge
// reports), even when expired entries sit below the amortized compaction floor
// and no structural flush has fired. It also guards the perf intent of the
// 4f5d67f amortized trigger: a live-dominated run must not flush.
func Test_weight_effectiveExcludesExpired(t *testing.T) {
	base := time.Now()

	t.Run("expired below the compaction floor are excluded", func(t *testing.T) {
		w := newWeight()
		shortExp := base.Add(50 * time.Millisecond)
		for i := 0; i < 50; i++ { // 50 < weightCompactMin(64): the 2x trigger never fires
			if applied, _ := w.addWithExpirationContribAt(1, shortExp, ContribID{}, base); !applied {
				t.Fatalf("add %d not applied", i)
			}
		}
		now2 := base.Add(time.Second) // all 50 are now expired, none flushed
		_, effective := w.addWithExpirationContribAt(1, now2.Add(time.Hour), ContribID{}, now2)
		if effective != 1 {
			t.Fatalf("effective = %v, want 1 — must exclude the 50 expired contributions (unfixed code returns 51)", effective)
		}
		sum, _, _ := w.snapshot()
		if sum != effective {
			t.Fatalf("snapshot sum %v != add-path effective %v — write and read paths must agree", sum, effective)
		}
	})

	t.Run("ContribID dedup no-op also reports the live sum", func(t *testing.T) {
		w := newWeight()
		id := ContribID{0: 7}
		w.addWithExpirationContribAt(2, base.Add(time.Hour), id, base)                    // live, deduplicable
		w.addWithExpirationContribAt(5, base.Add(50*time.Millisecond), ContribID{}, base) // will expire
		now2 := base.Add(time.Second)
		applied, effective := w.addWithExpirationContribAt(2, now2.Add(time.Hour), id, now2) // replay
		if applied {
			t.Fatal("replay of a live ContribID must dedup")
		}
		if effective != 2 {
			t.Fatalf("dedup effective = %v, want 2 (unfixed code returns 7: 2 live + 5 expired-unflushed)", effective)
		}
	})

	t.Run("born-expired contribution reports the unchanged live sum", func(t *testing.T) {
		w := newWeight()
		w.addWithExpirationContribAt(2, base.Add(time.Hour), ContribID{1}, base)
		applied, effective := w.addWithExpirationContribAt(
			11,
			base.Add(-time.Second),
			ContribID{2},
			base,
		)
		if !applied {
			t.Fatal("born-expired contribution was not accepted")
		}
		if effective != 2 {
			t.Fatalf("effective = %v, want unchanged live sum 2", effective)
		}
		sum, _, _ := w.snapshotAt(base, nil)
		if sum != effective {
			t.Fatalf("snapshot sum %v != add-path effective %v", sum, effective)
		}
	})

	t.Run("permanent contributions are never flushed away", func(t *testing.T) {
		w := newWeight()
		w.addWithExpirationContribAt(3, time.Time{}, ContribID{}, base) // zero expiration = permanent
		_, effective := w.addWithExpirationContribAt(1, base.Add(time.Hour), ContribID{}, base.Add(time.Minute))
		if effective != 4 {
			t.Fatalf("effective = %v, want 4 (permanent entry must survive the minExp reconcile)", effective)
		}
	})

	t.Run("all-live adds below the trigger do not flush", func(t *testing.T) {
		w := newWeight()
		exp := base.Add(time.Hour)
		for i := 0; i < 60; i++ { // 60 < weightCompactMin(64)
			w.addWithExpirationContribAt(1, exp, ContribID{}, base)
		}
		w.mu.Lock()
		n, flushed := len(w.values), w.fold.Count
		w.mu.Unlock()
		if n != 60 || flushed != 0 {
			t.Fatalf("values=%d lastFlushLen=%d — live-dominated adds must stay O(1), no flush (minExp trigger must not fire when nothing expired)", n, flushed)
		}
		for _, check := range []struct{ adds, compacted int }{{5, 65}, {65, 65}, {1, 131}} {
			for range check.adds {
				w.addWithExpirationContribAt(1, exp, ContribID{}, base)
			}
			if w.fold.Count != check.compacted {
				t.Fatalf("after %d live Sources, last compacted length = %d, want %d", len(w.values), w.fold.Count, check.compacted)
			}
		}
	})
}

// BenchmarkWeightCausalAddBatch64 tracks the replicated Add hot path after
// per-contribution HLC and canonical float32 summation were introduced.
func BenchmarkWeightCausalAddBatch64(b *testing.B) {
	now := time.Now()
	expiration := now.Add(time.Hour)
	b.ReportAllocs()
	for b.Loop() {
		w := newWeight()
		for i := 0; i < 64; i++ {
			w.addWithExpirationContribHLCAt(1, expiration, ContribID{byte(i + 1)}, hlc.Timestamp{WallNs: int64(i + 1)}, now, nil)
		}
		w.snapshotAt(now, nil)
	}
}
