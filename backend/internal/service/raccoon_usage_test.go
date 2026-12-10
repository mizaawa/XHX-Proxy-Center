//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/stretchr/testify/require"
)

const raccoonBalanceFixture = `{"code":0,"biz_code":"OK","data":{"available_points":6540,"daily_points":540,"monthly_points":0,"reward_points":6000,"topup_points":0,"total_chargeable_points":6540}}`

const raccoonBillsFixture = `{"code":0,"data":{"items":[{"group_id":"debit-one","points":-60,"bill_count":10},{"group_id":"grant-one","points":300}],"has_more":false}}`

func raccoonBalanceResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
func TestRaccoonUsageDispatchCacheAndForce(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials["base_url"] = "https://foreign.invalid"
	a.Credentials["office_identity"] = "fixture-org"
	u := &httpUpstreamRecorder{responses: []*http.Response{
		raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture),
		raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture),
		raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture),
	}}
	s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
	info, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Empty(t, info.Error)
	require.EqualValues(t, 6540, info.RaccoonPoints.AvailablePoints)
	require.EqualValues(t, 60, *info.RaccoonPoints.UsedPoints)
	require.True(t, info.RaccoonPoints.UsageComplete)
	require.Equal(t, "100", u.requests[1].URL.Query().Get("paging.limit"))
	require.Nil(t, info.FiveHour)
	require.NotNil(t, info.UpdatedAt)
	require.Equal(t, http.MethodGet, u.requests[0].Method)
	require.Equal(t, raccoonoauth.PointsBalanceURL, u.requests[0].URL.String())
	require.Equal(t, "fixture-org", u.requests[0].Header.Get("X-Org-Code"))
	require.Equal(t, "Bearer "+a.GetCredential("access_token"), u.requests[0].Header.Get("Authorization"))
	require.Empty(t, u.requests[0].Header.Get("Cookie"))
	require.True(t, HTTPUpstreamRedirectsDisabled(u.requests[0].Context()))
	_, err = s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Len(t, u.requests, 2)
	_, err = s.GetUsageForAccount(context.Background(), a, true)
	require.NoError(t, err)
	require.Len(t, u.requests, 4)
	a.Credentials["office_identity"] = "other-org"
	_, err = s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Len(t, u.requests, 6)
	raw, err := json.Marshal(info)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "Bearer")
	require.NotContains(t, string(raw), "fixture-org")
}
func TestRaccoonUsageErrorsDoNotRetryOrLeak(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{302, "private-response", "upstream_error"}, {401, "private-response", "unauthenticated"},
		{403, "private-response", "forbidden"}, {429, "private-response", "rate_limited"},
		{500, "private-response", "upstream_error"}, {200, "private-response", "invalid_response"},
		{200, strings.Repeat("x", 65537), "invalid_response"}, {200, `{"code":1,"message":"private-response"}`, "invalid_response"},
	} {
		t.Run(tc.code+http.StatusText(tc.status), func(t *testing.T) {
			u := &httpUpstreamRecorder{resp: raccoonBalanceResponse(tc.status, tc.body)}
			s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
			a := raccoonTestAccount()
			for range 2 {
				info, err := s.GetUsageForAccount(context.Background(), a, true)
				require.NoError(t, err)
				require.Equal(t, tc.code, info.ErrorCode)
				require.Nil(t, info.RaccoonPoints)
				require.NotContains(t, info.Error, "private-response")
			}
			require.Len(t, u.requests, 1)
		})
	}
}
func TestRaccoonUsageRestrictionQuarantines(t *testing.T) {
	a := raccoonTestAccount()
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	u := &httpUpstreamRecorder{resp: raccoonBalanceResponse(429, `{"error":{"code":200109,"message":"private-response"}}`)}
	s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{accountRepo: repo, httpUpstream: u}}
	info, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, "account_restricted", info.ErrorCode)
	require.Equal(t, 1, repo.calls)
	require.False(t, a.Schedulable)
	_, err = s.GetUsageForAccount(context.Background(), a, true)
	require.NoError(t, err)
	require.Len(t, u.requests, 1)
}
func TestRaccoonUsageInvalidSelectionNoNetwork(t *testing.T) {
	for _, mode := range []string{"apikey", "preview", "paused", "identity", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			a := raccoonTestAccount()
			u := &httpUpstreamRecorder{}
			switch mode {
			case "apikey":
				a.Type = AccountTypeAPIKey
			case "preview":
				a.ID = 0
			case "paused":
				a.Schedulable = false
			case "identity":
				a.Credentials["office_identity"] = "bad\nidentity"
			case "proxy":
				id := int64(42)
				a.ProxyID = &id
			}
			s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
			info, err := s.GetUsageForAccount(context.Background(), a)
			require.True(t, err != nil || (info != nil && info.Error != ""))
			require.Empty(t, u.requests)
		})
	}
}

func TestRaccoonUsageBatchIncludesNativeBalance(t *testing.T) {
	a := raccoonTestAccount()
	repo := &stubOpenAIAccountRepo{accounts: []Account{*a}}
	u := &httpUpstreamRecorder{responses: []*http.Response{raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture)}}
	s := &AccountUsageService{accountRepo: repo, cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
	usage, failures, err := s.GetUsageBatch(context.Background(), []int64{a.ID, a.ID}, false)
	require.NoError(t, err)
	require.Empty(t, failures)
	require.Len(t, usage, 1)
	require.EqualValues(t, 6540, usage[a.ID].RaccoonPoints.AvailablePoints)
	require.Len(t, u.requests, 2)
}

func TestRaccoonUsageBillsPaginationAndDeduplication(t *testing.T) {
	a := raccoonTestAccount()
	u := &httpUpstreamRecorder{responses: []*http.Response{
		raccoonBalanceResponse(200, raccoonBalanceFixture),
		raccoonBalanceResponse(200, `{"code":0,"data":{"items":[{"group_id":"one","points":-40},{"group_id":"grant","points":300}],"has_more":true,"next_cursor":"page2"}}`),
		raccoonBalanceResponse(200, `{"code":0,"data":{"items":[{"group_id":"one","points":-40},{"group_id":"two","points":-20}],"has_more":false}}`),
	}}
	s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
	info, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Empty(t, info.Error)
	require.True(t, info.RaccoonPoints.UsageComplete)
	require.EqualValues(t, 60, *info.RaccoonPoints.UsedPoints)
	require.Equal(t, "page2", u.requests[2].URL.Query().Get("cursor"))
}
func TestRaccoonUsageIncompleteBillsNeverBecomeZeroPercent(t *testing.T) {
	for _, body := range []string{`{}`, `{"code":0,"data":{"items":[],"has_more":true,"next_cursor":"repeat"}}`} {
		u := &httpUpstreamRecorder{responses: []*http.Response{raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, body)}}
		s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
		info, err := s.GetUsageForAccount(context.Background(), raccoonTestAccount())
		require.NoError(t, err)
		require.EqualValues(t, 6540, info.RaccoonPoints.AvailablePoints)
		require.Nil(t, info.RaccoonPoints.UsedPoints)
		require.False(t, info.RaccoonPoints.UsageComplete)
	}
}
