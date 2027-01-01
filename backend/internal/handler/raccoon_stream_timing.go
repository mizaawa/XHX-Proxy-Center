package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// Selection and slot are for this attempt; preForward includes admission and any
// earlier attempts. TTFT starts inside the forwarder, not at the HTTP handler.
func logRaccoonStreamTiming(c *gin.Context, log *zap.Logger, accountID int64, layer string, switches, requestBytes int, selectionMs, slotMs, preForwardMs, forwardMs int64, result *service.OpenAIForwardResult) {
	const slowMs = 5000
	var first *int
	if result != nil {
		first = result.FirstTokenMs
	}
	observedMs := forwardMs
	if first != nil {
		observedMs = int64(*first)
	}
	if result != nil && result.RawChatFirstTextFlushMs != nil {
		observedMs = int64(*result.RawChatFirstTextFlushMs)
	}
	if preForwardMs+observedMs < slowMs {
		return
	}
	fields := []zap.Field{
		zap.Int64("account_id", accountID),
		zap.String("route", c.FullPath()),
		zap.String("scheduler_layer", layer),
		zap.Int("switch_count", switches),
		zap.Int("request_bytes", requestBytes),
		zap.Int64("selection_ms", selectionMs),
		zap.Int64("account_slot_ms", slotMs),
		zap.Int64("pre_forward_ms", preForwardMs),
		zap.Int64("forward_ms", forwardMs),
		zap.Bool("saw_first_token", first != nil),
	}
	if c.Request != nil {
		fields = append(fields, zap.Int("inference_attempts", service.RaccoonDispatches(c.Request.Context())))
	}
	fields = append(fields, service.RaccoonDispatchFields(c)...)
	if ms, ok := getContextInt64(c, service.OpsUpstreamLatencyMsKey); ok {
		fields = append(fields, zap.Int64("upstream_headers_ms", ms))
		if afterUpload, seen := getContextInt64(c, service.OpsRaccoonPostUploadHeadersMsKey); seen {
			fields = append(fields, zap.Int64("upstream_post_upload_headers_ms", afterUpload))
		}
	}
	if first != nil {
		fields = append(fields, zap.Int("forward_first_token_ms", *first))
	}
	if result != nil {
		fields = append(fields, zap.Int("input_tokens", result.Usage.InputTokens), zap.Int("output_tokens", result.Usage.OutputTokens), zap.Int("cache_read_tokens", result.Usage.CacheReadInputTokens))
		if ms := result.RawChatFirstDataMs; ms != nil {
			fields = append(fields, zap.Int("forward_first_data_ms", *ms))
		}
		if ms := result.RawChatFirstTextFlushMs; ms != nil {
			fields = append(fields, zap.Int("forward_first_text_flush_ms", *ms))
		}
		if ms := result.RawChatFirstOutputFlushMs; ms != nil {
			fields = append(fields, zap.Int("forward_first_output_flush_ms", *ms))
		}
	}
	log.Info("raccoon.stream_timing", fields...)
}
