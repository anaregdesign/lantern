// Package dataruntime: errors.go owns the small helpers the execution-layer
// RPC methods use to surface failures as native connect.Error values.
//
// Execution code returns these errors directly; the Connect handlers preserve
// them while wrapping successful messages. The error model is
// Connect's connect.CodeX enum end-to-end — no
// google.golang.org/grpc/{codes,status} dependency.
package dataruntime

import (
	"errors"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// traversalToConnect adds stable resource-safety errors on top of the shared
// context mapping. A PPR/community work budget exhaustion is deliberately a
// RESOURCE_EXHAUSTED failure, never a successful-but-truncated graph.
func traversalToConnect(err error, redactWork bool) error {
	if errors.Is(err, graphcache.ErrPPRWorkBudgetExceeded) {
		if redactWork {
			// Physical scan work includes rejected edges. Public authorized
			// requests receive the reason without counters from hidden data.
			err = graphcache.ErrPPRWorkBudgetExceeded
		}
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return rpcwire.ContextError(err)
}
