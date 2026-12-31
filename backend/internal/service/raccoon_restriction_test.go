//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/stretchr/testify/require"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

type raccoonRestrictionRepo struct {
	refreshAPIAccountRepo
	before         func()
	calls          int
	err            error
	forbiddenCalls int
	forbiddenErr   error
}

func (r *raccoonRestrictionRepo) SetRaccoonOAuthForbiddenIfUnchanged(_ context.Context, id int64, credentials map[string]any, proxy *int64, message string) (bool, error) {
	r.forbiddenCalls++
	if r.forbiddenErr != nil {
		return false, r.forbiddenErr
	}
	if id != r.account.ID || r.account.Type != AccountTypeOAuth || !r.account.IsRaccoon() {
		return false, nil
	}
	if !reflect.DeepEqual(r.account.Credentials, credentials) || !reflect.DeepEqual(r.account.ProxyID, proxy) {
		return false, nil
	}
	if r.account.Status != StatusActive && r.account.Status != StatusError {
		return false, nil
	}
	if !r.account.Schedulable {
		return false, nil
	}
	r.account.Status = StatusError
	r.account.ErrorMessage = message
	r.account.Schedulable = false
	return true, nil
}

func (r *raccoonRestrictionRepo) SetRaccoonOAuthRestrictionIfUnchanged(ctx context.Context, id int64, credentials map[string]any, proxy *int64, reset time.Time) (bool, error) {
	r.calls++
	if r.before != nil {
		r.before()
	}
	if r.err != nil {
		return false, r.err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if !reflect.DeepEqual(r.account.Credentials, credentials) || !reflect.DeepEqual(r.account.ProxyID, proxy) {
		return false, nil
	}
	if !r.account.IsActive() || !r.account.Schedulable {
		return false, nil
	}
	if r.account.RateLimitResetAt == nil || r.account.RateLimitResetAt.Before(reset) {
		r.account.RateLimitResetAt = &reset
	}
	r.account.Credentials = shallowCopyMap(r.account.Credentials)
	r.account.Credentials[raccoonRestrictionKey] = time.Now().Format(time.RFC3339Nano)
	return true, nil
}
func TestRaccoonClientRestrictionStopsRetryAndCoolsExactAttempt(t *testing.T) {
	for _, scenario := range []string{"applied", "new_login", "new_proxy", "persistence_error", "cancelled_request"} {
		t.Run(scenario, func(t *testing.T) {
			a := raccoonTestAccount()
			repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			attempted := snapshotOAuthRefreshAccount(a)
			switch scenario {
			case "new_login":
				repo.before = func() { repo.account.Credentials = map[string]any{"access_token": "new-session"} }
			case "new_proxy":
				repo.before = func() { id := int64(123); repo.account.ProxyID = &id }
			case "persistence_error":
				repo.err = errors.New("fixture database unavailable")
			}
			ctx := context.Background()
			if scenario == "cancelled_request" {
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo}
			body := []byte(`{"error":{"code":200109,"type":"rate_limit_error"}}`)
			gc := adaptiveProtocolTestContext("/v1/chat/completions", []byte(`{}`))
			failure := svc.failoverOpenAIUpstreamHTTPError(ctx, gc, attempted, &http.Response{StatusCode: 429, Header: make(http.Header)}, body, "provider restriction", RaccoonDefaultModel)
			require.NotNil(t, failure)
			require.False(t, failure.RetryableOnSameAccount)
			require.False(t, failure.ShouldRetryNextAccount())
			require.Equal(t, 1, repo.calls)
			if scenario == "applied" || scenario == "cancelled_request" {
				require.Equal(t, StatusActive, repo.account.Status)
				require.True(t, repo.account.Schedulable)
				require.True(t, repo.account.IsRateLimited())
				require.False(t, repo.account.IsSchedulable())
				require.Empty(t, repo.account.ErrorMessage)
			} else {
				require.Equal(t, StatusActive, repo.account.Status)
				require.True(t, repo.account.Schedulable)
			}
		})
	}
}

func TestRaccoonAdminTestCoolsRestrictionButNotTransient429(t *testing.T) {
	for _, restricted := range []bool{true, false} {
		a := raccoonTestAccount()
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		body := `{"error":{"code":200001,"message":"private diagnostic"}}`
		if restricted {
			body = `{"error":{"code":200109,"message":"private diagnostic"}}`
		}
		upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 429, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}}
		gateway := &OpenAIGatewayService{accountRepo: repo}
		svc := &AccountTestService{httpUpstream: upstream, openaiGatewayService: gateway}
		c := adaptiveProtocolTestContext("/admin/test", []byte(`{}`))
		err := svc.testOpenAIChatCompletionsConnection(c, a, RaccoonDefaultModel, "OK", RaccoonBaseURL, a.GetCredential("access_token"))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private diagnostic")
		require.Len(t, upstream.requests, 1)
		if restricted {
			require.Equal(t, 1, repo.calls)
			require.True(t, repo.account.Schedulable)
			require.True(t, repo.account.IsRateLimited())
			require.False(t, repo.account.IsSchedulable())
			require.Equal(t, StatusActive, repo.account.Status)
		} else {
			require.Zero(t, repo.calls)
			require.True(t, repo.account.Schedulable)
		}
	}
}

func (r *raccoonRestrictionRepo) UpdateRaccoonOAuthCredentialsIfUnchanged(ctx context.Context, id int64, expected map[string]any, proxy *int64, replacement map[string]any) (bool, error) {
	if !reflect.DeepEqual(r.account.Credentials, expected) || !reflect.DeepEqual(r.account.ProxyID, proxy) {
		return false, nil
	}
	r.account.Credentials = shallowCopyMap(replacement)
	return true, nil
}

func TestRaccoonRestrictionCooldownAndVerifiedRecovery(t *testing.T) {
	a := raccoonTestAccount()
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{}
	svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream}
	ctx := context.Background()
	until := time.Now().Add(3 * time.Minute).UTC().Truncate(time.Second)
	_, err := svc.cooldownRaccoonRestriction(ctx, a, http.Header{"Retry-After": {until.Format(http.TimeFormat)}})
	require.NoError(t, err)
	require.True(t, a.RateLimitResetAt.Equal(until))
	require.False(t, a.IsSchedulable())
	require.Equal(t, StatusActive, a.Status)
	_, err = svc.getRaccoonAccessToken(ctx, a, "")
	require.ErrorIs(t, err, raccoonoauth.ErrAccountRestricted)
	require.Empty(t, upstream.requests)
	past := time.Now().Add(-time.Minute)
	a.RateLimitResetAt = &past
	require.False(t, a.IsSchedulable(), "expiry alone is not recovery")
	upstream.resp = raccoonBalanceResponse(429, `{"error":{"code":200109}}`)
	upstream.resp.Header.Set("Retry-After", "90")
	_, err = svc.getRaccoonAccessToken(ctx, a, "")
	require.ErrorIs(t, err, raccoonoauth.ErrAccountRestricted)
	require.Len(t, upstream.requests, 1)
	require.WithinDuration(t, time.Now().Add(90*time.Second), *a.RateLimitResetAt, 2*time.Second)
	require.False(t, a.IsSchedulable())
	a.RateLimitResetAt = &past
	upstream.resp = raccoonBalanceResponse(200, `{"code":0,"data":{"id":"fixture"}}`)
	token, err := svc.getRaccoonAccessToken(ctx, a, "")
	require.NoError(t, err)
	require.Equal(t, a.GetCredential("access_token"), token)
	require.Len(t, upstream.requests, 2)
	require.Equal(t, "/api/web/auth/v1/user_info", upstream.lastReq.URL.Path)
	require.True(t, a.IsSchedulable())
	require.False(t, raccoonRestrictionPending(a))
}

func TestRaccoon200109UsesConfigured429Policy(t *testing.T) {
	for _, tc := range []struct {
		name, policy, header string
		wait                 time.Duration
	}{
		{"uses configured seconds", `{"enabled":true,"cooldown_seconds":73}`, "", 73 * time.Second},
		{"respects provider when fallback disabled", `{"enabled":false,"cooldown_seconds":73}`, "96", 96 * time.Second},
		{"disabled fallback still requires verification", `{"enabled":false,"cooldown_seconds":73}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := raccoonTestAccount()
			repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			settings := newMockSettingRepo()
			settings.data[SettingKeyRateLimit429CooldownSettings] = tc.policy
			svc := &OpenAIGatewayService{accountRepo: repo, rateLimitService: &RateLimitService{settingService: &SettingService{settingRepo: settings}}}
			hdr := http.Header{}
			if tc.header != "" {
				hdr.Set("Retry-After", tc.header)
			}
			ok, err := svc.cooldownRaccoonRestriction(context.Background(), a, hdr)
			require.NoError(t, err)
			require.True(t, ok)
			require.WithinDuration(t, time.Now().Add(tc.wait), *a.RateLimitResetAt, time.Second)
			require.False(t, a.IsSchedulable())
		})
	}
}

func TestRaccoon200109After401CoolsOnlyRetriedCredential(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		a := raccoonTestAccount()
		a.Credentials = map[string]any{"access_token": raccoonTestToken(false, 3600), "refresh_token": "first-grant"}
		selected := snapshotOAuthRefreshAccount(a)
		repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
		next := raccoonTestToken(false, 7200)
		rotation, err := json.Marshal(map[string]any{"code": 0, "data": map[string]string{"access_token": next, "refresh_token": "rotated-grant"}})
		require.NoError(t, err)
		up := &httpUpstreamSequenceRecorder{responses: []*http.Response{raccoonBalanceResponse(401, `{}`), raccoonBalanceResponse(200, string(rotation)), raccoonBalanceResponse(429, `{"error":{"code":200109}}`)}}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: up}
		body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}]}`)
		c := adaptiveProtocolTestContext("/v1/chat/completions", body)
		resp, attempt, err := svc.sendCCUpstreamRequest(context.Background(), c, selected, RaccoonChatURL, body, false, "", "", "")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 429, resp.StatusCode)
		require.Len(t, up.reqs, 3)
		require.Equal(t, "Bearer "+next, up.reqs[2].Header.Get("Authorization"))
		require.Equal(t, next, attempt.GetCredential("access_token"))
		require.Equal(t, "rotated-grant", attempt.GetCredential("refresh_token"))
		require.NotEmpty(t, attempt.GetCredential("_token_version"))
		if replacement {
			a.Credentials = map[string]any{"access_token": raccoonTestToken(true, 3600)}
		}
		data, msg := svc.readOpenAIUpstreamError(resp)
		failure := svc.failoverOpenAIUpstreamHTTPError(context.Background(), c, attempt, resp, data, msg, "fixture")
		require.NotNil(t, failure)
		require.False(t, failure.ShouldRetryNextAccount())
		require.Equal(t, !replacement, raccoonRestrictionPending(a))
	}
}

func TestRaccoonChat200003RefreshesAndRetries(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials = map[string]any{"access_token": raccoonTestToken(false, 3600), "refresh_token": "first-grant"}
	selected := snapshotOAuthRefreshAccount(a)
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	next := raccoonTestToken(false, 7200)
	rotation, err := json.Marshal(map[string]any{"code": 0, "data": map[string]string{"access_token": next, "refresh_token": "rotated-grant"}})
	require.NoError(t, err)
	rejected := raccoonBalanceResponse(200, `{"code":200003,"message":"authorization_verify_error"}`)
	rejected.Header.Set("Content-Type", "application/json")
	okResp := raccoonBalanceResponse(200, `{"id":"chatcmpl","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	okResp.Header.Set("Content-Type", "application/json")
	up := &httpUpstreamSequenceRecorder{responses: []*http.Response{rejected, raccoonBalanceResponse(200, string(rotation)), okResp}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: up}
	body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}]}`)
	c := adaptiveProtocolTestContext("/v1/chat/completions", body)
	resp, attempt, err := svc.sendCCUpstreamRequest(context.Background(), c, selected, RaccoonChatURL, body, false, "", "", "")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"content":"OK"`)
	require.Len(t, up.reqs, 3)
	require.Equal(t, "Bearer "+next, up.reqs[2].Header.Get("Authorization"))
	require.Equal(t, next, attempt.GetCredential("access_token"))
}

func TestRaccoonChatSecond200003Becomes401(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials = map[string]any{"access_token": raccoonTestToken(false, 3600), "refresh_token": "first-grant"}
	selected := snapshotOAuthRefreshAccount(a)
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	next := raccoonTestToken(false, 7200)
	rotation, err := json.Marshal(map[string]any{"code": 0, "data": map[string]string{"access_token": next, "refresh_token": "rotated-grant"}})
	require.NoError(t, err)
	first := raccoonBalanceResponse(200, `{"code":"200003","message":"authorization_verify_error"}`)
	second := raccoonBalanceResponse(200, `{"code":200003,"message":"authorization_verify_error"}`)
	up := &httpUpstreamSequenceRecorder{responses: []*http.Response{first, raccoonBalanceResponse(200, string(rotation)), second}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: up}
	body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}]}`)
	c := adaptiveProtocolTestContext("/v1/chat/completions", body)
	resp, _, err := svc.sendCCUpstreamRequest(context.Background(), c, selected, RaccoonChatURL, body, false, "", "", "")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(raw), "200003")
	require.Len(t, up.reqs, 3)
}

func TestRaccoonChat200003WithoutRefreshReturns401(t *testing.T) {
	a := raccoonTestAccount()
	selected := snapshotOAuthRefreshAccount(a)
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	up := &httpUpstreamSequenceRecorder{responses: []*http.Response{raccoonBalanceResponse(200, `{"code":200003,"message":"token expired"}`)}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, httpUpstream: up}
	body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}]}`)
	c := adaptiveProtocolTestContext("/v1/chat/completions", body)
	resp, _, err := svc.sendCCUpstreamRequest(context.Background(), c, selected, RaccoonChatURL, body, false, "", "", "")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(raw), "200003")
	require.Len(t, up.reqs, 1)
}

func TestRaccoonChat200ResponseIsNotMistakenForAuthRejection(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"content mentions code", `{"id":"chatcmpl","choices":[{"index":0,"message":{"role":"assistant","content":"token 200003"},"finish_reason":"stop"}]}`},
		{"gateway rate limit code", `{"code":200109,"message":"rate limited"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := raccoonTestAccount()
			selected := snapshotOAuthRefreshAccount(a)
			up := &httpUpstreamSequenceRecorder{responses: []*http.Response{raccoonBalanceResponse(200, tc.body)}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: up}
			body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"fixture"}]}`)
			c := adaptiveProtocolTestContext("/v1/chat/completions", body)
			resp, _, err := svc.sendCCUpstreamRequest(context.Background(), c, selected, RaccoonChatURL, body, false, "", "", "")
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(raw))
			require.Len(t, up.reqs, 1)
		})
	}
}

func TestRaccoonBackgroundRefreshRenews200109ThroughRateGate(t *testing.T) {
	a := raccoonTestAccount()
	past := time.Now().Add(-time.Minute)
	a.RateLimitResetAt = &past
	a.Credentials[raccoonRestrictionKey] = "generation-1"
	repo := &raccoonRestrictionRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	api := NewOAuthRefreshAPI(repo, nil)
	up := &httpUpstreamRecorder{resp: raccoonBalanceResponse(429, `{"error":{"code":200109}}`)}
	up.resp.Header.Set("Retry-After", "120")
	r := &RaccoonTokenRefresher{upstream: up, gateway: &OpenAIGatewayService{accountRepo: repo}}
	_, err := api.RefreshIfNeeded(context.Background(), a, &rateLimitedOAuthRefreshExecutor{OAuthRefreshExecutor: r}, time.Minute)
	require.ErrorIs(t, err, raccoonoauth.ErrAccountRestricted)
	require.Len(t, up.requests, 1)
	require.Equal(t, 1, repo.calls)
	require.NotEqual(t, "generation-1", a.GetCredential(raccoonRestrictionKey))
	require.WithinDuration(t, time.Now().Add(120*time.Second), *a.RateLimitResetAt, 2*time.Second)
	_, err = api.RefreshIfNeeded(context.Background(), a, &rateLimitedOAuthRefreshExecutor{OAuthRefreshExecutor: r}, time.Minute)
	require.NoError(t, err)
	require.Len(t, up.requests, 1, "no validation during the renewed window")
}
