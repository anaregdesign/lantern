package radix

import "sync"

// Tree is a concurrency-safe Patricia trie over byte strings. It keeps
// child labels sorted by their first byte for deterministic traversal and
// compresses runs of non-branching bytes into a single edge label.
type Tree struct {
	mu   sync.RWMutex
	root *node
	size int
}

// node is one node in the Patricia trie. The root has an empty label;
// every other node stores the byte string that distinguishes it from its
// parent. terminal marks whether the path from the root to this node
// represents a stored key (vs. an internal branching point only).
//
// children are sorted by children[i].label[0]; we keep them in a slice so
// the binary-search lookup is cache-friendly and so iteration is
// deterministic without an extra sort step.
type node struct {
	label    string
	terminal bool
	children []*node
}

// New returns an empty trie. The root node is allocated eagerly so
// every other code path can assume root is non-nil.
func New() *Tree {
	return &Tree{root: &node{}}
}

// len returns the number of stored keys. O(1).
func (r *Tree) len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.size
}

// Contains reports whether key is stored in the trie.
func (r *Tree) Contains(key string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	node := r.root
	for key != "" {
		_, child := node.findChild(key[0])
		if child == nil || len(key) < len(child.label) || key[:len(child.label)] != child.label {
			return false
		}
		key = key[len(child.label):]
		node = child
	}
	return node.terminal
}

// Insert adds key to the trie. It returns true iff the key was not
// already present (so the caller can keep an external count in sync
// without a second lookup).
func (r *Tree) Insert(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.insertAt(r.root, key) {
		r.size++
		return true
	}
	return false
}

// insertAt is the recursive workhorse for Insert. It returns true iff a
// new terminal was created.
func (r *Tree) insertAt(n *node, key string) bool {
	// Empty key at this node: mark this node terminal.
	if key == "" {
		if n.terminal {
			return false
		}
		n.terminal = true
		return true
	}
	idx, child := n.findChild(key[0])
	if child == nil {
		// No matching child — append a new leaf carrying the whole
		// remaining key as its edge label.
		n.insertChildAt(idx, &node{label: key, terminal: true})
		return true
	}
	common := commonPrefixLen(child.label, key)
	if common == len(child.label) {
		// Child's whole label is a prefix of the remaining key — descend.
		return r.insertAt(child, key[common:])
	}
	// Need to split the child: introduce an intermediate node that holds
	// the shared prefix, push the existing child's tail beneath it, and
	// attach the new key (or mark the intermediate terminal if the new
	// key ends exactly at the split point).
	tail := &node{
		label:    child.label[common:],
		terminal: child.terminal,
		children: child.children,
	}
	split := &node{
		label:    child.label[:common],
		children: []*node{tail},
	}
	n.children[idx] = split
	if common == len(key) {
		split.terminal = true
	} else {
		leaf := &node{label: key[common:], terminal: true}
		split.insertChildSorted(leaf)
	}
	return true
}

// Delete removes key. It returns true iff the key was present.
//
// Internal nodes left without a terminal and with a single child are
// collapsed back into their parent's edge so the tree stays Patricia-
// shaped after arbitrary Delete sequences (otherwise repeated Insert /
// Delete cycles would degrade prefix-walk performance).
func (r *Tree) Delete(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deleteAt(r.root, key) {
		r.size--
		return true
	}
	return false
}

// DeleteMany removes the supplied keys under one write lock and returns
// the number of keys removed.
func (r *Tree) DeleteMany(keys []string) int {
	if len(keys) == 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int
	for _, key := range keys {
		if r.deleteAt(r.root, key) {
			r.size--
			n++
		}
	}
	return n
}

func (r *Tree) deleteAt(n *node, key string) bool {
	if key == "" {
		if !n.terminal {
			return false
		}
		n.terminal = false
		return true
	}
	idx, child := n.findChild(key[0])
	if child == nil {
		return false
	}
	if len(key) < len(child.label) || key[:len(child.label)] != child.label {
		return false
	}
	if !r.deleteAt(child, key[len(child.label):]) {
		return false
	}
	// Post-deletion compaction. The child might be:
	//   (a) a leaf with no remaining terminal → drop it entirely;
	//   (b) an internal node with exactly one child and no terminal →
	//       merge it with that child by concatenating the labels.
	if !child.terminal && len(child.children) == 0 {
		n.children = append(n.children[:idx], n.children[idx+1:]...)
		return true
	}
	if !child.terminal && len(child.children) == 1 {
		only := child.children[0]
		only.label = child.label + only.label
		n.children[idx] = only
	}
	return true
}

// countPrefix returns the number of stored keys with prefix as a prefix.
// It walks the matching subtree; if prefix is empty this is O(size).
// A subtree-size cache would make this O(k) but is deferred until a
// benchmark proves it matters.
func (r *Tree) countPrefix(prefix string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	node, _, ok := r.descend(prefix)
	if !ok {
		return 0
	}
	n := 0
	countAll(node, &n)
	return n
}

// findChild returns the index at which a child keyed by b lives (or
// would live, for ordered insertion) and the child itself if present.
// Binary search keeps this O(log B) for branching factor B; in practice
// B is small (<16 for namespaced keys) so even a linear scan would be
// fine, but binary search costs nothing extra.
func (n *node) findChild(b byte) (int, *node) {
	lo, hi := 0, len(n.children)
	for lo < hi {
		mid := (lo + hi) / 2
		c := n.children[mid].label[0]
		switch {
		case c == b:
			return mid, n.children[mid]
		case c < b:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return lo, nil
}

func (n *node) insertChildAt(idx int, child *node) {
	n.children = append(n.children, nil)
	copy(n.children[idx+1:], n.children[idx:])
	n.children[idx] = child
}

func (n *node) insertChildSorted(child *node) {
	idx, existing := n.findChild(child.label[0])
	if existing != nil {
		// Caller bug: insertChildSorted is only used during split, when
		// the splitting code has just allocated a fresh intermediate
		// node whose only child is the surviving tail. A second Insert
		// at the same byte therefore cannot happen.
		panic("radix: insertChildSorted collision (caller bug)")
	}
	n.insertChildAt(idx, child)
}

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}
