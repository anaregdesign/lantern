// Package client: retry.go configures the opt-in retry policy and classifies SDK methods (#849).
//
// WithRetry applies context-aware, bounded exponential backoff with full
// jitter only where an ambiguous response cannot change the result or
// repeat an unsafe mutation. ErrUnavailable does not prove the server
// rejected the request.
//
// The wire-level eligibility matrix belongs to replay.AllowsRequest:
//
//	reads (Get*/Scan*/Count*/Search*/Illuminate/status)  retryable
//	unconditional PutVertex(es)/PutEdge(s)                retryable
//	plain exact/prefix Deletes, conditional Put, Add      never: original results or
//	                                                     intervening Deletes make replay unsafe
//	receipt-bearing mutations                            never here; the dedicated path verifies
//	                                                     endpoint continuity before each attempt
//	streaming / io (Subscribe/Backup/Restore/…)          never (v1)
//	anything unclassified                                never (fail closed)
//
// Never retried regardless of policy: deterministic outcomes
// (NotFound/InvalidArgument/FailedPrecondition) and DeadlineExceeded (the
// budget is already spent). Default retryable code: Unavailable.
// ResourceExhausted is opt-in via RetryableCodes so it composes with the
// server-side capacity cap (#848) and rate limiter when the caller wants
// retry-after-decay semantics.
package client

import (
	"context"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/sdks/go/internal/replay"
)

// RetryPolicy configures WithRetry. The zero value is normalised to
// MaxAttempts=3, BaseDelay=100ms, MaxDelay=2s, RetryableCodes={Unavailable}.
type RetryPolicy struct {
	// MaxAttempts is the number of retry rounds including the first.
	// Values < 1 normalise to 3. For rotating NewLanternFailover calls a
	// round can visit each configured endpoint once. One endpoint visit
	// can send multiple chunks in a batched call. A pinned call stays with
	// its selected endpoint for every round.
	MaxAttempts int
	// BaseDelay seeds the exponential backoff (default 100ms). The delay
	// before attempt k (k >= 2) is uniformly random in
	// (0, min(MaxDelay, BaseDelay·2^(k-2))] — "full jitter".
	BaseDelay time.Duration
	// MaxDelay caps a single backoff sleep (default 2s).
	MaxDelay time.Duration
	// RetryableCodes lists the connect codes worth another attempt.
	// Empty defaults to {CodeUnavailable}. Add CodeResourceExhausted to
	// retry through the #848 capacity cap / rate limiter.
	RetryableCodes []connect.Code

	// Test seams: injected sleep and randomness. Nil uses real time and
	// math/rand. Unexported — production callers cannot (and must not)
	// touch them.
	sleepFn func(context.Context, time.Duration) error
	randFn  func() float64
}

func (p RetryPolicy) runtimePolicy() replay.Policy {
	return (replay.Policy{
		MaxAttempts:    p.MaxAttempts,
		BaseDelay:      p.BaseDelay,
		MaxDelay:       p.MaxDelay,
		RetryableCodes: p.RetryableCodes,
		Sleep:          p.sleepFn,
		Random:         p.randFn,
	}).Normalized()
}

// methodRetryClass is the SDK-method-level eligibility matrix. It exists
// for two consumers: the Failover wrappers (which dispatch per method, not
// per wire request) and the paired reflection test that walks EVERY public
// *Lantern RPC method and fails the build-time contract when a new method
// lands without a classification — the forced-decision rule.
type methodRetryClass int

const (
	// retryNever: never replayed (unsafe writes, streaming, or unclassified).
	retryNever methodRetryClass = iota
	// retryAlways: eligible for replay, including endpoint-bound receipt
	// mutations through their dedicated continuity-aware path.
	retryAlways
)

// methodRetryClasses classifies every public RPC-shaped method on *Lantern
// (and therefore every Failover wrapper). Adding an RPC method without a
// row here fails TestRetryEligibilityMatrix_CoversEveryRPC.
var methodRetryClasses = map[string]methodRetryClass{
	"GetCurrentPrincipal":                retryNever, // current binding refresh is explicitly caller-owned
	"GetCurrentUserID":                   retryNever, // self inspection follows the same one-attempt contract
	"MutateGraph":                        retryNever, // mixed receipt delivery is one-shot and caller-owned
	"CreateEdge":                         retryNever,
	"CreateEdges":                        retryNever,
	"CreateEdgesWithReceipt":             retryAlways,
	"CreateEdgeWithReceipt":              retryAlways,
	"GetVertex":                          retryAlways,
	"GetVertices":                        retryAlways,
	"GetEdge":                            retryAlways,
	"GetEdges":                           retryAlways,
	"PutVertex":                          retryAlways,
	"PutVertexAt":                        retryAlways,
	"PutVertices":                        retryAlways,
	"PutVertexIfAbsent":                  retryNever,
	"PutVertexIfAbsentAt":                retryNever,
	"PutVerticesIfAbsent":                retryNever,
	"PutEdge":                            retryAlways,
	"PutEdgeAt":                          retryAlways,
	"PutEdges":                           retryAlways,
	"DeleteVertex":                       retryNever,
	"DeleteVertices":                     retryNever,
	"DeleteEdge":                         retryNever,
	"DeleteEdges":                        retryNever,
	"DeleteEdgeContribution":             retryNever,
	"DeleteEdgeContributions":            retryNever,
	"DeleteVerticesByPrefix":             retryNever,
	"DeleteEdgesByPrefix":                retryNever,
	"ScanVertices":                       retryAlways,
	"ScanVerticesAll":                    retryAlways,
	"ScanVertexKeys":                     retryAlways,
	"ScanVertexKeysAll":                  retryAlways,
	"ScanEdges":                          retryAlways,
	"ScanEdgesAll":                       retryAlways,
	"CountVerticesByPrefix":              retryAlways,
	"SearchVertices":                     retryAlways,
	"SearchVerticesPage":                 retryAlways,
	"Illuminate":                         retryAlways,
	"GetServerStatus":                    retryAlways,
	"GetReplicationStatus":               retryAlways,
	"GetReceiptCapability":               retryAlways,
	"GetReceiptStatus":                   retryAlways,
	"GetReceiptStatuses":                 retryAlways,
	"PutVertexWithReceipt":               retryAlways,
	"PutVertexAtWithReceipt":             retryAlways,
	"PutVerticesWithReceipt":             retryAlways,
	"PutVertexIfAbsentWithReceipt":       retryAlways,
	"PutVertexIfAbsentAtWithReceipt":     retryAlways,
	"PutVerticesIfAbsentWithReceipt":     retryAlways,
	"DeleteVertexWithReceipt":            retryAlways,
	"DeleteVerticesWithReceipt":          retryAlways,
	"DeleteEdgeWithReceipt":              retryAlways,
	"DeleteEdgesWithReceipt":             retryAlways,
	"DeleteEdgeContributionWithReceipt":  retryAlways,
	"DeleteEdgeContributionsWithReceipt": retryAlways,
	"AddEdgeWithReceipt":                 retryAlways,
	"AddEdgeAtWithReceipt":               retryAlways,
	"AddEdgesWithReceipt":                retryAlways,
	"Ping":                               retryAlways,
	"AddEdge":                            retryNever,
	"AddEdgeAt":                          retryNever,
	"AddEdges":                           retryNever,
	"AddEdgeWithID":                      retryNever,
	"AddEdgeAtWithID":                    retryNever,
	"AddEdgesWithIDs":                    retryNever,
	"AddDecayingEdge":                    retryNever, // fans out into an AddEdges batch

	"Backup":               retryNever, // whole-graph stream dump — excluded in v1
	"Restore":              retryNever, // stream restore — excluded in v1
	"Subscribe":            retryNever, // server-streaming replication feed
	"WatchChanges":         retryNever, // application owns the opaque cursor and recovery
	"BootstrapIdentity":    retryNever, // recovery stream must not retry invisibly
	"SubscribeIdentity":    retryNever, // caller owns its durable vector cursor
	"NewIncrementalSearch": retryNever, // session constructor; per-query retries ride unary
	"SearchVerticesIter":   retryNever, // local iterator; each page owns its unary retry
}

// retryableMethod is the method-name counterpart to replay.AllowsRequest,
// consumed by Failover. Unknown methods fail closed (retryNever is the
// zero value). Receipt-bearing methods use this only on a pinned endpoint.
func retryableMethod(method string) bool {
	return methodRetryClasses[method] == retryAlways
}
