//go:build unit

package service

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func raccoonFixtureStream(s *OpenAIGatewayService, c *gin.Context, resp *http.Response, a *Account, route string) (*OpenAIForwardResult, error) {
	if route == "chat/completions" {
		return s.streamRawChatCompletions(c, resp, a, "m", "m", "m", nil, nil, time.Now(), 256)
	}
	return runConvertedTest(s, c, resp, a, route, time.Now())
}

func fixtureClientText(route, p string) string {
	switch route {
	case "chat/completions":
		return gjson.Get(p, "choices.0.delta.content").Str
	case "responses":
		if gjson.Get(p, "type").Str == "response.output_text.delta" {
			return gjson.Get(p, "delta").Str
		}
	case "messages":
		if gjson.Get(p, "delta.type").Str == "text_delta" {
			return gjson.Get(p, "delta.text").Str
		}
	}
	return ""
}

// Reasoning must reach the client before the answer, and the gateway must not
// inject a synthetic text token to fake the first byte.
func TestRaccoonClientReasoningBeforeAnswer(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		for name, signals := range map[string][]string{
			"reasoning":      {`{"reasoning_content":"step"}`},
			"thinking-start": {`{"type":"thinking_start"}`, `{"reasoning_content":"step"}`},
		} {
			t.Run(route+"/"+name, func(t *testing.T) {
				gate := make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, ": ping\n\ndata: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"\"}}]}\n\n")
					for _, signal := range signals {
						_, _ = io.WriteString(w, `data: {"id":"fixture","choices":[{"index":0,"delta":`+signal+`}]}`+"\n\n")
					}
					w.(http.Flusher).Flush()
					<-gate
					_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"answer"}}]}`+"\n\n"+firstDeliveryTail)
				}))
				defer provider.Close()
				result := make(chan error, 1)
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					c, _ := gin.CreateTestContext(w)
					c.Request = r
					resp, e := provider.Client().Get(provider.URL)
					if e != nil {
						result <- e
						return
					}
					defer func() { _ = resp.Body.Close() }()
					_, e = raccoonFixtureStream(&OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}, c, resp, raccoonTestAccount(), route)
					result <- e
				}))
				defer proxy.Close()
				defer release()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				req, e := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL+"/v1/"+route, nil)
				require.NoError(t, e)
				res, e := proxy.Client().Do(req)
				require.NoError(t, e)
				defer func() { _ = res.Body.Close() }()
				scan := bufio.NewScanner(res.Body)
				var frame, text, reason string
				for scan.Scan() {
					line := scan.Text()
					if p, ok := extractOpenAISSEDataLine(line); ok {
						frame = p
					}
					if line != "" {
						continue
					}
					text += fixtureClientText(route, frame)
					switch route {
					case "chat/completions":
						reason += gjson.Get(frame, "choices.0.delta.reasoning_content").Str
					case "responses":
						if gjson.Get(frame, "type").Str == "response.reasoning_summary_text.delta" {
							reason += gjson.Get(frame, "delta").Str
						}
					case "messages":
						if gjson.Get(frame, "delta.type").Str == "thinking_delta" {
							reason += gjson.Get(frame, "delta.thinking").Str
						}
					}
					frame = ""
					if reason == "step" {
						release()
					}
				}
				require.NoError(t, scan.Err())
				require.Equal(t, "step", reason)
				require.Equal(t, "answer", text)
				require.NoError(t, <-result)
			})
		}
	}
}

// Reproduce a consumer stopping at finish_reason and a provider reporting
// cumulative prompt and completion counters in different frames.
func TestRaccoonClientSplitMeter(t *testing.T) {
	const wire = `data: {"choices":[{"delta":{"content":"answer"}}],"usage":{"input_tokens":12,"prompt_cache_hit_tokens":3}}` + "\n\n" + `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n" + `data: {"choices":[],"usage":{"output_tokens":4}}` + "\n\n" + `data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\ndata: [DONE]\n\n"
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
			r, e := raccoonFixtureStream(&OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}, c, racoonSSE(wire), raccoonTestAccount(), route)
			require.NoError(t, e)
			var input, out, cache int64
			var terminal bool
			for line := range strings.SplitSeq(w.Body.String(), "\n") {
				p, ok := extractOpenAISSEDataLine(line)
				if !ok {
					continue
				}
				var u gjson.Result
				switch route {
				case "chat/completions":
					if gjson.Get(p, "choices.0.finish_reason").Str == "" {
						continue
					}
					u = gjson.Get(p, "usage")
					input = u.Get("prompt_tokens").Int()
					out = u.Get("completion_tokens").Int()
					cache = u.Get("prompt_tokens_details.cached_tokens").Int()
				case "responses":
					if gjson.Get(p, "type").Str != "response.completed" {
						continue
					}
					u = gjson.Get(p, "response.usage")
					input = u.Get("input_tokens").Int()
					out = u.Get("output_tokens").Int()
					cache = u.Get("input_tokens_details.cached_tokens").Int()
				case "messages":
					if gjson.Get(p, "type").Str != "message_delta" {
						continue
					}
					u = gjson.Get(p, "usage")
					cache = u.Get("cache_read_input_tokens").Int()
					input = u.Get("input_tokens").Int() + cache
					out = u.Get("output_tokens").Int()
				}
				terminal = true
				break
			}
			require.True(t, terminal)
			require.Equal(t, [3]int64{12, 4, 3}, [3]int64{input, out, cache}, "first terminal frame must already carry the real meter")
			require.Equal(t, [3]int{12, 4, 3}, [3]int{r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.CacheReadInputTokens})
		})
	}
}

// Preserve the old byte-level framing assertions after independently checking
// the role-only opener. It must not inject synthetic text.
func withoutRaccoonLead(t *testing.T, a *Account, wire string) string {
	t.Helper()
	if !a.IsRaccoon() {
		return wire
	}
	first, rest, ok := strings.Cut(wire, "\n\n")
	require.True(t, ok)
	p, ok := extractOpenAISSEDataLine(first)
	require.True(t, ok)
	require.Equal(t, "assistant", gjson.Get(p, "choices.0.delta.role").Str)
	require.False(t, gjson.Get(p, "choices.0.delta.content").Exists())
	require.False(t, gjson.Get(p, "usage").Exists())
	return rest
}

func TestRaccoonBufferedEmptyUsesSchedulerWithoutWriting(t *testing.T) {
	for _, ingress := range routingMatrixIngresses() {
		if ingress.name == "chat_responses_shape" {
			continue
		}
		t.Run(ingress.name, func(t *testing.T) {
			reply := `{"choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"input_tokens":43,"output_tokens":0}}`
			req := bytes.ReplaceAll(routingMatrixCase{ingress: ingress, model: RaccoonDefaultModel}.body(), []byte(`"stream":true`), []byte(`"stream":false`))
			c := adaptiveProtocolTestContext(ingress.path, req)
			u := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
			err := ingress.forward(s, c, raccoonTestAccount(), req)
			var retry *UpstreamFailoverError
			require.ErrorAs(t, err, &retry)
			require.Equal(t, RaccoonEmptyOutputReason, retry.Reason)
			require.False(t, c.Writer.Written())
			require.True(t, retry.ShouldRetryNextAccount())
		})
	}
}

func TestRaccoonNoDuplicateRoleOpenerBeforeThinkingStart(t *testing.T) {
	wire := `: ping` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n" +
		`data: {"id":"fixture","choices":[{"index":0,"delta":{"type":"thinking_start"}}]}` + "\n\n" +
		`data: {"id":"fixture","choices":[{"index":0,"delta":{"reasoning_content":"step"}}]}` + "\n\n" +
		`data: {"id":"fixture","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":3}}` + "\n\n" +
		"data: [DONE]\n\n"

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	res, err := svc.streamRawChatCompletions(c, racoonSSE(wire), raccoonTestAccount(), "m", "m", "m", nil, nil, time.Now(), 64)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.FirstTokenMs)
	require.Equal(t, 9, res.Usage.InputTokens)
	require.Equal(t, 3, res.Usage.OutputTokens)

	roleFrames := 0
	var reasoning, content strings.Builder
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		payload, ok := extractOpenAISSEDataLine(line)
		if !ok || strings.TrimSpace(payload) == "[DONE]" {
			continue
		}
		if gjson.Get(payload, "choices.0.delta.role").Str == "assistant" {
			roleFrames++
		}
		_, _ = reasoning.WriteString(gjson.Get(payload, "choices.0.delta.reasoning_content").Str)
		_, _ = content.WriteString(gjson.Get(payload, "choices.0.delta.content").Str)
	}
	require.Equal(t, 1, roleFrames, "role opener must not be duplicated when role precedes thinking_start: %s", w.Body.String())
	require.Equal(t, "step", reasoning.String())
	require.Equal(t, "answer", content.String())
}
