//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAILegacyStickyBusyTriesIdleAlternateBeforeWaiting(t *testing.T) {
	groupID := int64(4101)
	accounts := []Account{
		{ID: 41001, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 2, Priority: 0, GroupIDs: []int64{groupID}},
		{ID: 41002, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 2, Priority: 1, GroupIDs: []int64{groupID}},
	}
	session := "sticky-wait-spillover"
	cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:" + session: 41001}}
	concurrencyCache := schedulerTestConcurrencyCache{
		acquireResults: map[int64]bool{41001: false, 41002: true},
		waitCounts:     map[int64]int{41001: 0},
		loadMap: map[int64]*AccountLoadInfo{
			41001: {AccountID: 41001, CurrentConcurrency: 2, LoadRate: 100},
			41002: {AccountID: 41002, CurrentConcurrency: 0, LoadRate: 0},
		},
	}
	cfg := &config.Config{}
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 2
	cfg.Gateway.Scheduling.StickySessionWaitTimeout = 120 * time.Second
	svc := &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cache:              cache,
		cfg:                cfg,
		concurrencyService: NewConcurrencyService(concurrencyCache),
	}
	selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, session, "gpt-5.1", nil)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.NotNil(t, selection.Account)
	require.Equal(t, int64(41002), selection.Account.ID)
	require.Nil(t, selection.WaitPlan)
	require.True(t, selection.Acquired)
	require.Equal(t, int64(41001), cache.sessionBindings["openai:"+session], "spillover must preserve the sticky binding")
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}

func TestOpenAILegacyLoadAwarenessIgnoresWaitingCountForCapacity(t *testing.T) {
	groupID := int64(4102)
	accounts := []Account{
		{ID: 41003, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 2, Priority: 0, GroupIDs: []int64{groupID}},
	}
	concurrencyCache := schedulerTestConcurrencyCache{
		acquireResults: map[int64]bool{41003: true},
		loadMap: map[int64]*AccountLoadInfo{
			41003: {AccountID: 41003, CurrentConcurrency: 1, WaitingCount: 8, LoadRate: 450},
		},
	}
	cfg := &config.Config{}
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	svc := &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cache:              &schedulerTestGatewayCache{},
		cfg:                cfg,
		concurrencyService: NewConcurrencyService(concurrencyCache),
	}
	selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "", "gpt-5.1", nil)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.NotNil(t, selection.Account)
	require.Equal(t, int64(41003), selection.Account.ID)
	require.Nil(t, selection.WaitPlan)
	require.True(t, selection.Acquired)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}
