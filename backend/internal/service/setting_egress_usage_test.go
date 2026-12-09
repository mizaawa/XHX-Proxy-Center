//go:build unit

package service

import (
	"context"
	"testing"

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
