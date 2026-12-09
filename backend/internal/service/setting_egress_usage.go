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
	def := egressusage.Default()
	if s == nil || s.settingRepo == nil {
		return def, nil
	}
	if v := s.egressPolicy.Load(); v != nil && time.Now().Before(v.expires) {
		return v.config, v.err
	}
	s.egressPolicyMu.Lock()
	defer s.egressPolicyMu.Unlock()
	if v := s.egressPolicy.Load(); v != nil && time.Now().Before(v.expires) {
		return v.config, v.err
	}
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
