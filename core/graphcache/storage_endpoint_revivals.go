package graphcache

import (
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// EdgeEndpointRevivals carries the process-local postimages of one graph-first
// Edge write. It retains only implicit endpoints revived from a cold clock.
type EdgeEndpointRevivals[S comparable] map[S]endpointRevival

type endpointRevival struct {
	stamp      hlc.Timestamp
	expiration time.Time
}

func (r *EdgeEndpointRevivals[S]) record(key S, coldClock hlc.Timestamp, expiration time.Time) {
	if coldClock == (hlc.Timestamp{}) {
		// A later item in the same batch can revive an already warm
		// endpoint after an earlier born-expired Add touched it.
		coldClock = (*r)[key].stamp
		if coldClock == (hlc.Timestamp{}) {
			return
		}
	}
	if *r == nil {
		*r = make(EdgeEndpointRevivals[S])
	}
	(*r)[key] = endpointRevival{coldClock, expiration}
}

// StorageEdgeEndpointRevivalsPublished acknowledges an unstaged Edge write
// under the service publication cut, after its exact WAL effect commits. A
// missing or different durable postimage leaves that endpoint warm. Typed
// transactions use their own acknowledgement while holding the graph lock.
func (c *GraphCache[S, T]) StorageEdgeEndpointRevivalsPublished(keys StorageKeys[S], revivals EdgeEndpointRevivals[S]) {
	if len(revivals) == 0 || keys.SkipImplicitVertices {
		c.StoragePublished(keys)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storage == nil {
		return
	}
	var view *graphstore.ReadView
	var triedPin bool
	before := len(c.vertexHLC)
	for _, edge := range keys.Edges {
		for _, key := range [...]S{edge.Tail, edge.Head} {
			revival, captured := revivals[key]
			if !captured || c.vertexHLC[key] != revival.stamp {
				continue
			}
			value, expiration, present, cold := c.vertices.PeekResident(key)
			if !present || cold || !expiration.Equal(revival.expiration) {
				continue
			}
			if !triedPin {
				triedPin = true
				var err error
				view, err = c.storage.read()
				if err != nil {
					break
				}
				defer func() { _ = view.Close() }()
			}
			if view != nil && c.matchesEndpointRevival(view, key, value, revival) {
				c.releasePublishedVertexLocked(key, view)
			}
		}
	}
	c.compactPublishedVertexClocksLocked(before)
	c.storagePublished(keys, revivals)
}

func (c *GraphCache[S, T]) matchesEndpointRevival(view *graphstore.ReadView, key S, applied T, revival endpointRevival) bool {
	row, found, err := c.storage.rows.GetVertexBytes(view.Snapshot, view.Generation, key)
	if err != nil || !found || row.HLC != revival.stamp || !row.Expiration.Equal(revival.expiration) {
		return false
	}
	var implicit T
	if matches, err := c.storage.rows.ValueMatches(implicit, row.Value); !matches || err != nil {
		return false
	}
	if matches, err := c.storage.rows.ValueMatches(applied, row.Value); !matches || err != nil {
		return false
	}
	meta, found, err := c.storage.rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	return err == nil && found && meta.HLC == revival.stamp && meta.Expiration.Equal(revival.expiration)
}
