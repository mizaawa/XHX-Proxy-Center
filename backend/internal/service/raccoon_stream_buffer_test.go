//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestReadRaccoonBufferedChatResponseSSEBasicAndFirstTokenMs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pr.Close() }()
		defer func() { _ = pw.Close() }()

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/event-stream"},
				"x-request-id": []string{"req-buf-1"},
			},
			Body: pr,
		}
		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		a := raccoonTestAccount()
		start := time.Now()

		var res *raccoonBufferedChatResult
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			res, err = s.readRaccoonBufferedChatResponse(c, resp, a, "mapped-model", start, writeChatCompletionsError)
		}()

		time.Sleep(120 * time.Millisecond)
		_, wErr := io.WriteString(pw, ": keepalive\n\ndata: {\"id\":\"chatcmpl-42\",\"created\":1700000000,\"model\":\"echo-model\",\"system_fingerprint\":\"fp_1\",\"service_tier\":\"priority\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		require.NoError(t, wErr)
		synctest.Wait()

		time.Sleep(80 * time.Millisecond)
		_, wErr = io.WriteString(pw, "data: {\"id\":\"chatcmpl-42\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n")
		require.NoError(t, wErr)
		synctest.Wait()

		time.Sleep(300 * time.Millisecond)
		_, wErr = io.WriteString(pw, "data: {\"id\":\"chatcmpl-42\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"id\":\"chatcmpl-42\",\"choices\":[],\"usage\":{\"prompt_tokens\":7500,\"completion_tokens\":12,\"total_tokens\":7512,\"prompt_tokens_details\":{\"cached_tokens\":5000}}}\n\n"+
			"data: [DONE]\n\n")
		require.NoError(t, wErr)
		_ = pw.Close()

		<-done
		require.NoError(t, err)
		require.NotNil(t, res)
		require.NotNil(t, res.FirstDataMs)
		require.Equal(t, 120, *res.FirstDataMs)
		require.NotNil(t, res.FirstTokenMs)
		require.Equal(t, 200, *res.FirstTokenMs)
		require.Equal(t, OpenAIUsage{InputTokens: 7500, OutputTokens: 12, CacheReadInputTokens: 5000}, res.Usage)
		require.Equal(t, "echo-model", observedUpstreamResponseModel(c))
		require.Equal(t, "priority", observedUpstreamResponseServiceTier(c))
		require.Equal(t, http.NoBody, resp.Body, "body must be handed to connection reuse drain on [DONE]")

		require.NotNil(t, res.Response)
		require.Equal(t, "chatcmpl-42", res.Response.ID)
		require.Equal(t, "chat.completion", res.Response.Object)
		require.EqualValues(t, 1700000000, res.Response.Created)
		require.Equal(t, "echo-model", res.Response.Model)
		require.Equal(t, "fp_1", res.Response.SystemFingerprint)
		require.Equal(t, "priority", res.Response.ServiceTier)
		require.Len(t, res.Response.Choices, 1)
		require.Equal(t, "assistant", res.Response.Choices[0].Message.Role)
		require.Equal(t, "stop", res.Response.Choices[0].FinishReason)
		var content string
		require.NoError(t, json.Unmarshal(res.Response.Choices[0].Message.Content, &content))
		require.Equal(t, "Hello world", content)
		require.NotNil(t, res.Response.Usage)
		require.Equal(t, 7500, res.Response.Usage.PromptTokens)
		require.Equal(t, 12, res.Response.Usage.CompletionTokens)
		require.Equal(t, 5000, res.Response.Usage.PromptTokensDetails.CachedTokens)

		require.Equal(t, "chat.completion", gjson.GetBytes(res.RawJSON, "object").Str)
		require.Equal(t, "Hello world", gjson.GetBytes(res.RawJSON, "choices.0.message.content").Str)
		require.EqualValues(t, 5000, gjson.GetBytes(res.RawJSON, "usage.prompt_tokens_details.cached_tokens").Int())
	})
}

func TestReadRaccoonBufferedChatResponseReconstructsComplexFields(t *testing.T) {
	wire := strings.Join([]string{
		// Choice 1 arrives before choice 0; tool call 1 arrives before tool call 0.
		`data: {"id":"cmpl-complex","model":"m","choices":[{"index":1,"delta":{"thought":"second choice thought","content":[{"type":"output_text","output_text":"alt"}]}}]}`,
		`data: {"id":"cmpl-complex","choices":[{"index":0,"delta":{"thinking_content":"step 1; "}}]}`,
		`data: {"id":"cmpl-complex","choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"step 2"}]}}]}`,
		`data: {"id":"cmpl-complex","choices":[{"index":0,"delta":{"refusal":"partial refusal","annotations":[{"type":"url_citation","url_citation":{"url":"https://example.com","title":"Example","start_index":0,"end_index":7}}]}}]}`,
		`data: {"id":"cmpl-complex","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"beta","arguments":"{\"b\":"}}]}}]}`,
		`data: {"id":"cmpl-complex","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"alpha","arguments":"{\"a\":1}"}},{"index":1,"function":{"arguments":"2}"}}]}}]}`,
		`data: {"id":"cmpl-complex","choices":[{"index":0,"delta":{"function_call":{"name":"legacy","arguments":"{\"k\":"}}}]}`,
		`data: {"id":"cmpl-complex","choices":[{"index":0,"delta":{"function_call":{"arguments":"\"v\"}"}},"finish_reason":"tool_calls"},{"index":1,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":25}}}`,
		`data: {"choices":[],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":0}}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.FirstTokenMs)
	require.Equal(t, OpenAIUsage{InputTokens: 100, OutputTokens: 25, CacheReadInputTokens: 40}, res.Usage)

	require.Len(t, res.Response.Choices, 2)
	c0 := res.Response.Choices[0]
	require.Equal(t, 0, c0.Index)
	require.Equal(t, "assistant", c0.Message.Role)
	require.Equal(t, "step 1; step 2", c0.Message.ReasoningContent)
	require.Equal(t, "partial refusal", c0.Message.Refusal)
	require.Equal(t, "tool_calls", c0.FinishReason)
	require.Equal(t, json.RawMessage("null"), c0.Message.Content)
	require.Len(t, c0.Message.Annotations, 1)
	require.Equal(t, "https://example.com", c0.Message.Annotations[0].URLCitation.URL)
	require.Len(t, c0.Message.ToolCalls, 2)
	require.Nil(t, c0.Message.ToolCalls[0].Index)
	require.Equal(t, "call_a", c0.Message.ToolCalls[0].ID)
	require.Equal(t, "function", c0.Message.ToolCalls[0].Type)
	require.Equal(t, "alpha", c0.Message.ToolCalls[0].Function.Name)
	require.Equal(t, `{"a":1}`, c0.Message.ToolCalls[0].Function.Arguments)
	require.Nil(t, c0.Message.ToolCalls[1].Index)
	require.Equal(t, "call_b", c0.Message.ToolCalls[1].ID)
	require.Equal(t, "beta", c0.Message.ToolCalls[1].Function.Name)
	require.Equal(t, `{"b":2}`, c0.Message.ToolCalls[1].Function.Arguments)
	require.NotNil(t, c0.Message.FunctionCall)
	require.Equal(t, "legacy", c0.Message.FunctionCall.Name)
	require.Equal(t, `{"k":"v"}`, c0.Message.FunctionCall.Arguments)

	c1 := res.Response.Choices[1]
	require.Equal(t, 1, c1.Index)
	require.Equal(t, "second choice thought", c1.Message.ReasoningContent)
	var c1Text string
	require.NoError(t, json.Unmarshal(c1.Message.Content, &c1Text))
	require.Equal(t, "alt", c1Text)
	require.Equal(t, "stop", c1.FinishReason)
}

func TestReadRaccoonBufferedChatResponseFirstTokenFallbacksAndEstimates(t *testing.T) {
	t.Run("whitespace-only metered reply falls back to firstDeltaMs", func(t *testing.T) {
		wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\\n\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1}}\n\n" +
			"data: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.NoError(t, err)
		require.NotNil(t, res.FirstTokenMs)
		require.Equal(t, 1, res.Usage.OutputTokens)
	})

	t.Run("metered-only completion falls back to firstDataMs", func(t *testing.T) {
		wire := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":3}}\n\n" +
			"data: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.NoError(t, err)
		require.NotNil(t, res.FirstTokenMs)
		require.Equal(t, 3, res.Usage.OutputTokens)
	})

	t.Run("content_filter with zero tokens keeps FirstTokenMs nil", func(t *testing.T) {
		wire := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"content_filter\"}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0}}\n\n" +
			"data: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.NoError(t, err)
		require.Nil(t, res.FirstTokenMs)
	})

	t.Run("missing provider usage bills bounded estimate and marks client usage", func(t *testing.T) {
		wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture answer\"},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.NoError(t, err)
		require.Positive(t, res.Usage.OutputTokens)
		require.NotNil(t, res.Response.Usage)
		require.True(t, res.Response.Usage.OutputTokensEstimated)
		require.Positive(t, res.Response.Usage.CompletionTokens)
		require.True(t, gjson.GetBytes(res.RawJSON, "usage."+apicompat.OutputTokensEstimatedField).Bool())
		require.NotNil(t, res.FirstTokenMs)
	})
}

func TestReadRaccoonBufferedChatResponseFailoverAndErrors(t *testing.T) {
	failoverCases := []struct {
		name    string
		wire    string
		readErr error
	}{
		{"empty completion", "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", nil},
		{"truncated partial text before DONE", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n", nil},
		{"unexpected EOF mid-stream", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n", io.ErrUnexpectedEOF},
		{"empty SSE body", "", nil},
	}
	for _, tc := range failoverCases {
		t.Run("failover/"+tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			resp := racoonSSE(tc.wire)
			if tc.readErr != nil {
				resp.Body = &openAIChatStreamReadErrorCloser{payload: []byte(tc.wire), err: tc.readErr}
			}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			res, err := s.readRaccoonBufferedChatResponse(c, resp, raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
			require.Nil(t, res)
			var retry *UpstreamFailoverError
			require.ErrorAs(t, err, &retry)
			require.Equal(t, RaccoonEmptyOutputReason, retry.Reason)
			require.False(t, c.Writer.Written())
		})
	}

	t.Run("failover/idle timeout before completion", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pr, pw := io.Pipe()
			defer func() { _ = pr.Close() }()
			defer func() { _ = pw.Close() }()

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			cfg := rawChatCompletionsTestConfig()
			cfg.Gateway.StreamDataIntervalTimeout = 2
			s := &OpenAIGatewayService{cfg: cfg}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       pr,
			}

			var res *raccoonBufferedChatResult
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				res, err = s.readRaccoonBufferedChatResponse(c, resp, raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
			}()

			time.Sleep(3 * time.Second)
			<-done
			require.Nil(t, res)
			var retry *UpstreamFailoverError
			require.ErrorAs(t, err, &retry)
			require.Equal(t, RaccoonEmptyOutputReason, retry.Reason)
			require.False(t, c.Writer.Written())
		})
	})

	t.Run("inline error does not failover and sanitizes upstream detail", func(t *testing.T) {
		wire := "data: {\"error\":{\"message\":\"secret upstream detail\"}}\n\ndata: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.Nil(t, res)
		require.Error(t, err)
		var retry *UpstreamFailoverError
		require.False(t, errors.As(err, &retry))
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.NotContains(t, rec.Body.String(), "secret upstream detail")
	})

	t.Run("named SSE error event does not failover and sanitizes detail", func(t *testing.T) {
		wire := "event: error\ndata: {\"message\":\"internal failure\"}\n\ndata: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.Nil(t, res)
		require.Error(t, err)
		var retry *UpstreamFailoverError
		require.False(t, errors.As(err, &retry))
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.NotContains(t, rec.Body.String(), "internal failure")
	})

	t.Run("invalid tool arguments does not failover", func(t *testing.T) {
		wire := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"fn","arguments":"{broken"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.Nil(t, res)
		require.Error(t, err)
		var retry *UpstreamFailoverError
		require.False(t, errors.As(err, &retry))
		require.Equal(t, http.StatusBadGateway, rec.Code)
	})

	t.Run("client context cancel returns context error without writing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)

		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.Nil(t, res)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, c.Writer.Written())
	})

	t.Run("oversized SSE response returns ErrUpstreamResponseBodyTooLarge", func(t *testing.T) {
		cfg := rawChatCompletionsTestConfig()
		cfg.Gateway.UpstreamResponseReadMaxBytes = 64
		s := &OpenAIGatewayService{cfg: cfg}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		wire := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("a", 128) + `"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
		res, err := s.readRaccoonBufferedChatResponse(c, racoonSSE(wire), raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.Nil(t, res)
		require.ErrorIs(t, err, ErrUpstreamResponseBodyTooLarge)
		require.Equal(t, http.StatusBadGateway, rec.Code)
	})
}

func TestReadRaccoonBufferedChatResponseJSONFallbackAndAutoDetection(t *testing.T) {
	const jsonBody = `{"id":"json-1","model":"echo-json","choices":[{"index":0,"message":{"role":"assistant","content":"plain json"},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":4,"total_tokens":19}}`

	for _, ct := range []string{"application/json", "text/event-stream", ""} {
		t.Run("json-fallback/ct="+ct, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader("  \n" + jsonBody)),
			}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			res, err := s.readRaccoonBufferedChatResponse(c, resp, raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.NotNil(t, res.FirstTokenMs)
			require.GreaterOrEqual(t, *res.FirstTokenMs, 0)
			require.Equal(t, OpenAIUsage{InputTokens: 15, OutputTokens: 4}, res.Usage)
			require.Equal(t, "echo-json", observedUpstreamResponseModel(c))
			require.Equal(t, "json-1", res.Response.ID)
			require.JSONEq(t, jsonBody, string(res.RawJSON))
		})
	}

	t.Run("sse auto-detected without text/event-stream header", func(t *testing.T) {
		wire := "data: {\"id\":\"auto-sse\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"detected\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(wire)),
		}
		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, resp, raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.NotNil(t, res.FirstTokenMs)
		require.Equal(t, OpenAIUsage{InputTokens: 8, OutputTokens: 2}, res.Usage)
		require.Equal(t, "detected", gjson.GetBytes(res.RawJSON, "choices.0.message.content").Str)
	})

	t.Run("empty JSON completion fails over without writing", func(t *testing.T) {
		emptyJSON := `{"choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":0}}`
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(emptyJSON)),
		}
		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		res, err := s.readRaccoonBufferedChatResponse(c, resp, raccoonTestAccount(), "m", time.Now(), writeChatCompletionsError)
		require.Nil(t, res)
		var retry *UpstreamFailoverError
		require.ErrorAs(t, err, &retry)
		require.Equal(t, RaccoonEmptyOutputReason, retry.Reason)
		require.False(t, c.Writer.Written())
	})
}
