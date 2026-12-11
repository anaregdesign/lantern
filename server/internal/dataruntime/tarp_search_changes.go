package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// Search source rows live in the authoritative Graph commit. The accepted
// sequence is independent of local relay sequence and storage generations.
const (
	tarpSearchSource        byte = 24
	tarpSearchChange        byte = 25
	searchChangeChunkBytes       = 64 << 10
	searchChangeMaxKeyBytes      = 1 << 20
	searchJournalMaxBytes        = 8 << 20
	searchJournalMaxKeys         = 4096
	searchJournalMaxRows         = 2 * searchJournalMaxKeys // a payload and footer per key in the smallest batch
	searchChangeFooterBytes      = 4 + 8 + 8 + sha256.Size
	searchSourceCutBytes         = 4 + 7*8 + sha256.Size + 1
)

type tarpSearchCut struct {
	epoch       uint64
	last        uint64
	first       uint64 // oldest usable sequence, or last+1 after invalidation
	retiring    uint64 // oldest obsolete sequence still held on this cut, or zero
	retiredLast uint64 // last physically present obsolete sequence, or zero
	usage       tarpSearchJournalUsage
	digest      [sha256.Size]byte
	disabled    bool
}

type tarpSearchJournalUsage struct {
	bytes uint64 // encoded key + value bytes on the latest selected Graph cut
	keys  uint64 // changed Vertex identities, counted once per sequence
}

var errTarpSearchCut = errors.New("invalid Tarp Search source cut")

func (c tarpSearchCut) valid() bool {
	if c.epoch == 0 || c.last == math.MaxUint64 || c.first == 0 || c.first > c.last+1 ||
		c.usage.bytes > searchJournalMaxBytes || c.usage.keys > searchJournalMaxKeys || (c.usage.keys == 0) != (c.usage.bytes == 0) {
		return false
	}
	if c.retiring != 0 {
		return c.retiring <= c.retiredLast && c.retiredLast < c.first && c.first == c.last+1 &&
			c.retiredLast-c.retiring+1 <= c.usage.keys
	}
	if c.retiredLast != 0 {
		return false
	}
	if c.disabled {
		return c.first == c.last+1 && c.usage.keys == 0
	}
	return (c.first > c.last) == (c.usage.keys == 0) && c.last+1-c.first <= c.usage.keys
}

// discard makes the current suffix unavailable to all new readers before
// reclaiming its rows. Future writes may append again once the old rows drain.
func (c *tarpSearchCut) discard() {
	if c.first <= c.last {
		c.retiring, c.retiredLast = c.first, c.last
		c.first = c.last + 1
	}
}

func (c tarpSearchCut) encode() []byte {
	b := binary.BigEndian.AppendUint64([]byte("LNS2"), c.epoch)
	b = binary.BigEndian.AppendUint64(b, c.last)
	b = binary.BigEndian.AppendUint64(b, c.first)
	b = binary.BigEndian.AppendUint64(b, c.retiring)
	b = binary.BigEndian.AppendUint64(b, c.retiredLast)
	b = binary.BigEndian.AppendUint64(b, c.usage.bytes)
	b = binary.BigEndian.AppendUint64(b, c.usage.keys)
	b = append(b, c.digest[:]...)
	if c.disabled {
		return append(b, 1)
	}
	return append(b, 0)
}

func readTarpSearchCut(ctx context.Context, snap *tarp.Snapshot, gen uint64) (tarpSearchCut, error) {
	b, err := tarpstorage.GraphRecords.Read(ctx, snap, tarpServiceKey(gen, tarpSearchSource), func(width int64) error {
		if width != searchSourceCutBytes {
			return errTarpSearchCut
		}
		return nil
	})
	if err != nil {
		return tarpSearchCut{}, err
	}
	if string(b[:4]) != "LNS2" || b[len(b)-1] > 1 {
		return tarpSearchCut{}, errTarpSearchCut
	}
	c := tarpSearchCut{
		epoch:       binary.BigEndian.Uint64(b[4:12]),
		last:        binary.BigEndian.Uint64(b[12:20]),
		first:       binary.BigEndian.Uint64(b[20:28]),
		retiring:    binary.BigEndian.Uint64(b[28:36]),
		retiredLast: binary.BigEndian.Uint64(b[36:44]),
		usage:       tarpSearchJournalUsage{bytes: binary.BigEndian.Uint64(b[44:52]), keys: binary.BigEndian.Uint64(b[52:60])},
		disabled:    b[len(b)-1] == 1,
	}
	copy(c.digest[:], b[60:len(b)-1])
	if !c.valid() {
		return tarpSearchCut{}, errTarpSearchCut
	}
	return c, nil
}

func tarpSearchSequencePrefix(gen, seq uint64) []byte {
	return binary.BigEndian.AppendUint64(tarpServiceKey(gen, tarpSearchChange), seq)
}

func tarpSearchChangeKey(gen, seq uint64, chunk uint32) []byte {
	return binary.BigEndian.AppendUint32(tarpSearchSequencePrefix(gen, seq), chunk)
}

// tarpSearchChangeChunks visits deterministic groups with their exact encoded
// payload lengths. A single large key may occupy a jumbo chunk.
func tarpSearchChangeChunks(keys []string, visit func([]string, int)) {
	var scratch [binary.MaxVarintLen64]byte
	start, size := 0, 0
	for i, key := range keys {
		encoded := binary.PutUvarint(scratch[:], uint64(len(key))) + len(key)
		if size != 0 && size+encoded > searchChangeChunkBytes {
			visit(keys[start:i], size)
			start, size = i, 0
		}
		size += encoded
	}
	if size != 0 {
		visit(keys[start:], size)
	}
}

type tarpSearchChangeFooter struct {
	chunks      uint32
	usage       tarpSearchJournalUsage
	publication [sha256.Size]byte
}

func (f tarpSearchChangeFooter) encode() []byte {
	b := binary.BigEndian.AppendUint32(nil, f.chunks)
	b = binary.BigEndian.AppendUint64(b, f.usage.keys)
	b = binary.BigEndian.AppendUint64(b, f.usage.bytes)
	return append(b, f.publication[:]...)
}

func readTarpSearchChangeFooter(ctx context.Context, snap *tarp.Snapshot, gen, seq uint64) (tarpSearchChangeFooter, error) {
	key := tarpSearchChangeKey(gen, seq, 0)
	b, err := tarpstorage.GraphRecords.Read(ctx, snap, key, func(width int64) error {
		if width != searchChangeFooterBytes {
			return errTarpSearchCut
		}
		return nil
	})
	if err != nil {
		return tarpSearchChangeFooter{}, errors.Join(errTarpSearchCut, err)
	}
	footer := tarpSearchChangeFooter{chunks: binary.BigEndian.Uint32(b[:4]),
		usage: tarpSearchJournalUsage{keys: binary.BigEndian.Uint64(b[4:12]), bytes: binary.BigEndian.Uint64(b[12:20])},
	}
	minBytes := uint64(len(b)) + (uint64(footer.chunks)+1)*uint64(len(key)) + 2*footer.usage.keys
	if footer.chunks == 0 || footer.usage.keys < uint64(footer.chunks) || footer.usage.keys > searchJournalMaxKeys ||
		footer.usage.bytes > searchJournalMaxBytes || footer.usage.bytes < minBytes {
		return tarpSearchChangeFooter{}, errTarpSearchCut
	}
	copy(footer.publication[:], b[20:])
	return footer, nil
}

func (c tarpSearchCut) admitsJournalKeys(count int) bool {
	return c.retiring == 0 && uint64(count) <= searchJournalMaxKeys-c.usage.keys
}

// stageTarpSearchChanges records sorted, distinct final Vertex identities and
// the authenticated publication in the same Graph batch.
func stageTarpSearchChanges(b graphstore.Writer, gen uint64, cut tarpSearchCut, publication [sha256.Size]byte, keys []string) (tarpSearchCut, error) {
	if !cut.valid() || cut.last >= math.MaxUint64-1 || cut.disabled {
		return cut, errTarpSearchCut
	}
	if len(keys) == 0 {
		return cut, nil
	}
	if !cut.admitsJournalKeys(len(keys)) || slices.ContainsFunc(keys, func(key string) bool {
		return key == "" || len(key) > searchChangeMaxKeyBytes
	}) {
		return stageTarpSearchRebuildBoundary(b, gen, cut, publication)
	}

	seq := cut.last + 1
	keyBytes := uint64(len(tarpSearchChangeKey(gen, seq, 0)))
	footer := tarpSearchChangeFooter{
		publication: publication,
		usage:       tarpSearchJournalUsage{keys: uint64(len(keys)), bytes: keyBytes + searchChangeFooterBytes},
	}
	var smallChunkCapacity int
	tarpSearchChangeChunks(keys, func(_ []string, size int) {
		footer.usage.bytes += keyBytes + uint64(size)
		footer.chunks++
		if size <= searchChangeChunkBytes {
			smallChunkCapacity = max(smallChunkCapacity, size)
		}
	})
	if footer.usage.bytes > searchJournalMaxBytes-cut.usage.bytes {
		return stageTarpSearchRebuildBoundary(b, gen, cut, publication)
	}

	h := sha256.New()
	h.Write(cut.digest[:])
	h.Write(publication[:])
	payload := make([]byte, 0, smallChunkCapacity)
	var chunk uint32
	tarpSearchChangeChunks(keys, func(keys []string, size int) {
		chunk++
		if size > searchChangeChunkBytes {
			jumbo := binary.AppendUvarint(make([]byte, 0, size), uint64(len(keys[0])))
			jumbo = append(jumbo, keys[0]...)
			b.Put(tarpSearchChangeKey(gen, seq, chunk), jumbo)
			h.Write(jumbo)
			return
		}
		payload = payload[:0]
		for _, key := range keys {
			payload = binary.AppendUvarint(payload, uint64(len(key)))
			payload = append(payload, key...)
		}
		b.Put(tarpSearchChangeKey(gen, seq, chunk), payload)
		h.Write(payload)
	})
	b.Put(tarpSearchChangeKey(gen, seq, 0), footer.encode())
	cut.usage.bytes += footer.usage.bytes
	cut.usage.keys += footer.usage.keys
	cut.last = seq
	copy(cut.digest[:], h.Sum(nil))
	b.Put(tarpServiceKey(gen, tarpSearchSource), cut.encode())
	return cut, nil
}

// stageTarpSearchRebuildBoundary advances Search with the accepted Graph effect
// even if it cannot retain change rows. Graph maintenance owns the old rows.
func stageTarpSearchRebuildBoundary(b graphstore.Writer, gen uint64, cut tarpSearchCut, publication [sha256.Size]byte) (tarpSearchCut, error) {
	if !cut.valid() || cut.last >= math.MaxUint64-1 || cut.disabled {
		return cut, errTarpSearchCut
	}
	h := sha256.New()
	h.Write(cut.digest[:])
	h.Write(publication[:])
	h.Write([]byte("Lantern Search rebuild boundary 2"))
	cut.discard()
	cut.last++
	cut.first = cut.last + 1
	copy(cut.digest[:], h.Sum(nil))
	b.Put(tarpServiceKey(gen, tarpSearchSource), cut.encode())
	return cut, nil
}

func visitTarpSearchChanges(ctx context.Context, snap *tarp.Snapshot, gen uint64, cut tarpSearchCut, baseSeq uint64, baseDigest [sha256.Size]byte, maxBytes, maxKeys int, visit func(seq uint64, key string) error) error {
	if visit == nil {
		return errTarpSearchCut
	}
	return visitTarpSearchChangeKeys(ctx, snap, gen, cut, baseSeq, baseDigest, maxBytes, maxKeys, func(seq uint64, key []byte) error {
		return visit(seq, string(key))
	})
}

// visitTarpSearchChangeKeys verifies the complete contiguous suffix. The
// callback borrows each key; a caller must admit any retained copy separately.
// Proof scratch is independent of borrower admission: only the preceding
// chunk (for key order) and the bounded current DATA read/copy are live.
func visitTarpSearchChangeKeys(ctx context.Context, snap *tarp.Snapshot, gen uint64, cut tarpSearchCut, baseSeq uint64, baseDigest [sha256.Size]byte, maxBytes, maxKeys int, visit func(seq uint64, key []byte) error) error {
	if !cut.valid() || cut.disabled || baseSeq > cut.last || baseSeq+1 < cut.first || maxBytes < 0 || maxKeys < 0 || visit == nil {
		return errTarpSearchCut
	}
	for seq := baseSeq + 1; seq <= cut.last; seq++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		footer, err := readTarpSearchChangeFooter(ctx, snap, gen, seq)
		if err != nil {
			return err
		}
		if footer.usage.keys > uint64(maxKeys) {
			return errTarpSearchCut
		}
		h := sha256.New()
		h.Write(baseDigest[:])
		h.Write(footer.publication[:])
		var count uint64
		keyBytes := uint64(len(tarpSearchChangeKey(gen, seq, 0)))
		encodedBytes := keyBytes + searchChangeFooterBytes
		var prev []byte
		for chunk := uint32(1); chunk <= footer.chunks; chunk++ {
			data, err := tarpstorage.GraphRecords.Read(ctx, snap, tarpSearchChangeKey(gen, seq, chunk), func(width int64) error {
				if width <= 0 || width > searchChangeMaxKeyBytes+binary.MaxVarintLen64 || width > int64(maxBytes) {
					return errTarpSearchCut
				}
				return nil
			})
			if err != nil {
				return errors.Join(errTarpSearchCut, err)
			}
			jumbo := len(data) > searchChangeChunkBytes
			maxBytes -= len(data)
			encodedBytes += keyBytes + uint64(len(data))
			h.Write(data)
			for len(data) != 0 {
				n, used := binary.Uvarint(data)
				if used <= 0 || n == 0 || count == footer.usage.keys {
					return errTarpSearchCut
				}
				data = data[used:]
				if n > searchChangeMaxKeyBytes || n > uint64(len(data)) || jumbo && n != uint64(len(data)) {
					return errTarpSearchCut
				}
				key := data[:n:n]
				if bytes.Compare(prev, key) >= 0 {
					return errTarpSearchCut
				}
				if err := visit(seq, key); err != nil {
					return err
				}
				prev = key
				count++
				data = data[n:]
			}
		}
		if count != footer.usage.keys || encodedBytes != footer.usage.bytes {
			return errTarpSearchCut
		}
		maxKeys -= int(count)
		copy(baseDigest[:], h.Sum(nil))
	}
	if baseDigest != cut.digest {
		return errTarpSearchCut
	}
	return nil
}

// stageTarpGraphSearchChanges observes the final row postimage, excluding
// unchanged endpoint writes. The optional admission hook sees that plan and
// the same pinned Graph preimage, before either effect or journal can commit.
func stageTarpGraphSearchChanges(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, previous, publication [sha256.Size]byte, stage func(graphstore.Writer) error, check func(tarpSearchCut, searchPostimages) error) error {
	rows, err := diskRows()
	if err != nil {
		return err
	}
	proposal := searchPostimages{rows: rows, changed: make(map[string][]byte)}
	var retained int
	tracker := rows.TrackVertexWrites(ctx, snap, batch, func(key string, changed bool, value []byte) error {
		retained -= len(proposal.changed[key])
		if !changed {
			delete(proposal.changed, key)
		} else if check == nil {
			proposal.changed[key] = nil
		} else {
			if len(value) > maxSearchProposalBytes-retained {
				return &mutationlog.DefiniteWALAbort{Cause: &diskSearchAdmissionRejection{cause: &search.BudgetExceededError{Kind: search.WorkDiskReadBytes, Limit: maxSearchProposalBytes}}}
			}
			if _, known := proposal.changed[key]; !known {
				// Include map growth even if a later stage edit removes this
				// entry, plus the sorted key slot. This map also owns slices.
				proposal.retainedBytes += 2 * searchCensusEntryBytes
			}
			proposal.changed[key] = bytes.Clone(value)
			retained += len(value)
		}
		return nil
	})
	if err := stage(tracker); err != nil {
		return err
	}
	if err := tracker.Err(); err != nil {
		return err
	}
	if len(proposal.changed) == 0 {
		return nil
	}
	cut, err := readTarpSearchCut(ctx, snap, gen)
	if errors.Is(err, tarp.ErrNotFound) {
		cut = tarpSearchCut{epoch: gen, first: 1, digest: previous}
	} else if err != nil {
		return err
	}
	if check == nil && !cut.admitsJournalKeys(len(proposal.changed)) {
		_, err := stageTarpSearchRebuildBoundary(batch, gen, cut, publication)
		return err
	}
	proposal.keys = make([]string, 0, len(proposal.changed))
	for key, value := range proposal.changed {
		proposal.keys = append(proposal.keys, key)
		if check != nil {
			proposal.retainedBytes += uint64(len(key)) + uint64(cap(value))
		}
	}
	slices.Sort(proposal.keys)
	if check != nil {
		proposal.retainedBytes += searchCensusShellBytes
		if err := check(cut, proposal); err != nil {
			return &mutationlog.DefiniteWALAbort{Cause: &diskSearchAdmissionRejection{cause: err}}
		}
	}
	_, err = stageTarpSearchChanges(batch, gen, cut, publication, proposal.keys)
	return err
}
