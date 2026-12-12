//go:build unit

package handler

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egressusage"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Only the origin changes. Exercise the normal HTTP transport, response body
// wrappers, idle reader, protocol bridge, handler and response middleware.
type raccoonLoopback struct {
	service.HTTPUpstream
	target *url.URL
}

func (u raccoonLoopback) Do(req *http.Request, proxy string, id int64, n int) (*http.Response, error) {
	if req.URL.String() != service.RaccoonChatURL || proxy != "" {
		return nil, fmt.Errorf("unexpected fixture route")
	}
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host, r.Host = u.target.Scheme, u.target.Host, u.target.Host
	r.Header.Del("Authorization")
	return u.HTTPUpstream.Do(r, "", id, n)
}

type raccoonEgressPolicy struct{ active bool }

func (p raccoonEgressPolicy) EgressUsageSettings(context.Context) (egressusage.Config, error) {
	v := egressusage.Default()
	v.ScaleEnabled, v.ScalePercent = p.active, 200
	return v, nil
}

func TestRaccoonHTTPEventDelivery(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		for _, encoding := range []string{"identity", "gzip", "zstd"} {
			for _, active := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/egress=%t", route, encoding, active), func(t *testing.T) {
					testRaccoonHTTPEventDelivery(t, route, encoding, active, false)
				})
			}
		}
	}
}

// A cold settings lookup must overlap the request to the model rather than
// occupying the writer after the first complete upstream event arrives.
func TestRaccoonHTTPEventDeliveryWithColdUsagePolicy(t *testing.T) {
	for _, route := range []string{"chat/completions", "responses", "messages"} {
		t.Run(route, func(t *testing.T) {
			testRaccoonHTTPEventDelivery(t, route, "identity", true, true)
		})
	}
}

type raccoonColdEgressRepo struct {
	service.SettingRepository
	ready chan struct{}
}

func (r raccoonColdEgressRepo) GetValue(ctx context.Context, _ string) (string, error) {
	select {
	case <-time.After(200 * time.Millisecond):
		close(r.ready)
		return `{"scale_enabled":true,"scale_percent":200}`, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func testRaccoonHTTPEventDelivery(t *testing.T, route, encoding string, active, coldPolicy bool) {
	// The next event does not exist until a real downstream SSE client has
	// dispatched the previous one. Even the final delta must not wait for usage.
	parts := []string{"first", "middle", "last"}
	acks := make(chan struct{}, len(parts))
	abort := make(chan struct{})
	sent := make(chan time.Time, len(parts))
	cfg := &config.Config{}
	var policyReady chan struct{}
	var policyReadyAtFirst chan bool
	egress := middleware.EgressUsage(raccoonEgressPolicy{active}, cfg)
	if coldPolicy {
		policyReady = make(chan struct{})
		policyReadyAtFirst = make(chan bool, 1)
		egress = middleware.EgressUsage(service.NewSettingService(raccoonColdEgressRepo{ready: policyReady}, cfg), cfg)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("stream requested compressed delivery")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var dst io.Writer = w
		var encoder interface {
			io.WriteCloser
			Flush() error
		}
		switch encoding {
		case "gzip":
			encoder = gzip.NewWriter(w)
		case "zstd":
			var err error
			encoder, err = zstd.NewWriter(w)
			if err != nil {
				t.Error(err)
				return
			}
		}
		if encoder != nil {
			w.Header().Set("Content-Encoding", encoding)
			dst = encoder
			defer func() { _ = encoder.Close() }()
		}
		flush := func() {
			if encoder != nil {
				_ = encoder.Flush()
			}
			_ = http.NewResponseController(w).Flush()
		}
		if coldPolicy {
			// Model processing gives the lookup time to finish. The timeout also
			// lets the old serial path advance, so we can measure its flush lag.
			select {
			case <-policyReady:
				policyReadyAtFirst <- true
			case <-time.After(time.Second):
				policyReadyAtFirst <- false
			case <-r.Context().Done():
				return
			}
		}
		for i, part := range parts {
			stop := "null"
			if i == len(parts)-1 {
				stop = `"stop"`
			}
			sent <- time.Now()
			fmt.Fprintf(dst, `data: {"id":"x","choices":[{"index":0,"delta":{"content":%q},"finish_reason":%s}],"usage":{"prompt_tokens":12,"completion_tokens":0}}`+"\n\n", part, stop)
			flush()
			select {
			case <-acks:
			case <-abort:
				return
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(dst, `data: {"choices":[],"usage":{"completion_tokens":4}}`+"\n\ndata: [DONE]\n\n")
		flush()
		// [DONE] must be sufficient; do not signal transport EOF.
		select {
		case <-abort:
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	u := raccoonLoopback{repository.NewHTTPUpstream(cfg), target}
	ledger := new(raccoonRetryLedger)
	router := newRaccoonRetryRouter(t, u, ledger, middleware.ServerTiming(true),
		egress, OpsErrorLoggerMiddleware(nil))
	server := httptest.NewServer(router)
	defer server.Close()
	defer close(abort)
	input := `"messages":[{"role":"user","content":"hi"}],"max_tokens":32`
	if route == "responses" {
		input = `"input":"hi"`
	}
	body := `{"model":"` + service.RaccoonDefaultModel + `","stream":true,` + input + `}`
	req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/"+route, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(servertiming.AdminUIHeader, "1")
	client := server.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Do(req)
	require.NoError(t, err, "no first event while upstream paused")
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))
	require.Equal(t, active, resp.Header.Get(egressusage.Header) == "simulated")
	scanner := bufio.NewScanner(resp.Body)
	var payload string
	var received int
	var terminal bool
	var outputs []int64
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			payload = data
		}
		if line != "" || payload == "" {
			continue
		}
		p := payload
		payload = ""
		var text string
		switch route {
		case "chat/completions":
			text = gjson.Get(p, "choices.0.delta.content").Str
			if usage := gjson.Get(p, "usage"); usage.IsObject() {
				outputs = append(outputs, usage.Get("completion_tokens").Int())
			}
			terminal = terminal || p == "[DONE]"
		case "responses":
			switch gjson.Get(p, "type").Str {
			case "response.output_text.delta":
				text = gjson.Get(p, "delta").Str
			case "response.completed":
				terminal = true
				outputs = append(outputs, gjson.Get(p, "response.usage.output_tokens").Int())
			}
		case "messages":
			switch gjson.Get(p, "type").Str {
			case "content_block_delta":
				text = gjson.Get(p, "delta.text").Str
			case "message_delta":
				outputs = append(outputs, gjson.Get(p, "usage.output_tokens").Int())
			case "message_stop":
				terminal = true
			}
		}
		if text != "" {
			require.Less(t, received, len(parts))
			require.Equal(t, parts[received], text)
			t.Logf("%s: upstream write to complete client event %s", text, time.Since(<-sent))
			received++
			acks <- struct{}{}
		}
	}
	require.NoError(t, scanner.Err(), "stalled after %d events", received)
	require.Equal(t, len(parts), received)
	require.True(t, terminal)
	want := int64(4)
	if active {
		want *= 2
	}
	if route == "chat/completions" {
		require.Equal(t, []int64{want, want}, outputs)
	} else {
		require.Equal(t, []int64{want}, outputs)
	}
	server.Close()
	require.Len(t, ledger.logs, 1)
	require.Equal(t, 4, ledger.logs[0].OutputTokens)
	if coldPolicy {
		require.True(t, <-policyReadyAtFirst, "policy database read ran on the first downstream write")
	}
}
