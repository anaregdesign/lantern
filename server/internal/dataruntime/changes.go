package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"iter"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/security"
)

// ChangeServiceOptions is trusted Server composition. Heartbeat bounds idle
// authority checks; blocked sends also need the RPC admission deadline.
type ChangeServiceOptions struct {
	CursorKeys        []ChangeCursorKey
	CurrentKeyVersion uint32
	Now               func() time.Time
	Heartbeat         time.Duration
	Metrics           SubscribeMetrics
}

type ChangeService struct {
	svc       *Executor
	cursors   *changeCursorCodec
	now       func() time.Time
	heartbeat time.Duration
	metrics   SubscribeMetrics
}

type changeQueueAdmissionKey struct{}

// WithChangeQueueAdmission lends an admitted transport's queue budget to
// WatchChanges. The subscription holds its reservation through queue teardown.
func WithChangeQueueAdmission(ctx context.Context, admit mutationlog.LiveQueueAdmission) context.Context {
	return context.WithValue(ctx, changeQueueAdmissionKey{}, admit)
}

func NewChangeService(svc *Executor, options ChangeServiceOptions) (*ChangeService, error) {
	if svc == nil || svc.namespaceFormat != keyspace.Version || svc.log == nil || svc.clock == nil {
		return nil, errors.New("CDC requires one namespaced publication runtime")
	}
	codec, err := newChangeCursorCodec(options.CursorKeys, options.CurrentKeyVersion)
	if err != nil {
		return nil, err
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Heartbeat == 0 {
		options.Heartbeat = 5 * time.Second
	}
	if options.Heartbeat < 10*time.Millisecond || options.Heartbeat > 5*time.Second {
		return nil, errors.New("CDC heartbeat must be between 10 ms and 5 seconds")
	}
	if options.Metrics == nil {
		options.Metrics = nopSubscribeMetrics{}
	}
	return &ChangeService{svc: svc, cursors: codec, now: options.Now, heartbeat: options.Heartbeat, metrics: options.Metrics}, nil
}

func changeGapError() error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New("authorized cache rebootstrap required"))
}

func changeSourceError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return rpcwire.ContextError(context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return rpcwire.ContextError(context.DeadlineExceeded)
	case errors.Is(err, errRelayDeliveryBudget), errors.Is(err, mutationlog.ErrReplayBudgetExceeded), errors.Is(err, mutationlog.ErrLiveQueueBudgetExceeded), connect.CodeOf(err) == connect.CodeResourceExhausted:
		return connect.NewError(connect.CodeResourceExhausted, errors.New("change stream capacity exhausted"))
	case errors.Is(err, mutationlog.ErrInvalidLiveTicket), connect.CodeOf(err) == connect.CodeDataLoss, connect.CodeOf(graphReadError(err)) == connect.CodeDataLoss:
		return changeInvalidSource()
	default:
		// Subscription loss, a changed publication cut and raw storage errors
		// leave the client's last delivered cursor authoritative. A new
		// authenticated start can decide whether its history is still retained.
		return connect.NewError(connect.CodeUnavailable, errors.New("change stream unavailable, reconnect from the last applied cursor"))
	}
}

func changeInvalidSource() error {
	return connect.NewError(connect.CodeDataLoss, errors.New("invalid committed change data"))
}

type nativeChangeResumeOrigin struct {
	origin hlc.NodeID
	last   uint64
	prefix retainedPrefix
}

type nativeChangeResumeProof struct {
	origins   [maxChangeOrigins]nativeChangeResumeOrigin
	count     int
	overLimit bool
}

func (p *nativeChangeResumeProof) resumeAtCut(ctx context.Context, owner *Executor, next map[string]uint64, retained iter.Seq[mutationlog.Entry], liveStart uint64) (uint64, error) {
	// Keep only the first Origins in proof order, but verify the entire
	// count and root before borrowing any retained references.
	if err := visitOriginsAtCut(ctx, owner, func(state OriginState) error {
		if p.count == len(p.origins) {
			p.overLimit = true
			return nil
		}
		p.origins[p.count] = nativeChangeResumeOrigin{
			origin: state.Origin, last: state.LastSeq, prefix: retainedPrefix{next: retainedCursorNext(next, state.Origin)},
		}
		p.count++
		return nil
	}); err != nil {
		return 0, err
	}
	rows := p.origins[:p.count]
	unmatched := false
	start, err := scanRetainedResume(ctx, next, retained, liveStart, func(id hlc.NodeID, _, seq uint64) {
		i, found := slices.BinarySearchFunc(rows, id, func(row nativeChangeResumeOrigin, id hlc.NodeID) int {
			return bytes.Compare(row.origin[:], id[:])
		})
		if found {
			rows[i].prefix.add(seq)
		} else if !p.overLimit {
			// Commits and restart bind retained Origins to this frontier;
			// a Snapshot boundary discards the old retained suffix.
			unmatched = true
		}
	})
	if err != nil {
		return 0, err
	}
	var admissionErr error
	if unmatched {
		admissionErr = connect.NewError(connect.CodeInternal, errors.New("retained log origin is outside the published frontier"))
	} else {
		// Preserve the first replay rejection in Origin order, including an
		// exhausted sequence on an earlier row of an over-limit cut.
		for _, row := range rows {
			admissionErr = row.prefix.check(row.origin, row.last, retainedCursorNext(next, row.origin))
			if admissionErr != nil {
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, rpcwire.ContextError(err)
	}
	if admissionErr != nil {
		return 0, admissionErr
	}
	if p.overLimit {
		return 0, changeGapError()
	}
	return start, nil
}

// readChangeStartAtCut borrows the same publication cut that will register
// the subscription. Bootstrap owns its cursor positions directly. Resume
// checks retained prefixes before registering any replay or live queue.
func (h *ChangeService) readChangeStartAtCut(ctx context.Context, bootstrap bool, next map[string]uint64) (uint64, map[string]uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, graphReadError(err)
	}
	last, _ := h.svc.log.LastSeq()
	fromLocal := last + 1
	var check func(OriginState) error
	var admissionErr error
	switch {
	case last == math.MaxUint64:
		admissionErr = changeGapError()
	case bootstrap:
		next = make(map[string]uint64)
		check = func(state OriginState) error {
			if state.LastSeq == math.MaxUint64 {
				return changeGapError()
			}
			next[hex.EncodeToString(state.Origin[:])] = state.LastSeq + 1
			return nil
		}
	case h.svc.runtime != nil && h.svc.runtime.tarp != nil:
		var proof nativeChangeResumeProof
		fromLocal, err := proof.resumeAtCut(ctx, h.svc, next, h.svc.log.RetainedReferences(), fromLocal)
		if err != nil {
			return 0, nil, err
		}
		return fromLocal, next, nil
	default:
		fromLocal, check, admissionErr = prepareRetainedResume(ctx, next, retainedResumeEntries(h.svc.log, h.svc.runtime), fromLocal)
	}

	// A replay gap or cursor overflow cannot mask an unreadable Origin
	// frontier. Complete the proof, including its count and root.
	count := 0
	if err := visitOriginsAtCut(ctx, h.svc, func(state OriginState) error {
		if count == maxChangeOrigins {
			if admissionErr == nil {
				admissionErr = changeGapError()
			}
			return nil
		}
		count++
		if admissionErr == nil {
			admissionErr = check(state)
		}
		return nil
	}); err != nil {
		return 0, nil, err
	}
	if admissionErr != nil {
		return 0, nil, admissionErr
	}
	return fromLocal, next, nil
}

// Watch streams authorized changes using a transport-neutral sender.
func (h *ChangeService) Watch(ctx context.Context, req *pb.WatchChangesRequest, stream Sender[pb.WatchChangesResponse]) error {
	return h.watch(ctx, req, stream)
}

func (h *ChangeService) watch(ctx context.Context, req *pb.WatchChangesRequest, stream Sender[pb.WatchChangesResponse]) (resultErr error) {
	if req == nil || protoschema.RejectUnknownFields(req.ProtoReflect()) != nil || len(req.GetPrefix()) > 1024 || !utf8.ValidString(req.GetPrefix()) ||
		(req.GetProjection() != pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY && req.GetProjection() != pb.ChangeProjection_CHANGE_PROJECTION_VALUE) ||
		(req.GetBootstrap() == (len(req.GetCursor()) != 0)) {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid change request"))
	}
	admission, err := h.svc.dataAdmission(ctx)
	if err != nil {
		return err
	}
	var binding [32]byte
	if admission != nil {
		scope := changeScope(admission.Access(), req.GetProjection(), false)
		if scope.Within(req.GetPrefix()).Empty() && changeScope(admission.Access(), req.GetProjection(), true).Within(req.GetPrefix()).Empty() {
			return dataPermissionError()
		}
		binding = admission.ScopeBinding()
		actions := []security.Action{security.CDCIdentity}
		if req.GetProjection() == pb.ChangeProjection_CHANGE_PROJECTION_VALUE {
			actions = append(actions, security.CDCValue, security.VertexRead)
		}
		var resources []security.PublicOutputResource
		if !changeScope(admission.Access(), req.GetProjection(), false).Within(req.GetPrefix()).Empty() {
			resources = append(resources, security.PublicOutputResource{Kind: security.OutputVertexCollection, Prefix: req.GetPrefix(), Actions: actions})
		}
		if !changeScope(admission.Access(), req.GetProjection(), true).Within(req.GetPrefix()).Empty() {
			resources = append(resources, security.PublicOutputResource{Kind: security.OutputEdgeCollection, Prefix: req.GetPrefix(), Actions: append(append([]security.Action(nil), actions...), security.EdgeRead)})
		}
		if err := bindCurrentDataOutput(ctx, admission, req, resources); err != nil {
			return err
		}
	}
	requestBinding := changeRequestBinding(req)
	projection := newChangeProjection(h.svc, req, admissionAccess(admission))
	var next map[string]uint64
	if !req.GetBootstrap() {
		next, err = h.cursors.open(req.GetCursor(), binding, requestBinding, h.now())
		if err != nil {
			return err
		}
	}
	var subscription *mutationlog.Subscription
	var fault <-chan struct{}
	var startErr, openErr error
	err = h.svc.withReplicationSubscribeCut(func(generation <-chan struct{}) {
		fault = generation
		var fromLocal uint64
		fromLocal, next, startErr = h.readChangeStartAtCut(ctx, req.GetBootstrap(), next)
		if startErr != nil {
			return
		}
		// No policy, projection or value lookup inside dispatcher's subsMu.
		if runtime := h.svc.runtime; runtime != nil && runtime.tarp != nil {
			relay := runtime.tarp
			if relay.relayDeliveryBudget == nil || relay.ordinaryReplay == nil || relay.publicLiveQueues == nil {
				openErr = errors.New("native subscription budget unavailable")
				return
			}
			admit, _ := ctx.Value(changeQueueAdmissionKey{}).(mutationlog.LiveQueueAdmission)
			if admit == nil {
				admit = relay.publicLiveQueues.Reserve
			}
			subscription, openErr = h.svc.log.SubscribeStreamWithTickets(fromLocal, nil, relay.ordinaryReplay, admit)
			return
		}
		subscription, openErr = h.svc.log.SubscribeStream(fromLocal, nil)
	})
	if subscription != nil {
		defer func() { _ = subscription.Close() }()
	}
	if err != nil {
		return changeSourceError(err)
	}
	if startErr != nil {
		if connect.CodeOf(startErr) == connect.CodeFailedPrecondition {
			return changeGapError()
		}
		return changeSourceError(startErr)
	}
	if openErr != nil {
		return changeSourceError(openErr)
	}
	h.metrics.OnSubscribeStarted()
	defer func() {
		h.metrics.OnSubscribeEnded()
		if resultErr != nil && ctx.Err() == nil {
			reason := "send_failed"
			if connect.CodeOf(resultErr) == connect.CodeFailedPrecondition {
				reason = "gapped"
			}
			h.metrics.OnSubscribeDropped(reason)
		}
	}()
	ready := func() error {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		select {
		case <-fault:
			return changeSourceError(nil)
		case <-subscription.Done():
			return changeSourceError(subscription.Err())
		default:
			return nil
		}
	}
	send := func(frame *pb.WatchChangesResponse) error {
		if err := ready(); err != nil {
			return err
		}
		if _, err := h.svc.dataAdmission(ctx); err != nil {
			return err
		}
		if err := ready(); err != nil {
			return err
		}
		return stream.Send(frame)
	}
	progress := func(bootstrap bool) error {
		cursor, err := h.cursors.seal(binding, requestBinding, next, h.now())
		if err != nil {
			return err
		}
		return send(&pb.WatchChangesResponse{Cursor: cursor, Bootstrap: bootstrap})
	}
	if req.GetBootstrap() {
		if err := progress(true); err != nil {
			return err
		}
	}
	sendEntry := func(entry mutationlog.Entry) error {
		mutation, valid := graphMutationFromLog(entry.Op)
		if !valid || len(mutation.GetOrigin()) != 16 || zeroNodeID(mutation.GetOrigin()) || mutation.GetSeq() == 0 || mutation.GetSeq() == math.MaxUint64 {
			return changeInvalidSource()
		}
		origin := hex.EncodeToString(mutation.GetOrigin())
		if mutation.GetSeq() < cursorNext(next, origin) {
			return nil
		}
		if mutation.GetSeq() != cursorNext(next, origin) {
			return changeSourceError(nil)
		}
		if len(next) == maxChangeOrigins && next[origin] == 0 {
			return changeGapError()
		}
		// Advance only after the complete exact projection is validated. It
		// may emit multiple frames, with a cursor on the last visible frame.
		if err := projection.project(ctx, mutation, func(visible bool) ([]byte, error) {
			next[origin] = mutation.GetSeq() + 1
			if !visible {
				return nil, nil
			}
			return h.cursors.seal(binding, requestBinding, next, h.now())
		}, send); err != nil {
			return err
		}
		return nil
	}
	ticker := time.NewTicker(h.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return rpcwire.ContextError(ctx.Err())
		case <-fault:
			return changeSourceError(nil)
		case <-subscription.Done():
			return changeSourceError(subscription.Err())
		case <-ticker.C:
			if err := progress(false); err != nil {
				return err
			}
		case entry, ok := <-subscription.Entries():
			if !ok {
				return changeSourceError(subscription.Err())
			}
			if err := ready(); err != nil {
				return err
			}
			// A committed append dispatches before releasing its enclosing graph
			// cut. Wait for certification before resolving or projecting it.
			if err := h.svc.withReplicationSubscribeCut(func(<-chan struct{}) {}); err != nil {
				return changeSourceError(err)
			}
			if err := ready(); err != nil {
				return err
			}
			if err := h.svc.runtime.withRelayTicket(ctx, subscription, entry, changeSourceError, sendEntry); err != nil {
				return err
			}
		}
	}
}

func changeScope(access *security.Access, projection pb.ChangeProjection, edges bool) *security.Scope {
	actions := []security.Action{security.CDCIdentity}
	if projection == pb.ChangeProjection_CHANGE_PROJECTION_VALUE {
		actions = []security.Action{security.CDCIdentity, security.CDCValue, security.VertexRead}
	}
	if edges {
		actions = append(actions, security.EdgeRead)
		return access.EdgeCandidateScope(actions...)
	}
	return access.Scope(actions...)
}

func changeLogicalKey(physical, prefix string, scope *security.Scope) (string, bool) {
	logical, err := keyspace.PhysicalKey(physical).Decode()
	return string(logical), err == nil && strings.HasPrefix(string(logical), prefix) && (scope == nil || scope.Contains(string(logical)))
}
