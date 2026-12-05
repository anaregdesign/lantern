package graphstore

import (
	"context"
	"encoding/binary"
	"time"
)

const reclaimMarkerPageSize = 64

// A reclaim pass keeps only marker identities and its fixed allocation bound
// between chunks. Every chunk rechecks selection, staging and read pins.
type reclaimPass struct {
	db           *DB
	upper        []byte
	ids          [reclaimMarkerPageSize]uint64
	size         int
	next         int
	sourceDone   bool
	ordinaryTurn bool
}

func (p *reclaimPass) step(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !p.sourceDone && !p.ordinaryTurn {
		applied, more, err := p.db.reclaimSourceRetirementPage(ctx)
		if err != nil {
			return false, err
		}
		p.sourceDone = !more
		if applied {
			if !more {
				// A prior ordinary turn could have skipped the generation
				// that just lost its retirement debt.
				p.size, p.next = 0, 0
			}
			p.ordinaryTurn = true
			return false, nil
		}
	}
	p.ordinaryTurn = false
	if p.next == p.size {
		lower := []byte{'M'}
		if p.size != 0 {
			if p.size < len(p.ids) {
				return p.sourceDone, nil
			}
			// Resume after exactly this key, including any invalid extension.
			lower = append(generationMarker(p.ids[p.size-1]), 0)
		}
		p.size, p.next = 0, 0
		// Close the index iterator before borrowing the writer gate.
		for key, err := range p.db.raw.KeysRange(ctx, lower, p.upper) {
			if err != nil {
				return false, err
			}
			if len(key) != 9 {
				return false, ErrInvalidManifest
			}
			p.ids[p.size] = binary.BigEndian.Uint64(key[1:])
			p.size++
			if p.size == len(p.ids) {
				break
			}
		}
		if p.size == 0 {
			return p.sourceDone, ctx.Err()
		}
	}

	p.db.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.db.mu.Unlock()
		return false, err
	}
	done, err := p.db.reclaimChunk(ctx, p.ids[p.next])
	p.db.mu.Unlock()
	if err != nil {
		return false, err
	}
	if done {
		p.next++
	}
	if p.next == p.size && p.size < len(p.ids) {
		return p.sourceDone, ctx.Err()
	}
	return false, nil
}

type reclaimStep func(context.Context) (bool, error)

func (db *DB) startReclaimPass(ctx context.Context) (reclaimStep, error) {
	upper, err := db.reclaimMarkerEnd(ctx)
	if err != nil {
		return nil, err
	}
	pass := &reclaimPass{db: db, upper: upper}
	return pass.step, nil
}

// Schedule the application turn between reclaim chunks and during retry
// backoff. Notifications stay queued while a pass or retry is outstanding,
// including last-pin releases and aborts behind the current cursor.
func runReclaimWorker(ctx context.Context, notifications <-chan struct{}, ticks <-chan time.Time,
	start func(context.Context) (reclaimStep, error), maintenance func(),
) {
	var step reclaimStep
	var retry *time.Timer
	defer func() {
		if retry != nil {
			retry.Stop()
		}
	}()
	for ctx.Err() == nil {
		var err error
		if step != nil {
			// A ready tick has priority. Then let one chunk proceed even
			// if the application turn took long enough for another tick.
			select {
			case <-ticks:
				maintenance()
			default:
			}
			if ctx.Err() != nil {
				return
			}
			var done bool
			done, err = step(ctx)
			if done {
				step = nil
			}
		} else {
			signal := notifications
			var retryDue <-chan time.Time
			if retry != nil {
				signal, retryDue = nil, retry.C
			}
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				maintenance()
				continue
			case <-signal:
			case <-retryDue:
				retry = nil
			}
			if ctx.Err() != nil {
				return
			}
			step, err = start(ctx)
		}
		if err != nil {
			step = nil
			if ctx.Err() != nil {
				return
			}
			// Disk space can recover without new foreground work.
			retry = time.NewTimer(time.Minute)
		}
	}
}
