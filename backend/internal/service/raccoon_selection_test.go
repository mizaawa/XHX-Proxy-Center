//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type raccoonCountingSnapshot struct {
	*openAISnapshotCacheStub
	reads int
}

func (c *raccoonCountingSnapshot) GetSnapshot(ctx context.Context, b SchedulerBucket) ([]*Account, bool, error) {
	c.reads++
	return c.openAISnapshotCacheStub.GetSnapshot(ctx, b)
}

type raccoonCountingRepo struct {
	schedulerTestOpenAIAccountRepo
	checked []int64
}

func (r *raccoonCountingRepo) GetRaccoonSchedulingAccount(ctx context.Context, id int64) (*Account, error) {
	r.checked = append(r.checked, id)
	return r.GetByID(ctx, id)
}

func TestRaccoonSelectionReusesPoolButRechecksWinners(t *testing.T) {
	for _, batch := range []bool{true, false} {
		cfg := &config.Config{}
		cfg.Gateway.Scheduling.LoadBatchEnabled = batch
		ctx := WithRaccoonSelectionCache(context.Background())
		gid := int64(13)
		snap := &raccoonCountingSnapshot{openAISnapshotCacheStub: &openAISnapshotCacheStub{}}
		repo := new(raccoonCountingRepo)
		for i := 1; i <= 6; i++ {
			a := raccoonTestAccount()
			a.ID, a.GroupIDs, a.Priority = int64(i), []int64{gid}, i
			snap.snapshotAccounts = append(snap.snapshotAccounts, a)
			repo.accounts = append(repo.accounts, *a)
		}
		var released, acquired []int64
		load := schedulerTestConcurrencyCache{acquireResults: map[int64]bool{1: false}, acquiredIDs: &acquired, releasedIDs: &released}
		svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, schedulerSnapshot: NewSchedulerSnapshotService(snap, nil, repo, nil, cfg), concurrencyService: NewConcurrencyService(load)}
		selectOne := func(excluded map[int64]struct{}) int64 {
			pick, err := svc.selectAccountWithLoadAwareness(ctx, &gid, PlatformRaccoon, "", RaccoonDefaultModel, excluded, false, OpenAIEndpointCapabilityChatCompletions, false)
			require.NoError(t, err)
			require.True(t, pick.Acquired)
			pick.ReleaseFunc()
			return pick.Account.ID
		}
		require.EqualValues(t, 2, selectOne(nil))
		require.Equal(t, []int64{2}, repo.checked)
		reset := time.Now().Add(time.Minute)
		repo.accounts[2].RateLimitResetAt = &reset
		repo.accounts[3].GroupIDs = nil
		repo.accounts[4].Schedulable = false
		repo.accounts[5].Concurrency = 2
		require.EqualValues(t, 6, selectOne(map[int64]struct{}{2: {}}))
		require.Equal(t, 1, snap.reads)
		require.Equal(t, []int64{2, 3, 4, 5, 6}, repo.checked)
		require.Equal(t, []int64{2, 3, 4, 5, 6, 6}, released)
		require.Equal(t, []int64{1, 2, 1, 3, 4, 5, 6, 6}, acquired)
		_, err := svc.schedulingSnapshotAccounts(ctx, nil, PlatformRaccoon)
		require.NoError(t, err)
		require.Equal(t, 2, snap.reads)
		_, err = svc.schedulingSnapshotAccounts(WithRaccoonSelectionCache(context.Background()), nil, PlatformRaccoon)
		require.NoError(t, err)
		require.Equal(t, 3, snap.reads)
	}
}

func TestRaccoonSelectionUsesActualSlotsAndAdvancedOverflow(t *testing.T) {
	a, b := raccoonTestAccount(), raccoonTestAccount()
	a.ID, b.ID = 1, 2
	factor := 8
	a.LoadFactor = &factor
	require.True(t, openAILegacyLoadMapFull(a, &AccountLoadInfo{CurrentConcurrency: 1}))
	a.Concurrency = 10
	require.False(t, openAILegacyLoadMapFull(a, &AccountLoadInfo{CurrentConcurrency: 8, WaitingCount: 1, LoadRate: 110}))
	busy := openAIAccountCandidateScore{account: a, score: 1, loadKnown: true, loadInfo: &AccountLoadInfo{CurrentConcurrency: 10}}
	idle := openAIAccountCandidateScore{account: b, loadInfo: &AccountLoadInfo{}}
	s := &defaultOpenAIAccountScheduler{service: &OpenAIGatewayService{concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{})}}
	req := OpenAIAccountScheduleRequest{Platform: PlatformRaccoon, RequestedModel: RaccoonDefaultModel}
	order := s.buildOpenAISelectionOrder(req, openAIAccountLoadPlan{topK: 1, candidates: []openAIAccountCandidateScore{busy, idle}})
	require.Len(t, order, 2)
	pick, _, err := s.tryAcquireOpenAISelectionOrder(context.Background(), req, order)
	require.NoError(t, err)
	require.NotNil(t, pick)
	defer pick.ReleaseFunc()
	require.Equal(t, b.ID, pick.Account.ID)
}
