package historycoverage

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"hash"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"google.golang.org/protobuf/proto"
)

const (
	liveSnapshotMagic           = "LSA1"
	liveSnapshotPrefixBytes     = len(liveSnapshotMagic) + 3*8
	liveSnapshotProofBytes      = liveSnapshotPrefixBytes + ed25519.SignatureSize
	liveSnapshotSignatureDomain = "lantern/live-snapshot-author-signature/v1"
)

// LiveSnapshotCut is a donor projection of the already selected epoch. Its
// trusted normalization time is distinct from its causal cutoff clock.
type LiveSnapshotCut struct {
	Generation, Revision uint64
	Digest, Tail         [32]byte
	Proof                [32]byte
	Clock                hlc.Timestamp
	SampledAt            time.Time
}

// LiveSnapshotAccumulator owns at most one canonical frame and a hash state.
// Both sides hash the same ordered frames including the counted footer.
type LiveSnapshotAccumulator struct {
	digest   hash.Hash
	maxFrame int
	frame    []byte
}

func NewLiveSnapshotAccumulator(maxFrameBytes int) *LiveSnapshotAccumulator {
	digest := sha256.New()
	_, _ = digest.Write([]byte("lantern/live-snapshot-frames/v1\x00"))
	return &LiveSnapshotAccumulator{digest: digest, maxFrame: maxFrameBytes}
}

func (a *LiveSnapshotAccumulator) Add(frame *pb.SnapshotResponse) error {
	if a == nil || frame == nil || frame.GetEntry() == nil {
		return invalid("missing live Snapshot frame")
	}
	size := proto.Size(frame)
	if size <= 0 || size > a.maxFrame {
		return invalid("live Snapshot frame exceeds its bound")
	}
	wire, err := (proto.MarshalOptions{Deterministic: true}).MarshalAppend(a.frame[:0], frame)
	if err != nil {
		return err
	}
	if len(wire) != size {
		return invalid("live Snapshot frame changed during encoding")
	}
	a.frame = wire
	var width [8]byte
	binary.BigEndian.PutUint64(width[:], uint64(size))
	_, _ = a.digest.Write(width[:])
	_, _ = a.digest.Write(wire)
	return nil
}

func (a *LiveSnapshotAccumulator) Digest() (sum [32]byte) {
	a.digest.Sum(sum[:0])
	return sum
}

func (v *Verified) liveSnapshotPayload(cut LiveSnapshotCut, prefix []byte) []byte {
	// Certificate identity includes the deployment, signed epoch, complete
	// cohort and author roster. The signed clock identifies the author Origin.
	body := make([]byte, 0, liveSnapshotPrefixBytes+32*3+28)
	body = append(body, prefix...)
	body = append(body, v.digest[:]...)
	body = append(body, cut.Digest[:]...)
	body = append(body, cut.Tail[:]...)
	return appendHLC(body, cut.Clock)
}

func (v *Verified) liveSnapshotValid(cut LiveSnapshotCut, upper time.Time) bool {
	return cut.Generation > 0 && cut.Revision > 0 && cut.Digest != ([32]byte{}) && cut.Tail != ([32]byte{}) &&
		validHLC(cut.Clock) && !cut.SampledAt.After(upper) && v.ValidAt(cut.SampledAt, cut.SampledAt)
}

// SignLiveSnapshot signs the exact frame digest from one native pin under the
// current workload key. Capture and final signing each use qualified time.
func (v *Verified) SignLiveSnapshot(signer crypto.Signer, cut LiveSnapshotCut, cohort peerauth.Cohort, lower, upper time.Time) (string, error) {
	if v == nil || signer == nil || cohort != v.cohort || !v.ValidAt(lower, upper) || !v.liveSnapshotValid(cut, lower) {
		return "", invalid("live Snapshot signing lacks current authority or exact cut")
	}
	author, found := v.Origin(cut.Clock.NodeID)
	public, valid := signer.Public().(ed25519.PublicKey)
	if !found || !valid || !bytes.Equal(public, author.Binding.Key[:]) {
		return "", invalid("live Snapshot signer differs from its certified author")
	}
	raw := make([]byte, 0, liveSnapshotProofBytes)
	raw = append(raw, liveSnapshotMagic...)
	raw = binary.BigEndian.AppendUint64(raw, cut.Generation)
	raw = binary.BigEndian.AppendUint64(raw, cut.Revision)
	raw = binary.BigEndian.AppendUint64(raw, uint64(cut.SampledAt.UnixNano()))
	message := signedMessage(liveSnapshotSignatureDomain, v.liveSnapshotPayload(cut, raw))
	signature, err := signer.Sign(rand.Reader, message, crypto.Hash(0))
	if err != nil {
		return "", err
	}
	if !ed25519.Verify(public, message, signature) {
		return "", invalid("invalid live Snapshot signature returned by signer")
	}
	return base64.RawURLEncoding.EncodeToString(append(raw, signature...)), nil
}

// VerifyLiveSnapshot authenticates the donor named by the original TLS
// response. The caller supplies the complete digest and that response's tail.
func (v *Verified) VerifyLiveSnapshot(ctx context.Context, admission *peerauth.Admission, digest, tail [32]byte,
	clock hlc.Timestamp, encoded string,
) (LiveSnapshotCut, error) {
	author, _, upper, err := v.admittedAuthor(ctx, admission)
	if err != nil {
		return LiveSnapshotCut{}, err
	}
	if author.Binding.Origin != clock.NodeID || len(encoded) != base64.RawURLEncoding.EncodedLen(liveSnapshotProofBytes) {
		return LiveSnapshotCut{}, invalid("live Snapshot proof does not match its responder or fixed size")
	}
	var raw [liveSnapshotProofBytes]byte
	n, err := base64.RawURLEncoding.Strict().Decode(raw[:], []byte(encoded))
	if err != nil || n != len(raw) || string(raw[:len(liveSnapshotMagic)]) != liveSnapshotMagic {
		return LiveSnapshotCut{}, invalid("invalid live Snapshot proof encoding")
	}
	d := decoder{raw: raw[len(liveSnapshotMagic):liveSnapshotPrefixBytes]}
	cut := LiveSnapshotCut{Generation: d.u64(), Revision: d.u64(), Digest: digest, Tail: tail, Clock: clock,
		SampledAt: time.Unix(0, int64(d.u64())).UTC()}
	if !v.liveSnapshotValid(cut, upper) ||
		!ed25519.Verify(author.Binding.Key[:], signedMessage(liveSnapshotSignatureDomain, v.liveSnapshotPayload(cut, raw[:liveSnapshotPrefixBytes])), raw[liveSnapshotPrefixBytes:]) {
		return LiveSnapshotCut{}, invalid("live Snapshot proof does not bind the exact donor cut and tail")
	}
	cut.Proof = sha256.Sum256(raw[:])
	return cut, nil
}
