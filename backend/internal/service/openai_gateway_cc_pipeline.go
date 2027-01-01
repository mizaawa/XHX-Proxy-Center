package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/raccoonoauth"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// 本文件收敛三个 CC（Chat Completions）forwarder 之间重复的 HTTP 管线与 SSE
// 循环骨架（PR #3802 遗留项）：
//
//   - forwardAsRawChatCompletions          （原生 CC 直转）
//   - forwardResponsesViaRawChatCompletions（/v1/responses → CC 回退）
//   - forwardAnthropicViaRawChatCompletions（/v1/messages → CC 回退）
//
// 以及 messages / chat_completions 两条 Responses 主路径中逐字相同的错误处理块。
// 所有 helper 都是对既有内联代码的等价提取，不改变任何行为；各路径的差异
// （GLM effort 归一化、fast policy、Grok 分支、ClientDisconnect 语义等）仍留在
// 调用方，属于有意保留的行为差异，不在此强行统一。

// flushBeforeUpstreamRead 在扫描器向上游读取新数据之前调用 flush。
//
// bufio.Scanner 只在缓冲里没有完整行时才调用 Read，所以 flush 恰好发生在
// "要等上游下一批数据"之前：已经到达的行不会被延后写给客户端，而同一次读取里
// 到达的多行（data 行与事件间空行、一次到达的多个事件）合并成一次 flush，
// 不再每行一次写系统调用。
type flushBeforeUpstreamRead struct {
	r     io.Reader
	flush func()
}

func (f *flushBeforeUpstreamRead) Read(p []byte) (int, error) {
	f.flush()
	return f.r.Read(p)
}

// newUpstreamSSEScanner 构造读取上游 SSE 流的行扫描器，按配置放大单行上限。
func (s *OpenAIGatewayService) newUpstreamSSEScanner(r io.Reader) *bufio.Scanner {
	return s.newCCLineScanner(r, nil)
}

func (s *OpenAIGatewayService) newCCLineScanner(r io.Reader, split bufio.SplitFunc) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, split))
	return scanner
}

// newStreamHeaderWriter 返回幂等的 SSE 响应头写入闭包：首次调用时透传过滤后的
// 上游响应头并写入标准 SSE 头 + 200 状态码，后续调用为 no-op。延迟到首个事件
// 写出前才提交响应头，使上游早期失败仍可改走 failover 或非流式错误响应。
func (s *OpenAIGatewayService) newStreamHeaderWriter(c *gin.Context, upstream http.Header) func() {
	headersWritten := false
	return func() {
		if headersWritten {
			return
		}
		headersWritten = true
		if s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), upstream, s.responseHeaderFilter)
		}
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Writer.WriteHeader(http.StatusOK)
	}
}

// readOpenAIUpstreamError 读取上游错误体并把 resp.Body 回卷为可重读的副本
// （下游 handleXxxErrorResponse 需要再次读取），返回原始错误体与脱敏后的
// 上游错误消息。
func (s *OpenAIGatewayService) readOpenAIUpstreamError(resp *http.Response) ([]byte, string) {
	respBody, upstreamMsg, _ := s.readOpenAIUpstreamErrorWithCompleteness(resp)
	return respBody, upstreamMsg
}

func (s *OpenAIGatewayService) readOpenAIUpstreamErrorWithCompleteness(resp *http.Response) ([]byte, string, bool) {
	limit := openAIUpstreamErrorBodyReadLimitForConfig(nil)
	if s != nil {
		limit = openAIUpstreamErrorBodyReadLimitForConfig(s.cfg)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	complete := readErr == nil && int64(len(respBody)) <= limit
	if int64(len(respBody)) > limit {
		respBody = respBody[:limit]
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	return respBody, upstreamMsg, complete
}

// failoverOpenAIUpstreamHTTPError 对 >=400 的上游响应做 failover 判定：命中时
// 记录 ops 事件、执行账号级错误处置并返回 *UpstreamFailoverError；未命中返回
// nil，调用方继续走各自端点格式的非 failover 错误处理链。
func (s *OpenAIGatewayService) failoverOpenAIUpstreamHTTPError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	resp *http.Response,
	respBody []byte,
	upstreamMsg string,
	upstreamModel string,
) *UpstreamFailoverError {
	shouldFailover := s.shouldFailoverOpenAIUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody)
	raccoonRestricted := account.IsRaccoon() && raccoonoauth.IsClientRestriction(resp.StatusCode, respBody)
	raccoonForbidden := account.IsRaccoon() && resp.StatusCode == http.StatusForbidden
	raccoonLimited := account.IsRaccoon() && raccoonoauth.IsTransientRateLimit(resp.StatusCode, resp.Header, respBody)
	pointsExhausted := account.IsRaccoon() && account.Type == AccountTypeOAuth && raccoonoauth.IsInsufficientPoints(resp.StatusCode, respBody)
	if raccoonRestricted || raccoonForbidden || raccoonLimited || pointsExhausted {
		shouldFailover = true
	}
	tempUnscheduled := false
	if c != nil && account != nil && account.Platform != PlatformGrok && !shouldFailover && !IsResponseCommitted(c) && s.rateLimitService != nil {
		tempUnscheduled = s.rateLimitService.CheckErrorPolicy(ctx, account, resp.StatusCode, respBody, upstreamModel) == ErrorPolicyTempUnscheduled
		shouldFailover = tempUnscheduled
	}
	if account != nil && account.Platform == PlatformGrok {
		shouldFailover = s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody)
	}
	if account != nil && account.Platform == PlatformGrok {
		s.handleGrokAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
	}
	if !shouldFailover {
		return nil
	}
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(respBody), maxBytes)
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "failover",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	if pointsExhausted {
		if err := s.reconcileRaccoonPoints(ctx, account, true); err != nil {
			slog.Warn("raccoon_points_cooldown_failed", "account_id", account.ID)
		}
		return raccoonPointsFailover(c)
	}
	shouldDisable := tempUnscheduled
	if raccoonRestricted {
		// Stop this request. The cooldown gates verification of the same login,
		// not a retry or failover of the rejected operation.
		if _, err := s.cooldownRaccoonRestriction(ctx, account, resp.Header); err != nil {
			slog.Warn("raccoon_restriction_cooldown_failed", "account_id", account.ID)
		}
		shouldDisable = true
	}
	if raccoonLimited {
		if _, err := s.cooldownRaccoonRateLimit(ctx, account, resp.Header); err != nil {
			slog.Warn("raccoon_rate_limit_cooldown_failed", "account_id", account.ID)
		}
		shouldDisable = true
	}
	if account.Platform != PlatformGrok && !tempUnscheduled && !raccoonRestricted && !raccoonForbidden && !raccoonLimited {
		shouldDisable = s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody, upstreamModel)
	}
	// Keep the wire status in Ops. Report throttling as 429 to the caller
	// and avoid sending provider diagnostics back as an authorization error.
	status := resp.StatusCode
	if raccoonRestricted || raccoonLimited {
		status, respBody, upstreamMsg = http.StatusTooManyRequests, nil, raccoonoauth.ErrRateLimited.Error()
		if raccoonRestricted {
			upstreamMsg = RaccoonRestrictionMessage
		}
	} else if raccoonForbidden {
		respBody, upstreamMsg = nil, RaccoonForbiddenMessage
	}
	failure := s.newOpenAIAccountFailoverError(
		account,
		status,
		resp.Header,
		respBody,
		upstreamMsg,
		shouldDisable,
		!raccoonForbidden && !shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(resp.StatusCode) || isOpenAITransientProcessingError(resp.StatusCode, upstreamMsg, respBody)),
	)
	if raccoonRestricted {
		failure.NextAccountAction = NextAccountStop
		failure.RetryableOnSameAccount = false
	}
	return failure
}

// openAIChatCompletionsTargetURL 解析账号的（非 Grok）Chat Completions 上游端点。
func (s *OpenAIGatewayService) openAIChatCompletionsTargetURL(account *Account) (string, error) {
	if account.IsRaccoon() {
		return RaccoonChatURL, nil
	}
	baseURL := account.GetOpenAIBaseURL()
	if baseURL == "" {
		if account.IsMultiProtocolAPIKey() {
			// 多协议网关缺 base 时必须显式失败：回落官方域名会把第三方 key
			// 明文发到 api.openai.com。
			return "", fmt.Errorf("account %d has no openai base url", account.ID)
		}
		baseURL = "https://api.openai.com"
	}
	validatedURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return buildOpenAIChatCompletionsURL(validatedURL), nil
}

// resolveCCFallbackTarget 解析两条 CC 回退路径共用的账号凭证与上游端点
// （回退路径仅面向 APIKey 账号，凭证恒为 openai api_key）。
func (s *OpenAIGatewayService) resolveCCFallbackTarget(account *Account) (apiKey string, targetURL string, err error) {
	if account.IsRaccoon() {
		// Native OAuth is resolved by sendCCUpstreamRequest immediately before dispatch.
		return "", RaccoonChatURL, nil
	}
	apiKey = strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return "", "", fmt.Errorf("account %d missing api_key", account.ID)
	}
	targetURL, err = s.openAIChatCompletionsTargetURL(account)
	if err != nil {
		return "", "", err
	}
	return apiKey, targetURL, nil
}

// prepareCCProviderBody validates mapped native fields before keepalive or OAuth I/O.
func prepareCCProviderBody(c *gin.Context, account *Account, body []byte, writeError compatErrorWriter) ([]byte, error) {
	if !account.IsRaccoon() {
		return body, nil
	}
	prepared, err := raccoonoauth.PrepareRequestWithOptions("chat", body, raccoonPrepareOptions(account))
	if err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	return prepared.Body, nil
}

// sendCCUpstreamRequest 构建并发送 CC 上游请求：分离的上游 context、OpenAI HTTP
// profile、标准头（含流式 Accept 切换）、客户端 header 白名单透传、自定义 UA 与
// 账号级 header 覆写，最后经代理发出。传输层失败（DNS/TCP/TLS，无 HTTP 响应）
// 统一由 handleOpenAIUpstreamTransportError 归一为 failover。
//
// userAgent 为空时保留默认 UA；Grok 的默认 UA 兜底由调用方解析后传入。
func (s *OpenAIGatewayService) sendCCUpstreamRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	targetURL string,
	body []byte,
	stream bool,
	bearerToken string,
	userAgent string,
	grokCacheIdentity string,
) (*http.Response, *Account, error) {
	var timing *raccoonDispatchTiming
	if account.IsRaccoon() {
		if targetURL != RaccoonChatURL {
			return nil, nil, errors.New("refusing to send Raccoon credentials to another origin")
		}
		var err error
		timing = raccoonTiming(c)
		if timing == nil {
			BeginRaccoonDispatchTiming(c, time.Now(), stream)
			timing = raccoonTiming(c)
		}
		started := time.Now()
		account, bearerToken, err = s.raccoonDispatchCredential(ctx, account, "")
		timing.credential = time.Since(started)
		if err != nil {
			if failure := raccoonCredentialFailure(err); failure != nil {
				return nil, nil, failure
			}
			return nil, nil, err
		}
		// Selection may have waited for a slot on an obsolete scheduler snapshot.
		if raccoonPointsPaused(account) {
			return nil, nil, raccoonPointsFailover(c)
		}
		ctx = WithHTTPUpstreamRedirectsDisabled(ctx)
	}
	// DeepSeek thinking mode 要求历史 assistant 回传 reasoning_content。
	// Responses→CC 回退在加密-only / 缺 reasoning item 且缓存未命中时会漏掉该
	// 字段，上游 400 "The `reasoning_content` in the thinking mode must be
	// passed back to the API"。在共用出站点补空格占位，真实明文不覆盖。
	body = ensureDeepSeekChatReasoningPlaceholders(account, body)
	// AI Studio rejects replayed tool calls without a Gemini thought signature.
	body = ensureGeminiChatThoughtSignatures(account, body)
	// Ollama Cloud 请求期定价预检（raw CC 出站）：未定价模型在任何上游 I/O 之前
	// 显式 400，且 400 已由 helper 写出。非 failover 错误 ⇒ 不换号、不写账号处置。
	if err := s.enforceOllamaCloudRequestPricingPreflight(ctx, c, account, body); err != nil {
		return nil, nil, err
	}
	if account.IsRaccoon() && s.hasRaccoonMaxCompletionBinding(targetURL, raccoonBodyModel(body)) {
		if rewritten, ok := rewriteRaccoonMaxTokensToCompletion(body); ok {
			body = rewritten
		}
	}
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	releaseUpstreamCtx()
	if err != nil {
		return nil, nil, fmt.Errorf("build upstream request: %w", err)
	}
	// 记录本次实际选择的协议端点，供错误日志和用量日志在没有
	// OpenAIForwardResult（例如 503/传输失败）时使用。每次发送都覆盖，
	// 避免 Gin context 在账号 failover 尝试之间残留旧端点。
	SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), HTTPUpstreamProfileOpenAI))
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+bearerToken)
	if stream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	} else {
		upstreamReq.Header.Set("Accept", "application/json")
	}

	// 透传白名单中的客户端 header。详见 openaiCCRawAllowedHeaders 的设计说明。
	for key, values := range c.Request.Header {
		lowerKey := strings.ToLower(key)
		if openaiCCRawAllowedHeaders[lowerKey] {
			for _, v := range values {
				upstreamReq.Header.Add(key, v)
			}
		}
	}
	if userAgent != "" {
		upstreamReq.Header.Set("user-agent", userAgent)
	}

	if account.Platform == PlatformGrok {
		if account.IsGrokOAuth() {
			applyGrokCLIHeaders(upstreamReq.Header)
		}
		applyGrokCacheHeaders(upstreamReq.Header, grokCacheIdentity)
	}
	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, upstreamReq.Header)
	applyOpenAIChatSessionIDHeader(c, account, upstreamReq.Header, body)

	// 账号级请求头覆写：放在所有内置默认头（含 Grok CLI 身份头）之后应用，
	// 使配置值获得除共享传输层强制头之外的最高优先级。
	account.ApplyHeaderOverrides(upstreamReq.Context(), upstreamReq.Header)
	applyOpenCodeSessionHeader(c, account, targetURL, upstreamReq.Header, body)

	if account.IsRaccoon() {
		upstreamReq.Header.Set("Authorization", "Bearer "+bearerToken)
		if err := applyRaccoonHeaders(upstreamReq, account); err != nil {
			return nil, nil, err
		}
		// Carry the original, tenant-scoped seed across protocol conversion and
		// retries, even when the caller provided a detached transport context.
		var inbound http.Header
		if c != nil && c.Request != nil {
			inbound = c.Request.Header
			if seed, ok := c.Request.Context().Value(raccoonAffinityKey{}).(string); ok {
				upstreamReq = upstreamReq.WithContext(context.WithValue(upstreamReq.Context(), raccoonAffinityKey{}, seed))
			}
		}
		applyRaccoonConversationHeaders(upstreamReq, account, inbound, body)
		applyRaccoonClientHeaders(upstreamReq)
		// The official box-agent OpenAI SDK sends Accept: application/json even
		// for streaming calls; the gateway picks SSE from body.stream.
		upstreamReq.Header.Set("Accept", "application/json")
	}
	// The outer API-key hop may traverse a compressing reverse proxy too.
	// Negotiate uncompressed SSE at both hops, not just at the native endpoint.
	if stream && (account.IsRaccoon() || account.IsOpenAIApiKey()) {
		upstreamReq.Header.Set("Accept-Encoding", "identity")
	}
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	if account.IsRaccoon() && account.ProxyID != nil && account.Proxy == nil {
		return nil, nil, fmt.Errorf("configured Raccoon proxy is unavailable")
	}
	// Routing/slot latency has already been recorded by the handler. Measure
	// dispatch through upstream response headers separately from SSE output.
	do := func(req *http.Request) (*http.Response, error) {
		return s.doOpenAIUpstream(req, proxyURL, account)
	}
	// Use the inbound context even when the upstream request is detached.
	budgetCtx := ctx
	if c != nil && c.Request != nil {
		budgetCtx = c.Request.Context()
	}
	dispatch := func(req *http.Request) (*http.Response, error) {
		if account.IsRaccoon() && !reserveRaccoonDispatch(budgetCtx) {
			return nil, errors.New("raccoon dispatch limit reached")
		}
		if timing == nil {
			return do(req)
		}
		return timing.dispatch(c, req, do)
	}
	if account.IsRaccoon() && stream {
		egressusage.PrefetchHTTPPolicy(c.Request.Context())
	}
	headersStart := time.Now()
	resp, err := dispatch(upstreamReq)
	if err == nil && account.IsRaccoon() && resp != nil {
		authRejected := resp.StatusCode == http.StatusUnauthorized
		var rejectedBody []byte
		if !authRejected && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var peekErr error
			authRejected, rejectedBody, peekErr = peekRaccoonAuthRejectedResponse(resp)
			if peekErr != nil {
				_ = resp.Body.Close()
				return nil, nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, peekErr, false)
			}
		}
		if authRejected {
			// Refresh a legacy credential once; IAM requires a new browser login.
			started := time.Now()
			next, token, refreshErr := s.raccoonDispatchCredential(ctx, account, bearerToken)
			timing.retryCredential = time.Since(started)
			if refreshErr == nil && token != bearerToken && RaccoonDispatches(budgetCtx) < MaxRaccoonAttempts {
				account = next
				_ = resp.Body.Close()
				if raccoonPointsPaused(account) {
					return nil, nil, raccoonPointsFailover(c)
				}
				retry := raccoonRetryRequestWithBody(upstreamReq, body)
				retry.Header.Set("Authorization", "Bearer "+token)
				resp, err = dispatch(retry)
				if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
					secondRejected, secondBody, peekErr := peekRaccoonAuthRejectedResponse(resp)
					if peekErr != nil {
						_ = resp.Body.Close()
						return nil, nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, peekErr, false)
					}
					if secondRejected {
						resp = synthesizeRaccoonAuthRejectedResponse(resp, secondBody)
					}
				}
			} else if failure := raccoonCredentialFailure(refreshErr); failure != nil {
				_ = resp.Body.Close()
				return nil, nil, failure
			} else if resp.StatusCode != http.StatusUnauthorized {
				// HTTP 200 business rejection without a usable refresh is an auth
				// failure too; expose it to the same 401 handling as a wire 401.
				resp = synthesizeRaccoonAuthRejectedResponse(resp, rejectedBody)
			}
		}
		if !authRejected && err == nil && resp != nil && resp.StatusCode == http.StatusBadRequest && RaccoonDispatches(budgetCtx) < MaxRaccoonAttempts &&
			gjson.GetBytes(body, "max_tokens").Exists() {
			matched, peekErr := peekRaccoonUnsupportedMaxTokens(resp)
			if peekErr != nil {
				_ = resp.Body.Close()
				return nil, nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, peekErr, false)
			}
			if matched {
				if rewritten, ok := rewriteRaccoonMaxTokensToCompletion(body); ok {
					s.rememberRaccoonMaxCompletionBinding(targetURL, raccoonBodyModel(body))
					_ = resp.Body.Close()
					body = rewritten
					retry := raccoonRetryRequestWithBody(upstreamReq, body)
					resp, err = dispatch(retry)
					if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
						secondRejected, secondBody, retryPeekErr := peekRaccoonAuthRejectedResponse(resp)
						if retryPeekErr != nil {
							_ = resp.Body.Close()
							return nil, nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, retryPeekErr, false)
						}
						if secondRejected {
							resp = synthesizeRaccoonAuthRejectedResponse(resp, secondBody)
						}
					}
				}
			}
		}
	}
	if account.IsRaccoon() && err == nil && resp != nil {
		SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(headersStart).Milliseconds())
	}
	if err != nil {
		return nil, nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
	}
	return resp, account, nil
}

const raccoonAuthRejectionPeekLimit = 256 << 10

type prefixedReadCloser struct {
	io.Reader
	io.Closer
}

// isRaccoonAuthRejectionBody recognizes the HTTP 200 business rejection the
// 1.3.9 desktop refreshes for (code 200003 / authorization_verify_error)
// without treating normal completion text or gateway 200109 as auth failures.
func isRaccoonAuthRejectionBody(body []byte) bool {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return false
	}
	if root.Get("choices").Exists() || root.Get("output").Exists() || root.Get("data").Exists() {
		return false
	}
	code := strings.Trim(strings.TrimSpace(root.Get("code").Raw), `"`)
	if code == "200109" {
		return false
	}
	if code == "200003" {
		return true
	}
	if errValue := root.Get("error"); errValue.Exists() && errValue.Type != gjson.Null {
		if errValue.IsObject() {
			errCode := strings.Trim(strings.TrimSpace(errValue.Get("code").Raw), `"`)
			if errCode == "200003" {
				return true
			}
			if errCode == "200109" {
				return false
			}
		}
		haystack := strings.ToLower(errValue.String())
		if strings.Contains(haystack, "authorization_verify_error") || strings.Contains(haystack, "200003") {
			return true
		}
	}
	if code != "" && code != "0" && !strings.EqualFold(code, "OK") && !strings.EqualFold(code, "success") {
		return false
	}
	for _, field := range []string{"message", "msg", "detail"} {
		value := root.Get(field)
		if value.Exists() && value.Type == gjson.String {
			text := strings.ToLower(value.String())
			if strings.Contains(text, "authorization_verify_error") || strings.Contains(text, "200003") {
				return true
			}
		}
	}
	return false
}

// peekRaccoonAuthRejectedResponse inspects a successful response without
// losing bytes: SSE responses are left untouched, other bodies are buffered
// up to a bounded prefix and restored through a MultiReader when not rejected.
func peekRaccoonAuthRejectedResponse(resp *http.Response) (bool, []byte, error) {
	if resp == nil || resp.Body == nil {
		return false, nil, nil
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return false, nil, nil
	}
	prefix, err := io.ReadAll(io.LimitReader(resp.Body, raccoonAuthRejectionPeekLimit+1))
	if err != nil {
		return false, nil, err
	}
	truncated := len(prefix) > raccoonAuthRejectionPeekLimit
	check := prefix
	if truncated {
		check = prefix[:raccoonAuthRejectionPeekLimit]
	}
	if isRaccoonAuthRejectionBody(check) {
		return true, check, nil
	}
	original := resp.Body
	resp.Body = &prefixedReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), original), Closer: original}
	return false, nil, nil
}

func synthesizeRaccoonAuthRejectedResponse(resp *http.Response, body []byte) *http.Response {
	header := make(http.Header)
	var request *http.Request
	var proto string
	var protoMajor, protoMinor int
	var tlsState *tls.ConnectionState
	if resp != nil {
		if resp.Header != nil {
			header = resp.Header.Clone()
		}
		request = resp.Request
		proto, protoMajor, protoMinor, tlsState = resp.Proto, resp.ProtoMajor, resp.ProtoMinor, resp.TLS
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode:    http.StatusUnauthorized,
		Status:        "401 Unauthorized",
		Proto:         proto,
		ProtoMajor:    protoMajor,
		ProtoMinor:    protoMinor,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       request,
		TLS:           tlsState,
	}
}

// ccStreamScanState 是 scanCCStream 返回的读取状态快照。
type ccStreamScanState struct {
	RaccoonOutputCommitted bool
	FirstDataMs            *int
	// Usage 为 include_usage chunk 中最近一次出现的用量（上游可能重复发送，
	// 总是保留最新值）；终态事件中的用量由调用方在 finalize 阶段自行覆盖。
	Usage OpenAIUsage
	// FirstTokenMs 为首个实际输出 chunk（排除 usage-only chunk）的到达时延。
	FirstTokenMs *int
	// SawDone 表示上游发出了 [DONE] 哨兵。
	SawDone bool
	// Err 为 scanner 读错误（客户端 context 取消不属于此类，会原样带出）。
	// 非 nil 时调用方必须跳过 finalize 并返回 usage-incomplete 错误，避免
	// 把上游截断伪装成正常收尾。
	Err error
}

// scanCCStream 驱动两条 CC 回退路径共享的 SSE 读循环：提取 data 行、在 [DONE]
// 哨兵处停止、保留最新 usage、记录首 token 时延，并把每个解析成功的 chunk 交给
// emit 回调做各自的协议转换与写出。读错误按既有约定过滤 context 取消类噪声后
// 记入 Warn 日志。account 与 upstreamModel 用于在解析成 chunk 之前对原始 SSE 行
// 做 Ollama Cloud DeepSeek reasoning 归一化（未命中时字节级透传，语义等同不挂）。
func (s *OpenAIGatewayService) scanCCStream(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	logPrefix string,
	requestID string,
	startTime time.Time,
	onIdle func(),
	emit func(*apicompat.ChatCompletionsChunk),
) ccStreamScanState {
	var st ccStreamScanState
	var raccoonValidation raccoonStreamValidator
	native := account.IsRaccoon()
	var nativeMeter raccoonStreamMeter
	var prelude *raccoonClientStream
	if native {
		prelude = raccoonClientState(c)
	}
	checkOutcome := native || account.IsOpenAIApiKey()
	terminal := openAIRawStreamTerminalState{requireUsageTrailer: checkOutcome}
	var sawReply, sawZeroMeter bool
	var firstDeltaMs, firstAnyDataMs *int
	const maxPendingRaccoonContentChunks = 16
	var pendingContentChunks []*apicompat.ChatCompletionsChunk
	flushPendingContentChunks := func() {
		if len(pendingContentChunks) == 0 {
			return
		}
		for _, buffered := range pendingContentChunks {
			if prelude != nil && prelude.id != "" {
				buffered.ID = prelude.id
			}
			emit(buffered)
		}
		clear(pendingContentChunks)
		pendingContentChunks = pendingContentChunks[:0]
	}

	var body io.Reader = resp.Body
	var tick func()
	if checkOutcome && s.cfg != nil {
		interval := time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
		limit := time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
		if interval > 0 && onIdle != nil {
			last := time.Now()
			tick = func() {
				if time.Since(last) >= interval {
					onIdle()
					last = time.Now()
				}
			}
		}
		if tick != nil || limit > 0 {
			r := newRawChatIdleReader(resp.Body, interval, limit, tick)
			defer r.stop()
			body = r
		}
	}
	scanner := s.chatEventLines(body, native)
	for scanner.Scan() {
		line := scanner.Text()
		if event, ok := extractOpenAISSEEventLine(line); checkOutcome && ok && strings.TrimSpace(event) == "error" {
			st.Err = errRawChatErrorEvent
			break
		}
		// Ollama Cloud DeepSeek 出站：在解析成 chunk 之前把 reasoning/thinking 归一化
		// 成 reasoning_content，让协议转换器看到与官方 DeepSeek 完全一致的形态。
		line = applyRawChatCompletionsReasoningCompatSSELine(account, upstreamModel, line)
		payload, ok := extractOpenAISSEDataLine(line)
		if !ok {
			if native && strings.HasPrefix(strings.TrimSpace(line), "{") {
				st.Err = errRawChatErrorEvent
				break
			}
			// A cascaded gateway may keep the upstream socket active with SSE
			// comments alone. A local read-idle timer then never fires. Forward
			// only a rate-limited, constant transport comment, not provider text.
			if tick != nil && strings.HasPrefix(line, ":") {
				tick()
			}
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "" {
			continue
		}
		if checkOutcome {
			terminal.ObserveDataLine(payload)
			if gjson.Get(payload, "error").Type != gjson.Null || gjson.Get(payload, "type").String() == "error" {
				st.Err = errRawChatErrorEvent
				break
			}
			if !native && firstAnyDataMs == nil && payload != "[DONE]" {
				ms := int(time.Since(startTime).Milliseconds())
				firstAnyDataMs = &ms
			}
		}
		if native {
			if st.FirstDataMs == nil && payload != "[DONE]" {
				ms := int(time.Since(startTime).Milliseconds())
				st.FirstDataMs = &ms
			}
			var err error
			payload, err = nativeMeter.observe(payload, &raccoonValidation)
			if err != nil {
				st.Err = err
				break
			}
			if firstDeltaMs == nil && raccoonValidation.sawAnyDelta {
				ms := int(time.Since(startTime).Milliseconds())
				firstDeltaMs = &ms
			}
		}
		if payload == "[DONE]" {
			if native {
				st.RaccoonOutputCommitted = raccoonValidation.sawOutput || raccoonValidation.meteredOutput || raccoonValidation.explicitNonStop
				nativeMeter.reconcileTotal()
				nativeMeter.ensureEstimatedOutput(upstreamModel, raccoonValidation.sawReply)
				st.Usage = nativeMeter.usage
				if st.RaccoonOutputCommitted {
					flushPendingContentChunks()
				}
				if raw := nativeMeter.clientUsage(upstreamModel, raccoonValidation.sawReply); raw != "" {
					var u apicompat.ChatUsage
					if err := json.Unmarshal([]byte(raw), &u); err != nil {
						st.Err = err
						break
					}
					emit(&apicompat.ChatCompletionsChunk{Usage: &u})
				}
			}
			st.SawDone = true
			break
		}
		// 观察上游 CC chunk 回显的 model / service_tier（计费以回显为准）。
		// CC chunk 无 type 字段，按 untyped payload 观察（上游约束：只有终止
		// 事件与无类型 body 报告实际处理档位）。
		if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
			observer.ObserveOpenAI([]byte(payload), "")
		}

		ignoreZeroTrailer := false
		if u := extractCCStreamUsage(payload); u != nil {
			// Some providers send a placeholder after a genuine cumulative snapshot.
			// Keep both the ledger and the converted terminal event on that snapshot.
			placeholder := checkOutcome && *u == (OpenAIUsage{}) && gjson.Get(payload, "usage.total_tokens").Int() == 0
			if placeholder {
				sawZeroMeter = sawZeroMeter || explicitZeroChatTokenPair(gjson.Get(payload, "usage"))
			}
			ignoreZeroTrailer = placeholder && st.Usage != (OpenAIUsage{})
			if !ignoreZeroTrailer {
				next := *u
				if checkOutcome && !native && st.Usage != (OpenAIUsage{}) && next != (OpenAIUsage{}) {
					next = mergeOpenAIUsageSnapshot(st.Usage, next)
				}
				st.Usage = next
			}
		}

		var chunk apicompat.ChatCompletionsChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			if account.IsRaccoon() {
				st.Err = errors.New("invalid Raccoon stream chunk")
				break
			}
			logger.L().Warn(logPrefix+": failed to parse chat stream chunk",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			continue
		}
		if ignoreZeroTrailer {
			// Both converters retain their last non-nil usage.
			chunk.Usage = nil
		} else if checkOutcome {
			restoreConvertedChatUsageAliases(chunk.Usage, st.Usage)
		}
		if checkOutcome && !sawReply {
			if native {
				sawReply = raccoonValidation.sawReply
			} else {
				_, sawReply = chatPayloadReply(payload)
			}
		}
		if native {
			st.RaccoonOutputCommitted = raccoonValidation.sawOutput || raccoonValidation.meteredOutput || raccoonValidation.explicitNonStop
			if st.FirstTokenMs == nil {
				if lead := prelude.lead(payload, upstreamModel); lead != nil {
					ms := int(time.Since(startTime).Milliseconds())
					st.FirstTokenMs = &ms
					emit(lead)
				}
			}
			// A role/usage-only chunk would otherwise start a Responses/Anthropic
			// envelope from a failed account. Buffer early non-empty content chunks
			// (e.g. leading whitespace) until output is committed; keep pure role/empty
			// metadata suppressed.
			if !st.RaccoonOutputCommitted {
				if chatChunkHasNonEmptyContent(&chunk) && len(pendingContentChunks) < maxPendingRaccoonContentChunks {
					buffered := chunk
					pendingContentChunks = append(pendingContentChunks, &buffered)
				}
				continue
			}
			flushPendingContentChunks()
			if prelude.id != "" {
				chunk.ID = prelude.id
			}
			if chunk.Usage == nil && nativeMeter.raw != "" {
				var u apicompat.ChatUsage
				if json.Unmarshal([]byte(nativeMeter.raw), &u) == nil {
					chunk.Usage = &u
				}
			}
		}
		if st.FirstTokenMs == nil && !isOpenAIChatUsageOnlyStreamChunk(payload) {
			started := chatChunkStartsResponsesOutput(&chunk)
			if native {
				started = raccoonValidation.sawOutput
			} else if checkOutcome {
				started = chatPayloadHasOutput(payload)
			}
			if started {
				ms := int(time.Since(startTime).Milliseconds())
				st.FirstTokenMs = &ms
			}
		}
		emit(&chunk)
	}

	if err := scanner.Err(); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn(logPrefix+": stream read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
		st.Err = err
	}
	if checkOutcome && st.Err == nil {
		switch {
		case native && !st.SawDone:
			st.Err = io.ErrUnexpectedEOF
		case !terminal.Terminated():
			st.Err = ErrOpenAIUpstreamStreamTruncated
		case emptyRawChatCompletion(st.Usage, terminal.permitsEmpty, st.FirstTokenMs != nil, sawReply, native, sawZeroMeter):
			st.Err = errRawChatEmptyStream
		}
	}
	if native {
		nativeMeter.reconcileTotal()
		if st.Err == nil {
			nativeMeter.ensureEstimatedOutput(upstreamModel, raccoonValidation.sawReply)
		}
		if nativeMeter.usage != (OpenAIUsage{}) {
			st.Usage = nativeMeter.usage
		}
	}
	if checkOutcome && st.Err == nil && st.FirstTokenMs == nil && (st.Usage.OutputTokens > 0 || (native && raccoonValidation.sawAnyDelta)) {
		switch {
		case firstDeltaMs != nil:
			st.FirstTokenMs = firstDeltaMs
		case st.FirstDataMs != nil:
			st.FirstTokenMs = st.FirstDataMs
		case firstAnyDataMs != nil:
			st.FirstTokenMs = firstAnyDataMs
		default:
			ms := int(time.Since(startTime).Milliseconds())
			st.FirstTokenMs = &ms
		}
	}
	if st.SawDone && st.Err == nil {
		raccoonOfferStreamBodyForReuse(resp)
	}
	return st
}

func chatChunkHasNonEmptyContent(chunk *apicompat.ChatCompletionsChunk) bool {
	if chunk == nil {
		return false
	}
	for _, choice := range chunk.Choices {
		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			return true
		}
	}
	return false
}

// Chat decoding recognizes prompt/completion names while billing also accepts
// input/output names and cache aliases. Fill missing fields from that same
// provider snapshot so conversion cannot tell a downstream key it consumed
// zero when the ledger recorded tokens. Never create a missing usage object.
func restoreConvertedChatUsageAliases(u *apicompat.ChatUsage, meter OpenAIUsage) {
	if u == nil {
		return
	}
	if u.PromptTokens == 0 {
		u.PromptTokens = meter.InputTokens
	}
	if u.CompletionTokens == 0 {
		u.CompletionTokens = meter.OutputTokens
	}
	if meter.CacheReadInputTokens <= 0 && meter.CacheCreationInputTokens <= 0 {
		return
	}
	if u.PromptTokensDetails == nil {
		u.PromptTokensDetails = &apicompat.ChatTokenDetails{}
	}
	d := u.PromptTokensDetails
	if d.CachedTokens == 0 {
		d.CachedTokens = meter.CacheReadInputTokens
	}
	if d.CacheCreationTokens == 0 && d.CacheWriteTokens == 0 {
		d.CacheCreationTokens = meter.CacheCreationInputTokens
	}
}

// Converted SSE events are written and flushed whole, so an idle comment
// cannot dispatch a half-written event. Called only on the request goroutine.
func convertedChatHeartbeat(c *gin.Context, headers func(), disconnected *bool) func() {
	return func() {
		if *disconnected || (c.Request != nil && c.Request.Context().Err() != nil) {
			return
		}
		headers()
		n, err := c.Writer.WriteString(": keepalive\n\n")
		if err != nil {
			*disconnected = true
			return
		}
		recordOpenAIStreamKeepaliveBytes(c, n)
		c.Writer.Flush()
	}
}

// Report a converted Chat failure once, in the client's protocol. A flushed
// preamble is not proof of success. Do not echo the upstream body or replay it.
func failConvertedChatStream(c *gin.Context, account *Account, id string, cause error, disconnected bool, write func(code, message string)) error {
	if !disconnected && (c.Request == nil || c.Request.Context().Err() == nil) {
		keepaliveCommitted := StopOpenAICompactSSEKeepaliveCommitted(c)
		recordOpenAIRawStreamTruncation(c, account, id, cause, "http_error")
		code, message := classifyOpenAIUpstreamStreamReadError(cause)
		if keepaliveCommitted || c.Writer.Written() {
			MarkOpsStreamFailure(c, "upstream_error", code, message, http.StatusBadGateway)
		}
		write(code, message)
	}
	return newOpenAIUpstreamStreamReadError(cause)
}

// logCCStreamMissingDoneSentinel 记录"上游未发 [DONE] 哨兵即结束"的 debug 日志。
func logCCStreamMissingDoneSentinel(logPrefix, requestID string) {
	logger.L().Debug(logPrefix+": upstream stream ended without done sentinel",
		zap.String("request_id", requestID),
	)
}

// readCCUpstreamJSONResponse 读取并解析 CC 非流式 JSON 响应，失败时以调用方
// 端点格式回写错误；成功时顺带提取 usage。account 与 upstreamModel 用于在解析
// 成结构体之前对原始响应体做 Ollama Cloud DeepSeek reasoning 归一化（未命中时
// 字节级透传，语义等同不挂）。
func (s *OpenAIGatewayService) readCCUpstreamJSONResponse(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	startTime time.Time,
	writeError compatErrorWriter,
) (*apicompat.ChatCompletionsResponse, OpenAIUsage, *int, error) {
	timed := newFirstByteReader(resp.Body, startTime)
	respBody, err := ReadUpstreamResponseBody(timed, s.cfg, c, openAITooLargeError)
	if err != nil {
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, OpenAIUsage{}, nil, fmt.Errorf("read upstream body: %w", err)
	}

	// Ollama Cloud DeepSeek 出站：在解析成结构体之前把 message/delta 里的
	// reasoning/thinking 归一化成 reasoning_content，让协议转换器看到与官方
	// DeepSeek 完全一致的形态。
	respBody = applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, respBody)

	var usage OpenAIUsage
	if account.IsRaccoon() {
		respBody, usage, err = prepareRaccoonClientJSON(respBody, upstreamModel)
		if err != nil {
			if retry := raccoonEmptyFailover(c, account, resp.Header.Get("x-request-id"), err, false, false); retry != nil {
				return nil, OpenAIUsage{}, nil, retry
			}
			writeError(c, http.StatusBadGateway, "api_error", err.Error())
			return nil, OpenAIUsage{}, nil, err
		}
	}
	var ccResp apicompat.ChatCompletionsResponse
	if err := json.Unmarshal(respBody, &ccResp); err != nil {
		writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return nil, OpenAIUsage{}, nil, fmt.Errorf("parse chat completions response: %w", err)
	}
	// 观察上游 CC JSON 回显的 model / service_tier（计费以回显为准）。
	// CC JSON 无 type 字段，按 untyped payload 观察（上游约束）。
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.ObserveOpenAI(respBody, "")
	}

	if !account.IsRaccoon() {
		usage, _ = extractOpenAIUsageFromJSONBytes(respBody)
		if account.IsOpenAIApiKey() {
			restoreConvertedChatUsageAliases(ccResp.Usage, usage)
		}
	}
	var firstTokenMs *int
	if chatCompletionResponseHasOutput(respBody, usage) {
		firstTokenMs = timed.firstTokenMs()
	}
	return &ccResp, usage, firstTokenMs, nil
}

// writeOpenAIResponsesFallbackError 以 /v1/responses 回退路径的既有错误格式回写；
// 若 pre-header SSE keepalive 或流式响应头已提交，则降级为 response.failed 终止事件，
// 避免把裸 JSON 写进已开启的 text/event-stream 流。
func writeOpenAIResponsesFallbackError(c *gin.Context, statusCode int, errType, message string) {
	MarkResponseCommitted(c)
	if StopOpenAICompactSSEKeepaliveCommitted(c) || (c.Writer.Written() && strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream")) {
		writeOpenAICompactSSEFailureMessage(c, statusCode, errType, message)
		return
	}
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
}
