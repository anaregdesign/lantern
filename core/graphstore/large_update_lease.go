package graphstore

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"syscall"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

// ErrRowRunScratchBudget is a definite refusal while preparing a staged row update.
var ErrRowRunScratchBudget = rowrun.ErrByteLease

// SetVolumeBudget binds the optional shared volume owner before the
// serving runtime starts. Its finite sort plans and native file producers
// share the owner with Snapshot admission in the Server. A recovered database
// also discharges unsettled candidate DATA for its verified directory and node.
func (db *DB) SetVolumeBudget(budget *scratch.VolumeBudget) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return err
	}
	if current := db.volumeBudget.Load(); current != nil && current != budget {
		return errors.New("graphstore: shared volume budget is already bound")
	}
	if budget != nil {
		if err := budget.ResolveDirectory(db.planDir, db.node, db.recovered); err != nil {
			return err
		}
	}
	db.volumeBudget.Store(budget)
	return nil
}

// VolumeBudget returns the same owner to other cooperating scratch
// producers composed with this database.
func (db *DB) VolumeBudget() *scratch.VolumeBudget {
	if db == nil {
		return nil
	}
	return db.volumeBudget.Load()
}

// stagedDataLease wires Tarp's publication outcome to the shared owner. Fence
// admission even after a definite rollback when candidate cleanup is pending.
func (db *DB) stagedDataLease(ctx context.Context, file syscall.RawConn, bytes, files uint64) (func(bool), error) {
	finish, err := db.volumeBudget.Load().ReserveRecoverableDirectory(ctx, file, db.planDir, db.node, bytes, files)
	if err != nil {
		if errors.Is(err, scratch.ErrVolumeBudget) {
			err = errors.Join(ErrRowRunScratchBudget, err)
		}
		return nil, err
	}
	return func(resolved bool) {
		finish(resolved)
		if !resolved {
			db.fault.CompareAndSwap(nil, &admissionFailure{fmt.Errorf("%w: staged DATA reservation requires reopen", tarp.ErrUnhealthy)})
		}
	}, nil
}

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
	if family == rowcodec.EdgeFamily || family == rowcodec.SourceFamily {
		// A final Source edit can require one corrected owner header. Its
		// key is no larger than the primary key that selected the scope.
		c.add(1, n, scopedEdgeValueBytes)
	}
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
