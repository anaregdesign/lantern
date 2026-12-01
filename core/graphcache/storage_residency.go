package graphcache

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

type storageResidency[S comparable, T any] struct {
	rows                *graphstore.Rows[S, T]
	db                  *graphstore.DB
	expectedGeneration  uint64
	fault               atomic.Pointer[error]
	recoveryAt          time.Time
	recoveryExpired     bool
	sourceOrderVerified atomic.Bool
	pending             storageSweep[S]
	structuralCursor    storageStructuralCursor[S]
	maintenance         func(func() error) error
}

// StorageBoundTo reports whether the cache restored its row access from db.
// A custom publication stager does not establish this binding.
func (c *GraphCache[S, T]) StorageBoundTo(db *graphstore.DB) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return db != nil && c.storage != nil && c.storage.db == db
}

// StorageError reports a required row that could not be hydrated. Recovery
// starts a fresh serving runtime. A failed read must never publish a partial
// mutation or a response built from incomplete state.
func (c *GraphCache[S, T]) StorageError() error {
	if c.storage != nil {
		if fault := c.storage.fault.Load(); fault != nil {
			return *fault
		}
	}
	return nil
}

func (s *storageResidency[S, T]) fence(err error) error {
	s.fault.CompareAndSwap(nil, &err)
	return err
}

func (s *storageResidency[S, T]) read() (*graphstore.ReadView, error) {
	view, err := s.db.Read()
	if err != nil {
		return nil, err
	}
	if s.expectedGeneration != 0 && view.Generation != s.expectedGeneration {
		return nil, errors.Join(graphstore.ErrGenerationChanged, view.Close())
	}
	return view, nil
}

func (s *storageResidency[S, T]) vertex(key S, expiry time.Time) (T, error) {
	var value T
	err := s.db.WithCommittedSnapshot(func(g uint64, snap *tarp.Snapshot) error {
		if s.expectedGeneration != 0 && g != s.expectedGeneration {
			return graphstore.ErrGenerationChanged
		}
		v, found, err := s.rows.GetVertex(snap, g, key)
		if err != nil {
			return err
		}
		if !found || !v.Expiration.Equal(expiry) {
			return fmt.Errorf("%w: cold vertex does not match the committed row", graphstore.ErrInvalidRow)
		}
		value = v.Value
		return nil
	})
	if err != nil {
		return value, s.fence(err)
	}
	return value, nil
}

// StoragePublished drops the payloads in a freshly committed publication
// without entering the aggregate graph lock, which a staged writer can own.
func (c *GraphCache[S, T]) StoragePublished(keys StorageKeys[S]) {
	if c.storage == nil {
		return
	}
	for _, key := range keys.Vertices {
		c.vertices.ReleaseValue(key)
	}
	releaseEdge := func(tail, head S) {
		if w := c.edges.bucket(tail, head); w != nil {
			c.storage.bindWeight(graphstore.EdgeKey[S]{Tail: tail, Head: head}, w)
		}
	}
	for _, e := range keys.Edges {
		releaseEdge(e.Tail, e.Head)
		c.vertices.ReleaseValue(e.Tail)
		c.vertices.ReleaseValue(e.Head)
	}
	for _, e := range keys.Contributions {
		releaseEdge(e.Tail, e.Head)
		c.vertices.ReleaseValue(e.Tail)
		c.vertices.ReleaseValue(e.Head)
	}
}

// StorageGenerationPublished releases the payloads of a newly installed
// complete image. The publisher owns the exclusive serving publication cut.
func (c *GraphCache[S, T]) StorageGenerationPublished() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storageGenerationPublishedLocked()
}

func (c *GraphCache[S, T]) storageGenerationPublishedLocked() {
	if c.storage == nil {
		return
	}
	c.vertices.SetValueLoader(c.storage.vertex)
	c.vertices.ReleaseValues()
	c.storage.pending = storageSweep[S]{}
	c.storage.structuralCursor = storageStructuralCursor[S]{}
	c.bindStorageGCHooks()
	c.releaseStorageIndexes()
	c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
		c.storage.bindGenerationWeight(graphstore.EdgeKey[S]{Tail: tail, Head: head}, w)
		return true
	})
}

// ReadVertex preserves the distinction between a missing vertex and an
// unreadable payload for clients of a disk-backed GraphCache.
func (c *GraphCache[S, T]) ReadVertex(key S) (T, bool, error) {
	v, ok, err := c.getVertex(key)
	if err != nil {
		return v, ok, err
	}
	return v, ok, c.StorageError()
}

func (c *GraphCache[S, T]) bindStorage(rows *graphstore.Rows[S, T], db *graphstore.DB) error {
	if rows == nil || db == nil {
		return errors.New("graphcache: storage requires bound rows and database")
	}
	c.storage = &storageResidency[S, T]{rows: rows, db: db}
	c.dict.edgeOnly = true
	c.vertices.SetValueLoader(c.storage.vertex)
	c.bindStorageGCHooks()
	c.releaseStorageIndexes()
	return nil
}
