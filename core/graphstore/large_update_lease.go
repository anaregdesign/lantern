package graphstore

import (
	"math/bits"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
)

// ErrRowRunScratchBudget is a definite refusal before opening any sort run.
var ErrRowRunScratchBudget = rowrun.ErrByteLease

const rowRunKeyHeaderBytes = 1 + 8 + 1 // domain, generation and family

type rowRunCharge struct {
	bytes    uint64
	floors   [len(tombstoneDeadlineIndexes)]bool
	topology bool
	overflow bool
}

func (c *rowRunCharge) note(key, value []byte) {
	n := uint64(len(key))
	c.add(1, n, uint64(len(value)))
	if len(key) < rowRunKeyHeaderBytes || key[0] != rowcodec.GraphDomain {
		return
	}
	family := key[rowRunKeyHeaderBytes-1]
	if id, floor := floorRevisionIndex(family); floor {
		c.floors[id] = true
		if family != byte(EdgeBarrier) {
			// The old and new deadline keys add the fixed timestamp
			// to the same tuple. Each can exist in two sorters during transfer.
			c.add(4, n+vertexDeadlineTimeBytes, 0)
		}
	}
	if family == rowcodec.IncomingEdgeFamily {
		c.topology = true
		// A degree key contains one of this incoming key's two
		// identically encoded endpoints. Deltas add an ordinal.
		c.add(2, n+8, 1)
		c.add(2, n, 16)
	}
}

func (c *rowRunCharge) add(count, key, value uint64) {
	length, carry := bits.Add64(key, value, 0)
	length, headerCarry := bits.Add64(length, rowrun.EditHeaderBytes, 0)
	excess, total := bits.Mul64(count, length)
	newBytes, sumCarry := bits.Add64(c.bytes, total, 0)
	c.overflow = c.overflow || carry|headerCarry|excess|sumCarry != 0
	c.bytes = newBytes
}

func (c *rowRunCharge) finish() uint64 {
	for id, changed := range c.floors {
		if !changed {
			continue
		}
		c.add(2, rowRunKeyHeaderBytes, 8)
		if id == edgeDeadlineIndex {
			c.add(2, rowRunKeyHeaderBytes, 24)
		}
	}
	if c.topology {
		c.add(1, rowRunKeyHeaderBytes, 16)
	}
	// A merge retains both inputs while it writes their coalesced output.
	required, carry := bits.Add64(c.bytes, c.bytes, 0)
	c.overflow = c.overflow || carry != 0
	return required
}
