//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"

	"github.com/gin-gonic/gin"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// A role announcement, an empty reasoning placeholder or the finish event is
// not a model token. No network access or production credentials are used.
func TestRaccoonRawSemanticFirstToken(t *testing.T) {
	for _, tc := range []struct {
		name, delta, usage    string
		wantOutput, wantError bool
	}{
		{"role only", `{"role":"assistant","content":""}`, `{"prompt_tokens":0,"completion_tokens":0}`, false, true},
		{"empty reasoning", `{"reasoning_content":""}`, `{"prompt_tokens":0}`, false, true},
		{"input accounted only", `{"role":"assistant"}`, `{"prompt_tokens":11,"completion_tokens":0}`, false, true},
		{"reasoning", `{"reasoning_content":"thinking"}`, `{"prompt_tokens":11,"completion_tokens":2}`, true, false},
		{"visible answer", `{"content":"OK"}`, `{"prompt_tokens":11,"completion_tokens":1}`, true, false},
		{"refusal", `{"refusal":"unavailable"}`, `{"prompt_tokens":11,"completion_tokens":1}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := ": heartbeat\n\ndata: {\"choices\":[{\"index\":0,\"delta\":" + tc.delta + "}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":" + tc.usage + "}\n\ndata: [DONE]\n\n"
			c := adaptiveProtocolTestContext("/v1/chat/completions", []byte(`{"stream":true}`))
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			result, err := svc.streamRawChatCompletions(c, racoonSSE(wire), raccoonTestAccount(), RaccoonDefaultModel, RaccoonDefaultModel, RaccoonDefaultModel, nil, nil, time.Now().Add(-30*time.Second), 64)
			if tc.wantError {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, tc.wantOutput, result.FirstTokenMs != nil)
		})
	}
}

// Both channels enter the same scheduler. A platform override must not mix
// credentials, and an excluded account must not be selected on the next pick.
func TestRaccoonUsesOpenAISchedulerWithPlatformIsolation(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	var accounts []Account
	for i, platform := range []string{PlatformOpenAI, PlatformRaccoon} {
		for j := range 2 {
			a := *raccoonTestAccount()
			a.ID = int64(1000 + i*10 + j)
			a.Platform = platform
			a.Priority = j * 10
			accounts = append(accounts, a)
		}
	}
	group := int64(9)
	for _, advanced := range []bool{false, true} {
		openAIAdvancedSchedulerSettingCache.Store(&cachedOpenAIAdvancedSchedulerSetting{enabled: advanced, lbTopKOverride: 1, expiresAt: time.Now().Add(time.Minute).UnixNano()})
		for i, platform := range []string{PlatformOpenAI, PlatformRaccoon} {
			s := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts}, cache: &schedulerTestGatewayCache{}, concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{})}
			pick := func(excluded map[int64]struct{}) int64 {
				next, _, err := s.SelectAccountWithSchedulerForCapability(context.Background(), &group, "", "", "", excluded, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, false, platform)
				require.NoError(t, err)
				require.NotNil(t, next)
				require.Equal(t, platform, next.Account.Platform)
				if next.ReleaseFunc != nil {
					next.ReleaseFunc()
				}
				return next.Account.ID
			}
			require.Equal(t, advanced, s.getOpenAIAccountScheduler(context.Background()) != nil)
			first := pick(nil)
			require.EqualValues(t, 1000+i*10, first)
			require.EqualValues(t, first+1, pick(map[int64]struct{}{first: {}}))
		}
	}
}

// A protocol terminal must release the forwarder even if the HTTP body never
// reaches EOF. This reader flags an extra read rather than relying on a sleep.
type raccoonTailReader struct {
	*strings.Reader
	readTail bool
}

func (r *raccoonTailReader) Read(b []byte) (int, error) {
	if r.Len() == 0 {
		r.readTail = true
		return 0, errors.New("read after protocol terminal")
	}
	return r.Reader.Read(b)
}
func TestRaccoonDoneReleasesStreamWithoutWaitingForEOF(t *testing.T) {
	wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	const trailer = `data: {"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":1}}` + "\n\n"
	expected := strings.Replace(wire, "data: [DONE]", trailer+"data: [DONE]", 1)
	reader := &raccoonTailReader{Reader: strings.NewReader(wire)}
	resp := racoonSSE("")
	resp.Body = io.NopCloser(reader)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	result, err := svc.streamRawChatCompletions(c, resp, raccoonTestAccount(), RaccoonDefaultModel, RaccoonDefaultModel, RaccoonDefaultModel, nil, nil, time.Now(), 64)
	require.NoError(t, err)
	require.False(t, reader.readTail)
	require.Equal(t, expected, w.Body.String())
	require.Equal(t, 1, result.Usage.OutputTokens)
	require.NotNil(t, result.FirstTokenMs)
}
