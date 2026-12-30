//go:build unit

package service

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func simulatedResponse(contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":         []string{contentType},
			"X-Sub2api-Usage-Mode": []string{"simulated"},
			"X-Request-Id":         []string{"req-fixture"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func TestSimulatedUsageSanitizerReconstructsAnthropicAndClearsCache(t *testing.T) {
	body := `{"type":"message_start","message":{"id":"msg","usage":{"input_tokens":3,"cache_creation_input_tokens":1100,"cache_read_input_tokens":8900,"cache_creation":{"ephemeral_5m_input_tokens":1100,"ephemeral_1h_input_tokens":0},"output_tokens":1}}}`
	resp := simulatedResponse("text/event-stream", "event: message_start\ndata: "+body+"\n\n")
	resp = wrapSimulatedUsageResponse(resp)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	out := string(raw)
	require.Contains(t, out, "event: message_start")
	usage := gjson.Get(out, "message.usage")
	require.EqualValues(t, 10003, usage.Get("input_tokens").Int())
	require.EqualValues(t, 0, usage.Get("cache_creation_input_tokens").Int())
	require.EqualValues(t, 0, usage.Get("cache_read_input_tokens").Int())
	require.EqualValues(t, 0, usage.Get("cache_creation.ephemeral_5m_input_tokens").Int())
	require.EqualValues(t, 1, usage.Get("output_tokens").Int())
}

func TestSimulatedUsageSanitizerClearsChatAndResponsesCacheDetails(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		body := `{"id":"c","choices":[{"index":0,"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4381,"completion_tokens":13,"total_tokens":4394,"prompt_tokens_details":{"cached_tokens":3,"cache_write_tokens":4378,"cache_creation_tokens":4378,"cache_write_tokens_details":{"ttl_30m_tokens":4378,"ttl_12h_tokens":0}},"prompt_cache_hit_tokens":3,"prompt_cache_miss_tokens":3}}`
		resp := wrapSimulatedUsageResponse(simulatedResponse("application/json", body))
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		usage := gjson.GetBytes(raw, "usage")
		require.EqualValues(t, 4381, usage.Get("prompt_tokens").Int())
		require.EqualValues(t, 13, usage.Get("completion_tokens").Int())
		require.EqualValues(t, 0, usage.Get("prompt_tokens_details.cached_tokens").Int())
		require.EqualValues(t, 0, usage.Get("prompt_tokens_details.cache_write_tokens").Int())
		require.EqualValues(t, 0, usage.Get("prompt_tokens_details.cache_creation_tokens").Int())
		require.EqualValues(t, 0, usage.Get("prompt_tokens_details.cache_write_tokens_details.ttl_30m_tokens").Int())
		require.EqualValues(t, 4381, usage.Get("prompt_cache_miss_tokens").Int())
		require.Equal(t, "ok", gjson.GetBytes(raw, "choices.0.message.content").String())
	})
	t.Run("responses", func(t *testing.T) {
		body := `{"type":"response.completed","response":{"id":"r","output":[],"usage":{"input_tokens":500,"output_tokens":20,"total_tokens":520,"input_tokens_details":{"cached_tokens":400,"cache_write_tokens":99,"cache_write_tokens_details":{"ttl_30m_tokens":99,"ttl_12h_tokens":0}}}}}`
		resp := wrapSimulatedUsageResponse(simulatedResponse("application/json", body))
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		usage := gjson.GetBytes(raw, "response.usage")
		require.EqualValues(t, 500, usage.Get("input_tokens").Int())
		require.EqualValues(t, 0, usage.Get("input_tokens_details.cached_tokens").Int())
		require.EqualValues(t, 0, usage.Get("input_tokens_details.cache_write_tokens").Int())
		require.EqualValues(t, 0, usage.Get("input_tokens_details.cache_write_tokens_details.ttl_30m_tokens").Int())
	})
}

func TestSimulatedUsageSanitizerIgnoresUnmarkedResponses(t *testing.T) {
	body := `{"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":3}}}`
	resp := simulatedResponse("application/json", body)
	resp.Header.Del("X-Sub2api-Usage-Mode")
	resp = wrapSimulatedUsageResponse(resp)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(raw))
}

func TestSimulatedUsageSanitizerStreamsSSEChunks(t *testing.T) {
	wire := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":80,\"cache_write_tokens\":15}}}\n\n" +
		"data: [DONE]\n\n"
	resp := wrapSimulatedUsageResponse(simulatedResponse("text/event-stream; charset=utf-8", wire))
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 3)
	usage := gjson.Get(lines[0], "usage")
	require.EqualValues(t, 100, usage.Get("prompt_tokens").Int())
	require.EqualValues(t, 0, usage.Get("prompt_tokens_details.cached_tokens").Int())
	require.EqualValues(t, 0, usage.Get("prompt_tokens_details.cache_write_tokens").Int())
	require.Equal(t, "data: [DONE]", lines[2])
}
