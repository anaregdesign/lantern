package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
)

const (
	countedResumeReferencePage = 128
	countedResumeReferenceKey  = 32
)

var errStopCountedResumeScan = errors.New("counted Resume scan stopped")

type countedResumeStart struct {
	first, live   uint64
	ahead         ResumePosition
	multipleAhead bool
}

// proveCountedResume joins the submitted cursor and certified durable Origin
// cut with locally ordered retained positions. The only ring lock is held by
// CopyReferences while filling a fixed-size page. No sort or point lookup is
// made while that lock or the executor publication gate is held.
func proveCountedResume(ctx context.Context, upload *StagedResumeUpload, cut tarpPublishedOriginCut, follower *mutationlog.RetainedFollower, first, tip uint64) (countedResumeStart, error) {
	// FollowRetained certifies the complete current ring and returns tip+1
	// as first when it is empty. Its tip always has a valid successor.
	retained := tip + 1 - first
	if retained > cut.relay.capacity {
		return countedResumeStart{}, invalidCountedResumeCut()
	}
	nextRequest, stopRequest := iter.Pull2(upload.Rows(ctx))
	defer stopRequest()
	donor := func(yield func(OriginState, error) bool) {
		err := cut.visit(ctx, func(row OriginState) error {
			if !yield(row, nil) {
				return errStopCountedResumeScan
			}
			return nil
		})
		if err != nil && !errors.Is(err, errStopCountedResumeScan) {
			yield(OriginState{}, err)
		}
	}
	nextDonor, stopDonor := iter.Pull2(donor)
	defer stopDonor()
	proof := countedResumeJoin{
		nextRequest: nextRequest, nextDonor: nextDonor, excluded: upload.Options().ExcludedGraphOrigin,
		start: countedResumeStart{first: tip + 1, live: tip + 1},
	}
	if err := proof.advanceRequest(); err != nil {
		return countedResumeStart{}, err
	}
	if err := proof.advanceDonor(); err != nil {
		return countedResumeStart{}, err
	}
	err := cut.relay.db.VerifyOrderedScratchKeys(ctx, countedResumeReferenceKey, retained, func(add func([]byte) error) error {
		return copyCountedResumeReferences(ctx, follower, first, tip, add)
	}, proof.reference)
	if err != nil {
		return countedResumeStart{}, countedResumeProofError(err)
	}
	if err := proof.finish(); err != nil {
		return countedResumeStart{}, err
	}
	return proof.start, proof.admissionErr
}

func copyCountedResumeReferences(ctx context.Context, follower *mutationlog.RetainedFollower, first, tip uint64, add func([]byte) error) error {
	var refs [countedResumeReferencePage]mutationlog.Entry
	var key [countedResumeReferenceKey]byte
	for next := first; next <= tip; {
		if err := ctx.Err(); err != nil {
			return err
		}
		limit := min(uint64(len(refs)), tip-next+1)
		count, err := follower.CopyReferences(next, refs[:limit])
		if err != nil {
			return err
		}
		if count == 0 {
			return mutationlog.ErrSubscriptionLost
		}
		for _, entry := range refs[:count] {
			id, seq, ok := retainedOrigin(entry)
			if !ok || entry.Seq != next {
				return invalidCountedResumeCut()
			}
			copy(key[:16], id[:])
			binary.BigEndian.PutUint64(key[16:24], entry.Seq)
			binary.BigEndian.PutUint64(key[24:], seq)
			if err := add(key[:]); err != nil {
				return err
			}
			next++
		}
	}
	return nil
}

type countedResumeJoin struct {
	start        countedResumeStart
	excluded     hlc.NodeID
	nextRequest  func() (ResumePosition, error, bool)
	nextDonor    func() (OriginState, error, bool)
	request      ResumePosition
	donor        OriginState
	want         uint64
	next         uint64
	observed     uint64
	admissionErr error
}

func (p *countedResumeJoin) advanceRequest() error {
	row, err, _ := p.nextRequest()
	p.request = row
	return err
}

func (p *countedResumeJoin) advanceDonor() error {
	donor, err, ok := p.nextDonor()
	p.donor = donor
	p.want, p.next, p.observed = 1, 1, 0
	if err != nil || !ok {
		return err
	}
	for p.request.Origin != (hlc.NodeID{}) && bytes.Compare(p.request.Origin[:], donor.Origin[:]) < 0 {
		p.markAhead(0)
		if err := p.advanceRequest(); err != nil {
			return err
		}
	}
	if p.request.Origin == donor.Origin {
		p.markAhead(donor.LastSeq)
		p.want, p.next = p.request.Next, p.request.Next
		if err := p.advanceRequest(); err != nil {
			return err
		}
	}
	if donor.LastSeq == math.MaxUint64 && p.admissionErr == nil {
		p.admissionErr = exhaustedOriginResumeCursor(donor.Origin)
	}
	return nil
}

func (p *countedResumeJoin) markAhead(donorLast uint64) {
	if p.start.multipleAhead || p.request.Origin == p.excluded || p.request.Next-1 <= donorLast {
		return
	}
	if p.start.ahead.Next != 0 {
		p.start.ahead = ResumePosition{}
		p.start.multipleAhead = true
		return
	}
	p.start.ahead = p.request
}

func (p *countedResumeJoin) reference(key string) error {
	id := hlc.NodeID([]byte(key[:16]))
	for p.donor.Origin != (hlc.NodeID{}) && bytes.Compare(p.donor.Origin[:], id[:]) < 0 {
		p.finishDonor()
		if err := p.advanceDonor(); err != nil {
			return err
		}
	}
	seq := binary.BigEndian.Uint64([]byte(key[24:]))
	if p.donor.Origin != id || seq <= p.observed || seq > p.donor.LastSeq {
		return invalidCountedResumeCut()
	}
	p.observed = seq
	if seq < p.want {
		return nil
	}
	p.start.first = min(p.start.first, binary.BigEndian.Uint64([]byte(key[16:24])))
	if seq == p.next {
		p.next++
	}
	return nil
}

func (p *countedResumeJoin) finishDonor() {
	if p.admissionErr == nil && p.next <= p.donor.LastSeq {
		p.admissionErr = connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"gapped: origin %x needs seq %d through %d", p.donor.Origin[:], p.next, p.donor.LastSeq))
	}
}

func (p *countedResumeJoin) finish() error {
	for p.donor.Origin != (hlc.NodeID{}) {
		p.finishDonor()
		if err := p.advanceDonor(); err != nil {
			return err
		}
	}
	for p.request.Origin != (hlc.NodeID{}) {
		p.markAhead(0)
		if err := p.advanceRequest(); err != nil {
			return err
		}
	}
	return nil
}

func invalidCountedResumeCut() error {
	return connect.NewError(connect.CodeDataLoss, errors.New("retained Resume references differ from the certified Origin frontier"))
}

func countedResumeProofError(err error) error {
	var status *connect.Error
	if errors.As(err, &status) {
		return err
	}
	if errors.Is(err, mutationlog.ErrSeqExhausted) || errors.Is(err, scratch.ErrVolumeBudget) {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return replicationDeliveryReadError(err)
}
