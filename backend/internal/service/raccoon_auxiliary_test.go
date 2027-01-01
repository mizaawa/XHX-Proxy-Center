//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/stretchr/testify/require"
)

func TestRaccoonAuxiliaryThrottleAllowsInference(t *testing.T) {
	for _, operation := range []string{"balance", "bills", "catalog"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			a := raccoonTestAccount()
			repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			throttle := raccoonBalanceResponse(403, `{"error":{"code":"200001"}}`)
			throttle.Header.Set("Retry-After", "94")
			up := &httpUpstreamRecorder{responses: []*http.Response{throttle}}
			gateway := &OpenAIGatewayService{accountRepo: repo, httpUpstream: up, cfg: rawChatCompletionsTestConfig()}
			usage := &AccountUsageService{raccoonGateway: gateway}
			switch operation {
			case "catalog":
				tests := &AccountTestService{httpUpstream: up, openaiGatewayService: gateway, cfg: upstreamModelSyncTestConfig()}
				for range 2 {
					_, err := tests.SyncUpstreamModelCatalog(ctx, a)
					var syncErr *UpstreamModelSyncError
					require.ErrorAs(t, err, &syncErr)
					require.Equal(t, 429, syncErr.StatusCode)
				}
				require.Len(t, up.requests, 1)
			case "bills":
				up.responses = []*http.Response{raccoonBalanceResponse(200, raccoonBalanceFixture), throttle, raccoonBalanceResponse(200, raccoonBalanceFixture)}
				for range 2 {
					info := usage.fetchRaccoonPoints(ctx, a, a.GetCredential("access_token"))
					require.Equal(t, "rate_limited", info.ErrorCode)
					require.NotNil(t, info.RaccoonPoints)
					require.EqualValues(t, 6540, info.RaccoonPoints.AvailablePoints)
				}
				require.Len(t, up.requests, 3, "only the balance may be queried again")
			case "balance":
				throttle.StatusCode = 429
				for range 2 {
					info := usage.fetchRaccoonPoints(ctx, a, a.GetCredential("access_token"))
					require.Equal(t, "rate_limited", info.ErrorCode)
					require.False(t, info.NeedsReauth)
				}
				require.Len(t, up.requests, 1)
			}
			require.Zero(t, repo.calls+repo.transientCalls)
			require.True(t, a.IsSchedulable())
			require.Nil(t, a.RateLimitResetAt)
			up.resp = raccoonBalanceResponse(200, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
			body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}]}`)
			resp, _, err := gateway.sendCCUpstreamRequest(ctx, adaptiveProtocolTestContext("/v1/chat/completions", body), a, RaccoonChatURL, body, false, "", "", "")
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, 200, resp.StatusCode)
			require.Equal(t, RaccoonChatURL, up.lastReq.URL.String())
		})
	}
}

func TestRaccoonAuxiliaryCooldownScopeAndExpiry(t *testing.T) {
	settings := newMockSettingRepo()
	settings.data[SettingKeyRateLimit429CooldownSettings] = `{"enabled":true,"cooldown_seconds":83}`
	gateway := &OpenAIGatewayService{settingService: &SettingService{settingRepo: settings}}
	a := raccoonTestAccount()
	key := raccoonAuxiliaryScope(a, raccoonoauth.PointsBalanceURL)
	limits := &gateway.raccoonAuxiliary
	limits.record(context.Background(), gateway, a, key, nil)
	limits.record(context.Background(), gateway, a, key, http.Header{"Retry-After": {"3"}})
	now := time.Now()
	require.True(t, limits.active(key, now.Add(80*time.Second)))
	require.False(t, limits.active(key, now.Add(84*time.Second)))
	require.False(t, limits.active(raccoonAuxiliaryScope(a, raccoonoauth.PointsBillsURL), now))
	newLogin := snapshotOAuthRefreshAccount(a)
	newLogin.Credentials["access_token"] = "another"
	require.False(t, limits.active(raccoonAuxiliaryScope(newLogin, key.operation), now))
	proxy := int64(123)
	a.ProxyID = &proxy
	require.False(t, limits.active(raccoonAuxiliaryScope(a, key.operation), now))
}
