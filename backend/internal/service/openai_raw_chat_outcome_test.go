//go:build unit

package service

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Exercise the two sides of a native -> API-key cascade independently. In
// particular, a trailer or an error is not an answer, even after a long wait.
func TestRawChatStreamOutcomes(t *testing.T) {
	const role = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n"
	const empty = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0}}\n\n"
	const partial = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":1}}\n\n"
	const finish = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	const upstreamErr = "data: {\"error\":{\"message\":\"private upstream detail\"}}\n\n"
	const done = "data: [DONE]\n\n"
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		for _, tc := range []struct {
			name, wire              string
			readErr                 error
			cancel, failed, partial bool
		}{
			{"error then DONE", role + upstreamErr + done, nil, false, true, false},
			{"named error then DONE", role + "event: error\n" + upstreamErr + done, nil, false, true, false},
			{"empty stop", role + empty + done, nil, false, true, false},
			{"no chunks", done, nil, false, true, false},
			{"comments only", ": ping\n\n", nil, false, true, false},
			{"non SSE error document", `{"error":{"message":"private upstream detail"}}`, nil, false, true, false},
			{"zero trailer after actual accounting", role + partial + empty + done, nil, false, false, true},
			{"upstream deadline", role, context.DeadlineExceeded, false, true, false},
			{"caller cancelled before output", role, context.Canceled, true, true, false},
			{"early usage then clean EOF", partial, nil, false, true, true},
			{"nullable error is not a failure", strings.Replace(partial, "{", `{"error":null,`, 1) + finish + done, nil, false, false, true},
			{"early usage then reset", partial, io.ErrUnexpectedEOF, false, true, true},
			{"partial output then error", partial + upstreamErr + done, nil, false, true, true},
			{"caller cancelled after partial usage", partial, context.Canceled, true, false, true},
			{"normal usage", role + partial + finish + done, nil, false, false, true},
		} {
			t.Run(a.Platform+"/"+tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
				if tc.cancel {
					cx, cc := context.WithCancel(c.Request.Context())
					cc()
					c.Request = c.Request.WithContext(cx)
				}
				res := racoonSSE(tc.wire)
				if tc.readErr != nil {
					res.Body = &openAIChatStreamReadErrorCloser{payload: []byte(tc.wire), err: tc.readErr}
				}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				r, err := svc.streamRawChatCompletions(c, res, a, "m", "m", "m", nil, nil, time.Now().Add(-30*time.Second), 128)
				if tc.failed {
					require.Error(t, err)
					require.NotContains(t, w.Body.String(), "[DONE]")
				} else {
					require.NoError(t, err)
				}
				require.NotContains(t, w.Body.String(), "private upstream detail")
				if tc.partial {
					require.NotNil(t, r)
					require.NotNil(t, r.FirstTokenMs)
					require.Equal(t, 9, r.Usage.InputTokens)
					require.Equal(t, 1, r.Usage.OutputTokens)
				} else {
					require.Nil(t, r)
					require.Empty(t, w.Body.String())
				}
			})
		}
	}
}

func TestRawChatReasoningThenNormalStopWithZeroMeter(t *testing.T) {
	const thought = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}` + "\n\n"
	const end = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	const zero = `data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + "\n\n"
	const paid = `data: {"choices":[],"usage":{"prompt_tokens":19,"completion_tokens":2}}` + "\n\n"
	const done = "data: [DONE]\n\n"
	const tool = `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call","function":{"name":"date","arguments":"{}"}}]}}]}` + "\n\n"
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		for _, tc := range []struct {
			name, tail string
			reject     bool
		}{
			{"explicit zero", end + zero + done, true},
			{"explicit zero aliases", end + strings.NewReplacer("prompt_tokens", "input_tokens", "completion_tokens", "output_tokens").Replace(zero) + done, true},
			{"empty meter is not a zero token pair", end + `data: {"choices":[],"usage":{}}` + "\n\n" + done, a.IsRaccoon()},
			{"omitted usage", end + done, a.IsRaccoon()},
			{"metered thinking", end + paid + done, false},
			{"tool only", tool + end + zero + done, false},
			{"visible answer", `data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}` + "\n\n" + end + zero + done, false},
			{"filtered", strings.Replace(end, "stop", "content_filter", 1) + zero + done, false},
		} {
			t.Run(a.Platform+"/"+tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
				s := OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				r, err := s.streamRawChatCompletions(c, racoonSSE(thought+tc.tail), a, "m", "m", "m", nil, nil, time.Now(), 1)
				require.NotNil(t, r)
				require.NotNil(t, r.FirstTokenMs)
				require.Contains(t, w.Body.String(), "thinking")
				if tc.reject {
					require.ErrorIs(t, err, errRawChatEmptyStream)
					require.NotContains(t, w.Body.String(), "[DONE]")
					require.NotContains(t, w.Body.String(), `"finish_reason":"stop"`, "an eager client must not see success before the error")
					require.NotContains(t, w.Body.String(), `"usage":`, "don't expose unconfirmed zero metering as a terminal snapshot")
				} else {
					require.NoError(t, err)
					require.Contains(t, w.Body.String(), "[DONE]")
				}
			})
		}
	}
}

// The compatibility space and the actual first reasoning event each need a flush:
// a complete answer may already be sitting behind both in one upstream read.
func TestRaccoonReasoningFlushInsideBufferedBurst(t *testing.T) {
	const reason = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"fixture-first"}}]}` + "\n\n"
	const answer = `data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}` + "\n\n"
	w := &firstDeliveryRecorder{ResponseRecorder: httptest.NewRecorder()}
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	a := raccoonTestAccount()
	s := OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	r, err := s.streamRawChatCompletions(c, racoonSSE(reason+answer+firstDeliveryTail), a, "m", "m", "m", nil, nil, time.Now(), 1)
	require.NoError(t, err)
	require.Equal(t, reason, withoutRaccoonLead(t, a, w.firstOutputFlush))
	require.NotNil(t, r.RawChatFirstOutputFlushMs)
}

func TestRawChatFlushesFirstVisibleTextAfterThinkingBurst(t *testing.T) {
	const reason = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}` + "\n\n"
	const space = `data: {"choices":[{"index":0,"delta":{"content":" "}}]}` + "\n\n"
	const text = `data: {"choices":[{"index":0,"delta":{"content":"fixture-first"}}]}` + "\n\n"
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		t.Run(a.Platform, func(t *testing.T) {
			w := &firstDeliveryRecorder{ResponseRecorder: httptest.NewRecorder()}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			s := OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			r, err := s.streamRawChatCompletions(c, racoonSSE(reason+space+text+firstDeliveryTail), a, "m", "m", "m", nil, nil, time.Now(), 1)
			require.NoError(t, err)
			require.Equal(t, reason+space+text, withoutRaccoonLead(t, a, w.firstOutputFlush))
			require.NotNil(t, r.RawChatFirstTextFlushMs)
		})
	}
}

// Downstream clients often read only the final usage object; it must agree
// with billing, including original cache details rather than invented counts.
func TestRawChatWireUsageTrailer(t *testing.T) {
	const real = `{"prompt_tokens":9,"completion_tokens":1,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":2}}`
	wire := `data: {"choices":[{"index":0,"delta":{"content":"ok"}}],"usage":` + real + "}\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + "\n\ndata: [DONE]\n\n"
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		t.Run(a.Platform, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			r, err := s.streamRawChatCompletions(c, racoonSSE(wire), a, "m", "m", "m", nil, nil, time.Now(), 0)
			require.NoError(t, err)
			require.Equal(t, 2, r.Usage.CacheReadInputTokens)
			var last string
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if p, ok := extractOpenAISSEDataLine(line); ok && isOpenAIChatUsageOnlyStreamChunk(p) {
					last = gjson.Get(p, "usage").Raw
				}
			}
			require.JSONEq(t, real, last)
		})
	}
}

// A transport heartbeat must be excluded from TTFT even if there is never
// a model token. Explicitly filtered/length-limited completions remain valid.
func TestRawKeyChatMetadataIsNotOutput(t *testing.T) {
	for _, reason := range []string{"content_filter", "length"} {
		wire := ": heartbeat\n\ndata: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":[],\"reasoning_content\":\"\"},\"finish_reason\":\"" + reason + "\"}]}\n\ndata: [DONE]\n\n"
		c := adaptiveProtocolTestContext("/v1/chat/completions", []byte(`{"stream":true}`))
		s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
		r, err := s.streamRawChatCompletions(c, racoonSSE(wire), rawChatCompletionsTestAccount(), "m", "m", "m", nil, nil, time.Now(), 256)
		require.NoError(t, err)
		require.Nil(t, r.FirstTokenMs)
	}
}

func TestRawChatErrorAfterHeartbeatIsAnSSEError(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	stop := startOpenAISSEKeepalive(c, time.Hour)
	defer stop()
	k, _ := c.Get(openAICompactSSEKeepaliveKey)
	require.True(t, k.(*openAICompactSSEKeepalive).beat())
	require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c))
	writeChatCompletionsError(c, 400, "invalid_request_error", "fixture error")
	stop()
	require.Equal(t, 200, w.Code)
	require.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
	require.Equal(t, 1, strings.Count(w.Body.String(), "event: error"))
	require.Contains(t, w.Body.String(), "data: {\"error\":")
	require.NotContains(t, w.Body.String(), "[DONE]")
}

// Heartbeats inside an unfinished event must not include an empty line: that
// would dispatch the event before the upstream has sent its actual separator.
func TestRawChatHeartbeatRespectsEventBoundary(t *testing.T) {
	for _, account := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		for _, open := range []bool{true, false} {
			name := "closed"
			if open {
				name = "open"
			}
			t.Run(account.Platform+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p, w := io.Pipe()
					defer p.Close()
					defer w.Close()
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
					cfg := rawChatCompletionsTestConfig()
					cfg.Gateway.StreamKeepaliveInterval = 5
					cfg.Gateway.StreamDataIntervalTimeout = 30
					svc := OpenAIGatewayService{cfg: cfg}
					response := racoonSSE("")
					response.Body = p
					var got *OpenAIForwardResult
					var err error
					finished := make(chan struct{})
					start := time.Now()
					go func() {
						defer close(finished)
						got, err = svc.streamRawChatCompletions(c, response, account, "m", "m", "m", nil, nil, start, 1)
					}()
					line := `data: {"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}` + "\n"
					if !open {
						line += "\n"
					}
					_, writeErr := io.WriteString(w, line)
					require.NoError(t, writeErr)
					synctest.Wait()
					time.Sleep(11 * time.Second)
					synctest.Wait()
					beat := ": keepalive\n\n"
					wirePrefix := line
					if open && account.IsRaccoon() {
						wirePrefix += "\n" // a complete native reasoning object is already dispatched
					} else if open {
						beat = ": keepalive\n"
					}
					require.Equal(t, wirePrefix+beat+beat, withoutRaccoonLead(t, account, rec.Body.String()))
					tail := `data: {"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n"
					if open {
						tail = "\n" + tail
					}
					wireTail := tail
					if open && account.IsRaccoon() {
						wireTail = strings.TrimPrefix(tail, "\n") // delayed original separator is consumed
					}
					if account.IsRaccoon() {
						// The provider only metered on the stop. SDKs also need a single usage-only trailer.
						const trailer = `data: {"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":1}}` + "\n\n"
						wireTail = strings.Replace(wireTail, "data: [DONE]", trailer+"data: [DONE]", 1)
					}
					_, writeErr = io.WriteString(w, tail)
					require.NoError(t, writeErr)
					<-finished
					require.NoError(t, err)
					require.Equal(t, 1, got.Usage.OutputTokens)
					require.Equal(t, wirePrefix+beat+beat+wireTail, withoutRaccoonLead(t, account, rec.Body.String()))
					require.Zero(t, *got.FirstTokenMs, "scheduler still sees the first thinking token")
					require.NotNil(t, got.RawChatFirstTextFlushMs)
					require.Equal(t, 11000, *got.RawChatFirstTextFlushMs, "text is visible only after the gap")
				})
			})
		}
	}
}

// Streaming clients sometimes stop on finish_reason rather than reading [DONE].
// An unconfirmed stop must stay private without suppressing thinking or keepalives.
func TestRawChatDeferredStopStaysLive(t *testing.T) {
	const thought = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}` + "\n\n"
	const stop = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	const positive = `data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":1}}` + "\n\n"
	for _, account := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		t.Run(account.Platform, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, w := io.Pipe()
				defer p.Close()
				defer w.Close()
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
				cfg := rawChatCompletionsTestConfig()
				cfg.Gateway.StreamKeepaliveInterval = 5
				cfg.Gateway.StreamDataIntervalTimeout = 30
				svc := OpenAIGatewayService{cfg: cfg}
				resp := racoonSSE("")
				resp.Body = p
				finished := make(chan struct{})
				var r *OpenAIForwardResult
				var streamErr error
				go func() {
					defer close(finished)
					r, streamErr = svc.streamRawChatCompletions(c, resp, account, "m", "m", "m", nil, nil, time.Now(), 1)
				}()
				_, err := io.WriteString(w, thought+stop)
				require.NoError(t, err)
				synctest.Wait()
				require.Equal(t, thought, withoutRaccoonLead(t, account, rec.Body.String()))
				for range 12 {
					time.Sleep(time.Second)
					_, err = io.WriteString(w, ": provider active\n\n")
					require.NoError(t, err)
					synctest.Wait()
				}
				require.Equal(t, thought+strings.Repeat(": keepalive\n\n", 2), withoutRaccoonLead(t, account, rec.Body.String()))
				_, err = io.WriteString(w, positive+"data: [DONE]\n\n")
				require.NoError(t, err)
				<-finished
				require.NoError(t, streamErr)
				require.Equal(t, 9, r.Usage.InputTokens)
				require.Equal(t, 1, r.Usage.OutputTokens)
				require.Nil(t, r.RawChatFirstTextFlushMs)
				if account.IsRaccoon() {
					wantStop := strings.Replace(stop, `}]}`, `}],"usage":{"prompt_tokens":9,"completion_tokens":1}}`, 1)
					require.Equal(t, thought+strings.Repeat(": keepalive\n\n", 2)+wantStop+positive+"data: [DONE]\n\n", withoutRaccoonLead(t, account, rec.Body.String()))
				} else {
					require.Equal(t, thought+strings.Repeat(": keepalive\n\n", 2)+stop+strings.Repeat(": provider active\n\n", 12)+positive+"data: [DONE]\n\n", rec.Body.String())
				}
			})
		})
	}
}

// Raw Chat, CC -> Responses/Messages and the admin connection test all consume
// the native completion validator. A genuine usage snapshot must survive a zero trailer.
func TestRaccoonConversionAndAdminOutcomes(t *testing.T) {
	const thought = `data: {"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}` + "\n\n"
	const answer = `data: {"choices":[{"index":0,"delta":{"content":"ok"}}],"usage":{"prompt_tokens":9,"completion_tokens":1,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":2}}}` + "\n\n"
	const stop = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	const zero = `data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + "\n\n"
	const done = "data: [DONE]\n\n"
	for _, route := range []string{"/v1/responses", "/v1/messages", "/admin/test"} {
		for _, valid := range []bool{false, true} {
			name := "reason-only"
			prefix := thought
			if valid {
				name = "known-usage"
				prefix = answer
			}
			t.Run(route+"/"+name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", route, nil)
				resp := racoonSSE(prefix + stop + zero + done)
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				a := raccoonTestAccount()
				var r *OpenAIForwardResult
				var err error
				switch route {
				case "/v1/responses":
					r, err = svc.streamChatCompletionsAsResponses(c, resp, a, "m", nil, nil, false, nil, "m", "m", nil, nil, time.Now())
				case "/v1/messages":
					r, err = svc.streamChatCompletionsAsAnthropic(c, resp, a, "m", "m", "m", nil, nil, time.Now())
				case "/admin/test":
					err = (&AccountTestService{}).processChatCompletionsTestStream(c, resp.Body, &raccoonStreamValidator{})
				}
				wire := rec.Body.String()
				if !valid {
					require.Error(t, err)
					require.Nil(t, r)
					require.NotContains(t, wire, "response.completed")
					require.NotContains(t, wire, "message_stop")
					require.NotContains(t, wire, `"success":true`)
					return
				}
				require.NoError(t, err)
				if route == "/admin/test" {
					require.Contains(t, wire, `"success":true`)
					return
				}
				require.Equal(t, 9, r.Usage.InputTokens)
				require.Equal(t, 1, r.Usage.OutputTokens)
				require.Equal(t, 2, r.Usage.CacheReadInputTokens)
				meteredTerminal := false
				for _, line := range strings.Split(wire, "\n") {
					payload, ok := extractOpenAISSEDataLine(line)
					if !ok {
						continue
					}
					kind := gjson.Get(payload, "type").Str
					if kind == "response.completed" {
						u := gjson.Get(payload, "response.usage")
						require.EqualValues(t, 9, u.Get("input_tokens").Int())
						require.EqualValues(t, 1, u.Get("output_tokens").Int())
						require.EqualValues(t, 2, u.Get("input_tokens_details.cached_tokens").Int())
						meteredTerminal = true
					} else if kind == "message_delta" {
						u := gjson.Get(payload, "usage")
						require.EqualValues(t, 1, u.Get("output_tokens").Int())
						require.EqualValues(t, 2, u.Get("cache_read_input_tokens").Int())
						meteredTerminal = true
					}
				}
				require.True(t, meteredTerminal)
			})
		}
	}
	// Non-streaming native replies with reasoning but neither a reply nor usage
	// must agree with the admin/streaming result. Tool-only replies remain valid.
	bad := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"thinking"},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`)
	_, _, validationErr := prepareRaccoonClientJSON(bad, "m")
	require.ErrorIs(t, validationErr, errRawChatEmptyStream)
}

func TestIsOpenAIChatUsageOnlyStreamChunkVariants(t *testing.T) {
	require.True(t, isOpenAIChatUsageOnlyStreamChunk(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`))
	require.True(t, isOpenAIChatUsageOnlyStreamChunk(`{"usage":{"prompt_tokens":1,"completion_tokens":2}}`))
	require.True(t, isOpenAIChatUsageOnlyStreamChunk(`{"choices":null,"usage":{"prompt_tokens":1,"completion_tokens":2}}`))
	require.False(t, isOpenAIChatUsageOnlyStreamChunk(`{"choices":[],"usage":null}`))
	require.False(t, isOpenAIChatUsageOnlyStreamChunk(`{"choices":[{"index":0}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`))
	require.False(t, isOpenAIChatUsageOnlyStreamChunk(`{"choices":[]}`))
	require.False(t, isOpenAIChatUsageOnlyStreamChunk(``))
}

func TestRawChatStreamPartialReconcileTotalOnError(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		wantOut     int
	}{
		{"total_minus_input", `{"prompt_tokens":100,"total_tokens":140}`, 40},
		{"reasoning_tokens", `{"prompt_tokens":100,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":35}}`, 35},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := `data: {"choices":[{"index":0,"delta":{"reasoning_content":"step"}}],"usage":` + tc.usage + "}\n\n"
			resp := racoonSSE(wire)
			resp.Body = &openAIChatStreamReadErrorCloser{payload: []byte(wire), err: io.ErrUnexpectedEOF}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			res, err := svc.streamRawChatCompletions(c, resp, raccoonTestAccount(), "m", "m", "m", nil, nil, time.Now(), 64)
			require.Error(t, err)
			require.NotNil(t, res)
			require.Equal(t, 100, res.Usage.InputTokens)
			require.Equal(t, tc.wantOut, res.Usage.OutputTokens)
		})
	}
}

func TestRawChatOpenAIAPIKeyMonotonicUsageMerge(t *testing.T) {
	wire := `data: {"choices":[{"index":0,"delta":{"content":"hi"}}],"usage":{"prompt_tokens":50,"completion_tokens":0}}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":12}}` + "\n\n" +
		"data: [DONE]\n\n"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	res, err := svc.streamRawChatCompletions(c, racoonSSE(wire), rawChatCompletionsTestAccount(), "m", "m", "m", nil, nil, time.Now(), 64)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 50, res.Usage.InputTokens)
	require.Equal(t, 12, res.Usage.OutputTokens)
}

func TestRaccoonRawUnmeteredFailureOrDisconnectIsNotEstimated(t *testing.T) {
	const reply = `data: {"choices":[{"index":0,"delta":{"content":"half"}}]}` + "\n\n"
	for _, tc := range []struct {
		name    string
		readErr error
		cancel  bool
		wantErr bool
	}{
		{"clean EOF truncation", nil, false, true},
		{"reset truncation", io.ErrUnexpectedEOF, false, true},
		{"client disconnect", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			if tc.cancel {
				ctx, cancel := context.WithCancel(c.Request.Context())
				cancel()
				c.Request = c.Request.WithContext(ctx)
			}
			resp := racoonSSE(reply)
			if tc.readErr != nil {
				resp.Body = &openAIChatStreamReadErrorCloser{payload: []byte(reply), err: tc.readErr}
			}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			res, err := svc.streamRawChatCompletions(c, resp, raccoonTestAccount(), "m", "m", "m", nil, nil, time.Now(), 64)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, res)
			require.Zero(t, res.Usage.OutputTokens, "unmetered failure or client disconnect must not be estimated")
		})
	}
}

func TestRaccoonRawOmittedUsageEstimateIsBillable(t *testing.T) {
	wire := `data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	res, err := svc.streamRawChatCompletions(c, racoonSSE(wire), raccoonTestAccount(), "m", "m", "m", nil, nil, time.Now(), 64)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Greater(t, res.Usage.OutputTokens, 0)
	require.Contains(t, w.Body.String(), `"x_sub2api_output_tokens_estimated":true`)
}
