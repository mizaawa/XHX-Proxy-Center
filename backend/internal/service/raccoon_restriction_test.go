//go:build unit

package service

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

type raccoonRestrictionRepo struct {
	refreshAPIAccountRepo
	before func()
	calls  int
	err    error
}

func (r *raccoonRestrictionRepo) SetRaccoonOAuthRestrictionIfUnchanged(ctx context.Context, id int64, credentials map[string]any, proxy *int64, msg string) (bool, error) {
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
	r.account.Status = StatusError
	r.account.Schedulable = false
	r.account.ErrorMessage = msg
	return true, nil
}
func TestRaccoonClientRestrictionStopsRetryAndQuarantinesExactAttempt(t *testing.T) {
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
				require.Equal(t, StatusError, repo.account.Status)
				require.False(t, repo.account.Schedulable)
				require.Equal(t, RaccoonRestrictionMessage, repo.account.ErrorMessage)
			} else {
				require.Equal(t, StatusActive, repo.account.Status)
				require.True(t, repo.account.Schedulable)
			}
		})
	}
}

func TestRaccoonAdminTestQuarantinesRestrictionButNotTransient429(t *testing.T) {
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
			require.False(t, repo.account.Schedulable)
			require.Equal(t, StatusError, repo.account.Status)
		} else {
			require.Zero(t, repo.calls)
			require.True(t, repo.account.Schedulable)
		}
	}
}
