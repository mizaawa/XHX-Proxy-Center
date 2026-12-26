//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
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
// reaches EOF. This reader blocks once the wire bytes are consumed rather than
// mutating shared state concurrently with the background reuse drain.
type raccoonTailReader struct {
	*strings.Reader
	release chan struct{}
}

func (r *raccoonTailReader) Read(b []byte) (int, error) {
	if r.Len() == 0 {
		<-r.release
		return 0, errors.New("read after protocol terminal")
	}
	return r.Reader.Read(b)
}

func (r *raccoonTailReader) Close() error {
	return nil
}

func TestRaccoonDoneReleasesStreamWithoutWaitingForEOF(t *testing.T) {
	wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	const trailer = `data: {"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":1}}` + "\n\n"
	expected := strings.Replace(wire, "data: [DONE]", trailer+"data: [DONE]", 1)
	release := make(chan struct{})
	defer close(release)
	reader := &raccoonTailReader{Reader: strings.NewReader(wire), release: release}
	resp := racoonSSE("")
	resp.Body = reader
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	result, err := svc.streamRawChatCompletions(c, resp, raccoonTestAccount(), RaccoonDefaultModel, RaccoonDefaultModel, RaccoonDefaultModel, nil, nil, time.Now(), 64)
	require.NoError(t, err)
	require.Equal(t, expected, w.Body.String())
	require.Equal(t, 1, result.Usage.OutputTokens)
	require.NotNil(t, result.FirstTokenMs)
}

func TestRaccoonStreamTTFTFallbackOnWhitespaceAndMeteredOnly(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route+"/whitespace-only", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pr, pw := io.Pipe()
				defer func() { _ = pr.Close() }()
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				resp := racoonSSE("")
				resp.Body = pr
				start := time.Now()
				done := make(chan struct{})
				var res *OpenAIForwardResult
				var err error
				go func() {
					defer close(done)
					if route == "chat/completions" {
						res, err = svc.streamRawChatCompletions(c, resp, raccoonTestAccount(), "m", "m", "m", nil, nil, start, 64)
					} else {
						res, err = runConvertedTest(svc, c, resp, raccoonTestAccount(), route, start)
					}
				}()

				time.Sleep(time.Second)
				_, writeErr := io.WriteString(pw, `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}`+"\n\n")
				require.NoError(t, writeErr)
				synctest.Wait()
				time.Sleep(time.Second)
				_, writeErr = io.WriteString(pw, `data: {"choices":[{"index":0,"delta":{"content":"\n"}}]}`+"\n\n")
				require.NoError(t, writeErr)
				synctest.Wait()
				time.Sleep(3 * time.Second)
				_, writeErr = io.WriteString(pw, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`+"\n\ndata: [DONE]\n\n")
				require.NoError(t, writeErr)
				require.NoError(t, pw.Close())
				<-done

				require.NoError(t, err)
				require.NotNil(t, res)
				require.NotNil(t, res.FirstTokenMs)
				require.Equal(t, 2000, *res.FirstTokenMs, "whitespace delta must capture firstDeltaMs at 2s")
				var text strings.Builder
				for line := range strings.SplitSeq(w.Body.String(), "\n") {
					if p, ok := extractOpenAISSEDataLine(line); ok {
						_, _ = text.WriteString(fixtureClientText(route, p))
					}
				}
				require.Equal(t, "\n", text.String(), "leading whitespace content must not be dropped")
			})
		})

		t.Run(route+"/leading-whitespace-before-text", func(t *testing.T) {
			wire := `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"content":"\n\n"}}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}` + "\n\n" +
				"data: [DONE]\n\n"
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			res, err := raccoonFixtureStream(svc, c, racoonSSE(wire), raccoonTestAccount(), route)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.NotNil(t, res.FirstTokenMs)
			var text strings.Builder
			for line := range strings.SplitSeq(w.Body.String(), "\n") {
				if p, ok := extractOpenAISSEDataLine(line); ok {
					_, _ = text.WriteString(fixtureClientText(route, p))
				}
			}
			require.Equal(t, "\n\nhello", text.String())
		})

		t.Run(route+"/metered-only", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pr, pw := io.Pipe()
				defer func() { _ = pr.Close() }()
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				resp := racoonSSE("")
				resp.Body = pr
				start := time.Now()
				done := make(chan struct{})
				var res *OpenAIForwardResult
				var err error
				go func() {
					defer close(done)
					if route == "chat/completions" {
						res, err = svc.streamRawChatCompletions(c, resp, raccoonTestAccount(), "m", "m", "m", nil, nil, start, 64)
					} else {
						res, err = runConvertedTest(svc, c, resp, raccoonTestAccount(), route, start)
					}
				}()

				time.Sleep(2 * time.Second)
				_, writeErr := io.WriteString(pw, `data: {"choices":[{"index":0,"delta":{"role":"assistant","reasoning_details":[{"type":"encrypted","data":"abc"}]}}]}`+"\n\n")
				require.NoError(t, writeErr)
				synctest.Wait()
				time.Sleep(3 * time.Second)
				_, writeErr = io.WriteString(pw, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`+"\n\ndata: [DONE]\n\n")
				require.NoError(t, writeErr)
				require.NoError(t, pw.Close())
				<-done

				require.NoError(t, err)
				require.NotNil(t, res)
				require.NotNil(t, res.FirstTokenMs)
				require.Equal(t, 2000, *res.FirstTokenMs)
			})
		})
	}
}

func TestOpenAICompatBufferedStreamingCapturesFirstTokenMs(t *testing.T) {
	for _, route := range []string{"messages", "chat/completions"} {
		t.Run(route+"/delta-timing", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pr, pw := io.Pipe()
				defer func() { _ = pr.Close() }()
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				resp := racoonSSE("")
				resp.Body = pr
				acct := rawChatCompletionsTestAccount()
				start := time.Now()
				done := make(chan struct{})
				var res *OpenAIForwardResult
				var err error
				go func() {
					defer close(done)
					if route == "messages" {
						res, err = svc.handleAnthropicBufferedStreamingResponse(resp, c, acct, "gpt-5.4", "gpt-5.4", "gpt-5.4", start)
					} else {
						res, err = svc.handleChatBufferedStreamingResponse(resp, c, acct, "gpt-5.4", "gpt-5.4", "gpt-5.4", start)
					}
				}()

				time.Sleep(time.Second)
				_, writeErr := io.WriteString(pw, ": keepalive\n\nevent: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.4\",\"status\":\"in_progress\"}}\n\n")
				require.NoError(t, writeErr)
				synctest.Wait()
				time.Sleep(2 * time.Second)
				_, writeErr = io.WriteString(pw, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n")
				require.NoError(t, writeErr)
				synctest.Wait()
				time.Sleep(3 * time.Second)
				_, writeErr = io.WriteString(pw, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
				require.NoError(t, writeErr)
				require.NoError(t, pw.Close())
				<-done

				require.NoError(t, err)
				require.NotNil(t, res)
				require.False(t, res.Stream)
				require.NotNil(t, res.FirstTokenMs)
				require.Equal(t, 3000, *res.FirstTokenMs)
			})
		})

		t.Run(route+"/completed-only-fallback", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pr, pw := io.Pipe()
				defer func() { _ = pr.Close() }()
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				resp := racoonSSE("")
				resp.Body = pr
				acct := rawChatCompletionsTestAccount()
				start := time.Now()
				done := make(chan struct{})
				var res *OpenAIForwardResult
				var err error
				go func() {
					defer close(done)
					if route == "messages" {
						res, err = svc.handleAnthropicBufferedStreamingResponse(resp, c, acct, "gpt-5.4", "gpt-5.4", "gpt-5.4", start)
					} else {
						res, err = svc.handleChatBufferedStreamingResponse(resp, c, acct, "gpt-5.4", "gpt-5.4", "gpt-5.4", start)
					}
				}()

				time.Sleep(4 * time.Second)
				_, writeErr := io.WriteString(pw, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
				require.NoError(t, writeErr)
				require.NoError(t, pw.Close())
				<-done

				require.NoError(t, err)
				require.NotNil(t, res)
				require.False(t, res.Stream)
				require.NotNil(t, res.FirstTokenMs)
				require.Equal(t, 4000, *res.FirstTokenMs)
			})
		})
	}
}
