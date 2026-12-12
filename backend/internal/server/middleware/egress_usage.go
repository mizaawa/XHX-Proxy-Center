package middleware

import (
	"context"
	"math"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/gin-gonic/gin"
)

type egressConfigSource interface {
	EgressUsageSettings(context.Context) (egressusage.Config, error)
}

// Install outside opsCaptureWriter: accounting, audit and any inner writers
// see original provider/bridge bytes. Never change request bodies or headers.
func EgressUsage(src egressConfigSource, cfg *config.Config) gin.HandlerFunc {
	maxJSON, maxSSE := config.DefaultUpstreamResponseReadMaxBytes, int64(500<<20)
	if cfg != nil {
		if v := cfg.Gateway.UpstreamResponseReadMaxBytes; v > 0 {
			maxJSON = v
		}
		if v := cfg.Gateway.MaxLineSize; v > 0 {
			maxSSE = int64(v)
		}
		if v := cfg.Gateway.SSEEventMaxBytes; v > 0 {
			maxSSE = max(maxSSE, v)
		}
	}
	var prefetch func(context.Context)
	if source, ok := src.(interface{ PrefetchEgressUsageSettings(context.Context) }); ok {
		prefetch = source.PrefetchEgressUsageSettings
	}
	return func(c *gin.Context) {
		proto, stream := egressusage.Classify(c.Request.Method, c.Request.URL.Path)
		if proto == egressusage.None || src == nil {
			c.Next()
			return
		}
		ctx := c.Request.Context()
		load := func() egressusage.Config {
			v, err := src.EgressUsageSettings(ctx)
			if err != nil {
				return egressusage.Default()
			}
			return v
		}
		if c.Request.Method == http.MethodGet {
			c.Request = c.Request.WithContext(egressusage.WithTurns(ctx, &egressusage.Turns{Load: load}))
			c.Next()
			return
		}
		if prefetch != nil {
			c.Request = c.Request.WithContext(egressusage.WithHTTPPolicyPrefetch(ctx, prefetch))
		}
		rw := &egressWriter{ResponseWriter: c.Writer, proto: proto, stream: stream, load: load, maxJSON: int(min(maxJSON, math.MaxInt)), maxSSE: int(min(maxSSE, math.MaxInt))}
		c.Writer = rw
		defer func() { c.Writer = rw.ResponseWriter }()
		c.Next()
		if rw.body != nil {
			if err := rw.body.Finish(); err != nil {
				_ = c.Error(err)
			}
		}
	}
}

type egressWriter struct {
	gin.ResponseWriter
	proto           egressusage.Protocol
	stream, init    bool
	maxJSON, maxSSE int
	load            func() egressusage.Config
	body            *egressusage.Body
}

func (w *egressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *egressWriter) prepare() {
	if w.init {
		return
	}
	status := w.Status()
	if status < 200 || status >= 300 {
		return
	}
	h := w.Header()
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(h.Get("Content-Type"), ";", 2)[0]))
	sse := ct == "text/event-stream"
	if !sse && ct != "application/json" && !strings.HasSuffix(ct, "+json") && ct != "application/x-ndjson" {
		return
	}
	w.init = true
	if enc := h.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return
	}
	sample := w.load().Sample(w.stream || sse)
	if !sample.Active() {
		return
	}
	h.Del("Content-Length")
	h.Del("ETag")
	h.Del("Content-MD5")
	h.Set(egressusage.Header, "simulated")
	limit := w.maxJSON
	if sse || w.stream {
		limit = w.maxSSE
	}
	w.body = egressusage.NewBody(w.ResponseWriter, w.proto, sample, sse, limit)
}
func (w *egressWriter) Write(b []byte) (int, error) {
	w.prepare()
	if w.body == nil {
		return w.ResponseWriter.Write(b)
	}
	w.ResponseWriter.WriteHeaderNow()
	return w.body.Write(b)
}
func (w *egressWriter) WriteString(s string) (int, error) {
	w.prepare()
	if w.body == nil {
		return w.ResponseWriter.WriteString(s)
	}
	return w.Write([]byte(s))
}
func (w *egressWriter) WriteHeaderNow() { w.prepare(); w.ResponseWriter.WriteHeaderNow() }
func (w *egressWriter) Flush()          { w.prepare(); w.ResponseWriter.Flush() }
