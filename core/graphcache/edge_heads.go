package graphcache

// edgeHeadSet holds one tail's retained buckets. A tail with one head needs
// only the inline ID and bucket pointer. Tails with multiple heads use a map.
type edgeHeadSet struct {
	many   map[vertexID]*weight
	single *weight
	head   vertexID // Single head ID, or the XOR of the IDs in many.
}

func (h edgeHeadSet) get(id vertexID) *weight {
	if h.many != nil {
		return h.many[id]
	}
	if h.head == id {
		return h.single
	}
	return nil
}

func (h edgeHeadSet) count() int {
	if h.single != nil {
		return 1
	}
	return len(h.many)
}

func (h edgeHeadSet) all(yield func(vertexID, *weight) bool) {
	if h.single != nil {
		yield(h.head, h.single)
		return
	}
	for id, bucket := range h.many {
		if !yield(id, bucket) {
			return
		}
	}
}

// insertBucketLocked installs an absent bucket. The caller owns endpoint
// references, counters, and secondary index updates.
func (c *edgeCache[S]) insertBucketLocked(tail, head vertexID, bucket *weight) {
	heads := c.tf[tail]
	switch {
	case heads.many != nil:
		heads.many[head] = bucket
		heads.head ^= head
		c.tf[tail] = heads
	case heads.single == nil:
		c.tf[tail] = edgeHeadSet{head: head, single: bucket}
	default:
		c.tf[tail] = edgeHeadSet{
			head: heads.head ^ head,
			many: map[vertexID]*weight{heads.head: heads.single, head: bucket},
		}
	}
}

// replaceBucketLocked preserves adjacency membership. Rollback can restore a
// removed pointer after reattaching the original set and its head IDs.
func (c *edgeCache[S]) replaceBucketLocked(tail, head vertexID, bucket *weight) {
	heads := c.tf[tail]
	if heads.many != nil {
		heads.many[head] = bucket
		return
	}
	c.tf[tail] = edgeHeadSet{head: head, single: bucket}
}

// removeBucketLocked changes only adjacency and returns the same pointer held
// before removal. Demoting a tail releases its former map even after heavy churn.
func (c *edgeCache[S]) removeBucketLocked(tail, head vertexID) *weight {
	heads := c.tf[tail]
	bucket := heads.get(head)
	if bucket == nil {
		return nil
	}
	if heads.many == nil {
		delete(c.tf, tail)
		return bucket
	}
	delete(heads.many, head)
	heads.head ^= head
	if len(heads.many) == 1 {
		// The XOR identifies the one survivor without iterating a map
		// whose allocated size may still reflect a much larger degree.
		heads.single = heads.many[heads.head]
		heads.many = nil
	}
	c.tf[tail] = heads
	return bucket
}
