//go:build unit

package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"net/http/httptest"
	"testing"
)

func TestRaccoonSlowStreamTimingSeparatesQueueAndOutput(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	core, logs := observer.New(zap.InfoLevel)
	log := zap.New(core)
	first := 150
	c.Set(service.OpsUpstreamLatencyMsKey, int64(75))
	result := &service.OpenAIForwardResult{FirstTokenMs: &first}
	logRaccoonStreamTiming(c, log, 1, "load_balance", 0, 128, 2, 30000, 30010, 500, result)
	require.Equal(t, 1, logs.Len())
	fields := logs.TakeAll()[0].ContextMap()
	require.EqualValues(t, 30000, fields["account_slot_ms"])
	require.EqualValues(t, 150, fields["forward_first_token_ms"])
	require.EqualValues(t, 75, fields["upstream_headers_ms"])
	c.Set(service.OpsUpstreamLatencyMsKey, nil)
	logRaccoonStreamTiming(c, log, 1, "load_balance", 0, 128, 2, 1, 5, 30000, nil)
	fields = logs.TakeAll()[0].ContextMap()
	require.Equal(t, false, fields["saw_first_token"])
	require.NotContains(t, fields, "forward_first_token_ms")
	require.NotContains(t, fields, "upstream_headers_ms")
	logRaccoonStreamTiming(c, log, 1, "load_balance", 0, 128, 2, 1, 5, 30000, result)
	require.Zero(t, logs.Len())
	// A fast thinking token followed by late visible text is still a slow request.
	text := 31000
	result.RawChatFirstTextFlushMs = &text
	logRaccoonStreamTiming(c, log, 1, "load_balance", 0, 128, 2, 1, 5, 45000, result)
	require.Equal(t, 1, logs.Len())
	fields = logs.TakeAll()[0].ContextMap()
	require.EqualValues(t, 150, fields["forward_first_token_ms"])
	require.EqualValues(t, 31000, fields["forward_first_text_flush_ms"])
}
