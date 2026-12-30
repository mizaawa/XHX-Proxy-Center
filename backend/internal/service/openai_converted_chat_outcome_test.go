//go:build unit

package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func (s *OpenAIGatewayService) readOpenAICompatBufferedTerminal(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	logPrefix string,
	requestID string,
) (*apicompat.ResponsesResponse, OpenAIUsage, *apicompat.BufferedResponseAccumulator, openAICompatPriorModelAudit, error) {
	response, usage, acc, prior, _, err := s.readOpenAICompatBufferedTerminalWithTiming(resp, c, account, logPrefix, requestID, time.Time{})
	return response, usage, acc, prior, err
}

type synchronizedResponseRecorder struct {
	mu  sync.Mutex
	rec *httptest.ResponseRecorder
}

func (s *synchronizedResponseRecorder) Header() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Header()
}

func (s *synchronizedResponseRecorder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Write(p)
}

func (s *synchronizedResponseRecorder) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.WriteHeader(code)
}

func (s *synchronizedResponseRecorder) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.Flush()
}

func (s *synchronizedResponseRecorder) bodyString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Body.String()
}

func runConvertedTest(s *OpenAIGatewayService, c *gin.Context, res *http.Response, a *Account, route string, start time.Time) (*OpenAIForwardResult, error) {
	if route == "messages" {
		return s.streamChatCompletionsAsAnthropic(c, res, a, "m", "m", "m", nil, nil, start)
	}
	return s.streamChatCompletionsAsResponses(c, res, a, "m", nil, nil, false, nil, "m", "m", nil, nil, start)
}

func TestConvertedChatFailureTerminals(t *testing.T) {
	const thinking = `data: {"choices":[{"delta":{"reasoning_content":"thought"}}]}` + "\n\n"
	const text = `data: {"choices":[{"delta":{"content":"half"}}]}` + "\n\n"
	const metered = `data: {"choices":[{"delta":{"content":"half"}}],"usage":{"prompt_tokens":9,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}}` + "\n\n"
	const finish = `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	const zero = `data: {"choices":[],"usage":{"input_tokens":0,"output_tokens":0}}` + "\n\n"
	const errData = `data: {"error":{"message":"private upstream detail"}}` + "\n\n"
	const done = "data: [DONE]\n\n"
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		for _, route := range []string{"responses", "messages"} {
			for _, tc := range []struct {
				name, wire             string
				wantErr, paid, started bool
			}{
				{"named error", thinking + "event: error\n" + errData + done, true, false, true},
				{"inline error", thinking + errData + done, true, false, true},
				{"error before headers", errData + done, true, false, false},
				{"zero thought", thinking + finish + zero + done, true, false, true},
				{"missing meter on generic channel", thinking + finish + done, a.IsRaccoon(), false, true},
				{"partial metered error", metered + errData + done, true, true, true},
				{"partial unmetered EOF", text, true, false, true},
				{"metered text not a valid EOF", metered, true, true, true},
				{"zero trailer after positive usage", metered + finish + zero + done, false, true, true},
				{"explicit filtering", strings.Replace(finish, "stop", "content_filter", 1) + zero + done, false, false, true},
			} {
				t.Run(a.Platform+"/"+route+"/"+tc.name, func(t *testing.T) {
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
					r, err := runConvertedTest(&OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}, c, racoonSSE(tc.wire), a, route, time.Now())
					wire := rec.Body.String()
					require.NotContains(t, wire, "private upstream detail")
					if tc.wantErr {
						require.Error(t, err)
						require.NotContains(t, wire, "event: response.completed")
						require.NotContains(t, wire, "event: message_stop")
						require.NotContains(t, wire, "[DONE]")
						if tc.started {
							terminal := "event: response.failed"
							if route == "messages" {
								terminal = "event: error"
							}
							require.Equal(t, 1, strings.Count(wire, terminal))
						} else {
							require.Equal(t, 502, rec.Code)
						}
						if !tc.paid {
							require.True(t, r == nil || r.IsUnmeteredChatReadFailure(err), "an unmetered failed answer must not be billed")
						}
					} else {
						require.NoError(t, err)
						require.NotNil(t, r)
					}
					if tc.paid {
						require.NotNil(t, r)
						require.Equal(t, 9, r.Usage.InputTokens)
						require.Equal(t, 1, r.Usage.OutputTokens)
						require.Equal(t, 2, r.Usage.CacheReadInputTokens)
						require.False(t, r.IsUnmeteredChatReadFailure(err))
					}
				})
			}
		}
	}
}

func TestConvertedChatFirstTextAfterThinkingAndComments(t *testing.T) {
	for _, route := range []string{"responses", "messages"} {
		t.Run(route, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pr, pw := io.Pipe()
				defer func() { _ = pr.Close() }()
				defer func() { _ = pw.Close() }()
				cfg := rawChatCompletionsTestConfig()
				cfg.Gateway.StreamKeepaliveInterval = 5
				cfg.Gateway.StreamDataIntervalTimeout = 25
				w := &synchronizedResponseRecorder{rec: httptest.NewRecorder()}
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
				s := &OpenAIGatewayService{cfg: cfg}
				res := racoonSSE("")
				res.Body = pr
				var r *OpenAIForwardResult
				var err error
				finished := make(chan struct{})
				start := time.Now()
				go func() {
					defer close(finished)
					r, err = runConvertedTest(s, c, res, rawChatCompletionsTestAccount(), route, start)
				}()
				_, err0 := io.WriteString(pw, `data: {"choices":[{"delta":{"reasoning_content":"early"}}]}`+"\n\n")
				require.NoError(t, err0)
				synctest.Wait()
				for i := 0; i < 4; i++ {
					time.Sleep(3 * time.Second)
					_, e := io.WriteString(pw, ": provider-private\n\n")
					require.NoError(t, e)
					synctest.Wait()
				}
				snapshot := w.bodyString()
				require.Contains(t, snapshot, ": keepalive\n\n")
				require.NotContains(t, snapshot, "provider-private")
				time.Sleep(5 * time.Second)
				synctest.Wait()
				_, err0 = io.WriteString(pw, `data: {"choices":[{"delta":{"content":"visible"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":1}}`+"\n\ndata: [DONE]\n\n")
				require.NoError(t, err0)
				<-finished
				require.NoError(t, err)
				require.NotNil(t, r)
				require.Zero(t, *r.FirstTokenMs)
				require.NotNil(t, r.RawChatFirstTextFlushMs)
				require.Equal(t, 17000, *r.RawChatFirstTextFlushMs)
				require.Equal(t, 1, r.Usage.OutputTokens)
			})
		})
	}
}

// Alternate counter names were accepted for billing but lost by the typed
// response converters, giving an external key a successful 0-token completion.
func TestConvertedChatUsageAliasesMatchLedger(t *testing.T) {
	const alias = `{"input_tokens":9,"output_tokens":1,"input_tokens_details":{"cached_tokens":2}}`
	const head = `data: {"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}],"usage":` + alias + `}` + "\n\n"
	const tail = `data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\ndata: [DONE]\n\n"
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		for _, route := range []string{"responses", "messages"} {
			t.Run(a.Platform+"/"+route, func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
				s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				r, err := runConvertedTest(s, c, racoonSSE(head+tail), a, route, time.Now())
				require.NoError(t, err)
				require.Equal(t, 1, r.Usage.OutputTokens)
				require.Equal(t, 2, r.Usage.CacheReadInputTokens)
				wire := w.Body.String()
				require.Contains(t, wire, `"output_tokens":1`)
				if route == "responses" {
					require.Contains(t, wire, `"cached_tokens":2`)
					require.Contains(t, wire, `"input_tokens":9`)
				} else {
					require.Contains(t, wire, `"cache_read_input_tokens":2`)
					require.Contains(t, wire, `"input_tokens":7`)
				}
			})
		}
		body := `{"choices":[{"message":{"reasoning_content":"thinking"},"finish_reason":"stop"}],"usage":` + alias + `}`
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		s := &OpenAIGatewayService{}
		resp, parsed, _, err := s.readCCUpstreamJSONResponse(c, racoonSSE(body), a, "m", time.Now(), writeOpenAIResponsesFallbackError)
		require.NoError(t, err)
		require.Equal(t, parsed.OutputTokens, resp.Usage.CompletionTokens)
		require.Equal(t, parsed.InputTokens, resp.Usage.PromptTokens)
		require.Equal(t, 2, resp.Usage.PromptTokensDetails.CachedTokens)
	}
}

type delayedUpstreamDoer struct {
	HTTPUpstream
	delay time.Duration
	resp  *http.Response
}

func (d delayedUpstreamDoer) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	time.Sleep(d.delay)
	return d.resp, nil
}

func TestConvertedChatPreHeaderKeepaliveAndSSEErrorFallback(t *testing.T) {
	t.Run("direct error writers emit SSE error after keepalive commit", func(t *testing.T) {
		for _, route := range []string{"responses", "messages"} {
			t.Run(route, func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
				stop := startOpenAISSEKeepalive(c, time.Hour)
				defer stop()
				v, ok := c.Get(openAICompactSSEKeepaliveKey)
				require.True(t, ok)
				k, ok := v.(*openAICompactSSEKeepalive)
				require.True(t, ok)
				require.True(t, k.beat())
				require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c))
				if route == "responses" {
					writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", "fixture error")
				} else {
					writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "fixture error")
				}
				stop()
				require.Equal(t, http.StatusOK, w.Code)
				require.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
				body := w.Body.String()
				if route == "responses" {
					require.Contains(t, body, "event: response.failed\n")
					require.Contains(t, body, `"message":"fixture error"`)
				} else {
					require.Contains(t, body, "event: error\n")
					require.Contains(t, body, `"message":"fixture error"`)
				}
				for line := range strings.SplitSeq(body, "\n") {
					require.False(t, strings.HasPrefix(line, "{"), "bare JSON must not corrupt SSE stream: %q", body)
				}
			})
		}
	})

	for _, route := range []string{"responses", "messages"} {
		for _, upstreamErr := range []bool{false, true} {
			name := route + "/ok"
			if upstreamErr {
				name = route + "/http400"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg := rawChatCompletionsTestConfig()
					cfg.Gateway.StreamKeepaliveInterval = 2
					var upstreamResp *http.Response
					if upstreamErr {
						upstreamResp = &http.Response{
							StatusCode: http.StatusBadRequest,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"bad prompt"}}`)),
						}
					} else {
						upstreamResp = racoonSSE(`data: {"id":"cmpl_ka","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":2}}` + "\n\ndata: [DONE]\n\n")
					}
					svc := &OpenAIGatewayService{
						cfg:          cfg,
						httpUpstream: delayedUpstreamDoer{delay: 5 * time.Second, resp: upstreamResp},
					}
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					var reqBody []byte
					if route == "responses" {
						reqBody = []byte(`{"model":"m","input":"hi","stream":true}`)
					} else {
						reqBody = []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
					}
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(string(reqBody)))
					a := raccoonTestAccount()

					var res *OpenAIForwardResult
					var err error
					if route == "responses" {
						res, err = svc.forwardResponsesViaRawChatCompletions(c.Request.Context(), c, a, reqBody, time.Now())
					} else {
						res, err = svc.forwardAnthropicViaRawChatCompletions(c.Request.Context(), c, a, reqBody, "")
					}

					body := w.Body.String()
					require.Contains(t, body, ": keepalive\n\n", "pre-header keepalive must fire during slow upstream")
					require.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
					for line := range strings.SplitSeq(body, "\n") {
						require.False(t, strings.HasPrefix(line, "{"), "bare JSON must not corrupt SSE stream: %q", body)
					}
					if upstreamErr {
						require.Error(t, err)
						if route == "responses" {
							require.Contains(t, body, "event: response.failed\n")
						} else {
							require.Contains(t, body, "event: error\n")
						}
					} else {
						require.NoError(t, err)
						require.NotNil(t, res)
						require.NotNil(t, res.FirstTokenMs)
						require.Equal(t, 8, res.Usage.InputTokens)
						require.Equal(t, 2, res.Usage.OutputTokens)
					}
				})
			})
		}
	}
}

func TestConvertedChatPartialReconcileTotalOnError(t *testing.T) {
	for _, route := range []string{"responses", "messages"} {
		for _, tc := range []struct {
			name, usage string
			wantOut     int
		}{
			{"total_minus_input", `{"prompt_tokens":100,"total_tokens":135}`, 35},
			{"reasoning_tokens", `{"prompt_tokens":100,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":28}}`, 28},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				wire := `data: {"choices":[{"index":0,"delta":{"reasoning_content":"step"}}],"usage":` + tc.usage + "}\n\n"
				resp := racoonSSE(wire)
				resp.Body = &openAIChatStreamReadErrorCloser{payload: []byte(wire), err: io.ErrUnexpectedEOF}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+route, nil)
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				res, err := runConvertedTest(svc, c, resp, raccoonTestAccount(), route, time.Now())
				require.Error(t, err)
				require.NotNil(t, res)
				require.Equal(t, 100, res.Usage.InputTokens)
				require.Equal(t, tc.wantOut, res.Usage.OutputTokens)
			})
		}
	}
}
