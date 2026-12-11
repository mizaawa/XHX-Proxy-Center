//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func raccoonTestToken(iam bool, delta int64) string {
	issuer := "legacy"
	if iam {
		issuer = "xiaohuanxiong.com/iam"
	}
	raw, _ := json.Marshal(map[string]any{"iss": issuer, "sub": "fixture-user", "exp": time.Now().Unix() + delta})
	return "fixture." + base64.RawURLEncoding.EncodeToString(raw) + ".unsigned"
}
func raccoonTestAccount() *Account {
	return &Account{ID: 772, Name: "raccoon-fixture", Platform: PlatformRaccoon, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"access_token": raccoonTestToken(true, 3600), "office_identity": "personal"}}
}
func TestRaccoonGatewayThreeProtocols(t *testing.T) {
	for _, ingress := range routingMatrixIngresses() {

		t.Run(ingress.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"fixture","model":"sn-deepseek-v4-1-flash-1017","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			a := raccoonTestAccount()
			body := routingMatrixCase{ingress: ingress, model: RaccoonDefaultModel}.body()
			err := ingress.forward(svc, adaptiveProtocolTestContext(ingress.path, body), a, body)
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, RaccoonChatURL, upstream.lastReq.URL.String())
			require.Equal(t, "Bearer "+a.GetCredential("access_token"), upstream.lastReq.Header.Get("Authorization"))
			require.Empty(t, upstream.lastReq.Header.Get("Cookie"))
			require.True(t, HTTPUpstreamRedirectsDisabled(upstream.lastReq.Context()))
			require.True(t, gjson.GetBytes(upstream.lastBody, "messages").Exists())
			require.Equal(t, RaccoonDefaultModel, gjson.GetBytes(upstream.lastBody, "model").String())
		})
	}
}
func TestRaccoonCredentialImportAndRouting(t *testing.T) {
	a := raccoonTestAccount()
	require.True(t, a.IsOpenAICompatible())
	require.False(t, a.IsMultiProtocolAPIKey())
	require.Equal(t, RaccoonBaseURL, a.GetOpenAIBaseURL())
	for _, p := range []string{APIProtocolChatCompletions, APIProtocolResponses, APIProtocolAnthropic} {
		require.Equal(t, APIProtocolChatCompletions, resolveUpstreamProtocol(a, p, RaccoonDefaultModel, nil))
	}
	values := shallowCopyMap(a.Credentials)
	values["api_key"] = "never-used"
	values["base_url"] = "https://example.invalid"
	values["refresh_token"] = "stale"
	clean, err := normalizeRaccoonCredentials(values, time.Now())
	require.NoError(t, err)
	require.NotContains(t, clean, "api_key")
	require.NotContains(t, clean, "base_url")
	require.NotContains(t, clean, "refresh_token")
	require.NotEmpty(t, clean["expires_at"])
	_, err = buildAccountForCreate(&CreateAccountInput{Platform: PlatformRaccoon, Type: AccountTypeAPIKey, Credentials: values}, map[string]any{})
	require.Error(t, err)
}
func TestRaccoonIAMExpiredAndRejectedNoRefresh(t *testing.T) {
	upstream := &httpUpstreamRecorder{err: errors.New("network must not be used")}
	svc := &OpenAIGatewayService{httpUpstream: upstream}
	a := raccoonTestAccount()
	a.Credentials["access_token"] = raccoonTestToken(true, -1)
	_, err := svc.getRaccoonAccessToken(context.Background(), a, "")
	require.ErrorIs(t, err, raccoonoauth.ErrLoginRequired)
	a = raccoonTestAccount()
	_, err = svc.getRaccoonAccessToken(context.Background(), a, a.GetCredential("access_token"))
	require.ErrorIs(t, err, raccoonoauth.ErrLoginRequired)
	require.Empty(t, upstream.requests)
}
func TestRaccoonNoForeignEndpointOrMissingProxy(t *testing.T) {
	a := raccoonTestAccount()
	upstream := &httpUpstreamRecorder{err: errors.New("must not send")}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"hello"}]}`)
	c := adaptiveProtocolTestContext("/v1/chat/completions", body)
	_, _, err := svc.sendCCUpstreamRequest(context.Background(), c, a, "https://example.invalid/v1/chat/completions", body, false, "fixture", "", "")
	require.Error(t, err)
	require.Empty(t, upstream.requests)
	id := int64(55)
	a.ProxyID = &id
	_, _, err = svc.sendCCUpstreamRequest(context.Background(), c, a, RaccoonChatURL, body, false, "fixture", "", "")
	require.Error(t, err)
	require.Empty(t, upstream.requests)
}

type raccoonCASRepo struct {
	refreshAPIAccountRepo
	before func()
	calls  int
}

func (r *raccoonCASRepo) UpdateRaccoonOAuthCredentialsIfUnchanged(ctx context.Context, id int64, expected map[string]any, proxy *int64, replacement map[string]any) (bool, error) {
	r.calls++
	if r.before != nil {
		r.before()
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if !reflect.DeepEqual(r.account.Credentials, expected) || !reflect.DeepEqual(r.account.ProxyID, proxy) {
		return false, nil
	}
	r.account.Credentials = shallowCopyMap(replacement)
	return true, nil
}
func TestRaccoonRefreshUsesCASAndPreservesReauthorization(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(map[bool]string{false: "rotation", true: "reauthorization"}[concurrent], func(t *testing.T) {
			a := raccoonTestAccount()
			a.Credentials = map[string]any{"access_token": raccoonTestToken(false, 10), "refresh_token": "old-refresh", "model_mapping": map[string]any{"public": RaccoonDefaultModel}}
			repo := &raccoonCASRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
			currentIAM := raccoonTestToken(true, 7200)
			if concurrent {
				repo.before = func() {
					repo.account.Credentials = map[string]any{"access_token": currentIAM, "office_identity": a.GetCredential("office_identity")}
				}
			}
			newToken := raccoonTestToken(false, 3600)
			reply, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]string{"access_token": newToken, "refresh_token": "new-refresh"}})
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(reply)))}}
			svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream}
			token, err := svc.getRaccoonAccessToken(context.Background(), a, "")
			require.NoError(t, err)
			require.Equal(t, 1, repo.calls)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "https://xiaohuanxiong.com/api/web/auth/v1/refresh", upstream.lastReq.URL.String())
			require.Equal(t, "old-refresh", gjson.GetBytes(upstream.lastBody, "refresh_token").String())
			if concurrent {
				require.Equal(t, currentIAM, token)
			} else {
				require.Equal(t, newToken, token)
				require.Equal(t, "new-refresh", repo.account.GetCredential("refresh_token"))
				require.Contains(t, repo.account.Credentials, "model_mapping")
			}
		})
	}
}

func TestRaccoonGatewayStreamsAndTruncation(t *testing.T) {
	for _, ingress := range routingMatrixIngresses() {
		if ingress.name == "chat_responses_shape" {
			continue
		}
		for _, complete := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/complete=%v", ingress.name, complete), func(t *testing.T) {
				wire := "data: {\"id\":\"fixture\",\"model\":\"sn-deepseek-v4-1-flash-1017\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\n"
				if complete {
					wire += "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"total_tokens\":6}}\n\ndata: [DONE]\n\n"
				}
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				body := bytes.ReplaceAll(routingMatrixCase{ingress: ingress, model: RaccoonDefaultModel}.body(), []byte(`"stream":false`), []byte(`"stream":true`))
				c := adaptiveProtocolTestContext(ingress.path, body)
				err := ingress.forward(svc, c, raccoonTestAccount(), body)
				if complete {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				require.Len(t, upstream.requests, 1)
			})
		}
	}
}
func TestRaccoonRefreshFailureBackoff(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials = map[string]any{"access_token": raccoonTestToken(false, 10), "refresh_token": "refresh"}
	repo := &raccoonCASRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"60"}}, Body: io.NopCloser(strings.NewReader("private"))}}
	svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream}
	for i := 0; i < 5; i++ {
		_, err := svc.getRaccoonAccessToken(context.Background(), a, "")
		require.Error(t, err)
	}
	require.Len(t, upstream.requests, 1)
	require.Equal(t, 0, repo.calls)
}
func TestRaccoonRealTransportProxyAndSafeImport(t *testing.T) {
	a := raccoonTestAccount()
	id := int64(9)
	a.ProxyID = &id
	a.Proxy = &Proxy{ID: id, Protocol: "http", Host: "127.0.0.1", Port: 8811}
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"id":"synthetic"}}`))}}
	svc := &AccountTestService{httpUpstream: upstream}
	raw, _ := json.Marshal(a.Credentials)
	credentials, err := svc.PrepareRaccoonCredentials(context.Background(), raw, "", a.Proxy)
	require.NoError(t, err)
	require.Equal(t, a.GetCredential("access_token"), credentials["access_token"])
	require.Equal(t, "http://127.0.0.1:8811", upstream.lastProxyURL)
	require.Equal(t, "https://xiaohuanxiong.com/api/web/auth/v1/user_info", upstream.lastReq.URL.String())
	require.True(t, HTTPUpstreamRedirectsDisabled(upstream.lastReq.Context()))
}

func raccoonTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}
func TestRaccoonMigrationPersistsBeforeValidationRetry(t *testing.T) {
	a := raccoonTestAccount()
	a.Credentials = map[string]any{"access_token": raccoonTestToken(false, 10), "refresh_token": "old-grant"}
	repo := &raccoonCASRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: a}}
	token := raccoonTestToken(true, 3600)
	rotated, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"access_token": token}})
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		raccoonTestResponse(200, string(rotated)), racoonValidationFailure(),
		raccoonTestResponse(200, `{"code":0,"data":{"id":"fixture"}}`),
	}}
	svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream}
	_, err := svc.getRaccoonAccessToken(context.Background(), a, "")
	require.Error(t, err)
	require.Equal(t, token, repo.account.GetCredential("access_token"))
	require.Empty(t, repo.account.GetCredential("refresh_token"))
	require.True(t, raccoonValidationPending(repo.account))
	require.Equal(t, 1, repo.calls)
	_, err = svc.getRaccoonAccessToken(context.Background(), repo.account, "")
	require.Error(t, err)
	require.Len(t, upstream.requests, 2, "cooldown must not replay a consumed grant")
	svc.raccoonRefreshAPI.raccoonFailures.Delete(a.ID)
	got, err := svc.getRaccoonAccessToken(context.Background(), repo.account, "")
	require.NoError(t, err)
	require.Equal(t, token, got)
	require.False(t, raccoonValidationPending(repo.account))
	require.Len(t, upstream.requests, 3)
	require.Equal(t, "/api/web/auth/v1/user_info", upstream.requests[2].URL.Path)
}
func racoonValidationFailure() *http.Response {
	return raccoonTestResponse(503, `{"private":"must not leak"}`)
}

func TestRaccoonSelectionRejectsAccountSwitch(t *testing.T) {
	selected := raccoonTestAccount()
	current := snapshotOAuthRefreshAccount(selected)
	raw, _ := json.Marshal(map[string]any{"iss": "xiaohuanxiong.com/iam", "sub": "different-user", "exp": time.Now().Unix() + 3600})
	current.Credentials["access_token"] = "fixture." + base64.RawURLEncoding.EncodeToString(raw) + ".unsigned"
	repo := &raccoonCASRepo{refreshAPIAccountRepo: refreshAPIAccountRepo{account: current}}
	svc := &OpenAIGatewayService{accountRepo: repo}
	_, err := svc.getRaccoonAccessToken(context.Background(), selected, "")
	require.Error(t, err)
	require.Equal(t, 0, repo.calls)
}
func TestRaccoonBackgroundRegistrationAndScheduler(t *testing.T) {
	s := &TokenRefreshService{}
	s.registerRaccoon(&OpenAIGatewayService{httpUpstream: &httpUpstreamRecorder{}})
	s.registerRaccoon(&OpenAIGatewayService{httpUpstream: &httpUpstreamRecorder{}})
	require.Equal(t, []string{PlatformRaccoon}, s.eligiblePlatforms())
	a := raccoonTestAccount()
	a.Credentials["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	require.False(t, a.IsSchedulable())
	require.False(t, a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapability("images")))
	a.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	require.True(t, a.IsSchedulable())
	require.True(t, a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityChatCompletions))
}
func TestRaccoonToolStreamValidationAcrossIngresses(t *testing.T) {
	for _, ingress := range routingMatrixIngresses() {
		if ingress.name == "chat_responses_shape" {
			continue
		}
		for _, valid := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/valid=%v", ingress.name, valid), func(t *testing.T) {
				args := `{"value":1}`
				if !valid {
					args = `{"value":`
				}
				chunk, _ := json.Marshal(map[string]any{"id": "fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call_fixture", "type": "function", "function": map[string]any{"name": "echo", "arguments": args}}}}}}})
				wire := "data: " + string(chunk) + "\n\ndata: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
				upstream := &httpUpstreamRecorder{resp: racoonSSE(wire)}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				body := bytes.ReplaceAll(routingMatrixCase{ingress: ingress, model: RaccoonDefaultModel}.body(), []byte(`"stream":false`), []byte(`"stream":true`))
				err := ingress.forward(svc, adaptiveProtocolTestContext(ingress.path, body), raccoonTestAccount(), body)
				if valid {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}
func racoonSSE(body string) *http.Response {
	r := raccoonTestResponse(200, body)
	r.Header.Set("Content-Type", "text/event-stream")
	return r
}
func TestRaccoonInvalidToolJSONNonStream(t *testing.T) {
	for _, ingress := range routingMatrixIngresses() {
		t.Run(ingress.name, func(t *testing.T) {
			response := `{"id":"fixture","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_fixture","type":"function","function":{"name":"echo","arguments":"{bad"}}]},"finish_reason":"tool_calls"}]}`
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: &httpUpstreamRecorder{resp: raccoonTestResponse(200, response)}}
			body := routingMatrixCase{ingress: ingress, model: RaccoonDefaultModel}.body()
			require.Error(t, ingress.forward(svc, adaptiveProtocolTestContext(ingress.path, body), raccoonTestAccount(), body))
		})
	}
}

func TestRaccoonPDFWirePreservesInlineDocument(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
			t.Run(fmt.Sprintf("stream=%v/status=%d", stream, status), func(t *testing.T) {
				body, err := json.Marshal(map[string]any{
					"model": RaccoonDefaultModel, "stream": stream, "max_tokens": 512,
					"messages": []any{map[string]any{"role": "user", "content": []any{
						map[string]any{"type": "text", "text": "Read the document"},
						map[string]any{"type": "file", "file": map[string]any{"filename": "fixture.pdf", "file_data": "data:application/pdf;base64,JVBERi0xLjQ="}},
					}}},
				})
				require.NoError(t, err)
				a := raccoonTestAccount()
				reply := `{}`
				if status == http.StatusBadRequest {
					reply = `{"error":{"code":"400","message":"The current model does not support PDF file input.","type":"invalid_request_error"}}`
				}
				upstream := &httpUpstreamRecorder{resp: raccoonTestResponse(status, reply)}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				c := adaptiveProtocolTestContext("/v1/chat/completions", body)
				response, _, err := svc.sendCCUpstreamRequest(context.Background(), c, a, RaccoonChatURL, body, stream, a.GetCredential("access_token"), "", "")
				require.NoError(t, err)
				actualReply, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Equal(t, status, response.StatusCode)
				require.Equal(t, reply, string(actualReply))
				require.JSONEq(t, string(body), string(upstream.lastBody))
				require.Len(t, upstream.requests, 1, "unsupported PDF input must not trigger hidden replays")
				require.Equal(t, StatusActive, a.Status)
				require.True(t, a.Schedulable, "model input capability is not an account restriction")
			})
		}
	}
}

func TestRaccoonStreamCompressionNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform string
		stream   bool
		encoding string
	}{
		{name: "raccoon_stream", platform: PlatformRaccoon, stream: true, encoding: "identity"},
		{name: "raccoon_json", platform: PlatformRaccoon},
		{name: "openai_oauth_stream", platform: PlatformOpenAI, stream: true},
		{name: "openai_apikey_stream", platform: PlatformOpenAI, stream: true, encoding: "identity"},
		{name: "openai_json", platform: PlatformOpenAI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			account := raccoonTestAccount()
			account.Platform = tc.platform
			if tc.name == "openai_apikey_stream" {
				account.Type = AccountTypeAPIKey
			}
			body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"hello"}]}`)
			c := adaptiveProtocolTestContext("/v1/chat/completions", body)
			c.Request.Header.Set("Accept-Encoding", "gzip, br")
			resp, _, err := svc.sendCCUpstreamRequest(context.Background(), c, account, RaccoonChatURL, body, tc.stream, "fixture", "", "")
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, tc.encoding, upstream.lastReq.Header.Get("Accept-Encoding"))
		})
	}
}
