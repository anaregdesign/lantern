// Package dispatch selects attempts without constructing requests or owning clients.
package dispatch

import (
	"context"
	"sync/atomic"

	"github.com/anaregdesign/lantern/sdks/go/internal/replay"
)

// Unary applies ordinary request replay policy to a selected endpoint. Each
// invocation of attempt sends the same request once. Receipt operations use
// their dedicated continuity-aware policy before invoking transport.
func Unary[Resp any](ctx context.Context, policy *replay.Policy, request any, attempt func() (*Resp, error)) (*Resp, error) {
	if policy == nil || !replay.AllowsRequest(request) {
		return attempt()
	}
	var response *Resp
	err := policy.Run(ctx, func() error {
		msg, err := attempt()
		if err == nil {
			response = msg
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return response, nil
}

// Cursor remembers the most recent selected endpoint of a fixed-size ring.
// Its zero value selects the first endpoint.
type Cursor struct {
	chosen atomic.Uint64
}

// Current snapshots the selected index among count endpoints.
func (c *Cursor) Current(count int) int {
	return int(c.chosen.Load() % uint64(count))
}

// Stick selects the responder for future calls.
func (c *Cursor) Stick(index int) {
	c.chosen.Store(uint64(index))
}

// Walk visits each endpoint at most once in sticky order. advance decides
// which results move to the next endpoint. The first decisive responder
// becomes sticky. Exhausting the ring returns the last error.
func (c *Cursor) Walk(count int, advance func(error) bool, attempt func(index int) error) error {
	start := c.Current(count)
	var last error
	for offset := range count {
		index := (start + offset) % count
		last = attempt(index)
		if !advance(last) {
			c.Stick(index)
			return last
		}
	}
	return last
}
