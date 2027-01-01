//go:build unit

package handler

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func makeRaccoonTestAccount(id, groupID int64, priority int) *service.Account {
	claims := fmt.Sprintf(`{"iss":"xiaohuanxiong.com/iam","sub":"test-%d","exp":%d}`, id, time.Now().Add(time.Hour).Unix())
	acc := &service.Account{
		ID:          id,
		Name:        fmt.Sprintf("raccoon-%d", id),
		Platform:    service.PlatformRaccoon,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 2,
		Priority:    priority,
		Credentials: map[string]any{
			"access_token":    "fixture." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".unsigned",
			"office_identity": "personal",
		},
	}
	if groupID > 0 {
		acc.AccountGroups = []service.AccountGroup{{AccountID: id, GroupID: groupID}}
		acc.Credentials["model_mapping"] = map[string]any{service.RaccoonDefaultModel: service.RaccoonDefaultModel}
	}
	return acc
}

func newRaccoonRouterWithAccounts(t *testing.T, u service.HTTPUpstream, l *raccoonRetryLedger, accountCount, maxSwitches int, layers ...gin.HandlerFunc) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	repo := &raccoonRetryRepo{}
	l.repo = repo
	for i := range accountCount {
		repo.accounts = append(repo.accounts, *makeRaccoonTestAccount(int64(101+i), 0, i+1))
	}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Gateway.MaxAccountSwitches = maxSwitches
	cfg.Gateway.StreamKeepaliveInterval = 10
	cfg.Gateway.StreamDataIntervalTimeout = 90
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(repo, l, nil, nil, nil, nil, l.bindings, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, u, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	cache := &concurrencyCacheMock{
		acquireUserSlotFn:    func(context.Context, int64, int, string) (bool, error) { return true, nil },
		acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil },
	}
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(cache), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	gid := int64(123)
	key := &service.APIKey{
		ID:      4,
		GroupID: &gid,
		User:    &service.User{ID: 3, Status: service.StatusActive},
		Group:   &service.Group{ID: gid, Platform: service.PlatformRaccoon, Status: service.StatusActive},
	}
	r := gin.New()
	r.Use(layers...)
	r.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), key)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 3, Concurrency: 2})
		c.Next()
	})
	r.POST("/v1/chat/completions", h.ChatCompletions)
	r.POST("/v1/responses", h.Responses)
	r.POST("/v1/messages", h.Messages)
	return r
}

type raccoonScriptedUpstream struct {
	service.HTTPUpstream
	mu    sync.Mutex
	calls []raccoonUpstreamCall
	doFn  func(req *http.Request, body []byte, accountID int64, attempt int) (*http.Response, error)
}

type raccoonUpstreamCall struct {
	AccountID int64
	Body      []byte
}

func (u *raccoonScriptedUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	u.mu.Lock()
	attempt := len(u.calls)
	u.calls = append(u.calls, raccoonUpstreamCall{AccountID: accountID, Body: body})
	fn := u.doFn
	u.mu.Unlock()
	return fn(req, body, accountID, attempt)
}

func (u *raccoonScriptedUpstream) snapshot() []raccoonUpstreamCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]raccoonUpstreamCall(nil), u.calls...)
}

func raccoonRouteBody(route string, stream bool) string {
	data := `"messages":[{"role":"user","content":"hello"}],"max_tokens":32`
	if route == "responses" {
		data = `"input":"hello"`
	}
	return fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, service.RaccoonDefaultModel, stream, data)
}

func raccoonAnswerSSE(id int64, text string, promptTokens, completionTokens, cachedTokens int) *http.Response {
	wire := fmt.Sprintf(
		`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n"+
			`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"type":"thinking_start"},"finish_reason":null}]}`+"\n\n"+
			`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`+"\n\n"+
			"data: [DONE]\n\n",
		id, service.RaccoonDefaultModel,
		id, service.RaccoonDefaultModel,
		id, service.RaccoonDefaultModel,
		text, promptTokens, completionTokens, cachedTokens,
	)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(wire)),
	}
}

func raccoonEmptySSE(id int64, withThinkingStart bool) *http.Response {
	wire := fmt.Sprintf(`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n", id, service.RaccoonDefaultModel)
	if withThinkingStart {
		wire += fmt.Sprintf(`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"type":"thinking_start"},"finish_reason":null}]}`+"\n\n", id, service.RaccoonDefaultModel)
	}
	wire += fmt.Sprintf(`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":0}}`+"\n\n", id, service.RaccoonDefaultModel)
	wire += "data: [DONE]\n\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(wire)),
	}
}

func raccoonReasoningOnlyBrokenSSE(id int64) *http.Response {
	wire := fmt.Sprintf(
		`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n"+
			`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"reasoning_content":"step 1"},"finish_reason":null}]}`+"\n\n",
		id, service.RaccoonDefaultModel,
		id, service.RaccoonDefaultModel,
	)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(io.MultiReader(strings.NewReader(wire), iotest.ErrReader(io.ErrUnexpectedEOF))),
	}
}

func raccoonPartialMeteredBrokenSSE(id int64) *http.Response {
	wire := fmt.Sprintf(
		`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n"+
			`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"content":"partial answer"},"finish_reason":null}],"usage":{"prompt_tokens":20,"completion_tokens":5}}`+"\n\n",
		id, service.RaccoonDefaultModel,
		id, service.RaccoonDefaultModel,
	)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(io.MultiReader(strings.NewReader(wire), iotest.ErrReader(io.ErrUnexpectedEOF))),
	}
}

type cancelOnSecondRead struct {
	first  *strings.Reader
	cancel context.CancelFunc
	done   bool
}

func (r *cancelOnSecondRead) Read(p []byte) (int, error) {
	if !r.done {
		n, err := r.first.Read(p)
		if n > 0 {
			return n, nil
		}
		if errors.Is(err, io.EOF) {
			r.done = true
		}
	}
	r.cancel()
	return 0, context.Canceled
}

func TestRaccoonNonStreamingRecordsFirstTokenMsAndUsage(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route, func(t *testing.T) {
			up := &raccoonScriptedUpstream{
				doFn: func(_ *http.Request, body []byte, accountID int64, _ int) (*http.Response, error) {
					require.True(t, gjson.GetBytes(body, "stream").Bool(), "Raccoon upstream must force stream=true")
					require.True(t, gjson.GetBytes(body, "stream_options.include_usage").Bool(), "Raccoon upstream must request include_usage=true")
					return raccoonAnswerSSE(accountID, "buffered-answer", 15, 6, 4), nil
				},
			}
			ledger := new(raccoonRetryLedger)
			var opsTTFT any
			var opsTTFTSee bool
			captureOps := func(c *gin.Context) {
				c.Next()
				opsTTFT, opsTTFTSee = c.Get(service.OpsTimeToFirstTokenMsKey)
			}
			router := newRaccoonRouterWithAccounts(t, up, ledger, 2, 2, captureOps)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(raccoonRouteBody(route, false)))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
			require.Contains(t, rec.Body.String(), "buffered-answer")

			require.Len(t, ledger.logs, 1)
			entry := ledger.logs[0]
			require.False(t, entry.Stream)
			require.NotNil(t, entry.FirstTokenMs, "non-streaming Raccoon request must record FirstTokenMs")
			require.GreaterOrEqual(t, *entry.FirstTokenMs, 0)
			require.Equal(t, 11, entry.InputTokens)
			require.Equal(t, 6, entry.OutputTokens)
			require.Equal(t, 4, entry.CacheReadTokens)
			require.True(t, opsTTFTSee, "OpsTimeToFirstTokenMsKey must be propagated")
			ttftMs, ok := opsTTFT.(int64)
			require.True(t, ok)
			require.GreaterOrEqual(t, ttftMs, int64(0))
		})
	}
}

func TestRaccoonUnmeteredZeroUsageSkippedAcrossDirectHandlers(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route+"/reasoning_only_read_failure", func(t *testing.T) {
			up := &raccoonScriptedUpstream{
				doFn: func(_ *http.Request, _ []byte, accountID int64, _ int) (*http.Response, error) {
					return raccoonReasoningOnlyBrokenSSE(accountID), nil
				},
			}
			ledger := new(raccoonRetryLedger)
			router := newRaccoonRouterWithAccounts(t, up, ledger, 2, 2)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(raccoonRouteBody(route, true)))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			require.Len(t, up.snapshot(), 1)
			require.Empty(t, ledger.logs, "reasoning-only read failure with 0/0 usage must not create UsageLog")
		})

		t.Run(route+"/client_disconnect_without_usage", func(t *testing.T) {
			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			up := &raccoonScriptedUpstream{
				doFn: func(_ *http.Request, _ []byte, accountID int64, _ int) (*http.Response, error) {
					first := fmt.Sprintf(`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`+"\n\n", accountID, service.RaccoonDefaultModel)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(&cancelOnSecondRead{first: strings.NewReader(first), cancel: cancel}),
					}, nil
				},
			}
			ledger := new(raccoonRetryLedger)
			router := newRaccoonRouterWithAccounts(t, up, ledger, 2, 2)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(raccoonRouteBody(route, true))).WithContext(reqCtx)
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			require.Len(t, up.snapshot(), 1)
			require.Empty(t, ledger.logs, "client disconnect with 0/0 usage must not create UsageLog")
		})

		t.Run(route+"/partial_metered_error_still_recorded", func(t *testing.T) {
			up := &raccoonScriptedUpstream{
				doFn: func(_ *http.Request, _ []byte, accountID int64, _ int) (*http.Response, error) {
					return raccoonPartialMeteredBrokenSSE(accountID), nil
				},
			}
			ledger := new(raccoonRetryLedger)
			router := newRaccoonRouterWithAccounts(t, up, ledger, 2, 2)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(raccoonRouteBody(route, true)))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			require.Len(t, up.snapshot(), 1)
			require.Len(t, ledger.logs, 1, "partial failure with provider-reported usage must still be recorded")
			require.Equal(t, 20, ledger.logs[0].InputTokens)
			require.Equal(t, 5, ledger.logs[0].OutputTokens)
		})
	}
}

func invokeCompositePoolRoute(h *GatewayHandler, route string, c *gin.Context) {
	switch route {
	case "chat/completions":
		h.ChatCompletions(c)
	case "responses":
		h.Responses(c)
	case "messages":
		h.Messages(c)
	}
}

func TestRaccoonUnmeteredZeroUsageSkippedInCompositePool(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route+"/reasoning_only_read_failure", func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{makeRaccoonTestAccount(43101, 41011, 0)})
			h.handler.cfg.Gateway.StreamDataIntervalTimeout = 90
			h.openAIUpstream.respond = func(call compositePoolUpstreamCall, _ int) *http.Response {
				return raccoonReasoningOnlyBrokenSSE(call.AccountID)
			}

			c, _ := h.newRequest(t, "/v1/"+route, raccoonRouteBody(route, true), service.PlatformRaccoon)
			invokeCompositePoolRoute(h.handler, route, c)

			require.Len(t, h.openAIUpstream.snapshot(), 1)
			require.Empty(t, h.usageRepo.snapshot(), "composite pool reasoning-only read failure must not create 0/0 UsageLog")
		})

		t.Run(route+"/client_disconnect_without_usage", func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{makeRaccoonTestAccount(43102, 41011, 0)})
			h.handler.cfg.Gateway.StreamDataIntervalTimeout = 90
			c, _ := h.newRequest(t, "/v1/"+route, raccoonRouteBody(route, true), service.PlatformRaccoon)
			reqCtx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			c.Request = c.Request.WithContext(reqCtx)
			h.openAIUpstream.respond = func(call compositePoolUpstreamCall, _ int) *http.Response {
				first := fmt.Sprintf(`data: {"id":"chat-%d","model":%q,"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`+"\n\n", call.AccountID, service.RaccoonDefaultModel)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(&cancelOnSecondRead{first: strings.NewReader(first), cancel: cancel}),
				}
			}

			invokeCompositePoolRoute(h.handler, route, c)

			require.Len(t, h.openAIUpstream.snapshot(), 1)
			require.Empty(t, h.usageRepo.snapshot(), "composite pool client disconnect with 0/0 usage must not create UsageLog")
		})

		t.Run(route+"/success_propagates_ops_ttft", func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{makeRaccoonTestAccount(43103, 41011, 0)})
			h.handler.cfg.Gateway.StreamDataIntervalTimeout = 90
			h.openAIUpstream.respond = func(call compositePoolUpstreamCall, _ int) *http.Response {
				return raccoonAnswerSSE(call.AccountID, "pool-ok", 16, 7, 2)
			}

			c, rec := h.newRequest(t, "/v1/"+route, raccoonRouteBody(route, false), service.PlatformRaccoon)
			invokeCompositePoolRoute(h.handler, route, c)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "pool-ok")
			logs := h.usageRepo.snapshot()
			require.Len(t, logs, 1)
			require.NotNil(t, logs[0].FirstTokenMs)
			require.Equal(t, 14, logs[0].InputTokens)
			require.Equal(t, 7, logs[0].OutputTokens)
			require.Equal(t, 2, logs[0].CacheReadTokens)

			rawTTFT, ok := c.Get(service.OpsTimeToFirstTokenMsKey)
			require.True(t, ok, "composite pool delegated forward must propagate OpsTimeToFirstTokenMsKey")
			ttftMs, ok := rawTTFT.(int64)
			require.True(t, ok)
			require.GreaterOrEqual(t, ttftMs, int64(0))
		})
	}
}

func TestCompositePoolRaccoonEmptyOutputFailoverAfterOpenerAndKeepalive(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route+"/failover_after_opener_succeeds", func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{
				makeRaccoonTestAccount(43201, 41011, 1),
				makeRaccoonTestAccount(43202, 41011, 2),
			})
			h.handler.cfg.Gateway.StreamDataIntervalTimeout = 90
			h.openAIUpstream.respond = func(call compositePoolUpstreamCall, attempt int) *http.Response {
				if attempt == 0 {
					return raccoonEmptySSE(call.AccountID, true)
				}
				return raccoonAnswerSSE(call.AccountID, "recovered-after-opener", 14, 5, 0)
			}

			c, rec := h.newRequest(t, "/v1/"+route, raccoonRouteBody(route, true), service.PlatformRaccoon)
			invokeCompositePoolRoute(h.handler, route, c)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			body := rec.Body.String()
			require.Contains(t, body, "recovered-after-opener")
			switch route {
			case "responses":
				require.Equal(t, 1, strings.Count(body, "event: response.created"))
			case "messages":
				require.Equal(t, 1, strings.Count(body, "event: message_start"))
			}

			calls := h.openAIUpstream.snapshot()
			require.Len(t, calls, 2)
			require.NotEqual(t, calls[0].AccountID, calls[1].AccountID)

			logs := h.usageRepo.snapshot()
			require.Len(t, logs, 1)
			require.Equal(t, calls[1].AccountID, logs[0].AccountID)
			require.Equal(t, 5, logs[0].OutputTokens)
			require.NotNil(t, logs[0].FirstTokenMs)
		})

		t.Run(route+"/failover_after_keepalive_succeeds", func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{
				makeRaccoonTestAccount(43211, 41011, 1),
				makeRaccoonTestAccount(43212, 41011, 2),
			})
			h.handler.cfg.Gateway.StreamDataIntervalTimeout = 90
			c, rec := h.newRequest(t, "/v1/"+route, raccoonRouteBody(route, true), service.PlatformRaccoon)
			// Simulate pre-header SSE keepalive bytes committed before attempt 1 fails with empty output.
			service.MarkOpenAICompactClientStream(c)
			stopKeepalive := service.StartOpenAICompactSSEKeepalive(c, 5*time.Millisecond)
			defer stopKeepalive()

			h.openAIUpstream.respond = func(call compositePoolUpstreamCall, attempt int) *http.Response {
				if attempt == 0 {
					time.Sleep(25 * time.Millisecond)
					return raccoonEmptySSE(call.AccountID, false)
				}
				return raccoonAnswerSSE(call.AccountID, "recovered-after-keepalive", 12, 4, 0)
			}

			invokeCompositePoolRoute(h.handler, route, c)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			body := rec.Body.String()
			require.Contains(t, body, ": keepalive\n\n", "keepalive bytes should have been flushed")
			require.Contains(t, body, "recovered-after-keepalive")

			calls := h.openAIUpstream.snapshot()
			require.Len(t, calls, 2)
			require.NotEqual(t, calls[0].AccountID, calls[1].AccountID)

			logs := h.usageRepo.snapshot()
			require.Len(t, logs, 1)
			require.Equal(t, calls[1].AccountID, logs[0].AccountID)
			require.Equal(t, 4, logs[0].OutputTokens)
		})

		t.Run(route+"/exhausted_after_opener_emits_sse_error", func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{
				makeRaccoonTestAccount(43221, 41011, 1),
				makeRaccoonTestAccount(43222, 41011, 2),
			})
			h.handler.cfg.Gateway.StreamDataIntervalTimeout = 90
			h.openAIUpstream.respond = func(call compositePoolUpstreamCall, _ int) *http.Response {
				return raccoonEmptySSE(call.AccountID, true)
			}

			c, rec := h.newRequest(t, "/v1/"+route, raccoonRouteBody(route, true), service.PlatformRaccoon)
			invokeCompositePoolRoute(h.handler, route, c)

			calls := h.openAIUpstream.snapshot()
			require.Len(t, calls, 2)
			require.Empty(t, h.usageRepo.snapshot(), "exhausted empty-output failover must write zero UsageLog rows")

			body := rec.Body.String()
			require.NotContains(t, body, "[DONE]")
			require.NotContains(t, body, "response.completed")
			require.NotContains(t, body, "event: message_stop")
			if route == "responses" {
				require.Contains(t, body, "event: response.failed")
			} else {
				require.Contains(t, body, `"error"`)
			}
			_, hasStreamErr := service.GetOpsStreamError(c)
			require.True(t, hasStreamErr, "exhausted stream error must mark OpsStreamError")
		})

		t.Run(route+"/exhausted_after_keepalive_emits_sse_error", func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{
				makeRaccoonTestAccount(43231, 41011, 1),
				makeRaccoonTestAccount(43232, 41011, 2),
			})
			h.handler.cfg.Gateway.StreamDataIntervalTimeout = 90
			c, rec := h.newRequest(t, "/v1/"+route, raccoonRouteBody(route, true), service.PlatformRaccoon)
			service.MarkOpenAICompactClientStream(c)
			stopKeepalive := service.StartOpenAICompactSSEKeepalive(c, 5*time.Millisecond)
			defer stopKeepalive()

			h.openAIUpstream.respond = func(call compositePoolUpstreamCall, attempt int) *http.Response {
				if attempt == 0 {
					time.Sleep(25 * time.Millisecond)
				}
				return raccoonEmptySSE(call.AccountID, false)
			}

			invokeCompositePoolRoute(h.handler, route, c)

			calls := h.openAIUpstream.snapshot()
			require.Len(t, calls, 2)
			require.Empty(t, h.usageRepo.snapshot())

			body := rec.Body.String()
			require.Contains(t, body, ": keepalive\n\n")
			if route == "responses" {
				require.Contains(t, body, "event: response.failed")
			} else {
				require.Contains(t, body, `"error"`)
			}
			_, hasStreamErr := service.GetOpsStreamError(c)
			require.True(t, hasStreamErr)
		})
	}
}

func TestOpenAIFirstOutputFailoverExemptsRaccoonEmptyOutputAndSwitchesBeyondOne(t *testing.T) {
	t.Run("unit_exemption", func(t *testing.T) {
		raccoonErr := &service.UpstreamFailoverError{
			Reason:                   service.RaccoonEmptyOutputReason,
			SafeToFailoverAfterWrite: true,
		}
		count := 0
		for range 5 {
			require.False(t, openAIFirstOutputFailoverExhausted(raccoonErr, &count))
			require.Equal(t, 0, count)
		}

		timeoutErr := &service.UpstreamFailoverError{
			SafeToFailoverAfterWrite: true,
		}
		require.False(t, openAIFirstOutputFailoverExhausted(timeoutErr, &count))
		require.Equal(t, 1, count)
		require.True(t, openAIFirstOutputFailoverExhausted(timeoutErr, &count))
	})

	t.Run("responses_switches_through_three_raccoon_accounts", func(t *testing.T) {
		up := &raccoonScriptedUpstream{
			doFn: func(_ *http.Request, _ []byte, accountID int64, attempt int) (*http.Response, error) {
				if attempt < 2 {
					return raccoonEmptySSE(accountID, true), nil
				}
				return raccoonAnswerSSE(accountID, "third-account-win", 18, 6, 0), nil
			},
		}
		ledger := new(raccoonRetryLedger)
		router := newRaccoonRouterWithAccounts(t, up, ledger, 3, 3)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raccoonRouteBody("responses", true)))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		body := rec.Body.String()
		require.Contains(t, body, "third-account-win")
		require.Equal(t, 1, strings.Count(body, "event: response.created"))
		require.Equal(t, 1, strings.Count(body, "event: response.completed"))

		calls := up.snapshot()
		require.Len(t, calls, 3)
		require.Equal(t, []int64{101, 102, 103}, []int64{calls[0].AccountID, calls[1].AccountID, calls[2].AccountID})
		require.Len(t, ledger.logs, 1)
		require.EqualValues(t, 103, ledger.logs[0].AccountID)
		require.Equal(t, 6, ledger.logs[0].OutputTokens)
	})
}

func TestRaccoonSingleAccountEmptyOutputRetriesOnceThenSucceedsOrExhausts(t *testing.T) {
	prevDelay := raccoonSingleAccountEmptyRetryDelay
	raccoonSingleAccountEmptyRetryDelay = time.Millisecond
	t.Cleanup(func() { raccoonSingleAccountEmptyRetryDelay = prevDelay })

	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route+"/recovers_on_single_retry", func(t *testing.T) {
			up := &raccoonScriptedUpstream{
				doFn: func(_ *http.Request, _ []byte, accountID int64, attempt int) (*http.Response, error) {
					if attempt == 0 {
						return raccoonEmptySSE(accountID, true), nil
					}
					return raccoonAnswerSSE(accountID, "single-account-recovered", 10, 4, 0), nil
				},
			}
			ledger := new(raccoonRetryLedger)
			router := newRaccoonRouterWithAccounts(t, up, ledger, 1, 2)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(raccoonRouteBody(route, true)))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			body := rec.Body.String()
			require.Contains(t, body, "single-account-recovered")
			switch route {
			case "responses":
				require.Equal(t, 1, strings.Count(body, "event: response.created"))
			case "messages":
				require.Equal(t, 1, strings.Count(body, "event: message_start"))
			}

			calls := up.snapshot()
			require.Len(t, calls, 2)
			require.Equal(t, []int64{101, 101}, []int64{calls[0].AccountID, calls[1].AccountID})
			require.Len(t, ledger.logs, 1)
			require.EqualValues(t, 101, ledger.logs[0].AccountID)
			require.Equal(t, 4, ledger.logs[0].OutputTokens)
			require.NotNil(t, ledger.logs[0].FirstTokenMs)
		})

		t.Run(route+"/exhausts_after_single_retry", func(t *testing.T) {
			up := &raccoonScriptedUpstream{
				doFn: func(_ *http.Request, _ []byte, accountID int64, _ int) (*http.Response, error) {
					return raccoonEmptySSE(accountID, true), nil
				},
			}
			ledger := new(raccoonRetryLedger)
			router := newRaccoonRouterWithAccounts(t, up, ledger, 1, 2)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(raccoonRouteBody(route, true)))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			calls := up.snapshot()
			require.Len(t, calls, 2, "single-account fallback must retry at most once")
			require.Empty(t, ledger.logs)
			body := rec.Body.String()
			require.NotContains(t, body, "[DONE]")
			require.NotContains(t, body, "response.completed")
			require.NotContains(t, body, "event: message_stop")
			require.Contains(t, body, "error")
		})
	}
}

func TestRaccoonAccountAttemptsAcrossHandlers(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		for _, tc := range []struct {
			name                      string
			switches, empty, attempts int
			succeeds                  bool
		}{
			{"fifth_succeeds", 10, 4, 5, true},
			{"no_sixth_attempt", 10, 5, 5, false},
			{"lower_configured_limit", 2, 3, 3, false},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				up := &raccoonRetryTransport{empty: tc.empty, signal: true}
				ledger := new(raccoonRetryLedger)
				router := newRaccoonRouterWithAccounts(t, up, ledger, 8, tc.switches)
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(raccoonRouteBody(route, true)))
				req.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(rec, req)
				require.Len(t, up.hits, tc.attempts, rec.Body.String())
				seen := make(map[int64]bool)
				for _, id := range up.hits {
					require.False(t, seen[id], "failed account selected twice: %v", up.hits)
					seen[id] = true
				}
				if tc.succeeds {
					require.Contains(t, rec.Body.String(), "answer")
					require.Len(t, ledger.logs, 1)
					require.Equal(t, up.hits[tc.attempts-1], ledger.logs[0].AccountID)
				} else {
					require.Contains(t, rec.Body.String(), "error")
					require.Empty(t, ledger.logs)
				}
			})
		}
	}
}

func TestRaccoonProtocolRetrySharesDispatchBudget(t *testing.T) {
	for _, rejectedAt := range []int{0, 4} {
		t.Run(fmt.Sprintf("unsupported_max_tokens_at_%d", rejectedAt+1), func(t *testing.T) {
			up := &raccoonScriptedUpstream{
				doFn: func(_ *http.Request, _ []byte, accountID int64, attempt int) (*http.Response, error) {
					if attempt == rejectedAt {
						const body = `{"error":{"code":"unsupported_parameter","param":"max_tokens","message":"Use max_completion_tokens instead"}}`
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(body)),
						}, nil
					}
					return raccoonEmptySSE(accountID, true), nil
				},
			}
			ledger := new(raccoonRetryLedger)
			router := newRaccoonRouterWithAccounts(t, up, ledger, 8, 10)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(raccoonRouteBody("chat/completions", true)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			calls := up.snapshot()
			require.Len(t, calls, 5, rec.Body.String())
			require.Empty(t, ledger.logs)
			if rejectedAt == 0 {
				require.Equal(t, calls[0].AccountID, calls[1].AccountID)
				require.True(t, gjson.GetBytes(calls[1].Body, "max_completion_tokens").Exists())
			}
		})
	}
}
