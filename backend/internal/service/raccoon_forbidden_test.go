//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/stretchr/testify/require"
)

func TestRaccoonUsage403KeepsAccountActive(t *testing.T) {
	for _, mode := range []string{"balance", "bills"} {
		t.Run(mode, func(t *testing.T) {
			a := raccoonTestAccount()
			repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			responses := []*http.Response{raccoonBalanceResponse(403, `{"message":"private-balance-detail"}`)}
			if mode == "bills" {
				responses = []*http.Response{
					raccoonBalanceResponse(200, raccoonBalanceFixture),
					raccoonBalanceResponse(403, `{"error":{"code":"forbidden","message":"private-bills-detail"}}`),
				}
			}
			upstream := &httpUpstreamRecorder{responses: responses}
			svc := &AccountUsageService{
				accountRepo: repo, cache: NewUsageCache(),
				raccoonGateway: &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream},
			}
			info, err := svc.GetUsageForAccount(context.Background(), a, true)
			require.NoError(t, err)
			require.Equal(t, "forbidden", info.ErrorCode)
			require.NotContains(t, info.Error, "private")
			require.Equal(t, StatusActive, repo.account.Status)
			require.True(t, repo.account.Schedulable)
			require.Empty(t, repo.account.ErrorMessage)
			require.True(t, repo.account.IsSchedulable())
			if mode == "balance" {
				require.Nil(t, info.RaccoonPoints)
			} else {
				require.NotNil(t, info.RaccoonPoints)
				require.EqualValues(t, 6540, info.RaccoonPoints.AvailablePoints)
				require.Nil(t, info.RaccoonPoints.UsedPoints)
				require.False(t, info.RaccoonPoints.UsageComplete)
			}

		})
	}
}

func TestRaccoon403KeepsAccountActiveAcrossIngresses(t *testing.T) {
	for _, ingress := range routingMatrixIngresses() {
		for _, stream := range []bool{false, true} {
			name := ingress.name + "/json"
			if stream {
				name += "-stream"
			}
			t.Run(name, func(t *testing.T) {
				a := raccoonTestAccount()
				repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
				upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(403, `{"error":{"code":"forbidden","message":"private-upstream-detail"}}`)}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: upstream}
				body := routingMatrixCase{ingress: ingress, model: RaccoonDefaultModel}.body()
				if stream {
					body = []byte(strings.Replace(string(body), `"stream":false`, `"stream":true`, 1))
				}
				err := ingress.forward(svc, adaptiveProtocolTestContext(ingress.path, body), snapshotOAuthRefreshAccount(a), body)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.False(t, failure.RetryableOnSameAccount)
				require.True(t, failure.ShouldRetryNextAccount())
				require.Equal(t, StatusActive, repo.account.Status)
				require.True(t, repo.account.Schedulable)
				require.Empty(t, repo.account.ErrorMessage)
				require.NotContains(t, repo.account.ErrorMessage, "private")
				require.Len(t, upstream.requests, 1)
			})
		}
	}
}

func TestRaccoonForbiddenClassification(t *testing.T) {
	t.Run("cloudflare 1010 is not account permission denial", func(t *testing.T) {
		body := []byte(`{"cloudflare_error":true,"code":1010}`)
		require.False(t, raccoonForbiddenResponse(http.StatusForbidden, body))
		require.True(t, raccoonForbiddenResponse(http.StatusForbidden, []byte(`{"message":"denied"}`)))
		require.False(t, raccoonStatusForbidden(&raccoonoauth.StatusError{Status: http.StatusForbidden, ClientBlocked: true}))
		require.True(t, raccoonStatusForbidden(&raccoonoauth.StatusError{Status: http.StatusForbidden}))
	})
}

func TestRaccoonImage403KeepsAccountActive(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"forbidden","message":"private-upstream-detail"}}`,
		`{"code":403,"message":"private-upstream-detail"}`,
		`{"error":{"code":"100016","message":"private-upstream-detail"}}`,
	} {
		t.Run(body, func(t *testing.T) {
			a := raccoonTestAccount()
			repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(http.StatusForbidden, body)}
			svc := newRaccoonImagesTestService(upstream)
			svc.accountRepo = repo
			reqBody := []byte(`{"prompt":"draw"}`)
			c, _ := raccoonImagesTestContext(t, "/v1/images/generations", "application/json", reqBody)
			parsed, err := svc.ParseOpenAIImagesRequest(c, reqBody)
			require.NoError(t, err)
			_, err = svc.ForwardImages(context.Background(), c, snapshotOAuthRefreshAccount(a), reqBody, parsed, "")
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, http.StatusForbidden, failure.StatusCode)
			require.False(t, failure.RetryableOnSameAccount)
			require.Equal(t, StatusActive, repo.account.Status)
			require.True(t, repo.account.Schedulable)
			require.Empty(t, repo.account.ErrorMessage)
			require.NotContains(t, repo.account.ErrorMessage, "private")
			require.Len(t, upstream.requests, 1)
		})
	}
}

func TestRaccoonModelCatalog403KeepsAccountActive(t *testing.T) {
	a := raccoonTestAccount()
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(http.StatusForbidden, `{"message":"private-upstream-detail"}`)}
	svc := &AccountTestService{
		httpUpstream:         upstream,
		openaiGatewayService: &OpenAIGatewayService{httpUpstream: upstream, accountRepo: repo},
		cfg:                  upstreamModelSyncTestConfig(),
	}
	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), a)
	require.Error(t, err)
	require.Nil(t, catalog)
	var syncErr *UpstreamModelSyncError
	require.ErrorAs(t, err, &syncErr)
	require.Equal(t, http.StatusForbidden, syncErr.StatusCode)
	require.NotContains(t, syncErr.SafeMessage(), "private")
	require.Equal(t, StatusActive, repo.account.Status)
	require.True(t, repo.account.Schedulable)
	require.Empty(t, repo.account.ErrorMessage)

}

func TestRaccoonAdminTest403KeepsAccountActive(t *testing.T) {
	a := raccoonTestAccount()
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(http.StatusForbidden, `{"message":"private-upstream-detail"}`)}
	svc := &AccountTestService{
		httpUpstream:         upstream,
		openaiGatewayService: &OpenAIGatewayService{httpUpstream: upstream, accountRepo: repo},
	}
	c := adaptiveProtocolTestContext("/admin/test", []byte(`{}`))
	err := svc.testRaccoonAccountConnection(c, a, RaccoonDefaultModel, "OK")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	require.Len(t, upstream.requests, 1)
	require.Equal(t, StatusActive, repo.account.Status)
	require.True(t, repo.account.Schedulable)
	require.Empty(t, repo.account.ErrorMessage)
}

func TestRaccoonCheckinClient403MapsToForbiddenSentinel(t *testing.T) {
	upstream := raccoonUpstreamFunc(func(*http.Request, string, int64, int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"message":"private-upstream-detail"}`))}, nil
	})
	client := newRaccoonCheckinClient(upstream, raccoonTestAccount())
	ctx := context.Background()
	_, err := client.calendarTodayStatus(ctx, "token", "2026-12-20")
	require.ErrorIs(t, err, errRaccoonUpstreamForbidden)
	_, err = client.consentRequest(ctx, "token", false)
	require.ErrorIs(t, err, errRaccoonUpstreamForbidden)
	_, err = client.localTurn(ctx, "token", "", "session", "turn")
	require.ErrorIs(t, err, errRaccoonUpstreamForbidden)
	err = client.submitCheckinTurn(ctx, "token", &raccoonActivityCase{Prompt: "p", Name: "n"}, "session", "turn")
	require.ErrorIs(t, err, errRaccoonUpstreamForbidden)
	require.NotContains(t, err.Error(), "private")
}

func TestRaccoonCheckin403KeepsAccountActive(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{chatStatus: http.StatusForbidden, chatBody: `{"message":"private-upstream-detail"}`}
	accountRepo := &raccoonTaskAccountRepoStub{accounts: []Account{newTestRaccoonAccount(1, "acc-one")}}
	gateway := &OpenAIGatewayService{httpUpstream: upstream, accountRepo: accountRepo}
	svc := NewRaccoonTaskService(accountRepo, newRaccoonTaskRepoStub(), newRaccoonSettingRepoStub(), gateway, upstream)
	svc.now = func() time.Time { return time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC) }
	account := &accountRepo.accounts[0]
	status, message, _, _ := svc.processAccount(context.Background(), account, "2026-12-20")
	require.Equal(t, RaccoonTaskItemStatusFailed, status)
	require.Contains(t, message, "403")
	require.NotContains(t, message, "已关闭账号调度")
	require.NotContains(t, message, "private")
	require.Equal(t, StatusActive, accountRepo.accounts[0].Status)
	require.True(t, accountRepo.accounts[0].Schedulable)
	require.Empty(t, accountRepo.accounts[0].ErrorMessage)
}

func TestRaccoonCheckinClientCloudflare1010IsNotForbidden(t *testing.T) {
	upstream := raccoonUpstreamFunc(func(*http.Request, string, int64, int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"cloudflare_error":true,"code":1010}`))}, nil
	})
	client := newRaccoonCheckinClient(upstream, raccoonTestAccount())
	ctx := context.Background()
	_, err := client.calendarTodayStatus(ctx, "token", "2026-12-20")
	require.Error(t, err)
	require.NotErrorIs(t, err, errRaccoonUpstreamForbidden)
	_, err = client.consentRequest(ctx, "token", false)
	require.Error(t, err)
	require.NotErrorIs(t, err, errRaccoonUpstreamForbidden)
	_, err = client.localTurn(ctx, "token", "", "session", "turn")
	require.Error(t, err)
	require.NotErrorIs(t, err, errRaccoonUpstreamForbidden)
	err = client.submitCheckinTurn(ctx, "token", &raccoonActivityCase{Prompt: "p", Name: "n"}, "session", "turn")
	require.Error(t, err)
	require.NotErrorIs(t, err, errRaccoonUpstreamForbidden)
}

func TestRaccoonCheckinCredentialRefresh403ReturnsForbidden(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials["raccoon_validation_pending"] = true
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(http.StatusForbidden, `{"message":"private-upstream-detail"}`)}
	gateway := &OpenAIGatewayService{httpUpstream: upstream, accountRepo: repo}
	svc := &RaccoonTaskService{gateway: gateway}
	_, _, err := svc.credentialForCheckin(context.Background(), a)
	require.Error(t, err)
	require.True(t, raccoonStatusForbidden(err))
	require.NotContains(t, err.Error(), "private")
	require.Equal(t, StatusActive, repo.account.Status)
	require.True(t, repo.account.Schedulable)
}

func TestRaccoonAdminTestDispatch403UsesSafeMessage(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials["raccoon_validation_pending"] = true
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(http.StatusForbidden, `{"message":"private-upstream-detail"}`)}
	svc := &AccountTestService{
		httpUpstream:         upstream,
		openaiGatewayService: &OpenAIGatewayService{httpUpstream: upstream, accountRepo: repo},
	}
	c := adaptiveProtocolTestContext("/admin/test", []byte(`{}`))
	err := svc.testRaccoonAccountConnection(c, a, RaccoonDefaultModel, "OK")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	require.NotContains(t, err.Error(), "persist Raccoon forbidden state")
	require.Equal(t, StatusActive, repo.account.Status)
	require.True(t, repo.account.Schedulable)
}

func TestRaccoonRefresh403KeepsAccountActive(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials["raccoon_validation_pending"] = true
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(http.StatusForbidden, `{"message":"private-upstream-detail"}`)}
	gateway := &OpenAIGatewayService{httpUpstream: upstream, accountRepo: repo}
	_, err := gateway.getRaccoonAccessToken(context.Background(), a, "")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	require.Equal(t, StatusActive, repo.account.Status)
	require.True(t, repo.account.Schedulable)
	require.Empty(t, repo.account.ErrorMessage)
	require.Len(t, upstream.requests, 1)
	_, err = gateway.getRaccoonAccessToken(context.Background(), a, "")
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
}

func TestRateLimitHandleRaccoon403KeepsAccountActive(t *testing.T) {
	t.Run("forbidden", func(t *testing.T) {
		a := raccoonTestAccount()
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		svc := &RateLimitService{accountRepo: repo}
		disabled := svc.HandleUpstreamError(context.Background(), a, http.StatusForbidden, make(http.Header), []byte(`{"message":"private-upstream-detail"}`))
		require.False(t, disabled)
		require.Equal(t, StatusActive, repo.account.Status)
		require.True(t, repo.account.Schedulable)
		require.Empty(t, repo.account.ErrorMessage)
		require.NotContains(t, repo.account.ErrorMessage, "private")
	})
	t.Run("cloudflare 1010", func(t *testing.T) {
		a := raccoonTestAccount()
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		svc := &RateLimitService{accountRepo: repo}
		disabled := svc.HandleUpstreamError(context.Background(), a, http.StatusForbidden, make(http.Header), []byte(`{"cloudflare_error":true,"code":1010}`))
		require.False(t, disabled)
		require.Equal(t, StatusActive, repo.account.Status)
		require.True(t, repo.account.Schedulable)
	})
}

func TestRaccoon403CooldownAcrossIngresses(t *testing.T) {
	for _, ingress := range routingMatrixIngresses() {
		for _, tc := range []struct {
			name, body string
			verify     bool
		}{
			{"restricted", `{"code":"200109"}`, true},
			{"transient", `{"error":{"type":"rate_limit_error","code":200001}}`, false},
			{"retry-after", `{"message":"private"}`, false},
		} {
			t.Run(ingress.name+"/"+tc.name, func(t *testing.T) {
				a := raccoonTestAccount()
				repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
				resp := raccoonBalanceResponse(403, tc.body)
				resp.Header.Set("Retry-After", "91")
				up := &httpUpstreamRecorder{resp: resp}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: up}
				body := routingMatrixCase{ingress: ingress, model: RaccoonDefaultModel}.body()
				selected := snapshotOAuthRefreshAccount(a)
				err := ingress.forward(svc, adaptiveProtocolTestContext(ingress.path, body), selected, body)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, 429, failure.StatusCode)
				require.False(t, failure.RetryableOnSameAccount)
				if tc.verify {
					require.False(t, failure.ShouldRetryNextAccount())
				}
				require.Equal(t, 1, repo.calls+repo.transientCalls)
				require.Equal(t, tc.verify, raccoonRestrictionPending(a))
				require.True(t, a.Schedulable)
				require.True(t, a.IsActive())
				require.Empty(t, a.ErrorMessage)
				require.False(t, a.IsSchedulable())
				require.WithinDuration(t, time.Now().Add(91*time.Second), *a.RateLimitResetAt, 2*time.Second)
				_, _, err = svc.raccoonDispatchCredential(context.Background(), selected, "")
				require.Error(t, err)
				require.Len(t, up.requests, 1)
				past := time.Now().Add(-time.Second)
				a.RateLimitResetAt = &past
				require.Equal(t, !tc.verify, a.IsSchedulable())
			})
		}
	}
}

func TestRaccoonTransient403RespectsGatewaySettings(t *testing.T) {
	for _, tc := range []struct {
		name, policy, header string
		wait                 time.Duration
	}{
		{"configured", `{"enabled":true,"cooldown_seconds":73}`, "", 73 * time.Second},
		{"no fallback", `{"enabled":false}`, "", 0},
		{"server delay", `{"enabled":false}`, "52", 52 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := raccoonTestAccount()
			repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			settings := newMockSettingRepo()
			settings.data[SettingKeyRateLimit429CooldownSettings] = tc.policy
			limits := &RateLimitService{accountRepo: repo, settingService: &SettingService{settingRepo: settings}}
			changed := limits.HandleUpstreamError(context.Background(), a, 403, http.Header{"Retry-After": {tc.header}}, []byte(`{"error":{"type":"rate_limit_error"}}`))
			require.Equal(t, tc.wait > 0, changed)
			require.True(t, a.Schedulable)
			require.False(t, raccoonRestrictionPending(a))
			if tc.wait > 0 {
				require.WithinDuration(t, time.Now().Add(tc.wait), *a.RateLimitResetAt, time.Second)
			} else {
				require.Nil(t, a.RateLimitResetAt)
			}
		})
	}
}

func TestRaccoonOAuth403Cooldown(t *testing.T) {
	for _, tc := range []struct {
		body   string
		target error
	}{
		{`{"error":{"code":"200109"}}`, raccoonoauth.ErrAccountRestricted},
		{`{"error":{"code":"rate_limit_exceeded"}}`, raccoonoauth.ErrRateLimited},
	} {
		a := raccoonTestAccount()
		a.Credentials["raccoon_validation_pending"] = true
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		resp := raccoonBalanceResponse(403, tc.body)
		resp.Header.Set("Retry-After", "87")
		up := &httpUpstreamRecorder{resp: resp}
		gateway := &OpenAIGatewayService{accountRepo: repo, httpUpstream: up}
		_, err := gateway.getRaccoonAccessToken(context.Background(), a, "")
		require.ErrorIs(t, err, tc.target)
		require.False(t, raccoonStatusForbidden(err))
		require.True(t, a.IsActive())
		require.True(t, a.Schedulable)
		require.WithinDuration(t, time.Now().Add(87*time.Second), *a.RateLimitResetAt, 2*time.Second)
		require.Equal(t, 1, repo.calls+repo.transientCalls)
	}
}

func TestRaccoonRefreshDenialSupersedesOriginal401(t *testing.T) {
	for _, tc := range []struct {
		name, body     string
		status, writes int
	}{
		{"transient", `{"error":{"type":"rate_limit_error"}}`, 429, 1},
		{"restricted", `{"code":200109}`, 429, 1},
		{"endpoint denial", `{"message":"private"}`, 403, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := raccoonTestAccount()
			a.Credentials = map[string]any{"access_token": raccoonTestToken(false, 3600), "refresh_token": "first-grant"}
			repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			up := &httpUpstreamSequenceRecorder{responses: []*http.Response{raccoonBalanceResponse(401, `{}`), raccoonBalanceResponse(403, tc.body)}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: up}
			body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}]}`)
			c := adaptiveProtocolTestContext("/v1/chat/completions", body)
			resp, _, err := svc.sendCCUpstreamRequest(context.Background(), c, snapshotOAuthRefreshAccount(a), RaccoonChatURL, body, false, "", "", "")
			require.Nil(t, resp)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.status, failure.StatusCode)
			require.False(t, failure.RetryableOnSameAccount)
			require.Equal(t, tc.name != "restricted", failure.ShouldRetryNextAccount())
			require.Equal(t, tc.writes, repo.calls+repo.transientCalls)
			require.True(t, a.IsActive())
			require.True(t, a.Schedulable)
			require.Len(t, up.reqs, 2)
		})
	}
}
