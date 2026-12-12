//go:build unit

package service

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const firstDeliveryTail = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"

// A complete event, rather than a Write call or just its headers, must be
// readable by an HTTP client while the provider is still withholding finish/usage.
func TestRaccoonFirstEventBeforeUpstreamCompletion(t *testing.T) {
	for _, tc := range []struct {
		route, field string
		account      *Account
	}{
		{"/v1/chat/completions", "content", raccoonTestAccount()},
		{"/v1/chat/completions", "refusal", raccoonTestAccount()},
		{"/v1/chat/completions", "refusal", rawChatCompletionsTestAccount()},
		{"/v1/responses", "content", raccoonTestAccount()},
		{"/v1/messages", "content", raccoonTestAccount()},
		{"/v1/chat/completions", "reasoning_content", raccoonTestAccount()},
		{"/v1/responses", "thinking", raccoonTestAccount()},
		{"/v1/messages", "reasoning_summary", raccoonTestAccount()},
	} {
		t.Run(tc.account.Platform+tc.route+"/"+tc.field, func(t *testing.T) {
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			stream, out := io.Pipe()
			defer func() { _ = stream.Close() }()
			go func() {
				defer func() { _ = out.Close() }()
				// Native Raccoon sometimes stalls before the empty SSE delimiter. A
				// conforming client must be able to dispatch the whole first event now.
				sep, tail := "\n\n", firstDeliveryTail
				finish := ""
				if tc.account.IsRaccoon() {
					sep, tail = "\n", "\n"+tail
					if tc.field == "content" {
						// The provider is already done generating but hasn't sent usage.
						finish = `,"finish_reason":"stop"`
						tail = "\n" + `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}` + "\n\ndata: [DONE]\n\n"
					}
				}
				const preamble = `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n"
				_, _ = io.WriteString(out, preamble+`data: {"choices":[{"index":0,"delta":{"`+tc.field+`":"fixture-first"}`+finish+`}]}`+sep)
				<-gate
				_, _ = io.WriteString(out, tail)
			}()
			result := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, _ := gin.CreateTestContext(w)
				c.Request = r
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
				resp := racoonSSE("")
				resp.Body = stream
				var err error
				switch tc.route {
				case "/v1/chat/completions":
					_, err = svc.streamRawChatCompletions(c, resp, tc.account, "m", "m", "m", nil, nil, time.Now(), openAISilentRefusalMinRequestBodyBytes)
				case "/v1/responses":
					_, err = svc.streamChatCompletionsAsResponses(c, resp, tc.account, "m", nil, nil, false, nil, "m", "m", nil, nil, time.Now())
				case "/v1/messages":
					_, err = svc.streamChatCompletionsAsAnthropic(c, resp, tc.account, "m", "m", "m", nil, nil, time.Now())
				}
				result <- err
			}))
			defer srv.Close()
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+tc.route, nil)
			require.NoError(t, err)
			res, err := srv.Client().Do(req)
			require.NoError(t, err, "first event must not depend on upstream finishing")
			defer func() { _ = res.Body.Close() }()
			reader := bufio.NewReader(res.Body)
			found := false
			for {
				line, err := reader.ReadString('\n')
				require.NoError(t, err)
				if strings.HasPrefix(line, "data:") && strings.Contains(line, "fixture-first") {
					found = true
				}
				if found && strings.TrimSpace(line) == "" {
					break
				}
			}
			release()
			_, err = io.Copy(io.Discard, reader)
			require.NoError(t, err)
			require.NoError(t, <-result)
		})
	}
}

type firstDeliveryRecorder struct {
	*httptest.ResponseRecorder
	firstOutputFlush string
}

func (w *firstDeliveryRecorder) Flush() {
	if w.firstOutputFlush == "" && strings.Contains(w.Body.String(), "fixture-first") {
		w.firstOutputFlush = w.Body.String()
	}
	w.ResponseRecorder.Flush()
}

// When the scanner already has an entire burst, flush at the SSE separator of
// the first semantic event, before parsing/writing the rest of that burst.
func TestRaccoonFirstEventFlushInsideBufferedBurst(t *testing.T) {
	for _, a := range []*Account{raccoonTestAccount(), rawChatCompletionsTestAccount()} {
		t.Run(a.Platform, func(t *testing.T) {
			w := &firstDeliveryRecorder{ResponseRecorder: httptest.NewRecorder()}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			preamble := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"
			first := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture-first\"}}]}\n\n"
			second := strings.Replace(first, "fixture-first", "fixture-second", 1)
			wire := preamble + first + second + firstDeliveryTail
			expected := wire
			if a.IsRaccoon() {
				const trailer = `data: {"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}` + "\n\n"
				expected = strings.Replace(wire, "data: [DONE]", trailer+"data: [DONE]", 1)
			}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
			r, err := svc.streamRawChatCompletions(c, racoonSSE(wire), a, "m", "m", "m", nil, nil, time.Now(), openAISilentRefusalMinRequestBodyBytes)
			require.NoError(t, err)
			require.Equal(t, preamble+first, w.firstOutputFlush)
			require.Equal(t, expected, w.Body.String())
			require.Equal(t, 2, r.Usage.OutputTokens)
		})
	}
}

// Drive the real streaming and RecordUsage paths with distinct upstream times.
// No wall-clock tolerance: an overwritten TTFT would be exactly 11000, not 2000.
func TestRaccoonThinkingFirstTokenInUsageLog(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		for _, tc := range []struct{ name, delta, reasoning string }{
			{"canonical", `{"reasoning_content":"step"}`, "step"},
			{"API-key relay", `{"reasoning_content":"step"}`, "step"},
			{"alias", `{"reasoning_content":"","thinking":"step"}`, "step"},
			{"summary", `{"reasoning_summary":"step"}`, "step"},
			{"start without text", `{"type":"thinking_start"}`, " "},
			{"no upstream signal", `{"role":"assistant","reasoning_content":""}`, ""},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				a := raccoonTestAccount()
				if tc.name == "API-key relay" {
					a = rawChatCompletionsTestAccount()
				}
				var result *OpenAIForwardResult
				synctest.Test(t, func(t *testing.T) {
					pr, pw := io.Pipe()
					defer pr.Close()
					defer pw.Close()
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					c.Request = httptest.NewRequest("POST", "/v1/"+route, nil)
					svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
					resp := racoonSSE("")
					resp.Body = pr
					start := time.Now()
					done := make(chan error, 1)
					go func() {
						var err error
						if route == "chat/completions" {
							result, err = svc.streamRawChatCompletions(c, resp, a, "m", "m", "m", nil, nil, start, openAISilentRefusalMinRequestBodyBytes)
						} else {
							result, err = runConvertedTest(svc, c, resp, a, route, start)
						}
						done <- err
					}()
					write := func(wire string) { _, err := io.WriteString(pw, wire); require.NoError(t, err); synctest.Wait() }
					delta := func(d string) string { return `data: {"choices":[{"index":0,"delta":` + d + `}]}` + "\n\n" }
					time.Sleep(time.Second)
					write(": ping\n\n" + delta(`{"role":"assistant","reasoning_content":null}`) + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1}}\n\n")
					clientText := func() string {
						var out strings.Builder
						for line := range strings.SplitSeq(w.Body.String(), "\n") {
							if p, ok := extractOpenAISSEDataLine(line); ok {
								out.WriteString(fixtureClientText(route, p))
							}
						}
						return out.String()
					}
					require.Empty(t, clientText(), "no marker on role/usage/keepalive alone")
					time.Sleep(time.Second)
					write(delta(tc.delta))
					if tc.reasoning == " " {
						write(delta(tc.delta))
					} // repeat notifications aren't extra output
					require.Empty(t, clientText(), "reasoning is not a synthetic text token")
					var early []string
					for line := range strings.SplitSeq(w.Body.String(), "\n") {
						p, ok := extractOpenAISSEDataLine(line)
						if !ok {
							continue
						}
						var v gjson.Result
						switch route {
						case "chat/completions":
							v = gjson.Get(p, "choices.0.delta.reasoning_content")
						case "responses":
							if gjson.Get(p, "type").Str == "response.reasoning_summary_text.delta" {
								v = gjson.Get(p, "delta")
							}
						case "messages":
							if gjson.Get(p, "delta.type").Str == "thinking_delta" {
								v = gjson.Get(p, "delta.thinking")
							}
						}
						if v.Type == gjson.String && v.Str != "" {
							early = append(early, v.Str)
						}
					}
					if tc.reasoning != "" && tc.reasoning != " " {
						require.Equal(t, []string{tc.reasoning}, early)
						require.True(t, w.Flushed)
					} else {
						require.Empty(t, early)
					}
					time.Sleep(9 * time.Second)
					write(delta(`{"content":"answer"}`))
					time.Sleep(time.Second)
					write(firstDeliveryTail)
					require.NoError(t, <-done)
					require.NotNil(t, result)
					require.NotNil(t, result.RawChatFirstTextFlushMs)
					require.Equal(t, 11000, *result.RawChatFirstTextFlushMs)
					require.Equal(t, 12*time.Second, result.Duration)
				})
				usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
				billing := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
				require.NoError(t, billing.RecordUsage(context.Background(), &OpenAIRecordUsageInput{Result: result, Account: a, User: &User{ID: 2}, APIKey: &APIKey{ID: 3, Group: &Group{RateMultiplier: 1}}, APIKeyService: &openAIRecordUsageAPIKeyQuotaStub{}}))
				require.NotNil(t, usageRepo.lastLog)
				require.NotNil(t, usageRepo.lastLog.FirstTokenMs)
				want := 2000
				if tc.reasoning == "" {
					want = 11000
				}
				require.Equal(t, want, *usageRepo.lastLog.FirstTokenMs)
				require.Equal(t, result.FirstTokenMs, usageRepo.lastLog.FirstTokenMs)
				require.Equal(t, 7, usageRepo.lastLog.InputTokens)
				require.Equal(t, 2, usageRepo.lastLog.OutputTokens)
			})
		}
	}
}
