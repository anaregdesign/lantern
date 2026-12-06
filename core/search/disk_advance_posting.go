package search

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"sort"

	"github.com/anaregdesign/tarp"
)

const diskRewritePostingBytes = 192

type diskTermRewrite struct {
	blocks       map[uint64]*diskRewriteBlock
	removals     []diskPostingRemoval
	scratchBytes int
}

type diskPostingRemoval struct {
	id      uint64
	forward []byte
}

type diskRewriteBlock struct {
	start    uint64
	postings []diskPosting
}

func (p *diskAdvancePlan) term(token Token) *diskTermRewrite {
	term := p.terms[token]
	if term == nil {
		term = &diskTermRewrite{blocks: make(map[uint64]*diskRewriteBlock)}
		p.terms[token] = term
	}
	return term
}

func (p *diskAdvancePlan) rawBlock(token Token, term *diskTermRewrite, id uint64) (*diskRewriteBlock, error) {
	q := p.query
	if q.reserveWorkspace != nil {
		if err := p.admitInput(diskPostingCursorWork(token)); err != nil {
			return nil, err
		}
	}
	prefix := diskKey(p.footer.Base, diskPostingRow, uint8(token.Class), token.Term)
	_, upper := tarp.PrefixRange(diskKey(p.footer.Base, diskPostingRow, uint8(token.Class), token.Term, id))
	for row, err := range p.inputRows(prefix, upper, tarp.WithReverse()) {
		if err != nil {
			return nil, err
		}
		if err := q.work.visit(WorkDiskReadBytes, int64(len(row.Key)+len(row.Value))); err != nil {
			return nil, err
		}
		start, err := diskNumberKey(row.Key, prefix)
		if err != nil {
			return nil, err
		}
		if existing := term.blocks[start]; existing != nil {
			return existing, nil
		}
		var admit func(int) error
		if q.reserveWorkspace != nil {
			admit = p.reserve
		}
		postings, err := decodeRewriteBlock(row.Value, start, q.index.footer.Documents, admit)
		if err != nil {
			return nil, err
		}
		size := diskRewritePostingBytes*len(postings) + len(row.Value)
		if admit == nil {
			if err := p.reserve(size); err != nil {
				return nil, err
			}
		}
		term.scratchBytes += size
		block := &diskRewriteBlock{start: start, postings: postings}
		term.blocks[start] = block
		return block, nil
	}
	return nil, diskInvalid("missing block for index advancement")
}

func decodeRewriteBlock(value []byte, start, largest uint64, admit func(int) error) ([]diskPosting, error) {
	d := diskDecoder{data: value}
	count := d.number()
	if len(value) > diskPostingBlockSize || count == 0 || count > diskPostingBlockDocs {
		return nil, diskInvalid("invalid posting block size")
	}
	if admit != nil {
		if err := admit(diskRewritePostingBytes*int(count) + len(value)); err != nil {
			return nil, err
		}
	}
	postings := make([]diskPosting, 0, count)
	var prior uint64
	for range count {
		gap := d.number()
		if gap == 0 || gap > math.MaxUint64-prior {
			return nil, diskInvalid("invalid posting ID gap")
		}
		posting := decodeDiskPosting(&d)
		posting.id = prior + gap
		if (prior == 0 && posting.id != start) || posting.id > largest {
			return nil, diskInvalid("posting ID out of bounds")
		}
		postings = append(postings, posting)
		prior = posting.id
	}
	if !d.success() {
		return nil, diskInvalid("malformed posting block")
	}
	return postings, nil
}

func (p *diskAdvancePlan) removePosting(token Token, term *diskTermRewrite, removal diskPostingRemoval) error {
	q := p.query
	id := removal.id
	d := diskDecoder{data: removal.forward}
	forward := decodeDiskPosting(&d)
	if !d.success() {
		return diskInvalid("malformed forward posting")
	}
	block, err := p.rawBlock(token, term, id)
	if err != nil {
		return err
	}
	i := sort.Search(len(block.postings), func(i int) bool { return block.postings[i].id >= id })
	if i == len(block.postings) || block.postings[i].id != id || block.postings[i].frequency != forward.frequency ||
		block.postings[i].positions != forward.positions {
		return diskInvalid("forward reference disagrees with posting block")
	}
	for field, count := range forward.positions {
		if !bytes.Equal(block.postings[i].inline[field], forward.inline[field]) {
			return diskInvalid("forward position data disagrees with posting block")
		}
		if count == 0 || len(forward.inline[field]) != 0 {
			continue
		}
		for chunk := uint64(0); chunk <= (count-1)/diskPositionChunk; chunk++ {
			if err := q.work.visit(WorkPostingVisits, 1); err != nil {
				return err
			}
			key, err := p.tupleKey(diskPositionRow, uint8(token.Class), token.Term, id, uint8(field), chunk)
			if err != nil {
				return err
			}
			if err := p.row(key, nil, true); err != nil {
				return err
			}
		}
	}
	block.postings = slices.Delete(block.postings, i, i+1)
	return nil
}

func (p *diskAdvancePlan) writeTerm(token Token, term *diskTermRewrite) error {
	q := p.query
	for _, removal := range term.removals {
		if err := p.removePosting(token, term, removal); err != nil {
			return err
		}
	}
	key, value, err := p.readTermRow(token)
	var meta diskTermValue
	if !errors.Is(err, tarp.ErrNotFound) {
		if err != nil {
			return err
		}
		meta, err = decodeDiskTerm(value)
		if err != nil {
			return err
		}
	}
	outer := p.inputBytes
	p.inputBytes += diskSliceBytes(key)
	defer func() { p.inputBytes = outer }()
	removed := uint64(len(term.removals))
	if removed > meta.documents {
		return diskInvalid("term document count underflow")
	}
	meta.documents -= removed
	added := q.overlay.terms[token]
	if added != nil {
		if uint64(len(added.postings)) > math.MaxUint64-meta.documents {
			return diskInvalid("term document count overflow")
		}
		meta.documents += uint64(len(added.postings))
		if err := p.appendPostings(token, term, added, &meta); err != nil {
			return err
		}
	}
	for _, block := range term.blocks {
		if len(block.postings) == 0 || block.postings[0].id != block.start {
			oldKey, err := p.tupleKey(diskPostingRow, uint8(token.Class), token.Term, block.start)
			if err != nil {
				return err
			}
			if err := p.row(oldKey, nil, true); err != nil {
				return err
			}
		}
		if len(block.postings) == 0 {
			if meta.blocks == 0 {
				return diskInvalid("term block count underflow")
			}
			meta.blocks--
			continue
		}
		if err := p.writeBlock(token, block.postings); err != nil {
			return err
		}
	}
	df, live, err := q.liveDF(token, meta)
	if err != nil {
		return err
	}
	p.inputBytes = outer // The final row quote includes this key's transfer.
	if !live {
		if meta.documents != 0 || meta.blocks != 0 {
			return diskInvalid("empty term still references postings")
		}
		return p.row(key, nil, true)
	}
	if meta.documents == 0 || meta.blocks == 0 || meta.blocks > meta.documents {
		return diskInvalid("nonempty term has invalid posting counts")
	}
	meta.df = df
	size := diskNumberSize(meta.documents) + diskNumberSize(meta.blocks)
	for _, field := range meta.df {
		size += diskNumberSize(uint64(field))
	}
	return p.encodedRow(key, size, func(buf []byte) []byte { return appendDiskTerm(buf, meta) })
}

func (p *diskAdvancePlan) diskPosting(token Token, input diskPosting) (diskPosting, error) {
	posting := input
	posting.overlay = nil
	for field, count := range input.positions {
		if count == 0 {
			continue
		}
		if input.overlay == nil || count != uint64(len(input.overlay[field])) {
			return diskPosting{}, diskInvalid("missing changed positional data")
		}
		positions := input.overlay[field]
		for offset := 0; offset < len(positions); offset += diskPositionChunk {
			chunk := positions[offset:min(offset+diskPositionChunk, len(positions))]
			size := packedPositionSize(chunk)
			if len(positions) <= diskInlinePositions && size <= diskInlinePositions {
				if err := p.reserve(size); err != nil {
					return diskPosting{}, err
				}
				posting.inline[field] = appendPackedPositions(make([]byte, 0, size), chunk)
				break
			}
			key, err := p.tupleKey(diskPositionRow, uint8(token.Class), token.Term, input.id, uint8(field), uint64(offset/diskPositionChunk))
			if err != nil {
				return diskPosting{}, err
			}
			if err := p.encodedRow(key, size, func(buf []byte) []byte { return appendPackedPositions(buf, chunk) }); err != nil {
				return diskPosting{}, err
			}
		}
	}
	return posting, p.query.work.check()
}

func packedPositionSize(positions []uint64) int {
	var size int
	var previous uint64
	for _, position := range positions {
		size += diskNumberSize(position - previous)
		previous = position
	}
	return size
}

func (p *diskAdvancePlan) growRewriteTail(term *diskTermRewrite, tail *diskRewriteBlock) error {
	if p.query.reserveWorkspace == nil || len(tail.postings) < cap(tail.postings) {
		return nil
	}
	capacity := min(diskPostingBlockDocs, 2*cap(tail.postings))
	size := diskRewritePostingBytes * capacity
	// Both posting arrays are live during the copy. The inline bytes still
	// borrow the same admitted input block or planned position backing.
	if err := p.reserve(size); err != nil {
		return err
	}
	grown := make([]diskPosting, len(tail.postings), capacity)
	copy(grown, tail.postings)
	replaced := diskRewritePostingBytes * cap(tail.postings)
	tail.postings = grown
	p.bytes -= replaced
	term.scratchBytes += size - replaced
	return nil
}

func (p *diskAdvancePlan) appendPostings(token Token, term *diskTermRewrite, added *diskOverlayTerm, meta *diskTermValue) error {
	var tail *diskRewriteBlock
	var previous uint64
	var encodedBytes int
	if meta.blocks != 0 {
		block, err := p.rawBlock(token, term, math.MaxUint64)
		if err != nil {
			return err
		}
		if len(block.postings) != 0 {
			tail = block
			previous = block.postings[len(block.postings)-1].id
			encodedBytes = rewritePostingsSize(block.postings)
		}
	}
	// New blocks can borrow the contiguous normalized postings from the overlay.
	var pendingStart int
	for i := range added.postings {
		posting, err := p.diskPosting(token, added.postings[i])
		if err != nil {
			return err
		}
		// Keep the normalized value for its forward row. The term block and
		// the forward index now share the inline bytes; external position
		// chunks have already been planned.
		added.postings[i] = posting
		if posting.id <= previous {
			return diskInvalid("unordered appended document ID")
		}
		width := diskPostingSize(posting)
		size := diskNumberSize(posting.id-previous) + width
		if tail != nil {
			if len(tail.postings) < diskPostingBlockDocs && encodedBytes+size+2 <= diskPostingBlockSize {
				if err := p.growRewriteTail(term, tail); err != nil {
					return err
				}
				tail.postings = append(tail.postings, posting)
				previous, encodedBytes = posting.id, encodedBytes+size
				continue
			}
			tail = nil
			pendingStart = i
			previous, encodedBytes = 0, 0
		}
		if i > pendingStart && (i-pendingStart == diskPostingBlockDocs || encodedBytes+size+2 > diskPostingBlockSize) {
			if err := p.writeBlock(token, added.postings[pendingStart:i]); err != nil {
				return err
			}
			meta.blocks++
			pendingStart = i
			previous, encodedBytes = 0, 0
		}
		if previous == 0 {
			size = diskNumberSize(posting.id) + width
		}
		previous, encodedBytes = posting.id, encodedBytes+size
	}
	if tail == nil && pendingStart < len(added.postings) {
		if err := p.writeBlock(token, added.postings[pendingStart:]); err != nil {
			return err
		}
		meta.blocks++
	}
	return nil
}

func (p *diskAdvancePlan) writeBlock(token Token, postings []diskPosting) error {
	if len(postings) == 0 || len(postings) > diskPostingBlockDocs {
		return diskInvalid("invalid rewritten posting block count")
	}
	count := uint64(len(postings))
	size := diskNumberSize(count) + rewritePostingsSize(postings)
	if size > diskPostingBlockSize {
		return diskInvalid("rewritten posting block exceeds size limit")
	}
	key, err := p.tupleKey(diskPostingRow, uint8(token.Class), token.Term, postings[0].id)
	if err != nil {
		return err
	}
	return p.encodedRow(key, size, func(buf []byte) []byte {
		buf = appendDiskNumber(buf, count)
		var previous uint64
		for _, posting := range postings {
			buf = encodeDiskPosting(appendDiskNumber(buf, posting.id-previous), posting)
			previous = posting.id
		}
		return buf
	})
}

func rewritePostingsSize(postings []diskPosting) int {
	var size int
	var previous uint64
	for _, posting := range postings {
		size += diskNumberSize(posting.id-previous) + diskPostingSize(posting)
		previous = posting.id
	}
	return size
}
