package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func raccoonSessionTestConfig() *config.Config {
	return &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false, AllowInsecureHTTP: true}}}
}

func raccoonSessionTestContext(path string, body []byte) *gin.Context {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	return c
}

func raccoonSessionTestToken() string {
	raw, _ := json.Marshal(map[string]any{"iss": "xiaohuanxiong.com/iam", "sub": "fixture-user", "exp": time.Now().Unix() + 3600})
	return "fixture." + base64.RawURLEncoding.EncodeToString(raw) + ".unsigned"
}

func raccoonSessionTestAccount(id int64) *Account {
	return &Account{
		ID:          id,
		Name:        "raccoon-session-fixture",
		Platform:    PlatformRaccoon,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":    raccoonSessionTestToken(),
			"office_identity": "personal",
		},
	}
}

func raccoonSessionBody(messages string) []byte {
	return []byte(`{"model":"sn-deepseek-v4-1-flash-1017","messages":[` + messages + `]}`)
}

func TestRaccoonSessionIDsStayStableAcrossTurns(t *testing.T) {
	account := raccoonSessionTestAccount(7)
	headers := http.Header{"User-Agent": []string{"test-client/1.0"}}
	first := raccoonSessionBody(`{"role":"user","content":"first question"},{"role":"assistant","content":"answer"},{"role":"user","content":"second question"}`)
	second := raccoonSessionBody(`{"role":"user","content":"first question"},{"role":"assistant","content":"answer"}`)

	a := deriveRaccoonConversationIDs(account, headers, first)
	b := deriveRaccoonConversationIDs(account, headers, second)
	require.NotEmpty(t, a.Session)
	require.Equal(t, a.Session, b.Session)
	require.NotEqual(t, a.Turn, b.Turn)
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`), a.Session)
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`), a.Turn)
}

func TestRaccoonTurnIDIgnoresToolResultsAfterLastUserMessage(t *testing.T) {
	account := raccoonSessionTestAccount(7)
	headers := http.Header{"User-Agent": []string{"test-client/1.0"}}
	base := `{"role":"user","content":"first question"},{"role":"assistant","content":"calling"},{"role":"assistant","content":"","tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"user","content":"use the tool"}`
	withTool := base + `,{"role":"tool","tool_call_id":"call-1","content":"result"}`

	a := deriveRaccoonConversationIDs(account, headers, raccoonSessionBody(base))
	b := deriveRaccoonConversationIDs(account, headers, raccoonSessionBody(withTool))
	require.Equal(t, a.Session, b.Session)
	require.Equal(t, a.Turn, b.Turn)
}

func TestRaccoonSessionIDScopes(t *testing.T) {
	headers := http.Header{"User-Agent": []string{"test-client/1.0"}}
	body := raccoonSessionBody(`{"role":"user","content":"hello"}`)
	other := raccoonSessionBody(`{"role":"user","content":"different"}`)

	base := deriveRaccoonConversationIDs(raccoonSessionTestAccount(7), headers, body)
	require.NotEqual(t, base.Session, deriveRaccoonConversationIDs(raccoonSessionTestAccount(8), headers, body).Session)
	require.NotEqual(t, base.Session, deriveRaccoonConversationIDs(raccoonSessionTestAccount(7), headers, other).Session)
	require.NotEqual(t, base.Session, deriveRaccoonConversationIDs(raccoonSessionTestAccount(7), http.Header{"User-Agent": []string{"other-client"}}, body).Session)

	withKey := headers.Clone()
	withKey.Set("Authorization", "Bearer sk-one")
	otherKey := headers.Clone()
	otherKey.Set("Authorization", "Bearer sk-two")
	require.NotEqual(t,
		deriveRaccoonConversationIDs(raccoonSessionTestAccount(7), withKey, body).Session,
		deriveRaccoonConversationIDs(raccoonSessionTestAccount(7), otherKey, body).Session,
	)
}

func TestRaccoonExplicitSessionAndTurnHeaders(t *testing.T) {
	account := raccoonSessionTestAccount(7)
	headers := http.Header{
		"User-Agent":        []string{"codex"},
		"X-Conversation-Id": []string{"conversation-abc"},
		"X-Turn-Id":         []string{"turn-123"},
	}
	first := raccoonSessionBody(`{"role":"user","content":"hello"}`)
	second := raccoonSessionBody(`{"role":"user","content":"different"}`)
	a := deriveRaccoonConversationIDs(account, headers, first)
	b := deriveRaccoonConversationIDs(account, headers, second)
	require.Equal(t, a.Session, b.Session)
	require.Equal(t, a.Turn, b.Turn)

	codex := http.Header{
		"User-Agent":            []string{"codex"},
		"X-Codex-Turn-Metadata": []string{`{"session_id":"codex-session","turn_id":"codex-turn"}`},
	}
	c := deriveRaccoonConversationIDs(account, codex, first)
	d := deriveRaccoonConversationIDs(account, codex, second)
	require.Equal(t, c.Session, d.Session)
	require.Equal(t, c.Turn, d.Turn)
	require.NotEqual(t, a.Session, c.Session)
}

func TestRaccoonExplicitSessionFromBody(t *testing.T) {
	account := raccoonSessionTestAccount(7)
	headers := http.Header{"User-Agent": []string{"test"}}
	one := []byte(`{"model":"sn-deepseek-v4-1-flash-1017","prompt_cache_key":"cache-1","messages":[{"role":"user","content":"hello"}]}`)
	two := []byte(`{"model":"sn-deepseek-v4-1-flash-1017","prompt_cache_key":"cache-1","messages":[{"role":"user","content":"different"}]}`)
	a := deriveRaccoonConversationIDs(account, headers, one)
	b := deriveRaccoonConversationIDs(account, headers, two)
	require.Equal(t, a.Session, b.Session)
	require.NotEqual(t, a.Turn, b.Turn)

	meta := []byte(`{"model":"sn-deepseek-v4-1-flash-1017","metadata":{"session_id":"meta-session"},"messages":[{"role":"user","content":"hello"}]}`)
	metaFirst := deriveRaccoonConversationIDs(account, headers, meta)
	metaSecond := deriveRaccoonConversationIDs(account, headers, []byte(`{"model":"sn-deepseek-v4-1-flash-1017","metadata":{"session_id":"meta-session"},"messages":[{"role":"user","content":"different"}]}`))
	require.Equal(t, metaFirst.Session, metaSecond.Session)
	require.NotEqual(t, a.Session, metaFirst.Session)
}

func TestRaccoonIgnoresMalformedExplicitIdentifiers(t *testing.T) {
	account := raccoonSessionTestAccount(7)
	headers := http.Header{"User-Agent": []string{"test"}, "X-Session-Id": []string{"bad id\nwith newline"}}
	body := raccoonSessionBody(`{"role":"user","content":"hello"}`)
	derived := deriveRaccoonConversationIDs(account, headers, body)
	cleanHeaders := http.Header{"User-Agent": []string{"test"}}
	clean := deriveRaccoonConversationIDs(account, cleanHeaders, body)
	require.Equal(t, clean.Session, derived.Session)
}

func TestApplyRaccoonConversationHeaders(t *testing.T) {
	inbound := http.Header{"User-Agent": []string{"test-client"}, "X-Conversation-Id": []string{"conversation-abc"}}
	body := raccoonSessionBody(`{"role":"user","content":"hello"}`)
	req := httptest.NewRequest(http.MethodPost, RaccoonChatURL, nil)
	applyRaccoonConversationHeaders(req, raccoonSessionTestAccount(7), inbound, body)
	uuidPattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	require.Regexp(t, uuidPattern, req.Header.Get("X-RACCOON-Session-ID"))
	require.Regexp(t, uuidPattern, req.Header.Get("X-RACCOON-Turn-ID"))
	require.Equal(t, "main_chat", req.Header.Get("X-RACCOON-Call-Kind"))
	require.Equal(t, req.Header.Get("X-RACCOON-Session-ID"), deriveRaccoonConversationIDs(raccoonSessionTestAccount(7), inbound, raccoonSessionBody(`{"role":"user","content":"different"}`)).Session)

	other := httptest.NewRequest(http.MethodPost, RaccoonChatURL, nil)
	applyRaccoonConversationHeaders(other, &Account{ID: 7, Platform: "openai"}, inbound, body)
	require.Empty(t, other.Header.Get("X-RACCOON-Session-ID"))
	require.Empty(t, other.Header.Get("X-RACCOON-Turn-ID"))
	require.Empty(t, other.Header.Get("X-RACCOON-Call-Kind"))
}

func TestRaccoonChatDispatchCarriesStableSessionHeaders(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"fixture","model":"sn-deepseek-v4-1-flash-1017","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)),
	}}
	svc := &OpenAIGatewayService{cfg: raccoonSessionTestConfig(), httpUpstream: upstream}
	account := raccoonSessionTestAccount(772)

	first := []byte(`{"model":"sn-deepseek-v4-1-flash-1017","reasoning_effort":"high","messages":[{"role":"user","content":"first question"}]}`)
	first, err := prepareCCProviderBody(raccoonSessionTestContext("/v1/chat/completions", first), account, first, func(*gin.Context, int, string, string) {})
	require.NoError(t, err)
	c := raccoonSessionTestContext("/v1/chat/completions", first)
	c.Request.Header.Set("User-Agent", "session-test")
	resp, _, err := svc.sendCCUpstreamRequest(context.Background(), c, account, RaccoonChatURL, first, false, "", "", "")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, "level_4", gjson.GetBytes(upstream.lastBody, "raccoon_thinking_level").Str)
	firstSession := upstream.lastReq.Header.Get("X-RACCOON-Session-ID")
	firstTurn := upstream.lastReq.Header.Get("X-RACCOON-Turn-ID")
	require.NotEmpty(t, firstSession)
	require.NotEmpty(t, firstTurn)
	require.Equal(t, "main_chat", upstream.lastReq.Header.Get("X-RACCOON-Call-Kind"))
	require.Equal(t, "@raccoon/office-desktop", upstream.lastReq.Header.Get("X-Client-Name"))
	require.Equal(t, "v1.3.3", upstream.lastReq.Header.Get("X-Client-Version"))
	require.Equal(t, "official", upstream.lastReq.Header.Get("X-Client-Channel"))
	require.Equal(t, "AsyncOpenAI/Python 2.8.0", upstream.lastReq.Header.Get("User-Agent"))
	require.Equal(t, "python", upstream.lastReq.Header.Get("X-Stainless-Lang"))
	require.Equal(t, "application/json", upstream.lastReq.Header.Get("Accept"))

	second := []byte(`{"model":"sn-deepseek-v4-1-flash-1017","reasoning_effort":"high","messages":[{"role":"user","content":"first question"},{"role":"assistant","content":"OK"},{"role":"user","content":"second question"}]}`)
	second, err = prepareCCProviderBody(raccoonSessionTestContext("/v1/chat/completions", second), account, second, func(*gin.Context, int, string, string) {})
	require.NoError(t, err)
	c2 := raccoonSessionTestContext("/v1/chat/completions", second)
	c2.Request.Header.Set("User-Agent", "session-test")
	resp, _, err = svc.sendCCUpstreamRequest(context.Background(), c2, account, RaccoonChatURL, second, false, "", "", "")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, firstSession, upstream.lastReq.Header.Get("X-RACCOON-Session-ID"))
	require.NotEqual(t, firstTurn, upstream.lastReq.Header.Get("X-RACCOON-Turn-ID"))
}
