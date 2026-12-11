package dataruntime

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

const diskSearchBaseCounter = "lantern/search/base-id/1"

type tarpSearchStartup struct {
	corpus         string
	fingerprint    string
	project        func(string, *pb.Vertex) search.Document
	analyzer       search.Analyzer
	scorer         search.Scorer
	options        []search.IndexOption
	maxChangeBytes int
	maxChangeKeys  int
	lazyBoot       bool
}

// openDiskSearch selects the currently certified derived base or constructs a
// new base from a pinned validated source. Call before admitting requests.
func (r *tarpRelay) openDiskSearch(ctx context.Context, derived *tarpstorage.SearchDB, config tarpSearchStartup) (uint64, error) {
	if r.diskSearch != nil || derived == nil || config.project == nil || config.analyzer == nil ||
		config.corpus == "" || config.fingerprint == "" || config.maxChangeBytes <= 0 || config.maxChangeKeys <= 0 {
		return 0, errTarpSearchCut
	}
	if err := r.ensureTarpSearchSource(ctx); err != nil {
		return 0, err
	}
	view, err := r.db.Read()
	if err != nil {
		return 0, err
	}
	defer func() { _ = view.Close() }()
	source, err := captureTarpDiskSearchInput(ctx, view, config.corpus, config.fingerprint, time.Now(), config.project)
	if err != nil {
		return 0, err
	}
	id, base, err := reusableTarpSearchBase(ctx, view, source, derived, config)
	if err != nil && !errors.Is(err, search.ErrIndexIncomplete) {
		return 0, err
	}
	if base == nil {
		if config.lazyBoot {
			// Only a fresh sidecar can build an empty base before starting
			// the worker that resolves and retires abandoned bases.
			if _, err := readTarpSearchBaseCounter(ctx, derived); !errors.Is(err, tarp.ErrNotFound) {
				if err == nil {
					err = search.ErrIndexIncomplete
				}
				return 0, err
			}
			if err := source.requireEmpty(ctx); err != nil {
				return 0, err
			}
		}
		id, base, err = r.buildTarpSearchBase(ctx, source, derived, config, id)
		if err != nil {
			return 0, err
		}
	}
	r.diskSearch = &tarpDiskSearchReader{project: config.project, maxChangeBytes: config.maxChangeBytes, maxChangeKeys: config.maxChangeKeys}
	r.diskSearch.base.Store(base)
	r.trackSearch = true
	return id, nil
}

func reusableTarpSearchBase(ctx context.Context, view *graphstore.ReadView, input tarpDiskSearchInput, derived *tarpstorage.SearchDB, config tarpSearchStartup) (uint64, *search.DiskIndex, error) {
	ref, err := readTarpSearchBaseRef(ctx, view)
	if errors.Is(err, tarp.ErrNotFound) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	base := ref.Source
	if base.Store != input.source.Store || base.Corpus != config.corpus || base.Fingerprint != config.fingerprint || base.Epoch != input.source.Epoch || base.Watermark.After(input.source.Watermark) {
		return ref.ID, nil, search.ErrIndexIncomplete
	}
	if err := visitTarpSearchChanges(ctx, view.Snapshot, view.Generation, input.changeCut, base.Sequence, base.Digest, config.maxChangeBytes, config.maxChangeKeys, func(uint64, string) error { return nil }); err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return ref.ID, nil, errors.Join(search.ErrIndexIncomplete, err)
	}
	idx, err := openSelectedTarpSearchBase(ctx, view, derived, config.analyzer, config.scorer, config.options...)
	return ref.ID, idx, err
}

func (r *tarpRelay) buildTarpSearchBase(ctx context.Context, input tarpDiskSearchInput, derived *tarpstorage.SearchDB, config tarpSearchStartup, selectedID uint64) (uint64, *search.DiskIndex, error) {
	id, err := reserveTarpSearchBase(ctx, derived, selectedID)
	if err != nil {
		return 0, nil, err
	}
	if err := input.build(ctx, derived, id, config.analyzer, config.options...); err != nil {
		return 0, nil, err
	}
	ref := tarpSearchBaseRef{ID: id, Source: input.source}
	if err := selectTarpSearchBase(ctx, r.db, derived, ref, config.analyzer, config.scorer, config.maxChangeBytes, config.maxChangeKeys, config.options...); err != nil {
		return 0, nil, err
	}
	idx, err := search.OpenDiskIndex(ctx, derived, id, ref.Source, config.analyzer, config.scorer, config.options...)
	return id, idx, err
}

// reserveTarpSearchBase allocates monotonically within this sidecar. After
// sidecar loss, only Graph's currently persisted selector reserves an old ID.
func reserveTarpSearchBase(ctx context.Context, derived *tarpstorage.SearchDB, selectedID uint64) (uint64, error) {
	id, err := readTarpSearchBaseCounter(ctx, derived)
	if err != nil && !errors.Is(err, tarp.ErrNotFound) {
		return 0, err
	}
	if selectedID != 0 && id == selectedID-1 {
		id = selectedID
	}
	if id == math.MaxUint64 {
		return 0, errTarpSearchCut
	}
	id++
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return id, derived.Put([]byte(diskSearchBaseCounter), binary.BigEndian.AppendUint64(nil, id))
}

func readTarpSearchBaseCounter(ctx context.Context, derived *tarpstorage.SearchDB) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	snap, err := derived.Snapshot()
	if err != nil {
		return 0, err
	}
	defer func() { _ = snap.Close() }()
	raw, err := tarpstorage.SearchRecords.Read(ctx, snap, []byte(diskSearchBaseCounter), func(width int64) error {
		if width != 8 {
			return errTarpSearchCut
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(raw), nil
}

// ClearDiskSearchSelection invalidates the last selected base before
// serving writes with Search disabled and without recording Search changes.
func (r *ServingRuntime) ClearDiskSearchSelection(ctx context.Context) error {
	if r == nil || r.tarp == nil || r.tarp.searchRefresh != nil || r.closed.Load() {
		return errTarpSearchCut
	}
	return r.tarp.db.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		key := tarpServiceKey(gen, tarpSearchBase)
		if _, err := readTarpSearchSelector(ctx, snap, gen); err == nil {
			batch.Delete(key)
		} else if !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
		cut, err := readTarpSearchCut(ctx, snap, gen)
		if errors.Is(err, tarp.ErrNotFound) {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if !cut.disabled {
			cut.discard()
			cut.disabled = true
			batch.Put(tarpServiceKey(gen, tarpSearchSource), cut.encode())
		}
		return ctx.Err()
	})
}

// Initialize an empty Search change stream when enabling Search on a Graph
// that has no active Search source.
func (r *tarpRelay) ensureTarpSearchSource(ctx context.Context) error {
	return r.db.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := readTarpSearchCut(ctx, snap, gen)
		if err == nil && !cut.disabled {
			return nil
		}
		if err != nil && !errors.Is(err, tarp.ErrNotFound) {
			return err
		}
		relay, err := r.readCut(snap, gen)
		if err != nil {
			return err
		}
		batch.Put(tarpServiceKey(gen, tarpSearchSource), r.newTarpSearchSource(gen, relay.digest, cut).encode())
		return ctx.Err()
	})
}

func (r *tarpRelay) newTarpSearchSource(gen uint64, relayDigest [sha256.Size]byte, cut tarpSearchCut) tarpSearchCut {
	node := r.db.NodeID()
	digest := sha256.New()
	digest.Write([]byte("Lantern disk Search source 2"))
	digest.Write(node[:])
	digest.Write(binary.BigEndian.AppendUint64(nil, gen))
	digest.Write(relayDigest[:])
	digest.Write(cut.digest[:])
	cut.epoch = gen
	cut.first = cut.last + 1
	cut.disabled = false
	copy(cut.digest[:], digest.Sum(nil))
	return cut
}
