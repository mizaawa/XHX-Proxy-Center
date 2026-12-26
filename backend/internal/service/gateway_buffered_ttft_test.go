//go:build unit

package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type bufferedTTFTCase struct {
	name string
	call func(resp *http.Response, c *gin.Context, startTime time.Time) (*ForwardResult, error)
}

func anthropicBufferedTTFTHandlers() []bufferedTTFTCase {
	return []bufferedTTFTCase{
		{
			name: "chat_completions",
			call: func(resp *http.Response, c *gin.Context, startTime time.Time) (*ForwardResult, error) {
				return (&GatewayService{}).handleCCBufferedFromAnthropic(
					resp, c, "claude-sonnet-4-5", "claude-sonnet-4-5", nil, startTime,
				)
			},
		},
		{
			name: "responses",
			call: func(resp *http.Response, c *gin.Context, startTime time.Time) (*ForwardResult, error) {
				return (&GatewayService{}).handleResponsesBufferedStreamingResponse(
					resp, c, "claude-sonnet-4-5", "claude-sonnet-4-5", nil, startTime, apicompat.ResponsesClientToolMapping{},
				)
			},
		},
	}
}

func TestGatewayBufferedTTFT_IgnoresLeadingCommentsAndPingsAndCapturesFirstOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range anthropicBufferedTTFTHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/test", nil)

			reader, upstream := io.Pipe()
			t.Cleanup(func() {
				_ = upstream.Close()
				_ = reader.Close()
			})

			startTime := time.Now()
			type outcome struct {
				result *ForwardResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": []string{"text/event-stream"},
						"x-request-id": []string{"req_buffered_ttft"},
					},
					Body: reader,
				}
				res, err := tc.call(resp, c, startTime)
				done <- outcome{result: res, err: err}
			}()

			writeFrame := func(raw string) {
				t.Helper()
				_, err := io.WriteString(upstream, raw)
				require.NoError(t, err)
			}

			// Leading SSE comments and ping frames must not trigger TTFT.
			writeFrame(": keepalive\n\n")
			writeFrame("event: ping\ndata: {\"type\":\"ping\"}\n\n")
			writeFrame("event:ping\ndata:{\"type\":\"ping\"}\n\n")
			time.Sleep(35 * time.Millisecond)

			// Metadata and empty placeholder block/delta must not prematurely lock TTFT.
			writeFrame("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ttft\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":12}}}\n\n")
			writeFrame("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			writeFrame("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"\"}}\n\n")
			time.Sleep(35 * time.Millisecond)

			minTTFT := time.Since(startTime)
			writeFrame("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
			// Synchronous pipe write returns only after the handler has scanned and observed the delta above.
			writeFrame("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			maxTTFT := time.Since(startTime)

			time.Sleep(45 * time.Millisecond)
			writeFrame("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
			writeFrame("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			require.NoError(t, upstream.Close())

			var got outcome
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("buffered handler did not complete after upstream EOF")
			}

			require.NoError(t, got.err)
			require.NotNil(t, got.result)
			require.False(t, got.result.Stream)
			require.Equal(t, 12, got.result.Usage.InputTokens)
			require.Equal(t, 5, got.result.Usage.OutputTokens)
			require.NotNil(t, got.result.FirstTokenMs)
			require.GreaterOrEqual(t, *got.result.FirstTokenMs, int(minTTFT.Milliseconds()))
			require.LessOrEqual(t, *got.result.FirstTokenMs, int(maxTTFT.Milliseconds()))
			require.Less(t, int64(*got.result.FirstTokenMs), got.result.Duration.Milliseconds())

			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, "application/json; charset=utf-8", recorder.Header().Get("Content-Type"))
			require.Contains(t, recorder.Body.String(), "hello")
			require.True(t, json.Valid(recorder.Body.Bytes()))
		})
	}
}

func TestGatewayBufferedTTFT_ToolUseContentBlockStartCapturesFirstToken(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range anthropicBufferedTTFTHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/test", nil)

			reader, upstream := io.Pipe()
			t.Cleanup(func() {
				_ = upstream.Close()
				_ = reader.Close()
			})

			startTime := time.Now()
			type outcome struct {
				result *ForwardResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       reader,
				}
				res, err := tc.call(resp, c, startTime)
				done <- outcome{result: res, err: err}
			}()

			writeFrame := func(raw string) {
				t.Helper()
				_, err := io.WriteString(upstream, raw)
				require.NoError(t, err)
			}

			writeFrame("event: ping\ndata: {\"type\":\"ping\"}\n\n")
			writeFrame("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_tool\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":20}}}\n\n")
			time.Sleep(35 * time.Millisecond)

			minTTFT := time.Since(startTime)
			writeFrame("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"get_weather\",\"input\":{}}}\n\n")
			writeFrame("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			maxTTFT := time.Since(startTime)

			time.Sleep(45 * time.Millisecond)
			writeFrame("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":9}}\n\n")
			writeFrame("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			require.NoError(t, upstream.Close())

			var got outcome
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("buffered handler did not complete after upstream EOF")
			}

			require.NoError(t, got.err)
			require.NotNil(t, got.result)
			require.False(t, got.result.Stream)
			require.NotNil(t, got.result.FirstTokenMs)
			require.GreaterOrEqual(t, *got.result.FirstTokenMs, int(minTTFT.Milliseconds()))
			require.LessOrEqual(t, *got.result.FirstTokenMs, int(maxTTFT.Milliseconds()))
			require.Less(t, int64(*got.result.FirstTokenMs), got.result.Duration.Milliseconds())
		})
	}
}

func TestGatewayBufferedTTFT_ThinkingDeltaCapturesFirstToken(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range anthropicBufferedTTFTHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/test", nil)

			reader, upstream := io.Pipe()
			t.Cleanup(func() {
				_ = upstream.Close()
				_ = reader.Close()
			})

			startTime := time.Now()
			type outcome struct {
				result *ForwardResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       reader,
				}
				res, err := tc.call(resp, c, startTime)
				done <- outcome{result: res, err: err}
			}()

			writeFrame := func(raw string) {
				t.Helper()
				_, err := io.WriteString(upstream, raw)
				require.NoError(t, err)
			}

			writeFrame("event: ping\ndata: {\"type\":\"ping\"}\n\n")
			writeFrame("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_think\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":15}}}\n\n")
			writeFrame("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
			time.Sleep(35 * time.Millisecond)

			minTTFT := time.Since(startTime)
			writeFrame("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"step 1\"}}\n\n")
			writeFrame("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			maxTTFT := time.Since(startTime)

			time.Sleep(45 * time.Millisecond)
			writeFrame("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			writeFrame("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"42\"}}\n\n")
			writeFrame("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
			writeFrame("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\n")
			writeFrame("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			require.NoError(t, upstream.Close())

			var got outcome
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("buffered handler did not complete after upstream EOF")
			}

			require.NoError(t, got.err)
			require.NotNil(t, got.result)
			require.False(t, got.result.Stream)
			require.NotNil(t, got.result.FirstTokenMs)
			require.GreaterOrEqual(t, *got.result.FirstTokenMs, int(minTTFT.Milliseconds()))
			require.LessOrEqual(t, *got.result.FirstTokenMs, int(maxTTFT.Milliseconds()))
			require.Less(t, int64(*got.result.FirstTokenMs), got.result.Duration.Milliseconds())
		})
	}
}

func TestGatewayBufferedTTFT_FallbackToMessageStartWhenCompletedWithOutputTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range anthropicBufferedTTFTHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/test", nil)

			reader, upstream := io.Pipe()
			t.Cleanup(func() {
				_ = upstream.Close()
				_ = reader.Close()
			})

			startTime := time.Now()
			type outcome struct {
				result *ForwardResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       reader,
				}
				res, err := tc.call(resp, c, startTime)
				done <- outcome{result: res, err: err}
			}()

			writeFrame := func(raw string) {
				t.Helper()
				_, err := io.WriteString(upstream, raw)
				require.NoError(t, err)
			}

			writeFrame("event: ping\ndata: {\"type\":\"ping\"}\n\n")
			time.Sleep(35 * time.Millisecond)

			minTTFT := time.Since(startTime)
			writeFrame("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_fallback\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":10}}}\n\n")
			writeFrame("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			maxTTFT := time.Since(startTime)

			time.Sleep(45 * time.Millisecond)
			writeFrame("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			require.NoError(t, upstream.Close())

			var got outcome
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("buffered handler did not complete after upstream EOF")
			}

			require.NoError(t, got.err)
			require.NotNil(t, got.result)
			require.False(t, got.result.Stream)
			require.NotNil(t, got.result.FirstTokenMs)
			require.GreaterOrEqual(t, *got.result.FirstTokenMs, int(minTTFT.Milliseconds()))
			require.LessOrEqual(t, *got.result.FirstTokenMs, int(maxTTFT.Milliseconds()))
			require.Less(t, int64(*got.result.FirstTokenMs), got.result.Duration.Milliseconds())
		})
	}
}

func TestGatewayBufferedTTFT_ZeroOutputAndNoContentLeavesFirstTokenNil(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stream := "" +
		"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_empty\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":10}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":0}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

	for _, tc := range anthropicBufferedTTFTHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/test", nil)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(stream)),
			}

			result, err := tc.call(resp, c, time.Now().Add(-50*time.Millisecond))
			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.Stream)
			require.Nil(t, result.FirstTokenMs)
		})
	}
}

func TestGatewayBufferedTTFT_StreamErrorAfterPingLeavesFirstTokenNil(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stream := "" +
		": keepalive\n\n" +
		"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"upstream overloaded\"}}\n\n"

	for _, tc := range anthropicBufferedTTFTHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/test", nil)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(stream)),
			}

			result, err := tc.call(resp, c, time.Now().Add(-50*time.Millisecond))
			require.Error(t, err)
			require.NotNil(t, result)
			require.False(t, result.Stream)
			require.Nil(t, result.FirstTokenMs)
		})
	}
}

func TestGatewayBufferedTTFT_MidStreamFailurePreservesObservedFirstToken(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stream := "" +
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_partial\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":10}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"

	for _, tc := range anthropicBufferedTTFTHandlers() {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/test", nil)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(stream)),
			}

			result, err := tc.call(resp, c, time.Now().Add(-50*time.Millisecond))
			require.Error(t, err)
			require.NotNil(t, result)
			require.False(t, result.Stream)
			require.NotNil(t, result.FirstTokenMs)
			require.GreaterOrEqual(t, *result.FirstTokenMs, 40)
		})
	}
}
