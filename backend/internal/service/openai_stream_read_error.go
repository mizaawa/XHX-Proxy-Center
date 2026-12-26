package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	// OpenAIUpstreamHTTP2StreamErrorCode is returned to OpenAI-compatible clients
	// when an upstream HTTP/2 response stream is reset after the request started.
	OpenAIUpstreamHTTP2StreamErrorCode = "upstream_http2_stream_error"
	OpenAIUpstreamStreamReadErrorCode  = "upstream_stream_read_error"
	// OpenAIUpstreamStreamTruncatedCode is returned when an upstream SSE stream
	// closes *cleanly* before delivering any terminal signal. A clean EOF carries
	// no transport error, so without this classification a truncated generation is
	// indistinguishable from a successful one.
	OpenAIUpstreamStreamTruncatedCode = "upstream_stream_truncated"
)

// ErrOpenAIUpstreamStreamTruncated marks an upstream SSE stream that ended at
// EOF — without a read error — before any terminal signal arrived.
var ErrOpenAIUpstreamStreamTruncated = errors.New("upstream stream ended before any terminal chunk")

var (
	errRawChatEmptyStream = errors.New("upstream chat completion contained neither an answer nor token usage")
	errRawChatErrorEvent  = errors.New("upstream sent a chat stream error event")
)

type openAIUpstreamStreamReadError struct {
	cause         error
	clientCode    string
	clientMessage string
}

func (e *openAIUpstreamStreamReadError) Error() string {
	return fmt.Sprintf("stream usage incomplete: %v", e.cause)
}

func (e *openAIUpstreamStreamReadError) Unwrap() error { return e.cause }

func newOpenAIUpstreamStreamReadError(err error) error {
	code, message := classifyOpenAIUpstreamStreamReadError(err)
	return &openAIUpstreamStreamReadError{
		cause:         err,
		clientCode:    code,
		clientMessage: message,
	}
}

// shouldClassifyOpenAIUpstreamStreamReadError excludes cancellation and
// response-size enforcement from upstream retry.
func shouldClassifyOpenAIUpstreamStreamReadError(err error, contexts ...context.Context) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
		return false
	}
	for _, ctx := range contexts {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
	}
	return true
}

// OpenAIUpstreamStreamReadErrorDetails returns the stable, sanitized client
// classification attached to an upstream stream read failure.
func OpenAIUpstreamStreamReadErrorDetails(err error) (code, message string, ok bool) {
	var streamErr *openAIUpstreamStreamReadError
	if !errors.As(err, &streamErr) || streamErr == nil {
		return "", "", false
	}
	return streamErr.clientCode, streamErr.clientMessage, true
}

func classifyOpenAIUpstreamStreamReadError(err error) (code, message string) {
	if err != nil {
		if errors.Is(err, errRawChatReadIdle) {
			return "upstream_stream_idle_timeout", "Upstream stopped sending chat stream data"
		}
		if errors.Is(err, errRawChatEmptyStream) || errors.Is(err, errRaccoonEmptyCompletion) {
			return "upstream_empty_completion", "Upstream returned no answer or token usage"
		}
		if errors.Is(err, errRawChatErrorEvent) {
			return "upstream_stream_error_event", "Upstream reported an error before completing the stream"
		}
		if errors.Is(err, ErrOpenAIUpstreamStreamTruncated) {
			return OpenAIUpstreamStreamTruncatedCode, "Upstream response stream ended before completion"
		}
		lower := strings.ToLower(err.Error())
		// net/http's HTTP/2 stream error is unexported. Its stable text contains
		// "stream error: stream ID ..."; match only the transport signature and
		// never pass the original text to the client.
		if strings.Contains(lower, "stream error: stream id ") ||
			(strings.Contains(lower, "http2:") && strings.Contains(lower, "stream")) {
			return OpenAIUpstreamHTTP2StreamErrorCode, "Upstream HTTP/2 stream failed"
		}
	}
	return OpenAIUpstreamStreamReadErrorCode, "Upstream response stream was interrupted"
}

func openAIUsageIsZero(u OpenAIUsage) bool {
	return u.InputTokens == 0 &&
		u.ImageInputTokens == 0 &&
		u.ImageCacheReadTokens == 0 &&
		u.OutputTokens == 0 &&
		u.CacheCreationInputTokens == 0 &&
		u.CacheCreation5mTokens == 0 &&
		u.CacheCreation1hTokens == 0 &&
		u.CacheCreation30mInputTokens == 0 &&
		u.CacheCreation12hInputTokens == 0 &&
		u.CacheReadInputTokens == 0 &&
		u.ImageOutputTokens == 0
}

// A failed Chat bridge can still return first-output timing for diagnostics.
// Only provider-reported partial usage is billable; never turn the error into
// an empty successful ledger entry. Other upstream protocols remain unchanged.
func (r *OpenAIForwardResult) IsUnmeteredChatReadFailure(err error) bool {
	if r == nil || err == nil || !r.Stream || (r.FirstTokenMs == nil && r.RawChatFirstTextFlushMs == nil) ||
		r.ImageCount != 0 || r.VideoCount != 0 || r.SearchCount != 0 || r.WebSearchCalls != 0 || r.AudioUsage != nil ||
		!openAIUsageIsZero(r.Usage) {
		return false
	}
	_, _, typed := OpenAIUpstreamStreamReadErrorDetails(err)
	return typed
}

// ShouldSkipUnmeteredOpenAIZeroUsage reports whether a failed, client-disconnected,
// or context-canceled OpenAI/Raccoon attempt carries zero provider-metered usage
// and no non-token billable units. Skipping prevents 0/0 usage log entries across
// both streaming and non-streaming requests.
func ShouldSkipUnmeteredOpenAIZeroUsage(account *Account, res *OpenAIForwardResult, forwardErr error, reqCtxErr error) bool {
	if res == nil || account == nil || (!account.IsRaccoon() && !account.IsOpenAIApiKey()) {
		return false
	}
	if res.ImageCount != 0 || res.VideoCount != 0 || res.SearchCount != 0 || res.WebSearchCalls != 0 || res.AudioUsage != nil {
		return false
	}
	if !openAIUsageIsZero(res.Usage) {
		return false
	}
	return forwardErr != nil || res.ClientDisconnect || reqCtxErr != nil
}
