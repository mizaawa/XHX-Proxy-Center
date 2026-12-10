//go:build unit

package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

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
				defer pr.Close()
				defer pw.Close()
				cfg := rawChatCompletionsTestConfig()
				cfg.Gateway.StreamKeepaliveInterval = 5
				cfg.Gateway.StreamDataIntervalTimeout = 25
				w := httptest.NewRecorder()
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
				require.Contains(t, w.Body.String(), ": keepalive\n\n")
				require.NotContains(t, w.Body.String(), "provider-private")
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
		resp, parsed, err := s.readCCUpstreamJSONResponse(c, racoonSSE(body), a, "m", writeOpenAIResponsesFallbackError)
		require.NoError(t, err)
		require.Equal(t, parsed.OutputTokens, resp.Usage.CompletionTokens)
		require.Equal(t, parsed.InputTokens, resp.Usage.PromptTokens)
		require.Equal(t, 2, resp.Usage.PromptTokensDetails.CachedTokens)
	}
}
