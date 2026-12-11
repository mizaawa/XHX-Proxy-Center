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
