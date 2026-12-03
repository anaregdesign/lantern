package graphcache

import (
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/hlc"
)

var ErrLifecycleEffectDenied = errors.New("graphcache: lifecycle reduction denied")

// WriteAdmission contains origin-local constraints evaluated on the same
// storage cut as the write. A nil admission is unconstrained. Effect rows
// carry only replayable data and never carry authorization decisions.
type WriteAdmission struct {
	RequireLiveEndpoints       bool
	CaptureLifecycleReductions bool
	// DenyLifecycleReduction, when present, is aligned with the input batch.
	DenyLifecycleReduction []bool
}

// DenyReduction records one denied input. An all-allowed batch requires no
// per-input allocation.
func (a *WriteAdmission) DenyReduction(index, count int) {
	if a.DenyLifecycleReduction == nil {
		a.DenyLifecycleReduction = make([]bool, count)
	}
	a.DenyLifecycleReduction[index] = true
}

type lifetimeBefore struct {
	expiration time.Time
	live       bool
}

func lifecycleReduction(old lifetimeBefore, next time.Time, now time.Time) bool {
	if !cache.IsLiveAt(next, now) {
		return true
	}
	return old.live && !next.IsZero() && (old.expiration.IsZero() || next.Before(old.expiration))
}

// Optional receipt effect capture reads touched resources only and simulates
// all admitted duplicate positions before any staged write becomes visible.
func vertexLifecycleReductions[S comparable, T any](items []VertexItem[S, T], accepted []int, now time.Time, readLifetime func(S) lifetimeBefore, admission *WriteAdmission) []bool {
	if admission == nil || !admission.CaptureLifecycleReductions {
		return nil
	}
	result := make([]bool, len(items))
	previous := make(map[S]lifetimeBefore, len(accepted))
	for _, index := range accepted {
		item := items[index]
		old, known := previous[item.Key]
		if !known {
			old = readLifetime(item.Key)
		}
		result[index] = lifecycleReduction(old, item.Expiration, now)
		previous[item.Key] = lifetimeBefore{expiration: item.Expiration, live: vertexItemLiveAt(item, now)}
	}
	return result
}

// These planners read only touched resources and simulate request-order
// duplicates. They mutate neither graph nor index, and allocate nothing when
// ingress supplied no effect restrictions (including trusted peer apply).
func (c *GraphCache[S, T]) validateVertexLifecycleLocked(items []VertexItem[S, T], accepted []int, now time.Time, all bool, admission *WriteAdmission) error {
	return validateVertexLifecycle(items, accepted, now, all, c.vertexLifetimeReaderLocked(nil, now), admission)
}

func validateVertexLifecycle[S comparable, T any](items []VertexItem[S, T], accepted []int, now time.Time, all bool, readLifetime func(S) lifetimeBefore, admission *WriteAdmission) error {
	if admission == nil || len(admission.DenyLifecycleReduction) == 0 {
		return nil
	}
	if len(admission.DenyLifecycleReduction) != len(items) {
		return errors.New("graphcache: lifecycle admission is not input-aligned")
	}
	previous := make(map[S]lifetimeBefore, len(items))
	check := func(i int) error {
		item := items[i]
		old, known := previous[item.Key]
		if !known {
			old = readLifetime(item.Key)
		}
		if admission.DenyLifecycleReduction[i] && lifecycleReduction(old, item.Expiration, now) {
			return ErrLifecycleEffectDenied
		}
		previous[item.Key] = lifetimeBefore{expiration: item.Expiration, live: vertexItemLiveAt(item, now)}
		return nil
	}
	if all {
		for i := range items {
			if err := check(i); err != nil {
				return err
			}
		}
	} else {
		for _, i := range accepted {
			if err := check(i); err != nil {
				return err
			}
		}
	}
	return nil
}
func (c *GraphCache[S, T]) validateEdgeLifecycleLocked(items []EdgeItem[S], accepted []int, now time.Time, all bool, admission *WriteAdmission) error {
	if admission == nil || len(admission.DenyLifecycleReduction) == 0 {
		return nil
	}
	if len(admission.DenyLifecycleReduction) != len(items) {
		return errors.New("graphcache: lifecycle admission is not input-aligned")
	}
	previous := make(map[EdgeKey[S]]lifetimeBefore, len(items))
	check := func(i int) error {
		item := items[i]
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		old, known := previous[key]
		if !known {
			old = c.edgeLifetimeLocked(key, now)
		}
		if admission.DenyLifecycleReduction[i] && lifecycleReduction(old, item.Expiration, now) {
			return ErrLifecycleEffectDenied
		}
		previous[key] = lifetimeBefore{expiration: item.Expiration, live: edgeItemLiveAt(item, now)}
		return nil
	}
	if all {
		for i := range items {
			if err := check(i); err != nil {
				return err
			}
		}
	} else {
		for _, i := range accepted {
			if err := check(i); err != nil {
				return err
			}
		}
	}
	return nil
}
func (c *GraphCache[S, T]) validateEdgeHLCLifecycleLocked(items []EdgeItem[S], ts hlc.Timestamp, now time.Time, admission *WriteAdmission, owner *AppliedEdgeRemovals[S]) error {
	if admission == nil || len(admission.DenyLifecycleReduction) == 0 {
		return nil
	}
	if len(admission.DenyLifecycleReduction) != len(items) {
		return errors.New("graphcache: lifecycle admission is not input-aligned")
	}
	accepted := make([]int, 0, len(items))
	for i, item := range items {
		key := EdgeKey[S]{Tail: item.Tail, Head: item.Head}
		if c.edgeAdmissionStateLocked(key, owner).transition(resetWrite, ts, now) != supersededWrite {
			accepted = append(accepted, i)
		}
	}
	return c.validateEdgeLifecycleLocked(items, accepted, now, false, admission)
}

// Read retained live contributions without flushing the bucket. A permanent
// contribution means an unbounded lifetime, including a zero aggregate weight.
func (c *GraphCache[S, T]) edgeLifetimeLocked(key EdgeKey[S], now time.Time) lifetimeBefore {
	tail, head, known := c.edges.lookupIDs(key.Tail, key.Head)
	if !known {
		return lifetimeBefore{}
	}
	c.edges.mu.RLock()
	weight := c.edges.tf[tail].get(head)
	c.edges.mu.RUnlock()
	if weight == nil {
		return lifetimeBefore{}
	}
	weight.mu.Lock()
	defer weight.mu.Unlock()
	if weight.cold {
		summary, err := weight.coldSummaryLocked(now, c.edges.edgeReader(key.Tail, key.Head).load)
		if err != nil {
			return lifetimeBefore{}
		}
		return lifetimeBefore{expiration: summary.Expiration(), live: summary.Count > 0}
	}
	var old lifetimeBefore
	for _, value := range weight.values {
		if !cache.IsLiveAt(value.expiration, now) {
			continue
		}
		old.live = true
		if value.expiration.IsZero() {
			old.expiration = time.Time{}
			return old
		}
		if value.expiration.After(old.expiration) {
			old.expiration = value.expiration
		}
	}
	return old
}
