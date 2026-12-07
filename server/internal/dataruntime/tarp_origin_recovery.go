package dataruntime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/storage/scratch"
)

// Origin recovery is derived from an already certified frontier. File-backed
// images bind each record to the image and ordinal with a local MAC.
// Only the GraphStore witness authorizes a new independently read frontier.
var errOriginRecoveryUnavailable = errors.New("acknowledged Origin recovery image unavailable")

const originRecoveryScratchPrefix = ".lantern-origin-recovery-"
const originRecoveryBodyBytes = len(hlc.NodeID{}) + 36
const originRecoveryRecordBytes = uint64(originRecoveryBodyBytes + sha256.Size)

// Remove named scratch from older attempts while GraphStore owns its
// exclusive directory lease. Most hosts unlink the open file immediately.
func reclaimOriginRecoveryScratch(ctx context.Context, directory string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(64)
		for _, entry := range entries {
			suffix, ownName := strings.CutPrefix(entry.Name(), originRecoveryScratchPrefix)
			var random [16]byte
			if !ownName || len(suffix) != hex.EncodedLen(len(random)) || !entry.Type().IsRegular() {
				continue
			}
			if _, decodeErr := hex.Decode(random[:], []byte(suffix)); decodeErr == nil {
				if removeErr := os.Remove(filepath.Join(directory, entry.Name())); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					return removeErr
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type originRecoveryImage struct {
	file         *os.File
	path         string
	witness      tarpOriginWitness
	key          [32]byte
	scratch      *originRecoveryScratch
	scratchBytes uint64
	fileClosed   bool
	fileCloseErr error
}

// originRecoveryScratch accounts for the logical record bytes owned by the
// runtime's active, building or retiring images. The witnessed row count
// bounds each lease. An aggregate policy can only be imposed at Origin
// admission, where every later rotation and repair can be covered.
type originRecoveryScratch struct {
	reserved atomic.Uint64
}

func (scratch *originRecoveryScratch) reserve(ctx context.Context, count uint64) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if count > uint64(math.MaxInt64)/originRecoveryRecordBytes {
		return 0, errInvalidTarpOriginProof
	}
	bytes := count * originRecoveryRecordBytes
	for {
		used := scratch.reserved.Load()
		if bytes > math.MaxUint64-used {
			return 0, errOriginRecoveryUnavailable
		}
		if scratch.reserved.CompareAndSwap(used, used+bytes) {
			return bytes, nil
		}
	}
}

func (scratch *originRecoveryScratch) release(bytes uint64) {
	scratch.reserved.Add(-bytes)
}

type originRecoveryImageBuilder struct {
	image *originRecoveryImage
	proof tarpOriginProofBuilder
	count uint64
	out   *bufio.Writer
}

func (scratch *originRecoveryScratch) newBuilder(ctx context.Context, dir string, witness tarpOriginWitness) (*originRecoveryImageBuilder, error) {
	bytes, err := scratch.reserve(ctx, witness.count)
	if err != nil {
		return nil, err
	}
	file, err := privatefile.CreateTemp(dir, originRecoveryScratchPrefix)
	if err != nil {
		scratch.release(bytes)
		return nil, err
	}
	image := &originRecoveryImage{file: file, witness: witness, scratch: scratch, scratchBytes: bytes}
	// The file has no durable authority. Unlink where supported so a crash
	// cannot leave scratch for later Opens to discover or reuse.
	if err := os.Remove(file.Name()); err != nil {
		image.path = file.Name()
	}
	if _, err := rand.Read(image.key[:]); err != nil {
		_ = image.close()
		return nil, err
	}
	return &originRecoveryImageBuilder{image: image, out: bufio.NewWriter(file)}, nil
}

func (builder *originRecoveryImageBuilder) add(ctx context.Context, row OriginState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	image := builder.image
	if builder.count == image.witness.count {
		return errInvalidTarpOriginProof
	}
	raw := encodeTarpOrigin(row.LastSeq, row.LastHLC)
	if _, err := readTarpOrigin(raw, row.Origin); err != nil {
		return err
	}
	if err := builder.proof.add(row.Origin, raw); err != nil {
		return err
	}
	var record [originRecoveryRecordBytes]byte
	copy(record[:], row.Origin[:])
	copy(record[len(row.Origin):], raw)
	mac := image.tag(builder.count, record[:originRecoveryBodyBytes])
	copy(record[originRecoveryBodyBytes:], mac[:])
	if _, err := builder.out.Write(record[:]); err != nil {
		return err
	}
	builder.count++
	return nil
}

func (builder *originRecoveryImageBuilder) finish(ctx context.Context) (*originRecoveryImage, error) {
	root, err := builder.proof.finish()
	if err != nil || builder.count != builder.image.witness.count || root != builder.image.witness.root {
		return nil, errInvalidTarpOriginProof
	}
	if err := builder.out.Flush(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	image := builder.image
	builder.image = nil
	return image, nil
}

func (builder *originRecoveryImageBuilder) close() {
	if builder.image != nil {
		_ = builder.image.close()
		builder.image = nil
	}
}

// close has exclusive custody either before publication or after the last
// reader has left the retired image.
func (image *originRecoveryImage) close() error {
	if image.scratch == nil {
		return nil
	}
	if !image.fileClosed {
		image.fileClosed = true
		image.fileCloseErr = image.file.Close()
		if errors.Is(image.fileCloseErr, os.ErrClosed) {
			image.fileCloseErr = nil
		}
	}
	err := image.fileCloseErr
	if image.path != "" {
		if removeErr := os.Remove(image.path); !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	if err == nil {
		image.scratch.release(image.scratchBytes)
		image.scratch = nil
	}
	return err
}

// The image key is scoped to one verified immutable file. Binding the MAC
// to the ordinal prevents replacing a row with another valid row from that
// file. An authenticated binary search can therefore prove absence too.
func (image *originRecoveryImage) tag(index uint64, body []byte) [32]byte {
	mac := hmac.New(sha256.New, image.key[:])
	var ordinal [8]byte
	binary.BigEndian.PutUint64(ordinal[:], index)
	_, _ = mac.Write(ordinal[:])
	_, _ = mac.Write(body)
	var result [32]byte
	mac.Sum(result[:0])
	return result
}

func (image *originRecoveryImage) check(witness tarpOriginWitness) error {
	if image.witness != witness {
		return errInvalidTarpOriginProof
	}
	if image.file == nil {
		// A resident frontier uses only the acknowledged delta; the empty
		// merge base has no records, witness tip, or scratch ownership.
		if witness != (tarpOriginWitness{}) || image.scratch != nil {
			return errInvalidTarpOriginProof
		}
		return nil
	}
	if image.scratch == nil {
		return errInvalidTarpOriginProof
	}
	info, err := image.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != int64(image.scratchBytes) {
		return errInvalidTarpOriginProof
	}
	return nil
}

func (image *originRecoveryImage) read(ctx context.Context, index uint64) (OriginState, error) {
	if err := ctx.Err(); err != nil {
		return OriginState{}, err
	}
	var record [originRecoveryRecordBytes]byte
	if _, err := image.file.ReadAt(record[:], int64(index)*int64(originRecoveryRecordBytes)); err != nil {
		return OriginState{}, err
	}
	mac := image.tag(index, record[:originRecoveryBodyBytes])
	if !hmac.Equal(mac[:], record[originRecoveryBodyBytes:]) {
		return OriginState{}, errInvalidTarpOriginProof
	}
	var id hlc.NodeID
	copy(id[:], record[:len(id)])
	return readTarpOrigin(record[len(id):originRecoveryBodyBytes], id)
}

func (image *originRecoveryImage) visit(ctx context.Context, witness tarpOriginWitness, accept func(OriginState) error) error {
	if err := image.check(witness); err != nil {
		return err
	}
	return image.visitRecords(ctx, witness.count, accept)
}

func (image *originRecoveryImage) visitRecords(ctx context.Context, count uint64, accept func(OriginState) error) error {
	for index := range count {
		row, err := image.read(ctx, index)
		if err != nil {
			return err
		}
		if err := accept(row); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (image *originRecoveryImage) point(ctx context.Context, witness tarpOriginWitness, id hlc.NodeID) (OriginState, error) {
	if err := image.check(witness); err != nil {
		return OriginState{}, err
	}
	low, high := uint64(0), witness.count
	for low < high {
		mid := low + (high-low)/2
		row, err := image.read(ctx, mid)
		if err != nil {
			return OriginState{}, err
		}
		order := bytes.Compare(row.Origin[:], id[:])
		switch {
		case order < 0:
			low = mid + 1
		case order > 0:
			high = mid
		default:
			return row, nil
		}
	}
	return OriginState{}, ctx.Err()
}

func (image *originRecoveryImage) visitMerged(ctx context.Context, ordered []OriginState, emit func(OriginState) error) error {
	if len(ordered) == 0 {
		return image.visit(ctx, image.witness, emit)
	}
	if err := image.check(image.witness); err != nil {
		return err
	}
	return image.mergeRecords(ctx, image.witness.count, ordered, emit)
}

func (image *originRecoveryImage) mergeRecords(ctx context.Context, count uint64, ordered []OriginState, emit func(OriginState) error) error {
	if err := image.visitRecords(ctx, count, func(base OriginState) error {
		for len(ordered) != 0 && bytes.Compare(ordered[0].Origin[:], base.Origin[:]) <= 0 {
			next := ordered[0]
			ordered = ordered[1:]
			if err := emit(next); err != nil {
				return err
			}
			if next.Origin == base.Origin {
				return nil
			}
		}
		return emit(base)
	}); err != nil {
		return err
	}
	for _, row := range ordered {
		if err := emit(row); err != nil {
			return err
		}
	}
	return nil
}

// tarpOriginRecovery holds a bounded sorted delta above an independently
// readable base. A small certified startup or Snapshot frontier fits entirely
// in the delta. Certified serving requires an exact acknowledged witness match.
// A matched file reports its own proof and I/O errors.
// Callers serialize publication on the GraphStore publication cut. The lock
// also keeps file access and the shutdown lifetime independent of that cut.
type tarpOriginRecovery struct {
	mu              sync.RWMutex
	scratch         originRecoveryScratch
	base            *originRecoveryImage
	delta           []OriginState
	acknowledged    tarpOriginWitness
	rotationCleanup originOverlapCleanup
	snapshotCleanup originOverlapCleanup
	snapshotActive  bool
	closed          bool
}

// originOverlapCleanup owns a candidate base or replaced file, and any extra
// volume charge, until the file has closed and its private name is gone.
type originOverlapCleanup struct {
	image *originRecoveryImage
	lease *scratch.VolumeLease
}

func (cleanup *originOverlapCleanup) close() error {
	if cleanup.image != nil {
		if err := cleanup.image.close(); err != nil {
			return err
		}
	}
	cleanup.lease.Release()
	*cleanup = originOverlapCleanup{}
	return nil
}

// Claim the same slot for the empty base of a resident candidate or a file
// builder. A failed cleanup blocks either replacement.
func (state *tarpOriginRecovery) beginSnapshotRecovery(
	ctx context.Context, dir string, witness tarpOriginWitness, volume *scratch.VolumeBudget,
) (*originRecoveryImage, *originRecoveryImageBuilder, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed || state.snapshotActive {
		return nil, nil, errOriginRecoveryUnavailable
	}
	if err := state.snapshotCleanup.close(); err != nil {
		return nil, nil, err
	}
	if witness.count <= tarpOriginChunkRows {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		base := new(originRecoveryImage)
		state.snapshotCleanup.image = base
		state.snapshotActive = true
		return base, nil, nil
	}
	builder, err := state.scratch.newBuilder(ctx, dir, witness)
	if err != nil {
		return nil, nil, err
	}
	state.snapshotCleanup.image = builder.image
	if volume != nil {
		state.snapshotCleanup.lease, err = volume.Reserve(ctx, builder.image.file, builder.image.scratchBytes, 1)
		if err != nil {
			return nil, nil, errors.Join(err, state.snapshotCleanup.close())
		}
	}
	state.snapshotActive = true
	return nil, builder, nil
}

func (state *tarpOriginRecovery) ownsSnapshotDeltaLocked(base *originRecoveryImage) bool {
	return !state.closed && state.snapshotActive && base != nil && state.snapshotCleanup.image == base && base.file == nil
}

func (state *tarpOriginRecovery) checkSnapshotDelta(base *originRecoveryImage) error {
	state.mu.RLock()
	defer state.mu.RUnlock()
	if !state.ownsSnapshotDeltaLocked(base) {
		return errOriginRecoveryUnavailable
	}
	return base.check(tarpOriginWitness{})
}

func (state *tarpOriginRecovery) finishSnapshotRecovery() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.snapshotActive = false
	_ = state.snapshotCleanup.close()
}

// tarpOriginRecoveryReuse identifies a checked independent image and its
// acknowledged delta at the prior relay tip. The selected owner retains the
// file and its scratch lease until a later rotation or replacement.
type tarpOriginRecoveryReuse struct {
	base  *originRecoveryImage
	prior tarpOriginWitness
}

func (state *tarpOriginRecovery) prepareReuse(ctx context.Context, prior *tarpAcknowledgedOrigins) tarpOriginRecoveryReuse {
	var delta [tarpOriginChunkRows]OriginState
	state.mu.RLock()
	if !state.matches(prior) {
		state.mu.RUnlock()
		return tarpOriginRecoveryReuse{}
	}
	base := state.base
	witness := base.witness
	err := base.check(witness)
	ordered := delta[:copy(delta[:], state.delta)]
	state.mu.RUnlock()
	if err != nil {
		return tarpOriginRecoveryReuse{}
	}
	// Stage verification reads immutable records without holding the Origin
	// writer gate. A concurrent retirement can close the file and disqualify
	// reuse. The selector rechecks the exact image and witness under its gate.
	var proof tarpOriginProofBuilder
	var count uint64
	err = base.mergeRecords(ctx, witness.count, ordered, func(row OriginState) error {
		count++
		return proof.add(row.Origin, encodeTarpOrigin(row.LastSeq, row.LastHLC))
	})
	if err != nil {
		return tarpOriginRecoveryReuse{}
	}
	root, err := proof.finish()
	if err != nil || count != prior.count || root != prior.root {
		return tarpOriginRecoveryReuse{}
	}
	return tarpOriginRecoveryReuse{base: base, prior: prior.tarpOriginWitness}
}

func (state *tarpOriginRecovery) checkReuse(reuse tarpOriginRecoveryReuse, prior *tarpAcknowledgedOrigins) error {
	state.mu.RLock()
	defer state.mu.RUnlock()
	if reuse.base == nil || reuse.base != state.base || !state.matches(prior) || reuse.prior != prior.tarpOriginWitness {
		return errOriginRecoveryUnavailable
	}
	return state.base.check(state.base.witness)
}

// Rebind only after the selected marker is released. The caller checked the
// exact prior image under the same writer gate used for this release.
func (state *tarpOriginRecovery) rebind(reuse tarpOriginRecoveryReuse, next tarpAcknowledgedOrigins) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.closed && reuse.base != nil && state.base == reuse.base && state.acknowledged == reuse.prior &&
		next.tip == reuse.prior.tip+1 && next.tip != 0 && next.count == reuse.prior.count && next.root == reuse.prior.root {
		state.acknowledged = next.tarpOriginWitness
	}
}

func (state *tarpOriginRecovery) adoptInitial(base *originRecoveryImage, delta []OriginState, witness tarpOriginWitness) {
	if delta == nil {
		delta = make([]OriginState, 0, tarpOriginChunkRows)
	}
	state.base, state.delta, state.acknowledged = base, delta, witness
}

// Replace the proved frontier only after the selected marker and its owners
// release. The native slot keeps the old base until cleanup can finish.
func (state *tarpOriginRecovery) replace(base *originRecoveryImage, delta []OriginState, next tarpAcknowledgedOrigins) (*originRecoveryImage, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if delta != nil {
		if !state.ownsSnapshotDeltaLocked(base) || uint64(len(delta)) != next.count || cap(delta) != tarpOriginChunkRows {
			return nil, false
		}
		state.delta = delta
	} else {
		if base == nil || base.scratch != &state.scratch || state.closed || base.witness.count != next.count || base.witness.root != next.root {
			return nil, false
		}
		base.witness = next.tarpOriginWitness
		state.delta = state.delta[:0]
	}
	old := state.base
	state.base = base
	state.acknowledged = next.tarpOriginWitness
	if state.snapshotActive && state.snapshotCleanup.image == base {
		state.snapshotCleanup.image = old
		old = nil
	}
	return old, true
}

func (state *tarpOriginRecovery) deltaIndex(id hlc.NodeID) int {
	return sort.Search(len(state.delta), func(i int) bool { return bytes.Compare(state.delta[i].Origin[:], id[:]) >= 0 })
}

func (state *tarpOriginRecovery) matches(witness *tarpAcknowledgedOrigins) bool {
	return witness != nil && state.base != nil && !state.closed && witness.tarpOriginWitness == state.acknowledged
}

// Reserve room before the GraphStore WAL runs. Rotation rewrites an already
// acknowledged image and may fail without making the subsequent write
// indeterminate. A qualified native writer requires a prepared successor.
func (state *tarpOriginRecovery) prepare(ctx context.Context, dir string, prior *tarpAcknowledgedOrigins, id hlc.NodeID, volume *scratch.VolumeBudget) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.matches(prior) {
		return errOriginRecoveryUnavailable
	}
	if err := state.base.check(state.base.witness); err != nil {
		return err
	}
	cleanupErr := state.rotationCleanup.close()
	index := state.deltaIndex(id)
	if len(state.delta) < cap(state.delta) || index < len(state.delta) && state.delta[index].Origin == id {
		return nil
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return state.rotate(ctx, dir, volume)
}

// rotate runs under the recovery owner lock. Only fresh admission supplies
// the optional volume budget; both paths retain unresolved cleanup.
func (state *tarpOriginRecovery) rotate(ctx context.Context, dir string, volume *scratch.VolumeBudget) (result error) {
	builder, err := state.scratch.newBuilder(ctx, dir, state.acknowledged)
	if err != nil {
		return err
	}
	cleanup := originOverlapCleanup{image: builder.image}
	defer func() {
		if err := cleanup.close(); err != nil {
			state.rotationCleanup = cleanup
			result = errors.Join(result, err)
		}
	}()
	if volume != nil {
		cleanup.lease, err = volume.Reserve(ctx, cleanup.image.file, cleanup.image.scratchBytes, 1)
		if err != nil {
			return err
		}
	}
	if err := state.base.visitMerged(ctx, state.delta, func(row OriginState) error {
		return builder.add(ctx, row)
	}); err != nil {
		return err
	}
	next, err := builder.finish(ctx)
	if err != nil {
		return err
	}
	// The equivalent verified image becomes the base. The overlap remains
	// charged until the prior image's file and any name have been released.
	cleanup.image = state.base
	state.base = next
	state.delta = state.delta[:0]
	return nil
}

// Advance only in the existing post-ring release. The accepted point and
// successor witness come from the same proven GraphStore WAL attempt.
func (state *tarpOriginRecovery) publish(prior, next *tarpAcknowledgedOrigins, row OriginState) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.matches(prior) || row.LastSeq == 0 || next.tip == 0 || next.tip != prior.tip+1 {
		return
	}
	index := state.deltaIndex(row.Origin)
	if index < len(state.delta) && state.delta[index].Origin == row.Origin {
		state.delta[index] = row
	} else if len(state.delta) < cap(state.delta) {
		state.delta = slices.Insert(state.delta, index, row)
	} else {
		return
	}
	state.acknowledged = next.tarpOriginWitness
}

func (state *tarpOriginRecovery) visit(ctx context.Context, witness *tarpAcknowledgedOrigins, accept func(OriginState) error) (bool, error) {
	state.mu.RLock()
	defer state.mu.RUnlock()
	if !state.matches(witness) {
		return false, nil
	}
	return true, state.base.visitMerged(ctx, state.delta, accept)
}

func (state *tarpOriginRecovery) point(ctx context.Context, witness *tarpAcknowledgedOrigins, id hlc.NodeID) (bool, uint64, error) {
	state.mu.RLock()
	defer state.mu.RUnlock()
	if !state.matches(witness) {
		return false, 0, nil
	}
	if err := ctx.Err(); err != nil {
		return true, 0, err
	}
	if index := state.deltaIndex(id); index < len(state.delta) && state.delta[index].Origin == id {
		return true, state.delta[index].LastSeq, nil
	}
	row, err := state.base.point(ctx, state.base.witness, id)
	return true, row.LastSeq, err
}

func (state *tarpOriginRecovery) close() error {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.closed = true
	state.delta = nil
	cleanupErr := state.rotationCleanup.close()
	if !state.snapshotActive {
		cleanupErr = errors.Join(cleanupErr, state.snapshotCleanup.close())
	}
	if state.base == nil {
		return cleanupErr
	}
	err := state.base.close()
	state.base = nil
	return errors.Join(cleanupErr, err)
}

func originRecoveryReadError(err error) error {
	if errors.Is(err, errInvalidTarpOriginProof) {
		return connect.NewError(connect.CodeDataLoss, err)
	}
	if errors.Is(err, scratch.ErrVolumeBudget) {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	var rpcErr *connect.Error
	if errors.As(err, &rpcErr) {
		return err
	}
	return graphReadError(err)
}
