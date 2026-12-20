//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const raccoonNoPointsBody = `{"error":{"code":1000007,"message":"积分余额不足，请充值后重试","type":"invalid_request_error"}}`

type raccoonPointsRepo struct {
	refreshAPIAccountRepo
	writes int
	err    error
}

func (r *raccoonPointsRepo) UpdateRaccoonPointsCooldownIfUnchanged(ctx context.Context, a *Account, until *time.Time) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if r.err != nil {
		return false, r.err
	}
	if !reflect.DeepEqual(a.Credentials, r.account.Credentials) || !reflect.DeepEqual(a.ProxyID, r.account.ProxyID) || !reflect.DeepEqual(a.TempUnschedulableUntil, r.account.TempUnschedulableUntil) || a.TempUnschedulableReason != r.account.TempUnschedulableReason {
		return false, nil
	}
	r.writes++
	r.account.TempUnschedulableUntil = until
	r.account.TempUnschedulableReason = ""
	if until != nil {
		r.account.TempUnschedulableReason = RaccoonPointsCooldownReason
	}
	return true, nil
}

func TestRaccoonInsufficientPointsAcrossIngresses(t *testing.T) {
	for _, in := range routingMatrixIngresses() {
		for _, stream := range []bool{false, true} {
			t.Run(in.name+map[bool]string{true: "/stream", false: "/json"}[stream], func(t *testing.T) {
				a := raccoonTestAccount()
				selected := snapshotOAuthRefreshAccount(a)
				repo := &raccoonPointsRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
				up := &httpUpstreamRecorder{resp: raccoonBalanceResponse(400, raccoonNoPointsBody)}
				s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: up}
				body := routingMatrixCase{ingress: in, model: RaccoonDefaultModel}.body()
				if stream {
					body = []byte(strings.Replace(string(body), `"stream":false`, `"stream":true`, 1))
				}
				for range 2 {
					c := adaptiveProtocolTestContext(in.path, body)
					err := in.forward(s, c, selected, body)
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.True(t, failure.ShouldRetryNextAccount())
					require.False(t, failure.RetryableOnSameAccount)
					require.Equal(t, GatewayFailureScopeAccount, failure.Scope)
					require.Equal(t, GatewayFailureReason("raccoon_points_exhausted"), failure.Reason)
					require.False(t, c.Writer.Written())
					require.False(t, a.IsSchedulable())
					require.True(t, a.Schedulable)
					require.True(t, a.IsActive())
					require.False(t, a.IsRateLimited())
					require.Contains(t, a.TempUnschedulableReason, "积分余额不足")
				}
				require.Len(t, up.requests, 1, "a queued request with a stale scheduler snapshot must not hit the upstream again")
				require.Equal(t, 1, repo.writes)
			})
		}
	}
}

func TestRaccoonPointsErrorClassificationAndPersistence(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		match      bool
	}{
		{"numeric", raccoonNoPointsBody, true},
		{"string", `{"error":{"code":"1000007"}}`, true},
		{"masked", strings.Replace(raccoonNoPointsBody, `1000007`, `"***"`, 1), true},
		{"other code", strings.Replace(raccoonNoPointsBody, `1000007`, `1000008`, 1), false},
		{"echo", `{"error":{"message":"bad input: 积分余额不足，请充值后重试","type":"invalid_request_error"}}`, false},
		{"broken", `{"error":{"code":1000007}`, false},
		{"ordinary 400", `{"error":{"message":"The current model does not support PDF file input."}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := raccoonTestAccount()
			repo := &raccoonPointsRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo}
			c := adaptiveProtocolTestContext("/v1/chat/completions", nil)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := s.failoverOpenAIUpstreamHTTPError(ctx, c, snapshotOAuthRefreshAccount(a), &http.Response{StatusCode: http.StatusBadRequest}, []byte(tc.body), "", RaccoonDefaultModel)
			require.Equal(t, tc.match, err != nil)
			require.Equal(t, tc.match, !a.IsSchedulable())
		})
	}
}

func TestRaccoonPointsAdminProbe(t *testing.T) {
	a := raccoonTestAccount()
	repo := &raccoonPointsRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	up := &httpUpstreamRecorder{resp: raccoonBalanceResponse(400, raccoonNoPointsBody)}
	svc := &AccountTestService{httpUpstream: up, openaiGatewayService: &OpenAIGatewayService{accountRepo: repo}}
	err := svc.testRaccoonAccountConnection(adaptiveProtocolTestContext("/admin/test", nil), a, RaccoonDefaultModel, "OK")
	require.ErrorContains(t, err, "积分余额不足")
	require.Len(t, up.requests, 1)
	require.False(t, a.IsSchedulable())
	require.Equal(t, 1, repo.writes)
}

func TestRaccoonPointsCooldownRace(t *testing.T) {
	for _, tc := range []string{"changed login", "changed proxy", "db failure", "committed", "other platform"} {
		t.Run(tc, func(t *testing.T) {
			a := raccoonTestAccount()
			repo := &raccoonPointsRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo}
			attempted := snapshotOAuthRefreshAccount(a)
			c := adaptiveProtocolTestContext("/v1/chat/completions", nil)
			switch tc {
			case "changed login":
				a.Credentials["access_token"] = "replacement"
			case "changed proxy":
				id := int64(12)
				a.ProxyID = &id
			case "db failure":
				repo.err = errors.New("private database error")
			case "committed":
				MarkResponseCommitted(c)
			case "other platform":
				attempted.Platform = PlatformOpenAI
			}
			f := s.failoverOpenAIUpstreamHTTPError(context.Background(), c, attempted, &http.Response{StatusCode: 400}, []byte(raccoonNoPointsBody), "", RaccoonDefaultModel)
			if tc == "other platform" {
				require.Nil(t, f)
				require.Zero(t, repo.writes)
				return
			}
			require.NotNil(t, f)
			require.False(t, f.RetryableOnSameAccount)
			require.Equal(t, tc != "committed", f.ShouldRetryNextAccount())
			require.Equal(t, tc == "committed", !a.IsSchedulable())
		})
	}
}

func TestRaccoonLiveBalanceReconcilesOnlyPointsHold(t *testing.T) {
	for _, balance := range []string{`{"code":0,"data":{"available_points":0}}`, `{"code":0,"data":{"available_points":99,"total_chargeable_points":0}}`} {
		a := raccoonTestAccount()
		repo := &raccoonPointsRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		probe := func(responses ...*http.Response) *UsageInfo {
			up := &httpUpstreamRecorder{responses: responses}
			s := &AccountUsageService{accountRepo: repo, raccoonGateway: &OpenAIGatewayService{httpUpstream: up, accountRepo: repo}}
			return snapshotProbe(t, s, a, true)
		}
		probe(raccoonBalanceResponse(200, balance), raccoonBalanceResponse(500, "private"))
		require.True(t, raccoonPointsPaused(a))
		require.False(t, a.IsSchedulable())
		require.Equal(t, 1, repo.writes)
		probe(raccoonBalanceResponse(200, `{"code":0,"data":{}}`))
		require.True(t, raccoonPointsPaused(a))
		probe(raccoonBalanceResponse(200, balance), raccoonBalanceResponse(200, raccoonBillsFixture))
		require.Equal(t, 1, repo.writes)
		before := snapshotOAuthRefreshAccount(a)
		soon := time.Now().Add(time.Minute)
		a.TempUnschedulableUntil = &soon
		probe(raccoonBalanceResponse(200, balance), raccoonBalanceResponse(200, raccoonBillsFixture))
		require.True(t, a.TempUnschedulableUntil.After(soon))
		require.Equal(t, 2, repo.writes)
		require.NoError(t, (&OpenAIGatewayService{accountRepo: repo}).reconcileRaccoonPoints(context.Background(), before, false))
		require.True(t, raccoonPointsPaused(a))
		probe(raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(403, "private"))
		require.True(t, a.IsSchedulable())
		require.Equal(t, 3, repo.writes)
		a.TempUnschedulableReason = "other rule"
		a.TempUnschedulableUntil = &soon
		probe(raccoonBalanceResponse(200, balance), raccoonBalanceResponse(200, raccoonBillsFixture))
		probe(raccoonBalanceResponse(200, raccoonBalanceFixture), raccoonBalanceResponse(200, raccoonBillsFixture))
		require.Equal(t, 3, repo.writes)
		require.Equal(t, "other rule", a.TempUnschedulableReason)
		require.False(t, a.IsSchedulable())
	}
}

func TestRaccoonPointsHoldSurvivesTokenRefresh(t *testing.T) {
	a := raccoonTestAccount()
	until := time.Now().Add(time.Minute)
	a.TempUnschedulableUntil = &until
	a.TempUnschedulableReason = RaccoonPointsCooldownReason
	s := &TokenRefreshService{accountRepo: &raccoonPointsRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}}
	s.postRefreshActions(context.Background(), a)
	require.False(t, a.IsSchedulable())
}
