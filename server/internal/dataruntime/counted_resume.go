package dataruntime

import (
	"context"
	"errors"
	"math"
	"sync"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/streamcancel"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

type countedResumeCut struct {
	origins    tarpPublishedOriginCut
	follower   *mutationlog.RetainedFollower
	fault      <-chan struct{}
	first, tip uint64
}

// CountedResumeProfile tracks the same certified namespace, frame ceiling and
// receipt profile as native serving. Standalone and unbounded send profiles
// continue to use their ordinary replication entry points.
func (s *Replication) CountedResumeProfile() (namespace, scratchDir string, receipts, ok bool) {
	owner, native := s.origins.(*Executor)
	if !native || owner == nil || s.runtime == nil || owner.runtime != s.runtime ||
		s.runtime.tarp == nil || s.runtime.tarp.relayDeliveryBudget == nil || s.log == nil || s.namespaceFormat == "" ||
		s.frames == nil || s.frames.maxBytes <= 0 {
		return "", "", false, false
	}
	return s.namespaceFormat, s.runtime.tarp.db.Directory(), s.receiptSnapshotRequired, true
}

// SubscribeCounted consumes a sealed same-request native cursor. A nil send
// flushes response headers without advancing the relay.
func (s *Replication) SubscribeCounted(ctx context.Context, upload *StagedResumeUpload, send func(*pb.Mutation) error) (resultErr error) {
	namespace, _, receipts, ok := s.CountedResumeProfile()
	if !ok {
		return connect.NewError(connect.CodeUnimplemented, errors.New("counted native Resume is unavailable"))
	}
	if err := upload.Check(ctx); err != nil {
		return err
	}
	options := upload.Options()
	if options.NamespaceFormat != namespace ||
		(receipts && (!options.AcceptReceiptEnvelopes || options.ExcludedGraphOrigin != (hlc.NodeID{}))) {
		return invalidResumeUpload("invalid counted Resume serving options")
	}
	owner := s.origins.(*Executor)
	anchor, start, proofErr := s.prepareCountedResume(ctx, owner, upload)
	if anchor.follower == nil {
		return proofErr
	}
	defer anchor.follower.Close()
	defer func() {
		if err := start.sparse.close(); err != nil {
			resultErr = errors.Join(resultErr, graphReadError(err))
		}
	}()
	// Publication faults are distinct from a genuine proof of missing history.
	// DataLoss and short-retention failures keep their original classifications.
	if proofErr != nil && connect.CodeOf(proofErr) != connect.CodeFailedPrecondition {
		return proofErr
	}
	if err := withCountedResumeCut(owner, anchor.fault, nil); err != nil {
		return err
	}
	if proofErr != nil {
		s.metrics.OnSubscribeDropped("gapped")
		return proofErr
	}
	delivery := newReplicationDelivery(ctx, countedResumeWireSender{ctx: ctx, send: send}, anchor.follower, anchor.fault)
	defer delivery.Close()
	s.metrics.OnSubscribeStarted()
	defer s.metrics.OnSubscribeEnded()
	if err := delivery.FlushHeaders(); err != nil {
		return err
	}
	return s.deliverCountedResume(ctx, owner, anchor, start, options, upload, delivery)
}

func (s *Replication) prepareCountedResume(ctx context.Context, owner *Executor, upload *StagedResumeUpload) (anchor countedResumeCut, start countedResumeStart, err error) {
	// The proof owns the temporary sort and its pinned Origin cut in the same
	// slot. Cancellable waiting precedes any read pin or publication lock.
	release, err := s.countedResumeProofs.reserveProof(ctx)
	if err != nil {
		return anchor, start, err
	}
	defer release()
	if err := upload.Check(ctx); err != nil {
		return anchor, start, err
	}
	anchor, err = captureCountedResumeCut(ctx, owner)
	if err != nil {
		return anchor, start, err
	}
	handoff := false
	defer func() {
		anchor.origins.close()
		anchor.origins = tarpPublishedOriginCut{}
		if !handoff {
			anchor.follower.Close()
		}
	}()
	start, err = proveCountedResume(ctx, upload, anchor.origins, anchor.follower, anchor.first, anchor.tip)
	handoff = true
	return anchor, start, err
}

func captureCountedResumeCut(ctx context.Context, owner *Executor) (anchor countedResumeCut, err error) {
	var captureErr error
	err = owner.withReplicationSubscribeCut(func(fault <-chan struct{}) {
		if captureErr = ctx.Err(); captureErr != nil {
			return
		}
		anchor.fault = fault
		anchor.follower, anchor.first, anchor.tip, captureErr = owner.log.FollowRetained()
		if captureErr != nil {
			return
		}
		anchor.origins, captureErr = owner.pinPublishedOrigins(ctx)
	})
	if err == nil {
		err = countedResumeProofError(captureErr)
	}
	if err == nil {
		return anchor, nil
	}
	anchor.origins.close()
	if anchor.follower != nil {
		anchor.follower.Close()
	}
	return countedResumeCut{}, err
}

func withCountedResumeCut(owner *Executor, fault <-chan struct{}, visit func() error) error {
	var visitErr error
	err := owner.withReplicationSubscribeCut(func(current <-chan struct{}) {
		if current != fault {
			visitErr = publicationGapError()
		} else if visit != nil {
			visitErr = visit()
		}
	})
	if err != nil {
		return err
	}
	return visitErr
}

func (s *Replication) deliverCountedResume(ctx context.Context, owner *Executor, anchor countedResumeCut, start countedResumeStart, options ResumeUploadOptions, upload *StagedResumeUpload, delivery *replicationDelivery) error {
	var page [countedResumeReferencePage]mutationlog.Entry
	originNext := upload.Next
	historical := true
	for next := start.first; ; {
		if err := delivery.ready(); err != nil {
			return err
		}
		if historical && next >= start.live {
			// Same-lineage future entries cannot fall below positions the
			// donor already reached at the cut. Use only the proved ahead
			// positions and release the full upload before waiting for live rows.
			if err := upload.Close(); err != nil {
				return graphReadError(err)
			}
			historical = false
			originNext = func(ctx context.Context, id hlc.NodeID) (uint64, error) {
				if err := upload.checkRequestOwner(ctx); err != nil {
					return 0, err
				}
				if start.sparse.spool != nil {
					return start.sparse.next(ctx, id)
				}
				if start.ahead.Next != 0 && id == start.ahead.Origin {
					return start.ahead.Next, nil
				}
				return 1, nil
			}
		}
		window := page[:]
		if historical {
			window = window[:min(uint64(len(window)), start.live-next)]
		}
		count, err := anchor.follower.CopyReferences(next, window)
		if err != nil {
			return countedResumeProofError(err)
		}
		if count == 0 {
			select {
			case <-ctx.Done():
				return rpcwire.ContextError(ctx.Err())
			case <-anchor.fault:
				return publicationGapError()
			case <-anchor.follower.Done():
				return delivery.ready()
			case <-anchor.follower.Wake():
			}
			continue
		}
		for _, ref := range page[:count] {
			if err := delivery.ready(); err != nil {
				return err
			}
			if err := s.deliverCountedResumeReference(ctx, owner, anchor, options, originNext, delivery, ref); err != nil {
				return err
			}
			if ref.Seq == math.MaxUint64 {
				return countedResumeProofError(mutationlog.ErrSeqExhausted)
			}
			next = ref.Seq + 1
		}
	}
}

func (s *Replication) deliverCountedResumeReference(ctx context.Context, owner *Executor, anchor countedResumeCut, options ResumeUploadOptions, originNext func(context.Context, hlc.NodeID) (uint64, error), delivery *replicationDelivery, ref mutationlog.Entry) error {
	id, seq, ok := retainedOrigin(ref)
	if !ok {
		return invalidCountedResumeCut()
	}
	want, err := originNext(ctx, id)
	if err != nil {
		return err
	}
	if id == options.ExcludedGraphOrigin {
		want = math.MaxUint64
	}
	// The native GraphOnly relay already certified plain reference identity.
	// Receipt mode preserves the full legacy envelope check before suppression.
	if !s.receiptSnapshotRequired && seq < want {
		return nil
	}
	release, err := s.countedResumeResponses.reserveResponse(ctx, anchor, delivery)
	if err != nil {
		return err
	}
	defer release()
	return owner.runtime.withRelayDelivery(ctx, func(ctx context.Context) error {
		entry, err := countedResumeEntry(ctx, owner, anchor, ref)
		if err != nil {
			return err
		}
		frame, err := s.countedResumeFrame(options, entry)
		if err != nil {
			return err
		}
		if seq < want {
			return nil
		}
		if err := owner.withReplicationSnapshotCut(func() {}); err != nil {
			return err
		}
		if err := delivery.Send(frame); err != nil {
			s.metrics.OnSubscribeDropped("send_failed")
			return err
		}
		return nil
	})
}

func countedResumeEntry(ctx context.Context, owner *Executor, anchor countedResumeCut, expected mutationlog.Entry) (mutationlog.Entry, error) {
	var reader mutationlog.RetainedReader
	err := withCountedResumeCut(owner, anchor.fault, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var current [1]mutationlog.Entry
		count, err := anchor.follower.CopyReferences(expected.Seq, current[:])
		if err != nil {
			return err
		}
		if count != 1 {
			return mutationlog.ErrSubscriptionLost
		}
		if !sameCountedResumeReference(current[0], expected) {
			return invalidCountedResumeCut()
		}
		// CopyReferences has released the Log lock. The publication gate
		// still protects the pairing of the compact reference and this pin.
		reader, err = owner.runtime.tarp.Pin()
		return err
	})
	if err != nil {
		return mutationlog.Entry{}, countedResumeProofError(err)
	}
	result, err := reader.(*tarpReplayView).ReadContext(ctx, expected)
	closeErr := reader.Close()
	if err := errors.Join(err, closeErr); err != nil {
		if errors.Is(err, errInvalidRetainedRelay) || errors.Is(err, tarp.ErrNotFound) {
			return mutationlog.Entry{}, connect.NewError(connect.CodeDataLoss, errors.New("invalid retained native Resume row"))
		}
		return mutationlog.Entry{}, countedResumeProofError(err)
	}
	return result, nil
}

func sameCountedResumeReference(actual, expected mutationlog.Entry) bool {
	a, aok := actual.Op.(relayOrigin)
	b, bok := expected.Op.(relayOrigin)
	return aok && bok && a == b && actual.Seq == expected.Seq && actual.HLC.Equal(expected.HLC)
}

func (s *Replication) countedResumeFrame(options ResumeUploadOptions, entry mutationlog.Entry) (*pb.SubscribeResponse, error) {
	frame, err := subscribeMutationFrame(entry.Op)
	if err != nil {
		return nil, connect.NewError(connect.CodeDataLoss, errors.New("invalid retained Resume mutation"))
	}
	mutation := frame.GetMutation()
	if mutation.GetNamespaceFormat() != s.namespaceFormat || validatePhysicalDataIdentities(mutation.ProtoReflect()) != nil {
		return nil, connect.NewError(connect.CodeDataLoss, errors.New("invalid retained Resume mutation identity"))
	}
	if err := checkReplicationFrameSize(proto.Size(frame), s.frames.maxBytes); err != nil {
		return nil, connect.NewError(connect.CodeDataLoss, errors.New("retained Resume mutation exceeds its certified send limit"))
	}
	if receipt, err := validateSubscribeReceiptEnvelope(mutation); receipt {
		if (mutation.GetOp().GetGraphMutation() != nil && !options.AcceptGraphMutations) || !options.AcceptReceiptEnvelopes {
			return nil, invalidResumeUpload("consumer did not admit the retained graph or receipt envelope")
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeDataLoss, errors.New("invalid retained Resume receipt envelope"))
		}
	}
	return frame, nil
}

// Proof and frame slots are distinct. Neither wait holds a relay pin, log
// lock or publication gate.
type countedResumeSlots struct {
	init   sync.Once
	active chan struct{}
}

func (b *countedResumeSlots) slots() chan struct{} {
	b.init.Do(func() { b.active = make(chan struct{}, 2) })
	return b.active
}

func (b *countedResumeSlots) reserveProof(ctx context.Context) (func(), error) {
	active := b.slots()
	select {
	case active <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-active
			return nil, rpcwire.ContextError(err)
		}
		return func() { <-active }, nil
	case <-ctx.Done():
		return nil, rpcwire.ContextError(ctx.Err())
	}
}

func (b *countedResumeSlots) reserveResponse(ctx context.Context, anchor countedResumeCut, delivery *replicationDelivery) (func(), error) {
	active := b.slots()
	select {
	case active <- struct{}{}:
		if err := delivery.ready(); err != nil {
			<-active
			return nil, err
		}
		return func() { <-active }, nil
	case <-ctx.Done():
		return nil, rpcwire.ContextError(ctx.Err())
	case <-anchor.fault:
		return nil, publicationGapError()
	case <-anchor.follower.Done():
		return nil, delivery.ready()
	}
}

type countedResumeWireSender struct {
	ctx  context.Context
	send func(*pb.Mutation) error
}

func (s countedResumeWireSender) Send(frame *pb.SubscribeResponse) error {
	return s.send(frame.GetMutation())
}

func (s countedResumeWireSender) FlushHeaders() error { return s.send(nil) }

func (s countedResumeWireSender) Interrupt() { streamcancel.Interrupt(s.ctx) }
