package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type fixedEgressConfig struct {
	v     egressusage.Config
	reads int
}

func (f *fixedEgressConfig) EgressUsageSettings(context.Context) (egressusage.Config, error) {
	f.reads++
	return f.v, nil
}
func TestEgressProjectionBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const upstream = `{"id":"fixture","usage":{"prompt_tokens":10000,"completion_tokens":1000,"total_tokens":11000}}`
	const request = `{"messages":[{"role":"user","content":"unchanged"}]}`
	for _, tc := range []struct {
		path              string
		enabled, eligible bool
		status            int
	}{{"/chat/completions", true, true, 200}, {"/v1/chat/completions", false, true, 200}, {"/v1/embeddings", true, false, 200}, {"/v1/responses/input_tokens", true, false, 200}, {"/v1/chat/completions", true, true, 429}} {
		t.Run(tc.path+strconv.Itoa(tc.status), func(t *testing.T) {
			src := &fixedEgressConfig{v: egressusage.Default()}
			src.v.Enabled = tc.enabled
			src.v.ReadMin = 90
			src.v.ReadMax = 90
			src.v.WriteMin = 90
			src.v.WriteMax = 90
			src.v.ScaleEnabled = tc.enabled
			src.v.ScalePercent = 123
			engine := gin.New()
			engine.Use(EgressUsage(src, nil))
			var forwarded, ledger string
			engine.POST(tc.path, func(c *gin.Context) {
				b, _ := io.ReadAll(c.Request.Body)
				forwarded = string(b)
				raw := []byte(upstream)
				c.Header("Content-Length", strconv.Itoa(len(raw)))
				c.Data(tc.status, "application/json; charset=utf-8", raw)
				ledger = string(raw)
			})
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(request)))
			if forwarded != request || ledger != upstream || w.Code != tc.status {
				t.Fatal("forwarded request, site ledger, or HTTP status changed")
			}
			if tc.enabled && tc.eligible && tc.status == 200 {
				if gjson.Get(w.Body.String(), "usage.prompt_tokens").Int() != 12300 || w.Result().Header.Get("Content-Length") != "" || w.Header().Get(egressusage.Header) != "simulated" {
					t.Fatal(w.Body.String(), w.Header())
				}
			} else if w.Body.String() != upstream || w.Header().Get(egressusage.Header) != "" {
				t.Fatal("out-of-scope or disabled output modified")
			}
			if (!tc.eligible || tc.status >= 400) && src.reads != 0 {
				t.Fatal("unrelated request read egress settings")
			}
		})
	}
}

// Unknown, still-encoded representations must never be parsed as clear JSON.
func TestEgressAlreadyEncodedPassesThrough(t *testing.T) {
	src := &fixedEgressConfig{v: egressusage.Default()}
	src.v.Enabled = true
	r := gin.New()
	r.Use(EgressUsage(src, nil))
	const opaque = "opaque encoded bytes"
	r.POST("/v1/responses", func(c *gin.Context) {
		c.Header("Content-Encoding", "br")
		c.Header("Content-Length", strconv.Itoa(len(opaque)))
		c.Data(200, "application/json", []byte(opaque))
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/responses", nil))
	if w.Body.String() != opaque || w.Header().Get("Content-Encoding") != "br" || w.Header().Get(egressusage.Header) != "" || src.reads != 0 {
		t.Fatal("encoded response was touched")
	}
}
