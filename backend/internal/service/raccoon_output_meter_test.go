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
					meters, hop := raccoonTerminalMeters(t, route, wire, stream)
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
					wantOutput := tc.output
					switch {
					case tc.clientEstimate < 0:
						require.Positive(t, out)
						wantOutput = out
					case tc.clientEstimate > 0:
						require.Equal(t, tc.clientEstimate, out)
						wantOutput = out
					default:
						require.Equal(t, tc.output, out)
					}
					want := OpenAIUsage{InputTokens: tc.input, OutputTokens: wantOutput, CacheReadInputTokens: tc.cache}
					require.Equal(t, want, result.Usage)
					require.Equal(t, want, hop, "cascaded billing")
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

func TestRaccoonMergeUsageKeepsCacheDetailsInSync(t *testing.T) {
	t.Run("zeroed input_tokens_details does not wipe cached_tokens", func(t *testing.T) {
		var m raccoonStreamMeter
		m.mergeUsage(gjson.Parse(`{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":80,"cache_creation_tokens":15}}`))
		require.Equal(t, 80, m.usage.CacheReadInputTokens)
		require.Equal(t, 15, m.usage.CacheCreationInputTokens)

		m.mergeUsage(gjson.Parse(`{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":0,"cache_creation_tokens":0,"cache_write_tokens":0}}`))
		require.Equal(t, 100, m.usage.InputTokens)
		require.Equal(t, 20, m.usage.OutputTokens)
		require.Equal(t, 80, m.usage.CacheReadInputTokens)
		require.Equal(t, 15, m.usage.CacheCreationInputTokens)

		parsed := gjson.Parse(m.raw)
		require.EqualValues(t, 80, parsed.Get("input_tokens_details.cached_tokens").Int())
		require.EqualValues(t, 80, parsed.Get("prompt_tokens_details.cached_tokens").Int())
		require.EqualValues(t, 15, parsed.Get("input_tokens_details.cache_creation_tokens").Int())
		require.EqualValues(t, 15, parsed.Get("input_tokens_details.cache_write_tokens").Int())
		require.EqualValues(t, 15, parsed.Get("prompt_tokens_details.cache_creation_tokens").Int())
	})

	t.Run("zeroed input_tokens_details followed by prompt_tokens_details", func(t *testing.T) {
		var m raccoonStreamMeter
		m.mergeUsage(gjson.Parse(`{"input_tokens":100,"input_tokens_details":{"cached_tokens":0}}`))
		m.mergeUsage(gjson.Parse(`{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":60}}`))
		require.Equal(t, 60, m.usage.CacheReadInputTokens)
		require.EqualValues(t, 60, gjson.Get(m.raw, "input_tokens_details.cached_tokens").Int())
	})

	t.Run("prompt_tokens_details cache_write_tokens stays in sync", func(t *testing.T) {
		var m raccoonStreamMeter
		m.mergeUsage(gjson.Parse(`{"prompt_tokens":50,"prompt_tokens_details":{"cache_creation_tokens":12}}`))
		m.mergeUsage(gjson.Parse(`{"prompt_tokens":50,"completion_tokens":5,"prompt_tokens_details":{"cache_write_tokens":0}}`))
		require.Equal(t, 12, m.usage.CacheCreationInputTokens)
		require.EqualValues(t, 12, gjson.Get(m.raw, "prompt_tokens_details.cache_write_tokens").Int())
	})
}

func TestRaccoonReconcileTotalRecoversReasoningTokens(t *testing.T) {
	tests := []struct {
		name      string
		chunks    []string
		wantIn    int
		wantOut   int
		wantTotal int64
	}{
		{
			name:      "completion_tokens_details reasoning_tokens with zero total",
			chunks:    []string{`{"prompt_tokens":100,"completion_tokens":0,"total_tokens":0,"completion_tokens_details":{"reasoning_tokens":45}}`},
			wantIn:    100,
			wantOut:   45,
			wantTotal: 145,
		},
		{
			name:      "output_tokens_details reasoning_tokens without total",
			chunks:    []string{`{"input_tokens":80,"output_tokens":0,"output_tokens_details":{"reasoning_tokens":30}}`},
			wantIn:    80,
			wantOut:   30,
			wantTotal: 110,
		},
		{
			name:      "top-level reasoning_tokens without total",
			chunks:    []string{`{"prompt_tokens":50,"completion_tokens":0,"reasoning_tokens":25}`},
			wantIn:    50,
			wantOut:   25,
			wantTotal: 75,
		},
		{
			name:      "reasoning_tokens only with zero input and zero total",
			chunks:    []string{`{"completion_tokens_details":{"reasoning_tokens":18}}`},
			wantIn:    0,
			wantOut:   18,
			wantTotal: 18,
		},
		{
			name: "split reasoning_tokens survives later zero detail object",
			chunks: []string{
				`{"prompt_tokens":100,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":45}}`,
				`{"prompt_tokens":100,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":0}}`,
			},
			wantIn:    100,
			wantOut:   45,
			wantTotal: 145,
		},
		{
			name:      "total minus input beats smaller reasoning_tokens",
			chunks:    []string{`{"prompt_tokens":100,"completion_tokens":0,"total_tokens":160,"completion_tokens_details":{"reasoning_tokens":40}}`},
			wantIn:    100,
			wantOut:   60,
			wantTotal: 160,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var m raccoonStreamMeter
			for _, raw := range tc.chunks {
				m.mergeUsage(gjson.Parse(raw))
			}
			// Safe and idempotent across partial error and final [DONE].
			m.reconcileTotal()
			m.reconcileTotal()
			require.Equal(t, tc.wantIn, m.usage.InputTokens)
			require.Equal(t, tc.wantOut, m.usage.OutputTokens)
			require.Equal(t, tc.wantTotal, gjson.Get(m.raw, "total_tokens").Int())
			// Cascaded Sub2API hop reading m.raw must not double count reasoning.
			cascaded, ok := openAIUsageFromGJSON(gjson.Parse(m.raw))
			require.True(t, ok)
			require.Equal(t, tc.wantIn, cascaded.InputTokens)
			require.Equal(t, tc.wantOut, cascaded.OutputTokens)
		})
	}

	t.Run("empty meter reconcileTotal is no-op", func(t *testing.T) {
		var m raccoonStreamMeter
		m.reconcileTotal()
		require.Empty(t, m.raw)
		require.Equal(t, OpenAIUsage{}, m.usage)
	})

	t.Run("streaming reasoning-only with reasoning_tokens passes validation", func(t *testing.T) {
		var m raccoonStreamMeter
		var v raccoonStreamValidator
		_, err := m.observe(`{"choices":[{"index":0,"delta":{"reasoning_content":"deep thought"}}]}`, &v)
		require.NoError(t, err)
		_, err = m.observe(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":0,"total_tokens":0,"completion_tokens_details":{"reasoning_tokens":33}}}`, &v)
		require.NoError(t, err)
		_, err = m.observe("[DONE]", &v)
		require.NoError(t, err)
		require.Equal(t, 90, m.usage.InputTokens)
		require.Equal(t, 33, m.usage.OutputTokens)
	})
}

func TestRaccoonValidationExpandedReasoningAndOutputText(t *testing.T) {
	reasoningCases := []struct {
		name     string
		delta    string
		wantText string
	}{
		{"thought", `{"thought":"step one"}`, "step one"},
		{"thinking_content", `{"thinking_content":"step two"}`, "step two"},
		{"reasoning_details string", `{"reasoning_details":"step three"}`, "step three"},
		{"reasoning_details array text and summary", `{"reasoning_details":[{"type":"reasoning.text","text":"part a"},{"type":"reasoning.summary","summary":" part b"}]}`, "part a part b"},
	}
	for _, tc := range reasoningCases {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"choices":[{"index":0,"delta":%s}]}`, tc.delta)
			require.True(t, chatPayloadHasOutput(payload))
			require.True(t, raccoonPayloadHasReasoning(payload))

			normalized := normalizeRaccoonThinking(payload)
			require.Equal(t, tc.wantText, gjson.Get(normalized, "choices.0.delta.reasoning_content").Str)

			var sample raccoonOutputSample
			sample.observe(gjson.Get(payload, "choices"), "delta")
			require.Equal(t, int64(len(tc.wantText)), sample.size)

			var v raccoonStreamValidator
			require.NoError(t, v.observe(payload))
			require.True(t, v.sawAnyDelta)
			require.True(t, v.sawOutput)
			require.False(t, v.sawReply)
		})
	}

	t.Run("boolean thinking marker is not normalized as reasoning text", func(t *testing.T) {
		payload := `{"choices":[{"index":0,"delta":{"thinking":true}}]}`
		require.False(t, chatPayloadHasOutput(payload))
		require.False(t, raccoonPayloadHasReasoning(payload))
		require.Equal(t, payload, normalizeRaccoonThinking(payload))
	})

	t.Run("content array output_text part recognized end to end", func(t *testing.T) {
		payload := `{"choices":[{"index":0,"delta":{"content":[{"type":"output_text","output_text":"hello world"}]}}]}`
		require.True(t, chatPayloadHasOutput(payload))
		visible, reply := chatPayloadReply(payload)
		require.True(t, visible)
		require.True(t, reply)

		var sample raccoonOutputSample
		sample.observe(gjson.Get(payload, "choices"), "delta")
		require.Equal(t, int64(len("hello world")), sample.size)

		var v raccoonStreamValidator
		require.NoError(t, v.observe(payload))
		require.True(t, v.sawAnyDelta)
		require.True(t, v.sawOutput)
		require.True(t, v.sawVisibleText)
		require.True(t, v.sawReply)
		require.NoError(t, v.observe(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`))
		require.NoError(t, v.observe("[DONE]"))
	})
}

func TestRaccoonValidatorSawAnyDeltaSemantics(t *testing.T) {
	t.Run("role and empty placeholders do not trigger sawAnyDelta", func(t *testing.T) {
		var v raccoonStreamValidator
		require.NoError(t, v.observe(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning_content":""}}]}`))
		require.NoError(t, v.observe(`{"choices":[{"index":0,"delta":{"type":"thinking_start"}}]}`))
		require.False(t, v.sawAnyDelta)
		require.False(t, v.sawOutput)
		require.False(t, v.sawReply)
	})

	t.Run("whitespace-only content sets sawAnyDelta without hiding empty completion", func(t *testing.T) {
		var v raccoonStreamValidator
		require.NoError(t, v.observe(`{"choices":[{"index":0,"delta":{"content":"\n"}}]}`))
		require.True(t, v.sawAnyDelta)
		require.False(t, v.sawOutput)
		require.False(t, v.sawVisibleText)
		require.False(t, v.sawReply)
		require.NoError(t, v.observe(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`))
		require.ErrorIs(t, v.observe("[DONE]"), errRawChatEmptyStream)
	})

	t.Run("metered whitespace-only content succeeds with sawAnyDelta", func(t *testing.T) {
		var m raccoonStreamMeter
		var v raccoonStreamValidator
		_, err := m.observe(`{"choices":[{"index":0,"delta":{"content":"\n"}}]}`, &v)
		require.NoError(t, err)
		_, err = m.observe(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`, &v)
		require.NoError(t, err)
		_, err = m.observe("[DONE]", &v)
		require.NoError(t, err)
		require.True(t, v.sawAnyDelta)
		require.True(t, v.meteredOutput)
	})
}

func TestUnmeteredChatReadFailureAndZeroUsageSkip(t *testing.T) {
	ms := 42
	typedErr := newOpenAIUpstreamStreamReadError(ErrOpenAIUpstreamStreamTruncated)
	plainErr := fmt.Errorf("upstream failed")
	raccoon := raccoonTestAccount()
	apiKey := rawChatCompletionsTestAccount()
	oauthAcc := &Account{ID: 9, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	t.Run("reasoning-only or tool-only read failure is unmetered via FirstTokenMs", func(t *testing.T) {
		res := &OpenAIForwardResult{Stream: true, FirstTokenMs: &ms}
		require.True(t, res.IsUnmeteredChatReadFailure(typedErr))
		require.True(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, res, typedErr, nil))
		require.True(t, ShouldSkipUnmeteredOpenAIZeroUsage(apiKey, res, typedErr, nil))
	})

	t.Run("client disconnect and context cancellation skip 0/0 usage on stream and non-stream", func(t *testing.T) {
		for _, acc := range []*Account{raccoon, apiKey} {
			require.True(t, ShouldSkipUnmeteredOpenAIZeroUsage(acc, &OpenAIForwardResult{Stream: true, ClientDisconnect: true}, nil, nil))
			require.True(t, ShouldSkipUnmeteredOpenAIZeroUsage(acc, &OpenAIForwardResult{Stream: false}, nil, fmt.Errorf("context canceled")))
			require.True(t, ShouldSkipUnmeteredOpenAIZeroUsage(acc, &OpenAIForwardResult{Stream: false}, plainErr, nil))
			require.True(t, ShouldSkipUnmeteredOpenAIZeroUsage(acc, &OpenAIForwardResult{
				Stream: true,
				Usage:  OpenAIUsage{cacheCreationInputTokensPresent: true},
			}, plainErr, nil))
		}
	})

	t.Run("preserves billed usage, non-token units, healthy zero completions, and other account types", func(t *testing.T) {
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, nil, plainErr, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: true}, nil, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: false}, nil, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: true, Usage: OpenAIUsage{OutputTokens: 1}}, typedErr, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: true, ImageCount: 1}, plainErr, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: true, VideoCount: 1}, plainErr, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: true, SearchCount: 1}, plainErr, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: true, WebSearchCalls: 1}, plainErr, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(raccoon, &OpenAIForwardResult{Stream: true, AudioUsage: &AudioUsage{}}, plainErr, nil))
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(oauthAcc, &OpenAIForwardResult{Stream: true}, plainErr, nil))
		kimiAcc := &Account{ID: 10, Platform: PlatformKimi, Type: AccountTypeAPIKey}
		require.False(t, ShouldSkipUnmeteredOpenAIZeroUsage(kimiAcc, &OpenAIForwardResult{Stream: true, FirstTokenMs: &ms}, typedErr, nil))
		require.False(t, (&OpenAIForwardResult{Stream: true, FirstTokenMs: &ms, VideoCount: 1}).IsUnmeteredChatReadFailure(typedErr))
	})
}
