package service

import (
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const raccoonDispatchTimingKey = "raccoon.dispatch_timing"

// One record per forward attempt, shared by the account test and gateway.
// Transport callbacks and the idle reader publish timestamps atomically.
type raccoonDispatchTiming struct {
	start                                            time.Time
	credential, retryCredential                      time.Duration
	dispatches                                       int
	stream                                           bool
	transport                                        []zap.Field
	firstRead                                        atomic.Pointer[time.Time]
	probeFirstData, probeFirstOutput, probeTextFlush *int
}

// Observe the caller's first successful body read, including comments or a
// partial SSE line. Never prefetch, change the read size, or wait for EOF.
type raccoonTimedBody struct {
	io.ReadCloser
	first *atomic.Pointer[time.Time]
}

func (b *raccoonTimedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.first.Load() == nil {
		now := time.Now()
		b.first.CompareAndSwap(nil, &now)
	}
	return n, err
}

// BeginRaccoonDispatchTiming clears stale observations before each account attempt.
func BeginRaccoonDispatchTiming(c *gin.Context, start time.Time, stream bool) {
	c.Set(raccoonDispatchTimingKey, &raccoonDispatchTiming{start: start, stream: stream})
	c.Set(OpsUpstreamLatencyMsKey, nil)
	c.Set(OpsRaccoonPostUploadHeadersMsKey, nil)
}

func raccoonTiming(c *gin.Context) *raccoonDispatchTiming {
	if c == nil {
		return nil
	}
	v, _ := c.Get(raccoonDispatchTimingKey)
	d, _ := v.(*raccoonDispatchTiming)
	return d
}

// Include request mapping and protocol preparation in the same attempt clock
// as transport milestones. Selection and slot waits precede this clock.
func raccoonForwardStart(c *gin.Context, account *Account, fallback time.Time) time.Time {
	if account.IsRaccoon() {
		if d := raccoonTiming(c); d != nil {
			return d.start
		}
	}
	return fallback
}

// RaccoonDispatchFields contains only stage durations, counts and flags.
func RaccoonDispatchFields(c *gin.Context) []zap.Field {
	d := raccoonTiming(c)
	if d == nil {
		return nil
	}
	fields := []zap.Field{zap.Bool("stream", d.stream), zap.Int("dispatch_count", d.dispatches)}
	if d.credential > 0 {
		fields = append(fields, zap.Int64("credential_ms", d.credential.Milliseconds()))
	}
	if d.retryCredential > 0 {
		fields = append(fields, zap.Int64("retry_credential_ms", d.retryCredential.Milliseconds()))
	}
	if at := d.firstRead.Load(); at != nil {
		fields = append(fields, zap.Int64("forward_first_read_ms", at.Sub(d.start).Milliseconds()))
	}
	return append(fields, d.transport...)
}

func (d *raccoonDispatchTiming) dispatch(c *gin.Context, req *http.Request, do func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	type connection struct {
		at     time.Time
		reused bool
	}
	var connected atomic.Pointer[connection]
	var sent, responseStart atomic.Pointer[time.Time]
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			connected.Store(&connection{time.Now(), info.Reused})
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				now := time.Now()
				sent.Store(&now)
			}
		},
		GotFirstResponseByte: func() {
			now := time.Now()
			responseStart.Store(&now)
		},
	}
	c.Set(OpsRaccoonPostUploadHeadersMsKey, nil)
	d.firstRead.Store(nil)
	start := time.Now()
	d.dispatches++
	d.transport = []zap.Field{zap.Int64("dispatch_start_ms", start.Sub(d.start).Milliseconds())}
	resp, err := do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	end := time.Now()
	if err != nil || resp == nil {
		return resp, err
	}
	d.transport = append(d.transport, zap.Int64("headers_at_ms", end.Sub(d.start).Milliseconds()), zap.Bool("upstream_decompressed", resp.Uncompressed))
	if at := responseStart.Load(); at != nil {
		d.transport = append(d.transport, zap.Int64("response_start_ms", at.Sub(d.start).Milliseconds()))
	}
	if resp.StatusCode == http.StatusOK && resp.Body != nil {
		resp.Body = &raccoonTimedBody{ReadCloser: resp.Body, first: &d.firstRead}
	}
	conn, upload := connected.Load(), sent.Load()
	if conn != nil {
		d.transport = append(d.transport, zap.Bool("connection_reused", conn.reused), zap.Int64("dispatch_to_conn_ms", conn.at.Sub(start).Milliseconds()))
	}
	if upload != nil && !upload.After(end) {
		SetOpsLatencyMs(c, OpsRaccoonPostUploadHeadersMsKey, end.Sub(*upload).Milliseconds())
		if conn != nil && !conn.at.After(*upload) {
			d.transport = append(d.transport, zap.Int64("conn_to_upload_ms", upload.Sub(conn.at).Milliseconds()))
		}
	}
	return resp, nil
}

func (d *raccoonDispatchTiming) mark(offset **int) {
	if *offset == nil {
		ms := int(time.Since(d.start).Milliseconds())
		*offset = &ms
	}
}

func (d *raccoonDispatchTiming) logProbe(c *gin.Context, accountID int64) {
	fields := append(RaccoonDispatchFields(c), zap.Int64("account_id", accountID), zap.Int64("forward_ms", time.Since(d.start).Milliseconds()), zap.Bool("saw_first_token", d.probeFirstOutput != nil))
	if v, _ := c.Get(OpsRaccoonPostUploadHeadersMsKey); v != nil {
		fields = append(fields, zap.Int64("upstream_post_upload_headers_ms", c.GetInt64(OpsRaccoonPostUploadHeadersMsKey)))
	}
	if d.probeFirstData != nil {
		fields = append(fields, zap.Int("forward_first_data_ms", *d.probeFirstData))
	}
	if d.probeFirstOutput != nil {
		fields = append(fields, zap.Int("forward_first_token_ms", *d.probeFirstOutput))
	}
	if d.probeTextFlush != nil {
		fields = append(fields, zap.Int("forward_first_text_flush_ms", *d.probeTextFlush))
	}
	logger.L().Info("raccoon.probe_timing", fields...)
}
