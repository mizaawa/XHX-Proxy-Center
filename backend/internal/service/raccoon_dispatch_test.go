//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRaccoonDispatchHi(t *testing.T) {
	a := raccoonTestAccount()
	a.Proxy = &Proxy{ID: 17, Protocol: "http", Host: "proxy.invalid", Port: 8080}
	a.ProxyID = &a.Proxy.ID
	a.Credentials["model_mapping"] = map[string]any{"public": RaccoonDefaultModel}
	const wire = `data: {"id":"fixture","model":"internal-model","choices":[{"index":0,"delta":{"content":"OK"}}]}` + "\n\n" + firstDeliveryTail
	rec := &httpUpstreamRecorder{resp: racoonSSE(wire)}
	s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: rec, accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}}
	admin := &AccountTestService{httpUpstream: rec, openaiGatewayService: s}
	probeCtx := adaptiveProtocolTestContext("/test", nil)
	require.NoError(t, admin.testRaccoonAccountConnection(probeCtx, a, "public", ""))
	probeTiming := raccoonTiming(probeCtx)
	require.NotNil(t, probeTiming.probeFirstData)
	require.NotNil(t, probeTiming.probeFirstOutput)
	require.NotNil(t, probeTiming.probeTextFlush)
	require.Len(t, rec.requests, 1)
	probe, probeBody := rec.lastReq, rec.lastBody
	require.Equal(t, a.Proxy.URL(), rec.lastProxyURL)
	require.Equal(t, RaccoonChatURL, probe.URL.String())
	for _, in := range routingMatrixIngresses() {
		if in.name == "chat_responses_shape" {
			continue
		}
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%t", in.name, stream), func(t *testing.T) {
				body := strings.Replace(string(routingMatrixCase{ingress: in, model: "public"}.body()), `"hello"`, `"hi"`, 1)
				if stream {
					body = strings.Replace(body, `"stream":false`, `"stream":true`, 1)
				}
				c := adaptiveProtocolTestContext(in.path, []byte(body))
				c.Request.Header.Set("User-Agent", "fixture-client")
				c.Request.Header.Set("Accept-Language", "zh-CN")
				rec.resp = racoonSSE(wire)
				before := len(rec.requests)
				var res *OpenAIForwardResult
				var err error
				switch in.name {
				case "chat":
					res, err = s.ForwardAsChatCompletions(c.Request.Context(), c, a, []byte(body), "", "")
				case "responses":
					res, err = s.Forward(c.Request.Context(), c, a, []byte(body))
				case "messages":
					res, err = s.ForwardAsAnthropic(c.Request.Context(), c, a, []byte(body), "", "")
				default:
					t.Fatalf("unexpected ingress %s", in.name)
				}
				require.NoError(t, err)
				require.NotNil(t, res)
				require.Equal(t, stream, res.Stream)
				require.NotNil(t, res.FirstTokenMs)
				require.Equal(t, 7, res.Usage.InputTokens)
				require.Equal(t, 2, res.Usage.OutputTokens)
				require.Len(t, rec.requests, before+1)
				require.Equal(t, 1, raccoonTiming(c).dispatches)
				req := rec.lastReq
				require.Equal(t, probe.URL.String(), req.URL.String())
				require.Equal(t, a.Proxy.URL(), rec.lastProxyURL)
				require.Equal(t, HTTPUpstreamProfileFromContext(probe.Context()), HTTPUpstreamProfileFromContext(req.Context()))
				require.True(t, req.Header.Get("Authorization") == probe.Header.Get("Authorization"))
				got := gjson.ParseBytes(rec.lastBody)
				require.NotEmpty(t, req.Header.Get(raccoonSessionIDHeader))
				require.NotEmpty(t, req.Header.Get(raccoonTurnIDHeader))
				require.Equal(t, "hi", got.Get("messages.0.content").Str)
				require.Equal(t, "user", got.Get("messages.0.role").Str)
				require.Equal(t, RaccoonDefaultModel, got.Get("model").Str)
				require.True(t, got.Get("stream").Bool(), "Raccoon must always stream upstream")
				require.True(t, got.Get("stream_options.include_usage").Bool(), "Raccoon must always request stream usage")
				require.False(t, got.Get("raccoon_thinking_level").Exists())
				require.Equal(t, probe.Header.Get("Accept-Encoding"), req.Header.Get("Accept-Encoding"))
				require.Equal(t, probe.Header.Get("Accept"), req.Header.Get("Accept"))
				if in.name == "chat" {
					require.JSONEq(t, string(probeBody), string(rec.lastBody))
				}
				if !stream {
					require.Equal(t, "application/json; charset=utf-8", c.Writer.Header().Get("Content-Type"))
				}
			})
		}
	}
}

func TestRaccoonNonStreamBufferedSSECapturesTTFTAndUsage(t *testing.T) {
	for _, in := range routingMatrixIngresses() {
		if in.name == "chat_responses_shape" {
			continue
		}
		t.Run(in.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pr, pw := io.Pipe()
				defer func() { _ = pr.Close() }()
				upstreamResp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       pr,
				}
				cfg := rawChatCompletionsTestConfig()
				cfg.Security.ResponseHeaders = config.ResponseHeaderConfig{Enabled: true, AdditionalAllowed: []string{"Content-Type"}}
				rec := &httpUpstreamRecorder{resp: upstreamResp}
				s := &OpenAIGatewayService{
					cfg:                  cfg,
					httpUpstream:         rec,
					responseHeaderFilter: compileResponseHeaderFilter(cfg),
				}
				a := raccoonTestAccount()
				a.Credentials["model_mapping"] = map[string]any{"public-alias": RaccoonDefaultModel}
				body := routingMatrixCase{ingress: in, model: "public-alias"}.body()
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, in.path, bytes.NewReader(body))
				start := time.Now()
				BeginRaccoonDispatchTiming(c, start, false)

				done := make(chan struct{})
				var res *OpenAIForwardResult
				var err error
				go func() {
					defer close(done)
					switch in.name {
					case "chat":
						res, err = s.ForwardAsChatCompletions(c.Request.Context(), c, a, body, "", "")
					case "responses":
						res, err = s.Forward(c.Request.Context(), c, a, body)
					case "messages":
						res, err = s.ForwardAsAnthropic(c.Request.Context(), c, a, body, "", "")
					}
				}()

				time.Sleep(2 * time.Second)
				_, writeErr := io.WriteString(pw, `data: {"id":"cmpl_buf","model":"internal-model","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"}}]}`+"\n\n")
				require.NoError(t, writeErr)
				synctest.Wait()
				time.Sleep(3 * time.Second)
				_, writeErr = io.WriteString(pw, `data: {"id":"cmpl_buf","model":"internal-model","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15}}`+"\n\ndata: [DONE]\n\n")
				require.NoError(t, writeErr)
				require.NoError(t, pw.Close())
				<-done

				require.NoError(t, err)
				require.NotNil(t, res)
				require.False(t, res.Stream)
				require.NotNil(t, res.FirstTokenMs)
				require.Equal(t, 2000, *res.FirstTokenMs)
				require.EqualValues(t, 5000, res.Duration.Milliseconds())
				require.Equal(t, 11, res.Usage.InputTokens)
				require.Equal(t, 4, res.Usage.OutputTokens)
				require.Equal(t, "internal-model", res.UpstreamResponseModel)
				require.True(t, gjson.GetBytes(rec.lastBody, "stream").Bool())
				require.True(t, gjson.GetBytes(rec.lastBody, "stream_options.include_usage").Bool())
				require.Equal(t, "identity", rec.lastReq.Header.Get("Accept-Encoding"))
				require.Equal(t, "application/json; charset=utf-8", w.Header().Get("Content-Type"))
				require.True(t, gjson.ValidBytes(w.Body.Bytes()), "client must receive valid JSON, got %q", w.Body.String())
				require.Equal(t, "public-alias", gjson.GetBytes(w.Body.Bytes(), "model").String())
				switch in.name {
				case "chat":
					require.Equal(t, "Hello world", gjson.GetBytes(w.Body.Bytes(), "choices.0.message.content").String())
				case "responses":
					require.Equal(t, "Hello world", gjson.GetBytes(w.Body.Bytes(), "output.0.content.0.text").String())
				case "messages":
					require.Equal(t, "Hello world", gjson.GetBytes(w.Body.Bytes(), "content.0.text").String())
				}
			})
		})
	}
}

type raccoonTimedRepo struct {
	schedulerTestOpenAIAccountRepo
	delay time.Duration
}

func (r raccoonTimedRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	time.Sleep(r.delay)
	return r.schedulerTestOpenAIAccountRepo.GetByID(ctx, id)
}

type raccoonTimedUpstream struct {
	HTTPUpstream
	delay, bodyDelay time.Duration
}

type raccoonDelayedFixtureBody struct {
	io.ReadCloser
	delay time.Duration
}

func (b *raccoonDelayedFixtureBody) Read(p []byte) (int, error) {
	time.Sleep(b.delay)
	b.delay = 0
	return b.ReadCloser.Read(p)
}

func (u raccoonTimedUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	trace := httptrace.ContextClientTrace(req.Context())
	time.Sleep(30 * time.Millisecond)
	trace.GotConn(httptrace.GotConnInfo{Reused: true})
	time.Sleep(10 * time.Millisecond)
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	time.Sleep(u.delay)
	trace.GotFirstResponseByte()
	resp := racoonSSE(`data: {"choices":[{"index":0,"delta":{"content":"OK"}}]}` + "\n\n" + firstDeliveryTail)
	resp.Body = &raccoonDelayedFixtureBody{resp.Body, u.bodyDelay}
	return resp, nil
}

func TestRaccoonDispatchTimingSeparatesCredentialAndUpstream(t *testing.T) {
	for _, tc := range []struct {
		name               string
		db, provider, body time.Duration
	}{
		{"slow-credential", 10 * time.Second, time.Second, 0},
		{"slow-headers", time.Second, 10 * time.Second, 0},
		{"slow-body", time.Second, time.Second, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := raccoonTestAccount()
				s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: raccoonTimedRepo{schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}, tc.db}, httpUpstream: raccoonTimedUpstream{delay: tc.provider, bodyDelay: tc.body}}
				body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
				c := adaptiveProtocolTestContext("/v1/chat/completions", body)
				BeginRaccoonDispatchTiming(c, time.Now(), true)
				time.Sleep(5 * time.Millisecond) // handler mapping before entering the forwarder
				result, err := s.ForwardAsChatCompletions(c.Request.Context(), c, a, body, "", "")
				require.NoError(t, err)
				require.NotNil(t, result.FirstTokenMs)
				require.Equal(t, 11045, *result.FirstTokenMs)
				require.EqualValues(t, 11045, result.Duration.Milliseconds())
				core, logs := observer.New(zap.InfoLevel)
				zap.New(core).Info("dispatch", RaccoonDispatchFields(c)...)
				fields := logs.TakeAll()[0].ContextMap()
				require.Equal(t, tc.db.Milliseconds(), fields["credential_ms"])
				require.Equal(t, 5+tc.db.Milliseconds(), fields["dispatch_start_ms"])
				require.Equal(t, true, fields["connection_reused"])
				require.EqualValues(t, 30, fields["dispatch_to_conn_ms"])
				require.EqualValues(t, 10, fields["conn_to_upload_ms"])
				require.EqualValues(t, 11045-tc.body.Milliseconds(), fields["response_start_ms"])
				require.EqualValues(t, 11045-tc.body.Milliseconds(), fields["headers_at_ms"])
				require.EqualValues(t, 11045, fields["forward_first_read_ms"])
				require.Equal(t, false, fields["upstream_decompressed"])
				require.Equal(t, tc.provider.Milliseconds(), c.GetInt64(OpsRaccoonPostUploadHeadersMsKey))
				BeginRaccoonDispatchTiming(c, time.Now(), false)
				require.Nil(t, c.MustGet(OpsRaccoonPostUploadHeadersMsKey))
				require.Empty(t, raccoonTiming(c).transport)
			})
		})
	}
}

func TestRaccoonDispatchBusyAffinity(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	group := &Group{ID: 5, Platform: PlatformRaccoon}
	a, b := raccoonTestAccount(), raccoonTestAccount()
	a.ID, b.ID = 41, 42
	a.GroupIDs, b.GroupIDs = []int64{group.ID}, []int64{group.ID}
	for _, advanced := range []bool{false, true} {
		openAIAdvancedSchedulerSettingCache.Store(&cachedOpenAIAdvancedSchedulerSetting{enabled: advanced, lbTopKOverride: 1, expiresAt: time.Now().Add(time.Minute).UnixNano()})
		for _, tc := range []struct {
			name      string
			key, want int64
			wait      bool
		}{
			{"other-key", 2, b.ID, false}, {"same-key", 1, b.ID, false},
			{"explicit", 1, b.ID, false}, {"multi-turn", 1, b.ID, false},
			{"both-busy", 1, a.ID, true}, {"excluded", 1, a.ID, true}, {"idle", 1, a.ID, false},
		} {
			if advanced && (tc.name == "explicit" || tc.name == "multi-turn") {
				tc.want, tc.wait = a.ID, true
			}
			t.Run(fmt.Sprintf("advanced=%t/%s", advanced, tc.name), func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Gateway.Scheduling = config.GatewaySchedulingConfig{LoadBatchEnabled: true, StickySessionMaxWaiting: 3, StickySessionWaitTimeout: 120 * time.Second, FallbackMaxWaiting: 100, FallbackWaitTimeout: 30 * time.Second}
				cfg.Gateway.OpenAIScheduler.StickyEscapeTTFTMs = 15000 // disable optional escape
				cfg.Gateway.OpenAIWS.SessionHashReadOldFallback, cfg.Gateway.OpenAIWS.SessionHashDualWriteOld = true, true
				busy := schedulerTestConcurrencyCache{
					loadMap:        map[int64]*AccountLoadInfo{a.ID: {AccountID: a.ID, LoadRate: 100}},
					acquireResults: map[int64]bool{a.ID: tc.name == "idle", b.ID: tc.name != "both-busy"},
				}
				if tc.name == "both-busy" {
					busy.loadMap[b.ID] = &AccountLoadInfo{AccountID: b.ID, LoadRate: 100}
				}
				s := &OpenAIGatewayService{
					cfg: cfg, accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{*a, *b}},
					cache: &schedulerTestGatewayCache{}, concurrencyService: NewConcurrencyService(busy),
				}
				body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
				session := func(id int64) (*gin.Context, string) {
					c := adaptiveProtocolTestContext("/v1/chat/completions", body)
					c.Set("api_key", &APIKey{ID: id, Group: group, GroupID: &group.ID})
					if tc.name == "explicit" {
						c.Request.Header.Set("Session-ID", "fixture")
					}
					return c, s.GenerateSessionHash(c, body)
				}
				first, h1 := session(1)
				require.NotEmpty(t, h1)
				require.NoError(t, s.BindStickySession(first.Request.Context(), &group.ID, h1, a.ID))
				if tc.name == "multi-turn" {
					body = []byte(`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"OK"},{"role":"user","content":"next"}]}`)
				}
				excluded := map[int64]struct{}{}
				if tc.name == "excluded" {
					excluded[b.ID] = struct{}{}
				}
				c, h2 := session(tc.key)
				pick, decision, err := s.SelectAccountWithSchedulerForCapability(c.Request.Context(), &group.ID, "", h2, "m", excluded, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true, PlatformRaccoon)
				require.NoError(t, err)
				require.NotNil(t, pick)
				if pick.ReleaseFunc != nil {
					defer pick.ReleaseFunc()
				}
				t.Logf("hash match=%t layer=%s account=%d wait=%t", h1 == h2, decision.Layer, pick.Account.ID, pick.WaitPlan != nil)
				require.Equal(t, tc.want, pick.Account.ID)
				require.Equal(t, tc.key == 1, h1 == h2)
				require.Equal(t, tc.key == 1, openAILegacySessionHashFromContext(first.Request.Context()) == openAILegacySessionHashFromContext(c.Request.Context()))
				require.NotContains(t, excluded, a.ID)
				original, err := s.getStickySessionAccountID(first.Request.Context(), &group.ID, h1)
				require.NoError(t, err)
				require.Equal(t, a.ID, original)
				if tc.wait {
					require.NotNil(t, pick.WaitPlan)
					require.Equal(t, cfg.Gateway.Scheduling.StickySessionWaitTimeout, pick.WaitPlan.Timeout)
					return
				}
				require.True(t, pick.Acquired)
				require.Nil(t, pick.WaitPlan)
			})
		}
	}
}

func TestRaccoonDispatchAffinityScope(t *testing.T) {
	for _, tc := range []struct {
		name, platform, body, header string
		weak                         bool
	}{
		{"chat", PlatformRaccoon, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "", true},
		{"responses", PlatformRaccoon, `{"model":"m","input":"hi"}`, "", true},
		{"messages", PlatformRaccoon, `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`, "", true},
		{"previous", PlatformRaccoon, `{"model":"m","input":"hi","previous_response_id":"resp_123"}`, "", false},
		{"prompt-cache", PlatformRaccoon, `{"model":"m","input":"hi","prompt_cache_key":"key"}`, "", false},
		{"native", PlatformRaccoon, `{"model":"m","input":"hi"}`, raccoonSessionIDHeader, false},
		{"metadata", PlatformRaccoon, `{"model":"m","input":"hi","metadata":{"session_id":"fixture"}}`, "", false},
		{"other-platform", PlatformOpenAI, `{"model":"m","input":"hi"}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			c := adaptiveProtocolTestContext("/v1/responses", body)
			c.Set("api_key", &APIKey{ID: 123, Group: &Group{Platform: tc.platform}})
			if tc.header != "" {
				c.Request.Header.Set(tc.header, "fixture")
			}
			hash := new(OpenAIGatewayService).GenerateSessionHash(c, body)
			require.NotEmpty(t, hash)
			require.Equal(t, tc.weak, isRaccoonInitialContentAffinity(c.Request.Context(), hash))
			if tc.platform != PlatformRaccoon {
				unscoped, _ := deriveOpenAIBodySessionHashes(body, false)
				require.Equal(t, unscoped, hash)
			}
		})
	}
}
