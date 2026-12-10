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
	if ms, ok := getContextInt64(c, service.OpsUpstreamLatencyMsKey); ok {
		fields = append(fields, zap.Int64("upstream_headers_ms", ms))
	}
	if first != nil {
		fields = append(fields, zap.Int("forward_first_token_ms", *first))
	}
	if result != nil {
		fields = append(fields, zap.Int("input_tokens", result.Usage.InputTokens), zap.Int("output_tokens", result.Usage.OutputTokens))
	}
	log.Info("raccoon.stream_timing", fields...)
}
