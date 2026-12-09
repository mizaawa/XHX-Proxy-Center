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
