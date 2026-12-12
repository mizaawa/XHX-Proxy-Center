package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
)

const egressPolicyKey = "egress_cache_simulation_v1"

type egressPolicySnapshot struct {
	config  egressusage.Config
	expires time.Time
	err     error
}

// Shared reads are lock-free. Serialize reloads and writes so a concurrent
// refresh cannot restore a stale policy after an administrator switches it off.
func (s *SettingService) EgressUsageSettings(ctx context.Context) (egressusage.Config, error) {
	if s == nil || s.settingRepo == nil {
		return egressusage.Default(), nil
	}
	if v := s.cachedEgressPolicy(); v != nil {
		return v.config, v.err
	}
	s.egressPolicyMu.Lock()
	defer s.egressPolicyMu.Unlock()
	return s.loadEgressPolicyLocked(ctx)
}

// PrefetchEgressUsageSettings overlaps a cache miss with upstream I/O. At most
// one load or update owns the cache; this call never waits for that owner. Use
// the HTTP request context so abandoned requests do not leave a detached read.
func (s *SettingService) PrefetchEgressUsageSettings(ctx context.Context) {
	if s == nil || s.settingRepo == nil || ctx.Err() != nil || s.cachedEgressPolicy() != nil || !s.egressPolicyMu.TryLock() {
		return
	}
	go func() {
		defer s.egressPolicyMu.Unlock()
		_, _ = s.loadEgressPolicyLocked(ctx)
	}()
}

func (s *SettingService) cachedEgressPolicy() *egressPolicySnapshot {
	if v := s.egressPolicy.Load(); v != nil && time.Now().Before(v.expires) {
		return v
	}
	return nil
}

func (s *SettingService) loadEgressPolicyLocked(ctx context.Context) (egressusage.Config, error) {
	if v := s.cachedEgressPolicy(); v != nil {
		return v.config, v.err
	}
	def := egressusage.Default()
	v := def
	raw, err := s.settingRepo.GetValue(ctx, egressPolicyKey)
	if errors.Is(err, ErrSettingNotFound) {
		err = nil
	}
	if err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &v)
		if err == nil {
			err = v.Validate()
		}
	}
	ttl := 30 * time.Second
	if err != nil {
		v = def
		ttl = time.Second
	}
	if ctx.Err() == nil {
		s.egressPolicy.Store(&egressPolicySnapshot{v, time.Now().Add(ttl), err})
	}
	return v, err
}
func (s *SettingService) SetEgressUsageSettings(ctx context.Context, v egressusage.Config) error {
	if err := v.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.egressPolicyMu.Lock()
	defer s.egressPolicyMu.Unlock()
	if err = s.settingRepo.Set(ctx, egressPolicyKey, string(b)); err == nil {
		s.egressPolicy.Store(&egressPolicySnapshot{v, time.Now().Add(30 * time.Second), nil})
	}
	return err
}
