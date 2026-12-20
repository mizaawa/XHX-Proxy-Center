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
	newerBalance := snapshot(3, 70, nil)
	save(newerBalance)
	save(snapshot(1, 100, &used))
	restored := get()
	require.Equal(t, newerBalance.Points, restored.Points)
	require.True(t, newerBalance.ObservedAt.Equal(restored.ObservedAt))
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

func TestRaccoonPointsCooldownStorage(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	a := mustCreateAccount(t, tx.Client(), &service.Account{Name: "points cooldown", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth, Credentials: map[string]any{"access_token": "fixture"}})
	read := func() *service.Account { v, err := repo.GetByID(ctx, a.ID); require.NoError(t, err); return v }
	set := func(expected *service.Account, until *time.Time, want bool) {
		t.Helper()
		ok, err := repo.UpdateRaccoonPointsCooldownIfUnchanged(ctx, expected, until)
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}
	before := read()
	until := time.Now().Add(30 * time.Minute)
	replaced := read()
	replaced.Credentials["access_token"] = "other"
	set(replaced, &until, false)
	set(before, &until, true)
	blocked := read()
	require.False(t, blocked.IsSchedulable())
	require.True(t, blocked.Schedulable)
	set(before, nil, false)
	later := until.Add(time.Minute)
	set(blocked, &later, true)
	set(blocked, nil, false)
	set(read(), nil, true)
	require.True(t, read().IsSchedulable())
	require.NoError(t, repo.SetTempUnschedulable(ctx, a.ID, until, "other rule"))
	set(read(), nil, false)
	set(read(), &later, false)
	require.Equal(t, "other rule", read().TempUnschedulableReason)
}
