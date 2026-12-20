//go:build unit

package handler

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// No provider network access. The production handlers still perform credential
// selection, dispatch, SSE conversion, failover exclusion and usage recording.
type raccoonRetryTransport struct {
	service.HTTPUpstream
	hits      []int64
	empty     int
	signal    bool
	earlyZero bool
}

func (u *raccoonRetryTransport) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	u.hits = append(u.hits, id)
	frame := func(delta string, ending string, usage string) string {
		return fmt.Sprintf(`data: {"id":"chat-%d","model":"%s","choices":[{"index":0,"delta":%s,"finish_reason":%s}]%s}`+"\n\n", id, service.RaccoonDefaultModel, delta, ending, usage)
	}
	wire := frame(`{"role":"assistant"}`, "null", "")
	if u.signal || u.empty == 0 {
		wire += frame(`{"type":"thinking_start"}`, "null", "")
	}
	if u.empty > 0 {
		u.empty--
		wire += frame(`{}`, `"stop"`, `,"usage":{"prompt_tokens":99,"completion_tokens":0}`)
	} else {
		usage := `,"usage":{"input_tokens":12,"prompt_cache_hit_tokens":3}`
		if u.earlyZero {
			usage = `,"usage":{"prompt_tokens":12,"completion_tokens":0,"prompt_cache_hit_tokens":3}`
			wire += `data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":0}}` + "\n\n"
		}
		wire += frame(`{"content":"answer"}`, `"stop"`, usage)
		wire += "data: {\"choices\":[],\"usage\":{\"output_tokens\":4}}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0}}\n\n"
	}
	wire += "data: [DONE]\n\n"
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}, nil
}

func TestRaccoonChatFirstUsageIsNotPlaceholder(t *testing.T) {
	up := &raccoonRetryTransport{earlyZero: true}
	ledger := new(raccoonRetryLedger)
	router := newRaccoonRetryRouter(t, up, ledger)
	rec := httptest.NewRecorder()
	const body = `{"model":"` + service.RaccoonDefaultModel + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var outputs []int64
	var text string
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		p, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		text += gjson.Get(p, "choices.0.delta.content").Str
		if usage := gjson.Get(p, "usage"); usage.IsObject() {
			outputs = append(outputs, usage.Get("completion_tokens").Int())
		}
	}
	require.Equal(t, "answer", text)
	require.Equal(t, []int64{4, 4}, outputs, "first usage and final SDK trailer must agree")
	require.Len(t, ledger.logs, 1)
	require.Equal(t, 4, ledger.logs[0].OutputTokens)
}

type raccoonRetryLedger struct {
	service.UsageLogRepository
	logs     []service.UsageLog
	bindings service.GatewayCache
	repo     *raccoonRetryRepo
}

func (l *raccoonRetryLedger) CreateBestEffort(_ context.Context, r *service.UsageLog) error {
	l.logs = append(l.logs, *r)
	return nil
}

func newRaccoonRetryRouter(t *testing.T, u service.HTTPUpstream, l *raccoonRetryLedger, layers ...gin.HandlerFunc) *gin.Engine {
	t.Helper()
	repo := &raccoonRetryRepo{}
	l.repo = repo
	for i := range 2 {
		claims := fmt.Sprintf(`{"iss":"xiaohuanxiong.com/iam","sub":"test-%d","exp":%d}`, i, time.Now().Add(time.Hour).Unix())
		repo.accounts = append(repo.accounts, service.Account{ID: int64(101 + i), Name: "test", Platform: service.PlatformRaccoon, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: i + 1, Credentials: map[string]any{"access_token": "fixture." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".unsigned", "office_identity": "personal"}})
	}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Gateway.MaxAccountSwitches = 2
	cfg.Gateway.StreamKeepaliveInterval = 10
	cfg.Gateway.StreamDataIntervalTimeout = 90
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(repo, l, nil, nil, nil, nil, l.bindings, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, u, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	cache := &concurrencyCacheMock{acquireUserSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil }, acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil }}
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(cache), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	gid := int64(123)
	key := &service.APIKey{ID: 4, GroupID: &gid, User: &service.User{ID: 3, Status: service.StatusActive}, Group: &service.Group{ID: gid, Platform: service.PlatformRaccoon, Status: service.StatusActive}}
	r := gin.New()
	r.Use(layers...)
	r.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), key)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 3, Concurrency: 1})
		c.Next()
	})
	r.POST("/v1/chat/completions", h.ChatCompletions)
	r.POST("/v1/responses", h.Responses)
	r.POST("/v1/messages", h.Messages)
	return r
}
func TestRaccoonEmptyRetryScheduleSevenOfTen(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route, func(t *testing.T) {
			up := new(raccoonRetryTransport)
			ledger := new(raccoonRetryLedger)
			router := newRaccoonRetryRouter(t, up, ledger)
			data := `"messages":[{"role":"user","content":"hello"}],"max_tokens":32`
			if route == "responses" {
				data = `"input":"hello"`
			}
			body := `{"model":"` + service.RaccoonDefaultModel + `","stream":true,` + data + `}`
			call := func() string {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(rec, req)
				return rec.Body.String()
			}
			for request := range 10 {
				before := len(up.hits)
				up.signal = request%2 == 0
				if request < 7 {
					up.empty = 1
				}
				wire := call()
				require.Contains(t, wire, "answer")
				attempts := up.hits[before:]
				if request < 7 {
					require.Len(t, attempts, 2)
					require.NotEqual(t, attempts[0], attempts[1])
				} else {
					require.Len(t, attempts, 1)
				}
				var text string
				var starts, ends int
				var output int64
				for line := range strings.SplitSeq(wire, "\n") {
					p, ok := strings.CutPrefix(line, "data: ")
					if !ok {
						continue
					}
					key := gjson.Get(p, "type").Str
					switch route {
					case "chat/completions":
						text += gjson.Get(p, "choices.0.delta.content").Str
						if gjson.Get(p, "choices.0.finish_reason").Str != "" {
							ends++
							output = gjson.Get(p, "usage.completion_tokens").Int()
						}
					case "responses":
						switch key {
						case "response.created":
							starts++
						case "response.output_text.delta":
							text += gjson.Get(p, "delta").Str
						case "response.completed":
							ends++
							output = gjson.Get(p, "response.usage.output_tokens").Int()
						}
					case "messages":
						switch key {
						case "message_start":
							starts++
						case "content_block_delta":
							text += gjson.Get(p, "delta.text").Str
						case "message_delta":
							ends++
							output = gjson.Get(p, "usage.output_tokens").Int()
						}
					}
				}
				if route != "chat/completions" {
					require.Equal(t, 1, starts)
				}
				require.Equal(t, "answer", text, "the role-only opener must not inject a leading space")
				require.Equal(t, 1, ends)
				require.EqualValues(t, 4, output)
				require.Len(t, ledger.logs, request+1)
				entry := ledger.logs[request]
				require.Equal(t, attempts[len(attempts)-1], entry.AccountID)
				require.Equal(t, 9, entry.InputTokens) // the other 3 prompt tokens are in the cache-read bucket
				require.Equal(t, 4, entry.OutputTokens)
				require.Equal(t, 3, entry.CacheReadTokens)
			}
			require.Len(t, up.hits, 17)
			up.signal = true
			up.empty = 5
			wire := call()
			require.Len(t, up.hits, 19)
			require.Len(t, ledger.logs, 10)
			require.NotContains(t, wire, "[DONE]")
			require.NotContains(t, wire, "response.completed")
			require.NotContains(t, wire, "event: message_stop")
			require.Contains(t, wire, "error")
		})
	}
}

type raccoonRetryRepo struct{ grokCredentialHandlerRepo }

func (r *raccoonRetryRepo) UpdateRaccoonPointsCooldownIfUnchanged(_ context.Context, a *service.Account, until *time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.accounts {
		if r.accounts[i].ID == a.ID {
			r.accounts[i].TempUnschedulableUntil = until
			r.accounts[i].TempUnschedulableReason = service.RaccoonPointsCooldownReason
			return true, nil
		}
	}
	return false, nil
}

type raccoonQuotaTransport struct {
	raccoonRetryTransport
	allExhausted bool
	sessions     []string
}

func (u *raccoonQuotaTransport) Do(req *http.Request, proxy string, id int64, concurrency int) (*http.Response, error) {
	u.sessions = append(u.sessions, req.Header.Get("X-RACCOON-Session-ID"))
	if id == 101 || u.allExhausted {
		u.hits = append(u.hits, id)
		const rejected = `{"error":{"code":1000007,"message":"积分余额不足，请充值后重试","type":"invalid_request_error"}}`
		return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(rejected))}, nil
	}
	return u.raccoonRetryTransport.Do(req, proxy, id, concurrency)
}

func TestRaccoonPointsFailoverAcrossHandlers(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route, func(t *testing.T) {
			up := new(raccoonQuotaTransport)
			bindings := &raccoonTestBindings{owners: make(map[string]int64)}
			ledger := &raccoonRetryLedger{bindings: bindings}
			router := newRaccoonRetryRouter(t, up, ledger)
			data := `"messages":[{"role":"user","content":"hello"}],"max_tokens":32`
			if route == "responses" {
				data = `"input":"hello"`
			}
			body := `{"model":"` + service.RaccoonDefaultModel + `","stream":true,` + data + `}`
			for round := range 2 {
				if round == 1 {
					// The former highest-priority account has recovered. Only a real
					// sticky binding can keep the next turn on the failover account.
					ledger.repo.mu.Lock()
					ledger.repo.accounts[0].TempUnschedulableUntil = nil
					ledger.repo.accounts[0].TempUnschedulableReason = ""
					ledger.repo.mu.Unlock()
					body = strings.Replace(body, "hello", "next question", 1)
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/v1/"+route, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Claude-Code-Session-Id", "fixture-one")
				if round == 0 {
					req.Header.Set("User-Agent", "test-sdk/1")
				}
				router.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "answer")
				require.NotContains(t, rec.Body.String(), "积分余额不足")
			}
			require.Equal(t, []int64{101, 102, 102}, up.hits)
			require.NotEmpty(t, bindings.owners)
			require.NotEmpty(t, up.sessions[1])
			require.NotEqual(t, up.sessions[0], up.sessions[1])
			require.Equal(t, up.sessions[1], up.sessions[2])
			require.Len(t, ledger.logs, 2)
			for _, entry := range ledger.logs {
				require.EqualValues(t, 102, entry.AccountID)
			}
		})
	}
}

func TestRaccoonPointsAllExhausted(t *testing.T) {
	up := &raccoonQuotaTransport{allExhausted: true}
	ledger := new(raccoonRetryLedger)
	router := newRaccoonRetryRouter(t, up, ledger)
	body := `{"model":"` + service.RaccoonDefaultModel + `","stream":false,"messages":[{"role":"user","content":"hello"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, []int64{101, 102}, up.hits)
	require.Empty(t, ledger.logs)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "points")
	require.NotContains(t, rec.Body.String(), "1000007")
}

type raccoonTestBindings struct {
	service.GatewayCache
	owners map[string]int64
}

func (b raccoonTestBindings) GetSessionAccountID(_ context.Context, _ int64, key string) (int64, error) {
	if id := b.owners[key]; id > 0 {
		return id, nil
	}
	return 0, service.ErrStickySessionNotFound
}
func (b raccoonTestBindings) SetSessionAccountID(_ context.Context, _ int64, key string, id int64, _ time.Duration) error {
	b.owners[key] = id
	return nil
}
func (b raccoonTestBindings) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}
func (b raccoonTestBindings) DeleteSessionAccountID(_ context.Context, _ int64, key string) error {
	delete(b.owners, key)
	return nil
}
