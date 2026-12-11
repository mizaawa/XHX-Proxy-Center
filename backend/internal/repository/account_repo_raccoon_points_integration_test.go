//go:build integration

package repository

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRaccoonPointsSnapshotStorage(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	account := mustCreateAccount(t, tx.Client(), &service.Account{Name: "points snapshot", Platform: service.PlatformRaccoon})
	id := account.ID
	before, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	key := sha256.Sum256([]byte("fixture"))
	base := time.Now().UTC().Truncate(time.Second)
	snapshot := func(seconds int, remaining int64, used *int64) *service.RaccoonPointsSnapshot {
		return &service.RaccoonPointsSnapshot{ObservedAt: base.Add(time.Duration(seconds) * time.Second), Points: raccoonoauth.PointsBalance{AvailablePoints: remaining, UsedPoints: used, UsageComplete: used != nil}}
	}
	get := func() *service.RaccoonPointsSnapshot {
		t.Helper()
		v, err := repo.GetRaccoonPointsSnapshot(ctx, id, key)
		require.NoError(t, err)
		return v
	}
	save := func(v *service.RaccoonPointsSnapshot) {
		t.Helper()
		require.NoError(t, repo.SaveRaccoonPointsSnapshot(ctx, id, key, v))
	}
	require.Nil(t, get())
	partial := snapshot(1, 90, nil)
	save(partial)
	require.Equal(t, partial.Points, get().Points)
	used := int64(10)
	full := snapshot(2, 80, &used)
	save(full)
	save(snapshot(3, 70, nil))
	save(snapshot(1, 100, &used))
	restored := get()
	require.Equal(t, full.Points, restored.Points)
	require.True(t, full.ObservedAt.Equal(restored.ObservedAt))
	zero := int64(0)
	latest := snapshot(4, 0, &zero)
	save(latest)
	require.Equal(t, latest.Points, get().Points)
	another, err := repo.GetRaccoonPointsSnapshot(ctx, id, sha256.Sum256([]byte("other")))
	require.NoError(t, err)
	require.Nil(t, another)
	durable, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.True(t, durable.UpdatedAt.Equal(before.UpdatedAt), "display refresh must not touch the account revision")
	require.NoError(t, repo.Delete(ctx, id))
	require.Nil(t, get())
}
