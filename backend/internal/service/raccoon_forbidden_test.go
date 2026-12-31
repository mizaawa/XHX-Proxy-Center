//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/stretchr/testify/require"
)

func (r *raccoonTaskAccountRepoStub) SetRaccoonOAuthForbiddenIfUnchanged(_ context.Context, id int64, credentials map[string]any, proxy *int64, message string) (bool, error) {
	for i := range r.accounts {
		account := &r.accounts[i]
		if account.ID != id || !account.IsRaccoon() || account.Type != AccountTypeOAuth {
			continue
		}
		if !reflect.DeepEqual(account.Credentials, credentials) || !reflect.DeepEqual(account.ProxyID, proxy) {
			return false, nil
		}
		if !account.Schedulable || (account.Status != StatusActive && account.Status != StatusError) {
			return false, nil
		}
		account.Status = StatusError
		account.ErrorMessage = message
		account.Schedulable = false
		return true, nil
	}
	return false, nil
}

func TestRaccoonUsage403DisablesScheduling(t *testing.T) {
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
			require.Equal(t, 1, repo.forbiddenCalls)
			require.Equal(t, StatusError, repo.account.Status)
			require.False(t, repo.account.Schedulable)
			require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
			require.False(t, repo.account.IsSchedulable())
			if mode == "balance" {
				require.Nil(t, info.RaccoonPoints)
			} else {
				require.NotNil(t, info.RaccoonPoints)
				require.EqualValues(t, 6540, info.RaccoonPoints.AvailablePoints)
				require.Nil(t, info.RaccoonPoints.UsedPoints)
				require.False(t, info.RaccoonPoints.UsageComplete)
			}
			requests := len(upstream.requests)
			again, err := svc.GetUsageForAccount(context.Background(), a, true)
			require.NoError(t, err)
			require.Equal(t, "forbidden", again.ErrorCode)
			require.Len(t, upstream.requests, requests, "a disabled account must not query upstream again")
			require.Equal(t, 1, repo.forbiddenCalls)
		})
	}
}

func TestRaccoon403DisablesSchedulingAcrossIngresses(t *testing.T) {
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
				require.Equal(t, 1, repo.forbiddenCalls)
				require.Equal(t, StatusError, repo.account.Status)
				require.False(t, repo.account.Schedulable)
				require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
				require.NotContains(t, repo.account.ErrorMessage, "private")
				require.Len(t, upstream.requests, 1)
			})
		}
	}
}

func TestRaccoonForbiddenCASOnlyDisablesExactGeneration(t *testing.T) {
	t.Run("new login", func(t *testing.T) {
		a := raccoonTestAccount()
		attempted := snapshotOAuthRefreshAccount(a)
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		repo.account.Credentials = map[string]any{"access_token": "new-login", "office_identity": "personal"}
		applied, err := disableRaccoonForbidden(context.Background(), repo, attempted, "test")
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, StatusActive, repo.account.Status)
		require.True(t, repo.account.Schedulable)
	})
	t.Run("new proxy", func(t *testing.T) {
		a := raccoonTestAccount()
		attempted := snapshotOAuthRefreshAccount(a)
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		id := int64(77)
		repo.account.ProxyID = &id
		applied, err := disableRaccoonForbidden(context.Background(), repo, attempted, "test")
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, StatusActive, repo.account.Status)
		require.True(t, repo.account.Schedulable)
	})
	t.Run("error account with scheduling re-enabled", func(t *testing.T) {
		a := raccoonTestAccount()
		a.Status = StatusError
		a.ErrorMessage = "previous error"
		a.Schedulable = true
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		applied, err := disableRaccoonForbidden(context.Background(), repo, snapshotOAuthRefreshAccount(a), "test")
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, StatusError, repo.account.Status)
		require.False(t, repo.account.Schedulable)
		require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
	})
	t.Run("cloudflare 1010 is not account permission denial", func(t *testing.T) {
		body := []byte(`{"cloudflare_error":true,"code":1010}`)
		require.False(t, raccoonForbiddenResponse(http.StatusForbidden, body))
		require.True(t, raccoonForbiddenResponse(http.StatusForbidden, []byte(`{"message":"denied"}`)))
		require.False(t, raccoonStatusForbidden(&raccoonoauth.StatusError{Status: http.StatusForbidden, ClientBlocked: true}))
		require.True(t, raccoonStatusForbidden(&raccoonoauth.StatusError{Status: http.StatusForbidden}))
	})
}

func TestRaccoonImage403DisablesSchedulingBeforeBusinessError(t *testing.T) {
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
			require.Equal(t, 1, repo.forbiddenCalls)
			require.Equal(t, StatusError, repo.account.Status)
			require.False(t, repo.account.Schedulable)
			require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
			require.NotContains(t, repo.account.ErrorMessage, "private")
			require.Len(t, upstream.requests, 1)
		})
	}
}

func TestRaccoonModelCatalog403DisablesScheduling(t *testing.T) {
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
	require.Equal(t, 1, repo.forbiddenCalls)
	require.Equal(t, StatusError, repo.account.Status)
	require.False(t, repo.account.Schedulable)
	require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
	_, err = svc.SyncUpstreamModelCatalog(context.Background(), a)
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
}

func TestRaccoonAdminTest403DisablesScheduling(t *testing.T) {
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
	require.Equal(t, 1, repo.forbiddenCalls)
	require.Equal(t, StatusError, repo.account.Status)
	require.False(t, repo.account.Schedulable)
	require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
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

func TestRaccoonCheckin403DisablesScheduling(t *testing.T) {
	upstream := &raccoonCheckinMockUpstream{chatStatus: http.StatusForbidden, chatBody: `{"message":"private-upstream-detail"}`}
	accountRepo := &raccoonTaskAccountRepoStub{accounts: []Account{newTestRaccoonAccount(1, "acc-one")}}
	gateway := &OpenAIGatewayService{httpUpstream: upstream, accountRepo: accountRepo}
	svc := NewRaccoonTaskService(accountRepo, newRaccoonTaskRepoStub(), newRaccoonSettingRepoStub(), gateway, upstream)
	svc.now = func() time.Time { return time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC) }
	account := &accountRepo.accounts[0]
	status, message, _, _ := svc.processAccount(context.Background(), account, "2026-12-20")
	require.Equal(t, RaccoonTaskItemStatusFailed, status)
	require.Contains(t, message, "403")
	require.Contains(t, message, "已关闭账号调度")
	require.NotContains(t, message, "private")
	require.Equal(t, StatusError, accountRepo.accounts[0].Status)
	require.False(t, accountRepo.accounts[0].Schedulable)
	require.Equal(t, RaccoonForbiddenMessage, accountRepo.accounts[0].ErrorMessage)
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
	require.GreaterOrEqual(t, repo.forbiddenCalls, 1)
	require.Equal(t, StatusError, repo.account.Status)
	require.False(t, repo.account.Schedulable)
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
	require.GreaterOrEqual(t, repo.forbiddenCalls, 1)
	require.Equal(t, StatusError, repo.account.Status)
	require.False(t, repo.account.Schedulable)
}

func TestRaccoonRefresh403DisablesScheduling(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials["raccoon_validation_pending"] = true
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{resp: raccoonBalanceResponse(http.StatusForbidden, `{"message":"private-upstream-detail"}`)}
	gateway := &OpenAIGatewayService{httpUpstream: upstream, accountRepo: repo}
	_, err := gateway.getRaccoonAccessToken(context.Background(), a, "")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	require.GreaterOrEqual(t, repo.forbiddenCalls, 1)
	require.Equal(t, StatusError, repo.account.Status)
	require.False(t, repo.account.Schedulable)
	require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
	require.Len(t, upstream.requests, 1)
	_, err = gateway.getRaccoonAccessToken(context.Background(), a, "")
	require.Error(t, err)
	require.Len(t, upstream.requests, 1)
}

func TestRateLimitHandleRaccoon403UsesSafeCAS(t *testing.T) {
	t.Run("forbidden", func(t *testing.T) {
		a := raccoonTestAccount()
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		svc := &RateLimitService{accountRepo: repo}
		disabled := svc.HandleUpstreamError(context.Background(), a, http.StatusForbidden, make(http.Header), []byte(`{"message":"private-upstream-detail"}`))
		require.True(t, disabled)
		require.Equal(t, 1, repo.forbiddenCalls)
		require.Equal(t, StatusError, repo.account.Status)
		require.False(t, repo.account.Schedulable)
		require.Equal(t, RaccoonForbiddenMessage, repo.account.ErrorMessage)
		require.NotContains(t, repo.account.ErrorMessage, "private")
	})
	t.Run("cloudflare 1010", func(t *testing.T) {
		a := raccoonTestAccount()
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		svc := &RateLimitService{accountRepo: repo}
		disabled := svc.HandleUpstreamError(context.Background(), a, http.StatusForbidden, make(http.Header), []byte(`{"cloudflare_error":true,"code":1010}`))
		require.False(t, disabled)
		require.Zero(t, repo.forbiddenCalls)
		require.Equal(t, StatusActive, repo.account.Status)
		require.True(t, repo.account.Schedulable)
	})
}
