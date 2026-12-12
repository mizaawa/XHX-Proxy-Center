//go:build unit

package service

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/stretchr/testify/require"
)

func TestEgressUsageSettingsPersistAndValidate(t *testing.T) {
	ctx := context.Background()
	repo := newStubSettingRepo()
	s := &SettingService{settingRepo: repo}
	base, err := s.EgressUsageSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, egressusage.Default(), base)
	v := base
	v.Enabled = true
	v.ReadMin = 27
	require.NoError(t, s.SetEgressUsageSettings(ctx, v))
	fresh := &SettingService{settingRepo: repo}
	got, err := fresh.EgressUsageSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, v, got)
	bad := v
	bad.ReadMax = 1
	require.Error(t, s.SetEgressUsageSettings(ctx, bad))
	got, err = s.EgressUsageSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, v, got)
	v.Enabled = false
	require.NoError(t, s.SetEgressUsageSettings(ctx, v))
	got, err = s.EgressUsageSettings(ctx)
	require.NoError(t, err)
	require.False(t, got.Active())
}

type egressPrefetchTestRepo struct {
	SettingRepository
	reads int
	ready chan struct{}
}

func (r *egressPrefetchTestRepo) GetValue(ctx context.Context, _ string) (string, error) {
	r.reads++
	select {
	case <-r.ready:
		return `{"scale_enabled":true,"scale_percent":200}`, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestEgressUsagePrefetch(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "completed"
		if canceled {
			name = "canceled"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				repo := &egressPrefetchTestRepo{ready: make(chan struct{})}
				s := &SettingService{settingRepo: repo}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				s.PrefetchEgressUsageSettings(ctx)
				synctest.Wait()
				require.Equal(t, 1, repo.reads)
				for range 10 {
					s.PrefetchEgressUsageSettings(t.Context())
				}
				synctest.Wait()
				require.Equal(t, 1, repo.reads, "concurrent requests must share one refresh")

				if canceled {
					cancel()
					synctest.Wait()
					require.Nil(t, s.cachedEgressPolicy(), "cancellation must not cache the default policy")
				}
				close(repo.ready)
				v, err := s.EgressUsageSettings(t.Context())
				require.NoError(t, err)
				require.True(t, v.ScaleEnabled)
				require.Equal(t, 200, v.ScalePercent)
				s.PrefetchEgressUsageSettings(t.Context())
				synctest.Wait()
				if canceled {
					require.Equal(t, 2, repo.reads, "next request must reload after cancellation")
				} else {
					require.Equal(t, 1, repo.reads, "a fresh policy must not query again")
				}
			})
		})
	}
}
