//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/stretchr/testify/require"
)

type raccoonVerificationRepo struct {
	raccoonRestrictionRepo
	accounts map[int64]*Account
}

// The test worker uses one slot to exercise the queue after a failed check.
func (r *raccoonVerificationRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.account = r.accounts[id]
	return r.account, nil
}

func TestRaccoonBackgroundValidationIsolatesAccountFailures(t *testing.T) {
	repo := &raccoonVerificationRepo{accounts: map[int64]*Account{}}
	var queue []*Account
	for id := int64(1); id <= 5; id++ {
		a := raccoonTestAccount()
		a.ID = id
		a.Credentials[raccoonRestrictionKey] = "pending"
		repo.accounts[id] = a
		queue = append(queue, a)
	}
	up := &httpUpstreamSequenceRecorder{responses: []*http.Response{
		raccoonBalanceResponse(403, `{"error":{"code":200109}}`),
		raccoonBalanceResponse(429, `{}`),
		raccoonBalanceResponse(403, `{}`),
		raccoonBalanceResponse(401, `{}`),
		raccoonBalanceResponse(200, `{"code":0,"data":{"id":"fixture"}}`),
	}}
	svc := &TokenRefreshService{
		cfg:         &config.TokenRefreshConfig{ProviderConcurrency: 1, ProviderFailureThreshold: 1},
		accountRepo: repo, refreshAPI: NewOAuthRefreshAPI(repo, nil),
	}
	svc.registerRaccoon(&OpenAIGatewayService{accountRepo: repo, httpUpstream: up})
	state := &tokenRefreshProviderState{
		service: svc, registration: svc.registrations[0],
		poolGate: newTokenRefreshConcurrencyGate(1), rateGate: newTokenRefreshRateGate(0),
	}
	refreshed, skipped, failed := svc.processProviderAccounts(context.Background(), state, queue, time.Minute)
	require.Equal(t, 1, refreshed)
	require.Zero(t, skipped)
	require.Equal(t, 4, failed)
	require.False(t, state.isTripped())
	for _, a := range queue[:4] {
		require.True(t, raccoonRestrictionPending(a))
		require.True(t, a.Schedulable)
		require.Equal(t, StatusActive, a.Status)
	}
	require.True(t, queue[0].IsRateLimited())
	require.True(t, queue[1].IsRateLimited())
	require.True(t, queue[4].IsSchedulable())
	require.Len(t, up.reqs, len(queue))
}

func TestRaccoonValidationFailureCacheScopedToProxy(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials["raccoon_validation_pending"] = true
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	up := &httpUpstreamSequenceRecorder{responses: []*http.Response{
		raccoonBalanceResponse(403, `{}`),
		raccoonBalanceResponse(200, `{"code":0,"data":{"id":"fixture"}}`),
	}}
	svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: up}
	for range 2 {
		_, err := svc.getRaccoonAccessToken(context.Background(), a, "")
		require.True(t, raccoonStatusForbidden(err))
	}
	require.Len(t, up.reqs, 1)
	a.Proxy = &Proxy{ID: 38, Protocol: "http", Host: "127.0.0.1", Port: 8811}
	a.ProxyID = &a.Proxy.ID
	_, err := svc.getRaccoonAccessToken(context.Background(), a, "")
	require.NoError(t, err)
	require.Len(t, up.reqs, 2)
	require.False(t, raccoonValidationPending(a))
}

func TestRaccoonCancelledVerificationDoesNotRenewCooldown(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials[raccoonRestrictionKey] = "expired"
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	up := &httpUpstreamRecorder{resp: raccoonBalanceResponse(200, `{"code":0,"data":{"id":"fixture"}}`)}
	gateway := &OpenAIGatewayService{accountRepo: repo, httpUpstream: up}
	api := NewOAuthRefreshAPI(repo, nil)
	r := &RaccoonTokenRefresher{upstream: up, gateway: gateway}
	_, err := api.RefreshIfNeeded(context.Background(), a, &rateLimitedOAuthRefreshExecutor{
		OAuthRefreshExecutor: r,
		acquireRate:          func(context.Context) (func(), error) { return nil, errRefreshSkipped },
	}, time.Minute)
	require.ErrorIs(t, err, errRefreshSkipped)
	require.Empty(t, up.requests)
	require.Zero(t, repo.calls)
	require.False(t, a.IsRateLimited())
	_, err = api.RefreshIfNeeded(context.Background(), a, r, time.Minute)
	require.NoError(t, err)
	require.True(t, a.IsSchedulable())
}

func TestRaccoonVerificationDoesNotReuseAnotherPendingLogin(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials["raccoon_validation_pending"] = true
	repo := &raccoonCASRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	repo.before = func() {
		a.Credentials = shallowCopyMap(a.Credentials)
		a.Credentials["access_token"] = raccoonTestToken(true, 7200)
	}
	up := &httpUpstreamRecorder{resp: raccoonBalanceResponse(200, `{"code":0,"data":{"id":"fixture"}}`)}
	gateway := &OpenAIGatewayService{accountRepo: repo, httpUpstream: up}
	token, err := gateway.getRaccoonAccessToken(context.Background(), a, "")
	require.ErrorIs(t, err, raccoonoauth.ErrSessionChanged)
	require.Empty(t, token)
	require.True(t, raccoonValidationPending(a))
}
