package graphcache

import "context"

// headIndex indexes one tail's outgoing edges by the original head key.
// GraphCache owns mutations under c.mu and drops an empty index after deletion.
type headIndex struct {
	radix *radix
	byKey map[string]vertexID
}

func newHeadIndex() *headIndex {
	return &headIndex{radix: newRadix(), byKey: make(map[string]vertexID)}
}

func (h *headIndex) insert(headID vertexID, key string) {
	h.byKey[key] = headID
	h.radix.insert(key)
}

func (h *headIndex) delete(headID vertexID, key string) (empty bool) {
	if id, ok := h.byKey[key]; ok && id == headID {
		delete(h.byKey, key)
		h.radix.delete(key)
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
		h.radix.walkPrefix(prefix, visit)
		return
	}
	h.radix.walkPrefixBound(prefix, after, false, visit)
}

// walkPrefixView excludes denied head intervals before resolving IDs.
func (h *headIndex) walkPrefixView(ctx context.Context, prefix, after string, fn func(string, vertexID) bool) {
	walkVisiblePrefix(ctx, h.radix, prefix, after, false, false, true, func(key string) bool {
		return fn(key, h.byKey[key])
	})
}
