package provider

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/time/rate"

	coregraph "github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/config"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

// ---------------------------------------------------------------------------
// Request validation
// ---------------------------------------------------------------------------

// ValidationLimits is the ordinary operational request-size policy.
type ValidationLimits = config.ValidationLimits

type ValidationInterceptor struct {
	limits     ValidationLimits
	policies   dataruntime.RequestPolicySource
	rejectHook func(reason string)
	logger     *slog.Logger
}

func NewValidationInterceptor(l ValidationLimits) *ValidationInterceptor {
	return &ValidationInterceptor{limits: l}
}

// WithRequestPolicySource binds the effective owner shared with data execution.
// It must be called during composition, before any requests are accepted.
func (v *ValidationInterceptor) WithRequestPolicySource(source dataruntime.RequestPolicySource) *ValidationInterceptor {
	v.policies = source
	return v
}

// WithRejectHook registers a callback invoked once per rejected request
// with the canonical reason label (one of empty_key, key_too_long,
// empty_batch, batch_too_large, nil_item, bad_weight, step_too_large,
// k_too_large, bad_contrib_id). Used by provider/metrics to bump
// lantern_validation_rejected_total{reason}. A nil hook disables the
// callback; safe to call exactly once during wiring.
func (v *ValidationInterceptor) WithRejectHook(f func(reason string)) *ValidationInterceptor {
	v.rejectHook = f
	return v
}

// WithLogger registers a logger that receives a debug-level "validation
// rejected" line per rejection with the canonical reason label and the
// formatted error message. Operators flip LANTERN_LOG_LEVEL=debug to
// surface field-level rejection reasons during incident triage; prod
// stays quiet at the default info level. A nil logger disables emission.
func (v *ValidationInterceptor) WithLogger(l *slog.Logger) *ValidationInterceptor {
	v.logger = l
	return v
}

// reject fires the registered hook (if any) and returns the constructed
// Connect error. Centralised so every validation rejection path is
// counted exactly once.
func (v *ValidationInterceptor) reject(reason string, format string, args ...any) error {
	if v.rejectHook != nil {
		v.rejectHook(reason)
	}
	err := connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
	if v.logger != nil && v.logger.Enabled(context.Background(), slog.LevelDebug) {
		v.logger.LogAttrs(context.Background(), slog.LevelDebug, "validation rejected",
			slog.String("reason", reason),
			slog.String("error", err.Error()),
		)
	}
	return err
}

func (v *ValidationInterceptor) validate(req any) error {
	switch r := req.(type) {
	case *pb.GetVertexRequest:
		return v.checkKey("key", r.GetKey())
	case *pb.GetVerticesRequest:
		if err := v.checkBatch(len(r.GetKeys())); err != nil {
			return err
		}
		for i, k := range r.GetKeys() {
			if err := v.checkKey(fmt.Sprintf("keys[%d]", i), k); err != nil {
				return err
			}
		}
	case *pb.DeleteVertexRequest:
		return v.checkKey("key", r.GetKey())
	case *pb.DeleteVerticesRequest:
		if err := v.checkBatch(len(r.GetKeys())); err != nil {
			return err
		}
		for i, k := range r.GetKeys() {
			if err := v.checkKey(fmt.Sprintf("keys[%d]", i), k); err != nil {
				return err
			}
		}
	case *pb.PutVerticesRequest:
		if err := v.checkBatch(len(r.GetVertices())); err != nil {
			return err
		}
		for i, vx := range r.GetVertices() {
			if vx == nil {
				return v.reject("nil_item", "vertices[%d] is nil", i)
			}
			if err := v.checkKey(fmt.Sprintf("vertices[%d].key", i), vx.GetKey()); err != nil {
				return err
			}
		}
	case *pb.MutateGraphRequest:
		items := r.GetItems()
		if len(items) > graphcache.GraphMutationMaxItems {
			// The mixed handler rejects this shape. Skip scanning its keys.
			return nil
		}
		for i, item := range items {
			switch operation := item.GetOperation().(type) {
			case *pb.GraphMutationItem_PutVertex:
				if operation == nil || operation.PutVertex == nil {
					continue
				}
				if err := v.checkKey(fmt.Sprintf("items[%d].put_vertex.key", i), operation.PutVertex.GetKey()); err != nil {
					return err
				}
			case *pb.GraphMutationItem_AddEdge:
				if operation == nil || operation.AddEdge.GetEdge() == nil {
					continue
				}
				edge := operation.AddEdge.GetEdge()
				if err := v.checkKey(fmt.Sprintf("items[%d].add_edge.edge.tail", i), edge.GetTail()); err != nil {
					return err
				}
				if err := v.checkKey(fmt.Sprintf("items[%d].add_edge.edge.head", i), edge.GetHead()); err != nil {
					return err
				}
			}
		}
	case *pb.GetEdgeRequest:
		if err := v.checkKey("tail", r.GetTail()); err != nil {
			return err
		}
		return v.checkKey("head", r.GetHead())
	case *pb.GetEdgesRequest:
		if err := v.checkBatch(len(r.GetEdges())); err != nil {
			return err
		}
		for i, e := range r.GetEdges() {
			if e == nil {
				return v.reject("nil_item", "edges[%d] is nil", i)
			}
			if err := v.checkKey(fmt.Sprintf("edges[%d].tail", i), e.GetTail()); err != nil {
				return err
			}
			if err := v.checkKey(fmt.Sprintf("edges[%d].head", i), e.GetHead()); err != nil {
				return err
			}
		}
	case *pb.DeleteEdgeRequest:
		if err := v.checkKey("tail", r.GetTail()); err != nil {
			return err
		}
		return v.checkKey("head", r.GetHead())
	case *pb.DeleteEdgesRequest:
		if err := v.checkBatch(len(r.GetEdges())); err != nil {
			return err
		}
		for i, e := range r.GetEdges() {
			if e == nil {
				return v.reject("nil_item", "edges[%d] is nil", i)
			}
			if err := v.checkKey(fmt.Sprintf("edges[%d].tail", i), e.GetTail()); err != nil {
				return err
			}
			if err := v.checkKey(fmt.Sprintf("edges[%d].head", i), e.GetHead()); err != nil {
				return err
			}
		}
	case *pb.DeleteEdgeContributionRequest:
		return v.validateContributionKey(&pb.EdgeContributionKey{
			Tail: r.GetTail(), Head: r.GetHead(), ContribId: r.GetContribId(),
		}, "contribution")
	case *pb.DeleteEdgeContributionsRequest:
		if err := v.checkBatch(len(r.GetContributions())); err != nil {
			return err
		}
		for i, key := range r.GetContributions() {
			if err := v.validateContributionKey(key, fmt.Sprintf("contributions[%d]", i)); err != nil {
				return err
			}
		}
	case *pb.CreateEdgeRequest:
		return v.validateEdges([]*pb.Edge{r.GetEdge()})
	case *pb.CreateEdgesRequest:
		return v.validateEdges(r.GetEdges())
	case *pb.AddEdgeRequest:
		return v.validateEdges([]*pb.Edge{r.GetEdge()})
	case *pb.AddEdgesRequest:
		return v.validateEdges(r.GetEdges())
	case *pb.PutEdgeRequest:
		return v.validateEdges([]*pb.Edge{r.GetEdge()})
	case *pb.PutEdgesRequest:
		return v.validateEdges(r.GetEdges())
	case *pb.GetReceiptStatusesRequest:
		return v.checkBatchLimit(len(r.GetOperationIds()), v.receiptStatusBatchLimit())
	case *pb.IlluminateRequest:
		if err := v.checkKey("seed", r.GetSeed()); err != nil {
			return err
		}
		// Per-arm caps (#846): the oneof moved the traversal knobs into
		// per-family messages, so the limits are enforced on whichever arm
		// is selected. IlluminateMaxK caps every "how much comes back /
		// survives per hop" knob: bfs.fan_out and ppr.top_n. An unset oneof
		// carries no knobs to cap.
		switch params := r.GetParams().(type) {
		case *pb.IlluminateRequest_Bfs:
			if v.limits.IlluminateMaxStep > 0 && int(params.Bfs.GetStep()) > v.limits.IlluminateMaxStep {
				return v.reject("step_too_large", "bfs.step %d exceeds max %d", params.Bfs.GetStep(), v.limits.IlluminateMaxStep)
			}
			if v.limits.IlluminateMaxK > 0 && int(params.Bfs.GetFanOut()) > v.limits.IlluminateMaxK {
				return v.reject("k_too_large", "bfs.fan_out %d exceeds max %d", params.Bfs.GetFanOut(), v.limits.IlluminateMaxK)
			}
		case *pb.IlluminateRequest_Ppr:
			if v.limits.IlluminateMaxK > 0 && int(params.Ppr.GetTopN()) > v.limits.IlluminateMaxK {
				return v.reject("k_too_large", "ppr.top_n %d exceeds max %d", params.Ppr.GetTopN(), v.limits.IlluminateMaxK)
			}
		case *pb.IlluminateRequest_Community:
			if v.limits.IlluminateMaxK > 0 && int(params.Community.GetMaxSize()) > v.limits.IlluminateMaxK {
				return v.reject("k_too_large", "community.max_size %d exceeds max %d", params.Community.GetMaxSize(), v.limits.IlluminateMaxK)
			}
		}
	}
	return nil
}

func (v *ValidationInterceptor) validateEdges(edges []*pb.Edge) error {
	if err := v.checkBatch(len(edges)); err != nil {
		return err
	}
	for i, e := range edges {
		if e == nil {
			return v.reject("nil_item", "edges[%d] is nil", i)
		}
		if err := v.checkKey(fmt.Sprintf("edges[%d].tail", i), e.GetTail()); err != nil {
			return err
		}
		if err := v.checkKey(fmt.Sprintf("edges[%d].head", i), e.GetHead()); err != nil {
			return err
		}
		if !coregraph.IsFiniteEdgeSourceWeight(e.GetWeight()) {
			return v.reject("bad_weight", "edges[%d].weight must be finite, got %v", i, e.GetWeight())
		}
	}
	return nil
}

func (v *ValidationInterceptor) validateContributionKey(key *pb.EdgeContributionKey, field string) error {
	if key == nil {
		return v.reject("nil_item", "%s is nil", field)
	}
	if err := v.checkKey(field+".tail", key.GetTail()); err != nil {
		return err
	}
	if err := v.checkKey(field+".head", key.GetHead()); err != nil {
		return err
	}
	id := key.GetContribId()
	var zero [24]byte
	if len(id) != len(zero) || bytes.Equal(id, zero[:]) {
		return v.reject("bad_contrib_id", "%s.contrib_id must be a nonzero 24-byte ID", field)
	}
	return nil
}

func (v *ValidationInterceptor) checkKey(field, value string) error {
	if value == "" {
		return v.reject("empty_key", "%s must not be empty", field)
	}
	if v.limits.MaxKeyLen > 0 && len(value) > v.limits.MaxKeyLen {
		return v.reject("key_too_long", "%s length %d exceeds max %d", field, len(value), v.limits.MaxKeyLen)
	}
	return nil
}

func (v *ValidationInterceptor) checkBatch(n int) error {
	return v.checkBatchLimit(n, v.limits.MaxBatchSize)
}

func (v *ValidationInterceptor) checkBatchLimit(n, maxBatchSize int) error {
	if n == 0 {
		return v.reject("empty_batch", "request batch must not be empty")
	}
	if maxBatchSize > 0 && n > maxBatchSize {
		return v.reject("batch_too_large", "batch size %d exceeds max %d", n, maxBatchSize)
	}
	return nil
}

func (v *ValidationInterceptor) receiptStatusBatchLimit() int {
	if v.limits.MaxBatchSize > 0 && v.limits.MaxBatchSize < dataruntime.MaxReceiptStatusBatchSize {
		return v.limits.MaxBatchSize
	}
	return dataruntime.MaxReceiptStatusBatchSize
}

// ---------------------------------------------------------------------------
// Rate limiting
// ---------------------------------------------------------------------------

// RateLimitInterceptor enforces a process-wide token bucket. Requests beyond
// the bucket return codes.ResourceExhausted so well-behaved clients (and the
// SDK's default retry policy) can back off.
type RateLimitInterceptor struct {
	mu         sync.Mutex
	lim        *rate.Limiter
	policy     RateLimitConfig
	policyErr  error
	generation uint64
	bootstrap  RateLimitConfig
	rejectHook func()
	now        func() time.Time
	recovery   *rateRecoveryRuntime
}

func NewRateLimitInterceptor(rps float64, burst int) *RateLimitInterceptor {
	r := &RateLimitInterceptor{now: time.Now, bootstrap: RateLimitConfig{RPS: rps, Burst: burst}}
	if math.IsNaN(rps) || math.IsInf(rps, 0) {
		r.policyErr = errRateLimitPolicy
		return r
	}
	// The startup constructor retains the historical disabled and burst
	// fallback rules. Managed updates use Configure's canonical pair instead.
	if rps <= 0 {
		return r
	}
	if burst <= 0 {
		// Avoid an undefined out-of-range float-to-int conversion.
		if rps < float64(int(^uint(0)>>1)) {
			burst = int(rps)
		}
		burst = max(burst, 1)
	}
	_ = r.Configure(rps, burst)
	return r
}

var errRateLimitPolicy = errors.New("rate policy requires finite nonnegative RPS, zero burst when disabled, and positive burst when enabled")
var errRateLimitManaged = errors.New("rate policy is managed by committed authority")
var errRateLimitGeneration = errors.New("rate policy generation conflicts")

// RateLimitSnapshot is one atomic effective pair and application generation.
// Invalid bootstrap input remains an error, never a fabricated default policy.
type RateLimitSnapshot struct {
	Config     RateLimitConfig
	Generation uint64
	Error      error
}

func validRateLimitPolicy(rps float64, burst int) bool {
	return !math.IsNaN(rps) && !math.IsInf(rps, 0) && rps >= 0 && !math.Signbit(rps) &&
		(rps == 0 && burst == 0 || rps > 0 && burst > 0)
}

// Configure atomically changes the per-process pair for future admissions.
// An enabled bucket retains existing credit rather than receiving a fresh burst.
// Enabling a previously disabled bucket intentionally grants its initial burst.
func (r *RateLimitInterceptor) Configure(rps float64, burst int) error {
	if r == nil || !validRateLimitPolicy(rps, burst) {
		return errRateLimitPolicy
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != 0 {
		return errRateLimitManaged
	}
	r.configureLocked(RateLimitConfig{RPS: rps, Burst: burst})
	return nil
}

// applyManagedRate is the trusted verified-policy seam. The generation and
// actual pair publish under the same mutex as every admission and observation.
func (r *RateLimitInterceptor) applyManagedRate(policy RateLimitConfig, generation uint64) error {
	if r == nil || generation == 0 || !validRateLimitPolicy(policy.RPS, policy.Burst) {
		return errRateLimitPolicy
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if generation < r.generation || generation == r.generation && (r.policyErr != nil || r.policy != policy) {
		return errRateLimitGeneration
	}
	r.configureLocked(policy)
	r.generation = generation
	return nil
}

// Caller owns mu and has validated the canonical pair. This never touches the
// independently owned recovery allowance.
func (r *RateLimitInterceptor) configureLocked(policy RateLimitConfig) {
	if r.policyErr == nil && r.policy == policy {
		return
	}
	if policy.RPS == 0 {
		r.lim = nil
	} else if r.lim == nil {
		r.lim = rate.NewLimiter(rate.Limit(policy.RPS), policy.Burst)
	} else {
		// Every Allow holds this same owner mutex: neither half of the pair
		// can become visible between the two limiter updates. Capture time
		// inside the lock so a waiting update cannot rewind the bucket clock.
		now := time.Now
		if r.now != nil {
			now = r.now
		}
		at := now()
		r.lim.SetLimitAt(at, rate.Limit(policy.RPS))
		r.lim.SetBurstAt(at, policy.Burst)
	}
	r.policy, r.policyErr = policy, nil
}

// Configuration returns the last installed pair or an invalid-bootstrap error.
// Invalid constructor input is closed admission, never an implicit disable.
func (r *RateLimitInterceptor) Configuration() (RateLimitConfig, error) {
	actual := r.Snapshot()
	return actual.Config, actual.Error
}

func (r *RateLimitInterceptor) Snapshot() RateLimitSnapshot {
	if r == nil {
		return RateLimitSnapshot{Error: errRateLimitPolicy}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return RateLimitSnapshot{Config: r.policy, Generation: r.generation, Error: r.policyErr}
}

func (r *RateLimitInterceptor) Allow() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.policyErr != nil {
		return false
	}
	if r.lim == nil {
		return true
	}
	now := time.Now
	if r.now != nil {
		now = r.now
	}
	return r.lim.AllowN(now(), 1)
}

func (r *RateLimitInterceptor) rejected() {
	r.mu.Lock()
	hook := r.rejectHook
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
}

// WithRejectHook registers a callback invoked once per rejected RPC
// before codes.ResourceExhausted is returned. Used by provider/metrics
// to bump lantern_rate_limit_rejected_total. A nil hook disables the
// callback; safe to call exactly once during wiring.
func (r *RateLimitInterceptor) WithRejectHook(f func()) *RateLimitInterceptor {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rejectHook = f
	return r
}

// ---------------------------------------------------------------------------
// TLS
// ---------------------------------------------------------------------------

// loadClientCAPool reads the PEM-encoded CA bundle at path into a
// fresh *x509.CertPool. Returns an error when the file is missing /
// unreadable or contains zero parseable certificates. Consumed by
// loadTLSConfig (lantern_listener.go) when LANTERN_TLS_CLIENT_CA_FILE
// is set; kept here so the TLS knobs live alongside the TLSConfig type.
func loadClientCAPool(path string) (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("client CA file contained no usable certificates")
	}
	return pool, nil
}
