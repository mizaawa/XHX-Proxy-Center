//go:build unit

package service

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func runRaccoonMeterFixture(t *testing.T, route, body string, stream bool) (*OpenAIForwardResult, string, error) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
	s, a, resp := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}, raccoonTestAccount(), racoonSSE(body)
	var result *OpenAIForwardResult
	var err error
	if stream {
		result, err = raccoonFixtureStream(s, c, resp, a, route)
	} else {
		resp.Header.Set("Content-Type", "application/json")
		switch route {
		case "chat/completions":
			result, err = s.bufferRawChatCompletions(c, resp, a, "m", "m", "m", nil, nil, time.Now())
		case "responses":
			result, err = s.bufferChatCompletionsAsResponses(c, resp, a, "m", nil, nil, false, nil, "m", "m", nil, nil, time.Now())
		case "messages":
			result, err = s.bufferChatCompletionsAsAnthropic(c, resp, a, "m", "m", "m", nil, nil, time.Now())
		default:
			t.Fatal("unknown route", route)
		}
	}
	return result, w.Body.String(), err
}

// Read the actual terminal wire records, including both Chat conventions. Run
// the same bytes through the accounting readers used by a second gateway.
func raccoonTerminalMeters(t *testing.T, route, wire string, stream bool) ([]gjson.Result, OpenAIUsage) {
	t.Helper()
	var hop OpenAIUsage
	if !stream {
		if route == "messages" {
			u := parseClaudeUsageFromResponseBody([]byte(wire))
			hop.InputTokens, hop.OutputTokens, hop.CacheReadInputTokens = u.InputTokens+u.CacheReadInputTokens, u.OutputTokens, u.CacheReadInputTokens
		} else {
			var ok bool
			hop, ok = extractOpenAIUsageFromJSONBytes([]byte(wire))
			require.True(t, ok)
		}
		return []gjson.Result{gjson.Get(wire, "usage")}, hop
	}
	var meters []gjson.Result
	var claude, pass ClaudeUsage
	for line := range strings.SplitSeq(wire, "\n") {
		p, ok := extractOpenAISSEDataLine(line)
		if !ok {
			continue
		}
		switch route {
		case "messages":
			(&GatewayService{}).parseSSEUsage(p, &claude)
			parseSSEUsagePassthrough(p, &pass)
			if gjson.Get(p, "type").Str == "message_delta" {
				meters = append(meters, gjson.Get(p, "usage"))
			}
		case "responses":
			(&OpenAIGatewayService{}).parseSSEUsage(p, &hop)
			if gjson.Get(p, "type").Str == "response.completed" {
				meters = append(meters, gjson.Get(p, "response.usage"))
			}
		case "chat/completions":
			if u := extractCCStreamUsage(p); u != nil {
				hop = *u
			}
			if gjson.Get(p, "choices.0.finish_reason").Str != "" || isOpenAIChatUsageOnlyStreamChunk(p) {
				meters = append(meters, gjson.Get(p, "usage"))
			}
		}
	}
	if route == "messages" {
		require.Equal(t, claude.OutputTokens, pass.OutputTokens)
		require.Equal(t, claude.CacheReadInputTokens, pass.CacheReadInputTokens)
		hop.InputTokens, hop.OutputTokens, hop.CacheReadInputTokens = claude.InputTokens+claude.CacheReadInputTokens, claude.OutputTokens, claude.CacheReadInputTokens
	}
	return meters, hop
}

func TestRaccoonClientAndLedgerOutput(t *testing.T) {
	const answer = `{"content":"fixture answer"}`
	const tool = `{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`
	const prompt = `{"input_tokens":12,"prompt_cache_hit_tokens":3}`
	const zero = `{"prompt_tokens":12,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":3}}`
	const total = `{"input_tokens":12,"total_tokens":16,"input_tokens_details":{"cached_tokens":3}}`
	const real = `{"input_tokens":12,"output_tokens":7,"total_tokens":23,"input_tokens_details":{"cached_tokens":3}}`
	const marked = `{"prompt_tokens":12,"completion_tokens":8,"output_tokens":8,"total_tokens":20,"prompt_cache_hit_tokens":3,"x_sub2api_output_tokens_estimated":true}`
	for _, tc := range []struct {
		name, delta, stopUsage, bufferUsage  string
		late                                 []string
		input, output, cache, clientEstimate int // -1: any positive local estimate
	}{
		{"absent", answer, "", "", nil, 0, 0, 0, -1},
		{"zero", answer, zero, zero, nil, 12, 0, 3, -1},
		{"total-minus-input", answer, total, total, nil, 12, 4, 3, 0},
		{"explicit-on-stop-wins", answer, real, real, nil, 12, 7, 3, 0},
		{"late-split-total", answer, prompt, total, []string{`{"total_tokens":16}`}, 12, 4, 3, 0},
		{"late-real-after-zero", answer, zero, real, []string{`{"output_tokens":7}`, `{"completion_tokens":0}`}, 12, 7, 3, 0},
		{"tool-only", tool, "", "", nil, 0, 0, 0, -1},
		{"marked-then-prompt", answer, marked, marked, []string{prompt}, 12, 0, 3, 8},
		{"real-supersedes-marked", answer, marked, real, []string{`{"output_tokens":7}`}, 12, 7, 3, 0},
	} {
		for _, route := range []string{"chat/completions", "responses", "messages"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, route, stream), func(t *testing.T) {
					reason := "stop"
					if tc.delta == tool {
						reason = "tool_calls"
					}
					field, usage := "message", tc.bufferUsage
					if stream {
						field, usage = "delta", tc.stopUsage
					}
					if usage != "" {
						usage = `,"usage":` + usage
					}
					body := fmt.Sprintf(`{"id":"cmpl-a","model":"m","choices":[{"index":0,"%s":%s,"finish_reason":"%s"}]%s}`, field, tc.delta, reason, usage)
					if stream {
						body = "data: " + body + "\n\n"
						for _, u := range tc.late {
							body += `data: {"choices":[],"usage":` + u + "}\n\n"
						}
						body += "data: [DONE]\n\n"
					}
					result, wire, err := runRaccoonMeterFixture(t, route, body, stream)
					require.NoError(t, err)
					require.NotNil(t, result)
					want := OpenAIUsage{InputTokens: tc.input, OutputTokens: tc.output, CacheReadInputTokens: tc.cache}
					require.Equal(t, want, result.Usage)
					meters, hop := raccoonTerminalMeters(t, route, wire, stream)
					require.Equal(t, want, hop, "cascaded billing")
					if stream && route == "chat/completions" {
						require.Len(t, meters, 2, "stop and exactly one SDK trailer")
						require.JSONEq(t, meters[0].Raw, meters[1].Raw)
					} else {
						require.Len(t, meters, 1)
					}
					u := meters[0]
					key := "output_tokens"
					if route == "chat/completions" {
						key = "completion_tokens"
					}
					require.Equal(t, tc.clientEstimate != 0, u.Get(apicompat.OutputTokensEstimatedField).Bool())
					out := int(u.Get(key).Int())
					switch {
					case tc.clientEstimate < 0:
						require.Positive(t, out)
					case tc.clientEstimate > 0:
						require.Equal(t, tc.clientEstimate, out)
					default:
						require.Equal(t, tc.output, out)
					}
					if tc.delta == tool {
						require.Contains(t, wire, "lookup")
					} else {
						require.Contains(t, wire, "fixture answer")
					}
				})
			}
		}
	}
}

func TestRaccoonNoEstimatedSuccessOnInvalidReply(t *testing.T) {
	for _, route := range []string{"chat/completions", "messages", "responses"} {
		for _, tc := range []struct {
			name, body string
			stream     bool
		}{
			{"empty", `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`, false},
			{"partial-json", `{"choices":[{"message":{"content":"text"},"finish_reason":"stop"}]`, false},
			{"no-finish", `{"choices":[{"message":{"content":"text"}}]}`, false},
			{"empty-SSE", `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n", true},
			{"missing-done", `data: {"choices":[{"delta":{"content":"text"},"finish_reason":"stop"}]}` + "\n\n", true},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				_, wire, err := runRaccoonMeterFixture(t, route, tc.body, tc.stream)
				require.Error(t, err)
				require.NotContains(t, wire, apicompat.OutputTokensEstimatedField)
				require.NotContains(t, wire, "response.completed")
				require.NotContains(t, wire, "message_stop")
				require.NotContains(t, wire, "data: [DONE]")
			})
		}
	}
}
