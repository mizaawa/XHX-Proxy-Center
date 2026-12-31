package repository

import (
	"context"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestRaccoonRestrictionCASIncludesProxyAndAtomicSchedulerOutbox(t *testing.T) {
	for _, rows := range []int64{0, 1} {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(rows)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)
		proxy := int64(7)
		applied, err := repo.SetRaccoonOAuthRestrictionIfUnchanged(context.Background(), 42, map[string]any{"access_token": "synthetic", "_token_version": int64(9)}, &proxy, time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.Equal(t, rows == 1, applied)
		require.Len(t, exec.execQueries, 1)
		sql := normalizeSQLWhitespace(exec.execQueries[0])
		require.Contains(t, sql, "(a.credentials - 'raccoon_200109_pending') = ($6::jsonb - 'raccoon_200109_pending')")
		require.Contains(t, sql, "proxy_id IS NOT DISTINCT FROM $7")
		require.Contains(t, sql, "status = $5 AND a.schedulable")
		require.NotContains(t, sql, "schedulable = FALSE")
		require.Contains(t, sql, "GREATEST(a.rate_limit_reset_at, $1::timestamptz)")
		require.Contains(t, sql, "INSERT INTO scheduler_outbox")
		require.Equal(t, service.PlatformRaccoon, exec.execArgs[0][2])
		require.Equal(t, &proxy, exec.execArgs[0][6])
		require.Contains(t, exec.execArgs[0][5], `"_token_version":9`)
	}
}

func TestRaccoonForbiddenCASDisablesSchedulingAtomically(t *testing.T) {
	for _, rows := range []int64{0, 1} {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(rows)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)
		proxy := int64(7)
		applied, err := repo.SetRaccoonOAuthForbiddenIfUnchanged(context.Background(), 42, map[string]any{"access_token": "synthetic", "_token_version": int64(9)}, &proxy, service.RaccoonForbiddenMessage)
		require.NoError(t, err)
		require.Equal(t, rows == 1, applied)
		require.Len(t, exec.execQueries, 1)
		query := normalizeSQLWhitespace(exec.execQueries[0])
		require.Contains(t, query, "schedulable = FALSE")
		require.Contains(t, query, "AND a.status IN ($6, $7)")
		require.Contains(t, query, "AND a.schedulable")
		require.Contains(t, query, "(a.credentials - 'raccoon_200109_pending') = ($8::jsonb - 'raccoon_200109_pending')")
		require.Contains(t, query, "a.proxy_id IS NOT DISTINCT FROM $9")
		require.Contains(t, query, "INSERT INTO scheduler_outbox")
		args := exec.execArgs[0]
		require.Equal(t, service.StatusError, args[0])
		require.Equal(t, service.RaccoonForbiddenMessage, args[1])
		require.Equal(t, int64(42), args[2])
		require.Equal(t, service.PlatformRaccoon, args[3])
		require.Equal(t, service.AccountTypeOAuth, args[4])
		require.Equal(t, service.StatusActive, args[5])
		require.Equal(t, service.StatusError, args[6])
		require.Contains(t, args[7], `"_token_version":9`)
		require.Equal(t, &proxy, args[8])
		require.Equal(t, service.SchedulerOutboxEventAccountChanged, args[9])
	}
}

func TestRaccoonPointsCooldownCASAndOutbox(t *testing.T) {
	for _, rows := range []int64{0, 1} {
		exec := &recordingSQLExecutor{result: rowsAffectedResult(rows)}
		repo := newAccountRepositoryWithSQL(nil, exec, nil)
		proxy := int64(18)
		now := time.Now()
		until := now.Add(time.Hour)
		a := &service.Account{ID: 42, ProxyID: &proxy, Credentials: map[string]any{"access_token": "fixture"}, TempUnschedulableUntil: &now, TempUnschedulableReason: service.RaccoonPointsCooldownReason}
		for i, deadline := range []*time.Time{&until, nil} {
			ok, err := repo.UpdateRaccoonPointsCooldownIfUnchanged(context.Background(), a, deadline)
			require.NoError(t, err)
			require.Equal(t, rows > 0, ok)
			require.Len(t, exec.execQueries, i+1)
			query := normalizeSQLWhitespace(exec.execQueries[i])
			args := exec.execArgs[i]
			require.Contains(t, query, "a.credentials = $4::jsonb AND a.proxy_id IS NOT DISTINCT FROM $5")
			require.Contains(t, query, "a.temp_unschedulable_until IS NOT DISTINCT FROM $6")
			require.Contains(t, query, "COALESCE(a.temp_unschedulable_reason, '') = $7")
			require.Contains(t, query, "INSERT INTO scheduler_outbox")
			require.NotContains(t, query, "schedulable = FALSE")
			require.Equal(t, deadline, args[0])
			require.Equal(t, &proxy, args[4])
			require.Equal(t, &now, args[5])
			require.Equal(t, a.TempUnschedulableReason, args[6])
			require.Equal(t, service.SchedulerOutboxEventAccountChanged, args[7])
		}
	}
}
