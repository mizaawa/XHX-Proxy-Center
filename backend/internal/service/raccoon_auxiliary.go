package service

import (
	"context"
	"crypto/sha256"
	"maps"
	"net/http"
	"sync"
	"time"
)

// Ordinary throttles on auxiliary APIs only delay that operation. Keep the
// wait local to this worker, isolated by account, login, organization and proxy.
// A provider restriction (200109) still goes through the durable OAuth gate.
type raccoonAuxiliaryKey struct {
	accountID int64
	scope     [sha256.Size]byte
	operation string
}

func raccoonAuxiliaryScope(a *Account, operation string) raccoonAuxiliaryKey {
	return raccoonAuxiliaryKey{a.ID, raccoonPointsScope(a, a.GetCredential("access_token")), operation}
}

type raccoonAuxiliaryCooldowns struct {
	mu          sync.Mutex
	until       map[raccoonAuxiliaryKey]time.Time
	nextCleanup time.Time
}

func (c *raccoonAuxiliaryCooldowns) active(key raccoonAuxiliaryKey, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.until[key].After(now)
}

func (c *raccoonAuxiliaryCooldowns) record(ctx context.Context, gateway *OpenAIGatewayService, a *Account, key raccoonAuxiliaryKey, headers http.Header) {
	now := time.Now()
	reset := gateway.raccoonLimits().raccoonCooldownUntil(ctx, a, headers, now)
	if !reset.After(now) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.until == nil {
		c.until = make(map[raccoonAuxiliaryKey]time.Time)
	}
	if !now.Before(c.nextCleanup) {
		maps.DeleteFunc(c.until, func(_ raccoonAuxiliaryKey, until time.Time) bool { return !until.After(now) })
		c.nextCleanup = now.Add(time.Minute)
	}
	if reset.After(c.until[key]) {
		c.until[key] = reset
	}
}
