package egressusage

import (
	"context"
	"net/http"
)

type turnsKey struct{}

func WithTurns(ctx context.Context, t *Turns) context.Context {
	return context.WithValue(ctx, turnsKey{}, t)
}
func FromContext(ctx context.Context) *Turns {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(turnsKey{}).(*Turns)
	return t
}

const Header = "X-Sub2API-Usage-Mode"

// RequestTurns tolerates minimal Gin contexts used by non-HTTP adapters.
func RequestTurns(r *http.Request) *Turns {
	if r == nil {
		return nil
	}
	return FromContext(r.Context())
}

type httpPolicyPrefetchKey struct{}

// WithHTTPPolicyPrefetch lets an authorized forwarding path warm the setting
// used by its response writer without committing response headers or usage.
func WithHTTPPolicyPrefetch(ctx context.Context, prefetch func(context.Context)) context.Context {
	return context.WithValue(ctx, httpPolicyPrefetchKey{}, prefetch)
}

func PrefetchHTTPPolicy(ctx context.Context) {
	if prefetch, ok := ctx.Value(httpPolicyPrefetchKey{}).(func(context.Context)); ok {
		prefetch(ctx)
	}
}
