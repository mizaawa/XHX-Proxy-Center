package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type raccoonBufferedChatResult struct {
	RawJSON      []byte
	Response     *apicompat.ChatCompletionsResponse
	Usage        OpenAIUsage
	FirstTokenMs *int
	FirstDataMs  *int
}

type raccoonBufferedChunk struct {
	ID                string                       `json:"id"`
	Created           int64                        `json:"created"`
	Model             string                       `json:"model"`
	SystemFingerprint string                       `json:"system_fingerprint"`
	ServiceTier       string                       `json:"service_tier"`
	Choices           []raccoonBufferedChunkChoice `json:"choices"`
}

type raccoonBufferedChunkChoice struct {
	Index        int                       `json:"index"`
	Delta        raccoonBufferedChunkDelta `json:"delta"`
	FinishReason *string                   `json:"finish_reason"`
}

type raccoonBufferedChunkDelta struct {
	Role             string                      `json:"role"`
	Content          json.RawMessage             `json:"content"`
	Refusal          *string                     `json:"refusal"`
	ReasoningContent *string                     `json:"reasoning_content"`
	Reasoning        *string                     `json:"reasoning"`
	ToolCalls        []apicompat.ChatToolCall    `json:"tool_calls"`
	FunctionCall     *apicompat.ChatFunctionCall `json:"function_call"`
	Annotations      []apicompat.ChatAnnotation  `json:"annotations"`
}

type raccoonBufferedChoice struct {
	index            int
	role             string
	content          strings.Builder
	hasContent       bool
	refusal          strings.Builder
	reasoningContent strings.Builder
	annotations      []apicompat.ChatAnnotation
	toolCalls        map[int]*raccoonBufferedToolCall
	functionCall     *apicompat.ChatFunctionCall
	finishReason     string
}

type raccoonBufferedToolCall struct {
	id   string
	typ  string
	name string
	args strings.Builder
}

const raccoonBufferedPeekLimit = 4096

func peekRaccoonBufferedResponseKind(r io.Reader, contentType string) (isSSE bool, replay io.Reader, err error) {
	br := bufio.NewReader(r)
	var prefix []byte
	var firstNonWS byte
	hasNonWS := false
	for len(prefix) < raccoonBufferedPeekLimit {
		b, readErr := br.ReadByte()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return false, nil, readErr
		}
		prefix = append(prefix, b)
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			firstNonWS = b
			hasNonWS = true
			break
		}
	}
	replay = io.MultiReader(bytes.NewReader(prefix), br)
	if hasNonWS && firstNonWS == '{' {
		return false, replay, nil
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true, replay, nil
	}
	if !hasNonWS {
		return false, replay, nil
	}
	if firstNonWS == ':' {
		return true, replay, nil
	}
	peeked, _ := br.Peek(6)
	probe := string(append([]byte{firstNonWS}, peeked...))
	if strings.HasPrefix(probe, "data:") ||
		strings.HasPrefix(probe, "event:") ||
		strings.HasPrefix(probe, "id:") ||
		strings.HasPrefix(probe, "retry:") {
		return true, replay, nil
	}
	return false, replay, nil
}

func raccoonRequestContextErr(c *gin.Context) error {
	if c == nil || c.Request == nil {
		return nil
	}
	return c.Request.Context().Err()
}

// readRaccoonBufferedChatResponse reads a Raccoon upstream response for a
// non-streaming client (clientStream == false). Because Raccoon upstreams are
// forced to stream=true with stream_options.include_usage=true, this reader
// consumes SSE events, measures genuine first-token latency, validates and
// meters every chunk, and reconstructs a complete ChatCompletionsResponse.
// If the upstream (or a unit-test mock) responds with a JSON object instead of
// SSE, it falls back cleanly to ReadUpstreamResponseBody + prepareRaccoonClientJSON.
func (s *OpenAIGatewayService) readRaccoonBufferedChatResponse(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	startTime time.Time,
	writeError compatErrorWriter,
) (*raccoonBufferedChatResult, error) {
	if resp == nil || resp.Body == nil {
		err := errors.New("upstream response body is nil")
		if writeError != nil && c != nil {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, err
	}
	requestID := resp.Header.Get("x-request-id")
	var observer *upstreamResponseModelObserver
	if c != nil {
		observer = upstreamResponseModelObserverFromContext(c)
		if observer == nil {
			observer = beginUpstreamResponseModelObservation(c)
		}
	}

	var cfg *config.Config
	if s != nil {
		cfg = s.cfg
	}

	var body io.Reader = resp.Body
	var watched *rawChatIdleReader
	if cfg != nil && cfg.Gateway.StreamDataIntervalTimeout > 0 {
		idleLimit := time.Duration(cfg.Gateway.StreamDataIntervalTimeout) * time.Second
		watched = newRawChatIdleReader(resp.Body, 0, idleLimit, nil)
		defer func() {
			if watched != nil {
				watched.stop()
			}
		}()
		body = watched
	}

	isSSE, replay, peekErr := peekRaccoonBufferedResponseKind(body, resp.Header.Get("Content-Type"))
	if peekErr != nil {
		if ctxErr := raccoonRequestContextErr(c); ctxErr != nil {
			return nil, ctxErr
		}
		if retry := raccoonEmptyFailover(c, account, requestID, peekErr, false, false); retry != nil {
			return nil, retry
		}
		recordOpenAIRawStreamTruncation(c, account, requestID, peekErr, "http_error")
		if writeError != nil && c != nil {
			_, msg := classifyOpenAIUpstreamStreamReadError(peekErr)
			writeError(c, http.StatusBadGateway, "api_error", msg)
		}
		return nil, newOpenAIUpstreamStreamReadError(peekErr)
	}

	if !isSSE {
		return s.readRaccoonBufferedJSONFallback(c, replay, account, requestID, upstreamModel, observer, cfg, startTime, writeError)
	}

	var raccoonValidation raccoonStreamValidator
	var nativeMeter raccoonStreamMeter
	var firstTokenMs, firstDeltaMs, firstDataMs *int
	var streamErr error
	sawDone := false

	maxBytes := resolveUpstreamResponseReadLimit(cfg)
	var accumulatedBytes int64

	var (
		respID            string
		respCreated       int64
		respModel         string
		systemFingerprint string
		serviceTier       string
	)
	choicesByIndex := make(map[int]*raccoonBufferedChoice)

	scanner := s.chatEventLines(replay, true)
	for streamErr == nil && scanner.Scan() {
		line := scanner.Text()
		if event, ok := extractOpenAISSEEventLine(line); ok && strings.TrimSpace(event) == "error" {
			streamErr = errRawChatErrorEvent
			break
		}
		payload, ok := extractOpenAISSEDataLine(line)
		if !ok {
			if strings.HasPrefix(strings.TrimSpace(line), "{") {
				streamErr = errRawChatErrorEvent
				break
			}
			continue
		}
		trimmed := strings.TrimSpace(payload)
		if trimmed == "" {
			continue
		}

		accumulatedBytes += int64(len(trimmed))
		if maxBytes > 0 && accumulatedBytes > maxBytes {
			setOpsUpstreamError(c, http.StatusBadGateway, "upstream response too large", "")
			if c != nil {
				openAITooLargeError(c)
			}
			streamErr = fmt.Errorf("%w: limit=%d", ErrUpstreamResponseBodyTooLarge, maxBytes)
			break
		}

		if firstDataMs == nil && trimmed != "[DONE]" {
			ms := int(time.Since(startTime).Milliseconds())
			firstDataMs = &ms
		}

		normalized, err := nativeMeter.observe(trimmed, &raccoonValidation)
		if err != nil {
			streamErr = err
			break
		}
		if trimmed == "[DONE]" {
			sawDone = true
			break
		}

		if observer != nil {
			observer.ObserveOpenAI([]byte(normalized), strings.TrimSpace(gjson.Get(normalized, "type").String()))
		}
		if firstDeltaMs == nil && raccoonValidation.sawAnyDelta {
			ms := int(time.Since(startTime).Milliseconds())
			firstDeltaMs = &ms
		}
		if firstTokenMs == nil && raccoonValidation.sawOutput {
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}

		var chunk raccoonBufferedChunk
		if err := json.Unmarshal([]byte(normalized), &chunk); err != nil {
			streamErr = errors.New("invalid Raccoon stream chunk")
			break
		}
		if respID == "" && chunk.ID != "" {
			respID = chunk.ID
		}
		if respCreated == 0 && chunk.Created != 0 {
			respCreated = chunk.Created
		}
		if chunk.Model != "" {
			respModel = chunk.Model
		}
		if chunk.SystemFingerprint != "" {
			systemFingerprint = chunk.SystemFingerprint
		}
		if chunk.ServiceTier != "" {
			serviceTier = chunk.ServiceTier
		}

		for _, ch := range chunk.Choices {
			acc := choicesByIndex[ch.Index]
			if acc == nil {
				acc = &raccoonBufferedChoice{index: ch.Index}
				choicesByIndex[ch.Index] = acc
			}
			if acc.role == "" && ch.Delta.Role != "" {
				acc.role = ch.Delta.Role
			}
			appendRaccoonBufferedContent(acc, ch.Delta.Content)
			if ch.Delta.Refusal != nil && *ch.Delta.Refusal != "" {
				_, _ = acc.refusal.WriteString(*ch.Delta.Refusal)
			}
			if ch.Delta.ReasoningContent != nil && *ch.Delta.ReasoningContent != "" {
				_, _ = acc.reasoningContent.WriteString(*ch.Delta.ReasoningContent)
			} else if ch.Delta.Reasoning != nil && *ch.Delta.Reasoning != "" {
				_, _ = acc.reasoningContent.WriteString(*ch.Delta.Reasoning)
			}
			if len(ch.Delta.Annotations) > 0 {
				acc.annotations = append(acc.annotations, ch.Delta.Annotations...)
			}
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index == nil || *tc.Index < 0 {
					streamErr = errRaccoonToolArguments
					break
				}
				if acc.toolCalls == nil {
					acc.toolCalls = make(map[int]*raccoonBufferedToolCall)
				}
				tcAcc := acc.toolCalls[*tc.Index]
				if tcAcc == nil {
					tcAcc = &raccoonBufferedToolCall{}
					acc.toolCalls[*tc.Index] = tcAcc
				}
				if tc.ID != "" {
					tcAcc.id = tc.ID
				}
				if tc.Type != "" {
					tcAcc.typ = tc.Type
				}
				if tc.Function.Name != "" {
					tcAcc.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					_, _ = tcAcc.args.WriteString(tc.Function.Arguments)
				}
			}
			if streamErr != nil {
				break
			}
			if ch.Delta.FunctionCall != nil {
				if acc.functionCall == nil {
					acc.functionCall = &apicompat.ChatFunctionCall{}
				}
				if ch.Delta.FunctionCall.Name != "" {
					acc.functionCall.Name = ch.Delta.FunctionCall.Name
				}
				if ch.Delta.FunctionCall.Arguments != "" {
					acc.functionCall.Arguments += ch.Delta.FunctionCall.Arguments
				}
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				acc.finishReason = *ch.FinishReason
			}
		}
	}

	ctxErr := raccoonRequestContextErr(c)
	clientAborted := ctxErr != nil
	scanErr := scanner.Err()
	if streamErr == nil && scanErr != nil {
		streamErr = scanErr
	}
	if streamErr == nil && !sawDone {
		if clientAborted {
			streamErr = ctxErr
		} else {
			streamErr = ErrOpenAIUpstreamStreamTruncated
		}
	}

	if streamErr != nil {
		if clientAborted {
			return nil, ctxErr
		}
		if errors.Is(streamErr, ErrUpstreamResponseBodyTooLarge) {
			return nil, streamErr
		}
		if retry := raccoonEmptyFailover(c, account, requestID, streamErr, false, clientAborted); retry != nil {
			return nil, retry
		}
		recordOpenAIRawStreamTruncation(c, account, requestID, streamErr, "http_error")
		if writeError != nil && c != nil {
			_, msg := classifyOpenAIUpstreamStreamReadError(streamErr)
			writeError(c, http.StatusBadGateway, "api_error", msg)
		}
		return nil, newOpenAIUpstreamStreamReadError(streamErr)
	}

	// Stop the idle reader worker before handing resp.Body to the background
	// reuse drain so both goroutines never touch resp.Body concurrently.
	if watched != nil {
		watched.stop()
		watched = nil
	}
	raccoonOfferStreamBodyForReuse(resp)

	if firstTokenMs == nil && (nativeMeter.usage.OutputTokens > 0 || raccoonValidation.meteredOutput || raccoonValidation.sawAnyDelta) {
		switch {
		case firstDeltaMs != nil:
			firstTokenMs = firstDeltaMs
		case firstDataMs != nil:
			firstTokenMs = firstDataMs
		default:
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}
	}

	if respModel == "" {
		respModel = upstreamModel
	}
	nativeMeter.reconcileTotal()
	nativeMeter.ensureEstimatedOutput(upstreamModel, raccoonValidation.sawReply)
	ccResp, rawJSON, err := buildRaccoonBufferedChatCompletion(
		respID,
		respCreated,
		respModel,
		systemFingerprint,
		serviceTier,
		choicesByIndex,
		nativeMeter.clientUsage(upstreamModel, raccoonValidation.sawReply),
		nativeMeter.usage,
	)
	if err != nil {
		if writeError != nil && c != nil {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to encode upstream response")
		}
		return nil, fmt.Errorf("encode buffered chat completions response: %w", err)
	}

	return &raccoonBufferedChatResult{
		RawJSON:      rawJSON,
		Response:     ccResp,
		Usage:        nativeMeter.usage,
		FirstTokenMs: firstTokenMs,
		FirstDataMs:  firstDataMs,
	}, nil
}

func (s *OpenAIGatewayService) readRaccoonBufferedJSONFallback(
	c *gin.Context,
	replay io.Reader,
	account *Account,
	requestID string,
	upstreamModel string,
	observer *upstreamResponseModelObserver,
	cfg *config.Config,
	startTime time.Time,
	writeError compatErrorWriter,
) (*raccoonBufferedChatResult, error) {
	var onTooLarge TooLargeWriter
	if c != nil {
		onTooLarge = openAITooLargeError
	}
	timed := newFirstByteReader(replay, startTime)
	respBody, err := ReadUpstreamResponseBody(timed, cfg, c, onTooLarge)
	if err != nil {
		if ctxErr := raccoonRequestContextErr(c); ctxErr != nil {
			return nil, ctxErr
		}
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			if retry := raccoonEmptyFailover(c, account, requestID, err, false, false); retry != nil {
				return nil, retry
			}
			if writeError != nil && c != nil {
				writeError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
			}
		}
		return nil, fmt.Errorf("read upstream body: %w", err)
	}

	respBody, usage, err := prepareRaccoonClientJSON(respBody, upstreamModel)
	if err != nil {
		clientAborted := raccoonRequestContextErr(c) != nil
		if retry := raccoonEmptyFailover(c, account, requestID, err, false, clientAborted); retry != nil {
			return nil, retry
		}
		if !clientAborted && writeError != nil && c != nil {
			writeError(c, http.StatusBadGateway, "api_error", err.Error())
		}
		return nil, err
	}

	var ccResp apicompat.ChatCompletionsResponse
	if err := json.Unmarshal(respBody, &ccResp); err != nil {
		if writeError != nil && c != nil {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		}
		return nil, fmt.Errorf("parse chat completions response: %w", err)
	}
	if observer != nil {
		observer.ObserveOpenAI(respBody, strings.TrimSpace(gjson.GetBytes(respBody, "type").String()))
	}
	var firstTokenMs *int
	if usage.OutputTokens > 0 {
		firstTokenMs = timed.firstTokenMs()
	}
	return &raccoonBufferedChatResult{
		RawJSON:      respBody,
		Response:     &ccResp,
		Usage:        usage,
		FirstTokenMs: firstTokenMs,
	}, nil
}

func appendRaccoonBufferedContent(acc *raccoonBufferedChoice, raw json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		acc.hasContent = true
		_, _ = acc.content.WriteString(text)
		return
	}
	parsed := gjson.ParseBytes(trimmed)
	if !parsed.IsArray() {
		return
	}
	parsed.ForEach(func(_, part gjson.Result) bool {
		if v := part.Get("text"); v.Type == gjson.String && v.Str != "" {
			acc.hasContent = true
			_, _ = acc.content.WriteString(v.Str)
		} else if v := part.Get("output_text"); v.Type == gjson.String && v.Str != "" {
			acc.hasContent = true
			_, _ = acc.content.WriteString(v.Str)
		}
		if v := part.Get("refusal"); v.Type == gjson.String && v.Str != "" {
			_, _ = acc.refusal.WriteString(v.Str)
		}
		return true
	})
}

func buildRaccoonBufferedChatCompletion(
	id string,
	created int64,
	model string,
	systemFingerprint string,
	serviceTier string,
	choicesByIndex map[int]*raccoonBufferedChoice,
	clientUsageJSON string,
	meterUsage OpenAIUsage,
) (*apicompat.ChatCompletionsResponse, []byte, error) {
	choiceIndexes := make([]int, 0, len(choicesByIndex))
	for idx := range choicesByIndex {
		choiceIndexes = append(choiceIndexes, idx)
	}
	sort.Ints(choiceIndexes)

	choices := make([]apicompat.ChatChoice, 0, len(choiceIndexes))
	for _, idx := range choiceIndexes {
		acc := choicesByIndex[idx]
		role := acc.role
		if role == "" {
			role = "assistant"
		}
		msg := apicompat.ChatMessage{
			Role:             role,
			Refusal:          acc.refusal.String(),
			ReasoningContent: acc.reasoningContent.String(),
			Annotations:      acc.annotations,
			FunctionCall:     acc.functionCall,
		}
		if len(acc.toolCalls) > 0 {
			tcIndexes := make([]int, 0, len(acc.toolCalls))
			for tcIdx := range acc.toolCalls {
				tcIndexes = append(tcIndexes, tcIdx)
			}
			sort.Ints(tcIndexes)
			msg.ToolCalls = make([]apicompat.ChatToolCall, 0, len(tcIndexes))
			for _, tcIdx := range tcIndexes {
				tc := acc.toolCalls[tcIdx]
				typ := tc.typ
				if typ == "" {
					typ = "function"
				}
				msg.ToolCalls = append(msg.ToolCalls, apicompat.ChatToolCall{
					Index: nil,
					ID:    tc.id,
					Type:  typ,
					Function: apicompat.ChatFunctionCall{
						Name:      tc.name,
						Arguments: tc.args.String(),
					},
				})
			}
		}
		if acc.hasContent {
			encoded, err := json.Marshal(acc.content.String())
			if err != nil {
				return nil, nil, err
			}
			msg.Content = encoded
		} else if len(msg.ToolCalls) == 0 && msg.FunctionCall == nil {
			msg.Content = json.RawMessage(`""`)
		} else {
			msg.Content = json.RawMessage("null")
		}
		choices = append(choices, apicompat.ChatChoice{
			Index:        acc.index,
			Message:      msg,
			FinishReason: acc.finishReason,
		})
	}

	ccResp := &apicompat.ChatCompletionsResponse{
		ID:                id,
		Object:            "chat.completion",
		Created:           created,
		Model:             model,
		Choices:           choices,
		SystemFingerprint: systemFingerprint,
		ServiceTier:       serviceTier,
	}
	if clientUsageJSON != "" {
		var chatUsage apicompat.ChatUsage
		if err := json.Unmarshal([]byte(clientUsageJSON), &chatUsage); err == nil {
			restoreConvertedChatUsageAliases(&chatUsage, meterUsage)
			ccResp.Usage = &chatUsage
		}
	}

	rawJSON, err := json.Marshal(ccResp)
	if err != nil {
		return nil, nil, err
	}
	if clientUsageJSON != "" {
		if updated, setErr := sjson.SetRawBytes(rawJSON, "usage", []byte(clientUsageJSON)); setErr == nil {
			rawJSON = updated
		}
	}
	return ccResp, rawJSON, nil
}
