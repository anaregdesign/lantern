package graphcache

import (
	"context"
	"time"
)

// SnapshotGraphContext captures an admitted query view under one read lock.
// Hidden values and contribution arrays are never copied. Private replication
// and persistence continue to use the complete SnapshotGraph boundary.
func (c *GraphCache[S, T]) SnapshotGraphContext(ctx context.Context) (GraphSnapshot[S, T], error) {
	if err := ctx.Err(); err != nil {
		return GraphSnapshot[S, T]{}, err
	}
	view := queryViewFromContext(ctx)
	c.lockGraphRead()
	defer c.unlockGraphRead()
	if err := c.checkCompatibilityEdgeCaptureLocked(ctx, false); err != nil {
		return GraphSnapshot[S, T]{}, err
	}
	now := time.Now()
	if view == nil {
		snapshot := c.snapshotGraphRLocked(now)
		if err := c.StorageError(); err != nil {
			return GraphSnapshot[S, T]{}, err
		}
		if err := ctx.Err(); err != nil {
			return GraphSnapshot[S, T]{}, err
		}
		return snapshot, nil
	}
	var snapshot GraphSnapshot[S, T]
	visible := make(map[S]bool)
	if c.prefixKeys != nil {
		c.walkVertexPrefix(ctx, "", "", true, false, false, func(projected string) bool {
			if ctx.Err() != nil {
				return false
			}
			key := c.prefixKeys.decode(projected)
			value, expiration, found, cold := c.vertices.PeekResident(key)
			if !found || !expiration.IsZero() && !now.Before(expiration) {
				return true
			}
			stamp := c.vertexHLC[key]
			if cold {
				vertex, err := c.storage.currentColdVertex(key, expiration)
				if err != nil {
					return false
				}
				value, stamp = vertex.Value, vertex.HLC
			}
			visible[key] = true
			snapshot.Vertices = append(snapshot.Vertices, SnapshotVertex[S, T]{Key: key, Value: value, Expiration: expiration, HLC: stamp})
			return true
		})
	}
	c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
		if ctx.Err() != nil {
			return false
		}
		if !visible[tail] || !visible[head] || !c.queryEdgeVisible(view, tail, head) {
			return true
		}
		contributions, ts, live := w.snapshotEntry(now, c.edges.edgeReader(tail, head).load)
		if live {
			snapshot.Edges = append(snapshot.Edges, SnapshotEdge[S]{Tail: tail, Head: head, HLC: ts, Contributions: contributions})
		}
		return true
	})
	if err := ctx.Err(); err != nil {
		return GraphSnapshot[S, T]{}, err
	}
	if err := c.StorageError(); err != nil {
		return GraphSnapshot[S, T]{}, err
	}
	return snapshot, nil
}
