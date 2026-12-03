package radix

import "strings"

// WalkPrefix invokes fn for every stored key that has prefix as a
// prefix, in lexicographic order. fn may return false to stop the walk
// early. WalkPrefix holds the read lock for the whole traversal, so fn
// must not call back into a write path on the same radix.
func (r *Tree) WalkPrefix(prefix string, fn func(key string) bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	r.walkPrefixLocked(prefix, fn)
}

// WithPrefixWalk holds the tree's read lock while fn uses the walk closure.
// It lets the caller establish the lock order before streaming candidates.
// The walk closure is valid only during fn.
func (r *Tree) WithPrefixWalk(prefix string, fn func(walk func(func(string) bool))) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	fn(func(visit func(string) bool) { r.walkPrefixLocked(prefix, visit) })
}

// walkPrefixLocked is WalkPrefix without synchronization. Caller holds at
// least r.mu.RLock.
func (r *Tree) walkPrefixLocked(prefix string, fn func(key string) bool) {
	node, buf := r.prefixPath(prefix)
	if node != nil {
		walkAll(node, &buf, fn)
	}
}

// WalkPrefixDesc is the descending-order sibling of WalkPrefix (#898): it
// visits every stored key that has prefix as a prefix in REVERSE lexicographic
// order. Children are stored sorted, so descending order is a post-order walk
// that recurses children high-to-low and emits a node's own terminal LAST —
// the terminal is the shortest key in its subtree (a prefix sorts before its
// extensions), so it is the smallest and therefore comes last descending.
func (r *Tree) WalkPrefixDesc(prefix string, fn func(key string) bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	node, buf := r.prefixPath(prefix)
	if node != nil {
		walkAllDesc(node, &buf, fn)
	}
}

// WalkPrefixBoundDesc is the descending-order, seek-aware sibling of
// WalkPrefixBound (#898): it visits, in REVERSE lexicographic order, every
// stored key that has prefix as a prefix AND sits below bound — strictly less
// than bound when inclusive is false (the resume-after-cursor case a
// descending page needs), or <= bound when inclusive is true. Children are
// sorted, so whole subtrees above bound are skipped without being visited — a
// resumed descending page costs O(depth + page), not O(everything above the
// cursor). Descending callers pass the previous page's last (smallest) key
// as the bound to resume from.
func (r *Tree) WalkPrefixBoundDesc(prefix, bound string, inclusive bool, fn func(key string) bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	node, buf := r.prefixPath(prefix)
	if node != nil {
		walkBoundDesc(node, &buf, bound, inclusive, fn)
	}
}

// WalkPrefixBound is the seek-aware sibling of WalkPrefix (#836): it visits,
// in lexicographic order, every stored key that has prefix as a prefix AND
// sits past bound — strictly greater when inclusive is false (the resume-
// after-cursor case), or >= bound when inclusive is true (the resume-AT case
// the edge scan needs for its partially-consumed tail). Children are sorted,
// so whole subtrees on the wrong side of bound are skipped without being
// visited — a resumed page costs O(depth + page), not O(everything before
// the cursor). A bound lexicographically below the prefix subtree permits
// the entire subtree.
func (r *Tree) WalkPrefixBound(prefix, bound string, inclusive bool, fn func(key string) bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	node, buf := r.prefixPath(prefix)
	if node != nil {
		walkBound(node, &buf, bound, inclusive, fn)
	}
}

// WalkRange visits keys in the half-open interval from lower to upper. An
// empty upper bound leaves the interval unbounded. The callback may stop
// traversal by returning false.
func (r *Tree) WalkRange(lower, upper string, desc bool, fn func(string) bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	buf := make([]byte, 0, 32)
	if desc {
		visit := func(key string) bool { return key >= lower && fn(key) }
		if upper == "" {
			walkAllDesc(r.root, &buf, visit)
		} else {
			walkBoundDesc(r.root, &buf, upper, false, visit)
		}
	} else {
		walkBound(r.root, &buf, lower, true, func(key string) bool {
			return (upper == "" || key < upper) && fn(key)
		})
	}
}

// walkBound visits the terminals under n (whose accumulated path is *buf)
// that satisfy the bound, pruning subtrees that provably cannot. The three
// path-vs-bound relationships drive it:
//
//   - path > bound: every key below starts with path, so all qualify —
//     degrade to the plain walkAll.
//   - path is not a prefix of bound (and path <= bound): every key below
//     shares path's divergence point with bound, so all compare < bound —
//     skip the whole subtree.
//   - path is a (possibly equal) prefix of bound: the boundary chain. The
//     terminal at exactly bound is emitted only when inclusive; children are
//     binary-searched so subtrees entirely below the bound's next byte are
//     skipped, the one straddling it recurses, and everything after it walks
//     freely.
func walkBound(n *node, buf *[]byte, bound string, inclusive bool, fn func(string) bool) bool {
	path := string(*buf)
	if path > bound {
		return walkAll(n, buf, fn)
	}
	if !strings.HasPrefix(bound, path) {
		// path <= bound and diverges from it: everything below is < bound.
		return true
	}
	rest := bound[len(path):]
	if rest == "" {
		// path == bound: emit the exact-match terminal only when inclusive;
		// every child subtree is strictly greater and walks freely.
		if n.terminal && inclusive {
			if !fn(path) {
				return false
			}
		}
		for _, c := range n.children {
			*buf = append(*buf, c.label...)
			ok := walkAll(c, buf, fn)
			*buf = (*buf)[:len(*buf)-len(c.label)]
			if !ok {
				return false
			}
		}
		return true
	}
	// path is a proper prefix of bound: the terminal here is < bound (skip).
	// Find the first child that could reach the bound: children with a first
	// byte below rest[0] are entirely < bound.
	idx, exact := n.findChild(rest[0])
	if exact == nil {
		// No child straddles the boundary byte; children from idx on are
		// strictly greater.
	} else {
		c := exact
		m := len(c.label)
		if len(rest) < m {
			m = len(rest)
		}
		switch {
		case c.label[:m] < rest[:m]:
			// Entire child subtree < bound (diverges below) — skip it and
			// continue with the strictly-greater children after it.
			idx++
		case c.label[:m] > rest[:m]:
			// Entire child subtree > bound (diverges above while sharing the
			// boundary byte) — walk it freely here; the tail loop below skips
			// the boundary byte and would otherwise drop it.
			*buf = append(*buf, c.label...)
			ok := walkAll(c, buf, fn)
			*buf = (*buf)[:len(*buf)-len(c.label)]
			if !ok {
				return false
			}
			idx++
		default:
			// Shared prefix for the full overlap: the child either still
			// tracks the bound (label consumed by rest → recurse) or has
			// already overrun it (label longer than rest → path+label starts
			// with bound and is longer, i.e. strictly greater → walk freely;
			// walkBound's path>bound arm handles that uniformly).
			*buf = append(*buf, c.label...)
			ok := walkBound(c, buf, bound, inclusive, fn)
			*buf = (*buf)[:len(*buf)-len(c.label)]
			if !ok {
				return false
			}
			idx++
		}
	}
	for _, c := range n.children[idx:] {
		if c.label[0] < rest[0] {
			continue
		}
		if c.label[0] == rest[0] {
			// Only reachable when exact was handled above; skip defensively.
			continue
		}
		*buf = append(*buf, c.label...)
		ok := walkAll(c, buf, fn)
		*buf = (*buf)[:len(*buf)-len(c.label)]
		if !ok {
			return false
		}
	}
	return true
}

// prefixPath prepares the starting node and its complete path under a read lock.
func (r *Tree) prefixPath(prefix string) (*node, []byte) {
	node, path, ok := r.descend(prefix)
	if !ok {
		return nil, nil
	}
	return node, append(make([]byte, 0, len(path)+16), path...)
}

// descend returns the node at the root of the subtree matching prefix and
// the full path to that node. A prefix can end within a compressed label:
// "ab" also matches all keys under an edge labeled "abcdef".
func (r *Tree) descend(prefix string) (*node, string, bool) {
	n := r.root
	consumed := ""
	for {
		if prefix == "" {
			return n, consumed, true
		}
		_, child := n.findChild(prefix[0])
		if child == nil {
			return nil, "", false
		}
		if len(prefix) < len(child.label) {
			if child.label[:len(prefix)] != prefix {
				return nil, "", false
			}
			return child, consumed + child.label, true
		}
		if prefix[:len(child.label)] != child.label {
			return nil, "", false
		}
		consumed += child.label
		prefix = prefix[len(child.label):]
		n = child
	}
}

// walkAll visits every terminal in the subtree rooted at n. The accumulated
// path lives in a single shared byte buffer that is appended on descent and
// truncated on ascent (#836), so a walk allocates one string per EMITTED
// terminal instead of one per visited node edge. fn returning false aborts
// the walk; the boolean propagates up so iteration stops promptly.
func walkAll(n *node, buf *[]byte, fn func(string) bool) bool {
	if n.terminal {
		if !fn(string(*buf)) {
			return false
		}
	}
	for _, c := range n.children {
		*buf = append(*buf, c.label...)
		ok := walkAll(c, buf, fn)
		*buf = (*buf)[:len(*buf)-len(c.label)]
		if !ok {
			return false
		}
	}
	return true
}

// walkAllDesc visits every terminal in the subtree rooted at n in REVERSE
// lexicographic order (#898): the mirror of walkAll. It recurses the sorted
// children high-to-low and emits n's own terminal LAST, since n's path is a
// prefix of every child key and a prefix sorts before its extensions (so the
// terminal is the smallest key in the subtree). Shared-buffer append/truncate
// discipline and the false-aborts-the-walk contract are identical to walkAll.
func walkAllDesc(n *node, buf *[]byte, fn func(string) bool) bool {
	for i := len(n.children) - 1; i >= 0; i-- {
		c := n.children[i]
		*buf = append(*buf, c.label...)
		ok := walkAllDesc(c, buf, fn)
		*buf = (*buf)[:len(*buf)-len(c.label)]
		if !ok {
			return false
		}
	}
	if n.terminal {
		if !fn(string(*buf)) {
			return false
		}
	}
	return true
}

// walkBoundDesc is the descending mirror of walkBound (#898): it visits, in
// REVERSE lexicographic order, the terminals under n that satisfy the upper
// bound (< bound, or <= bound when inclusive), pruning subtrees that provably
// cannot. Every key below n starts with path = string(*buf) and is therefore
// >= path, which drives the three path-vs-bound relationships:
//
//   - path > bound: every key below is >= path > bound, so none qualify —
//     skip the whole subtree.
//   - path is not a prefix of bound (and path <= bound): path diverges below
//     bound, so every key below is < bound — walk it all descending.
//   - path is a (possibly equal) prefix of bound: the boundary chain. When
//     path == bound only the exact-match terminal qualifies, and only when
//     inclusive (all children are strictly greater — skip them). Otherwise
//     children are visited high-to-low; those above the boundary byte are
//     skipped, the one straddling it recurses, those below it walk freely,
//     and n's own terminal (a proper prefix of bound, hence < bound) is
//     emitted LAST.
func walkBoundDesc(n *node, buf *[]byte, bound string, inclusive bool, fn func(string) bool) bool {
	path := string(*buf)
	if path > bound {
		return true
	}
	if !strings.HasPrefix(bound, path) {
		// path <= bound and diverges from it: everything below is < bound.
		return walkAllDesc(n, buf, fn)
	}
	rest := bound[len(path):]
	if rest == "" {
		// path == bound: every child subtree is strictly greater (skip);
		// the exact-match terminal qualifies only when inclusive.
		if n.terminal && inclusive {
			if !fn(path) {
				return false
			}
		}
		return true
	}
	// path is a proper prefix of bound. Iterate children high-to-low so the
	// walk stays descending: children above the boundary byte are > bound
	// (skip), the one at the boundary byte straddles (recurse), and children
	// below it are entirely < bound (walk freely). Exactly one child can
	// carry the boundary byte, since children are keyed by distinct first
	// bytes.
	for i := len(n.children) - 1; i >= 0; i-- {
		c := n.children[i]
		switch {
		case c.label[0] > rest[0]:
			// Subtree diverges above bound — every key > bound, skip.
			continue
		case c.label[0] == rest[0]:
			// Straddling child — recurse; walkBoundDesc's own cases resolve
			// whether the child's extended path lands above, below, or on
			// the bound.
			*buf = append(*buf, c.label...)
			ok := walkBoundDesc(c, buf, bound, inclusive, fn)
			*buf = (*buf)[:len(*buf)-len(c.label)]
			if !ok {
				return false
			}
		default:
			// c.label[0] < rest[0]: subtree diverges below bound — every key
			// < bound, walk it all descending.
			*buf = append(*buf, c.label...)
			ok := walkAllDesc(c, buf, fn)
			*buf = (*buf)[:len(*buf)-len(c.label)]
			if !ok {
				return false
			}
		}
	}
	// n's terminal is a proper prefix of bound, hence strictly < bound — it is
	// the smallest key in this subtree, so descending order emits it last.
	if n.terminal {
		if !fn(path) {
			return false
		}
	}
	return true
}

func countAll(n *node, into *int) {
	if n.terminal {
		*into++
	}
	for _, c := range n.children {
		countAll(c, into)
	}
}
