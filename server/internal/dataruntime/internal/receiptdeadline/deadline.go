// Package receiptdeadline aggregates active Receipt rows by finite deadline.
package receiptdeadline

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"iter"
	"math/bits"
)

const leafDepth = 16

var ErrProof = errors.New("invalid Receipt deadline proof")

type Usage struct {
	Count  uint64
	Bytes  uint64
	Digest [sha256.Size]byte
}

func (usage Usage) add(other Usage) (Usage, error) {
	count, countOverflow := bits.Add64(usage.Count, other.Count, 0)
	bytes, byteOverflow := bits.Add64(usage.Bytes, other.Bytes, 0)
	if countOverflow != 0 || byteOverflow != 0 {
		return Usage{}, ErrProof
	}
	usage.Count = count
	usage.Bytes = bytes
	for i, value := range other.Digest {
		usage.Digest[i] ^= value
	}
	return usage, nil
}

type Witness struct {
	Usage
	Hash [sha256.Size]byte
}

type Prefix struct {
	bits  uint64
	depth uint8
}

// AppendKey encodes the exact time prefix independently of its generation.
func (prefix Prefix) AppendKey(dst []byte) []byte {
	return binary.BigEndian.AppendUint64(append(dst, prefix.depth), prefix.bits)
}

func (prefix Prefix) child(slot int) Prefix {
	depth := prefix.depth + 1
	return Prefix{bits: prefix.bits | uint64(slot)<<((leafDepth-depth)*4), depth: depth}
}

func atDepth(value uint64, depth uint8) Prefix {
	shift := (leafDepth - depth) * 4
	return Prefix{bits: value >> shift << shift, depth: depth}
}

func slotAt(value uint64, depth uint8) int {
	return int(value >> ((leafDepth - depth - 1) * 4) & 15)
}

type deadlineNode [16]Witness

const entryWidth = 16 + 2*sha256.Size

func (node deadlineNode) encode() ([]byte, Witness, error) {
	var presence uint16
	var usage Usage
	for i, child := range node {
		if child.Count == 0 {
			if child != (Witness{}) {
				return nil, Witness{}, ErrProof
			}
			continue
		}
		presence |= 1 << i
		var err error
		usage, err = usage.add(child.Usage)
		if err != nil {
			return nil, Witness{}, err
		}
	}
	if presence == 0 {
		return nil, Witness{}, nil
	}
	raw := make([]byte, 2, 2+bits.OnesCount16(presence)*entryWidth)
	binary.BigEndian.PutUint16(raw, presence)
	for _, child := range node {
		if child.Count == 0 {
			continue
		}
		raw = binary.BigEndian.AppendUint64(raw, child.Count)
		raw = binary.BigEndian.AppendUint64(raw, child.Bytes)
		raw = append(raw, child.Digest[:]...)
		raw = append(raw, child.Hash[:]...)
	}
	return raw, Witness{Usage: usage, Hash: sha256.Sum256(raw)}, nil
}

type Load func(Prefix) (raw []byte, found bool, err error)
type Emit func(Prefix, []byte) error

func readNode(prefix Prefix, expected Witness, load Load) (deadlineNode, error) {
	raw, found, err := load(prefix)
	if err != nil {
		return deadlineNode{}, err
	}
	if !found && expected == (Witness{}) {
		return deadlineNode{}, nil
	}
	if !found || len(raw) < 2 || expected.Count == 0 || sha256.Sum256(raw) != expected.Hash {
		return deadlineNode{}, ErrProof
	}
	presence := binary.BigEndian.Uint16(raw)
	if presence == 0 || len(raw) != 2+bits.OnesCount16(presence)*entryWidth {
		return deadlineNode{}, ErrProof
	}
	atLeaf := prefix.depth == leafDepth-1
	raw = raw[2:]
	var node deadlineNode
	var total Usage
	for i := range node {
		if presence&(1<<i) == 0 {
			continue
		}
		child := Witness{Usage: Usage{Count: binary.BigEndian.Uint64(raw), Bytes: binary.BigEndian.Uint64(raw[8:])}}
		copy(child.Digest[:], raw[16:16+sha256.Size])
		copy(child.Hash[:], raw[16+sha256.Size:entryWidth])
		if child.Count == 0 || child.Bytes == 0 || atLeaf != (child.Hash == ([sha256.Size]byte{})) {
			return deadlineNode{}, ErrProof
		}
		total, err = total.add(child.Usage)
		if err != nil {
			return deadlineNode{}, err
		}
		node[i] = child
		raw = raw[entryWidth:]
	}
	if total != expected.Usage {
		return deadlineNode{}, ErrProof
	}
	return node, nil
}

type Entry struct {
	Deadline uint64
	Bytes    uint64
	Digest   [sha256.Size]byte
}

func (record Entry) update(usage Usage, remove bool) (Usage, error) {
	if record.Bytes == 0 {
		return Usage{}, ErrProof
	}
	if !remove {
		return usage.add(Usage{Count: 1, Bytes: record.Bytes, Digest: record.Digest})
	}
	if usage.Count == 0 || usage.Bytes < record.Bytes {
		return Usage{}, ErrProof
	}
	usage.Count--
	usage.Bytes -= record.Bytes
	for i, value := range record.Digest {
		usage.Digest[i] ^= value
	}
	if usage.Count == 0 && usage != (Usage{}) || usage.Count != 0 && usage.Bytes == 0 {
		return Usage{}, ErrProof
	}
	return usage, nil
}

type Effect struct {
	Entry
	Remove bool
}

type deadlineStack [leafDepth]deadlineNode

func (stack *deadlineStack) loadBranch(deadline uint64, from int, expected Witness, load Load) error {
	for depth := from; depth < leafDepth; depth++ {
		i := uint8(depth)
		node, err := readNode(atDepth(deadline, i), expected, load)
		if err != nil {
			return err
		}
		stack[depth] = node
		expected = node[slotAt(deadline, i)]
	}
	return nil
}

func (stack *deadlineStack) flush(deadline uint64, from int, emit Emit) (Witness, error) {
	var witness Witness
	for depth := leafDepth - 1; depth >= from; depth-- {
		raw, current, err := stack[depth].encode()
		if err != nil {
			return Witness{}, err
		}
		if err := emit(atDepth(deadline, uint8(depth)), raw); err != nil {
			return Witness{}, err
		}
		stack[depth] = deadlineNode{}
		if depth > 0 {
			stack[depth-1][slotAt(deadline, uint8(depth-1))] = current
		}
		witness = current
	}
	return witness, nil
}

// ChangeOrdered consumes exact primary-row edits in nondecreasing deadline
// order. It reads and emits each affected node once. The caller publishes
// the output and new root together with the original edits.
func ChangeOrdered(root Witness, effects iter.Seq2[Effect, error], load Load, emit Emit) (Witness, error) {
	var stack deadlineStack
	var previous uint64
	var havePrevious bool
	for effect, err := range effects {
		if err != nil {
			return Witness{}, err
		}
		deadline := effect.Deadline
		switch {
		case !havePrevious:
			if err := stack.loadBranch(deadline, 0, root, load); err != nil {
				return Witness{}, err
			}
		case deadline < previous:
			return Witness{}, ErrProof
		case deadline > previous:
			common := bits.LeadingZeros64(previous^deadline) / 4
			if _, err := stack.flush(previous, common+1, emit); err != nil {
				return Witness{}, err
			}
			expected := stack[common][slotAt(deadline, uint8(common))]
			if err := stack.loadBranch(deadline, common+1, expected, load); err != nil {
				return Witness{}, err
			}
		}
		leaf := &stack[leafDepth-1][slotAt(deadline, leafDepth-1)]
		leaf.Usage, err = effect.Entry.update(leaf.Usage, effect.Remove)
		if err != nil {
			return Witness{}, err
		}
		previous, havePrevious = deadline, true
	}
	if !havePrevious {
		return root, nil
	}
	return stack.flush(previous, 0, emit)
}

// Build consumes primary rows in deadline order. A generation builder can
// write each emitted row, and an independent verifier can compare each row
// against a pinned projection and enumerate its exact total node count.
func Build(records iter.Seq2[Entry, error], emit Emit) (Witness, error) {
	var stack deadlineStack
	var previous uint64
	var havePrevious bool
	for entry, err := range records {
		if err != nil {
			return Witness{}, err
		}
		if havePrevious && entry.Deadline != previous {
			if entry.Deadline < previous {
				return Witness{}, ErrProof
			}
			common := bits.LeadingZeros64(previous^entry.Deadline) / 4
			if _, err := stack.flush(previous, common+1, emit); err != nil {
				return Witness{}, err
			}
		}
		previous, havePrevious = entry.Deadline, true
		leaf := &stack[leafDepth-1][slotAt(previous, leafDepth-1)]
		leaf.Usage, err = entry.update(leaf.Usage, false)
		if err != nil {
			return Witness{}, err
		}
	}
	if !havePrevious {
		return Witness{}, nil
	}
	return stack.flush(previous, 0, emit)
}

type Live struct {
	Usage
	Oldest uint64
}

// After finds deadlines strictly greater than the supplied high-water. It
// reads the boundary path and, for the oldest deadline, the left edge of
// the first remaining subtree. The number of reads is independent of rows.
func After(root Witness, highWater uint64, load Load) (Live, error) {
	var prefix Prefix
	var first Prefix
	var firstWitness Witness
	var live Live
	current := root
	for prefix.depth < leafDepth && current.Count != 0 {
		node, err := readNode(prefix, current, load)
		if err != nil {
			return Live{}, err
		}
		slot := slotAt(highWater, prefix.depth)
		foundEarlier := false
		for i := slot + 1; i < len(node); i++ {
			child := node[i]
			if child.Count == 0 {
				continue
			}
			if !foundEarlier {
				first, firstWitness = prefix.child(i), child
				foundEarlier = true
			}
			live.Usage, err = live.Usage.add(child.Usage)
			if err != nil {
				return Live{}, err
			}
		}
		prefix, current = prefix.child(slot), node[slot]
	}
	if firstWitness.Count == 0 {
		if root == (Witness{}) {
			if _, err := readNode(Prefix{}, root, load); err != nil {
				return Live{}, err
			}
		} else if root.Count == 0 {
			return Live{}, ErrProof
		}
		return live, nil
	}
	for first.depth < leafDepth {
		node, err := readNode(first, firstWitness, load)
		if err != nil {
			return Live{}, err
		}
		for i, child := range node {
			if child.Count != 0 {
				first, firstWitness = first.child(i), child
				break
			}
		}
	}
	live.Oldest = first.bits
	return live, nil
}
