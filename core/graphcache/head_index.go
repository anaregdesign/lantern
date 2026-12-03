package graphcache

import (
	"context"

	"github.com/anaregdesign/lantern/core/graphcache/internal/radix"
)

// headIndex indexes one tail's outgoing edges by the original head key.
// GraphCache owns mutations under c.mu and drops an empty index after deletion.
type headIndex struct {
	radix *radix.Tree
	byKey map[string]vertexID
}

func newHeadIndex() *headIndex {
	return &headIndex{radix: radix.New(), byKey: make(map[string]vertexID)}
}

func (h *headIndex) insert(headID vertexID, key string) {
	h.byKey[key] = headID
	h.radix.Insert(key)
}

func (h *headIndex) delete(headID vertexID, key string) (empty bool) {
	if id, ok := h.byKey[key]; ok && id == headID {
		delete(h.byKey, key)
		h.radix.Delete(key)
	}
	return len(h.byKey) == 0
}

func (h *headIndex) walkPrefix(prefix string, fn func(string, vertexID) bool) {
	h.walkPrefixBound(prefix, "", fn)
}

// walkPrefixBound resumes strictly after the previous page's last head.
func (h *headIndex) walkPrefixBound(prefix, after string, fn func(string, vertexID) bool) {
	visit := func(key string) bool { return fn(key, h.byKey[key]) }
	if after == "" {
		h.radix.WalkPrefix(prefix, visit)
		return
	}
	h.radix.WalkPrefixBound(prefix, after, false, visit)
}

// walkPrefixView excludes denied head intervals before resolving IDs.
func (h *headIndex) walkPrefixView(ctx context.Context, prefix, after string, fn func(string, vertexID) bool) {
	walkVisiblePrefix(ctx, h.radix, prefix, after, false, false, true, func(key string) bool {
		return fn(key, h.byKey[key])
	})
}
