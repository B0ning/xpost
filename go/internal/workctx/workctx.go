// Package workctx lets shared work outlive its first caller while respecting
// the application shutdown that owns the underlying I/O.
package workctx

import (
	"context"
	"time"
)

type lifetimeKey struct{}

// WithLifetime tags a context with the lifetime shared by all its callers.
func WithLifetime(ctx, lifetime context.Context) context.Context {
	if lifetime == nil || lifetime.Done() == nil {
		return context.WithValue(ctx, lifetimeKey{}, lifetime)
	}
	derived, cancel := context.WithCancel(ctx)
	stopLifetime := context.AfterFunc(lifetime, cancel)
	// Remove the lifetime callback as soon as this operation ends for any
	// reason; sustained request traffic must not accumulate callbacks on life.
	context.AfterFunc(derived, func() { stopLifetime() })
	return context.WithValue(derived, lifetimeKey{}, lifetime)
}

// WithTimeout preserves the caller's values and detaches its cancellation and
// deadline. If the application supplied a lifetime, its cancellation still
// reaches the detached operation.
func WithTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	lifetime, _ := ctx.Value(lifetimeKey{}).(context.Context)
	if lifetime == nil || lifetime.Done() == nil {
		return work, cancel
	}
	stop := context.AfterFunc(lifetime, cancel)
	if lifetime.Err() != nil {
		cancel()
	}
	return work, func() {
		stop()
		cancel()
	}
}
