package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// openaiCCRawAllowedHeaders 是 CC 直转路径专用的客户端 header 透传白名单。
//
// **关键**：不能复用 openaiAllowedHeaders——后者含 Codex 客户端专属 header
// （originator / session_id / x-codex-turn-state / x-codex-turn-metadata / conversation_id），
// 这些在 ChatGPT OAuth 上游是必需的，但透传给 DeepSeek/Kimi/GLM 等第三方
// OpenAI 兼容上游会造成：
//   - 完全忽略（多数友好厂商）——隐性污染上游统计
//   - 400 "unknown parameter"（严格上游）——可见错误
//
// 这里仅放行通用 HTTP header；content-type / authorization / accept 由上下文
// 显式设置，不依赖透传。
//
// 参见决策记录：
// pensieve/short-term/maxims/dont-reuse-shared-headers-whitelist-across-different-upstream-trust-domains
var openaiCCRawAllowedHeaders = map[string]bool{
	"accept-language": true,
	"user-agent":      true,
}

// forwardAsRawChatCompletions 直转客户端的 Chat Completions 请求到上游
// `{base_url}/v1/chat/completions`，**不**做 CC↔Responses 协议转换。
//
// 适用场景：account.platform=openai && account.type=apikey && 上游已被探测确认
// 不支持 /v1/responses 端点（如 GLM/Qwen 等第三方 OpenAI 兼容上游）；CN 供应商
// 固定 chat_completions 协议也走此路径。
//
// 与 ForwardAsChatCompletions 的关键差异：
//
//   - 不调用 apicompat.ChatCompletionsToResponses，body 仅做模型 ID 改写
//   - 上游 URL 拼到 /v1/chat/completions 而非 /v1/responses
//   - 流式响应 SSE 直接透传给客户端（上游 chunk 已是 CC 格式）
//   - 非流式响应 JSON 直接透传，仅按需提取 usage
//   - 不应用 codex OAuth transform（APIKey 路径无 OAuth）
//   - 不注入 prompt_cache_key（OAuth 专属机制）
//
// 调用入口：openai_gateway_chat_completions.go::ForwardAsChatCompletions
// 在函数顶部按 openai_compat.ShouldUseResponsesAPI 分流。
func (s *OpenAIGatewayService) forwardAsRawChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	return s.forwardAsRawChatCompletionsWithStartTime(ctx, c, account, body, defaultMappedModel, time.Now())
}

func (s *OpenAIGatewayService) forwardAsRawChatCompletionsWithStartTime(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	ensureRaccoonAffinitySeed(c, account, body)
	startTime = raccoonForwardStart(c, account, startTime)

	// 1. Parse minimal fields needed for routing/billing
	originalModel := gjson.GetBytes(body, "model").String()
	if originalModel == "" {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	clientStream := gjson.GetBytes(body, "stream").Bool()
	upstreamStream := clientStream || account.IsRaccoon()

	// 2. Resolve model mapping (same as ForwardAsChatCompletions)
	billingModel := resolveOpenAIForwardModel(account, originalModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := validateGPT61CompatRequest(body, upstreamModel); err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	SetOpsUpstreamModel(c, upstreamModel)
	grokCacheIdentity := ""
	if account.Platform == PlatformGrok {
		// Resolve before image bridging or other body rewrites so the fallback is
		// anchored to the client's stable conversation prefix.
		grokCacheIdentity = resolveGrokCacheIdentity(c, body, "", upstreamModel)
	}
	if openai.RequiresResponsesForToolCalls(upstreamModel) && (len(gjson.GetBytes(body, "tools").Array()) > 0 || len(gjson.GetBytes(body, "functions").Array()) > 0) {
		err := fmt.Errorf("%s requires Responses for tool calls; this account only supports Chat Completions", normalizeKnownOpenAICodexModel(upstreamModel))
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	if openai.IsGPT6SolOrLunaModelSpelling(upstreamModel) && (len(gjson.GetBytes(body, "tools").Array()) > 0 || len(gjson.GetBytes(body, "functions").Array()) > 0) && gjson.GetBytes(body, "reasoning_effort").String() != "none" {
		err := fmt.Errorf("%s requires Responses for tool calls with reasoning; this account only supports Chat Completions. Use reasoning_effort=none or a Responses-capable account", upstreamModel)
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	// 3. Rewrite model in body (no protocol conversion)
	upstreamBody := body
	if upstreamModel != originalModel {
		upstreamBody = ReplaceModelInBody(body, upstreamModel)
	}
	if normalizedBody, normalized := NormalizeGLMOpenAIReasoningEffort(upstreamBody, upstreamModel); normalized {
		upstreamBody = normalizedBody
	}

	// 4. Apply OpenAI fast policy on the CC body
	updatedBody, policyErr := s.applyOpenAIFastPolicyToBody(ctx, account, upstreamModel, upstreamBody)
	if policyErr != nil {
		var blocked *OpenAIFastBlockedError
		if errors.As(policyErr, &blocked) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", blocked.Message)
		}
		return nil, policyErr
	}
	upstreamBody = updatedBody
	// Keep the final outbound tier separate from the observed response tier so
	// usage recording can apply the selected credential's response contract.
	serviceTier := extractOpenAIServiceTierFromBody(upstreamBody)
	if account.Platform == PlatformGrok {
		strippedBody, stripErr := stripRedundantGrokChatViewImageTool(upstreamBody)
		if stripErr != nil {
			return nil, fmt.Errorf("strip redundant Grok Chat view_image tool: %w", stripErr)
		}
		upstreamBody = strippedBody
	}

	// Grok Composer does not accept image_url parts directly, but Grok Build
	// can describe the images first. Bridge only this exact failure mode.
	var token string
	var err error
	if !account.IsRaccoon() { // Native OAuth is resolved with its CAS snapshot at dispatch.
		var tokenKind string
		token, tokenKind, err = s.getRequestCredential(ctx, c, account)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(token) == "" {
			return nil, fmt.Errorf("account %d missing %s credential", account.ID, tokenKind)
		}
	}

	var bridgeUsage OpenAIUsage
	if account.Platform == PlatformGrok {
		bridgedBody, usage, bridged, bridgeErr := s.bridgeGrokComposerImageInputs(ctx, c, account, upstreamBody, token)
		if bridgeErr != nil {
			var failoverErr *UpstreamFailoverError
			if !errors.As(bridgeErr, &failoverErr) && c != nil && c.Writer != nil && !c.Writer.Written() {
				writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", bridgeErr.Error())
			}
			return nil, bridgeErr
		}
		if bridged {
			upstreamBody = bridgedBody
			addOpenAIUsage(&bridgeUsage, usage)
		}
	}

	if upstreamStream {
		if !clientStream {
			var streamSetErr error
			upstreamBody, streamSetErr = sjson.SetBytes(upstreamBody, "stream", true)
			if streamSetErr != nil {
				return nil, fmt.Errorf("enable upstream stream: %w", streamSetErr)
			}
		}
		var usageErr error
		upstreamBody, usageErr = ensureOpenAIChatStreamUsage(upstreamBody)
		if usageErr != nil {
			return nil, fmt.Errorf("enable stream usage: %w", usageErr)
		}
	}
	if account.Platform == PlatformGrok {
		upstreamBody, err = stripGrokChatPromptCacheKey(upstreamBody)
		if err != nil {
			return nil, fmt.Errorf("remove Responses-only Grok prompt cache key: %w", err)
		}
		upstreamBody, err = normalizeGrokChatReasoningEffort(upstreamBody, upstreamModel)
		if err != nil {
			return nil, fmt.Errorf("normalize Grok chat reasoning effort: %w", err)
		}
		upstreamBody, err = sanitizeGrokUnsupportedFields(upstreamBody)
		if err != nil {
			return nil, fmt.Errorf("sanitize Grok unsupported fields: %w", err)
		}
	}
	upstreamBody = applyRawChatCompletionsReasoningCompatRequest(account, upstreamModel, upstreamBody)
	upstreamBody = clampOllamaCloudUpstreamMaxTokens(account, upstreamBody)

	logger.L().Debug("openai chat_completions raw: forwarding without protocol conversion",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", clientStream),
		zap.Bool("upstream_stream", upstreamStream),
	)

	// 5. Build and send upstream request via the shared CC pipeline
	targetURL, err := s.rawChatCompletionsURL(account)
	if err != nil {
		return nil, err
	}
	upstreamBody, err = normalizeStrictChatDeveloperRoles(account, targetURL, upstreamBody)
	if err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	SetActualOpenAIUpstreamEndpoint(c, grokChatRawEndpoint)
	customUA := account.GetOpenAIUserAgent()
	if customUA == "" && account.IsGrokOAuth() {
		customUA = defaultGrokUpstreamUserAgent()
	}
	upstreamBody, err = prepareCCProviderBody(c, account, upstreamBody, writeChatCompletionsError)
	if err != nil {
		return nil, err
	}
	// Record the final provider-normalized effort, so usage and pricing match
	// the outbound request (for example GLM xhigh is forwarded as max).
	reasoningEffort := extractOpenAIReasoningEffortFromBody(upstreamBody, upstreamModel, billingModel, originalModel)
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, upstreamBody, upstreamModel)
	// A long prompt can be completely silent until the provider finishes prefill.
	// Keep the downstream connection alive without counting a comment as output.
	if clientStream && (account.IsRaccoon() || account.IsOpenAIApiKey()) && s.cfg != nil {
		stop := startOpenAISSEKeepalive(c, time.Duration(s.cfg.Gateway.StreamKeepaliveInterval)*time.Second)
		defer stop()
	}
	resp, attempt, err := s.sendCCUpstreamRequest(ctx, c, account, targetURL, upstreamBody, upstreamStream, token, customUA, grokCacheIdentity)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	// 7. Handle error response with failover
	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		if account.Platform == PlatformGrok {
			kind := "http_error"
			if s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody) {
				kind = "failover"
			}
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  firstNonEmpty(resp.Header.Get("x-request-id"), resp.Header.Get("xai-request-id")),
				Kind:               kind,
				Message:            upstreamMsg,
			})
			s.handleGrokAccountUpstreamError(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.StatusCode, resp.Header, respBody)
			if s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody) {
				retryable, retryDelay, retryDeadline, retryMax := grokSameAccountRetryMetadata(account, resp.StatusCode, respBody)
				return nil, &UpstreamFailoverError{
					StatusCode:               resp.StatusCode,
					ResponseBody:             respBody,
					ResponseHeaders:          resp.Header.Clone(),
					RetryableOnSameAccount:   retryable,
					RequestScopedTransient:   retryable && resp.StatusCode == http.StatusTooManyRequests,
					SameAccountRetryDelay:    retryDelay,
					SameAccountRetryDeadline: retryDeadline,
					SameAccountRetryMax:      retryMax,
				}
			}
			return s.handleChatCompletionsErrorResponse(resp, c, account, billingModel)
		}
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, attempt, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		return s.handleChatCompletionsErrorResponse(resp, c, account, billingModel)
	}

	if account.Platform == PlatformGrok {
		s.updateGrokUsageFromResponse(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.Header, resp.StatusCode)
	}

	// 8. Forward response
	var result *OpenAIForwardResult
	var forwardErr error
	if clientStream {
		result, forwardErr = s.streamRawChatCompletions(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime, len(body))
	} else {
		result, forwardErr = s.bufferRawChatCompletions(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
	}
	if result != nil {
		addOpenAIUsage(&result.Usage, bridgeUsage)
		result.UpstreamEndpoint = grokChatRawEndpoint
	}
	return result, forwardErr
}

func (s *OpenAIGatewayService) rawChatCompletionsURL(account *Account) (string, error) {
	if account.Platform == PlatformGrok {
		targetURL, err := buildGrokChatCompletionsURL(account, s.cfg, s.settingService)
		if err != nil {
			return "", fmt.Errorf("invalid grok base_url: %w", err)
		}
		return targetURL, nil
	}

	return s.openAIChatCompletionsTargetURL(account)
}

// streamRawChatCompletions 透传上游 CC SSE 流到客户端，并提取 usage（包括
// 末尾 [DONE] 之前的 chunk 中的 usage 字段，按 OpenAI CC 协议）。
//
// usage 字段仅在客户端请求 stream_options.include_usage=true 时出现于上游响应中。
// 网关会对上游强制打开 include_usage 以保证计费完整，并原样向下游透传 usage，
// 让级联代理或下游计费系统也能拿到完整用量。
func (s *OpenAIGatewayService) streamRawChatCompletions(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
	requestBodyLen int,
) (*OpenAIForwardResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)

	var usage OpenAIUsage
	var firstTokenMs *int
	clientDisconnected := false
	clientOutputStarted := false
	flushPending := false
	flushToClient := func() {
		if flushPending && !clientDisconnected && clientOutputStarted {
			c.Writer.Flush()
		}
		flushPending = false
	}
	pendingLines := make([]string, 0, 8)
	refusalDetector := newOpenAIChatSilentRefusalDetector(requestBodyLen)
	var lastWireUsage string
	var raccoonValidation raccoonStreamValidator
	var nativeMeter raccoonStreamMeter
	var stops raccoonPendingStops
	var trailingUsage, trailerEnvelope string
	var prelude *raccoonClientStream
	skipSeparator := false
	var streamErr error
	pendingBytes := 0
	isRaccoon := account.IsRaccoon()
	if isRaccoon {
		prelude = raccoonClientState(c)
	}
	clientModel := chatClientResponseModel(c, account, originalModel)
	semanticStream := isRaccoon || account.IsOpenAIApiKey()
	terminal := openAIRawStreamTerminalState{requireUsageTrailer: semanticStream}
	flushFirstEvent := semanticStream
	firstOutputPending := false
	var firstDataMs, firstAnyDataMs, firstDeltaMs, firstOutputFlushMs, firstTextFlushMs *int
	firstTextPending := false
	holdUnconfirmedStop := false
	var lastTransportPing time.Time
	sawReply, sawZeroMeter := false, false
	emptyCompletion := func() bool {
		// Reasoning opens a real stream, but is not a completed answer. A normal
		// stop with no reply AND no metering is invalid on the native protocol;
		// on arbitrary API-key channels distinguish an explicit 0/0 from absent usage.
		return emptyRawChatCompletion(usage, terminal.permitsEmpty, firstTokenMs != nil, sawReply, isRaccoon, sawZeroMeter)
	}
	var eventOpen bool
	var body io.Reader = resp.Body
	var pingInterval time.Duration
	ping := func() {
		// Before the first actual output the header-phase keepalive owns the writer.
		if !clientOutputStarted || clientDisconnected || (c.Request != nil && c.Request.Context().Err() != nil) {
			return
		}
		comment := ": keepalive\n\n"
		if eventOpen {
			comment = ": keepalive\n"
		} // Don't dispatch an incomplete SSE event.
		if _, err := c.Writer.WriteString(comment); err != nil {
			clientDisconnected = true
			return
		}
		c.Writer.Flush()
		lastTransportPing = time.Now()
	}
	if semanticStream && s.cfg != nil {
		pingInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
		limit := time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
		if pingInterval > 0 || limit > 0 {
			watched := newRawChatIdleReader(resp.Body, pingInterval, limit, ping)
			defer watched.stop()
			body = watched
		}
	}
	scanner := s.chatEventLines(&flushBeforeUpstreamRead{r: body, flush: flushToClient}, isRaccoon)

	writeNow := func(line string) {
		if clientDisconnected {
			return
		}
		if !clientOutputStarted {
			writeStreamHeaders()
			clientOutputStarted = true
		}
		if _, err := c.Writer.WriteString(line + "\n"); err != nil {
			clientDisconnected = true
			logger.L().Debug("openai chat_completions raw: client disconnected, continuing to drain upstream for billing", zap.Error(err), zap.String("request_id", requestID))
			return
		}
		eventOpen = line != ""
		flushPending = true
	}
	releasePending := func() {
		for _, line := range pendingLines {
			writeNow(line)
		}
		clear(pendingLines)
		pendingLines = pendingLines[:0]
		pendingBytes = 0
	}
	writeLine := func(line string) {
		if clientDisconnected {
			return
		}
		canRelease := refusalDetector.ShouldReleaseClientOutput()
		if semanticStream {
			canRelease = firstTokenMs != nil || usage != (OpenAIUsage{}) || terminal.permitsEmpty
		}
		deferMetadata := !clientOutputStarted && !canRelease
		if isRaccoon {
			deferMetadata = !raccoonValidation.sawOutput && !terminal.sawDone && !terminal.permitsEmpty
		}
		if holdUnconfirmedStop || deferMetadata {
			pendingBytes += len(line) + 1
			if semanticStream && (pendingBytes > 64<<10 || len(pendingLines) >= 1024) {
				streamErr = errors.New("unconfirmed chat stream metadata exceeds limit")
				return
			}
			pendingLines = append(pendingLines, line)
			// Ongoing upstream metadata can prevent the read-idle timer from firing.
			if holdUnconfirmedStop && pingInterval > 0 && time.Since(lastTransportPing) >= pingInterval {
				ping()
			}
			return
		}
		if len(pendingLines) > 0 {
			releasePending()
		}
		writeNow(line)
	}

	for streamErr == nil && scanner.Scan() {
		line := scanner.Text()
		if skipSeparator {
			skipSeparator = false
			if line == "" {
				continue
			}
		}
		if isRaccoon && len(stops.frames) > 0 && strings.HasPrefix(line, ":") {
			if pingInterval > 0 && time.Since(lastTransportPing) >= pingInterval {
				ping()
			}
			skipSeparator = true
			continue
		}
		if event, ok := extractOpenAISSEEventLine(line); semanticStream && ok && strings.TrimSpace(event) == "error" {
			streamErr = errRawChatErrorEvent
			break
		}
		if isRaccoon && strings.HasPrefix(strings.TrimSpace(line), "{") {
			streamErr = errRawChatErrorEvent
			break
		} // Bare JSON is not an empty SSE response.
		refusalDetector.ObserveSSELine(line)
		if payload, ok := extractOpenAISSEDataLine(line); ok {
			trimmedPayload := strings.TrimSpace(payload)
			if isRaccoon {
				normalized, err := nativeMeter.observe(payload, &raccoonValidation)
				if err != nil {
					streamErr = err
					break
				}
				if trimmedPayload == "[DONE]" {
					usage = nativeMeter.usage
				}
				if normalized != payload {
					line = line[:len(line)-len(payload)] + normalized
					payload, trimmedPayload = normalized, strings.TrimSpace(normalized)
				}
				if firstDataMs == nil && trimmedPayload != "" && trimmedPayload != "[DONE]" {
					elapsed := int(time.Since(startTime).Milliseconds())
					firstDataMs = &elapsed
				}
				if firstDeltaMs == nil && raccoonValidation.sawAnyDelta {
					elapsed := int(time.Since(startTime).Milliseconds())
					firstDeltaMs = &elapsed
				}
				if firstTokenMs == nil && trimmedPayload != "[DONE]" {
					if lead := prelude.lead(payload, clientModel); lead != nil {
						raw, e := json.Marshal(lead)
						if e != nil {
							streamErr = e
							break
						}
						ms := int(time.Since(startTime).Milliseconds())
						firstTokenMs = &ms
						pendingLines, pendingBytes = filterPendingRaccoonRoleOpeners(pendingLines)
						writeNow("data: " + string(raw))
						writeNow("")
						flushToClient()
						// A compatibility marker is not the provider's first output. Keep
						// its flush armed even if more events are already buffered.
					}
				}
			}
			terminal.ObserveDataLine(trimmedPayload)
			if semanticStream && terminal.sawDone && emptyCompletion() {
				streamErr = errRawChatEmptyStream
				break
			}
			if trimmedPayload != "[DONE]" {
				if semanticStream && !isRaccoon && firstAnyDataMs == nil && trimmedPayload != "" {
					elapsed := int(time.Since(startTime).Milliseconds())
					firstAnyDataMs = &elapsed
				}
				observer.ObserveOpenAI([]byte(payload), strings.TrimSpace(gjson.Get(payload, "type").String()))
				usageOnlyChunk := isOpenAIChatUsageOnlyStreamChunk(payload)
				rawUsage := gjson.Get(payload, "usage")
				if next, ok := openAIUsageFromGJSON(rawUsage); ok {
					if semanticStream && next == (OpenAIUsage{}) && rawUsage.Get("total_tokens").Int() == 0 {
						sawZeroMeter = sawZeroMeter || explicitZeroChatTokenPair(rawUsage)
					}
					if !semanticStream || next != (OpenAIUsage{}) || usage == (OpenAIUsage{}) {
						if semanticStream && !isRaccoon && usage != (OpenAIUsage{}) && next != (OpenAIUsage{}) {
							next = mergeOpenAIUsageSnapshot(usage, next)
						}
						usage = next
						if semanticStream && next != (OpenAIUsage{}) {
							wireRaw := rawUsage.Raw
							if !isRaccoon {
								if next.InputTokens > 0 && rawUsage.Get("prompt_tokens").Int() == 0 && rawUsage.Get("input_tokens").Int() == 0 {
									if patched, setErr := sjson.Set(wireRaw, "prompt_tokens", next.InputTokens); setErr == nil {
										wireRaw = patched
									}
								}
								if next.OutputTokens > 0 && rawUsage.Get("completion_tokens").Int() == 0 && rawUsage.Get("output_tokens").Int() == 0 {
									if patched, setErr := sjson.Set(wireRaw, "completion_tokens", next.OutputTokens); setErr == nil {
										wireRaw = patched
									}
								}
							}
							lastWireUsage = strings.Clone(wireRaw)
						}
					} else if rawUsage.Get("total_tokens").Int() == 0 {
						// Preserve the provider's actual snapshot on the wire too. A downstream
						// gateway or SDK may account exclusively from the final usage event.
						if fixed, err := sjson.SetRaw(payload, "usage", lastWireUsage); err == nil {
							line = line[:len(line)-len(payload)] + fixed
						}
					}
				}
				if semanticStream && (gjson.Get(payload, "error").Type != gjson.Null || gjson.Get(payload, "type").String() == "error") {
					streamErr = errRawChatErrorEvent
					break
				}
				if semanticStream && firstTextFlushMs == nil && !firstTextPending && !usageOnlyChunk {
					if isRaccoon {
						firstTextPending, sawReply = raccoonValidation.sawVisibleText, raccoonValidation.sawReply
					} else {
						text, reply := chatPayloadReply(trimmedPayload)
						firstTextPending = text
						sawReply = sawReply || reply
					}
				}
				// An eager client may treat finish_reason as final and never see a later
				// error. Forward thinking live; hold only the uncertain stop / zero
				// trailer until an answer, metering or the protocol boundary decides it.
				if !isRaccoon && semanticStream && !holdUnconfirmedStop && !sawReply && !terminal.permitsEmpty && usage == (OpenAIUsage{}) &&
					(terminal.sawFinishReason || (usageOnlyChunk && sawZeroMeter)) {
					holdUnconfirmedStop = true
					lastTransportPing = time.Now()
				}
				if flushFirstEvent && !firstOutputPending && !usageOnlyChunk {
					if isRaccoon {
						firstOutputPending = raccoonValidation.sawOutput
					} else {
						firstOutputPending = chatPayloadHasOutput(trimmedPayload)
					}
				}
				if firstTokenMs == nil && !usageOnlyChunk && (!semanticStream || firstOutputPending) {
					elapsed := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &elapsed
				}
			}
		}
		line = applyRawChatCompletionsReasoningCompatSSELine(account, upstreamModel, line)
		line = stripEmptyChatToolCallIdentityFromSSELine(line)

		if isRaccoon {
			line = rewriteRaccoonChatChunkModel(line, clientModel)
			if p, ok := extractOpenAISSEDataLine(line); ok {
				if strings.TrimSpace(p) == "[DONE]" { // Publish missing metering only after a validated terminal.
					nativeMeter.reconcileTotal()
					nativeMeter.ensureEstimatedOutput(upstreamModel, raccoonValidation.sawReply)
					clientUsage := nativeMeter.clientUsage(upstreamModel, raccoonValidation.sawReply)
					for _, stop := range stops.frames {
						if clientUsage != "" {
							stop, _ = sjson.SetRaw(stop, "usage", clientUsage)
						}
						writeLine("data: " + stop)
						writeLine("")
					}
					if trailerEnvelope != "" && clientUsage != "" {
						if trailingUsage == "" {
							trailingUsage = trailerEnvelope
						}
						trailer, _ := sjson.SetRaw(trailingUsage, "usage", clientUsage)
						writeLine("data: " + trailer)
						writeLine("")
					}
				} else {
					if id := gjson.Get(p, "id").Str; prelude.id != "" && id != "" && id != prelude.id {
						fixed, _ := sjson.Set(p, "id", prelude.id)
						line = line[:len(line)-len(p)] + fixed
						p = fixed
					}
					if terminal.sawFinishReason && trailerEnvelope == "" {
						trailerEnvelope = raccoonTrailerEnvelope(p)
					}
					if terminal.sawFinishReason && (len(stops.frames) > 0 || !gjson.Get(p, "usage").IsObject() || nativeMeter.usage.OutputTokens <= 0) {
						wasPending := len(stops.frames) > 0
						live, e := stops.hold(p)
						if e != nil {
							streamErr = e
							break
						}
						if !wasPending && len(stops.frames) > 0 {
							lastTransportPing = time.Now()
						}
						if live == "" {
							skipSeparator = true
							continue
						}
						if live != p {
							line = line[:len(line)-len(p)] + live
							p = live
						}
					}
					if terminal.sawFinishReason && isOpenAIChatUsageOnlyStreamChunk(p) {
						trailingUsage = p
						skipSeparator = true
						continue
					}
					// Some clients latch the first usage object. The meter already
					// retained this partial snapshot; never delay a live delta for it.
					if nativeMeter.usage.OutputTokens <= 0 && gjson.Get(p, "usage").IsObject() {
						if len(gjson.Get(p, "choices").Array()) == 0 {
							skipSeparator = true
							continue
						}
						live, err := sjson.Delete(p, "usage")
						if err != nil {
							streamErr = err
							break
						}
						line = line[:len(line)-len(p)] + live
					}
				}
			}
		} else {
			line = s.replaceModelInSSELine(line, upstreamModel, originalModel)
		}
		if holdUnconfirmedStop && (sawReply || usage != (OpenAIUsage{}) || terminal.permitsEmpty || terminal.sawDone) {
			holdUnconfirmedStop = false
		}
		writeLine(line)
		// A downstream SSE parser dispatches at the blank line. Flush that first
		// complete output event even when later chunks are already in the scanner.
		// The rest still batch before the next upstream read.
		if ((flushFirstEvent && firstOutputPending) || firstTextPending) && line == "" && clientOutputStarted && !clientDisconnected {
			flushToClient()
			elapsed := int(time.Since(startTime).Milliseconds())
			if flushFirstEvent && firstOutputPending {
				flushFirstEvent = false
				if isRaccoon {
					firstOutputFlushMs = &elapsed
				}
			}
			// A prior thinking/tool frame must not use up the first-text flush.
			if firstTextPending {
				firstTextFlushMs = &elapsed
				firstTextPending = false
			}
		}
		if semanticStream && terminal.sawDone {
			// [DONE] ends the protocol, not the TCP connection. Complete the SSE
			// event now so a lingering body cannot hold an account slot.
			writeLine("")
			break
		}
	}
	flushToClient()

	if isRaccoon {
		nativeMeter.reconcileTotal()
		if nativeMeter.usage != (OpenAIUsage{}) {
			usage = nativeMeter.usage
		}
	}

	resultWithUsage := func() *OpenAIForwardResult {
		return &OpenAIForwardResult{
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			Usage:                         usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			ReasoningEffort:               reasoningEffort,
			ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
			RawChatFirstDataMs:            firstDataMs,
			RawChatFirstOutputFlushMs:     firstOutputFlushMs,
			RawChatFirstTextFlushMs:       firstTextFlushMs,
			ClientDisconnect:              clientDisconnected,
		}
	}

	scanErr := scanner.Err()
	clientAborted := clientDisconnected || (c.Request != nil && c.Request.Context().Err() != nil)
	if isRaccoon && streamErr == nil && !terminal.sawDone && !clientAborted {
		streamErr = scanErr
		if streamErr == nil {
			streamErr = ErrOpenAIUpstreamStreamTruncated
		}
	}
	if semanticStream && streamErr == nil && !clientAborted && terminal.Terminated() {
		// Cumulative usage attached to a delta is not proof a broken connection finished.
		if scanErr != nil && !terminal.sawDone {
			streamErr = scanErr
		} else if emptyCompletion() {
			streamErr = errRawChatEmptyStream
		}
	}
	if streamErr != nil {
		if retry := raccoonEmptyFailover(c, account, requestID, streamErr, raccoonValidation.sawOutput || raccoonValidation.meteredOutput || raccoonValidation.explicitNonStop, clientAborted); retry != nil {
			return nil, retry
		}
		if errors.Is(streamErr, errRawChatEmptyStream) && !clientOutputStarted && refusalDetector.IsSilentRefusal() {
			return nil, newOpenAISilentRefusalFailoverError(c, account, requestID)
		}
		recordOpenAIRawStreamTruncation(c, account, requestID, streamErr, "http_error")
		if firstTokenMs == nil && usage == (OpenAIUsage{}) {
			return nil, newOpenAIUpstreamStreamReadError(streamErr)
		}
		return resultWithUsage(), newOpenAIUpstreamStreamReadError(streamErr)
	}
	if semanticStream && clientAborted && firstTokenMs == nil && usage == (OpenAIUsage{}) {
		return nil, context.Canceled
	}
	if scanErr != nil && !errors.Is(scanErr, context.Canceled) && !errors.Is(scanErr, context.DeadlineExceeded) {
		logger.L().Warn("openai chat_completions raw: stream read error",
			zap.Error(scanErr),
			zap.String("request_id", requestID),
		)
	}

	// 客户端取消/断开后上游读失败与上游截断不可区分（取消会连带取消上游请求），
	// 沿用既有语义：按已收到的用量正常收尾计费，不判为上游故障。
	if !semanticStream {
		clientAborted = clientAborted || errors.Is(scanErr, context.Canceled) || errors.Is(scanErr, context.DeadlineExceeded)
	}

	// 上游在任何终止信号之前结束：连接被 reset（scanErr != nil）或干净 EOF。
	// 两者都不能再记成功——此前统一返回 nil error，把上游截断伪装成
	// `HTTP 200 + usage 0/0`，客户端收到半截回答且 Ops 侧完全无感。
	if !clientAborted && terminal.IsTruncated(clientOutputStarted) {
		cause := scanErr
		if cause == nil {
			cause = ErrOpenAIUpstreamStreamTruncated
		}
		logger.L().Warn("openai chat_completions raw: upstream stream truncated before terminal chunk",
			zap.Error(cause),
			zap.String("request_id", requestID),
			zap.Int64("account_id", account.ID),
			zap.String("upstream_model", upstreamModel),
			zap.Bool("saw_sse_data", terminal.sawDataLine),
			zap.Bool("client_output_started", clientOutputStarted),
		)
		if !clientOutputStarted {
			// 响应头尚未提交：可以透明换号重试，客户端不会看到半截流。
			return nil, newOpenAIRawStreamTruncatedFailoverError(c, account, requestID, cause)
		}
		// 已写出语义字节：无法再 failover，改为带类型的上游错误。handler 会据此
		// 补发 SSE error 帧并把本次请求计入 SLA 失败。
		recordOpenAIRawStreamTruncation(c, account, requestID, cause, "http_error")
		if semanticStream && firstTokenMs == nil && usage == (OpenAIUsage{}) {
			return nil, newOpenAIUpstreamStreamReadError(cause)
		}
		return resultWithUsage(), newOpenAIUpstreamStreamReadError(cause)
	}

	if scanErr == nil && !clientAborted {
		if !clientOutputStarted && refusalDetector.IsSilentRefusal() {
			return nil, newOpenAISilentRefusalFailoverError(c, account, requestID)
		}
		// Compatible API-key servers may end with a clean EOF instead of [DONE].
		// The validation above decides the outcome before any deferred stop escapes.
		if len(pendingLines) > 0 {
			releasePending()
			flushToClient()
		}
	}

	if isRaccoon && !clientAborted {
		nativeMeter.ensureEstimatedOutput(upstreamModel, raccoonValidation.sawReply)
		if nativeMeter.usage != (OpenAIUsage{}) {
			usage = nativeMeter.usage
		}
	}

	if semanticStream && firstTokenMs == nil && (usage.OutputTokens > 0 || (isRaccoon && raccoonValidation.sawAnyDelta)) {
		switch {
		case firstDeltaMs != nil:
			firstTokenMs = firstDeltaMs
		case firstDataMs != nil:
			firstTokenMs = firstDataMs
		case firstAnyDataMs != nil:
			firstTokenMs = firstAnyDataMs
		default:
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}
	}

	if terminal.sawDone {
		raccoonOfferStreamBodyForReuse(resp)
	}
	return resultWithUsage(), nil
}

func mergeOpenAIUsageSnapshot(prev, next OpenAIUsage) OpenAIUsage {
	if next.InputTokens == 0 {
		next.InputTokens = prev.InputTokens
	}
	if next.OutputTokens == 0 {
		next.OutputTokens = prev.OutputTokens
	}
	if next.CacheReadInputTokens == 0 {
		next.CacheReadInputTokens = prev.CacheReadInputTokens
	}
	if next.CacheCreationInputTokens == 0 {
		next.CacheCreationInputTokens = prev.CacheCreationInputTokens
		if !next.cacheCreationInputTokensPresent {
			next.cacheCreationInputTokensPresent = prev.cacheCreationInputTokensPresent
		}
	}
	if next.CacheCreation5mTokens == 0 {
		next.CacheCreation5mTokens = prev.CacheCreation5mTokens
	}
	if next.CacheCreation1hTokens == 0 {
		next.CacheCreation1hTokens = prev.CacheCreation1hTokens
	}
	if next.CacheCreation30mInputTokens == 0 {
		next.CacheCreation30mInputTokens = prev.CacheCreation30mInputTokens
	}
	if next.CacheCreation12hInputTokens == 0 {
		next.CacheCreation12hInputTokens = prev.CacheCreation12hInputTokens
	}
	if next.ImageInputTokens == 0 {
		next.ImageInputTokens = prev.ImageInputTokens
	}
	if next.ImageCacheReadTokens == 0 {
		next.ImageCacheReadTokens = prev.ImageCacheReadTokens
	}
	if next.ImageOutputTokens == 0 {
		next.ImageOutputTokens = prev.ImageOutputTokens
	}
	return next
}

func isPureRaccoonRoleOrEmptyDeltaChunk(payload string) bool {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" || trimmed == "[DONE]" {
		return false
	}
	if gjson.Get(trimmed, "usage").IsObject() {
		return false
	}
	choices := gjson.Get(trimmed, "choices")
	if !choices.IsArray() {
		return false
	}
	arr := choices.Array()
	if len(arr) == 0 {
		return true
	}
	for _, choice := range arr {
		if strings.TrimSpace(choice.Get("finish_reason").String()) != "" {
			return false
		}
		delta := choice.Get("delta")
		if role := delta.Get("role").String(); role != "" && role != "assistant" {
			return false
		}
		if chatMessageHasOutput(delta) {
			return false
		}
	}
	return true
}

func filterPendingRaccoonRoleOpeners(lines []string) ([]string, int) {
	if len(lines) == 0 {
		return lines, 0
	}
	kept := make([]string, 0, len(lines))
	bytesCount := 0
	flushBlock := func(block []string) {
		if len(block) == 0 {
			return
		}
		hasData := false
		allPureRoleOrEmpty := true
		for _, l := range block {
			if p, ok := extractOpenAISSEDataLine(l); ok {
				hasData = true
				if !isPureRaccoonRoleOrEmptyDeltaChunk(p) {
					allPureRoleOrEmpty = false
					break
				}
			}
		}
		if hasData && allPureRoleOrEmpty {
			return
		}
		for _, l := range block {
			kept = append(kept, l)
			bytesCount += len(l) + 1
		}
	}
	start := 0
	for i, l := range lines {
		if l == "" {
			flushBlock(lines[start : i+1])
			start = i + 1
		}
	}
	if start < len(lines) {
		flushBlock(lines[start:])
	}
	return kept, bytesCount
}

// ensureOpenAIChatStreamUsage 确保 raw Chat Completions 流式请求会让上游返回 usage。
// usage 也会继续向下游透传，支持级联代理和下游计费系统。
func ensureOpenAIChatStreamUsage(body []byte) ([]byte, error) {
	updated, err := sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return body, err
	}
	return updated, nil
}

// Missing usage is not explicit 0/0. Accept both field names supported by the meter.
func explicitZeroChatTokenPair(u gjson.Result) bool {
	zero := func(k string) bool { v := u.Get(k); return v.Type == gjson.Number && v.Num == 0 }
	return (zero("prompt_tokens") || zero("input_tokens")) && (zero("completion_tokens") || zero("output_tokens"))
}

func isOpenAIChatUsageOnlyStreamChunk(payload string) bool {
	if strings.TrimSpace(payload) == "" {
		return false
	}
	usage := gjson.Get(payload, "usage")
	if !usage.Exists() || !usage.IsObject() {
		return false
	}
	choices := gjson.Get(payload, "choices")
	return !choices.Exists() || choices.Type == gjson.Null || (choices.IsArray() && len(choices.Array()) == 0)
}

// extractCCStreamUsage 从单个 CC 流式 chunk 的 payload 中提取 usage 字段。
// CC 协议中 usage 仅出现在末尾 chunk（且仅当 include_usage 生效时），
// 但上游可能在多个 chunk 中重复——总是用最新值。
func extractCCStreamUsage(payload string) *OpenAIUsage {
	usageResult := gjson.Get(payload, "usage")
	if !usageResult.Exists() || !usageResult.IsObject() {
		return nil
	}
	u, ok := openAIUsageFromGJSON(usageResult)
	if !ok {
		return nil
	}
	return &u
}

// bufferRawChatCompletions 透传上游 CC 非流式 JSON 响应。
func (s *OpenAIGatewayService) bufferRawChatCompletions(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")

	var respBody []byte
	var usage OpenAIUsage
	var firstTokenMs *int
	var firstDataMs *int
	if account.IsRaccoon() {
		buffered, err := s.readRaccoonBufferedChatResponse(c, resp, account, upstreamModel, startTime, writeChatCompletionsError)
		if err != nil {
			return nil, err
		}
		respBody = buffered.RawJSON
		usage = buffered.Usage
		firstTokenMs = buffered.FirstTokenMs
		firstDataMs = buffered.FirstDataMs
	} else {
		var err error
		timed := newFirstByteReader(resp.Body, startTime)
		respBody, err = ReadUpstreamResponseBody(timed, s.cfg, c, openAITooLargeError)
		if err != nil {
			if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
				writeChatCompletionsError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
			}
			return nil, fmt.Errorf("read upstream body: %w", err)
		}
		observer := upstreamResponseModelObserverFromContext(c)
		if observer == nil {
			observer = beginUpstreamResponseModelObservation(c)
		}
		observer.ObserveOpenAI(respBody, strings.TrimSpace(gjson.GetBytes(respBody, "type").String()))
		usage, _ = extractOpenAIUsageFromJSONBytes(respBody)
		if chatCompletionResponseHasOutput(respBody, usage) {
			firstTokenMs = timed.firstTokenMs()
		}
	}

	responseModel := gjson.GetBytes(respBody, "model").String()
	if requiresBillableGrokChatUsage(account, billingModel, upstreamModel, responseModel) && !hasBillableGrokChatUsage(usage) {
		upstreamRequestID := firstNonEmpty(requestID, resp.Header.Get("xai-request-id"))
		return nil, newGrokMissingUsageFailoverError(c, account, upstreamRequestID)
	}
	respBody = applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, respBody)
	rewriteFrom := upstreamModel
	if account.IsRaccoon() {
		rewriteFrom = responseModel
	}
	respBody = s.replaceModelInResponseBody(respBody, rewriteFrom, chatClientResponseModel(c, account, originalModel))

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	if account.IsRaccoon() {
		c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	} else if ct := resp.Header.Get("Content-Type"); ct != "" {
		c.Writer.Header().Set("Content-Type", ct)
	} else {
		c.Writer.Header().Set("Content-Type", "application/json")
	}
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = c.Writer.Write(respBody)

	return &OpenAIForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ReasoningEffort:               reasoningEffort,
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		Stream:                        false,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
		RawChatFirstDataMs:            firstDataMs,
	}, nil
}

// buildOpenAIChatCompletionsURL 拼接上游 Chat Completions 端点 URL。
//
//   - base 已是 /chat/completions：原样返回
//   - base 以 /v1 结尾：追加 /chat/completions
//   - base 以其他版本段结尾（如 /v4）：追加 /chat/completions
//   - 其他情况：追加 /v1/chat/completions
//
// 与 buildOpenAIResponsesURL 是姐妹函数。
func buildOpenAIChatCompletionsURL(base string) string {
	return buildOpenAIEndpointURL(base, "/v1/chat/completions")
}
