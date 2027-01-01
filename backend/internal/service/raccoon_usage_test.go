//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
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
	require.Equal(t, "20", u.requests[1].URL.Query().Get("paging.limit"))
	require.Equal(t, "paging.limit=20&type=all", u.requests[1].URL.RawQuery)
	require.Nil(t, info.FiveHour)
	require.NotNil(t, info.UpdatedAt)
	require.Equal(t, http.MethodGet, u.requests[0].Method)
	require.Equal(t, raccoonoauth.PointsBalanceURL, u.requests[0].URL.String())
	require.Equal(t, "fixture-org", u.requests[0].Header.Get("X-Org-Code"))
	require.Equal(t, "Bearer "+a.GetCredential("access_token"), u.requests[0].Header.Get("Authorization"))
	require.Empty(t, u.requests[0].Header.Get("Cookie"))
	require.True(t, HTTPUpstreamRedirectsDisabled(u.requests[0].Context()))
	for _, req := range u.requests[:2] {
		require.Equal(t, "application/json", req.Header.Get("Content-Type"))
		require.Equal(t, "*/*", req.Header.Get("Accept"))
		require.Equal(t, "raccoon-work", req.Header.Get("X-Client-Name"))
		require.Equal(t, "desktop-"+raccoonDesktopOS(), req.Header.Get("X-Client-Platform"))
		require.Equal(t, "1.3.9", req.Header.Get("X-Client-Version"))
		require.Equal(t, "background", req.Header.Get("X-Client-Page"))
		require.Equal(t, "zh", req.Header.Get("X-Raccoon-Language"))
		require.Empty(t, req.Header.Get("X-Client-Device-ID"))
	}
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
func TestRaccoonUsageRestrictionCoolsAccount(t *testing.T) {
	a := raccoonTestAccount()
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	u := &httpUpstreamRecorder{resp: raccoonBalanceResponse(429, `{"error":{"code":200109,"message":"private-response"}}`)}
	s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{accountRepo: repo, httpUpstream: u}}
	info, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, "account_restricted", info.ErrorCode)
	require.Equal(t, 1, repo.calls)
	require.True(t, a.Schedulable)
	require.True(t, a.IsRateLimited())
	require.False(t, a.IsSchedulable())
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
	require.Equal(t, "paging.limit=20&type=all&cursor=page2", u.requests[2].URL.RawQuery)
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

type raccoonTokenUsageRepo struct {
	UsageLogRepository
	stats        *usagestats.UsageStats
	err          error
	ids          []int64
	starts, ends []time.Time
	bounded      bool
}

func (r *raccoonTokenUsageRepo) GetAccountStatsAggregated(ctx context.Context, id int64, start, end time.Time) (*usagestats.UsageStats, error) {
	r.ids = append(r.ids, id)
	r.starts = append(r.starts, start)
	r.ends = append(r.ends, end)
	deadline, ok := ctx.Deadline()
	r.bounded = ok && time.Until(deadline) <= 5*time.Second
	return r.stats, r.err
}

func TestRaccoonUsageLastSuccessAndIndependentTokenFallback(t *testing.T) {
	a := raccoonTestAccount()
	repo := &raccoonTokenUsageRepo{stats: &usagestats.UsageStats{TotalOutputTokens: 1234567, TotalCacheReadTokens: 160000, TotalCacheCreationTokens: 40000}}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture), raccoonBalanceResponse(429, "private"), raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, "invalid bills"), raccoonBalanceResponse(503, "private")}}
	s := &AccountUsageService{cache: NewUsageCache(), usageLogRepo: repo, raccoonGateway: &OpenAIGatewayService{httpUpstream: upstream}}
	get := func(force bool) *UsageInfo {
		info, err := s.GetUsageForAccount(context.Background(), a, force)
		require.NoError(t, err)
		return info
	}
	age := func() {
		item, _ := s.cache.raccoonCache.Load(a.ID)
		entry := *item.(*raccoonUsageCacheEntry)
		entry.at = time.Now().Add(-6 * time.Minute)
		s.cache.raccoonCache.Store(a.ID, &entry)
		// Advance the independent endpoint backoff along with the usage cache.
		limits := &s.raccoonGateway.raccoonAuxiliary
		limits.mu.Lock()
		for key, until := range limits.until {
			limits.until[key] = until.Add(-6 * time.Minute)
		}
		limits.mu.Unlock()
	}
	first := get(false)
	require.EqualValues(t, 1234567, first.RaccoonTokenUsage.OutputTokens)
	require.True(t, repo.starts[0].IsZero())
	require.True(t, repo.bounded)
	age()
	stale := get(false)
	require.True(t, stale.RaccoonStale)
	require.Equal(t, first.UpdatedAt, stale.UpdatedAt)
	require.Len(t, upstream.requests, 2)
	require.Len(t, repo.ids, 1)
	repo.stats.TotalOutputTokens = 2000000
	limited := get(true)
	require.Equal(t, "rate_limited", limited.ErrorCode)
	require.True(t, limited.RaccoonStale)
	require.Equal(t, first.RaccoonPoints, limited.RaccoonPoints)
	require.EqualValues(t, 2000000, limited.RaccoonTokenUsage.OutputTokens)
	require.EqualValues(t, 1234567, first.RaccoonTokenUsage.OutputTokens)
	_ = get(true)
	require.Len(t, upstream.requests, 3)
	age()
	repo.err = errors.New("private database failure")
	partial := get(true)
	require.True(t, partial.RaccoonStale)
	require.True(t, partial.UpdatedAt.After(*first.UpdatedAt))
	require.Equal(t, first.RaccoonPoints.AvailablePoints, partial.RaccoonPoints.AvailablePoints)
	require.Nil(t, partial.RaccoonPoints.UsedPoints)
	require.False(t, partial.RaccoonPointsCached)
	require.Equal(t, limited.RaccoonTokenUsage, partial.RaccoonTokenUsage)
	a.Credentials["office_identity"] = "another"
	newIdentity := get(false)
	require.Nil(t, newIdentity.RaccoonPoints)
	require.Nil(t, newIdentity.RaccoonTokenUsage)
}

func TestRaccoonTokenTotalsAreAccountScopedAndKeepZero(t *testing.T) {
	a := raccoonTestAccount()
	b := *a
	b.ID++
	repo := &raccoonTokenUsageRepo{stats: &usagestats.UsageStats{}}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{raccoonBalanceResponse(503, "private upstream failure"), raccoonBalanceResponse(503, "private upstream failure"), raccoonBalanceResponse(503, "private upstream failure")}}
	s := &AccountUsageService{cache: NewUsageCache(), usageLogRepo: repo, raccoonGateway: &OpenAIGatewayService{httpUpstream: upstream}}
	for _, account := range []*Account{a, &b} {
		result, err := s.GetUsageForAccount(context.Background(), account)
		require.NoError(t, err)
		require.NotNil(t, result.RaccoonTokenUsage)
		require.Zero(t, result.RaccoonTokenUsage.OutputTokens)
		require.Zero(t, result.RaccoonTokenUsage.CacheReadTokens)
		require.Zero(t, result.RaccoonTokenUsage.CacheCreationTokens)
		require.Nil(t, result.RaccoonPoints)
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		require.Contains(t, string(encoded), `"output_tokens":0`)
		require.NotContains(t, string(encoded), "private")
	}
	require.Equal(t, []int64{a.ID, b.ID}, repo.ids)
	b.ID++
	repo.stats.TotalCacheReadTokens = -1
	result, err := s.GetUsageForAccount(context.Background(), &b)
	require.NoError(t, err)
	require.Nil(t, result.RaccoonTokenUsage)
}

func TestRaccoonUsageEmptyHTTPBodyIsUnknown(t *testing.T) {
	u := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK}}
	s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
	info, err := s.GetUsageForAccount(context.Background(), raccoonTestAccount())
	require.NoError(t, err)
	require.Equal(t, "invalid_response", info.ErrorCode)
	require.Nil(t, info.RaccoonPoints)
}

// No open card is required for startup or the next tick. All assertions run
// after cancellation/join, so the recorder is not read while it is being written.
type raccoonRefreshRepo struct {
	AccountRepository
	rows  []Account
	calls chan struct{}
}

func (r *raccoonRefreshRepo) ListByPlatform(ctx context.Context, platform string) ([]Account, error) {
	select {
	case r.calls <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return r.rows, nil
}
func TestRaccoonUsageRefreshOnStartupAndTick(t *testing.T) {
	a := raccoonTestAccount()
	paused := *a
	paused.ID++
	paused.Schedulable = false
	repo := &raccoonRefreshRepo{rows: []Account{paused, *a}, calls: make(chan struct{})}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture), raccoonBalanceResponse(429, "private")}}
	s := &AccountUsageService{accountRepo: repo, cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: upstream}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time)
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.runRaccoonUsageRefresh(ctx, ticks) }()
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("refresh did not progress")
		}
	}
	wait(repo.calls)
	select {
	case ticks <- time.Now():
	case <-time.After(3 * time.Second):
		t.Fatal("initial sweep did not finish")
	}
	wait(repo.calls)
	// Sending the next tick proves the second sweep has finished. The repo blocks
	// the third list until cancelled, so a third upstream read cannot happen.
	select {
	case ticks <- time.Now():
	case <-time.After(3 * time.Second):
		t.Fatal("second sweep did not finish")
	}
	cancel()
	wait(stopped)
	result, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.True(t, result.RaccoonStale)
	require.NotNil(t, result.RaccoonPoints)
	require.Len(t, upstream.requests, 3)
	_, ok := s.cache.raccoonCache.Load(paused.ID)
	require.False(t, ok)
}

// Pausing an account (including provider quarantine) must neither erase its last
// known quota nor query upstream. Reactivation invalidates the offline error;
// a change in credential identity or proxy never inherits the prior balance.
func TestRaccoonUsagePausePreservesSameIdentitySnapshot(t *testing.T) {
	for _, restricted := range []bool{false, true} {
		name := "paused"
		if restricted {
			name = "quarantine"
		}
		t.Run(name, func(t *testing.T) {
			a := raccoonTestAccount()
			u := &httpUpstreamRecorder{responses: []*http.Response{raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture), raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture)}}
			repo := &raccoonTokenUsageRepo{stats: &usagestats.UsageStats{TotalOutputTokens: 812, TotalCacheReadTokens: 1245}}
			s := &AccountUsageService{cache: NewUsageCache(), usageLogRepo: repo, raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
			get := func(force bool) *UsageInfo {
				v, err := s.GetUsageForAccount(context.Background(), a, force)
				require.NoError(t, err)
				return v
			}
			first := get(false)
			require.NotNil(t, first.RaccoonPoints)
			require.True(t, first.RaccoonPoints.UsageComplete)
			require.NotNil(t, first.RaccoonPoints.UsedPoints)
			require.Len(t, u.requests, 2)
			a.Schedulable = false
			wantCode := "account_unavailable"
			if restricted {
				a.Status = StatusError
				a.ErrorMessage = RaccoonRestrictionMessage
				wantCode = "account_restricted"
			}
			repo.err = errors.New("offline stats fixture")
			for _, force := range []bool{false, true} {
				v := get(force)
				require.NotNil(t, v.RaccoonPoints, "changing availability is not a new credential")
				require.Equal(t, first.RaccoonPoints, v.RaccoonPoints)
				require.Equal(t, first.UpdatedAt, v.UpdatedAt)
				require.Equal(t, first.RaccoonTokenUsage, v.RaccoonTokenUsage)
				require.True(t, v.RaccoonStale)
				require.Equal(t, wantCode, v.ErrorCode)
				require.Len(t, u.requests, 2)
			}
			a.Status = StatusActive
			a.Schedulable = true
			a.ErrorMessage = ""
			repo.err = nil
			fresh := get(false)
			require.Empty(t, fresh.ErrorCode)
			require.False(t, fresh.RaccoonStale)
			require.Len(t, u.requests, 4)
			a.Schedulable = false
			id := int64(42)
			a.ProxyID = &id
			repo.err = errors.New("offline stats fixture")
			unknown := get(false)
			require.Nil(t, unknown.RaccoonPoints)
			require.Nil(t, unknown.RaccoonTokenUsage)
			require.Len(t, u.requests, 4)
		})
	}
}

func TestRaccoonUsageCredentialErrorsAreClassified(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{raccoonoauth.ErrLoginRequired, "unauthenticated"},
		{context.DeadlineExceeded, "upstream_error"},
		{errors.New("raccoon credentials are being refreshed"), "upstream_error"},
		{errors.New("raccoon account unavailable"), "account_unavailable"},
		{errors.New("raccoon refresh CAS repository unavailable"), "configuration_error"},
		{errors.New("temporary upstream failure"), "upstream_error"},
	} {
		code, message := raccoonUsageCredentialError(tc.err)
		require.Equal(t, tc.code, code, tc.err.Error())
		require.NotEmpty(t, message)
	}
}

func TestRaccoonUsageFailedEntryRetriesAfterBackoff(t *testing.T) {
	a := raccoonTestAccount()
	u := &httpUpstreamRecorder{responses: []*http.Response{
		raccoonBalanceResponse(503, "private"),
		raccoonBalanceResponse(200, raccoonBalanceFixture),
		raccoonBalanceResponse(200, raccoonBillsFixture),
	}}
	s := &AccountUsageService{cache: NewUsageCache(), raccoonGateway: &OpenAIGatewayService{httpUpstream: u}}
	first, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, "upstream_error", first.ErrorCode)
	require.Len(t, u.requests, 1)
	item, _ := s.cache.raccoonCache.Load(a.ID)
	entry := *item.(*raccoonUsageCacheEntry)
	entry.at = time.Now().Add(-2 * apiErrorCacheTTL)
	s.cache.raccoonCache.Store(a.ID, &entry)
	recovered, err := s.GetUsageForAccount(context.Background(), a)
	require.NoError(t, err)
	require.Empty(t, recovered.ErrorCode)
	require.True(t, recovered.RaccoonPoints.UsageComplete)
	require.Len(t, u.requests, 3)
}
