//go:build integration

package repository

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRaccoonSelectionPool(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	redis := testRedis(t)
	cache := NewSchedulerCache(redis)
	repo := NewAccountRepository(client, integrationDB, cache)
	group, err := client.Group.Create().SetName(fmt.Sprintf("raccoon-schedule-%d", time.Now().UnixNano())).SetPlatform(service.PlatformRaccoon).Save(ctx)
	require.NoError(t, err)
	gid := group.ID
	t.Cleanup(func() {
		_, err := integrationDB.Exec("DELETE FROM accounts WHERE id IN (SELECT account_id FROM account_groups WHERE group_id = $1)", gid)
		require.NoError(t, err)
		_, err = integrationDB.Exec("DELETE FROM groups WHERE id = $1", gid)
		require.NoError(t, err)
	})
	bucket := service.SchedulerBucket{GroupID: gid, Platform: service.PlatformRaccoon, Mode: service.SchedulerModeSingle}
	token, err := cache.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	for i := 0; i < 48; i++ {
		a, err := client.Account.Create().SetPlatform(service.PlatformRaccoon).SetName(fmt.Sprintf("scheduler-%d", i)).SetType(service.AccountTypeOAuth).SetConcurrency(3).SetSchedulable(true).SetCredentials(map[string]any{"office_identity": "personal", "access_token": "fixture"}).Save(ctx)
		require.NoError(t, err)
		_, err = client.AccountGroup.Create().SetAccountID(a.ID).SetGroupID(gid).Save(ctx)
		require.NoError(t, err)
	}
	accounts, err := repo.ListSchedulableByGroupIDAndPlatform(ctx, gid, service.PlatformRaccoon)
	require.NoError(t, err)
	require.Len(t, accounts, 48)
	require.NoError(t, cache.SetSnapshot(ctx, bucket, token, accounts))
	cfg := &config.Config{}
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	snap := service.NewSchedulerSnapshotService(cache, nil, repo, nil, cfg)
	svc := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, NewGatewayCache(redis), cfg, snap, service.NewConcurrencyService(NewConcurrencyCache(redis, 30, 60)), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	rounds := 4
	if os.Getenv("RACCOON_SELECTION_BENCH") == "1" {
		rounds = 200
	}
	for _, kind := range []string{"balanced", "sticky", "retry"} {
		var samples []time.Duration
		for i := 0; i < rounds; i++ {
			c := service.WithRaccoonSelectionCache(ctx)
			excluded := map[int64]struct{}{}
			session := fmt.Sprintf("%s-%d", kind, i)
			if kind == "sticky" {
				session = "fixed"
			}
			n := 1
			if kind == "retry" {
				n = 5
			}
			for j := 0; j < n; j++ {
				start := time.Now()
				pick, _, err := svc.SelectAccountWithSchedulerForCapability(c, &gid, "", session, service.RaccoonDefaultModel, excluded, service.OpenAIUpstreamTransportAny, service.OpenAIEndpointCapabilityChatCompletions, false, false, true, service.PlatformRaccoon)
				elapsed := time.Since(start)
				require.NoError(t, err)
				require.True(t, pick.Acquired)
				require.NotContains(t, excluded, pick.Account.ID)
				excluded[pick.Account.ID] = struct{}{}
				pick.ReleaseFunc()
				if n == 1 || j > 0 {
					samples = append(samples, elapsed)
				}
			}
		}
		slices.Sort(samples)
		t.Logf("%s n=%d p50=%s p95=%s p99=%s", kind, len(samples), samples[len(samples)/2-1], samples[(len(samples)*95-1)/100], samples[(len(samples)*99-1)/100])
	}
}
