//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/accountgroup"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGetRaccoonSchedulingAccount(t *testing.T) {
	tx := testEntTx(t)
	ctx := dbent.NewTxContext(context.Background(), tx)
	client := tx.Client()
	// Only a correctly scoped lookup can see the uncommitted records.
	repo := newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil)
	proxy := mustCreateProxy(t, client, &service.Proxy{Name: "current", Username: "fixture", Password: "fixture"})
	origin := mustCreateProxy(t, client, &service.Proxy{Name: "origin", Port: 8081})
	account := mustCreateAccount(t, client, &service.Account{
		Name: "scheduling", Platform: service.PlatformRaccoon, ProxyID: &proxy.ID,
		Credentials: map[string]any{"access_token": "first"}, Extra: map[string]any{"flag": true},
	})
	require.NoError(t, client.Account.UpdateOneID(account.ID).SetProxyFallbackOriginID(origin.ID).Exec(ctx))
	for i, name := range []string{"raccoon-scheduling-second", "raccoon-scheduling-first"} {
		group := mustCreateGroup(t, client, &service.Group{Name: name, Platform: service.PlatformRaccoon})
		mustBindAccountToGroup(t, client, account.ID, group.ID, 2-i)
	}

	read := func() *service.Account {
		t.Helper()
		got, err := repo.GetRaccoonSchedulingAccount(ctx, account.ID)
		require.NoError(t, err)
		return got
	}
	full, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	got := read()
	require.Equal(t, full.GroupIDs, got.GroupIDs)
	require.Len(t, got.AccountGroups, 2)
	require.Empty(t, got.Groups)
	for i, binding := range got.AccountGroups {
		require.Equal(t, account.ID, binding.AccountID)
		require.Equal(t, full.GroupIDs[i], binding.GroupID)
		require.Equal(t, i+1, binding.Priority)
		require.True(t, full.AccountGroups[i].CreatedAt.Equal(binding.CreatedAt))
		require.Nil(t, binding.Group)
	}
	require.Equal(t, full.Credentials, got.Credentials)
	require.Equal(t, full.Extra, got.Extra)
	require.Equal(t, full.Concurrency, got.Concurrency)
	require.True(t, got.IsSchedulable())
	require.True(t, full.UpdatedAt.Equal(got.UpdatedAt))
	require.NotNil(t, got.Proxy)
	require.Equal(t, full.Proxy.URL(), got.Proxy.URL())
	require.Equal(t, full.ProxyFallbackOriginName, got.ProxyFallbackOriginName)

	until := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	require.NoError(t, client.Account.UpdateOneID(account.ID).
		SetCredentials(map[string]any{"access_token": "next"}).SetSchedulable(false).
		SetRateLimitResetAt(until).Exec(ctx))
	require.NoError(t, client.Proxy.UpdateOneID(proxy.ID).SetDeletedAt(time.Now()).Exec(ctx))
	_, err = client.AccountGroup.Delete().Where(accountgroup.AccountIDEQ(account.ID)).Exec(ctx)
	require.NoError(t, err)
	got = read()
	require.False(t, got.Schedulable)
	require.NotNil(t, got.RateLimitResetAt)
	require.True(t, got.RateLimitResetAt.Equal(until))
	require.Equal(t, "next", got.GetCredential("access_token"))
	require.Nil(t, got.Proxy)
	require.Equal(t, &proxy.ID, got.ProxyID)
	require.Empty(t, got.GroupIDs)
	require.Empty(t, got.AccountGroups)

	require.NoError(t, client.Account.UpdateOneID(account.ID).SetDeletedAt(time.Now()).Exec(ctx))
	_, err = repo.GetRaccoonSchedulingAccount(ctx, account.ID)
	require.ErrorIs(t, err, service.ErrAccountNotFound)
	other := mustCreateAccount(t, client, &service.Account{Name: "other", Platform: service.PlatformOpenAI})
	_, err = repo.GetRaccoonSchedulingAccount(ctx, other.ID)
	require.ErrorIs(t, err, service.ErrAccountNotFound)
}
